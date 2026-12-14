def ms: (. / 10000 | round) / 100;
def rank($p):
  if length == 0 then null else .[((length * $p | ceil) - 1)] | ms end;

def route: .attr["http.route"] // "(unresolved)";
def status: .attr["http.response.status_code"] // 0;
def span_key: [.trace_id, .span_id] | @json;
def operation: {name, kind, status};
def chrono: [(.ts | length), .ts];

def ancestry($index):
  . as $span |
  if $span == null then []
  else $index[([$span.trace_id, $span.parent_id] | @json)]
    | ancestry($index) + [$span | operation]
  end;

def jdbc:
  select(.attr["db.system.name"] or .attr["db.system"] or
    ((.scope // "") | endswith(".jdbc")));

def latest_cumulative:
  group_by([.scope, .name, .res, .attr, .start_ts]) | map(max_by(chrono));

def memory_mib:
  if length == 0 then null else map(.val | tonumber) | add / 1048576 | round end;

def jvm_memory:
  map(select(.name == "jvm.memory.used" and .unit == "By" and .val != null)) |
  group_by([.scope, .res, .attr]) | map(max_by(chrono)) |
  group_by(.res) | map({
    heap_mib: (map(select(.attr["jvm.memory.type"] == "heap")) | memory_mib),
    non_heap_mib: (map(select(.attr["jvm.memory.type"] == "non_heap")) | memory_mib)
  });

def route_spans:
  group_by([.attr["http.request.method"], route]) |
  map(
    . as $spans |
    map(.duration_ns | select(. != null) | tonumber) | sort |
    {
      method: $spans[0].attr["http.request.method"],
      route: ($spans[0] | route),
      requests: ($spans | length),
      http: ($spans | group_by(status) | map({status: (.[0] | status), requests: length})),
      errors: ($spans | map(select(.status == "ERROR")) | length),
      p50_ms: rank(0.50),
      p95_ms: rank(0.95),
      max_ms: (last | if . == null then null else ms end)
    }
  );

[inputs | select(.service == "petclinic")] as $rows |
[$rows[] | select(.signal == "span")] as $spans |
[$spans[] | select(.kind == "SERVER" and .attr["http.request.method"])] as $http |
[$rows[] | select(.signal == "log")] as $logs |
[$rows[] | select(.signal == "metric")] as $metrics |
[$metrics[] | select(.name == "http.server.request.duration" and .kind == "histogram")] as $duration |
INDEX($spans[]; span_key) as $span_index |
($spans | group_by(.trace_id) | INDEX(.[0].trace_id)) as $trace_index |
($logs | group_by(.trace_id) | INDEX(.[0].trace_id // "")) as $log_index |
{
  counts: {
    logs: ($logs | length),
    spans: ($spans | length),
    traces: ($trace_index | length),
    error_spans: ($spans | map(select(.status == "ERROR")) | length),
    metric_names: ($metrics | map(.name) | unique | length),
    metric_points: ($metrics | length)
  },
  routes: ($http | route_spans),
  crash_requests: [
    $http[] | select(route == "/oups") |
    . as $request |
    ($log_index[.trace_id] // []) as $correlated |
    {
      trace_id,
      span_id,
      http_status: status,
      span_status: .status,
      errors_in_trace: ($trace_index[.trace_id] | map(select(.status == "ERROR") | operation)),
      logs: [
        $correlated[] |
        {sev, sev_num, body, scope, span_id, linked_span: ($span_index[span_key] | .name)}
      ],
      matching_logs: ($correlated | map(select(.span_id == $request.span_id)) | length)
    }
  ],
  pet_registration: [
    $http[] | select(.attr["http.request.method"] == "POST" and route == "/owners/{ownerId}/pets/new") |
    ($trace_index[.trace_id] | map(jdbc)) as $db |
    {
      trace_id,
      http_status: status,
      trace_spans: ($trace_index[.trace_id] | length),
      database_spans: ($db | length),
      database_errors: [
        $db[] | select(.status == "ERROR") |
        {
          operation: (.attr["db.operation.name"] // .attr["db.operation"] // "(unknown)"),
          table: (.attr["db.collection.name"] // .attr["db.sql.table"]),
          path: ancestry($span_index)
        }
      ],
      slowest_database_path: ($db | max_by((.duration_ns // "0") | tonumber) | ancestry($span_index))
    }
  ],
  http_histograms: (
    $duration | map(select(.temporality == "cumulative")) | latest_cumulative |
    group_by([.attr["http.request.method"], route, status, .unit]) |
    map({
      method: .[0].attr["http.request.method"],
      route: (.[0] | route),
      status: (.[0] | status),
      unit: .[0].unit,
      series: length,
      observations: (map(.histogram.count // "0" | tonumber) | add),
      sum: (map(.histogram.sum // 0) | add)
    })
  ),
  matched_http_exemplars: [
    $duration[] | . as $point |
    .exemplars[]? |
    $span_index[span_key] as $span |
    select($span != null) |
    {route: ($point | route), trace_id, span_id, sample: .val, unit: $point.unit, span: $span.name}
  ] | unique_by(span_key),
  jvm_memory: ($metrics | jvm_memory)
}
