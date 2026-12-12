package otlp

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"dtel/telemetry"
	metrics "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/proto"
)

func post(r *Receiver, path, typ, encoding string, b []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, bytes.NewReader(b))
	req.Header.Set("Content-Type", typ)
	req.Header.Set("Content-Encoding", encoding)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestRequests(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "run")
	w, err := telemetry.Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	r := New(w)
	const pb = "application/x-protobuf"
	// Literal OTLP wire fields: resource_logs -> scope_logs -> log_records
	// -> observed_time_unix_nano (fixed64). No SDK used to encode the fixture.
	wire := []byte{0x0a, 13, 0x12, 11, 0x12, 9, 0x59, 42, 0, 0, 0, 0, 0, 0, 0}
	var zip bytes.Buffer
	gz := gzip.NewWriter(&zip)
	if _, err := gz.Write(make([]byte, 4<<20+1)); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		path, typ, encoding string
		body                []byte
		status              int
	}{
		{"/v1/logs", pb, "identity", wire, 200},
		{"/v1/metrics", pb, "", nil, 200},
		{"/v1/logs", "application/json", "", wire, 415},
		{"/v1/logs", pb, "other", wire, 415},
		{"/v1/logs", pb, "gzip", wire, 400},
		{"/v1/logs", pb, "gzip", zip.Bytes(), 400},
		{"/v1/logs", pb, "", append(bytes.Clone(wire), 0xff), 400},
		{"/v1/logs", pb, "", make([]byte, 4<<20+1), 400},
		{"/missing", pb, "", wire, 404},
	}
	rejects := 0
	for _, c := range cases {
		reply := post(r, c.path, c.typ, c.encoding, c.body)
		if reply.Code != c.status {
			t.Errorf("%s %s: %d want %d", c.path, c.encoding, reply.Code, c.status)
		}
		if c.status != 200 {
			rejects++
			if reply.Body.Len() == 0 {
				t.Error("empty failure response")
			}
		}
	}
	if n := r.Finish(); n != rejects {
		t.Fatalf("rejected %d, want %d", n, rejects)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	n := 0
	err = telemetry.ScanDir(t.Context(), dir, telemetry.Query{}, func(rec telemetry.Record) error {
		n++
		if rec.Time != 42 || !bytes.Contains(rec.Raw, []byte(`"ts_source":"observed"`)) {
			t.Fatal(string(rec.Raw))
		}
		return nil
	})
	if err != nil || n != 1 {
		t.Fatal(n, err)
	}
}

func TestMetrics(t *testing.T) {
	sum := &metrics.Sum{IsMonotonic: true, AggregationTemporality: metrics.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA,
		DataPoints: []*metrics.NumberDataPoint{
			{TimeUnixNano: 2, StartTimeUnixNano: 1, Value: &metrics.NumberDataPoint_AsDouble{AsDouble: 0.5}},
			{TimeUnixNano: 3, Value: &metrics.NumberDataPoint_AsInt{AsInt: 0}},
		}}
	hist := &metrics.Histogram{DataPoints: []*metrics.HistogramDataPoint{{TimeUnixNano: 4, Count: 3, ExplicitBounds: []float64{1}, BucketCounts: []uint64{1, 2}}}}
	exp := &metrics.ExponentialHistogram{DataPoints: []*metrics.ExponentialHistogramDataPoint{{TimeUnixNano: 5, Count: 1, ZeroCount: 1}}}
	summary := &metrics.Summary{DataPoints: []*metrics.SummaryDataPoint{{TimeUnixNano: 6, Count: 2, Sum: 4.5}}}
	ms := []*metrics.Metric{
		{Name: "a", Data: &metrics.Metric_Sum{Sum: sum}},
		{Name: "b", Data: &metrics.Metric_Histogram{Histogram: hist}},
		{Name: "c", Data: &metrics.Metric_ExponentialHistogram{ExponentialHistogram: exp}},
		{Name: "d", Data: &metrics.Metric_Summary{Summary: summary}},
	}
	data := &metrics.MetricsData{ResourceMetrics: []*metrics.ResourceMetrics{{ScopeMetrics: []*metrics.ScopeMetrics{{Metrics: ms}}}}}
	body, err := proto.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := batch("/v1/metrics", body)
	if err != nil || len(rows) != 5 {
		t.Fatal(err, len(rows))
	}
	for i, want := range []string{"sum", "sum", "histogram", "exponential_histogram", "summary"} {
		var r row
		if err := json.Unmarshal(rows[i].Raw, &r); err != nil {
			t.Fatal(err)
		}
		if r["kind"] != want || rows[i].Time != int64(i+2) {
			t.Fatal(r)
		}
		if i >= 2 && r[want] == nil {
			t.Fatalf("missing distribution %v", r)
		}
		if i == 0 && (r["val"] != 0.5 || r["temporality"] != "delta" || r["monotonic"] != true || r["start_ts"] != "1") {
			t.Fatal(r)
		}
		if i == 1 && r["val"] != "0" {
			t.Fatal(r)
		}
	}
}

func TestInvalidBatchDoesNotPublishPrefix(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "batch")
	w, err := telemetry.Create(dir)
	if err != nil {
		t.Fatal(err)
	}
	r := New(w)
	bad := &metrics.Metric{Name: "missing data"}
	data := &metrics.MetricsData{ResourceMetrics: []*metrics.ResourceMetrics{{ScopeMetrics: []*metrics.ScopeMetrics{{Metrics: []*metrics.Metric{
		{Name: "first", Data: &metrics.Metric_Gauge{Gauge: &metrics.Gauge{DataPoints: []*metrics.NumberDataPoint{{TimeUnixNano: 1}}}}},
		bad,
	}}}}}}
	body, err := proto.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if res := post(r, "/v1/metrics", "application/x-protobuf", "", body); res.Code != 400 {
		t.Fatal(res.Code)
	}
	if err := w.Abort(); err != nil {
		t.Fatal(err)
	}
	err = telemetry.ScanDir(t.Context(), dir, telemetry.Query{}, func(rec telemetry.Record) error { return errors.New(strings.TrimSpace(string(rec.Raw))) })
	if !errors.Is(err, telemetry.ErrIncomplete) {
		t.Fatal(err)
	}
}

func FuzzBatch(f *testing.F) {
	f.Add([]byte{0x0a, 4, 0x12, 2, 0x12, 0})
	f.Add([]byte{0xff})
	f.Fuzz(func(t *testing.T, b []byte) {
		for _, path := range []string{"/v1/logs", "/v1/traces", "/v1/metrics"} {
			rows, err := batch(path, b)
			if err != nil {
				continue
			}
			for _, r := range rows {
				if !json.Valid(r.Raw) {
					t.Fatal("invalid row")
				}
			}
		}
	})
}
