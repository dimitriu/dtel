package dtelsql

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// fixtureDir is the real sealed run produced by dtel (testdata/README.md).
const fixtureDir = "testdata/sealed-logs-spans-metrics"

// writeRun creates a sealed run directory in t.TempDir() holding the
// given signal contents (plain NDJSON text, zstd-compressed here) plus
// a manifest.json listing exactly those signals.
func writeRun(t *testing.T, signals map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	manifest := map[string]map[string]any{}
	for signal, content := range signals {
		name, ok := signalFiles[signal]
		if !ok {
			t.Fatalf("writeRun: unknown signal %q", signal)
		}
		var buf bytes.Buffer
		zw, err := zstd.NewWriter(&buf)
		if err != nil {
			t.Fatalf("writeRun: zstd writer: %v", err)
		}
		if _, err := zw.Write([]byte(content)); err != nil {
			t.Fatalf("writeRun: zstd write: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("writeRun: zstd close: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), buf.Bytes(), 0o644); err != nil {
			t.Fatalf("writeRun: %v", err)
		}
		manifest[signal] = map[string]any{"bytes": int64(buf.Len()), "index_sha256": ""}
	}
	mb, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("writeRun: manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), mb, 0o644); err != nil {
		t.Fatalf("writeRun: %v", err)
	}
	return dir
}

const goodLogLine = `{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{},"sev":"ERROR","body":"x"}`

// TestSignalScannerPull exercises the pull-based scanner added in
// card 7: sequential Next calls, io.EOF exactly at end, idempotent
// Close.
func TestSignalScannerPull(t *testing.T) {
	r, err := OpenRun(fixtureDir)
	if err != nil {
		t.Fatalf("OpenRun: %v", err)
	}
	sc, err := r.Scan("log")
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if sc.Name() != "logs.ndjson.zst" {
		t.Errorf("Name = %q, want logs.ndjson.zst", sc.Name())
	}
	var lines []int
	for {
		row, err := sc.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		lines = append(lines, row.Line)
		if row.Value["signal"] != "log" {
			t.Errorf("line %d: signal = %v, want log", row.Line, row.Value["signal"])
		}
	}
	if len(lines) != 3 || lines[0] != 1 || lines[1] != 2 || lines[2] != 3 {
		t.Errorf("lines = %v, want [1 2 3]", lines)
	}
	// Next after EOF keeps returning io.EOF.
	if _, err := sc.Next(); !errors.Is(err, io.EOF) {
		t.Errorf("Next after EOF: err = %v, want io.EOF", err)
	}
	if err := sc.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if err := sc.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if _, err := sc.Next(); !errors.Is(err, io.EOF) {
		t.Errorf("Next after Close: err = %v, want io.EOF", err)
	}
}

// TestScanSignalWrapper checks the callback wrapper still yields the
// same rows as the pull scanner (dtelcat path).
func TestScanSignalWrapper(t *testing.T) {
	r, err := OpenRun(fixtureDir)
	if err != nil {
		t.Fatalf("OpenRun: %v", err)
	}
	var got []map[string]any
	err = r.ScanSignal("log", func(row Row) error {
		got = append(got, row.Value)
		return nil
	})
	if err != nil {
		t.Fatalf("ScanSignal: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("ScanSignal yielded %d rows, want 3", len(got))
	}
	if got[0]["ts"] != "1797076800000000001" {
		t.Errorf("row 1 ts = %v", got[0]["ts"])
	}
}

// TestScanAbsentSignal: a signal the manifest does not list scans as
// zero rows (dtel creates files lazily, decision D9).
func TestScanAbsentSignal(t *testing.T) {
	dir := writeRun(t, map[string]string{"span": goodLogLine + "\n"})
	r, err := OpenRun(dir)
	if err != nil {
		t.Fatalf("OpenRun: %v", err)
	}
	sc, err := r.Scan("log")
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	defer sc.Close()
	if _, err := sc.Next(); !errors.Is(err, io.EOF) {
		t.Errorf("Next on absent signal: err = %v, want io.EOF", err)
	}
	n := 0
	if err := r.ScanSignal("log", func(Row) error { n++; return nil }); err != nil {
		t.Fatalf("ScanSignal: %v", err)
	}
	if n != 0 {
		t.Errorf("ScanSignal on absent signal yielded %d rows, want 0", n)
	}
}

// TestScanMissingListedFile: a manifest-listed signal whose file is
// missing is a damaged run and an error.
func TestScanMissingListedFile(t *testing.T) {
	dir := t.TempDir()
	mb, _ := json.Marshal(map[string]map[string]any{
		"log": {"bytes": 10, "index_sha256": ""},
	})
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), mb, 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := OpenRun(dir)
	if err != nil {
		t.Fatalf("OpenRun: %v", err)
	}
	if _, err := r.Scan("log"); err == nil {
		t.Error("Scan with missing listed file: expected error, got nil")
	}
}

// TestScanMalformedLine: a malformed line fails the scan naming the
// file and the 1-based line number (GOAL.md decision 4).
func TestScanMalformedLine(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": goodLogLine + "\n" + "{not json}\n"})
	r, err := OpenRun(dir)
	if err != nil {
		t.Fatalf("OpenRun: %v", err)
	}
	sc, err := r.Scan("log")
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	defer sc.Close()
	if _, err := sc.Next(); err != nil {
		t.Fatalf("first Next: %v", err)
	}
	_, err = sc.Next()
	if err == nil {
		t.Fatal("second Next: expected error, got nil")
	}
	if !strings.Contains(err.Error(), "logs.ndjson.zst") || !strings.Contains(err.Error(), "line 2") {
		t.Errorf("error %q does not name file and line", err)
	}
}

func TestScanUnknownSignal(t *testing.T) {
	r, err := OpenRun(fixtureDir)
	if err != nil {
		t.Fatalf("OpenRun: %v", err)
	}
	if _, err := r.Scan("nope"); err == nil {
		t.Error("Scan(\"nope\"): expected error, got nil")
	}
}
