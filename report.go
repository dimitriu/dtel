package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/dimitriu/dtel/telemetry"
)

type report struct {
	InterruptedBy     int       `json:"interrupted_by,omitempty"`
	SupervisionFailed bool      `json:"supervision_failed,omitempty"`
	OTLPDigest        string    `json:"otlp_sha256,omitempty"`
	HookFailed        bool      `json:"hook_failed,omitempty"`
	Version           int       `json:"version"`
	ID                string    `json:"id"`
	Parent            string    `json:"parent_id,omitempty"`
	Directory         string    `json:"directory"`
	Started           time.Time `json:"started"`
	Finished          time.Time `json:"finished"`
	Duration          int64     `json:"duration_ms"`
	Exit              *int      `json:"exit_code"`
	Capture           string    `json:"capture"`
	Logs              int       `json:"logs"`
	Spans             int       `json:"spans"`
	Metrics           int       `json:"metrics"`
	Rejected          int       `json:"rejected_requests"`
}

func newReport(dir string) report {
	return report{Version: 1, ID: filepath.Base(dir), Parent: os.Getenv("DTEL_ID"), Directory: dir, Started: time.Now().UTC()}
}

// Check predictable destination errors before running a workload. The
// final link still enforces exclusive publication if another job races us.
func checkReportPath(path string) error {
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("report file %s already exists", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".dtel-check-*")
	if err != nil {
		return err
	}
	return errors.Join(f.Close(), os.Remove(f.Name()))
}

// Publish only a complete JSON document. Never clobber another job's file.
func publish(path string, value any) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".dtel-*")
	if err != nil {
		return err
	}
	err = json.NewEncoder(f).Encode(value)
	if err = errors.Join(err, f.Close()); err == nil {
		err = os.Link(f.Name(), path)
	}
	return errors.Join(err, os.Remove(f.Name()))
}

func (r *report) seal(w *telemetry.Writer, captureErr error) error {
	if captureErr == nil {
		captureErr = w.Close()
	} else {
		captureErr = errors.Join(captureErr, w.Abort())
	}
	r.Logs, r.Spans, r.Metrics = w.Published("log"), w.Published("span"), w.Published("metric")
	return captureErr
}

func (r *report) finish(captureErr error, copyPath string) error {
	r.Finished = time.Now().UTC()
	r.Duration = r.Finished.Sub(r.Started).Milliseconds()
	r.Capture = "complete"
	if captureErr != nil {
		r.Capture = "incomplete"
	}
	err := publish(filepath.Join(r.Directory, "report.json"), r)
	if copyPath != "" {
		err = errors.Join(err, publish(copyPath, r))
	}
	return errors.Join(captureErr, err)
}

func reports(ctx context.Context, paths []string, out io.Writer) error {
	var incomplete error
	for _, dir := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		b, err := os.ReadFile(filepath.Join(dir, "report.json"))
		if errors.Is(err, os.ErrNotExist) {
			if _, err := os.Stat(dir); err != nil {
				return err
			}
			return fmt.Errorf("%s: final report is unavailable, use stats for published records", dir)
		}
		if err != nil {
			return err
		}
		var r report
		if err = json.Unmarshal(b, &r); err != nil {
			return fmt.Errorf("report in %s: %w", dir, err)
		}
		if r.Version != 1 || r.ID == "" {
			return fmt.Errorf("invalid report in %s", dir)
		}
		if telemetry.CheckSeal(dir) != nil || r.Capture != "complete" {
			r.Capture = "incomplete"
			incomplete = telemetry.ErrIncomplete
		}
		if err = json.NewEncoder(out).Encode(r); err != nil {
			return errors.Join(incomplete, err)
		}
	}
	return incomplete
}
