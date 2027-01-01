// Package dtelsql implements a read-only database/sql driver over the
// sealed run directories written by dtel: NDJSON telemetry captures
// (logs, spans, metrics), one JSON object per line, stored inside
// concatenated zstd frames.
//
// The driver registers itself with database/sql under the name "dtel".
// The DSN is the path to one sealed run directory, that is a directory
// containing manifest.json (see doc/02-saved-format.md sec b).
package dtelsql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
)

func init() {
	sql.Register("dtel", &Driver{})
}

// Driver implements driver.Driver and driver.DriverContext. Open
// accepts a DSN naming one dtel run directory.
type Driver struct{}

var _ driver.DriverContext = (*Driver)(nil)

// Open parses the DSN, which is the path to one run directory, and
// returns a connection to it. It delegates to OpenConnector so direct
// Driver.Open callers get the same once-per-handle path anchoring as
// database/sql users (card 24, finding 10, decision D72). The directory
// itself is validated when the run is opened for reading (OpenRun,
// milestone M2), not here: validation stays lazy (decision D3).
func (d *Driver) Open(dsn string) (driver.Conn, error) {
	c, err := d.OpenConnector(dsn)
	if err != nil {
		return nil, err
	}
	return c.Connect(context.Background())
}

// OpenConnector implements driver.DriverContext. database/sql calls it
// ONCE per sql.Open (sql.go:868-884), and the returned Connector then
// opens every pooled connection, instead of Driver.Open being called
// per connection.
//
// Card 24 (finding 10, decision D72): the run directory path is
// resolved to an ABSOLUTE path here, once per database handle, at
// connector creation. Previously each connection kept the cleaned but
// still relative DSN and every query resolved it against the process
// working directory AT QUERY TIME, so opening "." from inside a fixture
// yielded run_id "." and a later os.Chdir could redirect an existing
// *sql.DB to another capture. Anchoring at connector creation fixes
// both: run_id derives from the absolute directory (exec.go
// filepath.Base(run.Dir())), and later working-directory changes cannot
// redirect the handle. Manifest and directory validation stay LAZY at
// first use (OpenRun in execute/Ping, decisions D3/D28) - OpenConnector
// only parses the DSN and makes the path absolute, which touches no
// target filesystem state (anchoring is pure path arithmetic plus
// os.Getwd). Per doc/01 sec 6 gotcha 11, OpenConnector is called
// eagerly by sql.Open, so a DSN parse error (empty DSN) now surfaces at
// sql.Open time; directory/manifest refusals still surface at
// Ping/Query time.
//
// Review 4 R1 (doc-18 ISSUE 37): the anchored path keeps its
// components (no lexical cleaning - see anchorRunDir), and the
// PHYSICAL resolution (symlinks followed before ".." is applied,
// filepath.EvalSymlinks) happens at first filesystem use inside
// OpenRun, so the lazy open contract is unchanged while the opened
// capture is the one the kernel and the shell would select.
//
// Card 28 (LEAD-A3 in doc/13-join-proposal.md): the registered
// driver's path-only DSN keeps working unchanged - OpenConnector
// delegates to the shared NewConnector with the zero Options, which
// selects the default join budget.
func (d *Driver) OpenConnector(dsn string) (driver.Connector, error) {
	dir, err := parseDSN(dsn)
	if err != nil {
		return nil, err
	}
	return NewConnector(dir, Options{})
}

// defaultJoinBudgetBytes is the join budget a zero Options selects
// (card 28, LEAD-A3): 64 MiB per joined query for retained index and
// sort data together, initially. The default is calibrated against
// real runs before being treated as stable (doc/13 sketch 4); the
// calibration data and the keep/change decision are recorded in
// doc/07-impl-decisions.md.
const defaultJoinBudgetBytes = 64 << 20

// defaultGroupBudgetBytes is the group budget a zero Options selects
// (card 32, doc/16-aggregation-proposal.md sketch 3): a PROVISIONAL
// 64 MiB per grouped query for retained group state and aggregate
// output buffering together. Like the join default it bounds accounted
// storage, not process RSS, and is calibrated against real runs before
// being treated as stable (doc/07-impl-decisions.md).
const defaultGroupBudgetBytes = 64 << 20

// Options configures one Connector created by NewConnector (card 28,
// LEAD-A3 in doc/13-join-proposal.md). The zero value selects the
// defaults, so the registered driver's path-only DSN needs no options.
type Options struct {
	// JoinBudgetBytes bounds the ACCOUNTED storage one join execution
	// retains across index build and sort buffering together: raw
	// right-line copies, key bytes, bucket and entry storage, and
	// buffered order/projected values including string contents.
	// Zero selects defaultJoinBudgetBytes (64 MiB); negative values
	// are rejected at NewConnector. This bounds accounted storage,
	// NOT process RSS - decoder buffers, transient maps, Go allocator
	// overhead and concurrent queries need extra headroom, so limit
	// pool concurrency on small machines (sql.DB.SetMaxOpenConns)
	// and do not read this as a hard heap cap. A fresh counter is
	// allocated per execution, including prepared-statement reuse.
	JoinBudgetBytes int64
	// GroupBudgetBytes bounds the ACCOUNTED storage one grouped query
	// execution retains across group state and aggregate output
	// buffering together (card 32, doc/16 sketch 3): encoded group
	// keys, key copies, hash overhead, group capacity, accumulator
	// storage, retained strings (including MAX(TEXT) growth) and the
	// aggregate output order buffer while they coexist. Zero selects
	// defaultGroupBudgetBytes (64 MiB, provisional); negative values
	// are rejected at NewConnector. For a grouped JOIN the execution
	// shares ONE counter with the join build - the smaller of the two
	// resolved limits applies, so a query with two operators never
	// silently doubles its allowance (ISSUE 11(j)); an ordinary join
	// keeps JoinBudgetBytes alone and a grouped single-table query
	// uses GroupBudgetBytes alone. Join phases fail with
	// ErrJoinBudget, grouping phases (including the aggregate output
	// sort) with ErrGroupBudget, both observable through Rows.Err.
	// This is an estimate of retained data, NOT a process memory
	// ceiling; there is no spilling, sampling or dropping of groups.
	// A fresh counter is allocated per execution.
	GroupBudgetBytes int64
}

// NewConnector returns a Connector over one run directory with the
// given options (card 28, LEAD-A3). It shares card 24's path
// anchoring with Driver.OpenConnector: the directory path is made
// absolute ONCE here, the options are copied into the Connector, and
// run validation stays lazy (OpenRun at first use). Use it with
// sql.OpenDB to override the join or group budget; sql.Open("dtel", dir)
// keeps the path-only DSN with the default budgets.
func NewConnector(dir string, opts Options) (driver.Connector, error) {
	if opts.JoinBudgetBytes < 0 {
		return nil, fmt.Errorf("dtelsql: invalid Options: JoinBudgetBytes is negative (%d); zero selects the default of %d bytes (64 MiB)", opts.JoinBudgetBytes, defaultJoinBudgetBytes)
	}
	if opts.GroupBudgetBytes < 0 {
		return nil, fmt.Errorf("dtelsql: invalid Options: GroupBudgetBytes is negative (%d); zero selects the default of %d bytes (64 MiB)", opts.GroupBudgetBytes, defaultGroupBudgetBytes)
	}
	if opts.JoinBudgetBytes == 0 {
		opts.JoinBudgetBytes = defaultJoinBudgetBytes
	}
	if opts.GroupBudgetBytes == 0 {
		opts.GroupBudgetBytes = defaultGroupBudgetBytes
	}
	return anchorConnector(dir, opts)
}

// anchorConnector makes the run directory path absolute once, at
// connector creation, and returns the Connector over it (card 24,
// finding 10, decision D72). Card 28's NewConnector shares this
// function (LEAD-A3): the options travel with the anchored path.
// Card 34 (R6): the anchoring goes through the one shared path
// validator/anchor (run.go anchorRunDir), the same one OpenRun uses,
// so NewConnector("", Options{}) is rejected exactly like
// sql.Open("dtel", "") instead of resolving to the current directory.
// Review 4 R1 (ISSUE 37): the anchored path preserves its components;
// the physical resolution is deferred to OpenRun at first use, so
// connector creation still touches no target filesystem state.
func anchorConnector(dir string, opts Options) (driver.Connector, error) {
	abs, err := anchorRunDir(dir)
	if err != nil {
		return nil, err
	}
	return &Connector{dir: abs, opts: opts}, nil
}

// Connector implements driver.Connector over one anchored run
// directory: Connect hands out stateless Conns that all share the
// absolute path fixed at connector creation and the options copied
// at construction (card 28, LEAD-A3). The path keeps its original
// components (review 4 R1) and is resolved physically at first
// filesystem use in OpenRun.
type Connector struct {
	dir  string  // absolute run directory path, anchored at creation, components preserved
	opts Options // copied at construction; zero fields already defaulted
}

var _ driver.Connector = (*Connector)(nil)

// Connect implements driver.Connector. It does no I/O and no
// validation: the Conn is stateless and the run directory is validated
// lazily at first use (OpenRun in execute/Ping, decisions D3/D28/D30),
// so there is nothing here that could block on or fail for the ctx.
func (c *Connector) Connect(ctx context.Context) (driver.Conn, error) {
	return &Conn{dir: c.dir, opts: c.opts}, nil
}

// Driver implements driver.Connector. The Driver is stateless, so a
// fresh value is identical to the registered one.
func (c *Connector) Driver() driver.Driver { return &Driver{} }

// parseDSN validates the DSN and returns the run directory path.
// The DSN is a plain directory path; key/value options may be added
// later without changing callers. The nonempty check is the one shared
// path validator (run.go validateRunDir, card 34 R6), so the registered
// driver, NewConnector and OpenRun all reject an empty path identically.
//
// Review 4 R1 (doc-18 ISSUE 37): the path is returned with its
// components PRESERVED - no filepath.Clean here. Cleaning removes
// "name/.." lexically before symlink resolution and can silently
// select a different capture than the physical resolution the shell,
// jq and the kernel perform; anchoring (anchorRunDir, which also
// preserves components) and the physical resolution at first
// filesystem use (OpenRun) handle the path instead.
func parseDSN(dsn string) (string, error) {
	if err := validateRunDir(dsn); err != nil {
		return "", err
	}
	return dsn, nil
}
