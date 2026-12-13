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
	var limits budget
	root, err := limits.readJSON(d, "", 1)
	if err != nil {
		return nil, err
	}
	packet, _ := root.(map[string]any)
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("expected one OTLP request per input")
	}
	var path string
	for field, route := range map[string]string{
		"resourceLogs": "/v1/logs", "resource_logs": "/v1/logs",
		"resourceSpans": "/v1/traces", "resource_spans": "/v1/traces",
		"resourceMetrics": "/v1/metrics", "resource_metrics": "/v1/metrics",
	} {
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
	b, err = json.Marshal(packet)
	if err != nil {
		return nil, err
	}
	opts := protojson.UnmarshalOptions{DiscardUnknown: true, RecursionLimit: maxDepth}
	return decodeBatch(path, b, opts.Unmarshal)
}

// Enforce the budget while reading, before building large arrays. OTLP
// IDs are hex strings. Marshal decoded bytes as base64 for protojson.
func (b *budget) readJSON(d *json.Decoder, field string, depth int) (any, error) {
	// A repeated message adds both an array and an object to JSON.
	// Bound the token walk here. protojson enforces the message depth.
	if depth > 2*maxDepth {
		return nil, errors.New("OTLP JSON nesting limit exceeded")
	}
	token, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		record := field == "logRecords" || field == "log_records" || field == "spans" || field == "dataPoints" || field == "data_points"
		if err := b.message(record); err != nil {
			return nil, err
		}
		obj := make(map[string]any)
		for d.More() {
			key, err := d.Token()
			if err != nil {
				return nil, err
			}
			name := key.(string)
			if _, exists := obj[name]; exists {
				return nil, errors.New("duplicate OTLP JSON field")
			}
			v, err := b.readJSON(d, name, depth+1)
			if err != nil {
				return nil, err
			}
			obj[name] = v
		}
		_, err = d.Token()
		return obj, err
	case json.Delim('['):
		list := []any{}
		for d.More() {
			v, err := b.readJSON(d, field, depth+1)
			if err != nil {
				return nil, err
			}
			if _, object := v.(map[string]any); !object {
				b.scalars++
				if b.scalars > maxScalars {
					return nil, errors.New("OTLP repeated value limit exceeded")
				}
			}
			list = append(list, v)
		}
		_, err = d.Token()
		return list, err
	}
	if size := idSize(field); size != 0 {
		if token == nil || token == "" {
			return token, nil
		}
		s, _ := token.(string)
		id, err := hex.DecodeString(s)
		if err != nil || !validID(id, size) {
			return nil, fmt.Errorf("invalid OTLP %s", field)
		}
		return id, nil
	}
	return token, nil
}
