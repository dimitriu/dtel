package main

import (
	"bytes"
	"encoding/csv"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"dtel/telemetry"
)

const row = `{"v":1,"ts":"1704067200000000001","sig":"log","svc":"pay","trace_id":"abcdef0123456789abcdef0123456789","body":"a,\"b\"\nc","res":{},"attr":{"k":true},"id":9007199254740993,"nil":null}`
const span = `{"v":1,"ts":"1704067200000000002","sig":"span","svc":"auth","res":{},"attr":{}}`

func invoke(t *testing.T, input string, args ...string) string {
	t.Helper()
	var out bytes.Buffer
	if err := run(t.Context(), args, strings.NewReader(input), &out); err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	return out.String()
}

// Give fixtures stable names so archive ordering is deterministic.
func writeRun(t *testing.T, dir, input string, args ...string) {
	t.Helper()
	root := t.TempDir()
	if got := invoke(t, input, append([]string{"write", "--store", root}, args...)...); got != "" {
		t.Fatal(got)
	}
	runs, err := os.ReadDir(root)
	if err != nil || len(runs) != 1 || len(runs[0].Name()) != 32 {
		t.Fatal(runs, err)
	}
	if err := os.Rename(filepath.Join(root, runs[0].Name()), dir); err != nil {
		t.Fatal(err)
	}
}

func TestCLI(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "run")
	rows := row + "\n" + span + "\n"
	t.Setenv("DTEL_DIR", "")
	writeRun(t, dir, rows)
	filters := []string{
		"slice", "--svc", "pay", "--sig", "log,span",
		"--trace", "ABCDEF0123456789ABCDEF0123456789",
		"--from", "2024-01-01T00:00:00.000000001Z",
		"--to", "2024-01-01T00:00:00.000000002Z",
	}
	for _, source := range [][]string{{"-"}, {"-f", dir}, {filepath.Join(dir, "logs.ndjson.zst")}} {
		got := invoke(t, rows, append(filters, source...)...)
		if got != row+"\n" {
			t.Errorf("input %v got %q", source, got)
		}
	}
	t.Setenv("DTEL_DIR", dir)
	if got := invoke(t, "", "slice", "--limit", "1"); got != row+"\n" {
		t.Fatal(got)
	}
	if got := invoke(t, span, "slice", "-"); got != span+"\n" {
		t.Fatal(got)
	}
	if got := invoke(t, "", "slice", "--svc", "none"); got != "" {
		t.Fatal(got)
	}
	if got := invoke(t, rows, "slice", "--to", "2024-01-01T00:00:00.000000002Z", "-"); got != row+"\n" {
		t.Fatal(got)
	}
	if got := invoke(t, "", "slice", "--sig", "span"); got != span+"\n" {
		t.Fatal(got)
	}
}

func TestCSV(t *testing.T) {
	t.Setenv("DTEL_DIR", "")
	text := invoke(t, row+"\n"+span, "csv", "--fields", "svc,body,id,attr,nil,missing")
	records, err := csv.NewReader(strings.NewReader(text)).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"svc", "body", "id", "attr", "nil", "missing"},
		{"pay", "a,\"b\"\nc", "9007199254740993", `{"k":true}`, "", ""},
		{"auth", "", "", "{}", "", ""},
	}
	if !reflect.DeepEqual(records, want) {
		t.Fatalf("%q", records)
	}
	if got := invoke(t, span, "csv", "--fields", "sig", "--svc", "pay"); got != "sig\n" {
		t.Fatal(got)
	}
}

type brokenWriter struct{ err error }

func (b brokenWriter) Write([]byte) (int, error) { return 0, b.err }

func TestPipeErrors(t *testing.T) {
	for _, args := range [][]string{{"slice", "-"}, {"-f", "-", "pay"}, {"csv", "--fields", "sig", "-"}} {
		for _, e := range []error{syscall.EPIPE, syscall.ENOSPC} {
			err := run(t.Context(), args, strings.NewReader(row), brokenWriter{e})
			if e == syscall.EPIPE && err != nil || e != syscall.EPIPE && !errors.Is(err, e) {
				t.Fatalf("%v: %v", args, err)
			}
		}
	}
}

func TestInvalidCLI(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "absent")
	for _, args := range [][]string{
		nil, {"--unknown"}, {"csv"}, {"--dir", dir}, {"slice", "-bogus"},
		{"slice", "--trace", "abc"}, {"slice", "--to", "never"},
		{"slice", "--to", "9999-12-01T00:00:00Z"}, {"slice", "--sig", "typo"},
		{"slice", "--limit", "-1"}, {"slice", "--store", dir, "-"}, {"slice", dir}, {"slice", "--store", dir},
		{"write", "--store", dir, "--sig", "typo"},
		{"["}, {"--store", dir, "-f", "-", "pay"},
		{"write", "--store", dir, "--regexp", "["}, {"csv", "--fields", "svc", "--regexp", "("},
	} {
		var out bytes.Buffer
		if err := run(t.Context(), args, strings.NewReader(row), &out); err == nil || out.Len() != 0 {
			t.Errorf("%v err=%v stdout=%q", args, err, out.String())
		}
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("invalid flags created output")
	}
	if got := invoke(t, "", "--help"); !strings.Contains(got, "slice") {
		t.Fatal(got)
	}
}

func TestPartialImport(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "run")
	err := run(t.Context(), []string{"write", "--store", dir}, strings.NewReader(row+"\n{"), io.Discard)
	if err == nil {
		t.Fatal("malformed input accepted")
	}
	var out bytes.Buffer
	err = run(t.Context(), []string{"slice", "--store", dir}, strings.NewReader(""), &out)
	if !errors.Is(err, telemetry.ErrIncomplete) || out.String() != row+"\n" {
		t.Fatal(out.String(), err)
	}
}

func TestFilterAndTransform(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "selected")
	input := strings.Repeat(span+"\n"+row+"\n", 250)
	writeRun(t, dir, input, "--svc", "pay", "--limit", "100", "-")
	want := strings.Repeat(row+"\n", 100)
	if got := invoke(t, "", "slice", "-f", dir); got != want {
		t.Fatal("write did not store the first 100 matches")
	}
	fields := []string{"csv", "--fields", "ts,svc,id"}
	direct := invoke(t, input, append(fields, "--svc", "pay", "--limit", "100", "-")...)
	piped := invoke(t, want, append(fields, "-")...)
	indexed := invoke(t, "", append(fields, "-f", dir)...)
	if direct != piped || direct != indexed || strings.Count(direct, "\n") != 101 {
		t.Fatal("projection differs across inputs")
	}
}

func TestCommandFailure(t *testing.T) {
	// Re-enter the actual CLI to test stderr and exit status without a shell.
	if os.Getenv("DTEL_TEST_SUBPROCESS") == "1" {
		os.Args = []string{"dtel", "slice", "-"}
		main()
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestCommandFailure$")
	cmd.Env = append(os.Environ(), "DTEL_TEST_SUBPROCESS=1")
	cmd.Stdin = strings.NewReader("invalid\n")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil || cmd.ProcessState.ExitCode() != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "line 1") {
		t.Fatalf("err=%v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
	}
}

func TestSearch(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "run")
	rows := span + "\n" + row + "\n" + row + "\n"
	writeRun(t, dir, rows, "-")
	t.Setenv("DTEL_DIR", dir)
	const pattern = `(?i)"svc":"(PAY|billing)"`
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"stdin", []string{"--limit", "1", "-f", "-", pattern}, row + "\n"},
		{"compressed", []string{"--input", filepath.Join(dir, "logs.ndjson.zst"), pattern}, strings.Repeat(row+"\n", 2)},
		{"signal", []string{"-f", dir, "--sig", "span", pattern}, ""},
		{"directory", []string{"-f", dir, "--svc", "auth", `^\{.*"attr":\{\}\}$`}, span + "\n"},
		{"escaped JSON", []string{"-f", "-", `b\\"\\nc`}, strings.Repeat(row+"\n", 2)},
		{"empty pattern", []string{"-f", "-", ""}, rows},
		{"leading dash", []string{"-f", "-", "--regexp", "-missing"}, ""},
		{"slice", []string{"slice", "--regexp", pattern, "-"}, strings.Repeat(row+"\n", 2)},
		{"csv", []string{"csv", "--fields", "svc", "--regexp", `"k":true`, "-"}, "svc\npay\npay\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := invoke(t, rows, tc.args...); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
	selected := filepath.Join(t.TempDir(), "selected")
	writeRun(t, selected, rows, "--regexp", `^.*auth`, "-")
	if got := invoke(t, "", "slice", "-f", selected); got != span+"\n" {
		t.Fatal(got)
	}
}

func TestShortSearch(t *testing.T) {
	t.Setenv("DTEL_DIR", "")
	hit := strings.Replace(row, "pay", "ERROR", 1)
	input := row + "\n" + hit + "\n"
	if got := invoke(t, input, "-f", "-", "ERROR"); got != hit+"\n" {
		t.Fatal(got)
	}
	dir := filepath.Join(t.TempDir(), "run")
	writeRun(t, dir, input, "-")
	t.Setenv("DTEL_STORE", filepath.Dir(dir))
	if got := invoke(t, "", `(?i)err(or|s)`); got != hit+"\n" {
		t.Fatal(got)
	}
	var out bytes.Buffer
	if err := run(t.Context(), []string{"["}, strings.NewReader(input), &out); err == nil || out.Len() != 0 {
		t.Fatal(err, out.String())
	}
}
