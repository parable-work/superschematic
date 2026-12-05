//! Singleflight cache with connection-checkout timestamping, bounded leader
//! wait with fallback reads, and cross-replica revocation invalidation (#927).

use std::collections::{HashMap, VecDeque};
use std::future::Future;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, PoisonError};
use std::time::{Duration, Instant};

use serde::{Deserialize, Serialize};
use tokio::sync::Notify;

use crate::memorystore::{MemoryStore, Ref, Subscription};

/// Default maximum time a follower waits on an in-flight leader before falling back.
pub const DEFAULT_SINGLEFLIGHT_LEADER_TIMEOUT: Duration = Duration::from_secs(2);

/// Default cap on cached keys retained in memory.
pub const DEFAULT_SINGLEFLIGHT_MAX_ENTRIES: usize = 4096;

/// Clock abstraction for deterministic tests.
pub type ClockFn = Arc<dyn Fn() -> Instant + Send + Sync>;

/// Options configuring [`SingleflightCache`].
#[derive(Clone)]
pub struct SingleflightOptions {
    /// Cache TTL measured from DB connection checkout time. Defaults to zero
    /// (caching disabled; concurrent misses still coalesce).
    pub ttl: Duration,
    /// Maximum wait before a follower performs a direct fallback load.
    pub leader_timeout: Duration,
    /// Maximum number of cached entries retained.
    pub max_entries: usize,
    /// Clock override for deterministic tests.
    pub now: Option<ClockFn>,
    /// Optional MemoryStore for cross-replica invalidation broadcasts.
    pub invalidation_store: Option<Arc<dyn MemoryStore>>,
    /// Optional MemoryStore channel ref for invalidation broadcasts.
    pub invalidation_ref: Option<Ref>,
    /// Optional replica identifier for local-echo deduplication.
    pub replica_id: Option<String>,
}

impl Default for SingleflightOptions {
    fn default() -> Self {
        Self {
            ttl: Duration::ZERO,
            leader_timeout: DEFAULT_SINGLEFLIGHT_LEADER_TIMEOUT,
            max_entries: DEFAULT_SINGLEFLIGHT_MAX_ENTRIES,
            now: None,
            invalidation_store: None,
            invalidation_ref: None,
            replica_id: None,
        }
    }
}

/// Passed to loaders so they can stamp the exact instant a database connection
/// was checked out from the pool (#927).
pub struct LoadContext {
    checked_out_at: Mutex<Option<Instant>>,
    now: ClockFn,
}

impl LoadContext {
    fn new(now: ClockFn) -> Self {
        Self {
            checked_out_at: Mutex::new(None),
            now,
        }
    }

    /// Stamps the DB connection checkout time. Subsequent calls are no-ops.
    pub fn mark_checkout(&self) {
        self.mark_checkout_at((self.now)());
    }

    /// Stamps an explicit DB connection checkout instant (useful for tests).
    pub fn mark_checkout_at(&self, at: Instant) {
        let mut guard = self
            .checked_out_at
            .lock()
            .unwrap_or_else(PoisonError::into_inner);
        if guard.is_none() {
            *guard = Some(at);
        }
    }

    fn checkout_or(&self, fallback: Instant) -> Instant {
        self.checked_out_at
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .unwrap_or(fallback)
    }
}

#[derive(Clone)]
struct CacheEntry<V> {
    value: V,
    expires_at: Instant,
}

struct InFlight<V> {
    notify: Notify,
    result: Mutex<Option<Result<V, ()>>>,
    generation: u64,
}

struct CacheState<V> {
    entries: HashMap<String, CacheEntry<V>>,
    order: VecDeque<String>,
    in_flight: HashMap<String, Arc<InFlight<V>>>,
    generations: HashMap<String, u64>,
    global_epoch: u64,
}

impl<V> Default for CacheState<V> {
    fn default() -> Self {
        Self {
            entries: HashMap::new(),
            order: VecDeque::new(),
            in_flight: HashMap::new(),
            generations: HashMap::new(),
            global_epoch: 0,
        }
    }
}

#[derive(Serialize, Deserialize)]
struct InvalidationMessage {
    origin: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    key: Option<String>,
    #[serde(default)]
    all: bool,
}

struct CacheInner<V> {
    ttl: Duration,
    leader_timeout: Duration,
    max_entries: usize,
    now: ClockFn,
    invalidation_store: Option<Arc<dyn MemoryStore>>,
    invalidation_ref: Option<Ref>,
    replica_id: String,
    state: Mutex<CacheState<V>>,
    invalidation_sub: tokio::sync::Mutex<Option<Subscription>>,
}

static NEXT_REPLICA_SEQ: AtomicU64 = AtomicU64::new(1);

fn lock_state<V>(inner: &CacheInner<V>) -> std::sync::MutexGuard<'_, CacheState<V>> {
    inner.state.lock().unwrap_or_else(PoisonError::into_inner)
}

/// Coalescing singleflight cache with bounded leader wait, automatic fallback
/// read on leader error/timeout, connection-checkout expiry stamping, and
/// generation-fenced cross-replica invalidation (#927).
pub struct SingleflightCache<V> {
    inner: Arc<CacheInner<V>>,
}

impl<V> Clone for SingleflightCache<V> {
    fn clone(&self) -> Self {
        Self {
            inner: Arc::clone(&self.inner),
        }
    }
}

impl<V: Clone + Send + Sync + 'static> SingleflightCache<V> {
    /// Creates a new `SingleflightCache` with the given options.
    pub fn new(options: SingleflightOptions) -> Self {
        let now: ClockFn = options.now.unwrap_or_else(|| Arc::new(Instant::now));
        let replica_id = options.replica_id.unwrap_or_else(|| {
            format!(
                "sf-{}-{}",
                uuid::Uuid::new_v4(),
                NEXT_REPLICA_SEQ.fetch_add(1, Ordering::Relaxed)
            )
        });
        Self {
            inner: Arc::new(CacheInner {
                ttl: options.ttl,
                leader_timeout: if options.leader_timeout.is_zero() {
                    DEFAULT_SINGLEFLIGHT_LEADER_TIMEOUT
                } else {
                    options.leader_timeout
                },
                max_entries: options.max_entries.max(1),
                now,
                invalidation_store: options.invalidation_store,
                invalidation_ref: options.invalidation_ref,
                replica_id,
                state: Mutex::new(CacheState::default()),
                invalidation_sub: tokio::sync::Mutex::new(None),
            }),
        }
    }

    /// Configured cache TTL (zero means caching disabled).
    pub fn ttl(&self) -> Duration {
        self.inner.ttl
    }

    /// Returns a fresh cached value, joins an in-flight leader (with bounded
    /// wait and automatic fallback read on error/timeout), or leads the load.
    pub async fn get_or_load<E, F, Fut>(&self, key: &str, load: F) -> Result<V, E>
    where
        F: Fn(Arc<LoadContext>) -> Fut,
        Fut: Future<Output = Result<V, E>>,
    {
        let existing_leader: Option<Arc<InFlight<V>>>;
        let new_leader: Option<Arc<InFlight<V>>>;

        {
            let mut state = lock_state(&self.inner);
            let now = (self.inner.now)();
            if !self.inner.ttl.is_zero() {
                if let Some(entry) = state.entries.get(key) {
                    if now < entry.expires_at {
                        return Ok(entry.value.clone());
                    }
                    state.entries.remove(key);
                }
            }
            if let Some(flight) = state.in_flight.get(key) {
                existing_leader = Some(Arc::clone(flight));
                new_leader = None;
            } else {
                let gen = generation_of(&state, key);
                let flight = Arc::new(InFlight {
                    notify: Notify::new(),
                    result: Mutex::new(None),
                    generation: gen,
                });
                state.in_flight.insert(key.to_owned(), Arc::clone(&flight));
                existing_leader = None;
                new_leader = Some(flight);
            }
        }

        if let Some(flight) = existing_leader {
            return self.follow_leader(key, flight, load).await;
        }
        let flight = new_leader.expect("either leader or follower");
        self.run_as_leader(key, flight, load).await
    }

    async fn run_as_leader<E, F, Fut>(
        &self,
        key: &str,
        flight: Arc<InFlight<V>>,
        load: F,
    ) -> Result<V, E>
    where
        F: Fn(Arc<LoadContext>) -> Fut,
        Fut: Future<Output = Result<V, E>>,
    {
        let start_time = (self.inner.now)();
        let load_ctx = Arc::new(LoadContext::new(Arc::clone(&self.inner.now)));
        let res = load(Arc::clone(&load_ctx)).await;

        {
            let mut state = lock_state(&self.inner);
            if let Ok(ref val) = res {
                if !self.inner.ttl.is_zero() && generation_of(&state, key) == flight.generation {
                    let checkout = load_ctx.checkout_or(start_time);
                    let expires_at = checkout + self.inner.ttl;
                    if expires_at > (self.inner.now)() {
                        store_entry(
                            &mut state,
                            self.inner.max_entries,
                            key,
                            CacheEntry {
                                value: val.clone(),
                                expires_at,
                            },
                        );
                    }
                }
            }
            if let Some(cur) = state.in_flight.get(key) {
                if Arc::ptr_eq(cur, &flight) {
                    state.in_flight.remove(key);
                }
            }
        }

        {
            let mut out = flight.result.lock().unwrap_or_else(PoisonError::into_inner);
            *out = Some(match &res {
                Ok(v) => Ok(v.clone()),
                Err(_) => Err(()),
            });
        }
        flight.notify.notify_waiters();
        res
    }

    async fn follow_leader<E, F, Fut>(
        &self,
        key: &str,
        flight: Arc<InFlight<V>>,
        load: F,
    ) -> Result<V, E>
    where
        F: Fn(Arc<LoadContext>) -> Fut,
        Fut: Future<Output = Result<V, E>>,
    {
        let notified = flight.notify.notified();
        // Check if leader already finished before we registered the waiter.
        let already = flight
            .result
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .clone();
        let outcome = if let Some(res) = already {
            Some(res)
        } else {
            match tokio::time::timeout(self.inner.leader_timeout, notified).await {
                Ok(()) => flight
                    .result
                    .lock()
                    .unwrap_or_else(PoisonError::into_inner)
                    .clone(),
                Err(_) => None,
            }
        };

        if let Some(Ok(val)) = outcome {
            let same_gen = {
                let state = lock_state(&self.inner);
                generation_of(&state, key) == flight.generation
            };
            if same_gen {
                return Ok(val);
            }
        }

        // Leader errored, timed out, or was invalidated: direct fallback read.
        self.run_direct_fallback(key, load).await
    }

    async fn run_direct_fallback<E, F, Fut>(&self, key: &str, load: F) -> Result<V, E>
    where
        F: Fn(Arc<LoadContext>) -> Fut,
        Fut: Future<Output = Result<V, E>>,
    {
        let start_gen = {
            let state = lock_state(&self.inner);
            generation_of(&state, key)
        };
        let start_time = (self.inner.now)();
        let load_ctx = Arc::new(LoadContext::new(Arc::clone(&self.inner.now)));
        let res = load(Arc::clone(&load_ctx)).await;
        if let Ok(ref val) = res {
            if !self.inner.ttl.is_zero() {
                let mut state = lock_state(&self.inner);
                if generation_of(&state, key) == start_gen {
                    let checkout = load_ctx.checkout_or(start_time);
                    let expires_at = checkout + self.inner.ttl;
                    if expires_at > (self.inner.now)() {
                        store_entry(
                            &mut state,
                            self.inner.max_entries,
                            key,
                            CacheEntry {
                                value: val.clone(),
                                expires_at,
                            },
                        );
                    }
                }
            }
        }
        res
    }

    /// Removes `key` locally, fences any in-flight leader, and broadcasts an
    /// invalidation message on `MemoryStore` when configured.
    pub async fn invalidate(&self, key: &str) {
        invalidate_local(&self.inner, key);
        self.publish_invalidation(InvalidationMessage {
            origin: self.inner.replica_id.clone(),
            key: Some(key.to_owned()),
            all: false,
        })
        .await;
    }

    /// Clears all entries locally, fences all in-flight leaders, and broadcasts
    /// a wildcard invalidation signal on `MemoryStore` when configured.
    pub async fn invalidate_all(&self) {
        invalidate_all_local(&self.inner);
        self.publish_invalidation(InvalidationMessage {
            origin: self.inner.replica_id.clone(),
            key: None,
            all: true,
        })
        .await;
    }

    /// Subscribes to remote invalidation messages on the configured `MemoryStore`.
    pub async fn start_invalidation_listener(&self) {
        let (Some(store), Some(ref_ch)) = (
            self.inner.invalidation_store.as_ref(),
            self.inner.invalidation_ref.as_ref(),
        ) else {
            return;
        };
        if !store.available() {
            return;
        }
        let mut sub_guard = self.inner.invalidation_sub.lock().await;
        if sub_guard.is_some() {
            return;
        }
        let inner = Arc::clone(&self.inner);
        let handler = Arc::new(move |data: &[u8]| {
            if let Ok(msg) = serde_json::from_slice::<InvalidationMessage>(data) {
                if msg.origin == inner.replica_id {
                    return;
                }
                if msg.all {
                    invalidate_all_local(&inner);
                } else if let Some(k) = msg.key.as_deref() {
                    invalidate_local(&inner, k);
                }
            }
        });
        if let Ok(sub) = store.subscribe(ref_ch, handler).await {
            *sub_guard = Some(sub);
        }
    }

    /// Stops listening for remote invalidations and clears local cache state.
    pub async fn close(&self) {
        let sub = self.inner.invalidation_sub.lock().await.take();
        if let Some(s) = sub {
            s.unsubscribe();
        }
        invalidate_all_local(&self.inner);
    }

    async fn publish_invalidation(&self, msg: InvalidationMessage) {
        let (Some(store), Some(ref_ch)) = (
            self.inner.invalidation_store.as_ref(),
            self.inner.invalidation_ref.as_ref(),
        ) else {
            return;
        };
        if !store.available() {
            return;
        }
        if let Ok(encoded) = serde_json::to_vec(&msg) {
            let _ = store.publish(ref_ch, &encoded).await;
        }
    }
}

fn generation_of<V>(state: &CacheState<V>, key: &str) -> u64 {
    state.generations.get(key).copied().unwrap_or(0) + state.global_epoch
}

fn invalidate_local<V>(inner: &CacheInner<V>, key: &str) {
    let mut state = lock_state(inner);
    state.entries.remove(key);
    state.in_flight.remove(key);
    let entry = state.generations.entry(key.to_owned()).or_insert(0);
    *entry += 1;
}

fn invalidate_all_local<V>(inner: &CacheInner<V>) {
    let mut state = lock_state(inner);
    state.entries.clear();
    state.order.clear();
    state.in_flight.clear();
    state.global_epoch += 1;
}

fn store_entry<V>(state: &mut CacheState<V>, max_entries: usize, key: &str, entry: CacheEntry<V>) {
    if !state.entries.contains_key(key) {
        if state.entries.len() >= max_entries {
            if let Some(oldest) = state.order.pop_front() {
                state.entries.remove(&oldest);
            }
        }
        state.order.push_back(key.to_owned());
    }
    state.entries.insert(key.to_owned(), entry);
}
