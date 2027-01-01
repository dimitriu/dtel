package sqlcli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/dimitriu/dtel/internal/dtelsql" // registers the "dtel" driver with database/sql; also provides the shared ResolveRunDir entry resolver
)

// run is the testable command adapter (doc/15 sketch 1): it takes
// the caller's context, the argument vector without the program
// name, and the standard streams, and returns the process exit code.
// Only main calls os.Exit, after cleanup. The exit matrix (doc/15):
//
//	0  query: all results written; assert: evidence checks and
//	   expectation passed
//	1  assert only: valid evidence, expectation failed (query never
//	   uses 1)
//	2  usage, read, SQL, timeout or output error; assert also:
//	   untrustworthy or missing evidence
func run(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) int {
	o, err := parseArgs(argv)
	if err != nil {
		// Card 37 (ISSUE 17): --help/-h in flag position prints the
		// usage to STDOUT and exits 0 - a successful path, not an
		// error. Real usage errors keep the stderr + exit 2 path.
		// Review 3 R2 follow-up (ISSUE 25): the write itself is
		// checked - "--help >/dev/full" must exit nonzero with a
		// diagnostic, and exit 0 only when the write succeeds.
		if errors.Is(err, errHelp) {
			if _, werr := fmt.Fprint(stdout, usageText); werr != nil {
				diag(stderr, "writing usage text: %v", werr)
				return 2
			}
			return 0
		}
		diag(stderr, "%v", err)
		fmt.Fprint(stderr, usageText)
		return 2
	}
	if o.timeoutSet {
		// The deadline covers SQL INPUT, validation AND execution
		// (doc/15: "A duration --timeout applies across validation
		// and execution"). Card 35 (R8): it starts HERE, immediately
		// after flag parsing and BEFORE readSQL - previously it
		// started after the stdin read, so "query --timeout 100ms
		// -f - RUN" with stdin held open could wait indefinitely.
		// readSQL selects on the context for -f -; a synchronous
		// -f FILE read and the driver's sort phase can still delay
		// cancellation (documented), so an outer workflow timeout
		// remains advised. Without --timeout the caller's context
		// is used as-is: no additional deadline.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, o.timeout)
		defer cancel()
	}
	// Review 4 R1 (doc-18 ISSUE 37) and review 5 R1: resolve the RUN
	// operand PHYSICALLY at entry, before readSQL and before any use
	// of the directory, so report validation, count reconciliation
	// and the SQL open all see the ONE physical directory the shell,
	// jq and the kernel would select - never a different capture
	// chosen by lexical cleanup or by a logical-PWD anchoring
	// mistake. The resolution goes through the SHARED anchor-first
	// resolver (dtelsql.ResolveRunDir): the relative operand is
	// anchored by plain concatenation (no Clean/Join), the original
	// anchored operand is Stat()ed (an unsearchable a/blocked/../run
	// fails here, where EvalSymlinks alone would discard ".."
	// without testing search permission), EvalSymlinks follows
	// symlinks before "..", the resolved directory is Stat()ed, and
	// os.SameFile(original, resolved) is required. The ONE resolved
	// directory is kept in o.runDir for every later operation; it is
	// absolute and physical, so the driver's own lazy re-resolution
	// at first use is an idempotent no-op (no double-cleaning or
	// double-anchoring). An unresolvable operand exits 2 here.
	resolved, err := dtelsql.ResolveRunDir(o.runDir)
	if err != nil {
		diag(stderr, "%v", err)
		return 2
	}
	o.runDir = resolved
	sqlText, err := readSQL(ctx, o, stdin)
	if err != nil {
		diag(stderr, "%v", err)
		return 2
	}
	o.sql = sqlText
	switch o.command {
	case cmdQuery:
		return runQuery(ctx, o, stdout, stderr)
	case cmdAssert:
		return runAssert(ctx, o, stdout, stderr)
	default:
		diag(stderr, "internal error: unknown command %q", o.command)
		return 2
	}
}

// The RUN directory operand is resolved at entry by the SHARED
// anchor-first physical resolver dtelsql.ResolveRunDir (see run():
// review 4 R1 doc-18 ISSUE 37 and review 5 R1). The CLI previously
// resolved EvalSymlinks-then-Abs, which cleaned "name/.." LEXICALLY
// against the logical PWD before symlink resolution and could select
// a different capture than the shell, jq and the kernel; the shared
// resolver anchors first by plain concatenation, Stats the original
// anchored operand, resolves with EvalSymlinks, Stats the resolved
// directory and requires os.SameFile. Ordinary parent references
// ("../run") and a terminal symlink (the run directory itself being a
// link) resolve to the same capture the shell would select.

// openDB opens the driver over the explicit RUN directory with one
// connection (doc/15: "Open the driver with sql.Open or the connector
// from card 24/28, use one connection"). The directory is validated
// lazily by the driver at first use (its normal sealed-run checks);
// there is no store discovery and no inherited DTEL_* filtering.
func openDB(dir string) (*sql.DB, error) {
	db, err := sql.Open("dtel", dir)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// readSQL resolves the SELECT text from -e, -f FILE or -f - (stdin).
// The text is passed to the driver verbatim: no shell expansion, no
// SQL interpolation; the driver's whitelist handles comments,
// literals, placeholders, trailing semicolons and rejects multiple
// statements. The stdin read is context-aware so an external kill
// (which cancels the context via signal.NotifyContext in main) stops
// a blocked read instead of hanging the process.
func readSQL(ctx context.Context, o *options, stdin io.Reader) (string, error) {
	if o.haveText {
		return o.sqlText, nil
	}
	if o.sqlFile == "-" {
		type result struct {
			b   []byte
			err error
		}
		ch := make(chan result, 1)
		go func() {
			b, err := io.ReadAll(stdin)
			ch <- result{b, err}
		}()
		select {
		case r := <-ch:
			if r.err != nil {
				return "", fmt.Errorf("reading SQL from stdin: %w", r.err)
			}
			return string(r.b), nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	b, err := os.ReadFile(o.sqlFile)
	if err != nil {
		return "", fmt.Errorf("reading SQL file: %w", err)
	}
	return string(b), nil
}

// diag writes one diagnostic line to stderr. Diagnostics never change
// the exit code by themselves; on error paths the code is already 2.
func diag(stderr io.Writer, format string, args ...any) {
	fmt.Fprintf(stderr, "dtel-sql: "+format+"\n", args...)
}

// rowMetadata reads Columns and ColumnTypes once per execution (doc/15
// sketch 1: "Check Columns and ColumnTypes once, allocate scan
// destinations by position, then scan into *any").
func rowMetadata(rows *sql.Rows) (cols, types []string, err error) {
	cols, err = rows.Columns()
	if err != nil {
		return nil, nil, fmt.Errorf("reading column names: %w", err)
	}
	cts, err := rows.ColumnTypes()
	if err != nil {
		return nil, nil, fmt.Errorf("reading column types: %w", err)
	}
	if len(cts) != len(cols) {
		return nil, nil, fmt.Errorf("column metadata mismatch: %d names but %d types", len(cols), len(cts))
	}
	types = make([]string, len(cts))
	for i, c := range cts {
		types[i] = c.DatabaseTypeName()
	}
	return cols, types, nil
}

// scanTargets allocates the per-position scan destinations scanning
// into *any, which yields the driver's values unchanged (int64,
// float64, bool, string, nil).
func scanTargets(n int) (dest []any, ptrs []any) {
	dest = make([]any, n)
	ptrs = make([]any, n)
	for i := range dest {
		ptrs[i] = &dest[i]
	}
	return dest, ptrs
}
