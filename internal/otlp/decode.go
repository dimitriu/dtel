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
	if len(t) > 0 {
		r["trace_id"] = hex.EncodeToString(t)
	}
	if len(s) > 0 {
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
					r := base("span", s.EndTimeUnixNano, res, scope.Scope, s.Attributes)
					r.ids(s.TraceId, s.SpanId)
					if len(s.ParentSpanId) > 0 {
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
		return fmt.Errorf("metric %q lacks data", m.Name)
	}
	return nil
}

const maxRecords = 50_000

// Even an empty repeated protobuf message allocates a Go object. Walk
// just the message boundaries first, without materializing the tree.
type wireBudget struct{ messages, records int }

func (budget *wireBudget) check(b []byte, desc protoreflect.MessageDescriptor, depth int) error {
	budget.messages++
	switch desc.Name() {
	case "LogRecord", "Span", "NumberDataPoint", "HistogramDataPoint", "ExponentialHistogramDataPoint", "SummaryDataPoint":
		budget.records++
	}
	if depth > 64 || budget.messages > 200_000 || budget.records > maxRecords {
		return errors.New("OTLP message limit exceeded")
	}
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
		if typ == protowire.BytesType {
			value, k := protowire.ConsumeBytes(b)
			if k < 0 {
				return protowire.ParseError(k)
			}
			if field := desc.Fields().ByNumber(num); field != nil && field.Message() != nil {
				if err := budget.check(value, field.Message(), depth+1); err != nil {
					return err
				}
			}
			b = b[k:]
			continue
		}
		n = protowire.ConsumeFieldValue(num, typ, b)
		if n < 0 {
			return protowire.ParseError(n)
		}
		b = b[n:]
	}
	return nil
}

// Validate and bound a whole request before publishing any of its rows.
func batch(path string, b []byte) ([]telemetry.Record, error) {
	opts := proto.UnmarshalOptions{RecursionLimit: 64, DiscardUnknown: true}
	return decodeBatch(path, b, func(data []byte, m proto.Message) error {
		var budget wireBudget
		if err := budget.check(data, m.ProtoReflect().Descriptor(), 1); err != nil {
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
		if size > 16<<20 || len(records) >= maxRecords {
			return errors.New("expanded batch exceeds limit")
		}
		record, err := telemetry.Parse(bytes.Clone(buf.Bytes()[:buf.Len()-1]))
		if err != nil {
			return err
		}
		records = append(records, record)
		return nil
	})
	return records, err
}
