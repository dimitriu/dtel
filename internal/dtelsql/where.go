package dtelsql

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"vitess.io/vitess/go/vt/sqlparser"
)

// This file compiles the whitelisted WHERE expressions into closures
// and defines their evaluation semantics (card 8). WHERE is evaluated
// per decoded line during the scan, so non-matching rows are never
// materialized (doc/00-synthesis.md sec 2.4): the closures read columns
// lazily through the record interface.
//
// Semantics (documented deviations from full SQL; two-valued
// filtering, not SQL three-valued logic - card 8 D21, card 21):
//   - Any comparison with a NULL operand is false (rows are filtered
//     out), except IS NULL / IS NOT NULL which test for NULL.
//   - Negation is plain boolean negation of the positive form:
//     NOT (x IN ...) and x NOT IN agree, and NOT (x LIKE ...) and
//     x NOT LIKE agree. With a NULL operand the positive form is
//     false, so both negated spellings select the row (GOAL.md
//     decision 8, card 21; the LIKE alignment answers the review's
//     open question, decision D62).
//   - An unordered numeric operand (NaN - from a bound math.NaN()
//     argument or a string strconv.ParseFloat accepts, e.g. "NaN")
//     makes every comparison operator false, including !=: NaN never
//     falls through to equality (card 21, finding 2, decision D60).
//     Infinity stays ordered. Textual exact match is unaffected:
//     val_text = 'NaN' compares strings.
//   - Type mismatches never match: a comparison between values of
//     incompatible types (e.g. a string column and an integer literal)
//     is false for every operator, including !=. The one exception is
//     string-vs-numeric, where the string side is parsed as a number
//     when possible (so ts_ns > '1797076800000000001' works); a string
//     that does not parse is a mismatch. For LIKE the mismatch branch
//     follows the same plain-negation rule as NULL (decision 8, card
//     34 R5): the positive form is false and NOT LIKE is its negation.
//   - int64 vs float64 comparisons convert to float64 and can lose
//     precision above 2^53; use integer literals for ts_ns.
//   - LIKE is case-sensitive with % (any sequence) and _ (one
//     character) wildcards and backslash as the escape character.
//   - IN/NOT IN with NULL elements: NULL elements never match, and
//     NOT IN is the plain negation of IN.

// likeCache is the per-execution compiled-pattern cache of one LIKE
// predicate (card 21, finding 1, decision D59). It lives in evalCtx,
// so every execution of a plan - including concurrent executions of
// a reused prepared statement - gets its own cache.
type likeCache struct {
	pat string
	re  *regexp.Regexp
}

// compileBoolExpr compiles one boolean expression.
func (c *compiler) compileBoolExpr(e sqlparser.Expr) (predicate, error) {
	switch n := e.(type) {
	case *sqlparser.AndExpr:
		left, err := c.compileBoolExpr(n.Left)
		if err != nil {
			return nil, err
		}
		right, err := c.compileBoolExpr(n.Right)
		if err != nil {
			return nil, err
		}
		return func(in *candidate, ctx *evalCtx) (bool, error) {
			l, err := left(in, ctx)
			if err != nil || !l {
				return false, err
			}
			return right(in, ctx)
		}, nil
	case *sqlparser.OrExpr:
		left, err := c.compileBoolExpr(n.Left)
		if err != nil {
			return nil, err
		}
		right, err := c.compileBoolExpr(n.Right)
		if err != nil {
			return nil, err
		}
		return func(in *candidate, ctx *evalCtx) (bool, error) {
			l, err := left(in, ctx)
			if err != nil || l {
				return l, err
			}
			return right(in, ctx)
		}, nil
	case *sqlparser.NotExpr:
		operand, err := c.compileBoolExpr(n.Expr)
		if err != nil {
			return nil, err
		}
		return func(in *candidate, ctx *evalCtx) (bool, error) {
			v, err := operand(in, ctx)
			return !v, err
		}, nil
	case *sqlparser.ComparisonExpr:
		return c.compileComparison(n)
	case *sqlparser.IsExpr:
		return c.compileIs(n)
	case sqlparser.BoolVal:
		v := bool(n)
		return func(_ *candidate, _ *evalCtx) (bool, error) { return v, nil }, nil
	default:
		// Card 32: the clause name comes from the compiler; review 3
		// R7 sets and restores it around every clause compilation
		// (the SELECT list, WHERE, HAVING, ORDER BY), independently
		// of the row/group evaluation scope. The zero value keeps
		// the pre-card-32 message.
		clause := c.clause
		if clause == "" {
			clause = "WHERE"
		}
		return nil, unsupportedf("%s in %s", valueFeature(e), clause)
	}
}

// compileComparison compiles one comparison: the six ordering operators,
// IN / NOT IN and LIKE / NOT LIKE.
func (c *compiler) compileComparison(n *sqlparser.ComparisonExpr) (predicate, error) {
	if n.Modifier != sqlparser.Missing {
		return nil, unsupportedf("ANY/ALL comparison modifiers")
	}
	if n.Escape != nil {
		return nil, unsupportedf("LIKE ... ESCAPE")
	}
	switch n.Operator {
	case sqlparser.EqualOp, sqlparser.NotEqualOp, sqlparser.LessThanOp,
		sqlparser.LessEqualOp, sqlparser.GreaterThanOp, sqlparser.GreaterEqualOp:
		left, err := c.compileValueExpr(n.Left)
		if err != nil {
			return nil, err
		}
		right, err := c.compileValueExpr(n.Right)
		if err != nil {
			return nil, err
		}
		op := n.Operator
		return func(in *candidate, ctx *evalCtx) (bool, error) {
			lv, err := left(in, ctx)
			if err != nil {
				return false, err
			}
			rv, err := right(in, ctx)
			if err != nil {
				return false, err
			}
			if lv == nil || rv == nil {
				return false, nil // NULL comparison: not true
			}
			cmp, ok := compareForWhere(lv, rv)
			if !ok {
				return false, nil // type mismatch never matches
			}
			return applyOp(op, cmp), nil
		}, nil
	case sqlparser.InOp, sqlparser.NotInOp:
		left, err := c.compileValueExpr(n.Left)
		if err != nil {
			return nil, err
		}
		tuple, ok := n.Right.(sqlparser.ValTuple)
		if !ok {
			return nil, unsupportedf("IN with %s (only a value list)", valueFeature(n.Right))
		}
		elems := make([]valueExpr, 0, len(tuple))
		for _, e := range tuple {
			ve, err := c.compileValueExpr(e)
			if err != nil {
				return nil, err
			}
			elems = append(elems, ve)
		}
		negate := n.Operator == sqlparser.NotInOp
		return func(in *candidate, ctx *evalCtx) (bool, error) {
			lv, err := left(in, ctx)
			if err != nil {
				return false, err
			}
			// A NULL left operand never matches IN, so matched stays
			// false and NOT IN - the plain negation of IN - selects
			// the row, exactly like NOT (x IN ...) (GOAL.md decision
			// 8, card 21: both spellings must agree).
			matched := false
			if lv != nil {
				for _, ve := range elems {
					ev, err := ve(in, ctx)
					if err != nil {
						return false, err
					}
					if ev == nil {
						continue // NULL elements never match
					}
					if cmp, ok := compareForWhere(lv, ev); ok && cmp == 0 {
						matched = true
						break
					}
				}
			}
			if negate {
				return !matched, nil
			}
			return matched, nil
		}, nil
	case sqlparser.LikeOp, sqlparser.NotLikeOp:
		left, err := c.compileValueExpr(n.Left)
		if err != nil {
			return nil, err
		}
		right, err := c.compileValueExpr(n.Right)
		if err != nil {
			return nil, err
		}
		negate := n.Operator == sqlparser.NotLikeOp
		// Card 35 (R9): remember where the pattern comes from, so a
		// compilation error can name the origin WITHOUT echoing the
		// pattern itself - a bound pattern is argument data, and the
		// wrapped regexp error can include it too (syntax.Error
		// carries the offending expression).
		patOrigin := "a query literal"
		if arg, ok := n.Right.(*sqlparser.Argument); ok {
			patOrigin = "a bind variable"
			if m := bindVarName.FindStringSubmatch(arg.Name); m != nil {
				patOrigin = "placeholder v" + m[1]
			}
		}
		// The compiled pattern is cached per EXECUTION in evalCtx,
		// not in this closure: a plan can be executed concurrently
		// and with different arguments (a reused prepared statement),
		// so mutable cache state must not be shared across executions
		// (card 21, finding 1, decision D59). The cache compiles when
		// it is empty or the pattern changed - an empty pattern is a
		// valid pattern and must compile too; the old code skipped
		// compilation when the pattern equaled the zero-value lastPat
		// "", calling MatchString on a nil *regexp.Regexp.
		c.likeSeq++
		slot := c.likeSeq
		return func(in *candidate, ctx *evalCtx) (bool, error) {
			lv, err := left(in, ctx)
			if err != nil {
				return false, err
			}
			rv, err := right(in, ctx)
			if err != nil {
				return false, err
			}
			if lv == nil || rv == nil {
				// NULL operand: LIKE is false and NOT LIKE is its
				// plain negation, so both spellings agree
				// (decision 8 principle, card 21, D62).
				return negate, nil
			}
			ls, lok := lv.(string)
			rs, rok := rv.(string)
			if !lok || !rok {
				// Type mismatch (LIKE needs two strings): the
				// positive form is false, so NOT LIKE is its plain
				// negation and selects the row - the same rule as
				// the NULL branch above, so "x NOT LIKE p" and
				// "NOT (x LIKE p)" agree on mismatched operands too
				// (GOAL.md decision 8 extended to the mismatch
				// branch, card 34 R5; previously both spellings
				// returned false here and disagreed).
				return negate, nil
			}
			cache := ctx.likeCaches[slot]
			if cache == nil || cache.re == nil || rs != cache.pat {
				re, err := likeToRegexp(rs)
				if err != nil {
					// Card 35 (R9): never quote the pattern and
					// never wrap the regexp error verbatim - both
					// can carry the pattern (bound argument data,
					// embedded newlines) into CI logs. Report the
					// pattern's origin and the syntax error code
					// only; the code is a fixed string, not data.
					code := "invalid pattern"
					var synErr *syntax.Error
					if errors.As(err, &synErr) {
						code = string(synErr.Code)
					}
					return false, fmt.Errorf("dtelsql: LIKE pattern from %s does not compile: %s (the pattern text is withheld from error messages)", patOrigin, code)
				}
				if ctx.likeCaches == nil {
					ctx.likeCaches = map[int]*likeCache{}
				}
				cache = &likeCache{pat: rs, re: re}
				ctx.likeCaches[slot] = cache
			}
			matched := cache.re.MatchString(ls)
			if negate {
				return !matched, nil
			}
			return matched, nil
		}, nil
	case sqlparser.NullSafeEqualOp:
		return nil, unsupportedf("operator <=>")
	case sqlparser.RegexpOp, sqlparser.NotRegexpOp:
		return nil, unsupportedf("operator REGEXP")
	default:
		return nil, unsupportedf("comparison operator %v", n.Operator)
	}
}

// compileIs compiles IS NULL / IS NOT NULL. Other IS operators
// (IS TRUE, IS FALSE, ...) are rejected.
func (c *compiler) compileIs(n *sqlparser.IsExpr) (predicate, error) {
	left, err := c.compileValueExpr(n.Left)
	if err != nil {
		return nil, err
	}
	switch n.Right {
	case sqlparser.IsNullOp:
		return func(in *candidate, ctx *evalCtx) (bool, error) {
			v, err := left(in, ctx)
			return v == nil, err
		}, nil
	case sqlparser.IsNotNullOp:
		return func(in *candidate, ctx *evalCtx) (bool, error) {
			v, err := left(in, ctx)
			return v != nil, err
		}, nil
	default:
		return nil, unsupportedf("IS operator %v (only IS NULL and IS NOT NULL)", n.Right)
	}
}

// scalarLeaf is one compiled non-arithmetic scalar expression (card
// 38): a column reference, attribute lookup, literal, ? placeholder,
// NULL or boolean literal, or (phase 2) a group key slot or aggregate
// result slot. compileValueExpr and the arithmetic compiler
// (expr.go compileArith) share this ONE leaf compiler, so leaf
// resolution - and its error messages - stays identical in every
// position (doc/21 sketch 2: one scalar compiler across parser.go
// projection and ordering, where.go compileValueExpr and the grouped
// equivalents in agg.go, with fast paths for plain columns and
// lookups retained). The extra fields describe the leaf for
// arithmetic typing, labels and identity; compileValueExpr itself
// keeps returning only the value expression, byte-identical to
// pre-card-38 behavior for every previously accepted query.
type scalarLeaf struct {
	eval     valueExpr
	kind     numKind   // numInt, numDouble, numVar (bind) or numNone
	bindOrd  int       // 1-based placeholder ordinal for ? leaves
	def      columnDef // declared metadata (columns, lookups, keys, aggregates, literals)
	nullable bool      // the leaf can read NULL
	label    string    // canonical label fragment (? for placeholders)
	isNull   bool      // an untyped NULL literal (rejected in arithmetic)
}

// compileValueExpr compiles one scalar expression: a column reference,
// a string/integer/float literal, NULL, a boolean literal, a ?
// placeholder, an attribute lookup (card 30) or, since card 38, a
// binary arithmetic expression (+, -, *, / - expr.go). Card 32: in
// phase 2 (compiler.phase2 - HAVING and the projection/ORDER BY of a
// grouped query) column references and lookups resolve to their GROUP
// BY key slot and aggregate calls to their interned result slot,
// reading the finalized group through evalCtx.cur; anywhere else
// aggregates keep the ordinary "functions or aggregates" rejection.
func (c *compiler) compileValueExpr(e sqlparser.Expr) (valueExpr, error) {
	if bin, ok := e.(*sqlparser.BinaryExpr); ok {
		// Card 38: arithmetic funnels through the shared scalar
		// compiler; the tree root is registered for per-execution
		// bind resolution (exec.go). This is a value position
		// (WHERE/HAVING comparison, IN/IS/LIKE operand, conditional-
		// count predicate operand), never a projected header, so the
		// root is non-projected and its label renders only on demand
		// for errors (review 4 R6).
		root, err := c.compileArithRoot(bin, false)
		if err != nil {
			return nil, err
		}
		return root.valueExpr(), nil
	}
	lf, err := c.compileLeaf(e)
	if err != nil {
		return nil, err
	}
	return lf.eval, nil
}

// compileLeaf compiles one non-arithmetic scalar leaf (see
// scalarLeaf). The eval closures and error messages are byte-identical
// to the pre-card-38 compileValueExpr switch.
func (c *compiler) compileLeaf(e sqlparser.Expr) (scalarLeaf, error) {
	if c.phase2 {
		switch e.(type) {
		case *sqlparser.CountStar, *sqlparser.Count, *sqlparser.Sum,
			*sqlparser.Avg, *sqlparser.Min, *sqlparser.Max:
			ar, err := c.compileAggregate(e)
			if err != nil {
				return scalarLeaf{}, err
			}
			return scalarLeaf{
				eval:     aggSlotExpr(ar.slot),
				kind:     numKindOfType(ar.def.dbType),
				def:      ar.def,
				nullable: ar.def.nullable,
				label:    ar.label,
			}, nil
		}
		if _, isAggr := e.(sqlparser.AggrFunc); isAggr {
			return scalarLeaf{}, unsupportedf("aggregate %s (supported aggregates: COUNT(*), COUNT(x), SUM, MIN, MAX, AVG)", sqlparser.String(e))
		}
	}
	switch n := e.(type) {
	case *sqlparser.ColName:
		// Card 26: the reference resolves through the source resolver
		// to a bound ref (source slot + canonical name); the compiled
		// closure captures the ref so card 27 can route it through
		// the candidate input's value(ref) accessor.
		rc, err := c.res.resolveColumn(n)
		if err != nil {
			return scalarLeaf{}, err
		}
		if c.phase2 {
			// Card 32: a phase-2 column must resolve to a group
			// key by expression identity - no arbitrary first
			// row per group (doc/16).
			slot, ok := c.groupKeyIndex[keyIdentity{ref: c.columnRef(rc)}]
			if !ok {
				return scalarLeaf{}, fmt.Errorf("dtelsql: column %q must appear in GROUP BY or inside an aggregate function (no arbitrary first row per group)", n.Name.String())
			}
			kg := &c.groupKeys[slot]
			return scalarLeaf{
				eval:     keySlotExpr(slot),
				kind:     numKindOfType(kg.def.dbType),
				def:      kg.def,
				nullable: kg.def.nullable,
				label:    kg.label,
			}, nil
		}
		rf := c.columnRef(rc)
		// The leaf metadata applies the LEFT-join nullability rule
		// (outputRef): a right-side column reads NULL on unmatched
		// rows, so arithmetic over it is nullable. The eval closure
		// is unchanged (plainRefExpr over the plain columnRef).
		def := c.outputRef(rc).def
		return scalarLeaf{
			eval:     plainRefExpr(rf),
			kind:     numKindOfType(def.dbType),
			def:      def,
			nullable: def.nullable,
			// Review 3 R7, reconciled with review 4 R5-R6: the label
			// keeps the source qualifier in a join for an EXPLICITLY
			// qualified reference and renders an unqualified, uniquely
			// resolved reference bare (columnLabel), so a computed
			// column's label and error text name the side the operand
			// came from without expanding every leaf with the alias.
			label: c.columnLabel(rc),
		}, nil
	case *sqlparser.FuncExpr:
		// Card 30: the four attribute accessors are accepted as
		// scalar values in WHERE (comparisons, IN, LIKE, IS NULL);
		// every other function keeps the pre-card-30 rejection.
		if _, ok := lookupFuncs[n.Name.Lowered()]; ok {
			l, lbl, err := c.compileLookup(n)
			if err != nil {
				return scalarLeaf{}, err
			}
			if c.phase2 {
				// Card 32: a phase-2 lookup must resolve to a
				// group key by its card-30 identity.
				slot, ok := c.groupKeyIndex[keyIdentity{isLookup: true, lookup: lookupKeyOf(l)}]
				if !ok {
					return scalarLeaf{}, fmt.Errorf("dtelsql: attribute lookup %s must appear in GROUP BY or inside an aggregate function (no arbitrary first row per group)", l.describe())
				}
				kg := &c.groupKeys[slot]
				return scalarLeaf{
					eval:     keySlotExpr(slot),
					kind:     numKindOfType(kg.def.dbType),
					def:      kg.def,
					nullable: kg.def.nullable,
					label:    kg.label,
				}, nil
			}
			meta := l.meta(lbl)
			kind := numNone
			if l.fn.asInt {
				kind = numInt
			}
			return scalarLeaf{
				eval:     l.valueExpr(),
				kind:     kind,
				def:      meta,
				nullable: true,
				label:    lbl,
			}, nil
		}
		// Review 3 R7: a value-position rejection names the
		// containing clause when the compiler has one
		// (valueFeatureClause), so it is clause-accurate instead of
		// clause-less.
		return scalarLeaf{}, unsupportedf("%s", c.valueFeatureClause(e))
	case *sqlparser.Literal:
		v, err := c.compileLiteral(n)
		if err != nil {
			return scalarLeaf{}, err
		}
		lf := scalarLeaf{eval: v, label: sqlparser.String(n)}
		switch n.Type {
		case sqlparser.IntVal:
			lf.kind = numInt
			lf.def = columnDef{name: lf.label, dbType: "BIGINT"}
		case sqlparser.DecimalVal, sqlparser.FloatVal:
			lf.kind = numDouble
			lf.def = columnDef{name: lf.label, dbType: "DOUBLE"}
		case sqlparser.StrVal:
			lf.kind = numNone
			lf.def = columnDef{name: lf.label, dbType: "TEXT"}
		}
		return lf, nil
	case *sqlparser.Argument:
		ord, err := c.bindOrdinal(n)
		if err != nil {
			return scalarLeaf{}, err
		}
		// On the driver paths ctx.args is already normalized at
		// execute entry (exec.go normalizeArgs, card 22 finding 9),
		// so this argValue call is a defensive pass-through; it keeps
		// directly-constructed evalCtx values (tests, fuzz) working.
		return scalarLeaf{
			eval: func(_ *candidate, ctx *evalCtx) (driver.Value, error) {
				return argValue(ctx.args[ord-1], ord)
			},
			kind:    numVar,
			bindOrd: ord,
			label:   "?",
		}, nil
	case *sqlparser.NullVal:
		return scalarLeaf{
			eval:     func(_ *candidate, _ *evalCtx) (driver.Value, error) { return nil, nil },
			kind:     numNone,
			nullable: true,
			label:    "NULL",
			isNull:   true,
		}, nil
	case sqlparser.BoolVal:
		v := bool(n)
		lbl := "FALSE"
		if v {
			lbl = "TRUE"
		}
		return scalarLeaf{
			eval:  func(_ *candidate, _ *evalCtx) (driver.Value, error) { return v, nil },
			kind:  numNone,
			def:   columnDef{name: lbl, dbType: "BOOL"},
			label: lbl,
		}, nil
	default:
		// Review 3 R7: clause-accurate value-position rejection (see
		// the FuncExpr case above).
		return scalarLeaf{}, unsupportedf("%s", c.valueFeatureClause(e))
	}
}

// valueFeatureClause returns the value-position rejection feature name
// of one expression, suffixed with the containing clause when the
// compiler has one set (review 3 R7): "functions or aggregates in
// WHERE" instead of the clause-less "functions or aggregates". With no
// clause set the pre-R7 name is kept byte-identical.
func (c *compiler) valueFeatureClause(e sqlparser.Expr) string {
	if c.clause != "" {
		return valueFeature(e) + " in " + c.clause
	}
	return valueFeature(e)
}

// compileLiteral compiles a string, integer or float literal.
// Hexadecimal, bit and date/time literals are rejected.
func (c *compiler) compileLiteral(lit *sqlparser.Literal) (valueExpr, error) {
	switch lit.Type {
	case sqlparser.StrVal:
		v := lit.Val
		return func(_ *candidate, _ *evalCtx) (driver.Value, error) { return v, nil }, nil
	case sqlparser.IntVal:
		n, err := strconv.ParseInt(lit.Val, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("dtelsql: integer literal %q out of int64 range", lit.Val)
		}
		return func(_ *candidate, _ *evalCtx) (driver.Value, error) { return n, nil }, nil
	case sqlparser.DecimalVal, sqlparser.FloatVal:
		f, err := strconv.ParseFloat(lit.Val, 64)
		if err != nil {
			return nil, fmt.Errorf("dtelsql: invalid float literal %q", lit.Val)
		}
		return func(_ *candidate, _ *evalCtx) (driver.Value, error) { return f, nil }, nil
	default:
		return nil, unsupportedf("literal type %v (only string, integer and float literals)", lit.Type)
	}
}

// argValue converts one bound placeholder argument to a comparison
// value. database/sql delivers driver.Value types; []byte is treated
// as a string, time.Time is rejected. On the driver paths this runs
// once per argument at execute entry (exec.go normalizeArgs, card 22
// finding 9) so the conversion copies the caller's buffer out of the
// way; the per-row call in the Argument closure is a pass-through on
// already-normalized values.
func argValue(v driver.Value, ord int) (driver.Value, error) {
	switch t := v.(type) {
	case nil, int64, float64, bool, string:
		return t, nil
	case []byte:
		return string(t), nil
	case time.Time:
		return nil, fmt.Errorf("dtelsql: placeholder $%d: time.Time arguments are not supported", ord)
	default:
		return nil, fmt.Errorf("dtelsql: placeholder $%d: unsupported argument type %T", ord, v)
	}
}

// applyOp applies a comparison operator to a comparison result
// (-1, 0, +1).
func applyOp(op sqlparser.ComparisonExprOperator, cmp int) bool {
	switch op {
	case sqlparser.EqualOp:
		return cmp == 0
	case sqlparser.NotEqualOp:
		return cmp != 0
	case sqlparser.LessThanOp:
		return cmp < 0
	case sqlparser.LessEqualOp:
		return cmp <= 0
	case sqlparser.GreaterThanOp:
		return cmp > 0
	case sqlparser.GreaterEqualOp:
		return cmp >= 0
	}
	return false
}

// compareForWhere compares two non-NULL values for WHERE evaluation.
// ok is false when the types are incompatible: every operator then
// evaluates to false. A string operand facing a numeric operand is
// parsed as a number when possible - as int64 first, so integer
// strings keep full precision (float64 alone would lose digits above
// 2^53, which is the ts_ns range). An unordered numeric operand
// (NaN) also yields ok=false, so no operator - including != - ever
// matches it (card 21, finding 2, decision D60).
func compareForWhere(lv, rv driver.Value) (cmp int, ok bool) {
	if isNumeric(lv) && isNumeric(rv) {
		return compareNumericWhere(lv, rv)
	}
	if ls, lok := lv.(string); lok {
		if rs, rok := rv.(string); rok {
			return strings.Compare(ls, rs), true
		}
		if isNumeric(rv) {
			if n, kok := coerceNumericString(ls); kok {
				return compareNumericWhere(n, rv)
			}
		}
		return 0, false
	}
	if isNumeric(lv) {
		if rs, rok := rv.(string); rok {
			if n, kok := coerceNumericString(rs); kok {
				return compareNumericWhere(lv, n)
			}
		}
		return 0, false
	}
	if lb, lok := lv.(bool); lok {
		if rb, rok := rv.(bool); rok {
			switch {
			case lb == rb:
				return 0, true
			case !lb:
				return -1, true
			default:
				return 1, true
			}
		}
	}
	return 0, false
}

// coerceNumericString parses a string operand as a number for
// comparison against a numeric operand: int64 first (exact), then
// float64.
func coerceNumericString(s string) (driver.Value, bool) {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n, true
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil {
		return f, true
	}
	return nil, false
}

// isNumeric reports whether v is an int64 or float64.
func isNumeric(v driver.Value) bool {
	switch v.(type) {
	case int64, float64:
		return true
	}
	return false
}

// isNaN reports whether v is a float64 NaN (unordered).
func isNaN(v driver.Value) bool {
	f, ok := v.(float64)
	return ok && math.IsNaN(f)
}

// compareNumericWhere compares two numeric operands for WHERE
// evaluation. An unordered operand (NaN - from a bound math.NaN()
// argument or a string strconv.ParseFloat accepts, e.g. "NaN") makes
// every comparison operator false, including !=, exactly like a NULL
// operand or a type mismatch: NaN never falls through to equality
// (card 21, finding 2, decision D60). Infinity stays ordered.
// Textual exact match is unaffected: val_text = 'NaN' compares
// strings and never reaches this function.
func compareNumericWhere(a, b driver.Value) (int, bool) {
	if isNaN(a) || isNaN(b) {
		return 0, false
	}
	return compareNumeric(a, b), true
}

// compareNumeric compares two numeric values. Two int64s compare
// exactly; any float64 involved converts both to float64 (precision
// above 2^53 is lost - documented). WHERE evaluation must go through
// compareNumericWhere, which rejects unordered (NaN) operands first;
// compareNumeric itself is also used by the ORDER BY total order
// (rows.go), whose keys are column values no reader can emit as NaN.
func compareNumeric(a, b driver.Value) int {
	ai, aIsInt := a.(int64)
	bi, bIsInt := b.(int64)
	if aIsInt && bIsInt {
		switch {
		case ai < bi:
			return -1
		case ai > bi:
			return 1
		default:
			return 0
		}
	}
	af, bf := toFloat(a), toFloat(b)
	switch {
	case af < bf:
		return -1
	case af > bf:
		return 1
	default:
		return 0
	}
}

func toFloat(v driver.Value) float64 {
	switch t := v.(type) {
	case int64:
		return float64(t)
	case float64:
		return t
	}
	return 0
}

// likeToRegexp translates a SQL LIKE pattern to an anchored regexp:
// % matches any sequence (including newlines), _ matches one character,
// backslash escapes the next character. Matching is case-sensitive.
// Modeled on vitess's LikeToRegexp, but dot-all so multi-line log
// bodies match, and returning an error instead of panicking.
func likeToRegexp(pattern string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("(?s)^")
	for i := 0; i < len(pattern); {
		switch pattern[i] {
		case '\\':
			if i+1 < len(pattern) {
				_, size := utf8.DecodeRuneInString(pattern[i+1:])
				b.WriteString(regexp.QuoteMeta(pattern[i+1 : i+1+size]))
				i += 1 + size
			} else {
				b.WriteString(`\\`)
				i++
			}
		case '%':
			b.WriteString(".*")
			i++
		case '_':
			b.WriteString(".")
			i++
		default:
			j := i
			for j < len(pattern) && pattern[j] != '\\' && pattern[j] != '%' && pattern[j] != '_' {
				j++
			}
			b.WriteString(regexp.QuoteMeta(pattern[i:j]))
			i = j
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}
