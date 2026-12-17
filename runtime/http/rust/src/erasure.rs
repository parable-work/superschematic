//! Durable staged cross-store erasure pipeline (`@erasureRoot`) and heartbeated
//! `ServingWriteGuard` runtime primitive (#926).
//!
//! Store-agnostic core traits (`LeaseStore`, `DeletionStore`, `ObjectPurger`,
//! `SearchPurger`, `MemoryStorePurger`) decouple the staged state machine and
//! serving-write lease guard from concrete storage backends.

use std::collections::{BTreeMap, BTreeSet};
#[cfg(feature = "server")]
use std::future::Future;
use std::sync::Arc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use async_trait::async_trait;
use aws_lc_rs::digest;
use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::error::ApiError;

/// SQLSTATE raised by the generated Postgres erasure fence triggers.
pub const ERASURE_FENCED_SQLSTATE: &str = "SSE01";
/// Default TTL for a `ServingWriteGuard` lease.
pub const DEFAULT_LEASE_TTL: Duration = Duration::from_secs(30);
/// Default heartbeat interval for a `ServingWriteGuard`.
pub const DEFAULT_HEARTBEAT_INTERVAL: Duration = Duration::from_secs(10);
/// Default maximum keys per frozen manifest chunk.
pub const DEFAULT_CHUNK_SIZE: usize = 1000;
/// Hard upper bound on keys per frozen manifest chunk.
pub const MAX_CHUNK_SIZE: usize = 10_000;
/// Default generation-fenced work lease TTL for the executor.
pub const DEFAULT_WORK_LEASE_TTL: Duration = Duration::from_secs(60);

/// Pipeline stages of an erasure request.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum ErasureStage {
    Submitted,
    Inventoried,
    Approved,
    Fenced,
    Drained,
    Purging,
    Verifying,
    Deleted,
    Aborted,
}

impl ErasureStage {
    /// Returns true when the root is fenced against serving writes.
    #[must_use]
    pub const fn is_fenced(self) -> bool {
        matches!(
            self,
            Self::Fenced | Self::Drained | Self::Purging | Self::Verifying
        )
    }

    /// Returns true when `abort` is still allowed.
    #[must_use]
    pub const fn is_abortable(self) -> bool {
        matches!(
            self,
            Self::Submitted | Self::Inventoried | Self::Approved | Self::Fenced
        )
    }
}

/// Store kinds in strict purge order: bucket -> search -> memoryStore -> db.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize, Deserialize)]
pub enum ErasureStoreKind {
    #[serde(rename = "bucket")]
    Bucket,
    #[serde(rename = "search")]
    Search,
    #[serde(rename = "memoryStore")]
    MemoryStore,
    #[serde(rename = "db")]
    Db,
}

impl ErasureStoreKind {
    /// Wire string representation matching Go and TypeScript runtimes.
    #[must_use]
    pub const fn as_str(self) -> &'static str {
        match self {
            Self::Bucket => "bucket",
            Self::Search => "search",
            Self::MemoryStore => "memoryStore",
            Self::Db => "db",
        }
    }

    /// Canonical purge sort key.
    #[must_use]
    pub const fn sort_order(self) -> u8 {
        match self {
            Self::Bucket => 0,
            Self::Search => 1,
            Self::MemoryStore => 2,
            Self::Db => 3,
        }
    }
}

/// Approval policy of an `@erasureRoot`.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub enum ErasureApproval {
    #[serde(rename = "required")]
    Required,
    #[serde(rename = "owner-automatic")]
    OwnerAutomatic,
}

/// Errors produced by `ServingWriteGuard` and `ErasureExecutor`.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum ErasureError {
    /// Root is in stage >= fenced (`403 root_fenced`).
    RootFenced(String),
    /// Request has reached `drained` or later and cannot be aborted (`409 erasure_irreversible`).
    Irreversible(String),
    /// Another active request exists for this root or invalid stage transition (`409 conflict`).
    Conflict(String),
    /// Approval digest does not match the frozen manifest digest (`409 digest_mismatch`).
    DigestMismatch(String),
    /// Serving-write lease expired or heartbeat failed (`503 serving_lease_lost`).
    LeaseLost(String),
    /// Generation-fenced work lease was lost to another executor (`409`).
    WorkLeaseLost(String),
    /// Request id not found (`404`).
    NotFound(String),
    /// Underlying store or purger error (`500`).
    Store(String),
}

impl std::fmt::Display for ErasureError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::RootFenced(m)
            | Self::Irreversible(m)
            | Self::Conflict(m)
            | Self::DigestMismatch(m)
            | Self::LeaseLost(m)
            | Self::WorkLeaseLost(m)
            | Self::NotFound(m)
            | Self::Store(m) => f.write_str(m),
        }
    }
}

impl std::error::Error for ErasureError {}

impl From<ErasureError> for ApiError {
    fn from(err: ErasureError) -> Self {
        match err {
            ErasureError::RootFenced(m) => Self::root_fenced(m),
            ErasureError::Irreversible(m) => Self::erasure_irreversible(m),
            ErasureError::Conflict(m) | ErasureError::WorkLeaseLost(m) => Self::conflict(m),
            ErasureError::DigestMismatch(m) => Self::digest_mismatch(m),
            ErasureError::LeaseLost(m) => Self::new(
                http::StatusCode::SERVICE_UNAVAILABLE,
                "serving_lease_lost",
                m,
            ),
            ErasureError::NotFound(m) => Self::not_found(m),
            ErasureError::Store(m) => Self::internal(m),
        }
    }
}

/// Reports whether a database error message or SQLSTATE represents `SSE01` (`root_fenced`).
#[must_use]
pub fn is_root_fenced_message(msg: &str) -> bool {
    msg.contains(ERASURE_FENCED_SQLSTATE) || msg.contains("root_fenced")
}

/// Identifies one `@erasureRoot` row by type name and UUID primary key.
#[derive(Clone, Debug, PartialEq, Eq, PartialOrd, Ord, Hash, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct RootRef {
    pub root_type: String,
    pub root_id: String,
}

/// One row of `@erasure("servingLeases")`.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ServingWriteLease {
    pub id: String,
    pub root_type: String,
    pub root_id: String,
    pub operation: String,
    pub holder: String,
    pub expires_at_ms: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub released_at_ms: Option<u64>,
    pub created_at_ms: u64,
}

/// One row of `@erasure("requests")`.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ErasureRequest {
    pub id: String,
    pub root_type: String,
    pub root_id: String,
    pub stage: ErasureStage,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub requested_by: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub mediating_actor: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub inventory_digest: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub approved_by: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub approved_at_ms: Option<u64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub lease_holder: Option<String>,
    pub lease_generation: i64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub lease_expires_at_ms: Option<u64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub diagnostic: Option<String>,
    pub created_at_ms: u64,
    pub updated_at_ms: u64,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub aborted_at_ms: Option<u64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub completed_at_ms: Option<u64>,
}

/// One bounded manifest chunk row of `@erasure("manifests")`.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ManifestChunk {
    pub id: String,
    pub request_id: String,
    pub store_kind: ErasureStoreKind,
    pub chunk_seq: i64,
    pub payload: Value,
    pub chunk_digest: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub purged_at_ms: Option<u64>,
    pub created_at_ms: u64,
}

/// Complete frozen manifest for an erasure request.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ErasureInventory {
    pub request_id: String,
    pub root_type: String,
    pub root_id: String,
    pub stage: ErasureStage,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub inventory_digest: Option<String>,
    pub chunks: Vec<ManifestChunk>,
}

/// Generation-fenced execution work lease.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct WorkLease {
    pub request_id: String,
    pub holder: String,
    pub generation: i64,
    pub expires_at_ms: u64,
}

/// Table entry in an `@erasureRoot`'s leaf-to-root `ErasureGraph`.
#[derive(Clone, Debug)]
pub struct TablePlan {
    pub type_name: String,
    pub table_name: String,
    pub pk_column: String,
    pub retain: bool,
    pub clear_column: Option<String>,
    pub anonymize_cols: Vec<String>,
    pub detach_cols: Vec<String>,
    pub versioned: bool,
    pub history_table: Option<String>,
    pub searchable: bool,
}

/// Root configuration for the staged executor.
#[derive(Clone, Debug)]
pub struct RootConfig {
    pub root_type: String,
    pub approval: ErasureApproval,
    pub settle_delay_seconds: u64,
    pub tenant: bool,
    pub tables: Vec<TablePlan>,
    pub reference_tables: Vec<String>,
    pub max_chunk_size: usize,
}

/// Payload stored inside a `db` manifest chunk.
#[derive(Clone, Debug, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct DbChunkPayload {
    pub type_name: String,
    pub table_name: String,
    pub pk_column: String,
    pub keys: Vec<String>,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub retain: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub clear_column: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub anonymize_cols: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub detach_cols: Vec<String>,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub versioned: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub history_table: Option<String>,
}

/// Payload stored inside `bucket`, `search`, and `memoryStore` manifest chunks.
#[derive(Clone, Debug, Serialize, Deserialize)]
pub struct KeysChunkPayload {
    pub keys: Vec<String>,
}

/// Clamps chunk size into `[1, MAX_CHUNK_SIZE]`, defaulting to `DEFAULT_CHUNK_SIZE`.
#[must_use]
pub fn normalize_chunk_size(size: usize) -> usize {
    if size == 0 {
        DEFAULT_CHUNK_SIZE
    } else {
        size.min(MAX_CHUNK_SIZE)
    }
}

/// Computes the deterministic SHA-256 hex digest of one manifest chunk
/// (byte-identical to Go `ChunkDigest` and TypeScript `computeChunkDigest`).
#[must_use]
pub fn chunk_digest(
    store_kind: ErasureStoreKind,
    chunk_seq: i64,
    canonical_payload: &[u8],
) -> String {
    let mut ctx = digest::Context::new(&digest::SHA256);
    let header = format!("chunk:v1\0{}\0{}\0", store_kind.as_str(), chunk_seq);
    ctx.update(header.as_bytes());
    ctx.update(canonical_payload);
    hex_lower(ctx.finish().as_ref())
}

/// Computes the deterministic SHA-256 hex digest over all chunks of a frozen
/// inventory (byte-identical to Go `InventoryDigest` and TypeScript `computeInventoryDigest`).
#[must_use]
pub fn inventory_digest(chunks: &[ManifestChunk]) -> String {
    let mut ordered: Vec<&ManifestChunk> = chunks.iter().collect();
    ordered.sort_by_key(|c| (c.store_kind.sort_order(), c.chunk_seq));
    let mut ctx = digest::Context::new(&digest::SHA256);
    ctx.update(b"inventory:v1\n");
    for c in ordered {
        let line = format!(
            "{}:{}:{}\n",
            c.store_kind.as_str(),
            c.chunk_seq,
            c.chunk_digest
        );
        ctx.update(line.as_bytes());
    }
    hex_lower(ctx.finish().as_ref())
}

fn hex_lower(bytes: &[u8]) -> String {
    const HEX: &[u8; 16] = b"0123456789abcdef";
    let mut out = String::with_capacity(bytes.len() * 2);
    for &b in bytes {
        out.push(HEX[(b >> 4) as usize] as char);
        out.push(HEX[(b & 0x0f) as usize] as char);
    }
    out
}

/// Current UTC Unix timestamp in milliseconds.
#[must_use]
pub fn now_ms() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_millis() as u64)
        .unwrap_or(0)
}

/// Store-agnostic serving-write lease persistence trait.
#[async_trait]
pub trait LeaseStore: Send + Sync {
    async fn acquire_serving_lease(
        &self,
        root: &RootRef,
        operation: &str,
        holder: &str,
        ttl: Duration,
    ) -> Result<ServingWriteLease, ErasureError>;

    async fn renew_serving_lease(
        &self,
        lease_id: &str,
        root: &RootRef,
        ttl: Duration,
    ) -> Result<u64, ErasureError>;

    async fn release_serving_lease(&self, lease_id: &str) -> Result<(), ErasureError>;

    async fn is_serving_lease_alive(
        &self,
        lease_id: &str,
        root: &RootRef,
    ) -> Result<bool, ErasureError>;

    async fn is_root_fenced(&self, root: &RootRef) -> Result<bool, ErasureError>;

    async fn reap_expired_serving_leases(&self, root: &RootRef) -> Result<u64, ErasureError>;
}

/// Store-agnostic persistence trait for the staged erasure executor (#926).
#[async_trait]
pub trait DeletionStore: LeaseStore {
    async fn submit_request(
        &self,
        request_id: &str,
        root: &RootRef,
        requested_by: Option<&str>,
        mediating_actor: Option<&str>,
    ) -> Result<(ErasureRequest, bool), ErasureError>;

    async fn get_request(&self, request_id: &str) -> Result<ErasureRequest, ErasureError>;

    async fn claim_work_lease(
        &self,
        request_id: &str,
        holder: &str,
        ttl: Duration,
    ) -> Result<WorkLease, ErasureError>;

    async fn transition_stage(
        &self,
        lease: &WorkLease,
        from: ErasureStage,
        to: ErasureStage,
        inventory_digest: Option<&str>,
        diagnostic: Option<&str>,
    ) -> Result<ErasureRequest, ErasureError>;

    async fn write_manifest_chunks(
        &self,
        lease: &WorkLease,
        chunks: &[ManifestChunk],
    ) -> Result<(), ErasureError>;

    async fn list_manifest_chunks(
        &self,
        request_id: &str,
    ) -> Result<Vec<ManifestChunk>, ErasureError>;

    async fn mark_chunk_purged(
        &self,
        lease: &WorkLease,
        chunk_id: &str,
    ) -> Result<(), ErasureError>;

    async fn record_diagnostic(
        &self,
        lease: &WorkLease,
        diagnostic: &str,
    ) -> Result<(), ErasureError>;

    async fn approve_request(
        &self,
        request_id: &str,
        inventory_digest: &str,
        approved_by: Option<&str>,
    ) -> Result<ErasureRequest, ErasureError>;

    async fn abort_request(&self, request_id: &str) -> Result<ErasureRequest, ErasureError>;

    async fn snapshot_table_keys(
        &self,
        table: &TablePlan,
        root_id: &str,
    ) -> Result<Vec<String>, ErasureError>;

    async fn purge_db_chunk(
        &self,
        payload: &DbChunkPayload,
        reference_tables: &[String],
    ) -> Result<(), ErasureError>;

    async fn count_remaining_table_rows(
        &self,
        table: &TablePlan,
        root_id: &str,
    ) -> Result<u64, ErasureError>;
}

/// Store-agnostic Bucket object purger trait.
#[async_trait]
pub trait ObjectPurger: Send + Sync {
    async fn list_objects(&self, root: &RootRef, prefix: &str)
        -> Result<Vec<String>, ErasureError>;
    async fn delete_objects(&self, root: &RootRef, keys: &[String]) -> Result<(), ErasureError>;
}

/// Store-agnostic search index purger trait.
#[async_trait]
pub trait SearchPurger: Send + Sync {
    async fn list_search_docs(
        &self,
        root: &RootRef,
        searchable_tables: &[String],
    ) -> Result<Vec<String>, ErasureError>;
    async fn delete_search_docs(
        &self,
        root: &RootRef,
        doc_ids: &[String],
    ) -> Result<(), ErasureError>;
}

/// Store-agnostic memory store purger trait.
#[async_trait]
pub trait MemoryStorePurger: Send + Sync {
    async fn list_keys(&self, root: &RootRef, prefix: &str) -> Result<Vec<String>, ErasureError>;
    async fn delete_keys(&self, root: &RootRef, keys: &[String]) -> Result<(), ErasureError>;
}

/// Configuration options for `acquire_serving_write`.
#[derive(Clone, Debug)]
pub struct GuardOptions {
    pub ttl: Duration,
    pub heartbeat_interval: Duration,
    pub holder: String,
}

impl Default for GuardOptions {
    fn default() -> Self {
        Self {
            ttl: DEFAULT_LEASE_TTL,
            heartbeat_interval: DEFAULT_HEARTBEAT_INTERVAL,
            holder: format!("replica:{}", uuid::Uuid::new_v4()),
        }
    }
}

/// Heartbeated `ServingWriteGuard` using `tokio_util::sync::CancellationToken`
/// to abort in-flight external I/O immediately on lease loss or root fencing (#926).
#[cfg(feature = "server")]
pub struct ServingWriteGuard {
    store: Arc<dyn LeaseStore>,
    lease: ServingWriteLease,
    root: RootRef,
    token: tokio_util::sync::CancellationToken,
    stop: tokio_util::sync::CancellationToken,
    lost_err: Arc<std::sync::Mutex<Option<ErasureError>>>,
    hb_handle: Option<tokio::task::JoinHandle<()>>,
    released: bool,
}

#[cfg(feature = "server")]
impl ServingWriteGuard {
    /// Checks root is not fenced, inserts a short-TTL lease row in one quick DB
    /// call, and spawns a background tokio heartbeat task extending `expires_at`.
    pub async fn acquire(
        store: Arc<dyn LeaseStore>,
        root: RootRef,
        operation: &str,
        opts: GuardOptions,
    ) -> Result<Self, ErasureError> {
        let ttl = if opts.ttl.is_zero() {
            DEFAULT_LEASE_TTL
        } else {
            opts.ttl
        };
        let mut interval = if opts.heartbeat_interval.is_zero() {
            DEFAULT_HEARTBEAT_INTERVAL
        } else {
            opts.heartbeat_interval
        };
        if interval >= ttl {
            interval = (ttl / 3).max(Duration::from_millis(1));
        }

        let lease = store
            .acquire_serving_lease(&root, operation, &opts.holder, ttl)
            .await?;

        let token = tokio_util::sync::CancellationToken::new();
        let stop = tokio_util::sync::CancellationToken::new();
        let lost_err: Arc<std::sync::Mutex<Option<ErasureError>>> =
            Arc::new(std::sync::Mutex::new(None));

        let hb_store = Arc::clone(&store);
        let hb_lease_id = lease.id.clone();
        let hb_root = root.clone();
        let hb_token = token.clone();
        let hb_stop = stop.clone();
        let hb_lost = Arc::clone(&lost_err);

        let hb_handle = tokio::spawn(async move {
            let mut ticker = tokio::time::interval(interval);
            // Skip immediate tick at t=0.
            ticker.tick().await;
            loop {
                tokio::select! {
                    () = hb_stop.cancelled() => return,
                    _ = ticker.tick() => {
                        match hb_store.renew_serving_lease(&hb_lease_id, &hb_root, ttl).await {
                            Ok(_) => {}
                            Err(err) => {
                                let mapped = match err {
                                    ErasureError::RootFenced(m) => ErasureError::RootFenced(m),
                                    other => ErasureError::LeaseLost(other.to_string()),
                                };
                                if let Ok(mut guard) = hb_lost.lock() {
                                    if guard.is_none() {
                                        *guard = Some(mapped);
                                    }
                                }
                                hb_token.cancel();
                                return;
                            }
                        }
                    }
                }
            }
        });

        Ok(Self {
            store,
            lease,
            root,
            token,
            stop,
            lost_err,
            hb_handle: Some(hb_handle),
            released: false,
        })
    }

    /// Returns the acquired lease record.
    #[must_use]
    pub fn lease(&self) -> &ServingWriteLease {
        &self.lease
    }

    /// Returns a `CancellationToken` cancelled immediately if heartbeat loses the lease.
    #[must_use]
    pub fn cancellation_token(&self) -> tokio_util::sync::CancellationToken {
        self.token.clone()
    }

    /// Returns true if the background heartbeat lost the lease.
    #[must_use]
    pub fn is_lost(&self) -> bool {
        self.lost_err.lock().map(|g| g.is_some()).unwrap_or(false)
    }

    /// Verifies that this lease is still alive and the root is not fenced.
    pub async fn verify(&self) -> Result<(), ErasureError> {
        if let Ok(guard) = self.lost_err.lock() {
            if let Some(err) = guard.as_ref() {
                return Err(err.clone());
            }
        }
        let alive = self
            .store
            .is_serving_lease_alive(&self.lease.id, &self.root)
            .await?;
        if !alive {
            let err = ErasureError::LeaseLost("serving-write lease lost or root fenced".into());
            if let Ok(mut guard) = self.lost_err.lock() {
                if guard.is_none() {
                    *guard = Some(err.clone());
                }
            }
            self.token.cancel();
            return Err(err);
        }
        Ok(())
    }

    /// Protects an external side effect: verifies lease before I/O, races the
    /// future against `CancellationToken` lease loss, verifies post-condition,
    /// and releases the lease on finish.
    pub async fn protect<T, F, Fut>(mut self, f: F) -> Result<T, ErasureError>
    where
        F: FnOnce(tokio_util::sync::CancellationToken) -> Fut,
        Fut: Future<Output = Result<T, ErasureError>>,
    {
        if let Err(err) = self.verify().await {
            let _ = self.release().await;
            return Err(err);
        }

        let child_token = self.token.clone();
        let fut = f(child_token);
        let outcome = tokio::select! {
            res = fut => res,
            () = self.token.cancelled() => {
                let err = self
                    .lost_err
                    .lock()
                    .ok()
                    .and_then(|g| g.clone())
                    .unwrap_or_else(|| ErasureError::LeaseLost("serving-write lease lost".into()));
                Err(err)
            }
        };

        let final_result = match outcome {
            Ok(val) => match self.verify().await {
                Ok(()) => Ok(val),
                Err(err) => Err(err),
            },
            Err(err) => Err(err),
        };
        let _ = self.release().await;
        final_result
    }

    /// Stops the background heartbeat and releases the lease row.
    pub async fn release(&mut self) -> Result<(), ErasureError> {
        if self.released {
            return Ok(());
        }
        self.released = true;
        self.stop.cancel();
        if let Some(handle) = self.hb_handle.take() {
            let _ = handle.await;
        }
        self.store.release_serving_lease(&self.lease.id).await
    }
}

#[cfg(feature = "server")]
impl Drop for ServingWriteGuard {
    fn drop(&mut self) {
        self.stop.cancel();
        if !self.released {
            self.released = true;
            let store = Arc::clone(&self.store);
            let lease_id = self.lease.id.clone();
            if let Ok(handle) = tokio::runtime::Handle::try_current() {
                handle.spawn(async move {
                    let _ = store.release_serving_lease(&lease_id).await;
                });
            }
        }
    }
}

/// Convenience helper mirroring Go `AcquireServingWrite` and TS `acquireServingWrite`.
#[cfg(feature = "server")]
pub async fn acquire_serving_write(
    store: Arc<dyn LeaseStore>,
    root: RootRef,
    operation: &str,
    opts: GuardOptions,
) -> Result<ServingWriteGuard, ErasureError> {
    ServingWriteGuard::acquire(store, root, operation, opts).await
}

/// Wraps a `Bucket` so mutating calls (`put`, `delete`, and `signed_url` for `PUT`)
/// acquire a heartbeated `ServingWriteGuard` before external object I/O (#926).
#[cfg(feature = "server")]
pub struct GuardedBucket {
    base: Arc<dyn crate::bucket::Bucket>,
    store: Arc<dyn LeaseStore>,
    root: RootRef,
    opts: GuardOptions,
}

#[cfg(feature = "server")]
impl GuardedBucket {
    #[must_use]
    pub fn new(
        base: Arc<dyn crate::bucket::Bucket>,
        store: Arc<dyn LeaseStore>,
        root: RootRef,
        opts: GuardOptions,
    ) -> Self {
        Self {
            base,
            store,
            root,
            opts,
        }
    }
}

#[cfg(feature = "server")]
#[async_trait]
impl crate::bucket::Bucket for GuardedBucket {
    fn name(&self) -> &str {
        self.base.name()
    }

    async fn put(
        &self,
        name: &str,
        body: crate::bucket::Body,
        options: crate::bucket::PutOptions,
    ) -> Result<crate::bucket::PutResult, crate::bucket::BucketError> {
        let guard = acquire_serving_write(
            Arc::clone(&self.store),
            self.root.clone(),
            &format!("bucket.put:{name}"),
            self.opts.clone(),
        )
        .await
        .map_err(|e| crate::bucket::BucketError::failed(self.base.name(), "put", e))?;
        let base = Arc::clone(&self.base);
        let bucket_name = self.base.name().to_owned();
        let obj = name.to_owned();
        guard
            .protect(|_tok| async move {
                base.put(&obj, body, options)
                    .await
                    .map_err(|e| ErasureError::Store(e.to_string()))
            })
            .await
            .map_err(|e| crate::bucket::BucketError::failed(&bucket_name, "put", e))
    }

    async fn head(
        &self,
        name: &str,
    ) -> Result<Option<crate::bucket::Object>, crate::bucket::BucketError> {
        self.base.head(name).await
    }

    async fn get(&self, name: &str) -> Result<crate::bucket::Reader, crate::bucket::BucketError> {
        self.base.get(name).await
    }

    async fn delete(&self, name: &str) -> Result<(), crate::bucket::BucketError> {
        let guard = acquire_serving_write(
            Arc::clone(&self.store),
            self.root.clone(),
            &format!("bucket.delete:{name}"),
            self.opts.clone(),
        )
        .await
        .map_err(|e| crate::bucket::BucketError::failed(self.base.name(), "delete", e))?;
        let base = Arc::clone(&self.base);
        let bucket_name = self.base.name().to_owned();
        let obj = name.to_owned();
        guard
            .protect(|_tok| async move {
                base.delete(&obj)
                    .await
                    .map_err(|e| ErasureError::Store(e.to_string()))
            })
            .await
            .map_err(|e| crate::bucket::BucketError::failed(&bucket_name, "delete", e))
    }

    async fn list(
        &self,
        options: crate::bucket::ListOptions,
    ) -> Result<crate::bucket::Page, crate::bucket::BucketError> {
        self.base.list(options).await
    }

    async fn signed_url(
        &self,
        name: &str,
        options: crate::bucket::SignedUrlOptions,
    ) -> Result<String, crate::bucket::BucketError> {
        if options.method == crate::bucket::SignedUrlMethod::Put {
            let guard = acquire_serving_write(
                Arc::clone(&self.store),
                self.root.clone(),
                &format!("bucket.signed_put:{name}"),
                self.opts.clone(),
            )
            .await
            .map_err(|e| crate::bucket::BucketError::failed(self.base.name(), "signed_url", e))?;
            let base = Arc::clone(&self.base);
            let bucket_name = self.base.name().to_owned();
            let obj = name.to_owned();
            return guard
                .protect(|_tok| async move {
                    base.signed_url(&obj, options)
                        .await
                        .map_err(|e| ErasureError::Store(e.to_string()))
                })
                .await
                .map_err(|e| crate::bucket::BucketError::failed(&bucket_name, "signed_url", e));
        }
        self.base.signed_url(name, options).await
    }
}

/// Result of one executor step.
#[derive(Clone, Debug)]
pub struct StepResult {
    pub request: ErasureRequest,
    pub advanced: bool,
    pub waiting_drain: bool,
    pub active_leases: u64,
    pub waiting_settle: bool,
}

type AfterChunkHook = Arc<dyn Fn(&ManifestChunk) -> Result<(), ErasureError> + Send + Sync>;

/// Crash-resumable, generation-fenced staged cross-store erasure executor (#926).
pub struct ErasureExecutor<S: DeletionStore> {
    store: Arc<S>,
    roots: BTreeMap<String, RootConfig>,
    objects: Option<Arc<dyn ObjectPurger>>,
    search: Option<Arc<dyn SearchPurger>>,
    memory: Option<Arc<dyn MemoryStorePurger>>,
    holder: String,
    work_lease_ttl: Duration,
    after_chunk: Option<AfterChunkHook>,
}

impl<S: DeletionStore> ErasureExecutor<S> {
    pub fn new(store: Arc<S>, roots: Vec<RootConfig>) -> Self {
        let map = roots
            .into_iter()
            .map(|r| (r.root_type.clone(), r))
            .collect();
        Self {
            store,
            roots: map,
            objects: None,
            search: None,
            memory: None,
            holder: format!("executor:{}", uuid::Uuid::new_v4()),
            work_lease_ttl: DEFAULT_WORK_LEASE_TTL,
            after_chunk: None,
        }
    }

    #[must_use]
    pub fn with_object_purger(mut self, p: Arc<dyn ObjectPurger>) -> Self {
        self.objects = Some(p);
        self
    }

    #[must_use]
    pub fn with_search_purger(mut self, p: Arc<dyn SearchPurger>) -> Self {
        self.search = Some(p);
        self
    }

    #[must_use]
    pub fn with_memory_store_purger(mut self, p: Arc<dyn MemoryStorePurger>) -> Self {
        self.memory = Some(p);
        self
    }

    #[must_use]
    pub fn with_holder(mut self, holder: impl Into<String>) -> Self {
        self.holder = holder.into();
        self
    }

    #[must_use]
    pub fn with_after_chunk_hook<F>(mut self, hook: F) -> Self
    where
        F: Fn(&ManifestChunk) -> Result<(), ErasureError> + Send + Sync + 'static,
    {
        self.after_chunk = Some(Arc::new(hook));
        self
    }

    pub async fn submit(
        &self,
        request_id: &str,
        root: &RootRef,
        requested_by: Option<&str>,
        mediating_actor: Option<&str>,
    ) -> Result<(ErasureRequest, bool), ErasureError> {
        if !self.roots.contains_key(&root.root_type) {
            return Err(ErasureError::Conflict(format!(
                "unknown erasure root type {}",
                root.root_type
            )));
        }
        let id = if request_id.is_empty() {
            uuid::Uuid::new_v4().to_string()
        } else {
            request_id.to_owned()
        };
        self.store
            .submit_request(&id, root, requested_by, mediating_actor)
            .await
    }

    pub async fn status(&self, request_id: &str) -> Result<ErasureRequest, ErasureError> {
        self.store.get_request(request_id).await
    }

    pub async fn inventory(&self, request_id: &str) -> Result<ErasureInventory, ErasureError> {
        let req = self.store.get_request(request_id).await?;
        let chunks = self.store.list_manifest_chunks(request_id).await?;
        Ok(ErasureInventory {
            request_id: req.id,
            root_type: req.root_type,
            root_id: req.root_id,
            stage: req.stage,
            inventory_digest: req.inventory_digest,
            chunks,
        })
    }

    pub async fn approve(
        &self,
        request_id: &str,
        digest: &str,
        approved_by: Option<&str>,
    ) -> Result<ErasureRequest, ErasureError> {
        self.store
            .approve_request(request_id, digest, approved_by)
            .await
    }

    pub async fn abort(&self, request_id: &str) -> Result<ErasureRequest, ErasureError> {
        self.store.abort_request(request_id).await
    }

    pub async fn step(&self, request_id: &str) -> Result<StepResult, ErasureError> {
        let initial = self.store.get_request(request_id).await?;
        if matches!(initial.stage, ErasureStage::Deleted | ErasureStage::Aborted) {
            return Ok(StepResult {
                request: initial,
                advanced: false,
                waiting_drain: false,
                active_leases: 0,
                waiting_settle: false,
            });
        }
        let cfg = self
            .roots
            .get(&initial.root_type)
            .ok_or_else(|| ErasureError::Conflict(format!("unknown root {}", initial.root_type)))?
            .clone();

        let lease = self
            .store
            .claim_work_lease(request_id, &self.holder, self.work_lease_ttl)
            .await?;
        let req = self.store.get_request(request_id).await?;

        match req.stage {
            ErasureStage::Submitted => self.step_inventory(&lease, &req, &cfg).await,
            ErasureStage::Inventoried => {
                if cfg.approval == ErasureApproval::OwnerAutomatic {
                    if let Some(ref digest) = req.inventory_digest {
                        let approved = self
                            .store
                            .approve_request(&req.id, digest, req.requested_by.as_deref())
                            .await?;
                        return Ok(StepResult {
                            request: approved,
                            advanced: true,
                            waiting_drain: false,
                            active_leases: 0,
                            waiting_settle: false,
                        });
                    }
                }
                Ok(StepResult {
                    request: req,
                    advanced: false,
                    waiting_drain: false,
                    active_leases: 0,
                    waiting_settle: false,
                })
            }
            ErasureStage::Approved => {
                let fenced = self
                    .store
                    .transition_stage(
                        &lease,
                        ErasureStage::Approved,
                        ErasureStage::Fenced,
                        None,
                        None,
                    )
                    .await?;
                Ok(StepResult {
                    request: fenced,
                    advanced: true,
                    waiting_drain: false,
                    active_leases: 0,
                    waiting_settle: false,
                })
            }
            ErasureStage::Fenced => self.step_drain(&lease, &req).await,
            ErasureStage::Drained => {
                let purging = self
                    .store
                    .transition_stage(
                        &lease,
                        ErasureStage::Drained,
                        ErasureStage::Purging,
                        None,
                        None,
                    )
                    .await?;
                self.step_purge(&lease, &purging, &cfg).await
            }
            ErasureStage::Purging => self.step_purge(&lease, &req, &cfg).await,
            ErasureStage::Verifying => self.step_verify(&lease, &req, &cfg).await,
            ErasureStage::Deleted | ErasureStage::Aborted => Ok(StepResult {
                request: req,
                advanced: false,
                waiting_drain: false,
                active_leases: 0,
                waiting_settle: false,
            }),
        }
    }

    pub async fn advance_all(&self, request_id: &str) -> Result<StepResult, ErasureError> {
        let mut last = None;
        for _ in 0..32 {
            let res = self.step(request_id).await?;
            let stop = !res.advanced
                || res.waiting_drain
                || res.waiting_settle
                || matches!(
                    res.request.stage,
                    ErasureStage::Deleted | ErasureStage::Aborted | ErasureStage::Inventoried
                );
            last = Some(res);
            if stop {
                break;
            }
        }
        last.ok_or_else(|| ErasureError::Store("advance_all did not run".into()))
    }

    fn bucket_prefix(cfg: &RootConfig, root_id: &str) -> String {
        if cfg.tenant {
            format!("tenants/{root_id}/")
        } else {
            format!("{}/{root_id}/", cfg.root_type.to_lowercase())
        }
    }

    fn memory_prefix(root_id: &str) -> String {
        format!("{root_id}:")
    }

    async fn step_inventory(
        &self,
        lease: &WorkLease,
        req: &ErasureRequest,
        cfg: &RootConfig,
    ) -> Result<StepResult, ErasureError> {
        let root = RootRef {
            root_type: req.root_type.clone(),
            root_id: req.root_id.clone(),
        };
        let chunk_size = normalize_chunk_size(cfg.max_chunk_size);
        let created = now_ms();
        let mut chunks = Vec::new();

        let mut push_key_chunks =
            |kind: ErasureStoreKind, raw_keys: Vec<String>| -> Result<(), ErasureError> {
                let unique: Vec<String> = raw_keys
                    .into_iter()
                    .collect::<BTreeSet<_>>()
                    .into_iter()
                    .collect();
                for (seq, batch) in unique.chunks(chunk_size).enumerate() {
                    let payload = KeysChunkPayload {
                        keys: batch.to_vec(),
                    };
                    let raw = serde_json::to_vec(&payload)
                        .map_err(|e| ErasureError::Store(e.to_string()))?;
                    let val: Value = serde_json::from_slice(&raw)
                        .map_err(|e| ErasureError::Store(e.to_string()))?;
                    chunks.push(ManifestChunk {
                        id: uuid::Uuid::new_v4().to_string(),
                        request_id: req.id.clone(),
                        store_kind: kind,
                        chunk_seq: seq as i64,
                        payload: val,
                        chunk_digest: chunk_digest(kind, seq as i64, &raw),
                        purged_at_ms: None,
                        created_at_ms: created,
                    });
                }
                Ok(())
            };

        if let Some(ref objects) = self.objects {
            let prefix = Self::bucket_prefix(cfg, &req.root_id);
            let keys = objects.list_objects(&root, &prefix).await?;
            push_key_chunks(ErasureStoreKind::Bucket, keys)?;
        }
        if let Some(ref search) = self.search {
            let searchable: Vec<String> = cfg
                .tables
                .iter()
                .filter(|t| t.searchable && !t.retain)
                .map(|t| t.type_name.clone())
                .collect();
            if !searchable.is_empty() {
                let docs = search.list_search_docs(&root, &searchable).await?;
                push_key_chunks(ErasureStoreKind::Search, docs)?;
            }
        }
        if let Some(ref memory) = self.memory {
            let prefix = Self::memory_prefix(&req.root_id);
            let keys = memory.list_keys(&root, &prefix).await?;
            push_key_chunks(ErasureStoreKind::MemoryStore, keys)?;
        }

        let mut db_seq: i64 = 0;
        for table in &cfg.tables {
            let pks: Vec<String> = self
                .store
                .snapshot_table_keys(table, &req.root_id)
                .await?
                .into_iter()
                .collect::<BTreeSet<_>>()
                .into_iter()
                .collect();
            for batch in pks.chunks(chunk_size) {
                let payload = DbChunkPayload {
                    type_name: table.type_name.clone(),
                    table_name: table.table_name.clone(),
                    pk_column: if table.pk_column.is_empty() {
                        "id".to_owned()
                    } else {
                        table.pk_column.clone()
                    },
                    keys: batch.to_vec(),
                    retain: table.retain,
                    clear_column: table.clear_column.clone(),
                    anonymize_cols: table.anonymize_cols.clone(),
                    detach_cols: table.detach_cols.clone(),
                    versioned: table.versioned,
                    history_table: table.history_table.clone(),
                };
                let raw =
                    serde_json::to_vec(&payload).map_err(|e| ErasureError::Store(e.to_string()))?;
                let val: Value =
                    serde_json::from_slice(&raw).map_err(|e| ErasureError::Store(e.to_string()))?;
                chunks.push(ManifestChunk {
                    id: uuid::Uuid::new_v4().to_string(),
                    request_id: req.id.clone(),
                    store_kind: ErasureStoreKind::Db,
                    chunk_seq: db_seq,
                    payload: val,
                    chunk_digest: chunk_digest(ErasureStoreKind::Db, db_seq, &raw),
                    purged_at_ms: None,
                    created_at_ms: created,
                });
                db_seq += 1;
            }
        }

        self.store.write_manifest_chunks(lease, &chunks).await?;
        let persisted = self.store.list_manifest_chunks(&req.id).await?;
        let digest = inventory_digest(&persisted);
        let updated = self
            .store
            .transition_stage(
                lease,
                ErasureStage::Submitted,
                ErasureStage::Inventoried,
                Some(&digest),
                None,
            )
            .await?;

        if cfg.approval == ErasureApproval::OwnerAutomatic {
            let approved = self
                .store
                .approve_request(&updated.id, &digest, updated.requested_by.as_deref())
                .await?;
            return Ok(StepResult {
                request: approved,
                advanced: true,
                waiting_drain: false,
                active_leases: 0,
                waiting_settle: false,
            });
        }
        Ok(StepResult {
            request: updated,
            advanced: true,
            waiting_drain: false,
            active_leases: 0,
            waiting_settle: false,
        })
    }

    async fn step_drain(
        &self,
        lease: &WorkLease,
        req: &ErasureRequest,
    ) -> Result<StepResult, ErasureError> {
        let root = RootRef {
            root_type: req.root_type.clone(),
            root_id: req.root_id.clone(),
        };
        let active = self.store.reap_expired_serving_leases(&root).await?;
        if active > 0 {
            let diag =
                format!("waiting for {active} active serving-write lease(s) to finish or expire");
            let _ = self.store.record_diagnostic(lease, &diag).await;
            let fresh = self.store.get_request(&req.id).await?;
            return Ok(StepResult {
                request: fresh,
                advanced: false,
                waiting_drain: true,
                active_leases: active,
                waiting_settle: false,
            });
        }
        let drained = self
            .store
            .transition_stage(
                lease,
                ErasureStage::Fenced,
                ErasureStage::Drained,
                None,
                None,
            )
            .await?;
        Ok(StepResult {
            request: drained,
            advanced: true,
            waiting_drain: false,
            active_leases: 0,
            waiting_settle: false,
        })
    }

    async fn step_purge(
        &self,
        lease: &WorkLease,
        req: &ErasureRequest,
        cfg: &RootConfig,
    ) -> Result<StepResult, ErasureError> {
        let root = RootRef {
            root_type: req.root_type.clone(),
            root_id: req.root_id.clone(),
        };
        let mut chunks = self.store.list_manifest_chunks(&req.id).await?;
        chunks.sort_by_key(|c| (c.store_kind.sort_order(), c.chunk_seq));

        for ch in &chunks {
            if ch.purged_at_ms.is_some() {
                continue;
            }
            match ch.store_kind {
                ErasureStoreKind::Bucket => {
                    if let Some(ref objects) = self.objects {
                        let p: KeysChunkPayload = serde_json::from_value(ch.payload.clone())
                            .map_err(|e| ErasureError::Store(e.to_string()))?;
                        if !p.keys.is_empty() {
                            objects.delete_objects(&root, &p.keys).await?;
                        }
                    }
                }
                ErasureStoreKind::Search => {
                    if let Some(ref search) = self.search {
                        let p: KeysChunkPayload = serde_json::from_value(ch.payload.clone())
                            .map_err(|e| ErasureError::Store(e.to_string()))?;
                        if !p.keys.is_empty() {
                            search.delete_search_docs(&root, &p.keys).await?;
                        }
                    }
                }
                ErasureStoreKind::MemoryStore => {
                    if let Some(ref memory) = self.memory {
                        let p: KeysChunkPayload = serde_json::from_value(ch.payload.clone())
                            .map_err(|e| ErasureError::Store(e.to_string()))?;
                        if !p.keys.is_empty() {
                            memory.delete_keys(&root, &p.keys).await?;
                        }
                    }
                }
                ErasureStoreKind::Db => {
                    let p: DbChunkPayload = serde_json::from_value(ch.payload.clone())
                        .map_err(|e| ErasureError::Store(e.to_string()))?;
                    if !p.keys.is_empty() {
                        self.store.purge_db_chunk(&p, &cfg.reference_tables).await?;
                    }
                }
            }
            self.store.mark_chunk_purged(lease, &ch.id).await?;
            if let Some(ref hook) = self.after_chunk {
                hook(ch)?;
            }
        }

        let verifying = self
            .store
            .transition_stage(
                lease,
                ErasureStage::Purging,
                ErasureStage::Verifying,
                None,
                None,
            )
            .await?;
        Ok(StepResult {
            request: verifying,
            advanced: true,
            waiting_drain: false,
            active_leases: 0,
            waiting_settle: false,
        })
    }

    async fn step_verify(
        &self,
        lease: &WorkLease,
        req: &ErasureRequest,
        cfg: &RootConfig,
    ) -> Result<StepResult, ErasureError> {
        #[cfg(feature = "server")]
        if cfg.settle_delay_seconds > 0 {
            let settle_until = req
                .updated_at_ms
                .saturating_add(cfg.settle_delay_seconds.saturating_mul(1000));
            let now = now_ms();
            if settle_until > now {
                tokio::time::sleep(Duration::from_millis(settle_until - now)).await;
            }
        }

        let root = RootRef {
            root_type: req.root_type.clone(),
            root_id: req.root_id.clone(),
        };
        let mut stragglers = Vec::new();

        if let Some(ref objects) = self.objects {
            let rem = objects
                .list_objects(&root, &Self::bucket_prefix(cfg, &req.root_id))
                .await?;
            if !rem.is_empty() {
                stragglers.push(format!("bucket:{}", rem.len()));
                objects.delete_objects(&root, &rem).await?;
            }
        }
        if let Some(ref search) = self.search {
            let searchable: Vec<String> = cfg
                .tables
                .iter()
                .filter(|t| t.searchable && !t.retain)
                .map(|t| t.type_name.clone())
                .collect();
            if !searchable.is_empty() {
                let rem = search.list_search_docs(&root, &searchable).await?;
                if !rem.is_empty() {
                    stragglers.push(format!("search:{}", rem.len()));
                    search.delete_search_docs(&root, &rem).await?;
                }
            }
        }
        if let Some(ref memory) = self.memory {
            let rem = memory
                .list_keys(&root, &Self::memory_prefix(&req.root_id))
                .await?;
            if !rem.is_empty() {
                stragglers.push(format!("memoryStore:{}", rem.len()));
                memory.delete_keys(&root, &rem).await?;
            }
        }
        for table in &cfg.tables {
            if let Some(note) = self
                .verify_db_table(table, &req.root_id, &cfg.reference_tables)
                .await?
            {
                stragglers.push(note);
            }
        }

        if !stragglers.is_empty() {
            let diag = format!(
                "verification found stragglers ({}); purged and scheduled retry",
                stragglers.join(", ")
            );
            let _ = self.store.record_diagnostic(lease, &diag).await;
            let fresh = self.store.get_request(&req.id).await?;
            return Ok(StepResult {
                request: fresh,
                advanced: false,
                waiting_drain: false,
                active_leases: 0,
                waiting_settle: true,
            });
        }

        let deleted = self
            .store
            .transition_stage(
                lease,
                ErasureStage::Verifying,
                ErasureStage::Deleted,
                None,
                None,
            )
            .await?;
        Ok(StepResult {
            request: deleted,
            advanced: true,
            waiting_drain: false,
            active_leases: 0,
            waiting_settle: false,
        })
    }

    async fn verify_db_table(
        &self,
        table: &TablePlan,
        root_id: &str,
        reference_tables: &[String],
    ) -> Result<Option<String>, ErasureError> {
        if table.retain {
            return Ok(None);
        }
        let cnt = self
            .store
            .count_remaining_table_rows(table, root_id)
            .await?;
        if cnt == 0 {
            return Ok(None);
        }
        let keys = self.store.snapshot_table_keys(table, root_id).await?;
        if !keys.is_empty() {
            let payload = DbChunkPayload {
                type_name: table.type_name.clone(),
                table_name: table.table_name.clone(),
                pk_column: if table.pk_column.is_empty() {
                    "id".to_owned()
                } else {
                    table.pk_column.clone()
                },
                keys,
                retain: false,
                clear_column: None,
                anonymize_cols: Vec::new(),
                detach_cols: table.detach_cols.clone(),
                versioned: table.versioned,
                history_table: table.history_table.clone(),
            };
            self.store
                .purge_db_chunk(&payload, reference_tables)
                .await?;
        }
        Ok(Some(format!("db.{}:{cnt}", table.table_name)))
    }
}
