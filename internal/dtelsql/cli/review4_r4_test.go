package sqlcli

// Review 4 (review-codex-4.txt) R4 / doc-18 ISSUE 40: successful but
// malformed command output must not be accepted as evidence. The
// shipped binary produces correct summaries; these cases drive the
// harness with the review-3 stub whose summary (or the jq
// executable) is deliberately malformed:
//
//   (a) a summary {"expect":"nonempty","rows":"0\n","passed":true}
//       passed the old numeric regex ^(0|[1-9][0-9]*)$ (jq's $
//       anchor accepts the position before a final newline) while
//       .rows == "0" was false - the reviewer observed rows=0 on
//       positive checks and a final 15/15 PASS;
//   (b) two copies of a valid summary separated by a space on ONE
//       physical line passed the line check and jq processed both
//       texts (two printed counts, exit 0);
//   (c) with JQ=/bin/true the reviewer got exit 0 and
//       shared-key=true despite no comparison output.
//
// Required behavior pinned here: the small summary is slurped and
// EXACTLY ONE parsed object is demanded; rows is exactly "0" or a
// nonempty string of ASCII digits beginning with 1-9, rejecting any
// non-digit anywhere; the validator must emit exactly one count; the
// two-hop success branch requires the literal true; the status and
// expectation consistency checks are unchanged.
//
// Every negative subtest fails on the unfixed harness (exit 0 with a
// final PASS); the positive controls pass in both.

import (
	"strings"
	"testing"
)

// TestReview4R4WrapperOutputValidation is the R4 negative-control
// suite: (a), (b) and (c) through check.sh with the scripted stub.
func TestReview4R4WrapperOutputValidation(t *testing.T) {
	stub, _ := writeReview3Stub(t)

	// (a) A trailing LF inside the rows string: numerically valid for
	// the old regex, unequal to "0" as text.
	t.Run("a-trailing-lf-rows", func(t *testing.T) {
		code, stdout, _ := runCheckSh(t, "", []string{"DTEL_SQL=" + stub, "STUB_MODE=lf-rows"})
		if code != 2 {
			t.Errorf("exit = %d, want 2 (a rows string with a non-digit is not a canonical count); stdout:\n%s", code, stdout)
		}
		if !strings.Contains(stdout, "invalid assert output") {
			t.Errorf("stdout missing the invalid-summary refusal; stdout:\n%s", stdout)
		}
		if strings.Contains(stdout, "final: PASS") {
			t.Errorf("the harness passed on the trailing-LF summary; stdout:\n%s", stdout)
		}
	})

	// (b) Two valid summaries on one physical line: the old line check
	// passed and jq printed two counts.
	t.Run("b-two-summaries-one-line", func(t *testing.T) {
		code, stdout, _ := runCheckSh(t, "", []string{"DTEL_SQL=" + stub, "STUB_MODE=two-summaries"})
		if code != 2 {
			t.Errorf("exit = %d, want 2 (exactly one parsed summary object is required); stdout:\n%s", code, stdout)
		}
		if !strings.Contains(stdout, "invalid assert output") {
			t.Errorf("stdout missing the invalid-summary refusal; stdout:\n%s", stdout)
		}
		if strings.Contains(stdout, "final: PASS") {
			t.Errorf("the harness passed on the doubled summary; stdout:\n%s", stdout)
		}
	})

	// (c) A misconfigured jq wrapper that prints nothing and exits 0:
	// no comparison output can pass as shared-key=true, and no
	// validator emission can pass as a count.
	t.Run("c-jq-true-pass-stub", func(t *testing.T) {
		code, stdout, _ := runCheckSh(t, "", []string{"DTEL_SQL=" + stub, "STUB_MODE=pass", "JQ=/bin/true"})
		if code != 2 {
			t.Errorf("exit = %d, want 2 (a wrapper that prints nothing is not evidence); stdout:\n%s", code, stdout)
		}
		if strings.Contains(stdout, "shared-key=true") {
			t.Errorf("shared-key=true was printed with no comparison output; stdout:\n%s", stdout)
		}
		if strings.Contains(stdout, "final: PASS") {
			t.Errorf("the harness passed with JQ=/bin/true; stdout:\n%s", stdout)
		}
	})

	// (c) The reviewer's exact case: the many-keys stub (disjoint keys,
	// a real mismatch under ordinary jq) with JQ=/bin/true used to
	// return 0 and print shared-key=true.
	t.Run("c-jq-true-many-keys", func(t *testing.T) {
		code, stdout, _ := runCheckSh(t, "", []string{"DTEL_SQL=" + stub, "STUB_MODE=many-keys", "JQ=/bin/true"})
		if code != 2 {
			t.Errorf("exit = %d, want 2; stdout:\n%s", code, stdout)
		}
		if strings.Contains(stdout, "shared-key=true") {
			t.Errorf("shared-key=true was printed with no comparison output; stdout:\n%s", stdout)
		}
		if strings.Contains(stdout, "final: PASS") {
			t.Errorf("the harness passed with JQ=/bin/true; stdout:\n%s", stdout)
		}
	})

	// Positive controls: the same stubs under a real jq keep their
	// documented outcomes.
	t.Run("control-pass-real-jq", func(t *testing.T) {
		code, stdout, _ := runCheckSh(t, "", []string{"DTEL_SQL=" + stub, "STUB_MODE=pass"})
		if code != 0 || !strings.Contains(stdout, "final: PASS (exit 0)") {
			t.Errorf("pass control: exit = %d, want 0 with final PASS; stdout:\n%s", code, stdout)
		}
		if !strings.Contains(stdout, "ok       petclinic/two-hop rows=shared-key=true") {
			t.Errorf("pass control: the two-hop shared key is missing; stdout:\n%s", stdout)
		}
	})
	t.Run("control-many-keys-real-jq", func(t *testing.T) {
		code, stdout, _ := runCheckSh(t, "", []string{"DTEL_SQL=" + stub, "STUB_MODE=many-keys"})
		if code != 1 || !strings.Contains(stdout, "MISMATCH petclinic/two-hop") {
			t.Errorf("many-keys control: exit = %d, want 1 with the two-hop mismatch; stdout:\n%s", code, stdout)
		}
	})
}
