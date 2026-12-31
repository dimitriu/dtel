package dtelsql

// Review 3 (review-codex-3.txt) R4 / doc-18 ISSUE 27, root-package
// half: the manifest.json / per-signal seal reading code accepted
// ambiguous key spellings that the reference dtel interprets
// differently.
//
// The reference dtel writes the manifest from a tagged seal struct
// (dtel telemetry/store.go:75-78: "bytes", "index_sha256") and reads it
// back with encoding/json, which matches struct fields
// CASE-INSENSITIVELY and reduces duplicate keys last-value-wins. The
// root reader decoded into maps with exact-name lookups, so (reviewer
// reproduction) replacing the log seal's "bytes":280 with
// "bytes":281,"bytes":280 (conflicting duplicate) or with
// "bytes":280,"BYTES":281 (case alias) BOTH passed.
//
// Required behavior pinned here:
//   - manifest level: a signal key appearing twice with DIFFERENT seal
//     values is rejected before map decoding; a same-value duplicate
//     stays legal; unknown signal names in any case are NOT rejected
//     (signal membership stays an exact-name match); the valid empty
//     manifest {} and the invalid null manifest are unchanged.
//   - seal object level: conflicting duplicate fields are rejected and
//     noncanonical case variants of the recognized seal fields
//     ("bytes", "index_sha256") are rejected in both orderings and
//     regardless of value; same-value duplicates and unknown extension
//     fields in any case stay legal.
//
// Every negative test in this file fails on the unfixed tree and
// passes after the fix; the positive controls pass in both.

import (
	"fmt"
	"strings"
	"testing"
)

// review3R4NewRun builds a one-log scratch run (real compressed size
// n) and overwrites its manifest.json with the given raw text.
func review3R4NewRun(t *testing.T, good []byte, manifest string) string {
	t.Helper()
	dir := fixScratchRun(t, map[string][]byte{"log": good}, []string{"log"})
	fix34WriteManifest(t, dir, manifest)
	return dir
}

// TestReview3R4ManifestKeyConflicts pins the manifest-level duplicate
// rule at OpenRun: a conflicting duplicate signal key is rejected
// before map decoding, while same-value duplicates, unknown signal
// names in any case, the empty manifest and the null-manifest refusal
// are unchanged.
func TestReview3R4ManifestKeyConflicts(t *testing.T) {
	const row = `{"v":1,"signal":"log","ts":"1","res":{},"attr":{}}` + "\n"
	good := fixZstd(t, row)
	n := len(good)

	// Conflicting duplicate signal key: the last value alone is a
	// valid seal, so the unfixed tree accepted the conflict silently.
	t.Run("conflicting duplicate signal key", func(t *testing.T) {
		dir := review3R4NewRun(t, good, fmt.Sprintf(`{"log":{"bytes":%d},"log":{"bytes":%d,"index_sha256":"deadbeef"}}`, n+1, n))
		_, err := OpenRun(dir)
		if err == nil {
			t.Fatal("OpenRun accepted a conflicting duplicate signal key")
		}
		if !strings.Contains(err.Error(), `"log"`) || !strings.Contains(err.Error(), "duplicate") {
			t.Errorf("error %q does not name the duplicate signal key", err.Error())
		}
	})

	// Same-value duplicates are unambiguous and stay legal, including
	// with the seal fields in a different order.
	t.Run("same-value duplicate signal key stays legal", func(t *testing.T) {
		for _, manifest := range []string{
			fmt.Sprintf(`{"log":{"bytes":%d},"log":{"bytes":%d}}`, n, n),
			fmt.Sprintf(`{"log":{"bytes":%d,"index_sha256":""},"log":{"index_sha256":"","bytes":%d}}`, n, n),
		} {
			dir := review3R4NewRun(t, good, manifest)
			if _, err := OpenRun(dir); err != nil {
				t.Errorf("OpenRun rejected an unambiguous same-value duplicate: %v", err)
			}
		}
	})

	// Unknown signal names in any case are not aliases: membership
	// stays an exact-name match and OpenRun accepts the inert key.
	t.Run("unknown signal key in any case stays legal", func(t *testing.T) {
		dir := review3R4NewRun(t, good, fmt.Sprintf(`{"LOG":{"bytes":%d},"log":{"bytes":%d}}`, n, n))
		r, err := OpenRun(dir)
		if err != nil {
			t.Fatalf("OpenRun rejected an unknown signal key: %v", err)
		}
		if !r.sealed("log") {
			t.Error("the exact-name signal log is no longer sealed")
		}
		if r.sealed("span") {
			t.Error("span must not be sealed by an unknown key")
		}
	})

	// The pre-existing structure rules are untouched.
	t.Run("null manifest still refused", func(t *testing.T) {
		dir := review3R4NewRun(t, good, `null`)
		if _, err := OpenRun(dir); err == nil || !strings.Contains(err.Error(), "invalid manifest") {
			t.Errorf("OpenRun with null manifest: err = %v, want the invalid-manifest refusal", err)
		}
	})
	t.Run("empty manifest still valid", func(t *testing.T) {
		dir := review3R4NewRun(t, good, `{}`)
		if _, err := OpenRun(dir); err != nil {
			t.Errorf("OpenRun with {} manifest: %v (empty seal stays valid)", err)
		}
	})
	t.Run("malformed manifest still refused by the ordinary decode", func(t *testing.T) {
		dir := review3R4NewRun(t, good, `{not json`)
		if _, err := OpenRun(dir); err == nil {
			t.Error("OpenRun accepted malformed JSON")
		}
	})
}

// TestReview3R4SealKeyConflicts pins the seal-object-level rule at
// OpenRun: conflicting duplicate fields and case aliases of the
// recognized seal fields are rejected before map decoding, in both
// orderings; same-value duplicates and unknown extension fields in any
// case stay legal.
func TestReview3R4SealKeyConflicts(t *testing.T) {
	const row = `{"v":1,"signal":"log","ts":"1","res":{},"attr":{}}` + "\n"
	good := fixZstd(t, row)
	n := len(good)

	rejects := []struct {
		name     string
		seal     string
		wantKey  string
		wantText string
	}{
		// The reviewer's exact reproduction: the last value alone is
		// the real size, so the unfixed tree passed silently.
		{"conflicting duplicate bytes", fmt.Sprintf(`{"bytes":%d,"bytes":%d}`, n+1, n), "bytes", "duplicate"},
		{"alias after canonical", fmt.Sprintf(`{"bytes":%d,"BYTES":%d}`, n, n+1), "BYTES", "case variant"},
		{"alias before canonical", fmt.Sprintf(`{"BYTES":%d,"bytes":%d}`, n+1, n), "BYTES", "case variant"},
		{"mixed-case alias", fmt.Sprintf(`{"bytes":%d,"Bytes":%d}`, n, n+1), "Bytes", "case variant"},
		{"alias with the same value", fmt.Sprintf(`{"bytes":%d,"BYTES":%d}`, n, n), "BYTES", "case variant"},
		{"index_sha256 alias upper", fmt.Sprintf(`{"bytes":%d,"INDEX_SHA256":"x"}`, n), "INDEX_SHA256", "case variant"},
		{"index_sha256 alias mixed", fmt.Sprintf(`{"bytes":%d,"Index_Sha256":"x"}`, n), "Index_Sha256", "case variant"},
	}
	for _, tc := range rejects {
		t.Run(tc.name, func(t *testing.T) {
			dir := review3R4NewRun(t, good, fmt.Sprintf(`{"log":%s}`, tc.seal))
			_, err := OpenRun(dir)
			if err == nil {
				t.Fatalf("OpenRun accepted the ambiguous seal %s", tc.seal)
			}
			if !strings.Contains(err.Error(), `"`+tc.wantKey+`"`) || !strings.Contains(err.Error(), tc.wantText) {
				t.Errorf("error %q does not name key %q and %q", err.Error(), tc.wantKey, tc.wantText)
			}
			// The same refusal surfaces through Ping and both query
			// paths (OpenRun is shared).
			db := openDir(t, dir)
			if err := db.Ping(); err == nil {
				t.Errorf("Ping with %s: expected an error, got nil", tc.name)
			}
			for _, path := range []string{"direct", "prepared"} {
				if _, err := fixRunQuery(t, path, db, "SELECT row_order FROM logs"); err == nil {
					t.Errorf("%s query with %s: expected an error, got none", path, tc.name)
				}
			}
		})
	}

	accepted := []struct {
		name string
		seal string
	}{
		{"same-value duplicate bytes", fmt.Sprintf(`{"bytes":%d,"bytes":%d}`, n, n)},
		{"unknown extension field", fmt.Sprintf(`{"bytes":%d,"future_field":1}`, n)},
		{"unknown extension field upper case", fmt.Sprintf(`{"bytes":%d,"FUTURE_FIELD":1}`, n)},
		{"unknown field fold-similar to bytes", fmt.Sprintf(`{"bytes":%d,"bytes_total":1}`, n)},
		{"no index_sha256", fmt.Sprintf(`{"bytes":%d}`, n)},
		{"canonical fields", fmt.Sprintf(`{"bytes":%d,"index_sha256":""}`, n)},
	}
	for _, tc := range accepted {
		t.Run("accepted: "+tc.name, func(t *testing.T) {
			dir := review3R4NewRun(t, good, fmt.Sprintf(`{"log":%s}`, tc.seal))
			if _, err := OpenRun(dir); err != nil {
				t.Errorf("OpenRun rejected legal seal %s: %v", tc.seal, err)
			}
		})
	}
}
