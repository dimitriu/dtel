package dtelsql

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

// Card 23 (wave 2 review fixes, review-codex-1.txt findings 3, 4, 12
// and 7): envelope and seal integrity regression tests. Every query
// runs on BOTH paths (db.Query direct and db.Prepare + stmt.Query),
// consuming Rows.Next and checking Rows.Err, per the review's
// instructions. Scratch run directories are built in-test for
// manifest disagreement, malformed envelopes, legacy aliases and
// damaged frame boundaries (the review's recommended verification
// section). Each test fails on the unfixed code; verified in a
// scratch worktree at the parent commit (see LEDGER.md). The
// envelope semantics were cross-checked against dtel's own Parse
// with the dtel binary on the same bytes (see doc/07, card 23).

// fixTableOfSignal maps a dtel signal name to its SQL table.
var fixTableOfSignal = map[string]string{"log": "logs", "span": "spans", "metric": "metrics"}

// fixZstd compresses content into a single zstd frame.
func fixZstd(t *testing.T, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatalf("fixZstd: %v", err)
	}
	if _, err := zw.Write([]byte(content)); err != nil {
		t.Fatalf("fixZstd: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("fixZstd: %v", err)
	}
	return buf.Bytes()
}

// fixScratchRun builds a sealed run directory in t.TempDir() from
// raw per-signal data file bytes (already zstd-compressed, possibly
// deliberately damaged) and a manifest listing exactly the signals
// in listed, with the real byte size of each written file (so the
// dtel binary can read the same directory as an oracle). A signal
// with nil data gets no data file.
func fixScratchRun(t *testing.T, files map[string][]byte, listed []string) string {
	t.Helper()
	dir := t.TempDir()
	sizes := map[string]int64{}
	for signal, data := range files {
		name, ok := signalFiles[signal]
		if !ok {
			t.Fatalf("fixScratchRun: unknown signal %q", signal)
		}
		if data == nil {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatalf("fixScratchRun: %v", err)
		}
		sizes[signal] = int64(len(data))
	}
	manifest := map[string]map[string]any{}
	for _, signal := range listed {
		manifest[signal] = map[string]any{"bytes": sizes[signal], "index_sha256": ""}
	}
	mb, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("fixScratchRun: manifest: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), mb, 0o644); err != nil {
		t.Fatalf("fixScratchRun: %v", err)
	}
	return dir
}

// fixRunQuery runs the query on one path ("direct" or "prepared"),
// consumes every row and returns the rows plus the error surfaced at
// query time or the sticky Rows.Err after iteration.
func fixRunQuery(t *testing.T, path string, db *sql.DB, query string, args ...any) ([][]any, error) {
	t.Helper()
	var r *sql.Rows
	var err error
	switch path {
	case "direct":
		r, err = db.Query(query, args...)
	case "prepared":
		var stmt *sql.Stmt
		stmt, err = db.Prepare(query)
		if err == nil {
			defer stmt.Close()
			r, err = stmt.Query(args...)
		}
	default:
		t.Fatalf("unknown path %q", path)
	}
	if err != nil {
		return nil, err
	}
	defer r.Close()
	cols, err := r.Columns()
	if err != nil {
		t.Fatalf("Columns: %v", err)
	}
	var rows [][]any
	for r.Next() {
		vals := make([]any, len(cols))
		dest := make([]any, len(cols))
		for i := range vals {
			dest[i] = &vals[i]
		}
		if err := r.Scan(dest...); err != nil {
			t.Fatalf("Scan: %v", err)
		}
		rows = append(rows, vals)
	}
	return rows, r.Err()
}

// fixDTELBin returns the dtel binary path or skips the test (DTEL_BIN
// override, then the project-local path, then PATH).
func fixDTELBin(t *testing.T) string {
	t.Helper()
	dtel := os.Getenv("DTEL_BIN")
	if dtel == "" {
		dtel, _ = exec.LookPath("dtel")
	}
	if dtel == "" {
		t.Skip("dtel binary unavailable (set DTEL_BIN to override the dtel path)")
	}
	return dtel
}

// ---------------------------------------------------------------------------
// Finding 3: the scanner accepted records with the wrong envelope.
// Every consumed line is now validated against dtel's envelope before
// any WHERE evaluation or projection.
// ---------------------------------------------------------------------------

// TestFix23EnvelopeBeforeWhere puts a valid first row followed by
// each bad-envelope variant on line 2 and requires the query to fail
// naming the file and line 2 - even when WHERE would discard the bad
// row or only row_order is selected - while a streaming LIMIT 1
// (which never reads line 2) still succeeds and ORDER BY ... LIMIT 1
// (a full scan) discovers the error.
func TestFix23EnvelopeBeforeWhere(t *testing.T) {
	variants := []struct {
		name   string
		signal string // file signal; "" means log
		line   string // the bad-envelope line 2
		want   string // expected error substring
	}{
		{"wrong signal", "", `{"v":1,"signal":"span","ts":"1797076800000000002","res":{},"attr":{}}`, `envelope: signal "span" does not match this file`},
		{"legacy sig wrong signal", "", `{"v":1,"sig":"span","ts":"1797076800000000002","res":{},"attr":{}}`, `envelope: signal "span" does not match this file`},
		{"v=2", "", `{"v":2,"signal":"log","ts":"1797076800000000002","res":{},"attr":{}}`, `envelope: field "v" is 2`},
		{"v as string", "", `{"v":"1","signal":"log","ts":"1797076800000000002","res":{},"attr":{}}`, `envelope: field "v" is string`},
		{"ts leading zero", "", `{"v":1,"signal":"log","ts":"01","res":{},"attr":{}}`, `envelope: field "ts" is "01"`},
		{"ts plus sign", "", `{"v":1,"signal":"log","ts":"+1","res":{},"attr":{}}`, `envelope: field "ts" is "+1"`},
		{"ts as number", "", `{"v":1,"signal":"log","ts":2,"res":{},"attr":{}}`, `envelope: field "ts" is number`},
		{"ts missing", "", `{"v":1,"signal":"log","res":{},"attr":{}}`, `envelope: field "ts" is missing`},
		{"res array", "", `{"v":1,"signal":"log","ts":"1797076800000000002","res":[],"attr":{}}`, `envelope: field "res" is array`},
		{"res null", "", `{"v":1,"signal":"log","ts":"1797076800000000002","res":null,"attr":{}}`, `envelope: field "res" is null`},
		{"res missing", "", `{"v":1,"signal":"log","ts":"1797076800000000002","attr":{}}`, `envelope: field "res" is missing`},
		{"attr string", "", `{"v":1,"signal":"log","ts":"1797076800000000002","res":{},"attr":"x"}`, `envelope: field "attr" is string`},
		{"invalid UTF-8", "", "{\"v\":1,\"signal\":\"log\",\"ts\":\"1797076800000000002\",\"res\":{},\"attr\":{},\"body\":\"\xff\"}", "not valid UTF-8"},
		{"wrong signal in spans file", "span", `{"v":1,"signal":"log","ts":"1797076800000000002","res":{},"attr":{}}`, `envelope: signal "log" does not match this file`},
		{"v=2 in metrics file", "metric", `{"v":2,"signal":"metric","ts":"1797076800000000002","res":{},"attr":{}}`, `envelope: field "v" is 2`},
	}
	for _, tc := range variants {
		t.Run(tc.name, func(t *testing.T) {
			signal := tc.signal
			if signal == "" {
				signal = "log"
			}
			good := fmt.Sprintf(`{"v":1,"signal":%q,"ts":"1797076800000000001","res":{},"attr":{}}`, signal)
			dir := writeRun(t, map[string]string{signal: good + "\n" + tc.line + "\n"})
			db := openDir(t, dir)
			table := fixTableOfSignal[signal]
			file := signalFiles[signal]
			for _, path := range []string{"direct", "prepared"} {
				// Only row_order is selected: no field is read, yet
				// the bad envelope on line 2 must fail the query.
				q := "SELECT row_order FROM " + table
				_, err := fixRunQuery(t, path, db, q)
				fixAssertLine2Error(t, path, q, err, file, tc.want)

				// WHERE would discard line 2 (it carries no
				// service), yet the envelope error must still fire.
				q = "SELECT row_order FROM " + table + " WHERE service = 'checkout'"
				_, err = fixRunQuery(t, path, db, q)
				fixAssertLine2Error(t, path, q, err, file, tc.want)

				// ORDER BY runs a full scan inside the first Next,
				// so it must discover the error.
				q = "SELECT row_order FROM " + table + " ORDER BY row_order LIMIT 1"
				_, err = fixRunQuery(t, path, db, q)
				fixAssertLine2Error(t, path, q, err, file, tc.want)

				// LIMIT 1 without ORDER BY stops after the first
				// row: line 2 is never read, so the query succeeds
				// (D19 preserved).
				q = "SELECT row_order FROM " + table + " LIMIT 1"
				rows, err := fixRunQuery(t, path, db, q)
				if err != nil {
					t.Errorf("%s: %q: unexpected error %v (line 2 is never read)", path, q, err)
				} else if len(rows) != 1 || rows[0][0] != int64(1) {
					t.Errorf("%s: %q: rows=%v, want one row [1]", path, q, rows)
				}
			}
		})
	}
}

// fixAssertLine2Error asserts err names the data file, line 2 and the
// expected substring.
func fixAssertLine2Error(t *testing.T, path, query string, err error, file, want string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: %q: expected an error, got none", path, query)
		return
	}
	if !strings.Contains(err.Error(), file) {
		t.Errorf("%s: %q: error %q does not name %s", path, query, err, file)
	}
	if !strings.Contains(err.Error(), "line 2") {
		t.Errorf("%s: %q: error %q does not name line 2", path, query, err)
	}
	if !strings.Contains(err.Error(), want) {
		t.Errorf("%s: %q: error %q does not contain %q", path, query, err, want)
	}
}

// TestFix23HeadlineReproducer is the review's exact reproducer: a
// listed logs.ndjson.zst whose single line carries the wrong
// envelope. Before card 23 SELECT row_order FROM logs returned 1 row;
// it must now fail naming the file and line.
func TestFix23HeadlineReproducer(t *testing.T) {
	cases := []struct {
		name string
		line string
		want string
	}{
		{"wrong signal", `{"v":1,"signal":"span","ts":"1","res":{},"attr":{}}`, `envelope: signal "span" does not match this file`},
		{"v=2 with matching signal", `{"v":2,"signal":"log","ts":"1","res":{},"attr":{}}`, `envelope: field "v" is 2`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeRun(t, map[string]string{"log": tc.line + "\n"})
			db := openDir(t, dir)
			for _, path := range []string{"direct", "prepared"} {
				rows, err := fixRunQuery(t, path, db, "SELECT row_order FROM logs")
				if err == nil {
					t.Errorf("%s: expected an error, got %d rows (the unfixed behavior)", path, len(rows))
					continue
				}
				if !strings.Contains(err.Error(), "logs.ndjson.zst") ||
					!strings.Contains(err.Error(), "line 1") ||
					!strings.Contains(err.Error(), tc.want) {
					t.Errorf("%s: error %q does not name file, line 1 and %q", path, err, tc.want)
				}
			}
		})
	}
}

// TestFix23EnvelopeUnits pins the envelope acceptance matrix through
// the query path on both paths. The semantics were cross-checked
// against dtel's own Parse with the dtel binary on the same bytes:
// dtel rejects every "invalid" case below and accepts every "valid"
// one (doc/07, card 23).
func TestFix23EnvelopeUnits(t *testing.T) {
	valid := []struct {
		name   string
		signal string
		line   string
	}{
		{"canonical log", "log", `{"v":1,"signal":"log","ts":"1","res":{},"attr":{}}`},
		{"legacy sig alone", "log", `{"v":1,"sig":"log","ts":"1","res":{},"attr":{}}`},
		{"both spellings canonical wins", "log", `{"v":1,"signal":"log","sig":"span","ts":"1","res":{},"attr":{}}`},
		{"ts zero", "log", `{"v":1,"signal":"log","ts":"0","res":{},"attr":{}}`},
		{"ts negative", "log", `{"v":1,"signal":"log","ts":"-5","res":{},"attr":{}}`},
		{"ts max int64", "log", `{"v":1,"signal":"log","ts":"9223372036854775807","res":{},"attr":{}}`},
		{"ts min int64", "log", `{"v":1,"signal":"log","ts":"-9223372036854775808","res":{},"attr":{}}`},
		{"res and attr with content", "log", `{"v":1,"signal":"log","ts":"1","res":{"a":1},"attr":{"b":[2]}}`},
		{"span signal", "span", `{"v":1,"signal":"span","ts":"1","res":{},"attr":{}}`},
		{"metric via sig alias", "metric", `{"v":1,"sig":"metric","ts":"1","res":{},"attr":{}}`},
	}
	for _, tc := range valid {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			dir := writeRun(t, map[string]string{tc.signal: tc.line + "\n"})
			db := openDir(t, dir)
			q := "SELECT row_order FROM " + fixTableOfSignal[tc.signal]
			for _, path := range []string{"direct", "prepared"} {
				rows, err := fixRunQuery(t, path, db, q)
				if err != nil {
					t.Errorf("%s: expected the line to be accepted, got %v", path, err)
				} else if len(rows) != 1 {
					t.Errorf("%s: got %d rows, want 1", path, len(rows))
				}
			}
		})
	}
	invalid := []struct {
		name   string
		signal string
		line   string
		want   string
	}{
		{"signal missing", "log", `{"v":1,"ts":"1","res":{},"attr":{}}`, `envelope: field "signal" is missing`},
		{"signal null canonical no fallback", "log", `{"v":1,"signal":null,"sig":"log","ts":"1","res":{},"attr":{}}`, `envelope: field "signal" is null`},
		{"signal wrong type", "log", `{"v":1,"signal":1,"ts":"1","res":{},"attr":{}}`, `envelope: field "signal" is number`},
		{"signal mismatch", "log", `{"v":1,"signal":"span","ts":"1","res":{},"attr":{}}`, "does not match this file"},
		{"sig alias mismatch", "log", `{"v":1,"sig":"span","ts":"1","res":{},"attr":{}}`, "does not match this file"},
		{"canonical wins over matching alias", "span", `{"v":1,"signal":"log","sig":"span","ts":"1","res":{},"attr":{}}`, "does not match this file"},
		{"v missing", "log", `{"signal":"log","ts":"1","res":{},"attr":{}}`, `envelope: field "v" is missing`},
		{"v 2", "log", `{"v":2,"signal":"log","ts":"1","res":{},"attr":{}}`, `envelope: field "v" is 2`},
		{"v 1.0", "log", `{"v":1.0,"signal":"log","ts":"1","res":{},"attr":{}}`, `envelope: field "v" is 1.0`},
		{"v string", "log", `{"v":"1","signal":"log","ts":"1","res":{},"attr":{}}`, `envelope: field "v" is string`},
		{"v bool", "log", `{"v":true,"signal":"log","ts":"1","res":{},"attr":{}}`, `envelope: field "v" is boolean`},
		{"v null", "log", `{"v":null,"signal":"log","ts":"1","res":{},"attr":{}}`, `envelope: field "v" is null`},
		{"res missing", "log", `{"v":1,"signal":"log","ts":"1","attr":{}}`, `envelope: field "res" is missing`},
		{"res null", "log", `{"v":1,"signal":"log","ts":"1","res":null,"attr":{}}`, `envelope: field "res" is null`},
		{"res array", "log", `{"v":1,"signal":"log","ts":"1","res":[],"attr":{}}`, `envelope: field "res" is array`},
		{"attr missing", "log", `{"v":1,"signal":"log","ts":"1","res":{}}`, `envelope: field "attr" is missing`},
		{"attr scalar", "log", `{"v":1,"signal":"log","ts":"1","res":{},"attr":5}`, `envelope: field "attr" is number`},
		{"ts missing", "log", `{"v":1,"signal":"log","res":{},"attr":{}}`, `envelope: field "ts" is missing`},
		{"ts null", "log", `{"v":1,"signal":"log","ts":null,"res":{},"attr":{}}`, `envelope: field "ts" is null`},
		{"ts number", "log", `{"v":1,"signal":"log","ts":1,"res":{},"attr":{}}`, `envelope: field "ts" is number`},
		{"ts empty", "log", `{"v":1,"signal":"log","ts":"","res":{},"attr":{}}`, `envelope: field "ts" is ""`},
		{"ts leading zero", "log", `{"v":1,"signal":"log","ts":"01","res":{},"attr":{}}`, `envelope: field "ts" is "01"`},
		{"ts plus", "log", `{"v":1,"signal":"log","ts":"+1","res":{},"attr":{}}`, `envelope: field "ts" is "+1"`},
		{"ts negative zero", "log", `{"v":1,"signal":"log","ts":"-0","res":{},"attr":{}}`, `envelope: field "ts" is "-0"`},
		{"ts leading space", "log", `{"v":1,"signal":"log","ts":" 1","res":{},"attr":{}}`, `envelope: field "ts" is " 1"`},
		{"ts trailing space", "log", `{"v":1,"signal":"log","ts":"1 ","res":{},"attr":{}}`, `envelope: field "ts" is "1 "`},
		{"ts decimal", "log", `{"v":1,"signal":"log","ts":"1.0","res":{},"attr":{}}`, `envelope: field "ts" is "1.0"`},
		{"ts out of range", "log", `{"v":1,"signal":"log","ts":"9223372036854775808","res":{},"attr":{}}`, `envelope: field "ts" is "9223372036854775808"`},
		{"ts hex", "log", `{"v":1,"signal":"log","ts":"0x1","res":{},"attr":{}}`, `envelope: field "ts" is "0x1"`},
		{"invalid UTF-8 in string", "log", "{\"v\":1,\"signal\":\"log\",\"ts\":\"1\",\"res\":{},\"attr\":{},\"body\":\"\xff\"}", "not valid UTF-8"},
		{"invalid UTF-8 in key", "log", "{\"v\":1,\"signal\":\"log\",\"ts\":\"1\",\"res\":{},\"attr\":{},\"\xfe\":1}", "not valid UTF-8"},
	}
	for _, tc := range invalid {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			dir := writeRun(t, map[string]string{tc.signal: tc.line + "\n"})
			db := openDir(t, dir)
			q := "SELECT row_order FROM " + fixTableOfSignal[tc.signal]
			for _, path := range []string{"direct", "prepared"} {
				rows, err := fixRunQuery(t, path, db, q)
				if err == nil {
					t.Errorf("%s: expected an envelope error, got %d rows", path, len(rows))
					continue
				}
				if !strings.Contains(err.Error(), tc.want) {
					t.Errorf("%s: error %q does not contain %q", path, err, tc.want)
				}
				if !strings.Contains(err.Error(), signalFiles[tc.signal]) ||
					!strings.Contains(err.Error(), "line 1") {
					t.Errorf("%s: error %q does not name file and line 1", path, err)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Finding 4: unlisted signal files could supply rows from outside the
// seal, and a JSON null manifest was accepted. Membership is now
// consulted BEFORE opening a file, and a null manifest is rejected
// while {} remains a valid empty seal.
// ---------------------------------------------------------------------------

// TestFix23SealMembership covers the four listed/present combinations
// through Ping and through queries on both paths.
func TestFix23SealMembership(t *testing.T) {
	const row = `{"v":1,"signal":"log","ts":"1","res":{},"attr":{}}` + "\n"
	good := fixZstd(t, row)

	t.Run("listed and present", func(t *testing.T) {
		dir := fixScratchRun(t, map[string][]byte{"log": good}, []string{"log"})
		db := openDir(t, dir)
		if err := db.Ping(); err != nil {
			t.Fatalf("Ping: %v", err)
		}
		for _, path := range []string{"direct", "prepared"} {
			rows, err := fixRunQuery(t, path, db, "SELECT row_order FROM logs")
			if err != nil || len(rows) != 1 {
				t.Errorf("%s: rows=%v err=%v, want 1 row and no error", path, rows, err)
			}
		}
	})

	t.Run("listed but missing", func(t *testing.T) {
		dir := fixScratchRun(t, nil, []string{"log"})
		db := openDir(t, dir)
		// Ping validates the directory and manifest only (D28); the
		// damaged run surfaces at query time.
		if err := db.Ping(); err != nil {
			t.Fatalf("Ping: %v", err)
		}
		for _, path := range []string{"direct", "prepared"} {
			_, err := fixRunQuery(t, path, db, "SELECT row_order FROM logs")
			if err == nil || !strings.Contains(err.Error(), "logs.ndjson.zst") {
				t.Errorf("%s: expected a missing-file error naming logs.ndjson.zst, got %v", path, err)
			}
		}
	})

	t.Run("unlisted but present is empty", func(t *testing.T) {
		// The review's scenario: a {} manifest plus a stale logs
		// file. Before card 23 the scanner opened the file first and
		// read its rows; membership is now consulted BEFORE opening.
		dir := fixScratchRun(t, map[string][]byte{"log": good}, nil)
		db := openDir(t, dir)
		if err := db.Ping(); err != nil {
			t.Fatalf("Ping: %v", err)
		}
		for _, path := range []string{"direct", "prepared"} {
			rows, err := fixRunQuery(t, path, db, "SELECT row_order FROM logs")
			if err != nil || len(rows) != 0 {
				t.Errorf("%s: rows=%v err=%v, want 0 rows and no error (a stale file is outside the seal)", path, rows, err)
			}
		}
	})

	t.Run("unlisted unreadable file is never opened", func(t *testing.T) {
		dir := fixScratchRun(t, map[string][]byte{"log": good}, nil)
		name := filepath.Join(dir, "logs.ndjson.zst")
		if err := os.Chmod(name, 0o000); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		defer os.Chmod(name, 0o644)
		db := openDir(t, dir)
		for _, path := range []string{"direct", "prepared"} {
			rows, err := fixRunQuery(t, path, db, "SELECT row_order FROM logs")
			if err != nil || len(rows) != 0 {
				t.Errorf("%s: rows=%v err=%v, want 0 rows and no error (the unlisted file must not be opened)", path, rows, err)
			}
		}
	})

	t.Run("unlisted garbage file is never opened", func(t *testing.T) {
		dir := fixScratchRun(t, map[string][]byte{"log": []byte("this is not zstd data")}, nil)
		db := openDir(t, dir)
		for _, path := range []string{"direct", "prepared"} {
			rows, err := fixRunQuery(t, path, db, "SELECT row_order FROM logs")
			if err != nil || len(rows) != 0 {
				t.Errorf("%s: rows=%v err=%v, want 0 rows and no error", path, rows, err)
			}
		}
	})

	t.Run("unlisted and missing", func(t *testing.T) {
		dir := fixScratchRun(t, nil, []string{"span"})
		db := openDir(t, dir)
		if err := db.Ping(); err != nil {
			t.Fatalf("Ping: %v", err)
		}
		for _, path := range []string{"direct", "prepared"} {
			rows, err := fixRunQuery(t, path, db, "SELECT row_order FROM logs")
			if err != nil || len(rows) != 0 {
				t.Errorf("%s: rows=%v err=%v, want 0 rows and no error (D9)", path, rows, err)
			}
		}
	})

	t.Run("stale file alongside a listed other signal", func(t *testing.T) {
		// The manifest lists span only; a stale logs file must not
		// leak rows into logs queries.
		dir := fixScratchRun(t, map[string][]byte{"log": good}, []string{"span"})
		db := openDir(t, dir)
		for _, path := range []string{"direct", "prepared"} {
			rows, err := fixRunQuery(t, path, db, "SELECT row_order FROM logs")
			if err != nil || len(rows) != 0 {
				t.Errorf("%s: rows=%v err=%v, want 0 rows and no error", path, rows, err)
			}
		}
	})
}

// TestFix23NullManifest pins that a JSON null manifest is rejected
// (it unmarshals to a nil map without an error, which before card 23
// let Ping succeed) while {} remains a valid empty seal.
func TestFix23NullManifest(t *testing.T) {
	const row = `{"v":1,"signal":"log","ts":"1","res":{},"attr":{}}` + "\n"
	good := fixZstd(t, row)

	dir := fixScratchRun(t, map[string][]byte{"log": good}, []string{"log"})
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("null"), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
	db := openDir(t, dir)
	if err := db.Ping(); err == nil {
		t.Errorf("Ping with a null manifest: expected an error, got nil")
	} else if !strings.Contains(err.Error(), "invalid manifest") {
		t.Errorf("Ping error %q is not the null-manifest error", err)
	}
	for _, path := range []string{"direct", "prepared"} {
		_, err := fixRunQuery(t, path, db, "SELECT row_order FROM logs")
		if err == nil {
			t.Errorf("%s: query with a null manifest: expected an error, got none", path)
		} else if !strings.Contains(err.Error(), "invalid manifest") {
			t.Errorf("%s: query error %q is not the null-manifest error", path, err)
		}
	}

	// {} remains a valid empty seal: Ping succeeds and the signal
	// reads as empty (D9).
	dir2 := fixScratchRun(t, map[string][]byte{"log": good}, nil)
	db2 := openDir(t, dir2)
	if err := db2.Ping(); err != nil {
		t.Errorf("Ping with an empty {} manifest: %v", err)
	}
	rows, err := fixRunQuery(t, "direct", db2, "SELECT row_order FROM logs")
	if err != nil || len(rows) != 0 {
		t.Errorf("empty seal: rows=%v err=%v, want 0 rows and no error", rows, err)
	}
}

// ---------------------------------------------------------------------------
// Finding 12: LIMIT could hide a decompression error on the row it
// returns. Only a clean EOF may now terminate a final record without
// a trailing newline; a non-EOF read error fails with file and line
// context.
// ---------------------------------------------------------------------------

// TestFix23LimitVsDecompressionDamage covers the review's three
// required shapes on both paths.
func TestFix23LimitVsDecompressionDamage(t *testing.T) {
	const row = `{"v":1,"signal":"log","ts":"1","res":{},"attr":{}}`

	t.Run("unterminated final row plus junk fails even with LIMIT 1", func(t *testing.T) {
		// The review's reproducer: one valid log object WITHOUT a
		// final newline, then four literal junk bytes appended to
		// the compressed file. Before card 23 "SELECT row_order FROM
		// logs LIMIT 1" could succeed: the scanner returned the
		// decoded fragment and swallowed the accompanying read
		// error, and LIMIT closed the rows before the next read.
		data := append(fixZstd(t, row), []byte("junk")...)
		dir := fixScratchRun(t, map[string][]byte{"log": data}, []string{"log"})
		db := openDir(t, dir)
		for _, path := range []string{"direct", "prepared"} {
			for _, q := range []string{"SELECT row_order FROM logs LIMIT 1", "SELECT row_order FROM logs"} {
				rows, err := fixRunQuery(t, path, db, q)
				if err == nil {
					t.Errorf("%s: %q: expected a decompression error, got %d rows", path, q, len(rows))
					continue
				}
				t.Logf("%s: %q: error: %v", path, q, err)
				if !strings.Contains(err.Error(), "logs.ndjson.zst") ||
					!strings.Contains(err.Error(), "line 1") ||
					!strings.Contains(err.Error(), "reading:") {
					t.Errorf("%s: %q: error %q does not preserve file, line 1 and the underlying read error", path, q, err)
				}
			}
		}
	})

	t.Run("clean unterminated final line at EOF still reads", func(t *testing.T) {
		// Only a NON-EOF error invalidates an unterminated final
		// fragment; a clean EOF still delivers it (D6/D41).
		dir := fixScratchRun(t, map[string][]byte{"log": fixZstd(t, row)}, []string{"log"})
		db := openDir(t, dir)
		for _, path := range []string{"direct", "prepared"} {
			rows, err := fixRunQuery(t, path, db, "SELECT row_order FROM logs")
			if err != nil || len(rows) != 1 || rows[0][0] != int64(1) {
				t.Errorf("%s: rows=%v err=%v, want one row [1] and no error", path, rows, err)
			}
		}
	})

	t.Run("newline-complete first row keeps early stop", func(t *testing.T) {
		// A newline-complete first row followed by unread damage:
		// LIMIT 1 without ORDER BY still stops early and succeeds
		// (D19), while a full scan - streaming or ORDER BY -
		// discovers the damage.
		data := append(fixZstd(t, row+"\n"), []byte("junk")...)
		dir := fixScratchRun(t, map[string][]byte{"log": data}, []string{"log"})
		db := openDir(t, dir)
		for _, path := range []string{"direct", "prepared"} {
			rows, err := fixRunQuery(t, path, db, "SELECT row_order FROM logs LIMIT 1")
			if err != nil || len(rows) != 1 || rows[0][0] != int64(1) {
				t.Errorf("%s: LIMIT 1: rows=%v err=%v, want one row [1] and no error (early stop preserved)", path, rows, err)
			}
			_, err = fixRunQuery(t, path, db, "SELECT row_order FROM logs")
			if err == nil {
				t.Errorf("%s: full scan: expected a decompression error, got none", path)
			} else if !strings.Contains(err.Error(), "logs.ndjson.zst") ||
				!strings.Contains(err.Error(), "line 2") {
				t.Errorf("%s: full scan: error %q does not name file and line 2", path, err)
			}
			_, err = fixRunQuery(t, path, db, "SELECT row_order FROM logs ORDER BY row_order LIMIT 1")
			if err == nil {
				t.Errorf("%s: ORDER BY LIMIT 1: expected a decompression error, got none", path)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// Finding 7: legacy captures silently lost their service. The shared
// aliasField lookup now falls back to "svc" only when "service" is
// absent, with canonical-key precedence, on all three tables; the
// same precedence applies to "sig" during envelope validation.
// ---------------------------------------------------------------------------

// TestFix23LegacyServiceAlias pins the service column alias behavior
// on all three tables: alias alone, both spellings with conflicting
// values (canonical wins), an explicitly null canonical key (NULL, no
// fallback) and canonical only.
func TestFix23LegacyServiceAlias(t *testing.T) {
	for _, signal := range []string{"log", "span", "metric"} {
		t.Run(fixTableOfSignal[signal], func(t *testing.T) {
			sig := fmt.Sprintf(`"signal":%q`, signal)
			other := "span"
			if signal == "span" {
				other = "log"
			}
			lines := []string{
				// Row 1: aliases alone - dtel's TestSignalAndService
				// row shape.
				fmt.Sprintf(`{"v":1,"ts":"1","sig":%q,"svc":"pay","res":{},"attr":{}}`, signal),
				// Row 2: both spellings, conflicting values; the
				// canonical key wins for service AND for the
				// envelope signal.
				fmt.Sprintf(`{"v":1,%s,"sig":%q,"ts":"2","service":"canonical","svc":"alias","res":{},"attr":{}}`, sig, other),
				// Row 3: explicitly null canonical key: NULL, no
				// fallback to the alias.
				fmt.Sprintf(`{"v":1,%s,"ts":"3","service":null,"svc":"alias","res":{},"attr":{}}`, sig),
				// Row 4: canonical only.
				fmt.Sprintf(`{"v":1,%s,"ts":"4","service":"pay","res":{},"attr":{}}`, sig),
			}
			dir := writeRun(t, map[string]string{signal: strings.Join(lines, "\n") + "\n"})
			db := openDir(t, dir)
			table := fixTableOfSignal[signal]
			for _, path := range []string{"direct", "prepared"} {
				rows, err := fixRunQuery(t, path, db, "SELECT row_order, service FROM "+table+" ORDER BY row_order")
				if err != nil {
					t.Fatalf("%s: SELECT service: %v", path, err)
				}
				want := [][]any{{int64(1), "pay"}, {int64(2), "canonical"}, {int64(3), nil}, {int64(4), "pay"}}
				if !reflect.DeepEqual(rows, want) {
					t.Errorf("%s: SELECT row_order, service: rows=%v, want %v", path, rows, want)
				}

				// The alias row must match the filter (the finding:
				// before card 23 it read NULL and was dropped).
				rows, err = fixRunQuery(t, path, db, "SELECT row_order FROM "+table+" WHERE service = 'pay' ORDER BY row_order")
				if err != nil {
					t.Fatalf("%s: WHERE service = 'pay': %v", path, err)
				}
				if !reflect.DeepEqual(fixRowOrders(rows), []int64{1, 4}) {
					t.Errorf("%s: WHERE service = 'pay': row_order=%v, want [1 4]", path, fixRowOrders(rows))
				}

				// Canonical key wins over the alias on both sides.
				rows, err = fixRunQuery(t, path, db, "SELECT row_order FROM "+table+" WHERE service = 'alias' ORDER BY row_order")
				if err != nil {
					t.Fatalf("%s: WHERE service = 'alias': %v", path, err)
				}
				if len(rows) != 0 {
					t.Errorf("%s: WHERE service = 'alias': row_order=%v, want no rows (canonical wins)", path, fixRowOrders(rows))
				}

				// The explicitly null canonical key yields NULL.
				rows, err = fixRunQuery(t, path, db, "SELECT row_order FROM "+table+" WHERE service IS NULL ORDER BY row_order")
				if err != nil {
					t.Fatalf("%s: WHERE service IS NULL: %v", path, err)
				}
				if !reflect.DeepEqual(fixRowOrders(rows), []int64{3}) {
					t.Errorf("%s: WHERE service IS NULL: row_order=%v, want [3]", path, fixRowOrders(rows))
				}
			}
		})
	}
}

// fixRowOrders extracts column 0 of every row as int64 row_order.
func fixRowOrders(rows [][]any) []int64 {
	var out []int64
	for _, r := range rows {
		out = append(out, r[0].(int64))
	}
	return out
}

// TestFix23AliasVsDtelFilter compares the driver's alias resolution
// with dtel's own --service filter on the same rows (dtel resolves
// the aliases for filtering; its TestSignalAndService row is row 1
// below). Skips when the dtel binary is unavailable.
func TestFix23AliasVsDtelFilter(t *testing.T) {
	dtel := fixDTELBin(t)
	lines := []string{
		`{"v":1,"ts":"1","sig":"log","svc":"pay","res":{},"attr":{}}`,
		`{"v":1,"signal":"log","sig":"span","ts":"2","service":"canonical","svc":"alias","res":{},"attr":{}}`,
		`{"v":1,"signal":"log","ts":"3","service":null,"svc":"alias","res":{},"attr":{}}`,
		`{"v":1,"signal":"log","ts":"4","service":"pay","res":{},"attr":{}}`,
	}
	dir := fixScratchRun(t, map[string][]byte{"log": fixZstd(t, strings.Join(lines, "\n")+"\n")}, []string{"log"})
	db := openDir(t, dir)

	cases := []struct {
		service  string
		wantDtel []string // substrings identifying the expected dtel output lines
		wantRows []int64  // expected driver row_order values
	}{
		{"pay", []string{`"svc":"pay"`, `"service":"pay"`}, []int64{1, 4}},
		{"canonical", []string{`"service":"canonical"`}, []int64{2}},
		{"alias", nil, nil}, // the canonical key wins on both sides
	}
	for _, tc := range cases {
		out, err := exec.Command(dtel, "-f", dir, "slice", "--service", tc.service).CombinedOutput()
		if err != nil {
			t.Fatalf("dtel slice --service %s: %v\n%s", tc.service, err, out)
		}
		var dtelLines []string
		for _, l := range strings.Split(string(out), "\n") {
			if strings.TrimSpace(l) != "" {
				dtelLines = append(dtelLines, l)
			}
		}
		if len(dtelLines) != len(tc.wantDtel) {
			t.Errorf("dtel --service %s: got %d lines %q, want %d", tc.service, len(dtelLines), dtelLines, len(tc.wantDtel))
		}
		for _, want := range tc.wantDtel {
			found := false
			for _, l := range dtelLines {
				if strings.Contains(l, want) {
					found = true
				}
			}
			if !found {
				t.Errorf("dtel --service %s: no output line contains %s (got %q)", tc.service, want, dtelLines)
			}
		}
		for _, path := range []string{"direct", "prepared"} {
			rows, err := fixRunQuery(t, path, db, "SELECT row_order FROM logs WHERE service = ? ORDER BY row_order", tc.service)
			if err != nil {
				t.Errorf("%s: WHERE service = %q: %v", path, tc.service, err)
				continue
			}
			if got := fixRowOrders(rows); !reflect.DeepEqual(got, tc.wantRows) {
				t.Errorf("%s: WHERE service = %q: row_order %v, want %v (dtel selected %d lines)",
					path, tc.service, got, tc.wantRows, len(dtelLines))
			}
		}
	}
}
