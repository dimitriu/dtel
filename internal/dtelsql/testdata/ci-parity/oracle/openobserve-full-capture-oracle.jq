# openobserve-full-capture-oracle.jq - independent full-capture oracle
# for the OpenObserve runs (card 40 wave 1, doc/22-full-capture-port-
# spec.md sections B.3, D.1, D.2, D.3).
#
# Reads the RAW CAPTURE rows of one run under
# testdata/full-capture/ (the zstd -dc decompression of
# logs.ndjson.zst, spans.ndjson.zst, metrics.ndjson.zst - whatever
# exists; the unsampled run has no span file at all) plus the run's
# requests.ndjson phase bindings, and emits the values the ported SQL
# checks must reproduce. Self-contained on purpose: no helpers shared
# with the dtel dashboards, verify.jq, the SQL files or the driver.
#
# usage (from the run directory):
#   zstd -dc logs.ndjson.zst    > /tmp/x/logs.ndjson
#   zstd -dc spans.ndjson.zst   > /tmp/x/spans.ndjson   # if it exists
#   zstd -dc metrics.ndjson.zst > /tmp/x/metrics.ndjson
#   jq -s -f openobserve-full-capture-oracle.jq \
#      --slurpfile req requests.ndjson \
#      /tmp/x/logs.ndjson /tmp/x/spans.ndjson /tmp/x/metrics.ndjson
#
# --slurpfile req is REQUIRED: the phase bindings (trace id, request
# span id, correlation id) come from requests.ndjson, the side file
# the SQL tables do not contain (spec "Verified run inventory" and
# D.2). Input discipline for the main files: ONE decompressed file per
# signal, any order (every raw row carries its "signal" field).
# row_order is the 1-based position within the signal's rows in input
# order = the line number in that signal's capture file = the row_order
# the driver assigns (doc/02).
#
# UseNumber discipline: integer fields stay as their original decimal
# strings; the only numbers computed here are small counts, 1-based row
# positions and severity comparisons, all exact in jq doubles. No
# nanosecond value passes through floating point. attr_int mirrors are
# numeric comparisons, valid because the captured status codes are JSON
# numbers (verified against the raw rows; the driver's attr_int
# requires a JSON number integer token and would reject a string).
#
# NULL discipline (card 37, review ISSUE 18b): join keys are guarded
# explicitly on both sides - null == null must never manufacture a
# match - both services are guarded where SQL `!=` would differ from
# bare jq, and the SQL three-valued logic is mirrored arm by arm
# (SQL `status IS NULL OR status != 'ERROR'` is NOT bare jq
# `.status != "ERROR"`, which would be true for null).
. as $rows
| [$rows[] | select(.signal == "span")] as $spanRows
| [$rows[] | select(.signal == "log")] as $logRows
| [$rows[] | select(.signal == "metric")] as $metricRows
| [$logRows | to_entries[] | {row_order: (.key + 1), row: .value}] as $logs
| [$spanRows | to_entries[] | {row_order: (.key + 1), row: .value}] as $spans
| # The phase bindings from requests.ndjson (file order). These are
  # the ? placeholder values the harness binds (--text), never
  # inferred from timestamp order.
  [$req[] | select(.trace_id != null)
   | {phase, trace_id, span_id, correlation_id, status}]
  as $bindings
| # Every parent->child span edge, child (c, the left table of the
  # SQL JOIN) outer in capture order, parent (p) inner in capture
  # order - the driver's join iteration order. NULL join keys guarded
  # on both sides. Carries both services and kinds so the per-phase
  # shapes below apply their predicates without re-joining.
  [$spans[].row as $c
   | select($c.trace_id != null and $c.parent_id != null)
   | $spans[].row as $p
   | select($p.trace_id == $c.trace_id
            and $p.span_id == $c.parent_id
            and $p.span_id != null)
   | {trace_id: $p.trace_id,
      parent_span_id: $p.span_id, child_span_id: $c.span_id,
      parent_service: $p.service, child_service: $c.service,
      parent_kind: $p.kind, child_kind: $c.kind,
      child_name: $c.name, child_status: $c.status,
      child_instance: $c.res["service.instance.id"],
      child_correlation: $c.attr["app.correlation_id"]}]
  as $edges
| # The reporting CLIENT -> audit SERVER edges (the
  # reporting-to-audit.sql population), unbound, child outer capture
  # order (spec D.1 / D.2(b)).
  [$edges[]
   | select(.parent_service == "dotnet_demo-reporting-service"
            and .parent_kind == "CLIENT"
            and .child_service == "dotnet_demo-audit-service"
            and .child_kind == "SERVER")
   | {trace_id, parent_span_id, child_span_id,
      instance: .child_instance, correlation: .child_correlation}]
  as $r2a
| {
    counts: {
      logs: ($logRows | length),
      spans: ($spanRows | length),
      metrics: ($metricRows | length)
    },
    # The requests.ndjson phase bindings (the ? bind values).
    request_phases: $bindings,
    # D.1 / D.3: every span carrying app.correlation_id, capture
    # order, with the correlation value (the correlation-presence.sql
    # rows are the {span_id, correlation} projection of this list).
    correlation_spans: [$spanRows[]
      | select(.attr["app.correlation_id"] != null)
      | {span_id, name, service, trace_id,
         correlation: .attr["app.correlation_id"]}],
    correlation_presence_count: (
      [$spanRows[] | select(.attr["app.correlation_id"] != null)] | length),
    # D.1 / D.3: service.instance.id presence in res and the distinct
    # values.
    instance_presence_count: (
      [$spanRows[] | select(.res["service.instance.id"] != null)] | length),
    instance_values: (
      [$spanRows[] | .res["service.instance.id"] // empty] | unique),
    # B.3 diagnostic: error-log-links.sql - every log with
    # sev_num >= 17 joined to every span sharing both IDs (all
    # matches kept), log outer in capture order (= row_order order,
    # which is the query's ORDER BY l.row_order). NULL join keys and
    # sev_num guarded.
    error_log_links: [
      $logs[]
      | select(.row.sev_num != null and .row.sev_num >= 17)
      | select(.row.trace_id != null and .row.span_id != null)
      | . as $l
      | $spans[].row
      | select(.trace_id == $l.row.trace_id
               and .span_id == $l.row.span_id
               and .span_id != null)
      | {trace_id: $l.row.trace_id, span_id: $l.row.span_id,
         row_order: $l.row_order, name, status}
    ],
    # D.1 / D.2(b): the unbound reporting-to-audit edge list (the
    # instance-change-unbound.sql rows are exactly this list).
    reporting_to_audit_edges: $r2a,
    # Per-phase final check shapes, all binds applied from
    # requests.ndjson (spec B.3 for the outage phase, D.1/D.2 for the
    # healthy and recovery phases). The test looks a phase up by name
    # and compares the projections; every semantic predicate lives
    # here in jq, the test applies only the bind equalities.
    phases: [$bindings[] as $b | {
      phase: $b.phase,
      trace_id: $b.trace_id,
      span_id: $b.span_id,
      correlation_id: $b.correlation_id,
      # phase-logs-evidence.sql population on this trace (projects
      # trace_id, span_id, row_order; sev_num kept for documentation).
      phase_logs: [$logs[]
        | select(.row.trace_id == $b.trace_id)
        | {span_id: .row.span_id, row_order: .row_order,
           sev_num: .row.sev_num}],
      # outage-server-witness.sql with BOTH binds applied (trace and
      # the request span id from requests.ndjson), kind SERVER and
      # service reporting.
      server_witness_rows: [$spanRows[]
        | select(.trace_id == $b.trace_id
                 and .span_id == $b.span_id
                 and .kind == "SERVER"
                 and .service == "dotnet_demo-reporting-service")
        | {span_id, status,
           code: .attr["http.response.status_code"]}],
      # outage-buildreport-witness.sql on this trace.
      buildreport_error_rows: [$spanRows[]
        | select(.trace_id == $b.trace_id
                 and .name == "BuildReport" and .status == "ERROR")
        | {span_id, name, status}],
      # outage-audit-link-witness.sql on this trace: sev_num >= 17
      # logs joined to the call audit-service ERROR span, log outer
      # capture order. NULL keys and sev_num guarded.
      audit_link_witness_rows: [
        $logs[]
        | select(.row.trace_id == $b.trace_id
                 and .row.sev_num != null and .row.sev_num >= 17
                 and .row.span_id != null)
        | . as $l
        | $spans[].row
        | select(.trace_id == $l.row.trace_id
                 and .span_id == $l.row.span_id
                 and .span_id != null)
        | select(.name == "call audit-service" and .status == "ERROR")
        | {span_id: $l.row.span_id, row_order: $l.row_order}
      ],
      # cross-service-edge.sql bound to this trace: same ON, no
      # service/kind restrictions, p.service != c.service. Both
      # services guarded non-null (SQL `!=` is never true with NULL,
      # bare jq `!=` would be). Child outer capture order.
      cross_service_edges: [$edges[]
        | select(.trace_id == $b.trace_id)
        | select(.parent_service != null and .child_service != null
                 and .parent_service != .child_service)
        | {parent_span_id, child_span_id,
           from: .parent_service, to: .child_service}],
      # outage-server-status.sql bound to this trace: SERVER spans
      # violating ERROR + code 500, the SQL arms mirrored explicitly
      # (a NULL comparison is never true in SQL).
      bad_server_status_rows: [$spanRows[]
        | select(.trace_id == $b.trace_id and .kind == "SERVER")
        | select(.status == null or .status != "ERROR"
                 or .attr["http.response.status_code"] == null
                 or .attr["http.response.status_code"] != 500)
        | {span_id, status,
           code: .attr["http.response.status_code"]}],
      # reporting-to-audit.sql bound to this trace (trace bind only).
      reporting_to_audit_rows: [$r2a[]
        | select(.trace_id == $b.trace_id)
        | {parent_span_id, child_span_id, instance, correlation}],
      # correlation-match.sql with BOTH binds applied (trace and the
      # phase correlation_id from requests.ndjson).
      correlation_match_rows: [$r2a[]
        | select(.trace_id == $b.trace_id
                 and .correlation == $b.correlation_id)
        | {parent_span_id, child_span_id, instance, correlation}]
    }]
  }
