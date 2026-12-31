package dtelsql

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"vitess.io/vitess/go/vt/sqlparser"
)

// Card 26 (direction chain step 4, first half; doc/13-join-proposal.md
// delivery step 1): JOIN binding tests - sources, refs, aliases,
// ambiguity, ordinal metadata, star expansion, the card-30 resolver
// composition, and the rejection matrix (every JOIN shape still fails
// with the unsupported-feature shape on both paths; bindable joins
// fail at execution until card 28).
//
// White-box plan tests inspect the bound plan directly (sources,
// refs, join keys, projection metadata); end-to-end tests go through
// database/sql on BOTH paths (direct db.Query and prepared
// db.Prepare + stmt.Query), because the two paths must agree.

// bindOutcome is the observed result of running one query on one path.
type bindOutcome struct {
	err  error // query error; nil means rows were returned
	rows int   // rows read (0 when err != nil)
}

// bindRunDirect runs the query through db.Query (the QueryerContext
// fast path with database/sql's prepare fallback for planning errors).
func bindRunDirect(t *testing.T, db *sql.DB, q string) bindOutcome {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		return bindOutcome{err: err}
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	return bindOutcome{err: rows.Err(), rows: n}
}

// bindRunPrepared runs the query through db.Prepare + stmt.Query (the
// prepare fallback path). A planning rejection surfaces from Prepare;
// an execution rejection from stmt.Query.
func bindRunPrepared(t *testing.T, db *sql.DB, q string) bindOutcome {
	t.Helper()
	st, err := db.Prepare(q)
	if err != nil {
		return bindOutcome{err: err}
	}
	defer st.Close()
	rows, err := st.Query()
	if err != nil {
		return bindOutcome{err: err}
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	return bindOutcome{err: rows.Err(), rows: n}
}

// bindAssertUnsupportedBothPaths asserts the query fails on BOTH paths
// with an ErrUnsupported error containing want, and that the two paths
// produce the identical error string (one error source, D24/D44).
func bindAssertUnsupportedBothPaths(t *testing.T, db *sql.DB, q, want string) {
	t.Helper()
	d := bindRunDirect(t, db, q)
	p := bindRunPrepared(t, db, q)
	for name, o := range map[string]bindOutcome{"direct": d, "prepared": p} {
		if o.err == nil {
			t.Errorf("%s: %q succeeded with %d rows, want an error containing %q", name, q, o.rows, want)
			continue
		}
		if !errors.Is(o.err, ErrUnsupported) {
			t.Errorf("%s: %q: error is not ErrUnsupported: %v", name, q, o.err)
		}
		if !strings.Contains(o.err.Error(), want) {
			t.Errorf("%s: %q: error %q does not contain %q", name, q, o.err, want)
		}
	}
	if d.err != nil && p.err != nil && d.err.Error() != p.err.Error() {
		t.Errorf("path mismatch for %q:\n  direct:   %q\n  prepared: %q", q, d.err, p.err)
	}
}

// bindAssertPlainErrorBothPaths asserts the query fails on BOTH paths
// with a PLAIN (non-ErrUnsupported) error containing want, with
// identical strings on the two paths.
func bindAssertPlainErrorBothPaths(t *testing.T, db *sql.DB, q, want string) {
	t.Helper()
	d := bindRunDirect(t, db, q)
	p := bindRunPrepared(t, db, q)
	for name, o := range map[string]bindOutcome{"direct": d, "prepared": p} {
		if o.err == nil {
			t.Errorf("%s: %q succeeded with %d rows, want an error containing %q", name, q, o.rows, want)
			continue
		}
		if errors.Is(o.err, ErrUnsupported) {
			t.Errorf("%s: %q: error should be a plain semantic error, got ErrUnsupported: %v", name, q, o.err)
		}
		if !strings.Contains(o.err.Error(), want) {
			t.Errorf("%s: %q: error %q does not contain %q", name, q, o.err, want)
		}
	}
	if d.err != nil && p.err != nil && d.err.Error() != p.err.Error() {
		t.Errorf("path mismatch for %q:\n  direct:   %q\n  prepared: %q", q, d.err, p.err)
	}
}

// bindColName builds a qualified column reference AST node.
func bindColName(qualifier, name string) *sqlparser.ColName {
	cn := &sqlparser.ColName{Name: sqlparser.NewIdentifierCI(name)}
	if qualifier != "" {
		cn.Qualifier = sqlparser.TableName{Name: sqlparser.NewIdentifierCS(qualifier)}
	}
	return cn
}

// TestBindSourceModel pins the bound source model (card 26): a source
// binds table + visible name + tableDef; an alias (with or without AS)
// becomes the visible name, lowercased; a join binds two sources and a
// joinSpec with normalized ON keys.
func TestBindSourceModel(t *testing.T) {
	cases := []struct {
		query   string
		visible []string // expected visible names in slot order
		tables  []string // expected canonical tables in slot order
		join    bool
		leftOut bool
		keys    int
	}{
		{query: "SELECT * FROM logs", visible: []string{"logs"}, tables: []string{"logs"}},
		{query: "SELECT * FROM logs AS l", visible: []string{"l"}, tables: []string{"logs"}},
		{query: "SELECT * FROM logs l", visible: []string{"l"}, tables: []string{"logs"}},
		{query: "SELECT * FROM LOGS AS L", visible: []string{"l"}, tables: []string{"logs"}},
		{query: "SELECT * FROM `logs` AS `L`", visible: []string{"l"}, tables: []string{"logs"}},
		{query: "SELECT * FROM logs AS log", visible: []string{"log"}, tables: []string{"logs"}},
		{
			// Card 28: the LEAD-A2 whitelist requires both keys, so
			// the bindable shape carries trace_id PLUS span_id (a
			// trace-only ON is now rejected at Prepare - pinned in
			// join_card28_test.go).
			query:   "SELECT * FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id",
			visible: []string{"l", "s"}, tables: []string{"logs", "spans"}, join: true, keys: 2,
		},
		{
			query:   "SELECT * FROM logs AS l INNER JOIN spans AS s ON l.trace_id = s.trace_id AND l.span_id = s.span_id",
			visible: []string{"l", "s"}, tables: []string{"logs", "spans"}, join: true, keys: 2,
		},
		{
			query:   "SELECT * FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id",
			visible: []string{"l", "s"}, tables: []string{"logs", "spans"}, join: true, leftOut: true, keys: 2,
		},
		{
			query:   "SELECT * FROM logs l LEFT OUTER JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id",
			visible: []string{"l", "s"}, tables: []string{"logs", "spans"}, join: true, leftOut: true, keys: 2,
		},
		{
			// Reversed pair order: spans left, logs right.
			query:   "SELECT * FROM spans s JOIN logs l ON s.trace_id = l.trace_id AND s.span_id = l.span_id",
			visible: []string{"s", "l"}, tables: []string{"spans", "logs"}, join: true, keys: 2,
		},
		{
			// Self-join with two explicit aliases.
			query:   "SELECT * FROM spans c JOIN spans p ON c.trace_id = p.trace_id AND c.parent_id = p.span_id",
			visible: []string{"c", "p"}, tables: []string{"spans", "spans"}, join: true, keys: 2,
		},
	}
	for _, tc := range cases {
		p, err := planQuery(tc.query)
		if err != nil {
			t.Errorf("planQuery(%q): unexpected error: %v", tc.query, err)
			continue
		}
		if len(p.sources) != len(tc.visible) {
			t.Errorf("planQuery(%q): %d sources, want %d", tc.query, len(p.sources), len(tc.visible))
			continue
		}
		for i, src := range p.sources {
			if src.visible != tc.visible[i] || src.table != tc.tables[i] {
				t.Errorf("planQuery(%q): source %d = {table %q visible %q}, want {table %q visible %q}",
					tc.query, i, src.table, src.visible, tc.tables[i], tc.visible[i])
			}
			if src.td.signal == "" || len(src.td.columns) == 0 {
				t.Errorf("planQuery(%q): source %d has no table definition", tc.query, i)
			}
		}
		if (p.join != nil) != tc.join {
			t.Errorf("planQuery(%q): join present = %v, want %v", tc.query, p.join != nil, tc.join)
			continue
		}
		if p.join != nil {
			if p.join.leftOuter != tc.leftOut {
				t.Errorf("planQuery(%q): leftOuter = %v, want %v", tc.query, p.join.leftOuter, tc.leftOut)
			}
			if len(p.join.keys) != tc.keys {
				t.Errorf("planQuery(%q): %d ON keys, want %d", tc.query, len(p.join.keys), tc.keys)
			}
			for _, k := range p.join.keys {
				if k.left.side != 0 || k.right.side != 1 {
					t.Errorf("planQuery(%q): ON key not normalized to sides 0/1: %+v", tc.query, k)
				}
			}
		}
	}
	// ON key normalization: written orientation does not matter, the
	// stored pair always has left = side 0.
	p, err := planQuery("SELECT * FROM spans c JOIN spans p ON p.span_id = c.parent_id AND p.trace_id = c.trace_id")
	if err != nil {
		t.Fatalf("reversed-orientation self-join: %v", err)
	}
	if len(p.join.keys) != 2 {
		t.Fatalf("reversed-orientation self-join: %d keys, want 2", len(p.join.keys))
	}
	byName := map[string]keyPair{}
	for _, k := range p.join.keys {
		byName[k.left.name+"="+k.right.name] = k
	}
	if k, ok := byName["trace_id=trace_id"]; !ok || k.left.side != 0 || k.right.side != 1 {
		t.Errorf("trace key not normalized: %+v (all keys %v)", k, p.join.keys)
	}
	if k, ok := byName["parent_id=span_id"]; !ok || k.left.name != "parent_id" || k.right.name != "span_id" {
		t.Errorf("parent key not normalized (left must be the side-0 ref): %+v", k)
	}
}

// TestBindAliasHidesTableName pins that an alias hides the original
// table name (doc/13 SQL contract): the table-qualified reference is
// rejected once the table is aliased, on both paths, while the alias
// qualifier works.
func TestBindAliasHidesTableName(t *testing.T) {
	db := openFixture(t)
	bindAssertUnsupportedBothPaths(t, db, "SELECT logs.sev FROM logs AS l", "qualified column name")
	bindAssertUnsupportedBothPaths(t, db, "SELECT logs.sev FROM logs l", "qualified column name")
	// Without an alias the table name stays the visible name
	// (pre-card-26 behavior preserved).
	if _, err := planQuery("SELECT logs.sev FROM logs"); err != nil {
		t.Errorf("unaliased table qualifier rejected: %v", err)
	}
	// The alias qualifier works end to end and returns the same rows
	// as the unaliased query.
	_, want := queryAll(t, db, "SELECT row_order, sev FROM logs ORDER BY row_order")
	for _, q := range []string{
		"SELECT l.row_order, l.sev FROM logs AS l ORDER BY l.row_order",
		"SELECT l.row_order, l.sev FROM logs l ORDER BY l.row_order",
		"SELECT L.row_order, L.sev FROM logs AS l ORDER BY L.row_order",
	} {
		cols, got := queryAll(t, db, q)
		if strings.Join(cols, ",") != "row_order,sev" {
			t.Errorf("%q: columns = %v", q, cols)
		}
		if len(got) != len(want) {
			t.Fatalf("%q: %d rows, want %d", q, len(got), len(want))
		}
		for i := range got {
			if got[i][0] != want[i][0] || got[i][1] != want[i][1] {
				t.Errorf("%q: row %d = %v, want %v", q, i, got[i], want[i])
			}
		}
	}
}

// TestBindDistinctVisibleNames pins the distinct-visible-names
// enforcement and the self-join alias requirement (doc/13 SQL
// contract): duplicate visible names are a plain binding error, and a
// self-join without two explicit aliases cannot bind.
func TestBindDistinctVisibleNames(t *testing.T) {
	db := openFixture(t)
	for _, q := range []string{
		"SELECT * FROM logs l JOIN spans l ON l.trace_id = l.trace_id",
		"SELECT * FROM logs l JOIN spans L ON l.trace_id = L.trace_id", // case-insensitive duplicate
		"SELECT * FROM logs AS l JOIN spans AS l ON l.trace_id = l.trace_id",
	} {
		bindAssertPlainErrorBothPaths(t, db, q, "duplicate visible name")
	}
	// A self-join without aliases: both visible names are the table
	// name, and the error names the self-join alias requirement.
	bindAssertPlainErrorBothPaths(t, db, "SELECT * FROM spans JOIN spans ON spans.trace_id = spans.trace_id", "duplicate visible name")
	_, err := planQuery("SELECT * FROM spans JOIN spans ON spans.trace_id = spans.trace_id")
	if err == nil || !strings.Contains(err.Error(), "self-join needs two explicit aliases") {
		t.Errorf("self-join without aliases: err = %v, want the two-alias hint", err)
	}
	// Two explicit aliases make the self-join bind (execution still
	// rejects it until card 28).
	p, err := planQuery("SELECT c.name, p.name FROM spans c JOIN spans p ON c.trace_id = p.trace_id AND c.parent_id = p.span_id")
	if err != nil {
		t.Fatalf("aliased self-join did not bind: %v", err)
	}
	if p.join == nil || len(p.sources) != 2 || p.sources[0].visible != "c" || p.sources[1].visible != "p" {
		t.Errorf("aliased self-join plan = %+v", p)
	}
	// Aliases without AS work for a self-join too (card 28: with both
	// whitelist keys - a trace-only ON is rejected at Prepare).
	if _, err := planQuery("SELECT * FROM spans c JOIN spans p ON c.trace_id = p.trace_id AND c.parent_id = p.span_id"); err != nil {
		t.Errorf("self-join with bare aliases: %v", err)
	}
}

// TestBindQualifiedRefsAllClauses pins that qualified columns are
// accepted in all four clauses (SELECT, ON, WHERE, ORDER BY) and bind
// to the right side, and that bare columns resolve only when unique.
func TestBindQualifiedRefsAllClauses(t *testing.T) {
	q := "SELECT l.row_order, s.name FROM logs l JOIN spans s " +
		"ON l.trace_id = s.trace_id AND l.span_id = s.span_id " +
		"WHERE s.status = 'ERROR' AND l.sev = 'ERROR' " +
		"ORDER BY s.duration_ns DESC, l.row_order"
	p, err := planQuery(q)
	if err != nil {
		t.Fatalf("planQuery: %v", err)
	}
	if len(p.proj) != 2 || p.proj[0].ref.side != 0 || p.proj[0].ref.name != "row_order" ||
		p.proj[1].ref.side != 1 || p.proj[1].ref.name != "name" {
		t.Errorf("projection refs = %+v", p.proj)
	}
	if len(p.orderBy) != 2 || p.orderBy[0].ref.side != 1 || p.orderBy[0].ref.name != "duration_ns" ||
		!p.orderBy[0].desc || p.orderBy[1].ref.side != 0 || p.orderBy[1].ref.name != "row_order" {
		t.Errorf("order refs = %+v", p.orderBy)
	}
	if p.where == nil {
		t.Errorf("WHERE did not compile")
	}
	if len(p.join.keys) != 2 {
		t.Fatalf("ON keys = %+v", p.join.keys)
	}
	// WHERE value expressions capture their side and route through the
	// candidate input (card 27): a side-0 ref reads slot 0; a side-1
	// ref reads slot 1 - nil there (NULL) and the right record when
	// present, never the slot-0 record.
	r := newResolver([]resSource{
		{name: "l", table: "logs", td: tables["logs"]},
		{name: "s", table: "spans", td: tables["spans"]},
	})
	c := &compiler{res: r}
	logRec := &logRecord{runID: "t", order: 1, line: 1, value: map[string]any{"sev": "ERROR"}}
	spanRec := &spanRecord{runID: "t", order: 1, line: 1, value: map[string]any{"status": "OK"}}
	ve0, err := c.compileValueExpr(bindColName("l", "sev"))
	if err != nil {
		t.Fatalf("compileValueExpr(l.sev): %v", err)
	}
	v, err := ve0(&candidate{recs: [2]record{logRec}}, &evalCtx{})
	if err != nil || v != "ERROR" {
		t.Errorf("side-0 ref evaluated to %v, %v; want ERROR", v, err)
	}
	ve1, err := c.compileValueExpr(bindColName("s", "status"))
	if err != nil {
		t.Fatalf("compileValueExpr(s.status): %v", err)
	}
	// Slot 1 missing -> SQL NULL (the NULL-extended side), not the
	// slot-0 record's value and not an error.
	v, err = ve1(&candidate{recs: [2]record{logRec}}, &evalCtx{})
	if err != nil || v != nil {
		t.Errorf("side-1 ref with missing right record = %v, %v; want nil, nil", v, err)
	}
	// Slot 1 present -> the RIGHT record's value (a side-0 binding
	// would have failed on the log record's unknown "status" column).
	v, err = ve1(&candidate{recs: [2]record{logRec, spanRec}}, &evalCtx{})
	if err != nil || v != "OK" {
		t.Errorf("side-1 ref with right record = %v, %v; want OK, nil", v, err)
	}
	// A bare column that both sources carry is ambiguous in WHERE and
	// ORDER BY too, with the qualify suggestion.
	db := openFixture(t)
	bindAssertPlainErrorBothPaths(t, db,
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id WHERE ts_ns > 1", "ambiguous")
	bindAssertPlainErrorBothPaths(t, db,
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id ORDER BY ts_ns", "ambiguous")
	bindAssertPlainErrorBothPaths(t, db,
		"SELECT l.row_order FROM logs l JOIN spans s ON trace_id = s.trace_id", "ambiguous")
}

// TestBindAmbiguity pins the ambiguity rejections (doc/13 SQL
// contract): a bare column carried by both sources is rejected at
// Prepare with a plain error that suggests qualifying it, naming one
// qualified spelling per source that carries it.
func TestBindAmbiguity(t *testing.T) {
	db := openFixture(t)
	cases := []struct {
		q        string
		col      string
		wantQual []string // qualified spellings the suggestion must name
	}{
		{"SELECT ts_ns FROM logs l JOIN spans s ON l.trace_id = s.trace_id", "ts_ns", []string{"l.ts_ns", "s.ts_ns"}},
		{"SELECT name FROM spans c JOIN spans p ON c.trace_id = p.trace_id", "name", []string{"c.name", "p.name"}},
		{"SELECT row_order FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id", "row_order", []string{"l.row_order", "s.row_order"}},
		{"SELECT trace_id FROM logs l JOIN spans s ON l.trace_id = s.trace_id", "trace_id", []string{"l.trace_id", "s.trace_id"}},
	}
	for _, tc := range cases {
		_, err := planQuery(tc.q)
		if err == nil {
			t.Errorf("planQuery(%q): expected an ambiguity error", tc.q)
			continue
		}
		if errors.Is(err, ErrUnsupported) {
			t.Errorf("planQuery(%q): ambiguity must be a plain error, got ErrUnsupported: %v", tc.q, err)
		}
		msg := err.Error()
		if !strings.Contains(msg, "ambiguous") || !strings.Contains(msg, "qualify") {
			t.Errorf("planQuery(%q): error %q lacks the ambiguity/qualify wording", tc.q, msg)
		}
		for _, w := range tc.wantQual {
			if !strings.Contains(msg, w) {
				t.Errorf("planQuery(%q): suggestion %q does not name %q", tc.q, msg, w)
			}
		}
		bindAssertPlainErrorBothPaths(t, db, tc.q, "ambiguous")
	}
	// Unknown columns stay plain errors, with the multi-source wording
	// when no source carries the column.
	bindAssertPlainErrorBothPaths(t, db, "SELECT nosuch FROM logs l JOIN spans s ON l.trace_id = s.trace_id", "unknown column")
	_, err := planQuery("SELECT nosuch FROM logs l JOIN spans s ON l.trace_id = s.trace_id")
	if err == nil || !strings.Contains(err.Error(), "no FROM source carries it") {
		t.Errorf("multi-source unknown column: err = %v", err)
	}
	bindAssertPlainErrorBothPaths(t, db, "SELECT l.nosuch FROM logs l JOIN spans s ON l.trace_id = s.trace_id", "unknown column")
	// Single-source messages are byte-identical to pre-card-26.
	_, err = planQuery("SELECT nosuch FROM logs")
	if err == nil || err.Error() != `dtelsql: unknown column "nosuch" for table "logs"` {
		t.Errorf("single-source unknown column message changed: %v", err)
	}
}

// TestBindCaseInsensitive pins case-insensitive name comparison
// (doc/13 SQL contract: like the existing column lookup) for tables,
// aliases, qualifiers and column names.
func TestBindCaseInsensitive(t *testing.T) {
	db := openFixture(t)
	for _, q := range []string{
		"select l.row_order, l.SEV from LOGS as L order by L.ROW_ORDER",
		"SELECT `L`.row_order FROM `logs` AS `l` ORDER BY `l`.row_order",
		"SELECT L.row_order, S.name FROM logs AS l JOIN spans AS s ON L.trace_id = S.trace_id AND L.span_id = S.span_id",
	} {
		if _, err := planQuery(q); err != nil {
			t.Errorf("planQuery(%q): %v", q, err)
		}
	}
	// End to end: the mixed-case alias query returns the same rows.
	_, want := queryAll(t, db, "SELECT row_order, sev FROM logs ORDER BY row_order")
	_, got := queryAll(t, db, "select l.row_order, l.SEV from LOGS as L order by L.ROW_ORDER")
	if len(got) != len(want) {
		t.Fatalf("mixed-case query: %d rows, want %d", len(got), len(want))
	}
	for i := range got {
		if got[i][0] != want[i][0] || got[i][1] != want[i][1] {
			t.Errorf("mixed-case row %d = %v, want %v", i, got[i], want[i])
		}
	}
	// The canonical label is the lowercased column name.
	p, err := planQuery("SELECT l.SEV FROM logs AS l")
	if err != nil {
		t.Fatalf("planQuery: %v", err)
	}
	if len(p.columns) != 1 || p.columns[0] != "sev" {
		t.Errorf("columns = %v, want [sev]", p.columns)
	}
}

// TestBindStarExpansion pins * expansion (doc/13 LEAD-A4): left then
// right in schema order, duplicate labels accepted, qualified stars
// still deferred (rejected).
func TestBindStarExpansion(t *testing.T) {
	p, err := planQuery("SELECT * FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if err != nil {
		t.Fatalf("planQuery: %v", err)
	}
	want := append(logsTable.columnNames(), spansTable.columnNames()...)
	if strings.Join(p.columns, ",") != strings.Join(want, ",") {
		t.Errorf("star expansion = %v, want left-then-right %v", p.columns, want)
	}
	// Duplicate labels: row_order at one-based positions 2 and 15
	// (LEAD-A4's 29-column shape), ts_ns at 3 and 16.
	if len(p.columns) != 29 {
		t.Fatalf("join SELECT * has %d columns, want 29 (13 logs + 16 spans)", len(p.columns))
	}
	if p.columns[1] != "row_order" || p.columns[14] != "row_order" {
		t.Errorf("row_order labels at positions 2/15 = %q/%q", p.columns[1], p.columns[14])
	}
	if p.columns[2] != "ts_ns" || p.columns[15] != "ts_ns" {
		t.Errorf("ts_ns labels at positions 3/16 = %q/%q", p.columns[2], p.columns[15])
	}
	// Reversed pair order expands spans first.
	p2, err := planQuery("SELECT * FROM spans s JOIN logs l ON s.trace_id = l.trace_id AND s.span_id = l.span_id")
	if err != nil {
		t.Fatalf("planQuery reversed: %v", err)
	}
	want2 := append(spansTable.columnNames(), logsTable.columnNames()...)
	if strings.Join(p2.columns, ",") != strings.Join(want2, ",") {
		t.Errorf("reversed star expansion = %v, want %v", p2.columns, want2)
	}
	// Qualified stars stay deferred (rejected), on both paths.
	db := openFixture(t)
	bindAssertUnsupportedBothPaths(t, db, "SELECT l.* FROM logs l", "qualified star")
	bindAssertUnsupportedBothPaths(t, db, "SELECT l.* FROM logs l JOIN spans s ON l.trace_id = s.trace_id", "qualified star")
	// Single-table * is unchanged.
	p3, err := planQuery("SELECT * FROM logs")
	if err != nil {
		t.Fatalf("planQuery single: %v", err)
	}
	if strings.Join(p3.columns, ",") != strings.Join(logsTable.columnNames(), ",") {
		t.Errorf("single-table star = %v", p3.columns)
	}
}

// TestBindOrdinalMetadata pins ordinal metadata (card 26): scan type,
// database type and nullability derive from the output ordinal's bound
// ref; a LEFT join marks every right output nullable on the COPIED
// metadata (including row_order) without touching the global table
// definitions; Columns() returns a copy under mutation, with duplicate
// labels preserved (the LEAD-A4 29-column shape at the Rows metadata
// level, ahead of card 28's end-to-end version).
func TestBindOrdinalMetadata(t *testing.T) {
	// INNER join: metadata is the source schema's, per ordinal.
	p, err := planQuery("SELECT * FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if err != nil {
		t.Fatalf("planQuery: %v", err)
	}
	// LEFT join: every right output nullable on the copy.
	pl, err := planQuery("SELECT * FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if err != nil {
		t.Fatalf("planQuery LEFT: %v", err)
	}
	for i := range pl.proj {
		inner := p.proj[i].def
		left := pl.proj[i].def
		if inner.dbType != left.dbType || inner.name != left.name {
			t.Errorf("ordinal %d: INNER def %+v vs LEFT def %+v differ beyond nullability", i, inner, left)
		}
		side := pl.proj[i].ref.side
		if side == 1 && !left.nullable {
			t.Errorf("ordinal %d (%s.%s): LEFT right output not nullable: %+v", i, pl.sources[1].visible, left.name, left)
		}
		if side == 0 && left.nullable != inner.nullable {
			t.Errorf("ordinal %d (%s.%s): LEFT changed a left output's nullability: %+v vs %+v", i, pl.sources[0].visible, left.name, left, inner)
		}
	}
	// The LEAD-A4 pair: one-based positions 2 and 15 both labeled
	// row_order, BIGINT/int64 both, only the right one nullable under
	// LEFT.
	if pl.proj[1].def.name != "row_order" || pl.proj[14].def.name != "row_order" {
		t.Fatalf("row_order ordinals = %q/%q", pl.proj[1].def.name, pl.proj[14].def.name)
	}
	if pl.proj[1].def.dbType != "BIGINT" || pl.proj[14].def.dbType != "BIGINT" {
		t.Errorf("row_order dbTypes = %q/%q", pl.proj[1].def.dbType, pl.proj[14].def.dbType)
	}
	if pl.proj[1].def.scanType() != scanTypeInt64 || pl.proj[14].def.scanType() != scanTypeInt64 {
		t.Errorf("row_order scan types = %v/%v", pl.proj[1].def.scanType(), pl.proj[14].def.scanType())
	}
	if pl.proj[1].def.nullable || !pl.proj[14].def.nullable {
		t.Errorf("row_order nullability under LEFT = %v/%v, want false/true", pl.proj[1].def.nullable, pl.proj[14].def.nullable)
	}
	// Global table definitions are never modified by the LEFT marking.
	if def, _ := spansTable.lookupColumn("row_order"); def.nullable {
		t.Errorf("spans.row_order global definition was mutated to nullable")
	}
	if def, _ := spansTable.lookupColumn("trace_id"); def.nullable {
		t.Errorf("spans.trace_id global definition was mutated to nullable")
	}
	// Rows metadata by ordinal over the join projection (white-box:
	// join execution lands with card 28, so Rows is constructed here
	// directly from the bound plan): Columns() returns a COPY under
	// mutation, duplicate labels survive, and the ColumnType* methods
	// derive from the ordinal's def.
	defs := make([]columnDef, len(pl.proj))
	for i := range pl.proj {
		defs[i] = pl.proj[i].def
	}
	r := &Rows{cols: pl.columns, defs: defs, td: pl.sources[0].td}
	got := r.Columns()
	if len(got) != 29 || got[1] != "row_order" || got[14] != "row_order" {
		t.Fatalf("Rows.Columns() = %v", got)
	}
	got[1] = "MUTATED"
	got[14] = "MUTATED"
	again := r.Columns()
	if again[1] != "row_order" || again[14] != "row_order" {
		t.Errorf("Columns() copy mutated the internal slice: %v", again)
	}
	if r.ColumnTypeDatabaseTypeName(1) != "BIGINT" || r.ColumnTypeDatabaseTypeName(14) != "BIGINT" {
		t.Errorf("db type names = %q/%q", r.ColumnTypeDatabaseTypeName(1), r.ColumnTypeDatabaseTypeName(14))
	}
	if r.ColumnTypeScanType(1) != scanTypeInt64 || r.ColumnTypeScanType(14) != scanTypeInt64 {
		t.Errorf("scan types = %v/%v", r.ColumnTypeScanType(1), r.ColumnTypeScanType(14))
	}
	n1, ok1 := r.ColumnTypeNullable(1)
	n14, ok14 := r.ColumnTypeNullable(14)
	if !ok1 || !ok14 || n1 || !n14 {
		t.Errorf("nullability by ordinal = %v/%v (ok %v/%v), want false/true", n1, n14, ok1, ok14)
	}
	// Single-table metadata is unchanged (regression pin).
	ps, err := planQuery("SELECT ts_ns, sev FROM logs")
	if err != nil {
		t.Fatalf("planQuery single: %v", err)
	}
	if ps.proj[0].def.dbType != "BIGINT" || ps.proj[0].def.nullable ||
		ps.proj[1].def.dbType != "TEXT" || !ps.proj[1].def.nullable {
		t.Errorf("single-table defs = %+v", ps.proj)
	}
}

// TestBindJoinShapeRejections pins the unsupported JOIN shapes (doc/13
// SQL contract): each is rejected with the ErrUnsupported shape naming
// the shape, at Prepare, identically on both paths.
func TestBindJoinShapeRejections(t *testing.T) {
	db := openFixture(t)
	cases := []struct {
		q    string
		want string
	}{
		{"SELECT * FROM logs l RIGHT JOIN spans s ON l.trace_id = s.trace_id", "RIGHT JOIN"},
		{"SELECT * FROM logs l CROSS JOIN spans s ON l.trace_id = s.trace_id", "CROSS JOIN"},
		{"SELECT * FROM logs l cross join spans s on l.trace_id = s.trace_id", "CROSS JOIN"},
		{"SELECT * FROM logs l CROSS/*c*/JOIN spans s ON l.trace_id = s.trace_id", "CROSS JOIN"},
		// A CROSS JOIN inside a SATISFIED versioned comment is parsed
		// for real by the tokenizer, so the guard must catch it there.
		{"SELECT * FROM logs l /*!50000 CROSS JOIN spans s ON l.trace_id = s.trace_id */", "CROSS JOIN"},
		{"SELECT * FROM logs l NATURAL JOIN spans s", "NATURAL JOIN"},
		{"SELECT * FROM logs l NATURAL LEFT JOIN spans s", "NATURAL JOIN"},
		{"SELECT * FROM logs l STRAIGHT_JOIN spans s ON l.trace_id = s.trace_id", "STRAIGHT_JOIN"},
		{"SELECT * FROM logs l JOIN spans s USING (trace_id)", "USING"},
		{"SELECT * FROM logs l JOIN spans s", "without ON"},
		{"SELECT * FROM logs a JOIN spans b ON a.trace_id = b.trace_id JOIN metrics m ON b.trace_id = m.ts_ns", "chained joins"},
		{"SELECT * FROM logs, spans", "multiple tables"},
		{"SELECT * FROM (SELECT * FROM logs) x JOIN spans s ON x.trace_id = s.trace_id", "subqueries"},
		{"SELECT * FROM logs l JOIN spans s ON l.trace_id = s.trace_id OR l.span_id = s.span_id", "with OR"},
		{"SELECT * FROM logs l JOIN spans s ON l.trace_id != s.trace_id", "ON operator"},
		{"SELECT * FROM logs l JOIN spans s ON l.trace_id <=> s.trace_id", "ON operator"},
		{"SELECT * FROM logs l JOIN spans s ON l.trace_id = 'x'", "not between two columns"},
		{"SELECT * FROM logs l JOIN spans s ON TRUE", "boolean constant"},
		{"SELECT * FROM logs l JOIN spans s ON l.trace_id IS NOT NULL", "IS expression"},
		{"SELECT * FROM logs l JOIN spans s ON l.sev = l.sev", "same-side comparison"},
		{"SELECT * FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.trace_id = s.trace_id", "repeated ON term"},
		{"SELECT * FROM logs l JOIN spans s ON s.trace_id = l.trace_id AND l.trace_id = s.trace_id", "repeated ON term"},
		// Table-pair whitelist: logs-with-logs and every metrics join
		// stay unsupported (the logs-to-logs negative controls).
		{"SELECT * FROM logs a JOIN logs b ON a.sev = b.sev", "JOIN logs with logs"},
		{"SELECT * FROM metrics m JOIN logs l ON m.ts_ns = l.ts_ns", "JOIN metrics with logs"},
		{"SELECT * FROM logs l JOIN metrics m ON l.ts_ns = m.ts_ns", "JOIN logs with metrics"},
		{"SELECT * FROM metrics a JOIN metrics b ON a.ts_ns = b.ts_ns", "JOIN metrics with metrics"},
		{"SELECT * FROM spans s JOIN metrics m ON s.ts_ns = m.ts_ns", "JOIN spans with metrics"},
	}
	for _, tc := range cases {
		_, err := planQuery(tc.q)
		if err == nil {
			t.Errorf("planQuery(%q): expected a rejection", tc.q)
			continue
		}
		if !errors.Is(err, ErrUnsupported) {
			t.Errorf("planQuery(%q): not ErrUnsupported: %v", tc.q, err)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("planQuery(%q): error %q does not contain %q", tc.q, err, tc.want)
		}
		bindAssertUnsupportedBothPaths(t, db, tc.q, tc.want)
	}
	// FULL JOIN is not parseable by vitess at all: it fails at parse
	// time with a clean error (still a rejection, never silent).
	if _, err := planQuery("SELECT * FROM logs l FULL JOIN spans s ON l.trace_id = s.trace_id"); err == nil ||
		!strings.Contains(err.Error(), "parsing query") {
		t.Errorf("FULL JOIN: err = %v, want a parse error", err)
	}
	// The CROSS guard must not fire on the words inside strings,
	// comments or qualified names: these bind (and then fail at
	// execution as ordinary joins, asserted in the next test).
	for _, q := range []string{
		"SELECT * FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id WHERE l.body = 'cross join'",
		"SELECT * FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id /* cross join */",
		"SELECT * FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id -- cross join\n",
		"SELECT * FROM mydb.cross JOIN spans s ON mydb.cross.trace_id = s.trace_id",
	} {
		_, err := planQuery(q)
		if err != nil && strings.Contains(err.Error(), "CROSS JOIN") {
			t.Errorf("guard misfired on %q: %v", q, err)
		}
	}
	// mydb.cross is a qualified table name: rejected as such, not as
	// CROSS JOIN.
	_, err := planQuery("SELECT * FROM mydb.cross JOIN spans s ON mydb.cross.trace_id = s.trace_id")
	if err == nil || !strings.Contains(err.Error(), "qualified table names") {
		t.Errorf("qualified table name: err = %v", err)
	}
}

// TestBindJoinExecution pins that every cleanly bound join EXECUTES on
// both paths since card 28 landed join execution (this test pinned the
// execution-time rejection at card 26; the assignment converts those
// assertions into positive join tests). Exact values, multiplicity and
// NULLs are asserted in join_card28_test.go and join_card29_test.go;
// here both paths must agree and return the expected row counts.
func TestBindJoinExecution(t *testing.T) {
	db := openFixture(t)
	cases := []struct {
		q    string
		rows int
	}{
		{"SELECT l.ts_ns FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id", 2},
		{"SELECT l.row_order, s.name FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id", 3},
		{"SELECT l.row_order FROM logs l LEFT OUTER JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id", 3},
		{"SELECT c.name, p.name FROM spans c JOIN spans p ON c.trace_id = p.trace_id AND c.parent_id = p.span_id", 1},
		{"SELECT s.name, l.sev FROM spans s JOIN logs l ON s.trace_id = l.trace_id AND s.span_id = l.span_id", 2},
		{"SELECT l.row_order FROM logs l JOIN spans s ON s.trace_id = l.trace_id AND s.span_id = l.span_id", 2},
		{"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id LIMIT 0", 0},
		{"SELECT * FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id", 2},
		{"SELECT * FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id WHERE l.body = 'cross join'", 0},
	}
	for _, tc := range cases {
		// The plan must bind (binding is card 26's deliverable)...
		if _, err := planQuery(tc.q); err != nil {
			t.Errorf("planQuery(%q): binding failed: %v", tc.q, err)
			continue
		}
		// ...and execution must return the expected rows on both
		// paths, agreeing with each other.
		d := bindRunDirect(t, db, tc.q)
		p := bindRunPrepared(t, db, tc.q)
		for name, o := range map[string]bindOutcome{"direct": d, "prepared": p} {
			if o.err != nil {
				t.Errorf("%s: %q: unexpected error: %v", name, tc.q, o.err)
				continue
			}
			if o.rows != tc.rows {
				t.Errorf("%s: %q: %d rows, want %d", name, tc.q, o.rows, tc.rows)
			}
		}
	}
	// A trace-only ON is rejected at PREPARE since card 28 (LEAD-A2)
	// with the hint naming the missing second key - no longer an
	// execution-time failure. Pinned fully in join_card28_test.go.
	q := "SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id"
	if _, err := planQuery(q); err == nil || !errors.Is(err, ErrUnsupported) {
		t.Errorf("trace-only ON should be rejected at Prepare: err = %v", err)
	}
}

// TestBindCard30Composition pins the card-30 resolver integration
// (doc/14 long forms through the new source model, ISSUE 4's seam):
// short and long forms resolve through the bound sources, aliases
// work as qualifiers, the short form is ambiguous with two sources,
// and same-key lookups on opposite sides intern separately.
func TestBindCard30Composition(t *testing.T) {
	db := openFixture(t)
	// Single table with an alias: the long form resolves through the
	// alias, the short form still reads the single source, and the
	// query EXECUTES (only joins are rejected).
	p, err := planQuery("SELECT attr_int(l.attr,'attempt'), attr('retry') FROM logs AS l")
	if err != nil {
		t.Fatalf("planQuery aliased lookups: %v", err)
	}
	if len(p.proj) != 2 || p.proj[0].lookup == nil || p.proj[1].lookup == nil {
		t.Fatalf("projection = %+v", p.proj)
	}
	l0 := p.proj[0].lookup
	if l0.side != 0 || l0.source != "l" || p.columns[0] != "attr_int(l.attr,'attempt')" {
		t.Errorf("long-form lookup = side %d source %q label %q", l0.side, l0.source, p.columns[0])
	}
	if p.proj[1].lookup.side != 0 || p.columns[1] != "attr('retry')" {
		t.Errorf("short-form lookup = side %d label %q", p.proj[1].lookup.side, p.columns[1])
	}
	_, rows := queryAll(t, db, "SELECT row_order, attr_int(l.attr,'attempt'), attr('retry') FROM logs AS l ORDER BY row_order")
	if len(rows) != 3 {
		t.Fatalf("aliased lookup query: %d rows, want 3", len(rows))
	}
	if rows[0][1] != int64(9007199254740993) || rows[0][2] != "true" {
		t.Errorf("row 1 lookups = %v", rows[0])
	}
	if rows[1][1] != nil || rows[1][2] != nil || rows[2][1] != nil || rows[2][2] != nil {
		t.Errorf("rows 2-3 lookups = %v / %v, want NULLs", rows[1], rows[2])
	}
	// The alias hides the table name for the long form too.
	bindAssertUnsupportedBothPaths(t, db, "SELECT attr_int(logs.attr,'attempt') FROM logs AS l", "qualified column name")
	// Without an alias the table name still works (unchanged).
	if _, err := planQuery("SELECT attr_int(logs.attr,'attempt') FROM logs"); err != nil {
		t.Errorf("unaliased long form: %v", err)
	}
	// Join: long forms resolve per side and intern separately, and
	// since card 28 the query EXECUTES (it pinned the execution
	// rejection at card 26).
	pj, err := planQuery("SELECT attr(l.attr,'k'), attr(s.attr,'k'), attr_int(s.attr,'k') FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if err != nil {
		t.Fatalf("planQuery join lookups: %v", err)
	}
	la, lb, li := pj.proj[0].lookup, pj.proj[1].lookup, pj.proj[2].lookup
	if la.side != 0 || la.source != "l" || pj.columns[0] != "attr(l.attr,'k')" {
		t.Errorf("left lookup = side %d source %q label %q", la.side, la.source, pj.columns[0])
	}
	if lb.side != 1 || lb.source != "s" || pj.columns[1] != "attr(s.attr,'k')" {
		t.Errorf("right lookup = side %d source %q label %q", lb.side, lb.source, pj.columns[1])
	}
	if la == lb {
		t.Errorf("same key on opposite sides shared one interned node")
	}
	if li == lb {
		t.Errorf("attr and attr_int shared one interned node")
	}
	// Card 28: the right-side lookup now executes on both paths,
	// reading the matched span's attr map (the key 'k' is absent on
	// both fixture spans, so both rows read NULL).
	jq := "SELECT attr(s.attr,'k') FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id"
	for name, o := range map[string]bindOutcome{"direct": bindRunDirect(t, db, jq), "prepared": bindRunPrepared(t, db, jq)} {
		if o.err != nil || o.rows != 2 {
			t.Errorf("%s: join lookup execution: %d rows, err %v; want 2 rows, no error", name, o.rows, o.err)
		}
	}
	_, jrows := queryAll(t, db, jq)
	if len(jrows) != 2 || jrows[0][0] != nil || jrows[1][0] != nil {
		t.Errorf("join lookup values = %v, want 2 NULL rows", jrows)
	}
	// The short form with two sources is a plain ambiguity error with
	// the qualify-the-object suggestion, on both paths.
	bindAssertPlainErrorBothPaths(t, db,
		"SELECT attr('k') FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id",
		"ambiguous")
	_, err = planQuery("SELECT attr('k') FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id")
	if err == nil || !strings.Contains(err.Error(), "qualify the object") {
		t.Errorf("short-form ambiguity: err = %v, want the qualify-the-object suggestion", err)
	}
	// A long form whose qualifier matches no visible name is rejected.
	bindAssertUnsupportedBothPaths(t, db,
		"SELECT attr(x.attr,'k') FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id",
		"qualified column name")
}
