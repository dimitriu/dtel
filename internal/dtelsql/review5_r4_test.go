package dtelsql

// Review 5 R4 root units for phase_bindings_all. These small jq-only
// request objects are validator units, not real-evidence fixtures. The
// real reversed/reused request controls use fresh private re-imports in
// cmd/dtel-sql/review5_r4_test.go.

import (
	"encoding/json"
	"strings"
	"testing"
)

func review5R4Requests() []map[string]any {
	return []map[string]any{
		{"phase": "healthy", "trace_id": "11111111111111111111111111111111", "span_id": "aaaaaaaaaaaaaaaa", "correlation_id": `healthy\x`},
		{"phase": "outage", "trace_id": "22222222222222222222222222222222", "span_id": "bbbbbbbbbbbbbbbb", "correlation_id": "outage"},
		{"phase": "recovery", "trace_id": "33333333333333333333333333333333", "span_id": "cccccccccccccccc", "correlation_id": "recovery"},
	}
}

func review5R4RunBindings(t *testing.T, requests any, program string) (string, string, int) {
	t.Helper()
	input, err := json.Marshal(requests)
	if err != nil {
		t.Fatalf("marshal requests: %v", err)
	}
	phases, err := json.Marshal([]string{"healthy", "outage", "recovery"})
	if err != nil {
		t.Fatalf("marshal phases: %v", err)
	}
	return portRunJQStdin(t, string(input), "-r", "-L", portOracleDirAbs(t),
		"--argjson", "phases", string(phases), program)
}

func TestReview5R4PhaseBindingsAllUsesDirectOrderedArray(t *testing.T) {
	program := `include "ci-helpers"; phase_bindings_all(.; $phases) | .[] | render_tab_row`
	requests := review5R4Requests()
	stdout, stderr, code := review5R4RunBindings(t, requests, program)
	if code != 0 {
		t.Fatalf("intact ordered bindings: exit %d, stderr %q", code, stderr)
	}
	want := "healthy\t11111111111111111111111111111111\taaaaaaaaaaaaaaaa\thealthy\\x\n" +
		"outage\t22222222222222222222222222222222\tbbbbbbbbbbbbbbbb\toutage\n" +
		"recovery\t33333333333333333333333333333333\tcccccccccccccccc\trecovery\n"
	if stdout != want {
		t.Errorf("ordered binding bytes = %q, want %q", stdout, want)
	}

	reversed := []map[string]any{requests[2], requests[1], requests[0]}
	stdout, stderr, code = review5R4RunBindings(t, reversed, program)
	if code != 5 || stdout != "" || !strings.Contains(stderr, "phase list mismatch: got") ||
		!strings.Contains(stderr, `["recovery","outage","healthy"]`) {
		t.Errorf("reversed requests: exit %d, stdout %q, stderr %q; want ordered-list jq error", code, stdout, stderr)
	}
}

func TestReview5R4PhaseBindingsAllPreservesDuplicatePhaseError(t *testing.T) {
	requests := review5R4Requests()
	requests[1]["phase"] = "healthy"
	stdout, stderr, code := review5R4RunBindings(t, requests,
		`include "ci-helpers"; phase_bindings_all(.; $phases)`)
	if code != 5 || stdout != "" || !strings.Contains(stderr, "duplicate phase name") {
		t.Errorf("duplicate phase: exit %d, stdout %q, stderr %q; want the specific duplicate-phase error", code, stdout, stderr)
	}
}

func TestReview5R4PhaseBindingsAllRejectsReusedTraceAfterIDValidation(t *testing.T) {
	program := `include "ci-helpers"; phase_bindings_all(.; $phases)`
	requests := review5R4Requests()
	for _, request := range requests {
		request["trace_id"] = requests[0]["trace_id"]
	}
	stdout, stderr, code := review5R4RunBindings(t, requests, program)
	if code != 5 || stdout != "" || !strings.Contains(stderr, "reuses a trace_id across phase bindings") {
		t.Errorf("reused trace: exit %d, stdout %q, stderr %q; want distinct-trace jq error", code, stdout, stderr)
	}

	// A malformed ID wins over the reuse check: reuse is considered only
	// after every binding's IDs and correlation values have validated.
	requests = review5R4Requests()
	for _, request := range requests {
		request["trace_id"] = requests[0]["trace_id"]
	}
	requests[2]["span_id"] = "not-a-span"
	stdout, stderr, code = review5R4RunBindings(t, requests, program)
	if code != 5 || !strings.Contains(stderr, "malformed span_id") || strings.Contains(stderr, "reuses a trace_id") {
		t.Errorf("malformed-ID/reuse precedence: exit %d, stdout %q, stderr %q; want ID validation first", code, stdout, stderr)
	}
}

func TestReview5R4LiveSinglePhaseDoesNotApplyAllPhaseTraceRule(t *testing.T) {
	requests := review5R4Requests()
	requests[1]["trace_id"] = requests[0]["trace_id"]
	requests[2]["trace_id"] = requests[0]["trace_id"]
	stdout, stderr, code := review5R4RunBindings(t, requests,
		`include "ci-helpers"; phase_binding(.; "healthy") | render_tab_row`)
	if code != 0 {
		t.Fatalf("live single-phase selection inherited the all-phase rule: exit %d, stderr %q", code, stderr)
	}
	want := "11111111111111111111111111111111\taaaaaaaaaaaaaaaa\n"
	if stdout != want {
		t.Errorf("live single-phase binding = %q, want %q", stdout, want)
	}
}
