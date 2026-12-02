// Package telemetry exports the traces, metrics and logs of a stack's server,
// job or worker over OTLP (D67; docs/stack-model.md, section 8.1). The
// generated entrypoint calls Start once with what it knows of its deployable,
// and everything else comes from OpenTelemetry's own environment variables:
//
//   - OTEL_EXPORTER_OTLP_ENDPOINT turns export on for traces, metrics and
//     logs. Signal-specific variables (OTEL_EXPORTER_OTLP_TRACES_ENDPOINT,
//     OTEL_EXPORTER_OTLP_METRICS_ENDPOINT, OTEL_EXPORTER_OTLP_LOGS_ENDPOINT)
//     turn on or override their own signal. Without any endpoint variable,
//     Start sets nothing up: no exporter, no background work, and the global
//     providers stay no-ops, so Handler and Transport return what they wrap.
//   - OTEL_EXPORTER_OTLP_HEADERS, OTEL_EXPORTER_OTLP_TIMEOUT and their
//     per-signal forms reach each exporter, which reads them itself.
//   - An https endpoint under googleapis.com gets the access token of the
//     workload's account from the metadata server on each export, unless a
//     headers variable names an authorization header (google.go). Its client
//     reads the timeout variables but not OTEL_EXPORTER_OTLP_CERTIFICATE or
//     the client certificate and key, which Google's endpoint has no use for.
//   - OTEL_EXPORTER_OTLP_PROTOCOL, and its traces, metrics and logs forms,
//     may only name http/protobuf, the one protocol the runtime exports over.
//   - OTEL_SERVICE_NAME and OTEL_RESOURCE_ATTRIBUTES override the defaults
//     the entrypoint gives.
//   - OTEL_TRACES_SAMPLER and OTEL_TRACES_SAMPLER_ARG pick the sampler,
//     parentbased_always_on unless set.
//   - OTEL_PROPAGATORS picks the propagators, tracecontext and baggage
//     unless set.
//   - OTEL_SDK_DISABLED=true turns export off whatever else is set.
//
// A value the runtime does not support stops Start with an error that
// names the variable, as a refused config field stops a server.
//
// With export on, Handler makes a server span and records request duration
// metrics per request, which the generated API's request log middleware
// names by its route template, Transport a client span per call another
// service's SDK makes, carrying W3C traceparent and tracestate, and Job a
// span per run of a job. WrapLogger bridges zap logs to the OTLP log
// exporter when log export is on, and Logger attaches W3C trace_id and
// span_id fields from a context for non-HTTP logs. The worker package makes
// a span and records claim/outcome metrics per message it handles. The
// function Start returns flushes buffered spans, metrics and logs and stops
// each exporter, so a job's run reaches the collector before the process
// exits.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelzap"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	lognoop "go.opentelemetry.io/otel/log/noop"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// The variables Start reads beside those the exporters and the resource
// read themselves.
const (
	EndpointVariable        = "OTEL_EXPORTER_OTLP_ENDPOINT"
	TracesEndpointVariable  = "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"
	MetricsEndpointVariable = "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"
	LogsEndpointVariable    = "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT"
	ProtocolVariable        = "OTEL_EXPORTER_OTLP_PROTOCOL"
	TracesProtocolVariable  = "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL"
	MetricsProtocolVariable = "OTEL_EXPORTER_OTLP_METRICS_PROTOCOL"
	LogsProtocolVariable    = "OTEL_EXPORTER_OTLP_LOGS_PROTOCOL"
	SamplerVariable         = "OTEL_TRACES_SAMPLER"
	SamplerArgVariable      = "OTEL_TRACES_SAMPLER_ARG"
	PropagatorsVariable     = "OTEL_PROPAGATORS"
	DisabledVariable        = "OTEL_SDK_DISABLED"
)

// Protocol is the one OTLP protocol the runtime exports over.
const Protocol = "http/protobuf"

// The resource attributes Defaults sets beside service.name.
const (
	// StackAttribute is the stack the deployable is of.
	StackAttribute = "service.namespace"
	// KindAttribute is the deployable's kind: server, job or worker.
	KindAttribute = "superschematic.deployable.kind"
)

// JobAttribute names the job a job's span runs.
const JobAttribute = "superschematic.job"

// flushTimeout bounds how long the function Start returns waits for the
// telemetry still buffered to reach the collector.
const flushTimeout = 5 * time.Second

// defaultExportTimeout bounds one export through the client that sends
// Google's access token (google.go) when no timeout variable says, as the
// exporter's own client's default does.
const defaultExportTimeout = 10 * time.Second

// scope is the instrumentation scope of the telemetry the package makes
// itself.
const scope = "github.com/parable-work/superschematic/runtime/http/go/telemetry"

// healthPaths are the paths Handler makes no span for: the platform's
// probes, which the generated server answers.
var healthPaths = map[string]bool{"/healthz": true, "/readyz": true}

// enabled is whether Start turned export on for at least one signal.
var enabled atomic.Bool

// activeLoggerProvider holds the active OTLP LoggerProvider while log export
// is enabled, so WrapLogger bridges zap logs to it.
var activeLoggerProvider atomic.Pointer[sdklog.LoggerProvider]

// Defaults is what the generated entrypoint knows of its deployable, the
// defaults of its resource, which OTEL_SERVICE_NAME and
// OTEL_RESOURCE_ATTRIBUTES override.
type Defaults struct {
	// Service is the deployable's name, the default service.name.
	Service string

	// Stack is the stack's name, service.namespace.
	Stack string

	// Kind is the deployable's kind: server, job or worker.
	Kind string

	// Logger logs that export is on, and what the SDK reports, such as an
	// export that failed; nil logs nothing.
	Logger *zap.Logger
}

// Start sets up export from the environment, as the package says, and
// returns the function that flushes buffered spans, metrics and logs and
// stops the exporters, which the entrypoint defers. With export off it sets
// nothing up and returns a function that does nothing.
func Start(ctx context.Context, d Defaults) (stop func(), err error) {
	logger := d.Logger
	if logger == nil {
		logger = zap.NewNop()
	}
	cfg, err := readConfig(os.Getenv)
	if err != nil {
		return nil, err
	}
	if !cfg.on() {
		return func() {}, nil
	}
	res, err := resource.New(ctx,
		resource.WithTelemetrySDK(),
		resource.WithAttributes(d.attributes()...),
		resource.WithFromEnv(),
	)
	if err != nil {
		return nil, fmt.Errorf("OTEL_SERVICE_NAME or OTEL_RESOURCE_ATTRIBUTES: %w", err)
	}

	var tracerProvider *sdktrace.TracerProvider
	var meterProvider *sdkmetric.MeterProvider
	var logProvider *sdklog.LoggerProvider
	cleanup := func() {
		cctx, cancel := context.WithTimeout(context.Background(), flushTimeout)
		defer cancel()
		if tracerProvider != nil {
			_ = tracerProvider.Shutdown(cctx)
		}
		if meterProvider != nil {
			_ = meterProvider.Shutdown(cctx)
		}
		if logProvider != nil {
			_ = logProvider.Shutdown(cctx)
		}
	}

	var traceGoogle, metricGoogle, logGoogle bool
	if cfg.traces.on {
		var options []otlptracehttp.Option
		traceGoogle = googleAuthFor(cfg.traces.endpoint, TracesHeadersVariable, os.Getenv)
		if traceGoogle {
			options = append(options, otlptracehttp.WithHTTPClient(&http.Client{
				Transport: newGoogleTokenTransport(nil, endpointHost(cfg.traces.endpoint), ""),
				Timeout:   exportTimeoutFor(TracesTimeoutVariable, os.Getenv),
			}))
		}
		exporter, err := otlptracehttp.New(ctx, options...)
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("the OTLP trace exporter: %w", err)
		}
		tracerProvider = sdktrace.NewTracerProvider(
			sdktrace.WithBatcher(exporter),
			sdktrace.WithResource(res),
			sdktrace.WithSampler(cfg.sampler),
		)
	}

	if cfg.metrics.on {
		var options []otlpmetrichttp.Option
		metricGoogle = googleAuthFor(cfg.metrics.endpoint, MetricsHeadersVariable, os.Getenv)
		if metricGoogle {
			options = append(options, otlpmetrichttp.WithHTTPClient(&http.Client{
				Transport: newGoogleTokenTransport(nil, endpointHost(cfg.metrics.endpoint), ""),
				Timeout:   exportTimeoutFor(MetricsTimeoutVariable, os.Getenv),
			}))
		}
		exporter, err := otlpmetrichttp.New(ctx, options...)
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("the OTLP metric exporter: %w", err)
		}
		meterProvider = sdkmetric.NewMeterProvider(
			sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exporter)),
			sdkmetric.WithResource(res),
		)
	}

	if cfg.logs.on {
		var options []otlploghttp.Option
		logGoogle = googleAuthFor(cfg.logs.endpoint, LogsHeadersVariable, os.Getenv)
		if logGoogle {
			options = append(options, otlploghttp.WithHTTPClient(&http.Client{
				Transport: newGoogleTokenTransport(nil, endpointHost(cfg.logs.endpoint), ""),
				Timeout:   exportTimeoutFor(LogsTimeoutVariable, os.Getenv),
			}))
		}
		exporter, err := otlploghttp.New(ctx, options...)
		if err != nil {
			cleanup()
			return nil, fmt.Errorf("the OTLP log exporter: %w", err)
		}
		logProvider = sdklog.NewLoggerProvider(
			sdklog.WithProcessor(sdklog.NewBatchProcessor(exporter)),
			sdklog.WithResource(res),
		)
	}

	// Report SDK diagnostics through the unwrapped logger so failed OTLP log
	// exports cannot recursively trigger more OTLP log exports.
	otel.SetErrorHandler(otel.ErrorHandlerFunc(func(err error) {
		logger.Warn("telemetry", zap.Error(err))
	}))
	if tracerProvider != nil {
		otel.SetTracerProvider(tracerProvider)
		otel.SetTextMapPropagator(cfg.propagator)
	}
	if meterProvider != nil {
		otel.SetMeterProvider(meterProvider)
	}
	if logProvider != nil {
		otel.SetLoggerProvider(logProvider)
		activeLoggerProvider.Store(logProvider)
	}
	enabled.Store(true)
	if cfg.traces.on {
		logger.Info("exporting traces", zap.String("endpoint", cfg.traces.endpoint), zap.String("protocol", Protocol), zap.Bool("googleAuth", traceGoogle))
	}
	if cfg.metrics.on {
		logger.Info("exporting metrics", zap.String("endpoint", cfg.metrics.endpoint), zap.String("protocol", Protocol), zap.Bool("googleAuth", metricGoogle))
	}
	if cfg.logs.on {
		logger.Info("exporting logs", zap.String("endpoint", cfg.logs.endpoint), zap.String("protocol", Protocol), zap.Bool("googleAuth", logGoogle))
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			cctx, cancel := context.WithTimeout(context.Background(), flushTimeout)
			defer cancel()
			if tracerProvider != nil {
				if err := tracerProvider.Shutdown(cctx); err != nil {
					logger.Warn("flush the traces", zap.Error(err))
				}
			}
			if meterProvider != nil {
				if err := meterProvider.Shutdown(cctx); err != nil {
					logger.Warn("flush the metrics", zap.Error(err))
				}
			}
			if logProvider != nil {
				if err := logProvider.Shutdown(cctx); err != nil {
					logger.Warn("flush the logs", zap.Error(err))
				}
			}
			enabled.Store(false)
			activeLoggerProvider.Store(nil)
			if tracerProvider != nil {
				otel.SetTracerProvider(noop.NewTracerProvider())
				otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
			}
			if meterProvider != nil {
				otel.SetMeterProvider(metricnoop.NewMeterProvider())
			}
			if logProvider != nil {
				otel.SetLoggerProvider(lognoop.NewLoggerProvider())
			}
		})
	}, nil
}

// Enabled reports whether Start turned export on.
func Enabled() bool {
	return enabled.Load()
}

// WrapLogger tees base with the OTLP zap bridge when log export is enabled,
// preserving base's enabled level and translating W3C trace_id/span_id fields
// into OTLP log record trace context. With log export off it returns base
// unchanged (or zap.NewNop() when base is nil).
func WrapLogger(base *zap.Logger) *zap.Logger {
	if base == nil {
		return zap.NewNop()
	}
	lp := activeLoggerProvider.Load()
	if lp == nil {
		return base
	}
	bridge := &traceBridgeCore{
		level: base.Core(),
		inner: otelzap.NewCore(scope, otelzap.WithLoggerProvider(lp)),
	}
	return base.WithOptions(zap.WrapCore(func(core zapcore.Core) zapcore.Core {
		return zapcore.NewTee(core, bridge)
	}))
}

// Logger enriches base with W3C lowercase hex trace_id and span_id fields
// from ctx's active span when valid, for non-HTTP logs such as jobs and
// workers. When base was wrapped with WrapLogger, the exported OTLP log
// record carries the same trace and span IDs.
func Logger(ctx context.Context, base *zap.Logger) *zap.Logger {
	if base == nil {
		return zap.NewNop()
	}
	if ctx == nil {
		return base
	}
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return base
	}
	return base.With(
		zap.String("trace_id", sc.TraceID().String()),
		zap.String("span_id", sc.SpanID().String()),
	)
}

// Traceparent injects ctx's active trace context into a W3C traceparent
// header value, or returns "" when telemetry is disabled or ctx carries no
// valid span context. Generated ORM packages wire this hook on enqueue so
// queue messages continue their enqueuer's trace without importing
// OpenTelemetry in the ORM.
func Traceparent(ctx context.Context) string {
	if !Enabled() || ctx == nil {
		return ""
	}
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)
	return carrier.Get("traceparent")
}

// Handler makes a server span and records request duration metrics for each
// request next serves, but for /healthz and /readyz, the child of the trace
// an incoming traceparent names. The span is named by the method until the
// generated API's request log middleware names it by its route template.
// With export off it is next itself.
func Handler(next http.Handler) http.Handler {
	if !Enabled() {
		return next
	}
	return otelhttp.NewHandler(next, "server",
		otelhttp.WithFilter(func(r *http.Request) bool { return !healthPaths[r.URL.Path] }),
	)
}

// Transport makes a client span for each call base makes and sends its
// trace context in traceparent and tracestate: the transport of the SDK
// client of a calls edge. A nil base is http.DefaultTransport. With export
// off it is base itself.
func Transport(base http.RoundTripper) http.RoundTripper {
	if !Enabled() {
		return base
	}
	return otelhttp.NewTransport(base,
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return r.Method }),
	)
}

// Job runs a job's method in a span named after its @job class, whose
// status records the run's error.
func Job(ctx context.Context, name string, run func(context.Context) error) error {
	ctx, span := otel.Tracer(scope).Start(ctx, name,
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(attribute.String(JobAttribute, name)),
	)
	defer span.End()
	err := run(ctx)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}
	return err
}

// attributes are the resource attributes of d.
func (d Defaults) attributes() []attribute.KeyValue {
	var attrs []attribute.KeyValue
	if d.Service != "" {
		attrs = append(attrs, attribute.String("service.name", d.Service))
	}
	if d.Stack != "" {
		attrs = append(attrs, attribute.String(StackAttribute, d.Stack))
	}
	if d.Kind != "" {
		attrs = append(attrs, attribute.String(KindAttribute, d.Kind))
	}
	return attrs
}

// traceBridgeCore wraps otelzap.Core so it respects the wrapped logger's
// minimum level and extracts W3C hex trace_id/span_id string fields into an
// OpenTelemetry span context when emitting OTLP log records.
type traceBridgeCore struct {
	level   zapcore.LevelEnabler
	inner   zapcore.Core
	traceID string
	spanID  string
	hasCtx  bool
}

func (c *traceBridgeCore) Enabled(lvl zapcore.Level) bool {
	return c.level.Enabled(lvl) && c.inner.Enabled(lvl)
}

func (c *traceBridgeCore) With(fields []zapcore.Field) zapcore.Core {
	next := &traceBridgeCore{
		level:   c.level,
		traceID: c.traceID,
		spanID:  c.spanID,
		hasCtx:  c.hasCtx,
	}
	for _, f := range fields {
		switch {
		case f.Type == zapcore.StringType && f.Key == "trace_id":
			next.traceID = f.String
		case f.Type == zapcore.StringType && f.Key == "span_id":
			next.spanID = f.String
		case isContextField(f):
			next.hasCtx = true
		}
	}
	withFields := fields
	if !next.hasCtx {
		if ctx, ok := spanContextFromHex(next.traceID, next.spanID); ok {
			withFields = append(append([]zapcore.Field(nil), fields...), zap.Any("", ctx))
		}
	}
	next.inner = c.inner.With(withFields)
	return next
}

func (c *traceBridgeCore) Check(ent zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(ent.Level) {
		return ce.AddCore(ent, c)
	}
	return ce
}

func (c *traceBridgeCore) Write(ent zapcore.Entry, fields []zapcore.Field) error {
	tid, sid, hasCtx := c.traceID, c.spanID, c.hasCtx
	for _, f := range fields {
		switch {
		case f.Type == zapcore.StringType && f.Key == "trace_id":
			tid = f.String
		case f.Type == zapcore.StringType && f.Key == "span_id":
			sid = f.String
		case isContextField(f):
			hasCtx = true
		}
	}
	writeFields := fields
	if !hasCtx {
		if ctx, ok := spanContextFromHex(tid, sid); ok {
			writeFields = append(append([]zapcore.Field(nil), fields...), zap.Any("", ctx))
		}
	}
	return c.inner.Write(ent, writeFields)
}

func (c *traceBridgeCore) Sync() error {
	return c.inner.Sync()
}

func isContextField(f zapcore.Field) bool {
	if f.Interface == nil {
		return false
	}
	_, ok := f.Interface.(context.Context)
	return ok
}

func spanContextFromHex(traceHex, spanHex string) (context.Context, bool) {
	if traceHex == "" || spanHex == "" {
		return nil, false
	}
	tid, err := trace.TraceIDFromHex(traceHex)
	if err != nil {
		return nil, false
	}
	sid, err := trace.SpanIDFromHex(spanHex)
	if err != nil {
		return nil, false
	}
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    tid,
		SpanID:     sid,
		TraceFlags: trace.FlagsSampled,
	})
	if !sc.IsValid() {
		return nil, false
	}
	return trace.ContextWithSpanContext(context.Background(), sc), true
}

type signalConfig struct {
	on          bool
	endpoint    string
	endpointVar string
}

// config is what Start reads from the environment.
type config struct {
	traces     signalConfig
	metrics    signalConfig
	logs       signalConfig
	sampler    sdktrace.Sampler
	propagator propagation.TextMapPropagator
}

func (c config) on() bool {
	return c.traces.on || c.metrics.on || c.logs.on
}

func resolveSignalEndpoint(getenv func(string) string, signalVar string) signalConfig {
	if ep := strings.TrimSpace(getenv(signalVar)); ep != "" {
		return signalConfig{on: true, endpoint: ep, endpointVar: signalVar}
	}
	if ep := strings.TrimSpace(getenv(EndpointVariable)); ep != "" {
		return signalConfig{on: true, endpoint: ep, endpointVar: EndpointVariable}
	}
	return signalConfig{}
}

// readConfig reads the variables the package's documentation lists, and
// refuses each value the runtime does not support, naming its variable.
func readConfig(getenv func(string) string) (config, error) {
	var cfg config
	disabled := strings.EqualFold(strings.TrimSpace(getenv(DisabledVariable)), "true")
	if disabled {
		return cfg, nil
	}
	cfg.traces = resolveSignalEndpoint(getenv, TracesEndpointVariable)
	cfg.metrics = resolveSignalEndpoint(getenv, MetricsEndpointVariable)
	cfg.logs = resolveSignalEndpoint(getenv, LogsEndpointVariable)
	if !cfg.on() {
		return cfg, nil
	}
	var problems []error
	checked := map[string]bool{}
	for _, sig := range []signalConfig{cfg.traces, cfg.metrics, cfg.logs} {
		if !sig.on || checked[sig.endpointVar] {
			continue
		}
		checked[sig.endpointVar] = true
		if err := checkEndpoint(sig.endpoint); err != nil {
			problems = append(problems, fmt.Errorf("%s is %q: %w", sig.endpointVar, sig.endpoint, err))
		}
	}
	for _, name := range []string{TracesProtocolVariable, MetricsProtocolVariable, LogsProtocolVariable, ProtocolVariable} {
		if value := strings.TrimSpace(getenv(name)); value != "" && value != Protocol {
			problems = append(problems, fmt.Errorf("%s is %q; the runtime exports over %s alone", name, value, Protocol))
		}
	}
	var err error
	if cfg.sampler, err = readSampler(getenv); err != nil {
		problems = append(problems, err)
	}
	if cfg.propagator, err = readPropagators(getenv(PropagatorsVariable)); err != nil {
		problems = append(problems, err)
	}
	return cfg, errors.Join(problems...)
}

// checkEndpoint refuses an endpoint that is not an http or https URL with a
// host, which the exporter would otherwise leave for its default.
func checkEndpoint(endpoint string) error {
	u, err := url.Parse(endpoint)
	if err != nil {
		return err
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("it is no http or https URL")
	}
	return nil
}

// readSampler reads OTEL_TRACES_SAMPLER and OTEL_TRACES_SAMPLER_ARG.
func readSampler(getenv func(string) string) (sdktrace.Sampler, error) {
	name := strings.TrimSpace(getenv(SamplerVariable))
	ratio := func() (float64, error) {
		arg := strings.TrimSpace(getenv(SamplerArgVariable))
		if arg == "" {
			return 1, nil
		}
		r, err := strconv.ParseFloat(arg, 64)
		if err != nil || r < 0 || r > 1 {
			return 0, fmt.Errorf("%s is %q; it is a number from 0 to 1", SamplerArgVariable, arg)
		}
		return r, nil
	}
	switch name {
	case "", "parentbased_always_on":
		return sdktrace.ParentBased(sdktrace.AlwaysSample()), nil
	case "always_on":
		return sdktrace.AlwaysSample(), nil
	case "always_off":
		return sdktrace.NeverSample(), nil
	case "parentbased_always_off":
		return sdktrace.ParentBased(sdktrace.NeverSample()), nil
	case "traceidratio", "parentbased_traceidratio":
		r, err := ratio()
		if err != nil {
			return nil, err
		}
		if name == "traceidratio" {
			return sdktrace.TraceIDRatioBased(r), nil
		}
		return sdktrace.ParentBased(sdktrace.TraceIDRatioBased(r)), nil
	}
	return nil, fmt.Errorf("%s is %q; the runtime samples with always_on, always_off, traceidratio, parentbased_always_on, parentbased_always_off or parentbased_traceidratio", SamplerVariable, name)
}

// readPropagators reads OTEL_PROPAGATORS: tracecontext and baggage unless
// it is set, none for no propagator.
func readPropagators(value string) (propagation.TextMapPropagator, error) {
	if strings.TrimSpace(value) == "" {
		value = "tracecontext,baggage"
	}
	var props []propagation.TextMapPropagator
	seen := map[string]bool{}
	for _, name := range strings.Split(value, ",") {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		switch name {
		case "tracecontext":
			props = append(props, propagation.TraceContext{})
		case "baggage":
			props = append(props, propagation.Baggage{})
		case "none":
		default:
			return nil, fmt.Errorf("%s names %q; the runtime propagates tracecontext and baggage, or none", PropagatorsVariable, name)
		}
	}
	if seen["none"] {
		props = nil
	}
	return propagation.NewCompositeTextMapPropagator(props...), nil
}
