package sqlcli

// Review 4 (review-codex-4.txt) R3 / doc-18 ISSUE 39, CLI assert
// level: with the manifest log member replaced by
// "log":{"bytes":"bad","bytes":280},"log":{"bytes":280} (both
// occurrences preserved as raw JSON), the unfixed dtel-sql assert
// exited 0 rows 3 while the reference dtel slice exited 2 (bytes type
// error); the reversed order exited 2. The root-package pins
// (review4_r3_test.go) cover OpenRun; this file covers the CLI assert
// path end to end on a private copy of the sealed-logs-spans-metrics
// fixture (the committed fixture is never modified).
//
// The bad-first case fails on the unfixed tree (exit 0 rows 3); every
// control passes in both.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// review4R3RewriteLogMember rewrites manifest.json in dir, replacing
// the log member (everything from `"log":` up to the following
// `,"metric":`) with the given raw member text. Both duplicate
// occurrences stay raw JSON - round-tripping through a map would lose
// the case.
func review4R3RewriteLogMember(t *testing.T, dir, logMember string) {
	t.Helper()
	p := filepath.Join(dir, "manifest.json")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	content := string(b)
	start := strings.Index(content, `"log":`)
	end := strings.Index(content, `,"metric":`)
	if start < 0 || end < 0 || end <= start {
		t.Fatalf("manifest.json does not have the expected log..metric layout: %s", content)
	}
	updated := content[:start] + logMember + content[end:]
	if err := os.WriteFile(p, []byte(updated), 0o644); err != nil {
		t.Fatalf("write manifest.json: %v", err)
	}
}

// TestReview4R3CLIAssertRawSealWalk pins the raw-seal walk through
// the built CLI: every raw seal occurrence is validated before map
// reduction, in both orders, while equal valid duplicates (with or
// without extension fields) still assert successfully.
func TestReview4R3CLIAssertRawSealWalk(t *testing.T) {
	cases := []struct {
		name      string
		logMember string
		wantCode  int
		wantOut   string // substring of stdout when wantCode == 0
		wantErr   string // substring of stderr when wantCode == 2
	}{
		{
			// The lead's exact reproduction: the bad bytes field hides
			// inside the earlier repeated seal.
			name:      "bad-bytes-hidden-in-earlier-seal",
			logMember: `"log":{"bytes":"bad","bytes":280},"log":{"bytes":280}`,
			wantCode:  2,
			wantErr:   `duplicate seal key "bytes"`,
		},
		{
			name:      "reversed-order",
			logMember: `"log":{"bytes":280},"log":{"bytes":"bad","bytes":280}`,
			wantCode:  2,
			wantErr:   `duplicate seal key "bytes"`,
		},
		{
			name:      "conflicting-integers",
			logMember: `"log":{"bytes":281},"log":{"bytes":280}`,
			wantCode:  2,
			wantErr:   "duplicate manifest key",
		},
		{
			// An invalid type in BOTH occurrences (equal maps): refused
			// by the seal validation either way.
			name:      "invalid-type-in-both-occurrences",
			logMember: `"log":{"bytes":"bad"},"log":{"bytes":"bad"}`,
			wantCode:  2,
			wantErr:   "manifest.json",
		},
		{
			name:      "equal-valid-duplicate-control",
			logMember: `"log":{"bytes":280},"log":{"bytes":280}`,
			wantCode:  0,
			wantOut:   `"rows":"3"`,
		},
		{
			name:      "equal-duplicate-with-extension-control",
			logMember: `"log":{"bytes":280,"future_field":1},"log":{"future_field":1,"bytes":280}`,
			wantCode:  0,
			wantOut:   `"rows":"3"`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := portCLICopyFixture(t, "sealed-logs-spans-metrics")
			review4R3RewriteLogMember(t, dir, c.logMember)
			code, stdout, stderr := runSubprocess(t, "assert",
				"--require", "logs", "--nonempty",
				"-e", "SELECT row_order FROM logs", dir)
			if code != c.wantCode {
				t.Errorf("exit = %d, want %d; stdout:\n%s\nstderr:\n%s", code, c.wantCode, stdout, stderr)
			}
			if c.wantCode == 0 {
				if !strings.Contains(stdout, c.wantOut) {
					t.Errorf("stdout = %q, want it to contain %q", stdout, c.wantOut)
				}
				if !strings.Contains(stdout, `"passed":true`) {
					t.Errorf("stdout = %q, want passed true", stdout)
				}
			} else {
				if !strings.Contains(stderr, "manifest.json") {
					t.Errorf("stderr = %q, want the manifest parsing refusal", stderr)
				}
				if c.wantErr != "" && !strings.Contains(stderr, c.wantErr) {
					t.Errorf("stderr = %q, want it to contain %q", stderr, c.wantErr)
				}
				if strings.Contains(stdout, `"passed":true`) {
					t.Errorf("stdout still claims passed true; stdout:\n%s", stdout)
				}
			}
		})
	}
}
