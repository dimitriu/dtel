#!/usr/bin/env bash
# check.sh - single entry point for the CI parity checks (card 37,
# second-review wave D, review-codex-2.txt ISSUE 17).
#
# A clean checkout with the dtel-sql binary and jq supports:
#
#   DTEL_SQL=./bin/dtel-sql testdata/ci-parity/check.sh
#
# All shipped inputs (SQL files, oracles, case file, default sealed
# fixtures) are resolved RELATIVE TO THIS SCRIPT, so the script works
# from any working directory. DTEL_SQL itself is used as given
# (relative to the caller's cwd, as in the invocation above).
#
# What it runs (fixture mode, the default):
#   PetClinic  (sealed-petclinic-registration):
#     - assert failed-pet-write.sql      --nonempty (expect 1 row)
#     - assert registration-parent.sql   --nonempty (expect 1 row)
#     - query both, then oracle/two-hop.jq over the two private
#       outputs (each query's exit status checked FIRST; a partial
#       output is never evidence)
#   OpenObserve (sealed-openobserve-outage), bound to the case-file
#   phase IDs:
#     - phase evidence: logs exist for the outage trace
#       (phase-logs-evidence.sql) - a missing phase is unusable input
#       (exit 2), not a mismatch
#     - R3 positive witnesses, bound to the SAME phase as the
#       negatives: outage-server-witness.sql (trace + recorded request
#       span ID), outage-buildreport-witness.sql,
#       outage-audit-link-witness.sql (the scoped companion of the
#       unscoped error-log-links.sql)
#     - the negatives: cross-service-edge.sql, outage-server-status.sql,
#       reporting-to-audit.sql --empty on the outage trace
#     - positive controls on the healthy trace (the same queries must
#       see rows there, so the outage emptiness is meaningful)
#     - error-log-links.sql as the all-links DIAGNOSTIC (row count
#       printed; its scoped R3 companion is the audit-link witness)
#
# Live mode: --live DIR --phase NAME derives the phase's trace ID (and
# request span ID) from DIR/requests.ndjson via ci-helpers.jq
# phase_binding - exactly one matching request, checked jq exit status,
# both IDs validated inside jq before rendering (string, exact length,
# lowercase hex, nonzero) - and runs the OpenObserve phase checks bound
# to it. A live run NEVER defaults to the fixture IDs, and the fixture
# mode is the default ONLY when neither --live nor --phase was
# supplied (review 3 R1: an empty or lone live option is a usage
# error, never a silent fixture run).
#
# Live mode is a SAMPLED OpenObserve outage excerpt check: --phase
# selects one request, it does not switch expectation sets. The opt-in
# full-capture mode below owns the healthy, recovery and unsampled
# expectation sets; marker binding and independent HTTP outcome
# verification remain in the full jq workflow (review 3 disposition 3;
# review 4: --phase never selects a new expectation set).
#
# Full-capture mode (card 40 wave 2, doc/22-full-capture-port-spec.md
# section B.2): --full-capture DIR --mode incident|baseline|unsampled
# runs the OpenObserve mode matrix against a REAL full-capture run.
# All phase bindings are derived from DIR/requests.ndjson with the
# ci-helpers.jq phase_bindings_all helper - exactly one matching
# request per phase name, strict_id validation inside jq before any
# rendering, never inferred from timestamp order, never defaulted from
# the case file (which is never read in this mode). The EXPECTATION
# SET is selected by --mode (probes B-2/B-3/B-4 prove live mode cannot
# express this): baseline expects the ordered [healthy] phase array;
# incident and unsampled expect ordered [healthy, outage, recovery].
# The actual array is compared directly, and trace IDs must be distinct
# across phases. An unexpected, reordered or reused binding is unusable
# input (exit 2), not a mismatch.
# --mode unsampled uses the spec section C shapes (--require logs,
# NEVER --require spans: the unsampled run has no span signal at all,
# and requiring it is unusable evidence, exit 2 - spec C-1, pinned as
# a negative control in the Port40 harness tests, never in this
# passing path). --full-capture is an OpenObserve-section override
# like --oo-run: the PetClinic section is unaffected (default fixture,
# or --pc-run / --full-capture-petclinic). --full-capture-petclinic
# DIR is the PetClinic full-capture entry (spec B.2.5): the PetClinic
# section runs against DIR like --pc-run PLUS the three UNBOUND /oups
# trio checks (route scans, no binds; marker-based phase binding is
# NOT spec'd - the verified data gap binds zero signal rows). The
# default invocation (no args) and --live are unchanged.
#
# Review 5 R8 (raw-capture method type gate): before ANY check runs,
# --full-capture-petclinic streams the raw span capture (zstd -dc
# spans.ndjson.zst) through oracle/petclinic-method-types.jq and
# requires the literal true verdict with BOTH pipeline statuses
# checked. For petclinic SERVER spans on route /oups a present
# non-null http.request.method must be a JSON string - the domain
# where the trio SQL (IS NOT NULL) and the upstream jq truthiness
# filter agree. A boolean, number, array or object method is unusable
# input: exit 2 before any check, bounded generic diagnostic, no raw
# value echo. Missing/null stays absent (excluded by both engines);
# the literal string "false" is valid and included by both. Other
# routes and every mode without the trio (default, --live, --list,
# --pc-run) are unaffected and never invoke zstd.
#
# Outcome mapping: every check prints a named result with its row
# count; independent checks keep running for diagnostics. Final status:
#   0  all checks passed
#   1  at least one mismatch (a well-formed request lacking its
#      expected witness/edge, or a broken relationship)
#   2  any usage, evidence, query or harness failure takes precedence
#      (including jq exit 5 - metadata/validation error - mapped to 2
#      with the original reason)
#
# Evidence discipline: query outputs stay in a private temporary
# directory (cleanup trap); only named results, row counts and bounded
# validated key lists (IDs and compared cells) are printed - never
# unvalidated row bodies. Every printed ID and compared cell is
# validated inside jq (string, exact length, lowercase hex, nonzero
# for IDs) BEFORE it is rendered or compared, malformed values are
# never echoed, and every forwarded diagnostic line is byte-bounded
# (review 3 R5).
#
# Run-directory selection (review 4 R1, doc-18 ISSUE 37; review 5 R1
# byte-preserving handoff): every selected run directory -- --live
# DIR, --pc-run, --oo-run and the fixture defaults -- is resolved
# PHYSICALLY (cd -P / pwd -P in a subshell, failure checked) BEFORE
# any request lookup or command invocation, and the resolved path is
# passed to every later lookup and command. filepath.Join/Clean/Abs
# in the SQL CLI remove "name/.." lexically before symlink resolution
# while the shell follows the link first, so without this resolution
# one operand could make the harness read requests.ndjson from one
# capture while the CLI validated another. An unresolvable directory
# is a usage failure (exit 2), never a silent fallback. The path
# handoff itself is byte-preserving (capture_pwd): command
# substitution strips trailing newlines, so a directory whose name
# contains a newline is REJECTED (exit 2) instead of collapsing to a
# different directory.

set -u

# NL is a literal newline, used to reject multi-line command output
# and (review 5 R1) to detect newline bytes in recovered paths.
NL='
'

# capture_pwd DIR MODE - print the absolute working directory of DIR
# on stdout and return nonzero when DIR cannot be resolved or the
# recovered path cannot be handed off safely. MODE is "physical"
# (cd -P / pwd -P: symlinks followed before ".." is applied, like the
# kernel) or "logical" (plain cd / pwd, the script-init default).
#
# Review 5 R1 (byte-preserving capture): command substitution strips
# TRAILING NEWLINES, so capturing pwd output directly collapses a
# directory whose name ends in LF (a real directory named "run\n")
# to a different directory ("run") - one operand, two captures. The
# sentinel byte inside the substitution keeps every trailing newline
# visible; after removing the sentinel and pwd's own terminating
# newline, any newline that remains is a real path byte. Such a path
# is REJECTED (nonzero return) rather than returned, because every
# later handoff of the path through command substitution would
# collapse it again. A path that merely TRAVERSES an LF-named
# component but resolves to an LF-free physical path is unaffected:
# the kernel selects that same target.
capture_pwd() {
	local dir="$1" mode="$2" out
	case "$mode" in
	physical)
		if ! out="$(cd -P -- "$dir" 2>/dev/null && pwd -P && printf 'x')"; then
			return 1
		fi
		;;
	logical)
		if ! out="$(cd -- "$dir" 2>/dev/null && pwd && printf 'x')"; then
			return 1
		fi
		;;
	*)
		return 1
		;;
	esac
	# Strip the sentinel, then pwd's own terminating newline; both
	# must be present or the capture is not trustworthy.
	case "$out" in
	*x) out="${out%x}" ;;
	*) return 1 ;;
	esac
	case "$out" in
	*"$NL") out="${out%"$NL"}" ;;
	*) return 1 ;;
	esac
	# Reject an empty path and any path still containing a newline
	# byte (see the header comment): returning it would let a later
	# command substitution collapse it to a different directory.
	case "$out" in
	""|*"$NL"*) return 1 ;;
	esac
	printf '%s\n' "$out"
}

# The script's own directory, derived by parameter expansion instead
# of a dirname command substitution (review 5 R1: command
# substitution strips trailing newlines, so dirname output could
# collapse an LF-ending directory name before cd ever saw it).
case "${BASH_SOURCE[0]}" in
*/*) script_src_dir="${BASH_SOURCE[0]%/*}" ;;
*) script_src_dir="." ;;
esac
[ -n "$script_src_dir" ] || script_src_dir="/"

# Review 5 R1: the init handoffs use the same byte-preserving capture
# as resolve_run_dir below; an unresolvable or LF-containing script
# path is a loud usage failure (exit 2), never a silent fallback to a
# collapsed directory.
SCRIPT_DIR="$(capture_pwd "$script_src_dir" logical)" || {
	echo "check.sh: cannot resolve the script directory byte-exactly: $script_src_dir" >&2
	exit 2
}
REPO_ROOT="$(capture_pwd "$SCRIPT_DIR/../.." logical)" || {
	echo "check.sh: cannot resolve the repository root from: $SCRIPT_DIR" >&2
	exit 2
}
SQL_DIR="$SCRIPT_DIR/sql"
ORACLE_DIR="$SCRIPT_DIR/oracle"
DEFAULT_CASES="$SCRIPT_DIR/cases.conf"
DEFAULT_PC_RUN="$REPO_ROOT/testdata/sealed-petclinic-registration"
DEFAULT_OO_RUN="$REPO_ROOT/testdata/sealed-openobserve-outage"

usage() {
	cat <<'EOF'
usage: check.sh [options]

Runs the CI parity checks (PetClinic + OpenObserve) against the two
sealed fixtures by default, or against explicit run directories.

options:
  --pc-run DIR     PetClinic run directory (default: the shipped
                   testdata/sealed-petclinic-registration)
  --oo-run DIR     OpenObserve run directory (default: the shipped
                   testdata/sealed-openobserve-outage)
  --cases FILE     case file with the phase trace IDs (default:
                   cases.conf next to this script)
  --live DIR       live mode: derive the phase IDs from
                   DIR/requests.ndjson (requires --phase; DIR must be
                   nonempty; cannot be mixed with --pc-run, --oo-run
                   or --cases; the fixtures are never a fallback)
  --phase NAME     phase name for --live (nonempty; exactly one
                   matching request must exist in requests.ndjson;
                   requires --live)
  --full-capture DIR
                   full-capture mode: run the OpenObserve mode matrix
                   against DIR (requires --mode; DIR must be nonempty
                   and contain requests.ndjson; cannot be mixed with
                   --live, --phase, --oo-run or --cases - the case
                   file is never read in this mode; like --oo-run it
                   leaves the PetClinic section unaffected)
  --mode NAME      expectation set for --full-capture: incident,
                   baseline or unsampled (requires --full-capture;
                   baseline expects exactly the [healthy] phase list,
                   incident and unsampled exactly [healthy, outage,
                   recovery]; an unexpected phase list is unusable
                   input, exit 2)
  --full-capture-petclinic DIR
                   PetClinic full-capture entry: run the PetClinic
                   section against DIR (like --pc-run) PLUS the three
                   unbound /oups trio checks (cannot be mixed with
                   --pc-run or --live; leaves the OpenObserve section
                   unaffected). Before any check, the raw span capture
                   is type-validated (zstd -dc spans.ndjson.zst through
                   oracle/petclinic-method-types.jq): a present
                   non-null http.request.method on a petclinic SERVER
                   /oups span must be a JSON string, else the run is
                   unusable input (exit 2 before any check, no raw
                   value echo)
  --list           list each check: query, expectation, required
                   signals and bind order; run nothing
  --help, -h       print this usage to stdout and exit 0

live-mode scope:
  Live mode is a SAMPLED OpenObserve outage excerpt check. A phase
  name selects one request, never a new expectation set. Healthy,
  recovery and unsampled expectation sets belong to the opt-in
  full-capture mode below, not to --live; marker binding and independent
  HTTP outcome verification remain in the full jq workflow.

full-capture mode scope (opt-in; the default invocation and --live are
unchanged):
  --full-capture DIR --mode NAME derives ALL phase bindings from
  DIR/requests.ndjson (exactly one matching request per phase name,
  strict_id validation inside jq before any rendering, never inferred
  from timestamp order, never from the case file), compares the actual
  ordered phase array directly and requires distinct phase traces, then
  selects the EXPECTATION SET by --mode. --mode unsampled uses --require logs
  shapes only, never --require spans (the unsampled run has no span
  signal; requiring it is unusable evidence, exit 2).

environment:
  DTEL_SQL         path to the dtel-sql binary (required; used as
                   given, so a relative path resolves against the
                   caller's cwd)
  JQ               jq binary (default: jq from PATH)
  ZSTD             zstd binary (default: zstd from PATH); ONLY the
                   --full-capture-petclinic raw-capture method type
                   gate invokes it - default, --live, --list and
                   --pc-run modes never require zstd

exit status: 0 all passed, 1 mismatch, 2 usage/evidence/query/harness
failure (takes precedence over 1).
EOF
}

fail_usage() {
	echo "check.sh: $*" >&2
	exit 2
}

# bounded_first_line FILE - the first line of FILE, at most 200 bytes
# (review 3 R5: forwarded diagnostics are byte-bounded and never echo
# unbounded evidence values).
bounded_first_line() {
	head -c 200 "$1" | head -n 1
}

# summarize_assert EXPECT CODE - validate one assert summary read from
# stdin (review 3 R2, tightened by review 4 R4 / ISSUE 40). Exit 0/1
# from the CLI must carry EXACTLY ONE line: a JSON object with exactly
# the keys expect/rows/passed, the REQUESTED expect, a canonical
# nonnegative decimal rows string, and a boolean passed consistent
# with the count, the expectation and the exit status (rows is
# compared to "0" as text, never arithmetically). Prints the rows
# string on success; returns 1 with a reason on stderr otherwise.
# Usage text, empty output, stale or inconsistent summaries are
# harness errors, never evidence.
#
# Review 4 R4 hardening:
#   - the small summary is SLURPED and EXACTLY ONE parsed object is
#     demanded, so two JSON texts on one physical line (which the old
#     line check passed and jq processed both of, printing two
#     counts) are refused;
#   - rows must be exactly "0" or a nonempty string of ASCII digits
#     beginning with 1-9, REJECTING ANY NON-DIGIT ANYWHERE - the old
#     regex ^(0|[1-9][0-9]*)$ accepted a trailing LF (jq's $ anchor
#     accepts the position before a final newline) while .rows == "0"
#     was false, so a summary {"rows":"0\n","passed":true} passed a
#     nonempty check as rows=0;
#   - the validator must EMIT EXACTLY ONE COUNT: a wrapper that
#     prints nothing (JQ=/bin/true) exited 0 and used to be accepted
#     with an empty rows value.
summarize_assert() {
	local expect="$1" code="$2"
	local input count jcode
	input="$(cat)"
	case "$input" in
	"")
		echo "summarize_assert: empty output (a real assert prints exactly one JSON summary)" >&2
		return 1
		;;
	*"$NL"*)
		echo "summarize_assert: more than one output line (expected exactly one JSON summary)" >&2
		return 1
		;;
	esac
	# shellcheck disable=SC2016 # the jq program is single-quoted on purpose: the shell must not expand $expect, $code or the jq variables
	count="$(printf '%s' "$input" | "$JQ" -er -s --arg expect "$expect" --argjson code "$code" '
		if length != 1 then
			error("expected exactly one JSON summary object, got \(length) parsed texts")
		else
			.[0]
		end
		| if type != "object" then
			error("summary is not a JSON object")
		elif keys != ["expect", "passed", "rows"] then
			error("summary must have exactly the keys expect, rows and passed")
		elif .expect != $expect then
			error("summary expect does not match the requested expectation")
		elif (.rows | type) != "string" then
			error("summary rows is not a string")
		elif (.rows | length) == 0 or (.rows | test("[^0-9]")) then
			error("summary rows is not a canonical nonnegative decimal string (ASCII digits only)")
		elif .rows != "0" and (.rows | startswith("0")) then
			error("summary rows is not a canonical nonnegative decimal string (no leading zeros)")
		elif (.passed | type) != "boolean" then
			error("summary passed is not a boolean")
		else
			(.rows == "0") as $zero
			| (if $expect == "empty" then $zero else ($zero | not) end) as $want
			| if .passed != $want then
				error("summary passed is inconsistent with rows and the expectation")
			elif (($code == 0) != .passed) then
				error("summary passed is inconsistent with the exit status")
			else
				.rows
			end
		end')"
	jcode=$?
	if [ "$jcode" -ne 0 ]; then
		# jq printed the reason on stderr (captured by the caller).
		return 1
	fi
	# The validator must emit EXACTLY ONE count (review 4 R4): a
	# misconfigured wrapper that prints nothing, or one that prints
	# several counts, is not evidence.
	case "$count" in
	"")
		echo "summarize_assert: the validator emitted no count (a misconfigured jq wrapper prints nothing; not evidence)" >&2
		return 1
		;;
	*"$NL"*)
		echo "summarize_assert: the validator emitted more than one count" >&2
		return 1
		;;
	esac
	printf '%s\n' "$count"
}

# validate_query_output FILE - streaming validation of one query
# output (review 3 R2; emission check added by review 4 R4). The first
# line must be the metadata header (an object with "columns" and
# "types" string arrays of equal nonzero length - a real zero-row
# result still has its header), and every following line must be a
# well-formed row (a JSON array of exactly that width). Prints the row
# count on success; returns 1 with a reason on stderr otherwise.
# Streams: memory stays bounded per JSON text, so large diagnostics
# are not slurped. The validator must EMIT EXACTLY ONE count - a
# wrapper that prints nothing (JQ=/bin/true) is not evidence.
validate_query_output() {
	[ -s "$1" ] || {
		echo "validate_query_output: empty output (a real query prints a metadata header even for zero rows)" >&2
		return 1
	}
	local count jcode
	# shellcheck disable=SC2016 # the jq program is single-quoted on purpose: the shell must not expand the jq variables
	count="$("$JQ" -en '
		(input |
			if type == "object"
			   and (.columns | type) == "array"
			   and (.types | type) == "array"
			   and (.columns | length) == (.types | length)
			   and (.columns | length) > 0
			   and all(.columns[]; type == "string")
			   and all(.types[]; type == "string")
			then (.columns | length)
			else
				error("first line is not a query metadata header (expected an object with columns and types string arrays of equal nonzero length)")
			end) as $n
		| reduce inputs as $r (0;
			if ($r | type) == "array" and ($r | length) == $n
			then . + 1
			else
				error("malformed row line (expected a JSON array of \($n) cells)")
			end)' "$1")"
	jcode=$?
	if [ "$jcode" -ne 0 ]; then
		# jq printed the reason on stderr (captured by the caller).
		return 1
	fi
	case "$count" in
	"")
		echo "validate_query_output: the validator emitted no row count (a misconfigured jq wrapper prints nothing; not evidence)" >&2
		return 1
		;;
	*"$NL"*)
		echo "validate_query_output: the validator emitted more than one row count" >&2
		return 1
		;;
	esac
	printf '%s\n' "$count"
}

# ---------------------------------------------------------------------------
# argument parsing
# ---------------------------------------------------------------------------
PC_RUN="$DEFAULT_PC_RUN"
OO_RUN="$DEFAULT_OO_RUN"
CASES="$DEFAULT_CASES"
LIVE_DIR=""
LIVE_PHASE=""
FC_DIR=""
FC_MODE=""
FC_PC_DIR=""
# Option PRESENCE is recorded separately from the value (review 3 R1):
# an empty --live must not lose the caller's live-mode choice and
# silently select the shipped fixtures.
LIVE_SET=0
PHASE_SET=0
PC_SET=0
OO_SET=0
CASES_SET=0
FC_SET=0
MODE_SET=0
FC_PC_SET=0
LIST=0

while [ $# -gt 0 ]; do
	case "$1" in
	--pc-run)  [ $# -ge 2 ] || fail_usage "--pc-run requires a value"
	           [ "$PC_SET" -eq 0 ] || fail_usage "duplicate --pc-run (give each option at most once)"
	           PC_SET=1; PC_RUN="$2"; shift 2 ;;
	--oo-run)  [ $# -ge 2 ] || fail_usage "--oo-run requires a value"
	           [ "$OO_SET" -eq 0 ] || fail_usage "duplicate --oo-run (give each option at most once)"
	           OO_SET=1; OO_RUN="$2"; shift 2 ;;
	--cases)   [ $# -ge 2 ] || fail_usage "--cases requires a value"
	           [ "$CASES_SET" -eq 0 ] || fail_usage "duplicate --cases (give each option at most once)"
	           CASES_SET=1; CASES="$2"; shift 2 ;;
	--live)    [ $# -ge 2 ] || fail_usage "--live requires a value"
	           [ "$LIVE_SET" -eq 0 ] || fail_usage "duplicate --live (an earlier --live must not be overwritten, not even by an empty value)"
	           LIVE_SET=1; LIVE_DIR="$2"; shift 2 ;;
	--phase)   [ $# -ge 2 ] || fail_usage "--phase requires a value"
	           [ "$PHASE_SET" -eq 0 ] || fail_usage "duplicate --phase (give each option at most once)"
	           PHASE_SET=1; LIVE_PHASE="$2"; shift 2 ;;
	--full-capture)
	           [ $# -ge 2 ] || fail_usage "--full-capture requires a value"
	           [ "$FC_SET" -eq 0 ] || fail_usage "duplicate --full-capture (give each option at most once)"
	           FC_SET=1; FC_DIR="$2"; shift 2 ;;
	--mode)    [ $# -ge 2 ] || fail_usage "--mode requires a value"
	           [ "$MODE_SET" -eq 0 ] || fail_usage "duplicate --mode (give each option at most once)"
	           MODE_SET=1; FC_MODE="$2"; shift 2 ;;
	--full-capture-petclinic)
	           [ $# -ge 2 ] || fail_usage "--full-capture-petclinic requires a value"
	           [ "$FC_PC_SET" -eq 0 ] || fail_usage "duplicate --full-capture-petclinic (give each option at most once)"
	           FC_PC_SET=1; FC_PC_DIR="$2"; shift 2 ;;
	--list)    LIST=1; shift ;;
	--help|-h) usage; exit 0 ;;
	*)         fail_usage "unknown argument: $1 (try --help)" ;;
	esac
done

# ---------------------------------------------------------------------------
# mode validation (review 3 R1). Live mode requires ONE nonempty --live
# and --phase together; duplicate mode options are rejected above;
# explicit fixture overrides must not be mixed with live mode. All of
# this is validated HERE, before jq or any check is invoked. The
# fixtures are the default ONLY when neither live option was supplied.
# ---------------------------------------------------------------------------
LIVE=0
if [ "$LIVE_SET" -eq 1 ] || [ "$PHASE_SET" -eq 1 ]; then
	[ "$LIVE_SET" -eq 1 ] || fail_usage "--phase requires --live DIR: live mode is selected only by --live, and the fixtures are never a fallback for a live option"
	[ "$PHASE_SET" -eq 1 ] || fail_usage "--live requires --phase NAME"
	[ -n "$LIVE_DIR" ] || fail_usage "--live requires a nonempty directory: an empty value must not select the fixture mode"
	[ -n "$LIVE_PHASE" ] || fail_usage "--phase requires a nonempty name"
	[ "$PC_SET" -eq 0 ] || fail_usage "--pc-run must not be mixed with --live (a live run has no PetClinic checks)"
	[ "$OO_SET" -eq 0 ] || fail_usage "--oo-run must not be mixed with --live (the live run directory comes from --live)"
	[ "$CASES_SET" -eq 0 ] || fail_usage "--cases must not be mixed with --live (live mode derives the phase IDs from requests.ndjson, never from the case file)"
	LIVE=1
fi

# Full-capture mode validation (card 40 wave 2, spec B.2.2). The two
# full-capture options are independent section overrides and compose
# with each other; each conflicts with the options that select the
# same section differently. All of this is validated HERE, before jq
# or any check is invoked; the fixtures are never a fallback for a
# full-capture option.
FC=0
PC_TRIO=0
if [ "$FC_SET" -eq 1 ] || [ "$MODE_SET" -eq 1 ]; then
	[ "$FC_SET" -eq 1 ] || fail_usage "--mode requires --full-capture DIR: the mode matrix is selected only by --full-capture"
	[ "$MODE_SET" -eq 1 ] || fail_usage "--full-capture requires --mode incident|baseline|unsampled"
	[ -n "$FC_DIR" ] || fail_usage "--full-capture requires a nonempty directory: an empty value must not select the fixture mode"
	[ -n "$FC_MODE" ] || fail_usage "--mode requires a nonempty name (incident, baseline or unsampled)"
	case "$FC_MODE" in
	incident|baseline|unsampled) ;;
	*) fail_usage "--mode must be one of incident, baseline, unsampled (got '$FC_MODE')" ;;
	esac
	[ "$LIVE_SET" -eq 0 ] && [ "$PHASE_SET" -eq 0 ] || fail_usage "--full-capture must not be mixed with --live/--phase (a full-capture run derives ALL its phases from requests.ndjson; live mode selects one)"
	[ "$OO_SET" -eq 0 ] || fail_usage "--oo-run must not be mixed with --full-capture (the full-capture run directory comes from --full-capture)"
	[ "$CASES_SET" -eq 0 ] || fail_usage "--cases must not be mixed with --full-capture (full-capture mode derives the phase IDs from requests.ndjson, never from the case file)"
	FC=1
fi
if [ "$FC_PC_SET" -eq 1 ]; then
	[ -n "$FC_PC_DIR" ] || fail_usage "--full-capture-petclinic requires a nonempty directory: an empty value must not select the fixture mode"
	[ "$PC_SET" -eq 0 ] || fail_usage "--pc-run must not be mixed with --full-capture-petclinic (one PetClinic run selection per invocation)"
	[ "$LIVE_SET" -eq 0 ] && [ "$PHASE_SET" -eq 0 ] || fail_usage "--full-capture-petclinic must not be mixed with --live/--phase (a live run has no PetClinic checks)"
	PC_TRIO=1
fi

DTEL_SQL="${DTEL_SQL:-}"
JQ="${JQ:-jq}"
# Review 5 R8: zstd is needed ONLY by the --full-capture-petclinic
# raw-capture method type gate below; it is deliberately NOT checked
# here, so default, --live, --list and --pc-run modes keep working
# without it (the gate does its own command -v check).
ZSTD="${ZSTD:-zstd}"
[ -n "$DTEL_SQL" ] || fail_usage "DTEL_SQL is not set: point it at the dtel-sql binary (e.g. DTEL_SQL=./bin/dtel-sql)"
[ -x "$DTEL_SQL" ] || fail_usage "DTEL_SQL=$DTEL_SQL is not an executable file"
command -v "$JQ" >/dev/null 2>&1 || fail_usage "jq not found (set JQ to its path): the two-hop harness and the live phase binding need it"

# ---------------------------------------------------------------------------
# --list: each check with query, expectation, required signals, bind order
# ---------------------------------------------------------------------------
if [ "$LIST" -eq 1 ]; then
	cat <<EOF
CI parity checks (fixture mode; bind values come from the case file
or, with --live, from requests.ndjson):

PetClinic (run: --pc-run):
  name                          query                                        expectation  require  bind order
  petclinic/failed-pet-write    sql/petclinic/failed-pet-write.sql           nonempty     spans    -
  petclinic/registration-parent sql/petclinic/registration-parent.sql       nonempty     spans    -
  petclinic/two-hop             oracle/two-hop.jq over both query outputs   shared key   -        writes then parents (each query status checked first)
  (diagnostic)                  sql/petclinic/registration-parent-three-id.sql  query only  -        - (three-ID shape; refused by two-hop.jq)

OpenObserve (run: --oo-run; phase IDs from the case file or --live):
  name                          query                                        expectation  require        bind order
  phase-evidence/outage         sql/openobserve/phase-logs-evidence.sql      nonempty     logs           1: outage trace ID
  witness/outage-server         sql/openobserve/outage-server-witness.sql   nonempty     spans          1: outage trace ID, 2: recorded request span ID
  witness/outage-buildreport    sql/openobserve/outage-buildreport-witness.sql nonempty   spans          1: outage trace ID
  witness/outage-audit-link     sql/openobserve/outage-audit-link-witness.sql nonempty   logs,spans     1: outage trace ID
  negative/cross-service-edge   sql/openobserve/cross-service-edge.sql       empty        spans          1: outage trace ID
  negative/outage-server-status sql/openobserve/outage-server-status.sql     empty        spans          1: outage trace ID
  negative/reporting-to-audit   sql/openobserve/reporting-to-audit.sql       empty        spans          1: outage trace ID
  control/reporting-to-audit    sql/openobserve/reporting-to-audit.sql       nonempty     spans          1: healthy trace ID
  control/cross-service-edge    sql/openobserve/cross-service-edge.sql       nonempty     spans          1: healthy trace ID
  diagnostic/error-log-links    sql/openobserve/error-log-links.sql          query only   -              - (unscoped all-links diagnostic;
                                                                                                                its scoped R3 companion is witness/outage-audit-link)

R3 semantics: a missing phase or malformed binding is unusable input
(exit 2, via the phase-evidence check); a well-formed request lacking
its expected witness is a mismatch (exit 1). Never use --nonempty on a
bare SELECT COUNT(*) to prove presence - these witnesses project the
matching rows themselves.

Full-capture mode (--full-capture DIR --mode incident|baseline|unsampled;
ALL phase bindings derived from DIR/requests.ndjson via ci-helpers.jq
phase_bindings_all - exactly one matching request per phase, strict_id
validated inside jq before rendering, never from the case file; the
phase list is structural and ordered per mode: baseline [healthy],
incident and unsampled [healthy, outage, recovery], anything else is
unusable input, exit 2; trace IDs must be distinct across phases):

  mode      name                                    query                                   expectation  require        bind order
  baseline  phase-evidence/healthy                 sql/openobserve/phase-logs-evidence.sql     nonempty     logs           1: healthy trace ID
  baseline  healthy/reporting-to-audit             sql/openobserve/reporting-to-audit.sql      nonempty     spans          1: healthy trace ID
  baseline  healthy/cross-service-edge             sql/openobserve/cross-service-edge.sql     nonempty     spans          1: healthy trace ID (positive control)
  baseline  healthy/correlation-match              sql/openobserve/correlation-match.sql      nonempty     spans          1: healthy trace ID, 2: healthy correlation ID
  baseline  healthy/linked-logs                    inline: logs JOIN spans on trace + span     nonempty     logs,spans     1: healthy trace ID
  baseline  healthy/error-logs                     inline: logs sev_num >= 17 on the trace     empty        logs           1: healthy trace ID
  baseline  healthy/error-spans                    inline: spans status ERROR on the trace     empty        spans          1: healthy trace ID
  baseline  diagnostic/error-log-links             sql/openobserve/error-log-links.sql        query only   -              - (unscoped)
  incident  phase-evidence/healthy                 phase-logs-evidence.sql                    nonempty     logs           1: healthy trace ID
  incident  healthy/reporting-to-audit             reporting-to-audit.sql                     nonempty     spans          1: healthy trace ID
  incident  healthy/cross-service-edge             cross-service-edge.sql                     nonempty     spans          1: healthy trace ID (positive control)
  incident  healthy/correlation-match              correlation-match.sql                      nonempty     spans          1: healthy trace ID, 2: healthy correlation ID
  incident  healthy/linked-logs                    inline: logs JOIN spans on trace + span     nonempty     logs,spans     1: healthy trace ID
  incident  healthy/error-logs                     inline: logs sev_num >= 17 on the trace     empty        logs           1: healthy trace ID
  incident  healthy/error-spans                    inline: spans status ERROR on the trace     empty        spans          1: healthy trace ID
  incident  phase-evidence/outage                  phase-logs-evidence.sql                    nonempty     logs           1: outage trace ID
  incident  witness/outage-server                  outage-server-witness.sql                  nonempty     spans          1: outage trace ID, 2: recorded request span ID
  incident  witness/outage-buildreport             outage-buildreport-witness.sql             nonempty     spans          1: outage trace ID
  incident  witness/outage-audit-link              outage-audit-link-witness.sql              nonempty     logs,spans     1: outage trace ID
  incident  negative/outage-cross-service-edge     cross-service-edge.sql                     empty        spans          1: outage trace ID
  incident  negative/outage-server-status          outage-server-status.sql                   empty        spans          1: outage trace ID
  incident  negative/outage-reporting-to-audit     reporting-to-audit.sql                     empty        spans          1: outage trace ID
  incident  phase-evidence/recovery                phase-logs-evidence.sql                    nonempty     logs           1: recovery trace ID
  incident  recovery/reporting-to-audit            reporting-to-audit.sql                     nonempty     spans          1: recovery trace ID
  incident  recovery/cross-service-edge            cross-service-edge.sql                     nonempty     spans          1: recovery trace ID (positive control)
  incident  recovery/correlation-match             correlation-match.sql                      nonempty     spans          1: recovery trace ID, 2: recovery correlation ID
  incident  recovery/linked-logs                   inline: logs JOIN spans on trace + span     nonempty     logs,spans     1: recovery trace ID
  incident  recovery/error-logs                    inline: logs sev_num >= 17 on the trace     empty        logs           1: recovery trace ID
  incident  recovery/error-spans                   inline: spans status ERROR on the trace     empty        spans          1: recovery trace ID
  incident  recovery/instance-change(query)        instance-change-unbound.sql                 query only   -              - (unbound; feeds the scoped comparison; row count UNSCOPED)
  incident  recovery/instance-change               oracle/instance-change-compare.jq over the  differ       -              rows filtered to the healthy+recovery request traces BEFORE cell
                                         query ROW VALUES                           validation and counting; exactly one candidate edge per requested phase;
                                         scoped verdict/diagnostics only; query row count UNSCOPED (review 5 R5)     healthy vs recovery audit instance + per-row correlation
  incident  diagnostic/error-log-links             error-log-links.sql                        query only   -              - (unscoped)
  unsampled phase-evidence/<phase>                 phase-logs-evidence.sql                    nonempty     logs           1: phase trace ID (spec C-3; per phase)
  unsampled <phase>/spans-empty                    inline: spans on the phase trace           empty        logs           1: phase trace ID (spec C-2; per phase; NEVER --require spans)
  unsampled outage/error-logs                      inline: logs sev_num >= 17 on the trace     nonempty     logs           1: outage trace ID (spec C-4; existential witness, no exact row pin on supplied runs)
  unsampled outage/spans-empty-both-signals        inline: spans on the outage trace          empty        logs,metrics   1: outage trace ID (spec C-5)

PetClinic full-capture entry (--full-capture-petclinic DIR): the
fixture-level PetClinic checks above PLUS the three UNBOUND /oups trio
checks (route scans, no binds; marker binding is not spec'd). Before
any check runs, the raw span capture is type-validated (review 5 R8:
zstd -dc spans.ndjson.zst through oracle/petclinic-method-types.jq,
both pipeline statuses checked, literal true required): a present
non-null http.request.method on a petclinic SERVER /oups span must be
a JSON string - the domain where the trio SQL IS NOT NULL and the
upstream jq truthiness filter agree - else the run is unusable input
(exit 2 before any check, bounded generic diagnostic, no raw value
echo; missing/null stays absent, the literal string "false" is valid).
The two empty checks keep their exact zero-row semantics; linked-crash-log is
an EXISTENTIAL nonempty witness (review 5 R5): the intact capture
observes rows=2, but a valid fresh variation with fewer or more
linked error witnesses is not rejected merely because the global count
changed:
  petclinic/too-few-crashes    sql/petclinic/too-few-crashes.sql    empty (exactly 0 rows)      spans      -
  petclinic/wrong-crash-status sql/petclinic/wrong-crash-status.sql empty (exactly 0 rows)      spans      -
  petclinic/linked-crash-log   sql/petclinic/linked-crash-log.sql   nonempty (existential; no exact row pin on supplied runs) spans,logs -
EOF
	exit 0
fi

# ---------------------------------------------------------------------------
# case file loading and ID validation (fixture mode)
# ---------------------------------------------------------------------------
HEALTHY_TRACE=""
OUTAGE_TRACE=""
OUTAGE_SPAN=""
# Full-capture phase bindings (set by fc_derive from requests.ndjson;
# empty unless the mode derives them - set -u requires initializing
# every variable the mode functions may reference).
FC_HEALTHY_TRACE=""
FC_HEALTHY_SPAN=""
FC_HEALTHY_CORR=""
FC_OUTAGE_TRACE=""
FC_OUTAGE_SPAN=""
FC_OUTAGE_CORR=""
FC_RECOVERY_TRACE=""
FC_RECOVERY_SPAN=""
FC_RECOVERY_CORR=""

valid_trace() { # 32 lowercase hex, not all-zero
	case "$1" in
	*[!0-9a-f]*|"") return 1 ;;
	esac
	[ ${#1} -eq 32 ] || return 1
	[ "$1" != "00000000000000000000000000000000" ] || return 1
	return 0
}
valid_span() { # 16 lowercase hex, not all-zero
	case "$1" in
	*[!0-9a-f]*|"") return 1 ;;
	esac
	[ ${#1} -eq 16 ] || return 1
	[ "$1" != "0000000000000000" ] || return 1
	return 0
}

load_cases() {
	[ -f "$CASES" ] || fail_usage "case file not found: $CASES"
	local phase trace span rest
	while read -r phase trace span rest; do
		case "$phase" in ''|\#*) continue ;; esac
		[ -n "$trace" ] || fail_usage "case file $CASES: phase '$phase' has no trace ID"
		valid_trace "$trace" || fail_usage "case file $CASES: phase '$phase' has a malformed trace ID (expected 32 lowercase hex, not all-zero)"
		if [ -n "$span" ]; then
			valid_span "$span" || fail_usage "case file $CASES: phase '$phase' has a malformed request span ID (expected 16 lowercase hex, not all-zero)"
		fi
		case "$phase" in
		healthy)
			[ -z "$HEALTHY_TRACE" ] || fail_usage "case file $CASES: duplicate phase 'healthy'"
			HEALTHY_TRACE="$trace" ;;
		outage)
			[ -z "$OUTAGE_TRACE" ] || fail_usage "case file $CASES: duplicate phase 'outage'"
			OUTAGE_TRACE="$trace"; OUTAGE_SPAN="$span" ;;
		*) fail_usage "case file $CASES: unknown phase '$phase' (expected healthy or outage)" ;;
		esac
	done < "$CASES"
	[ -n "$HEALTHY_TRACE" ] || fail_usage "case file $CASES: no 'healthy' phase"
	[ -n "$OUTAGE_TRACE" ] || fail_usage "case file $CASES: no 'outage' phase"
	[ -n "$OUTAGE_SPAN" ] || fail_usage "case file $CASES: the 'outage' phase needs its recorded request span ID (outage-server-witness.sql binds it)"
}

# ---------------------------------------------------------------------------
# live mode: derive the phase IDs from requests.ndjson
# ---------------------------------------------------------------------------
live_derive() {
	local req="$LIVE_DIR/requests.ndjson"
	[ -f "$req" ] || fail_usage "live mode: $req not found (a live run must bind its phase from requests.ndjson; fixture IDs are never defaulted)"
	local out code trace span extra
	# phase_binding validates BOTH ID types inside jq before anything
	# renders them. validated_tab_fields checks every field again and
	# the literal join preserves ordinary backslashes byte-exactly.
	# shellcheck disable=SC2016 # the jq program is single-quoted on purpose: the shell must not expand $phase
	local prog='include "ci-helpers"; ($phase | strict_rendered("phase")) as $p | phase_binding(.; $p) | validated_tab_fields | join("\t")'
	out="$("$JQ" -r -L "$ORACLE_DIR" -s --arg phase "$LIVE_PHASE" "$prog" "$req" 2>"$TMP/live.err")"
	code=$?
	if [ $code -ne 0 ]; then
		echo "check.sh: live phase derivation failed (jq exit $code): $(bounded_first_line "$TMP/live.err")" >&2
		exit 2
	fi
	case "$out" in
	""|*"$NL"*) fail_usage "live mode: phase derivation emitted an empty or multi-line binding (not evidence)" ;;
	*$'\t'*$'\t'*) fail_usage "live mode: malformed derivation line (expected exactly 2 tab-separated fields)" ;;
	*$'\t'*) ;;
	*) fail_usage "live mode: malformed derivation line (expected exactly 2 tab-separated fields)" ;;
	esac
	IFS=$'\t' read -r trace span extra <<< "$out"
	[ -z "$extra" ] || fail_usage "live mode: malformed derivation line (expected exactly 2 tab-separated fields)"
	valid_trace "$trace" || fail_usage "live mode: phase '$LIVE_PHASE' derived a malformed trace ID"
	valid_span "$span" || fail_usage "live mode: phase '$LIVE_PHASE' request has no valid request span ID (outage-server-witness.sql binds it; unusable input)"
	OUTAGE_TRACE="$trace"
	OUTAGE_SPAN="$span"
	HEALTHY_TRACE="" # no healthy controls in live mode
	echo "live: phase '$LIVE_PHASE' -> trace $trace, request span $span (from requests.ndjson)"
}

# ---------------------------------------------------------------------------
# physical run-directory resolution (review 4 R1, doc-18 ISSUE 37;
# review 5 R1 byte-preserving handoff)
# ---------------------------------------------------------------------------
# resolve_run_dir DIR prints the PHYSICAL absolute path of DIR on
# stdout and returns nonzero when DIR cannot be resolved or the
# recovered path contains a newline byte. The caller MUST check the
# status in the main shell: a fail_usage inside this function would
# run inside the command substitution's subshell, exit only that
# subshell and let the script continue with an empty directory.
# filepath.Join/Clean/Abs in the SQL CLI remove "name/.."
# LEXICALLY before symlink resolution, while the shell, jq and the
# kernel follow the link before applying ".." - so an operand like
# a/latest/../run (a/latest a symlink) could make the harness read
# requests.ndjson from one capture while the CLI validated another.
# Every selected run directory (--live DIR, --pc-run, --oo-run and the
# fixture defaults alike) is therefore resolved with cd -P / pwd -P in
# a subshell BEFORE any request lookup or command invocation, and the
# RESOLVED path is what all later lookups and commands use. A directory
# that cannot be resolved (a missing intermediate component, not a
# directory, unsearchable) is a usage failure, never a silent fallback
# to a lexically cleaned path.
#
# Review 5 R1: the capture goes through capture_pwd, which preserves
# every byte of the pwd output with a sentinel and REJECTS a recovered
# path that still contains a newline. Command substitution strips
# trailing newlines, so a real directory named "run\n" (or a symlink
# to it) would otherwise collapse to "run" here or in the CALLER's
# capture of this function's output - and the harness would then check
# the wrong capture. The resolved path is printed only when it is
# LF-free, so the caller's command substitution is lossless.
resolve_run_dir() {
	local dir="$1" resolved
	if ! resolved="$(capture_pwd "$dir" physical)"; then
		return 1
	fi
	[ -n "$resolved" ] || return 1
	printf '%s\n' "$resolved"
}

# ---------------------------------------------------------------------------
# full-capture mode helpers (card 40 wave 2, doc/22 spec sections B.2,
# C and D.2). All phase bindings come from the run's requests.ndjson
# via ci-helpers.jq phase_bindings_all (exactly one matching request
# per phase name, strict_id validation inside jq before any rendering,
# never inferred from timestamp order, never from the case file).
# ---------------------------------------------------------------------------

# The spec section C invocation shapes as inline SQL texts (-e), bound
# with --text. The unsampled run has NO span signal at all, so the
# span queries run under --require logs (never --require spans: spec
# C-1 makes that unusable evidence, exit 2 - pinned as a negative
# control in the Port40 harness tests, never in this passing path).
# FC_SQL_PHASE_ERROR_LOGS is also the incident-mode zero-error-logs
# check (verify.jq success: error_log_count == 0) and FC_SQL_PHASE_ERROR_SPANS
# the zero-error-spans check (verify.jq: error_spans == [], spans with
# status ERROR on the phase trace).
FC_SQL_PHASE_SPANS='SELECT trace_id, span_id FROM spans WHERE trace_id = ?'
FC_SQL_PHASE_SPANS_TRACE='SELECT trace_id FROM spans WHERE trace_id = ?'
FC_SQL_PHASE_LINKED_LOGS='SELECT l.row_order FROM logs l JOIN spans s ON l.trace_id = s.trace_id AND l.span_id = s.span_id WHERE l.trace_id = ?'
FC_SQL_PHASE_ERROR_LOGS='SELECT trace_id, span_id, row_order FROM logs WHERE trace_id = ? AND sev_num >= 17'
FC_SQL_PHASE_ERROR_SPANS="SELECT trace_id, span_id, status FROM spans WHERE trace_id = ? AND status = 'ERROR'"

# The spec D-2(b) instance-change comparison lives in
# oracle/instance-change-compare.jq and is invoked with -f in
# fc_instance_change below (the two-hop.jq pattern), so the exact
# production predicate is unit-testable outside the harness. Review 5
# R5 (portable supplied runs): the comparison FILTERS the unbound
# query rows to the healthy and recovery request traces BEFORE
# validating the compared instance/correlation cells and BEFORE
# counting candidate edges, and requires exactly one unambiguous
# candidate edge per requested phase. Scope discipline (review 5
# final, doc/18 ISSUE 58): the unbound query's run_query_diag row
# count is an UNSCOPED observation over every edge in the run
# (rows=3 with one unrelated edge) and is left unchanged; unrelated
# reporting/audit edges (other traces) never affect the SCOPED
# comparison verdict or the comparison-failure diagnostics. Zero
# candidates, multiple candidates within one requested phase, equal
# instances or a correlation mismatch are clear mismatches (exit 1).

# fc_derive - derive ALL phase bindings for the full-capture mode from
# "$FC_DIR/requests.ndjson" (spec B.2.2b/e) and print the banner.
# Sets FC_<PHASE>_TRACE / FC_<PHASE>_SPAN / FC_<PHASE>_CORR for each
# phase of the mode. Any failure is unusable input: exit 2 with the
# original reason, never a mismatch and never a case-file fallback.
fc_derive() {
	local req="$FC_DIR/requests.ndjson"
	[ -f "$req" ] || fail_usage "full-capture mode: $req not found (a full-capture run must bind its phases from requests.ndjson; fixture IDs are never defaulted)"
	local phases_json expected_n
	case "$FC_MODE" in
	baseline)  phases_json='["healthy"]'; expected_n=1 ;;
	incident) phases_json='["healthy","outage","recovery"]'; expected_n=3 ;;
	unsampled) phases_json='["healthy","outage","recovery"]'; expected_n=3 ;;
	esac
	local out code
	# phase_bindings_all validates the actual ORDERED phase list
	# directly against the mode's expected array (a missing, extra,
	# reordered or duplicate phase is an explicit jq error), exactly one
	# matching request per phase, distinct trace IDs after ID validation,
	# and every ID/correlation inside jq BEFORE validated_tab_fields and
	# the literal join render anything. Backslashes stay byte-exact.
	# shellcheck disable=SC2016 # the jq program is single-quoted on purpose: the shell must not expand the jq variables
	out="$("$JQ" -r -L "$ORACLE_DIR" -s --argjson phases "$phases_json" \
		'include "ci-helpers"; phase_bindings_all(.; $phases) | .[] | validated_tab_fields | join("\t")' \
		"$req" 2>"$TMP/fc-derive.err")"
	code=$?
	if [ $code -ne 0 ]; then
		echo "check.sh: full-capture phase derivation failed (jq exit $code): $(bounded_first_line "$TMP/fc-derive.err")" >&2
		exit 2
	fi
	[ -n "$out" ] || fail_usage "full-capture mode: phase derivation emitted no bindings (a misconfigured jq wrapper prints nothing; not evidence)"
	local n=0 phase trace span corr extra
	while IFS=$'\t' read -r phase trace span corr extra; do
		n=$((n + 1))
		[ -z "$extra" ] || fail_usage "full-capture mode: malformed derivation line for phase '$phase' (expected exactly 4 tab-separated fields)"
		# Re-validate every rendered field in the shell too (defense
		# in depth behind the in-jq validation; a shifted or collapsed
		# field fails here, never silently binds).
		valid_trace "$trace" || fail_usage "full-capture mode: phase '$phase' derived a malformed trace ID"
		valid_span "$span" || fail_usage "full-capture mode: phase '$phase' derived a malformed request span ID"
		[ -n "$corr" ] || fail_usage "full-capture mode: phase '$phase' derived an empty correlation ID"
		case "$phase" in
		healthy)  FC_HEALTHY_TRACE="$trace"; FC_HEALTHY_SPAN="$span"; FC_HEALTHY_CORR="$corr" ;;
		outage)   FC_OUTAGE_TRACE="$trace"; FC_OUTAGE_SPAN="$span"; FC_OUTAGE_CORR="$corr" ;;
		recovery) FC_RECOVERY_TRACE="$trace"; FC_RECOVERY_SPAN="$span"; FC_RECOVERY_CORR="$corr" ;;
		*) fail_usage "full-capture mode: unexpected phase '$phase' in the derivation output" ;;
		esac
	done <<< "$out"
	[ "$n" -eq "$expected_n" ] || fail_usage "full-capture mode: phase derivation emitted $n bindings, expected $expected_n (a misconfigured jq wrapper prints nothing or too little; not evidence)"
	case "$FC_MODE" in
	baseline)
		[ -n "$FC_HEALTHY_TRACE" ] || fail_usage "full-capture mode: no 'healthy' phase binding derived" ;;
	incident|unsampled)
		[ -n "$FC_HEALTHY_TRACE" ] && [ -n "$FC_OUTAGE_TRACE" ] && [ -n "$FC_RECOVERY_TRACE" ] \
			|| fail_usage "full-capture mode: not all expected phase bindings derived" ;;
	esac
	echo "full-capture: mode '$FC_MODE' phase bindings (from requests.ndjson):"
	[ -z "$FC_HEALTHY_TRACE" ] || printf '  %-8s -> trace %s, request span %s, correlation %s\n' "healthy" "$FC_HEALTHY_TRACE" "$FC_HEALTHY_SPAN" "$FC_HEALTHY_CORR"
	[ -z "$FC_OUTAGE_TRACE" ] || printf '  %-8s -> trace %s, request span %s, correlation %s\n' "outage" "$FC_OUTAGE_TRACE" "$FC_OUTAGE_SPAN" "$FC_OUTAGE_CORR"
	[ -z "$FC_RECOVERY_TRACE" ] || printf '  %-8s -> trace %s, request span %s, correlation %s\n' "recovery" "$FC_RECOVERY_TRACE" "$FC_RECOVERY_SPAN" "$FC_RECOVERY_CORR"
}

# fc_mode_baseline - spec B.2.3 baseline set (the run carries exactly
# the healthy phase): the shared sampled-success checks and the
# error-log-links diagnostic.
fc_mode_baseline() {
	fc_phase_sampled_success healthy "$FC_HEALTHY_TRACE" "$FC_HEALTHY_CORR"
	run_query_diag "diagnostic/error-log-links" "$OO_SQL/error-log-links.sql" "$OO_RUN" "$TMP/links.jsonl"
}

# fc_phase_sampled_success PHASE TRACE CORR - the ONE shared success
# set for baseline healthy and incident healthy/recovery. Phase logs
# evidence stays first. The positive edge/correlation checks, a real
# logs-to-spans linked-log witness, and zero error logs/spans all must
# pass (verify.jq success: matched_logs > 0, error_log_count == 0 and
# error_spans == []). Outage and unsampled expectations stay separate.
fc_phase_sampled_success() {
	local phase="$1" trace="$2" corr="$3"
	run_phase_evidence "phase-evidence/$phase" "$OO_SQL/phase-logs-evidence.sql" "$OO_RUN" "$trace"
	run_assert "$phase/reporting-to-audit" nonempty "$OO_SQL/reporting-to-audit.sql" spans "$OO_RUN" \
		--text "$trace"
	run_assert "$phase/cross-service-edge" nonempty "$OO_SQL/cross-service-edge.sql" spans "$OO_RUN" \
		--text "$trace"
	run_assert "$phase/correlation-match" nonempty "$OO_SQL/correlation-match.sql" spans "$OO_RUN" \
		--text "$trace" --text "$corr"
	run_assert_text "$phase/linked-logs" nonempty "$FC_SQL_PHASE_LINKED_LOGS" logs,spans "$OO_RUN" \
		--text "$trace"
	fc_phase_zero_errors "$phase" "$trace"
}

# fc_phase_zero_errors PHASE TRACE - zero error logs (sev_num >= 17)
# and zero error spans (status ERROR) on a sampled-success phase trace.
# The shared success function calls this exactly once per phase.
fc_phase_zero_errors() {
	local phase="$1" trace="$2"
	run_assert_text "$phase/error-logs" empty "$FC_SQL_PHASE_ERROR_LOGS" logs "$OO_RUN" \
		--text "$trace"
	run_assert_text "$phase/error-spans" empty "$FC_SQL_PHASE_ERROR_SPANS" spans "$OO_RUN" \
		--text "$trace"
}

# fc_mode_incident - spec B.2.3 incident set: healthy and recovery use
# the ONE shared sampled-success function; outage = the CURRENT
# live-mode set (probe B-1: phase evidence + 3 witnesses + 3
# negatives); recovery additionally has the D-2(b) instance-change
# comparison vs the healthy phase.
fc_mode_incident() {
	fc_phase_sampled_success healthy "$FC_HEALTHY_TRACE" "$FC_HEALTHY_CORR"

	run_phase_evidence "phase-evidence/outage" "$OO_SQL/phase-logs-evidence.sql" "$OO_RUN" "$FC_OUTAGE_TRACE"
	run_assert "witness/outage-server" nonempty "$OO_SQL/outage-server-witness.sql" spans "$OO_RUN" \
		--text "$FC_OUTAGE_TRACE" --text "$FC_OUTAGE_SPAN"
	run_assert "witness/outage-buildreport" nonempty "$OO_SQL/outage-buildreport-witness.sql" spans "$OO_RUN" \
		--text "$FC_OUTAGE_TRACE"
	run_assert "witness/outage-audit-link" nonempty "$OO_SQL/outage-audit-link-witness.sql" logs,spans "$OO_RUN" \
		--text "$FC_OUTAGE_TRACE"
	run_assert "negative/outage-cross-service-edge" empty "$OO_SQL/cross-service-edge.sql" spans "$OO_RUN" \
		--text "$FC_OUTAGE_TRACE"
	run_assert "negative/outage-server-status" empty "$OO_SQL/outage-server-status.sql" spans "$OO_RUN" \
		--text "$FC_OUTAGE_TRACE"
	run_assert "negative/outage-reporting-to-audit" empty "$OO_SQL/reporting-to-audit.sql" spans "$OO_RUN" \
		--text "$FC_OUTAGE_TRACE"

	fc_phase_sampled_success recovery "$FC_RECOVERY_TRACE" "$FC_RECOVERY_CORR"
	fc_instance_change

	run_query_diag "diagnostic/error-log-links" "$OO_SQL/error-log-links.sql" "$OO_RUN" "$TMP/links.jsonl"
}

# fc_instance_change - the spec D-2(b) instance-change control: the
# UNBOUND instance-change-unbound.sql query returns every reporting
# CLIENT -> audit SERVER edge in the run; the jq comparison (oracle/
# instance-change-compare.jq) over the output ROW VALUES first filters
# the rows to the healthy and recovery request traces, then asserts
# exactly one candidate edge per requested phase, that the two audit
# instance values DIFFER, and that each compared row's correlation
# matches its trace's requests.ndjson correlation_id. Scope discipline
# (review 5 final, doc/18 ISSUE 58): the run_query_diag rows=N line is
# the UNSCOPED query observation - the global count over every edge in
# the run, unrelated ones included (rows=3 with one unrelated edge) -
# and stays unchanged; unrelated edges are ignored only by the SCOPED
# comparison verdict and the comparison-failure diagnostics (review 5
# R5). The comparison never resolves columns through the metadata
# header (doc/18 ISSUE 46: duplicate span_id labels).
fc_instance_change() {
	local out="$TMP/instance-change.jsonl"
	if run_query_diag "recovery/instance-change(query)" "$OO_SQL/instance-change-unbound.sql" "$OO_RUN" "$out"; then
		local hout hcode
		hout="$("$JQ" -en -L "$ORACLE_DIR" \
			--slurpfile rows "$out" \
			--arg htrace "$FC_HEALTHY_TRACE" --arg hcorr "$FC_HEALTHY_CORR" \
			--arg rtrace "$FC_RECOVERY_TRACE" --arg rcorr "$FC_RECOVERY_CORR" \
			-f "$ORACLE_DIR/instance-change-compare.jq" 2>"$TMP/instance-change.err")"
		hcode=$?
		case "$hcode" in
		0)
			# Review 4 R4: exit 0 must carry the LITERAL true
			# comparison output (a misconfigured wrapper that prints
			# nothing is not evidence).
			if [ "$hout" = "true" ]; then
				ok "recovery/instance-change" "audit-instance-changed=true"
			else
				error "recovery/instance-change" "harness exit 0 without the literal true comparison output (a misconfigured jq wrapper prints no comparison result; not evidence)"
			fi ;;
		1)
			# Review 5 final (doc/18 ISSUE 57): exit 1 is a
			# well-formed mismatch ONLY when stdout is nonempty
			# comparison-failure output - at least one reason line
			# and a final line that is exactly the boolean false
			# (the JSON literal, never the quoted string "false").
			# Missing output, a bare false with no reason, a quoted
			# "false" or any other malformed failure output is
			# unusable evidence: record ERROR (final exit 2),
			# never a mismatch.
			if [ -n "$hout" ] &&
				[ "$(printf '%s\n' "$hout" | tail -n 1)" = "false" ] &&
				[ -n "$(printf '%s\n' "$hout" | head -n -1)" ]; then
				# Bounded compared-cell detail (bounded validated
				# compared cells only, byte-bounded lines, at most
				# 12 lines; doc/18 ISSUE 59).
				mismatch "recovery/instance-change" "instance-change comparison failed:"
				printf '%s\n' "$hout" | head -n 12 | cut -c1-200 | sed 's/^/    /'
			else
				error "recovery/instance-change" "harness exit 1 without well-formed comparison-failure output (want nonempty output with a reason line and a final line exactly the boolean false; a misconfigured jq wrapper is not evidence): $(bounded_first_line "$TMP/instance-change.err")"
			fi ;;
		5)
			error "recovery/instance-change" "harness validation error (jq exit 5 -> 2): $(bounded_first_line "$TMP/instance-change.err")" ;;
		*)
			error "recovery/instance-change" "harness exit=$hcode: $(bounded_first_line "$TMP/instance-change.err")" ;;
		esac
	else
		error "recovery/instance-change" "skipped: the query output failed its status check (partial output is never evidence)"
	fi
}

# fc_unsampled_phase PHASE TRACE - the spec section C per-phase
# shapes: positive phase logs (C-3) and the zero-span query under
# --require logs (C-2). NEVER --require spans (C-1: unusable evidence
# on this run, exit 2).
fc_unsampled_phase() {
	local phase="$1" trace="$2"
	run_phase_evidence "phase-evidence/$phase" "$OO_SQL/phase-logs-evidence.sql" "$OO_RUN" "$trace"
	run_assert_text "$phase/spans-empty" empty "$FC_SQL_PHASE_SPANS" logs "$OO_RUN" \
		--text "$trace"
}

# fc_mode_unsampled - spec B.2.3 + section C unsampled set: per phase
# the positive phase logs and the zero-span query (--require logs,
# never --require spans), the outage error logs with sev_num >= 17
# (C-4) and the C-5 both-flowing-signals shape. Review 5 R5: the C-4
# error-log witness is EXISTENTIAL nonempty on supplied runs - the
# intact capture observes rows=4, but a valid fresh variation (for
# example duplicated error logs) is not rejected merely because the
# global count changed; zero witnesses remain a mismatch (exit 1).
fc_mode_unsampled() {
	fc_unsampled_phase healthy "$FC_HEALTHY_TRACE"
	fc_unsampled_phase outage "$FC_OUTAGE_TRACE"
	fc_unsampled_phase recovery "$FC_RECOVERY_TRACE"
	run_assert_text "outage/error-logs" nonempty "$FC_SQL_PHASE_ERROR_LOGS" logs "$OO_RUN" \
		--text "$FC_OUTAGE_TRACE"
	run_assert_text "outage/spans-empty-both-signals" empty "$FC_SQL_PHASE_SPANS_TRACE" logs,metrics "$OO_RUN" \
		--text "$FC_OUTAGE_TRACE"
}

# ---------------------------------------------------------------------------
# PetClinic full-capture raw-capture method type gate (review 5 R8)
# ---------------------------------------------------------------------------
# pc_raw_method_types_gate - the RAW-CAPTURE type validation that runs
# BEFORE any check when --full-capture-petclinic selected the /oups
# trio (PC_TRIO=1). The trio SQL filters the /oups SERVER population
# with attr('http.request.method') IS NOT NULL while the upstream
# dashboard and the independent oracle filter with jq TRUTHINESS; the
# two agree exactly on the domain where a present non-null method is a
# JSON string. A present non-null non-string method (boolean, number,
# array, object) on a petclinic SERVER span on route /oups is therefore
# UNUSABLE INPUT: the gate exits 2 before any check runs, with a
# bounded generic diagnostic and no raw value echo - never a mismatch
# and never acceptable SQL parity. Missing/null methods remain absent
# (excluded by both engines); the literal string "false" is valid and
# stays included by both. Other routes, and every mode without the
# trio, keep their existing behavior.
#
# The gate streams the raw span rows from zstd -dc through the exact
# production validator (oracle/petclinic-method-types.jq), checks BOTH
# pipeline statuses (PIPESTATUS - the pipefail equivalent, so a zstd
# failure can never read as an empty valid capture) and requires the
# LITERAL true output, so a misconfigured jq wrapper that prints
# nothing cannot pass (review 4 R4 discipline). Memory stays bounded:
# the validator collects only the violation count.
pc_raw_method_types_gate() {
	local spans="$PC_RUN/spans.ndjson.zst"
	[ -f "$spans" ] || fail_usage "PetClinic full-capture: $spans not found (the /oups trio raw-capture validation reads the raw span capture; a run without it is unusable input)"
	command -v "$ZSTD" >/dev/null 2>&1 || fail_usage "zstd not found (set ZSTD to its path): the --full-capture-petclinic raw-capture method type validation needs it (default, --live, --list and --pc-run modes never invoke zstd)"
	local zerr="$TMP/pc-method-types.zstd.err"
	local jerr="$TMP/pc-method-types.jq.err"
	local out="$TMP/pc-method-types.out"
	local -a pst
	"$ZSTD" -dc -- "$spans" 2>"$zerr" \
		| "$JQ" -en -f "$ORACLE_DIR/petclinic-method-types.jq" >"$out" 2>"$jerr"
	# Capture BOTH pipeline statuses immediately, before any other
	# command can reset PIPESTATUS.
	pst=("${PIPESTATUS[@]}")
	if [ "${pst[0]}" -ne 0 ]; then
		echo "check.sh: PetClinic full-capture: zstd -dc failed on the raw span capture (exit ${pst[0]}): $(bounded_first_line "$zerr")" >&2
		exit 2
	fi
	if [ "${pst[1]}" -ne 0 ]; then
		# The validator's own message is bounded and generic (a
		# violation count, never a raw value); bounded_first_line
		# caps whatever a misconfigured wrapper printed.
		echo "check.sh: PetClinic full-capture: raw-capture method type validation failed (jq exit ${pst[1]}): $(bounded_first_line "$jerr")" >&2
		exit 2
	fi
	if [ "$(cat "$out")" != "true" ]; then
		echo "check.sh: PetClinic full-capture: raw-capture method type validation did not print the literal true (a misconfigured jq wrapper prints no verdict; not evidence)" >&2
		exit 2
	fi
}

# ---------------------------------------------------------------------------
# private workspace
# ---------------------------------------------------------------------------
TMP="$(mktemp -d "${TMPDIR:-/tmp}/ci-parity.XXXXXX")" || fail_usage "mktemp failed"
trap 'rm -rf "$TMP"' EXIT

if [ "$LIVE" -eq 1 ]; then
	# Resolve BEFORE live_derive looks up requests.ndjson and before
	# any command receives the directory (review 4 R1). The status is
	# checked here in the main shell, and the original operand is kept
	# for the diagnostic (the assignment overwrites the variable).
	live_raw="$LIVE_DIR"
	if ! LIVE_DIR="$(resolve_run_dir "$live_raw")"; then
		fail_usage "live run directory: cannot resolve the run directory physically: $live_raw (every component must exist and be searchable; symlinks are followed before \"..\" is applied)"
	fi
	OO_RUN="$LIVE_DIR"
	live_derive
else
	# The case file binds the fixture-mode OpenObserve phases; a
	# full-capture OpenObserve run NEVER reads it (spec B.2.2b: the
	# phase IDs come from the run's own requests.ndjson).
	[ "$FC" -eq 1 ] || load_cases

	# PetClinic run selection: --full-capture-petclinic overrides the
	# run directory like --pc-run and additionally enables the three
	# unbound /oups trio checks (PC_TRIO, set during validation).
	if [ "$FC_PC_SET" -eq 1 ]; then
		pc_raw="$FC_PC_DIR"
	else
		pc_raw="$PC_RUN"
	fi
	if ! PC_RUN="$(resolve_run_dir "$pc_raw")"; then
		fail_usage "PetClinic run directory: cannot resolve the run directory physically: $pc_raw (every component must exist and be searchable; symlinks are followed before \"..\" is applied)"
	fi

	# Review 5 R8: with the /oups trio selected, the raw-capture
	# method type gate runs HERE - after the run directory is
	# resolved, before fc_derive and before ANY check of either
	# section - so unusable method input exits 2 before any check
	# output exists. Modes without the trio never reach this gate.
	if [ "$PC_TRIO" -eq 1 ]; then
		pc_raw_method_types_gate
	fi

	# OpenObserve run selection: --full-capture overrides the run
	# directory like --oo-run and derives ALL phase bindings from the
	# run's requests.ndjson (spec B.2.2b/e).
	if [ "$FC" -eq 1 ]; then
		fc_raw="$FC_DIR"
		if ! FC_DIR="$(resolve_run_dir "$fc_raw")"; then
			fail_usage "full-capture run directory: cannot resolve the run directory physically: $fc_raw (every component must exist and be searchable; symlinks are followed before \"..\" is applied)"
		fi
		OO_RUN="$FC_DIR"
		fc_derive
	else
		oo_raw="$OO_RUN"
		if ! OO_RUN="$(resolve_run_dir "$oo_raw")"; then
			fail_usage "OpenObserve run directory: cannot resolve the run directory physically: $oo_raw (every component must exist and be searchable; symlinks are followed before \"..\" is applied)"
		fi
	fi
fi

# ---------------------------------------------------------------------------
# result accumulation
# ---------------------------------------------------------------------------
N_OK=0
N_MISMATCH=0
N_ERROR=0

ok() { # name rows
	N_OK=$((N_OK + 1))
	echo "ok       $1 rows=$2"
}
mismatch() { # name detail
	N_MISMATCH=$((N_MISMATCH + 1))
	echo "MISMATCH $1 $2"
}
error() { # name detail
	N_ERROR=$((N_ERROR + 1))
	echo "ERROR    $1 $2"
}

# safe_name maps a check name to a filename-safe token (check names
# contain '/' and parentheses, which must not become directories).
safe_name() {
	printf '%s' "$1" | tr '/()' '___'
}

# run_assert_core NAME EXPECT WANTROWS SRCFLAG SRCVALUE REQUIRE_CSV RUN_DIR [bind flags...]
# Runs one assert, prints the named result, and returns 0 (ok),
# 1 (mismatch) or 2 (error) for the caller to accumulate. WANTROWS is
# "-" for no exact pin or a canonical decimal string: exit 0 with a
# different row count is then a MISMATCH (well-formed evidence not
# matching the pinned expectation), never a pass. SRCFLAG is -f (SQL
# file) or -e (inline SQL text - the spec section C shapes).
run_assert_core() {
	local name="$1" expect="$2" want="$3" srcflag="$4" srcval="$5" reqs="$6" run="$7"
	shift 7
	local errf sumerrf
	errf="$TMP/$(safe_name "$name").err"
	sumerrf="$TMP/$(safe_name "$name").summary.err"
	local args=(assert "--$expect")
	local r
	OLD_IFS="$IFS"; IFS=','
	for r in $reqs; do args+=(--require "$r"); done
	IFS="$OLD_IFS"
	# "--" terminates the flags so the RUN directory is always the
	# operand, never a flag (review 3 R2: a directory named --help
	# must not reach the CLI in flag position).
	args+=("$@" "$srcflag" "$srcval" -- "$run")
	local out code rows
	out="$("$DTEL_SQL" "${args[@]}" 2>"$errf")"
	code=$?
	# The command status is checked FIRST: only exit 0 (expectation
	# met) and exit 1 (well-formed mismatch) carry a summary; any
	# other status is an error regardless of what was printed.
	case "$code" in
	0|1) ;;
	*)
		error "$name" "exit=$code $(bounded_first_line "$errf")"
		return 2 ;;
	esac
	# Exit 0/1 must carry exactly one consistent JSON summary;
	# missing, extra or inconsistent output maps to 2 (review 3 R2).
	if ! rows="$(printf '%s' "$out" | summarize_assert "$expect" "$code" 2>"$sumerrf")"; then
		error "$name" "invalid assert output (exit $code): $(bounded_first_line "$sumerrf")"
		return 2
	fi
	case "$code" in
	0)
		if [ "$want" != "-" ] && [ "$rows" != "$want" ]; then
			mismatch "$name" "expected rows=$want got rows=$rows (pinned row count; well-formed evidence not matching the expectation)"
			return 1
		fi
		ok "$name" "$rows"
		return 0 ;;
	1) mismatch "$name" "expected=$expect rows=$rows (well-formed request lacking its expectation)"; return 1 ;;
	esac
}

# run_assert NAME EXPECT SQLFILE REQUIRE_CSV RUN_DIR [bind flags...]
run_assert() {
	local name="$1" expect="$2" sql="$3" reqs="$4" run="$5"
	shift 5
	run_assert_core "$name" "$expect" - -f "$sql" "$reqs" "$run" "$@"
}

# run_assert_text NAME EXPECT SQLTEXT REQUIRE_CSV RUN_DIR [bind flags...]
# Inline SQL text (-e) variant - the spec section C invocation shapes.
run_assert_text() {
	local name="$1" expect="$2" text="$3" reqs="$4" run="$5"
	shift 5
	run_assert_core "$name" "$expect" - -e "$text" "$reqs" "$run" "$@"
}

# run_assert_rows NAME EXPECT WANTROWS SQLFILE REQUIRE_CSV RUN_DIR [bind flags...]
# run_assert with an exact row-count pin. Review 5 R5: after the
# supplied-run contract became existential, the only remaining callers
# are the two /oups empty checks, whose --empty expectation already IS
# the zero pin; the inline-SQL exact-pin variant has no caller left and
# was removed with this wave.
run_assert_rows() {
	local name="$1" expect="$2" want="$3" sql="$4" reqs="$5" run="$6"
	shift 6
	run_assert_core "$name" "$expect" "$want" -f "$sql" "$reqs" "$run" "$@"
}

# run_phase_evidence NAME SQLFILE RUN_DIR TRACE
# The phase-evidence check: zero rows means the phase is MISSING -
# unusable input (2), not a mismatch (1).
run_phase_evidence() {
	local name="$1" sql="$2" run="$3" trace="$4"
	local errf sumerrf
	errf="$TMP/$(safe_name "$name").err"
	sumerrf="$TMP/$(safe_name "$name").summary.err"
	local out code rows
	out="$("$DTEL_SQL" assert --nonempty --require logs --text "$trace" -f "$sql" -- "$run" 2>"$errf")"
	code=$?
	case "$code" in
	0|1) ;;
	*)
		error "$name" "exit=$code $(bounded_first_line "$errf")"
		return 2 ;;
	esac
	if ! rows="$(printf '%s' "$out" | summarize_assert nonempty "$code" 2>"$sumerrf")"; then
		error "$name" "invalid assert output (exit $code): $(bounded_first_line "$sumerrf")"
		return 2
	fi
	if [ "$code" -eq 0 ]; then
		ok "$name" "$rows"
		return 0
	fi
	# Exit 1 with a consistent summary: the phase trace has no logs.
	error "$name" "phase trace $trace has no logs: missing phase is unusable input (exit 2), not a mismatch"
	return 2
}

# run_query_diag NAME SQLFILE RUN_DIR OUTFILE [bind flags...]
# A diagnostic query: the exit status is checked FIRST and the output
# validated BEFORE counting; a partial or malformed output is never
# evidence (nonzero exit or invalid shape -> error, the output file is
# not used).
run_query_diag() {
	local name="$1" sql="$2" run="$3" out="$4"
	shift 4
	local errf valerrf
	errf="$TMP/$(safe_name "$name").err"
	valerrf="$TMP/$(safe_name "$name").validate.err"
	local code rows
	# "--" before RUN: a run directory whose name starts with '-' is
	# the operand, never a flag (review 3 R2).
	"$DTEL_SQL" query "$@" -f "$sql" -- "$run" >"$out" 2>"$errf"
	code=$?
	if [ $code -ne 0 ]; then
		error "$name" "query exit=$code (partial output is not evidence): $(bounded_first_line "$errf")"
		rm -f "$out"
		return 2
	fi
	# Exit 0 must still be a well-formed query result: the metadata
	# header and well-formed rows, validated streaming BEFORE
	# counting (review 3 R2).
	if ! rows="$(validate_query_output "$out" 2>"$valerrf")"; then
		error "$name" "invalid query output (exit 0 but not a well-formed result): $(bounded_first_line "$valerrf")"
		rm -f "$out"
		return 2
	fi
	echo "diag     $name rows=$rows"
	N_OK=$((N_OK + 1))
	return 0
}

# bound_keys JSONFILE FIELD MAX
# Prints at most MAX IDs from the compared-keys list, then the total
# and the omission count ONCE after the list (review 3 R5: the
# omission count was previously emitted once per displayed key). IDs
# only - never bodies; every compared ID was validated by two-hop.jq
# before this list is rendered.
bound_keys() {
	local file="$1" field="$2" max="$3"
	# shellcheck disable=SC2016 # the jq program is single-quoted on purpose: the shell must not expand $f, $max or the jq variables
	"$JQ" -r --arg f "$field" --argjson max "$max" '
		.[$f] as $ks
		| ($ks | length) as $total
		| (($ks[:$max][] | (.trace_id // "null") + "/" + ((.parent_id // .repository_span_id // .span_id) // "null")),
		   (if $total > $max then "... and \($total - $max) more (total \($total))" else empty end))
	' "$file" 2>/dev/null
}

# ---------------------------------------------------------------------------
# PetClinic section (fixture mode only; a live OpenObserve run has no
# PetClinic checks)
# ---------------------------------------------------------------------------
if [ "$LIVE" -eq 0 ]; then
echo "== PetClinic (run: $PC_RUN) =="
PC_WSQL="$SQL_DIR/petclinic/failed-pet-write.sql"
PC_PSQL="$SQL_DIR/petclinic/registration-parent.sql"

run_assert "petclinic/failed-pet-write" nonempty "$PC_WSQL" spans "$PC_RUN"
run_assert "petclinic/registration-parent" nonempty "$PC_PSQL" spans "$PC_RUN"

# The two-hop harness: capture both query outputs privately and check
# their individual statuses BEFORE invoking two-hop.jq.
PC_WOUT="$TMP/writes.jsonl"
PC_POUT="$TMP/parents.jsonl"
pc_queries_ok=1
run_query_diag "petclinic/failed-pet-write(query)" "$PC_WSQL" "$PC_RUN" "$PC_WOUT" || pc_queries_ok=0
run_query_diag "petclinic/registration-parent(query)" "$PC_PSQL" "$PC_RUN" "$PC_POUT" || pc_queries_ok=0

if [ "$pc_queries_ok" -eq 1 ]; then
	# -L with the ABSOLUTE oracle directory is REQUIRED (ISSUE 32):
	# two-hop.jq includes ci-helpers.jq for the single strict_id
	# definition, and jq 1.8.2 resolves include only via -L or the
	# caller CWD (JQ_LIBRARY_PATH is not honored).
	hout="$("$JQ" -en -L "$ORACLE_DIR" --slurpfile writes "$PC_WOUT" --slurpfile parents "$PC_POUT" \
		-f "$ORACLE_DIR/two-hop.jq" 2>"$TMP/two-hop.err")"
	hcode=$?
	case "$hcode" in
	0)
		# Review 4 R4: exit 0 must carry the LITERAL true comparison
		# output. A misconfigured wrapper that prints nothing and
		# exits 0 (JQ=/bin/true) used to pass as shared-key=true
		# despite there being no comparison output at all.
		if [ "$hout" = "true" ]; then
			ok "petclinic/two-hop" "shared-key=true"
		else
			error "petclinic/two-hop" "harness exit 0 without the literal true comparison output (a misconfigured jq wrapper prints no comparison result; not evidence)"
		fi ;;
	1)
		# Bounded compared-key lists (IDs only), with totals and
		# omissions; the trailing `false` line is not printed.
		printf '%s\n' "$hout" | head -n -1 >"$TMP/two-hop-keys.json"
		mismatch "petclinic/two-hop" "no shared (trace_id, repository span_id):"
		echo "  writes keys:";  bound_keys "$TMP/two-hop-keys.json" writes_keys 8 | sed 's/^/    /'
		echo "  parents keys:"; bound_keys "$TMP/two-hop-keys.json" parents_keys 8 | sed 's/^/    /' ;;
	5)
		error "petclinic/two-hop" "harness validation error (jq exit 5 -> 2): $(bounded_first_line "$TMP/two-hop.err")" ;;
	*)
		error "petclinic/two-hop" "harness exit=$hcode: $(bounded_first_line "$TMP/two-hop.err")" ;;
	esac
else
	error "petclinic/two-hop" "skipped: a query output failed its status check (partial output is never evidence)"
fi

# The doc/17 /oups trio (spec section A / B.2.5) as three UNBOUND
# route-scan checks - opt-in via --full-capture-petclinic only. No ?
# placeholders: they scan by route, and marker-based phase binding is
# NOT spec'd (the verified data gap binds zero signal rows). Review 5
# R5 (portable supplied runs): too-few-crashes and wrong-crash-status
# keep their exact zero-row semantics (an --empty expectation IS the
# zero pin), while linked-crash-log is an EXISTENTIAL nonempty
# witness - the intact capture observes rows=2, but a valid fresh
# variation that still has at least one linked error witness (for
# example one of the two witnesses removed) is not rejected merely
# because the global count changed; zero witnesses remain a mismatch
# (exit 1). The frozen direct/prepared and CLI tests keep their exact
# row-count/value pins on the intact captures.
if [ "$PC_TRIO" -eq 1 ]; then
	run_assert_rows "petclinic/too-few-crashes" empty 0 "$SQL_DIR/petclinic/too-few-crashes.sql" spans "$PC_RUN"
	run_assert_rows "petclinic/wrong-crash-status" empty 0 "$SQL_DIR/petclinic/wrong-crash-status.sql" spans "$PC_RUN"
	run_assert "petclinic/linked-crash-log" nonempty "$SQL_DIR/petclinic/linked-crash-log.sql" spans,logs "$PC_RUN"
fi
fi # fixture-mode PetClinic section

# ---------------------------------------------------------------------------
# OpenObserve section
# ---------------------------------------------------------------------------
if [ "$FC" -eq 1 ]; then
	echo "== OpenObserve full-capture (run: $OO_RUN, mode: $FC_MODE) =="
else
	echo "== OpenObserve (run: $OO_RUN) =="
fi
OO_SQL="$SQL_DIR/openobserve"

if [ "$FC" -eq 1 ]; then
	# The full-capture mode matrix (spec B.2.3 + section C). The phase
	# bindings were derived from requests.ndjson during mode selection
	# (fc_derive); the expectation set is selected by --mode.
	case "$FC_MODE" in
	baseline)  fc_mode_baseline ;;
	incident) fc_mode_incident ;;
	unsampled) fc_mode_unsampled ;;
	esac
else
	# Phase evidence first: a missing phase is unusable input (2).
	run_phase_evidence "phase-evidence/outage" "$OO_SQL/phase-logs-evidence.sql" "$OO_RUN" "$OUTAGE_TRACE"

	# R3 positive witnesses, bound to the same phase as the negatives.
	if [ -n "$OUTAGE_SPAN" ]; then
		run_assert "witness/outage-server" nonempty "$OO_SQL/outage-server-witness.sql" spans "$OO_RUN" \
			--text "$OUTAGE_TRACE" --text "$OUTAGE_SPAN"
	else
		error "witness/outage-server" "no recorded request span ID bound (unusable input)"
	fi
	run_assert "witness/outage-buildreport" nonempty "$OO_SQL/outage-buildreport-witness.sql" spans "$OO_RUN" \
		--text "$OUTAGE_TRACE"
	run_assert "witness/outage-audit-link" nonempty "$OO_SQL/outage-audit-link-witness.sql" logs,spans "$OO_RUN" \
		--text "$OUTAGE_TRACE"

	# The negatives, bound to the outage phase.
	run_assert "negative/cross-service-edge" empty "$OO_SQL/cross-service-edge.sql" spans "$OO_RUN" \
		--text "$OUTAGE_TRACE"
	run_assert "negative/outage-server-status" empty "$OO_SQL/outage-server-status.sql" spans "$OO_RUN" \
		--text "$OUTAGE_TRACE"
	run_assert "negative/reporting-to-audit" empty "$OO_SQL/reporting-to-audit.sql" spans "$OO_RUN" \
		--text "$OUTAGE_TRACE"

	# Positive controls on the healthy trace (fixture mode only): the same
	# queries must see rows there, so the outage emptiness is meaningful.
	if [ -n "$HEALTHY_TRACE" ]; then
		run_assert "control/reporting-to-audit(healthy)" nonempty "$OO_SQL/reporting-to-audit.sql" spans "$OO_RUN" \
			--text "$HEALTHY_TRACE"
		run_assert "control/cross-service-edge(healthy)" nonempty "$OO_SQL/cross-service-edge.sql" spans "$OO_RUN" \
			--text "$HEALTHY_TRACE"
	fi

	# The all-links diagnostic (unscoped; its scoped R3 companion is the
	# audit-link witness above).
	run_query_diag "diagnostic/error-log-links" "$OO_SQL/error-log-links.sql" "$OO_RUN" "$TMP/links.jsonl"
fi

# ---------------------------------------------------------------------------
# final status
# ---------------------------------------------------------------------------
echo "== summary: $N_OK ok, $N_MISMATCH mismatch, $N_ERROR error =="
if [ "$N_ERROR" -gt 0 ]; then
	echo "final: ERROR (exit 2)"
	exit 2
elif [ "$N_MISMATCH" -gt 0 ]; then
	echo "final: MISMATCH (exit 1)"
	exit 1
else
	echo "final: PASS (exit 0)"
	exit 0
fi
