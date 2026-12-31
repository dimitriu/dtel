-- failed-pet-write.sql - PetClinic CI parity port (card 33, doc/17
-- "PetClinic: a successful POST and an unsuccessful write").
--
-- Query text verbatim from doc/17-ci-examples-proposal.md; in the dtel
-- repository the proposal files it as examples/petclinic/sql/
-- failed-pet-write.sql (NOT applied here: /home/vlad/src/dtel is
-- read-only for this card, see doc/18 ISSUE 13).
--
-- Fixture: testdata/sealed-petclinic-registration (imported from
-- /home/vlad/src/dtel/examples/petclinic/registration.ndjson).
-- Expected on the excerpt: exactly one row, duration 98507530 ns
-- (verified against the real data 2026-12-29; matches the proposal).
--
-- The controlled fallbacks prefer the newer key names
-- (db.operation.name over db.operation, db.collection.name over
-- db.sql.table), matching examples/petclinic/dashboard.jq. The
-- db.system condition is a presence check (any key or a .jdbc scope),
-- also as in dashboard.jq's jdbc helper.
SELECT trace_id, span_id, parent_id, duration_ns
FROM spans
WHERE service = 'petclinic' AND status = 'ERROR'
  AND (attr('db.system.name') IS NOT NULL
       OR attr('db.system') IS NOT NULL OR scope LIKE '%.jdbc')
  AND (attr('db.operation.name') = 'UPDATE'
       OR (attr('db.operation.name') IS NULL
           AND attr('db.operation') = 'UPDATE'))
  AND (attr('db.collection.name') = 'pets'
       OR (attr('db.collection.name') IS NULL
           AND attr('db.sql.table') = 'pets'))
