package sqlcli

import (
	"context"
	"io"
)

// runQuery executes the query command: one SELECT over the explicit
// RUN directory, streamed out as NDJSON (doc/15):
//
//	{"columns":[...],"types":[...]}\n
//	[<value>,...]\n   one array per row, in column order
//
// The metadata line is emitted even when the query returns zero rows
// ("an empty successful query still emits its header"). Rows stream,
// but success is never inferred from the rows written so far: after
// the loop, Rows.Err, Close, the context, and the flush are all
// checked, and any failure exits 2. The query command never exits 1
// (that code is reserved for assert expectation failures).
func runQuery(ctx context.Context, o *options, stdout, stderr io.Writer) int {
	db, err := openDB(o.runDir)
	if err != nil {
		diag(stderr, "%v", err)
		return 2
	}
	defer db.Close()

	rows, err := db.QueryContext(ctx, o.sql, o.bindArgs...)
	if err != nil {
		diag(stderr, "%v", err)
		return 2
	}

	enc := newLineEncoder(stdout)
	// fail reports an error and returns 2, first flushing the line
	// buffer best-effort so rows already streamed stay visible:
	// doc/15 allows query to "stream partial data before an error"
	// and requires consumers to check the exit status before
	// publishing the artifact (README: temporary file + rename).
	fail := func(format string, args ...any) int {
		enc.flush()
		diag(stderr, format, args...)
		return 2
	}

	cols, types, err := rowMetadata(rows)
	if err != nil {
		rows.Close()
		return fail("%v", err)
	}
	if err := enc.encode(headerLine{Columns: cols, Types: types}); err != nil {
		rows.Close()
		return fail("writing metadata line: %v", err)
	}

	dest, ptrs := scanTargets(len(cols))
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			rows.Close()
			return fail("scanning row: %v", err)
		}
		vals, err := encodeRowValues(dest, cols, types)
		if err != nil {
			rows.Close()
			return fail("%v", err)
		}
		if err := enc.encode(vals); err != nil {
			rows.Close()
			return fail("writing row: %v", err)
		}
	}
	// A late error - a malformed last line, a cancellation, a close
	// failure - fails the command even when earlier rows were already
	// written (doc/15: "Never infer success from the first row or
	// suppress a late error").
	if err := rows.Err(); err != nil {
		return fail("%v", err)
	}
	if err := rows.Close(); err != nil {
		return fail("closing rows: %v", err)
	}
	if err := ctx.Err(); err != nil {
		return fail("%v", err)
	}
	if err := enc.flush(); err != nil {
		diag(stderr, "flushing output: %v", err)
		return 2
	}
	// Card 35 (R8): recheck the context AFTER the successful flush -
	// output can block past the last check (a slow or closed pipe),
	// and a deadline that expired during the final write is a timeout
	// (exit 2), not a success. Synchronous file I/O and the driver's
	// sort phase can still delay cancellation (documented); an outer
	// workflow timeout remains advised.
	if err := ctx.Err(); err != nil {
		diag(stderr, "%v", err)
		return 2
	}
	return 0
}
