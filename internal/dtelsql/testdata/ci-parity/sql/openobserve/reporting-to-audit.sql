-- reporting-to-audit.sql - OpenObserve CI parity port (card 33,
-- doc/17 "OpenObserve: expected outage, correct attribution and
-- recovery").
--
-- Query text verbatim from doc/17-ci-examples-proposal.md; in the dtel
-- repository the proposal files it as
-- examples/openobserve/sql/reporting-to-audit.sql (NOT applied here:
-- /home/vlad/src/dtel is read-only for this card, see doc/18 ISSUE 13).
--
-- The client-to-server edge between the reporting service's HTTP
-- client span (p) and the audit service's server span (c), bound to
-- one request trace via the ? placeholder (--text on the CLI). On a
-- full capture the trace comes from requests.ndjson (exactly one
-- matching phase, never inferred from timestamp order); the saved
-- excerpt has no requests.ndjson, so the card-33 tests bind the two
-- known trace IDs directly.
--
-- Fixture: testdata/sealed-openobserve-outage.
-- Verified against the real data 2026-12-29 (matches the proposal):
--   healthy trace 9b2412039cb74fc062bda1c52504959f -> one edge
--     106d3748096d7a2d -> edcf04f5b517bbd8
--   outage  trace a8d4ef0127ffd8228c3b90bb2a2a63a9 -> no edge
-- The excerpt carries no service.instance.id / app.correlation_id
-- attributes, so both lookup columns read NULL here; correlation and
-- instance comparison need the full captures (doc/18 ISSUE 14).
SELECT p.trace_id, p.span_id, c.span_id,
       res(c.res, 'service.instance.id'), attr(c.attr, 'app.correlation_id')
FROM spans c JOIN spans p
  ON c.trace_id = p.trace_id AND c.parent_id = p.span_id
WHERE p.trace_id = ?
  AND p.service = 'dotnet_demo-reporting-service' AND p.kind = 'CLIENT'
  AND c.service = 'dotnet_demo-audit-service' AND c.kind = 'SERVER'
