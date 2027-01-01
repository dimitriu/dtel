package sqlcli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Card 34 (second-review wave A, review-codex-2.txt findings R1, R5,
// R12, R2): CLI-level regression tests. Exit codes are asserted as
// PROCESSES through the built binary (runSubprocess), per the review's
// instructions; rejections are asserted as exit 2, never as mere
// absence of a panic, and a failed assert must produce NO assertion
// summary on stdout. Each test fails on the unfixed code; verified in
// a scratch worktree at the reviewed commit b0945f8 (see LEDGER.md).

// fix34MutateManifest rewrites a copied run's manifest.json through a
// decode-mutate-encode round trip (key order may change; the seal
// semantics must not).
func fix34MutateManifest(t *testing.T, dir string, mutate func(m map[string]map[string]any)) {
	t.Helper()
	path := filepath.Join(dir, "manifest.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	var m map[string]map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("decode manifest: %v", err)
	}
	mutate(m)
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("encode manifest: %v", err)
	}
	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
}

// fix34RequireExit2NoSummary runs argv through the built binary and
// asserts exit 2 with NO assertion summary on stdout (an evidence or
// query failure is never a passed or failed check).
func fix34RequireExit2NoSummary(t *testing.T, argv ...string) (stdout, stderr string) {
	t.Helper()
	code, stdout, stderr := runSubprocess(t, argv...)
	if code != 2 {
		t.Errorf("dtel-sql %v: exit = %d, want 2; stdout: %q stderr: %q", argv, code, stdout, stderr)
	}
	if strings.Contains(stdout, `"passed"`) || strings.Contains(stdout, `"expect"`) {
		t.Errorf("dtel-sql %v: exit 2 but stdout carries an assertion summary: %q", argv, stdout)
	}
	return stdout, stderr
}

// ---------------------------------------------------------------------------
// R1: the source-guard rejections exit 2 through the CLI
// ---------------------------------------------------------------------------

// TestFix34CLISourceGuardRejections asserts the R1 reproducers as
// exit-2 rejections through the built binary, on the query command and
// on assert. On the unfixed code the leading-comment paren block
// returned all three rows (exit 0), the executable-comment LIMIT 0
// query PASSED assert --nonempty (exit 0, defeating the CLI's LIMIT 0
// safeguard), the CROSS // comment JOIN executed, and the nested-block
// named bind silently mis-bound.
func TestFix34CLISourceGuardRejections(t *testing.T) {
	run := fixtureDir(t, "sealed-logs-spans-metrics")
	cases := []struct {
		name string
		sql  string
		args []string
	}{
		{"leading line comment hides paren block", "// leading comment\n(SELECT row_order FROM logs LIMIT 1) ORDER BY row_order", nil},
		{"executable comment hides LIMIT 0", "/*! (SELECT row_order FROM logs LIMIT 0) */ ORDER BY row_order", nil},
		{"executable comment with version", "/*!50000 (SELECT row_order FROM logs LIMIT 1) */ ORDER BY row_order", nil},
		{"CROSS line comment JOIN", "SELECT l.row_order FROM logs l CROSS // comment\nJOIN spans s ON l.trace_id=s.trace_id AND l.span_id=s.span_id", nil},
		{"CROSS block comment JOIN", "SELECT l.row_order FROM logs l CROSS /* c */ JOIN spans s ON l.trace_id=s.trace_id AND l.span_id=s.span_id", nil},
		{"nested block named bind", "SELECT row_order FROM logs WHERE sev = /*! /*! ' */ :v2 */ AND service = ?", []string{"--text", "checkout", "--text", "ERROR"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			argv := append([]string{"query", "-e", tc.sql}, tc.args...)
			fix34RequireExit2NoSummary(t, append(argv, run)...)
			// The same rejection on the assert command (evidence is
			// intact; the query itself is refused).
			argv = append([]string{"assert", "--require", "logs", "--nonempty", "-e", tc.sql}, tc.args...)
			fix34RequireExit2NoSummary(t, append(argv, run)...)
		})
	}
	// The review's specific safeguard defeat: on the unfixed code this
	// exact assert PASSED (exit 0, passed:true) because execute no
	// longer saw the zero limit inside the executable comment.
	t.Run("executable comment LIMIT 0 defeats assert nonempty (regression)", func(t *testing.T) {
		code, stdout, stderr := runSubprocess(t, "assert", "--require", "logs", "--nonempty",
			"-e", "/*! (SELECT row_order FROM logs LIMIT 0) */ ORDER BY row_order", run)
		if code == 0 {
			t.Errorf("assert with the executable-comment LIMIT 0 query: exit 0 (passed) on the unfixed code; stdout %q stderr %q", stdout, stderr)
		}
		if code != 2 {
			t.Errorf("exit = %d, want 2; stdout %q stderr %q", code, stdout, stderr)
		}
		if strings.Contains(stdout, `"passed"`) {
			t.Errorf("stdout carries an assertion summary: %q", stdout)
		}
	})
	// Accepted controls through the CLI: ordinary comments and
	// parentheses inside WHERE keep working (exit 0).
	code, stdout, _ := runSubprocess(t, "query", "-e",
		"SELECT /* c */ row_order FROM logs WHERE (sev = 'ERROR') -- tail\n", run)
	if code != 0 || !strings.Contains(stdout, `["1"]`) || !strings.Contains(stdout, `["3"]`) {
		t.Errorf("ordinary comment control: exit %d stdout %q, want exit 0 with rows 1 and 3", code, stdout)
	}
}

// ---------------------------------------------------------------------------
// R5: NOT LIKE mismatch consistency through the CLI
// ---------------------------------------------------------------------------

// TestFix34CLINotLikeConsistency asserts the two negation spellings
// agree through the built binary, in WHERE and HAVING, and that an
// --empty gate can no longer reverse outcome between them. On the
// unfixed code "row_order NOT LIKE '%'" yielded no rows while
// "NOT (row_order LIKE '%')" yielded 1,2,3.
func TestFix34CLINotLikeConsistency(t *testing.T) {
	run := fixtureDir(t, "sealed-logs-spans-metrics")
	pairs := [][2]string{
		{"SELECT row_order FROM logs WHERE row_order NOT LIKE '%'",
			"SELECT row_order FROM logs WHERE NOT (row_order LIKE '%')"},
		{"SELECT row_order FROM logs WHERE sev NOT LIKE 123",
			"SELECT row_order FROM logs WHERE NOT (sev LIKE 123)"},
		{"SELECT sev, COUNT(*) FROM logs GROUP BY sev HAVING COUNT(*) NOT LIKE '%'",
			"SELECT sev, COUNT(*) FROM logs GROUP BY sev HAVING NOT (COUNT(*) LIKE '%')"},
	}
	for _, p := range pairs {
		codeA, outA, errA := runSubprocess(t, "query", "-e", p[0], run)
		codeB, outB, errB := runSubprocess(t, "query", "-e", p[1], run)
		if codeA != 0 || codeB != 0 {
			t.Errorf("query pair exit codes = %d, %d, want 0/0; stderr %q %q", codeA, codeB, errA, errB)
			continue
		}
		if outA != outB {
			t.Errorf("spellings disagree:\n  %q -> %q\n  %q -> %q", p[0], outA, p[1], outB)
		}
		// The --empty gate must give the same verdict for both
		// spellings (on the unfixed code the first pair reversed it).
		codeA, _, _ = runSubprocess(t, "assert", "--require", "logs", "--empty", "-e", p[0], run)
		codeB, _, _ = runSubprocess(t, "assert", "--require", "logs", "--empty", "-e", p[1], run)
		if codeA != codeB {
			t.Errorf("--empty gate disagrees: %q -> exit %d, %q -> exit %d", p[0], codeA, p[1], codeB)
		}
	}
	// The headline reproducer now returns all three rows for both
	// spellings (the mismatch branch is the plain negation).
	code, stdout, _ := runSubprocess(t, "query", "-e", "SELECT row_order FROM logs WHERE row_order NOT LIKE '%'", run)
	if code != 0 || !strings.Contains(stdout, `["1"]`) || !strings.Contains(stdout, `["2"]`) || !strings.Contains(stdout, `["3"]`) {
		t.Errorf("row_order NOT LIKE '%%': exit %d stdout %q, want exit 0 with rows 1,2,3", code, stdout)
	}
}

// ---------------------------------------------------------------------------
// R12: the one-alias self-join is refused through the CLI
// ---------------------------------------------------------------------------

// TestFix34CLISelfJoinAlias asserts the R12 reproducer exits 2 through
// the built binary (on the unfixed code it bound and returned a row),
// while two explicit aliases keep working.
func TestFix34CLISelfJoinAlias(t *testing.T) {
	run := fixtureDir(t, "sealed-logs-spans-metrics")
	fix34RequireExit2NoSummary(t, "query", "-e",
		"SELECT spans.name, p.name FROM spans JOIN spans p ON spans.trace_id=p.trace_id AND spans.parent_id=p.span_id", run)
	code, stdout, stderr := runSubprocess(t, "query", "-e",
		"SELECT c.name, p.name FROM spans c JOIN spans p ON c.trace_id=p.trace_id AND c.parent_id=p.span_id", run)
	if code != 0 || !strings.Contains(stdout, `["refund","charge"]`) {
		t.Errorf("two-alias self-join: exit %d stdout %q stderr %q, want exit 0 with [refund charge]", code, stdout, stderr)
	}
}

// ---------------------------------------------------------------------------
// R2: seal byte enforcement and report hardening through the CLI
// ---------------------------------------------------------------------------

// TestFix34CLISealByteEnforcement asserts the R2 seal defects as exit
// 2 with no assertion summary, each on an otherwise intact private
// copy of the fixture: a stale byte count, a null seal, a missing
// bytes field, a negative bytes field, damage OUTSIDE the queried
// signal (assert checks all three signals), and an invalid-UTF-8
// manifest. On the unfixed code the stale seal (280 -> 281) and the
// null seal both queried and asserted with exit 0.
func TestFix34CLISealByteEnforcement(t *testing.T) {
	newCopy := func(t *testing.T) string {
		t.Helper()
		dir := portCLICopyFixture(t, "sealed-logs-spans-metrics")
		// The copy must stay writable for the mutations below.
		if err := os.Chmod(filepath.Join(dir, "manifest.json"), 0o644); err != nil {
			t.Fatalf("chmod manifest: %v", err)
		}
		return dir
	}
	assertArgs := func(dir string) []string {
		return []string{"assert", "--require", "logs", "--nonempty", "-e", "SELECT row_order FROM logs", dir}
	}

	t.Run("stale seal bytes 280 to 281", func(t *testing.T) {
		dir := newCopy(t)
		fix34MutateManifest(t, dir, func(m map[string]map[string]any) {
			m["log"]["bytes"] = 281.0 // json round trip of the float64
		})
		// query refuses too (the Scan-time check), and assert exits 2
		// during count reconciliation with no summary.
		fix34RequireExit2NoSummary(t, "query", "-e", "SELECT row_order FROM logs", dir)
		_, stderr := fix34RequireExit2NoSummary(t, assertArgs(dir)...)
		if !strings.Contains(stderr, "seal mismatch") || !strings.Contains(stderr, "281") || !strings.Contains(stderr, "280") {
			t.Errorf("stderr %q does not name the seal mismatch with expected and actual sizes", stderr)
		}
	})
	t.Run("null signal seal", func(t *testing.T) {
		dir := newCopy(t)
		fix34WriteRawManifest(t, dir, `{"log":null,"span":{"bytes":294,"index_sha256":""},"metric":{"bytes":345,"index_sha256":""}}`)
		fix34RequireExit2NoSummary(t, assertArgs(dir)...)
	})
	t.Run("missing bytes field", func(t *testing.T) {
		dir := newCopy(t)
		fix34MutateManifest(t, dir, func(m map[string]map[string]any) {
			delete(m["log"], "bytes")
		})
		fix34RequireExit2NoSummary(t, assertArgs(dir)...)
	})
	t.Run("negative bytes field", func(t *testing.T) {
		dir := newCopy(t)
		fix34MutateManifest(t, dir, func(m map[string]map[string]any) {
			m["log"]["bytes"] = -1.0
		})
		fix34RequireExit2NoSummary(t, assertArgs(dir)...)
	})
	t.Run("damage outside FROM still exits 2", func(t *testing.T) {
		// The query reads logs only, but assert reconciles all three
		// signals: a damaged span seal must fail the command.
		dir := newCopy(t)
		fix34MutateManifest(t, dir, func(m map[string]map[string]any) {
			m["span"]["bytes"] = 295.0
		})
		_, stderr := fix34RequireExit2NoSummary(t, assertArgs(dir)...)
		if !strings.Contains(stderr, "span") {
			t.Errorf("stderr %q does not name the damaged span signal", stderr)
		}
	})
	t.Run("invalid UTF-8 manifest", func(t *testing.T) {
		dir := newCopy(t)
		bad := append([]byte(`{"log":{"bytes":`), 0xff)
		bad = append(bad, []byte(`}}`)...)
		if err := os.WriteFile(filepath.Join(dir, "manifest.json"), bad, 0o644); err != nil {
			t.Fatalf("write manifest: %v", err)
		}
		fix34RequireExit2NoSummary(t, assertArgs(dir)...)
	})
	t.Run("LIMIT 0 keeps its no-open behavior on a stale seal", func(t *testing.T) {
		dir := newCopy(t)
		fix34MutateManifest(t, dir, func(m map[string]map[string]any) {
			m["log"]["bytes"] = 281.0
		})
		code, stdout, stderr := runSubprocess(t, "query", "-e", "SELECT row_order FROM logs LIMIT 0", dir)
		if code != 0 {
			t.Errorf("query LIMIT 0 on a stale-seal run: exit %d, want 0 (no signal file may be opened); stderr %q", code, stderr)
		}
		if strings.Contains(stdout, `["1"]`) {
			t.Errorf("LIMIT 0 returned rows: %q", stdout)
		}
	})
}

// fix34WriteRawManifest writes arbitrary manifest.json content.
func fix34WriteRawManifest(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(content), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
}

// TestFix34CLIReportHardening asserts the R2 report defects as exit 2
// with no assertion summary, each independently on otherwise intact
// evidence: an empty report id, ambiguous duplicate control keys
// (capture and rejected_requests with different values), and invalid
// UTF-8 in report.json. On the unfixed code the empty id passed
// requireString and the duplicates silently won on the last value.
func TestFix34CLIReportHardening(t *testing.T) {
	newRun := func(t *testing.T) string {
		t.Helper()
		dir := writeScratchRun(t, map[string]string{
			"log": logLine("1797076800000000001", `,"sev":"ERROR"`),
		}, []string{"log"})
		writeReport(t, dir, map[string]any{"logs": 1})
		return dir
	}
	assertArgs := func(dir string) []string {
		return []string{"assert", "--require", "logs", "--nonempty", "-e", "SELECT row_order FROM logs", dir}
	}
	// baseReport is the valid report document as raw text, so the
	// duplicate-key defects can be written by hand.
	baseReport := func(dir string) string {
		return fmt.Sprintf(`{"version":1,"id":"scratchrun","directory":%q,"started":"2026-12-29T00:00:00Z","finished":"2026-12-29T00:00:01Z","duration_ms":1,"exit_code":null,"capture":"complete","logs":1,"spans":0,"metrics":0,"rejected_requests":0}`, dir)
	}

	t.Run("empty report id", func(t *testing.T) {
		dir := newRun(t)
		writeRawReport(t, dir, strings.Replace(baseReport(dir), `"id":"scratchrun"`, `"id":""`, 1))
		_, stderr := fix34RequireExit2NoSummary(t, assertArgs(dir)...)
		if !strings.Contains(stderr, "id") {
			t.Errorf("stderr %q does not name the id defect", stderr)
		}
	})
	t.Run("duplicate capture keys with different values", func(t *testing.T) {
		dir := newRun(t)
		// The last value ("complete") would silently win on map
		// decoding and authorize the check on the unfixed code.
		writeRawReport(t, dir, strings.Replace(baseReport(dir), `"capture":"complete"`, `"capture":"incomplete","capture":"complete"`, 1))
		_, stderr := fix34RequireExit2NoSummary(t, assertArgs(dir)...)
		if !strings.Contains(stderr, "duplicate key") {
			t.Errorf("stderr %q does not name the duplicate key", stderr)
		}
	})
	t.Run("duplicate rejected_requests with different values", func(t *testing.T) {
		dir := newRun(t)
		writeRawReport(t, dir, strings.Replace(baseReport(dir), `"rejected_requests":0`, `"rejected_requests":1,"rejected_requests":0`, 1))
		fix34RequireExit2NoSummary(t, assertArgs(dir)...)
	})
	t.Run("duplicate key with the same value stays legal", func(t *testing.T) {
		dir := newRun(t)
		writeRawReport(t, dir, strings.Replace(baseReport(dir), `"capture":"complete"`, `"capture":"complete","capture":"complete"`, 1))
		code, stdout, stderr := runSubprocess(t, assertArgs(dir)...)
		if code != 0 {
			t.Errorf("same-value duplicate: exit %d, want 0 (unambiguous); stdout %q stderr %q", code, stdout, stderr)
		}
	})
	t.Run("invalid UTF-8 report", func(t *testing.T) {
		dir := newRun(t)
		bad := append([]byte(`{"version":1,"id":"`), 0xff)
		bad = append(bad, []byte(`"}`)...)
		if err := os.WriteFile(filepath.Join(dir, "report.json"), bad, 0o644); err != nil {
			t.Fatalf("write report: %v", err)
		}
		fix34RequireExit2NoSummary(t, assertArgs(dir)...)
	})
}

// TestFix34CLILegalEvidenceKept pins the R2 legality rules that must
// survive the hardening: relocated directories (the report keeps its
// old absolute directory field), a null import exit_code, a nonzero
// command exit code, and a {} empty manifest.
func TestFix34CLILegalEvidenceKept(t *testing.T) {
	t.Run("relocated directory with null exit_code", func(t *testing.T) {
		// A private copy of the fixture: report.json still carries the
		// ORIGINAL absolute directory and a null exit_code; both stay
		// legal and the assert passes.
		dir := portCLICopyFixture(t, "sealed-logs-spans-metrics")
		code, stdout, stderr := runSubprocess(t, "assert", "--require", "logs", "--nonempty",
			"-e", "SELECT row_order FROM logs", dir)
		if code != 0 || !strings.Contains(stdout, `"passed":true`) {
			t.Errorf("relocated fixture assert: exit %d stdout %q stderr %q, want exit 0 passed", code, stdout, stderr)
		}
	})
	t.Run("nonzero command exit_code stays legal", func(t *testing.T) {
		dir := writeScratchRun(t, map[string]string{
			"log": logLine("1797076800000000001", `,"sev":"ERROR"`),
		}, []string{"log"})
		writeReport(t, dir, map[string]any{"logs": 1, "exit_code": 1})
		code, stdout, stderr := runSubprocess(t, "assert", "--require", "logs", "--nonempty",
			"-e", "SELECT row_order FROM logs", dir)
		if code != 0 || !strings.Contains(stdout, `"passed":true`) {
			t.Errorf("nonzero exit_code assert: exit %d stdout %q stderr %q, want exit 0 passed", code, stdout, stderr)
		}
	})
	t.Run("empty {} manifest stays a valid empty seal", func(t *testing.T) {
		dir := writeScratchRun(t, nil, nil)
		// {} opens cleanly and every signal reads as zero rows (D9);
		// assert itself always requires a --require signal, so the
		// empty-seal legality is pinned through query.
		code, stdout, stderr := runSubprocess(t, "query", "-e", "SELECT row_order FROM logs", dir)
		if code != 0 {
			t.Errorf("query on a {} manifest run: exit %d, want 0 (empty seal stays valid); stdout %q stderr %q", code, stdout, stderr)
		}
		if strings.Contains(stdout, `["1"]`) {
			t.Errorf("empty seal returned rows: %q", stdout)
		}
	})
}
