package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/dimitriu/dtel/telemetry"
)

var version = "dev"

func main() {
	if os.Args[0] == watcherName {
		watchParent()
		return
	}
	// Keep diagnostic writes to a closed pipe from terminating the wrapper.
	// Notify leaves the default SIGPIPE disposition intact for exec.
	pipes := make(chan os.Signal, 1)
	signal.Notify(pipes, syscall.SIGPIPE)
	defer signal.Stop(pipes)
	o := options{stderr: os.Stderr}
	err := o.run(context.Background(), os.Args[1:], os.Stdin, os.Stdout)
	if err == nil {
		return
	}
	code := exitCode(err)
	if _, ok := errors.AsType[*exec.ExitError](err); !ok {
		fmt.Fprintln(os.Stderr, "dtel:", err)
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

func (o *options) run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if err := o.parse(args); err != nil {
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
	if len(o.program) > 0 {
		return o.wrap(ctx, in, out)
	}
	if o.command == "mark" {
		return o.mark(out)
	}
	paths, err := o.sources()
	if err != nil {
		return err
	}

	if o.follow && (len(paths) != 1 || paths[0] == "-") {
		return errors.New("--follow requires one run directory")
	}
	if o.command == "compact" {
		return outputError(o.compact(ctx, paths, in, out))
	}
	if o.command == "submit" {
		return submit(ctx, paths[0], o.endpoint)
	}
	if o.command == "report" {
		return outputError(reports(paths, out))
	}
	o.debugf("selected %d input(s)", len(paths))
	var flush func() error
	scan := func(consume func(telemetry.Record) error) error {
		if o.follow {
			return telemetry.FollowDir(ctx, paths[0], o.query, o.idle, consume, flush)
		}
		return o.scan(ctx, paths, in, consume)
	}
	if o.command == "write" {
		for _, path := range paths {
			if path == "-" {
				continue
			}
			if _, err := os.Stat(path); err != nil {
				return err
			}
		}
		dir, w, err := o.createRun()
		if err != nil {
			return err
		}
		r := newReport(dir)
		err = r.seal(w, scan(w.Append))
		return r.finish(err, o.reportFile)
	}
	if o.command == "csv" {
		sink := telemetry.NewCSV(out, strings.Split(o.fields, ","))
		err = scan(sink.Append)
		flush = sink.Close
	} else {
		b := bufio.NewWriter(out)
		flush = b.Flush
		err = scan(func(r telemetry.Record) error {
			if _, err := b.Write(r.Raw); err != nil {
				return err
			}
			return b.WriteByte('\n')
		})
	}
	if flushErr := flush(); err == nil {
		err = flushErr
	}
	return outputError(err)
}

// A downstream reader such as head may finish before the producer.
func outputError(err error) error {
	if errors.Is(err, syscall.EPIPE) {
		return nil
	}
	return err
}
