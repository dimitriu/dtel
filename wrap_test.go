package main

import (
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	common "go.opentelemetry.io/proto/otlp/common/v1"
	logs "go.opentelemetry.io/proto/otlp/logs/v1"
	metrics "go.opentelemetry.io/proto/otlp/metrics/v1"
	resource "go.opentelemetry.io/proto/otlp/resource/v1"
	trace "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

// The test executable plays both roles so this exercises real process
// inheritance, a real TCP listener, and the wrapper's actual exit status.
func TestWrap(t *testing.T) {
	switch os.Getenv("DTEL_TEST_ROLE") {
	case "producer":
		produce(t)
		fmt.Println("workload stdout")
		os.Exit(17)
	case "wrapper":
		os.Setenv("DTEL_TEST_ROLE", "producer")
		os.Args = []string{"dtel", "--", os.Args[0], "-test.run=^TestWrap$"}
		main()
		return
	}
	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWrap$")
	cmd.Env = append(os.Environ(), "DTEL_TEST_ROLE=wrapper", "DTEL_STORE="+dir, "DTEL_ID=parent",
		"OTEL_EXPORTER_OTLP_HEADERS=secret", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=https://example.invalid",
		"OTEL_EXPORTER_OTLP_METRICS_HEADERS=secret", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL=grpc")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err == nil || cmd.ProcessState.ExitCode() != 17 || stdout.String() != "workload stdout\n" {
		t.Fatalf("exit %v stdout %q stderr %q", err, stdout.String(), stderr.String())
	}
	runs, err := os.ReadDir(dir)
	if err != nil || len(runs) != 1 || len(runs[0].Name()) != 32 {
		t.Fatal(runs, err)
	}
	path := filepath.Join(dir, runs[0].Name())
	got := invoke(t, "", "csv", "-f", path, "--fields", "sig,ts,svc,body,status,duration_ns,val")
	want := "sig,ts,svc,body,status,duration_ns,val\nlog,12,checkout,hello,,,\nspan,15,checkout,,ERROR,5,\nmetric,16,checkout,,,,9007199254740993\n"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func produce(t *testing.T) {
	endpoint := os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")
	if !strings.HasPrefix(endpoint, "http://127.0.0.1:") || os.Getenv("DTEL_ENDPOINT") != endpoint ||
		os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL") != "http/protobuf" || os.Getenv("DTEL_PARENT_ID") != "parent" ||
		os.Getenv("DTEL_ID") != filepath.Base(os.Getenv("DTEL_DIR")) {
		t.Fatal("missing execution context")
	}
	for _, key := range []string{"OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_HEADERS", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"} {
		if _, ok := os.LookupEnv(key); ok {
			t.Fatalf("inherited %s", key)
		}
	}
	str := func(s string) *common.AnyValue {
		return &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: s}}
	}
	res := &resource.Resource{Attributes: []*common.KeyValue{{Key: "service.name", Value: str("checkout")}}}
	log := &logs.LogRecord{TimeUnixNano: 12, Body: str("hello")}
	span := &trace.Span{Name: "charge", StartTimeUnixNano: 10, EndTimeUnixNano: 15, Status: &trace.Status{Code: trace.Status_STATUS_CODE_ERROR}}
	point := &metrics.NumberDataPoint{TimeUnixNano: 16, Value: &metrics.NumberDataPoint_AsInt{AsInt: 9007199254740993}}
	metric := &metrics.Metric{Name: "orders", Data: &metrics.Metric_Gauge{Gauge: &metrics.Gauge{DataPoints: []*metrics.NumberDataPoint{point}}}}
	requests := map[string]proto.Message{
		"logs":    &logs.LogsData{ResourceLogs: []*logs.ResourceLogs{{Resource: res, ScopeLogs: []*logs.ScopeLogs{{LogRecords: []*logs.LogRecord{log}}}}}},
		"traces":  &trace.TracesData{ResourceSpans: []*trace.ResourceSpans{{Resource: res, ScopeSpans: []*trace.ScopeSpans{{Spans: []*trace.Span{span}}}}}},
		"metrics": &metrics.MetricsData{ResourceMetrics: []*metrics.ResourceMetrics{{Resource: res, ScopeMetrics: []*metrics.ScopeMetrics{{Metrics: []*metrics.Metric{metric}}}}}},
	}
	client := http.Client{Timeout: 3 * time.Second}
	for path, message := range requests {
		body, err := proto.Marshal(message)
		if err != nil {
			t.Fatal(err)
		}
		if path == "traces" {
			var buf bytes.Buffer
			gz := gzip.NewWriter(&buf)
			if _, err := gz.Write(body); err != nil {
				t.Fatal(err)
			}
			if err := gz.Close(); err != nil {
				t.Fatal(err)
			}
			body = buf.Bytes()
		}
		req, err := http.NewRequest("POST", endpoint+"/v1/"+path, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-protobuf")
		if path == "traces" {
			req.Header.Set("Content-Encoding", "gzip")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		reply, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 200 || len(reply) != 0 || resp.Header.Get("Content-Type") != "application/x-protobuf" {
			t.Fatal(path, resp.Status, err, string(reply))
		}
	}
}

func TestIndependentWrappers(t *testing.T) {
	t.Setenv("DTEL_TEST_EMPTY_RUN", "1")
	t.Setenv("DTEL_STORE", t.TempDir())
	t.Setenv("DTEL_DEBUG", "true")
	dir := t.TempDir()
	for _, name := range []string{"one", "two"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(dir, name)
			got := invoke(t, "", "--store", path, "--debug=false", "--", os.Args[0], "-test.run=^TestChildOK$")
			if !strings.Contains(got, "PASS") {
				t.Fatal(got)
			}
			if rows := invoke(t, "", "slice", "--store", path); rows != "" {
				t.Fatal(rows)
			}
		})
	}
}

func TestChildOK(t *testing.T) {
	// This is the workload for TestIndependentWrappers.
	if os.Getenv("DTEL_TEST_EMPTY_RUN") != "1" {
		return
	}
	if os.Getenv("DTEL_DEBUG") != "false" || os.Getenv("DTEL_STORE") != filepath.Dir(os.Getenv("DTEL_DIR")) {
		t.Fatal("wrapper options missing from child environment")
	}
	if os.Getenv("DTEL_ENDPOINT") == "" {
		t.Fatal("missing endpoint")
	}
}
