package main

import (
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
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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
		switch key {
		case "DTEL_PRESERVE_OTLP", "DTEL_BIN", "DTEL_HOOKS", "DTEL_HOOK_TIMEOUT", "DTEL_EXIT_CODE",
			"DTEL_REPORT_FILE", "DTEL_STORE", "DTEL_DEBUG", "DTEL_HELP", "DTEL_VERSION",
			"DTEL_SUBMIT_ENDPOINT", "DTEL_ID", "DTEL_DIR", "DTEL_ENDPOINT", "DTEL_PARENT_ID",
			"DTEL_INPUT", "DTEL_RUN_ID", "DTEL_REGEXP", "DTEL_SIGNAL", "DTEL_SERVICE", "DTEL_TRACE",
			"DTEL_FROM", "DTEL_TO", "DTEL_LIMIT", "DTEL_FOLLOW", "DTEL_IDLE_TIMEOUT", "DTEL_FORMAT",
			"DTEL_FIELDS", "DTEL_TRACEPARENT":
			continue
		}
		if suffix, ok := strings.CutPrefix(key, "OTEL_EXPORTER_OTLP_"); ok {
			for _, prefix := range []string{"LOGS_", "METRICS_", "TRACES_"} {
				suffix = strings.TrimPrefix(suffix, prefix)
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
		store = defaultStore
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
	// Keep handling termination until the receiver, hooks and reports are finished.
	signals := make(chan os.Signal, 2)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGQUIT)
	if !signal.Ignored(syscall.SIGHUP) {
		signal.Notify(signals, syscall.SIGHUP)
	}
	defer signal.Stop(signals)
	o.debugf("wrapping %q", o.program[0])
	bin, err := os.Executable()
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer ln.Close()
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
	s := supervisor{options: o, signals: signals}
	if err := s.watch(bin, dir); err != nil {
		if raw != nil {
			raw.Close()
		}
		return r.finish(r.seal(w, err), o.reportFile)
	}
	server := &http.Server{Handler: receiver, ReadHeaderTimeout: time.Second, ReadTimeout: 10 * time.Second, IdleTimeout: 15 * time.Second, MaxHeaderBytes: 32 << 10}
	served := make(chan error, 1)
	go func() { served <- server.Serve(ln) }()

	cmd := exec.CommandContext(ctx, o.program[0], o.program[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, os.Stderr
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
	rejected, retained, storageErr := receiver.Finish()
	r.Rejected = rejected
	if n := rejected; n > 0 {
		captureErr = errors.Join(captureErr, fmt.Errorf("%d rejected requests", n))
	}
	if raw != nil {
		if storageErr != nil {
			// Remove a torn or uncommitted request from the replay stream.
			captureErr = errors.Join(captureErr, storageErr, raw.Truncate(retained))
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
	captureErr = errors.Join(r.finish(captureErr, o.reportFile), hookErr, s.close())
	fmt.Fprintf(o.stderr, "dtel: exit=%s elapsed=%s logs=%d spans=%d metrics=%d rejected=%d\n",
		status, elapsed.Round(time.Millisecond), r.Logs, r.Spans, r.Metrics, r.Rejected)
	if childErr != nil {
		if captureErr != nil {
			fmt.Fprintln(os.Stderr, "dtel:", captureErr)
		}
		return childErr
	}
	s.recordPendingSignal()
	return errors.Join(captureErr, s.interruption)
}

// A signal received during drain, seal or report publication belongs to
// dtel. Leave a second signal queued so it can force a pending hook to stop.
func (s *supervisor) recordPendingSignal() {
	if s.interruption != nil {
		return
	}
	select {
	case sig := <-s.signals:
		s.interruption = interrupted(sig.(syscall.Signal))
	default:
	}
}

func (s *supervisor) waitForChild(cmd *exec.Cmd, started func()) error {
	// Redirecting stdin does not detach a controlling terminal. Keep its
	// foreground group so a command can still read /dev/tty.
	tty, err := os.OpenFile("/dev/tty", os.O_RDONLY|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	group := err != nil
	if group {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	} else {
		tty.Close()
	}
	select {
	case sig := <-s.signals:
		return interrupted(sig.(syscall.Signal))
	default:
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	target := cmd.Process.Pid
	if group {
		target = -target
	}
	s.track(target, true)
	defer s.track(target, false)
	started()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err
	case received := <-s.signals:
		sig := received.(syscall.Signal)
		if group {
			_ = syscall.Kill(target, sig)
		} else if sig != syscall.SIGINT && sig != syscall.SIGQUIT {
			// The terminal already delivers Ctrl+C and Ctrl+\ to the group.
			_ = cmd.Process.Signal(sig)
		}
	}

	// Give the entire group one grace period. A shell can exit well
	// before a descendant finishes flushing its last batch.
	deadline := time.After(5 * time.Second)
	select {
	case err := <-done:
		for group && syscall.Kill(target, 0) == nil {
			select {
			case <-time.After(25 * time.Millisecond):
				continue
			case <-s.signals:
			case <-deadline:
			}
			_ = syscall.Kill(target, syscall.SIGKILL)
			break
		}
		return err
	case <-s.signals:
	case <-deadline:
	}
	if group {
		_ = syscall.Kill(target, syscall.SIGKILL)
	} else {
		_ = cmd.Process.Kill()
	}
	return <-done
}
