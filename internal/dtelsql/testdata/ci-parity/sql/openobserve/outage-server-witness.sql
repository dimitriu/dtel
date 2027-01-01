-- outage-server-witness.sql - R3 positive phase-bound witness (card
-- 37, second-review wave D, review-codex-2.txt R3): the reporting
-- SERVICE's SERVER span for THIS request exists.
--
-- Why: outage-server-status.sql is a NEGATIVE check (--empty). It
-- finds no violations when its target is missing, so without a
-- positive witness the outage assertions can pass with the outage
-- server removed entirely (the review's CI-gate blocker). This
-- witness is bound to the SAME phase as that negative and must find
-- the server span before the negative's empty result means anything.
--
-- Bind order (two placeholders):
--   1. --text <request trace ID>
--   2. --text <recorded request span ID> - on a live capture this is
--      the request's span ID from requests.ndjson; on the saved
--      excerpt the checked-in case file carries the known outage
--      server span (7733093fb1b18d75). Binding the recorded span ID
--      as well as the trace is what makes the witness specific to
--      THIS request and not to any server span in the trace.
--
-- Fixture: testdata/sealed-openobserve-outage, outage trace
-- a8d4ef0127ffd8228c3b90bb2a2a63a9 -> exactly one row (span
-- 7733093fb1b18d75, GET /reports/build, SERVER, ERROR, code 500;
-- verified against the real data 2026-12-29).
--
-- Semantics: a missing phase or malformed binding is unusable input
-- (harness exit 2, via phase-logs-evidence.sql); a well-formed
-- request lacking this witness is a mismatch (assert exit 1).
-- Presence only: the status/code correctness of the server span is
-- outage-server-status.sql's own negative check.
SELECT trace_id, span_id, status, attr_int('http.response.status_code')
FROM spans
WHERE trace_id = ? AND span_id = ?
  AND kind = 'SERVER'
  AND service = 'dotnet_demo-reporting-service'
