package sqlcli

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"strconv"
)

// maxSampleBytes bounds the total bytes of the --show violation
// diagnostic (doc/15: "Bound retained samples by bytes as well
// (suggested 64 KiB total)"). Card 35 (R14): the bound covers the
// COMPLETE diagnostic - the metadata header line, the retained row
// lines and the omission indicator together. The cap limits only what
// is retained for diagnostics, never the evaluation itself.
const maxSampleBytes = 64 << 10

// omittedLineReserve is the byte space the --show diagnostic reserves
// up front for the omission indicator, so the indicator always fits
// inside the complete-diagnostic budget (card 35, R14). The longest
// possible line is {"omitted":"9223372036854775807"} plus its
// newline - a row count is a non-negative int64, at most 19 digits -
// and the constant is computed from that exact spelling.
const omittedLineReserve = len(`{"omitted":"9223372036854775807"}`) + 1

// minRowLineBytes is the smallest possible encoded row line ("[0]\n"
// for a DOUBLE zero). Sampling stops once the remaining budget cannot
// hold any row (card 35, R14).
const minRowLineBytes = len("[0]\n")

// headerLine is the NDJSON metadata line the query command emits
// before any row, and the assert command emits before retained
// --show samples: {"columns":[...],"types":[...]}. Duplicate column
// labels survive: the arrays keep every position (doc/15, JOIN prep).
type headerLine struct {
	Columns []string `json:"columns"`
	Types   []string `json:"types"`
}

// summaryLine is the single JSON summary an assert command writes to
// stdout on a completed evaluation, e.g.
// {"expect":"empty","rows":"2","passed":false}. The row count is a
// decimal STRING, matching the CLI's rule that integers cross the
// JSON boundary as decimal strings so no consumer loses digits.
type summaryLine struct {
	Expect string `json:"expect"`
	Rows   string `json:"rows"`
	Passed bool   `json:"passed"`
}

// omittedLine indicates how many violation rows a --show cap left
// out; the count is a decimal string like the summary's rows.
type omittedLine struct {
	Omitted string `json:"omitted"`
}

// lineEncoder writes one compact JSON value per line to a buffered
// writer. HTML escaping is disabled so text stays readable and
// byte-faithful (matching cmd/dtelcat and the driver's marshalJSON);
// control characters are still escaped by encoding/json, so every
// value stays on ONE physical line (tabs, newlines, NUL).
type lineEncoder struct {
	bw  *bufio.Writer
	enc *json.Encoder
}

func newLineEncoder(w io.Writer) *lineEncoder {
	bw := bufio.NewWriterSize(w, 64<<10)
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(false)
	return &lineEncoder{bw: bw, enc: enc}
}

// encode writes one JSON value plus its newline.
func (e *lineEncoder) encode(v any) error {
	return e.enc.Encode(v)
}

// writeRaw writes an already-marshaled line (a retained --show
// sample) verbatim.
func (e *lineEncoder) writeRaw(line []byte) error {
	_, err := e.bw.Write(line)
	return err
}

// flush flushes the buffered writer; its error is always checked
// before exiting 0 (doc/15: "check ... encoder and flush errors").
func (e *lineEncoder) flush() error {
	return e.bw.Flush()
}

// marshalLine renders one JSON value plus its newline with HTML
// escaping disabled, for byte-counted retention of --show samples.
func marshalLine(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// encodeRowValues converts one scanned row into JSON-ready values
// according to the column type names reported by
// Rows.ColumnTypes (the driver's ColumnTypeDatabaseTypeName). The
// encoding rules are doc/15's contract:
//
//   - BIGINT and INT -> decimal STRING (preserves nanosecond
//     timestamps and integers above 2^53 in JSON consumers);
//   - DOUBLE -> finite JSON number (a non-finite value is an output
//     error, exit 2);
//   - BOOL -> JSON boolean;
//   - TEXT -> JSON string. The driver's JSON fields (body, res,
//     attr, exemplars, distribution objects) arrive as TEXT and are
//     emitted as strings: they are never re-parsed a second time;
//   - SQL NULL -> JSON null;
//   - any other driver type name, or a scanned Go value that does
//     not match its column's declared type -> an explicit error
//     (doc/15 sketch 1: "Reject unknown driver types explicitly").
func encodeRowValues(vals []any, cols, types []string) ([]any, error) {
	out := make([]any, len(vals))
	for i, v := range vals {
		if v == nil {
			out[i] = nil
			continue
		}
		switch types[i] {
		case "BIGINT", "INT":
			n, ok := v.(int64)
			if !ok {
				return nil, fmt.Errorf("column %d %q: driver delivered %T for type %s", i, cols[i], v, types[i])
			}
			out[i] = strconv.FormatInt(n, 10)
		case "DOUBLE":
			f, ok := v.(float64)
			if !ok {
				return nil, fmt.Errorf("column %d %q: driver delivered %T for type DOUBLE", i, cols[i], v)
			}
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, fmt.Errorf("column %d %q: non-finite DOUBLE cannot be encoded as a finite JSON number", i, cols[i])
			}
			out[i] = f
		case "BOOL":
			b, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("column %d %q: driver delivered %T for type BOOL", i, cols[i], v)
			}
			out[i] = b
		case "TEXT":
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("column %d %q: driver delivered %T for type TEXT", i, cols[i], v)
			}
			out[i] = s
		default:
			return nil, fmt.Errorf("column %d %q: unknown driver type %q", i, cols[i], types[i])
		}
	}
	return out, nil
}
