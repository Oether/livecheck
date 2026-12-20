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

func TestParseLevel(t *testing.T) {
	tests := map[string]slog.Level{
		"":        slog.LevelInfo,
		"info":    slog.LevelInfo,
		" DEBUG ": slog.LevelDebug,
		"warn":    slog.LevelWarn,
		"warning": slog.LevelWarn,
		"error":   slog.LevelError,
		"off":     levelOff,
		"None":    levelOff,
	}
	for input, want := range tests {
		got, err := parseLevel(input)
		if err != nil || got != want {
			t.Errorf("parseLevel(%q) = %v, %v; want %v", input, got, err, want)
		}
	}
	if _, err := parseLevel("verbose"); err == nil {
		t.Error("parseLevel(verbose) error = nil, want error")
	}
}

func TestLoggerFromEnvRejectsInvalidFormat(t *testing.T) {
	env := map[string]string{envLogFormat: "xml"}
	if _, err := loggerFromEnv(func(k string) string { return env[k] }, &bytes.Buffer{}); err == nil {
		t.Fatal("loggerFromEnv() error = nil, want error for invalid format")
	}
}

func runWithEnv(t *testing.T, env map[string]string, endpoints []endpoint) (code int, stdout, stderr string) {
	t.Helper()
	path := writeEndpoints(t, endpoints)
	var out, logs bytes.Buffer
	code = runApp(context.Background(), []string{"--endpoints-file=" + path}, &out, &logs, func(k string) string { return env[k] })
	return code, out.String(), logs.String()
}

func TestLogLevelFiltering(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	endpoints := []endpoint{{Name: "bad", URL: server.URL}}

	tests := []struct {
		level     string
		wantEmpty bool
		want      []string
		avoid     []string
	}{
		{level: "off", wantEmpty: true},
		{level: "error", wantEmpty: true},
		{level: "warn", want: []string{`"level":"WARN"`, "endpoint check failed"}, avoid: []string{"run completed", "starting"}},
		{level: "info", want: []string{"starting", "run completed", "endpoint check failed"}},
		{level: "debug", want: []string{"starting", "run completed"}},
	}
	for _, test := range tests {
		t.Run(test.level, func(t *testing.T) {
			code, _, logs := runWithEnv(t, map[string]string{envLogLevel: test.level}, endpoints)
			if code != 1 {
				t.Fatalf("code = %d, want 1", code)
			}
			if test.wantEmpty && logs != "" {
				t.Fatalf("logs = %q, want none", logs)
			}
			for _, want := range test.want {
				if !strings.Contains(logs, want) {
					t.Errorf("logs missing %q: %s", want, logs)
				}
			}
			for _, avoid := range test.avoid {
				if strings.Contains(logs, avoid) {
					t.Errorf("logs contain %q: %s", avoid, logs)
				}
			}
		})
	}
}

func TestDebugLogsPassingEndpoints(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	_, _, logs := runWithEnv(t, map[string]string{envLogLevel: "debug"}, []endpoint{{URL: server.URL}})
	if !strings.Contains(logs, "endpoint check passed") {
		t.Fatalf("logs = %s, want debug record for passing endpoint", logs)
	}
	_, _, logs = runWithEnv(t, nil, []endpoint{{URL: server.URL}})
	if strings.Contains(logs, "endpoint check passed") {
		t.Fatalf("logs = %s, debug record must be hidden at default level", logs)
	}
}

func TestLogsAreJSONByDefaultAndTextOnRequest(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	endpoints := []endpoint{{Name: "bad", URL: server.URL}}

	_, _, logs := runWithEnv(t, nil, endpoints)
	lines := strings.Split(strings.TrimSpace(logs), "\n")
	for _, line := range lines {
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("log line %q is not JSON: %v", line, err)
		}
		for _, key := range []string{"time", "level", "msg"} {
			if _, ok := record[key]; !ok {
				t.Errorf("log line %q missing %q", line, key)
			}
		}
	}

	_, _, logs = runWithEnv(t, map[string]string{envLogFormat: "text"}, endpoints)
	if !strings.Contains(logs, "level=INFO msg=starting") {
		t.Fatalf("logs = %s, want slog text format", logs)
	}
}

func TestLoggingDoesNotChangeStdout(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	endpoints := []endpoint{{URL: server.URL, ExpectedStatus: http.StatusNotFound}}

	_, off, _ := runWithEnv(t, map[string]string{envLogLevel: "off"}, endpoints)
	_, debug, _ := runWithEnv(t, map[string]string{envLogLevel: "debug"}, endpoints)
	var offRecord, debugRecord endpointRecord
	first, _, _ := strings.Cut(off, "\n")
	second, _, _ := strings.Cut(debug, "\n")
	if err := json.Unmarshal([]byte(first), &offRecord); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(second), &debugRecord); err != nil {
		t.Fatal(err)
	}
	if offRecord.Result != resultPass || debugRecord.Result != resultPass || offRecord.Type != "endpoint" {
		t.Fatalf("stdout records differ: %q vs %q", first, second)
	}
	if strings.Count(off, "\n") != 2 || strings.Count(debug, "\n") != 2 {
		t.Fatalf("stdout must contain one endpoint record and one summary; got %q and %q", off, debug)
	}
}

func TestInvalidLogEnvExitsWithUsageError(t *testing.T) {
	code, out, _ := runWithEnv(t, map[string]string{envLogLevel: "loud"}, []endpoint{{URL: "https://example.test"}})
	if code != 2 || out != "" {
		t.Fatalf("code = %d, stdout = %q; want 2 and no output", code, out)
	}
}
