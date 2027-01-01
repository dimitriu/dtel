package sqlcli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dimitriu/dtel/internal/dtelsql"
	"github.com/dimitriu/dtel/internal/dtelsql/assertctx"
)

// signalOfTable maps an --require table name to the dtel signal name
// used by the sealed reader and the report.json count fields.
var signalOfTable = map[string]string{
	"logs":    "log",
	"spans":   "span",
	"metrics": "metric",
}

// reportSignals lists the three signals in reconciliation order.
var reportSignals = []string{"log", "span", "metric"}

// reportEvidence is the validated content of RUN/report.json. Only
// what the assertion needs is kept; exitCode is preserved exactly as
// written (JSON null or a number) and NEVER interpreted (doc/15: "Do
// not use exit_code as the assertion result. A dtel write import has
// null exit_code. Preserve it as such.").
type reportEvidence struct {
	logs     int64
	spans    int64
	metrics  int64
	exitCode any
}

// runAssert executes the assert command (doc/15). The order follows
// the proposal's sketch exactly:
//
//	validate command; create context
//	validate report and reconcile evidence
//	execute; read metadata
//	while rows.Next(): scan and increment; retain only the bounded sample
//	check Rows.Err, Close, context, encoder and flush errors -> 2
//	compare count with expectation, write summary and diagnostics
//	return 0 on pass, 1 on mismatch
func runAssert(ctx context.Context, o *options, stdout, stderr io.Writer) int {
	// 1. Validate the evidence BEFORE executing anything. Missing or
	// malformed evidence is exit 2, never a passed or failed check.
	rep, err := validateReport(o.runDir)
	if err != nil {
		diag(stderr, "unusable evidence: %v", err)
		return 2
	}
	// 2. Reconcile the report's three counts against one full
	// envelope scan per signal through the sealed reader. This extra
	// pass is deliberate (doc/15): a corrupt tail beyond the query's
	// LIMIT invalidates the evidence even when the query alone would
	// succeed. Its cost is measured in doc/07.
	counts, err := reconcileCounts(ctx, o.runDir, rep)
	if err != nil {
		diag(stderr, "unusable evidence: %v", err)
		return 2
	}
	// 3. Each --require signal must have data: a fully empty run
	// cannot pass, and an unsampled test must require evidence of the
	// relevant request in logs too (doc/15).
	for _, table := range o.require {
		if counts[signalOfTable[table]] == 0 {
			diag(stderr, "--require %s: the capture contains no rows for the %s signal (a required signal with zero rows is unusable evidence, not a passed check)", table, signalOfTable[table])
			return 2
		}
	}
	// 4. Execute the query under the assertion context: the driver's
	// shared execution path then rejects an effective LIMIT 0
	// (literal or bound), which could otherwise make --empty pass
	// regardless of the data. LIMIT 0 stays legal in the query
	// command, which sets no marker.
	db, err := openDB(o.runDir)
	if err != nil {
		diag(stderr, "%v", err)
		return 2
	}
	defer db.Close()
	rows, err := db.QueryContext(assertctx.New(ctx), o.sql, o.bindArgs...)
	if err != nil {
		diag(stderr, "%v", err)
		return 2
	}
	cols, types, err := rowMetadata(rows)
	if err != nil {
		rows.Close()
		diag(stderr, "%v", err)
		return 2
	}
	// 5. Iterate ALL rows: scan and count; retain only the requested
	// bounded sample. The evaluation is never decided early, and the
	// diagnostic cap never limits it.
	retain := o.expect == "empty" && o.showSet && o.show > 0
	var count int64
	var samples *sampleSet
	if retain {
		// Card 35 (R14): the sample set bounds the COMPLETE
		// diagnostic - header, retained rows and the omission
		// indicator together - and keeps rows intact.
		var err error
		samples, err = newSampleSet(cols, types, o.show)
		if err != nil {
			rows.Close()
			diag(stderr, "encoding sample header: %v", err)
			return 2
		}
	}
	dest, ptrs := scanTargets(len(cols))
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			rows.Close()
			diag(stderr, "scanning row: %v", err)
			return 2
		}
		count++
		if samples != nil && samples.wantMore() {
			vals, err := encodeRowValues(dest, cols, types)
			if err != nil {
				rows.Close()
				diag(stderr, "%v", err)
				return 2
			}
			line, err := marshalLine(vals)
			if err != nil {
				rows.Close()
				diag(stderr, "encoding sample row: %v", err)
				return 2
			}
			samples.add(line)
		}
	}
	// 6. Any late error fails the command with 2 even when an early
	// row already proved a violation (doc/15: "A failure decoding the
	// last row gives 2 even if the first row already proved a
	// violation").
	if err := rows.Err(); err != nil {
		diag(stderr, "%v", err)
		return 2
	}
	if err := rows.Close(); err != nil {
		diag(stderr, "closing rows: %v", err)
		return 2
	}
	if err := ctx.Err(); err != nil {
		diag(stderr, "%v", err)
		return 2
	}
	// 7. Evaluate the expectation on the completed count and write
	// the one JSON summary to stdout. Diagnostics go to stderr.
	passed := (o.expect == "empty" && count == 0) || (o.expect == "nonempty" && count > 0)
	enc := newLineEncoder(stdout)
	if err := enc.encode(summaryLine{
		Expect: o.expect,
		Rows:   strconv.FormatInt(count, 10),
		Passed: passed,
	}); err != nil {
		diag(stderr, "writing summary: %v", err)
		return 2
	}
	if err := enc.flush(); err != nil {
		diag(stderr, "flushing summary: %v", err)
		return 2
	}
	// Card 35 (R8): recheck the context after the successful flush -
	// output can block past the last check (a slow or closed pipe),
	// and a deadline that expired during the write is a timeout
	// (exit 2), not a pass or a mismatch.
	if err := ctx.Err(); err != nil {
		diag(stderr, "%v", err)
		return 2
	}
	if passed {
		return 0
	}
	// 8. Failed --empty with --show: emit the retained bounded sample
	// to stderr (diagnostics), indicating omissions. The sample keeps
	// whole rows only - a row whose marshaled line exceeds the remaining
	// budget is dropped WHOLE, IDs included - so selecting ID columns
	// before bodies or attributes does NOT save them (one oversized body
	// in the same projected row drops the IDs with it); project the ID
	// columns ALONE to keep each sampled row small enough to retain
	// (README guidance; doc-18 ISSUE 36).
	if retain {
		if err := samples.writeTo(stderr, count); err != nil {
			diag(stderr, "writing violation samples: %v", err)
			return 2
		}
		// Card 35 (R8): recheck the context after the final flush
		// as well (see above).
		if err := ctx.Err(); err != nil {
			diag(stderr, "%v", err)
			return 2
		}
	}
	return 1
}

// sampleSet collects the bounded --show violation diagnostic (card
// 35, R14). The COMPLETE emitted diagnostic - the metadata header
// line, the retained row lines and the omission indicator - stays
// within maxSampleBytes, with space for the omission line reserved up
// front (the old counter excluded the header and omission lines, so a
// 70 KiB literal lookup key in a column label could emit an oversized
// header for a tiny sample). Rows are kept intact: a row that does
// not fit the remaining budget is skipped whole (never truncated
// mid-value) and later, smaller rows can still be retained, so one
// long body no longer suppresses every LATER sample - but the
// oversized row itself is dropped whole, IDs included, because the
// whole marshaled row line (every projected column) is what the budget
// is checked against (doc-18 ISSUE 36). The caller always counts the
// full result, regardless of what is retained here.
type sampleSet struct {
	header    []byte   // marshaled metadata line; nil when it alone would exceed the budget
	rows      [][]byte // retained row lines, each with its trailing newline
	rowBudget int      // remaining byte budget for row lines
	maxRows   int      // the --show N count bound
}

// newSampleSet prepares the bounded diagnostic for one assert run.
// When the header line plus the omission reserve already exceeds
// maxSampleBytes, no header and no rows are retained (rowBudget stays
// zero): only the bounded omission indicator is written.
func newSampleSet(cols, types []string, maxRows int) (*sampleSet, error) {
	hdr, err := marshalLine(headerLine{Columns: cols, Types: types})
	if err != nil {
		return nil, err
	}
	s := &sampleSet{maxRows: maxRows}
	if len(hdr)+omittedLineReserve <= maxSampleBytes {
		s.header = hdr
		s.rowBudget = maxSampleBytes - len(hdr) - omittedLineReserve
	}
	return s, nil
}

// wantMore reports whether another row should be encoded and offered
// to add: fewer than maxRows retained and enough budget left for the
// smallest possible row line.
func (s *sampleSet) wantMore() bool {
	return len(s.rows) < s.maxRows && s.rowBudget >= minRowLineBytes
}

// add offers one marshaled row line to the diagnostic. A row that
// does not fit the remaining budget is skipped whole; later rows can
// still be retained. The header invariant holds by construction: a
// nil header means rowBudget is zero, so no row is ever retained
// without a fitting header.
func (s *sampleSet) add(line []byte) {
	if !s.wantMore() || len(line) > s.rowBudget {
		return
	}
	s.rows = append(s.rows, line)
	s.rowBudget -= len(line)
}

// writeTo emits the complete diagnostic to w as NDJSON: the header
// (only when at least one row was retained - it fits by
// construction), the retained rows, and the omission indicator when
// rows were left out. The total stays within maxSampleBytes because
// the omission line was reserved up front and is never longer than
// omittedLineReserve.
func (s *sampleSet) writeTo(w io.Writer, count int64) error {
	enc := newLineEncoder(w)
	if len(s.rows) > 0 {
		if err := enc.writeRaw(s.header); err != nil {
			return err
		}
		for _, line := range s.rows {
			if err := enc.writeRaw(line); err != nil {
				return err
			}
		}
	}
	if omitted := count - int64(len(s.rows)); omitted > 0 {
		if err := enc.encode(omittedLine{Omitted: strconv.FormatInt(omitted, 10)}); err != nil {
			return err
		}
	}
	return enc.flush()
}

// reconcileCounts opens the sealed run and scans each of the three
// signals in full through the sealed reader (Run.CountSignal), then
// compares the counts with the report. Card 23's rules apply
// unchanged inside the scan: manifest membership is consulted before
// the file is opened (an unlisted signal counts zero rows even when
// a stale file sits in the directory), a listed signal with a
// missing file is an error, and every consumed line passes envelope
// validation. Rows are counted, not distinct metric names. Any scan
// error, context error, close error or count discrepancy makes the
// evidence unusable (exit 2). The sealed directory is assumed
// immutable during the invocation; this reconciliation does not
// verify content hashes or provenance (documented in README).
func reconcileCounts(ctx context.Context, dir string, rep *reportEvidence) (map[string]int64, error) {
	run, err := dtelsql.OpenRun(dir)
	if err != nil {
		return nil, err
	}
	counts := make(map[string]int64, len(reportSignals))
	for _, signal := range reportSignals {
		n, err := run.CountSignal(ctx, signal)
		if err != nil {
			return nil, fmt.Errorf("scanning signal %q for count reconciliation: %w", signal, err)
		}
		counts[signal] = n
	}
	want := map[string]int64{"log": rep.logs, "span": rep.spans, "metric": rep.metrics}
	for _, signal := range reportSignals {
		if counts[signal] != want[signal] {
			return nil, fmt.Errorf("count mismatch for signal %q: report.json says %d but the sealed capture contains %d rows", signal, want[signal], counts[signal])
		}
	}
	return counts, nil
}

// validateReport reads and validates RUN/report.json (doc/02 sec b,
// dtel report.go): version must be the number 1; the required fields
// must be present with the right types; the four counts must be
// present, integer and nonnegative (an ABSENT count is an error,
// never zero); capture must be "complete"; rejected_requests must be
// 0; and there must be no interruption or failed hook/supervision.
// exit_code must be present and null or an integer; it is preserved
// as written and never interpreted. The report's directory field is
// type-checked only: the caller-supplied RUN directory is the one
// used, because a copied fixture can retain the old absolute
// directory in its report (doc/15).
func validateReport(dir string) (*reportEvidence, error) {
	path := filepath.Join(dir, "report.json")
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading report.json: %w", err)
	}
	// Card 34 (R2): the raw report must be valid UTF-8 BEFORE JSON
	// decoding - encoding/json silently replaces invalid bytes inside
	// strings with U+FFFD, which would launder a malformed report into
	// a valid-looking one.
	if !utf8.Valid(b) {
		return nil, fmt.Errorf("parsing report.json: report.json is not valid UTF-8 (JSON decoding would silently replace bad bytes with U+FFFD)")
	}
	// Review 3 R4 (ISSUE 27): reject noncanonical case variants of
	// recognized control fields BEFORE map decoding. The reference
	// dtel report unmarshals into a tagged struct whose fields
	// encoding/json matches CASE-INSENSITIVELY, so "Capture" alongside
	// "capture" (or "HOOK_FAILED" for "hook_failed") can make dtel and
	// this exact-name map lookup disagree about the capture state and
	// the failure flags. The check is purely additive, like the
	// duplicate guard below.
	if err := checkReportKeySpellings(b); err != nil {
		return nil, fmt.Errorf("parsing report.json: %w", err)
	}
	// Card 34 (R2): reject ambiguous duplicate control keys BEFORE map
	// decoding - a duplicate "capture" or "rejected_requests" (or any
	// other key) with different values silently won on the last value
	// when decoding into a map. The check is purely additive: anything
	// it does not specifically reject is left to the decode below,
	// which keeps its pinned error messages.
	if err := checkDuplicateKeys(b); err != nil {
		return nil, fmt.Errorf("parsing report.json: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("parsing report.json: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return nil, fmt.Errorf("parsing report.json: multiple JSON values in one file")
		}
		return nil, fmt.Errorf("parsing report.json: trailing data: %w", err)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("parsing report.json: expected a JSON object, got %s", jsonTypeName(v))
	}

	ver, err := requireField(obj, "version")
	if err != nil {
		return nil, err
	}
	if n, ok := ver.(json.Number); !ok || n.String() != "1" {
		return nil, fmt.Errorf("report.json: field %q must be the number 1", "version")
	}
	id, err := requireString(obj, "id")
	if err != nil {
		return nil, err
	}
	// Card 34 (R2): dtel rejects an empty report id ("invalid report",
	// dtel report.go); requireString alone accepted "".
	if id == "" {
		return nil, fmt.Errorf("report.json: field %q must be a nonempty string (dtel rejects an empty id as an invalid report)", "id")
	}
	if _, err := requireString(obj, "directory"); err != nil {
		return nil, err
	}
	for _, name := range []string{"started", "finished"} {
		s, err := requireString(obj, name)
		if err != nil {
			return nil, err
		}
		if _, err := time.Parse(time.RFC3339Nano, s); err != nil {
			return nil, fmt.Errorf("report.json: field %q is not an RFC3339Nano timestamp", name)
		}
	}
	dur, err := requireField(obj, "duration_ms")
	if err != nil {
		return nil, err
	}
	if _, err := jsonInt(dur); err != nil {
		return nil, fmt.Errorf("report.json: field %q must be an integer number (%v)", "duration_ms", err)
	}
	// exit_code: required, null or an integer number. Preserved
	// as-is; a null exit_code (a dtel write import) and a nonzero
	// one (a failed command with intact evidence) are both usable
	// evidence and neither decides the assertion.
	exitRaw, err := requireField(obj, "exit_code")
	if err != nil {
		return nil, err
	}
	var exitCode any
	if exitRaw != nil {
		if _, err := jsonInt(exitRaw); err != nil {
			return nil, fmt.Errorf("report.json: field %q must be null or an integer number (%v)", "exit_code", err)
		}
		exitCode = exitRaw
	}
	capture, err := requireString(obj, "capture")
	if err != nil {
		return nil, err
	}
	if capture != "complete" {
		return nil, fmt.Errorf("report.json: capture is %q, expected %q (an incomplete capture is unusable evidence)", capture, "complete")
	}
	logs, err := requireCount(obj, "logs")
	if err != nil {
		return nil, err
	}
	spans, err := requireCount(obj, "spans")
	if err != nil {
		return nil, err
	}
	metrics, err := requireCount(obj, "metrics")
	if err != nil {
		return nil, err
	}
	rejected, err := requireCount(obj, "rejected_requests")
	if err != nil {
		return nil, err
	}
	if rejected != 0 {
		return nil, fmt.Errorf("report.json: rejected_requests is %d, expected 0 (rejected exports make the capture unusable evidence)", rejected)
	}
	// Absence of interruption or failed hook/supervision. Optional
	// fields that are absent or explicitly null read as absent (dtel
	// omits them entirely; a hand-written null carries no failure).
	if raw, ok := obj["interrupted_by"]; ok && raw != nil {
		return nil, fmt.Errorf("report.json: field %q is present (the run was interrupted; unusable evidence)", "interrupted_by")
	}
	for _, name := range []string{"hook_failed", "supervision_failed"} {
		raw, ok := obj[name]
		if !ok || raw == nil {
			continue
		}
		failed, ok := raw.(bool)
		if !ok {
			return nil, fmt.Errorf("report.json: field %q must be a boolean, got %s", name, jsonTypeName(raw))
		}
		if failed {
			return nil, fmt.Errorf("report.json: field %q is true (unusable evidence)", name)
		}
	}
	// Optional string fields are type-checked when present.
	for _, name := range []string{"parent_id", "otlp_sha256"} {
		if raw, ok := obj[name]; ok && raw != nil {
			if _, ok := raw.(string); !ok {
				return nil, fmt.Errorf("report.json: field %q must be a string, got %s", name, jsonTypeName(raw))
			}
		}
	}
	return &reportEvidence{logs: logs, spans: spans, metrics: metrics, exitCode: exitCode}, nil
}

// reportControlFields lists the report.json control fields the
// reference dtel report recognizes: the JSON tags of the report struct
// in dtel report.go:17-34, which encoding/json matches
// CASE-INSENSITIVELY when unmarshaling. The set is exactly the fields
// validateReport itself looks up - the required fields, the optional
// failure flags and the optional string fields. Review 3 R4 (ISSUE 27):
// a noncanonical case variant of any of these ("Capture", "CAPTURE",
// "Hook_Failed", "HOOK_FAILED", ...) is ambiguous under dtel's
// case-insensitive struct matching - dtel report can read a different
// value than the exact-name map lookup below - so the spelling is
// rejected before map decoding. Unrelated extension keys (unknown
// names in any case) are NOT rejected.
var reportControlFields = []string{
	"version",
	"id",
	"directory",
	"started",
	"finished",
	"duration_ms",
	"exit_code",
	"capture",
	"logs",
	"spans",
	"metrics",
	"rejected_requests",
	"interrupted_by",
	"hook_failed",
	"supervision_failed",
	"parent_id",
	"otlp_sha256",
}

// canonicalReportField returns the recognized control field that key
// case-insensitively names, and whether key is a NONCANONICAL spelling
// of it (different bytes than the canonical name). Unknown keys return
// false.
func canonicalReportField(key string) (canonical string, noncanonical bool) {
	for _, name := range reportControlFields {
		if key == name {
			return name, false
		}
		if strings.EqualFold(key, name) {
			return name, true
		}
	}
	return "", false
}

// checkReportKeySpellings rejects a top-level report.json key that is
// a noncanonical case variant of a recognized control field (review 3
// R4, ISSUE 27), in either ordering relative to the canonical key and
// whether or not the canonical key is also present. The reference dtel
// report matches struct fields case-insensitively, so the two
// spellings can read different values while the map decoding below
// keeps them apart; rejecting the ambiguous spelling makes the CLI
// refuse evidence dtel would interpret differently. The check is
// purely additive: anything it does not specifically reject -
// malformed JSON, a non-object top level, unknown extension keys in
// any case - returns nil and is left to the ordinary decode and
// validation below with their pinned messages.
func checkReportKeySpellings(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil // malformed: the ordinary decode reports it
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil // not an object: the ordinary decode reports it
	}
	for dec.More() {
		ktok, err := dec.Token()
		if err != nil {
			return nil
		}
		key, ok := ktok.(string)
		if !ok {
			return nil
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil
		}
		if canonical, noncanonical := canonicalReportField(key); noncanonical {
			return fmt.Errorf("key %q is a noncanonical case variant of the recognized report field %q (dtel report matches struct fields case-insensitively, so the two spellings can read different values; use the canonical name or an unrelated extension key)", key, canonical)
		}
	}
	return nil
}

// checkDuplicateKeys rejects a top-level JSON object key that appears
// twice with DIFFERENT values (card 34, R2): map decoding is
// last-value-wins, so a duplicate "capture":"incomplete",
// "capture":"complete" or "rejected_requests":1,"rejected_requests":0
// silently authorized whichever value came last. A duplicate with the
// same value is unambiguous and stays legal. The check is purely
// additive: any input it does not specifically reject - malformed
// JSON, a non-object top level, trailing data - returns nil and is
// reported by the ordinary decode in validateReport with its pinned
// messages.
func checkDuplicateKeys(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil // malformed: the ordinary decode reports it
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil // not an object: the ordinary decode reports it
	}
	seen := make(map[string]any)
	for dec.More() {
		ktok, err := dec.Token()
		if err != nil {
			return nil
		}
		key, ok := ktok.(string)
		if !ok {
			return nil
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil
		}
		var v any
		d2 := json.NewDecoder(bytes.NewReader(raw))
		d2.UseNumber()
		if err := d2.Decode(&v); err != nil {
			return nil
		}
		if prev, ok := seen[key]; ok {
			if !reflect.DeepEqual(prev, v) {
				return fmt.Errorf("duplicate key %q with different values (ambiguous under last-value-wins map decoding; control keys such as \"capture\" and \"rejected_requests\" must appear at most once)", key)
			}
			continue
		}
		seen[key] = v
	}
	return nil
}

// requireField returns a required report field or an error naming the
// missing field.
func requireField(obj map[string]any, name string) (any, error) {
	v, ok := obj[name]
	if !ok {
		return nil, fmt.Errorf("report.json: required field %q is missing", name)
	}
	return v, nil
}

// requireString reads a required string field.
func requireString(obj map[string]any, name string) (string, error) {
	v, err := requireField(obj, name)
	if err != nil {
		return "", err
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("report.json: field %q must be a string, got %s", name, jsonTypeName(v))
	}
	return s, nil
}

// requireCount reads a required count field: present, an integer
// number and nonnegative. An absent count is an error, never zero
// (doc/15: "Do not interpret an absent count as zero").
func requireCount(obj map[string]any, name string) (int64, error) {
	v, err := requireField(obj, name)
	if err != nil {
		return 0, err
	}
	n, err := jsonInt(v)
	if err != nil {
		return 0, fmt.Errorf("report.json: field %q must be an integer number (%v)", name, err)
	}
	if n < 0 {
		return 0, fmt.Errorf("report.json: field %q must be nonnegative, got %d", name, n)
	}
	return n, nil
}

// jsonInt parses a decoded JSON number as a canonical decimal int64.
func jsonInt(v any) (int64, error) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, fmt.Errorf("got %s, expected a number", jsonTypeName(v))
	}
	i, err := strconv.ParseInt(n.String(), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("number %s is not a decimal int64", n.String())
	}
	return i, nil
}

// jsonTypeName names a decoded JSON value for error messages.
func jsonTypeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "a boolean"
	case json.Number:
		return "a number"
	case string:
		return "a string"
	case []any:
		return "an array"
	case map[string]any:
		return "an object"
	default:
		return "a value"
	}
}
