//! Vendor-neutral OpenTelemetry (OTLP/HTTP JSON) tracing and metrics exporter
//! for `superschematic-tasks-runner`.
//!
//! Configured strictly via standard OpenTelemetry environment variables and
//! disabled by default with zero network traffic when
//! `OTEL_EXPORTER_OTLP_ENDPOINT` is unset.

use std::collections::hash_map::RandomState;
use std::collections::BTreeMap;
use std::hash::{BuildHasher, Hasher};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use serde_json::{json, Map, Value};
use sha2::{Digest, Sha256};
use tokio::sync::{mpsc, oneshot};
use tokio::time::MissedTickBehavior;

use crate::config::{ExecutorMode, RunnerConfig};
use crate::forge::{CheckClaim, CheckResult};
use crate::store::hex_encode;
use crate::test_reports::{TestReportEvaluation, TestReportSummary};

const DEFAULT_SERVICE_NAME: &str = "superschematic-tasks-runner";
const SCOPE_NAME: &str = "superschematic-tasks-runner";
const SCOPE_VERSION: &str = env!("CARGO_PKG_VERSION");

const EVENT_QUEUE_CAPACITY: usize = 1024;
const SPAN_BATCH_SIZE: usize = 64;
const EXPORT_FLUSH_INTERVAL: Duration = Duration::from_secs(5);
const EXPORT_CONNECT_TIMEOUT: Duration = Duration::from_secs(5);
const EXPORT_REQUEST_TIMEOUT: Duration = Duration::from_secs(10);
const FLUSH_AWAIT_TIMEOUT: Duration = Duration::from_secs(5);

/// Standard histogram bucket boundaries (seconds) for CI check, plan, and phase durations.
const DURATION_BUCKETS_SECS: &[f64] = &[
    0.05, 0.1, 0.25, 0.5, 1.0, 2.5, 5.0, 10.0, 30.0, 60.0, 120.0, 300.0, 600.0, 1800.0,
];

/// Standard histogram bucket boundaries (milliseconds) for reported test suite durations.
const DURATION_BUCKETS_MS: &[f64] = &[
    1.0, 5.0, 10.0, 25.0, 50.0, 100.0, 250.0, 500.0, 1_000.0, 2_500.0, 5_000.0, 10_000.0, 30_000.0,
    60_000.0, 300_000.0,
];

/// Metric aggregation temporality preference for OTLP export.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub enum MetricTemporality {
    #[default]
    Delta,
    Cumulative,
}

impl MetricTemporality {
    fn as_otlp_code(self) -> u64 {
        match self {
            Self::Delta => 1,
            Self::Cumulative => 2,
        }
    }
}

/// Configuration for optional OTLP/HTTP JSON export and trace context injection.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TelemetryConfig {
    pub endpoint: Option<String>,
    pub headers: Vec<(String, String)>,
    pub service_name: String,
    pub resource_attributes: Vec<(String, String)>,
    pub temporality: MetricTemporality,
    pub task_otel_endpoint: Option<String>,
}

impl Default for TelemetryConfig {
    fn default() -> Self {
        Self {
            endpoint: None,
            headers: Vec::new(),
            service_name: String::from(DEFAULT_SERVICE_NAME),
            resource_attributes: Vec::new(),
            temporality: MetricTemporality::Delta,
            task_otel_endpoint: None,
        }
    }
}

impl TelemetryConfig {
    /// Reads standard OTel configuration from the current process environment.
    pub fn from_env() -> Self {
        Self::from_env_lookup(|k| std::env::var(k).ok())
    }

    /// Reads standard OTel configuration from a custom key lookup function (useful in tests).
    pub fn from_env_lookup<F>(lookup: F) -> Self
    where
        F: Fn(&str) -> Option<String>,
    {
        let endpoint = lookup("OTEL_EXPORTER_OTLP_ENDPOINT")
            .map(|s| s.trim().to_string())
            .filter(|s| !s.is_empty());
        let headers = lookup("OTEL_EXPORTER_OTLP_HEADERS")
            .map(|s| parse_otel_kv_list(&s))
            .unwrap_or_default();
        let service_name = lookup("OTEL_SERVICE_NAME")
            .map(|s| s.trim().to_string())
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| String::from(DEFAULT_SERVICE_NAME));
        let resource_attributes = lookup("OTEL_RESOURCE_ATTRIBUTES")
            .map(|s| parse_otel_kv_list(&s))
            .unwrap_or_default();
        let temporality = match lookup("OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE")
            .map(|s| s.trim().to_ascii_lowercase())
            .as_deref()
        {
            Some("cumulative") => MetricTemporality::Cumulative,
            _ => MetricTemporality::Delta,
        };
        let task_otel_endpoint = lookup("TASKS_RUNNER_TASK_OTEL_ENDPOINT")
            .map(|s| s.trim().to_string())
            .filter(|s| !s.is_empty());

        Self {
            endpoint,
            headers,
            service_name,
            resource_attributes,
            temporality,
            task_otel_endpoint,
        }
    }

    /// Returns the resolved OTLP/HTTP traces endpoint (`.../v1/traces`), or `None` when disabled.
    pub fn traces_url(&self) -> Option<String> {
        let base = self.endpoint.as_deref()?.trim_end_matches('/');
        if base.ends_with("/v1/traces") {
            Some(base.to_string())
        } else {
            Some(format!("{base}/v1/traces"))
        }
    }

    /// Returns the resolved OTLP/HTTP metrics endpoint (`.../v1/metrics`), or `None` when disabled.
    pub fn metrics_url(&self) -> Option<String> {
        let base = self.endpoint.as_deref()?.trim_end_matches('/');
        if base.ends_with("/v1/metrics") {
            Some(base.to_string())
        } else {
            Some(format!("{base}/v1/metrics"))
        }
    }
}

/// Parsed W3C Trace Context (`traceparent`).
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct TraceContext {
    pub trace_id: String,
    pub span_id: String,
    pub trace_flags: u8,
}

impl TraceContext {
    /// Formats this context as a W3C `traceparent` header value (`00-<trace_id>-<span_id>-<flags>`).
    pub fn format_traceparent(&self) -> String {
        format!(
            "00-{}-{}-{:02x}",
            self.trace_id, self.span_id, self.trace_flags
        )
    }

    /// Creates a child context sharing the same `trace_id` with a fresh `span_id`.
    pub fn child(&self) -> Self {
        Self {
            trace_id: self.trace_id.clone(),
            span_id: generate_span_id(),
            trace_flags: self.trace_flags,
        }
    }

    /// Creates a fresh root trace context with sampled flag (`01`).
    pub fn new_root() -> Self {
        Self {
            trace_id: generate_trace_id(),
            span_id: generate_span_id(),
            trace_flags: 0x01,
        }
    }
}

/// Parses a W3C `traceparent` string (`<version>-<32hex>-<16hex>-<2hex>`).
/// Returns `None` if malformed, version is `ff`, or trace/span ID is all zeros.
pub fn parse_traceparent(raw: &str) -> Option<TraceContext> {
    let trimmed = raw.trim();
    let mut parts = trimmed.split('-');
    let version = parts.next()?;
    let trace_id = parts.next()?;
    let span_id = parts.next()?;
    let flags = parts.next()?;
    if parts.next().is_some() {
        return None;
    }
    if version.len() != 2
        || !is_lower_hex(version)
        || version == "ff"
        || trace_id.len() != 32
        || !is_lower_hex(trace_id)
        || trace_id.bytes().all(|b| b == b'0')
        || span_id.len() != 16
        || !is_lower_hex(span_id)
        || span_id.bytes().all(|b| b == b'0')
        || flags.len() != 2
        || !is_lower_hex(flags)
    {
        return None;
    }
    let trace_flags = u8::from_str_radix(flags, 16).ok()?;
    Some(TraceContext {
        trace_id: trace_id.to_string(),
        span_id: span_id.to_string(),
        trace_flags,
    })
}

/// Parses a comma-separated OTel key-value list (`k=v,k2=v2`) with percent-decoding.
pub fn parse_otel_kv_list(raw: &str) -> Vec<(String, String)> {
    let mut out = Vec::new();
    for entry in raw.split(',') {
        let trimmed = entry.trim();
        if trimmed.is_empty() {
            continue;
        }
        let Some((k, v)) = trimmed.split_once('=') else {
            continue;
        };
        let key = percent_decode(k.trim());
        let val = percent_decode(v.trim());
        if !key.is_empty() {
            out.push((key, val));
        }
    }
    out
}

fn percent_decode(input: &str) -> String {
    let bytes = input.as_bytes();
    let mut out = Vec::with_capacity(bytes.len());
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'%' && i + 2 < bytes.len() {
            if let (Some(hi), Some(lo)) = (hex_val(bytes[i + 1]), hex_val(bytes[i + 2])) {
                out.push((hi << 4) | lo);
                i += 3;
                continue;
            }
        }
        out.push(bytes[i]);
        i += 1;
    }
    String::from_utf8_lossy(&out).into_owned()
}

fn hex_val(b: u8) -> Option<u8> {
    match b {
        b'0'..=b'9' => Some(b - b'0'),
        b'a'..=b'f' => Some(b - b'a' + 10),
        b'A'..=b'F' => Some(b - b'A' + 10),
        _ => None,
    }
}

fn is_lower_hex(s: &str) -> bool {
    s.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
}

fn random_entropy_hash() -> [u8; 32] {
    static SEQ: AtomicU64 = AtomicU64::new(1);
    let seq = SEQ.fetch_add(1, Ordering::Relaxed);
    let nanos = unix_time_nanos();
    let pid = std::process::id();
    let mut h1 = RandomState::new().build_hasher();
    h1.write_u64(seq);
    let r1 = h1.finish();
    let mut h2 = RandomState::new().build_hasher();
    h2.write_u128(nanos);
    let r2 = h2.finish();

    let mut sha = Sha256::new();
    sha.update(seq.to_le_bytes());
    sha.update(nanos.to_le_bytes());
    sha.update(pid.to_le_bytes());
    sha.update(r1.to_le_bytes());
    sha.update(r2.to_le_bytes());
    sha.finalize().into()
}

fn generate_trace_id() -> String {
    let mut bytes = [0u8; 16];
    let hash = random_entropy_hash();
    bytes.copy_from_slice(&hash[..16]);
    if bytes.iter().all(|&b| b == 0) {
        bytes[15] = 1;
    }
    hex_encode(&bytes)
}

fn generate_span_id() -> String {
    let mut bytes = [0u8; 8];
    let hash = random_entropy_hash();
    bytes.copy_from_slice(&hash[16..24]);
    if bytes.iter().all(|&b| b == 0) {
        bytes[7] = 1;
    }
    hex_encode(&bytes)
}

fn unix_time_nanos() -> u128 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_nanos()
}

/// Typed attribute value serialized into OTLP `AnyValue` JSON.
#[derive(Debug, Clone)]
pub enum AttrValue {
    String(String),
    Int(i64),
    Bool(bool),
}

impl AttrValue {
    fn to_otlp_json(&self) -> Value {
        match self {
            Self::String(s) => json!({ "stringValue": s }),
            Self::Int(n) => json!({ "intValue": n.to_string() }),
            Self::Bool(b) => json!({ "boolValue": b }),
        }
    }
}

#[derive(Debug, Clone)]
struct FinishedSpan {
    trace_id: String,
    span_id: String,
    parent_span_id: Option<String>,
    name: String,
    start_unix_nanos: u128,
    end_unix_nanos: u128,
    attributes: Vec<(String, AttrValue)>,
    error_message: Option<String>,
}

impl FinishedSpan {
    fn to_otlp_json(&self) -> Value {
        let attrs: Vec<Value> = self
            .attributes
            .iter()
            .map(|(k, v)| json!({ "key": k, "value": v.to_otlp_json() }))
            .collect();
        let status = match &self.error_message {
            Some(msg) => json!({ "code": 2, "message": msg }),
            None => json!({ "code": 1 }),
        };
        let mut obj = Map::new();
        obj.insert("traceId".into(), json!(self.trace_id));
        obj.insert("spanId".into(), json!(self.span_id));
        if let Some(ref parent) = self.parent_span_id {
            obj.insert("parentSpanId".into(), json!(parent));
        }
        obj.insert("name".into(), json!(self.name));
        // SPAN_KIND_INTERNAL = 1
        obj.insert("kind".into(), json!(1));
        obj.insert(
            "startTimeUnixNano".into(),
            json!(self.start_unix_nanos.to_string()),
        );
        obj.insert(
            "endTimeUnixNano".into(),
            json!(self.end_unix_nanos.to_string()),
        );
        obj.insert("attributes".into(), Value::Array(attrs));
        obj.insert("status".into(), status);
        Value::Object(obj)
    }
}

#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord)]
struct MetricKey {
    name: &'static str,
    attrs: Vec<(&'static str, String)>,
}

#[derive(Debug)]
enum TelemetryEvent {
    Span(FinishedSpan),
    Histogram {
        name: &'static str,
        unit: &'static str,
        value: f64,
        bounds: &'static [f64],
        attrs: Vec<(&'static str, String)>,
    },
    Counter {
        name: &'static str,
        unit: &'static str,
        delta: u64,
        attrs: Vec<(&'static str, String)>,
    },
    Flush(oneshot::Sender<()>),
    Shutdown(oneshot::Sender<()>),
}

struct TelemetryInner {
    tx: mpsc::Sender<TelemetryEvent>,
    task_otel_endpoint: Option<String>,
}

/// Cloneable handle to optional background OTLP/HTTP telemetry.
///
/// Cheap to clone; becomes a zero-overhead no-op when `OTEL_EXPORTER_OTLP_ENDPOINT`
/// is not configured.
#[derive(Clone)]
pub struct Telemetry {
    inner: Option<Arc<TelemetryInner>>,
    task_otel_endpoint: Option<String>,
}

impl Default for Telemetry {
    fn default() -> Self {
        Self::disabled()
    }
}

impl Telemetry {
    /// Returns a disabled telemetry handle that performs no network I/O.
    pub fn disabled() -> Self {
        Self {
            inner: None,
            task_otel_endpoint: None,
        }
    }

    /// Initializes telemetry from standard OpenTelemetry environment variables.
    /// Must be called inside a Tokio runtime if `OTEL_EXPORTER_OTLP_ENDPOINT` is set;
    /// falls back cleanly to disabled if no runtime is active or endpoint is unset.
    pub fn from_env() -> Self {
        Self::new(TelemetryConfig::from_env())
    }

    /// Initializes telemetry from an explicit [`TelemetryConfig`].
    pub fn new(config: TelemetryConfig) -> Self {
        let task_otel_endpoint = config.task_otel_endpoint.clone();
        let (Some(traces_url), Some(metrics_url)) = (config.traces_url(), config.metrics_url())
        else {
            return Self {
                inner: None,
                task_otel_endpoint,
            };
        };

        let Ok(handle) = tokio::runtime::Handle::try_current() else {
            return Self {
                inner: None,
                task_otel_endpoint,
            };
        };

        let client = match reqwest::Client::builder()
            .connect_timeout(EXPORT_CONNECT_TIMEOUT)
            .timeout(EXPORT_REQUEST_TIMEOUT)
            .build()
        {
            Ok(c) => c,
            Err(err) => {
                eprintln!("warning: disabling OTLP telemetry (failed to build HTTP client): {err}");
                return Self {
                    inner: None,
                    task_otel_endpoint,
                };
            }
        };

        let (tx, rx) = mpsc::channel(EVENT_QUEUE_CAPACITY);
        let worker = ExportWorker::new(config, traces_url, metrics_url, client);
        handle.spawn(worker.run(rx));

        Self {
            inner: Some(Arc::new(TelemetryInner {
                tx,
                task_otel_endpoint: task_otel_endpoint.clone(),
            })),
            task_otel_endpoint,
        }
    }

    /// Reports whether OTLP export is enabled.
    pub fn is_enabled(&self) -> bool {
        self.inner.is_some()
    }

    /// Returns the optional `TASKS_RUNNER_TASK_OTEL_ENDPOINT` to inject into task executions.
    pub fn task_otel_endpoint(&self) -> Option<&str> {
        self.inner
            .as_ref()
            .and_then(|i| i.task_otel_endpoint.as_deref())
            .or(self.task_otel_endpoint.as_deref())
    }

    /// Starts a span parented to `parent` (or a fresh root trace when `None`).
    ///
    /// When telemetry is disabled, no span is buffered or exported; if `parent`
    /// is provided, its trace context is still preserved for downstream header
    /// propagation.
    pub fn start_span(
        &self,
        name: impl Into<String>,
        parent: Option<&TraceContext>,
    ) -> SpanRecorder {
        let Some(ref inner) = self.inner else {
            return SpanRecorder {
                tx: None,
                ctx: parent.cloned(),
                parent_span_id: None,
                name: String::new(),
                start_unix_nanos: 0,
                started: Instant::now(),
                attributes: Vec::new(),
                error_message: None,
                finished: true,
            };
        };

        let (ctx, parent_span_id) = match parent {
            Some(p) => (p.child(), Some(p.span_id.clone())),
            None => (TraceContext::new_root(), None),
        };
        SpanRecorder {
            tx: Some(inner.tx.clone()),
            ctx: Some(ctx),
            parent_span_id,
            name: name.into(),
            start_unix_nanos: unix_time_nanos(),
            started: Instant::now(),
            attributes: Vec::new(),
            error_message: None,
            finished: false,
        }
    }

    /// Records `ci.check.duration` (histogram, unit `s`) and increments `ci.checks.total`.
    pub fn record_check_metrics(
        &self,
        duration_secs: f64,
        tier: &str,
        pool: &str,
        executor: &str,
        outcome: &str,
        reused: bool,
    ) {
        let Some(ref inner) = self.inner else {
            return;
        };
        let tier_val = normalize_label(tier);
        let pool_val = normalize_label(pool);
        let outcome_val = normalize_label(outcome);
        let reused_val = bool_label(reused);
        let duration_attrs = vec![
            ("ci.task.tier", tier_val.clone()),
            ("ci.runner.pool", pool_val.clone()),
            ("ci.executor", normalize_label(executor)),
            ("ci.check.outcome", outcome_val.clone()),
            ("ci.check.reused", reused_val.clone()),
        ];
        let total_attrs = vec![
            ("ci.task.tier", tier_val),
            ("ci.runner.pool", pool_val),
            ("ci.check.outcome", outcome_val),
            ("ci.check.reused", reused_val),
        ];
        let _ = inner.tx.try_send(TelemetryEvent::Histogram {
            name: "ci.check.duration",
            unit: "s",
            value: duration_secs.max(0.0),
            bounds: DURATION_BUCKETS_SECS,
            attrs: duration_attrs,
        });
        let _ = inner.tx.try_send(TelemetryEvent::Counter {
            name: "ci.checks.total",
            unit: "1",
            delta: 1,
            attrs: total_attrs,
        });
    }

    /// Records `ci.plan.duration` (histogram, unit `s`).
    pub fn record_plan_duration(&self, duration_secs: f64, pool: &str, outcome: &str) {
        let Some(ref inner) = self.inner else {
            return;
        };
        let _ = inner.tx.try_send(TelemetryEvent::Histogram {
            name: "ci.plan.duration",
            unit: "s",
            value: duration_secs.max(0.0),
            bounds: DURATION_BUCKETS_SECS,
            attrs: vec![
                ("ci.runner.pool", normalize_label(pool)),
                ("ci.check.outcome", normalize_label(outcome)),
            ],
        });
    }

    /// Start a named check phase. Its span and metric use the same clock
    /// and result on the host and in a sandbox.
    pub(crate) fn phase<'a>(
        &'a self,
        name: &'static str,
        parent: Option<&TraceContext>,
        pool: &'a str,
    ) -> Phase<'a> {
        Phase {
            telemetry: self,
            span: self.start_span(format!("ci.{name}"), parent),
            name,
            pool,
            hit: false,
            bytes: 0,
        }
    }

    /// Records `ci.phase.duration` (histogram, unit `s`).
    pub fn record_phase_duration(
        &self,
        duration_secs: f64,
        phase: &'static str,
        pool: &str,
        cache_hit: bool,
    ) {
        let Some(ref inner) = self.inner else {
            return;
        };
        let _ = inner.tx.try_send(TelemetryEvent::Histogram {
            name: "ci.phase.duration",
            unit: "s",
            value: duration_secs.max(0.0),
            bounds: DURATION_BUCKETS_SECS,
            attrs: vec![
                ("ci.phase", phase.to_string()),
                ("ci.runner.pool", normalize_label(pool)),
                ("ci.cache.hit", bool_label(cache_hit)),
            ],
        });
    }

    /// Increments `ci.transfer.bytes` (counter, unit `By`).
    pub fn record_transfer_bytes(&self, bytes: u64, kind: &'static str, cache_hit: bool) {
        let Some(ref inner) = self.inner else {
            return;
        };
        let _ = inner.tx.try_send(TelemetryEvent::Counter {
            name: "ci.transfer.bytes",
            unit: "By",
            delta: bytes,
            attrs: vec![
                ("ci.transfer.kind", kind.to_string()),
                ("ci.cache.hit", bool_label(cache_hit)),
            ],
        });
    }

    /// Records `superschematic.ci.test.cases` (counter, unit `{test}`) and
    /// `superschematic.ci.test.duration` (histogram, unit `ms`) with
    /// low-cardinality labels (`outcome`, `format`).
    pub fn record_test_report_metrics(&self, summary: &TestReportSummary, format: &str) {
        let Some(ref inner) = self.inner else {
            return;
        };
        let fmt = normalize_label(format);
        for (outcome, count) in [
            ("passed", summary.passed),
            ("failed", summary.failed),
            ("error", summary.errors),
            ("skipped", summary.skipped),
        ] {
            if count == 0 {
                continue;
            }
            let _ = inner.tx.try_send(TelemetryEvent::Counter {
                name: "superschematic.ci.test.cases",
                unit: "{test}",
                delta: count,
                attrs: vec![("outcome", outcome.to_string()), ("format", fmt.clone())],
            });
        }
        if summary.files_parsed > 0 {
            let _ = inner.tx.try_send(TelemetryEvent::Histogram {
                name: "superschematic.ci.test.duration",
                unit: "ms",
                value: summary.duration_ms as f64,
                bounds: DURATION_BUCKETS_MS,
                attrs: vec![("format", fmt)],
            });
        }
    }

    /// Triggers an immediate best-effort flush of queued spans and metrics.
    pub async fn flush(&self) {
        let Some(ref inner) = self.inner else {
            return;
        };
        let (done_tx, done_rx) = oneshot::channel();
        if inner.tx.send(TelemetryEvent::Flush(done_tx)).await.is_ok() {
            let _ = tokio::time::timeout(FLUSH_AWAIT_TIMEOUT, done_rx).await;
        }
    }

    /// Flushes queued telemetry and terminates the background export worker.
    pub async fn shutdown(&self) {
        let Some(ref inner) = self.inner else {
            return;
        };
        let (done_tx, done_rx) = oneshot::channel();
        if inner
            .tx
            .send(TelemetryEvent::Shutdown(done_tx))
            .await
            .is_ok()
        {
            let _ = tokio::time::timeout(FLUSH_AWAIT_TIMEOUT, done_rx).await;
        }
    }
}

pub(crate) struct Phase<'a> {
    telemetry: &'a Telemetry,
    pub(crate) span: SpanRecorder,
    name: &'static str,
    pool: &'a str,
    hit: bool,
    bytes: u64,
}

impl Phase<'_> {
    pub(crate) fn cache_hit(&mut self, hit: bool) {
        self.hit = hit;
        self.span.set_bool("ci.cache.hit", hit);
    }

    pub(crate) fn transfer(&mut self, bytes: u64) {
        self.bytes = bytes;
        self.span.set_int(
            "ci.transfer.bytes",
            i64::try_from(bytes).unwrap_or(i64::MAX),
        );
    }

    pub(crate) fn artifacts(&mut self, count: usize, bytes: u64) {
        self.span.set_int(
            "ci.artifact.count",
            i64::try_from(count).unwrap_or(i64::MAX),
        );
        self.transfer(bytes);
    }

    pub(crate) fn finish<T>(
        mut self,
        result: Result<T, crate::error::Error>,
    ) -> Result<T, crate::error::Error> {
        if let Err(err) = &result {
            self.span.set_error(err.to_string());
        } else if self.bytes > 0 {
            self.telemetry
                .record_transfer_bytes(self.bytes, self.name, self.hit);
        }
        self.telemetry.record_phase_duration(
            self.span.elapsed_secs(),
            self.name,
            self.pool,
            self.hit,
        );
        self.span.end();
        result
    }
}

/// Active span guard that exports the span on [`Self::end`] or [`Drop`].
pub struct SpanRecorder {
    tx: Option<mpsc::Sender<TelemetryEvent>>,
    ctx: Option<TraceContext>,
    parent_span_id: Option<String>,
    name: String,
    start_unix_nanos: u128,
    started: Instant,
    attributes: Vec<(String, AttrValue)>,
    error_message: Option<String>,
    finished: bool,
}

impl SpanRecorder {
    /// Returns this span's W3C trace context, if active.
    pub fn context(&self) -> Option<&TraceContext> {
        self.ctx.as_ref()
    }

    /// Returns this span's W3C `traceparent` string, if active.
    pub fn traceparent(&self) -> Option<String> {
        self.ctx.as_ref().map(TraceContext::format_traceparent)
    }

    /// Returns elapsed duration since span start in seconds.
    pub fn elapsed_secs(&self) -> f64 {
        self.started.elapsed().as_secs_f64()
    }

    /// Sets or updates a string attribute on this span.
    pub fn set_str(&mut self, key: impl Into<String>, value: impl Into<String>) {
        if self.tx.is_some() {
            self.set_attr(key.into(), AttrValue::String(value.into()));
        }
    }

    /// Sets or updates an integer attribute on this span.
    pub fn set_int(&mut self, key: impl Into<String>, value: i64) {
        if self.tx.is_some() {
            self.set_attr(key.into(), AttrValue::Int(value));
        }
    }

    /// Sets or updates a boolean attribute on this span.
    pub fn set_bool(&mut self, key: impl Into<String>, value: bool) {
        if self.tx.is_some() {
            self.set_attr(key.into(), AttrValue::Bool(value));
        }
    }

    /// Marks the span as errored with a diagnostic message.
    pub fn set_error(&mut self, message: impl Into<String>) {
        if self.tx.is_some() {
            self.error_message = Some(message.into());
        }
    }

    fn set_attr(&mut self, key: String, value: AttrValue) {
        if let Some(existing) = self.attributes.iter_mut().find(|(k, _)| *k == key) {
            existing.1 = value;
        } else {
            self.attributes.push((key, value));
        }
    }

    /// Finishes and enqueues the span for background export.
    pub fn end(mut self) {
        self.finish_inner();
    }

    fn finish_inner(&mut self) {
        if self.finished {
            return;
        }
        self.finished = true;
        let (Some(ref tx), Some(ref ctx)) = (&self.tx, &self.ctx) else {
            return;
        };
        let end_unix_nanos = unix_time_nanos().max(self.start_unix_nanos);
        let span = FinishedSpan {
            trace_id: ctx.trace_id.clone(),
            span_id: ctx.span_id.clone(),
            parent_span_id: self.parent_span_id.clone(),
            name: std::mem::take(&mut self.name),
            start_unix_nanos: self.start_unix_nanos,
            end_unix_nanos,
            attributes: std::mem::take(&mut self.attributes),
            error_message: self.error_message.take(),
        };
        let _ = tx.try_send(TelemetryEvent::Span(span));
    }
}

impl Drop for SpanRecorder {
    fn drop(&mut self) {
        self.finish_inner();
    }
}

#[derive(Debug, Clone)]
struct HistogramAccum {
    unit: &'static str,
    bounds: &'static [f64],
    start_unix_nanos: u128,
    count: u64,
    sum: f64,
    min: f64,
    max: f64,
    bucket_counts: Vec<u64>,
}

impl HistogramAccum {
    fn new(unit: &'static str, bounds: &'static [f64], start_unix_nanos: u128) -> Self {
        Self {
            unit,
            bounds,
            start_unix_nanos,
            count: 0,
            sum: 0.0,
            min: f64::INFINITY,
            max: f64::NEG_INFINITY,
            bucket_counts: vec![0; bounds.len() + 1],
        }
    }

    fn record(&mut self, val: f64) {
        self.count = self.count.saturating_add(1);
        self.sum += val;
        if val < self.min {
            self.min = val;
        }
        if val > self.max {
            self.max = val;
        }
        let idx = self
            .bounds
            .iter()
            .position(|&bound| val <= bound)
            .unwrap_or(self.bounds.len());
        self.bucket_counts[idx] = self.bucket_counts[idx].saturating_add(1);
    }
}

#[derive(Debug, Clone)]
struct CounterAccum {
    unit: &'static str,
    start_unix_nanos: u128,
    value: u64,
}

struct ExportWorker {
    config: TelemetryConfig,
    traces_url: String,
    metrics_url: String,
    client: reqwest::Client,
    spans: Vec<FinishedSpan>,
    histograms: BTreeMap<MetricKey, HistogramAccum>,
    counters: BTreeMap<MetricKey, CounterAccum>,
    process_start_nanos: u128,
    last_warn: Option<Instant>,
}

impl ExportWorker {
    fn new(
        config: TelemetryConfig,
        traces_url: String,
        metrics_url: String,
        client: reqwest::Client,
    ) -> Self {
        Self {
            config,
            traces_url,
            metrics_url,
            client,
            spans: Vec::new(),
            histograms: BTreeMap::new(),
            counters: BTreeMap::new(),
            process_start_nanos: unix_time_nanos(),
            last_warn: None,
        }
    }

    async fn run(mut self, mut rx: mpsc::Receiver<TelemetryEvent>) {
        let mut ticker = tokio::time::interval(EXPORT_FLUSH_INTERVAL);
        ticker.set_missed_tick_behavior(MissedTickBehavior::Delay);
        ticker.tick().await;

        loop {
            tokio::select! {
                maybe_ev = rx.recv() => {
                    match maybe_ev {
                        Some(TelemetryEvent::Span(span)) => {
                            self.spans.push(span);
                            if self.spans.len() >= SPAN_BATCH_SIZE {
                                self.flush_traces().await;
                            }
                        }
                        Some(TelemetryEvent::Histogram { name, unit, value, bounds, attrs }) => {
                            self.record_histogram(name, unit, value, bounds, attrs);
                        }
                        Some(TelemetryEvent::Counter { name, unit, delta, attrs }) => {
                            self.record_counter(name, unit, delta, attrs);
                        }
                        Some(TelemetryEvent::Flush(done)) => {
                            self.flush_all().await;
                            let _ = done.send(());
                        }
                        Some(TelemetryEvent::Shutdown(done)) => {
                            self.flush_all().await;
                            let _ = done.send(());
                            break;
                        }
                        None => {
                            self.flush_all().await;
                            break;
                        }
                    }
                }
                _ = ticker.tick() => {
                    self.flush_all().await;
                }
            }
        }
    }

    fn record_histogram(
        &mut self,
        name: &'static str,
        unit: &'static str,
        value: f64,
        bounds: &'static [f64],
        attrs: Vec<(&'static str, String)>,
    ) {
        let key = MetricKey { name, attrs };
        let start = match self.config.temporality {
            MetricTemporality::Delta => unix_time_nanos(),
            MetricTemporality::Cumulative => self.process_start_nanos,
        };
        let entry = self
            .histograms
            .entry(key)
            .or_insert_with(|| HistogramAccum::new(unit, bounds, start));
        entry.record(value);
    }

    fn record_counter(
        &mut self,
        name: &'static str,
        unit: &'static str,
        delta: u64,
        attrs: Vec<(&'static str, String)>,
    ) {
        let key = MetricKey { name, attrs };
        let start = match self.config.temporality {
            MetricTemporality::Delta => unix_time_nanos(),
            MetricTemporality::Cumulative => self.process_start_nanos,
        };
        let entry = self.counters.entry(key).or_insert_with(|| CounterAccum {
            unit,
            start_unix_nanos: start,
            value: 0,
        });
        entry.value = entry.value.saturating_add(delta);
    }

    async fn flush_all(&mut self) {
        self.flush_traces().await;
        self.flush_metrics().await;
    }

    fn resource_attributes_json(&self) -> Vec<Value> {
        let mut has_service_name = false;
        let mut attrs = Vec::with_capacity(self.config.resource_attributes.len() + 1);
        for (k, v) in &self.config.resource_attributes {
            if k == "service.name" {
                has_service_name = true;
            }
            attrs.push(json!({ "key": k, "value": { "stringValue": v } }));
        }
        if !has_service_name {
            attrs.push(json!({
                "key": "service.name",
                "value": { "stringValue": self.config.service_name }
            }));
        }
        attrs
    }

    async fn flush_traces(&mut self) {
        if self.spans.is_empty() {
            return;
        }
        let batch: Vec<Value> = self.spans.drain(..).map(|s| s.to_otlp_json()).collect();
        let payload = json!({
            "resourceSpans": [{
                "resource": { "attributes": self.resource_attributes_json() },
                "scopeSpans": [{
                    "scope": { "name": SCOPE_NAME, "version": SCOPE_VERSION },
                    "spans": batch
                }]
            }]
        });
        self.post_json(&self.traces_url.clone(), &payload).await;
    }

    async fn flush_metrics(&mut self) {
        if self.histograms.is_empty() && self.counters.is_empty() {
            return;
        }
        let now_nanos = unix_time_nanos();
        let temp = self.config.temporality.as_otlp_code();
        let mut by_name_hist: BTreeMap<&'static str, (&'static str, Vec<Value>)> = BTreeMap::new();
        let mut by_name_sum: BTreeMap<&'static str, (&'static str, Vec<Value>)> = BTreeMap::new();

        for (key, acc) in &self.histograms {
            if acc.count == 0 {
                continue;
            }
            let dp_attrs: Vec<Value> = key
                .attrs
                .iter()
                .map(|(k, v)| json!({ "key": k, "value": { "stringValue": v } }))
                .collect();
            let bucket_counts: Vec<Value> = acc
                .bucket_counts
                .iter()
                .map(|c| json!(c.to_string()))
                .collect();
            let dp = json!({
                "attributes": dp_attrs,
                "startTimeUnixNano": acc.start_unix_nanos.to_string(),
                "timeUnixNano": now_nanos.to_string(),
                "count": acc.count.to_string(),
                "sum": acc.sum,
                "min": acc.min,
                "max": acc.max,
                "bucketCounts": bucket_counts,
                "explicitBounds": acc.bounds,
            });
            by_name_hist
                .entry(key.name)
                .or_insert_with(|| (acc.unit, Vec::new()))
                .1
                .push(dp);
        }

        for (key, acc) in &self.counters {
            let dp_attrs: Vec<Value> = key
                .attrs
                .iter()
                .map(|(k, v)| json!({ "key": k, "value": { "stringValue": v } }))
                .collect();
            let dp = json!({
                "attributes": dp_attrs,
                "startTimeUnixNano": acc.start_unix_nanos.to_string(),
                "timeUnixNano": now_nanos.to_string(),
                "asInt": acc.value.to_string(),
            });
            by_name_sum
                .entry(key.name)
                .or_insert_with(|| (acc.unit, Vec::new()))
                .1
                .push(dp);
        }

        if self.config.temporality == MetricTemporality::Delta {
            self.histograms.clear();
            self.counters.clear();
        }

        let mut metrics = Vec::with_capacity(by_name_hist.len() + by_name_sum.len());
        for (name, (unit, data_points)) in by_name_hist {
            metrics.push(json!({
                "name": name,
                "unit": unit,
                "histogram": {
                    "dataPoints": data_points,
                    "aggregationTemporality": temp,
                }
            }));
        }
        for (name, (unit, data_points)) in by_name_sum {
            metrics.push(json!({
                "name": name,
                "unit": unit,
                "sum": {
                    "dataPoints": data_points,
                    "aggregationTemporality": temp,
                    "isMonotonic": true,
                }
            }));
        }
        if metrics.is_empty() {
            return;
        }

        let payload = json!({
            "resourceMetrics": [{
                "resource": { "attributes": self.resource_attributes_json() },
                "scopeMetrics": [{
                    "scope": { "name": SCOPE_NAME, "version": SCOPE_VERSION },
                    "metrics": metrics
                }]
            }]
        });
        self.post_json(&self.metrics_url.clone(), &payload).await;
    }

    async fn post_json(&mut self, url: &str, payload: &Value) {
        let body = match serde_json::to_vec(payload) {
            Ok(b) => b,
            Err(_) => return,
        };
        let mut req = self
            .client
            .post(url)
            .header(reqwest::header::CONTENT_TYPE, "application/json")
            .body(body);
        for (k, v) in &self.config.headers {
            req = req.header(k.as_str(), v.as_str());
        }
        match req.send().await {
            Ok(resp) if resp.status().is_success() => {}
            Ok(resp) => {
                self.warn_throttled(&format!(
                    "OTLP export to {url} returned HTTP {}",
                    resp.status()
                ));
            }
            Err(err) => {
                self.warn_throttled(&format!("OTLP export to {url} failed: {err}"));
            }
        }
    }

    fn warn_throttled(&mut self, msg: &str) {
        let should_log = self
            .last_warn
            .is_none_or(|last| last.elapsed() >= Duration::from_secs(30));
        if should_log {
            eprintln!("warning: {msg}");
            self.last_warn = Some(Instant::now());
        }
    }
}

fn normalize_label(raw: &str) -> String {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        String::from("unknown")
    } else {
        trimmed.to_string()
    }
}

fn bool_label(v: bool) -> String {
    if v {
        String::from("true")
    } else {
        String::from("false")
    }
}

pub(crate) fn executor_label(mode: ExecutorMode) -> &'static str {
    match mode {
        ExecutorMode::Sandbox => "sandbox",
        ExecutorMode::Host => "host",
    }
}

pub(crate) fn runner_pool_label(config: &RunnerConfig) -> String {
    for label in &config.labels {
        if let Some(pool) = label
            .strip_prefix("pool=")
            .or_else(|| label.strip_prefix("pool:"))
        {
            let trimmed = pool.trim();
            if !trimmed.is_empty() {
                return trimmed.to_string();
            }
        }
    }
    normalize_label(&config.trust_class)
}

pub(crate) fn check_result_outcome(result: &CheckResult) -> &'static str {
    match result {
        CheckResult::Passed => "passed",
        CheckResult::Failed => "failed",
        CheckResult::Errored => "errored",
    }
}

pub(crate) fn start_check_span(
    telemetry: &Telemetry,
    config: &RunnerConfig,
    claim: &CheckClaim,
    is_plan: bool,
) -> SpanRecorder {
    let parent = claim.traceparent.as_deref().and_then(parse_traceparent);
    let span_name = if is_plan { "ci.plan" } else { "ci.check" };
    let mut span = telemetry.start_span(span_name, parent.as_ref());
    span.set_str("ci.task.name", &claim.check.name);
    span.set_str("ci.task.tier", claim.tier.as_deref().unwrap_or("ci"));
    span.set_str("ci.check.id", &claim.check.id);
    if let Some(change_id) = claim
        .check
        .change_id
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        span.set_str("ci.change.id", change_id);
    }
    span.set_str("ci.sha", &claim.sha);
    span.set_str("ci.runner.name", &config.name);
    span.set_str("ci.runner.pool", runner_pool_label(config));
    span.set_str("ci.executor", executor_label(config.executor));
    span.set_bool("ci.check.reused", false);
    span
}

pub(crate) fn apply_task_trace_env(
    env: &mut BTreeMap<String, String>,
    traceparent: Option<&str>,
    task_otel_endpoint: Option<&str>,
) {
    if let Some(tp) = traceparent.filter(|s| !s.trim().is_empty()) {
        env.entry(String::from("TRACEPARENT"))
            .or_insert_with(|| tp.to_string());
    }
    if let Some(ep) = task_otel_endpoint.filter(|s| !s.trim().is_empty()) {
        env.entry(String::from("OTEL_EXPORTER_OTLP_ENDPOINT"))
            .or_insert_with(|| ep.to_string());
    }
}

fn u64_to_i64_saturating(v: u64) -> i64 {
    i64::try_from(v).unwrap_or(i64::MAX)
}

/// Attaches structured `ci.test.*` attributes to `span` and records OTLP
/// test-case counter and duration histogram metrics for `eval`.
pub(crate) fn record_test_report_telemetry(
    telemetry: &Telemetry,
    span: &mut SpanRecorder,
    eval: &TestReportEvaluation,
) {
    let s = &eval.summary;
    span.set_int("ci.test.total", u64_to_i64_saturating(s.total));
    span.set_int("ci.test.passed", u64_to_i64_saturating(s.passed));
    span.set_int("ci.test.failed", u64_to_i64_saturating(s.failed));
    span.set_int("ci.test.errors", u64_to_i64_saturating(s.errors));
    span.set_int("ci.test.skipped", u64_to_i64_saturating(s.skipped));
    span.set_int("ci.test.duration_ms", u64_to_i64_saturating(s.duration_ms));
    span.set_bool("ci.test.assertion_passed", eval.violations.is_empty());

    if eval.by_format.is_empty() {
        if s.files_parsed > 0 {
            telemetry.record_test_report_metrics(s, "junit");
        }
    } else {
        for (format, fmt_summary) in &eval.by_format {
            telemetry.record_test_report_metrics(fmt_summary, format);
        }
    }
}
