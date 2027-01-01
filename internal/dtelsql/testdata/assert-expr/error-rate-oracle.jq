# Card 38 independent oracle (doc/21 acceptance item 2), LOCAL to this
# repo - it reads the sealed fixture through zstd, never the sibling
# checkout. It recomputes the error-rate gate of report-error-rate.sql
# by division and produces [n, e, violated] for the excerpt:
#   zstd -dc testdata/sealed-openobserve-outage/spans.ndjson.zst \
#     | jq -s --argjson limit 5 -f testdata/assert-expr/error-rate-oracle.jq
# -> [2,1,true]. It assumes the fixture is valid and does no report or
# manifest checks (the CLI's evidence validation stays authoritative).
map(select(.service == "dotnet_demo-reporting-service"
           and .kind == "SERVER" and .name == "GET /reports/build"))
| length as $n
| (map(select(.status == "ERROR")) | length) as $e
| [$n, $e, ($n < 2 or
    any(.[]; .status | . != "UNSET" and . != "OK" and . != "ERROR")
    or 100 * $e / $n > $limit)]
