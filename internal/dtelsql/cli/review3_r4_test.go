package sqlcli

// Review 3 (review-codex-3.txt) R4 / doc-18 ISSUE 27: report.json and
// seal interpretation disagreeing with the reference dtel, including
// the seal duplicate/alias gap.
//
// The reference dtel report unmarshals report.json into a tagged Go
// struct whose fields encoding/json matches CASE-INSENSITIVELY (dtel
// report.go:16-34,108-119), while validateReport decoded into a map
// with exact-name lookups and an exact-name duplicate guard. Lead
// reproduction on the unfixed tree: in a copy of
// testdata/sealed-logs-spans-metrics, appending ,"Capture":"incomplete"
// before the closing brace of report.json (leaving "capture":"complete"
// in place) made /home/vlad/src/dtel/dtel report exit 2 with
// "capture":"incomplete", while "dtel-sql assert --require logs
// --nonempty -e 'SELECT row_order FROM logs'" still exited 0 with rows
// "3" passed true. Appending "HOOK_FAILED":true likewise left the
// assertion green while dtel report emitted hook_failed:true. Related
// seal gap (reviewer reproduction): replacing the log seal's
// "bytes":280 with "bytes":281,"bytes":280 (conflicting duplicate) or
// with "bytes":280,"BYTES":281 (case alias) BOTH passed - map decoding
// silently reduces the conflict and the alias is ambiguous.
//
// Required behavior pinned here:
//   - report.json: any noncanonical case variant of a RECOGNIZED
//     control field (the 17 JSON tags of the dtel report.go struct,
//     exactly the fields validateReport itself looks up) is rejected
//     BEFORE map decoding, in BOTH orderings (variant before and after
//     the canonical key), with exit 2 and NO success summary.
//     Unrelated extension keys (unknown names in any case) stay legal,
//     and the exact-name duplicate guard plus all existing validation
//     stay green.
//   - manifest.json / seal objects: conflicting duplicate keys are
//     rejected at BOTH the manifest level (signal keys) and the
//     individual seal object level (fields), and case aliases of the
//     recognized seal fields ("bytes", "index_sha256" - the dtel
//     telemetry/store.go:75-78 seal struct tags) are rejected. Exact
//     signal membership rules, unknown extension fields in any case,
//     same-value duplicates and the valid empty manifest are preserved.
//
// Every negative test in this file fails on the unfixed tree and
// passes after the fix; the positive controls pass in both.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// review3R4EditReport reads report.json in dir, applies edit to its
// text and writes it back.
func review3R4EditReport(t *testing.T, dir string, edit func(string) string) {
	t.Helper()
	path := filepath.Join(dir, "report.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read report.json: %v", err)
	}
	if err := os.WriteFile(path, []byte(edit(string(b))), 0o644); err != nil {
		t.Fatalf("write report.json: %v", err)
	}
}

// review3R4AppendReport inserts frag (one complete "key":value pair,
// no braces) just before the closing brace of report.json - the lead's
// exact reproduction shape (variant AFTER the canonical key).
func review3R4AppendReport(t *testing.T, dir, frag string) {
	t.Helper()
	review3R4EditReport(t, dir, func(s string) string {
		trimmed := strings.TrimRight(s, "\n")
		if !strings.HasSuffix(trimmed, "}") {
			t.Fatalf("report.json does not end with a closing brace: %q", s)
		}
		return strings.TrimSuffix(trimmed, "}") + "," + frag + "}\n"
	})
}

// review3R4PrependReport inserts frag right after the opening brace of
// report.json (variant BEFORE the canonical key).
func review3R4PrependReport(t *testing.T, dir, frag string) {
	t.Helper()
	review3R4EditReport(t, dir, func(s string) string {
		if !strings.HasPrefix(s, "{") {
			t.Fatalf("report.json does not start with an opening brace: %q", s)
		}
		return "{" + frag + "," + s[1:]
	})
}

// review3R4EditManifest reads manifest.json in dir, applies edit to
// its text and writes it back.
func review3R4EditManifest(t *testing.T, dir string, edit func(string) string) {
	t.Helper()
	path := filepath.Join(dir, "manifest.json")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	if err := os.WriteFile(path, []byte(edit(string(b))), 0o644); err != nil {
		t.Fatalf("write manifest.json: %v", err)
	}
}

// review3R4AssertArgs is the lead's exact assert invocation.
func review3R4AssertArgs(dir string) []string {
	return []string{"assert", "--require", "logs", "--nonempty", "-e", "SELECT row_order FROM logs", dir}
}

// review3R4RequireExit2NoSummary runs argv through BOTH the built
// binary (subprocess) and the in-process adapter and asserts exit 2
// with no assertion summary on stdout from either.
func review3R4RequireExit2NoSummary(t *testing.T, argv ...string) (subprocessStderr, inProcessStderr string) {
	t.Helper()
	_, subStderr := fix34RequireExit2NoSummary(t, argv...)
	code, stdout, stderr := runCLI(t, argv...)
	if code != 2 {
		t.Errorf("in-process dtel-sql %v: exit = %d, want 2; stdout %q stderr %q", argv, code, stdout, stderr)
	}
	if strings.Contains(stdout, `"passed"`) || strings.Contains(stdout, `"expect"`) {
		t.Errorf("in-process dtel-sql %v: exit 2 but stdout carries an assertion summary: %q", argv, stdout)
	}
	return subStderr, stderr
}

// TestReview3R4ReportCaptureVariantLeadRepro is the lead's exact R4
// reproduction (a): appending ,"Capture":"incomplete" before the
// closing brace of report.json in a fixture copy, leaving
// "capture":"complete" in place. The reference dtel report exits 2
// with "capture":"incomplete" (case-insensitive struct matching, last
// value wins); the unfixed CLI exited 0 with rows "3" passed true.
// Both orderings (variant after and before the canonical key) must now
// exit 2 with no success summary.
func TestReview3R4ReportCaptureVariantLeadRepro(t *testing.T) {
	for _, ordering := range []string{"appended after canonical", "prepended before canonical"} {
		t.Run(ordering, func(t *testing.T) {
			dir := portCLICopyFixture(t, "sealed-logs-spans-metrics")
			if ordering == "appended after canonical" {
				review3R4AppendReport(t, dir, `"Capture":"incomplete"`)
			} else {
				review3R4PrependReport(t, dir, `"Capture":"incomplete"`)
			}
			subStderr, inStderr := review3R4RequireExit2NoSummary(t, review3R4AssertArgs(dir)...)
			for name, stderr := range map[string]string{"subprocess": subStderr, "in-process": inStderr} {
				if !strings.Contains(stderr, `"Capture"`) {
					t.Errorf("%s: stderr %q does not name the offending key \"Capture\"", name, stderr)
				}
			}
		})
	}
}

// TestReview3R4ReportHookFailedVariantLeadRepro is the lead's second
// reproduction (b): appending "HOOK_FAILED":true left the unfixed
// assertion green while the reference dtel report emitted
// hook_failed:true (its struct matching is case-insensitive). The
// fixed CLI must exit 2 with no success summary, naming the offending
// key.
func TestReview3R4ReportHookFailedVariantLeadRepro(t *testing.T) {
	for _, ordering := range []string{"appended after canonical", "prepended before canonical"} {
		t.Run(ordering, func(t *testing.T) {
			dir := portCLICopyFixture(t, "sealed-logs-spans-metrics")
			if ordering == "appended after canonical" {
				review3R4AppendReport(t, dir, `"HOOK_FAILED":true`)
			} else {
				review3R4PrependReport(t, dir, `"HOOK_FAILED":true`)
			}
			subStderr, inStderr := review3R4RequireExit2NoSummary(t, review3R4AssertArgs(dir)...)
			for name, stderr := range map[string]string{"subprocess": subStderr, "in-process": inStderr} {
				if !strings.Contains(stderr, `"HOOK_FAILED"`) {
					t.Errorf("%s: stderr %q does not name the offending key \"HOOK_FAILED\"", name, stderr)
				}
			}
		})
	}
}

// TestReview3R4ReportCaseVariantBattery pins the recognized-field rule
// at the validateReport level: EVERY noncanonical case variant of a
// recognized control field - required fields and optional failure
// flags alike - is rejected before map decoding, in both orderings,
// whether or not the canonical key is also present. On the unfixed
// tree every one of these validated cleanly (exact-name map lookups
// never saw the variant).
func TestReview3R4ReportCaseVariantBattery(t *testing.T) {
	// baseReport is a fully valid report for a one-log scratch run, as
	// raw text so the variants can be placed by hand.
	newRun := func(t *testing.T) (dir, base string) {
		t.Helper()
		dir = writeScratchRun(t, map[string]string{
			"log": logLine("1797076800000000001", `,"sev":"ERROR"`),
		}, []string{"log"})
		base = fmt.Sprintf(`{"version":1,"id":"scratchrun","directory":%q,"started":"2026-12-29T00:00:00Z","finished":"2026-12-29T00:00:01Z","duration_ms":1,"exit_code":null,"capture":"complete","logs":1,"spans":0,"metrics":0,"rejected_requests":0}`, dir)
		return dir, base
	}
	// variants covers required fields, counts, the optional failure
	// flags and the optional string fields - the whole recognized set.
	variants := []struct {
		frag string
		key  string
	}{
		{`"Capture":"incomplete"`, "Capture"},
		{`"CAPTURE":"complete"`, "CAPTURE"},
		{`"Hook_Failed":true`, "Hook_Failed"},
		{`"HOOK_FAILED":true`, "HOOK_FAILED"},
		{`"SUPERVISION_FAILED":true`, "SUPERVISION_FAILED"},
		{`"Interrupted_By":2`, "Interrupted_By"},
		{`"Version":1`, "Version"},
		{`"ID":"x"`, "ID"},
		{`"Directory":"d"`, "Directory"},
		{`"Started":"2026-12-29T00:00:00Z"`, "Started"},
		{`"FINISHED":"2026-12-29T00:00:01Z"`, "FINISHED"},
		{`"Duration_Ms":1`, "Duration_Ms"},
		{`"EXIT_CODE":null`, "EXIT_CODE"},
		{`"Logs":1`, "Logs"},
		{`"SPANS":0`, "SPANS"},
		{`"Metrics":0`, "Metrics"},
		{`"Rejected_Requests":0`, "Rejected_Requests"},
		{`"Parent_Id":"p"`, "Parent_Id"},
		{`"OTLP_SHA256":"abc"`, "OTLP_SHA256"},
	}
	for _, tc := range variants {
		for _, ordering := range []string{"after", "before"} {
			t.Run(tc.key+" "+ordering+" canonical", func(t *testing.T) {
				dir, base := newRun(t)
				var doc string
				if ordering == "after" {
					doc = strings.TrimSuffix(base, "}") + "," + tc.frag + "}"
				} else {
					doc = "{" + tc.frag + "," + base[1:]
				}
				writeRawReport(t, dir, doc)
				_, err := validateReport(dir)
				if err == nil {
					t.Fatalf("validateReport accepted the noncanonical variant %s (%s ordering), want an error", tc.frag, ordering)
				}
				if !strings.Contains(err.Error(), `"`+tc.key+`"`) {
					t.Errorf("error %q does not name the offending key %q", err.Error(), tc.key)
				}
			})
		}
	}
	// A variant that is the ONLY spelling of a required field (no
	// canonical key present) is still rejected as a noncanonical
	// spelling - not silently reinterpreted and not merely reported as
	// a missing field.
	t.Run("Capture as the only spelling of capture", func(t *testing.T) {
		dir, base := newRun(t)
		doc := strings.Replace(base, `"capture":"complete"`, `"Capture":"complete"`, 1)
		writeRawReport(t, dir, doc)
		_, err := validateReport(dir)
		if err == nil {
			t.Fatal("validateReport accepted \"Capture\" as the only spelling of the capture field")
		}
		if !strings.Contains(err.Error(), `"Capture"`) {
			t.Errorf("error %q does not name the offending key \"Capture\"", err.Error())
		}
	})
}

// TestReview3R4ReportExtensionKeysStayLegal pins the positive side of
// the report rule: unrelated extension keys in ANY case are not
// rejected, a same-value exact duplicate stays legal, and the existing
// exact-name conflicting-duplicate guard still fires. These pass on
// both the unfixed and the fixed tree.
func TestReview3R4ReportExtensionKeysStayLegal(t *testing.T) {
	newRun := func(t *testing.T) (dir, base string) {
		t.Helper()
		dir = writeScratchRun(t, map[string]string{
			"log": logLine("1797076800000000001", `,"sev":"ERROR"`),
		}, []string{"log"})
		base = fmt.Sprintf(`{"version":1,"id":"scratchrun","directory":%q,"started":"2026-12-29T00:00:00Z","finished":"2026-12-29T00:00:01Z","duration_ms":1,"exit_code":null,"capture":"complete","logs":1,"spans":0,"metrics":0,"rejected_requests":0}`, dir)
		return dir, base
	}
	legal := []struct {
		name string
		frag string
	}{
		{"unknown extension key", `"future_field":42`},
		{"unknown extension key upper case", `"FUTURE_FIELD":42`},
		{"unknown extension key mixed case", `"Future_Field":42`},
		{"unknown key containing a recognized name", `"xcapturex":1`},
		{"unknown key fold-similar to a recognized name", `"captures":1`},
		{"same-value exact duplicate stays legal", `"capture":"complete","capture":"complete"`},
	}
	for _, tc := range legal {
		t.Run(tc.name, func(t *testing.T) {
			dir, base := newRun(t)
			writeRawReport(t, dir, strings.TrimSuffix(base, "}")+","+tc.frag+"}")
			if _, err := validateReport(dir); err != nil {
				t.Errorf("validateReport rejected legal evidence (%s): %v", tc.name, err)
			}
		})
	}
	// The pre-existing exact-name duplicate guard is untouched.
	t.Run("conflicting exact duplicate still rejected", func(t *testing.T) {
		dir, base := newRun(t)
		doc := strings.Replace(base, `"capture":"complete"`, `"capture":"incomplete","capture":"complete"`, 1)
		writeRawReport(t, dir, doc)
		_, err := validateReport(dir)
		if err == nil || !strings.Contains(err.Error(), "duplicate key") {
			t.Errorf("error = %v, want the existing duplicate-key refusal", err)
		}
	})
}

// TestReview3R4SealConflictingDuplicateLeadRepro is the reviewer's
// seal reproduction (c1): replacing the log seal's "bytes":280 with
// "bytes":281,"bytes":280 in a fixture copy. Map decoding silently
// reduced the conflict to its last value (280, the real size), so the
// unfixed CLI passed; the fixed CLI must exit 2 with no success
// summary on both the assert and the query command.
func TestReview3R4SealConflictingDuplicateLeadRepro(t *testing.T) {
	dir := portCLICopyFixture(t, "sealed-logs-spans-metrics")
	review3R4EditManifest(t, dir, func(s string) string {
		return strings.Replace(s, `"bytes":280`, `"bytes":281,"bytes":280`, 1)
	})
	subStderr, inStderr := review3R4RequireExit2NoSummary(t, review3R4AssertArgs(dir)...)
	for name, stderr := range map[string]string{"subprocess": subStderr, "in-process": inStderr} {
		if !strings.Contains(stderr, "bytes") {
			t.Errorf("%s: stderr %q does not name the seal defect", name, stderr)
		}
	}
	// The query command shares OpenRun, so it refuses the same evidence.
	code, stdout, stderr := runSubprocess(t, "query", "-e", "SELECT row_order FROM logs", dir)
	if code != 2 {
		t.Errorf("query on conflicting-duplicate seal: exit %d, want 2; stdout %q stderr %q", code, stdout, stderr)
	}
}

// TestReview3R4SealCaseAliasLeadRepro is the reviewer's seal
// reproduction (c2): replacing the log seal's "bytes":280 with
// "bytes":280,"BYTES":281. The exact-name lookup saw only "bytes" and
// the unfixed CLI passed; the alias is ambiguous under dtel's
// case-insensitive struct matching and must now be rejected in both
// orderings.
func TestReview3R4SealCaseAliasLeadRepro(t *testing.T) {
	for _, tc := range []struct {
		name    string
		old     string
		new     string
		wantKey string
	}{
		{"alias after canonical", `"bytes":280`, `"bytes":280,"BYTES":281`, "BYTES"},
		{"alias before canonical", `"bytes":280`, `"BYTES":281,"bytes":280`, "BYTES"},
		{"mixed-case alias", `"bytes":280`, `"bytes":280,"Bytes":281`, "Bytes"},
		{"index_sha256 alias", `"index_sha256":"15a6`, `"INDEX_SHA256":"x","index_sha256":"15a6`, "INDEX_SHA256"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := portCLICopyFixture(t, "sealed-logs-spans-metrics")
			review3R4EditManifest(t, dir, func(s string) string {
				if !strings.Contains(s, tc.old) {
					t.Fatalf("manifest does not contain %q: %s", tc.old, s)
				}
				return strings.Replace(s, tc.old, tc.new, 1)
			})
			subStderr, inStderr := review3R4RequireExit2NoSummary(t, review3R4AssertArgs(dir)...)
			for name, stderr := range map[string]string{"subprocess": subStderr, "in-process": inStderr} {
				if !strings.Contains(stderr, `"`+tc.wantKey+`"`) {
					t.Errorf("%s: stderr %q does not name the offending key %q", name, stderr, tc.wantKey)
				}
			}
		})
	}
}

// TestReview3R4ManifestConflictingDuplicate pins the manifest-level
// half of the seal rule: a signal key appearing twice with DIFFERENT
// seal values is rejected before map decoding (the unfixed tree
// silently kept the last value and passed).
func TestReview3R4ManifestConflictingDuplicate(t *testing.T) {
	dir := portCLICopyFixture(t, "sealed-logs-spans-metrics")
	// Duplicate the "log" entry with a different index_sha256: the
	// last value alone would still be a valid seal, so the unfixed
	// tree accepted the conflict.
	review3R4EditManifest(t, dir, func(s string) string {
		return strings.Replace(s, `,"metric":`, `,"log":{"bytes":280,"index_sha256":"deadbeef"},"metric":`, 1)
	})
	review3R4RequireExit2NoSummary(t, review3R4AssertArgs(dir)...)
}

// TestReview3R4SealPositiveControls pins the seal rules that must
// survive the hardening, each on a fixture copy through the built
// binary: the unmodified fixture still queries green, unknown
// extension fields in any case stay legal, a same-value duplicate
// stays legal, and an unknown signal key in any case does not change
// exact signal membership (the manifest simply does not list "log").
func TestReview3R4SealPositiveControls(t *testing.T) {
	t.Run("unmodified fixture stays green", func(t *testing.T) {
		dir := portCLICopyFixture(t, "sealed-logs-spans-metrics")
		code, stdout, stderr := runSubprocess(t, review3R4AssertArgs(dir)...)
		if code != 0 || !strings.Contains(stdout, `"passed":true`) {
			t.Errorf("unmodified fixture: exit %d stdout %q stderr %q, want exit 0 passed", code, stdout, stderr)
		}
	})
	t.Run("unknown seal extension field in any case stays legal", func(t *testing.T) {
		for _, frag := range []string{`"future_field":1`, `"FUTURE_FIELD":1`} {
			dir := portCLICopyFixture(t, "sealed-logs-spans-metrics")
			review3R4EditManifest(t, dir, func(s string) string {
				return strings.Replace(s, `"bytes":280`, `"bytes":280,`+frag, 1)
			})
			code, stdout, stderr := runSubprocess(t, review3R4AssertArgs(dir)...)
			if code != 0 {
				t.Errorf("extension field %s: exit %d, want 0; stdout %q stderr %q", frag, code, stdout, stderr)
			}
		}
	})
	t.Run("same-value seal duplicate stays legal", func(t *testing.T) {
		dir := portCLICopyFixture(t, "sealed-logs-spans-metrics")
		review3R4EditManifest(t, dir, func(s string) string {
			return strings.Replace(s, `"bytes":280`, `"bytes":280,"bytes":280`, 1)
		})
		code, stdout, stderr := runSubprocess(t, review3R4AssertArgs(dir)...)
		if code != 0 {
			t.Errorf("same-value duplicate: exit %d, want 0; stdout %q stderr %q", code, stdout, stderr)
		}
	})
	t.Run("unknown signal key in any case keeps exact membership", func(t *testing.T) {
		// "LOG" is not the signal "log": membership stays an exact-name
		// match, so the log signal is unlisted and the assert fails
		// count reconciliation (exit 2) - but OpenRun itself accepts
		// the unknown key, exactly as before the fix.
		dir := portCLICopyFixture(t, "sealed-logs-spans-metrics")
		review3R4EditManifest(t, dir, func(s string) string {
			return strings.Replace(s, `"log":`, `"LOG":`, 1)
		})
		code, _, _ := runSubprocess(t, review3R4AssertArgs(dir)...)
		if code != 2 {
			t.Errorf("unknown signal key LOG: exit %d, want 2 (log unlisted, count reconciliation fails)", code)
		}
	})
}
