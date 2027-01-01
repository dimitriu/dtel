-- outage-buildreport-witness.sql - R3 positive phase-bound witness
-- (card 37, second-review wave D, review-codex-2.txt R3): the
-- BuildReport operation of THIS request is in ERROR.
--
-- Why: verify.jq's outage phase requires an error span named
-- BuildReport (any(.error_spans[]; .name == "BuildReport")). The
-- negative outage checks find nothing when the operation is missing,
-- so the phase needs this positive witness bound to the same trace
-- before their empty results are meaningful.
--
-- Bound to one request trace via the ? placeholder (--text).
--
-- Fixture: testdata/sealed-openobserve-outage, outage trace
-- a8d4ef0127ffd8228c3b90bb2a2a63a9 -> exactly one row (span
-- f8f92e1d1a5364a6, BuildReport, INTERNAL, ERROR; verified against
-- the real data 2026-12-29). The healthy trace's BuildReport span is
-- status OK, so binding the healthy trace here returns no row - the
-- witness is phase-specific, not operation-specific alone.
--
-- Semantics: a missing phase or malformed binding is unusable input
-- (harness exit 2); a well-formed request lacking this witness is a
-- mismatch (assert exit 1).
SELECT trace_id, span_id, name, status
FROM spans
WHERE trace_id = ?
  AND name = 'BuildReport'
  AND status = 'ERROR'
