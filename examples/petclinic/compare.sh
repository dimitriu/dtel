#!/usr/bin/env bash
set -euo pipefail

if (( $# != 2 )); then
  echo "usage: $0 LEFT_RUN RIGHT_RUN" >&2
  exit 2
fi
example=$(cd -- "$(dirname -- "$0")" && pwd)
{
  "$example/dashboard.sh" "$1" &&
    "$example/dashboard.sh" "$2"
} | jq -s '
  def route_key: [.method, .route] | @json;
  def delta($left; $right):
    if $left == null or $right == null then null
    else (($right - $left) * 100 | round) / 100
    end;
  if length != 2 then error("expected two dashboards") else . end |
  .[0] as $left | .[1] as $right |
  ($left.routes | INDEX(.[]; route_key)) as $l |
  ($right.routes | INDEX(.[]; route_key)) as $r |
  {
    counts: {left: $left.counts, right: $right.counts},
    routes: [
      (($l + $r) | keys[]) as $key |
      {
        method: ($key | fromjson | .[0]),
        route: ($key | fromjson | .[1]),
        left_requests: ($l[$key].requests // 0),
        right_requests: ($r[$key].requests // 0),
        left_p95_ms: $l[$key].p95_ms,
        right_p95_ms: $r[$key].p95_ms,
        delta_p95_ms: delta($l[$key].p95_ms; $r[$key].p95_ms)
      }
    ]
  }'
