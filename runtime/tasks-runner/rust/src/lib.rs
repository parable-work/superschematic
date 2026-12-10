//! Optional CI runner service for superschematic Tasks.
//!
//! Claims checks from a forge HTTP API, provisions isolated execution pods via
//! the `/api/v1/pods` backend, decodes `tasks.json` and `tasks plan` outputs
//! with `superschematic-tasks`, restores and captures declared task outputs,
//! and reports plans and results back to the forge.

pub mod config;
pub mod error;
pub mod forge;
pub mod plan;
pub mod pods;
pub mod runner;

pub use config::{default_host_platform, parse_args, usage, GitMode, ParsedArgs, RunnerConfig};
pub use error::Error;
pub use forge::ForgeClient;
pub use plan::translate_plan;
pub use pods::PodsClient;
pub use runner::Runner;
