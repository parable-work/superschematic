//! Cranelift-powered schema-compiled data-plane runtime for superschematic.
//!
//! Compiles superschematic Schema IR (`ir.Schema`) and `sqlgen` Arrow
//! projection schemas (`<pool>.<name>.arrow.json`) directly into native
//! `x86_64` / `aarch64` machine code using Cranelift:
//!
//! - **In-memory JIT (`cranelift-jit`)** via [`DataplaneEngine`] for dynamic
//!   streaming ingestion, zero-DOM validation, Apache Arrow `RecordBatch`
//!   materialization, and runtime-mode schema hot-reloads with zero `rustc`
//!   invocation.
//! - **Ahead-of-time native objects (`cranelift-object`)** via
//!   [`DataplaneEngine::emit_object`] for W^X-strict and distroless deployments.
//! - **Compiled filter predicates** ([`FilterExpr`] / [`CompiledFilter`])
//!   lowered into short-circuiting Cranelift basic blocks over Arrow
//!   `RecordBatch` columns or custom [`FilterRowView`] hosts.

#[cfg(feature = "arrow")]
pub mod arrow_sink;
mod cache;
pub mod codegen;
pub mod engine;
#[cfg(feature = "ffi")]
pub mod ffi;
pub mod filter;
pub mod plan;
pub mod runtime_helpers;
pub mod scalars;
pub mod scanner;
pub mod schema;
pub mod validate;

use std::fmt;

#[cfg(feature = "arrow")]
pub use arrow_sink::{ChildTableSpec, CompiledExplodedPipeline, ExplodedBatchSet};
pub use codegen::CompileOptions;
#[cfg(feature = "aot")]
pub use engine::AotArtifact;
pub use engine::{CompiledFilter, CompiledType, DataplaneEngine};
pub use filter::{BoundFilterPlan, CmpOp, FilterExpr, FilterRowView, StrOp};
pub use plan::{
    FieldPlan, FieldValueKind, ScalarKind, SchemaHash, TemporalFormat, TypePlan, ValueConstraints,
    DEFAULT_METADATA_KEY_PREFIX,
};
pub use runtime_helpers::RowSink;
pub use scanner::ScanError;
pub use schema::{
    ArrowProjectionDocument, ArrowProjectionField, CheckDef, EnumDef, EnumValueDef, FieldDef,
    ScalarDef, SchemaDocument, TypeDef, TypeRef,
};
pub use superschematic_schema_runtime::{UnknownFields, ValidationError, ValidationErrors};

/// Top-level error type for schema lowering, Cranelift compilation, scanning,
/// and sink execution.
#[derive(Debug, Clone)]
pub enum DataplaneError {
    InvalidSchema(String),
    InvalidFilter(String),
    Codegen(String),
    Scan(ScanError),
    Sink(String),
    #[cfg(feature = "arrow")]
    Arrow(String),
}

impl fmt::Display for DataplaneError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::InvalidSchema(msg) => write!(f, "invalid schema: {msg}"),
            Self::InvalidFilter(msg) => write!(f, "invalid filter: {msg}"),
            Self::Codegen(msg) => write!(f, "cranelift codegen error: {msg}"),
            Self::Scan(err) => write!(f, "{err}"),
            Self::Sink(msg) => write!(f, "sink error: {msg}"),
            #[cfg(feature = "arrow")]
            Self::Arrow(msg) => write!(f, "arrow error: {msg}"),
        }
    }
}

impl std::error::Error for DataplaneError {}
