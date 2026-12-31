package dtelsql

import "testing"

// Card 30 script file (test-suite layer 3): attribute-access lookups
// attr/res (text) and attr_int/res_int (checked int64) in projection,
// WHERE and ORDER BY, short and long forms, plus the deliberate
// rejections. Every expected value was derived from the fixture and
// verified by running the query through cmd/poc against
// testdata/sealed-logs-spans-metrics before being written down. Note
// (ISSUE 3, doc/18-implementation-issues.md): res carries host.name on
// ALL three fixture log rows, so res lookups are not NULL on rows 2
// and 3 - doc/14's expectation misremembered the fixture.

var attrLookupScripts = []script{
	{
		Name: "attr_lookup_projection",
		Assertions: []scriptAssertion{
			{
				// The doc/14 fixture query, with the ISSUE 3
				// correction on the res column.
				Query:           "SELECT row_order, attr_int('attempt'), attr('retry'), res('host.name') FROM logs ORDER BY row_order",
				ExpectedColumns: []string{"row_order", "attr_int('attempt')", "attr('retry')", "res('host.name')"},
				Expected: [][]any{
					{int64(1), int64(9007199254740993), "true", "ci-runner-1"},
					{int64(2), nil, nil, "ci-runner-1"},
					{int64(3), nil, nil, "ci-runner-1"},
				},
			},
			{
				// Long form through the source resolver.
				Query:           "SELECT row_order, attr(logs.attr,'retry'), res(logs.res,'service.name') FROM logs ORDER BY row_order",
				ExpectedColumns: []string{"row_order", "attr(logs.attr,'retry')", "res(logs.res,'service.name')"},
				Expected: [][]any{
					{int64(1), "true", "checkout"},
					{int64(2), nil, "checkout"},
					{int64(3), nil, "checkout"},
				},
			},
			{
				// Text form keeps the original JSON number spelling.
				Query:           "SELECT row_order, attr('amount') FROM spans ORDER BY row_order",
				ExpectedColumns: []string{"row_order", "attr('amount')"},
				Expected: [][]any{
					{int64(1), "42.5"},
					{int64(2), nil},
				},
			},
			{
				// The fixture metrics carry empty attr objects.
				Query:           "SELECT name, attr('operation') FROM metrics ORDER BY row_order",
				ExpectedColumns: []string{"name", "attr('operation')"},
				Expected: [][]any{
					{"orders", nil},
					{"payments.total", nil},
					{"conversion.ratio", nil},
					{"payment.duration", nil},
				},
			},
		},
	},
	{
		Name: "attr_lookup_where",
		Assertions: []scriptAssertion{
			{
				Query:           "SELECT row_order FROM logs WHERE attr('retry') = 'true' ORDER BY row_order",
				ExpectedColumns: []string{"row_order"},
				Expected:        [][]any{{int64(1)}},
			},
			{
				// Prepared value through ? (Args bind by ordinal).
				Query:           "SELECT row_order FROM logs WHERE res('host.name') = ? ORDER BY row_order",
				Args:            []any{"ci-runner-1"},
				ExpectedColumns: []string{"row_order"},
				Expected:        [][]any{{int64(1)}, {int64(2)}, {int64(3)}},
			},
			{
				// Missing keys read NULL: IS NULL finds them, = never
				// matches them.
				Query:           "SELECT row_order FROM logs WHERE attr('retry') IS NULL ORDER BY row_order",
				ExpectedColumns: []string{"row_order"},
				Expected:        [][]any{{int64(2)}, {int64(3)}},
			},
			{
				// ORDER BY on a lookup not in SELECT.
				Query:           "SELECT row_order FROM spans ORDER BY attr('amount') DESC",
				ExpectedColumns: []string{"row_order"},
				Expected:        [][]any{{int64(2)}, {int64(1)}},
			},
			{
				// A wrong-typed value is a query error when the lookup
				// is evaluated - here inside WHERE, naming file, line,
				// function, key and type.
				Query:       "SELECT row_order FROM spans WHERE attr_int('amount') IS NULL",
				ExpectedErr: "attribute lookup attr_int('amount')",
			},
		},
	},
	{
		Name: "attr_lookup_rejections",
		Assertions: []scriptAssertion{
			{
				Query:       "SELECT attr(?) FROM logs",
				ExpectedErr: "dtelsql: unsupported feature: attribute lookup attr: the key must be a string literal",
			},
			{
				Query:       "SELECT attr(sev) FROM logs",
				ExpectedErr: "dtelsql: unsupported feature: attribute lookup attr: the key must be a string literal",
			},
			{
				Query:       "SELECT db.attr('k') FROM logs",
				ExpectedErr: "dtelsql: unsupported feature: database-qualified function name",
			},
			{
				Query:       "SELECT attr(body, 'k') FROM logs",
				ExpectedErr: "dtelsql: unsupported feature: attribute lookup attr: first argument must be the \"attr\" column",
			},
			{
				Query:       "SELECT attr(logs.res, 'k') FROM logs",
				ExpectedErr: "dtelsql: unsupported feature: attribute lookup attr: first argument must be the \"attr\" column",
			},
			{
				Query:       "SELECT attr() FROM logs",
				ExpectedErr: "dtelsql: unsupported feature: function attr with 0 arguments",
			},
			{
				Query:       "SELECT attr(attr('k'), 'x') FROM logs",
				ExpectedErr: "dtelsql: unsupported feature: attribute lookup attr: nested function calls are not supported",
			},
			{
				Query:       "SELECT * FROM logs LIMIT attr('k')",
				ExpectedErr: "dtelsql: unsupported feature: attribute accessors in LIMIT",
			},
			{
				// Other functions stay rejected exactly as before
				// card 30.
				Query:       "SELECT upper('k') FROM logs",
				ExpectedErr: "dtelsql: unsupported feature: functions or aggregates",
			},
		},
	},
}

func TestScriptAttrLookup(t *testing.T) {
	runScripts(t, attrLookupScripts)
}
