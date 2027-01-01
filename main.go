// Command dtel captures and filters OpenTelemetry data for a single execution.
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/dimitriu/dtel/internal/dtelsql/cli"
	"github.com/dimitriu/dtel/internal/notices"
	"github.com/dimitriu/dtel/telemetry"
)

var version = "dev"

func main() {
	if os.Args[0] == watcherName {
		if watchParent() != nil {
			os.Exit(2)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "sql" {
		os.Exit(sqlcli.Main(context.Background(), os.Args[2:], os.Stdin, os.Stdout, os.Stderr))
	}
	// Keep diagnostic writes to a closed pipe from terminating the wrapper.
	// Notify leaves the default SIGPIPE disposition intact for exec.
	pipes := make(chan os.Signal, 1)
	signal.Notify(pipes, syscall.SIGPIPE)
	defer signal.Stop(pipes)
	// Diagnostics are best effort. A closed stderr must not change the child status.
	diag := log.New(os.Stderr, "dtel: ", 0)
	err := run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, diag)
	if err == nil {
		return
	}
	code := exitCode(err)
	if _, ok := errors.AsType[*exec.ExitError](err); !ok {
		diag.Print(err)
	}
	os.Exit(code)
}

func exitCode(err error) int {
	if err == nil {
		return 0
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
		return exit.ExitCode()
	}
	if sig, ok := errors.AsType[interrupted](err); ok {
		return 128 + int(sig)
	}
	return 2
}

func run(ctx context.Context, args []string, in io.Reader, out io.Writer, diag *log.Logger) error {
	if len(args) == 1 && args[0] == "--notices" {
		return notices.Write(out)
	}
	o := &options{diag: diag}
	if err := parse(args, o); err != nil {
		return err
	}
	if o.showVersion {
		v := version
		if info, ok := debug.ReadBuildInfo(); ok && v == "dev" && strings.HasPrefix(info.Main.Version, "v") {
			v = info.Main.Version
		}
		_, err := fmt.Fprintln(out, "dtel", v)
		return err
	}
	if o.help {
		_, err := io.WriteString(out, usage)
		return err
	}
	if o.reportFile != "" {
		if err := checkReportPath(o.reportFile); err != nil {
			return err
		}
	}
	if o.command == "mark" {
		return mark(o, out)
	}
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGQUIT)
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGHUP} {
		if !signal.Ignored(sig) {
			signal.Notify(signals, sig)
		}
	}
	defer signal.Stop(signals)
	if len(o.program) > 0 {
		return wrap(ctx, o, in, out, signals)
	}

	// Give interrupted writers and followers time to publish their final
	// state. An inherited descriptor can stay blocked even after Close.
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	done := make(chan error, 1)
	go func() { done <- execute(ctx, o, in, out) }()
	select {
	case err := <-done:
		return err
	case sig := <-signals:
		cause := interrupted(sig.(syscall.Signal))
		cancel(cause)
		select {
		case err := <-done:
			return errors.Join(cause, err)
		case <-signals:
		case <-time.After(time.Second):
		}
		return cause
	}
}

func execute(ctx context.Context, o *options, in io.Reader, out io.Writer) error {
	paths, err := o.sources(ctx)
	if err != nil {
		return err
	}
	if o.follow && (len(paths) != 1 || paths[0] == "-") {
		return errors.New("--follow requires one run directory")
	}
	switch o.command {
	case "stats":
		return stats(ctx, o, paths, in, out)
	case "submit":
		return submit(ctx, paths[0], o.endpoint, o.fromBatch)
	case "report":
		return outputError(reports(ctx, paths, out))
	case "write":
		return write(ctx, o, paths, in)
	case "csv":
		sink := telemetry.NewCSV(out, strings.Split(o.fields, ","))
		_, err = o.scan(ctx, paths, in, sink.Append)
		return errors.Join(outputError(err), outputError(sink.Close()))
	default:
		b := bufio.NewWriter(out)
		appendRow := func(r telemetry.Record) error {
			if _, err := b.Write(r.Raw); err != nil {
				return err
			}
			return b.WriteByte('\n')
		}
		if o.follow {
			err = telemetry.FollowDir(ctx, paths[0], o.query, o.idle, appendRow, b.Flush)
		} else {
			_, err = o.scan(ctx, paths, in, appendRow)
		}
		return errors.Join(outputError(err), outputError(b.Flush()))
	}
}

func write(ctx context.Context, o *options, paths []string, in io.Reader) error {
	for _, path := range paths {
		if path != "-" {
			if _, err := os.Stat(path); err != nil {
				return err
			}
		}
	}
	dir, w, err := o.createRun()
	if err != nil {
		return err
	}
	r := newReport(dir)
	running, err := o.scan(ctx, paths, in, w.Append)
	if running {
		err = errors.Join(err, telemetry.ErrRunning)
	}
	err = r.seal(w, err)
	if sig, ok := errors.AsType[interrupted](context.Cause(ctx)); ok {
		r.InterruptedBy = int(sig)
	}
	return r.finish(err, o.reportFile)
}

// Ignore a downstream reader closing early, but keep independent errors
// such as a damaged frame or a failed scan.
func outputError(err error) error {
	for e := err; e != nil; e = errors.Unwrap(e) {
		if joined, ok := e.(interface{ Unwrap() []error }); ok {
			for _, cause := range joined.Unwrap() {
				if outputError(cause) != nil {
					return err
				}
			}
			return nil
		}
		if errors.Unwrap(e) == nil && errors.Is(e, syscall.EPIPE) {
			return nil
		}
	}
	return err
}
