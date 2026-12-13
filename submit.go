package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/dimitriu/dtel/internal/otlp"
	"github.com/dimitriu/dtel/telemetry"
)

func submit(ctx context.Context, dir, endpoint string, fromBatch int) (err error) {
	b, err := os.ReadFile(filepath.Join(dir, "report.json"))
	if err != nil {
		return err
	}
	var r report
	if err = json.Unmarshal(b, &r); err != nil {
		return fmt.Errorf("report in %s: %w", dir, err)
	}
	if r.Capture != "complete" || r.OTLPDigest == "" {
		return errors.New("submit requires a complete capture with --preserve-otlp")
	}
	if err = telemetry.CheckSeal(dir); err != nil {
		return err
	}
	f, err := os.Open(filepath.Join(dir, "requests.otlp"))
	if err != nil {
		return err
	}
	// Cancellation can interrupt hashing. Only the owner of the close
	// operation reports its result.
	closed := make(chan error, 1)
	stop := context.AfterFunc(ctx, func() { closed <- f.Close() })
	defer func() {
		if stop() {
			closed <- f.Close()
		}
		err = errors.Join(err, <-closed)
	}()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return err
	}
	if fmt.Sprintf("%x", h.Sum(nil)) != r.OTLPDigest {
		return errors.New("OTLP checksum mismatch")
	}
	if _, err = f.Seek(0, 0); err != nil {
		return err
	}
	return otlp.Replay(ctx, f, endpoint, os.Getenv("OTEL_EXPORTER_OTLP_HEADERS"), fromBatch)
}
