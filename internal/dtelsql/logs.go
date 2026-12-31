package dtelsql

import (
	"database/sql/driver"
	"fmt"
)

// logsTable is the table logs definition: the column subset of
// doc/00-synthesis.md sec 2.2 (subset of doc/02-saved-format.md sec c
// "Table logs") over the log signal, extended by card 19 (GOAL.md
// decision 7) with the OTel fields dtel captures that the PoC had
// dropped: sev_num (SeverityNumber), name (EventName) and scope
// (InstrumentationScope name). The new columns are appended at the END
// so the existing column order stays stable. The shared table machinery
// lives in record.go.
var logsTable = tableDef{
	signal: "log",
	columns: []columnDef{
		{name: "run_id", dbType: "TEXT"},
		{name: "row_order", dbType: "BIGINT"},
		{name: "ts_ns", dbType: "BIGINT"},
		{name: "service", dbType: "TEXT", nullable: true},
		{name: "sev", dbType: "TEXT", nullable: true},
		{name: "trace_id", dbType: "TEXT", nullable: true},
		{name: "span_id", dbType: "TEXT", nullable: true},
		{name: "body", dbType: "TEXT", nullable: true},
		{name: "res", dbType: "TEXT"},
		{name: "attr", dbType: "TEXT"},
		{name: "sev_num", dbType: "INT", nullable: true},
		{name: "name", dbType: "TEXT", nullable: true},
		{name: "scope", dbType: "TEXT", nullable: true},
	},
	newRecord: func(runID string, order int64, row Row) record {
		return &logRecord{runID: runID, order: order, line: row.Line, value: row.Value}
	},
}

// logRecord is the record implementation for table logs.
type logRecord struct {
	runID string
	order int64
	line  int
	value map[string]any
	cache map[string]driver.Value
	// lcache caches attribute-lookup results per row under the
	// lookup's interned identity (card 30, attr.go attrLookupCached).
	lcache map[*lookup]driver.Value
}

func (r *logRecord) lineNo() int { return r.line }

// attrLookup implements record: attribute access reads the original
// decoded map directly, with json.Number preserved end to end (card 30).
func (r *logRecord) attrLookup(l *lookup) (driver.Value, error) {
	return attrLookupCached(&r.lcache, r.value, l)
}

// column implements record. TEXT columns are emitted as string (not
// []byte), so no per-row cloning is needed: strings are immutable and
// the dest slice reuse gotcha cannot alias them
// (doc/01-driver-contract.md sec 6 gotcha 1).
func (r *logRecord) column(name string) (driver.Value, error) {
	return cachedColumn(&r.cache, name, r.compute)
}

func (r *logRecord) compute(name string) (driver.Value, error) {
	switch name {
	case "run_id":
		return r.runID, nil
	case "row_order":
		return r.order, nil
	case "ts_ns":
		// ts is a decimal string of signed int64 nanoseconds; parse
		// with strconv.ParseInt, never float64 (doc/02 sec c).
		return requiredDecimalField(r.value, "ts", "ts_ns")
	case "service":
		// The legacy "svc" alias resolves with canonical-key
		// precedence through the shared lookup (card 23, finding 7).
		return optionalServiceField(r.value, name)
	case "sev", "trace_id", "span_id", "name", "scope":
		return optionalStringField(r.value, name, name)
	case "sev_num":
		// sev_num is the OTel SeverityNumber as a JSON number, omitted
		// by dtel when 0 (doc/10 sec 2.1); absent reads as NULL.
		return optionalIntField(r.value, "sev_num", "sev_num")
	case "body":
		// body is any JSON value; the column holds its raw JSON
		// re-marshaled with json.Number preserved (doc/00 sec 2.5).
		return jsonField(r.value, "body", "body", "")
	case "res", "attr":
		return jsonField(r.value, name, name, "object")
	default:
		return nil, fmt.Errorf("unknown column %q for table logs", name)
	}
}
