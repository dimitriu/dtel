# ci-helpers.jq - shared jq library for the card-33 CI parity
# comparison (doc/17 "Include a shared jq-library comparison").
#
# Helpers extracted from the dtel example jq files (read-only
# reference, dtel 54a26a4), following the pattern of
# examples/panels.jq: small named filters over v1 rows, composed by
# the caller. shared-lib-check.jq uses these to recompute what the
# ported SQL checks compute, so SQL is compared against the readable
# jq version too, not only against the independent oracles.
#
# Sources:
#   span_key, chrono      - examples/petclinic/dashboard.jq
#                           (span_key, chrono) and examples/panels.jq
#                           (time_key; chrono is the same idea)
#   jdbc                  - examples/petclinic/dashboard.jq (jdbc)
#   db_operation,
#   db_table              - examples/petclinic/dashboard.jq
#                           (database_errors operation/table)
#   error_log             - examples/openobserve/dashboard.jq
#   phase_trace           - examples/openobserve/dashboard.jq (phases)
#                           + verify.jq request binding, and doc/17's
#                           requests.ndjson harness
#
# usage: jq -L <this dir> -s 'include "ci-helpers"; ...' rows.ndjson

# Span identity key as text, so no ID passes through floating point
# (petclinic/dashboard.jq span_key; panels.jq failed_traces joins on
# trace first, then span ID inside each trace).
def span_key: [.trace_id, .span_id] | @json;

# Digit-safe ordering key for decimal-string timestamps: compare
# length first, then lexicographically (petclinic/dashboard.jq chrono;
# panels.jq time_key handles the signed case the same way).
def chrono: [(.ts | length), .ts];

# Database-span presence: any of the new key, the legacy key or a
# .jdbc scope marks a database span (petclinic/dashboard.jq jdbc).
# Presence only - an unconditional OR is correct here, unlike the
# value fallbacks below.
def jdbc:
  select(.attr["db.system.name"] or .attr["db.system"] or
    ((.scope // "") | endswith(".jdbc")));

# Operation fallback (petclinic/dashboard.jq database_errors):
# prefer the new key, fall back to the legacy one only when the new
# key is absent. jq's // also falls back on false and null; the SQL
# controlled fallback falls back only on NULL (absent or JSON null) -
# the two agree on every row of both saved excerpts; a boolean false
# under these keys would differ (flagged in doc/19).
def db_operation: .attr["db.operation.name"] // .attr["db.operation"] // "(unknown)";
def db_table: .attr["db.collection.name"] // .attr["db.sql.table"];

# Error log threshold (openobserve/dashboard.jq error_log).
def error_log: (.sev_num // 0) >= 17;

# Phase selection (doc/17: "Read it from requests.ndjson, require
# exactly one matching phase and bind the value as --text. Never
# infer the phase from timestamp order."). Card 37 (review ISSUE 17):
# the old helper could silently yield NO value on a bad string (the
# trailing select() filtered it out with no error); every failure
# mode is now an EXPLICIT jq error (exit 5), which the harness maps
# to its own exit 2 with the original reason:
#   - no matching request for the phase      -> error
#   - more than one matching request         -> error
#   - trace_id missing, not a string, not 32 lowercase hex, or the
#     all-zero ID                              -> error
# Unit cases for empty, duplicate and malformed phase inputs live in
# the card-37 tests (port_card37_test.go) and the review-3 R5 tests
# (review3_r5_test.go).

# phase_request returns the one matching request object (the same
# exactly-one validation); phase_trace and phase_binding build the
# validated ID bindings on top of it.
def phase_request($requests; $phase):
  [$requests[] | select(.phase == $phase)] as $m
  | if ($m | length) == 0 then
      error("phase \($phase): no matching request in requests.ndjson")
    elif ($m | length) > 1 then
      error("phase \($phase): \($m | length) matching requests, expected exactly one")
    else
      $m[0]
    end;

# Control-character validation for every value rendered through the
# shell handoff. C0 is U+0000..U+001F, DEL is U+007F and C1 is
# U+0080..U+009F. explode compares Unicode codepoints, so this covers
# NUL, ESC, tab, LF, CR and the complete C0/DEL/C1 ranges without a
# regular-expression anchor or an escaping convention. Ordinary
# backslashes (U+005C) are deliberately allowed and pass through
# unchanged. Error messages name only the field, never its value.
def has_control_chars:
  any(explode[]; . <= 31 or (. >= 127 and . <= 159));

def strict_rendered($what):
  if type != "string" then
    error("\($what) is not a string")
  elif has_control_chars then
    error("malformed \($what) (control characters are not allowed)")
  else .
  end;

# Validate an array of fields immediately before the caller renders it.
# The final map is intentional defense in depth: every rendered field
# is checked inside jq, and the literal join performs no backslash or
# control-character escaping.
def validated_tab_fields:
  map(strict_rendered("derived field"));

# Convenience form for jq-only callers; check.sh spells out the same
# validated_tab_fields | join("\t") pipeline at its shell boundary.
def render_tab_row:
  validated_tab_fields | join("\t");

# Strict ID validator (review 3 R5, ISSUE 28; tightened by review 4
# R2, ISSUE 38; unified by ISSUE 32) - the ONE canonical definition,
# shared across the jq helpers. two-hop.jq carries NO definition of
# its own: it reaches this one through include "ci-helpers", so every
# two-hop invocation (check.sh and every Go test) must pass -L with
# the ABSOLUTE oracle directory (jq 1.8.2 resolves include only via
# -L or the caller CWD; JQ_LIBRARY_PATH is not honored).
# TestReview4R2SingleStrictIDConformity pins the single definition.
#
# The input must be a string of EXACTLY $len lowercase hex characters
# and nonzero. On success the value passes through unchanged; on
# failure the error names only the field ($what) and the expected
# shape - NEVER the value itself, so malformed evidence stays private.
#
# Review 4 R2 (ISSUE 38): the old test("^[0-9a-f]+$") accepted the
# position before a FINAL NEWLINE (jq's $ anchor), so the string
# "123456789012345\n" (15 hex digits plus a JSON newline escape,
# length 16) passed strict_id(16; "span_id") unchanged with exit 0
# and could witness the two-hop gate. The rejection is now
# test("[^0-9a-f]") - ANY nonhex character anywhere - alongside the
# length check, and the all-zero test is anchor-free as well, so no
# anchor boundary can hide a character again.
def strict_id($len; $what):
  if type != "string" then
    error("\($what) is not a string (expected \($len) lowercase hex characters)")
  elif (length != $len) or test("[^0-9a-f]") or has_control_chars then
    error("malformed \($what) (expected \($len) lowercase hex characters, nonzero)")
  elif (test("[^0]") | not) then
    error("\($what) is the all-zero ID (invalid)")
  else .
  end;

def phase_trace($requests; $phase):
  phase_request($requests; $phase) as $r
  | try ($r.trace_id | strict_id(32; "trace_id"))
    catch ("phase \($phase): \(.)" | error);

# phase_binding returns [trace_id, span_id] for the one matching
# request, with BOTH ID types validated inside jq BEFORE anything
# renders them (review 3 R5: an unvalidated ID must never reach the
# shell - a numeric span_id used to pass through as plausible text).
# check.sh --live renders the pair with validated_tab_fields and a
# literal join only after this filter has accepted both IDs.
def phase_binding($requests; $phase):
  phase_request($requests; $phase) as $r
  | (try ($r.trace_id | strict_id(32; "trace_id"))
     catch ("phase \($phase): \(.)" | error)) as $t
  | (try ($r.span_id | strict_id(16; "span_id"))
     catch ("phase \($phase): \(.)" | error)) as $s
  | [$t, $s];

# ---------------------------------------------------------------------------
# Card 40 wave 2 (doc/22-full-capture-port-spec.md section B.2.2b/e): the
# ALL-PHASES derivation helper for the check.sh full-capture mode matrix.
# strict_id, phase_request, phase_trace and phase_binding above retain
# the review 3 R5 / review 4 R2 rules; the definitions below add the
# all-phases derivation and shared rendering validation on top of them.
# ---------------------------------------------------------------------------

# strict_phase_name - a phase-name token safe to render: a nonempty
# string of at most 64 lowercase alnum/dash characters. Validated
# BEFORE any phase name is rendered or compared; the error names only
# the expected shape, never the value (the strict_id discipline).
def strict_phase_name:
  if type != "string" then
    error("phase name is not a string (expected 1-64 lowercase alnum or dash characters)")
  elif (length == 0) or (length > 64) or test("[^a-z0-9-]") or has_control_chars then
    error("malformed phase name (expected 1-64 lowercase alnum or dash characters)")
  else . end;

# strict_correlation_id - a correlation_id token safe to render through
# validated_tab_fields and a literal join, and to bind as --text: a
# nonempty string of at most 128 characters with no C0, DEL or C1
# control character anywhere, so
# it can never forge extra fields or lines. Ordinary backslashes are
# allowed and remain byte-exact. Validated BEFORE rendering; the error
# names only the expected shape, never the value.
def strict_correlation_id:
  if type != "string" then
    error("correlation_id is not a string (expected a nonempty string of at most 128 characters with no control characters)")
  elif (length == 0) or (length > 128) or has_control_chars then
    error("malformed correlation_id (expected a nonempty string of at most 128 characters with no control characters)")
  else . end;

# Duplicate detection for the small request-binding arrays. This uses
# direct equality only: no unique or sorted array is compared with the
# expected phase list, and the original order remains untouched.
def has_duplicate_values:
  . as $values
  | any($values[]; . as $value | ($values | map(select(. == $value)) | length) > 1);

# phase_bindings_all($requests; $phases) - derive ALL phase bindings of
# a full-capture run from its slurped requests.ndjson ($requests) for
# the mode's expected phase list ($phases, a JSON array such as
# ["healthy","outage","recovery"]).
#
# Returns one [phase, trace_id, span_id, correlation_id] array per
# expected phase, in $phases order; the caller renders each with
# validated_tab_fields and a literal join ONLY after every value has
# been validated here.
# Exactly one matching request per phase name (phase_request), both IDs
# validated with the ONE canonical strict_id before anything renders,
# the correlation_id validated as a safe token - never inferred from
# timestamp order (doc/17), never defaulted from a case file.
#
# The phase list is treated STRUCTURALLY and ORDER-SENSITIVELY per mode
# (spec B.2.2e): the actual request phase array must equal $phases
# directly, in the same order. A missing, extra, reordered or duplicate
# phase is UNUSABLE INPUT - an explicit jq error (exit 5), which
# check.sh maps to its own exit 2 with the original reason - never a
# mismatch. Every request line must be an object with a valid phase-name
# token. Trace IDs must also be distinct across the derived bindings;
# that check runs only after every ID and correlation value validates.
# Error messages never echo an unvalidated value: only validated phase
# names and the caller-supplied expected list may appear in a message.
def phase_bindings_all($requests; $phases):
  if ($requests | type) != "array" or ($requests | length) == 0 then
    error("requests.ndjson is empty (no phase requests to bind)")
  else . end
  | ([ $requests[]
       | if type == "object" then (.phase | strict_phase_name)
         else error("requests.ndjson line is not an object with a phase name")
         end
     ]) as $actual
  | (if ($actual | has_duplicate_values) then
       error("requests.ndjson carries a duplicate phase name (each phase must appear exactly once)")
     elif $actual != $phases then
       # Compare the actual ordered array DIRECTLY. In particular, do
       # not unique or sort either side: reversing request lines is
       # unusable evidence even when the phase set is otherwise right.
       # Compact on purpose: the harness forwards this reason through a
       # 200-byte bounded line (review 3 R5), so the essential content
       # (both phase lists) must fit inside the bound even for the
       # longest run path.
       error("phase list mismatch: got \($actual | tostring), mode expects \($phases | tostring) (unusable input, not a mismatch)")
     else . end)
  | [ $phases[] as $p
      | phase_request($requests; $p) as $r
      | (try ($r.trace_id | strict_id(32; "trace_id"))
         catch ("phase \($p): \(.)" | error)) as $t
      | (try ($r.span_id | strict_id(16; "span_id"))
         catch ("phase \($p): \(.)" | error)) as $s
      | (try ($r.correlation_id | strict_correlation_id)
         catch ("phase \($p): \(.)" | error)) as $c
      | [$p, $t, $s, $c]
    ] as $bindings
  | if ([$bindings[] | .[1]] | has_duplicate_values) then
      error("requests.ndjson reuses a trace_id across phase bindings (each phase must have a distinct trace)")
    else
      $bindings
    end;
