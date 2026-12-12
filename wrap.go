package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"dtel/internal/otlp"
	"dtel/telemetry"
)

// The child gets a fresh destination. Signal-specific settings take
// precedence over the generic ones in SDKs, so remove those overrides.
func (o *options) childEnv(endpoint, dir, id string) []string {
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "DTEL_STORE", "DTEL_DEBUG", "DTEL_HELP", "DTEL_ID", "DTEL_DIR", "DTEL_ENDPOINT", "DTEL_PARENT_ID":
			continue
		}
		if suffix, ok := strings.CutPrefix(key, "OTEL_EXPORTER_OTLP_"); ok {
			for _, sig := range []string{"LOGS_", "METRICS_", "TRACES_"} {
				suffix = strings.TrimPrefix(suffix, sig)
			}
			switch suffix {
			case "ENDPOINT", "PROTOCOL", "HEADERS", "CERTIFICATE", "CLIENT_KEY", "CLIENT_CERTIFICATE", "INSECURE":
				continue
			}
		}
		env = append(env, entry)
	}
	if parent := os.Getenv("DTEL_ID"); parent != "" {
		env = append(env, "DTEL_PARENT_ID="+parent)
	}
	if o.store != "" {
		env = append(env, "DTEL_STORE="+filepath.Dir(dir))
	}
	return append(env, "DTEL_DEBUG="+strconv.FormatBool(o.debug), "DTEL_ID="+id, "DTEL_DIR="+dir, "DTEL_ENDPOINT="+endpoint,
		"OTEL_EXPORTER_OTLP_ENDPOINT="+endpoint, "OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf")
}

// A store is always a parent directory. Only the wrapper and write allocate IDs.
func (o *options) createRun() (string, *telemetry.Writer, error) {
	store := o.store
	if store == "" {
		store = os.TempDir()
	}
	root, err := filepath.Abs(store)
	if err != nil {
		return "", nil, err
	}
	if err = os.MkdirAll(root, 0700); err != nil {
		return "", nil, err
	}
	var uid [16]byte
	rand.Read(uid[:])
	dir := filepath.Join(root, hex.EncodeToString(uid[:]))
	w, err := telemetry.Create(dir)
	if err != nil {
		return "", nil, err
	}
	fmt.Fprintln(o.stderr, "dtel:", dir)
	return dir, w, nil
}

func (o *options) wrap(ctx context.Context, in io.Reader, out io.Writer) error {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer ln.Close()
	dir, w, err := o.createRun()
	if err != nil {
		return err
	}
	endpoint := "http://" + ln.Addr().String()
	receiver := otlp.New(w)
	server := &http.Server{Handler: receiver, ReadTimeout: 10 * time.Second, IdleTimeout: 15 * time.Second, MaxHeaderBytes: 32 << 10}
	served := make(chan error, 1)
	go func() { served <- server.Serve(ln) }()

	cmd := exec.CommandContext(ctx, o.program[0], o.program[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, os.Stderr
	cmd.Env = o.childEnv(endpoint, dir, filepath.Base(dir))
	childErr := waitForChild(cmd)

	// Stop admission only after the child has had a chance to flush its SDK.
	drain, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	shutdownErr := server.Shutdown(drain)
	if shutdownErr != nil {
		server.Close()
	}
	serveErr := <-served
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	captureErr := errors.Join(serveErr, shutdownErr)
	if n := receiver.Finish(); n > 0 {
		captureErr = errors.Join(captureErr, fmt.Errorf("%d rejected requests", n))
	}
	if captureErr == nil {
		captureErr = w.Close()
	} else {
		captureErr = errors.Join(captureErr, w.Abort())
	}
	if childErr != nil {
		if captureErr != nil {
			fmt.Fprintln(os.Stderr, "dtel:", captureErr)
		}
		return childErr
	}
	return captureErr
}

func waitForChild(cmd *exec.Cmd) error {
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case sig := <-signals:
		cmd.Process.Signal(sig)
	}
	select {
	case err := <-done:
		return err
	case <-signals:
	case <-time.After(5 * time.Second):
	}
	cmd.Process.Kill()
	return <-done
}
