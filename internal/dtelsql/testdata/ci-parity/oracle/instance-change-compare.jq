# instance-change-compare.jq - the OpenObserve full-capture
# instance-change comparison (doc/22-full-capture-port-spec.md section
# D.2(b); review-codex-5.txt R5 portable supplied-run contract).
#
# Input: the instance-change-unbound.sql query output, slurped as
# $rows ([0] is the metadata header, [1:] the data rows), plus the
# four phase bindings as --arg htrace/hcorr/rtrace/rcorr. check.sh
# fc_instance_change invokes this file with -f and -L <oracle dir>,
# the same pattern as two-hop.jq, so the exact production predicate is
# also unit-testable outside the harness.
#
# Review 5 R5 (supplied runs are portable under the upstream
# existential/scoped predicates): the unbound query returns every
# reporting CLIENT -> audit SERVER edge in the run, including edges on
# traces unrelated to the requested phases. The comparison therefore
# FILTERS the data rows to the healthy and recovery request traces
# FIRST - by raw equality against the already-validated phase trace
# IDs - and only then validates the compared cells and counts
# candidate edges. Unrelated edges never reach scoped cell validation,
# candidate counting or the comparison-failure diagnostics: a valid
# fresh variation with extra unrelated edges is not rejected, and
# unrelated rows cannot mask a real mismatch on the requested phases.
# The separate run_query_diag row count in check.sh is an UNSCOPED
# global query observation and intentionally still counts those edges.
#
# Exactly one unambiguous candidate edge is required per requested
# phase. Zero candidates, multiple candidates within one requested
# phase, equal audit instance values, or a correlation mismatch are
# comparison failures: the reasons plus the bounded validated compared
# cells and literal boolean false are printed, and jq -e turns that
# into exit 1. check.sh accepts exit 1 as a mismatch ONLY with nonempty
# reason output and a final line exactly false; missing output, a bare
# false without a reason, quoted "false" or other malformed output is
# ERROR and final exit 2. A malformed compared cell on a REQUESTED
# trace is a validation error (error() -> jq exit 5 -> check.sh exit 2).
# The 5-cell row shape is the query-output contract that check.sh
# validate_query_output already enforces before this
# program runs; it is re-checked here for every row as defense in
# depth, before the trace filter.
#
# The compared cells are read at the POSITIONAL projection indexes
# fixed by instance-change-unbound.sql ([trace_id, parent span_id,
# child span_id, service.instance.id, correlation_id]) and NEVER
# resolved through the metadata header (doc/18 ISSUE 46: the
# projection carries duplicate span_id labels, so header-based
# name/position resolution is ambiguous). Every compared cell is
# validated inside jq BEFORE comparison or rendering (review 3 R5;
# error messages name only the field and the expected shape, never
# the value).
#
# Exit contract: exit 0 prints the literal true; a failed comparison
# prints the reasons, the compared edges (bounded validated compared
# cells) and false (jq -e -> exit 1); a validation failure is error()
# -> exit 5.

include "ci-helpers";

def cell($what):
  if type != "string" then
    error("\($what) is not a string (expected a nonempty string of at most 128 characters with no control characters)")
  elif (length == 0) or (length > 128) or has_control_chars then
    error("malformed \($what) (expected a nonempty string of at most 128 characters with no control characters)")
  else . end;

$rows[1:] as $data
| ($htrace | strict_id(32; "healthy trace_id")) as $ht
| ($rtrace | strict_id(32; "recovery trace_id")) as $rt
| ($hcorr | strict_correlation_id) as $hc
| ($rcorr | strict_correlation_id) as $rc
| [ $data[]
    | if (type == "array" and length == 5) then .
      else error("malformed edge row (expected a 5-cell array: the projection fixed by instance-change-unbound.sql)")
      end
    | .[0] as $t
    | select($t == $ht or $t == $rt)
    | ($t | strict_id(32; "trace_id")) as $tv
    | (.[1] | strict_id(16; "parent span_id")) as $p
    | (.[2] | strict_id(16; "child span_id")) as $c
    | (.[3] | cell("service.instance.id")) as $i
    | (.[4] | cell("app.correlation_id")) as $k
    | {trace: $tv, parent: $p, child: $c, instance: $i, correlation: $k}
  ] as $edges
| ($edges | map(select(.trace == $ht))) as $h
| ($edges | map(select(.trace == $rt))) as $r
| (if ($h | length) == 0 then
     ["no reporting->audit candidate edge on the healthy phase trace (expected exactly one candidate edge per requested phase)"]
   elif ($r | length) == 0 then
     ["no reporting->audit candidate edge on the recovery phase trace (expected exactly one candidate edge per requested phase)"]
   elif ($h | length) > 1 then
     ["multiple candidate reporting->audit edges on the healthy phase trace (\($h | length)); the phase edge is ambiguous"]
   elif ($r | length) > 1 then
     ["multiple candidate reporting->audit edges on the recovery phase trace (\($r | length)); the phase edge is ambiguous"]
   elif $h[0].instance == $r[0].instance then
     ["the two audit instance values are equal (no instance change)"]
   elif $h[0].correlation != $hc then
     ["the healthy edge correlation does not match its requests.ndjson correlation_id"]
   elif $r[0].correlation != $rc then
     ["the recovery edge correlation does not match its requests.ndjson correlation_id"]
   else [] end) as $fails
| if ($fails | length) > 0 then
     ($fails[],
      "compared edges (bounded validated compared cells):",
      ($edges[] | "  trace=\(.trace) parent=\(.parent) child=\(.child) instance=\(.instance) correlation=\(.correlation)"),
      false)
   else
     true
   end
