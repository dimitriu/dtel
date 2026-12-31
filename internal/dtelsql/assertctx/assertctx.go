// Package assertctx carries the dtel-sql assert command's opt-in
// marker through context.Context (card 31, doc/15-sql-cli-proposal.md
// implementation sketch 1).
//
// The proposal asks for "a private context key and an assertion
// context constructor so the shared execution path can inspect the
// resolved effective LIMIT before scanning (to reject LIMIT 0 in
// assert) while keeping this policy out of ordinary database/sql
// calls". This package is that mechanism: cmd/dtel-sql wraps the
// context of its assert QueryContext call with New, and the driver's
// shared execution path (Conn.execute in exec.go) checks Active after
// resolving the effective LIMIT, rejecting LIMIT 0 only when the
// marker is present. Ordinary database/sql callers never set the
// marker, so LIMIT 0 stays legal for them (it returns no rows without
// scanning).
//
// The package lives under internal/ so the marker is not part of the
// driver's public API: only code inside this module can construct or
// inspect it.
package assertctx

import "context"

// key is the private context key type. The zero-sized struct type is
// unique to this package, so no other package can forge or collide
// with the marker.
type key struct{}

// New returns a context derived from ctx that carries the assertion
// marker. cmd/dtel-sql's assert command calls it on the context it
// passes to QueryContext.
func New(ctx context.Context) context.Context {
	return context.WithValue(ctx, key{}, true)
}

// Active reports whether ctx carries the assertion marker. A nil ctx
// reports false.
func Active(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(key{}).(bool)
	return v
}
