package dtelsql

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"strings"

	"vitess.io/vitess/go/vt/sqlparser"
)

// Card 30 (direction chain step 2, doc/14-attribute-access-proposal.md):
// literal-key attribute access on the existing attr and res objects.
//
// Four functions, in projection, WHERE and ORDER BY alike:
//
//	attr('key')                 attr(source.attr, 'key')
//	res('key')                  res(source.res, 'key')
//	attr_int('key')             attr_int(source.attr, 'key')
//	res_int('key')              res_int(source.res, 'key')
//
// The short form resolves the unqualified attr or res object of the
// single FROM source; with two sources it is ambiguous (the resolver
// below produces that error, so the long form composes with JOIN when
// card 26 lands). The long form takes a column reference of the
// matching name followed by a string literal, so the normal source
// resolver does all alias checking. Keys are the exact decoded string
// bytes, case sensitive: no dot splitting, no paths, no wildcards, no
// fallback into the other map; an empty string is an exact key.
//
// Typing table (doc/14), evaluated lazily per row against the ORIGINAL
// decoded map - never through record.column("attr"), which would
// re-marshal JSON:
//
//	missing key / JSON null / missing JOIN partner -> SQL NULL
//	JSON string  -> unquoted text (int form: error)
//	JSON number  -> original JSON number spelling as text
//	               (int form: json.Number.Int64 or error - 200.0, 2e2,
//	               "200" and overflow are all rejected)
//	JSON boolean -> "true"/"false" text (int form: error)
//	object/array -> error in both forms
//
// json.Number is kept end to end, so 9007199254740993 keeps every
// digit. Errors are contextual - function, key, source and wrong type,
// plus file and physical line from the rows.go failRow wrapping - and
// never dump the attribute object or the offending value.

// lookupFunc describes one of the four attribute-access functions.
type lookupFunc struct {
	name   string // normalized lowercase name: attr, res, attr_int, res_int
	object string // the map it reads: "attr" or "res"
	asInt  bool   // the checked integer form
}

// lookupFuncs is the fixed table of supported accessor names, keyed by
// the normalized (lowercased) function name. Anything else remains a
// rejected "functions or aggregates" feature exactly as before card 30.
var lookupFuncs = map[string]lookupFunc{
	"attr":     {name: "attr", object: "attr"},
	"res":      {name: "res", object: "res"},
	"attr_int": {name: "attr_int", object: "attr", asInt: true},
	"res_int":  {name: "res_int", object: "res", asInt: true},
}

// lookupKey is the interning identity of a compiled lookup: (side,
// object, key, conversion). attr('x') and attr_int('x') never share a
// converted value because the conversion is part of the key; the same
// lookup written in several places of one query (SELECT list, WHERE,
// ORDER BY) shares one node, so the per-row cache converts once.
type lookupKey struct {
	side   int
	object string
	key    string
	asInt  bool
}

// lookup is one compiled attribute lookup, interned per plan by
// lookupKey. It is immutable after compilation, so a prepared plan is
// safe for concurrent executions.
type lookup struct {
	fn     lookupFunc
	side   int    // source slot; 0 today (single source)
	source string // visible source name, for error messages
	key    string // exact decoded key bytes, never a path
}

// sqlQuoteKey quotes a key as a SQL string literal for output labels
// (review 4 R5 / doc-18 ISSUE 41), using the parser's OWN string-literal
// convention - the exact rendering sqlparser.String gives a StrVal
// literal, which is also what where.go already uses for literal leaves:
// backslash escapes per vitess's SQLEncodeMap (a backslash doubles, a
// single quote becomes backslash-quote, newline/tab/CR and the other
// control bytes gain their backslash escapes, and the \% / \_ forms keep
// their backslash). A displayed key therefore reparses to the EXACT same
// bytes. The old quote-doubling left backslashes and control bytes raw,
// so a key holding one backslash displayed with one backslash and
// reparsed to a DIFFERENT key (the review's attr('attem\\pt') case:
// displayed with one backslash, reparsed as 'attempt').
func sqlQuoteKey(key string) string {
	return sqlparser.String(&sqlparser.Literal{Type: sqlparser.StrVal, Val: key})
}

// labelIdent renders one source identifier (a visible name - the table
// name or the AS alias) for a generated label, using the parser's own
// identifier convention (review 4 R5): the BARE name when it reparses
// unquoted to itself, otherwise backtick-quoted with internal backticks
// doubled. Quoting only what needs it keeps every legacy label
// byte-identical - non-reserved keywords (status, name, logs) and other
// names that reparse unquoted stay bare - while a name whose unquoted
// form would change the parse (a quoted alias like `1 - l`, a reserved
// keyword used as an alias, a name with spaces, dots or backticks) gains
// the backticks, so the displayed label reparses to the same identifier.
//
// Review 5 R6 (doc-18 ISSUE 54): the memoization is PER PLAN
// COMPILATION - the map lives on the compiler (a plan has at most two
// sources, so at most two entries), not in a process-wide cache. The
// old process-wide sync.Map never evicted: every user-chosen alias
// stayed reachable for the life of the process, and a lowercased alias
// can be a substring backed by the entire SQL input, so a stream of
// generated SQL grew a long-running embedded process far beyond the
// lifetime of those statements (closing rows and discarding plans
// released nothing). Discarding the plan now reclaims the map and any
// SQL storage its keys reference. The probe still parses one tiny
// synthetic query through the shared (concurrent-safe) parser, so the
// first use of a name within a plan costs one parse and repeats in the
// same plan are a map load.
func (c *compiler) labelIdent(name string) string {
	if v, ok := c.identLabels[name]; ok {
		return v
	}
	v := computeLabelIdent(name)
	if c.identLabels == nil {
		c.identLabels = map[string]string{}
	}
	c.identLabels[name] = v
	return v
}

// computeLabelIdent is the uncached labelIdent: bare when the name
// reparses unquoted, else backtick-quoted with internal backticks
// doubled (vitess's writeEscapedString convention).
func computeLabelIdent(name string) string {
	if name != "" && identReparsesUnquoted(name) {
		return name
	}
	var b strings.Builder
	b.WriteByte('`')
	for _, r := range name {
		b.WriteRune(r)
		if r == '`' {
			b.WriteByte('`')
		}
	}
	b.WriteByte('`')
	return b.String()
}

// identReparsesUnquoted reports whether name, written unquoted in
// qualifier position, reparses to the SAME single identifier - the exact
// property a generated label needs (review 4 R5). It parses a tiny
// synthetic qualified reference through the shared parser and compares
// the resolved qualifier and column; any parse error, a qualifier split
// across dots, or a different identifier means the name needs quoting.
func identReparsesUnquoted(name string) bool {
	stmt, err := sqlParser().Parse("SELECT " + name + ".row_order FROM logs")
	if err != nil {
		return false
	}
	sel, ok := stmt.(*sqlparser.Select)
	if !ok || len(sel.SelectExprs.Exprs) != 1 {
		return false
	}
	ae, ok := sel.SelectExprs.Exprs[0].(*sqlparser.AliasedExpr)
	if !ok {
		return false
	}
	cn, ok := ae.Expr.(*sqlparser.ColName)
	if !ok {
		return false
	}
	return cn.Qualifier.Name.String() == name &&
		cn.Qualifier.Qualifier.IsEmpty() &&
		cn.Name.String() == "row_order"
}

// describe names the lookup for error messages: the normalized
// function name and the SQL-quoted key.
func (l *lookup) describe() string {
	return l.fn.name + "(" + sqlQuoteKey(l.key) + ")"
}

// meta returns the output column metadata of the lookup: nullable TEXT
// for the text forms, nullable BIGINT for the integer forms - even
// when the first row reads NULL (doc/14: metadata is fixed at Prepare).
func (l *lookup) meta(label string) columnDef {
	if l.fn.asInt {
		return columnDef{name: label, dbType: "BIGINT", nullable: true}
	}
	return columnDef{name: label, dbType: "TEXT", nullable: true}
}

// valueExpr compiles the lookup into a per-row value expression over
// the candidate input (card 27). The lookup's bound side routes to
// that side's record; a missing record on the side - a NULL-extended
// JOIN partner from card 28, or a hand-built candidate in tests -
// reads SQL NULL before any map is dereferenced, which is the
// "missing JOIN partner" row of the doc/14 typing table (the seam
// ISSUE 4 reserved; card 26 bound the sides, this routes them).
func (l *lookup) valueExpr() valueExpr {
	return func(in *candidate, _ *evalCtx) (driver.Value, error) {
		if l.side < 0 || l.side >= len(in.recs) {
			return nil, fmt.Errorf("dtelsql: internal error: lookup %s bound to side %d outside the candidate's %d slots", l.describe(), l.side, len(in.recs))
		}
		rec := in.recs[l.side]
		if rec == nil {
			return nil, nil
		}
		return rec.attrLookup(l)
	}
}

// eval converts one lookup against the original decoded row map,
// implementing the doc/14 typing table. The envelope validation (card
// 23) guarantees res and attr are JSON objects on every consumed line,
// so the map assertion cannot fail on the query path; a non-object
// (only reachable from hand-built records, e.g. fuzz rows) reads as a
// missing object, hence NULL.
func (l *lookup) eval(row map[string]any) (driver.Value, error) {
	obj, _ := row[l.fn.object].(map[string]any)
	raw, ok := obj[l.key]
	if !ok || raw == nil {
		// Missing key or JSON null -> SQL NULL (both forms).
		return nil, nil
	}
	if l.fn.asInt {
		n, ok := raw.(json.Number)
		if !ok {
			return nil, fmt.Errorf("dtelsql: attribute lookup %s on source %q: key %s holds a JSON %s; %s requires a JSON number integer token",
				l.describe(), l.source, sqlQuoteKey(l.key), jsonType(raw), l.fn.name)
		}
		v, err := n.Int64()
		if err != nil {
			// json.Number.Int64 is strconv.ParseInt on the original
			// token, so decimals (200.0), exponents (2e2) and overflow
			// are all rejected; the offending value is deliberately
			// not printed (doc/14).
			return nil, fmt.Errorf("dtelsql: attribute lookup %s on source %q: key %s holds a JSON number that is not a signed decimal int64 (%s accepts integer tokens only; decimals, exponents and out-of-range values are rejected)",
				l.describe(), l.source, sqlQuoteKey(l.key), l.fn.name)
		}
		return v, nil
	}
	switch v := raw.(type) {
	case string:
		return v, nil
	case json.Number:
		// The original JSON number spelling, digits preserved.
		return v.String(), nil
	case bool:
		if v {
			return "true", nil
		}
		return "false", nil
	default:
		return nil, fmt.Errorf("dtelsql: attribute lookup %s on source %q: key %s holds a JSON %s; %s returns scalar values only (select the raw %s column for containers)",
			l.describe(), l.source, sqlQuoteKey(l.key), jsonType(raw), l.fn.name, l.fn.object)
	}
}

// attrLookupCached evaluates one lookup against a row, caching the
// converted value per row under the lookup's interned identity, so
// repeated references to the same lookup (SELECT list plus WHERE plus
// ORDER BY) convert once per row. Errors are not cached: the first one
// aborts the query (rows.go failRow makes it sticky). NULL values are
// cached like any other (the comma-ok read distinguishes them).
func attrLookupCached(cache *map[*lookup]driver.Value, row map[string]any, l *lookup) (driver.Value, error) {
	if *cache != nil {
		if v, ok := (*cache)[l]; ok {
			return v, nil
		}
	}
	v, err := l.eval(row)
	if err != nil {
		return nil, err
	}
	if *cache == nil {
		*cache = map[*lookup]driver.Value{}
	}
	(*cache)[l] = v
	return v, nil
}

// ---------------------------------------------------------------------------
// Source resolver
// ---------------------------------------------------------------------------

// resSource is one FROM source visible to the resolver. Its name is
// the VISIBLE name: the table name, or the AS alias when the query
// aliases the source (card 26 - an alias hides the original table
// name). Both are lowercased at binding; matching is case-insensitive.
type resSource struct {
	name  string            // visible name: table name or AS alias (card 26)
	table string            // canonical table name (logs, spans, metrics)
	td    tableDef          // the source's table definition
	cols  map[string]string // lowercased column name -> canonical name
}

// resolver resolves column references and attribute-lookup objects
// against the FROM sources of one query (card 30, extended to the
// bound sources - one for a plain scan, two for a JOIN - by card 26).
// Every column reference and every lookup object goes through it, so
// the long form attr(source.attr, 'key') keeps its alias checking with
// several sources, a bare column resolves only when unique, and an
// ambiguous reference is rejected at Prepare with a suggestion to
// qualify it.
type resolver struct {
	sources []resSource
}

// newResolver builds a resolver over the given sources, in FROM order
// (slot = index).
func newResolver(srcs []resSource) *resolver {
	for i := range srcs {
		if srcs[i].cols == nil {
			srcs[i].cols = make(map[string]string, len(srcs[i].td.columns))
			for _, col := range srcs[i].td.columns {
				srcs[i].cols[strings.ToLower(col.name)] = col.name
			}
		}
	}
	return &resolver{sources: srcs}
}

// resolvedColumn is a column reference bound to its source.
type resolvedColumn struct {
	side int       // source slot
	name string    // canonical column name
	src  resSource // the resolved source
	// qualified records whether the query WROTE an explicit qualifier
	// for this reference (review 4 R6): the label preserves an explicit
	// qualifier and renders an unqualified, uniquely resolved reference
	// bare, so the rendered output mirrors the query's own qualification
	// instead of expanding every leaf with the source alias.
	qualified bool
}

// resolveColumn binds one column reference to a source and canonical
// column name. Single-source behavior is byte-identical to the
// pre-card-30 columnName: the qualifier must match the visible name
// (case-insensitively, no second-level qualifier) and an unknown column
// is a plain error. With several sources a bare column must be unique,
// else an ambiguity error suggests qualifying it with one of the
// sources that carry it (card 26 shape); a qualifier matches the
// visible name, so an alias hides the original table name.
func (r *resolver) resolveColumn(col *sqlparser.ColName) (resolvedColumn, error) {
	name := col.Name.String()
	if q := col.Qualifier.Name.String(); q != "" {
		if col.Qualifier.Qualifier.NotEmpty() {
			return resolvedColumn{}, unsupportedf("qualified column name %q", q+"."+name)
		}
		match := -1
		for i, src := range r.sources {
			if strings.EqualFold(q, src.name) {
				if match >= 0 {
					return resolvedColumn{}, fmt.Errorf("dtelsql: qualifier %q matches more than one source in FROM", q)
				}
				match = i
			}
		}
		if match < 0 {
			return resolvedColumn{}, unsupportedf("qualified column name %q", q+"."+name)
		}
		canonical, ok := r.sources[match].cols[strings.ToLower(name)]
		if !ok {
			return resolvedColumn{}, fmt.Errorf("dtelsql: unknown column %q for table %q", name, r.sources[match].table)
		}
		return resolvedColumn{side: match, name: canonical, src: r.sources[match], qualified: true}, nil
	}
	var matches []int
	for i, src := range r.sources {
		if _, ok := src.cols[strings.ToLower(name)]; ok {
			matches = append(matches, i)
		}
	}
	if len(matches) > 1 {
		// Ambiguity is name resolution, like an unknown column: a
		// plain semantic error, not ErrUnsupported (D20). The
		// suggestion names one qualified spelling per source that
		// carries the column.
		qualified := make([]string, len(matches))
		for j, m := range matches {
			qualified[j] = r.sources[m].name + "." + name
		}
		return resolvedColumn{}, fmt.Errorf("dtelsql: column %q is ambiguous with %d sources in FROM; qualify it (%s)",
			name, len(r.sources), strings.Join(qualified, " or "))
	}
	if len(matches) == 0 {
		if len(r.sources) == 1 {
			return resolvedColumn{}, fmt.Errorf("dtelsql: unknown column %q for table %q", name, r.sources[0].table)
		}
		return resolvedColumn{}, fmt.Errorf("dtelsql: unknown column %q (no FROM source carries it)", name)
	}
	match := matches[0]
	canonical := r.sources[match].cols[strings.ToLower(name)]
	return resolvedColumn{side: match, name: canonical, src: r.sources[match]}, nil
}

// resolveLookupSource binds the object of one attribute lookup to a
// source. Short form (col == nil): the single FROM source, or an
// ambiguity error with two or more sources - a plain semantic error
// like an unknown column, not an unsupported feature. Long form: the
// column reference resolves through resolveColumn (all alias checking),
// and its canonical name must be the function's object - only the attr
// and res objects can be looked up, so an arbitrary JSON column (body,
// exemplars, ...) or the other object is rejected.
func (r *resolver) resolveLookupSource(fn lookupFunc, col *sqlparser.ColName) (resolvedColumn, error) {
	if col == nil {
		if len(r.sources) != 1 {
			return resolvedColumn{}, fmt.Errorf("dtelsql: attribute lookup %s(..) is ambiguous with %d sources in FROM; qualify the object: %s(source.%s, 'key')",
				fn.name, len(r.sources), fn.name, fn.object)
		}
		return resolvedColumn{side: 0, name: fn.object, src: r.sources[0]}, nil
	}
	rc, err := r.resolveColumn(col)
	if err != nil {
		return resolvedColumn{}, err
	}
	if rc.name != fn.object {
		return resolvedColumn{}, unsupportedf("attribute lookup %s: first argument must be the %q column of a FROM source (only the attr and res objects can be looked up), got column %q",
			fn.name, fn.object, rc.name)
	}
	return rc, nil
}

// ---------------------------------------------------------------------------
// Lookup compilation
// ---------------------------------------------------------------------------

// compileLookup compiles one attribute-access function call into an
// interned *lookup and its output label. The caller has already
// established that the function name is one of the four accessors;
// everything else about the call shape is validated here, at Prepare:
//
//   - database-qualified function names (db.attr('k')) are rejected;
//   - arity must be 1 (short form) or 2 (long form);
//   - the key must be a string literal - dynamic keys (? placeholders,
//     column references, nested calls, non-string literals) are
//     rejected;
//   - the long form's first argument must be a column reference of the
//     matching attr/res object, resolved through the source resolver.
//
// The label is generated from the normalized function name, the source
// where explicit, and the SQL-quoted key; it is kept separate from the
// lookup identity (doc/14), so the same interned lookup written short
// and long keeps two distinct labels.
func (c *compiler) compileLookup(fe *sqlparser.FuncExpr) (*lookup, string, error) {
	fn := lookupFuncs[fe.Name.Lowered()]
	if fe.Qualifier.NotEmpty() {
		return nil, "", unsupportedf("database-qualified function name %q.%s (attribute accessors are not schema-qualified; use the long form %s(source.%s, 'key') to choose a source)",
			fe.Qualifier.String(), fe.Name.String(), fn.name, fn.object)
	}
	if len(fe.Exprs) < 1 || len(fe.Exprs) > 2 {
		return nil, "", unsupportedf("function %s with %d arguments (attribute accessors take a string key literal, optionally preceded by the source's %s column)",
			fn.name, len(fe.Exprs), fn.object)
	}
	keyExpr := fe.Exprs[len(fe.Exprs)-1]
	keyLit, ok := keyExpr.(*sqlparser.Literal)
	if !ok {
		switch keyExpr.(type) {
		case *sqlparser.FuncExpr:
			return nil, "", unsupportedf("attribute lookup %s: nested function calls are not supported (the key must be a string literal)", fn.name)
		case *sqlparser.Argument:
			return nil, "", unsupportedf("attribute lookup %s: the key must be a string literal, got a ? placeholder (dynamic keys are not supported; bind compared values with ? instead)", fn.name)
		default:
			return nil, "", unsupportedf("attribute lookup %s: the key must be a string literal, got %s", fn.name, keyKind(keyExpr))
		}
	}
	if keyLit.Type != sqlparser.StrVal {
		return nil, "", unsupportedf("attribute lookup %s: the key must be a string literal, got %s", fn.name, literalKind(keyLit))
	}
	key := keyLit.Val
	var rc resolvedColumn
	var err error
	long := len(fe.Exprs) == 2
	if long {
		col, ok := fe.Exprs[0].(*sqlparser.ColName)
		if !ok {
			switch fe.Exprs[0].(type) {
			case *sqlparser.FuncExpr:
				return nil, "", unsupportedf("attribute lookup %s: nested function calls are not supported (the first argument must be the source's %s column)", fn.name, fn.object)
			default:
				return nil, "", unsupportedf("attribute lookup %s: first argument must be the source's %s column, got %s", fn.name, fn.object, keyKind(fe.Exprs[0]))
			}
		}
		rc, err = c.res.resolveLookupSource(fn, col)
	} else {
		rc, err = c.res.resolveLookupSource(fn, nil)
	}
	if err != nil {
		return nil, "", err
	}
	lk := lookupKey{side: rc.side, object: fn.object, key: key, asInt: fn.asInt}
	l := c.lookups[lk]
	if l == nil {
		l = &lookup{fn: fn, side: rc.side, source: rc.src.name, key: key}
		if c.lookups == nil {
			c.lookups = map[lookupKey]*lookup{}
		}
		c.lookups[lk] = l
	}
	// Label: normalized function name, source where explicit, SQL-quoted
	// key. Kept separate from the lookup identity (doc/14). The explicit
	// source name is rendered with the parser's identifier convention
	// (labelIdent, review 4 R5) so a quoted alias keeps its backticks and
	// the displayed label reparses to the same source.
	label := fn.name + "(" + sqlQuoteKey(key) + ")"
	if long {
		label = fn.name + "(" + c.labelIdent(rc.src.name) + "." + fn.object + "," + sqlQuoteKey(key) + ")"
	}
	return l, label, nil
}

// keyKind describes a non-literal key expression for the rejection
// message, in SQL terms rather than Go type names.
func keyKind(e sqlparser.Expr) string {
	switch e.(type) {
	case *sqlparser.ColName:
		return "a column reference"
	case *sqlparser.NullVal:
		return "NULL"
	case sqlparser.BoolVal:
		return "a boolean literal"
	case *sqlparser.Literal:
		return "a literal"
	default:
		return valueFeature(e)
	}
}

// literalKind names a non-string literal for the key rejection message.
func literalKind(lit *sqlparser.Literal) string {
	switch lit.Type {
	case sqlparser.IntVal:
		return "an integer literal"
	case sqlparser.DecimalVal, sqlparser.FloatVal:
		return "a float literal"
	case sqlparser.HexNum, sqlparser.HexVal:
		return "a hexadecimal literal"
	case sqlparser.BitNum:
		return "a bit literal"
	case sqlparser.DateVal:
		return "a date literal"
	case sqlparser.TimeVal:
		return "a time literal"
	case sqlparser.TimestampVal:
		return "a timestamp literal"
	default:
		return fmt.Sprintf("a %v literal", lit.Type)
	}
}
