package sqlcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// Card 31 (doc/15-sql-cli-proposal.md) tests. Unit tests call the
// run(ctx, argv, stdin, stdout, stderr) adapter in process; the exit
// matrix also runs as a SUBPROCESS against the built binary
// (subprocess_test.go), because the proposal requires every output
// and exit status to be verified as a subprocess on the runner.

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// fixtureDir returns the absolute path of a bundled testdata fixture.
func fixtureDir(tb testing.TB, name string) string {
	tb.Helper()
	p := filepath.Join("..", "testdata", name)
	abs, err := filepath.Abs(p)
	if err != nil {
		tb.Fatalf("fixture %s: %v", name, err)
	}
	if _, err := os.Stat(abs); err != nil {
		tb.Fatalf("fixture %s: %v", name, err)
	}
	return abs
}

// scratchFiles maps a dtel signal name to its data file name.
var scratchFiles = map[string]string{
	"log":    "logs.ndjson.zst",
	"span":   "spans.ndjson.zst",
	"metric": "metrics.ndjson.zst",
}

// zstdCompress compresses content into one zstd frame.
func zstdCompress(tb testing.TB, content string) []byte {
	tb.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		tb.Fatalf("zstd writer: %v", err)
	}
	if _, err := zw.Write([]byte(content)); err != nil {
		tb.Fatalf("zstd write: %v", err)
	}
	if err := zw.Close(); err != nil {
		tb.Fatalf("zstd close: %v", err)
	}
	return buf.Bytes()
}

// writeScratchRun builds a sealed run directory in a temp dir: one
// zstd-compressed data file per entry of signals, and a manifest
// listing exactly the signals in listed. A signal can therefore be
// present-but-unlisted (stale file) or listed-but-missing (damaged
// run), which the card 23 membership and file-presence rules treat
// differently.
func writeScratchRun(tb testing.TB, signals map[string]string, listed []string) string {
	tb.Helper()
	dir := tb.TempDir()
	sizes := map[string]int64{}
	for sig, content := range signals {
		name, ok := scratchFiles[sig]
		if !ok {
			tb.Fatalf("writeScratchRun: unknown signal %q", sig)
		}
		data := zstdCompress(tb, content)
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			tb.Fatalf("writeScratchRun: %v", err)
		}
		sizes[sig] = int64(len(data))
	}
	manifest := map[string]any{}
	for _, sig := range listed {
		manifest[sig] = map[string]any{"bytes": sizes[sig], "index_sha256": ""}
	}
	mb, err := json.Marshal(manifest)
	if err != nil {
		tb.Fatalf("writeScratchRun manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), mb, 0o644); err != nil {
		tb.Fatalf("writeScratchRun: %v", err)
	}
	return dir
}

// omitField marks a report field to be omitted entirely (an ABSENT
// count must be an error, never zero).
type omitField struct{}

// omit is the sentinel value for writeReport overrides.
var omit = omitField{}

// writeReport writes a report.json with a valid base document plus
// the given overrides; the omit sentinel deletes a field.
func writeReport(tb testing.TB, dir string, overrides map[string]any) {
	tb.Helper()
	base := map[string]any{
		"version":           1,
		"id":                "scratchrun",
		"directory":         dir,
		"started":           "2026-12-29T00:00:00Z",
		"finished":          "2026-12-29T00:00:01Z",
		"duration_ms":       1,
		"exit_code":         nil,
		"capture":           "complete",
		"logs":              0,
		"spans":             0,
		"metrics":           0,
		"rejected_requests": 0,
	}
	for k, v := range overrides {
		if _, ok := v.(omitField); ok {
			delete(base, k)
			continue
		}
		base[k] = v
	}
	b, err := json.Marshal(base)
	if err != nil {
		tb.Fatalf("writeReport: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "report.json"), b, 0o644); err != nil {
		tb.Fatalf("writeReport: %v", err)
	}
}

// writeRawReport writes arbitrary report.json content (for malformed
// evidence tests).
func writeRawReport(tb testing.TB, dir, content string) {
	tb.Helper()
	if err := os.WriteFile(filepath.Join(dir, "report.json"), []byte(content), 0o644); err != nil {
		tb.Fatalf("writeRawReport: %v", err)
	}
}

// Envelope-valid line builders. ts must be a canonical decimal int64
// string; extra carries additional fields as `,"k":v` fragments.
func logLine(ts, extra string) string {
	return `{"v":1,"signal":"log","ts":"` + ts + `","res":{},"attr":{}` + extra + "}\n"
}

func spanLine(ts, extra string) string {
	return `{"v":1,"signal":"span","ts":"` + ts + `","res":{},"attr":{},` +
		`"trace_id":"abcdef0123456789abcdef0123456789","span_id":"1234567890abcdef",` +
		`"name":"n","kind":"INTERNAL","status":"OK"` + extra + "}\n"
}

func metricLine(ts, extra string) string {
	return `{"v":1,"signal":"metric","ts":"` + ts + `","res":{},"attr":{},` +
		`"name":"m","kind":"gauge","unit":"1"` + extra + "}\n"
}

// runCLI invokes the adapter in process with empty stdin.
func runCLI(tb testing.TB, argv ...string) (code int, stdout, stderr string) {
	tb.Helper()
	return runCLIStdin(tb, "", argv...)
}

// runCLIStdin invokes the adapter in process with the given stdin.
func runCLIStdin(tb testing.TB, stdin string, argv ...string) (code int, stdout, stderr string) {
	tb.Helper()
	var outBuf, errBuf bytes.Buffer
	code = run(context.Background(), argv, strings.NewReader(stdin), &outBuf, &errBuf)
	return code, outBuf.String(), errBuf.String()
}

// errWriter always fails.
type errWriter struct{ err error }

func (w errWriter) Write(p []byte) (int, error) { return 0, w.err }

// failAfterWriter fails once more than n bytes would have been
// written, so mid-stream write failures are exercised through the
// 64 KiB line buffer.
type failAfterWriter struct {
	n   int
	err error
	w   int
}

func (w *failAfterWriter) Write(p []byte) (int, error) {
	if w.w+len(p) > w.n {
		return 0, w.err
	}
	w.w += len(p)
	return len(p), nil
}

// ---------------------------------------------------------------------------
// Subprocess helper (shared with subprocess_test.go)
// ---------------------------------------------------------------------------

var (
	binOnce sync.Once
	binPath string
	binDir  string
	binErr  error
)

// cliBinary builds the combined dtel root once per test package run.
//
// Card 35 (R11): the temp directory gets PACKAGE lifetime. It is
// created lazily on first use and recorded IMMEDIATELY (before the
// build, so TestMain can remove it even when the build fails), and
// TestMain removes exactly that directory after m.Run and before
// os.Exit. Cleanup attached to the first subtest would delete the
// shared binary too early, and the old sync.Once + MkdirTemp without
// cleanup leaked one binary per package run (the review found 75
// leaked binaries, ~1.4 GB, on the tmpfs).
//
// The helper builds a NORMAL child (plain "go build", no -race) even
// when the package tests run under -race: the subprocess tests then
// exercise the production build's wiring (main's signal handling,
// os.Exit), while the IN-PROCESS tests carry the race-detector
// coverage of the same code paths. The two coverages are deliberately
// distinct.
func cliBinary(tb testing.TB) string {
	tb.Helper()
	binOnce.Do(func() {
		dir, err := os.MkdirTemp("", "dtel-sql-bin")
		if err != nil {
			binErr = err
			return
		}
		binDir = dir // record immediately, before the build
		binPath = filepath.Join(dir, "dtel-combined")
		rootDir, err := filepath.Abs(filepath.Join("..", "..", ".."))
		if err != nil {
			binErr = err
			return
		}
		goBin := filepath.Join(runtime.GOROOT(), "bin", "go")
		cmd := exec.Command(goBin, "build", "-o", binPath, ".")
		cmd.Dir = rootDir
		cmd.Env = append(os.Environ(), "GOMAXPROCS=2")
		out, err := cmd.CombinedOutput()
		if err != nil {
			binErr = fmt.Errorf("go build combined root: %v: %s", err, out)
		}
	})
	if binErr != nil {
		tb.Fatalf("building combined dtel binary: %v", binErr)
	}
	return binPath
}

// combinedCommand prefixes SQL arguments for a directly executed combined
// root. No shell is inserted into signal, pipe, or working-directory tests.
func combinedCommand(binPath string, argv ...string) *exec.Cmd {
	args := make([]string, 1, len(argv)+1)
	args[0] = "sql"
	args = append(args, argv...)
	return exec.Command(binPath, args...)
}

func cliCommand(tb testing.TB, argv ...string) *exec.Cmd {
	tb.Helper()
	return combinedCommand(cliBinary(tb), argv...)
}

// cliHarnessBinary returns a quoted wrapper for check.sh, which treats
// DTEL_SQL as one executable path and cannot accept "BIN sql" as a value.
// The wrapper directory deliberately contains a space to exercise quoting.
func cliHarnessBinary(tb testing.TB) string {
	tb.Helper()
	dir := filepath.Join(tb.TempDir(), "wrapper dir")
	if err := os.Mkdir(dir, 0o700); err != nil {
		tb.Fatalf("creating SQL wrapper directory: %v", err)
	}
	wrapper := filepath.Join(dir, "dtel-sql")
	if err := writeSQLWrapper(wrapper, cliBinary(tb)); err != nil {
		tb.Fatalf("writing SQL wrapper: %v", err)
	}
	return wrapper
}

func writeSQLWrapper(path, binPath string) error {
	quoted := "'" + strings.ReplaceAll(binPath, "'", "'\"'\"'") + "'"
	content := "#!/bin/sh\nexec " + quoted + " sql \"$@\"\n"
	return os.WriteFile(path, []byte(content), 0o700)
}

// TestMain gives the cliBinary temp directory package lifetime (card
// 35, R11): after m.Run and before os.Exit it removes ONLY the
// directory this package created - including when the build failed
// (binDir is recorded before the build attempt) - so repeated package
// runs leave no dtel-sql-bin* leftovers on the tmpfs.
func TestMain(m *testing.M) {
	code := m.Run()
	if binDir != "" {
		os.RemoveAll(binDir)
	}
	os.Exit(code)
}

// runSubprocess runs the built binary and returns its exit code and
// captured streams.
func runSubprocess(tb testing.TB, argv ...string) (code int, stdout, stderr string) {
	tb.Helper()
	cmd := cliCommand(tb, argv...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err == nil {
		return 0, outBuf.String(), errBuf.String()
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), outBuf.String(), errBuf.String()
	}
	tb.Fatalf("running dtel-sql %v: %v", argv, err)
	return -1, "", ""
}

// ---------------------------------------------------------------------------
// query command: golden NDJSON and the encoding rules (doc/15 delivery 1)
// ---------------------------------------------------------------------------

// TestQueryGoldenNDJSON is the proposal's headline example, byte for
// byte: metadata line, then one array per row in column order, with
// BIGINT as decimal strings.
func TestQueryGoldenNDJSON(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	code, stdout, stderr := runCLI(t, "query",
		"-e", "SELECT row_order, sev FROM logs ORDER BY row_order", dir)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr)
	}
	want := "{\"columns\":[\"row_order\",\"sev\"],\"types\":[\"BIGINT\",\"TEXT\"]}\n" +
		"[\"1\",\"ERROR\"]\n" +
		"[\"2\",\"INFO\"]\n" +
		"[\"3\",\"ERROR\"]\n"
	if stdout != want {
		t.Errorf("stdout mismatch\n got: %q\nwant: %q", stdout, want)
	}
	if stderr != "" {
		t.Errorf("stderr not empty: %q", stderr)
	}
}

// TestQueryDuplicateLabels proves duplicate column labels survive
// (JOIN prep, doc/15): the metadata line keeps both positions and
// each row array carries both values.
func TestQueryDuplicateLabels(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	code, stdout, _ := runCLI(t, "query",
		"-e", "SELECT row_order, row_order FROM logs ORDER BY row_order LIMIT 2", dir)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	want := "{\"columns\":[\"row_order\",\"row_order\"],\"types\":[\"BIGINT\",\"BIGINT\"]}\n" +
		"[\"1\",\"1\"]\n[\"2\",\"2\"]\n"
	if stdout != want {
		t.Errorf("stdout mismatch\n got: %q\nwant: %q", stdout, want)
	}
}

// TestQueryEscapingTabsMultiline proves control characters are
// escaped so every value stays on ONE physical line: a body and an
// attr object carrying a tab, a newline, a quote, a backslash and a
// NUL-grade control character. The driver's JSON TEXT fields are
// emitted as strings, never re-parsed.
func TestQueryEscapingTabsMultiline(t *testing.T) {
	// The NDJSON source carries JSON escapes; the decoded body string
	// holds the real characters (newline, tab, quote, backslash).
	line := `{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{"k":"v\n2"},"sev":"ERROR","body":"line1\nline2\t\"q\"\\endA"}` + "\n"
	dir := writeScratchRun(t, map[string]string{"log": line}, []string{"log"})
	code, stdout, stderr := runCLI(t, "query",
		"-e", "SELECT body, attr FROM logs", dir)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr)
	}
	lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 physical lines (header + 1 row), got %d: %q", len(lines), stdout)
	}
	// Decode the row line independently and compare against the
	// hand-computed TEXT values: body is the re-marshaled JSON text of
	// the decoded string (real newline/tab re-escaped by the driver),
	// attr the re-marshaled object.
	var row []any
	if err := json.Unmarshal([]byte(lines[1]), &row); err != nil {
		t.Fatalf("row line is not valid JSON: %v", err)
	}
	wantBody := `"line1\nline2\t\"q\"\\endA"` // JSON text with escapes, incl. surrounding quotes
	wantAttr := `{"k":"v\n2"}`
	if row[0] != wantBody {
		t.Errorf("body = %q, want %q", row[0], wantBody)
	}
	if row[1] != wantAttr {
		t.Errorf("attr = %q, want %q", row[1], wantAttr)
	}
	// The raw output must not contain a raw tab or a raw control
	// character inside the row line.
	if strings.ContainsRune(lines[1], '\t') {
		t.Errorf("row line contains a raw tab: %q", lines[1])
	}
	for _, r := range lines[1] {
		if r < 0x20 {
			t.Errorf("row line contains raw control character %#x", r)
		}
	}
}

// TestQueryNullVsTextNull proves SQL NULL encodes as JSON null while
// the TEXT string "NULL" encodes as the string "NULL".
func TestQueryNullVsTextNull(t *testing.T) {
	content := logLine("1797076800000000001", `,"sev":"NULL"`) +
		logLine("1797076800000000002", `,"trace_id":"abcdef0123456789abcdef0123456789"`)
	dir := writeScratchRun(t, map[string]string{"log": content}, []string{"log"})
	code, stdout, _ := runCLI(t, "query",
		"-e", "SELECT sev, trace_id FROM logs ORDER BY row_order", dir)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	want := "{\"columns\":[\"sev\",\"trace_id\"],\"types\":[\"TEXT\",\"TEXT\"]}\n" +
		"[\"NULL\",null]\n" +
		"[null,\"abcdef0123456789abcdef0123456789\"]\n"
	if stdout != want {
		t.Errorf("stdout mismatch\n got: %q\nwant: %q", stdout, want)
	}
}

// TestQueryBigIntegers proves integers above 2^53 and nanosecond
// timestamps cross the JSON boundary as decimal strings with every
// digit intact.
func TestQueryBigIntegers(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	cases := []struct{ name, sql, want string }{
		{"val_int above 2^53", "SELECT val_int FROM metrics WHERE name = 'orders'", "[\"9007199254740993\"]\n"},
		{"attr_int above 2^53", "SELECT attr_int('attempt') FROM logs WHERE row_order = 1", "[\"9007199254740993\"]\n"},
		{"ts_ns nanoseconds", "SELECT ts_ns FROM logs WHERE row_order = 1", "[\"1797076800000000001\"]\n"},
		{"duration_ns", "SELECT duration_ns FROM spans WHERE row_order = 1", "[\"4900\"]\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runCLI(t, "query", "-e", tc.sql, dir)
			if code != 0 {
				t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr)
			}
			lines := strings.Split(strings.TrimRight(stdout, "\n"), "\n")
			if len(lines) != 2 || lines[1] != strings.TrimRight(tc.want, "\n") {
				t.Errorf("got %q, want header + %q", stdout, tc.want)
			}
			// The value must be a JSON string, not a number.
			var row []any
			if err := json.Unmarshal([]byte(lines[1]), &row); err != nil {
				t.Fatalf("row not JSON: %v", err)
			}
			if _, ok := row[0].(string); !ok {
				t.Errorf("value encoded as %T, want JSON string", row[0])
			}
		})
	}
}

// TestQueryDoubleBoolText proves DOUBLE encodes as a finite JSON
// number, BOOL as a boolean, and TEXT (including the non-finite
// double spelling "NaN", which the driver surfaces as val_text) as a
// string.
func TestQueryDoubleBoolText(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	code, stdout, stderr := runCLI(t, "query",
		"-e", "SELECT val_double, monotonic FROM metrics WHERE name = 'payments.total'", dir)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr)
	}
	if !strings.HasSuffix(stdout, "[42.5,true]\n") {
		t.Errorf("stdout = %q, want suffix [42.5,true]", stdout)
	}
	code, stdout, _ = runCLI(t, "query",
		"-e", "SELECT val_text, val_int, val_double FROM metrics WHERE name = 'conversion.ratio'", dir)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if !strings.HasSuffix(stdout, "[\"NaN\",null,null]\n") {
		t.Errorf("stdout = %q, want suffix [\"NaN\",null,null]", stdout)
	}
}

// TestQueryEmptyResultHeader proves an empty successful query still
// emits its metadata header and exits 0.
func TestQueryEmptyResultHeader(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	code, stdout, _ := runCLI(t, "query",
		"-e", "SELECT row_order, sev FROM logs WHERE sev = 'NOPE'", dir)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	want := "{\"columns\":[\"row_order\",\"sev\"],\"types\":[\"BIGINT\",\"TEXT\"]}\n"
	if stdout != want {
		t.Errorf("stdout = %q, want %q", stdout, want)
	}
}

// TestQueryLimitZeroLegal proves LIMIT 0 (literal and bound) stays
// legal in the query command: header only, exit 0.
func TestQueryLimitZeroLegal(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	for _, argv := range [][]string{
		{"query", "-e", "SELECT row_order FROM logs LIMIT 0", dir},
		{"query", "--int", "0", "-e", "SELECT row_order FROM logs LIMIT ?", dir},
	} {
		code, stdout, stderr := runCLI(t, argv...)
		if code != 0 {
			t.Errorf("%v: exit code = %d, want 0; stderr: %s", argv, code, stderr)
		}
		want := "{\"columns\":[\"row_order\"],\"types\":[\"BIGINT\"]}\n"
		if stdout != want {
			t.Errorf("%v: stdout = %q, want %q", argv, stdout, want)
		}
	}
}

// TestQuerySQLSources proves -e, -f FILE and -f - (stdin) all work.
func TestQuerySQLSources(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	sql := "SELECT row_order FROM logs WHERE sev = 'INFO'"
	wantRow := "[\"2\"]\n"

	code, stdout, _ := runCLI(t, "query", "-e", sql, dir)
	if code != 0 || !strings.HasSuffix(stdout, wantRow) {
		t.Errorf("-e: code %d stdout %q", code, stdout)
	}

	f := filepath.Join(t.TempDir(), "q.sql")
	if err := os.WriteFile(f, []byte(sql+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, stdout, _ = runCLI(t, "query", "-f", f, dir)
	if code != 0 || !strings.HasSuffix(stdout, wantRow) {
		t.Errorf("-f FILE: code %d stdout %q", code, stdout)
	}

	code, stdout, _ = runCLIStdin(t, sql, "query", "-f", "-", dir)
	if code != 0 || !strings.HasSuffix(stdout, wantRow) {
		t.Errorf("-f -: code %d stdout %q", code, stdout)
	}

	// A missing SQL file is a read error, exit 2.
	code, _, _ = runCLI(t, "query", "-f", filepath.Join(t.TempDir(), "nope.sql"), dir)
	if code != 2 {
		t.Errorf("missing -f file: exit code = %d, want 2", code)
	}
}

// ---------------------------------------------------------------------------
// Typed placeholder flags (doc/15 command contract)
// ---------------------------------------------------------------------------

// TestParseArgsTypedFlagOrder proves the typed flags preserve their
// order ACROSS flag types and parse strictly.
func TestParseArgsTypedFlagOrder(t *testing.T) {
	o, err := parseArgs([]string{"query",
		"--int", "1", "--text", "a", "--double", "2.5", "--bool", "true",
		"--null", "--int", "-3", "--text=x", "-e", "SELECT 1", "RUN"})
	if err != nil {
		t.Fatalf("parseArgs: %v", err)
	}
	want := []any{int64(1), "a", 2.5, true, nil, int64(-3), "x"}
	if len(o.bindArgs) != len(want) {
		t.Fatalf("bindArgs = %v, want %v", o.bindArgs, want)
	}
	for i, w := range want {
		if o.bindArgs[i] != w {
			t.Errorf("bindArgs[%d] = %#v, want %#v", i, o.bindArgs[i], w)
		}
	}
	if o.runDir != "RUN" || o.sqlText != "SELECT 1" {
		t.Errorf("runDir=%q sqlText=%q", o.runDir, o.sqlText)
	}
}

// TestTypedFlagBindingEndToEnd proves the bound values reach the
// driver with their types and in flag order.
func TestTypedFlagBindingEndToEnd(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	// Order across types: --text first, then --int. If the
	// implementation grouped args by flag type, sev would bind the
	// int and the query would return nothing.
	code, stdout, stderr := runCLI(t, "query", "--text", "ERROR", "--int", "1",
		"-e", "SELECT row_order FROM logs WHERE sev = ? AND row_order > ?", dir)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0; stderr: %s", code, stderr)
	}
	if !strings.HasSuffix(stdout, "[\"3\"]\n") {
		t.Errorf("stdout = %q, want suffix [\"3\"] (flag order across types)", stdout)
	}
	// DOUBLE and BOOL bindings.
	code, stdout, _ = runCLI(t, "query", "--double", "42.5",
		"-e", "SELECT row_order FROM metrics WHERE val_double = ?", dir)
	if code != 0 || !strings.HasSuffix(stdout, "[\"2\"]\n") {
		t.Errorf("double binding: code %d stdout %q", code, stdout)
	}
	code, stdout, _ = runCLI(t, "query", "--bool", "true",
		"-e", "SELECT row_order FROM metrics WHERE monotonic = ?", dir)
	if code != 0 || !strings.HasSuffix(stdout, "[\"2\"]\n") {
		t.Errorf("bool binding: code %d stdout %q", code, stdout)
	}
	// LIMIT ? uses --int.
	code, stdout, _ = runCLI(t, "query", "--int", "2",
		"-e", "SELECT row_order FROM logs ORDER BY row_order LIMIT ?", dir)
	if code != 0 || !strings.HasSuffix(stdout, "[\"1\"]\n[\"2\"]\n") {
		t.Errorf("LIMIT ? binding: code %d stdout %q", code, stdout)
	}
}

// TestNullBinding proves --null binds SQL NULL (and only --null
// does): ? IS NULL matches every row with --null and none with a
// text binding.
func TestNullBinding(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	code, stdout, _ := runCLI(t, "query", "--null",
		"-e", "SELECT row_order FROM logs WHERE ? IS NULL", dir)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if !strings.HasSuffix(stdout, "[\"1\"]\n[\"2\"]\n[\"3\"]\n") {
		t.Errorf("--null: stdout = %q, want all three rows", stdout)
	}
	code, stdout, _ = runCLI(t, "query", "--text", "x",
		"-e", "SELECT row_order FROM logs WHERE ? IS NULL", dir)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if strings.Contains(stdout, "[\"1\"]") {
		t.Errorf("--text x: stdout = %q, want no rows", stdout)
	}
}

// ---------------------------------------------------------------------------
// Usage errors (exit 2, no argument values echoed)
// ---------------------------------------------------------------------------

// TestUsageErrors is the usage-error battery. Every case must exit
// 2; the cases carrying a SENTINEL value must not echo it anywhere
// in stderr (doc/15: "Do not echo argument values in usage errors").
func TestUsageErrors(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	const sentinel = "SENTINELVALUE"
	cases := []struct {
		name        string
		argv        []string
		noEchoValue bool
	}{
		{"no args", nil, false},
		{"unknown command", []string{"frob", "-e", "SELECT 1", dir}, false},
		{"unknown flag", []string{"query", "--frob", "-e", "SELECT 1", dir}, false},
		{"missing RUN", []string{"query", "-e", "SELECT 1"}, false},
		{"two RUNs", []string{"query", "-e", "SELECT 1", dir, dir}, false},
		{"empty RUN", []string{"query", "-e", "SELECT 1", ""}, false},
		{"flag after operand", []string{"query", "-e", "SELECT 1", dir, "--int", "1"}, false},
		{"-f and -e", []string{"query", "-f", "x.sql", "-e", "SELECT 1", dir}, false},
		{"no SQL source", []string{"query", dir}, false},
		{"repeated -f", []string{"query", "-f", "a", "-f", "b", dir}, false},
		{"repeated -e", []string{"query", "-e", "a", "-e", "b", dir}, false},
		{"bad --int", []string{"query", "--int", sentinel, "-e", "SELECT 1", dir}, true},
		{"--int out of range", []string{"query", "--int", "9999999999999999999999", "-e", "SELECT 1", dir}, true},
		{"--int float spelling", []string{"query", "--int", "1.5", "-e", "SELECT 1", dir}, true},
		{"bad --double", []string{"query", "--double", sentinel, "-e", "SELECT 1", dir}, true},
		{"--double NaN", []string{"query", "--double", "NaN", "-e", "SELECT 1", dir}, true},
		{"--double Inf", []string{"query", "--double", "+Inf", "-e", "SELECT 1", dir}, true},
		{"--double overflow", []string{"query", "--double", "1e999", "-e", "SELECT 1", dir}, true},
		{"--double hex float", []string{"query", "--double", "0x1p3", "-e", "SELECT 1", dir}, true},
		{"--double underscore", []string{"query", "--double", "1_000", "-e", "SELECT 1", dir}, true},
		{"bad --bool", []string{"query", "--bool", sentinel, "-e", "SELECT 1", dir}, true},
		{"--bool 1", []string{"query", "--bool", "1", "-e", "SELECT 1", dir}, true},
		{"--null with value", []string{"query", "--null=false", "-e", "SELECT 1", dir}, false},
		{"--timeout zero", []string{"query", "--timeout", "0s", "-e", "SELECT 1", dir}, true},
		{"--timeout negative", []string{"query", "--timeout", "-5s", "-e", "SELECT 1", dir}, true},
		{"--timeout garbage", []string{"query", "--timeout", sentinel, "-e", "SELECT 1", dir}, true},
		{"--timeout repeated", []string{"query", "--timeout", "1s", "--timeout", "2s", "-e", "SELECT 1", dir}, false},
		{"assert without expectation", []string{"assert", "--require", "logs", "-e", "SELECT 1", dir}, false},
		{"assert without require", []string{"assert", "--empty", "-e", "SELECT 1", dir}, false},
		{"assert bad require", []string{"assert", "--empty", "--require", sentinel, "-e", "SELECT 1", dir}, true},
		{"assert both expectations", []string{"assert", "--empty", "--nonempty", "--require", "logs", "-e", "SELECT 1", dir}, false},
		{"--empty on query", []string{"query", "--empty", "-e", "SELECT 1", dir}, false},
		{"--require on query", []string{"query", "--require", "logs", "-e", "SELECT 1", dir}, false},
		{"--show on query", []string{"query", "--show", "1", "-e", "SELECT 1", dir}, false},
		{"--show negative", []string{"assert", "--empty", "--require", "logs", "--show", "-1", "-e", "SELECT 1", dir}, true},
		{"--show fractional", []string{"assert", "--empty", "--require", "logs", "--show", "1.5", "-e", "SELECT 1", dir}, true},
		{"--show repeated", []string{"assert", "--empty", "--require", "logs", "--show", "1", "--show", "2", "-e", "SELECT 1", dir}, false},
		{"flag missing value", []string{"query", "-e"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, stderr := runCLI(t, tc.argv...)
			if code != 2 {
				t.Errorf("exit code = %d, want 2 (stderr: %q)", code, stderr)
			}
			if tc.noEchoValue && strings.Contains(stderr, sentinel) {
				t.Errorf("stderr echoes the argument value: %q", stderr)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Query errors and output failures (exit 2)
// ---------------------------------------------------------------------------

// TestQueryErrors covers read, SQL and driver errors, all exit 2.
func TestQueryErrors(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	unsealed := t.TempDir() // no manifest.json
	cases := []struct {
		name string
		argv []string
	}{
		{"nonexistent dir", []string{"query", "-e", "SELECT row_order FROM logs", filepath.Join(t.TempDir(), "nope")}},
		{"unsealed dir", []string{"query", "-e", "SELECT row_order FROM logs", unsealed}},
		{"bad SQL", []string{"query", "-e", "SELECT FROM WHERE", dir}},
		{"multiple statements", []string{"query", "-e", "SELECT row_order FROM logs; SELECT row_order FROM logs", dir}},
		{"non-SELECT", []string{"query", "-e", "DELETE FROM logs", dir}},
		{"unknown table", []string{"query", "-e", "SELECT row_order FROM nope", dir}},
		{"arg count mismatch", []string{"query", "--int", "1", "-e", "SELECT row_order FROM logs WHERE row_order = ? AND sev = ?", dir}},
		{"no args for placeholders", []string{"query", "-e", "SELECT row_order FROM logs WHERE row_order = ?", dir}},
		{"LIMIT ? with text", []string{"query", "--text", "5", "-e", "SELECT row_order FROM logs LIMIT ?", dir}},
		{"JOIN rejected", []string{"query", "-e", "SELECT row_order FROM logs JOIN spans ON true", dir}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, _, _ := runCLI(t, tc.argv...)
			if code != 2 {
				t.Errorf("exit code = %d, want 2", code)
			}
		})
	}
}

// TestQueryFailingWriter proves output errors exit 2: an always
// failing writer (caught at flush) and a writer failing mid-stream
// on a result larger than the 64 KiB line buffer (caught at the row
// encode).
func TestQueryFailingWriter(t *testing.T) {
	dir := fixtureDir(t, "sealed-logs-spans-metrics")
	boom := errors.New("boom")

	// Always failing: small output, failure surfaces at flush.
	var errBuf bytes.Buffer
	code := run(context.Background(),
		[]string{"query", "-e", "SELECT row_order FROM logs", dir},
		strings.NewReader(""), errWriter{boom}, &errBuf)
	if code != 2 {
		t.Errorf("always-failing writer: exit code = %d, want 2", code)
	}

	// Mid-stream failure on a large result (multiframe fixture,
	// 1500 rows, well over 64 KiB of NDJSON).
	big := fixtureDir(t, "sealed-multiframe-logs")
	fw := &failAfterWriter{n: 100 * 1024, err: boom}
	errBuf.Reset()
	code = run(context.Background(),
		[]string{"query", "-e", "SELECT row_order, sev, body FROM logs", big},
		strings.NewReader(""), fw, &errBuf)
	if code != 2 {
		t.Errorf("mid-stream failing writer: exit code = %d, want 2 (stderr: %q)", code, errBuf.String())
	}
	if fw.w == 0 {
		t.Errorf("mid-stream writer never wrote anything; test does not exercise the stream path")
	}
}

// TestQueryLateErrorNotHidden proves a malformed LAST line fails the
// query with exit 2 even though earlier rows were already written
// (doc/15: never infer success from the first row). A streaming
// LIMIT 1 that never reads the bad line still succeeds - that
// laziness is the driver's documented policy, and it is exactly why
// the assert command's evidence pass exists (see assert tests).
func TestQueryLateErrorNotHidden(t *testing.T) {
	content := logLine("1797076800000000001", `,"sev":"ERROR"`) +
		"this is not json\n"
	dir := writeScratchRun(t, map[string]string{"log": content}, []string{"log"})

	// Full scan: the bad last line fails the query after row 1 was
	// already written.
	var outBuf, errBuf bytes.Buffer
	code := run(context.Background(),
		[]string{"query", "-e", "SELECT row_order FROM logs", dir},
		strings.NewReader(""), &outBuf, &errBuf)
	if code != 2 {
		t.Errorf("full scan: exit code = %d, want 2", code)
	}
	if !strings.Contains(outBuf.String(), "[\"1\"]") {
		t.Errorf("full scan: expected row 1 to have been streamed before the error, got %q", outBuf.String())
	}

	// Streaming LIMIT 1 never reads line 2: succeeds (driver policy
	// D19), which is why consumers must check the exit status and
	// why assert re-scans the evidence.
	code, stdout, _ := runCLI(t, "query", "-e", "SELECT row_order FROM logs LIMIT 1", dir)
	if code != 0 {
		t.Errorf("LIMIT 1: exit code = %d, want 0", code)
	}
	if !strings.HasSuffix(stdout, "[\"1\"]\n") {
		t.Errorf("LIMIT 1: stdout = %q", stdout)
	}
}
