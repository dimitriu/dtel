package dtelsql

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

// Card 27 (direction chain step 4, first half; doc/13-join-proposal.md
// delivery step 2): candidate pipeline tests - the candidate input
// abstraction (value(ref) routing, missing-side NULL), the
// nextCandidate/nextPassing factoring (capture order, row_order, line
// tracking, WHERE filtering, EOF, the reused-candidate contract), and
// the lookup side routing that lands ISSUE 4's candidate-pair half.
// Result equivalence with the pre-refactor code is proven by the whole
// existing suite plus the explicit before/after harness run recorded in
// doc/07 (D103+); the LEAD-A0 benchmark gate is recorded there too.

// pipelineTestLines builds n log lines with distinct ts values (sev
// present except on every third row) for the white-box pipeline tests.
func pipelineTestLines(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, `{"v":1,"signal":"log","ts":"%d","res":{},"attr":{}`, 1797076800000000001+int64(i))
		if i%3 != 0 {
			b.WriteString(`,"sev":"ERROR"`)
		}
		fmt.Fprintf(&b, `,"body":"row %d"`, i)
		b.WriteString("}\n")
	}
	return b.String()
}

// TestPipelineCandidateValue pins the candidate input abstraction
// (card 27): value(ref) routes the ref's side to that side's record, a
// missing record on the side reads SQL NULL (the NULL-extended JOIN
// partner seam for card 28), and an out-of-range side is an internal
// error, never a panic.
func TestPipelineCandidateValue(t *testing.T) {
	logRec := &logRecord{runID: "t", order: 1, line: 7, value: map[string]any{"sev": "ERROR"}}
	spanRec := &spanRecord{runID: "t", order: 2, line: 9, value: map[string]any{"status": "OK"}}
	left := ref{side: 0, name: "sev"}
	right := ref{side: 1, name: "status"}

	// Ordinary scan: slot 0 only.
	c := &candidate{recs: [2]record{logRec}, line: 7}
	if v, err := c.value(left); err != nil || v != "ERROR" {
		t.Errorf("slot-0 value = %v, %v; want ERROR, nil", v, err)
	}
	// Missing right record -> SQL NULL for every right reference.
	if v, err := c.value(right); err != nil || v != nil {
		t.Errorf("missing right value = %v, %v; want nil, nil", v, err)
	}
	// ON pair: each side reads its own record.
	pair := &candidate{recs: [2]record{logRec, spanRec}, line: 7}
	if v, err := pair.value(right); err != nil || v != "OK" {
		t.Errorf("pair right value = %v, %v; want OK, nil", v, err)
	}
	if v, err := pair.value(left); err != nil || v != "ERROR" {
		t.Errorf("pair left value = %v, %v; want ERROR, nil", v, err)
	}
	// Out-of-range side: a clean internal error, not a panic.
	if _, err := (&candidate{}).value(ref{side: 2, name: "sev"}); err == nil ||
		!strings.Contains(err.Error(), "internal error") {
		t.Errorf("out-of-range side: err = %v, want an internal error", err)
	}
	if _, err := (&candidate{}).value(ref{side: -1, name: "sev"}); err == nil {
		t.Errorf("negative side: err = nil, want an internal error")
	}
}

// TestPipelineNextCandidateNextPassing pins the factored loops
// (card 27): nextCandidate yields records in capture order with dense
// row_order and physical line tracking, nextPassing filters through
// WHERE in exactly one place, EOF is exact, and the candidate struct
// is REUSED across calls (the pointer is identical while the slot-0
// record is fresh per row) - the contract that forbids callers to
// retain it.
func TestPipelineNextCandidateNextPassing(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": pipelineTestLines(6)})
	conn := &Conn{dir: dir}

	// No WHERE: every row passes, in capture order.
	p, err := planQuery("SELECT row_order, sev FROM logs")
	if err != nil {
		t.Fatalf("planQuery: %v", err)
	}
	rows, err := conn.execute(context.Background(), p, nil)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	r := rows.(*Rows)
	defer r.Close()
	var first *candidate
	var firstRec record
	for want := int64(1); want <= 6; want++ {
		cand, err := r.nextPassing()
		if err != nil {
			t.Fatalf("nextPassing row %d: %v", want, err)
		}
		if cand != &r.cand {
			t.Fatalf("row %d: candidate pointer %p is not the reused &r.cand %p", want, cand, &r.cand)
		}
		if want == 1 {
			first = cand
			firstRec = cand.recs[0]
		} else if cand.recs[0] == firstRec {
			t.Errorf("row %d: slot-0 record was reused (want a fresh record per row)", want)
		}
		if cand.recs[1] != nil {
			t.Errorf("row %d: slot 1 set on an ordinary scan", want)
		}
		if cand.line != int(want) {
			t.Errorf("row %d: line = %d, want %d", want, cand.line, want)
		}
		v, err := cand.value(ref{side: 0, name: "row_order"})
		if err != nil || v != want {
			t.Errorf("row %d: row_order = %v, %v", want, v, err)
		}
	}
	if _, err := r.nextPassing(); !errors.Is(err, io.EOF) {
		t.Errorf("after last row: err = %v, want io.EOF", err)
	}
	if _, err := r.nextPassing(); !errors.Is(err, io.EOF) {
		t.Errorf("after EOF: err = %v, want io.EOF again", err)
	}
	// The reused pointer's contents moved on: the first candidate now
	// holds the LAST row's record (why callers must not retain it).
	if first.recs[0] == firstRec {
		t.Errorf("reused candidate still holds the first record after later calls")
	}

	// WITH WHERE: nextPassing skips non-matching rows in one place.
	p2, err := planQuery("SELECT row_order FROM logs WHERE sev = 'ERROR'")
	if err != nil {
		t.Fatalf("planQuery WHERE: %v", err)
	}
	rows2, err := conn.execute(context.Background(), p2, nil)
	if err != nil {
		t.Fatalf("execute WHERE: %v", err)
	}
	r2 := rows2.(*Rows)
	defer r2.Close()
	// Lines 2,3,5,6 carry sev=ERROR (0-based i%3==0 rows - 1 and 4 -
	// have none).
	wantOrders := []int64{2, 3, 5, 6}
	for i, want := range wantOrders {
		cand, err := r2.nextPassing()
		if err != nil {
			t.Fatalf("WHERE nextPassing %d: %v", i, err)
		}
		v, err := cand.value(ref{side: 0, name: "row_order"})
		if err != nil || v != want {
			t.Errorf("WHERE row %d: row_order = %v, %v; want %d", i, v, err, want)
		}
		if cand.line != int(want) {
			t.Errorf("WHERE row %d: line = %d, want %d", i, cand.line, want)
		}
	}
	if _, err := r2.nextPassing(); !errors.Is(err, io.EOF) {
		t.Errorf("WHERE after last match: err = %v, want io.EOF", err)
	}
	// row_order counts SCANNED rows (6), not emitted ones (4).
	if r2.order != 6 {
		t.Errorf("scanned row_order = %d, want 6", r2.order)
	}
}

// TestPipelineLookupSideRouting pins the card-30 lookup routing through
// the candidate input (card 27, ISSUE 4's candidate-pair half): the
// lookup's bound side selects the record, a missing side reads NULL,
// and the per-row cache still converts once per record.
func TestPipelineLookupSideRouting(t *testing.T) {
	p, err := planQuery("SELECT attr('k') FROM logs")
	if err != nil {
		t.Fatalf("planQuery: %v", err)
	}
	if len(p.proj) != 1 || p.proj[0].lookup == nil {
		t.Fatalf("projection = %+v", p.proj)
	}
	l := p.proj[0].lookup
	if l.side != 0 {
		t.Fatalf("single-source lookup side = %d, want 0", l.side)
	}
	logRec := &logRecord{runID: "t", order: 1, line: 1, value: map[string]any{
		"attr": map[string]any{"k": "v"},
	}}
	spanRec := &spanRecord{runID: "t", order: 1, line: 1, value: map[string]any{
		"attr": map[string]any{"k": "w"},
	}}
	ve := l.valueExpr()
	// Slot 0 present: the lookup reads it.
	if v, err := ve(&candidate{recs: [2]record{logRec}}, &evalCtx{}); err != nil || v != "v" {
		t.Errorf("slot-0 lookup = %v, %v; want v, nil", v, err)
	}
	// Slot 0 missing (NULL-extended left in a future RIGHT-shaped
	// world, or a hand-built candidate): NULL, no panic.
	if v, err := ve(&candidate{}, &evalCtx{}); err != nil || v != nil {
		t.Errorf("missing-side lookup = %v, %v; want nil, nil", v, err)
	}
	// A side-1 lookup (hand-built, the post-card-28 shape) reads slot
	// 1 and NULLs when slot 1 is missing - never the slot-0 record.
	l1 := &lookup{fn: lookupFuncs["attr"], side: 1, source: "s", key: "k"}
	ve1 := l1.valueExpr()
	if v, err := ve1(&candidate{recs: [2]record{logRec}}, &evalCtx{}); err != nil || v != nil {
		t.Errorf("side-1 lookup with missing right = %v, %v; want nil, nil", v, err)
	}
	if v, err := ve1(&candidate{recs: [2]record{logRec, spanRec}}, &evalCtx{}); err != nil || v != "w" {
		t.Errorf("side-1 lookup with right record = %v, %v; want w, nil", v, err)
	}
}

// TestPipelineStreamingAndOrderedAgree pins that the factored loops
// serve identical results through both modes on the same data (the
// streaming path projects the candidate directly; the ordered path
// copies keys and values into bufRow): same query with and without
// ORDER BY over a synthetic run, compared row by row.
func TestPipelineStreamingAndOrderedAgree(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": pipelineTestLines(9)})
	conn := &Conn{dir: dir}
	collect := func(q string) [][]driver.Value {
		p, err := planQuery(q)
		if err != nil {
			t.Fatalf("planQuery(%q): %v", q, err)
		}
		rows, err := conn.execute(context.Background(), p, nil)
		if err != nil {
			t.Fatalf("execute(%q): %v", q, err)
		}
		defer rows.Close()
		r := rows.(*Rows)
		var out [][]driver.Value
		dest := make([]driver.Value, len(r.cols))
		for {
			err := r.Next(dest)
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("Next(%q): %v", q, err)
			}
			row := make([]driver.Value, len(dest))
			copy(row, dest)
			out = append(out, row)
		}
		return out
	}
	stream := collect("SELECT row_order, sev FROM logs WHERE sev = 'ERROR'")
	ordered := collect("SELECT row_order, sev FROM logs WHERE sev = 'ERROR' ORDER BY row_order ASC")
	if len(stream) != len(ordered) {
		t.Fatalf("streaming %d rows vs ordered %d", len(stream), len(ordered))
	}
	for i := range stream {
		if stream[i][0] != ordered[i][0] || stream[i][1] != ordered[i][1] {
			t.Errorf("row %d: streaming %v vs ordered %v", i, stream[i], ordered[i])
		}
	}
	if len(stream) != 6 {
		t.Errorf("got %d ERROR rows, want 6", len(stream))
	}
}
