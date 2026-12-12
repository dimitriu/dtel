package telemetry

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func writer(t *testing.T) (string, *Writer) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "evidence")
	w, err := Create(dir)
	check(t, err)
	return dir, w
}

func appendLine(t *testing.T, w *Writer, s string) {
	t.Helper()
	r, err := Parse([]byte(s))
	check(t, err)
	check(t, w.Append(r))
}

func frames(t *testing.T) (string, []string) {
	t.Helper()
	dir, w := writer(t)
	rows := []string{line("log", 30, "foo"), line("log", 20, "bar"), line("log", 10, "foo")}
	for _, s := range rows {
		appendLine(t, w, s)
		check(t, w.Flush())
	}
	check(t, w.Close())
	return dir, rows
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	check(t, err)
	return b
}

func expectRows(t *testing.T, dir string, q Query, want []string) {
	t.Helper()
	var got []string
	check(t, ScanDir(t.Context(), dir, q, collect(&got)))
	if !slices.Equal(got, want) {
		t.Fatalf("query %+v: got %d rows, want %d", q, len(got), len(want))
	}
}

func TestExclusiveWriter(t *testing.T) {
	dir, w := writer(t)
	if _, err := Create(dir); !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	check(t, w.Close())
	expectRows(t, dir, Query{}, nil)
	if w.Append(Record{}) == nil || w.Flush() == nil || w.Close() == nil {
		t.Error("use after close")
	}
	if _, err := Create(dir); !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
}

func TestFilesAndLimits(t *testing.T) {
	dir, w := writer(t)
	a, b, c, d := line("span", 99, "x"), line("metric", 23, "z"), line("log", 0, "y"), line("log", 1, "z")
	for _, s := range []string{a, b, c, d} {
		appendLine(t, w, s)
		check(t, w.Flush())
	}
	check(t, w.Close())
	expectRows(t, dir, Query{}, []string{c, d, a, b})
	expectRows(t, dir, Query{Limit: 1}, []string{c})
	expectRows(t, dir, Query{Limit: 2}, []string{c, d})
	expectRows(t, dir, Query{Limit: 3}, []string{c, d, a})
	expectRows(t, dir, Query{Signals: []string{"metric", "log"}, Service: "z", Limit: 2}, []string{d, b})
	for _, s := range []string{"logs", "spans", "metrics"} {
		if len(read(t, filepath.Join(dir, s+".idx"))) == 0 {
			t.Fatal(s)
		}
	}
}

func TestInteroperability(t *testing.T) {
	dir, rows := frames(t)
	path := filepath.Join(dir, "logs.ndjson.zst")
	var got []string
	check(t, Scan(t.Context(), bytes.NewReader(read(t, path)), Query{}, collect(&got)))
	if !slices.Equal(got, rows) {
		t.Fatal(got)
	}
	zstd, err := exec.LookPath("zstd")
	if err != nil {
		t.Skip("external zstd not installed")
	}
	data, err := exec.Command(zstd, "-dc", path).Output()
	check(t, err)
	if string(data) != strings.Join(rows, "\n")+"\n" {
		t.Fatal("independent decoder disagrees")
	}
}

func TestIndexFallback(t *testing.T) {
	for _, mode := range []string{"missing", "short", "damaged", "swapped"} {
		t.Run(mode, func(t *testing.T) {
			dir, rows := frames(t)
			idx := filepath.Join(dir, "logs.idx")
			b := read(t, idx)
			switch mode {
			case "missing":
				check(t, os.Remove(idx))
			case "short":
				check(t, os.Truncate(idx, entrySize+4))
			case "damaged":
				b[entrySize+13] ^= 1
				check(t, os.WriteFile(idx, b, 0600))
			case "swapped":
				other, w := writer(t)
				for range rows {
					appendLine(t, w, line("log", 90, "foo"))
					check(t, w.Flush())
				}
				check(t, w.Close())
				check(t, os.WriteFile(idx, read(t, filepath.Join(other, "logs.idx")), 0600))
			}
			expectRows(t, dir, Query{From: ns(10), To: ns(30)}, rows[1:])
		})
	}
}

func TestFrameSkippingAndCorruption(t *testing.T) {
	dir, rows := frames(t)
	path := filepath.Join(dir, "logs.ndjson.zst")
	b := read(t, path)
	b[0] ^= 1
	check(t, os.WriteFile(path, b, 0600))
	expectRows(t, dir, Query{To: ns(30)}, rows[1:])
	if ScanDir(t.Context(), dir, Query{}, collect(new([]string))) == nil {
		t.Fatal("corrupt frame accepted")
	}
}

func TestDataLoss(t *testing.T) {
	for _, mode := range []string{"torn", "whole-frame", "missing-file"} {
		t.Run(mode, func(t *testing.T) {
			dir, rows := frames(t)
			path := filepath.Join(dir, "logs.ndjson.zst")
			switch mode {
			case "torn":
				check(t, os.Truncate(path, int64(len(read(t, path))-1)))
			case "whole-frame":
				idx := read(t, filepath.Join(dir, "logs.idx"))
				check(t, os.Truncate(path, int64(order.Uint64(idx[2*entrySize:]))))
			case "missing-file":
				check(t, os.Remove(path))
			}
			var got []string
			if ScanDir(t.Context(), dir, Query{}, collect(&got)) == nil {
				t.Fatal("silent data loss")
			}
			if mode != "missing-file" && !slices.Equal(got, rows[:2]) {
				t.Fatalf("recovered %d rows", len(got))
			}
		})
	}
}

func TestIndexedMatchesIndependentOracle(t *testing.T) {
	rng := rand.New(rand.NewPCG(1234, 56))
	dir, w := writer(t)
	type point struct {
		ts        int64
		svc, text string
	}
	var all []point
	for i := range 3000 {
		ts := rng.Int64N(1000)
		svc := []string{"a", "b"}[i%2]
		s := line("log", ts, svc)
		appendLine(t, w, s)
		all = append(all, point{ts, svc, s})
	}
	check(t, w.Close())
	if len(read(t, filepath.Join(dir, "logs.idx"))) <= entrySize {
		t.Fatal("expected automatic frame splitting")
	}
	for range 40 {
		lo := rng.Int64N(1000)
		hi := lo + rng.Int64N(200)
		limit := rng.IntN(200)
		var want []string
		for _, p := range all {
			if p.svc == "b" && p.ts >= lo && p.ts < hi {
				want = append(want, p.text)
				if len(want) == limit {
					break
				}
			}
		}
		expectRows(t, dir, Query{Service: "b", From: &lo, To: &hi, Limit: limit}, want)
	}
}

func TestLargeFrame(t *testing.T) {
	dir, w := writer(t)
	s := line("span", 99, strings.Repeat("x", frameSize*3))
	appendLine(t, w, s)
	check(t, w.Close())
	expectRows(t, dir, Query{}, []string{s})
}

func TestLivePublication(t *testing.T) {
	dir, w := writer(t)
	a, b := line("log", 1, "a"), line("log", 2, "b")
	appendLine(t, w, a)
	check(t, w.Flush())
	appendLine(t, w, b)
	for range 4 {
		var got []string
		err := ScanDir(t.Context(), dir, Query{}, collect(&got))
		if !errors.Is(err, ErrIncomplete) || !slices.Equal(got, []string{a}) {
			t.Fatal(got, err)
		}
	}
	check(t, w.Close())
	expectRows(t, dir, Query{}, []string{a, b})
}

func TestConcurrentReaders(t *testing.T) {
	dir, w := writer(t)
	const count = 40
	rows := make([]string, count)
	for i := range rows {
		rows[i] = line("log", int64(i), "x")
	}
	start := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		<-start
		for _, s := range rows {
			r, err := Parse([]byte(s))
			if err == nil {
				err = w.Append(r)
			}
			if err == nil {
				err = w.Flush()
			}
			if err != nil {
				done <- err
				return
			}
		}
		done <- w.Close()
	}()
	close(start)
	for range 10 {
		var got []string
		err := ScanDir(t.Context(), dir, Query{}, collect(&got))
		if err != nil && !errors.Is(err, ErrIncomplete) {
			t.Error(err)
		}
		if len(got) > len(rows) || !slices.Equal(got, rows[:len(got)]) {
			t.Error("snapshot is not a prefix")
		}
	}
	check(t, <-done)
	expectRows(t, dir, Query{}, rows)
}

func TestReaderCannotSeeUnpublishedTail(t *testing.T) {
	dir, w := writer(t)
	a := line("log", 1, "a")
	appendLine(t, w, a)
	check(t, w.Flush())
	appendLine(t, w, line("log", 2, "b"))
	check(t, w.Abort())
	check(t, os.Truncate(filepath.Join(dir, "logs.idx"), entrySize+6))
	var got []string
	err := ScanDir(t.Context(), dir, Query{}, collect(&got))
	if !errors.Is(err, ErrIncomplete) || !slices.Equal(got, []string{a}) {
		t.Fatal(got, err)
	}
}

func TestWriteFailureIsTerminal(t *testing.T) {
	for _, which := range []string{"index", "data"} {
		t.Run(which, func(t *testing.T) {
			dir, w := writer(t)
			appendLine(t, w, line("log", 0, "x"))
			f := w.files["log"]
			if which == "index" {
				check(t, f.index.Close())
			} else {
				check(t, f.data.Close())
			}
			if w.Flush() == nil || w.Append(Record{}) == nil || w.Close() == nil {
				t.Fatal("write error lost")
			}
			if _, err := os.Stat(filepath.Join(dir, "manifest.json")); !os.IsNotExist(err) {
				t.Fatal(err)
			}
		})
	}
}

func TestManifestMatchesFiles(t *testing.T) {
	dir, _ := frames(t)
	var manifest map[string]struct {
		Bytes int64
		Index string `json:"index_sha256"`
	}
	check(t, json.Unmarshal(read(t, filepath.Join(dir, "manifest.json")), &manifest))
	meta := manifest["log"]
	sum := sha256.Sum256(read(t, filepath.Join(dir, "logs.idx")))
	if len(manifest) != 1 || meta.Bytes != int64(len(read(t, filepath.Join(dir, "logs.ndjson.zst")))) || meta.Index != hex.EncodeToString(sum[:]) {
		t.Fatal("manifest does not describe the published files", manifest)
	}
}
func TestDirectoryCallbackErrorAndCancellation(t *testing.T) {
	dir, _ := frames(t)
	stop := errors.New("stop")
	err := ScanDir(t.Context(), dir, Query{}, func(Record) error { return stop })
	if !errors.Is(err, stop) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	n := 0
	err = ScanDir(ctx, dir, Query{}, func(Record) error { n++; cancel(); return nil })
	if !errors.Is(err, context.Canceled) || n != 1 {
		t.Fatal(n, err)
	}
}

func TestMatchAcrossFrames(t *testing.T) {
	dir, rows := frames(t)
	// The first row fails the time filter, the second fails the regexp.
	// Only the third counts toward the limit, including on index fallback.
	re := regexp.MustCompile(`"svc":"fo+"`)
	q := Query{To: ns(30), Limit: 1, Match: re.Match}
	expectRows(t, dir, q, rows[2:])
	check(t, os.Remove(filepath.Join(dir, "logs.idx")))
	expectRows(t, dir, q, rows[2:])
}
