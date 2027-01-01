package sqlcli

// Card 37 (second-review wave D), CLI level: the --help/-h successful
// stdout path (review ISSUE 17), the R3 witness assertions as real
// subprocesses with their exit statuses, and the check.sh entry point
// end to end (another cwd, spaces in paths, missing tools, partial
// output, metadata errors, a broken edge, wrong/malformed phase IDs,
// live mode). Exit codes are asserted through the BUILT binary, never
// go run (review R15: go run maps a child exit 2 to shell status 1).

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// --help / -h (ISSUE 17)
// ---------------------------------------------------------------------------

// TestPort37CLIHelp pins the --help/-h contract (card 37, review
// ISSUE 17): a successful stdout path at the top level AND on
// query/assert, exit 0, usage on stdout and nothing on stderr - and
// never intercepting a flag-like --text value.
func TestPort37CLIHelp(t *testing.T) {
	run := fixtureDir(t, "sealed-logs-spans-metrics")

	// Top level and on both commands: exit 0, usage on STDOUT.
	for _, argv := range [][]string{
		{"--help"}, {"-h"},
		{"query", "--help"}, {"query", "-h"},
		{"assert", "--help"}, {"assert", "-h"},
	} {
		code, stdout, stderr := runSubprocess(t, argv...)
		if code != 0 {
			t.Errorf("dtel-sql %v: exit = %d, want 0", argv, code)
		}
		if !strings.Contains(stdout, "usage:") || !strings.Contains(stdout, "dtel-sql query") {
			t.Errorf("dtel-sql %v: stdout = %q, want the usage text", argv, stdout)
		}
		if stderr != "" {
			t.Errorf("dtel-sql %v: stderr = %q, want empty (help is not an error)", argv, stderr)
		}
	}

	// A flag-like VALUE is bound verbatim, never intercepted: the
	// grouped-constant query returns the bound value itself.
	for _, argv := range [][]string{
		{"query", "--text", "--help", "-e", "SELECT ?, COUNT(*) FROM logs", run},
		{"query", "--text=--help", "-e", "SELECT ?, COUNT(*) FROM logs", run},
		{"query", "--text", "-h", "-e", "SELECT ?, COUNT(*) FROM logs", run},
	} {
		code, stdout, _ := runSubprocess(t, argv...)
		if code != 0 {
			t.Errorf("dtel-sql %v: exit = %d, want 0 (the value must bind, not trigger help)", argv, code)
		}
		want := `["` + argv[2] + `","3"]`
		if argv[1] == "--text=--help" {
			want = `["--help","3"]`
		}
		if !strings.Contains(stdout, want) {
			t.Errorf("dtel-sql %v: stdout = %q, want it to contain %q (the flag-like value bound verbatim)", argv, stdout, want)
		}
		if strings.Contains(stdout, "usage:") {
			t.Errorf("dtel-sql %v: help was intercepted as a value; stdout = %q", argv, stdout)
		}
	}

	// Help in flag position AFTER the RUN operand keeps the ordinary
	// placement error (exit 2), and real usage errors keep stderr+2.
	code, _, stderr := runSubprocess(t, "query", "-e", "SELECT row_order FROM logs", run, "--help")
	if code != 2 || !strings.Contains(stderr, "appears after the RUN directory operand") {
		t.Errorf("help after RUN: exit = %d, stderr = %q, want 2 with the placement error", code, stderr)
	}
	code, _, stderr = runSubprocess(t, "bogus")
	if code != 2 || !strings.Contains(stderr, "usage:") {
		t.Errorf("unknown command: exit = %d, stderr = %q, want 2 with usage on stderr", code, stderr)
	}
}

// ---------------------------------------------------------------------------
// R3 witness assertions as subprocesses
// ---------------------------------------------------------------------------

// TestPort37CLIWitnessAsserts runs the R3 witness queries through the
// built binary on the intact fixture: every witness passes (exit 0)
// with its pinned row count, the unrelated-trace control fails with
// exit 1 (phase binding), and an absent trace finds nothing.
func TestPort37CLIWitnessAsserts(t *testing.T) {
	oo := fixtureDir(t, "sealed-openobserve-outage")
	evSQL := portCLISQL(t, "openobserve/phase-logs-evidence.sql")
	srvSQL := portCLISQL(t, "openobserve/outage-server-witness.sql")
	brSQL := portCLISQL(t, "openobserve/outage-buildreport-witness.sql")
	linkSQL := portCLISQL(t, "openobserve/outage-audit-link-witness.sql")
	const outageServer = "7733093fb1b18d75"

	// Phase evidence: 5 logs for the outage trace.
	code, stdout, stderr := runSubprocess(t, "assert", "--require", "logs", "--nonempty",
		"--text", portCLIOutage, "-f", evSQL, oo)
	if code != 0 || !strings.Contains(stdout, `"rows":"5"`) {
		t.Errorf("phase evidence: exit = %d, stdout = %q, stderr = %q; want 0 with rows 5", code, stdout, stderr)
	}
	// The three witnesses pass on the intact fixture.
	code, stdout, _ = runSubprocess(t, "assert", "--require", "spans", "--nonempty",
		"--text", portCLIOutage, "--text", outageServer, "-f", srvSQL, oo)
	if code != 0 || !strings.Contains(stdout, `"rows":"1"`) {
		t.Errorf("server witness: exit = %d, stdout = %q; want 0 with rows 1", code, stdout)
	}
	code, stdout, _ = runSubprocess(t, "assert", "--require", "spans", "--nonempty",
		"--text", portCLIOutage, "-f", brSQL, oo)
	if code != 0 || !strings.Contains(stdout, `"rows":"1"`) {
		t.Errorf("buildreport witness: exit = %d, stdout = %q; want 0 with rows 1", code, stdout)
	}
	code, stdout, _ = runSubprocess(t, "assert", "--require", "logs", "--require", "spans", "--nonempty",
		"--text", portCLIOutage, "-f", linkSQL, oo)
	if code != 0 || !strings.Contains(stdout, `"rows":"1"`) {
		t.Errorf("audit-link witness: exit = %d, stdout = %q; want 0 with rows 1", code, stdout)
	}

	// The unrelated-trace control: the healthy trace has an otherwise
	// matching operation (a call audit-service span, UNSET) but no
	// error link - the witness fails with exit 1 (a well-formed
	// request lacking its witness is a MISMATCH, not an error).
	code, stdout, _ = runSubprocess(t, "assert", "--require", "logs", "--require", "spans", "--nonempty",
		"--text", portCLIHealthy, "-f", linkSQL, oo)
	if code != 1 || !strings.Contains(stdout, `"passed":false`) {
		t.Errorf("audit-link witness on the healthy trace: exit = %d, stdout = %q; want 1 (phase binding)", code, stdout)
	}
	code, _, _ = runSubprocess(t, "assert", "--require", "spans", "--nonempty",
		"--text", portCLIHealthy, "-f", brSQL, oo)
	if code != 1 {
		t.Errorf("buildreport witness on the healthy trace: exit = %d, want 1 (healthy BuildReport is OK)", code)
	}
	// An absent (well-formed) trace ID finds nothing: exit 1 at the
	// CLI level; the harness maps it to exit 2 via phase evidence.
	code, _, _ = runSubprocess(t, "assert", "--require", "logs", "--nonempty",
		"--text", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "-f", evSQL, oo)
	if code != 1 {
		t.Errorf("phase evidence for an absent trace: exit = %d, want 1 at the CLI level", code)
	}
}

// TestPort37CLIWitnessControls runs the R3 controls as subprocesses on
// private re-imported copies: the review's blocker scenario (remove
// the outage SERVER span - the negatives and the unscoped all-links
// check still pass, only the witness fails) and the detached audit
// log while other errors remain.
func TestPort37CLIWitnessControls(t *testing.T) {
	srvSQL := portCLISQL(t, "openobserve/outage-server-witness.sql")
	linkSQL := portCLISQL(t, "openobserve/outage-audit-link-witness.sql")
	linksSQL := portCLISQL(t, "openobserve/error-log-links.sql")
	negSQL := portCLISQL(t, "openobserve/cross-service-edge.sql")
	statusSQL := portCLISQL(t, "openobserve/outage-server-status.sql")
	const outageServer = "7733093fb1b18d75"

	t.Run("remove-outage-server-span", func(t *testing.T) {
		dir := portCLIMutate(t, portCLIOOExcerpt, func(row map[string]any) bool {
			return !(row["signal"] == "span" && row["span_id"] == outageServer)
		})
		// The witness fails with exit 1...
		code, _, _ := runSubprocess(t, "assert", "--require", "spans", "--nonempty",
			"--text", portCLIOutage, "--text", outageServer, "-f", srvSQL, dir)
		if code != 1 {
			t.Errorf("server witness after removing the outage server: exit = %d, want 1 (the witness must catch the blocker scenario)", code)
		}
		// ...while the negatives still pass vacuously (exit 0) and the
		// unscoped all-links check still passes (exit 0, 2 rows) --
		// exactly the review's CI-gate blocker, now caught.
		code, _, _ = runSubprocess(t, "assert", "--require", "spans", "--empty",
			"--text", portCLIOutage, "-f", statusSQL, dir)
		if code != 0 {
			t.Errorf("outage-server-status after removing the server: exit = %d, want 0 (vacuous)", code)
		}
		code, _, _ = runSubprocess(t, "assert", "--require", "spans", "--empty",
			"--text", portCLIOutage, "-f", negSQL, dir)
		if code != 0 {
			t.Errorf("cross-service-edge after removing the server: exit = %d, want 0 (vacuous)", code)
		}
		code, stdout, _ := runSubprocess(t, "assert", "--require", "logs", "--require", "spans", "--nonempty",
			"-f", linksSQL, dir)
		if code != 0 || !strings.Contains(stdout, `"rows":"2"`) {
			t.Errorf("error-log-links after removing the server: exit = %d, stdout = %q; want 0 with rows 2 (the unscoped check still passes)", code, stdout)
		}
	})

	t.Run("detach-audit-log-other-errors-remain", func(t *testing.T) {
		dir := portCLIMutate(t, portCLIOOExcerpt, func(row map[string]any) bool {
			if row["signal"] == "log" && row["span_id"] == "0c6673520f09c0ee" {
				return false
			}
			return true
		})
		// The scoped witness fails with exit 1...
		code, _, _ := runSubprocess(t, "assert", "--require", "logs", "--require", "spans", "--nonempty",
			"--text", portCLIOutage, "-f", linkSQL, dir)
		if code != 1 {
			t.Errorf("audit-link witness after detaching the audit log: exit = %d, want 1", code)
		}
		// ...while the unscoped all-links check still passes (3 rows).
		code, stdout, _ := runSubprocess(t, "assert", "--require", "logs", "--require", "spans", "--nonempty",
			"-f", linksSQL, dir)
		if code != 0 || !strings.Contains(stdout, `"rows":"3"`) {
			t.Errorf("error-log-links after detaching one log: exit = %d, stdout = %q; want 0 with rows 3", code, stdout)
		}
	})
}

// ---------------------------------------------------------------------------
// check.sh end to end (ISSUE 17)
// ---------------------------------------------------------------------------

// checkShPath returns the absolute path of testdata/ci-parity/check.sh.
func checkShPath(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("..", "testdata", "ci-parity", "check.sh"))
	if err != nil {
		t.Fatalf("check.sh: %v", err)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("check.sh: %v", err)
	}
	return abs
}

// runCheckSh runs check.sh via bash with the given extra environment
// and arguments, from the given working directory (empty = inherit).
func runCheckSh(t *testing.T, dir string, env []string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	argv := append([]string{checkShPath(t)}, args...)
	cmd := exec.Command("bash", argv...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err := cmd.Run()
	code = 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("running check.sh: %v", err)
	}
	return code, out.String(), errBuf.String()
}

// TestPort37CheckSh runs the check.sh entry point end to end: the
// intact fixtures pass with named results and a final status; the
// failure modes map to the documented exit codes.
func TestPort37CheckSh(t *testing.T) {
	bin := cliHarnessBinary(t)
	dtelEnv := []string{"DTEL_SQL=" + bin}

	t.Run("intact-fixtures-pass", func(t *testing.T) {
		code, stdout, stderr := runCheckSh(t, "", dtelEnv)
		if code != 0 {
			t.Fatalf("check.sh on the intact fixtures: exit = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
		}
		for _, want := range []string{
			"ok       petclinic/failed-pet-write rows=1",
			"ok       petclinic/registration-parent rows=1",
			"ok       petclinic/two-hop",
			"ok       phase-evidence/outage rows=5",
			"ok       witness/outage-server rows=1",
			"ok       witness/outage-buildreport rows=1",
			"ok       witness/outage-audit-link rows=1",
			"ok       negative/cross-service-edge rows=0",
			"ok       negative/outage-server-status rows=0",
			"ok       control/reporting-to-audit(healthy) rows=1",
			"diag     diagnostic/error-log-links rows=4",
			"final: PASS (exit 0)",
		} {
			if !strings.Contains(stdout, want) {
				t.Errorf("check.sh output missing %q; got:\n%s", want, stdout)
			}
		}
		// No row bodies in the public log: no log body text appears.
		if strings.Contains(stdout, "Dependency dotnet_demo-audit-service unreachable") {
			t.Errorf("check.sh leaked a row body into the public log")
		}
	})

	t.Run("from-another-cwd", func(t *testing.T) {
		code, stdout, _ := runCheckSh(t, t.TempDir(), dtelEnv)
		if code != 0 || !strings.Contains(stdout, "final: PASS") {
			t.Errorf("check.sh from another cwd: exit = %d, want 0 with final PASS; got:\n%s", code, stdout)
		}
	})

	t.Run("path-with-spaces", func(t *testing.T) {
		// Copy the shipped inputs into a path with spaces; the script
		// resolves everything relative to itself.
		root := filepath.Join(t.TempDir(), "space dir")
		td := filepath.Join(root, "testdata")
		if err := os.MkdirAll(td, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"ci-parity", "sealed-petclinic-registration", "sealed-openobserve-outage"} {
			src := filepath.Join("..", "testdata", name)
			dst := filepath.Join(td, name)
			cmd := exec.Command("cp", "-r", src, dst)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("cp -r %s: %v\n%s", src, err, out)
			}
		}
		script := filepath.Join(td, "ci-parity", "check.sh")
		cmd := exec.Command("bash", script)
		cmd.Env = append(os.Environ(), "DTEL_SQL="+bin)
		var out, errBuf bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &errBuf
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatalf("run: %v", err)
		}
		if code != 0 || !strings.Contains(out.String(), "final: PASS") {
			t.Errorf("check.sh from a path with spaces: exit = %d, want 0; got:\n%s\n%s", code, out.String(), errBuf.String())
		}
	})

	t.Run("missing-tools", func(t *testing.T) {
		code, _, stderr := runCheckSh(t, "", []string{"DTEL_SQL="})
		if code != 2 || !strings.Contains(stderr, "DTEL_SQL is not set") {
			t.Errorf("unset DTEL_SQL: exit = %d, stderr = %q, want 2", code, stderr)
		}
		code, _, stderr = runCheckSh(t, "", []string{"DTEL_SQL=/nonexistent/dtel-sql"})
		if code != 2 || !strings.Contains(stderr, "not an executable file") {
			t.Errorf("bad DTEL_SQL: exit = %d, stderr = %q, want 2", code, stderr)
		}
		code, _, stderr = runCheckSh(t, "", []string{"DTEL_SQL=" + bin, "JQ=/nonexistent-jq"})
		if code != 2 || !strings.Contains(stderr, "jq not found") {
			t.Errorf("missing jq: exit = %d, stderr = %q, want 2", code, stderr)
		}
	})

	t.Run("malformed-case-id", func(t *testing.T) {
		cases := filepath.Join(t.TempDir(), "bad.conf")
		if err := os.WriteFile(cases, []byte("healthy 9b2412039cb74fc062bda1c52504959f\noutage XYZ\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		code, _, stderr := runCheckSh(t, "", dtelEnv, "--cases", cases)
		if code != 2 || !strings.Contains(stderr, "malformed trace ID") {
			t.Errorf("malformed case ID: exit = %d, stderr = %q, want 2 (malformed binding is unusable input)", code, stderr)
		}
	})

	t.Run("wrong-phase-id", func(t *testing.T) {
		// A well-formed but absent trace ID: the phase-evidence check
		// maps it to exit 2 (missing phase = unusable input), not 1.
		cases := filepath.Join(t.TempDir(), "wrong.conf")
		content := "healthy 9b2412039cb74fc062bda1c52504959f\noutage aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa aaaaaaaaaaaaaaaa\n"
		if err := os.WriteFile(cases, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		code, stdout, _ := runCheckSh(t, "", dtelEnv, "--cases", cases)
		if code != 2 || !strings.Contains(stdout, "missing phase is unusable input") {
			t.Errorf("wrong phase ID: exit = %d, want 2 with the missing-phase reason; got:\n%s", code, stdout)
		}
	})

	t.Run("broken-edge", func(t *testing.T) {
		// The second author's exercise (doc/20): a dangling parent
		// link. Both individual asserts still pass; only the two-hop
		// harness fails - exit 1 with the bounded compared keys.
		dir := portCLIMutate(t, portCLIPCExcerpt, func(row map[string]any) bool {
			if row["signal"] == "span" && row["span_id"] == "6e4b73f0670e31c7" {
				row["parent_id"] = "ffffffffffffffff"
			}
			return true
		})
		code, stdout, _ := runCheckSh(t, "", dtelEnv, "--pc-run", dir)
		if code != 1 {
			t.Errorf("broken edge: exit = %d, want 1 (mismatch)", code)
		}
		for _, want := range []string{"MISMATCH petclinic/two-hop", "writes keys", "ffffffffffffffff", "final: MISMATCH (exit 1)"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("broken edge: output missing %q; got:\n%s", want, stdout)
			}
		}
	})

	t.Run("witness-control-no-outage-server", func(t *testing.T) {
		// The R3 blocker scenario through the entry point: the
		// witness mismatch drives the final exit 1 while the
		// negatives still pass vacuously.
		dir := portCLIMutate(t, portCLIOOExcerpt, func(row map[string]any) bool {
			return !(row["signal"] == "span" && row["span_id"] == "7733093fb1b18d75")
		})
		code, stdout, _ := runCheckSh(t, "", dtelEnv, "--oo-run", dir)
		if code != 1 || !strings.Contains(stdout, "MISMATCH witness/outage-server") {
			t.Errorf("no outage server: exit = %d, want 1 with the witness mismatch; got:\n%s", code, stdout)
		}
		if !strings.Contains(stdout, "ok       negative/outage-server-status rows=0") {
			t.Errorf("no outage server: the negative should still pass vacuously; got:\n%s", stdout)
		}
	})

	t.Run("partial-output-is-not-evidence", func(t *testing.T) {
		// A fake DTEL_SQL that emits a header and a row, then dies:
		// the query status check must refuse the partial output.
		fake := filepath.Join(t.TempDir(), "fake-dtel-sql")
		script := "#!/usr/bin/env bash\n" +
			"if [ \"$1\" = query ]; then\n" +
			"  echo '{\"columns\":[\"trace_id\"],\"types\":[\"TEXT\"]}'\n" +
			"  echo '[\"partial\"]'\n" +
			"  echo 'fake: simulated late failure' >&2\n" +
			"  exit 2\n" +
			"fi\n" +
			"exec " + bin + " \"$@\"\n"
		if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		code, stdout, _ := runCheckSh(t, "", []string{"DTEL_SQL=" + fake})
		if code != 2 {
			t.Errorf("partial output: exit = %d, want 2", code)
		}
		if !strings.Contains(stdout, "partial output is not evidence") || !strings.Contains(stdout, "final: ERROR (exit 2)") {
			t.Errorf("partial output: output missing the refusal; got:\n%s", stdout)
		}
	})

	t.Run("metadata-error-maps-to-2", func(t *testing.T) {
		// A fake query emitting the wrong metadata line: two-hop.jq
		// exits 5 and check.sh maps it to 2 WITH the original reason.
		fake := filepath.Join(t.TempDir(), "fake2")
		script := "#!/usr/bin/env bash\n" +
			"if [ \"$1\" = query ]; then\n" +
			"  echo '{\"columns\":[\"wrong\"],\"types\":[\"TEXT\"]}'\n" +
			"  exit 0\n" +
			"fi\n" +
			"exec " + bin + " \"$@\"\n"
		if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		code, stdout, _ := runCheckSh(t, "", []string{"DTEL_SQL=" + fake})
		if code != 2 {
			t.Errorf("metadata error: exit = %d, want 2", code)
		}
		if !strings.Contains(stdout, "jq exit 5 -> 2") || !strings.Contains(stdout, "metadata line shape mismatch") {
			t.Errorf("metadata error: output missing the mapped reason; got:\n%s", stdout)
		}
	})

	t.Run("list-and-help", func(t *testing.T) {
		code, stdout, _ := runCheckSh(t, "", dtelEnv, "--list")
		if code != 0 {
			t.Errorf("--list: exit = %d, want 0", code)
		}
		for _, want := range []string{"petclinic/failed-pet-write", "witness/outage-server", "bind order", "error-log-links", "scoped R3 companion"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("--list output missing %q; got:\n%s", want, stdout)
			}
		}
		for _, flag := range []string{"--help", "-h"} {
			code, stdout, stderr := runCheckSh(t, "", dtelEnv, flag)
			if code != 0 || !strings.Contains(stdout, "usage: check.sh") || stderr != "" {
				t.Errorf("check.sh %s: exit = %d, stdout = %q, stderr = %q; want 0 with usage on stdout", flag, code, stdout, stderr)
			}
		}
	})

	t.Run("live-mode", func(t *testing.T) {
		// A private copy of the outage fixture plus a synthetic
		// requests.ndjson: the phase IDs come from the request file,
		// never from the fixture case file.
		dir := portCLICopyFixture(t, "sealed-openobserve-outage")
		req := filepath.Join(dir, "requests.ndjson")
		content := `{"phase":"outage","trace_id":"a8d4ef0127ffd8228c3b90bb2a2a63a9","span_id":"7733093fb1b18d75"}` + "\n"
		if err := os.WriteFile(req, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		code, stdout, _ := runCheckSh(t, "", dtelEnv, "--live", dir, "--phase", "outage")
		if code != 0 || !strings.Contains(stdout, "from requests.ndjson") || !strings.Contains(stdout, "final: PASS") {
			t.Errorf("live mode: exit = %d, want 0 with the derived IDs; got:\n%s", code, stdout)
		}
		// Duplicate phase requests: explicit error, exit 2.
		if err := os.WriteFile(req, []byte(content+content), 0o644); err != nil {
			t.Fatal(err)
		}
		code, _, stderr := runCheckSh(t, "", dtelEnv, "--live", dir, "--phase", "outage")
		if code != 2 || !strings.Contains(stderr, "expected exactly one") {
			t.Errorf("live duplicate: exit = %d, stderr = %q, want 2 with the exactly-one reason", code, stderr)
		}
		// No requests.ndjson: a live run never defaults to fixture IDs.
		if err := os.Remove(req); err != nil {
			t.Fatal(err)
		}
		code, _, stderr = runCheckSh(t, "", dtelEnv, "--live", dir, "--phase", "outage")
		if code != 2 || !strings.Contains(stderr, "never defaulted") {
			t.Errorf("live without requests.ndjson: exit = %d, stderr = %q, want 2", code, stderr)
		}
	})
}
