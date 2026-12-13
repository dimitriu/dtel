// Package telemetry reads and writes dtel v1 NDJSON without changing the
// representation of fields a query doesn't need to understand.
// The Go API is experimental. Use the CLI and NDJSON for integrations.
package telemetry

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
)

// MaxRowBytes limits one NDJSON record without its line ending.
const MaxRowBytes = 8 << 20

// Record borrows the input line until the callback returns.
// Treat Raw as read-only. Clone it before retaining it.
type Record struct {
	Raw                      []byte
	Signal, Service, TraceID string
	Time                     int64 // Unix nanoseconds
	SpanStatus               string
	fields                   map[string]json.RawMessage
}

// Parse reads exact top-level names, just like CSV and downstream JSON tools.
// A struct decoder would treat "SIGNAL" as another spelling of "signal".
func Parse(line []byte) (Record, error) {
	if len(line) > MaxRowBytes || bytes.ContainsAny(line, "\r\n") || !utf8.Valid(line) {
		return Record{}, errors.New("expected a single UTF-8 line of at most 8 MiB")
	}
	fields := make(map[string]json.RawMessage, 12)
	if err := json.Unmarshal(line, &fields); err != nil {
		return Record{}, err
	}
	var err error
	text := func(key string) string {
		b := fields[key]
		if err != nil || len(b) == 0 || string(b) == "null" {
			return ""
		}
		if b[0] != '"' {
			err = fmt.Errorf("expected a string for %s", key)
			return ""
		}
		if bytes.IndexByte(b, '\\') < 0 {
			return string(b[1 : len(b)-1])
		}
		var value string
		err = json.Unmarshal(b, &value)
		return value
	}
	r := Record{Raw: line, fields: fields, Signal: text("signal"), Service: text("service"), TraceID: text("trace_id")}
	// Read older v1 archives without rewriting the original NDJSON.
	if fields["signal"] == nil {
		r.Signal = text("sig")
	}
	if fields["service"] == nil {
		r.Service = text("svc")
	}
	if b := fields["status"]; r.Signal == "span" && len(b) > 0 && b[0] == '"' {
		r.SpanStatus = text("status")
	}
	stamp := text("ts")
	if err != nil {
		return Record{}, err
	}
	if string(fields["v"]) != "1" || !slices.Contains(signals, r.Signal) ||
		!bytes.HasPrefix(fields["res"], []byte("{")) || !bytes.HasPrefix(fields["attr"], []byte("{")) {
		return Record{}, errors.New("expected v=1, signal=log|span|metric and res and attr objects")
	}
	r.Time, err = strconv.ParseInt(stamp, 10, 64)
	if err != nil || strconv.FormatInt(r.Time, 10) != stamp {
		return Record{}, errors.New("ts: expected decimal Unix nanoseconds")
	}
	return r, nil
}

// Query combines all supplied filters. Bounds are Unix nanoseconds.
// An empty query selects every record.
type Query struct {
	Signals          []string
	Service, TraceID string
	From, To         *int64
	Limit            int
	// Match optionally tests the original JSON bytes, without the line ending.
	// It runs after the structured filters and before counting a match.
	Match func([]byte) bool
}

// Validate checks a query before any input is read.
func (q Query) Validate() error {
	for _, s := range q.Signals {
		if !slices.Contains(signals, s) {
			return fmt.Errorf("unknown signal %q", s)
		}
	}
	if q.TraceID != "" {
		if _, err := hex.DecodeString(q.TraceID); err != nil || len(q.TraceID) != 32 {
			return errors.New("expected a full trace ID")
		}
	}
	if q.Limit < 0 {
		return errors.New("negative limit")
	}
	if q.From != nil && q.To != nil && *q.From > *q.To {
		return errors.New("from exceeds to")
	}
	return nil
}

func (q Query) includes(signal string) bool {
	return len(q.Signals) == 0 || slices.Contains(q.Signals, signal)
}

func (q Query) overlaps(lo, hi int64) bool {
	return (q.From == nil || hi >= *q.From) && (q.To == nil || lo < *q.To)
}

// Matches applies the record filters independently of the output limit.
func (q Query) Matches(r Record) bool {
	return q.includes(r.Signal) && q.overlaps(r.Time, r.Time) &&
		(q.Service == "" || q.Service == r.Service) &&
		(q.TraceID == "" || strings.EqualFold(q.TraceID, r.TraceID)) &&
		(q.Match == nil || q.Match(r.Raw))
}

// Scan reads plain NDJSON or a stream of concatenated Zstd frames.
// A callback error stops the scan immediately.
func Scan(ctx context.Context, src io.Reader, q Query, yield func(Record) error) error {
	if err := q.Validate(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	b := bufio.NewReader(src)
	prefix, err := b.Peek(4)
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	var in io.Reader = b
	if bytes.Equal(prefix, []byte{0x28, 0xb5, 0x2f, 0xfd}) {
		d, err := decoder(b)
		if err != nil {
			return err
		}
		defer d.Close()
		in = d
	}
	s := scan{Query: q}
	return s.lines(ctx, in, yield)
}

func decoder(src io.Reader) (*zstd.Decoder, error) {
	return zstd.NewReader(src, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(32<<20))
}

// Keep progress across frames without changing the caller's filters.
type scan struct {
	Query
	count int
}

func (q *scan) done() bool { return q.Limit > 0 && q.count >= q.Limit }

func (q *scan) lines(ctx context.Context, src io.Reader, yield func(Record) error) error {
	s := bufio.NewScanner(src)
	var buf [4096]byte
	s.Buffer(buf[:], MaxRowBytes+2)
	for n := 1; ; n++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !s.Scan() {
			return s.Err()
		}
		r, err := Parse(s.Bytes())
		if err != nil {
			return fmt.Errorf("line %d: %w", n, err)
		}
		if !q.Matches(r) {
			continue
		}
		if err := yield(r); err != nil {
			return err
		}
		q.count++
		if q.done() {
			return nil
		}
	}
}
