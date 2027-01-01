-- error-log-links.sql - OpenObserve CI parity port (card 33, doc/17
-- "OpenObserve: expected outage, correct attribution and recovery").
--
-- Query text verbatim from doc/17-ci-examples-proposal.md; in the dtel
-- repository the proposal files it beside
-- examples/openobserve/dashboard.jq (NOT applied here:
-- /home/vlad/src/dtel is read-only for this card, see doc/18 ISSUE 13).
-- Reproduces the error-log half of dashboard.jq's log_links.
--
-- Fixture: testdata/sealed-openobserve-outage (imported from
-- /home/vlad/src/dtel/examples/openobserve/outage.ndjson).
-- Expected on the excerpt: four rows, all matched spans status ERROR,
-- one BuildReport, one call audit-service, two GET /reports/build
-- (verified against the real data 2026-12-29; matches the proposal).
-- ORDER BY l.row_order is part of the contract here (capture order).
--
-- Note (pinned by the card-33 tests): the outage trace contains FOUR
-- error spans but only ONE failed server operation (kind SERVER);
-- counting every error span as a failed request would inflate the
-- failure rate (examples/recipes.md says the same for both examples).
SELECT l.trace_id, l.span_id, l.row_order, s.name, s.status
FROM logs l JOIN spans s
  ON l.trace_id = s.trace_id AND l.span_id = s.span_id
WHERE l.sev_num >= 17
ORDER BY l.row_order
