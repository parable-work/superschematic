//! The runtime extension points (D159, D185): six interfaces a running
//! app calls, each implemented by a provider crate. A credential provider
//! ([`CredentialProvider`]), a channel adapter ([`ChannelAdapter`]), a
//! sandbox provider ([`SandboxProvider`]), a model provider
//! ([`ModelProvider`]), a file processor ([`FileProcessor`]) and a search
//! provider ([`SearchProvider`]).
//!
//! A provider crate exports `pub fn definition() -> ProviderDefinition`
//! ([`define_provider`]) and declares the same in its Cargo.toml, under
//! `[package.metadata.superschematic.provider]`, which the build reads and
//! checks against the interface's contract, as it reads a TypeScript
//! package's `package.json`. A generated server reads the providers its
//! environment configures with [`providers_from`], over the slots the API's
//! `@providers` names and the definitions of the crates its config lists,
//! each held to the manifest the build read ([`check_provider_manifest`]).
//!
//! Rust has no ambient caller (D181), so a provider does not run "within"
//! its principal: its [`ProviderContext`] carries the principal (kind
//! `extension`, subject `extension:<name>`, its role's permissions), and a
//! provider that writes through the app's repositories opens them
//! `with_access(AccessCaller::of(Some(&context.principal)))`, as an
//! operation's implementation opens them for its caller.
//!
//! The contracts are `runtime/http/testdata/runtime_contracts.json`, which
//! the Go build (`ir.RuntimeContracts`) and the TypeScript runtime hold
//! too; a test of this module reads it.

mod acp;
#[cfg(feature = "http-client")]
mod agent_runner;
mod channel;
mod contracts;
mod credentials;
mod define;
mod files;
mod model;
mod registry;
mod sandbox;
mod search;
mod secret;
mod transport;

pub use acp::{
    kill_process_group, run_acp_session, AcpCancelHandle, AcpRunnerConfig, AcpRunnerError,
    AcpSessionOutcome, AcpSessionResult, AcpTranscriptEntry, ACP_PROTOCOL_VERSION,
    DEFAULT_ACP_MAX_OUTPUT_BYTES,
};
#[cfg(feature = "http-client")]
pub use agent_runner::{
    run_agent_instance, AgentInstanceOptions, AgentInstanceResult, SandboxToolContext,
    SandboxToolHandler,
};
pub use channel::{
    ChannelAdapter, ChannelDeliveryMode, ChannelHealth, DeliveryState, DeliveryStatus,
    InboundAttachment, InboundAuthentication, InboundMessage, OptOut, OutboundMessage,
    OutboundWake, PushPlatform, SendResult, WakePriority, WakeSendResult, WebhookRequest,
};
pub use contracts::{
    contract_of, extension_subject, provider_config_field, RuntimeContract, RuntimeInterface,
    CALLER_KEY, RUNTIME_CONTRACTS,
};
pub use credentials::{
    apply_injection, use_credential, CredentialKind, CredentialListing, CredentialProvider,
    CredentialQuery, CredentialUse, CredentialWriteInput, CredentialWriteResult, Injection,
    InjectionError, InjectionRunner, InjectionTarget, UseCredential,
};
pub use define::{
    check_provider_manifest, define_provider, extension_principal, ConfigValue,
    ExtensionAuthenticator, ExtensionKey, ProviderContext, ProviderContractError, ProviderCreate,
    ProviderDefinition, ProviderInstance, ProviderSettingError, ProviderSettingSpec,
    ProviderSettings,
};
pub use files::{
    reads_media_type, ExtractedText, FileInput, FileProcessor, InspectOptions, MediaMetadata,
    Preview, PreviewOptions, SanitizeOptions, SanitizeResult,
};
pub use model::{
    estimate_message_bytes, format_resource_signals_prompt, is_context_overflow_error,
    is_unsupported_image_error, strip_unsupported_images, AgentPacing, ModelCompletion,
    ModelContentBlock, ModelEffort, ModelEmbedRequest, ModelEmbedding, ModelMessage, ModelProvider,
    ModelProviderError, ModelProviderErrorKind, ModelResourceSignals, ModelRole, ModelStop,
    ModelTool, ModelToolCall, ModelTurn, ModelUsage, UNSUPPORTED_IMAGE_PLACEHOLDER,
    VISUAL_DOCUMENT_PRESSURE_BYTES, VISUAL_IMAGE_PRESSURE_BYTES,
};
pub use registry::{
    providers_from, ConfiguredProvider, ProviderConfigError, ProviderNotConfiguredError, Providers,
    ProvidersOptions,
};
pub use sandbox::{
    default_internet_for_profile, is_digest_pinned_image, profile_allows_bash, sandbox_size_preset,
    validate_remote_agent_launch_spec, Amount, RemoteAgentLaunchError, RemoteAgentLaunchResult,
    RemoteAgentLaunchSpec, RemoteAgentLauncher, SandboxCost, SandboxInstance, SandboxLimits,
    SandboxProvider, SandboxSpec, SandboxState, SandboxStatus, REMOTE_AGENT_PROTOCOL_VERSION,
};
pub use search::{PlaceResult, PlacesQuery, SearchProvider, SearchQuery, SearchResult};
pub use secret::{SecretValue, SECRET_MASK};
pub use transport::{
    verify_hmac_sha256_hex, HttpRequest, HttpResponder, HttpStatusError, HttpTransport,
    ProviderHttpClient, RecordingHttp, PROVIDER_HTTP_TIMEOUT,
};

/// Parse a callback time at or after the epoch, including RFC 3339 offsets and
/// fractional seconds. The stricter UTC spelling of stored records is
/// unchanged.
pub fn parse_rfc3339(text: &str) -> Option<std::time::SystemTime> {
    crate::civil::parse_rfc3339(text)
}

/// Read a signed callback's RFC 3339 timestamp or the integer Unix seconds
/// used by older Rust relay fixtures. Malformed times are not epoch zero.
pub fn callback_time(value: &serde_json::Value) -> Result<std::time::SystemTime, crate::BoxError> {
    use std::time::{Duration, UNIX_EPOCH};
    value
        .as_str()
        .and_then(parse_rfc3339)
        .or_else(|| UNIX_EPOCH.checked_add(Duration::from_secs(value.as_u64()?)))
        .ok_or_else(|| "provider callback: invalid timestamp".into())
}

/// An optional operation a provider does not implement: what the default
/// of each optional method of an interface answers, a channel adapter's
/// `status` and `inbound`.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Unsupported {
    /// The interface's title, `channel adapter`.
    pub title: &'static str,
    /// The operation, `status`.
    pub operation: &'static str,
}

impl std::fmt::Display for Unsupported {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "this {} implements no {}", self.title, self.operation)
    }
}

impl std::error::Error for Unsupported {}

/// What an optional operation a provider leaves out fails with.
pub(crate) fn unsupported(title: &'static str, operation: &'static str) -> crate::BoxError {
    Box::new(Unsupported { title, operation })
}

/// RFC 3339 in UTC, to the millisecond, as the TypeScript runtime's
/// `Date` serializes: what a [`SystemTime`](std::time::SystemTime) of a
/// provider's types serializes as.
pub(crate) mod time {
    use serde::{Deserialize, Deserializer, Serializer};
    use std::time::{Duration, SystemTime, UNIX_EPOCH};

    pub fn text(time: SystemTime) -> String {
        crate::civil::wire_millis(time)
    }

    pub fn parse(text: &str) -> Option<SystemTime> {
        // Provider records use uppercase T and Z only, and millisecond precision.
        if text.as_bytes().get(10) != Some(&b'T') || !text.ends_with('Z') {
            return None;
        }
        let at = crate::civil::parse_timestamp(text, crate::civil::Syntax::Column)?;
        UNIX_EPOCH.checked_add(Duration::from_millis(at.millis().try_into().ok()?))
    }

    pub fn serialize<S: Serializer>(time: &SystemTime, s: S) -> Result<S::Ok, S::Error> {
        s.serialize_str(&text(*time))
    }

    pub fn deserialize<'de, D: Deserializer<'de>>(d: D) -> Result<SystemTime, D::Error> {
        let raw = String::deserialize(d)?;
        parse(&raw)
            .ok_or_else(|| serde::de::Error::custom(format!("{raw:?} is no RFC 3339 time in UTC")))
    }

    #[cfg(test)]
    mod tests {
        use super::*;

        #[test]
        fn a_time_reads_back_as_it_was_written() {
            let at = UNIX_EPOCH + Duration::from_millis(1_795_608_000_123);
            let written = text(at);
            assert_eq!(written, "2026-11-25T12:00:00.123Z");
            assert_eq!(parse(&written), Some(at));
            assert_eq!(parse("2026-11-25T12:00:00.123456789Z"), Some(at));
            for invalid in [
                "2026-11-25T12:00:00.Z",
                "2026-11-25T12:00:00junkZ",
                "2026-11-25T12:00:00+00:00",
                "2026-11-25 12:00:00Z",
            ] {
                assert_eq!(parse(invalid), None, "{invalid}");
            }
            assert_eq!(
                parse("2026-11-25T12:00:00Z"),
                Some(UNIX_EPOCH + Duration::from_secs(1_795_608_000))
            );
        }
    }
}
