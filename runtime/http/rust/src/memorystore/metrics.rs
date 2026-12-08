//! OpenTelemetry metrics for a memory store (D75), matching Go's
//! `runtime/http/go/memorystore/metrics.go`.
//!
//! Without the `otel` feature, [`Metrics`] is a zero-sized no-op so
//! `memorystore` and `memorystore-redis` build without OpenTelemetry.
//! With `otel`, it registers the five instruments on an OpenTelemetry
//! `MeterProvider` (defaulting to `opentelemetry::global::meter_provider()`).
//!
//! Every metric carries the store's prefix (`store`) and a declaration's name
//! (`declaration`), never a part value or full key/channel name. A disabled
//! store records nothing.

/// Gauge: 1 while this process is connected to the memory store, 0 while not,
/// by `store`.
pub const METRIC_CONNECTION_UP: &str = "memorystore.connection.up";

/// Counter: messages published to the memory store, by `store`, `declaration`,
/// and `outcome`.
pub const METRIC_PUBLISH: &str = "memorystore.publish";

/// Counter: messages this process received from the memory store, by `store`
/// and `declaration`, once per message regardless of local handler count.
pub const METRIC_RECEIVE: &str = "memorystore.receive";

/// Counter: received messages a typed channel dropped because they did not
/// decode, by `store` and `declaration`.
pub const METRIC_DECODE_FAILURE: &str = "memorystore.decode_failure";

/// Counter: key operations on the memory store, by `store`, `declaration`,
/// `op`, and `outcome`.
pub const METRIC_KEY: &str = "memorystore.key";

/// Attribute key naming the store prefix.
pub const ATTR_STORE: &str = "store";

/// Attribute key naming the declaration (never a part or full name).
pub const ATTR_DECLARATION: &str = "declaration";

/// Attribute key naming the outcome of a publish or key operation.
pub const ATTR_OUTCOME: &str = "outcome";

/// Attribute key naming the kind of key operation.
pub const ATTR_OP: &str = "op";

/// Outcome of a call the server answered.
pub const OUTCOME_OK: &str = "ok";

/// Outcome of a call refused while unavailable or whose connection failed.
pub const OUTCOME_UNAVAILABLE: &str = "unavailable";

/// Outcome of a publish refused for exceeding `MAX_MESSAGE_BYTES`.
pub const OUTCOME_TOO_LARGE: &str = "too_large";

/// Outcome of a reply the server refused.
pub const OUTCOME_ERROR: &str = "error";

/// Outcome of a call canceled before completion.
pub const OUTCOME_CANCELED: &str = "canceled";

/// Key operation: counter increment.
pub const OP_INCREMENT: &str = "increment";

/// Key operation: counter read.
pub const OP_COUNT: &str = "count";

/// Key operation: claim set-if-absent.
pub const OP_CLAIM: &str = "claim";

/// Key operation: key delete.
pub const OP_DELETE: &str = "delete";

/// Key operation: a set's member added or renewed.
pub const OP_ADD: &str = "add";

/// Key operation: a set's member removed.
pub const OP_REMOVE: &str = "remove";

/// Key operation: a set's live members read.
pub const OP_MEMBERS: &str = "members";

#[cfg(not(feature = "otel"))]
#[derive(Default)]
pub(crate) struct Metrics;

#[cfg(not(feature = "otel"))]
impl Metrics {
    pub(crate) fn new(_store: &str, _up: impl Fn() -> bool + Send + Sync + 'static) -> Self {
        Self
    }

    pub(crate) fn publish(&self, _declaration: &str, _outcome: &'static str) {}

    pub(crate) fn receive(&self, _declaration: &str) {}

    pub(crate) fn decode_failure(&self, _declaration: &str) {}

    pub(crate) fn key(&self, _declaration: &str, _op: &'static str, _outcome: &'static str) {}

    pub(crate) fn close(&self) {}
}

#[cfg(feature = "otel")]
mod otel {
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::sync::Arc;

    use opentelemetry::metrics::{Counter, MeterProvider, ObservableGauge};
    use opentelemetry::{global, KeyValue};

    use super::{
        ATTR_DECLARATION, ATTR_OP, ATTR_OUTCOME, ATTR_STORE, METRIC_CONNECTION_UP,
        METRIC_DECODE_FAILURE, METRIC_KEY, METRIC_PUBLISH, METRIC_RECEIVE,
    };

    const METER_SCOPE: &str = "superschematic-http-runtime/memorystore";

    pub(crate) struct Metrics {
        store: String,
        publish: Counter<u64>,
        receive: Counter<u64>,
        decode_failure: Counter<u64>,
        key: Counter<u64>,
        _connection_up: ObservableGauge<u64>,
        active: Arc<AtomicBool>,
    }

    impl Metrics {
        pub(crate) fn new(store: &str, up: impl Fn() -> bool + Send + Sync + 'static) -> Self {
            let provider = global::meter_provider();
            Self::with_meter_provider(provider.as_ref(), store, up)
        }

        pub(crate) fn with_meter_provider<P: MeterProvider + ?Sized>(
            provider: &P,
            store: &str,
            up: impl Fn() -> bool + Send + Sync + 'static,
        ) -> Self {
            let meter = provider.meter(METER_SCOPE);
            let publish = meter
                .u64_counter(METRIC_PUBLISH)
                .with_description(
                    "Messages published to the memory store, by store, declaration and outcome",
                )
                .with_unit("{message}")
                .build();
            let receive = meter
                .u64_counter(METRIC_RECEIVE)
                .with_description(
                    "Messages this process received from the memory store, by store and declaration",
                )
                .with_unit("{message}")
                .build();
            let decode_failure = meter
                .u64_counter(METRIC_DECODE_FAILURE)
                .with_description(
                    "Received messages a typed channel dropped because they did not decode, by store and declaration",
                )
                .with_unit("{message}")
                .build();
            let key = meter
                .u64_counter(METRIC_KEY)
                .with_description(
                    "Key operations on the memory store, by store, declaration, op and outcome",
                )
                .with_unit("{operation}")
                .build();
            let active = Arc::new(AtomicBool::new(true));
            let active_cb = Arc::clone(&active);
            let store_attr = KeyValue::new(ATTR_STORE, store.to_string());
            let _connection_up = meter
                .u64_observable_gauge(METRIC_CONNECTION_UP)
                .with_description(
                    "1 while this process is connected to the memory store, 0 while it is not",
                )
                .with_unit("1")
                .with_callback(move |observer| {
                    if !active_cb.load(Ordering::Acquire) {
                        return;
                    }
                    observer.observe(u64::from(up()), std::slice::from_ref(&store_attr));
                })
                .build();
            Self {
                store: store.to_string(),
                publish,
                receive,
                decode_failure,
                key,
                _connection_up,
                active,
            }
        }

        pub(crate) fn publish(&self, declaration: &str, outcome: &'static str) {
            self.publish.add(
                1,
                &[
                    KeyValue::new(ATTR_STORE, self.store.clone()),
                    KeyValue::new(ATTR_DECLARATION, declaration.to_string()),
                    KeyValue::new(ATTR_OUTCOME, outcome),
                ],
            );
        }

        pub(crate) fn receive(&self, declaration: &str) {
            self.receive.add(
                1,
                &[
                    KeyValue::new(ATTR_STORE, self.store.clone()),
                    KeyValue::new(ATTR_DECLARATION, declaration.to_string()),
                ],
            );
        }

        pub(crate) fn decode_failure(&self, declaration: &str) {
            self.decode_failure.add(
                1,
                &[
                    KeyValue::new(ATTR_STORE, self.store.clone()),
                    KeyValue::new(ATTR_DECLARATION, declaration.to_string()),
                ],
            );
        }

        pub(crate) fn key(&self, declaration: &str, op: &'static str, outcome: &'static str) {
            self.key.add(
                1,
                &[
                    KeyValue::new(ATTR_STORE, self.store.clone()),
                    KeyValue::new(ATTR_DECLARATION, declaration.to_string()),
                    KeyValue::new(ATTR_OP, op),
                    KeyValue::new(ATTR_OUTCOME, outcome),
                ],
            );
        }

        pub(crate) fn close(&self) {
            self.active.store(false, Ordering::Release);
        }
    }

    impl Drop for Metrics {
        fn drop(&mut self) {
            self.close();
        }
    }
}

#[cfg(feature = "otel")]
pub(crate) use otel::Metrics;
