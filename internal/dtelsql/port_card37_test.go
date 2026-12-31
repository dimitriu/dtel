package dtelsql

// Card 37 (second-review wave D): the R3 phase-bound positive
// witnesses for the outage assertions, the ISSUE 18a harness input
// validation, the ISSUE 18b portable-oracle tightenings and the R15
// ORDER BY constant pin.
//
// R3 (review-codex-2.txt): the standalone outage assertions could pass
// without the outage server -- --require is run-wide, error-log-links
// is unscoped, and the negative queries find no violations when the
// target is missing. The fix is POSITIVE witness queries bound to the
// SAME phase as the negatives (testdata/ci-parity/sql/openobserve/
// outage-server-witness.sql, outage-buildreport-witness.sql,
// outage-audit-link-witness.sql, plus phase-logs-evidence.sql for the
// missing-phase distinction). Semantics: a missing phase or malformed
// binding is unusable input (harness exit 2, via the phase-evidence
// check in check.sh); a well-formed request lacking its expected
// witness is a mismatch (assert exit 1). Every expectation below was
// verified against the ACTUAL sealed-openobserve-outage fixture first
// (zstd -dc / dtel slice); the fixture is trusted over the review's
// counts.
//
// The CLI-level exit statuses and the check.sh end-to-end runs live in
// cmd/dtel-sql/port_card37_test.go.

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// R3 witnesses on the intact fixture (driver level, both paths)
// ---------------------------------------------------------------------------

// TestPort37OutageWitnesses pins the R3 positive witness queries on
// the intact sealed-openobserve-outage fixture, on both the direct
// and prepared paths, with metadata checked separately from cells.
func TestPort37OutageWitnesses(t *testing.T) {
	dir := portFixtureDir(t, "sealed-openobserve-outage")
	db := attrOpenDB(t, dir)

	const outageServer = "7733093fb1b18d75"

	// Phase evidence: the outage trace has five logs (row_order 5-9;
	// verified against the fixture 2026-12-29).
	evQ := portReadSQL(t, "openobserve/phase-logs-evidence.sql")
	wantEv := [][]any{
		{portOOOutage, "f8f92e1d1a5364a6", "5"},
		{portOOOutage, "f8f92e1d1a5364a6", "6"},
		{portOOOutage, "7733093fb1b18d75", "7"},
		{portOOOutage, "0c6673520f09c0ee", "8"},
		{portOOOutage, "7733093fb1b18d75", "9"},
	}
	if got := portNormRows(portQueryBoth(t, db, evQ, portOOOutage)); !rowsEqual(got, wantEv) {
		t.Errorf("phase-logs-evidence(outage) = %v, want %v", got, wantEv)
	}

	// The reporting SERVER for this request (trace + recorded request
	// span ID bound): exactly one row, ERROR + code 500.
	srvQ := portReadSQL(t, "openobserve/outage-server-witness.sql")
	wantSrv := [][]any{{portOOOutage, outageServer, "ERROR", "500"}}
	if got := portNormRows(portQueryBoth(t, db, srvQ, portOOOutage, outageServer)); !rowsEqual(got, wantSrv) {
		t.Errorf("outage-server-witness = %v, want %v", got, wantSrv)
	}
	cols, types := portQueryMetadata(t, db, srvQ, portOOOutage, outageServer)
	if !rowsEqual([][]any{stringsToAny(cols)}, [][]any{{"trace_id", "span_id", "status", "attr_int('http.response.status_code')"}}) ||
		!rowsEqual([][]any{stringsToAny(types)}, [][]any{{"TEXT", "TEXT", "TEXT", "BIGINT"}}) {
		t.Errorf("outage-server-witness metadata = %v %v", cols, types)
	}

	// BuildReport in ERROR for this request.
	brQ := portReadSQL(t, "openobserve/outage-buildreport-witness.sql")
	wantBr := [][]any{{portOOOutage, "f8f92e1d1a5364a6", "BuildReport", "ERROR"}}
	if got := portNormRows(portQueryBoth(t, db, brQ, portOOOutage)); !rowsEqual(got, wantBr) {
		t.Errorf("outage-buildreport-witness = %v, want %v", got, wantBr)
	}

	// The specific call audit-service error link (the scoped R3
	// companion of the unscoped error-log-links.sql): log row_order 8.
	linkQ := portReadSQL(t, "openobserve/outage-audit-link-witness.sql")
	wantLink := [][]any{{portOOOutage, "0c6673520f09c0ee", "8"}}
	if got := portNormRows(portQueryBoth(t, db, linkQ, portOOOutage)); !rowsEqual(got, wantLink) {
		t.Errorf("outage-audit-link-witness = %v, want %v", got, wantLink)
	}

	// Control on the INTACT fixture (no mutation needed): binding the
	// HEALTHY trace must not satisfy the outage witnesses - the
	// healthy trace has a 'call audit-service' span (UNSET, no error
	// logs) and an OK BuildReport, so the witnesses are bound to the
	// phase, not to the operation name alone (review R3: "an
	// unrelated trace with an otherwise matching operation").
	if rows := portQueryBoth(t, db, linkQ, portOOHealthy); len(rows) != 0 {
		t.Errorf("audit-link witness on the healthy trace = %v, want none (phase binding)", rows)
	}
	if rows := portQueryBoth(t, db, brQ, portOOHealthy); len(rows) != 0 {
		t.Errorf("buildreport witness on the healthy trace = %v, want none (healthy BuildReport is OK)", rows)
	}
	// The server witness on the healthy trace with the HEALTHY
	// request span ID does find that trace's server (presence
	// witness): UNSET + 200 - which is exactly what the negative
	// outage-server-status check flags on the healthy trace.
	wantHealthySrv := [][]any{{portOOHealthy, "7104efee3b7f2085", "UNSET", "200"}}
	if got := portNormRows(portQueryBoth(t, db, srvQ, portOOHealthy, "7104efee3b7f2085")); !rowsEqual(got, wantHealthySrv) {
		t.Errorf("server witness on the healthy trace = %v, want %v", got, wantHealthySrv)
	}
	// A well-formed but ABSENT trace ID finds nothing anywhere (the
	// harness maps this to exit 2 via the phase-evidence check; at
	// the driver level it is simply zero rows).
	const absentTrace = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if rows := portQueryBoth(t, db, evQ, absentTrace); len(rows) != 0 {
		t.Errorf("phase evidence for an absent trace = %v, want none", rows)
	}
	if rows := portQueryBoth(t, db, linkQ, absentTrace); len(rows) != 0 {
		t.Errorf("audit-link witness for an absent trace = %v, want none", rows)
	}
}

// ---------------------------------------------------------------------------
// R3 witness controls on private re-imported copies
// ---------------------------------------------------------------------------

// TestPort37OutageWitnessControls runs the R3 controls on private
// copies re-imported with dtel write from the COMMITTED originals
// (no sibling checkout needed): the review's CI-gate blocker scenario
// (remove the outage SERVER span: the negatives still pass vacuously
// and the unscoped all-links check still finds rows - only the
// witness catches it), the detached audit log while other errors
// remain, the removed audit span, and the unsampled/missing-phase
// variants.
func TestPort37OutageWitnessControls(t *testing.T) {
	srvQ := portReadSQL(t, "openobserve/outage-server-witness.sql")
	brQ := portReadSQL(t, "openobserve/outage-buildreport-witness.sql")
	linkQ := portReadSQL(t, "openobserve/outage-audit-link-witness.sql")
	evQ := portReadSQL(t, "openobserve/phase-logs-evidence.sql")
	linksQ := portReadSQL(t, "openobserve/error-log-links.sql")
	negQ := portReadSQL(t, "openobserve/cross-service-edge.sql")
	statusQ := portReadSQL(t, "openobserve/outage-server-status.sql")
	const outageServer = "7733093fb1b18d75"

	t.Run("remove-outage-server-span", func(t *testing.T) {
		// The review's blocker scenario: removing the outage SERVER
		// span (7733093fb1b18d75) leaves the negative checks passing
		// vacuously (zero rows) and the unscoped error-log-links
		// check still finding 2 rows -- without a witness the outage
		// assertions pass without the outage server. The server
		// witness must find nothing.
		dir, _ := portMutateExcerpt(t, portOOExcerpt, func(row map[string]any) bool {
			return !(row["signal"] == "span" && row["span_id"] == outageServer)
		})
		db := attrOpenDB(t, dir)
		if rows := portQueryBoth(t, db, srvQ, portOOOutage, outageServer); len(rows) != 0 {
			t.Errorf("server witness after removing the outage server = %v, want none (the witness must catch this)", rows)
		}
		// The negatives still pass vacuously (documenting the gap the
		// witness closes) and the all-links diagnostic still sees rows.
		if rows := portQueryBoth(t, db, statusQ, portOOOutage); len(rows) != 0 {
			t.Errorf("outage-server-status after removing the server = %v, want none (vacuous)", rows)
		}
		if rows := portQueryBoth(t, db, negQ, portOOOutage); len(rows) != 0 {
			t.Errorf("cross-service-edge after removing the server = %v, want none (vacuous)", rows)
		}
		if rows := portQueryBoth(t, db, linksQ); len(rows) != 2 {
			t.Errorf("error-log-links after removing the server = %d rows, want 2 (the unscoped check still passes)", len(rows))
		}
		// The other witnesses are unaffected.
		if rows := portQueryBoth(t, db, brQ, portOOOutage); len(rows) != 1 {
			t.Errorf("buildreport witness after removing the server = %v, want 1 row", rows)
		}
		if rows := portQueryBoth(t, db, linkQ, portOOOutage); len(rows) != 1 {
			t.Errorf("audit-link witness after removing the server = %v, want 1 row", rows)
		}
	})

	t.Run("detach-audit-log-other-errors-remain", func(t *testing.T) {
		// OO-1: detach the "Dependency unreachable" error log (the
		// call audit-service witness) while the other errors remain.
		// The unscoped error-log-links check still finds 3 rows; only
		// the scoped witness fails.
		dir, _ := portMutateExcerpt(t, portOOExcerpt, func(row map[string]any) bool {
			if row["signal"] == "log" && row["span_id"] == "0c6673520f09c0ee" {
				return false
			}
			return true
		})
		db := attrOpenDB(t, dir)
		if rows := portQueryBoth(t, db, linkQ, portOOOutage); len(rows) != 0 {
			t.Errorf("audit-link witness after detaching the audit log = %v, want none", rows)
		}
		if rows := portQueryBoth(t, db, linksQ); len(rows) != 3 {
			t.Errorf("error-log-links after detaching one log = %d rows, want 3 (the unscoped check still passes)", len(rows))
		}
		// Phase evidence still holds (the phase has other logs).
		if rows := portQueryBoth(t, db, evQ, portOOOutage); len(rows) != 4 {
			t.Errorf("phase evidence after detaching one log = %d rows, want 4", len(rows))
		}
	})

	t.Run("remove-audit-span", func(t *testing.T) {
		// The review's second removal: removing the call
		// audit-service span (0c6673520f09c0ee) loses exactly the
		// operation verify.jq requires; the audit-link witness must
		// find nothing while the server and BuildReport witnesses
		// still hold.
		dir, _ := portMutateExcerpt(t, portOOExcerpt, func(row map[string]any) bool {
			return !(row["signal"] == "span" && row["span_id"] == "0c6673520f09c0ee")
		})
		db := attrOpenDB(t, dir)
		if rows := portQueryBoth(t, db, linkQ, portOOOutage); len(rows) != 0 {
			t.Errorf("audit-link witness after removing the audit span = %v, want none", rows)
		}
		if rows := portQueryBoth(t, db, srvQ, portOOOutage, outageServer); len(rows) != 1 {
			t.Errorf("server witness after removing the audit span = %v, want 1 row", rows)
		}
		if rows := portQueryBoth(t, db, brQ, portOOOutage); len(rows) != 1 {
			t.Errorf("buildreport witness after removing the audit span = %v, want 1 row", rows)
		}
	})

	t.Run("unsampled-phase-logs-remain", func(t *testing.T) {
		// Unsampled variant: all outage SPANS removed, logs remain.
		// The phase-evidence check still proves the phase was captured
		// (this is what allows accepting zero-span results), and the
		// span witnesses correctly report the missing content.
		dir, _ := portMutateExcerpt(t, portOOExcerpt, func(row map[string]any) bool {
			if row["signal"] == "span" && row["trace_id"] == portOOOutage {
				return false
			}
			return true
		})
		db := attrOpenDB(t, dir)
		if rows := portQueryBoth(t, db, evQ, portOOOutage); len(rows) != 5 {
			t.Errorf("phase evidence with spans removed = %d rows, want 5 (logs prove the phase)", len(rows))
		}
		if rows := portQueryBoth(t, db, srvQ, portOOOutage, outageServer); len(rows) != 0 {
			t.Errorf("server witness with spans removed = %v, want none", rows)
		}
		if rows := portQueryBoth(t, db, linkQ, portOOOutage); len(rows) != 0 {
			t.Errorf("audit-link witness with spans removed = %v, want none", rows)
		}
	})

	t.Run("missing-phase-no-logs", func(t *testing.T) {
		// Missing phase: the outage trace's logs AND spans removed.
		// The phase-evidence query finds nothing - at the harness
		// level this is unusable input (exit 2), not a mismatch.
		dir, _ := portMutateExcerpt(t, portOOExcerpt, func(row map[string]any) bool {
			if row["trace_id"] == portOOOutage {
				return false
			}
			return true
		})
		db := attrOpenDB(t, dir)
		if rows := portQueryBoth(t, db, evQ, portOOOutage); len(rows) != 0 {
			t.Errorf("phase evidence for a removed phase = %v, want none (missing phase)", rows)
		}
	})
}

// ---------------------------------------------------------------------------
// ISSUE 17: ci-helpers.jq phase selection unit cases
// ---------------------------------------------------------------------------

// portRunJQStdin runs jq with the given args and stdin input,
// returning stdout, stderr and the exit code.
func portRunJQStdin(t *testing.T, stdin string, args ...string) (string, string, int) {
	t.Helper()
	jq := portRequireJQ(t)
	cmd := exec.Command(jq, args...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("jq run: %v", err)
	}
	return out.String(), errBuf.String(), code
}

// portOracleDirAbs returns the absolute oracle directory.
func portOracleDirAbs(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("testdata", "ci-parity", "oracle"))
	if err != nil {
		t.Fatalf("oracle dir: %v", err)
	}
	return abs
}

// TestPort37PhaseTraceUnits exercises ci-helpers.jq's phase selection
// with small unit cases (card 37, review ISSUE 17): the old helper
// could silently yield NO value on a bad string; every failure mode
// is now an explicit jq error (exit 5).
func TestPort37PhaseTraceUnits(t *testing.T) {
	oracleDir := portOracleDirAbs(t)
	prog := `include "ci-helpers"; . as $r | phase_trace($r; "outage")`

	cases := []struct {
		name     string
		input    string
		wantCode int
		wantOut  string // trimmed stdout when wantCode == 0
		wantErr  string // substring of stderr when wantCode != 0
	}{
		{"valid", `[{"phase":"outage","trace_id":"a8d4ef0127ffd8228c3b90bb2a2a63a9"}]`, 0, `"a8d4ef0127ffd8228c3b90bb2a2a63a9"`, ""},
		{"valid-among-others", `[{"phase":"healthy","trace_id":"9b2412039cb74fc062bda1c52504959f"},{"phase":"outage","trace_id":"a8d4ef0127ffd8228c3b90bb2a2a63a9"}]`, 0, `"a8d4ef0127ffd8228c3b90bb2a2a63a9"`, ""},
		{"empty", `[]`, 5, "", "no matching request"},
		{"other-phase-only", `[{"phase":"healthy","trace_id":"9b2412039cb74fc062bda1c52504959f"}]`, 5, "", "no matching request"},
		{"duplicate", `[{"phase":"outage","trace_id":"a8d4ef0127ffd8228c3b90bb2a2a63a9"},{"phase":"outage","trace_id":"b8d4ef0127ffd8228c3b90bb2a2a63a9"}]`, 5, "", "expected exactly one"},
		{"malformed", `[{"phase":"outage","trace_id":"xyz"}]`, 5, "", "malformed trace_id"},
		{"wrong-length", `[{"phase":"outage","trace_id":"a8d4ef0127ffd8228c3b90bb2a2a63"}]`, 5, "", "malformed trace_id"},
		{"uppercase", `[{"phase":"outage","trace_id":"A8D4EF0127FFD8228C3B90BB2A2A63A9"}]`, 5, "", "malformed trace_id"},
		{"all-zero", `[{"phase":"outage","trace_id":"00000000000000000000000000000000"}]`, 5, "", "all-zero"},
		{"missing-trace-id", `[{"phase":"outage"}]`, 5, "", "not a string"},
		{"non-string", `[{"phase":"outage","trace_id":42}]`, 5, "", "not a string"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, errBuf, code := portRunJQStdin(t, c.input, "-c", "-L", oracleDir, prog)
			if code != c.wantCode {
				t.Errorf("phase_trace exit = %d, want %d (stdout %q, stderr %q)", code, c.wantCode, out, errBuf)
			}
			if c.wantCode == 0 && strings.TrimSpace(out) != c.wantOut {
				t.Errorf("phase_trace output = %q, want %q", strings.TrimSpace(out), c.wantOut)
			}
			if c.wantCode != 0 && !strings.Contains(errBuf, c.wantErr) {
				t.Errorf("phase_trace stderr = %q, want it to contain %q", errBuf, c.wantErr)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// ISSUE 18b: the outage oracle's STRUCTURAL series grouping
// ---------------------------------------------------------------------------

// TestPort37StructuralSeriesGrouping exercises the outage oracle's
// cumulative_series grouping (card 37, review ISSUE 18b): the identity
// is now structural - (service, name, instance, dimensions, start_ts),
// like upstream dashboard.jq - instead of the serialized JSON of all
// of res. Reordered attributes and unrelated resource changes must NOT
// split a series; a changed instance, a reset start or changed
// dimensions MUST.
func TestPort37StructuralSeriesGrouping(t *testing.T) {
	oracleDir := portOracleDirAbs(t)
	oracle := filepath.Join(oracleDir, "openobserve-outage-oracle.jq")

	// metric builds one cumulative metric row; extraRes and extraAttr
	// add unrelated resource/attribute members, attrOrder reorders the
	// attr members.
	metric := func(service, operation, outcome, instance, startTS, ts string, extraRes, extraAttr string, attrOrder bool) string {
		attr := `{"operation":"` + operation + `","outcome":"` + outcome + `"}`
		if extraAttr != "" {
			attr = `{"operation":"` + operation + `","outcome":"` + outcome + `","` + extraAttr + `":"x"}`
		}
		if attrOrder {
			attr = `{"outcome":"` + outcome + `","operation":"` + operation + `"}`
			if extraAttr != "" {
				attr = `{"outcome":"` + outcome + `","` + extraAttr + `":"x","operation":"` + operation + `"}`
			}
		}
		res := `{}`
		if instance != "" {
			res = `{"service.instance.id":"` + instance + `"}`
		}
		if extraRes != "" {
			if res == `{}` {
				res = `{"` + extraRes + `":"y"}`
			} else {
				res = `{"service.instance.id":"` + instance + `","` + extraRes + `":"y"}`
			}
		}
		return `{"v":1,"signal":"metric","ts":"` + ts + `","service":"` + service + `","res":` + res +
			`,"attr":` + attr + `,"name":"dotnet_demo.requests","kind":"sum","start_ts":"` + startTS +
			`","temporality":"cumulative","unit":"{request}","val":"1"}`
	}
	seriesCount := func(t *testing.T, input string) int {
		t.Helper()
		out, errBuf, code := portRunJQStdin(t, input, "-c", "-s", "-f", oracle)
		if code != 0 {
			t.Fatalf("oracle exit = %d: %s", code, errBuf)
		}
		var v map[string]any
		d := json.NewDecoder(strings.NewReader(out))
		d.UseNumber()
		if err := d.Decode(&v); err != nil {
			t.Fatalf("decode oracle output: %v", err)
		}
		n := 0
		for range v["cumulative_series"].([]any) {
			n++
		}
		return n
	}
	pointsOf := func(t *testing.T, input string) []int64 {
		t.Helper()
		out, errBuf, code := portRunJQStdin(t, input, "-c", "-s", "-f", oracle)
		if code != 0 {
			t.Fatalf("oracle exit = %d: %s", code, errBuf)
		}
		var v map[string]any
		d := json.NewDecoder(strings.NewReader(out))
		d.UseNumber()
		if err := d.Decode(&v); err != nil {
			t.Fatalf("decode oracle output: %v", err)
		}
		var pts []int64
		for _, item := range v["cumulative_series"].([]any) {
			m := item.(map[string]any)
			n, _ := m["points"].(json.Number).Int64()
			pts = append(pts, n)
		}
		return pts
	}

	const (
		svc   = "dotnet_demo-reporting-service"
		start = "1797188127704270400"
		ts1   = "1797188128437452700"
		ts2   = "1797188128437452800"
	)

	t.Run("reordered-attributes-one-series", func(t *testing.T) {
		// Same series, attr members in a different order: ONE series
		// with two points (the old @json key split it into two).
		input := metric(svc, "BuildReport", "failure", "", start, ts1, "", "", false) + "\n" +
			metric(svc, "BuildReport", "failure", "", start, ts2, "", "", true) + "\n"
		if n := seriesCount(t, input); n != 1 {
			t.Errorf("reordered attributes: series = %d, want 1", n)
		}
		if pts := pointsOf(t, input); len(pts) != 1 || pts[0] != 2 {
			t.Errorf("reordered attributes: points = %v, want [2]", pts)
		}
	})
	t.Run("unrelated-resource-change-one-series", func(t *testing.T) {
		// A res member OTHER than service.instance.id changes: still
		// ONE series (the old key serialized all of res).
		input := metric(svc, "BuildReport", "failure", "", start, ts1, "", "", false) + "\n" +
			metric(svc, "BuildReport", "failure", "", start, ts2, "host.name", "", false) + "\n"
		if n := seriesCount(t, input); n != 1 {
			t.Errorf("unrelated resource change: series = %d, want 1", n)
		}
	})
	t.Run("changed-instance-two-series", func(t *testing.T) {
		input := metric(svc, "BuildReport", "failure", "i-1", start, ts1, "", "", false) + "\n" +
			metric(svc, "BuildReport", "failure", "i-2", start, ts2, "", "", false) + "\n"
		if n := seriesCount(t, input); n != 2 {
			t.Errorf("changed instance: series = %d, want 2", n)
		}
	})
	t.Run("reset-start-two-series", func(t *testing.T) {
		input := metric(svc, "BuildReport", "failure", "", start, ts1, "", "", false) + "\n" +
			metric(svc, "BuildReport", "failure", "", "1797188127704270499", ts2, "", "", false) + "\n"
		if n := seriesCount(t, input); n != 2 {
			t.Errorf("reset start: series = %d, want 2", n)
		}
	})
	t.Run("changed-dimensions-two-series", func(t *testing.T) {
		input := metric(svc, "BuildReport", "failure", "", start, ts1, "", "", false) + "\n" +
			metric(svc, "BuildReport", "success", "", start, ts2, "", "", false) + "\n"
		if n := seriesCount(t, input); n != 2 {
			t.Errorf("changed dimensions: series = %d, want 2", n)
		}
	})
	t.Run("extra-attr-member-two-series", func(t *testing.T) {
		// An additional attr member changes the dimensions object.
		input := metric(svc, "BuildReport", "failure", "", start, ts1, "", "", false) + "\n" +
			metric(svc, "BuildReport", "failure", "", start, ts2, "", "extra", false) + "\n"
		if n := seriesCount(t, input); n != 2 {
			t.Errorf("extra attr member: series = %d, want 2", n)
		}
	})
}

// ---------------------------------------------------------------------------
// ISSUE 18a: two-hop.jq input validation and comparison cases
// ---------------------------------------------------------------------------

// TestPort37TwoHopValidation drives oracle/two-hop.jq with crafted
// query outputs (card 37, review ISSUE 18a): the harness must validate
// unique expected labels, types, row widths and well-formed compared
// IDs BEFORE comparing, treat malformed rows as harness errors (exit
// 5), and never produce the old false true on swapped rows.
func TestPort37TwoHopValidation(t *testing.T) {
	jq := portRequireJQ(t)
	oracleDir := portOracleDirAbs(t)
	// -L with the ABSOLUTE oracle directory is REQUIRED (ISSUE 32):
	// two-hop.jq includes ci-helpers.jq for the single strict_id
	// definition, and jq 1.8.2 resolves include only via -L or the
	// caller CWD.
	harness := filepath.Join(oracleDir, "two-hop.jq")

	const (
		trace  = "f54f19233995d79255fc46486dd6451e"
		write  = "6e4b73f0670e31c7"
		repo   = "7c6e6252280db161"
		server = "52189747f3f223c2"
	)
	writesMeta := `{"columns":["trace_id","span_id","parent_id","duration_ns"],"types":["TEXT","TEXT","TEXT","BIGINT"]}` + "\n"
	parentsMeta := `{"columns":["trace_id","span_id"],"types":["TEXT","TEXT"]}` + "\n"
	writeRow := func(parent string) string {
		return `["` + trace + `","` + write + `","` + parent + `","98507530"]` + "\n"
	}
	parentRow := func(traceID, span string) string {
		return `["` + traceID + `","` + span + `"]` + "\n"
	}

	run := func(t *testing.T, writes, parents string) (string, string, int) {
		t.Helper()
		dir := t.TempDir()
		w := filepath.Join(dir, "writes.jsonl")
		p := filepath.Join(dir, "parents.jsonl")
		if err := os.WriteFile(w, []byte(writes), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(parents), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(jq, "-en", "-L", oracleDir, "--slurpfile", "writes", w, "--slurpfile", "parents", p, "-f", harness)
		var out, errBuf bytes.Buffer
		cmd.Stdout = &out
		cmd.Stderr = &errBuf
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatalf("harness run: %v", err)
		}
		return out.String(), errBuf.String(), code
	}

	t.Run("intact-shared-key-true", func(t *testing.T) {
		out, _, code := run(t, writesMeta+writeRow(repo), parentsMeta+parentRow(trace, repo))
		if code != 0 || strings.TrimSpace(out) != "true" {
			t.Errorf("intact: exit = %d, out = %q, want exit 0 and true", code, out)
		}
	})
	t.Run("dangling-parent-false-with-keys", func(t *testing.T) {
		out, _, code := run(t, writesMeta+writeRow("ffffffffffffffff"), parentsMeta+parentRow(trace, repo))
		if code != 1 {
			t.Errorf("dangling: exit = %d, want 1", code)
		}
		for _, want := range []string{"writes_keys", "parents_keys", "ffffffffffffffff", repo} {
			if !strings.Contains(out, want) {
				t.Errorf("dangling: output missing %q; got %s", want, out)
			}
		}
		if !strings.HasSuffix(strings.TrimSpace(out), "false") {
			t.Errorf("dangling: output must end with the line false; got %s", out)
		}
	})
	t.Run("direct-to-server-is-not-a-witness", func(t *testing.T) {
		// The write's parent IS the server span: with the old swapped
		// three-column shape this produced a false true; the gate
		// shape must say false (the repository span is the witness).
		_, _, code := run(t, writesMeta+writeRow(server), parentsMeta+parentRow(trace, repo))
		if code != 1 {
			t.Errorf("direct-to-server: exit = %d, want 1 (no false true)", code)
		}
	})
	t.Run("cross-trace-false", func(t *testing.T) {
		_, _, code := run(t, writesMeta+writeRow(repo), parentsMeta+parentRow("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", repo))
		if code != 1 {
			t.Errorf("cross-trace: exit = %d, want 1", code)
		}
	})
	t.Run("missing-parents-false", func(t *testing.T) {
		_, _, code := run(t, writesMeta+writeRow(repo), parentsMeta)
		if code != 1 {
			t.Errorf("missing parents: exit = %d, want 1 (a missing parent cannot be a witness)", code)
		}
	})
	t.Run("null-parent-is-a-non-witness-not-an-error", func(t *testing.T) {
		// A NULL compared ID cannot witness anything: exit 1 with the
		// key listed as null (the ISSUE 16e compared-keys behavior),
		// not a harness error.
		out, _, code := run(t, writesMeta+`["`+trace+`","`+write+`",null,"98507530"]`+"\n", parentsMeta+parentRow(trace, repo))
		if code != 1 {
			t.Errorf("null parent: exit = %d, want 1", code)
		}
		if !strings.Contains(out, `"parent_id": null`) {
			t.Errorf("null parent: output must list the key as null; got %s", out)
		}
	})
	t.Run("old-three-column-shape-refused", func(t *testing.T) {
		// The old parents metadata (two span_id labels) is refused:
		// duplicate labels are ambiguous.
		oldMeta := `{"columns":["trace_id","span_id","span_id"],"types":["TEXT","TEXT","TEXT"]}` + "\n"
		oldRow := `["` + trace + `","` + repo + `","` + server + `"]` + "\n"
		_, errBuf, code := run(t, writesMeta+writeRow(repo), oldMeta+oldRow)
		if code != 5 {
			t.Errorf("old shape: exit = %d, want 5 (harness error)", code)
		}
		if !strings.Contains(errBuf, "metadata line shape mismatch") {
			t.Errorf("old shape: stderr = %q, want a metadata mismatch reason", errBuf)
		}
	})
	t.Run("swapped-shape-false-true-refused", func(t *testing.T) {
		// The review's false-true scenario: a direct-to-server write
		// plus the SWAPPED three-column parents row (server span in
		// the compared position). The old harness said true; the new
		// one refuses the shape outright.
		oldMeta := `{"columns":["trace_id","span_id","span_id"],"types":["TEXT","TEXT","TEXT"]}` + "\n"
		swappedRow := `["` + trace + `","` + server + `","` + repo + `"]` + "\n"
		_, _, code := run(t, writesMeta+writeRow(server), oldMeta+swappedRow)
		if code != 5 {
			t.Errorf("swapped shape: exit = %d, want 5 (refused, never a false true)", code)
		}
	})
	t.Run("wrong-row-width-refused", func(t *testing.T) {
		badRow := `["` + trace + `","` + repo + `","extra"]` + "\n"
		_, errBuf, code := run(t, writesMeta+writeRow(repo), parentsMeta+badRow)
		if code != 5 || !strings.Contains(errBuf, "row width mismatch") {
			t.Errorf("wrong width: exit = %d, stderr = %q, want 5 with a width reason", code, errBuf)
		}
	})
	t.Run("malformed-compared-id-refused", func(t *testing.T) {
		badRow := `["` + trace + `","NOTHEX"]` + "\n"
		_, errBuf, code := run(t, writesMeta+writeRow(repo), parentsMeta+badRow)
		if code != 5 || !strings.Contains(errBuf, "malformed compared ID") {
			t.Errorf("malformed ID: exit = %d, stderr = %q, want 5 with an ID reason", code, errBuf)
		}
	})
	t.Run("empty-string-id-refused", func(t *testing.T) {
		badRow := `["` + trace + `",""]` + "\n"
		_, _, code := run(t, writesMeta+writeRow(repo), parentsMeta+badRow)
		if code != 5 {
			t.Errorf("empty ID: exit = %d, want 5 (nonempty well-formed IDs)", code)
		}
	})
	t.Run("non-string-id-refused", func(t *testing.T) {
		badRow := `["` + trace + `",42]` + "\n"
		_, _, code := run(t, writesMeta+writeRow(repo), parentsMeta+badRow)
		if code != 5 {
			t.Errorf("non-string ID: exit = %d, want 5", code)
		}
	})
	t.Run("wrong-types-refused", func(t *testing.T) {
		badMeta := `{"columns":["trace_id","span_id"],"types":["TEXT","BIGINT"]}` + "\n"
		_, _, code := run(t, writesMeta+writeRow(repo), badMeta+parentRow(trace, repo))
		if code != 5 {
			t.Errorf("wrong types: exit = %d, want 5", code)
		}
	})
	t.Run("missing-metadata-line-refused", func(t *testing.T) {
		// A partial output (rows without the metadata line) is not
		// evidence: harness error, never a comparison.
		_, _, code := run(t, writeRow(repo), parentsMeta+parentRow(trace, repo))
		if code != 5 {
			t.Errorf("missing metadata: exit = %d, want 5", code)
		}
	})
}

// ---------------------------------------------------------------------------
// ISSUE 18b: petclinic service predicates and the missing-endpoint control
// ---------------------------------------------------------------------------

// TestPort37ServicePredicateControls pins the card-37 oracle
// tightenings on private re-imported copies: the two petclinic service
// predicates (change one service while preserving IDs) and the
// missing-endpoint control for the cross-service check (SQL, both
// oracle legs and the raw-jq difference).
func TestPort37ServicePredicateControls(t *testing.T) {
	parentsQ := portReadSQL(t, "petclinic/registration-parent.sql")
	negQ := portReadSQL(t, "openobserve/cross-service-edge.sql")

	t.Run("change-repository-service-preserving-ids", func(t *testing.T) {
		// The repository span's service changes (IDs preserved): the
		// SQL gate, the independent oracle and the shared library must
		// all lose the upper edge (the old oracles omitted the service
		// predicates and would still derive it).
		dir, mutated := portMutateExcerpt(t, portPCExcerpt, func(row map[string]any) bool {
			if row["signal"] == "span" && row["span_id"] == portPCRepoSpan {
				row["service"] = "other-service"
			}
			return true
		})
		db := attrOpenDB(t, dir)
		if rows := portQueryBoth(t, db, parentsQ); len(rows) != 0 {
			t.Errorf("registration-parent after the service change = %v, want none", rows)
		}
		t.Run("independent-oracle", func(t *testing.T) {
			or := portOracleFile(t, "petclinic-registration-oracle.jq", mutated)
			if got := portNormJQRows(t, or["parent_edges"], "trace_id", "repository_span_id", "server_span_id"); len(got) != 0 {
				t.Errorf("oracle parent_edges after the service change = %v, want none", got)
			}
			if or["two_hop"] != false {
				t.Errorf("oracle two_hop after the service change = %v, want false", or["two_hop"])
			}
		})
		t.Run("shared-library", func(t *testing.T) {
			lib := portSharedLibFile(t, mutated)
			if got := portNormJQRows(t, lib["parent_edges"], "trace_id", "repository_span_id", "server_span_id"); len(got) != 0 {
				t.Errorf("shared-library parent_edges after the service change = %v, want none", got)
			}
		})
	})

	t.Run("change-server-service-preserving-ids", func(t *testing.T) {
		dir, mutated := portMutateExcerpt(t, portPCExcerpt, func(row map[string]any) bool {
			if row["signal"] == "span" && row["span_id"] == portPCServer {
				row["service"] = "other-service"
			}
			return true
		})
		db := attrOpenDB(t, dir)
		if rows := portQueryBoth(t, db, parentsQ); len(rows) != 0 {
			t.Errorf("registration-parent after the server service change = %v, want none", rows)
		}
		t.Run("independent-oracle", func(t *testing.T) {
			or := portOracleFile(t, "petclinic-registration-oracle.jq", mutated)
			if got := portNormJQRows(t, or["parent_edges"], "trace_id", "repository_span_id", "server_span_id"); len(got) != 0 {
				t.Errorf("oracle parent_edges after the server service change = %v, want none", got)
			}
		})
	})

	t.Run("missing-endpoint-service", func(t *testing.T) {
		// One endpoint's service is removed (IDs preserved): the SQL
		// comparison p.service != c.service is not true for NULL, and
		// the guarded oracles agree - while a RAW jq != would match
		// (null != "svc" is true). All legs are pinned, and the raw-jq
		// difference is demonstrated explicitly.
		dir, mutated := portMutateExcerpt(t, portOOExcerpt, func(row map[string]any) bool {
			if row["signal"] == "span" && row["span_id"] == "edcf04f5b517bbd8" {
				delete(row, "service")
			}
			return true
		})
		db := attrOpenDB(t, dir)
		if rows := portQueryBoth(t, db, negQ, portOOHealthy); len(rows) != 0 {
			t.Errorf("cross-service-edge with a missing endpoint service = %v, want none (SQL NULL semantics)", rows)
		}
		t.Run("independent-oracle", func(t *testing.T) {
			or := portOracleFile(t, "openobserve-outage-oracle.jq", mutated)
			perTrace := or["per_trace"].([]any)
			for _, item := range perTrace {
				m := item.(map[string]any)
				if m["trace_id"] == portOOHealthy {
					if got := portNormJQRows(t, m["cross_service_edges"], "parent_span_id", "child_span_id", "from", "to"); len(got) != 0 {
						t.Errorf("oracle cross-service edges with a missing service = %v, want none (guarded)", got)
					}
				}
			}
		})
		t.Run("shared-library", func(t *testing.T) {
			lib := portSharedLibFile(t, mutated)
			if got := portNormJQRows(t, lib["cross_service_edges"], "trace_id", "parent_span_id", "child_span_id", "from", "to"); len(got) != 0 {
				t.Errorf("shared-library cross-service edges with a missing service = %v, want none (guarded)", got)
			}
		})
		t.Run("raw-jq-difference-demonstrated", func(t *testing.T) {
			// The pinned difference (review ISSUE 18b): an UNGUARDED
			// jq != matches a missing service where the SQL comparison
			// is false. Demonstrated on the mutated original.
			prog := `[.[] | select(.signal == "span")] as $s
				| [$s[] as $c | $s[] | select(.span_id == $c.parent_id)
				   | select(.service != $c.service) | {from: .service, to: $c.service}]`
			out, errBuf, code := portRunJQStdin(t, string(mustReadFile(t, mutated)), "-c", "-s", prog)
			if code != 0 {
				t.Fatalf("raw jq: exit = %d: %s", code, errBuf)
			}
			if !strings.Contains(out, "dotnet_demo-reporting-service") {
				t.Errorf("raw unguarded jq != should still match the missing-service edge (null != svc is true); got %s", out)
			}
		})
	})
}

// mustReadFile reads a file or fails the test.
func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

// ---------------------------------------------------------------------------
// R15: ORDER BY 2 is a constant (D119), pinned
// ---------------------------------------------------------------------------

// TestPort37OrderByConstantPin pins the D119 grouped-ordering behavior
// (card 37, review R15): ORDER BY 2 orders by the CONSTANT 2 (every
// group ties, so first-seen group order wins and LIMIT 1 returns the
// first group, ERROR,2), while ORDER BY COUNT(*) ASC orders by the
// aggregate and returns INFO,1. CI files must prefer explicit
// aggregate names.
func TestPort37OrderByConstantPin(t *testing.T) {
	db := attrOpenDB(t, portFixtureDir(t, "sealed-logs-spans-metrics"))

	constant := portQueryBoth(t, db, "SELECT sev, COUNT(*) FROM logs GROUP BY sev ORDER BY 2 ASC LIMIT 1")
	wantConstant := [][]any{{"ERROR", "2"}}
	if got := portNormRows(constant); !rowsEqual(got, wantConstant) {
		t.Errorf("ORDER BY 2 ASC LIMIT 1 = %v, want %v (2 is a constant; first-seen group order wins)", got, wantConstant)
	}
	aggregate := portQueryBoth(t, db, "SELECT sev, COUNT(*) FROM logs GROUP BY sev ORDER BY COUNT(*) ASC LIMIT 1")
	wantAggregate := [][]any{{"INFO", "1"}}
	if got := portNormRows(aggregate); !rowsEqual(got, wantAggregate) {
		t.Errorf("ORDER BY COUNT(*) ASC LIMIT 1 = %v, want %v", got, wantAggregate)
	}
	// The full constant ordering keeps first-seen group order for the
	// tie: ERROR (2) then INFO (1).
	all := portQueryBoth(t, db, "SELECT sev, COUNT(*) FROM logs GROUP BY sev ORDER BY 2 ASC")
	wantAll := [][]any{{"ERROR", "2"}, {"INFO", "1"}}
	if got := portNormRows(all); !rowsEqual(got, wantAll) {
		t.Errorf("ORDER BY 2 ASC (no limit) = %v, want %v", got, wantAll)
	}
}
