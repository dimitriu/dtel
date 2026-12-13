package telemetry

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
)

// ErrIncomplete indicates an aborted or abandoned run, or a follow timeout.
var ErrIncomplete = errors.New("directory is not finalized")

// ErrRunning indicates a successful snapshot of a run that was still open.
var ErrRunning = errors.New("capture still running")

// ScanDir reads log, span, then metric rows with a single shared limit.
// An unsealed directory yields published frames and returns ErrRunning
// for a live snapshot or ErrIncomplete if the writer disappeared.
func ScanDir(ctx context.Context, dir string, q Query, yield func(Record) error) error {
	err := scanDir(ctx, dir, &scan{Query: q}, yield, make(map[string]cursor))
	if !errors.Is(err, ErrIncomplete) {
		return err
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if closeErr := f.Close(); closeErr != nil {
		return closeErr
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return ErrRunning
	}
	if err != nil {
		return fmt.Errorf("check run lock: %w", err)
	}
	// The writer may have sealed and unlocked during the scan. The
	// snapshot could lack its final frames, so never call it complete.
	if err := CheckSeal(dir); err == nil {
		return ErrRunning
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return ErrIncomplete
}

type cursor struct{ offset, index int64 }

// FollowDir advances a separate cursor for each signal. Only complete
// published index entries count. A sealed run receives one final pass.
func FollowDir(ctx context.Context, dir string, query Query, idle time.Duration, yield func(Record) error, progress func() error) error {
	if idle < 0 {
		return errors.New("expected a nonnegative idle timeout")
	}
	q := scan{Query: query}
	positions := make(map[string]cursor)
	last := time.Now()
	var previous, activity int64
	for {
		// Check before scanning so the last pass includes every frame
		// flushed by Abort, even if the writer stops during this pass.
		_, markerErr := os.Stat(filepath.Join(dir, incompleteFile))
		if markerErr != nil && !errors.Is(markerErr, os.ErrNotExist) {
			return markerErr
		}
		err := scanDir(ctx, dir, &q, yield, positions)
		if !errors.Is(err, ErrIncomplete) {
			return err
		}
		if q.done() {
			return nil
		}
		var selected, other int64
		for _, signal := range signals {
			if q.includes(signal) {
				selected += positions[signal].index / entrySize
			} else if idle > 0 {
				// Activity keeps followers alive even when they skip the data.
				info, err := os.Stat(filepath.Join(dir, signal+"s.idx"))
				if err == nil {
					other += info.Size() / entrySize
				} else if !errors.Is(err, os.ErrNotExist) {
					return err
				}
			}
		}
		if progress != nil && selected != previous {
			if err := progress(); err != nil {
				return err
			}
			previous = selected
		}
		if selected+other != activity {
			activity = selected + other
			last = time.Now()
		}
		if markerErr == nil {
			return ErrIncomplete
		}
		if idle > 0 && time.Since(last) >= idle {
			return fmt.Errorf("%w after %s idle", ErrIncomplete, idle)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func scanDir(ctx context.Context, dir string, q *scan, yield func(Record) error, positions map[string]cursor) error {
	if err := q.Validate(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	b, err := os.ReadFile(filepath.Join(dir, manifestFile))
	var manifest map[string]seal
	if err == nil {
		if err := json.Unmarshal(b, &manifest); err != nil {
			return err
		}
		if manifest == nil {
			return errors.New("invalid manifest")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	} else if _, err := os.Stat(dir); err != nil {
		return err
	}
	d, err := decoder(nil)
	if err != nil {
		return err
	}
	defer d.Close()
	for _, signal := range signals {
		meta, exists := manifest[signal]
		if !q.includes(signal) || (manifest != nil && !exists) {
			continue
		}
		base := filepath.Join(dir, signal+"s")
		f, err := os.Open(base + ".ndjson.zst")
		if manifest == nil && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		pos := positions[signal]
		err = q.frames(ctx, d, f, base+".idx", meta, manifest != nil, yield, &pos)
		positions[signal] = pos
		err = errors.Join(err, f.Close())
		if err != nil {
			return fmt.Errorf("%s: %w", signal, err)
		}
		if q.done() {
			break
		}
	}
	if manifest == nil {
		return ErrIncomplete
	}
	return nil
}

// An index is only an optimization once a run is sealed. A damaged or
// unrelated sidecar must never exclude matching rows.
func validIndex(idx *os.File, meta seal) bool {
	h := sha256.New()
	if _, err := io.Copy(h, idx); err != nil {
		return false
	}
	_, err := idx.Seek(0, io.SeekStart)
	return err == nil && meta.Index == fmt.Sprintf("%x", h.Sum(nil))
}

func (q *scan) frames(ctx context.Context, d *zstd.Decoder, f *os.File, path string, meta seal, sealed bool, yield func(Record) error, pos *cursor) (result error) {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	size := info.Size()
	var damaged error
	if sealed && size != meta.Size {
		damaged = fmt.Errorf("file has %d bytes, expected %d", size, meta.Size)
		size = min(size, meta.Size)
	}
	if size < pos.offset {
		return errors.New("published data shrank")
	}
	if !sealed && size == pos.offset {
		return nil
	}
	idx, err := os.Open(path)
	if idx != nil {
		defer func() { result = errors.Join(result, idx.Close()) }()
	}
	if sealed && (err != nil || !validIndex(idx, meta)) {
		if err := d.Reset(io.NewSectionReader(f, pos.offset, size-pos.offset)); err != nil {
			return err
		}
		return errors.Join(q.lines(ctx, d, yield), damaged)
	}
	if err != nil {
		return err
	}
	if _, err = idx.Seek(pos.index, io.SeekStart); err != nil {
		return err
	}
	in := bufio.NewReader(idx)
	var compressed, plain []byte
	for off := pos.offset; off < size; {
		if err := ctx.Err(); err != nil {
			return err
		}
		var e [entrySize]byte
		if _, err := io.ReadFull(in, e[:]); err != nil {
			if !sealed && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) {
				return nil
			}
			return fmt.Errorf("index at data offset %d: %w", off, err)
		}
		n := int64(order.Uint32(e[8:]))
		lo, hi := int64(order.Uint64(e[12:])), int64(order.Uint64(e[20:]))
		if crc32.ChecksumIEEE(e[:28]) != order.Uint32(e[28:]) ||
			order.Uint64(e[:]) != uint64(off) || n <= 0 || n > 16<<20 || lo > hi {
			return fmt.Errorf("bad index at data offset %d", off)
		}
		if n > size-off {
			if sealed {
				return errors.Join(damaged, io.ErrUnexpectedEOF)
			}
			return nil
		}
		start := off
		off += n
		pos.offset = off
		pos.index += entrySize
		if !q.overlaps(lo, hi) {
			continue
		}
		if cap(compressed) < int(n) {
			compressed = make([]byte, n)
		}
		if _, err := f.ReadAt(compressed[:n], start); err != nil {
			return err
		}
		plain, err = d.DecodeAll(compressed[:n], plain[:0])
		if err != nil {
			return fmt.Errorf("frame at %d: %w", start, err)
		}
		if err := q.lines(ctx, bytes.NewReader(plain), yield); err != nil {
			return fmt.Errorf("frame at %d: %w", start, err)
		}
		if q.done() {
			break
		}
	}
	return damaged
}
