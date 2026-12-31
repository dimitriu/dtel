package dtelsql

import (
	"database/sql/driver"
	"errors"
	"fmt"
)

// ErrUnsupported marks queries outside the supported SQL subset. The
// error message names the feature:
// "dtelsql: unsupported feature: JOIN" (doc/00-synthesis.md sec 2.3).
var ErrUnsupported = errors.New("dtelsql: unsupported feature")

// unsupportedf builds an ErrUnsupported error naming the feature.
func unsupportedf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrUnsupported, fmt.Sprintf(format, args...))
}

// source is one bound FROM source (card 26, doc/13-join-proposal.md
// implementation sketch 1): the canonical table name, the visible
// name (the AS alias when one is present, otherwise the table name -
// lowercased, because names compare case-insensitively like the
// existing column lookup; an alias hides the original table name) and
// the table definition. Sources are ordered by slot: slot 0 is the
// left (or single) source, slot 1 the right join source.
type source struct {
	table   string
	visible string
	td      tableDef
	// aliased records that the leaf carried an EXPLICIT alias (with or
	// without AS), as opposed to inheriting the table name as its
	// visible name (card 34, R12). The self-join rule requires one
	// explicit alias PER LEAF; comparing final visible spellings is
	// lossy ("spans AS spans" is explicit although its visible name
	// equals the table name, and a bare "spans" leaf is not explicit
	// although its visible name differs from an aliased partner's).
	aliased bool
}

// ref is one bound column reference (card 26): the source slot it
// resolves to, the canonical column name and the column metadata
// copied from the bound source's schema (global table definitions are
// never modified). Compiled value closures capture the ref; card 27
// routes them through the candidate input's value(ref) accessor, and
// card 28 validates the LEAD-A2 key whitelist over the ON refs.
type ref struct {
	side int    // 0 left or single, 1 right
	name string // canonical column name
	def  columnDef
}

// keyPair is one bound ON equality (card 26), normalized so left is
// always the side-0 reference and right the side-1 reference,
// regardless of the written orientation.
type keyPair struct {
	left, right ref
}

// joinSpec is the bound form of one JOIN (card 26): the LEFT/OUTER
// flag and the normalized ON key equalities. A nil *joinSpec on the
// plan describes today's single-source scan. Since card 28 the keys
// are additionally validated against the LEAD-A2 whitelist at Prepare
// (parser.go validateJoinKeys) and normalized trace-first: keys[0] is
// the trace_id equality, keys[1] the span_id/parent_id equality, so
// execution (join.go) can rely on that order.
type joinSpec struct {
	leftOuter bool
	keys      []keyPair
}

// plan is the executed form of one query: what to scan, which columns
// to project, and how to filter, order and limit. planQuery builds it
// from the vitess sqlparser AST whitelist (parser.go, card 8);
// execution lives in exec.go and rows.go.
type plan struct {
	table   string     // left (or single) source's canonical table
	sources []source   // bound FROM sources in slot order (card 26)
	join    *joinSpec  // nil for a plain single-source scan (card 26)
	columns []string   // projected output labels, in order
	proj    []projTerm // compiled projection, parallel to columns
	limit   int64      // LIMIT n; -1 means no LIMIT
	// limitArg is the 1-based ordinal of the ? placeholder feeding
	// LIMIT, or 0 when LIMIT is a literal or absent.
	limitArg int
	bindVars int         // number of ? placeholders in the query
	where    predicate   // nil means no WHERE
	orderBy  []orderTerm // nil means no ORDER BY
	// group is the aggregation plan (card 32, doc/16-aggregation-
	// proposal.md): non-nil when the query has grouping work (GROUP
	// BY, HAVING, or an aggregate expression in SELECT or ORDER BY).
	// Nil keeps the existing streaming/ordered scan path byte-identical.
	group *groupPlan
	// numRoots are the roots of every compiled arithmetic tree of
	// this query (card 38, doc/21 feature 2: binary + - * / in
	// SELECT, WHERE, HAVING and ORDER BY). exec.go resolves each
	// root's variable operand types bottom up from the normalized
	// arguments into one per-execution slice before the scan opens,
	// so invalid binds are rejected even with no output; numNodes is
	// the plan-wide dense node count (compiler.numSeq) sizing that
	// slice (review 3 R6: one slice of numNodes per execution,
	// indexed directly by node id).
	numRoots []*numExpr
	numNodes int
}

// projKind classifies one compiled projection term (card 32). The
// zero value keeps every pre-card-32 construction site valid.
type projKind int

const (
	projPlain     projKind = iota // plain column reference (phase 1)
	projLookup                    // attribute lookup (phase 1)
	projGroupKey                  // card 32: finalized group key slot (phase 2)
	projAggResult                 // card 32: finalized aggregate result slot (phase 2)
	projConst                     // card 32: literal or ? constant (both phases)
	projArith                     // card 38: arithmetic expression tree (both phases)
)

// projTerm is one compiled projection column (card 30): a plain column
// reference or an attribute lookup. The label is the output column name
// (the canonical column name for a plain ref, the generated label for
// a lookup - kept separate from the lookup identity, doc/14); def is
// the column metadata fixed at Prepare; eval computes the value per
// row. Plain refs keep the fast path through record.column and carry
// their bound ref (card 26) for card 27's candidate routing.
//
// Card 32: in an aggregate query the projection terms are phase-2
// expressions over the finalized group (kind projGroupKey,
// projAggResult or projConst); their eval closures read the group
// slots through evalCtx.cur and ignore the candidate input.
type projTerm struct {
	label  string
	def    columnDef
	eval   valueExpr
	column string   // canonical column name for a plain ref; "" for a lookup
	ref    ref      // the bound reference for a plain ref (card 26); zero for a lookup
	lookup *lookup  // non-nil for an attribute lookup
	kind   projKind // card 32: term classification (zero = projPlain)
	slot   int      // card 32: group key or aggregate result slot for phase-2 terms
	// bindOrd is the 1-based ordinal of the ? placeholder this term
	// projects, or 0 when the term is not a placeholder (card 35,
	// R4). A projected placeholder carries no type at Prepare
	// (constDef leaves dbType empty), so execute specializes the
	// COPIED Rows.defs from the normalized arguments using this
	// ordinal - the shared plan is never mutated and every execution
	// of a prepared statement sees its own result types.
	bindOrd int
	// numRoot is the root of this term's arithmetic tree (card 38),
	// or nil for every other term kind. execute specializes the
	// COPIED Rows.defs dbType from the execution's resolved root
	// kind (the card-35 R4 mechanism applied to computed columns),
	// so concurrent uses of one prepared statement with --int and
	// --double equivalents see their own result types.
	numRoot *numExpr
}

// addPlainColumn appends one bound plain column reference to the
// projection. The output label is the plain canonical column name, so
// a join projection can carry duplicate labels (LEAD-A4); clients scan
// by ordinal.
func (p *plan) addPlainColumn(r ref) {
	p.columns = append(p.columns, r.name)
	p.proj = append(p.proj, projTerm{
		label:  r.name,
		def:    r.def,
		eval:   plainRefExpr(r),
		column: r.name,
		ref:    r,
	})
}

// addLookup appends one attribute lookup to the projection (card 30).
func (p *plan) addLookup(l *lookup, label string) {
	p.columns = append(p.columns, label)
	p.proj = append(p.proj, projTerm{
		label:  label,
		def:    l.meta(label),
		eval:   l.valueExpr(),
		lookup: l,
		kind:   projLookup,
	})
}

// plainRefExpr is the value expression of a bound plain column
// reference: straight through the candidate input's value(ref)
// accessor (card 27), which routes the ref's side to that side's
// record - the slot-0 fast path for an ordinary scan, and a missing
// right record reading SQL NULL from card 28 on. record.column's
// per-row cache still computes repeated references once.
func plainRefExpr(r ref) valueExpr {
	return func(in *candidate, _ *evalCtx) (driver.Value, error) {
		return in.value(r)
	}
}

// orderKind classifies one compiled ORDER BY term (card 32). The zero
// value keeps every pre-card-32 construction site valid.
type orderKind int

const (
	orderPlain     orderKind = iota // plain column reference (phase 1)
	orderLookup                     // attribute lookup (phase 1)
	orderGroupKey                   // card 32: finalized group key slot (phase 2)
	orderAggResult                  // card 32: finalized aggregate result slot (phase 2)
	orderConst                      // card 32: literal or ? constant
	orderArith                      // card 38: arithmetic expression tree (both phases)
)

// orderTerm is one ORDER BY term: a plain column or an attribute
// lookup (card 30), ascending or descending. A plain term carries its
// bound ref (card 26) next to the canonical name. Card 32: in an
// aggregate query the terms are phase-2 expressions over the finalized
// group (group key slot, aggregate result slot or constant).
type orderTerm struct {
	column string // canonical column name for a plain ref; "" for a lookup
	ref    ref    // the bound reference for a plain ref (card 26); zero for a lookup
	desc   bool
	eval   valueExpr // compiled order key
	lookup *lookup   // non-nil for an attribute lookup
	kind   orderKind // card 32: term classification (zero = orderPlain)
	slot   int       // card 32: group key or aggregate result slot for phase-2 terms
	// numRoot is the root of this term's arithmetic tree (card 38),
	// or nil for every other term kind. ORDER BY an expression
	// absent from SELECT works on both paths through this term's
	// eval closure.
	numRoot *numExpr
}

// candidate is one input unit of the query pipeline (card 27, doc/13
// sketch 2): a single record for an ordinary scan (slot 0 only) or,
// from card 28, an ON pair of source records. value(ref) routes a
// bound reference to its side's record; a missing right record reads
// SQL NULL for every right reference (the NULL-extended side, doc/14's
// typing-table row). Rows reuses ONE candidate struct per execution
// (rows.go nextCandidate); callers must never retain the pointer past
// the next nextCandidate call - streaming projects directly and
// ordering copies keys and projected values into bufRow.
type candidate struct {
	recs [2]record
	line int // physical line of the slot-0 row, for error messages
}

// value returns the driver.Value of one bound reference against this
// candidate. A nil record on the ref's side (a missing JOIN partner
// from card 28, or a hand-built candidate in tests) reads SQL NULL
// before any map is dereferenced.
func (c *candidate) value(r ref) (driver.Value, error) {
	if r.side < 0 || r.side >= len(c.recs) {
		return nil, fmt.Errorf("dtelsql: internal error: reference %q bound to side %d outside the candidate's %d slots", r.name, r.side, len(c.recs))
	}
	rec := c.recs[r.side]
	if rec == nil {
		return nil, nil
	}
	return rec.column(r.name)
}

// evalCtx carries the per-execution state the compiled expressions
// read: the bound placeholder arguments, positionally by ordinal, and
// the per-execution LIKE pattern cache. The cache lives here, not in
// the compiled closures, because a plan can be executed concurrently
// and with different arguments (a reused prepared statement), so
// mutable cache state must not be shared across executions (card 21,
// finding 1, decision D59).
type evalCtx struct {
	args []driver.Value
	// likeCaches maps a LIKE predicate's compile-time slot (parser.go
	// compiler.likeSeq) to its compiled-pattern cache for THIS
	// execution. Nil until first use; where.go likeCache.
	likeCaches map[int]*likeCache
	// cur is the finalized group the phase-2 expressions of an
	// aggregate query read (card 32, doc/16 sketch 1): HAVING, the
	// projection and the ORDER BY terms of a grouped query resolve
	// group key and aggregate result slots through it. Nil during
	// phase 1 (candidate evaluation) and for plain scans. Per
	// execution, like the rest of evalCtx - never shared across
	// executions of a prepared plan.
	cur *groupView
	// numKinds is this execution's resolved operand kinds for every
	// arithmetic tree of the plan (card 38, plan.numRoots): ONE slice
	// of plan.numNodes entries indexed by the plan-wide dense node id
	// (review 3 R6, doc-18 ISSUE 29 - previously a map of per-root
	// slices, each extending from zero to that root's largest id,
	// which allocated 3+6+...+3N slots for N projections of 1+1).
	// exec.go populates it after normalizeArgs, before the scan opens,
	// so invalid binds are rejected even with no output and concurrent
	// executions of one prepared statement each see their own types.
	// Nil for hand-built evaluation contexts (white-box tests, fuzz),
	// whose arithmetic closures then resolve on the fly from ctx.args.
	numKinds []numKind
}

// groupView is the phase-2 input of one finalized group (card 32,
// doc/16 sketch 1): the retained key values and the finalized
// aggregate results, by slot. It retains no record, scanner buffer or
// joined pair - only owned values (strings were copied at group
// creation or accumulator update time).
type groupView struct {
	keys    []driver.Value // group key values, parallel to groupPlan.keys
	results []driver.Value // finalized aggregate results, parallel to groupPlan.aggs
}

// valueExpr evaluates one scalar SQL expression (column reference,
// literal, ? placeholder) against one candidate input (card 27; before
// card 27 it took a single record).
type valueExpr func(in *candidate, ctx *evalCtx) (driver.Value, error)

// predicate evaluates one boolean SQL expression (comparison, AND/OR/
// NOT, IS NULL, LIKE, IN) against one candidate input (card 27).
type predicate func(in *candidate, ctx *evalCtx) (bool, error)
