package dtelsql

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"math"
	"path/filepath"

	"github.com/dimitriu/dtel/internal/dtelsql/assertctx"
)

// execute runs one planned query on the connection's run directory and
// returns the row set. It is shared by all query paths: the
// QueryerContext fast path (Conn.QueryContext) and the prepare path
// (Stmt.QueryContext, and the deprecated Stmt.Query which carries no
// context and passes context.Background()). Every path that has a real
// query context passes it through for cancellation polling in the scan
// loop (cards 9 and 11, decisions D29 and D35).
//
// Card 24 (finding 11, decision D73): the context is checked once at
// execution entry, before any argument or directory work, so a
// pre-canceled ctx fails the query immediately instead of running
// setup and deferring detection to the first Next. This supersedes
// D36's defer-to-Next design for direct driver calls (its test
// TestCancelBeforeStartBothPaths was updated accordingly); through
// database/sql a pre-canceled ctx already failed before the driver was
// reached, so user-visible behavior there is unchanged.
func (c *Conn) execute(ctx context.Context, p *plan, args []driver.Value) (driver.Rows, error) {
	// Execution-entry cancellation check (card 24, finding 11, D74).
	// Nil-safe: direct driver callers may pass a nil ctx, which the
	// polling helpers treat as "no cancellation" (rows.go pollCtx).
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	// NumInput is -1, so database/sql never pre-checks the argument
	// count (doc/01 sec 4); the driver checks it here, on both paths.
	if len(args) != p.bindVars {
		return nil, fmt.Errorf("dtelsql: query expects %d arguments, got %d", p.bindVars, len(args))
	}
	// Card 22 (finding 9, decision D65): normalize the caller's
	// arguments into an OWNED slice once, here at execute entry.
	// []byte is converted to string now, so later caller mutation of
	// the buffer cannot change a running query (previously the
	// conversion happened at evaluation time, inside Rows.Next, so
	// mutating the buffer before or between Next calls changed the
	// predicate and concurrent reuse raced), and unsupported types
	// (including time.Time, D23) are rejected here regardless of
	// short-circuiting, empty tables or LIMIT 0.
	norm, err := normalizeArgs(args)
	if err != nil {
		return nil, err
	}
	// Card 38 (doc/21 sketch 2): resolve every arithmetic tree's
	// variable operand types bottom up for THIS execution, right
	// after normalizeArgs and before any scan is opened - invalid
	// binds (NULL or non-numeric) are rejected even when no output
	// row would ever reach the expression. Review 3 R6 (doc-18
	// ISSUE 29): ONE []numKind of p.numNodes per execution, populated
	// with resolveNumNode for each root and indexed directly by the
	// plan-wide node id for both evaluation and metadata - previously
	// one slice per root extending from zero to that root's largest
	// id, which allocated 3+6+...+3N numKind slots for N projections
	// of 1+1 (quadratic), even on an empty scan with no binds and
	// LIMIT 0. The resolved kinds live in the per-execution evalCtx,
	// never in the shared plan, so concurrent executions of one
	// prepared statement each see their own operand and result types.
	var numKinds []numKind
	if len(p.numRoots) > 0 {
		numKinds = make([]numKind, p.numNodes)
		for _, root := range p.numRoots {
			if rerr := resolveNumNode(root, norm, numKinds); rerr != nil {
				return nil, rerr
			}
		}
	}
	limit := p.limit
	if p.limitArg > 0 {
		// LIMIT ?: the placeholder must bind a non-negative integer.
		v := norm[p.limitArg-1]
		n, ok := v.(int64)
		if !ok || n < 0 {
			// Card 35 (R9): never interpolate the argument VALUE
			// into the error - it can carry sensitive payloads and
			// embedded newlines straight into CI logs, and the CLI
			// forwards driver errors verbatim. Report only the bind
			// ordinal, the actual type and the expected range.
			return nil, fmt.Errorf("dtelsql: LIMIT placeholder requires a non-negative integer argument: placeholder v%d has type %T, expected an integer in the range 0..%d (argument values are never echoed in errors)", p.limitArg, v, int64(math.MaxInt64))
		}
		limit = n
	}
	// Card 31 (doc/15-sql-cli-proposal.md): the dtel-sql assert
	// command opts in by wrapping its QueryContext context with
	// assertctx.New. An effective LIMIT 0 - a literal 0 or a bound
	// zero - is rejected on that path only, because it could make an
	// --empty check pass regardless of the data. The check sits here,
	// in the shared execution path, right after the effective LIMIT
	// is resolved and before any scanning, so it covers both the
	// QueryerContext fast path and the prepare fallback path (which
	// carries the same ctx through Stmt.QueryContext, card 11).
	// Ordinary database/sql calls carry no marker and keep LIMIT 0
	// legal (no rows, no scan).
	if limit == 0 && assertctx.Active(ctx) {
		return nil, errors.New("dtelsql: effective LIMIT 0 is rejected in assert mode (a zero limit could make an --empty check pass regardless of the data); use a positive LIMIT or omit LIMIT")
	}
	run, err := OpenRun(c.dir)
	if err != nil {
		return nil, err
	}
	td := p.sources[0].td
	// Card 30: the output metadata is fixed at Prepare in the plan's
	// compiled projection (nullable TEXT/BIGINT for attribute lookups,
	// the table's declared metadata for plain columns), so it is
	// correct even when the first row reads NULL.
	//
	// Card 35 (R4): a projected ? placeholder carries no type at
	// Prepare (constDef leaves dbType empty - the honest Prepare-time
	// answer), which made the CLI fail with "unknown driver type \"\""
	// on a valid grouped bind projection. The bind ordinal recorded in
	// the projection term lets execute specialize the COPIED
	// definition from THIS execution's normalized arguments; the
	// shared plan stays untouched, so repeated and concurrent
	// executions of one prepared statement each see their own result
	// types. int64 -> BIGINT, string -> TEXT, bool -> BOOL,
	// float64 -> DOUBLE. A NULL bind stays type-less (the untyped
	// header is documented behavior): its value is NULL in every row,
	// so no type name would be honest. Types are never inferred from
	// row one and never guessed from a label.
	defs := make([]columnDef, len(p.proj))
	for i := range p.proj {
		defs[i] = p.proj[i].def
		if ord := p.proj[i].bindOrd; ord > 0 && ord <= len(norm) {
			defs[i].dbType = bindTypeName(norm[ord-1])
		}
		// Card 38: an arithmetic projection term's dbType is
		// specialized from THIS execution's resolved root kind (the
		// card-35 R4 mechanism applied to computed columns) - a tree
		// containing a bind carries an empty dbType at Prepare, and
		// --int vs --double executions of one prepared statement see
		// BIGINT vs DOUBLE respectively. Fixed trees resolve to
		// their Prepare-time kind, so the assignment is identical.
		// Review 3 R6: the resolved kind is indexed directly by the
		// plan-wide root id in the one per-execution slice.
		if root := p.proj[i].numRoot; root != nil {
			if root.id < len(numKinds) {
				defs[i].dbType = numKindDBType(numKinds[root.id])
			}
		}
	}
	r := &Rows{
		cols:     p.columns,
		defs:     defs,
		projs:    p.proj,
		plan:     p,
		td:       td,
		runID:    filepath.Base(run.Dir()),
		ctx:      ctx,
		ectx:     &evalCtx{args: norm, numKinds: numKinds},
		where:    p.where,
		orderBy:  p.orderBy,
		limit:    limit,
		scanning: len(p.orderBy) > 0,
	}
	if limit == 0 {
		// LIMIT 0 returns no rows without scanning. For a join this
		// retains normal run validation (OpenRun above) but opens no
		// signal and builds no index (card 28, doc/13 sketch 3).
		// Card 32: the same no-scan exception holds for a grouped
		// query - the LIMIT applies to output rows, and zero output
		// rows means no accumulation either (doc/16).
		r.done = true
		return r, nil
	}
	if p.join != nil {
		// Card 28 (doc/13 sketch 3): join execution. The run is open;
		// the scanners and the index build are DEFERRED to the first
		// Next, so the argument, context and LIMIT validation above
		// still fires before any signal I/O. The budget counter is
		// fresh per execution, across build and sort, including
		// prepared-statement reuse (LEAD-A3). validateJoinKeys
		// guarantees exactly two ON keys, normalized trace-first.
		if len(p.join.keys) != 2 {
			return nil, fmt.Errorf("dtelsql: internal error: join plan with %d ON keys, want exactly 2", len(p.join.keys))
		}
		budgetLimit := c.opts.JoinBudgetBytes
		if budgetLimit <= 0 {
			// Defensive: NewConnector already defaults zero to
			// 64 MiB and rejects negatives; a hand-built Conn
			// (tests) falls back to the default here.
			budgetLimit = defaultJoinBudgetBytes
		}
		left, right := p.sources[0], p.sources[1]
		js := &joinState{
			run:       run,
			budget:    &joinBudget{limit: budgetLimit, limitBy: "Options.JoinBudgetBytes"},
			leftOuter: p.join.leftOuter,
			keys:      p.join.keys,
			keyNames:  [2]string{p.join.keys[0].right.name, p.join.keys[1].right.name},
		}
		js.leftWrap.file = signalFiles[left.td.signal]
		js.leftWrap.alias = left.visible
		js.rightWrap.file = signalFiles[right.td.signal]
		js.rightWrap.alias = right.visible
		r.js = js
		r.srcName = signalFiles[left.td.signal]
		// Card 32: a grouped join shares the join's counter (ISSUE
		// 11(j)) with the smaller of the two resolved limits.
		r.wireGroup(c, p, js.budget)
		return r, nil
	}
	sc, err := run.Scan(td.signal)
	if err != nil {
		return nil, err
	}
	// Card 24 (finding 11, decision D74): hand the query context to the
	// scanner so it can poll BETWEEN scanner fragments and BETWEEN
	// skipped lines (blank-line skipping and over-limit draining can
	// otherwise skip arbitrary work inside one scanner.Next call
	// without observing cancellation). A nil ctx disables the scanner
	// polls, exactly like rows.go pollCtx.
	sc.ctx = ctx
	r.scanner = sc
	r.srcName = sc.Name()
	// Card 32: a grouped single-table query gets a fresh group budget
	// counter.
	r.wireGroup(c, p, nil)
	return r, nil
}

// wireGroup attaches the grouped execution state to the row set for an
// aggregate query (card 32, doc/16 sketch 3; no-op for a plain scan).
// shared is the join's budget counter for a grouped join - the ONE
// counter both operators draw on, with the smaller of the resolved
// join and group limits (ISSUE 11(j): a query with two operators never
// silently doubles its allowance); nil for a grouped single-table
// query, which allocates a fresh counter with the group limit. The
// counter is fresh per execution, like the join's.
func (r *Rows) wireGroup(c *Conn, p *plan, shared *joinBudget) {
	if p.group == nil {
		return
	}
	groupLimit := c.opts.GroupBudgetBytes
	if groupLimit <= 0 {
		// Defensive: NewConnector already defaults zero to 64 MiB
		// and rejects negatives; a hand-built Conn (tests) falls
		// back to the default here.
		groupLimit = defaultGroupBudgetBytes
	}
	gs := &groupState{}
	if shared != nil {
		if groupLimit < shared.limit {
			// Card 36 (R10): record which option imposed the
			// effective minimum, so an exhaustion message can
			// report both the failing operator's option and the
			// limiting one when they differ.
			shared.limit = groupLimit
			shared.limitBy = "Options.GroupBudgetBytes"
		}
		gs.budget = shared
	} else {
		gs.budget = &joinBudget{limit: groupLimit, limitBy: "Options.GroupBudgetBytes"}
	}
	r.gstate = gs
	// The first Next runs the whole accumulation before any output.
	r.scanning = true
}

// bindTypeName maps a normalized bind argument's Go type to the SQL
// type name of a projected placeholder column (card 35, R4). nil maps
// to "" - the untyped NULL header: a NULL bind yields NULL in every
// row, so no type name is honest (documented behavior). normalizeArgs
// has already converted []byte to string and rejected unsupported
// types, so the switch is exhaustive over the reachable values.
func bindTypeName(v driver.Value) string {
	switch v.(type) {
	case int64:
		return "BIGINT"
	case string:
		return "TEXT"
	case bool:
		return "BOOL"
	case float64:
		return "DOUBLE"
	default:
		return ""
	}
}

// normalizeArgs converts the caller's argument slice into an owned
// slice of comparison values, once per execution (card 22, finding 9,
// decision D65). Each value goes through argValue: []byte becomes a
// string (copying the bytes out of the caller's buffer) and
// unsupported types - including time.Time (D23) - are rejected with
// the placeholder's ordinal. The returned slice shares no memory with
// the caller's, so later caller mutation cannot affect a running
// query and concurrent reuse cannot race.
func normalizeArgs(args []driver.Value) ([]driver.Value, error) {
	norm := make([]driver.Value, len(args))
	for i, v := range args {
		nv, err := argValue(v, i+1)
		if err != nil {
			return nil, err
		}
		norm[i] = nv
	}
	return norm, nil
}
