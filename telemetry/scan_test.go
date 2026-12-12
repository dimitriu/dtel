package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
)

const trace = "0123456789abcdef0123456789abcdef"

func line(sig string, ts int64, svc string) string {
	return fmt.Sprintf(`{"v":1,"ts":"%d","sig":"%s","svc":"%s","trace_id":"%s","attr":{"id":9007199254740993},"res":{}}`, ts, sig, svc, trace)
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func ns(n int64) *int64 { return &n }

func collect(rows *[]string) func(Record) error {
	return func(r Record) error { *rows = append(*rows, string(r.Raw)); return nil }
}

func TestParseEnvelope(t *testing.T) {
	good := line("span", 1750000000000000001, "pay")
	r, err := Parse([]byte(good))
	check(t, err)
	if r.Time != 1750000000000000001 || r.Signal != "span" || r.TraceID != trace || r.Service != "pay" || string(r.Raw) != good {
		t.Fatal(r)
	}
	for _, bad := range []string{
		"", "null", "{}", "{", good + "\n", good + good,
		strings.Replace(good, "span", "unknown", 1),
		strings.Replace(good, `"v":1`, `"v":2`, 1),
		strings.Replace(good, `"res":{}`, `"res":null`, 1),
		strings.Replace(good, `"attr":{`, `"ignored":{`, 1),
		strings.Replace(good, `"1750000000000000001"`, `1`, 1),
		strings.Replace(good, "pay", "\xff", 1),
	} {
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestScan(t *testing.T) {
	a, b, c, d := line("log", 30, "pay"), line("log", 10, "pay"), line("span", 20, "pay"), line("metric", 12, "auth")
	input := strings.Join([]string{a, b, c, d}, "\r\n")
	for _, tc := range []struct {
		name string
		q    Query
		want []string
	}{
		{"all", Query{}, []string{a, b, c, d}},
		{"half-open", Query{From: ns(10), To: ns(20)}, []string{b, d}},
		{"empty", Query{From: ns(20), To: ns(20)}, nil},
		{"intersection", Query{Signals: []string{"log", "span"}, From: ns(10), To: ns(30), Service: "pay", TraceID: trace}, []string{b, c}},
		{"after-filter-limit", Query{From: ns(11), Service: "pay", Limit: 2}, []string{a, c}},
		{"trace-miss", Query{TraceID: strings.Repeat("b", 32)}, nil},
		{"service", Query{Service: "auth"}, []string{d}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			check(t, Scan(t.Context(), strings.NewReader(input), tc.q, collect(&got)))
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
	for _, q := range []Query{{Limit: -1}, {From: ns(2), To: ns(1)}, {Signals: []string{"bogus"}}} {
		if Scan(t.Context(), strings.NewReader(""), q, nil) == nil {
			t.Errorf("accepted invalid query %+v", q)
		}
	}
}

func TestScanStops(t *testing.T) {
	data := line("log", 1, "a") + "\ninvalid\n"
	var rows []string
	check(t, Scan(t.Context(), strings.NewReader(data), Query{Limit: 1}, collect(&rows)))
	if len(rows) != 1 {
		t.Fatal(rows)
	}
	stop := errors.New("stop")
	err := Scan(t.Context(), strings.NewReader(data), Query{}, func(Record) error { return stop })
	if !errors.Is(err, stop) {
		t.Fatal(err)
	}
	err = Scan(t.Context(), strings.NewReader(data), Query{}, collect(&rows))
	if err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := Scan(ctx, strings.NewReader(data), Query{}, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := Scan(t.Context(), io.LimitReader(strings.NewReader(data), 0), Query{}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestLineSize(t *testing.T) {
	for _, size := range []int{100000, maxRow, maxRow + 1} {
		raw := line("log", 0, "")
		raw = line("log", 0, strings.Repeat("x", size-len(raw))) + "\n"
		n := 0
		err := Scan(t.Context(), strings.NewReader(raw), Query{}, func(Record) error { n++; return nil })
		if size <= maxRow && (err != nil || n != 1) || size > maxRow && (err == nil || n != 0) {
			t.Fatalf("%d: rows=%d err=%v", size, n, err)
		}
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(line("metric", 0, "x")))
	f.Add([]byte("{"))
	f.Fuzz(func(t *testing.T, b []byte) {
		r, err := Parse(b)
		if err == nil && (!json.Valid(r.Raw) || !bytes.Equal(r.Raw, b)) {
			t.Fatal("changed or invalid JSON")
		}
	})
}
