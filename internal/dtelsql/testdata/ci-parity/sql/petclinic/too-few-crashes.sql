-- too-few-crashes.sql: expect empty
-- Review 5 R8: string-valued method assumption. The check.sh
-- --full-capture-petclinic raw-capture gate
-- (oracle/petclinic-method-types.jq) rejects a present non-null
-- non-string http.request.method on a petclinic SERVER /oups span
-- as unusable input (exit 2) before this check runs; on the
-- validated domain (JSON string or absent/null) this IS NOT NULL
-- predicate agrees with the upstream jq truthiness filter.
-- Query text unchanged.
SELECT COUNT(*) FROM spans
WHERE service = 'petclinic' AND kind = 'SERVER'
  AND attr('http.request.method') IS NOT NULL
  AND attr('http.route') = '/oups'
HAVING COUNT(*) < 2
