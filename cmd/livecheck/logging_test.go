package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: levelOff}))
}

func jsonLogger(w io.Writer) *slog.Logger {
	logger, err := newLogger(w, slog.LevelInfo, "json")
	if err != nil {
		panic(err)
	}
	return logger
}

func TestParseLevel(t *testing.T) {
	tests := map[string]slog.Level{
		"":        slog.LevelInfo,
		"info":    slog.LevelInfo,
		" DEBUG ": slog.LevelDebug,
		"warn":    slog.LevelWarn,
		"error":   slog.LevelError,
		"off":     levelOff,
		" OFF ":   levelOff,
	}
	for input, want := range tests {
		got, err := parseLevel(input)
		if err != nil || got != want {
			t.Errorf("parseLevel(%q) = %v, %v; want %v", input, got, err, want)
		}
	}
	for _, invalid := range []string{"verbose", "none", "warning"} {
		if _, err := parseLevel(invalid); err == nil {
			t.Errorf("parseLevel(%q) error = nil, want error", invalid)
		}
	}
}

func TestLoggerFromEnvRejectsInvalidFormat(t *testing.T) {
	env := map[string]string{envLogFormat: "xml"}
	if _, err := loggerFromEnv(func(k string) string { return env[k] }, &bytes.Buffer{}); err == nil {
		t.Fatal("loggerFromEnv() error = nil, want error for invalid format")
	}
}

func runWithEnv(t *testing.T, env map[string]string, endpoints []endpoint) (code int, output string) {
	t.Helper()
	path := writeEndpoints(t, endpoints)
	var out bytes.Buffer
	code = runApp(context.Background(), []string{"--endpoints-file=" + path}, &out, func(k string) string { return env[k] })
	return code, out.String()
}

func TestLogLevelFiltering(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	failing := []endpoint{{Name: "bad", URL: server.URL}}

	tests := []struct {
		level string
		want  []string
		avoid []string
	}{
		{level: "off"},
		{level: "error"},
		{level: "warn", want: []string{`"level":"WARN"`, `"msg":"endpoint check"`, `"msg":"run summary"`}, avoid: []string{`"msg":"starting"`}},
		{level: "info", want: []string{`"msg":"starting"`, `"msg":"endpoint check"`, `"msg":"run summary"`}},
		{level: "debug", want: []string{`"msg":"starting"`, `"msg":"run summary"`}},
	}
	for _, test := range tests {
		t.Run(test.level, func(t *testing.T) {
			code, output := runWithEnv(t, map[string]string{envLogLevel: test.level}, failing)
			if code != 1 {
				t.Fatalf("code = %d, want 1", code)
			}
			if len(test.want) == 0 && output != "" {
				t.Fatalf("output = %q, want none", output)
			}
			for _, want := range test.want {
				if !strings.Contains(output, want) {
					t.Errorf("output missing %q: %s", want, output)
				}
			}
			for _, avoid := range test.avoid {
				if strings.Contains(output, avoid) {
					t.Errorf("output contains %q: %s", avoid, output)
				}
			}
		})
	}
}

func TestPassingRunIsInfoAndHiddenAtWarn(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	passing := []endpoint{{URL: server.URL}}

	_, output := runWithEnv(t, nil, passing)
	for _, want := range []string{`"level":"INFO"`, `"msg":"endpoint check"`, `"result":"pass"`, `"ok":true`} {
		if !strings.Contains(output, want) {
			t.Errorf("output missing %q: %s", want, output)
		}
	}
	if _, output = runWithEnv(t, map[string]string{envLogLevel: "warn"}, passing); output != "" {
		t.Fatalf("output = %q, want none for a passing run at warn", output)
	}
}

func TestOutputIsStructuredJSONByDefaultAndTextOnRequest(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	failing := []endpoint{{Name: "bad", URL: server.URL}}

	_, output := runWithEnv(t, nil, failing)
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("line %q is not JSON: %v", line, err)
		}
		for _, key := range []string{"time", "level", "msg"} {
			if _, ok := record[key]; !ok {
				t.Errorf("line %q missing %q", line, key)
			}
		}
	}

	_, output = runWithEnv(t, map[string]string{envLogFormat: "text"}, failing)
	for _, want := range []string{"level=INFO msg=starting", "level=WARN msg=\"endpoint check\"", "result=fail"} {
		if !strings.Contains(output, want) {
			t.Errorf("output missing %q: %s", want, output)
		}
	}
}

func TestRecordFieldsAndLevelOffSilencesAll(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	endpoints := []endpoint{{Name: "gone", URL: server.URL, ExpectedStatus: http.StatusNotFound}}

	_, output := runWithEnv(t, nil, endpoints)
	var records []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	if len(records) != 3 || records[0]["msg"] != "starting" {
		t.Fatalf("output = %q, want a starting record, one endpoint record and a summary", output)
	}
	endpointRec, summary := records[1], records[2]
	if endpointRec["type"] != "endpoint" || endpointRec["name"] != "gone" || endpointRec["result"] != "pass" || endpointRec["status"] != float64(404) {
		t.Fatalf("endpoint record = %v, want a passing record with name and status", endpointRec)
	}
	if summary["type"] != "summary" || summary["endpoints_checked"] != float64(1) || summary["ok"] != true {
		t.Fatalf("summary = %v, want one checked endpoint and ok", summary)
	}

	code, output := runWithEnv(t, map[string]string{envLogLevel: "off"}, []endpoint{{URL: server.URL}})
	if code != 1 || output != "" {
		t.Fatalf("code = %d, output = %q; want exit 1 and no output", code, output)
	}
}

func TestInvalidLogEnvExitsWithUsageError(t *testing.T) {
	code, output := runWithEnv(t, map[string]string{envLogLevel: "loud"}, []endpoint{{URL: "https://example.test"}})
	if code != 2 || output != "" {
		t.Fatalf("code = %d, output = %q; want 2 and no output", code, output)
	}
}
