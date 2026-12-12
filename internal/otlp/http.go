package otlp

import (
	"compress/gzip"
	"io"
	"mime"
	"net/http"
	"sync"

	"dtel/telemetry"
	"google.golang.org/protobuf/encoding/protowire"
)

// Receiver owns the only writer for a run. Decode outside the write lock.
// Limit simultaneous decodes separately from compressed and expanded bytes.
type Receiver struct {
	writer   *telemetry.Writer
	slots    chan struct{}
	mu       sync.Mutex
	rejected int
	closed   bool
}

func New(w *telemetry.Writer) *Receiver {
	return &Receiver{writer: w, slots: make(chan struct{}, 4)}
}

// Finish excludes further appends even if HTTP shutdown timed out.
func (r *Receiver) Finish() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return r.rejected
}

func (r *Receiver) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Content-Type", "application/x-protobuf")
	reject := func(status, code int, msg string) {
		r.mu.Lock()
		r.rejected++
		r.mu.Unlock()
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
	switch req.URL.Path {
	case "/v1/logs", "/v1/traces", "/v1/metrics":
	default:
		reject(404, 5, "unknown signal")
		return
	}
	media, _, _ := mime.ParseMediaType(req.Header.Get("Content-Type"))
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
	const limit = 4 << 20
	var src io.Reader = http.MaxBytesReader(w, req.Body, limit)
	switch req.Header.Get("Content-Encoding") {
	case "", "identity":
	case "gzip":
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
	b, err := io.ReadAll(io.LimitReader(src, limit+1))
	if err != nil || len(b) > limit {
		reject(400, 3, "invalid or oversized request")
		return
	}
	records, err := batch(req.URL.Path, b)
	if err != nil {
		reject(400, 3, "invalid or oversized export")
		return
	}
	if !r.append(records) {
		reject(500, 13, "storage unavailable")
		return
	}
	// An empty protobuf Export...ServiceResponse signals full acceptance.
	w.WriteHeader(http.StatusOK)
}

func (r *Receiver) append(records []telemetry.Record) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	for _, record := range records {
		if err := r.writer.Append(record); err != nil {
			return false
		}
	}
	return r.writer.Flush() == nil
}
