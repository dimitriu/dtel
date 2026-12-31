-- registration-parent-three-id.sql - DIAGNOSTIC variant of
-- registration-parent.sql (card 37, second-review wave D, review
-- ISSUE 18a).
--
-- Same server join and filters as the gate query; the projection
-- keeps all three IDs (trace, repository span, server span) for
-- human diagnosis of a broken edge. NOT a gate: its two "span_id"
-- labels are exactly the ambiguity ISSUE 18a removed from the gate
-- path, so oracle/two-hop.jq refuses this shape (duplicate labels).
-- Run it with `dtel-sql query` when diagnosing why the gate found no
-- shared key.
--
-- Fixture: testdata/sealed-petclinic-registration.
-- Expected on the excerpt: exactly one row
-- (f54f19233995d79255fc46486dd6451e, 7c6e6252280db161,
-- 52189747f3f223c2) - verified against the real data 2026-12-29.
SELECT r.trace_id, r.span_id, s.span_id
FROM spans r JOIN spans s
  ON r.trace_id = s.trace_id AND r.parent_id = s.span_id
WHERE r.service = 'petclinic' AND s.service = 'petclinic'
  AND r.name = 'OwnerRepository.saveAndFlush'
  AND s.kind = 'SERVER'
  AND attr(s.attr, 'http.request.method') = 'POST'
  AND attr(s.attr, 'http.route') = '/owners/{ownerId}/pets/new'
  AND attr_int(s.attr, 'http.response.status_code') = 200
