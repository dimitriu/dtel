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
func (o *options) childEnv(endpoint, dir, id string) []string {
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "DTEL_PRESERVE_OTLP", "DTEL_BIN", "DTEL_HOOKS", "DTEL_HOOK_TIMEOUT", "DTEL_EXIT_CODE", "DTEL_REPORT_FILE", "DTEL_STORE", "DTEL_DEBUG", "DTEL_HELP", "DTEL_VERSION", "DTEL_SUBMIT_ENDPOINT", "DTEL_ID", "DTEL_DIR", "DTEL_ENDPOINT", "DTEL_PARENT_ID":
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
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT)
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
	server := &http.Server{Handler: receiver, ReadHeaderTimeout: time.Second, ReadTimeout: 10 * time.Second, IdleTimeout: 15 * time.Second, MaxHeaderBytes: 32 << 10}
	served := make(chan error, 1)
	go func() { served <- server.Serve(ln) }()

	cmd := exec.CommandContext(ctx, o.program[0], o.program[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, os.Stderr
	cmd.Env = append(o.childEnv(endpoint, dir, filepath.Base(dir)), "DTEL_BIN="+bin)
	started := time.Now()
	var childErr error
	var concurrent *hook
	hookErr := o.startHook("pre-start", cmd.Env).wait(o.hookTimeout, signals)
	if hookErr == nil {
		childErr = waitForChild(cmd, signals, func() { concurrent = o.startHook("after-start", cmd.Env) })
	}
	elapsed := time.Since(started)

	if cmd.ProcessState != nil {
		env := append(cmd.Env, "DTEL_EXIT_CODE="+strconv.Itoa(exitCode(childErr)))
		hookErr = o.startHook("after-exit", env).wait(o.hookTimeout, signals)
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
	hookErr = errors.Join(hookErr, concurrent.wait(o.hookTimeout, signals))
	r.HookFailed = hookErr != nil
	captureErr = errors.Join(r.finish(captureErr, o.reportFile), hookErr)
	fmt.Fprintf(o.stderr, "dtel: exit=%s elapsed=%s logs=%d spans=%d metrics=%d rejected=%d\n",
		status, elapsed.Round(time.Millisecond), r.Logs, r.Spans, r.Metrics, r.Rejected)
	if childErr != nil {
		if captureErr != nil {
			fmt.Fprintln(os.Stderr, "dtel:", captureErr)
		}
		return childErr
	}
	return captureErr
}

func waitForChild(cmd *exec.Cmd, signals <-chan os.Signal, started func()) error {
	// Keep terminal job control for interactive commands. Give CI workloads
	// their own process group so cancellation reaches descendants too.
	info, err := os.Stdin.Stat()
	null, _ := os.Stat(os.DevNull)
	group := err == nil && (info.Mode()&os.ModeCharDevice == 0 || (null != nil && os.SameFile(info, null)))
	if group {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	select {
	case sig := <-signals:
		return interrupted(sig.(syscall.Signal))
	default:
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	started()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	send := func(sig syscall.Signal) {
		if group {
			_ = syscall.Kill(-cmd.Process.Pid, sig)
		} else {
			_ = cmd.Process.Signal(sig)
		}
	}
	select {
	case err := <-done:
		return err
	case received := <-signals:
		send(received.(syscall.Signal))
	}
	select {
	case err := <-done:
		if group {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return err
	case <-signals:
	case <-time.After(5 * time.Second):
	}
	send(syscall.SIGKILL)
	return <-done
}
