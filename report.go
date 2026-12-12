package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"dtel/internal/otlp"
	"dtel/telemetry"
)

type report struct {
	OTLPDigest string    `json:"otlp_sha256,omitempty"`
	HookFailed bool      `json:"hook_failed,omitempty"`
	Version    int       `json:"version"`
	ID         string    `json:"id"`
	Parent     string    `json:"parent_id,omitempty"`
	Directory  string    `json:"directory"`
	Started    time.Time `json:"started"`
	Finished   time.Time `json:"finished"`
	Duration   int64     `json:"duration_ms"`
	Exit       *int      `json:"exit_code"`
	Capture    string    `json:"capture"`
	otlp.Stats
}

func newReport(dir string) report {
	return report{Version: 1, ID: filepath.Base(dir), Parent: os.Getenv("DTEL_ID"), Directory: dir, Started: time.Now().UTC()}
}

// Publish only a complete JSON document. Never clobber another job's file.
func publish(path string, value any) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".dtel-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(value)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Link(f.Name(), path)
}

func sealRun(dir string, w *telemetry.Writer, captureErr error) error {
	if captureErr == nil {
		captureErr = w.Close()
	} else {
		captureErr = errors.Join(captureErr, w.Abort())
	}
	if captureErr != nil {
		captureErr = errors.Join(captureErr, publish(filepath.Join(dir, "incomplete"), true))
	}
	return captureErr
}

func (r report) finish(captureErr error, copyPath string) error {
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

func reports(paths []string, out io.Writer) error {
	var incomplete error
	for _, dir := range paths {
		b, err := os.ReadFile(filepath.Join(dir, "report.json"))
		if err != nil {
			return err
		}
		var r report
		if err = json.Unmarshal(b, &r); err != nil {
			return err
		}
		if r.Version != 1 || r.ID == "" {
			return fmt.Errorf("invalid report in %s", dir)
		}
		if _, err = os.Stat(filepath.Join(dir, "manifest.json")); err != nil || r.Capture != "complete" {
			r.Capture = "incomplete"
			incomplete = telemetry.ErrIncomplete
		}
		if err = json.NewEncoder(out).Encode(r); err != nil {
			return err
		}
	}
	return incomplete
}
