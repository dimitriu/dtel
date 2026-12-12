package otlp

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/dimitriu/dtel/telemetry"
	"google.golang.org/protobuf/encoding/protojson"
)

// ReadJSON imports one OTLP export request, bounded like the HTTP receiver.
func ReadJSON(r io.Reader) ([]telemetry.Record, error) {
	b, err := io.ReadAll(io.LimitReader(r, requestLimit+1))
	if err != nil {
		return nil, err
	}
	if len(b) > requestLimit {
		return nil, errors.New("OTLP request exceeds 4 MiB")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var packet map[string]any
	if err := d.Decode(&packet); err != nil {
		return nil, err
	}
	if d.Decode(new(any)) != io.EOF {
		return nil, errors.New("expected one OTLP request per input")
	}
	var path string
	for field, route := range map[string]string{"resourceLogs": "/v1/logs", "resourceSpans": "/v1/traces", "resourceMetrics": "/v1/metrics"} {
		value, ok := packet[field]
		if !ok {
			continue
		}
		if _, ok := value.([]any); !ok || path != "" {
			return nil, errors.New("expected a single OTLP signal array")
		}
		path = route
	}
	if path == "" {
		return nil, errors.New("expected resourceLogs, resourceSpans or resourceMetrics")
	}
	if err := normalizeIDs(packet, 0); err != nil {
		return nil, err
	}
	b, err = json.Marshal(packet)
	if err != nil {
		return nil, err
	}
	opts := protojson.UnmarshalOptions{DiscardUnknown: true, RecursionLimit: 64}
	return decodeBatch(path, b, opts.Unmarshal)
}

// OTLP uses hex IDs. Marshal the decoded bytes as base64 for protojson.
// Attributes use key/value pairs, so a user attribute named traceId is untouched.
func normalizeIDs(value any, depth int) error {
	if depth > 64 {
		return errors.New("OTLP JSON nesting exceeds 64 levels")
	}
	switch v := value.(type) {
	case []any:
		for _, x := range v {
			if err := normalizeIDs(x, depth+1); err != nil {
				return err
			}
		}
	case map[string]any:
		for k, x := range v {
			switch k {
			case "traceId", "spanId", "parentSpanId", "trace_id", "span_id", "parent_span_id":
				if x == nil || x == "" {
					continue
				}
				size := 8
				if k == "traceId" || k == "trace_id" {
					size = 16
				}
				s, _ := x.(string)
				id, err := hex.DecodeString(s)
				if err != nil || len(id) != size {
					return fmt.Errorf("invalid OTLP %s", k)
				}
				v[k] = id
			default:
				if err := normalizeIDs(x, depth+1); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
