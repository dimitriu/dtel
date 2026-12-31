package notices

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"
)

type failingWriter struct {
	err  error
	full bool
}

func (w failingWriter) Write(p []byte) (int, error) {
	if w.full {
		return len(p), w.err
	}
	return 0, w.err
}

type shortWriter struct{}

func (shortWriter) Write(p []byte) (int, error) {
	return len(p) - 1, nil
}

func TestWriteMatchesEmbeddedFile(t *testing.T) {
	want, err := os.ReadFile("notices.txt")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Write(&out); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("Write produced %d bytes, embedded file has %d", out.Len(), len(want))
	}
}

func TestWriteRejectsReturnedError(t *testing.T) {
	sentinel := errors.New("sentinel write failure")
	for _, full := range []bool{false, true} {
		err := Write(failingWriter{err: sentinel, full: full})
		if !errors.Is(err, sentinel) {
			t.Fatalf("full write %t: got %v, want sentinel", full, err)
		}
	}
}

func TestWriteRejectsShortWrite(t *testing.T) {
	if err := Write(shortWriter{}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("got %v, want io.ErrShortWrite", err)
	}
}
