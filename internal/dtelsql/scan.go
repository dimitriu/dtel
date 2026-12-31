package dtelsql

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"

	"github.com/dimitriu/dtel/internal/dtelsql/closehook"
)

// maxRowBytes caps one NDJSON line, matching dtel's own limit on one
// record: dtel telemetry/scan.go declares MaxRowBytes = 8 << 20 and
// Parse rejects any line whose length WITHOUT its line ending exceeds
// it ("expected a single UTF-8 line of at most 8 MiB"); dtel's scanner
// sizes its buffer MaxRowBytes+2 for the same reason (doc/02 sec a).
// The cap is enforced here on the read side too (card 18, decision
// D45): an over-limit line is a line-level error that fails the query
// naming file and line (GOAL.md decision 4).
const maxRowBytes = 8 << 20

// errLineTooLong is the line-level error readLine returns for a line
// over maxRowBytes. Next wraps it with the file name and line number.
var errLineTooLong = errors.New("line exceeds the 8 MiB limit (" +
	strconv.Itoa(maxRowBytes) + " bytes without the line ending, dtel MaxRowBytes)")

// errInvalidUTF8 is the line-level error for a consumed line whose
// content is not valid UTF-8 (card 23, finding 3). dtel's Parse
// rejects non-UTF-8 lines outright (dtel telemetry/scan.go:39); the
// driver must check before decoding because encoding/json silently
// replaces invalid bytes inside strings with U+FFFD, which would
// launder a malformed line into a valid-looking row.
var errInvalidUTF8 = errors.New("line content is not valid UTF-8 (dtel Parse rejects it; JSON decoding would silently replace bad bytes with U+FFFD)")

// Row is one decoded NDJSON line of a signal file.
type Row struct {
	// Line is the 1-based line number within the signal file.
	Line int
	// Value is the decoded JSON object. Numbers are json.Number, so
	// integer literals above 2^53 survive the round trip
	// (doc/00-synthesis.md sec 2.5; doc/02-saved-format.md sec c).
	Value map[string]any
}

// SignalScanner is a pull-based scanner over one signal file of a
// sealed run: each Next call decompresses and decodes the next NDJSON
// line. It is the scanning primitive the driver.Rows query path pulls
// from (card 7); ScanSignal below is the callback wrapper dtelcat
// uses.
//
// The data file is decompressed frame by frame with klauspost/compress
// using the same decoder constraints as dtel itself: concurrency 1,
// max memory 32 MiB (dtel telemetry/scan.go:170-172; doc/02 sec b).
// Lines are read with bufio.Reader, not bufio.Scanner, because rows
// can be up to 8 MiB (doc/02 sec a; doc/00 sec 2.4). The 8 MiB cap
// itself IS enforced (maxRowBytes, card 18): readLine accumulates a
// line with bounded memory and fails fast once the cap is exceeded,
// so an over-limit line is never fully allocated. A malformed or
// over-limit line fails the scan with an error naming the file and
// line (GOAL.md decision 4).
type SignalScanner struct {
	name   string // data file name, used in error messages
	signal string // dtel signal name ("log", "span", "metric") of the file
	file   *os.File
	zr     *zstd.Decoder
	br     *bufio.Reader
	lineNo int
	empty  bool // signal not present in this run: Next returns io.EOF
	closed bool
	// ctx is the query context for cancellation polling INSIDE the
	// scanner (card 24, finding 11, decision D74). Nil means no
	// polling: cmd/dtelcat and direct scanner users keep the unpolled
	// behavior. Conn.execute sets it for query paths. The polls sit
	// between scanner fragments (readLine, drainLine) and between
	// skipped lines (the Next loop), so one Next call can no longer
	// skip an arbitrary number of blank lines or drain a huge
	// over-limit record without observing cancellation.
	ctx context.Context
}

// Scan opens a pull-based scanner over one signal ("log", "span" or
// "metric") of the run.
//
// The manifest is consulted BEFORE the data file is opened (card 23,
// finding 4): a signal the manifest does not list scans as zero rows
// even when a stale file sits in the directory - dtel creates files
// lazily per signal, so an unlisted signal is empty (decision D9) and
// its file, if any, is not part of the seal. A listed signal whose
// file is missing or unreadable is a damaged run and an error, and so
// is a listed file whose compressed length differs from the seal's
// "bytes" (card 34, R2: checked by Stat before the decoder is built).
func (r *Run) Scan(signal string) (*SignalScanner, error) {
	name, ok := signalFiles[signal]
	if !ok {
		return nil, fmt.Errorf("dtelsql: unknown signal %q (expected log, span or metric)", signal)
	}
	s := &SignalScanner{name: name, signal: signal}
	// Card 23, finding 4: membership before opening. An unlisted
	// signal is empty per D9 without touching the file system, so a
	// stale unlisted file cannot supply rows from outside the seal.
	if !r.sealed(signal) {
		s.empty = true
		return s, nil
	}
	path := filepath.Join(r.dir, name)
	f, err := os.Open(path)
	if err != nil {
		// A listed signal whose data file is missing or unreadable
		// is a damaged run (decision D9).
		return nil, fmt.Errorf("dtelsql: scan %s: %w", name, err)
	}
	// Card 34 (R2, ISSUE 19): Stat the opened file BEFORE decoder
	// construction and compare its compressed length against the
	// manifest seal, so a stale seal (a copied directory whose data
	// file changed after manifest.json was written) fails here naming
	// signal, file, expected and actual sizes instead of reading
	// silently. Unlisted files stay unopened (membership above), Ping
	// validates structure only (OpenRun never Stats data files), and
	// an ordinary LIMIT 0 keeps its no-open behavior (execute returns
	// before this Scan). Limits, kept explicit: the writer hashes
	// INDEX bytes and CRCs index entries, not signal payloads
	// (dtel telemetry/store.go), so an equal-size valid recompression
	// with equal counts still passes - the sealed directory is assumed
	// immutable, and provenance is never inferred from index_sha256.
	// The full reader stays independent of .idx (decision 6); if
	// indexed reads are ever added, the index must be validated before
	// skipping any frame, with dtel's full-scan fallback on missing or
	// hash-mismatched sidecars (dtel telemetry/read.go).
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("dtelsql: scan %s: %w", name, err)
	}
	if want := r.manifest[signal].Bytes; info.Size() != want {
		f.Close()
		return nil, fmt.Errorf("dtelsql: scan %s: seal mismatch for signal %q: manifest.json declares %d bytes but the file has %d bytes (a stale or damaged seal; the sealed directory is assumed immutable)", name, signal, want, info.Size())
	}
	zr, err := zstd.NewReader(f,
		zstd.WithDecoderConcurrency(1),
		zstd.WithDecoderMaxMemory(32<<20),
	)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("dtelsql: scan %s: zstd decoder: %w", name, err)
	}
	s.file = f
	s.zr = zr
	s.br = bufio.NewReaderSize(zr, 64<<10)
	return s, nil
}

// Name returns the data file name the scanner reads, for error
// messages.
func (s *SignalScanner) Name() string { return s.name }

// pollCtx returns the query context's error if it has been canceled.
// Same select-on-Done pattern as rows.go pollCtx (avoids the mutex
// inside cancelCtx.Err() on the hot path); a nil ctx means no polling.
func (s *SignalScanner) pollCtx() error {
	if s.ctx == nil {
		return nil
	}
	select {
	case <-s.ctx.Done():
		return s.ctx.Err()
	default:
		return nil
	}
}

// testScannerHook and testDrainHook are test-only hooks (card 24,
// finding 11, decision D74), the scanner-level companions of rows.go
// testScanHook (D37). When non-nil they are called immediately BEFORE
// each scanner-level cancellation poll: testScannerHook before the
// per-line poll at the top of the Next loop and before each
// between-fragment poll in readLine, testDrainHook before each
// per-fragment poll in drainLine. Tests use them to cancel the query
// context at a deterministic point INSIDE a single scanner.Next call -
// during blank-line skipping, mid-line fragment accumulation or an
// over-limit drain - which no between-Next cancellation point can
// reach, without sleeps or timing. They are nil in production (one
// predictable nil-check branch per poll point) and must stay nil
// outside tests; no test runs in parallel, so the plain variables are
// race-free.
var testScannerHook func()
var testDrainHook func()

// isCtxError reports whether err is a context cancellation or deadline
// error, so the scanner can propagate those unwrapped (preserving
// errors.Is identity through Rows.Err, D29) instead of wrapping them
// as read errors.
func isCtxError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// Next returns the next decoded row, skipping blank lines. It returns
// io.EOF exactly at end of data and after Close.
//
// Every consumed line is validated against dtel's envelope BEFORE it
// is returned (card 23, finding 3): valid UTF-8 on the raw content,
// then - after JSON decoding - v = 1, the signal (legacy "sig"
// alias, canonical precedence) matching this file, a canonical
// decimal int64 ts, and object res/attr. Envelope failures are
// line-level errors naming file and line (GOAL.md decision 4,
// amended), so they fire even when WHERE would discard the row or
// only row_order is selected; optional and signal-specific fields
// stay lazy (D26, D32/D33), and rows past a streaming LIMIT are
// never read, so never validated (D19).
func (s *SignalScanner) Next() (Row, error) {
	row, _, err := s.nextWithRaw()
	return row, err
}

// nextWithRaw is Next plus the original raw line bytes (card 28,
// doc/13 sketch 3: "Add an internal scanner method that can also
// return the original line until the next scan. Keep the public Next
// API unchanged."). The join index build uses it to retain an owned
// copy of each validated right line. The returned slice aliases the
// scanner's read buffer and is valid only until the next call - the
// build copies it once after its budget check. The line includes its
// line ending, if any; callers measure the content with contentLen.
func (s *SignalScanner) nextWithRaw() (Row, []byte, error) {
	if s.empty || s.closed {
		return Row{}, nil, io.EOF
	}
	for {
		// Card 24 (finding 11, D74): poll once per line read, so
		// skipping an arbitrary number of blank lines observes
		// cancellation between skipped lines instead of inside one
		// uninterruptible call.
		if testScannerHook != nil {
			testScannerHook()
		}
		if err := s.pollCtx(); err != nil {
			return Row{}, nil, err
		}
		line, err := s.readLine()
		if err != nil && isCtxError(err) {
			// Cancellation polled inside readLine/drainLine (between
			// fragments or during an over-limit drain): propagate it
			// unwrapped so errors.Is identity holds through Rows.Err.
			return Row{}, nil, err
		}
		if errors.Is(err, errLineTooLong) {
			// The over-limit line is a physical line: count it, then
			// fail the scan naming file and line (decision 4). readLine
			// already consumed the whole line, so the scanner stays
			// positioned at the next one, exactly as after a decode
			// error.
			s.lineNo++
			return Row{}, nil, fmt.Errorf("dtelsql: scan %s: line %d: %w", s.name, s.lineNo, err)
		}
		if err != nil && !errors.Is(err, io.EOF) {
			// Card 23, finding 12: only a clean EOF may terminate a
			// final record without a trailing newline. A non-EOF read
			// error (zstd decompression damage, an I/O failure)
			// arrives together with an unterminated final fragment;
			// fail here with file and line context instead of
			// returning the fragment as a row, which would let an
			// early LIMIT stop hide the damage. The fragment belongs
			// to the line that could not be completed.
			return Row{}, nil, fmt.Errorf("dtelsql: scan %s: line %d: reading: %w", s.name, s.lineNo+1, err)
		}
		if len(line) > 0 {
			s.lineNo++
			if len(bytes.TrimSpace(line)) > 0 {
				// Card 23, finding 3: the raw content must be valid
				// UTF-8 BEFORE decoding (see errInvalidUTF8). The
				// check covers the content without its line ending,
				// the same bytes dtel's ScanLines token holds.
				if !utf8.Valid(line[:contentLen(line)]) {
					return Row{}, nil, fmt.Errorf("dtelsql: scan %s: line %d: %w", s.name, s.lineNo, errInvalidUTF8)
				}
				row, derr := decodeRow(line)
				if derr != nil {
					return Row{}, nil, fmt.Errorf("dtelsql: scan %s: line %d: %w", s.name, s.lineNo, derr)
				}
				// Card 23, finding 3: envelope validation sits here,
				// in the scanner every consumed line passes through,
				// before any WHERE evaluation or projection.
				if verr := validateEnvelope(row, s.signal); verr != nil {
					return Row{}, nil, fmt.Errorf("dtelsql: scan %s: line %d: %w", s.name, s.lineNo, verr)
				}
				return Row{Line: s.lineNo, Value: row}, line, nil
			}
		}
		if err != nil {
			// Only io.EOF reaches here: non-EOF read errors returned
			// above (finding 12). The plain shape is kept defensively.
			if errors.Is(err, io.EOF) {
				return Row{}, nil, io.EOF
			}
			return Row{}, nil, fmt.Errorf("dtelsql: scan %s: reading: %w", s.name, err)
		}
	}
}

// readLine reads one raw line including its line ending, if any. It
// keeps decision D6's properties (no bufio.Scanner token limit below
// the cap; the final line is returned when the file ends without a
// trailing newline) while enforcing maxRowBytes with bounded memory:
// accumulation stops as soon as the raw bytes exceed maxRowBytes+2
// (content plus a possible "\r\n"), which guarantees the content is
// over the cap, and the rest of the line is drained without being
// retained. A complete line whose content (measured like dtel
// measures it, contentLen) exceeds maxRowBytes also fails. It returns
// errLineTooLong for an over-limit line, io.EOF together with the
// final line when the file ends without a trailing newline, io.EOF
// alone at end of data, or the read error itself.
func (s *SignalScanner) readLine() ([]byte, error) {
	var line []byte
	for {
		frag, err := s.br.ReadSlice('\n')
		complete := !errors.Is(err, bufio.ErrBufferFull)
		if !complete && len(line)+len(frag) > maxRowBytes+2 {
			// Mid-line and already over the cap even in the best
			// case ("\r\n" ending): fail without allocating the
			// rest, but drain it so the scanner stays positioned
			// at the next line. A cancellation observed during the
			// drain (card 24, finding 11) is returned instead of
			// the over-limit error.
			if derr := s.drainLine(); derr != nil {
				return nil, derr
			}
			return nil, errLineTooLong
		}
		line = append(line, frag...)
		if !complete {
			// Card 24 (finding 11, D74): poll between scanner
			// fragments. One line can span many 64 KiB buffer
			// fragments without returning to the caller, and
			// cancellation must be observed between them, not only
			// between lines.
			if testScannerHook != nil {
				testScannerHook()
			}
			if perr := s.pollCtx(); perr != nil {
				return nil, perr
			}
			continue
		}
		if contentLen(line) > maxRowBytes {
			return nil, errLineTooLong
		}
		if errors.Is(err, io.EOF) && len(line) == 0 {
			return nil, io.EOF
		}
		return line, err
	}
}

// drainLine reads and discards the rest of the current line (after
// readLine stopped accumulating an over-limit line) so the scanner
// stays positioned at the next line. Constant memory. Card 24 (finding
// 11, D74): it polls the query context between drained fragments and
// returns the context error if cancellation arrives mid-drain,
// otherwise nil.
func (s *SignalScanner) drainLine() error {
	for {
		if testDrainHook != nil {
			testDrainHook()
		}
		if err := s.pollCtx(); err != nil {
			return err
		}
		_, err := s.br.ReadSlice('\n')
		if !errors.Is(err, bufio.ErrBufferFull) {
			return nil
		}
	}
}

// contentLen measures a raw line the way dtel measures it for
// MaxRowBytes: without the line ending - a trailing "\n" and a
// trailing "\r" are dropped, matching bufio.ScanLines' dropCR in
// dtel's own scanner (dtel telemetry/scan.go:176-179,39).
func contentLen(line []byte) int {
	n := len(line)
	if n > 0 && line[n-1] == '\n' {
		n--
	}
	if n > 0 && line[n-1] == '\r' {
		n--
	}
	return n
}

// Close releases the scanner's resources. It is idempotent.
//
// Card 36 (R7): a close failure is returned to the caller instead of
// being discarded - every completion path (Rows input completion,
// ScanSignal, CountSignal) propagates it. The test-only closehook
// injection (internal/closehook) lets tests simulate a failing closer
// after the real close ran; a real close error always wins over the
// injected one. OnClose is a plain in-process variable; its
// environment-variable activation is build-tag gated
// (//go:build testhooks, doc/07 D153) and absent from default builds.
func (s *SignalScanner) Close() error {
	if s.closed {
		return nil
	}
	s.closed = true
	if s.zr != nil {
		s.zr.Close()
	}
	var err error
	if s.file != nil {
		err = s.file.Close()
	}
	if hook := closehook.OnClose; hook != nil && err == nil {
		err = hook(s.name)
	}
	return err
}

// ScanSignal decodes every row of one signal ("log", "span" or
// "metric") in append order and calls yield for each row. It is the
// callback wrapper over Scan used by cmd/dtelcat.
//
// Card 36 (R7): the close error is checked and returned on every exit
// path - previously a deferred Close discarded it, so a close failure
// after a clean EOF was invisible (CountSignal already checked it).
// On the error paths the primary error is preserved and the close
// failure rides along joined, never replacing it.
//
// Review 3 R8 (doc-18 ISSUE 31): the close now happens in ONE defer
// over a NAMED return error, joining a non-nil close error to the
// primary error when present (errors.Join). Card 36's explicit returns
// lost deterministic cleanup when a caller recovered from a panic in
// yield - the scanner and its open data file stayed open until garbage
// collection. The defer runs during the panic unwind, so cleanup is
// deterministic on every path; the panic itself propagates (ScanSignal
// does not recover inside).
func (r *Run) ScanSignal(signal string, yield func(Row) error) (err error) {
	s, serr := r.Scan(signal)
	if serr != nil {
		return serr
	}
	defer func() {
		if cerr := s.Close(); cerr != nil {
			if err != nil {
				err = errors.Join(err, cerr)
			} else {
				err = cerr
			}
		}
	}()
	for {
		row, nextErr := s.Next()
		if errors.Is(nextErr, io.EOF) {
			return nil
		}
		if nextErr != nil {
			return nextErr
		}
		if yerr := yield(row); yerr != nil {
			return yerr
		}
	}
}

// CountSignal scans every row of one signal ("log", "span" or
// "metric") through the sealed reader and returns the row count. It
// is the narrow context-aware helper cmd/dtel-sql's assert command
// uses to reconcile report.json's per-signal counts against the
// actual capture (card 31, doc/15-sql-cli-proposal.md sketch 2:
// "Reuse the reader's context-aware path, adding a narrow helper if
// needed").
//
// The count goes through the exact same scanner a query uses, so the
// card 23 rules apply unchanged: manifest membership is consulted
// BEFORE the data file is opened (an unlisted signal counts zero rows
// even when a stale file sits in the directory), a listed signal
// whose file is missing or unreadable is an error, every consumed
// line passes envelope validation (UTF-8, v=1, signal match,
// canonical decimal int64 ts, object res/attr) naming file and line,
// and a non-EOF read error fails the scan even on an unterminated
// final fragment - so a corrupt tail beyond a query's LIMIT
// invalidates the count even when the query alone would succeed.
// The query context is handed to the scanner, which polls it between
// fragments and between lines exactly like the query path; ctx is
// also checked once after the scan. No signal-specific field is
// converted: only the envelope is validated, so unused fields never
// fail the count ("do not force conversion of unused signal fields").
// Rows are counted, not distinct metric names or any other
// deduplication. Close errors are checked and returned.
func (r *Run) CountSignal(ctx context.Context, signal string) (int64, error) {
	s, err := r.Scan(signal)
	if err != nil {
		return 0, err
	}
	// Hand the context to the scanner so it polls between fragments
	// and between skipped lines, exactly like Conn.execute does for
	// query paths (card 24, finding 11, decision D74).
	s.ctx = ctx
	var n int64
	for {
		_, err := s.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return n, errors.Join(err, s.Close())
		}
		n++
	}
	if err := s.Close(); err != nil {
		return n, err
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return n, err
		}
	}
	return n, nil
}

// decodeRow decodes one NDJSON line into a JSON object with
// json.Number preserved, and rejects trailing garbage or a second
// JSON value on the same line.
func decodeRow(line []byte) (map[string]any, error) {
	d := json.NewDecoder(bytes.NewReader(line))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	var extra any
	if err := d.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("multiple JSON values on one line")
		}
		return nil, fmt.Errorf("trailing data after JSON value: %w", err)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected a JSON object, got %s", jsonType(v))
	}
	return obj, nil
}

// jsonType names the JSON type of a decoded value for error messages.
func jsonType(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case json.Number:
		return "number"
	case string:
		return "string"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return "value"
	}
}

// validateEnvelope checks one decoded line against dtel's envelope
// (card 23, finding 3; dtel telemetry/scan.go Parse, whose validation
// semantics are matched exactly): v must be the JSON number 1, the
// signal - resolved through the shared aliasField lookup with the
// legacy "sig" alias and canonical-key precedence (finding 7) - must
// match the signal of the file being scanned, ts must be a canonical
// decimal int64 string (strconv.ParseInt round-trip: no leading
// zeros, no plus sign, negatives allowed), and res and attr must be
// JSON objects. These are line-level errors that fail the query
// naming file and line before any WHERE evaluation or projection
// (GOAL.md decision 4, amended). Everything else - optional and
// signal-specific fields - stays lazy (D26, D32/D33). Checks run in
// the fixed order below; a line with several violations reports the
// first.
func validateEnvelope(value map[string]any, wantSignal string) error {
	// Signal first: dtel surfaces wrong-typed string fields before
	// its combined v/signal/res/attr check.
	raw, ok := aliasField(value, "signal", "sig")
	if !ok {
		return fmt.Errorf("envelope: field %q is missing (nor its legacy alias %q), expected the string %q", "signal", "sig", wantSignal)
	}
	if raw == nil {
		// An explicitly null canonical key does NOT fall back to the
		// alias: dtel's fields["signal"] is non-nil for JSON null, so
		// no fallback happens and the resolved empty signal fails the
		// membership check.
		return fmt.Errorf("envelope: field %q is null, expected the string %q (an explicit null does not fall back to %q)", "signal", wantSignal, "sig")
	}
	sig, ok := raw.(string)
	if !ok {
		return fmt.Errorf("envelope: field %q is %s, expected the string %q", "signal", jsonType(raw), wantSignal)
	}
	if sig != wantSignal {
		// The file match subsumes dtel's signal-membership check:
		// wantSignal is always one of log/span/metric.
		return fmt.Errorf("envelope: signal %q does not match this file (expected %q)", sig, wantSignal)
	}
	v, ok := value["v"]
	if !ok {
		return fmt.Errorf("envelope: field %q is missing, expected the JSON number 1", "v")
	}
	if n, isNum := v.(json.Number); !isNum || n.String() != "1" {
		// dtel compares the raw JSON bytes of v to "1", so 1.0,
		// 1e0, "1" and true all fail; the decoded json.Number
		// literal is equivalent.
		return fmt.Errorf("envelope: field %q is %s, expected the JSON number 1", "v", envelopeValue(v))
	}
	for _, field := range []string{"res", "attr"} {
		raw, ok := value[field]
		if !ok {
			return fmt.Errorf("envelope: field %q is missing, expected a JSON object", field)
		}
		// dtel checks the raw value bytes for a "{" prefix; a decoded
		// JSON object is the equivalent condition (null, arrays and
		// scalars all fail both).
		if _, ok := raw.(map[string]any); !ok {
			return fmt.Errorf("envelope: field %q is %s, expected a JSON object", field, jsonType(raw))
		}
	}
	ts, ok := value["ts"]
	if !ok {
		return fmt.Errorf("envelope: field %q is missing, expected a canonical decimal int64 string", "ts")
	}
	stamp, ok := ts.(string)
	if !ok {
		return fmt.Errorf("envelope: field %q is %s, expected a decimal string", "ts", jsonType(ts))
	}
	n, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || strconv.FormatInt(n, 10) != stamp {
		// Same round-trip dtel's Parse applies: "01", "+1", "-0",
		// out-of-range and non-numeric strings all fail.
		return fmt.Errorf("envelope: field %q is %q, expected a canonical decimal int64 string (no leading zeros, no plus sign)", "ts", stamp)
	}
	return nil
}

// envelopeValue describes a decoded JSON value for envelope error
// messages: a json.Number shows its literal, anything else its type.
func envelopeValue(v any) string {
	if n, ok := v.(json.Number); ok {
		return n.String()
	}
	return jsonType(v)
}
