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
pub mod plan;
pub mod pods;
pub mod runner;

pub use config::{
    default_host_platform, load_config, parse_args, parse_args_with_env, parse_git_mode, usage,
    GitMode, GitTransferMode, ParsedArgs, RunnerConfig, RunnerServiceStatus, TasksRunnerEnvConfig,
};
pub use error::Error;
pub use forge::ForgeClient;
pub use plan::translate_plan;
pub use pods::PodsClient;
pub use runner::Runner;
