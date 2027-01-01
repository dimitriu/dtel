-- outage-audit-link-witness.sql - R3 positive phase-bound witness
-- (card 37, second-review wave D, review-codex-2.txt R3): the
-- specific "call audit-service" error link of THIS request exists.
--
-- This is the scoped R3 companion of error-log-links.sql, which has
-- NO placeholder and therefore cannot be bound to a phase (the
-- review lists it separately for exactly that reason). error-log-links
-- stays in the harness as the all-links DIAGNOSTIC; this witness is
-- the phase-bound GATE evidence for the outage phase's error
-- attribution (verify.jq's outage requires an error log link with
-- operation "call audit-service" and span status ERROR).
--
-- Query shape per review R3: a logs-join-spans query bound to the
-- request trace, requiring an error-severity log (sev_num >= 17) whose
-- span is the call audit-service operation in ERROR.
--
-- Bound to one request trace via the ? placeholder (--text).
--
-- Fixture: testdata/sealed-openobserve-outage, outage trace
-- a8d4ef0127ffd8228c3b90bb2a2a63a9 -> exactly one row (log row_order
-- 8, span 0c6673520f09c0ee "Dependency dotnet_demo-audit-service
-- unreachable ..."; verified against the real data 2026-12-29).
-- Controls (pinned in the card-37 tests): detaching that one log
-- while the other errors remain makes this witness fail (exit 1)
-- while the unscoped error-log-links diagnostic still finds 3 rows;
-- binding the HEALTHY trace returns no row (its call audit-service
-- span is UNSET and has no error logs) - the witness is bound to the
-- phase, not to the operation name alone.
--
-- Semantics: a missing phase or malformed binding is unusable input
-- (harness exit 2); a well-formed request lacking this witness is a
-- mismatch (assert exit 1).
SELECT l.trace_id, l.span_id, l.row_order
FROM logs l JOIN spans s
  ON l.trace_id = s.trace_id AND l.span_id = s.span_id
WHERE l.trace_id = ? AND l.sev_num >= 17
  AND s.name = 'call audit-service' AND s.status = 'ERROR'
