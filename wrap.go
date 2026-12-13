package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/dimitriu/dtel/internal/otlp"
	"github.com/dimitriu/dtel/telemetry"
)

// The child gets a fresh destination. Signal-specific settings take
// precedence over the generic ones in SDKs, so remove those overrides.
// Reset dtel defaults too, so hooks cannot silently read a different run.
func (o *options) childEnv(endpoint, dir, id string) []string {
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if o.configEnv[key] {
			continue
		}
		switch key {
		case "DTEL_BIN", "DTEL_EXIT_CODE", "DTEL_ID", "DTEL_DIR", "DTEL_ENDPOINT", "DTEL_PARENT_ID":
			continue
		}
		if suffix, ok := strings.CutPrefix(key, "OTEL_EXPORTER_OTLP_"); ok {
			for _, prefix := range []string{"LOGS_", "METRICS_", "TRACES_"} {
				suffix = strings.TrimPrefix(suffix, prefix)
			}
			switch suffix {
			case "ENDPOINT", "PROTOCOL", "COMPRESSION", "HEADERS", "CERTIFICATE", "CLIENT_KEY", "CLIENT_CERTIFICATE", "INSECURE":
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
	root, err := filepath.Abs(cmp.Or(o.store, defaultStore))
	if err != nil {
		return "", nil, err
	}
	if err = os.MkdirAll(root, 0700); err != nil {
		return "", nil, err
	}
	var uid [16]byte
	if _, err = rand.Read(uid[:]); err != nil {
		return "", nil, err
	}
	dir := filepath.Join(root, hex.EncodeToString(uid[:]))
	w, err := telemetry.Create(dir)
	if err != nil {
		return "", nil, err
	}
	o.diag.Print(dir)
	return dir, w, nil
}

func wrap(ctx context.Context, o *options, in io.Reader, out io.Writer, signals <-chan os.Signal) (result error) {
	o.debugf("wrapping %q", o.program[0])
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer func() {
		// Serve closes the listener itself once it takes ownership.
		if err := ln.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			result = errors.Join(result, err)
		}
	}()
	dir, w, err := o.createRun()
	if err != nil {
		return err
	}
	r := newReport(dir)
	endpoint := "http://" + ln.Addr().String()
	receiver := otlp.New(w)
	var raw *os.File
	digest := sha256.New()
	if o.preserve {
		raw, err = os.OpenFile(filepath.Join(dir, "requests.otlp"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			err = r.seal(w, err)
			return r.finish(err, o.reportFile)
		}
		receiver.Originals = io.MultiWriter(raw, digest)
	}
	s := supervisor{hooks: o.hooks, hookTimeout: o.hookTimeout, stderr: o.diag.Writer(), signals: signals}
	if err := s.watch(bin, dir); err != nil {
		if raw != nil {
			err = errors.Join(err, raw.Close())
		}
		return r.finish(r.seal(w, err), o.reportFile)
	}
	server := &http.Server{Handler: receiver, ReadHeaderTimeout: time.Second, ReadTimeout: 10 * time.Second, IdleTimeout: 15 * time.Second, MaxHeaderBytes: 32 << 10}
	served := make(chan error, 1)
	go func() { served <- server.Serve(ln) }()

	cmd := exec.CommandContext(ctx, o.program[0], o.program[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, o.diag.Writer()
	cmd.Env = append(o.childEnv(endpoint, dir, filepath.Base(dir)), "DTEL_BIN="+bin)
	started := time.Now()
	var childErr error
	var concurrent *hook
	hookErr := s.waitHook(s.startHook("pre-start", cmd.Env))
	if hookErr == nil && s.interruption == nil {
		childErr = s.waitForChild(cmd, func() { concurrent = s.startHook("after-start", cmd.Env) })
	}
	elapsed := time.Since(started)

	if cmd.ProcessState != nil {
		env := append(cmd.Env, "DTEL_EXIT_CODE="+strconv.Itoa(exitCode(childErr)))
		hookErr = s.waitHook(s.startHook("after-exit", env))
	}
	captureErr := drainReceiver(ctx, server, served)
	rejected, retained, receiverErr := receiver.Finish()
	r.Rejected = rejected
	captureErr = errors.Join(captureErr, receiverErr)
	if raw != nil {
		if receiverErr != nil {
			// Remove a torn or uncommitted request from the replay stream.
			captureErr = errors.Join(captureErr, raw.Truncate(retained))
		}
		if captureErr == nil {
			captureErr = raw.Sync()
		}
		captureErr = errors.Join(captureErr, raw.Close())
		if captureErr == nil {
			r.OTLPDigest = fmt.Sprintf("%x", digest.Sum(nil))
		}
	}
	status := "not-started"
	if cmd.ProcessState != nil {
		code := exitCode(childErr)
		status = strconv.Itoa(code)
		r.Exit = &code
	} else {
		captureErr = errors.Join(captureErr, errors.New("program did not start"))
	}
	captureErr = r.seal(w, captureErr)
	s.recordPendingSignal()
	hookErr = errors.Join(hookErr, s.waitHook(concurrent))
	r.HookFailed = hookErr != nil
	supervisionErr := s.close()
	r.SupervisionFailed = supervisionErr != nil
	s.recordPendingSignal()
	if sig, ok := errors.AsType[interrupted](s.interruption); ok {
		r.InterruptedBy = int(sig)
	}
	captureErr = errors.Join(r.finish(captureErr, o.reportFile), hookErr, supervisionErr)
	o.diag.Printf("exit=%s elapsed=%s logs=%d spans=%d metrics=%d rejected=%d",
		status, elapsed.Round(time.Millisecond), r.Logs, r.Spans, r.Metrics, r.Rejected)
	if childErr != nil {
		if captureErr != nil {
			o.diag.Print(captureErr)
		}
		return childErr
	}
	s.recordPendingSignal()
	return errors.Join(captureErr, s.interruption)
}

// Stop admission after the child and after-exit hook have flushed their SDKs.
func drainReceiver(ctx context.Context, server *http.Server, served <-chan error) error {
	drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	shutdownErr := server.Shutdown(drain)
	if shutdownErr != nil {
		shutdownErr = errors.Join(fmt.Errorf("draining exports: %w", shutdownErr), server.Close())
	}
	serveErr := <-served
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	return errors.Join(serveErr, shutdownErr)
}
