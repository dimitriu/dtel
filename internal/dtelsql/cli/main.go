// Package sqlcli implements the query and assert commands exposed by
// the combined dtel binary as "dtel sql". It preserves the standalone
// CLI's diagnostics, output encoding, exit statuses and signal behavior.
package sqlcli

import (
	"context"
	"io"
	"os"
	"os/signal"
	"syscall"
)

// Main runs the SQL command with argv containing the arguments after
// "sql". The combined root main owns os.Exit; Main only returns a status.
//
// Signal handling mirrors the former standalone main. SIGINT and SIGTERM
// cancel the command context and are observed separately so their statuses
// remain 130 and 143. SIGPIPE is registered without cancellation so output
// failures reach the encoder and return 2 instead of terminating the process.
// All signal registrations are stopped before Main returns.
func Main(ctx context.Context, argv []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	// Do not act on SIGPIPE itself: EPIPE is an output error, not an
	// external kill, and must follow the command's ordinary exit-2 path.
	sigPipe := make(chan os.Signal, 1)
	signal.Notify(sigPipe, syscall.SIGPIPE)

	code := run(ctx, argv, stdin, stdout, stderr)

	// Cleanup belongs here because the root's os.Exit runs no defers.
	stop()
	signal.Stop(sigCh)
	signal.Stop(sigPipe)
	select {
	case s := <-sigCh:
		if sig, ok := s.(syscall.Signal); ok {
			return 128 + int(sig)
		}
	default:
	}
	return code
}
