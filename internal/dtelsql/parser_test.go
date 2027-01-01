package dtelsql

import (
	"errors"
	"strings"
	"testing"
)

// TestParserWhitelistAccept: queries inside the supported subset
// compile into the expected plan (card 8, doc/00 sec 2.3).
func TestParserWhitelistAccept(t *testing.T) {
	cases := []struct {
		query    string
		cols     []string // expected projected columns; nil = all logs columns
		limit    int64    // expected LIMIT; -2 = don't check
		bindVars int
		limitArg int
		where    bool
		orderBy  int // number of ORDER BY terms; -1 = don't check
	}{
		{query: "SELECT * FROM logs", limit: -1, orderBy: 0},
		{query: "SELECT ts_ns, sev FROM logs", cols: []string{"ts_ns", "sev"}, limit: -1, orderBy: 0},
		{query: "select * from LOGS;", limit: -1, orderBy: 0},
		{query: "SELECT * FROM `logs`", limit: -1, orderBy: 0},
		{query: "SELECT `sev` FROM logs", cols: []string{"sev"}, limit: -1, orderBy: 0},
		{query: "SELECT logs.sev FROM logs", cols: []string{"sev"}, limit: -1, orderBy: 0},
		{query: "SELECT * FROM logs WHERE sev = 'ERROR'", limit: -1, where: true, orderBy: 0},
		{query: "SELECT * FROM logs WHERE ts_ns >= 1797076800000000001 AND ts_ns < 1797076800000000003", limit: -1, where: true, orderBy: 0},
		{query: "SELECT * FROM logs WHERE sev IN ('ERROR', 'INFO')", limit: -1, where: true, orderBy: 0},
		{query: "SELECT * FROM logs WHERE body LIKE '%timeout%'", limit: -1, where: true, orderBy: 0},
		{query: "SELECT * FROM logs WHERE trace_id IS NULL AND sev IS NOT NULL", limit: -1, where: true, orderBy: 0},
		{query: "SELECT * FROM logs WHERE NOT (sev = 'INFO' OR sev = 'DEBUG')", limit: -1, where: true, orderBy: 0},
		{query: "SELECT * FROM logs WHERE (sev = 'INFO')", limit: -1, where: true, orderBy: 0},
		{query: "SELECT * FROM logs WHERE sev = ? AND ts_ns > ?", limit: -1, bindVars: 2, where: true, orderBy: 0},
		{query: "SELECT * FROM logs WHERE sev IN (?, ?)", limit: -1, bindVars: 2, where: true, orderBy: 0},
		{query: "SELECT * FROM logs WHERE body LIKE ?", limit: -1, bindVars: 1, where: true, orderBy: 0},
		{query: "SELECT * FROM logs ORDER BY ts_ns DESC", limit: -1, orderBy: 1},
		{query: "SELECT * FROM logs ORDER BY sev ASC, ts_ns DESC", limit: -1, orderBy: 2},
		{query: "SELECT * FROM logs LIMIT 10", limit: 10, orderBy: 0},
		{query: "SELECT * FROM logs LIMIT 0", limit: 0, orderBy: 0},
		{query: "SELECT * FROM logs LIMIT ?", limit: -1, bindVars: 1, limitArg: 1, orderBy: 0},
		{query: "SELECT ts_ns, sev FROM logs WHERE sev = ? ORDER BY ts_ns DESC LIMIT ?", cols: []string{"ts_ns", "sev"}, limit: -1, bindVars: 2, limitArg: 2, where: true, orderBy: 1},
		{query: "SELECT * FROM logs WHERE TRUE", limit: -1, where: true, orderBy: 0},
		{query: "SELECT * FROM logs WHERE sev = NULL", limit: -1, where: true, orderBy: 0},
		{query: "SELECT * FROM logs WHERE sev = 1.5", limit: -1, where: true, orderBy: 0},
		{query: "SELECT * FROM logs WHERE row_order = 2", limit: -1, where: true, orderBy: 0},
		// Card 26: table aliases are accepted, with or without AS;
		// the alias is the visible name and qualifies columns
		// case-insensitively.
		{query: "SELECT * FROM logs AS l", limit: -1, orderBy: 0},
		{query: "SELECT * FROM logs l", limit: -1, orderBy: 0},
		{query: "SELECT l.sev FROM logs AS l", cols: []string{"sev"}, limit: -1, orderBy: 0},
		{query: "SELECT L.sev FROM logs AS l", cols: []string{"sev"}, limit: -1, orderBy: 0},
		{query: "SELECT * FROM logs AS l WHERE l.sev = 'ERROR' ORDER BY l.row_order", limit: -1, where: true, orderBy: 1},
	}
	for _, tc := range cases {
		p, err := planQuery(tc.query)
		if err != nil {
			t.Errorf("planQuery(%q): unexpected error: %v", tc.query, err)
			continue
		}
		if p.table != "logs" {
			t.Errorf("planQuery(%q): table = %q, want logs", tc.query, p.table)
		}
		if len(p.sources) != 1 || p.sources[0].table != "logs" {
			t.Errorf("planQuery(%q): sources = %+v, want one logs source", tc.query, p.sources)
		}
		if p.join != nil {
			t.Errorf("planQuery(%q): join = %+v, want nil for a single-table query", tc.query, p.join)
		}
		wantCols := tc.cols
		if wantCols == nil {
			wantCols = logsTable.columnNames()
		}
		if strings.Join(p.columns, ",") != strings.Join(wantCols, ",") {
			t.Errorf("planQuery(%q): columns = %v, want %v", tc.query, p.columns, wantCols)
		}
		if tc.limit != -2 && p.limit != tc.limit {
			t.Errorf("planQuery(%q): limit = %d, want %d", tc.query, p.limit, tc.limit)
		}
		if p.bindVars != tc.bindVars {
			t.Errorf("planQuery(%q): bindVars = %d, want %d", tc.query, p.bindVars, tc.bindVars)
		}
		if p.limitArg != tc.limitArg {
			t.Errorf("planQuery(%q): limitArg = %d, want %d", tc.query, p.limitArg, tc.limitArg)
		}
		if (p.where != nil) != tc.where {
			t.Errorf("planQuery(%q): where present = %v, want %v", tc.query, p.where != nil, tc.where)
		}
		if tc.orderBy >= 0 && len(p.orderBy) != tc.orderBy {
			t.Errorf("planQuery(%q): %d ORDER BY terms, want %d", tc.query, len(p.orderBy), tc.orderBy)
		}
	}
}

// TestParserWhitelistReject: everything outside the subset is rejected
// with an "unsupported feature" error naming the feature.
func TestParserWhitelistReject(t *testing.T) {
	cases := []struct {
		query string
		want  string // substring the error must contain
	}{
		// Card 26: logs-to-logs stays rejected at Prepare - the
		// doc/13 table-pair whitelist allows logs with spans in
		// either order and spans with spans only (negative control).
		{"SELECT * FROM logs a JOIN logs b ON a.sev = b.sev", "unsupported feature: JOIN"},
		// Card 32: GROUP BY and HAVING are no longer blanket-rejected;
		// these shapes still fail - SELECT * inside an aggregate
		// query (doc/16 keeps COUNT(*) distinct from a projected
		// star) - with the narrow path's own message.
		{"SELECT * FROM logs GROUP BY sev", "unsupported feature: SELECT * in an aggregate query"},
		{"SELECT * FROM logs HAVING count(*) > 1", "unsupported feature: SELECT * in an aggregate query"},
		{"SELECT DISTINCT sev FROM logs", "unsupported feature: DISTINCT"},
		{"WITH x AS (SELECT 1) SELECT * FROM logs", "unsupported feature: CTEs (WITH)"},
		{"SELECT * FROM logs UNION SELECT * FROM logs", "unsupported feature: UNION"},
		{"SELECT * FROM (SELECT * FROM logs) x", "unsupported feature: subqueries"},
		{"SELECT * FROM logs WHERE EXISTS (SELECT 1 FROM logs)", "unsupported feature: EXISTS"},
		{"SELECT * FROM logs WHERE sev IN (SELECT sev FROM logs)", "unsupported feature: IN with subqueries"},
		// Card 32: COUNT(*) itself is now supported; an unsupported
		// aggregate TYPE stays rejected by default (doc/16).
		{"SELECT std(ts_ns) FROM logs", "unsupported feature: aggregate std(ts_ns)"},
		{"SELECT * FROM logs WHERE sev = upper('x')", "unsupported feature: functions or aggregates"},
		{"SELECT * FROM logs WHERE count(*) > 1", "unsupported feature: functions or aggregates"},
		// Card 38: binary + - * / in WHERE is now ACCEPTED (pinned by
		// the card-38 tests); the still-rejected arithmetic shapes
		// keep their pins here - DIV (and unary, remainder, bit
		// operations) stay outside the whitelist.
		{"SELECT * FROM logs WHERE ts_ns DIV 2 > 5", "unsupported feature: arithmetic operator DIV"},
		{"SELECT * FROM logs ORDER BY 1", "unsupported feature: ORDER BY literals"},
		{"SELECT * FROM logs ORDER BY RAND()", "unsupported feature: ORDER BY functions or aggregates"},
		{"SELECT * FROM logs LIMIT 1 OFFSET 2", "unsupported feature: LIMIT ... OFFSET"},
		{"SELECT * FROM logs LIMIT 5, 10", "unsupported feature: LIMIT ... OFFSET"},
		{"SELECT * FROM logs LIMIT 1.5", "unsupported feature: LIMIT literals"},
		{"INSERT INTO logs VALUES (1)", "unsupported feature: INSERT statements"},
		{"UPDATE logs SET sev = 'x'", "unsupported feature: UPDATE statements"},
		{"DELETE FROM logs", "unsupported feature: DELETE statements"},
		{"CREATE TABLE t (i int)", "unsupported feature: DDL statements"},
		{"BEGIN", "unsupported feature: transaction statements"},
		{"SELECT * FROM logs FOR UPDATE", "unsupported feature: locking reads"},
		// Card 26: an alias hides the original table name, so the
		// table-qualified reference is rejected once the table is
		// aliased (the alias is the only visible name).
		{"SELECT logs.sev FROM logs AS l", "unsupported feature: qualified column name"},
		{"SELECT sev AS s FROM logs", "unsupported feature: column aliases"},
		{"SELECT *, sev FROM logs", "unsupported feature: SELECT * combined"},
		{"SELECT logs.* FROM logs", "unsupported feature: qualified star"},
		{"SELECT * FROM mydb.logs", "unsupported feature: qualified table names"},
		{"SELECT other.sev FROM logs", "unsupported feature: qualified column name"},
		{"SELECT * FROM logs, logs", "unsupported feature: multiple tables"},
		{"SELECT * FROM logs WHERE sev = 0x1F", "unsupported feature: literal type"},
		{"SELECT * FROM logs WHERE sev = b'101'", "unsupported feature: literal type"},
		{"SELECT * FROM logs WHERE sev = DATE '2026-01-01'", "unsupported feature: literal type"},
		{"SELECT * FROM logs WHERE sev REGEXP 'x'", "unsupported feature: operator REGEXP"},
		{"SELECT * FROM logs WHERE sev <=> 'INFO'", "unsupported feature: operator <=>"},
		{"SELECT * FROM logs WHERE body LIKE 'a\\%b' ESCAPE '!'", "unsupported feature: LIKE ... ESCAPE"},
		{"SELECT * FROM logs WHERE (sev, ts_ns) = ('INFO', 5)", "unsupported feature: row value tuples"},
		{"SELECT * FROM logs WHERE sev = :myvar", "unsupported feature: named bind variable"},
		{"SELECT SQL_NO_CACHE * FROM logs", "unsupported feature: SELECT options"},
		{"SELECT * FROM logs INTO OUTFILE '/tmp/x'", "unsupported feature: SELECT ... INTO"},
		{"SELECT sev FROM logs WINDOW w AS ()", "unsupported feature: window functions"},
		{"SELECT * FROM logs WHERE sev IN ::list", "unsupported feature: IN with list bind variables"},
		{"SHOW TABLES", "unsupported feature: statement type"},
	}
	for _, tc := range cases {
		_, err := planQuery(tc.query)
		if err == nil {
			t.Errorf("planQuery(%q): expected error, got nil", tc.query)
			continue
		}
		if !errors.Is(err, ErrUnsupported) {
			t.Errorf("planQuery(%q): error is not ErrUnsupported: %v", tc.query, err)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("planQuery(%q): error %q does not contain %q", tc.query, err, tc.want)
		}
	}
}

// TestParserSemanticErrors: valid SQL that names unknown objects or
// breaks placeholder rules gets a plain error, not ErrUnsupported.
func TestParserSemanticErrors(t *testing.T) {
	cases := []struct {
		query string
		want  string
	}{
		// runs and markers are deferred tables (GOAL.md decision 1);
		// logs, spans (card 9) and metrics (card 10) are exposed.
		{"SELECT * FROM runs", "unknown table \"runs\""},
		{"SELECT * FROM markers", "unknown table \"markers\""},
		{"SELECT nosuch FROM logs", "unknown column \"nosuch\""},
		{"SELECT * FROM logs WHERE nosuch = 1", "unknown column \"nosuch\""},
		{"SELECT * FROM logs ORDER BY nosuch", "unknown column \"nosuch\""},
	}
	// Note: the former case "WHERE sev = :v1 AND service = ?" (pinned as
	// the plain duplicate-ordinal error "placeholder v1 appears more than
	// once") moved to fix_card24_test.go: card 24 (finding 8, D71)
	// rejects explicit named binds at the SOURCE, before vitess
	// normalization, so that query now fails with the ErrUnsupported
	// named-bind error - the review notes a duplicate-ordinal test does
	// not catch the masquerade.
	for _, tc := range cases {
		_, err := planQuery(tc.query)
		if err == nil {
			t.Errorf("planQuery(%q): expected error, got nil", tc.query)
			continue
		}
		if errors.Is(err, ErrUnsupported) {
			t.Errorf("planQuery(%q): error should not be ErrUnsupported: %v", tc.query, err)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("planQuery(%q): error %q does not contain %q", tc.query, err, tc.want)
		}
	}
}

// TestParserRejectsUnparseable: empty and multi-statement input fail at
// parse time (vitess rejects them itself).
func TestParserRejectsUnparseable(t *testing.T) {
	for _, q := range []string{
		"",
		"   ",
		"SELECT * FROM logs; SELECT * FROM logs",
		"SELECT * FROM logs;;",
		"this is not sql",
	} {
		_, err := planQuery(q)
		if err == nil {
			t.Errorf("planQuery(%q): expected error, got nil", q)
			continue
		}
		if !strings.Contains(err.Error(), "parsing query") {
			t.Errorf("planQuery(%q): error %q does not mention parsing", q, err)
		}
	}
}
