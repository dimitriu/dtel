# ClickStack / clickhouseexporter SQL catalogue (fetched 2026-12-13)

All SQL below was copied from files fetched with curl. Three things to know before using it:

- **Macros:** dashboard SQL contains `$__timeFilter(...)`, `$__timeInterval(...)`, `$__filters`, `${var}` and `{name:Type}` placeholders. They are reproduced as published; the documented expansions are in Q20.
- **HyperDX-generated SQL:** this comes from Jest snapshot files. I removed the enclosing quotes and unescaped the backticks; the text is otherwise unchanged.
- **Schema drift:** several doc examples use a `TimestampTime` column that the current `otel_logs` schemas do not have (see 1.7).

Raw downloads are in `/private/tmp/claude-501/s/496371685298/scratchpad/dl` (scratchpad, may be cleared).

## Section 1: Schemas

### 1.1 clickhouseexporter defaults (Map mode), main at 575caa9

Source: https://github.com/open-telemetry/opentelemetry-collector-contrib/tree/575caa96947f096d4bbf8a8765b8b82186ae5aa5/exporter/clickhouseexporter/internal/sqltemplates

CODEC, COMMENT and INDEX clauses are omitted from the column lists below.

**otel_logs** (`logs_table.sql`)
```
Timestamp DateTime64(9)
TraceId String
SpanId String
TraceFlags UInt8
SeverityText LowCardinality(String)
SeverityNumber UInt8
ServiceName LowCardinality(String)
Body String
ResourceSchemaUrl LowCardinality(String)
ResourceAttributes Map(LowCardinality(String), String)
ScopeSchemaUrl LowCardinality(String)
ScopeName String
ScopeVersion LowCardinality(String)
ScopeAttributes Map(LowCardinality(String), String)
LogAttributes Map(LowCardinality(String), String)
EventName String
`__otel_materialized_k8s.cluster.name` LowCardinality(String) MATERIALIZED ResourceAttributes['k8s.cluster.name']
  (same pattern for k8s.container.name, k8s.deployment.name, k8s.namespace.name,
   k8s.node.name, k8s.pod.name, k8s.pod.uid, deployment.environment.name)
PARTITION BY toDate(Timestamp)
ORDER BY (toStartOfFiveMinutes(Timestamp), ServiceName, Timestamp)
```

**otel_traces** (`traces_table.sql`)
```
Timestamp DateTime64(9)
TraceId String
SpanId String
ParentSpanId String
TraceState String
SpanName LowCardinality(String)
SpanKind LowCardinality(String)
ServiceName LowCardinality(String)
ResourceAttributes Map(LowCardinality(String), String)
ScopeName String
ScopeVersion String
ScopeAttributes Map(LowCardinality(String), String)
SpanAttributes Map(LowCardinality(String), String)
Duration UInt64
StatusCode LowCardinality(String)
StatusMessage String
Events Nested (Timestamp DateTime64(9), Name LowCardinality(String), Attributes Map(LowCardinality(String), String))
Links Nested (TraceId String, SpanId String, TraceState String, Attributes Map(LowCardinality(String), String))
ResourceAttributeItems Array(String) ALIAS arrayMap(kv -> concat(kv.1, '=', kv.2), CAST(ResourceAttributes, 'Array(Tuple(String, String))'))
SpanAttributeItems Array(String) ALIAS arrayMap(kv -> concat(kv.1, '=', kv.2), CAST(SpanAttributes, 'Array(Tuple(String, String))'))
PARTITION BY toDate(Timestamp)
PRIMARY KEY (ServiceName, SpanName, toDateTime(Timestamp))
ORDER BY (ServiceName, SpanName, toDateTime(Timestamp), Timestamp)
```

**Trace-id lookup table and materialized view** (verbatim templates; the README queries the table as `otel_traces_trace_id_ts`)
```sql
CREATE TABLE IF NOT EXISTS {{ident .Database}}.{{ident .TableName}} {{.ClusterString}} (
    TraceId String CODEC(ZSTD(3)),
{{- if .AggregatingEngine}}
    Start SimpleAggregateFunction(min, DateTime) CODEC(ZSTD(3)),
    End SimpleAggregateFunction(max, DateTime) CODEC(ZSTD(3))
{{- else}}
    Start DateTime CODEC(ZSTD(3)),
    End DateTime CODEC(ZSTD(3))
{{- end}}
) ENGINE = {{.Engine}}
PARTITION BY toStartOfWeek(Start)
{{- if .AggregatingEngine}}
ORDER BY (TraceId)
{{- else}}
ORDER BY (TraceId, Start)
{{- end}}
{{.TTL}}
SETTINGS index_granularity = 8192, ttl_only_drop_parts = 1
```
```sql
CREATE MATERIALIZED VIEW IF NOT EXISTS {{ident .Database}}.{{ident .ViewName}} {{.ClusterString}}
TO {{ident .Database}}.{{ident .TableName}}
AS SELECT
    TraceId,
    min(toDateTime(Timestamp)) AS Start,
    max(toDateTime(Timestamp)) AS End
FROM {{ident .Database}}.{{ident .SourceTableName}}
WHERE TraceId != ''
GROUP BY TraceId
```

**Metrics tables.** Exporter default names: `otel_metrics_gauge`, `otel_metrics_sum`, `otel_metrics_histogram`, `otel_metrics_exp_histogram`, `otel_metrics_summary`.

Columns common to all five:
```
ResourceAttributes Map(LowCardinality(String), String)
ResourceSchemaUrl String
ScopeName String
ScopeVersion String
ScopeAttributes Map(LowCardinality(String), String)
ScopeDroppedAttrCount UInt32
ScopeSchemaUrl String
ServiceName LowCardinality(String)
MetricName LowCardinality(String)
MetricDescription String
MetricUnit String
Attributes Map(LowCardinality(String), String)
StartTimeUnix DateTime
TimeUnix DateTime
Flags UInt32
PARTITION BY toDate(TimeUnix)
ORDER BY (ServiceName, MetricName, toStartOfHour(TimeUnix), cityHash64(Attributes), TimeUnix)
```

Per-type columns:
```
gauge:         Value Float64;
               Exemplars Nested (FilteredAttributes Map(LowCardinality(String), String), TimeUnix DateTime,
                                 Value Float64, SpanId String, TraceId String)
sum:           gauge columns + AggregationTemporality Int32, IsMonotonic Boolean
histogram:     Count UInt64, Sum Float64, BucketCounts Array(UInt64), ExplicitBounds Array(Float64),
               Exemplars Nested(...same...), Min Float64, Max Float64, AggregationTemporality Int32
exp histogram: Count UInt64, Sum Float64, Scale Int32, ZeroCount UInt64, PositiveOffset Int32,
               PositiveBucketCounts Array(UInt64), NegativeOffset Int32, NegativeBucketCounts Array(UInt64),
               Exemplars Nested(...same...), Min Float64, Max Float64, AggregationTemporality Int32
summary:       Count UInt64, Sum Float64, ValueAtQuantiles Nested(Quantile Float64, Value Float64)
```

### 1.2 clickhouseexporter JSON mode (`json: true`)

Source: `logs_json_table.sql` and `traces_json_table.sql` in the same directory.

- `ResourceAttributes`, `ScopeAttributes`, `LogAttributes` and `SpanAttributes` are type `JSON`.
- Added key-list columns of type `Array(LowCardinality(String))`: `ResourceAttributesKeys`, `ScopeAttributesKeys`, `LogAttributesKeys`, `SpanAttributesKeys`.
- `Events.Attributes` and `Links.Attributes` are `JSON`.
- The JSON traces table has no `ScopeAttributes` column.

### 1.3 ClickStack schema (HyperDX seed files)

Source: https://github.com/hyperdxio/hyperdx/tree/9b96252b29e6bd95534120456f4e5fa0e82b2af6/docker/otel-collector/schema/seed

All 8 CREATE TABLE statements on the live page https://clickhouse.com/docs/clickstack/ingesting-data/schemas matched these seed files exactly after whitespace normalization.

Differences from the exporter templates:

- **otel_logs**
  - Materialized columns are prefixed `__hdx_materialized_` instead of `__otel_materialized_`.
  - Extra column: `__hdx_materialized_session.id String MATERIALIZED LogAttributes['session.id']`.
  - Extra ALIAS columns `ResourceAttributeItems`, `ScopeAttributeItems`, `LogAttributeItems`, all `Array(String)`, defined as `arrayMap((arr) -> concat(arr.1, '=', arr.2), <Map>::Array(Tuple(String, String)))`.
  - Same ORDER BY as the exporter.
- **otel_traces**
  - No `ScopeAttributes` column.
  - Events and Links are declared flattened: `Events.Timestamp Array(DateTime64(9))`, `Events.Name Array(LowCardinality(String))`, `Events.Attributes Array(Map(LowCardinality(String), String))`, `Links.TraceId Array(String)`, `Links.SpanId Array(String)`, `Links.TraceState Array(String)`, `Links.Attributes Array(Map(LowCardinality(String), String))`.
  - Extra: `__hdx_materialized_rum.sessionId String MATERIALIZED ResourceAttributes['rum.sessionId']`.
  - Extra: `SampleRate UInt64 MATERIALIZED greatest(toUInt64OrZero(SpanAttributes['SampleRate']), 1)`.
  - `ORDER BY (ServiceName, SpanName, toDateTime(Timestamp))`.
- **Metrics**
  - Same columns as 1.1, with Nested columns declared flattened (`Exemplars.FilteredAttributes Array(Map(...))`, `Exemplars.TimeUnix Array(DateTime)`, `Exemplars.Value Array(Float64)`, `Exemplars.SpanId Array(String)`, `Exemplars.TraceId Array(String)`, `ValueAtQuantiles.Quantile Array(Float64)`, `ValueAtQuantiles.Value Array(Float64)`).
  - `IsMonotonic` is `Bool`.
  - The exponential histogram table is named `otel_metrics_exponential_histogram`.
- **hyperdx_sessions**
  - Log-shaped columns (Timestamp through LogAttributes, no EventName) plus `TimestampTime DateTime DEFAULT toDateTime(Timestamp)`.
  - `PARTITION BY toDate(TimestampTime)`, `PRIMARY KEY (ServiceName, TimestampTime)`, `ORDER BY (ServiceName, TimestampTime, Timestamp)`.
- **Rollups**
  - `otel_logs_kv_rollup_15m` and `otel_traces_kv_rollup_15m`: `(Timestamp DateTime, ColumnIdentifier LowCardinality(String), Key LowCardinality(String), Value String, count UInt64)`, `ENGINE = SummingMergeTree`, `ORDER BY (ColumnIdentifier, Key, Timestamp, Value)`.
  - Each is fed by a materialized view of the form `WITH elements AS (SELECT 'NativeColumn' AS ColumnIdentifier, toStartOfFifteenMinutes(Timestamp) AS Timestamp, '<col>' AS Key, CAST(<col> AS String) AS Value FROM otel_logs UNION ALL ...) SELECT Timestamp, ColumnIdentifier, Key, Value, count() AS count FROM elements GROUP BY Timestamp, ColumnIdentifier, Key, Value`.
- **metrics_ts**: `CREATE TABLE IF NOT EXISTS ${DATABASE}.metrics_ts ENGINE = TimeSeries SETTINGS allow_experimental_time_series_table = 1;`
- **Trace-id lookup:** of the seed files I downloaded (00002 to 00008), none defines an `otel_traces_trace_id_ts` table or view.

### 1.4 Older schema shown in the ClickHouse "build your own" docs (otelcol-contrib v0.102.1)

Source: https://clickhouse.com/docs/guides/use-cases/observability/build-your-own/integrating-opentelemetry

- **otel_logs:** `TraceFlags UInt32`, `SeverityNumber Int32`, no `EventName`; `ORDER BY (ServiceName, SeverityText, toUnixTimestamp(Timestamp), TraceId)`.
- **otel_traces:** `Duration Int64`; `ORDER BY (ServiceName, SpanName, toUnixTimestamp(Timestamp), TraceId)`.
- **Lookup table** (schema-design page): `otel_traces_trace_id_ts (TraceId String, Start DateTime64(9), End DateTime64(9))`, `ORDER BY (TraceId, toUnixTimestamp(Start))`. Its view selects `min(Timestamp) AS Start, max(Timestamp) AS End ... WHERE TraceId != '' GROUP BY TraceId`.

### 1.5 TimestampTime

- The current exporter `logs_table.sql` and the HyperDX `otel_logs` seed have no `TimestampTime` column.
- A test comment in grafana/clickhouse-datasource (`src/data/sqlGenerator.test.ts`, commit e573375) says collector-contrib v0.151.0+ "dropped the TimestampTime column from otel_logs".
- Q19, Q21, Q24, Q33 and Q77 reference `TimestampTime` on `otel_logs`.

## Section 2: Queries

Source keys:

| Key | Source |
|---|---|
| S1 | https://github.com/open-telemetry/opentelemetry-collector-contrib/blob/575caa96947f096d4bbf8a8765b8b82186ae5aa5/exporter/clickhouseexporter/README.md |
| S2 | https://clickhouse.com/docs/clickstack/features/dashboards/sql-visualizations |
| S3 | https://clickhouse.com/docs/clickstack/features/alerts |
| S4 | https://clickhouse.com/docs/clickstack/managing/materialized-views |
| S5 | https://clickhouse.com/docs/clickstack/managing/performance-tuning |
| S6 | https://clickhouse.com/docs/clickstack/ingesting-data/trace-sampling |
| S7 | https://clickhouse.com/docs/guides/use-cases/observability/build-your-own/schema-design |
| S8 | https://clickhouse.com/docs/guides/use-cases/observability/build-your-own/grafana |
| S9 | https://clickhouse.com/blog/storing-traces-and-spans-open-telemetry-in-clickhouse |
| S10 | https://clickhouse.com/blog/clickstack-faster-observability |
| S11 | https://clickhouse.com/blog/event-patterns-clickstack |
| S12 | https://clickhouse.com/resources/engineering/tail-latency |
| S13 | https://clickhouse.com/resources/engineering/what-is-distributed-tracing |
| S14 | https://clickhouse.com/resources/engineering/observability-architecture |
| S15 | https://github.com/grafana/clickhouse-datasource/blob/e57337548a13f2a742bd29b2fdc01825112affa7/src/dashboards/otel-logs-explorer.json |
| S16 | same repo and commit: `src/dashboards/otel-traces-explorer.json` |
| S17 | same repo and commit: `src/dashboards/otel-service-dashboard.json` |
| S18 | same repo and commit: `src/data/sqlGenerator.test.ts` |
| S19 | https://github.com/ClickHouse/opentelemetry-demo/blob/d658416d6b36381126eba4416877b6518c320921/src/grafana/provisioning/dashboards/demo/opentelemetry-clickhouse.json |
| S20 | https://github.com/hyperdxio/hyperdx/blob/9b96252b29e6bd95534120456f4e5fa0e82b2af6/packages/common-utils/src/__tests__/__snapshots__/renderChartConfig.test.ts.snap |
| S21 | same repo and commit: `packages/common-utils/src/__tests__/__snapshots__/builderToRawSql.test.ts.snap` |
| S22 | same repo and commit: `packages/common-utils/src/__tests__/queryParser.test.ts` |
| S23 | same repo and commit: `packages/app/src/hooks/useServiceMap.tsx` |
| S24 | same repo and commit: `packages/app/src/components/DBTraceWaterfallChart.tsx` |
| S25 | same repo and commit: `packages/app/src/components/DBHeatmapChart/heatmapQueries.ts` |
| S26 | same repo and commit: `packages/app/src/sessions.ts` |
| S27 | https://clickhouse.com/docs/clickstack/migration/elastic/search |
| S28 | https://clickhouse.com/blog/whats-new-in-clickstack-december-2025 |

### A. Log search and filter

**Q1. Find any log** [S1]
```sql
SELECT Timestamp as log_time, Body
FROM otel_logs
WHERE toStartOfFiveMinutes(Timestamp) >= toStartOfFiveMinutes(NOW() - INTERVAL 1 HOUR)
  AND Timestamp >= NOW() - INTERVAL 1 HOUR
ORDER BY (toStartOfFiveMinutes(Timestamp), Timestamp) DESC
LIMIT 100;
```
Features: time filter, time-bucket function in WHERE, ORDER BY tuple DESC, LIMIT.

**Q2. Filter by service** [S1]
```sql
SELECT Timestamp as log_time, Body
FROM otel_logs
WHERE ServiceName = 'clickhouse-exporter'
  AND toStartOfFiveMinutes(Timestamp) >= toStartOfFiveMinutes(NOW() - INTERVAL 1 HOUR)
  AND Timestamp >= NOW() - INTERVAL 1 HOUR
ORDER BY (toStartOfFiveMinutes(Timestamp), Timestamp) DESC
LIMIT 100;
```
Features: equality filter, ORDER BY, LIMIT.

**Q3. Filter by attribute value** [S1]
```sql
SELECT Timestamp as log_time, Body
FROM otel_logs
WHERE LogAttributes['container_name'] = '/example_flog_1'
  AND toStartOfFiveMinutes(Timestamp) >= toStartOfFiveMinutes(NOW() - INTERVAL 1 HOUR)
  AND Timestamp >= NOW() - INTERVAL 1 HOUR
ORDER BY (toStartOfFiveMinutes(Timestamp), Timestamp) DESC
LIMIT 100;
```
Features: Map column access, ORDER BY, LIMIT.

**Q4 to Q7. Body token, substring, regexp, JSON extract** [S1]. Same statement as Q1 with one of these as the first WHERE condition:
```sql
WHERE hasToken(Body, 'http')
WHERE Body like '%http%'
WHERE match(Body, 'http')
WHERE JSONExtractFloat(Body, 'bytes') > 1000
```
Features: token match, LIKE substring, regexp, JSON extraction from a string, numeric comparison.

**Q8. Grafana query-builder log query** [S8]
```sql
SELECT Timestamp as timestamp, Body as body, SeverityText as level, TraceId as traceID FROM "default"."otel_logs" WHERE ( timestamp >= $__fromTime AND timestamp <= $__toTime ) ORDER BY timestamp DESC LIMIT 1000
```
Features: column aliases, time range, ORDER BY, LIMIT.

**Q9. Log samples with resource attributes** [S15]
```sql
SELECT
  Timestamp AS timestamp,
  Body AS body,
  SeverityText AS level,
  ServiceName,
  TraceId,
  SpanId,
  ResourceAttributes['service.namespace'] AS namespace,
  ResourceAttributes['k8s.pod.name'] AS k8s_pod
FROM ${database}.otel_logs
WHERE $__timeFilter(Timestamp)
  AND ServiceName = ${service:singlequote}
  AND $__conditionalAll(SeverityText IN (${level_filter:singlequote}), $level_filter)
  AND $__conditionalAll(positionCaseInsensitive(Body, '$search') > 0, $search)
ORDER BY Timestamp DESC
LIMIT 200
```
Features: Map access in SELECT, IN list, case-insensitive substring, ORDER BY, LIMIT.

**Q10. Top paths for POST from LogAttributes** [S7]
```sql
SELECT path(LogAttributes['request_path']) AS path, count() AS c
FROM otel_logs
WHERE ((LogAttributes['request_type']) = 'POST')
GROUP BY path
ORDER BY c DESC
LIMIT 5
```
Features: Map access, URL function `path()`, GROUP BY, ORDER BY, LIMIT.

**Q11. Same from a JSON body** [S7]
```sql
SELECT path(JSONExtractString(Body, 'request_path')) AS path, count() AS c
FROM otel_logs
WHERE JSONExtractString(Body, 'request_type') = 'POST'
GROUP BY path
ORDER BY c DESC
LIMIT 5
```
Features: JSON extraction, GROUP BY, ORDER BY, LIMIT.

**Q12. Same from unstructured body with regex** [S7]
```sql
SELECT
        path((groups[1])[2]) AS path,
        count() AS c
FROM
(
        SELECT extractAllGroupsVertical(Body, '(\\w+)\\s([^\\s]+)\\sHTTP/\\d\\.\\d') AS groups
        FROM otel_logs
        WHERE ((groups[1])[1]) = 'POST'
)
GROUP BY path
ORDER BY c DESC
LIMIT 5
```
Features: subquery, regex capture groups, nested array indexing, GROUP BY, ORDER BY, LIMIT.

**Q13. Token search count** [S7]
```sql
SELECT count()
FROM otel_logs
WHERE hasAllTokens(Body, ['Connection', 'accepted'])
```
Features: multi-token match, count.

**Q14. Full-text SQL that ClickStack issues for Lucene terms** [S10]. The first statement is the one the post calls naive; the next two are what ClickStack issues when a text index exists; the last is for a bloom-filter index.
```sql
SELECT *
FROM otel_logs
WHERE (Timestamp >= '2026-01-01')
  AND (Timestamp < '2026-03-14')
  AND (Body ILIKE '% error %');
```
```sql
SELECT *
FROM otel_logs
WHERE (Timestamp >= '2026-01-01')
  AND (Timestamp < '2026-03-14')
  AND hasAllTokens(Body, 'error');
```
```sql
SELECT *
FROM otel_logs
WHERE (Timestamp >= '2026-01-01')
  AND (Timestamp < '2026-03-14')
  AND hasAllTokens(Body, 'connection refused')
  AND (lower(Body) LIKE lower('%connection refused%'));
```
```sql
SELECT *
FROM otel_logs
WHERE (Timestamp >= '2026-01-01')
  AND (Timestamp < '2026-03-14')
  AND hasAll(
      tokens(lower(Body)),
      tokens(lower('error'))
  );
```
Features: ILIKE, token functions, lower(), array containment.

**Q15. Time filter rewritten to match the primary key** [S10]
```sql
SELECT *
FROM otel_logs
WHERE toStartOfMinute(Timestamp) >= toStartOfMinute('2026-03-14 10:00:00')
  AND toStartOfMinute(Timestamp) < toStartOfMinute('2026-03-14 11:00:00')
  AND Timestamp >= '2026-03-14 10:00:00'
  AND Timestamp < '2026-03-14 11:00:00'
ORDER BY toStartOfMinute(Timestamp) DESC;
```
Features: time bucketing in WHERE and ORDER BY.

**Q16. Discover map keys** [S7]; S9 has the same against `otel_traces` with `ResourceAttributes`.
```sql
SELECT groupArrayDistinctArray(mapKeys(LogAttributes))
FROM otel_logs
FORMAT Vertical
```
Features: aggregate combinators (-Distinct, -Array), `mapKeys`.

### B. Counts over time buckets

**Q17. Severity count time series** [S1]
```sql
SELECT toDateTime(toStartOfInterval(Timestamp, INTERVAL 60 second)) as time, SeverityText, count() as count
FROM otel_logs
WHERE toStartOfFiveMinutes(Timestamp) >= toStartOfFiveMinutes(NOW() - INTERVAL 1 HOUR)
  AND Timestamp >= NOW() - INTERVAL 1 HOUR
GROUP BY SeverityText, time
ORDER BY time;
```
Features: time bucketing, GROUP BY two keys, ORDER BY.

**Q18. Log volume by level** [S15]
```sql
SELECT
  toStartOfInterval(Timestamp, INTERVAL $__interval_s second) AS time,
  SeverityText AS metric,
  count() AS count
FROM ${database}.otel_logs
WHERE $__timeFilter(Timestamp)
  AND $__conditionalAll(ServiceName IN (${service:singlequote}), $service)
  AND $__conditionalAll(SeverityText IN (${level_filter:singlequote}), $level_filter)
  AND $__conditionalAll(positionCaseInsensitive(Body, '$search') > 0, $search)
GROUP BY time, metric
ORDER BY time
```
Features: time bucketing, GROUP BY, IN, substring filter.

**Q19. ClickStack line chart: log count by service** [S2]
```sql
SELECT
  toStartOfInterval(TimestampTime, INTERVAL {intervalSeconds:Int64} second) AS ts,
  ServiceName,
  count() AS count
FROM otel_logs
WHERE TimestampTime >= fromUnixTimestamp64Milli({startDateMilliseconds:Int64})
  AND TimestampTime < fromUnixTimestamp64Milli({endDateMilliseconds:Int64})
  AND $__filters
GROUP BY ServiceName, ts
ORDER BY ts ASC
```
Features: query parameters, time bucketing, GROUP BY, ORDER BY.

**Q20. Same with macros, and the documented macro expansions** [S2]
```sql
SELECT
  $__timeInterval(TimestampTime) AS ts,
  ServiceName,
  count() AS count
FROM otel_logs
WHERE $__timeFilter(TimestampTime)
  AND $__filters
GROUP BY ServiceName, ts
ORDER BY ts ASC
```
`$__timeFilter(TimestampTime)` expands to:
```sql
TimestampTime >= toDateTime(fromUnixTimestamp64Milli({startDateMilliseconds:Int64}))
AND TimestampTime <= toDateTime(fromUnixTimestamp64Milli({endDateMilliseconds:Int64}))
```
`$__timeInterval(TimestampTime)` expands to:
```sql
toStartOfInterval(toDateTime(TimestampTime), INTERVAL {intervalSeconds:Int64} second)
```
`$__filters` expands to the dashboard filter conditions, or `(1=1)` when there are none.

Features: as Q19.

**Q21. Stacked bar: error and warn counts by severity** [S2]
```sql
SELECT
  $__timeInterval(TimestampTime) AS ts,
  lower(SeverityText),
  count() AS count
FROM otel_logs
WHERE $__timeFilter(TimestampTime)
  AND lower(SeverityText) IN ('error', 'warn')
  AND $__filters
GROUP BY SeverityText, ts
ORDER BY ts ASC
```
Features: time bucketing, lower(), IN, GROUP BY.

**Q22. Count by service and by level** [S15]
```sql
SELECT
  ServiceName AS Service,
  count() AS Count
FROM ${database}.otel_logs
WHERE $__timeFilter(Timestamp)
  AND $__conditionalAll(ServiceName IN (${service:singlequote}), $service)
  AND $__conditionalAll(SeverityText IN (${level_filter:singlequote}), $level_filter)
  AND $__conditionalAll(positionCaseInsensitive(Body, '$search') > 0, $search)
GROUP BY Service
ORDER BY Count DESC
LIMIT 15
```
The "Level Distribution" panel is the same with `SeverityText AS Level`, `GROUP BY Level` and no LIMIT.

Features: GROUP BY, ORDER BY aggregate DESC, LIMIT.

**Q23. Top error messages with ID normalization** [S15]. The replacement string in the source is `'\1=` followed by U+2026 (horizontal ellipsis) and a closing quote; it is written here as `<U+2026>`.
```sql
SELECT
  SeverityText AS Level,
  ServiceName AS Service,
  replaceRegexpAll(Body, '(userId|orderId|cartId|requestId|traceId|spanId|ctId)=[a-zA-Z0-9-]+', '\1=<U+2026>') AS Message,
  count() AS Count
FROM ${database}.otel_logs
WHERE $__timeFilter(Timestamp)
  AND SeverityText IN ('ERROR', 'WARN', 'FATAL', 'Error', 'Warning', 'error', 'warning', 'fatal', 'CRITICAL')
  AND $__conditionalAll(ServiceName IN (${service:singlequote}), $service)
  AND $__conditionalAll(positionCaseInsensitive(Body, '$search') > 0, $search)
  AND $__conditionalAll(SeverityText IN (${level_filter:singlequote}), $level_filter)
GROUP BY Level, Service, Message
ORDER BY Count DESC
LIMIT 20
```
Features: regex replace with backreference, GROUP BY three keys, ORDER BY, LIMIT.

**Q24. Number chart: total error count** [S2]
```sql
SELECT
  count() AS total_errors
FROM otel_logs
WHERE $__timeFilter(TimestampTime)
  AND SeverityText = 'error'
  AND $__filters
```
Features: single aggregate, filter.

**Q25. Bytes per hour from a Map value** [S7]
```sql
SELECT toStartOfHour(Timestamp) AS Hour,
        sum(toUInt64OrDefault(LogAttributes['size'])) AS TotalBytes
FROM otel_logs
GROUP BY Hour
ORDER BY Hour DESC
LIMIT 5
```
Features: time bucketing, Map access, string-to-number cast with default, sum, ORDER BY, LIMIT.

**Q26. Unique values per hour** [S7]
```sql
SELECT toStartOfHour(Timestamp) AS Hour, uniq(LogAttributes['remote_addr']) AS UniqueUsers
FROM otel_logs
GROUP BY Hour
ORDER BY Hour DESC
```
Read back from an AggregatingMergeTree target:
```sql
SELECT Hour, uniqMerge(UniqueUsers) AS UniqueUsers
FROM unique_visitors_per_hour
GROUP BY Hour
ORDER BY Hour DESC
```
Features: approximate distinct count (`uniq`), -Merge combinator, time bucketing.

**Q27. Span count and request rate over time** [S17]
```sql
SELECT toStartOfInterval(Timestamp, INTERVAL $__interval_s second) AS time, count() / $__interval_s AS rps FROM ${database}.otel_traces WHERE $__timeFilter(Timestamp) AND ServiceName = ${service:singlequote} AND SpanKind = 'Server' AND $__conditionalAll(SpanName IN (${operation:singlequote}), $operation) AND $__conditionalAll(positionCaseInsensitive(SpanName, '$search') > 0, $search) GROUP BY time ORDER BY time
```
Features: time bucketing, arithmetic on an aggregate, GROUP BY.

**Q28. Traces per service over time** [S19]
```sql
SELECT
  $__timeInterval(Timestamp) as time,
  ServiceName,
  count() as ` `
FROM otel_traces
WHERE
  $__conditionalAll(TraceId IN (${trace_id:singlequote}),  $trace_id)
  AND $__timeFilter(Timestamp)
  AND ServiceName IN (${serviceName:singlequote})
GROUP BY ServiceName, time
ORDER BY time ASC
LIMIT 100000
```
Features: time bucketing, GROUP BY, IN, LIMIT.

**Q29. Pie chart: requests by service** [S2]
```sql
SELECT
  ServiceName,
  count() AS request_count
FROM otel_traces
WHERE $__timeFilter(Timestamp)
  AND $__filters
GROUP BY ServiceName
```
Features: GROUP BY.

### C. Error rate

**Q30. Error rate per service (ClickStack alert)** [S3]
```sql
WITH error_rates AS (
  SELECT
    $__timeInterval(Timestamp) as ts,
    ServiceName,
    countIf (SpanKind = 'Server') as request_count,
    countIf (
      SpanKind = 'Server'
      and StatusCode = 'Error'
    ) as error_count,
    error_count / request_count * 100 AS error_percent
  FROM $__sourceTable
  WHERE $__timeFilter(Timestamp)
  GROUP BY ts, ServiceName
)
SELECT ts, ServiceName, error_percent
FROM error_rates
WHERE request_count > 10
```
Features: CTE, countIf, alias reuse inside SELECT, time bucketing, GROUP BY, filter on an aggregate through the outer query.

**Q31. Error rate time series** [S17]
```sql
SELECT toStartOfInterval(Timestamp, INTERVAL $__interval_s second) AS time, countIf(StatusCode IN ('Error', 'STATUS_CODE_ERROR')) / count() AS error_rate FROM ${database}.otel_traces WHERE $__timeFilter(Timestamp) AND ServiceName = ${service:singlequote} AND SpanKind = 'Server' AND $__conditionalAll(SpanName IN (${operation:singlequote}), $operation) AND $__conditionalAll(positionCaseInsensitive(SpanName, '$search') > 0, $search) GROUP BY time ORDER BY time
```
Features: countIf, ratio of aggregates, time bucketing.

**Q32. HyperDX chart formula: error rate from logs** [S20, snapshot "event (log/trace) formula charts (inline single-query) appends the compiled formula column after the operand columns in one scan"]
```sql
SELECT countIf(SeverityText = 'error') AS "errors",count() AS "total",((coalesce(countIf(SeverityText = 'error'), 0) / nullif(coalesce(count(), 0), 0)) * 100) AS "Error rate",toStartOfInterval(toDateTime(timestamp), INTERVAL 1 minute) AS `__hdx_time_bucket` FROM `default`.`otel_logs` WHERE (timestamp >= fromUnixTimestamp64Milli(1739318400000) AND timestamp <= fromUnixTimestamp64Milli(1739491200000)) GROUP BY toStartOfInterval(toDateTime(timestamp), INTERVAL 1 minute) AS `__hdx_time_bucket` ORDER BY toStartOfInterval(toDateTime(timestamp), INTERVAL 1 minute) AS `__hdx_time_bucket` SETTINGS optimize_read_in_order = 0, cast_keep_nullable = 1, additional_result_filter = 'x != 2', count_distinct_implementation = 'uniqCombined64', async_insert_busy_timeout_min_ms = 20000
```
Features: countIf, coalesce/nullif division, time bucketing, GROUP BY, SETTINGS.

**Q33. Anomaly detection against a lagging average (ClickStack alert)** [S3]
```sql
WITH buckets AS (
  SELECT
    $__timeInterval(Timestamp) AS ts,
    count() AS bucket_count
  FROM $__sourceTable
  WHERE TimestampTime >= fromUnixTimestamp64Milli({startDateMilliseconds:Int64})
        - toIntervalSecond($__interval_s * 30) -- Fetch 30 intervals back
    AND TimestampTime < fromUnixTimestamp64Milli({endDateMilliseconds:Int64})
    AND SeverityText = 'error'
  GROUP BY ts
  ORDER BY ts
  WITH FILL
    FROM toDateTime(fromUnixTimestamp64Milli({startDateMilliseconds:Int64}))
    TO toDateTime(fromUnixTimestamp64Milli({endDateMilliseconds:Int64}))
    STEP toIntervalSecond($__interval_s)
),

anomaly_detection AS (
  SELECT
    ts,
    bucket_count,
    avg(bucket_count) OVER (
      ORDER BY ts ROWS BETWEEN 30 PRECEDING AND 1 PRECEDING
    ) AS previous_30_avg,
    stddevPop(bucket_count) OVER (
      ORDER BY ts ROWS BETWEEN 30 PRECEDING AND 1 PRECEDING
    ) AS previous_30_stddev,
    greatest(
      bucket_count - (previous_30_avg + 2 * previous_30_stddev), 0
    ) AS excess_error_count
  FROM buckets
)

SELECT ts, excess_error_count
FROM anomaly_detection
WHERE ts >= fromUnixTimestamp64Milli({startDateMilliseconds:Int64})
  AND ts < fromUnixTimestamp64Milli({endDateMilliseconds:Int64})
```
Features: two CTEs, window functions with ROWS frame (avg, stddevPop), ORDER BY ... WITH FILL (gap filling), time bucketing.

**Q34. Error counts per service over time** [S19]
```sql
SELECT
  $__timeInterval(Timestamp) as time,
  count(*) as ` `,
  ServiceName
FROM otel_traces
WHERE
  $__conditionalAll(TraceId IN (${trace_id:singlequote}),  $trace_id)
  AND $__timeFilter(Timestamp)
  AND ServiceName IN (${serviceName:singlequote})
  AND StatusCode = 'STATUS_CODE_ERROR'
  AND ServiceName != 'loadgenerator' GROUP BY ServiceName, time
ORDER BY time ASC
LIMIT 100000
```
Features: filter, time bucketing, GROUP BY.

### D. Span latency percentiles

**Q35. Per-minute avg, max, count and quantiles by service and status** [S4]
```sql
SELECT avg(Duration), max(Duration), count(), quantiles(0.95,0.99)(Duration), toStartOfMinute(Timestamp) as time, ServiceName, StatusCode
FROM otel_traces
GROUP BY time, ServiceName, StatusCode
```
Features: `quantiles` (array result), time bucketing, GROUP BY three keys.

**Q36. Hourly percentiles grouped by a resource attribute** [S9]
```sql
SELECT
	   toStartOfHour(Timestamp) AS hour,
	   count(*),
	   lang,
	   avg(Duration) AS avg,
	   quantile(0.9)(Duration) AS p90,
	   quantile(0.95)(Duration) AS p95,
	   quantile(0.99)(Duration) AS p99
   FROM otel_traces
   WHERE (ResourceAttributes['host.name']) = 'bcea43b12a77'
   GROUP BY
	   hour,
	   ResourceAttributes['telemetry.sdk.language'] AS lang
   ORDER BY hour ASC
```
Features: quantile aggregates, Map access in WHERE and GROUP BY, alias defined inside GROUP BY, time bucketing.

**Q37. p99 time series, and per service** [S8]
```sql
SELECT
 $__timeInterval(Timestamp) as time,
 quantile(0.99)(Duration)/1000000 AS p99
FROM otel_traces
WHERE
 $__timeFilter(Timestamp)
 AND ( Timestamp  >= $__fromTime AND Timestamp <= $__toTime )
GROUP BY time
ORDER BY time ASC
LIMIT 100000
```
```sql
SELECT
  $__timeInterval(Timestamp) as time,
  ServiceName,
  quantile(0.99)(Duration)/1000000 AS p99
FROM otel_traces
WHERE $__timeFilter(Timestamp)
AND ( Timestamp  >= $__fromTime AND Timestamp <= $__toTime )
GROUP BY ServiceName, time
ORDER BY time ASC
LIMIT 100000
```
Features: quantile, time bucketing, GROUP BY, LIMIT.

**Q38. p50/p90/p99 time series** [S17]
```sql
SELECT toStartOfInterval(Timestamp, INTERVAL $__interval_s second) AS time, quantile(0.5)(Duration) AS p50, quantile(0.9)(Duration) AS p90, quantile(0.99)(Duration) AS p99 FROM ${database}.otel_traces WHERE $__timeFilter(Timestamp) AND ServiceName = ${service:singlequote} AND SpanKind = 'Server' AND $__conditionalAll(SpanName IN (${operation:singlequote}), $operation) AND $__conditionalAll(positionCaseInsensitive(SpanName, '$search') > 0, $search) GROUP BY time ORDER BY time
```
Features: multiple quantiles, time bucketing.

**Q39. p99 by service and span name, top 10** [S13]
```sql
SELECT ServiceName, SpanName, quantile(0.99)(Duration) AS p99
FROM otel_traces
WHERE Timestamp > now() - INTERVAL 1 HOUR
GROUP BY ServiceName, SpanName
ORDER BY p99 DESC
LIMIT 10
```
Features: quantile, GROUP BY two keys, ORDER BY aggregate, LIMIT.

**Q40. Reading pre-aggregated states** [S10; S4 and S28 have the hourly `avgMerge` variant]
```sql
SELECT
    toStartOfMinute(Timestamp) AS time,
    ServiceName,
    StatusCode,
    sum(count) AS count,
    avgMerge(avg__Duration) AS avg_duration
FROM otel_v2.otel_traces_1m
WHERE Timestamp >= now() - INTERVAL 24 HOUR
GROUP BY time, ServiceName, StatusCode
ORDER BY time;
```
The materialized view that writes those states [S4]:
```sql
CREATE MATERIALIZED VIEW otel_traces_1m_mv TO otel_traces_1m
AS
SELECT
    toStartOfMinute(Timestamp) AS Timestamp,
    ServiceName,
    StatusCode,
    count() AS count,
    avgState(Duration) AS avg__Duration,
    maxSimpleState(Duration) AS max__Duration,
    quantilesState(0.95, 0.99)(Duration) AS quantiles__Duration
FROM otel_v2.otel_traces
GROUP BY
    Timestamp,
    ServiceName,
    StatusCode;
```
Features: -State, -SimpleState and -Merge combinators, AggregateFunction columns, time bucketing.

**Q41. Sample-weighted aggregates generated by HyperDX** [S20; rewrite table in S6]
```sql
SELECT quantileTDigestWeighted(0.99)(toFloat64OrDefault(toString(Duration)), toUInt32(greatest(toUInt64OrZero(toString(SampleRate)), 1))) FROM `default`.`otel_traces` WHERE (Timestamp >= fromUnixTimestamp64Milli(1739318400000) AND Timestamp <= fromUnixTimestamp64Milli(1739491200000)) SETTINGS optimize_read_in_order = 0, cast_keep_nullable = 1, additional_result_filter = 'x != 2', count_distinct_implementation = 'uniqCombined64', async_insert_busy_timeout_min_ms = 20000
```
```sql
SELECT sum(greatest(toUInt64OrZero(toString(SampleRate)), 1)) AS "weighted_count",sumIf(toFloat64OrDefault(toString(Duration)) * greatest(toUInt64OrZero(toString(SampleRate)), 1), toFloat64OrDefault(toString(Duration)) IS NOT NULL) / nullIf(sumIf(greatest(toUInt64OrZero(toString(SampleRate)), 1), toFloat64OrDefault(toString(Duration)) IS NOT NULL), 0) AS "weighted_avg",min(
          toFloat64OrDefault(toString(Duration))
        ) AS "min_duration",count(DISTINCT TraceId) AS "unique_traces" FROM `default`.`otel_traces` WHERE (Timestamp >= fromUnixTimestamp64Milli(1739318400000) AND Timestamp <= fromUnixTimestamp64Milli(1739491200000)) SETTINGS optimize_read_in_order = 0, cast_keep_nullable = 1, additional_result_filter = 'x != 2', count_distinct_implementation = 'uniqCombined64', async_insert_busy_timeout_min_ms = 20000
```
Rewrites documented in S6:

| Aggregation | Rewritten to |
|---|---|
| `count()` | `sum(weight)` |
| `countIf(cond)` | `sumIf(weight, cond)` |
| `avg(col)` | `sum(col * weight) / sum(weight)` |
| `sum(col)` | `sum(col * weight)` |
| `quantile(p)(col)` | `quantileTDigestWeighted(p)(col, weight)` |
| min, max, count_distinct | unchanged |

Features: weighted quantile (t-digest), sumIf, count(DISTINCT), nullIf.

### E. Slowest spans and top-N

**Q42. Slow spans** [S1]
```sql
SELECT Timestamp,
       TraceId,
       SpanId,
       ParentSpanId,
       SpanName,
       SpanKind,
       ServiceName,
       Duration,
       StatusCode,
       StatusMessage,
       toString(SpanAttributes),
       toString(ResourceAttributes),
       toString(Events.Name),
       toString(Links.TraceId)
FROM otel_traces
WHERE ServiceName = 'clickhouse-exporter'
  AND Duration > 1 * 1e9
  AND Timestamp >= NOW() - INTERVAL 1 HOUR
Limit 100;
```
S1 has two more statements with the same SELECT list:

- "Find spans is error": `AND StatusCode = 'Error'` replaces the Duration condition.
- "Find spans with specific attribute": `AND SpanAttributes['peer.service'] = 'telemetrygen-server'` replaces it.

The README also documents `WHERE has(SpanAttributeItems, 'peer.service=telemetrygen-server')`.

Features: numeric filter, Map access, Map and Nested-array columns rendered with toString, LIMIT (no ORDER BY).

**Q43. Slow spans ordered by duration** [S12]
```sql
SELECT Timestamp, TraceId, SpanName, Duration
FROM otel_traces
WHERE SpanName = '/api/checkout'
  AND Timestamp >= now() - INTERVAL 1 HOUR
  AND Duration > 2000  -- ms; set from the endpoint's p99
ORDER BY Duration DESC
LIMIT 100
```
Features: filter, ORDER BY DESC, LIMIT.

**Q44. Table chart: top 10 slowest endpoints** [S2]
```sql
SELECT
  SpanName AS endpoint,
  avg(Duration) / 1000 AS avg_duration_ms,
  count() AS request_count
FROM otel_traces
WHERE $__timeFilter(Timestamp)
  AND $__filters
GROUP BY SpanName
ORDER BY avg_duration_ms DESC
LIMIT 10
```
Features: GROUP BY, ORDER BY aggregate, LIMIT.

**Q45. Slowest operations by p99** [S17]
```sql
SELECT SpanName AS Operation, count() AS Count, quantile(0.5)(Duration) AS P50, quantile(0.99)(Duration) AS P99 FROM ${database}.otel_traces WHERE $__timeFilter(Timestamp) AND ServiceName = ${service:singlequote} AND SpanKind = 'Server' AND $__conditionalAll(SpanName IN (${operation:singlequote}), $operation) AND $__conditionalAll(positionCaseInsensitive(SpanName, '$search') > 0, $search) GROUP BY SpanName ORDER BY P99 DESC LIMIT 20
```
Features: quantiles, GROUP BY, ORDER BY, LIMIT.

**Q46. Top operations with error percentage and a sample error** [S16]
```sql
SELECT
  SpanName AS Operation,
  count() AS Count,
  countIf(StatusCode IN ('Error', 'STATUS_CODE_ERROR')) AS Errors,
  round(countIf(StatusCode IN ('Error', 'STATUS_CODE_ERROR')) / count() * 100, 2) AS "Error %",
  quantile(0.5)(Duration) AS P50,
  quantile(0.99)(Duration) AS P99,
  anyIf(if(StatusMessage != '', StatusMessage, SpanAttributes['http.status_code']), StatusCode IN ('Error', 'STATUS_CODE_ERROR')) AS "Top Error"
FROM ${database}.otel_traces
WHERE $__timeFilter(Timestamp)
  AND ServiceName IN (${service:singlequote}) AND $__conditionalAll(positionCaseInsensitive(SpanName, '$search') > 0, $search)
  AND $__conditionalAll(SpanName IN (${operation:singlequote}), $operation)
  AND $__conditionalAll(StatusCode IN (${status:singlequote}), $status)
  AND $__conditionalAll(Duration >= toUInt64($min_duration) * 1000000, $min_duration)
GROUP BY Operation
ORDER BY Count DESC
LIMIT 15
```
Features: countIf, anyIf, quantiles, Map access, round, GROUP BY, ORDER BY, LIMIT.

**Q47. Top errors** [S17]
```sql
SELECT SpanName AS Operation, SpanKind AS Kind, StatusMessage AS Error, count() AS Count, max(Timestamp) AS "Last Seen" FROM ${database}.otel_traces WHERE $__timeFilter(Timestamp) AND ServiceName = ${service:singlequote} AND StatusCode IN ('Error', 'STATUS_CODE_ERROR') AND $__conditionalAll(SpanName IN (${operation:singlequote}), $operation) AND $__conditionalAll(positionCaseInsensitive(SpanName, '$search') > 0, $search) GROUP BY SpanName, SpanKind, StatusMessage ORDER BY Count DESC LIMIT 20
```
Features: GROUP BY three keys, max, ORDER BY, LIMIT.

**Q48. Trace list aggregated by TraceId, with HAVING** [S16]
```sql
SELECT
  TraceId,
  any(ServiceName) AS Service,
  any(SpanName) AS RootOperation,
  min(Timestamp) AS Time,
  max(Duration) AS Duration,
  count() AS Spans,
  anyIf(StatusCode, StatusCode IN ('Error', 'STATUS_CODE_ERROR')) AS Status
FROM ${database}.otel_traces
WHERE $__timeFilter(Timestamp)
  AND $__conditionalAll(ServiceName IN (${service:singlequote}), $service)
  AND $__conditionalAll(SpanName IN (${operation:singlequote}), $operation)
  AND $__conditionalAll(StatusCode IN (${status:singlequote}), $status)
  AND $__conditionalAll(positionCaseInsensitive(SpanName, '$search') > 0, $search)
GROUP BY TraceId
HAVING $__conditionalAll(Duration >= toUInt64($min_duration) * 1000000, $min_duration)
ORDER BY Time DESC
LIMIT 200
```
Features: GROUP BY, HAVING, any/anyIf, min/max, ORDER BY, LIMIT.

**Q49. Trace list with first service by time** [S19]
```sql
SELECT
  min(Timestamp) as timestamp,
  TraceId as `Trace ID`,
  argMin(ServiceName, Timestamp) as `Service Name`,
  sum(Duration)/1000000 as Duration
FROM otel_traces
WHERE
  $__conditionalAll(TraceId IN (${trace_id:singlequote}),  $trace_id)
  AND ServiceName IN (${serviceName:singlequote})
  AND ServiceName != 'loadgenerator'
  AND $__timeFilter(Timestamp)
GROUP BY TraceId
ORDER BY Duration DESC
LIMIT 100
```
Features: argMin, sum, GROUP BY, ORDER BY, LIMIT.

**Q50. Root spans list** [S8]
```sql
SELECT "TraceId" as traceID,
  "ServiceName" as serviceName,
  "SpanName" as operationName,
  "Timestamp" as startTime,
  multiply("Duration", 0.000001) as duration
FROM "default"."otel_traces"
WHERE ( Timestamp >= $__fromTime AND Timestamp <= $__toTime )
  AND ( ParentSpanId = '' )
  AND ( Duration > 0 )
  ORDER BY Timestamp DESC, Duration DESC LIMIT 1000
```
Features: root-span filter, two-key ORDER BY, LIMIT.

**Q51. HyperDX table chart with HAVING, ORDER BY and LIMIT** [S21]
```sql
SELECT
  count(),
  AVG(toFloat64OrDefault(toString(Duration))),
  ServiceName
FROM
  $__sourceTable
WHERE
  (
    timestamp >= $__fromTime_ms
    AND timestamp <= $__toTime_ms
  )
  AND ((ServiceName ILIKE '%api%'))
  AND $__filters
GROUP BY
  ServiceName
HAVING
  count() > 5
ORDER BY
  count() DESC
LIMIT
  200
```
Features: GROUP BY, HAVING, ORDER BY, LIMIT, ILIKE (generated from Lucene `ServiceName:api`).

**Q52. HyperDX line chart with a series-limit CTE (top 10 groups)** [S21]
```sql
WITH
  `__hdx_series_limit` AS (
    SELECT
      `group`
    FROM
      (
        SELECT
          tuple(ServiceName) AS `group`,
          count() AS `__hdx_series_rank`
        FROM
          $__sourceTable
        WHERE
          (
            timestamp >= $__fromTime_ms
            AND timestamp <= $__toTime_ms
          )
          AND ((ServiceName ILIKE '%api%'))
          AND $__filters
          AND ServiceName IS NOT NULL
        GROUP BY
          ServiceName,
          $__timeInterval(timestamp) AS `__hdx_time_bucket`
      )
    GROUP BY
      `group`
    ORDER BY
      max(`__hdx_series_rank`) DESC,
      `group`
    LIMIT
      10
  )
SELECT
  count(),
  AVG(toFloat64OrDefault(toString(Duration))),
  ServiceName,
  $__timeInterval(timestamp) AS `__hdx_time_bucket`
FROM
  $__sourceTable
WHERE
  (
    timestamp >= $__fromTime_ms
    AND timestamp <= $__toTime_ms
  )
  AND ((ServiceName ILIKE '%api%'))
  AND $__filters
  AND tuple(ServiceName) IN (
    SELECT
      `group`
    FROM
      `__hdx_series_limit`
  )
GROUP BY
  ServiceName,
  $__timeInterval(timestamp) AS `__hdx_time_bucket`
ORDER BY
  $__timeInterval(timestamp) AS `__hdx_time_bucket`
```
The number-chart and pie-chart templates in S21 are the same WHERE with `SELECT count()` and with `SELECT count(), ServiceName ... GROUP BY ServiceName`.

Features: CTE, nested subquery, tuple IN subquery, top-N of groups by max of a per-bucket aggregate, time bucketing.

**Q53. HyperDX per-series filters rendered as -If combinators** [S21]
```sql
SELECT
  countIf((ServiceName ILIKE '%api%')),
  avgIf(
    toFloat64OrDefault(toString(value)),
    (ServiceName ILIKE '%web%')
    AND toFloat64OrDefault(toString(value)) IS NOT NULL
  ),
  ServiceName,
  $__timeInterval(timestamp) AS `__hdx_time_bucket`
FROM
  $__sourceTable
WHERE
  (
    timestamp >= $__fromTime_ms
    AND timestamp <= $__toTime_ms
  )
  AND (
    (ServiceName ILIKE '%api%')
    OR (ServiceName ILIKE '%web%')
  )
  AND $__filters
GROUP BY
  ServiceName,
  $__timeInterval(timestamp) AS `__hdx_time_bucket`
ORDER BY
  $__timeInterval(timestamp) AS `__hdx_time_bucket`
```
S21 also has `quantileIf(0.95)(toFloat64OrDefault(toString(value)), (ServiceName ILIKE '%api%') AND toFloat64OrDefault(toString(value)) IS NOT NULL)`. S20 has `avgMergeIf`, `quantileMergeIf(0.95)`, `histogramMerge(20)(Duration)`, and `HAVING avg(response_time) > 500 AND count(*) > 10`.

Features: -If and -Merge combinators, parametric aggregates, HAVING.

### F. Fetch all spans for one trace; waterfall

**Q54. Trace by id using the lookup table** [S1]
```sql
WITH
    '391dae938234560b16bb63f51501cb6f' as trace_id,
    (SELECT min(Start) FROM otel_traces_trace_id_ts WHERE TraceId = trace_id) as start,
    (SELECT max(End) + 1 FROM otel_traces_trace_id_ts WHERE TraceId = trace_id) as end
SELECT Timestamp,
       TraceId,
       SpanId,
       ParentSpanId,
       SpanName,
       SpanKind,
       ServiceName,
       Duration,
       StatusCode,
       StatusMessage,
       toString(SpanAttributes),
       toString(ResourceAttributes),
       toString(Events.Name),
       toString(Links.TraceId)
FROM otel_traces
WHERE TraceId = trace_id
  AND Timestamp >= start
  AND Timestamp <= end
Limit 100;
```
Features: WITH scalar aliases, scalar subqueries against a second table, time range from the subquery, LIMIT.

**Q55. Grafana "View Trace"** [S8]
```sql
WITH '<trace_id>' AS trace_id,
  (SELECT min(Start) FROM "default"."otel_traces_trace_id_ts"
    WHERE TraceId = trace_id) AS trace_start,
  (SELECT max(End) + 1 FROM "default"."otel_traces_trace_id_ts"
    WHERE TraceId = trace_id) AS trace_end
SELECT "TraceId" AS traceID,
  "SpanId" AS spanID,
  "ParentSpanId" AS parentSpanID,
  "ServiceName" AS serviceName,
  "SpanName" AS operationName,
  "Timestamp" AS startTime,
  multiply("Duration", 0.000001) AS duration,
  arrayMap(key -> map('key', key, 'value',"SpanAttributes"[key]),
  mapKeys("SpanAttributes")) AS tags,
  arrayMap(key -> map('key', key, 'value',"ResourceAttributes"[key]),
  mapKeys("ResourceAttributes")) AS serviceTags
FROM "default"."otel_traces"
WHERE traceID = trace_id
  AND startTime >= trace_start
  AND startTime <= trace_end
LIMIT 1000
```
Features: scalar subqueries, `arrayMap` with a lambda over `mapKeys` (Map to array of key/value maps), SELECT aliases used in WHERE.

**Q56. Trace by id, plain** [S9]
```sql
SELECT
        Timestamp,
    TraceId,
    SpanId,
    SpanName
FROM otel_traces
WHERE TraceId = '0f8a2c02d77d65da6b2c4d676985b3ab'
ORDER BY Timestamp ASC
```
Features: equality filter, ORDER BY.

**Q57. Parameterized view for a trace** [S9]
```sql
CREATE VIEW trace_view AS
SELECT
	TraceId AS traceID,
	SpanId AS spanID,
	SpanName AS operationName,
	ParentSpanId AS parentSpanID,
	ServiceName AS serviceName,
	Duration / 1000000 AS duration,
	Timestamp AS startTime,
	arrayMap(key -> map('key', key, 'value', SpanAttributes[key]), mapKeys(SpanAttributes)) AS tags,
	arrayMap(key -> map('key', key, 'value', ResourceAttributes[key]), mapKeys(ResourceAttributes)) AS serviceTags
FROM otel_traces
WHERE TraceId = {trace_id:String}
```
```sql
SELECT *
FROM trace_view(trace_id = '1f12a198ac3dd502d5201ccccad52967')
```
Features: parameterized view, arrayMap/mapKeys.

**Q58. Trace-scoped queries from the ClickStack projection example** [S5]
```sql
-- Fetch a specific trace quickly
SELECT *
FROM otel_traces
WHERE TraceId = 'aeea7f401feb75fc5af8eb25ebc8e974'
  AND Timestamp >= now() - INTERVAL 1 DAY
ORDER BY Timestamp;

-- Trace-scoped aggregation
SELECT
  toStartOfMinute(Timestamp) AS t,
  count() AS spans
FROM otel_traces
WHERE TraceId = 'aeea7f401feb75fc5af8eb25ebc8e974'
  AND Timestamp >= now() - INTERVAL 1 DAY
GROUP BY t
ORDER BY t;
```
Features: equality plus time filter, ORDER BY; time bucketing, GROUP BY.

**Q59. Grafana trace query including span events and links** [S18, test "generates trace ID query with additional fields, flatten nested disabled"]. The test joins these parts with single spaces:
```sql
WITH 'abcdefg' as __gf_trace_id, (SELECT min(Start) FROM "default"."otel_traces_trace_id_ts" WHERE TraceId = __gf_trace_id) as __gf_trace_start,
(SELECT max(End) + 1 FROM "default"."otel_traces_trace_id_ts" WHERE TraceId = __gf_trace_id) as __gf_trace_end
SELECT "TraceId" as traceID, "SpanId" as spanID, "ParentSpanId" as parentSpanID,
"ServiceName" as serviceName, "SpanName" as operationName, multiply(toUnixTimestamp64Nano("Timestamp"), 0.000001) as startTime,
multiply("Duration", 0.000001) as duration,
arrayMap(key -> map('key', key, 'value',"SpanAttributes"[key]),
mapKeys("SpanAttributes")) as tags,
arrayMap(key -> map('key', key, 'value',"ResourceAttributes"[key]), mapKeys("ResourceAttributes")) as serviceTags,
if("StatusCode" IN ('Error', 'STATUS_CODE_ERROR'), 2, 0) as statusCode,
arrayMap((name, timestamp, attributes) -> tuple(name, toString(toUnixTimestamp64Milli(timestamp)), arrayMap(key -> map('key', key, 'value', attributes[key]), mapKeys(attributes)))::Tuple(name String, timestamp String, fields Array(Map(String, String))), "Events".Name, "Events".Timestamp, "Events".Attributes) AS logs,
arrayMap((traceID, spanID, attributes) -> tuple(traceID, spanID, arrayMap(key -> map('key', key, 'value', attributes[key]), mapKeys(attributes)))::Tuple(traceID String, spanID String, tags Array(Map(String, String))), "Links".TraceId, "Links".SpanId, "Links".Attributes) AS references,
"Kind" as kind,
"StatusMessage" as statusMessage,
"InstrumentationLibraryName" as instrumentationLibraryName,
"InstrumentationLibraryVersion" as instrumentationLibraryVersion,
"TraceState" as traceState
FROM "default"."otel_traces" WHERE traceID = __gf_trace_id AND "Timestamp" >= __gf_trace_start AND "Timestamp" <= __gf_trace_end
```
The same test file has the flatten-nested-enabled variant: `arrayMap(event -> tuple(multiply(toFloat64(event.Timestamp), 1000), arrayConcat(arrayMap(key -> map('key', key, 'value', event.Attributes[key]), mapKeys(event.Attributes)), [map('key', 'message', 'value', event.Name)]))::Tuple(timestamp Float64, fields Array(Map(String, String))), "Events") as logs` and `arrayMap(link -> tuple(link.TraceId, link.SpanId, arrayMap(key -> map('key', key, 'value', link.Attributes[key]), mapKeys(link.Attributes)))::Tuple(traceID String, spanID String, tags Array(Map(String, String))), "Links") AS references`.

Features: nested parallel arrays zipped with a multi-argument `arrayMap`, nested lambdas, tuple construction and cast, Map-to-array conversion, scalar subqueries.

**Q60. HyperDX trace waterfall.** No rendered SQL was found in the fetched sources; the query is built from a config object [S24]:
```
where: `${alias.TraceId} = ${SqlString.escape(traceId)}`,
limit: { limit: TRACE_WATERFALL_FETCH_LIMIT },
```
- Select list aliases: Body, Timestamp, SpanId, ServiceName, Duration, ParentSpanId, StatusCode, SpanAttributes, SpanEvents (trace source); SeverityText (log source).
- The parent-child tree is built in TypeScript in the same file by matching ParentSpanId to SpanId (maps `spanIdMap` and `nodesMap`, placeholder parents), not in SQL.

No sourced example was found of parent-child reconstruction done in SQL (recursive CTE or self-join) for a single trace.

Features: equality filter, LIMIT; tree assembly is client-side.

### G. Log-to-trace correlation

**Q61. Grafana "traces to logs"** [S8]
```sql
SELECT Timestamp AS "timestamp",
  Body AS "body", SeverityText AS "level",
  TraceId AS "traceID" FROM "default"."otel_logs"
WHERE ( traceID = '<trace_id>' )
ORDER BY timestamp ASC LIMIT 1000
```
Features: equality filter on TraceId, ORDER BY, LIMIT.

**Q62. Error logs whose trace contains a slow span** [S14]
```sql
SELECT ServiceName, count() AS errors
FROM otel_logs
WHERE SeverityText = 'ERROR'
  AND TraceId IN (
    SELECT TraceId FROM otel_traces
    WHERE Duration > 2_000_000_000  -- spans slower than 2s
  )
GROUP BY ServiceName
ORDER BY errors DESC
```
Features: IN subquery across two tables (semi-join), GROUP BY, ORDER BY.

Explicit `JOIN` between `otel_logs` and `otel_traces` on TraceId: no sourced example found.

### H. Service dependency / service map

**Q63. Service map nodes** [S16]
```sql
SELECT
  ServiceName AS id,
  ServiceName AS title,
  concat(toString(count()), ' spans') AS mainstat,
  concat(toString(round(avg(Duration) / 1000000, 1)), ' ms avg') AS secondarystat,
  (count() - countIf(StatusCode IN ('Error', 'STATUS_CODE_ERROR'))) / count() AS arc__success,
  countIf(StatusCode IN ('Error', 'STATUS_CODE_ERROR')) / count() AS arc__errors
FROM ${database}.otel_traces
WHERE $__timeFilter(Timestamp)
GROUP BY ServiceName
ORDER BY count() DESC
LIMIT 30
```
Features: GROUP BY, countIf, string formatting of aggregates, ORDER BY, LIMIT.

**Q64. Service map edges (self-join on ParentSpanId)** [S16]
```sql
SELECT
  concat(parent.ServiceName, '-', child.ServiceName) AS id,
  parent.ServiceName AS source,
  child.ServiceName AS target,
  concat(toString(count()), ' calls') AS mainstat
FROM ${database}.otel_traces AS child
INNER JOIN ${database}.otel_traces AS parent
  ON child.ParentSpanId = parent.SpanId
  AND child.TraceId = parent.TraceId
WHERE $__timeFilter(child.Timestamp)
  AND $__timeFilter(parent.Timestamp)
  AND parent.ServiceName != child.ServiceName
GROUP BY source, target
ORDER BY count() DESC
LIMIT 50
```
Features: INNER self-JOIN on two keys, GROUP BY, ORDER BY, LIMIT.

**Q65. HyperDX service map** [S23]. This is a TypeScript template literal; `${...}` parts are interpolated at runtime and no rendered SQL was found in the fetched sources.
```
    WITH
      ServerSpans AS (${serverCTE}),
      ClientSpans AS (${clientCTE})
    SELECT
      ${{ UNSAFE_RAW_SQL: keySelect }},
      GROUPING(ClientSpans.serviceName) AS isNodeLevel,
      count(*) * ${{ Int64: effectiveSamplingLevel }} as requestCount,
      ${serviceMapErrorCountSql()} * ${{ Int64: effectiveSamplingLevel }} as errorCount${latencySelect}
    FROM ServerSpans
      LEFT JOIN ClientSpans
        ON ServerSpans.traceId = ClientSpans.traceId
        AND ServerSpans.parentSpanId = ClientSpans.spanId
    WHERE (ClientSpans.serviceName IS NULL OR tuple(${{ UNSAFE_RAW_SQL: serverKey }}) != tuple(${{ UNSAFE_RAW_SQL: clientKey }}))
      ${serviceNameFilter}
    GROUP BY GROUPING SETS (
      (${{ UNSAFE_RAW_SQL: serverKey }}, ${{ UNSAFE_RAW_SQL: clientKey }}),
      (${{ UNSAFE_RAW_SQL: serverKey }})
    )
    ORDER BY ${{ UNSAFE_RAW_SQL: keyOrderBy }}
```
Fragments defined in the same file:

- Latency select: `quantiles(0.5, 0.95, 0.99)(ServerSpans.duration) as quantiles`
- Error count: `countIf(lower(ServerSpans.statusCode) IN ('error', 'status_code_error'))`
- Sampling filter on both CTEs: `cityHash64(${source.traceIdExpression}) % ${effectiveSamplingLevel} = 0`
- Server CTE filter: `${source.spanKindExpression} IN ('Server', 'Consumer', 'SPAN_KIND_SERVER', 'SPAN_KIND_CONSUMER')`
- Client CTE filter: `${source.spanKindExpression} IN ('Client', 'Producer', 'SPAN_KIND_CLIENT', 'SPAN_KIND_PRODUCER')`
- CTE select aliases: traceId, spanId, serviceName, parentSpanId, statusCode, dim0..dimN, duration

Features: two CTEs, LEFT JOIN on (traceId, parentSpanId = spanId), GROUP BY GROUPING SETS with GROUPING(), quantiles, countIf, hash-modulo sampling, tuple comparison.

### I. Span events and links

- **Events and links as arrays:** Q42 and Q54 (`toString(Events.Name)`, `toString(Links.TraceId)`), Q59 (arrayMap over the `Events.*` and `Links.*` parallel arrays).
- **HyperDX Lucene on event arrays:** see section M (`has(Events.Name, 'foo')`, `arrayExists(el -> el ILIKE '%foo%', Events.Name)`).
- **Exception-specific query** (filtering `Events.Name = 'exception'` or reading `exception.*` event attributes): no sourced example found.
- **ARRAY JOIN / arrayJoin over span events:** no sourced example found.

### J. Metrics

**Q66. Sum metric by name, and by attribute** [S1]
```sql
select TimeUnix,MetricName,Attributes,Value from otel_metrics_sum
where MetricName='calls' limit 100
```
```sql
select TimeUnix,MetricName,Attributes,Value from otel_metrics_sum
where MetricName='calls' and Attributes['service_name']='featureflagservice'
limit 100
```
Features: filter, Map access, LIMIT.

**Q67. Gauge: last value per series per bucket, then aggregate** [S20, "should generate sql for a single gauge metric"]
```sql
WITH Source AS (
            SELECT
              *,
              cityHash64(ScopeAttributes, ResourceAttributes, Attributes) AS AttributesHash
            FROM `default`.`otel_metrics_gauge`
            WHERE (TimeUnix >= fromUnixTimestamp64Milli(1739318400000) AND TimeUnix <= fromUnixTimestamp64Milli(1765670400000)) AND ((MetricName = 'nodejs.event_loop.utilization'))
          ),Bucketed AS (
            SELECT
              toStartOfInterval(toDateTime(TimeUnix), INTERVAL 1 minute) AS `__hdx_time_bucket2`,
              AttributesHash,
              last_value(Value) AS LastValue,
              any(ScopeAttributes) AS ScopeAttributes,
              any(ResourceAttributes) AS ResourceAttributes,
              any(Attributes) AS Attributes,
              any(ResourceSchemaUrl) AS ResourceSchemaUrl,
              any(ScopeName) AS ScopeName,
              any(ScopeVersion) AS ScopeVersion,
              any(ScopeDroppedAttrCount) AS ScopeDroppedAttrCount,
              any(ScopeSchemaUrl) AS ScopeSchemaUrl,
              any(ServiceName) AS ServiceName,
              any(MetricDescription) AS MetricDescription,
              any(MetricUnit) AS MetricUnit,
              any(StartTimeUnix) AS StartTimeUnix,
              any(Flags) AS Flags
            FROM Source
            GROUP BY AttributesHash, __hdx_time_bucket2
            ORDER BY AttributesHash, __hdx_time_bucket2
          ) SELECT quantile(0.95)(toFloat64OrDefault(toString(LastValue))),toStartOfInterval(toDateTime(__hdx_time_bucket2), INTERVAL 1 minute) AS `__hdx_time_bucket` FROM `Bucketed` WHERE (__hdx_time_bucket2 >= fromUnixTimestamp64Milli(1739318400000) AND __hdx_time_bucket2 <= fromUnixTimestamp64Milli(1765670400000)) GROUP BY toStartOfInterval(toDateTime(__hdx_time_bucket2), INTERVAL 1 minute) AS `__hdx_time_bucket` ORDER BY toStartOfInterval(toDateTime(__hdx_time_bucket2), INTERVAL 1 minute) AS `__hdx_time_bucket` LIMIT 10 SETTINGS short_circuit_function_evaluation = 'force_enable', optimize_read_in_order = 0, cast_keep_nullable = 1, additional_result_filter = 'x != 2', count_distinct_implementation = 'uniqCombined64', async_insert_busy_timeout_min_ms = 20000
```
Features: two CTEs, hash of three Map columns as series key, `last_value` and `any` aggregates, two-level GROUP BY, time bucketing, quantile, LIMIT.

**Q68. Gauge with delta()** [S20, "single gauge metric with a delta() function applied"]. Same as Q67 except the outer aggregate is `max(toFloat64OrDefault(toString(LastValue)))` and the `LastValue` line is:
```sql
              IF(date_diff('second', min(toDateTime(TimeUnix)), max(toDateTime(TimeUnix))) > 0, (argMax(Value, TimeUnix) - argMin(Value, TimeUnix)) * 60 / date_diff('second', min(toDateTime(TimeUnix)), max(toDateTime(TimeUnix))), 0) AS LastValue,
```
Features: argMax/argMin, date_diff, conditional.

**Q69. Sum metric: per-row rate from cumulative or delta temporality** [S20, "should generate sql for a single sum metric"]
```sql
WITH Source AS (
                SELECT
                  *,
                  cityHash64(ScopeAttributes, ResourceAttributes, Attributes) AS AttributesHash,
                  IF(
                    AggregationTemporality = 1,
                    Value, -- DELTA: Value is already the per-interval increase
                    greatest(Value - lagInFrame(toNullable(Value), 1, NULL) OVER (PARTITION BY AttributesHash ORDER BY TimeUnix), 0)
                  ) AS Rate,
                  IF(
                    AggregationTemporality = 1,
                    SUM(Value) OVER (PARTITION BY AttributesHash ORDER BY TimeUnix ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW),
                    Value
                  ) AS Sum
                FROM `default`.`otel_metrics_sum`
                WHERE (TimeUnix >= toStartOfInterval(fromUnixTimestamp64Milli(1739318400000), INTERVAL 5 minute) - INTERVAL 5 minute AND TimeUnix <= toStartOfInterval(fromUnixTimestamp64Milli(1765670400000), INTERVAL 5 minute) + INTERVAL 5 minute) AND ((MetricName = 'db.client.connections.usage'))),Bucketed AS (
            SELECT
              `__hdx_time_bucket2`,
              AttributesHash,
              Rate,
              Sum,
              ResourceAttributes,
              ResourceSchemaUrl,
              ScopeName,
              ScopeVersion,
              ScopeAttributes,
              ScopeDroppedAttrCount,
              ScopeSchemaUrl,
              ServiceName,
              MetricName,
              MetricDescription,
              MetricUnit,
              Attributes,
              StartTimeUnix,
              Flags,
              AggregationTemporality,
              IsMonotonic
            FROM (
              SELECT
                toStartOfInterval(toDateTime(TimeUnix), INTERVAL 5 minute) AS `__hdx_time_bucket2`,
                AttributesHash,
                -- Per-bucket increase: sum of raw per-row deltas. NULL
                -- Source.Rate (first row of each partition) is ignored by sum().
                sum(Source.Rate) AS Rate,
                -- Last cumulative reading in the bucket (by time), used by
                -- the no-aggFn last_value(Sum) outer projection. argMax is
                -- deterministic w.r.t. TimeUnix ordering unlike last_value
                -- which in a GROUP BY context is anyLast (order-dependent).
                argMax(Source.Sum, TimeUnix) AS Sum,
                any(ResourceAttributes) AS ResourceAttributes,
                any(ResourceSchemaUrl) AS ResourceSchemaUrl,
                any(ScopeName) AS ScopeName,
                any(ScopeVersion) AS ScopeVersion,
                any(ScopeAttributes) AS ScopeAttributes,
                any(ScopeDroppedAttrCount) AS ScopeDroppedAttrCount,
                any(ScopeSchemaUrl) AS ScopeSchemaUrl,
                any(ServiceName) AS ServiceName,
                any(MetricName) AS MetricName,
                any(MetricDescription) AS MetricDescription,
                any(MetricUnit) AS MetricUnit,
                any(Attributes) AS Attributes,
                any(StartTimeUnix) AS StartTimeUnix,
                any(Flags) AS Flags,
                any(AggregationTemporality) AS AggregationTemporality,
                any(IsMonotonic) AS IsMonotonic
              FROM Source
              GROUP BY AttributesHash, `__hdx_time_bucket2`
              ORDER BY AttributesHash, `__hdx_time_bucket2`
            )
          ) SELECT avg(
      toFloat64OrDefault(toString(Rate))
    ) AS "Value",toStartOfInterval(toDateTime(`__hdx_time_bucket2`), INTERVAL 5 minute) AS `__hdx_time_bucket` FROM `Bucketed` WHERE (`__hdx_time_bucket2` >= fromUnixTimestamp64Milli(1739318400000) AND `__hdx_time_bucket2` <= fromUnixTimestamp64Milli(1765670400000)) GROUP BY toStartOfInterval(toDateTime(`__hdx_time_bucket2`), INTERVAL 5 minute) AS `__hdx_time_bucket` ORDER BY toStartOfInterval(toDateTime(`__hdx_time_bucket2`), INTERVAL 5 minute) AS `__hdx_time_bucket` LIMIT 10 SETTINGS optimize_read_in_order = 0, cast_keep_nullable = 1, additional_result_filter = 'x != 2', count_distinct_implementation = 'uniqCombined64', async_insert_busy_timeout_min_ms = 20000
```
The `aggFn=increase` snapshot is identical except the outer aggregate is `sum(` instead of `avg(`.

Features: window functions (`lagInFrame` with PARTITION BY/ORDER BY; running SUM with ROWS UNBOUNDED PRECEDING), counter-reset clamp with `greatest`, two CTEs plus a subquery, argMax, two-level GROUP BY, time bucketing.

**Q70. Sum metric grouped by attribute, limited to the top 20 groups** [S20, "should limit aggFn=increase + groupBy to the top 20 groups via a TopGroups CTE"]. `Source` and `Bucketed` are as in Q69; the added CTE and outer statement are:
```sql
          ),TopGroups AS (
            SELECT `group`
            FROM (
              SELECT
                tuple(ServiceName) AS `group`,
                sum(Rate) AS `bucket_value`
              FROM Bucketed
              WHERE (ServiceName IS NOT NULL AND toString(ServiceName) != '')
              GROUP BY `group`, `__hdx_time_bucket2`
            )
            GROUP BY `group`
            ORDER BY max(`bucket_value`) DESC, `group`
            LIMIT 20
          ) SELECT sum(
      toFloat64OrDefault(toString(Rate))
    ) AS "Value",ServiceName,toStartOfInterval(toDateTime(`__hdx_time_bucket2`), INTERVAL 5 minute) AS `__hdx_time_bucket` FROM `Bucketed` WHERE (`__hdx_time_bucket2` >= fromUnixTimestamp64Milli(1739318400000) AND `__hdx_time_bucket2` <= fromUnixTimestamp64Milli(1765670400000)) AND (tuple(ServiceName) IN (SELECT `group` FROM TopGroups)) GROUP BY ServiceName,toStartOfInterval(toDateTime(`__hdx_time_bucket2`), INTERVAL 5 minute) AS `__hdx_time_bucket` ORDER BY toStartOfInterval(toDateTime(`__hdx_time_bucket2`), INTERVAL 5 minute) AS `__hdx_time_bucket` LIMIT 100000 SETTINGS optimize_read_in_order = 0, cast_keep_nullable = 1, additional_result_filter = 'x != 2', count_distinct_implementation = 'uniqCombined64', async_insert_busy_timeout_min_ms = 20000
```
Features: third CTE, top-N groups, tuple IN subquery, group by attribute.

**Q71. Histogram metric: count** [S20, "histogram metric queries count should generate a count query with grouping and time bucketing"]
```sql
WITH source AS (
        SELECT
            TimeUnix,
            AggregationTemporality,
            toStartOfInterval(toDateTime(TimeUnix), INTERVAL 2 minute) AS `__hdx_time_bucket`,
            [ResourceAttributes['host']] AS group,
            cityHash64(ScopeAttributes, ResourceAttributes, Attributes) AS attr_hash,
            cityHash64(ExplicitBounds) AS bounds_hash,
            toInt64(Count) AS current_count,
            lagInFrame(toNullable(current_count), 1, NULL) OVER (
                PARTITION BY group, attr_hash, bounds_hash, AggregationTemporality
                ORDER BY TimeUnix
            ) AS prev_count,
            CASE
                WHEN AggregationTemporality = 1 THEN current_count
                WHEN AggregationTemporality = 2 AND prev_count IS NOT NULL
                  THEN if( 
                    current_count < prev_count,
                    current_count,
                    current_count - prev_count
                  )
                ELSE 0
            END AS delta
        FROM `default`.`otel_metrics_histogram`
        WHERE (TimeUnix >= toStartOfInterval(fromUnixTimestamp64Milli(1739318400000), INTERVAL 2 minute) - INTERVAL 2 minute AND TimeUnix <= toStartOfInterval(fromUnixTimestamp64Milli(1765670400000), INTERVAL 2 minute) + INTERVAL 2 minute) AND ((MetricName = 'http.server.duration'))
    ),metrics AS (
        SELECT
            `__hdx_time_bucket`,
group,
            sum(delta) AS "Value"
        FROM source
        GROUP BY `__hdx_time_bucket`, group
    ) SELECT `__hdx_time_bucket`, group, "Value" FROM `metrics` WHERE (`__hdx_time_bucket` >= fromUnixTimestamp64Milli(1739318400000) AND `__hdx_time_bucket` <= fromUnixTimestamp64Milli(1765670400000)) LIMIT 10 SETTINGS short_circuit_function_evaluation = 'force_enable', optimize_read_in_order = 0, cast_keep_nullable = 1, additional_result_filter = 'x != 2', count_distinct_implementation = 'uniqCombined64', async_insert_busy_timeout_min_ms = 20000
```
Features: window function, CASE, Map access as group key (array literal), CTEs, time bucketing.

**Q72. Histogram metric: quantile from bucket counts** [S20, "histogram metric queries quantile should generate a query with grouping and time bucketing"]. The snapshot uses rank `0.5`.
```sql
WITH source AS (
          SELECT
            MetricName,
            ExplicitBounds,
            toStartOfInterval(toDateTime(TimeUnix), INTERVAL 2 minute) AS `__hdx_time_bucket`,
            group,
            sumForEach(deltas) as rates
          FROM (
            SELECT
              TimeUnix,
              MetricName,
              ExplicitBounds,
               group,
              attr_hash,
              any(attr_hash) OVER prev_row AS prev_attr_hash,
              count() OVER prev_row = 0 OR prev_attr_hash != attr_hash AS is_first_series_point,
              any(bounds_hash) OVER prev_row AS prev_bounds_hash,
              any(counts) OVER prev_row AS prev_counts,
              counts,
              multiIf(
                  AggregationTemporality = 2 AND is_first_series_point, 
                  arrayWithConstant(length(counts), toInt64(0)),

                  AggregationTemporality = 1 
                      OR bounds_hash != prev_bounds_hash 
                      OR arrayExists((x) -> x.2 < x.1, arrayZip(prev_counts, counts)), 
                  counts,

                  counts - prev_counts
              ) AS deltas
            FROM (
              SELECT
                  TimeUnix,
                  MetricName,
                  AggregationTemporality,
                  ExplicitBounds,
                  ResourceAttributes,
                  Attributes,[ServiceName] as group,
                  cityHash64(ScopeAttributes, ResourceAttributes, Attributes) AS attr_hash,
                  cityHash64(ExplicitBounds) AS bounds_hash,
                  CAST(BucketCounts AS Array(Int64)) counts
              FROM `default`.`otel_metrics_histogram`
              WHERE (TimeUnix >= toStartOfInterval(fromUnixTimestamp64Milli(1739318400000), INTERVAL 2 minute) - INTERVAL 2 minute AND TimeUnix <= toStartOfInterval(fromUnixTimestamp64Milli(1765670400000), INTERVAL 2 minute) + INTERVAL 2 minute) AND ((MetricName = 'http.server.duration'))
              ORDER BY group, attr_hash, TimeUnix ASC
            )
            WINDOW prev_row AS (
             PARTITION BY group
              ORDER BY attr_hash, TimeUnix
              ROWS BETWEEN 1 PRECEDING AND 1 PRECEDING
            )
          )
          GROUP BY __hdx_time_bucket, MetricName, group, ExplicitBounds
          ORDER BY __hdx_time_bucket
          ),points AS (
          SELECT
            `__hdx_time_bucket`,
group,
            MetricName,
            arrayZipUnaligned(arrayCumSum(rates), ExplicitBounds) as point,
            length(point) as n
          FROM source
          ),metrics AS (
          SELECT
            `__hdx_time_bucket`,
group,
            MetricName,
            point[n].1 AS total,
            0.5 * total AS rank,
            arrayFirstIndex(x -> if(x.1 > rank, 1, 0), point) AS upper_idx,
            point[upper_idx].1 AS upper_count,
            ifNull(point[upper_idx].2, inf) AS upper_bound,
            CASE
              WHEN upper_idx > 1 THEN point[upper_idx - 1].2
              WHEN point[upper_idx].2 > 0 THEN 0
              ELSE inf
            END AS lower_bound,
            if (
              lower_bound = 0,
              0,
              point[upper_idx - 1].1
            ) AS lower_count,
            CASE
                WHEN upper_bound = inf THEN point[upper_idx - 1].2
                WHEN lower_bound = inf THEN point[1].2
                ELSE lower_bound + (upper_bound - lower_bound) * ((rank - lower_count) / (upper_count - lower_count))
            END AS "Value"
          FROM points
          WHERE length(point) > 1 AND total > 0
          ) SELECT `__hdx_time_bucket`, group, "Value" FROM `metrics` WHERE (`__hdx_time_bucket` >= fromUnixTimestamp64Milli(1739318400000) AND `__hdx_time_bucket` <= fromUnixTimestamp64Milli(1765670400000)) LIMIT 10 SETTINGS short_circuit_function_evaluation = 'force_enable', optimize_read_in_order = 0, cast_keep_nullable = 1, additional_result_filter = 'x != 2', count_distinct_implementation = 'uniqCombined64', async_insert_busy_timeout_min_ms = 20000
```
Features: three CTEs, two nested subqueries, named WINDOW with a ROWS frame, window aggregates over arrays, element-wise array subtraction, `sumForEach` (-ForEach combinator), arrayCumSum, arrayZip/arrayZipUnaligned, arrayExists and arrayFirstIndex with lambdas, tuple element access, linear interpolation between bucket bounds, multiIf/CASE, time bucketing, GROUP BY.

**Q73. Multi-series metric ratio as share of total** [S20, "filters a share_of_total ratio through a wrapper, not HAVING (window function)"]. Outer statement only; the two inner branches are Q67-shaped gauge queries joined with `UNION ALL`.
```sql
SELECT * FROM (SELECT coalesce(anyOrNullIf(`__hdx_value`, `__hdx_series_idx` = 0), 0) / nullif(sum(anyOrNullIf(`__hdx_value`, `__hdx_series_idx` = 1)) OVER (), 0) AS "avg(metric.alpha)/avg(metric.beta)", * EXCEPT (`__hdx_value`, `__hdx_series_idx`) FROM (SELECT * REPLACE (toFloat64(`__hdx_value`) AS `__hdx_value`), 0 AS `__hdx_series_idx` FROM ( ...gauge query for 'metric.alpha' ... GROUP BY ServiceName) UNION ALL SELECT * REPLACE (toFloat64(`__hdx_value`) AS `__hdx_value`), 1 AS `__hdx_series_idx` FROM ( ...gauge query for 'metric.beta' ... GROUP BY ServiceName)) GROUP BY ALL) WHERE "avg(metric.alpha)/avg(metric.beta)" >= 0.2 ORDER BY "avg(metric.alpha)/avg(metric.beta)" DESC LIMIT 2 SETTINGS short_circuit_function_evaluation = 'force_enable', optimize_read_in_order = 0, cast_keep_nullable = 1, additional_result_filter = 'x != 2', count_distinct_implementation = 'uniqCombined64', async_insert_busy_timeout_min_ms = 20000
```
Features: UNION ALL, pivot through -OrNull and -If combinators, window aggregate `OVER ()`, `* EXCEPT`, `* REPLACE`, GROUP BY ALL, filter on a computed column through a wrapper, ORDER BY, LIMIT.

**Q74. List metric names** [https://clickhouse.com/docs/use-cases/observability/clickstack/ingesting-data/integration-examples/kafka-metrics (URL from the repo path; the page was read only from the docs repo at commit 8903628, the live URL was not requested)]
```sql
SELECT DISTINCT MetricName 
FROM otel_metrics_sum 
WHERE ServiceName = 'kafka' 
LIMIT 10
```
Features: DISTINCT, filter, LIMIT.

No sourced example found for:

- exponential histogram quantiles (`otel_metrics_exp_histogram` / `otel_metrics_exponential_histogram`)
- summary table queries (`ValueAtQuantiles`)
- exemplar queries
- a gauge "latest value" query written with `argMax(Value, TimeUnix)` over the whole range (Q67 uses `last_value` per bucket)

### K. ClickHouse-specific aggregates and window functions

**Q75. Deployment annotations: topK plus lagInFrame** [S17; same in S15 and S16 with a different ServiceName filter]
```sql
SELECT
  time,
  ServiceName AS tags,
  concat(ServiceName, ' deployed ', version, if(prev_version != '', concat(' (was ', prev_version, ')'), '')) AS text,
  'Deployment' AS title
FROM (
  SELECT
    toStartOfInterval(Timestamp, INTERVAL 30 second) AS time,
    ServiceName,
    topK(1)(ResourceAttributes['service.version'])[1] AS version,
    lagInFrame(topK(1)(ResourceAttributes['service.version'])[1])
      OVER (PARTITION BY ServiceName ORDER BY time) AS prev_version
  FROM ${database}.otel_traces
  WHERE $__timeFilter(Timestamp)
    AND ServiceName = ${service:singlequote}
    AND ResourceAttributes['service.version'] != ''
  GROUP BY ServiceName, time
  ORDER BY ServiceName, time
)
WHERE prev_version != '' AND prev_version != version
ORDER BY time
```
Features: topK, window function over an aggregate, subquery, Map access, time bucketing, change detection.

**Q76. Template variable queries with HAVING and count(DISTINCT)** [S16, S17]
```sql
SELECT database FROM system.tables WHERE name IN ('otel_logs', 'otel_traces') GROUP BY database HAVING count(DISTINCT name) = 2 ORDER BY database
```
```sql
SELECT ServiceName FROM ${database}.otel_traces WHERE $__timeFilter(Timestamp) GROUP BY ServiceName ORDER BY count() DESC LIMIT 10
```
```sql
SELECT DISTINCT SpanName FROM ${database}.otel_traces WHERE $__timeFilter(Timestamp) AND ServiceName = ${service:singlequote} ORDER BY SpanName
```
Features: HAVING, count(DISTINCT), DISTINCT, ORDER BY aggregate.

Coverage of the functions named in the request:

| Function | Sourced example on otel_* tables |
|---|---|
| window functions | Q33, Q69, Q71, Q72, Q73, Q75 |
| argMax / argMin | Q49, Q68, Q69 |
| countIf / sumIf | Q30, Q31, Q32, Q41, Q46, Q53 |
| uniq | Q26 |
| topK | Q75 |
| quantile / quantiles | Q35 to Q41, Q45, Q65 |
| arrayJoin / ARRAY JOIN | none found |
| sumMap | none found |
| uniqExact | none found |

### L. HyperDX / ClickStack features

**Q77. Event patterns: sampling query** [S11; S10 has the same without the `otel_v2.` prefix and aliases]
```sql
WITH
    now64(3) AS ts_to,
    ts_to - INTERVAL 900 SECOND AS ts_from,
    tableStats AS
    (
        SELECT count() AS total
        FROM otel_v2.otel_logs
        WHERE TimestampTime >= ts_from
          AND TimestampTime <= ts_to
    )
SELECT
    Body AS __hdx_pattern_field,
    TimestampTime AS __hdx_timestamp,
    SeverityText AS __hdx_severity_text,
    TimestampTime,
    ServiceName
FROM otel_v2.otel_logs
WHERE
    TimestampTime >= ts_from
    AND TimestampTime <= ts_to
    AND if(
        (SELECT total FROM tableStats) <= 10000,
        1,
        cityHash64(TimestampTime, rand()) %
            greatest(
                CAST((SELECT total FROM tableStats) / 10000, 'UInt32'),
                1
            ) = 0
    )
LIMIT 10000;
```
- S10 states the clustering itself is done with Drain3 at query time.
- The HyperDX file `packages/app/src/hooks/usePatterns.tsx` (same commit) runs drain3 `TemplateMiner` in Pyodide over the sampled rows; the patterns are not computed in SQL.

Features: CTE plus scalar aliases, scalar subqueries, random hash-modulo sampling, LIMIT.

**Q78. Event deltas: two-pass row sampling** [S10]
```sql
WITH PartIds AS (
    SELECT tuple(_part, _part_offset)
    FROM otel_traces
    WHERE Timestamp >= 1700000000
      AND Timestamp <= 1700003600
      AND Duration >= 500
      AND Duration <= 1000
    ORDER BY cityHash64(SpanId) DESC
    LIMIT 1000
)
```
```sql
SELECT *
FROM otel_traces
WHERE Timestamp >= 1700000000
  AND Timestamp <= 1700003600
  AND Duration >= 500
  AND Duration <= 1000
  AND indexHint((_part, _part_offset) IN PartIds)
ORDER BY cityHash64(SpanId) DESC
LIMIT 1000;
```
A rendered form in S20 (snapshot "should render a chart config CTE configuration correctly"):
```sql
WITH Parts AS (SELECT _part, _part_offset FROM `default`.`some_table` WHERE ((FieldA = 'test')) ORDER BY rand() DESC LIMIT 1000 SETTINGS optimize_read_in_order = 0, cast_keep_nullable = 1, additional_result_filter = 'x != 2', count_distinct_implementation = 'uniqCombined64', async_insert_busy_timeout_min_ms = 20000) SELECT * FROM `Parts` WHERE ((FieldA = 'test') AND (indexHint((_part, _part_offset) IN (SELECT tuple(_part, _part_offset) FROM Parts)))) ORDER BY rand() DESC LIMIT 1000 SETTINGS optimize_read_in_order = 0, cast_keep_nullable = 1, additional_result_filter = 'x != 2', count_distinct_implementation = 'uniqCombined64', async_insert_busy_timeout_min_ms = 20000
```
The comparison of Selection and Background attribute distributions is described in the docs (https://clickhouse.com/docs/clickstack/features/event-deltas) without SQL; no SQL for the per-attribute comparison was found.

Features: CTE, virtual columns `_part` and `_part_offset`, tuple IN, `indexHint`, ORDER BY hash, LIMIT.

**Q79. Facet value distribution with adaptive sampling** [S10]
```sql
WITH tableStats AS (
    SELECT
        count() AS total,
        greatest(CAST(total / 100000 AS UInt32), 1) AS sample_factor
    FROM otel_logs
    WHERE Timestamp >= '2024-01-01'
      AND Timestamp < '2024-03-01'
)
SELECT
    SpanAttributes['http.status_code'] AS value,
    count() AS count
FROM otel_logs
WHERE Timestamp >= '2026-01-01'
  AND Timestamp < '2026-03-01'
  AND cityHash64(Timestamp, rand()) %
      (SELECT sample_factor FROM tableStats) = 0
GROUP BY value
ORDER BY count DESC
LIMIT 100;
```
Features: CTE, scalar subquery, Map access, sampling, GROUP BY, ORDER BY, LIMIT.

**Q80. Heatmap (event deltas and dashboard heatmap tile)** [S25]. Expressions from the query builder; no rendered SQL was found.
```
log scale:    widthBucket(log(greatest(toFloat64(${valueExpression}), ${effectiveMin})), log(${effectiveMin}), log(${max}), ${nBuckets})
linear scale: widthBucket(${valueExpression}, ${effectiveMin}, ${max}, ${nBuckets})
```
- A first query computes the bounds: `aggFn: 'quantile'` at a low level with condition `${valueExpression} >= 0`, aliased `min`, and `aggFn: 'max'`, aliased `max`.
- A second query groups by the bucket expression aliased `x_bucket` and the time bucket. The count expression defaults to `count()`.
- The docs give the default Value as `(Duration)/1e6` and the default Count as `count()`.

Features: two-step query, quantile, widthBucket histogram binning, log transform, time bucketing.

**Q81. Sessions list** [S26]. Built from a config; the final statement template is:
```
        ${sessionsCTE}
        SELECT *
        FROM ${SESSIONS_CTE_NAME}
        ORDER BY maxTimestamp DESC
```
With a user filter:
```
        ${sessionsCTE},
        sessionIdsWithRecordings AS (${unionSessionIds(
          sessionIdsWithRecordingsQuery,
          otelSessionIdsWithRecordingsQuery,
        )}),
        sessionIdsWithUserActivity AS (${sessionIdsWithUserActivityQuery})
        SELECT *
        FROM ${SESSIONS_CTE_NAME}
        WHERE ${SESSIONS_CTE_NAME}.sessionId IN (
          SELECT sessionIdsWithRecordings.sessionId FROM sessionIdsWithRecordings
        ) OR ${SESSIONS_CTE_NAME}.sessionId IN (
          SELECT sessionIdsWithUserActivity.sessionId FROM sessionIdsWithUserActivity
        )
        ORDER BY maxTimestamp DESC
```
- The sessions CTE selects serviceName, sessionId, `MAX(<timestamp>)` as maxTimestamp, `MIN(<timestamp>)` as minTimestamp, and `count(*)` as sessionCount.
- It also selects conditional counts interactionCount (`<attrs>.component:"user-interaction"`), errorCount (`<statusCode>:error`) and recordingCount (`<spanName>:"record init"`), and `MAX(<attribute>)` per user attribute.
- It groups by serviceName, sessionId.

Features: CTEs, IN subqueries, UNION of id lists, conditional counts, GROUP BY two keys, ORDER BY.

**Q82. Chart-type SQL (line, stacked bar, table, pie, number).** Documented examples: Q19 to Q21, Q24, Q29, Q44 [S2]. Builder-generated templates: Q51, Q52, Q53 [S21].

The docs state the result mapping [S2]:

- Line / stacked bar: the first Date or DateTime column is the x-axis, numeric columns are series, and String/Map/Array columns are group names.
- Pie: the first numeric column is the slice value.
- Number: the first row of the first numeric column.
- Table: all columns.

**Q83. Materialized-column and Map-item rewrites** [S5]
```sql
ResourceAttributes['k8s.pod.name'] = 'checkout-675775c4cc-f2p9c'
```
is rewritten to
```sql
PodName = 'checkout-675775c4cc-f2p9c'
```
when `PodName String MATERIALIZED ResourceAttributes['k8s.pod.name']` exists, and
```sql
LogAttributes['k8s.pod.name'] = 'checkout'
```
is rewritten to
```sql
has(LogAttributeItems, concat('k8s.pod.name', '=', 'checkout'))
```
Features: Map access, array containment over `key=value` strings.

### M. Lucene-style search syntax and its SQL mapping

**Syntax** (https://clickhouse.com/docs/clickstack/features/search):

- Case-insensitive; whole-word match by default.
- `*Error*` for partial words.
- Terms in any order.
- `NOT` or `-` to exclude; `AND` / `OR`.
- Double quotes for exact phrases.
- `column:value`; comparisons `>`, `<`, `>=`, `<=` (example `Duration:>1000`); `property:*` for existence.
- A SQL mode accepts any WHERE clause.

**Documented mapping** [S27]:

- Free text "is rewritten to a multi-field SQL `ILIKE`".
- Negation "converts to SQL `NOT ILIKE`".
- Ranges `[100 TO 200]` use `BETWEEN`.
- `{}` is exclusive.
- Regex, fuzzy, proximity, boosting and field wildcards are not supported in Lucene mode.

**Mapping pairs from the HyperDX parser tests** [S22]. The implicit column in these tests is `Body`.

| Lucene | SQL |
|---|---|
| `bar` | `((hasToken(lower(Body), lower('bar'))))` |
| `foo bar baz` | `((hasToken(lower(Body), lower('foo'))) AND (hasToken(lower(Body), lower('bar'))) AND (hasToken(lower(Body), lower('baz'))))` |
| `"foo bar baz"` | `((hasToken(lower(Body), lower('foo')) AND hasToken(lower(Body), lower('bar')) AND hasToken(lower(Body), lower('baz')) AND (lower(Body) LIKE lower('%foo bar baz%'))))` |
| `*bar` | `((lower(Body) LIKE lower('%bar')))` |
| `foo:bar` | `((foo ILIKE '%bar%'))` |
| `-foo:bar` | `((foo NOT ILIKE '%bar%'))` |
| `foo:(bar*)` | `(((lower(foo) LIKE lower('bar%'))))` |
| `ServiceName:"foo bar baz"` | `((ServiceName = 'foo bar baz'))` |
| `-ServiceName:"a" AND ServiceName:"b" OR ServiceName:"c"` | `((ServiceName != 'a') AND (ServiceName = 'b') OR (ServiceName = 'c'))` |
| `ServiceName:"a" OR NOT (ServiceName:"b" AND ServiceName:"c")` | `((ServiceName = 'a') OR NOT ((ServiceName = 'b') AND (ServiceName = 'c')))` |
| `LogAttributes.error.message:"Failed to fetch"` | ``((`LogAttributes`['error.message'] = 'Failed to fetch' AND indexHint(mapContains(`LogAttributes`, 'error.message'))))`` |
| `LogAttributes.error.message:Failed` | ``((`LogAttributes`['error.message'] ILIKE '%Failed%' AND indexHint(mapContains(`LogAttributes`, 'error.message'))))`` |
| `-LogAttributes.error.message:Failed` | ``((`LogAttributes`['error.message'] NOT ILIKE '%Failed%'))`` |
| `LogAttributes.error.message:*` | ``(notEmpty(`LogAttributes`['error.message']) = 1 AND indexHint(mapContains(`LogAttributes`, 'error.message')))`` |
| `SeverityNumber:>10` | `((SeverityNumber > '10'))` |
| `foo:[1 TO 5]` | `((ifNull(toFloat64OrNull(foo) BETWEEN 1 AND 5, 0)))` |
| `Duration:[100 TO 500]` | `((Duration BETWEEN 100 AND 500))` |
| `Duration:{100 TO 500}` | `((Duration > 100 AND Duration < 500))` |
| `Duration:[100 TO *]` | `((Duration >= 100))` |
| `ServiceName:[* TO *]` | `(notEmpty(ServiceName) = 1)` |
| `Duration:250` | ``((`Duration` = CAST('250', 'Float64')))`` |
| `IsError:true` | ``((`IsError` = 1))`` |
| `ResourceAttributesJSON.error.message:("Failed to fetch")` | ``(((toString(`ResourceAttributesJSON`.`error`.`message`) ILIKE '%Failed to fetch%')))`` |
| `Events.Name:foo` | `(arrayExists(el -> el ILIKE '%foo%', Events.Name))` |
| `Events.Name:"foo"` | `(has(Events.Name, 'foo'))` |
| `-Events.Name:"foo"` | `(NOT has(Events.Name, 'foo'))` |
| `Events.Attributes.message:*` | `(arrayExists(el -> notEmpty(toString(el['message'])) = 1, Events.Attributes))` |

With a text index on the implicit column, the same test file expects `((hasAllTokens(Body, 'foo')))`.

Features used by generated predicates: hasToken/hasAllTokens, lower, LIKE/ILIKE, Map access plus `mapContains`, `indexHint`, BETWEEN, notEmpty, CAST, arrayExists with a lambda, `has`, JSON path access with toString.

## Section 3: Not found, and fetch status

**Categories with no sourced example:**

- explicit JOIN between logs and traces on TraceId (Q61 and Q62 use a filter and an IN subquery)
- single-trace parent-child reconstruction in SQL
- exception / span-event-specific queries, and ARRAY JOIN / arrayJoin over events
- exponential histogram, summary and exemplar queries
- sumMap and uniqExact on OTel tables
- rendered SQL for the HyperDX service map (Q65), waterfall (Q60), heatmap (Q80), sessions (Q81) and the event-deltas attribute comparison; only templates or configs were found

**Fetched but not used as catalogue sources:**

- https://clickhouse.com/blog/storing-log-data-in-clickhouse-fluent-bit-vector-open-telemetry: its analytical queries run against `vector.vector_logs`, not an OTel table.
- https://clickhouse.com/blog/building-a-logging-platform-with-clickhouse-and-saving-millions-over-datadog and https://clickhouse.com/blog/the-state-of-sql-based-observability: keyword scan only; no `otel_logs` or `otel_metrics` references found.
- https://clickhouse.com/blog/faster-root-cause-for-slow-traces-with-clickstack-event-deltas and https://clickhouse.com/blog/whats-new-in-clickstack-august-2026: no SQL statements found.
- HyperDX service dashboard sources (`ServicesDashboardPage/*.tsx`, `ServiceDashboard*.tsx`): config objects only (quantile 0.95/0.5, `aggFn: 'histogram'` level 20, `groupArray`, count with error condition); no rendered SQL.

**Fetched successfully (HTTP 200, curl):**

- raw.githubusercontent.com: clickhouseexporter `README.md` and the 12 `*_table.sql` / `*_mv.sql` templates (main at 575caa9)
- raw.githubusercontent.com: ClickHouse/clickhouse-docs, 167 files under `docs/use-cases/observability` at commit 8903628
- live `.md` pages under clickhouse.com/docs for: schemas, sql-visualizations, alerts, search, elastic search migration, performance-tuning, materialized-views, trace-sampling, event-deltas, event-patterns, service-maps, dashboards overview, schema-design, grafana, integrating-opentelemetry
- clickhouse.com blog and resources pages listed as S9 to S14 and S28, plus the four in "fetched but not used"
- hyperdxio/hyperdx files at 9b96252
- grafana/clickhouse-datasource files at e573375
- ClickHouse/opentelemetry-demo dashboard at d658416
- GitHub tree API for the five repositories

For every docs page quoted from the repo copy, the quoted SQL blocks were checked to be present on the live page.

**Failed (HTTP 404):**

- https://clickhouse.com/blog/clickstack-a-high-performance-oss-observability-stack
- https://clickhouse.com/blog/building-an-observability-solution-with-clickhouse-part-1-logs
- https://clickhouse.com/blog/building-an-observability-solution-with-clickhouse-part-2-traces
- https://clickhouse.com/blog/clickstack-service-maps
- https://clickhouse.com/docs/observability/schema-design
- https://clickhouse.com/docs/use-cases/observability/clickstack/materialized-views (the working slug is `.../materialized_views`, which redirects to S4)
- https://clickhouse.com/docs/use-cases/observability/clickstack/trace-sampling (the working URL is S6)
- https://raw.githubusercontent.com/ClickHouse/opentelemetry-demo/main/src/grafana/provisioning/dashboards/general/otel-traces-clickhouse.json (path cited in S9)

**Other notes:**

- Old `/docs/use-cases/observability/clickstack/...` URLs return 308 redirects to `/docs/clickstack/...`.
- Three web searches were run; no personal or project identifiers were sent.
- No files were created or modified in any repository.
