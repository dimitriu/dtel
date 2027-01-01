package dtelsql

// Review 3 (review-codex-3.txt) R5 / doc-18 ISSUE 28: validate IDs
// before conversion and keep malformed values private. The unfixed
// jq helpers let a numeric span_id through @tsv as plausible text,
// accepted the all-zero ID as a shared two-hop key (false true), and
// echoed malformed values (unbounded) in their error messages.
//
// Required behavior pinned here:
//   - one strict ID validator (string, exact length, lowercase hex,
//     nonzero, ANY nonhex character rejected - review 4 R2 / ISSUE 38)
//     shared across the jq helpers: the ONE canonical definition
//     lives in ci-helpers.jq and two-hop.jq reaches it through
//     include "ci-helpers" (ISSUE 32 unification), so every two-hop
//     invocation - this file's included - passes -L with the absolute
//     oracle directory; the single-definition pins live in
//     review4_r2_test.go (TestReview4R2SingleStrictIDConformity);
//   - both trace and span IDs validated inside jq BEFORE rendering
//     (@tsv never sees an unvalidated ID);
//   - NULL stays a non-witness in two-hop;
//   - malformed metadata and cells emit only the file role, row,
//     field and expected shape - never the value itself.
//
// Every negative test in this file fails on the unfixed helpers and
// passes after the fix; the positive controls pass in both.

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// review3RunTwoHop runs oracle/two-hop.jq over two crafted query
// outputs and returns stdout, stderr and the exit code. -L with the
// ABSOLUTE oracle directory is REQUIRED (ISSUE 32): two-hop.jq
// includes ci-helpers.jq for the single strict_id definition, and jq
// 1.8.2 resolves include only via -L or the caller CWD.
func review3RunTwoHop(t *testing.T, writes, parents string) (string, string, int) {
	t.Helper()
	jq := portRequireJQ(t)
	dir := t.TempDir()
	w := filepath.Join(dir, "writes.jsonl")
	p := filepath.Join(dir, "parents.jsonl")
	if err := os.WriteFile(w, []byte(writes), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(parents), 0o644); err != nil {
		t.Fatal(err)
	}
	oracleDir := portOracleDirAbs(t)
	cmd := exec.Command(jq, "-en",
		"-L", oracleDir,
		"--slurpfile", "writes", w,
		"--slurpfile", "parents", p,
		"-f", filepath.Join(oracleDir, "two-hop.jq"))
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("two-hop run: %v", err)
	}
	return out.String(), errBuf.String(), code
}

// TestReview3R5PhaseBindingUnits pins the ci-helpers.jq phase
// binding: both ID types validated inside jq before any rendering,
// with errors that name the field and the expected shape but never
// the value.
func TestReview3R5PhaseBindingUnits(t *testing.T) {
	oracleDir := portOracleDirAbs(t)
	prog := `include "ci-helpers"; phase_binding(.; $phase)`
	run := func(t *testing.T, input string) (string, string, int) {
		t.Helper()
		return portRunJQStdin(t, input, "-c", "-L", oracleDir, "--arg", "phase", "outage", prog)
	}
	const trace = "a8d4ef0127ffd8228c3b90bb2a2a63a9"
	const span = "7733093fb1b18d75"

	t.Run("valid", func(t *testing.T) {
		out, _, code := run(t, `[{"phase":"outage","trace_id":"`+trace+`","span_id":"`+span+`"}]`)
		if code != 0 {
			t.Fatalf("exit = %d, want 0", code)
		}
		want := `["` + trace + `","` + span + `"]`
		if strings.TrimSpace(out) != want {
			t.Errorf("output = %q, want %q", strings.TrimSpace(out), want)
		}
	})

	negatives := []struct {
		name      string
		input     string
		wantErr   string
		neverEcho string
	}{
		{"numeric-span-id", `[{"phase":"outage","trace_id":"` + trace + `","span_id":7733093111111111}]`, "span_id", "7733093111111111"},
		{"zero-trace", `[{"phase":"outage","trace_id":"00000000000000000000000000000000","span_id":"` + span + `"}]`, "all-zero", "00000000000000000000000000000000"},
		{"zero-span", `[{"phase":"outage","trace_id":"` + trace + `","span_id":"0000000000000000"}]`, "all-zero", "0000000000000000"},
		{"missing-span", `[{"phase":"outage","trace_id":"` + trace + `"}]`, "span_id", ""},
		{"multiline-trace", `[{"phase":"outage","trace_id":"deadbeefdeadbeefdeadbeefdeadbeef\n","span_id":"` + span + `"}]`, "trace_id", "deadbeef"},
		{"uppercase-trace", `[{"phase":"outage","trace_id":"A8D4EF0127FFD8228C3B90BB2A2A63A9","span_id":"` + span + `"}]`, "trace_id", "A8D4EF"},
		{"duplicate-phase", `[{"phase":"outage","trace_id":"` + trace + `","span_id":"` + span + `"},{"phase":"outage","trace_id":"` + trace + `","span_id":"` + span + `"}]`, "expected exactly one", ""},
		{"no-matching-phase", `[{"phase":"healthy","trace_id":"9b2412039cb74fc062bda1c52504959f"}]`, "no matching request", ""},
	}
	for _, c := range negatives {
		t.Run(c.name, func(t *testing.T) {
			_, errBuf, code := run(t, c.input)
			if code != 5 {
				t.Errorf("exit = %d, want 5 (jq validation error); stderr: %q", code, errBuf)
			}
			if !strings.Contains(errBuf, c.wantErr) {
				t.Errorf("stderr = %q, want it to contain %q", errBuf, c.wantErr)
			}
			if c.neverEcho != "" && strings.Contains(errBuf, c.neverEcho) {
				t.Errorf("stderr echoes the malformed value %q: %q", c.neverEcho, errBuf)
			}
		})
	}

	t.Run("long-sentinel-span", func(t *testing.T) {
		sentinel := "SENTINEL" + strings.Repeat("A", 400)
		input := `[{"phase":"outage","trace_id":"` + trace + `","span_id":"` + sentinel + `"}]`
		_, errBuf, code := run(t, input)
		if code != 5 {
			t.Errorf("exit = %d, want 5", code)
		}
		if strings.Contains(errBuf, "SENTINEL") {
			t.Errorf("stderr echoes the sentinel: %q", errBuf)
		}
		if len(errBuf) > 300 {
			t.Errorf("stderr too long (%d bytes), want a bounded reason: %q", len(errBuf), errBuf)
		}
	})
}

// TestReview3R5TwoHopStrictIDs pins the two-hop.jq compared-cell
// validation: strict IDs (string, exact length, lowercase hex,
// nonzero), NULL preserved as a non-witness, and errors that emit
// only the file role, row, field and expected shape.
func TestReview3R5TwoHopStrictIDs(t *testing.T) {
	const (
		trace = "f54f19233995d79255fc46486dd6451e"
		write = "6e4b73f0670e31c7"
		repo  = "7c6e6252280db161"
	)
	writesMeta := `{"columns":["trace_id","span_id","parent_id","duration_ns"],"types":["TEXT","TEXT","TEXT","BIGINT"]}` + "\n"
	parentsMeta := `{"columns":["trace_id","span_id"],"types":["TEXT","TEXT"]}` + "\n"
	writeRow := func(parent string) string {
		return `["` + trace + `","` + write + `",` + parent + `,"98507530"]` + "\n"
	}
	parentRow := func(span string) string {
		return `["` + trace + `","` + span + `"]` + "\n"
	}

	// Positive controls (pass before and after the fix).
	t.Run("valid-shared-key-true", func(t *testing.T) {
		out, _, code := review3RunTwoHop(t, writesMeta+writeRow(`"`+repo+`"`), parentsMeta+parentRow(repo))
		if code != 0 || strings.TrimSpace(out) != "true" {
			t.Errorf("exit = %d, out = %q, want 0 and true", code, out)
		}
	})
	t.Run("null-parent-stays-a-non-witness", func(t *testing.T) {
		out, _, code := review3RunTwoHop(t, writesMeta+writeRow(`null`), parentsMeta+parentRow(repo))
		if code != 1 {
			t.Errorf("exit = %d, want 1 (NULL is a non-witness, not an error)", code)
		}
		if !strings.Contains(out, `"parent_id": null`) {
			t.Errorf("output must list the NULL key as null; got %s", out)
		}
	})
	t.Run("dangling-parent-lists-valid-keys", func(t *testing.T) {
		out, _, code := review3RunTwoHop(t, writesMeta+writeRow(`"ffffffffffffffff"`), parentsMeta+parentRow(repo))
		if code != 1 {
			t.Errorf("exit = %d, want 1", code)
		}
		for _, want := range []string{"writes_keys", "parents_keys", "ffffffffffffffff"} {
			if !strings.Contains(out, want) {
				t.Errorf("output missing %q; got %s", want, out)
			}
		}
	})

	// Negative cases: each fails on the unfixed two-hop.jq.
	t.Run("zero-shared-key-refused", func(t *testing.T) {
		// The reviewer's false pass: the all-zero ID in BOTH compared
		// cells made the unfixed harness return true, exit 0.
		out, errBuf, code := review3RunTwoHop(t, writesMeta+writeRow(`"0000000000000000"`), parentsMeta+parentRow("0000000000000000"))
		if code != 5 {
			t.Errorf("exit = %d, want 5 (all-zero ID is malformed evidence); out: %s", code, out)
		}
		if !strings.Contains(errBuf, "all-zero") {
			t.Errorf("stderr = %q, want the all-zero reason", errBuf)
		}
		if strings.Contains(errBuf, "0000000000000000") || strings.Contains(out, "0000000000000000") {
			t.Errorf("the malformed value is echoed; stderr: %q stdout: %q", errBuf, out)
		}
	})
	t.Run("numeric-cell-refused-without-echo", func(t *testing.T) {
		_, errBuf, code := review3RunTwoHop(t, writesMeta+writeRow(`7733093111111111`), parentsMeta+parentRow(repo))
		if code != 5 {
			t.Errorf("exit = %d, want 5", code)
		}
		if !strings.Contains(errBuf, "not a string") {
			t.Errorf("stderr = %q, want the not-a-string reason", errBuf)
		}
		if strings.Contains(errBuf, "7733093111111111") {
			t.Errorf("stderr echoes the numeric value: %q", errBuf)
		}
	})
	t.Run("multiline-cell-refused-without-echo", func(t *testing.T) {
		_, errBuf, code := review3RunTwoHop(t, writesMeta+writeRow(`"deadbeefdeadbeef\n"`), parentsMeta+parentRow(repo))
		if code != 5 {
			t.Errorf("exit = %d, want 5", code)
		}
		if !strings.Contains(errBuf, "writes row 1 parent_id") {
			t.Errorf("stderr = %q, want the file role, row and field", errBuf)
		}
		if strings.Contains(errBuf, "deadbeef") {
			t.Errorf("stderr echoes the multiline value: %q", errBuf)
		}
	})
	t.Run("long-sentinel-cell-absent-everywhere", func(t *testing.T) {
		sentinel := "SENTINEL" + strings.Repeat("B", 500)
		out, errBuf, code := review3RunTwoHop(t, writesMeta+writeRow(`"`+sentinel+`"`), parentsMeta+parentRow(repo))
		if code != 5 {
			t.Errorf("exit = %d, want 5", code)
		}
		if strings.Contains(out, "SENTINEL") || strings.Contains(errBuf, "SENTINEL") {
			t.Errorf("the sentinel appears in the output; stdout: %q stderr: %q", out, errBuf)
		}
		if len(errBuf) > 400 {
			t.Errorf("stderr too long (%d bytes): %q", len(errBuf), errBuf)
		}
	})
	t.Run("malformed-metadata-not-echoed", func(t *testing.T) {
		badMeta := `{"columns":["SECRET_COLUMNS"],"types":["TEXT"]}` + "\n"
		_, errBuf, code := review3RunTwoHop(t, writesMeta+writeRow(`"`+repo+`"`), badMeta+parentRow(repo))
		if code != 5 {
			t.Errorf("exit = %d, want 5", code)
		}
		if !strings.Contains(errBuf, "metadata line shape mismatch") {
			t.Errorf("stderr = %q, want the shape mismatch reason", errBuf)
		}
		if strings.Contains(errBuf, "SECRET_COLUMNS") {
			t.Errorf("stderr echoes the malformed metadata value: %q", errBuf)
		}
	})
}
