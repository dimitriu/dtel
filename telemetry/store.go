package telemetry

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"
)

var signals = []string{"log", "span", "metric"}

const (
	frameSize      = 64 << 10
	manifestFile   = "manifest.json"
	incompleteFile = "incomplete"
)

// CheckSeal checks that the writer published a manifest.
func CheckSeal(dir string) error {
	_, err := os.Stat(filepath.Join(dir, manifestFile))
	return err
}

// IsRun recognizes a sealed archive or a live writer's index.
func IsRun(dir string) (bool, error) {
	for _, name := range []string{manifestFile, "logs.idx", "spans.idx", "metrics.idx"} {
		info, err := os.Lstat(filepath.Join(dir, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		if info.Mode().IsRegular() {
			return true, nil
		}
	}
	return false, nil
}

// MarkIncomplete releases followers after a writer fails or disappears.
// Only the presence of the marker matters to readers.
func MarkIncomplete(dir string) error {
	if err := CheckSeal(dir); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, incompleteFile), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = f.WriteString("true\n")
	return errors.Join(err, f.Close())
}

// One fixed-size entry per published frame: offset, length, min and max
// timestamp, then a checksum of the preceding 28 bytes. Little endian.
const entrySize = 32

var order = binary.LittleEndian

type seal struct {
	Size  int64  `json:"bytes"`
	Index string `json:"index_sha256"`
}

type file struct {
	digest             hash.Hash
	data, index        *os.File
	buf                []byte
	offset             uint64
	lo, hi             int64
	pending, published int
}

// Writer owns a new directory. Call its methods from one goroutine.
type Writer struct {
	dir        string
	lock       *os.File
	files      map[string]*file
	encoder    *zstd.Encoder
	compressed []byte
	err        error
}

// Create exclusively claims dir. Its parent must exist.
func Create(dir string) (*Writer, error) {
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedFastest))
	if err != nil {
		return nil, err
	}
	if err = os.Mkdir(dir, 0700); err != nil {
		return nil, errors.Join(err, enc.Close())
	}
	// A lock on this run alone identifies its writer until close or process
	// death. Readers never wait for it and no PID or heartbeat can go stale.
	lock, err := os.Open(dir)
	if err != nil {
		return nil, errors.Join(err, enc.Close(), os.Remove(dir))
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, errors.Join(fmt.Errorf("lock run: %w", err), lock.Close(), enc.Close(), os.Remove(dir))
	}
	return &Writer{dir: dir, lock: lock, files: make(map[string]*file), encoder: enc}, nil
}

func (w *Writer) open(signal string) (*file, error) {
	base := filepath.Join(w.dir, signal+"s")
	flags := os.O_CREATE | os.O_EXCL | os.O_WRONLY
	data, err := os.OpenFile(base+".ndjson.zst", flags, 0600)
	if err != nil {
		return nil, err
	}
	idx, err := os.OpenFile(base+".idx", flags, 0600)
	if err != nil {
		return nil, errors.Join(err, data.Close())
	}
	f := &file{digest: sha256.New(), data: data, index: idx}
	w.files[signal] = f
	return f, nil
}

// Published counts only rows whose data and index have both been written.
func (w *Writer) Published(signal string) int {
	if f := w.files[signal]; f != nil {
		return f.published
	}
	return 0
}

// Append copies a record returned by Parse or Scan.
func (w *Writer) Append(r Record) error {
	if w.err != nil {
		return w.err
	}
	if len(r.Raw) > MaxRowBytes || bytes.ContainsAny(r.Raw, "\r\n") || !utf8.Valid(r.Raw) || !json.Valid(r.Raw) {
		return errors.New("invalid NDJSON record")
	}
	f := w.files[r.Signal]
	if f == nil {
		if !slices.Contains(signals, r.Signal) {
			return errors.New("invalid signal")
		}
		f, w.err = w.open(r.Signal)
		if w.err != nil {
			return w.err
		}
	}
	if len(f.buf) == 0 || r.Time < f.lo {
		f.lo = r.Time
	}
	if len(f.buf) == 0 || r.Time > f.hi {
		f.hi = r.Time
	}
	f.pending++
	f.buf = append(f.buf, r.Raw...)
	f.buf = append(f.buf, '\n')
	if len(f.buf) >= frameSize {
		w.err = w.publish(f)
	}
	return w.err
}

func (w *Writer) publish(f *file) error {
	if len(f.buf) == 0 {
		return nil
	}
	b := w.encoder.EncodeAll(f.buf, w.compressed[:0])
	w.compressed = b
	if _, err := f.data.Write(b); err != nil {
		return err
	}
	var e [entrySize]byte
	order.PutUint64(e[:], f.offset)
	order.PutUint32(e[8:], uint32(len(b)))
	order.PutUint64(e[12:], uint64(f.lo))
	order.PutUint64(e[20:], uint64(f.hi))
	order.PutUint32(e[28:], crc32.ChecksumIEEE(e[:28]))
	if _, err := f.index.Write(e[:]); err != nil {
		return err
	}
	if _, err := f.digest.Write(e[:]); err != nil {
		return err
	}
	f.offset += uint64(len(b))
	f.published += f.pending
	f.pending = 0
	f.buf = f.buf[:0]
	return nil
}

// Flush publishes all buffered rows. It does not fsync.
func (w *Writer) Flush() error {
	for _, f := range w.files {
		if w.err != nil {
			break
		}
		w.err = w.publish(f)
	}
	return w.err
}

// Close seals the directory only after all files have closed successfully.
func (w *Writer) Close() (err error) {
	defer func() {
		if err != nil {
			err = errors.Join(err, MarkIncomplete(w.dir))
		}
		err = errors.Join(err, w.lock.Close())
	}()
	if err := w.finish(false); err != nil {
		return err
	}
	manifest := map[string]seal{}
	for signal, f := range w.files {
		manifest[signal] = seal{int64(f.offset), fmt.Sprintf("%x", f.digest.Sum(nil))}
	}
	b, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	path := filepath.Join(w.dir, manifestFile)
	tmp, err := os.OpenFile(path+".tmp", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

// Abort leaves published rows available and reports cleanup failures.
// The caller already has any error returned by Append or Flush.
func (w *Writer) Abort() error {
	return errors.Join(w.finish(true), MarkIncomplete(w.dir), w.lock.Close())
}

func (w *Writer) finish(aborting bool) error {
	if w.encoder == nil {
		return os.ErrClosed
	}
	var err error
	if !aborting || w.err == nil {
		err = w.Flush()
	}
	for _, f := range w.files {
		// Sync once at seal, never per export or frame.
		if !aborting && err == nil {
			err = errors.Join(f.data.Sync(), f.index.Sync())
		}
		err = errors.Join(err, f.data.Close(), f.index.Close())
	}
	err = errors.Join(err, w.encoder.Close())
	w.encoder = nil
	w.err = os.ErrClosed
	return err
}
