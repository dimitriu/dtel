package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"dtel/telemetry"
)

const usage = `usage: dtel [options] PATTERN
       dtel [options] slice [FILE | -]
       dtel [options] csv --fields LIST [FILE | -]
       dtel [options] write --dir NEW [FILE | -]
       dtel [--debug] [--dir NEW] [--] PROGRAM [ARG ...]

A single bare argument searches all archives in DTEL_STORE using a Go
regexp on each raw JSON line. Without DTEL_STORE, search your temporary
dtel runs. Use -f - for stdin. Use (?i) for case-insensitive matches.

Global options (also accepted immediately after a built-in command)
  -f, --input PATH   file, run directory, or - for stdin. Repeat in order.
  --dir DIR          read one run, or create a new run for write or PROGRAM
  --debug            print execution and input diagnostics to stderr
  -h, --help         print this help

Record filters
  --sig LIST         comma-separated log,span,metric
  --svc NAME         exact service
  --trace ID         32-digit hexadecimal trace ID
  --from TIME        inclusive RFC3339 timestamp
  --to TIME          exclusive RFC3339 timestamp
  --limit N          maximum matches across all inputs (0 = all)
  --regexp PATTERN   explicit pattern, also usable on slice, csv and write

slice and csv default to DTEL_DIR or stdin. write imports stdin by default.
Use dtel -- PROGRAM to force execution. Program arguments pass through.
Paths starting with /, ./ or ../ run directly. For patterns that look like
commands, flags or paths, use --regexp PATTERN.

Examples:
  dtel 'ERROR'
  dtel --dir run --sig log '(?i)timeout|refused'
  dtel -f a.ndjson -f b.ndjson.zst --limit 10 'timeout'
  dtel --debug --dir run ./integration.sh
  dtel --dir run slice --sig span | dtel -f - csv --fields ts,svc,name
`

type options struct {
	command, dir, fields string
	inputs, program      []string
	query                telemetry.Query
	debug, help          bool
	stderr               io.Writer
}

func (o *options) debugf(format string, args ...any) {
	if o.debug {
		fmt.Fprintf(o.stderr, "dtel: "+format+"\n", args...)
	}
}

// Only parse a second set of flags for a known built-in. In particular,
// never interpret a program's own --dir, --help or --debug flags.
func (o *options) parse(args []string) error {
	var sigs, from, to string
	q := &o.query
	fs := flag.NewFlagSet("dtel", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	add := func(path string) error {
		if path == "" {
			return errors.New("empty input path")
		}
		o.inputs = append(o.inputs, path)
		return nil
	}
	fs.Func("input", "input path", add)
	fs.Func("f", "input path", add)
	fs.Func("dir", "run directory", func(dir string) error {
		if dir == "" || o.dir != "" {
			return errors.New("expected one nonempty directory")
		}
		o.dir = dir
		return nil
	})
	fs.BoolVar(&o.debug, "debug", false, "diagnostics")
	fs.StringVar(&sigs, "sig", "", "signals")
	fs.StringVar(&q.Service, "svc", "", "service")
	fs.StringVar(&q.TraceID, "trace", "", "trace ID")
	fs.StringVar(&from, "from", "", "lower bound")
	fs.StringVar(&to, "to", "", "upper bound")
	fs.IntVar(&q.Limit, "limit", 0, "row limit")
	setPattern := func(pattern string) error {
		if q.Match != nil {
			return errors.New("specify only one pattern")
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return err
		}
		q.Match = re.Match
		return nil
	}
	fs.Func("regexp", "pattern", setPattern)
	parse := func(a []string) error {
		err := fs.Parse(a)
		if errors.Is(err, flag.ErrHelp) {
			o.help = true
			return nil
		}
		return err
	}
	if err := parse(args); err != nil || o.help {
		return err
	}
	rest := fs.Args()
	n := len(args) - len(rest)
	forced := n > 0 && args[n-1] == "--"
	switch {
	case forced && len(rest) == 0:
		return errors.New("expected a program after --")
	case len(rest) == 0:
		if q.Match == nil {
			return errors.New(strings.TrimSpace(usage))
		}
		o.command = "match"
	case !forced && (rest[0] == "slice" || rest[0] == "csv" || rest[0] == "write"):
		o.command = rest[0]
		if o.command == "csv" {
			fs.StringVar(&o.fields, "fields", "", "CSV fields")
		}
		if err := parse(rest[1:]); err != nil || o.help {
			return err
		}
		if fs.NArg() > 1 || (fs.NArg() > 0 && len(o.inputs) > 0) {
			return errors.New("use repeated -f to select multiple inputs")
		}
		if fs.NArg() == 1 {
			if err := add(fs.Arg(0)); err != nil {
				return err
			}
		}
	case !forced && len(rest) == 1 && !programPath(rest[0]):
		o.command = "match"
		if err := setPattern(rest[0]); err != nil {
			return err
		}
	default:
		var invalid string
		fs.Visit(func(f *flag.Flag) {
			if f.Name != "dir" && f.Name != "debug" {
				invalid = f.Name
			}
		})
		if invalid != "" {
			return fmt.Errorf("-%s cannot be used to wrap a program", invalid)
		}
		o.program = rest
		return nil
	}
	if o.command == "write" && o.dir == "" {
		return errors.New("write requires --dir NEW")
	}
	if o.command == "csv" && o.fields == "" {
		return errors.New("csv requires --fields")
	}
	if o.command != "write" && o.dir != "" && len(o.inputs) > 0 {
		return errors.New("choose --dir or input paths")
	}
	if sigs != "" {
		q.Signals = strings.Split(sigs, ",")
	}
	q.TraceID = strings.ToLower(q.TraceID)
	var err error
	if q.From, err = bound(from); err != nil {
		return err
	}
	if q.To, err = bound(to); err != nil {
		return err
	}
	return q.Validate()
}

func programPath(name string) bool {
	return strings.HasPrefix(name, "/") || strings.HasPrefix(name, "./") || strings.HasPrefix(name, "../")
}

func bound(s string) (*int64, error) {
	if s == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return nil, err
	}
	ns := t.UnixNano()
	if !time.Unix(0, ns).Equal(t) {
		return nil, fmt.Errorf("timestamp outside Unix nanosecond range: %s", s)
	}
	return &ns, nil
}
