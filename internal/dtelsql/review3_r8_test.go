package dtelsql

// Review 3 (review-codex-3.txt) R8 / doc-18 ISSUE 31: ScanSignal lost
// cleanup on a callback panic, and the join release retained the lazy
// right record's ON key values.
//
// Card 36 replaced the deferred Close in ScanSignal (scan.go) with
// explicit returns on every exit path, so a caller recovering from a
// panic in the yield callback lost deterministic cleanup: the scanner
// (and its open data file) stayed open until garbage collection. The
// fix uses ONE defer with a named return error that joins a non-nil
// close error to the primary error (errors.Join) and lets the panic
// propagate - the deferred Close runs during the panic unwind.
//
// Required behavior pinned here:
//   - TestReview3R8ScanSignalPanicPropagates: a panic in yield
//     propagates to the caller with its original payload (ScanSignal
//     does NOT recover inside), and the normal EOF and callback-error
//     paths still return correctly (positive controls, green before
//     and after).
//   - TestReview3R8ScanSignalPanicFDFlat (linux): with the fixture
//     opened once, five ScanSignal("log", ...) calls whose yield
//     panics on row one, each recovered outside the call, must NOT
//     grow /proc/self/fd - deterministic cleanup WITHOUT waiting for
//     GC (GC is disabled during the measurement). The old explicit-
//     return code leaked one fd per call (the reviewer saw 8 -> 13).
//   - TestFix36JoinProbeClearsReferences (fix_card36_test.go,
//     extended): the join release must also clear the lazy right
//     record's keyVal (two input strings) - zeroing the whole lazy
//     record - checked at input completion BEFORE Rows.Close.
//   - review3_r8_testhooks_test.go (//go:build testhooks): with the
//     tagged close hook installed, a close error joins the primary
//     error, and on the panic path the deferred close still runs
//     while the panic propagates.
//
// The fd test and the extended join cleanup test fail on the unfixed
// tree and pass after the fix; the propagation controls pass in both.

import (
	"errors"
	"os"
	"runtime"
	"runtime/debug"
	"testing"
)

// TestReview3R8ScanSignalPanicPropagates pins that ScanSignal lets a
// callback panic propagate to the caller (it must not recover inside)
// and that the ordinary paths are unchanged: clean EOF returns nil, a
// callback error is returned as the primary error.
func TestReview3R8ScanSignalPanicPropagates(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": manyLogs(5)})
	run, err := OpenRun(dir)
	if err != nil {
		t.Fatalf("OpenRun: %v", err)
	}
	// Normal EOF: every row yielded, nil error.
	n := 0
	if err := run.ScanSignal("log", func(Row) error { n++; return nil }); err != nil {
		t.Fatalf("clean EOF ScanSignal: %v", err)
	}
	if n != 5 {
		t.Errorf("clean EOF yielded %d rows, want 5", n)
	}
	// Callback error: returned as the primary error (early return).
	primary := errors.New("yield failed (review3 r8)")
	n = 0
	err = run.ScanSignal("log", func(Row) error { n++; return primary })
	if !errors.Is(err, primary) {
		t.Errorf("callback error path: err = %v, want the primary error", err)
	}
	if n != 1 {
		t.Errorf("callback error path yielded %d rows, want 1 (early return)", n)
	}
	// Panic in yield: propagates with the original payload.
	const payload = "boom (review3 r8)"
	func() {
		defer func() {
			if r := recover(); r != payload {
				t.Errorf("recovered %v, want the original panic payload %q (ScanSignal must not recover inside)", r, payload)
			}
		}()
		_ = run.ScanSignal("log", func(Row) error { panic(payload) })
		t.Errorf("ScanSignal returned normally after a panicking yield")
	}()
}

// TestReview3R8ScanSignalPanicFDFlat is the reviewer's R8 probe as a
// test: open the fixture once, make five ScanSignal("log", ...) calls
// whose yield callback panics on row one, recover outside each call,
// and assert /proc/self/fd does NOT grow. GC is disabled during the
// measurement because the property under test is deterministic
// cleanup WITHOUT waiting for garbage collection (the old code leaked
// one fd per recovered panic until GC; the reviewer saw 8 -> 13).
func TestReview3R8ScanSignalPanicFDFlat(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skipf("fd counting reads /proc/self/fd (linux-specific); GOOS=%s", runtime.GOOS)
	}
	dir := writeRun(t, map[string]string{"log": manyLogs(5)})
	run, err := OpenRun(dir)
	if err != nil {
		t.Fatalf("OpenRun: %v", err)
	}
	fdCount := func() int {
		entries, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			t.Fatalf("read /proc/self/fd: %v", err)
		}
		return len(entries)
	}
	// Warm-up: one clean full scan so any one-time openings are done
	// before the baseline is taken.
	if err := run.ScanSignal("log", func(Row) error { return nil }); err != nil {
		t.Fatalf("warm-up ScanSignal: %v", err)
	}
	// Disable GC for the measurement window (restored by defer): the
	// assertion is that cleanup is deterministic without GC.
	oldGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(oldGC)
	before := fdCount()
	for i := 0; i < 5; i++ {
		func() {
			defer func() { _ = recover() }()
			_ = run.ScanSignal("log", func(Row) error { panic("boom (review3 r8 fd)") })
		}()
	}
	runtime.KeepAlive(run)
	after := fdCount()
	t.Logf("/proc/self/fd across five recovered panics: before=%d after=%d", before, after)
	if after > before {
		t.Errorf("/proc/self/fd grew from %d to %d across five recovered panics (want flat: deterministic scanner cleanup on the panic path, without waiting for GC)", before, after)
	}
}
