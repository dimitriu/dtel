package dtelsql

import (
	"bytes"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// Card 16 (test-suite layer 5, doc/09-test-suite-research.md sec 9 item 5):
// conformance testing with dtel itself as the oracle. The same sealed
// captures are read by two independent implementations - this driver
// through database/sql, and dtel's own tooling - and must agree. This is
// the strongest proof of the driver (GOAL.md card 16).
//
// Oracle choice per comparison, deliberately different code paths:
//   - Row sets (TestConformRowSets): `dtel slice` (the dtel binary's own
//     reader, which emits the original saved line bytes, dtel main.go)
//     filtered with jq - a third, independent implementation of the
//     filter semantics.
//   - ORDER BY results (TestConformOrderBy): `dtel slice` sorted with jq.
//     jq compares the ts decimal strings lexicographically, which equals
//     numeric order only for equal-length strings, so each fixture asserts
//     the equal-length invariant; jq numbers are float64 and would lose
//     digits above 2^53, so ts is never sorted as a jq number.
//   - SELECT * (TestConformSelectStar): `dtel slice` rows compared column
//     by column against a test-side restatement of the documented column
//     mapping (doc/02-saved-format.md sec c, README.md). JSON columns are
//     compared semantically (both sides decoded with UseNumber), never
//     byte-wise: re-marshaled key order and escaping are implementation
//     details, the values are the contract.
//   - Raw field values (TestConformFieldValuesCSV): the dtel binary's csv
//     command (dtel telemetry/csv.go) - a different dtel code path than
//     slice - compared field by field, including ts_ns, trace_id, body and
//     the val_int/val_double/val_text typing.
//   - Raw bytes (TestConformRawBytes): `zstd -dc` piped through `jq -S`,
//     which shares no code with either Go implementation, compared
//     positionally in capture order.
//
// cmd/dtelcat is deliberately NOT used as an oracle anywhere: it is built
// on the driver's own scanner, so it could not catch a scanner bug (card
// brief: dtelcat is acceptable only for row sets, and the dtel binary
// covers those too). Every test skips cleanly when the dtel binary, jq or
// zstd are unavailable, so `go test ./...` stays hermetic (doc/09 sec 9
// item 5).

// ---------------------------------------------------------------------------
// Oracle tooling
// ---------------------------------------------------------------------------

// conformOracle locates the external oracle tools and runs them.
type conformOracle struct {
	t              *testing.T
	dtel, jq, zstd string
}

// newConformOracle finds the dtel binary (DTEL_BIN override, then the
// project-local path, then PATH), jq and zstd, and skips the test when
// any is missing.
func newConformOracle(t *testing.T) *conformOracle {
	t.Helper()
	dtel := os.Getenv("DTEL_BIN")
	if dtel == "" {
		dtel, _ = exec.LookPath("dtel")
	}
	jq, jqErr := exec.LookPath("jq")
	zstd, zstdErr := exec.LookPath("zstd")
	if dtel == "" || jqErr != nil || zstdErr != nil {
		t.Skip("conformance oracles unavailable (need the dtel binary, jq and zstd; set DTEL_BIN to override the dtel path)")
	}
	return &conformOracle{t: t, dtel: dtel, jq: jq, zstd: zstd}
}

// run runs one oracle command and returns its stdout, failing the test on
// any error.
func (o *conformOracle) run(name string, args ...string) []byte {
	o.t.Helper()
	return o.runInput(nil, name, args...)
}

// runInput is run with optional stdin input.
func (o *conformOracle) runInput(input []byte, name string, args ...string) []byte {
	o.t.Helper()
	cmd := exec.Command(name, args...)
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		o.t.Fatalf("oracle command failed: %s %s: %v\n%s", name, strings.Join(args, " "), err, stderr.String())
	}
	return stdout.Bytes()
}

// sliceRaw returns the raw saved rows of one signal exactly as dtel's own
// reader emits them: `dtel -f <dir> slice --signal <sig>` writes the
// original line bytes (dtel main.go, default command case) in capture
// order.
func (o *conformOracle) sliceRaw(dir, signal string) []byte {
	return o.run(o.dtel, "-f", dir, "slice", "--signal", signal)
}

// csvRecords runs dtel's csv projection (`dtel -f <dir> csv --signal <sig>
// --fields <list>`) and parses it with encoding/csv. The header row must
// equal the requested field list.
func (o *conformOracle) csvRecords(dir, signal string, fields []string) [][]string {
	o.t.Helper()
	out := o.run(o.dtel, "-f", dir, "csv", "--signal", signal, "--fields", strings.Join(fields, ","))
	recs, err := csv.NewReader(bytes.NewReader(out)).ReadAll()
	if err != nil {
		o.t.Fatalf("parsing dtel csv output: %v", err)
	}
	if len(recs) == 0 || !reflect.DeepEqual(recs[0], fields) {
		o.t.Fatalf("dtel csv header = %v, want %v", recs[0], fields)
	}
	return recs[1:]
}

// jqLines runs `jq -r <filter>` over the input lines. The filter must emit
// one string per output line (row keys never contain newlines in these
// fixtures).
func (o *conformOracle) jqLines(input []byte, filter string) []string {
	return conformSplitStrings(o.runInput(input, o.jq, "-r", filter))
}

// jqArray runs `jq -c -s <filter>` over the input lines. The filter must
// emit one JSON array of strings.
func (o *conformOracle) jqArray(input []byte, filter string) []string {
	o.t.Helper()
	out := o.runInput(input, o.jq, "-c", "-s", filter)
	var arr []string
	if err := json.Unmarshal(bytes.TrimSpace(out), &arr); err != nil {
		o.t.Fatalf("parsing jq array output %q: %v", out, err)
	}
	if arr == nil {
		arr = []string{}
	}
	return arr
}

// zstdRaw returns the decompressed bytes of one data file (`zstd -dc`).
func (o *conformOracle) zstdRaw(path string) []byte {
	return o.run(o.zstd, "-dc", path)
}

// zstdFrames returns the frame count `zstd -l` reports for one file.
func (o *conformOracle) zstdFrames(path string) int {
	o.t.Helper()
	lines := conformSplitStrings(o.run(o.zstd, "-l", path))
	if len(lines) < 2 {
		o.t.Fatalf("unexpected zstd -l output: %q", lines)
	}
	n, err := strconv.Atoi(strings.Fields(lines[1])[0])
	if err != nil {
		o.t.Fatalf("parsing zstd -l frame count from %q", lines[1])
	}
	return n
}

func conformSplitLines(b []byte) [][]byte {
	b = bytes.TrimRight(b, "\n")
	if len(b) == 0 {
		return nil
	}
	return bytes.Split(b, []byte("\n"))
}

func conformSplitStrings(b []byte) []string {
	s := strings.TrimRight(string(b), "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// ---------------------------------------------------------------------------
// Oracle row parsing (precision-safe: json.RawMessage, never float64)
// ---------------------------------------------------------------------------

// conformRow is one saved row as read by the oracle: the raw line plus its
// top-level fields as raw JSON messages, so integers above 2^53 keep every
// digit (doc/02 sec c).
type conformRow struct {
	line   []byte
	fields map[string]json.RawMessage
}

func conformParseRows(t *testing.T, lines [][]byte) []conformRow {
	t.Helper()
	rows := make([]conformRow, 0, len(lines))
	for i, ln := range lines {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(ln, &fields); err != nil {
			t.Fatalf("oracle line %d does not parse: %v", i+1, err)
		}
		rows = append(rows, conformRow{line: ln, fields: fields})
	}
	return rows
}

// raw returns the raw JSON text of a top-level field. ok is false when the
// field is absent or JSON null - both read as NULL by the driver (decision
// D26), so the oracle treats them identically.
func (r conformRow) raw(field string) (json.RawMessage, bool) {
	raw, ok := r.fields[field]
	if !ok || len(raw) == 0 || string(raw) == "null" {
		return nil, false
	}
	return raw, true
}

// str returns the value of a JSON string field.
func (r conformRow) str(field string) (string, bool) {
	raw, ok := r.raw(field)
	if !ok || raw[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// ---------------------------------------------------------------------------
// Column mapping spec: a test-side restatement of the documented schema
// (doc/02-saved-format.md sec c, README.md), written independently of
// logs.go/spans.go/metrics.go so the comparison can catch mapping drift.
// ---------------------------------------------------------------------------

type conformColKind int

const (
	conformColRunID    conformColKind = iota // synthetic: fixture directory base name
	conformColRowOrder                       // synthetic: 1-based capture position
	conformColString                         // JSON string field -> TEXT column
	conformColDecimal                        // decimal string field -> BIGINT column
	conformColBool                           // JSON bool field -> BOOL column
	conformColIntRaw                         // JSON number field -> BIGINT column
	conformColJSON                           // any JSON field -> TEXT column, raw JSON
	conformColVal                            // metric val typing triple (val_int/val_double/val_text)
)

// conformColSpec maps one driver column to its saved-row field and to the
// dtel csv field name (empty when the column is not part of the csv
// comparison).
type conformColSpec struct {
	column string
	field  string
	kind   conformColKind
	csv    string
}

// conformCols lists every column of each table in the documented fixed
// order (README.md "Tables and columns"), per signal name. Card 19
// (decision 7) appended sev_num/name/scope (logs), status_message/
// scope (spans) and scope (metrics) at the END of each list.
var conformCols = map[string][]conformColSpec{
	"log": {
		{"run_id", "", conformColRunID, ""},
		{"row_order", "", conformColRowOrder, ""},
		{"ts_ns", "ts", conformColDecimal, "ts"},
		{"service", "service", conformColString, "service"},
		{"sev", "sev", conformColString, "sev"},
		{"trace_id", "trace_id", conformColString, "trace_id"},
		{"span_id", "span_id", conformColString, "span_id"},
		{"body", "body", conformColJSON, "body"},
		{"res", "res", conformColJSON, "res"},
		{"attr", "attr", conformColJSON, "attr"},
		{"sev_num", "sev_num", conformColIntRaw, "sev_num"},
		{"name", "name", conformColString, "name"},
		{"scope", "scope", conformColString, "scope"},
	},
	"span": {
		{"run_id", "", conformColRunID, ""},
		{"row_order", "", conformColRowOrder, ""},
		{"ts_ns", "ts", conformColDecimal, "ts"},
		{"start_ts_ns", "start_ts", conformColDecimal, "start_ts"},
		{"duration_ns", "duration_ns", conformColDecimal, "duration_ns"},
		{"trace_id", "trace_id", conformColString, "trace_id"},
		{"span_id", "span_id", conformColString, "span_id"},
		{"parent_id", "parent_id", conformColString, "parent_id"},
		{"name", "name", conformColString, "name"},
		{"kind", "kind", conformColString, "kind"},
		{"status", "status", conformColString, "status"},
		{"service", "service", conformColString, "service"},
		{"res", "res", conformColJSON, "res"},
		{"attr", "attr", conformColJSON, "attr"},
		{"status_message", "status_message", conformColString, "status_message"},
		{"scope", "scope", conformColString, "scope"},
	},
	"metric": {
		{"run_id", "", conformColRunID, ""},
		{"row_order", "", conformColRowOrder, ""},
		{"ts_ns", "ts", conformColDecimal, "ts"},
		{"start_ts_ns", "start_ts", conformColDecimal, "start_ts"},
		{"name", "name", conformColString, "name"},
		{"kind", "kind", conformColString, "kind"},
		{"unit", "unit", conformColString, "unit"},
		{"temporality", "temporality", conformColString, "temporality"},
		{"monotonic", "monotonic", conformColBool, "monotonic"},
		{"flags", "flags", conformColIntRaw, "flags"},
		{"val_int", "val", conformColVal, "val"},
		{"val_double", "val", conformColVal, "val"},
		{"val_text", "val", conformColVal, "val"},
		{"exemplars", "exemplars", conformColJSON, "exemplars"},
		{"histogram", "histogram", conformColJSON, "histogram"},
		{"exponential_histogram", "exponential_histogram", conformColJSON, "exponential_histogram"},
		{"summary", "summary", conformColJSON, "summary"},
		{"service", "service", conformColString, "service"},
		{"res", "res", conformColJSON, "res"},
		{"attr", "attr", conformColJSON, "attr"},
		{"scope", "scope", conformColString, "scope"},
	},
}

// ---------------------------------------------------------------------------
// Expected values, computed from the oracle row only
// ---------------------------------------------------------------------------

type conformExpectKind int

const (
	conformExpNil conformExpectKind = iota
	conformExpInt
	conformExpFloat
	conformExpBool
	conformExpString
	conformExpJSON // s holds the oracle's raw JSON text; compared semantically
)

// conformExpect is the value one driver column must deliver (as scanned
// into *any by database/sql) for one oracle row.
type conformExpect struct {
	kind conformExpectKind
	i    int64
	f    float64
	b    bool
	s    string
}

var conformNull = conformExpect{kind: conformExpNil}

// conformExpectFor computes the expected driver value and the expected
// dtel csv field for one column of one oracle row. runID is the fixture
// directory base name; lineIdx is the 1-based capture position (the
// row_order contract, decision D16). Fixture-contract violations (a saved
// row shape no valid dtel capture produces) fail the test loudly instead
// of being silently mapped.
func conformExpectFor(t *testing.T, spec conformColSpec, row conformRow, runID string, lineIdx int) (conformExpect, string) {
	t.Helper()
	switch spec.kind {
	case conformColRunID:
		return conformExpect{kind: conformExpString, s: runID}, ""
	case conformColRowOrder:
		return conformExpect{kind: conformExpInt, i: int64(lineIdx)}, ""
	case conformColVal:
		vInt, vDouble, vText, csvWant := conformValTriple(t, row)
		switch spec.column {
		case "val_int":
			return vInt, csvWant
		case "val_double":
			return vDouble, csvWant
		default:
			return vText, csvWant
		}
	}
	raw, ok := row.raw(spec.field)
	if !ok {
		return conformNull, ""
	}
	switch spec.kind {
	case conformColString:
		s, ok := row.str(spec.field)
		if !ok {
			t.Fatalf("fixture contract: field %q is not a JSON string: %s", spec.field, raw)
		}
		// dtel csv unquotes JSON strings (telemetry/csv.go Append).
		return conformExpect{kind: conformExpString, s: s}, s
	case conformColDecimal:
		s, ok := row.str(spec.field)
		if !ok {
			t.Fatalf("fixture contract: field %q is not a decimal string: %s", spec.field, raw)
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			t.Fatalf("fixture contract: field %q is not int64: %q", spec.field, s)
		}
		return conformExpect{kind: conformExpInt, i: n}, s
	case conformColBool:
		switch string(raw) {
		case "true":
			return conformExpect{kind: conformExpBool, b: true}, "true"
		case "false":
			return conformExpect{kind: conformExpBool, b: false}, "false"
		default:
			t.Fatalf("fixture contract: field %q is not a JSON bool: %s", spec.field, raw)
		}
	case conformColIntRaw:
		n, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil {
			t.Fatalf("fixture contract: field %q is not an integer JSON number: %s", spec.field, raw)
		}
		return conformExpect{kind: conformExpInt, i: n}, string(raw)
	case conformColJSON:
		return conformExpect{kind: conformExpJSON, s: string(raw)}, conformCSVProject(raw)
	}
	t.Fatalf("unknown column kind %d for column %q", spec.kind, spec.column)
	return conformNull, ""
}

// conformValTriple computes the expected val_int/val_double/val_text values
// and the expected csv "val" field from the oracle row, following the
// documented val typing (GOAL.md decision 1, doc/02 sec a and c): a JSON
// string parsing as int64 is an int point; the strings "NaN"/"+Inf"/"-Inf"
// are non-finite doubles; any other JSON string is off-format; a JSON
// number is a double point even when integral; a distribution object means
// all three val_* are NULL.
func conformValTriple(t *testing.T, row conformRow) (vInt, vDouble, vText conformExpect, csvWant string) {
	t.Helper()
	dist := false
	for _, f := range []string{"histogram", "exponential_histogram", "summary"} {
		if _, ok := row.raw(f); ok {
			dist = true
		}
	}
	raw, has := row.raw("val")
	if dist {
		if has {
			t.Fatalf("fixture contract: metric row carries both val and a distribution object: %s", row.line)
		}
		return conformNull, conformNull, conformNull, ""
	}
	if !has {
		return conformNull, conformNull, conformNull, ""
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			t.Fatalf("fixture contract: unparseable val string: %s", raw)
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return conformExpect{kind: conformExpInt, i: n}, conformNull, conformNull, s
		}
		switch s {
		case "NaN", "+Inf", "-Inf":
			return conformNull, conformNull, conformExpect{kind: conformExpString, s: s}, s
		}
		t.Fatalf("fixture contract: val %q is neither an int64 decimal nor a non-finite marker", s)
	}
	f, err := strconv.ParseFloat(string(raw), 64)
	if err != nil {
		t.Fatalf("fixture contract: val number %q does not parse as float64", raw)
	}
	return conformNull, conformExpect{kind: conformExpFloat, f: f}, conformNull, string(raw)
}

// conformCSVProject mirrors the field projection of dtel's csv command
// (dtel telemetry/csv.go Append): an absent or JSON-null field becomes the
// empty string, a JSON string is unquoted, any other JSON value keeps its
// raw text.
func conformCSVProject(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil {
			return s
		}
	}
	return string(raw)
}

// conformCheckExpect compares one driver value (scanned into *any) with
// the expected value.
func conformCheckExpect(t *testing.T, what string, got any, w conformExpect) {
	t.Helper()
	switch w.kind {
	case conformExpNil:
		if got != nil {
			t.Errorf("%s: got %v (%T), want NULL", what, got, got)
		}
	case conformExpInt:
		g, ok := got.(int64)
		if !ok || g != w.i {
			t.Errorf("%s: got %v (%T), want int64(%d)", what, got, got, w.i)
		}
	case conformExpFloat:
		g, ok := got.(float64)
		if !ok || g != w.f {
			t.Errorf("%s: got %v (%T), want float64(%v)", what, got, got, w.f)
		}
	case conformExpBool:
		g, ok := got.(bool)
		if !ok || g != w.b {
			t.Errorf("%s: got %v (%T), want bool(%v)", what, got, got, w.b)
		}
	case conformExpString:
		g, ok := got.(string)
		if !ok || g != w.s {
			t.Errorf("%s: got %v (%T), want string %q", what, got, got, w.s)
		}
	case conformExpJSON:
		g, ok := got.(string)
		if !ok {
			t.Errorf("%s: got %v (%T), want JSON text", what, got, got)
			return
		}
		if !conformJSONEqual(t, g, w.s) {
			t.Errorf("%s: JSON values differ:\n got: %s\nwant: %s", what, g, w.s)
		}
	}
}

// conformJSONEqual compares two JSON texts semantically: both are decoded
// with UseNumber (integers above 2^53 keep every digit) and deep-compared.
// Byte-level differences in key order or escaping are deliberately NOT
// compared - the column contract is the JSON value, not one encoder's
// output shape.
func conformJSONEqual(t *testing.T, a, b string) bool {
	t.Helper()
	da, err := conformDecodeJSON(a)
	if err != nil {
		t.Fatalf("driver JSON column does not parse: %v (%q)", err, a)
	}
	db, err := conformDecodeJSON(b)
	if err != nil {
		t.Fatalf("oracle JSON does not parse: %v (%q)", err, b)
	}
	return reflect.DeepEqual(da, db)
}

func conformDecodeJSON(s string) (any, error) {
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("trailing data after JSON value")
	}
	return v, nil
}

// ---------------------------------------------------------------------------
// Fixtures, tables and row keys
// ---------------------------------------------------------------------------

// conformFixture describes one sealed capture under testdata/.
type conformFixture struct {
	dir     string
	signals []string // signals present in the run (report.json counts > 0)
	service string   // a service name present in this fixture
}

// conformFixtures lists the original card-6 fixture, the three card-16
// fixtures and the card-19 otel-fields fixture (provenance:
// testdata/README.md).
var conformFixtures = []conformFixture{
	{"testdata/sealed-logs-spans-metrics", []string{"log", "span", "metric"}, "checkout"},
	{"testdata/sealed-multiframe-logs", []string{"log"}, "checkout"},
	{"testdata/sealed-varied-spans-metrics", []string{"span", "metric"}, "checkout"},
	{"testdata/sealed-edge-values", []string{"log", "span", "metric"}, "edge-svc"},
	{"testdata/sealed-otel-fields", []string{"log", "span", "metric"}, "otel-svc"},
}

var conformSignalTable = map[string]string{"log": "logs", "span": "spans", "metric": "metrics"}
var conformSignalFile = map[string]string{"log": "logs.ndjson.zst", "span": "spans.ndjson.zst", "metric": "metrics.ndjson.zst"}
var conformSignalReportKey = map[string]string{"log": "logs", "span": "spans", "metric": "metrics"}

// conformKey describes the unique row key of one signal, used to match
// driver rows with oracle rows as sets (no global order exists, GOAL.md
// decision 5). All fixtures keep these keys unique; the tests assert it.
type conformKey struct {
	driverCols []string
	jq         string // jq filter projecting the key from one saved row
	fromRow    func(row conformRow) string
}

var conformKeys = map[string]conformKey{
	"log": {
		driverCols: []string{"ts_ns"},
		jq:         `.ts`,
		fromRow: func(r conformRow) string {
			s, _ := r.str("ts")
			return s
		},
	},
	"span": {
		driverCols: []string{"span_id"},
		jq:         `.span_id`,
		fromRow: func(r conformRow) string {
			s, _ := r.str("span_id")
			return s
		},
	},
	"metric": {
		driverCols: []string{"name", "ts_ns"},
		jq:         `[.name, .ts] | join("|")`,
		fromRow: func(r conformRow) string {
			n, _ := r.str("name")
			s, _ := r.str("ts")
			return n + "|" + s
		},
	},
}

// conformDriverKeys renders the row keys of a driver result. int64 key
// columns render as decimal strings so they compare equal to the oracle's
// decimal-string keys (dtel validates that ts round-trips through int64,
// dtel telemetry/scan.go Parse).
func conformDriverKeys(t *testing.T, cols []string, rows [][]any, keyCols []string) []string {
	t.Helper()
	idx := make([]int, len(keyCols))
	for i, kc := range keyCols {
		idx[i] = conformIndexOf(cols, kc)
		if idx[i] < 0 {
			t.Fatalf("key column %q not in result columns %v", kc, cols)
		}
	}
	keys := make([]string, len(rows))
	for i, r := range rows {
		parts := make([]string, len(idx))
		for j, k := range idx {
			switch v := r[k].(type) {
			case int64:
				parts[j] = strconv.FormatInt(v, 10)
			case string:
				parts[j] = v
			default:
				t.Fatalf("key column %q has unexpected value %v (%T)", keyCols[j], r[k], r[k])
			}
		}
		keys[i] = strings.Join(parts, "|")
	}
	return keys
}

func conformIndexOf(list []string, s string) int {
	for i, x := range list {
		if x == s {
			return i
		}
	}
	return -1
}

// conformAssertKeys asserts the fixture contract the comparisons rely on:
// the key fields are present in every oracle row and the keys are unique.
func conformAssertKeys(t *testing.T, what, sig string, rows []conformRow) {
	t.Helper()
	seen := make(map[string]int, len(rows))
	for i, r := range rows {
		if _, ok := r.str("ts"); !ok {
			t.Fatalf("%s: fixture contract: row %d has no ts string: %s", what, i+1, r.line)
		}
		switch sig {
		case "span":
			if _, ok := r.str("span_id"); !ok {
				t.Fatalf("%s: fixture contract: row %d has no span_id: %s", what, i+1, r.line)
			}
		case "metric":
			if _, ok := r.str("name"); !ok {
				t.Fatalf("%s: fixture contract: row %d has no name: %s", what, i+1, r.line)
			}
		}
		k := conformKeys[sig].fromRow(r)
		if k == "" || k == "|" {
			t.Fatalf("%s: fixture contract: row %d has an empty key: %s", what, i+1, r.line)
		}
		if prev, dup := seen[k]; dup {
			t.Fatalf("%s: fixture contract: duplicate row key %q (rows %d and %d); keys must be unique for set comparisons", what, k, prev+1, i+1)
		}
		seen[k] = i
	}
}

// conformAssertOrderable asserts the fixture contract the ORDER BY
// comparisons rely on. Order columns must be present (an absent column
// reads as NULL, which the driver sorts last on ASC while jq sorts null
// first) and unique in every row: the driver's sort is stable and keeps capture order for equal keys
// (decision D22), while jq's sort tie order cannot express that (and
// `sort_by(...) | reverse` flips it), so a tied order key would make the
// two orderings incomparable - a tie must fail here loudly instead of
// surfacing as a confusing mismatch. For ts ordering all ts strings must
// also have the same length: jq sorts strings lexicographically, which
// equals numeric order only for equal-length decimal strings (jq numbers
// are float64 and would lose digits above 2^53, so ts is never sorted as
// a jq number).
func conformAssertOrderable(t *testing.T, what, sig string, rows []conformRow) {
	t.Helper()
	seen := make(map[string]bool, len(rows))
	switch sig {
	case "log", "span":
		lengths := map[int]bool{}
		for _, r := range rows {
			s, ok := r.str("ts")
			if !ok {
				t.Fatalf("%s: fixture contract: row missing ts: %s", what, r.line)
			}
			if seen[s] {
				t.Fatalf("%s: fixture contract: duplicate ts %q; ORDER BY ts comparisons require unique ts (see the tie rule in this function's doc comment)", what, s)
			}
			seen[s] = true
			lengths[len(s)] = true
		}
		if len(lengths) > 1 {
			t.Fatalf("%s: fixture contract: ts strings have mixed lengths %v; jq string sort would not match numeric order", what, lengths)
		}
	case "metric":
		// Metrics are ordered by name (the original card-6 fixture ties on
		// ts), so names must be unique.
		for _, r := range rows {
			n, ok := r.str("name")
			if !ok {
				t.Fatalf("%s: fixture contract: metric row missing name: %s", what, r.line)
			}
			if seen[n] {
				t.Fatalf("%s: fixture contract: duplicate metric name %q; ORDER BY name comparisons require unique names", what, n)
			}
			seen[n] = true
		}
	}
	if sig == "span" {
		// kind is the primary key of the multi-term ORDER BY comparison.
		for _, r := range rows {
			if _, ok := r.str("kind"); !ok {
				t.Fatalf("%s: fixture contract: span row missing kind: %s", what, r.line)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Comparison helpers
// ---------------------------------------------------------------------------

func conformEqualStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// conformCompareSets compares two key lists as sets (order-insensitive).
func conformCompareSets(t *testing.T, what string, got, want []string) {
	t.Helper()
	gs := append([]string(nil), got...)
	ws := append([]string(nil), want...)
	sort.Strings(gs)
	sort.Strings(ws)
	if conformEqualStrings(gs, ws) {
		return
	}
	onlyGot, onlyWant := conformDiff(gs, ws)
	t.Errorf("%s: row sets differ (%d got vs %d want)\n only in driver: %v\n only in oracle: %v",
		what, len(gs), len(ws), conformFirst(onlyGot, 5), conformFirst(onlyWant, 5))
}

// conformCompareLists compares two key lists as ordered lists.
func conformCompareLists(t *testing.T, what string, got, want []string) {
	t.Helper()
	if conformEqualStrings(got, want) {
		return
	}
	t.Errorf("%s: ordered results differ (%d got vs %d want)\n got:  %v\nwant: %v",
		what, len(got), len(want), conformFirst(got, 8), conformFirst(want, 8))
}

func conformDiff(a, b []string) (onlyA, onlyB []string) {
	setA := make(map[string]bool, len(a))
	setB := make(map[string]bool, len(b))
	for _, x := range a {
		setA[x] = true
	}
	for _, x := range b {
		setB[x] = true
	}
	for _, x := range a {
		if !setB[x] {
			onlyA = append(onlyA, x)
		}
	}
	for _, x := range b {
		if !setA[x] {
			onlyB = append(onlyB, x)
		}
	}
	return onlyA, onlyB
}

func conformFirst(list []string, n int) []string {
	if len(list) > n {
		return list[:n]
	}
	return list
}

// openConformDB opens one fixture through database/sql.
func openConformDB(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("dtel", dir)
	if err != nil {
		t.Fatalf("sql.Open(%q): %v", dir, err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// conformSignalSealed reports whether the run's manifest lists the signal,
// cross-checking that the data file's existence agrees with the manifest
// (dtel creates signal files lazily, doc/02 sec b).
func conformSignalSealed(t *testing.T, dir, sig string) bool {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatalf("reading manifest.json: %v", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("parsing manifest.json: %v", err)
	}
	_, inManifest := m[sig]
	_, statErr := os.Stat(filepath.Join(dir, conformSignalFile[sig]))
	if inManifest != (statErr == nil) {
		t.Fatalf("fixture contract: manifest lists %q=%v but data file stat error is %v", sig, inManifest, statErr)
	}
	return inManifest
}

// conformReportCount returns the signal's row count from the run's
// report.json (dtel's own account of what it wrote).
func conformReportCount(t *testing.T, dir, sig string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "report.json"))
	if err != nil {
		t.Fatalf("reading report.json: %v", err)
	}
	var r map[string]json.RawMessage
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatalf("parsing report.json: %v", err)
	}
	raw, ok := r[conformSignalReportKey[sig]]
	if !ok {
		return 0
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		t.Fatalf("parsing report.json count for %q: %v", sig, err)
	}
	return n
}

// ---------------------------------------------------------------------------
// TestConformRowSets: WHERE row sets, driver vs dtel slice + jq
// ---------------------------------------------------------------------------

// conformWhere is one row-set comparison: the driver query and the jq
// filter that selects the same rows from the dtel slice output and projects
// the row key.
type conformWhere struct {
	name string
	sql  string
	jq   string
}

// conformWheres builds the representative WHERE queries per signal. The jq
// conditions mirror the SQL semantics for these shapes: equality on a
// string field matches exactly when the field is present with that value
// (an absent field is null in jq and NULL in SQL, matching neither side),
// and IS NULL / IS NOT NULL map to == null / != null.
func conformWheres(sig, service string) []conformWhere {
	key := conformKeys[sig]
	base := "SELECT " + strings.Join(key.driverCols, ", ") + " FROM " + conformSignalTable[sig]
	k := key.jq
	w := func(name, where, jqcond string) conformWhere {
		q := conformWhere{name: name, sql: base, jq: k}
		if where != "" {
			q.sql += " WHERE " + where
			q.jq = "select(" + jqcond + ") | " + k
		}
		return q
	}
	// Fixture service names are identifier-like ASCII, safe to embed in a
	// SQL string literal and a jq string literal without escaping.
	svcSQL := "service = '" + service + "'"
	svcJQ := `.service == "` + service + `"`
	switch sig {
	case "log":
		return []conformWhere{
			w("all", "", ""),
			w("sev-error", "sev = 'ERROR'", `.sev == "ERROR"`),
			w("service", svcSQL, svcJQ),
			w("trace-not-null", "trace_id IS NOT NULL", `.trace_id != null`),
			w("trace-null", "trace_id IS NULL", `.trace_id == null`),
		}
	case "span":
		return []conformWhere{
			w("all", "", ""),
			w("status-error", "status = 'ERROR'", `.status == "ERROR"`),
			w("kind-server", "kind = 'SERVER'", `.kind == "SERVER"`),
			w("parent-null", "parent_id IS NULL", `.parent_id == null`),
			w("service", svcSQL, svcJQ),
		}
	default: // metric
		return []conformWhere{
			w("all", "", ""),
			w("kind-gauge", "kind = 'gauge'", `.kind == "gauge"`),
			w("kind-histogram", "kind = 'histogram'", `.kind == "histogram"`),
			w("monotonic-not-null", "monotonic IS NOT NULL", `.monotonic != null`),
			w("service", svcSQL, svcJQ),
		}
	}
}

// TestConformRowSets compares WHERE query row sets between the driver and
// the oracle (dtel slice filtered with jq), as sets keyed by each signal's
// unique key column.
func TestConformRowSets(t *testing.T) {
	o := newConformOracle(t)
	for _, fx := range conformFixtures {
		db := openConformDB(t, fx.dir)
		for _, sig := range fx.signals {
			raw := o.sliceRaw(fx.dir, sig)
			rows := conformParseRows(t, conformSplitLines(raw))
			what := filepath.Base(fx.dir) + "/" + sig
			conformAssertKeys(t, what, sig, rows)
			for _, w := range conformWheres(sig, fx.service) {
				t.Run(what+"/"+w.name, func(t *testing.T) {
					cols, drows := queryAll(t, db, w.sql)
					dkeys := conformDriverKeys(t, cols, drows, conformKeys[sig].driverCols)
					// Oracle: dtel's own reader output filtered by jq.
					okeys := o.jqLines(raw, w.jq)
					conformCompareSets(t, w.sql, dkeys, okeys)
				})
			}
		}
	}
}

// ---------------------------------------------------------------------------
// TestConformOrderBy: ORDER BY / LIMIT results, driver vs dtel slice + jq
// ---------------------------------------------------------------------------

// conformOrder is one ordered comparison: the driver query and the slurped
// jq filter that must emit the expected ordered key list as a JSON array.
type conformOrder struct {
	name string
	sql  string
	jq   string
}

// conformOrders builds the ORDER BY / LIMIT queries per signal. All order
// columns are non-NULL in every fixture (asserted by
// conformAssertOrderable) and tie-free, so the driver's stable sort and
// jq's sort agree exactly.
func conformOrders(sig string) []conformOrder {
	key := conformKeys[sig]
	base := "SELECT " + strings.Join(key.driverCols, ", ") + " FROM " + conformSignalTable[sig]
	k := key.jq
	switch sig {
	case "log":
		return []conformOrder{
			{"ts-desc", base + " ORDER BY ts_ns DESC",
				"sort_by(.ts) | reverse | map(" + k + ")"},
			{"ts-asc-limit", base + " ORDER BY ts_ns ASC LIMIT 5",
				"sort_by(.ts) | .[0:5] | map(" + k + ")"},
			{"sev-error-ts-desc-limit", base + " WHERE sev = 'ERROR' ORDER BY ts_ns DESC LIMIT 3",
				`map(select(.sev == "ERROR")) | sort_by(.ts) | reverse | .[0:3] | map(` + k + `)`},
		}
	case "span":
		return []conformOrder{
			{"ts-desc", base + " ORDER BY ts_ns DESC",
				"sort_by(.ts) | reverse | map(" + k + ")"},
			{"ts-asc-limit", base + " ORDER BY ts_ns ASC LIMIT 4",
				"sort_by(.ts) | .[0:4] | map(" + k + ")"},
			{"kind-ts-asc", base + " ORDER BY kind ASC, ts_ns ASC",
				"sort_by(.kind, .ts) | map(" + k + ")"},
		}
	default: // metric
		return []conformOrder{
			{"name-asc", base + " ORDER BY name ASC",
				"sort_by(.name) | map(" + k + ")"},
			{"name-desc-limit", base + " ORDER BY name DESC LIMIT 3",
				"sort_by(.name) | reverse | .[0:3] | map(" + k + ")"},
			{"kind-gauge-name-asc", base + " WHERE kind = 'gauge' ORDER BY name ASC",
				`map(select(.kind == "gauge")) | sort_by(.name) | map(` + k + `)`},
		}
	}
}

// TestConformOrderBy compares ORDER BY / LIMIT query results between the
// driver and the oracle (dtel slice sorted with jq), exactly as ordered
// lists.
func TestConformOrderBy(t *testing.T) {
	o := newConformOracle(t)
	for _, fx := range conformFixtures {
		db := openConformDB(t, fx.dir)
		for _, sig := range fx.signals {
			raw := o.sliceRaw(fx.dir, sig)
			rows := conformParseRows(t, conformSplitLines(raw))
			what := filepath.Base(fx.dir) + "/" + sig
			conformAssertKeys(t, what, sig, rows)
			conformAssertOrderable(t, what, sig, rows)
			for _, q := range conformOrders(sig) {
				t.Run(what+"/"+q.name, func(t *testing.T) {
					cols, drows := queryAll(t, db, q.sql)
					dkeys := conformDriverKeys(t, cols, drows, conformKeys[sig].driverCols)
					// Oracle: dtel's own reader output sorted by jq. ts is
					// sorted as a string (equal-length invariant asserted
					// above), never as a jq number (float64 loses digits
					// above 2^53).
					okeys := o.jqArray(raw, q.jq)
					conformCompareLists(t, q.sql, dkeys, okeys)
				})
			}
		}
	}
}

// ---------------------------------------------------------------------------
// TestConformSelectStar: SELECT * over every table of every fixture, driver
// vs dtel slice, column by column
// ---------------------------------------------------------------------------

// TestConformSelectStar runs SELECT * for all three tables on every
// fixture - including signals absent from a run, which must return zero
// rows - and compares every column of every row against the oracle (dtel
// slice) using the test-side column mapping. Rows are matched as sets by
// their unique key; row_order is compared against the oracle row's capture
// position, which also pins append-order agreement. report.json's counts
// (dtel's own account) must agree with both sides.
func TestConformSelectStar(t *testing.T) {
	o := newConformOracle(t)
	for _, fx := range conformFixtures {
		db := openConformDB(t, fx.dir)
		for _, sig := range []string{"log", "span", "metric"} {
			t.Run(filepath.Base(fx.dir)+"/"+sig, func(t *testing.T) {
				specs := conformCols[sig]
				wantCols := make([]string, len(specs))
				for i, s := range specs {
					wantCols[i] = s.column
				}
				cols, drows := queryAll(t, db, "SELECT * FROM "+conformSignalTable[sig])
				if !reflect.DeepEqual(cols, wantCols) {
					t.Fatalf("SELECT * columns = %v, want %v", cols, wantCols)
				}
				if !conformSignalSealed(t, fx.dir, sig) {
					// Signal absent from the run: dtel wrote no file for
					// it, so both implementations must yield zero rows
					// (decision D9).
					if len(drows) != 0 {
						t.Errorf("absent signal %q: driver returned %d rows, want 0", sig, len(drows))
					}
					return
				}
				raw := o.sliceRaw(fx.dir, sig)
				orows := conformParseRows(t, conformSplitLines(raw))
				conformAssertKeys(t, filepath.Base(fx.dir)+"/"+sig, sig, orows)
				if n := conformReportCount(t, fx.dir, sig); n != len(orows) {
					t.Errorf("report.json count for %q is %d, dtel slice yielded %d rows", sig, n, len(orows))
				}
				if len(drows) != len(orows) {
					t.Fatalf("driver returned %d rows, oracle yielded %d", len(drows), len(orows))
				}
				// Match rows as sets by unique key.
				dmap := make(map[string]map[string]any, len(drows))
				for _, r := range drows {
					m := make(map[string]any, len(cols))
					for j, c := range cols {
						m[c] = r[j]
					}
					k := conformDriverKeys(t, cols, [][]any{r}, conformKeys[sig].driverCols)[0]
					if _, dup := dmap[k]; dup {
						t.Fatalf("driver returned duplicate key %q", k)
					}
					dmap[k] = m
				}
				runID := filepath.Base(fx.dir)
				for i, orow := range orows {
					k := conformKeys[sig].fromRow(orow)
					drow, ok := dmap[k]
					if !ok {
						t.Errorf("oracle row %q is missing from the driver result", k)
						continue
					}
					delete(dmap, k)
					for _, spec := range specs {
						w, _ := conformExpectFor(t, spec, orow, runID, i+1)
						conformCheckExpect(t, fmt.Sprintf("%s row %q column %s", sig, k, spec.column), drow[spec.column], w)
					}
				}
				for k := range dmap {
					t.Errorf("driver row %q is not present in the oracle output", k)
				}
			})
		}
	}
}

// ---------------------------------------------------------------------------
// TestConformFieldValuesCSV: raw field values vs the dtel binary's csv
// ---------------------------------------------------------------------------

// TestConformFieldValuesCSV compares raw field values - ts_ns, ids,
// severities, bodies, span fields and the metric val_int/val_double/
// val_text typing - between the driver and the dtel binary's csv command
// (dtel telemetry/csv.go, a different dtel code path than slice). Every
// value is checked three ways: the driver column against the expectation
// computed from the dtel slice row, and the csv field against the
// expectation computed from the same oracle row via dtel's documented csv
// projection rule. Rows are matched by their unique key.
func TestConformFieldValuesCSV(t *testing.T) {
	o := newConformOracle(t)
	for _, fx := range conformFixtures {
		db := openConformDB(t, fx.dir)
		for _, sig := range fx.signals {
			t.Run(filepath.Base(fx.dir)+"/"+sig, func(t *testing.T) {
				specs := conformCols[sig]
				// Driver columns and csv fields, both derived from the
				// spec so they stay aligned; the three val_* columns
				// share the single csv field "val".
				var cols, csvFields []string
				csvFirst := map[string]int{} // csv field -> first spec index
				for i, s := range specs {
					if s.csv == "" {
						continue
					}
					cols = append(cols, s.column)
					if _, seen := csvFirst[s.csv]; !seen {
						csvFirst[s.csv] = i
						csvFields = append(csvFields, s.csv)
					}
				}
				qcols, drows := queryAll(t, db, "SELECT "+strings.Join(cols, ", ")+" FROM "+conformSignalTable[sig])
				if !reflect.DeepEqual(qcols, cols) {
					t.Fatalf("query columns = %v, want %v", qcols, cols)
				}
				raw := o.sliceRaw(fx.dir, sig)
				orows := conformParseRows(t, conformSplitLines(raw))
				conformAssertKeys(t, filepath.Base(fx.dir)+"/"+sig, sig, orows)
				crecs := o.csvRecords(fx.dir, sig, csvFields)
				if len(drows) != len(orows) || len(crecs) != len(orows) {
					t.Fatalf("row counts differ: driver %d, dtel slice %d, dtel csv %d", len(drows), len(orows), len(crecs))
				}
				// Key both result sets.
				key := conformKeys[sig]
				dkeys := conformDriverKeys(t, qcols, drows, key.driverCols)
				dmap := make(map[string]int, len(dkeys))
				for i, k := range dkeys {
					if _, dup := dmap[k]; dup {
						t.Fatalf("driver returned duplicate key %q", k)
					}
					dmap[k] = i
				}
				cmap := make(map[string]int, len(crecs))
				for i, rec := range crecs {
					k := conformCSVKey(sig, csvFields, rec)
					if _, dup := cmap[k]; dup {
						t.Fatalf("dtel csv returned duplicate key %q", k)
					}
					cmap[k] = i
				}
				runID := filepath.Base(fx.dir)
				for li, orow := range orows {
					k := key.fromRow(orow)
					di, ok := dmap[k]
					if !ok {
						t.Errorf("oracle row %q is missing from the driver result", k)
						continue
					}
					ci, ok := cmap[k]
					if !ok {
						t.Errorf("oracle row %q is missing from the dtel csv output", k)
						continue
					}
					for i, spec := range specs {
						if spec.csv == "" {
							continue
						}
						w, csvWant := conformExpectFor(t, spec, orow, runID, li+1)
						conformCheckExpect(t, fmt.Sprintf("%s row %q column %s (vs dtel slice)", sig, k, spec.column),
							drows[di][conformIndexOf(cols, spec.column)], w)
						// Check each csv field once, at its first spec.
						if csvFirst[spec.csv] == i {
							got := crecs[ci][conformIndexOf(csvFields, spec.csv)]
							if got != csvWant {
								t.Errorf("%s row %q csv field %q = %q, want %q (dtel csv projection of the slice row)",
									sig, k, spec.csv, got, csvWant)
							}
						}
					}
				}
			})
		}
	}
}

// conformCSVKey renders the row key from one parsed dtel csv record.
func conformCSVKey(sig string, csvFields []string, rec []string) string {
	at := func(field string) string {
		i := conformIndexOf(csvFields, field)
		if i < 0 {
			return ""
		}
		return rec[i]
	}
	switch sig {
	case "log":
		return at("ts")
	case "span":
		return at("span_id")
	default:
		return at("name") + "|" + at("ts")
	}
}

// ---------------------------------------------------------------------------
// TestConformRawBytes: driver vs zstd -dc + jq (no dtel code at all)
// ---------------------------------------------------------------------------

// TestConformRawBytes compares the driver against the raw capture bytes
// decompressed with zstd -dc and projected with jq -S - an oracle that
// shares no code with either Go implementation. Rows are compared
// positionally in capture order: the driver streams rows in scan order
// when no ORDER BY is given (decision D19) and zstd -dc lists lines in file
// order, so a positional comparison also pins that the two orders agree.
// Key fields are compared byte-exactly; JSON columns semantically. The
// multi-frame fixture property (card 16 requirement: logs.ndjson.zst spans
// several 64 KiB frames) is asserted here with zstd -l.
func TestConformRawBytes(t *testing.T) {
	o := newConformOracle(t)
	for _, fx := range conformFixtures {
		db := openConformDB(t, fx.dir)
		for _, sig := range fx.signals {
			t.Run(filepath.Base(fx.dir)+"/"+sig, func(t *testing.T) {
				path := filepath.Join(fx.dir, conformSignalFile[sig])
				if filepath.Base(fx.dir) == "sealed-multiframe-logs" && sig == "log" {
					if n := o.zstdFrames(path); n < 3 {
						t.Errorf("multiframe fixture %s has %d zstd frames, want at least 3", path, n)
					}
				}
				raw := o.zstdRaw(path)
				lines := conformSplitLines(raw)
				var jqFilter, driverQuery string
				var jsonCols []string
				switch sig {
				case "log":
					jqFilter = `{k: .ts, body: .body, res: .res, attr: .attr}`
					jsonCols = []string{"body", "res", "attr"}
					driverQuery = "SELECT ts_ns, body, res, attr FROM logs"
				case "span":
					jqFilter = `{k: .span_id, res: .res, attr: .attr}`
					jsonCols = []string{"res", "attr"}
					driverQuery = "SELECT span_id, res, attr FROM spans"
				default: // metric
					jqFilter = `{k: ([.name, .ts] | join("|")), res: .res, attr: .attr, histogram: .histogram, exemplars: .exemplars}`
					jsonCols = []string{"res", "attr", "histogram", "exemplars"}
					driverQuery = "SELECT name, ts_ns, res, attr, histogram, exemplars FROM metrics"
				}
				// jq -cS: compact output, sorted object keys.
				jlines := conformSplitLines(o.runInput(raw, o.jq, "-c", "-S", jqFilter))
				cols, drows := queryAll(t, db, driverQuery)
				if len(drows) != len(lines) || len(jlines) != len(lines) {
					t.Fatalf("row counts differ: driver %d, zstd lines %d, jq lines %d", len(drows), len(lines), len(jlines))
				}
				keyCols := conformKeys[sig].driverCols
				for i := range lines {
					var jrow map[string]json.RawMessage
					if err := json.Unmarshal(jlines[i], &jrow); err != nil {
						t.Fatalf("jq line %d does not parse: %v", i+1, err)
					}
					// Key, byte-exact.
					dkey := conformDriverKeys(t, cols, [][]any{drows[i]}, keyCols)[0]
					jkeyRaw, ok := jrow["k"]
					if !ok {
						t.Fatalf("jq line %d has no key", i+1)
					}
					var jkey string
					if err := json.Unmarshal(jkeyRaw, &jkey); err != nil {
						t.Fatalf("jq line %d key is not a string: %v", i+1, err)
					}
					if dkey != jkey {
						t.Errorf("row %d key: driver %q, raw-bytes oracle %q", i+1, dkey, jkey)
					}
					// JSON columns, semantic comparison; jq emits null for
					// absent fields, which must read as NULL.
					for _, col := range jsonCols {
						jraw, ok := jrow[col]
						got := drows[i][conformIndexOf(cols, col)]
						if !ok || string(jraw) == "null" {
							if got != nil {
								t.Errorf("row %d column %s: driver %v, raw-bytes oracle has no value", i+1, col, got)
							}
							continue
						}
						gs, ok := got.(string)
						if !ok {
							t.Errorf("row %d column %s: driver value %v (%T) is not JSON text", i+1, col, got, got)
							continue
						}
						if !conformJSONEqual(t, gs, string(jraw)) {
							t.Errorf("row %d column %s: JSON values differ:\n got: %s\nwant: %s", i+1, col, gs, string(jraw))
						}
					}
				}
			})
		}
	}
}
