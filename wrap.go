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
	"strings"
	"syscall"
	"time"

	"dtel/internal/otlp"
	"dtel/telemetry"
)

// The child gets a fresh destination. Signal-specific settings take
// precedence over the generic ones in SDKs, so remove those overrides.
func childEnv(endpoint, dir, id string) []string {
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "DTEL_ID", "DTEL_DIR", "DTEL_ENDPOINT", "DTEL_PARENT_ID":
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
	return append(env, "DTEL_ID="+id, "DTEL_DIR="+dir, "DTEL_ENDPOINT="+endpoint,
		"OTEL_EXPORTER_OTLP_ENDPOINT="+endpoint, "OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf")
}

func wrap(ctx context.Context, dir string, args []string, in io.Reader, out io.Writer) error {
	var uid [16]byte
	if _, err := rand.Read(uid[:]); err != nil {
		return err
	}
	id := hex.EncodeToString(uid[:])
	if dir == "" {
		store := os.Getenv("DTEL_STORE")
		if store == "" {
			store = os.TempDir()
		}
		dir = filepath.Join(store, id)
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer ln.Close()
	w, err := telemetry.Create(dir)
	if err != nil {
		return err
	}
	endpoint := "http://" + ln.Addr().String()
	receiver := otlp.New(w)
	server := &http.Server{Handler: receiver, ReadTimeout: 10 * time.Second, IdleTimeout: 15 * time.Second, MaxHeaderBytes: 32 << 10}
	served := make(chan error, 1)
	go func() { served <- server.Serve(ln) }()

	fmt.Fprintln(os.Stderr, "dtel:", dir)
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, os.Stderr
	cmd.Env = childEnv(endpoint, dir, id)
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
