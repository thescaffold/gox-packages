package telemetry

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// NewRegistry is a Prometheus registry with the Go runtime and process
// collectors. Apps register their own collectors on it.
func NewRegistry() *prometheus.Registry {
	r := prometheus.NewRegistry()
	r.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return r
}

// Handler serves reg in the Prometheus text format. Serve it on its own
// listener or behind an operator-only route, never on the public port.
func Handler(reg *prometheus.Registry) http.Handler {
	return promhttp.HandlerFor(reg, promhttp.HandlerOpts{Registry: reg})
}

// HTTPOptions tune HTTPMetrics.
type HTTPOptions struct {
	// Namespace prefixes the metric names ("octopus" gives
	// octopus_http_requests_total). Empty gives http_requests_total.
	Namespace string
	// Buckets are the latency histogram's bounds in seconds; nil uses
	// prometheus.DefBuckets.
	Buckets []float64
	// Route names a request's route label from the request and its status;
	// nil uses DefaultRoute. Keep the label's values few: never the raw path
	// of a request with ids, nor of one nothing answered.
	Route func(r *http.Request, code int) string
	// Skip leaves a request out (health checks, the metrics route).
	Skip func(r *http.Request) bool
}

// HTTPMetrics registers request metrics on reg and returns the middleware
// that records them:
//
//	<ns>_http_requests_total{method,route,code}
//	<ns>_http_request_duration_seconds{method,route}   (histogram)
//	<ns>_http_requests_in_flight
//
// It panics if the metrics are already registered on reg (prometheus's
// MustRegister): call it once per registry.
func HTTPMetrics(reg prometheus.Registerer, o HTTPOptions) func(http.Handler) http.Handler {
	if o.Buckets == nil {
		o.Buckets = prometheus.DefBuckets
	}
	if o.Route == nil {
		o.Route = DefaultRoute
	}
	total := prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: o.Namespace, Name: "http_requests_total",
		Help: "HTTP requests answered, by method, route and status code."}, []string{"method", "route", "code"})
	dur := prometheus.NewHistogramVec(prometheus.HistogramOpts{Namespace: o.Namespace, Name: "http_request_duration_seconds",
		Help: "How long HTTP requests took to answer, by method and route.", Buckets: o.Buckets}, []string{"method", "route"})
	inflight := prometheus.NewGauge(prometheus.GaugeOpts{Namespace: o.Namespace, Name: "http_requests_in_flight",
		Help: "HTTP requests being answered now."})
	reg.MustRegister(total, dur, inflight)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if o.Skip != nil && o.Skip(r) {
				next.ServeHTTP(w, r)
				return
			}
			inflight.Inc()
			defer inflight.Dec()
			start := time.Now()
			sw := wrap(w)
			next.ServeHTTP(sw, r)
			route, method := o.Route(r, sw.code), method(r.Method)
			total.WithLabelValues(method, route, strconv.Itoa(sw.code)).Inc()
			dur.WithLabelValues(method, route).Observe(time.Since(start).Seconds())
		})
	}
}

// DefaultRoute is Route(r.URL.Path), except that every 404 and 405 is
// "unmatched": a scanner trying paths must not add a series per path.
func DefaultRoute(r *http.Request, code int) string {
	if code == http.StatusNotFound || code == http.StatusMethodNotAllowed {
		return "unmatched"
	}
	return Route(r.URL.Path)
}

// method keeps the label to the standard methods, so a client cannot mint
// series with made-up ones.
func method(m string) string {
	switch m {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodOptions, http.MethodConnect, http.MethodTrace:
		return m
	}
	return "OTHER"
}
