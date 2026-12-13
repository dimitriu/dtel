//go:build ignore

// Build release archives with the same tar and gzip encoders on every host.
package main

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"io"
	"log"
	"os"
	"strings"
)

func main() {
	log.SetFlags(0)
	gz := gzip.NewWriter(os.Stdout)
	tw := tar.NewWriter(gz)
	for _, name := range os.Args[1:] {
		if err := add(tw, name); err != nil {
			log.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		log.Fatal(err)
	}
}

func add(tw *tar.Writer, name string) (err error) {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	mode := int64(0644)
	if name == "dtel" || strings.HasSuffix(name, ".sh") || strings.Contains(name, "/hooks/") {
		mode = 0755
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode, Size: info.Size(), Format: tar.FormatUSTAR}); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}
