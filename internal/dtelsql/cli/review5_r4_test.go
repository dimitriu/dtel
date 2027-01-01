package sqlcli

// Review 5 R4 real check.sh controls. Every case starts with a fresh
// private VALID re-import of the committed capture. Reversing request
// lines or reusing a trace across phase bindings is unusable input and
// must exit 2 before any SQL check; intact ordered distinct requests
// remain positive controls. The all-phase rule is not applied to live
// single-phase selection (covered at root level).

import (
	"strings"
	"testing"
)

func TestReview5R4HarnessRequestOrderAndTraceBindings(t *testing.T) {
	for _, tc := range []struct {
		mode        string
		source      string
		wantSummary string
	}{
		{"incident", "full-capture/openobserve-incident", "== summary: 29 ok, 0 mismatch, 0 error =="},
		{"unsampled", "full-capture/openobserve-unsampled", "== summary: 13 ok, 0 mismatch, 0 error =="},
	} {
		t.Run(tc.mode+"/intact-ordered-distinct", func(t *testing.T) {
			src := fixtureDir(t, tc.source)
			run := review5CLIReimport(t, src, ".")
			code, stdout, stderr := review5CLIRunFC(t, run, tc.mode)
			if code != 0 || !strings.Contains(stdout, tc.wantSummary) {
				t.Errorf("intact ordered requests: exit %d, want 0 and %q\nstdout:\n%s\nstderr:\n%s", code, tc.wantSummary, stdout, stderr)
			}
		})

		t.Run(tc.mode+"/reversed-requests", func(t *testing.T) {
			src := fixtureDir(t, tc.source)
			run := review5CLIReimport(t, src, ".")
			review5CLIWriteRequests(t, run, src, "reverse | .[]", true)
			code, stdout, stderr := review5CLIRunFC(t, run, tc.mode)
			if code != 2 || !strings.Contains(stderr, "phase list mismatch: got") {
				t.Errorf("reversed requests: exit %d, want 2 with ordered-list error\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
			}
			review5CLIRequireNoChecks(t, stdout)
		})

		t.Run(tc.mode+"/reused-trace", func(t *testing.T) {
			src := fixtureDir(t, tc.source)
			run := review5CLIReimport(t, src, ".")
			review5CLIWriteRequests(t, run, src, ".[0].trace_id as $id | .[] | .trace_id=$id", true)
			code, stdout, stderr := review5CLIRunFC(t, run, tc.mode)
			if code != 2 || !strings.Contains(stderr, "reuses a trace_id") {
				t.Errorf("reused trace: exit %d, want 2 with distinct-trace error\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
			}
			review5CLIRequireNoChecks(t, stdout)
		})
	}
}

func TestReview5R4HarnessDuplicatePhaseKeepsSpecificError(t *testing.T) {
	src := fixtureDir(t, "full-capture/openobserve-incident")
	run := review5CLIReimport(t, src, ".")
	review5CLIWriteRequests(t, run, src, ".[1].phase=.[0].phase | .[]", true)
	code, stdout, stderr := review5CLIRunFC(t, run, "incident")
	if code != 2 || !strings.Contains(stderr, "duplicate phase name") {
		t.Errorf("duplicate phase: exit %d, want 2 with specific duplicate error\nstdout:\n%s\nstderr:\n%s", code, stdout, stderr)
	}
	review5CLIRequireNoChecks(t, stdout)
}
