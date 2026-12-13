package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/dimitriu/dtel/telemetry"
)

// The summary has bounded state independent of service names and cardinality.
type summary struct {
	State      string `json:"state"`
	Logs       int    `json:"logs"`
	Spans      int    `json:"spans"`
	Metrics    int    `json:"metrics"`
	SpanErrors int    `json:"span_errors"`
	First      *int64 `json:"first_ts,string"`
	Last       *int64 `json:"last_ts,string"`
}

func (s *summary) add(r telemetry.Record) error {
	if s.First == nil {
		s.First = new(int64)
		s.Last = new(int64)
		*s.First = r.Time
		*s.Last = r.Time
	}
	*s.First = min(*s.First, r.Time)
	*s.Last = max(*s.Last, r.Time)
	switch r.Signal {
	case "log":
		s.Logs++
	case "metric":
		s.Metrics++
	case "span":
		if r.SpanStatus == "ERROR" {
			s.SpanErrors++
		}
		s.Spans++
	}
	return nil
}

func stats(ctx context.Context, o *options, paths []string, in io.Reader, out io.Writer) error {
	s := summary{State: "running"}
	enc := json.NewEncoder(out)
	var err error
	var running bool
	if o.follow {
		err = telemetry.FollowDir(ctx, paths[0], o.query, o.idle, s.add, func() error { return enc.Encode(s) })
	} else {
		running, err = o.scan(ctx, paths, in, s.add)
	}
	if err != nil {
		s.State = "incomplete"
	} else if !running {
		s.State = "complete"
	}
	return errors.Join(outputError(err), outputError(enc.Encode(s)))
}
