package dtelsql

import "testing"

// Card 15 script file: metrics val typing coverage (val_int above
// 2^53, val_double, val_text NaN, all-NULL distribution rows, the
// raw histogram JSON column) plus SELECT * and ? placeholders.
// Expected values derived from the fixture with cmd/dtelcat and
// verified through cmd/poc. Fixture metrics (all ts_ns
// ...001000): orders gauge unit "1" val "9007199254740993" ->
// val_int; payments.total sum monotonic cumulative unit USD val
// 42.5 (JSON number) -> val_double; conversion.ratio gauge val
// "NaN" -> val_text; payment.duration histogram -> all val_* NULL
// with the raw protojson object in the histogram column (D32/D33).

var metricsValScripts = []script{
	{
		Name: "val_typing",
		Assertions: []scriptAssertion{
			{
				Query:           "SELECT name, val_int, val_double, val_text FROM metrics ORDER BY name",
				ExpectedColumns: []string{"name", "val_int", "val_double", "val_text"},
				Expected: [][]any{
					{"conversion.ratio", nil, nil, "NaN"},
					{"orders", int64(9007199254740993), nil, nil},
					{"payment.duration", nil, nil, nil},
					{"payments.total", nil, 42.5, nil},
				},
			},
			{
				Query:    "SELECT name, val_int FROM metrics WHERE val_int IS NOT NULL",
				Expected: [][]any{{"orders", int64(9007199254740993)}},
			},
			{
				Query:    "SELECT name FROM metrics WHERE val_double = 42.5",
				Expected: [][]any{{"payments.total"}},
			},
			{
				Query:    "SELECT name FROM metrics WHERE val_text = 'NaN'",
				Expected: [][]any{{"conversion.ratio"}},
			},
			{
				Query:    "SELECT name, monotonic, temporality, flags FROM metrics WHERE kind = 'sum'",
				Expected: [][]any{{"payments.total", true, "cumulative", nil}},
			},
		},
	},
	{
		Name: "val_distribution_and_placeholders",
		Assertions: []scriptAssertion{
			{
				Query:           "SELECT name, histogram FROM metrics WHERE kind = 'histogram'",
				ExpectedColumns: []string{"name", "histogram"},
				Expected: [][]any{
					{"payment.duration",
						`{"bucketCounts":["1","2","0"],"count":"3","explicitBounds":[0.1,0.5],"sum":0.9,"timeUnixNano":"1797076800000001000"}`},
				},
			},
			{
				Query:    "SELECT name FROM metrics WHERE val_int = ?",
				Args:     []any{int64(9007199254740993)},
				Expected: [][]any{{"orders"}},
			},
			{
				Query:    "SELECT name, val_double FROM metrics WHERE name = ?",
				Args:     []any{"payments.total"},
				Expected: [][]any{{"payments.total", 42.5}},
			},
		},
	},
	{
		Name: "column_selection_star",
		Assertions: []scriptAssertion{
			{
				Query: "SELECT * FROM metrics LIMIT 1",
				ExpectedColumns: []string{"run_id", "row_order", "ts_ns", "start_ts_ns",
					"name", "kind", "unit", "temporality", "monotonic", "flags",
					"val_int", "val_double", "val_text", "exemplars", "histogram",
					"exponential_histogram", "summary", "service", "res", "attr", "scope"},
				Expected: [][]any{
					{"sealed-logs-spans-metrics", int64(1), int64(1797076800000001000), nil,
						"orders", "gauge", "1", nil, nil, nil,
						int64(9007199254740993), nil, nil, nil, nil, nil, nil,
						"checkout", `{"service.name":"checkout"}`, `{}`, "billing"},
				},
			},
			{
				// Card 19 column (decision 7): every fixture metric
				// carries the scope name.
				Query:           "SELECT name, scope FROM metrics ORDER BY name",
				ExpectedColumns: []string{"name", "scope"},
				Expected: [][]any{
					{"conversion.ratio", "billing"},
					{"orders", "billing"},
					{"payment.duration", "billing"},
					{"payments.total", "billing"},
				},
			},
		},
	},
}

// TestScriptMetricsVal runs the metrics val scripts on both paths.
func TestScriptMetricsVal(t *testing.T) { runScripts(t, metricsValScripts) }
