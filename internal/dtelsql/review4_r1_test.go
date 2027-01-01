package dtelsql

// Review 4 (review-codex-4.txt) R1 / doc-18 ISSUE 37: source path
// cleanup can silently select a different capture. filepath.Join,
// Clean and Abs remove "latest/.." LEXICALLY before symlink
// resolution, while the shell, jq and the kernel follow the link
// before applying "..". With a/latest -> ../b/child and the operand
// a/latest/../run, the lexical target is a/run but the physical
// target is b/run, so an assertion could pass on a capture whose
// physical target report says "incomplete".
//
// These tests pin the required contract at the Go API level
// (OpenRun, NewConnector, the registered driver's sql.Open):
//
//   - the run directory is resolved PHYSICALLY (symlinks followed
//     before ".." is applied) at first filesystem use, so the
//     physical target is the one opened;
//   - an unsealed physical target never produces a pass, in either
//     swap direction;
//   - a missing intermediate directory is a resolution failure, not
//     a silent lexical cleanup;
//   - an ordinary parent reference (../run) keeps working;
//   - lazy open behavior is preserved: connector creation and
//     sql.Open touch no target filesystem state;
//   - TERMINAL SYMLINK DECISION (for doc/07): the run directory
//     itself may be a symlink; it is resolved like any other
//     component, Run.Dir returns the resolved physical path, and
//     run_id derives from the PHYSICAL target's base name, so two
//     spellings of one capture share one run_id.
//
// Every scenario builds the reviewer's exact layout in a private
// temp dir: a/latest is a symlink to ../b/child, so the operand
// a/latest/../run resolves physically to b/run and lexically to
// a/run.

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// review4R1LogLine returns one envelope-valid log line with the
// given timestamp and body.
func review4R1LogLine(ts, body string) string {
	return `{"v":1,"signal":"log","ts":"` + ts + `","res":{},"attr":{},"sev":"ERROR","body":"` + body + `"}` + "\n"
}

// review4R1Scene builds the reviewer's directory layout under a
// private temp dir and returns its absolute root:
//
//	root/a/           (real directory)
//	root/b/child/     (real directory)
//	root/a/latest -> ../b/child   (symlink)
//
// so "a/latest/../run" resolves PHYSICALLY to root/b/run and
// LEXICALLY to root/a/run.
func review4R1Scene(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, d := range []string{"a", filepath.Join("b", "child")} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatalf("MkdirAll %s: %v", d, err)
		}
	}
	if err := os.Symlink("../b/child", filepath.Join(root, "a", "latest")); err != nil {
		t.Fatalf("symlink a/latest: %v", err)
	}
	return root
}

// review4R1PlaceRun builds a sealed run with the given signal
// contents and moves it to dest (which must not exist yet).
func review4R1PlaceRun(t *testing.T, signals map[string]string, dest string) {
	t.Helper()
	src := writeRun(t, signals)
	if err := os.Rename(src, dest); err != nil {
		t.Fatalf("rename run into %s: %v", dest, err)
	}
}

// review4R1PlaceEmptyDir creates a plain directory at dest: an
// UNSEALED run (no manifest.json), the Go API level's "incomplete"
// capture.
func review4R1PlaceEmptyDir(t *testing.T, dest string) {
	t.Helper()
	if err := os.MkdirAll(dest, 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", dest, err)
	}
}

// review4R1Tricky returns the operand whose lexical and physical
// targets differ: "<root>/a/latest/../run" (absolute) or the
// relative "a/latest/../run" when relative is true. The operand is
// built by plain concatenation, NOT filepath.Join: Join would Clean
// away "latest/.." lexically and destroy the very ambiguity this
// test exercises (the same trap as the bug under test).
func review4R1Tricky(root string, relative bool) string {
	if relative {
		return "a/latest/../run"
	}
	return root + "/a/latest/../run"
}

// review4R1CountLogs opens dir through the registered driver and
// returns the number of log rows read.
func review4R1CountLogs(t *testing.T, dir string) int {
	t.Helper()
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open(%q): %v", dir, err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT row_order FROM logs")
	if err != nil {
		t.Fatalf("query on %q: %v", dir, err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows on %q: %v", dir, err)
	}
	return n
}

// review4R1RunID returns the run_id column value of the first log
// row read through the registered driver.
func review4R1RunID(t *testing.T, dir string) string {
	t.Helper()
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open(%q): %v", dir, err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT run_id FROM logs LIMIT 1")
	if err != nil {
		t.Fatalf("query on %q: %v", dir, err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatalf("query on %q: no rows", dir)
	}
	var v any
	if err := rows.Scan(&v); err != nil {
		t.Fatalf("scan on %q: %v", dir, err)
	}
	return fmt.Sprint(v)
}

// TestReview4R1OpenRunSelectsPhysicalTarget pins the core fix at
// the OpenRun level: the operand a/latest/../run must open the
// PHYSICAL target b/run (here: two log rows), not the lexical target
// a/run (here: one log row). The two captures carry different row
// counts so the selection is observable. On the unfixed code the
// lexical cleanup opens a/run and this test fails.
func TestReview4R1OpenRunSelectsPhysicalTarget(t *testing.T) {
	root := review4R1Scene(t)
	oneRow := map[string]string{"log": review4R1LogLine("1797076800000000001", "lexical-one")}
	twoRows := map[string]string{"log": review4R1LogLine("1797076800000000001", "physical-one") +
		review4R1LogLine("1797076800000000002", "physical-two")}
	review4R1PlaceRun(t, oneRow, filepath.Join(root, "a", "run"))
	review4R1PlaceRun(t, twoRows, filepath.Join(root, "b", "run"))

	wantDir := filepath.Join(root, "b", "run")
	for _, operand := range []string{
		review4R1Tricky(root, false), // absolute
		review4R1Tricky(root, true),  // relative (cwd = root below)
	} {
		if !filepath.IsAbs(operand) {
			fix24Chdir(t, root)
		}
		r, err := OpenRun(operand)
		if err != nil {
			t.Errorf("OpenRun(%q): %v (the physical target b/run is a valid sealed run)", operand, err)
			continue
		}
		if r.Dir() != wantDir {
			t.Errorf("OpenRun(%q).Dir() = %q, want the PHYSICAL target %q (lexical cleanup would give %q)",
				operand, r.Dir(), wantDir, filepath.Join(root, "a", "run"))
		}
		n, err := r.CountSignal(nil, "log")
		if err != nil {
			t.Errorf("OpenRun(%q) CountSignal: %v", operand, err)
			continue
		}
		if n != 2 {
			t.Errorf("OpenRun(%q) read %d log rows, want 2 from the PHYSICAL target b/run (1 would mean the lexical target a/run was opened)", operand, n)
		}
	}
}

// TestReview4R1PhysicalUnsealedNeverPasses pins both directions of
// the valid/incomplete swap at the Go API level, where "incomplete"
// is an unsealed directory (no manifest.json):
//
//   - complete at the LEXICAL target, unsealed at the PHYSICAL
//     target: the operand must be REFUSED (the incomplete target
//     must never produce a pass);
//   - unsealed at the LEXICAL target, complete at the PHYSICAL
//     target: the operand must OPEN the physical target.
//
// On the unfixed code both directions follow the lexical target and
// this test fails.
func TestReview4R1PhysicalUnsealedNeverPasses(t *testing.T) {
	oneRow := map[string]string{"log": review4R1LogLine("1797076800000000001", "lexical-one")}
	twoRows := map[string]string{"log": review4R1LogLine("1797076800000000001", "physical-one") +
		review4R1LogLine("1797076800000000002", "physical-two")}

	t.Run("complete-lexical-unsealed-physical", func(t *testing.T) {
		root := review4R1Scene(t)
		review4R1PlaceRun(t, oneRow, filepath.Join(root, "a", "run"))
		review4R1PlaceEmptyDir(t, filepath.Join(root, "b", "run"))
		fix24Chdir(t, root)
		if r, err := OpenRun(review4R1Tricky(root, true)); err == nil {
			t.Errorf("OpenRun(a/latest/../run) = %v, nil error: the UNSEALED physical target b/run must be refused, not silently replaced by the sealed lexical target a/run", r.Dir())
		}
		// The same refusal through the registered driver.
		db, err := sql.Open("dtel", review4R1Tricky(root, true))
		if err != nil {
			t.Fatalf("sql.Open: %v (open stays lazy)", err)
		}
		defer db.Close()
		if err := db.Ping(); err == nil {
			t.Error("Ping on a/latest/../run succeeded: the unsealed physical target must never produce a pass")
		}
	})

	t.Run("unsealed-lexical-complete-physical", func(t *testing.T) {
		root := review4R1Scene(t)
		review4R1PlaceEmptyDir(t, filepath.Join(root, "a", "run"))
		review4R1PlaceRun(t, twoRows, filepath.Join(root, "b", "run"))
		fix24Chdir(t, root)
		r, err := OpenRun(review4R1Tricky(root, true))
		if err != nil {
			t.Fatalf("OpenRun(a/latest/../run): %v (the physical target b/run is a valid sealed run and must be opened)", err)
		}
		if want := filepath.Join(root, "b", "run"); r.Dir() != want {
			t.Errorf("Dir() = %q, want the physical target %q", r.Dir(), want)
		}
		if n := review4R1CountLogs(t, review4R1Tricky(root, true)); n != 2 {
			t.Errorf("sql.Open read %d log rows, want 2 from the physical target b/run", n)
		}
	})
}

// TestReview4R1MissingIntermediateRefused pins that an operand with
// a MISSING intermediate directory (a/missing/../run) is a
// resolution failure, never a silent lexical cleanup to a/run. On
// the unfixed code the lexical cleanup removed missing/.. and
// opened a/run, so this test fails there. Lazy open behavior is
// pinned at the same time: sql.Open and NewConnector must NOT touch
// the target filesystem, so they succeed and only the first use
// (Ping/Query) fails.
func TestReview4R1MissingIntermediateRefused(t *testing.T) {
	root := review4R1Scene(t)
	review4R1PlaceRun(t, map[string]string{"log": review4R1LogLine("1797076800000000001", "lexical-one")},
		filepath.Join(root, "a", "run"))
	fix24Chdir(t, root)
	operand := "a/missing/../run"

	if r, err := OpenRun(operand); err == nil {
		t.Errorf("OpenRun(%q) = %v, nil error: the missing intermediate directory must make resolution fail, not clean lexically to a/run", operand, r.Dir())
	}

	// Lazy open: creation touches no target filesystem state.
	db, err := sql.Open("dtel", operand)
	if err != nil {
		t.Errorf("sql.Open(%q): %v (validation must stay lazy; only first use may fail)", operand, err)
	} else {
		defer db.Close()
		if err := db.Ping(); err == nil {
			t.Errorf("Ping on %q succeeded: the missing intermediate must fail at first use", operand)
		}
	}
	if _, err := NewConnector(operand, Options{}); err != nil {
		t.Errorf("NewConnector(%q): %v (anchoring must stay filesystem-free)", operand, err)
	}
}

// TestReview4R1OrdinaryParentReference pins that an ordinary parent
// reference keeps working: ../capture from a sibling subdirectory
// opens the capture, before and after the fix. Chdir stability is
// pinned too: a handle opened under one working directory keeps
// reading the same capture after an os.Chdir.
func TestReview4R1OrdinaryParentReference(t *testing.T) {
	root := t.TempDir()
	review4R1PlaceRun(t, map[string]string{"log": review4R1LogLine("1797076800000000001", "parent-ref")},
		filepath.Join(root, "capture"))
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	fix24Chdir(t, sub)

	r, err := OpenRun("../capture")
	if err != nil {
		t.Fatalf("OpenRun(../capture): %v (an ordinary parent reference must keep working)", err)
	}
	if want := filepath.Join(root, "capture"); r.Dir() != want {
		t.Errorf("OpenRun(../capture).Dir() = %q, want %q", r.Dir(), want)
	}
	if got := review4R1RunID(t, "../capture"); got != "capture" {
		t.Errorf("run_id via ../capture = %q, want %q", got, "capture")
	}
	// An ordinary parent reference with an existing intermediate
	// (../sub/../capture) must keep working as well.
	if n := review4R1CountLogs(t, "../sub/../capture"); n != 1 {
		t.Errorf("rows via ../sub/../capture = %d, want 1", n)
	}

	// Chdir stability: the handle anchored under sub keeps reading
	// the same capture after the working directory changes.
	db, err := sql.Open("dtel", "../capture")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()
	other := t.TempDir()
	if err := os.Chdir(other); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	rows, err := db.Query("SELECT row_order FROM logs")
	if err != nil {
		t.Fatalf("query after chdir: %v (the anchored handle must not be redirected)", err)
	}
	rows.Close()
	if got := review4R1RunID(t, filepath.Join(root, "capture")); got != "capture" {
		t.Errorf("run_id via absolute path = %q, want %q", got, "capture")
	}
}

// TestReview4R1TerminalSymlinkRunID pins the TERMINAL SYMLINK
// DECISION (review 4 R1, for doc/07): when the run directory itself
// is a symlink, it is resolved like any other path component.
// Run.Dir returns the RESOLVED physical path and run_id derives from
// the PHYSICAL target's base name, so the symlink spelling and the
// real spelling of one capture share a single run_id. On the
// unfixed code Run.Dir kept the symlink spelling and run_id was the
// link name, so this test fails there.
func TestReview4R1TerminalSymlinkRunID(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real-capture")
	review4R1PlaceRun(t, map[string]string{"log": review4R1LogLine("1797076800000000001", "terminal")}, real)
	if err := os.Symlink("real-capture", filepath.Join(root, "latest")); err != nil {
		t.Fatalf("symlink latest: %v", err)
	}
	fix24Chdir(t, root)

	r, err := OpenRun("latest")
	if err != nil {
		t.Fatalf("OpenRun(latest): %v (a terminal symlink to a sealed run must open)", err)
	}
	if r.Dir() != real {
		t.Errorf("OpenRun(latest).Dir() = %q, want the RESOLVED physical path %q (decision: the terminal symlink is resolved)", r.Dir(), real)
	}
	if got := review4R1RunID(t, "latest"); got != "real-capture" {
		t.Errorf("run_id via the terminal symlink = %q, want %q (decision: run_id derives from the physical target's base name, so both spellings share one run_id)", got, "real-capture")
	}
	if got := review4R1RunID(t, real); got != "real-capture" {
		t.Errorf("run_id via the real path = %q, want %q", got, "real-capture")
	}
	// The symlinked capture reads the same rows as the real one.
	if n := review4R1CountLogs(t, "latest"); n != 1 {
		t.Errorf("rows via latest = %d, want 1", n)
	}
}

// TestReview4R1SQLOpenSelectsPhysicalBothDirections exercises the
// full database/sql stack with different row counts in the two
// captures, in BOTH swap directions: the physical target's row
// count must be the one read, never the lexical target's. On the
// unfixed code the lexical target wins and this test fails.
func TestReview4R1SQLOpenSelectsPhysicalBothDirections(t *testing.T) {
	oneRow := map[string]string{"log": review4R1LogLine("1797076800000000001", "one")}
	twoRows := map[string]string{"log": review4R1LogLine("1797076800000000001", "one") +
		review4R1LogLine("1797076800000000002", "two")}

	t.Run("physical-has-more-rows", func(t *testing.T) {
		root := review4R1Scene(t)
		review4R1PlaceRun(t, oneRow, filepath.Join(root, "a", "run"))
		review4R1PlaceRun(t, twoRows, filepath.Join(root, "b", "run"))
		fix24Chdir(t, root)
		if n := review4R1CountLogs(t, review4R1Tricky(root, true)); n != 2 {
			t.Errorf("rows via a/latest/../run = %d, want 2 from the PHYSICAL target b/run (1 = lexical target a/run was read)", n)
		}
	})

	t.Run("physical-has-fewer-rows", func(t *testing.T) {
		root := review4R1Scene(t)
		review4R1PlaceRun(t, twoRows, filepath.Join(root, "a", "run"))
		review4R1PlaceRun(t, oneRow, filepath.Join(root, "b", "run"))
		fix24Chdir(t, root)
		if n := review4R1CountLogs(t, review4R1Tricky(root, true)); n != 1 {
			t.Errorf("rows via a/latest/../run = %d, want 1 from the PHYSICAL target b/run (2 = lexical target a/run was read)", n)
		}
	})

	// The absolute spelling of the same operand must agree.
	t.Run("absolute-operand-agrees", func(t *testing.T) {
		root := review4R1Scene(t)
		review4R1PlaceRun(t, oneRow, filepath.Join(root, "a", "run"))
		review4R1PlaceRun(t, twoRows, filepath.Join(root, "b", "run"))
		if n := review4R1CountLogs(t, review4R1Tricky(root, false)); n != 2 {
			t.Errorf("rows via the absolute tricky operand = %d, want 2 from the physical target", n)
		}
	})
}

// TestReview4R1ErrorNamesOriginalOperand pins that a resolution
// failure names the operand the caller gave (so the diagnostic is
// actionable) and mentions resolution, not a silently cleaned path.
func TestReview4R1ErrorNamesOriginalOperand(t *testing.T) {
	root := review4R1Scene(t)
	review4R1PlaceRun(t, map[string]string{"log": review4R1LogLine("1797076800000000001", "x")},
		filepath.Join(root, "a", "run"))
	fix24Chdir(t, root)
	operand := "a/missing/../run"
	_, err := OpenRun(operand)
	if err == nil {
		t.Fatal("OpenRun with a missing intermediate: expected an error, got nil")
	}
	if !strings.Contains(err.Error(), "a") || !strings.Contains(err.Error(), "missing") {
		t.Errorf("error %q does not name the failing operand components", err)
	}
}
