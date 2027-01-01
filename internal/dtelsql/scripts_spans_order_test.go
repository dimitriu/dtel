package dtelsql

import "testing"

// Card 15 script file: spans ORDER BY / LIMIT coverage (ASC/DESC,
// multi-term, NULLs ordering, LIMIT n and LIMIT ?, SELECT *).
// Expected values derived from the fixture with cmd/dtelcat and
// verified through cmd/poc. Fixture spans (capture order): charge
// (kind SERVER, status ERROR, duration_ns 4900, ts_ns end
// ...005000, start ...000100, parent_id absent) and refund (kind
// INTERNAL, status OK, duration_ns 3000, ts_ns ...009000, parent_id
// 1234567890abcdef). NULLs sort last on ASC and first on DESC
// (D22, the PostgreSQL default).

var spansOrderScripts = []script{
	{
		Name: "order_by_direction",
		Assertions: []scriptAssertion{
			{
				Query:           "SELECT name, duration_ns FROM spans ORDER BY duration_ns ASC",
				ExpectedColumns: []string{"name", "duration_ns"},
				Expected:        [][]any{{"refund", int64(3000)}, {"charge", int64(4900)}},
			},
			{
				Query:    "SELECT name, duration_ns FROM spans ORDER BY duration_ns DESC",
				Expected: [][]any{{"charge", int64(4900)}, {"refund", int64(3000)}},
			},
			{
				Query:    "SELECT name FROM spans ORDER BY ts_ns DESC",
				Expected: [][]any{{"refund"}, {"charge"}},
			},
			{
				Query:    "SELECT name, status FROM spans ORDER BY status DESC, duration_ns ASC",
				Expected: [][]any{{"refund", "OK"}, {"charge", "ERROR"}},
			},
		},
	},
	{
		Name: "order_by_nulls",
		Assertions: []scriptAssertion{
			{
				Query:    "SELECT name, parent_id FROM spans ORDER BY parent_id ASC",
				Expected: [][]any{{"refund", "1234567890abcdef"}, {"charge", nil}},
			},
			{
				Query:    "SELECT name, parent_id FROM spans ORDER BY parent_id DESC",
				Expected: [][]any{{"charge", nil}, {"refund", "1234567890abcdef"}},
			},
		},
	},
	{
		Name: "order_limit",
		Assertions: []scriptAssertion{
			{
				Query:    "SELECT name FROM spans ORDER BY duration_ns DESC LIMIT 1",
				Expected: [][]any{{"charge"}},
			},
			{
				Query:    "SELECT name FROM spans ORDER BY duration_ns ASC LIMIT ?",
				Args:     []any{int64(1)},
				Expected: [][]any{{"refund"}},
			},
			{
				// LIMIT without ORDER BY returns the first rows in
				// capture order (D19; arbitrary per decision 5).
				Query:    "SELECT name FROM spans LIMIT 1",
				Expected: [][]any{{"charge"}},
			},
			{
				Query: "SELECT * FROM spans LIMIT 1",
				ExpectedColumns: []string{"run_id", "row_order", "ts_ns", "start_ts_ns",
					"duration_ns", "trace_id", "span_id", "parent_id", "name", "kind",
					"status", "service", "res", "attr", "status_message", "scope"},
				Expected: [][]any{
					{"sealed-logs-spans-metrics", int64(1), int64(1797076800000005000),
						int64(1797076800000000100), int64(4900),
						"abcdef0123456789abcdef0123456789", "1234567890abcdef", nil,
						"charge", "SERVER", "ERROR", "checkout",
						`{"service.name":"checkout"}`, `{"amount":42.5}`,
						"payment failed", "billing"},
				},
			},
			{
				// Card 19 columns (decision 7): the ERROR span carries
				// a status message, the OK span does not (NULL); both
				// carry the scope name.
				Query:           "SELECT name, status_message, scope FROM spans ORDER BY row_order",
				ExpectedColumns: []string{"name", "status_message", "scope"},
				Expected: [][]any{
					{"charge", "payment failed", "billing"},
					{"refund", nil, "billing"},
				},
			},
			{
				Query:    "SELECT name FROM spans WHERE status_message IS NOT NULL",
				Expected: [][]any{{"charge"}},
			},
		},
	},
}

// TestScriptSpansOrder runs the spans ORDER BY scripts on both paths.
func TestScriptSpansOrder(t *testing.T) { runScripts(t, spansOrderScripts) }
