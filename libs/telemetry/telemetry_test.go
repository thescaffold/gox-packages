package telemetry

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func recorder(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	t.Cleanup(func() { otel.SetTracerProvider(prev) })
	return rec
}

func TestRoute(t *testing.T) {
	for in, want := range map[string]string{
		"/api/leads/0f8fad5b-d9cb-469f-a165-70867728950e/notes": "/api/leads/:id/notes",
		"/api/orders/42":               "/api/orders/:id",
		"/api/apps/health":             "/api/apps/health",
		"/api/v2/things":               "/api/v2/things",
		"/share/octp_8a7f6e5d4c3b2a19": "/share/:id",
	} {
		if got := Route(in); got != want {
			t.Errorf("Route(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMiddlewareContinuesTheTraceAndNamesIt(t *testing.T) {
	rec := recorder(t)
	var seen string
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get("traceparent")
		w.WriteHeader(http.StatusBadGateway)
	}))
	req := httptest.NewRequest("GET", "/api/orders/42", nil)
	req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Header().Get("X-Trace-Id") != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("trace id %q", w.Header().Get("X-Trace-Id"))
	}
	if !strings.HasPrefix(seen, "00-4bf92f3577b34da6a3ce929d0e0e4736-") || strings.Contains(seen, "00f067aa0ba902b7") {
		t.Fatalf("handler saw %q, want the server span as parent", seen)
	}
	spans := rec.Ended()
	if len(spans) != 1 || spans[0].Name() != "GET /api/orders/:id" || spans[0].Status().Code.String() != "Error" {
		t.Fatalf("spans %+v", spans)
	}
}

func TestInjectExtractRoundTrip(t *testing.T) {
	recorder(t)
	ctx, span := Start(context.Background(), "job", 0)
	defer span.End()
	tp := Inject(ctx)
	if tp == "" || TraceID(Extract(context.Background(), tp)) != TraceID(ctx) {
		t.Fatalf("traceparent %q", tp)
	}
	if Inject(context.Background()) != "" || Extract(ctx, "") != ctx {
		t.Fatal("empty context")
	}
}

func TestTransportLeavesPathAndTraceOut(t *testing.T) {
	rec := recorder(t)
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = r.Header.Clone() }))
	defer srv.Close()
	ctx, span := Start(context.Background(), "caller", 0)
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/v1/people?email=ada@example.test", nil)
	res, err := (&http.Client{Transport: Transport("enrich", nil)}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	span.End()
	if got.Get("traceparent") != "" {
		t.Fatal("trace context sent to an outside service")
	}
	for _, s := range rec.Ended() {
		if s.Name() == "enrich GET" {
			for _, a := range s.Attributes() {
				if strings.Contains(a.Value.Emit(), "ada@example.test") {
					t.Fatalf("query leaked into %s", a.Key)
				}
			}
			return
		}
	}
	t.Fatal("no client span")
}

func TestLogHandlerAddsIDs(t *testing.T) {
	recorder(t)
	var buf bytes.Buffer
	log := slog.New(LogHandler(slog.NewJSONHandler(&buf, nil))).With("app", "x")
	ctx, span := Start(context.Background(), "op", 0)
	defer span.End()
	log.InfoContext(ctx, "hello")
	if !strings.Contains(buf.String(), `"trace_id":"`+TraceID(ctx)+`"`) || !strings.Contains(buf.String(), `"span_id"`) {
		t.Fatalf("line %s", buf.String())
	}
}

func TestHTTPMetrics(t *testing.T) {
	reg := NewRegistry()
	mw := HTTPMetrics(reg, HTTPOptions{Namespace: "app", Skip: func(r *http.Request) bool { return r.URL.Path == "/healthz" }})
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte("ok"))
	}))
	for _, p := range []string{"/api/orders/1", "/api/orders/2", "/missing", "/healthz"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", p, nil))
	}
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("BREW", "/api/orders/3", nil))
	want := `
# HELP app_http_requests_total HTTP requests answered, by method, route and status code.
# TYPE app_http_requests_total counter
app_http_requests_total{code="200",method="GET",route="/api/orders/:id"} 2
app_http_requests_total{code="200",method="OTHER",route="/api/orders/:id"} 1
app_http_requests_total{code="404",method="GET",route="unmatched"} 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "app_http_requests_total"); err != nil {
		t.Fatal(err)
	}
	if n := testutil.CollectAndCount(reg, "app_http_request_duration_seconds"); n != 3 {
		t.Fatalf("duration series %d", n)
	}
	w := httptest.NewRecorder()
	Handler(reg).ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if !strings.Contains(w.Body.String(), "go_goroutines") || !strings.Contains(w.Body.String(), "app_http_requests_in_flight 0") {
		t.Fatal("registry missing the runtime collectors or in-flight gauge")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("registering twice should panic")
		}
	}()
	HTTPMetrics(reg, HTTPOptions{Namespace: "app"})
}

var _ prometheus.Registerer = NewRegistry()
