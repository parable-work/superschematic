use std::path::PathBuf;

use crate::error::Error;

/// Strategy used to get repository sources into an execution pod.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum GitMode {
    /// Fetch on the runner host and upload a `.repo.bundle` into the pod so
    /// workload pods require zero egress network access.
    Bundle,
    /// Run `git clone` directly inside the pod.
    Clone,
}

impl GitMode {
    pub fn parse(raw: &str) -> Result<Self, Error> {
        match raw.trim().to_ascii_lowercase().as_str() {
            "bundle" => Ok(Self::Bundle),
            "clone" => Ok(Self::Clone),
            other => Err(Error::Config(format!(
                "invalid git mode {other:?}; expected \"bundle\" or \"clone\""
            ))),
        }
    }
}

/// Runtime configuration for `superschematic-tasks-runner`.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RunnerConfig {
    pub forge_url: String,
    pub forge_token: Option<String>,
    pub pods_url: String,
    pub pods_token: Option<String>,
    pub pods_template_id: Option<String>,
    pub pods_image_ref: String,
    pub pods_trust_class: String,
    pub name: String,
    pub trust_class: String,
    pub platform: String,
    pub section: String,
    pub task_file: String,
    pub plan_bin: String,
    pub plan_image_digest: Option<String>,
    pub output_store: PathBuf,
    pub cores: u32,
    pub memory_gb: u32,
    pub labels: Vec<String>,
    pub poll_interval_ms: u64,
    pub git_mode: GitMode,
    pub pod_ready_timeout_secs: u64,
    pub once: bool,
}

/// Outcome of CLI argument parsing.
#[derive(Debug, Clone, PartialEq, Eq)]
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
        "Usage: superschematic-tasks-runner --forge-url <URL> --pods-url <URL> [OPTIONS]",
        "",
        "Optional CI runner service that claims checks from a forge, executes",
        "superschematic tasks in isolated pods, and reports plans and results.",
        "",
        "Required:",
        "  --forge-url <URL>             Base URL of the forge HTTP API",
        "  --pods-url <URL>              Base URL of the pods compute backend API",
        "",
        "Options:",
        "  --forge-token <TOKEN>         Optional Bearer token for the forge API",
        "  --pods-token <TOKEN>          Optional Bearer token for the pods API",
        "  --pods-template-id <ID>       Existing pod template ID (auto-creates one if omitted)",
        "  --pods-image-ref <REF>        Image reference when creating a pod template [default: local:shell]",
        "  --pods-trust-class <CLASS>    Pod backend trustClass [default: untrusted]",
        "  --name <NAME>                 Runner name [default: tasks-runner-1]",
        "  --trust-class <CLASS>         Forge runner trustClass [default: untrusted-ci]",
        "  --platform <OS/ARCH>          Runner platform [default: host os/arch]",
        "  --section <NAME>              Task file section name for runner metadata [default: runner]",
        "  --task-file <PATH>            Repository-relative path to tasks.json [default: ci/tasks.json]",
        "  --plan-bin <BIN>              Binary invoked inside pods to plan tasks [default: superschematic]",
        "  --plan-image-digest <DIGEST>  Fallback image digest reported for plan checks",
        "  --output-store <DIR>          Directory for cached plans and output blobs [default: <temp>/superschematic-tasks-runner]",
        "  --cores <N>                   Advertised runner CPU cores [default: 4]",
        "  --memory-gb <N>               Advertised runner memory in GB [default: 8]",
        "  --label <LABEL>               Runner label (repeatable)",
        "  --poll-interval-ms <MS>       Claim poll interval in milliseconds [default: 500]",
        "  --git-mode <bundle|clone>     How sources enter pods (env: TASKS_RUNNER_GIT_MODE) [default: bundle]",
        "  --pod-ready-timeout-secs <N>  Seconds to wait for pod readiness (env: TASKS_RUNNER_POD_READY_TIMEOUT_SECS) [default: 240]",
        "  --once                        Drain available checks until claim returns null, then exit 0",
        "  -h, --help                    Print this help text",
    ]
    .join("\n")
}

/// Parses CLI arguments (excluding argv[0]) into [`ParsedArgs`].
pub fn parse_args<I, S>(args: I) -> Result<ParsedArgs, Error>
where
    I: IntoIterator<Item = S>,
    S: AsRef<str>,
{
    let mut forge_url: Option<String> = None;
    let mut forge_token: Option<String> = None;
    let mut pods_url: Option<String> = None;
    let mut pods_token: Option<String> = None;
    let mut pods_template_id: Option<String> = None;
    let mut pods_image_ref = String::from("local:shell");
    let mut pods_trust_class = String::from("untrusted");
    let mut name = String::from("tasks-runner-1");
    let mut trust_class = String::from("untrusted-ci");
    let mut platform = default_host_platform();
    let mut section = String::from("runner");
    let mut task_file = String::from("ci/tasks.json");
    let mut plan_bin = String::from("superschematic");
    let mut plan_image_digest: Option<String> = None;
    let mut output_store = std::env::temp_dir().join("superschematic-tasks-runner");
    let mut cores: u32 = 4;
    let mut memory_gb: u32 = 8;
    let mut labels: Vec<String> = Vec::new();
    let mut poll_interval_ms: u64 = 500;
    let mut git_mode = match std::env::var("TASKS_RUNNER_GIT_MODE") {
        Ok(raw) if !raw.trim().is_empty() => GitMode::parse(&raw)?,
        _ => GitMode::Bundle,
    };
    let mut pod_ready_timeout_secs: u64 = match std::env::var("TASKS_RUNNER_POD_READY_TIMEOUT_SECS")
    {
        Ok(raw) if !raw.trim().is_empty() => raw.trim().parse::<u64>().map_err(|_| {
            Error::Config(format!(
                "invalid TASKS_RUNNER_POD_READY_TIMEOUT_SECS {raw:?}"
            ))
        })?,
        _ => 240,
    };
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
            "--forge-url" => forge_url = Some(next_val(&mut i, inline_val)?),
            "--forge-token" => forge_token = Some(next_val(&mut i, inline_val)?),
            "--pods-url" => pods_url = Some(next_val(&mut i, inline_val)?),
            "--pods-token" => pods_token = Some(next_val(&mut i, inline_val)?),
            "--pods-template-id" => pods_template_id = Some(next_val(&mut i, inline_val)?),
            "--pods-image-ref" => pods_image_ref = next_val(&mut i, inline_val)?,
            "--pods-trust-class" => pods_trust_class = next_val(&mut i, inline_val)?,
            "--name" => name = next_val(&mut i, inline_val)?,
            "--trust-class" => trust_class = next_val(&mut i, inline_val)?,
            "--platform" => platform = next_val(&mut i, inline_val)?,
            "--section" => section = next_val(&mut i, inline_val)?,
            "--task-file" => task_file = next_val(&mut i, inline_val)?,
            "--plan-bin" => plan_bin = next_val(&mut i, inline_val)?,
            "--plan-image-digest" => plan_image_digest = Some(next_val(&mut i, inline_val)?),
            "--output-store" => output_store = PathBuf::from(next_val(&mut i, inline_val)?),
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
            "--label" => labels.push(next_val(&mut i, inline_val)?),
            "--poll-interval-ms" => {
                let raw = next_val(&mut i, inline_val)?;
                poll_interval_ms = raw
                    .parse::<u64>()
                    .map_err(|_| Error::Config(format!("invalid --poll-interval-ms {raw:?}")))?;
            }
            "--git-mode" => {
                let raw = next_val(&mut i, inline_val)?;
                git_mode = GitMode::parse(&raw)?;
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
    let pods_url = pods_url
        .filter(|s| !s.is_empty())
        .ok_or_else(|| Error::Config("--pods-url is required".into()))?;
    if cores == 0 {
        return Err(Error::Config("--cores must be at least 1".into()));
    }
    if memory_gb == 0 {
        return Err(Error::Config("--memory-gb must be at least 1".into()));
    }
    if pod_ready_timeout_secs == 0 {
        return Err(Error::Config(
            "--pod-ready-timeout-secs must be at least 1".into(),
        ));
    }

    Ok(ParsedArgs::Run(Box::new(RunnerConfig {
        forge_url,
        forge_token,
        pods_url,
        pods_token,
        pods_template_id,
        pods_image_ref,
        pods_trust_class,
        name,
        trust_class,
        platform,
        section,
        task_file,
        plan_bin,
        plan_image_digest,
        output_store,
        cores,
        memory_gb,
        labels,
        poll_interval_ms,
        git_mode,
        pod_ready_timeout_secs,
        once,
    })))
}
