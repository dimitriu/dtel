package dtelsql

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// Card 17 (test-suite layer 4, doc/09-test-suite-research.md sec 7 and
// sec 9 item 4): Go native fuzzing at OUR layer - the dolthub/vitess
// fork we depend on has no fuzz targets, so fuzzing the parse ->
// plan -> evaluate pipeline is on us. Three targets:
//
//   - FuzzParseQuery: arbitrary SQL string in; must never panic; the
//     outcome is only a supported plan or a clean "dtelsql: ..."
//     error (unsupported-feature, parse or semantic).
//   - FuzzWhereEval: random rows x random WHERE expressions; no
//     panic, no index-out-of-range on missing fields, deterministic
//     re-evaluation, and only driver.Value types or clean column
//     errors out of every column reader.
//   - FuzzDecodeLine: arbitrary bytes into the NDJSON line decoder;
//     the outcome is an error or a row, never a panic. Invariants:
//     no float64 anywhere in the decoded tree (json.Number end to
//     end, so int64 timestamps never lose digits, doc/02 sec c) and
//     the marshal -> re-decode round trip preserves the value.
//
// Following the vitess/crdb pattern (doc/09 sec 7), the targets
// assert invariants, not just crash-freedom. The LIMIT-bound and
// ORDER BY-monotonicity invariants live in fuzz_invariants_test.go
// as regular unit tests with randomized inputs, so plain
// `go test ./...` covers them without -fuzz. Seed corpora come from
// the README examples, the script/parser test queries and the
// checked-in fixture rows (helpers below); `go test ./...` runs
// every target once over its seed corpus, so the seeds must stay
// fast and passing.

// ---------------------------------------------------------------------------
// Seed corpus helpers
// ---------------------------------------------------------------------------

// fuzzQuerySeeds returns the FuzzParseQuery seed corpus: a hardcoded
// core (README examples, script-test query shapes, parser accept and
// reject cases, vitess-style snippets) plus every SQL-looking string
// literal found in the package's test files and README.md, so the
// corpus tracks the query shapes the suite actually uses.
func fuzzQuerySeeds() []string {
	seeds := []string{
		// README examples.
		"SELECT ts_ns, sev, body FROM logs WHERE sev = 'ERROR' ORDER BY ts_ns DESC",
		"SELECT * FROM logs LIMIT 5",
		"SELECT ts_ns, sev FROM logs WHERE sev = 'ERROR' ORDER BY ts_ns DESC LIMIT 10",
		"SELECT name, val_int, val_double, val_text FROM metrics LIMIT 10",
		"SELECT name, kind, duration_ns FROM spans WHERE status = 'ERROR' ORDER BY duration_ns DESC LIMIT 10",
		// Script-test and parser-test shapes (accepted subset).
		"SELECT * FROM logs",
		"select * from LOGS;",
		"SELECT * FROM `logs`",
		"SELECT logs.sev FROM logs",
		"SELECT sev, body FROM logs",
		"SELECT ts_ns FROM logs WHERE sev = 'ERROR'",
		"SELECT ts_ns FROM logs WHERE sev != 'ERROR'",
		"SELECT ts_ns FROM logs WHERE ts_ns > 1797076800000000001",
		"SELECT ts_ns FROM logs WHERE ts_ns >= 1797076800000000001 AND ts_ns < 1797076800000000003",
		"SELECT ts_ns FROM logs WHERE sev = 'ERROR' OR ts_ns = 1797076800000000003",
		"SELECT ts_ns FROM logs WHERE NOT sev = 'ERROR'",
		"SELECT ts_ns FROM logs WHERE NOT (sev = 'INFO' OR sev = 'DEBUG')",
		"SELECT ts_ns FROM logs WHERE sev IN ('INFO', 'DEBUG')",
		"SELECT ts_ns FROM logs WHERE ts_ns IN (1797076800000000001, 1797076800000000003)",
		"SELECT ts_ns FROM logs WHERE body LIKE '%retry%'",
		"SELECT ts_ns FROM logs WHERE sev LIKE 'ERR%'",
		"SELECT ts_ns FROM logs WHERE trace_id IS NULL",
		"SELECT ts_ns FROM logs WHERE trace_id IS NOT NULL",
		"SELECT ts_ns FROM logs WHERE sev = ?",
		"SELECT ts_ns FROM logs WHERE ts_ns > ? AND sev = ?",
		"SELECT ts_ns FROM logs WHERE sev IN (?, ?)",
		"SELECT ts_ns FROM logs WHERE body LIKE ?",
		"SELECT ts_ns FROM logs ORDER BY ts_ns DESC LIMIT ?",
		"SELECT ts_ns, sev FROM logs WHERE sev = ? ORDER BY ts_ns DESC LIMIT ?",
		"SELECT * FROM logs ORDER BY sev ASC, ts_ns DESC",
		"SELECT * FROM logs LIMIT 0",
		"SELECT * FROM logs WHERE TRUE",
		"SELECT * FROM logs WHERE sev = NULL",
		"SELECT * FROM logs WHERE sev = 1.5",
		"SELECT name, monotonic, temporality, flags FROM metrics WHERE kind = 'sum'",
		"SELECT name, histogram FROM metrics WHERE kind = 'histogram'",
		"SELECT name FROM metrics WHERE val_double = 42.5",
		"SELECT name FROM metrics WHERE val_text = 'NaN'",
		"SELECT sev_num, name, scope FROM logs ORDER BY row_order",
		"SELECT ts_ns FROM logs WHERE sev_num >= 13 ORDER BY ts_ns",
		"SELECT name, status, status_message, scope FROM spans ORDER BY ts_ns",
		// Deliberate rejections (unsupported features, non-SELECT).
		"SELECT * FROM logs GROUP BY sev",
		"SELECT * FROM logs HAVING count(*) > 1",
		"SELECT DISTINCT sev FROM logs",
		"SELECT count(*) FROM logs",
		// Card 32 (doc/16): accepted aggregate shapes - these plan
		// successfully and run through checkPlanInvariants' grouped
		// checks.
		"SELECT COUNT(*) FROM logs",
		"SELECT sev, COUNT(*) FROM logs GROUP BY sev",
		"SELECT sev, COUNT(trace_id), SUM(sev_num), MIN(ts_ns), MAX(ts_ns), AVG(sev_num) FROM logs GROUP BY sev",
		"SELECT COUNT(*) FROM logs HAVING COUNT(*) > 1",
		"SELECT trace_id, COUNT(*) FROM spans WHERE status = 'ERROR' AND trace_id IS NOT NULL GROUP BY trace_id ORDER BY COUNT(*) DESC, trace_id ASC LIMIT 1",
		"SELECT COUNT(*) FROM spans WHERE kind = 'SERVER' HAVING COUNT(*) < ?",
		"SELECT attr('retry'), COUNT(*) FROM logs GROUP BY attr('retry')",
		"SELECT MAX(duration_ns) FROM spans GROUP BY attr('amount') HAVING MAX(duration_ns) > ? ORDER BY MAX(duration_ns) DESC",
		"SELECT l.sev, COUNT(*), COUNT(s.row_order) FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id GROUP BY l.sev",
		"SELECT COUNT(*), 1, 'x', ? FROM logs GROUP BY sev",
		"SELECT sev FROM logs GROUP BY sev HAVING sev = 'ERROR' ORDER BY sev",
		// Card 32: a literal or bind ORDER BY term in a grouped query
		// is a constant (a stable no-op sort), NOT positional - accepted.
		"SELECT COUNT(*) FROM logs GROUP BY sev ORDER BY 1",
		"SELECT sev, COUNT(*) FROM logs GROUP BY sev ORDER BY ?",
		// Card 32: aggregate AST shapes that must stay rejected -
		// nested aggregates, DISTINCT, rollup, windows, positional
		// GROUP BY, wrong arity, aggregates in WHERE/GROUP BY/LIMIT,
		// SELECT * and aliases in aggregate queries, non-key columns.
		"SELECT COUNT(SUM(ts_ns)) FROM logs",
		"SELECT SUM(DISTINCT ts_ns) FROM logs",
		"SELECT COUNT(DISTINCT sev) FROM logs",
		"SELECT sev, COUNT(*) FROM logs GROUP BY sev WITH ROLLUP",
		"SELECT COUNT(*) OVER () FROM logs",
		"SELECT SUM(ts_ns) OVER (PARTITION BY sev) FROM logs",
		"SELECT sev FROM logs GROUP BY 1",
		"SELECT COUNT(ts_ns, sev) FROM logs",
		"SELECT COUNT() FROM logs",
		"SELECT * FROM logs WHERE SUM(ts_ns) > 1",
		"SELECT sev FROM logs GROUP BY COUNT(*)",
		"SELECT COUNT(*) FROM logs LIMIT SUM(ts_ns)",
		"SELECT * FROM logs GROUP BY sev",
		"SELECT COUNT(*) AS c FROM logs",
		"SELECT sev, COUNT(*) FROM logs",
		"SELECT body FROM logs GROUP BY sev",
		"SELECT sev FROM logs HAVING sev = 'ERROR'",
		"SELECT STD(ts_ns) FROM logs",
		"SELECT GROUP_CONCAT(sev) FROM logs",
		"SELECT ANY_VALUE(sev) FROM logs",
		"SELECT SUM(body) FROM logs",
		"SELECT SUM(attr('retry')) FROM logs",
		"SELECT MIN(monotonic) FROM metrics",
		"SELECT COUNT(*) FROM logs ORDER BY body",
		"SELECT attr('missing'), COUNT(*) FROM logs",
		"SELECT sev AS s FROM logs",
		"SELECT * FROM logs LIMIT 1 OFFSET 2",
		"SELECT * FROM logs WHERE sev REGEXP 'ERR.*'",
		"SELECT * FROM logs WHERE sev <=> 'ERROR'",
		"SELECT * FROM (SELECT * FROM logs) t",
		"WITH x AS (SELECT * FROM logs) SELECT * FROM x",
		"SELECT * FROM logs UNION SELECT * FROM spans",
		"INSERT INTO logs (ts_ns) VALUES (1)",
		"UPDATE logs SET sev = 'X'",
		"DELETE FROM logs",
		"CREATE TABLE t (a INT)",
		"BEGIN",
		"SET x = 1",
		"SELECT * FROM logs FOR UPDATE",
		"SELECT * FROM logs WHERE sev = :name",
		"SELECT * FROM nonexistent",
		"SELECT nonexistent FROM logs",
		// Card 38 (doc/21 features 1-2): accepted conditional-count
		// and arithmetic shapes - these plan successfully and run
		// through checkPlanInvariants' arithmetic checks.
		"SELECT COUNT(CASE WHEN status = 'ERROR' THEN 1 END) FROM spans",
		"SELECT COUNT(CASE WHEN status = 'ERROR' THEN 1 ELSE NULL END) FROM spans",
		"SELECT COUNT(*), COUNT(CASE WHEN status = 'ERROR' THEN 1 END) FROM spans HAVING COUNT(CASE WHEN status = 'ERROR' THEN 1 END) * 100 > COUNT(*) * ?",
		"SELECT COUNT(CASE WHEN status IN ('UNSET', 'OK', 'ERROR') THEN 1 END) FROM spans",
		"SELECT COUNT(CASE WHEN status = ? THEN 1 END), COUNT(CASE WHEN status = ? THEN 1 END) FROM spans",
		"SELECT COUNT(CASE WHEN spans.status = 'ERROR' AND attr_int('amount') > 1 THEN 1 END) FROM spans",
		"SELECT COUNT(CASE WHEN duration_ns / 1000 > 3 THEN 1 END) FROM spans",
		"SELECT service, COUNT(*), 100.0 * COUNT(CASE WHEN status = 'ERROR' THEN 1 END) / COUNT(*), AVG(duration_ns) / 1000000.0 FROM spans WHERE kind = 'SERVER' GROUP BY service ORDER BY service",
		"SELECT val_int, val_int - 9007199254740992 FROM metrics WHERE name = 'orders' AND val_int IS NOT NULL",
		"SELECT ts_ns + 1, row_order * 2, duration_ns / 1000000.0 FROM spans",
		"SELECT 2 + 3 * 4, (2 + 3) * 4, 10 - 4 - 3, 100 / 10 / 2, 1 / 2 FROM logs",
		"SELECT ? + 1, ? * 2.0 FROM metrics WHERE name = 'orders'",
		"SELECT row_order FROM logs WHERE ts_ns + 1 > 5 ORDER BY sev_num / 10, row_order DESC",
		"SELECT status FROM spans GROUP BY status HAVING COUNT(*) + 1 > 1 ORDER BY COUNT(*) * 10 + MIN(duration_ns) DESC",
		"SELECT status FROM spans ORDER BY duration_ns / 1000.0 DESC",
		"SELECT l.sev, COUNT(*), COUNT(CASE WHEN s.status = 'ERROR' THEN 1 END) FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id GROUP BY l.sev",
		// Card 38: shapes that must stay rejected - the CASE shape
		// contract, non-whitelisted operators, bad operands, and
		// arithmetic in the positions that stay closed.
		"SELECT COUNT(CASE status WHEN 'ERROR' THEN 1 END) FROM spans",
		"SELECT COUNT(CASE WHEN a THEN 1 WHEN b THEN 1 END) FROM spans",
		"SELECT COUNT(CASE WHEN status = 'ERROR' THEN 2 END) FROM spans",
		"SELECT COUNT(CASE WHEN status = 'ERROR' THEN 1 ELSE 0 END) FROM spans",
		"SELECT COUNT(CASE WHEN status = 'ERROR' THEN 1 ELSE 'x' END) FROM spans",
		"SELECT COUNT(DISTINCT CASE WHEN status = 'ERROR' THEN 1 END) FROM spans",
		"SELECT COUNT(CASE WHEN status = 'ERROR' THEN 1 END) OVER () FROM spans",
		"SELECT CASE WHEN status = 'ERROR' THEN 1 END FROM spans",
		"SELECT COUNT(CASE WHEN COUNT(*) > 0 THEN 1 END) FROM spans",
		"SELECT SUM(CASE WHEN status = 'ERROR' THEN 1 END) FROM spans",
		"SELECT service + 1 FROM spans",
		"SELECT val_int + '1' FROM metrics",
		"SELECT 1 + NULL FROM logs",
		"SELECT 1 + TRUE FROM logs",
		"SELECT ts_ns DIV 2 FROM logs",
		"SELECT ts_ns % 2 FROM logs",
		"SELECT ts_ns & 2 FROM logs",
		"SELECT ts_ns << 2 FROM logs",
		"SELECT -ts_ns FROM logs",
		"SELECT SUM(ts_ns + 1) FROM logs",
		"SELECT ts_ns + 1 FROM logs GROUP BY ts_ns + 1",
		"SELECT ts_ns FROM logs LIMIT 1 + 1",
		"SELECT status + 1 FROM spans GROUP BY service",
		"SELECT ts_ns FROM logs WHERE COUNT(*) + 1 > 2",
		// Parser edge inputs.
		"",
		" ",
		"SELECT",
		";;;",
		"SELECT * FROM logs; SELECT * FROM spans",
		"-- comment only",
		"SELECT * FROM logs -- trailing comment",
		"\x00\x01\x02",
		"SELECT '*' FROM logs",
		"SELECT * FROM logs WHERE body LIKE '100\\%'",
		"SELECT * FROM logs WHERE ts_ns = 9223372036854775807",
		"SELECT * FROM logs WHERE ts_ns = 9223372036854775808",
		"SELECT * FROM logs LIMIT 99999999999999999999",
		"SELECT * FROM logs LIMIT -1",
		// Card 22 (review finding 6): parenthesized query blocks,
		// including nested and comment-prefixed shapes - must be
		// clean unsupported-feature rejections, never silent merges.
		"(SELECT row_order FROM logs ORDER BY row_order ASC LIMIT 1) ORDER BY row_order DESC",
		"(SELECT row_order FROM logs LIMIT 1 OFFSET 1) LIMIT 3",
		"((SELECT row_order FROM logs LIMIT 1))",
		"-- c\n(SELECT row_order FROM logs LIMIT 1) LIMIT 2",
		"/* c */ (SELECT row_order FROM logs)",
		"(SELECT row_order FROM logs WHERE (sev = 'ERROR'))",
		// Card 25 (review coverage item 1): more nested query-block
		// shapes and blocks with outer clauses - same rejection
		// invariant.
		"(((SELECT row_order FROM logs)))",
		"((SELECT row_order FROM logs LIMIT 1) ORDER BY row_order DESC)",
		"(SELECT row_order FROM logs) ORDER BY row_order LIMIT 1",
		"(SELECT sev FROM logs WHERE sev = 'ERROR' ORDER BY ts_ns DESC LIMIT 3) LIMIT 1",
		// Card 25 (review coverage item 1): LIKE cache-transition
		// shapes - a column as the pattern changes per row, and two
		// LIKE placeholders transition between arguments.
		"SELECT row_order FROM logs WHERE sev LIKE sev",
		"SELECT row_order FROM logs WHERE body LIKE sev",
		"SELECT row_order FROM logs WHERE sev LIKE ? AND body LIKE ?",
		// Card 24 (review finding 8): explicit named binds must be
		// clean source-level rejections, and literal/commented
		// colons must stay parseable - paired shapes so a guard
		// that over- or under-rejects fails the invariants.
		"SELECT row_order FROM logs WHERE sev = :v2 AND service = ?",
		"SELECT row_order FROM logs WHERE sev = :v1",
		"SELECT row_order FROM logs LIMIT :v1",
		"SELECT row_order FROM logs WHERE sev = :myvar",
		"SELECT row_order FROM logs WHERE sev = ? AND service = :v2",
		"SELECT row_order FROM logs /*!50000 WHERE sev = :v1 */",
		"SELECT row_order FROM logs /*!99999 WHERE sev = :v1 */",
		"SELECT row_order FROM logs WHERE ':v1' = ':v1'",
		"SELECT row_order FROM logs WHERE body = ':v1' -- :v2\n",
		"SELECT row_order FROM logs /* :v1 */ WHERE sev = ?",
		// Card 34 (second review, R1): comment and nesting shapes
		// for the unified source-token pass - comment spellings that
		// hid tokens from the old textual walkers (a leading '//'
		// line comment, an EXECUTED versioned comment, a '//'
		// between CROSS and JOIN, a nested block inside an active
		// versioned comment) paired with the accepted controls
		// (inert versions, strings and quoted names carrying the
		// same words), so an over- or under-rejecting pass fails the
		// invariants.
		"// leading comment\n(SELECT row_order FROM logs LIMIT 1) ORDER BY row_order",
		"/*! (SELECT row_order FROM logs LIMIT 0) */ ORDER BY row_order",
		"/*!50000 (SELECT row_order FROM logs LIMIT 1) */ ORDER BY row_order",
		"# hash\n(SELECT row_order FROM logs LIMIT 1)",
		"( // inner\nSELECT row_order FROM logs LIMIT 1)",
		"(( /* nested */ SELECT row_order FROM logs LIMIT 1))",
		"SELECT l.row_order FROM logs l CROSS // comment\nJOIN spans s ON l.trace_id=s.trace_id AND l.span_id=s.span_id",
		"SELECT l.row_order FROM logs l CROSS /* c */ JOIN spans s ON l.trace_id=s.trace_id AND l.span_id=s.span_id",
		"SELECT l.row_order FROM logs l CROSS /*!99999 inert */ JOIN spans s ON l.trace_id=s.trace_id AND l.span_id=s.span_id",
		"SELECT l.row_order FROM logs l /*!50000 CROSS */ JOIN spans s ON l.trace_id=s.trace_id AND l.span_id=s.span_id",
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id=s.trace_id AND l.span_id=s.span_id /*!99999 CROSS JOIN */",
		"SELECT * FROM mydb.cross JOIN spans s ON mydb.cross.trace_id = s.trace_id",
		"SELECT row_order FROM logs WHERE sev = /*! /*! ' */ :v2 */ AND service = ?",
		"SELECT row_order FROM logs WHERE sev = /*! /* nested */ :v1 */",
		"SELECT row_order FROM logs /*!99999 /* nested :v1 */ still :v2 */ WHERE sev = 'ERROR'",
		"SELECT row_order FROM logs /*!99999 /*! ' */ :v1 */ WHERE sev = 'ERROR'",
		"SELECT row_order FROM logs WHERE ( /* c */ sev = 'ERROR' )",
		"SELECT row_order FROM logs WHERE body = '/* not a comment */'",
		"SELECT row_order FROM logs WHERE body = ':v1' // :v2\n",
		// Card 30: attribute-access shapes - accepted lookups in
		// projection, WHERE and ORDER BY, short and long forms, plus
		// the deliberate rejections (dynamic keys, qualified function
		// names, wrong arity, nested calls, arbitrary JSON columns,
		// accessors in LIMIT) so an over- or under-accepting whitelist
		// fails the invariants.
		"SELECT row_order, attr_int('attempt'), attr('retry'), res('host.name') FROM logs ORDER BY row_order",
		"SELECT attr('amount') FROM spans ORDER BY attr('amount') DESC",
		"SELECT row_order FROM spans WHERE attr_int('amount') >= 42",
		"SELECT attr(logs.attr, 'attempt') FROM logs",
		"SELECT res(logs.res, 'host.name') FROM logs WHERE attr('retry') = 'true'",
		"SELECT ATTR('attempt'), Res_Int('x') FROM logs ORDER BY attr_int('attempt')",
		"SELECT attr('') FROM logs",
		"SELECT attr('it''s') FROM logs",
		"SELECT attr('a.b') FROM logs WHERE res('service.name') = ?",
		"SELECT attr(?) FROM logs",
		"SELECT attr(sev) FROM logs",
		"SELECT attr(attr('k'), 'x') FROM logs",
		"SELECT attr('k', 'x', 'y') FROM logs",
		"SELECT attr() FROM logs",
		"SELECT attr(5) FROM logs",
		"SELECT db.attr('k') FROM logs",
		"SELECT logs.attr('k') FROM logs",
		"SELECT attr(body, 'k') FROM logs",
		"SELECT attr(logs.res, 'k') FROM logs",
		"SELECT res(attr, 'k') FROM logs",
		"SELECT attr(logs.nosuch, 'k') FROM logs",
		"SELECT attr(other.attr, 'k') FROM logs",
		"SELECT * FROM logs LIMIT attr('k')",
		"SELECT * FROM logs WHERE attr_int('k') IS NULL OR attr_int('k') >= 500",
		"SELECT foo('k') FROM logs",
		"SELECT * FROM logs WHERE sev = upper('x')",
		"SELECT row_order FROM logs WHERE `a:v1` = 1",
		"SELECT row_order FROM logs WHERE sev IN ::list",
		"SELECT row_order FROM logs WHERE sev = :1",
		// Card 26: JOIN binding shapes. Accepted at Prepare (the
		// binding layer resolves sources, aliases, refs in all four
		// clauses and the ON keys; execution still rejects them until
		// card 28), plus the deliberate binding/shape rejections, so
		// an over- or under-accepting dispatcher fails the invariants.
		"SELECT * FROM logs JOIN spans ON logs.trace_id = spans.trace_id",
		"SELECT l.row_order, l.sev FROM logs AS l ORDER BY l.row_order",
		"SELECT l.ts_ns, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id",
		"SELECT c.name, p.name FROM spans c JOIN spans p ON c.trace_id = p.trace_id AND c.parent_id = p.span_id",
		"SELECT * FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id",
		"SELECT * FROM spans s JOIN logs l ON s.trace_id = l.trace_id AND s.span_id = l.span_id",
		"SELECT attr(s.attr,'k') FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id",
		"SELECT l.ts_ns FROM logs l JOIN spans s ON s.trace_id = l.trace_id AND s.span_id = l.span_id ORDER BY s.ts_ns DESC LIMIT 3",
		"SELECT ts_ns FROM logs l JOIN spans s ON l.trace_id = s.trace_id",
		"SELECT attr('k') FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id",
		"SELECT * FROM spans JOIN spans ON spans.trace_id = spans.trace_id",
		"SELECT * FROM logs l JOIN spans l ON l.trace_id = l.trace_id",
		"SELECT * FROM logs l JOIN spans L ON l.trace_id = L.trace_id",
		"SELECT * FROM logs l RIGHT JOIN spans s ON l.trace_id = s.trace_id",
		"SELECT * FROM logs l CROSS JOIN spans s ON l.trace_id = s.trace_id",
		"SELECT * FROM logs l /*!50000 CROSS JOIN spans s ON l.trace_id = s.trace_id */",
		"SELECT * FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.body = 'cross join'",
		"SELECT * FROM logs l JOIN spans s USING (trace_id)",
		"SELECT * FROM logs l JOIN spans s",
		"SELECT * FROM logs l JOIN spans s ON l.trace_id = s.trace_id OR l.span_id = s.span_id",
		"SELECT * FROM logs l JOIN spans s ON l.trace_id != s.trace_id",
		"SELECT * FROM logs l JOIN spans s ON l.sev = l.sev",
		"SELECT * FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.trace_id = s.trace_id",
		"SELECT * FROM logs l JOIN spans s ON l.trace_id = 'x'",
		"SELECT * FROM logs a JOIN logs b ON a.sev = b.sev",
		"SELECT * FROM metrics m JOIN logs l ON m.ts_ns = l.ts_ns",
		"SELECT * FROM logs l JOIN spans s ON l.nosuch = s.trace_id",
		"SELECT * FROM logs l JOIN spans s ON l.trace_id = s.nosuch",
		"SELECT logs.sev FROM logs AS l",
		"SELECT * FROM logs l JOIN spans s ON l.trace_id = s.trace_id JOIN metrics m ON s.trace_id = m.ts_ns",
		// Card 28: JOIN execution shapes - ON orientations, conjunct
		// orders and groupings, alias forms, duplicate output labels,
		// and the LEAD-A2 whitelist rejections (trace-only, span-only,
		// non-key columns, extra keys), so an over- or under-
		// accepting whitelist or key normalization fails the
		// invariants.
		"SELECT l.row_order, s.name FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id",
		"SELECT l.row_order, s.name FROM logs l LEFT JOIN spans s ON s.span_id = l.span_id AND s.trace_id = l.trace_id",
		"SELECT l.row_order FROM logs l LEFT OUTER JOIN spans s ON (l.span_id = s.span_id) AND (l.trace_id = s.trace_id)",
		"SELECT l.row_order FROM logs l JOIN spans s ON ((l.trace_id = s.trace_id) AND (l.span_id = s.span_id))",
		"SELECT * FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id",
		"SELECT l.row_order, s.row_order FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id",
		"SELECT c.name, p.name, c.duration_ns, p.duration_ns FROM spans c INNER JOIN spans p ON c.trace_id = p.trace_id AND c.parent_id = p.span_id ORDER BY c.row_order",
		"SELECT c.name FROM spans c LEFT JOIN spans p ON p.span_id = c.parent_id AND p.trace_id = c.trace_id",
		"SELECT s.name, l.sev FROM spans AS s JOIN logs AS l ON s.trace_id = l.trace_id AND s.span_id = l.span_id",
		"SELECT l.row_order FROM LOGS AS L JOIN SPANS AS S ON L.trace_id = S.trace_id AND L.span_id = S.span_id",
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id",
		"SELECT l.row_order FROM logs l JOIN spans s ON l.span_id = s.span_id",
		"SELECT c.name FROM spans c JOIN spans p ON c.parent_id = p.span_id",
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.service = s.service",
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id AND l.sev = s.status",
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.span_id AND l.span_id = s.trace_id",
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.parent_id = s.span_id",
		"SELECT l.row_order, s.name FROM logs l LEFT JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id WHERE s.row_order IS NULL",
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id WHERE s.status = ? LIMIT ?",
		"SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id LIMIT 0",
	}
	// Dynamic part: SQL-looking string literals from the test files
	// and README.md (bounded length, deduplicated, capped).
	re := regexp.MustCompile(`(?i)"([^"\\]*(?:select|insert|update|delete|create|drop|with |begin|commit|set |show )[^"\\]*)"`)
	files, _ := filepath.Glob("*_test.go")
	files = append(files, "README.md")
	seen := map[string]bool{}
	for _, s := range seeds {
		seen[s] = true
	}
	added := 0
	for _, fn := range files {
		b, err := os.ReadFile(fn)
		if err != nil {
			continue
		}
		for _, m := range re.FindAllSubmatch(b, -1) {
			s := string(m[1])
			if len(s) > 300 || seen[s] {
				continue
			}
			seen[s] = true
			seeds = append(seeds, s)
			added++
			if added >= 400 {
				return seeds
			}
		}
	}
	return seeds
}

// fuzzFixtureLines returns raw NDJSON lines from the checked-in
// sealed fixtures (all three signals), used as seed corpus for
// FuzzDecodeLine and FuzzWhereEval. Missing fixtures simply yield
// fewer seeds - the targets stay hermetic.
func fuzzFixtureLines() [][]byte {
	var out [][]byte
	dirs := []string{
		"testdata/sealed-logs-spans-metrics",
		"testdata/sealed-edge-values",
		"testdata/sealed-otel-fields",
	}
	names := []string{"logs.ndjson.zst", "spans.ndjson.zst", "metrics.ndjson.zst"}
	for _, dir := range dirs {
		for _, name := range names {
			f, err := os.Open(filepath.Join(dir, name))
			if err != nil {
				continue
			}
			zr, err := zstd.NewReader(f)
			if err != nil {
				f.Close()
				continue
			}
			data, err := io.ReadAll(zr)
			zr.Close()
			f.Close()
			if err != nil {
				continue
			}
			n := 0
			for _, line := range bytes.Split(data, []byte("\n")) {
				if len(bytes.TrimSpace(line)) == 0 {
					continue
				}
				out = append(out, line)
				n++
				if n >= 64 { // keep the seed corpus small and fast
					break
				}
			}
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Shared invariant helpers
// ---------------------------------------------------------------------------

// checkPlanInvariants asserts the plan-shape invariants that must
// hold for every query planQuery accepts, in the fuzz target and in
// the randomized unit test alike. Card 26 extended it to the bound
// source/ref model: every reference - projection terms, ORDER BY
// terms, ON keys and attribute lookups - is validated against ITS OWN
// source (slot), not just the plan's first table, and join plans are
// checked structurally (two sources with distinct visible names,
// ON keys normalized to opposite sides 0/1).
func checkPlanInvariants(t *testing.T, query string, p *plan) {
	t.Helper()
	if len(p.sources) == 0 {
		t.Fatalf("planQuery(%q): plan has no bound sources", query)
	}
	for i, src := range p.sources {
		if _, ok := tables[src.table]; !ok {
			t.Fatalf("planQuery(%q): source %d table %q is not an exposed table", query, i, src.table)
		}
		if src.visible == "" {
			t.Fatalf("planQuery(%q): source %d has an empty visible name", query, i)
		}
		for j := 0; j < i; j++ {
			if strings.EqualFold(src.visible, p.sources[j].visible) {
				t.Fatalf("planQuery(%q): duplicate visible name %q in FROM", query, src.visible)
			}
		}
	}
	if p.table != p.sources[0].table {
		t.Fatalf("planQuery(%q): plan table %q is not the first source's table %q", query, p.table, p.sources[0].table)
	}
	if p.join != nil {
		if len(p.sources) != 2 {
			t.Fatalf("planQuery(%q): join plan with %d sources", query, len(p.sources))
		}
		// Card 28 (LEAD-A2): every accepted join plan carries exactly
		// the whitelist's two keys, normalized trace-first -
		// keys[0] is the trace_id equality, keys[1] the
		// span_id/parent_id equality (parser.go validateJoinKeys).
		if len(p.join.keys) != 2 {
			t.Fatalf("planQuery(%q): join plan with %d ON keys, want exactly 2 (the LEAD-A2 whitelist)", query, len(p.join.keys))
		}
		if p.join.keys[0].left.name != "trace_id" || p.join.keys[0].right.name != "trace_id" {
			t.Fatalf("planQuery(%q): first ON key is %+v, want the trace_id equality normalized first", query, p.join.keys[0])
		}
		if !isSpanKey(p.join.keys[1]) {
			t.Fatalf("planQuery(%q): second ON key is %+v, want span_id = span_id or parent_id/span_id across opposite sides", query, p.join.keys[1])
		}
		for _, k := range p.join.keys {
			if k.left.side != 0 || k.right.side != 1 {
				t.Fatalf("planQuery(%q): ON key not normalized to sides 0/1: %+v", query, k)
			}
			if _, ok := p.sources[0].td.lookupColumn(k.left.name); !ok {
				t.Fatalf("planQuery(%q): ON left column %q is not a column of source 0 (%s)", query, k.left.name, p.sources[0].visible)
			}
			if _, ok := p.sources[1].td.lookupColumn(k.right.name); !ok {
				t.Fatalf("planQuery(%q): ON right column %q is not a column of source 1 (%s)", query, k.right.name, p.sources[1].visible)
			}
		}
	} else if len(p.sources) != 1 {
		t.Fatalf("planQuery(%q): %d sources without a join spec", query, len(p.sources))
	}
	if len(p.columns) == 0 {
		t.Fatalf("planQuery(%q): empty projected column list", query)
	}
	if len(p.proj) != len(p.columns) {
		t.Fatalf("planQuery(%q): %d projection terms for %d columns", query, len(p.proj), len(p.columns))
	}
	// Card 32: grouped-plan invariants - key and aggregate slots are
	// dense and unique, the global flag agrees with the key list, and
	// every phase-2 term references a real slot.
	if p.group != nil {
		gp := p.group
		if gp.global != (len(gp.keys) == 0) {
			t.Fatalf("planQuery(%q): global = %v with %d group keys", query, gp.global, len(gp.keys))
		}
		seenKeys := map[keyIdentity]int{}
		for i, k := range gp.keys {
			if k.slot != i {
				t.Fatalf("planQuery(%q): group key %d has slot %d", query, i, k.slot)
			}
			if k.eval == nil {
				t.Fatalf("planQuery(%q): group key %d has no eval", query, i)
			}
			if k.label == "" {
				t.Fatalf("planQuery(%q): group key %d has an empty label", query, i)
			}
			if j, dup := seenKeys[k.ident]; dup {
				t.Fatalf("planQuery(%q): group keys %d and %d share one identity", query, j, i)
			}
			seenKeys[k.ident] = i
		}
		seenAggs := map[aggIdent]int{}
		for i, a := range gp.aggs {
			if a.slot != i {
				t.Fatalf("planQuery(%q): aggregate %d has slot %d", query, i, a.slot)
			}
			if a.label == "" || a.def.name != a.label {
				t.Fatalf("planQuery(%q): aggregate %d label/def.name = %q/%q", query, i, a.label, a.def.name)
			}
			if a.kind != aggCountStar && a.kind != aggCountWhen && a.input == nil {
				t.Fatalf("planQuery(%q): aggregate %d (%s) has no input", query, i, a.label)
			}
			if a.kind == aggCountWhen && a.when == nil {
				t.Fatalf("planQuery(%q): conditional count %d (%s) has no predicate", query, i, a.label)
			}
			if j, dup := seenAggs[a.ident]; dup {
				t.Fatalf("planQuery(%q): aggregates %d and %d share one identity", query, j, i)
			}
			seenAggs[a.ident] = i
			switch a.kind {
			case aggCountStar, aggCount, aggCountWhen:
				if a.def.dbType != "BIGINT" || a.def.nullable {
					t.Fatalf("planQuery(%q): aggregate %d (%s) metadata = %+v, want non-nullable BIGINT", query, i, a.label, a.def)
				}
			case aggAvg:
				if a.def.dbType != "DOUBLE" || !a.def.nullable {
					t.Fatalf("planQuery(%q): aggregate %d (%s) metadata = %+v, want nullable DOUBLE", query, i, a.label, a.def)
				}
			}
		}
	}
	for i, c := range p.columns {
		pj := p.proj[i]
		if pj.eval == nil {
			t.Fatalf("planQuery(%q): projection term %d has no eval", query, i)
		}
		switch pj.kind {
		case projLookup:
			if p.group != nil {
				t.Fatalf("planQuery(%q): phase-1 lookup projection term %d in a grouped plan", query, i)
			}
			checkLookupInvariant(t, query, p, pj.lookup, pj.label, pj.def)
			if pj.column != "" {
				t.Fatalf("planQuery(%q): lookup projection term %d also carries column %q", query, i, pj.column)
			}
			continue
		case projGroupKey:
			if p.group == nil {
				t.Fatalf("planQuery(%q): group-key projection term %d in a plain plan", query, i)
			}
			if pj.slot < 0 || pj.slot >= len(p.group.keys) {
				t.Fatalf("planQuery(%q): group-key projection term %d slot %d out of range", query, i, pj.slot)
			}
			if pj.label != p.group.keys[pj.slot].label {
				t.Fatalf("planQuery(%q): group-key projection term %d label %q != key label %q", query, i, pj.label, p.group.keys[pj.slot].label)
			}
			continue
		case projAggResult:
			if p.group == nil {
				t.Fatalf("planQuery(%q): aggregate-result projection term %d in a plain plan", query, i)
			}
			if pj.slot < 0 || pj.slot >= len(p.group.aggs) {
				t.Fatalf("planQuery(%q): aggregate-result projection term %d slot %d out of range", query, i, pj.slot)
			}
			if pj.label != p.group.aggs[pj.slot].label || pj.def != p.group.aggs[pj.slot].def {
				t.Fatalf("planQuery(%q): aggregate-result projection term %d label/def disagree with the spec", query, i)
			}
			continue
		case projConst:
			if pj.label == "" {
				t.Fatalf("planQuery(%q): constant projection term %d has an empty label", query, i)
			}
			// Card 35 (R4): the label "?" is produced only by a ?
			// placeholder (constLabel), so it must carry that
			// placeholder's ordinal for execute's metadata
			// specialization; every other constant carries none.
			if pj.label == "?" {
				if pj.bindOrd < 1 || pj.bindOrd > p.bindVars {
					t.Fatalf("planQuery(%q): placeholder projection term %d has bindOrd %d outside 1..%d", query, i, pj.bindOrd, p.bindVars)
				}
			} else if pj.bindOrd != 0 {
				t.Fatalf("planQuery(%q): non-placeholder constant projection term %d carries bindOrd %d", query, i, pj.bindOrd)
			}
			continue
		case projArith:
			// Card 38: an arithmetic projection term carries its
			// tree root, registered in the plan for per-execution
			// bind resolution, with a non-empty canonical label.
			if pj.numRoot == nil {
				t.Fatalf("planQuery(%q): arithmetic projection term %d has no tree root", query, i)
			}
			if pj.label == "" || pj.def.name != pj.label {
				t.Fatalf("planQuery(%q): arithmetic projection term %d label/def.name = %q/%q", query, i, pj.label, pj.def.name)
			}
			found := false
			for _, root := range p.numRoots {
				if root == pj.numRoot {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("planQuery(%q): arithmetic projection term %d root is not registered in plan.numRoots", query, i)
			}
			if pj.numRoot.id >= p.numNodes {
				t.Fatalf("planQuery(%q): arithmetic projection term %d root id %d outside 0..%d", query, i, pj.numRoot.id, p.numNodes)
			}
			continue
		}
		// A plain projection term (projPlain): its bound ref must
		// resolve against its OWN source, and label/column/ref name
		// agree.
		if p.group != nil {
			t.Fatalf("planQuery(%q): phase-1 plain projection term %d in a grouped plan", query, i)
		}
		r := pj.ref
		if r.side < 0 || r.side >= len(p.sources) {
			t.Fatalf("planQuery(%q): projection term %d ref side %d out of range", query, i, r.side)
		}
		src := p.sources[r.side]
		col, ok := src.td.lookupColumn(r.name)
		if !ok {
			t.Fatalf("planQuery(%q): projected column %q is not a column of source %d (%s)", query, r.name, r.side, src.visible)
		}
		if pj.column != r.name || pj.label != r.name || c != r.name {
			t.Fatalf("planQuery(%q): plain projection term %d label/column/ref = %q/%q/%q, want %q", query, i, pj.label, pj.column, r.name, c)
		}
		if pj.def.dbType != col.dbType {
			t.Fatalf("planQuery(%q): projection term %d dbType = %q, source column %q has %q", query, i, pj.def.dbType, r.name, col.dbType)
		}
		wantNullable := col.nullable
		if p.join != nil && p.join.leftOuter && r.side == 1 {
			// LEFT join: every right output is nullable on the
			// copied metadata (doc/13 sketch 1).
			wantNullable = true
		}
		if pj.def.nullable != wantNullable {
			t.Fatalf("planQuery(%q): projection term %d nullable = %v, want %v", query, i, pj.def.nullable, wantNullable)
		}
	}
	if p.limit < -1 {
		t.Fatalf("planQuery(%q): limit %d out of range (must be >= -1)", query, p.limit)
	}
	if p.bindVars < 0 {
		t.Fatalf("planQuery(%q): negative bind var count %d", query, p.bindVars)
	}
	if p.limitArg < 0 || p.limitArg > p.bindVars {
		t.Fatalf("planQuery(%q): limitArg %d with %d bind vars", query, p.limitArg, p.bindVars)
	}
	for _, o := range p.orderBy {
		if o.eval == nil {
			t.Fatalf("planQuery(%q): ORDER BY term has no eval", query)
		}
		switch o.kind {
		case orderLookup:
			if p.group != nil {
				t.Fatalf("planQuery(%q): phase-1 lookup ORDER BY term in a grouped plan", query)
			}
			checkLookupInvariant(t, query, p, o.lookup, "", columnDef{})
			if o.column != "" {
				t.Fatalf("planQuery(%q): lookup ORDER BY term also carries column %q", query, o.column)
			}
			continue
		case orderGroupKey:
			if p.group == nil {
				t.Fatalf("planQuery(%q): group-key ORDER BY term in a plain plan", query)
			}
			if o.slot < 0 || o.slot >= len(p.group.keys) {
				t.Fatalf("planQuery(%q): group-key ORDER BY term slot %d out of range", query, o.slot)
			}
			continue
		case orderAggResult:
			if p.group == nil {
				t.Fatalf("planQuery(%q): aggregate-result ORDER BY term in a plain plan", query)
			}
			if o.slot < 0 || o.slot >= len(p.group.aggs) {
				t.Fatalf("planQuery(%q): aggregate-result ORDER BY term slot %d out of range", query, o.slot)
			}
			continue
		case orderConst:
			continue
		case orderArith:
			// Card 38: an arithmetic ORDER BY term carries its tree
			// root, registered in the plan for per-execution bind
			// resolution; it is valid on both paths (phase 1 row
			// scope, phase 2 over the finalized group).
			if o.numRoot == nil {
				t.Fatalf("planQuery(%q): arithmetic ORDER BY term has no tree root", query)
			}
			found := false
			for _, root := range p.numRoots {
				if root == o.numRoot {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("planQuery(%q): arithmetic ORDER BY term root is not registered in plan.numRoots", query)
			}
			if o.numRoot.id >= p.numNodes {
				t.Fatalf("planQuery(%q): arithmetic ORDER BY term root id %d outside 0..%d", query, o.numRoot.id, p.numNodes)
			}
			continue
		}
		if p.group != nil {
			t.Fatalf("planQuery(%q): phase-1 plain ORDER BY term in a grouped plan", query)
		}
		r := o.ref
		if r.side < 0 || r.side >= len(p.sources) {
			t.Fatalf("planQuery(%q): ORDER BY ref side %d out of range", query, r.side)
		}
		if _, ok := p.sources[r.side].td.lookupColumn(r.name); !ok {
			t.Fatalf("planQuery(%q): ORDER BY column %q is not a column of source %d (%s)", query, r.name, r.side, p.sources[r.side].visible)
		}
		if o.column != r.name {
			t.Fatalf("planQuery(%q): ORDER BY column %q != ref name %q", query, o.column, r.name)
		}
	}
}

// checkLookupInvariant asserts the bound-ref invariant of one compiled
// attribute lookup (card 30, extended to the bound sources by card
// 26): its slot must be a real source of the plan, its source name
// must be that source's VISIBLE name, its object must be a column of
// that source's table, and its metadata must be consistent with the
// conversion.
func checkLookupInvariant(t *testing.T, query string, p *plan, l *lookup, label string, def columnDef) {
	t.Helper()
	if l.side < 0 || l.side >= len(p.sources) {
		t.Fatalf("planQuery(%q): lookup %s bound to side %d with %d sources", query, l.describe(), l.side, len(p.sources))
	}
	src := p.sources[l.side]
	if l.source != src.visible {
		t.Fatalf("planQuery(%q): lookup %s bound to source %q, source %d is visible as %q", query, l.describe(), l.source, l.side, src.visible)
	}
	if _, ok := src.td.lookupColumn(l.fn.object); !ok {
		t.Fatalf("planQuery(%q): lookup %s reads object %q, not a column of source %d (%s)", query, l.describe(), l.fn.object, l.side, src.visible)
	}
	fn, ok := lookupFuncs[l.fn.name]
	if !ok || fn.object != l.fn.object || fn.asInt != l.fn.asInt {
		t.Fatalf("planQuery(%q): lookup %s has an inconsistent function definition", query, l.describe())
	}
	if l.fn.object != "attr" && l.fn.object != "res" {
		t.Fatalf("planQuery(%q): lookup %s reads object %q", query, l.describe(), l.fn.object)
	}
	if label != "" {
		if def.name != label || def.nullable != true {
			t.Fatalf("planQuery(%q): lookup column %q metadata = %+v", query, label, def)
		}
		wantType := "TEXT"
		if l.fn.asInt {
			wantType = "BIGINT"
		}
		if def.dbType != wantType {
			t.Fatalf("planQuery(%q): lookup column %q dbType = %q, want %q", query, label, def.dbType, wantType)
		}
	}
}

// cleanPlanError reports whether err is a clean driver planning
// error: every planQuery failure is wrapped in a "dtelsql: ..."
// message (parse, unsupported-feature, unknown table/column, limit
// or placeholder rules) - never a raw library error or a panic.
func cleanPlanError(err error) bool {
	return err != nil && strings.HasPrefix(err.Error(), "dtelsql: ")
}

// assertNoFloat64 walks a decoded JSON tree and fails if any float64
// appears: decodeRow uses json.Decoder.UseNumber, so every JSON
// number must stay a json.Number and int64-exact values (timestamps,
// ids above 2^53) can never be rounded through float64 (doc/02 sec c).
func assertNoFloat64(t *testing.T, v any, path string) {
	t.Helper()
	switch x := v.(type) {
	case float64:
		t.Fatalf("float64 leaked into the decoded tree at %s: %v", path, x)
	case map[string]any:
		for k, val := range x {
			assertNoFloat64(t, val, path+"."+k)
		}
	case []any:
		for i, val := range x {
			assertNoFloat64(t, val, fmt.Sprintf("%s[%d]", path, i))
		}
	}
}

// fuzzArgValue derives a deterministic driver.Value for placeholder
// ordinal ord from the fuzz input bytes, cycling through the
// argument types database/sql can deliver (nil, int64, float64,
// bool, string, []byte).
func fuzzArgValue(seed string, ord int) driver.Value {
	b := []byte(seed)
	if len(b) == 0 {
		return nil
	}
	v := b[(ord*7+3)%len(b)]
	switch v % 6 {
	case 0:
		return nil
	case 1:
		return int64(v) * 1000003
	case 2:
		return float64(v) / 7
	case 3:
		return v%2 == 0
	case 4:
		return string(b[:len(b)/2])
	default:
		return []byte(string(b[:len(b)/3]))
	}
}

// ---------------------------------------------------------------------------
// FuzzParseQuery
// ---------------------------------------------------------------------------

// FuzzParseQuery feeds arbitrary strings to planQuery. Invariants:
// never a panic; the outcome is only a supported plan (whose shape
// satisfies checkPlanInvariants) or a clean "dtelsql: ..." error.
func FuzzParseQuery(f *testing.F) {
	for _, s := range fuzzQuerySeeds() {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, query string) {
		p, err := planQuery(query)
		if err != nil {
			if !cleanPlanError(err) {
				t.Fatalf("planQuery(%q): unclean error %q (want a 'dtelsql: ...' message)", query, err)
			}
			return
		}
		checkPlanInvariants(t, query, p)
	})
}

// ---------------------------------------------------------------------------
// FuzzWhereEval
// ---------------------------------------------------------------------------

// fuzzWhereExprs returns the WHERE-expression seed corpus: shapes
// mirroring the script tests (comparisons, AND/OR/NOT, IN, LIKE,
// IS NULL, placeholders) plus nasty patterns.
func fuzzWhereExprs() []string {
	return []string{
		"sev = 'ERROR'",
		"sev != 'ERROR'",
		"ts_ns > 1797076800000000001",
		"ts_ns >= 1 AND ts_ns <= 9223372036854775807",
		"sev = 'ERROR' AND ts_ns > 1",
		"sev = 'INFO' OR ts_ns = 2",
		"NOT sev = 'ERROR'",
		"NOT (sev = 'INFO' OR sev = 'DEBUG')",
		"sev IN ('INFO', 'DEBUG')",
		"sev NOT IN ('INFO')",
		"ts_ns IN (1, 2, 3)",
		"body LIKE '%retry%'",
		"body LIKE '100\\%'",
		"body LIKE '%'",
		"body LIKE '\\'",
		"body LIKE '_%_'",
		"sev LIKE ?",
		// Card 21 (review finding 1): the empty LIKE pattern paired
		// with rows whose columns are non-NULL - the panic path.
		"sev LIKE ''",
		"body LIKE ''",
		"sev NOT LIKE ''",
		// Card 21 (review finding 2): NaN must never compare equal.
		"ts_ns = 'NaN'",
		"ts_ns IN ('NaN')",
		// Card 21 (decision 8): both negation spellings on a NULL
		// column (name is absent from the default row).
		"name NOT IN ('x')",
		"NOT (name IN ('x'))",
		"name NOT LIKE 'x'",
		"trace_id IS NULL",
		"trace_id IS NOT NULL",
		"sev = NULL",
		"sev = ?",
		"ts_ns > ? AND sev = ?",
		"sev IN (?, ?)",
		"row_order = 1",
		"sev_num >= 13",
		"monotonic = TRUE",
		"val_double = 42.5",
		"val_text = 'NaN'",
		"scope = 'billing' AND name IS NULL",
		"(sev = 'INFO')",
		"TRUE",
		"sev = 'ERROR' AND (ts_ns > 1 OR body LIKE '%x%')",
		// Card 25 (review coverage item 1): LIKE cache-transition
		// shapes - column patterns that change per row (D59 cache
		// recompiles on change), a NULL column pattern, and two LIKE
		// terms with different patterns in one expression.
		"sev LIKE sev",
		"body LIKE sev",
		"sev LIKE body",
		"body LIKE name",
		"sev LIKE 'E%' AND body LIKE '%row%'",
		"attr = '{}'",
		"res = '{\"a\":1}'",
		"body = '\"quoted\"'",
		"ts_ns = 9007199254740993",
		"sev = 1.5",
		"sev = TRUE",
		// Card 30: attribute lookups as WHERE operands - text and
		// integer forms, missing keys (NULL), IS NULL, IN, LIKE and
		// prepared values, over rows whose attr/res carry the fixture
		// shapes and arbitrary fuzz shapes.
		"attr('attempt') = '9007199254740993'",
		"attr_int('attempt') = 9007199254740993",
		"attr('retry') = 'true'",
		"res('host.name') = 'ci-runner-1'",
		"attr('missing') IS NULL",
		"attr_int('attempt') IS NOT NULL",
		"attr('attempt') IN ('1', '2')",
		"attr('retry') LIKE 't%'",
		"attr('retry') = ?",
		"attr_int('attempt') >= ?",
		"NOT attr('missing') IS NULL",
		"res('service.name') = 'checkout' AND attr_int('attempt') > 1",
		// Card 34 (second review, R5): NOT LIKE on type-mismatched
		// operands is the plain negation of the positive form, so
		// both spellings must agree - paired shapes so a mismatch
		// branch that returns false for both operators fails.
		"row_order NOT LIKE '%'",
		"NOT (row_order LIKE '%')",
		"row_order LIKE '%'",
		"sev NOT LIKE 123",
		"NOT (sev LIKE 123)",
		"sev NOT LIKE ?",
		"ts_ns NOT LIKE '1%'",
		"NOT (ts_ns LIKE '1%')",
		// Card 38: arithmetic in WHERE predicates - accepted shapes
		// (comparisons, IN, IS NULL, short-circuiting) and rejected
		// operands (TEXT, BOOL, NULL literal, bad operators).
		"ts_ns + 1 > 5",
		"ts_ns - 1 = ts_ns",
		"row_order * 2 >= 2",
		"ts_ns / 2 < ts_ns",
		"(ts_ns + 1) * 2 > 10",
		"ts_ns + ? > 5",
		"? + 1 > 0",
		"ts_ns + 1 IN (2, 3)",
		"(row_order - row_order) IS NULL",
		"ts_ns + 1 IS NOT NULL",
		"FALSE AND 1 / (row_order - row_order) > 0",
		"TRUE OR 1 / (row_order - row_order) > 0",
		"sev + 1 > 5",
		"ts_ns + '1' > 5",
		"ts_ns + NULL > 5",
		"ts_ns + TRUE > 5",
		"ts_ns DIV 2 > 5",
		"ts_ns % 2 = 0",
		"-ts_ns > 5",
		"attr_int('attempt') + 1 > 1",
		"attr('retry') + 1 > 1",
	}
}

// FuzzWhereEval compiles "SELECT * FROM logs WHERE <expr>" and
// evaluates it against an arbitrary decoded row. Invariants: never a
// panic (in particular no index-out-of-range on missing fields);
// re-evaluation with the same inputs is deterministic; every column
// reader over the arbitrary row yields only driver.Value types or a
// clean column error; evaluation errors are clean driver errors.
func FuzzWhereEval(f *testing.F) {
	defaultRow := `{"v":1,"signal":"log","ts":"1797076800000000001","res":{"service.name":"checkout"},"attr":{"attempt":9007199254740993},"sev":"ERROR","sev_num":17,"trace_id":"abcdef0123456789abcdef0123456789","body":"Payment timeout","scope":"billing"}`
	for _, expr := range fuzzWhereExprs() {
		f.Add(expr, defaultRow)
	}
	for _, line := range fuzzFixtureLines() {
		f.Add("sev = 'ERROR'", string(line))
		f.Add("ts_ns > 0 AND trace_id IS NOT NULL", string(line))
		// Card 21 (review finding 1): the empty LIKE query paired
		// with each fixture row (non-NULL sev) - the panic path.
		f.Add("sev LIKE ''", string(line))
		// Card 30: attribute lookups over each fixture row, whose
		// attr/res carry real keys (attempt, retry, host.name,
		// amount) alongside arbitrary fuzz shapes.
		f.Add("attr_int('attempt') = 9007199254740993", string(line))
		f.Add("attr('retry') = 'true' AND res('host.name') IS NOT NULL", string(line))
	}
	f.Fuzz(func(t *testing.T, whereExpr, rowJSON string) {
		p, err := planQuery("SELECT * FROM logs WHERE " + whereExpr)
		if err != nil {
			if !cleanPlanError(err) {
				t.Fatalf("WHERE %q: unclean planning error %q", whereExpr, err)
			}
			return
		}
		if p.where == nil {
			return
		}
		row, err := decodeRow([]byte(rowJSON))
		if err != nil {
			// A clean decode rejection is a valid outcome.
			return
		}
		rec := &logRecord{runID: "fuzz", order: 1, line: 1, value: row}
		// Card 27: the compiled closures take the candidate input; an
		// ordinary scan sets slot 0 only.
		cand := &candidate{recs: [2]record{rec}, line: 1}
		args := make([]driver.Value, p.bindVars)
		for i := range args {
			args[i] = fuzzArgValue(rowJSON, i+1)
		}
		ctx := &evalCtx{args: args}

		m1, err1 := p.where(cand, ctx)
		m2, err2 := p.where(cand, ctx)
		if m1 != m2 || (err1 == nil) != (err2 == nil) {
			t.Fatalf("WHERE %q over %q: non-deterministic evaluation: (%v, %v) then (%v, %v)",
				whereExpr, rowJSON, m1, err1, m2, err2)
		}
		if err1 != nil && !strings.HasPrefix(err1.Error(), "dtelsql: ") &&
			!strings.HasPrefix(err1.Error(), "column ") {
			t.Fatalf("WHERE %q over %q: unclean evaluation error %q", whereExpr, rowJSON, err1)
		}
		_ = m1

		// Every column reader over the arbitrary row must yield only
		// driver.Value types or a clean column error - no panic, no
		// index-out-of-range on missing fields, no foreign types.
		for _, col := range logsTable.columnNames() {
			v, cerr := rec.column(col)
			if cerr != nil {
				msg := cerr.Error()
				if !strings.HasPrefix(msg, "column ") &&
					!strings.HasPrefix(msg, "dtelsql: ") &&
					!strings.HasPrefix(msg, "re-marshaling JSON: ") {
					t.Fatalf("column %q over %q: unclean error %q", col, rowJSON, msg)
				}
				continue
			}
			switch v.(type) {
			case nil, int64, float64, bool, string:
				// allowed driver.Value types (D14)
			default:
				t.Fatalf("column %q over %q: disallowed value type %T (%v)", col, rowJSON, v, v)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// FuzzDecodeLine
// ---------------------------------------------------------------------------

// FuzzDecodeLine feeds arbitrary bytes to the NDJSON line decoder
// decodeRow. Invariants: never a panic; the outcome is an error or a
// row; no float64 anywhere in the decoded tree (json.Number end to
// end, so ts_ns stays int64-exact); a "ts" decimal string survives
// the int64 read path digit-for-digit; and the marshal -> re-decode
// round trip preserves the decoded value semantically.
func FuzzDecodeLine(f *testing.F) {
	seeds := [][]byte{
		[]byte(""),
		[]byte(" "),
		[]byte("\n"),
		[]byte("null"),
		[]byte("[]"),
		[]byte("{}"),
		[]byte(`{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{},"sev":"ERROR","body":"x"}`),
		[]byte(`{"ts":"9007199254740993"}`),
		[]byte(`{"ts":1797076800000000001}`),
		[]byte(`{"ts":"-9223372036854775808"}`),
		[]byte(`{"ts":"9223372036854775807"}`),
		[]byte(`{"ts":"007"}`),
		[]byte(`{"ts":"1e3"}`),
		[]byte(`{"a":1} {"b":2}`),
		[]byte(`{"a":1} trailing`),
		[]byte(`{"a":`),
		[]byte(`{"a":"\xff\xfe"}`),
		[]byte{0xff, 0xfe, 0x00},
		[]byte(`{"deep":` + strings.Repeat("[", 200) + strings.Repeat("]", 200) + `}`),
		[]byte(`{"big":` + strings.Repeat("9", 400) + `}`),
		[]byte(`{"dup":1,"dup":2}`),
		[]byte(`{"n":-0.0,"e":1E2,"p":+1}`),
	}
	for _, s := range seeds {
		f.Add(s)
	}
	for _, line := range fuzzFixtureLines() {
		f.Add(line)
	}
	f.Fuzz(func(t *testing.T, line []byte) {
		row, err := decodeRow(line)
		if err != nil {
			// A clean rejection is a valid outcome; a panic is not.
			return
		}
		if row == nil {
			t.Fatalf("decodeRow(%q): nil row with nil error", line)
		}
		// Invariant 1: no float64 in the decoded tree.
		assertNoFloat64(t, row, "$")
		// Invariant 2: a "ts" decimal string stays int64-exact
		// through the read path - json.Number preserves the literal
		// and Int64 round-trips it to the same value ParseInt gives.
		if raw, ok := row["ts"]; ok {
			if s, ok := raw.(string); ok {
				if n, perr := strconv.ParseInt(s, 10, 64); perr == nil {
					jn := json.Number(s)
					if jn.String() != s {
						t.Fatalf("decodeRow(%q): json.Number mangled the ts literal %q", line, s)
					}
					if m, jerr := jn.Int64(); jerr != nil || m != n {
						t.Fatalf("decodeRow(%q): ts %q int64 round-trip gave %d, %v; want %d", line, s, m, jerr, n)
					}
				}
			}
		}
		// Invariant 3: marshal -> re-decode preserves the value.
		text, merr := marshalJSON(row)
		if merr != nil {
			t.Fatalf("decodeRow(%q): marshalJSON failed: %v", line, merr)
		}
		row2, derr := decodeRow([]byte(text))
		if derr != nil {
			t.Fatalf("decodeRow(%q): re-decode of marshaled row failed: %v (text %q)", line, derr, text)
		}
		if !reflect.DeepEqual(row, row2) {
			t.Fatalf("decodeRow(%q): round-trip mismatch:\n first:  %#v\n second: %#v", line, row, row2)
		}
	})
}
