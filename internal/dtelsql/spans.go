package dtelsql

import (
	"database/sql/driver"
	"fmt"
)

// spansTable is the table spans definition (card 9, M5): the column
// subset of doc/00-synthesis.md sec 2.2 over the span signal, extended
// by card 19 (GOAL.md decision 7, overriding D31 for these columns)
// with status_message (the message half of the OTel Status tuple) and
// scope (InstrumentationScope name), appended at the END so the
// existing column order stays stable. start_ts_ns, duration_ns and
// parent_id are nullable; the decimal strings parse with
// strconv.ParseInt (doc/02 sec c).
var spansTable = tableDef{
	signal: "span",
	columns: []columnDef{
		{name: "run_id", dbType: "TEXT"},
		{name: "row_order", dbType: "BIGINT"},
		{name: "ts_ns", dbType: "BIGINT"}, // span end time
		{name: "start_ts_ns", dbType: "BIGINT", nullable: true},
		{name: "duration_ns", dbType: "BIGINT", nullable: true},
		{name: "trace_id", dbType: "TEXT"},
		{name: "span_id", dbType: "TEXT"},
		{name: "parent_id", dbType: "TEXT", nullable: true},
		{name: "name", dbType: "TEXT"},
		{name: "kind", dbType: "TEXT"},
		{name: "status", dbType: "TEXT"},
		{name: "service", dbType: "TEXT", nullable: true},
		{name: "res", dbType: "TEXT"},
		{name: "attr", dbType: "TEXT"},
		{name: "status_message", dbType: "TEXT", nullable: true},
		{name: "scope", dbType: "TEXT", nullable: true},
	},
	newRecord: func(runID string, order int64, row Row) record {
		return &spanRecord{runID: runID, order: order, line: row.Line, value: row.Value}
	},
}

// spanRecord is the record implementation for table spans.
type spanRecord struct {
	runID string
	order int64
	line  int
	value map[string]any
	cache map[string]driver.Value
	// lcache caches attribute-lookup results per row under the
	// lookup's interned identity (card 30, attr.go attrLookupCached).
	lcache map[*lookup]driver.Value
}

func (r *spanRecord) lineNo() int { return r.line }

// attrLookup implements record; see logRecord.attrLookup (card 30).
func (r *spanRecord) attrLookup(l *lookup) (driver.Value, error) {
	return attrLookupCached(&r.lcache, r.value, l)
}

// column implements record; see logRecord.column for the value
// discipline (strings, not []byte).
func (r *spanRecord) column(name string) (driver.Value, error) {
	return cachedColumn(&r.cache, name, r.compute)
}

func (r *spanRecord) compute(name string) (driver.Value, error) {
	switch name {
	case "run_id":
		return r.runID, nil
	case "row_order":
		return r.order, nil
	case "ts_ns":
		// ts is the span END time, a decimal string of signed int64
		// nanoseconds (doc/02 sec a).
		return requiredDecimalField(r.value, "ts", "ts_ns")
	case "start_ts_ns":
		return optionalDecimalField(r.value, "start_ts", "start_ts_ns")
	case "duration_ns":
		return optionalDecimalField(r.value, "duration_ns", "duration_ns")
	case "service":
		// The legacy "svc" alias resolves with canonical-key
		// precedence through the shared lookup (card 23, finding 7).
		return optionalServiceField(r.value, name)
	case "trace_id", "span_id", "parent_id", "name", "kind", "status",
		"status_message", "scope":
		return optionalStringField(r.value, name, name)
	case "res", "attr":
		return jsonField(r.value, name, name, "object")
	default:
		return nil, fmt.Errorf("unknown column %q for table spans", name)
	}
}
