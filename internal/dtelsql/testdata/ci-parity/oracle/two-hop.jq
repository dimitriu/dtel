# two-hop.jq - the PetClinic two-hop harness (card 33, doc/17 "Prove
# the relationship without a trace-wide join"), asserting the metadata
# line shape of both query outputs, printing the compared join keys of
# BOTH result sets when no shared key exists (doc/18 ISSUE 16e, final
# iteration), and - card 37, second-review wave D, review ISSUE 18a -
# VALIDATING its inputs before comparing: unique expected labels,
# exact types, row widths and well-formed compared IDs - tightened by
# review 3 R5 to string, exact length, lowercase hex and NONZERO, with
# errors that name only the file role, row, field and expected shape
# (never the value itself).
#
# usage:
#   dtel-sql query -f sql/petclinic/failed-pet-write.sql  "$pc" > writes.jsonl
#   dtel-sql query -f sql/petclinic/registration-parent.sql "$pc" > parents.jsonl
#   jq -en -L <absolute oracle dir> --slurpfile writes writes.jsonl \
#           --slurpfile parents parents.jsonl -f two-hop.jq
# (-L is REQUIRED: this file includes ci-helpers.jq for the single
# strict_id definition - ISSUE 32 - and jq 1.8.2 resolves include
# only via -L or the caller CWD; JQ_LIBRARY_PATH is not honored.)
#
# Exit status: 0 = a shared (trace_id, repository span_id) exists
# between the two result sets (stdout is exactly `true`); 1 = no
# shared key (the relationship is broken; stdout is one JSON object
# listing the compared keys of both result sets - the failed write's
# (trace_id, parent_id) and the upper edge's (trace_id, repository
# span_id), in row order, NULL keys shown as null - followed by the
# line `false`, which is what -e turns into exit 1); 5 = harness error
# (metadata shape mismatch, duplicate labels, wrong row width, or a
# malformed compared ID). Each file's first line is the doc/15
# metadata line; rows follow as arrays. Compared IDs are validated
# BEFORE any comparison or rendering; error messages name only the
# file role, row, field and expected shape - never the value itself
# (review 3 R5).
#
# Card 37 / ISSUE 18a: the gate query registration-parent.sql projects
# just r.trace_id and r.span_id, so the parents metadata line is
# ["trace_id","span_id"] with UNIQUE labels. The old three-column
# shape reported two labels both named "span_id" with the same type;
# a swapped r/s projection was invisible in the metadata and could
# produce a false true (a direct-to-server write matching the swapped
# column). Duplicate labels are now refused outright, and the
# three-ID diagnostic query (registration-parent-three-id.sql) is
# rejected by this harness - run it with `dtel-sql query` instead.
#
# Compared-ID validation (review 3 R5, ISSUE 28; tightened by review
# 4 R2, ISSUE 38): every non-NULL compared cell must be a well-formed
# ID string (trace_id: 32 lowercase hex; span_id / parent_id: 16
# lowercase hex) and NONZERO - the all-zero ID is malformed evidence,
# never a witness, and ANY nonhex character anywhere is rejected,
# including a trailing newline that jq's $ anchor used to hide (the
# string "123456789012345\n" - 15 hex digits plus a JSON newline
# escape, length 16 - passed the old ^[0-9a-f]+$ test and could
# witness this gate). A non-string, empty, wrong-length, non-hex or
# all-zero cell means the query output is not the shape this harness
# expects (wrong query, wrong fixture) - unusable input, harness
# error. A NULL compared cell is NOT an error: it simply cannot
# witness anything (a missing parent cannot be a witness), is listed
# as null in the failure output, and never matches - preserving the
# ISSUE 16e compared-keys behavior.
#
# Error messages emit ONLY the file role, the row, the field and the
# expected shape - never the value itself, so malformed evidence
# stays private (the harness additionally byte-bounds the forwarded
# line). Rows are numbered from 1 after the metadata line.
#
# The compared-ID validator is the ONE canonical strict_id definition
# in ci-helpers.jq (ISSUE 32 unification; review 4 R2 / ISSUE 38
# tightened it): this file carries NO definition of its own and
# reaches the validator through include "ci-helpers". Every
# invocation of this file - check.sh and every Go test - must
# therefore pass -L with the ABSOLUTE oracle directory (jq 1.8.2
# resolves include only via -L or the caller CWD; JQ_LIBRARY_PATH is
# not honored). TestReview4R2SingleStrictIDConformity pins the single
# definition, the include and the -L requirement.
include "ci-helpers";

def meta($m; $cols; $types; $role):
  if ($m | type) == "object"
     and ($m.columns == $cols) and ($m.types == $types)
  then true
  else error("\($role) metadata line shape mismatch (expected columns \($cols | tostring), types \($types | tostring))") end;

# Unique labels: the expected column list must not contain a duplicate
# (the old parents shape ["trace_id","span_id","span_id"] is refused).
def unique_labels($cols; $what):
  if ($cols | unique | length) == ($cols | length)
  then true
  else error("\($what): duplicate column labels \($cols | tostring) (ambiguous positional comparison)") end;

# Row width: every row array must have exactly as many cells as the
# metadata line declares columns. The error names the role and row
# only - never the row's contents.
def check_width($rows; $n; $role):
  all($rows | to_entries[];
    . as $e
    | if ($e.value | type) != "array" then
        error("\($role) row \($e.key + 1): row width mismatch (expected \($n) cells per row, got a non-array line)")
      elif ($e.value | length) != $n then
        error("\($role) row \($e.key + 1): row width mismatch (expected \($n) cells per row)")
      else true
      end);

# Compared-cell validation: null is allowed (a non-witness, listed as
# null); anything else must pass the shared strict validator. $what
# carries the file role, row and field so the error names them.
def check_cell($len; $what):
  if . == null then true
  else strict_id($len; $what) | true
  end;

def check_cells($rows; $idx; $len; $role; $field):
  all($rows | to_entries[];
    . as $e
    | ($e.value[$idx] | check_cell($len; "compared ID at \($role) row \($e.key + 1) \($field)")));

# The compared join keys of one result set, in row order. Rows with
# a NULL key can never match (the predicate's null guards); they are
# listed with null so a failure shows them too.
def write_keys:  [.[] | {trace_id: .[0], parent_id: .[2]}];
def parent_keys: [.[] | {trace_id: .[0], repository_span_id: .[1]}];

meta($writes[0];
     ["trace_id", "span_id", "parent_id", "duration_ns"];
     ["TEXT", "TEXT", "TEXT", "BIGINT"];
     "writes")
| unique_labels(["trace_id", "span_id", "parent_id", "duration_ns"]; "writes metadata")
| meta($parents[0];
     ["trace_id", "span_id"];
     ["TEXT", "TEXT"];
     "parents")
| unique_labels(["trace_id", "span_id"]; "parents metadata")
| check_width($writes[1:]; 4; "writes")
| check_width($parents[1:]; 2; "parents")
| check_cells($writes[1:]; 0; 32; "writes"; "trace_id")
| check_cells($writes[1:]; 2; 16; "writes"; "parent_id")
| check_cells($parents[1:]; 0; 32; "parents"; "trace_id")
| check_cells($parents[1:]; 1; 16; "parents"; "span_id")
| (any($writes[1:][]; . as $w |
       $w[0] != null and $w[2] != null and
       any($parents[1:][]; .[0] == $w[0] and .[1] == $w[2]))) as $shared
| if $shared
  then true
  else {error: "no shared (trace_id, repository span_id) between the two result sets",
        writes_keys: ($writes[1:] | write_keys),
        parents_keys: ($parents[1:] | parent_keys)},
       false
  end
