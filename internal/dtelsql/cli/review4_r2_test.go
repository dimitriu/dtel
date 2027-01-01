package sqlcli

// Review 4 (review-codex-4.txt) R2 / doc-18 ISSUE 38, harness level:
// the anchor-boundary compared key (15 hex digits plus a JSON
// newline escape, decoded length 16) must make two-hop.jq exit 5,
// which check.sh maps to harness exit 2 - without echoing the
// malformed value anywhere in stdout or stderr. On the unfixed
// tree the stub's two malformed cells match, the harness prints
// shared-key=true and the run ends 15/15 PASS (exit 0) - the
// reviewer's end-to-end false pass, reproduced here through the
// stub so it runs without the dtel binary.
//
// The negative test fails on the unfixed harness; the pass control
// passes in both.

import (
	"strings"
	"testing"
)

// TestReview4R2HarnessNewlineKey pins the jq-exit-5 -> harness-exit-2
// mapping for the anchor-boundary ID at the check.sh level, with the
// malformed value nowhere in the output.
func TestReview4R2HarnessNewlineKey(t *testing.T) {
	stub, _ := writeReview3Stub(t)
	code, stdout, stderr := runCheckSh(t, "", []string{"DTEL_SQL=" + stub, "STUB_MODE=newline-key"})
	if code != 2 {
		t.Errorf("exit = %d, want 2 (the malformed compared key is a harness error); stdout:\n%s", code, stdout)
	}
	if !strings.Contains(stdout, "jq exit 5 -> 2") {
		t.Errorf("stdout missing the jq exit 5 -> 2 mapping; stdout:\n%s", stdout)
	}
	if strings.Contains(stdout, "ok       petclinic/two-hop") {
		t.Errorf("the two-hop check passed on the malformed key; stdout:\n%s", stdout)
	}
	if strings.Contains(stdout, "final: PASS") {
		t.Errorf("the harness passed on the malformed key; stdout:\n%s", stdout)
	}
	combined := stdout + stderr
	if strings.Contains(combined, "123456789012345") {
		t.Errorf("the malformed value is echoed; stdout:\n%s\nstderr:\n%s", stdout, stderr)
	}

	// Positive control: the same stub with well-formed keys still
	// passes end to end.
	t.Run("pass-control", func(t *testing.T) {
		code, stdout, _ := runCheckSh(t, "", []string{"DTEL_SQL=" + stub, "STUB_MODE=pass"})
		if code != 0 || !strings.Contains(stdout, "final: PASS (exit 0)") {
			t.Errorf("pass control: exit = %d, want 0 with final PASS; stdout:\n%s", code, stdout)
		}
	})
}
