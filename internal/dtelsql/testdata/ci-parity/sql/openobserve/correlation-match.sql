-- correlation-match.sql - OpenObserve full-capture correlation control
-- (card 40 wave 1, doc/22-full-capture-port-spec.md section D.1/D-1).
--
-- Query text per spec section D.2 D-1; replaces verify.jq's
-- dependency_edge correlation arm (.downstream_correlation ==
-- $correlation). Same ON and service/kind restrictions as
-- reporting-to-audit.sql, plus the correlation equality filter on the
-- child (audit SERVER) span.
--
-- TWO ? placeholders, bound in order (repeat --text on the CLI):
--   1 = the phase trace id (from the run's requests.ndjson)
--   2 = the phase's correlation_id (from the same requests.ndjson line)
--
-- Run: testdata/full-capture/openobserve-incident.
-- Expected (independently computed with zstd -dc + jq, spec D.1/D.2,
-- re-verified for this wave):
--   healthy  trace cda8be8a5e9227e20fc91e5632d04ff2
--            + dtel-healthy-2a414fd4a27262a061e464b726ad2af8
--            -> 1 row: child span 2833756a198e2936
--   outage   trace f21dc6336d6d269b1b7b712675934bb2
--            + dtel-outage-2a414fd4a27262a061e464b726ad2af8
--            -> 0 rows (no audit spans exist on that trace; pair with
--            the phase-evidence check per R3 semantics)
--   recovery trace 1d145c4559baadf6869a32b0ed04776a
--            + dtel-recovery-2a414fd4a27262a061e464b726ad2af8
--            -> 1 row: child span 8f0b32260631751d
SELECT p.trace_id, p.span_id, c.span_id,
       res(c.res, 'service.instance.id'), attr(c.attr, 'app.correlation_id')
FROM spans c JOIN spans p
  ON c.trace_id = p.trace_id AND c.parent_id = p.span_id
WHERE p.trace_id = ?
  AND p.service = 'dotnet_demo-reporting-service' AND p.kind = 'CLIENT'
  AND c.service = 'dotnet_demo-audit-service' AND c.kind = 'SERVER'
  AND attr(c.attr, 'app.correlation_id') = ?
