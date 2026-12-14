def key($trace; $span): [$trace, $span] | join(":");
def span_key: key(.trace_id; .span_id);
def error_log: (.sev_num // 0) >= 17;
def short: ltrimstr("dotnet_demo-") | rtrimstr("-service");
def milliseconds: .duration_ns | tonumber / 1000000;
def ts_order: [(.ts | length), .ts];
def percentile($fraction):
  sort as $values
  | if length == 0 then null else $values[(length * $fraction | ceil) - 1] end;

def cross_service($lookup):
  [ .[] as $child
    | $lookup[key($child.trace_id; $child.parent_id)] as $parent
    | select($parent != null and $parent.service != $child.service)
    | {from: $parent.service, to: $child.service, upstream: $parent.name,
       upstream_kind: $parent.kind,
       downstream: $child.name, downstream_kind: $child.kind,
       downstream_instance: $child.res["service.instance.id"],
       downstream_correlation: $child.attr["app.correlation_id"]} ];

def log_links($lookup):
  [ .[] as $log
    | $lookup[$log | span_key] as $span
    | select($span != null)
    | {service: $log.service, severity: $log.sev, is_error: ($log | error_log),
       body: $log.body, operation: $span.name, span_status: $span.status,
       span_id: $log.span_id} ];

def phases($spans; $logs; $lookup):
  [ $requests[] as $request
    | ($request.traceparent | split("-") | .[2]) as $marker_id
    | $lookup[$request | span_key] as $server
    | [$spans[] | select(.trace_id == $request.trace_id)] as $s
    | [$logs[] | select(.trace_id == $request.trace_id)] as $l
    | ($l | log_links($lookup)) as $links
    | $request + {
        marker_id: $marker_id,
        marker_is_server_parent: ($server.kind == "SERVER" and
                                  $server.service == "dotnet_demo-reporting-service" and
                                  $server.parent_id == $marker_id),
        services: ($s | map(.service) | unique),
        span_count: ($s | length),
        matched_logs: ($links | length),
        unmatched_logs: (($l | length) - ($links | length)),
        error_log_count: ($l | map(select(error_log)) | length),
        error_spans: [$s[] | select(.status == "ERROR") | {service, name, kind}],
        error_log_links: [$links[] | select(.is_error)],
        report_ms: ($server | if .duration_ns then milliseconds else null end),
        cross_service: ($s | cross_service($lookup)),
        timeline: ([$s[] | select(.duration_ns)
          | {service: (.service | short), name, kind, status,
             start_ts, span_id, parent_id, duration_ms: milliseconds}]
          | sort_by(.start_ts, .span_id))
      } ];

def cumulative_series:
  [ .[]
    | select(.temporality == "cumulative" and
             (.name == "dotnet_demo.requests" or
              .name == "dotnet_demo.downstream.calls" or
              .name == "dotnet_demo.failures" or
              .name == "dotnet_demo.operation.duration"))
    | {service, name, unit, instance: .res["service.instance.id"],
       dimensions: .attr, start_ts, ts,
       value: ((.val // .histogram.count // "0") | tonumber),
       histogram: (.histogram | if . == null then null
                                else {count, sum, min, max, explicitBounds, bucketCounts} end)}
  ]
  | group_by([.service, .name, .instance, .dimensions, .start_ts])
  | map(sort_by(ts_order)
    | first as $first | last as $last
    | $last + {points: length,
       observed_delta: (if length > 1 then $last.value - $first.value else null end)});

def exemplars($lookup; $phase_by_trace):
  [ .[] as $metric
    | $metric.exemplars[]?
    | select(.trace_id and .span_id)
    | $lookup[span_key] as $span
    | {metric: $metric.name, service: $metric.service, trace_id, span_id, value: .val,
       phase: $phase_by_trace[.trace_id], matched_operation: $span.name} ]
  | unique;

def latencies:
  map(select(.duration_ns))
  | group_by([.service, .name])
  | map({service: .[0].service, operation: .[0].name, count: length,
         p50_ms: (map(milliseconds) | percentile(0.50)),
         p95_ms: (map(milliseconds) | percentile(0.95))});

def windows:
  # Window start in Unix seconds. Keep row timestamps out of floating-point arithmetic.
  group_by(.ts[0:-9])
  | map({unix_second: .[0].ts[0:-9],
         logs: (map(select(.signal == "log")) | length),
         errors: (map(select((.signal == "log" and error_log) or
                             (.signal == "span" and .status == "ERROR"))) | length),
         spans: (map(select(.signal == "span")) | length),
         metrics: (map(select(.signal == "metric")) | length)});

. as $rows
| [$rows[] | select(.signal == "span")] as $spans
| [$rows[] | select(.signal == "log")] as $logs
| [$rows[] | select(.signal == "metric")] as $metrics
| (reduce $spans[] as $span ({}; .[$span | span_key] = $span)) as $lookup
| (reduce $requests[] as $request ({}; .[$request.trace_id] = $request.phase)) as $phase_by_trace
| {
    phases: phases($spans; $logs; $lookup),
    signal_counts: {logs: ($logs | length), spans: ($spans | length), metrics: ($metrics | length)},
    latency_by_operation: ($spans | latencies),
    metric_names: ($metrics | map(.name) | unique),
    metric_series: ($metrics | cumulative_series),
    exemplar_links: ($metrics | exemplars($lookup; $phase_by_trace)),
    timeline_seconds: ($rows | windows)
  }
