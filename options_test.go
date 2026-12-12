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

func TestGlobalOptions(t *testing.T) {
	for _, args := range [][]string{
		{"--dir", "run", "--debug", "--sig", "span", "slice"},
		{"slice", "--sig", "span", "--dir", "run", "--debug"},
		{"--debug", "--dir=run", "slice", "--sig=span"},
	} {
		var o options
		if err := o.parse(args); err != nil || !o.debug || o.command != "slice" || o.dir != "run" || !slices.Equal(o.query.Signals, []string{"span"}) {
			t.Errorf("%v: %+v %v", args, o, err)
		}
	}
	for _, args := range [][]string{
		{"--dir", "one", "slice", "--dir", "two"}, {"-f", "a", "slice", "b"},
		{"--input", "", "x"}, {"--regexp", "abc", "def"}, {"--limit", "1", "--", "program"},
		{"--dir", "one", "-f", "two", "x"}, {"--debug", "--"},
	} {
		var o options
		if err := o.parse(args); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestProgramArguments(t *testing.T) {
	for _, tc := range []struct{ args, program []string }{
		{[]string{"--debug", "--dir", "new", "./script.sh", "--debug", "--dir", "input"}, []string{"./script.sh", "--debug", "--dir", "input"}},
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
	invoke(t, row, "write", "--dir", one)
	invoke(t, span, "--dir", two, "write")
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
		{[]string{"--dir", one, "pay|auth"}, row + "\n"},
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
	invoke(t, row+"\n"+row, "write", "--dir", dir)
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
	invoke(t, "", "--dir", dest, "-f", src, "write", "-f", input, "--limit", "3")
	if got := invoke(t, "", "--dir", dest, "slice"); got != row+"\n"+row+"\n"+span+"\n" {
		t.Fatal(got)
	}
}

func TestTemporaryArchives(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("DTEL_STORE", "")
	invoke(t, row, "write", "--dir", filepath.Join(tmp, strings.Repeat("a", 32)))
	invoke(t, span, "write", "--dir", filepath.Join(tmp, "unrelated"))
	if got := invoke(t, "", "pay|auth"); got != row+"\n" {
		t.Fatal(got)
	}
}

func TestUnsealedArchiveDoesNotHideOthers(t *testing.T) {
	root := t.TempDir()
	t.Setenv("DTEL_STORE", root)
	one := filepath.Join(root, "01")
	invoke(t, row, "write", "--dir", one)
	if err := os.Remove(filepath.Join(one, "manifest.json")); err != nil {
		t.Fatal(err)
	}
	invoke(t, span, "write", "--dir", filepath.Join(root, "02"))
	var out bytes.Buffer
	err := run(t.Context(), []string{"pay|auth"}, strings.NewReader(""), &out)
	if !errors.Is(err, telemetry.ErrIncomplete) || out.String() != row+"\n"+span+"\n" {
		t.Fatal(err, out.String())
	}
}
