#!/usr/bin/env bash
set -euo pipefail

if (( $# != 1 )); then
  echo "usage: $0 RUN_DIRECTORY" >&2
  exit 2
fi
example=$(cd -- "$(dirname -- "$0")" && pwd)
dtel report "$1" | jq -e '
  .exit_code == 0 and .capture == "complete" and .rejected_requests == 0
' >/dev/null

"$example/dashboard.sh" "$1" | jq -e '
  (.crash_requests | length >= 2) and
  all(.crash_requests[]; .http_status == 500 and .span_status == "ERROR") and
  any(.crash_requests[]; any(.logs[]; .sev_num >= 17 and .linked_span == "GET /oups")) and
  any(.pet_registration[];
    .database_spans > 0 and
    any(.slowest_database_path[]; .name == "POST /owners/{ownerId}/pets/new") and
    any(.slowest_database_path[]; .name | startswith("OwnerRepository."))
  ) and
  any(.http_histograms[]; .route == "/oups" and .status == 500 and .observations >= 2)
' >/dev/null
