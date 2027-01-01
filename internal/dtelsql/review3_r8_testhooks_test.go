//go:build testhooks

package dtelsql

// Review 3 (review-codex-3.txt) R8 / doc-18 ISSUE 31, tagged close-
// hook coverage (internal/closehook, //go:build testhooks): with the
// failing-closer hook installed, ScanSignal's single deferred Close
// must join a non-nil close error to the primary error
// (errors.Join) on every return path, and on the panic path the
// deferred close must still run while the panic propagates.
//
//   - clean EOF + close error: the close error is returned;
//   - callback error + close error: the primary error is preserved
//     and the close error is joined (errors.Is finds both);
//   - panic in yield + close error: the panic propagates with its
//     original payload AND the close hook ran exactly once (the old
//     explicit-return code never closed on this path).
//
// The panic-path assertion fails on the unfixed tree and passes after
// the fix; the EOF and callback-error assertions pass in both (they
// pin that the rewrite kept the card-36 join semantics).

import (
	"errors"
	"testing"

	"github.com/dimitriu/dtel/internal/dtelsql/closehook"
)

// TestReview3R8TaggedScanSignalCloseJoinsPrimary exercises the R8
// ScanSignal defer semantics with the tagged close hook installed.
func TestReview3R8TaggedScanSignalCloseJoinsPrimary(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": manyLogs(5)})
	run, err := OpenRun(dir)
	if err != nil {
		t.Fatalf("OpenRun: %v", err)
	}
	sentinel := errors.New("injected close failure (review3 r8 tagged)")
	prev := closehook.OnClose
	defer func() { closehook.OnClose = prev }()
	closes := 0
	closehook.OnClose = func(name string) error {
		closes++
		return sentinel
	}

	// (a) Clean EOF + close error: the close error is returned.
	closes = 0
	err = run.ScanSignal("log", func(Row) error { return nil })
	if !errors.Is(err, sentinel) {
		t.Errorf("EOF path: err = %v, want the injected close failure", err)
	}
	if closes != 1 {
		t.Errorf("EOF path: close hook ran %d times, want exactly 1", closes)
	}

	// (b) Callback error + close error: primary preserved, close
	// error joined.
	primary := errors.New("yield failed (review3 r8 tagged)")
	err = run.ScanSignal("log", func(Row) error { return primary })
	if !errors.Is(err, primary) {
		t.Errorf("callback path: primary error lost: %v", err)
	}
	if !errors.Is(err, sentinel) {
		t.Errorf("callback path: close error not joined to the primary error: %v", err)
	}

	// (c) Panic in yield + close error: the panic propagates with its
	// payload and the deferred close still ran exactly once.
	closes = 0
	const payload = "boom (review3 r8 tagged)"
	func() {
		defer func() {
			if r := recover(); r != payload {
				t.Errorf("panic path: recovered %v, want the original payload %q", r, payload)
			}
		}()
		_ = run.ScanSignal("log", func(Row) error { panic(payload) })
		t.Errorf("panic path: ScanSignal returned normally after a panicking yield")
	}()
	if closes != 1 {
		t.Errorf("panic path: close hook ran %d times, want exactly 1 (the deferred Close must run during the panic unwind)", closes)
	}
}
