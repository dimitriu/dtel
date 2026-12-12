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

	"github.com/klauspost/compress/zstd"
)

// ErrIncomplete indicates that the writer has not sealed the directory.
var ErrIncomplete = errors.New("directory is not finalized")

// ScanDir reads log, span, then metric rows with a single shared limit.
// Unsealed directories yield only published frames and return ErrIncomplete.
func ScanDir(ctx context.Context, dir string, q Query, yield func(Record) error) error {
	if err := q.Validate(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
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
	for _, sig := range signals {
		meta, exists := manifest[sig]
		if !q.includes(sig) || (manifest != nil && !exists) {
			continue
		}
		base := filepath.Join(dir, sig+"s")
		f, err := os.Open(base + ".ndjson.zst")
		if manifest == nil && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		err = q.frames(ctx, d, f, base+".idx", meta, manifest != nil, yield)
		f.Close()
		if err != nil {
			return fmt.Errorf("%s: %w", sig, err)
		}
		if q.Limit < 0 {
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

func (q *Query) frames(ctx context.Context, d *zstd.Decoder, f *os.File, path string, meta seal, sealed bool, yield func(Record) error) error {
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
	if !sealed && size == 0 {
		return nil
	}
	idx, err := os.Open(path)
	if idx != nil {
		defer idx.Close()
	}
	if sealed && (err != nil || !validIndex(idx, meta)) {
		if err := d.Reset(io.NewSectionReader(f, 0, size)); err != nil {
			return err
		}
		return errors.Join(q.lines(ctx, d, yield), damaged)
	}
	if err != nil {
		return err
	}
	in := bufio.NewReader(idx)
	var compressed, plain []byte
	for off := int64(0); off < size; {
		if err := ctx.Err(); err != nil {
			return err
		}
		var e [entrySize]byte
		if _, err := io.ReadFull(in, e[:]); err != nil {
			if !sealed && (err == io.EOF || err == io.ErrUnexpectedEOF) {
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
				return io.ErrUnexpectedEOF
			}
			return nil
		}
		start := off
		off += n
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
		if q.Limit < 0 {
			break
		}
	}
	return damaged
}
