//! Thread-safe Cranelift JIT engine, RAII module lifecycle management, and
//! ahead-of-time native object (`.o`) emitter.

use std::collections::HashMap;
use std::mem;
use std::sync::Arc;

use cranelift_jit::{JITBuilder, JITModule};
use superschematic_schema_runtime::{UnknownFields, ValidationErrors};

#[cfg(feature = "arrow")]
use arrow_array::{BooleanArray, RecordBatch};

use crate::cache::ModuleCache;
use crate::codegen::{emit_filter_module, emit_type_module, native_isa, CompileOptions};
use crate::filter::{BoundFilterPlan, FilterExpr, FilterRowView};
use crate::plan::{SchemaHash, TypePlan, DEFAULT_METADATA_KEY_PREFIX};
use crate::runtime_helpers::{
    register_runtime_symbols, DecodeContext, DispatchFn, FilterContext, NestedDispatcherMap,
    RowSink,
};
use crate::schema::{ArrowProjectionDocument, SchemaDocument};
use crate::validate::ValidationOnlySink;
use crate::DataplaneError;

#[cfg(feature = "arrow")]
use crate::arrow_sink::{ArrowBatchSink, ArrowBatchView, ChildTableSpec, CompiledExplodedPipeline};

type DecodeRowFn = unsafe extern "C" fn(*const u8, usize, *mut DecodeContext<'_>) -> i32;
type EvalFilterFn = unsafe extern "C" fn(*const FilterContext<'_>) -> i32;

/// Native machine-code module compiled for one [`TypePlan`].
///
/// The compiled executable pages stay alive for the lifetime of `CompiledType`
/// and are reclaimed safely via [`JITModule::free_memory`] when the final
/// [`Arc<CompiledType>`] is dropped.
pub struct CompiledType {
    plan: TypePlan,
    // Option allows `Drop` to take ownership and free executable JIT pages.
    module: Option<JITModule>,
    dispatch_fn: DispatchFn,
    decode_row_fn: DecodeRowFn,
    nested_dispatchers: NestedDispatcherMap,
    dispatch_symbol: String,
    decode_row_symbol: String,
    clif_ir: String,
}

// SAFETY: Once `finalize_definitions()` has completed, the generated RX code
// pages are immutable and re-entrant across threads. All mutable execution
// state lives in stack-allocated `DecodeContext` passed per call.
unsafe impl Send for CompiledType {}
unsafe impl Sync for CompiledType {}

impl Drop for CompiledType {
    fn drop(&mut self) {
        if let Some(module) = self.module.take() {
            // SAFETY: `CompiledType` owns the only copies of `dispatch_fn` and
            // `decode_row_fn`, and `Drop` runs only after every `Arc` reference
            // has exited, so no thread can execute these code pages anymore.
            unsafe {
                module.free_memory();
            }
        }
    }
}

impl CompiledType {
    /// Compiles `plan` directly into executable native machine code on the host ISA.
    pub fn compile(plan: TypePlan, opts: &CompileOptions) -> Result<Self, DataplaneError> {
        let isa = native_isa(opts, true)?;
        let mut builder = JITBuilder::with_isa(isa, cranelift_module::default_libcall_names());
        register_runtime_symbols(&mut builder);
        let mut module = JITModule::new(builder);

        let emitted = emit_type_module(&mut module, &plan, opts)?;
        module
            .finalize_definitions()
            .map_err(|e| DataplaneError::Codegen(format!("finalize JIT definitions: {e}")))?;

        let dispatch_ptr = module.get_finalized_function(emitted.dispatch_id);
        let decode_ptr = module.get_finalized_function(emitted.decode_row_id);

        // SAFETY: Signatures match `emit_dispatch_fn` and `emit_decode_row_fn`.
        let dispatch_fn: DispatchFn = unsafe { mem::transmute(dispatch_ptr) };
        let decode_row_fn: DecodeRowFn = unsafe { mem::transmute(decode_ptr) };

        let mut nested_dispatchers = HashMap::with_capacity(emitted.nested_dispatchers.len());
        for (sub_hash, sub_id, _sub_sym) in emitted.nested_dispatchers {
            let sub_ptr = module.get_finalized_function(sub_id);
            let sub_fn: DispatchFn = unsafe { mem::transmute(sub_ptr) };
            nested_dispatchers.insert(sub_hash, sub_fn);
        }

        Ok(Self {
            plan,
            module: Some(module),
            dispatch_fn,
            decode_row_fn,
            nested_dispatchers,
            dispatch_symbol: emitted.dispatch_symbol,
            decode_row_symbol: emitted.decode_row_symbol,
            clif_ir: emitted.clif_ir,
        })
    }

    /// Number of nested object Cranelift SWAR dispatchers compiled into this module.
    pub fn nested_dispatch_count(&self) -> usize {
        self.nested_dispatchers.len()
    }

    #[cfg(feature = "arrow")]
    pub(crate) fn nested_dispatchers(&self) -> &NestedDispatcherMap {
        &self.nested_dispatchers
    }

    pub fn plan(&self) -> &TypePlan {
        &self.plan
    }

    pub fn hash(&self) -> SchemaHash {
        self.plan.hash
    }

    pub fn dispatch_symbol(&self) -> &str {
        &self.dispatch_symbol
    }

    pub fn decode_row_symbol(&self) -> &str {
        &self.decode_row_symbol
    }

    /// Textual Cranelift CLIF IR (non-empty when [`CompileOptions::capture_clif`] is true).
    pub fn clif_ir(&self) -> &str {
        &self.clif_ir
    }

    /// Executes the Cranelift-compiled word-comparing field dispatcher.
    #[inline]
    pub fn dispatch_field(&self, key: &[u8]) -> Option<usize> {
        let idx = unsafe { (self.dispatch_fn)(key.as_ptr(), key.len()) };
        if idx >= 0 {
            Some(idx as usize)
        } else {
            None
        }
    }

    /// Executes the Cranelift-compiled streaming kernel for one JSON row using a
    /// reusable [`DecodeContext`] (avoiding per-row scratch allocations in batch loops).
    pub(crate) fn run_row_with_ctx(
        &self,
        json: &[u8],
        ctx: &mut DecodeContext<'_>,
    ) -> Result<(), DataplaneError> {
        ctx.scan_error = None;
        ctx.sink_error = None;
        let rc = unsafe { (self.decode_row_fn)(json.as_ptr(), json.len(), ctx) };
        match rc {
            0 | 1 => Ok(()),
            -1 => Err(DataplaneError::Scan(ctx.scan_error.take().unwrap_or(
                crate::scanner::ScanError {
                    offset: 0,
                    message: "JSON scan failed",
                },
            ))),
            -2 => Err(DataplaneError::Sink(
                ctx.sink_error
                    .take()
                    .unwrap_or_else(|| "row sink failed".to_owned()),
            )),
            other => Err(DataplaneError::Codegen(format!(
                "unexpected JIT decode return code: {other}"
            ))),
        }
    }

    /// Executes the Cranelift-compiled streaming kernel for one JSON row into a
    /// caller-provided [`RowSink`].
    pub fn decode_row_into(
        &self,
        json: &[u8],
        sink: &mut dyn RowSink,
        unknown_fields: UnknownFields,
        errors: &mut ValidationErrors,
        validate: bool,
    ) -> Result<(), DataplaneError> {
        let mut ctx = DecodeContext::new(&self.plan, sink, unknown_fields, errors, validate)
            .with_nested_dispatchers(&self.nested_dispatchers);
        self.run_row_with_ctx(json, &mut ctx)
    }

    /// Validates one JSON payload zero-DOM, returning `ValidationErrors`
    /// matching `superschematic-schema-runtime`.
    pub fn validate_json_bytes(
        &self,
        json: &[u8],
        unknown_fields: UnknownFields,
    ) -> Result<ValidationErrors, DataplaneError> {
        let mut errors = ValidationErrors::new();
        let mut sink = ValidationOnlySink;
        self.decode_row_into(json, &mut sink, unknown_fields, &mut errors, true)?;
        Ok(errors)
    }

    /// Streams newline-delimited JSON (JSONL) directly through the Cranelift
    /// JIT kernel into an Apache Arrow [`RecordBatch`] without DOM allocation.
    #[cfg(feature = "arrow")]
    pub fn decode_jsonl_to_arrow(&self, jsonl: &[u8]) -> Result<RecordBatch, DataplaneError> {
        let estimated_rows = (jsonl.len() / 256).max(64);
        let mut sink = ArrowBatchSink::new(&self.plan, estimated_rows)
            .with_nested_dispatchers(self.nested_dispatchers.clone());
        let mut errors = ValidationErrors::new();
        let mut ctx = DecodeContext::new(
            &self.plan,
            &mut sink,
            UnknownFields::Allow,
            &mut errors,
            false,
        )
        .with_nested_dispatchers(&self.nested_dispatchers);
        for line in jsonl.split(|&b| b == b'\n') {
            let trimmed = trim_ascii_ws(line);
            if trimmed.is_empty() {
                continue;
            }
            self.run_row_with_ctx(trimmed, &mut ctx)?;
        }
        drop(ctx);
        sink.finish()
    }

    /// Streams JSONL into an Apache Arrow [`RecordBatch`] while validating
    /// every row zero-DOM, returning both the batch and `(row_index, ValidationErrors)`
    /// for any invalid rows.
    #[cfg(feature = "arrow")]
    pub fn decode_jsonl_to_arrow_validated(
        &self,
        jsonl: &[u8],
        unknown_fields: UnknownFields,
    ) -> Result<(RecordBatch, Vec<(usize, ValidationErrors)>), DataplaneError> {
        let estimated_rows = (jsonl.len() / 256).max(64);
        let mut sink = ArrowBatchSink::new(&self.plan, estimated_rows)
            .with_nested_dispatchers(self.nested_dispatchers.clone());
        let mut row_errors = Vec::new();
        let mut errors = ValidationErrors::new();
        let mut ctx = DecodeContext::new(&self.plan, &mut sink, unknown_fields, &mut errors, true)
            .with_nested_dispatchers(&self.nested_dispatchers);
        let mut row_idx = 0_usize;
        for line in jsonl.split(|&b| b == b'\n') {
            let trimmed = trim_ascii_ws(line);
            if trimmed.is_empty() {
                continue;
            }
            self.run_row_with_ctx(trimmed, &mut ctx)?;
            if !ctx.errors.is_empty() {
                row_errors.push((row_idx, std::mem::take(ctx.errors)));
            }
            row_idx += 1;
        }
        drop(ctx);
        let batch = sink.finish()?;
        Ok((batch, row_errors))
    }
}

/// One request's immutable binding to a shared native predicate. The module
/// cache never owns the plan or either table of request literals.
pub struct CompiledFilter {
    plan: BoundFilterPlan,
    words: Vec<u64>,
    code: Arc<FilterCode>,
}

struct FilterCode {
    literal_words: usize,
    module: Option<JITModule>,
    eval_fn: EvalFilterFn,
    symbol: String,
    clif_ir: String,
}

// SAFETY: Finalized code is immutable. All mutable state and operands are
// supplied by the caller's FilterContext on each evaluation.
unsafe impl Send for FilterCode {}
unsafe impl Sync for FilterCode {}

impl Drop for FilterCode {
    fn drop(&mut self) {
        if let Some(module) = self.module.take() {
            // SAFETY: Every binding retains its own Arc while using eval_fn.
            unsafe {
                module.free_memory();
            }
        }
    }
}

impl FilterCode {
    fn compile(plan: &BoundFilterPlan, opts: &CompileOptions) -> Result<Self, DataplaneError> {
        let isa = native_isa(opts, true)?;
        let mut builder = JITBuilder::with_isa(isa, cranelift_module::default_libcall_names());
        register_runtime_symbols(&mut builder);
        let mut module = JITModule::new(builder);

        let emitted = emit_filter_module(&mut module, plan, opts)?;
        module
            .finalize_definitions()
            .map_err(|e| DataplaneError::Codegen(format!("finalize filter JIT: {e}")))?;

        let ptr = module.get_finalized_function(emitted.eval_id);
        let eval_fn: EvalFilterFn = unsafe { mem::transmute(ptr) };

        Ok(Self {
            literal_words: emitted.literal_words,
            module: Some(module),
            eval_fn,
            symbol: emitted.eval_symbol,
            clif_ir: emitted.clif_ir,
        })
    }
}

impl CompiledFilter {
    pub fn compile(plan: BoundFilterPlan, opts: &CompileOptions) -> Result<Self, DataplaneError> {
        let code = Arc::new(FilterCode::compile(&plan, opts)?);
        Self::bind(plan, code)
    }

    fn bind(plan: BoundFilterPlan, code: Arc<FilterCode>) -> Result<Self, DataplaneError> {
        let mut words = Vec::with_capacity(code.literal_words);
        plan.root.write_literals(&mut words);
        if words.len() != code.literal_words {
            return Err(DataplaneError::Codegen(
                "filter literal layout mismatch".into(),
            ));
        }
        Ok(Self { plan, words, code })
    }

    pub fn symbol(&self) -> &str {
        &self.code.symbol
    }

    pub fn clif_ir(&self) -> &str {
        &self.code.clif_ir
    }

    /// Evaluates the compiled filter against one [`FilterRowView`].
    #[inline]
    pub fn eval_row(&self, row: &dyn FilterRowView) -> bool {
        let ctx = FilterContext {
            numeric_literals: self.words.as_ptr(),
            plan: &self.plan,
            row,
        };
        // SAFETY: The borrow keeps the code and both literal tables alive.
        // bind verified every fixed-offset numeric load fits in words.
        unsafe { (self.code.eval_fn)(&ctx) != 0 }
    }

    /// Evaluates the compiled filter across every row of an Apache Arrow
    /// [`RecordBatch`], producing a selection [`BooleanArray`].
    #[cfg(feature = "arrow")]
    pub fn filter_record_batch(&self, batch: &RecordBatch) -> BooleanArray {
        let num_rows = batch.num_rows();
        let mut view = ArrowBatchView::new(batch);
        let mut out = Vec::with_capacity(num_rows);
        for row_idx in 0..num_rows {
            view.set_row(row_idx);
            out.push(self.eval_row(&view));
        }
        BooleanArray::from(out)
    }

    /// Evaluates the compiled filter over `batch` and compacts the batch to
    /// contain only matching rows.
    #[cfg(feature = "arrow")]
    pub fn compact_record_batch(&self, batch: &RecordBatch) -> Result<RecordBatch, DataplaneError> {
        let mask = self.filter_record_batch(batch);
        crate::arrow_sink::filter_record_batch_by_mask(batch, &mask)
    }
}

/// Ahead-of-time native object file (`.o`) produced via `cranelift-object`.
#[cfg(feature = "aot")]
#[derive(Debug, Clone)]
pub struct AotArtifact {
    pub object_bytes: Vec<u8>,
    pub target_triple: String,
    pub dispatch_symbol: String,
    pub decode_row_symbol: String,
    pub nested_dispatch_symbols: Vec<String>,
    pub clif_ir: String,
}

/// Content-addressed cache and entry point for compiling superschematic schemas
/// and filters into Cranelift native code.
pub struct DataplaneEngine {
    opts: CompileOptions,
    types: ModuleCache<CompiledType>,
    filters: ModuleCache<FilterCode>,
}

impl Default for DataplaneEngine {
    fn default() -> Self {
        Self::new()
    }
}

impl DataplaneEngine {
    pub fn new() -> Self {
        Self::with_options(CompileOptions::default())
    }

    pub fn with_options(opts: CompileOptions) -> Self {
        Self {
            opts,
            types: ModuleCache::new(),
            filters: ModuleCache::new(),
        }
    }

    /// Compiles (or returns from cache) a type from superschematic Schema IR JSON.
    pub fn compile_ir_json(
        &self,
        schema_json: &str,
        type_name: &str,
    ) -> Result<Arc<CompiledType>, DataplaneError> {
        let doc: SchemaDocument = serde_json::from_str(schema_json)
            .map_err(|e| DataplaneError::InvalidSchema(format!("parse schema IR JSON: {e}")))?;
        let plan = TypePlan::from_ir_schema(&doc, type_name)?;
        self.compile_type_plan(plan)
    }

    /// Compiles (or returns from cache) a `sqlgen` Arrow projection schema JSON.
    pub fn compile_arrow_projection_json(
        &self,
        arrow_json: &str,
        metadata_prefix: Option<&str>,
    ) -> Result<Arc<CompiledType>, DataplaneError> {
        let doc: ArrowProjectionDocument = serde_json::from_str(arrow_json).map_err(|e| {
            DataplaneError::InvalidSchema(format!("parse Arrow projection JSON: {e}"))
        })?;
        let prefix = metadata_prefix.unwrap_or(DEFAULT_METADATA_KEY_PREFIX);
        let plan = TypePlan::from_arrow_projection(&doc, prefix)?;
        self.compile_type_plan(plan)
    }

    /// Compiles (or returns from cache) a pre-built [`TypePlan`].
    pub fn compile_type_plan(&self, plan: TypePlan) -> Result<Arc<CompiledType>, DataplaneError> {
        self.types
            .get_or_compile(plan.hash, || CompiledType::compile(plan, &self.opts))
    }

    /// Binds this request's literals to code shared by filters of the same shape.
    pub fn compile_filter(
        &self,
        plan: &TypePlan,
        expr: &FilterExpr,
    ) -> Result<Arc<CompiledFilter>, DataplaneError> {
        let bound = BoundFilterPlan::bind(plan, expr)?;
        let code = self
            .filters
            .get_or_compile(bound.hash, || FilterCode::compile(&bound, &self.opts))?;
        Ok(Arc::new(CompiledFilter::bind(bound, code)?))
    }

    /// Compiles a single-pass exploded JSONL -> Apache Arrow pipeline that
    /// splits one or more array fields on `parent_plan` into normalized child
    /// Arrow `RecordBatch`es, each backed by its own Cranelift JIT kernel.
    #[cfg(feature = "arrow")]
    pub fn compile_exploded_pipeline(
        &self,
        parent_plan: TypePlan,
        child_specs: &[ChildTableSpec],
    ) -> Result<CompiledExplodedPipeline, DataplaneError> {
        let parent = self.compile_type_plan(parent_plan)?;
        CompiledExplodedPipeline::build(self, parent, child_specs)
    }

    /// Emits a linkable ahead-of-time native object file (`.o`, ELF/Mach-O/COFF)
    /// for `plan` using `cranelift-object`.
    ///
    /// Pass `target_triple: None` for the host ISA or `Some("x86_64-unknown-linux-gnu")` /
    /// `Some("aarch64-unknown-linux-gnu")` to cross-compile.
    #[cfg(feature = "aot")]
    pub fn emit_object(
        &self,
        plan: &TypePlan,
        target_triple: Option<&str>,
    ) -> Result<AotArtifact, DataplaneError> {
        use cranelift_object::{ObjectBuilder, ObjectModule};

        let isa = match target_triple {
            Some(triple) => crate::codegen::target_isa_for_triple(triple, &self.opts)?,
            None => native_isa(&self.opts, false)?,
        };
        let triple_str = isa.triple().to_string();
        let name = format!(
            "superschematic_{}",
            crate::codegen::sanitize_symbol(&plan.name)
        );
        let builder = ObjectBuilder::new(isa, name, cranelift_module::default_libcall_names())
            .map_err(|e| DataplaneError::Codegen(format!("ObjectBuilder::new: {e}")))?;
        let mut module = ObjectModule::new(builder);
        let emitted = emit_type_module(&mut module, plan, &self.opts)?;
        let nested_dispatch_symbols = emitted
            .nested_dispatchers
            .into_iter()
            .map(|(_, _, sym)| sym)
            .collect();
        let product = module.finish();
        let object_bytes = product
            .emit()
            .map_err(|e| DataplaneError::Codegen(format!("emit object bytes: {e}")))?;
        Ok(AotArtifact {
            object_bytes,
            target_triple: triple_str,
            dispatch_symbol: emitted.dispatch_symbol,
            decode_row_symbol: emitted.decode_row_symbol,
            nested_dispatch_symbols,
            clif_ir: emitted.clif_ir,
        })
    }

    /// Number of cached compiled type modules currently held by this engine.
    pub fn cached_types(&self) -> usize {
        self.types.len()
    }

    /// Number of cached native filter shapes, independent of bound values.
    pub fn cached_filters(&self) -> usize {
        self.filters.len()
    }

    /// Evicts all cached compiled modules, reclaiming their executable JIT pages
    /// once active callers drop their [`Arc`] handles.
    pub fn clear_cache(&self) {
        self.types.clear();
        self.filters.clear();
    }
}

#[cfg(feature = "arrow")]
#[inline]
fn trim_ascii_ws(mut bytes: &[u8]) -> &[u8] {
    while let Some(&first) = bytes.first() {
        if first.is_ascii_whitespace() {
            bytes = &bytes[1..];
        } else {
            break;
        }
    }
    while let Some(&last) = bytes.last() {
        if last.is_ascii_whitespace() {
            bytes = &bytes[..bytes.len() - 1];
        } else {
            break;
        }
    }
    bytes
}
