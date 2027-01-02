use std::collections::{BTreeMap, HashMap};
use std::fs;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant, SystemTime};

use sha2::{Digest, Sha256};
use tokio::sync::Mutex;

use crate::config::RunnerConfig;
use crate::error::Error;
use crate::forge::CheckClaim;
use crate::runner::{
    ensure_commit_in_mirror_with_depth, normalize_base_ref,
    resolve_base_commit_in_mirror_with_depth, run_host_git, run_host_git_vec, sanitize_component,
    BUNDLE_BASE_REF, BUNDLE_HEAD_REF,
};
use crate::store::{hex_encode, sha256_file};

/// Default maximum number of cached repository bundles kept on local disk.
pub const DEFAULT_BUNDLE_CACHE_MAX_ENTRIES: usize = 16;

/// Default maximum age before an idle cached bundle becomes eligible for pruning.
pub const DEFAULT_BUNDLE_CACHE_MAX_AGE: Duration = Duration::from_secs(6 * 3600);

/// Inputs identifying a repository bundle to build or reuse.
#[derive(Debug, Clone)]
pub struct BundleRequest {
    pub git_dir: PathBuf,
    pub repo_slug: String,
    pub clone_url: String,
    pub sha: String,
    pub base_ref: Option<String>,
    pub base_sha: Option<String>,
    pub forge_token: Option<String>,
    /// When true, build a shallow single-commit `.git` tar archive instead of
    /// a full-history `git bundle` packfile.
    pub shallow: bool,
}

impl BundleRequest {
    pub(crate) fn from_claim(config: &RunnerConfig, claim: &CheckClaim, shallow: bool) -> Self {
        Self {
            git_dir: config.output_store.join("git"),
            repo_slug: sanitize_component(&claim.repository),
            clone_url: claim.git_clone_url.clone(),
            sha: claim.sha.clone(),
            base_ref: normalize_base_ref(claim.base_ref.as_deref()),
            base_sha: claim
                .base_sha
                .as_deref()
                .map(str::trim)
                .filter(|s| !s.is_empty())
                .map(str::to_string),
            forge_token: config.forge_token.clone(),
            shallow,
        }
    }
}

/// Snapshot of local bundle cache activity for diagnostics and tests.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct BundleCacheStats {
    pub builds: usize,
    pub hits: usize,
    pub disk_hits: usize,
}

#[derive(Debug)]
struct CachedBundle {
    path: PathBuf,
    base_branch: Option<String>,
    sha256: String,
    size_bytes: u64,
}

/// A ready-to-upload repository bundle with its precomputed SHA-256 digest and
/// byte size. Holding this value pins the underlying cached file against LRU
/// eviction until the caller finishes uploading it.
#[derive(Debug, Clone)]
pub struct PreparedBundle {
    pub head_ref: String,
    pub base_branch: Option<String>,
    pub bundle_path: PathBuf,
    pub sha256: String,
    pub size_bytes: u64,
    pub cache_hit: bool,
    _lease: Arc<CachedBundle>,
}

impl PreparedBundle {
    fn from_cached(cached: Arc<CachedBundle>, cache_hit: bool) -> Self {
        Self {
            head_ref: BUNDLE_HEAD_REF.to_string(),
            base_branch: cached.base_branch.clone(),
            bundle_path: cached.path.clone(),
            sha256: cached.sha256.clone(),
            size_bytes: cached.size_bytes,
            cache_hit,
            _lease: cached,
        }
    }
}

struct CacheRecord {
    bundle: Arc<CachedBundle>,
    last_used: Instant,
}

/// Single-flight, content-addressed local repository bundle cache.
///
/// Coalesces concurrent checks targeting the same `(repo, head_sha, base_ref,
/// base_sha)` so `git bundle create` and SHA-256 hashing run once per commit
/// rather than once per check. Writes bundles through unique temp files and
/// atomic renames, and bounds local disk usage via LRU and age pruning without
/// ever unlinking a bundle that an active uploader is still reading.
pub struct RepoBundleCache {
    max_entries: usize,
    max_age: Duration,
    in_flight: Mutex<HashMap<String, Arc<Mutex<()>>>>,
    entries: Mutex<HashMap<String, CacheRecord>>,
    builds: AtomicUsize,
    hits: AtomicUsize,
    disk_hits: AtomicUsize,
}

impl Default for RepoBundleCache {
    fn default() -> Self {
        Self::new()
    }
}

impl RepoBundleCache {
    /// Creates a cache with default entry and age limits.
    pub fn new() -> Self {
        Self::with_limits(
            DEFAULT_BUNDLE_CACHE_MAX_ENTRIES,
            DEFAULT_BUNDLE_CACHE_MAX_AGE,
        )
    }

    /// Creates a cache with explicit entry-count and idle-age limits.
    pub fn with_limits(max_entries: usize, max_age: Duration) -> Self {
        Self {
            max_entries: max_entries.max(1),
            max_age,
            in_flight: Mutex::new(HashMap::new()),
            entries: Mutex::new(HashMap::new()),
            builds: AtomicUsize::new(0),
            hits: AtomicUsize::new(0),
            disk_hits: AtomicUsize::new(0),
        }
    }

    /// Returns cumulative build, memory-hit, and disk-hit counts.
    pub fn stats(&self) -> BundleCacheStats {
        BundleCacheStats {
            builds: self.builds.load(Ordering::Relaxed),
            hits: self.hits.load(Ordering::Relaxed),
            disk_hits: self.disk_hits.load(Ordering::Relaxed),
        }
    }

    /// Returns a cached or newly built [`PreparedBundle`] for `req`, coalescing
    /// concurrent requests for the same key via single-flight locking.
    pub async fn get_or_build(
        &self,
        req: BundleRequest,
        repo_locks: &Mutex<BTreeMap<String, Arc<Mutex<()>>>>,
    ) -> Result<PreparedBundle, Error> {
        let base_key = bundle_cache_key(
            &req.repo_slug,
            &req.sha,
            req.base_ref.as_deref(),
            req.base_sha.as_deref(),
        );
        let key = if req.shallow {
            format!("s-{base_key}")
        } else {
            base_key
        };

        // Fast path: already built and still present on disk.
        if let Some(hit) = self.lookup_entry(&key).await {
            self.hits.fetch_add(1, Ordering::Relaxed);
            return Ok(PreparedBundle::from_cached(hit, true));
        }

        // Single-flight lock per cache key so concurrent checks for the same
        // commit wait for the winner instead of duplicating `git bundle create`.
        let key_lock = self.single_flight_lock(&key).await;
        let _flight_guard = key_lock.lock().await;

        // Re-check in-memory cache after acquiring the single-flight lock.
        if let Some(hit) = self.lookup_entry(&key).await {
            self.hits.fetch_add(1, Ordering::Relaxed);
            return Ok(PreparedBundle::from_cached(hit, true));
        }

        let bundles_dir = req.git_dir.join("bundles");
        tokio::fs::create_dir_all(&bundles_dir).await?;

        // Reuse an immutable on-disk bundle left by a prior runner process when
        // the request pins an immutable base (explicit base_sha or no base_ref).
        if req.base_sha.is_some() || req.base_ref.is_none() {
            if let Some(cached) = self.try_load_from_disk(&bundles_dir, &key, &req).await? {
                self.disk_hits.fetch_add(1, Ordering::Relaxed);
                self.insert_and_prune(&bundles_dir, key, Arc::clone(&cached))
                    .await;
                return Ok(PreparedBundle::from_cached(cached, true));
            }
        }

        let bundles_dir_build = bundles_dir.clone();
        let key_build = key.clone();
        let built = prepare_mirror(req, repo_locks, move |req, mirror| {
            build_atomic_bundle(req, mirror, &bundles_dir_build, &key_build)
        })
        .await?;

        let (sha256, size_bytes) = sha256_file(&built.path).await?;
        let cached = Arc::new(CachedBundle {
            path: built.path,
            base_branch: built.base_branch,
            sha256,
            size_bytes,
        });
        self.builds.fetch_add(1, Ordering::Relaxed);
        self.insert_and_prune(&bundles_dir, key, Arc::clone(&cached))
            .await;
        Ok(PreparedBundle::from_cached(cached, false))
    }

    async fn single_flight_lock(&self, key: &str) -> Arc<Mutex<()>> {
        let mut map = self.in_flight.lock().await;
        Arc::clone(
            map.entry(key.to_string())
                .or_insert_with(|| Arc::new(Mutex::new(()))),
        )
    }

    async fn lookup_entry(&self, key: &str) -> Option<Arc<CachedBundle>> {
        let mut entries = self.entries.lock().await;
        let now = Instant::now();
        let valid = entries.get(key).is_some_and(|rec| {
            now.duration_since(rec.last_used) <= self.max_age && rec.bundle.path.exists()
        });
        if !valid {
            entries.remove(key);
            return None;
        }
        let rec = entries.get_mut(key)?;
        rec.last_used = now;
        Some(Arc::clone(&rec.bundle))
    }

    async fn try_load_from_disk(
        &self,
        bundles_dir: &Path,
        key: &str,
        req: &BundleRequest,
    ) -> Result<Option<Arc<CachedBundle>>, Error> {
        let with_base = bundle_final_path(bundles_dir, key, true, req.shallow);
        let without_base = bundle_final_path(bundles_dir, key, false, req.shallow);
        let (path, has_base) = if with_base.is_file() {
            (with_base, true)
        } else if without_base.is_file() {
            (without_base, false)
        } else {
            return Ok(None);
        };
        let (sha256, size_bytes) = sha256_file(&path).await?;
        if size_bytes == 0 {
            let _ = fs::remove_file(&path);
            return Ok(None);
        }
        let base_branch = if has_base {
            Some(req.base_ref.clone().unwrap_or_else(|| String::from("main")))
        } else {
            None
        };
        Ok(Some(Arc::new(CachedBundle {
            path,
            base_branch,
            sha256,
            size_bytes,
        })))
    }

    async fn insert_and_prune(&self, bundles_dir: &Path, key: String, bundle: Arc<CachedBundle>) {
        let mut entries = self.entries.lock().await;
        let now = Instant::now();
        entries.insert(
            key,
            CacheRecord {
                bundle,
                last_used: now,
            },
        );

        // 1. Evict idle entries older than `max_age` when no uploader holds a lease.
        let expired: Vec<String> = entries
            .iter()
            .filter(|(_, rec)| {
                now.duration_since(rec.last_used) > self.max_age
                    && Arc::strong_count(&rec.bundle) == 1
            })
            .map(|(k, _)| k.clone())
            .collect();
        for k in expired {
            if let Some(rec) = entries.remove(&k) {
                let _ = fs::remove_file(&rec.bundle.path);
            }
        }

        // 2. Evict least-recently-used idle entries when above `max_entries`.
        while entries.len() > self.max_entries {
            let oldest = entries
                .iter()
                .filter(|(_, rec)| Arc::strong_count(&rec.bundle) == 1)
                .min_by_key(|(_, rec)| rec.last_used)
                .map(|(k, _)| k.clone());
            let Some(evict_key) = oldest else {
                break;
            };
            if let Some(rec) = entries.remove(&evict_key) {
                let _ = fs::remove_file(&rec.bundle.path);
            }
        }

        // 3. Collect paths still tracked so disk-level pruning never removes active bundles.
        let tracked_paths: Vec<PathBuf> = entries
            .values()
            .map(|rec| rec.bundle.path.clone())
            .collect();
        drop(entries);

        // 4. Clean up stale per-key single-flight locks that no one else references.
        let mut in_flight = self.in_flight.lock().await;
        in_flight.retain(|_, lock| Arc::strong_count(lock) > 1);
        drop(in_flight);

        prune_untracked_disk_bundles(bundles_dir, &tracked_paths, self.max_entries, self.max_age);
    }
}

struct BuiltBundleFile {
    path: PathBuf,
    base_branch: Option<String>,
}

/// Computes a deterministic 32-hex-character cache key for a repository bundle.
pub fn bundle_cache_key(
    repo_slug: &str,
    head_sha: &str,
    base_ref: Option<&str>,
    base_sha: Option<&str>,
) -> String {
    let mut hasher = Sha256::new();
    hasher.update(repo_slug.as_bytes());
    hasher.update(b"\0");
    hasher.update(head_sha.as_bytes());
    hasher.update(b"\0");
    hasher.update(base_ref.unwrap_or("").as_bytes());
    hasher.update(b"\0");
    hasher.update(base_sha.unwrap_or("").as_bytes());
    let hex = hex_encode(&hasher.finalize());
    hex[..32].to_string()
}

fn bundle_final_path(bundles_dir: &Path, key: &str, has_base: bool, shallow: bool) -> PathBuf {
    let tag = if has_base { "b1" } else { "b0" };
    let ext = if shallow { "shallow.tar" } else { "bundle" };
    bundles_dir.join(format!("{key}.{tag}.{ext}"))
}

fn unique_temp_bundle_path(bundles_dir: &Path, key: &str) -> PathBuf {
    static TMP_SEQ: AtomicUsize = AtomicUsize::new(0);
    let seq = TMP_SEQ.fetch_add(1, Ordering::Relaxed);
    bundles_dir.join(format!(".{key}.{}.{seq}.tmp.bundle", std::process::id()))
}

fn unique_temp_bare_dir(bundles_dir: &Path, key: &str) -> PathBuf {
    static BARE_SEQ: AtomicUsize = AtomicUsize::new(0);
    let seq = BARE_SEQ.fetch_add(1, Ordering::Relaxed);
    bundles_dir.join(format!(".{key}.{}.{seq}.tmp.git", std::process::id()))
}

fn build_shallow_git_tar(
    mirror_dir: &Path,
    mirror_str: &str,
    bundles_dir: &Path,
    key: &str,
    sha: &str,
    resolved_base: Option<&str>,
    tmp_path: &Path,
) -> Result<(), Error> {
    let abs_mirror = fs::canonicalize(mirror_dir)?;
    let mirror_url = format!("file://{}", abs_mirror.to_string_lossy());
    let tmp_bare = unique_temp_bare_dir(bundles_dir, key);
    let _ = fs::remove_dir_all(&tmp_bare);

    let res = (|| -> Result<(), Error> {
        run_host_git(&["init", "--bare", "-q"], Some(&tmp_bare), true)?;
        let bare_str = tmp_bare.to_string_lossy().into_owned();
        let head_refspec = format!("{BUNDLE_HEAD_REF}:{BUNDLE_HEAD_REF}");
        // Fetch head and distinct base in a single upload-pack pass with delta
        // search disabled (`pack.window=0`) and fast zlib level 1 so shared tree
        // blobs are emitted once and packing finishes in seconds.
        let mut fetch_args: Vec<String> = vec![
            "-C".into(),
            bare_str.clone(),
            "fetch".into(),
            "-q".into(),
            "--depth=1".into(),
            "--no-tags".into(),
            "--upload-pack=git -c pack.window=0 -c pack.compression=1 upload-pack".into(),
            mirror_url,
            head_refspec,
        ];
        let mut same_base: Option<&str> = None;
        if let Some(bsha) = resolved_base {
            if bsha == sha {
                same_base = Some(bsha);
            } else {
                fetch_args.push(format!("{BUNDLE_BASE_REF}:{BUNDLE_BASE_REF}"));
            }
        }
        run_host_git_vec(&fetch_args)?;
        if let Some(bsha) = same_base {
            run_host_git_vec(&[
                "-C".into(),
                bare_str.clone(),
                "update-ref".into(),
                BUNDLE_BASE_REF.into(),
                bsha.to_string(),
            ])?;
        }
        // Pack the shallow bare git directory as an uncompressed tar archive
        // (git packfiles are already zlib-compressed, so gzip wastes CPU).
        let out = std::process::Command::new("tar")
            .arg("-C")
            .arg(&tmp_bare)
            .arg("-cf")
            .arg(tmp_path)
            .arg(".")
            .output()?;
        if !out.status.success() {
            return Err(Error::Execution(format!(
                "tar shallow git repo for {mirror_str} failed (status {:?}): {}",
                out.status.code(),
                String::from_utf8_lossy(&out.stderr).trim()
            )));
        }
        Ok(())
    })();

    let _ = fs::remove_dir_all(&tmp_bare);
    res
}

// Host fetches and bundle builds must share one critical section for a
// repository. Keep the guard in the blocking task even if its caller is
// cancelled. Checkouts and hashing stay outside this lock.
pub(crate) async fn prepare_mirror<T: Send + 'static>(
    req: BundleRequest,
    repo_locks: &Mutex<BTreeMap<String, Arc<Mutex<()>>>>,
    consume: impl FnOnce(&BundleRequest, &PreparedMirror) -> Result<T, Error> + Send + 'static,
) -> Result<T, Error> {
    let lock = {
        let mut locks = repo_locks.lock().await;
        Arc::clone(locks.entry(req.repo_slug.clone()).or_default())
    };
    let guard = lock.lock_owned().await;
    tokio::task::spawn_blocking(move || {
        let _guard = guard;
        let mirror = open_mirror(&req)?;
        consume(&req, &mirror)
    })
    .await
    .map_err(|e| Error::Execution(format!("preparing git mirror: {e}")))?
}

pub(crate) struct PreparedMirror {
    dir: PathBuf,
    pub(crate) path: String,
    refs: Vec<String>,
    base_commit: Option<String>,
    pub(crate) base_branch: Option<String>,
}

impl PreparedMirror {
    fn install(&mut self, name: &str, sha: &str) -> Result<(), Error> {
        run_host_git_vec(&[
            "-C".into(),
            self.path.clone(),
            "update-ref".into(),
            name.into(),
            sha.into(),
        ])?;
        self.refs.push(name.to_owned());
        Ok(())
    }
}

// Drop temporary refs on all paths, including failure to install the base.
impl Drop for PreparedMirror {
    fn drop(&mut self) {
        for name in &self.refs {
            let _ = run_host_git_vec(&[
                "-C".into(),
                self.path.clone(),
                "update-ref".into(),
                "-d".into(),
                name.clone(),
            ]);
        }
    }
}

fn open_mirror(req: &BundleRequest) -> Result<PreparedMirror, Error> {
    fs::create_dir_all(&req.git_dir)?;

    let mirror_name = if req.shallow {
        format!("{}.shallow.git", req.repo_slug)
    } else {
        format!("{}.git", req.repo_slug)
    };
    let mirror_dir = req.git_dir.join(mirror_name);
    if !mirror_dir.exists() {
        run_host_git(&["init", "--bare", "-q"], Some(&mirror_dir), true)?;
    }
    let mirror_str = mirror_dir.to_string_lossy().into_owned();
    let mut auth_args: Vec<String> = Vec::new();
    if let Some(tok) = req.forge_token.as_deref().filter(|t| !t.is_empty()) {
        auth_args.push("-c".to_string());
        auth_args.push(format!("http.extraHeader=Authorization: Bearer {tok}"));
    }

    ensure_commit_in_mirror_with_depth(
        &mirror_str,
        &auth_args,
        &req.clone_url,
        &req.sha,
        req.base_sha.as_deref(),
        req.shallow,
    )?;

    let resolved_base = resolve_base_commit_in_mirror_with_depth(
        &mirror_str,
        &auth_args,
        &req.clone_url,
        req.base_ref.as_deref(),
        req.base_sha.as_deref(),
        req.shallow,
    );
    let base_branch = resolved_base
        .as_ref()
        .map(|_| req.base_ref.clone().unwrap_or_else(|| "main".to_owned()));
    let mut mirror = PreparedMirror {
        dir: mirror_dir,
        path: mirror_str,
        refs: Vec::new(),
        base_commit: resolved_base.clone(),
        base_branch,
    };
    mirror.install(BUNDLE_HEAD_REF, &req.sha)?;
    if let Some(base) = resolved_base {
        mirror.install(BUNDLE_BASE_REF, &base)?;
    }
    Ok(mirror)
}

fn build_atomic_bundle(
    req: &BundleRequest,
    mirror: &PreparedMirror,
    bundles_dir: &Path,
    key: &str,
) -> Result<BuiltBundleFile, Error> {
    fs::create_dir_all(bundles_dir)?;
    let tmp_path = unique_temp_bundle_path(bundles_dir, key);
    let _ = fs::remove_file(&tmp_path);

    let create_res = if req.shallow {
        build_shallow_git_tar(
            &mirror.dir,
            &mirror.path,
            bundles_dir,
            key,
            &req.sha,
            mirror.base_commit.as_deref(),
            &tmp_path,
        )
    } else {
        let mut bundle_args = vec![
            "-C".into(),
            mirror.path.clone(),
            "bundle".into(),
            "create".into(),
            "-q".into(),
            tmp_path.to_string_lossy().into_owned(),
        ];
        bundle_args.extend(mirror.refs.iter().cloned());
        run_host_git_vec(&bundle_args)
    };

    if let Err(err) = create_res {
        let _ = fs::remove_file(&tmp_path);
        return Err(err);
    }

    let final_path = bundle_final_path(bundles_dir, key, mirror.base_commit.is_some(), req.shallow);
    if let Err(err) = fs::rename(&tmp_path, &final_path) {
        let _ = fs::remove_file(&tmp_path);
        return Err(Error::Io(err));
    }

    Ok(BuiltBundleFile {
        path: final_path,
        base_branch: mirror.base_branch.clone(),
    })
}

fn prune_untracked_disk_bundles(
    bundles_dir: &Path,
    tracked_paths: &[PathBuf],
    max_entries: usize,
    max_age: Duration,
) {
    let Ok(read_dir) = fs::read_dir(bundles_dir) else {
        return;
    };
    let now = SystemTime::now();
    let mut untracked: Vec<(PathBuf, SystemTime)> = Vec::new();
    for entry in read_dir.flatten() {
        let path = entry.path();
        let Some(name) = path.file_name().and_then(|n| n.to_str()) else {
            continue;
        };
        if name.starts_with('.') || !(name.ends_with(".bundle") || name.ends_with(".shallow.tar")) {
            continue;
        }
        if tracked_paths.iter().any(|p| p == &path) {
            continue;
        }
        let mtime = entry
            .metadata()
            .ok()
            .and_then(|m| m.modified().ok())
            .unwrap_or(SystemTime::UNIX_EPOCH);
        if now.duration_since(mtime).unwrap_or_default() > max_age {
            let _ = fs::remove_file(&path);
        } else {
            untracked.push((path, mtime));
        }
    }
    let total = tracked_paths.len() + untracked.len();
    if total > max_entries {
        untracked.sort_by_key(|(_, mtime)| *mtime);
        let to_remove = total - max_entries;
        for (path, _) in untracked.into_iter().take(to_remove) {
            let _ = fs::remove_file(&path);
        }
    }
}
