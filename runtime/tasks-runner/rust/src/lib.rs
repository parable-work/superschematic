//! Optional CI runner service for superschematic Tasks.
//!
//! Claims checks from a schema-defined forge HTTP API (`tasks-forge-api`),
//! provisions isolated execution pods via the schema-defined sandbox compute
//! API (`tasks-sandbox-api`, `/api/v1/pods`), decodes `tasks.json` and
//! `tasks plan` outputs with `superschematic-tasks`, restores and captures
//! declared task outputs, and reports plans and results back to the forge.

pub mod config;
pub mod error;
pub mod forge;
pub mod health;
pub mod plan;
pub mod pods;
pub mod runner;
pub mod store;

pub use config::{
    default_host_platform, load_config, parse_args, parse_args_with_env, parse_cache_mount_entry,
    parse_cache_mount_list, parse_git_mode, parse_image_map_entry, parse_image_map_list, usage,
    CacheMountSpec, GitMode, GitTransferMode, ParsedArgs, RunnerConfig, RunnerServiceStatus,
    TasksRunnerEnvConfig, DEFAULT_INLINE_FILE_LIMIT_BYTES,
};
pub use error::Error;
pub use forge::{ForgeClient, ServiceSpec};
pub use health::{health_router, shutdown_signal, HealthServer, RunnerStateHandle};
pub use plan::translate_plan;
pub use pods::{
    CredentialBindingSpec, PodResourcesInput, PodsClient, ServiceContainerSpec, TransferDirection,
    TransferView,
};
pub use runner::{
    build_pack_paths_script, build_task_run_script, canonical_paths_digest_from_archive, Runner,
};
pub use store::{
    open_output_store, open_output_store_with_auth, sha256_file, HttpObjectStore, LocalFileStore,
    OutputStore, DEFAULT_GCS_METADATA_URL,
};
