package otlp

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dimitriu/dtel/telemetry"
	"google.golang.org/protobuf/encoding/protowire"
)

const (
	requestLimit     = 4 << 20
	decoders         = 4
	admissionTimeout = 2 * time.Second
)

// Receiver owns the only writer for a run. Decode outside the write lock.
// Limit simultaneous decodes separately from compressed and expanded bytes.
type Receiver struct {
	Originals      io.Writer // optional, set before ServeHTTP
	writer         *telemetry.Writer
	slots          chan struct{}
	mu             sync.Mutex
	rejected       int
	firstRejection string
	retained       int64
	failure        error
	closed         bool
}

// New creates a receiver for a single capture.
func New(w *telemetry.Writer) *Receiver {
	return &Receiver{writer: w, slots: make(chan struct{}, decoders)}
}

// Finish excludes further appends even if HTTP shutdown timed out.
func (r *Receiver) Finish() (int, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	err := r.failure
	if r.rejected == 1 {
		err = errors.Join(fmt.Errorf("1 rejected request (%s)", r.firstRejection), err)
	} else if r.rejected > 1 {
		err = errors.Join(fmt.Errorf("%d rejected requests (first: %s)", r.rejected, r.firstRejection), err)
	}
	return r.rejected, r.retained, err
}

// ServeHTTP acknowledges a protobuf export after publishing all its rows.
func (r *Receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", "application/x-protobuf")
	media, _, mediaErr := mime.ParseMediaType(req.Header.Get("Content-Type"))
	if mediaErr != nil {
		media = ""
	}
	path := req.URL.Path
	signal := slices.Contains(routes, path)
	// An empty health probe can also target an export path.
	probe := (req.Method == "GET" || req.Method == "HEAD" || req.Method == "OPTIONS") &&
		media != "application/x-protobuf" && req.ContentLength == 0
	reject := func(status, code int, msg string) bool {
		if !probe {
			r.mu.Lock()
			if r.rejected == 0 {
				// Keep diagnostics bounded and omit query strings and headers.
				r.firstRejection = fmt.Sprintf("HTTP %d %.96q: %.200s", status, path, msg)
			}
			r.rejected++
			r.mu.Unlock()
		}
		// google.rpc.Status: int32 code = 1, string message = 2.
		if media == "application/json" {
			w.Header().Set("Content-Type", media)
			w.WriteHeader(status)
			return json.NewEncoder(w).Encode(struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			}{code, msg}) == nil
		}
		b := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), uint64(code))
		b = protowire.AppendString(protowire.AppendTag(b, 2, protowire.BytesType), msg)
		w.WriteHeader(status)
		_, err := w.Write(b)
		return err == nil
	}
	if req.Method != "POST" {
		w.Header().Set("Allow", "POST")
		reject(405, 3, "POST required")
		return
	}
	if !signal {
		reject(404, 5, "unknown signal")
		return
	}
	if media != "application/x-protobuf" {
		reject(415, 3, "expected application/x-protobuf")
		return
	}
	tooLarge := func() {
		if !reject(413, 8, "request exceeds 4 MiB") {
			return
		}
		// A client that writes before reading can lose the response to
		// a TCP reset. Discard a bounded tail without buffering or decoding it.
		if req.Header.Get("Expect") == "" && req.ContentLength <= 2*requestLimit {
			if http.NewResponseController(w).SetReadDeadline(time.Now().Add(time.Second)) == nil {
				if _, err := io.Copy(io.Discard, io.LimitReader(req.Body, 2*requestLimit)); err != nil {
					return
				}
			}
		}
	}
	if req.ContentLength > requestLimit {
		tooLarge()
		return
	}
	// Wait out short bursts without buffering any additional bodies.
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	case <-req.Context().Done():
		reject(408, 1, "request canceled")
		return
	case <-time.After(admissionTimeout):
		reject(503, 14, "receiver busy")
		return
	}
	b, err := readBody(w, req)
	if _, oversized := errors.AsType[*http.MaxBytesError](err); oversized || len(b) > requestLimit {
		tooLarge()
		return
	}
	if errors.Is(err, errCompression) {
		reject(415, 3, err.Error())
		return
	}
	if err != nil {
		reject(400, 3, "invalid request body")
		return
	}
	records, err := Decode(path, b)
	if err != nil {
		reject(400, 3, err.Error())
		return
	}
	if !r.append(records, path, b) {
		reject(500, 13, "storage unavailable")
		return
	}
	// An empty protobuf Export...ServiceResponse signals full acceptance.
	w.WriteHeader(http.StatusOK)
}

var errCompression = errors.New("unsupported compression")

func readBody(w http.ResponseWriter, req *http.Request) (body []byte, result error) {
	var src io.Reader = http.MaxBytesReader(w, req.Body, requestLimit)
	switch strings.ToLower(strings.TrimSpace(req.Header.Get("Content-Encoding"))) {
	case "", "identity":
	case "gzip", "x-gzip":
		gz, err := gzip.NewReader(src)
		if err != nil {
			return nil, err
		}
		defer func() { result = errors.Join(result, gz.Close()) }()
		src = gz
	default:
		return nil, errCompression
	}
	return io.ReadAll(io.LimitReader(src, requestLimit+1))
}

func (r *Receiver) append(records []telemetry.Record, path string, body []byte) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.failure != nil {
		return false
	}
	// Fail closed after a storage error. Retrying a partially published
	// batch in this run would duplicate its earlier frames.
	if r.Originals != nil {
		if r.failure = preserve(r.Originals, path, body); r.failure != nil {
			return false
		}
	}
	for _, record := range records {
		if r.failure = r.writer.Append(record); r.failure != nil {
			return false
		}
	}
	if r.failure = r.writer.Flush(); r.failure != nil {
		return false
	}
	if r.Originals != nil {
		r.retained += int64(headerSize + len(body))
	}
	return true
}
