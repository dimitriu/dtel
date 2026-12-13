package otlp

import (
	"compress/gzip"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"

	"github.com/dimitriu/dtel/telemetry"
	"google.golang.org/protobuf/encoding/protowire"
)

const requestLimit = 4 << 20

// Receiver owns the only writer for a run. Decode outside the write lock.
// Limit simultaneous decodes separately from compressed and expanded bytes.
type Receiver struct {
	Originals io.Writer // optional, set before ServeHTTP
	writer    *telemetry.Writer
	slots     chan struct{}
	mu        sync.Mutex
	rejected  int
	retained  int64
	failure   error
	closed    bool
}

func New(w *telemetry.Writer) *Receiver {
	return &Receiver{writer: w, slots: make(chan struct{}, 4)}
}

// Finish excludes further appends even if HTTP shutdown timed out.
func (r *Receiver) Finish() (int, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return r.rejected, r.retained, r.failure
}

func (r *Receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", "application/x-protobuf")
	media, _, _ := mime.ParseMediaType(req.Header.Get("Content-Type"))
	path := req.URL.Path
	signal := path == "/v1/logs" || path == "/v1/traces" || path == "/v1/metrics"
	// Health checks on unrelated paths are not export attempts.
	probe := (req.Method == "GET" || req.Method == "HEAD" || req.Method == "OPTIONS") &&
		!signal && media != "application/x-protobuf" && req.ContentLength == 0
	reject := func(status, code int, msg string) {
		if !probe {
			r.mu.Lock()
			r.rejected++
			r.mu.Unlock()
		}
		// google.rpc.Status: int32 code = 1, string message = 2.
		b := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), uint64(code))
		b = protowire.AppendString(protowire.AppendTag(b, 2, protowire.BytesType), msg)
		w.WriteHeader(status)
		w.Write(b)
	}
	if req.Method != "POST" {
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
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	default:
		reject(503, 14, "receiver busy")
		return
	}
	var src io.Reader = http.MaxBytesReader(w, req.Body, requestLimit)
	switch strings.ToLower(strings.TrimSpace(req.Header.Get("Content-Encoding"))) {
	case "", "identity":
	case "gzip", "x-gzip":
		gz, err := gzip.NewReader(src)
		if err != nil {
			reject(400, 3, "invalid gzip header")
			return
		}
		defer gz.Close()
		src = gz
	default:
		reject(415, 3, "unsupported compression")
		return
	}
	b, err := io.ReadAll(io.LimitReader(src, requestLimit+1))
	if err != nil || len(b) > requestLimit {
		reject(400, 3, "invalid or oversized request")
		return
	}
	records, err := batch(req.URL.Path, b)
	if err != nil {
		reject(400, 3, "invalid or oversized export")
		return
	}
	if !r.append(records, req.URL.Path, b) {
		reject(500, 13, "storage unavailable")
		return
	}
	// An empty protobuf Export...ServiceResponse signals full acceptance.
	w.WriteHeader(http.StatusOK)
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
