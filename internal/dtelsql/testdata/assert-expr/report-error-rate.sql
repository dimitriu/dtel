-- Card 38 (doc/21-assertion-expressions-proposal.md): the error-rate
-- gate for one expected operation. Require at least two observations,
-- a known status on each, and at most the supplied whole percentage
-- of ERROR spans (bind the threshold with --int; the CALLER constrains
-- it to 0..100 - the CLI binds any int64 and the query compares
-- integer products, so equality at the boundary is allowed and no
-- rounding occurs). UNSET is a valid observation here.
--
-- Usage:
--   dtel-sql assert --require spans --empty --show 1 --int 5 \
--       -f testdata/assert-expr/report-error-rate.sql \
--       testdata/sealed-openobserve-outage
-- The excerpt deliberately violates the gate at 5 percent (exit 1,
-- one violation row, sample ["2","1"] on stderr) and passes at 50
-- percent (exit 0, equality allowed).
SELECT COUNT(*), COUNT(CASE WHEN status = 'ERROR' THEN 1 END)
FROM spans
WHERE service = 'dotnet_demo-reporting-service'
  AND kind = 'SERVER' AND name = 'GET /reports/build'
HAVING COUNT(*) < 2
    OR COUNT(CASE WHEN status IN ('UNSET', 'OK', 'ERROR')
                  THEN 1 END) != COUNT(*)
    OR COUNT(CASE WHEN status = 'ERROR' THEN 1 END) * 100
       > COUNT(*) * ?
