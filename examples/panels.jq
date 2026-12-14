# Input to each panel is an array of v1 rows for one capture.

# Split signed nanoseconds before converting to numbers so jq keeps every digit.
def time_key:
  .ts | (if startswith("-") then -1 else 1 end) as $sign
  | ("0000000000" + ltrimstr("-"))
  | [(.[:-9] | tonumber) * $sign, (.[-9:] | tonumber) * $sign];

def unix_second:
  time_key | if .[1] < 0 then .[0] - 1 else .[0] end;

# Prefer the logging framework's template when available. Group the first
# line only, so a stack trace does not create one group per line number.
def log_patterns:
  map(select(.signal == "log") |
      {service, severity: (.sev // "unknown"), scope, ts, trace_id,
       pattern: ((.attr["OriginalFormat"] // .attr["{OriginalFormat}"] // .body // "")
         | tostring | split("\n")[0] // ""
         | gsub("[0-9a-fA-F]{8}-[0-9a-fA-F-]{27}|[0-9a-fA-F]{16,32}"; "<id>")
         | gsub("[0-9]+([.][0-9]+)?"; "#"))})
  | group_by([.service, .severity, .scope, .pattern])
  | map(.[0] + {events: length, traces: (map(.trace_id // empty) | unique | length),
                first_ts: (min_by(time_key).ts), last_ts: (max_by(time_key).ts)}
        | del(.ts, .trace_id))
  | sort_by(-.events, .service, .pattern);

# Count completions, not child operations. Use a nearest-rank p95.
def server_windows($seconds):
  def window_start: unix_second / $seconds | floor * $seconds;
  if ($seconds | type) != "number" or $seconds < 1 or ($seconds | floor) != $seconds
  then error("window must be a positive integer number of seconds") else . end
  | map(select(.signal == "span" and .kind == "SERVER"))
  | group_by([.service, window_start])
  | map((map(.duration_ns // empty | tonumber) | sort) as $ns
        | (map(select(.status == "ERROR")) | length) as $errors
        | {service: .[0].service, window_start: (.[0] | window_start | todateiso8601),
           requests: length, per_second: (length / $seconds), errors: $errors,
           error_pct: (100 * $errors / length),
           p95_ms: ($ns | if length > 0 then .[(length * 0.95 | ceil) - 1] / 1e6 else null end)});

# Join on trace ID first, then on span ID inside each trace. A failed
# dependency can be handled by the caller and never reach the HTTP client.
def failed_traces:
  map(select(.trace_id and (.signal == "log" or .signal == "span")))
  | group_by(.trace_id)
  | map(. as $trace
        | map(select(.signal == "span")) as $spans
        | ($spans | map(select(.status == "ERROR"))) as $failed
        | select($failed | length > 0)
        | INDEX($spans[]; .span_id) as $by_id
        | {trace_id: .[0].trace_id,
           servers: [$spans[] | select(.kind == "SERVER") | {service, name, status}],
           failures: [$failed[] | {service, name, span_id, caller: $by_id[.parent_id // ""].name}],
           logs: [$trace[] | select(.signal == "log")
                  | {service, sev, body, operation: $by_id[.span_id // ""].name}]});

# Use an actual bucket edge to avoid guessing how observations are
# distributed within a bucket. Never sum successive cumulative exports.
def http_budget($seconds):
  map(select(.signal == "metric" and .name == "http.server.request.duration"
             and .kind == "histogram" and .unit == "s" and .temporality == "cumulative"))
  | group_by([.service, .res, .scope, .attr, .start_ts])
  | map(max_by(time_key)
        | (.histogram.explicitBounds | index($seconds)) as $edge
        | if $edge == null then error("threshold must match a histogram bound in seconds") else . end
        | {service, status: .attr["http.response.status_code"],
           count: (.histogram.count | tonumber),
           within: (.histogram.bucketCounts[:$edge+1] | map(tonumber) | add)})
  | group_by([.service, .status])
  | map({service: .[0].service, status: .[0].status,
         observations: (map(.count) | add), within: (map(.within) | add)}
        | .over = (.observations - .within));
