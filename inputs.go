package main

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/dimitriu/dtel/internal/otlp"
	"github.com/dimitriu/dtel/telemetry"
)

const defaultStore = "/tmp"

func (o *options) sources(ctx context.Context) ([]string, error) {
	switch {
	case len(o.inputs) > 0:
		return o.inputs, nil
	case o.command == "write":
		return []string{"-"}, nil
	case o.explicitStore || o.command == "match":
		return archives(ctx, o.store, o.command == "report")
	case os.Getenv("DTEL_DIR") != "":
		return []string{os.Getenv("DTEL_DIR")}, nil
	case o.store != "" || o.command == "report":
		return archives(ctx, o.store, o.command == "report")
	default:
		return []string{"-"}, nil
	}
}

func validRunID(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

// ReadDir returns lexical order. The temporary directory may be shared
// with other users. Only consider our own generated run directories there.
func archives(ctx context.Context, store string, reportsOnly bool) ([]string, error) {
	store = cmp.Or(store, defaultStore)
	temporary := filepath.Clean(store) == defaultStore
	entries, err := os.ReadDir(store)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		name := entry.Name()
		path := filepath.Join(store, name)
		if !entry.IsDir() {
			if !reportsOnly && !temporary && entry.Type().IsRegular() && (strings.HasSuffix(name, ".ndjson.zst") || strings.HasSuffix(name, ".ndjson")) {
				paths = append(paths, path)
			}
			continue
		}
		if temporary {
			if !validRunID(name) {
				continue
			}
			info, err := entry.Info()
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
				continue
			}
		}
		// Avoid descending into unrelated directories, or scanning both
		// the archive and its signal files.
		var found bool
		if reportsOnly {
			var info os.FileInfo
			info, err = os.Lstat(filepath.Join(path, "report.json"))
			found = err == nil && info.Mode().IsRegular()
		} else {
			found, err = telemetry.IsRun(path)
		}
		// Skip unrelated private subdirectories during discovery. Never
		// suppress a permission error for a run ID or an explicit input.
		if errors.Is(err, os.ErrNotExist) || (errors.Is(err, os.ErrPermission) && !validRunID(name)) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if found {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

// Each stream has its own decoder. A limit applies once, across all inputs.
func (o *options) scan(ctx context.Context, paths []string, in io.Reader, yield func(telemetry.Record) error) (running bool, result error) {
	o.debugf("selected %d input(s)", len(paths))
	q := o.query
	var incomplete error
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return running, err
		}
		o.debugf("reading %q", path)
		count := 0
		err := o.scanPath(ctx, path, in, q, func(r telemetry.Record) error {
			count++
			return yield(r)
		})
		o.debugf("%d match(es) in %q", count, path)
		if errors.Is(err, telemetry.ErrRunning) {
			running = true
		} else if err != nil {
			err = fmt.Errorf("%s: %w", path, err)
			if !errors.Is(err, telemetry.ErrIncomplete) {
				return running, errors.Join(incomplete, err)
			}
			// An unsealed run should not hide matches from subsequent archives.
			incomplete = errors.Join(incomplete, err)
		}
		if q.Limit > 0 {
			q.Limit -= count
			if q.Limit == 0 {
				break
			}
		}
	}
	return running, incomplete
}

func (o *options) scanPath(ctx context.Context, path string, in io.Reader, q telemetry.Query, yield func(telemetry.Record) error) (result error) {
	var stream bool
	if path != "-" {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if info.IsDir() {
			if o.format == "otlp-json" {
				return errors.New("expected an OTLP JSON file")
			}
			return telemetry.ScanDir(ctx, path, q, yield)
		}
		stream = !info.Mode().IsRegular()
		if !stream {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer func() { result = errors.Join(result, f.Close()) }()
			in = f
		}
	} else if f, ok := in.(*os.File); ok {
		info, err := f.Stat()
		if err != nil {
			return err
		}
		stream = !info.Mode().IsRegular()
	}
	if stream {
		// Both opening a FIFO and reading an inherited descriptor can
		// block in the kernel. Keep them away from the archive writer.
		reader, writer := io.Pipe()
		defer func() { result = errors.Join(result, reader.Close()) }()
		finish := func(cause error) {
			if err := writer.CloseWithError(cause); err != nil {
				o.diag.Printf("closing input pipe: %v", err)
			}
		}
		stop := context.AfterFunc(ctx, func() { finish(ctx.Err()) })
		defer stop()
		go func(src io.Reader) {
			if path == "-" {
				_, err := io.Copy(writer, src)
				finish(err)
				return
			}
			f, err := os.Open(path)
			if err == nil {
				_, err = io.Copy(writer, f)
				err = errors.Join(err, f.Close())
			}
			finish(err)
		}(in)
		in = reader
	}
	if o.format != "otlp-json" {
		return telemetry.Scan(ctx, in, q, yield)
	}
	records, err := otlp.ReadJSON(in)
	if err != nil {
		return err
	}
	for _, r := range records {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !q.Matches(r) {
			continue
		}
		if err := yield(r); err != nil {
			return err
		}
		if q.Limit > 0 {
			q.Limit--
			if q.Limit == 0 {
				break
			}
		}
	}
	return nil
}
