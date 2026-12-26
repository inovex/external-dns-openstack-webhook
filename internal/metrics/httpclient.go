package metrics

import (
	"net/http"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// HTTPClientMetrics holds the metrics of an instrumented HTTP transport.
type HTTPClientMetrics struct {
	requests *prometheus.CounterVec
	errors   *prometheus.CounterVec
	duration *prometheus.HistogramVec
	inFlight *prometheus.GaugeVec
}

var HTTPClient = NewHTTPClientMetrics(prometheus.DefaultRegisterer)

// NewHTTPClientMetrics creates the metrics and registers them with reg.
func NewHTTPClientMetrics(reg prometheus.Registerer) *HTTPClientMetrics {
	const prefix = "external_dns_webhook_http_client_"
	m := &HTTPClientMetrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: prefix + "requests_total",
			Help: "Total number of HTTP requests to OpenStack that got a response, by host, status code and method",
		}, []string{"host", "code", "method"}),
		errors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: prefix + "request_errors_total",
			Help: "Total number of HTTP requests to OpenStack that failed without a response (e.g. DNS, connection, TLS or timeout errors), by host and method",
		}, []string{"host", "method"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    prefix + "request_duration_seconds",
			Help:    "Duration of HTTP requests to OpenStack that got a response, by host, status code and method",
			Buckets: prometheus.DefBuckets,
		}, []string{"host", "code", "method"}),
		inFlight: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: prefix + "in_flight_requests",
			Help: "Number of HTTP requests to OpenStack currently in flight, by host",
		}, []string{"host"}),
	}
	reg.MustRegister(m.requests, m.errors, m.duration, m.inFlight)
	return m
}

// InstrumentTransport wraps next so that every request is recorded.
func (m *HTTPClientMetrics) InstrumentTransport(next http.RoundTripper) http.RoundTripper {
	return promhttp.RoundTripperFunc(func(r *http.Request) (*http.Response, error) {
		host := prometheus.Labels{"host": r.URL.Host}
		rt := promhttp.InstrumentRoundTripperInFlight(m.inFlight.With(host),
			promhttp.InstrumentRoundTripperCounter(m.requests.MustCurryWith(host),
				promhttp.InstrumentRoundTripperDuration(m.duration.MustCurryWith(host), next)))

		resp, err := rt.RoundTrip(r)
		// promhttp ignores requests that return an error
		if err != nil {
			m.errors.WithLabelValues(r.URL.Host, strings.ToLower(r.Method)).Inc()
		}
		return resp, err
	})
}
