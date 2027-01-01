package dtelsql

import (
	"context"
	"database/sql/driver"
	"fmt"
)

// Stmt implements driver.Stmt for one planned query. Planning happens
// eagerly in Conn.Prepare, so an unsupported query fails at Prepare
// time; Query only executes the stored plan.
type Stmt struct {
	conn *Conn
	plan *plan
}

// Close implements driver.Stmt. It is idempotent and never blocks
// (doc/01-driver-contract.md sec 6 gotcha 4).
func (s *Stmt) Close() error { return nil }

// NumInput returns -1: the driver does not let database/sql pre-check
// the placeholder count (doc/01-driver-contract.md sec 4, sec 6 gotcha
// 6); execute checks the count itself so both the prepare path and the
// QueryerContext fast path (which never pre-checks) behave the same.
func (s *Stmt) NumInput() int { return -1 }

// Exec implements driver.Stmt. The driver is read-only; the exec path
// stays an error in every milestone.
func (s *Stmt) Exec(args []driver.Value) (driver.Result, error) {
	return nil, ErrReadOnly
}

// QueryContext implements driver.StmtQueryContext: the context-aware
// prepare path (Conn.Prepare -> Stmt.QueryContext, doc/01 sec 2.1
// step 6). database/sql prefers it over the deprecated Stmt.Query
// (ctxutil.go ctxDriverStmtQuery checks StmtQueryContext first), so
// the query context reaches the scan loops on the prepare path too and
// cancellation stops the scan promptly, exactly like on the
// QueryerContext fast path (card 11, decision D35). Note that with
// StmtQueryContext implemented, database/sql no longer pre-rejects
// named arguments or a canceled context before calling the driver
// (namedValueToValue and the ctx.Done() select in ctxDriverStmtQuery
// are bypassed), so both are handled here.
//
// Arguments bind by ordinal exactly like on the fast path: argument i
// (1-based) feeds the i-th ? in the query text. Named arguments are
// rejected: this driver does not support them (D23).
func (s *Stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		if a.Name != "" {
			return nil, fmt.Errorf("dtelsql: named parameters are not supported (argument %d %q)", i+1, a.Name)
		}
		if a.Ordinal != i+1 {
			return nil, fmt.Errorf("dtelsql: arguments must bind by ordinal: position %d carries ordinal %d", i+1, a.Ordinal)
		}
		vals[i] = a.Value
	}
	return s.conn.execute(ctx, s.plan, vals)
}

// Query implements driver.Stmt: the deprecated non-context prepare
// fallback (doc/01 sec 2.1). The interface carries no context, so this
// path passes context.Background(); database/sql never calls it when
// StmtQueryContext is implemented (ctxutil.go ctxDriverStmtQuery
// prefers QueryContext), so it serves only direct driver.Stmt callers
// without a context. Cancellation for database/sql users flows through
// QueryContext above (card 11, decision D35).
func (s *Stmt) Query(args []driver.Value) (driver.Rows, error) {
	return s.conn.execute(context.Background(), s.plan, args)
}
