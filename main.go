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
	"strings"
	"syscall"

	"dtel/telemetry"
)

var version = "dev"

func main() {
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
	return 2
}

func (o *options) run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if err := o.parse(args); err != nil {
		return err
	}
	if o.showVersion {
		_, err := fmt.Fprintln(out, "dtel", version)
		return err
	}
	if o.help {
		_, err := io.WriteString(out, usage)
		return err
	}
	if len(o.program) > 0 {
		o.debugf("wrapping %q", o.program[0])
		return o.wrap(ctx, in, out)
	}
	if o.command == "mark" {
		return o.mark(out)
	}
	paths, err := o.sources()
	if err != nil {
		return err
	}
	if out == os.Stdout {
		signal.Ignore(syscall.SIGPIPE)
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
		dir, w, err := o.createRun()
		if err != nil {
			return err
		}
		r := newReport(dir)
		err = scan(func(record telemetry.Record) error {
			if err := w.Append(record); err != nil {
				return err
			}
			r.Count(record)
			return nil
		})
		return r.finish(sealRun(dir, w, err), o.reportFile)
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
