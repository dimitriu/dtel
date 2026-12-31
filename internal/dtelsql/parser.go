package dtelsql

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"vitess.io/vitess/go/mysql/config"
	"vitess.io/vitess/go/vt/sqlparser"
)

// Card 8 (M4): SQL parsing is vitess.io/vitess/go/vt/sqlparser used
// PARSE-ONLY (GOAL.md decision 2; doc/00-synthesis.md sec 2.3). The
// parser produces the AST; this file whitelists the supported subset
// and compiles it into a plan of Go closures. Everything outside the
// subset is rejected with an "unsupported feature" error naming the
// feature. Supported subset:
//
//   - SELECT column list or * (plain columns and the four attribute
//     accessors attr/res/attr_int/res_int since card 30; no aliases,
//     other functions, literals or expressions)
//   - FROM one table (logs, spans since card 9, metrics since card
//     10) with an optional alias - with or without AS, since card 26;
//     the alias hides the original table name - or one JOIN between
//     two plain table leaves (card 26 binds sources, refs and ON keys
//     at Prepare; card 28 validates the LEAD-A2 key whitelist at
//     Prepare and executes the join)
//   - WHERE with comparisons (=, !=, <, <=, >, >=), AND/OR/NOT, IN,
//     LIKE, IS NULL / IS NOT NULL and ? placeholders
//   - ORDER BY column list ASC/DESC (plain columns or attribute
//     accessors since card 30; group keys, aggregates and constants in
//     a grouped query since card 32)
//   - LIMIT n or LIMIT ?
//   - GROUP BY plain columns or attribute accessors, HAVING, and the
//     aggregates COUNT(*), COUNT(x), SUM, MIN, MAX, AVG (card 32,
//     doc/16-aggregation-proposal.md; see agg.go)
//   - conditional counts COUNT(CASE WHEN predicate THEN 1 END) and
//     binary arithmetic + - * / in SELECT, WHERE, HAVING and ORDER BY
//     (card 38, doc/21-assertion-expressions-proposal.md features 1-2;
//     see expr.go and agg.go)
//
// Rejected: DISTINCT, CTEs, UNION, subqueries, functions other than
// the four attribute accessors and the six supported aggregates,
// window functions, non-SELECT statements, SELECT options,
// locking reads, column aliases, multi-level qualified names, OFFSET,
// hex/bit/date literals, REGEXP, <=>, named bind variables, attribute
// accessors in LIMIT, unsupported JOIN shapes (CROSS, RIGHT, NATURAL,
// STRAIGHT_JOIN, USING, missing ON, chained joins, comma lists,
// disallowed table pairs, non-equality or same-side ON terms, ON keys
// outside the LEAD-A2 whitelist - trace-only, span-only, non-key
// columns), qualified stars, SELECT * in an aggregate query, positional
// or literal GROUP BY keys, WITH ROLLUP, DISTINCT inside an aggregate,
// nested aggregates, aggregates outside SELECT/HAVING/ORDER BY,
// unsupported aggregate types, HAVING on an ordinary nonaggregate
// query, non-key columns in a grouped query, and anything else not
// listed above. Named bind variables (':name') are rejected at the
// SOURCE, before vitess normalization
// (scanSourceTokens below, card 24 finding 8, unified in card 34):
// vitess turns both '?' and an explicit ':v1' into the same
// *Argument node, so by AST time the two are indistinguishable and an
// explicit ':v2' can masquerade as a positional parameter.
//
// AST facts verified empirically against vitess v0.24.6 (the version
// in go.mod): parsing goes through a shared *sqlparser.Parser (immutable
// after New, safe for concurrent use); ? placeholders parse as
// *sqlparser.Argument named v1..vN in textual order; parentheses leave
// no AST node; IS NULL parses as *sqlparser.IsExpr; IN lists parse as
// sqlparser.ValTuple; multi-statement and empty input are rejected by
// the parser itself.

// parserOptions are the options the shared parser is built with. The
// named-bind source guard derives the versioned-comment version from
// the same options (parserCommentVersion below) so the two can never
// drift apart.
var parserOptions = sqlparser.Options{}

// sqlParser is shared by all planQuery calls; Parser is immutable
// after construction, so concurrent use is safe.
var sqlParser = sync.OnceValue(func() *sqlparser.Parser {
	p, err := sqlparser.New(parserOptions)
	if err != nil {
		panic(fmt.Sprintf("dtelsql: creating SQL parser: %v", err))
	}
	return p
})

// parserCommentVersion is the MySQL comment version the shared parser
// compares versioned comments (/*!NNNNN ... */) against, derived
// exactly the way sqlparser.New derives it from parserOptions: the
// option value, or vitess's own default when the option is empty
// (parser.go New: opts.MySQLServerVersion = config.DefaultMySQLVersion).
// Card 34 (R1): the source guards no longer mirror versioned-comment
// handling - the tokenizer itself parses a satisfied version's inner
// tokens for real and skips an unsatisfied version whole, so
// scanSourceTokens needs no version logic. This derivation remains
// because card-24 tests use it to construct boundary-version
// comments: a comment whose version is satisfied has its inner tokens
// parsed for real, so a named bind can hide inside one; a comment
// whose version is not satisfied is skipped whole, colons and all.
var parserCommentVersion = sync.OnceValue(func() string {
	v := parserOptions.MySQLServerVersion
	if v == "" {
		v = config.DefaultMySQLVersion
	}
	cv, err := sqlparser.ConvertMySQLVersionToCommentVersion(v)
	if err != nil {
		panic(fmt.Sprintf("dtelsql: deriving parser comment version: %v", err))
	}
	return cv
})

// bindVarName matches the auto-generated names vitess gives ? placeholders
// (v1, v2, ... in textual order).
var bindVarName = regexp.MustCompile(`^v([1-9][0-9]*)$`)

// planQuery parses one query string and compiles the whitelisted AST
// into a plan.
func planQuery(query string) (*plan, error) {
	// Card 34 (R1): ONE source-token pass over the vitess tokenizer
	// replaces the three independent textual walkers (card 22's paren
	// guard, card 24's named-bind guard, card 26's CROSS guard). The
	// tokenizer is the single source of token truth: COMMENT tokens are
	// skipped here exactly as the parser's Lex skips them, and active
	// (executable) versioned comments and nesting are handled by vitess
	// itself, so no comment spelling can hide a token from the guards
	// while remaining visible to the parser (or vice versa).
	findings := scanSourceTokens(query)
	// Card 22 (finding 6, decision D64): reject a parenthesized query
	// block BEFORE parsing. Vitess merges the inner and outer clauses
	// of "(SELECT ...) ORDER BY/LIMIT ..." into a single Select node
	// (verified empirically against v0.24.6: the parentheses leave no
	// AST trace, an absent outer LIMIT overwrites the inner one with
	// nil, and an outer LIMIT hides an inner OFFSET), so by the time
	// the whitelist runs the information is already lost and the
	// query looks like a simple unbounded SELECT.
	if findings.parenBlock {
		return nil, unsupportedf("parenthesized query blocks (a leading (SELECT ...) lets outer ORDER BY/LIMIT/OFFSET silently override the inner ones; write a single SELECT without surrounding parentheses)")
	}
	// Card 24 (finding 8, decision D71): reject explicit named binds at
	// the source, BEFORE vitess normalization turns them into generated
	// bind variables (see scanSourceTokens).
	if findings.namedBind != "" {
		return nil, namedBindError(findings.namedBind)
	}
	stmt, err := sqlParser().Parse(query)
	if err != nil {
		return nil, fmt.Errorf("dtelsql: parsing query: %w", err)
	}
	// Card 26 (doc/13 sketch 1): vitess v0.24.6 maps CROSS JOIN to the
	// same JoinType enum as plain JOIN (verified empirically), so the
	// spelling the AST loses is rejected here at the source. The guard
	// runs on the SUCCESSFULLY PARSED query: in a parseable query the
	// token sequence CROSS JOIN is always that join type (any other
	// use of the reserved word cross is a parse error), so the guard
	// cannot misfire, and unparseable input keeps its parse error.
	if findings.crossJoin {
		return nil, unsupportedf("CROSS JOIN (use JOIN, INNER JOIN, LEFT JOIN or LEFT OUTER JOIN with an ON condition)")
	}
	sel, ok := stmt.(*sqlparser.Select)
	if !ok {
		return nil, unsupportedf("%s", statementFeature(stmt))
	}
	c := &compiler{}
	p, err := c.compileSelect(sel)
	if err != nil {
		return nil, err
	}
	if err := c.checkBindVars(p); err != nil {
		return nil, err
	}
	return p, nil
}

// statementFeature names a non-SELECT statement for the
// unsupported-feature error.
func statementFeature(stmt sqlparser.Statement) string {
	switch stmt.(type) {
	case *sqlparser.Insert:
		return "INSERT statements (read-only SELECT only)"
	case *sqlparser.Update:
		return "UPDATE statements (read-only SELECT only)"
	case *sqlparser.Delete:
		return "DELETE statements (read-only SELECT only)"
	case *sqlparser.Union:
		return "UNION"
	case *sqlparser.Begin, *sqlparser.Commit, *sqlparser.Rollback:
		return "transaction statements (read-only driver)"
	case *sqlparser.Set:
		return "SET statements"
	case *sqlparser.CreateTable, *sqlparser.AlterTable, *sqlparser.DropTable,
		*sqlparser.RenameTable, *sqlparser.TruncateTable, *sqlparser.CreateDatabase,
		*sqlparser.DropDatabase, *sqlparser.AlterDatabase, *sqlparser.CreateView,
		*sqlparser.DropView:
		return "DDL statements (read-only SELECT only)"
	default:
		return fmt.Sprintf("statement type %T (only SELECT is supported)", stmt)
	}
}

// compiler holds the state of one whitelist compilation.
type compiler struct {
	table string // left (or single) source's canonical table
	// sources are the bound FROM sources in slot order and join the
	// bound JOIN spec (card 26; join is nil for a plain scan). res is
	// the source resolver every column reference and attribute-lookup
	// object resolves through (card 30, extended from one source to
	// the bound sources by card 26).
	sources []source
	join    *joinSpec
	res     *resolver
	// lookups interns the compiled attribute lookups of one plan by
	// (side, object, key, conversion), so repeated references share one
	// node and attr('x') never shares a value with attr_int('x')
	// (card 30, doc/14).
	lookups      map[lookupKey]*lookup
	bindOrdinals map[int]int // placeholder ordinal -> occurrences
	// identLabels memoizes labelIdent results for THIS plan compilation
	// only (review 5 R6, doc-18 ISSUE 54): the visible names of the
	// plan's at most two sources, so at most two entries. The map is
	// plan-scoped - discarding the plan reclaims it and any SQL backing
	// arrays its keys reference; the old process-wide sync.Map retained
	// every user alias (and the SQL storage behind substring keys)
	// forever.
	identLabels map[string]string
	// likeSeq numbers the LIKE predicates of one plan; each gets its
	// own per-execution pattern-cache slot in evalCtx (card 21,
	// finding 1, decision D59).
	likeSeq int
	// Card 32 (doc/16): grouping compilation state. phase2 switches
	// leaf resolution to the finalized-group slots (HAVING, and the
	// projection and ORDER BY of a grouped query); clause names the
	// boolean clause being compiled for error messages; groupKeys and
	// aggs collect the interned GROUP BY keys and aggregate states.
	phase2        bool
	clause        string
	groupKeys     []groupKey
	groupKeyIndex map[keyIdentity]int
	aggs          []aggSpec
	aggIndex      map[aggIdent]int
	// Card 38 (doc/21 features 1-2): numSeq allocates plan-wide
	// dense node ids for arithmetic trees, numRoots collects their
	// roots for per-execution bind resolution (exec.go), and whenSeq
	// numbers conditional-count predicates whose structural identity
	// cannot be established (they allocate separate states rather
	// than share one).
	numSeq   int
	numRoots []*numExpr
	whenSeq  int
}

// setClause switches the containing-clause name used in error
// messages (review 3 R7) and returns a restore function. The clause
// is set and restored around each clause compilation, INDEPENDENTLY
// of the row/group evaluation scope (phase2): a conditional-count
// predicate compiles in the row scope even when the call was written
// in HAVING, the SELECT list or ORDER BY, but its errors must still
// name the clause the call was written in - previously the clause
// leaked across clause boundaries (a SELECT-list error reported WHERE
// because WHERE compiled first; an ORDER BY error reported HAVING)
// and the zero value fell back to "WHERE". GROUP BY, LIMIT and the
// JOIN ON condition keep their own clause-named messages and never
// reach the clause-named defaults, so they are not switched here.
func (c *compiler) setClause(clause string) func() {
	outer := c.clause
	c.clause = clause
	return func() { c.clause = outer }
}

// compileSelect whitelists one *sqlparser.Select into a plan.
func (c *compiler) compileSelect(sel *sqlparser.Select) (*plan, error) {
	switch {
	case sel.With != nil:
		return nil, unsupportedf("CTEs (WITH)")
	case sel.Distinct:
		return nil, unsupportedf("DISTINCT")
	case sel.Cache != nil || sel.HighPriority || sel.StraightJoinHint ||
		sel.SQLSmallResult || sel.SQLBigResult || sel.SQLBufferResult || sel.SQLCalcFoundRows:
		return nil, unsupportedf("SELECT options (SQL_CACHE, HIGH_PRIORITY, STRAIGHT_JOIN, SQL_SMALL_RESULT, SQL_BIG_RESULT, SQL_BUFFER_RESULT, SQL_CALC_FOUND_ROWS)")
	case len(sel.Windows) > 0:
		return nil, unsupportedf("window functions")
	case sel.Into != nil:
		return nil, unsupportedf("SELECT ... INTO")
	case sel.Lock != sqlparser.NoLock:
		return nil, unsupportedf("locking reads (FOR UPDATE / FOR SHARE); the driver is read-only")
	}
	// Card 32 (doc/16): the blanket GROUP BY/HAVING rejections are
	// replaced by a narrow path. ALL clauses are inspected before
	// deciding the query is a plain scan (detectGrouping); a query
	// with no grouping work keeps the existing streaming path
	// byte-identical.

	if err := c.compileFrom(sel.From); err != nil {
		return nil, err
	}
	p := &plan{table: c.table, sources: c.sources, join: c.join, limit: -1}

	grouped, err := c.detectGrouping(sel)
	if err != nil {
		return nil, err
	}
	if grouped {
		if err := c.compileGroupQuery(sel, p); err != nil {
			return nil, err
		}
	} else {
		// Review 3 R7: set and restore the actual containing clause
		// around each clause compilation (setClause).
		restore := c.setClause("the SELECT list")
		err := c.compileSelectExprs(sel.SelectExprs, p)
		restore()
		if err != nil {
			return nil, err
		}
		if sel.Where != nil {
			restore = c.setClause("WHERE")
			pred, werr := c.compileBoolExpr(sel.Where.Expr)
			restore()
			if werr != nil {
				return nil, werr
			}
			p.where = pred
		}
		restore = c.setClause("ORDER BY")
		err = c.compileOrderBy(sel.OrderBy, p)
		restore()
		if err != nil {
			return nil, err
		}
	}
	if err := c.compileLimit(sel.Limit, p); err != nil {
		return nil, err
	}
	// Card 28 (LEAD-A2): the ON key whitelist is validated HERE, after
	// every clause has bound, so ordinary binding errors (unknown or
	// ambiguous column names) keep their precedence over the whitelist
	// rejection - doc/13 delivery step 3 requires the trace join's
	// bare-ts_ns query to remain an AMBIGUITY assertion, and a query
	// carrying both a binding error and a whitelist violation reports
	// the binding error. A cleanly bound join outside the whitelist
	// (trace-only ON, span-only ON, non-key columns, extra keys) is
	// rejected at Prepare with ErrUnsupported - trace-only with the
	// hint naming the missing second key (join-a left it binding and
	// failing at execution; ISSUE 9). The keys are normalized
	// trace-first for execution (join.go relies on keys[0] being the
	// trace equality).
	if c.join != nil {
		keys, err := validateJoinKeys(c.join.keys)
		if err != nil {
			return nil, err
		}
		c.join.keys = keys
	}
	// Card 38: hand the compiled arithmetic trees to the plan for
	// per-execution bind resolution (exec.go).
	p.numRoots = c.numRoots
	p.numNodes = c.numSeq
	return p, nil
}

// compileFrom whitelists the FROM clause (card 26, doc/13 delivery
// step 1): exactly one table expression, which is either a plain table
// leaf (compilePlainLeaf) or one JOIN node between two plain leaves
// (compileJoin). Comma lists, parenthesized table expressions and
// anything else stay unsupported.
func (c *compiler) compileFrom(from []sqlparser.TableExpr) error {
	if len(from) != 1 {
		return unsupportedf("multiple tables in FROM (comma lists); exactly one table or one JOIN is supported")
	}
	switch e := from[0].(type) {
	case *sqlparser.AliasedTableExpr:
		src, err := c.compilePlainLeaf(e)
		if err != nil {
			return err
		}
		c.sources = []source{src}
		c.table = src.table
		// Card 30: all column and lookup-object resolution goes
		// through the source resolver, instantiated with the bound
		// sources (one here, two for a JOIN after card 26).
		c.res = newResolver([]resSource{{name: src.visible, table: src.table, td: src.td}})
		return nil
	case *sqlparser.JoinTableExpr:
		return c.compileJoin(e)
	case *sqlparser.ParenTableExpr:
		return unsupportedf("parenthesized table expressions")
	default:
		return unsupportedf("table expression %T", from[0])
	}
}

// compilePlainLeaf validates one plain table leaf and binds it as a
// source (card 26). The pre-card-26 checks are unchanged (partitions,
// hints, column lists, derived tables, database qualifiers, unknown
// tables); the one behavior change is that a table alias - with or
// without AS - is now ACCEPTED: the alias becomes the source's visible
// name (lowercased, like the table name) and hides the original table
// name for the rest of the query (doc/13 SQL contract).
func (c *compiler) compilePlainLeaf(ate *sqlparser.AliasedTableExpr) (source, error) {
	if len(ate.Partitions) > 0 {
		return source{}, unsupportedf("PARTITIONS")
	}
	if len(ate.Hints) > 0 {
		return source{}, unsupportedf("index hints")
	}
	if len(ate.Columns) > 0 {
		return source{}, unsupportedf("table column lists")
	}
	tn, ok := ate.Expr.(sqlparser.TableName)
	if !ok {
		return source{}, unsupportedf("subqueries and derived tables in FROM")
	}
	if tn.Qualifier.NotEmpty() {
		return source{}, unsupportedf("qualified table names (db.table)")
	}
	name := tn.Name.String()
	td, ok := tables[strings.ToLower(name)]
	if !ok {
		return source{}, fmt.Errorf("dtelsql: unknown table %q (available tables: %s)", name, availableTables())
	}
	table := strings.ToLower(name)
	visible := table
	aliased := ate.As.NotEmpty()
	if aliased {
		visible = strings.ToLower(ate.As.String())
	}
	return source{table: table, visible: visible, td: td, aliased: aliased}, nil
}

// compileJoin binds one JOIN node (card 26, doc/13 sketch 1): two
// plain table leaves, a supported join type, an allowed table pair
// and an ON condition of column equalities across opposite sources.
// Everything binds at Prepare - sources, aliases, and later the refs
// in SELECT, ON, WHERE and ORDER BY. Card 28 adds the LEAD-A2 key
// whitelist validation (validateJoinKeys, called at the end of
// compileSelect so binding errors keep precedence) and lands
// execution in join.go.
func (c *compiler) compileJoin(jt *sqlparser.JoinTableExpr) error {
	left, err := c.joinLeaf(jt.LeftExpr, "left")
	if err != nil {
		return err
	}
	right, err := c.joinLeaf(jt.RightExpr, "right")
	if err != nil {
		return err
	}
	if left.visible == right.visible {
		// Both visible names are lowercased at binding, so the
		// comparison is already case-insensitive: `spans c JOIN
		// spans C` is a duplicate too.
		return fmt.Errorf("dtelsql: duplicate visible name %q in FROM (source names must be distinct; a self-join needs two explicit aliases, e.g. spans AS c JOIN spans AS p)", left.visible)
	}
	// Card 34 (R12): a self-join requires an EXPLICIT alias on EACH
	// leaf, not merely two different final visible names - one aliased
	// leaf plus one bare table leaf used to bind because only the
	// final spellings were compared. "AS spans" counts as explicit
	// (aliased records the presence of the alias, not its spelling).
	if left.table == right.table && !(left.aliased && right.aliased) {
		var missing string
		switch {
		case !left.aliased && !right.aliased:
			missing = "neither leaf has an explicit alias"
		case !left.aliased:
			missing = "the left leaf has no explicit alias"
		default:
			missing = "the right leaf has no explicit alias"
		}
		return fmt.Errorf("dtelsql: self-join needs two explicit aliases (one per leaf, e.g. %s AS c JOIN %s AS p): table %q appears on both sides but %s", left.table, left.table, left.table, missing)
	}
	c.sources = []source{left, right}
	c.table = left.table
	c.res = newResolver([]resSource{
		{name: left.visible, table: left.table, td: left.td},
		{name: right.visible, table: right.table, td: right.td},
	})
	var leftOuter bool
	switch jt.Join {
	case sqlparser.NormalJoinType:
		// JOIN and INNER JOIN - and CROSS JOIN, which vitess maps
		// to the same enum; the token-aware source pass in
		// planQuery (scanSourceTokens, card 34) separates the
		// spelling the AST loses.
	case sqlparser.LeftJoinType:
		leftOuter = true // LEFT JOIN and LEFT OUTER JOIN
	case sqlparser.StraightJoinType:
		return unsupportedf("STRAIGHT_JOIN (only JOIN, INNER JOIN, LEFT JOIN and LEFT OUTER JOIN are supported)")
	case sqlparser.RightJoinType:
		return unsupportedf("RIGHT JOIN (only JOIN, INNER JOIN, LEFT JOIN and LEFT OUTER JOIN are supported)")
	case sqlparser.NaturalJoinType, sqlparser.NaturalLeftJoinType, sqlparser.NaturalRightJoinType:
		return unsupportedf("NATURAL JOIN (join keys must be written explicitly in ON)")
	default:
		return unsupportedf("join type %d", jt.Join)
	}
	// Table-pair whitelist (doc/13 SQL contract): logs with spans in
	// either order, and spans with spans. Everything else - including
	// logs with logs and any metrics join - stays unsupported, which
	// keeps the logs-to-logs negative controls rejected at Prepare.
	if !allowedJoinPair(left.table, right.table) {
		return unsupportedf("JOIN %s with %s (allowed pairs: logs with spans in either order, and spans with spans)", left.table, right.table)
	}
	if jt.Condition == nil || jt.Condition.On == nil {
		if jt.Condition != nil && len(jt.Condition.Using) > 0 {
			return unsupportedf("USING (join keys must be written as ON column equalities)")
		}
		return unsupportedf("JOIN without ON (an ON condition is required)")
	}
	if len(jt.Condition.Using) > 0 {
		return unsupportedf("USING (join keys must be written as ON column equalities)")
	}
	keys, err := c.bindOn(jt.Condition.On)
	if err != nil {
		return err
	}
	c.join = &joinSpec{leftOuter: leftOuter, keys: keys}
	return nil
}

// joinLeaf validates one side of a JOIN: it must be a plain table
// leaf. Chained joins, parenthesized table expressions and derived
// tables are rejected with the shape named.
func (c *compiler) joinLeaf(e sqlparser.TableExpr, side string) (source, error) {
	ate, ok := e.(*sqlparser.AliasedTableExpr)
	if !ok {
		switch e.(type) {
		case *sqlparser.JoinTableExpr:
			return source{}, unsupportedf("chained joins (exactly one JOIN between two plain tables is supported)")
		case *sqlparser.ParenTableExpr:
			return source{}, unsupportedf("parenthesized table expressions")
		default:
			return source{}, unsupportedf("%s JOIN side is %T (only plain tables are supported)", side, e)
		}
	}
	return c.compilePlainLeaf(ate)
}

// allowedJoinPair reports whether the table pair is inside the doc/13
// first-release whitelist: logs with spans in either order, and spans
// with spans.
func allowedJoinPair(left, right string) bool {
	if left == "spans" && right == "spans" {
		return true
	}
	return (left == "logs" && right == "spans") || (left == "spans" && right == "logs")
}

// bindOn flattens the ON condition's AND nodes and binds each term as
// one keyPair (card 26, doc/13 sketch 1): every term must be an
// equality between two column references that resolve to OPPOSITE
// sources, normalized so left is the side-0 ref regardless of the
// written orientation. OR, non-equality operators, constants, residual
// filters, same-side comparisons and repeated terms are unsupported
// shapes; column resolution errors (unknown or ambiguous names)
// propagate as the ordinary binding errors they are. The LEAD-A2 key
// whitelist is card 28's check over these bound refs, not this one.
func (c *compiler) bindOn(on sqlparser.Expr) ([]keyPair, error) {
	var terms []sqlparser.Expr
	var flatten func(e sqlparser.Expr)
	flatten = func(e sqlparser.Expr) {
		if and, ok := e.(*sqlparser.AndExpr); ok {
			flatten(and.Left)
			flatten(and.Right)
			return
		}
		terms = append(terms, e)
	}
	flatten(on)
	keys := make([]keyPair, 0, len(terms))
	for _, term := range terms {
		cmp, ok := term.(*sqlparser.ComparisonExpr)
		if !ok {
			return nil, unsupportedf("ON %s (only column equalities joined by AND are supported)", onTermFeature(term))
		}
		if cmp.Modifier != sqlparser.Missing {
			return nil, unsupportedf("ANY/ALL comparison modifiers in ON")
		}
		if cmp.Operator != sqlparser.EqualOp {
			return nil, unsupportedf("ON operator %v (only equality is supported)", cmp.Operator)
		}
		lc, lok := cmp.Left.(*sqlparser.ColName)
		rc, rok := cmp.Right.(*sqlparser.ColName)
		if !lok || !rok {
			return nil, unsupportedf("ON a comparison that is not between two columns (only column equalities are supported)")
		}
		lref, err := c.res.resolveColumn(lc)
		if err != nil {
			return nil, err
		}
		rref, err := c.res.resolveColumn(rc)
		if err != nil {
			return nil, err
		}
		if lref.side == rref.side {
			return nil, unsupportedf("same-side comparison in ON (%s.%s = %s.%s; join keys must compare opposite sources)",
				lref.src.name, lref.name, rref.src.name, rref.name)
		}
		pair := keyPair{left: c.columnRef(lref), right: c.columnRef(rref)}
		if lref.side != 0 {
			// Normalize the direction: left is always side 0.
			pair.left, pair.right = pair.right, pair.left
		}
		for _, k := range keys {
			if k.left.name == pair.left.name && k.right.name == pair.right.name {
				return nil, unsupportedf("repeated ON term %s.%s = %s.%s (each key equality may appear once)",
					c.sources[pair.left.side].visible, pair.left.name, c.sources[pair.right.side].visible, pair.right.name)
			}
		}
		keys = append(keys, pair)
	}
	return keys, nil
}

// validateJoinKeys enforces the LEAD-A2 ON key whitelist over the
// bound refs (card 28, doc/13 SQL contract and LEAD-A2 answer): ON
// must be exactly trace_id = trace_id AND one equality between
// span_id and span_id or parent_id and span_id, across opposite
// sources, in either written orientation, conjunct order and grouping
// (bindOn already flattened AndExpr nodes only and normalized each
// equality so left is the side-0 ref). Each column's existence on its
// source was validated by the resolver at bind time. The returned
// keys are re-ordered TRACE-FIRST, so execution can rely on keys[0]
// being the trace equality and keys[1] the span/parent equality
// regardless of the written conjunct order.
//
// Trace-only ON is rejected HERE at Prepare with ErrUnsupported and a
// hint naming the missing second key (LEAD-A2; join-a left it binding
// and failing at execution, ISSUE 9): a byte budget bounds retained
// bytes, not work, and a trace-only join can visit every pair sharing
// a trace. Span-only matches are rejected the same way with a hint
// naming the missing trace_id key, to prevent accidental cross-trace
// attribution. Any other key shape is rejected naming the whitelist.
func validateJoinKeys(keys []keyPair) ([]keyPair, error) {
	const whitelist = "the ON whitelist requires exactly trace_id = trace_id AND one more equality: span_id = span_id or parent_id = span_id, across opposite sources"
	var trace, second *keyPair
	for i := range keys {
		k := &keys[i]
		if k.left.name == "trace_id" && k.right.name == "trace_id" {
			trace = k // repeated terms were already rejected by bindOn
			continue
		}
		if second != nil {
			return nil, unsupportedf("ON with more than one non-trace key (%s)", whitelist)
		}
		second = k
	}
	if trace == nil {
		if second != nil && isSpanKey(*second) {
			return nil, unsupportedf("ON without a trace_id equality (a span-only match can attribute rows across traces; add the missing trace_id = trace_id key; %s)", whitelist)
		}
		return nil, unsupportedf("ON keys outside the whitelist (%s)", whitelist)
	}
	if second == nil {
		return nil, unsupportedf("ON trace_id equality alone (trace-only joins can fan out to every pair sharing a trace, and a byte budget bounds retained bytes, not work; add the missing second key: span_id = span_id or parent_id = span_id across opposite sources)")
	}
	if !isSpanKey(*second) {
		return nil, unsupportedf("ON second key %s = %s outside the whitelist (%s)",
			second.left.name, second.right.name, whitelist)
	}
	return []keyPair{*trace, *second}, nil
}

// isSpanKey reports whether one bound ON equality is the whitelist's
// second key: span_id = span_id, or parent_id and span_id across
// opposite sides in either orientation.
func isSpanKey(k keyPair) bool {
	if k.left.name == "span_id" && k.right.name == "span_id" {
		return true
	}
	return (k.left.name == "parent_id" && k.right.name == "span_id") ||
		(k.left.name == "span_id" && k.right.name == "parent_id")
}

// onTermFeature names a non-equality ON term for the rejection
// message, in SQL terms rather than Go type names.
func onTermFeature(e sqlparser.Expr) string {
	switch e.(type) {
	case *sqlparser.OrExpr:
		return "with OR (ON terms must be joined by AND)"
	case *sqlparser.Literal:
		return "with a constant"
	case *sqlparser.IsExpr:
		return "with an IS expression"
	case sqlparser.BoolVal:
		return "with a boolean constant"
	case *sqlparser.ColName:
		return "with a bare column"
	default:
		return "with " + valueFeature(e)
	}
}

// columnRef builds the bound ref of one resolved column: the source
// slot, the canonical name and the metadata copied from the source's
// schema (global table definitions are never modified).
func (c *compiler) columnRef(rc resolvedColumn) ref {
	def, _ := rc.src.td.lookupColumn(rc.name)
	return ref{side: rc.side, name: rc.name, def: def}
}

// columnLabel returns the display label of one resolved column
// (review 3 R7, reconciled with review 4 R5-R6 / doc-18 ISSUEs 41-42).
// Single-source queries keep the bare canonical name - byte-identical to
// the pre-R7 labels. In a join the label mirrors the query's OWN
// qualification: a reference the query EXPLICITLY qualified keeps its
// qualifier (the source's visible name, backtick-quoted per the parser's
// identifier convention when the unquoted form would not reparse to the
// same identifier - review 4 R5), so a predicate or computed-column label
// names the side its identity encodes; a reference that was UNQUALIFIED
// in the query but resolves uniquely to one source renders BARE - no
// alias expansion, which is what stops the quadratic rendered-output
// growth of review 4 R6, and it round-trips because the reference
// resolves uniquely again in the same query context. Ambiguous
// references never reach here (the resolver rejects them with the
// two-source diagnostic). Plain projected column headers and GROUP BY key
// labels keep their pre-R7 bare names (out of R7's scope; duplicate
// output names remain legal and clients scan by ordinal), and aggregate
// argument labels stay bare (agg.go) - no broad renaming (ISSUE 35).
func (c *compiler) columnLabel(rc resolvedColumn) string {
	if len(c.res.sources) > 1 && rc.qualified {
		return c.labelIdent(rc.src.name) + "." + rc.name
	}
	return rc.name
}

// outputRef builds the ref of one projected column, applying the
// LEFT-join nullability rule to the COPIED metadata (doc/13 sketch 1:
// every right output of a LEFT join is nullable, including row_order,
// because a missing partner reads NULL on every right column).
func (c *compiler) outputRef(rc resolvedColumn) ref {
	r := c.columnRef(rc)
	if c.join != nil && c.join.leftOuter && r.side == 1 {
		r.def.nullable = true
	}
	return r
}

// availableTables lists the exposed tables, sorted, for error messages.
func availableTables() string {
	names := make([]string, 0, len(tables))
	for name := range tables {
		names = append(names, name)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// compileSelectExprs whitelists the SELECT list: * alone, or a list of
// plain columns and attribute lookups (card 30).
func (c *compiler) compileSelectExprs(exprs *sqlparser.SelectExprs, p *plan) error {
	if exprs == nil || len(exprs.Exprs) == 0 {
		return unsupportedf("empty SELECT list")
	}
	for _, se := range exprs.Exprs {
		switch e := se.(type) {
		case *sqlparser.StarExpr:
			if e.TableName.Name.NotEmpty() {
				return unsupportedf("qualified star (table.*)")
			}
			if len(exprs.Exprs) != 1 {
				return unsupportedf("SELECT * combined with other expressions")
			}
			// Expand * left then right in schema order (card 26,
			// doc/13 LEAD-A4). Duplicate labels are accepted and
			// clients scan by ordinal; a LEFT join marks every
			// right output nullable on the copied metadata.
			for side, src := range c.sources {
				for _, col := range src.td.columns {
					r := ref{side: side, name: col.name, def: col}
					if c.join != nil && c.join.leftOuter && side == 1 {
						r.def.nullable = true
					}
					p.addPlainColumn(r)
				}
			}
		case *sqlparser.AliasedExpr:
			if e.As.NotEmpty() {
				return unsupportedf("column aliases (AS)")
			}
			switch x := e.Expr.(type) {
			case *sqlparser.ColName:
				rc, err := c.res.resolveColumn(x)
				if err != nil {
					return err
				}
				p.addPlainColumn(c.outputRef(rc))
			case *sqlparser.FuncExpr:
				// Card 30: the four attribute accessors are accepted
				// in the SELECT list; every other function keeps the
				// exact pre-card-30 rejection.
				if _, ok := lookupFuncs[x.Name.Lowered()]; ok {
					l, label, err := c.compileLookup(x)
					if err != nil {
						return err
					}
					p.addLookup(l, label)
					continue
				}
				return unsupportedf("%s in the SELECT list (only plain columns, attribute lookups or *)", valueFeature(e.Expr))
			case *sqlparser.BinaryExpr:
				// Card 38: binary arithmetic in the SELECT list
				// (phase 1 - row scope). The tree compiles through
				// the shared scalar compiler; its root is registered
				// for per-execution bind resolution. This root is
				// PROJECTED, so its label is rendered once here for
				// the output column header (review 4 R6).
				root, err := c.compileArithRoot(x, true)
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
				return unsupportedf("%s in the SELECT list (only plain columns, attribute lookups or *)", valueFeature(e.Expr))
			}
		default:
			return unsupportedf("SELECT expression %T (only plain columns, attribute lookups or *)", se)
		}
	}
	return nil
}

// compileOrderBy whitelists ORDER BY: a list of plain columns or
// attribute lookups (card 30) with ASC/DESC. (The ORDER BY of a
// grouped query compiles through compileGroupOrderBy in agg.go.)
func (c *compiler) compileOrderBy(orderBy sqlparser.OrderBy, p *plan) error {
	for _, o := range orderBy {
		term := orderTerm{}
		switch x := o.Expr.(type) {
		case *sqlparser.ColName:
			rc, err := c.res.resolveColumn(x)
			if err != nil {
				return err
			}
			term.column = rc.name
			term.ref = c.columnRef(rc)
			term.eval = plainRefExpr(term.ref)
			term.kind = orderPlain
		case *sqlparser.FuncExpr:
			// Card 30: the four attribute accessors are accepted in
			// ORDER BY (a lookup need not appear in SELECT); every
			// other function keeps the pre-card-30 rejection.
			if _, ok := lookupFuncs[x.Name.Lowered()]; !ok {
				return unsupportedf("ORDER BY %s (only plain columns or attribute lookups)", valueFeature(o.Expr))
			}
			l, _, err := c.compileLookup(x)
			if err != nil {
				return err
			}
			term.eval = l.valueExpr()
			term.lookup = l
			term.kind = orderLookup
		case *sqlparser.BinaryExpr:
			// Card 38: binary arithmetic in ORDER BY (phase 1 - row
			// scope). An expression absent from SELECT works: the
			// term evaluates its own tree. Non-projected root: its
			// label is rendered only on demand for errors (review 4
			// R6), never read for a header.
			root, err := c.compileArithRoot(x, false)
			if err != nil {
				return err
			}
			term.eval = root.valueExpr()
			term.kind = orderArith
			term.numRoot = root
		default:
			return unsupportedf("ORDER BY %s (only plain columns or attribute lookups)", valueFeature(o.Expr))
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

// compileLimit whitelists LIMIT: a non-negative integer literal or a ?
// placeholder. OFFSET is rejected.
func (c *compiler) compileLimit(limit *sqlparser.Limit, p *plan) error {
	if limit == nil {
		return nil
	}
	if limit.Offset != nil {
		return unsupportedf("LIMIT ... OFFSET")
	}
	switch rc := limit.Rowcount.(type) {
	case *sqlparser.Literal:
		if rc.Type != sqlparser.IntVal {
			return unsupportedf("LIMIT %s (only a non-negative integer or ?)", valueFeature(rc))
		}
		n, err := strconv.ParseInt(rc.Val, 10, 64)
		if err != nil || n < 0 {
			return fmt.Errorf("dtelsql: invalid LIMIT %q: expected a non-negative integer", rc.Val)
		}
		p.limit = n
	case *sqlparser.Argument:
		ord, err := c.bindOrdinal(rc)
		if err != nil {
			return err
		}
		p.limitArg = ord
	default:
		// Card 30: attribute accessors in LIMIT are rejected with
		// their own message; every other expression keeps the
		// pre-card-30 rejection.
		if fe, ok := limit.Rowcount.(*sqlparser.FuncExpr); ok {
			if _, isAccessor := lookupFuncs[fe.Name.Lowered()]; isAccessor {
				return unsupportedf("attribute accessors in LIMIT (only a non-negative integer or ?)")
			}
		}
		return unsupportedf("LIMIT %s (only a non-negative integer or ?)", valueFeature(limit.Rowcount))
	}
	return nil
}

// bindOrdinal validates one ? placeholder and records its ordinal.
// vitess names ? placeholders v1..vN in textual order; anything else
// (e.g. :name) is a named bind variable, which this driver rejects.
func (c *compiler) bindOrdinal(arg *sqlparser.Argument) (int, error) {
	m := bindVarName.FindStringSubmatch(arg.Name)
	if m == nil {
		return 0, unsupportedf("named bind variable :%s (use ? placeholders, bound by ordinal)", arg.Name)
	}
	ord, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, unsupportedf("bind variable %q", arg.Name)
	}
	if c.bindOrdinals == nil {
		c.bindOrdinals = map[int]int{}
	}
	c.bindOrdinals[ord]++
	return ord, nil
}

// checkBindVars verifies the placeholder ordinals form exactly the set
// 1..N and records N in the plan.
func (c *compiler) checkBindVars(p *plan) error {
	max := 0
	for ord, count := range c.bindOrdinals {
		if count > 1 {
			return fmt.Errorf("dtelsql: placeholder v%d appears more than once", ord)
		}
		if ord > max {
			max = ord
		}
	}
	if max != len(c.bindOrdinals) {
		return fmt.Errorf("dtelsql: placeholder numbering has a gap (found %d placeholders, highest ordinal v%d)", len(c.bindOrdinals), max)
	}
	p.bindVars = max
	return nil
}

// valueFeature names a value expression node for error messages.
func valueFeature(e sqlparser.Expr) string {
	// Card 32: every vitess aggregate node (COUNT, SUM, AVG, MIN,
	// MAX, STD, GROUP_CONCAT, ANY_VALUE, ...) names as "functions or
	// aggregates" - byte-identical for the nodes the pre-card-32
	// switch already covered, and a clean name for the rest (they
	// used to render as "expression *sqlparser.Sum").
	if _, ok := e.(sqlparser.AggrFunc); ok {
		return "functions or aggregates"
	}
	switch e.(type) {
	case *sqlparser.FuncExpr:
		return "functions or aggregates"
	case *sqlparser.BinaryExpr:
		return "arithmetic expressions"
	case *sqlparser.UnaryExpr:
		return "unary expressions"
	case *sqlparser.Subquery:
		return "subqueries"
	case *sqlparser.CaseExpr:
		return "CASE expressions"
	case *sqlparser.ExistsExpr:
		return "EXISTS"
	case *sqlparser.Literal:
		return "literals"
	case *sqlparser.Argument:
		return "? placeholders (allowed in WHERE, HAVING and LIMIT only)"
	case sqlparser.ValTuple:
		return "row value tuples"
	case sqlparser.ListArg:
		return "list bind variables"
	case *sqlparser.IntroducerExpr:
		return "introducer expressions (_binary, _utf8mb4, ...)"
	case *sqlparser.Variable:
		return "user variables"
	default:
		return fmt.Sprintf("expression %T", e)
	}
}

// ---------------------------------------------------------------------------
// Unified source-token pass (card 34, R1)
//
// This replaces the three independent textual walkers that used to
// guard the source (card 22's rejectParenQueryBlock, card 24's
// rejectNamedBinds, card 26's rejectCrossJoin). Those walkers
// re-implemented the tokenizer's scanning rules by hand and drifted
// from it: skipSpaceAndComments missed '//' line comments and treated
// executable versioned comments as inert, so a leading comment could
// hide a parenthesized query block, a '//' comment could hide the JOIN
// of a CROSS JOIN, and the named-bind walker re-entered a nested block
// inside an active versioned comment that vitess discards, stopping
// its check early (review-codex-2.txt R1).
//
// The single pass below uses sqlParser().NewStringTokenizer(query).
//Scan() as the one source of token truth:
//
//   - COMMENT tokens ('#', '-- ', '//' line comments and '/* */' block
//     comments) are returned by Scan and skipped here, exactly as the
//     parser's own Lex skips them, so a comment never hides a token
//     from the guards while staying visible to the parser.
//   - Versioned comments '/*!NNNNN ... */' need no handling here at
//     all: the tokenizer itself parses the inner tokens of a SATISFIED
//     version for real (they reach this pass as ordinary tokens) and
//     skips an UNSATISFIED version whole, tracking one level of
//     nesting - so active and inert comments behave identically for
//     the guards and for the parser.
//   - Strings, quoted identifiers and numbers arrive as single tokens,
//     so comment markers or colons inside them can never match.
//
// Three findings are tracked:
//
//   - parenBlock: one or more leading '(' tokens (comments and further
//     parentheses between them allowed) followed by SELECT as the
//     first significant token - a parenthesized query block, whose
//     inner LIMIT/OFFSET vitess would silently merge away (card 22,
//     decision D64).
//   - namedBind: a VALUE_ARG token whose ORIGINAL source text ending
//     at tokenizer.Pos is not "?" - an explicit ':name' bind. vitess
//     generates the same ":vN" value string for '?' and for an explicit
//     ':vN', so the value cannot distinguish them; the source byte at
//     Pos-1 can ('?' is a one-byte token, ':name' ends on a name
//     character). That position assumption is pinned against the
//     installed vitess v0.24.6 by TestFix34TokenizerPosPin.
//   - crossJoin: a CROSS keyword token followed by a JOIN keyword
//     token with only COMMENT tokens between them (comments do not
//     reset the tracking), the spelling vitess maps to the ordinary
//     join type (card 26).
//
// Scanning stops at end of input or at a LEX_ERROR token; findings
// collected before that point still apply, and the parser reports its
// own error for the rest - the same bail-out the old walkers had, so a
// construct the tokenizer rejects outright (an unterminated string,
// ': ' and similar) keeps its parse error. Error precedence is
// unchanged and lives in planQuery: paren block, then named bind,
// both BEFORE parsing; the parse error; then CROSS JOIN, applied only
// to a successfully parsed query (in a parseable query the token
// sequence CROSS JOIN is always that join type, so the finding cannot
// misfire); then the ordinary AST whitelist.
// ---------------------------------------------------------------------------

// sourceFindings holds the three source-level guard findings of one
// query, collected by scanSourceTokens.
type sourceFindings struct {
	parenBlock bool   // leading ( ... SELECT: a parenthesized query block
	namedBind  string // first explicit ':name' bind ("" = none)
	crossJoin  bool   // CROSS ... JOIN token sequence
}

// namedBindError builds the named-bind rejection for one finding (card
// 34, R1). It keeps the exact message shape bindOrdinal used, so the
// existing error-shape pins hold; planQuery and the card 24 unit tests
// share this one construction point.
func namedBindError(name string) error {
	return unsupportedf("named bind variable :%s (use ? placeholders, bound by ordinal)", name)
}

// scanSourceTokens runs the single source-token pass over query (card
// 34, R1; see the section comment above).
func scanSourceTokens(query string) sourceFindings {
	var f sourceFindings
	tkn := sqlParser().NewStringTokenizer(query)
	leadingParens := 0
	leadingDone := false // the first non-'(' non-COMMENT token was seen
	sawCross := false
	prevTyp := 0 // previous non-COMMENT token type (0 = none)
	for {
		typ, val := tkn.Scan()
		if typ == 0 || typ == sqlparser.LEX_ERROR {
			// End of input or a tokenization error: stop and let the
			// parser report its own error; findings collected so far
			// still apply (the old walkers bailed out the same way).
			break
		}
		if typ == sqlparser.COMMENT {
			// A comment hides nothing: skip it without touching any
			// tracking state (in particular sawCross and prevTyp
			// survive a comment between CROSS and JOIN).
			continue
		}
		switch typ {
		case sqlparser.CROSS:
			// A CROSS whose previous significant token is '.' is the
			// second level of a qualified name (mydb.cross), not the
			// join keyword - the same precision the old textual guard
			// had, now expressed over tokens (blanks and comments
			// around the dot no longer change the outcome).
			sawCross = prevTyp != int('.')
		case sqlparser.JOIN:
			if sawCross {
				f.crossJoin = true
			}
			sawCross = false
		default:
			sawCross = false
		}
		if typ == sqlparser.VALUE_ARG && f.namedBind == "" {
			// Pos is the offset just past the token (pinned against
			// vitess v0.24.6 by TestFix34TokenizerPosPin). '?' is a
			// one-byte token, so the source byte at Pos-1 is '?'
			// exactly for a positional placeholder; an explicit
			// ':name' ends on a name character instead. val is the
			// original ':name' text for the named form (the generated
			// ":vN" for '?'), so val[1:] is the bind name.
			if tkn.Pos <= 0 || tkn.Pos > len(query) || query[tkn.Pos-1] != '?' {
				f.namedBind = strings.TrimPrefix(val, ":")
			}
		}
		if !leadingDone {
			if typ == '(' {
				leadingParens++
			} else {
				leadingDone = true
				if leadingParens > 0 && typ == sqlparser.SELECT {
					f.parenBlock = true
				}
			}
		}
		prevTyp = typ
	}
	return f
}
