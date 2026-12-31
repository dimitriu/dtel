-- failed-pet-write-naive-or.sql - conflicting-keys demonstration
-- counterpart (card 33, doc/17 "Test conflicting keys. An
-- unconditional OR could incorrectly match an obsolete field").
--
-- Same shape as failed-pet-write.sql but with UNCONDITIONAL ORs on
-- the operation and table keys: a span carrying BOTH the new key
-- (with a non-matching value) and the legacy key (with a matching
-- value) still matches here, while the controlled fallback in
-- failed-pet-write.sql correctly prefers the newer key and does not.
-- Used only by the negative control; never a gate.
SELECT trace_id, span_id, parent_id, duration_ns
FROM spans
WHERE service = 'petclinic' AND status = 'ERROR'
  AND (attr('db.system.name') IS NOT NULL
       OR attr('db.system') IS NOT NULL OR scope LIKE '%.jdbc')
  AND (attr('db.operation.name') = 'UPDATE'
       OR attr('db.operation') = 'UPDATE')
  AND (attr('db.collection.name') = 'pets'
       OR attr('db.sql.table') = 'pets')
