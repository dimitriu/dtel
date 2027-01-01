package dtelsql

// Card 33 (chain step 6): CI parity port (doc/17-ci-examples-proposal.md).
//
// These tests prove the ported PetClinic and OpenObserve checks on the
// two sealed excerpt fixtures (testdata/sealed-petclinic-registration,
// testdata/sealed-openobserve-outage, imported from the read-only dtel
// reference /home/vlad/src/dtel/examples/... with the dtel binary; see
// testdata/README.md for the exact commands). Every expected value was
// derived from the ACTUAL fixture data with the independent jq oracles
// in testdata/ci-parity/oracle/ over the ORIGINAL ndjson files and then
// pinned here; the live oracle comparisons re-derive them when jq and
// the sibling checkout are available (they skip otherwise, like the
// card 16/20/30 oracle tests).
//
// Layout under testdata/ci-parity/:
//   sql/petclinic/     failed-pet-write.sql, failed-pet-write-naive-or.sql,
//                      registration-parent.sql
//   sql/openobserve/   error-log-links.sql, reporting-to-audit.sql,
//                      cross-service-edge.sql, outage-server-status.sql
//   oracle/            independent oracles, the shared jq library
//                      (ci-helpers.jq + shared-lib-check.jq) and the
//                      two-hop harness (two-hop.jq)
//
// Results, measurements, the parity table and the negative-control
// outcomes are recorded in doc/19-ci-parity-results.md; issues in
// doc/18-implementation-issues.md (ISSUE 13+).

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// portFixtureDir returns the absolute path of a testdata fixture.
func portFixtureDir(t *testing.T, name string) string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("fixture %s: %v", name, err)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("fixture %s: %v", name, err)
	}
	return abs
}

// portReadSQL reads one ported SQL file relative to testdata/ci-parity/sql.
func portReadSQL(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "ci-parity", "sql", rel))
	if err != nil {
		t.Fatalf("read SQL %s: %v", rel, err)
	}
	return string(b)
}

// portStrict reports whether the parity job runs in STRICT mode
// (DTEL_SQL_PARITY_STRICT=1, card 37 / review ISSUE 18b): the parity
// job explicitly requires jq, zstd and dtel, so a missing tool FAILS
// the test instead of skipping - a green strict run proves ZERO
// skipped comparisons (including the zstd branch that used to only
// t.Log). Ordinary `go test ./...` without the variable keeps the
// skip behavior, so the plain Go checks stay usable without external
// tools. The optional upstream refresh (DTEL_SQL_UPSTREAM_ROOT) is
// separate and still skips when unset - it is not a parity
// comparison.
func portStrict() bool {
	return os.Getenv("DTEL_SQL_PARITY_STRICT") == "1"
}

// portRequireJQ finds jq or skips (fails in strict mode).
func portRequireJQ(t *testing.T) string {
	t.Helper()
	jq, err := exec.LookPath("jq")
	if err != nil {
		if portStrict() {
			t.Fatalf("jq unavailable but DTEL_SQL_PARITY_STRICT=1: the parity job requires jq (zero skipped comparisons)")
		}
		t.Skip("jq unavailable; skipping the live oracle comparison")
	}
	return jq
}

// portRequireZstd finds zstd or skips (fails in strict mode).
func portRequireZstd(t *testing.T) string {
	t.Helper()
	zstd, err := exec.LookPath("zstd")
	if err != nil {
		if portStrict() {
			t.Fatalf("zstd unavailable but DTEL_SQL_PARITY_STRICT=1: the parity job requires zstd (zero skipped comparisons)")
		}
		t.Skip("zstd unavailable; skipping the byte-identity comparison")
	}
	return zstd
}

// portRequireDtel finds the dtel binary or skips (fails in strict
// mode). DTEL_BIN overrides the path; the default locations are tried
// next. The binary is a TOOL requirement of the parity job - unlike
// the sibling source checkout, which is never needed (the original
// excerpts are committed under testdata/fixture-src/ci-parity/).
func portRequireDtel(t *testing.T) string {
	t.Helper()
	dtel := os.Getenv("DTEL_BIN")
	if dtel == "" {
		dtel, _ = exec.LookPath("dtel")
	}
	if dtel == "" {
		if portStrict() {
			t.Fatalf("dtel binary unavailable but DTEL_SQL_PARITY_STRICT=1: the parity job requires dtel for the re-import controls (set DTEL_BIN)")
		}
		t.Skip("dtel binary unavailable (set DTEL_BIN to override the path)")
	}
	return dtel
}

// portOriginalExcerpt returns the path of the COMMITTED original
// ndjson excerpt (card 37, review ISSUE 18b: the originals live under
// testdata/fixture-src/ci-parity/ with their SHA-256 digests pinned in
// PROVENANCE.md, so the oracles and controls run from this repository
// alone). A missing committed input FAILS - it never skips.
func portOriginalExcerpt(t *testing.T, rel string) string {
	t.Helper()
	p := filepath.Join("testdata", "fixture-src", "ci-parity", rel)
	abs, err := filepath.Abs(p)
	if err != nil {
		t.Fatalf("excerpt %s: %v", rel, err)
	}
	if _, err := os.Stat(abs); err != nil {
		t.Fatalf("committed excerpt %s is missing (a missing committed input must fail, not skip): %v", rel, err)
	}
	return abs
}

// portUpstreamExcerpt returns the path of the same excerpt in an
// upstream checkout, for the OPTIONAL refresh comparison only. The
// root comes from DTEL_SQL_UPSTREAM_ROOT (explicit source root); the
// caller only runs the refresh subtest when the variable is set, so
// the parity job never reads a sibling checkout implicitly and the
// plain gate command shows zero skips by name.
func portUpstreamExcerpt(t *testing.T, rel string) string {
	t.Helper()
	root := os.Getenv("DTEL_SQL_UPSTREAM_ROOT")
	if root == "" {
		t.Fatalf("portUpstreamExcerpt called without DTEL_SQL_UPSTREAM_ROOT")
	}
	p := filepath.Join(root, "examples", rel)
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("DTEL_SQL_UPSTREAM_ROOT=%s: excerpt %s: %v", root, rel, err)
	}
	return p
}

// portRunJQ runs jq with the given args and decodes the single JSON
// output value with UseNumber (no digit loss).
func portRunJQ(t *testing.T, jq string, args ...string) any {
	t.Helper()
	cmd := exec.Command(jq, args...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		t.Fatalf("jq %v: %v\n%s", args, err, errBuf.String())
	}
	d := json.NewDecoder(&out)
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		t.Fatalf("jq output decode: %v\n%s", err, out.String())
	}
	return v
}

// portOracle runs an independent oracle script over a ndjson file (the
// original excerpt, or a private mutated copy).
func portOracleFile(t *testing.T, script, ndjsonPath string) map[string]any {
	t.Helper()
	jq := portRequireJQ(t)
	v := portRunJQ(t, jq, "-s", "-f",
		filepath.Join("testdata", "ci-parity", "oracle", script), ndjsonPath)
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("oracle %s: output is %T, want object", script, v)
	}
	return m
}

// portOracle runs an independent oracle over the ORIGINAL excerpt.
func portOracle(t *testing.T, script, excerptRel string) map[string]any {
	t.Helper()
	return portOracleFile(t, script, portOriginalExcerpt(t, excerptRel))
}

// portSharedLibFile runs the shared jq-library comparison over a ndjson
// file.
func portSharedLibFile(t *testing.T, ndjsonPath string) map[string]any {
	t.Helper()
	jq := portRequireJQ(t)
	oracleDir, err := filepath.Abs(filepath.Join("testdata", "ci-parity", "oracle"))
	if err != nil {
		t.Fatalf("oracle dir: %v", err)
	}
	v := portRunJQ(t, jq, "-L", oracleDir, "-s", "-f",
		filepath.Join(oracleDir, "shared-lib-check.jq"), ndjsonPath)
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("shared-lib: output is %T, want object", v)
	}
	return m
}

// portSharedLib runs the shared jq-library comparison over an excerpt.
func portSharedLib(t *testing.T, excerptRel string) map[string]any {
	t.Helper()
	return portSharedLibFile(t, portOriginalExcerpt(t, excerptRel))
}

// portCell is a TYPED normalized comparison cell (card 37, review
// ISSUE 18b). The old comparison mapped absent oracle keys to nil and
// compared fmt.Sprint values, so missing and null collapsed, as did
// nil and the text "<nil>". Cells now carry a kind tag - null, bool,
// or scalar - and scalar values keep the doc/15 decimal-text
// normalization shared by int64, json.Number, float64 and string
// (integers above 2^53 keep every digit; nothing passes through
// floating point except genuine DOUBLE values).
type portCell struct {
	kind byte   // 'n' null, 'b' bool, 's' scalar
	text string // canonical value for 'b' and 's'
}

// portCellOf normalizes one driver or oracle value into a typed cell.
func portCellOf(v any) portCell {
	switch x := v.(type) {
	case nil:
		return portCell{kind: 'n'}
	case bool:
		if x {
			return portCell{kind: 'b', text: "true"}
		}
		return portCell{kind: 'b', text: "false"}
	case int64:
		return portCell{kind: 's', text: strconv.FormatInt(x, 10)}
	case json.Number:
		return portCell{kind: 's', text: portNumberText(x)}
	case float64:
		return portCell{kind: 's', text: strconv.FormatFloat(x, 'g', -1, 64)}
	case string:
		return portCell{kind: 's', text: x}
	default:
		return portCell{kind: 's', text: fmt.Sprintf("%T:%v", v, v)}
	}
}

// portNumberText canonicalizes a json.Number without digit loss:
// integral spellings keep every digit; non-integral spellings go
// through float64 with the same 'g' format the driver's DOUBLE
// normalization uses, so 1e3 and 1000 compare equal.
func portNumberText(n json.Number) string {
	s := n.String()
	if !strings.ContainsAny(s, ".eE") {
		return s
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return strconv.FormatFloat(f, 'g', -1, 64)
	}
	return s
}

// portNorm cell-normalizes driver and oracle values for display in
// failure messages (the comparison itself uses portCellOf).
func portNorm(v any) any {
	c := portCellOf(v)
	if c.kind == 'n' {
		return nil
	}
	return c.text
}

// portNormRows normalizes a whole row set.
func portNormRows(rows [][]any) [][]any {
	out := make([][]any, len(rows))
	for i, r := range rows {
		out[i] = make([]any, len(r))
		for j, c := range r {
			out[i][j] = portNorm(c)
		}
	}
	return out
}

// portNormJQRows converts an oracle array of objects into normalized
// rows using the given key order. Card 37 (review ISSUE 18b): every
// key must be PRESENT - an absent key is a harness bug, not a null
// (the old obj[k] lookup collapsed absent keys into nil).
func portNormJQRows(t *testing.T, arr any, keys ...string) [][]any {
	t.Helper()
	list, ok := arr.([]any)
	if !ok {
		t.Fatalf("oracle field is %T, want array", arr)
	}
	out := make([][]any, 0, len(list))
	for _, item := range list {
		obj, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("oracle row is %T, want object", item)
		}
		row := make([]any, len(keys))
		for i, k := range keys {
			v, present := obj[k]
			if !present {
				t.Fatalf("oracle row is missing key %q (absent keys must not collapse into null): %v", k, item)
			}
			row[i] = v
		}
		out = append(out, row)
	}
	return out
}

// rowsEqual compares row sets exactly (order and multiplicity
// included; no sorting unless ORDER BY is in the query) using TYPED
// cells: null never equals the text "<nil>", bool never equals text,
// and scalar values compare by their canonical decimal text (card 37,
// review ISSUE 18b).
func rowsEqual(a, b [][]any) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if len(a[i]) != len(b[i]) {
			return false
		}
		for j := range a[i] {
			if portCellOf(a[i][j]) != portCellOf(b[i][j]) {
				return false
			}
		}
	}
	return true
}

// stringsToAny converts a string slice to []any for row comparisons.
func stringsToAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// portQueryMetadata runs q once and returns its column labels and
// database type names - metadata is checked SEPARATELY from the cell
// comparison (card 37, review ISSUE 18b).
func portQueryMetadata(t *testing.T, db *sql.DB, q string, args ...any) (cols, types []string) {
	t.Helper()
	r, err := db.Query(q, args...)
	if err != nil {
		t.Fatalf("Query(%q): %v", q, err)
	}
	defer r.Close()
	cols, err = r.Columns()
	if err != nil {
		t.Fatalf("Columns(%q): %v", q, err)
	}
	cts, err := r.ColumnTypes()
	if err != nil {
		t.Fatalf("ColumnTypes(%q): %v", q, err)
	}
	types = make([]string, len(cts))
	for i, c := range cts {
		types[i] = c.DatabaseTypeName()
	}
	return cols, types
}

// portQueryBoth runs q on both the direct (QueryerContext fast path)
// and the prepared path and requires identical results.
func portQueryBoth(t *testing.T, db *sql.DB, q string, args ...any) [][]any {
	t.Helper()
	direct := attrQueryOnce(t, db, q, args...)
	st, err := db.Prepare(q)
	if err != nil {
		t.Fatalf("Prepare(%q): %v", q, err)
	}
	defer st.Close()
	r, err := st.Query(args...)
	if err != nil {
		t.Fatalf("stmt.Query(%q): %v", q, err)
	}
	_, prepared, err := attrCollect(r)
	if err != nil {
		t.Fatalf("collect prepared %q: %v", q, err)
	}
	if !rowsEqual(portNormRows(direct), portNormRows(prepared)) {
		t.Fatalf("direct %v vs prepared %v differ for %q", direct, prepared, q)
	}
	return direct
}

// portMutateExcerpt reads the original excerpt, applies mutate to each
// decoded row (return false to drop the row), writes the result to a
// temp file and re-imports it with dtel write into a fresh sealed run.
// It returns the new run directory and the mutated ndjson path. The
// committed fixtures are never touched: every control runs on a
// private copy (doc/17 "Add negative controls on private copies
// re-imported with dtel write").
func portMutateExcerpt(t *testing.T, excerptRel string,
	mutate func(row map[string]any) bool) (runDir, mutatedPath string) {
	t.Helper()
	dtel := portRequireDtel(t)
	src := portOriginalExcerpt(t, excerptRel)
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read excerpt: %v", err)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		d := json.NewDecoder(bytes.NewReader(line))
		d.UseNumber()
		var v any
		if err := d.Decode(&v); err != nil {
			t.Fatalf("decode excerpt line: %v", err)
		}
		row := v.(map[string]any)
		if !mutate(row) {
			continue
		}
		if err := enc.Encode(row); err != nil {
			t.Fatalf("encode mutated row: %v", err)
		}
	}
	tmp := filepath.Join(t.TempDir(), "mutated.ndjson")
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write mutated excerpt: %v", err)
	}
	return attrImportNDJSON(t, dtel, tmp), tmp
}

// portSetAttr sets one attribute on a decoded row's attr object.
func portSetAttr(row map[string]any, key string, val any) {
	attr, ok := row["attr"].(map[string]any)
	if !ok {
		attr = map[string]any{}
		row["attr"] = attr
	}
	attr[key] = val
}

// portDupLines returns a copy of the excerpt ndjson with every line
// matching match duplicated (used by the replay and duplicate-key
// controls), written to a temp file.
func portDupLines(t *testing.T, excerptRel string, match func(line []byte) bool) string {
	t.Helper()
	src := portOriginalExcerpt(t, excerptRel)
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read excerpt: %v", err)
	}
	var buf bytes.Buffer
	for _, line := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		buf.Write(line)
		buf.WriteByte('\n')
		if match(line) {
			buf.Write(line)
			buf.WriteByte('\n')
		}
	}
	tmp := filepath.Join(t.TempDir(), "duplicated.ndjson")
	if err := os.WriteFile(tmp, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write duplicated excerpt: %v", err)
	}
	return tmp
}

const (
	portPCExcerpt = "petclinic/registration.ndjson"
	portOOExcerpt = "openobserve/outage.ndjson"

	portPCTrace     = "f54f19233995d79255fc46486dd6451e"
	portPCWriteSpan = "6e4b73f0670e31c7"
	portPCRepoSpan  = "7c6e6252280db161"
	portPCServer    = "52189747f3f223c2"

	portOOHealthy = "9b2412039cb74fc062bda1c52504959f"
	portOOOutage  = "a8d4ef0127ffd8228c3b90bb2a2a63a9"
)

// ---------------------------------------------------------------------------
// fixture provenance and the proposal's excerpt table
// ---------------------------------------------------------------------------

// TestPort33FixtureProvenance verifies the two sealed excerpt fixtures
// against the proposal's excerpt table and against the independent
// oracles over the ORIGINAL files, and that the imported rows are byte
// identical to the originals (the import path adds nothing).
func TestPort33FixtureProvenance(t *testing.T) {
	cases := []struct {
		fixture     string
		excerpt     string
		oracle      string
		wantSHA     string
		wantLogs    int64
		wantSpans   int64
		wantMetrics int64
	}{
		{"sealed-petclinic-registration", portPCExcerpt, "petclinic-registration-oracle.jq",
			"506e7277ff4472aca4ba96957ab1a640d38a86041970d740fb3de2f3b9f423f7", 0, 34, 0},
		{"sealed-openobserve-outage", portOOExcerpt, "openobserve-outage-oracle.jq",
			"5ee9b2ad21ad119a0603779adcc90f611f18b1dc5989eb64889a35e9d2c2e4b8", 9, 14, 3},
	}
	for _, c := range cases {
		t.Run(c.fixture, func(t *testing.T) {
			dir := portFixtureDir(t, c.fixture)
			// The sealed run's own report (the original dtel write
			// report, exit_code null preserved, never interpreted).
			rb, err := os.ReadFile(filepath.Join(dir, "report.json"))
			if err != nil {
				t.Fatalf("report.json: %v", err)
			}
			d := json.NewDecoder(bytes.NewReader(rb))
			d.UseNumber()
			var rep map[string]any
			if err := d.Decode(&rep); err != nil {
				t.Fatalf("decode report: %v", err)
			}
			if rep["capture"] != "complete" {
				t.Errorf("capture = %v, want complete", rep["capture"])
			}
			// Card 37 (review ISSUE 18b): check the PRESENCE of
			// exit_code before asserting its null value - the old
			// rep["exit_code"] != nil passed when the key was absent.
			exitRaw, present := rep["exit_code"]
			if !present {
				t.Errorf("report.json: exit_code key is absent (presence must be checked before asserting its null value)")
			} else if exitRaw != nil {
				t.Errorf("exit_code = %v, want null (dtel write import)", exitRaw)
			}
			for signal, want := range map[string]int64{
				"logs": c.wantLogs, "spans": c.wantSpans, "metrics": c.wantMetrics,
			} {
				got, ok := rep[signal].(json.Number)
				if !ok {
					t.Fatalf("report %s = %T", signal, rep[signal])
				}
				n, err := got.Int64()
				if err != nil || n != want {
					t.Errorf("report %s = %s, want %d", signal, got, want)
				}
			}
			// The driver sees the same counts through SQL.
			db := attrOpenDB(t, dir)
			for table, want := range map[string]int64{
				"logs": c.wantLogs, "spans": c.wantSpans, "metrics": c.wantMetrics,
			} {
				rows := attrQueryOnce(t, db, "SELECT COUNT(*) FROM "+table)
				if len(rows) != 1 || rows[0][0] != want {
					t.Errorf("COUNT(*) FROM %s = %v, want %d", table, rows, want)
				}
			}
			// Card 37 (review ISSUE 18b): the COMMITTED original's
			// SHA-256 must match the pinned digest (verified against
			// the actual upstream bytes 2026-12-29; both match the
			// review's values). A missing or changed committed input
			// FAILS here - it never skips.
			src := portOriginalExcerpt(t, c.excerpt)
			data, err := os.ReadFile(src)
			if err != nil {
				t.Fatalf("read committed excerpt: %v", err)
			}
			sum := sha256.Sum256(data)
			if got := hex.EncodeToString(sum[:]); got != c.wantSHA {
				t.Errorf("committed excerpt %s SHA-256 = %s, want %s (provenance pin)", c.excerpt, got, c.wantSHA)
			}

			// The optional comparisons live in SUBTESTS so a skip
			// (ordinary runs without the tools) never masks the SQL
			// count assertions above; in strict mode a missing tool
			// fails instead (zero skipped comparisons).
			t.Run("zstd-byte-identity", func(t *testing.T) {
				// Byte identity of the imported rows vs the committed
				// originals, per signal (zstd -dc).
				zstd := portRequireZstd(t)
				bySignal := map[string][]byte{}
				for _, line := range bytes.Split(data, []byte("\n")) {
					if len(bytes.TrimSpace(line)) == 0 {
						continue
					}
					d := json.NewDecoder(bytes.NewReader(line))
					d.UseNumber()
					var v any
					if err := d.Decode(&v); err != nil {
						t.Fatalf("decode: %v", err)
					}
					sig := v.(map[string]any)["signal"].(string)
					bySignal[sig] = append(bySignal[sig], line...)
					bySignal[sig] = append(bySignal[sig], '\n')
				}
				for sig, file := range map[string]string{
					"log": "logs.ndjson.zst", "span": "spans.ndjson.zst", "metric": "metrics.ndjson.zst",
				} {
					want := bySignal[sig]
					f := filepath.Join(dir, file)
					if len(want) == 0 {
						if _, err := os.Stat(f); !os.IsNotExist(err) {
							t.Errorf("%s exists but the excerpt has no %s rows", file, sig)
						}
						continue
					}
					cmd := exec.Command(zstd, "-dc", f)
					got, err := cmd.Output()
					if err != nil {
						t.Fatalf("zstd -dc %s: %v", f, err)
					}
					if !bytes.Equal(got, want) {
						t.Errorf("%s decompressed differs from the original %s rows", file, sig)
					}
				}
			})
			t.Run("oracle-counts", func(t *testing.T) {
				// The proposal's excerpt table against the REAL
				// committed files, via the independent oracle.
				or := portOracle(t, c.oracle, c.excerpt)
				counts := or["counts"].(map[string]any)
				for signal, want := range map[string]int64{
					"logs": c.wantLogs, "spans": c.wantSpans, "metrics": c.wantMetrics,
				} {
					n, err := counts[signal].(json.Number).Int64()
					if err != nil || n != want {
						t.Errorf("oracle counts.%s = %v, want %d (proposal excerpt table)", signal, counts[signal], want)
					}
				}
			})
			// Card 37 (review ISSUE 18b): the optional upstream
			// refresh, kept SEPARATE with an explicit source root
			// (DTEL_SQL_UPSTREAM_ROOT). It compares the committed
			// copy against the upstream checkout byte for byte; it
			// is not a parity comparison and only RUNS when the root
			// is set - the parity job never needs a sibling checkout
			// and the plain gate command shows zero skips by name.
			if os.Getenv("DTEL_SQL_UPSTREAM_ROOT") != "" {
				t.Run("optional-upstream-refresh", func(t *testing.T) {
					up := portUpstreamExcerpt(t, c.excerpt)
					upData, err := os.ReadFile(up)
					if err != nil {
						t.Fatalf("read upstream excerpt: %v", err)
					}
					if !bytes.Equal(upData, data) {
						t.Errorf("committed excerpt %s differs from the upstream checkout at DTEL_SQL_UPSTREAM_ROOT (refresh the committed copy deliberately)", c.excerpt)
					}
				})
			}
		})
	}
}

// TestPort33NoOupsTraffic pins, from the data, the proposal's statement
// that the registration excerpt contains no /oups traffic and cannot
// stand in for the /oups gate (doc/18 ISSUE 14).
func TestPort33NoOupsTraffic(t *testing.T) {
	db := attrOpenDB(t, portFixtureDir(t, "sealed-petclinic-registration"))
	rows := attrQueryOnce(t, db, "SELECT COUNT(*) FROM spans WHERE kind = 'SERVER' AND attr('http.route') = '/oups'")
	if len(rows) != 1 || rows[0][0] != int64(0) {
		t.Errorf("oups server spans = %v, want 0", rows)
	}
	t.Run("oracle-routes", func(t *testing.T) {
		or := portOracle(t, "petclinic-registration-oracle.jq", portPCExcerpt)
		for _, r := range or["server_routes"].([]any) {
			if r == "/oups" {
				t.Fatalf("excerpt unexpectedly contains /oups traffic")
			}
		}
	})
}

// ---------------------------------------------------------------------------
// PetClinic ports
// ---------------------------------------------------------------------------

// TestPort33PetClinicFailedWrite ports doc/17's failed-pet-write.sql:
// exactly one row on the excerpt, duration 98507530 ns, on both the
// direct and prepared paths, compared against the independent oracle
// and the shared jq library.
func TestPort33PetClinicFailedWrite(t *testing.T) {
	dir := portFixtureDir(t, "sealed-petclinic-registration")
	db := attrOpenDB(t, dir)
	q := portReadSQL(t, "petclinic/failed-pet-write.sql")
	rows := portQueryBoth(t, db, q)
	want := [][]any{{
		portPCTrace, portPCWriteSpan, portPCRepoSpan, "98507530",
	}}
	if got := portNormRows(rows); !rowsEqual(got, want) {
		t.Errorf("failed-pet-write rows = %v, want %v", got, want)
	}
	// The optional oracle legs live in subtests so a skip never masks
	// the SQL assertions above (card 37, review ISSUE 18b).
	t.Run("independent-oracle", func(t *testing.T) {
		or := portOracle(t, "petclinic-registration-oracle.jq", portPCExcerpt)
		if got := portNormJQRows(t, or["failed_writes"], "trace_id", "span_id", "parent_id", "duration_ns"); !rowsEqual(got, want) {
			t.Errorf("independent oracle failed_writes = %v, want %v", got, want)
		}
	})
	t.Run("shared-library", func(t *testing.T) {
		lib := portSharedLib(t, portPCExcerpt)
		if got := portNormJQRows(t, lib["failed_writes"], "trace_id", "span_id", "parent_id", "duration_ns"); !rowsEqual(got, want) {
			t.Errorf("shared-library failed_writes = %v, want %v", got, want)
		}
	})
}

// TestPort33PetClinicConflictingKeys is doc/17's "Test conflicting
// keys": a span carrying BOTH the new key (non-matching value) and the
// legacy key (matching value) must NOT match the controlled fallback,
// while the unconditional-OR variant does. Each mutation runs on a
// private copy re-imported with dtel write.
func TestPort33PetClinicConflictingKeys(t *testing.T) {
	controlled := portReadSQL(t, "petclinic/failed-pet-write.sql")
	naive := portReadSQL(t, "petclinic/failed-pet-write-naive-or.sql")

	// On the intact fixture both variants agree (one row): the
	// difference only shows with conflicting keys.
	db := attrOpenDB(t, portFixtureDir(t, "sealed-petclinic-registration"))
	if rows := portQueryBoth(t, db, controlled); len(rows) != 1 {
		t.Fatalf("intact controlled rows = %v, want 1", rows)
	}
	if rows := portQueryBoth(t, db, naive); len(rows) != 1 {
		t.Fatalf("intact naive rows = %v, want 1", rows)
	}

	cases := []struct {
		name  string
		key   string
		value string
	}{
		{"operation-new-key-wins", "db.operation.name", "SELECT"},
		{"table-new-key-wins", "db.collection.name", "visits"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir, mutated := portMutateExcerpt(t, portPCExcerpt, func(row map[string]any) bool {
				if row["signal"] == "span" && row["span_id"] == portPCWriteSpan {
					portSetAttr(row, c.key, c.value)
				}
				return true
			})
			db := attrOpenDB(t, dir)
			if rows := portQueryBoth(t, db, controlled); len(rows) != 0 {
				t.Errorf("controlled fallback matched a conflicting %s: %v (the newer key must win)", c.key, rows)
			}
			if rows := portQueryBoth(t, db, naive); len(rows) != 1 {
				t.Errorf("naive unconditional OR rows = %v, want 1 (demonstrates the hazard)", rows)
			}
			// The independent oracle leg lives in a nested subtest so
			// a skip never masks the SQL assertions above.
			t.Run("independent-oracle", func(t *testing.T) {
				or := portOracleFile(t, "petclinic-registration-oracle.jq", mutated)
				if got := portNormJQRows(t, or["failed_writes"], "trace_id", "span_id", "parent_id", "duration_ns"); len(got) != 0 {
					t.Errorf("oracle failed_writes on the mutated copy = %v, want none", got)
				}
			})
		})
	}
}

// TestPort33RegistrationParentTwoHop ports registration-parent.sql and
// proves the two-hop relationship: a shared (trace_id, repository
// span_id) between the failed-write and upper-edge result sets, which
// two separate --nonempty checks cannot prove (doc/17). Card 37
// (review ISSUE 18a): the gate query now projects just r.trace_id and
// r.span_id (unique labels); the three-ID projection lives in
// registration-parent-three-id.sql for diagnosis, and the oracle legs
// still derive all three IDs.
func TestPort33RegistrationParentTwoHop(t *testing.T) {
	dir := portFixtureDir(t, "sealed-petclinic-registration")
	db := attrOpenDB(t, dir)

	writes := portQueryBoth(t, db, portReadSQL(t, "petclinic/failed-pet-write.sql"))
	parents := portQueryBoth(t, db, portReadSQL(t, "petclinic/registration-parent.sql"))

	// The gate projection: (trace_id, repository span_id) only.
	wantParents := [][]any{{portPCTrace, portPCRepoSpan}}
	if got := portNormRows(parents); !rowsEqual(got, wantParents) {
		t.Errorf("registration-parent rows = %v, want %v", got, wantParents)
	}
	// Metadata checked SEPARATELY from the cells (card 37, review
	// ISSUE 18b): unique labels, exact types.
	cols, types := portQueryMetadata(t, db, portReadSQL(t, "petclinic/registration-parent.sql"))
	if !rowsEqual([][]any{stringsToAny(cols)}, [][]any{{"trace_id", "span_id"}}) ||
		!rowsEqual([][]any{stringsToAny(types)}, [][]any{{"TEXT", "TEXT"}}) {
		t.Errorf("registration-parent metadata = %v %v, want [trace_id span_id] [TEXT TEXT]", cols, types)
	}
	// The diagnostic variant keeps all three IDs.
	diag := portQueryBoth(t, db, portReadSQL(t, "petclinic/registration-parent-three-id.sql"))
	wantDiag := [][]any{{portPCTrace, portPCRepoSpan, portPCServer}}
	if got := portNormRows(diag); !rowsEqual(got, wantDiag) {
		t.Errorf("registration-parent-three-id rows = %v, want %v", got, wantDiag)
	}

	// The two-hop predicate over the driver result sets (the same
	// predicate oracle/two-hop.jq applies to the CLI output; the CLI
	// level is exercised in cmd/dtel-sql/port_card33_test.go).
	shared := false
	for _, w := range writes {
		if w[0] == nil || w[2] == nil {
			continue
		}
		for _, p := range parents {
			if p[0] == w[0] && p[1] == w[2] {
				shared = true
			}
		}
	}
	if !shared {
		t.Errorf("no shared (trace_id, repository span_id) between the failed write and the upper edge")
	}

	// The optional oracle legs live in subtests so a skip never masks
	// the SQL assertions above.
	t.Run("independent-oracle", func(t *testing.T) {
		or := portOracle(t, "petclinic-registration-oracle.jq", portPCExcerpt)
		wantFull := [][]any{{portPCTrace, portPCRepoSpan, portPCServer}}
		if got := portNormJQRows(t, or["parent_edges"], "trace_id", "repository_span_id", "server_span_id"); !rowsEqual(got, wantFull) {
			t.Errorf("oracle parent_edges = %v, want %v", got, wantFull)
		}
		if or["two_hop"] != true {
			t.Errorf("oracle two_hop = %v, want true", or["two_hop"])
		}
	})
	t.Run("shared-library", func(t *testing.T) {
		lib := portSharedLib(t, portPCExcerpt)
		wantFull := [][]any{{portPCTrace, portPCRepoSpan, portPCServer}}
		if got := portNormJQRows(t, lib["parent_edges"], "trace_id", "repository_span_id", "server_span_id"); !rowsEqual(got, wantFull) {
			t.Errorf("shared-library parent_edges = %v, want %v", got, wantFull)
		}
	})
}

// ---------------------------------------------------------------------------
// OpenObserve ports
// ---------------------------------------------------------------------------

// TestPort33OpenObserveErrorLogLinks ports error-log-links.sql: four
// rows on the excerpt, all matched spans status ERROR, one BuildReport,
// one call audit-service, two GET /reports/build, in row_order order.
// The test also pins the proposal's distinction: the outage trace
// contains FOUR error spans but only ONE failed server operation.
func TestPort33OpenObserveErrorLogLinks(t *testing.T) {
	dir := portFixtureDir(t, "sealed-openobserve-outage")
	db := attrOpenDB(t, dir)
	rows := portQueryBoth(t, db, portReadSQL(t, "openobserve/error-log-links.sql"))
	want := [][]any{
		{portOOOutage, "f8f92e1d1a5364a6", "6", "BuildReport", "ERROR"},
		{portOOOutage, "7733093fb1b18d75", "7", "GET /reports/build", "ERROR"},
		{portOOOutage, "0c6673520f09c0ee", "8", "call audit-service", "ERROR"},
		{portOOOutage, "7733093fb1b18d75", "9", "GET /reports/build", "ERROR"},
	}
	if got := portNormRows(rows); !rowsEqual(got, want) {
		t.Errorf("error-log-links rows = %v, want %v", got, want)
	}

	// The pinned distinction (doc/17): four error spans in the outage
	// trace, but only one failed SERVER operation. Counting every
	// error span as a failed request would inflate the failure rate.
	// The same counts through SQL (always run).
	if rows := attrQueryOnce(t, db, "SELECT COUNT(*) FROM spans WHERE trace_id = ? AND status = 'ERROR'", portOOOutage); len(rows) != 1 || rows[0][0] != int64(4) {
		t.Errorf("SQL outage error spans = %v, want 4", rows)
	}
	if rows := attrQueryOnce(t, db, "SELECT COUNT(*) FROM spans WHERE trace_id = ? AND status = 'ERROR' AND kind = 'SERVER'", portOOOutage); len(rows) != 1 || rows[0][0] != int64(1) {
		t.Errorf("SQL outage failed server ops = %v, want 1", rows)
	}

	// The optional oracle legs live in subtests so a skip never masks
	// the SQL assertions above (card 37, review ISSUE 18b).
	t.Run("independent-oracle", func(t *testing.T) {
		or := portOracle(t, "openobserve-outage-oracle.jq", portOOExcerpt)
		if got := portNormJQRows(t, or["error_log_links"], "trace_id", "span_id", "row_order", "name", "status"); !rowsEqual(got, want) {
			t.Errorf("oracle error_log_links = %v, want %v", got, want)
		}
		perTrace := or["per_trace"].([]any)
		var outage map[string]any
		for _, item := range perTrace {
			m := item.(map[string]any)
			if m["trace_id"] == portOOOutage {
				outage = m
			}
		}
		if outage == nil {
			t.Fatal("oracle per_trace has no outage trace")
		}
		if n, _ := outage["error_spans"].(json.Number).Int64(); n != 4 {
			t.Errorf("oracle outage error_spans = %d, want 4", n)
		}
		if n, _ := outage["failed_server_ops"].(json.Number).Int64(); n != 1 {
			t.Errorf("oracle outage failed_server_ops = %d, want 1", n)
		}
	})
	t.Run("shared-library", func(t *testing.T) {
		lib := portSharedLib(t, portOOExcerpt)
		if got := portNormJQRows(t, lib["error_log_links"], "trace_id", "span_id", "row_order", "name", "status"); !rowsEqual(got, want) {
			t.Errorf("shared-library error_log_links = %v, want %v", got, want)
		}
	})
}

// TestPort33ReportingToAudit ports reporting-to-audit.sql (healthy
// trace has the edge 106d3748096d7a2d -> edcf04f5b517bbd8, outage trace
// has none), the cross-service negative check, and the fixture-level
// outage-server-status analog of wrong-crash-status.sql.
func TestPort33ReportingToAudit(t *testing.T) {
	dir := portFixtureDir(t, "sealed-openobserve-outage")
	db := attrOpenDB(t, dir)
	edgeQ := portReadSQL(t, "openobserve/reporting-to-audit.sql")

	// Healthy trace: exactly one edge; the excerpt carries no
	// service.instance.id / app.correlation_id, so both lookups are
	// NULL (full captures check correlation and instance changes -
	// doc/18 ISSUE 14).
	rows := portQueryBoth(t, db, edgeQ, portOOHealthy)
	wantHealthy := [][]any{{portOOHealthy, "106d3748096d7a2d", "edcf04f5b517bbd8", nil, nil}}
	if got := portNormRows(rows); !rowsEqual(got, wantHealthy) {
		t.Errorf("healthy reporting-to-audit = %v, want %v", got, wantHealthy)
	}
	// Outage trace: no edge.
	if rows := portQueryBoth(t, db, edgeQ, portOOOutage); len(rows) != 0 {
		t.Errorf("outage reporting-to-audit = %v, want none", rows)
	}

	// The negative check: same ON, p.service != c.service, no service
	// or kind restrictions. Healthy trace shows the one cross-service
	// edge (positive control that the query can see edges); the outage
	// trace must be empty.
	negQ := portReadSQL(t, "openobserve/cross-service-edge.sql")
	wantNegHealthy := [][]any{{
		portOOHealthy, "106d3748096d7a2d", "edcf04f5b517bbd8",
		"dotnet_demo-reporting-service", "dotnet_demo-audit-service",
	}}
	if got := portNormRows(portQueryBoth(t, db, negQ, portOOHealthy)); !rowsEqual(got, wantNegHealthy) {
		t.Errorf("healthy cross-service edges = %v, want %v", got, wantNegHealthy)
	}
	if rows := portQueryBoth(t, db, negQ, portOOOutage); len(rows) != 0 {
		t.Errorf("outage cross-service edges = %v, want none (the negative check)", rows)
	}

	// The fixture-level outage-server-status analog of
	// wrong-crash-status.sql: empty on the outage trace (the one
	// SERVER span has ERROR + 500), non-empty on the healthy trace
	// (documenting that the check is outage-trace-only).
	statusQ := portReadSQL(t, "openobserve/outage-server-status.sql")
	if rows := portQueryBoth(t, db, statusQ, portOOOutage); len(rows) != 0 {
		t.Errorf("outage bad server status = %v, want none", rows)
	}
	if rows := portQueryBoth(t, db, statusQ, portOOHealthy); len(rows) == 0 {
		t.Errorf("healthy bad server status = none, want rows (the check is outage-only)")
	}

	// The optional oracle legs live in subtests so a skip never masks
	// the SQL assertions above (card 37, review ISSUE 18b).
	t.Run("independent-oracle", func(t *testing.T) {
		or := portOracle(t, "openobserve-outage-oracle.jq", portOOExcerpt)
		perTrace := or["per_trace"].([]any)
		byTrace := map[string]map[string]any{}
		for _, item := range perTrace {
			m := item.(map[string]any)
			byTrace[m["trace_id"].(string)] = m
		}
		if got := portNormJQRows(t, byTrace[portOOHealthy]["reporting_to_audit_edges"],
			"trace_id", "parent_span_id", "child_span_id", "instance", "correlation"); !rowsEqual(got, wantHealthy) {
			t.Errorf("oracle healthy edges = %v, want %v", got, wantHealthy)
		}
		if got := portNormJQRows(t, byTrace[portOOOutage]["reporting_to_audit_edges"],
			"trace_id", "parent_span_id", "child_span_id", "instance", "correlation"); len(got) != 0 {
			t.Errorf("oracle outage edges = %v, want none", got)
		}
		if got := portNormJQRows(t, byTrace[portOOOutage]["cross_service_edges"],
			"parent_span_id", "child_span_id", "from", "to"); len(got) != 0 {
			t.Errorf("oracle outage cross-service edges = %v, want none", got)
		}
		if got := portNormJQRows(t, byTrace[portOOOutage]["bad_server_status"], "span_id", "status", "code"); len(got) != 0 {
			t.Errorf("oracle outage bad_server_status = %v, want none", got)
		}
	})
	t.Run("shared-library", func(t *testing.T) {
		lib := portSharedLib(t, portOOExcerpt)
		if got := portNormJQRows(t, lib["cross_service_edges"],
			"trace_id", "parent_span_id", "child_span_id", "from", "to"); !rowsEqual(got, wantNegHealthy) {
			t.Errorf("shared-library cross-service edges = %v, want %v", got, wantNegHealthy)
		}
	})
}

// ---------------------------------------------------------------------------
// negative controls (private copies re-imported with dtel write)
// ---------------------------------------------------------------------------

// TestPort33NegativeControlsPetClinic runs the PetClinic controls:
// move the update to a different parent, change its trace (two separate
// nonempty checks would still pass - the harness must not), and remove
// the required server span.
func TestPort33NegativeControlsPetClinic(t *testing.T) {
	writesQ := portReadSQL(t, "petclinic/failed-pet-write.sql")
	parentsQ := portReadSQL(t, "petclinic/registration-parent.sql")

	// twoHop runs the shared-key predicate over two result sets.
	twoHop := func(writes, parents [][]any) bool {
		for _, w := range writes {
			if w[0] == nil || w[2] == nil {
				continue
			}
			for _, p := range parents {
				if p[0] == w[0] && p[1] == w[2] {
					return true
				}
			}
		}
		return false
	}

	t.Run("move-update-to-different-parent", func(t *testing.T) {
		dir, _ := portMutateExcerpt(t, portPCExcerpt, func(row map[string]any) bool {
			if row["signal"] == "span" && row["span_id"] == portPCWriteSpan {
				row["parent_id"] = "84faf663e01ffc89" // a different internal span
			}
			return true
		})
		db := attrOpenDB(t, dir)
		writes := portQueryBoth(t, db, writesQ)
		parents := portQueryBoth(t, db, parentsQ)
		if len(writes) != 1 || len(parents) != 1 {
			t.Fatalf("writes = %v, parents = %v (both checks still find rows)", writes, parents)
		}
		if twoHop(writes, parents) {
			t.Errorf("two-hop harness still passes after moving the update's parent")
		}
	})

	t.Run("change-update-trace", func(t *testing.T) {
		// The failed write moves to a different trace. Both queries
		// still return a row, so two separate --nonempty checks would
		// PASS on unrelated requests; only the shared-key harness
		// detects the broken relationship (doc/17).
		dir, _ := portMutateExcerpt(t, portPCExcerpt, func(row map[string]any) bool {
			if row["signal"] == "span" && row["span_id"] == portPCWriteSpan {
				row["trace_id"] = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
			}
			return true
		})
		db := attrOpenDB(t, dir)
		writes := portQueryBoth(t, db, writesQ)
		parents := portQueryBoth(t, db, parentsQ)
		if len(writes) != 1 || len(parents) != 1 {
			t.Fatalf("writes = %v, parents = %v (both nonempty checks still pass)", writes, parents)
		}
		if twoHop(writes, parents) {
			t.Errorf("two-hop harness still passes after changing the update's trace")
		}
	})

	t.Run("remove-required-server", func(t *testing.T) {
		dir, _ := portMutateExcerpt(t, portPCExcerpt, func(row map[string]any) bool {
			return !(row["signal"] == "span" && row["span_id"] == portPCServer)
		})
		db := attrOpenDB(t, dir)
		if rows := portQueryBoth(t, db, parentsQ); len(rows) != 0 {
			t.Errorf("registration-parent after removing the server = %v, want none", rows)
		}
		// The failed write alone still matches: a lone --nonempty on
		// failed-pet-write.sql would not notice the missing server.
		if rows := portQueryBoth(t, db, writesQ); len(rows) != 1 {
			t.Errorf("failed-pet-write after removing the server = %v, want 1 row", rows)
		}
	})
}

// TestPort33NegativeControlsOpenObserve runs the OpenObserve controls:
// detach an error log, keep its span ID but change its trace, falsify
// ALL witnesses of the existential check, verify the duplicate pair's
// multiplicity, change 500 to 200, remove the required audit server,
// replay a cumulative point and duplicate a span key (the flagged
// jq-INDEX duplicate policy).
func TestPort33NegativeControlsOpenObserve(t *testing.T) {
	linksQ := portReadSQL(t, "openobserve/error-log-links.sql")
	edgeQ := portReadSQL(t, "openobserve/reporting-to-audit.sql")
	negQ := portReadSQL(t, "openobserve/cross-service-edge.sql")
	statusQ := portReadSQL(t, "openobserve/outage-server-status.sql")

	t.Run("detach-error-log", func(t *testing.T) {
		// Remove the "Dependency ... unreachable" log (row_order 8,
		// the call audit-service witness): 4 rows become 3.
		dir, _ := portMutateExcerpt(t, portOOExcerpt, func(row map[string]any) bool {
			if row["signal"] == "log" && row["span_id"] == "0c6673520f09c0ee" {
				return false
			}
			return true
		})
		db := attrOpenDB(t, dir)
		rows := portQueryBoth(t, db, linksQ)
		if len(rows) != 3 {
			t.Errorf("error-log-links after detaching one log = %d rows, want 3", len(rows))
		}
		for _, r := range rows {
			if r[3] == "call audit-service" {
				t.Errorf("the call audit-service witness survived: %v", rows)
			}
		}
	})

	t.Run("keep-span-id-change-trace", func(t *testing.T) {
		// The BuildReport-failed log keeps its span ID but moves to
		// the healthy trace: the both-ID JOIN no longer matches.
		dir, _ := portMutateExcerpt(t, portOOExcerpt, func(row map[string]any) bool {
			if row["signal"] == "log" && row["span_id"] == "f8f92e1d1a5364a6" {
				if n, ok := row["sev_num"].(json.Number); ok && n.String() == "17" {
					row["trace_id"] = portOOHealthy
				}
			}
			return true
		})
		db := attrOpenDB(t, dir)
		rows := portQueryBoth(t, db, linksQ)
		if len(rows) != 3 {
			t.Errorf("error-log-links after changing one log's trace = %d rows, want 3", len(rows))
		}
		for _, r := range rows {
			if r[1] == "f8f92e1d1a5364a6" {
				t.Errorf("the detached log still joined: %v", rows)
			}
		}
	})

	t.Run("falsify-all-witnesses", func(t *testing.T) {
		// error-log-links --nonempty is existential over four rows:
		// detaching one still passes. Falsifying the check requires
		// breaking ALL witnesses.
		dir, _ := portMutateExcerpt(t, portOOExcerpt, func(row map[string]any) bool {
			if row["signal"] == "log" {
				if n, ok := row["sev_num"].(json.Number); ok && n.String() == "17" {
					row["trace_id"] = portOOHealthy
				}
			}
			return true
		})
		db := attrOpenDB(t, dir)
		if rows := portQueryBoth(t, db, linksQ); len(rows) != 0 {
			t.Errorf("error-log-links with all witnesses falsified = %v, want none", rows)
		}
	})

	t.Run("duplicate-pair-multiplicity", func(t *testing.T) {
		// Two error logs share span 7733093fb1b18d75 (row_order 7
		// and 9). Removing ONE of the pair must drop the multiplicity
		// for that span from 2 to 1 - not silently keep both.
		dir, _ := portMutateExcerpt(t, portOOExcerpt, func(row map[string]any) bool {
			if row["signal"] == "log" && row["span_id"] == "7733093fb1b18d75" &&
				row["body"] == "An unhandled exception has occurred while executing the request." {
				return false
			}
			return true
		})
		db := attrOpenDB(t, dir)
		rows := portQueryBoth(t, db, linksQ)
		if len(rows) != 3 {
			t.Errorf("error-log-links after removing one of the pair = %d rows, want 3", len(rows))
		}
		count := 0
		for _, r := range rows {
			if r[1] == "7733093fb1b18d75" {
				count++
			}
		}
		if count != 1 {
			t.Errorf("multiplicity for span 7733093fb1b18d75 = %d, want 1 (was 2)", count)
		}
	})

	t.Run("change-500-to-200", func(t *testing.T) {
		// The outage SERVER span's status code 500 becomes 200: the
		// outage-server-status check (expect empty) flips to one row.
		dir, _ := portMutateExcerpt(t, portOOExcerpt, func(row map[string]any) bool {
			if row["signal"] == "span" && row["span_id"] == "7733093fb1b18d75" {
				portSetAttr(row, "http.response.status_code", json.Number("200"))
			}
			return true
		})
		db := attrOpenDB(t, dir)
		rows := portQueryBoth(t, db, statusQ, portOOOutage)
		if len(rows) != 1 {
			t.Errorf("outage-server-status after 500->200 = %v, want exactly 1 violating row", rows)
		}
	})

	t.Run("remove-required-audit-server", func(t *testing.T) {
		// Removing the audit service's SERVER span breaks the healthy
		// edge: reporting-to-audit and the cross-service check both
		// lose their only row.
		dir, _ := portMutateExcerpt(t, portOOExcerpt, func(row map[string]any) bool {
			return !(row["signal"] == "span" && row["span_id"] == "edcf04f5b517bbd8")
		})
		db := attrOpenDB(t, dir)
		if rows := portQueryBoth(t, db, edgeQ, portOOHealthy); len(rows) != 0 {
			t.Errorf("healthy reporting-to-audit after removing the audit server = %v, want none", rows)
		}
		if rows := portQueryBoth(t, db, negQ, portOOHealthy); len(rows) != 0 {
			t.Errorf("healthy cross-service edges after removing the audit server = %v, want none", rows)
		}
	})

	t.Run("replay-cumulative-point", func(t *testing.T) {
		// Replaying one cumulative metric point (a repeated export)
		// doubles that series' point count while the last-point value
		// is unchanged. SQL COUNT(*) over metrics shows 3 -> 4; the
		// jq oracle over the mutated original shows points 1 -> 2 with
		// last_val unchanged. The nested histogram count assertion
		// stays in jq (the excerpt has no histograms; doc/17 keeps it
		// there).
		tmp := portDupLines(t, portOOExcerpt, func(line []byte) bool {
			return bytes.Contains(line, []byte(`"outcome":"failure"`))
		})
		dtel := portRequireDtel(t)
		replayed := attrImportNDJSON(t, dtel, tmp)
		db := attrOpenDB(t, replayed)
		if rows := attrQueryOnce(t, db, "SELECT COUNT(*) FROM metrics"); len(rows) != 1 || rows[0][0] != int64(4) {
			t.Errorf("metrics count after replay = %v, want 4 (was 3)", rows)
		}
		// The oracle leg lives in a nested subtest so a skip never
		// masks the SQL count above. Card 37 (review ISSUE 18b): the
		// series identity is now the STRUCTURAL object
		// (service, name, instance, dimensions, start_ts), not a
		// serialized JSON string.
		t.Run("oracle-series", func(t *testing.T) {
			or := portOracleFile(t, "openobserve-outage-oracle.jq", tmp)
			found := false
			for _, item := range or["cumulative_series"].([]any) {
				m := item.(map[string]any)
				series, ok := m["series"].(map[string]any)
				if !ok {
					t.Fatalf("oracle series is %T, want the structural object", m["series"])
				}
				dims, _ := series["dimensions"].(map[string]any)
				if dims["outcome"] == "failure" {
					found = true
					if n, _ := m["points"].(json.Number).Int64(); n != 2 {
						t.Errorf("replayed series points = %d, want 2", n)
					}
					if m["last_val"] != "1" {
						t.Errorf("replayed series last_val = %v, want 1 (unchanged)", m["last_val"])
					}
				}
			}
			if !found {
				t.Errorf("oracle cumulative_series has no failure series")
			}
		})
	})

	t.Run("duplicate-span-key-policy", func(t *testing.T) {
		// Duplicating the BuildReport span makes its error log match
		// TWO spans. SQL returns all matches (5 rows); the independent
		// oracle agrees (5); the shared library's jq INDEX keeps one
		// duplicate (4). This pins the flagged duplicate-policy
		// difference (doc/19, decision D128): SQL's all-matches is the
		// intended policy for these checks - it surfaces duplicates
		// instead of hiding them.
		tmp := portDupLines(t, portOOExcerpt, func(line []byte) bool {
			return bytes.Contains(line, []byte(`"signal":"span"`)) &&
				bytes.Contains(line, []byte(`"span_id":"f8f92e1d1a5364a6"`))
		})
		dtel := portRequireDtel(t)
		dup := attrImportNDJSON(t, dtel, tmp)
		db := attrOpenDB(t, dup)
		rows := portQueryBoth(t, db, linksQ)
		if len(rows) != 5 {
			t.Errorf("error-log-links with a duplicated span key = %d rows, want 5 (all matches)", len(rows))
		}
		// The oracle legs live in nested subtests so a skip never
		// masks the SQL assertion above.
		t.Run("independent-oracle", func(t *testing.T) {
			ind := portOracleFile(t, "openobserve-outage-oracle.jq", tmp)
			if got := portNormJQRows(t, ind["error_log_links"],
				"trace_id", "span_id", "row_order", "name", "status"); len(got) != 5 {
				t.Errorf("independent oracle with duplicated span = %d rows, want 5", len(got))
			}
		})
		t.Run("shared-library", func(t *testing.T) {
			lib := portSharedLibFile(t, tmp)
			if got := portNormJQRows(t, lib["error_log_links"],
				"trace_id", "span_id", "row_order", "name", "status"); len(got) != 4 {
				t.Errorf("shared-library (jq INDEX) with duplicated span = %d rows, want 4 (keeps one duplicate)", len(got))
			}
		})
	})
}
