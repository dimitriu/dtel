package dtelsql

import (
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"vitess.io/vitess/go/vt/sqlparser"
)

// Card 34 (second-review wave A, review-codex-2.txt findings R1, R5,
// R12, R2, R6): regression tests for the unified source-token pass,
// the NOT LIKE mismatch branch, the self-join explicit-alias rule, the
// seal byte enforcement and the shared path identity validator.
//
// Every query runs on BOTH paths (db.QueryContext direct and
// db.Prepare + stmt.QueryContext), consuming Rows.Next and checking
// Rows.Err, per the review's instructions. Rejections are asserted as
// REJECTIONS (ErrUnsupported or the pinned plain error), never as mere
// absence of a panic. Each test fails on the unfixed code; verified in
// a scratch worktree at the reviewed commit b0945f8 (see LEDGER.md).
// The chdir test is isolated and non-parallel (package convention: no
// test calls t.Parallel) and restores the working directory.

// ---------------------------------------------------------------------------
// R1: the tokenizer position assumption, pinned against the installed
// vitess v0.24.6
// ---------------------------------------------------------------------------

// TestFix34TokenizerPosPin pins the assumption scanSourceTokens relies
// on (card 34, R1): after Scan returns a VALUE_ARG token, tokenizer.Pos
// is the offset just past the token in the ORIGINAL query string, so
// query[Pos-1] == '?' exactly for a positional '?' placeholder and
// never for an explicit ':name' bind - the value string cannot
// distinguish them (vitess generates ":vN" for '?' and returns the
// original ":name" text for a named bind, and an explicit ':v2'
// collides with the generated name of the second '?'). The test also
// pins that Scan returns COMMENT tokens for every comment spelling,
// that a SATISFIED versioned comment's inner tokens arrive as ordinary
// tokens while an UNSATISFIED one is skipped whole (nesting included),
// and that keyword tokens are case-insensitive.
func TestFix34TokenizerPosPin(t *testing.T) {
	// valueArgCase is one query plus the ground-truth classification
	// of each VALUE_ARG token in textual order: true = positional '?',
	// false = explicit ':name'.
	cases := []struct {
		query  string
		wantIs []bool // per VALUE_ARG token, in order
	}{
		{"SELECT row_order FROM logs WHERE sev = ?", []bool{true}},
		{"SELECT row_order FROM logs WHERE sev = ? AND service = ?", []bool{true, true}},
		{"SELECT row_order FROM logs WHERE sev = :v2 AND service = ?", []bool{false, true}},
		{"SELECT row_order FROM logs WHERE sev = ? AND service = :v2", []bool{true, false}},
		{"SELECT row_order FROM logs LIMIT :v1", []bool{false}},
		{"SELECT row_order FROM logs WHERE sev = :myvar", []bool{false}},
		{"SELECT row_order FROM logs WHERE sev = :v1.2", []bool{false}},
		// The review's divergence reproducer: the nested block inside
		// the active versioned comment is discarded by the tokenizer,
		// so :v2 arrives as a real VALUE_ARG token.
		{"SELECT row_order FROM logs WHERE sev = /*! /*! ' */ :v2 */ AND service = ?", []bool{false, true}},
		// An inert versioned comment contributes no VALUE_ARG at all.
		{"SELECT row_order FROM logs /*!99999 WHERE sev = :v1 */", []bool{}},
		{"SELECT row_order FROM logs /*!99999 /* nested :v1 */ still :v2 */ WHERE sev = 'ERROR'", []bool{}},
		// A satisfied versioned comment's inner tokens are real.
		{"SELECT row_order FROM logs /*!50000 WHERE sev = :v1 */", []bool{false}},
		{"SELECT row_order FROM logs /*! WHERE sev = ? */", []bool{true}},
		// Colons inside strings and quoted names are not VALUE_ARG.
		{"SELECT row_order FROM logs WHERE body = ':v1'", []bool{}},
		{"SELECT row_order FROM logs WHERE `a:v1` = 1", []bool{}},
		// Distinct colon forms are not VALUE_ARG either.
		{"SELECT row_order FROM logs WHERE sev = :1", []bool{}},
		{"SELECT row_order FROM logs WHERE sev IN ::list", []bool{}},
	}
	for _, tc := range cases {
		tkn := sqlParser().NewStringTokenizer(tc.query)
		var got []bool
		for {
			typ, _ := tkn.Scan()
			if typ == 0 || typ == sqlparser.LEX_ERROR {
				break
			}
			if typ != sqlparser.VALUE_ARG {
				continue
			}
			// The pinned assumption: Pos is just past the token and
			// the source byte at Pos-1 is '?' exactly for '?'.
			if tkn.Pos <= 0 || tkn.Pos > len(tc.query) {
				t.Fatalf("%q: VALUE_ARG at Pos %d outside (0, %d]", tc.query, tkn.Pos, len(tc.query))
			}
			got = append(got, tc.query[tkn.Pos-1] == '?')
		}
		if !slices.Equal(got, tc.wantIs) {
			t.Errorf("%q: VALUE_ARG positional classification = %v, want %v (Pos assumption broken)", tc.query, got, tc.wantIs)
		}
	}

	// COMMENT tokens: every comment spelling is returned by Scan (and
	// skipped by the pass), so no comment can hide a token.
	for _, q := range []string{
		"// line\nSELECT row_order FROM logs",
		"-- line\nSELECT row_order FROM logs",
		"# line\nSELECT row_order FROM logs",
		"/* block */ SELECT row_order FROM logs",
	} {
		tkn := sqlParser().NewStringTokenizer(q)
		typ, _ := tkn.Scan()
		if typ != sqlparser.COMMENT {
			t.Errorf("%q: first token type = %d, want COMMENT (%d)", q, typ, sqlparser.COMMENT)
		}
	}
	// Satisfied vs unsatisfied versioned comments.
	countTokens := func(q string, want int) (int, int) {
		tkn := sqlParser().NewStringTokenizer(q)
		selects, comments := 0, 0
		for {
			typ, _ := tkn.Scan()
			if typ == 0 || typ == sqlparser.LEX_ERROR {
				break
			}
			if typ == sqlparser.SELECT {
				selects++
			}
			if typ == sqlparser.COMMENT {
				comments++
			}
		}
		return selects, comments
	}
	if s, _ := countTokens("/*!50000 SELECT */ row_order", 0); s != 1 {
		t.Errorf("satisfied versioned comment: SELECT tokens = %d, want 1 (inner tokens are real)", s)
	}
	if s, c := countTokens("/*!99999 SELECT */ row_order", 0); s != 0 || c != 0 {
		t.Errorf("unsatisfied versioned comment: SELECT=%d COMMENT=%d, want 0/0 (skipped whole, no COMMENT token)", s, c)
	}
	// Keyword tokens are case-insensitive.
	tkn := sqlParser().NewStringTokenizer("select cross join")
	for _, want := range []int{sqlparser.SELECT, sqlparser.CROSS, sqlparser.JOIN} {
		typ, _ := tkn.Scan()
		if typ != want {
			t.Errorf("lowercase keyword: token = %d, want %d", typ, want)
		}
	}
}

// ---------------------------------------------------------------------------
// R1: parenthesized query blocks can no longer hide behind comments
// ---------------------------------------------------------------------------

// TestFix34ParenBlockCommentVariants asserts the R1a/R1b reproducers
// and comment/nesting variants as REJECTIONS on both paths. On the
// unfixed code the leading '//' comment and the executable versioned
// comment hid the block from the textual guard and the queries
// returned all three rows (R1b also passed assert --nonempty because
// execute no longer saw the zero limit - covered at the CLI level in
// cmd/dtel-sql/fix_card34_test.go).
func TestFix34ParenBlockCommentVariants(t *testing.T) {
	db := openFixture(t)
	queries := []string{
		// The review's two reproducers.
		"// leading comment\n(SELECT row_order FROM logs LIMIT 1) ORDER BY row_order",
		"/*! (SELECT row_order FROM logs LIMIT 0) */ ORDER BY row_order",
		// Every comment spelling in front of the block.
		"# hash\n(SELECT row_order FROM logs LIMIT 1)",
		"-- dash\n(SELECT row_order FROM logs LIMIT 1)",
		"/* block */ (SELECT row_order FROM logs LIMIT 1)",
		"// one\n// two\n(SELECT row_order FROM logs LIMIT 1)",
		// Comments between the parens and the SELECT.
		"( // inner\nSELECT row_order FROM logs LIMIT 1)",
		"( /* inner */ SELECT row_order FROM logs LIMIT 1)",
		"(( /* nested */ SELECT row_order FROM logs LIMIT 1))",
		"( # hash\n( -- dash\nSELECT row_order FROM logs LIMIT 1))",
		// A satisfied versioned comment wraps the whole block: its
		// inner tokens are parsed for real, so the block is real.
		"/*!50000 (SELECT row_order FROM logs LIMIT 1) */ ORDER BY row_order",
		"/*!50000 (SELECT row_order FROM logs LIMIT 0) */",
		// Error precedence is preserved: the paren-block rejection
		// precedes both the named-bind rejection and the parse error.
		"(SELECT row_order FROM logs WHERE sev = :v1)",
		"(SELECT row_order FROM logs LIMIT 1) ORDER BY",
	}
	for _, q := range queries {
		fixExpectErrorBothPaths(t, db, q, "parenthesized query block")
	}
}

// ---------------------------------------------------------------------------
// R1: CROSS JOIN can no longer hide its JOIN behind a comment
// ---------------------------------------------------------------------------

// TestFix34CrossJoinCommentVariants asserts the R1c reproducer and
// comment variants as REJECTIONS on both paths, plus the accepted
// controls (words inside strings, comments, inert versioned comments
// and qualified names must not misfire). On the unfixed code the
// '//' comment hid the JOIN token from the textual walker and the
// keyed join executed.
func TestFix34CrossJoinCommentVariants(t *testing.T) {
	db := openFixture(t)
	const on = "ON l.trace_id = s.trace_id AND l.span_id = s.span_id"
	rejects := []string{
		// The review's reproducer.
		"SELECT l.row_order FROM logs l CROSS // comment\nJOIN spans s " + on,
		// Every comment spelling between CROSS and JOIN.
		"SELECT l.row_order FROM logs l CROSS -- c\nJOIN spans s " + on,
		"SELECT l.row_order FROM logs l CROSS # c\nJOIN spans s " + on,
		"SELECT l.row_order FROM logs l CROSS /* c */ JOIN spans s " + on,
		"SELECT l.row_order FROM logs l CROSS /* a */ /* b */ JOIN spans s " + on,
		// An inert versioned comment between them is skipped whole by
		// the tokenizer, so the tokens are still consecutive.
		"SELECT l.row_order FROM logs l CROSS /*!99999 inert */ JOIN spans s " + on,
		// Lowercase spelling.
		"SELECT l.row_order FROM logs l cross // comment\njoin spans s " + on,
		// A satisfied versioned comment contributes a real CROSS
		// token, exactly as the parser sees it.
		"SELECT l.row_order FROM logs l /*!50000 CROSS */ JOIN spans s " + on,
	}
	for _, q := range rejects {
		fixExpectErrorBothPaths(t, db, q, "CROSS JOIN")
	}
	// Accepted controls: the words inside strings, ordinary comments
	// and INERT versioned comments are not tokens, and a qualified
	// name's second level (mydb.cross) is not the join keyword - it
	// keeps its own "qualified table names" rejection, not CROSS JOIN.
	fixExpectOrders(t, db,
		"SELECT l.row_order FROM logs l JOIN spans s "+on+" WHERE l.body = 'cross join'", []int64{})
	fixExpectOrders(t, db,
		"SELECT l.row_order FROM logs l JOIN spans s "+on+" /* cross join */", []int64{1, 3})
	fixExpectOrders(t, db,
		"SELECT l.row_order FROM logs l JOIN spans s "+on+" /*!99999 CROSS JOIN */", []int64{1, 3})
	for _, q := range []string{
		"SELECT * FROM mydb.cross JOIN spans s ON mydb.cross.trace_id = s.trace_id",
		"SELECT * FROM mydb. cross JOIN spans s ON mydb.cross.trace_id = s.trace_id",
	} {
		for _, path := range []string{"direct", "prepared"} {
			err := fixQueryError(t, path, db, q)
			if err == nil {
				t.Errorf("%s: %q: expected an error, got none", path, q)
				continue
			}
			if strings.Contains(err.Error(), "CROSS JOIN") {
				t.Errorf("%s: %q: guard misfired on a qualified name: %v", path, q, err)
			}
			if !strings.Contains(err.Error(), "qualified table names") {
				t.Errorf("%s: %q: error %q does not name qualified table names", path, q, err)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// R1: the named-bind walker divergence inside active comments
// ---------------------------------------------------------------------------

// TestFix34NamedBindTokenizerDivergence asserts the review's named-bind
// divergence reproducer as a REJECTION on both paths (on the unfixed
// code the walker re-entered the nested block the tokenizer discards,
// stopped at its unterminated string and silently mis-bound rows 1
// and 3), plus nesting variants, while an INERT nested block
// containing :v1 must not cause a false rejection.
func TestFix34NamedBindTokenizerDivergence(t *testing.T) {
	db := openFixture(t)
	// The review's exact reproducer, with the arguments that produced
	// the silent misbinding (rows 1 and 3) on the unfixed code.
	fix24ExpectNamedBindReject(t, db,
		"SELECT row_order FROM logs WHERE sev = /*! /*! ' */ :v2 */ AND service = ?", "v2",
		"checkout", "ERROR")
	// Nesting and string variants inside an active versioned comment.
	fix24ExpectNamedBindReject(t, db,
		"SELECT row_order FROM logs WHERE sev = /*! /* x */ :v1 */", "v1")
	fix24ExpectNamedBindReject(t, db,
		"SELECT row_order FROM logs WHERE sev = /*! /*! /*! ' */ :v2 */ */", "v2")
	fix24ExpectNamedBindReject(t, db,
		"SELECT row_order FROM logs /*!50000 WHERE sev = /* c */ :v1 */", "v1")
	// The bind AFTER a satisfied comment holding a properly terminated
	// string the old walker had to scan by hand.
	fix24ExpectNamedBindReject(t, db,
		"SELECT row_order FROM logs WHERE sev = 'ERROR' /*! 'x' */ AND service = :v2", "v2",
		"checkout")
	// INERT nested blocks containing :v1 must NOT falsely reject:
	// the tokenizer skips an unsatisfied version whole, nesting
	// included, so no VALUE_ARG token exists.
	fixExpectOrders(t, db,
		"SELECT row_order FROM logs /*!99999 /* nested :v1 */ still :v2 */ WHERE sev = 'ERROR'", []int64{1, 3})
	fixExpectOrders(t, db,
		"SELECT row_order FROM logs /*!99999 /*! ' */ :v1 */ WHERE sev = 'ERROR'", []int64{1, 3})
	// Ordinary comments and strings carrying colons keep working.
	fixExpectOrders(t, db,
		"SELECT row_order FROM logs // :v1\nWHERE sev = 'ERROR'", []int64{1, 3})
	fixExpectOrders(t, db,
		"SELECT row_order FROM logs WHERE body = ':v1'", []int64{})
}

// TestFix34SourceGuardAcceptedControls pins the accepted cases the
// unified pass must preserve: ordinary comments between tokens,
// parentheses inside WHERE (with comments inside the nesting),
// strings containing comment markers, and quoted names.
func TestFix34SourceGuardAcceptedControls(t *testing.T) {
	db := openFixture(t)
	fixExpectOrders(t, db,
		"SELECT /* c */ row_order FROM logs -- tail\nWHERE sev = 'ERROR'", []int64{1, 3})
	fixExpectOrders(t, db,
		"SELECT row_order FROM logs WHERE (sev = 'ERROR' OR sev = 'INFO') /* c */", []int64{1, 2, 3})
	fixExpectOrders(t, db,
		"SELECT row_order FROM logs WHERE ( /* c */ sev = 'ERROR' )", []int64{1, 3})
	fixExpectOrders(t, db,
		"SELECT row_order FROM logs WHERE ((sev = 'ERROR' /* c */))", []int64{1, 3})
	fixExpectOrders(t, db,
		"SELECT row_order FROM logs WHERE body = '/* not a comment */'", []int64{})
	fixExpectOrders(t, db,
		"SELECT row_order FROM logs WHERE body = '-- not a comment'", []int64{})
	fixExpectOrders(t, db,
		"SELECT row_order FROM logs WHERE body = '// not a comment'", []int64{})
	fixExpectOrders(t, db,
		"SELECT `row_order` FROM logs WHERE `sev` = 'ERROR'", []int64{1, 3})
	// A leading '(' that is not followed by SELECT keeps its parse
	// error, not a paren-block rejection.
	for _, path := range []string{"direct", "prepared"} {
		err := fixQueryError(t, path, db, "(1 + 1)")
		if err == nil {
			t.Errorf("%s: (1 + 1): expected an error, got none", path)
			continue
		}
		if strings.Contains(err.Error(), "parenthesized query block") {
			t.Errorf("%s: (1 + 1): misfired paren-block guard: %v", path, err)
		}
	}
}

// ---------------------------------------------------------------------------
// R5: NOT LIKE on type-mismatched operands is the plain negation
// ---------------------------------------------------------------------------

// TestFix34NotLikeMismatchNegation applies decision 8's plain-negation
// rule to the LIKE type-mismatch branch (card 34, R5): the positive
// form is false on a mismatch, so NOT LIKE selects the row and both
// spellings agree. On the unfixed code the mismatch branch returned
// false for BOTH operators, so "row_order NOT LIKE '%'" yielded no
// rows while "NOT (row_order LIKE '%')" yielded 1,2,3 (an --empty gate
// reversed outcome; covered at the CLI level). Both operand positions,
// WHERE and HAVING, both paths; the NULL and empty-pattern cases of
// card 21 are preserved.
func TestFix34NotLikeMismatchNegation(t *testing.T) {
	db := openFixture(t)
	// Left operand mismatched (row_order is BIGINT, pattern TEXT).
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE row_order LIKE '%'", []int64{})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE row_order NOT LIKE '%'", []int64{1, 2, 3})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE NOT (row_order LIKE '%')", []int64{1, 2, 3})
	// Right operand mismatched (pattern is an integer literal).
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE sev LIKE 123", []int64{})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE sev NOT LIKE 123", []int64{1, 2, 3})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE NOT (sev LIKE 123)", []int64{1, 2, 3})
	// A numeric pattern BIND (the review's case): int64 argument.
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE sev LIKE ?", []int64{}, int64(5))
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE sev NOT LIKE ?", []int64{1, 2, 3}, int64(5))
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE NOT (sev LIKE ?)", []int64{1, 2, 3}, int64(5))
	// A string bind is NOT a mismatch and keeps its ordinary meaning.
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE sev LIKE ?", []int64{1, 2, 3}, "%")
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE sev NOT LIKE ?", []int64{}, "%")
	// HAVING on an aggregate (COUNT(*) is BIGINT): both spellings
	// agree and select every group; the positive form selects none.
	rows := fixBothPaths(t, db, "SELECT sev, COUNT(*) FROM logs GROUP BY sev HAVING COUNT(*) NOT LIKE '%'")
	if got := fixColStrings(rows, 0); !reflect.DeepEqual(got, []string{"ERROR", "INFO"}) {
		t.Errorf("HAVING COUNT(*) NOT LIKE '%%': groups = %v, want [ERROR INFO]", got)
	}
	rows = fixBothPaths(t, db, "SELECT sev, COUNT(*) FROM logs GROUP BY sev HAVING NOT (COUNT(*) LIKE '%')")
	if got := fixColStrings(rows, 0); !reflect.DeepEqual(got, []string{"ERROR", "INFO"}) {
		t.Errorf("HAVING NOT (COUNT(*) LIKE '%%'): groups = %v, want [ERROR INFO]", got)
	}
	rows = fixBothPaths(t, db, "SELECT sev, COUNT(*) FROM logs GROUP BY sev HAVING COUNT(*) LIKE '%'")
	if len(rows) != 0 {
		t.Errorf("HAVING COUNT(*) LIKE '%%': rows = %v, want none (positive mismatch stays false)", rows)
	}
	// NULL operands keep the card 21 behavior (the NULL branch already
	// returned negate): row 2 has NULL trace_id, rows 1 and 3 match
	// '%' as strings.
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE trace_id NOT LIKE '%'", []int64{2})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE NOT (trace_id LIKE '%')", []int64{2})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE row_order NOT LIKE NULL", []int64{1, 2, 3})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE name NOT LIKE 'x'", []int64{1, 2, 3})
	// Empty patterns keep the card 21 fixes (a valid empty pattern
	// compiles and matches only the empty string).
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE sev LIKE ''", []int64{})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE sev NOT LIKE ''", []int64{1, 2, 3})
	fixExpectOrders(t, db, "SELECT row_order FROM logs WHERE sev NOT LIKE ?", []int64{1, 2, 3}, "")
}

// ---------------------------------------------------------------------------
// R12: a self-join needs an explicit alias on EACH leaf
// ---------------------------------------------------------------------------

// TestFix34SelfJoinExplicitAliases asserts the R12 rule: explicit
// alias presence is tracked per leaf and BOTH are required for a
// self-join; comparing final visible spellings is lossy. On the
// unfixed code one alias satisfied the check because only the final
// visible names were compared and the review's reproducer bound and
// executed. Cases: missing left alias, missing right alias, neither,
// duplicate names, two valid aliases, and "AS spans" counting as
// explicit.
func TestFix34SelfJoinExplicitAliases(t *testing.T) {
	db := openFixture(t)
	const on = "ON %s.trace_id = %s.trace_id AND %s.parent_id = %s.span_id"
	// Missing left alias - the review's exact reproducer.
	bindAssertPlainErrorBothPaths(t, db,
		"SELECT spans.name, p.name FROM spans JOIN spans p ON spans.trace_id = p.trace_id AND spans.parent_id = p.span_id",
		"self-join needs two explicit aliases")
	// Missing right alias.
	bindAssertPlainErrorBothPaths(t, db,
		"SELECT c.name, spans.name FROM spans c JOIN spans ON c.trace_id = spans.trace_id AND c.parent_id = spans.span_id",
		"self-join needs two explicit aliases")
	// Neither alias: still the duplicate-visible-name binding error
	// carrying the self-join hint (pinned since card 26).
	bindAssertPlainErrorBothPaths(t, db,
		"SELECT * FROM spans JOIN spans ON spans.trace_id = spans.trace_id",
		"duplicate visible name")
	_, err := planQuery("SELECT * FROM spans JOIN spans ON spans.trace_id = spans.trace_id")
	if err == nil || !strings.Contains(err.Error(), "self-join needs two explicit aliases") {
		t.Errorf("self-join without aliases: err = %v, want the two-alias hint", err)
	}
	// Duplicate alias names.
	bindAssertPlainErrorBothPaths(t, db,
		"SELECT * FROM spans AS c JOIN spans AS c ON c.trace_id = c.trace_id",
		"duplicate visible name")
	// Two valid aliases bind and execute (the joined pair is refund ->
	// its parent charge in the fixture).
	rows := fixBothPaths(t, db,
		"SELECT c.name, p.name FROM spans c JOIN spans p ON c.trace_id = p.trace_id AND c.parent_id = p.span_id")
	if len(rows) != 1 || rows[0][0] != "refund" || rows[0][1] != "charge" {
		t.Errorf("two-alias self-join: rows = %v, want [[refund charge]]", rows)
	}
	// Aliases without AS work too.
	rows = fixBothPaths(t, db,
		"SELECT c.name, p.name FROM spans c JOIN spans p ON c.trace_id = p.trace_id AND c.parent_id = p.span_id")
	if len(rows) != 1 {
		t.Errorf("bare-alias self-join: rows = %v, want 1 row", rows)
	}
	// "AS spans" counts as EXPLICIT even though the visible spelling
	// equals the table name - the check must not compare spellings.
	rows = fixBothPaths(t, db,
		"SELECT spans.name, p.name FROM spans AS spans JOIN spans p ON spans.trace_id = p.trace_id AND spans.parent_id = p.span_id")
	if len(rows) != 1 || rows[0][0] != "refund" || rows[0][1] != "charge" {
		t.Errorf("AS spans self-join: rows = %v, want [[refund charge]]", rows)
	}
	// A non-self-join keeps the one-alias freedom (only self-joins
	// require two explicit aliases).
	rows = fixBothPaths(t, db,
		"SELECT l.row_order, spans.name FROM logs l JOIN spans ON l.trace_id = spans.trace_id AND l.span_id = spans.span_id")
	if len(rows) != 2 {
		t.Errorf("logs-to-spans with one alias: rows = %v, want 2", rows)
	}
	_ = on
}

// ---------------------------------------------------------------------------
// R2: seal structure and byte counts
// ---------------------------------------------------------------------------

// fix34WriteManifest writes a raw manifest.json into dir.
func fix34WriteManifest(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(content), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
}

// TestFix34SealStructure asserts the R2 manifest structure rule at
// OpenRun: each listed signal must be an object with an explicit
// nonnegative integer "bytes" field; a null seal must not decode to a
// zero-valued struct that passes; {} stays a valid empty manifest; the
// raw manifest must be valid UTF-8.
func TestFix34SealStructure(t *testing.T) {
	const row = `{"v":1,"signal":"log","ts":"1","res":{},"attr":{}}` + "\n"
	good := fixZstd(t, row)
	newRun := func(t *testing.T, manifest string) string {
		t.Helper()
		dir := fixScratchRun(t, map[string][]byte{"log": good}, []string{"log"})
		fix34WriteManifest(t, dir, manifest)
		return dir
	}
	rejects := []struct {
		name     string
		manifest string
		want     string
	}{
		{"null seal", `{"log":null}`, "seal is null"},
		{"missing bytes", `{"log":{"index_sha256":""}}`, `no "bytes" field`},
		{"negative bytes", `{"log":{"bytes":-1}}`, "must be nonnegative"},
		{"fractional bytes", `{"log":{"bytes":1.5}}`, "must be a nonnegative integer"},
		{"string bytes", `{"log":{"bytes":"280"}}`, "must be a nonnegative integer"},
		{"null bytes", `{"log":{"bytes":null}}`, "must be a nonnegative integer"},
		{"bool bytes", `{"log":{"bytes":true}}`, "must be a nonnegative integer"},
		{"number seal", `{"log":5}`, "must be an object"},
		{"string seal", `{"log":"x"}`, "must be an object"},
		{"array seal", `{"log":[]}`, "must be an object"},
		{"null manifest", `null`, "invalid manifest"},
		{"bad index_sha256 type", `{"log":{"bytes":1,"index_sha256":5}}`, "index_sha256"},
	}
	for _, tc := range rejects {
		t.Run(tc.name, func(t *testing.T) {
			dir := newRun(t, tc.manifest)
			if _, err := OpenRun(dir); err == nil {
				t.Errorf("OpenRun with %s: expected an error, got nil", tc.name)
			} else if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("OpenRun with %s: error %q does not contain %q", tc.name, err, tc.want)
			}
			// The same refusal surfaces through Ping and both query
			// paths (OpenRun is shared).
			db := openDir(t, dir)
			if err := db.Ping(); err == nil {
				t.Errorf("Ping with %s: expected an error, got nil", tc.name)
			}
			for _, path := range []string{"direct", "prepared"} {
				if _, err := fixRunQuery(t, path, db, "SELECT row_order FROM logs"); err == nil {
					t.Errorf("%s query with %s: expected an error, got none", path, tc.name)
				}
			}
		})
	}
	// Invalid UTF-8 in the raw manifest is refused before decoding.
	t.Run("invalid UTF-8 manifest", func(t *testing.T) {
		dir := fixScratchRun(t, map[string][]byte{"log": good}, []string{"log"})
		bad := append([]byte(`{"log":{"bytes":`), 0xff, 0xfe)
		bad = append(bad, []byte(`}}`)...)
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), bad, 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenRun(dir); err == nil || !strings.Contains(err.Error(), "not valid UTF-8") {
			t.Errorf("OpenRun with invalid UTF-8 manifest: err = %v, want the UTF-8 refusal", err)
		}
	})
	// Accepted structures: {} empty seal, a seal without
	// index_sha256, a seal with an unknown extra field, and a zero
	// byte count for an empty (but present) file.
	t.Run("accepted structures", func(t *testing.T) {
		dir := newRun(t, `{}`)
		if _, err := OpenRun(dir); err != nil {
			t.Errorf("OpenRun with {} manifest: %v (empty seal stays valid)", err)
		}
		dir = newRun(t, fmt.Sprintf(`{"log":{"bytes":%d}}`, len(good)))
		if _, err := OpenRun(dir); err != nil {
			t.Errorf("OpenRun without index_sha256: %v", err)
		}
		dir = newRun(t, fmt.Sprintf(`{"log":{"bytes":%d,"index_sha256":"","future_field":1}}`, len(good)))
		if _, err := OpenRun(dir); err != nil {
			t.Errorf("OpenRun with an unknown extra seal field: %v", err)
		}
	})
}

// TestFix34SealByteMismatch asserts the R2 Scan-time check: the opened
// file is Statted BEFORE decoder construction and its compressed
// length compared against the seal, failing with signal, file,
// expected and actual sizes named. Ping validates structure only, an
// ordinary LIMIT 0 keeps its no-open behavior, and unlisted files stay
// unopened. On the unfixed code a stale seal (280 -> 281) still
// queried and asserted successfully.
func TestFix34SealByteMismatch(t *testing.T) {
	const row = `{"v":1,"signal":"log","ts":"1","res":{},"attr":{}}` + "\n"
	good := fixZstd(t, row)
	// staleRun: intact data file, manifest declaring one byte more.
	staleRun := func(t *testing.T) (dir string, declared, actual int64) {
		t.Helper()
		dir = fixScratchRun(t, map[string][]byte{"log": good}, []string{"log"})
		actual = int64(len(good))
		declared = actual + 1
		fix34WriteManifest(t, dir, fmt.Sprintf(`{"log":{"bytes":%d,"index_sha256":""}}`, declared))
		return dir, declared, actual
	}
	t.Run("query both paths", func(t *testing.T) {
		dir, declared, actual := staleRun(t)
		db := openDir(t, dir)
		// Ping validates structure only: the manifest is well-formed,
		// so Ping succeeds and the mismatch surfaces at Scan time.
		if err := db.Ping(); err != nil {
			t.Fatalf("Ping on a structure-valid stale-seal run: %v (Ping must not Stat data files)", err)
		}
		for _, path := range []string{"direct", "prepared"} {
			_, err := fixRunQuery(t, path, db, "SELECT row_order FROM logs")
			if err == nil {
				t.Errorf("%s: stale seal queried successfully, want the byte-mismatch error", path)
				continue
			}
			for _, want := range []string{
				`signal "log"`, "logs.ndjson.zst",
				fmt.Sprintf("declares %d bytes", declared),
				fmt.Sprintf("has %d bytes", actual),
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%s: error %q does not name %q (signal, file, expected, actual)", path, err, want)
				}
			}
		}
	})
	t.Run("Run.Scan and CountSignal", func(t *testing.T) {
		dir, _, _ := staleRun(t)
		r, err := OpenRun(dir)
		if err != nil {
			t.Fatalf("OpenRun: %v (structure is valid)", err)
		}
		if _, err := r.Scan("log"); err == nil || !strings.Contains(err.Error(), "seal mismatch") {
			t.Errorf("Run.Scan: err = %v, want the seal mismatch", err)
		}
		if _, err := r.CountSignal(nil, "log"); err == nil || !strings.Contains(err.Error(), "seal mismatch") {
			t.Errorf("CountSignal: err = %v, want the seal mismatch", err)
		}
	})
	t.Run("LIMIT 0 keeps its no-open behavior", func(t *testing.T) {
		dir, _, _ := staleRun(t)
		db := openDir(t, dir)
		for _, path := range []string{"direct", "prepared"} {
			rows, err := fixRunQuery(t, path, db, "SELECT row_order FROM logs LIMIT 0")
			if err != nil {
				t.Errorf("%s: LIMIT 0 on a stale-seal run: %v (no signal file may be opened)", path, err)
				continue
			}
			if len(rows) != 0 {
				t.Errorf("%s: LIMIT 0 returned %d rows, want 0", path, len(rows))
			}
		}
	})
	t.Run("unlisted files stay unopened", func(t *testing.T) {
		// The manifest lists only span; a stale logs file of ANY size
		// (here: deliberately not matching anything) is never opened.
		dir := fixScratchRun(t, map[string][]byte{"log": good}, []string{"span"})
		db := openDir(t, dir)
		for _, path := range []string{"direct", "prepared"} {
			rows, err := fixRunQuery(t, path, db, "SELECT row_order FROM logs")
			if err != nil || len(rows) != 0 {
				t.Errorf("%s: unlisted stale file: rows=%v err=%v, want 0 rows and no error", path, rows, err)
			}
		}
	})
	t.Run("too-small seal also fails", func(t *testing.T) {
		dir := fixScratchRun(t, map[string][]byte{"log": good}, []string{"log"})
		fix34WriteManifest(t, dir, `{"log":{"bytes":1,"index_sha256":""}}`)
		r, err := OpenRun(dir)
		if err != nil {
			t.Fatalf("OpenRun: %v", err)
		}
		if _, err := r.Scan("log"); err == nil || !strings.Contains(err.Error(), "declares 1 bytes") {
			t.Errorf("Scan with an understated seal: err = %v, want the mismatch naming the declared size", err)
		}
	})
}

// ---------------------------------------------------------------------------
// R2: the review's index checks as a fixture gate
// ---------------------------------------------------------------------------

// TestFix34FixtureGate validates every bundled sealed fixture against
// the review's index checks (card 34, R2): each listed signal's data
// file size equals the seal's bytes, the .idx sidecar's SHA-256 equals
// index_sha256, every 32-byte entry carries a valid CRC32 over its
// first 28 bytes, offsets are contiguous from 0, lengths are within
// bounds, timestamp bounds satisfy lo <= hi, and the entries cover the
// whole file exactly. Future fixture drift fails loudly here. The
// reader itself stays independent of .idx (decision 6); this gate
// never infers provenance from index_sha256 - it only pins the
// fixtures the review verified.
func TestFix34FixtureGate(t *testing.T) {
	fixtures, err := filepath.Glob("testdata/sealed-*")
	if err != nil || len(fixtures) == 0 {
		t.Fatalf("no sealed fixtures found: %v", err)
	}
	if len(fixtures) != 8 {
		t.Errorf("found %d sealed fixtures, want the 8 the review verified: %v", len(fixtures), fixtures)
	}
	for _, dir := range fixtures {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			mb, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
			if err != nil {
				t.Fatalf("read manifest: %v", err)
			}
			// Decoded with a test-local mirror of the seal format so
			// the gate compiles against any driver revision; the
			// strict decoder itself is covered by
			// TestFix34SealStructure.
			var manifest map[string]struct {
				Bytes       int64  `json:"bytes"`
				IndexSHA256 string `json:"index_sha256"`
			}
			if err := json.Unmarshal(mb, &manifest); err != nil {
				t.Fatalf("manifest does not decode: %v", err)
			}
			if len(manifest) == 0 {
				t.Errorf("fixture manifest lists no signals")
			}
			for signal, seal := range manifest {
				name, ok := signalFiles[signal]
				if !ok {
					t.Errorf("manifest lists unknown signal %q", signal)
					continue
				}
				dataPath := filepath.Join(dir, name)
				info, err := os.Stat(dataPath)
				if err != nil {
					t.Errorf("signal %q: data file: %v", signal, err)
					continue
				}
				if info.Size() != seal.Bytes {
					t.Errorf("signal %q: file has %d bytes, seal declares %d", signal, info.Size(), seal.Bytes)
				}
				idxPath := filepath.Join(dir, strings.TrimSuffix(name, ".ndjson.zst")+".idx")
				idx, err := os.ReadFile(idxPath)
				if err != nil {
					t.Errorf("signal %q: index sidecar: %v", signal, err)
					continue
				}
				sum := sha256.Sum256(idx)
				if fmt.Sprintf("%x", sum) != seal.IndexSHA256 {
					t.Errorf("signal %q: index sha256 = %x, seal declares %s", signal, sum, seal.IndexSHA256)
				}
				if len(idx)%32 != 0 {
					t.Fatalf("signal %q: index length %d is not a multiple of 32", signal, len(idx))
				}
				var off uint64
				for i := 0; i+32 <= len(idx); i += 32 {
					e := idx[i : i+32]
					if crc32.ChecksumIEEE(e[:28]) != binary.LittleEndian.Uint32(e[28:]) {
						t.Errorf("signal %q: entry %d: CRC32 mismatch", signal, i/32)
					}
					if binary.LittleEndian.Uint64(e[:8]) != off {
						t.Errorf("signal %q: entry %d: offset %d, want contiguous %d", signal, i/32, binary.LittleEndian.Uint64(e[:8]), off)
					}
					n := uint64(binary.LittleEndian.Uint32(e[8:12]))
					lo := binary.LittleEndian.Uint64(e[12:20])
					hi := binary.LittleEndian.Uint64(e[20:28])
					if n == 0 || n > 16<<20 {
						t.Errorf("signal %q: entry %d: length %d outside (0, 16MiB]", signal, i/32, n)
					}
					if lo > hi {
						t.Errorf("signal %q: entry %d: timestamp bounds lo %d > hi %d", signal, i/32, lo, hi)
					}
					if off+n > uint64(info.Size()) {
						t.Errorf("signal %q: entry %d: offset %d + length %d exceeds the file size %d", signal, i/32, off, n, info.Size())
					}
					off += n
				}
				if off != uint64(info.Size()) {
					t.Errorf("signal %q: index covers %d bytes, file has %d (final coverage must agree)", signal, off, info.Size())
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// R6: one shared path validator, anchored once at every entry point
// ---------------------------------------------------------------------------

// TestFix34PathIdentityEmpty asserts the shared nonempty validator
// (card 34, R6): NewConnector(""), OpenRun("") and the registered
// driver's sql.Open("dtel", "") all reject the empty path with the ONE
// shared error. On the unfixed code NewConnector("", Options{})
// resolved to the current working directory while sql.Open rejected
// it, so a missing environment variable could query a real but
// unintended capture.
func TestFix34PathIdentityEmpty(t *testing.T) {
	_, connErr := NewConnector("", Options{})
	if connErr == nil {
		t.Error("NewConnector(\"\"): expected an error, got nil (it resolved to the cwd on the unfixed code)")
	}
	_, runErr := OpenRun("")
	if runErr == nil {
		t.Error("OpenRun(\"\"): expected an error, got nil")
	}
	db, openErr := sql.Open("dtel", "")
	if openErr == nil {
		db.Close()
		t.Error("sql.Open(\"dtel\", \"\"): expected an error, got nil")
	}
	for name, err := range map[string]error{"NewConnector": connErr, "OpenRun": runErr, "sql.Open": openErr} {
		if err == nil {
			continue
		}
		if !strings.Contains(err.Error(), "empty DSN") {
			t.Errorf("%s: error %q lost the pinned empty-DSN wording", name, err)
		}
	}
	if connErr != nil && runErr != nil && openErr != nil &&
		(connErr.Error() != runErr.Error() || connErr.Error() != openErr.Error()) {
		t.Errorf("entry points disagree on the empty-path error:\nNewConnector: %q\nOpenRun:      %q\nsql.Open:     %q",
			connErr, runErr, openErr)
	}
	// Lazy validation is preserved: a nonempty but nonexistent
	// directory is NOT refused at connector creation.
	if _, err := NewConnector(filepath.Join(t.TempDir(), "nosuch"), Options{}); err != nil {
		t.Errorf("NewConnector with a nonexistent directory: %v (validation must stay lazy)", err)
	}
}

// TestFix34OpenRunAnchorsDot is the R6 chdir exercise: OpenRun(".")
// must anchor "." to the absolute cwd at open time, so a later chdir
// cannot redirect the cached manifest to another directory's files.
// Two valid runs with SAME-SIZE data files but DISTINCT values are
// used, so R2's byte check cannot hide a path redirection - only the
// values reveal it. On the unfixed code OpenRun stored "." and the
// scan after the chdir read the second run's file. The test is
// isolated and non-parallel and restores the working directory.
func TestFix34OpenRunAnchorsDot(t *testing.T) {
	// Two one-row log runs whose compressed files are the same size
	// but whose body values differ.
	lineA := `{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{},"sev":"ERROR","body":"alpha-body-A"}` + "\n"
	lineB := `{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{},"sev":"ERROR","body":"omega-body-B"}` + "\n"
	dirA := writeRun(t, map[string]string{"log": lineA})
	dirB := writeRun(t, map[string]string{"log": lineB})
	sizeOf := func(dir string) int64 {
		info, err := os.Stat(filepath.Join(dir, "logs.ndjson.zst"))
		if err != nil {
			t.Fatalf("stat: %v", err)
		}
		return info.Size()
	}
	if sizeOf(dirA) != sizeOf(dirB) {
		t.Fatalf("test setup: the two runs' logs files differ in size (%d vs %d); same-size files are required so the byte check cannot mask a redirection", sizeOf(dirA), sizeOf(dirB))
	}
	absA, err := filepath.Abs(dirA)
	if err != nil {
		t.Fatalf("Abs: %v", err)
	}
	// Open "." from inside run A.
	fix24Chdir(t, dirA)
	r, err := OpenRun(".")
	if err != nil {
		t.Fatalf("OpenRun(\".\"): %v", err)
	}
	if r.Dir() != absA {
		t.Errorf("OpenRun(\".\").Dir() = %q, want the anchored absolute path %q", r.Dir(), absA)
	}
	// Chdir into run B: the opened run must still read A's files.
	fix24Chdir(t, dirB)
	sc, err := r.Scan("log")
	if err != nil {
		t.Fatalf("Scan after chdir: %v", err)
	}
	defer sc.Close()
	row, err := sc.Next()
	if err != nil {
		t.Fatalf("Next after chdir: %v", err)
	}
	if row.Value["body"] != "alpha-body-A" {
		t.Errorf("after chdir the scan read body %v, want alpha-body-A from the ORIGINAL run (a redirection to run B would read omega-body-B; the files are same-size so only values reveal it)", row.Value["body"])
	}
	if n, err := r.CountSignal(nil, "log"); err != nil || n != 1 {
		t.Errorf("CountSignal after chdir = %d, %v; want 1, nil from the original run", n, err)
	}
}

// TestFix34NewConnectorAnchorsAtCreation is the connector-side control:
// NewConnector(".") anchors at creation (card 24) and the shared
// validator keeps that path identical to OpenRun's anchoring.
func TestFix34NewConnectorAnchorsAtCreation(t *testing.T) {
	lineA := `{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{},"sev":"ERROR","body":"alpha-body-A"}` + "\n"
	lineB := `{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{},"sev":"ERROR","body":"omega-body-B"}` + "\n"
	dirA := writeRun(t, map[string]string{"log": lineA})
	dirB := writeRun(t, map[string]string{"log": lineB})
	fix24Chdir(t, dirA)
	conn, err := NewConnector(".", Options{})
	if err != nil {
		t.Fatalf("NewConnector(\".\"): %v", err)
	}
	fix24Chdir(t, dirB)
	db := sql.OpenDB(conn)
	defer db.Close()
	rows := fixBothPaths(t, db, "SELECT body FROM logs")
	// The body column value is the raw JSON re-marshal, so it carries
	// its surrounding quotes (documented card 8 behavior).
	if len(rows) != 1 || rows[0][0] != `"alpha-body-A"` {
		t.Errorf("connector created in A, queried from B: rows = %v, want [[\"alpha-body-A\"]]", rows)
	}
}

// ensure the json import is used even if test cases change
var _ = json.Number("")
