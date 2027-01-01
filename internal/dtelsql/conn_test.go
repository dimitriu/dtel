package dtelsql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestPingAccept: db.Ping on the sealed fixture succeeds; Pinger
// validates the run directory and manifest.json (card 9, D28).
func TestPingAccept(t *testing.T) {
	db := openFixture(t)
	if err := db.Ping(); err != nil {
		t.Errorf("db.Ping on sealed fixture: %v", err)
	}
}

// TestPingRefuse: db.Ping refuses an unsealed directory (no
// manifest.json), a nonexistent directory, and a directory carrying
// the 'incomplete' marker, each with a clear error.
func TestPingRefuse(t *testing.T) {
	cases := []struct {
		name string
		dir  func(t *testing.T) string
		want string
	}{
		{
			name: "unsealed directory",
			dir:  func(t *testing.T) string { return t.TempDir() },
			want: "manifest.json is missing",
		},
		{
			name: "nonexistent directory",
			dir: func(t *testing.T) string {
				return filepath.Join(t.TempDir(), "nosuch")
			},
			want: "open run",
		},
		{
			name: "incomplete marker",
			dir: func(t *testing.T) string {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, "incomplete"), []byte("true\n"), 0o644); err != nil {
					t.Fatalf("write incomplete marker: %v", err)
				}
				return dir
			},
			want: "'incomplete' marker is present",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, err := sql.Open("dtel", tc.dir(t))
			if err != nil {
				t.Fatalf("sql.Open: %v", err)
			}
			defer db.Close()
			err = db.Ping()
			if err == nil {
				t.Fatal("expected Ping error, got nil")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Ping error %q does not contain %q", err, tc.want)
			}
			if errors.Is(err, driver.ErrBadConn) {
				t.Errorf("Ping error must not be ErrBadConn (bad DSN, not a broken conn): %v", err)
			}
		})
	}
}

// TestPingContextCanceled: a canceled context fails Ping before any
// directory validation.
func TestPingContextCanceled(t *testing.T) {
	db := openFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := db.PingContext(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("PingContext with canceled ctx: err = %v, want context.Canceled", err)
	}
}

// TestSessionResetterValidator: the connection implements the package
// doc's recommended interfaces as no-ops (decision D30).
func TestSessionResetterValidator(t *testing.T) {
	c := &Conn{dir: fixtureDir}
	if err := c.ResetSession(context.Background()); err != nil {
		t.Errorf("ResetSession: %v", err)
	}
	if !c.IsValid() {
		t.Error("IsValid = false, want true")
	}
	// Interface compliance, checked explicitly.
	var _ driver.SessionResetter = c
	var _ driver.Validator = c
	var _ driver.Pinger = c
}

// TestColumnTypeMetadata: RowsColumnTypeScanType /
// RowsColumnTypeDatabaseTypeName / RowsColumnTypeNullable report the
// per-column metadata of record.go for logs and spans (card 9, D27).
func TestColumnTypeMetadata(t *testing.T) {
	cases := []struct {
		table string
		want  map[string]struct {
			scanType reflect.Type
			dbType   string
			nullable bool
		}
	}{
		{
			table: "logs",
			want: map[string]struct {
				scanType reflect.Type
				dbType   string
				nullable bool
			}{
				"run_id":    {scanTypeString, "TEXT", false},
				"row_order": {scanTypeInt64, "BIGINT", false},
				"ts_ns":     {scanTypeInt64, "BIGINT", false},
				"service":   {scanTypeString, "TEXT", true},
				"sev":       {scanTypeString, "TEXT", true},
				"trace_id":  {scanTypeString, "TEXT", true},
				"span_id":   {scanTypeString, "TEXT", true},
				"body":      {scanTypeString, "TEXT", true},
				"res":       {scanTypeString, "TEXT", false},
				"attr":      {scanTypeString, "TEXT", false},
				"sev_num":   {scanTypeInt64, "INT", true},
				"name":      {scanTypeString, "TEXT", true},
				"scope":     {scanTypeString, "TEXT", true},
			},
		},
		{
			table: "spans",
			want: map[string]struct {
				scanType reflect.Type
				dbType   string
				nullable bool
			}{
				"run_id":         {scanTypeString, "TEXT", false},
				"row_order":      {scanTypeInt64, "BIGINT", false},
				"ts_ns":          {scanTypeInt64, "BIGINT", false},
				"start_ts_ns":    {scanTypeInt64, "BIGINT", true},
				"duration_ns":    {scanTypeInt64, "BIGINT", true},
				"trace_id":       {scanTypeString, "TEXT", false},
				"span_id":        {scanTypeString, "TEXT", false},
				"parent_id":      {scanTypeString, "TEXT", true},
				"name":           {scanTypeString, "TEXT", false},
				"kind":           {scanTypeString, "TEXT", false},
				"status":         {scanTypeString, "TEXT", false},
				"service":        {scanTypeString, "TEXT", true},
				"res":            {scanTypeString, "TEXT", false},
				"attr":           {scanTypeString, "TEXT", false},
				"status_message": {scanTypeString, "TEXT", true},
				"scope":          {scanTypeString, "TEXT", true},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.table, func(t *testing.T) {
			db := openFixture(t)
			r, err := db.Query("SELECT * FROM " + tc.table)
			if err != nil {
				t.Fatalf("Query: %v", err)
			}
			defer r.Close()
			cts, err := r.ColumnTypes()
			if err != nil {
				t.Fatalf("ColumnTypes: %v", err)
			}
			if len(cts) != len(tc.want) {
				t.Fatalf("got %d column types, want %d", len(cts), len(tc.want))
			}
			for _, ct := range cts {
				w, ok := tc.want[ct.Name()]
				if !ok {
					t.Errorf("unexpected column %q", ct.Name())
					continue
				}
				if ct.ScanType() != w.scanType {
					t.Errorf("column %s: ScanType = %v, want %v", ct.Name(), ct.ScanType(), w.scanType)
				}
				if ct.DatabaseTypeName() != w.dbType {
					t.Errorf("column %s: DatabaseTypeName = %q, want %q", ct.Name(), ct.DatabaseTypeName(), w.dbType)
				}
				nullable, ok := ct.Nullable()
				if !ok {
					t.Errorf("column %s: Nullable not reported", ct.Name())
				} else if nullable != w.nullable {
					t.Errorf("column %s: Nullable = %v, want %v", ct.Name(), nullable, w.nullable)
				}
			}
		})
	}
}

// TestColumnTypeScanConversions: the advertised scan types make Scan
// convert into typed destinations predictably (doc/01 sec 1.3):
// BIGINT into *int64, TEXT into *string.
func TestColumnTypeScanConversions(t *testing.T) {
	db := openFixture(t)
	r, err := db.Query("SELECT ts_ns, name, duration_ns FROM spans ORDER BY row_order LIMIT 1")
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer r.Close()
	if !r.Next() {
		t.Fatal("expected a row")
	}
	var ts int64
	var name string
	var dur sql.NullInt64
	if err := r.Scan(&ts, &name, &dur); err != nil {
		t.Fatalf("Scan into typed destinations: %v", err)
	}
	if ts != 1797076800000005000 || name != "charge" || !dur.Valid || dur.Int64 != 4900 {
		t.Errorf("scanned %d, %q, %+v", ts, name, dur)
	}
}

// manyLogs builds n synthetic log lines for the cancellation tests.
func manyLogs(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "{\"v\":1,\"signal\":\"log\",\"ts\":\"%d\",\"res\":{},\"attr\":{},\"sev\":\"INFO\",\"body\":\"row %d\"}\n",
			1797076800000000000+i, i)
	}
	return b.String()
}

// TestQueryCancellationDriverLevel proves the scan-loop ctx polling
// (card 9, D29) at the driver level: a canceled query context makes
// the very next Next call fail with context.Canceled, both mid-scan
// and before the first row.
func TestQueryCancellationDriverLevel(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": manyLogs(1000)})
	c := &Conn{dir: dir}
	query := "SELECT * FROM logs"

	// Mid-scan cancellation: read one row, cancel, and the next Next
	// must fail with context.Canceled.
	ctx, cancel := context.WithCancel(context.Background())
	rows, err := c.QueryContext(ctx, query, nil)
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	defer rows.Close()
	dest := make([]driver.Value, len(rows.Columns()))
	if err := rows.Next(dest); err != nil {
		t.Fatalf("first Next: %v", err)
	}
	cancel()
	if err := rows.Next(dest); !errors.Is(err, context.Canceled) {
		t.Errorf("Next after cancel: err = %v, want context.Canceled", err)
	}
	// The error is sticky.
	if err := rows.Next(dest); !errors.Is(err, context.Canceled) {
		t.Errorf("sticky Next after cancel: err = %v, want context.Canceled", err)
	}
}

// TestQueryCancellationBeforeFirstRow: cancellation before the first
// Next fails that call with context.Canceled on both scan loops. With
// ORDER BY the whole scan happens inside the first Next call (the
// buffering loop, D22), so this is the observable cancellation point
// for that loop.
func TestQueryCancellationBeforeFirstRow(t *testing.T) {
	dir := writeRun(t, map[string]string{"log": manyLogs(1000)})
	c := &Conn{dir: dir}

	for _, query := range []string{
		"SELECT * FROM logs",
		"SELECT * FROM logs ORDER BY ts_ns",
	} {
		t.Run(query, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			rows, err := c.QueryContext(ctx, query, nil)
			if err != nil {
				t.Fatalf("QueryContext: %v", err)
			}
			defer rows.Close()
			cancel()
			dest := make([]driver.Value, len(rows.Columns()))
			if err := rows.Next(dest); !errors.Is(err, context.Canceled) {
				t.Errorf("first Next after cancel: err = %v, want context.Canceled", err)
			}
		})
	}
}

// TestQueryCancellationEndToEnd: through database/sql, canceling the
// QueryContext stops iteration and surfaces context.Canceled via
// Rows.Err, without reading the whole (large) signal.
func TestQueryCancellationEndToEnd(t *testing.T) {
	const total = 20000
	dir := writeRun(t, map[string]string{"log": manyLogs(total)})
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer db.Close()

	ctx, cancel := context.WithCancel(context.Background())
	r, err := db.QueryContext(ctx, "SELECT * FROM logs")
	if err != nil {
		t.Fatalf("QueryContext: %v", err)
	}
	defer r.Close()
	if !r.Next() {
		t.Fatal("expected a first row")
	}
	cancel()
	n := 1
	for r.Next() {
		n++
	}
	if !errors.Is(r.Err(), context.Canceled) {
		t.Errorf("Rows.Err = %v, want context.Canceled", r.Err())
	}
	if n >= total {
		t.Errorf("read all %d rows despite cancellation; scan did not stop", n)
	}
}
