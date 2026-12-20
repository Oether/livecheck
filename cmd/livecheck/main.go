package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

type endpoint struct {
	Name           string `json:"name,omitempty"`
	URL            string `json:"url"`
	ExpectedStatus int    `json:"expectedStatus,omitempty"`
}

type endpointResult struct {
	endpoint
	Attempted bool
	Status    int
	BodyBytes int64
	Latency   time.Duration
	Location  string
	Err       error
}

type endpointRecord struct {
	Type             string `json:"type"`
	Name             string `json:"name,omitempty"`
	URL              string `json:"url"`
	ExpectedStatus   string `json:"expected_status"`
	Status           int    `json:"status,omitempty"`
	RedirectLocation string `json:"redirect_location,omitempty"`
	Result           string `json:"result"`
	LatencyMillis    int64  `json:"latency_ms"`
	ResponseBytes    int64  `json:"response_size_bytes"`
	ResponseSize     string `json:"response_size"`
	Error            string `json:"error,omitempty"`
}

type summaryRecord struct {
	Type               string `json:"type"`
	OK                 bool   `json:"ok"`
	EndpointsChecked   int    `json:"endpoints_checked"`
	EndpointsFailed    int    `json:"endpoints_failed"`
	EndpointsSkipped   int    `json:"endpoints_skipped"`
	TotalResponseBytes int64  `json:"total_response_size_bytes"`
	TotalResponseSize  string `json:"total_response_size"`
	DurationMillis     int64  `json:"duration_ms"`
}

const (
	resultPass    = "pass"
	resultFail    = "fail"
	resultSkipped = "skipped"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout))
}

func run(arguments []string, output io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runWithContext(ctx, arguments, output)
}

func runWithContext(ctx context.Context, arguments []string, output io.Writer) int {
	return runApp(ctx, arguments, output, os.Getenv)
}

// runApp writes every record, results and operational logs alike, to output.
func runApp(ctx context.Context, arguments []string, output io.Writer, getenv func(string) string) int {
	flags := flag.NewFlagSet("livecheck", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	endpointsFile := flags.String("endpoints-file", "/etc/livecheck/endpoints.json", "JSON file containing endpoints")
	timeout := flags.Duration("timeout", 10*time.Second, "maximum duration of each request")
	concurrency := flags.Int("concurrency", 32, "maximum number of concurrent requests")
	interval := flags.Duration("interval", 0, "time between runs; 0 performs a single run and exits")
	metricsAddr := flags.String("metrics-addr", "", "address serving /metrics and /healthz; requires --interval")
	if err := flags.Parse(arguments); err != nil {
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "positional arguments are not supported; configure endpoints in the endpoints file")
		return 2
	}
	if *timeout <= 0 || *concurrency <= 0 {
		fmt.Fprintln(os.Stderr, "timeout and concurrency must be positive")
		return 2
	}
	if *interval < 0 {
		fmt.Fprintln(os.Stderr, "interval must not be negative")
		return 2
	}
	if *metricsAddr != "" && *interval == 0 {
		fmt.Fprintln(os.Stderr, "--metrics-addr requires --interval, because a single run exits before it can be scraped")
		return 2
	}

	logger, err := loggerFromEnv(getenv, output)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}

	endpoints, err := loadEndpoints(*endpointsFile)
	if err != nil {
		logger.Error("load endpoints failed", "error", err, "file", *endpointsFile)
		return 2
	}
	mode := "once"
	if *interval > 0 {
		mode = "daemon"
	}
	logger.Info("starting", "mode", mode, "endpoints", len(endpoints), "timeout", timeout.String(),
		"concurrency", *concurrency, "interval", interval.String())

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConns = *concurrency
	transport.MaxIdleConnsPerHost = *concurrency
	transport.MaxConnsPerHost = *concurrency
	client := &http.Client{
		Transport: transport,
		Timeout:   *timeout,
		// A redirect means the endpoint is not live at the configured URL, so report it as-is.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	defer transport.CloseIdleConnections()

	if *interval == 0 {
		if runPass(ctx, client, endpoints, *concurrency, nil, logger) {
			return 0
		}
		return 1
	}

	collector := newMetrics()
	if *metricsAddr != "" {
		server, address, err := startMetricsServer(*metricsAddr, collector.registry)
		if err != nil {
			logger.Error("start metrics server failed", "error", err, "addr", *metricsAddr)
			return 2
		}
		logger.Info("serving metrics", "addr", address)
		defer shutdownServer(server)
	}
	runDaemon(ctx, client, endpoints, *concurrency, *interval, collector, logger)
	logger.Info("shutting down")
	return 0
}

// runDaemon repeats checks until ctx is cancelled; failures are reported through logger and metrics.
func runDaemon(ctx context.Context, client *http.Client, endpoints []endpoint, concurrency int, interval time.Duration, collector *metrics, logger *slog.Logger) {
	for {
		runPass(ctx, client, endpoints, concurrency, collector, logger)
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// runPass checks every endpoint once, logs one record per endpoint plus a summary, and reports whether all passed.
func runPass(ctx context.Context, client *http.Client, endpoints []endpoint, concurrency int, collector *metrics, logger *slog.Logger) bool {
	start := time.Now()
	checks := runEndpoints(ctx, client, endpoints, concurrency)

	ok := ctx.Err() == nil
	var summary summaryRecord
	for _, result := range checks {
		record := endpointRecordFor(result)
		level := slog.LevelInfo
		switch record.Result {
		case resultSkipped:
			summary.EndpointsSkipped++
			ok = false
			level = slog.LevelWarn
		case resultFail:
			summary.EndpointsFailed++
			ok = false
			level = slog.LevelWarn
		}
		if result.Attempted {
			summary.EndpointsChecked++
			summary.TotalResponseBytes += result.BodyBytes
			collector.observeEndpoint(result, record.Result)
		}
		logger.LogAttrs(ctx, level, "endpoint check", record.attrs()...)
	}
	summary.Type = "summary"
	summary.OK = ok
	summary.TotalResponseSize = formatSize(summary.TotalResponseBytes)
	elapsed := time.Since(start)
	summary.DurationMillis = elapsed.Milliseconds()
	collector.observeRun(elapsed, ok)
	level := slog.LevelInfo
	if !ok {
		level = slog.LevelWarn
	}
	logger.LogAttrs(ctx, level, "run summary", summary.attrs()...)
	return ok
}

func (r endpointRecord) attrs() []slog.Attr {
	attrs := []slog.Attr{slog.String("type", r.Type)}
	if r.Name != "" {
		attrs = append(attrs, slog.String("name", r.Name))
	}
	attrs = append(attrs, slog.String("url", r.URL), slog.String("expected_status", r.ExpectedStatus))
	if r.Status != 0 {
		attrs = append(attrs, slog.Int("status", r.Status))
	}
	if r.RedirectLocation != "" {
		attrs = append(attrs, slog.String("redirect_location", r.RedirectLocation))
	}
	attrs = append(attrs, slog.String("result", r.Result), slog.Int64("latency_ms", r.LatencyMillis),
		slog.Int64("response_size_bytes", r.ResponseBytes), slog.String("response_size", r.ResponseSize))
	if r.Error != "" {
		attrs = append(attrs, slog.String("error", r.Error))
	}
	return attrs
}

func (s summaryRecord) attrs() []slog.Attr {
	return []slog.Attr{
		slog.String("type", s.Type),
		slog.Bool("ok", s.OK),
		slog.Int("endpoints_checked", s.EndpointsChecked),
		slog.Int("endpoints_failed", s.EndpointsFailed),
		slog.Int("endpoints_skipped", s.EndpointsSkipped),
		slog.Int64("total_response_size_bytes", s.TotalResponseBytes),
		slog.String("total_response_size", s.TotalResponseSize),
		slog.Int64("duration_ms", s.DurationMillis),
	}
}

func loadEndpoints(path string) ([]endpoint, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open endpoints file: %w", err)
	}
	defer file.Close()

	decoder := json.NewDecoder(file)
	var endpoints []endpoint
	if err := decoder.Decode(&endpoints); err != nil {
		return nil, fmt.Errorf("decode endpoints file: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("endpoints file must contain one JSON value")
		}
		return nil, fmt.Errorf("decode endpoints file: %w", err)
	}
	if len(endpoints) == 0 {
		return nil, errors.New("endpoints file must contain at least one endpoint")
	}
	for index := range endpoints {
		if err := validateEndpoint(endpoints[index]); err != nil {
			return nil, fmt.Errorf("endpoint %d: %w", index, err)
		}
	}
	return endpoints, nil
}

func validateEndpoint(item endpoint) error {
	parsed, err := url.ParseRequestURI(item.URL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" {
		return fmt.Errorf("URL %q must be an absolute HTTP or HTTPS URL", item.URL)
	}
	if item.ExpectedStatus != 0 && (item.ExpectedStatus < 100 || item.ExpectedStatus > 599) {
		return fmt.Errorf("expectedStatus must be between 100 and 599, got %d", item.ExpectedStatus)
	}
	return nil
}

func runEndpoints(ctx context.Context, client *http.Client, endpoints []endpoint, concurrency int) []endpointResult {
	results := make([]endpointResult, len(endpoints))
	for index, item := range endpoints {
		results[index].endpoint = item
	}
	jobs := make(chan int)
	var workers sync.WaitGroup
	workerCount := min(concurrency, len(endpoints))
	workers.Add(workerCount)
	for range workerCount {
		go func() {
			defer workers.Done()
			for index := range jobs {
				results[index] = checkEndpoint(ctx, client, endpoints[index])
			}
		}()
	}

dispatch:
	for index := range endpoints {
		select {
		case jobs <- index:
		case <-ctx.Done():
			break dispatch
		}
	}
	close(jobs)
	workers.Wait()
	return results
}

func checkEndpoint(ctx context.Context, client *http.Client, item endpoint) endpointResult {
	result := endpointResult{endpoint: item, Attempted: true}
	start := time.Now()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, item.URL, nil)
	if err != nil {
		result.Err = err
		result.Latency = time.Since(start)
		return result
	}

	response, err := client.Do(request)
	if err != nil {
		result.Err = err
		result.Latency = time.Since(start)
		return result
	}
	result.Status = response.StatusCode
	if response.StatusCode >= 300 && response.StatusCode < 400 {
		result.Location = response.Header.Get("Location")
	}
	result.BodyBytes, result.Err = io.Copy(io.Discard, response.Body)
	closeErr := response.Body.Close()
	if result.Err == nil {
		result.Err = closeErr
	}
	result.Latency = time.Since(start)
	return result
}

func endpointRecordFor(result endpointResult) endpointRecord {
	record := endpointRecord{
		Type:             "endpoint",
		Name:             result.Name,
		URL:              result.URL,
		ExpectedStatus:   expectedStatusLabel(result.ExpectedStatus),
		Status:           result.Status,
		RedirectLocation: result.Location,
		Result:           resultPass,
		LatencyMillis:    result.Latency.Milliseconds(),
		ResponseBytes:    result.BodyBytes,
		ResponseSize:     formatSize(result.BodyBytes),
	}
	if !result.Attempted {
		record.Result = resultSkipped
		record.Error = "run cancelled before the check started"
	} else if result.Err != nil {
		record.Result = resultFail
		record.Error = result.Err.Error()
	} else if !statusMatches(result.Status, result.ExpectedStatus) {
		record.Result = resultFail
		record.Error = fmt.Sprintf("unexpected HTTP status: got %d, want %s", result.Status, record.ExpectedStatus)
		if result.Location != "" {
			record.Error = fmt.Sprintf("unexpected HTTP status: got %d redirecting to %s, want %s", result.Status, result.Location, record.ExpectedStatus)
		}
	}
	return record
}

func statusMatches(actual, expected int) bool {
	if expected == 0 {
		return actual >= 200 && actual < 300
	}
	return actual == expected
}

func expectedStatusLabel(expected int) string {
	if expected == 0 {
		return "2xx"
	}
	return fmt.Sprintf("%d", expected)
}

func formatSize(size int64) string {
	if size < 1024 {
		return fmt.Sprintf("%d B", size)
	}
	const unit = 1024
	value := float64(size)
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB", "EiB"}
	for index, label := range units {
		value /= unit
		rounded := math.Round(value*10) / 10
		if rounded < unit || index == len(units)-1 {
			return fmt.Sprintf("%.1f %s", rounded, label)
		}
	}
	return fmt.Sprintf("%d B", size)
}
