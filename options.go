package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"dtel/telemetry"
)

const usage = `usage: dtel [options] PATTERN
       dtel [options] slice [FILE | -]
       dtel [options] csv --fields LIST [FILE | -]
       dtel [options] write [FILE | -]
       dtel [--debug] [--store ROOT] [--] PROGRAM [ARG ...]

A bare pattern searches the store using a Go regexp on each NDJSON line.
Use -f - for stdin. Use (?i) for case-insensitive matches.

Explicit command-line arguments override environment variables.
Each option uses DTEL_<NAME>, e.g. --limit overrides DTEL_LIMIT.
The store defaults to $TMPDIR or /tmp. Capture and write always create
<store>/<run-id> and print its path to stderr. Use -f for a specific run.

Global options (also accepted immediately after a built-in command)
  -f, --input PATH   file, run directory, or - for stdin. Repeat in order.
  --store ROOT       archive root for new runs and archive discovery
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

DTEL_INPUT is a colon-separated list. Explicit inputs replace the list.
slice and csv use the current run, configured store or stdin. write defaults
to stdin. Boolean defaults such as DTEL_DEBUG=true accept --debug=false.
Use dtel -- PROGRAM to force execution. Program arguments pass through.
Paths starting with /, ./ or ../ run directly. For patterns that look like
commands, flags or paths, use --regexp PATTERN.

Examples:
  dtel 'ERROR'
  dtel -f run --sig log '(?i)timeout|refused'
  dtel -f a.ndjson -f b.ndjson.zst --limit 10 'timeout'
  dtel --debug --store runs ./integration.sh
  dtel -f run slice --sig span | dtel -f - csv --fields ts,svc,name
`

type options struct {
	command, store, fields     string
	inputs, program            []string
	query                      telemetry.Query
	debug, help, explicitStore bool
	stderr                     io.Writer
}

func (o *options) debugf(format string, args ...any) {
	if o.debug {
		fmt.Fprintf(o.stderr, "dtel: "+format+"\n", args...)
	}
}

// Only parse a second set of flags for a known built-in. In particular,
// never interpret a program's own --store, --help or --debug flags.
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
	fs.Func("store", "archive root", func(store string) error {
		if store == "" || o.store != "" {
			return errors.New("expected one nonempty store")
		}
		o.store = store
		return nil
	})
	fs.BoolVar(&o.debug, "debug", false, "diagnostics")
	fs.BoolVar(&o.help, "help", false, "show help")
	fs.BoolVar(&o.help, "h", false, "show help")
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
	if err := fs.Parse(args); err != nil || o.help {
		return err
	}
	rest := fs.Args()
	n := len(args) - len(rest)
	forced := n > 0 && args[n-1] == "--"
	switch {
	case forced && len(rest) == 0:
		return errors.New("expected a program after --")
	case len(rest) == 0:
		o.command = "match"
	case !forced && (rest[0] == "slice" || rest[0] == "csv" || rest[0] == "write"):
		o.command = rest[0]
		if o.command == "csv" {
			fs.StringVar(&o.fields, "fields", "", "CSV fields")
		}
		if err := fs.Parse(rest[1:]); err != nil || o.help {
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
		if err := fs.Set("regexp", rest[0]); err != nil {
			return err
		}
	default:
		var invalid string
		fs.Visit(func(f *flag.Flag) {
			if !wrapperOption(f.Name) {
				invalid = f.Name
			}
		})
		if invalid != "" {
			return fmt.Errorf("-%s cannot be used to wrap a program", invalid)
		}
		o.program = rest
	}
	o.explicitStore = o.store != ""
	if o.command != "write" && o.explicitStore && len(o.inputs) > 0 {
		return errors.New("choose --store or input paths")
	}
	if err := o.environment(fs); err != nil || o.help || len(o.program) > 0 {
		return err
	}
	if o.command == "match" && q.Match == nil {
		return errors.New(strings.TrimSpace(usage))
	}
	if o.command == "csv" && o.fields == "" {
		return errors.New("csv requires --fields")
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

func wrapperOption(name string) bool {
	switch name {
	case "store", "debug", "help", "h":
		return true
	}
	return false
}

// Apply defaults after parsing both flag positions. Explicit false, zero,
// empty strings and positional inputs must win even over malformed defaults.
func (o *options) environment(fs *flag.FlagSet) error {
	explicit := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	if explicit["h"] {
		explicit["help"] = true
	}
	var err error
	fs.VisitAll(func(f *flag.Flag) {
		name := f.Name
		if err != nil || explicit[name] || name == "h" || name == "f" {
			return
		}
		if len(o.program) > 0 && !wrapperOption(name) {
			return
		}
		key := "DTEL_" + strings.ToUpper(name)
		v := os.Getenv(key)
		if v == "" {
			return
		}
		if name == "input" {
			if len(o.inputs) > 0 || (o.explicitStore && o.command != "write") {
				return
			}
			for _, path := range filepath.SplitList(v) {
				if err = f.Value.Set(path); err != nil {
					break
				}
			}
		} else {
			err = f.Value.Set(v)
		}
		if err != nil {
			err = fmt.Errorf("%s: %w", key, err)
		}
	})
	return err
}
