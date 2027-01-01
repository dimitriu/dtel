package dtelsql

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// openDir opens a run directory through database/sql.
func openDir(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// Card 13 (audit blocker 4, doc/08 sec 7 gaps 3-6; suite layer 1):
// reader-robustness tests for the sealed-run NDJSON reader. They pin
// the actual behavior of scan.go at the scanner and record level:
// large lines around the 8 MiB format maximum, multi-frame zstd
// input, a missing trailing newline on the last line, and blank
// lines. Behaviors verified empirically before pinning (decision
// D39-D41 in doc/07-impl-decisions.md).

// writeRunFrames creates a sealed run directory in t.TempDir() whose
// single signal data file is the concatenation of one zstd frame per
// entry of frames - a multi-frame input no single-frame writer
// produces (decision D39). The manifest lists exactly that signal.
func writeRunFrames(t *testing.T, signal string, frames []string) string {
	t.Helper()
	dir := t.TempDir()
	name, ok := signalFiles[signal]
	if !ok {
		t.Fatalf("writeRunFrames: unknown signal %q", signal)
	}
	var buf bytes.Buffer
	for _, frame := range frames {
		zw, err := zstd.NewWriter(&buf)
		if err != nil {
			t.Fatalf("writeRunFrames: zstd writer: %v", err)
		}
		if _, err := zw.Write([]byte(frame)); err != nil {
			t.Fatalf("writeRunFrames: zstd write: %v", err)
		}
		if err := zw.Close(); err != nil {
			t.Fatalf("writeRunFrames: zstd close: %v", err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, name), buf.Bytes(), 0o644); err != nil {
		t.Fatalf("writeRunFrames: %v", err)
	}
	mb, err := json.Marshal(map[string]map[string]any{
		signal: {"bytes": int64(buf.Len()), "index_sha256": ""},
	})
	if err != nil {
		t.Fatalf("writeRunFrames: manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), mb, 0o644); err != nil {
		t.Fatalf("writeRunFrames: %v", err)
	}
	return dir
}

// chunkBytes splits s into chunks of at most n bytes. Chunk
// boundaries may fall mid-line, the way dtel's <= 64 KiB frames split
// a row larger than one frame (doc/02 sec b).
func chunkBytes(s string, n int) []string {
	var chunks []string
	for i := 0; i < len(s); i += n {
		end := i + n
		if end > len(s) {
			end = len(s)
		}
		chunks = append(chunks, s[i:end])
	}
	return chunks
}

// chunkLines groups whole lines of s (each ending in \n) into frames
// of at most n bytes; a single line larger than n gets a frame of its
// own.
func chunkLines(s string, n int) []string {
	var frames []string
	var cur strings.Builder
	for _, line := range strings.SplitAfter(s, "\n") {
		if line == "" {
			continue
		}
		if cur.Len() > 0 && cur.Len()+len(line) > n {
			frames = append(frames, cur.String())
			cur.Reset()
		}
		cur.WriteString(line)
	}
	if cur.Len() > 0 {
		frames = append(frames, cur.String())
	}
	return frames
}

// zstdFrameMagic is the little-endian zstd frame header magic every
// frame written by writeRunFrames starts with.
var zstdFrameMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}

// countZstdFrames counts zstd frame magic headers in the signal data
// file of the run directory. Each frame starts with the magic, so the
// count is a lower bound on the number of frames (a magic byte
// sequence inside compressed payload could only raise it).
func countZstdFrames(t *testing.T, dir, name string) int {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("countZstdFrames: %v", err)
	}
	return bytes.Count(data, zstdFrameMagic)
}

// scanAllRows scans the whole signal of the run directory with the
// pull scanner and returns every decoded row.
func scanAllRows(t *testing.T, dir, signal string) []Row {
	t.Helper()
	r, err := OpenRun(dir)
	if err != nil {
		t.Fatalf("OpenRun: %v", err)
	}
	sc, err := r.Scan(signal)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	defer sc.Close()
	var rows []Row
	for {
		row, err := sc.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		rows = append(rows, row)
	}
	return rows
}

// bigLogPrefix and bigLogSuffix are the envelope around the repeated
// body bytes of bigLogLine.
const (
	bigLogPrefix = `{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{},"body":"`
	bigLogSuffix = `"}` + "\n"
)

// bigLogLine builds one log NDJSON line (with trailing newline) whose
// length WITHOUT the newline is exactly target bytes: a body string of
// repeated fill bytes inside the minimal envelope. It also returns the
// body length in bytes.
func bigLogLine(target int, fill byte) (line string, bodyLen int) {
	n := target - len(bigLogPrefix) - len(bigLogSuffix) + 1 // +1: suffix includes the newline
	if n <= 0 {
		panic("bigLogLine: target too small")
	}
	return bigLogPrefix + strings.Repeat(string(fill), n) + bigLogSuffix, n
}

// TestRobustLargeLineNearLimit pins that a log line just under the
// 8 MiB format maximum (doc/02 sec a: max 8 MiB per row) decodes
// correctly. The line is written as <= 64 KiB zstd frames with
// mid-line chunk boundaries - the shape a real dtel capture has for a
// row larger than one frame - so the test also proves a single line
// spanning ~128 frames reassembles correctly (audit gap 3).
func TestRobustLargeLineNearLimit(t *testing.T) {
	const limit = 8 << 20
	const target = limit - 64 // line length without newline, just under the max
	content, wantBodyLen := bigLogLine(target, 'x')
	if got := len(content) - 1; got != target {
		t.Fatalf("line length = %d, want %d", got, target)
	}
	frames := chunkBytes(content, 64<<10)
	if len(frames) < 2 {
		t.Fatalf("test setup: content fits one frame (%d bytes)", len(content))
	}
	dir := writeRunFrames(t, "log", frames)
	if n := countZstdFrames(t, dir, "logs.ndjson.zst"); n < len(frames) {
		t.Fatalf("frame magic count = %d, want >= %d (multi-frame input)", n, len(frames))
	}

	rows := scanAllRows(t, dir, "log")
	if len(rows) != 1 {
		t.Fatalf("scanned %d rows, want 1", len(rows))
	}
	body, ok := rows[0].Value["body"].(string)
	if !ok {
		t.Fatalf("body is %T, want string", rows[0].Value["body"])
	}
	if len(body) != wantBodyLen {
		t.Errorf("body length = %d, want %d", len(body), wantBodyLen)
	}
	if body[:16] != strings.Repeat("x", 16) || body[len(body)-16:] != strings.Repeat("x", 16) {
		t.Errorf("body boundaries wrong: %.16q ... %.16q", body[:16], body[len(body)-16:])
	}
	if rows[0].Value["ts"] != "1797076800000000001" {
		t.Errorf("ts = %v", rows[0].Value["ts"])
	}

	// Record level: the body column holds the raw re-marshaled JSON
	// (quotes included) and ts_ns parses exactly (D17, D12).
	rec := tables["logs"].newRecord("run", 1, rows[0])
	v, err := rec.column("body")
	if err != nil {
		t.Fatalf("column(body): %v", err)
	}
	bs, ok := v.(string)
	if !ok || len(bs) != wantBodyLen+2 || bs[0] != '"' || bs[len(bs)-1] != '"' {
		t.Errorf("body column: type %T len %d, want quoted string of len %d", v, len(bs), wantBodyLen+2)
	}
	tsv, err := rec.column("ts_ns")
	if err != nil {
		t.Fatalf("column(ts_ns): %v", err)
	}
	if tsv != int64(1797076800000000001) {
		t.Errorf("ts_ns = %v (%T), want int64(1797076800000000001)", tsv, tsv)
	}
}

// TestRobustLargeLineOverLimit pins the ENFORCED behavior for a line
// over the 8 MiB format maximum (card 18, decision D45): the reader
// caps lines at dtel's MaxRowBytes = 8 MiB, measured without the line
// ending, and an over-limit line is a line-level error that fails the
// scan and the query naming file and line (GOAL.md decision 4). This
// replaces the no-limit behavior card 13 originally pinned (D40).
// Checked in a single frame and split across 64 KiB frames alike, at
// scanner level and through database/sql.
func TestRobustLargeLineOverLimit(t *testing.T) {
	const limit = 8 << 20
	content, _ := bigLogLine(limit+(1<<20), 'y') // 1 MiB over the format max
	for _, tc := range []struct {
		name     string
		frames   []string
		wantLine string
	}{
		{"single_frame", []string{content}, "line 1"},
		{"multi_frame_64k", chunkBytes(content, 64<<10), "line 1"},
		{"second_line", []string{goodLogLine + "\n" + content}, "line 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeRunFrames(t, "log", tc.frames)
			// Scanner level: the scan fails naming file, line and
			// the limit.
			r, err := OpenRun(dir)
			if err != nil {
				t.Fatalf("OpenRun: %v", err)
			}
			sc, err := r.Scan("log")
			if err != nil {
				t.Fatalf("Scan: %v", err)
			}
			defer sc.Close()
			for {
				_, err = sc.Next()
				if errors.Is(err, io.EOF) {
					t.Fatal("Next: expected over-limit error, got io.EOF")
				}
				if err != nil {
					break
				}
			}
			for _, want := range []string{"logs.ndjson.zst", tc.wantLine, "8 MiB"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
			// Query level: the query fails with the same line-level
			// error through database/sql (decision 4).
			db := openDir(t, dir)
			qrows, qerr := db.Query("SELECT * FROM logs")
			if qerr == nil {
				defer qrows.Close()
				for qrows.Next() {
				}
				qerr = qrows.Err()
			}
			if qerr == nil {
				t.Fatal("query: expected over-limit error, got nil")
			}
			for _, want := range []string{"logs.ndjson.zst", tc.wantLine, "8 MiB"} {
				if !strings.Contains(qerr.Error(), want) {
					t.Errorf("query error %q does not contain %q", qerr, want)
				}
			}
		})
	}
}

// TestRobustLargeLineAtLimit pins the exact cap boundary (card 18,
// decision D45): a line whose content is EXACTLY 8 MiB without the
// line ending passes; one byte over fails. dtel measures the same
// way (Parse rejects len(line) > MaxRowBytes, dtel
// telemetry/scan.go:39).
func TestRobustLargeLineAtLimit(t *testing.T) {
	const limit = 8 << 20
	t.Run("exactly_at_limit_passes", func(t *testing.T) {
		content, wantBodyLen := bigLogLine(limit, 'z')
		if got := len(content) - 1; got != limit {
			t.Fatalf("line length = %d, want %d", got, limit)
		}
		dir := writeRunFrames(t, "log", []string{content})
		rows := scanAllRows(t, dir, "log")
		if len(rows) != 1 {
			t.Fatalf("scanned %d rows, want 1 (line at the cap must pass)", len(rows))
		}
		body, ok := rows[0].Value["body"].(string)
		if !ok || len(body) != wantBodyLen {
			t.Errorf("body length = %d, want %d", len(body), wantBodyLen)
		}
		// The same line must also pass through database/sql.
		db := openDir(t, dir)
		_, got := queryAll(t, db, "SELECT row_order FROM logs")
		if len(got) != 1 || got[0][0] != int64(1) {
			t.Errorf("query rows = %v, want [[1]]", got)
		}
	})
	t.Run("one_byte_over_fails", func(t *testing.T) {
		content, _ := bigLogLine(limit+1, 'z')
		if got := len(content) - 1; got != limit+1 {
			t.Fatalf("line length = %d, want %d", got, limit+1)
		}
		dir := writeRunFrames(t, "log", []string{content})
		r, err := OpenRun(dir)
		if err != nil {
			t.Fatalf("OpenRun: %v", err)
		}
		sc, err := r.Scan("log")
		if err != nil {
			t.Fatalf("Scan: %v", err)
		}
		defer sc.Close()
		_, err = sc.Next()
		if err == nil {
			t.Fatal("Next: expected over-limit error for limit+1 bytes, got nil")
		}
		for _, want := range []string{"logs.ndjson.zst", "line 1", "8 MiB"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not contain %q", err, want)
			}
		}
	})
}

// TestRobustMultiFrame pins that a signal file spanning SEVERAL zstd
// frames is read completely and in order (audit gap 4: the bundled
// fixture and writeRun are single-frame, so concatenated-frame input
// was unexercised). The fixture is generated in-test with
// klauspost/compress - frames of whole lines, each <= 64 KiB
// uncompressed like dtel's own frames (decision D39) - and the
// multi-frame shape is asserted via the frame magic count.
func TestRobustMultiFrame(t *testing.T) {
	const total = 5000
	var b strings.Builder
	for i := 0; i < total; i++ {
		fmt.Fprintf(&b, "{\"v\":1,\"signal\":\"log\",\"ts\":\"%d\",\"res\":{},\"attr\":{},\"sev\":\"INFO\",\"body\":\"row %d\"}\n",
			1797076800000000000+i, i)
	}
	content := b.String()
	frames := chunkLines(content, 64<<10)
	if len(frames) < 3 {
		t.Fatalf("test setup: content spans only %d frame(s), want several", len(frames))
	}
	dir := writeRunFrames(t, "log", frames)
	if n := countZstdFrames(t, dir, "logs.ndjson.zst"); n < len(frames) {
		t.Fatalf("frame magic count = %d, want >= %d", n, len(frames))
	}

	rows := scanAllRows(t, dir, "log")
	if len(rows) != total {
		t.Fatalf("scanned %d rows across %d frames, want %d", len(rows), len(frames), total)
	}
	for i, row := range rows {
		if row.Line != i+1 {
			t.Fatalf("row %d: Line = %d, want %d (order across frames)", i, row.Line, i+1)
		}
		if row.Value["ts"] != strconv.FormatInt(1797076800000000000+int64(i), 10) {
			t.Fatalf("row %d: ts = %v", i, row.Value["ts"])
		}
		if row.Value["body"] != fmt.Sprintf("row %d", i) {
			t.Fatalf("row %d: body = %v", i, row.Value["body"])
		}
	}
}

// TestRobustMissingTrailingNewline pins that the last line is still
// read when the file ends WITHOUT a trailing newline (audit gap 5;
// verifies decision D6's claim that bufio.Reader.ReadBytes returns the
// final line together with io.EOF).
func TestRobustMissingTrailingNewline(t *testing.T) {
	lastLine := `{"v":1,"signal":"log","ts":"1797076800000000002","res":{},"attr":{},"body":"last"}`
	t.Run("last_line_no_newline", func(t *testing.T) {
		dir := writeRunFrames(t, "log", []string{goodLogLine + "\n" + lastLine})
		rows := scanAllRows(t, dir, "log")
		if len(rows) != 2 {
			t.Fatalf("scanned %d rows, want 2 (final line without newline must be read)", len(rows))
		}
		if rows[1].Line != 2 || rows[1].Value["body"] != "last" {
			t.Errorf("last row = line %d body %v, want line 2 body \"last\"", rows[1].Line, rows[1].Value["body"])
		}
	})
	t.Run("single_line_no_newline", func(t *testing.T) {
		dir := writeRunFrames(t, "log", []string{lastLine})
		rows := scanAllRows(t, dir, "log")
		if len(rows) != 1 || rows[0].Value["body"] != "last" {
			t.Errorf("rows = %v, want the single line read", rows)
		}
	})
	t.Run("eof_after_final_line", func(t *testing.T) {
		// Next returns io.EOF exactly after the unterminated final
		// line, and keeps returning it.
		dir := writeRunFrames(t, "log", []string{goodLogLine + "\n" + lastLine})
		r, err := OpenRun(dir)
		if err != nil {
			t.Fatalf("OpenRun: %v", err)
		}
		sc, err := r.Scan("log")
		if err != nil {
			t.Fatalf("Scan: %v", err)
		}
		defer sc.Close()
		for i := 0; i < 2; i++ {
			if _, err := sc.Next(); err != nil {
				t.Fatalf("Next %d: %v", i+1, err)
			}
		}
		for i := 0; i < 2; i++ {
			if _, err := sc.Next(); !errors.Is(err, io.EOF) {
				t.Errorf("Next after end: err = %v, want io.EOF", err)
			}
		}
	})
}

// TestRobustBlankLinesSkipped pins the blank-line behavior (audit gap
// 6, decisions D7/D16): empty and whitespace-only lines are SKIPPED,
// not errors; they still count toward the physical line numbers
// (Row.Line keeps gaps), while row_order stays a dense 1-based
// sequence. A file of only blank lines scans as zero rows.
func TestRobustBlankLinesSkipped(t *testing.T) {
	line2 := `{"v":1,"signal":"log","ts":"1797076800000000002","res":{},"attr":{},"body":"b"}`
	content := "\n" + goodLogLine + "\n   \n\t\n" + line2 + "\n\n"
	dir := writeRunFrames(t, "log", []string{content})

	rows := scanAllRows(t, dir, "log")
	if len(rows) != 2 {
		t.Fatalf("scanned %d rows, want 2 (blank lines skipped)", len(rows))
	}
	// Physical line numbers keep the gaps left by the skipped blank
	// lines: line 1 blank, line 2 first row, lines 3-4 whitespace,
	// line 5 second row, line 6 trailing blank.
	if rows[0].Line != 2 || rows[1].Line != 5 {
		t.Errorf("Row.Line = [%d %d], want [2 5] (blank lines skipped but counted)", rows[0].Line, rows[1].Line)
	}
	if rows[0].Value["body"] != "x" || rows[1].Value["body"] != "b" {
		t.Errorf("bodies = %v, %v", rows[0].Value["body"], rows[1].Value["body"])
	}

	// row_order stays dense across the skipped lines (D16).
	db := openDir(t, dir)
	_, got := queryAll(t, db, "SELECT row_order FROM logs")
	if len(got) != 2 || got[0][0] != int64(1) || got[1][0] != int64(2) {
		t.Errorf("row_order = %v, want dense [1 2]", got)
	}

	t.Run("only_blank_lines", func(t *testing.T) {
		dir := writeRunFrames(t, "log", []string{"\n  \n\t\n"})
		if rows := scanAllRows(t, dir, "log"); len(rows) != 0 {
			t.Errorf("scanned %d rows from a blank-only file, want 0", len(rows))
		}
	})
}
