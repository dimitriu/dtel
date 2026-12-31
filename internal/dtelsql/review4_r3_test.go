package dtelsql

// Review 4 (review-codex-4.txt) R3 / doc-18 ISSUE 39: conflicting or
// invalid seal content can hide inside an EARLIER repeated seal.
// checkManifestKeys decoded each seal to an ordinary map to compare
// values - map decoding is last-value-wins both across duplicate
// signal keys and inside one seal object, so the first map had
// already lost a conflicting field ("bytes":"bad","bytes":280
// reduces to {"bytes":280}) and decodeSeal then validated only the
// LAST raw occurrence. The lead reproduced it on the sealed-logs-
// spans-metrics fixture with the log member replaced by
// "log":{"bytes":"bad","bytes":280},"log":{"bytes":280}: dtel-sql
// assert exited 0 rows 3 while the reference dtel slice exited 2
// (bytes type error); the reversed order exited 2.
//
// Required behavior pinned here (Go API level; the CLI assert level
// lives in cmd/dtel-sql/review4_r3_test.go):
//   - EVERY raw seal occurrence is validated in the outer token walk
//     BEFORE any equality comparison or map reduction, so a conflict
//     or invalid type hidden in an earlier repeated seal is refused
//     in both orders;
//   - genuinely equal valid duplicates stay legal (compared as
//     decoded maps, so field order does not matter) and unknown
//     extension fields in any case stay legal;
//   - the pre-existing rules are unchanged: conflicting integers
//     across duplicates are refused, unknown signal names in any case
//     stay legal, malformed JSON is still reported by the ordinary
//     decode, and the null manifest is still refused.
//
// The bad-first case fails on the unfixed tree (OpenRun accepts it);
// every control passes in both.

import (
	"fmt"
	"strings"
	"testing"
)

// TestReview4R3RawSealWalkOpenRun pins the raw-seal walk at OpenRun:
// every raw seal occurrence is validated before comparison or map
// reduction, in both orders, while equal valid duplicates and
// extension handling are preserved.
func TestReview4R3RawSealWalkOpenRun(t *testing.T) {
	const row = `{"v":1,"signal":"log","ts":"1","res":{},"attr":{}}` + "\n"
	good := fixZstd(t, row)
	n := len(good)

	// The lead's exact reproduction shape: the FIRST log seal carries
	// a within-seal conflicting duplicate whose bad value map decoding
	// silently reduces away, and the second seal is clean. The
	// unfixed tree accepted it (exit 0 rows 3 at the CLI level).
	t.Run("bad-bytes-hidden-in-earlier-seal-refused", func(t *testing.T) {
		dir := review3R4NewRun(t, good, fmt.Sprintf(`{"log":{"bytes":"bad","bytes":%d},"log":{"bytes":%d}}`, n, n))
		_, err := OpenRun(dir)
		if err == nil {
			t.Fatal("OpenRun accepted a conflicting bytes field hidden inside an earlier repeated seal")
		}
		if !strings.Contains(err.Error(), `signal "log"`) || !strings.Contains(err.Error(), `duplicate seal key "bytes"`) {
			t.Errorf("error %q does not name the signal and the conflicting seal key", err.Error())
		}
		// The same refusal surfaces through Ping and both query paths
		// (OpenRun is shared).
		db := openDir(t, dir)
		if err := db.Ping(); err == nil {
			t.Errorf("Ping with the hidden conflict: expected an error, got nil")
		}
		for _, path := range []string{"direct", "prepared"} {
			if _, err := fixRunQuery(t, path, db, "SELECT row_order FROM logs"); err == nil {
				t.Errorf("%s query with the hidden conflict: expected an error, got none", path)
			}
		}
	})

	// The reversed order was already refused (decodeSeal validated the
	// last raw occurrence); it must stay refused.
	t.Run("reversed-order-still-refused", func(t *testing.T) {
		dir := review3R4NewRun(t, good, fmt.Sprintf(`{"log":{"bytes":%d},"log":{"bytes":"bad","bytes":%d}}`, n, n))
		if _, err := OpenRun(dir); err == nil {
			t.Error("OpenRun accepted the reversed-order hidden conflict")
		}
	})

	// A conflict in the OTHER recognized seal field, hidden the same
	// way inside an earlier repeated seal: the within-seal duplicate
	// index_sha256 reduces to the clean later value, so the old map
	// comparison saw two equal maps and the old decodeSeal validated
	// only the last occurrence.
	t.Run("conflicting-index-sha256-hidden-in-earlier-seal-refused", func(t *testing.T) {
		dir := review3R4NewRun(t, good, fmt.Sprintf(`{"log":{"bytes":%d,"index_sha256":123,"index_sha256":"abc"},"log":{"bytes":%d,"index_sha256":"abc"}}`, n, n))
		if _, err := OpenRun(dir); err == nil {
			t.Error("OpenRun accepted a conflicting index_sha256 hidden in an earlier seal")
		}
	})

	// A case-variant alias hidden in an earlier seal (map keys are
	// case-sensitive, so the old map comparison refused it with the
	// duplicate-key message; the walk now refuses it as the alias it
	// is). Rejection is pinned, not the wording.
	t.Run("case-alias-hidden-in-earlier-seal-refused", func(t *testing.T) {
		dir := review3R4NewRun(t, good, fmt.Sprintf(`{"log":{"BYTES":%d},"log":{"bytes":%d}}`, n, n))
		if _, err := OpenRun(dir); err == nil {
			t.Error("OpenRun accepted a case-variant seal key hidden in an earlier seal")
		}
	})

	// Controls that pass before and after the fix.
	t.Run("conflicting-integers-across-duplicates-refused", func(t *testing.T) {
		dir := review3R4NewRun(t, good, fmt.Sprintf(`{"log":{"bytes":%d},"log":{"bytes":%d}}`, n+1, n))
		_, err := OpenRun(dir)
		if err == nil {
			t.Fatal("OpenRun accepted conflicting integer seals across duplicate keys")
		}
		if !strings.Contains(err.Error(), "duplicate manifest key") {
			t.Errorf("error %q does not name the duplicate manifest key", err.Error())
		}
	})
	t.Run("equal-valid-duplicates-stay-legal", func(t *testing.T) {
		for _, manifest := range []string{
			fmt.Sprintf(`{"log":{"bytes":%d},"log":{"bytes":%d}}`, n, n),
			// Same value with the seal fields in a different order.
			fmt.Sprintf(`{"log":{"bytes":%d,"index_sha256":""},"log":{"index_sha256":"","bytes":%d}}`, n, n),
			// Same value plus the same unknown extension field (in the
			// same case) in a different position.
			fmt.Sprintf(`{"log":{"bytes":%d,"future_field":1},"log":{"future_field":1,"bytes":%d}}`, n, n),
		} {
			dir := review3R4NewRun(t, good, manifest)
			if _, err := OpenRun(dir); err != nil {
				t.Errorf("OpenRun rejected an unambiguous equal valid duplicate: %v", err)
			}
		}
	})
	t.Run("unknown-signal-name-duplicate-stays-legal", func(t *testing.T) {
		dir := review3R4NewRun(t, good, fmt.Sprintf(`{"LOG":{"bytes":%d},"log":{"bytes":%d}}`, n, n))
		r, err := OpenRun(dir)
		if err != nil {
			t.Fatalf("OpenRun rejected an unknown signal key: %v", err)
		}
		if !r.sealed("log") {
			t.Error("the exact-name signal log is no longer sealed")
		}
	})
	t.Run("within-one-seal-duplicate-still-refused", func(t *testing.T) {
		dir := review3R4NewRun(t, good, fmt.Sprintf(`{"log":{"bytes":"bad","bytes":%d}}`, n))
		if _, err := OpenRun(dir); err == nil {
			t.Error("OpenRun accepted a within-one-seal conflicting duplicate")
		}
	})
	t.Run("malformed-manifest-still-reported-by-ordinary-decode", func(t *testing.T) {
		dir := review3R4NewRun(t, good, `{not json`)
		if _, err := OpenRun(dir); err == nil {
			t.Error("OpenRun accepted malformed JSON")
		}
	})
	t.Run("null-manifest-still-refused", func(t *testing.T) {
		dir := review3R4NewRun(t, good, `null`)
		if _, err := OpenRun(dir); err == nil || !strings.Contains(err.Error(), "invalid manifest") {
			t.Errorf("OpenRun with null manifest: err = %v, want the invalid-manifest refusal", err)
		}
	})
	t.Run("empty-manifest-still-valid", func(t *testing.T) {
		dir := review3R4NewRun(t, good, `{}`)
		if _, err := OpenRun(dir); err != nil {
			t.Errorf("OpenRun with {} manifest: %v (empty seal stays valid)", err)
		}
	})
}
