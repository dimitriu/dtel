# petclinic-selected-oracle.jq - independent full-capture oracle for
# the PetClinic selected run (card 40 wave 1, doc/22-full-capture-port-
# spec.md sections A, B.4 and D.3).
#
# Reads the RAW CAPTURE rows of testdata/full-capture/petclinic-selected
# (the zstd -dc decompression of logs.ndjson.zst, spans.ndjson.zst and
# metrics.ndjson.zst), not the driver and not the sealed import, and
# emits the values the ported SQL checks must reproduce. Self-contained
# on purpose: no helpers shared with the dtel dashboards, the SQL files
# or the driver.
#
# usage:
#   zstd -dc logs.ndjson.zst    > /tmp/x/logs.ndjson
#   zstd -dc spans.ndjson.zst   > /tmp/x/spans.ndjson
#   zstd -dc metrics.ndjson.zst > /tmp/x/metrics.ndjson
#   jq -s -f petclinic-selected-oracle.jq \
#      /tmp/x/logs.ndjson /tmp/x/spans.ndjson /tmp/x/metrics.ndjson
#
# Input discipline: pass ONE decompressed file per signal (any order;
# every raw row carries its "signal" field). row_order is the 1-based
# position within the signal's rows in input order, which is the line
# number in that signal's capture file and the row_order the driver
# assigns (doc/02). A combined per-signal-ordered file (dtel slice
# output) satisfies the same rule.
#
# UseNumber discipline: integer fields stay as their original decimal
# strings (duration_ns is copied verbatim as a string); the only
# numbers computed here are small counts and 1-based row positions,
# which are exact in jq doubles. No nanosecond value passes through
# floating point. attr_int mirrors are numeric comparisons, valid
# because the captured status codes are JSON numbers (verified against
# the raw rows; the driver's attr_int requires a JSON number integer
# token and would reject a string).
#
# NULL discipline (card 37, review ISSUE 18b): join keys are guarded
# explicitly on both sides - null == null must never manufacture a
# match - and the SQL three-valued logic is mirrored arm by arm
# (SQL `status IS NULL OR status != 'ERROR'` is NOT bare jq
# `.status != "ERROR"`, which would be true for null).
. as $rows
| [$rows[] | select(.signal == "span")] as $spanRows
| [$rows[] | select(.signal == "log")] as $logRows
| [$rows[] | select(.signal == "metric")] as $metricRows
| [$logRows | to_entries[] | {row_order: (.key + 1), row: .value}] as $logs
| [$spanRows | to_entries[] | {row_order: (.key + 1), row: .value}] as $spans
| # The /oups SERVER population (spec A.1): service petclinic, kind
  # SERVER, http.request.method present, route /oups - the basis of
  # all three trio checks. Capture order preserved.
  #
  # Review 5 R8: the method filter is jq TRUTHINESS (.attr[...] as a
  # condition), mirroring the upstream dashboard
  # (../dtel/examples/petclinic/dashboard.jq) exactly - NOT != null.
  # On the validated input domain the two engines agree: check.sh
  # --full-capture-petclinic runs the raw-capture gate
  # (oracle/petclinic-method-types.jq) BEFORE any check and rejects a
  # present non-null non-string method as unusable input (exit 2), so
  # every method that reaches this oracle is a JSON string (truthy in
  # jq, non-NULL in SQL - including the literal string "false") or
  # absent/null (excluded by both engines). A JSON boolean false would
  # be falsy here but non-NULL text in SQL; that malformed input never
  # reaches a parity claim - it is stopped at the gate, not pinned as
  # acceptable SQL parity.
  [$spans[].row
   | select(.service == "petclinic" and .kind == "SERVER"
            and .attr["http.request.method"]
            and .attr["http.route"] == "/oups")]
  as $oups
| # The failed pet write (spec B.4): the failed-pet-write.sql
  # predicate, with the controlled fallbacks preferring the newer key
  # names and the presence check on the db system keys or a .jdbc
  # scope (LIKE is case-sensitive in the driver, so endswith mirrors
  # it exactly; a NULL scope is false on both engines).
  [$spanRows[]
   | select(.service == "petclinic" and .status == "ERROR")
   | select(.attr["db.system.name"] != null
            or .attr["db.system"] != null
            or ((.scope // "") | endswith(".jdbc")))
   | select(.attr["db.operation.name"] == "UPDATE"
            or (.attr["db.operation.name"] == null
                and .attr["db.operation"] == "UPDATE"))
   | select(.attr["db.collection.name"] == "pets"
            or (.attr["db.collection.name"] == null
                and .attr["db.sql.table"] == "pets"))
   | {trace_id, span_id, parent_id, duration_ns}]
  as $fw
| # The upper edge (spec B.4): the registration-parent.sql predicate -
  # an OwnerRepository.saveAndFlush span (r) whose parent (same trace)
  # is the POST server span with status 200. NULL join keys guarded on
  # both sides; both service predicates present (card 37 ISSUE 18b).
  [$spans[].row
   | select(.name == "OwnerRepository.saveAndFlush"
            and .service == "petclinic"
            and .trace_id != null and .parent_id != null) as $r
   | $spans[].row
   | select(.trace_id == $r.trace_id
            and .span_id == $r.parent_id
            and .span_id != null
            and .service == "petclinic")
   | select(.kind == "SERVER"
            and .attr["http.request.method"] == "POST"
            and .attr["http.route"] == "/owners/{ownerId}/pets/new"
            and .attr["http.response.status_code"] == 200)
   | {trace_id: $r.trace_id,
      repository_span_id: $r.span_id,
      server_span_id: .span_id}]
  as $pe
| {
    counts: {
      logs: ($logRows | length),
      spans: ($spanRows | length),
      metrics: ($metricRows | length)
    },
    # A.1: the /oups SERVER population itself, capture order.
    oups_server_spans: [$oups[]
      | {trace_id, span_id, status,
         http_status: .attr["http.response.status_code"],
         method: .attr["http.request.method"],
         duration_ns}],
    oups_count: ($oups | length),
    # A.2 too-few-crashes.sql: a global aggregate emits ONE row iff
    # the HAVING predicate holds, else ZERO rows (never use --nonempty
    # on this shape). The expected row set on this run is empty
    # (count 2 fails HAVING COUNT(*) < 2).
    too_few_crashes_rows: (
      if ($oups | length) < 2
      then [{count: ($oups | length)}]
      else []
      end),
    # A.3 wrong-crash-status.sql: the violating /oups SERVER rows.
    # The SQL arms are mirrored explicitly: `status IS NULL OR
    # status != 'ERROR'` and the two attr_int arms (a NULL comparison
    # is never true in SQL, so the null arms are spelled out).
    wrong_crash_status_rows: [$oups[]
      | select(.status == null or .status != "ERROR"
               or .attr["http.response.status_code"] == null
               or .attr["http.response.status_code"] != 500)
      | {trace_id, span_id, status,
         code: .attr["http.response.status_code"]}],
    # A.4 linked-crash-log.sql: the spans-logs JOIN on
    # trace_id+span_id, /oups SERVER spans outer in capture order,
    # matching logs inner in capture order (the driver's join
    # iteration order), logs side filtered to service petclinic and
    # sev_num >= 17. NULL join keys guarded on both sides.
    linked_crash_log_rows: [
      $oups[] as $s
      | select($s.trace_id != null and $s.span_id != null)
      | $logs[]
      | select(.row.trace_id != null and .row.span_id != null
               and .row.trace_id == $s.trace_id
               and .row.span_id == $s.span_id)
      | select(.row.service == "petclinic")
      | select(.row.sev_num != null and .row.sev_num >= 17)
      | {trace_id: $s.trace_id, span_id: $s.span_id,
         row_order: .row_order}
    ],
    # B.4: the failed write and the upper edge.
    failed_writes: $fw,
    parent_edges: $pe,
    # B.4 two-hop: a shared (trace_id, repository span_id) between the
    # failed write's parent and the upper edge's repository span.
    # NULL compared keys guarded on both sides.
    two_hop: (
      [$fw[] | {trace_id, repo: .parent_id}] as $w
      | [$pe[] | {trace_id, repo: .repository_span_id}] as $p
      | any($w[]; . as $x |
          ($x.trace_id != null and $x.repo != null) and
          any($p[]; . as $y |
            ($y.trace_id != null and $y.repo != null) and
            ($y.trace_id == $x.trace_id and $y.repo == $x.repo)))
    ),
    # D.3 petclinic instance presence diagnostic: spans carrying
    # res.service.instance.id, and the distinct values.
    instance_presence_count: (
      [$spanRows[] | select(.res["service.instance.id"] != null)] | length),
    instance_values: (
      [$spanRows[] | .res["service.instance.id"] // empty] | unique)
  }
