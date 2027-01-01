-- instance-change-unbound.sql - OpenObserve full-capture instance-change
-- control, UNBOUND variant (card 40 wave 1, doc/22-full-capture-port-spec.md
-- section D.2 design (b)).
--
-- Query text per spec section D.2(b): the reporting-to-audit edge query
-- WITHOUT the trace filter, so one execution returns every
-- reporting CLIENT -> audit SERVER edge in the run. The ON whitelist
-- requires trace_id equality, so a single SQL query cannot compare two
-- traces; this variant returns both edges and the harness compares the
-- two res('service.instance.id') values over the output rows (the
-- two-hop.jq pattern: save the output, compare with jq, IDs validated).
--
-- No ? placeholders (unbound - scans the whole run).
--
-- Run: testdata/full-capture/openobserve-incident.
-- Expected (independently computed with zstd -dc + jq, spec D.1/D.2(b),
-- re-verified for this wave): exactly 2 rows, in capture order of the
-- child (audit SERVER) span:
--   row 1 (healthy edge):  trace cda8be8a5e9227e20fc91e5632d04ff2,
--            parent 29222b37b6136cb1, child 2833756a198e2936,
--            instance 8accb7dbf099-38,
--            correlation dtel-healthy-2a414fd4a27262a061e464b726ad2af8
--   row 2 (recovery edge): trace 1d145c4559baadf6869a32b0ed04776a,
--            parent f483797e62f74aaf, child 8f0b32260631751d,
--            instance 8accb7dbf099-133,
--            correlation dtel-recovery-2a414fd4a27262a061e464b726ad2af8
-- The control asserts the two instance values DIFFER (8accb7dbf099-38
-- vs 8accb7dbf099-133 - the audit instance change) and that each row's
-- correlation matches its trace's requests.ndjson correlation_id.
--
-- Review 5 R5 (portable supplied runs): the query text is UNCHANGED
-- and the frozen direct/prepared tests keep pinning the exact two rows
-- above on the intact capture. The check.sh comparison
-- (oracle/instance-change-compare.jq) now filters the returned rows to
-- the healthy and recovery request traces BEFORE validating the
-- compared cells and counting candidate edges, so extra edges on
-- unrelated traces in a fresh variation neither fail the verdict nor
-- appear in its diagnostics; exactly one candidate edge per requested
-- phase is required.
SELECT p.trace_id, p.span_id, c.span_id,
       res(c.res, 'service.instance.id'), attr(c.attr, 'app.correlation_id')
FROM spans c JOIN spans p
  ON c.trace_id = p.trace_id AND c.parent_id = p.span_id
WHERE p.service = 'dotnet_demo-reporting-service' AND p.kind = 'CLIENT'
  AND c.service = 'dotnet_demo-audit-service' AND c.kind = 'SERVER'
