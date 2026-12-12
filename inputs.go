package main

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"dtel/telemetry"
)

func (o *options) sources() ([]string, error) {
	switch {
	case len(o.inputs) > 0:
		return o.inputs, nil
	case o.command == "write":
		return []string{"-"}, nil
	case o.explicitStore || o.command == "match":
		return archives(o.store)
	case os.Getenv("DTEL_DIR") != "":
		return []string{os.Getenv("DTEL_DIR")}, nil
	case o.store != "":
		return archives(o.store)
	default:
		return []string{"-"}, nil
	}
}

// ReadDir returns lexical order. The temporary directory may be shared
// with other users. Only consider our own generated run directories there.
func archives(store string) ([]string, error) {
	temporary := store == ""
	if temporary {
		store = os.TempDir()
	}
	entries, err := os.ReadDir(store)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(store, name)
		if !entry.IsDir() {
			if !temporary && entry.Type().IsRegular() && (strings.HasSuffix(name, ".ndjson.zst") || strings.HasSuffix(name, ".ndjson")) {
				paths = append(paths, path)
			}
			continue
		}
		if temporary {
			if len(name) != 32 {
				continue
			}
			if _, err := hex.DecodeString(name); err != nil {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				return nil, err
			}
			if info.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
				continue
			}
		}
		// Avoid descending into unrelated directories, or scanning both
		// the archive and its signal files.
		for _, file := range []string{"manifest.json", "logs.idx", "spans.idx", "metrics.idx"} {
			info, err := os.Lstat(filepath.Join(path, file))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if info.Mode().IsRegular() {
				paths = append(paths, path)
				break
			}
		}
	}
	return paths, nil
}

// Each stream has its own decoder. A limit applies once, across all inputs.
func (o *options) scan(ctx context.Context, paths []string, in io.Reader, yield func(telemetry.Record) error) error {
	q := o.query
	var incomplete error
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		o.debugf("reading %q", path)
		count := 0
		err := scanPath(ctx, path, in, q, func(r telemetry.Record) error {
			count++
			return yield(r)
		})
		o.debugf("%d match(es) in %q", count, path)
		if err != nil {
			err = fmt.Errorf("%s: %w", path, err)
			if !errors.Is(err, telemetry.ErrIncomplete) {
				return err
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
	return incomplete
}

func scanPath(ctx context.Context, path string, in io.Reader, q telemetry.Query, yield func(telemetry.Record) error) error {
	if path == "-" {
		return telemetry.Scan(ctx, in, q, yield)
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return telemetry.ScanDir(ctx, path, q, yield)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return telemetry.Scan(ctx, f, q, yield)
}
