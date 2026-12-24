//! What the tests that read the log install their subscriber with. The
//! crate's own tests use it as a module, and an integration test includes
//! the file with `#[path]`.

use std::sync::OnceLock;
use tracing::level_filters::LevelFilter;
use tracing::span::{Attributes, Id, Record};
use tracing::{Dispatch, Event, Metadata, Subscriber};

/// A subscriber that enables nothing, and whose level hint says so.
struct Quiet;

impl Subscriber for Quiet {
    fn enabled(&self, _: &Metadata<'_>) -> bool {
        false
    }

    fn max_level_hint(&self) -> Option<LevelFilter> {
        Some(LevelFilter::OFF)
    }

    fn new_span(&self, _: &Attributes<'_>) -> Id {
        Id::from_u64(1)
    }

    fn record(&self, _: &Id, _: &Record<'_>) {}

    fn record_follows_from(&self, _: &Id, _: &Id) {}

    fn event(&self, _: &Event<'_>) {}

    fn enter(&self, _: &Id) {}

    fn exit(&self, _: &Id) {}
}

/// `tracing::subscriber::with_default`, for a test other tests run beside.
///
/// tracing asks once per callsite whether any subscriber wants it, and
/// keeps the answer until the next subscriber registers. While one
/// subscriber is registered it asks only the current thread's, so a test on
/// a thread with none that reaches a callsite first turns it off for the
/// test that is capturing, whose line is then lost. Beside a second
/// subscriber it asks every registered one, so this registers `Quiet`
/// first and never drops it. `Quiet` alone leaves the maximum level off, at
/// which no event or span reaches its callsite, so none is asked for before
/// there are two.
///
/// That holds when every subscriber a test binary's concurrent tests
/// install is installed here.
pub(crate) fn with_default<T>(
    subscriber: impl Subscriber + Send + Sync + 'static,
    run: impl FnOnce() -> T,
) -> T {
    static QUIET: OnceLock<Dispatch> = OnceLock::new();
    QUIET.get_or_init(|| Dispatch::new(Quiet));
    tracing::subscriber::with_default(subscriber, run)
}
