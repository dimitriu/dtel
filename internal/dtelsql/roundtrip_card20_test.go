package dtelsql

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Card 20 (GOAL.md decision 7, wave E): OTLP round-trip conformance
// against the OFFICIAL OpenTelemetry examples. The official OTLP JSON
// example requests (local spec clone file-exporter.md lines 93/102/111
// and opentelemetry-proto/examples/, plus logged augmentations for enum
// and semconv coverage - see testdata/fixture-src/otel-official/
// PROVENANCE.md) were captured with the real dtel binary into
// testdata/sealed-otel-official. These tests query that sealed fixture
// through database/sql and assert that every surfaced value equals the
// original OTLP JSON input field, per the mapping tables of
// doc/10-otel-test-references.md sec 2:
//
//   logs:    timeUnixNano -> ts_ns (exact int64), severityText -> sev,
//            severityNumber -> sev_num (0 omitted by dtel -> NULL),
//            body -> body (AnyValue unwrapped, JSON-semantic compare),
//            attributes -> attr, resource.attributes -> res,
//            service.name copied to service, traceId/spanId hex
//            (lowercased by dtel), eventName -> name, scope name ->
//            scope, observedTimeUnixNano behavior (dropped when
//            timeUnixNano is present; fallback otherwise).
//   spans:   endTimeUnixNano -> ts_ns, startTimeUnixNano ->
//            start_ts_ns, duration_ns = end - start (derived),
//            traceId/spanId/parentSpanId hex, name, kind int -> name
//            (full table 0..5), status code -> name (0/1/2 ->
//            UNSET/OK/ERROR), status.message -> status_message,
//            attributes -> attr, resource -> res, scope name.
//   metrics: name/unit, point type -> kind, asInt -> val_int (exact
//            int64, above 2^53 included), asDouble -> val_double,
//            asDouble "NaN"/"Infinity"/"-Infinity" -> val_text
//            "NaN"/"+Inf"/"-Inf", aggregationTemporality 1/2 ->
//            delta/cumulative, isMonotonic -> monotonic, description
//            dropped (asserted absent), distribution points -> raw
//            protojson blob columns with all val_* NULL.
//
// Expectations are DERIVED from the input files at test time (parsed
// with UseNumber), not hardcoded: the test restates the doc/10 sec 2
// mapping independently of logs.go/spans.go/metrics.go, so mapping
// drift in either direction fails. Rows are compared as multisets
// (no global order exists, GOAL.md decision 5; the official metrics
// example even contains two identical points). JSON columns are
// compared semantically (both sides decoded with UseNumber), never
// byte-wise. Distribution blobs are compared with the proto3 rule
// verified empirically against dtel: every non-default input field
// must survive with an equal value, no field may be invented, and
// default-valued scalars without proto presence (e.g.
// exponentialHistogram.scale=0, zeroThreshold=0) may be omitted by
// dtel's protojson re-marshal.
//
// Every test skips cleanly (t.Skip) when the fixture/inputs are
// absent, so `go test ./...` stays hermetic; the semconv registry
// oracle additionally skips when the semantic-conventions clone is
// unavailable. Card 25 (review coverage item 3) splits the skip
// policy in two: the FIXTURE-ONLY checks (all TestRoundTrip* except
// TestRoundTripFreshImport) need only the saved fixture and inputs -
// NOT the dtel binary - so a green run on them proves the driver
// reads the saved bytes correctly, and nothing more. The FRESH-IMPORT
// check (TestRoundTripFreshImport) re-runs the documented capture
// command with the INSTALLED dtel binary and compares the fresh bytes
// against the saved fixture; it alone needs dtel and skips when dtel
// is absent, so a green fixture-only run is never claimed to prove
// the installed writer still produces those bytes.

const rtFixtureDir = "testdata/sealed-otel-official"
const rtInputDir = "testdata/fixture-src/otel-official"

// Captured input files per signal. spec-traces.json (file-exporter.md
// line 93) is deliberately NOT captured: its spans carry empty
// traceId/spanId and dtel rejects the whole request ("OTLP span
// requires trace_id and span_id", capture "incomplete" - doc/10 sec
// 4.4, verified empirically 2026-12-29). The traces round trip runs
// against spec-traces-augmented.json (the same official request with
// valid hex IDs, logged in PROVENANCE.md) and proto-traces.json.
var rtLogInputs = []string{"spec-logs.json", "spec-logs-augmented.json", "proto-logs.json", "spec-logs-zero-time.json"}
var rtSpanInputs = []string{"spec-traces-augmented.json", "proto-traces.json"}
var rtMetricInputs = []string{"spec-metrics.json", "spec-metrics-augmented.json", "proto-metrics.json"}

// rtCaptureInputs is the exact -f sequence of the documented
// provenance capture command (testdata/README.md,
// fixture-src/otel-official/PROVENANCE.md): all logs inputs, then
// spans, then metrics. spec-logs-zero-time.json sits right after
// proto-logs.json - the last logs input - so every pre-existing
// fixture line keeps its position and the new log line is appended at
// the end of logs.ndjson.zst (card 25).

// rtSemconvNames lists the semantic-conventions registry attribute
// names used in the captured inputs (added by the logged
// augmentations; proto-* already carry service.name). The registry
// oracle is /home/vlad/src/semantic-conventions/model/**/registry.yaml
// (service.name: model/service/registry.yaml:8, host.name:
// model/host/registry.yaml:73, http.response.status_code:
// model/http/registry.yaml:171 at clone rev d48e1cefc817e186c912f3ef81f898259d273d22).
var rtSemconvNames = []string{"service.name", "host.name", "http.response.status_code"}

// Enum mapping tables (doc/10 sec 4.3), the single source the
// derivation uses to compute expected column values; verified
// empirically against dtel v0.1.5-0.20261229002302-b69121d5e1be on
// 2026-12-29 and asserted against live driver output by
// TestRoundTripEnumMappings.
var rtSpanKindNames = map[int64]string{
	0: "UNSPECIFIED", 1: "INTERNAL", 2: "SERVER", 3: "CLIENT", 4: "PRODUCER", 5: "CONSUMER",
}
var rtStatusCodeNames = map[int64]string{0: "UNSET", 1: "OK", 2: "ERROR"}
var rtTemporalityNames = map[int64]string{1: "delta", 2: "cumulative"}

// ---------------------------------------------------------------------------
// Setup and skip logic
// ---------------------------------------------------------------------------

// rtRequireDtel returns the dtel binary path for the FRESH-IMPORT
// checks, skipping cleanly when it is absent (hermetic `go test
// ./...`). Card 25 (review coverage item 3): only the fresh-import
// check needs the installed writer; the fixture-only checks do not.
func rtRequireDtel(t *testing.T) string {
	t.Helper()
	dtel := os.Getenv("DTEL_BIN")
	if dtel == "" {
		dtel, _ = exec.LookPath("dtel")
	}
	if dtel == "" {
		t.Skip("fresh-import check needs the dtel binary (set DTEL_BIN to override the path)")
	}
	if _, err := os.Stat(dtel); err != nil {
		t.Skipf("fresh-import check needs the dtel binary: %s (%v)", dtel, err)
	}
	return dtel
}

// roundTripDB opens the SAVED sealed official-examples fixture through
// database/sql, skipping cleanly when any fixture/input file is absent
// (hermetic `go test ./...`). Card 25 (review coverage item 3): this
// is a FIXTURE-ONLY check - it does NOT require the dtel binary.
// Querying the saved fixture and comparing against expectations
// derived from the saved inputs proves the driver reads those bytes
// correctly; it does not prove the installed dtel writer still
// produces them - that is TestRoundTripFreshImport's job, and it
// skips when dtel is absent.
func roundTripDB(t *testing.T) *sql.DB {
	t.Helper()
	need := []string{filepath.Join(rtFixtureDir, "manifest.json")}
	for _, f := range rtAllInputs() {
		need = append(need, filepath.Join(rtInputDir, f))
	}
	for _, p := range need {
		if _, err := os.Stat(p); err != nil {
			t.Skipf("OTLP round-trip fixture or input missing: %s (%v) - capture command in testdata/README.md", p, err)
		}
	}
	db, err := sql.Open("dtel", rtFixtureDir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func rtAllInputs() []string {
	// Also the exact -f sequence of the provenance capture command
	// (see the comment on rtLogInputs): logs, then spans, then
	// metrics, with spec-logs-zero-time.json right after
	// proto-logs.json.
	out := append([]string{}, rtLogInputs...)
	out = append(out, rtSpanInputs...)
	out = append(out, rtMetricInputs...)
	return out
}

// ---------------------------------------------------------------------------
// OTLP input parsing and expectation derivation (test-side restatement
// of the doc/10 sec 2 mapping tables, independent of the driver code)
// ---------------------------------------------------------------------------

// rtLoadInput parses one OTLP JSON request file with UseNumber.
func rtLoadInput(t *testing.T, name string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(rtInputDir, name))
	if err != nil {
		t.Fatalf("reading input %s: %v", name, err)
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		t.Fatalf("parsing input %s: %v", name, err)
	}
	root, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("input %s: top level is %T, want an object", name, v)
	}
	return root
}

func rtArr(v any) []any {
	a, _ := v.([]any)
	return a
}

func rtObj(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// rtDecodeJSON decodes one JSON text with UseNumber, rejecting
// trailing data (same contract as the driver's line decoder).
func rtDecodeJSON(t *testing.T, s string) any {
	t.Helper()
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		t.Fatalf("decoding JSON column %q: %v", s, err)
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		t.Fatalf("decoding JSON column %q: trailing data", s)
	}
	return v
}

// rtAnyValue unwraps one OTLP AnyValue to the plain JSON value dtel
// stores (doc/10 sec 4.3): stringValue -> string, boolValue -> bool,
// intValue (decimal string) -> json.Number, doubleValue -> json.Number,
// arrayValue -> array, kvlistValue -> object, bytesValue -> base64
// string (not exercised by the captured inputs).
func rtAnyValue(t *testing.T, v any) any {
	t.Helper()
	m := rtObj(v)
	if m == nil {
		t.Fatalf("AnyValue is %T, want an object", v)
	}
	if s, ok := m["stringValue"]; ok {
		str, ok := s.(string)
		if !ok {
			t.Fatalf("stringValue is %T, want a string", s)
		}
		return str
	}
	if b, ok := m["boolValue"]; ok {
		bb, ok := b.(bool)
		if !ok {
			t.Fatalf("boolValue is %T, want a bool", b)
		}
		return bb
	}
	if s, ok := m["intValue"]; ok {
		str, ok := s.(string)
		if !ok {
			t.Fatalf("intValue is %T, want a decimal string", s)
		}
		return json.Number(str)
	}
	if d, ok := m["doubleValue"]; ok {
		switch x := d.(type) {
		case json.Number:
			return x
		case string:
			return json.Number(x)
		default:
			t.Fatalf("doubleValue is %T, want a number", d)
		}
	}
	if a, ok := m["arrayValue"]; ok {
		values := rtArr(rtObj(a)["values"])
		out := make([]any, 0, len(values))
		for _, e := range values {
			out = append(out, rtAnyValue(t, e))
		}
		return out
	}
	if k, ok := m["kvlistValue"]; ok {
		values := rtArr(rtObj(k)["values"])
		out := map[string]any{}
		for _, e := range values {
			em := rtObj(e)
			key, ok := em["key"].(string)
			if !ok {
				t.Fatalf("kvlistValue entry key is %T, want a string", em["key"])
			}
			out[key] = rtAnyValue(t, em["value"])
		}
		return out
	}
	if b, ok := m["bytesValue"]; ok {
		return b // base64 string passthrough; not exercised by the captured inputs
	}
	t.Fatalf("unsupported AnyValue shape: %v", v)
	return nil
}

// rtAttrs unwraps an OTLP attributes array ([{key, value}...]) into
// the plain object dtel stores in res/attr. A missing holder or
// attributes key yields an empty object (dtel always writes res/attr).
func rtAttrs(t *testing.T, holder map[string]any) map[string]any {
	t.Helper()
	out := map[string]any{}
	if holder == nil {
		return out
	}
	for _, e := range rtArr(holder["attributes"]) {
		em := rtObj(e)
		key, ok := em["key"].(string)
		if !ok {
			t.Fatalf("attribute key is %T, want a string", em["key"])
		}
		out[key] = rtAnyValue(t, em["value"])
	}
	return out
}

// rtStrOrNil reads an optional string field; a wrong-typed present
// field fails loudly (fixture contract - dtel would store it and the
// driver would fail the query lazily).
func rtStrOrNil(t *testing.T, holder map[string]any, key string) any {
	t.Helper()
	if holder == nil {
		return nil
	}
	v, ok := holder[key]
	if !ok || v == nil {
		return nil
	}
	s, ok := v.(string)
	if !ok {
		t.Fatalf("field %q is %T, want a string (fixture contract)", key, v)
	}
	return s
}

// rtIntField reads a decimal-STRING field (timeUnixNano,
// startTimeUnixNano, endTimeUnixNano) as exact int64.
func rtIntField(t *testing.T, holder map[string]any, key string) (int64, bool) {
	t.Helper()
	if holder == nil {
		return 0, false
	}
	v, ok := holder[key]
	if !ok || v == nil {
		return 0, false
	}
	s, ok := v.(string)
	if !ok {
		t.Fatalf("field %q is %T, want a decimal string", key, v)
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		t.Fatalf("field %q = %q does not parse as int64: %v", key, s, err)
	}
	return n, true
}

// rtNumField reads a JSON-NUMBER field (severityNumber, kind,
// status.code, aggregationTemporality) as exact int64.
func rtNumField(t *testing.T, holder map[string]any, key string) (int64, bool) {
	t.Helper()
	if holder == nil {
		return 0, false
	}
	v, ok := holder[key]
	if !ok || v == nil {
		return 0, false
	}
	jn, ok := v.(json.Number)
	if !ok {
		t.Fatalf("field %q is %T, want a JSON number", key, v)
	}
	n, err := jn.Int64()
	if err != nil {
		t.Fatalf("field %q = %q does not parse as int64: %v", key, jn, err)
	}
	return n, true
}

// rtHexID reads an OTLP hex id field (traceId/spanId/parentSpanId):
// dtel lowercases it and omits empty values (-> NULL column).
func rtHexID(holder map[string]any, key string) any {
	if holder == nil {
		return nil
	}
	v, ok := holder[key]
	if !ok || v == nil {
		return nil
	}
	s, ok := v.(string)
	if !ok || s == "" {
		return nil
	}
	return strings.ToLower(s)
}

// rtScopeVal derives the expected scope column from one
// scopeLogs/scopeSpans/scopeMetrics entry, per the behavior verified
// empirically against dtel: no "scope" key -> field omitted -> NULL;
// "scope" object present without a name -> dtel writes "" -> empty
// string column; scope.name -> that name (scope version and scope
// attributes are not captured - decision 7).
func rtScopeVal(t *testing.T, scopeEntry map[string]any) any {
	t.Helper()
	raw, ok := scopeEntry["scope"]
	if !ok || raw == nil {
		return nil
	}
	m := rtObj(raw)
	if m == nil {
		t.Fatalf("scope is %T, want an object", raw)
	}
	if n, ok := m["name"]; ok && n != nil {
		s, ok := n.(string)
		if !ok {
			t.Fatalf("scope.name is %T, want a string", n)
		}
		return s
	}
	return ""
}

// rtServiceFrom derives the expected service column: dtel copies
// resource service.name out of res (absent or non-string -> NULL).
func rtServiceFrom(res map[string]any) any {
	if s, ok := res["service.name"].(string); ok {
		return s
	}
	return nil
}

// rtCoverage records which enum values and special cases the captured
// inputs exercise, so TestRoundTripEnumMappings can assert that every
// mapping-table entry is actually covered (a wrong table entry for an
// unexercised value could otherwise hide).
type rtCoverage struct {
	spanKindInts      map[int64]bool
	spanKindAbsent    bool
	statusCodes       map[int64]bool
	statusAbsent      bool
	temporalities     map[int64]bool
	temporalityAbsent bool
	monotonicTrue     bool
	monotonicFalse    bool
	monotonicAbsent   bool
	sevNumZero        bool
	observedFallback  bool
	blobKinds         map[string]bool
}

func newRtCoverage() *rtCoverage {
	return &rtCoverage{
		spanKindInts:  map[int64]bool{},
		statusCodes:   map[int64]bool{},
		temporalities: map[int64]bool{},
		blobKinds:     map[string]bool{},
	}
}

// rtDeriveLogs derives the expected logs rows from the captured input
// files, per doc/10 sec 2.1.
func rtDeriveLogs(t *testing.T, cov *rtCoverage) []map[string]any {
	t.Helper()
	var rows []map[string]any
	for _, name := range rtLogInputs {
		root := rtLoadInput(t, name)
		for _, rl := range rtArr(root["resourceLogs"]) {
			rlm := rtObj(rl)
			res := rtAttrs(t, rtObj(rlm["resource"]))
			service := rtServiceFrom(res)
			for _, se := range rtArr(rlm["scopeLogs"]) {
				sem := rtObj(se)
				scope := rtScopeVal(t, sem)
				for _, lr := range rtArr(sem["logRecords"]) {
					lrm := rtObj(lr)
					// Card 25 (review coverage item 3): a zero
					// timeUnixNano is UNSET for dtel exactly like an
					// absent one - verified empirically against the
					// installed binary: a record with timeUnixNano "0"
					// and a nonzero observedTimeUnixNano is stored
					// with ts = the observed value and
					// ts_source="observed", and with no observed value
					// dtel substitutes receiver time
					// (ts_source="receipt", non-deterministic). So "0"
					// takes the same fallback path as an absent field,
					// and an input with neither a nonzero timeUnixNano
					// nor a nonzero observedTimeUnixNano must not be
					// captured at all.
					var ts int64
					if n, ok := rtIntField(t, lrm, "timeUnixNano"); ok && n != 0 {
						ts = n
					} else if n, ok := rtIntField(t, lrm, "observedTimeUnixNano"); ok && n != 0 {
						// dtel falls back to observedTimeUnixNano and marks
						// ts_source="observed" (not exposed - decision 7);
						// deterministic because the value comes from the input.
						ts = n
						cov.observedFallback = true
					} else {
						t.Fatalf("log record in %s has neither a nonzero timeUnixNano nor a nonzero observedTimeUnixNano (dtel would substitute receiver time - non-deterministic)", name)
					}
					var sevNum any
					if n, ok := rtNumField(t, lrm, "severityNumber"); ok {
						if n != 0 {
							sevNum = n
						} else {
							// dtel omits sev_num when the severity number is 0.
							cov.sevNumZero = true
						}
					}
					var body any
					if b, ok := lrm["body"]; ok && b != nil {
						body = rtAnyValue(t, b)
					}
					rows = append(rows, map[string]any{
						"ts_ns":    ts,
						"service":  service,
						"sev":      rtStrOrNil(t, lrm, "severityText"),
						"trace_id": rtHexID(lrm, "traceId"),
						"span_id":  rtHexID(lrm, "spanId"),
						"body":     body,
						"res":      res,
						"attr":     rtAttrs(t, lrm),
						"sev_num":  sevNum,
						"name":     rtStrOrNil(t, lrm, "eventName"),
						"scope":    scope,
					})
				}
			}
		}
	}
	return rows
}

// rtDeriveSpans derives the expected spans rows from the captured
// input files, per doc/10 sec 2.2.
func rtDeriveSpans(t *testing.T, cov *rtCoverage) []map[string]any {
	t.Helper()
	var rows []map[string]any
	for _, name := range rtSpanInputs {
		root := rtLoadInput(t, name)
		for _, rs := range rtArr(root["resourceSpans"]) {
			rsm := rtObj(rs)
			res := rtAttrs(t, rtObj(rsm["resource"]))
			service := rtServiceFrom(res)
			for _, se := range rtArr(rsm["scopeSpans"]) {
				sem := rtObj(se)
				scope := rtScopeVal(t, sem)
				for _, sp := range rtArr(sem["spans"]) {
					spm := rtObj(sp)
					start, hasStart := rtIntField(t, spm, "startTimeUnixNano")
					end, hasEnd := rtIntField(t, spm, "endTimeUnixNano")
					if !hasStart || !hasEnd {
						t.Fatalf("span %q in %s lacks start/endTimeUnixNano (fixture contract: duration_ns = end - start)", rtStrOrNil(t, spm, "name"), name)
					}
					var kind any
					if k, ok := rtNumField(t, spm, "kind"); ok {
						kn, ok := rtSpanKindNames[k]
						if !ok {
							t.Fatalf("span kind %d in %s is not in the mapping table", k, name)
						}
						kind = kn
						cov.spanKindInts[k] = true
					} else {
						// dtel maps an absent kind to UNSPECIFIED (verified).
						kind = rtSpanKindNames[0]
						cov.spanKindAbsent = true
					}
					status := any(rtStatusCodeNames[0])
					var statusMsg any
					if st, ok := spm["status"]; ok && st != nil {
						stm := rtObj(st)
						code, hasCode := rtNumField(t, stm, "code")
						if !hasCode {
							code = 0
						}
						sn, ok := rtStatusCodeNames[code]
						if !ok {
							t.Fatalf("status code %d in %s is not in the mapping table", code, name)
						}
						status = sn
						cov.statusCodes[code] = true
						statusMsg = rtStrOrNil(t, stm, "message")
					} else {
						cov.statusAbsent = true
					}
					traceID := rtHexID(spm, "traceId")
					spanID := rtHexID(spm, "spanId")
					if traceID == nil || spanID == nil {
						t.Fatalf("span %q in %s has an empty traceId/spanId - dtel rejects such requests, so only capturable inputs may be derived (see PROVENANCE.md)", rtStrOrNil(t, spm, "name"), name)
					}
					rows = append(rows, map[string]any{
						"ts_ns":          end,
						"start_ts_ns":    start,
						"duration_ns":    end - start,
						"trace_id":       traceID,
						"span_id":        spanID,
						"parent_id":      rtHexID(spm, "parentSpanId"),
						"name":           rtStrOrNil(t, spm, "name"),
						"kind":           kind,
						"status":         status,
						"service":        service,
						"res":            res,
						"attr":           rtAttrs(t, spm),
						"status_message": statusMsg,
						"scope":          scope,
					})
				}
			}
		}
	}
	return rows
}

// rtDeriveMetrics derives the expected metrics rows from the captured
// input files, per doc/10 sec 2.3.
func rtDeriveMetrics(t *testing.T, cov *rtCoverage) []map[string]any {
	t.Helper()
	// point type key -> driver kind column value
	pointTypes := []struct{ key, kind string }{
		{"sum", "sum"},
		{"gauge", "gauge"},
		{"histogram", "histogram"},
		{"exponentialHistogram", "exponential_histogram"},
		{"summary", "summary"},
	}
	var rows []map[string]any
	for _, name := range rtMetricInputs {
		root := rtLoadInput(t, name)
		for _, rm := range rtArr(root["resourceMetrics"]) {
			rmm := rtObj(rm)
			res := rtAttrs(t, rtObj(rmm["resource"]))
			service := rtServiceFrom(res)
			for _, se := range rtArr(rmm["scopeMetrics"]) {
				sem := rtObj(se)
				scope := rtScopeVal(t, sem)
				for _, m := range rtArr(sem["metrics"]) {
					mm := rtObj(m)
					mname := rtStrOrNil(t, mm, "name")
					unit := rtStrOrNil(t, mm, "unit")
					var chosen *struct{ key, kind string }
					for i := range pointTypes {
						pt := &pointTypes[i]
						if v, ok := mm[pt.key]; ok && v != nil {
							if chosen != nil {
								t.Fatalf("metric %q in %s has multiple point types", mname, name)
							}
							chosen = pt
						}
					}
					if chosen == nil {
						t.Fatalf("metric %q in %s has no point type", mname, name)
					}
					to := rtObj(mm[chosen.key])
					// aggregationTemporality and isMonotonic live on the
					// point-type object, not on the data point.
					var temporality any
					if chosen.key == "gauge" {
						cov.temporalityAbsent = true
					} else if n, ok := rtNumField(t, to, "aggregationTemporality"); ok {
						tn, ok := rtTemporalityNames[n]
						if !ok {
							t.Fatalf("aggregationTemporality %d in %s is not in the mapping table", n, name)
						}
						temporality = tn
						cov.temporalities[n] = true
					} else {
						cov.temporalityAbsent = true
					}
					var monotonic any
					if chosen.key == "sum" {
						if b, ok := to["isMonotonic"].(bool); ok {
							monotonic = b
							if b {
								cov.monotonicTrue = true
							} else {
								cov.monotonicFalse = true
							}
						} else {
							// dtel writes monotonic:false for a sum without
							// isMonotonic (verified empirically).
							monotonic = false
							cov.monotonicFalse = true
						}
					} else {
						cov.monotonicAbsent = true
					}
					for _, dp := range rtArr(to["dataPoints"]) {
						dpm := rtObj(dp)
						// A zero timeUnixNano is unset (same dtel
						// semantics as for logs, verified empirically:
						// dtel substitutes receiver time,
						// ts_source="receipt" - non-deterministic), so
						// such an input must not be captured.
						ts, ok := rtIntField(t, dpm, "timeUnixNano")
						if !ok || ts == 0 {
							t.Fatalf("metric point of %q in %s has no nonzero timeUnixNano (dtel would substitute receiver time - non-deterministic)", mname, name)
						}
						var start any
						if n, ok := rtIntField(t, dpm, "startTimeUnixNano"); ok {
							start = n
						}
						var valInt, valDouble, valText any
						blobCol := ""
						var blob any
						if chosen.key == "sum" || chosen.key == "gauge" {
							hasInt := false
							if s, ok := dpm["asInt"]; ok && s != nil {
								hasInt = true
								str, ok := s.(string)
								if !ok {
									t.Fatalf("asInt is %T, want a decimal string", s)
								}
								n, err := strconv.ParseInt(str, 10, 64)
								if err != nil {
									t.Fatalf("asInt %q does not parse as int64: %v", str, err)
								}
								valInt = n
							}
							if d, ok := dpm["asDouble"]; ok && d != nil {
								if hasInt {
									t.Fatalf("point of %q in %s has both asInt and asDouble", mname, name)
								}
								switch x := d.(type) {
								case json.Number:
									f, err := x.Float64()
									if err != nil {
										t.Fatalf("asDouble %q is not a float64: %v", x, err)
									}
									valDouble = f
								case string:
									// proto3 JSON non-finite doubles; dtel
									// normalizes them to Go-style strings.
									switch x {
									case "NaN":
										valText = "NaN"
									case "Infinity":
										valText = "+Inf"
									case "-Infinity":
										valText = "-Inf"
									default:
										t.Fatalf("asDouble string %q is not in the non-finite set", x)
									}
								default:
									t.Fatalf("asDouble is %T, want a number or non-finite string", d)
								}
							}
						} else {
							// distribution point: the raw protojson object
							// lands in the matching blob column, all val_*
							// stay NULL (decision D32/D33).
							blobCol = chosen.kind
							blob = dpm
							cov.blobKinds[chosen.kind] = true
						}
						row := map[string]any{
							"ts_ns":                 ts,
							"start_ts_ns":           start,
							"name":                  mname,
							"kind":                  chosen.kind,
							"unit":                  unit,
							"temporality":           temporality,
							"monotonic":             monotonic,
							"val_int":               valInt,
							"val_double":            valDouble,
							"val_text":              valText,
							"histogram":             nil,
							"exponential_histogram": nil,
							"summary":               nil,
							"service":               service,
							"res":                   res,
							"attr":                  rtAttrs(t, dpm),
							"scope":                 scope,
						}
						if blobCol != "" {
							row[blobCol] = blob
						}
						rows = append(rows, row)
					}
				}
			}
		}
	}
	return rows
}

// ---------------------------------------------------------------------------
// Column specs, actual-row querying and comparison
// ---------------------------------------------------------------------------

type rtColKind int

const (
	rtInt rtColKind = iota
	rtStr
	rtBool
	rtFloat
	rtJSON // raw JSON text column, compared semantically
	rtBlob // distribution protojson blob column (subset rule)
)

type rtCol struct {
	name string
	kind rtColKind
}

var rtLogCols = []rtCol{
	{"ts_ns", rtInt}, {"service", rtStr}, {"sev", rtStr}, {"trace_id", rtStr},
	{"span_id", rtStr}, {"body", rtJSON}, {"res", rtJSON}, {"attr", rtJSON},
	{"sev_num", rtInt}, {"name", rtStr}, {"scope", rtStr},
}

var rtSpanCols = []rtCol{
	{"ts_ns", rtInt}, {"start_ts_ns", rtInt}, {"duration_ns", rtInt},
	{"trace_id", rtStr}, {"span_id", rtStr}, {"parent_id", rtStr},
	{"name", rtStr}, {"kind", rtStr}, {"status", rtStr}, {"service", rtStr},
	{"res", rtJSON}, {"attr", rtJSON}, {"status_message", rtStr}, {"scope", rtStr},
}

var rtMetricCols = []rtCol{
	{"ts_ns", rtInt}, {"start_ts_ns", rtInt}, {"name", rtStr}, {"kind", rtStr},
	{"unit", rtStr}, {"temporality", rtStr}, {"monotonic", rtBool},
	{"val_int", rtInt}, {"val_double", rtFloat}, {"val_text", rtStr},
	{"histogram", rtBlob}, {"exponential_histogram", rtBlob}, {"summary", rtBlob},
	{"service", rtStr}, {"res", rtJSON}, {"attr", rtJSON}, {"scope", rtStr},
}

// rtQueryRows runs the projection defined by cols against the fixture
// and returns one map per row; JSON and blob columns are decoded with
// UseNumber for semantic comparison.
func rtQueryRows(t *testing.T, db *sql.DB, table string, cols []rtCol) []map[string]any {
	t.Helper()
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.name
	}
	q := "SELECT " + strings.Join(names, ", ") + " FROM " + table
	gotCols, rows := queryAll(t, db, q)
	if strings.Join(gotCols, ",") != strings.Join(names, ",") {
		t.Fatalf("%s: columns = %v, want %v", q, gotCols, names)
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		m := map[string]any{}
		for i, c := range cols {
			v := r[i]
			if c.kind == rtJSON || c.kind == rtBlob {
				if v == nil {
					m[c.name] = nil
					continue
				}
				s, ok := v.(string)
				if !ok {
					t.Fatalf("%s: column %s gave %T, want JSON text", q, c.name, v)
				}
				m[c.name] = rtDecodeJSON(t, s)
			} else {
				m[c.name] = v
			}
		}
		out = append(out, m)
	}
	return out
}

// rtNumberEqual compares two json.Number values exactly when both are
// integer literals (int64 path - digits above 2^53 must survive), and
// through float64 otherwise (doc/10 sec 4.3).
func rtNumberEqual(a, b json.Number) bool {
	ai, aerr := a.Int64()
	bi, berr := b.Int64()
	if aerr == nil && berr == nil {
		return ai == bi
	}
	af, aerr := a.Float64()
	bf, berr := b.Float64()
	if aerr != nil || berr != nil {
		return false
	}
	return af == bf
}

// rtJSONEqual compares two decoded JSON values semantically: object
// key order and escaping are ignored, numbers keep every digit.
func rtJSONEqual(a, b any) bool {
	switch x := a.(type) {
	case nil:
		return b == nil
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	case string:
		y, ok := b.(string)
		return ok && x == y
	case json.Number:
		y, ok := b.(json.Number)
		return ok && rtNumberEqual(x, y)
	case map[string]any:
		y, ok := b.(map[string]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			yv, ok := y[k]
			if !ok || !rtJSONEqual(v, yv) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !rtJSONEqual(x[i], y[i]) {
				return false
			}
		}
		return true
	}
	return false
}

// rtIsDefault reports whether a decoded JSON value is a proto3 default
// (nil, false, numeric zero, empty string, the string-encoded uint64
// zero "0", empty array/object). dtel's protojson re-marshal may omit
// default-valued scalar fields without proto presence. Card 25 (review
// coverage item 3) restricts WHERE that omission is allowed: see
// rtBlobPresence below - presence-tracked fields are never omittable,
// even when zero. Verified empirically against the installed dtel
// (v0.1.5-0.20261229002302-b69121d5e1be, 2026-12-29): histogram and
// exponential_histogram sum/min/max are kept when explicitly zero
// (presence-tracked optional scalars), while count (including the
// string "0"), zeroCount, scale, zeroThreshold, bucketCounts,
// explicitBounds, quantileValues and summary sum/count are dropped
// when zero or empty.
func rtIsDefault(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case bool:
		return !x
	case string:
		// "" is the proto3 string default; "0" is the JSON mapping of
		// a zero uint64 (count, zeroCount) - dtel drops both.
		return x == "" || x == "0"
	case json.Number:
		f, err := x.Float64()
		return err == nil && f == 0
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return false
}

// rtBlobPresence lists, per distribution blob column, the
// presence-tracked proto fields: when the input carries one of these
// keys, dtel's protojson re-marshal keeps it even when its value is a
// proto3 default, so the comparison must assert it present and equal -
// dropping an explicitly recorded histogram min of zero loses
// information (review coverage item 3, card 25). Everything else may
// be omitted when default (absence is really equivalent - verified
// empirically, see rtIsDefault). SummaryDataPoint has no
// presence-tracked scalars among the captured fields (its sum/count
// are dropped when zero), so its set is empty.
var rtBlobPresence = map[string]map[string]bool{
	"histogram":             {"sum": true, "min": true, "max": true},
	"exponential_histogram": {"sum": true, "min": true, "max": true},
	"summary":               {},
}

// rtBlobEqual compares a distribution blob column against the input
// data point: no field may be invented; a presence-tracked input field
// (rtBlobPresence) must survive with an equal value even when default;
// any other default-valued field may be omitted (but must be equal
// when present); every other input field must survive with an equal
// value. Known limit, documented: the default-omission rule applies at
// the TOP level of the data point only - nested message defaults
// (e.g. an all-default positive/negative buckets object, which dtel
// re-emits as {}) are compared strictly; no captured input exercises
// one.
func rtBlobEqual(expected, actual map[string]any, kind string) bool {
	presence := rtBlobPresence[kind]
	for k := range actual {
		if _, ok := expected[k]; !ok {
			return false // invented field
		}
	}
	for k, ev := range expected {
		av, ok := actual[k]
		if presence[k] {
			// Presence-tracked: absence is NOT equivalent, even when
			// the value is a proto3 default.
			if !ok || !rtJSONEqual(ev, av) {
				return false
			}
			continue
		}
		if rtIsDefault(ev) {
			if ok && !rtJSONEqual(ev, av) {
				return false
			}
			continue
		}
		if !ok || !rtJSONEqual(ev, av) {
			return false
		}
	}
	return true
}

// rtColEqual compares one expected column value with one actual value.
func rtColEqual(c rtCol, expected, actual any) bool {
	if expected == nil || actual == nil {
		return expected == nil && actual == nil
	}
	switch c.kind {
	case rtInt:
		e, ok := expected.(int64)
		if !ok {
			return false
		}
		a, ok := actual.(int64)
		return ok && e == a
	case rtStr:
		e, ok := expected.(string)
		if !ok {
			return false
		}
		a, ok := actual.(string)
		return ok && e == a
	case rtBool:
		e, ok := expected.(bool)
		if !ok {
			return false
		}
		a, ok := actual.(bool)
		return ok && e == a
	case rtFloat:
		e, ok := expected.(float64)
		if !ok {
			return false
		}
		a, ok := actual.(float64)
		return ok && e == a
	case rtJSON:
		return rtJSONEqual(expected, actual)
	case rtBlob:
		e, ok := expected.(map[string]any)
		if !ok {
			return false
		}
		a, ok := actual.(map[string]any)
		return ok && rtBlobEqual(e, a, c.name)
	}
	return false
}

// rtCompareRows compares expected and actual rows as multisets (no
// global order exists, GOAL.md decision 5; the official metrics
// example contains two identical points), with per-field diffs on
// failure.
func rtCompareRows(t *testing.T, what string, cols []rtCol, expected, actual []map[string]any) {
	t.Helper()
	if len(expected) != len(actual) {
		t.Errorf("%s: got %d rows, want %d (derived from the OTLP inputs)", what, len(actual), len(expected))
	}
	used := make([]bool, len(actual))
	for i, exp := range expected {
		found := -1
		for j, act := range actual {
			if used[j] {
				continue
			}
			ok := true
			for _, c := range cols {
				if !rtColEqual(c, exp[c.name], act[c.name]) {
					ok = false
					break
				}
			}
			if ok {
				found = j
				break
			}
		}
		if found < 0 {
			t.Errorf("%s: expected row %d matched no actual row:\n  expected: %v\n  actual:   %v", what, i+1, exp, actual)
			continue
		}
		used[found] = true
	}
	for j, act := range actual {
		if !used[j] {
			t.Errorf("%s: unexpected actual row %d: %v", what, j+1, act)
		}
	}
}

// rtCheckRowOrder asserts the envelope invariant: row_order is a dense
// 1..N sequence in streamed (capture) order (decision D16).
func rtCheckRowOrder(t *testing.T, db *sql.DB, table string) {
	t.Helper()
	_, rows := queryAll(t, db, "SELECT row_order FROM "+table)
	for i, r := range rows {
		if r[0] != int64(i+1) {
			t.Errorf("%s: row_order at position %d = %v, want %d (dense capture order)", table, i+1, r[0], i+1)
			return
		}
	}
}

// ---------------------------------------------------------------------------
// The round-trip tests
// ---------------------------------------------------------------------------

// TestRoundTripLogs asserts every surfaced logs column equals the
// original OTLP JSON input field for all captured log requests
// (official spec example, logged augmentations, opentelemetry-proto
// example, and the card-25 zero-time fallback case): 7 rows x 11
// columns.
func TestRoundTripLogs(t *testing.T) {
	db := roundTripDB(t)
	cov := newRtCoverage()
	expected := rtDeriveLogs(t, cov)
	actual := rtQueryRows(t, db, "logs", rtLogCols)
	rtCompareRows(t, "logs", rtLogCols, expected, actual)
	rtCheckRowOrder(t, db, "logs")
	if !cov.sevNumZero {
		t.Errorf("coverage: no log with severityNumber 0 (sev_num omission) exercised")
	}
	if !cov.observedFallback {
		t.Errorf("coverage: no observedTimeUnixNano-only log (ts fallback) exercised")
	}
}

// TestRoundTripSpans asserts every surfaced spans column equals the
// original OTLP JSON input field for all captured span requests:
// 8 rows x 14 columns, including the kind and status enum mappings
// and the derived duration_ns.
func TestRoundTripSpans(t *testing.T) {
	db := roundTripDB(t)
	cov := newRtCoverage()
	expected := rtDeriveSpans(t, cov)
	actual := rtQueryRows(t, db, "spans", rtSpanCols)
	rtCompareRows(t, "spans", rtSpanCols, expected, actual)
	rtCheckRowOrder(t, db, "spans")
}

// TestRoundTripMetrics asserts every surfaced metrics column equals
// the original OTLP JSON input field for all captured metric
// requests: 14 rows x 17 columns, including the val_int/val_double/
// val_text typing (asInt above 2^53, asDouble, NaN/+Inf/-Inf), the
// temporality/monotonic mappings and the distribution blob columns.
func TestRoundTripMetrics(t *testing.T) {
	db := roundTripDB(t)
	cov := newRtCoverage()
	expected := rtDeriveMetrics(t, cov)
	actual := rtQueryRows(t, db, "metrics", rtMetricCols)
	rtCompareRows(t, "metrics", rtMetricCols, expected, actual)
	rtCheckRowOrder(t, db, "metrics")
	if !cov.blobKinds["histogram"] || !cov.blobKinds["exponential_histogram"] {
		t.Errorf("coverage: histogram/exponential_histogram points not both exercised (blob kinds seen: %v)", cov.blobKinds)
	}
}

// TestRoundTripEnumMappings asserts the full enum mapping tables
// against live driver output and that every table entry is exercised
// by the captured inputs (coverage), so no mapping can drift
// unnoticed:
//
//	span kind 0..5 -> UNSPECIFIED/INTERNAL/SERVER/CLIENT/PRODUCER/
//	CONSUMER (absent kind -> UNSPECIFIED)
//	status code 0/1/2 -> UNSET/OK/ERROR (absent status or code ->
//	UNSET)
//	aggregationTemporality 1/2 -> delta/cumulative (gauge -> NULL)
//	isMonotonic -> monotonic (absent on a sum -> false; non-sum ->
//	NULL)
func TestRoundTripEnumMappings(t *testing.T) {
	db := roundTripDB(t)
	cov := newRtCoverage()
	rtDeriveLogs(t, cov)
	spans := rtDeriveSpans(t, cov)
	metrics := rtDeriveMetrics(t, cov)

	// Coverage: every mapping-table entry must be exercised.
	for k := int64(0); k <= 5; k++ {
		if !cov.spanKindInts[k] {
			t.Errorf("coverage: span kind %d (%s) not exercised by the captured inputs", k, rtSpanKindNames[k])
		}
	}
	if !cov.spanKindAbsent {
		t.Errorf("coverage: no span without a kind field (absent -> UNSPECIFIED default)")
	}
	for _, c := range []int64{0, 1, 2} {
		if !cov.statusCodes[c] {
			t.Errorf("coverage: status code %d (%s) not exercised", c, rtStatusCodeNames[c])
		}
	}
	if !cov.statusAbsent {
		t.Errorf("coverage: no span without a status object (absent -> UNSET)")
	}
	for _, tp := range []int64{1, 2} {
		if !cov.temporalities[tp] {
			t.Errorf("coverage: aggregationTemporality %d (%s) not exercised", tp, rtTemporalityNames[tp])
		}
	}
	if !cov.temporalityAbsent {
		t.Errorf("coverage: no gauge point (temporality NULL) exercised")
	}
	if !cov.monotonicTrue || !cov.monotonicFalse {
		t.Errorf("coverage: monotonic true=%v false=%v, want both exercised", cov.monotonicTrue, cov.monotonicFalse)
	}
	if !cov.monotonicAbsent {
		t.Errorf("coverage: no non-sum point (monotonic NULL) exercised")
	}

	// Spot checks through the driver, matched by the unique span_id:
	// every derived span's kind/status/status_message must equal the
	// mapping-table value for its input enum.
	_, rows := queryAll(t, db, "SELECT span_id, kind, status, status_message FROM spans")
	byID := map[string][]any{}
	for _, r := range rows {
		id, ok := r[0].(string)
		if !ok {
			t.Fatalf("span_id scanned as %T", r[0])
		}
		byID[id] = r
	}
	for _, exp := range spans {
		id := exp["span_id"].(string)
		act, ok := byID[id]
		if !ok {
			t.Errorf("span %s missing from driver output", id)
			continue
		}
		if act[1] != exp["kind"] {
			t.Errorf("span %s: kind = %v, want %v (input enum mapping)", id, act[1], exp["kind"])
		}
		if act[2] != exp["status"] {
			t.Errorf("span %s: status = %v, want %v (input code mapping)", id, act[2], exp["status"])
		}
		if !rtColEqual(rtCol{"status_message", rtStr}, exp["status_message"], act[3]) {
			t.Errorf("span %s: status_message = %v, want %v", id, act[3], exp["status_message"])
		}
	}

	// Metrics temporality/monotonic spot check as multisets of
	// (name, kind, temporality, monotonic) tuples.
	tupleOf := func(name, kind string, temporality, monotonic any) string {
		return fmt.Sprintf("%s|%s|%v|%v", name, kind, temporality, monotonic)
	}
	var wantTuples []string
	for _, exp := range metrics {
		wantTuples = append(wantTuples, tupleOf(exp["name"].(string), exp["kind"].(string), exp["temporality"], exp["monotonic"]))
	}
	_, mrows := queryAll(t, db, "SELECT name, kind, temporality, monotonic FROM metrics")
	var gotTuples []string
	for _, r := range mrows {
		gotTuples = append(gotTuples, tupleOf(r[0].(string), r[1].(string), r[2], r[3]))
	}
	if len(wantTuples) != len(gotTuples) {
		t.Errorf("metrics enum tuples: got %d, want %d", len(gotTuples), len(wantTuples))
	}
	used := make([]bool, len(gotTuples))
	for _, w := range wantTuples {
		found := false
		for j, g := range gotTuples {
			if !used[j] && g == w {
				used[j] = true
				found = true
				break
			}
		}
		if !found {
			t.Errorf("metrics enum tuple %q not matched in driver output %v", w, gotTuples)
		}
	}
}

// TestRoundTripObservedTimeUnixNano pins the observedTimeUnixNano
// behavior per doc/10 sec 2.1 (decision 7 documented limit): dtel
// drops observedTimeUnixNano when timeUnixNano is present (only the
// effective ts_ns is queryable) and falls back to it otherwise, with
// its ts_source marker not exposed. Card 25 (review coverage item 3)
// adds the zero-time case: timeUnixNano "0" is unset for dtel too, so
// it takes the same observed-time fallback (verified empirically
// against the installed binary).
func TestRoundTripObservedTimeUnixNano(t *testing.T) {
	db := roundTripDB(t)
	// Augmented record 1 carries timeUnixNano=1581452774000000001 and
	// observedTimeUnixNano=1581452774000000999: the effective ts must
	// be timeUnixNano and the observed value must not surface (the
	// marker absence is asserted in TestRoundTripDroppedFieldsAbsent).
	var ts int64
	queryOne(t, db, "SELECT ts_ns FROM logs WHERE name = 'checkout.failed'", &ts)
	if ts != 1581452774000000001 {
		t.Errorf("ts_ns = %d, want timeUnixNano 1581452774000000001 (observedTimeUnixNano ...999 dropped)", ts)
	}
	// Augmented record 2 carries ONLY observedTimeUnixNano
	// (1581452774000000002): dtel falls back to it deterministically.
	queryOne(t, db, "SELECT ts_ns FROM logs WHERE name = 'observed.only'", &ts)
	if ts != 1581452774000000002 {
		t.Errorf("ts_ns = %d, want the observedTimeUnixNano fallback 1581452774000000002", ts)
	}
	// Card 25 zero-time case (spec-logs-zero-time.json): timeUnixNano
	// is "0" (unset) and observedTimeUnixNano is nonzero, so dtel
	// falls back to the observed value exactly like for an absent
	// timeUnixNano.
	queryOne(t, db, "SELECT ts_ns FROM logs WHERE name = 'zero.time.fallback'", &ts)
	if ts != 1581452774000000004 {
		t.Errorf("ts_ns = %d, want the observedTimeUnixNano fallback 1581452774000000004 for timeUnixNano \"0\"", ts)
	}
}

// TestRoundTripFreshImport is the FRESH-IMPORT half of the card-25
// oracle split (review coverage item 3): it re-runs the documented
// provenance capture command with the INSTALLED dtel binary into a
// scratch store and asserts (a) the fresh capture reproduces the saved
// fixture's driver-relevant bytes exactly - the three .ndjson.zst data
// files and manifest.json, compared byte for byte - so a green
// fixture-only run is never the only evidence that the installed
// writer still produces those bytes; and (b) the fresh run reads
// through the driver with every surfaced value equal to the derived
// OTLP input expectations, like the saved fixture. It skips when dtel
// is absent. Not compared: report.json (its timestamps differ between
// runs by design - testdata/README.md; only its capture status and
// signal counts are asserted) and the .idx sidecars (ignored by the
// driver, GOAL.md decision 6).
func TestRoundTripFreshImport(t *testing.T) {
	dtel := rtRequireDtel(t)
	tmp := t.TempDir()
	store := filepath.Join(tmp, "store")
	reportPath := filepath.Join(tmp, "report.json")
	// The documented provenance capture command (testdata/README.md),
	// with the input files in rtAllInputs() order.
	args := []string{"--store", store, "write", "--format", "otlp-json"}
	for _, f := range rtAllInputs() {
		args = append(args, "-f", filepath.Join(rtInputDir, f))
	}
	args = append(args, "--report-file", reportPath)
	cmd := exec.Command(dtel, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("dtel write: %v\n%s", err, out)
	}
	entries, err := os.ReadDir(store)
	if err != nil {
		t.Fatalf("reading store: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("store holds %d entries, want exactly one fresh run", len(entries))
	}
	freshDir := filepath.Join(store, entries[0].Name())
	if _, err := os.Stat(filepath.Join(freshDir, "incomplete")); err == nil {
		t.Fatal("fresh run carries an 'incomplete' marker")
	}

	// (a) The fresh capture reproduces the saved fixture's
	// driver-relevant bytes exactly.
	for _, name := range []string{"logs.ndjson.zst", "spans.ndjson.zst", "metrics.ndjson.zst", "manifest.json"} {
		saved, err := os.ReadFile(filepath.Join(rtFixtureDir, name))
		if err != nil {
			t.Fatalf("reading saved %s: %v", name, err)
		}
		fresh, err := os.ReadFile(filepath.Join(freshDir, name))
		if err != nil {
			t.Fatalf("reading fresh %s: %v", name, err)
		}
		if !bytes.Equal(saved, fresh) {
			t.Errorf("fresh %s differs from the saved fixture (%d vs %d bytes) - the installed dtel writer no longer produces those bytes", name, len(fresh), len(saved))
		}
	}

	// The fresh report agrees with the saved one on capture status
	// and signal counts (timestamps differ by design).
	type rtReport struct {
		Capture string `json:"capture"`
		Logs    int    `json:"logs"`
		Spans   int    `json:"spans"`
		Metrics int    `json:"metrics"`
	}
	readReport := func(path string) rtReport {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading report %s: %v", path, err)
		}
		var r rtReport
		if err := json.Unmarshal(b, &r); err != nil {
			t.Fatalf("parsing report %s: %v", path, err)
		}
		return r
	}
	freshRep := readReport(reportPath)
	savedRep := readReport(filepath.Join(rtFixtureDir, "report.json"))
	if freshRep.Capture != "complete" {
		t.Errorf("fresh report capture = %q, want complete", freshRep.Capture)
	}
	if freshRep.Logs != savedRep.Logs || freshRep.Spans != savedRep.Spans || freshRep.Metrics != savedRep.Metrics {
		t.Errorf("fresh report counts logs/spans/metrics = %d/%d/%d, saved fixture has %d/%d/%d",
			freshRep.Logs, freshRep.Spans, freshRep.Metrics, savedRep.Logs, savedRep.Spans, savedRep.Metrics)
	}

	// (b) The fresh run reads through the driver with every surfaced
	// value equal to the derived OTLP input expectations.
	db, err := sql.Open("dtel", freshDir)
	if err != nil {
		t.Fatalf("sql.Open(fresh): %v", err)
	}
	defer db.Close()
	cov := newRtCoverage()
	expLogs := rtDeriveLogs(t, cov)
	expSpans := rtDeriveSpans(t, cov)
	expMetrics := rtDeriveMetrics(t, cov)
	rtCompareRows(t, "fresh logs", rtLogCols, expLogs, rtQueryRows(t, db, "logs", rtLogCols))
	rtCompareRows(t, "fresh spans", rtSpanCols, expSpans, rtQueryRows(t, db, "spans", rtSpanCols))
	rtCompareRows(t, "fresh metrics", rtMetricCols, expMetrics, rtQueryRows(t, db, "metrics", rtMetricCols))
	rtCheckRowOrder(t, db, "logs")
	rtCheckRowOrder(t, db, "spans")
	rtCheckRowOrder(t, db, "metrics")
}

// TestRoundTripSemconvAttrNames asserts semantic-conventions fidelity:
// the registry attribute names used in the captured inputs exist in
// the official registry (oracle: the semantic-conventions clone) and
// survive unchanged - exact case, exact value - inside the res/attr
// JSON columns of the driver output.
func TestRoundTripSemconvAttrNames(t *testing.T) {
	db := roundTripDB(t)

	t.Run("registry-oracle", func(t *testing.T) {
		dir := os.Getenv("SEMCONV_DIR")
		if dir == "" {
			t.Skip("semantic-conventions clone not available (set SEMCONV_DIR to its pinned checkout)")
		}
		if _, err := os.Stat(filepath.Join(dir, "model")); err != nil {
			t.Skipf("semantic-conventions clone not available at %s (set SEMCONV_DIR to override)", dir)
		}
		idRe := regexp.MustCompile(`(?m)^\s+- id: ([A-Za-z0-9_.]+)\s*$`)
		ids := map[string]string{}
		err := filepath.Walk(filepath.Join(dir, "model"), func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !strings.HasSuffix(path, "registry.yaml") {
				return nil
			}
			b, rerr := os.ReadFile(path)
			if rerr != nil {
				return nil
			}
			for _, m := range idRe.FindAllSubmatch(b, -1) {
				ids[string(m[1])] = path
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walking %s/model: %v", dir, err)
		}
		for _, name := range rtSemconvNames {
			if _, ok := ids[name]; !ok {
				t.Errorf("semconv name %q not declared in any registry.yaml under %s/model", name, dir)
			}
		}
		// The card cites model/service/registry.yaml for service.name
		// specifically; pin that file too.
		b, err := os.ReadFile(filepath.Join(dir, "model", "service", "registry.yaml"))
		if err != nil {
			t.Fatalf("reading model/service/registry.yaml: %v", err)
		}
		if !bytes.Contains(b, []byte("id: service.name")) {
			t.Errorf("model/service/registry.yaml does not declare id: service.name")
		}
	})

	t.Run("survival", func(t *testing.T) {
		type attrKey struct{ table, col, key string }
		cov := newRtCoverage()
		expIdx := map[attrKey][]any{}
		addRows := func(table string, rows []map[string]any) {
			for _, r := range rows {
				for _, col := range []string{"res", "attr"} {
					m, ok := r[col].(map[string]any)
					if !ok {
						continue
					}
					for _, name := range rtSemconvNames {
						if v, ok := m[name]; ok {
							k := attrKey{table, col, name}
							expIdx[k] = append(expIdx[k], v)
						}
					}
				}
			}
		}
		addRows("logs", rtDeriveLogs(t, cov))
		addRows("spans", rtDeriveSpans(t, cov))
		addRows("metrics", rtDeriveMetrics(t, cov))

		actIdx := map[attrKey][]any{}
		for _, table := range []string{"logs", "spans", "metrics"} {
			_, rows := queryAll(t, db, "SELECT res, attr FROM "+table)
			for _, r := range rows {
				for ci, col := range []string{"res", "attr"} {
					if r[ci] == nil {
						continue
					}
					s, ok := r[ci].(string)
					if !ok {
						t.Fatalf("%s.%s gave %T, want JSON text", table, col, r[ci])
					}
					m, _ := rtDecodeJSON(t, s).(map[string]any)
					if m == nil {
						continue
					}
					for _, name := range rtSemconvNames {
						if v, ok := m[name]; ok {
							k := attrKey{table, col, name}
							actIdx[k] = append(actIdx[k], v)
						}
					}
				}
			}
		}
		// Same key sets, and per key the value multisets must be equal
		// (exact case, exact value - rtJSONEqual).
		for k, expVals := range expIdx {
			actVals, ok := actIdx[k]
			if !ok {
				t.Errorf("semconv attribute %v (table %s column %s) missing from driver output", k.key, k.table, k.col)
				continue
			}
			if len(expVals) != len(actVals) {
				t.Errorf("semconv attribute %v: got %d values, want %d", k, len(actVals), len(expVals))
				continue
			}
			used := make([]bool, len(actVals))
			for _, e := range expVals {
				found := false
				for j, a := range actVals {
					if !used[j] && rtJSONEqual(e, a) {
						used[j] = true
						found = true
						break
					}
				}
				if !found {
					t.Errorf("semconv attribute %v: value %v not found in driver output %v", k, e, actVals)
				}
			}
		}
		for k := range actIdx {
			if _, ok := expIdx[k]; !ok {
				t.Errorf("unexpected semconv attribute %v in driver output (not in the inputs)", k)
			}
		}
		if len(expIdx) == 0 {
			t.Errorf("no semconv attributes derived from the inputs - fixture contract broken")
		}
	})
}

// TestRoundTripDroppedFieldsAbsent asserts decision 7's capture-level
// drops on the official-examples fixture, whose inputs DELIBERATELY
// CARRY the dropped fields (span events/links/traceState/flags and
// dropped*Count, metric descriptions, log observedTimeUnixNano and
// droppedAttributesCount, scope version and scope attributes): they
// have no columns, naming them fails with an unknown-column error,
// and their values appear in no surfaced column value. The driver
// cannot expose what dtel never stored.
func TestRoundTripDroppedFieldsAbsent(t *testing.T) {
	db := roundTripDB(t)

	dropped := map[string][]string{
		"logs": {"flags", "dropped_attributes_count", "droppedAttributesCount",
			"observed_time_unix_nano", "observedTimeUnixNano", "ts_source"},
		"spans": {"events", "links", "trace_state", "traceState", "flags",
			"dropped_attributes_count", "droppedAttributesCount",
			"dropped_events_count", "dropped_links_count"},
		"metrics": {"description"},
	}
	for table, names := range dropped {
		r, err := db.Query("SELECT * FROM " + table)
		if err != nil {
			t.Fatalf("SELECT * FROM %s: %v", table, err)
		}
		cols, err := r.Columns()
		r.Close()
		if err != nil {
			t.Fatalf("Columns(%s): %v", table, err)
		}
		for _, n := range names {
			for _, c := range cols {
				if c == n {
					t.Errorf("%s: dropped field %q must not be a column (columns: %v)", table, n, cols)
				}
			}
			if _, err := db.Query("SELECT " + n + " FROM " + table); err == nil || !strings.Contains(err.Error(), "unknown column") {
				t.Errorf("SELECT %s FROM %s: err = %v, want an unknown-column error", n, table, err)
			}
		}
	}

	// Marker values that exist in the captured OTLP inputs but were
	// dropped by the dtel receiver must appear in NO surfaced value.
	markers := []string{
		// span events/links/traceState (spec-traces-augmented keeps the
		// official example's events and links verbatim)
		"event-with-attr", "span-event-attr-val", "span-link-attr-val",
		"evt-marker", "ts-marker-value",
		"0804020100000000000000000000000b", // link traceId (lowercased if surfaced)
		"0102040800000009",                 // link spanId
		// metric descriptions (proto-metrics and the augmentation)
		"augmented description dropped", "I am a Counter", "I am a Gauge",
		"I am a Histogram", "I am an Exponential Histogram",
		// log observedTimeUnixNano dropped when timeUnixNano is present
		"1581452774000000999",
		// instrumentation scope version and scope attributes (proto-*)
		"my.scope.attribute", "some scope attribute", "1.0.0",
	}
	for _, table := range []string{"logs", "spans", "metrics"} {
		_, rows := queryAll(t, db, "SELECT * FROM "+table)
		for _, r := range rows {
			for _, v := range r {
				s := rtValueString(v)
				for _, m := range markers {
					if strings.Contains(s, m) {
						t.Errorf("%s: dropped marker %q surfaced in column value %q", table, m, s)
					}
				}
			}
		}
	}
}

// rtValueString renders one scanned driver value as text for the
// marker-absence scan.
func rtValueString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	default:
		return fmt.Sprintf("%v", x)
	}
}
