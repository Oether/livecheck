package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestLoadEndpoints(t *testing.T) {
	path := filepath.Join(t.TempDir(), "endpoints.json")
	if err := os.WriteFile(path, []byte(`[{"url":"https://example.test"},{"name":"gone","url":"https://example.test/gone","expectedStatus":404}]`), 0600); err != nil {
		t.Fatal(err)
	}

	endpoints, err := loadEndpoints(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(endpoints) != 2 || endpoints[0].ExpectedStatus != 0 || endpoints[1].ExpectedStatus != http.StatusNotFound {
		t.Fatalf("loadEndpoints() = %#v, want default 2xx and configured 404", endpoints)
	}
}

func TestLoadEndpointsRejectsEmptyOrInvalidConfig(t *testing.T) {
	tests := []struct {
		name string
		data string
	}{
		{name: "empty list", data: `[]`},
		{name: "relative URL", data: `[{"url":"/health"}]`},
		{name: "invalid status", data: `[{"url":"https://example.test","expectedStatus":700}]`},
		{name: "trailing value", data: `[{"url":"https://example.test"}] {}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "endpoints.json")
			if err := os.WriteFile(path, []byte(test.data), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := loadEndpoints(path); err == nil {
				t.Fatal("loadEndpoints() error = nil, want validation error")
			}
		})
	}
}

func TestEndpointUsesGETAndCountsResponseBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("request method = %s, want GET", r.Method)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("hello"))
	}))
	defer server.Close()

	result := checkEndpoint(context.Background(), server.Client(), endpoint{URL: server.URL, ExpectedStatus: http.StatusOK})
	if result.Err != nil || result.Status != http.StatusOK || result.BodyBytes != 5 {
		t.Fatalf("checkEndpoint() = %#v, want 200 with 5 body bytes", result)
	}
	if got := endpointRecordFor(result).ResponseSize; got != "5 B" {
		t.Fatalf("response size = %q, want %q", got, "5 B")
	}
}

func TestExpectedNonSuccessStatusPasses(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()

	result := checkEndpoint(context.Background(), server.Client(), endpoint{URL: server.URL, ExpectedStatus: http.StatusNotFound})
	if got := endpointRecordFor(result).Result; got != "pass" {
		t.Fatalf("result = %q, want pass for expected 404", got)
	}
}

func TestDefaultExpectationAcceptsAll2xxStatuses(t *testing.T) {
	for _, status := range []int{200, 201, 202, 204, 299} {
		if !statusMatches(status, 0) {
			t.Errorf("statusMatches(%d, default) = false, want true", status)
		}
	}
	for _, status := range []int{199, 300, 404, 500} {
		if statusMatches(status, 0) {
			t.Errorf("statusMatches(%d, default) = true, want false", status)
		}
	}
	if got := expectedStatusLabel(0); got != "2xx" {
		t.Fatalf("default expected status label = %q, want 2xx", got)
	}
}

func TestConfiguredExpectedStatusRemainsExact(t *testing.T) {
	if !statusMatches(http.StatusNotFound, http.StatusNotFound) {
		t.Fatal("expected 404 did not match actual 404")
	}
	if statusMatches(http.StatusOK, http.StatusNotFound) {
		t.Fatal("expected 404 matched actual 200")
	}
}

func TestEndpointDoesNotFollowRedirects(t *testing.T) {
	var followed atomic.Bool
	finalServer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		followed.Store(true)
	}))
	defer finalServer.Close()
	redirectServer := httptest.NewServer(http.RedirectHandler(finalServer.URL, http.StatusFound))
	defer redirectServer.Close()
	client := noRedirectClient(redirectServer.Client())

	result := checkEndpoint(context.Background(), client, endpoint{URL: redirectServer.URL})
	record := endpointRecordFor(result)
	if followed.Load() || result.Status != http.StatusFound || record.Result != resultFail {
		t.Fatalf("result = %#v, record = %#v; want unfollowed 302 failing the default 2xx", result, record)
	}
	if record.RedirectLocation != finalServer.URL || !strings.Contains(record.Error, finalServer.URL) {
		t.Fatalf("record = %#v, want redirect location %q reported", record, finalServer.URL)
	}

	result = checkEndpoint(context.Background(), client, endpoint{URL: redirectServer.URL, ExpectedStatus: http.StatusFound})
	if got := endpointRecordFor(result).Result; got != resultPass {
		t.Fatalf("result = %q, want pass for expected 302", got)
	}
}

func noRedirectClient(client *http.Client) *http.Client {
	copied := *client
	copied.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &copied
}

func TestRunFailsOnRedirectByDefault(t *testing.T) {
	server := httptest.NewServer(http.RedirectHandler("https://example.test/new", http.StatusMovedPermanently))
	defer server.Close()
	path := writeEndpoints(t, []endpoint{{URL: server.URL}})
	var output strings.Builder
	if code := run([]string{"--endpoints-file=" + path}, &output); code != 1 {
		t.Fatalf("run() = %d, want 1; output: %s", code, output.String())
	}
	if !strings.Contains(output.String(), `"redirect_location":"https://example.test/new"`) {
		t.Fatalf("output = %s, want redirect location", output.String())
	}
}

func TestCancelledRunReportsSkippedEndpoints(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var output strings.Builder
	endpoints := []endpoint{{Name: "a", URL: server.URL}, {Name: "b", URL: server.URL}}
	if runPass(ctx, server.Client(), endpoints, 1, &output, nil, discardLogger()) {
		t.Fatal("runPass() = true, want false for a cancelled run")
	}
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("output = %s, want 2 endpoint records and a summary", output.String())
	}
	for _, line := range lines[:2] {
		var record endpointRecord
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatal(err)
		}
		if record.Result != resultSkipped || record.URL != server.URL || record.Error == "" {
			t.Fatalf("record = %#v, want skipped with URL and error", record)
		}
	}
	var summary summaryRecord
	if err := json.Unmarshal([]byte(lines[2]), &summary); err != nil {
		t.Fatal(err)
	}
	if summary.EndpointsChecked != 0 || summary.EndpointsSkipped != 2 {
		t.Fatalf("summary = %#v, want 0 checked and 2 skipped", summary)
	}
}

func TestMetricsEndpointExposesCheckResults(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("hello"))
	}))
	defer server.Close()

	collector := newMetrics()
	metricsServer, address, err := startMetricsServer("127.0.0.1:0", collector.registry)
	if err != nil {
		t.Fatal(err)
	}
	defer shutdownServer(metricsServer)

	endpoints := []endpoint{{Name: "good", URL: server.URL}, {Name: "bad", URL: server.URL + "/missing"}}
	if runPass(context.Background(), server.Client(), endpoints, 2, io.Discard, collector, discardLogger()) {
		t.Fatal("runPass() = true, want false because one endpoint returns 404")
	}

	body := httpGet(t, "http://"+address+"/metrics")
	for _, want := range []string{
		`livecheck_endpoint_up{name="good",url="` + server.URL + `"} 1`,
		`livecheck_endpoint_up{name="bad",url="` + server.URL + `/missing"} 0`,
		`livecheck_endpoint_status_code{name="bad",url="` + server.URL + `/missing"} 404`,
		`livecheck_endpoint_response_size_bytes{name="good",url="` + server.URL + `"} 5`,
		`livecheck_endpoint_checks_total{name="good",result="pass",url="` + server.URL + `"} 1`,
		`livecheck_runs_total{result="fail"} 1`,
		`livecheck_endpoint_duration_seconds_count{name="good"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("metrics output missing %q", want)
		}
	}
	if got := httpGet(t, "http://"+address+"/healthz"); got != "ok\n" {
		t.Fatalf("/healthz = %q, want ok", got)
	}
}

func TestDaemonRunsRepeatedlyAndStopsOnCancel(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	defer server.Close()
	path := writeEndpoints(t, []endpoint{{URL: server.URL}})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- runWithContext(ctx, []string{"--endpoints-file=" + path, "--interval=10ms"}, io.Discard)
	}()
	deadline := time.After(5 * time.Second)
	for requests.Load() < 3 {
		select {
		case <-deadline:
			t.Fatalf("requests = %d, want at least 3 passes", requests.Load())
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("runWithContext() = %d, want 0 on clean shutdown", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not stop after cancellation")
	}
}

func TestMetricsAddrRequiresInterval(t *testing.T) {
	path := writeEndpoints(t, []endpoint{{URL: "https://example.test"}})
	if code := run([]string{"--endpoints-file=" + path, "--metrics-addr=:0"}, io.Discard); code != 2 {
		t.Fatalf("run() = %d, want usage error 2", code)
	}
}

func writeEndpoints(t *testing.T, endpoints []endpoint) string {
	t.Helper()
	data, err := json.Marshal(endpoints)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "endpoints.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func httpGet(t *testing.T, address string) string {
	t.Helper()
	response, err := http.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestRunReturnsZeroForExpected404(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	path := filepath.Join(t.TempDir(), "endpoints.json")
	data, err := json.Marshal([]endpoint{{URL: server.URL, ExpectedStatus: http.StatusNotFound}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	if code := run([]string{"--endpoints-file=" + path}, &output); code != 0 {
		t.Fatalf("run() = %d, want success; output: %s", code, output.String())
	}
	if !strings.Contains(output.String(), `"result":"pass"`) {
		t.Fatalf("output = %s, want a passing result", output.String())
	}
}

func TestRunAcceptsCreatedByDefault(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "endpoints.json")
	data, err := json.Marshal([]endpoint{{URL: server.URL}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	if code := run([]string{"--endpoints-file=" + path}, &output); code != 0 {
		t.Fatalf("run() = %d, want success for 201; output: %s", code, output.String())
	}
	if !strings.Contains(output.String(), `"expected_status":"2xx"`) {
		t.Fatalf("output = %s, want the default 2xx expectation", output.String())
	}
}

func TestRunEndpointsBoundsConcurrency(t *testing.T) {
	const limit = 3
	var active atomic.Int32
	var maximum atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		current := active.Add(1)
		for previous := maximum.Load(); current > previous && !maximum.CompareAndSwap(previous, current); previous = maximum.Load() {
		}
		time.Sleep(20 * time.Millisecond)
		active.Add(-1)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	endpoints := make([]endpoint, 12)
	for index := range endpoints {
		endpoints[index] = endpoint{URL: server.URL, ExpectedStatus: http.StatusOK}
	}
	results := runEndpoints(context.Background(), server.Client(), endpoints, limit)
	if int(maximum.Load()) > limit {
		t.Fatalf("maximum concurrent requests = %d, want at most %d", maximum.Load(), limit)
	}
	for index, result := range results {
		if result.Status != http.StatusOK || result.Err != nil {
			t.Fatalf("result %d = %#v, want 200", index, result)
		}
	}
}

func TestRunReturnsNonzeroOnMismatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "broken", http.StatusInternalServerError)
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "endpoints.json")
	data, _ := json.Marshal([]endpoint{{URL: server.URL, ExpectedStatus: http.StatusOK}})
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	if code := run([]string{"--endpoints-file=" + path}, &output); code == 0 {
		t.Fatalf("run() = 0, want failure; output: %s", output.String())
	}
	if !strings.Contains(output.String(), `"status":500`) || !strings.Contains(output.String(), `"response_size"`) {
		t.Fatalf("output = %s, want status and response size", output.String())
	}
}

func TestRunOutputsAggregateSummary(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("abc"))
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "endpoints.json")
	data, err := json.Marshal([]endpoint{{URL: server.URL}, {URL: server.URL}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	var output strings.Builder
	if code := run([]string{"--endpoints-file=" + path}, &output); code != 0 {
		t.Fatalf("run() = %d, want success; output: %s", code, output.String())
	}

	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	var summary summaryRecord
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &summary); err != nil {
		t.Fatalf("decode final summary: %v", err)
	}
	if summary.Type != "summary" || summary.EndpointsChecked != 2 || summary.TotalResponseBytes != 6 || summary.TotalResponseSize != "6 B" {
		t.Fatalf("summary = %#v, want 2 endpoints and 6 B total", summary)
	}
}

func TestFormatSize(t *testing.T) {
	for _, test := range []struct {
		bytes int64
		want  string
	}{
		{bytes: 0, want: "0 B"},
		{bytes: 512, want: "512 B"},
		{bytes: 1536, want: "1.5 KiB"},
		{bytes: 1024*1024 - 1, want: "1.0 MiB"},
		{bytes: 2 * 1024 * 1024, want: "2.0 MiB"},
		{bytes: 3 * 1024 * 1024 * 1024, want: "3.0 GiB"},
	} {
		if got := formatSize(test.bytes); got != test.want {
			t.Errorf("formatSize(%d) = %q, want %q", test.bytes, got, test.want)
		}
	}
}

func TestRunHandlesBodyReadErrorGracefully(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       failingReadCloser{Reader: io.MultiReader(strings.NewReader("hello"), errorReader{})},
			Header:     make(http.Header),
		}, nil
	})}

	result := checkEndpoint(context.Background(), client, endpoint{URL: "https://example.test", ExpectedStatus: http.StatusOK})
	record := endpointRecordFor(result)
	if record.Result != "fail" {
		t.Fatalf("result = %q, want fail", record.Result)
	}
	if result.BodyBytes != 5 {
		t.Fatalf("body bytes = %d, want 5 before read failure", result.BodyBytes)
	}
	if record.Error == "" {
		t.Fatal("error = empty, want body read failure")
	}
}

func TestCheckEndpointRecordsRequestError(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("dial failed")
	})}

	result := checkEndpoint(context.Background(), client, endpoint{URL: "https://example.test", ExpectedStatus: http.StatusOK})
	record := endpointRecordFor(result)
	if record.Result != "fail" || record.Error == "" {
		t.Fatalf("record = %#v, want failed result with error", record)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (function roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return function(request)
}

type errorReader struct{}

func (errorReader) Read([]byte) (int, error) {
	return 0, errors.New("body read failed")
}

type failingReadCloser struct {
	io.Reader
}

func (failingReadCloser) Close() error {
	return nil
}
