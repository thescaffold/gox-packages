// Package telemetry is scaffold's OpenTelemetry and Prometheus layer: one call
// sets up the process's tracer provider from the standard OTEL_* environment,
// Middleware gives each request a server span, Transport gives each outbound
// call a client span, LogHandler puts trace ids on log lines, and Metrics with
// HTTPMetrics give every app a Prometheus registry with request counts and
// latencies. The middlewares are func(http.Handler) http.Handler, which is
// Goose's spa.Middleware.
package telemetry

import (
	"bufio"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"
)

const tracerName = "github.com/thescaffold/gox-packages/libs/telemetry"

var propagator = propagation.TraceContext{}

// Setup installs the process's tracer provider and the W3C trace-context
// propagator. Spans are exported over OTLP/HTTP when
// OTEL_EXPORTER_OTLP_ENDPOINT (or OTEL_EXPORTER_OTLP_TRACES_ENDPOINT) is set;
// otherwise trace ids are still made, so logs and messages carry them.
// OTEL_TRACES_SAMPLER_ARG is the share of new traces kept (default 1); a
// caller's sampled decision is kept. OTEL_SDK_DISABLED=true turns tracing off.
// attrs are added to the service's resource (a role, a region). The returned
// function flushes and stops the provider; call it on shutdown.
func Setup(ctx context.Context, service string, attrs ...attribute.KeyValue) (func(context.Context) error, error) {
	otel.SetTextMapPropagator(propagator)
	if strings.EqualFold(os.Getenv("OTEL_SDK_DISABLED"), "true") {
		return func(context.Context) error { return nil }, nil
	}
	ratio := 1.0
	if v, err := strconv.ParseFloat(os.Getenv("OTEL_TRACES_SAMPLER_ARG"), 64); err == nil && v >= 0 && v <= 1 {
		ratio = v
	}
	res := resource.NewSchemaless(append([]attribute.KeyValue{semconv.ServiceName(service)}, attrs...)...)
	opts := []sdktrace.TracerProviderOption{sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio)))}
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != "" {
		exp, err := otlptracehttp.New(ctx)
		if err != nil {
			return nil, err
		}
		opts = append(opts, sdktrace.WithBatcher(exp, sdktrace.WithBatchTimeout(5*time.Second)))
	}
	tp := sdktrace.NewTracerProvider(opts...)
	otel.SetTracerProvider(tp)
	return tp.Shutdown, nil
}

// Start begins a span under ctx's.
func Start(ctx context.Context, spanName string, kind trace.SpanKind, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	return otel.Tracer(tracerName).Start(ctx, spanName, trace.WithSpanKind(kind), trace.WithAttributes(attrs...))
}

// End ends span, recording err.
func End(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	span.End()
}

// Inject is ctx's trace context as a W3C traceparent ("" when there is none),
// for a hop that is not HTTP: a queued job, an outbox row.
func Inject(ctx context.Context) string {
	if ctx == nil || !trace.SpanContextFromContext(ctx).IsValid() {
		return ""
	}
	c := propagation.MapCarrier{}
	propagator.Inject(ctx, c)
	return c["traceparent"]
}

// Extract is ctx carrying the remote trace context in traceparent.
func Extract(ctx context.Context, traceparent string) context.Context {
	if traceparent == "" {
		return ctx
	}
	return propagator.Extract(ctx, propagation.MapCarrier{"traceparent": traceparent})
}

// TraceID is ctx's trace id ("" when there is none).
func TraceID(ctx context.Context) string {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		return sc.TraceID().String()
	}
	return ""
}

// Middleware starts the server span of each request, continuing the caller's
// trace when it sent one. The request carries the new span's traceparent on to
// the handlers (Goose hands handlers headers, not the request's context), and
// the response names the trace in X-Trace-Id, for support.
func Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := propagator.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
		ctx, span := Start(ctx, r.Method+" "+Route(r.URL.Path), trace.SpanKindServer,
			semconv.HTTPRequestMethodKey.String(r.Method), semconv.URLPath(r.URL.Path))
		defer span.End()
		r = r.WithContext(ctx)
		r.Header.Del("traceparent")
		r.Header.Del("tracestate")
		propagator.Inject(ctx, propagation.HeaderCarrier(r.Header))
		if id := TraceID(ctx); id != "" {
			w.Header().Set("X-Trace-Id", id)
		}
		sw := wrap(w)
		next.ServeHTTP(sw, r)
		span.SetAttributes(semconv.HTTPResponseStatusCode(sw.code))
		if sw.code >= 500 {
			span.SetStatus(codes.Error, http.StatusText(sw.code))
		}
	})
}

// Route is path with its id-like segments replaced by ":id", so spans and
// metrics group by route instead of one series per record. A segment counts
// as an id when it is at least 16 characters with a digit (uuids, hex and
// prefixed ids), or is all digits.
func Route(p string) string {
	parts := strings.Split(p, "/")
	for i, s := range parts {
		if s == "" {
			continue
		}
		allDigits := strings.IndexFunc(s, func(r rune) bool { return r < '0' || r > '9' }) < 0
		hasDigit := strings.IndexFunc(s, func(r rune) bool { return r >= '0' && r <= '9' }) >= 0
		if allDigits || (len(s) >= 16 && hasDigit) {
			parts[i] = ":id"
		}
	}
	return strings.Join(parts, "/")
}

// statusWriter records the status code and keeps Flush and Hijack working
// (server-sent events, WebSocket upgrades).
type statusWriter struct {
	http.ResponseWriter
	code    int
	written bool
}

func wrap(w http.ResponseWriter) *statusWriter {
	if sw, ok := w.(*statusWriter); ok {
		return sw
	}
	return &statusWriter{ResponseWriter: w, code: http.StatusOK}
}

func (s *statusWriter) WriteHeader(code int) {
	if !s.written {
		s.code, s.written = code, true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusWriter) Write(b []byte) (int, error) {
	s.written = true
	return s.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the writer underneath.
func (s *statusWriter) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// Hijack hands the connection over (a WebSocket hub asserts http.Hijacker).
func (s *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := s.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("telemetry: the response writer cannot be hijacked")
	}
	s.code, s.written = http.StatusSwitchingProtocols, true
	return h.Hijack()
}

func (s *statusWriter) Flush() {
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Transport wraps base (http.DefaultTransport when nil) so each call to an
// outside service is a client span under the caller's: "<peer> <METHOD>",
// with the method, the host and the response's status. The URL's path and
// query are left out (they can carry tokens, emails or ids), and the trace
// context is not sent: these calls leave the system.
func Transport(peer string, base http.RoundTripper) http.RoundTripper {
	if base == nil {
		base = http.DefaultTransport
	}
	return transport{peer: peer, base: base}
}

type transport struct {
	peer string
	base http.RoundTripper
}

func (t transport) RoundTrip(r *http.Request) (*http.Response, error) {
	ctx, span := Start(r.Context(), t.peer+" "+r.Method, trace.SpanKindClient,
		semconv.PeerService(t.peer), semconv.HTTPRequestMethodKey.String(r.Method), semconv.ServerAddress(r.URL.Hostname()))
	res, err := t.base.RoundTrip(r.WithContext(ctx))
	if err != nil {
		End(span, err)
		return res, err
	}
	span.SetAttributes(semconv.HTTPResponseStatusCode(res.StatusCode))
	if res.StatusCode >= 500 {
		span.SetStatus(codes.Error, http.StatusText(res.StatusCode))
	}
	span.End()
	return res, nil
}

// Unwrap is the transport underneath, for callers that tune it.
func (t transport) Unwrap() http.RoundTripper { return t.base }

// LogHandler adds the trace and span ids of the record's context to each log
// line (slog's *Context calls), so a line leads to its trace.
func LogHandler(h slog.Handler) slog.Handler { return logHandler{h} }

type logHandler struct{ slog.Handler }

func (l logHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r.AddAttrs(slog.String("trace_id", sc.TraceID().String()), slog.String("span_id", sc.SpanID().String()))
	}
	return l.Handler.Handle(ctx, r)
}

func (l logHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return logHandler{l.Handler.WithAttrs(as)}
}

func (l logHandler) WithGroup(g string) slog.Handler { return logHandler{l.Handler.WithGroup(g)} }
