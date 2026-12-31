package dtelsql

import (
	"errors"
	"fmt"
	"math/rand"
	"strconv"
	"strings"
	"testing"
)

// Card 17 companion: the doc/09 sec 7 invariant-style assertions
// ("parsed LIMIT n always yields <= n rows", "ORDER BY ts_ns DESC
// output is non-increasing") as REGULAR unit tests with randomized
// inputs, so plain `go test ./...` covers them without -fuzz (the
// fuzz targets in fuzz_test.go assert the parse/eval/decode
// invariants). All randomness uses fixed seeds, so the tests are
// deterministic.
//
// Card 25 (review coverage item 1) tightens the proofs: the old
// checks were one-sided - a monotonicity check permits an EMPTY
// result and a length upper bound permits TOO FEW rows - so every
// randomized query now also asserts the EXACT expected row count,
// computed by an independent restatement of the generator contract
// (fuzzInvariantWhere.matches below). The WHERE list gained positive
// matching cases: the old "body LIKE 'row 1%'" case matches zero rows
// because the body column value starts with the JSON quote character
// (the review's observation), which made it vacuous for the
// monotonicity proof; it is kept with an exact zero expectation and
// joined by positive LIKE cases, including a column-pattern LIKE
// whose per-row pattern changes exercise the compiled-pattern cache
// transitions (decision D59).

// fuzzInvariantLogLines builds n log NDJSON lines with unique ts
// values, cycling severities (every third row has none -> NULL sev),
// a trace_id on every fourth row and a per-row attribute.
func fuzzInvariantLogLines(n int) string {
	var b strings.Builder
	sevs := []string{"ERROR", "INFO", "WARN", "DEBUG"}
	for i := 0; i < n; i++ {
		fields := []string{
			`"v":1`,
			`"signal":"log"`,
			fmt.Sprintf(`"ts":"%d"`, 1797076800000000000+int64(i)*1000),
			`"res":{"service.name":"fuzz-svc"}`,
			`"attr":{"idx":` + strconv.Itoa(i) + `}`,
		}
		if i%3 != 0 {
			fields = append(fields, fmt.Sprintf(`"sev":"%s"`, sevs[i%len(sevs)]))
		}
		if i%4 == 0 {
			fields = append(fields, `"trace_id":"abcdef0123456789abcdef0123456789"`)
		}
		fields = append(fields, fmt.Sprintf(`"body":"row %d payload"`, i))
		b.WriteString("{" + strings.Join(fields, ",") + "}\n")
	}
	return b.String()
}

// fuzzInvariantWhere is one WHERE clause plus the exact number of
// generated rows it must match. matches restates the generator's
// deterministic field rules independently of the driver: row i (0-based)
// has ts 1797076800000000000+i*1000, no sev when i%3==0 and otherwise
// sevs[i%4] with sevs = [ERROR INFO WARN DEBUG], a trace_id when
// i%4==0, and a body column value of `"row <i> payload"` - the raw
// JSON re-marshal, so it STARTS WITH THE QUOTE CHARACTER.
type fuzzInvariantWhere struct {
	where   string
	matches func(n int) int
}

// countIf counts the i in [0,n) satisfying pred.
func countIf(n int, pred func(i int) bool) int {
	c := 0
	for i := 0; i < n; i++ {
		if pred(i) {
			c++
		}
	}
	return c
}

func fuzzInvariantWheres() []fuzzInvariantWhere {
	return []fuzzInvariantWhere{
		{"", func(n int) int { return n }},
		{" WHERE sev = 'ERROR'", func(n int) int {
			return countIf(n, func(i int) bool { return i%3 != 0 && i%4 == 0 })
		}},
		{" WHERE sev != 'ERROR'", func(n int) int {
			// A NULL sev never matches != (two-valued filtering).
			return countIf(n, func(i int) bool { return i%3 != 0 && i%4 != 0 })
		}},
		{" WHERE sev IS NULL", func(n int) int {
			return countIf(n, func(i int) bool { return i%3 == 0 })
		}},
		{" WHERE sev IS NOT NULL", func(n int) int {
			return countIf(n, func(i int) bool { return i%3 != 0 })
		}},
		{" WHERE ts_ns > 1797076800000030000", func(n int) int {
			return countIf(n, func(i int) bool { return i*1000 > 30000 })
		}},
		{" WHERE trace_id IS NULL", func(n int) int {
			return countIf(n, func(i int) bool { return i%4 != 0 })
		}},
		// The review's observation: the body column value starts with
		// the JSON quote, so this pattern - which would match the
		// unquoted text - matches ZERO rows. Kept with an exact zero
		// expectation so the quote behavior itself is pinned.
		{" WHERE body LIKE 'row 1%'", func(n int) int { return 0 }},
		// Positive matching cases (card 25): substring match, and the
		// same prefix match anchored at the quote character.
		{" WHERE body LIKE '%row 1%'", func(n int) int {
			return countIf(n, func(i int) bool {
				return strings.Contains(fmt.Sprintf("\"row %d payload\"", i), "row 1")
			})
		}},
		{` WHERE body LIKE '"row 1%'`, func(n int) int {
			return countIf(n, func(i int) bool {
				return strings.HasPrefix(fmt.Sprintf("\"row %d payload\"", i), `"row 1`)
			})
		}},
		// Column-pattern LIKE: the pattern is the row's own sev, so it
		// changes from row to row and exercises the compiled-pattern
		// cache transitions (D59) with positive matches.
		{" WHERE sev LIKE sev", func(n int) int {
			return countIf(n, func(i int) bool { return i%3 != 0 })
		}},
		{" WHERE sev IN ('ERROR', 'WARN')", func(n int) int {
			return countIf(n, func(i int) bool { return i%3 != 0 && (i%4 == 0 || i%4 == 2) })
		}},
		{" WHERE sev = 'ERROR' OR trace_id IS NOT NULL", func(n int) int {
			return countIf(n, func(i int) bool { return i%4 == 0 })
		}},
	}
}

// TestFuzzInvariantParseCleanErrors feeds randomized SQL-ish strings
// to planQuery: never a panic, and the outcome is only a plan
// satisfying checkPlanInvariants or a clean "dtelsql: ..." error.
// Two generators: pure token soup (mostly parse rejections) and
// semi-valid queries (mostly the accept path).
func TestFuzzInvariantParseCleanErrors(t *testing.T) {
	rng := rand.New(rand.NewSource(17))
	tokens := []string{
		"SELECT", "select", "*", "FROM", "logs", "spans", "metrics", "WHERE",
		"sev", "ts_ns", "=", "!=", "<", ">=", "'ERROR'", "AND", "OR", "NOT",
		"IN", "(", ")", ",", "LIKE", "IS", "NULL", "LIMIT", "10", "?",
		"ORDER", "BY", "DESC", "ASC", "JOIN", "GROUP", "INSERT", ";", "--",
		"\n", "\x00", "`logs`", "1.5", "9223372036854775808",
	}
	for i := 0; i < 1500; i++ {
		var b strings.Builder
		for j := 0; j < rng.Intn(12); j++ {
			b.WriteString(tokens[rng.Intn(len(tokens))])
			b.WriteString(" ")
		}
		q := b.String()
		p, err := planQuery(q)
		if err != nil {
			if !cleanPlanError(err) {
				t.Fatalf("planQuery(%q): unclean error %q", q, err)
			}
			continue
		}
		checkPlanInvariants(t, q, p)
	}

	cols := []string{"*", "ts_ns", "sev", "ts_ns, sev", "row_order, body"}
	tables := []string{"logs", "spans", "metrics", "LOGS", "nope"}
	whereCols := []string{"sev", "ts_ns", "trace_id", "name", "nope"}
	ops := []string{"=", "!=", "<", ">=", "LIKE", "IN"}
	lits := []string{"'ERROR'", "1", "1.5", "NULL", "?", "('A','B')", "9223372036854775807"}
	for i := 0; i < 1500; i++ {
		var b strings.Builder
		b.WriteString("SELECT ")
		b.WriteString(cols[rng.Intn(len(cols))])
		b.WriteString(" FROM ")
		b.WriteString(tables[rng.Intn(len(tables))])
		if rng.Intn(2) == 0 {
			b.WriteString(" WHERE ")
			b.WriteString(whereCols[rng.Intn(len(whereCols))])
			b.WriteString(" ")
			b.WriteString(ops[rng.Intn(len(ops))])
			b.WriteString(" ")
			b.WriteString(lits[rng.Intn(len(lits))])
		}
		if rng.Intn(3) == 0 {
			b.WriteString(" ORDER BY ts_ns ")
			if rng.Intn(2) == 0 {
				b.WriteString("DESC")
			} else {
				b.WriteString("ASC")
			}
		}
		if rng.Intn(3) == 0 {
			fmt.Fprintf(&b, " LIMIT %d", rng.Intn(100))
		}
		q := b.String()
		p, err := planQuery(q)
		if err != nil {
			if !cleanPlanError(err) {
				t.Fatalf("planQuery(%q): unclean error %q", q, err)
			}
			continue
		}
		checkPlanInvariants(t, q, p)
	}
}

// TestFuzzInvariantParenBlocksRejected asserts the REJECTION
// invariant for parenthesized query blocks (card 22, decision D64;
// card 25 review coverage item 1): every shape whose leading token
// (after comments and open parens) is SELECT must be refused with the
// unsupported-feature parenthesized-block error - never silently
// merged - while parentheses inside WHERE keep working. Nested blocks
// are generated at randomized depths.
func TestFuzzInvariantParenBlocksRejected(t *testing.T) {
	queries := []string{
		"(SELECT row_order FROM logs)",
		"(SELECT row_order FROM logs ORDER BY row_order ASC LIMIT 1) ORDER BY row_order DESC",
		"(SELECT row_order FROM logs LIMIT 1 OFFSET 1) LIMIT 3",
		"((SELECT row_order FROM logs LIMIT 1))",
		"(((SELECT row_order FROM logs)))",
		"-- c\n(SELECT row_order FROM logs LIMIT 1) LIMIT 2",
		"/* c */ (SELECT row_order FROM logs)",
		"(SELECT row_order FROM logs) ORDER BY row_order LIMIT 1",
		"(SELECT row_order FROM logs WHERE (sev = 'ERROR'))",
		// Card 34 (R1): comment spellings that hid the block from the
		// old textual walker - a leading '//' line comment and an
		// EXECUTABLE versioned comment whose inner tokens are parsed
		// for real - plus comments inside the nesting.
		"// leading comment\n(SELECT row_order FROM logs LIMIT 1) ORDER BY row_order",
		"/*! (SELECT row_order FROM logs LIMIT 0) */ ORDER BY row_order",
		"/*!50000 (SELECT row_order FROM logs LIMIT 1) */ ORDER BY row_order",
		"# hash\n(SELECT row_order FROM logs LIMIT 1)",
		"( // inner\nSELECT row_order FROM logs LIMIT 1)",
		"(( /* nested */ SELECT row_order FROM logs LIMIT 1))",
	}
	rng := rand.New(rand.NewSource(23))
	inners := []string{
		"SELECT row_order FROM logs",
		"SELECT row_order FROM logs LIMIT 1",
		"SELECT sev FROM logs WHERE sev = 'ERROR' ORDER BY ts_ns DESC LIMIT 3",
	}
	for i := 0; i < 200; i++ {
		q := inners[rng.Intn(len(inners))]
		for d := 0; d < 1+rng.Intn(5); d++ {
			q = "(" + q + ")"
		}
		queries = append(queries, q)
	}
	for _, q := range queries {
		_, err := planQuery(q)
		if err == nil {
			t.Errorf("planQuery(%q): accepted, want the parenthesized-block rejection", q)
			continue
		}
		if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "parenthesized query blocks") {
			t.Errorf("planQuery(%q): err = %v, want ErrUnsupported naming parenthesized query blocks", q, err)
		}
		if !cleanPlanError(err) {
			t.Errorf("planQuery(%q): unclean error %q", q, err)
		}
	}
	// Positive controls: parentheses inside WHERE still plan.
	for _, q := range []string{
		"SELECT row_order FROM logs WHERE (sev = 'ERROR')",
		"SELECT row_order FROM logs WHERE (sev = 'ERROR' OR sev = 'INFO') AND (ts_ns > 1)",
	} {
		if _, err := planQuery(q); err != nil {
			t.Errorf("planQuery(%q): %v, want accepted (WHERE parentheses)", q, err)
		}
	}
}

// TestFuzzInvariantSourceGuardsRejected asserts the REJECTION
// invariants for the two other source guards of the unified token pass
// (card 34, R1): an explicit named bind is refused wherever the
// tokenizer reads one - including inside an EXECUTED versioned comment
// and after a nested block the old walker re-entered - while colons in
// strings, quoted names, ordinary comments and INERT versioned comments
// never falsely reject; and the CROSS JOIN spelling is refused with any
// comment spelling between CROSS and JOIN, while the words inside
// strings, comments, inert versions and qualified names never misfire.
// Randomized comment insertion varies the spellings between tokens.
func TestFuzzInvariantSourceGuardsRejected(t *testing.T) {
	comments := []string{
		" ", " /* c */ ", " // c\n", " -- c\n", " # c\n",
		" /*!99999 inert :v9 CROSS JOIN */ ", " /* a */ /* b */ ",
	}
	rng := rand.New(rand.NewSource(34))
	// Named binds: every generated query carries exactly one explicit
	// :v7 bind at a randomized position among comment spellings.
	bindShapes := []string{
		"SELECT row_order FROM logs WHERE sev = :v7",
		"SELECT row_order FROM logs WHERE sev = ? AND service = :v7",
		"SELECT row_order FROM logs LIMIT :v7",
		"SELECT row_order FROM logs WHERE sev = /*!50000 :v7 */",
		"SELECT row_order FROM logs WHERE sev = /*! /* nested */ :v7 */",
		// The review's divergence shape: the nested block holds an
		// unterminated string the old walker tripped on, bailing
		// before the bind (card 34, R1).
		"SELECT row_order FROM logs WHERE sev = /*! /*! ' */ :v7 */ AND service = ?",
	}
	for i := 0; i < 200; i++ {
		q := bindShapes[rng.Intn(len(bindShapes))]
		// Insert a random comment before the bind token.
		idx := strings.Index(q, ":v7")
		q = q[:idx] + comments[rng.Intn(len(comments))] + q[idx:]
		_, err := planQuery(q)
		if err == nil {
			t.Errorf("planQuery(%q): accepted, want the named-bind rejection", q)
			continue
		}
		if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "named bind variable :v7") {
			t.Errorf("planQuery(%q): err = %v, want ErrUnsupported naming :v7", q, err)
		}
		if !cleanPlanError(err) {
			t.Errorf("planQuery(%q): unclean error %q", q, err)
		}
	}
	// Named-bind positive controls: colons where the tokenizer reads
	// none must plan (or fail for an unrelated pinned reason, never a
	// named-bind rejection).
	for _, q := range []string{
		"SELECT row_order FROM logs WHERE body = ':v7'",
		"SELECT row_order FROM logs WHERE `a:v7` = 1",
		"SELECT row_order FROM logs /* :v7 */ WHERE sev = 'ERROR'",
		"SELECT row_order FROM logs // :v7\nWHERE sev = 'ERROR'",
		"SELECT row_order FROM logs /*!99999 WHERE sev = :v7 */",
		"SELECT row_order FROM logs /*!99999 /* nested :v7 */ still */ WHERE sev = 'ERROR'",
	} {
		_, err := planQuery(q)
		if err != nil && strings.Contains(err.Error(), "named bind variable") {
			t.Errorf("planQuery(%q): false named-bind rejection: %v", q, err)
		}
	}
	// CROSS JOIN: randomized comment spellings between the two tokens.
	for i := 0; i < 200; i++ {
		q := "SELECT l.row_order FROM logs l CROSS" + comments[rng.Intn(len(comments))] +
			"JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id"
		_, err := planQuery(q)
		if err == nil {
			t.Errorf("planQuery(%q): accepted, want the CROSS JOIN rejection", q)
			continue
		}
		if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "CROSS JOIN") {
			t.Errorf("planQuery(%q): err = %v, want ErrUnsupported naming CROSS JOIN", q, err)
		}
		if !cleanPlanError(err) {
			t.Errorf("planQuery(%q): unclean error %q", q, err)
		}
	}
	// CROSS positive controls: the words inside strings, comments,
	// inert versions and qualified names must not misfire.
	for _, q := range []string{
		"SELECT row_order FROM logs WHERE body = 'cross join'",
		"SELECT row_order FROM logs /* cross join */ WHERE sev = 'ERROR'",
		"SELECT row_order FROM logs /*!99999 CROSS JOIN */ WHERE sev = 'ERROR'",
		"SELECT * FROM mydb.cross JOIN spans s ON mydb.cross.trace_id = s.trace_id",
	} {
		_, err := planQuery(q)
		if err != nil && strings.Contains(err.Error(), "CROSS JOIN") {
			t.Errorf("planQuery(%q): false CROSS JOIN rejection: %v", q, err)
		}
	}
}

// TestFuzzInvariantLimitBound asserts the doc/09 sec 7 invariant:
// LIMIT n yields EXACTLY min(n, expected matches) rows - not just at
// most n (the old one-sided check permitted too few rows) - with
// randomized WHERE clauses, with and without ORDER BY, and with LIMIT
// ? placeholders.
func TestFuzzInvariantLimitBound(t *testing.T) {
	const nRows = 64
	dir := writeRun(t, map[string]string{"log": fuzzInvariantLogLines(nRows)})
	db := openDir(t, dir)
	rng := rand.New(rand.NewSource(18))
	wheres := fuzzInvariantWheres()
	for i := 0; i < 300; i++ {
		n := rng.Intn(nRows + 8) // 0..71, straddling the row count
		w := wheres[rng.Intn(len(wheres))]
		want := w.matches(nRows)
		if n < want {
			want = n
		}
		var q string
		var args []any
		switch rng.Intn(3) {
		case 0:
			q = fmt.Sprintf("SELECT ts_ns FROM logs%s LIMIT %d", w.where, n)
		case 1:
			q = fmt.Sprintf("SELECT ts_ns FROM logs%s ORDER BY ts_ns DESC LIMIT %d", w.where, n)
		default:
			q = fmt.Sprintf("SELECT ts_ns FROM logs%s ORDER BY ts_ns ASC LIMIT ?", w.where)
			args = []any{int64(n)}
		}
		_, rows := queryAll(t, db, q, args...)
		if len(rows) != want {
			t.Fatalf("query %q: got %d rows, want exactly %d (LIMIT %d, %d matching rows)", q, len(rows), want, n, w.matches(nRows))
		}
	}
}

// TestFuzzInvariantOrderByMonotonic asserts the doc/09 sec 7
// invariant: ORDER BY ts_ns DESC output is non-increasing (ASC
// non-decreasing) AND has exactly the expected row count (the old
// monotonicity-only check permitted an empty result), with randomized
// WHERE clauses and LIMITs. The generated rows have unique ts values,
// so the order key is a total order and no NULL-placement subtleties
// apply.
func TestFuzzInvariantOrderByMonotonic(t *testing.T) {
	const nRows = 64
	dir := writeRun(t, map[string]string{"log": fuzzInvariantLogLines(nRows)})
	db := openDir(t, dir)
	rng := rand.New(rand.NewSource(19))
	wheres := fuzzInvariantWheres()
	for i := 0; i < 300; i++ {
		desc := rng.Intn(2) == 0
		dirWord := "ASC"
		if desc {
			dirWord = "DESC"
		}
		w := wheres[rng.Intn(len(wheres))]
		q := fmt.Sprintf("SELECT ts_ns FROM logs%s ORDER BY ts_ns %s", w.where, dirWord)
		want := w.matches(nRows)
		if rng.Intn(2) == 0 {
			limit := rng.Intn(nRows + 8)
			q += fmt.Sprintf(" LIMIT %d", limit)
			if limit < want {
				want = limit
			}
		}
		_, rows := queryAll(t, db, q)
		if len(rows) != want {
			t.Fatalf("query %q: got %d rows, want exactly %d", q, len(rows), want)
		}
		for r := 1; r < len(rows); r++ {
			prev, okPrev := rows[r-1][0].(int64)
			cur, okCur := rows[r][0].(int64)
			if !okPrev || !okCur {
				t.Fatalf("query %q: row %d ts_ns not an int64: %v (%T)", q, r, rows[r][0], rows[r][0])
			}
			if desc && cur > prev {
				t.Fatalf("query %q: DESC output increases at row %d: %d then %d", q, r+1, prev, cur)
			}
			if !desc && cur < prev {
				t.Fatalf("query %q: ASC output decreases at row %d: %d then %d", q, r+1, prev, cur)
			}
		}
	}
}
