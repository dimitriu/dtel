package dtelsql

// Review 4 (review-codex-4.txt) R2 / doc-18 ISSUE 38, with the
// ISSUE 32 unification folded in: the ID validator accepted a
// malformed ID whose only nonhex character sits at the jq $
// anchor boundary - the string "123456789012345\n" (15 hex digits plus a
// JSON newline escape, decoded length 16) passed test("^[0-9a-f]+$")
// because jq's $ anchor accepts the position before a final newline,
// and the real strict_id returned it unchanged with exit 0. The
// reviewer's end-to-end demonstration imported a PetClinic excerpt
// with the shared key replaced by this value and got shared-key=true
// with a 15/15 PASS.
//
// Required behavior pinned here:
//   - strict_id rejects ANY nonhex character (test("[^0-9a-f]"))
//     alongside the length check, for BOTH ID lengths (16 span,
//     32 trace); the string, all-zero and NULL rules are retained;
//   - ISSUE 32: ci-helpers.jq is the ONE strict_id definition.
//     two-hop.jq carries no definition of its own and gets the
//     validator through include "ci-helpers", so every two-hop
//     invocation must pass -L with the absolute oracle directory
//     (jq 1.8.2 resolves include only via -L or the caller CWD;
//     JQ_LIBRARY_PATH is not honored);
//   - jq exit 5 with errors that name only the field and the expected
//     shape - the malformed value is never echoed.
//
// Every negative test in this file fails on the unfixed tree and
// passes after the fix; the positive controls pass in both.

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// review4R2RunStrictID runs the ONE canonical strict_id definition
// (ci-helpers.jq, loaded through include with -L) on one JSON value
// and returns stdout, stderr and the exit code.
func review4R2RunStrictID(t *testing.T, idLen int, what, valueJSON string) (string, string, int) {
	t.Helper()
	oracleDir := portOracleDirAbs(t)
	prog := `include "ci-helpers"; $v | strict_id(` + strconv.Itoa(idLen) + `; "` + what + `")`
	return portRunJQStdin(t, "", "-n", "-c", "-L", oracleDir, "--argjson", "v", valueJSON, prog)
}

// TestReview4R2StrictIDRejectsNonhex pins the canonical validator
// itself: any nonhex character anywhere in the ID - including a
// trailing LF that jq's $ anchor used to hide - is rejected for both
// ID lengths, while valid keys pass through unchanged and the
// all-zero, non-string and length rules are retained. Errors name
// only the field and the expected shape, never the value.
func TestReview4R2StrictIDRejectsNonhex(t *testing.T) {
	// The reviewer's exact boundary value: 15 hex digits plus a JSON
	// newline escape. In Go source the JSON text carries the two-byte
	// escape; jq decodes it to a string of length 16 ending in LF.
	const spanNewline = `"123456789012345\n"`
	const traceNewline = `"1234567890123456789012345678901\n"`

	negatives := []struct {
		name      string
		idLen     int
		what      string
		valueJSON string
		wantErr   string
		neverEcho string
	}{
		{"span-15-digits-plus-lf", 16, "span_id", spanNewline, "malformed span_id", "123456789012345"},
		{"trace-31-digits-plus-lf", 32, "trace_id", traceNewline, "malformed trace_id", "1234567890123456789012345678901"},
		{"span-16-digits-plus-lf-length-rule", 16, "span_id", `"1234567890123456\n"`, "malformed span_id", "1234567890123456"},
		{"span-uppercase-nonhex", 16, "span_id", `"7C6E6252280DB161"`, "malformed span_id", "7C6E6252280DB161"},
		{"span-all-zero", 16, "span_id", `"0000000000000000"`, "all-zero", "0000000000000000"},
		{"trace-all-zero", 32, "trace_id", `"00000000000000000000000000000000"`, "all-zero", "00000000000000000000000000000000"},
		{"span-non-string", 16, "span_id", `7733093111111111`, "not a string", "7733093111111111"},
		{"span-null", 16, "span_id", `null`, "not a string", ""},
		{"span-too-short", 16, "span_id", `"7c6e6252280db16"`, "malformed span_id", "7c6e6252280db16"},
	}
	for _, c := range negatives {
		t.Run(c.name, func(t *testing.T) {
			out, errBuf, code := review4R2RunStrictID(t, c.idLen, c.what, c.valueJSON)
			if code != 5 {
				t.Errorf("exit = %d, want 5 (jq validation error); stdout %q stderr %q", code, out, errBuf)
			}
			if !strings.Contains(errBuf, c.wantErr) {
				t.Errorf("stderr = %q, want it to contain %q", errBuf, c.wantErr)
			}
			if c.neverEcho != "" && (strings.Contains(errBuf, c.neverEcho) || strings.Contains(out, c.neverEcho)) {
				t.Errorf("the malformed value %q is echoed; stdout %q stderr %q", c.neverEcho, out, errBuf)
			}
		})
	}

	positives := []struct {
		name      string
		idLen     int
		what      string
		valueJSON string
	}{
		{"valid-span", 16, "span_id", `"7c6e6252280db161"`},
		{"valid-trace", 32, "trace_id", `"f54f19233995d79255fc46486dd6451e"`},
	}
	for _, c := range positives {
		t.Run(c.name, func(t *testing.T) {
			out, errBuf, code := review4R2RunStrictID(t, c.idLen, c.what, c.valueJSON)
			if code != 0 {
				t.Errorf("exit = %d, want 0; stderr %q", code, errBuf)
			}
			if strings.TrimSpace(out) != c.valueJSON {
				t.Errorf("output = %q, want the value passed through unchanged as %q", strings.TrimSpace(out), c.valueJSON)
			}
		})
	}
}

// TestReview4R2TwoHopNewlineID pins the two-hop gate at the harness
// level (two-hop.jq run through include with -L): a compared cell
// carrying the anchor-boundary value is a harness error (exit 5)
// that names the file role, row and field without echoing the value,
// while the NULL non-witness, all-zero and valid-key rules are
// retained. On the unfixed tree the first case is the reviewer's
// false pass: both malformed cells match and the harness prints true
// with exit 0.
func TestReview4R2TwoHopNewlineID(t *testing.T) {
	const (
		trace = "f54f19233995d79255fc46486dd6451e"
		write = "6e4b73f0670e31c7"
		repo  = "7c6e6252280db161"
	)
	// nlSpan is the JSON text of the anchor-boundary span ID: 15 hex
	// digits plus the two-byte newline escape, no physical newline in
	// the NDJSON record.
	const nlSpan = `"123456789012345\n"`
	const nlTrace = `"1234567890123456789012345678901\n"`
	writesMeta := `{"columns":["trace_id","span_id","parent_id","duration_ns"],"types":["TEXT","TEXT","TEXT","BIGINT"]}` + "\n"
	parentsMeta := `{"columns":["trace_id","span_id"],"types":["TEXT","TEXT"]}` + "\n"
	// Both helpers take the RAW JSON cell text (quotes included), so a
	// cell carrying the JSON newline escape stays one physical line.
	writeRow := func(parentCell string) string {
		return `["` + trace + `","` + write + `",` + parentCell + `,"98507530"]` + "\n"
	}
	parentRow := func(traceCell, spanCell string) string {
		return `[` + traceCell + `,` + spanCell + `]` + "\n"
	}
	quoted := func(s string) string { return `"` + s + `"` }

	t.Run("newline-key-both-cells-false-pass-refused", func(t *testing.T) {
		// The reviewer's end-to-end shape at the harness level: BOTH
		// compared cells carry the malformed value, so on the unfixed
		// validator they match and the gate prints true (exit 0).
		out, errBuf, code := review3RunTwoHop(t,
			writesMeta+writeRow(nlSpan),
			parentsMeta+parentRow(quoted(trace), nlSpan))
		if code != 5 {
			t.Errorf("exit = %d, want 5 (malformed compared ID is a harness error, not a shared key); stdout %q", code, out)
		}
		if !strings.Contains(errBuf, "writes row 1 parent_id") {
			t.Errorf("stderr = %q, want the file role, row and field", errBuf)
		}
		if strings.Contains(out, "123456789012345") || strings.Contains(errBuf, "123456789012345") {
			t.Errorf("the malformed value is echoed; stdout %q stderr %q", out, errBuf)
		}
	})

	t.Run("newline-trace-id-refused-without-echo", func(t *testing.T) {
		// 31 digits plus LF through the 32-character trace rule.
		out, errBuf, code := review3RunTwoHop(t,
			writesMeta+writeRow(quoted(repo)),
			parentsMeta+parentRow(nlTrace, quoted(repo)))
		if code != 5 {
			t.Errorf("exit = %d, want 5; stdout %q", code, out)
		}
		if !strings.Contains(errBuf, "parents row 1 trace_id") {
			t.Errorf("stderr = %q, want the file role, row and field", errBuf)
		}
		if strings.Contains(out, "1234567890123456789012345678901") || strings.Contains(errBuf, "1234567890123456789012345678901") {
			t.Errorf("the malformed value is echoed; stdout %q stderr %q", out, errBuf)
		}
	})

	// Retained rules (positive controls): NULL stays a non-witness,
	// the all-zero ID stays refused, a valid shared key still passes.
	t.Run("null-parent-stays-a-non-witness", func(t *testing.T) {
		out, _, code := review3RunTwoHop(t, writesMeta+writeRow(`null`), parentsMeta+parentRow(quoted(trace), quoted(repo)))
		if code != 1 {
			t.Errorf("exit = %d, want 1 (NULL is a non-witness, not an error)", code)
		}
		if !strings.Contains(out, `"parent_id": null`) {
			t.Errorf("output must list the NULL key as null; got %s", out)
		}
	})
	t.Run("all-zero-key-still-refused", func(t *testing.T) {
		out, errBuf, code := review3RunTwoHop(t,
			writesMeta+writeRow(quoted("0000000000000000")),
			parentsMeta+parentRow(quoted(trace), quoted("0000000000000000")))
		if code != 5 {
			t.Errorf("exit = %d, want 5; stdout %q", code, out)
		}
		if !strings.Contains(errBuf, "all-zero") {
			t.Errorf("stderr = %q, want the all-zero reason", errBuf)
		}
		if strings.Contains(out, "0000000000000000") || strings.Contains(errBuf, "0000000000000000") {
			t.Errorf("the all-zero value is echoed; stdout %q stderr %q", out, errBuf)
		}
	})
	t.Run("valid-shared-key-still-true", func(t *testing.T) {
		out, _, code := review3RunTwoHop(t, writesMeta+writeRow(quoted(repo)), parentsMeta+parentRow(quoted(trace), quoted(repo)))
		if code != 0 || strings.TrimSpace(out) != "true" {
			t.Errorf("exit = %d, out = %q, want 0 and true", code, out)
		}
	})
}

// TestReview4R2SingleStrictIDConformity replaces the old mirror pin
// (TestReview3R5ValidatorConformity): ISSUE 32 makes ci-helpers.jq
// the ONE strict_id definition. The pins prove (1) ci-helpers.jq
// carries exactly one definition, (2) two-hop.jq carries none of its
// own and includes ci-helpers, and (3) the include is real: the
// harness runs through it with -L and cannot run without -L from an
// unrelated working directory (jq 1.8.2 resolves include only via -L
// or the caller CWD; JQ_LIBRARY_PATH is not honored). The behavior
// tests above and TestReview3R5TwoHopStrictIDs run through the
// include at every invocation site.
func TestReview4R2SingleStrictIDConformity(t *testing.T) {
	dir := portOracleDirAbs(t)
	ci := string(mustReadFile(t, filepath.Join(dir, "ci-helpers.jq")))
	th := string(mustReadFile(t, filepath.Join(dir, "two-hop.jq")))

	if n := strings.Count(ci, "def strict_id("); n != 1 {
		t.Errorf("ci-helpers.jq carries %d strict_id definitions, want exactly 1 (the ONE canonical definition)", n)
	}
	if strings.Contains(th, "def strict_id") {
		t.Errorf("two-hop.jq still carries its own strict_id definition; ISSUE 32 requires the single ci-helpers.jq definition reached through include")
	}
	if !strings.Contains(th, `include "ci-helpers"`) {
		t.Errorf("two-hop.jq does not include ci-helpers; the single definition is not shared")
	}
	if strings.Contains(th, "begin strict_id") || strings.Contains(th, "end strict_id") {
		t.Errorf("two-hop.jq still carries the old mirror markers")
	}

	// Behavior proof that the include is load-bearing: with -L the
	// harness runs and returns true on a valid shared key; without -L
	// from an unrelated working directory (and a hermetic HOME, no
	// JQ_LIBRARY_PATH) the same invocation must fail with
	// "module not found" - a mirrored definition would still run.
	const (
		trace = "f54f19233995d79255fc46486dd6451e"
		repo  = "7c6e6252280db161"
	)
	writesMeta := `{"columns":["trace_id","span_id","parent_id","duration_ns"],"types":["TEXT","TEXT","TEXT","BIGINT"]}` + "\n"
	parentsMeta := `{"columns":["trace_id","span_id"],"types":["TEXT","TEXT"]}` + "\n"
	work := t.TempDir()
	w := filepath.Join(work, "writes.jsonl")
	p := filepath.Join(work, "parents.jsonl")
	if err := os.WriteFile(w, []byte(writesMeta+`["`+trace+`","6e4b73f0670e31c7","`+repo+`","98507530"]`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(parentsMeta+`["`+trace+`","`+repo+`"]`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	hermeticEnv := func() []string {
		var env []string
		for _, e := range os.Environ() {
			if strings.HasPrefix(e, "JQ_LIBRARY_PATH=") || strings.HasPrefix(e, "HOME=") {
				continue
			}
			env = append(env, e)
		}
		return append(env, "HOME="+work)
	}
	run := func(t *testing.T, withL bool) (string, string, int) {
		t.Helper()
		jq := portRequireJQ(t)
		args := []string{"-en"}
		if withL {
			args = append(args, "-L", dir)
		}
		args = append(args, "--slurpfile", "writes", w, "--slurpfile", "parents", p,
			"-f", filepath.Join(dir, "two-hop.jq"))
		cmd := exec.Command(jq, args...)
		cmd.Dir = work // an unrelated cwd: include must not resolve from here
		cmd.Env = hermeticEnv()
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

	t.Run("with-L-runs-through-the-include", func(t *testing.T) {
		out, errBuf, code := run(t, true)
		if code != 0 || strings.TrimSpace(out) != "true" {
			t.Errorf("with -L: exit = %d, out = %q, want 0 and true; stderr %q", code, out, errBuf)
		}
	})
	t.Run("without-L-the-include-does-not-resolve", func(t *testing.T) {
		_, errBuf, code := run(t, false)
		if code == 0 {
			t.Errorf("without -L from an unrelated cwd the harness still ran (exit 0); two-hop.jq must depend on include \"ci-helpers\" so that every invocation site passes -L")
		}
		if !strings.Contains(errBuf, "module not found") {
			t.Errorf("without -L: stderr = %q, want the module-not-found include failure", errBuf)
		}
	})
}
