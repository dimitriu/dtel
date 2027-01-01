package dtelsql

// Review 3 R7 white-box pins for the new failEval helper. This file is
// deliberately SEPARATE from review3_r7_test.go: it calls failEval, so
// it cannot compile on the unfixed tree (wave-4 code e7fd97f) - exactly the
// convention of fix_card36_failagg_test.go for failAgg. It is verified
// by the before/after mutation run recorded in the wave report: the
// behavior tests in review3_r7_test.go fail on the unfixed tree, and
// this file compiles and passes only after the fix lands.

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// TestReview3R7FailEvalWhiteBox pins the new failEval helper
// white-box, mirroring TestFix36FailAggBothPartners: the pair-dependent
// format names both partners, an already side-wrapped error passes
// through unwrapped, and the single-table control keeps the ordinary
// file+line shape.
func TestReview3R7FailEvalWhiteBox(t *testing.T) {
	r := &Rows{srcName: "logs.ndjson.zst"}
	left := &sideWrapRecord{file: "logs.ndjson.zst", alias: "l"}
	left.record = &fix36FakeRecord{line: 3}
	right := &sideWrapRecord{file: "spans.ndjson.zst", alias: "s"}
	right.record = &fix36FakeRecord{line: 2}
	cand := &candidate{recs: [2]record{left, right}, line: 3}

	// Pair-dependent: both partners named, in slot order.
	err := r.failEval(errors.New("boom (r7)"), cand)
	msg := err.Error()
	for _, want := range []string{
		`logs.ndjson.zst: line 3 (source "l")`,
		`spans.ndjson.zst: line 2 (source "s")`,
		"boom (r7)",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("pair-dependent error lacks %q: %v", want, msg)
		}
	}
	if !strings.HasPrefix(msg, "dtelsql: scan logs.ndjson.zst: line 3 (source \"l\") and spans.ndjson.zst: line 2 (source \"s\"): ") {
		t.Errorf("pair-dependent error has wrong shape: %q", msg)
	}

	// An already side-wrapped conversion error passes through
	// unwrapped (never re-wrapped with the slot-0 context).
	r2 := &Rows{srcName: "logs.ndjson.zst"}
	wrapped := &sideError{fmt.Errorf("dtelsql: scan spans.ndjson.zst: line 2 (source \"s\"): conversion boom")}
	err = r2.failEval(wrapped, cand)
	if err.Error() != "dtelsql: scan spans.ndjson.zst: line 2 (source \"s\"): conversion boom" {
		t.Errorf("side-wrapped error was re-wrapped: %q", err.Error())
	}

	// Single-table control: a plain slot-0 record keeps the ordinary
	// file+line shape through cand.line.
	r3 := &Rows{srcName: "logs.ndjson.zst"}
	plain := &candidate{recs: [2]record{&fix36FakeRecord{line: 7}, nil}, line: 7}
	err = r3.failEval(errors.New("boom (r7)"), plain)
	if want := "dtelsql: scan logs.ndjson.zst: line 7: boom (r7)"; err.Error() != want {
		t.Errorf("single-table error = %q, want %q", err.Error(), want)
	}
}
