# petclinic-registration-oracle.jq - independent fixture oracle for
# the PetClinic registration excerpt (card 33, doc/17 "Use small
# independent jq predicates over the original files as fixture
# oracles").
#
# Reads the ORIGINAL ndjson (here:
# /home/vlad/src/dtel/examples/petclinic/registration.ndjson), not the
# sealed import, and emits the values the ported SQL checks must
# reproduce. Self-contained on purpose: no helpers shared with the
# dtel dashboards or with the SQL files.
#
# usage: jq -s -f petclinic-registration-oracle.jq registration.ndjson
#
# Integer fields stay as their original decimal strings; nothing here
# passes a nanosecond value through floating point.
. as $rows
| [$rows[] | select(.signal == "span")] as $spans
| # The failed pet write: an ERROR span of service petclinic that is
  # a database span (any db system key or a .jdbc scope) whose
  # operation resolves to UPDATE and whose table resolves to pets,
  # preferring the newer key names when both are present (the same
  # preference as examples/petclinic/dashboard.jq).
  [
    $spans[]
    | select(.service == "petclinic" and .status == "ERROR")
    | select(.attr["db.system.name"] != null
             or .attr["db.system"] != null
             or ((.scope // "") | endswith(".jdbc")))
    | (.attr["db.operation.name"] // .attr["db.operation"]) as $op
    | (.attr["db.collection.name"] // .attr["db.sql.table"]) as $tbl
    | select($op == "UPDATE" and $tbl == "pets")
    | {trace_id, span_id, parent_id, duration_ns}
  ] as $fw
| # The upper edge: an OwnerRepository.saveAndFlush span whose
  # parent (same trace) is the POST server span with status 200.
  # Card 37 (review ISSUE 18b): the two service predicates of
  # registration-parent.sql (r.service and s.service = 'petclinic')
  # are present here too - the old oracle omitted them, so changing
  # one service while preserving IDs would have left the oracle
  # deriving an edge the SQL gate no longer finds. NULL join keys are
  # guarded explicitly: a span without a parent link can never be an
  # upper edge, and null == null must never manufacture a match.
  [
    $spans[] | select(.name == "OwnerRepository.saveAndFlush"
                      and .service == "petclinic"
                      and .trace_id != null and .parent_id != null) as $r
    | $spans[] | select(.trace_id == $r.trace_id
                        and .span_id == $r.parent_id
                        and .span_id != null
                        and .service == "petclinic")
    | select(.kind == "SERVER"
             and .attr["http.request.method"] == "POST"
             and .attr["http.route"] == "/owners/{ownerId}/pets/new"
             and .attr["http.response.status_code"] == 200)
    | {trace_id: $r.trace_id,
       repository_span_id: $r.span_id,
       server_span_id: .span_id}
  ] as $pe
| {
    counts: {
      logs: ([$rows[] | select(.signal == "log")] | length),
      spans: ($spans | length),
      metrics: ([$rows[] | select(.signal == "metric")] | length)
    },
    # Every SERVER route in the excerpt. The proposal states the
    # registration excerpt contains no /oups traffic and cannot stand
    # in for the /oups gate; this list proves it from the data.
    server_routes: ([$spans[] | select(.kind == "SERVER")
                     | .attr["http.route"] // "(none)"] | unique),
    failed_writes: $fw,
    parent_edges: $pe,
    # The two-hop relationship, existential over BOTH result sets:
    # a shared (trace_id, repository span_id) between the failed
    # write's parent and the upper edge's repository span. Two
    # separate nonempty checks could pass on unrelated requests; this
    # cannot. Card 37 (review ISSUE 18b): NULL compared keys are
    # guarded explicitly on both sides - null == null must never
    # manufacture a shared key (a missing parent cannot be a witness).
    two_hop: (
      [$fw[] | {trace_id, repo: .parent_id}] as $w
      | [$pe[] | {trace_id, repo: .repository_span_id}] as $p
      | any($w[]; . as $x |
          ($x.trace_id != null and $x.repo != null) and
          any($p[]; . as $y |
            ($y.trace_id != null and $y.repo != null) and
            ($y.trace_id == $x.trace_id and $y.repo == $x.repo)))
    )
  }
