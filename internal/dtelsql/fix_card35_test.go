package dtelsql

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// Card 35 (second-review wave B, review-codex-2.txt R4 and R9)
// driver-level regression tests. Every query case runs BOTH paths
// (db.QueryContext direct and Prepare + Stmt.QueryContext), consumes
// all rows and checks Rows.Err and Close, per the review's evidence
// rules.

// queryBothPathsTyped runs q through the direct path and the prepared
// path, consuming every row and checking Rows.Err and Close on both,
// and returns the column names, the database type names and the
// scanned rows after asserting both paths agree.
func queryBothPathsTyped(t *testing.T, db *sql.DB, q string, args ...any) (cols, types []string, rows [][]any) {
	t.Helper()
	type result struct {
		cols  []string
		types []string
		rows  [][]any
	}
	run := func(query func() (*sql.Rows, error)) result {
		r, err := query()
		if err != nil {
			t.Fatalf("Query(%q): %v", q, err)
		}
		defer r.Close()
		res := result{}
		res.cols, err = r.Columns()
		if err != nil {
			t.Fatalf("Columns: %v", err)
		}
		cts, err := r.ColumnTypes()
		if err != nil {
			t.Fatalf("ColumnTypes: %v", err)
		}
		for _, c := range cts {
			res.types = append(res.types, c.DatabaseTypeName())
		}
		for r.Next() {
			vals := make([]any, len(res.cols))
			dest := make([]any, len(res.cols))
			for i := range vals {
				dest[i] = &vals[i]
			}
			if err := r.Scan(dest...); err != nil {
				t.Fatalf("Scan: %v", err)
			}
			res.rows = append(res.rows, vals)
		}
		if err := r.Err(); err != nil {
			t.Fatalf("Rows.Err: %v", err)
		}
		if err := r.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		return res
	}
	direct := run(func() (*sql.Rows, error) {
		return db.QueryContext(context.Background(), q, args...)
	})
	st, err := db.Prepare(q)
	if err != nil {
		t.Fatalf("Prepare(%q): %v", q, err)
	}
	defer st.Close()
	prepared := run(func() (*sql.Rows, error) {
		return st.QueryContext(context.Background(), args...)
	})
	if strings.Join(direct.cols, ",") != strings.Join(prepared.cols, ",") {
		t.Fatalf("path column mismatch: %v vs %v", direct.cols, prepared.cols)
	}
	if strings.Join(direct.types, ",") != strings.Join(prepared.types, ",") {
		t.Fatalf("path type mismatch for %q: direct %v vs prepared %v", q, direct.types, prepared.types)
	}
	if len(direct.rows) != len(prepared.rows) {
		t.Fatalf("path row-count mismatch for %q: direct %d, prepared %d", q, len(direct.rows), len(prepared.rows))
	}
	for i := range direct.rows {
		if fmt.Sprintf("%v", direct.rows[i]) != fmt.Sprintf("%v", prepared.rows[i]) {
			t.Fatalf("path row %d mismatch for %q: direct %v, prepared %v", i, q, direct.rows[i], prepared.rows[i])
		}
	}
	return direct.cols, direct.types, direct.rows
}

// TestFix35BindProjectionTypes is R4's core: a projected ? placeholder
// in a grouped query carries its type from THIS execution's normalized
// argument (int64 BIGINT, string TEXT, bool BOOL, float64 DOUBLE), and
// a NULL bind keeps the documented untyped header. Previously the
// Prepare-time empty type name reached the caller, which made the CLI
// fail a valid projection with "unknown driver type \"\"".
func TestFix35BindProjectionTypes(t *testing.T) {
	db := openFixture(t)
	cases := []struct {
		name     string
		arg      any
		wantType string
		wantVal  any
	}{
		{"int64", int64(9007199254740993), "BIGINT", int64(9007199254740993)},
		{"string", "hello", "TEXT", "hello"},
		{"bool", true, "BOOL", true},
		{"float64", 2.5, "DOUBLE", 2.5},
		{"null", nil, "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cols, types, rows := queryBothPathsTyped(t, db, "SELECT ?, COUNT(*) FROM logs", tc.arg)
			if len(cols) != 2 || cols[0] != "?" || cols[1] != "COUNT(*)" {
				t.Fatalf("columns = %v", cols)
			}
			if types[0] != tc.wantType || types[1] != "BIGINT" {
				t.Errorf("types = %v, want [%q BIGINT]", types, tc.wantType)
			}
			if len(rows) != 1 {
				t.Fatalf("rows = %d, want 1 (the global group)", len(rows))
			}
			if rows[0][0] != tc.wantVal || rows[0][1] != int64(3) {
				t.Errorf("row = %v, want [%v 3]", rows[0], tc.wantVal)
			}
		})
	}
}

// TestFix35BindProjectionEmptyHaving proves the specialized metadata
// does not depend on any row being produced: an empty HAVING result
// still reports the execution's bind type (the old code could only
// have guessed from row one, which does not exist here).
func TestFix35BindProjectionEmptyHaving(t *testing.T) {
	db := openFixture(t)
	cols, types, rows := queryBothPathsTyped(t, db,
		"SELECT ?, COUNT(*) FROM logs GROUP BY sev HAVING COUNT(*) > 100", int64(7))
	if len(rows) != 0 {
		t.Fatalf("rows = %d, want 0 (empty HAVING result)", len(rows))
	}
	if types[0] != "BIGINT" || types[1] != "BIGINT" {
		t.Errorf("types = %v, want [BIGINT BIGINT] even with zero rows", types)
	}
	if cols[0] != "?" {
		t.Errorf("columns = %v", cols)
	}
}

// TestFix35BindProjectionRepeatedConcurrent proves each execution of
// one prepared statement sees its OWN result types: repeated
// executions with changing argument types, then concurrent executions
// with different types on the same statement. The shared plan must
// stay untouched (the specialization happens on the copied Rows.defs).
func TestFix35BindProjectionRepeatedConcurrent(t *testing.T) {
	db := openFixture(t)
	st, err := db.Prepare("SELECT ?, COUNT(*) FROM logs")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer st.Close()
	seq := []struct {
		arg      any
		wantType string
	}{
		{int64(1), "BIGINT"},
		{"text", "TEXT"},
		{true, "BOOL"},
		{2.5, "DOUBLE"},
		{nil, ""},
		{int64(2), "BIGINT"},
	}
	check := func(arg any, wantType string) error {
		rows, err := st.QueryContext(context.Background(), arg)
		if err != nil {
			return err
		}
		defer rows.Close()
		cts, err := rows.ColumnTypes()
		if err != nil {
			return err
		}
		if got := cts[0].DatabaseTypeName(); got != wantType {
			return fmt.Errorf("arg %v (%T): type = %q, want %q", arg, arg, got, wantType)
		}
		n := 0
		for rows.Next() {
			n++
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("arg %v: rows = %d, want 1", arg, n)
		}
		return rows.Close()
	}
	// Repeated sequential executions with changing types.
	for i, s := range seq {
		if err := check(s.arg, s.wantType); err != nil {
			t.Errorf("sequential execution %d: %v", i, err)
		}
	}
	// Concurrent executions with different types on one statement.
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 10; i++ {
				s := seq[(w+i)%len(seq)]
				if err := check(s.arg, s.wantType); err != nil {
					errs <- fmt.Errorf("worker %d iteration %d: %w", w, i, err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// TestFix35BindProjectionDuplicateLabels proves two distinct
// placeholders both labeled "?" keep their positions and specialize
// independently by ordinal.
func TestFix35BindProjectionDuplicateLabels(t *testing.T) {
	db := openFixture(t)
	cols, types, rows := queryBothPathsTyped(t, db, "SELECT ?, ?, COUNT(*) FROM logs", "a", int64(1))
	wantCols := []string{"?", "?", "COUNT(*)"}
	if strings.Join(cols, ",") != strings.Join(wantCols, ",") {
		t.Errorf("columns = %v, want %v", cols, wantCols)
	}
	wantTypes := []string{"TEXT", "BIGINT", "BIGINT"}
	if strings.Join(types, ",") != strings.Join(wantTypes, ",") {
		t.Errorf("types = %v, want %v", types, wantTypes)
	}
	if len(rows) != 1 || rows[0][0] != "a" || rows[0][1] != int64(1) || rows[0][2] != int64(3) {
		t.Errorf("rows = %v", rows)
	}
}

// TestFix35BindProjectionGroupedComposition composes the fix with
// card 32's grouped constants (D119: literals keep their Prepare-time
// types next to the specialized bind) and with GROUP BY keys.
func TestFix35BindProjectionGroupedComposition(t *testing.T) {
	db := openFixture(t)
	// A literal, a bind and an aggregate side by side, grouped.
	_, types, rows := queryBothPathsTyped(t, db,
		"SELECT 'lit', ?, COUNT(*) FROM logs GROUP BY sev ORDER BY sev", int64(9))
	wantTypes := []string{"TEXT", "BIGINT", "BIGINT"}
	if strings.Join(types, ",") != strings.Join(wantTypes, ",") {
		t.Errorf("types = %v, want %v", types, wantTypes)
	}
	if len(rows) != 2 {
		t.Fatalf("rows = %d, want 2 groups (ERROR, INFO)", len(rows))
	}
	for _, r := range rows {
		if r[0] != "lit" || r[1] != int64(9) {
			t.Errorf("row = %v, want [lit 9 <count>]", r)
		}
	}
	// A string bind with GROUP BY: the bind type follows the argument,
	// not the group key.
	_, types2, _ := queryBothPathsTyped(t, db,
		"SELECT ?, COUNT(*) FROM logs GROUP BY sev", "s")
	if types2[0] != "TEXT" {
		t.Errorf("types = %v, want TEXT for the string bind", types2)
	}
}

// TestFix35LimitBindErrorRedacted is R9's core: the LIMIT binding
// error reports only the bind ordinal, the actual type and the
// expected range - never the argument value, which can carry
// sensitive payloads and embedded newlines into CI logs.
func TestFix35LimitBindErrorRedacted(t *testing.T) {
	db := openFixture(t)
	const sentinel = "SENTINELVALUE"
	multiline := sentinel + "\nSECOND LINE\nTHIRD"
	cases := []struct {
		name      string
		arg       any
		wantInErr []string
		noEcho    []string
	}{
		{"multiline string", multiline, []string{"placeholder v1", "string", "range 0.."}, []string{sentinel, "SECOND LINE", "THIRD"}},
		{"negative int64", int64(-5), []string{"placeholder v1", "int64"}, []string{"-5"}},
		{"float64", 2.5, []string{"placeholder v1", "float64"}, []string{"2.5"}},
		{"bool", true, []string{"placeholder v1", "bool"}, []string{"true"}},
		// nil carries no payload: %T prints the type name "<nil>",
		// which is not argument data.
		{"null", nil, []string{"placeholder v1", "<nil>"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Direct path: the error surfaces from QueryContext.
			_, err := db.QueryContext(context.Background(), "SELECT row_order FROM logs LIMIT ?", tc.arg)
			if err == nil {
				t.Fatalf("direct path: expected an error")
			}
			checkRedacted(t, "direct", err, tc.wantInErr, tc.noEcho)
			// Prepared path: the same error through Stmt.QueryContext.
			st, perr := db.Prepare("SELECT row_order FROM logs LIMIT ?")
			if perr != nil {
				t.Fatalf("Prepare: %v", perr)
			}
			defer st.Close()
			_, err = st.QueryContext(context.Background(), tc.arg)
			if err == nil {
				t.Fatalf("prepared path: expected an error")
			}
			checkRedacted(t, "prepared", err, tc.wantInErr, tc.noEcho)
		})
	}
}

// checkRedacted asserts an error message carries the expected
// non-data details and none of the forbidden echoes.
func checkRedacted(t *testing.T, path string, err error, wantInErr, noEcho []string) {
	t.Helper()
	msg := err.Error()
	for _, w := range wantInErr {
		if !strings.Contains(msg, w) {
			t.Errorf("%s path: error %q does not contain %q", path, msg, w)
		}
	}
	for _, bad := range noEcho {
		if strings.Contains(msg, bad) {
			t.Errorf("%s path: error echoes forbidden data %q: %q", path, bad, msg)
		}
	}
}

// TestFix35LikePatternErrorRedacted proves a LIKE pattern compilation
// error never echoes the pattern: a bound pattern is argument data,
// and the wrapped regexp error can include it (syntax.Error carries
// the offending expression). The error names the pattern's origin
// (the bind ordinal) and the syntax error code only.
func TestFix35LikePatternErrorRedacted(t *testing.T) {
	db := openFixture(t)
	// Invalid UTF-8 makes regexp.Compile fail; the sentinel rides
	// along so any echo is detectable.
	pattern := "\xff\xfeSENTINELPATTERN%\nsecond line"
	for _, path := range []string{"direct", "prepared"} {
		t.Run(path, func(t *testing.T) {
			var rows *sql.Rows
			var err error
			if path == "direct" {
				rows, err = db.QueryContext(context.Background(),
					"SELECT row_order FROM logs WHERE sev LIKE ?", pattern)
			} else {
				st, perr := db.Prepare("SELECT row_order FROM logs WHERE sev LIKE ?")
				if perr != nil {
					t.Fatalf("Prepare: %v", perr)
				}
				defer st.Close()
				rows, err = st.QueryContext(context.Background(), pattern)
			}
			if err != nil {
				// A prepare-time error is also acceptable only if
				// redacted; today the compile happens per execution.
				checkRedacted(t, path, err, []string{"placeholder v1"}, []string{"SENTINELPATTERN", "second line", "\xff\xfe"})
				return
			}
			defer rows.Close()
			for rows.Next() {
			}
			err = rows.Err()
			if err == nil {
				t.Fatalf("%s path: expected a LIKE compilation error", path)
			}
			checkRedacted(t, path, err,
				[]string{"placeholder v1", "LIKE pattern"},
				[]string{"SENTINELPATTERN", "second line", "\xff\xfe"})
			if err := rows.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		})
	}
}
