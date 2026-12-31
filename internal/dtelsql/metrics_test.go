package dtelsql

import (
	"database/sql"
	"strings"
	"testing"
)

// TestSelectStarMetrics is the card 10 metrics table check through
// database/sql: SELECT * FROM metrics returns the 4 fixture rows in
// the fixed 20-column order (plus scope appended at the END by card
// 19, decision 7) with the val typing of GOAL.md decision 1.
func TestSelectStarMetrics(t *testing.T) {
	db := openFixture(t)
	cols, rows := queryAll(t, db, "SELECT * FROM metrics")

	wantCols := []string{
		"run_id", "row_order", "ts_ns", "start_ts_ns", "name", "kind",
		"unit", "temporality", "monotonic", "flags", "val_int",
		"val_double", "val_text", "exemplars", "histogram",
		"exponential_histogram", "summary", "service", "res", "attr",
		"scope",
	}
	if strings.Join(cols, ",") != strings.Join(wantCols, ",") {
		t.Fatalf("Columns = %v, want %v", cols, wantCols)
	}
	if len(rows) != 4 {
		t.Fatalf("got %d rows, want 4", len(rows))
	}

	// Row 1: gauge "orders", int point val as string above 2^53.
	r1 := rows[0]
	if r1[0] != "sealed-logs-spans-metrics" || r1[1] != int64(1) {
		t.Errorf("run_id/row_order = %v/%v", r1[0], r1[1])
	}
	if r1[2] != int64(1797076800000001000) {
		t.Errorf("ts_ns = %v (%T)", r1[2], r1[2])
	}
	if r1[3] != nil {
		t.Errorf("start_ts_ns = %v, want NULL", r1[3])
	}
	if r1[4] != "orders" || r1[5] != "gauge" || r1[6] != "1" {
		t.Errorf("name/kind/unit = %v/%v/%v", r1[4], r1[5], r1[6])
	}
	if r1[10] != int64(9007199254740993) {
		t.Errorf("val_int = %v (%T), want int64(9007199254740993)", r1[10], r1[10])
	}
	if r1[11] != nil || r1[12] != nil {
		t.Errorf("val_double/val_text = %v/%v, want NULL/NULL", r1[11], r1[12])
	}
	if r1[17] != "checkout" {
		t.Errorf("service = %v", r1[17])
	}

	// Row 2: sum "payments.total", double point, monotonic cumulative.
	r2 := rows[1]
	if r2[4] != "payments.total" || r2[5] != "sum" || r2[6] != "USD" {
		t.Errorf("name/kind/unit = %v/%v/%v", r2[4], r2[5], r2[6])
	}
	if r2[7] != "cumulative" {
		t.Errorf("temporality = %v", r2[7])
	}
	if r2[8] != true {
		t.Errorf("monotonic = %v (%T), want true", r2[8], r2[8])
	}
	if r2[11] != 42.5 {
		t.Errorf("val_double = %v (%T), want 42.5", r2[11], r2[11])
	}
	if r2[10] != nil || r2[12] != nil {
		t.Errorf("val_int/val_text = %v/%v, want NULL/NULL", r2[10], r2[12])
	}

	// Row 3: gauge "conversion.ratio", non-finite double as string.
	r3 := rows[2]
	if r3[4] != "conversion.ratio" || r3[6] != "" {
		t.Errorf("name/unit = %v/%q", r3[4], r3[6])
	}
	if r3[12] != "NaN" {
		t.Errorf("val_text = %v, want NaN", r3[12])
	}
	if r3[10] != nil || r3[11] != nil {
		t.Errorf("val_int/val_double = %v/%v, want NULL/NULL", r3[10], r3[11])
	}

	// Row 4: histogram "payment.duration": all val_* NULL, raw
	// protojson in the histogram column.
	r4 := rows[3]
	if r4[4] != "payment.duration" || r4[5] != "histogram" || r4[6] != "s" {
		t.Errorf("name/kind/unit = %v/%v/%v", r4[4], r4[5], r4[6])
	}
	if r4[10] != nil || r4[11] != nil || r4[12] != nil {
		t.Errorf("val_* = %v/%v/%v, want all NULL for a distribution point", r4[10], r4[11], r4[12])
	}
	wantHist := `{"bucketCounts":["1","2","0"],"count":"3","explicitBounds":[0.1,0.5],"sum":0.9,"timeUnixNano":"1797076800000001000"}`
	if r4[14] != wantHist {
		t.Errorf("histogram = %v, want %v", r4[14], wantHist)
	}
	if r4[15] != nil || r4[16] != nil {
		t.Errorf("exponential_histogram/summary = %v/%v, want NULL/NULL", r4[15], r4[16])
	}

	// Card 19 column: every fixture metric carries scope "billing".
	for i, r := range rows {
		if r[20] != "billing" {
			t.Errorf("row %d scope = %v, want billing", i+1, r[20])
		}
	}
}

// TestValTypingExactlyOneSet: the decision-1 invariant over the
// fixture - exactly one of val_int/val_double/val_text is set per
// gauge/sum row, and all three are NULL for the histogram row.
func TestValTypingExactlyOneSet(t *testing.T) {
	db := openFixture(t)
	_, rows := queryAll(t, db, "SELECT name, kind, val_int, val_double, val_text FROM metrics ORDER BY row_order")
	if len(rows) != 4 {
		t.Fatalf("got %d rows, want 4", len(rows))
	}
	for _, r := range rows {
		set := 0
		for _, v := range r[2:5] {
			if v != nil {
				set++
			}
		}
		want := 1
		if r[1] == "histogram" {
			want = 0
		}
		if set != want {
			t.Errorf("row %v (kind %v): %d val_* set, want %d", r[0], r[1], set, want)
		}
	}
}

// metricLine builds one synthetic metric NDJSON line: the envelope
// fields plus the given extra fields (each starting with a comma).
func metricLine(extra string) string {
	return `{"v":1,"signal":"metric","ts":"1797076800000001000","res":{},"attr":{},"name":"m","kind":"gauge","unit":"1"` + extra + `}` + "\n"
}

// queryMetricVal runs a query over a single synthetic metric row and
// returns the one result row.
func queryMetricVal(t *testing.T, line, query string) []any {
	t.Helper()
	dir := writeRun(t, map[string]string{"metric": line})
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	_, rows := queryAll(t, db, query)
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1", len(rows))
	}
	return rows[0]
}

// TestValTypingRules covers every val typing rule of decision D32 on
// synthetic rows: int strings (incl. above 2^53 and int64 limits),
// doubles (incl. integral JSON numbers), the non-finite strings, and
// the distribution shapes.
func TestValTypingRules(t *testing.T) {
	const valCols = "SELECT val_int, val_double, val_text FROM metrics"
	cases := []struct {
		name                string
		extra               string
		wantInt, wantDouble any
		wantText            any
	}{
		{"int string", `,"val":"42"`, int64(42), nil, nil},
		{"negative int string", `,"val":"-7"`, int64(-7), nil, nil},
		{"int string above 2^53", `,"val":"9007199254740993"`, int64(9007199254740993), nil, nil},
		{"int string max int64", `,"val":"9223372036854775807"`, int64(9223372036854775807), nil, nil},
		{"int string min int64", `,"val":"-9223372036854775808"`, int64(-9223372036854775808), nil, nil},
		{"double", `,"val":42.5`, nil, 42.5, nil},
		{"integral JSON number is a double", `,"val":42`, nil, float64(42), nil},
		{"negative double", `,"val":-0.5`, nil, -0.5, nil},
		{"NaN string", `,"val":"NaN"`, nil, nil, "NaN"},
		{"+Inf string", `,"val":"+Inf"`, nil, nil, "+Inf"},
		{"-Inf string", `,"val":"-Inf"`, nil, nil, "-Inf"},
		{"histogram point", `,"histogram":{"count":"3","bucketCounts":["1","2"]}` + `,"kind":"histogram"`, nil, nil, nil},
		{"exponential histogram point", `,"exponential_histogram":{"count":"2"}`, nil, nil, nil},
		{"summary point", `,"summary":{"count":"5"}`, nil, nil, nil},
		{"no val and no distribution (lenient)", ``, nil, nil, nil},
		{"explicit JSON null val", `,"val":null`, nil, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := queryMetricVal(t, metricLine(tc.extra), valCols)
			if row[0] != tc.wantInt || row[1] != tc.wantDouble || row[2] != tc.wantText {
				t.Errorf("val_int/val_double/val_text = %v/%v/%v, want %v/%v/%v",
					row[0], row[1], row[2], tc.wantInt, tc.wantDouble, tc.wantText)
			}
		})
	}
}

// TestValTypingDistributionColumns: distribution points carry the raw
// protojson object in the matching TEXT column and nowhere else.
func TestValTypingDistributionColumns(t *testing.T) {
	row := queryMetricVal(t, metricLine(`,"histogram":{"count":"3","bucketCounts":["1","2","0"]}`),
		"SELECT histogram, exponential_histogram, summary, exemplars FROM metrics")
	want := `{"bucketCounts":["1","2","0"],"count":"3"}`
	if row[0] != want {
		t.Errorf("histogram = %v, want %v", row[0], want)
	}
	if row[1] != nil || row[2] != nil || row[3] != nil {
		t.Errorf("exponential_histogram/summary/exemplars = %v/%v/%v, want all NULL", row[1], row[2], row[3])
	}

	row = queryMetricVal(t, metricLine(`,"summary":{"count":"5","quantileValues":[{"quantile":0.5,"value":1.5}]}`),
		"SELECT histogram, exponential_histogram, summary FROM metrics")
	if row[2] != `{"count":"5","quantileValues":[{"quantile":0.5,"value":1.5}]}` {
		t.Errorf("summary = %v", row[2])
	}
	if row[0] != nil || row[1] != nil {
		t.Errorf("histogram/exponential_histogram = %v/%v, want NULL/NULL", row[0], row[1])
	}
}

// TestMetricExemplarsColumn: exemplars are exposed as raw JSON TEXT.
func TestMetricExemplarsColumn(t *testing.T) {
	row := queryMetricVal(t, metricLine(`,"exemplars":[{"ts":"1797076800000001000","val":"9007199254740993","trace_id":"abcdef0123456789abcdef0123456789"}]`),
		"SELECT exemplars FROM metrics")
	// Object keys are sorted by encoding/json (D17).
	want := `[{"trace_id":"abcdef0123456789abcdef0123456789","ts":"1797076800000001000","val":"9007199254740993"}]`
	if row[0] != want {
		t.Errorf("exemplars = %v, want %v", row[0], want)
	}
}

// TestMetricScalarColumns: start_ts_ns, temporality, monotonic, flags
// and service read through the shared field readers.
func TestMetricScalarColumns(t *testing.T) {
	row := queryMetricVal(t, metricLine(`,"start_ts":"1797076800000000500","temporality":"delta","monotonic":false,"flags":1,"service":"checkout","kind":"sum"`),
		"SELECT start_ts_ns, temporality, monotonic, flags, service FROM metrics")
	if row[0] != int64(1797076800000000500) {
		t.Errorf("start_ts_ns = %v (%T)", row[0], row[0])
	}
	if row[1] != "delta" {
		t.Errorf("temporality = %v", row[1])
	}
	if row[2] != false {
		t.Errorf("monotonic = %v (%T), want false", row[2], row[2])
	}
	if row[3] != int64(1) {
		t.Errorf("flags = %v (%T), want int64(1)", row[3], row[3])
	}
	if row[4] != "checkout" {
		t.Errorf("service = %v", row[4])
	}
}

// TestMetricsMalformedRows: off-format metric fields fail the query
// naming file, line and the offending data (GOAL.md decision 4). The
// query must reference the offending column: column values are
// computed lazily (D21), so a query that never reads val_* does not
// trip the val typing rules.
func TestMetricsMalformedRows(t *testing.T) {
	cases := []struct {
		name  string
		extra string
		query string
		want  string
	}{
		{
			name:  "val string out of int64 range",
			extra: `,"val":"9223372036854775808"`,
			query: "SELECT val_int FROM metrics",
			want:  "neither an int64 decimal",
		},
		{
			name:  "val garbage string",
			extra: `,"val":"abc"`,
			query: "SELECT val_text FROM metrics",
			want:  "neither an int64 decimal",
		},
		{
			name:  "val numeric string that is not an int",
			extra: `,"val":"42.5"`,
			query: "SELECT val_double FROM metrics",
			want:  "neither an int64 decimal",
		},
		{
			name:  "val wrong JSON type",
			extra: `,"val":true`,
			query: "SELECT val_int FROM metrics",
			want:  "expected a string or a number",
		},
		{
			name:  "val number out of float64 range",
			extra: `,"val":1e999`,
			query: "SELECT val_double FROM metrics",
			want:  "not a valid float64",
		},
		{
			name:  "val alongside a distribution object",
			extra: `,"val":"42","histogram":{"count":"3"}`,
			query: "SELECT val_int FROM metrics",
			want:  "both \"val\" and a distribution object",
		},
		{
			name:  "histogram not an object",
			extra: `,"histogram":[1,2]`,
			query: "SELECT histogram FROM metrics",
			want:  "column histogram: expected a JSON object, got array",
		},
		{
			name:  "exemplars not an array",
			extra: `,"exemplars":{"x":1}`,
			query: "SELECT exemplars FROM metrics",
			want:  "column exemplars: expected a JSON array, got object",
		},
		{
			name:  "flags not a number",
			extra: `,"flags":"1"`,
			query: "SELECT flags FROM metrics",
			want:  "column flags: expected a number, got string",
		},
		{
			name:  "flags non-integer number",
			extra: `,"flags":1.5`,
			query: "SELECT flags FROM metrics",
			want:  "column flags: parsing",
		},
		{
			name:  "monotonic not a bool",
			extra: `,"monotonic":"true"`,
			query: "SELECT monotonic FROM metrics",
			want:  "column monotonic: expected a boolean, got string",
		},
		{
			name:  "start_ts unparseable",
			extra: `,"start_ts":"abc"`,
			query: "SELECT start_ts_ns FROM metrics",
			want:  "column start_ts_ns: parsing",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeRun(t, map[string]string{"metric": metricLine(tc.extra)})
			db, err := sql.Open("dtel", dir)
			if err != nil {
				t.Fatalf("sql.Open: %v", err)
			}
			defer db.Close()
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
			if !strings.Contains(err.Error(), "metrics.ndjson.zst") ||
				!strings.Contains(err.Error(), "line 1") ||
				!strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q (and file/line)", err, tc.want)
			}
		})
	}
}

// TestMetricsLazyValTyping documents the lazy consequence of D21/D32:
// a query that never references the val_* or distribution columns does
// not trip the val typing rules, even on a contradictory row.
func TestMetricsLazyValTyping(t *testing.T) {
	dir := writeRun(t, map[string]string{"metric": metricLine(`,"val":"42","histogram":{"count":"3"}`)})
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	_, rows := queryAll(t, db, "SELECT name, kind FROM metrics")
	if len(rows) != 1 || rows[0][0] != "m" {
		t.Errorf("rows = %v, want one [m gauge]", rows)
	}
}

// TestMetricsColumnTypes: the column type metadata of the metrics
// table, incl. the three val_* types of decision 1 (D27).
func TestMetricsColumnTypes(t *testing.T) {
	db := openFixture(t)
	r, err := db.Query("SELECT * FROM metrics")
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer r.Close()
	cts, err := r.ColumnTypes()
	if err != nil {
		t.Fatalf("ColumnTypes: %v", err)
	}
	want := map[string]struct {
		scan     string
		dbType   string
		nullable bool
	}{
		"run_id":                {"string", "TEXT", false},
		"row_order":             {"int64", "BIGINT", false},
		"ts_ns":                 {"int64", "BIGINT", false},
		"start_ts_ns":           {"int64", "BIGINT", true},
		"name":                  {"string", "TEXT", false},
		"kind":                  {"string", "TEXT", false},
		"unit":                  {"string", "TEXT", false},
		"temporality":           {"string", "TEXT", true},
		"monotonic":             {"bool", "BOOL", true},
		"flags":                 {"int64", "BIGINT", true},
		"val_int":               {"int64", "BIGINT", true},
		"val_double":            {"float64", "DOUBLE", true},
		"val_text":              {"string", "TEXT", true},
		"exemplars":             {"string", "TEXT", true},
		"histogram":             {"string", "TEXT", true},
		"exponential_histogram": {"string", "TEXT", true},
		"summary":               {"string", "TEXT", true},
		"service":               {"string", "TEXT", true},
		"res":                   {"string", "TEXT", false},
		"attr":                  {"string", "TEXT", false},
		"scope":                 {"string", "TEXT", true},
	}
	if len(cts) != len(want) {
		t.Fatalf("got %d column types, want %d", len(cts), len(want))
	}
	for _, ct := range cts {
		w, ok := want[ct.Name()]
		if !ok {
			t.Errorf("unexpected column %q", ct.Name())
			continue
		}
		if ct.ScanType() == nil || ct.ScanType().Name() != w.scan {
			t.Errorf("column %s: ScanType = %v, want %s", ct.Name(), ct.ScanType(), w.scan)
		}
		if ct.DatabaseTypeName() != w.dbType {
			t.Errorf("column %s: DatabaseTypeName = %q, want %q", ct.Name(), ct.DatabaseTypeName(), w.dbType)
		}
		nullable, ok := ct.Nullable()
		if !ok || nullable != w.nullable {
			t.Errorf("column %s: Nullable = %v,%v, want %v,true", ct.Name(), nullable, ok, w.nullable)
		}
	}
}

// TestParserAcceptsMetrics: the parser whitelist covers the metrics
// table since card 10.
func TestParserAcceptsMetrics(t *testing.T) {
	p, err := planQuery("SELECT name, val_int FROM metrics WHERE kind = 'gauge' ORDER BY ts_ns DESC LIMIT 10")
	if err != nil {
		t.Fatalf("planQuery: %v", err)
	}
	if p.table != "metrics" {
		t.Errorf("table = %q, want metrics", p.table)
	}
	if strings.Join(p.columns, ",") != "name,val_int" {
		t.Errorf("columns = %v", p.columns)
	}
	if _, err := planQuery("SELECT nosuch FROM metrics"); err == nil ||
		!strings.Contains(err.Error(), `unknown column "nosuch" for table "metrics"`) {
		t.Errorf("unknown metrics column: err = %v", err)
	}
}

// TestMetricsWhereOnValColumns: WHERE works over the typed val_*
// columns with their natural types (int64 vs float64 vs string).
func TestMetricsWhereOnValColumns(t *testing.T) {
	db := openFixture(t)

	// Numeric comparison on val_int keeps full int64 precision.
	_, rows := queryAll(t, db, "SELECT name FROM metrics WHERE val_int = 9007199254740993")
	if len(rows) != 1 || rows[0][0] != "orders" {
		t.Errorf("val_int = 9007199254740993: rows = %v", rows)
	}

	// Double comparison on val_double.
	_, rows = queryAll(t, db, "SELECT name FROM metrics WHERE val_double > 40")
	if len(rows) != 1 || rows[0][0] != "payments.total" {
		t.Errorf("val_double > 40: rows = %v", rows)
	}

	// String comparison on val_text.
	_, rows = queryAll(t, db, "SELECT name FROM metrics WHERE val_text = 'NaN'")
	if len(rows) != 1 || rows[0][0] != "conversion.ratio" {
		t.Errorf("val_text = 'NaN': rows = %v", rows)
	}

	// IS NULL selects the distribution point.
	_, rows = queryAll(t, db, "SELECT name FROM metrics WHERE val_int IS NULL AND val_double IS NULL AND val_text IS NULL")
	if len(rows) != 1 || rows[0][0] != "payment.duration" {
		t.Errorf("all val_* IS NULL: rows = %v", rows)
	}

	// Bool column.
	_, rows = queryAll(t, db, "SELECT name FROM metrics WHERE monotonic = TRUE")
	if len(rows) != 1 || rows[0][0] != "payments.total" {
		t.Errorf("monotonic = TRUE: rows = %v", rows)
	}
}
