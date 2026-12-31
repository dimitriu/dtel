package sqlcli

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Command names (the first positional argument).
const (
	cmdQuery  = "query"
	cmdAssert = "assert"
)

// errHelp is returned by parseArgs when a --help/-h token appears in
// FLAG position - at the top level (before the command) or inside the
// flag list of query/assert. run maps it to the usage text on STDOUT
// and exit 0 (card 37, review ISSUE 17: the CLI had no --help; usage
// printed only on error). A --help/-h token consumed as another
// flag's VALUE (e.g. `--text --help`) is never intercepted: takeValue
// reads it verbatim, so flag-like values keep working.
var errHelp = errors.New("help requested")

// options is the parsed command line. Parsing is kept separate from
// all I/O (doc/15 sketch 1: "Keep parsing, capture checks, query
// iteration and JSON encoding separate"): parseArgs touches no files
// and reads no stdin; readSQL resolves the SQL text afterwards.
type options struct {
	command string
	// SQL source: exactly one of -f FILE (sqlFile; "-" means stdin)
	// or -e SQL (sqlText).
	sqlFile  string
	sqlText  string
	haveFile bool
	haveText bool
	// sql is the resolved SELECT text, set by readSQL.
	sql string
	// runDir is the single RUN directory operand. It is always
	// explicit: no store discovery, no inherited DTEL_* filters.
	runDir string
	// bindArgs holds the typed placeholder arguments in the order
	// the flags appeared on the command line, across flag types
	// (doc/15: "Repeat --text, --int, --double, --bool in placeholder
	// order... Preserve the order across flag types"). Values are
	// string, int64, float64, bool or nil (--null).
	bindArgs []any
	// timeout is the optional --timeout deadline; timeoutSet
	// distinguishes "not given" from a parsed value.
	timeout    time.Duration
	timeoutSet bool
	// Assert-only fields.
	expect  string   // "empty" or "nonempty"
	require []string // table names logs|spans|metrics, deduplicated, in flag order
	show    int      // --show N; -1 when not given
	showSet bool
}

// Strict value patterns for the typed placeholder flags. The
// command line carries no type information, so values are parsed
// strictly (doc/15: "Parse signed decimal int64, finite float64 and
// true/false strictly"): no hex floats, no underscores, no NaN/Inf
// spellings, no leading/trailing space.
var (
	intFlagRe    = regexp.MustCompile(`^[+-]?[0-9]+$`)
	doubleFlagRe = regexp.MustCompile(`^[+-]?([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][+-]?[0-9]+)?$`)
	showFlagRe   = regexp.MustCompile(`^[0-9]+$`)
)

// usageText is printed to stderr on usage errors (exit 2).
const usageText = `usage:
  dtel-sql query  (-f FILE | -e SQL) [options] RUN
  dtel-sql assert (--empty | --nonempty) --require logs|spans|metrics [--require ...] (-f FILE | -e SQL) [options] RUN

options (all flags go before the single RUN directory operand):
  -f FILE        read the one SELECT from FILE; -f - reads it from stdin
  -e SQL         give the one SELECT text directly
  --text V       bind the next ? placeholder as a string
  --int V        bind the next ? placeholder as a signed decimal int64 (also for LIMIT ?)
  --double V     bind the next ? placeholder as a finite decimal float64
  --bool V       bind the next ? placeholder as true or false
  --null         bind the next ? placeholder as SQL NULL
  --timeout D    deadline across validation and execution, e.g. 30s
  --empty        assert only: expect zero output rows
  --nonempty     assert only: expect at least one output row
  --require T    assert only: require T (logs, spans or metrics) to have data; repeatable
  --show N       assert only: on a failed --empty check, show at most N violation rows on stderr
  --help, -h     print this usage to stdout and exit 0 (in flag position only;
                 a value like --text --help is bound verbatim, never intercepted)
`

// parseArgs parses the command line into options. Usage errors are
// returned as plain errors; the caller maps them to exit 2 and
// prints usageText. Error messages name flags but never echo flag
// VALUES (doc/15: "Do not echo argument values in usage errors" -
// placeholder bindings can carry sensitive payloads).
func parseArgs(argv []string) (*options, error) {
	if len(argv) == 0 {
		return nil, fmt.Errorf("missing command: expected %q or %q", cmdQuery, cmdAssert)
	}
	// Top-level help: `dtel-sql --help` / `dtel-sql -h` print usage to
	// stdout and exit 0 (run maps errHelp). The name check goes through
	// splitFlag so `--help=value` spellings behave the same.
	if n, _, _ := splitFlag(argv[0]); n == "help" || n == "h" {
		return nil, errHelp
	}
	o := &options{command: argv[0], show: -1}
	switch o.command {
	case cmdQuery, cmdAssert:
	default:
		return nil, fmt.Errorf("unknown command %q: expected %q or %q", argv[0], cmdQuery, cmdAssert)
	}

	rest := argv[1:]
	var positional []string
	seenPositional := false
	for i := 0; i < len(rest); {
		a := rest[i]
		if a == "--" {
			// Terminator: everything after it is positional, so a
			// RUN directory whose name starts with '-' stays
			// expressible.
			positional = append(positional, rest[i+1:]...)
			break
		}
		if len(a) == 0 || a[0] != '-' || a == "-" {
			positional = append(positional, a)
			seenPositional = true
			i++
			continue
		}
		if seenPositional {
			name, _, _ := splitFlag(a)
			return nil, fmt.Errorf("flag --%s appears after the RUN directory operand: put all flags before the operand", name)
		}
		name, value, hasValue := splitFlag(a)
		// Help in flag position: `dtel-sql query --help`,
		// `dtel-sql assert -h`. This check sits AFTER takeValue's
		// verbatim consumption for the previous flag, so a value like
		// `--text --help` or `--text=--help` is bound as data and never
		// reaches here. A flag-like token after the RUN operand keeps
		// the ordinary placement error above.
		if name == "help" || name == "h" {
			return nil, errHelp
		}
		next := i + 1
		// takeValue consumes the flag's value, either from
		// --flag=value or from the next argument (verbatim, so
		// negative numbers like --int -5 work).
		takeValue := func() (string, error) {
			if hasValue {
				return value, nil
			}
			if next >= len(rest) {
				return "", fmt.Errorf("flag --%s requires a value", name)
			}
			v := rest[next]
			next++
			return v, nil
		}
		switch name {
		case "f", "e":
			v, err := takeValue()
			if err != nil {
				return nil, err
			}
			if name == "f" {
				if o.haveFile {
					return nil, fmt.Errorf("flag -f given more than once")
				}
				o.haveFile, o.sqlFile = true, v
			} else {
				if o.haveText {
					return nil, fmt.Errorf("flag -e given more than once")
				}
				o.haveText, o.sqlText = true, v
			}
		case "text", "int", "double", "bool":
			v, err := takeValue()
			if err != nil {
				return nil, err
			}
			arg, err := parseTypedFlag(name, v)
			if err != nil {
				return nil, err
			}
			o.bindArgs = append(o.bindArgs, arg)
		case "null":
			if hasValue && value != "true" {
				return nil, fmt.Errorf("flag --null takes no value")
			}
			o.bindArgs = append(o.bindArgs, nil)
		case "timeout":
			v, err := takeValue()
			if err != nil {
				return nil, err
			}
			if o.timeoutSet {
				return nil, fmt.Errorf("flag --timeout given more than once")
			}
			d, err := time.ParseDuration(v)
			if err != nil || d <= 0 {
				return nil, fmt.Errorf("invalid --timeout value: expected a positive duration such as 30s or 5m")
			}
			o.timeout, o.timeoutSet = d, true
		case "empty", "nonempty":
			if o.command != cmdAssert {
				return nil, fmt.Errorf("flag --%s is only valid for the assert command", name)
			}
			if hasValue {
				return nil, fmt.Errorf("flag --%s takes no value", name)
			}
			if o.expect != "" && o.expect != name {
				return nil, fmt.Errorf("flags --empty and --nonempty are mutually exclusive")
			}
			o.expect = name
		case "require":
			if o.command != cmdAssert {
				return nil, fmt.Errorf("flag --require is only valid for the assert command")
			}
			v, err := takeValue()
			if err != nil {
				return nil, err
			}
			if v != "logs" && v != "spans" && v != "metrics" {
				return nil, fmt.Errorf("invalid --require value: expected logs, spans or metrics")
			}
			dup := false
			for _, r := range o.require {
				if r == v {
					dup = true
				}
			}
			if !dup {
				o.require = append(o.require, v)
			}
		case "show":
			if o.command != cmdAssert {
				return nil, fmt.Errorf("flag --show is only valid for the assert command")
			}
			v, err := takeValue()
			if err != nil {
				return nil, err
			}
			if o.showSet {
				return nil, fmt.Errorf("flag --show given more than once")
			}
			if !showFlagRe.MatchString(v) {
				return nil, fmt.Errorf("invalid --show value: expected a non-negative integer")
			}
			n, err := strconv.Atoi(v)
			if err != nil {
				return nil, fmt.Errorf("invalid --show value: expected a non-negative integer")
			}
			o.show, o.showSet = n, true
		default:
			return nil, fmt.Errorf("unknown flag --%s", name)
		}
		i = next
	}

	if len(positional) != 1 {
		return nil, fmt.Errorf("expected exactly one RUN directory operand, got %d", len(positional))
	}
	if positional[0] == "" {
		return nil, fmt.Errorf("the RUN directory operand must not be empty")
	}
	o.runDir = positional[0]
	if o.haveFile && o.haveText {
		return nil, fmt.Errorf("flags -f and -e are mutually exclusive: give exactly one SQL source")
	}
	if !o.haveFile && !o.haveText {
		return nil, fmt.Errorf("missing SQL source: give -f FILE (or -f - for stdin) or -e SQL")
	}
	if o.command == cmdAssert {
		if o.expect == "" {
			return nil, fmt.Errorf("assert requires exactly one of --empty or --nonempty")
		}
		if len(o.require) == 0 {
			return nil, fmt.Errorf("assert requires at least one --require logs|spans|metrics")
		}
	}
	return o, nil
}

// splitFlag splits one command-line token into flag name and
// optional =value. One or two leading dashes are accepted.
func splitFlag(a string) (name, value string, hasValue bool) {
	s := strings.TrimLeft(a, "-")
	if idx := strings.IndexByte(s, '='); idx >= 0 {
		return s[:idx], s[idx+1:], true
	}
	return s, "", false
}

// parseTypedFlag parses one typed placeholder flag value strictly.
// The returned error never contains the value itself.
func parseTypedFlag(name, v string) (any, error) {
	switch name {
	case "text":
		return v, nil
	case "int":
		if !intFlagRe.MatchString(v) {
			return nil, fmt.Errorf("invalid --int value: expected a signed decimal int64")
		}
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid --int value: signed decimal int64 out of range")
		}
		return n, nil
	case "double":
		if !doubleFlagRe.MatchString(v) {
			return nil, fmt.Errorf("invalid --double value: expected a finite decimal float64")
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("invalid --double value: expected a finite decimal float64")
		}
		return f, nil
	case "bool":
		if v != "true" && v != "false" {
			return nil, fmt.Errorf("invalid --bool value: expected true or false")
		}
		return v == "true", nil
	}
	return nil, fmt.Errorf("internal error: unknown typed flag %q", name)
}
