package main

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/dimitriu/dtel/telemetry"
)

const usage = `dtel - Disposable telemetry

Usage
  dtel [CAPTURE OPTIONS] -- PROGRAM [ARG ...]
  dtel [OPTIONS] [PATTERN]
  dtel sql {query|assert} [OPTIONS] RUN
  dtel mark [--trace ID] [--traceparent] NAME
  dtel submit --endpoint URL [--from-batch N] DIR
  dtel [OPTIONS] report [DIR]
  dtel [OPTIONS] stats [--follow] [FILE | -]
  dtel [OPTIONS] slice [FILE | -]
  dtel [OPTIONS] csv --fields LIST [FILE | -]
  dtel [OPTIONS] write [--format FORMAT] [FILE | -]

Commands
  -- PROGRAM [ARG ...]  Run PROGRAM with its arguments and capture OTLP.
                        Without --, a path starting with /, ./ or ../ or a
                        program name followed by arguments also runs a
                        program. Built-in commands take precedence.
  sql                   Query or assert one sealed run through SQL.
  PATTERN               Search NDJSON lines with a Go regular expression.
                        Omit the pattern to select by filters or inputs.
  mark                  Record a named boundary inside the current run.
  submit                Replay one retained run to an OTLP/HTTP collector.
  report                Print saved run reports as NDJSON.
  stats                 Print statistics for selected records as JSON.
  slice                 Print matching records as NDJSON.
  csv                   Print selected fields as CSV with a header.
  write                 Import matching records into a new run.

Options
  --preserve-otlp       Retain original protobuf bodies for later submission.
  --hooks DIR           Run trusted pre-start, after-start and after-exit files.
  --hook-timeout DURATION  Wait for each hook (default 5s).
  --report-file PATH    Copy the final report to a new file (capture/write).
  --store ROOT          Directory for new runs and searches (default /tmp).
  --debug               Print diagnostics to stderr. Use --debug=false to
                        override DTEL_DEBUG=true.
  --version             Print the build version.
  --notices             Print embedded license and notice texts.
  -h, --help            Print this help and exit.

Input selection
  --run-id ID           Select one run in the store by its full ID for
                        search, slice, stats, csv or report.
  -f, --input PATH      Run directory, NDJSON file, Zstd file or - for stdin.
                        Repeat to read multiple inputs in order. Use run
                        directories for report and one directory for submit.

Filters for search, slice, stats, csv and write
  --signal LIST         Comma-separated signals from log, span and metric.
  --service NAME        Match an exact service name.
  --trace ID            Match a 32-digit hexadecimal trace ID.
  --from TIME           Include records at or after TIME.
  --to TIME             Exclude records at or after TIME.
  --limit N             Stop after N matches across all inputs (0 = all).
  --regexp PATTERN      Match a Go regexp, even if it looks like a command,
                        flag or path. Use (?i) for case-insensitive matches.

Command options
  --traceparent         Print the marker context for a downstream request.
  --endpoint URL        Collector base URL for submit.
  --from-batch N        Start submit at batch N (first batch is 1).
  --follow              After slice or stats, read new frames until seal.
  --idle-timeout DURATION  Stop after this long without frames (default 5m,
                           0 inside a run). Use 0 to wait for the seal.
  --fields LIST         Required for csv. List top-level fields in order,
                        separated by commas. Missing, null and empty values
                        become quoted empty strings.
  --format FORMAT       For write, choose ndjson (default) or otlp-json.
                        Each OTLP input holds one request up to 4 MiB.

Arguments and defaults
  Place options before the pattern or file. Common options can go on
  either side of slice, stats, csv or write. Put --fields after csv and --format
  after write. For non-boolean values, use --name VALUE or --name=VALUE.
  DURATION is a time span such as 10m or 1h30m.
  TIME is an RFC3339 timestamp (fractional seconds allowed) or a duration ago.
  All filters apply together. Searches default to all runs in the store.
  Only write can combine --store with an input path.
  Without inputs, slice, stats and csv use the current run (DTEL_DIR),
  a configured store or stdin, in that order. Report uses the current run
  or the store and needs a final report. Explicit --store wins. Write reads stdin.
  Configuration flags map to uppercase variables such as DTEL_SIGNAL.
  --endpoint uses DTEL_SUBMIT_ENDPOINT, cleared for the command and hooks.
  Help and version are CLI-only.
  Arguments override defaults. Inputs replace the colon-separated DTEL_INPUT
  list. A pattern overrides DTEL_REGEXP.

Exit status
  A failed program keeps its exit status. Otherwise an interruption of
  dtel returns 128 plus the signal number. Other dtel errors return 2.
  A successful search returns 0 even when nothing matches.

Examples
  dtel -- ./integration.sh
  dtel --service checkout --limit 10 '(?i)timeout'
  dtel --signal metric --from 10m
  dtel -f run csv --signal span --fields service,name,duration_ns
`

type options struct {
	marker, runID                  string
	traceparent                    bool
	showVersion                    bool
	endpoint                       string
	fromBatch                      int
	preserve                       bool
	follow                         bool
	idle                           time.Duration
	hooks                          string
	hookTimeout                    time.Duration
	reportFile                     string
	command, store, fields, format string
	inputs, program                []string
	query                          telemetry.Query
	debug, help, explicitStore     bool
	diag                           *log.Logger
	configEnv                      map[string]bool // option defaults to remove from the child
}

func (o *options) debugf(format string, args ...any) {
	if o.debug {
		o.diag.Printf(format, args...)
	}
}

func parse(args []string, o *options) error {
	var signals, from, to string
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
	fs.StringVar(&o.runID, "run-id", "", "run ID within the store")
	fs.Func("input", "input path", add)
	fs.Func("f", "input path", add)
	fs.Func("store", "archive root", func(store string) error {
		if store == "" || o.store != "" {
			return errors.New("expected one nonempty store")
		}
		o.store = store
		return nil
	})
	fs.BoolVar(&o.preserve, "preserve-otlp", false, "retain original requests")
	fs.StringVar(&o.hooks, "hooks", "", "trusted hooks directory")
	fs.DurationVar(&o.hookTimeout, "hook-timeout", 5*time.Second, "hook timeout")
	fs.StringVar(&o.reportFile, "report-file", "", "new report path")
	fs.BoolVar(&o.debug, "debug", false, "diagnostics")
	fs.BoolVar(&o.showVersion, "version", false, "build version")
	fs.BoolVar(&o.help, "help", false, "show help")
	fs.BoolVar(&o.help, "h", false, "show help")
	fs.StringVar(&signals, "signal", "", "signals")
	fs.StringVar(&q.Service, "service", "", "service")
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
	if err := arguments(fs, o, args); err != nil || o.help || o.showVersion {
		return err
	}
	var invalid string
	fs.Visit(func(f *flag.Flag) {
		if !o.accepts(f.Name) {
			invalid = f.Name
		}
	})
	if invalid != "" {
		if invalid == "f" {
			return errors.New("-f cannot be used with this command")
		}
		return fmt.Errorf("--%s cannot be used with this command", invalid)
	}
	if o.runID != "" && len(o.inputs) > 0 {
		return errors.New("choose --run-id or input paths")
	}
	if o.command == "submit" && (len(o.inputs) != 1 || o.inputs[0] == "-") {
		return errors.New("submit requires one explicit run directory")
	}
	o.explicitStore = o.store != ""
	if o.command != "write" && o.explicitStore && len(o.inputs) > 0 {
		return errors.New("choose --store or input paths")
	}
	if err := o.environment(fs); err != nil {
		return err
	}
	return validate(o, signals, from, to)
}

// Never parse a wrapped program's arguments as dtel flags.
func arguments(fs *flag.FlagSet, o *options, args []string) error {
	// Only a standalone separator after the global flags starts a program.
	// Use --name=-- for a literal flag value equal to the separator.
	flags := args
	if i := slices.Index(args, "--"); i >= 0 {
		flags = args[:i]
	}
	if err := fs.Parse(flags); err != nil || o.help || o.showVersion {
		return err
	}
	n := len(flags) - fs.NArg()
	forced := n == len(flags) && n < len(args)
	if forced {
		n++
	}
	rest := args[n:]
	if forced && len(rest) == 0 {
		return errors.New("expected a program after --")
	}
	if len(rest) == 0 {
		o.command = "match"
		return nil
	}

	// Register command-only flags after global parsing. This also gives
	// the wrapper a complete list of defaults to remove from its children.
	fs.BoolVar(&o.traceparent, "traceparent", false, "print trace context")
	fs.StringVar(&o.endpoint, "endpoint", "", "collector base URL")
	fs.IntVar(&o.fromBatch, "from-batch", 1, "first batch to submit")
	fs.BoolVar(&o.follow, "follow", false, "follow a live run")
	idle := 5 * time.Minute
	if os.Getenv("DTEL_DIR") != "" {
		idle = 0
	}
	fs.DurationVar(&o.idle, "idle-timeout", idle, "maximum idle time")
	fs.StringVar(&o.format, "format", "ndjson", "input format")
	fs.StringVar(&o.fields, "fields", "", "CSV fields")

	if !forced {
		switch rest[0] {
		case "compact":
			return errors.New("compact was renamed, use dtel stats (or --regexp compact to search)")
		case "mark", "submit", "stats", "report", "slice", "csv", "write":
			o.command = rest[0]
			return commandArgs(fs, o, rest[1:])
		}
		if len(rest) == 1 && !programPath(rest[0]) {
			o.command = "match"
			return fs.Set("regexp", rest[0])
		}
	}
	o.program = rest
	o.configEnv = make(map[string]bool)
	fs.VisitAll(func(f *flag.Flag) {
		if key := envName(f.Name); key != "" {
			o.configEnv[key] = true
		}
	})
	return nil
}

func commandArgs(fs *flag.FlagSet, o *options, args []string) error {
	if err := fs.Parse(args); err != nil || o.help || o.showVersion {
		return err
	}
	if o.command == "mark" {
		if fs.NArg() != 1 || fs.Arg(0) == "" {
			return errors.New("mark requires exactly one name")
		}
		o.marker = fs.Arg(0)
		return nil
	}
	if fs.NArg() > 1 && strings.HasPrefix(fs.Arg(1), "-") && fs.Arg(1) != "-" {
		return fmt.Errorf("put options such as %s before the input path", fs.Arg(1))
	}
	if fs.NArg() > 1 || (fs.NArg() > 0 && len(o.inputs) > 0) {
		return errors.New("use repeated -f to select multiple inputs")
	}
	if fs.NArg() == 1 {
		return fs.Set("input", fs.Arg(0))
	}
	return nil
}

func validate(o *options, signals, from, to string) error {
	if len(o.program) > 0 {
		if o.hookTimeout <= 0 {
			return errors.New("expected positive --hook-timeout")
		}
		if o.hooks != "" {
			var err error
			o.hooks, err = filepath.Abs(o.hooks)
			if err != nil {
				return fmt.Errorf("resolve --hooks: %w", err)
			}
			if info, err := os.Stat(o.hooks); err != nil || !info.IsDir() {
				return fmt.Errorf("invalid hooks directory %s", o.hooks)
			}
		}
		return nil
	}
	if o.runID != "" {
		if !validRunID(o.runID) {
			return errors.New("expected a 32-digit hexadecimal run ID")
		}
		o.inputs = []string{filepath.Join(cmp.Or(o.store, defaultStore), strings.ToLower(o.runID))}
	}
	q := &o.query
	if o.command == "match" && q.Match == nil && signals == "" && q.Service == "" && q.TraceID == "" && from == "" && to == "" && q.Limit == 0 && len(o.inputs) == 0 {
		return errors.New(strings.TrimSpace(usage))
	}
	if o.command == "write" && o.format != "ndjson" && o.format != "otlp-json" {
		return errors.New("expected --format ndjson or otlp-json")
	}
	if o.command == "submit" && o.fromBatch < 1 {
		return errors.New("expected a positive --from-batch")
	}
	if o.command == "csv" {
		if o.fields == "" {
			return errors.New("csv requires --fields")
		}
		for field := range strings.SplitSeq(o.fields, ",") {
			if field == "" || strings.TrimSpace(field) != field {
				return errors.New("--fields requires nonempty names without surrounding whitespace")
			}
		}
	}
	if signals != "" {
		q.Signals = strings.Split(signals, ",")
	}
	q.TraceID = strings.ToLower(q.TraceID)
	now := time.Now()
	var err error
	if q.From, err = bound(from, now); err != nil {
		return err
	}
	if q.To, err = bound(to, now); err != nil {
		return err
	}
	return q.Validate()
}

func programPath(name string) bool {
	return strings.HasPrefix(name, "/") || strings.HasPrefix(name, "./") || strings.HasPrefix(name, "../")
}

func bound(s string, now time.Time) (*int64, error) {
	if s == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		d, parseErr := time.ParseDuration(s)
		if parseErr != nil || d < 0 {
			return nil, fmt.Errorf("expected RFC3339 time or nonnegative duration, got %q", s)
		}
		t = now.Add(-d)
	}
	ns := t.UnixNano()
	if !time.Unix(0, ns).Equal(t) {
		return nil, fmt.Errorf("timestamp outside Unix nanosecond range: %s", s)
	}
	return &ns, nil
}

// Keep flag validation and environment defaults on the same command rules.
func (o *options) accepts(name string) bool {
	switch name {
	case "debug", "help", "h", "version":
		return true
	case "preserve-otlp", "hooks", "hook-timeout":
		return o.command == ""
	case "report-file":
		return o.command == "" || o.command == "write"
	case "store":
		return o.command != "mark" && o.command != "submit"
	case "input", "f":
		return o.command != "" && o.command != "mark"
	case "run-id":
		return o.command == "match" || o.command == "report" || o.command == "slice" || o.command == "csv" || o.command == "stats"
	case "endpoint", "from-batch":
		return o.command == "submit"
	case "format":
		return o.command == "write"
	case "fields":
		return o.command == "csv"
	case "follow", "idle-timeout":
		return o.command == "slice" || o.command == "stats"
	case "traceparent":
		return o.command == "mark"
	}
	if o.command == "mark" {
		return name == "trace"
	}
	return o.command != "" && o.command != "report" && o.command != "submit"
}

func envName(name string) string {
	switch name {
	case "f", "h", "help", "version":
		return ""
	case "endpoint":
		return "DTEL_SUBMIT_ENDPOINT"
	}
	return "DTEL_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
}

// Apply defaults after parsing both flag positions. Explicit false, zero,
// empty strings and positional inputs must win even over malformed defaults.
func (o *options) environment(fs *flag.FlagSet) error {
	explicit := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })

	var err error
	fs.VisitAll(func(f *flag.Flag) {
		name := f.Name
		key := envName(name)
		if err != nil || explicit[name] || key == "" {
			return
		}
		if !o.accepts(name) {
			return
		}
		if name == "run-id" && (len(o.inputs) > 0 || o.explicitStore) {
			return
		}
		v := os.Getenv(key)
		if v == "" {
			return
		}
		if name == "input" {
			if o.runID != "" || len(o.inputs) > 0 || (o.explicitStore && o.command != "write") {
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
