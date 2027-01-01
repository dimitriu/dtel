package dtelsql

import "testing"

// Card 32 script file: aggregation and HAVING over the sealed fixture
// (doc/16-aggregation-proposal.md acceptance items 1, 2 and 4). Every
// assertion runs on BOTH paths through the card-15 harness (direct via
// db.Query and prepared via db.Prepare) and the harness fails if the
// paths disagree. Expected values are derived from the fixture data
// (testdata/sealed-logs-spans-metrics: 3 logs sev ERROR/INFO/ERROR
// with trace_id on rows 1 and 3 only; 2 spans charge SERVER 4900 ERROR
// and refund OK 3000, same trace) and verified by running each query
// through cmd/poc.

var aggScripts = []script{
	{
		Name: "agg_counts",
		Assertions: []scriptAssertion{
			// Acceptance 1: group logs by sev, order by COUNT(*)
			// DESC -> (ERROR,2),(INFO,1).
			{
				Query:           "SELECT sev, COUNT(*) FROM logs GROUP BY sev ORDER BY COUNT(*) DESC",
				Expected:        [][]any{{"ERROR", int64(2)}, {"INFO", int64(1)}},
				ExpectedColumns: []string{"sev", "COUNT(*)"},
			},
			// COUNT(trace_id) on the same groups: 2 and 0 (log row 2
			// carries no trace_id).
			{
				Query:    "SELECT sev, COUNT(trace_id) FROM logs GROUP BY sev ORDER BY COUNT(*) DESC",
				Expected: [][]any{{"ERROR", int64(2)}, {"INFO", int64(0)}},
			},
			// First-seen group order without ORDER BY.
			{
				Query:    "SELECT sev, COUNT(*) FROM logs GROUP BY sev",
				Expected: [][]any{{"ERROR", int64(2)}, {"INFO", int64(1)}},
			},
			// Global count over all logs.
			{
				Query:    "SELECT COUNT(*) FROM logs",
				Expected: [][]any{{int64(3)}},
			},
			// GROUP BY without aggregates: one row per key tuple.
			{
				Query:    "SELECT sev FROM logs GROUP BY sev ORDER BY sev",
				Expected: [][]any{{"ERROR"}, {"INFO"}},
			},
			// GROUP BY a NULL-valued column: NULL keys group
			// together (NULLs last on ASC).
			{
				Query:    "SELECT trace_id, COUNT(*) FROM logs GROUP BY trace_id ORDER BY trace_id",
				Expected: [][]any{{"abcdef0123456789abcdef0123456789", int64(2)}, {nil, int64(1)}},
			},
			// Missing attribute key: one NULL group over all rows.
			{
				Query:    "SELECT attr('missing'), COUNT(*) FROM logs GROUP BY attr('missing')",
				Expected: [][]any{{nil, int64(3)}},
			},
			// Empty grouped input: zero groups.
			{
				Query:    "SELECT sev, COUNT(*) FROM logs WHERE sev = 'NOPE' GROUP BY sev",
				Expected: nil,
			},
		},
	},
	{
		Name: "agg_numeric",
		Assertions: []scriptAssertion{
			// Acceptance 2: across both spans the duration count,
			// sum, min, max and average are 2, 7900, 3000, 4900, 3950.
			{
				Query:           "SELECT COUNT(duration_ns), SUM(duration_ns), MIN(duration_ns), MAX(duration_ns), AVG(duration_ns) FROM spans",
				Expected:        [][]any{{int64(2), int64(7900), int64(3000), int64(4900), float64(3950)}},
				ExpectedColumns: []string{"COUNT(duration_ns)", "SUM(duration_ns)", "MIN(duration_ns)", "MAX(duration_ns)", "AVG(duration_ns)"},
			},
			// Grouped numerics per status.
			{
				Query:    "SELECT status, COUNT(*), SUM(duration_ns), AVG(duration_ns) FROM spans GROUP BY status ORDER BY status",
				Expected: [][]any{{"ERROR", int64(1), int64(4900), float64(4900)}, {"OK", int64(1), int64(3000), float64(3000)}},
			},
			// MIN/MAX over TEXT use the current (lexical) ordering.
			{
				Query:    "SELECT MIN(sev), MAX(sev) FROM logs",
				Expected: [][]any{{"ERROR", "INFO"}},
			},
			// Empty global input: ONE row, 0 or NULLs.
			{
				Query:    "SELECT COUNT(*), SUM(duration_ns), AVG(duration_ns) FROM spans WHERE status = 'NOPE'",
				Expected: [][]any{{int64(0), nil, nil}},
			},
			// Metric val typing inside aggregates: val_int keeps
			// every digit above 2^53; val_text 'NaN' is ordinary
			// TEXT; the distribution point leaves all val_* NULL.
			{
				Query:    "SELECT SUM(val_int), MIN(val_int), MAX(val_int) FROM metrics",
				Expected: [][]any{{int64(9007199254740993), int64(9007199254740993), int64(9007199254740993)}},
			},
			{
				Query:    "SELECT COUNT(val_double), SUM(val_double), AVG(val_double) FROM metrics",
				Expected: [][]any{{int64(1), float64(42.5), float64(42.5)}},
			},
			// val_text 'NaN' is ordinary TEXT and groups under its
			// exact bytes; the three points without a text val
			// (int, double, histogram) form the NULL group, first
			// seen first.
			{
				Query:    "SELECT val_text, COUNT(*) FROM metrics GROUP BY val_text",
				Expected: [][]any{{nil, int64(3)}, {"NaN", int64(1)}},
			},
		},
	},
	{
		Name: "agg_having",
		Assertions: []scriptAssertion{
			// HAVING-only aggregate reference (absent from SELECT).
			{
				Query:    "SELECT sev FROM logs GROUP BY sev HAVING COUNT(*) > 1",
				Expected: [][]any{{"ERROR"}},
			},
			// HAVING on a group key with the WHERE semantics.
			{
				Query:    "SELECT sev, COUNT(*) FROM logs GROUP BY sev HAVING sev = 'INFO'",
				Expected: [][]any{{"INFO", int64(1)}},
			},
			// HAVING on a GROUP BY query without aggregates (a
			// grouped query, not an ordinary nonaggregate one).
			{
				Query:    "SELECT sev FROM logs GROUP BY sev HAVING sev = 'ERROR'",
				Expected: [][]any{{"ERROR"}},
			},
			// HAVING with a placeholder (acceptance 4, example 2
			// shape).
			{
				Query:    "SELECT trace_id, COUNT(*) FROM spans WHERE trace_id IS NOT NULL GROUP BY trace_id HAVING COUNT(*) > ?",
				Args:     []any{int64(1)},
				Expected: [][]any{{"abcdef0123456789abcdef0123456789", int64(2)}},
			},
			{
				Query:    "SELECT trace_id, COUNT(*) FROM spans WHERE trace_id IS NOT NULL GROUP BY trace_id HAVING COUNT(*) > ?",
				Args:     []any{int64(5)},
				Expected: nil,
			},
			// Acceptance 4, example 3: a global count with HAVING
			// COUNT(*) < 2 - empty input produces ONE violation row
			// containing 0; without HAVING the query always returns
			// one row.
			{
				Query:    "SELECT COUNT(*) FROM spans WHERE kind = 'SERVER' AND attr('http.route') = '/oups' HAVING COUNT(*) < 2",
				Expected: [][]any{{int64(0)}},
			},
			{
				Query:    "SELECT COUNT(*) FROM spans WHERE kind = 'SERVER' AND attr('http.route') = '/oups' HAVING COUNT(*) < 0",
				Expected: nil,
			},
			{
				Query:    "SELECT COUNT(*) FROM spans WHERE kind = 'SERVER' AND attr('http.route') = '/oups'",
				Expected: [][]any{{int64(0)}},
			},
			// Acceptance 4, example 1: the augment.sh replacement
			// with an explicit secondary sort for ties.
			{
				Query:    "SELECT trace_id, COUNT(*) FROM spans WHERE status = 'ERROR' AND trace_id IS NOT NULL GROUP BY trace_id ORDER BY COUNT(*) DESC, trace_id ASC LIMIT 1",
				Expected: [][]any{{"abcdef0123456789abcdef0123456789", int64(1)}},
			},
			// Acceptance 4, example 4: GROUP BY route cannot report
			// a route that never occurred - the fixture spans carry
			// no http.route, so there is one NULL group.
			{
				Query:    "SELECT attr('http.route'), COUNT(*) FROM spans GROUP BY attr('http.route')",
				Expected: [][]any{{nil, int64(2)}},
			},
			// Acceptance 3: LEFT join logs to spans on both IDs -
			// COUNT(*) = 3, COUNT(s.row_order) = 2.
			{
				Query:    "SELECT COUNT(*), COUNT(s.row_order) FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id",
				Expected: [][]any{{int64(3), int64(2)}},
			},
			// Aggregate in ORDER BY absent from SELECT, with LIMIT.
			{
				Query:    "SELECT sev FROM logs GROUP BY sev ORDER BY COUNT(*) DESC, sev ASC LIMIT 1",
				Expected: [][]any{{"ERROR"}},
			},
			// Constants outside aggregates are allowed in a grouped
			// query (doc/16: literals and binds).
			{
				Query:    "SELECT sev, COUNT(*), 1 FROM logs GROUP BY sev ORDER BY sev",
				Expected: [][]any{{"ERROR", int64(2), int64(1)}, {"INFO", int64(1), int64(1)}},
			},
		},
	},
	{
		Name: "agg_rejections",
		Assertions: []scriptAssertion{
			{
				Query:       "SELECT COUNT(SUM(ts_ns)) FROM logs",
				ExpectedErr: "dtelsql: unsupported feature: nested aggregates",
			},
			{
				Query:       "SELECT COUNT(DISTINCT sev) FROM logs",
				ExpectedErr: "dtelsql: unsupported feature: DISTINCT inside aggregate",
			},
			{
				Query:       "SELECT sev, COUNT(*) FROM logs GROUP BY sev WITH ROLLUP",
				ExpectedErr: "dtelsql: unsupported feature: WITH ROLLUP",
			},
			{
				Query:       "SELECT COUNT(*) OVER () FROM logs",
				ExpectedErr: "dtelsql: unsupported feature: window functions",
			},
			{
				Query:       "SELECT sev FROM logs GROUP BY 1",
				ExpectedErr: "dtelsql: unsupported feature: positional or literal GROUP BY key",
			},
			{
				Query:       "SELECT * FROM logs GROUP BY sev",
				ExpectedErr: "dtelsql: unsupported feature: SELECT * in an aggregate query",
			},
			{
				Query:       "SELECT COUNT(*) AS c FROM logs",
				ExpectedErr: "dtelsql: unsupported feature: column aliases",
			},
			{
				Query:       "SELECT STD(ts_ns) FROM logs",
				ExpectedErr: "dtelsql: unsupported feature: aggregate std(ts_ns)",
			},
			{
				Query:       "SELECT SUM(sev) FROM logs",
				ExpectedErr: "dtelsql: unsupported feature: SUM requires a numeric input",
			},
			{
				Query:       "SELECT sev FROM logs HAVING sev = 'ERROR'",
				ExpectedErr: "dtelsql: unsupported feature: HAVING on an ordinary nonaggregate query",
			},
			{
				// A non-key column is a plain semantic error (the
				// D20 classification), not ErrUnsupported.
				Query:       "SELECT sev, COUNT(*) FROM logs",
				ExpectedErr: "must appear in GROUP BY",
			},
			{
				Query:       "SELECT COUNT(*) FROM logs ORDER BY sev",
				ExpectedErr: "must appear in GROUP BY",
			},
			{
				Query:       "SELECT sev FROM logs WHERE COUNT(*) > 1",
				ExpectedErr: "dtelsql: unsupported feature: functions or aggregates",
			},
		},
	},
}

// TestScriptAgg runs the aggregation scripts on both paths.
func TestScriptAgg(t *testing.T) { runScripts(t, aggScripts) }
