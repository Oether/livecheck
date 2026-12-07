package main

import (
	"context"
	"net"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type metrics struct {
	registry     *prometheus.Registry
	up           *prometheus.GaugeVec
	statusCode   *prometheus.GaugeVec
	responseSize *prometheus.GaugeVec
	lastCheck    *prometheus.GaugeVec
	duration     *prometheus.HistogramVec
	checks       *prometheus.CounterVec
	runs         *prometheus.CounterVec
	runDuration  prometheus.Gauge
}

func newMetrics() *metrics {
	labels := []string{"name", "url"}
	m := &metrics{
		registry: prometheus.NewRegistry(),
		up: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "livecheck_endpoint_up",
			Help: "1 if the last check met its expected status, otherwise 0.",
		}, labels),
		statusCode: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "livecheck_endpoint_status_code",
			Help: "HTTP status of the last check, or 0 if no response was received.",
		}, labels),
		responseSize: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "livecheck_endpoint_response_size_bytes",
			Help: "Response body size of the last check in bytes.",
		}, labels),
		lastCheck: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "livecheck_endpoint_last_check_timestamp_seconds",
			Help: "Unix time at which the endpoint was last checked.",
		}, labels),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "livecheck_endpoint_duration_seconds",
			Help:    "Time to complete each check, including reading the response body.",
			Buckets: []float64{.01, .05, .1, .25, .5, 1, 2.5, 5, 10, 30},
		}, labels),
		checks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "livecheck_endpoint_checks_total",
			Help: "Number of completed checks by result.",
		}, append(labels[:2:2], "result")),
		runs: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "livecheck_runs_total",
			Help: "Number of completed passes over all endpoints by result.",
		}, []string{"result"}),
		runDuration: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "livecheck_last_run_duration_seconds",
			Help: "Duration of the last pass over all endpoints.",
		}),
	}
	m.registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.up, m.statusCode, m.responseSize, m.lastCheck, m.duration, m.checks, m.runs, m.runDuration,
	)
	return m
}

// observeEndpoint is a no-op on a nil receiver so single-run mode needs no metrics.
func (m *metrics) observeEndpoint(result endpointResult, outcome string) {
	if m == nil {
		return
	}
	name := result.Name
	if name == "" {
		name = result.URL
	}
	up := 0.0
	if outcome == resultPass {
		up = 1
	}
	m.up.WithLabelValues(name, result.URL).Set(up)
	m.statusCode.WithLabelValues(name, result.URL).Set(float64(result.Status))
	m.responseSize.WithLabelValues(name, result.URL).Set(float64(result.BodyBytes))
	m.lastCheck.WithLabelValues(name, result.URL).Set(float64(time.Now().Unix()))
	m.duration.WithLabelValues(name, result.URL).Observe(result.Latency.Seconds())
	m.checks.WithLabelValues(name, result.URL, outcome).Inc()
}

func (m *metrics) observeRun(duration time.Duration, ok bool) {
	if m == nil {
		return
	}
	outcome := resultPass
	if !ok {
		outcome = resultFail
	}
	m.runs.WithLabelValues(outcome).Inc()
	m.runDuration.Set(duration.Seconds())
}

// startMetricsServer listens immediately so bind errors surface, and returns the bound address.
func startMetricsServer(addr string, registry *prometheus.Registry) (*http.Server, string, error) {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, "", err
	}
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	return server, listener.Addr().String(), nil
}

func shutdownServer(server *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
}
