package sqlcli

// Review 3 (review-codex-3.txt) R5 / doc-18 ISSUE 28, end-to-end
// through check.sh: the numeric span_id live case, the all-zero
// shared-key false pass, the long sentinel that must appear nowhere
// in stdout or stderr (with the forwarded error line byte-bounded),
// and the bound_keys omission count emitted once after the list.
//
// Every test here fails on the unfixed harness and passes after the
// fix.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestReview3R5NumericSpanIDLive is the reviewer's numeric span_id
// reproduction end to end: a requests.ndjson object with
// "span_id":7733093111111111 (a JSON number, one physical line). The
// unfixed harness rendered it through @tsv as plausible text, printed
// it and exited 1 for a missing server; the fixed harness must exit 2
// (malformed evidence) with the value nowhere in the output.
func TestReview3R5NumericSpanIDLive(t *testing.T) {
	live := portCLICopyFixture(t, "sealed-openobserve-outage")
	req := `{"phase":"outage","trace_id":"a8d4ef0127ffd8228c3b90bb2a2a63a9","span_id":7733093111111111}` + "\n"
	if err := os.WriteFile(filepath.Join(live, "requests.ndjson"), []byte(req), 0o644); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runCheckSh(t, "", []string{"DTEL_SQL=" + cliHarnessBinary(t)},
		"--live", live, "--phase", "outage")
	if code != 2 {
		t.Errorf("exit = %d, want 2 (malformed evidence); stdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	combined := stdout + stderr
	if strings.Contains(combined, "7733093111111111") {
		t.Errorf("the numeric ID appears in the output; stdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if strings.Contains(stdout, "final: PASS") || strings.Contains(stdout, "MISMATCH") {
		t.Errorf("the run was not mapped to a harness error; stdout:\n%s", stdout)
	}
}

// TestReview3R5ZeroSharedKeyEndToEnd is the reviewer's all-zero
// shared-key false pass end to end: both PetClinic query outputs carry
// 0000000000000000 as the compared key. The unfixed two-hop.jq
// returned true (exit 0) and the harness passed; the fixed harness
// maps the jq validation error 5 to exit 2.
func TestReview3R5ZeroSharedKeyEndToEnd(t *testing.T) {
	stub, _ := writeReview3Stub(t)
	code, stdout, _ := runCheckSh(t, "", []string{"DTEL_SQL=" + stub, "STUB_MODE=zero-key"})
	if code != 2 {
		t.Errorf("exit = %d, want 2 (all-zero compared key is malformed evidence); stdout:\n%s", code, stdout)
	}
	if strings.Contains(stdout, "ok       petclinic/two-hop") {
		t.Errorf("the two-hop check passed on the all-zero key; stdout:\n%s", stdout)
	}
	if !strings.Contains(stdout, "jq exit 5 -> 2") {
		t.Errorf("the jq validation error 5 is not mapped to harness exit 2; stdout:\n%s", stdout)
	}
	if strings.Contains(stdout, "0000000000000000") {
		t.Errorf("the all-zero value is echoed; stdout:\n%s", stdout)
	}
}

// TestReview3R5SentinelBounded pins the privacy and bound rules end
// to end: a query output whose compared cell carries a long sentinel
// must produce exit 2 with the sentinel nowhere in stdout or stderr
// and every printed line byte-bounded.
func TestReview3R5SentinelBounded(t *testing.T) {
	sentinel := "SENTINEL" + strings.Repeat("A", 500)
	stub, _ := writeReview3Stub(t)
	code, stdout, stderr := runCheckSh(t, "", []string{
		"DTEL_SQL=" + stub, "STUB_MODE=sentinel-row", "STUB_SENTINEL=" + sentinel,
	})
	if code != 2 {
		t.Errorf("exit = %d, want 2; stdout:\n%s", code, stdout)
	}
	combined := stdout + stderr
	if strings.Contains(combined, "SENTINEL") {
		t.Errorf("the sentinel appears in the output; stdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	for _, line := range strings.Split(combined, "\n") {
		if len(line) > 250 {
			t.Errorf("unbounded diagnostic line (%d bytes): %q", len(line), line)
		}
	}
}

// TestReview3R5BoundKeysOmissionOnce pins the bound_keys fix: with
// more compared keys than the display bound, the omission count is
// emitted ONCE after each list, not once per displayed key.
func TestReview3R5BoundKeysOmissionOnce(t *testing.T) {
	stub, _ := writeReview3Stub(t)
	code, stdout, _ := runCheckSh(t, "", []string{"DTEL_SQL=" + stub, "STUB_MODE=many-keys"})
	if code != 1 {
		t.Errorf("exit = %d, want 1 (no shared key is a mismatch); stdout:\n%s", code, stdout)
	}
	if !strings.Contains(stdout, "MISMATCH petclinic/two-hop") {
		t.Errorf("stdout missing the two-hop mismatch; stdout:\n%s", stdout)
	}
	// Two lists (writes, parents), each with 12 keys and a display
	// bound of 8: the omission line must appear exactly once per list.
	if n := strings.Count(stdout, "more (total 12)"); n != 2 {
		t.Errorf("omission count printed %d times, want exactly 2 (once per list); stdout:\n%s", n, stdout)
	}
}
