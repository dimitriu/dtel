# Test fixtures

## sealed-logs-spans-metrics/

A real sealed run directory produced by the dtel binary
(/home/vlad/src/dtel/dtel, v0.1.5-0.20261229002302-b69121d5e1be) on
2026-12-29; not hand-written. The run directory was copied verbatim
from the scratch store and only renamed (original random hex name:
b47c13d0dd0eb9afd1b13580efc84bdf).

Provenance command, run in a scratch dir with the three OTLP JSON
requests from fixture-src/ (one signal array per request, because
dtel's ReadJSON accepts a single signal array per input; repeated -f
flags append all inputs into ONE run):

  dtel --store "$tmp/store" write --format otlp-json \
      -f logs.json -f spans.json -f metrics.json \
      --report-file "$tmp/report.json"

Contents (report.json counts): 3 logs, 2 spans, 4 metrics; capture
"complete"; manifest.json present (sealed).

- logs: ERROR/INFO rows for service "checkout"; the first carries
  attribute attempt=9007199254740993 (integer above 2^53, exercises
  json.Number round-trip) and trace_id/span_id.
- spans: "charge" (kind SERVER, status ERROR, status_message,
  duration_ns "4900") and "refund" (kind INTERNAL, status OK,
  parent_id set).
- metrics: gauge "orders" with val="9007199254740993" (int point, val
  as string), sum "payments.total" with val=42.5 (double point,
  monotonic, cumulative), gauge "conversion.ratio" with val="NaN"
  (non-finite double as string), histogram "payment.duration" with
  count/bucketCounts/explicitBounds (distribution object). This
  covers the val_int / val_double / val_text cases of card 10.

Note: report.json's "directory" field still points at the original
scratch path; the directory was renamed when copied here. The same
caveat applies to the three fixtures below.

## sealed-multiframe-logs/ (card 16)

A real sealed run produced by the dtel binary on 2026-12-29 from the
OTLP JSON requests in fixture-src/multiframe-logs/ (written by the
deterministic generator fixture-src/gen/main.go). Copied verbatim and
renamed (original random hex name:
25e88ccec487ba78b18ac19c00c3ff9d).

Contents (report.json counts): 1500 logs, no spans, no metrics;
capture "complete"; manifest.json present (sealed). logs.ndjson.zst
spans 9 zstd frames, 531 KiB uncompressed / 33.9 KiB compressed
(verified with `zstd -l`), satisfying card 16's multi-frame
requirement.

- 3 services (checkout, payments, inventory), 500 rows each, one
  request file per service; repeated -f flags merged them into one
  run. Severities cycle INFO/WARN/ERROR with severity numbers.
- Every 2nd row carries trace_id/span_id; the rest are logs without
  trace_id. Every 5th row has no attributes (empty attr object).
  Every 13th carries the integer attribute big=9007199254740993
  (above 2^53).
- Bodies are 110-150 chars of varied ASCII; every 7th contains a
  comma and every 11th a double quote, so the dtel csv oracle output
  exercises CSV quoting. All ts values are unique 19-digit decimals.

Provenance commands, run from the repo root:

  go run testdata/fixture-src/gen/main.go -out testdata/fixture-src
  tmp=$(mktemp -d)
  dtel --store "$tmp/store" write --format otlp-json \
      -f testdata/fixture-src/multiframe-logs/logs-checkout.json \
      -f testdata/fixture-src/multiframe-logs/logs-payments.json \
      -f testdata/fixture-src/multiframe-logs/logs-inventory.json \
      --report-file "$tmp/report.json"
  cp -r "$tmp/store/<run-id>" testdata/sealed-multiframe-logs

Re-running the commands above reproduces logs.ndjson.zst byte for
byte (verified 2026-12-29 by diffing the decompressed rows).

## sealed-varied-spans-metrics/ (card 16)

A real sealed run produced by the dtel binary on 2026-12-29 from
fixture-src/varied-spans-metrics/ (generator-written). Copied verbatim
and renamed (original random hex name:
4f903230009def66dc4591d7a673b17d).

Contents (report.json counts): 15 spans, 10 metrics; capture
"complete"; sealed.

- spans: 2 services (checkout 10, payments 5); kinds cycle
  SERVER/CLIENT/INTERNAL/PRODUCER/CONSUMER, statuses cycle
  OK/ERROR/UNSET; every 3rd span has a parent_id; ERROR spans carry a
  status message; every 4th has no attributes. All ts and span ids
  are unique (the first generation reused one start-time base for
  both services and produced cross-service ts ties; the generator
  now gives each service its own base).
- metrics: 2 services in one request (two resourceMetrics entries);
  gauge int "orders" val="9007199254740993" (above 2^53), gauge
  double "payment.ratio" 42.5, sum "payments.total" monotonic
  cumulative, sum "refunds.count" non-monotonic delta, histogram
  "payment.duration" with an exemplar, gauge "conversion.ratio"
  NaN, gauge "queue.depth" with flags=1 and an exemplar, plus
  payments-service fee.ratio / fees.total / fee.duration. All point
  ts values and metric names are unique.

Provenance commands, run from the repo root:

  go run testdata/fixture-src/gen/main.go -out testdata/fixture-src
  tmp=$(mktemp -d)
  dtel --store "$tmp/store" write --format otlp-json \
      -f testdata/fixture-src/varied-spans-metrics/spans-checkout.json \
      -f testdata/fixture-src/varied-spans-metrics/spans-payments.json \
      -f testdata/fixture-src/varied-spans-metrics/metrics.json \
      --report-file "$tmp/report.json"
  cp -r "$tmp/store/<run-id>" testdata/sealed-varied-spans-metrics

## sealed-edge-values/ (card 16)

A real sealed run produced by the dtel binary on 2026-12-29 from
fixture-src/edge-values/ (generator-written). Copied verbatim and
renamed (original random hex name:
4eb3f97da286921243ebe0dc5b64704d).

Contents (report.json counts): 4 logs, 3 spans, 7 metrics; capture
"complete"; sealed. Edge values required by card 16:

- logs: integer attribute big=9223372036854775807 (max int64, above
  2^53) and attempt=9007199254740993; empty res {} (resource with no
  attributes) and empty attr {}; a log without trace_id; a log
  without severity; a numeric log body 9007199254740993 (above 2^53);
  a body containing a newline, a comma and double quotes.
- spans: kind UNSPECIFIED with status UNSET and empty res/attr; an
  ERROR span with status_message and parent_id; an OK INTERNAL span.
- metrics: an integral double point (val 42, a JSON number - must
  type as val_double with val_int NULL), an int point at max int64,
  +Inf/-Inf/NaN points (val_text), a histogram with empty res/attr
  (all val_* NULL), a monotonic delta sum with a point attribute.

Provenance commands, run from the repo root:

  go run testdata/fixture-src/gen/main.go -out testdata/fixture-src
  tmp=$(mktemp -d)
  dtel --store "$tmp/store" write --format otlp-json \
      -f testdata/fixture-src/edge-values/logs.json \
      -f testdata/fixture-src/edge-values/spans.json \
      -f testdata/fixture-src/edge-values/metrics.json \
      --report-file "$tmp/report.json"
  cp -r "$tmp/store/<run-id>" testdata/sealed-edge-values

## sealed-otel-fields/ (card 19)

A real sealed run produced by the dtel binary on 2026-12-29 from
fixture-src/otel-fields/ (generator-written, the fourth generator
set added by card 19; the three card-16 sets are unchanged and
re-run byte-identical). Copied verbatim and renamed (original random
hex name: e2db7ecfe01b6e19ff9bc090896debdc).

Contents (report.json counts): 4 logs, 3 spans, 2 metrics; capture
"complete"; sealed. One service ("otel-svc") per signal. Carries the
OTel fields card 19 exposes as new columns (decision 7), each present
on some rows and absent on others:

- logs: eventName -> name ("payment.failed", "only.name"; absent on
  the other two rows), severityNumber -> sev_num (17 and 9; the row
  with severityNumber 0 has sev_num omitted by dtel and reads NULL;
  one row has no severity at all), scope name -> scope ("otel-scope"
  on three rows; the fourth sits in a scopeLogs entry without a
  scope and reads NULL).
- spans: status.message -> status_message ("bad things" on the ERROR
  span; absent on the OK and UNSET spans), scope ("otel-scope" on two
  spans; the third sits in a scopeSpans entry without a scope).
- metrics: scope ("otel-scope" on otel.gauge; otel.noscope sits in a
  scopeMetrics entry without a scope).

Provenance commands, run from the repo root:

  go run testdata/fixture-src/gen/main.go -out testdata/fixture-src
  tmp=$(mktemp -d)
  dtel --store "$tmp/store" write --format otlp-json \
      -f testdata/fixture-src/otel-fields/logs.json \
      -f testdata/fixture-src/otel-fields/spans.json \
      -f testdata/fixture-src/otel-fields/metrics.json \
      --report-file "$tmp/report.json"
  cp -r "$tmp/store/<run-id>" testdata/sealed-otel-fields

Re-running the commands above reproduces every .ndjson.zst and
manifest.json byte for byte (verified 2026-12-29 by running the
import twice and comparing with cmp; only the random run directory
name and report.json's timestamps differ).

## sealed-otel-official/ (card 20, zero-time case added by card 25)

A real sealed run produced by the dtel binary on 2026-12-29 from the
OFFICIAL OTLP JSON example requests in fixture-src/otel-official/
(verbatim sources plus logged augmentations; see that directory's
PROVENANCE.md for sources, augmentations and the capture command).
Copied verbatim and renamed (original random hex name:
5b5f3287e60f70d1dda5de5757034ba5; the pre-card-25 capture was
18182532e81a4d31ad1cb47b5f8c80a7). Re-captured on 2026-12-29 for
card 25 with spec-logs-zero-time.json added: every pre-existing
.ndjson.zst line keeps its position byte for byte (verified with cmp
against the previous capture), the new log line is appended at the
end of logs.ndjson.zst, and spans/metrics.ndjson.zst are unchanged.

Contents (report.json counts): 7 logs, 8 spans, 14 metrics; capture
"complete"; sealed. Inputs, in capture order: spec-logs.json
(file-exporter.md line 111, verbatim), spec-logs-augmented.json,
proto-logs.json (opentelemetry-proto/examples/logs.json, verbatim),
spec-logs-zero-time.json (card 25 addition),
spec-traces-augmented.json, proto-traces.json (examples/trace.json,
verbatim), spec-metrics.json (file-exporter.md line 102, verbatim),
spec-metrics-augmented.json, proto-metrics.json (examples/metrics.json,
verbatim). spec-traces.json (line 93, verbatim) is NOT captured: its
spans carry empty traceId/spanId and dtel rejects the request
("OTLP span requires trace_id and span_id", capture "incomplete").

- logs: the official example's two Info records (one with
  traceId/spanId, one with empty ids -> NULL; "scope":{} -> empty
  string scope), the augmentation's ERROR record with eventName,
  severityNumber 17, observedTimeUnixNano dropped in favor of
  timeUnixNano, semconv attributes (service.name, host.name,
  http.response.status_code), an observedTimeUnixNano-only record
  (ts fallback, ts_source marker not exposed), a severityNumber-0
  record (sev_num omitted -> NULL) and a kvlistValue body, the proto
  example's record with all AnyValue attribute types, and (card 25)
  the zero-time record: timeUnixNano "0" (unset for dtel, verified
  empirically) with a nonzero observedTimeUnixNano -> ts falls back
  to the observed value, ts_source="observed" not exposed.
- spans: the augmentation's operationA/operationB (official names,
  timestamps, events, links and dropped*Count kept verbatim; valid
  hex IDs added) plus kind 0/1/4/5 and kind-absent spans covering the
  full kind enum and status codes 0/1/2, and the proto example's
  SERVER span with parentSpanId and uppercase hex ids (lowercased by
  dtel).
- metrics: the official example's four counter-int sum points
  (asInt strings, cumulative, monotonic; two points are identical -
  row comparison is multiset-based), the augmentation's counter-big
  (asInt above 2^53, description dropped), gauge-ratio (asDouble
  42.5, NaN/+Inf/-Inf -> val_text) and counter-delta (delta,
  non-monotonic), and the proto example's sum/gauge/histogram/
  exponential_histogram points (descriptions dropped, distribution
  blobs as raw protojson).

Provenance commands, run from the repo root (deterministic: every
timestamp and id comes from the input files; re-running reproduces
every .ndjson.zst, .idx and manifest.json byte for byte - verified
2026-12-29 with cmp across two independent runs, and again for the
card-25 re-capture; only the random run directory name and
report.json's timestamps, id and directory differ). TestRoundTripFreshImport
re-runs this command on every gate and compares the fresh bytes
against this fixture:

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

## sealed-petclinic-registration/ (card 33)

A real sealed run produced by the dtel binary
(/home/vlad/src/dtel/dtel, v0.1.5-0.20261229002302-b69121d5e1be) on
2026-12-29 by importing the PetClinic registration excerpt from the
read-only dtel reference checkout
(/home/vlad/src/dtel/examples/petclinic/registration.ndjson, dtel
54a26a4) with `dtel write`, per doc/17-ci-examples-proposal.md's
fixture-level recipe and scripts/README.md's row formats. Copied
verbatim and renamed (original random hex name:
3bc986dcffa8e2e1aff467990efd390e).

Exact provenance commands, run from the dtel-sql-driver repo root
(the input path is absolute because the excerpt lives in the sibling
checkout):

  set -euo pipefail
  work=$(mktemp -d)
  mkdir "$work/runs"
  /home/vlad/src/dtel/dtel write --store "$work/runs" \
      --report-file "$work/pc.json" \
      /home/vlad/src/dtel/examples/petclinic/registration.ndjson
  pc=$(jq -er .directory "$work/pc.json")
  cp -r "$pc" testdata/sealed-petclinic-registration

Contents (report.json counts, the ORIGINAL write report with
exit_code null preserved and never interpreted): 0 logs, 34 spans,
0 metrics; capture "complete"; manifest.json present (sealed); only
spans.ndjson.zst (+ .idx) exists. The decompressed rows are byte
identical to the original excerpt (verified with zstd -dc + diff on
2026-12-29, and re-verified by TestPort33FixtureProvenance on every
gate). report.json's "directory" field still points at the original
scratch path; the directory was renamed when copied here (same
caveat as the fixtures above).

What the excerpt establishes (doc/17): one POST
/owners/{ownerId}/pets/new (HTTP 200), one failed database UPDATE on
pets (duration 98507530 ns) and the two edges between them. It
contains NO /oups traffic and cannot stand in for the /oups gate
(pinned by TestPort33NoOupsTraffic).

## sealed-openobserve-outage/ (card 33)

A real sealed run produced by the dtel binary on 2026-12-29 by
importing the OpenObserve outage excerpt from the read-only dtel
reference checkout
(/home/vlad/src/dtel/examples/openobserve/outage.ndjson, dtel
54a26a4) with `dtel write`. Copied verbatim and renamed (original
random hex name: ce7a0bd83116a019ef0904b219e1e669).

Exact provenance commands, run from the repo root:

  set -euo pipefail
  work=$(mktemp -d)
  mkdir "$work/runs"
  /home/vlad/src/dtel/dtel write --store "$work/runs" \
      --report-file "$work/oo.json" \
      /home/vlad/src/dtel/examples/openobserve/outage.ndjson
  oo=$(jq -er .directory "$work/oo.json")
  cp -r "$oo" testdata/sealed-openobserve-outage

Contents (report.json counts, original write report, exit_code
null): 9 logs, 14 spans, 3 metrics; capture "complete"; sealed. The
decompressed per-signal rows are byte identical to the original
excerpt (verified 2026-12-29; re-verified by
TestPort33FixtureProvenance). report.json's "directory" field still
points at the original scratch path.

What the excerpt establishes (doc/17): one healthy trace
(9b2412039cb74fc062bda1c52504959f) with the reporting-to-audit edge
106d3748096d7a2d -> edcf04f5b517bbd8, one outage trace
(a8d4ef0127ffd8228c3b90bb2a2a63a9) with four linked error logs, four
error spans but only one failed server operation, and no
cross-service edge. The excerpt carries no service.instance.id or
app.correlation_id attributes (those lookups read NULL), no
requests.ndjson, no markers and no histograms - the full-capture
level could not be produced in this environment (doc/18 ISSUE 14).

## ci-parity/ (card 33)

The ported CI checks and their oracles (doc/17-ci-examples-proposal.md,
implemented by card 33; results in doc/19-ci-parity-results.md):

- sql/petclinic/: failed-pet-write.sql and registration-parent.sql
  (query text verbatim from doc/17; the proposal files them as
  examples/petclinic/sql/*.sql in the dtel repo, which this card must
  not modify - doc/18 ISSUE 13), plus failed-pet-write-naive-or.sql,
  the unconditional-OR counterpart used only by the conflicting-keys
  control.
- sql/openobserve/: error-log-links.sql and reporting-to-audit.sql
  (verbatim from doc/17), cross-service-edge.sql (the negative check
  doc/17 describes in prose) and outage-server-status.sql (a
  fixture-level analog of wrong-crash-status.sql, added by card 33
  because the /oups full run is unavailable; recorded as an addition
  in doc/19's parity table).
- oracle/: petclinic-registration-oracle.jq and
  openobserve-outage-oracle.jq (small INDEPENDENT jq predicates over
  the ORIGINAL ndjson files, used as fixture oracles),
  ci-helpers.jq + shared-lib-check.jq (helpers extracted from the
  dtel example dashboards following examples/panels.jq's pattern, for
  the shared jq-library comparison) and two-hop.jq (the doc/17
  two-hop harness, extended to assert the metadata line shape).

The ported checks run against the two sealed fixtures above in
port_card33_test.go (root package, direct + prepared paths) and
cmd/dtel-sql/port_card33_test.go (the built CLI, exit statuses).
Negative controls run on private copies re-imported with dtel write;
the committed fixtures and the sibling checkout are never modified.

## fixture-src/

The OTLP JSON export requests used to generate the fixtures. The
original card-6 fixture's hand-written requests (logs.json,
spans.json, metrics.json) sit at the top level; the card-16 requests
live in multiframe-logs/, varied-spans-metrics/ and edge-values/ and
the card-19 requests in otel-fields/, all written by gen/main.go, a
deterministic generator (no clock, no randomness; every id and
timestamp derives from the record index) that lives under testdata/
so the go tool ignores it. Run it from the repo root with `go run
testdata/fixture-src/gen/main.go -out testdata/fixture-src`; the
exact dtel import commands are in each fixture's section above. The
card-20 requests live in otel-official/: the verbatim official OTLP
JSON examples (spec clone file-exporter.md lines 93/102/111 and
opentelemetry-proto/examples/) plus logged augmentations, with
sources and the capture command in otel-official/PROVENANCE.md.
