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
use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

use crate::auth::Principal;
use crate::error::ApiError;
use crate::moderation::format_rfc3339;
use crate::uuid62::{parse_uuid, uuid_to_base62};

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

    /// Returns true when the request's manifest may be amended, so that one
    /// with no approval waits for another.
    #[must_use]
    pub const fn may_amend(self) -> bool {
        matches!(self, Self::Fenced | Self::Purging | Self::Verifying)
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

/// A hop from a row to its parent: the column that holds the parent's key,
/// and the parent's table and key column (`id` when empty).
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct TableHop {
    pub column: String,
    pub parent_table: String,
    pub parent_pk_column: String,
}

/// Table entry in an `@erasureRoot`'s leaf-to-root `ErasureGraph`.
#[derive(Clone, Debug, Default)]
pub struct TablePlan {
    pub type_name: String,
    pub table_name: String,
    pub pk_column: String,
    /// The hops from the table up to the root; none for the root's own table.
    pub path: Vec<TableHop>,
    pub retain: bool,
    /// The column a retained row lets go of its parent by; the first hop's
    /// unless set.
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

/// Rows of one table of a root that the request's manifest does not list:
/// written after it was frozen.
#[derive(Clone, Debug)]
pub struct LateRows {
    pub table: TablePlan,
    pub keys: Vec<String>,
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

    /// Leaves the request's `updated_at_ms`, which the settle delay is
    /// measured from.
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

    /// How many transactions that were writing one of `tables` when the root
    /// was fenced are still open. Such a write passed the fence, and no
    /// snapshot shows it before it commits. The first call, after the fence
    /// committed, records which they are, so a later writer is not waited
    /// for.
    async fn await_fence_writers(
        &self,
        lease: &WorkLease,
        tables: &[String],
    ) -> Result<u64, ErasureError>;

    /// Adds `chunks` to the frozen manifest of a request in `stage`, binds
    /// the request to `inventory_digest`, and takes back its approval, all in
    /// one transaction.
    async fn amend_manifest(
        &self,
        lease: &WorkLease,
        stage: ErasureStage,
        chunks: &[ManifestChunk],
        inventory_digest: &str,
        diagnostic: &str,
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

    /// Approves an inventoried request; one whose manifest was amended from
    /// `fenced` on is approved again in its stage.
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

    /// Purges the rows of `payload`. It first locks them and looks for rows
    /// of `children`, the tables whose first hop is `payload`'s table, that
    /// still name one of them and that the request's manifest does not list.
    /// When there are any it changes nothing and returns them: a cascade
    /// would erase them unapproved.
    async fn purge_db_chunk(
        &self,
        request_id: &str,
        payload: &DbChunkPayload,
        reference_tables: &[String],
        children: &[TablePlan],
    ) -> Result<Vec<LateRows>, ErasureError>;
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

/// How an implementation finds and deletes what an erased row owns outside
/// its database, which a schema does not say. Without one, that store is
/// left as it is.
#[derive(Clone, Default)]
pub struct ErasureOptions {
    /// Its objects in buckets.
    pub objects: Option<Arc<dyn ObjectPurger>>,
    /// Its documents in a search service. A search index in the database
    /// loses a row's entries with the row.
    pub search: Option<Arc<dyn SearchPurger>>,
    /// Its keys in memory stores.
    pub memory_store: Option<Arc<dyn MemoryStorePurger>>,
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
    /// The transactions a drain waits for: open since before the fence, and
    /// writing a table of the root's.
    pub open_writers: u64,
    /// What was written after the inventory was frozen needs an approval of
    /// its own.
    pub waiting_approval: bool,
}

impl StepResult {
    /// A step that took the request on, to `request`.
    fn advanced(request: ErasureRequest) -> Self {
        Self {
            advanced: true,
            ..Self::stopped(request)
        }
    }

    /// A step that left the request where it was.
    fn stopped(request: ErasureRequest) -> Self {
        Self {
            request,
            advanced: false,
            waiting_drain: false,
            active_leases: 0,
            waiting_settle: false,
            open_writers: 0,
            waiting_approval: false,
        }
    }
}

/// The objects and rows of a root its manifest does not list.
#[derive(Default)]
struct LateItems {
    objects: Vec<String>,
    rows: Vec<LateRows>,
}

impl LateItems {
    fn is_empty(&self) -> bool {
        self.objects.is_empty() && self.rows.is_empty()
    }
}

impl std::fmt::Display for LateItems {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        let objects = Some(self.objects.len()).filter(|n| *n > 0);
        let found: Vec<String> = objects
            .map(|n| format!("bucket:{n}"))
            .into_iter()
            .chain(
                self.rows
                    .iter()
                    .map(|late| format!("db.{}:{}", late.table.table_name, late.keys.len())),
            )
            .collect();
        f.write_str(&found.join(", "))
    }
}

/// The keys a manifest lists: of the objects under `None`, and of each
/// table's rows under its name.
struct ManifestListing(BTreeMap<Option<String>, BTreeSet<String>>);

impl ManifestListing {
    fn of(chunks: &[ManifestChunk]) -> Result<Self, ErasureError> {
        let mut listed: BTreeMap<Option<String>, BTreeSet<String>> = BTreeMap::new();
        for chunk in chunks {
            let (table, keys) = match chunk.store_kind {
                ErasureStoreKind::Bucket => (None, payload_of::<KeysChunkPayload>(chunk)?.keys),
                ErasureStoreKind::Db => {
                    let payload: DbChunkPayload = payload_of(chunk)?;
                    (Some(payload.table_name), payload.keys)
                }
                ErasureStoreKind::Search | ErasureStoreKind::MemoryStore => continue,
            };
            listed.entry(table).or_default().extend(keys);
        }
        Ok(Self(listed))
    }

    /// Parts `keys` into those the manifest lists and the others.
    fn split(&self, table: Option<&str>, keys: Vec<String>) -> (Vec<String>, Vec<String>) {
        let known = self.0.get(&table.map(str::to_owned));
        keys.into_iter()
            .partition(|key| known.is_some_and(|known| known.contains(key)))
    }
}

fn payload_of<T: DeserializeOwned>(chunk: &ManifestChunk) -> Result<T, ErasureError> {
    serde_json::from_value(chunk.payload.clone()).map_err(|e| ErasureError::Store(e.to_string()))
}

fn manifest_chunk(
    request_id: &str,
    kind: ErasureStoreKind,
    seq: i64,
    payload: &impl Serialize,
    created_at_ms: u64,
) -> Result<ManifestChunk, ErasureError> {
    let raw = serde_json::to_vec(payload).map_err(|e| ErasureError::Store(e.to_string()))?;
    Ok(ManifestChunk {
        id: uuid::Uuid::new_v4().to_string(),
        request_id: request_id.to_owned(),
        store_kind: kind,
        chunk_seq: seq,
        payload: serde_json::from_slice(&raw).map_err(|e| ErasureError::Store(e.to_string()))?,
        chunk_digest: chunk_digest(kind, seq, &raw),
        purged_at_ms: None,
        created_at_ms,
    })
}

/// The rows of `table` as a manifest chunk lists them.
fn db_payload(table: &TablePlan, keys: Vec<String>) -> DbChunkPayload {
    DbChunkPayload {
        type_name: table.type_name.clone(),
        table_name: table.table_name.clone(),
        pk_column: if table.pk_column.is_empty() {
            "id".to_owned()
        } else {
            table.pk_column.clone()
        },
        keys,
        retain: table.retain,
        clear_column: table.clear_column.clone().or_else(|| {
            let hop = table.path.first().filter(|_| table.retain)?;
            Some(hop.column.clone())
        }),
        anonymize_cols: table.anonymize_cols.clone(),
        detach_cols: table.detach_cols.clone(),
        versioned: table.versioned,
        history_table: table.history_table.clone(),
    }
}

/// `keys` in order, each once.
fn unique(keys: Vec<String>) -> Vec<String> {
    keys.into_iter()
        .collect::<BTreeSet<_>>()
        .into_iter()
        .collect()
}

/// The tables of `cfg` whose rows name a row of `table_name`.
fn children_of(cfg: &RootConfig, table_name: &str) -> Vec<TablePlan> {
    cfg.tables
        .iter()
        .filter(|table| {
            table
                .path
                .first()
                .is_some_and(|hop| hop.parent_table == table_name)
        })
        .cloned()
        .collect()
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

    /// The executor with the purgers `options` sets.
    #[must_use]
    pub fn with_options(mut self, options: ErasureOptions) -> Self {
        self.objects = options.objects;
        self.search = options.search;
        self.memory = options.memory_store;
        self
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
            return Ok(StepResult::stopped(initial));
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

        if req.stage.may_amend() && req.approved_at_ms.is_none() {
            return self.reapprove(req, &cfg).await;
        }

        match req.stage {
            ErasureStage::Submitted => self.step_inventory(&lease, &req, &cfg).await,
            ErasureStage::Inventoried => {
                if cfg.approval == ErasureApproval::OwnerAutomatic {
                    if let Some(ref digest) = req.inventory_digest {
                        let approved = self
                            .store
                            .approve_request(&req.id, digest, req.requested_by.as_deref())
                            .await?;
                        return Ok(StepResult::advanced(approved));
                    }
                }
                Ok(StepResult::stopped(req))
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
                Ok(StepResult::advanced(fenced))
            }
            ErasureStage::Fenced => self.step_drain(&lease, &req, &cfg).await,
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
            ErasureStage::Deleted | ErasureStage::Aborted => Ok(StepResult::stopped(req)),
        }
    }

    /// Takes a request through the stages that need no approval and wait for
    /// no serving lease or settle delay. It never waits itself: call it again
    /// to go on.
    pub async fn advance_all(&self, request_id: &str) -> Result<StepResult, ErasureError> {
        let mut last = None;
        for _ in 0..32 {
            let res = self.step(request_id).await?;
            let stop = !res.advanced
                || res.waiting_drain
                || res.waiting_settle
                || res.waiting_approval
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
                for (seq, batch) in unique(raw_keys).chunks(chunk_size).enumerate() {
                    let payload = KeysChunkPayload {
                        keys: batch.to_vec(),
                    };
                    chunks.push(manifest_chunk(
                        &req.id, kind, seq as i64, &payload, created,
                    )?);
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
            let pks = unique(self.store.snapshot_table_keys(table, &req.root_id).await?);
            for batch in pks.chunks(chunk_size) {
                let payload = db_payload(table, batch.to_vec());
                let kind = ErasureStoreKind::Db;
                chunks.push(manifest_chunk(&req.id, kind, db_seq, &payload, created)?);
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
            return Ok(StepResult::advanced(approved));
        }
        Ok(StepResult::advanced(updated))
    }

    async fn step_drain(
        &self,
        lease: &WorkLease,
        req: &ErasureRequest,
        cfg: &RootConfig,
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
                waiting_drain: true,
                active_leases: active,
                ..StepResult::stopped(fresh)
            });
        }
        let tables: Vec<String> = cfg.tables.iter().map(|t| t.table_name.clone()).collect();
        let open_writers = self.store.await_fence_writers(lease, &tables).await?;
        if open_writers > 0 {
            let diag = format!(
                "waiting for {open_writers} transaction(s) that were writing when the root was fenced"
            );
            let _ = self.store.record_diagnostic(lease, &diag).await;
            return Ok(StepResult {
                waiting_drain: true,
                open_writers,
                ..StepResult::stopped(self.store.get_request(&req.id).await?)
            });
        }

        // Nothing of the root's is being written any more. What came between
        // the inventory and the fence is not in the manifest the digest
        // covers.
        let chunks = self.store.list_manifest_chunks(&req.id).await?;
        let listing = ManifestListing::of(&chunks)?;
        let mut late = LateItems::default();
        if let Some(ref objects) = self.objects {
            let prefix = Self::bucket_prefix(cfg, &req.root_id);
            let keys = objects.list_objects(&root, &prefix).await?;
            late.objects = listing.split(None, keys).1;
        }
        for table in &cfg.tables {
            let keys = self.store.snapshot_table_keys(table, &req.root_id).await?;
            let (_, keys) = listing.split(Some(&table.table_name), keys);
            if !keys.is_empty() {
                let table = table.clone();
                late.rows.push(LateRows { table, keys });
            }
        }
        if !late.is_empty() {
            return self.amend(lease, req, cfg, &chunks, late).await;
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
        Ok(StepResult::advanced(drained))
    }

    /// Adds `late` to the request's manifest and takes back its approval. The
    /// request stays in its stage, and so the root stays fenced.
    async fn amend(
        &self,
        lease: &WorkLease,
        req: &ErasureRequest,
        cfg: &RootConfig,
        chunks: &[ManifestChunk],
        late: LateItems,
    ) -> Result<StepResult, ErasureError> {
        let chunk_size = normalize_chunk_size(cfg.max_chunk_size);
        let created = now_ms();
        let next = |kind| {
            let of_kind = chunks.iter().filter(|c| c.store_kind == kind);
            of_kind.map(|c| c.chunk_seq + 1).max().unwrap_or(0)
        };
        let diagnostic = format!(
            "written after the inventory was approved ({late}): the new inventory needs an approval"
        );
        let mut added = Vec::new();
        let kind = ErasureStoreKind::Bucket;
        for (seq, batch) in (next(kind)..).zip(unique(late.objects).chunks(chunk_size)) {
            let payload = KeysChunkPayload {
                keys: batch.to_vec(),
            };
            added.push(manifest_chunk(&req.id, kind, seq, &payload, created)?);
        }
        let kind = ErasureStoreKind::Db;
        let mut seq = next(kind);
        for rows in late.rows {
            for batch in unique(rows.keys).chunks(chunk_size) {
                let payload = db_payload(&rows.table, batch.to_vec());
                added.push(manifest_chunk(&req.id, kind, seq, &payload, created)?);
                seq += 1;
            }
        }
        let digest = inventory_digest(&[chunks, &added].concat());
        let amended = self
            .store
            .amend_manifest(lease, req.stage, &added, &digest, &diagnostic)
            .await?;
        self.reapprove(amended, cfg).await
    }

    /// Approves an amended manifest of a root whose approval is automatic,
    /// and otherwise waits for an operator to.
    async fn reapprove(
        &self,
        req: ErasureRequest,
        cfg: &RootConfig,
    ) -> Result<StepResult, ErasureError> {
        match req.inventory_digest.as_deref() {
            Some(digest) if cfg.approval == ErasureApproval::OwnerAutomatic => {
                let by = req.requested_by.as_deref();
                let approved = self.store.approve_request(&req.id, digest, by).await?;
                Ok(StepResult::advanced(approved))
            }
            _ => Ok(StepResult {
                waiting_approval: true,
                ..StepResult::stopped(req)
            }),
        }
    }

    async fn step_purge(
        &self,
        lease: &WorkLease,
        req: &ErasureRequest,
        cfg: &RootConfig,
    ) -> Result<StepResult, ErasureError> {
        if let Some(stopped) = self.purge_manifest(lease, req, cfg).await? {
            return Ok(stopped);
        }
        let (from, to) = (ErasureStage::Purging, ErasureStage::Verifying);
        let verifying = self
            .store
            .transition_stage(lease, from, to, None, None)
            .await?;
        Ok(StepResult::advanced(verifying))
    }

    /// Purges every chunk of the approved manifest not purged yet. Returns a
    /// result when it stopped over rows the manifest does not list.
    async fn purge_manifest(
        &self,
        lease: &WorkLease,
        req: &ErasureRequest,
        cfg: &RootConfig,
    ) -> Result<Option<StepResult>, ErasureError> {
        let root = RootRef {
            root_type: req.root_type.clone(),
            root_id: req.root_id.clone(),
        };
        let mut chunks = self.store.list_manifest_chunks(&req.id).await?;
        // The rows go leaf to root. An amended manifest lists late rows after
        // the root's own chunk, so a row's place is its table's.
        let place = |c: &ManifestChunk| {
            let payload: DbChunkPayload = payload_of(c).ok()?;
            cfg.tables.iter().position(|table| {
                table.table_name == payload.table_name && table.retain == payload.retain
            })
        };
        chunks.sort_by_cached_key(|c| (c.store_kind.sort_order(), place(c), c.chunk_seq));

        for ch in &chunks {
            if ch.purged_at_ms.is_some() {
                continue;
            }
            match ch.store_kind {
                ErasureStoreKind::Bucket => {
                    if let Some(ref objects) = self.objects {
                        let p: KeysChunkPayload = payload_of(ch)?;
                        if !p.keys.is_empty() {
                            objects.delete_objects(&root, &p.keys).await?;
                        }
                    }
                }
                ErasureStoreKind::Search => {
                    if let Some(ref search) = self.search {
                        let p: KeysChunkPayload = payload_of(ch)?;
                        if !p.keys.is_empty() {
                            search.delete_search_docs(&root, &p.keys).await?;
                        }
                    }
                }
                ErasureStoreKind::MemoryStore => {
                    if let Some(ref memory) = self.memory {
                        let p: KeysChunkPayload = payload_of(ch)?;
                        if !p.keys.is_empty() {
                            memory.delete_keys(&root, &p.keys).await?;
                        }
                    }
                }
                ErasureStoreKind::Db => {
                    let p: DbChunkPayload = payload_of(ch)?;
                    if !p.keys.is_empty() {
                        let children = children_of(cfg, &p.table_name);
                        let rows = self
                            .store
                            .purge_db_chunk(&req.id, &p, &cfg.reference_tables, &children)
                            .await?;
                        if !rows.is_empty() {
                            let late = LateItems {
                                rows,
                                ..LateItems::default()
                            };
                            return self.amend(lease, req, cfg, &chunks, late).await.map(Some);
                        }
                    }
                }
            }
            self.store.mark_chunk_purged(lease, &ch.id).await?;
            if let Some(ref hook) = self.after_chunk {
                hook(ch)?;
            }
        }

        Ok(None)
    }

    async fn step_verify(
        &self,
        lease: &WorkLease,
        req: &ErasureRequest,
        cfg: &RootConfig,
    ) -> Result<StepResult, ErasureError> {
        let chunks = self.store.list_manifest_chunks(&req.id).await?;
        let mut req = req.clone();
        if chunks.iter().any(|c| c.purged_at_ms.is_none()) {
            // What the last verification found, approved since.
            if let Some(stopped) = self.purge_manifest(lease, &req, cfg).await? {
                return Ok(stopped);
            }
            let diag = "purged what was approved since; scheduled retry";
            self.store.record_diagnostic(lease, diag).await?;
            req = self.store.get_request(&req.id).await?;
        }

        // The request was last updated when the purge ended, or when a
        // verification last purged stragglers: a lease claim leaves that time.
        let settled = req
            .updated_at_ms
            .saturating_add(cfg.settle_delay_seconds.saturating_mul(1000));
        if now_ms() < settled {
            return Ok(StepResult {
                waiting_settle: true,
                ..StepResult::stopped(req)
            });
        }

        let root = RootRef {
            root_type: req.root_type.clone(),
            root_id: req.root_id.clone(),
        };
        let listing = ManifestListing::of(&chunks)?;
        let mut stragglers = Vec::new();
        let mut late = LateItems::default();

        if let Some(ref objects) = self.objects {
            let rem = objects
                .list_objects(&root, &Self::bucket_prefix(cfg, &req.root_id))
                .await?;
            let (rem, unlisted) = listing.split(None, rem);
            late.objects = unlisted;
            if !rem.is_empty() {
                stragglers.push(format!("bucket:{}", rem.len()));
                objects.delete_objects(&root, &rem).await?;
            }
        }
        // Search documents and memory-store keys are copies, or short-lived:
        // any that is left goes, listed or not, and the diagnostic counts
        // them.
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
        late.rows = self
            .verify_rows(&req, cfg, &listing, &mut stragglers)
            .await?;

        if !late.is_empty() {
            return self.amend(lease, &req, cfg, &chunks, late).await;
        }
        if !stragglers.is_empty() {
            let diag = format!(
                "verification found stragglers ({}); purged and scheduled retry",
                stragglers.join(", ")
            );
            let _ = self.store.record_diagnostic(lease, &diag).await;
            let fresh = self.store.get_request(&req.id).await?;
            return Ok(StepResult {
                waiting_settle: true,
                ..StepResult::stopped(fresh)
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
        Ok(StepResult::advanced(deleted))
    }

    /// Purges again the root's rows that `listing` holds, notes them in
    /// `stragglers`, and returns those it does not hold.
    async fn verify_rows(
        &self,
        req: &ErasureRequest,
        cfg: &RootConfig,
        listing: &ManifestListing,
        stragglers: &mut Vec<String>,
    ) -> Result<Vec<LateRows>, ErasureError> {
        let mut late = Vec::new();
        for table in cfg.tables.iter().filter(|table| !table.retain) {
            let keys = self.store.snapshot_table_keys(table, &req.root_id).await?;
            let (listed, keys) = listing.split(Some(&table.table_name), keys);
            if !keys.is_empty() {
                let table = table.clone();
                late.push(LateRows { table, keys });
            }
            if !listed.is_empty() {
                stragglers.push(format!("db.{}:{}", table.table_name, listed.len()));
                let payload = db_payload(table, listed);
                let children = children_of(cfg, &table.table_name);
                let below = self
                    .store
                    .purge_db_chunk(&req.id, &payload, &cfg.reference_tables, &children)
                    .await?;
                late.extend(below);
            }
        }
        Ok(late)
    }
}

/// The service the routes of an API's `@erasureOperations` run through: an
/// [`ErasureExecutor`], whatever its store. Every id it takes or answers is
/// hyphenated, as a database holds it.
#[async_trait]
pub trait ErasureHandler: Send + Sync + 'static {
    async fn submit(
        &self,
        request_id: &str,
        root: &RootRef,
        requested_by: Option<&str>,
        mediating_actor: Option<&str>,
    ) -> Result<ErasureRequest, ErasureError>;
    async fn status(&self, request_id: &str) -> Result<ErasureRequest, ErasureError>;
    async fn inventory(&self, request_id: &str) -> Result<ErasureInventory, ErasureError>;
    async fn approve(
        &self,
        request_id: &str,
        digest: &str,
        approved_by: Option<&str>,
    ) -> Result<ErasureRequest, ErasureError>;
    async fn abort(&self, request_id: &str) -> Result<ErasureRequest, ErasureError>;
    /// Advances a request as far as it can go.
    async fn drain(&self, request_id: &str) -> Result<ErasureRequest, ErasureError>;
}

#[async_trait]
impl<S: DeletionStore + 'static> ErasureHandler for ErasureExecutor<S> {
    async fn submit(
        &self,
        request_id: &str,
        root: &RootRef,
        requested_by: Option<&str>,
        mediating_actor: Option<&str>,
    ) -> Result<ErasureRequest, ErasureError> {
        let submitted = Self::submit(self, request_id, root, requested_by, mediating_actor).await?;
        Ok(submitted.0)
    }

    async fn status(&self, request_id: &str) -> Result<ErasureRequest, ErasureError> {
        Self::status(self, request_id).await
    }

    async fn inventory(&self, request_id: &str) -> Result<ErasureInventory, ErasureError> {
        Self::inventory(self, request_id).await
    }

    async fn approve(
        &self,
        request_id: &str,
        digest: &str,
        approved_by: Option<&str>,
    ) -> Result<ErasureRequest, ErasureError> {
        Self::approve(self, request_id, digest, approved_by).await
    }

    async fn abort(&self, request_id: &str) -> Result<ErasureRequest, ErasureError> {
        Self::abort(self, request_id).await
    }

    async fn drain(&self, request_id: &str) -> Result<ErasureRequest, ErasureError> {
        Ok(self.advance_all(request_id).await?.request)
    }
}

/// One root's `@erasureOperations` set, for the routes that serve it. An id
/// it takes is a UUID in either form, the base62 a request holds or the
/// hyphenated one a database does; an id it answers is base62. An actor
/// whose id is no UUID is not kept, as the columns that name one are. A
/// request of another root is not found: the set's callers may hold a
/// permission that does not reach that root.
pub struct Operations<'a> {
    handler: &'a dyn ErasureHandler,
    root_type: &'a str,
}

/// A submission as a request's body holds it.
#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct SubmitInput {
    request_id: String,
    root_id: String,
    mediating_actor: Option<String>,
}

/// An approval as a request's body holds it.
#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct ApproveInput {
    inventory_digest: String,
}

impl<'a> Operations<'a> {
    #[must_use]
    pub fn new(handler: &'a dyn ErasureHandler, root_type: &'a str) -> Self {
        Self { handler, root_type }
    }

    /// Submits the erasure of the root `input` names, or answers the
    /// request already submitted by its id.
    pub async fn submit<T: DeserializeOwned>(
        &self,
        actor: Option<&Principal>,
        input: &impl Serialize,
    ) -> Result<T, ApiError> {
        let input: SubmitInput = body(input)?;
        let (Some(request), Some(root)) = (stored_id(&input.request_id), stored_id(&input.root_id))
        else {
            return Err(ApiError::bad_request(
                "requestId and rootId are required, each a UUID",
            ));
        };
        let mediating = input
            .mediating_actor
            .map(|id| {
                stored_id(&id).ok_or_else(|| ApiError::bad_request("mediatingActor is a UUID"))
            })
            .transpose()?;
        let root = RootRef {
            root_type: self.root_type.to_owned(),
            root_id: root,
        };
        let submitted = self
            .handler
            .submit(
                &request,
                &root,
                actor_id(actor).as_deref(),
                mediating.as_deref(),
            )
            .await;
        answer(&submitted?)
    }

    /// A request's state.
    pub async fn status<T: DeserializeOwned>(
        &self,
        request: &impl Serialize,
    ) -> Result<T, ApiError> {
        answer(&self.request(request).await?)
    }

    /// A request's frozen manifest.
    pub async fn inventory<T: DeserializeOwned>(
        &self,
        request: &impl Serialize,
    ) -> Result<T, ApiError> {
        let request = self.request(request).await?;
        let inventory = self.handler.inventory(&request.id).await?;
        let chunks: Vec<Value> = inventory
            .chunks
            .iter()
            .map(|chunk| {
                json!({
                    "id": wire_id(&chunk.id),
                    "storeKind": chunk.store_kind,
                    "chunkSeq": chunk.chunk_seq,
                    "payload": chunk.payload,
                    "chunkDigest": chunk.chunk_digest,
                    "purgedAt": chunk.purged_at_ms.map(wire_time),
                })
            })
            .collect();
        typed(json!({
            "requestId": wire_id(&inventory.request_id),
            "rootType": inventory.root_type,
            "rootId": wire_id(&inventory.root_id),
            "stage": inventory.stage,
            "inventoryDigest": inventory.inventory_digest,
            "chunks": chunks,
        }))
    }

    /// Approves the inventory whose digest `input` names, as `actor`.
    pub async fn approve<T: DeserializeOwned>(
        &self,
        actor: Option<&Principal>,
        request: &impl Serialize,
        input: &impl Serialize,
    ) -> Result<T, ApiError> {
        let input: ApproveInput = body(input)?;
        if input.inventory_digest.is_empty() {
            return Err(ApiError::bad_request("inventoryDigest is required"));
        }
        let request = self.request(request).await?;
        let approved = self
            .handler
            .approve(
                &request.id,
                &input.inventory_digest,
                actor_id(actor).as_deref(),
            )
            .await;
        answer(&approved?)
    }

    /// Aborts a request that has not drained.
    pub async fn abort<T: DeserializeOwned>(
        &self,
        request: &impl Serialize,
    ) -> Result<T, ApiError> {
        let request = self.request(request).await?;
        answer(&self.handler.abort(&request.id).await?)
    }

    /// Advances a request as far as it can go.
    pub async fn drain<T: DeserializeOwned>(
        &self,
        request: &impl Serialize,
    ) -> Result<T, ApiError> {
        let request = self.request(request).await?;
        answer(&self.handler.drain(&request.id).await?)
    }

    /// The request `id` names, not found for one of another root.
    async fn request(&self, id: &impl Serialize) -> Result<ErasureRequest, ApiError> {
        let id: String = body(id)?;
        let not_found = || ApiError::not_found(format!("erasure request {id} not found"));
        let request = self
            .handler
            .status(&stored_id(&id).ok_or_else(not_found)?)
            .await?;
        if request.root_type != self.root_type {
            return Err(not_found());
        }
        Ok(request)
    }
}

/// What a generated type writes on the wire, read as this module's.
fn body<T: DeserializeOwned>(value: &impl Serialize) -> Result<T, ApiError> {
    serde_json::to_value(value)
        .and_then(serde_json::from_value)
        .map_err(|err| ApiError::bad_request(format!("erasure argument: {err}")))
}

/// A wire value in the generated API's type.
fn typed<T: DeserializeOwned>(value: Value) -> Result<T, ApiError> {
    serde_json::from_value(value)
        .map_err(|err| ApiError::internal(format!("erasure answer: {err}")))
}

/// A request as its routes answer it: the store's lease on it stays the
/// store's.
fn answer<T: DeserializeOwned>(request: &ErasureRequest) -> Result<T, ApiError> {
    let id = |id: &Option<String>| id.as_deref().map(wire_id);
    typed(json!({
        "id": wire_id(&request.id),
        "rootType": request.root_type,
        "rootId": wire_id(&request.root_id),
        "stage": request.stage,
        "requestedBy": id(&request.requested_by),
        "mediatingActor": id(&request.mediating_actor),
        "inventoryDigest": request.inventory_digest,
        "approvedBy": id(&request.approved_by),
        "approvedAt": request.approved_at_ms.map(wire_time),
        "diagnostic": request.diagnostic,
        "createdAt": wire_time(request.created_at_ms),
        "updatedAt": wire_time(request.updated_at_ms),
        "abortedAt": request.aborted_at_ms.map(wire_time),
        "completedAt": request.completed_at_ms.map(wire_time),
    }))
}

/// A UUID in either of its forms as a database holds it, hyphenated.
fn stored_id(id: &str) -> Option<String> {
    parse_uuid(id).map(|uuid| uuid.to_string())
}

fn actor_id(actor: Option<&Principal>) -> Option<String> {
    stored_id(&actor?.subject)
}

/// An id of the store's as the wire holds a UUID, in base62.
fn wire_id(id: &str) -> String {
    uuid::Uuid::parse_str(id).map_or_else(|_| id.to_owned(), uuid_to_base62)
}

fn wire_time(ms: u64) -> String {
    format_rfc3339(UNIX_EPOCH + Duration::from_millis(ms))
}

#[cfg(feature = "postgres")]
pub mod postgres {
    //! The erasure executor's [`DeletionStore`] on Postgres, with the statements of the Go
    //! runtime's `PostgresStore`, on the tables sqlgen writes for a
    //! schema's `@erasure` classes. It acts as the system, so an erasure
    //! reaches every tenant's rows its root owns.
    //!
    //! An id it takes for a UUID column is hyphenated, as the column holds
    //! it, and so are the ids it answers; [`super::Operations`] converts at
    //! the route.

    use std::time::{Duration, SystemTime, UNIX_EPOCH};

    use async_trait::async_trait;
    use deadpool_postgres::{Client, Pool, Transaction};
    use tokio_postgres::types::ToSql;
    use tokio_postgres::Row;

    use super::{
        is_root_fenced_message, now_ms, DbChunkPayload, DeletionStore, ErasureError,
        ErasureRequest, ErasureStage, ErasureStoreKind, LateRows, LeaseStore, ManifestChunk,
        RootRef, ServingWriteLease, TablePlan, WorkLease,
    };
    use crate::moderation::{format_rfc3339, quote_ident};
    use crate::orm::postgres::failure;
    use crate::queue::codec::Text;

    /// The SQL tables a database keeps its erasures in: its `@erasure`
    /// classes'.
    #[derive(Clone, Debug)]
    pub struct ErasureTables {
        pub requests: String,
        pub manifests: String,
        pub serving_leases: String,
    }

    /// The erasure executor's store over a pool of connections.
    pub struct PostgresErasureStore {
        pool: Pool,
        sql: Statements,
    }

    // The service tables are fixed for this store. Keep their SQL here,
    // independent of the physical connection that caches the prepared
    // statement. Per-root table and column names come from the erasure
    // plan later, so those statements are built when that plan runs.
    struct Statements {
        manifests: String,
        insert_chunk: String,
        insert_if_absent: String,
        find: String,
        fenced: String,
        acquire_serving_lease: String,
        renew_serving_lease: String,
        release_serving_lease: String,
        is_serving_lease_alive: String,
        reap_leases: String,
        count_leases: String,
        submit_request: String,
        claim_work_lease: String,
        transition_stage: String,
        write_manifest_chunks: String,
        amend_manifest: String,
        read_fence_writers: String,
        record_fence_writers: String,
        list_manifest_chunks: String,
        mark_chunk_purged: String,
        record_diagnostic: String,
        approve_request: String,
        abort_request: String,
    }

    impl Statements {
        fn new(tables: &ErasureTables) -> Self {
            let requests = quote_ident(&tables.requests);
            let manifests = quote_ident(&tables.manifests);
            let serving_leases = quote_ident(&tables.serving_leases);
            let insert_chunk = format!(
                "INSERT INTO {manifests} \
                 (id, request_id, store_kind, chunk_seq, payload, chunk_digest, created_at) \
                 VALUES ($1::uuid, $2::uuid, $3, $4, $5::jsonb, $6, $7::timestamptz)"
            );
            Self {
                insert_if_absent: format!("{insert_chunk} ON CONFLICT (request_id, store_kind, chunk_seq) DO NOTHING"),
                insert_chunk,
                find: format!(
                    "SELECT {REQUEST_COLUMNS} FROM {requests} WHERE id = $1::uuid"
                ),
                fenced: format!(
                    "SELECT 1 FROM {requests} WHERE root_type = $1 AND root_id = $2::uuid \
                     AND stage IN ('fenced', 'drained', 'purging', 'verifying') LIMIT 1"
                ),
                acquire_serving_lease: format!(
                    "INSERT INTO {serving_leases} (id, root_type, root_id, operation, holder, expires_at, created_at) \
                     VALUES ($1::uuid, $2, $3::uuid, $4, $5, $6::timestamptz, $7::timestamptz)"
                ),
                renew_serving_lease: format!(
                    "UPDATE {serving_leases} SET expires_at = $1::timestamptz \
                     WHERE id = $2::uuid AND released_at IS NULL AND expires_at > $3::timestamptz"
                ),
                release_serving_lease: format!(
                    "UPDATE {serving_leases} SET released_at = $1::timestamptz \
                     WHERE id = $2::uuid AND released_at IS NULL"
                ),
                is_serving_lease_alive: format!(
                    "SELECT 1 FROM {serving_leases} \
                     WHERE id = $1::uuid AND released_at IS NULL AND expires_at > $2::timestamptz"
                ),
                reap_leases: format!(
                    "UPDATE {serving_leases} SET released_at = $1::timestamptz \
                     WHERE root_type = $2 AND root_id = $3::uuid \
                     AND released_at IS NULL AND expires_at <= $1::timestamptz"
                ),
                count_leases: format!(
                    "SELECT count(*) FROM {serving_leases} WHERE root_type = $2 AND root_id = $3::uuid \
                     AND released_at IS NULL AND expires_at > $1::timestamptz"
                ),
                submit_request: format!(
                    "INSERT INTO {requests} (id, root_type, root_id, stage, requested_by, mediating_actor, \
                     lease_generation, created_at, updated_at) \
                     VALUES ($1::uuid, $2, $3::uuid, 'submitted', $4::uuid, $5::uuid, 0, \
                     $6::timestamptz, $6::timestamptz) \
                     ON CONFLICT DO NOTHING RETURNING {REQUEST_COLUMNS}"
                ),
                claim_work_lease: format!(
                    "UPDATE {requests} SET lease_holder = $1, lease_generation = lease_generation + 1, \
                     lease_expires_at = $2::timestamptz \
                     WHERE id = $4::uuid AND (lease_expires_at IS NULL \
                     OR lease_expires_at <= $3::timestamptz OR lease_holder = $1) \
                     RETURNING lease_generation::bigint"
                ),
                transition_stage: format!(
                    "UPDATE {requests} SET stage = $1, inventory_digest = COALESCE($2, inventory_digest), \
                     diagnostic = COALESCE($3, diagnostic), \
                     completed_at = COALESCE($4::timestamptz, completed_at), \
                     updated_at = $5::timestamptz \
                     WHERE id = $6::uuid AND stage = $7 AND lease_generation = $8 \
                     RETURNING {REQUEST_COLUMNS}"
                ),
                write_manifest_chunks: format!(
                    "SELECT 1 FROM {requests} WHERE id = $1::uuid AND lease_generation = $2"
                ),
                amend_manifest: format!(
                    "UPDATE {requests} SET inventory_digest = $1, approved_by = NULL, approved_at = NULL, \
                     diagnostic = $2, updated_at = $3::timestamptz \
                     WHERE id = $4::uuid AND stage = $5 AND lease_generation = $6 \
                     RETURNING {REQUEST_COLUMNS}"
                ),
                read_fence_writers: format!(
                    "SELECT fence_writers::text FROM {requests} WHERE id = $1::uuid AND lease_generation = $2"
                ),
                record_fence_writers: format!(
                    "UPDATE {requests} SET fence_writers = $1 WHERE id = $2::uuid AND lease_generation = $3"
                ),
                list_manifest_chunks: format!(
                    "SELECT id::text, request_id::text, store_kind::text, chunk_seq::bigint, \
                     payload::text, chunk_digest::text, purged_at, created_at \
                     FROM {manifests} WHERE request_id = $1::uuid"
                ),
                mark_chunk_purged: format!(
                    "UPDATE {manifests} m SET purged_at = $1::timestamptz FROM {requests} r \
                     WHERE m.id = $2::uuid AND m.request_id = r.id AND r.id = $3::uuid \
                     AND r.lease_generation = $4 RETURNING m.id::text"
                ),
                record_diagnostic: format!(
                    "UPDATE {requests} SET diagnostic = $1, updated_at = $2::timestamptz \
                     WHERE id = $3::uuid AND lease_generation = $4"
                ),
                approve_request: format!(
                    "UPDATE {requests} SET \
                     stage = CASE stage WHEN 'inventoried' THEN 'approved' ELSE stage END, \
                     diagnostic = CASE stage WHEN 'inventoried' THEN diagnostic END, \
                     approved_by = $1::uuid, \
                     approved_at = $2::timestamptz, updated_at = $2::timestamptz \
                     WHERE id = $3::uuid \
                     AND stage IN ('inventoried', 'fenced', 'purging', 'verifying') \
                     AND approved_at IS NULL AND inventory_digest = $4 \
                     RETURNING {REQUEST_COLUMNS}"
                ),
                abort_request: format!(
                    "UPDATE {requests} SET stage = 'aborted', aborted_at = $1::timestamptz, \
                     updated_at = $1::timestamptz WHERE id = $2::uuid \
                     AND stage IN ('submitted', 'inventoried', 'approved', 'fenced') \
                     RETURNING {REQUEST_COLUMNS}"
                ),
                manifests,
            }
        }
    }

    async fn cached(
        tx: &Transaction<'_>,
        sql: &str,
    ) -> Result<tokio_postgres::Statement, ErasureError> {
        tx.prepare_cached(sql)
            .await
            .map_err(failed("prepare an erasure statement"))
    }

    const REQUEST_COLUMNS: &str = "id::text, root_type::text, root_id::text, stage::text, \
         requested_by::text, mediating_actor::text, inventory_digest::text, approved_by::text, \
         approved_at, lease_holder::text, lease_generation::bigint, lease_expires_at, \
         diagnostic::text, created_at, updated_at, aborted_at, completed_at";

    type Params<'a> = &'a [&'a (dyn ToSql + Sync)];

    fn failed(doing: &str) -> impl Fn(tokio_postgres::Error) -> ErasureError + '_ {
        move |err| {
            // A write to a fenced root's rows, which its triggers refuse.
            if err.as_db_error().is_some_and(|refused| {
                is_root_fenced_message(refused.code().code())
                    || is_root_fenced_message(refused.message())
            }) {
                return root_fenced();
            }
            ErasureError::Store(failure(doing, &err).to_string())
        }
    }

    fn root_fenced() -> ErasureError {
        ErasureError::RootFenced("root is fenced for erasure".to_owned())
    }

    fn lease_lost() -> ErasureError {
        ErasureError::WorkLeaseLost("executor work lease lost to another generation".to_owned())
    }

    fn root_taken() -> ErasureError {
        ErasureError::Conflict("another erasure request is active for this root".to_owned())
    }

    fn time(ms: u64) -> Text {
        Text::of(format_rfc3339(UNIX_EPOCH + Duration::from_millis(ms)))
    }

    fn optional(value: Option<&str>) -> Text {
        Text(value.map(str::to_owned))
    }

    fn millis(at: SystemTime) -> u64 {
        at.duration_since(UNIX_EPOCH)
            .ok()
            .and_then(|since| u64::try_from(since.as_millis()).ok())
            .unwrap_or(0)
    }

    fn column<'r, T: tokio_postgres::types::FromSql<'r>>(
        row: &'r Row,
        index: usize,
    ) -> Result<T, ErasureError> {
        row.try_get(index)
            .map_err(|err| ErasureError::Store(format!("read an erasure's row: {err}")))
    }

    fn optional_millis(row: &Row, index: usize) -> Result<Option<u64>, ErasureError> {
        Ok(column::<Option<SystemTime>>(row, index)?.map(millis))
    }

    /// A stage or store kind as the wire and the database both write it.
    fn named<T: serde::de::DeserializeOwned>(name: String) -> Result<T, ErasureError> {
        serde_json::from_value(serde_json::Value::String(name))
            .map_err(|err| ErasureError::Store(format!("read an erasure's row: {err}")))
    }

    fn stage_name(stage: ErasureStage) -> Text {
        Text(
            serde_json::to_value(stage)
                .ok()
                .and_then(|name| name.as_str().map(str::to_owned)),
        )
    }

    fn request_of(row: &Row) -> Result<ErasureRequest, ErasureError> {
        Ok(ErasureRequest {
            id: column(row, 0)?,
            root_type: column(row, 1)?,
            root_id: column(row, 2)?,
            stage: named(column(row, 3)?)?,
            requested_by: column(row, 4)?,
            mediating_actor: column(row, 5)?,
            inventory_digest: column(row, 6)?,
            approved_by: column(row, 7)?,
            approved_at_ms: optional_millis(row, 8)?,
            lease_holder: column(row, 9)?,
            lease_generation: column(row, 10)?,
            lease_expires_at_ms: optional_millis(row, 11)?,
            diagnostic: column(row, 12)?,
            created_at_ms: millis(column(row, 13)?),
            updated_at_ms: millis(column(row, 14)?),
            aborted_at_ms: optional_millis(row, 15)?,
            completed_at_ms: optional_millis(row, 16)?,
        })
    }

    fn key_column(name: &str) -> String {
        quote_ident(if name.is_empty() { "id" } else { name })
    }

    /// The statement that selects `what` of `table`'s rows whose path ends
    /// at the root row `$1`.
    fn rows_of_root(table: &TablePlan, what: &str) -> String {
        let from = format!("SELECT {what} FROM {} t0", quote_ident(&table.table_name));
        let Some((last, hops)) = table.path.split_last() else {
            return format!(
                "{from} WHERE t0.{} = $1::uuid",
                key_column(&table.pk_column)
            );
        };
        let joins: String = hops
            .iter()
            .enumerate()
            .map(|(i, hop)| {
                format!(
                    " JOIN {} t{} ON t{i}.{} = t{}.{}",
                    quote_ident(&hop.parent_table),
                    i + 1,
                    quote_ident(&hop.column),
                    i + 1,
                    key_column(&hop.parent_pk_column),
                )
            })
            .collect();
        format!(
            "{from}{joins} WHERE t{}.{} = $1::uuid",
            hops.len(),
            quote_ident(&last.column)
        )
    }

    /// Opens a transaction of the system's, which row-level security holds
    /// to no tenant.
    async fn begin(client: &mut Client) -> Result<Transaction<'_>, ErasureError> {
        let doing = "begin an erasure's transaction";
        let tx = client.transaction().await.map_err(failed(doing))?;
        tx.execute(
            &cached(&tx, "SELECT set_config('app.tenant_bypass', 'on', true)").await?,
            &[],
        )
        .await
        .map_err(failed(doing))?;
        Ok(tx)
    }

    async fn commit(tx: Transaction<'_>) -> Result<(), ErasureError> {
        tx.commit()
            .await
            .map_err(failed("commit an erasure's step"))
    }

    impl PostgresErasureStore {
        #[must_use]
        pub fn new(pool: Pool, tables: &ErasureTables) -> Self {
            Self {
                pool,
                sql: Statements::new(tables),
            }
        }

        async fn connection(&self) -> Result<Client, ErasureError> {
            self.pool
                .get()
                .await
                .map_err(|err| ErasureError::Store(format!("the database is unreachable: {err}")))
        }

        /// Runs one statement in a transaction of its own.
        async fn rows(
            &self,
            doing: &str,
            sql: &str,
            params: Params<'_>,
        ) -> Result<Vec<Row>, ErasureError> {
            let mut client = self.connection().await?;
            let tx = begin(&mut client).await?;
            let rows = tx
                .query(&cached(&tx, sql).await?, params)
                .await
                .map_err(failed(doing))?;
            commit(tx).await?;
            Ok(rows)
        }

        async fn request(
            &self,
            doing: &str,
            sql: &str,
            params: Params<'_>,
        ) -> Result<Option<ErasureRequest>, ErasureError> {
            let rows = self.rows(doing, sql, params).await?;
            rows.first().map(request_of).transpose()
        }

        async fn find(&self, request_id: &str) -> Result<Option<ErasureRequest>, ErasureError> {
            self.request(
                "read an erasure request",
                &self.sql.find,
                &[&Text::of(request_id)],
            )
            .await
        }

        async fn insert_chunks(
            &self,
            tx: &Transaction<'_>,
            lease: &WorkLease,
            chunks: &[ManifestChunk],
            insert: &str,
        ) -> Result<(), ErasureError> {
            if chunks.is_empty() {
                return Ok(());
            }
            let insert = cached(tx, insert).await?;
            for chunk in chunks {
                tx.execute(
                    &insert,
                    &[
                        &Text::of(&chunk.id),
                        &Text::of(&lease.request_id),
                        &Text::of(chunk.store_kind.as_str()),
                        &Text::of(chunk.chunk_seq),
                        &Text::of(&chunk.payload),
                        &chunk.chunk_digest,
                        &time(chunk.created_at_ms),
                    ],
                )
                .await
                .map_err(failed("write an erasure's manifest"))?;
            }
            Ok(())
        }

        /// Locks `payload`'s rows and returns the rows of `children` that name
        /// one of them and that the request's manifest does not list. What it
        /// lists is gone by now, or the purge detaches it.
        async fn late_children(
            &self,
            tx: &Transaction<'_>,
            request_id: &str,
            payload: &DbChunkPayload,
            children: &[TablePlan],
        ) -> Result<Vec<LateRows>, ErasureError> {
            let doing = "look for a root's late rows";
            let (parent, parent_key) = (
                quote_ident(&payload.table_name),
                key_column(&payload.pk_column),
            );
            if !children.is_empty() {
                let sql = format!(
                    "SELECT 1 FROM {parent} WHERE {parent_key}::text = ANY($1::text[]) FOR UPDATE"
                );
                tx.execute(&cached(tx, &sql).await?, &[&payload.keys])
                    .await
                    .map_err(failed(doing))?;
            }
            let mut late = Vec::new();
            for table in children {
                let Some(hop) = table.path.first() else {
                    continue;
                };
                let key = format!("c.{}::text", key_column(&table.pk_column));
                let sql = format!(
                    "SELECT {key} FROM {} c JOIN {parent} p ON c.{} = p.{} \
                     WHERE p.{parent_key}::text = ANY($1::text[]) AND NOT EXISTS (\
                     SELECT 1 FROM {} m WHERE m.request_id = $2::uuid AND m.store_kind = 'db' \
                     AND m.payload->>'tableName' = $3 \
                     AND m.payload->'keys' @> to_jsonb({key})) ORDER BY 1",
                    quote_ident(&table.table_name),
                    quote_ident(&hop.column),
                    key_column(&hop.parent_pk_column),
                    self.sql.manifests
                );
                let params: Params<'_> = &[&payload.keys, &Text::of(request_id), &table.table_name];
                let rows = tx
                    .query(&cached(tx, &sql).await?, params)
                    .await
                    .map_err(failed(doing))?;
                let keys: Vec<String> = rows
                    .iter()
                    .map(|row| column(row, 0))
                    .collect::<Result<_, _>>()?;
                if !keys.is_empty() {
                    let table = table.clone();
                    late.push(LateRows { table, keys });
                }
            }
            Ok(late)
        }

        async fn fenced(&self, tx: &Transaction<'_>, root: &RootRef) -> Result<bool, ErasureError> {
            let row = tx
                .query_opt(
                    &cached(tx, &self.sql.fenced).await?,
                    &[&root.root_type, &Text::of(&root.root_id)],
                )
                .await
                .map_err(failed("read a root's fence"))?;
            Ok(row.is_some())
        }
    }

    #[async_trait]
    impl LeaseStore for PostgresErasureStore {
        async fn acquire_serving_lease(
            &self,
            root: &RootRef,
            operation: &str,
            holder: &str,
            ttl: Duration,
        ) -> Result<ServingWriteLease, ErasureError> {
            let created_at_ms = now_ms();
            let lease = ServingWriteLease {
                id: uuid::Uuid::new_v4().to_string(),
                root_type: root.root_type.clone(),
                root_id: root.root_id.clone(),
                operation: operation.to_owned(),
                holder: holder.to_owned(),
                expires_at_ms: created_at_ms + ttl.as_millis() as u64,
                released_at_ms: None,
                created_at_ms,
            };
            let mut client = self.connection().await?;
            let tx = begin(&mut client).await?;
            if self.fenced(&tx, root).await? {
                return Err(root_fenced());
            }
            tx.execute(
                &cached(&tx, &self.sql.acquire_serving_lease).await?,
                &[
                    &Text::of(&lease.id),
                    &lease.root_type,
                    &Text::of(&lease.root_id),
                    &lease.operation,
                    &lease.holder,
                    &time(lease.expires_at_ms),
                    &time(created_at_ms),
                ],
            )
            .await
            .map_err(failed("acquire a serving lease"))?;
            commit(tx).await?;
            Ok(lease)
        }

        async fn renew_serving_lease(
            &self,
            lease_id: &str,
            root: &RootRef,
            ttl: Duration,
        ) -> Result<u64, ErasureError> {
            let now = now_ms();
            let expires_at_ms = now + ttl.as_millis() as u64;
            let mut client = self.connection().await?;
            let tx = begin(&mut client).await?;
            if self.fenced(&tx, root).await? {
                return Err(root_fenced());
            }
            let renewed = tx
                .execute(
                    &cached(&tx, &self.sql.renew_serving_lease).await?,
                    &[&time(expires_at_ms), &Text::of(lease_id), &time(now)],
                )
                .await
                .map_err(failed("renew a serving lease"))?;
            commit(tx).await?;
            if renewed == 0 {
                return Err(ErasureError::LeaseLost(
                    "serving-write lease expired or was released".to_owned(),
                ));
            }
            Ok(expires_at_ms)
        }

        async fn release_serving_lease(&self, lease_id: &str) -> Result<(), ErasureError> {
            let params: Params<'_> = &[&time(now_ms()), &Text::of(lease_id)];
            self.rows(
                "release a serving lease",
                &self.sql.release_serving_lease,
                params,
            )
            .await?;
            Ok(())
        }

        async fn is_serving_lease_alive(
            &self,
            lease_id: &str,
            root: &RootRef,
        ) -> Result<bool, ErasureError> {
            let mut client = self.connection().await?;
            let tx = begin(&mut client).await?;
            if self.fenced(&tx, root).await? {
                return Ok(false);
            }
            let alive = tx
                .query_opt(
                    &cached(&tx, &self.sql.is_serving_lease_alive).await?,
                    &[&Text::of(lease_id), &time(now_ms())],
                )
                .await
                .map_err(failed("read a serving lease"))?;
            commit(tx).await?;
            Ok(alive.is_some())
        }

        async fn is_root_fenced(&self, root: &RootRef) -> Result<bool, ErasureError> {
            let mut client = self.connection().await?;
            let tx = begin(&mut client).await?;
            let fenced = self.fenced(&tx, root).await?;
            commit(tx).await?;
            Ok(fenced)
        }

        async fn reap_expired_serving_leases(&self, root: &RootRef) -> Result<u64, ErasureError> {
            let now = time(now_ms());
            let root_id = Text::of(&root.root_id);
            let params: Params<'_> = &[&now, &root.root_type, &root_id];
            let doing = "reap a root's serving leases";
            let mut client = self.connection().await?;
            let tx = begin(&mut client).await?;
            tx.execute(&cached(&tx, &self.sql.reap_leases).await?, params)
                .await
                .map_err(failed(doing))?;
            let active = tx
                .query_one(&cached(&tx, &self.sql.count_leases).await?, params)
                .await
                .map_err(failed(doing))?;
            commit(tx).await?;
            Ok(column::<i64>(&active, 0)?.unsigned_abs())
        }
    }

    #[async_trait]
    impl DeletionStore for PostgresErasureStore {
        async fn submit_request(
            &self,
            request_id: &str,
            root: &RootRef,
            requested_by: Option<&str>,
            mediating_actor: Option<&str>,
        ) -> Result<(ErasureRequest, bool), ErasureError> {
            // A request already there is answered when it is the same one;
            // any other holds the root.
            let created = self
                .request(
                    "submit an erasure request",
                    &self.sql.submit_request,
                    &[
                        &Text::of(request_id),
                        &root.root_type,
                        &Text::of(&root.root_id),
                        &optional(requested_by),
                        &optional(mediating_actor),
                        &time(now_ms()),
                    ],
                )
                .await?;
            if let Some(request) = created {
                return Ok((request, true));
            }
            match self.find(request_id).await? {
                Some(request)
                    if request.root_type == root.root_type && request.root_id == root.root_id =>
                {
                    Ok((request, false))
                }
                _ => Err(root_taken()),
            }
        }

        async fn get_request(&self, request_id: &str) -> Result<ErasureRequest, ErasureError> {
            self.find(request_id).await?.ok_or_else(|| {
                ErasureError::NotFound(format!("erasure request {request_id} not found"))
            })
        }

        async fn claim_work_lease(
            &self,
            request_id: &str,
            holder: &str,
            ttl: Duration,
        ) -> Result<WorkLease, ErasureError> {
            let now = now_ms();
            let expires_at_ms = now + ttl.as_millis() as u64;
            let params: Params<'_> = &[
                &holder,
                &time(expires_at_ms),
                &time(now),
                &Text::of(request_id),
            ];
            let rows = self
                .rows("claim an erasure", &self.sql.claim_work_lease, params)
                .await?;
            Ok(WorkLease {
                request_id: request_id.to_owned(),
                holder: holder.to_owned(),
                generation: column(rows.first().ok_or_else(lease_lost)?, 0)?,
                expires_at_ms,
            })
        }

        async fn transition_stage(
            &self,
            lease: &WorkLease,
            from: ErasureStage,
            to: ErasureStage,
            inventory_digest: Option<&str>,
            diagnostic: Option<&str>,
        ) -> Result<ErasureRequest, ErasureError> {
            let now = time(now_ms());
            let completed = match to {
                ErasureStage::Deleted => now.clone(),
                _ => Text(None),
            };
            let params: Params<'_> = &[
                &stage_name(to),
                &optional(inventory_digest),
                &optional(diagnostic),
                &completed,
                &now,
                &Text::of(&lease.request_id),
                &stage_name(from),
                &Text::of(lease.generation),
            ];
            self.request("advance an erasure", &self.sql.transition_stage, params)
                .await?
                .ok_or_else(lease_lost)
        }

        async fn write_manifest_chunks(
            &self,
            lease: &WorkLease,
            chunks: &[ManifestChunk],
        ) -> Result<(), ErasureError> {
            if chunks.is_empty() {
                return Ok(());
            }
            let doing = "write an erasure's manifest";
            let mut client = self.connection().await?;
            let tx = begin(&mut client).await?;
            let request = Text::of(&lease.request_id);
            let holds = tx
                .query_opt(
                    &cached(&tx, &self.sql.write_manifest_chunks).await?,
                    &[&request, &Text::of(lease.generation)],
                )
                .await
                .map_err(failed(doing))?;
            if holds.is_none() {
                return Err(lease_lost());
            }
            self.insert_chunks(&tx, lease, chunks, &self.sql.insert_if_absent)
                .await?;
            commit(tx).await
        }

        async fn amend_manifest(
            &self,
            lease: &WorkLease,
            stage: ErasureStage,
            chunks: &[ManifestChunk],
            inventory_digest: &str,
            diagnostic: &str,
        ) -> Result<ErasureRequest, ErasureError> {
            let mut client = self.connection().await?;
            let tx = begin(&mut client).await?;
            // The update comes first: it holds the request's row, so no
            // executor purges under the approval this takes back.
            let params: Params<'_> = &[
                &inventory_digest,
                &diagnostic,
                &time(now_ms()),
                &Text::of(&lease.request_id),
                &stage_name(stage),
                &Text::of(lease.generation),
            ];
            let row = tx
                .query_opt(&cached(&tx, &self.sql.amend_manifest).await?, params)
                .await
                .map_err(failed("amend an erasure's manifest"))?
                .ok_or_else(lease_lost)?;
            self.insert_chunks(&tx, lease, chunks, &self.sql.insert_chunk)
                .await?;
            commit(tx).await?;
            request_of(&row)
        }

        async fn await_fence_writers(
            &self,
            lease: &WorkLease,
            tables: &[String],
        ) -> Result<u64, ErasureError> {
            let doing = "wait for a root's open writers";
            let mut client = self.connection().await?;
            let tx = begin(&mut client).await?;
            let (request, generation) = (Text::of(&lease.request_id), Text::of(lease.generation));
            let row = tx
                .query_opt(
                    &cached(&tx, &self.sql.read_fence_writers).await?,
                    &[&request, &generation],
                )
                .await
                .map_err(failed(doing))?
                .ok_or_else(lease_lost)?;
            let recorded: Option<String> = column(&row, 0)?;
            if recorded.as_deref() == Some("") {
                return Ok(0);
            }
            // A transaction holds the lock its first write of a table takes
            // until it ends, and takes it before the snapshot its fence check
            // reads: every write that passed the fence and has not committed
            // is among these.
            let sql = "SELECT DISTINCT virtualtransaction FROM pg_locks \
                 WHERE locktype = 'relation' AND granted \
                 AND mode IN ('RowExclusiveLock', 'ShareRowExclusiveLock', 'ExclusiveLock', \
                 'AccessExclusiveLock') \
                 AND database = (SELECT oid FROM pg_database WHERE datname = current_database()) \
                 AND relation IN (SELECT to_regclass(name) FROM unnest($1::text[]) AS name)";
            let names: Vec<String> = tables.iter().map(|name| quote_ident(name)).collect();
            let rows = tx
                .query(&cached(&tx, sql).await?, &[&names])
                .await
                .map_err(failed(doing))?;
            let mut writers: Vec<String> = rows
                .iter()
                .map(|row| column(row, 0))
                .collect::<Result<_, _>>()?;
            if let Some(recorded) = &recorded {
                writers.retain(|writer| recorded.split(' ').any(|was| was == writer));
            }
            tx.execute(
                &cached(&tx, &self.sql.record_fence_writers).await?,
                &[&writers.join(" "), &request, &generation],
            )
            .await
            .map_err(failed(doing))?;
            commit(tx).await?;
            Ok(writers.len() as u64)
        }

        async fn list_manifest_chunks(
            &self,
            request_id: &str,
        ) -> Result<Vec<ManifestChunk>, ErasureError> {
            let rows = self
                .rows(
                    "read an erasure's manifest",
                    &self.sql.list_manifest_chunks,
                    &[&Text::of(request_id)],
                )
                .await?;
            let mut chunks = rows
                .iter()
                .map(|row| {
                    let payload: String = column(row, 4)?;
                    Ok(ManifestChunk {
                        id: column(row, 0)?,
                        request_id: column(row, 1)?,
                        store_kind: named::<ErasureStoreKind>(column(row, 2)?)?,
                        chunk_seq: column(row, 3)?,
                        payload: serde_json::from_str(&payload)
                            .map_err(|err| ErasureError::Store(err.to_string()))?,
                        chunk_digest: column(row, 5)?,
                        purged_at_ms: optional_millis(row, 6)?,
                        created_at_ms: millis(column(row, 7)?),
                    })
                })
                .collect::<Result<Vec<_>, ErasureError>>()?;
            chunks.sort_by_key(|chunk| (chunk.store_kind.sort_order(), chunk.chunk_seq));
            Ok(chunks)
        }

        async fn mark_chunk_purged(
            &self,
            lease: &WorkLease,
            chunk_id: &str,
        ) -> Result<(), ErasureError> {
            let params: Params<'_> = &[
                &time(now_ms()),
                &Text::of(chunk_id),
                &Text::of(&lease.request_id),
                &Text::of(lease.generation),
            ];
            let marked = self
                .rows("mark a chunk purged", &self.sql.mark_chunk_purged, params)
                .await?;
            marked.first().map(|_| ()).ok_or_else(lease_lost)
        }

        async fn record_diagnostic(
            &self,
            lease: &WorkLease,
            diagnostic: &str,
        ) -> Result<(), ErasureError> {
            let params: Params<'_> = &[
                &diagnostic,
                &time(now_ms()),
                &Text::of(&lease.request_id),
                &Text::of(lease.generation),
            ];
            self.rows(
                "record an erasure's diagnostic",
                &self.sql.record_diagnostic,
                params,
            )
            .await?;
            Ok(())
        }

        async fn approve_request(
            &self,
            request_id: &str,
            inventory_digest: &str,
            approved_by: Option<&str>,
        ) -> Result<ErasureRequest, ErasureError> {
            let request = self.get_request(request_id).await?;
            match request.inventory_digest.as_deref() {
                None => {
                    return Err(ErasureError::Conflict(
                        "the request has no inventory to approve".to_owned(),
                    ))
                }
                Some(digest) if digest != inventory_digest => {
                    return Err(ErasureError::DigestMismatch(
                        "the approval's digest is not the inventory's".to_owned(),
                    ))
                }
                Some(_) => {}
            }
            if request.stage == ErasureStage::Approved {
                return Ok(request);
            }
            // A request that stopped after the fence, over an amended
            // manifest, goes on in the stage it stopped in.
            let params: Params<'_> = &[
                &optional(approved_by),
                &time(now_ms()),
                &Text::of(request_id),
                &inventory_digest,
            ];
            self.request("approve an erasure", &self.sql.approve_request, params)
                .await?
                .ok_or_else(|| {
                    ErasureError::Conflict(format!(
                        "a request in the stage {} is not approved",
                        stage_name(request.stage).0.unwrap_or_default()
                    ))
                })
        }

        async fn abort_request(&self, request_id: &str) -> Result<ErasureRequest, ErasureError> {
            let request = self.get_request(request_id).await?;
            if request.stage == ErasureStage::Aborted {
                return Ok(request);
            }
            let params: Params<'_> = &[&time(now_ms()), &Text::of(request_id)];
            self.request("abort an erasure", &self.sql.abort_request, params)
                .await?
                .ok_or_else(|| {
                    ErasureError::Irreversible(
                        "the erasure has drained and cannot be aborted".to_owned(),
                    )
                })
        }

        async fn snapshot_table_keys(
            &self,
            table: &TablePlan,
            root_id: &str,
        ) -> Result<Vec<String>, ErasureError> {
            let key = format!("t0.{}::text", key_column(&table.pk_column));
            let sql = rows_of_root(table, &key);
            let rows = self
                .rows("list a root's rows", &sql, &[&Text::of(root_id)])
                .await?;
            rows.iter().map(|row| column(row, 0)).collect()
        }

        async fn purge_db_chunk(
            &self,
            request_id: &str,
            payload: &DbChunkPayload,
            reference_tables: &[String],
            children: &[TablePlan],
        ) -> Result<Vec<LateRows>, ErasureError> {
            if payload.keys.is_empty() {
                return Ok(Vec::new());
            }
            let doing = "purge a root's rows";
            let table = quote_ident(&payload.table_name);
            let key = format!("{}::text", key_column(&payload.pk_column));
            let mut client = self.connection().await?;
            let tx = begin(&mut client).await?;
            // The fence the root is under stops every write but the
            // executor's.
            tx.execute(
                &cached(&tx, "SELECT set_config('app.erasure_bypass', 'on', true)").await?,
                &[],
            )
            .await
            .map_err(failed(doing))?;
            if !payload.retain {
                // A row written since the listing still names one of these:
                // found under their locks, which a new child's foreign key
                // waits for.
                let late = self
                    .late_children(&tx, request_id, payload, children)
                    .await?;
                if !late.is_empty() {
                    return Ok(late);
                }
            }
            let cleared: Vec<String> = if payload.retain {
                let anonymized = payload.anonymize_cols.iter();
                payload.clear_column.iter().chain(anonymized).collect()
            } else {
                payload.detach_cols.iter().collect::<Vec<_>>()
            }
            .into_iter()
            .map(|name| format!("{} = NULL", quote_ident(name)))
            .collect();
            if !cleared.is_empty() {
                let sql = format!(
                    "UPDATE {table} SET {} WHERE {key} = ANY($1::text[])",
                    cleared.join(", ")
                );
                tx.execute(&cached(&tx, &sql).await?, &[&payload.keys])
                    .await
                    .map_err(failed(doing))?;
            }
            if payload.retain {
                commit(tx).await?;
                return Ok(Vec::new());
            }
            for reference in reference_tables {
                let sql = format!(
                    "DELETE FROM {} WHERE target_table = $1 AND target_key = ANY($2::text[])",
                    quote_ident(reference)
                );
                tx.execute(
                    &cached(&tx, &sql).await?,
                    &[&Text::of(&payload.type_name), &payload.keys],
                )
                .await
                .map_err(failed(doing))?;
            }
            let sql = format!("DELETE FROM {table} WHERE {key} = ANY($1::text[])");
            tx.execute(&cached(&tx, &sql).await?, &[&payload.keys])
                .await
                .map_err(failed(doing))?;
            // The history goes last: deleting a row writes its delete to it.
            if payload.versioned {
                let history = payload
                    .history_table
                    .clone()
                    .unwrap_or_else(|| format!("{}_history", payload.table_name));
                let sql = format!(
                    "DELETE FROM {} WHERE {key} = ANY($1::text[])",
                    quote_ident(&history)
                );
                tx.execute(&cached(&tx, &sql).await?, &[&payload.keys])
                    .await
                    .map_err(failed(doing))?;
            }
            commit(tx).await?;
            Ok(Vec::new())
        }
    }
}
