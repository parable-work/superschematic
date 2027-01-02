//! Typed Rust runtime for superschematic Tasks files (`tasks.json`) and
//! `tasks plan` outputs.
//!
//! Mirrors the Go `tasks` package byte-for-byte:
//! - Strict decoders ([`decode_file`], [`decode_plan`]) refusing unknown fields,
//!   unsupported versions, v1 feature drift, and invalid key states.
//! - Canonical JSON encoding ([`canonical_json`], [`canonical_json_value`]) and
//!   work hashing ([`File::work`], [`File::work_hash`]) independent of
//!   `serde_json/preserve_order`.
//! - Two-phase key completion ([`complete_key`]) and output content digesting
//!   ([`digest_paths`], [`digest_image`], [`digest_value`]).
//! - Repository-relative path and glob matching ([`covers`], [`match_exact`],
//!   [`may_write_under`], [`check_path`], [`check_pattern`], [`literal_prefix`],
//!   [`has_wildcard`]).

mod canonical;
mod digest;
mod error;
mod model;
mod pattern;

pub use canonical::{canonical_json, canonical_json_value, encode_indented};
pub use digest::{complete_key, digest_image, digest_paths, digest_value, AwaitedValue};
pub use digest::{digest_paths_with_matches, matched_paths};
pub use error::Error;
pub use model::{
    decode_file, decode_plan, platform_slug, split_platform, Await, Family, FamilyAfter,
    FamilyOver, FamilyUnitOverride, File, Input, Output, Plan, PlanInput, PlanTask,
    PlatformProfile, Service, Task, TaskKeyState, TestReport, Use, Work, AWAIT_BY_CONTENT,
    AWAIT_BY_KEY, EDGE_BY_COVERING, EDGE_BY_PACKAGE, EDGE_BY_UNIT, ENV_PATTERN, FAMILY_NAME_DIR,
    FAMILY_NAME_MANIFEST, FILE_VERSION, IMAGE_PATTERN, INPUT_PATH, NAME_PATTERN, OUTPUT_IMAGE,
    OUTPUT_KEY_BY_CONTENT, OUTPUT_KEY_BY_KEY, OUTPUT_PATHS, OUTPUT_VALUE, PLAN_VERSION,
    PLATFORM_PATTERN, TEST_REPORT_JUNIT,
};
pub use pattern::{
    check_path, check_pattern, covers, has_wildcard, literal_prefix, match_exact, may_write_under,
};
