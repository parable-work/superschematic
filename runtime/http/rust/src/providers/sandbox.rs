//! The sandbox provider (D159): where an agent run's instance runs
//! (D158). The dispatcher starts a fresh instance per run with the run's
//! token, the MCP URL and the credential references, and cancels it when
//! the run stops; only what the instance wrote through the API outlives
//! it.

use async_trait::async_trait;
use serde::{Deserialize, Serialize};
use std::collections::BTreeMap;
use std::time::SystemTime;

use super::SecretValue;
use crate::BoxError;

/// The limits a provider enforces on an instance.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SandboxLimits {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub wall_seconds: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub cpu_seconds: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub memory_mb: Option<u64>,
}

/// Returns default resource limits for a named container sizing tier (`lite`, `standard-1`, `standard-2`).
pub fn sandbox_size_preset(size: &str) -> Option<SandboxLimits> {
    match size {
        "lite" => Some(SandboxLimits {
            wall_seconds: Some(300),
            cpu_seconds: Some(60),
            memory_mb: Some(512),
        }),
        "standard-1" => Some(SandboxLimits {
            wall_seconds: Some(1800),
            cpu_seconds: Some(600),
            memory_mb: Some(4096),
        }),
        "standard-2" => Some(SandboxLimits {
            wall_seconds: Some(3600),
            cpu_seconds: Some(1200),
            memory_mb: Some(8192),
        }),
        _ => None,
    }
}

/// Reports whether a capability profile enables internet egress by default.
pub fn default_internet_for_profile(profile: &str) -> bool {
    matches!(profile, "browser" | "credentialed" | "full")
}

/// Reports whether a capability profile allows local shell execution (`bash`).
pub fn profile_allows_bash(profile: &str) -> bool {
    matches!(profile, "coding" | "code-dev" | "full")
}

/// What one run's instance gets.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct SandboxSpec {
    /// The run the instance serves, which its records name.
    pub run_id: String,
    /// What the instance runs: an image for a container platform, a
    /// program for a local process.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub image: Option<String>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub command: Vec<String>,
    /// Plain settings: the MCP URL, the definition's version.
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub env: BTreeMap<String, String>,
    /// Secrets the instance reads, the run token among them, which the
    /// provider passes without logging; they print masked.
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub secrets: BTreeMap<String, SecretValue>,
    pub limits: SandboxLimits,
    /// Capability profile (`readonly`, `app-only`, `browser`, `code-dev`, `full`).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub capability_profile: Option<String>,
    /// Whether outbound internet egress is enabled for this sandbox.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub enable_internet: Option<bool>,
    /// Container sizing tier (`lite`, `standard-1`, `standard-2`).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub size: Option<String>,
}

/// A started instance.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SandboxInstance {
    pub id: String,
    #[serde(with = "super::time")]
    pub started_at: SystemTime,
}

/// Where an instance stands.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum SandboxState {
    Starting,
    Running,
    Succeeded,
    Failed,
    Cancelled,
}

/// An instance's state.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SandboxStatus {
    pub id: String,
    pub state: SandboxState,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub exit_code: Option<i32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub detail: Option<String>,
}

/// An amount a provider charges, as a decimal string, and its currency.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct Amount {
    pub value: String,
    pub currency: String,
}

/// What an instance cost so far, for the Budget behaviour (D104).
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SandboxCost {
    pub id: String,
    pub wall_seconds: f64,
    pub cpu_seconds: f64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub amount: Option<Amount>,
}

/// A sandbox provider.
#[async_trait]
pub trait SandboxProvider: Send + Sync {
    async fn start(&self, spec: &SandboxSpec) -> Result<SandboxInstance, BoxError>;
    /// Stops the instance; cancelling one that has stopped does nothing.
    async fn cancel(&self, id: &str) -> Result<(), BoxError>;
    async fn status(&self, id: &str) -> Result<SandboxStatus, BoxError>;
    async fn cost(&self, id: &str) -> Result<SandboxCost, BoxError>;
}

/// Current wire protocol version negotiated by [`RemoteAgentLauncher`] (#930).
pub const REMOTE_AGENT_PROTOCOL_VERSION: u32 = 1;

/// Reports whether `image` is a digest-pinned container image reference
/// (`<repo>@sha256:<64 lowercase hex chars>`) (#930).
pub fn is_digest_pinned_image(image: &str) -> bool {
    let Some((repo, digest)) = image.split_once("@sha256:") else {
        return false;
    };
    !repo.is_empty()
        && !repo.chars().any(char::is_whitespace)
        && !repo.contains('@')
        && digest.len() == 64
        && digest
            .bytes()
            .all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
}

/// What a one-way remote agent handoff receives (#930).
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct RemoteAgentLaunchSpec {
    /// Protocol version negotiated before launch; unknown versions fail closed.
    pub protocol_version: u32,
    /// Logical agent identity used for single-instance convergence.
    pub agent_id: String,
    /// Run record id being launched.
    pub run_id: String,
    /// Optional caller-supplied attempt identifier.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub attempt_id: Option<String>,
    /// Container image (digest-pinned for container substrates).
    #[serde(skip_serializing_if = "Option::is_none")]
    pub image: Option<String>,
    /// Command and arguments for process/container execution.
    #[serde(skip_serializing_if = "Vec::is_empty")]
    pub command: Vec<String>,
    /// Non-secret bootstrap settings (e.g. `AGENT_ENDPOINT`, `AGENT_RUN_ID`).
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub env: BTreeMap<String, String>,
    /// Bootstrap secrets (e.g. `AGENT_RUN_TOKEN`), delivered via immutable
    /// per-attempt secret mechanisms and never logged or persisted; prints masked.
    #[serde(skip_serializing_if = "BTreeMap::is_empty")]
    pub secrets: BTreeMap<String, SecretValue>,
    /// Optional inactivity self-reap timeout in seconds.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub idle_shutdown_seconds: Option<u64>,
    /// Mandatory substrate-level hard TTL backstop in seconds.
    pub max_lifetime_seconds: u64,
    /// When true, concurrent launches for `agent_id` converge to one live body.
    pub single_instance: bool,
    /// Optional CPU/memory limits.
    pub limits: SandboxLimits,
}

/// Result of a one-way [`RemoteAgentLauncher::launch`] handoff (#930).
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct RemoteAgentLaunchResult {
    pub attempt_id: String,
    /// True when an existing live body for `agent_id` satisfied the launch.
    pub converged: bool,
}

/// Fail-closed validation error for [`RemoteAgentLaunchSpec`] (#930).
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum RemoteAgentLaunchError {
    UnsupportedProtocol(String),
    InvalidSpec(String),
    UnpinnedImage(String),
}

impl std::fmt::Display for RemoteAgentLaunchError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            RemoteAgentLaunchError::UnsupportedProtocol(msg)
            | RemoteAgentLaunchError::InvalidSpec(msg)
            | RemoteAgentLaunchError::UnpinnedImage(msg) => f.write_str(msg),
        }
    }
}

impl std::error::Error for RemoteAgentLaunchError {}

/// Fail-closed validation shared by [`RemoteAgentLauncher`] implementations (#930).
/// Call before creating any secret or launching any compute.
pub fn validate_remote_agent_launch_spec(
    spec: &RemoteAgentLaunchSpec,
    supported_protocol_version: u32,
    require_digest_pinned_image: bool,
) -> Result<(), RemoteAgentLaunchError> {
    if spec.protocol_version != supported_protocol_version {
        return Err(RemoteAgentLaunchError::UnsupportedProtocol(format!(
            "unsupported remote agent protocolVersion {}; launcher supports {}",
            spec.protocol_version, supported_protocol_version
        )));
    }
    if spec.agent_id.trim().is_empty() {
        return Err(RemoteAgentLaunchError::InvalidSpec(
            "remote agent launch requires a non-empty agentId".into(),
        ));
    }
    if spec.run_id.trim().is_empty() {
        return Err(RemoteAgentLaunchError::InvalidSpec(
            "remote agent launch requires a non-empty runId".into(),
        ));
    }
    if spec.max_lifetime_seconds == 0 {
        return Err(RemoteAgentLaunchError::InvalidSpec(
            "remote agent launch requires a positive maxLifetimeSeconds as a mandatory substrate TTL backstop".into(),
        ));
    }
    if let Some(0) = spec.idle_shutdown_seconds {
        return Err(RemoteAgentLaunchError::InvalidSpec(
            "idleShutdownSeconds must be positive when set".into(),
        ));
    }
    if require_digest_pinned_image {
        let image = spec.image.as_deref().unwrap_or("");
        if !is_digest_pinned_image(image) {
            return Err(RemoteAgentLaunchError::UnpinnedImage(format!(
                "remote container image must be digest-pinned (<repo>@sha256:<64-hex>), got {image:?}"
            )));
        }
    }
    Ok(())
}

/// Optional one-way remote substrate provider (zero backchannel after launch, #930).
/// Once launched, status flows via Presence heartbeats and steering/stop via Lease directives.
#[async_trait]
pub trait RemoteAgentLauncher: Send + Sync {
    /// Protocol version negotiated before launch; unknown versions fail closed.
    fn protocol_version(&self) -> u32;
    /// One-way idempotent handoff to start or converge a remote body.
    async fn launch(
        &self,
        spec: &RemoteAgentLaunchSpec,
    ) -> Result<RemoteAgentLaunchResult, BoxError>;
}
