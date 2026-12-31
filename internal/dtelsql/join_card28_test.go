package dtelsql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

// Card 28 (direction chain step 4, second half; doc/13-join-proposal.md
// delivery step 3): JOIN execution tests - the LEAD-A2 ON key whitelist
// at Prepare, the three motivating fixture examples, hash-index
// semantics (duplicates, NULL extension, cursor, ordering), WHERE on
// pairs, the LEAD-A3 budget (NewConnector, ErrJoinBudget, boundaries,
// fresh counter per execution), deterministic cancellation mid-build
// and mid-bucket, and error contexts (full right scan before the first
// pair, unread left tail, lazy non-key fields, per-side error wrapping).
//
// Card 29 adds the independent oracle, the LEAD-A4 metadata test, the
// prepared-reuse/concurrency race test and the measurements.

// joinRun writes a scratch sealed run from raw NDJSON signal contents.
func joinRun(t *testing.T, logs, spans string) string {
	t.Helper()
	signals := map[string]string{}
	if logs != "" {
		signals["log"] = logs
	}
	if spans != "" {
		signals["span"] = spans
	}
	return writeRun(t, signals)
}

// joinLogLine builds one log NDJSON line; ids are omitted when empty
// (NULL key components), and extra carries raw extra fields.
func joinLogLine(ts, sev, traceID, spanID, extra string) string {
	fields := []string{`"v":1`, `"signal":"log"`, fmt.Sprintf(`"ts":"%s"`, ts), `"res":{}`, `"attr":{}`}
	if sev != "" {
		fields = append(fields, fmt.Sprintf(`"sev":%q`, sev))
	}
	if traceID != "" {
		fields = append(fields, fmt.Sprintf(`"trace_id":%q`, traceID))
	}
	if spanID != "" {
		fields = append(fields, fmt.Sprintf(`"span_id":%q`, spanID))
	}
	if extra != "" {
		fields = append(fields, extra)
	}
	return "{" + strings.Join(fields, ",") + "}\n"
}

// joinSpanLine builds one span NDJSON line; ids are omitted when
// empty (NULL key components).
func joinSpanLine(ts, traceID, spanID, parentID, name, status, duration string) string {
	fields := []string{`"v":1`, `"signal":"span"`, fmt.Sprintf(`"ts":"%s"`, ts), `"res":{}`, `"attr":{}`}
	if traceID != "" {
		fields = append(fields, fmt.Sprintf(`"trace_id":%q`, traceID))
	}
	if spanID != "" {
		fields = append(fields, fmt.Sprintf(`"span_id":%q`, spanID))
	}
	if parentID != "" {
		fields = append(fields, fmt.Sprintf(`"parent_id":%q`, parentID))
	}
	if name != "" {
		fields = append(fields, fmt.Sprintf(`"name":%q`, name))
	}
	if status != "" {
		fields = append(fields, fmt.Sprintf(`"status":%q`, status))
	}
	if duration != "" {
		fields = append(fields, fmt.Sprintf(`"duration_ns":%q`, duration))
	}
	return "{" + strings.Join(fields, ",") + "}\n"
}

// openJoinDB opens a run directory through sql.OpenDB with an explicit
// join budget (card 28, LEAD-A3: NewConnector.dir, Options).
func openJoinDB(t *testing.T, dir string, budget int64) *sql.DB {
	t.Helper()
	c, err := NewConnector(dir, Options{JoinBudgetBytes: budget})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	db := sql.OpenDB(c)
	t.Cleanup(func() { db.Close() })
	return db
}

// joinQueryBothPaths runs the query on both paths and returns the two
// row sets, failing if they disagree.
func joinQueryBothPaths(t *testing.T, db *sql.DB, q string, args ...any) [][]any {
	t.Helper()
	cols, direct := queryAll(t, db, q, args...)
	st, err := db.Prepare(q)
	if err != nil {
		t.Fatalf("Prepare(%q): %v", q, err)
	}
	defer st.Close()
	rows, err := st.Query(args...)
	if err != nil {
		t.Fatalf("stmt.Query(%q): %v", q, err)
	}
	defer rows.Close()
	var prepared [][]any
	pcols, err := rows.Columns()
	if err != nil {
		t.Fatalf("Columns: %v", err)
	}
	for rows.Next() {
		vals := make([]any, len(pcols))
		dest := make([]any, len(pcols))
		for i := range vals {
			dest[i] = &vals[i]
		}
		if err := rows.Scan(dest...); err != nil {
			t.Fatalf("Scan: %v", err)
		}
		prepared = append(prepared, vals)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("prepared Rows.Err: %v", err)
	}
	if strings.Join(cols, ",") != strings.Join(pcols, ",") {
		t.Fatalf("path column mismatch: %v vs %v", cols, pcols)
	}
	if len(direct) != len(prepared) {
		t.Fatalf("path row-count mismatch for %q: direct %d, prepared %d", q, len(direct), len(prepared))
	}
	for i := range direct {
		if fmt.Sprintf("%v", direct[i]) != fmt.Sprintf("%v", prepared[i]) {
			t.Fatalf("path row %d mismatch for %q: direct %v, prepared %v", i, q, direct[i], prepared[i])
		}
	}
	return direct
}

// ---------------------------------------------------------------------------
// ON key whitelist at Prepare (LEAD-A2)
// ---------------------------------------------------------------------------

// TestJoinWhitelistRejections pins the LEAD-A2 ON key whitelist at
// Prepare on both paths: trace-only ON (with the second-key hint),
// span-only ON (with the trace_id hint), non-key columns, extra keys
// and mismatched pairs are ErrUnsupported; an unknown key column on
// its source stays an ordinary binding error; either orientation,
// conjunct order and grouping are accepted.
func TestJoinWhitelistRejections(t *testing.T) {
	db := openFixture(t)
	// Trace-only ON: ErrUnsupported plus the hint naming the missing
	// second key, on both paths, with identical error strings.
	for _, q := range []string{
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id",
		"SELECT l.row_order FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id",
		"SELECT c.name FROM spans c JOIN spans p ON c.trace_id = p.trace_id",
		"SELECT l.row_order FROM logs l JOIN spans s ON (l.trace_id = s.trace_id)",
	} {
		d := bindRunDirect(t, db, q)
		p := bindRunPrepared(t, db, q)
		for name, o := range map[string]bindOutcome{"direct": d, "prepared": p} {
			if o.err == nil || !errors.Is(o.err, ErrUnsupported) {
				t.Errorf("%s: %q: err = %v, want ErrUnsupported", name, q, o.err)
				continue
			}
			if !strings.Contains(o.err.Error(), "add the missing second key: span_id = span_id or parent_id = span_id") {
				t.Errorf("%s: %q: error lacks the second-key hint: %v", name, q, o.err)
			}
		}
		if d.err != nil && p.err != nil && d.err.Error() != p.err.Error() {
			t.Errorf("path mismatch for %q:\n  direct:   %q\n  prepared: %q", q, d.err, p.err)
		}
	}
	// Span-only ON: rejected with the trace_id hint (no accidental
	// cross-trace attribution).
	for _, q := range []string{
		"SELECT l.row_order FROM logs l JOIN spans s ON l.span_id = s.span_id",
		"SELECT c.name FROM spans c JOIN spans p ON c.parent_id = p.span_id",
	} {
		bindAssertUnsupportedBothPaths(t, db, q, "without a trace_id equality")
		d := bindRunDirect(t, db, q)
		if d.err == nil || !strings.Contains(d.err.Error(), "add the missing trace_id = trace_id key") {
			t.Errorf("%q: error lacks the trace_id hint: %v", q, d.err)
		}
	}
	// Non-key columns and mismatched pairs: outside the whitelist.
	for _, q := range []string{
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.service = s.service",
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.sev = s.status",
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.span_id AND l.span_id = s.trace_id",
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id AND l.service = s.service",
		"SELECT l.row_order FROM logs l JOIN spans s ON l.span_id = s.span_id AND l.span_id = s.parent_id",
	} {
		bindAssertUnsupportedBothPaths(t, db, q, "unsupported feature: ON")
	}
	// A repeated term keeps card 26's own rejection shape.
	bindAssertUnsupportedBothPaths(t, db,
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id AND l.trace_id = s.trace_id",
		"repeated ON term")
	// An unknown key column on its source stays an ordinary binding
	// error (logs has no parent_id), not an ErrUnsupported.
	bindAssertPlainErrorBothPaths(t, db,
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.parent_id = s.span_id",
		"unknown column")
	// Accepted orientations, conjunct orders and groupings all bind
	// and execute (fixture: log 1 matches charge, log 3 matches
	// refund; INNER yields 2 rows).
	for _, q := range []string{
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id",
		"SELECT l.row_order FROM logs l JOIN spans s ON s.trace_id = l.trace_id AND s.span_id = l.span_id",
		"SELECT l.row_order FROM logs l JOIN spans s ON l.span_id = s.span_id AND l.trace_id = s.trace_id",
		"SELECT l.row_order FROM logs l JOIN spans s ON (l.trace_id = s.trace_id) AND (l.span_id = s.span_id)",
		"SELECT l.row_order FROM logs l JOIN spans s ON ((l.span_id = s.span_id) AND (l.trace_id = s.trace_id))",
		"SELECT l.row_order FROM logs l INNER JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id",
	} {
		rows := joinQueryBothPaths(t, db, q)
		if len(rows) != 2 {
			t.Errorf("%q: %d rows, want 2", q, len(rows))
		}
	}
	// The self-join parent key in both orientations binds.
	for _, q := range []string{
		"SELECT c.name FROM spans c JOIN spans p ON c.trace_id = p.trace_id AND c.parent_id = p.span_id",
		"SELECT c.name FROM spans c JOIN spans p ON p.span_id = c.parent_id AND p.trace_id = c.trace_id",
		"SELECT c.name FROM spans c JOIN spans p ON c.trace_id = p.trace_id AND p.span_id = c.parent_id",
	} {
		rows := joinQueryBothPaths(t, db, q)
		if len(rows) != 1 || rows[0][0] != "refund" {
			t.Errorf("%q: rows = %v, want [[refund]]", q, rows)
		}
	}
}

// ---------------------------------------------------------------------------
// The three motivating examples (doc/13), exact, both paths
// ---------------------------------------------------------------------------

// TestJoinMotivatingExamples runs the proposal's three motivating
// queries over testdata/sealed-logs-spans-metrics and asserts the
// exact documented results on both paths (values verified against the
// fixture NDJSON with zstd -dc before encoding them here).
func TestJoinMotivatingExamples(t *testing.T) {
	db := openFixture(t)
	// (1) logs LEFT JOIN spans on both IDs: the error log belongs to
	// a span whose status is OK; the middle log has no trace context
	// and LEFT preserves it.
	rows := joinQueryBothPaths(t, db,
		"SELECT l.row_order, l.sev, s.name, s.status, s.duration_ns FROM logs AS l LEFT JOIN spans AS s ON l.trace_id = s.trace_id AND l.span_id = s.span_id ORDER BY l.row_order")
	want := [][]any{
		{int64(1), "ERROR", "charge", "ERROR", int64(4900)},
		{int64(2), "INFO", nil, nil, nil},
		{int64(3), "ERROR", "refund", "OK", int64(3000)},
	}
	if len(rows) != len(want) {
		t.Fatalf("example 1: %d rows, want %d: %v", len(rows), len(want), rows)
	}
	for i := range want {
		for j := range want[i] {
			if rows[i][j] != want[i][j] {
				t.Errorf("example 1 row %d col %d = %v (%T), want %v (%T)", i, j, rows[i][j], rows[i][j], want[i][j], want[i][j])
			}
		}
	}
	// INNER yields just rows 1 and 3.
	rows = joinQueryBothPaths(t, db,
		"SELECT l.row_order, l.sev, s.name, s.status, s.duration_ns FROM logs AS l JOIN spans AS s ON l.trace_id = s.trace_id AND l.span_id = s.span_id ORDER BY l.row_order")
	if len(rows) != 2 || rows[0][0] != int64(1) || rows[1][0] != int64(3) {
		t.Errorf("example 1 INNER: rows = %v, want row_orders 1 and 3", rows)
	}
	// (2) the unmatched-logs query returns row 2; with both IDs
	// required it returns only logs that have both IDs but no
	// partner (none in this fixture).
	rows = joinQueryBothPaths(t, db,
		"SELECT l.row_order, l.sev, l.body FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id WHERE s.row_order IS NULL")
	if len(rows) != 1 || rows[0][0] != int64(2) || rows[0][1] != "INFO" {
		t.Errorf("example 2: rows = %v, want row 2 INFO", rows)
	}
	rows = joinQueryBothPaths(t, db,
		"SELECT l.row_order FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id WHERE s.row_order IS NULL AND l.trace_id IS NOT NULL AND l.span_id IS NOT NULL")
	if len(rows) != 0 {
		t.Errorf("example 2 with both IDs: rows = %v, want none (every fixture log with both IDs has a partner)", rows)
	}
	// (3) the spans self-join parent query; LEFT keeps roots and
	// children with missing parents.
	rows = joinQueryBothPaths(t, db,
		"SELECT c.name, p.name, c.duration_ns, p.duration_ns FROM spans c INNER JOIN spans p ON c.trace_id = p.trace_id AND c.parent_id = p.span_id ORDER BY c.row_order")
	if len(rows) != 1 || rows[0][0] != "refund" || rows[0][1] != "charge" || rows[0][2] != int64(3000) || rows[0][3] != int64(4900) {
		t.Errorf("example 3: rows = %v, want [[refund charge 3000 4900]]", rows)
	}
	rows = joinQueryBothPaths(t, db,
		"SELECT c.name, p.name FROM spans c LEFT JOIN spans p ON c.trace_id = p.trace_id AND c.parent_id = p.span_id ORDER BY c.row_order")
	// charge is a root (no parent_id): NULL-extended; refund's parent
	// is charge.
	if len(rows) != 2 || rows[0][0] != "charge" || rows[0][1] != nil || rows[1][0] != "refund" || rows[1][1] != "charge" {
		t.Errorf("example 3 LEFT: rows = %v, want [[charge NULL] [refund charge]]", rows)
	}
}

// ---------------------------------------------------------------------------
// Index semantics: duplicates, NULL extension, cursor, ordering
// ---------------------------------------------------------------------------

// TestJoinDuplicateKeys pins the m x n duplicate semantics and the
// streaming cursor: duplicate composite keys on both sides yield all
// m*n pairs in left capture order then right capture order per key,
// and LIMIT can stop partway through a bucket.
func TestJoinDuplicateKeys(t *testing.T) {
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", "")+
			joinLogLine("1797076800000000002", "INFO", "T1", "S1", "")+
			joinLogLine("1797076800000000003", "WARN", "T2", "S9", ""),
		joinSpanLine("1797076800000000011", "T1", "S1", "", "a", "OK", "10")+
			joinSpanLine("1797076800000000012", "T1", "S1", "", "b", "ERROR", "20")+
			joinSpanLine("1797076800000000013", "T2", "S8", "", "c", "OK", "30"))
	db := openJoinDB(t, dir, 0)
	// 2 left x 2 right on (T1,S1) = 4 pairs; the T2 log matches
	// nothing (S9 vs S8). LEFT keeps it NULL-extended.
	rows := joinQueryBothPaths(t, db,
		"SELECT l.row_order, s.name FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	want := [][]any{
		{int64(1), "a"}, {int64(1), "b"},
		{int64(2), "a"}, {int64(2), "b"},
		{int64(3), nil},
	}
	if len(rows) != len(want) {
		t.Fatalf("duplicates: %d rows, want %d: %v", len(rows), len(want), rows)
	}
	for i := range want {
		if rows[i][0] != want[i][0] || rows[i][1] != want[i][1] {
			t.Errorf("duplicates row %d = %v, want %v", i, rows[i], want[i])
		}
	}
	// INNER drops the unmatched log.
	rows = joinQueryBothPaths(t, db,
		"SELECT l.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if len(rows) != 4 {
		t.Errorf("duplicates INNER: %d rows, want 4: %v", len(rows), rows)
	}
	// LIMIT stops partway through a bucket: the first 3 pairs are
	// (1,a), (1,b), (2,a) - the stop lands inside log 2's bucket.
	rows = joinQueryBothPaths(t, db,
		"SELECT l.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id LIMIT 3")
	if len(rows) != 3 || rows[0][0] != int64(1) || rows[1][0] != int64(1) || rows[2][0] != int64(2) || rows[2][1] != "a" {
		t.Errorf("LIMIT inside bucket: rows = %v, want [[1 a] [1 b] [2 a]]", rows)
	}
	// ORDER BY considers every survivor before LIMIT, and the stable
	// sort preserves capture order for ties: ordering by the constant
	// right status keeps the pair order.
	rows = joinQueryBothPaths(t, db,
		"SELECT l.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id ORDER BY s.status LIMIT 3")
	if len(rows) != 3 {
		t.Fatalf("ordered LIMIT: %d rows, want 3", len(rows))
	}
	// status OK sorts before ERROR ascending... 'ERROR' < 'OK' as
	// strings, so the ERROR span (b) rows come first, ties in capture
	// order: (1,b), (2,b), then the OK rows (1,a).
	if rows[0][1] != "b" || rows[1][1] != "b" || rows[2][1] != "a" {
		t.Errorf("ordered LIMIT rows = %v, want b,b,a (stable ties)", rows)
	}
}

// TestJoinNullKeys pins the NULL key rules: any NULL component means
// no match (including NULL against NULL), LEFT emits exactly one
// NULL-extended pair per unmatched left record, and empty strings are
// values under the TEXT rules.
func TestJoinNullKeys(t *testing.T) {
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "", "", "")+ // no IDs at all
			joinLogLine("1797076800000000002", "INFO", "T1", "", "")+ // trace only
			joinLogLine("1797076800000000003", "WARN", "", "S1", "")+ // span only
			joinLogLine("1797076800000000004", "DEBUG", "T1", "S1", "")+ // full key, no partner
			joinLogLine("1797076800000000005", "ERROR", "", "", `"trace_id":""`),
		joinSpanLine("1797076800000000011", "T1", "", "", "noparent", "OK", "10")+ // NULL span_id: skipped at build
			joinSpanLine("1797076800000000012", "T2", "S2", "", "other", "OK", "20"))
	db := openJoinDB(t, dir, 0)
	// No log matches anything: log 4's key (T1,S1) has no partner
	// (the T1 span has a NULL span_id and was skipped at build);
	// logs 1-3 have NULL components; log 5 carries explicit empty
	// strings, which are VALUES - but no span has empty IDs either.
	// LEFT emits exactly one NULL-extended pair per log.
	rows := joinQueryBothPaths(t, db,
		"SELECT l.row_order, s.name FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if len(rows) != 5 {
		t.Fatalf("NULL keys LEFT: %d rows, want 5 (one per log): %v", len(rows), rows)
	}
	for i, row := range rows {
		if row[0] != int64(i+1) || row[1] != nil {
			t.Errorf("NULL keys LEFT row %d = %v, want [%d NULL]", i, row, i+1)
		}
	}
	// INNER emits nothing.
	rows = joinQueryBothPaths(t, db,
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if len(rows) != 0 {
		t.Errorf("NULL keys INNER: rows = %v, want none", rows)
	}
	// Empty strings ARE values: a log and a span both carrying ""
	// IDs match each other (exact TEXT comparison).
	dirEmpty := joinRun(t,
		`{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{},"sev":"ERROR","trace_id":"","span_id":""}`+"\n",
		`{"v":1,"signal":"span","ts":"1797076800000000011","res":{},"attr":{},"trace_id":"","span_id":"","name":"empty","status":"OK"}`+"\n")
	db2 := openJoinDB(t, dirEmpty, 0)
	rows = joinQueryBothPaths(t, db2,
		"SELECT l.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if len(rows) != 1 || rows[0][1] != "empty" {
		t.Errorf("empty-string keys: rows = %v, want one match on the empty values", rows)
	}
}

// TestJoinEmptySignals pins that an empty index still follows the
// normal left scan and error policy: an unlisted right signal scans
// as zero rows, LEFT NULL-extends every left record, INNER yields
// none, and a bad left line still fails.
func TestJoinEmptySignals(t *testing.T) {
	// Right signal absent from the manifest entirely.
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", "")+
			joinLogLine("1797076800000000002", "INFO", "T1", "S1", ""),
		"")
	db := openJoinDB(t, dir, 0)
	rows := joinQueryBothPaths(t, db,
		"SELECT l.row_order, s.name FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if len(rows) != 2 || rows[0][1] != nil || rows[1][1] != nil {
		t.Errorf("empty right LEFT: rows = %v, want 2 NULL-extended", rows)
	}
	rows = joinQueryBothPaths(t, db,
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if len(rows) != 0 {
		t.Errorf("empty right INNER: rows = %v, want none", rows)
	}
	// Empty left signal: zero rows either way.
	dir2 := joinRun(t, "",
		joinSpanLine("1797076800000000011", "T1", "S1", "", "a", "OK", "10"))
	db2 := openJoinDB(t, dir2, 0)
	rows = joinQueryBothPaths(t, db2,
		"SELECT l.row_order, s.name FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if len(rows) != 0 {
		t.Errorf("empty left: rows = %v, want none", rows)
	}
	// A bad left line still fails the query even with an empty index
	// (the normal left scan error policy).
	dir3 := joinRun(t,
		"{\"v\":1,\"signal\":\"log\",\"ts\":123,\"res\":{},\"attr\":{}}\n",
		"")
	db3 := openJoinDB(t, dir3, 0)
	d := bindRunDirect(t, db3, "SELECT l.row_order FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if d.err == nil || !strings.Contains(d.err.Error(), "logs.ndjson.zst") {
		t.Errorf("bad left line with empty index: err = %v, want a logs.ndjson.zst error", d.err)
	}
}

// ---------------------------------------------------------------------------
// WHERE on pairs
// ---------------------------------------------------------------------------

// TestJoinWhereOnPairs pins that WHERE applies to each resulting pair
// including NULL extensions, that a matched pair rejected by WHERE
// never earns a synthetic unmatched replacement, and that placeholders
// keep working.
func TestJoinWhereOnPairs(t *testing.T) {
	db := openFixture(t)
	// WHERE s.status = 'ERROR' drops the unmatched log (NULL status
	// compares false) and the refund pair (status OK); only the
	// charge pair survives - and log 3 does NOT reappear as a
	// NULL-extended row.
	rows := joinQueryBothPaths(t, db,
		"SELECT l.row_order, s.name FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id WHERE s.status = 'ERROR'")
	if len(rows) != 1 || rows[0][0] != int64(1) || rows[0][1] != "charge" {
		t.Errorf("WHERE on pairs: rows = %v, want [[1 charge]]", rows)
	}
	// The same filter on the left side keeps all three logs.
	rows = joinQueryBothPaths(t, db,
		"SELECT l.row_order, s.name FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id WHERE l.sev = 'ERROR' ORDER BY l.row_order")
	if len(rows) != 2 || rows[0][0] != int64(1) || rows[1][0] != int64(3) {
		t.Errorf("left WHERE: rows = %v, want row_orders 1 and 3", rows)
	}
	// Placeholders in WHERE and LIMIT keep working on both paths.
	rows = joinQueryBothPaths(t, db,
		"SELECT l.row_order, s.name FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id WHERE s.status = ? ORDER BY l.row_order LIMIT ?",
		"OK", 5)
	if len(rows) != 1 || rows[0][0] != int64(3) || rows[0][1] != "refund" {
		t.Errorf("placeholder WHERE/LIMIT: rows = %v, want [[3 refund]]", rows)
	}
	// Attribute lookups compose on both sides of a pair.
	rows = joinQueryBothPaths(t, db,
		"SELECT l.row_order, attr(l.attr,'retry'), attr(s.attr,'amount') FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id ORDER BY l.row_order")
	if len(rows) != 3 {
		t.Fatalf("lookup join: %d rows, want 3", len(rows))
	}
	if rows[0][1] != "true" || rows[0][2] != "42.5" {
		t.Errorf("lookup join row 1 = %v, want [1 true 42.5]", rows[0])
	}
	if rows[1][1] != nil || rows[1][2] != nil {
		t.Errorf("lookup join row 2 = %v, want NULLs (unmatched)", rows[1])
	}
	if rows[2][1] != nil || rows[2][2] != nil {
		t.Errorf("lookup join row 3 = %v, want [3 NULL NULL] (refund attr is {})", rows[2])
	}
}

// ---------------------------------------------------------------------------
// Budget (LEAD-A3)
// ---------------------------------------------------------------------------

// joinExecWhiteBox runs one query through the driver directly and
// returns the *Rows plus the consumed row count, so tests can inspect
// the per-execution budget counter before Close releases it.
func joinExecWhiteBox(t *testing.T, dir string, budget int64, query string) (*Rows, int) {
	t.Helper()
	c, err := NewConnector(dir, Options{JoinBudgetBytes: budget})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	conn, err := c.Connect(context.Background())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	qc, ok := conn.(driver.QueryerContext)
	if !ok {
		t.Fatal("Conn does not implement driver.QueryerContext")
	}
	rows, err := qc.QueryContext(context.Background(), query, nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	r, ok := rows.(*Rows)
	if !ok {
		t.Fatalf("rows type %T, want *Rows", rows)
	}
	n := 0
	dest := make([]driver.Value, len(r.cols))
	for {
		err := r.Next(dest)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return r, n // sticky error; caller inspects r.err
		}
		n++
	}
	return r, n
}

// TestJoinBudgetExhaustion pins ErrJoinBudget: errors.Is-compatible,
// observable through Rows.Err, naming the phase, the configured limit
// and the retained row count - in both the build and the sort phase.
func TestJoinBudgetExhaustion(t *testing.T) {
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", "")+
			joinLogLine("1797076800000000002", "INFO", "T1", "S1", ""),
		joinSpanLine("1797076800000000011", "T1", "S1", "", "a", "OK", "10")+
			joinSpanLine("1797076800000000012", "T1", "S1", "", "b", "ERROR", "20")+
			joinSpanLine("1797076800000000013", "T2", "S2", "", "c", "OK", "30"))
	q := "SELECT l.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id"
	// A one-byte budget cannot hold even the first index entry.
	db := openJoinDB(t, dir, 1)
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	err = rows.Err()
	if !errors.Is(err, ErrJoinBudget) {
		t.Fatalf("tiny budget: Rows.Err = %v, want errors.Is ErrJoinBudget", err)
	}
	if !strings.Contains(err.Error(), "phase build") {
		t.Errorf("tiny budget: error lacks the build phase: %v", err)
	}
	if !strings.Contains(err.Error(), "limit of 1 bytes") {
		t.Errorf("tiny budget: error lacks the configured limit: %v", err)
	}
	if !strings.Contains(err.Error(), "retained rows") {
		t.Errorf("tiny budget: error lacks the retained row count: %v", err)
	}
	// The default budget (zero Options) succeeds on the same data,
	// through both sql.OpenDB(NewConnector) and the registered
	// driver's path-only DSN.
	for name, db2 := range map[string]*sql.DB{
		"connector-default": openJoinDB(t, dir, 0),
		"registered-dsn":    openOrFail(t, dir),
	} {
		got := joinQueryBothPaths(t, db2, q)
		if len(got) != 4 {
			t.Errorf("%s: %d rows, want 4", name, len(got))
		}
	}
	// Negative budgets are rejected at connector creation.
	if _, err := NewConnector(dir, Options{JoinBudgetBytes: -1}); err == nil {
		t.Errorf("negative JoinBudgetBytes: want an error, got nil")
	}
}

// openOrFail opens the registered driver over dir.
func openOrFail(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// TestJoinBudgetBoundaries pins the exact boundary: a budget equal to
// the measured accounted usage succeeds, one byte less fails; the
// sort phase charges the ORDER BY buffer on top of the index; and the
// counter is fresh per execution (prepared-statement reuse).
func TestJoinBudgetBoundaries(t *testing.T) {
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", "")+
			joinLogLine("1797076800000000002", "INFO", "T1", "S1", ""),
		joinSpanLine("1797076800000000011", "T1", "S1", "", "a", "OK", "10")+
			joinSpanLine("1797076800000000012", "T1", "S1", "", "b", "ERROR", "20"))
	streamQ := "SELECT l.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id"
	orderedQ := streamQ + " ORDER BY l.row_order"
	// Measure the accounted usage of a streaming execution (index
	// build only) and of an ordered one (build + sort buffer).
	rStream, n := joinExecWhiteBox(t, dir, 0, streamQ)
	if n != 4 || rStream.err != nil {
		t.Fatalf("stream measure: %d rows, err %v", n, rStream.err)
	}
	streamUsed := rStream.js.budget.used
	rStream.Close()
	if streamUsed <= 0 {
		t.Fatalf("stream measure: accounted %d bytes, want > 0", streamUsed)
	}
	rOrd, n := joinExecWhiteBox(t, dir, 0, orderedQ)
	if n != 4 || rOrd.err != nil {
		t.Fatalf("ordered measure: %d rows, err %v", n, rOrd.err)
	}
	orderedUsed := rOrd.js.budget.used
	rOrd.Close()
	if orderedUsed <= streamUsed {
		t.Fatalf("ordered measure: accounted %d bytes, want more than the streaming %d (the sort buffer is charged)", orderedUsed, streamUsed)
	}
	// Boundary: exactly the measured usage succeeds, one byte less
	// fails with ErrJoinBudget in the build phase.
	rExact, n := joinExecWhiteBox(t, dir, streamUsed, streamQ)
	if n != 4 || rExact.err != nil {
		t.Errorf("exact budget: %d rows, err %v; want 4 rows", n, rExact.err)
	}
	rExact.Close()
	rUnder, _ := joinExecWhiteBox(t, dir, streamUsed-1, streamQ)
	if !errors.Is(rUnder.err, ErrJoinBudget) {
		t.Errorf("budget one byte under: err = %v, want ErrJoinBudget", rUnder.err)
	}
	rUnder.Close()
	// A budget that fits the index but not the index plus the sort
	// buffer fails in the SORT phase for the ordered query while the
	// streaming query succeeds.
	midBudget := streamUsed + (orderedUsed-streamUsed)/2
	if midBudget <= streamUsed || midBudget >= orderedUsed {
		t.Fatalf("mid budget %d outside (%d, %d)", midBudget, streamUsed, orderedUsed)
	}
	rMid, n := joinExecWhiteBox(t, dir, midBudget, streamQ)
	if n != 4 || rMid.err != nil {
		t.Errorf("mid budget streaming: %d rows, err %v; want 4 rows", n, rMid.err)
	}
	rMid.Close()
	rMidOrd, _ := joinExecWhiteBox(t, dir, midBudget, orderedQ)
	if !errors.Is(rMidOrd.err, ErrJoinBudget) || !strings.Contains(rMidOrd.err.Error(), "phase sort") {
		t.Errorf("mid budget ordered: err = %v, want ErrJoinBudget in phase sort", rMidOrd.err)
	}
	rMidOrd.Close()
	// Fresh counter per execution: a prepared statement executed
	// twice with a budget that fits exactly ONE execution succeeds
	// both times (a shared counter would fail the second run).
	c, err := NewConnector(dir, Options{JoinBudgetBytes: streamUsed})
	if err != nil {
		t.Fatalf("NewConnector: %v", err)
	}
	conn, err := c.Connect(context.Background())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	st, err := conn.Prepare(streamQ)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer st.Close()
	sqc := st.(driver.StmtQueryContext)
	for i := 0; i < 2; i++ {
		rows, err := sqc.QueryContext(context.Background(), nil)
		if err != nil {
			t.Fatalf("execution %d: QueryContext: %v", i, err)
		}
		r := rows.(*Rows)
		dest := make([]driver.Value, len(r.cols))
		m := 0
		for {
			err := r.Next(dest)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("execution %d: Next: %v", i, err)
			}
			m++
		}
		if m != 4 {
			t.Errorf("execution %d: %d rows, want 4", i, m)
		}
		if r.js == nil || r.js.budget.used != streamUsed {
			t.Errorf("execution %d: accounted %v, want a fresh counter at exactly %d", i, r.js.budget.used, streamUsed)
		}
		rows.Close()
	}
}

// ---------------------------------------------------------------------------
// Cancellation (deterministic hooks, no sleeps)
// ---------------------------------------------------------------------------

// TestJoinCancellationMidBuild pins deterministic cancellation during
// the right-index build: testScanHook cancels at a chosen scanned-row
// count and the query fails with context.Canceled, errors.Is
// preserved, on both paths.
func TestJoinCancellationMidBuild(t *testing.T) {
	var logs, spans strings.Builder
	for i := 0; i < 10; i++ {
		logs.WriteString(joinLogLine(fmt.Sprintf("179707680000000%04d", i+1), "ERROR", "T1", "S1", ""))
		spans.WriteString(joinSpanLine(fmt.Sprintf("179707680000001%04d", i+1), "T1", "S1", "", fmt.Sprintf("s%d", i), "OK", "10"))
	}
	dir := joinRun(t, logs.String(), spans.String())
	q := "SELECT l.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id"
	for _, path := range []string{"fast", "prepare"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var maxScanned int64
			testScanHook = func(scanned int64) {
				maxScanned = scanned
				if scanned == 5 {
					cancel() // mid-build: the right scan has 10 rows
				}
			}
			defer func() { testScanHook = nil }()
			c := &Conn{dir: dir}
			rows := driverQuery(t, path, c, ctx, q)
			defer rows.Close()
			dest := make([]driver.Value, len(rows.Columns()))
			err := rows.Next(dest)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("first Next: err = %v, want context.Canceled", err)
			}
			if maxScanned != 5 {
				t.Errorf("scan reached row %d, want interruption at row 5 (mid-build)", maxScanned)
			}
			// Sticky.
			if err := rows.Next(dest); !errors.Is(err, context.Canceled) {
				t.Errorf("sticky Next: err = %v, want context.Canceled", err)
			}
		})
	}
}

// TestJoinCancellationMidBucket pins deterministic cancellation
// mid-bucket: a hot key with many duplicate right rows emits many
// pairs for one left record, and testPairHook cancels between two of
// them - no sleeps, no timing.
func TestJoinCancellationMidBucket(t *testing.T) {
	var spans strings.Builder
	for i := 0; i < 20; i++ {
		spans.WriteString(joinSpanLine(fmt.Sprintf("179707680000001%04d", i+1), "T1", "S1", "", fmt.Sprintf("s%d", i), "OK", "10"))
	}
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", "")+
			joinLogLine("1797076800000000002", "INFO", "T1", "S1", ""),
		spans.String())
	q := "SELECT l.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id"
	for _, path := range []string{"fast", "prepare"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var maxPairs int64
			testPairHook = func(emitted int64) {
				maxPairs = emitted
				if emitted == 7 {
					cancel() // inside log 1's 20-hit bucket
				}
			}
			defer func() { testPairHook = nil }()
			c := &Conn{dir: dir}
			rows := driverQuery(t, path, c, ctx, q)
			defer rows.Close()
			dest := make([]driver.Value, len(rows.Columns()))
			// Pairs 0..6 are delivered; the hook cancels at pair 7
			// (0-based) and the per-pair poll observes it before the
			// eighth pair is emitted.
			n := 0
			for {
				err := rows.Next(dest)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("Next: err = %v, want context.Canceled", err)
					}
					break
				}
				n++
			}
			if n != 7 {
				t.Errorf("delivered %d pairs before cancellation, want 7", n)
			}
			if maxPairs != 7 {
				t.Errorf("pair hook reached %d, want cancellation at pair 7", maxPairs)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Error contexts and laziness
// ---------------------------------------------------------------------------

// TestJoinErrorContexts pins: the full right scan precedes the first
// pair (a bad right envelope fails even LIMIT 1); a streaming LIMIT
// can still avoid a bad left tail while ORDER BY discovers it; field
// errors wrap with the OWNING side's file, line and alias (a
// right-hand conversion error never gets the left line number, and a
// self-join's two sides are distinguishable); and a malformed non-key
// field that is never selected stays lazy.
func TestJoinErrorContexts(t *testing.T) {
	good := joinSpanLine("1797076800000000011", "T1", "S1", "", "a", "OK", "10")
	// (a) Bad right envelope: fails even for LIMIT 1, because the
	// whole right scan precedes the first pair.
	dir := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", ""),
		good+"{\"v\":1,\"signal\":\"span\",\"ts\":123,\"res\":{},\"attr\":{}}\n")
	db := openJoinDB(t, dir, 0)
	d := bindRunDirect(t, db, "SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id LIMIT 1")
	if d.err == nil || !strings.Contains(d.err.Error(), "spans.ndjson.zst") || !strings.Contains(d.err.Error(), "line 2") {
		t.Errorf("bad right envelope under LIMIT 1: err = %v, want spans.ndjson.zst line 2", d.err)
	}
	// (b) Unread left tail: a streaming LIMIT 1 succeeds despite a
	// bad left line 2; ORDER BY must read it and fails.
	dir2 := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", "")+"{\"v\":1,\"signal\":\"log\",\"ts\":123,\"res\":{},\"attr\":{}}\n",
		good)
	db2 := openJoinDB(t, dir2, 0)
	rows := joinQueryBothPaths(t, db2, "SELECT l.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id LIMIT 1")
	if len(rows) != 1 {
		t.Errorf("streaming LIMIT with bad left tail: rows = %v, want 1", rows)
	}
	d = bindRunDirect(t, db2, "SELECT l.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id ORDER BY l.row_order")
	if d.err == nil || !strings.Contains(d.err.Error(), "logs.ndjson.zst") {
		t.Errorf("ordered with bad left tail: err = %v, want a logs.ndjson.zst error", d.err)
	}
	// (c) Right-hand field error wrapped with the RIGHT side's
	// context: a span whose duration_ns is not a decimal string,
	// selected through the join. The error must name spans.ndjson.zst
	// and the SPAN's line, never the left log's line.
	dir3 := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", "")+
			joinLogLine("1797076800000000002", "INFO", "T1", "S1", ""),
		good+joinSpanLine("1797076800000000012", "T1", "S1", "", "b", "OK", "not-a-number"))
	db3 := openJoinDB(t, dir3, 0)
	d = bindRunDirect(t, db3, "SELECT l.row_order, s.duration_ns FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if d.err == nil {
		t.Fatalf("right field error: want an error, got %d rows", d.rows)
	}
	msg := d.err.Error()
	if !strings.Contains(msg, "spans.ndjson.zst") || !strings.Contains(msg, "line 2") || !strings.Contains(msg, `source "s"`) {
		t.Errorf("right field error context: %q, want spans.ndjson.zst line 2 with source \"s\"", msg)
	}
	if strings.Contains(msg, "logs.ndjson.zst") {
		t.Errorf("right field error got the LEFT file: %q", msg)
	}
	// (d) Self-join: the two sides read the same file, so the alias
	// distinguishes them. Both spans carry a bad duration_ns; a
	// parent-side read names source "p", a child-side read names
	// source "c".
	dir4 := joinRun(t, "",
		joinSpanLine("1797076800000000011", "T1", "S1", "", "root", "OK", "not-a-number")+
			joinSpanLine("1797076800000000012", "T1", "S2", "S1", "child", "OK", "not-a-number"))
	db4 := openJoinDB(t, dir4, 0)
	d = bindRunDirect(t, db4, "SELECT c.name, p.duration_ns FROM spans c JOIN spans p ON c.trace_id = p.trace_id AND c.parent_id = p.span_id")
	if d.err == nil || !strings.Contains(d.err.Error(), `source "p"`) {
		t.Errorf("self-join right error: err = %v, want source \"p\"", d.err)
	}
	d = bindRunDirect(t, db4, "SELECT c.duration_ns, p.name FROM spans c JOIN spans p ON c.trace_id = p.trace_id AND c.parent_id = p.span_id")
	if d.err == nil || !strings.Contains(d.err.Error(), `source "c"`) {
		t.Errorf("self-join left error: err = %v, want source \"c\"", d.err)
	}
	// (e) A malformed non-key field that is never selected stays
	// lazy: the same bad duration_ns span joins fine when only key
	// and name columns are read.
	rows = joinQueryBothPaths(t, db3, "SELECT l.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if len(rows) != 4 {
		t.Errorf("lazy non-key field: rows = %v, want 4 (the bad duration_ns is never read)", rows)
	}
	// (f) A right key error fails the build: a span whose trace_id is
	// not a string cannot be indexed.
	dir6 := joinRun(t,
		joinLogLine("1797076800000000001", "ERROR", "T1", "S1", ""),
		"{\"v\":1,\"signal\":\"span\",\"ts\":\"1797076800000000011\",\"res\":{},\"attr\":{},\"trace_id\":42,\"span_id\":\"S1\",\"name\":\"bad\",\"status\":\"OK\"}\n")
	db6 := openJoinDB(t, dir6, 0)
	d = bindRunDirect(t, db6, "SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id LIMIT 1")
	if d.err == nil || !strings.Contains(d.err.Error(), "spans.ndjson.zst") || !strings.Contains(d.err.Error(), "trace_id") {
		t.Errorf("right key error: err = %v, want a spans.ndjson.zst trace_id error", d.err)
	}
}

// ---------------------------------------------------------------------------
// Ordering and iteration semantics
// ---------------------------------------------------------------------------

// TestJoinIterationOrder pins the iteration contract: left capture
// order, then right capture order per key; a stable sort preserves
// that order for ties; row_order values stay per-source.
func TestJoinIterationOrder(t *testing.T) {
	dir := joinRun(t,
		joinLogLine("1797076800000000003", "ERROR", "T2", "S2", "")+ // left capture order: T2 first
			joinLogLine("1797076800000000001", "INFO", "T1", "S1", "")+
			joinLogLine("1797076800000000002", "WARN", "T1", "S1", ""),
		joinSpanLine("1797076800000000011", "T1", "S1", "", "first", "OK", "10")+
			joinSpanLine("1797076800000000012", "T2", "S2", "", "second", "OK", "20")+
			joinSpanLine("1797076800000000013", "T1", "S1", "", "third", "OK", "30"))
	db := openJoinDB(t, dir, 0)
	// No ORDER BY: left capture order (log 1 = T2, then logs 2,3 =
	// T1), and within log 2's bucket the right capture order (first,
	// third - NOT sorted by name or ts).
	rows := joinQueryBothPaths(t, db,
		"SELECT l.row_order, s.name, s.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	want := [][]any{
		{int64(1), "second", int64(2)},
		{int64(2), "first", int64(1)},
		{int64(2), "third", int64(3)},
		{int64(3), "first", int64(1)},
		{int64(3), "third", int64(3)},
	}
	if len(rows) != len(want) {
		t.Fatalf("iteration order: %d rows, want %d: %v", len(rows), len(want), rows)
	}
	for i := range want {
		if rows[i][0] != want[i][0] || rows[i][1] != want[i][1] || rows[i][2] != want[i][2] {
			t.Errorf("iteration order row %d = %v, want %v", i, rows[i], want[i])
		}
	}
	// Stable sort: ORDER BY a constant expression keeps the pair
	// order for ties (all statuses are OK here).
	rows = joinQueryBothPaths(t, db,
		"SELECT l.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id ORDER BY s.status")
	if len(rows) != 5 || rows[0][1] != "second" || rows[1][1] != "first" || rows[2][1] != "third" {
		t.Errorf("stable ties: rows = %v, want capture order preserved", rows)
	}
	// Per-source row_order values are preserved on both sides.
	rows = joinQueryBothPaths(t, db,
		"SELECT l.row_order, s.row_order FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id WHERE l.row_order = 1")
	if len(rows) != 1 || rows[0][0] != int64(1) || rows[0][1] != int64(2) {
		t.Errorf("per-source row_order: rows = %v, want [[1 2]]", rows)
	}
}
