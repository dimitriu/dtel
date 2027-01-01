package dtelsql

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// Card 36 (R13) white-box tests for failAgg, the accumulator-error
// attribution helper. This file is deliberately SEPARATE from
// fix_card36_test.go: it calls the new failAgg method, so it cannot
// compile on the unfixed wave-B tree (f3ac2bc) - unlike the
// end-to-end tests there, which fail by assertion. It is verified by
// mutation checking on the fixed tree instead (doc/07 D146+).

// fix36FakeRecord is a hand-built record for the white-box failAgg
// test: it reports a preset line number.
type fix36FakeRecord struct{ line int }

func (f *fix36FakeRecord) column(name string) (driver.Value, error) { return nil, nil }
func (f *fix36FakeRecord) lineNo() int                              { return f.line }
func (f *fix36FakeRecord) attrLookup(l *lookup) (driver.Value, error) {
	return nil, fmt.Errorf("attribute lookup on a fake record")
}

// TestFix36FailAggBothPartners pins the pair-dependent case
// white-box: COUNT(*) has no bound input side (it counts pairs, not
// values), so in a join the error names BOTH partners' file, line and
// alias. It also pins the single-table control shape (ordinary
// file+line, byte-identical to the pre-fix behavior).
func TestFix36FailAggBothPartners(t *testing.T) {
	r := &Rows{srcName: "logs.ndjson.zst"}
	left := &sideWrapRecord{file: "logs.ndjson.zst", alias: "l"}
	left.record = &fix36FakeRecord{line: 3}
	right := &sideWrapRecord{file: "spans.ndjson.zst", alias: "s"}
	right.record = &fix36FakeRecord{line: 5}
	cand := &candidate{recs: [2]record{left, right}, line: 3}
	countStar := &aggSpec{kind: aggCountStar, label: "COUNT(*)"}

	err := r.failAgg(errors.New("boom (fix36)"), countStar, cand)
	msg := err.Error()
	for _, want := range []string{
		`logs.ndjson.zst: line 3 (source "l")`,
		`spans.ndjson.zst: line 5 (source "s")`,
		"boom (fix36)",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("pair-dependent error lacks %q: %v", want, msg)
		}
	}

	// Single-table control: a plain slot-0 record keeps the ordinary
	// file+line shape through cand.line.
	r2 := &Rows{srcName: "logs.ndjson.zst"}
	plain := &candidate{recs: [2]record{&fix36FakeRecord{line: 7}, nil}, line: 7}
	sumSpec := &aggSpec{kind: aggSum, label: "SUM(x)"}
	sumSpec.ident.ref = ref{side: 0, name: "x"}
	err = r2.failAgg(errors.New("boom (fix36)"), sumSpec, plain)
	if want := "dtelsql: scan logs.ndjson.zst: line 7: boom (fix36)"; err.Error() != want {
		t.Errorf("single-table error = %q, want %q", err.Error(), want)
	}
}
