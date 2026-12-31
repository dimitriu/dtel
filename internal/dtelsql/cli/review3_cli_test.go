package sqlcli

// Review 3 (review-codex-3.txt) R2 small CLI follow-up / doc-18
// ISSUE 25: "dtel-sql --help >/dev/full" returned 0 because the help
// branch discarded the write error. Required behavior: the --help
// branch must check its write error - the command exits nonzero with
// a diagnostic on stderr when the usage write fails, and exits 0 only
// when the write succeeds.
//
// These tests fail on the unfixed CLI (exit 0 on a failed write) and
// pass after the fix.

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// TestReview3CLIHelpWriteErrorInProcess pins the help branch's write
// check through the run() adapter: a stdout that fails must produce
// exit 2 with a diagnostic on stderr, for the top-level and both
// command help spellings.
func TestReview3CLIHelpWriteErrorInProcess(t *testing.T) {
	boom := errors.New("boom")
	for _, argv := range [][]string{
		{"--help"}, {"-h"},
		{"query", "--help"}, {"query", "-h"},
		{"assert", "--help"}, {"assert", "-h"},
	} {
		var errBuf bytes.Buffer
		code := run(context.Background(), argv, strings.NewReader(""), errWriter{boom}, &errBuf)
		if code != 2 {
			t.Errorf("dtel-sql %v with a failing stdout: exit = %d, want 2", argv, code)
		}
		if !strings.Contains(errBuf.String(), "writing usage") {
			t.Errorf("dtel-sql %v with a failing stdout: stderr = %q, want a write diagnostic", argv, errBuf.String())
		}
	}
	// Positive control: a working stdout still exits 0 with the usage
	// on stdout and nothing on stderr.
	for _, argv := range [][]string{{"--help"}, {"query", "--help"}, {"assert", "-h"}} {
		var outBuf, errBuf bytes.Buffer
		code := run(context.Background(), argv, strings.NewReader(""), &outBuf, &errBuf)
		if code != 0 {
			t.Errorf("dtel-sql %v: exit = %d, want 0", argv, code)
		}
		if !strings.Contains(outBuf.String(), "usage:") {
			t.Errorf("dtel-sql %v: stdout = %q, want the usage text", argv, outBuf.String())
		}
		if errBuf.String() != "" {
			t.Errorf("dtel-sql %v: stderr = %q, want empty", argv, errBuf.String())
		}
	}
}

// TestReview3CLIHelpWriteErrorSubprocess pins the same contract
// through the BUILT binary with stdout redirected to /dev/full (the
// reviewer's reproduction): the process must exit nonzero with a
// diagnostic on stderr, not 0.
func TestReview3CLIHelpWriteErrorSubprocess(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("/dev/full unavailable on this platform")
	}
	bin := cliBinary(t)
	for _, argv := range [][]string{{"--help"}, {"query", "--help"}, {"assert", "-h"}} {
		full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
		if err != nil {
			t.Fatalf("open /dev/full: %v", err)
		}
		cmd := combinedCommand(bin, argv...)
		cmd.Stdout = full
		var errBuf bytes.Buffer
		cmd.Stderr = &errBuf
		runErr := cmd.Run()
		full.Close()
		code := 0
		if ee, ok := runErr.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if runErr != nil {
			t.Fatalf("dtel-sql %v: %v", argv, runErr)
		}
		if code == 0 {
			t.Errorf("dtel-sql %v >/dev/full: exit = 0, want nonzero (the write failed)", argv)
		}
		if !strings.Contains(errBuf.String(), "writing usage") {
			t.Errorf("dtel-sql %v >/dev/full: stderr = %q, want a write diagnostic", argv, errBuf.String())
		}
	}
}
