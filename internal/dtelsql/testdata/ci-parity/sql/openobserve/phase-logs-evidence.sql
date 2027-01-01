-- phase-logs-evidence.sql - R3 phase evidence (card 37, second-review
-- wave D, review-codex-2.txt R3).
--
-- Positive evidence that a bound request phase WAS captured: at least
-- one log row carries this trace ID. The harness runs this BEFORE
-- accepting any zero-row result for the phase (review R3: "For
-- unsampled runs require logs for that phase before accepting zero
-- spans"). Semantics at the harness level:
--   - query error or unusable evidence        -> exit 2
--   - zero rows (the phase is absent)         -> missing phase,
--     unusable input -> exit 2 (NOT a mismatch)
--   - rows present, phase captured            -> proceed; a later
--     witness that finds nothing is then a mismatch (exit 1)
-- Bound to one request trace via the ? placeholder (--text). On a
-- live run the trace comes from requests.ndjson (exactly one matching
-- phase, ci-helpers.jq phase_trace); on the saved excerpts the
-- checked-in case file (testdata/ci-parity/cases.conf) carries it.
--
-- Never use --nonempty on a bare SELECT COUNT(*) to prove presence:
-- COUNT(*) returns one row even at count zero. This query projects
-- the matching rows themselves.
SELECT trace_id, span_id, row_order
FROM logs
WHERE trace_id = ?
