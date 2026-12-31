package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/dimitriu/dtel/internal/otlp"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	logs "go.opentelemetry.io/proto/otlp/logs/v1"
	metrics "go.opentelemetry.io/proto/otlp/metrics/v1"
	resource "go.opentelemetry.io/proto/otlp/resource/v1"
	trace "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const row = `{"v":1,"ts":"1704067200000000001","signal":"log","service":"pay","trace_id":"abcdef0123456789abcdef0123456789","body":"a,\"b\"\nc","res":{},"attr":{"k":true},"id":9007199254740993,"nil":null}`
const span = `{"v":1,"ts":"1704067200000000002","signal":"span","service":"auth","res":{},"attr":{}}`

// TestMain reuses the test executable as dtel. Only the child calls main,
// so os.Exit, signals and process-wide environment changes stay isolated.
func TestMain(m *testing.M) {
	if os.Getenv("DTEL_TEST_ROLE") == "cli" || os.Args[0] == watcherName {
		// Set both dispositions across exec without relying on the shell's
		// handling of ignored signals, which varies across platforms.
		if os.Getenv("DTEL_TEST_IGNORE_SIGNALS") == "1" {
			if err := os.Unsetenv("DTEL_TEST_IGNORE_SIGNALS"); err != nil {
				panic(err)
			}
			signal.Ignore(syscall.SIGHUP, os.Interrupt)
			if err := syscall.Exec(os.Args[0], os.Args, os.Environ()); err != nil {
				panic(err)
			}
		}
		if err := os.Unsetenv("DTEL_TEST_ROLE"); err != nil {
			panic(err)
		}
		// A Go panic and a CLI error both exit 2. Capture runtime failures
		// separately, including panics in receiver goroutines.
		if path := os.Getenv("DTEL_TEST_CRASH"); path != "" {
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				panic(err)
			}
			if err := debug.SetCrashOutput(f, debug.CrashOptions{}); err != nil {
				panic(err)
			}
			if err := f.Close(); err != nil {
				panic(err)
			}
		}
		// Hold the export open until Go has delivered TERM to all subscribers,
		// including the wrapper. Sending the signal alone does not ensure this.
		if path := os.Getenv("DTEL_TEST_TERM_ACK"); path != "" && os.Args[0] != watcherName {
			term := make(chan os.Signal, 1)
			signal.Notify(term, syscall.SIGTERM)
			go func() {
				<-term
				signal.Stop(term)
				if err := os.WriteFile(path, nil, 0600); err != nil {
					panic(err)
				}
			}()
		}
		// Limit only this CLI subprocess. The kernel fails actual writes
		// past the limit without filling the machine's disk.
		if os.Getenv("DTEL_TEST_SMALL_DISK") == "1" {
			signal.Ignore(syscall.SIGXFSZ)
			var limit syscall.Rlimit
			if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
				panic(err)
			}
			limit.Cur = 256 << 10
			if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
				panic(err)
			}
		}
		main()
		if os.Args[0] == watcherName && os.Getenv("DTEL_TEST_WATCHER_FAILURE") == "1" {
			os.Exit(1)
		}
		os.Exit(0)
	}
	// A background shell can start the test runner with INT ignored.
	// Give its subprocesses normal signal dispositions. TestIgnoredSignals
	// sets up the ignored case explicitly in its own child.
	for _, sig := range []os.Signal{os.Interrupt, syscall.SIGHUP} {
		if signal.Ignored(sig) {
			signal.Notify(make(chan os.Signal, 1), sig)
		}
	}
	os.Exit(m.Run())
}

type cli struct {
	t      testing.TB
	env    map[string]string
	stdout *os.File // optional descriptor for pipe and write failure tests
}

type result struct {
	out, diag string
	code      int
}

func newCLI(t testing.TB) cli {
	t.Helper()
	crash := filepath.Join(t.TempDir(), "crash")
	must(t, os.WriteFile(crash, nil, 0600))
	t.Cleanup(func() {
		data, err := os.ReadFile(crash)
		must(t, err)
		if len(data) != 0 {
			t.Errorf("dtel crashed:\n%s", data)
		}
	})
	return cli{t: t, env: map[string]string{"DTEL_STORE": t.TempDir(), "DTEL_TEST_CRASH": crash}}
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func closeForTest(t testing.TB, closer io.Closer) {
	t.Helper()
	if err := closer.Close(); err != nil {
		t.Errorf("close %T: %v", closer, err)
	}
}

func (c cli) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.WaitDelay = time.Second
	// Model a CI job even when go test itself has a controlling terminal.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "DTEL_") && !strings.HasPrefix(entry, "OTEL_") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	for k, v := range c.env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	// Avoid the race detector's one second sleep for every CLI invocation.
	cmd.Env = append(cmd.Env, "DTEL_TEST_ROLE=cli", "GORACE="+os.Getenv("GORACE")+" atexit_sleep_ms=0")
	return cmd
}

func (c cli) run(input string, args ...string) result {
	c.t.Helper()
	timeout := 15 * time.Second
	if _, ok := c.t.(*testing.B); ok {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(c.t.Context(), timeout)
	defer cancel()
	cmd := c.command(ctx, args...)
	var out, diag bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(input), &out, &diag
	if c.stdout != nil {
		cmd.Stdout = c.stdout
	}
	if err := cmd.Run(); err != nil {
		if _, ok := errors.AsType[*exec.ExitError](err); !ok || ctx.Err() != nil {
			c.t.Fatalf("dtel %q: %v %s", args, err, diag.String())
		}
	}
	return result{out.String(), diag.String(), cmd.ProcessState.ExitCode()}
}

func (c cli) check(code int, input string, args ...string) result {
	c.t.Helper()
	r := c.run(input, args...)
	if r.code != code {
		c.t.Fatalf("dtel %q: exit %d, want %d: %s", args, r.code, code, r.diag)
	}
	return r
}

func (c cli) fails(reason, input string, args ...string) {
	c.t.Helper()
	if r := c.check(2, input, args...); !strings.Contains(r.diag, reason) {
		c.t.Fatalf("dtel %q: want %q in %q", args, reason, r.diag)
	}
}

func (c cli) want(input, want string, args ...string) {
	c.t.Helper()
	if got := c.check(0, input, args...).out; got != want {
		c.t.Fatalf("dtel %q: got %d bytes starting %.200q, want %d starting %.200q", args, len(got), got, len(want), want)
	}
}

func runPath(t testing.TB, r result) string {
	t.Helper()
	first, _, _ := strings.Cut(r.diag, "\n")
	dir := strings.TrimPrefix(first, "dtel: ")
	id, err := hex.DecodeString(filepath.Base(dir))
	if !filepath.IsAbs(dir) || err != nil || len(id) != 16 {
		t.Fatalf("missing run path: %q", r.diag)
	}
	return dir
}

func (c cli) write(input string, args ...string) string {
	c.t.Helper()
	r := c.check(0, input, append([]string{"write"}, args...)...)
	if r.out != "" {
		c.t.Fatalf("write stdout: %q", r.out)
	}
	return runPath(c.t, r)
}

func TestReadme(t *testing.T) {
	for _, code := range []int{0, 17} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			t.Parallel()
			c := newCLI(t)
			c.env["DTEL_ID"] = "parent"
			c.env["DTEL_TEST_EXIT"] = strconv.Itoa(code)
			c.env["OTEL_EXPORTER_OTLP_HEADERS"] = "secret"
			c.env["OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"] = "https://example.invalid"
			c.env["OTEL_EXPORTER_OTLP_COMPRESSION"] = "zstd"
			c.env["OTEL_EXPORTER_OTLP_TRACES_COMPRESSION"] = "zstd"
			c.env["OTEL_EXPORTER_OTLP_METRICS_HEADERS"] = "secret"
			c.env["OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"] = "grpc"
			r := c.check(code, "", "--", os.Args[0], "-test.run=^TestProducer$")
			if r.out != "workload stdout\n" || !strings.Contains(r.diag, fmt.Sprintf("exit=%d elapsed=", code)) ||
				!strings.Contains(r.diag, "logs=1 spans=1 metrics=2 rejected=0") {
				t.Fatalf("%+v", r)
			}
			dir := runPath(t, r)
			if filepath.Dir(dir) != c.env["DTEL_STORE"] {
				t.Fatal(dir)
			}
			if got := c.check(0, "", "ERROR").out; !strings.Contains(got, "charge") {
				t.Fatal(got)
			}
			const timings = "service,name,duration_ns\ncheckout,charge,5\n"
			spans := c.check(0, "", "--signal", "span").out
			c.want(spans, timings, "csv", "--fields", "service,name,duration_ns", "-")
			c.want("", timings, "csv", "--signal", "span", "--fields", "service,name,duration_ns", dir)
			c.want("", timings, "--signal", "span", "csv", "--fields", "service,name,duration_ns")
			c.want("", "signal,ts,service,body,status,duration_ns,val\nlog,12,checkout,hello,\"\",\"\",\"\"\nspan,15,checkout,\"\",ERROR,5,\"\"\nmetric,16,checkout,\"\",\"\",\"\",9007199254740993\nmetric,17,checkout,\"\",\"\",\"\",0.5\n",
				"csv", "-f", dir, "--fields", "signal,ts,service,body,status,duration_ns,val")
			c.want("", "", "--signal", "metric", "--from", "10m")
			if got := c.check(0, "", "--signal", "metric", "--from", "1970-01-01T00:00:00.000000016Z", "--to", "1970-01-01T00:00:00.000000017Z").out; !strings.Contains(got, "9007199254740993") || strings.Contains(got, "0.5") {
				t.Fatal(got)
			}
		})
	}
}

// The wrapped workload runs in a separate process with the real OTLP environment.
func TestProducer(t *testing.T) {
	code, err := strconv.Atoi(os.Getenv("DTEL_TEST_EXIT"))
	if err != nil {
		t.Skip("only run as the wrapped workload")
	}
	produce(t)
	_, err = fmt.Println("workload stdout")
	must(t, err)
	os.Exit(code)
}

func produce(t *testing.T) {
	endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	if !strings.HasPrefix(endpoint, "http://127.0.0.1:") || os.Getenv("DTEL_ENDPOINT") != endpoint ||
		os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL") != "http/protobuf" || os.Getenv("DTEL_PARENT_ID") != "parent" ||
		os.Getenv("DTEL_ID") != filepath.Base(os.Getenv("DTEL_DIR")) {
		t.Fatal("missing execution context")
	}
	for _, key := range []string{"OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_HEADERS", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL",
		"OTEL_EXPORTER_OTLP_COMPRESSION", "OTEL_EXPORTER_OTLP_TRACES_COMPRESSION"} {
		if _, ok := os.LookupEnv(key); ok {
			t.Fatalf("inherited %s", key)
		}
	}
	str := func(s string) *common.AnyValue {
		return &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: s}}
	}
	res := &resource.Resource{Attributes: []*common.KeyValue{{Key: "service.name", Value: str("checkout")}}}
	log := &logs.LogRecord{TimeUnixNano: 12, Body: str("hello")}
	span := &trace.Span{TraceId: bytes.Repeat([]byte{1}, 16), SpanId: bytes.Repeat([]byte{2}, 8), Name: "charge", StartTimeUnixNano: 10, EndTimeUnixNano: 15, Status: &trace.Status{Code: trace.Status_STATUS_CODE_ERROR}}
	point := &metrics.NumberDataPoint{TimeUnixNano: 16, Value: &metrics.NumberDataPoint_AsInt{AsInt: 9007199254740993}}
	ratio := &metrics.NumberDataPoint{TimeUnixNano: 17, Value: &metrics.NumberDataPoint_AsDouble{AsDouble: 0.5}}
	metric := &metrics.Metric{Name: "orders", Data: &metrics.Metric_Gauge{Gauge: &metrics.Gauge{DataPoints: []*metrics.NumberDataPoint{point, ratio}}}}
	requests := map[string]proto.Message{
		"logs":    &logs.LogsData{ResourceLogs: []*logs.ResourceLogs{{Resource: res, ScopeLogs: []*logs.ScopeLogs{{LogRecords: []*logs.LogRecord{log}}}}}},
		"traces":  &trace.TracesData{ResourceSpans: []*trace.ResourceSpans{{Resource: res, ScopeSpans: []*trace.ScopeSpans{{Spans: []*trace.Span{span}}}}}},
		"metrics": &metrics.MetricsData{ResourceMetrics: []*metrics.ResourceMetrics{{Resource: res, ScopeMetrics: []*metrics.ScopeMetrics{{Metrics: []*metrics.Metric{metric}}}}}},
	}
	for path, message := range requests {
		body, err := proto.Marshal(message)
		must(t, err)
		var encoding string
		if path == "traces" {
			body, encoding = compressed(t, body), "gzip"
		}
		if status := post(t, endpoint, "/v1/"+path, protobuf, encoding, body); status != 200 {
			t.Fatal(path, status)
		}
	}
	if os.Getenv("DTEL_TEST_REJECT") == "2" {
		if got := post(t, endpoint, "/"+strings.Repeat("x", 108)+"hidden?secret", protobuf, "", nil); got != 404 {
			t.Fatal(got)
		}
	}
	if os.Getenv("DTEL_TEST_REJECT") != "" {
		if status := post(t, endpoint, "/v1/logs", protobuf, "", []byte{0xff}); status != 400 {
			t.Fatal(status)
		}
	}
}

const protobuf = "application/x-protobuf"

func compressed(t *testing.T, data []byte) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, err := gz.Write(data)
	must(t, err)
	must(t, gz.Close())
	return buf.Bytes()
}

func post(t *testing.T, endpoint, path, typ, encoding string, body []byte) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+path, bytes.NewReader(body))
	must(t, err)
	req.Header.Set("Content-Type", typ)
	req.Header.Set("Content-Encoding", encoding)
	resp, err := http.DefaultClient.Do(req)
	must(t, err)
	reply, err := io.ReadAll(resp.Body)
	must(t, errors.Join(err, resp.Body.Close()))
	wantType := protobuf
	if typ == "application/json" {
		wantType = typ
		if !json.Valid(reply) || !bytes.Contains(reply, []byte(`"code":3`)) {
			t.Fatalf("invalid JSON status: %q", reply)
		}
	}
	if (resp.StatusCode == 200) != (len(reply) == 0) || resp.Header.Get("Content-Type") != wantType {
		t.Fatalf("%s: %s, unexpected response %q", path, resp.Status, reply)
	}
	return resp.StatusCode
}

// Keep a wrapped command alive on stdin while the test uses its actual
// receiver. Closing the pipe lets dtel finalize the run before we read it.
func (c cli) capture(t *testing.T, send func(dir, endpoint string) int) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := c.command(ctx, "--", "/bin/sh", "-c", `printf '%s\n' "$DTEL_DIR" "$DTEL_ENDPOINT"; read -r line || :`)
	var diag bytes.Buffer
	cmd.Stderr = &diag
	in, err := cmd.StdinPipe()
	must(t, err)
	out, err := cmd.StdoutPipe()
	must(t, err)
	startCLI(t, cmd)
	var want int
	defer func() {
		if err := in.Close(); err != nil {
			t.Error(err)
		}
		err := cmd.Wait()
		if !t.Failed() && (ctx.Err() != nil || cmd.ProcessState.ExitCode() != want) {
			t.Fatalf("capture: %v, want exit %d: %s", err, want, diag.String())
		}
	}()
	scanner := bufio.NewScanner(out)
	next := func() string {
		if !scanner.Scan() {
			t.Fatalf("missing capture context: %v", scanner.Err())
		}
		return scanner.Text()
	}
	dir, endpoint := next(), next()
	want = send(dir, endpoint)
	return dir
}

// resource_logs -> scope_logs -> log_records -> observed_time_unix_nano.
func observed(at byte) []byte {
	return []byte{0x0a, 13, 0x12, 11, 0x12, 9, 0x59, at, 0, 0, 0, 0, 0, 0, 0}
}

// Hold a decoder slot after the server asks for the body.
func pendingExport(t *testing.T, endpoint string) func() {
	t.Helper()
	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(endpoint, "http://"), time.Second)
	must(t, err)
	t.Cleanup(func() {
		if conn != nil {
			closeForTest(t, conn)
		}
	})
	must(t, conn.SetDeadline(time.Now().Add(9*time.Second)))
	body := observed(3)
	_, err = fmt.Fprintf(conn, "POST /v1/logs HTTP/1.1\r\nHost: localhost\r\nContent-Type: %s\r\nContent-Length: %d\r\nExpect: 100-continue\r\n\r\n", protobuf, len(body))
	must(t, err)
	reader := bufio.NewReader(conn)
	check := func(status int) {
		t.Helper()
		resp, err := http.ReadResponse(reader, nil)
		must(t, err)
		must(t, resp.Body.Close())
		if resp.StatusCode != status {
			t.Fatalf("got %s, want %d", resp.Status, status)
		}
	}
	check(100)
	return func() {
		_, err := conn.Write(body)
		must(t, err)
		check(200)
		must(t, conn.Close())
		conn = nil
	}
}

func TestReceiverConcurrency(t *testing.T) {
	c := newCLI(t)
	for _, overload := range []bool{false, true} {
		dir := c.capture(t, func(_, endpoint string) int {
			var finish [4]func()
			for i := range finish {
				finish[i] = pendingExport(t, endpoint)
			}
			if overload {
				if got := post(t, endpoint, "/v1/logs", protobuf, "", observed(4)); got != 503 {
					t.Fatalf("sustained overload: HTTP %d", got)
				}
			} else {
				// Send the fifth export before releasing any bodies.
				conn, err := net.DialTimeout("tcp", strings.TrimPrefix(endpoint, "http://"), time.Second)
				must(t, err)
				defer closeForTest(t, conn)
				req, err := http.NewRequestWithContext(t.Context(), "POST", endpoint+"/v1/logs", bytes.NewReader(observed(4)))
				must(t, err)
				req.Header.Set("Content-Type", protobuf)
				must(t, req.Write(conn))
				must(t, conn.SetReadDeadline(time.Now().Add(100*time.Millisecond)))
				reader := bufio.NewReader(conn)
				if _, err := reader.Peek(1); !os.IsTimeout(err) {
					t.Fatalf("fifth export did not wait: %v", err)
				}
				finish[0]()
				must(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
				resp, err := http.ReadResponse(reader, req)
				must(t, err)
				must(t, resp.Body.Close())
				if resp.StatusCode != 200 {
					t.Fatal(resp.Status)
				}
			}
			for i, release := range finish {
				if overload || i != 0 {
					release()
				}
			}
			if overload {
				return 2
			}
			return 0
		})
		if overload {
			if r := c.check(2, "", "report", dir); !strings.Contains(r.out, `"rejected_requests":1`) || !strings.Contains(r.out, `"logs":4`) {
				t.Fatal(r)
			}
		} else if r := c.check(0, "", "report", dir); !strings.Contains(r.out, `"logs":5`) || !strings.Contains(r.out, `"rejected_requests":0`) {
			t.Fatal(r)
		}
	}
}

func TestCancelledExport(t *testing.T) {
	c := newCLI(t)
	c.capture(t, func(_, endpoint string) int {
		var finish [4]func()
		for i := range finish {
			finish[i] = pendingExport(t, endpoint)
		}
		conn, err := net.DialTimeout("tcp", strings.TrimPrefix(endpoint, "http://"), time.Second)
		must(t, err)
		defer closeForTest(t, conn)
		must(t, conn.SetDeadline(time.Now().Add(4*time.Second)))
		// Half-close an empty export while it waits for a slot. The
		// server sees EOF but we can still read its protobuf status.
		_, err = fmt.Fprintf(conn, "POST /v1/logs HTTP/1.1\r\nHost: localhost\r\nContent-Type: %s\r\nContent-Length: 0\r\n\r\n", protobuf)
		must(t, err)
		must(t, conn.(*net.TCPConn).CloseWrite())
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		must(t, err)
		body, err := io.ReadAll(resp.Body)
		must(t, errors.Join(err, resp.Body.Close()))
		if resp.StatusCode != 408 || !bytes.HasPrefix(body, []byte{8, 1}) {
			t.Fatalf("expected CANCELLED, got HTTP %d %x", resp.StatusCode, body)
		}
		for _, send := range finish {
			send()
		}
		return 2
	})
}

func TestOTLPIdentifiers(t *testing.T) {
	c := newCLI(t)
	traceID := bytes.Repeat([]byte{0xab}, 16)
	spanID := bytes.Repeat([]byte{0xcd}, 8)
	good := &logs.LogRecord{TraceId: traceID, SpanId: spanID, TimeUnixNano: 1}
	dir := c.capture(t, func(_, endpoint string) int {
		for _, bad := range []*logs.LogRecord{{TraceId: traceID[:3]}, {SpanId: traceID}} {
			if got := post(t, endpoint, "/v1/logs", protobuf, "", logRequest(t, good, bad)); got != 400 {
				t.Fatal("invalid log ID", got)
			}
		}
		for _, bad := range []*trace.Span{
			{TraceId: traceID}, {SpanId: spanID},
			{TraceId: traceID, SpanId: spanID, ParentSpanId: spanID[:1]},
			{TraceId: make([]byte, 16), SpanId: spanID},
			{TraceId: traceID, SpanId: make([]byte, 8)},
		} {
			spans := &trace.TracesData{ResourceSpans: []*trace.ResourceSpans{{ScopeSpans: []*trace.ScopeSpans{{Spans: []*trace.Span{bad}}}}}}
			body, err := proto.Marshal(spans)
			must(t, err)
			if got := post(t, endpoint, "/v1/traces", protobuf, "", body); got != 400 {
				t.Fatal("invalid span IDs", got)
			}
		}
		if got := post(t, endpoint, "/v1/logs", protobuf, "", logRequest(t, good)); got != 200 {
			t.Fatal("valid log", got)
		}
		return 2
	})
	r := c.check(2, "", "csv", "--fields", "trace_id,span_id", dir)
	if r.out != "trace_id,span_id\n"+hex.EncodeToString(traceID)+","+hex.EncodeToString(spanID)+"\n" {
		t.Fatal(r)
	}
}

func TestOptionalZeroIDs(t *testing.T) {
	c := newCLI(t)
	const id = "abcdef0123456789abcdef0123456789"
	logsJSON := `{"resourceLogs":[{"scopeLogs":[{"logRecords":[
		{"traceId":"` + id + `","spanId":"0000000000000000","timeUnixNano":"1"},
		{"traceId":"00000000000000000000000000000000","timeUnixNano":"2"}]}]}]}`
	traceID, err := hex.DecodeString(id)
	must(t, err)
	dir := c.capture(t, func(_, endpoint string) int {
		body := logRequest(t, &logs.LogRecord{TraceId: traceID, SpanId: make([]byte, 8), TimeUnixNano: 1},
			&logs.LogRecord{TraceId: make([]byte, 16), TimeUnixNano: 2})
		if got := post(t, endpoint, "/v1/logs", protobuf, "", body); got != 200 {
			t.Fatal("optional IDs rejected a log batch", got)
		}
		return 0
	})
	for _, run := range []string{dir, c.write(logsJSON, "--format", "otlp-json")} {
		c.want("", "ts,trace_id,span_id\n1,"+id+",\"\"\n2,\"\",\"\"\n", "csv", "--fields", "ts,trace_id,span_id", run)
	}
	spans := `{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"` + id + `","spanId":"1234567890abcdef","parentSpanId":"0000000000000000"}]}]}]}`
	dir = c.write(spans, "--format", "otlp-json")
	c.want("", "parent_id\n\"\"\n", "csv", "--fields", "parent_id", dir)
}

func TestOversizedUpload(t *testing.T) {
	c := newCLI(t)
	c.capture(t, func(_, endpoint string) int {
		for _, chunked := range []bool{false, true} {
			// Some clients finish sending before they look for a response.
			conn, err := net.DialTimeout("tcp", strings.TrimPrefix(endpoint, "http://"), time.Second)
			must(t, err)
			defer closeForTest(t, conn)
			must(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
			req, err := http.NewRequestWithContext(t.Context(), "POST", endpoint+"/v1/logs", bytes.NewReader(make([]byte, 5<<20)))
			must(t, err)
			req.Header.Set("Content-Type", protobuf)
			if chunked {
				req.ContentLength = -1
			}
			must(t, req.Write(conn))
			resp, err := http.ReadResponse(bufio.NewReader(conn), req)
			must(t, err)
			must(t, resp.Body.Close())
			if resp.StatusCode != 413 {
				t.Fatal(resp.Status)
			}
		}
		return 2
	})
}

func TestFailedSeal(t *testing.T) {
	c := newCLI(t)
	dir := c.capture(t, func(dir, endpoint string) int {
		if post(t, endpoint, "/v1/logs", protobuf, "", observed(3)) != 200 {
			t.Fatal("export failed")
		}
		must(t, os.Mkdir(filepath.Join(dir, "manifest.json.tmp"), 0700))
		return 2
	})
	readFile(t, dir, "incomplete")
	if _, err := os.Stat(filepath.Join(dir, "manifest.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("manifest after failed close: %v", err)
	}
	if r := c.check(2, "", "report", dir); !strings.Contains(r.out, `"capture":"incomplete"`) {
		t.Fatal(r)
	}
}

func TestRequests(t *testing.T) {
	c := newCLI(t)
	wire := observed(42)
	large := make([]byte, 4<<20+1)
	dir := c.capture(t, func(_, endpoint string) int {
		for _, tc := range []struct {
			path, typ, encoding string
			body                []byte
			status              int
		}{
			{"/v1/logs", protobuf, "identity", wire, 200},
			{"/v1/metrics", protobuf, "", nil, 200},
			{"/v1/logs", "application/json", "", wire, 415},
			{"/v1/logs", protobuf + "; malformed", "", wire, 415},
			{"/v1/logs", protobuf, "other", wire, 415},
			{"/v1/logs", protobuf, "gzip", wire, 400},
			{"/v1/logs", protobuf, "gzip", compressed(t, large), 413},
			{"/v1/logs", protobuf, "", append(wire, 0xff), 400},
			{"/v1/logs", protobuf, "", large, 413},
			{"/missing", protobuf, "", wire, 404},
		} {
			if got := post(t, endpoint, tc.path, tc.typ, tc.encoding, tc.body); got != tc.status {
				t.Fatalf("%s %s: got %d, want %d", tc.path, tc.encoding, got, tc.status)
			}
		}
		return 2
	})
	if r := c.check(2, "", "report", dir); !strings.Contains(r.out, `"rejected_requests":8`) {
		t.Fatal(r)
	}
	if r := c.check(2, "", "csv", "--fields", "ts,ts_source", dir); r.out != "ts,ts_source\n42,observed\n" {
		t.Fatal(r)
	}
}

func TestMisroutedExports(t *testing.T) {
	c := newCLI(t)
	dir := c.capture(t, func(_, endpoint string) int {
		for _, path := range []string{"/", "/v1/logs/"} {
			if got := post(t, endpoint, path, protobuf, "", observed(2)); got != 404 {
				t.Fatalf("POST %s: %d", path, got)
			}
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, endpoint+"/v1/logs", bytes.NewReader(observed(2)))
		must(t, err)
		req.Header.Set("Content-Type", protobuf)
		resp, err := http.DefaultClient.Do(req)
		must(t, err)
		must(t, resp.Body.Close())
		if resp.StatusCode != 405 {
			t.Fatal(resp.Status)
		}
		return 2
	})
	r := c.check(2, "", "report", dir)
	if !strings.Contains(r.out, `"rejected_requests":3`) || !strings.Contains(r.out, `"capture":"incomplete"`) {
		t.Fatal(r)
	}
}

func TestMetrics(t *testing.T) {
	c := newCLI(t)
	sum := &metrics.Sum{IsMonotonic: true, AggregationTemporality: metrics.AggregationTemporality_AGGREGATION_TEMPORALITY_DELTA,
		DataPoints: []*metrics.NumberDataPoint{
			{TimeUnixNano: 2, StartTimeUnixNano: 1, Value: &metrics.NumberDataPoint_AsDouble{AsDouble: 0.5}},
			{TimeUnixNano: 3, Value: &metrics.NumberDataPoint_AsInt{AsInt: 0}},
		}}
	hist := &metrics.Histogram{DataPoints: []*metrics.HistogramDataPoint{{TimeUnixNano: 4, Count: 3, ExplicitBounds: []float64{1}, BucketCounts: []uint64{1, 2}}}}
	exp := &metrics.ExponentialHistogram{DataPoints: []*metrics.ExponentialHistogramDataPoint{{TimeUnixNano: 5, Count: 1, ZeroCount: 1}}}
	summary := &metrics.Summary{DataPoints: []*metrics.SummaryDataPoint{{TimeUnixNano: 6, Count: 2, Sum: 4.5}}}
	example := &metrics.Exemplar{TimeUnixNano: 10, TraceId: bytes.Repeat([]byte{0xab}, 16), SpanId: bytes.Repeat([]byte{0xcd}, 8), Value: &metrics.Exemplar_AsInt{AsInt: 9007199254740993}}
	sum.DataPoints[0].Exemplars = []*metrics.Exemplar{example}
	hist.DataPoints[0].Exemplars = []*metrics.Exemplar{example}
	ms := []*metrics.Metric{
		{Name: "a", Data: &metrics.Metric_Sum{Sum: sum}},
		{Name: "b", Data: &metrics.Metric_Histogram{Histogram: hist}},
		{Name: "c", Data: &metrics.Metric_ExponentialHistogram{ExponentialHistogram: exp}},
		{Name: "d", Data: &metrics.Metric_Summary{Summary: summary}},
	}
	data := &metrics.MetricsData{ResourceMetrics: []*metrics.ResourceMetrics{{ScopeMetrics: []*metrics.ScopeMetrics{{Metrics: ms}}}}}
	dir := c.capture(t, func(_, endpoint string) int {
		body, err := proto.Marshal(data)
		must(t, err)
		if got := post(t, endpoint, "/v1/metrics", protobuf, "", body); got != 200 {
			t.Fatal(got)
		}
		// A malformed final metric must reject the entire second batch.
		data.ResourceMetrics[0].ScopeMetrics[0].Metrics = append(ms, &metrics.Metric{Name: "missing data"})
		body, err = proto.Marshal(data)
		must(t, err)
		if got := post(t, endpoint, "/v1/metrics", protobuf, "", body); got != 400 {
			t.Fatal(got)
		}
		return 2
	})
	rows := strings.Split(strings.TrimSpace(c.check(2, "", "slice", dir).out), "\n")
	if len(rows) != 5 {
		t.Fatalf("got %d metric rows, want 5", len(rows))
	}
	for i, want := range []string{"sum", "sum", "histogram", "exponential_histogram", "summary"} {
		var r map[string]any
		must(t, json.Unmarshal([]byte(rows[i]), &r))
		if r["kind"] != want || r["ts"] != strconv.Itoa(i+2) {
			t.Fatal(r)
		}
		if i == 0 || i == 2 {
			var m struct {
				Exemplars []struct {
					Trace string `json:"trace_id"`
					Span  string `json:"span_id"`
					Value string `json:"val"`
				}
			}
			must(t, json.Unmarshal([]byte(rows[i]), &m))
			if len(m.Exemplars) != 1 || m.Exemplars[0].Trace != strings.Repeat("ab", 16) || m.Exemplars[0].Span != strings.Repeat("cd", 8) || m.Exemplars[0].Value != "9007199254740993" {
				t.Fatalf("lost exemplar: %s", rows[i])
			}
			if strings.Count(rows[i], `"exemplars"`) != 1 {
				t.Fatal("duplicate exemplars")
			}
		}
		if i >= 2 && r[want] == nil {
			t.Fatalf("missing distribution %v", r)
		}
		if i == 0 && (r["val"] != 0.5 || r["temporality"] != "delta" || r["monotonic"] != true || r["start_ts"] != "1") {
			t.Fatal(r)
		}
		if i == 1 && r["val"] != "0" {
			t.Fatal(r)
		}
	}
}

func logRequest(t *testing.T, records ...*logs.LogRecord) []byte {
	t.Helper()
	data, err := proto.Marshal(&logs.LogsData{ResourceLogs: []*logs.ResourceLogs{{ScopeLogs: []*logs.ScopeLogs{{LogRecords: records}}}}})
	must(t, err)
	return data
}

func TestReceiverLimits(t *testing.T) {
	c := newCLI(t)
	dir := c.capture(t, func(_, endpoint string) int {
		for _, path := range []string{"/", "/v1/logs", "/v1/traces", "/v1/metrics"} {
			for _, method := range []string{"GET", "HEAD", "OPTIONS"} {
				req, err := http.NewRequestWithContext(t.Context(), method, endpoint+path, nil)
				must(t, err)
				resp, err := http.DefaultClient.Do(req)
				must(t, err)
				must(t, resp.Body.Close())
				if resp.StatusCode != 405 || resp.Header.Get("Allow") != "POST" {
					t.Fatal(method, path, resp.Status, resp.Header)
				}
			}
		}
		for _, enc := range []string{"GZIP", "x-gzip"} {
			if got := post(t, endpoint, "/v1/logs", protobuf, enc, compressed(t, observed(3))); got != 200 {
				t.Fatal(got)
			}
		}
		return 0
	})
	c.want("", "ts\n3\n3\n", "csv", "--fields", "ts", dir)
	rows := make([]*logs.LogRecord, 50001)
	for i := range rows {
		rows[i] = &logs.LogRecord{TimeUnixNano: 1}
	}
	dir = c.capture(t, func(_, endpoint string) int {
		// A malformed final row must reject the entire batch, even when
		// the original protobuf fits comfortably within the body limit.
		for _, bad := range []*logs.LogRecord{
			{TimeUnixNano: 1 << 63},
			{Body: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: strings.Repeat("\x00", 1500000)}}},
		} {
			if got := post(t, endpoint, "/v1/logs", protobuf, "", logRequest(t, rows[0], bad)); got != 400 {
				t.Fatal(got)
			}
		}
		for _, tc := range []struct{ n, status int }{{50000, 200}, {50001, 400}} {
			if got := post(t, endpoint, "/v1/logs", protobuf, "gzip", compressed(t, logRequest(t, rows[:tc.n]...))); got != tc.status {
				t.Fatalf("%d records: HTTP %d", tc.n, got)
			}
		}
		return 2
	})
	if r := c.check(2, "", "report", dir); !strings.Contains(r.out, `"logs":50000`) {
		t.Fatal(r)
	}
}

func TestExportBudgets(t *testing.T) {
	c := newCLI(t)
	packet := func(res *resource.Resource, rows ...*logs.LogRecord) *logs.LogsData {
		return &logs.LogsData{ResourceLogs: []*logs.ResourceLogs{{Resource: res, ScopeLogs: []*logs.ScopeLogs{{LogRecords: rows}}}}}
	}
	marshal := func(m proto.Message) []byte {
		data, err := proto.Marshal(m)
		must(t, err)
		return data
	}
	dir := c.capture(t, func(_, endpoint string) int {
		send := func(body []byte, want int) {
			t.Helper()
			if got := post(t, endpoint, "/v1/logs", protobuf, "", body); got != want {
				t.Fatalf("got HTTP %d, want %d", got, want)
			}
		}

		// The root counts as one message, followed by empty ResourceLogs.
		messages := bytes.Repeat([]byte{10, 0}, 200_000)
		send(messages[:len(messages)-2], 200)
		send(messages, 400)
		keys := &common.EntityRef{IdKeys: make([]string, 200_000)}
		res := &resource.Resource{EntityRefs: []*common.EntityRef{keys}}
		send(marshal(packet(res)), 200)
		keys.DescriptionKeys = []string{"extra"}
		send(marshal(packet(res)), 400)

		// The body is message 5. Each array adds two messages, with
		// one final empty ArrayValue at depth 64.
		nested := &common.ArrayValue{}
		value := &common.AnyValue{Value: &common.AnyValue_ArrayValue{ArrayValue: nested}}
		for range 29 {
			value = &common.AnyValue{Value: &common.AnyValue_ArrayValue{ArrayValue: &common.ArrayValue{Values: []*common.AnyValue{value}}}}
		}
		deep := packet(nil, &logs.LogRecord{Body: value})
		for _, status := range []int{200, 400} {
			send(marshal(deep), status)
			data, err := protojson.Marshal(deep)
			must(t, err)
			if status == 200 {
				c.write(string(data), "--format", "otlp-json")
			} else {
				c.fails("recursion depth", string(data), "write", "--format", "otlp-json")
			}
			nested.Values = []*common.AnyValue{{}}
		}
		// A shared resource can expand past 16 MiB even in a small packet.
		payload := &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: strings.Repeat("x", 1<<20)}}
		expanded := packet(&resource.Resource{Attributes: []*common.KeyValue{{Key: "k", Value: payload}}}, make([]*logs.LogRecord, 16)...)
		send(marshal(expanded), 400)
		send(logRequest(t, &logs.LogRecord{TimeUnixNano: 1}, &logs.LogRecord{TimeUnixNano: 1 << 63}), 400)
		return 2
	})
	// Only the valid nested record can be published, including when a
	// later record in another batch fails validation.
	if r := c.check(2, "", "report", dir); !strings.Contains(r.out, `"logs":1`) || !strings.Contains(r.out, `"rejected_requests":5`) {
		t.Fatal(r)
	}
}

func TestRepeatedFields(t *testing.T) {
	c := newCLI(t)
	const limit = 200_000
	point := &metrics.ExponentialHistogramDataPoint{TimeUnixNano: 1,
		Positive: &metrics.ExponentialHistogramDataPoint_Buckets{BucketCounts: make([]uint64, limit)}}
	exp := &metrics.ExponentialHistogram{DataPoints: []*metrics.ExponentialHistogramDataPoint{point}}
	m := &metrics.Metric{Name: "sizes", Data: &metrics.Metric_ExponentialHistogram{ExponentialHistogram: exp}}
	data := &metrics.MetricsData{ResourceMetrics: []*metrics.ResourceMetrics{{ScopeMetrics: []*metrics.ScopeMetrics{{Metrics: []*metrics.Metric{m}}}}}}
	c.capture(t, func(_, endpoint string) int {
		send := func(status int) {
			t.Helper()
			body, err := proto.Marshal(data)
			must(t, err)
			if got := post(t, endpoint, "/v1/metrics", protobuf, "gzip", compressed(t, body)); got != status {
				t.Fatalf("got %d, want %d", got, status)
			}
		}
		send(200)
		point.Negative = &metrics.ExponentialHistogramDataPoint_Buckets{BucketCounts: []uint64{1}}
		send(400)
		h := &metrics.HistogramDataPoint{TimeUnixNano: 2, ExplicitBounds: make([]float64, limit/2), BucketCounts: make([]uint64, limit/2+1)}
		m.Data = &metrics.Metric_Histogram{Histogram: &metrics.Histogram{DataPoints: []*metrics.HistogramDataPoint{h}}}
		send(400)
		return 2
	})
	for _, input := range []string{
		`{"resourceMetrics":[{"scopeMetrics":[{"metrics":[{"name":"sizes","exponentialHistogram":{"dataPoints":[{"timeUnixNano":"1","positive":{"bucketCounts":[` + strings.Repeat("0,", limit) + `0]}}]}}]}]}]}`,
		`{"resourceLogs":[{"scopeLogs":[{"logRecords":[` + strings.Repeat("{},", 50_000) + `{}]}]}]}`,
		`{"resourceLogs":[` + strings.Repeat("{},", 200_000) + `{}]}`,
	} {
		if r := c.check(2, input, "write", "--format", "otlp-json"); !strings.Contains(r.diag, "limit exceeded") {
			t.Fatal(r.diag)
		}
	}
}

func TestPartialStorageFailure(t *testing.T) {
	for _, preserve := range []bool{false, true} {
		t.Run("preserve="+strconv.FormatBool(preserve), func(t *testing.T) {
			c := newCLI(t)
			c.env["DTEL_TEST_SMALL_DISK"] = "1"
			c.env["DTEL_PRESERVE_OTLP"] = strconv.FormatBool(preserve)
			large := make([]byte, 400<<10)
			_, err := rand.NewChaCha8([32]byte{}).Read(large)
			must(t, err)
			record := func(b []byte) *logs.LogRecord {
				return &logs.LogRecord{TimeUnixNano: 7, Body: &common.AnyValue{Value: &common.AnyValue_BytesValue{BytesValue: b}}}
			}
			body := logRequest(t, record(make([]byte, 64<<10)), record(large))
			dir := c.capture(t, func(_, endpoint string) int {
				if got := post(t, endpoint, "/v1/logs", protobuf, "", observed(1)); got != 200 {
					t.Fatal(got)
				}
				for range 2 {
					if got := post(t, endpoint, "/v1/logs", protobuf, "", body); got != 500 {
						t.Fatal(got)
					}
				}
				return 2
			})
			want := "ts\n1\n7\n"
			if preserve {
				want = "ts\n1\n"
				if len(readFile(t, dir, "requests.otlp")) != 5+len(observed(1)) {
					t.Fatal("torn retained request")
				}
			}
			if got := c.check(2, "", "csv", "--fields", "ts", dir); got.out != want {
				t.Fatal(got)
			}
			var report struct {
				Logs     int
				Rejected int `json:"rejected_requests"`
			}
			must(t, json.Unmarshal([]byte(c.check(2, "", "report", dir).out), &report))
			if report.Logs != strings.Count(want, "\n")-1 || report.Rejected != 2 {
				t.Fatal(report)
			}
		})
	}
}

func TestWriteFailureIsTerminal(t *testing.T) {
	for _, file := range []string{"logs.idx", "logs.ndjson.zst"} {
		t.Run(file, func(t *testing.T) {
			c := newCLI(t)
			dir := c.capture(t, func(dir, endpoint string) int {
				// Block creation, then remove the obstacle. A second request
				// must still fail once the writer has lost a batch.
				path := filepath.Join(dir, file)
				must(t, os.Mkdir(path, 0700))
				for i := range 2 {
					if got := post(t, endpoint, "/v1/logs", protobuf, "", observed(42)); got != 500 {
						t.Fatalf("attempt %d: HTTP %d", i+1, got)
					}
					if i == 0 {
						must(t, os.Remove(path))
					}
				}
				return 2
			})
			if _, err := os.Stat(filepath.Join(dir, "manifest.json")); !os.IsNotExist(err) {
				t.Fatal("sealed failed write", err)
			}
			if r := c.check(2, "", "report", dir); !strings.Contains(r.out, `"rejected_requests":2`) || !strings.Contains(r.out, `"logs":0`) {
				t.Fatal(r)
			}
		})
	}
}

// A follower outlives the capture callback and has its own deadline.
func (c cli) follower(timeout time.Duration, args ...string) *exec.Cmd {
	ctx, cancel := context.WithTimeout(c.t.Context(), timeout)
	c.t.Cleanup(cancel)
	return c.command(ctx, args...)
}

func TestFilteredFollow(t *testing.T) {
	c := newCLI(t)
	var follow *exec.Cmd
	var output bytes.Buffer
	c.capture(t, func(dir, endpoint string) int {
		follow = c.follower(5*time.Second, "stats", "--follow", "--signal", "span", "--idle-timeout", "300ms", dir)
		follow.Stdout, follow.Stderr = &output, &output
		startCLI(t, follow)
		// Keep publishing unselected frames for longer than the idle window.
		pulse := time.NewTicker(50 * time.Millisecond)
		defer pulse.Stop()
		until := time.Now().Add(800 * time.Millisecond)
		for time.Now().Before(until) {
			<-pulse.C
			if got := post(t, endpoint, "/v1/logs", protobuf, "", observed(3)); got != 200 {
				t.Fatal(got)
			}
		}
		return 0
	})
	if err := follow.Wait(); err != nil || strings.Count(output.String(), "\n") != 1 || !strings.Contains(output.String(), `"state":"complete"`) {
		t.Fatalf("filtered follow: %v, %s", err, &output)
	}
}

func TestLiveSnapshot(t *testing.T) {
	c := newCLI(t)
	sealed := c.write(span)
	c.want("", "ts\n"+`{"state":"running","logs":0,"spans":0,"metrics":0,"span_errors":0,"first_ts":null,"last_ts":null}`+"\n",
		"--", "sh", "-ec", `export DTEL_TEST_ROLE=cli
		"$DTEL_BIN" slice
		"$DTEL_BIN" csv --fields ts
		"$DTEL_BIN" stats`)
	dir := c.capture(t, func(dir, endpoint string) int {
		if got := post(t, endpoint, "/v1/logs", protobuf, "", observed(3)); got != 200 {
			t.Fatal(got)
		}
		c.want("", "ts\n3\n", "csv", "--fields", "ts", dir)
		r := c.check(0, "", `"signal"`)
		if strings.Count(r.out, "\n") != 2 || !strings.Contains(r.out, span) || !strings.Contains(r.out, `"ts":"3"`) {
			t.Fatal(r)
		}
		for _, paths := range [][]string{{dir, sealed}, {sealed, dir}} {
			c.want("", `{"state":"running","logs":1,"spans":1,"metrics":0,"span_errors":0,"first_ts":"3","last_ts":"1704067200000000002"}`+"\n",
				"-f", paths[0], "-f", paths[1], "stats")
		}
		bad := runPath(t, c.check(2, row+"\n{", "write"))
		if got := c.check(2, "", "-f", bad, "-f", dir, "stats"); !strings.Contains(got.out, `"state":"incomplete","logs":2`) {
			t.Fatal(got)
		}
		return 0
	})
	if got := c.check(0, "", "stats", dir); !strings.Contains(got.out, `"state":"complete"`) {
		t.Fatal(got)
	}
}

func TestWriteLiveRun(t *testing.T) {
	c := newCLI(t)
	dest := t.TempDir()
	path := filepath.Join(t.TempDir(), "copy.json")
	source := c.capture(t, func(dir, endpoint string) int {
		if got := post(t, endpoint, "/v1/logs", protobuf, "", observed(1)); got != 200 {
			t.Fatal(got)
		}
		r := c.check(2, "", "write", "--store", dest, "--report-file", path, dir)
		copyDir := runPath(t, r)
		var saved report
		must(t, json.Unmarshal(readFile(t, filepath.Dir(path), "copy.json"), &saved))
		if saved.Capture != "incomplete" || saved.Logs != 1 || saved.Directory != copyDir || !strings.Contains(r.diag, "still running") {
			t.Fatalf("live copy: %+v, %s", saved, r.diag)
		}
		readFile(t, copyDir, "incomplete")
		c.fails("directory is not finalized", "", "stats", copyDir)
		if got := post(t, endpoint, "/v1/logs", protobuf, "", observed(2)); got != 200 {
			t.Fatal(got)
		}
		return 0
	})
	complete := c.write("", "--store", dest, source)
	c.want("", "ts\n1\n2\n", "csv", "--fields", "ts", complete)
}

func TestAbandonedWriter(t *testing.T) {
	c := newCLI(t)
	cmd := c.follower(10*time.Second, "write")
	pipe, err := cmd.StdinPipe()
	must(t, err)
	stderr, err := cmd.StderrPipe()
	must(t, err)
	startCLI(t, cmd)
	lines := bufio.NewScanner(stderr)
	if !lines.Scan() {
		t.Fatalf("no run path: %v", lines.Err())
	}
	dir := runPath(t, result{diag: lines.Text()})
	_, err = fmt.Fprintln(pipe, row+strings.Repeat(" ", 64<<10))
	must(t, err)
	c.check(0, "", "slice", "--follow", "--limit", "1", "--idle-timeout", "2s", dir)
	if r := c.check(0, "", "stats", dir); !strings.Contains(r.out, `"state":"running","logs":1`) {
		t.Fatal(r)
	}
	must(t, cmd.Process.Kill())
	if err := cmd.Wait(); err == nil {
		t.Fatal("writer survived SIGKILL")
	}
	if r := c.check(2, "", "stats", dir); !strings.Contains(r.out, `"state":"incomplete","logs":1`) {
		t.Fatal(r)
	}
}

func TestLivePublication(t *testing.T) {
	c := newCLI(t)
	var want strings.Builder
	_, err := want.WriteString("ts\n")
	must(t, err)
	var follow *exec.Cmd
	var live bytes.Buffer
	dir := c.capture(t, func(dir, endpoint string) int {
		follow = c.follower(20*time.Second, "slice", "--follow", dir)
		follow.Stdout = &live
		startCLI(t, follow)
		for i := 1; i <= 40; i++ {
			if got := post(t, endpoint, "/v1/logs", protobuf, "", observed(byte(i))); got != 200 {
				t.Fatal(got)
			}
			_, err := fmt.Fprintln(&want, i)
			must(t, err)
			if i == 1 {
				c.want("", c.check(0, "", "slice", dir).out, "slice", "--follow", "--limit", "1", dir)
				if r := c.check(2, "", "report", dir); !strings.Contains(r.diag, "final report is unavailable") {
					t.Fatal(r)
				}
			}
			if i%4 == 0 {
				if r := c.check(0, "", "csv", "--fields", "ts", dir); r.out != want.String() {
					t.Fatal(r)
				}
			}
		}
		return 0
	})
	must(t, follow.Wait())
	c.want("", want.String(), "csv", "--fields", "ts", dir)
	c.want("", live.String(), "slice", dir)
}

// Fuzz inside the worker so the engine sees decoder coverage and panics.
// Valid batches also pass through the same slice command as the CLI.
func FuzzBatch(f *testing.F) {
	f.Add(observed(42))
	f.Add([]byte{0xff})
	f.Fuzz(func(t *testing.T, body []byte) {
		if len(body) > 4<<20 {
			return
		}
		var rows bytes.Buffer
		for _, path := range []string{"/v1/logs", "/v1/traces", "/v1/metrics"} {
			records, err := otlp.Decode(path, body)
			if err != nil {
				if records != nil {
					t.Fatal("invalid batch returned partial records")
				}
				continue
			}
			for _, r := range records {
				_, err := rows.Write(r.Raw)
				must(t, err)
				must(t, rows.WriteByte('\n'))
			}
		}
		if rows.Len() > 0 {
			got, err := fuzzSlice(t, rows.Bytes())
			if err != nil || !bytes.Equal(got, rows.Bytes()) {
				t.Fatalf("batch failed to round-trip through slice: %v", err)
			}
		}
	})
}

func fuzzSlice(t *testing.T, data []byte) ([]byte, error) {
	t.Helper()
	var out bytes.Buffer
	o := &options{command: "slice", inputs: []string{"-"}}
	err := execute(t.Context(), o, bytes.NewReader(data), &out)
	return out.Bytes(), err
}

func TestRejectedRequest(t *testing.T) {
	c := newCLI(t)
	c.env["DTEL_ID"] = "parent"
	for _, code := range []int{0, 17} {
		c.env["DTEL_TEST_EXIT"] = strconv.Itoa(code)
		c.env["DTEL_TEST_REJECT"] = "1"
		want := code
		if code == 0 {
			want = 2
		}
		r := c.check(want, "", "--", os.Args[0], "-test.run=^TestProducer$")
		if !strings.Contains(r.diag, "rejected=1") || !strings.Contains(r.diag, `1 rejected request (HTTP 400 "/v1/logs":`) {
			t.Fatal(r)
		}
		dir := runPath(t, r)
		if got := c.check(2, "", "-f", dir, "ERROR"); !strings.Contains(got.out, "charge") {
			t.Fatal(got)
		}
	}
	c.env["DTEL_TEST_EXIT"] = "0"
	c.env["DTEL_TEST_REJECT"] = "2"
	r := c.check(2, "", "--", os.Args[0], "-test.run=^TestProducer$")
	if !strings.Contains(r.diag, `2 rejected requests (first: HTTP 404 "/`+strings.Repeat("x", 95)+`": unknown signal)`) || strings.Contains(r.diag, "hidden") || strings.Contains(r.diag, "secret") {
		t.Fatal(r.diag)
	}
}

func TestDefaultStore(t *testing.T) {
	c := newCLI(t)
	delete(c.env, "DTEL_STORE")
	c.env["TMPDIR"] = t.TempDir()
	unique := filepath.Base(c.env["TMPDIR"]) + strconv.FormatInt(time.Now().UnixNano(), 10)
	record := strings.Replace(row, "pay", unique, 1)
	r := c.run(record, "write")
	dir := runPath(t, r)
	if filepath.Dir(dir) != "/tmp" {
		t.Fatal(dir)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	if r.code != 0 || r.out != "" {
		t.Fatal(r)
	}
	c.want("", record+"\n", "-f", dir, unique)
	// Verify default-store lookup without scanning other users' runs.
	c.want("", record+"\n", "--run-id", filepath.Base(dir), "--service", unique)
}

func TestIndependentWrappers(t *testing.T) {
	root := t.TempDir()
	t.Cleanup(func() {
		runs, err := os.ReadDir(root)
		if err != nil || len(runs) != 2 {
			t.Error(runs, err)
		}
	})
	for _, name := range []string{"one", "two"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCLI(t)
			c.env["DTEL_DEBUG"] = "true"
			c.env["DTEL_LIMIT"] = "invalid"
			c.env["DTEL_REGEXP"] = "["
			r := c.check(0, "", "--store", root, "--debug=false", "--", "/bin/sh", "-c",
				"test -n \"$DTEL_ENDPOINT\" && printf '%s\\n' \"$DTEL_STORE\" \"$DTEL_DIR\" \"$DTEL_DEBUG\" \"$@\"", "sh", "--debug", "--store", "input")
			dir := runPath(t, r)
			if r.out != root+"\n"+dir+"\nfalse\n--debug\n--store\ninput\n" || !strings.Contains(r.diag, "logs=0 spans=0 metrics=0") {
				t.Fatal(r)
			}
			newCLI(t).want("", "", "slice", dir)
		})
	}
}

func TestChildEnvironment(t *testing.T) {
	c := newCLI(t)
	for _, key := range []string{"DTEL_H", "DTEL_HELP", "DTEL_VERSION", "DTEL_F"} {
		c.env[key] = "keep"
	}
	c.env["DTEL_FROM_BATCH"] = "2"
	c.want("", "keep:keep:keep:keep\n", "--", "sh", "-c", `test -z "$DTEL_FROM_BATCH" && echo "$DTEL_H:$DTEL_HELP:$DTEL_VERSION:$DTEL_F"`)
}

func TestProgramArguments(t *testing.T) {
	c := newCLI(t)
	echo, err := exec.LookPath("echo")
	must(t, err)
	c.want("", "--help --debug\n", echo, "--help", "--debug")
	c.want("", "a b\n", "echo", "a", "b")
	c.want("", "", "--", "true")
	path, err := exec.LookPath("true")
	must(t, err)
	c.want("", "", path)
	c.check(143, "", "--", "/bin/sh", "-c", "kill -TERM $$")
	c.fails("missing", "", "--", filepath.Join(t.TempDir(), "missing"))
}

func TestInvalidCLI(t *testing.T) {
	c := newCLI(t)
	dir := filepath.Join(t.TempDir(), "absent")
	bad := func(reason string, args ...string) {
		t.Helper()
		if r := c.check(2, row, args...); r.out != "" || !strings.Contains(r.diag, reason) {
			t.Errorf("%v: want %q, got %+v", args, reason, r)
		}
	}
	bad("Usage")
	bad("missing command", "sql")
	bad("unknown command", "sql", "arg")
	bad("unknown command", "sql", "--version")
	bad("not defined: -unknown", "--unknown")
	bad("not defined: -notices", "--notices", "extra")
	bad("not defined: -notices", "--notices=true")
	bad("csv requires --fields", "csv")
	bad("nonempty names", "csv", "--fields", "ts,,body", "-")
	bad("surrounding whitespace", "csv", "--fields", "ts, body", "-")
	bad("before the input path", "slice", dir, "--limit", "2")
	bad("exactly one name", "mark", "a", "b")
	bad("-f cannot be used", "-f", "run", "--", "true")
	bad("positive --from-batch", "submit", "--from-batch", "0", dir)
	bad("--from-batch cannot be used", "stats", "--from-batch", "2")
	bad("not defined: -dir", "--dir", dir)
	bad("not defined: -bogus", "slice", "-bogus")
	bad("full trace ID", "slice", "--trace", "abc")
	bad("expected RFC3339", "slice", "--to", "never")
	bad("nonnegative duration", "--from", "-5m")
	bad("outside Unix nanosecond range", "slice", "--to", "9999-12-01T00:00:00Z")
	bad("unknown signal", "slice", "--signal", "typo")
	bad("negative limit", "slice", "--limit", "-1")
	bad("choose --store or input paths", "slice", "--store", dir, "-")
	bad(dir, "slice", dir)
	bad(dir, "slice", "--store", dir)
	bad("unknown signal", "write", "--store", dir, "--signal", "typo")
	bad("missing closing ]", "[")
	bad("choose --store or input paths", "--store", dir, "-f", "-", "pay")
	bad("missing closing ]", "write", "--store", dir, "--regexp", "[")
	bad("missing closing )", "csv", "--fields", "service", "--regexp", "(")
	bad("one nonempty store", "--store", "one", "slice", "--store", "two")
	bad("use repeated -f", "-f", "a", "slice", "b")
	bad("empty input path", "--input", "", "x")
	bad("only one pattern", "--regexp", "abc", "def")
	bad("--limit cannot be used", "--limit", "1", "--", "program")
	bad("expected a program", "--debug", "--")
	bad("--follow cannot be used", "csv", "--follow", "--fields", "ts", "-")
	bad("--fields cannot be used", "stats", "--fields", "ts", "-")
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("invalid flags created output")
	}
	if !strings.Contains(c.check(2, "invalid\n", "slice", "-").diag, "line 1") {
		t.Fatal("missing line number")
	}
}

func TestHelp(t *testing.T) {
	c := newCLI(t)
	c.want("", "dtel dev\n", "--version")
	r := c.check(0, "", "--help")
	if r.diag != "" {
		t.Fatal(r.diag)
	}
	for _, entry := range []string{
		"-- PROGRAM [ARG ...]", "PATTERN", "sql", "slice", "csv", "write", "report", "stats", "submit",
		"mark", "--traceparent", "--run-id ID", "--preserve-otlp", "--endpoint URL", "--from-batch N", "--follow", "--idle-timeout DURATION", "--hooks DIR", "--hook-timeout DURATION", "--report-file PATH", "--version", "--notices",
		"--store ROOT", "--debug", "-h, --help", "-f, --input PATH",
		"--signal LIST", "--service NAME", "--trace ID", "--from TIME", "--to TIME",
		"--limit N", "--regexp PATTERN", "--fields LIST", "--format FORMAT",
	} {
		_, line, found := strings.Cut(r.out, "\n  "+entry+"  ")
		line, _, _ = strings.Cut(line, "\n")
		if !found || strings.TrimSpace(line) == "" {
			t.Errorf("missing help for %s", entry)
		}
	}
	for _, args := range [][]string{{"-h"}, {"slice", "--help"}, {"csv", "--help"}, {"write", "--help"}} {
		c.want("", r.out, args...)
	}
	c.env["DTEL_F"], c.env["DTEL_H"] = "foo", "bar"
	c.want("", "foobar", "--", "/bin/sh", "-c", `printf %s "$DTEL_F$DTEL_H"`)
	c.env["DTEL_HELP"] = "true"
	c.env["DTEL_VERSION"] = "true"
	c.check(7, "", "--", "/bin/sh", "-c", "exit 7")
	c.want(row, row+"\n", "-h=false", "slice", "-")
}

func TestReadmeSearch(t *testing.T) {
	c := newCLI(t)
	const log = `{"v":1,"ts":"1","signal":"log","service":"checkout","trace_id":"abcdef0123456789abcdef0123456789","body":"timeout on /checkout","res":{},"attr":{}}`
	ts := time.Date(2026, 12, 12, 10, 2, 0, 0, time.UTC).UnixNano()
	saved := fmt.Sprintf(`{"v":1,"ts":"%d","signal":"span","res":{},"attr":{}}`, ts)
	dir := c.write(log + "\n" + saved)
	c.want("", log+"\n", "(?i)error|timeout")
	c.want("", log+"\n", "--service", "checkout", "--signal", "log", "--limit", "10", "timeout")
	c.want("", log+"\n", "--trace", "abcdef0123456789abcdef0123456789")
	c.want("", log+"\n", "--regexp", "/checkout")
	c.want("", saved+"\n", "--from", "2026-12-12T10:00:00Z", "--to", "2026-12-12T10:05:00Z", "--signal", "span")
	c.want("", log+"\n"+saved+"\n", "-f", dir, "slice", "--limit", "10")
	logs := c.check(0, "", "--signal", "log").out
	c.want(logs, log+"\n", "-f", "-", "timeout")
	matching := c.check(0, "", "--signal", "log", "timeout").out
	c.want(matching, "ts,service,body\n1,checkout,timeout on /checkout\n",
		"csv", "--fields", "ts,service,body", "-")
	dest := t.TempDir()
	c.write(matching, "--store", dest, "-")
	c.want("", log+"\n", "--store", dest, "slice", "--limit", "5")
}

func TestPipeErrors(t *testing.T) {
	c := newCLI(t)
	read, write, err := os.Pipe()
	must(t, err)
	must(t, read.Close())
	defer closeForTest(t, write)
	// A pipe with no reader is normal. Other output errors must fail.
	bad, err := os.OpenFile("/dev/full", os.O_WRONLY, 0)
	if err != nil {
		bad, err = os.Open(os.DevNull)
	}
	must(t, err)
	defer closeForTest(t, bad)
	dir := c.write(row)
	c.stdout = write
	if r := c.check(2, "{", "stats", "-"); !strings.Contains(r.diag, "line 1") {
		t.Fatalf("pipe masked an input error: %+v", r)
	}
	for _, args := range [][]string{
		{"slice", "-"}, {"-f", "-", "pay"}, {"csv", "--fields", "signal", "-"},
		{"stats", "-"}, {"stats", "--follow", dir}, {"report", dir},
	} {
		c.stdout = write
		c.check(0, row, args...)
		c.stdout = bad
		c.fails("write /dev/stdout", row, args...)
	}
	// A quoted field larger than bufio's buffer fails during Append.
	large := strings.Replace(row, "pay", strings.Repeat("x", 8192)+",y", 1)
	c.fails("write /dev/stdout", large, "csv", "--fields", "service", "-")
}

func TestReleaseInputs(t *testing.T) {
	c := newCLI(t)
	c.fails("flag needs an argument", "", "--regexp", "--", "true")
	c.want(row, "", "--regexp=--", "-f", "-")
	cmd := c.command(t.Context(), "--store", "--", "true")
	cmd.Dir = t.TempDir()
	if err := cmd.Run(); cmd.ProcessState.ExitCode() != 2 {
		t.Fatalf("missing store value executed a program: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cmd.Dir, "--")); !os.IsNotExist(err) {
		t.Fatal("created a store named --")
	}
	upper := strings.Replace(row, "abcdef0123456789abcdef0123456789", "ABCDEF0123456789ABCDEF0123456789", 1)
	c.want(upper, upper+"\n", "slice", "--trace", "abcdef0123456789abcdef0123456789", "-")
	c.want(row+"\n"+span, "name\n\"\"\n\"\"\n", "csv", "--fields", "name", "-")
	const input = `{"resourceSpans":[{"scopeSpans":[{"spans":[{"name":"a && b -> <nil>","trace_id":"abcdef0123456789abcdef0123456789","span_id":"abcdef0123456789","parent_span_id":"0123456789abcdef","endTimeUnixNano":"5"}]}]}]}`
	dir := c.write(input, "--format", "otlp-json")
	c.want("", "trace_id,span_id,parent_id\nabcdef0123456789abcdef0123456789,abcdef0123456789,0123456789abcdef\n", "csv", "--fields", "trace_id,span_id,parent_id", dir)
	if got := c.check(0, "", "-f", dir, "&&.*<nil>"); got.out == "" {
		t.Fatal("literal regexp did not match")
	}
	c.fails("invalid OTLP trace_id", strings.Replace(input, "abcdef0123456789abcdef0123456789", "bad", 1), "write", "--format", "otlp-json")
	if r := c.check(2, "", "write", filepath.Join(t.TempDir(), "missing.ndjson")); strings.Contains(r.diag, "dtel: "+c.env["DTEL_STORE"]) {
		t.Fatal("allocated archive before opening input")
	}
}

func TestScan(t *testing.T) {
	c := newCLI(t)
	for _, bad := range []string{
		"\n", "null", "{}", "{", row + row,
		strings.Replace(row, "log", "unknown", 1),
		strings.Replace(row, `"v":1`, `"v":2`, 1),
		strings.Replace(row, `"res":{}`, `"res":null`, 1),
		strings.Replace(row, `"attr"`, `"ignored"`, 1),
		strings.Replace(row, `"1704067200000000001"`, "1", 1),
		strings.Replace(row, "1704067200000000001", "overflow", 1),
		strings.Replace(row, "1704067200000000001", "007", 1),
		strings.Replace(row, "1704067200000000001", "+7", 1),
		strings.Replace(row, "signal", "SIGNAL", 1),
		strings.Replace(row, "pay", "\xff", 1),
	} {
		if got := c.check(2, bad, "slice", "-"); got.out != "" || !strings.Contains(got.diag, "line 1") {
			t.Fatal(got)
		}
	}
	c.want("", "", "slice", "-")
	c.want(row+"\r\n"+span, row+"\n"+span+"\n", "slice", "-")
	c.want(row+"\ninvalid", row+"\n", "slice", "--limit", "1", "-")
	if got := c.check(2, row+"\ninvalid", "slice", "-"); got.out != row+"\n" || !strings.Contains(got.diag, "line 2") {
		t.Fatal(got)
	}
	shadow := strings.Replace(row, `"signal":"log"`, `"signal":"log","SIGNAL":"span","SERVICE":"other"`, 1)
	c.want(shadow, "signal,service\nlog,pay\n", "csv", "--fields", "signal,service", "--signal", "log", "-")
	c.want(row, "", "slice", "--trace", strings.Repeat("b", 32), "-")
	c.want(row, "", "slice", "--from", timestamp(1), "--to", timestamp(1), "-")
	c.fails("from exceeds to", row, "slice", "--from", timestamp(2), "--to", timestamp(1), "-")
}

func TestLineSize(t *testing.T) {
	c := newCLI(t)
	const maxRow = 8 << 20
	for _, size := range []int{100000, maxRow, maxRow + 1} {
		input := row + strings.Repeat(" ", size-len(row))
		if size > maxRow {
			if r := c.check(2, input+"\n", "slice", "-"); r.out != "" {
				t.Fatal("published oversized row")
			}
			continue
		}
		c.want("", input+"\n", "slice", c.write(input+"\n"))
	}
}

func FuzzParse(f *testing.F) {
	f.Add([]byte(row))
	f.Add([]byte("{"))
	f.Fuzz(func(t *testing.T, b []byte) {
		// One plain line. The CLI also accepts empty streams and compressed input.
		if len(b) == 0 || bytes.ContainsAny(b, "\r\n") || bytes.HasPrefix(b, []byte{0x28, 0xb5, 0x2f, 0xfd}) {
			return
		}
		out, err := fuzzSlice(t, b)
		if err != nil {
			if len(out) > 0 || !strings.Contains(err.Error(), "line 1") || string(b) == row {
				t.Fatalf("unexpected failure: %v", err)
			}
			return
		}
		if !json.Valid(b) || string(out) != string(b)+"\n" {
			t.Fatalf("invalid result %.200s", out)
		}
	})
}

func timestamp(ns int64) string { return time.Unix(0, ns).UTC().Format(time.RFC3339Nano) }

func record(signal string, ts int64, service string) string {
	return fmt.Sprintf(`{"v":1,"ts":"%d","signal":"%s","service":"%s","res":{},"attr":{}}`, ts, signal, service)
}

func TestFilesAndLimits(t *testing.T) {
	c := newCLI(t)
	span, metric := record("span", 99, "x"), record("metric", 23, "z")
	first, second := record("log", 0, "y"), record("log", 1, "z")
	dir := c.write(strings.Join([]string{span, metric, first, second}, "\n"))
	ordered := []string{first, second, span, metric}
	for i := range ordered {
		c.want("", strings.Join(ordered[:i+1], "\n")+"\n", "slice", "--limit", strconv.Itoa(i+1), dir)
	}
	c.want("", second+"\n"+metric+"\n", "slice", "--signal", "metric,log", "--service", "z", "--limit", "2", dir)
	for _, signal := range []string{"logs", "spans", "metrics"} {
		if len(readFile(t, dir, signal+".idx")) == 0 {
			t.Fatal(signal)
		}
	}
}

func readFile(t *testing.T, dir, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	must(t, err)
	return data
}

func TestArchive(t *testing.T) {
	c := newCLI(t)
	// Pad each row past the frame boundary so write publishes three frames.
	frame := func(ts int64, service string) string {
		return record("log", ts, service) + strings.Repeat(" ", 64<<10) + "\n"
	}
	first, second, third := frame(30, "foo"), frame(20, "bar"), frame(10, "foo")
	all := first + second + third
	dir := c.write(all)
	const entry = 32
	index, path := filepath.Join(dir, "logs.idx"), filepath.Join(dir, "logs.ndjson.zst")
	idx, data := readFile(t, dir, "logs.idx"), readFile(t, dir, "logs.ndjson.zst")
	var manifest map[string]struct {
		Bytes int
		Index string `json:"index_sha256"`
	}
	must(t, json.Unmarshal(readFile(t, dir, "manifest.json"), &manifest))
	meta := manifest["log"]
	if len(idx) != 3*entry || len(manifest) != 1 || meta.Bytes != len(data) || meta.Index != fmt.Sprintf("%x", sha256.Sum256(idx)) {
		t.Fatal("manifest does not match files", manifest)
	}
	c.want("", all, "slice", path)
	if zstd, err := exec.LookPath("zstd"); err == nil {
		out, err := exec.CommandContext(t.Context(), zstd, "-dc", path).Output()
		must(t, err)
		if string(out) != all {
			t.Fatal("independent decoder disagrees")
		}
	} else {
		t.Log("skipping independent archive check, zstd unavailable")
	}
	checkWindow := func() {
		t.Helper()
		c.want("", second+third, "slice", "--from", timestamp(10), "--to", timestamp(30), dir)
		c.want("", third, "-f", dir, "--to", timestamp(30), "--limit", "1", `"service":"fo+"`)
	}
	checkWindow()
	other := c.write(strings.Repeat(frame(90, "foo"), 3))
	damaged := bytes.Clone(idx)
	damaged[entry+13] ^= 1
	for _, bad := range [][]byte{idx[:entry+4], damaged, readFile(t, other, "logs.idx")} {
		must(t, os.WriteFile(index, bad, 0600))
		checkWindow()
	}
	must(t, os.Remove(index))
	checkWindow()
	must(t, os.WriteFile(index, idx, 0600))

	// A time window can skip a corrupt frame. A full scan must detect it.
	corrupt := bytes.Clone(data)
	corrupt[0] ^= 1
	must(t, os.WriteFile(path, corrupt, 0600))
	checkWindow()
	c.fails("frame at 0", "", "slice", dir)
	last := binary.LittleEndian.Uint64(idx[2*entry:])
	for _, cut := range []int{len(data) - 1, int(last), 0} {
		must(t, os.WriteFile(path, data[:cut], 0600))
		want := first + second
		if cut == 0 {
			want = ""
		}
		if got := c.check(2, "", "slice", dir); got.out != want || !strings.Contains(got.diag, "file has") {
			t.Fatalf("cut at %d: %s", cut, got.diag)
		}
	}
	must(t, os.Remove(path))
	c.fails("logs.ndjson.zst", "", "slice", dir)

	// A reader of an unsealed run can only see complete index entries.
	must(t, os.WriteFile(path, data, 0600))
	must(t, os.Remove(filepath.Join(dir, "manifest.json")))
	damaged = bytes.Clone(idx)
	damaged[entry-1] ^= 1 // Only the CRC is wrong.
	must(t, os.WriteFile(index, damaged, 0600))
	c.fails("bad index at data offset 0", "", "slice", dir)
	must(t, os.WriteFile(index, idx[:entry+6], 0600))
	if got := c.check(2, "", "slice", dir); got.out != first {
		t.Fatal("unpublished tail visible")
	}
}

func TestIndexedMatchesIndependentOracle(t *testing.T) {
	c := newCLI(t)
	rng := rand.New(rand.NewPCG(1234, 56))
	var input strings.Builder
	var times [3000]int64
	for i := range times {
		times[i] = rng.Int64N(1000)
		_, err := fmt.Fprintln(&input, record("log", times[i], []string{"a", "b"}[i%2]))
		must(t, err)
	}
	dir := c.write(input.String())
	if len(readFile(t, dir, "logs.idx")) <= 32 {
		t.Fatal("expected multiple frames")
	}
	for range 40 {
		lo := rng.Int64N(1000)
		hi := lo + rng.Int64N(200)
		limit := rng.IntN(200)
		var want []string
		for i, ts := range times {
			if i%2 == 1 && ts >= lo && ts < hi {
				want = append(want, record("log", ts, "b")+"\n")
				if len(want) == limit {
					break
				}
			}
		}
		c.want("", strings.Join(want, ""), "slice", "--service", "b", "--from", timestamp(lo), "--to", timestamp(hi), "--limit", strconv.Itoa(limit), dir)
	}
}

func TestPartialImport(t *testing.T) {
	c := newCLI(t)
	c.fails("line 2", row+"\n{", "write")
	r := c.check(2, "", "slice")
	if r.out != row+"\n" || !strings.Contains(r.diag, "directory is not finalized") {
		t.Fatal(r)
	}
	c.write(span)
	r = c.check(2, "", "pay|auth")
	if !strings.Contains(r.out, row) || !strings.Contains(r.out, span) {
		t.Fatal(r)
	}
}

func TestMissingInput(t *testing.T) {
	c := newCLI(t)
	path := filepath.Join(t.TempDir(), "rows.ndjson")
	must(t, os.WriteFile(path, []byte(row), 0600))
	missing := path + ".missing"
	c.fails(missing, "", "-f", path, "-f", missing, "write")
	entries, err := os.ReadDir(c.env["DTEL_STORE"])
	must(t, err)
	if len(entries) != 0 {
		t.Fatal("missing second file created a run")
	}
	if r := c.check(2, "", "report", missing); strings.Contains(r.diag, "stats") || !strings.Contains(r.diag, missing) {
		t.Fatal(r)
	}
}

func TestPrivateStoreDirectories(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	c := newCLI(t)
	dir := c.write(row)
	private := filepath.Join(c.env["DTEL_STORE"], "private")
	must(t, os.Mkdir(private, 0000))
	t.Cleanup(func() { must(t, os.Chmod(private, 0700)) })
	c.want("", row+"\n", "pay")
	c.check(0, "", "report")
	c.fails("permission denied", "", "slice", private)
	must(t, os.Chmod(dir, 0000))
	t.Cleanup(func() { must(t, os.Chmod(dir, 0700)) })
	c.fails("permission denied", "", "pay")
	c.fails("permission denied", "", "report")
}

func TestInputs(t *testing.T) {
	c := newCLI(t)
	root := c.env["DTEL_STORE"]
	c.want(row, "", "pay")
	a, b := filepath.Join(root, "01"), filepath.Join(root, "02")
	for _, v := range []struct{ path, data string }{{a, row}, {b, span}} {
		must(t, os.Rename(c.write(v.data), v.path))
	}
	must(t, os.Symlink(a, filepath.Join(root, "duplicate")))
	input := filepath.Join(root, "03.ndjson")
	must(t, os.WriteFile(input, []byte(row), 0600))
	must(t, os.WriteFile(filepath.Join(root, "ignore.txt"), []byte("{"), 0600))
	c.env["DTEL_DIR"] = b
	c.want("", row+"\n"+span+"\n"+row+"\n", "pay|auth")
	c.want("", row+"\n"+span+"\n", "--limit", "2", "pay|auth")
	c.want("", span+"\n", "--service", "auth", ".*")
	c.want("", span+"\n", "slice")
	c.want(row, row+"\n", "-f", "-", "pay|auth")
	c.want("", "", "search")
	c.env["DTEL_INPUT"] = strings.Join([]string{b, a}, string(os.PathListSeparator))
	c.want("", span+"\n"+row+"\n", "slice")
	c.want("", row+"\n"+row+"\n", "-f", a, "slice", "--input", input)
	c.want("", span+"\n", "slice", b)
	c.want("", row+"\n", "-f", a, "pay|auth")
	for _, args := range [][]string{
		{"--store", root, "--debug", "--signal", "span", "slice"},
		{"slice", "--signal", "span", "--store", root, "--debug"},
		{"--debug", "--store=" + root, "slice", "--signal=span"},
	} {
		r := c.check(0, "", args...)
		if r.out != span+"\n" || !strings.Contains(r.diag, input) {
			t.Fatal(r)
		}
	}
	compressed := filepath.Join(a, "logs.ndjson.zst")
	r := c.check(0, "", "-f", b, "csv", "--input", compressed, "-f", "unopened", "--limit", "2", "--fields", "service", "--debug")
	if r.out != "service\nauth\npay\n" || !strings.Contains(r.diag, compressed) || strings.Contains(r.diag, "unopened") {
		t.Fatal(r)
	}
	dir := c.write("", "-f", compressed, "-f", b, "--limit", "2")
	c.want("", row+"\n"+span+"\n", "slice", dir)
}

func TestSearch(t *testing.T) {
	c := newCLI(t)
	rows := span + "\n" + row + "\n" + row + "\n"
	dir := c.write(rows)
	c.env["DTEL_DIR"] = dir
	const pattern = `(?i)"service":"(PAY|billing)"`
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--limit", "1", "-f", "-", pattern}, row + "\n"},
		{[]string{"--input", filepath.Join(dir, "logs.ndjson.zst"), pattern}, strings.Repeat(row+"\n", 2)},
		{[]string{"-f", dir, "--signal", "span", pattern}, ""},
		{[]string{"-f", dir, "--service", "auth", "^\\{.*\"attr\":\\{\\}\\}$"}, span + "\n"},
		{[]string{"-f", "-", "b\\\\\"\\\\nc"}, strings.Repeat(row+"\n", 2)},
		{[]string{"-f", "-", ""}, rows},
		{[]string{"-f", "-", "--regexp", "-missing"}, ""},
		{[]string{"slice", "--regexp", pattern, "-"}, strings.Repeat(row+"\n", 2)},
		{[]string{"csv", "--fields", "service", "--regexp", "\"k\":true", "-"}, "service\npay\npay\n"},
	} {
		c.want(rows, tc.want, tc.args...)
	}
	selected := c.write(rows, "--regexp", "^.*auth", "-")
	c.want("", span+"\n", "slice", selected)
}

func TestSignalAndService(t *testing.T) {
	c := newCLI(t)
	const old = `{"v":1,"ts":"1","sig":"log","svc":"pay","res":{},"attr":{}}`
	dir := c.write(old + "\n" + row + "\n" + span)
	c.env["DTEL_SIGNAL"] = "log"
	c.env["DTEL_SERVICE"] = "pay"
	c.want("", old+"\n"+row+"\n", "-f", dir)
	c.want("", span+"\n", "-f", dir, "--signal", "log,span", "--service", "auth")
	c.want("", "signal,service\nlog,pay\nlog,pay\n", "csv", "--fields", "signal,service", dir)
	c.want("", "sig,svc\nlog,pay\nlog,pay\n", "csv", "--fields", "sig,svc", dir)
	c.fails("not defined: -sig", "", "--sig", "log")
	c.fails("not defined: -svc", "", "--svc", "pay")
}

func TestEnvironment(t *testing.T) {
	c := newCLI(t)
	rows := row + "\n" + span + "\n" + row + "\n"
	for key, value := range map[string]string{
		"SIGNAL": "log", "SERVICE": "pay", "TRACE": "ABCDEF0123456789ABCDEF0123456789",
		"TO": "2024-01-01T00:00:00.000000002Z", "REGEXP": "pay",
	} {
		c.env["DTEL_"+key] = value
		c.want(rows, row+"\n"+row+"\n", "slice", "-")
		delete(c.env, "DTEL_"+key)
	}
	c.env["DTEL_FROM"] = "2024-01-01T00:00:00.000000002Z"
	c.env["DTEL_FIELDS"] = "signal,service"
	c.env["DTEL_INPUT"] = "-"
	c.env["DTEL_DEBUG"] = "true"
	c.env["DTEL_LIMIT"] = "1"
	c.want(rows, "signal,service\nspan,auth\n", "csv")
	c.want(rows, "service\npay\n", "--from=", "csv", "--fields=service")
	c.env["DTEL_REGEXP"] = "pay"
	c.want(rows, row+"\n", "--from=")
	c.env["DTEL_REGEXP"] = "["
	c.env["DTEL_LIMIT"] = "invalid"
	c.env["DTEL_INPUT"] = "missing"
	c.env["DTEL_STORE"] = "other"
	for _, args := range [][]string{
		{"--from=", "--debug=false", "-f", "-", "--limit", "0", "pay"},
		{"--debug=false", "slice", "--from=", "--limit=0", "--regexp=pay", "-"},
		{"--limit=0", "slice", "--debug=false", "--from=", "--regexp=pay", "--input=-"},
	} {
		r := c.check(0, rows, args...)
		if r.out != row+"\n"+row+"\n" || r.diag != "" {
			t.Fatal(r)
		}
	}
	if !strings.Contains(c.check(2, "", "slice").diag, "DTEL_LIMIT") {
		t.Fatal("missing option name")
	}
	c.check(0, "", "-h")
}

func TestFilterAndTransform(t *testing.T) {
	c := newCLI(t)
	input := strings.Repeat(span+"\n"+row+"\n", 250)
	dir := c.write(input, "--service", "pay", "--limit", "100", "-")
	want := strings.Repeat(row+"\n", 100)
	c.want("", want, "slice", "-f", dir)
	fields := []string{"csv", "--fields", "ts,service,id"}
	direct := c.check(0, input, append(fields, "--service", "pay", "--limit", "100", "-")...).out
	if strings.Count(direct, "\n") != 101 {
		t.Fatal("wrong CSV record count")
	}
	c.want(want, direct, append(fields, "-")...)
	c.want("", direct, append(fields, "-f", dir)...)
	c.want("", "signal\n", "csv", "--fields", "signal", "--service", "none")
}

func TestCSV(t *testing.T) {
	c := newCLI(t)
	delete(c.env, "DTEL_STORE")
	c.want(row, "nil,missing,body\n\"\",\"\",\"a,\"\"b\"\"\nc\"\n", "csv", "--fields", "nil,missing,body", "-")
	c.want(row, "missing\n\"\"\n", "csv", "--fields", "missing", "-")
	raw := `{"v":1,"ts":"1","signal":"log","res":{},"attr":{},"a":"=1+1","b":"+1","c":-1,"d":"@sum","e":"a\u0000b"}`
	c.want(raw, "a,b,c,d,e\n=1+1,+1,-1,@sum,a\x00b\n", "csv", "--fields", "a,b,c,d,e", "-")
	c.want(strings.Replace(row, `"pay"`, `"\\."`, 1), "service\n\"\\.\"\n", "csv", "--fields", "service", "-")
	text := c.check(0, row+"\n"+span, "csv", "--fields", "service,body,id,attr,nil,missing").out
	records, err := csv.NewReader(strings.NewReader(text)).ReadAll()
	must(t, err)
	want := [][]string{
		{"service", "body", "id", "attr", "nil", "missing"},
		{"pay", "a,\"b\"\nc", "9007199254740993", `{"k":true}`, "", ""},
		{"auth", "", "", "{}", "", ""},
	}
	if !reflect.DeepEqual(records, want) {
		t.Fatalf("%q", records)
	}
}

func TestReadmeImport(t *testing.T) {
	// Read the example payload without executing shell commands from the recipe.
	doc, err := os.ReadFile("scripts/README.md")
	must(t, err)
	_, rest, ok := strings.Cut(string(doc), "write --format otlp-json <<'EOF'\n")
	packet, _, end := strings.Cut(rest, "\n    EOF\n")
	if !ok || !end {
		t.Fatal("missing OTLP JSON recipe")
	}
	c := newCLI(t)
	store := t.TempDir()
	dir := runPath(t, c.check(0, packet, "--store", store, "write", "--format", "otlp-json"))
	rows := c.check(0, "", "--store", store, "--service", "checkout", "Payment timeout").out
	if !strings.Contains(rows, "ERROR") {
		t.Fatal(rows)
	}
	if !strings.Contains(rows, `"signal":"log"`) || !strings.Contains(rows, `"service":"checkout"`) ||
		strings.Contains(rows, `"sig":`) || strings.Contains(rows, `"svc":`) {
		t.Fatalf("unexpected OTLP field names: %s", rows)
	}
	c.want(rows, "signal,service,body\nlog,checkout,Payment timeout\n", "csv", "--fields", "signal,service,body", "-")
	c.want("", rows, "-f", dir, "--signal", "log")
	path := filepath.Join(t.TempDir(), "logs.json")
	must(t, os.WriteFile(path, []byte(packet), 0600))
	imported := c.write("", "--format", "otlp-json", path)
	c.want("", rows, "slice", imported)
}

func TestStructuredLog(t *testing.T) {
	c := newCLI(t)
	const input = `{"resourceLogs":[{"scopeLogs":[{"scope":{"name":"shop"},"logRecords":[{
		"eventName":"payment","severityNumber":17,
		"body":{"kvlistValue":{"values":[{"key":"details","value":{"arrayValue":{"values":[
			{"boolValue":true},{"intValue":"42"},{"doubleValue":"NaN"},{"bytesValue":"AQI="}
		]}}}]}}
	}]}]}]}`
	dir := c.write(input, "--format", "otlp-json")
	c.want("", "name,scope,sev_num,ts_source\npayment,shop,17,receipt\n", "csv", "--fields", "name,scope,sev_num,ts_source", dir)
	var r struct{ Body json.RawMessage }
	must(t, json.Unmarshal([]byte(c.check(0, "", "slice", dir).out), &r))
	if string(r.Body) != `{"details":[true,42,"NaN","AQI="]}` {
		t.Fatalf("unexpected body %s", r.Body)
	}
}

func TestOTLPJSON(t *testing.T) {
	const id = "abcdef0123456789abcdef0123456789"
	const trace = `{"resourceSpans":[{"scopeSpans":[{"spans":[
		{"name":"charge","traceId":"abcdef0123456789abcdef0123456789","spanId":"1234567890abcdef","startTimeUnixNano":"10","endTimeUnixNano":"15"},
		{"name":"refund","traceId":"abcdef0123456789abcdef0123456789","spanId":"1234567890abcdee","startTimeUnixNano":"15","endTimeUnixNano":"20"}]}]}]}`
	const metric = `{"resourceMetrics":[{"scopeMetrics":[{"metrics":[{"name":"orders","gauge":{"dataPoints":[{"timeUnixNano":"16","asInt":"9007199254740993"}]}}]}]}]}`
	c := newCLI(t)
	c.env["DTEL_FORMAT"] = "otlp-json"
	c.fails("span requires trace_id and span_id", strings.Replace(trace, id, strings.Repeat("0", 32), 1), "write")
	c.fails("span requires trace_id and span_id", strings.Replace(trace, id, "", 1), "write")
	snake := c.write(strings.Replace(trace, "resourceSpans", "resource_spans", 1))
	c.want("", "name\ncharge\nrefund\n", "csv", "--fields", "name", snake)
	c.fails("duplicate OTLP JSON field", `{"resourceLogs":[],"resourceLogs":[]}`, "write")
	c.fails("single OTLP signal array", `{"resourceLogs":[],"resource_logs":[]}`, "write")
	dir := c.write(trace, "--limit", "1")
	c.want("", "name,span_id,trace_id,duration_ns\ncharge,1234567890abcdef,"+id+",5\n", "csv", "--fields", "name,span_id,trace_id,duration_ns", dir)
	path := filepath.Join(t.TempDir(), "metrics.json")
	must(t, os.WriteFile(path, []byte(metric), 0600))
	dir = c.write(trace, "--signal", "metric", "-f", "-", "-f", path)
	c.want("", "name,val\norders,9007199254740993\n", "csv", "--fields", "name,val", dir)
	dir = c.write(row, "--format", "ndjson")
	c.want("", row+"\n", "-f", dir)
	for _, bad := range []string{"{", row, trace + trace, strings.Replace(trace, id, "gg", 1), `{"resourceLogs":[],"resourceSpans":[]}`, strings.Repeat(" ", 4<<20+1)} {
		r := c.check(2, bad, "write")
		if _, err := os.Stat(filepath.Join(runPath(t, r), "manifest.json")); !os.IsNotExist(err) {
			t.Fatal("sealed invalid input")
		}
	}
	c.fails("expected --format", "", "write", "--format", "invalid")
}

func TestWatcherFailure(t *testing.T) {
	c := newCLI(t)
	c.env["DTEL_TEST_WATCHER_FAILURE"] = "1"
	path := filepath.Join(t.TempDir(), "job.json")
	r := c.check(2, "", "--report-file", path, "--", "true")
	if !strings.Contains(r.diag, "process supervision") {
		t.Fatal(r)
	}
	saved, err := os.ReadFile(path)
	must(t, err)
	if !bytes.Contains(saved, []byte(`"supervision_failed":true`)) || !bytes.Contains(saved, []byte(`"exit_code":0`)) {
		t.Fatal(string(saved))
	}
	c.want("", string(saved), "report", runPath(t, r))
}

func TestReports(t *testing.T) {
	c := newCLI(t)
	echo, err := exec.LookPath("echo")
	must(t, err)
	for _, code := range []int{0, 17} {
		copyPath := filepath.Join(t.TempDir(), "job.json")
		r := c.check(code, "", "--report-file", copyPath, "--", "/bin/sh", "-c", fmt.Sprintf("exit %d", code))
		dir := runPath(t, r)
		b, err := os.ReadFile(copyPath)
		must(t, err)
		var v struct {
			Directory, Capture, ID string
			Exit                   int `json:"exit_code"`
		}
		if json.Unmarshal(b, &v) != nil || v.Directory != dir || v.ID != filepath.Base(dir) || v.Exit != code || v.Capture != "complete" {
			t.Fatal(string(b))
		}
		c.want("", string(b), "report", dir)
		for _, target := range []string{copyPath, filepath.Join(t.TempDir(), "missing", "job.json")} {
			if bad := c.check(2, "", "--report-file", target, "--", echo, "ran"); bad.out != "" {
				t.Fatal("ran workload with unusable report path")
			}
		}
		got, err := os.ReadFile(copyPath)
		must(t, err)
		if !bytes.Equal(b, got) {
			t.Fatal("overwrote a report")
		}
	}
	copyPath := filepath.Join(t.TempDir(), "import.json")
	dir := c.write(row+"\n"+span, "--report-file", copyPath)
	c.want("", string(readFile(t, filepath.Dir(copyPath), "import.json")), "report", dir)
	if got := c.check(0, "", "report", dir).out; !strings.Contains(got, `"logs":1,"spans":1`) || !strings.Contains(got, `"exit_code":null`) {
		t.Fatal(got)
	}
	failed := c.check(2, "{", "write")
	if got := c.check(2, "", "report", runPath(t, failed)).out; !strings.Contains(got, `"capture":"incomplete"`) {
		t.Fatal(got)
	}
}

func TestDotnet(t *testing.T) {
	if os.Getenv("DTEL_TEST_DOTNET") != "1" {
		t.Skip("set DTEL_TEST_DOTNET=1 with the .NET 11 SDK")
	}
	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "dotnet", "publish", "testdata/dotnet", "--artifacts-path", dir, "-o", filepath.Join(dir, "app"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	c := newCLI(t)
	r := c.check(0, "", "--", "dotnet", filepath.Join(dir, "app", "Producer.dll"))
	if !strings.Contains(r.diag, "logs=1 spans=1 metrics=1 rejected=0") {
		t.Fatal(r)
	}
	c.want("", "name\ncheckout\n", "csv", "--signal", "span", "--service", "checkout", "--fields", "name")
	c.want("", "name,val\norders,1\n", "csv", "--signal", "metric", "--fields", "name,val")
	if !strings.Contains(c.check(0, "", "--signal", "log").out, "payment failed") {
		t.Fatal("missing log")
	}
}

// Run in the wrapped process. Write a timestamp just before exiting so the
// benchmark can include child teardown, HTTP drain and report publication.
func TestLoadProducer(t *testing.T) {
	n, err := strconv.Atoi(os.Getenv("DTEL_TEST_ROWS"))
	if err != nil {
		t.Skip("benchmark child only")
	}
	batch := make([]*logs.LogRecord, 1000)
	for i := range batch {
		batch[i] = &logs.LogRecord{TimeUnixNano: uint64(i + 1), Body: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: "checkout"}}}
	}
	data := &logs.LogsData{ResourceLogs: []*logs.ResourceLogs{{ScopeLogs: []*logs.ScopeLogs{{LogRecords: batch}}}}}
	body, err := proto.Marshal(data)
	must(t, err)
	for i := 0; i < n; i += len(batch) {
		resp, err := http.Post(os.Getenv("DTEL_ENDPOINT")+"/v1/logs", "application/x-protobuf", bytes.NewReader(body))
		must(t, err)
		must(t, resp.Body.Close())
		if resp.StatusCode != 200 {
			t.Fatal(resp.Status)
		}
	}
	_, err = fmt.Println(time.Now().UnixNano())
	must(t, err)
	os.Exit(0)
}

func BenchmarkCapture(b *testing.B) {
	n := 10000
	if s := os.Getenv("DTEL_BENCH_ROWS"); s != "" {
		var err error
		n, err = strconv.Atoi(s)
		if err != nil || n <= 0 || n%1000 != 0 {
			b.Fatal("DTEL_BENCH_ROWS must be a positive multiple of 1000")
		}
	}
	var latencies []int64
	var size int64
	c := newCLI(b)
	c.env["DTEL_TEST_ROWS"] = strconv.Itoa(n)
	for b.Loop() {
		r := c.check(0, "", "--", os.Args[0], "-test.run=^TestLoadProducer$")
		end := time.Now().UnixNano()
		before, err := strconv.ParseInt(strings.TrimSpace(r.out), 10, 64)
		if err != nil {
			b.Fatal(err)
		}
		latencies = append(latencies, end-before)
		b.StopTimer()
		dir := runPath(b, r)
		report := c.check(0, "", "report", dir)
		var fields struct{ Logs int }
		if json.Unmarshal([]byte(report.out), &fields) != nil || fields.Logs != n {
			b.Fatal(report)
		}
		info, err := os.Stat(filepath.Join(dir, "logs.ndjson.zst"))
		if err != nil {
			b.Fatal(err)
		}
		size = info.Size()
		if err = os.RemoveAll(dir); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
	slices.Sort(latencies)
	b.ReportMetric(float64(size)/float64(n), "compressed-B/row")
	b.ReportMetric(float64(b.N)*float64(n)/b.Elapsed().Seconds(), "rows/s")
	b.ReportMetric(float64(latencies[(len(latencies)-1)/2])/1e6, "tail-p50-ms")
	b.ReportMetric(float64(latencies[(len(latencies)*95-1)/100])/1e6, "tail-p95-ms")
}

func TestShutdown(t *testing.T) {
	for _, tc := range []struct {
		phase       string
		sig         syscall.Signal
		child, code int
	}{
		{"pre-start", syscall.SIGTERM, 0, 143}, {"after-exit", syscall.SIGTERM, 7, 7},
		{"after-exit", syscall.SIGTERM, 0, 143},
		{"after-exit", syscall.SIGINT, 0, 130}, {"after-exit", syscall.SIGQUIT, 0, 131},
		{"workload", syscall.SIGHUP, 129, 129}, {"workload", syscall.SIGINT, 130, 130}, {"workload", syscall.SIGTERM, 143, 143},
	} {
		t.Run(tc.phase+"-"+tc.sig.String()+"-"+strconv.Itoa(tc.child), func(t *testing.T) {
			c := newCLI(t)
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			hooks := t.TempDir()
			c.env["READY"] = filepath.Join(hooks, "ready")
			const wait = `trap 'echo trapped-INT >&2; exit 130' INT
trap 'exit 143' TERM
trap 'echo trapped-QUIT >&2; exit 131' QUIT
trap 'exit 129' HUP
: > "$READY"
i=0
while [ "$i" -lt 80 ]; do sleep 0.05; i=$((i+1)); done`
			program := fmt.Sprintf("exit %d", tc.child)
			if tc.phase == "workload" {
				program = wait
			} else {
				must(t, os.WriteFile(filepath.Join(hooks, tc.phase), []byte("#!/bin/sh\n"+wait+"\n"), 0700))
			}
			reportPath := filepath.Join(hooks, "job.json")
			cmd := c.command(ctx, "--hooks", hooks, "--report-file", reportPath, "--", "/bin/sh", "-c", program)
			cmd.Stdin = strings.NewReader("")
			var diag bytes.Buffer
			cmd.Stderr = &diag
			startCLI(t, cmd)
			for {
				if _, err := os.Stat(c.env["READY"]); err == nil {
					break
				}
				if ctx.Err() != nil {
					err := cmd.Wait()
					t.Fatal("phase did not start", err, diag.String())
				}
				time.Sleep(5 * time.Millisecond)
			}
			must(t, cmd.Process.Signal(tc.sig))
			err := cmd.Wait()
			if tc.phase == "after-exit" && tc.sig != syscall.SIGTERM && !strings.Contains(diag.String(), "trapped-") {
				t.Fatal("hook missed the signal", diag.String())
			}
			if cmd.ProcessState.ExitCode() != tc.code {
				t.Fatalf("got %v, want exit %d: %s", err, tc.code, diag.String())
			}
			var r struct {
				Directory, Capture string
				Exit               *int `json:"exit_code"`
				Signal             int  `json:"interrupted_by"`
			}
			must(t, json.Unmarshal(readFile(t, hooks, "job.json"), &r))
			if r.Signal != int(tc.sig) {
				t.Fatalf("report signal %d, want %d", r.Signal, tc.sig)
			}
			if tc.phase == "pre-start" {
				if r.Exit != nil || r.Capture != "incomplete" {
					t.Fatal(r)
				}
				readFile(t, r.Directory, "incomplete")
			} else {
				if r.Exit == nil || *r.Exit != tc.child || r.Capture != "complete" {
					t.Fatal(r)
				}
				readFile(t, r.Directory, "manifest.json")
			}
		})
	}
}

// Start the real wrapper in a new session and wait for its workload to
// announce readiness before sending a signal.
func (c cli) ready(t *testing.T, program string) (*exec.Cmd, string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := c.command(ctx, "--", "/bin/sh", "-c", program)
	out, err := cmd.StdoutPipe()
	must(t, err)
	cmd.Stderr = new(bytes.Buffer)
	startCLI(t, cmd)
	scan := bufio.NewScanner(out)
	if !scan.Scan() {
		err := cmd.Wait()
		t.Fatalf("no readiness message: %v: %v: %s", err, scan.Err(), cmd.Stderr)
	}
	dir, endpoint, ok := strings.Cut(scan.Text(), " ")
	if !ok || !strings.HasPrefix(endpoint, "http://") || filepath.Dir(dir) != c.env["DTEL_STORE"] {
		t.Fatal(scan.Text())
	}
	return cmd, dir, endpoint
}

const readyLine = `echo "$DTEL_DIR $DTEL_ENDPOINT"`

func TestGroupShutdown(t *testing.T) {
	c := newCLI(t)
	cmd, dir, _ := c.ready(t, `(
		trap '
			# Wait for the main shell to exit before finishing the last batch.
			while kill -0 "$$" 2>/dev/null; do sleep 0.02; done
			sleep 0.3
			test ! -f "$DTEL_DIR/manifest.json" && echo done > "$DTEL_DIR/cleanup"
			exit 0
		' TERM
		`+readyLine+`
		exec >/dev/null 2>&1
		while :; do sleep 0.1; done
	) & wait`)
	must(t, cmd.Process.Signal(syscall.SIGTERM))
	if err := cmd.Wait(); cmd.ProcessState.ExitCode() != 143 {
		t.Fatal(err)
	}
	if got := string(readFile(t, dir, "cleanup")); got != "done\n" {
		t.Fatal(got)
	}
}

func TestKilledDescendant(t *testing.T) {
	t.Parallel()
	c := newCLI(t)
	// Only the descendant keeps stdout open after dtel exits. Its read
	// on fd 3 lets the test release it even if the group kill is broken.
	input, hold, err := os.Pipe()
	must(t, err)
	defer closeForTest(t, hold)
	rd, output, err := os.Pipe()
	must(t, err)
	defer closeForTest(t, rd)
	cmd := c.follower(12*time.Second, "--", "/bin/sh", "-c", `
		trap 'exit 0' TERM
		exec 3<&0
		(trap "" TERM; echo ready; read -r line <&3) &
		wait`)
	cmd.Stdin, cmd.Stdout = input, output
	startCLI(t, cmd)
	must(t, errors.Join(input.Close(), output.Close()))
	must(t, rd.SetReadDeadline(time.Now().Add(5*time.Second)))
	lines := bufio.NewScanner(rd)
	if !lines.Scan() || lines.Text() != "ready" {
		t.Fatal("descendant did not start", lines.Err())
	}
	start := time.Now()
	must(t, cmd.Process.Signal(syscall.SIGTERM))
	if err := cmd.Wait(); cmd.ProcessState.ExitCode() != 143 || time.Since(start) < 5*time.Second {
		t.Fatal("group grace period", err, time.Since(start))
	}
	must(t, rd.SetReadDeadline(time.Now().Add(time.Second)))
	if lines.Scan() || lines.Err() != nil {
		t.Fatal("descendant survived group shutdown", lines.Err())
	}
}

func TestForcedShutdown(t *testing.T) {
	for _, force := range []bool{false, true} {
		t.Run(fmt.Sprint("second=", force), func(t *testing.T) {
			t.Parallel()
			c := newCLI(t)
			cmd, dir, _ := c.ready(t, `trap 'trap "" TERM; : > "$DTEL_DIR/stopping"' TERM; `+readyLine+`; while :; do sleep 0.02; done`)
			start := time.Now()
			must(t, cmd.Process.Signal(syscall.SIGTERM))
			if force {
				for {
					if _, err := os.Stat(filepath.Join(dir, "stopping")); err == nil {
						break
					}
					if time.Since(start) > 3*time.Second {
						t.Fatal("first signal not forwarded")
					}
					time.Sleep(5 * time.Millisecond)
				}
				must(t, cmd.Process.Signal(syscall.SIGTERM))
			}
			if err := cmd.Wait(); cmd.ProcessState.ExitCode() != 137 || (time.Since(start) >= 5*time.Second) == force {
				t.Fatal("unexpected grace period", err, time.Since(start))
			}
		})
	}
}

func TestIgnoredSignals(t *testing.T) {
	c := newCLI(t)
	c.env["DTEL_TEST_IGNORE_SIGNALS"] = "1"
	cmd, dir, _ := c.ready(t, readyLine+`; while [ ! -f "$DTEL_DIR/finish" ]; do sleep 0.02; done`)
	must(t, cmd.Process.Signal(syscall.SIGHUP))
	must(t, cmd.Process.Signal(os.Interrupt))
	must(t, os.WriteFile(filepath.Join(dir, "finish"), nil, 0600))
	must(t, cmd.Wait())
}

func TestDrainTimeout(t *testing.T) {
	t.Parallel()
	c := newCLI(t)
	cmd, dir, endpoint := c.ready(t, readyLine+`; while [ ! -f "$DTEL_DIR/exit" ]; do sleep 0.02; done`)
	pendingExport(t, endpoint)
	start := time.Now()
	must(t, os.WriteFile(filepath.Join(dir, "exit"), nil, 0600))
	if err := cmd.Wait(); cmd.ProcessState.ExitCode() != 2 || time.Since(start) < 5*time.Second || !strings.Contains(fmt.Sprint(cmd.Stderr), "draining exports: context deadline exceeded") {
		t.Fatalf("drain after %s: %v: %s", time.Since(start), err, cmd.Stderr)
	}
	readFile(t, dir, "incomplete")
	if r := c.check(2, "", "report", dir); !strings.Contains(r.out, `"capture":"incomplete"`) || !strings.Contains(r.out, `"exit_code":0`) {
		t.Fatal(r)
	}
}

func TestDrainSignal(t *testing.T) {
	for _, hook := range []bool{false, true} {
		t.Run(fmt.Sprint("hook=", hook), func(t *testing.T) {
			c := newCLI(t)
			if hook {
				hooks := t.TempDir()
				c.env["DTEL_HOOKS"] = hooks
				must(t, os.WriteFile(filepath.Join(hooks, "after-start"), []byte(`#!/bin/sh
while [ ! -f "$DTEL_DIR/manifest.json" ]; do sleep 0.02; done
sleep 0.1
echo done > "$DTEL_DIR/finished"
`), 0700))
			}
			ack := filepath.Join(t.TempDir(), "term")
			c.env["DTEL_TEST_TERM_ACK"] = ack
			cmd, dir, endpoint := c.ready(t, readyLine+`; while [ ! -f "$DTEL_DIR/exit" ]; do sleep 0.02; done`)
			// Hold a real export open until the listening socket has closed.
			addr := strings.TrimPrefix(endpoint, "http://")
			finish := pendingExport(t, endpoint)
			must(t, os.WriteFile(filepath.Join(dir, "exit"), nil, 0600))
			for {
				tmp, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
				if err != nil {
					break
				}
				must(t, tmp.Close())
				time.Sleep(10 * time.Millisecond)
			}
			must(t, cmd.Process.Signal(syscall.SIGTERM))
			deadline := time.Now().Add(4 * time.Second)
			for {
				_, err := os.Stat(ack)
				if !errors.Is(err, os.ErrNotExist) {
					must(t, err)
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("TERM not delivered during drain")
				}
				time.Sleep(5 * time.Millisecond)
			}
			finish()
			if err := cmd.Wait(); cmd.ProcessState.ExitCode() != 143 {
				t.Fatalf("interrupted drain: %v", err)
			}
			r := c.check(0, "", "report", dir)
			if !strings.Contains(r.out, `"exit_code":0`) || !strings.Contains(r.out, `"logs":1`) || strings.Contains(r.out, "hook_failed") {
				t.Fatal(r)
			}
			if hook {
				readFile(t, dir, "finished")
			}
		})
	}
}

func TestAfterStartSignals(t *testing.T) {
	for _, tc := range []struct {
		name        string
		force       bool
		child, want int
	}{
		{"cleanup", false, 0, 143},
		{"forced", true, 0, 143},
		{"failed command", true, 7, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newCLI(t)
			hooks := t.TempDir()
			c.env["FORCE"] = strconv.FormatBool(tc.force)
			// Acknowledge the first signal before sending another. The
			// stubborn hook ignores TERM after acknowledging it.
			must(t, os.WriteFile(filepath.Join(hooks, "after-start"), []byte(`#!/bin/sh
trap 'trap "" TERM; echo stopping; if [ "$FORCE" = false ]; then exit 0; fi' TERM
while [ ! -f "$DTEL_DIR/manifest.json" ]; do sleep 0.02; done
echo ready
while :; do sleep 0.05; done
`), 0700))
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
			defer cancel()
			cmd := c.command(ctx, "--hooks", hooks, "--hook-timeout", "30s", "--", "/bin/sh", "-c", fmt.Sprint("exit ", tc.child))
			stderr, err := cmd.StderrPipe()
			must(t, err)
			startCLI(t, cmd)
			lines := bufio.NewScanner(stderr)
			var stopping bool
			for lines.Scan() {
				switch lines.Text() {
				case "ready":
					must(t, cmd.Process.Signal(syscall.SIGTERM))
				case "stopping":
					stopping = true
					if tc.force {
						must(t, cmd.Process.Signal(syscall.SIGTERM))
					}
				}
			}
			err = cmd.Wait()
			must(t, lines.Err())
			if !stopping || ctx.Err() != nil || cmd.ProcessState.ExitCode() != tc.want {
				t.Fatalf("hook received TERM=%v, exit %v, want %d", stopping, err, tc.want)
			}
			var r report
			must(t, json.Unmarshal([]byte(c.check(0, "", "report").out), &r))
			if r.Exit == nil || *r.Exit != tc.child || r.Capture != "complete" || r.HookFailed != tc.force || r.InterruptedBy != int(syscall.SIGTERM) {
				t.Fatalf("unexpected report: %+v", r)
			}
		})
	}
}

func TestRedirectedTerminal(t *testing.T) {
	script, err := exec.LookPath("script")
	if err != nil {
		t.Skip("no script command to allocate a pseudo-terminal")
	}
	c := newCLI(t)
	c.env["TEST_EXE"] = os.Args[0]
	c.env["TTY_READY"] = filepath.Join(t.TempDir(), "ready")
	const invoke = `"$TEST_EXE" -- /bin/sh -c "$PROGRAM" </dev/null`
	const run = "exec " + invoke
	hooks := t.TempDir()
	c.env["DTEL_HOOKS"] = hooks
	must(t, os.WriteFile(filepath.Join(hooks, "after-exit"), []byte(`#!/bin/sh
if [ "$PROGRAM" = "echo terminal-exit" ]; then
    trap 'echo interrupted-hook; exit 9' INT
    kill -INT "$PPID"
    sleep 0.1
fi
echo hook-finished
`), 0700))
	for _, tc := range []struct {
		program, want string
		code          int
	}{
		{`: > "$TTY_READY"; read -r word < /dev/tty && echo "tty=$word"`, "tty=hello", 0},
		{`trap 'echo caught; exit 0' INT; kill -INT "$PPID"; while :; do sleep 0.02; done`, "caught", 130},
		{`trap 'echo caught-group; sleep 0.15; exit 0' INT; kill -INT 0`, "caught-group", 130},
		{`trap 'echo caught-quit; exit 0' QUIT; kill -QUIT "$PPID"; while :; do sleep 0.02; done`, "caught-quit", 131},
		{`trap 'echo caught-term; exit 0' TERM; kill -TERM "$PPID"; while :; do sleep 0.02; done`, "caught-term", 143},
		{`trap 'echo caught-hup; exit 0' HUP; kill -HUP "$PPID"; while :; do sleep 0.02; done`, "caught-hup", 129},
		{`trap "" INT TERM; echo forcing; kill -INT "$PPID"; sleep 0.1; kill -TERM "$PPID"; exec sleep 15`, "forcing", 137},
		{`trap 'echo term-second; kill -TERM "$PPID"; exec sleep 7' TERM; kill -TERM "$PPID"; while :; do sleep 0.02; done`, "term-second", 137},
		{`trap "" TERM; echo term-deadline; kill -TERM "$PPID"; exec sleep 7`, "term-deadline", 137},
		{"echo terminal-exit", "terminal-exit", 130},
	} {
		c.env["PROGRAM"] = tc.program
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		cmd := c.command(ctx)
		cmd.Path = script
		var status string
		switch runtime.GOOS {
		case "darwin", "freebsd":
			cmd.Args = []string{script, "-q", "/dev/null", "/bin/sh", "-c", run}
		case "linux":
			cmd.Args = []string{script, "-qec", run, "/dev/null"}
		case "netbsd", "openbsd":
			// script(1) can lose the command's exit code. Save it in the
			// shell, which must also survive the group interrupt case.
			status = filepath.Join(t.TempDir(), "exit")
			cmd.Env = append(cmd.Env, "TEST_STATUS="+status)
			command := `trap : INT; ` + invoke + `; echo $? > "$TEST_STATUS"`
			if runtime.GOOS == "openbsd" {
				// With a pipe as stdin, OpenBSD script starts the PTY at 0 baud.
				command = "stty 9600 sane min 1 time 0 || exit 1; " + command
			}
			cmd.Args = []string{script, "-c", command, "/dev/null"}
		default:
			cancel()
			t.Skip("unsupported script syntax")
		}
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		input, err := cmd.StdinPipe()
		must(t, err)
		start := time.Now()
		startCLI(t, cmd)
		if tc.want == "tty=hello" {
			// script may flush input while initializing the terminal.
			for {
				if _, err := os.Stat(c.env["TTY_READY"]); err == nil {
					break
				}
				if ctx.Err() != nil {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			_, err = io.WriteString(input, "hello\n")
			must(t, err)
		}
		err = cmd.Wait()
		cancel()
		code := cmd.ProcessState.ExitCode()
		if status != "" && err == nil {
			data, readErr := os.ReadFile(status)
			must(t, readErr)
			code, err = strconv.Atoi(strings.TrimSpace(string(data)))
			must(t, err)
		}
		if tc.want == "term-second" && time.Since(start) >= 5*time.Second {
			t.Fatalf("second terminal signal did not force a stop: %s", &out)
		}
		if (tc.want == "caught" || tc.want == "caught-quit" || tc.want == "term-deadline") && time.Since(start) < 5*time.Second {
			t.Fatalf("terminal signal forwarded without a grace period: %s", &out)
		}
		if code != tc.code || strings.Count(out.String(), tc.want) != 1 || !strings.Contains(out.String(), "hook-finished") {
			t.Fatalf("terminal %q: exit %d, want %d: %v: %s", tc.program, code, tc.code, err, &out)
		}
	}
}

func TestWrapperKilled(t *testing.T) {
	c := newCLI(t)
	hooks := t.TempDir()
	c.env["DTEL_HOOKS"] = hooks
	must(t, os.WriteFile(filepath.Join(hooks, "after-start"), []byte(`#!/bin/sh
export DTEL_TEST_ROLE=cli
exec "$DTEL_BIN" stats --follow > "$DTEL_DIR/snapshots"
`), 0700))
	// The workload and the hook both inherit the diagnostic descriptor.
	// EOF proves neither process is still holding the CI job open.
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	cmd := c.command(ctx, "--", "/bin/sh", "-c", `while [ ! -f "$DTEL_DIR/snapshots" ]; do sleep 0.02; done
echo "$DTEL_DIR"
exec sleep 5`)
	rd, wr, err := os.Pipe()
	must(t, err)
	defer closeForTest(t, rd)
	cmd.Stderr = wr
	out, err := cmd.StdoutPipe()
	must(t, err)
	startCLI(t, cmd)
	must(t, wr.Close())
	line, err := bufio.NewReader(out).ReadString('\n')
	must(t, err)
	dir := strings.TrimSpace(line)
	if filepath.Dir(dir) != c.env["DTEL_STORE"] {
		t.Fatal(dir)
	}
	defer func() { // Release an orphaned follower even on a regression.
		if _, err := os.Stat(filepath.Join(dir, "incomplete")); os.IsNotExist(err) {
			must(t, os.WriteFile(filepath.Join(dir, "incomplete"), nil, 0600))
		}
	}()
	must(t, syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL))
	if err := cmd.Wait(); err == nil {
		t.Fatal("wrapper survived SIGKILL")
	}
	must(t, rd.SetReadDeadline(time.Now().Add(2*time.Second)))
	if diag, err := io.ReadAll(rd); err != nil {
		t.Fatalf("surviving process: %v: %s", err, diag)
	}
	c.fails("directory is not finalized", "", "stats", "--follow", "--idle-timeout", "500ms", dir)
	readFile(t, dir, "incomplete")
}

func TestClosedDiagnostics(t *testing.T) {
	c := newCLI(t)
	rd, wr, err := os.Pipe()
	must(t, err)
	must(t, rd.Close())
	defer closeForTest(t, wr)
	cmd := c.command(t.Context(), "--debug", "--", "/bin/sh", "-c", "exit 7")
	cmd.Stderr = wr
	if err := cmd.Run(); cmd.ProcessState.ExitCode() != 7 {
		t.Fatal(err)
	}
	if r := c.check(0, "", "report"); !strings.Contains(r.out, `"exit_code":7`) {
		t.Fatal(r)
	}
}

func TestQuietReceiver(t *testing.T) {
	c := newCLI(t)
	var conn net.Conn
	defer func() {
		if conn != nil {
			closeForTest(t, conn)
		}
	}()
	dir := c.capture(t, func(_, endpoint string) int {
		var err error
		conn, err = net.DialTimeout("tcp", strings.TrimPrefix(endpoint, "http://"), time.Second)
		must(t, err)
		must(t, conn.SetDeadline(time.Now().Add(4*time.Second)))
		_, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n")
		must(t, err)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		must(t, err)
		_, err = io.Copy(io.Discard, resp.Body)
		must(t, err)
		must(t, resp.Body.Close())
		if resp.StatusCode != 405 || resp.Close {
			t.Fatal("expected an idle keep-alive connection", resp.Status)
		}
		return 0
	})
	c.want("", "", "slice", dir)
}

func TestHooks(t *testing.T) {
	c := newCLI(t)
	dir := t.TempDir()
	c.env["DTEL_HOOKS"] = dir
	log := filepath.Join(t.TempDir(), "sequence")
	c.env["TEST_LOG"] = log
	script := func(name, body string) {
		must(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nset -eu\n"+body+"\n"), 0700))
	}
	script("pre-start", `test -x "$DTEL_BIN" && test -n "$DTEL_ENDPOINT"
echo pre >> "$TEST_LOG"`)
	script("after-start", `echo started >> "$TEST_LOG"
while [ ! -f "$DTEL_DIR/manifest.json" ]; do sleep 0.02; done
echo sealed >> "$TEST_LOG"`)
	script("after-exit", `test ! -e "$DTEL_DIR/manifest.json"
echo "exit=$DTEL_EXIT_CODE" >> "$TEST_LOG"`)
	r := c.check(17, "", "--", "/bin/sh", "-c", `while ! grep -q started "$TEST_LOG"; do sleep 0.02; done
echo main >> "$TEST_LOG"
exit 17`)
	b, err := os.ReadFile(log)
	if err != nil || string(b) != "pre\nstarted\nmain\nexit=17\nsealed\n" {
		t.Fatal(string(b), r)
	}
	script("pre-start", "exit 42")
	r = c.check(2, "", "--", "echo", "never")
	if r.out != "" || !strings.Contains(r.diag, "pre-start hook") || !strings.Contains(r.diag, "exit=not-started") {
		t.Fatal(r)
	}
	script("pre-start", "sleep 10")
	r = c.check(2, "", "--hook-timeout", "40ms", "--", "true")
	if !strings.Contains(r.diag, "timed out") {
		t.Fatal(r)
	}
	script("pre-start", "exit 0")
	script("after-exit", "exit 9")
	for _, code := range []int{0, 17} {
		expected := code
		if code == 0 {
			expected = 2
		}
		r = c.check(expected, "", "--", "/bin/sh", "-c", fmt.Sprintf("exit %d", code))
		if !strings.Contains(r.diag, "after-exit hook") || !strings.Contains(c.check(0, "", "report", runPath(t, r)).out, `"hook_failed":true`) {
			t.Fatal(r)
		}
	}
	c.fails("--hooks cannot be used", "", "--hooks", dir, "slice")
	c.fails("invalid hooks directory", "", "--hooks", log, "--", "true")
	must(t, os.Chmod(filepath.Join(dir, "pre-start"), 0600))
	c.fails("pre-start hook: expected an executable file", "", "--", "true")
	c.fails("expected positive --hook-timeout", "", "--hook-timeout", "0", "--", "true")
	must(t, os.Rename(filepath.Join(dir, "pre-start"), filepath.Join(dir, "linked")))
	must(t, os.Chmod(filepath.Join(dir, "linked"), 0700))
	must(t, os.Symlink("linked", filepath.Join(dir, "pre-start")))
	c.fails("symlinks are not allowed", "", "--", "true")
}

func TestStats(t *testing.T) {
	c := newCLI(t)
	log := strings.Replace(row, "pay", "compact stats", 1)
	dir := c.write(log + "\n" + span)
	c.want("", log+"\n", "-f", dir, "--regexp", "compact")
	for _, args := range [][]string{{"compact"}, {"compact", dir}, {"compact", "--follow"}, {"-f", dir, "compact"}} {
		r := c.check(2, "", args...)
		if r.out != "" || !strings.Contains(r.diag, "use dtel stats") {
			t.Fatal(args, r)
		}
	}
	entries, err := os.ReadDir(c.env["DTEL_STORE"])
	must(t, err)
	if len(entries) != 1 {
		t.Fatal("compact started a capture")
	}
	c.want("", log+"\n", "-f", dir, "--regexp", "stats")
	const want = `{"state":"complete","logs":0,"spans":1,"metrics":0,"span_errors":0,"first_ts":"1704067200000000002","last_ts":"1704067200000000002"}` + "\n"
	c.want("", want, "stats", "--service", "auth", dir)
	c.want(span, want, "stats", "-")
	c.want(record("span", 10, "a")+"\n"+record("log", -2, "b")+"\n"+record("metric", 20, "c")+"\n"+record("log", 3, "d"),
		`{"state":"complete","logs":2,"spans":1,"metrics":1,"span_errors":0,"first_ts":"-2","last_ts":"20"}`+"\n", "stats", "-")
	for _, field := range []string{`"status":42`, `"status":{"code":2}`, `"STATUS":"ERROR"`} {
		c.want(strings.Replace(span, "{", "{"+field+",", 1), want, "stats", "-")
	}
	c.want(strings.Replace(span, "{", `{"status":"ERR\u004fR",`, 1), strings.Replace(want, `"span_errors":0`, `"span_errors":1`, 1), "stats", "-")
}

func TestFollowIdle(t *testing.T) {
	c := newCLI(t)
	// No manifest or abort marker. Only the idle timer can end this scan.
	r := c.check(2, "", "stats", "--follow", "--idle-timeout", "50ms", t.TempDir())
	if !strings.Contains(r.diag, "after 50ms idle") || !strings.Contains(r.out, `"state":"incomplete"`) {
		t.Fatal(r)
	}
}

// Start the CLI under a deadline. An assertion before Wait must not
// leave a process behind or outlive the test's temporary files.
func startCLI(t testing.TB, cmd *exec.Cmd) {
	t.Helper()
	must(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Errorf("kill process: %v", err)
			}
			if err := cmd.Wait(); err != nil {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) {
					t.Errorf("wait for process: %v", err)
				}
			}
		}
	})
}

func TestBlockedStreams(t *testing.T) {
	for _, tc := range []struct {
		name string
		sig  syscall.Signal
	}{
		{"open", syscall.SIGTERM},
		{"read", syscall.SIGHUP},
		{"write", syscall.SIGQUIT},
		{"import", syscall.SIGTERM},
		{"csv", syscall.SIGTERM},
		{"report", syscall.SIGINT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCLI(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			path := filepath.Join(t.TempDir(), "input")
			args := []string{"--debug", "-f", path}
			blockedOutput := tc.name == "write" || tc.name == "report"
			if !blockedOutput {
				must(t, syscall.Mkfifo(path, 0600))
			}
			switch tc.name {
			case "write":
				must(t, os.WriteFile(path, bytes.Repeat([]byte(row+"\n"), 30000), 0600))
				args = append(args, "slice")
			case "report":
				dir := c.write(row)
				// A report larger than the pipe forces the encoder to block.
				data, err := json.Marshal(report{Version: 1, ID: "large", Directory: strings.Repeat("x", 4<<20)})
				must(t, err)
				must(t, os.WriteFile(filepath.Join(dir, "report.json"), data, 0600))
				args = []string{"report", dir}
			case "csv":
				args = append(args, "csv", "--fields", "signal")
			case "import":
				args = append(args, "write")
			default:
				args = append(args, "slice")
			}
			cmd := c.command(ctx, args...)
			out, err := cmd.StdoutPipe()
			must(t, err)
			diag, err := cmd.StderrPipe()
			must(t, err)
			startCLI(t, cmd)
			lines := bufio.NewScanner(diag)
			if blockedOutput {
				// Wait for output and then leave the pipe full.
				_, err = io.ReadFull(out, make([]byte, 1))
				must(t, err)
			} else {
				for lines.Scan() {
					if strings.Contains(lines.Text(), "reading "+strconv.Quote(path)) {
						break
					}
				}
				if !strings.Contains(lines.Text(), "reading ") {
					t.Fatal("input never selected")
				}
			}
			if tc.name == "read" {
				writer, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
				for errors.Is(err, syscall.ENXIO) && ctx.Err() == nil {
					time.Sleep(5 * time.Millisecond)
					writer, err = os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
				}
				must(t, err)
				defer closeForTest(t, writer)
				_, err = io.WriteString(writer, row+"\n")
				must(t, err)
			}
			must(t, cmd.Process.Signal(tc.sig))
			var messages []string
			for lines.Scan() {
				messages = append(messages, lines.Text())
			}
			must(t, lines.Err())
			err = cmd.Wait()
			if ctx.Err() != nil || cmd.ProcessState.ExitCode() != 128+int(tc.sig) || !strings.Contains(strings.Join(messages, "\n"), "interrupted by") {
				t.Fatalf("first %s: %v, %v", tc.sig, err, messages)
			}
			if tc.name == "import" {
				if r := c.check(2, "", "report"); !strings.Contains(r.out, `"capture":"incomplete"`) {
					t.Fatal(r)
				}
			}
		})
	}
}

func TestInterruptWrite(t *testing.T) {
	c := newCLI(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	target := filepath.Join(t.TempDir(), "copy.json")
	cmd := c.command(ctx, "write", "--report-file", target)
	in, err := cmd.StdinPipe()
	must(t, err)
	diag, err := cmd.StderrPipe()
	must(t, err)
	startCLI(t, cmd)
	lines := bufio.NewScanner(diag)
	if !lines.Scan() {
		t.Fatalf("missing run directory: %v", lines.Err())
	}
	dir := runPath(t, result{diag: lines.Text()})
	_, err = fmt.Fprintln(in, row)
	must(t, err)
	// Wait for the first append, then leave stdin open and idle.
	for {
		if _, err := os.Stat(filepath.Join(dir, "logs.idx")); err == nil {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("no record received")
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Simulate a competing publisher after the destination preflight.
	must(t, os.WriteFile(target, []byte("existing"), 0600))
	must(t, cmd.Process.Signal(syscall.SIGTERM))
	var diagnostic string
	for lines.Scan() {
		diagnostic += lines.Text() + "\n"
	}
	must(t, lines.Err())
	if !strings.Contains(diagnostic, target) || !strings.Contains(diagnostic, "interrupted by") {
		t.Fatal(diagnostic)
	}
	if err := cmd.Wait(); cmd.ProcessState.ExitCode() != 143 {
		t.Fatalf("write: %v", err)
	}
	readFile(t, dir, "incomplete")
	var saved report
	must(t, json.Unmarshal([]byte(c.check(2, "", "report", dir).out), &saved))
	if saved.Capture != "incomplete" || saved.Logs != 1 || saved.InterruptedBy != int(syscall.SIGTERM) {
		t.Fatalf("interrupted import: %+v", saved)
	}
	if r := c.check(2, "", "slice", dir); r.out != row+"\n" {
		t.Fatal(r)
	}
}

func TestInterruptFollow(t *testing.T) {
	c := newCLI(t)
	c.capture(t, func(dir, endpoint string) int {
		if got := post(t, endpoint, "/v1/logs", protobuf, "", observed(2)); got != 200 {
			t.Fatal(got)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		cmd := c.command(ctx, "stats", "--follow", dir)
		out, err := cmd.StdoutPipe()
		must(t, err)
		startCLI(t, cmd)
		lines := bufio.NewScanner(out)
		if !lines.Scan() || !strings.Contains(lines.Text(), `"state":"running"`) {
			t.Fatal("missing initial statistics")
		}
		must(t, cmd.Process.Signal(os.Interrupt))
		if !lines.Scan() || !strings.Contains(lines.Text(), `"state":"incomplete"`) || !strings.Contains(lines.Text(), `"logs":1`) {
			t.Error("missing final statistics", lines.Text())
		}
		if err := cmd.Wait(); cmd.ProcessState.ExitCode() != 130 {
			t.Fatalf("follow: %v", err)
		}
		return 0
	})
}

func TestFollowAndStats(t *testing.T) {
	c := newCLI(t)
	dir := t.TempDir()
	c.env["DTEL_ID"] = "parent"
	c.env["DTEL_TEST_EXIT"] = "0"
	c.env["DTEL_HOOKS"] = dir
	snapshots := filepath.Join(dir, "snapshots")
	c.env["SNAPSHOTS"] = snapshots
	c.env["DTEL_INPUT"] = "unrelated.ndjson"
	c.env["DTEL_SIGNAL"] = "span"
	// Enter the same Go test binary through main again from the real hook.
	if err := os.WriteFile(filepath.Join(dir, "after-start"), []byte(`#!/bin/sh
export DTEL_TEST_ROLE=cli
exec "$DTEL_BIN" stats --follow > "$SNAPSHOTS"
`), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "after-exit"), []byte(`#!/bin/sh
while ! grep -q '"metrics":2' "$SNAPSHOTS"; do sleep 0.02; done
`), 0700); err != nil {
		t.Fatal(err)
	}
	r := c.check(0, "", "--", os.Args[0], "-test.run=^TestProducer$")
	delete(c.env, "DTEL_INPUT")
	delete(c.env, "DTEL_SIGNAL")
	run := runPath(t, r)
	b, err := os.ReadFile(snapshots)
	must(t, err)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) < 2 || !strings.Contains(lines[0], "running") || !strings.Contains(lines[len(lines)-1], `"span_errors":1`) {
		t.Fatal(lines)
	}
	c.want("", lines[len(lines)-1]+"\n", "stats", run)
	c.want("", c.check(0, "", "slice", run).out, "slice", "--follow", run)
	bad := runPath(t, c.check(2, row+"\n{", "write"))
	c.fails("directory is not finalized", "", "stats", "--follow", "--idle-timeout", "120ms", bad)
	c.fails("--follow requires one run directory", "", "slice", "--follow", "-")
	c.fails("nonnegative idle timeout", "", "slice", "--follow", "--idle-timeout", "-1s", run)
	c.check(0, "", "slice", "--follow", "--idle-timeout", "0", run)
}

func TestSubmit(t *testing.T) {
	c := newCLI(t)
	c.env["DTEL_ID"] = "parent"
	c.env["DTEL_TEST_EXIT"] = "0"
	c.env["OTEL_EXPORTER_OTLP_HEADERS"] = "authorization=Bearer%20private"
	args := []string{"--", os.Args[0], "-test.run=^TestProducer$"}
	plain := runPath(t, c.check(0, "", args...))
	if _, err := os.Stat(filepath.Join(plain, "requests.otlp")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	dir := runPath(t, c.check(0, "", append([]string{"--preserve-otlp"}, args...)...))
	// Replay into a second wrapper and compare the resulting records.
	c.env["TEST_ARCHIVE"] = dir
	replayed := runPath(t, c.check(0, "", "--", "/bin/sh", "-c",
		`DTEL_TEST_ROLE=cli "$DTEL_BIN" submit --endpoint "$DTEL_ENDPOINT" "$TEST_ARCHIVE"`))
	c.want("", c.check(0, "", "slice", dir).out, "slice", replayed)

	t.Run("interrupt submit", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		ready := make(chan struct{}, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Error(err)
				return
			}
			ready <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-ctx.Done():
			}
		}))
		defer srv.Close()
		defer cancel()
		cmd := c.command(ctx, "submit", "--endpoint", srv.URL, dir)
		startCLI(t, cmd)
		select {
		case <-ready:
			must(t, cmd.Process.Signal(syscall.SIGTERM))
		case <-ctx.Done():
			t.Fatal("collector never received the request")
		}
		if err := cmd.Wait(); ctx.Err() != nil || cmd.ProcessState.ExitCode() != 143 {
			t.Fatal(err)
		}
	})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer private" || r.Header.Get("Content-Type") != "application/x-protobuf" {
			t.Error("bad replay headers")
		}
		data, err := io.ReadAll(r.Body)
		if err != nil || len(data) == 0 {
			t.Error("empty replay")
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		switch {
		case strings.HasPrefix(r.URL.Path, "/partial/"):
			if _, err := w.Write([]byte{10, 2, 8, 1}); err != nil {
				t.Error(err)
			}
		case strings.HasPrefix(r.URL.Path, "/warning/"):
			// Explicitly zero rejected records with a warning.
			if _, err := w.Write([]byte{10, 6, 8, 0, 18, 2, 'o', 'k'}); err != nil {
				t.Error(err)
			}
		case strings.HasPrefix(r.URL.Path, "/fail/"):
			w.WriteHeader(503)
		case strings.HasPrefix(r.URL.Path, "/permanent/"):
			w.WriteHeader(400)
		case strings.HasPrefix(r.URL.Path, "/later/"):
			w.Header().Set("Retry-After", time.Now().Add(time.Hour).UTC().Format(http.TimeFormat))
			w.WriteHeader(429)
		case strings.HasPrefix(r.URL.Path, "/redirect/"):
			http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
		case r.URL.Path == "/v1/logs":
			if !bytes.Contains(data, []byte("hello")) {
				t.Error("logs")
			}
		case r.URL.Path == "/v1/traces":
			if !bytes.Contains(data, []byte("charge")) {
				t.Error("traces")
			}
		case r.URL.Path == "/v1/metrics":
			if !bytes.Contains(data, []byte("orders")) {
				t.Error("metrics")
			}
		default:
			t.Error(r.URL.Path)
		}
	}))
	defer server.Close()
	c.fails("complete capture with --preserve-otlp", "", "submit", "--endpoint", server.URL, plain)
	c.fails("one explicit run directory", "", "submit", "--endpoint", server.URL)
	c.env["DTEL_ENDPOINT"] = server.URL
	c.fails("collector base URL", "", "submit", dir)
	c.env["DTEL_SUBMIT_ENDPOINT"] = server.URL
	for _, suffix := range []string{"/?", "/#", "?key=secret", "#fragment"} {
		c.fails("collector base URL", "", "submit", "--endpoint", server.URL+suffix, dir)
	}
	for _, h := range []string{"bad name=private", "x=%00", "x=private%0a", "missing", "content-encoding=gzip"} {
		c.env["OTEL_EXPORTER_OTLP_HEADERS"] = h
		if got := c.check(2, "", "submit", dir); strings.Contains(got.diag, "private") || strings.Contains(got.diag, "batch 1") {
			t.Fatal(got)
		}
	}
	c.env["OTEL_EXPORTER_OTLP_HEADERS"] = "authorization=Bearer%20private,"
	c.want("", "", "submit", dir)
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	if r := c.check(2, "", "submit", "--endpoint", closed.URL+"/private-path", dir); strings.Contains(r.diag, "private-path") || !strings.Contains(r.diag, "connection refused") {
		t.Fatal(r.diag)
	}
	if calls.Load() != 3 {
		t.Fatal(calls.Load())
	}
	c.want("", "", "submit", "--endpoint", server.URL+"/warning", dir)
	if calls.Load() != 6 {
		t.Fatal(calls.Load())
	}
	for _, tc := range []struct {
		path, reason string
		attempts     int32
	}{
		{"/partial", "collector rejected records: 1", 1},
		{"/fail", "HTTP 503", 3},
		{"/permanent", "HTTP 400", 1},
		{"/later", "HTTP 429", 1},
		{"/redirect", "HTTP 307", 1},
	} {
		calls.Store(0)
		r := c.check(2, "", "submit", "--endpoint", server.URL+tc.path, dir)
		if !strings.Contains(r.diag, "batch 1: "+tc.reason) || strings.Contains(r.diag, "private") || calls.Load() != tc.attempts {
			t.Fatal(tc.path, calls.Load(), r.diag)
		}
	}
	calls.Store(0)
	must(t, os.Truncate(filepath.Join(dir, "requests.otlp"), 1))
	c.fails("OTLP checksum mismatch", "", "submit", "--from-batch", "2", dir)
	if calls.Load() != 0 {
		t.Fatal("submitted damaged data")
	}
}

func TestSubmitTimeout(t *testing.T) {
	t.Parallel()
	c := newCLI(t)
	c.env["DTEL_PRESERVE_OTLP"] = "true"
	dir := c.capture(t, func(_, endpoint string) int {
		if got := post(t, endpoint, "/v1/logs", protobuf, "", observed(2)); got != 200 {
			t.Fatal(got)
		}
		return 0
	})
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
		}
		select {
		case <-ctx.Done():
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer cancel()
	cmd := c.command(ctx, "submit", "--endpoint", srv.URL, dir)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState.ExitCode() != 2 || !bytes.Contains(out, []byte("batch 1: collector timed out")) || calls.Load() != 1 {
		t.Fatalf("calls=%d, %v: %s", calls.Load(), err, out)
	}
}

func TestSubmitRetry(t *testing.T) {
	c := newCLI(t)
	c.env["DTEL_PRESERVE_OTLP"] = "true"
	dir := c.capture(t, func(_, endpoint string) int {
		for i := byte(1); i <= 3; i++ {
			if got := post(t, endpoint, "/v1/logs", protobuf, "", observed(i)); got != 200 {
				t.Fatal(got)
			}
		}
		return 0
	})
	for _, code := range []int{408, 429, 502, 503, 504} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := calls.Add(1)
				data, err := io.ReadAll(r.Body)
				// Exhaust batch 2 on the first submit. Resume at 2,
				// retry it once, then deliver batch 3.
				want := []byte{1, 2, 2, 2, 2, 2, 3}
				if err != nil || i > int32(len(want)) || !bytes.Equal(data, observed(want[i-1])) {
					t.Errorf("unexpected request %d: %x %v", i, data, err)
					return
				}
				if i >= 2 && i <= 5 {
					delay := "0"
					if i == 5 && code == 429 {
						delay = "1"
					}
					w.Header().Set("Retry-After", delay)
					w.WriteHeader(code)
				}
			}))
			defer server.Close()
			c := newCLI(t)
			c.env["DTEL_SUBMIT_ENDPOINT"] = server.URL
			c.env["DTEL_FROM_BATCH"] = "4"
			c.fails("exceeds 3 saved batches", "", "submit", dir)
			c.fails(fmt.Sprintf("batch 2: HTTP %d", code), "", "submit", "--from-batch", "1", dir)
			c.env["DTEL_FROM_BATCH"] = "2"
			start := time.Now()
			c.want("", "", "submit", dir)
			if calls.Load() != 7 || code == 429 && time.Since(start) < time.Second {
				t.Fatalf("calls=%d, resume took %v", calls.Load(), time.Since(start))
			}
		})
	}
}

// Run the shipped scripts through main using the bundled captures. The shell
// gets a private PATH entry so every dtel invocation uses this test binary.
func TestExamples(t *testing.T) {
	if os.Getenv("DTEL_TEST_EXAMPLES") != "1" {
		t.Skip("set DTEL_TEST_EXAMPLES=1 with Bash and jq on PATH")
	}
	check := func(name, script string) {
		t.Run(name, func(t *testing.T) {
			c := newCLI(t)
			c.check(0, "", "--", "bash", "-euo", "pipefail", "-c", `
cd examples
work=$DTEL_DIR
ln -s "$DTEL_BIN" "$work/dtel"
export PATH="$work:$PATH" DTEL_TEST_ROLE=cli
`+script)
		})
	}

	check("PetClinicLauncher", `
# Record the arguments before launching Maven or the agent.
mkdir "$work/bin"
ln -s /bin/echo "$work/bin/dtel"
ln -s /bin/echo "$work/bin/mvn"
export PATH="$work/bin:$PATH" PETCLINIC="$work" AGENT="$work/agent.jar"
touch "$work/pom.xml" "$AGENT"
selected=$(petclinic/capture.sh selected "$work/selected")
full=$(petclinic/capture.sh full "$work/full")
[[ $selected == *" -Dtest=PetClinicIntegrationTests,CrashControllerIntegrationTests,PetClinicConcurrencyTests test" ]]
[[ $full == *" mvn "* && $full == *" test" && $full != *"-Dtest="* ]]
`)

	check("PetClinicRegistration", `
# Add the two expected crash requests to the saved registration trace.
jq -c 'if .attr["db.sql.table"] == "types" then .duration_ns="1000000000" else . end' \
  petclinic/registration.ndjson > "$work/rows"
jq -nc '
  {v:1,ts:"1",service:"petclinic",res:{},attr:{"http.route":"/oups","http.response.status_code":500}} |
  (range(2) as $i | . + {trace_id:($i|tostring),span_id:"1"} |
    (. + {signal:"span",kind:"SERVER",name:"GET /oups",status:"ERROR",attr:(.attr + {"http.request.method":"GET"})}),
    (. + {signal:"log",sev_num:17})),
  (. + {signal:"metric",name:"http.server.request.duration",kind:"histogram",temporality:"cumulative",histogram:{count:"2"}})
' >> "$work/rows"
for variant in slow missing; do
  jq -c --arg variant "$variant" 'select($variant == "slow" or .attr["db.operation"] != "UPDATE")' "$work/rows" |
    dtel write --report-file "$work/$variant.json" -
  run=$(jq -er .directory "$work/$variant.json")
  # A write has no command exit. Model a successful Maven command.
  jq '.exit_code = 0' "$work/$variant.json" > "$run/report.json"
  code=0
  petclinic/check.sh "$run" || code=$?
  if [[ $variant == slow ]]; then test "$code" = 0; else test "$code" = 1; fi
done
`)

	check("OpenObserve", `
# Model an unsampled recovery using the two BuildReport series in the sample.
dtel slice --signal metric openobserve/outage.ndjson | jq -s '
  ["healthy","outage","recovery"] as $names |
  {signal_counts:{logs:4,spans:0,metrics:4},
   phases:[$names[] | {phase:.,status:(if .=="outage" then 500 else 200 end),
     traceparent:"-00",span_count:0,unmatched_logs:(if .=="outage" then 2 else 1 end),error_log_count:(if .=="outage" then 1 else 0 end)}],
   metric_series:[.[] | select(.attr.operation=="BuildReport") |
     (if .attr.outcome=="success" then 2 else 1 end) as $count |
     {service,dimensions:.attr,value:$count} |
     . + {name:"dotnet_demo.requests"}, . + {name:"dotnet_demo.operation.duration",histogram:{count:$count}}]}
' > "$work/dashboard"
verify() {
  jq -e --arg mode unsampled --argjson report '{"logs":4,"spans":0,"metrics":4}' \
    --argjson markers '[{"name":"healthy"},{"name":"outage"},{"name":"recovery"}]' -f openobserve/verify.jq
}
verify < "$work/dashboard"
for change in '(.metric_series[] | .value) = 1' \
              '(.metric_series[] | select(.histogram) | .histogram.count) = 1' \
              '.phases[1].error_log_count = 0'; do
  code=0
  jq "$change" "$work/dashboard" | verify || code=$?
  test "$code" = 5
done
`)

	check("WholeRun", `
dtel write --store "$work/runs" --report-file "$work/job.json" openobserve/outage.ndjson
run=$(jq -er .directory "$work/job.json")
DTEL_LIMIT=1 DTEL_FORMAT=otlp-json ./sample.sh "$run" "$work/sample" 100 |
  jq -e '.logs == 9 and .spans == 14 and .span_errors == 4'
DTEL_SIGNAL=log ./export.sh "$run" "$work/export" ndjson
dtel stats "$work/export/rows.ndjson" | jq -e '.logs == 9 and .spans == 14 and .metrics == 3'
reject_archive() {
  code=0
  ./export.sh "$1" "$2/inside" archive || code=$?
  test "$code" = 2
  test ! -e "$run/inside"
}
ln -s "$run" "$work/link"
reject_archive "$run" "$run"
reject_archive "$run" "$work/link"
upper="$work/RUNS/$(basename "$run")"
if [[ $upper -ef $run ]]; then
  reject_archive "$run" "$upper"
  reject_archive "$upper" "$run"
fi
./export.sh "$run" "$work/outside" archive
test -s "$work/outside/run.tar.gz"
`)

	check("Replay", `
# Set the resume point inside the wrapper, after dtel clears inherited options.
DTEL_ID=parent DTEL_TEST_EXIT=0 dtel --preserve-otlp --report-file "$work/job.json" -- \
  "$DTEL_BIN" -test.run=^TestProducer$
run=$(jq -er .directory "$work/job.json")
DTEL_FROM_BATCH=3 COLLECTOR_URL=$DTEL_ENDPOINT ./export.sh "$run" "$work/sent" replay
dtel slice "$run" > "$work/expected"
dtel slice "$work" > "$work/actual"
cmp "$work/expected" "$work/actual"
`)

	check("TimestampOrder", `
jq -nc '
  {v:1,service:"demo",res:{},attr:{}} |
  (. + {signal:"span",kind:"SERVER",ts:("-1000000001","-1","0","999999999","1000000000")}),
  (. + {signal:"log",body:"x",ts:("-1","-10","9","1700000000000000001","1700000000000000000")}),
  (range(1;3) as $n | . + {signal:"metric",ts:((999999998+$n)|tostring),kind:"histogram",
    name:"http.server.request.duration",unit:"s",temporality:"cumulative",
    histogram:{explicitBounds:[0.1],bucketCounts:[$n,0],count:$n}})
' | dtel slice - | jq -L . -es '
  include "panels";
  (server_windows(1) | map(.requests) == [1,1,2,1] and .[1].window_start == "1969-12-31T23:59:59Z") and
  (log_patterns[0] | .first_ts == "-10" and .last_ts == "1700000000000000001") and
  (http_budget(0.1)[0].observations == 2)'
`)
}

// External tools run only in the opt-in integration job. Their input comes
// from dtel's main just as it would in a CI reporting step.
func TestDestinations(t *testing.T) {
	if os.Getenv("DTEL_TEST_EXPORTS") != "1" {
		t.Skip("set DTEL_TEST_EXPORTS=1 with DuckDB, SQLite and PostgreSQL on PATH")
	}
	c := newCLI(t)
	dir := t.TempDir()
	const columns = "ts,service,trace_id,body"
	data := c.check(0, row, "csv", "--fields", columns, "-").out
	empty := strings.Replace(row, `"service":"pay"`, `"service":""`, 1)
	for _, columns := range []string{"missing", "missing,nil,service"} {
		csv := c.check(0, empty, "csv", "--fields", columns, "-").out
		must(t, os.WriteFile(filepath.Join(dir, columns+".csv"), []byte(csv), 0600))
	}
	must(t, os.WriteFile(filepath.Join(dir, "records.csv"), []byte(data), 0600))
	tool := func(name, input string, args ...string) string {
		cmd := exec.CommandContext(t.Context(), name, args...)
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v: %s", name, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	// Keep timestamps and 64-bit IDs as text in every destination.
	want := "1704067200000000001|pay|abcdef0123456789abcdef0123456789|a,\"b\"\nc"
	const sqliteImport = `LC_ALL=C tr -d '\000' < records.csv | cmp records.csv - &&
      sqlite3 -bail run.db 'CREATE TABLE logs(ts TEXT, service TEXT, trace_id TEXT, body TEXT)' \
        '.import --csv --skip 1 records.csv logs'`
	if !strings.Contains(string(readFile(t, "scripts", "README.md")), sqliteImport) {
		t.Fatal("SQLite recipe and integration test differ")
	}
	sqlite := func(data string) error {
		t.Helper()
		must(t, os.WriteFile(filepath.Join(dir, "records.csv"), []byte(data), 0600))
		cmd := exec.CommandContext(t.Context(), "sh", "-c", sqliteImport)
		cmd.Dir = dir
		return cmd.Run()
	}
	const digits = "00000000000000000000000000000123"
	numeric := `{"v":1,"ts":"2","signal":"log","service":"01","trace_id":"` + digits + `","body":"007","res":{},"attr":{}}`
	csv := c.check(0, row+"\n"+numeric+"\n"+strings.Replace(numeric, "007", "1e5", 1), "csv", "--fields", columns, "-").out
	must(t, sqlite(csv))
	if got := tool("sqlite3", "", "run.db", "SELECT * FROM logs WHERE rowid=1"); got != want {
		t.Fatal(got)
	}
	query := "SELECT typeof(ts), typeof(service), service, typeof(trace_id), trace_id, typeof(body), hex(body) FROM logs WHERE rowid>1 ORDER BY rowid"
	prefix := "text|text|01|text|" + digits + "|text|"
	if got := tool("sqlite3", "", "run.db", query); got != prefix+"303037\n"+prefix+"316535" {
		t.Errorf("SQLite changed text fields: %q", got)
	}
	must(t, os.Remove(filepath.Join(dir, "run.db")))
	nul := c.check(0, strings.Replace(numeric, "007", `a\u0000b`, 1), "csv", "--fields", columns, "-").out
	if !strings.Contains(nul, "a\x00b") || sqlite(nul) == nil {
		t.Fatal("SQLite import failed to guard against truncation at NUL")
	}
	if _, err := os.Stat(filepath.Join(dir, "run.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("SQLite started importing invalid input")
	}
	must(t, os.WriteFile(filepath.Join(dir, "records.csv"), []byte(data), 0600))
	tool("duckdb", "", ":memory:", "-c", "COPY (SELECT * FROM read_csv('records.csv',header=true,all_varchar=true,allow_quoted_nulls=false)) TO 'records.parquet' (FORMAT PARQUET)")
	if got := tool("duckdb", "", ":memory:", "-noheader", "-list", "-c", "SELECT * FROM 'records.parquet'"); got != want {
		t.Fatal(got)
	}
	// Private socket only. Do not contact a developer's existing server.
	pg := filepath.Join(dir, "db")
	tool("initdb", "", "-D", pg, "-U", "dtel", "-A", "trust", "--no-locale", "-E", "UTF8")
	tool("pg_ctl", "", "-D", pg, "-l", filepath.Join(dir, "pg.log"), "-o", "-c listen_addresses='' -k .", "-w", "start")
	defer tool("pg_ctl", "", "-D", pg, "-m", "fast", "-w", "stop")
	sql := `CREATE TEMP TABLE logs(ts text,service text,trace_id text,body text);
\copy logs FROM 'records.csv' WITH (FORMAT csv, HEADER true)
SELECT * FROM logs;
`
	psql := func(query string) string {
		return tool("psql", query, "-X", "-qAt", "-v", "ON_ERROR_STOP=1", "-h", pg, "-U", "dtel", "postgres")
	}
	if got := psql(sql); got != want {
		t.Fatal(got)
	}
	for _, fields := range []string{"missing", "missing,nil,service"} {
		path := fields + ".csv"
		where := strings.ReplaceAll(fields, ",", " = '' AND ") + " = ''"
		query := "SELECT count(*) FROM cells WHERE " + where + ";"
		schema := strings.ReplaceAll(fields, ",", " text,") + " text"
		results := map[string]string{
			"sqlite":   tool("sqlite3", ".import --csv "+path+" cells\n"+query+"\n", ":memory:"),
			"duckdb":   tool("duckdb", "", ":memory:", "-noheader", "-list", "-c", "CREATE TABLE cells AS SELECT * FROM read_csv('"+path+"',header=true,all_varchar=true,allow_quoted_nulls=false); "+query),
			"postgres": psql("CREATE TEMP TABLE cells(" + schema + ");\n\\copy cells FROM '" + path + "' WITH (FORMAT csv, HEADER true)\n" + query + "\n"),
		}
		for name, got := range results {
			if got != "1" {
				t.Errorf("%s %s: expected one row of empty strings, got %q", name, fields, got)
			}
		}
	}
}

func TestMarkerAndRunSelection(t *testing.T) {
	c := newCLI(t)
	c.env["TEST_BINARY"] = os.Args[0]
	r := c.check(0, "", "--", "/bin/sh", "-ec", `
 export DTEL_TEST_ROLE=cli
 parent=$("$TEST_BINARY" mark --traceparent "checkout start")
 echo "$parent"
 id=$(echo "$parent" | cut -d- -f2)
 "$TEST_BINARY" mark --trace "$id" "checkout end"
 `)
	parts := strings.Split(strings.TrimSpace(r.out), "-")
	if len(parts) != 4 || parts[0] != "00" || len(parts[1]) != 32 || len(parts[2]) != 16 || parts[3] != "01" {
		t.Fatal(r)
	}
	dir := runPath(t, r)
	files, err := os.ReadDir(filepath.Join(dir, "markers"))
	if err != nil || len(files) != 2 {
		t.Fatal(files, err)
	}
	var names []string
	for _, f := range files {
		var m struct {
			Name  string
			Trace string `json:"trace_id"`
		}
		must(t, json.Unmarshal(readFile(t, filepath.Join(dir, "markers"), f.Name()), &m))
		if m.Trace != parts[1] {
			t.Fatal(m.Trace)
		}
		names = append(names, m.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"checkout end", "checkout start"}) {
		t.Fatal(names)
	}
	c.env["DTEL_DIR"], c.env["DTEL_ID"] = dir, filepath.Base(dir)
	c.fails("nonzero trace ID", "", "mark", "--trace", strings.Repeat("0", 32), "zero")
	delete(c.env, "DTEL_DIR")
	c.fails("mark requires a wrapped command", "", "mark", "no parent")
	c.fails("32-digit hexadecimal run ID", "", "--run-id", "../bad", "report")
	run := c.write(row)
	id := filepath.Base(run)
	c.want("", row+"\n", "--run-id", id)
	c.want("", c.check(0, "", "report", run).out, "report", "--run-id", id)
	c.env["DTEL_RUN_ID"] = id
	c.want("", row+"\n", "slice")
	c.want(span, span+"\n", "slice", "-")
}
