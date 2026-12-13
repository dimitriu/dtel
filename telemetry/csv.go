package telemetry

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

// CSV projects top-level fields. Missing and null values become empty cells.
type CSV struct {
	w      *bufio.Writer
	fields []string
	row    []string
	err    error
}

// NewCSV starts a CSV stream with a header in the requested field order.
func NewCSV(dst io.Writer, fields []string) *CSV {
	c := &CSV{w: bufio.NewWriter(dst), fields: fields, row: make([]string, len(fields))}
	c.err = c.write(fields)
	return c
}

// Append projects a record onto the selected columns.
func (c *CSV) Append(r Record) error {
	if c.err != nil {
		return c.err
	}
	obj := r.fields
	if obj == nil {
		if err := json.Unmarshal(r.Raw, &obj); err != nil {
			return err
		}
	}
	for i, key := range c.fields {
		// Project the parsed names consistently across old and new archives.
		switch key {
		case "signal", "sig":
			c.row[i] = r.Signal
			continue
		case "service", "svc":
			c.row[i] = r.Service
			continue
		}
		v := obj[key]
		switch {
		case len(v) == 0 || string(v) == "null":
			c.row[i] = ""
		case v[0] == '"':
			if err := json.Unmarshal(v, &c.row[i]); err != nil {
				return err
			}
		default:
			c.row[i] = string(v)
		}
	}
	return c.write(c.row)
}

// Quote empty fields at every width. Otherwise CSV readers may skip a
// single empty field or treat an unquoted empty cell as SQL NULL.
func (c *CSV) write(fields []string) error {
	for i, field := range fields {
		if i > 0 {
			if err := c.w.WriteByte(','); err != nil {
				return err
			}
		}
		first, _ := utf8.DecodeRuneInString(field)
		if field == "" || field == `\.` || unicode.IsSpace(first) || strings.ContainsAny(field, ",\"\r\n") {
			if err := c.w.WriteByte('"'); err != nil {
				return err
			}
			if _, err := c.w.WriteString(strings.ReplaceAll(field, `"`, `""`)); err != nil {
				return err
			}
			if err := c.w.WriteByte('"'); err != nil {
				return err
			}
		} else {
			if _, err := c.w.WriteString(field); err != nil {
				return err
			}
		}
	}
	// bufio retains the first write error.
	return c.w.WriteByte('\n')
}

// Close flushes CSV output and leaves the underlying writer open.
func (c *CSV) Close() error { return c.w.Flush() }
