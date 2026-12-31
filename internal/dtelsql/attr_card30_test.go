package dtelsql

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/klauspost/compress/zstd"
	"vitess.io/vitess/go/vt/sqlparser"
)

// Card 30 (direction chain step 2, doc/14-attribute-access-proposal.md):
// acceptance tests for the attribute-access lookups attr/res (text) and
// attr_int/res_int (checked int64). Coverage per the proposal's Delivery
// and acceptance section: AST shapes, output labels, metadata and
// rejection cases; typed lookups on single-source queries including
// prepared WHERE values and ORDER BY on a non-projected key; alias
// ambiguity, same keys on both sides, a missing right partner and a
// wrong-typed right key (resolver level, the future JOIN shape); literal
// dots versus nested objects, quotes, case, empty keys, NULL, limits,
// overflow, repeated plans and concurrent executions; oracles via direct
// NDJSON decoding with UseNumber and dtel slice + jq.
//
// NOTE on the proposal's fixture expectation (logged as ISSUE 3 in
// doc/18-implementation-issues.md): doc/14 states that
//   SELECT row_order, attr_int('attempt'), attr('retry'), res('host.name')
//   FROM logs ORDER BY row_order
// returns (1,9007199254740993,"true","ci-runner-1") "followed by rows 2
// and 3 with all three lookups NULL". The fixture - unchanged since card
// 6 and byte-identical at the proposal's baseline 268f1ff - carries
// res {"host.name":"ci-runner-1",...} on ALL THREE log rows, so
// res('host.name') reads "ci-runner-1" on rows 2 and 3 as well; only the
// two attr lookups are NULL there. The tests below assert the actual
// behavior, derived from the fixture with the UseNumber oracle.

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// attrRowsFunc runs one query and returns the open *sql.Rows.
type attrRowsFunc func(q string, args ...any) (*sql.Rows, error)

// attrQueryFunc runs one query and returns columns, rows (scanned into
// *any) and the error, without failing the test.
type attrQueryFunc func(q string, args ...any) (cols []string, rows [][]any, err error)

// attrCollect reads all rows of an open *sql.Rows.
func attrCollect(r *sql.Rows) (cols []string, rows [][]any, err error) {
	cols, err = r.Columns()
	if err != nil {
		return nil, nil, err
	}
	for r.Next() {
		vals := make([]any, len(cols))
		dest := make([]any, len(cols))
		for i := range vals {
			dest[i] = &vals[i]
		}
		if err := r.Scan(dest...); err != nil {
			r.Close()
			return nil, nil, err
		}
		rows = append(rows, vals)
	}
	if err := r.Err(); err != nil {
		r.Close()
		return nil, nil, err
	}
	return cols, rows, r.Close()
}

// attrRowsPath returns the rows function for one path: direct (db.Query,
// the QueryerContext fast path with database/sql's prepare fallback) or
// prepared (db.Prepare + stmt.Query).
func attrRowsPath(t *testing.T, db *sql.DB, prepared bool) attrRowsFunc {
	t.Helper()
	if !prepared {
		return func(q string, args ...any) (*sql.Rows, error) {
			return db.Query(q, args...)
		}
	}
	return func(q string, args ...any) (*sql.Rows, error) {
		st, err := db.Prepare(q)
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { st.Close() })
		return st.Query(args...)
	}
}

// attrPath returns the query function for one path.
func attrPath(t *testing.T, db *sql.DB, prepared bool) attrQueryFunc {
	t.Helper()
	rf := attrRowsPath(t, db, prepared)
	return func(q string, args ...any) ([]string, [][]any, error) {
		r, err := rf(q, args...)
		if err != nil {
			return nil, nil, err
		}
		defer r.Close()
		return attrCollect(r)
	}
}

// attrBothPaths runs fn on both query paths as nested subtests.
func attrBothPaths(t *testing.T, db *sql.DB, fn func(t *testing.T, q attrQueryFunc)) {
	t.Helper()
	for _, prepared := range []bool{false, true} {
		name := "direct"
		if prepared {
			name = "prepared"
		}
		t.Run(name, func(t *testing.T) {
			fn(t, attrPath(t, db, prepared))
		})
	}
}

// attrBothRowPaths runs fn with the rows function of each path, for
// tests that need ColumnTypes or typed Scan destinations.
func attrBothRowPaths(t *testing.T, db *sql.DB, fn func(t *testing.T, rf attrRowsFunc)) {
	t.Helper()
	for _, prepared := range []bool{false, true} {
		name := "direct"
		if prepared {
			name = "prepared"
		}
		t.Run(name, func(t *testing.T) {
			fn(t, attrRowsPath(t, db, prepared))
		})
	}
}

// attrOpenDB opens one run directory through database/sql.
func attrOpenDB(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open(%q): %v", dir, err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// attrQueryOnce runs one query on the direct path and returns the
// collected rows, failing the test on any error.
func attrQueryOnce(t *testing.T, db *sql.DB, q string, args ...any) [][]any {
	t.Helper()
	r, err := db.Query(q, args...)
	if err != nil {
		t.Fatalf("Query(%q): %v", q, err)
	}
	defer r.Close()
	_, rows, err := attrCollect(r)
	if err != nil {
		t.Fatalf("collect %q: %v", q, err)
	}
	return rows
}

// attrParseFuncExpr parses a query and returns the FuncExpr of its
// first SELECT expression, for white-box compiler tests.
func attrParseFuncExpr(t *testing.T, query string) *sqlparser.FuncExpr {
	t.Helper()
	stmt, err := sqlParser().Parse(query)
	if err != nil {
		t.Fatalf("parse %q: %v", query, err)
	}
	sel, ok := stmt.(*sqlparser.Select)
	if !ok {
		t.Fatalf("parse %q: not a SELECT", query)
	}
	ae, ok := sel.SelectExprs.Exprs[0].(*sqlparser.AliasedExpr)
	if !ok {
		t.Fatalf("parse %q: first select expr is %T", query, sel.SelectExprs.Exprs[0])
	}
	fe, ok := ae.Expr.(*sqlparser.FuncExpr)
	if !ok {
		t.Fatalf("parse %q: expr is %T, want *FuncExpr", query, ae.Expr)
	}
	return fe
}

// attrRequireDtel locates the dtel binary or skips the test. Under
// DTEL_SQL_PARITY_STRICT=1 (card 37, review ISSUE 18b) a missing
// binary FAILS instead - the parity job requires dtel and enforces
// zero skipped comparisons across the whole gate filter.
func attrRequireDtel(t *testing.T) string {
	t.Helper()
	dtel := os.Getenv("DTEL_BIN")
	if dtel == "" {
		dtel, _ = exec.LookPath("dtel")
	}
	if dtel == "" {
		if os.Getenv("DTEL_SQL_PARITY_STRICT") == "1" {
			t.Fatalf("dtel binary unavailable but DTEL_SQL_PARITY_STRICT=1: the parity job requires dtel (set DTEL_BIN)")
		}
		t.Skip("dtel binary unavailable (set DTEL_BIN to override the path)")
	}
	return dtel
}

// attrCommittedExcerpt returns the absolute path of a committed
// original ndjson excerpt under testdata/fixture-src/ci-parity/.
// ISSUE 20 follow-up (review 3 disposition 6): the excerpts were
// copied byte-identical from the read-only dtel checkout
// (examples/openobserve/outage.ndjson and
// examples/petclinic/registration.ndjson at dtel commit 54a26a4) so
// these tests no longer read the sibling source tree - see
// testdata/fixture-src/ci-parity/PROVENANCE.md. Wave 6 (f50dbc6)
// first duplicated them under fixture-src/attr-card30/; the lead
// deduped onto these original committed copies after verifying
// identical SHA-256 digests. A missing committed input FAILS; it
// never skips.
func attrCommittedExcerpt(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join("testdata", "fixture-src", "ci-parity", name)
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatalf("excerpt %s: %v", name, err)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("committed excerpt %s is missing (a missing committed input must fail, not skip): %v", name, err)
	}
	return abs
}

// attrImportNDJSON imports one NDJSON file (dtel's own saved format)
// into a fresh sealed run with the dtel binary and returns the run
// directory.
func attrImportNDJSON(t *testing.T, dtel, ndjsonPath string) string {
	t.Helper()
	store := t.TempDir()
	cmd := exec.Command(dtel, "--store", store, "write", "-f", ndjsonPath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("dtel write -f %s: %v\n%s", ndjsonPath, err, stderr.String())
	}
	entries, err := os.ReadDir(store)
	if err != nil || len(entries) != 1 {
		t.Fatalf("dtel write: store entries = %v, %v", entries, err)
	}
	return filepath.Join(store, entries[0].Name())
}

// attrDecodeSignal decodes one signal file of a run directory with
// json.Number preserved - the test-side precision oracle, independent
// of the driver's scanner (doc/14: direct NDJSON decoding with
// UseNumber).
func attrDecodeSignal(t *testing.T, dir, file string) []map[string]any {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, file))
	if err != nil {
		t.Fatalf("open %s: %v", file, err)
	}
	defer f.Close()
	zr, err := zstd.NewReader(f)
	if err != nil {
		t.Fatalf("zstd reader %s: %v", file, err)
	}
	defer zr.Close()
	data, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("decompress %s: %v", file, err)
	}
	var rows []map[string]any
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		d := json.NewDecoder(bytes.NewReader(line))
		d.UseNumber()
		var v any
		if err := d.Decode(&v); err != nil {
			t.Fatalf("decode line in %s: %v", file, err)
		}
		rows = append(rows, v.(map[string]any))
	}
	return rows
}

// attrOracleLookup restates the doc/14 typing table independently of
// attr.go's lookup.eval, for the oracle comparisons.
func attrOracleLookup(row map[string]any, object, key string, asInt bool) (any, error) {
	obj, _ := row[object].(map[string]any)
	raw, ok := obj[key]
	if !ok || raw == nil {
		return nil, nil
	}
	if asInt {
		n, ok := raw.(json.Number)
		if !ok {
			return nil, fmt.Errorf("oracle: key %q is %T, not a JSON number", key, raw)
		}
		v, err := strconv.ParseInt(n.String(), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("oracle: key %q number does not parse as int64", key)
		}
		return v, nil
	}
	switch v := raw.(type) {
	case string:
		return v, nil
	case json.Number:
		return v.String(), nil
	case bool:
		return strconv.FormatBool(v), nil
	default:
		return nil, fmt.Errorf("oracle: key %q is a container (%T)", key, raw)
	}
}

// ---------------------------------------------------------------------------
// AST shapes (doc/14 delivery item 1: pin the vitess v0.24.6 shapes the
// whitelist relies on)
// ---------------------------------------------------------------------------

func TestAttrASTShapes(t *testing.T) {
	// Short form: one string-literal argument, no qualifier.
	fe := attrParseFuncExpr(t, "SELECT attr('k') FROM logs")
	if fe.Qualifier.NotEmpty() || fe.Name.Lowered() != "attr" || len(fe.Exprs) != 1 {
		t.Fatalf("short form AST = qualifier %q name %q exprs %d", fe.Qualifier.String(), fe.Name.Lowered(), len(fe.Exprs))
	}
	lit, ok := fe.Exprs[0].(*sqlparser.Literal)
	if !ok || lit.Type != sqlparser.StrVal || lit.Val != "k" {
		t.Fatalf("short form key AST = %#v", fe.Exprs[0])
	}
	// Long form: column reference first, string literal second.
	fe = attrParseFuncExpr(t, "SELECT attr(logs.attr, 'k') FROM logs")
	if len(fe.Exprs) != 2 {
		t.Fatalf("long form exprs = %d", len(fe.Exprs))
	}
	col, ok := fe.Exprs[0].(*sqlparser.ColName)
	if !ok || col.Name.String() != "attr" || col.Qualifier.Name.String() != "logs" {
		t.Fatalf("long form first arg AST = %#v", fe.Exprs[0])
	}
	// Database-qualified function name: the qualifier is on the
	// FuncExpr itself - the shape compileLookup rejects.
	fe = attrParseFuncExpr(t, "SELECT db.attr('k') FROM logs")
	if fe.Qualifier.String() != "db" || fe.Name.Lowered() != "attr" {
		t.Fatalf("qualified AST = qualifier %q name %q", fe.Qualifier.String(), fe.Name.Lowered())
	}
	// Function names are case-insensitive: Name keeps the written case,
	// Lowered normalizes - labels must use the normalized form.
	fe = attrParseFuncExpr(t, "SELECT Attr_Int('k') FROM logs")
	if fe.Name.String() != "Attr_Int" || fe.Name.Lowered() != "attr_int" {
		t.Fatalf("case AST = name %q lowered %q", fe.Name.String(), fe.Name.Lowered())
	}
	// String literals are fully decoded by the parser: doubled quotes,
	// backslash escapes and double-quoted strings all yield the exact
	// decoded bytes (keys are the exact decoded string bytes).
	for _, tc := range []struct{ query, want string }{
		{"SELECT attr('it''s') FROM logs", "it's"},
		{`SELECT attr('a\nb') FROM logs`, "a\nb"},
		{`SELECT attr("dq") FROM logs`, "dq"},
		{"SELECT attr('') FROM logs", ""},
		// Adjacent string literals concatenate (MySQL rule), so the
		// decoded key is the concatenation.
		{"SELECT attr('a' 'b') FROM logs", "ab"},
	} {
		fe = attrParseFuncExpr(t, tc.query)
		lit, ok := fe.Exprs[0].(*sqlparser.Literal)
		if !ok || lit.Type != sqlparser.StrVal || lit.Val != tc.want {
			t.Errorf("%q: key AST = %#v, want StrVal %q", tc.query, fe.Exprs[0], tc.want)
		}
	}
	// Dynamic and nested shapes parse as distinct nodes the whitelist
	// must reject: ? placeholder, column reference, nested call,
	// non-string literals, NULL, boolean.
	for _, tc := range []struct {
		query  string
		wantTy string
	}{
		{"SELECT attr(?) FROM logs", "*sqlparser.Argument"},
		{"SELECT attr(sev) FROM logs", "*sqlparser.ColName"},
		{"SELECT attr(attr('k'), 'x') FROM logs", "*sqlparser.FuncExpr"},
		{"SELECT attr(5) FROM logs", "*sqlparser.Literal"},
		{"SELECT attr(NULL) FROM logs", "*sqlparser.NullVal"},
		{"SELECT attr(true) FROM logs", "sqlparser.BoolVal"},
	} {
		fe = attrParseFuncExpr(t, tc.query)
		if got := fmt.Sprintf("%T", fe.Exprs[0]); got != tc.wantTy {
			t.Errorf("%q: first arg type = %s, want %s", tc.query, got, tc.wantTy)
		}
	}
	// Accessors in LIMIT parse as the Limit rowcount FuncExpr.
	stmt, err := sqlParser().Parse("SELECT * FROM logs LIMIT attr('k')")
	if err != nil {
		t.Fatalf("parse LIMIT accessor: %v", err)
	}
	if _, ok := stmt.(*sqlparser.Select).Limit.Rowcount.(*sqlparser.FuncExpr); !ok {
		t.Fatalf("LIMIT rowcount = %T, want *FuncExpr", stmt.(*sqlparser.Select).Limit.Rowcount)
	}
}

// ---------------------------------------------------------------------------
// Output labels and interning (doc/14: stable labels from the normalized
// function name, source where explicit, and SQL-quoted key; labels kept
// separate from lookup identity)
// ---------------------------------------------------------------------------

func TestAttrLabels(t *testing.T) {
	cases := []struct {
		query string
		want  []string
	}{
		{"SELECT attr('attempt') FROM logs", []string{"attr('attempt')"}},
		{"SELECT res('host.name') FROM logs", []string{"res('host.name')"}},
		{"SELECT attr_int('attempt'), res_int('x') FROM logs", []string{"attr_int('attempt')", "res_int('x')"}},
		// Long form: source where explicit, normalized names.
		{"SELECT attr(logs.attr, 'attempt') FROM logs", []string{"attr(logs.attr,'attempt')"}},
		{"SELECT res(logs.res, 'host.name') FROM logs", []string{"res(logs.res,'host.name')"}},
		// Case normalization of function, source and object; the key
		// keeps its exact case (keys are case sensitive).
		{"SELECT ATTR(Logs.Attr, 'Attempt') FROM logs", []string{"attr(logs.attr,'Attempt')"}},
		// SQL-quoted key, escaped the way the PARSER escapes string
		// literals (review 4 R5 / ISSUE 41): a single quote becomes
		// backslash-quote, exactly what sqlparser.String renders for a
		// StrVal literal and what where.go already uses for literal
		// leaves. DELIBERATE expectation change from the pre-R5 pin
		// attr('it''s') (quote-doubling): the old text reparsed
		// correctly for quotes, but quote-doubling was a different
		// convention than the parser's own rendering and left
		// backslashes/control bytes raw - the actual R5(b) bug - so
		// labels now adopt the parser's escaping uniformly.
		{"SELECT attr('it''s') FROM logs", []string{"attr('it\\'s')"}},
		// Empty key is an exact key.
		{"SELECT attr('') FROM logs", []string{"attr('')"}},
		// Dots belong to the key; the label quotes them verbatim.
		{"SELECT attr('a.b') FROM logs", []string{"attr('a.b')"}},
		// Mixed projection keeps plain column names unchanged.
		{"SELECT row_order, attr('retry') FROM logs", []string{"row_order", "attr('retry')"}},
	}
	for _, tc := range cases {
		p, err := planQuery(tc.query)
		if err != nil {
			t.Errorf("planQuery(%q): %v", tc.query, err)
			continue
		}
		if !reflect.DeepEqual(p.columns, tc.want) {
			t.Errorf("planQuery(%q): columns = %v, want %v", tc.query, p.columns, tc.want)
		}
	}
	// Labels are separate from lookup identity: the same lookup written
	// short and long shares ONE interned node but keeps two labels.
	p, err := planQuery("SELECT attr('attempt'), attr(logs.attr, 'attempt'), attr_int('attempt') FROM logs")
	if err != nil {
		t.Fatalf("planQuery: %v", err)
	}
	if len(p.proj) != 3 {
		t.Fatalf("proj terms = %d", len(p.proj))
	}
	if p.proj[0].lookup != p.proj[1].lookup {
		t.Errorf("short and long form of the same lookup did not intern to one node")
	}
	if p.proj[0].lookup == p.proj[2].lookup {
		t.Errorf("attr and attr_int of the same key shared a node (conversion is part of the interning key)")
	}
	if p.proj[0].label == p.proj[1].label {
		t.Errorf("short and long form produced the same label %q", p.proj[0].label)
	}
	// Repeated references in WHERE and ORDER BY intern to the same node
	// as the projection.
	p, err = planQuery("SELECT attr('retry') FROM logs WHERE attr('retry') = 'true' ORDER BY attr('retry')")
	if err != nil {
		t.Fatalf("planQuery: %v", err)
	}
	if p.proj[0].lookup != p.orderBy[0].lookup {
		t.Errorf("projection and ORDER BY lookups did not intern to one node")
	}
}

// ---------------------------------------------------------------------------
// Metadata (doc/14: nullable TEXT/BIGINT fixed at Prepare, even when the
// first row is NULL; unchanged SELECT * metadata)
// ---------------------------------------------------------------------------

func TestAttrMetadata(t *testing.T) {
	db := attrOpenDB(t, fixtureDir)
	// Mixed projection: lookup columns carry nullable TEXT/BIGINT; the
	// plain columns keep their format-contract metadata.
	attrBothRowPaths(t, db, func(t *testing.T, rf attrRowsFunc) {
		r, err := rf("SELECT row_order, attr_int('attempt'), attr('retry'), res('host.name'), attr FROM logs ORDER BY row_order")
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		defer r.Close()
		cts, err := r.ColumnTypes()
		if err != nil {
			t.Fatalf("ColumnTypes: %v", err)
		}
		if len(cts) != 5 {
			t.Fatalf("ColumnTypes = %d", len(cts))
		}
		check := func(i int, wantDB, wantScan string, wantNullable bool) {
			t.Helper()
			ct := cts[i]
			if ct.DatabaseTypeName() != wantDB {
				t.Errorf("column %d DatabaseTypeName = %q, want %q", i, ct.DatabaseTypeName(), wantDB)
			}
			if ct.ScanType() == nil || ct.ScanType().String() != wantScan {
				t.Errorf("column %d ScanType = %v, want %s", i, ct.ScanType(), wantScan)
			}
			nu, ok := ct.Nullable()
			if !ok || nu != wantNullable {
				t.Errorf("column %d Nullable = %v,%v, want %v,true", i, nu, ok, wantNullable)
			}
		}
		check(0, "BIGINT", "int64", false) // row_order, format contract
		check(1, "BIGINT", "int64", true)  // attr_int lookup
		check(2, "TEXT", "string", true)   // attr lookup
		check(3, "TEXT", "string", true)   // res lookup
		check(4, "TEXT", "string", false)  // plain attr column, non-nullable per contract
	})
	// All-NULL lookup: metadata is still fixed at Prepare.
	attrBothRowPaths(t, db, func(t *testing.T, rf attrRowsFunc) {
		r, err := rf("SELECT attr('nope'), attr_int('nope') FROM logs")
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		defer r.Close()
		cts, err := r.ColumnTypes()
		if err != nil {
			t.Fatalf("ColumnTypes: %v", err)
		}
		if cts[0].DatabaseTypeName() != "TEXT" || cts[1].DatabaseTypeName() != "BIGINT" {
			t.Errorf("all-NULL lookup types = %q/%q", cts[0].DatabaseTypeName(), cts[1].DatabaseTypeName())
		}
		for i, ct := range cts {
			if nu, ok := ct.Nullable(); !ok || !nu {
				t.Errorf("all-NULL lookup column %d Nullable = %v,%v, want true,true", i, nu, ok)
			}
		}
		var n int
		for r.Next() {
			var a, b any
			if err := r.Scan(&a, &b); err != nil {
				t.Fatalf("Scan: %v", err)
			}
			if a != nil || b != nil {
				t.Errorf("all-NULL lookup row = %v, %v", a, b)
			}
			n++
		}
		if n != 3 {
			t.Errorf("all-NULL lookup returned %d rows, want 3", n)
		}
	})
	// SELECT * metadata is unchanged (independent restatement of the
	// logs table contract).
	r, err := db.Query("SELECT * FROM logs")
	if err != nil {
		t.Fatalf("Query SELECT *: %v", err)
	}
	defer r.Close()
	cts, err := r.ColumnTypes()
	if err != nil {
		t.Fatalf("ColumnTypes: %v", err)
	}
	wantStar := []struct {
		name     string
		dbType   string
		nullable bool
	}{
		{"run_id", "TEXT", false}, {"row_order", "BIGINT", false}, {"ts_ns", "BIGINT", false},
		{"service", "TEXT", true}, {"sev", "TEXT", true}, {"trace_id", "TEXT", true},
		{"span_id", "TEXT", true}, {"body", "TEXT", true}, {"res", "TEXT", false},
		{"attr", "TEXT", false}, {"sev_num", "INT", true}, {"name", "TEXT", true},
		{"scope", "TEXT", true},
	}
	if len(cts) != len(wantStar) {
		t.Fatalf("SELECT * ColumnTypes = %d, want %d", len(cts), len(wantStar))
	}
	for i, w := range wantStar {
		if cts[i].Name() != w.name || cts[i].DatabaseTypeName() != w.dbType {
			t.Errorf("SELECT * column %d = %q/%q, want %q/%q", i, cts[i].Name(), cts[i].DatabaseTypeName(), w.name, w.dbType)
		}
		if nu, ok := cts[i].Nullable(); !ok || nu != w.nullable {
			t.Errorf("SELECT * column %d Nullable = %v,%v, want %v", i, nu, ok, w.nullable)
		}
	}
}

// ---------------------------------------------------------------------------
// Rejections at Prepare (doc/14 SQL contract)
// ---------------------------------------------------------------------------

func TestAttrRejections(t *testing.T) {
	db := attrOpenDB(t, fixtureDir)
	cases := []struct {
		name        string
		query       string
		want        string // substring
		unsupported bool   // must wrap ErrUnsupported
	}{
		{"dynamic key placeholder", "SELECT attr(?) FROM logs", "key must be a string literal", true},
		{"dynamic key column", "SELECT attr(sev) FROM logs", "key must be a string literal", true},
		{"dynamic key in WHERE", "SELECT * FROM logs WHERE attr(?) = 'x'", "key must be a string literal", true},
		{"nested call as key", "SELECT attr(attr('k')) FROM logs", "nested function calls", true},
		{"nested call as first arg", "SELECT attr(attr('k'), 'x') FROM logs", "nested function calls", true},
		{"nested call in WHERE", "SELECT * FROM logs WHERE attr(res('k')) = 'x'", "nested function calls", true},
		{"qualified function name db", "SELECT db.attr('k') FROM logs", "database-qualified function name", true},
		{"qualified function name table", "SELECT logs.attr('k') FROM logs", "database-qualified function name", true},
		{"qualified function name in WHERE", "SELECT * FROM logs WHERE db.attr('k') = 'x'", "database-qualified function name", true},
		{"arbitrary JSON column first arg", "SELECT attr(body, 'k') FROM logs", "first argument must be the \"attr\" column", true},
		{"arbitrary JSON column qualified", "SELECT attr(logs.body, 'k') FROM logs", "first argument must be the \"attr\" column", true},
		{"other JSON column", "SELECT res(exemplars, 'k') FROM metrics", "first argument must be the \"res\" column", true},
		{"mismatched object attr-res", "SELECT attr(res, 'k') FROM logs", "first argument must be the \"attr\" column", true},
		{"mismatched object qualified", "SELECT attr(logs.res, 'k') FROM logs", "first argument must be the \"attr\" column", true},
		{"mismatched object res-attr", "SELECT res(attr, 'k') FROM logs", "first argument must be the \"res\" column", true},
		{"mismatched int form", "SELECT attr_int(logs.res, 'k') FROM logs", "first argument must be the \"attr\" column", true},
		{"wrong arity zero", "SELECT attr() FROM logs", "with 0 arguments", true},
		{"wrong arity three", "SELECT attr('a', 'b', 'c') FROM logs", "with 3 arguments", true},
		{"wrong arity int form", "SELECT attr_int() FROM logs", "with 0 arguments", true},
		{"non-string key int", "SELECT attr(5) FROM logs", "key must be a string literal", true},
		{"non-string key float", "SELECT attr(1.5) FROM logs", "key must be a string literal", true},
		{"non-string key NULL", "SELECT attr(NULL) FROM logs", "key must be a string literal", true},
		{"non-string key bool", "SELECT attr(true) FROM logs", "key must be a string literal", true},
		{"accessor in LIMIT", "SELECT * FROM logs LIMIT attr('k')", "attribute accessors in LIMIT", true},
		{"accessor in LIMIT int form", "SELECT * FROM logs LIMIT attr_int('k')", "attribute accessors in LIMIT", true},
		{"unknown function SELECT", "SELECT foo('k') FROM logs", "functions or aggregates", true},
		{"unknown function WHERE", "SELECT * FROM logs WHERE sev = upper('x')", "functions or aggregates", true},
		{"unknown function ORDER BY", "SELECT * FROM logs ORDER BY RAND()", "ORDER BY functions or aggregates", true},
		{"unknown function resembles accessor", "SELECT attr_ints('k') FROM logs", "functions or aggregates", true},
		{"unknown column in long form", "SELECT attr(logs.nosuch, 'k') FROM logs", "unknown column", false},
		{"bad qualifier in long form", "SELECT attr(other.attr, 'k') FROM logs", "qualified column name", true},
		{"column alias on lookup", "SELECT attr('k') AS x FROM logs", "column aliases", true},
		{"star combined with lookup", "SELECT *, attr('k') FROM logs", "SELECT * combined", true},
		{"lookup in OFFSET", "SELECT * FROM logs LIMIT 1 OFFSET attr('k')", "LIMIT ... OFFSET", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Both paths must fail at Prepare with the same message.
			_, errDirect := db.Query(tc.query)
			_, errPrepare := db.Prepare(tc.query)
			if errDirect == nil || errPrepare == nil {
				t.Fatalf("query succeeded on direct=%v prepared=%v", errDirect, errPrepare)
			}
			if errDirect.Error() != errPrepare.Error() {
				t.Errorf("path disagreement:\n direct:   %v\n prepared: %v", errDirect, errPrepare)
			}
			if !strings.Contains(errDirect.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", errDirect.Error(), tc.want)
			}
			if tc.unsupported && !errors.Is(errDirect, ErrUnsupported) {
				t.Errorf("error does not wrap ErrUnsupported: %v", errDirect)
			}
			if !tc.unsupported && errors.Is(errDirect, ErrUnsupported) {
				t.Errorf("semantic error unexpectedly wraps ErrUnsupported: %v", errDirect)
			}
			if !strings.HasPrefix(errDirect.Error(), "dtelsql: ") {
				t.Errorf("unclean error: %q", errDirect.Error())
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Fixture behavior: the proposal's logs query (with the ISSUE 3
// correction) and the spans amount typing
// ---------------------------------------------------------------------------

func TestAttrFixtureLogsProposalQuery(t *testing.T) {
	db := attrOpenDB(t, fixtureDir)
	q := "SELECT row_order, attr_int('attempt'), attr('retry'), res('host.name') FROM logs ORDER BY row_order"
	want := [][]any{
		{int64(1), int64(9007199254740993), "true", "ci-runner-1"},
		// ISSUE 3: res carries host.name on ALL three fixture rows, so
		// the res lookup is NOT NULL on rows 2 and 3 (doc/14's
		// expectation was written against a misremembered fixture).
		{int64(2), nil, nil, "ci-runner-1"},
		{int64(3), nil, nil, "ci-runner-1"},
	}
	attrBothPaths(t, db, func(t *testing.T, qf attrQueryFunc) {
		cols, rows, err := qf(q)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		wantCols := []string{"row_order", "attr_int('attempt')", "attr('retry')", "res('host.name')"}
		if !reflect.DeepEqual(cols, wantCols) {
			t.Errorf("columns = %v, want %v", cols, wantCols)
		}
		if !reflect.DeepEqual(rows, want) {
			t.Errorf("rows = %v, want %v", rows, want)
		}
	})
	// The >2^53 integer keeps every digit through database/sql scan
	// conversions, on both paths. The lookup is projected twice (the
	// same interned node) to scan into both an int64 and a string.
	attrBothRowPaths(t, db, func(t *testing.T, rf attrRowsFunc) {
		r, err := rf("SELECT attr_int('attempt'), attr_int('attempt') FROM logs WHERE row_order = 1")
		if err != nil {
			t.Fatalf("Query: %v", err)
		}
		defer r.Close()
		if !r.Next() {
			t.Fatalf("no row: %v", r.Err())
		}
		var n int64
		var s string
		if err := r.Scan(&n, &s); err != nil {
			t.Fatalf("Scan: %v", err)
		}
		if n != 9007199254740993 {
			t.Errorf("int64 scan = %d", n)
		}
		if s != "9007199254740993" {
			t.Errorf("string scan = %q", s)
		}
	})
}

func TestAttrFixtureSpansAmount(t *testing.T) {
	db := attrOpenDB(t, fixtureDir)
	// Text form: the original JSON number spelling.
	attrBothPaths(t, db, func(t *testing.T, qf attrQueryFunc) {
		_, rows, err := qf("SELECT row_order, attr('amount') FROM spans ORDER BY row_order")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		want := [][]any{{int64(1), "42.5"}, {int64(2), nil}}
		if !reflect.DeepEqual(rows, want) {
			t.Errorf("rows = %v, want %v", rows, want)
		}
	})
	// Integer form on a decimal number: a contextual error naming file,
	// physical line, function, key and wrong type - and NOT dumping the
	// offending value (doc/14).
	attrBothPaths(t, db, func(t *testing.T, qf attrQueryFunc) {
		_, _, err := qf("SELECT attr_int('amount') FROM spans")
		if err == nil {
			t.Fatal("attr_int('amount') on 42.5 succeeded")
		}
		msg := err.Error()
		for _, want := range []string{"spans.ndjson.zst", "line 1", "attr_int", "'amount'", "JSON number", "int64"} {
			if !strings.Contains(msg, want) {
				t.Errorf("error %q does not name %q", msg, want)
			}
		}
		if strings.Contains(msg, "42.5") {
			t.Errorf("error dumps the offending value: %q", msg)
		}
	})
	// Laziness: a row failing an earlier predicate does not fail from
	// the unused projection (doc/14; amended decision 4).
	attrBothPaths(t, db, func(t *testing.T, qf attrQueryFunc) {
		_, rows, err := qf("SELECT row_order, attr_int('amount') FROM spans WHERE kind = 'INTERNAL'")
		if err != nil {
			t.Fatalf("filtered query failed from an unused projection: %v", err)
		}
		want := [][]any{{int64(2), nil}}
		if !reflect.DeepEqual(rows, want) {
			t.Errorf("rows = %v, want %v", rows, want)
		}
	})
	// No fallback into the other map: attr('host.name') is NULL even
	// though res carries host.name on every log row, and res('attempt')
	// is NULL even though attr carries attempt on row 1.
	attrBothPaths(t, db, func(t *testing.T, qf attrQueryFunc) {
		_, rows, err := qf("SELECT row_order, attr('host.name'), res('attempt') FROM logs ORDER BY row_order")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		for _, row := range rows {
			if row[1] != nil || row[2] != nil {
				t.Errorf("cross-map fallback detected: %v", row)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// Prepared WHERE values and ORDER BY on a non-projected key
// ---------------------------------------------------------------------------

func TestAttrPreparedWhere(t *testing.T) {
	db := attrOpenDB(t, fixtureDir)
	attrBothPaths(t, db, func(t *testing.T, qf attrQueryFunc) {
		// Dynamic values go through ? parameters (doc/14).
		_, rows, err := qf("SELECT row_order FROM logs WHERE attr('retry') = ? ORDER BY row_order", "true")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if !reflect.DeepEqual(rows, [][]any{{int64(1)}}) {
			t.Errorf("rows = %v", rows)
		}
		_, rows, err = qf("SELECT row_order FROM logs WHERE attr('retry') = ? ORDER BY row_order", "false")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if len(rows) != 0 {
			t.Errorf("rows = %v, want none", rows)
		}
		// A prepared statement reused with different arguments.
		st, err := db.Prepare("SELECT row_order FROM logs WHERE res('host.name') = ? ORDER BY row_order")
		if err != nil {
			t.Fatalf("Prepare: %v", err)
		}
		defer st.Close()
		for _, arg := range []string{"ci-runner-1", "other-host", "ci-runner-1"} {
			r, err := st.Query(arg)
			if err != nil {
				t.Fatalf("stmt.Query(%q): %v", arg, err)
			}
			_, rows, err := attrCollect(r)
			if err != nil {
				t.Fatalf("collect: %v", err)
			}
			want := 0
			if arg == "ci-runner-1" {
				want = 3
			}
			if len(rows) != want {
				t.Errorf("arg %q: %d rows, want %d", arg, len(rows), want)
			}
		}
		// The >2^53 integer binds exactly through a placeholder.
		_, rows, err = qf("SELECT row_order FROM logs WHERE attr_int('attempt') = ?", int64(9007199254740993))
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if !reflect.DeepEqual(rows, [][]any{{int64(1)}}) {
			t.Errorf("rows = %v", rows)
		}
		// NULL semantics on lookups follow the existing WHERE rules:
		// a missing key never matches =, and IS NULL finds it.
		_, rows, err = qf("SELECT row_order FROM logs WHERE attr('retry') = 'true' OR attr('retry') IS NULL ORDER BY row_order")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if len(rows) != 3 {
			t.Errorf("rows = %v, want all 3", rows)
		}
		// Decision 8 negation: NOT (x IN ...) and x NOT IN agree on
		// NULL lookup results - both select the NULL rows.
		_, rows1, err := qf("SELECT row_order FROM logs WHERE NOT (attr('retry') IN ('true')) ORDER BY row_order")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		_, rows2, err := qf("SELECT row_order FROM logs WHERE attr('retry') NOT IN ('true') ORDER BY row_order")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if !reflect.DeepEqual(rows1, rows2) || len(rows1) != 2 {
			t.Errorf("negation spellings disagree: %v vs %v", rows1, rows2)
		}
	})
}

func TestAttrOrderByLookup(t *testing.T) {
	db := attrOpenDB(t, fixtureDir)
	// ORDER BY evaluates a lookup that does not appear in SELECT
	// (doc/14). NULLs sort last on ASC, first on DESC (D22).
	attrBothPaths(t, db, func(t *testing.T, qf attrQueryFunc) {
		_, rows, err := qf("SELECT row_order FROM spans ORDER BY attr('amount') ASC")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if !reflect.DeepEqual(rows, [][]any{{int64(1)}, {int64(2)}}) {
			t.Errorf("ASC rows = %v", rows)
		}
		_, rows, err = qf("SELECT row_order FROM spans ORDER BY attr('amount') DESC")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if !reflect.DeepEqual(rows, [][]any{{int64(2)}, {int64(1)}}) {
			t.Errorf("DESC rows = %v", rows)
		}
	})
	// Text ordering is lexical, integer ordering numeric (doc/14): with
	// attribute values 2, 9 and 10 the text form orders 10 < 2 < 9
	// while the integer form orders 2 < 9 < 10.
	dir := writeRun(t, map[string]string{"log": strings.Join([]string{
		`{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{"n":2},"sev":"INFO"}`,
		`{"v":1,"signal":"log","ts":"1797076800000000002","res":{},"attr":{"n":9},"sev":"INFO"}`,
		`{"v":1,"signal":"log","ts":"1797076800000000003","res":{},"attr":{"n":10},"sev":"INFO"}`,
		"",
	}, "\n")})
	db2 := attrOpenDB(t, dir)
	attrBothPaths(t, db2, func(t *testing.T, qf attrQueryFunc) {
		_, rows, err := qf("SELECT attr('n') FROM logs ORDER BY attr('n')")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		want := [][]any{{"10"}, {"2"}, {"9"}}
		if !reflect.DeepEqual(rows, want) {
			t.Errorf("text order = %v, want lexical %v", rows, want)
		}
		_, rows, err = qf("SELECT attr_int('n') FROM logs ORDER BY attr_int('n')")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		want = [][]any{{int64(2)}, {int64(9)}, {int64(10)}}
		if !reflect.DeepEqual(rows, want) {
			t.Errorf("int order = %v, want numeric %v", rows, want)
		}
		// Numeric thresholds use the integer form (doc/14).
		_, rows, err = qf("SELECT row_order FROM logs WHERE attr_int('n') >= 9 ORDER BY row_order")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if !reflect.DeepEqual(rows, [][]any{{int64(2)}, {int64(3)}}) {
			t.Errorf("threshold rows = %v", rows)
		}
	})
}

// ---------------------------------------------------------------------------
// Key semantics: literal dots vs nested objects, quotes, case, empty
// keys, JSON null, SQL literal escaping
// ---------------------------------------------------------------------------

func TestAttrKeySemantics(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": strings.Join([]string{
		// Dots belong to the key itself; a nested object lives under
		// its own top-level key.
		`{"v":1,"signal":"log","ts":"1797076800000000001","res":{"a.b":"res-dot"},"attr":{"a.b":1,"a":{"b":2}}}`,
		// Case sensitivity: two keys differing only in case.
		`{"v":1,"signal":"log","ts":"1797076800000000002","res":{},"attr":{"Key":"upper","key":"lower"}}`,
		// Quotes and an empty key, plus a JSON null value.
		`{"v":1,"signal":"log","ts":"1797076800000000003","res":{},"attr":{"it's":"quoted","":"empty","n":null}}`,
		// A key containing a newline (JSON escape) - matched through
		// SQL literal escaping.
		"{\"v\":1,\"signal\":\"log\",\"ts\":\"1797076800000000004\",\"res\":{},\"attr\":{\"a\\nb\":\"newline\"}}",
		"",
	}, "\n")})
	db := attrOpenDB(t, dir)
	attrBothPaths(t, db, func(t *testing.T, qf attrQueryFunc) {
		// Literal dot: attr('a.b') reads the top-level "a.b" key, not
		// the nested a->b path (which would be 2).
		_, rows, err := qf("SELECT attr('a.b'), res('a.b') FROM logs WHERE row_order = 1")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if !reflect.DeepEqual(rows, [][]any{{"1", "res-dot"}}) {
			t.Errorf("dot key rows = %v", rows)
		}
		// No path splitting the other way either: attr('a') reads the
		// nested OBJECT and fails in both forms (containers error).
		_, _, err = qf("SELECT attr('a') FROM logs WHERE row_order = 1")
		if err == nil || !strings.Contains(err.Error(), "object") {
			t.Errorf("attr('a') on a nested object: err = %v", err)
		}
		_, _, err = qf("SELECT attr_int('a') FROM logs WHERE row_order = 1")
		if err == nil || !strings.Contains(err.Error(), "object") {
			t.Errorf("attr_int('a') on a nested object: err = %v", err)
		}
		// Case sensitivity.
		_, rows, err = qf("SELECT attr('Key'), attr('key'), attr('KEY') FROM logs WHERE row_order = 2")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if !reflect.DeepEqual(rows, [][]any{{"upper", "lower", nil}}) {
			t.Errorf("case rows = %v", rows)
		}
		// Quotes: SQL literal escaping selects the exact key.
		_, rows, err = qf("SELECT attr('it''s') FROM logs WHERE row_order = 3")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if !reflect.DeepEqual(rows, [][]any{{"quoted"}}) {
			t.Errorf("quote rows = %v", rows)
		}
		// Empty string is an exact key.
		_, rows, err = qf("SELECT attr('') FROM logs WHERE row_order = 3")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if !reflect.DeepEqual(rows, [][]any{{"empty"}}) {
			t.Errorf("empty key rows = %v", rows)
		}
		// JSON null reads as SQL NULL in both forms, with no error.
		_, rows, err = qf("SELECT attr('n'), attr_int('n') FROM logs WHERE row_order = 3")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if !reflect.DeepEqual(rows, [][]any{{nil, nil}}) {
			t.Errorf("JSON null rows = %v", rows)
		}
		// A newline inside the key: the JSON escape and the SQL
		// backslash escape decode to the same bytes.
		_, rows, err = qf("SELECT attr('a\\nb') FROM logs WHERE row_order = 4")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		if !reflect.DeepEqual(rows, [][]any{{"newline"}}) {
			t.Errorf("newline key rows = %v", rows)
		}
	})
}

// ---------------------------------------------------------------------------
// Integer-form typing: overflow, decimals, exponents, strings, booleans,
// int64 boundaries (doc/14 typing table)
// ---------------------------------------------------------------------------

func TestAttrIntTyping(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": strings.Join([]string{
		`{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{"max":9223372036854775807,"min":-9223372036854775808,"big":9007199254740993}}`,
		`{"v":1,"signal":"log","ts":"1797076800000000002","res":{},"attr":{"over":9223372036854775808}}`,
		`{"v":1,"signal":"log","ts":"1797076800000000003","res":{},"attr":{"under":-9223372036854775809}}`,
		`{"v":1,"signal":"log","ts":"1797076800000000004","res":{},"attr":{"dec":200.0}}`,
		`{"v":1,"signal":"log","ts":"1797076800000000005","res":{},"attr":{"exp":2e2}}`,
		`{"v":1,"signal":"log","ts":"1797076800000000006","res":{},"attr":{"str":"200"}}`,
		`{"v":1,"signal":"log","ts":"1797076800000000007","res":{},"attr":{"bool":true}}`,
		`{"v":1,"signal":"log","ts":"1797076800000000008","res":{},"attr":{"arr":[1,2]}}`,
		"",
	}, "\n")})
	db := attrOpenDB(t, dir)
	attrBothPaths(t, db, func(t *testing.T, qf attrQueryFunc) {
		// int64 boundaries and the >2^53 integer parse exactly.
		_, rows, err := qf("SELECT attr_int('max'), attr_int('min'), attr_int('big') FROM logs WHERE row_order = 1")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		want := [][]any{{int64(9223372036854775807), int64(-9223372036854775808), int64(9007199254740993)}}
		if !reflect.DeepEqual(rows, want) {
			t.Errorf("boundary rows = %v, want %v", rows, want)
		}
		// Text form keeps the original spelling of the same numbers.
		_, rows, err = qf("SELECT attr('max'), attr('dec'), attr('exp') FROM logs WHERE row_order = 1 OR row_order = 4 OR row_order = 5 ORDER BY row_order")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		want = [][]any{{"9223372036854775807", nil, nil}, {nil, "200.0", nil}, {nil, nil, "2e2"}}
		if !reflect.DeepEqual(rows, want) {
			t.Errorf("spelling rows = %v, want %v", rows, want)
		}
		// Each rejected shape fails with a contextual error naming the
		// line, and never dumps the offending value.
		for _, tc := range []struct {
			key      string
			line     string
			wantType string
			dumped   string
		}{
			{"over", "line 2", "int64", "9223372036854775808"},
			{"under", "line 3", "int64", "-9223372036854775809"},
			{"dec", "line 4", "int64", "200.0"},
			{"exp", "line 5", "int64", "2e2"},
			{"str", "line 6", "string", "200"},
			{"bool", "line 7", "boolean", "true"},
			{"arr", "line 8", "array", "[1,2]"},
		} {
			_, _, err := qf("SELECT attr_int('" + tc.key + "') FROM logs")
			if err == nil {
				t.Errorf("attr_int(%q) succeeded", tc.key)
				continue
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.line) || !strings.Contains(msg, "attr_int") || !strings.Contains(msg, tc.wantType) {
				t.Errorf("attr_int(%q) error %q missing context (%s, %s)", tc.key, msg, tc.line, tc.wantType)
			}
			if strings.Contains(msg, tc.dumped) {
				t.Errorf("attr_int(%q) error dumps the value: %q", tc.key, msg)
			}
		}
		// The text form accepts strings and booleans (unquoted text)
		// but rejects containers.
		_, rows, err = qf("SELECT attr('str'), attr('bool') FROM logs WHERE row_order = 6 OR row_order = 7 ORDER BY row_order")
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		want = [][]any{{"200", nil}, {nil, "true"}}
		if !reflect.DeepEqual(rows, want) {
			t.Errorf("text rows = %v, want %v", rows, want)
		}
		_, _, err = qf("SELECT attr('arr') FROM logs")
		if err == nil || !strings.Contains(err.Error(), "array") {
			t.Errorf("attr('arr') on an array: err = %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// Limits and laziness (doc/14: a streaming LIMIT can leave rows unread)
// ---------------------------------------------------------------------------

func TestAttrLimitLaziness(t *testing.T) {
	// Row 2 carries a value the integer form rejects; rows 1 and 3 are
	// clean.
	dir := writeRun(t, map[string]string{"log": strings.Join([]string{
		`{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{"x":5}}`,
		`{"v":1,"signal":"log","ts":"1797076800000000002","res":{},"attr":{"x":"abc"}}`,
		`{"v":1,"signal":"log","ts":"1797076800000000003","res":{},"attr":{"x":7}}`,
		"",
	}, "\n")})
	db := attrOpenDB(t, dir)
	attrBothPaths(t, db, func(t *testing.T, qf attrQueryFunc) {
		// Streaming LIMIT 1 stops after row 1: the bad row 2 is never
		// read, so it never errors (D19, amended decision 4).
		_, rows, err := qf("SELECT attr_int('x') FROM logs LIMIT 1")
		if err != nil {
			t.Fatalf("LIMIT 1 query failed on an unread row: %v", err)
		}
		if !reflect.DeepEqual(rows, [][]any{{int64(5)}}) {
			t.Errorf("rows = %v", rows)
		}
		// LIMIT 0 scans nothing at all.
		_, rows, err = qf("SELECT attr_int('x') FROM logs LIMIT 0")
		if err != nil || len(rows) != 0 {
			t.Errorf("LIMIT 0: rows %v, err %v", rows, err)
		}
		// Without LIMIT the scan reaches row 2 and fails naming it.
		_, _, err = qf("SELECT attr_int('x') FROM logs")
		if err == nil || !strings.Contains(err.Error(), "line 2") {
			t.Errorf("full scan error = %v", err)
		}
		// With ORDER BY the whole scan runs, so the error is discovered
		// even under LIMIT 1.
		_, _, err = qf("SELECT attr_int('x') FROM logs ORDER BY row_order LIMIT 1")
		if err == nil || !strings.Contains(err.Error(), "line 2") {
			t.Errorf("ordered LIMIT 1 error = %v", err)
		}
		// A WHERE predicate that filters row 2 out before projection
		// keeps the query clean.
		_, rows, err = qf("SELECT attr_int('x') FROM logs WHERE row_order != 2 ORDER BY row_order")
		if err != nil {
			t.Fatalf("filtered query: %v", err)
		}
		if !reflect.DeepEqual(rows, [][]any{{int64(5)}, {int64(7)}}) {
			t.Errorf("rows = %v", rows)
		}
	})
}

// ---------------------------------------------------------------------------
// Resolver level: the future JOIN shape (doc/14 delivery item 2) -
// alias ambiguity, same keys on both sides, a missing right partner and
// a wrong-typed right key. JOIN itself stays rejected until cards
// 26-28; these tests exercise the resolver directly.
// ---------------------------------------------------------------------------

func TestAttrResolverMultiSource(t *testing.T) {
	mkSrc := func(name, table string) resSource {
		return resSource{name: name, table: table, td: tables[table]}
	}
	// Two span sources with aliases, the post-card-26 self-join shape.
	r := newResolver([]resSource{mkSrc("c", "spans"), mkSrc("p", "spans")})

	// Short form is ambiguous with two sources: a plain semantic error
	// (like an unknown column), not an unsupported feature.
	_, err := r.resolveLookupSource(lookupFuncs["attr"], nil)
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("short form with two sources: err = %v", err)
	}
	if errors.Is(err, ErrUnsupported) {
		t.Errorf("ambiguity error wraps ErrUnsupported: %v", err)
	}
	// The same ambiguity surfaces through compileLookup.
	c := &compiler{res: r}
	if _, _, err := c.compileLookup(attrParseFuncExpr(t, "SELECT attr('k') FROM spans")); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("compileLookup short form: err = %v", err)
	}

	// Long form resolves each side through its alias.
	l1, label1, err := c.compileLookup(attrParseFuncExpr(t, "SELECT attr(c.attr, 'k') FROM spans"))
	if err != nil {
		t.Fatalf("long form c: %v", err)
	}
	l2, label2, err := c.compileLookup(attrParseFuncExpr(t, "SELECT attr(p.attr, 'k') FROM spans"))
	if err != nil {
		t.Fatalf("long form p: %v", err)
	}
	if l1.side != 0 || l1.source != "c" || label1 != "attr(c.attr,'k')" {
		t.Errorf("c lookup = side %d source %q label %q", l1.side, l1.source, label1)
	}
	if l2.side != 1 || l2.source != "p" || label2 != "attr(p.attr,'k')" {
		t.Errorf("p lookup = side %d source %q label %q", l2.side, l2.source, label2)
	}
	// Same key on both sides: distinct interned nodes (the side is part
	// of the interning key), so the two sides never share a value.
	if l1 == l2 {
		t.Errorf("same key on both sides shared one interned node")
	}
	// Re-compiling the same side+key+conversion interns to the same node.
	l1b, _, err := c.compileLookup(attrParseFuncExpr(t, "SELECT attr(c.attr, 'k') FROM spans"))
	if err != nil || l1b != l1 {
		t.Errorf("recompile did not intern: %v", err)
	}
	// The conversion is part of the identity: attr vs attr_int never share.
	l1i, _, err := c.compileLookup(attrParseFuncExpr(t, "SELECT attr_int(c.attr, 'k') FROM spans"))
	if err != nil || l1i == l1 {
		t.Errorf("attr and attr_int shared a node: %v", err)
	}
	// Bare column references are ambiguous with two sources.
	_, err = r.resolveColumn(&sqlparser.ColName{Name: sqlparser.NewIdentifierCI("attr")})
	if err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Errorf("bare column with two sources: err = %v", err)
	}
	// A qualifier that matches no visible name is rejected.
	_, err = r.resolveColumn(&sqlparser.ColName{
		Name:      sqlparser.NewIdentifierCI("attr"),
		Qualifier: sqlparser.TableName{Name: sqlparser.NewIdentifierCS("spans")},
	})
	if err == nil || !strings.Contains(err.Error(), "qualified column name") {
		t.Errorf("unknown qualifier: err = %v", err)
	}

	// Missing right partner: a candidate with no record on the
	// lookup's side reads SQL NULL before any map is dereferenced
	// (the NULL-extended side, doc/14 typing table; card 27 routes
	// l.side through the candidate, replacing the card-30 nil-record
	// guard - ISSUE 4's candidate-pair half).
	v, err := l2.valueExpr()(&candidate{}, &evalCtx{})
	if err != nil || v != nil {
		t.Errorf("missing partner: v = %v, err = %v", v, err)
	}
	// Wrong-typed right key: the error names function, key, source and
	// type, and never dumps the value.
	row := map[string]any{"attr": map[string]any{"k": map[string]any{"nested": "secret"}}}
	_, err = l1.eval(row)
	if err == nil {
		t.Fatal("wrong-typed key succeeded")
	}
	msg := err.Error()
	for _, want := range []string{"attr('k')", `"c"`, "object"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not name %q", msg, want)
		}
	}
	if strings.Contains(msg, "secret") || strings.Contains(msg, "nested") {
		t.Errorf("error dumps the offending value: %q", msg)
	}
	// Integer form on a string key value: same contextual shape.
	_, err = l1i.eval(map[string]any{"attr": map[string]any{"k": "200"}})
	if err == nil || !strings.Contains(err.Error(), "string") {
		t.Errorf("attr_int on a string: err = %v", err)
	}
}

// ---------------------------------------------------------------------------
// Repeated plans and concurrent executions (race)
// ---------------------------------------------------------------------------

func TestAttrConcurrent(t *testing.T) {
	// Repeated planning of the same lookup query is deterministic.
	wantCols := []string{"row_order", "attr_int('attempt')", "attr('retry')", "res('host.name')"}
	for i := 0; i < 50; i++ {
		p, err := planQuery("SELECT row_order, attr_int('attempt'), attr('retry'), res('host.name') FROM logs ORDER BY row_order")
		if err != nil {
			t.Fatalf("planQuery: %v", err)
		}
		if !reflect.DeepEqual(p.columns, wantCols) {
			t.Fatalf("plan %d columns = %v", i, p.columns)
		}
	}
	// Concurrent executions of one prepared statement (run under -race
	// in the gate): every execution gets its own per-row cache and
	// evalCtx, and the plan is immutable.
	db := attrOpenDB(t, fixtureDir)
	st, err := db.Prepare("SELECT row_order, attr_int('attempt'), attr('retry'), res('host.name') FROM logs ORDER BY row_order")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer st.Close()
	want := [][]any{
		{int64(1), int64(9007199254740993), "true", "ci-runner-1"},
		{int64(2), nil, nil, "ci-runner-1"},
		{int64(3), nil, nil, "ci-runner-1"},
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8*50)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				r, err := st.Query()
				if err != nil {
					errs <- err
					return
				}
				_, rows, err := attrCollect(r)
				if err != nil {
					errs <- err
					return
				}
				if !reflect.DeepEqual(rows, want) {
					errs <- fmt.Errorf("rows = %v", rows)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	// Concurrent direct-path executions with different arguments.
	var wg2 sync.WaitGroup
	errs2 := make(chan error, 8*20)
	for g := 0; g < 8; g++ {
		wg2.Add(1)
		go func(g int) {
			defer wg2.Done()
			for i := 0; i < 20; i++ {
				arg := "true"
				wantN := 1
				if (g+i)%2 == 0 {
					arg = "false"
					wantN = 0
				}
				r, err := db.Query("SELECT row_order FROM logs WHERE attr('retry') = ?", arg)
				if err != nil {
					errs2 <- err
					return
				}
				_, rows, err := attrCollect(r)
				if err != nil {
					errs2 <- err
					return
				}
				if len(rows) != wantN {
					errs2 <- fmt.Errorf("arg %q: %d rows, want %d", arg, len(rows), wantN)
					return
				}
			}
		}(g)
	}
	wg2.Wait()
	close(errs2)
	for err := range errs2 {
		t.Error(err)
	}
}

// ---------------------------------------------------------------------------
// Oracles
// ---------------------------------------------------------------------------

// TestAttrOracleNDJSON compares a battery of lookups over all three
// fixture signals against direct NDJSON decoding with UseNumber - the
// doc/14 precision oracle, independent of the driver's scanner and
// evaluator.
func TestAttrOracleNDJSON(t *testing.T) {
	db := attrOpenDB(t, fixtureDir)
	signals := []struct {
		table string
		file  string
	}{
		{"logs", "logs.ndjson.zst"},
		{"spans", "spans.ndjson.zst"},
		{"metrics", "metrics.ndjson.zst"},
	}
	// (object, key, asInt) battery: present keys of every JSON type,
	// missing keys, and keys that only exist in the other map.
	battery := []struct {
		object string
		key    string
		asInt  bool
	}{
		{"attr", "attempt", false}, {"attr", "attempt", true},
		{"attr", "retry", false}, {"attr", "retry", true},
		{"attr", "amount", false}, {"attr", "amount", true},
		{"attr", "missing", false}, {"attr", "missing", true},
		{"attr", "host.name", false}, // only in res: no fallback
		{"res", "host.name", false}, {"res", "host.name", true},
		{"res", "service.name", false},
		{"res", "attempt", false}, // only in attr: no fallback
		{"res", "missing", false},
		{"attr", "", false}, // empty key: exact, absent everywhere
	}
	for _, sig := range signals {
		oracleRows := attrDecodeSignal(t, fixtureDir, sig.file)
		for _, b := range battery {
			fn := b.object
			if b.asInt {
				fn += "_int"
			}
			query := fmt.Sprintf("SELECT row_order, %s('%s') FROM %s ORDER BY row_order", fn, b.key, sig.table)
			// Compute the oracle expectation first; lookups that error
			// in the oracle must error in the driver too.
			var want []any
			anyErr := false
			for _, or := range oracleRows {
				v, err := attrOracleLookup(or, b.object, b.key, b.asInt)
				if err != nil {
					anyErr = true
				}
				want = append(want, v)
			}
			r, qerr := db.Query(query)
			var rows [][]any
			if qerr == nil {
				_, rows, qerr = attrCollect(r)
			}
			err := qerr
			if anyErr {
				if err == nil {
					t.Errorf("%s: driver succeeded, oracle errors", query)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s: driver error %v, oracle clean", query, err)
				continue
			}
			if len(rows) != len(want) {
				t.Errorf("%s: %d rows, oracle has %d", query, len(rows), len(want))
				continue
			}
			for i, row := range rows {
				if row[0] != int64(i+1) {
					t.Errorf("%s: row %d row_order = %v", query, i, row[0])
				}
				if !reflect.DeepEqual(row[1], want[i]) {
					t.Errorf("%s: row %d = %v (%T), oracle %v (%T)",
						query, i, row[1], row[1], want[i], want[i])
				}
			}
		}
	}
}

// TestAttrOracleDtelSlice compares ordinary string-key lookups against
// the dtel binary's own slice output filtered with jq (doc/14: compare
// ordinary string keys with dtel slice and jq). Skips when the tools
// are unavailable. The >2^53 integer is deliberately NOT compared
// through jq (jq arithmetic is float64); its precision oracle is the
// UseNumber test above.
func TestAttrOracleDtelSlice(t *testing.T) {
	dtel := attrRequireDtel(t)
	jq, err := exec.LookPath("jq")
	if err != nil {
		t.Skip("jq unavailable")
	}
	db := attrOpenDB(t, fixtureDir)
	// dtel slice emits the original saved lines; jq projects the keys
	// as a JSON array per row, applying the doc/14 text-form rule
	// (null stays null, booleans become "true"/"false" text, strings
	// stay unquoted), decoded here with encoding/json so null stays
	// distinct from any string.
	cmd := exec.Command(dtel, "-f", fixtureDir, "slice", "--signal", "log")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("dtel slice: %v", err)
	}
	jqCmd := exec.Command(jq, "-c", `[.attr.retry, .res["host.name"]] | map(if . == null then null else tostring end)`)
	jqCmd.Stdin = bytes.NewReader(out)
	jqOut, err := jqCmd.Output()
	if err != nil {
		t.Fatalf("jq: %v", err)
	}
	var want [][]any
	for _, line := range bytes.Split(bytes.TrimSpace(jqOut), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var pair []any
		if err := json.Unmarshal(line, &pair); err != nil {
			t.Fatalf("jq line %q: %v", line, err)
		}
		if len(pair) != 2 {
			t.Fatalf("jq line %q: %d elements", line, len(pair))
		}
		want = append(want, pair)
	}
	if len(want) != 3 {
		t.Fatalf("oracle rows = %d, want 3", len(want))
	}
	rows := attrQueryOnce(t, db, "SELECT attr('retry'), res('host.name') FROM logs ORDER BY row_order")
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("driver rows = %v, dtel slice + jq oracle = %v", rows, want)
	}
}

// TestAttrOpenObserveMetrics imports the committed OpenObserve outage
// excerpt (testdata/fixture-src/ci-parity/openobserve/outage.ndjson;
// provenance in PROVENANCE.md there: dtel
// examples/openobserve/outage.ndjson at commit 54a26a4) and checks
// metric dimension lookups such as operation and outcome (doc/14
// delivery item 3). The dtel binary is still required for the import.
func TestAttrOpenObserveMetrics(t *testing.T) {
	src := attrCommittedExcerpt(t, "openobserve/outage.ndjson")
	dtel := attrRequireDtel(t)
	dir := attrImportNDJSON(t, dtel, src)
	db := attrOpenDB(t, dir)
	// Oracle: direct decode of the committed excerpt with UseNumber.
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read example: %v", err)
	}
	var want [][]any
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		d := json.NewDecoder(bytes.NewReader(line))
		d.UseNumber()
		var v any
		if err := d.Decode(&v); err != nil {
			t.Fatalf("decode: %v", err)
		}
		row := v.(map[string]any)
		if row["signal"] != "metric" {
			continue
		}
		op, _ := attrOracleLookup(row, "attr", "operation", false)
		outcome, _ := attrOracleLookup(row, "attr", "outcome", false)
		want = append(want, []any{row["name"], op, outcome})
	}
	if len(want) == 0 {
		t.Fatal("oracle found no metric rows")
	}
	rows := attrQueryOnce(t, db, "SELECT name, attr('operation'), attr('outcome') FROM metrics ORDER BY row_order")
	if !reflect.DeepEqual(rows, want) {
		t.Errorf("driver rows = %v, oracle = %v", rows, want)
	}
	// A dimension filter through a prepared value.
	st, err := db.Prepare("SELECT name FROM metrics WHERE attr('outcome') = ? ORDER BY row_order")
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	defer st.Close()
	r, err := st.Query("failure")
	if err != nil {
		t.Fatalf("stmt.Query: %v", err)
	}
	_, rows, err = attrCollect(r)
	if err != nil {
		t.Fatalf("collect: %v", err)
	}
	if len(rows) != 1 || rows[0][0] != "dotnet_demo.requests" {
		t.Errorf("failure rows = %v", rows)
	}
}

// TestAttrPetClinic demonstrates the proposal's two motivating queries
// against a PetClinic import (doc/14 Decision section): the HTTP
// assertion and the failed database write, plus the legacy/new
// database-key fallback (db.operation vs db.operation.name) and the
// absent-status-check shape. The import reads the committed excerpt
// testdata/fixture-src/ci-parity/petclinic/registration.ndjson
// (provenance in PROVENANCE.md there: dtel
// examples/petclinic/registration.ndjson at commit 54a26a4), so the
// test no longer needs the sibling source checkout.
func TestAttrPetClinic(t *testing.T) {
	src := attrCommittedExcerpt(t, "petclinic/registration.ndjson")
	dtel := attrRequireDtel(t)
	dir := attrImportNDJSON(t, dtel, src)
	db := attrOpenDB(t, dir)

	// Query 1 (doc/14): the successful HTTP response.
	q1 := `SELECT trace_id, span_id, attr('http.route'),
	       attr_int('http.response.status_code')
	FROM spans
	WHERE kind = 'SERVER' AND attr('http.request.method') = 'POST'`
	rows := attrQueryOnce(t, db, q1)
	want1 := [][]any{{"f54f19233995d79255fc46486dd6451e", "52189747f3f223c2", "/owners/{ownerId}/pets/new", int64(200)}}
	if !reflect.DeepEqual(rows, want1) {
		t.Errorf("query 1 rows = %v, want %v", rows, want1)
	}

	// Query 2 (doc/14): the failed database write.
	q2 := `SELECT trace_id, span_id, attr('db.sql.table'), duration_ns
	FROM spans
	WHERE status = 'ERROR' AND attr('db.operation') = 'UPDATE'`
	rows = attrQueryOnce(t, db, q2)
	want2 := [][]any{{"f54f19233995d79255fc46486dd6451e", "6e4b73f0670e31c7", "pets", int64(98507530)}}
	if !reflect.DeepEqual(rows, want2) {
		t.Errorf("query 2 rows = %v, want %v", rows, want2)
	}

	// Legacy/new database-key fallback (doc/14 delivery item 4): the
	// application controls the fallback explicitly with OR - this
	// capture uses db.operation; a newer instrumentation would use
	// db.operation.name.
	q3 := `SELECT span_id FROM spans
	WHERE status = 'ERROR' AND (attr('db.operation') = 'UPDATE' OR attr('db.operation.name') = 'UPDATE')`
	rows = attrQueryOnce(t, db, q3)
	if !reflect.DeepEqual(rows, [][]any{{"6e4b73f0670e31c7"}}) {
		t.Errorf("query 3 rows = %v", rows)
	}

	// The doc/14 status-check shape: absent status counts as a
	// violation, explicitly including missing keys. The one SERVER span
	// carries status_code 200, so no row violates.
	q4 := `SELECT span_id FROM spans
	WHERE kind = 'SERVER' AND
	      (attr_int('http.response.status_code') IS NULL OR
	       attr_int('http.response.status_code') >= 500)`
	rows = attrQueryOnce(t, db, q4)
	if len(rows) != 0 {
		t.Errorf("query 4 rows = %v, want none", rows)
	}
}
