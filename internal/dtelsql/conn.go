package dtelsql

import (
	"context"
	"database/sql/driver"
	"errors"
)

// ErrReadOnly is returned by Conn.Begin and Stmt.Exec: this driver is
// read-only and does not support transactions or writes, so no
// driver.Tx type is needed (doc/01-driver-contract.md sec 5).
var ErrReadOnly = errors.New("dtelsql: read-only driver, transactions unsupported")

// Conn implements driver.Conn for one run directory.
type Conn struct {
	dir string
	// opts are the connector's options copied at Connect (card 28,
	// LEAD-A3): JoinBudgetBytes bounds one join execution's accounted
	// storage. Single-table queries never read it.
	opts Options
}

// Prepare plans the query and returns a statement holding the plan.
// An unsupported query fails here, before any scanning happens.
func (c *Conn) Prepare(query string) (driver.Stmt, error) {
	p, err := planQuery(query)
	if err != nil {
		return nil, err
	}
	return &Stmt{conn: c, plan: p}, nil
}

// QueryContext implements driver.QueryerContext: the fast path that
// skips Prepare/Stmt entirely (doc/01-driver-contract.md sec 2.2).
// ? placeholders bind by ordinal: argument i (1-based) feeds the i-th
// ? in the query text, which vitess names v1..vN in textual order.
//
// It returns driver.ErrSkip to fall back to the prepare path when the
// query cannot be planned (the fallback surfaces the same planning
// error from Conn.Prepare) or when named arguments are used, which
// this driver does not support. The query context travels into the
// row set, which polls it once per scanned row so cancellation stops
// the scan promptly (card 9, decision D29); the prepare path carries
// its ctx the same way through Stmt.QueryContext (card 11, D35).
func (c *Conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	p, err := planQuery(query)
	if err != nil {
		return nil, driver.ErrSkip
	}
	vals := make([]driver.Value, len(args))
	for i, a := range args {
		if a.Name != "" || a.Ordinal != i+1 {
			// Named or out-of-order arguments are unsupported; the
			// prepare path rejects them with database/sql's own error.
			return nil, driver.ErrSkip
		}
		vals[i] = a.Value
	}
	return c.execute(ctx, p, vals)
}

// Ping implements driver.Pinger: db.Ping validates the run directory
// and manifest.json, so it proves the DSN names a sealed run, not just
// that a connection object could be allocated
// (doc/01-driver-contract.md sec 5). The OpenRun error is returned
// as-is, not wrapped in driver.ErrBadConn: an unsealed directory is a
// bad DSN, not a broken connection, and retrying on a fresh connection
// would fail identically (decision D28).
func (c *Conn) Ping(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := OpenRun(c.dir)
	return err
}

// ResetSession implements driver.SessionResetter. The connection is
// stateless - it holds only the run directory path and every query
// opens its own reader - so there is nothing to reset
// (doc/01-driver-contract.md sec 1.2, decision D30).
func (c *Conn) ResetSession(ctx context.Context) error { return nil }

// IsValid implements driver.Validator. The connection holds no open
// resources, so it is always valid; a damaged or unsealed directory
// surfaces as a query or Ping error, not as an invalid connection
// (decision D30).
func (c *Conn) IsValid() bool { return true }

// Close implements driver.Conn. There is nothing to release: every
// query opens and closes its own run reader.
func (c *Conn) Close() error { return nil }

// Begin implements driver.Conn. The driver is read-only, so it always
// returns ErrReadOnly.
func (c *Conn) Begin() (driver.Tx, error) {
	return nil, ErrReadOnly
}
