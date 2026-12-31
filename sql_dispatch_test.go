package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func sqlFixtureDir(t *testing.T) string {
	t.Helper()
	path, err := filepath.Abs(filepath.Join("internal", "dtelsql", "testdata", "sealed-logs-spans-metrics"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	return path
}

func requireSQLDiagnostic(t *testing.T, r result) {
	t.Helper()
	if !strings.HasPrefix(r.diag, "dtel-sql: ") {
		t.Fatalf("missing single SQL diagnostic prefix: %q", r.diag)
	}
	if strings.Contains(r.diag, "dtel: dtel-sql:") || strings.Contains(r.diag, "\ndtel: ") {
		t.Fatalf("duplicate root and SQL diagnostics: %q", r.diag)
	}
}

func TestSQLDispatchUsageHelpAndVersion(t *testing.T) {
	c := newCLI(t)
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"bare SQL", []string{"sql"}, "missing command"},
		{"reserved SQL argument", []string{"sql", "arg"}, `unknown command "arg"`},
		{"SQL version is usage", []string{"sql", "--version"}, `unknown command "--version"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := c.check(2, "", tc.args...)
			if r.out != "" || !strings.Contains(r.diag, tc.want) {
				t.Fatalf("got %+v, want exit 2 with %q", r, tc.want)
			}
			requireSQLDiagnostic(t, r)
		})
	}

	r := c.check(0, "", "sql", "--help")
	if !strings.Contains(r.out, "usage:") || r.diag != "" {
		t.Fatalf("SQL help: %+v", r)
	}
	c.want("", "dtel dev\n", "--version")
	r = c.check(2, "", "--")
	if !strings.Contains(r.diag, "expected a program after --") || !strings.HasPrefix(r.diag, "dtel: ") {
		t.Fatalf("forced separator changed: %+v", r)
	}

	t.Run("help write failure", func(t *testing.T) {
		full, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
		if err != nil {
			t.Skipf("/dev/full unavailable: %v", err)
		}
		defer full.Close()
		c.stdout = full
		defer func() { c.stdout = nil }()
		r := c.check(2, "", "sql", "--help")
		if !strings.Contains(r.diag, "writing usage") {
			t.Fatalf("help write failure: %+v", r)
		}
		requireSQLDiagnostic(t, r)
	})
}

func TestSQLDispatchQueryAssertAndErrors(t *testing.T) {
	c := newCLI(t)
	fixture := sqlFixtureDir(t)

	r := c.check(0, "", "sql", "query", "-e", "SELECT row_order, sev FROM logs ORDER BY row_order", fixture)
	wantQuery := "{\"columns\":[\"row_order\",\"sev\"],\"types\":[\"BIGINT\",\"TEXT\"]}\n" +
		"[\"1\",\"ERROR\"]\n[\"2\",\"INFO\"]\n[\"3\",\"ERROR\"]\n"
	if r.out != wantQuery || r.diag != "" {
		t.Fatalf("query got %+v, want stdout %q", r, wantQuery)
	}

	r = c.check(0, "", "sql", "assert", "--nonempty", "--require", "logs", "-e", "SELECT row_order FROM logs", fixture)
	if r.out != "{\"expect\":\"nonempty\",\"rows\":\"3\",\"passed\":true}\n" || r.diag != "" {
		t.Fatalf("assert pass: %+v", r)
	}
	r = c.check(1, "", "sql", "assert", "--empty", "--require", "logs", "-e", "SELECT row_order FROM logs", fixture)
	if r.out != "{\"expect\":\"empty\",\"rows\":\"3\",\"passed\":false}\n" || r.diag != "" {
		t.Fatalf("assert mismatch: %+v", r)
	}

	missing := filepath.Join(t.TempDir(), "missing")
	r = c.check(2, "", "sql", "query", "-e", "SELECT row_order FROM logs", missing)
	if r.out != "" {
		t.Fatalf("query error stdout: %q", r.out)
	}
	requireSQLDiagnostic(t, r)
}

func TestSQLDispatchPreservesRegexpAndDebug(t *testing.T) {
	c := newCLI(t)
	sqlRow := strings.Replace(row, `"service":"pay"`, `"service":"sql"`, 1)
	if sqlRow == row {
		t.Fatal("could not construct SQL regexp fixture")
	}
	c.want(sqlRow+"\n", sqlRow+"\n", "--regexp", "sql", "-f", "-")

	r := c.check(0, sqlRow+"\n", "-f", "-", "--debug", "sql")
	if r.out != sqlRow+"\n" || strings.Contains(r.diag, "dtel-sql:") {
		t.Fatalf("old-path debug search changed: %+v", r)
	}
}

func runSQLProgramWithPath(t *testing.T, c cli, dir string, args ...string) result {
	t.Helper()
	cmd := c.command(t.Context(), args...)
	env := make([]string, 0, len(cmd.Env)+1)
	for _, entry := range cmd.Env {
		if !strings.HasPrefix(entry, "PATH=") {
			env = append(env, entry)
		}
	}
	cmd.Env = append(env, "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var out, diag bytes.Buffer
	cmd.Stdin = strings.NewReader("")
	cmd.Stdout, cmd.Stderr = &out, &diag
	if err := cmd.Run(); err != nil {
		if _, ok := err.(*exec.ExitError); !ok {
			t.Fatalf("dtel %q: %v: %s", args, err, diag.String())
		}
	}
	return result{out: out.String(), diag: diag.String(), code: cmd.ProcessState.ExitCode()}
}

func TestSQLDispatchForcedProgram(t *testing.T) {
	c := newCLI(t)
	dir := filepath.Join(t.TempDir(), "sql program dir")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
case "$1" in
  exit) exit 7 ;;
  term) kill -TERM $$ ;;
  *) printf 'forced:%s\n' "$*" ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "sql"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	r := runSQLProgramWithPath(t, c, dir, "sql", "arg")
	if r.code != 2 || r.out != "" || !strings.Contains(r.diag, `unknown command "arg"`) {
		t.Fatalf("unforced sql executed a program or lost usage: %+v", r)
	}
	requireSQLDiagnostic(t, r)

	r = runSQLProgramWithPath(t, c, dir, "--", "sql", "alpha", "beta")
	if r.code != 0 || r.out != "forced:alpha beta\n" {
		t.Fatalf("forced sql program: %+v", r)
	}
	r = runSQLProgramWithPath(t, c, dir, "--", "sql", "exit")
	if r.code != 7 {
		t.Fatalf("forced program exit changed: %+v", r)
	}
	r = runSQLProgramWithPath(t, c, dir, "--", "sql", "term")
	if r.code != 143 {
		t.Fatalf("forced program signal changed: %+v", r)
	}
}
