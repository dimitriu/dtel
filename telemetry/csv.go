package telemetry

import (
	"encoding/csv"
	"encoding/json"
	"io"
)

// CSV projects top-level fields. Missing and null values become empty cells.
type CSV struct {
	dst    io.Writer
	w      *csv.Writer
	fields []string
	row    []string
	err    error
}

func NewCSV(dst io.Writer, fields []string) *CSV {
	w := csv.NewWriter(dst)
	return &CSV{dst, w, fields, make([]string, len(fields)), w.Write(fields)}
}

func (c *CSV) Append(r Record) error {
	if c.err != nil {
		return c.err
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(r.Raw, &obj); err != nil {
		return err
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
	// A blank line is skipped by encoding/csv. Quote a lone empty cell.
	if len(c.row) == 1 && c.row[0] == "" {
		if err := c.Close(); err != nil {
			return err
		}
		_, err := io.WriteString(c.dst, "\"\"\n")
		return err
	}
	return c.w.Write(c.row)
}

// Close flushes CSV output and leaves the underlying writer open.
func (c *CSV) Close() error {
	c.w.Flush()
	return c.w.Error()
}
