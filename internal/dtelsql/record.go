package dtelsql

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
)

// This file holds the table machinery shared by all signal tables
// (logs, spans, metrics): the column and table definitions, the lazy
// record interface, and the per-field readers every record's compute
// method is built from. The per-table definitions live in logs.go,
// spans.go and metrics.go.

// columnDef describes one column of a table: its name, SQL type name
// and nullability per the format contract (doc/02-saved-format.md
// sec c). The Go scan type exposed through driver.RowsColumnTypeScanType
// is derived from dbType (card 9, decision D27).
//
// Nullability describes the format contract: dtel always writes the
// non-nullable fields. The read side is lenient for hand-written rows
// (doc/02 sec d.2): an absent field yields NULL even in a formally
// non-nullable column, while a wrong-typed field fails the query
// (decision D26).
type columnDef struct {
	name     string
	dbType   string // TEXT, BIGINT, INT, DOUBLE or BOOL
	nullable bool
}

// Scan type anchors for Rows.ColumnTypeScanType.
var (
	scanTypeString  = reflect.TypeOf("")
	scanTypeInt64   = reflect.TypeOf(int64(0))
	scanTypeFloat64 = reflect.TypeOf(float64(0))
	scanTypeBool    = reflect.TypeOf(true)
	scanTypeAny     = reflect.TypeOf((*any)(nil)).Elem()
)

// scanType derives the Go scan type of the column from its SQL type
// name: TEXT -> string, BIGINT/INT -> int64, DOUBLE -> float64,
// BOOL -> bool. database/sql uses it to convert Scan destinations
// predictably (doc/01-driver-contract.md sec 1.3). INT and BIGINT are
// scan-type-identical (int64); sev_num is declared INT per the card 19
// brief and doc/02 sec c, the other integer columns BIGINT (D27).
// Card 32: an empty dbType (a constant projection whose type is
// unknown at Prepare - a ? placeholder or NULL) scans as any.
func (c columnDef) scanType() reflect.Type {
	switch c.dbType {
	case "BIGINT", "INT":
		return scanTypeInt64
	case "DOUBLE":
		return scanTypeFloat64
	case "BOOL":
		return scanTypeBool
	case "":
		return scanTypeAny
	default:
		return scanTypeString
	}
}

// tableDef describes one SQL table exposed over a dtel signal.
type tableDef struct {
	signal  string      // dtel signal name ("log", "span", "metric")
	columns []columnDef // full column list, fixed order
	// newRecord builds the lazy column accessor for one decoded row.
	// order is the 1-based per-signal append sequence (row_order).
	newRecord func(runID string, order int64, row Row) record
}

// tables lists the exposed tables: logs, spans (card 9) and metrics
// (card 10, GOAL.md decision 1). runs and markers remain deferred.
var tables = map[string]tableDef{
	"logs":    logsTable,
	"spans":   spansTable,
	"metrics": metricsTable,
}

// columnNames returns the plain column name list in fixed order.
func (t tableDef) columnNames() []string {
	names := make([]string, len(t.columns))
	for i, c := range t.columns {
		names[i] = c.name
	}
	return names
}

// lookupColumn returns the definition of one column by canonical name.
func (t tableDef) lookupColumn(name string) (columnDef, bool) {
	for _, c := range t.columns {
		if c.name == name {
			return c, true
		}
	}
	return columnDef{}, false
}

// record is one decoded row of a table with lazy per-column value
// access. Values are computed only for the columns a query actually
// references (WHERE, ORDER BY, SELECT list), so rows filtered out by
// WHERE are never materialized (doc/00-synthesis.md sec 2.4).
type record interface {
	// column returns the driver.Value of one column. name must be a
	// column of the table (validated at plan time).
	column(name string) (driver.Value, error)
	// lineNo is the 1-based line number within the signal file, for
	// error messages.
	lineNo() int
	// attrLookup evaluates one compiled attribute lookup against this
	// row (card 30), reading the original decoded attr/res map
	// directly - never record.column("attr"), which would re-marshal
	// JSON - and caching the converted value per row under the
	// lookup's interned identity (attr.go attrLookupCached).
	attrLookup(l *lookup) (driver.Value, error)
}

// cachedColumn returns the value of one column, computing it on first
// access and caching it per row, so repeated references to the same
// column (SELECT list plus WHERE plus ORDER BY) compute once.
func cachedColumn(cache *map[string]driver.Value, name string, compute func(string) (driver.Value, error)) (driver.Value, error) {
	if *cache != nil {
		if v, ok := (*cache)[name]; ok {
			return v, nil
		}
	}
	v, err := compute(name)
	if err != nil {
		return nil, err
	}
	if *cache == nil {
		*cache = map[string]driver.Value{}
	}
	(*cache)[name] = v
	return v, nil
}

// aliasField is the shared lookup for a field that has a legacy
// alias - service/svc for the service column, signal/sig for the
// envelope (card 23, finding 7; dtel telemetry/scan.go:63-70). The
// canonical key wins whenever it is present: an explicitly null
// canonical key yields NULL (or an envelope error) with NO fallback,
// and both spellings present with conflicting values resolve to the
// canonical one. The alias is consulted only when the canonical key
// is absent, matching dtel's own resolution for filtering.
func aliasField(value map[string]any, canonical, alias string) (any, bool) {
	if raw, ok := value[canonical]; ok {
		return raw, true
	}
	raw, ok := value[alias]
	return raw, ok
}

// optionalStringField reads an optional string field: absent or JSON
// null yields NULL, a string yields the string, anything else is a
// malformed row and fails the query (GOAL.md decision 4). Fields the
// format marks as required (span trace_id, metric name, ...) read
// through the same helper: dtel write validates only
// v/signal/res/attr/ts, so a hand-written row may omit them and the
// lenient read yields NULL instead of failing (doc/02 sec d.2,
// decision D26).
func optionalStringField(value map[string]any, field, column string) (driver.Value, error) {
	raw, ok := value[field]
	return stringFieldValue(raw, ok, column)
}

// optionalServiceField reads the service column, resolving the
// legacy "svc" alias with canonical-key precedence through the
// shared aliasField lookup (card 23, finding 7): "svc" is consulted
// only when "service" is absent, an explicitly null "service" yields
// NULL with no fallback, and conflicting spellings resolve to
// "service" - the same precedence dtel applies when filtering.
func optionalServiceField(value map[string]any, column string) (driver.Value, error) {
	raw, ok := aliasField(value, "service", "svc")
	return stringFieldValue(raw, ok, column)
}

// stringFieldValue is the shared lenient string read behind
// optionalStringField and optionalServiceField: absent or JSON null
// yields NULL, a string yields the string, anything else fails the
// query naming the column (GOAL.md decision 4).
func stringFieldValue(raw any, ok bool, column string) (driver.Value, error) {
	if !ok || raw == nil {
		return nil, nil
	}
	s, ok := raw.(string)
	if !ok {
		return nil, fmt.Errorf("column %s: expected a string, got %s", column, jsonType(raw))
	}
	return s, nil
}

// requiredDecimalField reads a mandatory decimal-string field parsing
// as signed int64 (ts): a missing, wrong-typed or unparseable value
// fails the query.
func requiredDecimalField(value map[string]any, field, column string) (driver.Value, error) {
	raw, ok := value[field]
	if !ok {
		return nil, fmt.Errorf("column %s: field %q is missing", column, field)
	}
	return parseDecimalField(raw, field, column)
}

// optionalDecimalField reads an optional decimal-string field parsing
// as signed int64 (start_ts, duration_ns): absent or JSON null yields
// NULL.
func optionalDecimalField(value map[string]any, field, column string) (driver.Value, error) {
	raw, ok := value[field]
	if !ok || raw == nil {
		return nil, nil
	}
	return parseDecimalField(raw, field, column)
}

// parseDecimalField parses one decimal-string field with
// strconv.ParseInt, never float64 (doc/02 sec c: timestamps keep every
// digit). An out-of-range decimal string fails the query, matching
// GOAL.md decision 4.
func parseDecimalField(raw any, field, column string) (driver.Value, error) {
	s, ok := raw.(string)
	if !ok {
		return nil, fmt.Errorf("column %s: field %q is %s, expected a decimal string", column, field, jsonType(raw))
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("column %s: parsing %q: %w", column, s, err)
	}
	return n, nil
}

// jsonField reads a JSON field and re-marshals it to its raw JSON text
// with json.Number preserved (doc/00 sec 2.5). shape is "object",
// "array" or "" (any JSON value, e.g. a log body); a present value of
// the wrong shape fails the query. Absent or JSON null yields NULL.
func jsonField(value map[string]any, field, column, shape string) (driver.Value, error) {
	raw, ok := value[field]
	if !ok || raw == nil {
		return nil, nil
	}
	switch shape {
	case "object":
		if _, ok := raw.(map[string]any); !ok {
			return nil, fmt.Errorf("column %s: expected a JSON object, got %s", column, jsonType(raw))
		}
	case "array":
		if _, ok := raw.([]any); !ok {
			return nil, fmt.Errorf("column %s: expected a JSON array, got %s", column, jsonType(raw))
		}
	}
	return marshalJSON(raw)
}

// optionalBoolField reads an optional JSON boolean field (metric
// monotonic): absent or JSON null yields NULL, a wrong-typed value
// fails the query.
func optionalBoolField(value map[string]any, field, column string) (driver.Value, error) {
	raw, ok := value[field]
	if !ok || raw == nil {
		return nil, nil
	}
	b, ok := raw.(bool)
	if !ok {
		return nil, fmt.Errorf("column %s: expected a boolean, got %s", column, jsonType(raw))
	}
	return b, nil
}

// optionalIntField reads an optional JSON number field as int64
// (metric flags): absent or JSON null yields NULL; a non-integer or
// out-of-range number fails the query.
func optionalIntField(value map[string]any, field, column string) (driver.Value, error) {
	raw, ok := value[field]
	if !ok || raw == nil {
		return nil, nil
	}
	n, ok := raw.(json.Number)
	if !ok {
		return nil, fmt.Errorf("column %s: expected a number, got %s", column, jsonType(raw))
	}
	v, err := n.Int64()
	if err != nil {
		return nil, fmt.Errorf("column %s: parsing %q as an integer: %w", column, n, err)
	}
	return v, nil
}

// marshalJSON re-marshals one decoded JSON value back to its raw JSON
// text with json.Number values preserved (UseNumber end to end,
// doc/00 sec 2.5). HTML escaping is disabled so the text stays
// byte-faithful to the source, matching cmd/dtelcat; object keys are
// sorted by encoding/json, so the output is deterministic.
func marshalJSON(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", fmt.Errorf("re-marshaling JSON: %w", err)
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
}
