package dtelsql

import (
	"database/sql/driver"
	"fmt"
	"math"
	"strings"

	"vitess.io/vitess/go/vt/sqlparser"
)

// Card 38 (doc/21-assertion-expressions-proposal.md feature 2): numeric
// arithmetic - binary +, -, * and / in SELECT, WHERE predicates, HAVING
// predicates and ORDER BY, including comparisons inside the conditional
// count. This file holds the shared scalar compiler's arithmetic half:
// the immutable expression tree (numExpr), its Prepare-time typing, the
// per-execution bottom-up bind resolution and the checked evaluation.
// The leaf half (compileLeaf) lives in where.go and is shared with
// compileValueExpr, so leaf resolution - and its error messages - stays
// identical in every position.
//
// Contract (doc/21 "Numeric expressions"):
//   - Vitess precedence, associativity and parentheses apply (the AST
//     already encodes them); only PlusOp, MinusOp, MultOp and DivOp are
//     whitelisted - unary expressions, DIV, remainder and bit operations
//     stay rejected.
//   - Row operands: numeric columns, attr_int/res_int lookups, numeric
//     literals and numeric binds. Group-phase operands: numeric group
//     keys, finalized numeric aggregates, literals and binds. Ungrouped
//     columns are rejected even buried inside arithmetic (phase-2 leaf
//     resolution).
//   - TEXT and BOOL operands - including numeric strings - are rejected
//     at Prepare; untyped NULL literals and nil binds are rejected
//     (nil binds at execution entry, before any scan is opened). A NULL
//     from a typed operand propagates.
//   - + - * on integers return BIGINT with EVERY intermediate checked
//     for int64 overflow, including MinInt64 * -1 - never silently
//     promoted. With any DOUBLE operand the operation uses float64.
//     Division always yields DOUBLE, including 1 / 2. Rounding above
//     2^53 is documented in README.
//   - Both operands evaluate left to right, propagating evaluation
//     errors; if either value is NULL the result is NULL before the
//     operator applies; otherwise zero divisors of either sign,
//     nonfinite operands and nonfinite results are errors - no integer
//     wrap, no infinity, no silent NULL on division by zero.
//   - Types are validated before scanning (Prepare for fixed operands,
//     execute entry for binds); values are evaluated only on reached
//     paths, preserving AND/OR short-circuiting.
//
// Per-execution state never lives in the tree: the plan carries the
// immutable roots (plan.numRoots) and exec.go resolves every root's
// variable operand types bottom up from the normalized arguments into
// ONE evalCtx.numKinds slice of plan.numNodes entries (indexed by the
// plan-wide node id) before the scan opens, so concurrent executions
// of one prepared statement each see their own result types (review 3
// R6, doc-18 ISSUE 29: previously one slice per root, each extending
// from zero to that root's largest id - quadratic in the projection
// width).

// numKind is the numeric type of one arithmetic operand or subtree.
type numKind int

const (
	numInt    numKind = iota // BIGINT: checked int64 arithmetic
	numDouble                // DOUBLE: float64 arithmetic
	numVar                   // resolved per execution from a bind ordinal
	numNone                  // not numeric (TEXT, BOOL, NULL) - rejected as an operand
)

// numKindOfType maps a declared column dbType to its arithmetic kind.
func numKindOfType(dbType string) numKind {
	switch dbType {
	case "BIGINT", "INT":
		return numInt
	case "DOUBLE":
		return numDouble
	}
	return numNone
}

// numKindDBType maps a resolved kind to its output column type name.
func numKindDBType(k numKind) string {
	switch k {
	case numInt:
		return "BIGINT"
	case numDouble:
		return "DOUBLE"
	}
	return ""
}

// combineNumKind computes a subtree's Prepare-time kind from its
// operator and children: division always yields DOUBLE; any DOUBLE
// child makes the subtree DOUBLE; a variable child makes it variable
// (unless already DOUBLE); otherwise integer.
func combineNumKind(op sqlparser.BinaryExprOperator, l, r numKind) numKind {
	if op == sqlparser.DivOp || l == numDouble || r == numDouble {
		return numDouble
	}
	if l == numVar || r == numVar {
		return numVar
	}
	return numInt
}

// isArithOp reports whether op is one of the four whitelisted
// arithmetic operators.
func isArithOp(op sqlparser.BinaryExprOperator) bool {
	switch op {
	case sqlparser.PlusOp, sqlparser.MinusOp, sqlparser.MultOp, sqlparser.DivOp:
		return true
	}
	return false
}

// arithOpSymbol renders one whitelisted operator for labels.
func arithOpSymbol(op sqlparser.BinaryExprOperator) string {
	switch op {
	case sqlparser.PlusOp:
		return "+"
	case sqlparser.MinusOp:
		return "-"
	case sqlparser.MultOp:
		return "*"
	case sqlparser.DivOp:
		return "/"
	}
	return "?"
}

// arithOpName names any binary operator for rejection messages (vitess
// v0.24.6's BinaryExprOperator has no String method).
func arithOpName(op sqlparser.BinaryExprOperator) string {
	switch op {
	case sqlparser.BitAndOp:
		return "&"
	case sqlparser.BitOrOp:
		return "|"
	case sqlparser.BitXorOp:
		return "^"
	case sqlparser.PlusOp:
		return "+"
	case sqlparser.MinusOp:
		return "-"
	case sqlparser.MultOp:
		return "*"
	case sqlparser.DivOp:
		return "/"
	case sqlparser.IntDivOp:
		return "DIV"
	case sqlparser.ModOp:
		return "%"
	case sqlparser.ShiftLeftOp:
		return "<<"
	case sqlparser.ShiftRightOp:
		return ">>"
	}
	return fmt.Sprintf("operator %d", int(op))
}

// numExpr is one node of an immutable arithmetic tree (plan-level,
// never mutated after Prepare). A leaf carries the compiled value
// expression of one scalar leaf (column, lookup, literal, bind or
// phase-2 slot) plus its Prepare-time kind; an internal node carries
// the operator and two children. id is a plan-wide dense index
// (compiler.numSeq) into the per-execution resolved-kinds slice;
// maxID sizes the on-the-fly slice of hand-built evaluation contexts.
type numExpr struct {
	// Leaf fields (left == nil).
	leaf     valueExpr // the leaf's compiled value expression
	leafKind numKind   // numInt, numDouble or numVar (bind leaf)
	bindOrd  int       // 1-based placeholder ordinal for bind leaves
	// Internal node fields (leaf == nil).
	op          sqlparser.BinaryExprOperator
	left, right *numExpr
	// Shared fields.
	id       int     // plan-wide dense node index
	maxID    int     // largest id in this subtree (on-the-fly slice sizing)
	typ      numKind // Prepare-time subtree kind
	nullable bool    // any leaf can read NULL
	// label is the leaf's own label fragment on a leaf node. On a tree
	// ROOT registered through compileArithRoot it is the fully rendered
	// tree label, rendered ONCE at registration - but only for a
	// PROJECTED root, whose label is the output header (review 3 R6,
	// narrowed by review 4 R6); a non-projected root's label stays empty
	// and error paths render their subtree label on demand with
	// renderLabel. Internal non-root nodes carry no label. Previously
	// every node stored a freshly concatenated label containing all
	// preceding text, which allocated quadratically for a long
	// left-associated expression.
	label string
}

// nextNumID allocates the next plan-wide dense node index.
func (c *compiler) nextNumID() int {
	c.numSeq++
	return c.numSeq - 1
}

// compileArithRoot compiles one arithmetic expression tree and
// registers its root for per-execution bind resolution (exec.go). Every
// arithmetic position - projection, ORDER BY, WHERE/HAVING comparisons,
// IN lists, IS NULL, LIKE operands and conditional-count predicates -
// funnels through here or through compileValueExpr's BinaryExpr case,
// which calls this same function.
//
// Review 3 R6 (doc-18 ISSUE 29): the tree label is rendered ONCE here,
// at the root, in one linear pass - projected roots read root.label for
// their column metadata, and error paths render their subtree label on
// demand with renderLabel. The old compiler stored a freshly
// concatenated label on EVERY node, rebuilding a label containing all
// preceding text per node at Prepare (quadratic for a long
// left-associated expression).
//
// Review 4 R6 (doc-18 ISSUE 42): the eager render happens ONLY for a
// PROJECTED root (projected=true), whose label is the output column
// header and metadata (parser.go/agg.go read root.label and root.def()).
// A non-projected root (WHERE/HAVING, ORDER BY, IN/IS/LIKE operands,
// conditional-count predicate operands) never has its stored label read -
// error paths render on demand with renderLabel, which walks the tree
// structure and leaf fragments and never touches the root's stored label
// - so its label stays empty until an error needs it ("avoid rendering
// nonprojected expressions until they are needed for errors").
func (c *compiler) compileArithRoot(e sqlparser.Expr, projected bool) (*numExpr, error) {
	root, err := c.compileArith(e)
	if err != nil {
		return nil, err
	}
	if projected {
		root.label = root.renderLabel()
	}
	c.numRoots = append(c.numRoots, root)
	return root, nil
}

// renderLabel returns the canonical operator-tree label of the subtree
// rooted at n (query text with ? placeholders), rendered ON DEMAND in
// one linear pass (review 3 R6). The output is byte-identical to the
// label the old compiler stored on every node; it is used for error
// messages, while projected roots get their label rendered once at
// registration (compileArithRoot).
func (n *numExpr) renderLabel() string {
	var b strings.Builder
	n.writeLabel(&b)
	return b.String()
}

// writeLabel writes n's subtree label into b, visiting every node
// exactly once - linear in the subtree size, never rebuilding a label
// that contains all preceding text per node.
func (n *numExpr) writeLabel(b *strings.Builder) {
	if n.leaf != nil {
		b.WriteString(n.label)
		return
	}
	b.WriteByte('(')
	n.left.writeLabel(b)
	b.WriteByte(' ')
	b.WriteString(arithOpSymbol(n.op))
	b.WriteByte(' ')
	n.right.writeLabel(b)
	b.WriteByte(')')
}

// compileArith compiles one arithmetic operand: a whitelisted
// BinaryExpr node recurses; anything else compiles as a leaf through
// the shared leaf compiler and is validated as a numeric operand.
func (c *compiler) compileArith(e sqlparser.Expr) (*numExpr, error) {
	bin, ok := e.(*sqlparser.BinaryExpr)
	if !ok {
		lf, err := c.compileLeaf(e)
		if err != nil {
			return nil, err
		}
		if lf.isNull {
			return nil, unsupportedf("untyped NULL literal in arithmetic (NULL propagation applies to typed operands; use a nullable column, lookup or aggregate)")
		}
		if lf.kind == numNone {
			return nil, unsupportedf("arithmetic operand %s is %s (only numeric columns, attr_int/res_int lookups, numeric literals and numeric binds are supported; TEXT and BOOL operands including numeric strings are rejected)", lf.label, lf.def.dbType)
		}
		id := c.nextNumID()
		return &numExpr{
			leaf:     lf.eval,
			leafKind: lf.kind,
			bindOrd:  lf.bindOrd,
			id:       id,
			maxID:    id,
			typ:      lf.kind,
			nullable: lf.nullable,
			label:    lf.label,
		}, nil
	}
	if !isArithOp(bin.Operator) {
		return nil, unsupportedf("arithmetic operator %s (only +, -, * and / are supported; unary expressions, DIV, remainder and bit operations stay rejected)", arithOpName(bin.Operator))
	}
	left, err := c.compileArith(bin.Left)
	if err != nil {
		return nil, err
	}
	right, err := c.compileArith(bin.Right)
	if err != nil {
		return nil, err
	}
	id := c.nextNumID()
	maxID := id
	if left.maxID > maxID {
		maxID = left.maxID
	}
	if right.maxID > maxID {
		maxID = right.maxID
	}
	// Review 3 R6: no per-node label here - internal nodes carry no
	// label; a projected root's label is rendered once in
	// compileArithRoot and error paths render on demand (renderLabel).
	return &numExpr{
		op:       bin.Operator,
		left:     left,
		right:    right,
		id:       id,
		maxID:    maxID,
		typ:      combineNumKind(bin.Operator, left.typ, right.typ),
		nullable: left.nullable || right.nullable,
	}, nil
}

// def returns the output column metadata of an arithmetic projection
// term, fixed at Prepare. It is called on tree ROOTS only, and only for
// PROJECTED roots, whose label was rendered once at registration
// (compileArithRoot, review 3 R6; the projected-only render is review 4
// R6). A tree whose kind is variable (it contains a bind and no DOUBLE
// operand) carries an empty dbType - the honest Prepare-time answer -
// and exec.go specializes the copied Rows.defs from this execution's
// resolved kind (the card-35 R4 mechanism applied to computed columns).
func (n *numExpr) def() columnDef {
	return columnDef{name: n.label, dbType: numKindDBType(n.typ), nullable: n.nullable}
}

// valueExpr compiles the tree root into a per-row value expression.
// The resolved operand kinds come from evalCtx.numKinds - ONE slice of
// plan.numNodes entries indexed by the plan-wide node id, populated by
// exec.go before the scan opens (review 3 R6; previously a map of
// per-root slices). A hand-built evalCtx (white-box tests, fuzz)
// carries no such slice and resolves on the fly from its own args,
// which keeps the fuzz never-panic invariant without weakening the
// production rule that invalid binds are rejected before any scan
// opens.
func (n *numExpr) valueExpr() valueExpr {
	root := n
	return func(in *candidate, ctx *evalCtx) (driver.Value, error) {
		kinds := ctx.numKinds
		if kinds == nil || root.maxID >= len(kinds) {
			var err error
			kinds, err = resolveNumTree(root, ctx.args)
			if err != nil {
				return nil, err
			}
		}
		return evalNumNode(root, kinds, in, ctx)
	}
}

// resolveNumTree resolves one tree's variable operand types bottom up
// for one execution, returning the kinds slice indexed by node id. It
// serves HAND-BUILT evaluation contexts (white-box tests, fuzz) whose
// arithmetic closures resolve on the fly; production executions resolve
// every root into the single plan-wide slice with resolveNumNode
// directly (exec.go, review 3 R6). A bind leaf must bind a numeric
// value: nil and non-numeric binds are rejected here - at execute entry
// in production, before any scan is opened, even when no output row
// would ever reach the expression.
func resolveNumTree(root *numExpr, args []driver.Value) ([]numKind, error) {
	kinds := make([]numKind, root.maxID+1)
	if err := resolveNumNode(root, args, kinds); err != nil {
		return nil, err
	}
	return kinds, nil
}

// resolveNumNode is the recursive bottom-up resolution step.
func resolveNumNode(n *numExpr, args []driver.Value, kinds []numKind) error {
	if n.leaf != nil {
		k := n.leafKind
		if k == numVar {
			if n.bindOrd < 1 || n.bindOrd > len(args) {
				return fmt.Errorf("dtelsql: internal error: arithmetic placeholder v%d outside the %d normalized arguments", n.bindOrd, len(args))
			}
			v := args[n.bindOrd-1]
			switch v.(type) {
			case int64:
				k = numInt
			case float64:
				k = numDouble
			case nil:
				// Card 35 (R9): never echo the argument value -
				// report the ordinal and the type only.
				return fmt.Errorf("dtelsql: arithmetic placeholder v%d is NULL (untyped NULL is not allowed in arithmetic; bind a numeric value)", n.bindOrd)
			default:
				return fmt.Errorf("dtelsql: arithmetic placeholder v%d has type %T, expected a numeric argument (argument values are never echoed in errors)", n.bindOrd, v)
			}
		}
		kinds[n.id] = k
		return nil
	}
	if err := resolveNumNode(n.left, args, kinds); err != nil {
		return err
	}
	if err := resolveNumNode(n.right, args, kinds); err != nil {
		return err
	}
	kinds[n.id] = combineNumKind(n.op, kinds[n.left.id], kinds[n.right.id])
	return nil
}

// evalNumNode evaluates one tree node against the candidate input (or
// the finalized group through evalCtx.cur for phase-2 leaves). Both
// operands evaluate left to right, propagating evaluation errors; if
// either value is NULL the result is NULL before the operator applies.
func evalNumNode(n *numExpr, kinds []numKind, in *candidate, ctx *evalCtx) (driver.Value, error) {
	if n.leaf != nil {
		return n.leaf(in, ctx)
	}
	lv, err := evalNumNode(n.left, kinds, in, ctx)
	if err != nil {
		return nil, err
	}
	rv, err := evalNumNode(n.right, kinds, in, ctx)
	if err != nil {
		return nil, err
	}
	if lv == nil || rv == nil {
		return nil, nil // NULL propagates before the operator
	}
	if kinds[n.id] == numDouble {
		return evalNumDouble(n, lv, rv)
	}
	return evalNumInt(n, lv, rv)
}

// evalNumInt applies +, - or * on two int64 operands with every
// intermediate checked for overflow - the query fails on the FIRST
// overflow, including MinInt64 * -1, and is never silently promoted to
// DOUBLE. Division never reaches here (it always resolves DOUBLE).
// Error messages render the node's subtree label on demand
// (renderLabel, review 3 R6) - byte-identical to the label the old
// compiler stored on every node.
func evalNumInt(n *numExpr, lv, rv driver.Value) (driver.Value, error) {
	a, ok := lv.(int64)
	if !ok {
		return nil, fmt.Errorf("dtelsql: internal error: integer arithmetic operand in %s is %T", n.renderLabel(), lv)
	}
	b, ok := rv.(int64)
	if !ok {
		return nil, fmt.Errorf("dtelsql: internal error: integer arithmetic operand in %s is %T", n.renderLabel(), rv)
	}
	var r int64
	var ok2 bool
	switch n.op {
	case sqlparser.PlusOp:
		r, ok2 = addInt64Checked(a, b)
	case sqlparser.MinusOp:
		r, ok2 = subInt64Checked(a, b)
	case sqlparser.MultOp:
		r, ok2 = mulInt64Checked(a, b)
	default:
		return nil, fmt.Errorf("dtelsql: internal error: operator %s in integer arithmetic expression %s", arithOpName(n.op), n.renderLabel())
	}
	if !ok2 {
		// Card 35 (R9): the message names the operator tree (query
		// text with ? placeholders), never operand values.
		return nil, fmt.Errorf("dtelsql: integer overflow in arithmetic expression %s (checked int64 arithmetic; the query fails on the first overflow, including MinInt64 * -1, and is never promoted to DOUBLE)", n.renderLabel())
	}
	return r, nil
}

// evalNumDouble applies one operator in float64. Integer operands
// convert per value (rounding above 2^53 is documented in README).
// Nonfinite operands and results are errors; a zero divisor of either
// sign is an error, never a silent NULL or infinity. Error messages
// render the node's subtree label on demand (renderLabel, review 3
// R6) - byte-identical to the old per-node label.
func evalNumDouble(n *numExpr, lv, rv driver.Value) (driver.Value, error) {
	a, ok := numToFloat(lv)
	if !ok {
		return nil, fmt.Errorf("dtelsql: internal error: numeric arithmetic operand in %s is %T", n.renderLabel(), lv)
	}
	b, ok := numToFloat(rv)
	if !ok {
		return nil, fmt.Errorf("dtelsql: internal error: numeric arithmetic operand in %s is %T", n.renderLabel(), rv)
	}
	if math.IsNaN(a) || math.IsInf(a, 0) || math.IsNaN(b) || math.IsInf(b, 0) {
		return nil, fmt.Errorf("dtelsql: nonfinite operand in arithmetic expression %s (NaN and infinities are rejected)", n.renderLabel())
	}
	var r float64
	switch n.op {
	case sqlparser.PlusOp:
		r = a + b
	case sqlparser.MinusOp:
		r = a - b
	case sqlparser.MultOp:
		r = a * b
	case sqlparser.DivOp:
		if b == 0 {
			// -0.0 == 0.0 in Go, so both zero signs are caught.
			return nil, fmt.Errorf("dtelsql: division by zero in arithmetic expression %s (a zero divisor of either sign is an error, not NULL and not infinity)", n.renderLabel())
		}
		r = a / b
	default:
		return nil, fmt.Errorf("dtelsql: internal error: operator %s in arithmetic expression %s", arithOpName(n.op), n.renderLabel())
	}
	if math.IsNaN(r) || math.IsInf(r, 0) {
		return nil, fmt.Errorf("dtelsql: nonfinite result in arithmetic expression %s (overflow to infinity is an error)", n.renderLabel())
	}
	return r, nil
}

// numToFloat converts one numeric driver.Value to float64.
func numToFloat(v driver.Value) (float64, bool) {
	switch t := v.(type) {
	case int64:
		return float64(t), true
	case float64:
		return t, true
	}
	return 0, false
}

// subInt64Checked subtracts b from a, reporting overflow. Written
// directly (not as addInt64Checked(a, -b)) because -b itself overflows
// when b is MinInt64.
func subInt64Checked(a, b int64) (int64, bool) {
	if b > 0 && a < math.MinInt64+b || b < 0 && a > math.MaxInt64+b {
		return 0, false
	}
	return a - b, true
}

// mulInt64Checked multiplies a and b, reporting overflow. The division
// check alone misses MinInt64 * -1 (Go defines MinInt64 / -1 =
// MinInt64), so that case - in both orientations - is tested first;
// every other overflow makes the wrapped product's quotient differ
// from a (the signs cannot realign).
func mulInt64Checked(a, b int64) (int64, bool) {
	if (a == math.MinInt64 && b == -1) || (b == math.MinInt64 && a == -1) {
		return 0, false
	}
	if a == 0 || b == 0 {
		return 0, true
	}
	r := a * b
	if r/b != a {
		return 0, false
	}
	return r, true
}
