-- correlation-presence.sql - OpenObserve full-capture correlation
-- presence diagnostic (card 40 wave 1, doc/22-full-capture-port-spec.md
-- section D.3).
--
-- Query text per spec section D.3: every span carrying an
-- app.correlation_id attribute, projected with the correlation value.
-- Diagnostic + negative-control target (NC-1 removes one correlation
-- attribute and this count drops). No ? placeholders (unbound scan).
--
-- Runs and expected row counts (independently computed with
-- zstd -dc + jq, spec D.1/D.3, re-verified for this wave):
--   openobserve-incident   -> 5 rows (the D.1 list, capture order)
--   openobserve-baseline   -> 2 rows
--   openobserve-unsampled  -> 0 rows (no span signal at all; NEVER
--                             assert this with --require spans -
--                             spec section C: a required signal with
--                             zero rows is unusable evidence, exit 2)
--   petclinic-selected     -> 0 rows (no app.correlation_id attribute)
SELECT span_id, attr('app.correlation_id') FROM spans
WHERE attr('app.correlation_id') IS NOT NULL
