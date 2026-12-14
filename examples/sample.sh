#!/usr/bin/env bash
# Keep every trace containing an error span, plus a stable fraction of the rest.
set -euo pipefail
umask 077
if (( $# != 3 )) || ! [[ $3 =~ ^([0-9]|[1-9][0-9]|100)$ ]]; then
  echo "usage: $0 RUN OUTDIR PERCENT (integer 0..100)" >&2
  exit 2
fi
# Both passes and the derived run must include every row of each chosen trace.
unset DTEL_SIGNAL DTEL_SERVICE DTEL_TRACE DTEL_FROM DTEL_TO DTEL_LIMIT DTEL_REGEXP
mkdir -- "$2"
dtel report "$1" > "$2/source.json"
dtel slice --signal span "$1" | jq -n --argjson pct "$3" '
  def bucket:
    ascii_downcase[0:4] | explode |
    reduce .[] as $c (0; . * 16 + (if $c <= 57 then $c - 48 else $c - 87 end));
  reduce inputs as $s ({};
    if $s.trace_id != null and
       ($s.status == "ERROR" or ($s.trace_id | bucket) * 100 < $pct * 65536)
    then .[$s.trace_id] = true else . end)
' > "$2/traces.json"

# Pass the original lines through unchanged, including large integer attributes.
# Finish both source reads before sealing the derived run.
dtel slice --signal log,span "$1" |
  jq -Rr --slurpfile ids "$2/traces.json" '
    (fromjson | .trace_id) as $id | select($id != null and $ids[0][$id])
  ' > "$2/selected.ndjson"
dtel write --format ndjson --store "$2/runs" --report-file "$2/job.json" "$2/selected.ndjson"
rm "$2/selected.ndjson"
dtel stats "$(jq -er .directory "$2/job.json")"
