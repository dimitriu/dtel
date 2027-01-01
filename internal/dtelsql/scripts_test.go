package dtelsql

import (
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// Card 15 (test-suite layer 3, doc/09 sec 1 and sec 9 item 3):
// gms-style script tests. The shape mirrors dolthub/go-mysql-server's
// enginetest ScriptTest (doc/09 sec 1): a named script holding a list
// of assertions {Query, Expected, ExpectedErr, ExpectedColumns} - plus
// Args for ? placeholders, the analog of gms's Bindings. Scripts live
// in themed files (scripts_logs_where_test.go,
// scripts_spans_order_test.go, scripts_metrics_val_test.go,
// scripts_rejections_test.go); this file is only the harness.
//
// Every assertion runs TWICE against the sealed fixture: direct via
// db.Query (the QueryerContext fast path, with database/sql's own
// prepare fallback when the fast path declines, D24) and prepared via
// db.Prepare + stmt.Query (the prepare fallback path, D18/D35). The
// harness fails if the two paths disagree, so each script pins both
// paths at once - the gms TestScriptPrepared pattern (doc/09 sec 1).
// Expected values are derived from the fixture data (cmd/dtelcat) and
// were verified by running each query through cmd/poc, not invented.

// scriptAssertion is one query assertion in a script.
type scriptAssertion struct {
	// Query is the SQL text; Args are the positional ? arguments
	// (nil when the query has no placeholders).
	Query string
	Args  []any
	// Expected lists the expected rows in order, each a []any of
	// the values database/sql delivers into *any destinations:
	// int64, float64, bool, string, nil. Nil or empty means "expect
	// zero rows". Ignored when ExpectedErr is set.
	Expected [][]any
	// ExpectedErr is a substring the query error must contain; when
	// set the query must fail. If it starts with
	// "dtelsql: unsupported feature:" the error must also wrap
	// ErrUnsupported (the rejection shape, D44).
	ExpectedErr string
	// ExpectedColumns, when non-nil, must equal rows.Columns().
	ExpectedColumns []string
}

// script is a named group of assertions (gms ScriptTest.Name).
type script struct {
	Name       string
	Assertions []scriptAssertion
}

// scriptResult is the observed outcome of one assertion on one path.
type scriptResult struct {
	cols []string
	rows [][]any
	err  error // nil means success
}

// runScripts runs every script as a subtest against the fixture.
func runScripts(t *testing.T, scripts []script) {
	t.Helper()
	db := openFixture(t)
	for _, s := range scripts {
		t.Run(s.Name, func(t *testing.T) {
			for _, a := range s.Assertions {
				runScriptAssertion(t, db, a)
			}
		})
	}
}

// runScriptAssertion runs one assertion on BOTH paths as nested
// subtests ("direct" and "prepared"), checks each result against the
// expectations, then fails if the two paths disagree.
func runScriptAssertion(t *testing.T, db *sql.DB, a scriptAssertion) {
	t.Helper()
	name := a.Query
	if len(a.Args) > 0 {
		name = fmt.Sprintf("%s %v", a.Query, a.Args)
	}
	t.Run(name, func(t *testing.T) {
		var direct, prepared scriptResult
		t.Run("direct", func(t *testing.T) {
			direct = execScriptDirect(t, db, a)
			checkScriptExpectations(t, a, direct)
		})
		t.Run("prepared", func(t *testing.T) {
			prepared = execScriptPrepared(t, db, a)
			checkScriptExpectations(t, a, prepared)
		})
		if scriptErrString(direct.err) != scriptErrString(prepared.err) ||
			!reflect.DeepEqual(direct.cols, prepared.cols) ||
			!scriptRowsEqual(direct.rows, prepared.rows) {
			t.Errorf("direct and prepared paths disagree:\n  direct:   cols=%v rows=%v err=%v\n  prepared: cols=%v rows=%v err=%v",
				direct.cols, direct.rows, direct.err, prepared.cols, prepared.rows, prepared.err)
		}
	})
}

// execScriptDirect runs the assertion through db.Query: the
// QueryerContext fast path (Conn.QueryContext), with database/sql's
// own prepare fallback when the fast path returns driver.ErrSkip
// (D24) - so planning rejections surface here too, identically to
// the prepared path.
func execScriptDirect(t *testing.T, db *sql.DB, a scriptAssertion) scriptResult {
	t.Helper()
	rows, err := db.Query(a.Query, a.Args...)
	if err != nil {
		return scriptResult{err: err}
	}
	defer rows.Close()
	return collectScriptRows(t, rows)
}

// execScriptPrepared runs the assertion through db.Prepare +
// stmt.Query: the prepare fallback path (Conn.Prepare plans eagerly,
// D18; Stmt.QueryContext executes, D35). A planning rejection
// surfaces from Prepare itself.
func execScriptPrepared(t *testing.T, db *sql.DB, a scriptAssertion) scriptResult {
	t.Helper()
	stmt, err := db.Prepare(a.Query)
	if err != nil {
		return scriptResult{err: err}
	}
	defer stmt.Close()
	rows, err := stmt.Query(a.Args...)
	if err != nil {
		return scriptResult{err: err}
	}
	defer rows.Close()
	return collectScriptRows(t, rows)
}

// collectScriptRows reads every row of a successful query into []any
// values (the same shape queryAll uses) and captures rows.Err().
func collectScriptRows(t *testing.T, rows *sql.Rows) scriptResult {
	t.Helper()
	res := scriptResult{}
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("Columns: %v", err)
	}
	res.cols = cols
	for rows.Next() {
		vals := make([]any, len(cols))
		dest := make([]any, len(cols))
		for i := range vals {
			dest[i] = &vals[i]
		}
		if err := rows.Scan(dest...); err != nil {
			t.Fatalf("Scan: %v", err)
		}
		res.rows = append(res.rows, vals)
	}
	res.err = rows.Err()
	return res
}

// checkScriptExpectations compares one path's result with the
// assertion's expectations.
func checkScriptExpectations(t *testing.T, a scriptAssertion, got scriptResult) {
	t.Helper()
	if a.ExpectedErr != "" {
		if got.err == nil {
			t.Errorf("query succeeded with %d rows, want error containing %q", len(got.rows), a.ExpectedErr)
			return
		}
		if !strings.Contains(got.err.Error(), a.ExpectedErr) {
			t.Errorf("error %q does not contain %q", got.err, a.ExpectedErr)
		}
		if strings.HasPrefix(a.ExpectedErr, "dtelsql: unsupported feature:") &&
			!errors.Is(got.err, ErrUnsupported) {
			t.Errorf("error %q does not wrap ErrUnsupported", got.err)
		}
		return
	}
	if got.err != nil {
		t.Errorf("unexpected query error: %v", got.err)
		return
	}
	if a.ExpectedColumns != nil && !reflect.DeepEqual(got.cols, a.ExpectedColumns) {
		t.Errorf("columns = %v, want %v", got.cols, a.ExpectedColumns)
	}
	if !scriptRowsEqual(got.rows, a.Expected) {
		t.Errorf("rows = %v, want %v", got.rows, a.Expected)
	}
}

// scriptRowsEqual compares two row lists order-sensitively; nil and
// empty both mean zero rows.
func scriptRowsEqual(a, b [][]any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !reflect.DeepEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

// scriptErrString renders an error for comparison; nil maps to "".
func scriptErrString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
