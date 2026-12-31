-- linked-crash-log.sql: expect nonempty
-- Review 5 R8: string-valued method assumption. The check.sh
-- --full-capture-petclinic raw-capture gate
-- (oracle/petclinic-method-types.jq) rejects a present non-null
-- non-string http.request.method on a petclinic SERVER /oups span
-- as unusable input (exit 2) before this check runs; on the
-- validated domain (JSON string or absent/null) this IS NOT NULL
-- predicate agrees with the upstream jq truthiness filter.
-- Query text unchanged.
SELECT s.trace_id, s.span_id, l.row_order
FROM spans s JOIN logs l
  ON s.trace_id = l.trace_id AND s.span_id = l.span_id
WHERE s.service = 'petclinic' AND l.service = 'petclinic'
  AND s.kind = 'SERVER' AND attr(s.attr, 'http.request.method') IS NOT NULL
  AND attr(s.attr, 'http.route') = '/oups' AND l.sev_num >= 17
