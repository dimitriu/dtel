package dtelsql

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"strconv"
)

// metricsTable is the table metrics definition (card 10, M6, GOAL.md
// decision 1): the doc/02-saved-format.md sec c "Table metrics"
// mapping adapted to the PoC envelope style, over the metric signal.
// val is typed into three nullable columns - val_int BIGINT,
// val_double DOUBLE, val_text TEXT - exactly one set per gauge/sum
// point; distribution points leave all three NULL and carry the raw
// protojson object in the matching TEXT column (decision D32). Card 19
// (GOAL.md decision 7, overriding D31 for this column) appends scope
// (InstrumentationScope name) at the END so the existing column order
// stays stable.
var metricsTable = tableDef{
	signal: "metric",
	columns: []columnDef{
		{name: "run_id", dbType: "TEXT"},
		{name: "row_order", dbType: "BIGINT"},
		{name: "ts_ns", dbType: "BIGINT"},
		{name: "start_ts_ns", dbType: "BIGINT", nullable: true},
		{name: "name", dbType: "TEXT"},
		{name: "kind", dbType: "TEXT"},
		{name: "unit", dbType: "TEXT"},
		{name: "temporality", dbType: "TEXT", nullable: true},
		{name: "monotonic", dbType: "BOOL", nullable: true},
		{name: "flags", dbType: "BIGINT", nullable: true},
		{name: "val_int", dbType: "BIGINT", nullable: true},
		{name: "val_double", dbType: "DOUBLE", nullable: true},
		{name: "val_text", dbType: "TEXT", nullable: true},
		{name: "exemplars", dbType: "TEXT", nullable: true},
		{name: "histogram", dbType: "TEXT", nullable: true},
		{name: "exponential_histogram", dbType: "TEXT", nullable: true},
		{name: "summary", dbType: "TEXT", nullable: true},
		{name: "service", dbType: "TEXT", nullable: true},
		{name: "res", dbType: "TEXT"},
		{name: "attr", dbType: "TEXT"},
		{name: "scope", dbType: "TEXT", nullable: true},
	},
	newRecord: func(runID string, order int64, row Row) record {
		return &metricRecord{runID: runID, order: order, line: row.Line, value: row.Value}
	},
}

// metricRecord is the record implementation for table metrics.
type metricRecord struct {
	runID string
	order int64
	line  int
	value map[string]any
	cache map[string]driver.Value
	// lcache caches attribute-lookup results per row under the
	// lookup's interned identity (card 30, attr.go attrLookupCached).
	lcache map[*lookup]driver.Value

	// Val typing (decision D32) is computed once per row, lazily,
	// because the three val_* columns are interdependent.
	valOnce   bool
	valInt    driver.Value
	valDouble driver.Value
	valText   driver.Value
	valErr    error
}

func (r *metricRecord) lineNo() int { return r.line }

// attrLookup implements record; see logRecord.attrLookup (card 30).
func (r *metricRecord) attrLookup(l *lookup) (driver.Value, error) {
	return attrLookupCached(&r.lcache, r.value, l)
}

// column implements record; see logRecord.column for the value
// discipline (strings, not []byte).
func (r *metricRecord) column(name string) (driver.Value, error) {
	return cachedColumn(&r.cache, name, r.compute)
}

func (r *metricRecord) compute(name string) (driver.Value, error) {
	switch name {
	case "run_id":
		return r.runID, nil
	case "row_order":
		return r.order, nil
	case "ts_ns":
		return requiredDecimalField(r.value, "ts", "ts_ns")
	case "start_ts_ns":
		return optionalDecimalField(r.value, "start_ts", "start_ts_ns")
	case "service":
		// The legacy "svc" alias resolves with canonical-key
		// precedence through the shared lookup (card 23, finding 7).
		return optionalServiceField(r.value, name)
	case "name", "kind", "unit", "temporality", "scope":
		return optionalStringField(r.value, name, name)
	case "monotonic":
		return optionalBoolField(r.value, "monotonic", "monotonic")
	case "flags":
		return optionalIntField(r.value, "flags", "flags")
	case "val_int", "val_double", "val_text":
		vInt, vDouble, vText, err := r.typedVal()
		if err != nil {
			return nil, err
		}
		switch name {
		case "val_int":
			return vInt, nil
		case "val_double":
			return vDouble, nil
		default:
			return vText, nil
		}
	case "exemplars":
		// Raw JSON array re-marshaled with json.Number preserved;
		// metric_exemplars normalization is deferred (GOAL.md
		// card 10 brief).
		return jsonField(r.value, "exemplars", "exemplars", "array")
	case "histogram", "exponential_histogram", "summary":
		// Raw protojson of the distribution point, kept as TEXT:
		// its uint64 counts are strings and may exceed int64, so
		// the nested object is never parsed (decision D33).
		return jsonField(r.value, name, name, "object")
	case "res", "attr":
		return jsonField(r.value, name, name, "object")
	default:
		return nil, fmt.Errorf("unknown column %q for table metrics", name)
	}
}

// typedVal returns the row's val typing, computed once on first use:
// the three val_* column values and the typing error, if any.
func (r *metricRecord) typedVal() (vInt, vDouble, vText driver.Value, err error) {
	if !r.valOnce {
		r.valOnce = true
		r.valInt, r.valDouble, r.valText, r.valErr = typeMetricVal(r.value)
	}
	return r.valInt, r.valDouble, r.valText, r.valErr
}

// distributionFields lists the distribution point fields and their
// columns, in table order.
var distributionFields = []string{"histogram", "exponential_histogram", "summary"}

// typeMetricVal implements the val typing of GOAL.md decision 1
// (decision D32). Exactly one of the three returned values is non-nil
// for a gauge/sum point; all three are nil for a distribution point
// and for a lenient hand-written row with neither val nor a
// distribution object:
//
//   - a JSON string parsing as int64 (strconv.ParseInt, full int64
//     range, so ints above 2^53 keep every digit) -> val_int;
//   - the strings "NaN", "+Inf", "-Inf" (non-finite doubles as
//     written by dtel) -> val_text;
//   - any other JSON string -> error (off-format, GOAL.md decision 4);
//   - a JSON number -> val_double (dtel writes int points as strings,
//     so a JSON number is a double point even when integral);
//   - a distribution object present (histogram, exponential_histogram
//     or summary) -> all val_* NULL; a val alongside it is a
//     contradictory row and an error;
//   - any other JSON type for val -> error.
func typeMetricVal(value map[string]any) (vInt, vDouble, vText driver.Value, err error) {
	distPresent := false
	for _, field := range distributionFields {
		if raw, ok := value[field]; ok && raw != nil {
			distPresent = true
			break
		}
	}
	raw, hasVal := value["val"]
	if hasVal && raw == nil {
		hasVal = false
	}
	if distPresent {
		if hasVal {
			return nil, nil, nil, fmt.Errorf("metric point has both %q and a distribution object (histogram/exponential_histogram/summary)", "val")
		}
		return nil, nil, nil, nil
	}
	if !hasVal {
		return nil, nil, nil, nil
	}
	switch v := raw.(type) {
	case string:
		if n, perr := strconv.ParseInt(v, 10, 64); perr == nil {
			return n, nil, nil, nil
		}
		switch v {
		case "NaN", "+Inf", "-Inf":
			return nil, nil, v, nil
		}
		return nil, nil, nil, fmt.Errorf("metric point val %q is a string that is neither an int64 decimal nor \"NaN\"/\"+Inf\"/\"-Inf\"", v)
	case json.Number:
		f, perr := v.Float64()
		if perr != nil {
			return nil, nil, nil, fmt.Errorf("metric point val %q is not a valid float64: %w", v, perr)
		}
		return nil, f, nil, nil
	default:
		return nil, nil, nil, fmt.Errorf("metric point val is %s, expected a string or a number", jsonType(raw))
	}
}
