package sqlcli

// Card 40 wave 3 (decision 18, phase 2), CLI level: the real-capture
// negative controls NC-1..NC-5 through the BUILT dtel-sql binary
// (doc/22-full-capture-port-spec.md section D.4, wave 3 of section G;
// doc/15 exit matrix: 0 pass / 1 expectation failed on intact
// evidence / 2 untrustworthy evidence). The driver-level proofs (both
// direct and prepared paths, the mutation and re-import verification,
// the independent raw-row recomputation) live in the root package
// (port_card40_controls_test.go); this file pins the CLI exit codes
// and the exact summary rows / query output on the intact runs and on
// the privately re-imported mutated runs.
//
// The mutation mechanism is the spec D.4 one, re-implemented here for
// this package: dtel slice RUN > original.ndjson, jq -c '<filter>' >
// mutated.ndjson, dtel --store PRIVATE write -f mutated.ndjson, with
// the new run directory captured from stderr and validated. Every
// expected post-mutation value is recomputed independently with jq
// over a fresh dtel slice of the RE-IMPORTED run (never from driver
// output); the intact expectations are the spec-pinned values
// cross-checked against the same jq recomputation. dtel and jq follow
// the portCLIRequireDtel / portCLIRequireJQ patterns (DTEL_BIN
// override; DTEL_SQL_PARITY_STRICT=1 fails instead of skipping).
//
// Results are drafted for doc/19 row 18 (the lead records them).

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// the slice | jq mutate | dtel write mechanism (CLI package variant)
// ---------------------------------------------------------------------------

// port40CLISlice runs dtel slice over a run directory and returns the
// private ndjson copy path.
func port40CLISlice(tb testing.TB, dtel, runDir string) string {
	tb.Helper()
	out := filepath.Join(tb.TempDir(), "slice.ndjson")
	f, err := os.Create(out)
	if err != nil {
		tb.Fatalf("create slice output: %v", err)
	}
	cmd := exec.Command(dtel, "slice", runDir)
	cmd.Stdout = f
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	closeErr := f.Close()
	if runErr != nil {
		tb.Fatalf("dtel slice %s: %v\n%s", runDir, runErr, errBuf.String())
	}
	if closeErr != nil {
		tb.Fatalf("close slice output: %v", closeErr)
	}
	return out
}

// port40CLIMutate applies one jq filter to the slice output, writes the
// mutated ndjson and verifies the filter changed EXACTLY want rows
// (canonical line walk; kind "modify" pairs differing lines, kind
// "drop" walks dropped lines). It returns the mutated file path and
// the changed original lines.
func port40CLIMutate(tb testing.TB, jq, filter, src, kind string, want int) (string, []string) {
	tb.Helper()
	mut := filepath.Join(tb.TempDir(), "mutated.ndjson")
	out, err := os.Create(mut)
	if err != nil {
		tb.Fatalf("create mutated output: %v", err)
	}
	cmd := exec.Command(jq, "-c", filter, src)
	cmd.Stdout = out
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	closeErr := out.Close()
	if runErr != nil {
		tb.Fatalf("jq -c %s: %v\n%s", filter, runErr, errBuf.String())
	}
	if closeErr != nil {
		tb.Fatalf("close mutated output: %v", closeErr)
	}
	canon := func(p string) []string {
		c := filepath.Join(tb.TempDir(), "canon.ndjson")
		port40CLIMutateApply(tb, jq, ".", p, c)
		data, err := os.ReadFile(c)
		if err != nil {
			tb.Fatalf("read canon: %v", err)
		}
		var lines []string
		for _, line := range bytes.Split(data, []byte("\n")) {
			if len(bytes.TrimSpace(line)) > 0 {
				lines = append(lines, string(line))
			}
		}
		return lines
	}
	orig, muted := canon(src), canon(mut)
	var changed []string
	switch kind {
	case "modify":
		if len(orig) != len(muted) {
			tb.Fatalf("modify mutation changed the line count: %d -> %d", len(orig), len(muted))
		}
		for i := range orig {
			if orig[i] != muted[i] {
				changed = append(changed, orig[i])
			}
		}
	case "drop":
		i, j := 0, 0
		for i < len(orig) && j < len(muted) {
			if orig[i] == muted[j] {
				i++
				j++
				continue
			}
			changed = append(changed, orig[i])
			i++
		}
		changed = append(changed, orig[i:]...)
		if j != len(muted) {
			tb.Fatalf("drop mutation: %d mutated lines unaccounted for", len(muted)-j)
		}
	default:
		tb.Fatalf("unknown mutate kind %q", kind)
	}
	if len(changed) != want {
		tb.Fatalf("mutation changed %d rows, want exactly %d", len(changed), want)
	}
	return mut, changed
}

// port40CLIMutateApply runs jq -c FILTER src > dst.
func port40CLIMutateApply(tb testing.TB, jq, filter, src, dst string) {
	tb.Helper()
	out, err := os.Create(dst)
	if err != nil {
		tb.Fatalf("create output: %v", err)
	}
	cmd := exec.Command(jq, "-c", filter, src)
	cmd.Stdout = out
	var errBuf bytes.Buffer
	cmd.Stderr = &errBuf
	runErr := cmd.Run()
	closeErr := out.Close()
	if runErr != nil {
		tb.Fatalf("jq -c %s: %v\n%s", filter, runErr, errBuf.String())
	}
	if closeErr != nil {
		tb.Fatalf("close output: %v", closeErr)
	}
}

// port40CLIImport re-imports a mutated ndjson with dtel write into a
// private store and returns the new sealed run directory, captured
// from stderr and validated (inside the store, sealed, report capture
// "complete" with a null exit_code).
func port40CLIImport(tb testing.TB, dtel, ndjsonPath string) string {
	tb.Helper()
	store := tb.TempDir()
	cmd := exec.Command(dtel, "--store", store, "write", "-f", ndjsonPath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		tb.Fatalf("dtel write -f %s: %v\n%s", ndjsonPath, err, stderr.String())
	}
	runDir := ""
	for _, line := range strings.Split(stderr.String(), "\n") {
		if strings.HasPrefix(line, "dtel: ") {
			runDir = strings.TrimSpace(strings.TrimPrefix(line, "dtel: "))
		}
	}
	if runDir == "" {
		tb.Fatalf("dtel write: no run directory on stderr: %q", stderr.String())
	}
	rel, err := filepath.Rel(store, runDir)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		tb.Fatalf("dtel write: run directory %q is not inside the private store %q", runDir, store)
	}
	for _, name := range []string{"manifest.json", "report.json"} {
		if _, err := os.Stat(filepath.Join(runDir, name)); err != nil {
			tb.Fatalf("dtel write: re-imported run is not sealed (missing %s): %v", name, err)
		}
	}
	entries, err := os.ReadDir(store)
	if err != nil || len(entries) != 1 {
		tb.Fatalf("dtel write: store entries = %v, %v (want exactly one run)", entries, err)
	}
	if filepath.Join(store, entries[0].Name()) != runDir {
		tb.Fatalf("dtel write: stderr run %q != store entry %q", runDir, filepath.Join(store, entries[0].Name()))
	}
	report, err := os.ReadFile(filepath.Join(runDir, "report.json"))
	if err != nil {
		tb.Fatalf("read report.json: %v", err)
	}
	var rep map[string]any
	if err := json.Unmarshal(report, &rep); err != nil {
		tb.Fatalf("decode report.json: %v", err)
	}
	if rep["capture"] != "complete" || rep["exit_code"] != nil {
		tb.Fatalf("re-imported run report = capture %v exit_code %v, want complete/null", rep["capture"], rep["exit_code"])
	}
	return runDir
}

// port40CLIJQStrings runs jq with the given complete argument vector
// and decodes every output line as a JSON array of strings - the
// independent recomputation of expected CLI rows (all projections
// stringify their cells, matching the CLI's decimal-string rule for
// BIGINT).
func port40CLIJQStrings(tb testing.TB, jq string, args ...string) [][]string {
	tb.Helper()
	cmd := exec.Command(jq, args...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		tb.Fatalf("jq %v: %v\n%s", args, err, errBuf.String())
	}
	var rows [][]string
	d := json.NewDecoder(&out)
	for {
		var v any
		if err := d.Decode(&v); err != nil {
			break
		}
		arr, ok := v.([]any)
		if !ok {
			tb.Fatalf("jq row is %T, want array", v)
		}
		row := make([]string, len(arr))
		for i, cell := range arr {
			s, ok := cell.(string)
			if !ok {
				tb.Fatalf("jq cell is %T, want string: %v", cell, cell)
			}
			row[i] = s
		}
		rows = append(rows, row)
	}
	return rows
}

// port40CLIJQInt runs jq and decodes the single integer output.
func port40CLIJQInt(tb testing.TB, jq string, args ...string) int {
	tb.Helper()
	cmd := exec.Command(jq, args...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		tb.Fatalf("jq %v: %v\n%s", args, err, errBuf.String())
	}
	var n int
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &n); err != nil {
		tb.Fatalf("jq integer output %q: %v", out.String(), err)
	}
	return n
}

// port40CLIQueryText builds the exact expected `query` stdout: the
// metadata line plus one compact JSON array per row (the CLI's
// lineEncoder with HTML escaping disabled).
func port40CLIQueryText(tb testing.TB, columns, types []string, rows [][]string) string {
	tb.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(map[string]any{"columns": columns, "types": types}); err != nil {
		tb.Fatalf("encode header: %v", err)
	}
	// The header must be {"columns":[...],"types":[...]} in that key
	// order; a map encodes keys sorted, which matches (columns < types).
	for _, row := range rows {
		if err := enc.Encode(row); err != nil {
			tb.Fatalf("encode row: %v", err)
		}
	}
	return buf.String()
}

// port40CLIRequireBash finds bash or skips (fails in strict mode).
func port40CLIRequireBash(tb testing.TB) string {
	tb.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		if portCLIStrict() {
			tb.Fatalf("bash unavailable but DTEL_SQL_PARITY_STRICT=1: the harness control requires bash")
		}
		tb.Skip("bash unavailable; skipping the check.sh control run")
	}
	return bash
}

// port40CLIAssertSummary runs one assert and pins the exit code and
// the exact summary fields.
func port40CLIAssertSummary(t *testing.T, wantCode int, wantExpect, wantRows string, wantPassed bool, argv ...string) string {
	t.Helper()
	code, stdout, stderr := runSubprocess(t, argv...)
	if code != wantCode {
		t.Fatalf("assert %v: exit = %d, want %d\nstdout: %s\nstderr: %s", argv, code, wantCode, stdout, stderr)
	}
	want := fmt.Sprintf(`"expect":%q,"rows":%q,"passed":%v`, wantExpect, wantRows, wantPassed)
	if !strings.Contains(stdout, want) {
		t.Fatalf("assert %v: summary = %q, want it to contain %s", argv, stdout, want)
	}
	return stdout
}

// ---------------------------------------------------------------------------
// pinned spec values (independently recomputed with jq in each test)
// ---------------------------------------------------------------------------

const (
	port40CLINCIncident  = "full-capture/openobserve-incident"
	port40CLINCPetClinic = "full-capture/petclinic-selected"

	port40CLINCHealthyTrace = "cda8be8a5e9227e20fc91e5632d04ff2"
	port40CLINCHealthyCorr  = "dtel-healthy-2a414fd4a27262a061e464b726ad2af8"
	port40CLINCOutageTrace  = "f21dc6336d6d269b1b7b712675934bb2"
	port40CLINCOutageSpan   = "5684986262cb600f"

	port40CLINCOupsTrace1 = "8c25cd6ae2d740fa156d5a920c6cf297"
	port40CLINCOupsSpan1  = "4db25bdbfdf6b823"
	port40CLINCOupsTrace2 = "1536c79d599c3644b9f29f356807b174"
	port40CLINCOupsSpan2  = "08478cf7421b46e8"
)

// port40CLINCEdgeFilter is the independent unbound edge enumeration
// over a dtel slice output (signal-tagged rows): reporting CLIENT
// parent -> audit SERVER child, projecting the five CLI cells as
// strings, in child capture order.
const port40CLINCEdgeFilter = `[.[] | select(.signal == "span")] as $all
	| [ $all[] as $c
	    | $all[] as $p
	    | select($p.trace_id == $c.trace_id and $p.span_id == $c.parent_id)
	    | select($p.service == "dotnet_demo-reporting-service" and $p.kind == "CLIENT")
	    | select($c.service == "dotnet_demo-audit-service" and $c.kind == "SERVER")
	    | [$p.trace_id, $p.span_id, $c.span_id,
	       ($c.res["service.instance.id"] // "null"),
	       ($c.attr["app.correlation_id"] // "null")]
	  ] | .[]`

// port40CLINCLinkedFilter is the independent linked-crash-log
// recomputation over a dtel slice output: the /oups SERVER spans
// (capture order) joined to the petclinic logs with sev_num >= 17,
// projecting the log's 1-based position within the slice's log block
// (the run's row_order) as a string.
const port40CLINCLinkedFilter = `[$rows[] | select(.signal == "span" and .service == "petclinic"
	and .kind == "SERVER" and (.attr["http.request.method"] != null) and .attr["http.route"] == "/oups")
	| {trace_id, span_id}] as $oups
	| [$rows[] | select(.signal == "log")] as $logs
	| [ $oups[] as $sp
	    | $logs | to_entries[] | .key as $i | .value as $log
	    | select($log.trace_id == $sp.trace_id and $log.span_id == $sp.span_id)
	    | select($log.service == "petclinic")
	    | select($log.sev_num != null and $log.sev_num >= 17)
	    | [$sp.trace_id, $sp.span_id, (($i + 1) | tostring)]
	  ] | .[]`

// ---------------------------------------------------------------------------
// NC-1 through the CLI
// ---------------------------------------------------------------------------

// TestPort40CLINC1CorrelationRemoval pins NC-1 at the CLI level: on the
// intact incident run correlation-match(healthy) asserts --nonempty
// exit 0 rows "1" and correlation-presence rows "5"; on the private
// re-import with app.correlation_id removed from span 2833756a198e2936
// the same assert exits 1 rows "0" passed false and the presence count
// flips to "4" (recomputed independently with jq over a fresh slice of
// the re-imported run).
func TestPort40CLINC1CorrelationRemoval(t *testing.T) {
	dtel := portCLIRequireDtel(t)
	jq := portCLIRequireJQ(t)
	run := fixtureDir(t, port40CLINCIncident)
	corrSQL := portCLISQL(t, "openobserve/correlation-match.sql")
	presSQL := portCLISQL(t, "openobserve/correlation-presence.sql")

	presenceCount := func(dir string) int {
		slice := port40CLISlice(t, dtel, dir)
		return port40CLIJQInt(t, jq, "-s",
			`[.[] | select(.signal == "span" and .attr["app.correlation_id"] != null)] | length`, slice)
	}
	matchCount := func(dir string) int {
		slice := port40CLISlice(t, dtel, dir)
		return port40CLIJQInt(t, jq, "-s", "--arg", "t", port40CLINCHealthyTrace, "--arg", "k", port40CLINCHealthyCorr,
			`[.[] | select(.signal == "span" and .trace_id == $t)] as $ts
			 | [ $ts[] as $c | $ts[] as $p
			     | select($p.span_id == $c.parent_id)
			     | select($p.service == "dotnet_demo-reporting-service" and $p.kind == "CLIENT")
			     | select($c.service == "dotnet_demo-audit-service" and $c.kind == "SERVER")
			     | select($c.attr["app.correlation_id"] == $k) ] | length`, slice)
	}

	// ---- intact ----
	if n := presenceCount(run); n != 5 {
		t.Fatalf("intact jq presence count = %d, want 5 (spec D.1)", n)
	}
	if n := matchCount(run); n != 1 {
		t.Fatalf("intact jq match count = %d, want 1 (spec D.1)", n)
	}
	port40CLIAssertSummary(t, 0, "nonempty", "1", true,
		"assert", "--require", "spans", "--nonempty",
		"--text", port40CLINCHealthyTrace, "--text", port40CLINCHealthyCorr,
		"-f", corrSQL, run)
	port40CLIAssertSummary(t, 0, "nonempty", "5", true,
		"assert", "--require", "spans", "--nonempty", "-f", presSQL, run)

	// ---- mutated: remove app.correlation_id from span 2833756a198e2936 ----
	const filter = `if .signal == "span" and .span_id == "2833756a198e2936"
		then .attr = (.attr | del(."app.correlation_id")) else . end`
	slice := port40CLISlice(t, dtel, run)
	mut, changed := port40CLIMutate(t, jq, filter, slice, "modify", 1)
	if !strings.Contains(changed[0], `"span_id":"2833756a198e2936"`) {
		t.Fatalf("mutation touched an unintended row: %s", changed[0])
	}
	mutDir := port40CLIImport(t, dtel, mut)
	if n := presenceCount(mutDir); n != 4 {
		t.Fatalf("mutated jq presence count = %d, want the flip to 4", n)
	}
	if n := matchCount(mutDir); n != 0 {
		t.Fatalf("mutated jq match count = %d, want the flip to 0", n)
	}
	port40CLIAssertSummary(t, 1, "nonempty", "0", false,
		"assert", "--require", "spans", "--nonempty",
		"--text", port40CLINCHealthyTrace, "--text", port40CLINCHealthyCorr,
		"-f", corrSQL, mutDir)
	port40CLIAssertSummary(t, 0, "nonempty", "4", true,
		"assert", "--require", "spans", "--nonempty", "-f", presSQL, mutDir)
	// The presence rows themselves, byte-exact, recomputed with jq.
	mutSlice := port40CLISlice(t, dtel, mutDir)
	presRows := port40CLIJQStrings(t, jq, "-c",
		`select(.signal == "span" and .attr["app.correlation_id"] != null)
		 | [.span_id, .attr["app.correlation_id"]]`, mutSlice)
	code, stdout, stderr := runSubprocess(t, "query", "-f", presSQL, mutDir)
	if code != 0 {
		t.Fatalf("mutated presence query: exit = %d, stderr %s", code, stderr)
	}
	want := port40CLIQueryText(t,
		[]string{"span_id", "attr('app.correlation_id')"}, []string{"TEXT", "TEXT"}, presRows)
	if stdout != want {
		t.Errorf("mutated presence query output = %q, want %q", stdout, want)
	}
	t.Logf("NC-1 CLI: intact match rows=1 presence rows=5 (exit 0); mutated match rows=0 exit 1, presence rows=4 %v", presRows)
}

// ---------------------------------------------------------------------------
// NC-2 through the CLI
// ---------------------------------------------------------------------------

// TestPort40CLINC2InstanceIdChange pins NC-2 at the CLI level: the
// unbound instance-change query returns the two edges with DIFFERENT
// instance cells on the intact run and EQUAL cells (both
// 8accb7dbf099-38) on the private re-import, byte-exact against the
// jq recomputation; the actual wave-2 check.sh --full-capture RUN
// --mode incident path (requests.ndjson copied beside the re-imported
// run) pins the recovery/instance-change mismatch, exit 1.
func TestPort40CLINC2InstanceIdChange(t *testing.T) {
	dtel := portCLIRequireDtel(t)
	jq := portCLIRequireJQ(t)
	port40CLIRequireBash(t)
	run := fixtureDir(t, port40CLINCIncident)
	unboundSQL := portCLISQL(t, "openobserve/instance-change-unbound.sql")
	bin := cliHarnessBinary(t)

	edgeRows := func(dir string) [][]string {
		slice := port40CLISlice(t, dtel, dir)
		return port40CLIJQStrings(t, jq, "-c", "-s", port40CLINCEdgeFilter, slice)
	}
	meta := []string{"trace_id", "span_id", "span_id", "res(c.res,'service.instance.id')", "attr(c.attr,'app.correlation_id')"}
	types := []string{"TEXT", "TEXT", "TEXT", "TEXT", "TEXT"}

	// ---- intact: two edges, instance cells differ ----
	intact := edgeRows(run)
	if len(intact) != 2 {
		t.Fatalf("intact jq edges = %d, want 2 (spec D.1)", len(intact))
	}
	if intact[0][3] != "8accb7dbf099-38" || intact[1][3] != "8accb7dbf099-133" {
		t.Fatalf("intact jq instance cells = %q and %q, want 8accb7dbf099-38 and 8accb7dbf099-133", intact[0][3], intact[1][3])
	}
	code, stdout, stderr := runSubprocess(t, "query", "-f", unboundSQL, run)
	if code != 0 {
		t.Fatalf("intact unbound query: exit = %d, stderr %s", code, stderr)
	}
	if want := port40CLIQueryText(t, meta, types, intact); stdout != want {
		t.Errorf("intact unbound query output = %q, want %q", stdout, want)
	}

	// ---- mutated: res.service.instance.id -> the healthy value ----
	const filter = `if .signal == "span" and .span_id == "8f0b32260631751d"
		then .res = (.res | ."service.instance.id" = "8accb7dbf099-38") else . end`
	slice := port40CLISlice(t, dtel, run)
	mut, changed := port40CLIMutate(t, jq, filter, slice, "modify", 1)
	if !strings.Contains(changed[0], `"span_id":"8f0b32260631751d"`) {
		t.Fatalf("mutation touched an unintended row: %s", changed[0])
	}
	mutDir := port40CLIImport(t, dtel, mut)
	mutEdges := edgeRows(mutDir)
	if len(mutEdges) != 2 {
		t.Fatalf("mutated jq edges = %d, want 2", len(mutEdges))
	}
	if mutEdges[0][3] != "8accb7dbf099-38" || mutEdges[1][3] != "8accb7dbf099-38" {
		t.Fatalf("mutated jq instance cells = %q and %q, want BOTH 8accb7dbf099-38 (the flip)", mutEdges[0][3], mutEdges[1][3])
	}
	code, stdout, stderr = runSubprocess(t, "query", "-f", unboundSQL, mutDir)
	if code != 0 {
		t.Fatalf("mutated unbound query: exit = %d, stderr %s", code, stderr)
	}
	if want := port40CLIQueryText(t, meta, types, mutEdges); stdout != want {
		t.Errorf("mutated unbound query output = %q, want %q", stdout, want)
	}

	// ---- the actual wave-2 harness path on the mutated run ----
	data, err := os.ReadFile(filepath.Join(run, "requests.ndjson"))
	if err != nil {
		t.Fatalf("read requests.ndjson: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mutDir, "requests.ndjson"), data, 0o644); err != nil {
		t.Fatalf("copy requests.ndjson beside the re-imported run: %v", err)
	}
	code, stdout, stderr = runCheckSh(t, "", []string{"DTEL_SQL=" + bin},
		"--full-capture", mutDir, "--mode", "incident")
	if code != 1 {
		t.Fatalf("NC-2 mutated harness: exit = %d, want 1\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	for _, want := range []string{
		"MISMATCH recovery/instance-change",
		"the two audit instance values are equal (no instance change)",
		"== summary: 28 ok, 1 mismatch, 0 error ==",
		"final: MISMATCH (exit 1)",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("NC-2 mutated harness output missing %q; got:\n%s", want, stdout)
		}
	}
	t.Logf("NC-2 CLI: intact instance cells %q vs %q; mutated both %q; harness exit 1 MISMATCH recovery/instance-change (28 ok, 1 mismatch, 0 error)",
		intact[0][3], intact[1][3], mutEdges[0][3])
}

// ---------------------------------------------------------------------------
// NC-3 through the CLI
// ---------------------------------------------------------------------------

// TestPort40CLINC3OutageServerStatusFlip pins NC-3 at the CLI level:
// negative/outage-server-status asserts --empty exit 0 rows "0" on the
// intact run and flips to exit 1 rows "1" passed false on the private
// re-import with the outage SERVER span's code changed 500 -> 200, with
// the violating row byte-exact against the jq recomputation.
func TestPort40CLINC3OutageServerStatusFlip(t *testing.T) {
	dtel := portCLIRequireDtel(t)
	jq := portCLIRequireJQ(t)
	run := fixtureDir(t, port40CLINCIncident)
	statusSQL := portCLISQL(t, "openobserve/outage-server-status.sql")

	violRows := func(dir string) [][]string {
		slice := port40CLISlice(t, dtel, dir)
		return port40CLIJQStrings(t, jq, "-c", "--arg", "t", port40CLINCOutageTrace,
			`select(.signal == "span" and .trace_id == $t and .kind == "SERVER"
			    and ((.status == null) or (.status != "ERROR")
			         or (.attr["http.response.status_code"] == null)
			         or (.attr["http.response.status_code"] != 500)))
			 | [.trace_id, .span_id, (.status // "null"), (.attr["http.response.status_code"] | tostring)]`, slice)
	}

	// ---- intact: zero violating rows ----
	if rows := violRows(run); len(rows) != 0 {
		t.Fatalf("intact jq violating rows = %v, want 0 (spec B.3)", rows)
	}
	port40CLIAssertSummary(t, 0, "empty", "0", true,
		"assert", "--require", "spans", "--empty",
		"--text", port40CLINCOutageTrace, "-f", statusSQL, run)

	// ---- mutated: 500 -> 200 on span 5684986262cb600f ----
	const filter = `if .signal == "span" and .span_id == "5684986262cb600f"
		then .attr = (.attr | ."http.response.status_code" = 200) else . end`
	slice := port40CLISlice(t, dtel, run)
	mut, changed := port40CLIMutate(t, jq, filter, slice, "modify", 1)
	if !strings.Contains(changed[0], `"span_id":"5684986262cb600f"`) {
		t.Fatalf("mutation touched an unintended row: %s", changed[0])
	}
	mutDir := port40CLIImport(t, dtel, mut)
	mutViol := violRows(mutDir)
	if len(mutViol) != 1 || mutViol[0][1] != port40CLINCOutageSpan || mutViol[0][3] != "200" {
		t.Fatalf("mutated jq violating rows = %v, want one row span %s code 200", mutViol, port40CLINCOutageSpan)
	}
	port40CLIAssertSummary(t, 1, "empty", "1", false,
		"assert", "--require", "spans", "--empty",
		"--text", port40CLINCOutageTrace, "-f", statusSQL, mutDir)
	code, stdout, stderr := runSubprocess(t, "query",
		"--text", port40CLINCOutageTrace, "-f", statusSQL, mutDir)
	if code != 0 {
		t.Fatalf("mutated status query: exit = %d, stderr %s", code, stderr)
	}
	want := port40CLIQueryText(t,
		[]string{"trace_id", "span_id", "status", "attr_int('http.response.status_code')"},
		[]string{"TEXT", "TEXT", "TEXT", "BIGINT"}, mutViol)
	if stdout != want {
		t.Errorf("mutated status query output = %q, want %q", stdout, want)
	}
	t.Logf("NC-3 CLI: intact rows=0 exit 0; mutated rows=1 exit 1, violating row %v", mutViol)
}

// ---------------------------------------------------------------------------
// NC-4 through the CLI
// ---------------------------------------------------------------------------

// TestPort40CLINC4LinkedCrashLogWitnesses pins NC-4 at the CLI level:
// linked-crash-log asserts --nonempty exit 0 rows "2" on the intact
// petclinic run; on the private re-import with ONE witness log removed
// it still exits 0 with rows "1" (existential - not strengthened) and
// the surviving row is byte-exact against the jq recomputation
// (including its row_order in the mutated run); on the second private
// re-import with BOTH witnesses falsified it exits 1 rows "0".
func TestPort40CLINC4LinkedCrashLogWitnesses(t *testing.T) {
	dtel := portCLIRequireDtel(t)
	jq := portCLIRequireJQ(t)
	run := fixtureDir(t, port40CLINCPetClinic)
	linkedSQL := portCLISQL(t, "petclinic/linked-crash-log.sql")

	linkedRows := func(dir string) [][]string {
		slice := port40CLISlice(t, dtel, dir)
		return port40CLIJQStrings(t, jq, "-n", "-c", "--slurpfile", "rows", slice, port40CLINCLinkedFilter)
	}
	meta := []string{"trace_id", "span_id", "row_order"}
	types := []string{"TEXT", "TEXT", "BIGINT"}

	// ---- intact: two rows ----
	intact := linkedRows(run)
	wantIntact := [][]string{
		{port40CLINCOupsTrace1, port40CLINCOupsSpan1, "102"},
		{port40CLINCOupsTrace2, port40CLINCOupsSpan2, "115"},
	}
	if fmt.Sprint(intact) != fmt.Sprint(wantIntact) {
		t.Fatalf("intact jq linked rows = %v, want the spec A.4 rows %v", intact, wantIntact)
	}
	port40CLIAssertSummary(t, 0, "nonempty", "2", true,
		"assert", "--require", "spans", "--require", "logs", "--nonempty", "-f", linkedSQL, run)
	code, stdout, stderr := runSubprocess(t, "query", "-f", linkedSQL, run)
	if code != 0 {
		t.Fatalf("intact linked query: exit = %d, stderr %s", code, stderr)
	}
	if want := port40CLIQueryText(t, meta, types, intact); stdout != want {
		t.Errorf("intact linked query output = %q, want %q", stdout, want)
	}

	// ---- mutated A: remove ONE witness (crash span 1's error log) ----
	const filterA = `if .signal == "log" and .service == "petclinic"
		and .trace_id == "8c25cd6ae2d740fa156d5a920c6cf297"
		and .span_id == "4db25bdbfdf6b823"
		and .sev_num != null and .sev_num >= 17
		then empty else . end`
	slice := port40CLISlice(t, dtel, run)
	mutA, changedA := port40CLIMutate(t, jq, filterA, slice, "drop", 1)
	if !strings.Contains(changedA[0], `"span_id":"4db25bdbfdf6b823"`) {
		t.Fatalf("mutation A touched an unintended row: %s", changedA[0])
	}
	mutDirA := port40CLIImport(t, dtel, mutA)
	rowsA := linkedRows(mutDirA)
	if len(rowsA) != 1 || rowsA[0][0] != port40CLINCOupsTrace2 || rowsA[0][1] != port40CLINCOupsSpan2 {
		t.Fatalf("mutated-A jq linked rows = %v, want crash span 2's witness only", rowsA)
	}
	// The existential check still passes with one witness.
	port40CLIAssertSummary(t, 0, "nonempty", "1", true,
		"assert", "--require", "spans", "--require", "logs", "--nonempty", "-f", linkedSQL, mutDirA)
	code, stdout, stderr = runSubprocess(t, "query", "-f", linkedSQL, mutDirA)
	if code != 0 {
		t.Fatalf("mutated-A linked query: exit = %d, stderr %s", code, stderr)
	}
	if want := port40CLIQueryText(t, meta, types, rowsA); stdout != want {
		t.Errorf("mutated-A linked query output = %q, want %q", stdout, want)
	}

	// ---- mutated B: falsify BOTH witnesses ----
	const filterB = `if .signal == "log" and .service == "petclinic"
		and .sev_num != null and .sev_num >= 17
		and ((.trace_id == "8c25cd6ae2d740fa156d5a920c6cf297" and .span_id == "4db25bdbfdf6b823")
		     or (.trace_id == "1536c79d599c3644b9f29f356807b174" and .span_id == "08478cf7421b46e8"))
		then empty else . end`
	mutB, changedB := port40CLIMutate(t, jq, filterB, slice, "drop", 2)
	for _, line := range changedB {
		if !strings.Contains(line, `"sev_num":17`) {
			t.Fatalf("mutation B touched an unintended row: %s", line)
		}
	}
	mutDirB := port40CLIImport(t, dtel, mutB)
	if rows := linkedRows(mutDirB); len(rows) != 0 {
		t.Fatalf("mutated-B jq linked rows = %v, want 0", rows)
	}
	port40CLIAssertSummary(t, 1, "nonempty", "0", false,
		"assert", "--require", "spans", "--require", "logs", "--nonempty", "-f", linkedSQL, mutDirB)
	t.Logf("NC-4 CLI: intact rows=2 exit 0; mutated-A rows=1 %v exit 0 (existential); mutated-B rows=0 exit 1", rowsA)
}

// ---------------------------------------------------------------------------
// NC-5 through the CLI
// ---------------------------------------------------------------------------

// TestPort40CLINC5TooFewCrashesSpanRemoval pins NC-5 at the CLI level:
// too-few-crashes asserts --empty exit 0 rows "0" on the intact run and
// flips to exit 1 rows "1" passed false on the private re-import with
// exactly one /oups SERVER span removed, emitting the global HAVING row
// ["1"] byte-exact; the remaining /oups SERVER count is recomputed
// independently with jq.
func TestPort40CLINC5TooFewCrashesSpanRemoval(t *testing.T) {
	dtel := portCLIRequireDtel(t)
	jq := portCLIRequireJQ(t)
	run := fixtureDir(t, port40CLINCPetClinic)
	tooFewSQL := portCLISQL(t, "petclinic/too-few-crashes.sql")

	oupsCount := func(dir string) int {
		slice := port40CLISlice(t, dtel, dir)
		return port40CLIJQInt(t, jq, "-s",
			`[.[] | select(.signal == "span" and .service == "petclinic" and .kind == "SERVER"
			    and (.attr["http.request.method"] != null) and .attr["http.route"] == "/oups")] | length`, slice)
	}

	// ---- intact: count 2, zero rows ----
	if n := oupsCount(run); n != 2 {
		t.Fatalf("intact jq /oups SERVER count = %d, want 2 (spec A.1)", n)
	}
	port40CLIAssertSummary(t, 0, "empty", "0", true,
		"assert", "--require", "spans", "--empty", "-f", tooFewSQL, run)

	// ---- mutated: remove exactly one /oups SERVER span ----
	const filter = `if .signal == "span" and .service == "petclinic" and .kind == "SERVER"
		and .trace_id == "1536c79d599c3644b9f29f356807b174"
		and .span_id == "08478cf7421b46e8"
		and (.attr["http.request.method"] != null) and .attr["http.route"] == "/oups"
		then empty else . end`
	slice := port40CLISlice(t, dtel, run)
	mut, changed := port40CLIMutate(t, jq, filter, slice, "drop", 1)
	if !strings.Contains(changed[0], `"span_id":"08478cf7421b46e8"`) {
		t.Fatalf("mutation touched an unintended row: %s", changed[0])
	}
	mutDir := port40CLIImport(t, dtel, mut)
	n := oupsCount(mutDir)
	if n != 1 {
		t.Fatalf("mutated jq /oups SERVER count = %d, want exactly 1", n)
	}
	port40CLIAssertSummary(t, 1, "empty", "1", false,
		"assert", "--require", "spans", "--empty", "-f", tooFewSQL, mutDir)
	code, stdout, stderr := runSubprocess(t, "query", "-f", tooFewSQL, mutDir)
	if code != 0 {
		t.Fatalf("mutated too-few query: exit = %d, stderr %s", code, stderr)
	}
	want := port40CLIQueryText(t, []string{"COUNT(*)"}, []string{"BIGINT"}, [][]string{{"1"}})
	if stdout != want {
		t.Errorf("mutated too-few query output = %q, want %q", stdout, want)
	}
	t.Logf("NC-5 CLI: intact count=2 rows=0 exit 0; mutated count=%d rows=1 exit 1, HAVING row [\"1\"]", n)
}
