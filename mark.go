package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Each marker owns one file, so parallel tests and retries can share a name.
func mark(o *options, out io.Writer) error {
	dir := os.Getenv("DTEL_DIR")
	if dir == "" || os.Getenv("DTEL_ID") != filepath.Base(dir) {
		return errors.New("mark requires a wrapped command")
	}
	path := filepath.Join(dir, "markers")
	if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	trace := o.query.TraceID
	if trace == "" {
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			return err
		}
		trace = hex.EncodeToString(id[:])
	}
	if trace == "00000000000000000000000000000000" {
		return errors.New("expected a nonzero trace ID")
	}
	var span [8]byte
	if _, err := rand.Read(span[:]); err != nil {
		return err
	}
	m := struct {
		Name      string `json:"name"`
		Timestamp int64  `json:"ts,string"`
		Trace     string `json:"trace_id"`
		Span      string `json:"span_id"`
	}{o.marker, time.Now().UnixNano(), trace, hex.EncodeToString(span[:])}
	if err := publish(filepath.Join(path, m.Span+".json"), m); err != nil {
		return err
	}
	if o.traceparent {
		_, err := fmt.Fprintf(out, "00-%s-%s-01\n", m.Trace, m.Span)
		return err
	}
	return nil
}
