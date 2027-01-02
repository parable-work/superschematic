//! Optional CI runner service for superschematic Tasks.
//!
//! Claims checks from a schema-defined forge HTTP API (`tasks-forge-api`),
//! executes tasks either in isolated pods via the schema-defined sandbox
//! compute API (`tasks-sandbox-api`, `--executor sandbox`) or natively in
//! isolated per-check host workspaces (`--executor host`, for native platforms
//! such as `darwin/arm64` with pinned `toolchain` digests), decodes
//! `tasks.json` and `tasks plan` outputs with `superschematic-tasks`, restores
//! and captures declared task outputs, and reports plans and results back to
//! the forge.

pub mod bundle_cache;
pub mod config;
pub mod error;
pub mod forge;
pub mod health;
pub mod host_exec;
pub mod log_stream;
pub mod plan;
pub mod pods;
mod restore;
pub mod runner;
pub mod store;
pub mod telemetry;
pub mod test_reports;
mod transfer;

pub use bundle_cache::{
    bundle_cache_key, BundleCacheStats, BundleRequest, PreparedBundle, RepoBundleCache,
    DEFAULT_BUNDLE_CACHE_MAX_AGE, DEFAULT_BUNDLE_CACHE_MAX_ENTRIES,
};
pub use config::{
    default_host_platform, load_config, parse_args, parse_args_with_env, parse_cache_mount_entry,
    parse_cache_mount_list, parse_executor_mode, parse_git_mode, parse_host_env_allow_list,
    parse_image_map_entry, parse_image_map_list, usage, CacheMountSpec, ExecutorMode, GitMode,
    GitTransferMode, ParsedArgs, RunnerConfig, RunnerServiceStatus, TasksRunnerEnvConfig,
    DEFAULT_INLINE_FILE_LIMIT_BYTES,
};
pub use error::Error;
pub use forge::{
    AppendCheckLogInput, AppendCheckLogResult, CheckLogView, EphemeralMountSpec, ForgeClient,
    ServiceResourcesSpec, ServiceSpec, ShardingSpec,
};
pub use health::{health_router, shutdown_signal, HealthServer, RunnerStateHandle};
pub use host_exec::{
    build_host_env, collect_matching_paths, validate_claim_for_host, DEFAULT_HOST_ENV_ALLOWLIST,
    HOST_SANDBOX_LABEL,
};
pub use log_stream::{
    tail_lines_capped, DEFAULT_LIVE_LOG_FLUSH_INTERVAL, FAILURE_SUMMARY_MAX_BYTES,
    FAILURE_SUMMARY_MAX_LINES,
};
pub use plan::translate_plan;
pub use pods::{
    CredentialBindingSpec, CredentialDeliveryMode, CredentialSourceKind, PodResourcesInput,
    PodsClient, ServiceContainerSpec, TransferDirection, TransferView,
};
pub use runner::{
    build_pack_paths_script, build_shallow_checkout_script, build_task_run_script,
    canonical_paths_digest_from_archive, Runner,
};
pub use store::{
    open_output_store, open_output_store_with_auth, sha256_file, HttpObjectStore, LocalFileStore,
    OutputStore, DEFAULT_GCS_METADATA_URL,
};
pub use telemetry::{
    parse_otel_kv_list, parse_traceparent, AttrValue, MetricTemporality, SpanRecorder, Telemetry,
    TelemetryConfig, TraceContext,
};
pub use test_reports::{
    build_pack_optional_paths_script, evaluate_test_reports_in_dir, format_test_report_summary,
    parse_junit_xml, ParsedJunitReport, SkippedTestCase, TestReportEvaluation, TestReportSummary,
};
