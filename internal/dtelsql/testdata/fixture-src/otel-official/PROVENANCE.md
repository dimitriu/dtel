# otel-official/ - official OTLP JSON example requests (card 20)

Inputs for the OTLP round-trip conformance fixture
`testdata/sealed-otel-official/`. Every file holds exactly ONE OTLP
JSON export request (dtel write accepts one request per input file;
repeated -f flags merge all inputs into ONE run, the card-6 pattern).

## Verbatim official sources (byte-identical, verified with cmp on
## 2026-12-29)

| File | Source |
|---|---|
| spec-traces.json | /home/vlad/src/opentelemetry-specification (rev 18676f9e12d37956f73c553b171bdf0bc9d5e5d4), specification/protocol/file-exporter.md line 93 - first request of the traces example block (lines 93-96; the other three lines are near-identical variants differing only in event/span timestamps and are not captured) |
| spec-metrics.json | same clone, file-exporter.md line 102 - first request of the metrics example block (lines 102-105) |
| spec-logs.json | same clone, file-exporter.md line 111 - first request of the logs example block (lines 111-114) |
| proto-traces.json | https://raw.githubusercontent.com/open-telemetry/opentelemetry-proto/main/examples/trace.json (upstream main rev 0373fe874d44dc914aff4d7e9bc1e064d4a10a50, fetched 2026-12-29) |
| proto-metrics.json | .../examples/metrics.json, same rev and fetch date |
| proto-logs.json | .../examples/logs.json, same rev and fetch date |

## Capture-status notes (verified empirically 2026-12-29 with
## /home/vlad/src/dtel/dtel v0.1.5-0.20261229002302-b69121d5e1be)

- spec-traces.json is NOT capturable: every span in the official
  traces example carries empty traceId/spanId, and dtel rejects the
  whole request ("OTLP span requires trace_id and span_id", exit 2,
  capture "incomplete" - doc/10 sec 4.4). It is kept here verbatim as
  the provenance reference; the traces round trip runs against
  spec-traces-augmented.json (same request with valid IDs) and
  proto-traces.json instead.
- All other verbatim files are captured as-is.

## Augmented files (additions over the official requests, logged per
## the card-20 brief; every addition is listed here)

- spec-logs-augmented.json - structure mirrors spec-logs.json
  (resource-attr, scopeLogs, app/instance_num/env attribute shapes).
  Additions: resource attributes service.name="official-svc" and
  host.name="official-host" (semconv registry names, for the
  attribute-name fidelity oracle); scope name "official.scope" (the
  official example has "scope":{}); record 1 keeps the official
  traceId/spanId values and adds observedTimeUnixNano
  "1581452774000000999" (distinct from timeUnixNano, to pin that
  dtel drops it when timeUnixNano is present), severityNumber 17,
  eventName "checkout.failed" and the semconv attribute
  http.response.status_code (intValue "500"); record 2 carries ONLY
  observedTimeUnixNano "1581452774000000002" (pins the dtel
  ts_source="observed" fallback, deterministic because the value
  comes from the input) with severityNumber 0 (dtel omits sev_num);
  record 3 has severityNumber 9 without severityText and a
  kvlistValue body. All timestamps use the distinct base
  1581452774000000xxx so no row collides with the verbatim inputs.
- spec-traces-augmented.json - mirrors spec-traces.json line 93
  (operationA/operationB names, official start/end timestamps,
  official events/links/dropped*Count fields kept verbatim so the
  round-trip test can assert their absence). Addions: valid hex
  traceId/spanId (REQUIRED - dtel rejects the official empty IDs;
  traceId "0804020100000000000000000000000A", spanIds
  "0102040800000001".."0102040800000007"); parentSpanId on
  operationB (official had empty) for parent_id coverage; kind
  values covering the full enum 0,1,2,3,4,5 plus one span with no
  kind field (dtel default); status codes 2 (operationA, official),
  0 via "status":{} (operationB, official) and explicit code 0, 1
  with message, and absent status; scope name "official.scope";
  resource attribute service.name; span attribute
  http.response.status_code (semconv); marker fields for the
  absence assertions: traceState "ts-marker-value", flags 1, event
  name "evt-marker" and link traceId "...0B" on the kind-consumer
  span. Extra spans use distinct timestamps
  (1581452772000000400+ / 1581452773000000800+).
- spec-metrics-augmented.json - mirrors spec-metrics.json line 102
  (resource-attr, label-1/env attribute shapes, sum with
  aggregationTemporality 2 + isMonotonic true). Additions: metric
  "counter-big" with asInt "9007199254740993" (above 2^53) and a
  description field (absence marker; dtel drops descriptions);
  gauge "gauge-ratio" with asDouble 42.5 (JSON number), asDouble
  "NaN"/"Infinity"/"-Infinity" (proto3 JSON non-finite doubles ->
  dtel val strings "NaN"/"+Inf"/"-Inf" -> val_text) and the semconv
  point attribute http.response.status_code; sum "counter-delta"
  with aggregationTemporality 1 (delta) and isMonotonic false.
  Scope name "official.scope"; resource attribute service.name.
  Timestamps use the distinct base 1581452774000000xxx.
- spec-logs-zero-time.json - card 25 addition (2026-12-29), logged
  here per the augmentation rule. One log record with
  timeUnixNano "0" and observedTimeUnixNano "1581452774000000004"
  (distinct base, continuing the augmented sequence), severityText
  INFO, eventName "zero.time.fallback", a string body and an app
  attribute; resource service.name/host.name and scope name mirror
  spec-logs-augmented.json. Purpose: pin that a ZERO timeUnixNano is
  unset for dtel exactly like an absent one - verified empirically
  against the installed binary (v0.1.5-0.20261229002302-b69121d5e1be):
  the record is stored with ts = the observed value and
  ts_source="observed"; with no observed value dtel would substitute
  receiver time (ts_source="receipt", non-deterministic), which is
  why no such record is captured. Captured immediately after
  proto-logs.json (the last logs input) so every pre-existing
  fixture line keeps its position and the new line is appended at
  the end of logs.ndjson.zst.

## Capture command (run from the repo root; deterministic - every
## timestamp and id comes from the input files, no clock or randomness)

  tmp=$(mktemp -d)
  dtel --store "$tmp/store" write --format otlp-json \
      -f testdata/fixture-src/otel-official/spec-logs.json \
      -f testdata/fixture-src/otel-official/spec-logs-augmented.json \
      -f testdata/fixture-src/otel-official/proto-logs.json \
      -f testdata/fixture-src/otel-official/spec-logs-zero-time.json \
      -f testdata/fixture-src/otel-official/spec-traces-augmented.json \
      -f testdata/fixture-src/otel-official/proto-traces.json \
      -f testdata/fixture-src/otel-official/spec-metrics.json \
      -f testdata/fixture-src/otel-official/spec-metrics-augmented.json \
      -f testdata/fixture-src/otel-official/proto-metrics.json \
      --report-file "$tmp/report.json"
  cp -r "$tmp/store/<run-id>" testdata/sealed-otel-official

(spec-traces.json is deliberately absent from the -f list: dtel
rejects it, see above.) Expected report.json counts: 7 logs
(2 spec + 3 augmented + 1 proto + 1 zero-time), 8 spans
(7 augmented + 1 proto), 14 metrics (4 spec + 6 augmented + 4 proto),
capture "complete".
The run directory was copied verbatim and renamed, like the other
fixtures; report.json's "directory" field still points at the
scratch path and its timestamps are wall-clock (the .ndjson.zst
payloads and manifest.json are byte-deterministic given these
inputs).
