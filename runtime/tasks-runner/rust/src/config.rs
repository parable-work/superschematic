use std::collections::BTreeMap;
use std::fmt;
use std::path::PathBuf;

pub use superschematic_tasks_runner_api::config::{load_config, TasksRunnerEnvConfig};
pub use superschematic_tasks_runner_types::{ExecutorMode, GitTransferMode, RunnerServiceStatus};
pub use superschematic_tasks_sandbox_api_types::CacheMountSpec;

use superschematic_tasks::digest_image;

use crate::error::Error;

/// Default maximum payload size (1 MiB) sent via inline base64 `/files` before
/// switching automatically to streaming `/transfers`.
pub const DEFAULT_INLINE_FILE_LIMIT_BYTES: u64 = 1_048_576;

/// Parses an executor mode string (`"sandbox"` or `"host"`).
pub fn parse_executor_mode(raw: &str) -> Result<ExecutorMode, Error> {
    match raw.trim().to_ascii_lowercase().as_str() {
        "sandbox" | "" => Ok(ExecutorMode::Sandbox),
        "host" => Ok(ExecutorMode::Host),
        other => Err(Error::Config(format!(
            "invalid executor mode {other:?}; expected \"sandbox\" or \"host\""
        ))),
    }
}

/// Parses a comma-separated list of host environment variable names allowed
/// into child processes under `--executor host`.
pub fn parse_host_env_allow_list(raw: &str) -> Result<Vec<String>, Error> {
    let mut vars = Vec::new();
    for part in raw.split(',') {
        let trimmed = part.trim();
        if trimmed.is_empty() {
            continue;
        }
        validate_env_var_name(trimmed)?;
        vars.push(trimmed.to_string());
    }
    Ok(vars)
}

fn validate_env_var_name(name: &str) -> Result<(), Error> {
    if name.is_empty()
        || name.contains('=')
        || !name.bytes().all(|b| b.is_ascii_alphanumeric() || b == b'_')
        || name.as_bytes()[0].is_ascii_digit()
    {
        return Err(Error::Config(format!(
            "invalid --host-env-allow variable name {name:?}"
        )));
    }
    Ok(())
}

/// Strategy used to get repository sources into an execution pod.
pub type GitMode = GitTransferMode;

/// Parses a git transfer mode string (`"bundle"`, `"shallow"`, or `"clone"`).
pub fn parse_git_mode(raw: &str) -> Result<GitMode, Error> {
    match raw.trim().to_ascii_lowercase().as_str() {
        "bundle" => Ok(GitMode::Bundle),
        "shallow" => Ok(GitMode::Shallow),
        "clone" => Ok(GitMode::Clone),
        other => Err(Error::Config(format!(
            "invalid git mode {other:?}; expected \"bundle\", \"shallow\", or \"clone\""
        ))),
    }
}

/// Parses one `digest=imageRef` entry into `(digest, image_ref)`.
pub fn parse_image_map_entry(raw: &str) -> Result<(String, String), Error> {
    let trimmed = raw.trim();
    let Some((digest, image_ref)) = trimmed.split_once('=') else {
        return Err(Error::Config(format!(
            "invalid --image-map entry {raw:?}; expected <digest>=<imageRef>"
        )));
    };
    let digest = digest.trim();
    let image_ref = image_ref.trim();
    if digest.is_empty() || image_ref.is_empty() {
        return Err(Error::Config(format!(
            "invalid --image-map entry {raw:?}; digest and imageRef must be non-empty"
        )));
    }
    Ok((digest.to_string(), image_ref.to_string()))
}

/// Parses a comma-separated list of `digest=imageRef` entries.
pub fn parse_image_map_list(raw: &str) -> Result<BTreeMap<String, String>, Error> {
    let mut map = BTreeMap::new();
    for part in raw.split(',') {
        let trimmed = part.trim();
        if trimmed.is_empty() {
            continue;
        }
        let (digest, image_ref) = parse_image_map_entry(trimmed)?;
        map.insert(digest, image_ref);
    }
    Ok(map)
}

/// Parses one cache mount specification in `name=source:mountPath[:ro|rw]` format.
pub fn parse_cache_mount_entry(raw: &str) -> Result<CacheMountSpec, Error> {
    let trimmed = raw.trim();
    let Some((name, spec)) = trimmed.split_once('=') else {
        return Err(Error::Config(format!(
            "invalid --cache-mount entry {raw:?}; expected <name>=<source>:<mountPath>[:ro|rw]"
        )));
    };
    let name = name.trim();
    let spec = spec.trim();
    if name.is_empty() || spec.is_empty() {
        return Err(Error::Config(format!(
            "invalid --cache-mount entry {raw:?}; name, source, and mountPath must be non-empty"
        )));
    }
    let (rest, read_only) = if let Some(prefix) = spec.strip_suffix(":ro") {
        (prefix, true)
    } else if let Some(prefix) = spec.strip_suffix(":rw") {
        (prefix, false)
    } else if let Some(prefix) = spec.strip_suffix(":true") {
        (prefix, true)
    } else if let Some(prefix) = spec.strip_suffix(":false") {
        (prefix, false)
    } else {
        (spec, true)
    };
    let Some((source, mount_path)) = rest.rsplit_once(':') else {
        return Err(Error::Config(format!(
            "invalid --cache-mount entry {raw:?}; expected <name>=<source>:<mountPath>[:ro|rw]"
        )));
    };
    let source = source.trim();
    let mount_path = mount_path.trim();
    if source.is_empty() || mount_path.is_empty() {
        return Err(Error::Config(format!(
            "invalid --cache-mount entry {raw:?}; source and mountPath must be non-empty"
        )));
    }
    Ok(CacheMountSpec {
        name: name.to_string(),
        source: source.to_string(),
        mount_path: mount_path.to_string(),
        read_only,
    })
}

/// Parses a comma-separated list of cache mount specifications.
pub fn parse_cache_mount_list(raw: &str) -> Result<Vec<CacheMountSpec>, Error> {
    let mut mounts = Vec::new();
    for part in raw.split(',') {
        let trimmed = part.trim();
        if trimmed.is_empty() {
            continue;
        }
        mounts.push(parse_cache_mount_entry(trimmed)?);
    }
    Ok(mounts)
}

/// Runtime configuration for `superschematic-tasks-runner`.
#[derive(Clone, PartialEq)]
pub struct RunnerConfig {
    pub executor: ExecutorMode,
    pub forge_url: String,
    pub forge_token: Option<String>,
    pub pods_url: String,
    pub pods_token: Option<String>,
    pub pods_template_id: Option<String>,
    pub pods_base_id: Option<String>,
    pub pods_image_ref: String,
    pub pods_trust_class: String,
    pub cache_mounts: Vec<CacheMountSpec>,
    pub toolchain_digest: Option<String>,
    pub host_workdir: Option<PathBuf>,
    pub host_env_allow: Vec<String>,
    pub name: String,
    pub trust_class: String,
    pub platform: String,
    pub section: String,
    pub task_file: String,
    pub plan_bin: String,
    pub plan_image_digest: Option<String>,
    pub output_store: PathBuf,
    pub output_store_url: Option<String>,
    pub output_store_token: Option<String>,
    pub gcs_metadata_url: Option<String>,
    pub listen_addr: Option<String>,
    pub inline_file_limit_bytes: u64,
    pub workspace_dir: String,
    pub image_map: BTreeMap<String, String>,
    pub cores: u32,
    pub memory_gb: u32,
    pub hardware_class: Option<String>,
    pub runtime_class: Option<String>,
    pub storage_tier: Option<String>,
    pub max_concurrency: usize,
    pub labels: Vec<String>,
    pub poll_interval_ms: u64,
    pub git_mode: GitMode,
    pub pod_ready_timeout_secs: u64,
    pub once: bool,
}

impl fmt::Debug for RunnerConfig {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        let redact = |opt: &Option<String>| opt.as_ref().map(|_| "[REDACTED]");
        f.debug_struct("RunnerConfig")
            .field("executor", &self.executor)
            .field("forge_url", &self.forge_url)
            .field("forge_token", &redact(&self.forge_token))
            .field("pods_url", &self.pods_url)
            .field("pods_token", &redact(&self.pods_token))
            .field("pods_template_id", &self.pods_template_id)
            .field("pods_base_id", &self.pods_base_id)
            .field("pods_image_ref", &self.pods_image_ref)
            .field("pods_trust_class", &self.pods_trust_class)
            .field("cache_mounts", &self.cache_mounts)
            .field("toolchain_digest", &self.toolchain_digest)
            .field("host_workdir", &self.host_workdir)
            .field("host_env_allow", &self.host_env_allow)
            .field("name", &self.name)
            .field("trust_class", &self.trust_class)
            .field("platform", &self.platform)
            .field("section", &self.section)
            .field("task_file", &self.task_file)
            .field("plan_bin", &self.plan_bin)
            .field("plan_image_digest", &self.plan_image_digest)
            .field("output_store", &self.output_store)
            .field("output_store_url", &self.output_store_url)
            .field("output_store_token", &redact(&self.output_store_token))
            .field("gcs_metadata_url", &self.gcs_metadata_url)
            .field("listen_addr", &self.listen_addr)
            .field("inline_file_limit_bytes", &self.inline_file_limit_bytes)
            .field("workspace_dir", &self.workspace_dir)
            .field("image_map", &self.image_map)
            .field("cores", &self.cores)
            .field("memory_gb", &self.memory_gb)
            .field("hardware_class", &self.hardware_class)
            .field("runtime_class", &self.runtime_class)
            .field("storage_tier", &self.storage_tier)
            .field("max_concurrency", &self.max_concurrency)
            .field("labels", &self.labels)
            .field("poll_interval_ms", &self.poll_interval_ms)
            .field("git_mode", &self.git_mode)
            .field("pod_ready_timeout_secs", &self.pod_ready_timeout_secs)
            .field("once", &self.once)
            .finish()
    }
}

/// Outcome of CLI argument parsing.
#[derive(Debug, Clone, PartialEq)]
pub enum ParsedArgs {
    Run(Box<RunnerConfig>),
    Help(String),
}

/// Returns the default host platform string in `<os>/<arch>` format
/// (for example `darwin/arm64` or `linux/amd64`).
pub fn default_host_platform() -> String {
    let os = match std::env::consts::OS {
        "macos" => "darwin",
        other => other,
    };
    let arch = match std::env::consts::ARCH {
        "aarch64" => "arm64",
        "x86_64" => "amd64",
        other => other,
    };
    format!("{os}/{arch}")
}

/// Returns the usage help text for `superschematic-tasks-runner`.
pub fn usage() -> String {
    [
        "Usage: superschematic-tasks-runner --forge-url <URL> [--pods-url <URL> | --executor host] [OPTIONS]",
        "",
        "Optional CI runner service that claims checks from a forge, executes",
        "superschematic tasks in isolated pods or native host directories, and",
        "reports plans and results.",
        "",
        "Required (or set TASKS_RUNNER_FORGE_URL / TASKS_RUNNER_PODS_URL):",
        "  --forge-url <URL>             Base URL of the forge HTTP API",
        "  --pods-url <URL>              Base URL of the pods compute backend API (required for --executor sandbox)",
        "",
        "Options (CLI flags override TASKS_RUNNER_* environment variables):",
        "  --executor <sandbox|host>     Execution backend (env: TASKS_RUNNER_EXECUTOR) [default: sandbox]",
        "  --forge-token <TOKEN>         Optional Bearer token for the forge API",
        "  --pods-token <TOKEN>          Optional Bearer token for the pods API",
        "  --pods-template-id <ID>       Existing pod template ID (auto-creates one if omitted)",
        "  --pods-base-id <ID>           Warm copy-on-write base ID (env: TASKS_RUNNER_PODS_BASE_ID)",
        "  --pods-image-ref <REF>        Image reference when creating a pod template [default: local:shell]",
        "  --pods-trust-class <CLASS>    Pod backend trustClass [default: untrusted]",
        "  --cache-mount <SPEC>          Cache mount <name>=<source>:<mountPath>[:ro|rw] (repeatable; env: TASKS_RUNNER_CACHE_MOUNTS)",
        "  --toolchain-digest <DIGEST>   Pinned host toolchain digest (sha256:...) for --executor host (env: TASKS_RUNNER_TOOLCHAIN_DIGEST)",
        "  --host-workdir <DIR>          Root directory for isolated host check workspaces (env: TASKS_RUNNER_HOST_WORKDIR)",
        "  --host-env-allow <VAR>        Additional host env var name allowed into host tasks (repeatable; env: TASKS_RUNNER_HOST_ENV_ALLOW)",
        "  --name <NAME>                 Runner name [default: tasks-runner-1]",
        "  --trust-class <CLASS>         Forge runner trustClass [default: untrusted-ci]",
        "  --platform <OS/ARCH>          Runner platform [default: host os/arch]",
        "  --section <NAME>              Task file section name for runner metadata [default: runner]",
        "  --task-file <PATH>            Repository-relative path to tasks.json [default: ci/tasks.json]",
        "  --plan-bin <BIN>              Binary invoked inside pods to plan tasks [default: superschematic]",
        "  --plan-image-digest <DIGEST>  Fallback image digest reported for plan checks",
        "  --output-store <DIR>          Local directory for git mirrors, plans, and blobs [default: <temp>/superschematic-tasks-runner]",
        "  --output-store-url <URL>      Output store URL (file://, http(s)://, gs://; env: TASKS_RUNNER_OUTPUT_STORE_URL)",
        "  --output-store-token <TOKEN>  Optional Bearer token for HTTP/GCS output store (env: TASKS_RUNNER_OUTPUT_STORE_TOKEN)",
        "  --gcs-metadata-url <URL>      Optional metadata server token URL override for gs:// stores (env: TASKS_RUNNER_GCS_METADATA_URL)",
        "  --listen-addr <ADDR>          Optional HTTP listen address for /healthz, /readyz, and /status (env: TASKS_RUNNER_LISTEN_ADDR)",
        "  --inline-file-limit-bytes <N> Max bytes sent inline via /files before streaming /transfers [default: 1048576]",
        "  --workspace-dir <PATH>        Pod working directory (env: TASKS_RUNNER_WORKSPACE_DIR) [default: /workspace]",
        "  --image-map <DIGEST=REF>      Map task imageDigest to pod imageRef (repeatable; env: TASKS_RUNNER_IMAGE_MAP)",
        "  --cores <N>                   Advertised runner CPU cores [default: 4]",
        "  --memory-gb <N>               Advertised runner memory in GB [default: 8]",
        "  --max-concurrency <N>         Maximum concurrent checks executed in parallel (env: TASKS_RUNNER_MAX_CONCURRENCY) [default: 4]",
        "  --label <LABEL>               Runner label (repeatable)",
        "  --poll-interval-ms <MS>       Claim poll interval in milliseconds [default: 500]",
        "  --git-mode <bundle|shallow|clone> How sources enter pods (env: TASKS_RUNNER_GIT_MODE) [default: bundle]",
        "  --pod-ready-timeout-secs <N>  Seconds to wait for pod readiness (env: TASKS_RUNNER_POD_READY_TIMEOUT_SECS) [default: 240]",
        "  --once                        Drain available checks until claim returns null and all in-flight checks finish, then exit 0",
        "  -h, --help                    Print this help text",
    ]
    .join("\n")
}

/// Parses CLI arguments (excluding argv[0]) on top of the schema-generated
/// [`TasksRunnerEnvConfig`] loaded from process environment.
pub fn parse_args<I, S>(args: I) -> Result<ParsedArgs, Error>
where
    I: IntoIterator<Item = S>,
    S: AsRef<str>,
{
    let items: Vec<String> = args.into_iter().map(|s| s.as_ref().to_string()).collect();
    if items.iter().any(|a| a == "-h" || a == "--help") {
        return Ok(ParsedArgs::Help(usage()));
    }
    let env_cfg = load_config().map_err(|err| Error::Config(err.to_string()))?;
    parse_args_with_env(items, &env_cfg)
}

/// Parses CLI arguments (excluding argv[0]) using `env_cfg` as typed defaults.
#[allow(clippy::cognitive_complexity)]
pub fn parse_args_with_env<I, S>(
    args: I,
    env_cfg: &TasksRunnerEnvConfig,
) -> Result<ParsedArgs, Error>
where
    I: IntoIterator<Item = S>,
    S: AsRef<str>,
{
    let mut executor = parse_executor_mode(&env_cfg.tasks_runner_executor)?;
    let mut forge_url = non_empty(&env_cfg.tasks_runner_forge_url);
    let mut forge_token = non_empty(&env_cfg.tasks_runner_forge_token);
    let mut pods_url = non_empty(&env_cfg.tasks_runner_pods_url);
    let mut pods_token = non_empty(&env_cfg.tasks_runner_pods_token);
    let mut pods_template_id = non_empty(&env_cfg.tasks_runner_pods_template_id);
    let mut pods_base_id = non_empty(&env_cfg.tasks_runner_pods_base_id);
    let mut pods_image_ref = env_cfg.tasks_runner_pods_image_ref.clone();
    let mut pods_trust_class = env_cfg.tasks_runner_pods_trust_class.clone();
    let mut cache_mounts = parse_cache_mount_list(&env_cfg.tasks_runner_cache_mounts)?;
    let mut toolchain_digest = non_empty(&env_cfg.tasks_runner_toolchain_digest);
    let mut host_workdir = non_empty(&env_cfg.tasks_runner_host_workdir).map(PathBuf::from);
    let mut host_env_allow = parse_host_env_allow_list(&env_cfg.tasks_runner_host_env_allow)?;
    let mut name = env_cfg.tasks_runner_name.clone();
    let mut trust_class = env_cfg.tasks_runner_trust_class.clone();
    let mut platform =
        non_empty(&env_cfg.tasks_runner_platform).unwrap_or_else(default_host_platform);
    let mut section = env_cfg.tasks_runner_section.clone();
    let mut task_file = env_cfg.tasks_runner_task_file.clone();
    let mut plan_bin = env_cfg.tasks_runner_plan_bin.clone();
    let mut plan_image_digest = non_empty(&env_cfg.tasks_runner_plan_image_digest);
    let mut output_store = non_empty(&env_cfg.tasks_runner_output_store)
        .map(PathBuf::from)
        .unwrap_or_else(|| std::env::temp_dir().join("superschematic-tasks-runner"));
    let mut output_store_url = non_empty(&env_cfg.tasks_runner_output_store_url);
    let mut output_store_token = non_empty(&env_cfg.tasks_runner_output_store_token);
    let mut gcs_metadata_url = non_empty(&env_cfg.tasks_runner_gcs_metadata_url);
    let mut listen_addr = non_empty(&env_cfg.tasks_runner_listen_addr);
    let mut inline_file_limit_bytes = u64::try_from(env_cfg.tasks_runner_inline_file_limit_bytes)
        .map_err(|_| {
        Error::Config("TASKS_RUNNER_INLINE_FILE_LIMIT_BYTES out of range".into())
    })?;
    let mut workspace_dir = env_cfg.tasks_runner_workspace_dir.clone();
    let mut image_map = parse_image_map_list(&env_cfg.tasks_runner_image_map)?;
    let mut cores = u32::try_from(env_cfg.tasks_runner_cores)
        .map_err(|_| Error::Config("TASKS_RUNNER_CORES out of range".into()))?;
    let mut memory_gb = u32::try_from(env_cfg.tasks_runner_memory_gb)
        .map_err(|_| Error::Config("TASKS_RUNNER_MEMORY_GB out of range".into()))?;
    let mut hardware_class = non_empty(&env_cfg.tasks_runner_hardware_class);
    let mut runtime_class = non_empty(&env_cfg.tasks_runner_runtime_class);
    let mut storage_tier = non_empty(&env_cfg.tasks_runner_storage_tier);
    let mut max_concurrency = usize::try_from(env_cfg.tasks_runner_max_concurrency)
        .map_err(|_| Error::Config("TASKS_RUNNER_MAX_CONCURRENCY out of range".into()))?;
    let mut labels: Vec<String> = Vec::new();
    let mut poll_interval_ms = u64::try_from(env_cfg.tasks_runner_poll_interval_ms)
        .map_err(|_| Error::Config("TASKS_RUNNER_POLL_INTERVAL_MS out of range".into()))?;
    let mut git_mode = parse_git_mode(&env_cfg.tasks_runner_git_mode)?;
    let mut pod_ready_timeout_secs = u64::try_from(env_cfg.tasks_runner_pod_ready_timeout_secs)
        .map_err(|_| Error::Config("TASKS_RUNNER_POD_READY_TIMEOUT_SECS out of range".into()))?;
    let mut once = false;

    let items: Vec<String> = args.into_iter().map(|s| s.as_ref().to_string()).collect();
    let mut i = 0;
    while i < items.len() {
        let arg = &items[i];
        if arg == "-h" || arg == "--help" {
            return Ok(ParsedArgs::Help(usage()));
        }
        if arg == "--once" {
            once = true;
            i += 1;
            continue;
        }
        let (flag, inline_val) = match arg.split_once('=') {
            Some((k, v)) => (k, Some(v.to_string())),
            None => (arg.as_str(), None),
        };
        let next_val = |idx: &mut usize, inline: Option<String>| -> Result<String, Error> {
            if let Some(v) = inline {
                return Ok(v);
            }
            *idx += 1;
            items
                .get(*idx)
                .cloned()
                .ok_or_else(|| Error::Config(format!("missing value for {flag}")))
        };
        match flag {
            "--executor" => {
                let raw = next_val(&mut i, inline_val)?;
                executor = parse_executor_mode(&raw)?;
            }
            "--forge-url" => forge_url = Some(next_val(&mut i, inline_val)?),
            "--forge-token" => forge_token = Some(next_val(&mut i, inline_val)?),
            "--pods-url" => pods_url = Some(next_val(&mut i, inline_val)?),
            "--pods-token" => pods_token = Some(next_val(&mut i, inline_val)?),
            "--pods-template-id" => pods_template_id = Some(next_val(&mut i, inline_val)?),
            "--pods-base-id" => pods_base_id = Some(next_val(&mut i, inline_val)?),
            "--pods-image-ref" => pods_image_ref = next_val(&mut i, inline_val)?,
            "--pods-trust-class" => pods_trust_class = next_val(&mut i, inline_val)?,
            "--cache-mount" => {
                let raw = next_val(&mut i, inline_val)?;
                cache_mounts.push(parse_cache_mount_entry(&raw)?);
            }
            "--toolchain-digest" => toolchain_digest = Some(next_val(&mut i, inline_val)?),
            "--host-workdir" => host_workdir = Some(PathBuf::from(next_val(&mut i, inline_val)?)),
            "--host-env-allow" => {
                let raw = next_val(&mut i, inline_val)?;
                host_env_allow.extend(parse_host_env_allow_list(&raw)?);
            }
            "--name" => name = next_val(&mut i, inline_val)?,
            "--trust-class" => trust_class = next_val(&mut i, inline_val)?,
            "--platform" => platform = next_val(&mut i, inline_val)?,
            "--section" => section = next_val(&mut i, inline_val)?,
            "--task-file" => task_file = next_val(&mut i, inline_val)?,
            "--plan-bin" => plan_bin = next_val(&mut i, inline_val)?,
            "--plan-image-digest" => plan_image_digest = Some(next_val(&mut i, inline_val)?),
            "--output-store" => output_store = PathBuf::from(next_val(&mut i, inline_val)?),
            "--output-store-url" => output_store_url = Some(next_val(&mut i, inline_val)?),
            "--output-store-token" => output_store_token = Some(next_val(&mut i, inline_val)?),
            "--gcs-metadata-url" => gcs_metadata_url = Some(next_val(&mut i, inline_val)?),
            "--listen-addr" => listen_addr = Some(next_val(&mut i, inline_val)?),
            "--inline-file-limit-bytes" => {
                let raw = next_val(&mut i, inline_val)?;
                inline_file_limit_bytes = raw.parse::<u64>().map_err(|_| {
                    Error::Config(format!("invalid --inline-file-limit-bytes {raw:?}"))
                })?;
            }
            "--workspace-dir" => workspace_dir = next_val(&mut i, inline_val)?,
            "--image-map" => {
                let raw = next_val(&mut i, inline_val)?;
                let (digest, image_ref) = parse_image_map_entry(&raw)?;
                image_map.insert(digest, image_ref);
            }
            "--cores" => {
                let raw = next_val(&mut i, inline_val)?;
                cores = raw
                    .parse::<u32>()
                    .map_err(|_| Error::Config(format!("invalid --cores {raw:?}")))?;
            }
            "--memory-gb" => {
                let raw = next_val(&mut i, inline_val)?;
                memory_gb = raw
                    .parse::<u32>()
                    .map_err(|_| Error::Config(format!("invalid --memory-gb {raw:?}")))?;
            }
            "--hardware-class" => {
                hardware_class = non_empty(&next_val(&mut i, inline_val)?);
            }
            "--runtime-class" => {
                runtime_class = non_empty(&next_val(&mut i, inline_val)?);
            }
            "--storage-tier" => {
                storage_tier = non_empty(&next_val(&mut i, inline_val)?);
            }
            "--max-concurrency" => {
                let raw = next_val(&mut i, inline_val)?;
                max_concurrency = raw
                    .parse::<usize>()
                    .map_err(|_| Error::Config(format!("invalid --max-concurrency {raw:?}")))?;
            }
            "--label" => labels.push(next_val(&mut i, inline_val)?),
            "--poll-interval-ms" => {
                let raw = next_val(&mut i, inline_val)?;
                poll_interval_ms = raw
                    .parse::<u64>()
                    .map_err(|_| Error::Config(format!("invalid --poll-interval-ms {raw:?}")))?;
            }
            "--git-mode" => {
                let raw = next_val(&mut i, inline_val)?;
                git_mode = parse_git_mode(&raw)?;
            }
            "--pod-ready-timeout-secs" => {
                let raw = next_val(&mut i, inline_val)?;
                pod_ready_timeout_secs = raw.parse::<u64>().map_err(|_| {
                    Error::Config(format!("invalid --pod-ready-timeout-secs {raw:?}"))
                })?;
            }
            other => {
                return Err(Error::Config(format!("unknown argument {other:?}")));
            }
        }
        i += 1;
    }

    let forge_url = forge_url
        .filter(|s| !s.is_empty())
        .ok_or_else(|| Error::Config("--forge-url is required".into()))?;
    let pods_url = match executor {
        ExecutorMode::Sandbox => pods_url
            .filter(|s| !s.is_empty())
            .ok_or_else(|| Error::Config("--pods-url is required".into()))?,
        ExecutorMode::Host => pods_url.unwrap_or_default(),
    };
    let toolchain_digest = match toolchain_digest.filter(|s| !s.trim().is_empty()) {
        Some(raw) => {
            let canonical = digest_image(&raw).map_err(|_| {
                Error::Config(format!(
                    "invalid --toolchain-digest {raw:?}; expected sha256:<64 lowercase hex>"
                ))
            })?;
            Some(canonical)
        }
        None => None,
    };
    if let Some(ref dir) = host_workdir {
        if dir.as_os_str().is_empty() {
            return Err(Error::Config("--host-workdir must not be empty".into()));
        }
    }
    if executor == ExecutorMode::Sandbox && workspace_dir.trim().is_empty() {
        return Err(Error::Config("--workspace-dir must not be empty".into()));
    }
    if cores == 0 {
        return Err(Error::Config("--cores must be at least 1".into()));
    }
    if memory_gb == 0 {
        return Err(Error::Config("--memory-gb must be at least 1".into()));
    }
    if max_concurrency == 0 {
        return Err(Error::Config("--max-concurrency must be at least 1".into()));
    }
    if inline_file_limit_bytes == 0 {
        return Err(Error::Config(
            "--inline-file-limit-bytes must be at least 1".into(),
        ));
    }
    if pod_ready_timeout_secs == 0 {
        return Err(Error::Config(
            "--pod-ready-timeout-secs must be at least 1".into(),
        ));
    }

    Ok(ParsedArgs::Run(Box::new(RunnerConfig {
        executor,
        forge_url,
        forge_token,
        pods_url,
        pods_token,
        pods_template_id,
        pods_base_id,
        pods_image_ref,
        pods_trust_class,
        cache_mounts,
        toolchain_digest,
        host_workdir,
        host_env_allow,
        name,
        trust_class,
        platform,
        section,
        task_file,
        plan_bin,
        plan_image_digest,
        output_store,
        output_store_url,
        output_store_token,
        gcs_metadata_url,
        listen_addr,
        inline_file_limit_bytes,
        workspace_dir,
        image_map,
        cores,
        memory_gb,
        hardware_class,
        runtime_class,
        storage_tier,
        max_concurrency,
        labels,
        poll_interval_ms,
        git_mode,
        pod_ready_timeout_secs,
        once,
    })))
}

fn non_empty(value: &str) -> Option<String> {
    let trimmed = value.trim();
    if trimmed.is_empty() {
        None
    } else {
        Some(trimmed.to_string())
    }
}
