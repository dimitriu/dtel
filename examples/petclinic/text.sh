#!/usr/bin/env bash
set -euo pipefail

if (( $# != 1 )); then
  echo "usage: $0 RUN_DIRECTORY" >&2
  exit 2
fi
example=$(cd -- "$(dirname -- "$0")" && pwd)
{
  dtel report "$1" &&
    "$example/dashboard.sh" "$1"
} | jq -sr '
  def row($widths):
    . as $cells |
    [range(0; $widths | length) as $i |
      $widths[$i] as $width |
      ($cells[$i] // "-" | tostring | gsub("[[:cntrl:]]"; " ")) |
      if length > $width then .[0:($width - 3)] + "..."
      else . + " " * ($width - length)
      end] | join("  ") | sub(" +$"; "");

  if length != 2 then error("expected a job report and a dashboard") else . end |
  .[0] as $job | .[1] as $dash |
  "PetClinic | exit \($job.exit_code // "-") | \($job.capture) | \($job.rejected_requests) rejected",
  ($dash.counts | "Logs \(.logs) | spans \(.spans) | error spans \(.error_spans) | traces \(.traces)"),
  ($dash.counts | "Metrics \(.metric_points) points | \(.metric_names) names"),
  "",
  "GET /oups",
  (["HTTP", "SERVER SPANS", "HISTOGRAM REQUESTS", "LINKED ERROR LOGS"],
   ([$dash.crash_requests[] | select(.http_status == 500)] as $crashes |
    [500, ($crashes | length),
     ([$dash.http_histograms[] |
       select(.method == "GET" and .route == "/oups" and .status == 500) |
       .observations] | add),
     ([$crashes[] as $crash | $crash.logs[] |
       select(.sev_num >= 17 and .span_id == $crash.span_id)] | length)])
   | row([4, 12, 18, 17])),
  "",
  "POST /owners/{ownerId}/pets/new (traces with JDBC spans)",
  ([$dash.pet_registration[] | select(.database_spans > 0)] | sort_by(.http_status) |
   if length == 0 then "(no matching traces with JDBC spans)"
   else
     (["HTTP", "TRACE SPANS", "JDBC SPANS", "JDBC ERRORS", "FAILED SQL"],
      (.[] | [.http_status, .trace_spans, .database_spans, (.database_errors | length),
          (.database_errors | map([.operation, .table] | map(select(. != null)) | join(" ")) |
           unique | if length > 0 then join(", ") else null end)]))
     | row([4, 11, 10, 11, 30])
   end),
  "",
  "JVM memory at latest export (MiB)",
  ($dash.jvm_memory |
   if length == 0 then "(no JVM memory points)"
   else
     (["JVM", "HEAP", "NON-HEAP"],
      (to_entries[] | [(.key + 1), .value.heap_mib, .value.non_heap_mib]))
     | row([3, 10, 10])
   end)'
