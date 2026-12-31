package dtelsql

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"
)

// seal mirrors one per-signal entry of the manifest dtel writes at
// clean close (dtel telemetry/store.go:75-78,224-246).
type seal struct {
	Bytes       int64  `json:"bytes"`
	IndexSHA256 string `json:"index_sha256"`
}

// sealControlFields lists the per-signal seal object fields the
// reference dtel recognizes: the JSON tags of the seal struct in dtel
// telemetry/store.go:75-78, mirrored by the seal struct above.
// encoding/json matches struct fields CASE-INSENSITIVELY, so a case
// alias ("BYTES") is ambiguous, and map decoding silently reduces a
// conflicting duplicate ("bytes":281,"bytes":280) to its last value.
// Review 3 R4 (ISSUE 27): both are rejected before map decoding;
// unknown extension fields in any case stay legal.
var sealControlFields = []string{"bytes", "index_sha256"}

// signalFiles maps a signal name (the manifest key) to its data file
// inside the run directory (dtel telemetry/store.go:121-133).
var signalFiles = map[string]string{
	"log":    "logs.ndjson.zst",
	"span":   "spans.ndjson.zst",
	"metric": "metrics.ndjson.zst",
}

// errEmptyRunDir is the shared nonempty-path validation error (card
// 34, R6). Every entry point that takes a run directory path -
// parseDSN (the registered driver's DSN), NewConnector and OpenRun -
// rejects an empty path with this ONE error, so no entry point can
// resolve "" to the current working directory while another rejects
// it (NewConnector("", Options{}) used to anchor "" to the cwd via
// filepath.Abs, letting a missing environment variable query a real
// but unintended capture). The message keeps parseDSN's pinned
// "empty DSN" wording: the DSN is exactly this path.
var errEmptyRunDir = errors.New("dtelsql: empty DSN: expected the path to a dtel run directory")

// validateRunDir is the one shared nonempty path validator (card 34,
// R6).
func validateRunDir(dir string) error {
	if dir == "" {
		return errEmptyRunDir
	}
	return nil
}

// anchorRunDir validates a run directory path and anchors it to an
// ABSOLUTE path (card 34, R6) while PRESERVING every path component
// (review 4 R1, doc-18 ISSUE 37). It must run before the first
// filesystem operation on the path in every entry point: anchoring is
// pure string arithmetic plus os.Getwd, so it touches no target
// filesystem state and lazy validation (decision D3) is preserved,
// while a later os.Chdir can no longer redirect an already-opened run
// (OpenRun(".") used to store "." and resolve it against the cwd at
// every later Scan). "." stays explicit and valid: it anchors to the
// absolute cwd at open time.
//
// Component preservation is the load-bearing half of the R1 fix.
// filepath.Abs (like filepath.Join and filepath.Clean) removes
// "name/.." LEXICALLY before any symlink resolution, so anchoring
// "a/latest/../run" through Abs selected a/run while the shell, jq
// and the kernel follow a/latest first and select b/run - one operand,
// two different captures. Anchoring therefore joins the working
// directory by plain concatenation and leaves ".." and symlink
// components intact; the PHYSICAL resolution happens at first
// filesystem use in OpenRun (resolveAnchoredRunDir: Stat the original
// anchored operand, filepath.EvalSymlinks, Stat the resolved
// directory, os.SameFile), which follows symlinks before applying
// ".." exactly like the kernel.
func anchorRunDir(dir string) (string, error) {
	if err := validateRunDir(dir); err != nil {
		return "", err
	}
	if filepath.IsAbs(dir) {
		return dir, nil
	}
	// A drive-relative path (Windows "C:dir") cannot be anchored by
	// concatenation and falls back to filepath.Abs, which cleans.
	// Such paths are outside the supported contract (the driver reads
	// the POSIX layout dtel writes); on POSIX VolumeName is always
	// empty and this branch never runs.
	if filepath.VolumeName(dir) != "" {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return "", fmt.Errorf("dtelsql: resolving run directory %q to an absolute path: %w", dir, err)
		}
		return abs, nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("dtelsql: resolving run directory %q against the working directory: %w", dir, err)
	}
	// Plain concatenation, NOT filepath.Join: Join would Clean the
	// result and destroy the components R1 requires preserving.
	return cwd + string(os.PathSeparator) + dir, nil
}

// resolveAnchoredRunDir physically resolves an ALREADY-ANCHORED run
// directory path (review 5 R1, doc-18 ISSUE 49) and
// returns the one physical absolute path of the directory the operand
// selects. The steps, in order:
//
//  1. Stat the ORIGINAL anchored operand. The kernel resolves every
//     component - following symlinks before applying ".." and
//     requiring search permission on each directory traversed - so an
//     operand the kernel refuses (a missing intermediate component, an
//     unsearchable directory such as a/blocked/../run with blocked
//     mode 000, a symlink loop) fails HERE, instead of being cleaned
//     into a different existing directory. filepath.EvalSymlinks
//     alone would not catch the unsearchable case: it Lstat()s each
//     component (which needs no search permission on the component
//     itself) and applies ".." without testing search permission on
//     the directory it leaves, so a/blocked/../run would resolve to
//     a/run and silently open it while the kernel refuses the operand
//     with EACCES.
//  2. filepath.EvalSymlinks the anchored operand: symlinks are
//     followed before ".." is applied, exactly like the kernel, the
//     shell and jq.
//  3. Stat the RESOLVED directory.
//  4. Require os.SameFile(original, resolved): the operand as given
//     and its physical resolution must name the SAME directory.
//     Anchor-first resolution makes the two agree by construction;
//     the check is the guard that refuses the operand if they ever
//     disagree (a resolution race or a resolver deviation), instead
//     of guessing which capture was meant.
//
// Only the resolved physical path is returned; every later file
// access (manifest, signal files, the incomplete marker) uses it.
func resolveAnchoredRunDir(anchored string) (string, error) {
	origInfo, err := os.Stat(anchored)
	if err != nil {
		return "", fmt.Errorf("dtelsql: open run %s: stating the operand as given (the kernel follows symlinks before applying \"..\" and requires search permission on every component): %w", anchored, err)
	}
	resolved, err := filepath.EvalSymlinks(anchored)
	if err != nil {
		return "", fmt.Errorf("dtelsql: open run %s: resolving the path physically (symlinks are followed before \"..\" is applied and every component must exist): %w", anchored, err)
	}
	resolvedInfo, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("dtelsql: open run %s: stating the resolved directory: %w", resolved, err)
	}
	if !os.SameFile(origInfo, resolvedInfo) {
		return "", fmt.Errorf("dtelsql: open run %s: the operand as given and its physical resolution %s name different directories; refusing to guess which capture was meant", anchored, resolved)
	}
	return resolved, nil
}

// ResolveRunDir validates a run directory operand and returns the one
// physical absolute path of the directory it selects (review 5 R1,
// doc-18 ISSUE 49). It is the SHARED entry-point
// resolver: OpenRun uses it at first filesystem use, and cmd/dtel-sql
// uses it at command entry before readSQL, report validation, count
// reconciliation and the SQL open, so both entry points select the
// same capture the shell, jq and the kernel would select - never a
// different capture chosen by lexical cleanup or by a logical-PWD
// anchoring mistake.
//
// The resolution is ANCHOR-FIRST (anchorRunDir, then
// resolveAnchoredRunDir): a relative operand is anchored by plain
// concatenation without filepath.Clean/Join, the original anchored
// operand is Stat()ed, the path is resolved with
// filepath.EvalSymlinks, the resolved directory is Stat()ed, and
// os.SameFile(original, resolved) is required. Only the resolved
// physical path is returned, so a terminal symlink operand resolves
// to its target and Run.Dir/run_id derive from the physical path.
//
// Lazy validation (decision D3) is preserved on the driver side:
// ResolveRunDir DOES touch the target filesystem (Stat and
// EvalSymlinks), so the lazy entry points - parseDSN, NewConnector,
// Connector.Connect - keep using anchorRunDir ALONE (pure string
// arithmetic plus os.Getwd) and never call ResolveRunDir; only
// OpenRun (first Ping/Query) resolves. The CLI resolves at entry by
// design: an unresolvable operand is a usage error (exit 2) before
// any SQL runs. An empty operand is rejected by the one shared
// validator (errEmptyRunDir), exactly as at every other entry point.
func ResolveRunDir(dir string) (string, error) {
	anchored, err := anchorRunDir(dir)
	if err != nil {
		return "", err
	}
	return resolveAnchoredRunDir(anchored)
}

// Run is one sealed dtel run directory: a directory whose writer
// published manifest.json at clean close.
type Run struct {
	dir      string
	manifest map[string]seal
}

// Dir returns the run directory path (absolute: anchored at open,
// card 34 R6; and physically resolved: symlinks followed before ".."
// is applied, review 4 R1 ISSUE 37). Because the path is resolved,
// run_id (filepath.Base of this path, exec.go) derives from the
// PHYSICAL target's base name: a terminal symlink and the real
// spelling of one capture share a single run_id (decision pinned in
// review4_r1_test.go, for doc/07).
func (r *Run) Dir() string { return r.dir }

// OpenRun opens a sealed run directory. Directories without
// manifest.json are refused with a clear error: the PoC reads sealed
// runs only (GOAL.md decision 3; doc/02-saved-format.md sec b). The
// path is validated and anchored to an absolute path FIRST, before any
// filesystem operation (card 34, R6), then resolved PHYSICALLY through
// the shared anchor-first resolver (ResolveRunDir; review 4 R1
// doc-18 ISSUE 37 and review 5 R1): the original anchored operand is
// Stat()ed (the kernel follows symlinks before applying ".." and
// enforces search permission on every component, so an unsearchable
// a/blocked/../run fails here instead of being cleaned into a/run),
// filepath.EvalSymlinks follows every symlink before applying "..",
// the resolved directory is Stat()ed, and os.SameFile(original,
// resolved) is required - so the directory opened here is the one a
// physical resolution of the caller's operand selects, never a
// different capture chosen by lexical cleanup (filepath.Join/Clean/Abs
// remove "name/.." before symlink resolution and could silently select
// another directory). An operand whose resolution fails (a missing
// intermediate component, an unsearchable directory, a symlink loop)
// is refused with a clear error naming the anchored path; it is never
// cleaned into a different existing directory. Run.Dir returns the
// RESOLVED physical path, so every later file access (manifest, signal
// files, the incomplete marker) uses the one resolved directory.
func OpenRun(dir string) (*Run, error) {
	resolved, err := ResolveRunDir(dir)
	if err != nil {
		return nil, err
	}
	dir = resolved
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("dtelsql: open run %s: %w", dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("dtelsql: open run %s: not a directory", dir)
	}
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, unsealedError(dir)
		}
		return nil, fmt.Errorf("dtelsql: open run %s: reading manifest.json: %w", dir, err)
	}
	// Card 34 (R2): the raw manifest must be valid UTF-8 BEFORE JSON
	// decoding - encoding/json silently replaces invalid bytes inside
	// strings with U+FFFD, which would launder a malformed seal into a
	// valid-looking one.
	if !utf8.Valid(b) {
		return nil, fmt.Errorf("dtelsql: open run %s: parsing manifest.json: %w", dir, errInvalidUTF8Manifest)
	}
	m, err := decodeManifest(b)
	if err != nil {
		return nil, fmt.Errorf("dtelsql: open run %s: parsing manifest.json: %w", dir, err)
	}
	return &Run{dir: dir, manifest: m}, nil
}

// errInvalidUTF8Manifest is the OpenRun error for a manifest.json
// whose raw bytes are not valid UTF-8 (card 34, R2).
var errInvalidUTF8Manifest = errors.New("manifest.json is not valid UTF-8 (JSON decoding would silently replace bad bytes with U+FFFD)")

// decodeManifest strictly decodes a manifest.json seal (card 34, R2).
// Every LISTED signal must map to an object with an explicit
// nonnegative integer "bytes" field: a null signal seal used to decode
// into a zero-valued struct that passed every check, and a missing or
// mistyped bytes field decoded to zero. {} remains the valid empty
// seal and JSON null remains the invalid null manifest (card 23,
// finding 4). index_sha256 stays optional (the full reader never
// consults it - decision 6; it is validated against the .idx sidecar
// only by the fixture gate test, never used to infer provenance).
func decodeManifest(b []byte) (map[string]seal, error) {
	// Review 3 R4 (ISSUE 27): reject a conflicting duplicate signal
	// key BEFORE map decoding - json.Unmarshal into a map is
	// last-value-wins, so "log":{...},"log":{...} with different seals
	// silently authorized whichever value came last.
	if err := checkManifestKeys(b); err != nil {
		return nil, err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	if raw == nil {
		// JSON null unmarshals into a nil map WITHOUT an error; left
		// unchecked it would read as a seal listing no signals and let
		// Ping succeed (card 23, finding 4). dtel rejects a null
		// manifest the same way (dtel telemetry/read.go: "invalid
		// manifest"); {} remains the valid empty seal.
		return nil, errNullManifest
	}
	m := make(map[string]seal, len(raw))
	for signal, rb := range raw {
		s, err := decodeSeal(signal, rb)
		if err != nil {
			return nil, err
		}
		m[signal] = s
	}
	return m, nil
}

// checkManifestKeys rejects a top-level manifest.json signal key that
// appears twice with DIFFERENT seal values (review 3 R4, ISSUE 27) and
// validates EVERY raw seal occurrence in the outer token walk BEFORE
// any equality comparison or map reduction (review 4 R3, ISSUE 39).
//
// Map decoding is last-value-wins twice over: across duplicate signal
// keys and inside one seal object. The old walk decoded each seal to
// an ordinary map to compare values, so an earlier repeated seal had
// already lost a conflicting or invalid field ("bytes":"bad",
// "bytes":280 reduces to {"bytes":280}) and decodeSeal then validated
// only the LAST raw occurrence - the lead reproduced
// "log":{"bytes":"bad","bytes":280},"log":{"bytes":280} passing
// dtel-sql assert (exit 0 rows 3) while the reference dtel slice
// exited 2 (dtel decodes into a struct, which validates every
// occurrence; dtel telemetry/read.go:130-137). The walk now records
// each raw occurrence and runs the full per-seal validation
// (decodeSeal, which includes checkSealKeys) on every one of them
// before comparing, so nothing is reduced before it is checked; this
// also catches a within-one-seal duplicate hidden in an earlier
// repeated seal.
//
// A duplicate with the same value stays legal: occurrences are
// compared as decoded maps, so field order and whitespace do not
// matter. Unknown signal names in any case are NOT rejected (signal
// membership stays an exact-name match, card 23), and unknown
// extension fields inside a seal in any case stay legal. The check
// stays purely additive for malformed JSON or a non-object top level:
// the walk must consume the whole input cleanly (closing brace,
// nothing trailing) before any validation runs, and any malformed
// input returns nil so the ordinary decode in decodeManifest reports
// it with its pinned messages.
func checkManifestKeys(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil // malformed: the ordinary decode reports it
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil // not an object: the ordinary decode reports it
	}
	// One walk that records every raw seal occurrence. Any malformed
	// JSON at any point aborts the walk with nil so the ordinary
	// decode reports it with its pinned messages.
	type occurrence struct {
		key string
		raw json.RawMessage
	}
	var occs []occurrence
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
		occs = append(occs, occurrence{key, raw})
	}
	// The walk must have consumed the whole input cleanly (the closing
	// brace and nothing trailing); otherwise the ordinary decode
	// reports the malformed JSON.
	if tok, err = dec.Token(); err != nil {
		return nil
	} else if d, ok := tok.(json.Delim); !ok || d != '}' {
		return nil
	}
	var trailing json.RawMessage
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil
	}
	// Validate EVERY raw seal occurrence before any comparison or map
	// reduction (review 4 R3), then compare duplicates as decoded maps
	// so genuinely equal valid duplicates (any field order) stay legal.
	seen := make(map[string]any, len(occs))
	for _, occ := range occs {
		if _, err := decodeSeal(occ.key, occ.raw); err != nil {
			return err
		}
		var v any
		d2 := json.NewDecoder(bytes.NewReader(occ.raw))
		d2.UseNumber()
		if err := d2.Decode(&v); err != nil {
			return nil // unreachable after a clean walk; the ordinary decode reports it
		}
		if prev, ok := seen[occ.key]; ok {
			if !reflect.DeepEqual(prev, v) {
				return fmt.Errorf("duplicate manifest key %q with different values (ambiguous under last-value-wins map decoding; each listed signal must appear at most once)", occ.key)
			}
			continue
		}
		seen[occ.key] = v
	}
	return nil
}

// decodeSeal strictly decodes one signal's seal object (card 34, R2):
// an object with an explicit nonnegative integer "bytes" field and an
// optional string "index_sha256".
func decodeSeal(signal string, raw json.RawMessage) (seal, error) {
	// Review 3 R4 (ISSUE 27): reject ambiguous seal key spellings
	// BEFORE map decoding (see checkSealKeys).
	if err := checkSealKeys(signal, raw); err != nil {
		return seal{}, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return seal{}, fmt.Errorf("signal %q: seal must be an object with an explicit nonnegative integer \"bytes\" field: %w", signal, err)
	}
	if fields == nil {
		// JSON null unmarshals into a nil map without an error; a null
		// seal must not decode to a zero-valued struct that passes.
		return seal{}, fmt.Errorf("signal %q: seal is null; each listed signal must be an object with an explicit nonnegative integer \"bytes\" field", signal)
	}
	var s seal
	rb, ok := fields["bytes"]
	if !ok {
		return seal{}, fmt.Errorf("signal %q: seal has no \"bytes\" field; each listed signal must carry an explicit nonnegative integer \"bytes\" (the compressed size dtel sealed)", signal)
	}
	n, err := decodeSealBytes(rb)
	if err != nil {
		return seal{}, fmt.Errorf("signal %q: seal \"bytes\": %w", signal, err)
	}
	s.Bytes = n
	if ib, ok := fields["index_sha256"]; ok {
		var idx any
		d := json.NewDecoder(bytes.NewReader(ib))
		d.UseNumber()
		if err := d.Decode(&idx); err != nil {
			return seal{}, fmt.Errorf("signal %q: seal \"index_sha256\": %w", signal, err)
		}
		if idx != nil {
			str, ok := idx.(string)
			if !ok {
				return seal{}, fmt.Errorf("signal %q: seal \"index_sha256\" must be a string, got %s", signal, jsonTypeNameOf(idx))
			}
			s.IndexSHA256 = str
		}
	}
	return s, nil
}

// checkSealKeys rejects ambiguous keys inside one signal's seal object
// (review 3 R4, ISSUE 27): a conflicting duplicate ("bytes":281,
// "bytes":280), silently reduced to its last value by map decoding,
// and a noncanonical case variant of a recognized seal field ("BYTES"
// for "bytes", "INDEX_SHA256" for "index_sha256"), which dtel's
// case-insensitive struct matching would read as the recognized field
// while the exact-name lookup in decodeSeal would not. Either ordering
// and any value is rejected for an alias; a same-value exact duplicate
// is unambiguous and stays legal; unknown extension fields in any case
// are NOT rejected. The check is purely additive: a malformed or
// non-object seal returns nil and is reported by the ordinary decode
// in decodeSeal with its pinned messages.
func checkSealKeys(signal string, raw json.RawMessage) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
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
		var rawValue json.RawMessage
		if err := dec.Decode(&rawValue); err != nil {
			return nil
		}
		for _, name := range sealControlFields {
			if key != name && strings.EqualFold(key, name) {
				return fmt.Errorf("signal %q: seal key %q is a noncanonical case variant of the recognized seal field %q (dtel matches seal fields case-insensitively; ambiguous spellings are rejected)", signal, key, name)
			}
		}
		var v any
		d2 := json.NewDecoder(bytes.NewReader(rawValue))
		d2.UseNumber()
		if err := d2.Decode(&v); err != nil {
			return nil
		}
		if prev, ok := seen[key]; ok {
			if !reflect.DeepEqual(prev, v) {
				return fmt.Errorf("signal %q: duplicate seal key %q with different values (ambiguous under last-value-wins map decoding; each seal field must appear at most once)", signal, key)
			}
			continue
		}
		seen[key] = v
	}
	return nil
}

// decodeSealBytes decodes one seal "bytes" value: a JSON number that
// is a canonical decimal int64 and nonnegative (card 34, R2).
func decodeSealBytes(raw json.RawMessage) (int64, error) {
	var v any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(&v); err != nil {
		return 0, err
	}
	num, ok := v.(json.Number)
	if !ok {
		return 0, fmt.Errorf("must be a nonnegative integer number, got %s", jsonTypeNameOf(v))
	}
	n, err := strconv.ParseInt(num.String(), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("must be a nonnegative integer number, got %s", num.String())
	}
	if n < 0 {
		return 0, fmt.Errorf("must be nonnegative, got %d", n)
	}
	return n, nil
}

// jsonTypeNameOf names a decoded JSON value for seal error messages.
func jsonTypeNameOf(v any) string {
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

// errNullManifest is the OpenRun error for a manifest.json containing
// JSON null (card 23, finding 4).
var errNullManifest = errors.New("invalid manifest: JSON null is not a seal (an object is required; {} is the valid empty seal)")

// unsealedError builds the refusal for a directory without
// manifest.json, naming the incomplete marker when present.
func unsealedError(dir string) error {
	msg := fmt.Sprintf("dtelsql: open run %s: not a sealed dtel run directory: manifest.json is missing (this driver reads sealed runs only)", dir)
	if _, err := os.Stat(filepath.Join(dir, "incomplete")); err == nil {
		msg += "; the 'incomplete' marker is present, so the run was not finalized"
	}
	return errors.New(msg)
}

// sealed reports whether the manifest lists the signal, that is
// whether dtel wrote files for it.
func (r *Run) sealed(signal string) bool {
	_, ok := r.manifest[signal]
	return ok
}
