# petclinic-method-types.jq - RAW-CAPTURE type validation for the
# PetClinic /oups trio (review-codex-5.txt R8, card 41 wave R8).
#
# The trio SQL (sql/petclinic/too-few-crashes.sql,
# wrong-crash-status.sql, linked-crash-log.sql) filters the /oups
# SERVER population with attr('http.request.method') IS NOT NULL,
# while the upstream dashboard
# (../dtel/examples/petclinic/dashboard.jq) and the independent oracle
# (petclinic-selected-oracle.jq) filter with jq TRUTHINESS. The two
# engines agree on exactly the domain where a present non-null method
# is a JSON string: every string is truthy in jq (including "" and the
# literal string "false") and non-NULL in SQL, and absent/null is
# excluded by both. A JSON boolean, number, array or object method is
# OUTSIDE that domain - jq truthiness drops a boolean false while the
# SQL accessor renders it as non-NULL text - so no parity claim may be
# made on such input.
#
# This validator is the explicit contract boundary: check.sh runs it
# BEFORE any PetClinic check in --full-capture-petclinic mode and
# treats any violation as unusable input (exit 2), never as a mismatch
# and never as acceptable SQL parity. Default, --live, --list and
# --pc-run modes never invoke it.
#
# usage:
#   zstd -dc spans.ndjson.zst | jq -en -f petclinic-method-types.jq
#
# Input: the RAW span capture rows, one JSON object per line (the
# zstd -dc decompression of spans.ndjson.zst; every raw row carries
# its "signal" field). The filter STREAMS the rows (reduce inputs) -
# memory stays bounded: only the violation COUNT is collected, never
# the capture.
#
# Output: the literal true (jq exit 0 under -e) when every petclinic
# SERVER span on route /oups carries an absent, null or JSON-string
# http.request.method. Any present non-null non-string method ends in
# error(...) - jq exit 5 - with a bounded GENERIC message (a violation
# count only; the raw value is never echoed). Missing/null methods
# remain absent and are excluded by both engines. Other routes,
# services, kinds and signals are not validated here.
#
# The literal string "false" is a VALID method value: truthy in jq and
# non-NULL in SQL, so both engines include it. This validator never
# compares method TEXT to "false" - it checks the JSON type only.

# One raw row is a violation when it is a petclinic SERVER span on
# route /oups whose http.request.method is present, non-null and not
# a JSON string. The guards are ordered so no attribute is indexed
# before its container is known to be an object (jq's `and`
# short-circuits left to right, the same discipline
# validate_query_output in check.sh relies on).
def method_type_violation:
  (type == "object")
  and (.signal == "span")
  and (.service == "petclinic")
  and (.kind == "SERVER")
  and ((.attr | type) == "object")
  and (.attr["http.route"] == "/oups")
  and (.attr["http.request.method"] != null)
  and ((.attr["http.request.method"] | type) != "string");

reduce inputs as $row ({violations: 0};
  if ($row | method_type_violation) then .violations += 1 else . end)
| if .violations == 0 then true
  else error("\(.violations) petclinic /oups SERVER span(s) carry a non-string http.request.method (unusable raw capture)")
  end
