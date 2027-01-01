# openobserve-outage-oracle.jq - independent fixture oracle for the
# OpenObserve outage excerpt (card 33, doc/17 "Use small independent
# jq predicates over the original files as fixture oracles").
#
# Reads the ORIGINAL ndjson (here:
# /home/vlad/src/dtel/examples/openobserve/outage.ndjson), not the
# sealed import, and emits the values the ported SQL checks must
# reproduce. Self-contained on purpose: no helpers shared with the
# dtel dashboards or with the SQL files.
#
# usage: jq -s -f openobserve-outage-oracle.jq outage.ndjson
#
# row_order is the 1-based position within the signal, as the driver
# assigns it (doc/02); the original file lists logs, then spans, then
# metrics, and dtel write preserves per-signal order (verified byte
# identical). Integer fields stay as their original decimal strings;
# nothing here passes a nanosecond value through floating point.
. as $rows
| [$rows[] | select(.signal == "span")] as $spans
| [$rows[] | select(.signal == "log")] as $logs
| [$rows[] | select(.signal == "metric")] as $metrics
| {
    counts: {
      logs: ($logs | length),
      spans: ($spans | length),
      metrics: ($metrics | length)
    },
    # Error log links: every log with sev_num >= 17 joined to every
    # span sharing both IDs (all matches kept, so log-side and
    # span-side multiplicity both survive), in capture order. Card 37
    # (review ISSUE 18b): NULL join keys are guarded explicitly - a
    # log without IDs can never witness a link.
    error_log_links: [
      $logs | to_entries[] | . as $e
      | select($e.value.sev_num >= 17)
      | select($e.value.trace_id != null and $e.value.span_id != null)
      | ($e.key + 1) as $order
      | $spans[] | select(.trace_id == $e.value.trace_id
                          and .span_id == $e.value.span_id
                          and .span_id != null)
      | {trace_id: $e.value.trace_id, span_id: $e.value.span_id,
         row_order: $order, name, status}
    ],
    # Per-trace facts. error_spans counts every ERROR span; failed_
    # server_ops counts only kind SERVER ones - the outage trace has
    # four of the former and one of the latter, and the card-33 tests
    # pin that distinction.
    per_trace: [
      ($spans | map(.trace_id) | unique)[] as $t
      | {
          trace_id: $t,
          spans: ([$spans[] | select(.trace_id == $t)] | length),
          error_spans: ([$spans[] | select(.trace_id == $t
                                           and .status == "ERROR")] | length),
          failed_server_ops: ([$spans[] | select(.trace_id == $t
                                                 and .status == "ERROR"
                                                 and .kind == "SERVER")] | length),
          error_logs: ([$logs[] | select(.trace_id == $t
                                         and .sev_num >= 17)] | length),
          # Any cross-service parent-child edge (the negative check's
          # shape: same ON, p.service != c.service, no service/kind
          # restrictions). Card 37 (review ISSUE 18b): the join keys
          # and both services are guarded explicitly - a NULL key can
          # never match, and a missing service is excluded on BOTH
          # engines (raw jq `!=` would match null != "svc" while the
          # SQL comparison is false; the guards make the oracle agree
          # with SQL on every input, and the missing-endpoint control
          # pins the difference).
          cross_service_edges: [
            $spans[] | select(.trace_id == $t) as $c
            | select($c.trace_id != null and $c.parent_id != null)
            | $spans[] | select(.trace_id == $t
                                and .span_id == $c.parent_id
                                and .span_id != null)
            | select(.service != null and $c.service != null
                     and .service != $c.service)
            | {parent_span_id: .span_id, child_span_id: $c.span_id,
               from: .service, to: $c.service}
          ],
          # The reporting CLIENT -> audit SERVER edge with the two
          # lookup columns the SQL query projects. Card 37 (review
          # ISSUE 18b): NULL join keys are guarded explicitly.
          reporting_to_audit_edges: [
            $spans[] | select(.trace_id == $t) as $c
            | select($c.trace_id != null and $c.parent_id != null)
            | $spans[] | select(.trace_id == $t
                                and .span_id == $c.parent_id
                                and .span_id != null)
            | select(.service == "dotnet_demo-reporting-service"
                     and .kind == "CLIENT")
            | select($c.service == "dotnet_demo-audit-service"
                     and $c.kind == "SERVER")
            | {trace_id: $t,
               parent_span_id: .span_id,
               child_span_id: $c.span_id,
               instance: $c.res["service.instance.id"],
               correlation: $c.attr["app.correlation_id"]}
          ],
          # Server spans whose status or status code violates the
          # outage expectation (ERROR + 500); empty on the outage
          # trace, non-empty on the healthy one.
          bad_server_status: [
            $spans[] | select(.trace_id == $t and .kind == "SERVER")
            | select(.status == null or .status != "ERROR"
                     or .attr["http.response.status_code"] == null
                     or .attr["http.response.status_code"] != 500)
            | {span_id, status,
               code: .attr["http.response.status_code"]}
          ]
        }
    ],
    # Cumulative series: group the cumulative points the way
    # dashboard.jq's cumulative_series does - STRUCTURALLY by
    # (service, name, instance, dimensions, start_ts), where instance
    # is res["service.instance.id"] and dimensions is the attr object
    # (card 37, review ISSUE 18b). jq compares objects structurally,
    # so reordered attr members or unrelated res changes do NOT split
    # a series, while a changed instance, a reset start_ts or changed
    # dimensions DO. The old key serialized all of res (@json), so a
    # mere key-order change split one dashboard series into two.
    # Independent computation is preserved: no helper is shared with
    # the dashboard. The excerpt carries sum points only (no
    # histograms); the nested histogram count stays in jq per doc/17
    # and needs the full captures.
    cumulative_series: [
      $metrics[] | select(.temporality == "cumulative")
      | {service, name,
         instance: .res["service.instance.id"],
         dimensions: .attr,
         start_ts, chrono: [(.ts | length), .ts], ts, val}
    ]
    | group_by([.service, .name, .instance, .dimensions, .start_ts])
    | map({series: {service: .[0].service, name: .[0].name,
                    instance: .[0].instance,
                    dimensions: .[0].dimensions,
                    start_ts: .[0].start_ts},
           points: length,
           last_ts: (max_by(.chrono) | .ts),
           last_val: (max_by(.chrono) | .val)})
  }
