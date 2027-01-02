//! Trace export of a stack's Rust server, job or worker over OTLP (D67;
//! section 8.6 of `docs/stack-model.md`), with the `otel` feature. The
//! generated `main.rs` calls [`main`] once, in place of
//! [`logging::init_json_as`](crate::logging::init_json_as), with what it
//! knows of its deployable, and everything else comes from OpenTelemetry's
//! own environment variables:
//!
//! - `OTEL_EXPORTER_OTLP_ENDPOINT`, or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`,
//!   turns export on. Without either, [`start`] installs the JSON-line log
//!   alone: no exporter, no background work, and no OpenTelemetry layer, so
//!   [`ServerLayer`] calls through, [`transport`] is `None` and [`job`]
//!   only awaits.
//! - `OTEL_EXPORTER_OTLP_HEADERS`, `OTEL_EXPORTER_OTLP_TIMEOUT` and their
//!   per-signal forms reach the exporter, which reads them itself.
//! - An `https` endpoint under `googleapis.com`, Cloud Trace's OTLP endpoint, gets
//!   the access token of the workload's account from the metadata server
//!   on each export (`GCE_METADATA_HOST` when set, else
//!   `metadata.google.internal`), held until five minutes before it
//!   expires, unless a headers variable names an `authorization` header
//!   (D67, amended). An export that gets no token fails, as any other.
//! - `OTEL_EXPORTER_OTLP_PROTOCOL`, and its traces form, may only name
//!   `http/protobuf`, the one protocol the runtime exports over.
//! - `OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES` override the
//!   defaults the entrypoint gives.
//! - `OTEL_TRACES_SAMPLER` and `OTEL_TRACES_SAMPLER_ARG` pick the sampler,
//!   `parentbased_always_on` unless set.
//! - `OTEL_PROPAGATORS` picks the propagators, `tracecontext` and `baggage`
//!   unless set.
//! - `OTEL_SDK_DISABLED=true` turns export off whatever else is set.
//!
//! A value the runtime does not support is a [`TelemetryError`] naming the
//! variable, as a refused config field stops a server.
//!
//! With export on, the log's subscriber gains `tracing-opentelemetry`'s
//! layer, so a span the runtime opens, and a span the implementation opens
//! inside it, is an OpenTelemetry span. The layer takes no event, and none
//! of the runtime's spans that live as long as the process, an API's
//! ([`api_span`](crate::logging::api_span)) or a worker's loop. The
//! runtime's spans carry their OpenTelemetry attributes beside the fields
//! of `tracing`, so the log's lines are the same with export on or off.
//! [`ServerLayer`] makes a server span per request but `/healthz` and
//! `/readyz`, the child of an incoming `traceparent`, named by its method
//! and the template of the operation whose route takes it; [`transport`]
//! a client span per call a `calls` edge's SDK client makes, whose context
//! the call carries in `traceparent` and `tracestate`; [`job`] a span per
//! run of a job; and the worker loop a span per message. [`Telemetry`]
//! flushes the spans still buffered when it is dropped, so a job's run
//! reaches the collector before the process exits.
//!
//! The exporter sends through the `http-client` feature's `reqwest`, on a
//! current-thread runtime of its own, from the batch processor's thread, so
//! export runs on whatever runtime the deployable runs.

#[cfg(any(feature = "postgres", feature = "sqlite"))]
use std::collections::HashMap;
use std::fmt;
use std::future::Future;
#[cfg(feature = "server")]
use std::pin::Pin;
use std::process::ExitCode;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex, PoisonError};
#[cfg(feature = "server")]
use std::task::{Context, Poll};
use std::time::{Duration, Instant, SystemTime};

use async_trait::async_trait;
use bytes::Bytes;
use http::{Request, Response};
use opentelemetry::metrics::NoopMeterProvider;
use opentelemetry::propagation::{TextMapCompositePropagator, TextMapPropagator};
use opentelemetry::trace::{Status, TracerProvider as _};
use opentelemetry::{global, KeyValue};
use opentelemetry_appender_tracing::layer::OpenTelemetryTracingBridge;
#[cfg(feature = "server")]
use opentelemetry_http::HeaderExtractor;
use opentelemetry_http::{HeaderInjector, HttpClient, HttpError};
use opentelemetry_otlp::{Protocol, WithExportConfig as _, WithHttpConfig as _};
use opentelemetry_sdk::logs::SdkLoggerProvider;
use opentelemetry_sdk::metrics::SdkMeterProvider;
use opentelemetry_sdk::propagation::{BaggagePropagator, TraceContextPropagator};
use opentelemetry_sdk::resource::{EnvResourceDetector, TelemetryResourceDetector};
use opentelemetry_sdk::trace::{Sampler, SdkTracerProvider};
use opentelemetry_sdk::Resource;
#[cfg(feature = "server")]
use tower_layer::Layer;
#[cfg(feature = "server")]
use tower_service::Service;
use tracing::{Dispatch, Instrument as _, Metadata};
use tracing_opentelemetry::OpenTelemetrySpanExt as _;
use tracing_subscriber::filter::filter_fn;
use tracing_subscriber::layer::{Layer as _, SubscriberExt as _};

use crate::logging::{self, JsonLines};
#[cfg(feature = "server")]
use crate::OperationInfo;

/// The one OTLP protocol the runtime exports over.
pub const PROTOCOL: &str = "http/protobuf";

/// The resource attribute that names the deployable's kind.
pub const KIND_ATTRIBUTE: &str = "superschematic.deployable.kind";

/// The span attribute that names the job a job's span runs.
pub const JOB_ATTRIBUTE: &str = "superschematic.job";

/// Metric name for HTTP server request duration in seconds.
pub const METRIC_HTTP_SERVER_DURATION: &str = "http.server.request.duration";

/// Metric name for queue claim counts by queue and outcome.
pub const METRIC_QUEUE_CLAIMS: &str = "superschematic.queue.claims";

/// Metric name for queue message terminal or retry outcomes by queue and outcome.
pub const METRIC_QUEUE_OUTCOMES: &str = "superschematic.queue.outcomes";

/// Metric name for queue message handler execution duration in seconds.
pub const METRIC_QUEUE_PROCESS_DURATION: &str = "superschematic.queue.process.duration";

/// The target of the runtime's spans, which the OpenTelemetry layer takes.
const TARGET: &str = module_path!();

/// The instrumentation scope of the spans and metrics.
const SCOPE: &str = "superschematic-http-runtime";

/// How long dropping [`Telemetry`] waits for buffered telemetry to reach the
/// collector.
const FLUSH_TIMEOUT: Duration = Duration::from_secs(5);

/// How long one export may take when `OTEL_EXPORTER_OTLP_TIMEOUT` does not
/// say: OpenTelemetry's default.
const EXPORT_TIMEOUT: Duration = Duration::from_secs(10);

/// Internal exporter and transport log targets excluded from the OTLP log
/// bridge to prevent recursive export feedback loops.
const INTERNAL_LOG_TARGETS: [&str; 10] = [
    "opentelemetry",
    "reqwest",
    "hyper",
    "hyper_util",
    "h2",
    "rustls",
    "tower",
    "rustls_platform_verifier",
    "mio",
    "want",
];

/// The paths [`ServerLayer`] makes no span or metric for: the platform's probes.
#[cfg(feature = "server")]
const HEALTH_PATHS: [&str; 2] = ["/healthz", "/readyz"];

/// The runtime's spans that live as long as the process, which the
/// OpenTelemetry layer leaves out, by target and name: they would hold
/// every request's span as a child of one span hours long.
const PROCESS_SPANS: [(&str, &str); 2] = [
    ("superschematic_http_runtime::logging", "api"),
    ("superschematic_http_runtime::worker", "worker"),
];

/// Whether [`start`] turned any telemetry signal on.
static ENABLED: AtomicBool = AtomicBool::new(false);

/// Whether trace export is on.
static TRACES_ENABLED: AtomicBool = AtomicBool::new(false);

/// Whether metric export is on.
static METRICS_ENABLED: AtomicBool = AtomicBool::new(false);

/// What the generated entrypoint knows of its deployable: the log's fields
/// and the resource's defaults, which `OTEL_SERVICE_NAME` and
/// `OTEL_RESOURCE_ATTRIBUTES` override.
#[derive(Clone, Copy, Debug)]
pub struct Defaults<'a> {
    /// The stack's name: `service.namespace`, and `stack` on each line.
    pub stack: &'a str,
    /// The deployable's kind, [`logging::SERVER`], [`logging::JOB`] or
    /// [`logging::WORKER`]: `superschematic.deployable.kind`, and the field
    /// that names the deployable on each line.
    pub kind: &'a str,
    /// The deployable's name, the default `service.name`.
    pub name: &'a str,
}

/// Install the process logger, await the generated entrypoint and its
/// cleanup, and flush telemetry before returning the process exit code.
pub async fn main<E: fmt::Display>(
    defaults: Defaults<'_>,
    entrypoint: impl Future<Output = Result<(), E>>,
) -> ExitCode {
    let failure = match defaults.kind {
        logging::SERVER => "server stopped",
        logging::WORKER => "worker failed",
        logging::DERIVER => "deriver failed",
        "app" => "app stopped",
        _ => "stopped",
    };
    run(defaults, entrypoint, failure).await
}

pub(crate) async fn run<E: fmt::Display>(
    defaults: Defaults<'_>,
    entrypoint: impl Future<Output = Result<(), E>>,
    failure: &str,
) -> ExitCode {
    let _telemetry = match start(defaults) {
        Ok(telemetry) => telemetry,
        Err(err) => {
            eprintln!("{}: install the logger: {err}", defaults.name);
            return ExitCode::FAILURE;
        }
    };
    if defaults.kind == logging::JOB {
        let started = Instant::now();
        let result = entrypoint.await;
        return job_status(result, started.elapsed().as_secs_f64());
    }
    match entrypoint.await {
        Ok(()) => {
            if defaults.kind == "app" {
                tracing::info!("stopped");
            }
            ExitCode::SUCCESS
        }
        Err(err) => {
            tracing::error!(error = %err, "{failure}");
            ExitCode::FAILURE
        }
    }
}

fn job_status<E: fmt::Display>(result: Result<(), E>, took: f64) -> ExitCode {
    match result {
        Ok(()) => {
            tracing::info!(took, "job done");
            ExitCode::SUCCESS
        }
        Err(err) => {
            tracing::error!(took, error = %err, "job failed");
            ExitCode::FAILURE
        }
    }
}

/// Why trace export could not start.
#[derive(Debug)]
pub enum TelemetryError {
    /// Variables hold values the runtime does not support, each named.
    Config(Vec<String>),
    /// The exporter could not be built.
    Exporter(String),
    /// The process already has a subscriber.
    Subscriber(tracing::dispatcher::SetGlobalDefaultError),
}

impl fmt::Display for TelemetryError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            TelemetryError::Config(problems) => f.write_str(&problems.join("; ")),
            TelemetryError::Exporter(err) => write!(f, "the OTLP exporter: {err}"),
            TelemetryError::Subscriber(err) => write!(f, "install the logger: {err}"),
        }
    }
}

impl std::error::Error for TelemetryError {}

/// Telemetry export while it runs: dropping it, or [`Telemetry::shutdown`],
/// flushes buffered spans, metrics, and logs and stops the exporters.
#[must_use = "dropping it stops telemetry export"]
pub struct Telemetry {
    tracer_provider: Option<SdkTracerProvider>,
    meter_provider: Option<SdkMeterProvider>,
    logger_provider: Option<SdkLoggerProvider>,
}

impl fmt::Debug for Telemetry {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("Telemetry")
            .field("enabled", &self.enabled())
            .finish()
    }
}

impl Telemetry {
    /// Whether any telemetry export signal is on.
    pub fn enabled(&self) -> bool {
        self.tracer_provider.is_some()
            || self.meter_provider.is_some()
            || self.logger_provider.is_some()
    }

    /// Flushes buffered telemetry within five seconds and stops the exporters.
    /// It blocks the thread it runs on.
    pub fn shutdown(mut self) {
        self.stop();
    }

    fn stop(&mut self) {
        let tracer = self.tracer_provider.take();
        let meter = self.meter_provider.take();
        let logger = self.logger_provider.take();
        if tracer.is_none() && meter.is_none() && logger.is_none() {
            return;
        }
        ENABLED.store(false, Ordering::SeqCst);
        TRACES_ENABLED.store(false, Ordering::SeqCst);
        METRICS_ENABLED.store(false, Ordering::SeqCst);
        global::set_text_map_propagator(TextMapCompositePropagator::new(Vec::new()));
        global::set_meter_provider(NoopMeterProvider::new());
        shutdown_provider(
            "flush the logs",
            logger.map(|p| p.shutdown_with_timeout(FLUSH_TIMEOUT)),
        );
        shutdown_provider(
            "flush the metrics",
            meter.map(|p| p.shutdown_with_timeout(FLUSH_TIMEOUT)),
        );
        shutdown_provider(
            "flush the traces",
            tracer.map(|p| p.shutdown_with_timeout(FLUSH_TIMEOUT)),
        );
    }
}

fn shutdown_provider<E: fmt::Display>(message: &'static str, result: Option<Result<(), E>>) {
    if let Some(Err(err)) = result {
        tracing::warn!(error = %err, "{message}");
    }
}

impl Drop for Telemetry {
    fn drop(&mut self) {
        self.stop();
    }
}

/// Installs the deployable's log, [`logging::json_lines_as`], for the
/// process, with the OpenTelemetry layers beside it when the environment
/// turns export on. It fails when a variable holds a value the runtime does
/// not support, or when the process already has a subscriber.
pub fn start(defaults: Defaults<'_>) -> Result<Telemetry, TelemetryError> {
    let json = logging::json_lines_as(defaults.stack, defaults.kind, defaults.name);
    let (telemetry, dispatch) = dispatch(defaults, json)?;
    tracing::dispatcher::set_global_default(dispatch).map_err(TelemetryError::Subscriber)?;
    if telemetry.tracer_provider.is_some() {
        tracing::info!(
            endpoint = %signal_endpoint(&env, "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT").unwrap_or_default(),
            protocol = PROTOCOL,
            "exporting traces"
        );
    }
    if telemetry.meter_provider.is_some() {
        tracing::info!(
            endpoint = %signal_endpoint(&env, "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT").unwrap_or_default(),
            protocol = PROTOCOL,
            "exporting metrics"
        );
    }
    if telemetry.logger_provider.is_some() {
        tracing::info!(
            endpoint = %signal_endpoint(&env, "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT").unwrap_or_default(),
            protocol = PROTOCOL,
            "exporting logs"
        );
    }
    Ok(telemetry)
}

/// [`start`] without installing the subscriber: the [`Dispatch`] of the
/// OpenTelemetry span layer, `json`, and the OpenTelemetry log bridge when
/// export is on, for a test or a process that installs its subscriber itself.
pub fn dispatch(
    defaults: Defaults<'_>,
    json: JsonLines,
) -> Result<(Telemetry, Dispatch), TelemetryError> {
    let config = read_config(&env)?;
    let Some(config) = config else {
        let dispatch = Dispatch::new(tracing_subscriber::registry().with(json));
        return Ok((
            Telemetry {
                tracer_provider: None,
                meter_provider: None,
                logger_provider: None,
            },
            dispatch,
        ));
    };
    let resource = build_resource(defaults);
    let tracer_provider = match config.traces {
        Some(sig) => Some(build_tracer_provider(
            sig,
            config.sampler,
            resource.clone(),
        )?),
        None => None,
    };
    let meter_provider = match config.metrics {
        Some(sig) => Some(build_meter_provider(sig, resource.clone())?),
        None => None,
    };
    let logger_provider = match config.logs {
        Some(sig) => Some(build_logger_provider(sig, resource)?),
        None => None,
    };
    let otel_layer = tracer_provider.as_ref().map(|provider| {
        tracing_opentelemetry::layer()
            .with_tracer(provider.tracer(SCOPE))
            .with_location(false)
            .with_threads(false)
            .with_tracked_inactivity(false)
            .with_level(false)
            .with_target(false)
            .with_filter(filter_fn(takes))
    });
    let min_level = json.level();
    let log_bridge = logger_provider.as_ref().map(|provider| {
        OpenTelemetryTracingBridge::new(provider)
            .with_filter(filter_fn(move |meta| takes_log(meta, min_level)))
    });
    // Register the OpenTelemetry span layer before `json` and `log_bridge` so
    // active span context is attached before either reads trace_id/span_id.
    let dispatch = Dispatch::new(
        tracing_subscriber::registry()
            .with(otel_layer)
            .with(json)
            .with(log_bridge),
    );
    global::set_text_map_propagator(config.propagator);
    if let Some(provider) = &meter_provider {
        global::set_meter_provider(provider.clone());
    }
    TRACES_ENABLED.store(tracer_provider.is_some(), Ordering::SeqCst);
    METRICS_ENABLED.store(meter_provider.is_some(), Ordering::SeqCst);
    ENABLED.store(true, Ordering::SeqCst);
    Ok((
        Telemetry {
            tracer_provider,
            meter_provider,
            logger_provider,
        },
        dispatch,
    ))
}

fn build_resource(defaults: Defaults<'_>) -> Resource {
    let mut resource = Resource::builder_empty()
        .with_detector(Box::new(TelemetryResourceDetector))
        .with_attributes([
            KeyValue::new("service.name", defaults.name.to_string()),
            KeyValue::new("service.namespace", defaults.stack.to_string()),
            KeyValue::new(KIND_ATTRIBUTE, defaults.kind.to_string()),
        ])
        .with_detector(Box::new(EnvResourceDetector::new()));
    if let Some(name) = env("OTEL_SERVICE_NAME") {
        resource = resource.with_service_name(name);
    }
    resource.build()
}

fn build_tracer_provider(
    sig: SignalConfig,
    sampler: Sampler,
    resource: Resource,
) -> Result<SdkTracerProvider, TelemetryError> {
    let exporter = opentelemetry_otlp::SpanExporter::builder()
        .with_http()
        .with_protocol(Protocol::HttpBinary)
        .with_http_client(ExportClient::new(
            sig.timeout,
            google_auth(&sig.endpoint, &env, "OTEL_EXPORTER_OTLP_TRACES_HEADERS")
                .then(|| GoogleToken::new(&metadata_host())),
        )?)
        .build()
        .map_err(|err| TelemetryError::Exporter(err.to_string()))?;
    Ok(SdkTracerProvider::builder()
        .with_batch_exporter(exporter)
        .with_sampler(sampler)
        .with_resource(resource)
        .build())
}

fn build_meter_provider(
    sig: SignalConfig,
    resource: Resource,
) -> Result<SdkMeterProvider, TelemetryError> {
    let exporter = opentelemetry_otlp::MetricExporter::builder()
        .with_http()
        .with_protocol(Protocol::HttpBinary)
        .with_http_client(ExportClient::new(
            sig.timeout,
            google_auth(&sig.endpoint, &env, "OTEL_EXPORTER_OTLP_METRICS_HEADERS")
                .then(|| GoogleToken::new(&metadata_host())),
        )?)
        .build()
        .map_err(|err| TelemetryError::Exporter(err.to_string()))?;
    Ok(SdkMeterProvider::builder()
        .with_periodic_exporter(exporter)
        .with_resource(resource)
        .build())
}

fn build_logger_provider(
    sig: SignalConfig,
    resource: Resource,
) -> Result<SdkLoggerProvider, TelemetryError> {
    let exporter = opentelemetry_otlp::LogExporter::builder()
        .with_http()
        .with_protocol(Protocol::HttpBinary)
        .with_http_client(ExportClient::new(
            sig.timeout,
            google_auth(&sig.endpoint, &env, "OTEL_EXPORTER_OTLP_LOGS_HEADERS")
                .then(|| GoogleToken::new(&metadata_host())),
        )?)
        .build()
        .map_err(|err| TelemetryError::Exporter(err.to_string()))?;
    Ok(SdkLoggerProvider::builder()
        .with_batch_exporter(exporter)
        .with_resource(resource)
        .build())
}

/// Whether [`start`] turned export on.
pub fn enabled() -> bool {
    ENABLED.load(Ordering::SeqCst)
}

/// Whether the OpenTelemetry layer takes a callsite: a span, but the
/// runtime's spans that live as long as the process.
fn takes(metadata: &Metadata<'_>) -> bool {
    metadata.is_span()
        && !PROCESS_SPANS
            .iter()
            .any(|(target, name)| metadata.target() == *target && metadata.name() == *name)
}

/// Whether the OTLP log bridge takes a callsite: an event at or above the
/// configured level, excluding exporter and HTTP transport targets.
fn takes_log(metadata: &Metadata<'_>, min_level: tracing::level_filters::LevelFilter) -> bool {
    metadata.is_event()
        && min_level >= *metadata.level()
        && !INTERNAL_LOG_TARGETS.iter().any(|prefix| {
            metadata.target() == *prefix
                || metadata
                    .target()
                    .strip_prefix(prefix)
                    .is_some_and(|rest| rest.starts_with("::"))
        })
}

/// A set variable's value, trimmed; `None` when it is unset or blank.
fn env(name: &str) -> Option<String> {
    std::env::var(name)
        .ok()
        .map(|value| value.trim().to_string())
        .filter(|value| !value.is_empty())
}

/// The endpoint a signal sends to: its specific variable when set, else the
/// shared endpoint.
fn signal_endpoint(env: &dyn Fn(&str) -> Option<String>, specific: &str) -> Option<String> {
    env(specific).or_else(|| env("OTEL_EXPORTER_OTLP_ENDPOINT"))
}

/// Endpoint and timeout configuration for one enabled signal.
struct SignalConfig {
    endpoint: String,
    timeout: Duration,
}

/// What [`dispatch`] reads from the environment when export is on.
struct Config {
    traces: Option<SignalConfig>,
    metrics: Option<SignalConfig>,
    logs: Option<SignalConfig>,
    sampler: Sampler,
    propagator: TextMapCompositePropagator,
}

fn read_signal(
    env: &dyn Fn(&str) -> Option<String>,
    endpoint_var: &str,
    protocol_var: &str,
    timeout_var: &str,
    checked_base: &mut bool,
    problems: &mut Vec<String>,
) -> Option<SignalConfig> {
    let (var, endpoint) = match env(endpoint_var) {
        Some(ep) => (endpoint_var, ep),
        None => (
            "OTEL_EXPORTER_OTLP_ENDPOINT",
            env("OTEL_EXPORTER_OTLP_ENDPOINT")?,
        ),
    };
    let should_check = var != "OTEL_EXPORTER_OTLP_ENDPOINT" || !*checked_base;
    if var == "OTEL_EXPORTER_OTLP_ENDPOINT" {
        *checked_base = true;
    }
    if should_check && !valid_http_url(&endpoint) {
        problems.push(format!("{var} is {endpoint:?}: it is no http or https URL"));
    }
    if let Some(value) = env(protocol_var) {
        if value != PROTOCOL {
            problems.push(format!(
                "{protocol_var} is {value:?}; the runtime exports over {PROTOCOL} alone"
            ));
        }
    }
    let timeout = [timeout_var, "OTEL_EXPORTER_OTLP_TIMEOUT"]
        .into_iter()
        .find_map(|name| env(name).and_then(|value| value.parse::<u64>().ok()))
        .map_or(EXPORT_TIMEOUT, Duration::from_millis);
    Some(SignalConfig { endpoint, timeout })
}

fn valid_http_url(endpoint: &str) -> bool {
    endpoint.parse::<http::Uri>().ok().is_some_and(|uri| {
        matches!(uri.scheme_str(), Some("http" | "https"))
            && uri.host().is_some_and(|host| !host.is_empty())
    })
}

/// Reads the variables the module lists: `None` with export off, and each
/// value the runtime does not support refused, naming its variable.
fn read_config(env: &dyn Fn(&str) -> Option<String>) -> Result<Option<Config>, TelemetryError> {
    if env("OTEL_SDK_DISABLED").is_some_and(|value| value.eq_ignore_ascii_case("true")) {
        return Ok(None);
    }
    let mut problems = Vec::new();
    let mut checked_base = false;
    let traces = read_signal(
        env,
        "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
        "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL",
        "OTEL_EXPORTER_OTLP_TRACES_TIMEOUT",
        &mut checked_base,
        &mut problems,
    );
    let metrics = read_signal(
        env,
        "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT",
        "OTEL_EXPORTER_OTLP_METRICS_PROTOCOL",
        "OTEL_EXPORTER_OTLP_METRICS_TIMEOUT",
        &mut checked_base,
        &mut problems,
    );
    let logs = read_signal(
        env,
        "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
        "OTEL_EXPORTER_OTLP_LOGS_PROTOCOL",
        "OTEL_EXPORTER_OTLP_LOGS_TIMEOUT",
        &mut checked_base,
        &mut problems,
    );
    if traces.is_none() && metrics.is_none() && logs.is_none() {
        return Ok(None);
    }
    if let Some(value) = env("OTEL_EXPORTER_OTLP_PROTOCOL") {
        if value != PROTOCOL {
            problems.push(format!(
                "OTEL_EXPORTER_OTLP_PROTOCOL is {value:?}; the runtime exports over {PROTOCOL} alone"
            ));
        }
    }
    if let Some(value) = env("OTEL_RESOURCE_ATTRIBUTES") {
        for pair in value.split(',').filter(|pair| !pair.trim().is_empty()) {
            if !pair
                .split_once('=')
                .is_some_and(|(key, _)| !key.trim().is_empty())
            {
                problems.push(format!(
                    "OTEL_RESOURCE_ATTRIBUTES holds {pair:?}, which is no key=value pair"
                ));
            }
        }
    }
    let sampler = read_sampler(env, &mut problems);
    let propagator = read_propagators(env, &mut problems);
    if !problems.is_empty() {
        return Err(TelemetryError::Config(problems));
    }
    Ok(Some(Config {
        traces,
        metrics,
        logs,
        sampler,
        propagator,
    }))
}

fn read_sampler(env: &dyn Fn(&str) -> Option<String>, problems: &mut Vec<String>) -> Sampler {
    let mut ratio = || match env("OTEL_TRACES_SAMPLER_ARG") {
        None => 1.0,
        Some(arg) => match arg.parse::<f64>() {
            Ok(r) if (0.0..=1.0).contains(&r) => r,
            _ => {
                problems.push(format!(
                    "OTEL_TRACES_SAMPLER_ARG is {arg:?}; it is a number from 0 to 1"
                ));
                1.0
            }
        },
    };
    let name = env("OTEL_TRACES_SAMPLER").unwrap_or_default();
    match name.as_str() {
        "" | "parentbased_always_on" => Sampler::ParentBased(Box::new(Sampler::AlwaysOn)),
        "always_on" => Sampler::AlwaysOn,
        "always_off" => Sampler::AlwaysOff,
        "parentbased_always_off" => Sampler::ParentBased(Box::new(Sampler::AlwaysOff)),
        "traceidratio" => Sampler::TraceIdRatioBased(ratio()),
        "parentbased_traceidratio" => {
            Sampler::ParentBased(Box::new(Sampler::TraceIdRatioBased(ratio())))
        }
        _ => {
            problems.push(format!(
                "OTEL_TRACES_SAMPLER is {name:?}; the runtime samples with always_on, always_off, traceidratio, parentbased_always_on, parentbased_always_off or parentbased_traceidratio"
            ));
            Sampler::AlwaysOff
        }
    }
}

fn read_propagators(
    env: &dyn Fn(&str) -> Option<String>,
    problems: &mut Vec<String>,
) -> TextMapCompositePropagator {
    let value = env("OTEL_PROPAGATORS").unwrap_or_else(|| "tracecontext,baggage".to_string());
    let mut names: Vec<&str> = Vec::new();
    for name in value
        .split(',')
        .map(str::trim)
        .filter(|name| !name.is_empty())
    {
        if !names.contains(&name) {
            names.push(name);
        }
    }
    let mut propagators: Vec<Box<dyn TextMapPropagator + Send + Sync>> = Vec::new();
    for name in &names {
        match *name {
            "tracecontext" => propagators.push(Box::new(TraceContextPropagator::new())),
            "baggage" => propagators.push(Box::new(BaggagePropagator::new())),
            "none" => {}
            other => problems.push(format!(
                "OTEL_PROPAGATORS names {other:?}; the runtime propagates tracecontext and baggage, or none"
            )),
        }
    }
    if names.contains(&"none") {
        propagators.clear();
    }
    TextMapCompositePropagator::new(propagators)
}

/// Whether export to `endpoint` sends the access token of the workload's
/// account (D67, amended): whether it is an `https` URL, so the token never
/// goes in the clear, whose host is `googleapis.com` or under it, and neither
/// `signal_headers_var` nor `OTEL_EXPORTER_OTLP_HEADERS` names an
/// `authorization` header.
fn google_auth(
    endpoint: &str,
    env: &dyn Fn(&str) -> Option<String>,
    signal_headers_var: &str,
) -> bool {
    let Some(host) = endpoint
        .parse::<http::Uri>()
        .ok()
        .filter(|uri| uri.scheme_str() == Some("https"))
        .and_then(|uri| uri.host().map(str::to_ascii_lowercase))
    else {
        return false;
    };
    if host != "googleapis.com" && !host.ends_with(".googleapis.com") {
        return false;
    }
    ![signal_headers_var, "OTEL_EXPORTER_OTLP_HEADERS"]
        .into_iter()
        .filter_map(env)
        .any(|headers| {
            headers.split(',').any(|pair| {
                let key = pair.split('=').next().unwrap_or_default().trim();
                key.eq_ignore_ascii_case("authorization")
            })
        })
}

/// The metadata server's path for the account's access token.
const GOOGLE_TOKEN_PATH: &str = "/computeMetadata/v1/instance/service-accounts/default/token";

/// An access token is fetched again this long before it expires.
const GOOGLE_TOKEN_MARGIN: Duration = Duration::from_secs(5 * 60);

/// The access token of the workload's account, from the metadata server,
/// held until [`GOOGLE_TOKEN_MARGIN`] before it expires.
struct GoogleToken {
    url: String,
    now: fn() -> SystemTime,
    cached: tokio::sync::Mutex<Option<(String, SystemTime)>>,
}

impl GoogleToken {
    /// A token from the metadata server at `host` (`host[:port]`).
    fn new(host: &str) -> Self {
        GoogleToken {
            url: format!("http://{host}{GOOGLE_TOKEN_PATH}"),
            now: SystemTime::now,
            cached: tokio::sync::Mutex::new(None),
        }
    }

    /// The token held, or a new one when it expires within the margin.
    async fn token(&self, client: &reqwest::Client) -> Result<String, HttpError> {
        #[derive(serde::Deserialize)]
        struct Answer {
            access_token: String,
            #[serde(default)]
            expires_in: u64,
        }
        let mut cached = self.cached.lock().await;
        let now = (self.now)();
        if let Some((token, expires)) = cached.as_ref() {
            if now + GOOGLE_TOKEN_MARGIN < *expires {
                return Ok(token.clone());
            }
        }
        let fail = |err: String| -> HttpError {
            format!("telemetry: an access token from the metadata server: {err}").into()
        };
        let response = client
            .get(&self.url)
            .header("Metadata-Flavor", "Google")
            .send()
            .await
            .map_err(|err| fail(err.to_string()))?;
        let status = response.status();
        let body = crate::http_client::DEFAULT
            .read(response)
            .await
            .map_err(|err| fail(err.to_string()))?;
        if !status.is_success() {
            return Err(fail(format!(
                "it answered {}: {}",
                status.as_u16(),
                String::from_utf8_lossy(&body).trim()
            )));
        }
        let answer: Answer = serde_json::from_slice(&body)
            .map_err(|_| fail("the answer is not an access token".to_string()))?;
        if answer.access_token.is_empty() {
            return Err(fail("the answer's access token is empty".to_string()));
        }
        *cached = Some((
            answer.access_token.clone(),
            now + Duration::from_secs(answer.expires_in),
        ));
        Ok(answer.access_token)
    }
}

/// The metadata server's `host[:port]`.
fn metadata_host() -> String {
    crate::token_source::metadata_host()
}

/// The exporter's HTTP client: `reqwest`, on a current-thread runtime of
/// its own, which the batch processor's thread blocks on for each export,
/// with the account's access token on each request for Google's OTLP
/// endpoint.
struct ExportClient {
    client: reqwest::Client,
    google: Option<GoogleToken>,
    runtime: Mutex<Option<tokio::runtime::Runtime>>,
}

impl ExportClient {
    fn new(timeout: Duration, google: Option<GoogleToken>) -> Result<Self, TelemetryError> {
        let client = crate::http_client::builder(crate::http_client::Policy {
            timeout: Some(timeout),
            ..crate::http_client::DEFAULT
        })
        .build()
        .map_err(|err| TelemetryError::Exporter(err.to_string()))?;
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .map_err(|err| TelemetryError::Exporter(err.to_string()))?;
        Ok(ExportClient {
            client,
            google,
            runtime: Mutex::new(Some(runtime)),
        })
    }

    /// Sends one export, with the access token when the endpoint is
    /// Google's.
    async fn send(&self, request: Request<Bytes>) -> Result<Response<Bytes>, HttpError> {
        let mut request = reqwest::Request::try_from(request)?;
        if let Some(google) = &self.google {
            let token = google.token(&self.client).await?;
            request.headers_mut().insert(
                reqwest::header::AUTHORIZATION,
                reqwest::header::HeaderValue::from_str(&format!("Bearer {token}"))?,
            );
        }
        let response = self.client.execute(request).await?;
        let mut out = Response::builder().status(response.status());
        if let Some(headers) = out.headers_mut() {
            *headers = response.headers().clone();
        }
        let body = crate::http_client::DEFAULT.read(response).await?;
        Ok(out.body(Bytes::from(body))?)
    }
}

impl fmt::Debug for ExportClient {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("ExportClient").finish_non_exhaustive()
    }
}

impl Drop for ExportClient {
    fn drop(&mut self) {
        let runtime = self
            .runtime
            .get_mut()
            .unwrap_or_else(PoisonError::into_inner)
            .take();
        // Dropping a runtime blocks, which a task of another runtime may not.
        if let Some(runtime) = runtime {
            runtime.shutdown_background();
        }
    }
}

#[async_trait]
impl HttpClient for ExportClient {
    async fn send_bytes(&self, request: Request<Bytes>) -> Result<Response<Bytes>, HttpError> {
        let runtime = self.runtime.lock().unwrap_or_else(PoisonError::into_inner);
        match runtime.as_ref() {
            Some(runtime) => runtime.block_on(self.send(request)),
            None => Err("the exporter is stopped".into()),
        }
    }
}

/// The layer of a server's app that makes a server span per request but
/// `/healthz` and `/readyz` (D67), the child of an incoming `traceparent`,
/// named by its method and the path template of the operation whose route
/// takes it, the most literal of them, such as `GET /api/orders/{id}`, or
/// its method alone when none does. With export off it calls through.
#[cfg(feature = "server")]
#[derive(Clone, Debug)]
pub struct ServerLayer {
    routes: Arc<[Route]>,
}

#[cfg(feature = "server")]
impl ServerLayer {
    /// The layer of a server whose APIs' operations are `apis`, each the
    /// generated `operations::ALL`.
    pub fn new(apis: &[&'static [OperationInfo]]) -> Self {
        let routes: Vec<Route> = apis
            .iter()
            .flat_map(|operations| operations.iter())
            .map(Route::of)
            .collect();
        ServerLayer {
            routes: routes.into(),
        }
    }

    fn route(&self, method: &str, path: &str) -> Option<&'static str> {
        self.routes
            .iter()
            .filter(|route| route.takes(method, path))
            .max_by_key(|route| route.literals)
            .map(|route| route.template)
    }
}

#[cfg(feature = "server")]
impl<S> Layer<S> for ServerLayer {
    type Service = ServerService<S>;

    fn layer(&self, inner: S) -> Self::Service {
        ServerService {
            inner,
            layer: self.clone(),
        }
    }
}

/// The service [`ServerLayer`] wraps around a server's app.
#[cfg(feature = "server")]
#[derive(Clone, Debug)]
pub struct ServerService<S> {
    inner: S,
    layer: ServerLayer,
}

/// The future of a request that [`ServerService`] serves.
#[cfg(feature = "server")]
pub type ResponseFuture<R, E> = Pin<Box<dyn Future<Output = Result<R, E>> + Send>>;

#[cfg(feature = "server")]
impl<S, B, R> Service<Request<B>> for ServerService<S>
where
    S: Service<Request<B>, Response = Response<R>>,
    S::Future: Send + 'static,
    S::Error: 'static,
    R: 'static,
{
    type Response = Response<R>;
    type Error = S::Error;
    type Future = ResponseFuture<Response<R>, S::Error>;

    fn poll_ready(&mut self, cx: &mut Context<'_>) -> Poll<Result<(), Self::Error>> {
        self.inner.poll_ready(cx)
    }

    fn call(&mut self, request: Request<B>) -> Self::Future {
        let path = request.uri().path();
        let traces = TRACES_ENABLED.load(Ordering::SeqCst);
        let metrics_on = METRICS_ENABLED.load(Ordering::SeqCst);
        if (!traces && !metrics_on) || HEALTH_PATHS.contains(&path) {
            return Box::pin(self.inner.call(request));
        }
        let started = std::time::Instant::now();
        let method = request.method().as_str().to_string();
        let scheme = request.uri().scheme_str().map(str::to_string);
        let route = self.layer.route(&method, path);
        let span = if traces {
            let name = route.map_or_else(|| method.clone(), |route| format!("{method} {route}"));
            let span = tracing::info_span!(
                target: TARGET,
                "request",
                otel.name = %name,
                otel.kind = "server"
            );
            let parent = global::get_text_map_propagator(|propagator| {
                propagator.extract(&HeaderExtractor(request.headers()))
            });
            let _ = span.set_parent(parent);
            span.set_attribute("http.request.method", method.clone());
            span.set_attribute("url.path", path.to_string());
            if let Some(scheme) = &scheme {
                span.set_attribute("url.scheme", scheme.clone());
            }
            if let Some(route) = route {
                span.set_attribute("http.route", route);
            }
            span
        } else {
            tracing::Span::none()
        };
        let served = self.inner.call(request).instrument(span.clone());
        Box::pin(async move {
            let result = served.await;
            let status = result
                .as_ref()
                .ok()
                .map(|response| response.status().as_u16());
            if let Some(status) = status {
                if !span.is_none() {
                    span.set_attribute("http.response.status_code", i64::from(status));
                    if status >= 500 {
                        span.set_status(Status::error(""));
                    }
                }
            }
            if metrics_on {
                record_http_duration(
                    started.elapsed().as_secs_f64(),
                    method,
                    route,
                    status,
                    scheme,
                );
            }
            result
        })
    }
}

#[cfg(feature = "server")]
fn record_http_duration(
    secs: f64,
    method: String,
    route: Option<&'static str>,
    status: Option<u16>,
    scheme: Option<String>,
) {
    let mut attrs = Vec::with_capacity(4);
    attrs.push(KeyValue::new("http.request.method", method));
    if let Some(route) = route {
        attrs.push(KeyValue::new("http.route", route));
    }
    if let Some(status) = status {
        attrs.push(KeyValue::new(
            "http.response.status_code",
            i64::from(status),
        ));
    }
    if let Some(scheme) = scheme {
        attrs.push(KeyValue::new("url.scheme", scheme));
    }
    global::meter(SCOPE)
        .f64_histogram(METRIC_HTTP_SERVER_DURATION)
        .with_unit("s")
        .with_description("Duration of inbound HTTP server requests.")
        .build()
        .record(secs, &attrs);
}

/// An operation's route, as [`ServerLayer`] matches it: the method, and
/// the path segment by segment, a `{param}` segment taking any one segment.
#[cfg(feature = "server")]
#[derive(Clone, Debug)]
struct Route {
    method: &'static str,
    template: &'static str,
    literals: usize,
}

#[cfg(feature = "server")]
impl Route {
    fn of(operation: &OperationInfo) -> Self {
        Route {
            method: operation.method,
            template: operation.path,
            literals: operation
                .path
                .split('/')
                .filter(|part| !is_param(part))
                .count(),
        }
    }

    fn takes(&self, method: &str, path: &str) -> bool {
        if !self.method.eq_ignore_ascii_case(method) {
            return false;
        }
        let mut parts = path.split('/');
        for segment in self.template.split('/') {
            match parts.next() {
                Some(part) if is_param(segment) && !part.is_empty() => {}
                Some(part) if !is_param(segment) && part == segment => {}
                _ => return false,
            }
        }
        parts.next().is_none()
    }
}

#[cfg(feature = "server")]
fn is_param(segment: &str) -> bool {
    segment.len() > 2 && segment.starts_with('{') && segment.ends_with('}')
}

/// What a `calls` edge's SDK client sends a request with in place of
/// `reqwest::Client::execute`: the generated SDKs' `Transport`.
pub type Transport = crate::in_process::Transport;

/// The transport of a `calls` edge's SDK client (D67): a client span per
/// call, the child of the span the call is made in, whose context the call
/// carries in `traceparent` and `tracestate`. With export off it is `None`,
/// and the client sends as it would without one.
pub fn transport() -> Option<Transport> {
    if !TRACES_ENABLED.load(Ordering::SeqCst) {
        return None;
    }
    Some(Arc::new(|client, request| Box::pin(send(client, request))))
}

/// The URL a client span records as `url.full`: the request's, with no
/// userinfo, query or fragment, which may carry a credential or personal
/// data.
fn span_url(url: &reqwest::Url) -> String {
    let mut url = url.clone();
    let _ = url.set_username("");
    let _ = url.set_password(None);
    url.set_query(None);
    url.set_fragment(None);
    url.to_string()
}

/// Sends `request` with `client` in a client span.
pub async fn send(
    client: reqwest::Client,
    mut request: reqwest::Request,
) -> Result<reqwest::Response, reqwest::Error> {
    let method = request.method().as_str().to_string();
    let span =
        tracing::info_span!(target: TARGET, "call", otel.name = %method, otel.kind = "client");
    span.set_attribute("http.request.method", method);
    span.set_attribute("url.full", span_url(request.url()));
    if let Some(host) = request.url().host_str() {
        span.set_attribute("server.address", host.to_string());
    }
    if let Some(port) = request.url().port_or_known_default() {
        span.set_attribute("server.port", i64::from(port));
    }
    let context = span.context();
    global::get_text_map_propagator(|propagator| {
        propagator.inject_context(&context, &mut HeaderInjector(request.headers_mut()));
    });
    let result = client.execute(request).instrument(span.clone()).await;
    match &result {
        Ok(response) => {
            let status = response.status().as_u16();
            span.set_attribute("http.response.status_code", i64::from(status));
            if status >= 500 {
                span.set_status(Status::error(""));
            }
        }
        Err(err) => span.set_status(Status::error(err.to_string())),
    }
    result
}

/// Runs a job's method, `run`, in a span named after its `@job` class,
/// `name`, whose status records the run's error (D67). With export off it
/// only awaits `run`.
pub async fn job<T, E: fmt::Display>(
    name: &str,
    run: impl Future<Output = Result<T, E>>,
) -> Result<T, E> {
    if !TRACES_ENABLED.load(Ordering::SeqCst) {
        return run.await;
    }
    let span = tracing::info_span!(target: TARGET, "job", otel.name = name, otel.kind = "internal");
    span.set_attribute(JOB_ATTRIBUTE, name.to_string());
    let result = run.instrument(span.clone()).await;
    if let Err(err) = &result {
        span.set_status(Status::error(err.to_string()));
    }
    result
}

/// Returns the W3C `traceparent` for the currently active OpenTelemetry span,
/// or `None` when trace export is off or no valid span is active.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub(crate) fn current_traceparent() -> Option<String> {
    if !TRACES_ENABLED.load(Ordering::SeqCst) {
        return None;
    }
    use opentelemetry::trace::TraceContextExt as _;
    let cx = opentelemetry::Context::current();
    if !cx.span().span_context().is_valid() {
        return None;
    }
    let mut carrier = HashMap::new();
    global::get_text_map_propagator(|propagator| {
        propagator.inject_context(&cx, &mut carrier);
    });
    carrier.remove("traceparent").filter(|tp| !tp.is_empty())
}

/// The span of a worker's handling of a message of `queue` (D67, #645),
/// `process <queue>`: [`Span::none`](tracing::Span::none) with trace export off.
/// When `traceparent` carries a valid W3C trace context, the consumer span
/// continues that trace; otherwise it starts a fresh root trace.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub(crate) fn message_span(
    queue: &str,
    id: &str,
    attempt: u32,
    traceparent: Option<&str>,
) -> tracing::Span {
    if !TRACES_ENABLED.load(Ordering::SeqCst) {
        return tracing::Span::none();
    }
    let span = tracing::info_span!(target: TARGET, "message", otel.name = %format_args!("process {queue}"), otel.kind = "consumer");
    let mut parent = opentelemetry::Context::new();
    if let Some(tp) = traceparent.filter(|s| !s.is_empty()) {
        use opentelemetry::trace::TraceContextExt as _;
        let mut carrier = HashMap::new();
        carrier.insert("traceparent".to_string(), tp.to_string());
        let extracted = global::get_text_map_propagator(|propagator| propagator.extract(&carrier));
        if extracted.span().span_context().is_valid() {
            parent = extracted;
        }
    }
    let _ = span.set_parent(parent);
    span.set_attribute("messaging.system", "superschematic");
    span.set_attribute("messaging.operation.name", "process");
    span.set_attribute("messaging.operation.type", "process");
    span.set_attribute("messaging.destination.name", queue.to_string());
    span.set_attribute("messaging.message.id", id.to_string());
    span.set_attribute("superschematic.message.attempt", i64::from(attempt));
    span
}

/// Records a message's failure on its span.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub(crate) fn message_failed(span: &tracing::Span, cause: &str) {
    if !span.is_none() {
        span.set_status(Status::error(cause.to_string()));
    }
}

/// Records a queue claim count on OpenTelemetry metrics.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub(crate) fn record_queue_claim(queue: &str, count: u64, outcome: &'static str) {
    if !METRICS_ENABLED.load(Ordering::SeqCst) {
        return;
    }
    global::meter(SCOPE)
        .u64_counter(METRIC_QUEUE_CLAIMS)
        .with_unit("{message}")
        .with_description("Number of queue messages claimed by workers.")
        .build()
        .add(
            count,
            &[
                KeyValue::new("messaging.destination.name", queue.to_string()),
                KeyValue::new("outcome", outcome),
            ],
        );
}

/// Records a queue message terminal or retry outcome on OpenTelemetry metrics.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub(crate) fn record_queue_outcome(queue: &str, outcome: &'static str) {
    if !METRICS_ENABLED.load(Ordering::SeqCst) {
        return;
    }
    global::meter(SCOPE)
        .u64_counter(METRIC_QUEUE_OUTCOMES)
        .with_unit("{message}")
        .with_description("Number of queue messages reaching a terminal or retry outcome.")
        .build()
        .add(
            1,
            &[
                KeyValue::new("messaging.destination.name", queue.to_string()),
                KeyValue::new("outcome", outcome),
            ],
        );
}

/// Records a queue message handler execution duration on OpenTelemetry metrics.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub(crate) fn record_queue_process_duration(queue: &str, secs: f64, outcome: &'static str) {
    if !METRICS_ENABLED.load(Ordering::SeqCst) {
        return;
    }
    global::meter(SCOPE)
        .f64_histogram(METRIC_QUEUE_PROCESS_DURATION)
        .with_unit("s")
        .with_description("Duration of queue message handler executions.")
        .build()
        .record(
            secs,
            &[
                KeyValue::new("messaging.destination.name", queue.to_string()),
                KeyValue::new("outcome", outcome),
            ],
        );
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::AtomicU32;

    /// A client span's `url.full` holds no userinfo, query or fragment.
    #[test]
    fn a_client_span_records_no_userinfo_or_query() {
        let url = reqwest::Url::parse(
            "https://ada:secret@pricing.example:8443/api/prices/tea?coupon=x#top",
        )
        .unwrap();
        assert_eq!(
            span_url(&url),
            "https://pricing.example:8443/api/prices/tea"
        );
    }

    /// Export sends the account's access token to an `https` endpoint under
    /// `googleapis.com` alone, never over `http`, and not when a headers variable names an
    /// `authorization` header of its own (D67, amended).
    #[test]
    fn google_auth_goes_to_google_alone() {
        let none = |_: &str| None;
        for (endpoint, want) in [
            ("https://telemetry.googleapis.com", true),
            ("https://telemetry.googleapis.com:443/v1/traces", true),
            ("https://TELEMETRY.GOOGLEAPIS.COM", true),
            ("https://telemetry.us-central1.rep.googleapis.com/", true),
            ("https://googleapis.com", true),
            ("http://collector.internal:4318", false),
            ("https://notgoogleapis.com", false),
            ("https://googleapis.com.example.com", false),
            ("http://telemetry.googleapis.com", false),
            ("http://telemetry.googleapis.com:443/v1/traces", false),
        ] {
            assert_eq!(
                google_auth(endpoint, &none, "OTEL_EXPORTER_OTLP_TRACES_HEADERS"),
                want,
                "{endpoint}"
            );
        }
        for (signal_var, name, value) in [
            (
                "OTEL_EXPORTER_OTLP_TRACES_HEADERS",
                "OTEL_EXPORTER_OTLP_HEADERS",
                "Authorization=Bearer%20abc",
            ),
            (
                "OTEL_EXPORTER_OTLP_TRACES_HEADERS",
                "OTEL_EXPORTER_OTLP_TRACES_HEADERS",
                "x-a=1, authorization = Basic%20x",
            ),
            (
                "OTEL_EXPORTER_OTLP_METRICS_HEADERS",
                "OTEL_EXPORTER_OTLP_METRICS_HEADERS",
                "Authorization=Bearer%20metrics",
            ),
            (
                "OTEL_EXPORTER_OTLP_LOGS_HEADERS",
                "OTEL_EXPORTER_OTLP_LOGS_HEADERS",
                "Authorization=Bearer%20logs",
            ),
        ] {
            let env = |n: &str| (n == name).then(|| value.to_string());
            assert!(
                !google_auth("https://telemetry.googleapis.com", &env, signal_var),
                "{name}={value}"
            );
        }
        let project = |n: &str| {
            (n == "OTEL_EXPORTER_OTLP_HEADERS").then(|| "x-goog-user-project=p".to_string())
        };
        assert!(google_auth(
            "https://telemetry.googleapis.com",
            &project,
            "OTEL_EXPORTER_OTLP_TRACES_HEADERS"
        ));
    }

    static FETCHED: AtomicU32 = AtomicU32::new(0);
    static FAILING: AtomicBool = AtomicBool::new(false);
    static NOW: Mutex<Option<SystemTime>> = Mutex::new(None);

    fn now() -> SystemTime {
        NOW.lock()
            .unwrap_or_else(PoisonError::into_inner)
            .expect("the test's clock")
    }

    fn advance(by: Duration) {
        let mut now = NOW.lock().unwrap_or_else(PoisonError::into_inner);
        *now = now.map(|t| t + by);
    }

    /// Each export goes with the metadata server's access token, asked
    /// for with `Metadata-Flavor: Google`, held until five minutes before
    /// it expires and then fetched again; a metadata server that fails
    /// fails the export, which sends nothing.
    #[cfg(feature = "server")]
    #[tokio::test]
    async fn each_export_carries_the_access_token() {
        use axum::http::HeaderMap;
        *NOW.lock().unwrap_or_else(PoisonError::into_inner) =
            Some(SystemTime::UNIX_EPOCH + Duration::from_secs(1_792_497_600));
        let metadata = axum::Router::new().route(
            GOOGLE_TOKEN_PATH,
            axum::routing::get(|headers: HeaderMap| async move {
                if headers.get("metadata-flavor").and_then(|v| v.to_str().ok()) != Some("Google") {
                    return (axum::http::StatusCode::FORBIDDEN, String::new());
                }
                if FAILING.load(Ordering::SeqCst) {
                    return (
                        axum::http::StatusCode::INTERNAL_SERVER_ERROR,
                        "no account".to_string(),
                    );
                }
                let n = FETCHED.fetch_add(1, Ordering::SeqCst) + 1;
                (
                    axum::http::StatusCode::OK,
                    format!(
                        r#"{{"access_token":"token-{n}","expires_in":3599,"token_type":"Bearer"}}"#
                    ),
                )
            }),
        );
        let seen: Arc<Mutex<Vec<String>>> = Arc::default();
        let collector = axum::Router::new().route(
            "/v1/traces",
            axum::routing::post({
                let seen = seen.clone();
                move |headers: HeaderMap| async move {
                    let auth = headers
                        .get("authorization")
                        .and_then(|v| v.to_str().ok())
                        .unwrap_or_default()
                        .to_string();
                    seen.lock()
                        .unwrap_or_else(PoisonError::into_inner)
                        .push(auth);
                }
            }),
        );
        let serve = |router: axum::Router| async move {
            let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
                .await
                .expect("bind");
            let addr = listener.local_addr().expect("address");
            tokio::spawn(async move { axum::serve(listener, router).await });
            addr
        };
        let metadata = serve(metadata).await;
        let collector = serve(collector).await;
        let mut google = GoogleToken::new(&metadata.to_string());
        google.now = now;
        let client = ExportClient::new(EXPORT_TIMEOUT, Some(google)).expect("client");
        let export = || {
            let request = Request::post(format!("http://{collector}/v1/traces"))
                .header("content-type", "application/x-protobuf")
                .body(Bytes::from_static(b"spans"))
                .expect("request");
            client.send(request)
        };
        export().await.expect("first export");
        export().await.expect("second export");
        advance(Duration::from_secs(54 * 60));
        export().await.expect("an export before the margin");
        advance(Duration::from_secs(60));
        export().await.expect("an export within the margin");
        assert_eq!(
            *seen.lock().unwrap_or_else(PoisonError::into_inner),
            [
                "Bearer token-1",
                "Bearer token-1",
                "Bearer token-1",
                "Bearer token-2"
            ]
        );
        FAILING.store(true, Ordering::SeqCst);
        advance(Duration::from_secs(60 * 60));
        let err = export().await.expect_err("an export with no token");
        assert!(err.to_string().contains("it answered 500"), "{err}");
        assert_eq!(seen.lock().unwrap_or_else(PoisonError::into_inner).len(), 4);
        drop(client);
    }
}
