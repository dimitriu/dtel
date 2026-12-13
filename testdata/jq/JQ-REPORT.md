# jq over dtel rows as a replacement for ClickStack SQL: test report

Date: 2026-12-13. Companion file: `JQ-REPORT-clickstack-catalogue.md`
(the sourced ClickStack SQL catalogue this report maps against).

## 1. Result

- 22 query recipes were written as `dtel ... | jq ...` shell pipelines.
  Each one reproduces a category of ClickStack / HyperDX SQL query.
- All 22 produce byte-identical output to an independent oracle on two
  datasets (24,000 rows and 373,985 rows). The oracle is DuckDB SQL for 21
  recipes and a Python script for one.
- No recipe needed a change to dtel. They use only what dtel has today:
  the NDJSON rows, `--signal`, `--service`, `--trace`, `--regexp`, and the
  marker files.
- The SQL features covered: GROUP BY, HAVING, ORDER BY/LIMIT, conditional
  aggregates, exact quantiles, distinct counts, time bucketing, pivot,
  semi-join, self-join, anti-join, as-of join, recursive tree walk, window
  functions (lag, moving average, moving standard deviation), gap filling,
  counter-reset handling, and histogram-bucket quantiles.
- Measured cost at 373,985 rows (180 MB of NDJSON): 0.06 s to 4.3 s per
  recipe. At 1,847,807 rows (889 MB): 0.03 s to 23.6 s. Time grew in
  proportion to row count.
- Memory depends on the idiom. Recipes that aggregate while streaming peak
  at 14 to 20 MB at every size tested. Recipes that collect rows for a
  sort or join peaked at 92 to 232 MB at 374k rows and 449 to 1,138 MB at
  1.85M rows.
- What jq cannot recover is data dtel does not store. Span events and span
  links are not in dtel rows, so ClickStack queries on `Events.*` and
  `Links.*` have no equivalent (section 8).

ClickHouse itself was not run. "Matches SQL" in this report means matches
DuckDB 2.0.1 running the SQL in Appendix A on the same rows.

## 2. Environment

The original measurements used the development build below. The recipes
require `dtel stats`, which first shipped in v0.1.2. A separate rerun on
tag v0.1.2 reproduced all 22 results and both hashes in section 11.

| Item | Value |
|---|---|
| Machine | Apple M3 Pro, arm64, 18 GB RAM, macOS 27.2.1 |
| dtel | `v0.1.1+dirty`, built from the working tree at HEAD `1812f78` with uncommitted changes, `CGO_ENABLED=0 go build`, go1.27.5 |
| jq | 1.8.2 (Homebrew) |
| DuckDB | v2.0.1 (CLI) |
| Python | 3.15.3 |
| Shell for the scripts | `/bin/sh` with `set -eu -o pipefail` |

The dtel working tree was being edited by another session during this work.
The row format code (`internal/otlp/decode.go`, function `decode` and
`points`) did not change in a way that affects rows; its diff against HEAD
touches limits and error text only.

All timings are single runs, not averages. Peak memory is the
`maximum resident set size` reported by macOS `/usr/bin/time -l` for the
`sh` that runs the pipeline, which reports the largest child process.

## 3. The rows jq sees

From `internal/otlp/decode.go`. Every row has `v` (1), `signal`, `ts`,
`res` (resource attributes, object), `attr` (record attributes, object).
`service` is present when the resource has a string `service.name`.
`scope` is the instrumentation scope name.

| Signal | Fields |
|---|---|
| log | `ts`, `ts_source` (only when the time came from the observed time or from receipt), `trace_id`, `span_id`, `name` (event name), `body`, `sev`, `sev_num` |
| span | `ts` (end time), `start_ts`, `duration_ns`, `trace_id`, `span_id`, `parent_id` (absent on root spans), `name`, `kind`, `status` (`UNSET`, `OK`, `ERROR`), `status_message` |
| metric | `name`, `kind` (`gauge`, `sum`, `histogram`, `exponential_histogram`, `summary`), `unit`, `start_ts`, `temporality` (`cumulative`, `delta`), `monotonic` (sums), `val` (number points), `flags`, `exemplars`, and for distributions a field named after the kind holding the data point as protobuf JSON |

Facts that shape the jq code:

1. `ts`, `start_ts`, `duration_ns` and integer `val` are JSON strings.
2. jq 1.8.2 keeps a 19-digit integer intact when it passes through
   unchanged, but arithmetic converts it to a double.
   `jq -n '1797156434443419262 + 0'` prints `1797156434443419400`.
   The library in Appendix A therefore cuts the string before converting:
   `.[0:-9] | tonumber` is exact Unix seconds, `.[0:-6]` exact milliseconds.
   String comparison and `sort_by(.ts)` are exact because the strings have
   equal length.
3. `duration_ns` converts exactly with `tonumber` (values stay far below
   2^53).
4. Attribute keys contain dots, so access is `.attr["http.route"]`.
   Integer attributes arrive as JSON numbers.
5. A histogram row carries the raw data point:
   `.histogram.bucketCounts` is an array of strings,
   `.histogram.explicitBounds` an array of numbers, `.histogram.count` a
   string. Recipe 12 converts with `map(tonumber)`.
6. Span events, span links, trace state, dropped-attribute counts, schema
   URLs, scope version, scope attributes and metric descriptions are not
   referenced anywhere in `internal/otlp` and do not appear in rows.

## 4. dtel behaviour observed while testing

- The regular expression is matched against the whole NDJSON line, so it
  matches any field. The recipes use it only as a prefilter and repeat the
  exact field test in jq (for example `--regexp '"sev":"ERROR"'` followed by
  `select(.sev == "ERROR")`).
- A word after `slice` is an input path. With only DTEL_STORE set,
  `dtel slice --signal metric 'x'` tries to open a file named x.
  An explicit `--store` conflicts with that path. The recipes use
  `--regexp` or the search form `dtel [OPTIONS] PATTERN`.
- `dtel` with a store and no pattern and no filter prints the help text and
  exits 2. `dtel slice` prints every row.
- `dtel write --format otlp-json` accepts repeated `-f` and imports all
  files into one run directory.
- Filter cost on the 374k-row store (single runs): `--service`, a
  one-minute `--from/--to` window and `--trace` each took 0.57 to 0.83 s
  including a trivial jq stage. `--signal metric` recipes took 0.06 s on
  that store and 0.03 to 0.06 s on the 1.85M-row store, which holds the
  same 5,760 metric rows.
- zsh note for whoever reruns measurements by hand: with zsh's MULTIOS,
  `cmd 2>&1 >/dev/null | awk ...` sends stdout to both `/dev/null` and the
  pipe. The scripts in Appendix A run under `/bin/sh` and write to files.

## 5. Test data

`gen.py` (Appendix A) writes OTLP JSON export requests, one per file, each
under dtel's request limits (2,000 records per file). It is deterministic
for a given seed. `setup.sh` imports them with
`dtel write --format otlp-json`.

The model is a shop with six services (`frontend`, `catalog`, `cart`,
`checkout`, `inventory`, `payment`), two pods each, over a ten-minute
window starting 2026-12-13T10:00:00Z.

- Traces: four request types. `POST /checkout` fans out to cart,
  inventory and payment, with a bank call that fails 4% of the time and
  database spans. Each cross-service call is a CLIENT span in the caller
  and a SERVER span in the callee. Errors propagate to the root.
- Logs: one INFO log per SERVER span, ERROR logs with `exception.type` and
  `exception.message` on failures, WARN logs on slow requests, DEBUG logs
  on 30% of database spans, plus background logs with no trace context.
- Metrics, one point per series every 10 s: two gauges, a cumulative
  monotonic counter per route and status code, a cumulative explicit-bounds
  histogram per route, and a delta counter. One pod (`payment-1`) restarts
  at step 30, which resets its cumulative series.

| Size | Traces | Seed | Logs | Spans | Metrics | Error spans | NDJSON bytes | Store on disk | OTLP JSON on disk |
|---|---|---|---|---|---|---|---|---|---|
| small | 2,000 | 7 | 6,450 | 11,790 | 5,760 | 154 | 11,381,826 | 1.1 MB | 8.7 MB |
| large | 40,000 | 11 | 129,769 | 238,456 | 5,760 | 2,876 | 179,811,680 | 21 MB | 149 MB |
| xl | 200,000 | 23 | 649,199 | 1,192,848 | 5,760 | 14,406 | 889,131,385 | 111 MB | 740 MB |

The counts are from `dtel stats` and reproduce exactly from a clean
directory. Marker files for recipe 21 are synthetic: five JSON files in the
format `mark.go` writes (`name`, `ts`, `trace_id`, `span_id`), 113 s apart.

## 6. Method

For each recipe `NN-name`:

1. `NN-name.sh` is the jq side. It reads rows only through `dtel` and
   prints tab-separated values in a fixed order.
2. `NN-name.sql` is the oracle: the same question in DuckDB SQL over a
   table loaded from `dtel slice` (`load.sql`). Recipe 20 has
   `20-event-deltas.py` instead.
3. `run.sh` runs both and compares the files with `cmp`.

To make byte comparison meaningful, both sides print integers: latencies
are rounded to microseconds, ratios are scaled and rounded.

The first run found four differences. All four were in the oracle setup,
not in the jq programs: DuckDB formatted timestamps in the local time zone,
and printed NULL as the text `NULL`. `run.sh` now sets `timezone='UTC'` and
`-nullvalue ''`. No jq program was changed after its first run.

## 7. Recipes and their ClickStack counterparts

"Catalogue" numbers refer to `JQ-REPORT-clickstack-catalogue.md`. The
recipes are equivalents by query category. They are not line-by-line ports
of the catalogue statements, and column names differ (section 9).

| Recipe | Question | SQL features reproduced | Catalogue | jq technique |
|---|---|---|---|---|
| 01-log-search | Latest 20 ERROR logs of one service matching text and an attribute | WHERE, Map access, ILIKE, ORDER BY DESC, LIMIT | Q1-Q9, Q14, section M | dtel filters, `select`, `sort_by`, slice |
| 02-log-severity-per-minute | Log count per minute, one column per severity | time bucket, GROUP BY 2 keys, pivot (`countIf`) | Q17-Q21 | streaming `reduce` into nested counters |
| 03-error-rate | Requests, errors, error rate per service | `countIf`, ratio of aggregates | Q30-Q32, Q63 | streaming `reduce` |
| 04-latency-percentiles | p50/p95/p99 per service and span name | `quantile`, GROUP BY 2 keys | Q35-Q39, Q45 | project in stream, `group_by`, sort, interpolate |
| 05-slowest-spans | Ten slowest spans | ORDER BY DESC, LIMIT | Q42-Q44 | project, `sort_by`, slice |
| 06-trace-waterfall | One trace as a depth-first tree with offsets | filter by trace id, parent/child tree | Q54-Q60 | `--trace`, `group_by(.parent_id)`, recursive function |
| 07-logs-of-failed-traces | Logs by service and severity for traces whose root span failed | `IN (subquery)` across two tables | Q61, Q62 | two dtel passes into one jq: `input` reads the build side, `inputs` streams the probe side |
| 08-service-map | Caller to callee edges with calls, errors, p95 | self-JOIN on parent span id, GROUP BY | Q64, Q65 | `INDEX` of CLIENT spans, lookup, `group_by` |
| 09-top-exceptions | Top exception types with distinct users | GROUP BY, `count(DISTINCT)`, top-N | Q23, Q26, Q47 | `reduce`; distinct via object keys |
| 10-gauge-latest | Latest gauge value per pod | `argMax` | Q67, Q68 | `reduce` keeping the row with the greatest `ts` |
| 11-counter-rate | Per-minute increase of a cumulative counter, with resets | `lagInFrame` window, reset clamp, two-level GROUP BY | Q69, Q70 | `group_by` series, `sort_by(.ts)`, index `$i - 1` |
| 12-histogram-quantile | p50/p95/p99 from cumulative bucket counts across pods | window over arrays, element-wise array math, interpolation | Q71, Q72 | `transpose`, per-bucket deltas, `foreach` scan |
| 13-window-lag-moving-avg | Requests per minute with change from previous minute and 3-row moving average | `lag`, `avg() OVER (ROWS ...)` | Q75, Q33 | sorted bucket array, index arithmetic, array slice |
| 14-root-cause | For failed traces, the deepest failing span, counted by root operation | anti-join (`NOT EXISTS`), self-join, GROUP BY | none found | `group_by(.trace_id)`, `IN` |
| 15-funnel | Users who viewed the cart, and who then checked out within 5 minutes | per-user ordered event matching, range self-join | none found | `group_by` user, `any` over pairs |
| 16-log-patterns | Top log templates after replacing numbers | `replaceRegexpAll`, GROUP BY, top-N | Q23 | `gsub`, `reduce` |
| 17-latency-heatmap | Count per minute and log2 duration bucket | time bucket by value bucket | Q80 | `reduce` with a composite key |
| 18-self-time | Exclusive time per service (duration minus direct children) | aggregate subquery, LEFT JOIN, share of total | none found | two `reduce` passes over a projected array |
| 19-trace-stats-having | Traces with at least 10 spans and 4 services, summarised by root operation | GROUP BY, HAVING, join back to root span, quantiles | Q48, Q49, Q51 | `group_by(.trace_id)`, `select`, `group_by` again |
| 20-event-deltas | Attribute values over-represented in the slowest 5% of requests | two populations, per-attribute frequency comparison | Q78 (sampling only; the comparison has no published SQL) | project, quantile cut, frequency maps |
| 21-per-marker-step | Spans, span errors and error logs per test step | as-of join against marker times | none (dtel-specific) | marker array read with `input`, `last(...)` per row |
| 22-anomaly-window-fill | Error-log count per 10 s above mean + 2 sigma of the previous 30 buckets | CTEs, `ORDER BY ... WITH FILL`, `avg` and `stddevPop` over a ROWS frame | Q33 | `range` fills gaps, array slice per bucket |

### Measured cost

Wall time in seconds and peak resident memory in MB, single runs.

| Recipe | large time | large RSS | xl time | xl RSS | Oracle on loaded table (large) |
|---|---|---|---|---|---|
| 01-log-search | 0.35 | 19 | 1.54 | 20 | 0.05 |
| 02-log-severity-per-minute | 1.09 | 19 | 5.29 | 19 | 0.06 |
| 03-error-rate | 1.64 | 20 | 8.02 | 20 | 0.05 |
| 04-latency-percentiles | 2.37 | 92 | 12.48 | 449 | 0.06 |
| 05-slowest-spans | 2.10 | 150 | 11.24 | 751 | 0.05 |
| 06-trace-waterfall | 0.60 | 19 | 2.77 | 20 | 0.05 |
| 07-logs-of-failed-traces | 1.94 | 19 | 9.47 | 20 | 0.06 |
| 08-service-map | 2.16 | 232 | 10.90 | 1138 | 0.06 |
| 09-top-exceptions | 0.33 | 19 | 1.43 | 20 | 0.06 |
| 10-gauge-latest | 0.06 | 14 | 0.03 | 14 | 0.05 |
| 11-counter-rate | 0.09 | 14 | 0.06 | 14 | 0.06 |
| 12-histogram-quantile | 0.09 | 14 | 0.06 | 14 | 0.06 |
| 13-window-lag-moving-avg | 1.02 | 19 | 4.92 | 19 | 0.05 |
| 14-root-cause | 0.68 | 19 | 3.22 | 54 | 0.06 |
| 15-funnel | 0.85 | 20 | 4.03 | 80 | 0.06 |
| 16-log-patterns | 3.07 | 19 | 15.19 | 20 | 0.06 |
| 17-latency-heatmap | 0.63 | 20 | 2.98 | 20 | 0.05 |
| 18-self-time | 2.78 | 183 | 14.61 | 908 | 0.07 |
| 19-trace-stats-having | 2.22 | 129 | 12.22 | 629 | 0.07 |
| 20-event-deltas | 3.51 | 133 | 18.29 | 663 | 1.36 (Python) |
| 21-per-marker-step | 4.25 | 19 | 23.55 | 20 | 0.07 |
| 22-anomaly-window-fill | 0.33 | 19 | 1.47 | 19 | 0.05 |

The oracle column excludes loading. Loading the 374k rows into the DuckDB
table took 1.44 s and 1,374 MB peak. The xl store was timed without
oracles, so xl results are timed but not verified.

## 8. jq idioms and their measured cost

All on the large store, spans only (238,456 rows, 124 MB) unless noted.
Full output is in Appendix B.

| Idiom | Time | Peak RSS |
|---|---|---|
| `jq -s 'group_by(.service) ...'` (slurp whole rows) | 1.81 s | 814 MB |
| `jq -n 'reduce inputs as $r ({}; .[$r.service] += 1)'` | 1.79 s | 19 MB |
| `reduce inputs as $r ({}; .[$r.service] += [value])` | 18.61 s | 65 MB |
| `reduce inputs as $r ({}; .[$r.service] \|= (.[length] = value))` | 18.77 s | 64 MB |
| `[inputs \| [.service, .name, value]] \| group_by(.[0:2])` | 2.20 s | 89 MB |
| `reduce` into nested counters (histogram buckets) | 1.94 s | 19 MB |
| `dtel slice` alone, all 374k rows | 0.90 s | 20 MB |
| `dtel slice \| jq -c 'select(false)'` (parse only) | 1.82 s | 19 MB |
| `dtel slice \| jq -s length` (slurp everything) | 1.91 s | 1,209 MB |
| `jq 'select(.sev == "ERROR")'` over all logs | 0.61 s | 19 MB |
| Same after `dtel --regexp '"sev":"ERROR"'` | 0.30 s | 19 MB |

What the numbers show:

1. Appending to an array inside `reduce` is quadratic in this jq version:
   ten times slower than any other form at 238k rows. Every recipe that
   needs the values (quantiles, joins, sorts) projects inside the stream
   and groups afterwards: `[inputs | projection] | group_by(...)`.
2. Counters and "keep the best row" aggregates run in constant memory with
   `reduce inputs`. This covers count, sum, countIf, min, max, argMax,
   distinct (object keys) and fixed-bucket histograms.
3. `jq -s` on whole rows held 6.7 times the input size in memory at 180 MB
   of input, and 4,588 MB for the 889 MB xl store. Projecting first held
   89 MB for the same grouping.
4. jq parsed about 100 MB of rows per second here. A dtel `--regexp`
   prefilter halved the time of a selective query.
5. `gsub` is the slowest per-row operation measured: recipe 16 took 3.07 s
   over the same 129,769 logs that recipe 02 aggregated in 1.09 s.

Join shapes used:

- Semi-join and as-of join: emit the small side first as one JSON value,
  then stream the large side.
  `{ small-side-command; dtel ...; } | jq -n 'input as $small | reduce inputs ...'`.
  No temporary file, constant memory on the large side (recipes 07, 21).
- Self-join: project to an array, build `INDEX(...; .span_id)`, look up
  (recipe 08). Memory grows with the projected array.
- Window functions: sort the group, then address neighbours by index
  (`.[$i - 1]`) or slice a frame (`$b[$i - 30:$i]`) (recipes 11, 13, 22).

## 9. Limits found

Things with no jq equivalent in this work:

1. Data dtel does not store. ClickStack queries that read `Events.Name`,
   `Events.Attributes`, `Links.*`, `TraceState`, `ScopeVersion`,
   `ScopeAttributes` or `MetricDescription` (catalogue Q42, Q54, Q59, and
   the `Events.*` rows of the Lucene table) cannot be answered from dtel
   rows. The exception data in the test set is in logs, not span events.
2. Approximate and weighted aggregates. ClickHouse `quantile` and `uniq`
   are documented as approximate, and HyperDX generates
   `quantileTDigestWeighted` for sampled traces (catalogue Q41). The
   recipes compute exact quantiles and exact distinct counts, which means
   holding every value of a group in memory. No sketch was implemented.
3. Pre-aggregation. Materialized views with `-State` / `-Merge`
   combinators (catalogue Q40) have no counterpart; every recipe rescans
   the run.
4. Indexes. Every query is a scan of the selected signal. dtel's filters
   reduced jq's input but took 0.57 to 0.83 s on the 374k-row store
   regardless of how few rows matched.
5. Event patterns. HyperDX clusters log bodies with Drain3 outside SQL
   (catalogue Q77). Recipe 16 does regex normalisation only, the
   counterpart of the Grafana dashboard query Q23.

Differences from ClickStack that a user would notice:

- Names: `ServiceName` is `.service`, `SpanName` is `.name`,
  `Duration` is `.duration_ns` (string), `StatusCode = 'Error'` is
  `.status == "ERROR"`, `SeverityText` is `.sev`,
  `SpanAttributes['k']` / `LogAttributes['k']` is `.attr["k"]`,
  `ResourceAttributes['k']` is `.res["k"]`, `ParentSpanId = ''` is
  `.parent_id == null`.
- A span row's `ts` is the end time; ClickStack's `Timestamp` on
  `otel_traces` is used as the start time in the catalogue's trace
  queries. Use `.start_ts` for that.
- Quantile definition: the `q` function is linear interpolation over the
  sorted values and was verified against DuckDB `quantile_cont`.
- Histogram quantile: `hq` interpolates inside the bucket whose cumulative
  count first reaches the rank, starts the first bucket at 0, and returns
  the last bound for the overflow bucket. It was verified against the SQL
  in `12-histogram-quantile.sql`, not against the HyperDX statement
  (catalogue Q72), which treats the edges differently.

Not tested:

- `--follow` with jq (live tail, alert while a run is in progress).
- Reading an incomplete run and the propagation of dtel's exit status 2
  through `pipefail`.
- Exponential histograms, summaries and exemplars (rows carry them; no
  recipe reads them).
- A real capture from an SDK. All rows came from `dtel write --format
  otlp-json`.
- Other jq implementations (gojq, jaq). Neither is installed.
- Filtering at marker boundaries using dtel. The CLI accepts fractional
  seconds in RFC3339 timestamps for `--from` and `--to`.
- Linux. The memory measurement uses the macOS form of `/usr/bin/time`.

## 10. What this means for dtel's scope

Stated as facts from the tests, not as a design decision:

- The 22 recipes total 166 lines of shell and jq, plus a 35-line jq
  library (`dtel.jq`: `secs`, `millis`, `bucket`, `since`, `q`, `hq`).
- None of them required aggregation, joining, percentile or windowing
  support inside dtel.
- The parts of dtel they depend on: the stable row format in section 3,
  the signal/service/trace/regexp filters, exit status, and marker files.
- The SQL route also needs nothing from dtel: DuckDB read the same rows
  from a pipe with `read_json_objects('/dev/stdin')` (0.72 s, 362 MB for a
  GROUP BY over 238k spans). The existing `scripts/README.md` recipes go
  through CSV instead.

A possible packaging, not implemented and not approved: ship `dtel.jq` and
a recipes document under `scripts/`, used as
`dtel --signal span | jq -L scripts -rn 'include "dtel"; ...'`.

Topics worth researching before committing to that:

- `clickhouse local`, which can run ClickHouse SQL over NDJSON files. It
  would allow running the catalogue statements nearly verbatim; not tested
  here.
- gojq and jaq performance and compatibility with these programs.
- Whether span events should be emitted as rows or as a field of the span
  row, since that is the one ClickStack query family the rows cannot
  serve.

## 11. How to reproduce

Requirements: Go 1.26 or later, jq 1.8, DuckDB CLI 2.x, Python 3, macOS
(for `/usr/bin/time -l`; see `lib.sh` for the Linux form).

1. From the repository root, extract the files from Appendix A into a
   fresh directory.

   ```sh
   mkdir suite
   awk -v dir=suite '
     /^### FILE: / { name = $3; next }
     /^~~~~$/ { if (inb) { close(out); inb = 0 } else { inb = 1; out = dir "/" name; printf "" > out }; next }
     inb { print > out }' testdata/jq/JQ-REPORT.md
   ```

2. Build dtel, generate and import the data. Generating and importing
   the large set took about 12 s here. The xl set was not timed; it adds
   851 MB of disk:

   ```sh
   sh suite/setup.sh /path/to/dtel/repo "$PWD/work" small large xl
   ```

   Check the printed `dtel stats` lines against the table in section 5.

3. Run the recipes against their oracles:

   ```sh
   sh suite/run.sh "$PWD/work/store-small"
   sh suite/run.sh "$PWD/work/store-large"
   ```

   Every line should say `same`. Outputs land in `suite/out-store-*/`.
   SHA-256 of `cat out-store-SIZE/[0-9]*.jq.tsv` from this run:

   - small: `a34cc23fa3c7bb9e0ac023c5165c0dcbd5aebea10e41817890935f3989b7c78d`
   - large: `2466ad7b5f53d84c2b9ebf29e437e3cd9ceb896a9b48d2e1dd854bd629c9863e`

4. Measure idioms and scale:

   ```sh
   sh suite/idioms.sh "$PWD/work/store-large"
   sh suite/scale.sh "$PWD/work/store-xl"
   ```

Notes for the next agent:

- `run.sh` picks the trace for recipe 06 from the oracle database (the
  failed trace with the most spans). `scale.sh` uses the first span's
  trace instead, because it runs without the oracle.
- Recipe 22 hard-codes the generator's time window
  (`1797156000` to `1797156600`).
- The jq recipes need `-L .`, so run them from the suite directory, as
  `run.sh` and `scale.sh` do.
- `setup.sh` skips a size whose `store-SIZE` directory already exists.
- The ClickStack catalogue was produced by a web research pass on
  2026-12-13; its section 3 lists which URLs were fetched and which
  failed. It was not re-verified by a second pass.

## 12. Sample outputs (large store)

Recipe 06, the trace tree (depth, offset ns, duration ns, service, span,
status):

```
0	0	93623624	frontend	POST /checkout	ERROR
1	4189969	85243685	frontend	POST	ERROR
2	4386157	84851308	checkout	POST /orders	ERROR
3	6555972	4464223	checkout	GET	UNSET
4	6814073	3948020	cart	GET /cart/{user}	UNSET
5	8203447	1169271	cart	SELECT cart_items	UNSET
3	11020195	7774118	checkout	POST	UNSET
4	11125228	7564052	inventory	POST /reserve	UNSET
5	12602420	4609668	inventory	UPDATE stock	UNSET
3	18794313	58890397	checkout	POST	UNSET
4	19032190	58414643	payment	POST /charge	UNSET
5	20181443	44568384	payment	POST	UNSET
5	64749827	11547753	payment	INSERT payments	UNSET
3	77684710	9382939	checkout	INSERT orders	ERROR
```

Recipe 08, the service map (caller, callee, calls, errors, p95 in
microseconds):

```
checkout	cart	7971	11	6772
checkout	inventory	7960	109	17609
checkout	payment	7851	317	312092
frontend	cart	10180	14	6666
frontend	catalog	21849	49	80797
frontend	checkout	7971	452	338628
```

Recipe 14, root cause (root operation, failing service, failing span,
message, traces), first rows:

```
POST /checkout	payment	POST	upstream timeout	149
POST /checkout	inventory	POST /reserve	out of stock	95
POST /checkout	payment	POST	card declined	85
POST /checkout	payment	POST	insufficient funds	70
```

Recipe 21, per marker step (step, spans, span errors, error logs):

```
setup	44737	586	586
browse	45238	553	553
checkout	45126	570	570
search	43805	531	531
teardown	59550	636	636
```

## Appendix A: files

Every file of the suite, verbatim. Section 11 has the extraction command.

### FILE: setup.sh

~~~~
#!/bin/sh
# usage: setup.sh REPO WORK [SIZE ...]
# Builds dtel from REPO into ./bin, then for each SIZE (small, large, xl;
# default: small large) generates OTLP JSON and imports it into WORK/store-SIZE.
# Also writes five synthetic marker files into WORK/markers.
set -eu
repo=$1 work=$2
shift 2
[ $# -gt 0 ] || set -- small large
here=$(cd "$(dirname "$0")" && pwd)
mkdir -p "$work" "$here/bin"
(cd "$repo" && CGO_ENABLED=0 go build -o "$here/bin/dtel" .)
"$here/bin/dtel" --version
for size in "$@"; do
  case $size in
    small) traces=2000 seed=7 ;;
    large) traces=40000 seed=11 ;;
    xl) traces=200000 seed=23 ;;
    *) echo "unknown size $size" >&2; exit 2 ;;
  esac
  if [ -d "$work/store-$size" ]; then echo "store-$size exists, skipping"; continue; fi
  python3 "$here/gen.py" "$work/otlp-$size" "$traces" "$seed"
  mkdir -p "$work/store-$size"
  (
    set --
    for f in "$work/otlp-$size"/*.json; do set -- "$@" -f "$f"; done
    "$here/bin/dtel" --store "$work/store-$size" write --format otlp-json "$@"
  )
  "$here/bin/dtel" --store "$work/store-$size" stats
done
mkdir -p "$work/markers"
i=0
for step in setup browse checkout search teardown; do
  printf '{"name":"%s","ts":"%d","trace_id":"%032x","span_id":"%016x"}\n' \
    "$step" $((1797156000000000000 + i * 113000000007)) $((i + 1)) $((i + 1)) \
    > "$work/markers/000000000000000$i.json"
  i=$((i + 1))
done
~~~~

### FILE: gen.py

~~~~
#!/usr/bin/env python3
"""Generate synthetic OTLP JSON export requests (one request per file).

usage: gen.py OUTDIR TRACES [SEED]
Deterministic for a given seed. Each file stays under dtel's request limits.
"""
import json
import math
import os
import random
import sys

out_dir, n_traces = sys.argv[1], int(sys.argv[2])
rng = random.Random(int(sys.argv[3]) if len(sys.argv) > 3 else 7)
os.makedirs(out_dir, exist_ok=True)

T0 = 1797156000 * 10**9  # 2026-12-13T10:00:00Z
WINDOW = 600 * 10**9
PER_FILE = 2000
PODS = 2

KIND = {"INTERNAL": 1, "SERVER": 2, "CLIENT": 3}


def kv(d):
    out = []
    for k, v in d.items():
        if isinstance(v, bool):
            out.append({"key": k, "value": {"boolValue": v}})
        elif isinstance(v, int):
            out.append({"key": k, "value": {"intValue": str(v)}})
        elif isinstance(v, float):
            out.append({"key": k, "value": {"doubleValue": v}})
        else:
            out.append({"key": k, "value": {"stringValue": str(v)}})
    return out


def hexid(n):
    return "%0*x" % (n * 2, rng.getrandbits(n * 8))


class Sink:
    def __init__(self, signal, group, scope, items):
        self.signal, self.group, self.scope, self.items = signal, group, scope, items
        self.buf, self.n, self.files = {}, 0, 0

    def add(self, service, pod, scope, rec):
        self.buf.setdefault((service, pod, scope), []).append(rec)
        self.n += 1
        if self.n >= PER_FILE:
            self.flush()

    def flush(self):
        if not self.buf:
            return
        groups = []
        for (service, pod, scope), recs in self.buf.items():
            groups.append({
                "resource": {"attributes": kv({
                    "service.name": service,
                    "service.version": "1.4.%d" % (len(service) % 3),
                    "k8s.pod.name": "%s-%d" % (service, pod),
                    "deployment.environment": "ci",
                })},
                self.scope: [{"scope": {"name": scope}, self.items: recs}],
            })
        path = os.path.join(out_dir, "%s-%05d.json" % (self.signal, self.files))
        with open(path, "w") as f:
            json.dump({self.group: groups}, f, separators=(",", ":"))
        self.files += 1
        self.buf, self.n = {}, 0


spans = Sink("traces", "resourceSpans", "scopeSpans", "spans")
logs = Sink("logs", "resourceLogs", "scopeLogs", "logRecords")
metrics = Sink("metrics", "resourceMetrics", "scopeMetrics", "metrics")

SEV = {"DEBUG": 5, "INFO": 9, "WARN": 13, "ERROR": 17}


def log(service, pod, ts, sev, body, attrs, trace=None, span=None):
    rec = {"timeUnixNano": str(ts), "severityText": sev, "severityNumber": SEV[sev],
           "body": {"stringValue": body}, "attributes": kv(attrs)}
    if trace:
        rec["traceId"], rec["spanId"] = trace, span
    logs.add(service, pod, "app.log", rec)


def ms(mean, sigma=0.5):
    return int(rng.lognormvariate(math.log(mean), sigma) * 1e6)


# node: (service, name, kind, mean_ms, attrs, error_probability, error_message, children)
def db(service, stmt, table, mean):
    return (service, "%s %s" % (stmt, table), "CLIENT", mean,
            {"db.system.name": "postgresql", "db.operation.name": stmt, "db.collection.name": table},
            0.002, "connection reset", [])


def call(caller, callee, method, route, mean, children, err=0.0, msg=None):
    server = (callee, "%s %s" % (method, route), "SERVER", mean,
              {"http.request.method": method, "http.route": route}, err, msg, children)
    return (caller, method, "CLIENT", 0.3,
            {"http.request.method": method, "server.address": callee, "url.path": route}, 0.0, None, [server])


def root(route_kind):
    if route_kind == "product":
        kids = [call("frontend", "catalog", "GET", "/products/{id}", 2, [db("catalog", "SELECT", "products", 3)])]
        return ("frontend", "GET /product/{id}", "SERVER", 4, {"http.request.method": "GET", "http.route": "/product/{id}"}, 0.001, "template error", kids)
    if route_kind == "cart":
        kids = [call("frontend", "cart", "GET", "/cart/{user}", 1.5, [db("cart", "SELECT", "cart_items", 2)])]
        return ("frontend", "GET /cart", "SERVER", 3, {"http.request.method": "GET", "http.route": "/cart"}, 0.001, "template error", kids)
    if route_kind == "search":
        kids = [call("frontend", "catalog", "GET", "/search", 5, [db("catalog", "SELECT", "products", 80)])]
        return ("frontend", "GET /search", "SERVER", 6, {"http.request.method": "GET", "http.route": "/search"}, 0.001, "template error", kids)
    bank = ("payment", "POST", "CLIENT", 120,
            {"http.request.method": "POST", "server.address": "api.bank.example", "url.path": "/v2/charges"},
            0.04, rng.choice(["card declined", "upstream timeout", "upstream timeout", "insufficient funds"]), [])
    order = [
        call("checkout", "cart", "GET", "/cart/{user}", 1.5, [db("cart", "SELECT", "cart_items", 2)]),
        call("checkout", "inventory", "POST", "/reserve", 3, [db("inventory", "UPDATE", "stock", 6)], 0.01, "out of stock"),
        call("checkout", "payment", "POST", "/charge", 4, [bank, db("payment", "INSERT", "payments", 4)]),
        db("checkout", "INSERT", "orders", 5),
    ]
    kids = [call("frontend", "checkout", "POST", "/orders", 5, order)]
    return ("frontend", "POST /checkout", "SERVER", 5, {"http.request.method": "POST", "http.route": "/checkout"}, 0.0, None, kids)


def build(node, trace, parent, start, user):
    service, name, kind, mean, attrs, err, msg, children = node
    pod = rng.randrange(PODS)
    sid = hexid(8)
    own = ms(mean)
    t = start + own // 2
    failed, message = False, None
    for child in children:
        t, child_failed, child_msg = build(child, trace, sid, t, user)
        if child_failed:
            failed, message = True, child_msg
            break
    if not failed and rng.random() < err:
        failed, message = True, msg
        if msg == "upstream timeout":
            own += 3000 * 10**6
    end = t + own - own // 2
    attrs = dict(attrs)
    if kind == "SERVER":
        attrs["http.response.status_code"] = 500 if failed else 200
        attrs["user.id"] = user
    if failed and not children:
        attrs["error.type"] = message.replace(" ", "_")
    rec = {"traceId": trace, "spanId": sid, "name": name, "kind": KIND[kind],
           "startTimeUnixNano": str(start), "endTimeUnixNano": str(end),
           "attributes": kv(attrs), "status": {"code": 2, "message": message} if failed else {}}
    if parent:
        rec["parentSpanId"] = parent
    spans.add(service, pod, "app.http" if "http.request.method" in attrs else "app.db", rec)
    dur_ms = (end - start) / 1e6
    if kind == "SERVER":
        log(service, pod, end, "INFO", "%s %d %.1fms" % (name, attrs["http.response.status_code"], dur_ms),
            {"http.route": attrs["http.route"], "user.id": user, "duration_ms": round(dur_ms, 3)}, trace, sid)
        if dur_ms > 400 and not failed:
            log(service, pod, end, "WARN", "slow request: %s took %.0fms" % (name, dur_ms),
                {"http.route": attrs["http.route"], "threshold_ms": 400}, trace, sid)
    elif "db.system.name" in attrs and rng.random() < 0.3:
        log(service, pod, start, "DEBUG", "query %s rows=%d" % (name, rng.randrange(1, 50)),
            {"db.collection.name": attrs["db.collection.name"]}, trace, sid)
    if failed:
        log(service, pod, end, "ERROR", "%s failed: %s" % (name, message),
            {"exception.type": "".join(w.title() for w in message.split()) + "Error",
             "exception.message": message, "user.id": user}, trace, sid)
    return end, failed, message


for i in range(n_traces):
    start = T0 + rng.randrange(WINDOW)
    r = rng.random()
    kind = "product" if r < 0.5 else "cart" if r < 0.75 else "checkout" if r < 0.95 else "search"
    build(root(kind), hexid(16), None, start, "u%04d" % rng.randrange(2000))

# background logs without trace context
for i in range(n_traces // 10):
    svc = rng.choice(["frontend", "catalog", "cart", "checkout", "inventory", "payment"])
    log(svc, rng.randrange(PODS), T0 + rng.randrange(WINDOW), rng.choice(["INFO", "INFO", "DEBUG", "WARN"]),
        rng.choice(["cache refreshed entries=%d" % rng.randrange(1000), "gc pause %dms" % rng.randrange(40),
                    "config reloaded", "connection pool size=%d" % rng.randrange(4, 32)]), {"component": "runtime"})

# metrics: one point per series every 10 s
BOUNDS = [5, 10, 25, 50, 75, 100, 250, 500, 750, 1000, 2500, 5000, 7500, 10000]
ROUTES = {"frontend": ["/product/{id}", "/cart", "/checkout", "/search"], "catalog": ["/products/{id}", "/search"],
          "cart": ["/cart/{user}"], "checkout": ["/orders"], "inventory": ["/reserve"], "payment": ["/charge"]}
for svc, routes in ROUTES.items():
    for pod in range(PODS):
        counters = {(r, c): 0 for r in routes for c in (200, 500)}
        hist = {r: [0] * (len(BOUNDS) + 1) for r in routes}
        hsum = {r: 0.0 for r in routes}
        start_ts = T0
        for step in range(1, 61):
            ts = T0 + step * 10 * 10**9
            if svc == "payment" and pod == 1 and step == 30:  # pod restart: cumulative series reset
                counters = {k: 0 for k in counters}
                hist = {r: [0] * (len(BOUNDS) + 1) for r in routes}
                hsum = {r: 0.0 for r in routes}
                start_ts = ts - 10 * 10**9
            ms_list = []
            ms_list.append({"name": "process.memory.usage", "unit": "By", "gauge": {"dataPoints": [
                {"timeUnixNano": str(ts), "asInt": str(200_000_000 + rng.randrange(50_000_000) + step * 500_000)}]}})
            ms_list.append({"name": "process.cpu.utilization", "unit": "1", "gauge": {"dataPoints": [
                {"timeUnixNano": str(ts), "asDouble": round(rng.uniform(0.05, 0.9), 4)}]}})
            cpts, hpts = [], []
            for (r, c), v in counters.items():
                counters[(r, c)] = v + (rng.randrange(20, 60) if c == 200 else rng.randrange(0, 3))
                cpts.append({"startTimeUnixNano": str(start_ts), "timeUnixNano": str(ts), "asInt": str(counters[(r, c)]),
                             "attributes": kv({"http.route": r, "http.response.status_code": c})})
            for r in routes:
                for _ in range(rng.randrange(20, 60)):
                    v = rng.lognormvariate(math.log(20), 1.0)
                    hsum[r] += v
                    hist[r][sum(1 for b in BOUNDS if v > b)] += 1
                hpts.append({"startTimeUnixNano": str(start_ts), "timeUnixNano": str(ts),
                             "count": str(sum(hist[r])), "sum": round(hsum[r], 3),
                             "bucketCounts": [str(x) for x in hist[r]], "explicitBounds": BOUNDS,
                             "attributes": kv({"http.route": r})})
            ms_list.append({"name": "http.server.request.count", "unit": "{request}",
                            "sum": {"aggregationTemporality": 2, "isMonotonic": True, "dataPoints": cpts}})
            ms_list.append({"name": "http.server.request.duration", "unit": "ms",
                            "histogram": {"aggregationTemporality": 2, "dataPoints": hpts}})
            ms_list.append({"name": "queue.jobs.processed", "unit": "{job}",
                            "sum": {"aggregationTemporality": 1, "isMonotonic": True, "dataPoints": [
                                {"startTimeUnixNano": str(ts - 10 * 10**9), "timeUnixNano": str(ts),
                                 "asInt": str(rng.randrange(0, 40))}]}})
            for m in ms_list:
                metrics.add(svc, pod, "app.metrics", m)

for s in (spans, logs, metrics):
    s.flush()
    print(s.signal, s.files, "files", file=sys.stderr)
~~~~

### FILE: dtel.jq

~~~~
# Helpers for dtel v1 NDJSON rows.
# Use: jq -L DIR -n 'include "dtel"; ...'

# ts and start_ts are 19-digit strings. jq arithmetic on the whole value
# rounds to a multiple of 256 ns, so cut the string before converting.
def secs: .[0:-9] | tonumber;          # Unix seconds
def millis: .[0:-6] | tonumber;        # Unix milliseconds
def bucket($s): secs | . - (. % $s);   # start of the $s-second bucket

# Exact nanoseconds between two timestamp strings.
def since($t0):
  . as $t
  | (($t[0:-9] | tonumber) - ($t0[0:-9] | tonumber)) * 1000000000
    + (($t[-9:] | tonumber) - ($t0[-9:] | tonumber));

# Quantile of a sorted array with linear interpolation.
def q($p):
  if length == 0 then null
  else ($p * (length - 1)) as $x | ($x | floor) as $i
  | .[$i] + (.[[$i + 1, length - 1] | min] - .[$i]) * ($x - $i)
  end;

# Quantile of explicit-bounds bucket counts (input: counts, one more
# than bounds), interpolated inside the bucket.
def hq($p; $bounds):
  . as $c | add as $n
  | if $n == 0 then null
    else ($p * $n) as $rank
    | first(foreach range(0; $c | length) as $i ({cum: 0};
        .prev = .cum | .cum += $c[$i] | .i = $i; select(.cum >= $rank)))
    | if .i >= ($bounds | length) then $bounds[-1]
      else (if .i == 0 then 0 else $bounds[.i - 1] end) as $lo
      | $lo + ($bounds[.i] - $lo) * (($rank - .prev) / $c[.i])
      end
    end;
~~~~

### FILE: load.sql

~~~~
create or replace table t as select
  j->>'signal' signal, j->>'service' service, (j->>'ts')::BIGINT ts,
  (j->>'start_ts')::BIGINT start_ts, (j->>'duration_ns')::BIGINT duration_ns,
  j->>'name' name, j->>'kind' kind, j->>'status' status,
  j->>'status_message' status_message, j->>'trace_id' trace_id,
  j->>'span_id' span_id, j->>'parent_id' parent_id, j->>'sev' sev,
  j->>'body' body, j->'attr' attr, j->'res' res, j->>'val' val,
  j->'histogram' hist, j->>'temporality' temporality
from (select json j from read_json_objects('/dev/stdin'));
~~~~

### FILE: lib.sh

~~~~
# measure LABEL COMMAND
# Prints wall time and the peak resident set size of the largest process.
# Uses the macOS form of /usr/bin/time (-l, bytes). On Linux use -v (kilobytes).
measure() {
  /usr/bin/time -l sh -eu -o pipefail -c "$2" > /dev/null 2> "$TIMEFILE" || echo "FAILED: $1"
  awk -v l="$1" '/ real/ {r = $1} /maximum resident set size/ {m = $1 / 1048576}
    END {printf "%7.2fs %6dMB  %s\n", r, m, l}' "$TIMEFILE"
}
~~~~

### FILE: run.sh

~~~~
#!/bin/sh
# usage: run.sh STORE [MARKERS]
# Runs every recipe through dtel | jq and through its oracle (DuckDB SQL,
# or Python where a .py file exists), then compares the two outputs.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
PATH="$here/bin:$PATH"; export PATH
DTEL_STORE=$1; export DTEL_STORE
MARKERS=${2:-$(dirname "$DTEL_STORE")/markers}; export MARKERS
out=$here/out-$(basename "$DTEL_STORE"); mkdir -p "$out"
db=$out/oracle.duckdb
dtel slice | duckdb -no-agent "$db" -c "$(cat "$here/load.sql")"
TRACE=$(duckdb -no-agent -noheader -csv "$db" -c "select trace_id from t where signal='span' group by 1 having bool_or(status='ERROR') order by count(*) desc, trace_id limit 1")
export TRACE
now() { python3 -c 'import time; print(time.time())'; }
cd "$here"
for sh in [0-9]*.sh; do
  n=${sh%.sh}
  a=$(now)
  /usr/bin/time -l sh -eu -o pipefail "$sh" > "$out/$n.jq.tsv" 2> "$out/$n.time" || echo "FAILED rc=$? $n"
  b=$(now)
  if [ -f "$n.py" ]; then
    dtel slice | python3 "$n.py" > "$out/$n.oracle.tsv"
  else
    { echo "set timezone='UTC';"; cat "$n.sql"; } |
      duckdb -no-agent -noheader -csv -nullvalue '' -separator '	' "$db" > "$out/$n.oracle.tsv"
  fi
  c=$(now)
  rss=$(awk '/maximum resident set size/ {printf "%d", $1 / 1048576}' "$out/$n.time")
  if cmp -s "$out/$n.jq.tsv" "$out/$n.oracle.tsv"; then verdict=same; else verdict=DIFF; fi
  python3 -c "print('%-28s %-4s rows=%-4d jq=%5.2fs rss=%4sMB oracle=%5.2fs' % ('$n', '$verdict', sum(1 for _ in open('$out/$n.jq.tsv')), $b - $a, '$rss', $c - $b))"
done
~~~~

### FILE: idioms.sh

~~~~
#!/bin/sh
# usage: idioms.sh STORE
# Times jq grouping idioms and dtel prefilters on one store.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
PATH="$here/bin:$PATH"; export PATH
DTEL_STORE=$1; export DTEL_STORE
out=$here/out-$(basename "$DTEL_STORE"); mkdir -p "$out"
TIMEFILE=$out/idioms.time
. "$here/lib.sh"
S="dtel --signal span"
echo "-- grouping idioms over spans"
measure "A slurp, group_by" "$S | jq -s 'group_by(.service) | map({s: .[0].service, n: length})'"
measure "B reduce, counter per key" "$S | jq -n 'reduce inputs as \$r ({}; .[\$r.service] += 1)'"
measure "C reduce, append with +=" "$S | jq -n 'reduce inputs as \$r ({}; .[\$r.service] += [\$r.duration_ns | tonumber]) | map_values(length)'"
measure "D reduce, append with .[length] =" "$S | jq -n 'reduce inputs as \$r ({}; .[\$r.service] |= (.[length] = (\$r.duration_ns | tonumber))) | map_values(length)'"
measure "E project in stream, then group_by" "$S | jq -n '[inputs | [.service, .name, (.duration_ns | tonumber)]] | group_by(.[0:2]) | map({k: .[0][0:2], n: length})'"
measure "F reduce, nested counters (histogram)" "$S | jq -n 'reduce inputs as \$r ({}; .[\$r.service][(\$r.duration_ns | tonumber | log2 | floor | tostring)] += 1)'"
echo "-- whole store"
measure "G dtel slice alone" "dtel slice"
measure "H jq parse only" "dtel slice | jq -c 'select(false)'"
measure "I jq -s length (slurp everything)" "dtel slice | jq -s length"
echo "-- prefilters"
measure "J jq select ERROR logs" "dtel --signal log | jq -c 'select(.sev == \"ERROR\")'"
measure "K same after dtel --regexp" "dtel --signal log --regexp '\"sev\":\"ERROR\"' | jq -c 'select(.sev == \"ERROR\")'"
measure "L dtel --service payment | jq" "dtel --signal span --service payment | jq -c 'select(.status == \"ERROR\")'"
measure "M dtel one-minute window | jq" "dtel --signal span --from 2026-12-13T10:05:00Z --to 2026-12-13T10:06:00Z | jq -c ."
measure "N dtel --trace | jq" "dtel --trace $(dtel slice --signal span --limit 1 | jq -r .trace_id) | jq -c ."
echo "-- DuckDB on the same rows"
measure "O duckdb, group by on stdin NDJSON" "dtel --signal span | duckdb -no-agent -c \"select json->>'service', count(*) from read_json_objects('/dev/stdin') group by 1\""
measure "P duckdb, load all rows into a table" "dtel slice | duckdb -no-agent $out/load-test.duckdb -c \"\$(cat $here/load.sql)\""
~~~~

### FILE: scale.sh

~~~~
#!/bin/sh
# usage: scale.sh STORE [MARKERS]
# Times every recipe on one store without running the oracles.
set -eu
here=$(cd "$(dirname "$0")" && pwd)
PATH="$here/bin:$PATH"; export PATH
DTEL_STORE=$1; export DTEL_STORE
MARKERS=${2:-$(dirname "$DTEL_STORE")/markers}; export MARKERS
out=$here/out-$(basename "$DTEL_STORE"); mkdir -p "$out"
TIMEFILE=$out/scale.time
. "$here/lib.sh"
TRACE=$(dtel slice --signal span --limit 1 | jq -r .trace_id); export TRACE
dtel stats
cd "$here"
for sh in [0-9]*.sh; do
  measure "$sh" "sh -eu -o pipefail $sh"
done
~~~~

### FILE: 01-log-search.sh

~~~~
dtel --signal log --service payment '(?i)timeout' |
jq -rn '[inputs | select(.sev == "ERROR" and .attr["exception.type"] == "UpstreamTimeoutError")]
  | sort_by(.ts) | reverse | .[:20][] | [.ts, .service, .attr["user.id"], .body] | @tsv'
~~~~

### FILE: 02-log-severity-per-minute.sh

~~~~
dtel --signal log |
jq -L . -rn 'include "dtel";
  reduce inputs as $r ({}; .[$r.ts | bucket(60) | tostring][$r.sev] += 1)
  | to_entries | sort_by(.key)[]
  | [(.key | tonumber | todate), (.value as $v | ("DEBUG", "INFO", "WARN", "ERROR") | $v[.] // 0)] | @tsv'
~~~~

### FILE: 03-error-rate.sh

~~~~
dtel --signal span |
jq -rn 'reduce (inputs | select(.kind == "SERVER")) as $r ({};
    .[$r.service] |= {n: (.n + 1), err: (.err + (if $r.status == "ERROR" then 1 else 0 end))})
  | to_entries | sort_by(.key)[]
  | [.key, .value.n, .value.err, (.value.err / .value.n * 1000000 | round)] | @tsv'
~~~~

### FILE: 04-latency-percentiles.sh

~~~~
dtel --signal span |
jq -L . -rn 'include "dtel";
  [inputs | [.service, .name, (.duration_ns | tonumber)]] | group_by(.[0:2])[]
  | (map(.[2]) | sort) as $d
  | [.[0][0], .[0][1], length, ($d | q(0.5), q(0.95), q(0.99) | . / 1000 | round)] | @tsv'
~~~~

### FILE: 05-slowest-spans.sh

~~~~
dtel --signal span |
jq -rn '[inputs | [(.duration_ns | tonumber), .span_id, .service, .name, .trace_id]]
  | sort_by([-.[0], .[1]]) | .[:10][] | @tsv'
~~~~

### FILE: 06-trace-waterfall.sh

~~~~
dtel --signal span --trace "$TRACE" |
jq -L . -rn 'include "dtel";
  [inputs] | (map(.start_ts) | min) as $t0
  | (group_by(.parent_id // "") | INDEX(.[0].parent_id // "")) as $kids
  | def tree($id; $depth):
      ($kids[$id] // []) | sort_by(.start_ts)[]
      | [$depth, (.start_ts | since($t0)), (.duration_ns | tonumber), .service, .name, .status],
        tree(.span_id; $depth + 1);
    tree(""; 0) | @tsv'
~~~~

### FILE: 07-logs-of-failed-traces.sh

~~~~
{
  dtel --signal span |
  jq -cn 'reduce (inputs | select(.parent_id == null and .status == "ERROR")) as $r ({}; .[$r.trace_id] = 1)'
  dtel --signal log
} |
jq -rn 'input as $failed
  | reduce (inputs | select(.trace_id as $t | $t != null and $failed[$t] != null)) as $r ({};
      .[$r.service][$r.sev] += 1)
  | to_entries | sort_by(.key)[] | .key as $s
  | .value | to_entries | sort_by(.key)[] | [$s, .key, .value] | @tsv'
~~~~

### FILE: 08-service-map.sh

~~~~
dtel --signal span |
jq -L . -rn 'include "dtel";
  [inputs | {span_id, parent_id, service, kind, status, d: (.duration_ns | tonumber)}] as $s
  | INDEX($s[] | select(.kind == "CLIENT"); .span_id) as $client
  | [$s[] | select(.kind == "SERVER" and .parent_id != null)
     | . + {from: $client[.parent_id].service} | select(.from != null and .from != .service)]
  | group_by([.from, .service])[]
  | [.[0].from, .[0].service, length, (map(select(.status == "ERROR")) | length),
     (map(.d) | sort | q(0.95) / 1000 | round)] | @tsv'
~~~~

### FILE: 09-top-exceptions.sh

~~~~
dtel --signal log --regexp '"sev":"ERROR"' |
jq -rn 'reduce (inputs | select(.sev == "ERROR")) as $r ({};
    ([$r.service, $r.attr["exception.type"]] | join("\t")) as $k
    | .[$k].n += 1 | .[$k].users[$r.attr["user.id"] // "-"] = 1)
  | to_entries | sort_by([-.value.n, .key]) | .[:10][]
  | "\(.key)\t\(.value.n)\t\(.value.users | length)"'
~~~~

### FILE: 10-gauge-latest.sh

~~~~
dtel --signal metric --regexp '"name":"process.memory.usage"' |
jq -rn 'reduce (inputs | select(.name == "process.memory.usage")) as $r ({};
    $r.res["k8s.pod.name"] as $k
    | if (.[$k].ts // "") < $r.ts then .[$k] = {ts: $r.ts, val: $r.val} else . end)
  | to_entries | sort_by(.key)[] | [.key, .value.ts, .value.val] | @tsv'
~~~~

### FILE: 11-counter-rate.sh

~~~~
dtel --signal metric --regexp '"name":"http.server.request.count"' |
jq -L . -rn 'include "dtel";
  [inputs | select(.name == "http.server.request.count")
   | {k: [.service, .res["k8s.pod.name"], .attr["http.route"], .attr["http.response.status_code"]],
      service, ts, v: (.val | tonumber), code: .attr["http.response.status_code"]}]
  | group_by(.k)
  | map(sort_by(.ts)
      | [range(1; length) as $i
         | {service: .[$i].service, code: .[$i].code, m: (.[$i].ts | bucket(60)),
            inc: (if .[$i].v >= .[$i - 1].v then .[$i].v - .[$i - 1].v else .[$i].v end)}])
  | flatten(1) | group_by([.service, .m])[]
  | [.[0].service, (.[0].m | todate), (map(.inc) | add), (map(select(.code == 500).inc) | add // 0)] | @tsv'
~~~~

### FILE: 12-histogram-quantile.sh

~~~~
dtel --signal metric --regexp '"name":"http.server.request.duration"' |
jq -L . -rn 'include "dtel";
  [inputs | select(.name == "http.server.request.duration")
   | {k: [.service, .attr["http.route"]], pod: .res["k8s.pod.name"], ts,
      n: (.histogram.count | tonumber), c: (.histogram.bucketCounts | map(tonumber)),
      b: .histogram.explicitBounds}]
  | group_by(.k)[] | .[0].k as $k | .[0].b as $b
  | [group_by(.pod)[] | sort_by(.ts) | range(1; length) as $i
     | if .[$i].n >= .[$i - 1].n
       then [.[$i].c, .[$i - 1].c] | transpose | map(.[0] - .[1])
       else .[$i].c end]
  | transpose | map(add)
  | [$k[], add, (hq(0.5; $b), hq(0.95; $b), hq(0.99; $b) | . * 1000 | round)] | @tsv'
~~~~

### FILE: 13-window-lag-moving-avg.sh

~~~~
dtel --signal span --regexp '"kind":"SERVER"' |
jq -L . -rn 'include "dtel";
  reduce (inputs | select(.kind == "SERVER")) as $r ({}; .[$r.service][$r.ts | bucket(60) | tostring] += 1)
  | to_entries | sort_by(.key)[] | .key as $s
  | (.value | to_entries | sort_by(.key | tonumber)) as $b
  | range(0; $b | length) as $i
  | [$s, ($b[$i].key | tonumber | todate), $b[$i].value,
     (if $i > 0 then $b[$i].value - $b[$i - 1].value else "" end),
     ($b[([0, $i - 2] | max):$i + 1] | map(.value) | add / length * 1000 | round)] | @tsv'
~~~~

### FILE: 14-root-cause.sh

~~~~
dtel --signal span --regexp '"status":"ERROR"' |
jq -rn '[inputs | select(.status == "ERROR")] | group_by(.trace_id)
  | [.[] | map(.parent_id) as $parents | (map(select(.parent_id == null))[0]) as $root
     | select($root != null)
     | .[] | select(.span_id | IN($parents[]) | not)
     | [$root.name, .service, .name, .status_message]]
  | group_by(.) | map(.[0] + [length]) | sort_by([-.[4], .[0:4]])[] | @tsv'
~~~~

### FILE: 15-funnel.sh

~~~~
dtel --signal span --service frontend |
jq -L . -rn 'include "dtel";
  [inputs | select(.parent_id == null) | [.attr["user.id"], (.ts | millis), .name]] | group_by(.[0])
  | map([.[] | select(.[2] == "GET /cart") | .[1]] as $cart
      | [.[] | select(.[2] == "POST /checkout") | .[1]] as $buy
      | {cart: ($cart | length > 0),
         converted: any($cart[] as $c | $buy[] | [$c, .]; .[1] > .[0] and .[1] <= .[0] + 300000)})
  | [length, (map(select(.cart)) | length), (map(select(.converted)) | length)] | @tsv'
~~~~

### FILE: 16-log-patterns.sh

~~~~
dtel --signal log |
jq -rn 'reduce inputs as $r ({}; .[$r.body | gsub("[0-9]+(\\.[0-9]+)?"; "<n>")] += 1)
  | to_entries | sort_by([-.value, .key]) | .[:15][] | "\(.value)\t\(.key)"'
~~~~

### FILE: 17-latency-heatmap.sh

~~~~
dtel --signal span --service frontend --regexp '"kind":"SERVER"' |
jq -L . -rn 'include "dtel";
  reduce (inputs | select(.kind == "SERVER")) as $r ({};
    .["\($r.ts | bucket(60))\t\($r.duration_ns | tonumber | log2 | floor)"] += 1)
  | to_entries | map((.key | split("\t") | map(tonumber)) + [.value]) | sort[]
  | [(.[0] | todate), .[1], .[2]] | @tsv'
~~~~

### FILE: 18-self-time.sh

~~~~
dtel --signal span |
jq -rn '[inputs | {service, span_id, parent_id, d: (.duration_ns | tonumber)}] as $s
  | (reduce ($s[] | select(.parent_id != null)) as $r ({}; .[$r.parent_id] += $r.d)) as $kids
  | reduce $s[] as $r ({}; .[$r.service] += $r.d - ($kids[$r.span_id] // 0))
  | add as $total | to_entries | sort_by(-.value)[]
  | [.key, (.value / 1000000 | round), (.value / $total * 10000 | round)] | @tsv'
~~~~

### FILE: 19-trace-stats-having.sh

~~~~
dtel --signal span |
jq -L . -rn 'include "dtel";
  [inputs | [.trace_id, .service, .parent_id == null, .name, (.duration_ns | tonumber), .status == "ERROR"]]
  | group_by(.[0])
  | map({spans: length, services: (map(.[1]) | unique | length),
         root: (map(select(.[2]))[0]), err: any(.[]; .[5])}
      | select(.spans >= 10 and .services >= 4 and .root != null))
  | group_by(.root[3])[] | (map(.root[4]) | sort) as $d
  | [.[0].root[3], length, (map(select(.err)) | length), ($d | q(0.5), q(0.99) | . / 1000 | round)] | @tsv'
~~~~

### FILE: 20-event-deltas.sh

~~~~
dtel --signal span --regexp '"kind":"SERVER"' |
jq -L . -rn 'include "dtel";
  def freq: length as $n | reduce .[].kv[] as $k ({}; .[$k] += 1) | map_values(. / $n);
  [inputs | select(.kind == "SERVER")
   | {d: (.duration_ns | tonumber),
      kv: (.attr + {service, name, status, pod: .res["k8s.pod.name"]} | del(.["user.id"])
           | to_entries | map("\(.key)=\(.value)"))}]
  | (map(.d) | sort | q(0.95)) as $cut
  | (map(select(.d > $cut)) | freq) as $slow | (map(select(.d <= $cut)) | freq) as $rest
  | [$slow + $rest | keys[] | {k: ., slow: ($slow[.] // 0), rest: ($rest[.] // 0)}]
  | sort_by([-((.slow - .rest) | fabs), .k]) | .[:12][]
  | [.k, (.slow * 10000 | round), (.rest * 10000 | round)] | @tsv'
~~~~

### FILE: 21-per-marker-step.sh

~~~~
{
  jq -cs 'sort_by(.ts)' "$MARKERS"/*.json
  dtel --signal span,log
} |
jq -rn 'input as $marks
  | reduce inputs as $r ({};
      (last($marks[] | select(.ts <= $r.ts)) | .name // "(before first marker)") as $step
      | .[$step] |= {spans: (.spans + (if $r.signal == "span" then 1 else 0 end)),
                     span_errors: (.span_errors + (if $r.status == "ERROR" then 1 else 0 end)),
                     error_logs: (.error_logs + (if $r.sev == "ERROR" then 1 else 0 end))})
  | . as $agg | ("(before first marker)", $marks[].name) | select($agg[.] != null)
  | [., $agg[.].spans, $agg[.].span_errors, $agg[.].error_logs] | @tsv'
~~~~

### FILE: 22-anomaly-window-fill.sh

~~~~
dtel --signal log --regexp '"sev":"ERROR"' |
jq -L . -rn --argjson from 1797156000 --argjson to 1797156600 'include "dtel";
  (reduce (inputs | select(.sev == "ERROR")) as $r ({}; .[$r.ts | bucket(10) | tostring] += 1)) as $c
  | [range($from; $to; 10) | {t: ., n: ($c[tostring] // 0)}] as $b
  | range(1; $b | length) as $i
  | ($b[([0, $i - 30] | max):$i] | map(.n)) as $w
  | ($w | add / length) as $avg
  | ($w | map(. - $avg | . * .) | add / length | sqrt) as $sd
  | [($b[$i].t | todate), $b[$i].n, ([$b[$i].n - ($avg + 2 * $sd), 0] | max * 1000 | round)] | @tsv'
~~~~

### FILE: 01-log-search.sql

~~~~
select ts, service, attr->>'$."user.id"', body from t
where signal='log' and service='payment' and sev='ERROR' and body ilike '%timeout%'
  and attr->>'$."exception.type"' = 'UpstreamTimeoutError'
order by ts desc limit 20;
~~~~

### FILE: 02-log-severity-per-minute.sql

~~~~
select strftime(to_timestamp(ts // 60000000000 * 60), '%Y-%m-%dT%H:%M:%SZ'),
  count(*) filter (sev='DEBUG'), count(*) filter (sev='INFO'),
  count(*) filter (sev='WARN'), count(*) filter (sev='ERROR')
from t where signal='log' group by 1 order by 1;
~~~~

### FILE: 03-error-rate.sql

~~~~
select service, count(*), count(*) filter (status='ERROR'),
  round(count(*) filter (status='ERROR') / count(*) * 1000000)::BIGINT
from t where signal='span' and kind='SERVER' group by 1 order by 1;
~~~~

### FILE: 04-latency-percentiles.sql

~~~~
select service, name, count(*),
  round(quantile_cont(duration_ns, 0.5) / 1000)::BIGINT,
  round(quantile_cont(duration_ns, 0.95) / 1000)::BIGINT,
  round(quantile_cont(duration_ns, 0.99) / 1000)::BIGINT
from t where signal='span' group by 1, 2 order by 1, 2;
~~~~

### FILE: 05-slowest-spans.sql

~~~~
select duration_ns, span_id, service, name, trace_id from t where signal='span'
order by duration_ns desc, span_id limit 10;
~~~~

### FILE: 06-trace-waterfall.sql

~~~~
with recursive s as (select * from t where signal='span' and trace_id=getenv('TRACE')),
tree as (
  select span_id, 0 depth, [start_ts] path, start_ts, duration_ns, service, name, status
  from s where parent_id is null
  union all
  select c.span_id, p.depth + 1, list_append(p.path, c.start_ts), c.start_ts, c.duration_ns, c.service, c.name, c.status
  from s c join tree p on c.parent_id = p.span_id)
select depth, start_ts - (select min(start_ts) from s), duration_ns, service, name, status
from tree order by path;
~~~~

### FILE: 07-logs-of-failed-traces.sql

~~~~
select service, sev, count(*) from t where signal='log' and trace_id in (
  select trace_id from t where signal='span' and parent_id is null and status='ERROR')
group by 1, 2 order by 1, 2;
~~~~

### FILE: 08-service-map.sql

~~~~
select p.service, c.service, count(*), count(*) filter (c.status='ERROR'),
  round(quantile_cont(c.duration_ns, 0.95) / 1000)::BIGINT
from t c join t p on c.parent_id = p.span_id
where c.signal='span' and p.signal='span' and c.kind='SERVER' and p.kind='CLIENT' and p.service <> c.service
group by 1, 2 order by 1, 2;
~~~~

### FILE: 09-top-exceptions.sql

~~~~
select service, attr->>'$."exception.type"' e, count(*) n, count(distinct attr->>'$."user.id"')
from t where signal='log' and sev='ERROR' group by 1, 2 order by n desc, service, e limit 10;
~~~~

### FILE: 10-gauge-latest.sql

~~~~
select res->>'$."k8s.pod.name"' pod, max(ts), arg_max(val, ts)
from t where signal='metric' and name='process.memory.usage' group by 1 order by 1;
~~~~

### FILE: 11-counter-rate.sql

~~~~
with p as (
  select service, ts, val::BIGINT v, (attr->>'$."http.response.status_code"')::INT code,
    lag(val::BIGINT) over (partition by service, res->>'$."k8s.pod.name"', attr->>'$."http.route"',
      attr->>'$."http.response.status_code"' order by ts) prev
  from t where signal='metric' and name='http.server.request.count'),
i as (select service, ts // 60000000000 * 60 m, code, case when v >= prev then v - prev else v end inc
  from p where prev is not null)
select service, strftime(to_timestamp(m), '%Y-%m-%dT%H:%M:%SZ'), sum(inc)::BIGINT,
  coalesce(sum(inc) filter (code=500), 0)::BIGINT
from i group by service, m order by service, m;
~~~~

### FILE: 12-histogram-quantile.sql

~~~~
with p as (
  select service, res->>'$."k8s.pod.name"' pod, attr->>'$."http.route"' route, ts,
    (hist->>'count')::BIGINT n, from_json(hist->'bucketCounts', '["BIGINT"]') bc
  from t where signal='metric' and name='http.server.request.duration'),
u as (select service, pod, route, ts, n, unnest(bc) c, generate_subscripts(bc, 1) idx from p),
l as (select *, lag(n) over w pn, lag(c) over w pc from u
  window w as (partition by service, pod, route, idx order by ts)),
b as (select service, route, idx, sum(case when n >= pn then c - pc else c end) c
  from l where pn is not null group by all),
c as (select *, sum(c) over (partition by service, route order by idx) cum,
    sum(c) over (partition by service, route) tot from b),
bounds as (select [5,10,25,50,75,100,250,500,750,1000,2500,5000,7500,10000]::DOUBLE[] eb),
qs as (select unnest([0.5, 0.95, 0.99]) p),
r as (select service, route, tot, p, min(idx) idx from c, qs where cum >= p * tot group by all),
v as (select r.service, r.route, r.tot, r.p,
    case when r.idx > len(eb) then eb[len(eb)]
      else coalesce(eb[r.idx - 1], 0) + (eb[r.idx] - coalesce(eb[r.idx - 1], 0)) * ((r.p * r.tot - (c.cum - c.c)) / c.c) end val
  from r join c on c.service = r.service and c.route = r.route and c.idx = r.idx, bounds)
select service, route, any_value(tot)::BIGINT,
  round(max(val) filter (p = 0.5) * 1000)::BIGINT, round(max(val) filter (p = 0.95) * 1000)::BIGINT,
  round(max(val) filter (p = 0.99) * 1000)::BIGINT
from v group by 1, 2 order by 1, 2;
~~~~

### FILE: 13-window-lag-moving-avg.sql

~~~~
with b as (select service, ts // 60000000000 * 60 m, count(*) n
  from t where signal='span' and kind='SERVER' group by 1, 2)
select service, strftime(to_timestamp(m), '%Y-%m-%dT%H:%M:%SZ'), n,
  n - lag(n) over (partition by service order by m),
  round(avg(n) over (partition by service order by m rows between 2 preceding and current row) * 1000)::BIGINT
from b order by service, m;
~~~~

### FILE: 14-root-cause.sql

~~~~
with e as (select * from t where signal='span' and status='ERROR')
select r.name, l.service, l.name, l.status_message, count(*) n
from e l join e r on r.trace_id = l.trace_id and r.parent_id is null
where not exists (select 1 from e c where c.parent_id = l.span_id)
group by all order by n desc, 1, 2, 3, 4;
~~~~

### FILE: 15-funnel.sql

~~~~
with e as (select attr->>'$."user.id"' u, ts // 1000000 ms, name from t
  where signal='span' and service='frontend' and parent_id is null)
select (select count(distinct u) from e),
  (select count(distinct u) from e where name='GET /cart'),
  (select count(distinct c.u) from e c join e k on k.u = c.u
    where c.name='GET /cart' and k.name='POST /checkout' and k.ms > c.ms and k.ms <= c.ms + 300000);
~~~~

### FILE: 16-log-patterns.sql

~~~~
select count(*) n, regexp_replace(body, '[0-9]+(\.[0-9]+)?', '<n>', 'g') p
from t where signal='log' group by 2 order by n desc, p limit 15;
~~~~

### FILE: 17-latency-heatmap.sql

~~~~
select strftime(to_timestamp(ts // 60000000000 * 60), '%Y-%m-%dT%H:%M:%SZ') m,
  floor(log2(duration_ns))::INT b, count(*)
from t where signal='span' and service='frontend' and kind='SERVER' group by 1, 2 order by 1, 2;
~~~~

### FILE: 18-self-time.sql

~~~~
with s as (select * from t where signal='span'),
k as (select parent_id, sum(duration_ns) d from s where parent_id is not null group by 1),
x as (select s.service, sum(s.duration_ns - coalesce(k.d, 0)) self from s left join k on k.parent_id = s.span_id group by 1)
select service, round(self / 1000000)::BIGINT, round(self / (select sum(self) from x) * 10000)::BIGINT
from x order by self desc;
~~~~

### FILE: 19-trace-stats-having.sql

~~~~
with g as (select trace_id, count(*) spans, count(distinct service) services, bool_or(status='ERROR') err
  from t where signal='span' group by 1 having count(*) >= 10 and count(distinct service) >= 4)
select r.name, count(*), count(*) filter (g.err),
  round(quantile_cont(r.duration_ns, 0.5) / 1000)::BIGINT, round(quantile_cont(r.duration_ns, 0.99) / 1000)::BIGINT
from g join t r on r.trace_id = g.trace_id and r.signal='span' and r.parent_id is null
group by 1 order by 1;
~~~~

### FILE: 21-per-marker-step.sql

~~~~
with m as (select name, ts::BIGINT ts from read_json(getenv('MARKERS') || '/*.json', columns={name: 'VARCHAR', ts: 'VARCHAR'})),
r as (select t.signal, t.status, t.sev, coalesce(m.name, '(before first marker)') step, m.ts mts
  from (select * from t where signal in ('span', 'log')) t asof left join m on t.ts >= m.ts)
select step, count(*) filter (signal='span'), count(*) filter (status='ERROR'), count(*) filter (sev='ERROR')
from r group by step, mts order by mts nulls first;
~~~~

### FILE: 22-anomaly-window-fill.sql

~~~~
with c as (select ts // 10000000000 * 10 t, count(*) n from t where signal='log' and sev='ERROR' group by 1),
b as (select g.t, coalesce(c.n, 0) n from (select unnest(generate_series(1797156000, 1797156590, 10)) t) g left join c using (t)),
a as (select t, n, avg(n) over w a, stddev_pop(n) over w s from b
  window w as (order by t rows between 30 preceding and 1 preceding))
select strftime(to_timestamp(t), '%Y-%m-%dT%H:%M:%SZ'), n, round(greatest(n - (a + 2 * s), 0) * 1000)::BIGINT
from a where a is not null order by t;
~~~~

### FILE: 20-event-deltas.py

~~~~
import json, sys, collections
rows = []
for line in sys.stdin:
    r = json.loads(line)
    if r["signal"] != "span" or r.get("kind") != "SERVER":
        continue
    a = dict(r["attr"]); a.update(service=r["service"], name=r["name"], status=r["status"], pod=r["res"]["k8s.pod.name"])
    a.pop("user.id", None)
    rows.append((int(r["duration_ns"]), ["%s=%s" % kv for kv in a.items()]))
d = sorted(x for x, _ in rows)
x = 0.95 * (len(d) - 1); i = int(x)
cut = d[i] + (d[min(i + 1, len(d) - 1)] - d[i]) * (x - i)
def freq(sel):
    c = collections.Counter(k for _, kv in sel for k in kv)
    return {k: v / len(sel) for k, v in c.items()}
slow, rest = freq([r for r in rows if r[0] > cut]), freq([r for r in rows if r[0] <= cut])
keys = sorted(set(slow) | set(rest), key=lambda k: (-abs(slow.get(k, 0) - rest.get(k, 0)), k.encode()))
for k in keys[:12]:
    print("%s\t%d\t%d" % (k, round(slow.get(k, 0) * 10000), round(rest.get(k, 0) * 10000)))
~~~~

## Appendix B: recorded output

### RESULT: results/run-small.txt

```
01-log-search                same rows=12   jq= 0.06s rss=  15MB oracle= 0.05s
02-log-severity-per-minute   same rows=11   jq= 0.10s rss=  14MB oracle= 0.05s
03-error-rate                same rows=6    jq= 0.13s rss=  16MB oracle= 0.05s
04-latency-percentiles       same rows=20   jq= 0.15s rss=  16MB oracle= 0.05s
05-slowest-spans             same rows=10   jq= 0.14s rss=  16MB oracle= 0.05s
06-trace-waterfall           same rows=12   jq= 0.07s rss=  16MB oracle= 0.05s
07-logs-of-failed-traces     same rows=14   jq= 0.15s rss=  16MB oracle= 0.05s
08-service-map               same rows=6    jq= 0.15s rss=  17MB oracle= 0.05s
09-top-exceptions            same rows=10   jq= 0.06s rss=  14MB oracle= 0.05s
10-gauge-latest              same rows=12   jq= 0.06s rss=  14MB oracle= 0.05s
11-counter-rate              same rows=66   jq= 0.08s rss=  14MB oracle= 0.05s
12-histogram-quantile        same rows=10   jq= 0.09s rss=  14MB oracle= 0.06s
13-window-lag-moving-avg     same rows=63   jq= 0.10s rss=  16MB oracle= 0.05s
14-root-cause                same rows=9    jq= 0.08s rss=  16MB oracle= 0.05s
15-funnel                    same rows=1    jq= 0.09s rss=  16MB oracle= 0.05s
16-log-patterns              same rows=15   jq= 0.20s rss=  14MB oracle= 0.05s
17-latency-heatmap           same rows=83   jq= 0.08s rss=  16MB oracle= 0.05s
18-self-time                 same rows=6    jq= 0.18s rss=  16MB oracle= 0.05s
19-trace-stats-having        same rows=1    jq= 0.15s rss=  16MB oracle= 0.05s
20-event-deltas              same rows=12   jq= 0.22s rss=  16MB oracle= 0.13s
21-per-marker-step           same rows=5    jq= 0.26s rss=  17MB oracle= 0.05s
22-anomaly-window-fill       same rows=59   jq= 0.06s rss=  14MB oracle= 0.05s
```

### RESULT: results/run-large.txt

```
01-log-search                same rows=20   jq= 0.35s rss=  19MB oracle= 0.05s
02-log-severity-per-minute   same rows=11   jq= 1.09s rss=  19MB oracle= 0.06s
03-error-rate                same rows=6    jq= 1.64s rss=  20MB oracle= 0.05s
04-latency-percentiles       same rows=20   jq= 2.37s rss=  92MB oracle= 0.06s
05-slowest-spans             same rows=10   jq= 2.10s rss= 150MB oracle= 0.05s
06-trace-waterfall           same rows=14   jq= 0.60s rss=  19MB oracle= 0.05s
07-logs-of-failed-traces     same rows=17   jq= 1.94s rss=  19MB oracle= 0.06s
08-service-map               same rows=6    jq= 2.16s rss= 232MB oracle= 0.06s
09-top-exceptions            same rows=10   jq= 0.33s rss=  19MB oracle= 0.06s
10-gauge-latest              same rows=12   jq= 0.06s rss=  14MB oracle= 0.05s
11-counter-rate              same rows=66   jq= 0.09s rss=  14MB oracle= 0.06s
12-histogram-quantile        same rows=10   jq= 0.09s rss=  14MB oracle= 0.06s
13-window-lag-moving-avg     same rows=64   jq= 1.02s rss=  19MB oracle= 0.05s
14-root-cause                same rows=14   jq= 0.68s rss=  19MB oracle= 0.06s
15-funnel                    same rows=1    jq= 0.85s rss=  20MB oracle= 0.06s
16-log-patterns              same rows=15   jq= 3.07s rss=  19MB oracle= 0.06s
17-latency-heatmap           same rows=104  jq= 0.63s rss=  20MB oracle= 0.05s
18-self-time                 same rows=6    jq= 2.78s rss= 183MB oracle= 0.07s
19-trace-stats-having        same rows=1    jq= 2.22s rss= 129MB oracle= 0.07s
20-event-deltas              same rows=12   jq= 3.51s rss= 133MB oracle= 1.36s
21-per-marker-step           same rows=5    jq= 4.25s rss=  19MB oracle= 0.07s
22-anomaly-window-fill       same rows=59   jq= 0.33s rss=  19MB oracle= 0.05s
```

### RESULT: results/idioms-large.txt

```
-- grouping idioms over spans
   1.81s    814MB  A slurp, group_by
   1.79s     19MB  B reduce, counter per key
  18.61s     65MB  C reduce, append with +=
  18.77s     64MB  D reduce, append with .[length] =
   2.20s     89MB  E project in stream, then group_by
   1.94s     19MB  F reduce, nested counters (histogram)
-- whole store
   0.90s     20MB  G dtel slice alone
   1.82s     19MB  H jq parse only
   1.91s   1209MB  I jq -s length (slurp everything)
-- prefilters
   0.61s     19MB  J jq select ERROR logs
   0.30s     19MB  K same after dtel --regexp
   0.57s     19MB  L dtel --service payment | jq
   0.59s     19MB  M dtel one-minute window | jq
   0.83s     20MB  N dtel --trace | jq
-- DuckDB on the same rows
   0.72s    362MB  O duckdb, group by on stdin NDJSON
   1.44s   1374MB  P duckdb, load all rows into a table
```

### RESULT: results/scale-xl.txt

```
{"state":"complete","logs":649199,"spans":1192848,"metrics":5760,"span_errors":14406,"first_ts":"1797156000003857553","last_ts":"1797156601316269697"}
   1.54s     20MB  01-log-search.sh
   5.29s     19MB  02-log-severity-per-minute.sh
   8.02s     20MB  03-error-rate.sh
  12.48s    449MB  04-latency-percentiles.sh
  11.24s    751MB  05-slowest-spans.sh
   2.77s     20MB  06-trace-waterfall.sh
   9.47s     20MB  07-logs-of-failed-traces.sh
  10.90s   1138MB  08-service-map.sh
   1.43s     20MB  09-top-exceptions.sh
   0.03s     14MB  10-gauge-latest.sh
   0.06s     14MB  11-counter-rate.sh
   0.06s     14MB  12-histogram-quantile.sh
   4.92s     19MB  13-window-lag-moving-avg.sh
   3.22s     54MB  14-root-cause.sh
   4.03s     80MB  15-funnel.sh
  15.19s     20MB  16-log-patterns.sh
   2.98s     20MB  17-latency-heatmap.sh
  14.61s    908MB  18-self-time.sh
  12.22s    629MB  19-trace-stats-having.sh
  18.29s    663MB  20-event-deltas.sh
  23.55s     20MB  21-per-marker-step.sh
   1.47s     19MB  22-anomaly-window-fill.sh
```
