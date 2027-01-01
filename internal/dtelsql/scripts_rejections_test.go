package dtelsql

import "testing"

// Card 15 script file: the deliberate rejections. Each assertion
// expects the "unsupported feature" error shape (prefix
// "dtelsql: unsupported feature: ", the feature named, and the
// ErrUnsupported sentinel - checked by the harness, D44). The exact
// messages were verified by running each query through cmd/poc
// against the fixture. Both paths must produce the identical error:
// direct via db.Query (the fast path declines with driver.ErrSkip
// and database/sql's prepare fallback surfaces the same planning
// error, D24) and prepared via db.Prepare (planning is eager, D18).

var rejectionScripts = []script{
	{
		Name: "unsupported_feature_rejections",
		Assertions: []scriptAssertion{
			// Card 26 (doc/13 delivery step 3, anticipated at
			// binding time): the old trace-join rejection moved
			// because binding now resolves its references - its
			// bare ts_ns is AMBIGUOUS across logs and spans, so it
			// fails at Prepare with a plain ambiguity error (third
			// assertion below), not with the JOIN feature error.
			// The JOIN feature error itself now covers (a) truly
			// unsupported join shapes, rejected at Prepare, and
			// (b) since card 28, ON key shapes outside the LEAD-A2
			// whitelist - trace-only ON with the second-key hint.
			{
				Query:       "SELECT ts_ns FROM logs RIGHT JOIN spans ON logs.trace_id = spans.trace_id",
				ExpectedErr: "dtelsql: unsupported feature: RIGHT JOIN",
			},
			{
				Query:       "SELECT ts_ns FROM logs CROSS JOIN spans ON logs.trace_id = spans.trace_id",
				ExpectedErr: "dtelsql: unsupported feature: CROSS JOIN",
			},
			{
				// The former trace-join rejection, now pinned as
				// the ambiguity rejection the proposal names: a
				// plain semantic error with the qualify suggestion,
				// on both paths. (The query is also trace-only ON,
				// but the binding error keeps precedence over the
				// whitelist rejection - doc/13 delivery step 3.)
				Query:       "SELECT ts_ns FROM logs JOIN spans ON logs.trace_id = spans.trace_id",
				ExpectedErr: "ambiguous",
			},
			{
				// Card 28 (LEAD-A2, doc/13 delivery step 3): a
				// cleanly bound TRACE-ONLY ON is rejected at
				// Prepare with ErrUnsupported. Two assertions pin
				// the shape and the hint naming the missing
				// second key.
				Query:       "SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id",
				ExpectedErr: "dtelsql: unsupported feature: ON trace_id equality alone",
			},
			{
				Query:       "SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id",
				ExpectedErr: "add the missing second key: span_id = span_id or parent_id = span_id",
			},
			// Card 32: GROUP BY and COUNT(*) are no longer
			// blanket-rejected (doc/16); the shapes kept here are
			// the ones the narrow aggregation path still refuses -
			// a positional GROUP BY key and DISTINCT inside an
			// aggregate.
			{
				Query:       "SELECT sev FROM logs GROUP BY 1",
				ExpectedErr: "dtelsql: unsupported feature: positional or literal GROUP BY key",
			},
			{
				Query:       "SELECT ts_ns FROM logs WHERE ts_ns IN (SELECT ts_ns FROM spans)",
				ExpectedErr: "dtelsql: unsupported feature: IN with subqueries",
			},
			{
				Query:       "SELECT COUNT(DISTINCT sev) FROM logs",
				ExpectedErr: "dtelsql: unsupported feature: DISTINCT inside aggregate",
			},
			{
				Query:       "SELECT UPPER(sev) FROM logs",
				ExpectedErr: "dtelsql: unsupported feature: functions or aggregates",
			},
			{
				Query:       "DELETE FROM logs",
				ExpectedErr: "dtelsql: unsupported feature: DELETE statements (read-only SELECT only)",
			},
		},
	},
}

// TestScriptRejections runs the rejection scripts on both paths.
func TestScriptRejections(t *testing.T) { runScripts(t, rejectionScripts) }
