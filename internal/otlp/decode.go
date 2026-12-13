// Package otlp converts OTLP/HTTP protobuf exports into dtel records.
package otlp

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/dimitriu/dtel/telemetry"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	logs "go.opentelemetry.io/proto/otlp/logs/v1"
	metrics "go.opentelemetry.io/proto/otlp/metrics/v1"
	trace "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

type row map[string]any

func number(v float64) any {
	if math.IsInf(v, 0) || math.IsNaN(v) {
		return strconv.FormatFloat(v, 'g', -1, 64)
	}
	return v
}

func value(a *common.AnyValue) any {
	switch v := a.GetValue().(type) {
	case *common.AnyValue_StringValue:
		return v.StringValue
	case *common.AnyValue_IntValue:
		return v.IntValue
	case *common.AnyValue_DoubleValue:
		return number(v.DoubleValue)
	case *common.AnyValue_BoolValue:
		return v.BoolValue
	case *common.AnyValue_BytesValue:
		return v.BytesValue
	case *common.AnyValue_KvlistValue:
		return attrs(v.KvlistValue.Values)
	case *common.AnyValue_ArrayValue:
		out := make([]any, len(v.ArrayValue.Values))
		for i, x := range v.ArrayValue.Values {
			out[i] = value(x)
		}
		return out
	}
	return nil
}

func attrs(kvs []*common.KeyValue) row {
	out := make(row, len(kvs))
	for _, kv := range kvs {
		out[kv.Key] = value(kv.Value)
	}
	return out
}

func base(signal string, ts uint64, res row, scope *common.InstrumentationScope, kv []*common.KeyValue) row {
	r := row{"v": 1, "signal": signal, "res": res, "attr": attrs(kv)}
	if ts == 0 {
		ts = uint64(time.Now().UnixNano())
		r["ts_source"] = "receipt"
	}
	r["ts"] = strconv.FormatUint(ts, 10)
	if service, ok := res["service.name"].(string); ok {
		r["service"] = service
	}
	if scope != nil {
		r["scope"] = scope.Name
	}
	return r
}

func (r row) ids(t, s []byte) {
	if validID(t, 16) {
		r["trace_id"] = hex.EncodeToString(t)
	}
	if validID(s, 8) {
		r["span_id"] = hex.EncodeToString(s)
	}
}

// In OTLP v1.12 the data messages and export requests use the same
// repeated resource field (1). Import only signal types, not gRPC services.
func decode(path string, b []byte, unmarshal func([]byte, proto.Message) error, emit func(row) error) error {
	switch path {
	case "/v1/logs":
		var data logs.LogsData
		if err := unmarshal(b, &data); err != nil {
			return err
		}
		for _, group := range data.ResourceLogs {
			res := attrs(group.Resource.GetAttributes())
			for _, scope := range group.ScopeLogs {
				for _, l := range scope.LogRecords {
					ts := l.TimeUnixNano
					if ts == 0 {
						ts = l.ObservedTimeUnixNano
					}
					r := base("log", ts, res, scope.Scope, l.Attributes)
					if l.TimeUnixNano == 0 && ts != 0 {
						r["ts_source"] = "observed"
					}
					r.ids(l.TraceId, l.SpanId)
					if l.EventName != "" {
						r["name"] = l.EventName
					}
					if l.Body != nil {
						r["body"] = value(l.Body)
					}
					if l.SeverityNumber != 0 {
						r["sev_num"] = int32(l.SeverityNumber)
					}
					if l.SeverityText != "" {
						r["sev"] = l.SeverityText
					}
					if err := emit(r); err != nil {
						return err
					}
				}
			}
		}
	case "/v1/traces":
		var data trace.TracesData
		if err := unmarshal(b, &data); err != nil {
			return err
		}
		for _, group := range data.ResourceSpans {
			res := attrs(group.Resource.GetAttributes())
			for _, scope := range group.ScopeSpans {
				for _, s := range scope.Spans {
					if !validID(s.TraceId, 16) || !validID(s.SpanId, 8) {
						return errors.New("OTLP span requires trace_id and span_id")
					}
					r := base("span", s.EndTimeUnixNano, res, scope.Scope, s.Attributes)
					r.ids(s.TraceId, s.SpanId)
					if validID(s.ParentSpanId, 8) {
						r["parent_id"] = hex.EncodeToString(s.ParentSpanId)
					}
					r["name"] = s.Name
					r["kind"] = strings.TrimPrefix(s.Kind.String(), "SPAN_KIND_")
					r["status"] = strings.TrimPrefix(s.Status.GetCode().String(), "STATUS_CODE_")
					if msg := s.Status.GetMessage(); msg != "" {
						r["status_message"] = msg
					}
					if start := s.StartTimeUnixNano; start != 0 {
						r["start_ts"] = strconv.FormatUint(start, 10)
						if s.EndTimeUnixNano >= start {
							r["duration_ns"] = strconv.FormatUint(s.EndTimeUnixNano-start, 10)
						}
					}
					if err := emit(r); err != nil {
						return err
					}
				}
			}
		}
	case "/v1/metrics":
		var data metrics.MetricsData
		if err := unmarshal(b, &data); err != nil {
			return err
		}
		for _, group := range data.ResourceMetrics {
			res := attrs(group.Resource.GetAttributes())
			for _, scope := range group.ScopeMetrics {
				for _, m := range scope.Metrics {
					if err := points(res, scope.Scope, m, emit); err != nil {
						return err
					}
				}
			}
		}
	default:
		return errors.New("unknown OTLP path")
	}
	return nil
}

type point interface {
	proto.Message
	GetTimeUnixNano() uint64
	GetStartTimeUnixNano() uint64
	GetAttributes() []*common.KeyValue
}

// Project exemplars the same way for numeric points and distributions.
// Move them out of the decoded point so protojson cannot emit them a
// second time with base64 trace and span IDs.
func takeExemplars(p point) []row {
	var examples []*metrics.Exemplar
	switch v := p.(type) {
	case *metrics.NumberDataPoint:
		examples, v.Exemplars = v.Exemplars, nil
	case *metrics.HistogramDataPoint:
		examples, v.Exemplars = v.Exemplars, nil
	case *metrics.ExponentialHistogramDataPoint:
		examples, v.Exemplars = v.Exemplars, nil
	}
	var out []row
	for _, ex := range examples {
		e := row{"ts": strconv.FormatUint(ex.TimeUnixNano, 10), "attr": attrs(ex.FilteredAttributes)}
		e.ids(ex.TraceId, ex.SpanId)
		switch v := ex.Value.(type) {
		case *metrics.Exemplar_AsInt:
			e["val"] = strconv.FormatInt(v.AsInt, 10)
		case *metrics.Exemplar_AsDouble:
			e["val"] = number(v.AsDouble)
		}
		out = append(out, e)
	}
	return out
}

func points(res row, scope *common.InstrumentationScope, m *metrics.Metric, emit func(row) error) error {
	send := func(kind string, p point, temporality metrics.AggregationTemporality) error {
		r := base("metric", p.GetTimeUnixNano(), res, scope, p.GetAttributes())
		r["name"], r["kind"], r["unit"] = m.Name, kind, m.Unit
		if t := p.GetStartTimeUnixNano(); t != 0 {
			r["start_ts"] = strconv.FormatUint(t, 10)
		}
		if temporality != 0 {
			r["temporality"] = strings.ToLower(strings.TrimPrefix(temporality.String(), "AGGREGATION_TEMPORALITY_"))
		}
		if kind == "sum" {
			r["monotonic"] = m.GetSum().IsMonotonic
		}
		if examples := takeExemplars(p); len(examples) > 0 {
			r["exemplars"] = examples
		}
		if n, ok := p.(*metrics.NumberDataPoint); ok {
			switch v := n.Value.(type) {
			case *metrics.NumberDataPoint_AsInt:
				r["val"] = strconv.FormatInt(v.AsInt, 10)
			case *metrics.NumberDataPoint_AsDouble:
				r["val"] = number(v.AsDouble)
			}
			if n.Flags != 0 {
				r["flags"] = n.Flags
			}
		} else {
			// Retain bucket structure and 64-bit counts for distributions.
			data, err := protojson.Marshal(p)
			if err != nil {
				return err
			}
			r[kind] = json.RawMessage(data)
		}
		return emit(r)
	}
	switch d := m.Data.(type) {
	case *metrics.Metric_Gauge:
		for _, p := range d.Gauge.DataPoints {
			if err := send("gauge", p, 0); err != nil {
				return err
			}
		}
	case *metrics.Metric_Sum:
		for _, p := range d.Sum.DataPoints {
			if err := send("sum", p, d.Sum.AggregationTemporality); err != nil {
				return err
			}
		}
	case *metrics.Metric_Histogram:
		for _, p := range d.Histogram.DataPoints {
			if err := send("histogram", p, d.Histogram.AggregationTemporality); err != nil {
				return err
			}
		}
	case *metrics.Metric_ExponentialHistogram:
		for _, p := range d.ExponentialHistogram.DataPoints {
			if err := send("exponential_histogram", p, d.ExponentialHistogram.AggregationTemporality); err != nil {
				return err
			}
		}
	case *metrics.Metric_Summary:
		for _, p := range d.Summary.DataPoints {
			if err := send("summary", p, 0); err != nil {
				return err
			}
		}
	default:
		return errors.New("metric lacks data")
	}
	return nil
}

const (
	maxDepth     = 64
	maxBatchSize = 16 << 20
	maxRecords   = 50_000
	maxMessages  = 200_000
	maxScalars   = 200_000
)

type budget struct{ messages, records, scalars int }

func (b *budget) message(record bool) error {
	b.messages++
	if record {
		b.records++
	}
	if b.messages > maxMessages || b.records > maxRecords {
		return errors.New("OTLP message limit exceeded")
	}
	return nil
}

// Histogram counts and bounds may be packed into one length-delimited
// field. Count the values before protobuf allocates their backing slices.
func (b *budget) repeated(kind protoreflect.Kind, data []byte) error {
	switch {
	case data == nil: // unpacked value
		b.scalars++
	case kind == protoreflect.Fixed64Kind || kind == protoreflect.Sfixed64Kind || kind == protoreflect.DoubleKind:
		b.scalars += len(data) / 8
	case kind == protoreflect.Fixed32Kind || kind == protoreflect.Sfixed32Kind || kind == protoreflect.FloatKind:
		b.scalars += len(data) / 4
	default:
		for len(data) > 0 && b.scalars <= maxScalars {
			_, n := protowire.ConsumeVarint(data)
			if n < 0 {
				return protowire.ParseError(n)
			}
			b.scalars++
			data = data[n:]
		}
	}
	if b.scalars > maxScalars {
		return errors.New("OTLP repeated value limit exceeded")
	}
	return nil
}

// OTLP represents these fields as raw bytes in protobuf and hex in JSON.
// Enforce wire sizes here. Only the decoded record knows whether an
// all-zero ID is missing optional context or an invalid required ID.
func idSize(name string) int {
	switch name {
	case "trace_id", "traceId":
		return 16
	case "span_id", "spanId", "parent_span_id", "parentSpanId":
		return 8
	}
	return 0
}

func validID(id []byte, size int) bool {
	return len(id) == size && !bytes.Equal(id, make([]byte, size))
}

// Walk message boundaries before materializing the tree.
func (b *budget) check(data []byte, desc protoreflect.MessageDescriptor, depth int) error {
	if depth > maxDepth {
		return errors.New("OTLP nesting limit exceeded")
	}
	var record bool
	switch desc.Name() {
	case "LogRecord", "Span", "NumberDataPoint", "HistogramDataPoint", "ExponentialHistogramDataPoint", "SummaryDataPoint":
		record = true
	}
	if err := b.message(record); err != nil {
		return err
	}
	for len(data) > 0 {
		num, typ, n := protowire.ConsumeTag(data)
		if n < 0 {
			return protowire.ParseError(n)
		}
		data = data[n:]
		field := desc.Fields().ByNumber(num)
		var value []byte
		if typ == protowire.BytesType {
			var k int
			value, k = protowire.ConsumeBytes(data)
			if k < 0 {
				return protowire.ParseError(k)
			}
			if field != nil && field.Kind() == protoreflect.BytesKind && len(value) != 0 {
				if size := idSize(string(field.Name())); size != 0 && len(value) != size {
					return fmt.Errorf("invalid OTLP %s", field.Name())
				}
			}
			if field != nil && field.Message() != nil {
				if err := b.check(value, field.Message(), depth+1); err != nil {
					return err
				}
			}
			data = data[k:]
		} else {
			n = protowire.ConsumeFieldValue(num, typ, data)
			if n < 0 {
				return protowire.ParseError(n)
			}
			data = data[n:]
		}
		if field != nil && field.IsList() && field.Message() == nil {
			if !field.IsPacked() {
				value = nil // a repeated string or byte string counts once
			}
			if err := b.repeated(field.Kind(), value); err != nil {
				return err
			}
		}
	}
	return nil
}

// Decode validates a complete protobuf export before returning its rows.
func Decode(path string, b []byte) ([]telemetry.Record, error) {
	opts := proto.UnmarshalOptions{RecursionLimit: maxDepth, DiscardUnknown: true}
	return decodeBatch(path, b, func(data []byte, m proto.Message) error {
		var limits budget
		if err := limits.check(data, m.ProtoReflect().Descriptor(), 1); err != nil {
			return err
		}
		return opts.Unmarshal(data, m)
	})
}

func decodeBatch(path string, b []byte, unmarshal func([]byte, proto.Message) error) ([]telemetry.Record, error) {
	var records []telemetry.Record
	size := 0
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	err := decode(path, b, unmarshal, func(r row) error {
		buf.Reset()
		if err := enc.Encode(r); err != nil {
			return err
		}
		size += buf.Len()
		if size > maxBatchSize || len(records) >= maxRecords {
			return errors.New("expanded batch exceeds limit")
		}
		// base already populated the envelope. Keep a single copy of
		// the encoded row for the batch without decoding it again.
		if buf.Len()-1 > telemetry.MaxRowBytes {
			return errors.New("expanded record exceeds 8 MiB")
		}
		ts, err := strconv.ParseInt(r["ts"].(string), 10, 64)
		if err != nil {
			return fmt.Errorf("ts: %w", err)
		}
		service, _ := r["service"].(string)
		traceID, _ := r["trace_id"].(string)
		status, _ := r["status"].(string)
		records = append(records, telemetry.Record{
			Raw:    bytes.Clone(buf.Bytes()[:buf.Len()-1]),
			Signal: r["signal"].(string), Time: ts, Service: service, TraceID: traceID, SpanStatus: status,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return records, nil
}
