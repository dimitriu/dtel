-- cross-service-edge.sql - OpenObserve negative check (card 33,
-- doc/17: "The specific edge query is insufficient to prove that no
-- cross-service edge exists. For that negative check keep the same
-- ON, filter by trace and p.service != c.service, and remove service
-- and kind restrictions").
--
-- Same ON as reporting-to-audit.sql but with the service and kind
-- restrictions removed and p.service != c.service added, so ANY
-- cross-service parent-child edge inside the bound trace surfaces.
-- Bound to one request trace via the ? placeholder (--text).
--
-- Fixture: testdata/sealed-openobserve-outage.
-- Verified against the real data 2026-12-29:
--   healthy trace 9b2412039cb74fc062bda1c52504959f -> one edge
--     (reporting CLIENT 106d3748096d7a2d -> audit SERVER
--      edcf04f5b517bbd8): positive control that the query can see
--      edges at all
--   outage  trace a8d4ef0127ffd8228c3b90bb2a2a63a9 -> empty: the
--     negative check the outage phase needs
-- Keep jq's missing-service checks where its NULL semantics differ
-- (doc/17). SEMANTICS ON MISSING SERVICE (card 37, review ISSUE 18b -
-- the earlier claim that jq and SQL agree here was WRONG): this SQL
-- comparison `p.service != c.service` never matches a NULL service on
-- either side (a NULL comparison is not true), while a raw jq
-- `$p.service != $c.service` DOES match a missing service
-- (null != "svc" is true). The independent oracles therefore guard
-- both services explicitly so all three legs agree on every input,
-- and the explicit service predicates of reporting-to-audit.sql stay
-- the separate service check. The missing-endpoint control (card-37
-- tests) pins the behavior on all legs.
SELECT p.trace_id, p.span_id, c.span_id, p.service, c.service
FROM spans c JOIN spans p
  ON c.trace_id = p.trace_id AND c.parent_id = p.span_id
WHERE p.trace_id = ?
  AND p.service != c.service
