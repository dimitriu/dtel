package dtelsql

import (
	"database/sql"
	"strings"
	"testing"
)

// Card 13 (suite layer 1): the scan conversion matrix - the value
// shapes the reader and record layer produce and how they scan into
// Go destinations through database/sql. Pins the precision and NULL
// behaviors doc/02 sec c and the README promise: integers above 2^53
// round-trip exactly (json.Number end to end, never float64), the
// non-finite doubles "NaN"/"+Inf"/"-Inf" land in val_text, distribution
// points leave all val_* NULL, NULL columns scan into
// sql.NullString/sql.NullInt64, and ts_ns scans into *int64 exactly.

// queryOne runs the query through database/sql and scans the single
// expected row into dest.
func queryOne(t *testing.T, db *sql.DB, query string, dest ...any) {
	t.Helper()
	r, err := db.Query(query)
	if err != nil {
		t.Fatalf("Query(%q): %v", query, err)
	}
	defer r.Close()
	if !r.Next() {
		t.Fatalf("Query(%q): expected a row, got none (err %v)", query, r.Err())
	}
	if err := r.Scan(dest...); err != nil {
		t.Fatalf("Query(%q) Scan: %v", query, err)
	}
	if r.Next() {
		t.Fatalf("Query(%q): expected exactly one row, got more", query)
	}
	if err := r.Err(); err != nil {
		t.Fatalf("Query(%q): Rows.Err: %v", query, err)
	}
}

// queryOneErr runs the query and returns the Scan error of the first
// row, for pinning conversion failures.
func queryOneErr(t *testing.T, db *sql.DB, query string, dest ...any) error {
	t.Helper()
	r, err := db.Query(query)
	if err != nil {
		t.Fatalf("Query(%q): %v", query, err)
	}
	defer r.Close()
	if !r.Next() {
		t.Fatalf("Query(%q): expected a row, got none (err %v)", query, r.Err())
	}
	return r.Scan(dest...)
}

// TestConvertBigIntRoundTrip pins that integers above 2^53 round-trip
// with every digit intact - in attr and body JSON text (json.Number
// preserved end to end, doc/00 sec 2.5) and in the typed val_int
// column - where a float64 round-trip would silently lose digits.
func TestConvertBigIntRoundTrip(t *testing.T) {
	const big = 9007199254740993 // 2^53 + 1

	t.Run("attr_fixture", func(t *testing.T) {
		db := openFixture(t)
		want := `{"attempt":9007199254740993,"retry":true}`
		var s string
		queryOne(t, db, "SELECT attr FROM logs WHERE row_order = 1", &s)
		if s != want {
			t.Errorf("attr = %q, want %q (2^53+1 must keep every digit)", s, want)
		}
		var b []byte
		queryOne(t, db, "SELECT attr FROM logs WHERE row_order = 1", &b)
		if string(b) != want {
			t.Errorf("attr as []byte = %q, want %q", b, want)
		}
		var a any
		queryOne(t, db, "SELECT attr FROM logs WHERE row_order = 1", &a)
		if a != want {
			t.Errorf("attr as any = %v (%T), want string %q", a, a, want)
		}
	})

	t.Run("body_big_number", func(t *testing.T) {
		// A hand-written row whose body is a JSON number above 2^53:
		// the body column holds its raw JSON text, digits intact.
		line := `{"v":1,"signal":"log","ts":"1797076800000000001","res":{},"attr":{},"body":9007199254740993}` + "\n"
		db := openDir(t, writeRun(t, map[string]string{"log": line}))
		var s string
		queryOne(t, db, "SELECT body FROM logs", &s)
		if s != "9007199254740993" {
			t.Errorf("body = %q, want %q (float64 would round to 9007199254740992)", s, "9007199254740993")
		}
		var a any
		queryOne(t, db, "SELECT body FROM logs", &a)
		if a != "9007199254740993" {
			t.Errorf("body as any = %v (%T)", a, a)
		}
	})

	t.Run("val_int_fixture", func(t *testing.T) {
		// The fixture's orders gauge carries val as the int64 string
		// "9007199254740993"; val_int must scan into *int64 exactly.
		db := openFixture(t)
		var n int64
		queryOne(t, db, "SELECT val_int FROM metrics WHERE name = 'orders'", &n)
		if n != big {
			t.Errorf("val_int = %d, want %d", n, big)
		}
		var a any
		queryOne(t, db, "SELECT val_int FROM metrics WHERE name = 'orders'", &a)
		if a != int64(big) {
			t.Errorf("val_int as any = %v (%T), want int64(%d) - never float64", a, a, big)
		}
	})
}

// TestConvertValTextNaNInf pins that the non-finite double strings
// dtel writes ("NaN", "+Inf", "-Inf") land in val_text and scan as
// exact strings, with val_int and val_double NULL on the same row
// (decision D32).
func TestConvertValTextNaNInf(t *testing.T) {
	// Synthetic run with the two shapes the fixture does not carry.
	var lines string
	for _, s := range []struct{ name, val string }{{"m.pinf", "+Inf"}, {"m.minf", "-Inf"}} {
		lines += `{"v":1,"signal":"metric","ts":"1797076800000001000","res":{},"attr":{},"kind":"gauge","name":"` +
			s.name + `","unit":"","val":"` + s.val + `"}` + "\n"
	}
	synth := openDir(t, writeRun(t, map[string]string{"metric": lines}))
	fixture := openFixture(t)

	cases := []struct {
		name  string
		db    *sql.DB
		query string
		want  string
	}{
		{"nan_fixture", fixture, "SELECT val_text FROM metrics WHERE name = 'conversion.ratio'", "NaN"},
		{"plus_inf", synth, "SELECT val_text FROM metrics WHERE name = 'm.pinf'", "+Inf"},
		{"minus_inf", synth, "SELECT val_text FROM metrics WHERE name = 'm.minf'", "-Inf"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var s string
			queryOne(t, tc.db, tc.query, &s)
			if s != tc.want {
				t.Errorf("val_text = %q, want %q", s, tc.want)
			}
			var ns sql.NullString
			queryOne(t, tc.db, tc.query, &ns)
			if !ns.Valid || ns.String != tc.want {
				t.Errorf("val_text into NullString = %+v, want valid %q", ns, tc.want)
			}
			var a any
			queryOne(t, tc.db, tc.query, &a)
			if a != tc.want {
				t.Errorf("val_text as any = %v (%T), want string %q", a, a, tc.want)
			}
			// The other two val_* columns are NULL on the same row.
			var ni sql.NullInt64
			var nf sql.NullFloat64
			q := strings.Replace(tc.query, "val_text", "val_int, val_double", 1)
			queryOne(t, tc.db, q, &ni, &nf)
			if ni.Valid || nf.Valid {
				t.Errorf("val_int/val_double = %+v/%+v, want both NULL next to val_text", ni, nf)
			}
		})
	}
}

// TestConvertDistributionAllNull pins that a distribution point
// (histogram, exponential_histogram or summary present) leaves all
// three val_* columns NULL while the raw protojson object lands in its
// TEXT column (decision D33), and that a lenient hand-written row with
// neither val nor a distribution also reads as all-NULL (D32).
func TestConvertDistributionAllNull(t *testing.T) {
	t.Run("histogram_fixture", func(t *testing.T) {
		db := openFixture(t)
		q := "SELECT val_int, val_double, val_text, histogram FROM metrics WHERE name = 'payment.duration'"
		var ni sql.NullInt64
		var nf sql.NullFloat64
		var ns sql.NullString
		var hist string
		queryOne(t, db, q, &ni, &nf, &ns, &hist)
		if ni.Valid || nf.Valid || ns.Valid {
			t.Errorf("val_* = %+v/%+v/%+v, want all NULL for a distribution point", ni, nf, ns)
		}
		if !strings.Contains(hist, `"count":"3"`) {
			t.Errorf("histogram = %q, want the raw protojson with uint64 counts as strings", hist)
		}
		// The same NULLs scan into *any as nil.
		var a, b, c any
		queryOne(t, db, "SELECT val_int, val_double, val_text FROM metrics WHERE name = 'payment.duration'", &a, &b, &c)
		if a != nil || b != nil || c != nil {
			t.Errorf("val_* as any = %v/%v/%v, want nil/nil/nil", a, b, c)
		}
	})

	t.Run("neither_val_nor_distribution", func(t *testing.T) {
		// Lenient hand-written row: no val, no distribution object.
		line := `{"v":1,"signal":"metric","ts":"1797076800000001000","res":{},"attr":{},"kind":"gauge","name":"m.empty","unit":""}` + "\n"
		db := openDir(t, writeRun(t, map[string]string{"metric": line}))
		var a, b, c any
		queryOne(t, db, "SELECT val_int, val_double, val_text FROM metrics", &a, &b, &c)
		if a != nil || b != nil || c != nil {
			t.Errorf("val_* = %v/%v/%v, want all NULL (D32 lenient row)", a, b, c)
		}
	})
}

// TestConvertNullColumnScans pins NULL handling through database/sql:
// NULL columns scan into sql.NullString/sql.NullInt64 as invalid, into
// *any as nil and into *[]byte as a nil slice without error, while
// scanning NULL into *string fails with a clear conversion error. It
// also pins the lenient read of decision D26: a field the format marks
// required but a hand-written row omits reads as NULL, not an error.
func TestConvertNullColumnScans(t *testing.T) {
	db := openFixture(t)

	t.Run("null_string_columns", func(t *testing.T) {
		// Fixture logs row 2 has no trace_id/span_id.
		var ns sql.NullString
		queryOne(t, db, "SELECT trace_id FROM logs WHERE row_order = 2", &ns)
		if ns.Valid {
			t.Errorf("trace_id into NullString = %+v, want invalid (NULL)", ns)
		}
		var a any
		queryOne(t, db, "SELECT trace_id FROM logs WHERE row_order = 2", &a)
		if a != nil {
			t.Errorf("trace_id as any = %v (%T), want nil", a, a)
		}
		var b []byte
		queryOne(t, db, "SELECT trace_id FROM logs WHERE row_order = 2", &b)
		if b != nil {
			t.Errorf("trace_id as []byte = %q, want nil slice", b)
		}
		var s string
		err := queryOneErr(t, db, "SELECT trace_id FROM logs WHERE row_order = 2", &s)
		if err == nil || !strings.Contains(err.Error(), "converting NULL") {
			t.Errorf("NULL into *string: err = %v, want a clear converting-NULL error", err)
		}
	})

	t.Run("null_bigint_column", func(t *testing.T) {
		// Fixture metric rows carry no start_ts, so start_ts_ns is NULL.
		var ni sql.NullInt64
		queryOne(t, db, "SELECT start_ts_ns FROM metrics WHERE name = 'orders'", &ni)
		if ni.Valid {
			t.Errorf("start_ts_ns into NullInt64 = %+v, want invalid (NULL)", ni)
		}
		var n int64
		err := queryOneErr(t, db, "SELECT start_ts_ns FROM metrics WHERE name = 'orders'", &n)
		if err == nil || !strings.Contains(err.Error(), "converting NULL") {
			t.Errorf("NULL into *int64: err = %v, want a clear converting-NULL error", err)
		}
		// A set BIGINT scans into NullInt64 as valid.
		queryOne(t, db, "SELECT ts_ns FROM metrics WHERE name = 'orders'", &ni)
		if !ni.Valid || ni.Int64 != 1797076800000001000 {
			t.Errorf("ts_ns into NullInt64 = %+v, want valid 1797076800000001000", ni)
		}
	})

	t.Run("absent_required_field_reads_null", func(t *testing.T) {
		// D26: dtel write validates only v/signal/res/attr/ts, so a
		// hand-written span may omit formally required fields; they
		// read as NULL instead of failing the query.
		line := `{"v":1,"signal":"span","ts":"1797076800000005000","res":{},"attr":{}}` + "\n"
		db := openDir(t, writeRun(t, map[string]string{"span": line}))
		var name, status sql.NullString
		queryOne(t, db, "SELECT name, status FROM spans", &name, &status)
		if name.Valid || status.Valid {
			t.Errorf("name/status = %+v/%+v, want both NULL for absent required fields (D26)", name, status)
		}
	})
}

// TestConvertTsNsExact pins that ts_ns scans into *int64 exactly -
// parsed with strconv.ParseInt, never through float64 - for fixture
// values above 2^53 and for the int64 extremes a hand-written row can
// carry (doc/02 sec a allows negative timestamps).
func TestConvertTsNsExact(t *testing.T) {
	t.Run("fixture_above_2^53", func(t *testing.T) {
		db := openFixture(t)
		_, rows := queryAll(t, db, "SELECT ts_ns FROM logs ORDER BY row_order")
		want := []int64{1797076800000000001, 1797076800000000002, 1797076800000000003}
		if len(rows) != len(want) {
			t.Fatalf("got %d rows, want %d", len(rows), len(want))
		}
		for i, w := range want {
			if rows[i][0] != w {
				t.Errorf("row %d ts_ns = %v (%T), want int64(%d)", i, rows[i][0], rows[i][0], w)
			}
		}
	})

	t.Run("int64_extremes", func(t *testing.T) {
		lines := `{"v":1,"signal":"log","ts":"9223372036854775807","res":{},"attr":{},"body":"max"}` + "\n" +
			`{"v":1,"signal":"log","ts":"-9223372036854775808","res":{},"attr":{},"body":"min"}` + "\n"
		db := openDir(t, writeRun(t, map[string]string{"log": lines}))
		var n int64
		queryOne(t, db, "SELECT ts_ns FROM logs WHERE row_order = 1", &n)
		if n != 9223372036854775807 {
			t.Errorf("max ts_ns = %d, want 9223372036854775807", n)
		}
		queryOne(t, db, "SELECT ts_ns FROM logs WHERE row_order = 2", &n)
		if n != -9223372036854775808 {
			t.Errorf("min ts_ns = %d, want -9223372036854775808", n)
		}
		// The decimal string form keeps every digit too.
		var s string
		queryOne(t, db, "SELECT ts_ns FROM logs WHERE row_order = 1", &s)
		if s != "9223372036854775807" {
			t.Errorf("ts_ns as string = %q, want %q", s, "9223372036854775807")
		}
		// *any yields int64, never float64.
		var a any
		queryOne(t, db, "SELECT ts_ns FROM logs WHERE row_order = 1", &a)
		if a != int64(9223372036854775807) {
			t.Errorf("ts_ns as any = %v (%T), want int64", a, a)
		}
	})
}
