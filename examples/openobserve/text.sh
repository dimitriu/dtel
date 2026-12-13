#!/usr/bin/env bash
set -euo pipefail

if (($# != 1)); then
  printf 'usage: %s RUN\n' "$0" >&2
  exit 2
fi

example=$(cd -- "$(dirname -- "$0")" && pwd)
"$example/dashboard.sh" "$1" | jq -r '
  def right($width): tostring | (" " * ([0, $width - length] | max)) + .;
  def left($width): tostring | . + (" " * ([0, $width - length] | max));
  def line($phase; $http; $spans; $errors; $audit; $ms):
    [$phase | left(8)] + [$http | right(5)] + [$spans | right(6)] +
    [$errors | right(7)] + [$audit | left(10)] + [$ms | right(8)] | join("  ");
  def audit:
    if any(.cross_service[]; .to == "dotnet_demo-audit-service") then "reached"
    elif .traceparent | endswith("-00") then "unsampled"
    else "no span"
    end;
  def latency: if . == null then "-" else (. * 10 | round / 10) end;
  def requests:
    [.metric_series[]
     | select(.name == "dotnet_demo.requests" and
              .service == "dotnet_demo-reporting-service" and
              .dimensions.operation == "BuildReport")]
    | group_by(.dimensions.outcome)
    | sort_by(.[0].dimensions.outcome == "failure")
    | map("\(map(.value) | add) \(.[0].dimensions.outcome)") | join(", ");

  line("Phase"; "HTTP"; "Spans"; "Errors"; "Audit"; "Server ms"),
  (.phases[] | line(.phase; .status; .span_count; (.error_spans | length);
                    audit; (.report_ms | latency))),
  "",
  (.signal_counts | "Capture   \(.logs) logs, \(.spans) spans, \(.metrics) metric points"),
  (requests | select(length > 0) | "BuildReport cumulative requests   " + .)
'
