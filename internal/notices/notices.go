// Package notices provides the license and notice texts embedded in dtel.
package notices

import (
	_ "embed"
	"io"
)

//go:embed notices.txt
var text string

// Write writes the complete embedded text, rejecting output errors and short
// writes.
func Write(out io.Writer) error {
	n, err := io.WriteString(out, text)
	if err != nil {
		return err
	}
	if n != len(text) {
		return io.ErrShortWrite
	}
	return nil
}
