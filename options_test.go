package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"dtel/telemetry"
)

// Keep developer and CI settings out of fixtures. Subprocess tests need
// the environment supplied by their parent.
func TestMain(m *testing.M) {
	if os.Getenv("DTEL_TEST_ROLE") == "" && os.Getenv("DTEL_TEST_EMPTY_RUN") == "" && os.Getenv("DTEL_TEST_SUBPROCESS") == "" {
		for _, entry := range os.Environ() {
			key, _, _ := strings.Cut(entry, "=")
			if strings.HasPrefix(key, "DTEL_") {
				os.Unsetenv(key)
			}
		}
	}
	os.Exit(m.Run())
}

func TestGlobalOptions(t *testing.T) {
	for _, args := range [][]string{
		{"--store", "run", "--debug", "--sig", "span", "slice"},
		{"slice", "--sig", "span", "--store", "run", "--debug"},
		{"--debug", "--store=run", "slice", "--sig=span"},
	} {
		var o options
		if err := o.parse(args); err != nil || !o.debug || o.command != "slice" || o.store != "run" || !slices.Equal(o.query.Signals, []string{"span"}) {
			t.Errorf("%v: %+v %v", args, o, err)
		}
	}
	for _, args := range [][]string{
		{"--store", "one", "slice", "--store", "two"}, {"-f", "a", "slice", "b"},
		{"--input", "", "x"}, {"--regexp", "abc", "def"}, {"--limit", "1", "--", "program"},
		{"--store", "one", "-f", "two", "x"}, {"--debug", "--"},
	} {
		var o options
		if err := o.parse(args); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestProgramArguments(t *testing.T) {
	for _, tc := range []struct{ args, program []string }{
		{[]string{"--debug", "--store", "new", "./script.sh", "--debug", "--store", "input"}, []string{"./script.sh", "--debug", "--store", "input"}},
		{[]string{"--", "slice", "--help"}, []string{"slice", "--help"}},
		{[]string{"--debug", "--", "date"}, []string{"date"}},
		{[]string{"go", "test", "--input", "value"}, []string{"go", "test", "--input", "value"}},
		{[]string{"/bin/date"}, []string{"/bin/date"}},
		{[]string{"../script.sh"}, []string{"../script.sh"}},
	} {
		var o options
		if err := o.parse(tc.args); err != nil || !slices.Equal(o.program, tc.program) {
			t.Fatalf("%v: %v %v", tc.args, o.program, err)
		}
	}
}

func TestDefaultArchives(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DTEL_STORE", root)
	one, two := filepath.Join(root, "01"), filepath.Join(root, "02")
	t.Setenv("DTEL_DIR", two)
	if got := invoke(t, row, "pay"); got != "" {
		t.Fatal("empty store must not consume stdin")
	}
	writeRun(t, one, row)
	writeRun(t, two, span)
	if err := os.WriteFile(filepath.Join(root, "03.ndjson"), []byte(row), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(one, filepath.Join(root, "duplicate")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "unrelated.txt"), []byte("malformed"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"pay|auth"}, row + "\n" + span + "\n" + row + "\n"},
		{[]string{"--limit", "2", "pay|auth"}, row + "\n" + span + "\n"},
		{[]string{"--svc", "auth", ".*"}, span + "\n"},
		{[]string{"-f", one, "pay|auth"}, row + "\n"},
		{[]string{"-f", two, "--input", one, "pay|auth"}, span + "\n" + row + "\n"},
		{[]string{"slice"}, span + "\n"},
		{[]string{"-f", "-", "pay|auth"}, row + "\n"},
		{[]string{"search"}, ""},
	} {
		if got := invoke(t, row, tc.args...); got != tc.want {
			t.Errorf("%v: %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestMixedInputs(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "a")
	writeRun(t, dir, row+"\n"+row)
	src := filepath.Join(dir, "logs.ndjson.zst")
	input := filepath.Join(root, "test.ndjson")
	if err := os.WriteFile(input, []byte(span), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-f", input, "csv", "--input", src, "-f", filepath.Join(root, "unopened"), "--limit", "2", "--fields", "svc", "--debug"}
	var stdout, stderr bytes.Buffer
	o := options{stderr: &stderr}
	if err := o.run(t.Context(), args, strings.NewReader(""), &stdout); err != nil {
		t.Fatal(err)
	}
	if stdout.String() != "svc\nauth\npay\n" || !strings.Contains(stderr.String(), src) || strings.Contains(stderr.String(), "unopened") {
		t.Fatal(stdout.String(), stderr.String())
	}
	dest := filepath.Join(root, "b")
	writeRun(t, dest, "", "-f", src, "-f", input, "--limit", "3")
	if got := invoke(t, "", "-f", dest, "slice"); got != row+"\n"+row+"\n"+span+"\n" {
		t.Fatal(got)
	}
}

func TestTemporaryArchives(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("DTEL_STORE", "")
	writeRun(t, filepath.Join(tmp, strings.Repeat("a", 32)), row)
	writeRun(t, filepath.Join(tmp, "unrelated"), span)
	if got := invoke(t, "", "pay|auth"); got != row+"\n" {
		t.Fatal(got)
	}
}

func TestUnsealedArchiveDoesNotHideOthers(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DTEL_STORE", root)
	one := filepath.Join(root, "01")
	writeRun(t, one, row)
	if err := os.Remove(filepath.Join(one, "manifest.json")); err != nil {
		t.Fatal(err)
	}
	writeRun(t, filepath.Join(root, "02"), span)
	var out bytes.Buffer
	err := run(t.Context(), []string{"pay|auth"}, strings.NewReader(""), &out)
	if !errors.Is(err, telemetry.ErrIncomplete) || out.String() != row+"\n"+span+"\n" {
		t.Fatal(err, out.String())
	}
}

func TestEnvironmentDefaults(t *testing.T) {
	t.Setenv("DTEL_DEBUG", "true")
	t.Setenv("DTEL_SIG", "log,span")
	t.Setenv("DTEL_SVC", "pay")
	t.Setenv("DTEL_TRACE", "ABCDEF0123456789ABCDEF0123456789")
	t.Setenv("DTEL_FROM", "2024-01-01T00:00:00.000000001Z")
	t.Setenv("DTEL_TO", "2024-01-01T00:00:00.000000002Z")
	t.Setenv("DTEL_REGEXP", "pay")
	t.Setenv("DTEL_LIMIT", "1")
	t.Setenv("DTEL_FIELDS", "sig,svc")
	t.Setenv("DTEL_INPUT", "-")

	var o options
	if err := o.parse([]string{"csv"}); err != nil {
		t.Fatal(err)
	}
	q := o.query
	if !o.debug || !slices.Equal(q.Signals, []string{"log", "span"}) || q.Service != "pay" ||
		q.TraceID != "abcdef0123456789abcdef0123456789" || q.Limit != 1 ||
		q.From == nil || *q.From != 1704067200000000001 || q.To == nil || *q.To != 1704067200000000002 ||
		q.Match == nil || !q.Match([]byte(row)) || q.Match([]byte(span)) {
		t.Fatalf("unexpected defaults: %+v", o)
	}
	rows := row + "\n" + row + "\n" + span
	if got := invoke(t, rows, "csv"); got != "sig,svc\nlog,pay\n" {
		t.Fatal(got)
	}
	if got := invoke(t, rows); got != row+"\n" {
		t.Fatal(got)
	}
	if got := invoke(t, rows, "--svc=", "--trace=", "--from=", "csv", "--to=", "--sig=span", "--regexp=", "--fields=svc"); got != "svc\nauth\n" {
		t.Fatal(got)
	}
}

func TestExplicitOptionsWin(t *testing.T) {
	t.Setenv("DTEL_REGEXP", "[")
	t.Setenv("DTEL_LIMIT", "invalid")
	t.Setenv("DTEL_DEBUG", "true")
	t.Setenv("DTEL_INPUT", "missing")
	t.Setenv("DTEL_STORE", "other")
	for _, args := range [][]string{
		{"--debug=false", "-f", "-", "--limit", "0", "pay"},
		{"--debug=false", "slice", "--limit=0", "--regexp=pay", "-"},
		{"--limit=0", "slice", "--debug=false", "--regexp=pay", "--input=-"},
	} {
		var out, diag bytes.Buffer
		o := options{stderr: &diag}
		rows := strings.Repeat(row+"\n", 2)
		if err := o.run(t.Context(), args, strings.NewReader(rows), &out); err != nil || out.String() != rows || diag.Len() != 0 {
			t.Fatalf("%v: %v %q %q", args, err, out.String(), diag.String())
		}
	}
	var o options
	if err := o.parse([]string{"slice"}); err == nil || !strings.Contains(err.Error(), "DTEL_LIMIT") {
		t.Fatal(err)
	}
	if err := new(options).parse([]string{"./application"}); err != nil {
		t.Fatal(err)
	}
	if got := invoke(t, "", "-h"); got != usage {
		t.Fatal(got)
	}
}

func TestEnvironmentInputs(t *testing.T) {
	store := t.TempDir()
	t.Setenv("DTEL_DIR", "")
	t.Setenv("DTEL_STORE", store)
	for _, record := range []string{row, span} {
		var diag bytes.Buffer
		o := options{stderr: &diag}
		if err := o.run(t.Context(), []string{"write"}, strings.NewReader(record), &bytes.Buffer{}); err != nil {
			t.Fatal(err)
		}
		path := strings.TrimPrefix(strings.TrimSpace(diag.String()), "dtel: ")
		if filepath.Dir(path) != store || len(filepath.Base(path)) != 32 || invoke(t, "", "slice", path) != record+"\n" {
			t.Fatal(path)
		}
	}
	if got := invoke(t, "", "slice"); strings.Count(got, "\n") != 2 {
		t.Fatal(got)
	}
	other := t.TempDir()
	a, b := filepath.Join(other, "a"), filepath.Join(other, "b")
	writeRun(t, a, row)
	writeRun(t, b, span)
	t.Setenv("DTEL_INPUT", strings.Join([]string{b, a}, string(os.PathListSeparator)))
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"slice"}, span + "\n" + row + "\n"},
		{[]string{"--store", other, "slice"}, row + "\n" + span + "\n"},
		{[]string{"-f", a, "slice", "--input", a}, row + "\n" + row + "\n"},
		{[]string{"slice", b}, span + "\n"},
	} {
		if got := invoke(t, "", tc.args...); got != tc.want {
			t.Errorf("%v: %q, want %q", tc.args, got, tc.want)
		}
	}
}

func TestEnvironmentHelp(t *testing.T) {
	t.Setenv("DTEL_HELP", "true")
	if got := invoke(t, ""); got != usage {
		t.Fatal(got)
	}
	if got := invoke(t, row, "-h=false", "slice", "-"); got != row+"\n" {
		t.Fatal(got)
	}
}
