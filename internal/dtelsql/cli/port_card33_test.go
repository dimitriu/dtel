package sqlcli

// Card 33 (chain step 6): the ported CI checks through the built
// dtel-sql binary (doc/17 implementation step 1: "Compare the saved
// counts and named witnesses above, on both direct and prepared paths,
// then check the CLI's exit statuses"; doc/15 exit matrix).
//
// The driver-level parity proofs live in the root package
// (port_card33_test.go); this file demonstrates the ported assertions
// as a CI step would run them: dtel-sql assert on the sealed fixture
// runs, the two-hop jq harness over two query outputs, and the exit
// statuses (0 pass / 1 expectation failed on intact evidence / 2
// untrustworthy evidence). Negative controls run on private copies
// re-imported with dtel write; the committed fixtures are never
// modified. Results are recorded in doc/19-ci-parity-results.md.

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	portCLIPCExcerpt = "petclinic/registration.ndjson"
	portCLIOOExcerpt = "openobserve/outage.ndjson"

	portCLIHealthy = "9b2412039cb74fc062bda1c52504959f"
	portCLIOutage  = "a8d4ef0127ffd8228c3b90bb2a2a63a9"
)

// portCLISQL reads one ported SQL file relative to the repo root.
func portCLISQL(tb testing.TB, rel string) string {
	tb.Helper()
	p := filepath.Join("..", "testdata", "ci-parity", "sql", rel)
	abs, err := filepath.Abs(p)
	if err != nil {
		tb.Fatalf("sql %s: %v", rel, err)
	}
	if _, err := os.Stat(abs); err != nil {
		tb.Fatalf("sql %s: %v", rel, err)
	}
	return abs
}

// portCLIOracleDir returns the absolute oracle directory.
func portCLIOracleDir(tb testing.TB) string {
	tb.Helper()
	abs, err := filepath.Abs(filepath.Join("..", "testdata", "ci-parity", "oracle"))
	if err != nil {
		tb.Fatalf("oracle dir: %v", err)
	}
	return abs
}

// portCLIStrict reports whether the parity job runs in STRICT mode
// (DTEL_SQL_PARITY_STRICT=1, card 37 / review ISSUE 18b): missing
// external tools FAIL instead of skipping, so a green strict run
// proves zero skipped comparisons. Ordinary runs keep the skip
// behavior.
func portCLIStrict() bool {
	return os.Getenv("DTEL_SQL_PARITY_STRICT") == "1"
}

// portCLIRequireJQ finds jq or skips (fails in strict mode).
func portCLIRequireJQ(tb testing.TB) string {
	tb.Helper()
	jq, err := exec.LookPath("jq")
	if err != nil {
		if portCLIStrict() {
			tb.Fatalf("jq unavailable but DTEL_SQL_PARITY_STRICT=1: the parity job requires jq (zero skipped comparisons)")
		}
		tb.Skip("jq unavailable; skipping the harness comparison")
	}
	return jq
}

// portCLIRequireDtel finds the dtel binary or skips (fails in strict
// mode). The binary is a TOOL requirement; the sibling source
// checkout is never needed (the originals are committed under
// testdata/fixture-src/ci-parity/).
func portCLIRequireDtel(tb testing.TB) string {
	tb.Helper()
	dtel := os.Getenv("DTEL_BIN")
	if dtel == "" {
		dtel, _ = exec.LookPath("dtel")
	}
	if dtel == "" {
		if portCLIStrict() {
			tb.Fatalf("dtel binary unavailable but DTEL_SQL_PARITY_STRICT=1: the parity job requires dtel for the re-import controls (set DTEL_BIN)")
		}
		tb.Skip("dtel binary unavailable (set DTEL_BIN to override the path)")
	}
	return dtel
}

// portCLIOriginalExcerpt returns the COMMITTED original excerpt path
// (card 37, review ISSUE 18b: testdata/fixture-src/ci-parity/, so the
// controls run without a sibling checkout). A missing committed input
// FAILS - it never skips.
func portCLIOriginalExcerpt(tb testing.TB, rel string) string {
	tb.Helper()
	p := filepath.Join("..", "testdata", "fixture-src", "ci-parity", rel)
	abs, err := filepath.Abs(p)
	if err != nil {
		tb.Fatalf("excerpt %s: %v", rel, err)
	}
	if _, err := os.Stat(abs); err != nil {
		tb.Fatalf("committed excerpt %s is missing (a missing committed input must fail, not skip): %v", rel, err)
	}
	return abs
}

// portCLIMutate imports a mutated private copy of an excerpt with dtel
// write and returns the new sealed run directory. mutate returns false
// to drop a row.
func portCLIMutate(tb testing.TB, excerptRel string,
	mutate func(row map[string]any) bool) string {
	tb.Helper()
	dtel := portCLIRequireDtel(tb)
	src := portCLIOriginalExcerpt(tb, excerptRel)
	data, err := os.ReadFile(src)
	if err != nil {
		tb.Fatalf("read excerpt: %v", err)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		d := json.NewDecoder(bytes.NewReader(line))
		d.UseNumber()
		var v any
		if err := d.Decode(&v); err != nil {
			tb.Fatalf("decode excerpt line: %v", err)
		}
		row := v.(map[string]any)
		if !mutate(row) {
			continue
		}
		if err := enc.Encode(row); err != nil {
			tb.Fatalf("encode mutated row: %v", err)
		}
	}
	tmp := filepath.Join(tb.TempDir(), "mutated.ndjson")
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		tb.Fatalf("write mutated excerpt: %v", err)
	}
	store := tb.TempDir()
	cmd := exec.Command(dtel, "--store", store, "write", "-f", tmp)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		tb.Fatalf("dtel write: %v\n%s", err, stderr.String())
	}
	entries, err := os.ReadDir(store)
	if err != nil || len(entries) != 1 {
		tb.Fatalf("dtel write: store entries = %v, %v", entries, err)
	}
	return filepath.Join(store, entries[0].Name())
}

// portCLICopyFixture copies a committed fixture to a private temp dir
// (for the incomplete-report control; the committed fixture itself is
// never modified).
func portCLICopyFixture(tb testing.TB, name string) string {
	tb.Helper()
	src := fixtureDir(tb, name)
	dst := filepath.Join(tb.TempDir(), name)
	cmd := exec.Command("cp", "-r", src, dst)
	if out, err := cmd.CombinedOutput(); err != nil {
		tb.Fatalf("cp -r %s %s: %v\n%s", src, dst, err, out)
	}
	return dst
}

// portCLIRunTwoHop runs the two-hop jq harness over two captured
// query outputs and returns its stdout, stderr and exit code. -L
// with the ABSOLUTE oracle directory is REQUIRED (ISSUE 32):
// two-hop.jq includes ci-helpers.jq for the single strict_id
// definition, and jq 1.8.2 resolves include only via -L or the
// caller CWD.
func portCLIRunTwoHop(tb testing.TB, jq, writes, parents string) (string, string, int) {
	tb.Helper()
	oracleDir := portCLIOracleDir(tb)
	harness := exec.Command(jq, "-en",
		"-L", oracleDir,
		"--slurpfile", "writes", writes,
		"--slurpfile", "parents", parents,
		"-f", filepath.Join(oracleDir, "two-hop.jq"))
	var hOut, hErr bytes.Buffer
	harness.Stdout = &hOut
	harness.Stderr = &hErr
	err := harness.Run()
	exitCode := 0
	if ee, ok := err.(*exec.ExitError); ok {
		exitCode = ee.ExitCode()
	} else if err != nil {
		tb.Fatalf("harness run: %v", err)
	}
	return hOut.String(), hErr.String(), exitCode
}

// ---------------------------------------------------------------------------
// the ported assertions as a CI step, with exit statuses
// ---------------------------------------------------------------------------

// TestPort33CLIPetClinicAsserts runs the PetClinic ports through the
// built binary: failed-pet-write and registration-parent under
// --nonempty, the two-hop jq harness over both query outputs, and the
// exit-1 / exit-2 matrix entries.
func TestPort33CLIPetClinicAsserts(t *testing.T) {
	pc := fixtureDir(t, "sealed-petclinic-registration")
	writeSQL := portCLISQL(t, "petclinic/failed-pet-write.sql")
	parentSQL := portCLISQL(t, "petclinic/registration-parent.sql")

	// The proposal's headline assertion (doc/17):
	//   dtel-sql assert --require spans --nonempty -f failed-pet-write.sql "$pc"
	code, stdout, stderr := runSubprocess(t, "assert",
		"--require", "spans", "--nonempty", "-f", writeSQL, pc)
	if code != 0 {
		t.Fatalf("failed-pet-write assert exit = %d, want 0; stderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, `"expect":"nonempty"`) ||
		!strings.Contains(stdout, `"rows":"1"`) ||
		!strings.Contains(stdout, `"passed":true`) {
		t.Errorf("failed-pet-write summary = %q, want nonempty/1/passed", stdout)
	}

	code, stdout, stderr = runSubprocess(t, "assert",
		"--require", "spans", "--nonempty", "-f", parentSQL, pc)
	if code != 0 {
		t.Fatalf("registration-parent assert exit = %d, want 0; stderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, `"rows":"1"`) {
		t.Errorf("registration-parent summary = %q, want rows 1", stdout)
	}

	// The two-hop harness (doc/17) lives in a SUBTEST so a jq skip
	// never masks the CLI exit assertions above (card 37, review
	// ISSUE 18b): both query outputs, then the shared-(trace_id,
	// repository span_id) predicate with the metadata shape asserted.
	// Two separate --nonempty checks could pass on unrelated
	// requests; this cannot.
	t.Run("two-hop-harness", func(t *testing.T) {
		jq := portCLIRequireJQ(t)
		work := t.TempDir()
		writes := filepath.Join(work, "writes.jsonl")
		parents := filepath.Join(work, "parents.jsonl")
		// Capture the two query outputs to files with the built
		// binary, checking each status before the harness runs.
		for _, pair := range []struct{ sql, out string }{{writeSQL, writes}, {parentSQL, parents}} {
			cmd := cliCommand(t, "query", "-f", pair.sql, pc)
			f, err := os.Create(pair.out)
			if err != nil {
				t.Fatalf("create %s: %v", pair.out, err)
			}
			cmd.Stdout = f
			var errBuf bytes.Buffer
			cmd.Stderr = &errBuf
			if err := cmd.Run(); err != nil {
				f.Close()
				t.Fatalf("query %s: %v\n%s", pair.sql, err, errBuf.String())
			}
			if err := f.Close(); err != nil {
				t.Fatalf("close %s: %v", pair.out, err)
			}
		}
		oracleDir := portCLIOracleDir(t)
		harness := exec.Command(jq, "-en",
			"-L", oracleDir,
			"--slurpfile", "writes", writes,
			"--slurpfile", "parents", parents,
			"-f", filepath.Join(oracleDir, "two-hop.jq"))
		var hOut, hErr bytes.Buffer
		harness.Stdout = &hOut
		harness.Stderr = &hErr
		err := harness.Run()
		if err != nil {
			t.Fatalf("two-hop harness: %v\n%s\n%s", err, hOut.String(), hErr.String())
		}
		if strings.TrimSpace(hOut.String()) != "true" {
			t.Errorf("two-hop harness output = %q, want true", hOut.String())
		}
	})

	// Wrong expectation on INTACT evidence must produce exit 1:
	// --empty on a query that returns one row.
	code, stdout, _ = runSubprocess(t, "assert",
		"--require", "spans", "--empty", "-f", writeSQL, pc)
	if code != 1 {
		t.Errorf("wrong-expectation assert exit = %d, want 1", code)
	}
	if !strings.Contains(stdout, `"passed":false`) {
		t.Errorf("wrong-expectation summary = %q, want passed false", stdout)
	}

	// A required signal with zero rows is unusable evidence, exit 2:
	// the PetClinic excerpt has no logs.
	code, _, _ = runSubprocess(t, "assert",
		"--require", "logs", "--nonempty", "-f", writeSQL, pc)
	if code != 2 {
		t.Errorf("--require logs on a log-less run exit = %d, want 2", code)
	}

	// An incomplete report is exit 2 (private copy; the committed
	// fixture is never patched).
	broken := portCLICopyFixture(t, "sealed-petclinic-registration")
	rp := filepath.Join(broken, "report.json")
	rb, err := os.ReadFile(rp)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	rb = bytes.Replace(rb, []byte(`"capture":"complete"`), []byte(`"capture":"incomplete"`), 1)
	if err := os.WriteFile(rp, rb, 0o644); err != nil {
		t.Fatalf("write report: %v", err)
	}
	code, _, _ = runSubprocess(t, "assert",
		"--require", "spans", "--nonempty", "-f", writeSQL, broken)
	if code != 2 {
		t.Errorf("incomplete-report assert exit = %d, want 2", code)
	}

	// A missing report is exit 2 as well.
	noReport := portCLICopyFixture(t, "sealed-petclinic-registration")
	if err := os.Remove(filepath.Join(noReport, "report.json")); err != nil {
		t.Fatalf("remove report: %v", err)
	}
	code, _, _ = runSubprocess(t, "assert",
		"--require", "spans", "--nonempty", "-f", writeSQL, noReport)
	if code != 2 {
		t.Errorf("missing-report assert exit = %d, want 2", code)
	}
}

// TestPort33CLIOpenObserveAsserts runs the OpenObserve ports through
// the built binary with the parameterized trace binding (--text).
func TestPort33CLIOpenObserveAsserts(t *testing.T) {
	oo := fixtureDir(t, "sealed-openobserve-outage")
	linksSQL := portCLISQL(t, "openobserve/error-log-links.sql")
	edgeSQL := portCLISQL(t, "openobserve/reporting-to-audit.sql")
	negSQL := portCLISQL(t, "openobserve/cross-service-edge.sql")
	statusSQL := portCLISQL(t, "openobserve/outage-server-status.sql")

	// Error log links: four rows expected.
	code, stdout, stderr := runSubprocess(t, "assert",
		"--require", "logs", "--require", "spans", "--nonempty",
		"-f", linksSQL, oo)
	if code != 0 {
		t.Fatalf("error-log-links assert exit = %d, want 0; stderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, `"rows":"4"`) {
		t.Errorf("error-log-links summary = %q, want rows 4", stdout)
	}

	// The healthy trace has the reporting->audit edge.
	code, stdout, stderr = runSubprocess(t, "assert",
		"--require", "spans", "--nonempty", "--text", portCLIHealthy,
		"-f", edgeSQL, oo)
	if code != 0 {
		t.Fatalf("healthy edge assert exit = %d, want 0; stderr: %s", code, stderr)
	}
	if !strings.Contains(stdout, `"rows":"1"`) {
		t.Errorf("healthy edge summary = %q, want rows 1", stdout)
	}

	// The outage trace has none: --nonempty fails with exit 1 on
	// intact evidence (a wrong expectation must not pass).
	code, stdout, _ = runSubprocess(t, "assert",
		"--require", "spans", "--nonempty", "--text", portCLIOutage,
		"-f", edgeSQL, oo)
	if code != 1 {
		t.Errorf("outage edge --nonempty exit = %d, want 1", code)
	}
	if !strings.Contains(stdout, `"passed":false`) {
		t.Errorf("outage edge summary = %q, want passed false", stdout)
	}

	// The negative check: no cross-service edge in the outage trace.
	code, _, stderr = runSubprocess(t, "assert",
		"--require", "spans", "--empty", "--text", portCLIOutage,
		"-f", negSQL, oo)
	if code != 0 {
		t.Fatalf("outage cross-service --empty exit = %d, want 0; stderr: %s", code, stderr)
	}
	// ...and the same --empty on the healthy trace fails (exit 1):
	// the query can see edges, so the outage emptiness is meaningful.
	code, _, _ = runSubprocess(t, "assert",
		"--require", "spans", "--empty", "--text", portCLIHealthy,
		"-f", negSQL, oo)
	if code != 1 {
		t.Errorf("healthy cross-service --empty exit = %d, want 1", code)
	}

	// The outage server status check: empty on the outage trace.
	code, _, stderr = runSubprocess(t, "assert",
		"--require", "spans", "--empty", "--text", portCLIOutage,
		"-f", statusSQL, oo)
	if code != 0 {
		t.Fatalf("outage-server-status --empty exit = %d, want 0; stderr: %s", code, stderr)
	}
}

// TestPort33CLINegativeControls runs a subset of the negative controls
// through the CLI to show the exit statuses flip on private re-imported
// copies (the full control matrix lives in the root package tests).
func TestPort33CLINegativeControls(t *testing.T) {
	writeSQL := portCLISQL(t, "petclinic/failed-pet-write.sql")
	parentSQL := portCLISQL(t, "petclinic/registration-parent.sql")
	linksSQL := portCLISQL(t, "openobserve/error-log-links.sql")
	statusSQL := portCLISQL(t, "openobserve/outage-server-status.sql")

	t.Run("change-update-trace-two-nonempty-pass-harness-fails", func(t *testing.T) {
		// The failed write moves to another trace: BOTH --nonempty
		// asserts still pass (exit 0) on unrelated requests, and only
		// the two-hop harness detects the broken relationship.
		dir := portCLIMutate(t, portCLIPCExcerpt, func(row map[string]any) bool {
			if row["signal"] == "span" && row["span_id"] == "6e4b73f0670e31c7" {
				row["trace_id"] = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			}
			return true
		})
		code, _, _ := runSubprocess(t, "assert",
			"--require", "spans", "--nonempty", "-f", writeSQL, dir)
		if code != 0 {
			t.Errorf("failed-pet-write --nonempty on the mutated copy exit = %d, want 0 (still matches)", code)
		}
		code, _, _ = runSubprocess(t, "assert",
			"--require", "spans", "--nonempty", "-f", parentSQL, dir)
		if code != 0 {
			t.Errorf("registration-parent --nonempty on the mutated copy exit = %d, want 0 (still matches)", code)
		}
		// The harness leg lives in a nested subtest so a jq skip
		// never masks the CLI assertions above.
		t.Run("harness", func(t *testing.T) {
			jq := portCLIRequireJQ(t)
			work := t.TempDir()
			writes := filepath.Join(work, "writes.jsonl")
			parents := filepath.Join(work, "parents.jsonl")
			for _, pair := range []struct{ sql, out string }{{writeSQL, writes}, {parentSQL, parents}} {
				cmd := cliCommand(t, "query", "-f", pair.sql, dir)
				f, err := os.Create(pair.out)
				if err != nil {
					t.Fatalf("create %s: %v", pair.out, err)
				}
				cmd.Stdout = f
				if err := cmd.Run(); err != nil {
					f.Close()
					t.Fatalf("query %s: %v", pair.sql, err)
				}
				f.Close()
			}
			harnessOut, _, exitCode := portCLIRunTwoHop(t, jq, writes, parents)
			if exitCode != 1 {
				t.Errorf("two-hop harness on the mutated copy exit = %d, want 1 (relationship broken)", exitCode)
			}
			// ISSUE 16e (final iteration): on failure the harness prints
			// the compared keys of both result sets, not a bare `false`.
			for _, want := range []string{"writes_keys", "parents_keys",
				"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "f54f19233995d79255fc46486dd6451e"} {
				if !strings.Contains(harnessOut, want) {
					t.Errorf("two-hop harness failure output missing %q; got:\n%s", want, harnessOut)
				}
			}
			if !strings.HasSuffix(strings.TrimSpace(harnessOut), "false") {
				t.Errorf("two-hop harness failure output must end with the line `false`; got:\n%s", harnessOut)
			}
		})
	})

	t.Run("broken-parent-link-harness-prints-compared-keys", func(t *testing.T) {
		// The second author's exercise (doc/20): the failed UPDATE
		// span's parent_id is set to the nonexistent ffffffffffffffff.
		// Both individual checks still match; only the two-hop harness
		// catches the dangling link, and its failure output must show
		// the compared keys of both result sets (ISSUE 16e).
		dir := portCLIMutate(t, portCLIPCExcerpt, func(row map[string]any) bool {
			if row["signal"] == "span" && row["span_id"] == "6e4b73f0670e31c7" {
				row["parent_id"] = "ffffffffffffffff"
			}
			return true
		})
		// The harness leg lives in a nested subtest so a jq skip
		// never masks the CLI assertions above.
		t.Run("harness", func(t *testing.T) {
			jq := portCLIRequireJQ(t)
			work := t.TempDir()
			writes := filepath.Join(work, "writes.jsonl")
			parents := filepath.Join(work, "parents.jsonl")
			for _, pair := range []struct{ sql, out string }{{writeSQL, writes}, {parentSQL, parents}} {
				cmd := cliCommand(t, "query", "-f", pair.sql, dir)
				f, err := os.Create(pair.out)
				if err != nil {
					t.Fatalf("create %s: %v", pair.out, err)
				}
				cmd.Stdout = f
				if err := cmd.Run(); err != nil {
					f.Close()
					t.Fatalf("query %s: %v", pair.sql, err)
				}
				f.Close()
			}
			harnessOut, _, exitCode := portCLIRunTwoHop(t, jq, writes, parents)
			if exitCode != 1 {
				t.Errorf("two-hop harness on the broken-link copy exit = %d, want 1 (relationship broken)", exitCode)
			}
			// The compared keys: the write's (trace_id, parent_id) with
			// the dangling parent, and the upper edge's (trace_id,
			// repository span_id) it failed to match.
			for _, want := range []string{"writes_keys", "parents_keys",
				"ffffffffffffffff", "7c6e6252280db161", "f54f19233995d79255fc46486dd6451e"} {
				if !strings.Contains(harnessOut, want) {
					t.Errorf("two-hop harness failure output missing compared key %q; got:\n%s", want, harnessOut)
				}
			}
			if !strings.HasSuffix(strings.TrimSpace(harnessOut), "false") {
				t.Errorf("two-hop harness failure output must end with the line `false`; got:\n%s", harnessOut)
			}
		})
	})

	t.Run("falsify-all-witnesses-exit-1", func(t *testing.T) {
		// All four error logs move to the healthy trace: the
		// existential error-log-links check finally fails.
		dir := portCLIMutate(t, portCLIOOExcerpt, func(row map[string]any) bool {
			if row["signal"] == "log" {
				if n, ok := row["sev_num"].(json.Number); ok && n.String() == "17" {
					row["trace_id"] = portCLIHealthy
				}
			}
			return true
		})
		code, _, _ := runSubprocess(t, "assert",
			"--require", "logs", "--require", "spans", "--nonempty",
			"-f", linksSQL, dir)
		if code != 1 {
			t.Errorf("error-log-links --nonempty with all witnesses falsified exit = %d, want 1", code)
		}
	})

	t.Run("change-500-to-200-exit-1", func(t *testing.T) {
		// The outage SERVER span's code 500 becomes 200: the
		// outage-server-status --empty check flips to exit 1.
		dir := portCLIMutate(t, portCLIOOExcerpt, func(row map[string]any) bool {
			if row["signal"] == "span" && row["span_id"] == "7733093fb1b18d75" {
				attr := row["attr"].(map[string]any)
				attr["http.response.status_code"] = json.Number("200")
			}
			return true
		})
		code, _, _ := runSubprocess(t, "assert",
			"--require", "spans", "--empty", "--text", portCLIOutage,
			"-f", statusSQL, dir)
		if code != 1 {
			t.Errorf("outage-server-status --empty after 500->200 exit = %d, want 1", code)
		}
	})
}
