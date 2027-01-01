package dtelsql

import "testing"

// Card 15 script file: logs column selection and WHERE coverage
// (comparisons, AND/OR/NOT, IN, LIKE, IS NULL, ? placeholders,
// LIMIT ?). Every expected value was derived from the fixture with
// cmd/dtelcat and verified by running the query through cmd/poc
// against testdata/sealed-logs-spans-metrics. Fixture logs (capture
// order): ts_ns ...001 sev ERROR body "Payment timeout" trace_id
// abcdef... span_id 1234567890abcdef; ...002 sev INFO body "Payment
// retry scheduled" no trace_id; ...003 sev ERROR body "Payment
// failed" span_id 1234567890abcdee. The body column holds the raw
// re-marshaled JSON, so string bodies keep their quotes (D17).

var logsWhereScripts = []script{
	{
		Name: "column_selection",
		Assertions: []scriptAssertion{
			{
				Query:           "SELECT sev, body FROM logs",
				ExpectedColumns: []string{"sev", "body"},
				Expected: [][]any{
					{"ERROR", `"Payment timeout"`},
					{"INFO", `"Payment retry scheduled"`},
					{"ERROR", `"Payment failed"`},
				},
			},
			{
				Query: "SELECT * FROM logs LIMIT 1",
				ExpectedColumns: []string{"run_id", "row_order", "ts_ns", "service", "sev",
					"trace_id", "span_id", "body", "res", "attr", "sev_num", "name", "scope"},
				Expected: [][]any{
					{"sealed-logs-spans-metrics", int64(1), int64(1797076800000000001),
						"checkout", "ERROR", "abcdef0123456789abcdef0123456789",
						"1234567890abcdef", `"Payment timeout"`,
						`{"host.name":"ci-runner-1","service.name":"checkout"}`,
						`{"attempt":9007199254740993,"retry":true}`,
						int64(17), nil, "billing"},
				},
			},
			{
				// Card 19 columns (decision 7): sev_num and scope are
				// set on every fixture row; name (eventName) is absent
				// on all of them, so it reads NULL.
				Query:           "SELECT sev_num, name, scope FROM logs ORDER BY row_order",
				ExpectedColumns: []string{"sev_num", "name", "scope"},
				Expected: [][]any{
					{int64(17), nil, "billing"},
					{int64(9), nil, "billing"},
					{int64(17), nil, "billing"},
				},
			},
			{
				// Severity range query on sev_num (the doc/10 gap 1
				// motivation): WARN-and-above means sev_num >= 13.
				Query:    "SELECT ts_ns FROM logs WHERE sev_num >= 13 ORDER BY ts_ns",
				Expected: [][]any{{int64(1797076800000000001)}, {int64(1797076800000000003)}},
			},
			{
				Query:    "SELECT ts_ns FROM logs WHERE scope = 'billing' AND name IS NULL",
				Expected: [][]any{{int64(1797076800000000001)}, {int64(1797076800000000002)}, {int64(1797076800000000003)}},
			},
		},
	},
	{
		Name: "where_comparisons",
		Assertions: []scriptAssertion{
			{
				Query:    "SELECT ts_ns FROM logs WHERE sev = 'ERROR'",
				Expected: [][]any{{int64(1797076800000000001)}, {int64(1797076800000000003)}},
			},
			{
				Query:    "SELECT ts_ns FROM logs WHERE sev != 'ERROR'",
				Expected: [][]any{{int64(1797076800000000002)}},
			},
			{
				Query:    "SELECT ts_ns FROM logs WHERE ts_ns > 1797076800000000001",
				Expected: [][]any{{int64(1797076800000000002)}, {int64(1797076800000000003)}},
			},
			{
				Query:    "SELECT ts_ns FROM logs WHERE ts_ns <= 1797076800000000002",
				Expected: [][]any{{int64(1797076800000000001)}, {int64(1797076800000000002)}},
			},
		},
	},
	{
		Name: "where_logic",
		Assertions: []scriptAssertion{
			{
				Query:    "SELECT ts_ns FROM logs WHERE sev = 'ERROR' AND ts_ns > 1797076800000000001",
				Expected: [][]any{{int64(1797076800000000003)}},
			},
			{
				Query:    "SELECT ts_ns FROM logs WHERE sev = 'INFO' OR ts_ns = 1797076800000000003",
				Expected: [][]any{{int64(1797076800000000002)}, {int64(1797076800000000003)}},
			},
			{
				Query:    "SELECT ts_ns FROM logs WHERE NOT sev = 'ERROR'",
				Expected: [][]any{{int64(1797076800000000002)}},
			},
			{
				Query:    "SELECT ts_ns FROM logs WHERE sev IN ('INFO', 'DEBUG')",
				Expected: [][]any{{int64(1797076800000000002)}},
			},
			{
				Query:    "SELECT ts_ns FROM logs WHERE ts_ns IN (1797076800000000001, 1797076800000000003)",
				Expected: [][]any{{int64(1797076800000000001)}, {int64(1797076800000000003)}},
			},
			{
				Query:    "SELECT ts_ns FROM logs WHERE body LIKE '%retry%'",
				Expected: [][]any{{int64(1797076800000000002)}},
			},
			{
				Query:    "SELECT ts_ns FROM logs WHERE sev LIKE 'ERR%'",
				Expected: [][]any{{int64(1797076800000000001)}, {int64(1797076800000000003)}},
			},
			{
				Query:    "SELECT ts_ns FROM logs WHERE trace_id IS NULL",
				Expected: [][]any{{int64(1797076800000000002)}},
			},
			{
				Query:    "SELECT ts_ns FROM logs WHERE trace_id IS NOT NULL",
				Expected: [][]any{{int64(1797076800000000001)}, {int64(1797076800000000003)}},
			},
		},
	},
	{
		Name: "where_placeholders",
		Assertions: []scriptAssertion{
			{
				Query:    "SELECT ts_ns FROM logs WHERE sev = ?",
				Args:     []any{"ERROR"},
				Expected: [][]any{{int64(1797076800000000001)}, {int64(1797076800000000003)}},
			},
			{
				Query:    "SELECT ts_ns FROM logs WHERE ts_ns > ? AND sev = ?",
				Args:     []any{int64(1797076800000000001), "ERROR"},
				Expected: [][]any{{int64(1797076800000000003)}},
			},
			{
				Query:    "SELECT ts_ns FROM logs ORDER BY ts_ns DESC LIMIT ?",
				Args:     []any{int64(2)},
				Expected: [][]any{{int64(1797076800000000003)}, {int64(1797076800000000002)}},
			},
		},
	},
}

// TestScriptLogsWhere runs the logs WHERE scripts on both paths.
func TestScriptLogsWhere(t *testing.T) { runScripts(t, logsWhereScripts) }
