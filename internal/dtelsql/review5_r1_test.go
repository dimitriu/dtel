package dtelsql

// Review 5 (review-codex-5.txt) R1: relative CLI operands can still
// select the wrong capture, and the physical resolution can bypass
// directory search permission. The review's two path controls for the
// shared anchor-first resolver (ResolveRunDir, run.go):
//
//   - logical-PWD capture swap: with a/latest -> ../b/child and the
//     process working directory reached through `cd -L a/latest`
//     (logical PWD a/latest, physical cwd b/child), the operand
//     ../run must resolve to the PHYSICAL target b/run - the one the
//     kernel, the shell and jq select - in both swap directions;
//   - blocked/.. permission bypass: with a/blocked mode 000 the
//     kernel refuses stat a/blocked/../run (EACCES: resolving ".."
//     requires search permission on blocked), so OpenRun, Ping and
//     Query must refuse the operand instead of letting
//     filepath.EvalSymlinks discard ".." without testing search
//     permission and silently open a/run.
//
// These tests pin the contract at the Go API level (OpenRun, Ping,
// Query, NewConnector, ResolveRunDir). The CLI-level reproductions
// (built binary in subprocesses with an explicit logical PWD, and the
// check.sh newline-path handoff) live in
// cmd/dtel-sql/review5_r1_test.go.
//
// Every scenario builds private directories under t.TempDir; no
// committed capture is modified.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestReview5R1ResolveRunDirContract pins the shared resolver's
// basic contract directly: the empty operand is rejected by the one
// shared validator, an ordinary relative operand anchors and
// resolves, the tricky a/latest/../run operand resolves PHYSICALLY
// (both spellings), a terminal symlink resolves to its target, an
// ordinary parent reference keeps working, and a missing
// intermediate component is refused.
func TestReview5R1ResolveRunDirContract(t *testing.T) {
	// Empty operand: the same error every other entry point returns
	// (errEmptyRunDir via validateRunDir; empty-DSN behavior
	// preserved).
	if _, err := ResolveRunDir(""); !errors.Is(err, errEmptyRunDir) {
		t.Errorf("ResolveRunDir(\"\"): err = %v, want errEmptyRunDir", err)
	}

	root := review4R1Scene(t)
	oneRow := map[string]string{"log": review4R1LogLine("1797076800000000001", "lexical-one")}
	twoRows := map[string]string{"log": review4R1LogLine("1797076800000000001", "physical-one") +
		review4R1LogLine("1797076800000000002", "physical-two")}
	review4R1PlaceRun(t, oneRow, filepath.Join(root, "a", "run"))
	review4R1PlaceRun(t, twoRows, filepath.Join(root, "b", "run"))
	fix24Chdir(t, root)

	// Ordinary relative operand: anchored by plain concatenation and
	// resolved to the same directory.
	if got, err := ResolveRunDir("a/run"); err != nil || got != filepath.Join(root, "a", "run") {
		t.Errorf("ResolveRunDir(a/run) = %q, %v; want %q, nil", got, err, filepath.Join(root, "a", "run"))
	}
	// The tricky operand resolves PHYSICALLY to b/run, relative and
	// absolute spellings alike (built by concatenation: filepath.Join
	// would clean away "latest/..").
	for _, operand := range []string{"a/latest/../run", root + "/a/latest/../run"} {
		if got, err := ResolveRunDir(operand); err != nil || got != filepath.Join(root, "b", "run") {
			t.Errorf("ResolveRunDir(%q) = %q, %v; want the PHYSICAL target %q, nil", operand, got, err, filepath.Join(root, "b", "run"))
		}
	}
	// Terminal symlink: the run directory itself may be a link; it
	// resolves to the physical target (Run.Dir/run_id derive from
	// it).
	if err := os.Symlink("b/run", filepath.Join(root, "latest")); err != nil {
		t.Fatalf("symlink latest: %v", err)
	}
	if got, err := ResolveRunDir("latest"); err != nil || got != filepath.Join(root, "b", "run") {
		t.Errorf("ResolveRunDir(latest) = %q, %v; want the resolved target %q, nil", got, err, filepath.Join(root, "b", "run"))
	}
	// Ordinary parent reference from a sibling directory.
	fix24Chdir(t, filepath.Join(root, "b", "child"))
	if got, err := ResolveRunDir("../run"); err != nil || got != filepath.Join(root, "b", "run") {
		t.Errorf("ResolveRunDir(../run) = %q, %v; want %q, nil", got, err, filepath.Join(root, "b", "run"))
	}
	// Missing intermediate component: refused, never cleaned into a
	// different existing directory.
	fix24Chdir(t, root)
	if got, err := ResolveRunDir("a/missing/../run"); err == nil {
		t.Errorf("ResolveRunDir(a/missing/../run) = %q, nil: the missing intermediate must be refused", got)
	}
}

// TestReview5R1OpenRunLogicalPWDSelectsPhysical pins the logical-PWD
// capture swap at the driver level, in both swap directions. The
// process working directory is the PHYSICAL b/child while $PWD names
// the LOGICAL a/latest spelling (the same directory through the
// symlink, exactly like `cd -L a/latest` in the shell; os.Getwd
// returns $PWD when it names the same directory as "."). The operand
// ../run must still resolve to the PHYSICAL target b/run: anchoring
// by plain concatenation keeps the components, Stat resolves them
// like the kernel, and EvalSymlinks follows the symlink before
// applying "..".
func TestReview5R1OpenRunLogicalPWDSelectsPhysical(t *testing.T) {
	oneRow := map[string]string{"log": review4R1LogLine("1797076800000000001", "lexical-one")}
	twoRows := map[string]string{"log": review4R1LogLine("1797076800000000001", "physical-one") +
		review4R1LogLine("1797076800000000002", "physical-two")}

	for _, tc := range []struct {
		name     string
		aRows    map[string]string // lexical target a/run
		bRows    map[string]string // physical target b/run
		wantRows int               // rows the operand must read (b/run)
	}{
		{"physical-has-more-rows", oneRow, twoRows, 2},
		{"physical-has-fewer-rows", twoRows, oneRow, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := review4R1Scene(t)
			review4R1PlaceRun(t, tc.aRows, filepath.Join(root, "a", "run"))
			review4R1PlaceRun(t, tc.bRows, filepath.Join(root, "b", "run"))

			// Physical cwd = b/child, logical PWD = a/latest.
			fix24Chdir(t, filepath.Join(root, "b", "child"))
			t.Setenv("PWD", filepath.Join(root, "a", "latest"))
			if wd, err := os.Getwd(); err != nil || wd != filepath.Join(root, "a", "latest") {
				t.Fatalf("test setup: Getwd() = %q, %v; want the logical PWD %q (the scenario is not active)", wd, err, filepath.Join(root, "a", "latest"))
			}

			r, err := OpenRun("../run")
			if err != nil {
				t.Fatalf("OpenRun(../run) under logical PWD: %v (the physical target b/run is a valid sealed run)", err)
			}
			if want := filepath.Join(root, "b", "run"); r.Dir() != want {
				t.Errorf("OpenRun(../run).Dir() = %q, want the PHYSICAL target %q (logical-PWD lexical cleanup would give %q)", r.Dir(), want, filepath.Join(root, "a", "run"))
			}
			if n := review4R1CountLogs(t, "../run"); n != tc.wantRows {
				t.Errorf("rows via ../run under logical PWD = %d, want %d from the PHYSICAL target b/run", n, tc.wantRows)
			}
		})
	}
}

// TestReview5R1BlockedParentRefused pins the blocked/.. permission
// bypass at the driver level: with a/blocked mode 000 the kernel
// refuses stat a/blocked/../run, so OpenRun, Ping and Query must
// refuse the operand (relative and absolute spellings) instead of
// opening a/run. Lazy validation is pinned at the same time:
// sql.Open, NewConnector and Connector.Connect must NOT Stat the
// target (they succeed on the refused operand); only first use
// (Ping/Query on the Connect-ed driver.Conn, through the
// driver.Pinger/driver.QueryerContext interfaces Conn implements)
// fails (doc/18 ISSUE 61).
//
// The test runs ONLY as a non-root user: root bypasses directory
// search permission, so as root the scenario cannot be exercised and
// the test skips explicitly rather than silently passing.
func TestReview5R1BlockedParentRefused(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root (euid 0): mode-000 directories do not block root, so the permission refusal cannot be exercised here; rerun as a non-root user")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a", "blocked"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	review4R1PlaceRun(t, map[string]string{"log": review4R1LogLine("1797076800000000001", "lexical-one")},
		filepath.Join(root, "a", "run"))
	blocked := filepath.Join(root, "a", "blocked")
	if err := os.Chmod(blocked, 0o000); err != nil {
		t.Fatalf("chmod 000: %v", err)
	}
	// Restore search permission so t.TempDir cleanup can remove the
	// tree (registered after TempDir, so it runs before it).
	t.Cleanup(func() { os.Chmod(blocked, 0o755) })

	// Guard against false confidence: the kernel must actually
	// refuse the operand in this environment (built by plain
	// concatenation - filepath.Join would clean away "blocked/..").
	if _, err := os.Stat(root + "/a/blocked/../run"); err == nil {
		t.Fatalf("test setup: the kernel did NOT refuse stat on a/blocked/../run; the permission scenario is not active in this environment")
	}

	fix24Chdir(t, root)
	for _, operand := range []string{"a/blocked/../run", root + "/a/blocked/../run"} {
		if r, err := OpenRun(operand); err == nil {
			t.Errorf("OpenRun(%q) = %v, nil error: the kernel refuses this operand (EACCES on a/blocked); it must not be cleaned into a/run", operand, r.Dir())
		} else if !strings.Contains(err.Error(), "blocked") {
			t.Errorf("OpenRun(%q) error %q does not name the failing operand components", operand, err)
		}

		// Lazy open: sql.Open and NewConnector touch no target
		// filesystem state, so they succeed on the refused operand.
		db, err := sql.Open("dtel", operand)
		if err != nil {
			t.Errorf("sql.Open(%q): %v (validation must stay lazy; only first use may fail)", operand, err)
		} else {
			if err := db.Ping(); err == nil {
				t.Errorf("Ping on %q succeeded: the unsearchable intermediate must fail at first use", operand)
			}
			if rows, err := db.Query("SELECT row_order FROM logs"); err == nil {
				rows.Close()
				t.Errorf("Query on %q succeeded: the unsearchable intermediate must fail at first use", operand)
			}
			db.Close()
		}
		// Direct Connector.Connect laziness (doc/18 ISSUE 61):
		// NewConnector and Connect must succeed on the refused
		// operand without target I/O, and the FIRST use of THAT
		// driver.Conn - Ping and Query through the
		// driver.Pinger/driver.QueryerContext interfaces Conn
		// implements - must fail. Moving the resolution into Connect
		// would fail here.
		connector, err := NewConnector(operand, Options{})
		if err != nil {
			t.Errorf("NewConnector(%q): %v (anchoring must stay filesystem-free)", operand, err)
		} else {
			conn, err := connector.Connect(context.Background())
			if err != nil {
				t.Errorf("Connect(%q): %v (Connect must stay lazy; only first use may fail)", operand, err)
			} else {
				review5R1RequireConnRefused(t, conn, operand)
				if err := conn.Close(); err != nil {
					t.Errorf("Close on the Connect-ed Conn for %q: %v", operand, err)
				}
			}
		}
	}

	// Control: the ordinary path keeps working while blocked is
	// mode 000 (a/run itself is searchable).
	r, err := OpenRun("a/run")
	if err != nil {
		t.Fatalf("control OpenRun(a/run): %v (the ordinary path must keep working)", err)
	}
	if n, err := r.CountSignal(nil, "log"); err != nil || n != 1 {
		t.Errorf("control CountSignal(a/run) = %d, %v; want 1, nil", n, err)
	}
}

// review5R1RequireConnRefused asserts that the FIRST use of one
// Connect-ed driver.Conn on a refused operand fails: Ping through
// driver.Pinger and Query through driver.QueryerContext (the
// interfaces Conn implements) must both return an error. A query
// that unexpectedly succeeds has its rows closed before the failure
// is reported. The caller closes the Conn itself.
func review5R1RequireConnRefused(t *testing.T, conn driver.Conn, operand string) {
	t.Helper()
	pinger, ok := conn.(driver.Pinger)
	if !ok {
		t.Errorf("Conn for %q does not implement driver.Pinger", operand)
	} else if err := pinger.Ping(context.Background()); err == nil {
		t.Errorf("Ping on the Connect-ed Conn for %q succeeded: the refused operand must fail at first use", operand)
	}
	queryer, ok := conn.(driver.QueryerContext)
	if !ok {
		t.Errorf("Conn for %q does not implement driver.QueryerContext", operand)
	} else if rows, err := queryer.QueryContext(context.Background(), "SELECT row_order FROM logs", nil); err == nil {
		rows.Close()
		t.Errorf("Query on the Connect-ed Conn for %q succeeded: the refused operand must fail at first use", operand)
	}
}

// TestReview5R1ConnectLazyMissingIntermediate pins the same lazy
// Connect contract as TestReview5R1BlockedParentRefused on an operand
// whose INTERMEDIATE component does not exist (a/missing/../run):
// the kernel refuses the stat for every user including root, so
// unlike the mode-000 blocked-parent scenario this test never skips
// (doc/18 ISSUE 61). OpenRun refuses the operand outright; sql.Open,
// NewConnector and Connector.Connect succeed without target I/O; the
// first Ping and Query on the Connect-ed driver.Conn fail; the
// ordinary control keeps working.
func TestReview5R1ConnectLazyMissingIntermediate(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	review4R1PlaceRun(t, map[string]string{"log": review4R1LogLine("1797076800000000001", "lexical-one")},
		filepath.Join(root, "a", "run"))

	// Guard against false confidence: the kernel must refuse the
	// operand in this environment (built by plain concatenation -
	// filepath.Join would clean away "missing/.."). The refusal
	// holds for root too (a missing component, not a permission
	// bit), so the scenario is active under every user.
	if _, err := os.Stat(root + "/a/missing/../run"); err == nil {
		t.Fatalf("test setup: the kernel did NOT refuse stat on a/missing/../run; the missing-intermediate scenario is not active in this environment")
	}

	fix24Chdir(t, root)
	for _, operand := range []string{"a/missing/../run", root + "/a/missing/../run"} {
		if r, err := OpenRun(operand); err == nil {
			t.Errorf("OpenRun(%q) = %v, nil error: the missing intermediate must be refused, never cleaned into a/run", operand, r.Dir())
		}

		// Lazy open through database/sql: sql.Open touches no target
		// filesystem state, so it succeeds on the refused operand;
		// only first use fails.
		db, err := sql.Open("dtel", operand)
		if err != nil {
			t.Errorf("sql.Open(%q): %v (validation must stay lazy; only first use may fail)", operand, err)
		} else {
			if err := db.Ping(); err == nil {
				t.Errorf("Ping on %q succeeded: the missing intermediate must fail at first use", operand)
			}
			if rows, err := db.Query("SELECT row_order FROM logs"); err == nil {
				rows.Close()
				t.Errorf("Query on %q succeeded: the missing intermediate must fail at first use", operand)
			}
			db.Close()
		}

		// Direct Connector chain (doc/18 ISSUE 61): NewConnector and
		// Connect succeed without target I/O; the first use of THAT
		// driver.Conn fails.
		connector, err := NewConnector(operand, Options{})
		if err != nil {
			t.Errorf("NewConnector(%q): %v (anchoring must stay filesystem-free)", operand, err)
			continue
		}
		conn, err := connector.Connect(context.Background())
		if err != nil {
			t.Errorf("Connect(%q): %v (Connect must stay lazy; only first use may fail)", operand, err)
			continue
		}
		review5R1RequireConnRefused(t, conn, operand)
		if err := conn.Close(); err != nil {
			t.Errorf("Close on the Connect-ed Conn for %q: %v", operand, err)
		}
	}

	// Control: the ordinary path keeps working.
	r, err := OpenRun("a/run")
	if err != nil {
		t.Fatalf("control OpenRun(a/run): %v (the ordinary path must keep working)", err)
	}
	if n, err := r.CountSignal(nil, "log"); err != nil || n != 1 {
		t.Errorf("control CountSignal(a/run) = %d, %v; want 1, nil", n, err)
	}
}
