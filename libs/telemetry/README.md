# telemetry

OpenTelemetry tracing and Prometheus metrics for scaffold apps. The middlewares
are `func(http.Handler) http.Handler`, which is Goose's `spa.Middleware`.

```go
flush, err := telemetry.Setup(ctx, "my-service", attribute.String("app.roles", "web"))
defer flush(context.Background())

reg := telemetry.NewRegistry() // Go runtime and process collectors
middleware := []spa.Middleware{
	telemetry.Middleware, // a server span per request, X-Trace-Id on the response
	telemetry.HTTPMetrics(reg, telemetry.HTTPOptions{Namespace: "myapp"}),
}
go http.ListenAndServe(os.Getenv("METRICS_ADDR"), telemetry.Handler(reg)) // never the public port

client := &http.Client{Transport: telemetry.Transport("payments", nil)} // a client span per call
slog.SetDefault(slog.New(telemetry.LogHandler(slog.NewJSONHandler(os.Stdout, nil))))
```

| What | Behaviour |
| --- | --- |
| `Setup` | Installs the tracer provider and W3C propagator from the standard environment: `OTEL_EXPORTER_OTLP_ENDPOINT` (or `..._TRACES_ENDPOINT`) exports over OTLP/HTTP; without it trace ids are still made. `OTEL_TRACES_SAMPLER_ARG` is the share of new traces kept (default 1; a caller's decision is kept). `OTEL_SDK_DISABLED=true` turns it off. |
| `Middleware` | Continues the caller's `traceparent`, names the span `METHOD /route/:id`, passes the new span's `traceparent` to handlers in the request headers (Goose handlers see headers, not the request context) and sets `X-Trace-Id`. A 5xx marks the span as an error. |
| `Transport` | A client span `"<peer> <METHOD>"` with method, host and status. The path and query are left out (they can carry tokens, emails or ids), and no trace context is sent to the outside service. |
| `Inject` / `Extract` | The trace context as a `traceparent` string, for hops that are not HTTP (a queued job, an outbox row). |
| `LogHandler` | Adds `trace_id` and `span_id` to log lines written with a context. |
| `NewRegistry`, `Handler` | A Prometheus registry with the Go and process collectors, and its `/metrics` handler. |
| `HTTPMetrics` | `<ns>_http_requests_total{method,route,code}`, `<ns>_http_request_duration_seconds{method,route}` and `<ns>_http_requests_in_flight`. Routes have id-like segments replaced by `:id` (`Route`), every 404 and 405 counts as `unmatched` (`DefaultRoute`), and unknown methods count as `OTHER`, so a client cannot create unbounded series. `Skip` leaves out health checks. |
