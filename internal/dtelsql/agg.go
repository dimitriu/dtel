package dtelsql

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"vitess.io/vitess/go/vt/sqlparser"
)

// Card 32 (direction chain step 5, doc/16-aggregation-proposal.md):
// aggregation and HAVING - COUNT(*), COUNT(x), SUM, MIN, MAX, AVG,
// simple GROUP BY keys (a plain column or a bound attribute accessor)
// and HAVING, over the candidate stream of cards 26-28. Card 38
// (doc/21-assertion-expressions-proposal.md features 1-2) extends this
// file with the conditional count COUNT(CASE WHEN predicate THEN 1 END)
// (aggCountWhen, compileCountWhen, predIdentity) and the grouped
// arithmetic positions; the arithmetic tree itself lives in expr.go.
//
// Two evaluation phases (doc/16 sketch 1). Phase 1 runs per candidate
// passing WHERE: the GROUP BY key expressions and each aggregate's
// input expression evaluate against the candidate exactly like ordinary
// WHERE/SELECT expressions (plainRefExpr, lookup.valueExpr). Phase 2
// runs per finalized group: HAVING, the projection and the ORDER BY
// terms of a grouped query read the group's key values and aggregate
// results by SLOT through evalCtx.cur (groupView) - never against an
// arbitrary representative row ("no arbitrary first row per group").
// The compiled predicate/value closures are shared between phases; only
// leaf resolution differs, switched by compiler.phase2 at Prepare.
//
// Semantics (doc/16 SQL and type contract):
//   - Only COUNT accepts *; COUNT(x) works on all supported scalars;
//     SUM and AVG require numeric inputs; MIN/MAX accept numbers and
//     TEXT with the current ordering rules (rows.go compareOrderValues);
//     implicit text-to-number conversion inside aggregates is rejected
//     at Prepare.
//   - Every selected, ordered or HAVING expression outside an aggregate
//     must resolve to a group key by expression identity (source,
//     attribute key, conversion - card 30 interning reused), apart from
//     literals and ? binds, which are allowed as constants.
//   - Aggregates are permitted only in SELECT, HAVING and ORDER BY; a
//     call in HAVING or ORDER BY may be absent from SELECT. Equal calls
//     intern by operation and bound input: COUNT(*) in SELECT, HAVING
//     and ORDER BY is ONE state updated once per candidate.
//   - NULL keys group together; composite keys compare component by
//     component; TEXT is exact bytes; integers stay int64; +0 and -0
//     are one key; nonfinite numeric keys and inputs are rejected;
//     val_text = 'NaN' remains ordinary TEXT; numeric strings stay
//     distinct from numbers. A NULL-extended join partner contributes
//     to COUNT(*) but not COUNT(right.row_order).
//   - Result types: COUNT(*) and COUNT(x) BIGINT non-nullable (0 on
//     empty or NULL-only input); SUM(integer) BIGINT nullable,
//     SUM(double) DOUBLE nullable; MIN/MAX same type as the input,
//     nullable; AVG DOUBLE nullable. Empty global input returns one row
//     (0 or NULLs) - the global group is initialized before the first
//     candidate; grouped empty input returns zero groups.
//   - Checked int64 addition for COUNT and integer SUM: the FIRST
//     overflow fails the query (never promoted to DOUBLE silently).
//     DOUBLE sums and averages use compensated (Neumaier) float64
//     summation with nonfinite intermediates/results rejected; AVG has
//     its own floating accumulator and count, so an average of two
//     MaxInt64 values never touches an integer SUM state. Rounding
//     above 2^53 is documented in README.
//   - Evaluation order: FROM/ON, WHERE, grouping, HAVING, projection
//     and order keys, stable ORDER BY (first-seen group order for
//     ties), then LIMIT. A positive LIMIT cannot stop the input scan;
//     the LIMIT 0 no-scan exception is retained (exec.go).
//
// Memory (doc/16 sketch 3, ISSUE 11(j)): Options.GroupBudgetBytes
// bounds the ACCOUNTED storage one grouped execution retains (encoded
// keys, key copies, group and accumulator capacity, retained strings,
// the aggregate output order buffer) - an estimate of retained data,
// not a process memory ceiling; no spilling, sampling or dropping
// groups. A grouped JOIN shares ONE counter with the join build: the
// smaller of the resolved join and group limits applies, charging
// join phases to ErrJoinBudget and grouping phases to ErrGroupBudget;
// an ordinary join keeps its existing limit untouched. Sorting of
// aggregate output is charged to grouping (phase "sort").

// ErrGroupBudget marks group budget exhaustion (card 32, doc/16
// sketch 3). The returned error wraps this sentinel and names the
// phase (group or sort), the configured limit and the retained row
// count; callers test it with errors.Is through Rows.Err.
var ErrGroupBudget = errors.New("dtelsql: group budget exhausted")

// Documented conservative allowances for the group budget (card 32,
// doc/16 sketch 3: "use a documented conservative allowance"), the
// grouping counterparts of join.go's allowances. They cover Go
// structure overhead the explicit byte charges do not see: map bucket
// overhead plus the encoded key string header per distinct group, the
// group struct plus slice growth per group, and the accState storage
// per aggregate state. Allowances, not measurements; the budget bounds
// ACCOUNTED storage, not process RSS.
const (
	groupKeyAllowanceBytes    = 64 // per distinct group: map bucket + key header
	groupEntryAllowanceBytes  = 48 // per group: group struct + slice growth
	groupAccAllowanceBytes    = 64 // per aggregate state per group
	groupBufRowAllowanceBytes = 48 // per buffered aggregate output row
)

// ---------------------------------------------------------------------------
// Plan-level types (immutable after Prepare; per-execution state lives
// in groupState below, never in the plan or the Stmt)
// ---------------------------------------------------------------------------

// aggKind is one supported aggregate operation (doc/16, extended by
// card 38 with the conditional count of doc/21 feature 1).
type aggKind int

const (
	aggCountStar aggKind = iota // COUNT(*)
	aggCount                    // COUNT(x)
	aggSum                      // SUM(x)
	aggMin                      // MIN(x)
	aggMax                      // MAX(x)
	aggAvg                      // AVG(x)
	aggCountWhen                // card 38: COUNT(CASE WHEN predicate THEN 1 END)
)

// aggIdent is the interning identity of one aggregate call: the
// operation and its bound input (a plain column ref or an attribute
// lookup key). Equal calls in SELECT, HAVING and ORDER BY share one
// state (doc/16 sketch 1). Card 38: a conditional count additionally
// carries whenIdent, the structural identity of its CASE predicate -
// interned by operation, ordered child identities, resolved source and
// column, lookup mode and key, typed literal value or bind ordinal -
// never by display label or by the value supplied during an execution.
// The predicate identity uses the tagged, length-delimited encoding of
// identJoin (review 3 R3), so distinct predicate trees can never
// collide. Equal literal conditions in SELECT and HAVING share one
// counter; two written question marks have distinct ordinals and stay
// distinct; when equality cannot be established the compiler allocates
// a unique identity, so the states stay separate.
type aggIdent struct {
	kind      aggKind
	isLookup  bool
	ref       ref       // plain column input
	lookup    lookupKey // attribute lookup input (card 30 identity)
	whenIdent string    // card 38: conditional-count predicate identity
}

// aggSpec is one compiled aggregate state (plan-level, immutable): the
// operation, its phase-1 input expression, the input's declared
// metadata (drives result typing and the accumulation dispatch) and
// the result metadata fixed at Prepare. Card 38: a conditional count
// carries when, the immutable compiled CASE predicate (row scope,
// full WHERE semantics on the current candidate) instead of an input.
type aggSpec struct {
	kind     aggKind
	input    valueExpr // phase-1 input; nil for COUNT(*) and conditional counts
	when     predicate // card 38: conditional-count predicate; nil for other kinds
	inputDef columnDef // declared metadata of the input
	ident    aggIdent
	label    string    // canonical label, fixed at Prepare (COUNT(*), MAX(duration_ns))
	def      columnDef // result metadata (counts non-nullable, others nullable)
	slot     int       // index in groupPlan.aggs
}

// keyIdentity is the interning identity of one GROUP BY key expression:
// a plain column ref (source slot + canonical name + metadata) or an
// attribute lookup key (side, object, key, conversion - card 30).
type keyIdentity struct {
	isLookup bool
	ref      ref
	lookup   lookupKey
}

// groupKey is one compiled GROUP BY key (plan-level, immutable): the
// phase-1 expression evaluated on each candidate, its identity for
// slot resolution, and the output label/metadata used when the key is
// projected.
type groupKey struct {
	ident keyIdentity
	eval  valueExpr // phase 1: evaluated on each candidate
	label string
	def   columnDef
	slot  int // index in groupPlan.keys
}

// groupPlan is the aggregation plan of one query (card 32, doc/16
// sketch 1). Immutable after Prepare; all mutable state is per
// execution (groupState). A query with no grouping work has a nil
// *groupPlan on the plan and keeps the existing streaming path.
type groupPlan struct {
	keys   []groupKey // GROUP BY keys in order; empty = global group
	aggs   []aggSpec  // interned aggregate states, first-appearance order
	having predicate  // phase 2: evaluated on the finalized group; nil if absent
	global bool       // true when there is no GROUP BY: one global group
}

// ---------------------------------------------------------------------------
// Planning: detecting grouping work and compiling the grouped query
// ---------------------------------------------------------------------------

// detectGrouping inspects ALL clauses before the compiler decides a
// query is a plain scan (doc/16 sketch 1): GROUP BY or HAVING present,
// or an aggregate node anywhere in the SELECT list or ORDER BY -
// including inside card-38 arithmetic descendants - makes the query a
// grouped query. The walk stops at aggregate nodes and validates their
// arguments separately (a CASE inside COUNT is compiled by
// compileCountWhen, not detected here); it neither registers binds nor
// legitimizes aggregates in WHERE (WHERE is never inspected, and
// phase-1 leaf resolution keeps rejecting aggregate nodes there). A
// HAVING with no GROUP BY and no aggregate anywhere is rejected here -
// HAVING on an ordinary nonaggregate query (doc/16). Unsupported
// aggregate TYPES still count as grouping work; the grouped
// compilation rejects them by name.
func (c *compiler) detectGrouping(sel *sqlparser.Select) (bool, error) {
	hasAgg := false
	for _, se := range sel.SelectExprs.Exprs {
		if ae, ok := se.(*sqlparser.AliasedExpr); ok {
			if exprHasAggregate(ae.Expr) {
				hasAgg = true
				break
			}
		}
	}
	if !hasAgg {
		for _, o := range sel.OrderBy {
			if exprHasAggregate(o.Expr) {
				hasAgg = true
				break
			}
		}
	}
	if sel.Having != nil && !hasAgg && sel.GroupBy == nil {
		// No grouping work outside HAVING itself: only a HAVING
		// that carries an aggregate makes this a grouped query;
		// otherwise it is HAVING on an ordinary nonaggregate query.
		if !exprHasAggregate(sel.Having.Expr) {
			return false, unsupportedf("HAVING on an ordinary nonaggregate query (HAVING applies to finalized groups; add GROUP BY or an aggregate expression)")
		}
	}
	return sel.GroupBy != nil || sel.Having != nil || hasAgg, nil
}

// exprHasAggregate reports whether one expression tree contains an
// aggregate node anywhere (grouping detection). The walk stops at
// aggregate nodes - their arguments are validated separately by
// compileAggregate - and descends through boolean operators,
// comparisons, IS, value tuples, card-38 arithmetic and CASE nodes.
// It is pure AST inspection: it registers no binds and compiles
// nothing. Subqueries are not descended into: they are rejected by the
// whitelist anyway.
func exprHasAggregate(e sqlparser.Expr) bool {
	if _, ok := e.(sqlparser.AggrFunc); ok {
		return true
	}
	switch n := e.(type) {
	case *sqlparser.AndExpr:
		return exprHasAggregate(n.Left) || exprHasAggregate(n.Right)
	case *sqlparser.OrExpr:
		return exprHasAggregate(n.Left) || exprHasAggregate(n.Right)
	case *sqlparser.NotExpr:
		return exprHasAggregate(n.Expr)
	case *sqlparser.ComparisonExpr:
		return exprHasAggregate(n.Left) || exprHasAggregate(n.Right)
	case *sqlparser.IsExpr:
		return exprHasAggregate(n.Left)
	case *sqlparser.BinaryExpr:
		// Card 38: aggregates can hide inside arithmetic
		// descendants of SELECT, HAVING and ORDER BY.
		return exprHasAggregate(n.Left) || exprHasAggregate(n.Right)
	case *sqlparser.UnaryExpr:
		return exprHasAggregate(n.Expr)
	case *sqlparser.CaseExpr:
		if n.Expr != nil && exprHasAggregate(n.Expr) {
			return true
		}
		for _, w := range n.Whens {
			if exprHasAggregate(w.Cond) || exprHasAggregate(w.Val) {
				return true
			}
		}
		return n.Else != nil && exprHasAggregate(n.Else)
	case *sqlparser.FuncExpr:
		for _, a := range n.Exprs {
			if exprHasAggregate(a) {
				return true
			}
		}
		return false
	case sqlparser.ValTuple:
		for _, t := range n {
			if exprHasAggregate(t) {
				return true
			}
		}
	}
	return false
}

// compileGroupQuery compiles one grouped query (card 32): GROUP BY
// keys first (every other clause resolves against their slots), then
// WHERE (phase 1), the SELECT list, HAVING (phase 2) and ORDER BY
// (phase 2). LIMIT and the join key whitelist are compiled by the
// caller, shared with the plain path.
func (c *compiler) compileGroupQuery(sel *sqlparser.Select, p *plan) error {
	if sel.GroupBy != nil {
		if err := c.compileGroupBy(sel.GroupBy); err != nil {
			return err
		}
	}
	// Review 3 R7: set and restore the actual containing clause
	// around each clause compilation (setClause), independently of
	// the row/group evaluation scope - previously the clause leaked
	// across boundaries (the SELECT list inherited WHERE's name, ORDER
	// BY inherited HAVING's).
	if sel.Where != nil {
		restore := c.setClause("WHERE")
		pred, err := c.compileBoolExpr(sel.Where.Expr)
		restore()
		if err != nil {
			return err
		}
		p.where = pred
	}
	restore := c.setClause("the SELECT list")
	err := c.compileGroupSelectExprs(sel.SelectExprs, p)
	restore()
	if err != nil {
		return err
	}
	var having predicate
	if sel.Having != nil {
		restore = c.setClause("HAVING")
		c.phase2 = true
		pred, herr := c.compileBoolExpr(sel.Having.Expr)
		c.phase2 = false
		restore()
		if herr != nil {
			return herr
		}
		having = pred
	}
	restore = c.setClause("ORDER BY")
	err = c.compileGroupOrderBy(sel.OrderBy, p)
	restore()
	if err != nil {
		return err
	}
	p.group = &groupPlan{
		keys:   c.groupKeys,
		aggs:   c.aggs,
		having: having,
		global: len(c.groupKeys) == 0,
	}
	return nil
}

// compileGroupBy compiles the GROUP BY keys (doc/16): each key is a
// plain column or a bound attribute accessor, interned by expression
// identity so the SELECT list, HAVING and ORDER BY resolve to the same
// slot. Positional or literal keys, rollup, aggregates and any other
// expression are rejected.
func (c *compiler) compileGroupBy(gb *sqlparser.GroupBy) error {
	if gb.WithRollup {
		return unsupportedf("WITH ROLLUP (rollup grouping sets are not supported)")
	}
	for _, e := range gb.Exprs {
		var ident keyIdentity
		var eval valueExpr
		var label string
		var def columnDef
		switch x := e.(type) {
		case *sqlparser.ColName:
			rc, err := c.res.resolveColumn(x)
			if err != nil {
				return err
			}
			rf := c.columnRef(rc)
			ident = keyIdentity{ref: rf}
			eval = plainRefExpr(rf)
			label = rc.name
			// Output metadata applies the LEFT-join nullability
			// rule (a right-side key reads NULL on unmatched
			// rows); identity uses the plain columnRef.
			def = c.outputRef(rc).def
		case *sqlparser.FuncExpr:
			if _, ok := lookupFuncs[x.Name.Lowered()]; !ok {
				return unsupportedf("%s in GROUP BY (only plain columns and attribute accessors are supported)", valueFeature(e))
			}
			l, lbl, err := c.compileLookup(x)
			if err != nil {
				return err
			}
			ident = keyIdentity{isLookup: true, lookup: lookupKeyOf(l)}
			eval = l.valueExpr()
			label = lbl
			def = l.meta(lbl)
		case *sqlparser.Literal:
			return unsupportedf("positional or literal GROUP BY key %s (group by a plain column or an attribute accessor)", sqlparser.String(e))
		default:
			if _, isAggr := e.(sqlparser.AggrFunc); isAggr {
				return unsupportedf("aggregate %s in GROUP BY (group by a plain column or an attribute accessor)", sqlparser.String(e))
			}
			return unsupportedf("%s in GROUP BY (only plain columns and attribute accessors are supported)", valueFeature(e))
		}
		if _, dup := c.groupKeyIndex[ident]; dup {
			// A repeated key interns to the same slot: grouping
			// by the same expression twice is grouping by it once.
			continue
		}
		slot := len(c.groupKeys)
		c.groupKeys = append(c.groupKeys, groupKey{ident: ident, eval: eval, label: label, def: def, slot: slot})
		if c.groupKeyIndex == nil {
			c.groupKeyIndex = map[keyIdentity]int{}
		}
		c.groupKeyIndex[ident] = slot
	}
	return nil
}

// lookupKeyOf returns the card-30 interning identity of a compiled
// lookup, reused as the group-key and aggregate-input identity.
func lookupKeyOf(l *lookup) lookupKey {
	return lookupKey{side: l.side, object: l.fn.object, key: l.key, asInt: l.fn.asInt}
}

// isNumericType reports whether one declared column type is numeric
// for aggregate input purposes (BIGINT, INT, DOUBLE).
func isNumericType(dbType string) bool {
	switch dbType {
	case "BIGINT", "INT", "DOUBLE":
		return true
	}
	return false
}

// aggRef is the result of compiling one aggregate call: its interned
// state slot and the canonical label and result metadata fixed at
// Prepare.
type aggRef struct {
	slot  int
	label string
	def   columnDef
}

// compileAggregate compiles one aggregate call node (CountStar, Count,
// Sum, Avg, Min, Max) into an interned state (doc/16 sketch 1). It
// validates the shape - argument count, Distinct, OverClause (windows),
// nested aggregates, argument whitelist (a plain column or a bound
// attribute accessor) and the per-operation input type rules - and
// interns equal calls by operation and bound input, so COUNT(*) in
// SELECT, HAVING and ORDER BY gets ONE state updated once per
// candidate. Unsupported aggregate types are rejected by default.
func (c *compiler) compileAggregate(e sqlparser.Expr) (aggRef, error) {
	var kind aggKind
	var arg sqlparser.Expr
	var caseExpr *sqlparser.CaseExpr
	var over *sqlparser.OverClause
	var distinct bool
	switch n := e.(type) {
	case *sqlparser.CountStar:
		kind = aggCountStar
		over = n.OverClause
	case *sqlparser.Count:
		kind = aggCount
		over = n.OverClause
		distinct = n.Distinct
		if len(n.Args) != 1 {
			return aggRef{}, unsupportedf("COUNT with %d arguments (COUNT takes exactly one argument, or * for COUNT(*))", len(n.Args))
		}
		arg = n.Args[0]
		// Card 38 (doc/21 feature 1): COUNT(CASE WHEN predicate
		// THEN 1 END) - vitess v0.24.6 parses the searched CASE as
		// a CaseExpr inside Count; there is no aggregate FILTER
		// clause (it is a parse error), so no second parser or SQL
		// rewrite is involved.
		if ce, isCase := arg.(*sqlparser.CaseExpr); isCase {
			kind = aggCountWhen
			caseExpr = ce
		}
	case *sqlparser.Sum:
		kind, arg, over, distinct = aggSum, n.Arg, n.OverClause, n.Distinct
	case *sqlparser.Avg:
		kind, arg, over, distinct = aggAvg, n.Arg, n.OverClause, n.Distinct
	case *sqlparser.Min:
		kind, arg, over, distinct = aggMin, n.Arg, n.OverClause, n.Distinct
	case *sqlparser.Max:
		kind, arg, over, distinct = aggMax, n.Arg, n.OverClause, n.Distinct
	default:
		return aggRef{}, unsupportedf("aggregate %s (supported aggregates: COUNT(*), COUNT(x), SUM, MIN, MAX, AVG)", sqlparser.String(e))
	}
	if over != nil {
		return aggRef{}, unsupportedf("window functions (OVER clause) on aggregate %s", sqlparser.String(e))
	}
	if distinct {
		return aggRef{}, unsupportedf("DISTINCT inside aggregate %s (DISTINCT is not supported)", sqlparser.String(e))
	}
	if kind == aggCountWhen {
		return c.compileCountWhen(e, caseExpr)
	}
	ident := aggIdent{kind: kind}
	var input valueExpr
	var inputDef columnDef
	argLabel := "*"
	if kind != aggCountStar {
		switch a := arg.(type) {
		case *sqlparser.ColName:
			rc, err := c.res.resolveColumn(a)
			if err != nil {
				return aggRef{}, err
			}
			rf := c.columnRef(rc)
			ident.ref = rf
			input = plainRefExpr(rf)
			inputDef = rf.def
			argLabel = rf.name
		case *sqlparser.FuncExpr:
			if _, ok := lookupFuncs[a.Name.Lowered()]; !ok {
				return aggRef{}, unsupportedf("aggregate argument %s in %s (only a plain column or an attribute accessor is supported)", sqlparser.String(arg), sqlparser.String(e))
			}
			l, _, err := c.compileLookup(a)
			if err != nil {
				return aggRef{}, err
			}
			ident.isLookup = true
			ident.lookup = lookupKeyOf(l)
			input = l.valueExpr()
			inputDef = l.meta("")
			argLabel = l.fn.name + "(" + sqlQuoteKey(l.key) + ")"
		default:
			if _, isAggr := arg.(sqlparser.AggrFunc); isAggr {
				return aggRef{}, unsupportedf("nested aggregates in %s (aggregate arguments must be plain columns or attribute accessors)", sqlparser.String(e))
			}
			return aggRef{}, unsupportedf("aggregate argument %s in %s (only a plain column or an attribute accessor is supported)", sqlparser.String(arg), sqlparser.String(e))
		}
		// Input type rules (doc/16): SUM and AVG require numeric
		// inputs; MIN and MAX accept numbers and TEXT; COUNT(x)
		// accepts every supported scalar. Implicit text-to-number
		// conversion inside aggregates is rejected here, at Prepare.
		switch kind {
		case aggSum, aggAvg:
			if !isNumericType(inputDef.dbType) {
				return aggRef{}, unsupportedf("%s requires a numeric input, got %s %s (implicit text-to-number conversion inside aggregates is not supported)", strings.ToUpper(aggKindName(kind)), inputDef.dbType, argLabel)
			}
		case aggMin, aggMax:
			if !isNumericType(inputDef.dbType) && inputDef.dbType != "TEXT" {
				return aggRef{}, unsupportedf("%s requires a numeric or TEXT input, got %s %s", strings.ToUpper(aggKindName(kind)), inputDef.dbType, argLabel)
			}
		}
	}
	if idx, ok := c.aggIndex[ident]; ok {
		spec := &c.aggs[idx]
		return aggRef{slot: spec.slot, label: spec.label, def: spec.def}, nil
	}
	label := strings.ToUpper(aggKindName(kind)) + "(" + argLabel + ")"
	def := columnDef{name: label, dbType: "BIGINT", nullable: false}
	switch kind {
	case aggSum:
		def.nullable = true
		if inputDef.dbType == "DOUBLE" {
			def.dbType = "DOUBLE"
		}
	case aggAvg:
		def.nullable = true
		def.dbType = "DOUBLE"
	case aggMin, aggMax:
		def.nullable = true
		def.dbType = inputDef.dbType
	}
	slot := len(c.aggs)
	c.aggs = append(c.aggs, aggSpec{
		kind:     kind,
		input:    input,
		inputDef: inputDef,
		ident:    ident,
		label:    label,
		def:      def,
		slot:     slot,
	})
	if c.aggIndex == nil {
		c.aggIndex = map[aggIdent]int{}
	}
	c.aggIndex[ident] = slot
	return aggRef{slot: slot, label: label, def: def}, nil
}

// compileCountWhen compiles one conditional count (card 38, doc/21
// feature 1): COUNT(CASE WHEN predicate THEN 1 END). The shape
// contract is narrow - searched CASE only (CaseExpr.Expr nil), exactly
// one WHEN, the integer literal 1 as the result, and either no ELSE or
// ELSE NULL. ELSE 0 is rejected with the hint that COUNT counts zero
// too; simple CASE, multiple arms, arbitrary results, DISTINCT and
// windows are rejected (DISTINCT and OVER by compileAggregate before
// this function runs; a standalone CASE never reaches an aggregate and
// keeps the ordinary "CASE expressions" rejection).
//
// The predicate compiles through compileBoolExpr in the ROW scope even
// when the call was found inside HAVING - the outer scope is restored
// on every return - so it uses full WHERE semantics on the current
// candidate: qualified references, card-30 attribute access, positional
// binds, NULL rules and short-circuiting, with no aggregate inside
// (phase-1 leaf resolution rejects aggregate nodes). A reference to
// status inside the counter is legal without grouping by status; the
// same reference outside the counter remains illegal. Review 3 R7: the
// row/group scope switch (phase2) does NOT touch the containing clause
// - c.clause stays the clause the call was written in (set and restored
// by the clause compilers via setClause), so a predicate error inside a
// HAVING or ORDER BY conditional count still names HAVING or ORDER BY.
//
// Equal predicates intern to ONE state by structural identity
// (predIdentity): equal literal conditions in SELECT and HAVING share a
// counter, two written question marks have distinct ordinals and stay
// distinct, and a predicate whose equality cannot be established gets a
// unique identity so its state stays separate. No ELSE and ELSE NULL
// are the same semantics and share one identity and one canonical
// label (judgment call, logged in doc/07).
//
// Review 5 R7 (doc-18 ISSUE 55): state sharing and label generation are
// separate. Every occurrence - including one that hits an existing slot -
// builds its own aggRef.label and def.name from its own predicate
// occurrence, so a qualified and a bare spelling of the same column keep
// their own headers in a join regardless of projection order. The shared
// aggSpec keeps the first occurrence's canonical label (used by runtime
// error messages); it is never mutated, and no label is added to the
// interning identity.
func (c *compiler) compileCountWhen(count sqlparser.Expr, ce *sqlparser.CaseExpr) (aggRef, error) {
	if ce.Expr != nil {
		return aggRef{}, unsupportedf("simple CASE in %s (only the searched form COUNT(CASE WHEN predicate THEN 1 END) is supported)", sqlparser.String(count))
	}
	if len(ce.Whens) != 1 {
		return aggRef{}, unsupportedf("CASE with %d WHEN arms in %s (exactly one WHEN is supported)", len(ce.Whens), sqlparser.String(count))
	}
	w := ce.Whens[0]
	valLit, ok := w.Val.(*sqlparser.Literal)
	if !ok || valLit.Type != sqlparser.IntVal || valLit.Val != "1" {
		return aggRef{}, unsupportedf("CASE result %s in %s (only the integer literal 1 is supported; COUNT counts rows, not arbitrary values)", sqlparser.String(w.Val), sqlparser.String(count))
	}
	if ce.Else != nil {
		if _, isNull := ce.Else.(*sqlparser.NullVal); !isNull {
			if el, isLit := ce.Else.(*sqlparser.Literal); isLit && el.Type == sqlparser.IntVal && el.Val == "0" {
				return aggRef{}, unsupportedf("ELSE 0 in %s (COUNT counts zero too: a false predicate must skip the row, so write no ELSE or ELSE NULL)", sqlparser.String(count))
			}
			return aggRef{}, unsupportedf("ELSE %s in %s (only no ELSE or ELSE NULL is supported)", sqlparser.String(ce.Else), sqlparser.String(count))
		}
	}
	// Compile the predicate in the ROW scope even when the call was
	// found inside HAVING; restore the outer scope on every return.
	outerPhase2 := c.phase2
	c.phase2 = false
	pred, err := c.compileBoolExpr(w.Cond)
	c.phase2 = outerPhase2
	if err != nil {
		return aggRef{}, err
	}
	ident, label, ok := c.predIdentity(w.Cond)
	if !ok {
		// Equality cannot be established: allocate a unique
		// identity so this state never shares with another. The
		// "unique" tag is not a structural node tag, so the
		// length-delimited encoding can never collide with a
		// predicate identity.
		c.whenSeq++
		ident = identJoin("unique", strconv.Itoa(c.whenSeq))
		label = sqlparser.String(w.Cond)
	}
	// Review 5 R7 (doc-18 ISSUE 55): every occurrence builds its OWN
	// label and result metadata from its own predicate occurrence,
	// BEFORE the slot lookup. Equal predicates still intern to one
	// shared state - the identity never encodes display labels - but a
	// qualified and a bare spelling of the same column render
	// differently in a join (columnLabel), so on a slot hit the shared
	// slot is returned with the CURRENT occurrence's metadata. The old
	// code built lbl/def only on the miss path and returned the FIRST
	// occurrence's label on a hit, so both headers depended on
	// projection order (qualified-first made every header qualified;
	// bare-first made every header bare) and a long alias repeated
	// across all headers grew the rendered output quadratically. The
	// shared spec keeps its own canonical (first-occurrence) label for
	// runtime error messages; it is never mutated to match a later
	// occurrence.
	lbl := "COUNT(CASE WHEN " + label + " THEN 1 END)"
	def := columnDef{name: lbl, dbType: "BIGINT", nullable: false}
	full := aggIdent{kind: aggCountWhen, whenIdent: ident}
	if idx, ok := c.aggIndex[full]; ok {
		spec := &c.aggs[idx]
		return aggRef{slot: spec.slot, label: lbl, def: def}, nil
	}
	slot := len(c.aggs)
	c.aggs = append(c.aggs, aggSpec{
		kind:  aggCountWhen,
		when:  pred,
		ident: full,
		label: lbl,
		def:   def,
		slot:  slot,
	})
	if c.aggIndex == nil {
		c.aggIndex = map[aggIdent]int{}
	}
	c.aggIndex[full] = slot
	return aggRef{slot: slot, label: lbl, def: def}, nil
}

// identJoin encodes one identity node as a tagged, length-delimited
// field sequence (review 3 R3, doc-18 ISSUE 26): every field - the
// node tag and each variable value - is written as its decimal byte
// length, a colon, then the raw bytes. A concatenation of such units
// is uniquely decodable (read the digits up to the colon, then exactly
// that many bytes, repeat), so no choice of literal bytes, lookup
// keys, column names or child identities can make two different trees
// encode to the same string. This replaces the old separator-joined
// encoding, where unescaped literal bytes made the single string
// 'ERROR,null' and the tuple ('ERROR', NULL) serialize identically and
// compileCountWhen reused one counter for both predicates. Tuple nodes
// carry their arity as an explicit field; column nodes carry the
// resolved source side; lookup nodes carry side, object, conversion
// mode and key; literal nodes carry the vitess value type; bind nodes
// carry the placeholder ordinal.
func identJoin(fields ...string) string {
	var b strings.Builder
	for _, f := range fields {
		b.WriteString(strconv.Itoa(len(f)))
		b.WriteByte(':')
		b.WriteString(f)
	}
	return b.String()
}

// identNode is one node of a conditional-count predicate identity
// under construction (review 3 R6, doc-18 ISSUE 29). Wave 2 (R3)
// replaced the old separator-joined encoding with identJoin's tagged,
// length-delimited field sequence; this wave keeps that encoding
// byte-identical but changes the construction discipline. In that
// encoding every child identity is itself one length-delimited FIELD
// of its parent (identJoin("and", li, ri) writes len(li), a colon,
// then li's whole encoding), so the identity is built as THIS tree,
// measured bottom up once, and flattened once at the root
// (writeIdentNode) instead of concatenating child identity strings at
// every level - the old recursion copied all preceding text into a
// new string per node and allocated quadratically for a long
// left-associated predicate. Building and measuring the tree are
// linear in the predicate size and flattening writes every byte
// exactly once.
type identNode struct {
	fields   []string     // this node's tag and variable fields, in encoding order
	children []*identNode // ordered child identities, each encoded as one length-delimited field
	size     int          // encoded byte length of this whole node, filled by measureIdentNode
}

// labelNode is one node of a predicate label under construction
// (review 3 R6): the label is rendered once at the root by flattening
// this tree (writeLabelNode) instead of concatenating child labels at
// every level (quadratic for a long left-associated predicate). A leaf
// carries its whole text; an internal node carries a prefix, a
// separator between its children and a suffix - together byte-identical
// to the old per-node concatenation.
type labelNode struct {
	text     string       // leaf label (children == nil)
	prefix   string       // written before the children
	sep      string       // written between children
	suffix   string       // written after the children
	children []*labelNode // ordered child labels
}

// measureIdentNode computes the encoded byte length of every node
// bottom up in one post-order pass (review 3 R6). The flatten needs
// each child's whole encoded length BEFORE writing the child, because
// the length-delimited encoding wraps every child encoding in its own
// length prefix; measuring first keeps the whole construction linear
// (recomputing sizes during the flatten would be quadratic in time).
func measureIdentNode(n *identNode) int {
	size := 0
	for _, f := range n.fields {
		size += len(strconv.Itoa(len(f))) + 1 + len(f)
	}
	for _, c := range n.children {
		cs := measureIdentNode(c)
		size += len(strconv.Itoa(cs)) + 1 + cs
	}
	n.size = size
	return size
}

// writeIdentNode flattens one identity tree into b using identJoin's
// tagged, length-delimited encoding - byte-identical to building the
// child identity strings and joining them with identJoin at every
// level: every field, and every child's WHOLE encoding, is written as
// its decimal byte length, a colon, then the raw bytes. Child sizes
// come from measureIdentNode, which must run first.
func writeIdentNode(b *strings.Builder, n *identNode) {
	for _, f := range n.fields {
		b.WriteString(strconv.Itoa(len(f)))
		b.WriteByte(':')
		b.WriteString(f)
	}
	for _, c := range n.children {
		b.WriteString(strconv.Itoa(c.size))
		b.WriteByte(':')
		writeIdentNode(b, c)
	}
}

// writeLabelNode flattens one label tree into b - byte-identical to
// the old per-node label concatenation.
func writeLabelNode(b *strings.Builder, n *labelNode) {
	if len(n.children) == 0 {
		b.WriteString(n.text)
		return
	}
	b.WriteString(n.prefix)
	for i, c := range n.children {
		if i > 0 {
			b.WriteString(n.sep)
		}
		writeLabelNode(b, c)
	}
	b.WriteString(n.suffix)
}

// predIdentity returns the structural identity and the canonical label
// of one compiled conditional-count predicate. The identity encodes
// every node by operation, ordered child identities, resolved source
// and column, lookup mode and key, typed literal value or bind ordinal
// - never by display label or by the value supplied during an
// execution - using the tagged, length-delimited encoding of
// identJoin, so distinct trees can never collide. ok is false when a
// node's equality cannot be established; the caller then allocates a
// unique identity (separate state). The walk runs AFTER compileBoolExpr
// succeeded on the same tree, so every node is inside the whitelist;
// the leaf resolution it performs is read-only (resolveColumn) or
// idempotent (compileLookup interning, bind ordinal parsing without
// registration).
//
// Review 3 R6: the identity and the label are each built as a tree
// (predIdentityTree / predValueIdentityTree) and flattened ONCE here -
// linear in the predicate size, byte-identical output to the old
// per-level string concatenation.
func (c *compiler) predIdentity(e sqlparser.Expr) (ident, label string, ok bool) {
	in, ln, ok := c.predIdentityTree(e)
	if !ok {
		return "", "", false
	}
	measureIdentNode(in)
	var ib, lb strings.Builder
	writeIdentNode(&ib, in)
	writeLabelNode(&lb, ln)
	return ib.String(), lb.String(), true
}

// boolLabelChild wraps one AND/OR child label in parentheses when the
// child is itself a boolean composite whose operator DIFFERS from the
// parent's (an OR under an AND, an AND under an OR), so the emitted
// label preserves boolean precedence (review 3 R7): "(a OR b) AND c"
// and "a OR (b AND c)" render differently and each re-parses to its
// own tree, where the old renderer dropped the parentheses and both
// displayed as "a OR b AND c" while counting different rows.
// Same-operator chains stay bare - AND and OR are associative and
// vitess re-parses them left-associatively, so the round trip is
// exact - and NOT already renders as "NOT (...)" while comparisons
// bind tighter than AND/OR, so none of those need the wrapper.
func boolLabelChild(parent, child sqlparser.Expr, ln *labelNode) *labelNode {
	_, parentAnd := parent.(*sqlparser.AndExpr)
	_, childAnd := child.(*sqlparser.AndExpr)
	_, childOr := child.(*sqlparser.OrExpr)
	if (parentAnd && childOr) || (!parentAnd && childAnd) {
		return &labelNode{prefix: "(", suffix: ")", children: []*labelNode{ln}}
	}
	return ln
}

// predIdentityTree is the recursive predicate-position half of
// predIdentity (review 3 R6): it builds the identity and label TREES
// without concatenating any child strings.
func (c *compiler) predIdentityTree(e sqlparser.Expr) (in *identNode, ln *labelNode, ok bool) {
	switch n := e.(type) {
	case *sqlparser.AndExpr:
		li, ll, ok1 := c.predIdentityTree(n.Left)
		ri, rl, ok2 := c.predIdentityTree(n.Right)
		if !ok1 || !ok2 {
			return nil, nil, false
		}
		return &identNode{fields: []string{"and"}, children: []*identNode{li, ri}},
			&labelNode{sep: " AND ", children: []*labelNode{boolLabelChild(n, n.Left, ll), boolLabelChild(n, n.Right, rl)}}, true
	case *sqlparser.OrExpr:
		li, ll, ok1 := c.predIdentityTree(n.Left)
		ri, rl, ok2 := c.predIdentityTree(n.Right)
		if !ok1 || !ok2 {
			return nil, nil, false
		}
		return &identNode{fields: []string{"or"}, children: []*identNode{li, ri}},
			&labelNode{sep: " OR ", children: []*labelNode{boolLabelChild(n, n.Left, ll), boolLabelChild(n, n.Right, rl)}}, true
	case *sqlparser.NotExpr:
		xi, xl, ok := c.predIdentityTree(n.Expr)
		if !ok {
			return nil, nil, false
		}
		return &identNode{fields: []string{"not"}, children: []*identNode{xi}},
			&labelNode{prefix: "NOT (", suffix: ")", children: []*labelNode{xl}}, true
	case *sqlparser.ComparisonExpr:
		if n.Modifier != sqlparser.Missing || n.Escape != nil {
			return nil, nil, false
		}
		opIdent, opLabel, okOp := comparisonIdentity(n.Operator)
		if !okOp {
			return nil, nil, false
		}
		li, ll, ok1 := c.predValueIdentityTree(n.Left)
		rI, rl, ok2 := c.predValueIdentityTree(n.Right)
		if !ok1 || !ok2 {
			return nil, nil, false
		}
		return &identNode{fields: []string{"cmp", opIdent}, children: []*identNode{li, rI}},
			&labelNode{sep: " ", children: []*labelNode{ll, {text: opLabel}, rl}}, true
	case *sqlparser.IsExpr:
		li, ll, ok := c.predValueIdentityTree(n.Left)
		if !ok {
			return nil, nil, false
		}
		switch n.Right {
		case sqlparser.IsNullOp:
			return &identNode{fields: []string{"isnull"}, children: []*identNode{li}},
				&labelNode{suffix: " IS NULL", children: []*labelNode{ll}}, true
		case sqlparser.IsNotNullOp:
			return &identNode{fields: []string{"isnotnull"}, children: []*identNode{li}},
				&labelNode{suffix: " IS NOT NULL", children: []*labelNode{ll}}, true
		}
		return nil, nil, false
	case sqlparser.BoolVal:
		if bool(n) {
			return &identNode{fields: []string{"bool", "true"}}, &labelNode{text: "TRUE"}, true
		}
		return &identNode{fields: []string{"bool", "false"}}, &labelNode{text: "FALSE"}, true
	}
	return nil, nil, false
}

// predValueIdentityTree is the value-position half of predIdentity
// (review 3 R6): leaves (columns, lookups, literals, binds, NULL,
// booleans), arithmetic trees and IN value tuples, built as identity
// and label TREES without concatenating child strings. Every variable
// field stays a separate identNode field, so literal bytes, lookup
// keys and child identities can never shift field or tuple boundaries
// under identJoin's length-delimited encoding (wave 2, R3).
func (c *compiler) predValueIdentityTree(e sqlparser.Expr) (in *identNode, ln *labelNode, ok bool) {
	switch n := e.(type) {
	case *sqlparser.ColName:
		rc, err := c.res.resolveColumn(n)
		if err != nil {
			return nil, nil, false
		}
		// Review 3 R7, reconciled with review 4 R5-R6: the label keeps
		// the source qualifier in a join for an explicitly qualified
		// reference and renders an unqualified, uniquely resolved one
		// bare (columnLabel); the identity is unchanged - it already
		// encodes the resolved side and canonical name.
		return &identNode{fields: []string{"col", strconv.Itoa(rc.side), rc.name}}, &labelNode{text: c.columnLabel(rc)}, true
	case *sqlparser.FuncExpr:
		if _, isLookup := lookupFuncs[n.Name.Lowered()]; !isLookup {
			return nil, nil, false
		}
		l, lbl, err := c.compileLookup(n)
		if err != nil {
			return nil, nil, false
		}
		lk := lookupKeyOf(l)
		return &identNode{fields: []string{"lookup", strconv.Itoa(lk.side), lk.object, strconv.FormatBool(lk.asInt), lk.key}}, &labelNode{text: lbl}, true
	case *sqlparser.Literal:
		return &identNode{fields: []string{"lit", strconv.Itoa(int(n.Type)), n.Val}}, &labelNode{text: sqlparser.String(n)}, true
	case *sqlparser.Argument:
		// The ordinal - never the value supplied during an
		// execution - is the identity; two written question marks
		// have distinct ordinals even when their labels match.
		m := bindVarName.FindStringSubmatch(n.Name)
		if m == nil {
			return nil, nil, false
		}
		return &identNode{fields: []string{"arg", m[1]}}, &labelNode{text: "?"}, true
	case *sqlparser.NullVal:
		return &identNode{fields: []string{"null"}}, &labelNode{text: "NULL"}, true
	case sqlparser.BoolVal:
		if bool(n) {
			return &identNode{fields: []string{"bool", "true"}}, &labelNode{text: "TRUE"}, true
		}
		return &identNode{fields: []string{"bool", "false"}}, &labelNode{text: "FALSE"}, true
	case *sqlparser.BinaryExpr:
		if !isArithOp(n.Operator) {
			return nil, nil, false
		}
		li, ll, ok1 := c.predValueIdentityTree(n.Left)
		ri, rl, ok2 := c.predValueIdentityTree(n.Right)
		if !ok1 || !ok2 {
			return nil, nil, false
		}
		sym := arithOpSymbol(n.Operator)
		return &identNode{fields: []string{"arith", sym}, children: []*identNode{li, ri}},
			&labelNode{prefix: "(", sep: " ", suffix: ")", children: []*labelNode{ll, {text: sym}, rl}}, true
	case sqlparser.ValTuple:
		children := make([]*identNode, 0, len(n))
		labels := make([]*labelNode, 0, len(n))
		for _, t := range n {
			i, l, ok := c.predValueIdentityTree(t)
			if !ok {
				return nil, nil, false
			}
			children = append(children, i)
			labels = append(labels, l)
		}
		// The arity is an explicit field, so tuples of different
		// lengths can never encode alike.
		return &identNode{fields: []string{"tuple", strconv.Itoa(len(children))}, children: children},
			&labelNode{prefix: "(", sep: ", ", suffix: ")", children: labels}, true
	}
	return nil, nil, false
}

// comparisonIdentity maps one whitelisted comparison operator to its
// identity and label fragments.
func comparisonIdentity(op sqlparser.ComparisonExprOperator) (ident, label string, ok bool) {
	switch op {
	case sqlparser.EqualOp:
		return "eq", "=", true
	case sqlparser.NotEqualOp:
		return "ne", "!=", true
	case sqlparser.LessThanOp:
		return "lt", "<", true
	case sqlparser.LessEqualOp:
		return "le", "<=", true
	case sqlparser.GreaterThanOp:
		return "gt", ">", true
	case sqlparser.GreaterEqualOp:
		return "ge", ">=", true
	case sqlparser.InOp:
		return "in", "IN", true
	case sqlparser.NotInOp:
		return "notin", "NOT IN", true
	case sqlparser.LikeOp:
		return "like", "LIKE", true
	case sqlparser.NotLikeOp:
		return "notlike", "NOT LIKE", true
	}
	return "", "", false
}

// aggKindName returns the lowercase operation name for messages.
func aggKindName(k aggKind) string {
	switch k {
	case aggCountStar, aggCount, aggCountWhen:
		return "count"
	case aggSum:
		return "sum"
	case aggMin:
		return "min"
	case aggMax:
		return "max"
	case aggAvg:
		return "avg"
	}
	return "aggregate"
}

// compileGroupSelectExprs compiles the SELECT list of a grouped query
// (doc/16): group keys (resolved by expression identity), aggregate
// calls, and literal/? constants. SELECT * and output aliases are
// rejected; a non-key column is rejected - no arbitrary first row per
// group.
func (c *compiler) compileGroupSelectExprs(exprs *sqlparser.SelectExprs, p *plan) error {
	if exprs == nil || len(exprs.Exprs) == 0 {
		return unsupportedf("empty SELECT list")
	}
	for _, se := range exprs.Exprs {
		switch e := se.(type) {
		case *sqlparser.StarExpr:
			return unsupportedf("SELECT * in an aggregate query (project group keys and aggregates explicitly; COUNT(*) counts rows)")
		case *sqlparser.AliasedExpr:
			if e.As.NotEmpty() {
				return unsupportedf("column aliases (AS)")
			}
			if err := c.compileGroupProjExpr(e.Expr, p); err != nil {
				return err
			}
		default:
			return unsupportedf("SELECT expression %T (only group keys, aggregates, literals or ? placeholders)", se)
		}
	}
	return nil
}

// compileGroupProjExpr compiles one SELECT-list expression of a
// grouped query into a phase-2 projection term.
func (c *compiler) compileGroupProjExpr(e sqlparser.Expr, p *plan) error {
	if _, isAggr := e.(sqlparser.AggrFunc); isAggr {
		ar, err := c.compileAggregate(e)
		if err != nil {
			return err
		}
		p.columns = append(p.columns, ar.label)
		p.proj = append(p.proj, projTerm{
			label: ar.label,
			def:   ar.def,
			eval:  aggSlotExpr(ar.slot),
			kind:  projAggResult,
			slot:  ar.slot,
		})
		return nil
	}
	switch x := e.(type) {
	case *sqlparser.ColName:
		rc, err := c.res.resolveColumn(x)
		if err != nil {
			return err
		}
		slot, ok := c.groupKeyIndex[keyIdentity{ref: c.columnRef(rc)}]
		if !ok {
			return fmt.Errorf("dtelsql: column %q must appear in GROUP BY or inside an aggregate function (no arbitrary first row per group)", x.Name.String())
		}
		kg := &c.groupKeys[slot]
		p.columns = append(p.columns, kg.label)
		p.proj = append(p.proj, projTerm{
			label:  kg.label,
			def:    kg.def,
			eval:   keySlotExpr(slot),
			column: rc.name,
			ref:    c.columnRef(rc),
			kind:   projGroupKey,
			slot:   slot,
		})
	case *sqlparser.FuncExpr:
		if _, ok := lookupFuncs[x.Name.Lowered()]; !ok {
			return unsupportedf("%s in the SELECT list (only group keys, aggregates, literals or ? placeholders)", valueFeature(e))
		}
		l, label, err := c.compileLookup(x)
		if err != nil {
			return err
		}
		slot, ok := c.groupKeyIndex[keyIdentity{isLookup: true, lookup: lookupKeyOf(l)}]
		if !ok {
			return fmt.Errorf("dtelsql: attribute lookup %s must appear in GROUP BY or inside an aggregate function (no arbitrary first row per group)", l.describe())
		}
		kg := &c.groupKeys[slot]
		p.columns = append(p.columns, label)
		p.proj = append(p.proj, projTerm{
			label:  label,
			def:    kg.def,
			eval:   keySlotExpr(slot),
			lookup: l,
			kind:   projGroupKey,
			slot:   slot,
		})
	case *sqlparser.Literal, *sqlparser.Argument, *sqlparser.NullVal, sqlparser.BoolVal:
		// Constants are allowed outside aggregates in a grouped
		// query (doc/16: "apart from literals and binds already
		// allowed in predicates"); they evaluate the same for
		// every group.
		v, err := c.compileValueExpr(e)
		if err != nil {
			return err
		}
		label := constLabel(e)
		term := projTerm{
			label: label,
			def:   constDef(e, label),
			eval:  v,
			kind:  projConst,
		}
		if arg, ok := e.(*sqlparser.Argument); ok {
			// Card 35 (R4): record the bind ordinal so execute can
			// specialize the COPIED output metadata from this
			// execution's normalized arguments. compileValueExpr
			// above already validated and registered the ordinal
			// through bindOrdinal, so re-parsing the vitess-generated
			// name here cannot fail and does not double-register.
			if m := bindVarName.FindStringSubmatch(arg.Name); m != nil {
				if ord, aerr := strconv.Atoi(m[1]); aerr == nil {
					term.bindOrd = ord
				}
			}
		}
		p.columns = append(p.columns, label)
		p.proj = append(p.proj, term)
	case *sqlparser.BinaryExpr:
		// Card 38: binary arithmetic in the SELECT list of a
		// grouped query - phase 2, so leaves resolve to group key
		// slots, finalized aggregate slots, literals and binds.
		// Ungrouped columns are rejected even buried inside
		// arithmetic (phase-2 leaf resolution). The outer scope is
		// restored on every return. This root is PROJECTED, so its
		// label is rendered once here for the header (review 4 R6).
		outerPhase2 := c.phase2
		c.phase2 = true
		root, err := c.compileArithRoot(x, true)
		c.phase2 = outerPhase2
		if err != nil {
			return err
		}
		p.columns = append(p.columns, root.label)
		p.proj = append(p.proj, projTerm{
			label:   root.label,
			def:     root.def(),
			eval:    root.valueExpr(),
			kind:    projArith,
			numRoot: root,
		})
	default:
		return unsupportedf("%s in the SELECT list (only group keys, aggregates, literals or ? placeholders)", valueFeature(e))
	}
	return nil
}

// compileGroupOrderBy compiles the ORDER BY of a grouped query
// (doc/16): group keys, aggregate calls and constants, ASC/DESC. The
// terms evaluate on the finalized group (phase 2); the stable sort
// keeps first-seen group order for ties.
func (c *compiler) compileGroupOrderBy(orderBy sqlparser.OrderBy, p *plan) error {
	for _, o := range orderBy {
		term := orderTerm{}
		if _, isAggr := o.Expr.(sqlparser.AggrFunc); isAggr {
			ar, err := c.compileAggregate(o.Expr)
			if err != nil {
				return err
			}
			term.kind = orderAggResult
			term.slot = ar.slot
			term.eval = aggSlotExpr(ar.slot)
		} else {
			switch x := o.Expr.(type) {
			case *sqlparser.ColName:
				rc, err := c.res.resolveColumn(x)
				if err != nil {
					return err
				}
				slot, ok := c.groupKeyIndex[keyIdentity{ref: c.columnRef(rc)}]
				if !ok {
					return fmt.Errorf("dtelsql: ORDER BY column %q must appear in GROUP BY or inside an aggregate function (no arbitrary first row per group)", x.Name.String())
				}
				term.kind = orderGroupKey
				term.slot = slot
				term.column = rc.name
				term.ref = c.columnRef(rc)
				term.eval = keySlotExpr(slot)
			case *sqlparser.FuncExpr:
				if _, ok := lookupFuncs[x.Name.Lowered()]; !ok {
					return unsupportedf("ORDER BY %s (only group keys, aggregates, literals or ? placeholders)", valueFeature(o.Expr))
				}
				l, _, err := c.compileLookup(x)
				if err != nil {
					return err
				}
				slot, ok := c.groupKeyIndex[keyIdentity{isLookup: true, lookup: lookupKeyOf(l)}]
				if !ok {
					return fmt.Errorf("dtelsql: ORDER BY attribute lookup %s must appear in GROUP BY or inside an aggregate function (no arbitrary first row per group)", l.describe())
				}
				term.kind = orderGroupKey
				term.slot = slot
				term.lookup = l
				term.eval = keySlotExpr(slot)
			case *sqlparser.Literal, *sqlparser.Argument, *sqlparser.NullVal, sqlparser.BoolVal:
				// A constant order key is a stable no-op sort
				// (doc/16 allows literals and binds outside
				// aggregates); it is NOT positional - write the
				// key or aggregate explicitly.
				v, err := c.compileValueExpr(o.Expr)
				if err != nil {
					return err
				}
				term.kind = orderConst
				term.eval = v
			case *sqlparser.BinaryExpr:
				// Card 38: binary arithmetic in the ORDER BY of a
				// grouped query - phase 2 over the finalized group.
				// An expression absent from SELECT works: the term
				// evaluates its own tree. The outer scope is
				// restored on every return. Non-projected root: its
				// label renders only on demand for errors (review 4
				// R6), never read for a header.
				outerPhase2 := c.phase2
				c.phase2 = true
				root, err := c.compileArithRoot(x, false)
				c.phase2 = outerPhase2
				if err != nil {
					return err
				}
				term.kind = orderArith
				term.eval = root.valueExpr()
				term.numRoot = root
			default:
				return unsupportedf("ORDER BY %s (only group keys, aggregates, literals or ? placeholders)", valueFeature(o.Expr))
			}
		}
		switch o.Direction {
		case sqlparser.AscOrder:
		case sqlparser.DescOrder:
			term.desc = true
		default:
			return unsupportedf("ORDER BY direction %v", o.Direction)
		}
		p.orderBy = append(p.orderBy, term)
	}
	return nil
}

// keySlotExpr compiles a phase-2 read of one finalized group key slot.
// The candidate input is ignored; the value comes from evalCtx.cur.
func keySlotExpr(slot int) valueExpr {
	return func(_ *candidate, ctx *evalCtx) (driver.Value, error) {
		if ctx.cur == nil || slot < 0 || slot >= len(ctx.cur.keys) {
			return nil, fmt.Errorf("dtelsql: internal error: group key slot %d outside the finalized group", slot)
		}
		return ctx.cur.keys[slot], nil
	}
}

// aggSlotExpr compiles a phase-2 read of one finalized aggregate
// result slot. The candidate input is ignored; the value comes from
// evalCtx.cur.
func aggSlotExpr(slot int) valueExpr {
	return func(_ *candidate, ctx *evalCtx) (driver.Value, error) {
		if ctx.cur == nil || slot < 0 || slot >= len(ctx.cur.results) {
			return nil, fmt.Errorf("dtelsql: internal error: aggregate result slot %d outside the finalized group", slot)
		}
		return ctx.cur.results[slot], nil
	}
}

// constLabel returns the canonical output label of a constant
// projection term, fixed at Prepare: the literal's rendered SQL text,
// TRUE/FALSE/NULL, or ? for a placeholder.
func constLabel(e sqlparser.Expr) string {
	switch n := e.(type) {
	case *sqlparser.Argument:
		return "?"
	case sqlparser.BoolVal:
		if bool(n) {
			return "TRUE"
		}
		return "FALSE"
	case *sqlparser.NullVal:
		return "NULL"
	default:
		return sqlparser.String(e)
	}
}

// constDef returns the output metadata of a constant projection term.
// Literal types are known at Prepare; a ? placeholder and NULL carry
// no type information, so they get an empty dbType (scan type any,
// empty database type name) and nullable metadata - the honest
// Prepare-time answer (doc/16 leaves constant typing open; logged in
// doc/07).
func constDef(e sqlparser.Expr, label string) columnDef {
	switch n := e.(type) {
	case *sqlparser.Literal:
		switch n.Type {
		case sqlparser.IntVal:
			return columnDef{name: label, dbType: "BIGINT"}
		case sqlparser.StrVal:
			return columnDef{name: label, dbType: "TEXT"}
		case sqlparser.DecimalVal, sqlparser.FloatVal:
			return columnDef{name: label, dbType: "DOUBLE"}
		}
	case sqlparser.BoolVal:
		return columnDef{name: label, dbType: "BOOL"}
	}
	return columnDef{name: label, dbType: "", nullable: true}
}

// ---------------------------------------------------------------------------
// Execution: per-execution group state, accumulation and finalization
// (doc/16 sketch 2). All mutable state lives here, in one Rows - never
// in the plan or the Stmt, so a prepared plan stays concurrency-safe.
// ---------------------------------------------------------------------------

// accState is one aggregate's mutable accumulation state within one
// group (doc/16 sketch 2): a count for COUNT and AVG, a seen bit for
// SUM/MIN/MAX, an integer sum, a compensated float64 sum (running sum
// plus compensation) and the retained MIN/MAX extremum.
type accState struct {
	count    int64        // COUNT(*) / COUNT(x) running count; checked addition
	isum     int64        // integer SUM running total; checked addition
	fsum     float64      // compensated summation: running sum
	fcomp    float64      // compensated summation: correction term
	acount   int64        // AVG count of non-NULL inputs
	seen     bool         // SUM/MIN/MAX saw a non-NULL input
	extremum driver.Value // MIN/MAX retained value (strings owned)
}

// group is one group's retained state (doc/16 sketch 1): the key
// values (strings copied at creation) and the aggregate states. It
// retains no record, scanner buffer or pointer to a joined pair.
type group struct {
	keys   []driver.Value
	states []accState
}

// groupState is one grouped execution's mutable state (card 32): the
// budget counter (shared with the join for a grouped join, ISSUE
// 11(j); fresh otherwise), the groups in insertion order, the encoded
// key index (nil for a global group) and the output cursor.
type groupState struct {
	budget  *joinBudget
	groups  []group
	index   map[string]int // encoded key -> group index; nil when global
	gpos    int            // streaming output cursor
	keyVals []driver.Value // reused key evaluation scratch
	enc     []byte         // reused key encoding scratch
	scratch []driver.Value // reused finalize results scratch
	view    groupView      // reused phase-2 input view
}

// encodeGroupKey appends the typed, length-delimited encoding of one
// key tuple to buf (doc/16 sketch 2): each component carries an
// explicit type tag - 0x00 NULL, 0x01 bool, 0x02 int64 (8 bytes big
// endian), 0x03 float64 (8 bytes big endian, -0 normalized to +0),
// 0x04 string (4-byte big-endian length plus exact bytes) - so
// ("a:b","c") and ("a","b:c") encode differently, NULL differs from
// every value, and integers never collide with their text spelling.
// Nonfinite numeric keys are rejected. The map key is string(buf),
// which copies the bytes.
func encodeGroupKey(buf []byte, vals []driver.Value, keys []groupKey) ([]byte, error) {
	for i, v := range vals {
		label := "?"
		if i < len(keys) {
			label = keys[i].label
		}
		switch t := v.(type) {
		case nil:
			buf = append(buf, 0x00)
		case bool:
			buf = append(buf, 0x01)
			if t {
				buf = append(buf, 0x01)
			} else {
				buf = append(buf, 0x00)
			}
		case int64:
			buf = append(buf, 0x02)
			var b [8]byte
			u := uint64(t)
			for j := 0; j < 8; j++ {
				b[j] = byte(u >> uint(56-8*j))
			}
			buf = append(buf, b[:]...)
		case float64:
			if math.IsNaN(t) || math.IsInf(t, 0) {
				return nil, fmt.Errorf("GROUP BY key %s: nonfinite numeric value %v rejected (NaN and infinities cannot be group keys)", label, t)
			}
			if t == 0 {
				t = 0 // -0 and +0 are one key
			}
			buf = append(buf, 0x03)
			var b [8]byte
			u := math.Float64bits(t)
			for j := 0; j < 8; j++ {
				b[j] = byte(u >> uint(56-8*j))
			}
			buf = append(buf, b[:]...)
		case string:
			buf = append(buf, 0x04)
			var b [4]byte
			u := uint32(len(t))
			for j := 0; j < 4; j++ {
				b[j] = byte(u >> uint(24-8*j))
			}
			buf = append(buf, b[:]...)
			buf = append(buf, t...)
		default:
			return nil, fmt.Errorf("GROUP BY key %s: unsupported value type %T", label, v)
		}
	}
	return buf, nil
}

// cloneKeyValue copies one retained key value so no retained string
// can pin a larger input buffer (doc/16 sketch 2: "copy any retained
// strings that could pin larger input buffers"). Non-string values are
// immutable and shared as-is.
func cloneKeyValue(v driver.Value) driver.Value {
	if s, ok := v.(string); ok {
		return strings.Clone(s)
	}
	return v
}

// addInt64Checked adds b to a, reporting overflow (doc/16: checked
// int64 addition for COUNT and integer SUM - fail on the FIRST
// overflow, even if later terms might cancel it).
func addInt64Checked(a, b int64) (int64, bool) {
	if b > 0 && a > math.MaxInt64-b || b < 0 && a < math.MinInt64-b {
		return 0, false
	}
	return a + b, true
}

// neumaierAdd performs one step of compensated (Neumaier) float64
// summation (doc/16: compensated summation for DOUBLE sums and
// averages). It returns false when the update produced a nonfinite
// intermediate, which the caller rejects.
func neumaierAdd(sum, comp, v float64) (float64, float64, bool) {
	t := sum + v
	if math.Abs(sum) >= math.Abs(v) {
		comp += (sum - t) + v
	} else {
		comp += (v - t) + sum
	}
	sum = t
	if math.IsNaN(sum) || math.IsInf(sum, 0) || math.IsNaN(comp) || math.IsInf(comp, 0) {
		return sum, comp, false
	}
	return sum, comp, true
}

// accumulateGroups runs the phase-1 accumulation over the whole
// candidate stream (doc/16 sketch 2): for each candidate passing
// WHERE, evaluate the keys, find or create the group in insertion
// order, and update every interned aggregate state, skipping NULL
// arguments except COUNT(*). A positive LIMIT cannot stop this scan;
// only the LIMIT 0 no-scan exception (exec.go) avoids it. On clean EOF
// it closes the inputs and releases any join index before
// finalization. Errors are sticky via fail/failRow.
func (r *Rows) accumulateGroups() error {
	gp := r.plan.group
	gs := r.gstate
	if gp.global {
		// Initialize the single global group BEFORE reading the
		// first candidate (doc/16): empty input still yields one
		// row (0 or NULLs). A global group skips key encoding and
		// map allocation.
		charge := groupEntryAllowanceBytes + int64(len(gp.aggs))*groupAccAllowanceBytes
		if err := gs.budget.chargeGroup(charge, "group"); err != nil {
			return r.fail(err)
		}
		gs.groups = append(gs.groups, group{states: make([]accState, len(gp.aggs))})
		gs.budget.rows++
		gs.budget.groups++ // card 36, R10: group paths count retained rows
	} else {
		gs.index = make(map[string]int)
	}
	for {
		cand, err := r.nextPassing()
		if errors.Is(err, io.EOF) {
			// Scan finished cleanly: complete the inputs and
			// release any join index before finalization (doc/16
			// sketch 2). Card 36 (R7): the completion is
			// centralized in completeInput; a close failure fails
			// the query instead of being discarded.
			r.scanning = false
			if cerr := r.completeInput(); cerr != nil {
				r.err = cerr
				return cerr
			}
			return nil
		}
		if err != nil {
			return err // already sticky via fail/failRow
		}
		if err := r.pollCtx(); err != nil {
			return r.fail(err)
		}
		var g *group
		if gp.global {
			g = &gs.groups[0]
		} else {
			if cap(gs.keyVals) < len(gp.keys) {
				gs.keyVals = make([]driver.Value, len(gp.keys))
			}
			vals := gs.keyVals[:len(gp.keys)]
			for i := range gp.keys {
				v, kerr := gp.keys[i].eval(cand, r.ectx)
				if kerr != nil {
					return r.failRow(kerr, cand.line)
				}
				vals[i] = v
			}
			gs.enc, err = encodeGroupKey(gs.enc[:0], vals, gp.keys)
			if err != nil {
				return r.failRow(err, cand.line)
			}
			if idx, ok := gs.index[string(gs.enc)]; ok {
				g = &gs.groups[idx]
			} else {
				// New group: reserve before growth (doc/16
				// sketch 3) - encoded key bytes, hash overhead,
				// group capacity, accumulator storage and the
				// retained key string copies. Card 36 (R10): the
				// key slots use the ONE architecture-aware
				// driver.Value slot allowance (16 bytes on
				// amd64), converted to int64 before the
				// multiplication.
				charge := int64(len(gs.enc)) + groupKeyAllowanceBytes + groupEntryAllowanceBytes +
					driverValueSlotBytes*int64(len(vals)) + int64(len(gp.aggs))*groupAccAllowanceBytes
				for _, v := range vals {
					if s, ok := v.(string); ok {
						charge += int64(len(s))
					}
				}
				if err := gs.budget.chargeGroup(charge, "group"); err != nil {
					return r.fail(err)
				}
				cloned := make([]driver.Value, len(vals))
				for i, v := range vals {
					cloned[i] = cloneKeyValue(v)
				}
				gs.index[string(gs.enc)] = len(gs.groups)
				gs.groups = append(gs.groups, group{keys: cloned, states: make([]accState, len(gp.aggs))})
				gs.budget.rows++
				gs.budget.groups++ // card 36, R10: group paths count retained rows
				g = &gs.groups[len(gs.groups)-1]
			}
		}
		if err := r.updateAggregateStates(g, cand); err != nil {
			return err // already sticky via fail/failRow
		}
	}
}

// failAgg attributes an accumulator failure to the aggregate input's
// bound side (card 36, R13): the error names the file, physical line
// and source alias of the record that supplied the TRIGGERING value -
// not the left line (cand.line), which previously blamed logs line 1
// for a SUM over right-side span durations that overflowed on the
// second right line. An error already wrapped with its owning side's
// context (sideError, from a conversion inside the input evaluation)
// passes through unwrapped. A spec with no bound input (COUNT(*)) is
// pair-dependent - it counts pairs, not values - so in a join both
// partners' file, line and alias are named. Single-table scans keep
// the ordinary file+line shape byte-identical (slot 0's line is
// cand.line there).
func (r *Rows) failAgg(err error, spec *aggSpec, cand *candidate) error {
	var se *sideError
	if errors.As(err, &se) {
		return r.fail(err)
	}
	side := -1
	if spec.ident.isLookup {
		side = spec.ident.lookup.side
	} else if spec.kind != aggCountStar && spec.kind != aggCountWhen {
		// Card 38: a conditional count has no single bound input
		// (its predicate may reference several columns of either
		// side), so it attributes like COUNT(*) - pair-dependent.
		side = spec.ident.ref.side
	}
	if side >= 0 && side < len(cand.recs) {
		if rec := cand.recs[side]; rec != nil {
			if sw, ok := rec.(*sideWrapRecord); ok {
				return r.fail(sw.wrap(err))
			}
			if side == 0 {
				// Single-table scan: slot 0's record line IS
				// cand.line in every production path, so the
				// ordinary file+line shape stays byte-identical.
				return r.failRow(err, cand.line)
			}
			return r.failRow(err, rec.lineNo())
		}
	}
	if spec.kind == aggCountStar || spec.kind == aggCountWhen {
		// Pair-dependent: no single triggering value exists, so
		// name every present partner.
		var partners []string
		for _, rec := range cand.recs {
			if rec == nil {
				continue
			}
			if sw, ok := rec.(*sideWrapRecord); ok {
				partners = append(partners, fmt.Sprintf("%s: line %d (source %q)", sw.file, rec.lineNo(), sw.alias))
			} else {
				partners = append(partners, fmt.Sprintf("%s: line %d", r.srcName, rec.lineNo()))
			}
		}
		if len(partners) > 1 {
			return r.fail(fmt.Errorf("dtelsql: scan %s: %w", strings.Join(partners, " and "), err))
		}
	}
	return r.failRow(err, cand.line)
}

// failGroup attributes a finalized-group error - finalization itself,
// or the HAVING, ORDER BY or projection evaluation over the finalized
// group - to the group by its 1-based FIRST-SEEN ordinal (review 3
// R7): previously these errors carried no group identity at all, so
// "SELECT sev, 1 / (COUNT(*)-1) FROM logs GROUP BY sev" failed without
// saying which group's count made the divisor zero. Phase-2
// evaluation reads only the finalized group view (group key and
// aggregate slots through evalCtx.cur), never a scan record, so no
// sideError can arrive here; group key VALUES are never echoed (they
// are data, like bound values) - the ordinal alone identifies the
// group, and the first-seen order is the order gs.groups holds them
// in. Budget and context errors are not group-evaluation errors and
// keep their own shapes.
func (r *Rows) failGroup(err error, ord int) error {
	return r.fail(fmt.Errorf("dtelsql: group %d (first-seen order): %w", ord, err))
}

// updateAggregateStates updates every interned aggregate state of one
// group from one candidate passing WHERE (doc/16 sketch 2): evaluate
// each required scalar input once, skip NULL arguments except
// COUNT(*), and apply the per-operation accumulation rules - checked
// int64 addition for COUNT and integer SUM (fail on the FIRST
// overflow), compensated float64 summation for DOUBLE sums and
// averages with nonfinite intermediates rejected, a seen bit for
// SUM/MIN/MAX and a count for AVG. Errors are attributed to the bound
// aggregate input's side and the triggering record's line (failAgg,
// card 36 R13) and made sticky.
func (r *Rows) updateAggregateStates(g *group, cand *candidate) error {
	gp := r.plan.group
	gs := r.gstate
	for i := range gp.aggs {
		spec := &gp.aggs[i]
		st := &g.states[i]
		if spec.kind == aggCountStar {
			// COUNT(*) counts rows even when every field
			// is NULL - including NULL-extended join
			// partners.
			n, ok := addInt64Checked(st.count, 1)
			if !ok {
				return r.failAgg(fmt.Errorf("COUNT(*) overflow: more than %d rows in one group", math.MaxInt64), spec, cand)
			}
			st.count = n
			continue
		}
		if spec.kind == aggCountWhen {
			// Card 38: the conditional count evaluates its
			// immutable predicate with full WHERE semantics on
			// the current candidate. A true predicate adds one
			// with the existing checked count increment; a false
			// predicate skips ONLY this counter. The group is
			// always formed first (this runs per candidate that
			// passed WHERE, after the group lookup), so a group
			// with no matches - and the empty global group -
			// finalizes to a non-nullable BIGINT zero.
			match, werr := spec.when(cand, r.ectx)
			if werr != nil {
				return r.failAgg(werr, spec, cand)
			}
			if !match {
				continue
			}
			n, ok := addInt64Checked(st.count, 1)
			if !ok {
				return r.failAgg(fmt.Errorf("%s overflow: more than %d matching rows in one group", spec.label, math.MaxInt64), spec, cand)
			}
			st.count = n
			continue
		}
		v, verr := spec.input(cand, r.ectx)
		if verr != nil {
			// An aggregate input used only by HAVING or
			// ORDER BY still fails here, before any group
			// is emitted (doc/16).
			return r.failAgg(verr, spec, cand)
		}
		if v == nil {
			continue // NULL arguments are skipped, except COUNT(*)
		}
		if f, ok := v.(float64); ok && (math.IsNaN(f) || math.IsInf(f, 0)) {
			return r.failAgg(fmt.Errorf("%s: nonfinite input value %v rejected", spec.label, f), spec, cand)
		}
		switch spec.kind {
		case aggCount:
			n, ok := addInt64Checked(st.count, 1)
			if !ok {
				return r.failAgg(fmt.Errorf("%s overflow: more than %d non-NULL values in one group", spec.label, math.MaxInt64), spec, cand)
			}
			st.count = n
		case aggSum:
			if spec.inputDef.dbType == "DOUBLE" {
				f, ok := v.(float64)
				if !ok {
					return r.failAgg(fmt.Errorf("%s: input is %T, expected a DOUBLE value", spec.label, v), spec, cand)
				}
				sum, comp, finite := neumaierAdd(st.fsum, st.fcomp, f)
				if !finite {
					return r.failAgg(fmt.Errorf("%s: nonfinite intermediate sum rejected", spec.label), spec, cand)
				}
				st.fsum, st.fcomp = sum, comp
			} else {
				n, ok := v.(int64)
				if !ok {
					return r.failAgg(fmt.Errorf("%s: input is %T, expected a BIGINT value", spec.label, v), spec, cand)
				}
				s, ok := addInt64Checked(st.isum, n)
				if !ok {
					// Fail on the FIRST overflow; never
					// promote to DOUBLE silently (doc/16).
					return r.failAgg(fmt.Errorf("%s: integer overflow summing %d (checked int64 addition; the query fails on the first overflow even if later terms might cancel it)", spec.label, n), spec, cand)
				}
				st.isum = s
			}
			st.seen = true
		case aggAvg:
			// AVG has its own floating accumulator and
			// count (doc/16): integer inputs convert to
			// float64 per value (rounding above 2^53 is
			// documented), so an average of two MaxInt64
			// values never touches an integer SUM state.
			var f float64
			if spec.inputDef.dbType == "DOUBLE" {
				fv, ok := v.(float64)
				if !ok {
					return r.failAgg(fmt.Errorf("%s: input is %T, expected a DOUBLE value", spec.label, v), spec, cand)
				}
				f = fv
			} else {
				nv, ok := v.(int64)
				if !ok {
					return r.failAgg(fmt.Errorf("%s: input is %T, expected a BIGINT value", spec.label, v), spec, cand)
				}
				f = float64(nv)
			}
			sum, comp, finite := neumaierAdd(st.fsum, st.fcomp, f)
			if !finite {
				return r.failAgg(fmt.Errorf("%s: nonfinite intermediate sum rejected", spec.label), spec, cand)
			}
			st.fsum, st.fcomp = sum, comp
			n, ok := addInt64Checked(st.acount, 1)
			if !ok {
				return r.failAgg(fmt.Errorf("%s overflow: more than %d non-NULL values in one group", spec.label, math.MaxInt64), spec, cand)
			}
			st.acount = n
		case aggMin, aggMax:
			if !st.seen {
				// Card 36 (R10): reserve the FIRST text
				// extremum BEFORE cloning it - the charge
				// precedes the allocation it pays for
				// (D118's pre-allocation invariant); previously
				// the value was cloned before its charge.
				if s, ok := v.(string); ok {
					if err := gs.budget.chargeGroup(int64(len(s)), "group"); err != nil {
						return r.fail(err)
					}
				}
				st.extremum = cloneKeyValue(v)
				st.seen = true
				continue
			}
			cmp := compareOrderValues(v, st.extremum)
			if (spec.kind == aggMin && cmp < 0) || (spec.kind == aggMax && cmp > 0) {
				// Replace the retained extremum. A longer
				// string counts its growth; the discarded
				// value's charge is released (doc/16
				// sketch 3: "MAX(TEXT) can replace a short
				// value with a much longer one. Count that
				// growth too").
				var oldLen, newLen int64
				if s, ok := st.extremum.(string); ok {
					oldLen = int64(len(s))
				}
				if s, ok := v.(string); ok {
					newLen = int64(len(s))
				}
				if newLen > 0 {
					if err := gs.budget.chargeGroup(newLen, "group"); err != nil {
						return r.fail(err)
					}
				}
				st.extremum = cloneKeyValue(v)
				if oldLen > 0 {
					gs.budget.release(oldLen)
				}
			}
		}
	}
	return nil
}

// finalizeGroup computes one group's phase-2 input view (doc/16
// sketch 2): the retained key values plus each aggregate's finalized
// result. COUNT states are non-nullable; SUM/MIN/MAX/AVG read NULL
// when no non-NULL input was seen. Nonfinite floating results are
// rejected. The view reuses per-execution scratch; the caller finishes
// evaluating the group before the next finalizeGroup call.
func (r *Rows) finalizeGroup(g *group) (*groupView, error) {
	gp := r.plan.group
	gs := r.gstate
	if cap(gs.scratch) < len(gp.aggs) {
		gs.scratch = make([]driver.Value, len(gp.aggs))
	}
	results := gs.scratch[:len(gp.aggs)]
	for i := range gp.aggs {
		spec := &gp.aggs[i]
		st := &g.states[i]
		var v driver.Value
		switch spec.kind {
		case aggCountStar, aggCount, aggCountWhen:
			v = st.count
		case aggSum:
			if st.seen {
				if spec.inputDef.dbType == "DOUBLE" {
					res := st.fsum + st.fcomp
					if math.IsNaN(res) || math.IsInf(res, 0) {
						return nil, fmt.Errorf("dtelsql: %s: nonfinite result rejected", spec.label)
					}
					v = res
				} else {
					v = st.isum
				}
			}
		case aggAvg:
			if st.acount > 0 {
				res := (st.fsum + st.fcomp) / float64(st.acount)
				if math.IsNaN(res) || math.IsInf(res, 0) {
					return nil, fmt.Errorf("dtelsql: %s: nonfinite result rejected", spec.label)
				}
				v = res
			}
		case aggMin, aggMax:
			if st.seen {
				v = st.extremum
			}
		}
		results[i] = v
	}
	gs.view.keys = g.keys
	gs.view.results = results
	return &gs.view, nil
}

// bufferGroupRows finalizes every group, applies HAVING, projects the
// survivors into the existing order buffer (charged to the group
// budget, phase "sort" - doc/16: sorting of aggregate output is
// charged to grouping) and sorts stably, keeping first-seen group
// order for ties.
func (r *Rows) bufferGroupRows() error {
	gp := r.plan.group
	gs := r.gstate
	for gi := range gs.groups {
		if err := r.pollCtx(); err != nil {
			return r.fail(err)
		}
		// Review 3 R7: finalized-group errors carry the 1-based
		// first-seen group ordinal (failGroup).
		ord := gi + 1
		view, err := r.finalizeGroup(&gs.groups[gi])
		if err != nil {
			return r.failGroup(err, ord)
		}
		r.ectx.cur = view
		if gp.having != nil {
			match, herr := gp.having(nil, r.ectx)
			if herr != nil {
				return r.failGroup(herr, ord)
			}
			if !match {
				continue
			}
		}
		slots := driverValueSlotBytes * int64(len(r.orderBy)+len(r.cols))
		if err := gs.budget.chargeGroup(slots+groupBufRowAllowanceBytes, "sort"); err != nil {
			return r.fail(err)
		}
		br := bufRow{
			keys: make([]driver.Value, len(r.orderBy)),
			vals: make([]driver.Value, len(r.cols)),
		}
		for i, term := range r.orderBy {
			v, cerr := term.eval(nil, r.ectx)
			if cerr != nil {
				return r.failGroup(cerr, ord)
			}
			br.keys[i] = v
		}
		for i, pj := range r.projs {
			v, cerr := pj.eval(nil, r.ectx)
			if cerr != nil {
				return r.failGroup(cerr, ord)
			}
			br.vals[i] = v
		}
		var strBytes int64
		for _, v := range br.keys {
			if s, ok := v.(string); ok {
				strBytes += int64(len(s))
			}
		}
		for _, v := range br.vals {
			if s, ok := v.(string); ok {
				strBytes += int64(len(s))
			}
		}
		if err := gs.budget.chargeGroup(strBytes, "sort"); err != nil {
			return r.fail(err)
		}
		r.buf = append(r.buf, br)
		gs.budget.rows++
		gs.budget.outputs++ // card 36, R10: buffered outputs counted separately
	}
	r.ectx.cur = nil
	return r.sortBuffer()
}

// nextGrouped serves one grouped query (card 32): the first call runs
// the whole accumulation (a positive LIMIT cannot stop the input scan,
// doc/16), then either fills and sorts the order buffer or streams
// surviving groups in first-seen order, applying the output LIMIT.
func (r *Rows) nextGrouped(dest []driver.Value) error {
	if r.scanning {
		if err := r.accumulateGroups(); err != nil {
			return err
		}
		if len(r.orderBy) > 0 {
			if err := r.bufferGroupRows(); err != nil {
				return err
			}
		}
	}
	if len(r.orderBy) > 0 {
		// Serve the sorted aggregate output exactly like
		// nextOrdered: LIMIT applies to publication only.
		if r.pos >= len(r.buf) || (r.limit >= 0 && r.served >= r.limit) {
			r.done = true
			return io.EOF
		}
		if err := r.pollCtx(); err != nil {
			return r.fail(err)
		}
		copy(dest, r.buf[r.pos].vals)
		r.pos++
		r.served++
		return nil
	}
	gs := r.gstate
	gp := r.plan.group
	for gs.gpos < len(gs.groups) {
		g := &gs.groups[gs.gpos]
		gs.gpos++
		if err := r.pollCtx(); err != nil {
			return r.fail(err)
		}
		// Review 3 R7: finalized-group errors carry the 1-based
		// first-seen group ordinal (failGroup); gpos was already
		// incremented, so it IS the current group's ordinal.
		ord := gs.gpos
		view, err := r.finalizeGroup(g)
		if err != nil {
			return r.failGroup(err, ord)
		}
		r.ectx.cur = view
		if gp.having != nil {
			match, herr := gp.having(nil, r.ectx)
			if herr != nil {
				return r.failGroup(herr, ord)
			}
			if !match {
				continue
			}
		}
		for i, pj := range r.projs {
			v, perr := pj.eval(nil, r.ectx)
			if perr != nil {
				return r.failGroup(perr, ord)
			}
			dest[i] = v
		}
		r.n++
		if r.limit >= 0 && r.n >= r.limit {
			// Output LIMIT: the input scan already ran to
			// completion; only publication stops here.
			r.done = true
		}
		return nil
	}
	r.ectx.cur = nil
	r.done = true
	return io.EOF
}
