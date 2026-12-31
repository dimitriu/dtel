-- registration-parent.sql - PetClinic CI parity port (card 33, doc/17
-- "Prove the relationship without a trace-wide join").
--
-- Query text verbatim from doc/17-ci-examples-proposal.md except the
-- PROJECTION, narrowed by card 37 (second-review wave D, review
-- ISSUE 18a): the gate projects just r.trace_id and r.span_id - the
-- repository span's identity - so the harness compares unambiguous
-- (trace_id, parent_id) against (trace_id, span_id) pairs. The old
-- three-column projection reported two labels both named "span_id"
-- with the same type; a swapped r/s projection was undetectable from
-- the metadata line and could produce a false true on a direct-to-
-- server write. The server join and all filters are UNCHANGED. The
-- three-ID projection remains available for diagnosis in
-- registration-parent-three-id.sql.
--
-- In the dtel repository the proposal files this as
-- examples/petclinic/sql/registration-parent.sql (NOT applied here:
-- /home/vlad/src/dtel is read-only, see doc/18 ISSUE 13).
--
-- The upper edge of the two-hop fixture: the
-- OwnerRepository.saveAndFlush span (r) joined to its SERVER parent
-- (s). The failed UPDATE span's own parent is the internal repository
-- span, so joining the update directly to the server would miss it.
--
-- Fixture: testdata/sealed-petclinic-registration.
-- Expected on the excerpt: exactly one row
-- (f54f19233995d79255fc46486dd6451e, 7c6e6252280db161) - the trace
-- and the repository span ID; the server span 52189747f3f223c2 is
-- visible through the diagnostic variant. Verified against the real
-- data 2026-12-29.
--
-- Pair with failed-pet-write.sql through oracle/two-hop.jq: the
-- harness validates unique expected labels, types, row widths and
-- well-formed compared IDs BEFORE comparing (trace_id, parent_id)
-- with (trace_id, span_id); malformed rows are harness errors and a
-- missing parent cannot be a witness. Two separate --nonempty checks
-- cannot prove the shared key. Covers exactly the two-hop fixture;
-- extra middleware spans can change depth (examples/petclinic/
-- dashboard.jq ancestry remains the general assertion).
SELECT r.trace_id, r.span_id
FROM spans r JOIN spans s
  ON r.trace_id = s.trace_id AND r.parent_id = s.span_id
WHERE r.service = 'petclinic' AND s.service = 'petclinic'
  AND r.name = 'OwnerRepository.saveAndFlush'
  AND s.kind = 'SERVER'
  AND attr(s.attr, 'http.request.method') = 'POST'
  AND attr(s.attr, 'http.route') = '/owners/{ownerId}/pets/new'
  AND attr_int(s.attr, 'http.response.status_code') = 200
