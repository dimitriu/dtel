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

func main() {
	err := run(context.Background(), os.Args[1:], os.Stdin, os.Stdout)
	if err == nil {
		return
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			os.Exit(128 + int(status.Signal()))
		}
		os.Exit(exit.ExitCode())
	}
	fmt.Fprintln(os.Stderr, "dtel:", err)
	os.Exit(2)
}

func run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	o := options{stderr: os.Stderr}
	return o.run(ctx, args, in, out)
}

func (o *options) run(ctx context.Context, args []string, in io.Reader, out io.Writer) error {
	if err := o.parse(args); err != nil {
		return err
	}
	if o.help {
		_, err := io.WriteString(out, usage)
		return err
	}
	if len(o.program) > 0 {
		o.debugf("wrapping %q", o.program[0])
		return wrap(ctx, o.dir, o.program, in, out)
	}
	paths, err := o.sources()
	if err != nil {
		return err
	}
	o.debugf("selected %d input(s)", len(paths))
	scan := func(consume func(telemetry.Record) error) error {
		return o.scan(ctx, paths, in, consume)
	}
	if o.command == "write" {
		w, err := telemetry.Create(o.dir)
		if err != nil {
			return err
		}
		if err = scan(w.Append); err != nil {
			return errors.Join(err, w.Abort())
		}
		return w.Close()
	}
	if out == os.Stdout {
		signal.Ignore(syscall.SIGPIPE)
	}
	var flush func() error
	if o.command == "csv" {
		sink := telemetry.NewCSV(out, strings.Split(o.fields, ","))
		err = scan(sink.Append)
		flush = sink.Close
	} else {
		b := bufio.NewWriter(out)
		err = scan(func(r telemetry.Record) error {
			if _, err := b.Write(r.Raw); err != nil {
				return err
			}
			return b.WriteByte('\n')
		})
		flush = b.Flush
	}
	if flushErr := flush(); err == nil {
		err = flushErr
	}
	if errors.Is(err, syscall.EPIPE) {
		return nil
	}
	return err
}
