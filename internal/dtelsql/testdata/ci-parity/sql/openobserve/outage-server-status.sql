-- outage-server-status.sql - fixture-level analog of doc/17's
-- wrong-crash-status.sql (card 33). ADDITIONAL check, not verbatim
-- from the proposal: the proposal's wrong-crash-status.sql targets
-- the /oups route on the full PetClinic selected run, which cannot
-- be produced in this environment (doc/18 ISSUE 14) and whose route
-- does not exist in either saved excerpt. This file applies the same
-- assertion SHAPE to the OpenObserve outage trace so the "change 500
-- to 200" negative control has a fixture-level target.
--
-- Expect EMPTY on the outage trace: no server span may have a missing
-- or non-ERROR status, a missing status code, or a code other than
-- 500. Bound to one request trace via the ? placeholder (--text).
-- On the healthy trace this query returns a row (status UNSET,
-- code 200) - it is only meaningful for the outage trace, exactly
-- like wrong-crash-status.sql is only meaningful for /oups.
--
-- Fixture: testdata/sealed-openobserve-outage, outage trace
-- a8d4ef0127ffd8228c3b90bb2a2a63a9 (verified 2026-12-29: the one
-- SERVER span 7733093fb1b18d75 has status ERROR and code 500).
SELECT trace_id, span_id, status, attr_int('http.response.status_code')
FROM spans
WHERE trace_id = ?
  AND kind = 'SERVER'
  AND (status IS NULL OR status != 'ERROR'
       OR attr_int('http.response.status_code') IS NULL
       OR attr_int('http.response.status_code') != 500)
