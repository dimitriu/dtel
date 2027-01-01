# shared-lib-check.jq - the shared jq-library comparison (card 33,
# doc/17 item "Include a shared jq-library comparison").
#
# Recomputes the ported checks' row sets with the EXTRACTED helpers
# (ci-helpers.jq, from the dtel example dashboards) instead of
# independent predicates, so each SQL check is compared against two
# jq versions: the independent oracle and this readable library
# version. Emits the same shapes as the independent oracles for the
# compared checks.
#
# usage:
#   jq -L <oracle dir> -s -f shared-lib-check.jq registration.ndjson
#   jq -L <oracle dir> -s -f shared-lib-check.jq outage.ndjson
# The input file's signals decide which section is emitted.
include "ci-helpers";

. as $rows
| [$rows[] | select(.signal == "span")] as $spans
| [$rows[] | select(.signal == "log")] as $logs
| if ($spans | length) > 0 and ([$spans[] | select(.service == "petclinic")] | length) > 0
  then
    # PetClinic shape: failed writes via the jdbc/db_operation/
    # db_table helpers, upper edges via span_key.
    {
      library: "ci-helpers",
      failed_writes: [
        $spans[] | select(.service == "petclinic" and .status == "ERROR")
        | jdbc
        | select(db_operation == "UPDATE" and db_table == "pets")
        | {trace_id, span_id, parent_id, duration_ns}
      ],
      parent_edges: [
        $spans[] | select(.name == "OwnerRepository.saveAndFlush"
                          and .service == "petclinic"
                          and .trace_id != null and .parent_id != null) as $r
        | ($spans | INDEX(span_key)) as $by_key
        | $by_key[[$r.trace_id, $r.parent_id] | @json] as $s
        | select($s != null and $s.service == "petclinic"
                 and $s.kind == "SERVER"
                 and $s.attr["http.request.method"] == "POST"
                 and $s.attr["http.route"] == "/owners/{ownerId}/pets/new"
                 and $s.attr["http.response.status_code"] == 200)
        | {trace_id: $r.trace_id,
           repository_span_id: $r.span_id,
           server_span_id: $s.span_id}
      ]
    }
  else
    # OpenObserve shape: error log links and cross-service edges via
    # span_key and error_log.
    ($spans | INDEX(span_key)) as $by_key
    | {
        library: "ci-helpers",
        error_log_links: [
          $logs | to_entries[] | . as $e
          | select($e.value | error_log)
          | select($e.value.trace_id != null and $e.value.span_id != null)
          | ($e.key + 1) as $order
          | $by_key[$e.value | span_key] as $s
          | select($s != null)
          | {trace_id: $e.value.trace_id, span_id: $e.value.span_id,
             row_order: $order, name: $s.name, status: $s.status}
        ],
        # Card 37 (review ISSUE 18b): NULL join keys and both services
        # are guarded explicitly, so this leg agrees with the SQL
        # comparison on every input (raw jq `!=` would match a missing
        # service where SQL's comparison is false).
        cross_service_edges: [
          $spans[] as $c
          | select($c.trace_id != null and $c.parent_id != null)
          | $by_key[[$c.trace_id, $c.parent_id] | @json] as $p
          | select($p != null and $p.service != null and $c.service != null
                   and $p.service != $c.service)
          | {trace_id: $c.trace_id,
             parent_span_id: $p.span_id, child_span_id: $c.span_id,
             from: $p.service, to: $c.service}
        ]
      }
  end
