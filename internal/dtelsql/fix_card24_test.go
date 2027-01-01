package dtelsql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// Card 24 (wave 3 review fixes, review-codex-1.txt findings 8, 10 and
// 11): parser and session hardening regression tests.
//
// Finding 8: explicit named binds (':v2', standalone ':v1', a named
// LIMIT) are rejected at the token/source boundary before vitess
// normalization, while literal and commented colons (strings
// containing ':v1', quoted identifiers, comments) keep working.
// Finding 10: relative DSNs are anchored to an absolute path once per
// database handle at connector creation (Driver.OpenConnector), so
// run_id derives from the absolute directory and an os.Chdir between
// queries cannot redirect an existing *sql.DB. Finding 11: cancellation
// is polled at execution entry, between scanner fragments and skipped
// lines, before and after the sort and before each ordered row is
// published.
//
// Every query runs on BOTH paths (db.QueryContext direct and
// db.PrepareContext + stmt.QueryContext prepared), consuming Rows.Next
// and checking Rows.Err, per the review's instructions. Cancellation
// tests use the deterministic test-only hooks (testScanHook D37,
// testScannerHook/testDrainHook/testSortHook/testSortCompareHook D74/
// D75) - no sleeps, no timing. Each test fails on the unfixed code;
// verified in a scratch worktree at the parent commit (see LEDGER.md).
// The chdir tests are isolated and non-parallel (package convention:
// no test calls t.Parallel) and restore the working directory.

// fix24Result is the outcome of one query execution on one path.
type fix24Result struct {
	cols []string
	rows [][]any
	err  error // query-time error, or the final Rows.Err after iteration
}

// fix24RunPath runs the query on one database/sql path, consuming all
// rows and the final Rows.Err. path "direct" is db.QueryContext (the
// QueryerContext fast path with database/sql's prepare fallback);
// path "prepared" is db.PrepareContext + stmt.QueryContext.
func fix24RunPath(t *testing.T, db *sql.DB, path, query string, args ...any) fix24Result {
	t.Helper()
	ctx := context.Background()
	var r *sql.Rows
	var err error
	switch path {
	case "direct":
		r, err = db.QueryContext(ctx, query, args...)
	case "prepared":
		var stmt *sql.Stmt
		stmt, err = db.PrepareContext(ctx, query)
		if err == nil {
			defer stmt.Close()
			r, err = stmt.QueryContext(ctx, args...)
		}
	default:
		t.Fatalf("unknown path %q", path)
	}
	if err != nil {
		return fix24Result{err: err}
	}
	defer r.Close()
	res := fix24Result{}
	res.cols, err = r.Columns()
	if err != nil {
		t.Fatalf("Columns: %v", err)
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
	res.err = r.Err()
	return res
}

// fix24RowOrders flattens single-column int64 results to a plain slice.
func fix24RowOrders(t *testing.T, res fix24Result) []int64 {
	t.Helper()
	var out []int64
	for _, row := range res.rows {
		n, ok := row[0].(int64)
		if !ok {
			t.Fatalf("row value %v (%T) is not int64", row[0], row[0])
		}
		out = append(out, n)
	}
	return out
}

// fix24ExpectReject runs the query on both paths and asserts a
// named-bind rejection with the identical error string on both (one
// error source, D18/D24).
func fix24ExpectNamedBindReject(t *testing.T, db *sql.DB, query string, wantName string, args ...any) {
	t.Helper()
	var errs []string
	for _, path := range []string{"direct", "prepared"} {
		res := fix24RunPath(t, db, path, query, args...)
		if res.err == nil {
			t.Errorf("%s: query returned rows %v, want a named-bind rejection", path, res.rows)
			continue
		}
		if !errors.Is(res.err, ErrUnsupported) {
			t.Errorf("%s: error is not ErrUnsupported: %v", path, res.err)
		}
		if !strings.HasPrefix(res.err.Error(), "dtelsql: unsupported feature: ") {
			t.Errorf("%s: error %q lacks the unsupported-feature prefix", path, res.err)
		}
		if !strings.Contains(res.err.Error(), "named bind variable :"+wantName) {
			t.Errorf("%s: error %q does not name the bind :%s", path, res.err, wantName)
		}
		errs = append(errs, res.err.Error())
	}
	if len(errs) == 2 && errs[0] != errs[1] {
		t.Errorf("path mismatch: direct %q vs prepared %q", errs[0], errs[1])
	}
}

// ---------------------------------------------------------------------------
// Finding 8: named binds masquerading as positional parameters
// ---------------------------------------------------------------------------

// TestFix24NamedBindReversedOrdinals is the review's headline
// reproducer: "SELECT row_order FROM logs WHERE sev = :v2 AND service
// = ?" with arguments ("checkout", "ERROR"). On the unfixed code
// vitess names the explicit :v2 and the ? as v2 and v1, the ordinal
// set {1,2} passes validation and the query silently mis-binds,
// returning rows 1 and 3 (sev gets the SECOND argument). It must now
// be rejected on both paths.
func TestFix24NamedBindReversedOrdinals(t *testing.T) {
	db := openFixture(t)
	fix24ExpectNamedBindReject(t, db,
		"SELECT row_order FROM logs WHERE sev = :v2 AND service = ?", "v2",
		"checkout", "ERROR")
	// The mirrored shape: ? first, explicit bind second.
	fix24ExpectNamedBindReject(t, db,
		"SELECT row_order FROM logs WHERE sev = ? AND service = :v2", "v2",
		"ERROR", "checkout")
}

// TestFix24NamedBindStandalone: a standalone ':v1' passes ordinal
// validation on the unfixed code (the set {1} is exactly 1..1) and
// binds the first argument; it must be rejected. This subsumes the
// former parser_test.go case "WHERE sev = :v1 AND service = ?" (pinned
// there as the plain duplicate-ordinal error), which the review notes
// does not catch the masquerade; that case moved here with the new
// expectation.
func TestFix24NamedBindStandalone(t *testing.T) {
	db := openFixture(t)
	fix24ExpectNamedBindReject(t, db,
		"SELECT row_order FROM logs WHERE sev = :v1", "v1", "ERROR")
	fix24ExpectNamedBindReject(t, db,
		"SELECT * FROM logs WHERE sev = :v1 AND service = ?", "v1", "ERROR", "checkout")
	// A non-v name was already rejected by the AST whitelist; it is
	// now rejected at the source with the same message shape.
	fix24ExpectNamedBindReject(t, db,
		"SELECT * FROM logs WHERE sev = :myvar", "myvar", "ERROR")
}

// TestFix24NamedBindLimit: a named LIMIT (':v1') was treated as LIMIT
// ? on the unfixed code; it must be rejected.
func TestFix24NamedBindLimit(t *testing.T) {
	db := openFixture(t)
	fix24ExpectNamedBindReject(t, db,
		"SELECT row_order FROM logs LIMIT :v1", "v1", 2)
	fix24ExpectNamedBindReject(t, db,
		"SELECT row_order FROM logs LIMIT :v2", "v2", 2)
}

// TestFix24NormalTwoArgQueryStillWorks is the review's required
// positive control: a normal two-argument query with two ? placeholders
// must keep working and bind by ordinal on both paths (rows 1 and 3
// have sev ERROR and service checkout in the fixture).
func TestFix24NormalTwoArgQueryStillWorks(t *testing.T) {
	db := openFixture(t)
	for _, path := range []string{"direct", "prepared"} {
		res := fix24RunPath(t, db, path,
			"SELECT row_order FROM logs WHERE sev = ? AND service = ?", "ERROR", "checkout")
		if res.err != nil {
			t.Errorf("%s: %v", path, res.err)
			continue
		}
		got := fix24RowOrders(t, res)
		if fmt.Sprint(got) != "[1 3]" {
			t.Errorf("%s: rows = %v, want [1 3]", path, got)
		}
	}
}

// TestFix24ColonsPreserved: literal and commented colons must keep
// working - strings containing ':v1' (single and double quotes,
// backslash escapes, doubled-quote escapes, the N'...' national
// form), backtick-quoted identifiers containing colons, and comments
// containing colons ('#', '-- ', '//', '/* */', and versioned comments
// whose version is NOT satisfied by the parser).
func TestFix24ColonsPreserved(t *testing.T) {
	db := openFixture(t)
	// Each case wantRows is the expected row_order list; a nil
	// wantRows with wantErr set expects an error that must NOT be a
	// named-bind rejection.
	cases := []struct {
		name     string
		query    string
		wantRows string
		wantErr  string
	}{
		{"single-quoted string", "SELECT row_order FROM logs WHERE ':v1' = ':v1'", "[1 2 3]", ""},
		{"double-quoted string", `SELECT row_order FROM logs WHERE ":v1" = ":v1"`, "[1 2 3]", ""},
		{"backslash escape", "SELECT row_order FROM logs WHERE 'it\\'s :v1' = 'it\\'s :v1'", "[1 2 3]", ""},
		{"doubled quote escape", "SELECT row_order FROM logs WHERE 'a'' :v1' = 'a'' :v1'", "[1 2 3]", ""},
		// N'...' parses as a UnaryExpr in vitess v0.24.6, which the
		// whitelist rejects as "unary expressions" (pre-existing,
		// unrelated to binds) - the assertion that matters is that
		// the colon inside the national string is NOT read as a
		// named bind.
		{"national string", "SELECT row_order FROM logs WHERE N':v1' = N':v1'", "", "unary expressions"},
		{"string no match", "SELECT row_order FROM logs WHERE body = ':v1'", "[]", ""},
		{"backtick identifier colon", "SELECT `a:v1` FROM logs", "", "unknown column"},
		{"dash dash comment", "SELECT row_order FROM logs -- :v1\nWHERE sev = 'ERROR'", "[1 3]", ""},
		{"hash comment", "SELECT row_order FROM logs # :v1\nWHERE sev = 'ERROR'", "[1 3]", ""},
		{"slash slash comment", "SELECT row_order FROM logs // :v1\nWHERE sev = 'ERROR'", "[1 3]", ""},
		{"block comment", "SELECT row_order FROM logs /* :v2 */ WHERE sev = 'ERROR'", "[1 3]", ""},
		{"block comment between clauses", "SELECT row_order FROM logs WHERE sev = 'ERROR' /* c :v1 */", "[1 3]", ""},
		{"versioned comment not satisfied", "SELECT row_order FROM logs /*!99999 WHERE sev = :v1 */", "[1 2 3]", ""},
		{"versioned comment not satisfied nested", "SELECT row_order FROM logs /*!99999 /* nested :v1 */ still :v2 */ WHERE sev = 'ERROR'", "[1 3]", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, path := range []string{"direct", "prepared"} {
				res := fix24RunPath(t, db, path, tc.query)
				if tc.wantErr != "" {
					if res.err == nil {
						t.Errorf("%s: expected an error containing %q, got rows %v", path, tc.wantErr, res.rows)
						continue
					}
					if strings.Contains(res.err.Error(), "named bind variable") {
						t.Errorf("%s: colon was treated as a named bind: %v", path, res.err)
					}
					if !strings.Contains(res.err.Error(), tc.wantErr) {
						t.Errorf("%s: error %q does not contain %q", path, res.err, tc.wantErr)
					}
					continue
				}
				if res.err != nil {
					t.Errorf("%s: %v", path, res.err)
					continue
				}
				got := fmt.Sprint(fix24RowOrders(t, res))
				if got != tc.wantRows {
					t.Errorf("%s: rows = %s, want %s", path, got, tc.wantRows)
				}
			}
		})
	}
}

// TestFix24NamedBindInExecutedVersionedComment: a versioned comment
// whose version IS satisfied by the parser has its inner tokens parsed
// for real (verified empirically against vitess v0.24.6), so a named
// bind hiding inside one must be rejected exactly like a plain one;
// the guard mirrors the tokenizer's version check (parserCommentVersion).
func TestFix24NamedBindInExecutedVersionedComment(t *testing.T) {
	db := openFixture(t)
	fix24ExpectNamedBindReject(t, db,
		"SELECT row_order FROM logs /*!50000 WHERE sev = :v1 */", "v1")
	fix24ExpectNamedBindReject(t, db,
		"SELECT row_order FROM logs /*! WHERE sev = :v1 */", "v1")
	// The boundary version itself: parserCommentVersion is satisfied
	// by an equal version string.
	fix24ExpectNamedBindReject(t, db,
		"SELECT row_order FROM logs /*!"+parserCommentVersion()+" WHERE sev = :v1 */", "v1")
}

// TestFix24NamedBindUnits is the table-driven unit test of the source
// guard and of planQuery: every reject case must produce the
// ErrUnsupported named-bind error, every preserve case must not.
// Card 34 (R1): the guard is the named-bind view of the unified
// source-token pass (scanSourceTokens), no longer an independent
// textual walker.
func TestFix24NamedBindUnits(t *testing.T) {
	rejects := []struct {
		query string
		name  string
	}{
		{"SELECT row_order FROM logs WHERE sev = :v2 AND service = ?", "v2"},
		{"SELECT row_order FROM logs WHERE sev = :v1", "v1"},
		{"SELECT row_order FROM logs WHERE sev = :foo", "foo"},
		{"SELECT row_order FROM logs WHERE sev=:v1", "v1"},
		{"SELECT row_order FROM logs WHERE sev = :V1", "V1"},
		{"SELECT row_order FROM logs WHERE sev = :_v1", "_v1"},
		{"SELECT row_order FROM logs WHERE sev = :v1.2", "v1.2"},
		{"SELECT row_order FROM logs LIMIT :v1", "v1"},
		{"SELECT row_order FROM logs WHERE sev = ? AND service = :v2", "v2"},
		{"SELECT row_order FROM logs WHERE sev = :v1 AND service = :v2", "v1"},
		{"SELECT row_order FROM logs /*!50000 WHERE sev = :v1 */", "v1"},
		{"SELECT row_order FROM logs WHERE sev = 'a\\\\' AND service = :v1", "v1"},
	}
	for _, tc := range rejects {
		f := scanSourceTokens(tc.query)
		if f.namedBind == "" {
			t.Errorf("scanSourceTokens(%q).namedBind = \"\", want :%s", tc.query, tc.name)
			continue
		}
		err := namedBindError(f.namedBind)
		if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "named bind variable :"+tc.name) {
			t.Errorf("scanSourceTokens(%q) named bind = %v, want ErrUnsupported naming :%s", tc.query, err, tc.name)
		}
		// The same rejection must surface from planQuery.
		if _, perr := planQuery(tc.query); perr == nil || perr.Error() != err.Error() {
			t.Errorf("planQuery(%q) = %v, want the same error %v", tc.query, perr, err)
		}
	}
	preserves := []string{
		"SELECT row_order FROM logs WHERE sev = ? AND service = ?",
		"SELECT ':v1' FROM logs",
		"SELECT row_order FROM logs WHERE body = ':v1'",
		`SELECT row_order FROM logs WHERE body = ":v1"`,
		"SELECT row_order FROM logs WHERE sev = 'it\\'s :v1'",
		"SELECT row_order FROM logs WHERE sev = 'a'' :v1'",
		"SELECT row_order FROM logs WHERE sev = N':v1'",
		"SELECT row_order FROM logs WHERE `a``:v1` = 1",
		"SELECT row_order FROM logs /* :v3 */ WHERE sev = ?",
		"SELECT row_order FROM logs -- :v1\nWHERE sev = 'ERROR'",
		"SELECT row_order FROM logs # :v1\nWHERE sev = 'ERROR'",
		"SELECT row_order FROM logs // :v1\nWHERE sev = 'ERROR'",
		"SELECT row_order FROM logs /*!99999 WHERE sev = :v1 */",
		"SELECT row_order FROM logs /*!80407 WHERE sev = :v1 */",
		// Distinct AST nodes the whitelist rejects itself (not
		// masquerading named binds): ':1' is *sqlparser.Offset,
		// '::list' is sqlparser.ListArg, ':=' is an assignment.
		"SELECT row_order FROM logs WHERE sev = :1",
		"SELECT row_order FROM logs WHERE sev IN ::list",
		// Constructs the tokenizer rejects outright (LEX_ERROR):
		// the guard bails and lets the parser report its own error.
		"SELECT row_order FROM logs WHERE sev = : v1",
		"SELECT row_order FROM logs WHERE sev = 'unterminated :v1",
		"SELECT row_order FROM logs /* unterminated :v1",
	}
	for _, q := range preserves {
		if f := scanSourceTokens(q); f.namedBind != "" {
			t.Errorf("scanSourceTokens(%q).namedBind = %q, want none (colon preserved)", q, f.namedBind)
		}
	}
	// The whitelist still rejects the distinct-node forms with their
	// pinned shapes (the guard deliberately leaves them alone).
	if _, err := planQuery("SELECT row_order FROM logs WHERE sev IN ::list"); err == nil ||
		!strings.Contains(err.Error(), "list bind variables") {
		t.Errorf("IN ::list: err = %v, want the whitelist list-bind rejection", err)
	}
	if _, err := planQuery("SELECT row_order FROM logs WHERE sev = :1"); err == nil ||
		!errors.Is(err, ErrUnsupported) {
		t.Errorf(":1: err = %v, want an ErrUnsupported whitelist rejection", err)
	}
}

// ---------------------------------------------------------------------------
// Finding 10: relative DSNs can identify or read the wrong run
// ---------------------------------------------------------------------------

// fix24Chdir changes the working directory and restores it via
// t.Cleanup. The tests using it are isolated and non-parallel (no test
// in this package calls t.Parallel).
func fix24Chdir(t *testing.T, dir string) {
	t.Helper()
	old, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatalf("Chdir(%s): %v", dir, err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(old); err != nil {
			t.Fatalf("restore working directory: %v", err)
		}
	})
}

// TestFix24RelativeDSNDot: opening "." from inside the fixture must
// yield run_id == the fixture directory name, not "." (the review's
// reproducer). On the unfixed code run_id was ".".
func TestFix24RelativeDSNDot(t *testing.T) {
	abs, err := filepath.Abs(fixtureDir)
	if err != nil {
		t.Fatalf("Abs: %v", err)
	}
	fix24Chdir(t, abs)
	db, err := sql.Open("dtel", ".")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	want := filepath.Base(abs)
	for _, path := range []string{"direct", "prepared"} {
		res := fix24RunPath(t, db, path, "SELECT run_id FROM logs LIMIT 1")
		if res.err != nil {
			t.Errorf("%s: %v", path, res.err)
			continue
		}
		if len(res.rows) != 1 || res.rows[0][0] != want {
			t.Errorf("%s: run_id = %v, want %q (DSN \".\" anchored at Open)", path, res.rows, want)
		}
	}
}

// TestFix24RelativeDSNDotDot: ".." resolves against the working
// directory AT OPEN TIME and is anchored there. A sealed run with a
// subdirectory reads correctly through ".."; an unsealed parent
// refuses with an error naming the anchored absolute parent, and a
// later chdir does not change which directory that is.
func TestFix24RelativeDSNDotDot(t *testing.T) {
	t.Run("sealed parent", func(t *testing.T) {
		dir := writeRun(t, map[string]string{"log": goodLogLine + "\n"})
		sub := filepath.Join(dir, "sub")
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatalf("Mkdir: %v", err)
		}
		fix24Chdir(t, sub)
		db, err := sql.Open("dtel", "..")
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		defer db.Close()
		res := fix24RunPath(t, db, "direct", "SELECT run_id FROM logs")
		if res.err != nil {
			t.Fatalf("query: %v", res.err)
		}
		if len(res.rows) != 1 || res.rows[0][0] != filepath.Base(dir) {
			t.Errorf("run_id = %v, want %q", res.rows, filepath.Base(dir))
		}
	})
	t.Run("unsealed parent names anchored path", func(t *testing.T) {
		abs, err := filepath.Abs(fixtureDir)
		if err != nil {
			t.Fatalf("Abs: %v", err)
		}
		parent := filepath.Dir(abs) // testdata: no manifest.json
		fix24Chdir(t, abs)
		db, err := sql.Open("dtel", "..")
		if err != nil {
			t.Fatalf("sql.Open: %v", err)
		}
		defer db.Close()
		// Move somewhere else entirely AFTER open: the refusal must
		// still name the parent anchored at Open time.
		other := t.TempDir()
		if err := os.Chdir(other); err != nil {
			t.Fatalf("Chdir: %v", err)
		}
		_, err = db.Query("SELECT run_id FROM logs LIMIT 1")
		if err == nil {
			t.Fatal("expected an unsealed-directory refusal, got nil")
		}
		if !strings.Contains(err.Error(), parent) {
			t.Errorf("error %q does not name the anchored parent %q", err, parent)
		}
		if strings.Contains(err.Error(), other) {
			t.Errorf("error %q names the post-open working directory %q; the DSN was not anchored", err, other)
		}
	})
}

// TestFix24ChdirBetweenQueries: an os.Chdir between queries must not
// redirect an existing *sql.DB to another capture (the review's
// requirement). On the unfixed code every query re-resolved the
// relative DSN against the current working directory.
func TestFix24ChdirBetweenQueries(t *testing.T) {
	fixtureAbs, err := filepath.Abs(fixtureDir)
	if err != nil {
		t.Fatalf("Abs: %v", err)
	}
	// A second, distinguishable capture: one log row.
	other := writeRun(t, map[string]string{"log": goodLogLine + "\n"})
	fix24Chdir(t, fixtureAbs)

	db1, err := sql.Open("dtel", ".")
	if err != nil {
		t.Fatalf("sql.Open db1: %v", err)
	}
	defer db1.Close()
	// A driver-level connector opened at the same time anchors too.
	conn1, err := (&Driver{}).OpenConnector(".")
	if err != nil {
		t.Fatalf("OpenConnector: %v", err)
	}

	assertFixture := func(where string, res fix24Result) {
		t.Helper()
		if res.err != nil {
			t.Errorf("%s: %v", where, res.err)
			return
		}
		if len(res.rows) != 1 || res.rows[0][0] != "sealed-logs-spans-metrics" {
			t.Errorf("%s: run_id = %v, want the fixture capture", where, res.rows)
		}
	}
	assertFixture("before chdir", fix24RunPath(t, db1, "direct", "SELECT run_id FROM logs LIMIT 1"))

	// Change the working directory between queries.
	if err := os.Chdir(other); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	assertFixture("after chdir", fix24RunPath(t, db1, "direct", "SELECT run_id FROM logs LIMIT 1"))
	assertFixture("after chdir prepared", fix24RunPath(t, db1, "prepared", "SELECT run_id FROM logs LIMIT 1"))
	// The fixture has 3 logs; the other capture has 1. Count through
	// the same handle to prove the DATA did not move, not just the ID.
	res := fix24RunPath(t, db1, "direct", "SELECT row_order FROM logs")
	if res.err != nil || len(res.rows) != 3 {
		t.Errorf("after chdir: rows = %v err = %v, want the fixture's 3 logs", res.rows, res.err)
	}

	// A connection opened by the anchored connector AFTER the chdir
	// still reads the fixture (driver level).
	dc, err := conn1.Connect(context.Background())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	defer dc.Close()
	drows, err := dc.(driver.QueryerContext).QueryContext(context.Background(),
		"SELECT run_id FROM logs LIMIT 1", nil)
	if err != nil {
		t.Fatalf("driver QueryContext: %v", err)
	}
	defer drows.Close()
	dest := make([]driver.Value, len(drows.Columns()))
	if err := drows.Next(dest); err != nil {
		t.Fatalf("driver Next: %v", err)
	}
	if dest[0] != "sealed-logs-spans-metrics" {
		t.Errorf("driver-level conn after chdir: run_id = %v, want the fixture capture", dest[0])
	}

	// Contrast: a NEW handle opened after the chdir anchors to the new
	// working directory - anchoring is per handle at Open time.
	db2, err := sql.Open("dtel", ".")
	if err != nil {
		t.Fatalf("sql.Open db2: %v", err)
	}
	defer db2.Close()
	res2 := fix24RunPath(t, db2, "direct", "SELECT run_id FROM logs LIMIT 1")
	if res2.err != nil {
		t.Fatalf("db2 query: %v", res2.err)
	}
	if len(res2.rows) != 1 || res2.rows[0][0] != filepath.Base(other) {
		t.Errorf("db2 run_id = %v, want %q (new handle anchors at its own Open)", res2.rows, filepath.Base(other))
	}
}

// TestFix24AbsoluteDSNUnaffected: an absolute DSN keeps working
// unchanged (preserved behavior), and run_id derives from the directory
// name either way.
func TestFix24AbsoluteDSNUnaffected(t *testing.T) {
	abs, err := filepath.Abs(fixtureDir)
	if err != nil {
		t.Fatalf("Abs: %v", err)
	}
	db, err := sql.Open("dtel", abs)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	res := fix24RunPath(t, db, "direct", "SELECT run_id FROM logs LIMIT 1")
	if res.err != nil {
		t.Fatalf("query: %v", res.err)
	}
	if len(res.rows) != 1 || res.rows[0][0] != "sealed-logs-spans-metrics" {
		t.Errorf("run_id = %v, want sealed-logs-spans-metrics", res.rows)
	}
}

// TestFix24EmptyDSNRejectedAtOpen pins the documented DriverContext
// behavior (doc/01 sec 6 gotcha 11): with OpenConnector implemented,
// sql.Open calls it eagerly, so a DSN parse error (empty DSN) now
// surfaces at sql.Open time instead of first use. Directory and
// manifest validation stay lazy (pinned by TestE2EPingMatrix).
func TestFix24EmptyDSNRejectedAtOpen(t *testing.T) {
	if db, err := sql.Open("dtel", ""); err == nil {
		db.Close()
		t.Error("sql.Open with empty DSN: want an error at Open time (eager OpenConnector)")
	} else if !strings.Contains(err.Error(), "empty DSN") {
		t.Errorf("sql.Open error %q does not mention the empty DSN", err)
	}
	if _, err := (&Driver{}).Open(""); err == nil || !strings.Contains(err.Error(), "empty DSN") {
		t.Errorf("Driver.Open with empty DSN: err = %v, want the empty-DSN error", err)
	}
}

// ---------------------------------------------------------------------------
// Finding 11: cancellation can wait for an entire sort or a long
// scanner operation
// ---------------------------------------------------------------------------

// TestFix24CancelAfterCollectionBeforeSort: with ORDER BY the whole
// scan runs inside the first Next (D22); the review requires
// cancellation after collection but before the sort to be observed
// before any result is published. The testSortHook cancels at sort
// entry - after the last row is collected, before the sort starts.
// On the unfixed code the sort ran without a poll and the first
// ordered result was delivered without rechecking the context.
func TestFix24CancelAfterCollectionBeforeSort(t *testing.T) {
	const total = 500
	dir := writeRun(t, map[string]string{"log": manyLogs(total)})
	c := &Conn{dir: dir}
	for _, path := range []string{"fast", "prepare"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var sortEntered bool
			testSortHook = func() { sortEntered = true; cancel() }
			defer func() { testSortHook = nil }()
			rows := driverQuery(t, path, c, ctx, "SELECT * FROM logs ORDER BY ts_ns DESC")
			defer rows.Close()
			dest := make([]driver.Value, len(rows.Columns()))
			if err := rows.Next(dest); !errors.Is(err, context.Canceled) {
				t.Fatalf("first Next: err = %v, want context.Canceled (cancel after collection, before sort)", err)
			}
			if !sortEntered {
				t.Error("testSortHook never fired: the cancel point was not reached")
			}
			// The error is sticky.
			if err := rows.Next(dest); !errors.Is(err, context.Canceled) {
				t.Errorf("sticky Next: err = %v, want context.Canceled", err)
			}
		})
	}
	// End to end through database/sql on both paths: no row is
	// published and Rows.Err keeps errors.Is identity.
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	for _, path := range []string{"fast", "prepare"} {
		t.Run("e2e/"+path, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			testSortHook = func() { cancel() }
			defer func() { testSortHook = nil }()
			r := sqlQuery(t, path, db, ctx, "SELECT * FROM logs ORDER BY ts_ns DESC")
			defer r.Close()
			if r.Next() {
				t.Fatal("a row was published despite cancellation after collection")
			}
			if !errors.Is(r.Err(), context.Canceled) {
				t.Errorf("Rows.Err = %v, want context.Canceled", r.Err())
			}
		})
	}
}

// TestFix24CancelDuringSort: a cancellation arriving DURING the stable
// sort is observed when the sort completes - the precisely documented
// delay (decision D75) - and reported before the first ordered row is
// published. The testSortCompareHook cancels on the first comparator
// call; the test asserts the sort kept comparing after the cancel
// (pinning the documented delay), that no row was published, and that
// the context error surfaces with errors.Is identity. On the unfixed
// code the first ordered result was delivered without rechecking the
// context.
func TestFix24CancelDuringSort(t *testing.T) {
	const total = 500
	dir := writeRun(t, map[string]string{"log": manyLogs(total)})
	c := &Conn{dir: dir}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var comparisons, atCancel int
	testSortCompareHook = func() {
		comparisons++
		if comparisons == 1 {
			atCancel = comparisons
			cancel()
		}
	}
	defer func() { testSortCompareHook = nil }()
	rows := driverQuery(t, "fast", c, ctx, "SELECT * FROM logs ORDER BY ts_ns DESC")
	defer rows.Close()
	dest := make([]driver.Value, len(rows.Columns()))
	if err := rows.Next(dest); !errors.Is(err, context.Canceled) {
		t.Fatalf("first Next: err = %v, want context.Canceled (cancel during sort)", err)
	}
	if comparisons <= atCancel {
		t.Errorf("comparator ran %d times, cancel at %d: the sort did not run to completion after the cancel (the documented delay)", comparisons, atCancel)
	}
	// End to end: Rows.Err keeps errors.Is identity.
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	var n2 int
	testSortCompareHook = func() {
		n2++
		if n2 == 1 {
			cancel2()
		}
	}
	defer func() { testSortCompareHook = nil }()
	r := sqlQuery(t, "fast", db, ctx2, "SELECT * FROM logs ORDER BY ts_ns DESC")
	defer r.Close()
	if r.Next() {
		t.Fatal("a row was published despite cancellation during the sort")
	}
	if !errors.Is(r.Err(), context.Canceled) {
		t.Errorf("Rows.Err = %v, want context.Canceled", r.Err())
	}
}

// TestFix24CancelDuringBlankLineSkipping: a scanner Next call that
// skips many blank lines used to skip all of them in one
// uninterruptible call. The scanner now polls between skipped lines.
// The fixture is row 1, then 2000 blank lines, then row 2; small lines
// are one buffer fragment each, so testScannerHook fires exactly once
// per line at the Next loop top: call 1 is row 1, calls 2..2001 are
// the blank lines, call 2002 is row 2. Canceling at call 1001 lands
// mid-blank-run, deterministically.
func TestFix24CancelDuringBlankLineSkipping(t *testing.T) {
	var b strings.Builder
	b.WriteString(goodLogLine + "\n")
	for i := 0; i < 2000; i++ {
		b.WriteString("\n")
	}
	b.WriteString(goodLogLine + "\n")
	dir := writeRun(t, map[string]string{"log": b.String()})
	c := &Conn{dir: dir}
	for _, path := range []string{"fast", "prepare"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var calls int
			testScannerHook = func() {
				calls++
				if calls == 1001 {
					cancel()
				}
			}
			defer func() { testScannerHook = nil }()
			rows := driverQuery(t, path, c, ctx, "SELECT row_order FROM logs")
			defer rows.Close()
			dest := make([]driver.Value, len(rows.Columns()))
			// First Next delivers row 1 (hook call 1).
			if err := rows.Next(dest); err != nil {
				t.Fatalf("first Next: %v", err)
			}
			if dest[0] != int64(1) {
				t.Fatalf("first row row_order = %v, want 1", dest[0])
			}
			// Second Next skips the blank lines; the cancel fires at
			// blank line 1000 and the poll right after it must
			// observe it - this Next must fail, not deliver row 2.
			err := rows.Next(dest)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("second Next: err = %v (row %v), want context.Canceled during blank-line skipping", err, dest[0])
			}
			if calls < 1001 {
				t.Errorf("scanner hook fired %d times, want >= 1001 (cancel point reached)", calls)
			}
		})
	}
	// End to end on both paths.
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	for _, path := range []string{"fast", "prepare"} {
		t.Run("e2e/"+path, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var calls int
			testScannerHook = func() {
				calls++
				if calls == 1001 {
					cancel()
				}
			}
			defer func() { testScannerHook = nil }()
			r := sqlQuery(t, path, db, ctx, "SELECT row_order FROM logs")
			defer r.Close()
			if !r.Next() {
				t.Fatalf("first row missing: %v", r.Err())
			}
			if r.Next() {
				t.Fatal("row 2 was delivered despite cancellation during blank-line skipping")
			}
			if !errors.Is(r.Err(), context.Canceled) {
				t.Errorf("Rows.Err = %v, want context.Canceled", r.Err())
			}
		})
	}
}

// TestFix24CancelMidLineFragments: one line can span many 64 KiB
// buffer fragments inside a single scanner.Next call; the scanner now
// polls between fragments. The fixture is one log line with a ~4 MiB
// body (about 64 fragments, well under the 8 MiB cap). Hook call 1 is
// the Next loop top; calls 2.. are the per-fragment polls, so
// canceling at call 11 lands around fragment 10 - guaranteed mid-line
// because ten fragments hold at most 640 KiB of the 4 MiB line.
func TestFix24CancelMidLineFragments(t *testing.T) {
	line := `{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{},"body":"` +
		strings.Repeat("x", 4<<20) + `"}` + "\n"
	dir := writeRun(t, map[string]string{"log": line})
	c := &Conn{dir: dir}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls int
	testScannerHook = func() {
		calls++
		if calls == 11 {
			cancel()
		}
	}
	defer func() { testScannerHook = nil }()
	rows := driverQuery(t, "fast", c, ctx, "SELECT row_order FROM logs")
	defer rows.Close()
	dest := make([]driver.Value, len(rows.Columns()))
	if err := rows.Next(dest); !errors.Is(err, context.Canceled) {
		t.Fatalf("Next: err = %v, want context.Canceled mid-line (between scanner fragments)", err)
	}
	if calls < 11 {
		t.Errorf("scanner hook fired %d times, want >= 11 (cancel point reached)", calls)
	}
}

// fix24HugeLineRun builds a sealed run whose logs file holds ONE line
// far over the 8 MiB cap (a JSON log row with a huge body), written in
// chunks so the test never holds the whole line in memory, followed by
// one valid row. readLine accumulates until the cap trips and then
// drainLine discards the rest - hundreds of buffer fragments inside
// one scanner.Next call.
func fix24HugeLineRun(t *testing.T, bodyBytes int) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "logs.ndjson.zst")
	f, err := os.Create(path)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	zw, err := zstd.NewWriter(f)
	if err != nil {
		t.Fatalf("zstd writer: %v", err)
	}
	if _, err := zw.Write([]byte(`{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{},"body":"`)); err != nil {
		t.Fatalf("write prefix: %v", err)
	}
	chunk := make([]byte, 1<<20)
	for i := range chunk {
		chunk[i] = 'x'
	}
	for remaining := bodyBytes; remaining > 0; {
		n := remaining
		if n > len(chunk) {
			n = len(chunk)
		}
		if _, err := zw.Write(chunk[:n]); err != nil {
			t.Fatalf("write chunk: %v", err)
		}
		remaining -= n
	}
	if _, err := zw.Write([]byte("\"}\n" + goodLogLine + "\n")); err != nil {
		t.Fatalf("write suffix: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zstd close: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("file close: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	manifest := `{"log":{"bytes":` + fmt.Sprint(info.Size()) + `,"index_sha256":""}}`
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("manifest: %v", err)
	}
	return dir
}

// TestFix24CancelDuringOverLimitDrain: draining a huge over-limit
// record used to run in one uninterruptible call. The scanner now
// polls between drained fragments. The fixture line is ~24 MiB (cap
// 8 MiB): accumulation trips after about 128 fragments and the drain
// discards the remaining ~16 MiB (at least 256 maximum-size
// fragments), so canceling on the 50th DRAIN fragment (testDrainHook
// fires only inside drainLine) lands mid-drain deterministically,
// independent of exact fragment sizes. The observed error must be the
// context error, not the over-limit error.
func TestFix24CancelDuringOverLimitDrain(t *testing.T) {
	dir := fix24HugeLineRun(t, 24<<20)
	c := &Conn{dir: dir}
	for _, path := range []string{"fast", "prepare"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var drains int
			testDrainHook = func() {
				drains++
				if drains == 50 {
					cancel()
				}
			}
			defer func() { testDrainHook = nil }()
			rows := driverQuery(t, path, c, ctx, "SELECT row_order FROM logs")
			defer rows.Close()
			dest := make([]driver.Value, len(rows.Columns()))
			err := rows.Next(dest)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Next: err = %v, want context.Canceled during the over-limit drain", err)
			}
			if errors.Is(err, errLineTooLong) {
				t.Errorf("err = %v is the over-limit error; the mid-drain cancellation was not observed", err)
			}
			if drains < 50 {
				t.Errorf("drain hook fired %d times, want >= 50 (cancel point reached)", drains)
			}
		})
	}
	// End to end: Rows.Err keeps errors.Is identity for the context
	// error through the scanner -> rows.go -> database/sql chain.
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var drains int
	testDrainHook = func() {
		drains++
		if drains == 50 {
			cancel()
		}
	}
	defer func() { testDrainHook = nil }()
	r := sqlQuery(t, "fast", db, ctx, "SELECT row_order FROM logs")
	defer r.Close()
	if r.Next() {
		t.Fatal("a row was delivered despite cancellation during the over-limit drain")
	}
	if !errors.Is(r.Err(), context.Canceled) {
		t.Errorf("Rows.Err = %v, want context.Canceled", r.Err())
	}
}

// TestFix24OverLimitDrainUncanceledStillFails is the preservation
// control for the drain change: without cancellation the over-limit
// line still fails with the pinned errLineTooLong shape naming file
// and line (D45), on both paths.
func TestFix24OverLimitDrainUncanceledStillFails(t *testing.T) {
	dir := fix24HugeLineRun(t, 12<<20)
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	for _, path := range []string{"direct", "prepared"} {
		res := fix24RunPath(t, db, path, "SELECT row_order FROM logs")
		if res.err == nil {
			t.Errorf("%s: expected the over-limit error, got rows %v", path, res.rows)
			continue
		}
		if !errors.Is(res.err, errLineTooLong) {
			t.Errorf("%s: err = %v, want it to wrap errLineTooLong", path, res.err)
		}
		if !strings.Contains(res.err.Error(), "logs.ndjson.zst: line 1") {
			t.Errorf("%s: err = %v, want file and line 1", path, res.err)
		}
	}
}

// TestFix24ScannerUnpolledWithoutCtx pins that direct scanner users
// (cmd/dtelcat's ScanSignal path) keep the unpolled behavior: a nil
// scanner ctx disables the scanner-level polls, and a full scan over
// blank lines and fragments completes normally.
func TestFix24ScannerUnpolledWithoutCtx(t *testing.T) {
	var b strings.Builder
	b.WriteString(goodLogLine + "\n")
	for i := 0; i < 100; i++ {
		b.WriteString("\n")
	}
	b.WriteString(goodLogLine + "\n")
	dir := writeRun(t, map[string]string{"log": b.String()})
	r, err := OpenRun(dir)
	if err != nil {
		t.Fatalf("OpenRun: %v", err)
	}
	sc, err := r.Scan("log")
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	defer sc.Close()
	if sc.ctx != nil {
		t.Fatal("scanner ctx must be nil for direct scanner users")
	}
	n := 0
	for {
		_, err := sc.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		n++
	}
	if n != 2 {
		t.Errorf("scanned %d rows, want 2", n)
	}
}
