package dtelsql

import (
	"database/sql"
	"strings"
	"testing"
)

// Card 19 (GOAL.md decision 7, wave D): the OTel data-model gaps dtel
// captures but the PoC did not expose are now columns - logs sev_num
// (SeverityNumber), name (EventName), scope (InstrumentationScope
// name); spans status_message (Status message), scope; metrics scope.
// These tests pin the new columns directly: values when present, NULL
// when absent, WHERE over them, the lazy field-level error policy
// (amended decision 4), and the ABSENCE of the capture-level drops
// decision 7 documents (fields dtel never stored, so no column may
// expose them even when a hand-written row carries them).
//
// Fixture matrix (testdata/sealed-otel-fields, provenance in
// testdata/README.md): every new field is present on some rows and
// absent on others. The original fixture covers sev_num/scope/
// status_message present with name absent on every log.

const otelFieldsDir = "testdata/sealed-otel-fields"

// TestOtelFieldsLogs pins the logs new columns over the otel-fields
// fixture: sev_num, name and scope, present and absent.
func TestOtelFieldsLogs(t *testing.T) {
	db := openDir(t, otelFieldsDir)
	cols, rows := queryAll(t, db, "SELECT ts_ns, sev, sev_num, name, scope FROM logs ORDER BY ts_ns")
	if strings.Join(cols, ",") != "ts_ns,sev,sev_num,name,scope" {
		t.Fatalf("Columns = %v", cols)
	}
	want := [][]any{
		{int64(1797076800400001000), "ERROR", int64(17), "payment.failed", "otel-scope"},
		// severityNumber 0 is omitted by dtel -> sev_num NULL; no eventName.
		{int64(1797076800400002000), "INFO", nil, nil, "otel-scope"},
		// eventName without any severity.
		{int64(1797076800400003000), nil, nil, "only.name", "otel-scope"},
		// scopeLogs entry without a scope; severityNumber without text.
		{int64(1797076800400004000), nil, int64(9), nil, nil},
	}
	if len(rows) != len(want) {
		t.Fatalf("got %d rows, want %d", len(rows), len(want))
	}
	for i := range want {
		for j := range want[i] {
			if rows[i][j] != want[i][j] {
				t.Errorf("row %d col %d = %v (%T), want %v", i+1, j, rows[i][j], rows[i][j], want[i][j])
			}
		}
	}
}

// TestOtelFieldsSpans pins the spans new columns: status_message and
// scope, present and absent.
func TestOtelFieldsSpans(t *testing.T) {
	db := openDir(t, otelFieldsDir)
	_, rows := queryAll(t, db, "SELECT name, status, status_message, scope FROM spans ORDER BY ts_ns")
	want := [][]any{
		{"otel-op-error", "ERROR", "bad things", "otel-scope"},
		{"otel-op-ok", "OK", nil, "otel-scope"},
		{"otel-op-noscope", "UNSET", nil, nil},
	}
	if len(rows) != len(want) {
		t.Fatalf("got %d rows, want %d", len(rows), len(want))
	}
	for i := range want {
		for j := range want[i] {
			if rows[i][j] != want[i][j] {
				t.Errorf("row %d col %d = %v (%T), want %v", i+1, j, rows[i][j], rows[i][j], want[i][j])
			}
		}
	}
}

// TestOtelFieldsMetrics pins the metrics scope column, present and
// absent.
func TestOtelFieldsMetrics(t *testing.T) {
	db := openDir(t, otelFieldsDir)
	_, rows := queryAll(t, db, "SELECT name, scope FROM metrics ORDER BY name")
	want := [][]any{
		{"otel.gauge", "otel-scope"},
		{"otel.noscope", nil},
	}
	if len(rows) != len(want) {
		t.Fatalf("got %d rows, want %d", len(rows), len(want))
	}
	for i := range want {
		for j := range want[i] {
			if rows[i][j] != want[i][j] {
				t.Errorf("row %d col %d = %v (%T), want %v", i+1, j, rows[i][j], rows[i][j], want[i][j])
			}
		}
	}
}

// TestOtelFieldsWhere pins WHERE over the new columns on the
// otel-fields fixture: severity range queries (the doc/10 gap 1
// motivation), event-name and scope filters, and IS NULL / IS NOT NULL
// on each new column.
func TestOtelFieldsWhere(t *testing.T) {
	db := openDir(t, otelFieldsDir)

	// WARN-and-above severity range: sev_num >= 13.
	_, rows := queryAll(t, db, "SELECT ts_ns FROM logs WHERE sev_num >= 13 ORDER BY ts_ns")
	if len(rows) != 1 || rows[0][0] != int64(1797076800400001000) {
		t.Errorf("sev_num >= 13: rows = %v", rows)
	}
	// sev_num IS NULL selects the severityNumber-0 row and the
	// no-severity row.
	_, rows = queryAll(t, db, "SELECT ts_ns FROM logs WHERE sev_num IS NULL ORDER BY ts_ns")
	if len(rows) != 2 || rows[0][0] != int64(1797076800400002000) || rows[1][0] != int64(1797076800400003000) {
		t.Errorf("sev_num IS NULL: rows = %v", rows)
	}
	// Event name equality and absence.
	_, rows = queryAll(t, db, "SELECT ts_ns FROM logs WHERE name = 'payment.failed'")
	if len(rows) != 1 || rows[0][0] != int64(1797076800400001000) {
		t.Errorf("name = 'payment.failed': rows = %v", rows)
	}
	_, rows = queryAll(t, db, "SELECT ts_ns FROM logs WHERE name IS NOT NULL ORDER BY ts_ns")
	if len(rows) != 2 {
		t.Errorf("name IS NOT NULL: rows = %v", rows)
	}
	// Scope filter across signals.
	_, rows = queryAll(t, db, "SELECT ts_ns FROM logs WHERE scope = 'otel-scope' ORDER BY ts_ns")
	if len(rows) != 3 {
		t.Errorf("logs scope = 'otel-scope': rows = %v", rows)
	}
	_, rows = queryAll(t, db, "SELECT name FROM spans WHERE scope IS NULL")
	if len(rows) != 1 || rows[0][0] != "otel-op-noscope" {
		t.Errorf("spans scope IS NULL: rows = %v", rows)
	}
	_, rows = queryAll(t, db, "SELECT name FROM metrics WHERE scope = 'otel-scope'")
	if len(rows) != 1 || rows[0][0] != "otel.gauge" {
		t.Errorf("metrics scope = 'otel-scope': rows = %v", rows)
	}
	// Status message filter.
	_, rows = queryAll(t, db, "SELECT name FROM spans WHERE status_message IS NOT NULL")
	if len(rows) != 1 || rows[0][0] != "otel-op-error" {
		t.Errorf("status_message IS NOT NULL: rows = %v", rows)
	}
}

// TestOtelFieldsNullScans pins that the new nullable columns scan into
// sql.NullString / sql.NullInt64 as valid when set and invalid when
// absent, on both fixtures.
func TestOtelFieldsNullScans(t *testing.T) {
	db := openDir(t, otelFieldsDir)

	var ni sql.NullInt64
	queryOne(t, db, "SELECT sev_num FROM logs WHERE ts_ns = 1797076800400001000", &ni)
	if !ni.Valid || ni.Int64 != 17 {
		t.Errorf("sev_num set: %+v, want valid 17", ni)
	}
	queryOne(t, db, "SELECT sev_num FROM logs WHERE ts_ns = 1797076800400002000", &ni)
	if ni.Valid {
		t.Errorf("sev_num absent (severityNumber 0): %+v, want invalid", ni)
	}

	var ns sql.NullString
	queryOne(t, db, "SELECT name FROM logs WHERE ts_ns = 1797076800400001000", &ns)
	if !ns.Valid || ns.String != "payment.failed" {
		t.Errorf("name set: %+v, want valid payment.failed", ns)
	}
	queryOne(t, db, "SELECT name FROM logs WHERE ts_ns = 1797076800400002000", &ns)
	if ns.Valid {
		t.Errorf("name absent: %+v, want invalid", ns)
	}
	queryOne(t, db, "SELECT scope FROM logs WHERE ts_ns = 1797076800400004000", &ns)
	if ns.Valid {
		t.Errorf("scope absent: %+v, want invalid", ns)
	}
	queryOne(t, db, "SELECT status_message FROM spans WHERE name = 'otel-op-ok'", &ns)
	if ns.Valid {
		t.Errorf("status_message absent: %+v, want invalid", ns)
	}

	// The original fixture: sev_num/scope set, name NULL on every log.
	orig := openFixture(t)
	queryOne(t, orig, "SELECT sev_num FROM logs WHERE row_order = 1", &ni)
	if !ni.Valid || ni.Int64 != 17 {
		t.Errorf("original fixture sev_num: %+v, want valid 17", ni)
	}
	queryOne(t, orig, "SELECT name FROM logs WHERE row_order = 1", &ns)
	if ns.Valid {
		t.Errorf("original fixture name: %+v, want invalid (no eventName)", ns)
	}
	queryOne(t, orig, "SELECT scope FROM logs WHERE row_order = 1", &ns)
	if !ns.Valid || ns.String != "billing" {
		t.Errorf("original fixture scope: %+v, want valid billing", ns)
	}
}

// TestOtelFieldsWrongTypeLazy pins the amended decision 4 policy for
// the new columns: a wrong-typed field fails the query naming file,
// line and column WHEN THE COLUMN IS READ, and a query that never
// references the column stays lazy and succeeds (D21/D26).
func TestOtelFieldsWrongTypeLazy(t *testing.T) {
	cases := []struct {
		name  string
		sig   string
		line  string
		query string
		want  string
	}{
		{
			name:  "sev_num as string",
			sig:   "log",
			line:  `{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{},"sev_num":"17"}`,
			query: "SELECT sev_num FROM logs",
			want:  "column sev_num: expected a number, got string",
		},
		{
			name:  "sev_num non-integer",
			sig:   "log",
			line:  `{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{},"sev_num":1.5}`,
			query: "SELECT sev_num FROM logs",
			want:  "column sev_num: parsing",
		},
		{
			name:  "name as number",
			sig:   "log",
			line:  `{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{},"name":5}`,
			query: "SELECT name FROM logs",
			want:  "column name: expected a string, got number",
		},
		{
			name:  "scope as object",
			sig:   "log",
			line:  `{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{},"scope":{"name":"x"}}`,
			query: "SELECT scope FROM logs",
			want:  "column scope: expected a string, got object",
		},
		{
			name:  "status_message as number",
			sig:   "span",
			line:  `{"v":1,"signal":"span","ts":"1797076800000005000","res":{},"attr":{},"status_message":5}`,
			query: "SELECT status_message FROM spans",
			want:  "column status_message: expected a string, got number",
		},
		{
			name:  "metric scope as number",
			sig:   "metric",
			line:  `{"v":1,"signal":"metric","ts":"1797076800000001000","res":{},"attr":{},"name":"m","kind":"gauge","unit":"1","scope":5}`,
			query: "SELECT scope FROM metrics",
			want:  "column scope: expected a string, got number",
		},
	}
	lazyQuery := map[string]string{
		"log":    "SELECT ts_ns FROM logs",
		"span":   "SELECT ts_ns FROM spans",
		"metric": "SELECT ts_ns FROM metrics",
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeRun(t, map[string]string{tc.sig: tc.line + "\n"})
			db := openDir(t, dir)
			r, err := db.Query(tc.query)
			if err != nil {
				t.Fatalf("Query: %v", err)
			}
			defer r.Close()
			for r.Next() {
			}
			err = r.Err()
			if err == nil {
				t.Fatal("expected malformed row error, got nil")
			}
			if !strings.Contains(err.Error(), "line 1") || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q (and line 1)", err, tc.want)
			}

			// Laziness: a query over the same row that never reads the
			// bad column succeeds (amended decision 4, D21).
			if _, rows := queryAll(t, db, lazyQuery[tc.sig]); len(rows) != 1 {
				t.Errorf("lazy query over the same row: got %d rows, want 1", len(rows))
			}
		})
	}
}

// TestOtelCaptureLevelDropsAbsent pins decision 7's capture-level
// drops: fields dtel never stored (metric description; span events,
// links, traceState, flags and dropped counts; log flags and
// droppedAttributesCount; observedTimeUnixNano provenance incl. the
// ts_source fallback marker) have NO driver column. Even a
// hand-written row carrying those fields must not surface them:
// SELECT * keeps its documented shape and naming any of them fails
// with an unknown-column error. The driver cannot expose what dtel
// never stored.
func TestOtelCaptureLevelDropsAbsent(t *testing.T) {
	// Hand-written rows carrying every dropped field, per signal.
	logLine := `{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{},"sev":"ERROR","sev_num":17,"name":"evt","scope":"s",` +
		`"flags":1,"droppedAttributesCount":3,"observedTimeUnixNano":"1797076800000000099","ts_source":"observed"}` + "\n"
	spanLine := `{"v":1,"signal":"span","ts":"1797076800000005000","res":{},"attr":{},"trace_id":"abcdef0123456789abcdef0123456789","span_id":"1234567890abcdef","name":"x","kind":"SERVER","status":"ERROR","status_message":"m","scope":"s",` +
		`"events":[{"name":"e"}],"links":[{"trace_id":"y"}],"traceState":"tz","flags":1,"droppedAttributesCount":2,"droppedEventsCount":1,"droppedLinksCount":1}` + "\n"
	metricLine := `{"v":1,"signal":"metric","ts":"1797076800000001000","res":{},"attr":{},"name":"m","kind":"gauge","unit":"1","scope":"s",` +
		`"description":"dropped by dtel"}` + "\n"
	dir := writeRun(t, map[string]string{"log": logLine, "span": spanLine, "metric": metricLine})
	db := openDir(t, dir)

	// SELECT * keeps the documented column lists (restated here
	// independently of logs.go/spans.go/metrics.go, like the
	// conformance mapping) - no dropped field appears as a column even
	// though the rows carry them.
	starCols := map[string][]string{
		"logs": {"run_id", "row_order", "ts_ns", "service", "sev", "trace_id", "span_id",
			"body", "res", "attr", "sev_num", "name", "scope"},
		"spans": {"run_id", "row_order", "ts_ns", "start_ts_ns", "duration_ns", "trace_id",
			"span_id", "parent_id", "name", "kind", "status", "service", "res", "attr",
			"status_message", "scope"},
		"metrics": {"run_id", "row_order", "ts_ns", "start_ts_ns", "name", "kind", "unit",
			"temporality", "monotonic", "flags", "val_int", "val_double", "val_text",
			"exemplars", "histogram", "exponential_histogram", "summary", "service", "res",
			"attr", "scope"},
	}
	for table, want := range starCols {
		cols, rows := queryAll(t, db, "SELECT * FROM "+table)
		if strings.Join(cols, ",") != strings.Join(want, ",") {
			t.Errorf("%s: SELECT * columns = %v, want %v", table, cols, want)
		}
		if len(rows) != 1 {
			t.Errorf("%s: got %d rows, want 1", table, len(rows))
		}
	}

	// Naming any dropped field fails with an unknown-column error.
	dropped := map[string][]string{
		"logs":    {"flags", "dropped_attributes_count", "droppedAttributesCount", "observed_time_unix_nano", "observedTimeUnixNano", "ts_source"},
		"spans":   {"events", "links", "trace_state", "traceState", "flags", "dropped_attributes_count", "dropped_events_count", "dropped_links_count"},
		"metrics": {"description"},
	}
	for table, cols := range dropped {
		for _, c := range cols {
			_, err := db.Query("SELECT " + c + " FROM " + table)
			if err == nil || !strings.Contains(err.Error(), "unknown column") {
				t.Errorf("SELECT %s FROM %s: err = %v, want an unknown-column error", c, table, err)
			}
		}
	}

	// The captured fields on the same rows still read correctly.
	_, rows := queryAll(t, db, "SELECT sev_num, name, scope FROM logs")
	if len(rows) != 1 || rows[0][0] != int64(17) || rows[0][1] != "evt" || rows[0][2] != "s" {
		t.Errorf("logs new columns on the drop-carrying row = %v", rows)
	}
	_, rows = queryAll(t, db, "SELECT status_message, scope FROM spans")
	if len(rows) != 1 || rows[0][0] != "m" || rows[0][1] != "s" {
		t.Errorf("spans new columns on the drop-carrying row = %v", rows)
	}
	_, rows = queryAll(t, db, "SELECT scope FROM metrics")
	if len(rows) != 1 || rows[0][0] != "s" {
		t.Errorf("metrics scope on the drop-carrying row = %v", rows)
	}
}
