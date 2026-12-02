package telemetry_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
	"github.com/parable-work/superschematic/runtime/http/go/middleware"
	"github.com/parable-work/superschematic/runtime/http/go/telemetry"
	"github.com/parable-work/superschematic/runtime/http/go/telemetry/otlptest"
	"github.com/parable-work/superschematic/runtime/http/go/worker"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// The variables a test clears, so the developer's shell does not turn
// export on or change it.
var variables = []string{
	telemetry.EndpointVariable, telemetry.TracesEndpointVariable,
	telemetry.MetricsEndpointVariable, telemetry.LogsEndpointVariable,
	telemetry.ProtocolVariable, telemetry.TracesProtocolVariable,
	telemetry.MetricsProtocolVariable, telemetry.LogsProtocolVariable,
	telemetry.SamplerVariable, telemetry.SamplerArgVariable,
	telemetry.PropagatorsVariable, telemetry.DisabledVariable,
	telemetry.HeadersVariable, telemetry.TracesHeadersVariable,
	telemetry.MetricsHeadersVariable, telemetry.LogsHeadersVariable,
	telemetry.TimeoutVariable, telemetry.TracesTimeoutVariable,
	telemetry.MetricsTimeoutVariable, telemetry.LogsTimeoutVariable,
	"OTEL_SERVICE_NAME", "OTEL_RESOURCE_ATTRIBUTES",
}

func clean(t *testing.T) {
	t.Helper()
	for _, name := range variables {
		t.Setenv(name, "")
	}
}

// start points export at a receiver of the test's own, and starts it with
// the defaults a server's entrypoint gives.
func start(t *testing.T) (*otlptest.Receiver, func()) {
	t.Helper()
	clean(t)
	receiver := otlptest.Start(t)
	t.Setenv(telemetry.EndpointVariable, receiver.URL)
	stop, err := telemetry.Start(context.Background(), telemetry.Defaults{Service: "shop-orders", Stack: "shop-stack", Kind: "server", Logger: zap.NewNop()})
	require.NoError(t, err)
	t.Cleanup(stop)
	return receiver, stop
}

// router is a generated-style API router: the request log middleware every
// generated API registers, and a route with a parameter.
func router(handle http.HandlerFunc) http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.RequestLogMiddleware(func(context.Context) *zap.Logger { return zap.NewNop() }))
	r.Get("/api/orders/{id}", handle)
	return r
}

func TestNoEndpointStartsNothing(t *testing.T) {
	clean(t)
	providerBefore := otel.GetTracerProvider()
	stop, err := telemetry.Start(context.Background(), telemetry.Defaults{Service: "shop-orders"})
	require.NoError(t, err)
	defer stop()

	assert.False(t, telemetry.Enabled())
	assert.Same(t, providerBefore, otel.GetTracerProvider(), "no tracer provider is installed")
	mux := http.NewServeMux()
	assert.Same(t, mux, telemetry.Handler(mux), "Handler wraps nothing")
	assert.Nil(t, telemetry.Transport(nil), "Transport wraps nothing")

	// A call carries no trace context.
	var traceparent string
	downstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		traceparent = r.Header.Get("traceparent")
	}))
	defer downstream.Close()
	resp, err := (&http.Client{Transport: telemetry.Transport(nil)}).Get(downstream.URL)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Empty(t, traceparent)
}

func TestDisabledStartsNothing(t *testing.T) {
	clean(t)
	receiver := otlptest.Start(t)
	t.Setenv(telemetry.EndpointVariable, receiver.URL)
	t.Setenv(telemetry.DisabledVariable, "TRUE")
	stop, err := telemetry.Start(context.Background(), telemetry.Defaults{Service: "shop-orders"})
	require.NoError(t, err)
	stop()
	assert.False(t, telemetry.Enabled())
	assert.Zero(t, receiver.Requests())
}

func TestARequestIsAServerSpanNamedByItsRoute(t *testing.T) {
	receiver, stop := start(t)
	handler := telemetry.Handler(router(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	const parentTrace, parentSpan = "4bf92f3577b34da6a3ce929d0e0e4736", "00f067aa0ba902b7"
	req := httptest.NewRequest(http.MethodGet, "/api/orders/42", nil)
	req.Header.Set("traceparent", "00-"+parentTrace+"-"+parentSpan+"-01")
	handler.ServeHTTP(httptest.NewRecorder(), req)
	// The probes make no span.
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/healthz", nil))
	stop()

	spans := receiver.Spans()
	require.Len(t, spans, 1, "%v", spans)
	span := spans[0]
	assert.Equal(t, "GET /api/orders/{id}", span.Name)
	assert.Equal(t, otlptest.KindServer, span.Kind)
	assert.Equal(t, "/api/orders/{id}", span.Attributes["http.route"])
	assert.Equal(t, "204", span.Attributes["http.response.status_code"])
	assert.Equal(t, parentTrace, span.TraceID, "the incoming traceparent is the parent")
	assert.Equal(t, parentSpan, span.ParentSpanID)
	assert.Equal(t, "shop-orders", span.Resource["service.name"])
	assert.Equal(t, "shop-stack", span.Resource["service.namespace"])
	assert.Equal(t, "server", span.Resource["superschematic.deployable.kind"])
	assert.Empty(t, receiver.Failures())
}

func TestTheVariablesOverrideTheDefaults(t *testing.T) {
	clean(t)
	receiver := otlptest.Start(t)
	t.Setenv(telemetry.TracesEndpointVariable, receiver.URL+"/v1/traces")
	t.Setenv("OTEL_SERVICE_NAME", "orders")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "service.namespace=shop,deployment.environment.name=Dev")
	stop, err := telemetry.Start(context.Background(), telemetry.Defaults{Service: "shop-orders", Stack: "shop-stack", Kind: "job"})
	require.NoError(t, err)
	require.NoError(t, telemetry.Job(context.Background(), "ShipOrders", func(context.Context) error { return nil }))
	stop()

	spans := receiver.Spans()
	require.Len(t, spans, 1)
	assert.Equal(t, "orders", spans[0].Resource["service.name"])
	assert.Equal(t, "shop", spans[0].Resource["service.namespace"])
	assert.Equal(t, "Dev", spans[0].Resource["deployment.environment.name"])
	assert.Equal(t, "job", spans[0].Resource["superschematic.deployable.kind"])
}

func TestACallCarriesTheTraceInAClientSpan(t *testing.T) {
	receiver, stop := start(t)
	var traceparent string
	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		traceparent = r.Header.Get("traceparent")
		w.WriteHeader(http.StatusOK)
	}))
	defer downstream.Close()
	client := &http.Client{Transport: telemetry.Transport(nil)}
	handler := telemetry.Handler(router(func(w http.ResponseWriter, r *http.Request) {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, downstream.URL+"/api/stock", nil)
		if err == nil {
			var resp *http.Response
			if resp, err = client.Do(req); err == nil {
				_ = resp.Body.Close()
			}
		}
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/orders/7", nil))
	stop()

	spans := receiver.Spans()
	require.Len(t, spans, 2, "%v", spans)
	var server, call otlptest.Span
	for _, s := range spans {
		switch s.Kind {
		case otlptest.KindServer:
			server = s
		case otlptest.KindClient:
			call = s
		}
	}
	assert.Equal(t, "GET", call.Name)
	assert.Equal(t, server.TraceID, call.TraceID)
	assert.Equal(t, server.SpanID, call.ParentSpanID, "the call is the request's child")
	parts := strings.Split(traceparent, "-")
	require.Len(t, parts, 4, "traceparent %q", traceparent)
	assert.Equal(t, call.TraceID, parts[1])
	assert.Equal(t, call.SpanID, parts[2], "the callee's parent is the client span")
}

func TestAJobRunIsASpanThatRecordsItsFailure(t *testing.T) {
	receiver, stop := start(t)
	failure := errors.New("the carrier is down")
	err := telemetry.Job(context.Background(), "ShipOrders", func(context.Context) error { return failure })
	require.ErrorIs(t, err, failure)
	stop()

	spans := receiver.Spans()
	require.Len(t, spans, 1)
	assert.Equal(t, "ShipOrders", spans[0].Name)
	assert.Equal(t, otlptest.KindInternal, spans[0].Kind)
	assert.Equal(t, "ShipOrders", spans[0].Attributes["superschematic.job"])
	assert.Equal(t, otlptest.StatusError, spans[0].Status)
}

func TestStopFlushesBeforeTheBatchIsDue(t *testing.T) {
	clean(t)
	receiver := otlptest.Start(t)
	t.Setenv(telemetry.EndpointVariable, receiver.URL)
	t.Setenv("OTEL_BSP_SCHEDULE_DELAY", "60000")
	stop, err := telemetry.Start(context.Background(), telemetry.Defaults{Service: "shop-orders-ship-orders", Kind: "job"})
	require.NoError(t, err)
	require.NoError(t, telemetry.Job(context.Background(), "ShipOrders", func(context.Context) error { return nil }))
	started := time.Now()
	stop()
	assert.Less(t, time.Since(started), 5*time.Second)
	require.Len(t, receiver.Spans(), 1, "a job's span reaches the collector before the process exits")
}

func TestUnsupportedValuesAreRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		variable, value, want string
	}{
		"grpc":             {telemetry.ProtocolVariable, "grpc", "OTEL_EXPORTER_OTLP_PROTOCOL is \"grpc\""},
		"json":             {telemetry.TracesProtocolVariable, "http/json", "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL is \"http/json\""},
		"metrics protocol": {telemetry.MetricsProtocolVariable, "grpc", "OTEL_EXPORTER_OTLP_METRICS_PROTOCOL is \"grpc\""},
		"logs protocol":    {telemetry.LogsProtocolVariable, "http/json", "OTEL_EXPORTER_OTLP_LOGS_PROTOCOL is \"http/json\""},
		"b3":               {telemetry.PropagatorsVariable, "tracecontext,b3", "OTEL_PROPAGATORS names \"b3\""},
		"sampler":          {telemetry.SamplerVariable, "jaeger_remote", "OTEL_TRACES_SAMPLER is \"jaeger_remote\""},
		"ratio":            {telemetry.SamplerArgVariable, "2", "OTEL_TRACES_SAMPLER_ARG is \"2\""},
		"endpoint":         {telemetry.EndpointVariable, "localhost:4318", "OTEL_EXPORTER_OTLP_ENDPOINT is \"localhost:4318\""},
		"metrics endpoint": {telemetry.MetricsEndpointVariable, "localhost:4318", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT is \"localhost:4318\""},
		"logs endpoint":    {telemetry.LogsEndpointVariable, "localhost:4318", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT is \"localhost:4318\""},
		"resource syntax":  {"OTEL_RESOURCE_ATTRIBUTES", "stack", "OTEL_RESOURCE_ATTRIBUTES"},
	} {
		t.Run(name, func(t *testing.T) {
			clean(t)
			t.Setenv(telemetry.EndpointVariable, "http://localhost:4318")
			if tc.variable == telemetry.SamplerArgVariable {
				t.Setenv(telemetry.SamplerVariable, "traceidratio")
			}
			t.Setenv(tc.variable, tc.value)
			_, err := telemetry.Start(context.Background(), telemetry.Defaults{Service: "shop-orders"})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
			assert.False(t, telemetry.Enabled())
		})
	}
}

func TestSamplerAndPropagatorsAreRead(t *testing.T) {
	receiver, stop := start(t)
	stop()
	clean(t)
	t.Setenv(telemetry.EndpointVariable, receiver.URL)
	t.Setenv(telemetry.SamplerVariable, "always_off")
	t.Setenv(telemetry.PropagatorsVariable, "none")
	stop, err := telemetry.Start(context.Background(), telemetry.Defaults{Service: "shop-orders"})
	require.NoError(t, err)
	_, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider)
	require.True(t, ok)
	require.NoError(t, telemetry.Job(context.Background(), "ShipOrders", func(context.Context) error { return nil }))
	assert.Empty(t, otel.GetTextMapPropagator().Fields(), "none propagates nothing")
	stop()
	assert.Empty(t, receiver.Spans(), "always_off samples nothing")
}

func TestMetricsExportHTTPMemoryStoreAndWorker(t *testing.T) {
	receiver, stop := start(t)

	// HTTP request duration metric through otelhttp + RequestLogMiddleware.
	handler := telemetry.Handler(router(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/orders/42", nil))

	// Memory store metrics through global MeterProvider.
	store := memorystore.NewInProcess("shop-cache")
	_, err := store.Count(context.Background(), memorystore.Ref{Declaration: "views", Name: "views:p1"})
	require.NoError(t, err)
	store.Close()

	// Worker queue metrics.
	claimed := false
	wctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- worker.Run(wctx, worker.Queue{
			Name:  "OrderPlaced",
			Lease: time.Minute,
			Claim: func(context.Context, int, time.Duration) ([]worker.Message, error) {
				if claimed {
					return nil, nil
				}
				claimed = true
				return []worker.Message{{
					ID:      "m-1",
					Token:   "tok-1",
					Attempt: 1,
					Handle:  func(context.Context) error { cancel(); return nil },
				}}, nil
			},
			Extend:   func(context.Context, string, string, time.Duration) error { return nil },
			Complete: func(context.Context, string, string) error { return nil },
			Fail:     func(context.Context, string, string, string) (bool, error) { return false, nil },
			Release:  func(context.Context, string, string) error { return nil },
		}, worker.Options{Idle: 5 * time.Millisecond})
	}()
	require.NoError(t, <-done)

	stop()
	assert.Empty(t, receiver.Failures())

	byName := map[string]otlptest.Metric{}
	for _, m := range receiver.Metrics() {
		byName[m.Name] = m
	}
	httpDur, ok := byName["http.server.request.duration"]
	require.True(t, ok, "missing http.server.request.duration in %v", byName)
	assert.Equal(t, "histogram", httpDur.Kind)
	assert.Equal(t, "shop-orders", httpDur.Resource["service.name"])
	foundRoute := false
	for _, pt := range httpDur.Points {
		if pt.Attributes["http.route"] == "/api/orders/{id}" && pt.Attributes["http.request.method"] == "GET" && pt.Count >= 1 {
			foundRoute = true
		}
	}
	assert.True(t, foundRoute, "http.server.request.duration points: %+v", httpDur.Points)

	msKey, ok := byName[memorystore.MetricKey]
	require.True(t, ok, "missing %s in %v", memorystore.MetricKey, byName)
	require.NotEmpty(t, msKey.Points)
	assert.Equal(t, int64(1), msKey.Points[0].IntValue)

	claimsMetric, ok := byName[worker.MetricClaims]
	require.True(t, ok, "missing %s in %v", worker.MetricClaims, byName)
	require.NotEmpty(t, claimsMetric.Points)
	assert.Equal(t, "OrderPlaced", claimsMetric.Points[0].Attributes["messaging.destination.name"])
	assert.Equal(t, "ok", claimsMetric.Points[0].Attributes["outcome"])
	assert.Equal(t, int64(1), claimsMetric.Points[0].IntValue)

	outcomesMetric, ok := byName[worker.MetricOutcomes]
	require.True(t, ok, "missing %s in %v", worker.MetricOutcomes, byName)
	require.NotEmpty(t, outcomesMetric.Points)
	assert.Equal(t, "completed", outcomesMetric.Points[0].Attributes["outcome"])

	procDur, ok := byName[worker.MetricProcessDuration]
	require.True(t, ok, "missing %s in %v", worker.MetricProcessDuration, byName)
	require.NotEmpty(t, procDur.Points)
	assert.GreaterOrEqual(t, procDur.Points[0].Count, uint64(1))
}

func TestLogsExportOverOTLPWithTraceCorrelation(t *testing.T) {
	receiver, stop := start(t)

	core, observed := observer.New(zap.InfoLevel)
	wrapped := telemetry.WrapLogger(zap.New(core))

	type loggerKey struct{}
	setLogger := func(ctx context.Context, l *zap.Logger) context.Context {
		return context.WithValue(ctx, loggerKey{}, l)
	}
	getLogger := func(ctx context.Context) *zap.Logger {
		if l, ok := ctx.Value(loggerKey{}).(*zap.Logger); ok {
			return l
		}
		return wrapped
	}

	r := chi.NewRouter()
	r.Use(middleware.Logger(wrapped, setLogger))
	r.Use(middleware.RequestLogMiddleware(getLogger))
	r.Get("/api/orders/{id}", func(w http.ResponseWriter, req *http.Request) {
		getLogger(req.Context()).Info("order fetched", zap.String("order", "42"))
		w.WriteHeader(http.StatusOK)
	})
	handler := telemetry.Handler(r)
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/orders/42", nil))

	// Non-HTTP job log correlated via telemetry.Logger(ctx, wrapped).
	var jobTraceparent string
	require.NoError(t, telemetry.Job(context.Background(), "ShipOrders", func(ctx context.Context) error {
		jobTraceparent = telemetry.Traceparent(ctx)
		telemetry.Logger(ctx, wrapped).Info("shipping batch", zap.Int("count", 3))
		return nil
	}))
	// Debug logs below InfoLevel are not forwarded to OTLP.
	wrapped.Debug("hidden debug")

	stop()
	assert.Empty(t, receiver.Failures())

	spans := receiver.Spans()
	var httpSpan, jobSpan otlptest.Span
	for _, s := range spans {
		switch s.Kind {
		case otlptest.KindServer:
			httpSpan = s
		case otlptest.KindInternal:
			jobSpan = s
		}
	}
	require.NotEmpty(t, httpSpan.TraceID)
	require.NotEmpty(t, jobSpan.TraceID)
	assert.Equal(t, "00-"+jobSpan.TraceID+"-"+jobSpan.SpanID+"-01", jobTraceparent)

	// Verify JSON/zap observed logs carry lowercase hex trace_id and span_id.
	var sawHTTP, sawJob bool
	for _, entry := range observed.All() {
		ctxMap := entry.ContextMap()
		if entry.Message == "order fetched" {
			sawHTTP = true
			assert.Equal(t, httpSpan.TraceID, ctxMap["trace_id"])
			assert.Equal(t, httpSpan.SpanID, ctxMap["span_id"])
			assert.NotContains(t, ctxMap, "dd.trace_id")
		}
		if entry.Message == "shipping batch" {
			sawJob = true
			assert.Equal(t, jobSpan.TraceID, ctxMap["trace_id"])
			assert.Equal(t, jobSpan.SpanID, ctxMap["span_id"])
		}
	}
	assert.True(t, sawHTTP, "expected HTTP log entry")
	assert.True(t, sawJob, "expected job log entry")

	// Verify OTLP /v1/logs received correlated records.
	logs := receiver.Logs()
	var otlpHTTP, otlpJob otlptest.LogRecord
	for _, lr := range logs {
		assert.NotEqual(t, "hidden debug", lr.Body)
		if lr.Body == "order fetched" {
			otlpHTTP = lr
		}
		if lr.Body == "shipping batch" {
			otlpJob = lr
		}
	}
	assert.Equal(t, httpSpan.TraceID, otlpHTTP.TraceID)
	assert.Equal(t, httpSpan.SpanID, otlpHTTP.SpanID)
	assert.Equal(t, "42", otlpHTTP.Attributes["order"])
	assert.Equal(t, "shop-orders", otlpHTTP.Resource["service.name"])

	assert.Equal(t, jobSpan.TraceID, otlpJob.TraceID)
	assert.Equal(t, jobSpan.SpanID, otlpJob.SpanID)
	assert.Equal(t, "3", otlpJob.Attributes["count"])
}

func TestSignalSpecificMetricsAndLogsEndpoints(t *testing.T) {
	clean(t)
	receiver := otlptest.Start(t)
	t.Setenv(telemetry.MetricsEndpointVariable, receiver.URL+"/v1/metrics")
	t.Setenv(telemetry.LogsEndpointVariable, receiver.URL+"/v1/logs")
	stop, err := telemetry.Start(context.Background(), telemetry.Defaults{Service: "shop-metrics-only"})
	require.NoError(t, err)
	assert.True(t, telemetry.Enabled())

	wrapped := telemetry.WrapLogger(zap.NewNop())
	assert.NotNil(t, wrapped)
	core, _ := observer.New(zap.InfoLevel)
	telemetry.WrapLogger(zap.New(core)).Info("logs only event")

	store := memorystore.NewInProcess("shop-cache")
	_, err = store.Count(context.Background(), memorystore.Ref{Declaration: "views", Name: "views:p1"})
	require.NoError(t, err)
	store.Close()

	stop()
	assert.Empty(t, receiver.Failures())
	assert.Empty(t, receiver.Spans(), "traces endpoint was not set")
	assert.NotEmpty(t, receiver.Metrics())
	assert.NotEmpty(t, receiver.Logs())
}
