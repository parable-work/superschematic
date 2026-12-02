//! Zero-DOM validation sink that collects `ValidationErrors` matching
//! `superschematic-schema-runtime` without materializing `serde_json::Value`.

use crate::runtime_helpers::RowSink;

/// No-op value sink used when executing the Cranelift kernel solely for
/// zero-DOM schema validation.
#[derive(Default)]
pub struct ValidationOnlySink;

impl RowSink for ValidationOnlySink {}
