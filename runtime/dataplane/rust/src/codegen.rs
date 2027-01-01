//! Cranelift CLIF code generator shared across both the in-memory JIT
//! (`cranelift-jit`) and ahead-of-time native object (`cranelift-object`)
//! backends via the generic `cranelift_module::Module` trait.

use std::collections::{BTreeMap, HashSet};
use std::sync::Arc;

use cranelift_codegen::ir::condcodes::{FloatCC, IntCC};
use cranelift_codegen::ir::{
    types, AbiParam, Endianness, FuncRef, InstBuilder, MemFlagsData, Signature, StackSlotData,
    StackSlotKind, Type, Value,
};
use cranelift_codegen::isa::{TargetFrontendConfig, TargetIsa};
use cranelift_codegen::settings::{self, Configurable};
use cranelift_codegen::{verify_function, Context};
use cranelift_frontend::{FunctionBuilder, FunctionBuilderContext, Switch};
use cranelift_module::{FuncId, Linkage, Module};

use crate::filter::{BoundFilterNode, BoundFilterPlan, CmpOp};
use crate::plan::{FieldValueKind, SchemaHash, TypePlan};
use crate::DataplaneError;

/// Options controlling Cranelift code generation.
#[derive(Debug, Clone)]
pub struct CompileOptions {
    /// Cranelift optimization level (`"none"`, `"speed"`, or `"speed_and_size"`).
    pub opt_level: &'static str,
    /// Run `cranelift_codegen::verify_function` on every emitted function.
    pub verify_ir: bool,
    /// Capture textual CLIF IR for debugging and inspection.
    pub capture_clif: bool,
}

impl Default for CompileOptions {
    fn default() -> Self {
        Self {
            opt_level: "speed",
            verify_ir: cfg!(debug_assertions),
            capture_clif: false,
        }
    }
}

/// Builds the host machine's native [`TargetIsa`].
///
/// `for_jit = true` configures `is_pic = false` as required by `cranelift-jit`
/// on `aarch64`, whereas AOT object emission uses `is_pic = true`.
pub fn native_isa(
    opts: &CompileOptions,
    for_jit: bool,
) -> Result<Arc<dyn TargetIsa>, DataplaneError> {
    let mut flag_builder = settings::builder();
    flag_builder
        .set("opt_level", opts.opt_level)
        .map_err(|e| DataplaneError::Codegen(format!("set opt_level: {e}")))?;
    flag_builder
        .set("use_colocated_libcalls", "false")
        .map_err(|e| DataplaneError::Codegen(format!("set use_colocated_libcalls: {e}")))?;
    flag_builder
        .set("is_pic", if for_jit { "false" } else { "true" })
        .map_err(|e| DataplaneError::Codegen(format!("set is_pic: {e}")))?;

    let isa_builder = cranelift_native::builder()
        .map_err(|msg| DataplaneError::Codegen(format!("unsupported host ISA: {msg}")))?;
    isa_builder
        .finish(settings::Flags::new(flag_builder))
        .map_err(|e| DataplaneError::Codegen(format!("finish native ISA: {e}")))
}

/// Builds a [`TargetIsa`] for an explicit target triple (used for AOT cross-compilation).
#[cfg(feature = "aot")]
pub fn target_isa_for_triple(
    triple_str: &str,
    opts: &CompileOptions,
) -> Result<Arc<dyn TargetIsa>, DataplaneError> {
    let triple: target_lexicon::Triple = triple_str.parse().map_err(|e| {
        DataplaneError::Codegen(format!("invalid target triple {triple_str:?}: {e}"))
    })?;
    let mut flag_builder = settings::builder();
    flag_builder
        .set("opt_level", opts.opt_level)
        .map_err(|e| DataplaneError::Codegen(format!("set opt_level: {e}")))?;
    flag_builder
        .set("is_pic", "true")
        .map_err(|e| DataplaneError::Codegen(format!("set is_pic: {e}")))?;
    let flags = settings::Flags::new(flag_builder);
    cranelift_codegen::isa::lookup(triple)
        .map_err(|e| DataplaneError::Codegen(format!("lookup target ISA {triple_str:?}: {e}")))?
        .finish(flags)
        .map_err(|e| DataplaneError::Codegen(format!("finish target ISA: {e}")))
}

/// Function IDs and optional textual CLIF emitted for a [`TypePlan`].
pub struct EmittedTypeFunctions {
    pub dispatch_id: FuncId,
    pub decode_row_id: FuncId,
    pub dispatch_symbol: String,
    pub decode_row_symbol: String,
    /// Native word-comparing dispatchers compiled for every nested object
    /// [`TypePlan`] reachable through `Object`, `List`, `Grid`, or `Map` fields.
    pub nested_dispatchers: Vec<(SchemaHash, FuncId, String)>,
    pub clif_ir: String,
}

/// Function ID and optional CLIF emitted for a [`BoundFilterPlan`].
pub struct EmittedFilterFunction {
    /// Required size of the request's numeric literal table, in u64 words.
    pub literal_words: usize,
    pub eval_id: FuncId,
    pub eval_symbol: String,
    pub clif_ir: String,
}

/// Sanitizes a schema type name into a portable C symbol suffix.
pub fn sanitize_symbol(name: &str) -> String {
    let mut out = String::with_capacity(name.len());
    for ch in name.chars() {
        if ch.is_ascii_alphanumeric() {
            out.push(ch.to_ascii_lowercase());
        } else {
            out.push('_');
        }
    }
    if out.is_empty() {
        out.push_str("type");
    }
    out
}

/// Compiles `dispatch_field` and `decode_row` for `plan` into any Cranelift
/// [`Module`] (`JITModule` or `ObjectModule`).
pub fn emit_type_module<M: Module>(
    module: &mut M,
    plan: &TypePlan,
    opts: &CompileOptions,
) -> Result<EmittedTypeFunctions, DataplaneError> {
    let frontend_cfg = module.target_config();
    let ptr_ty = frontend_cfg.pointer_type();
    let endianness = module.isa().endianness();
    let suffix = sanitize_symbol(&plan.name);
    let dispatch_symbol = format!("ss_dispatch_{suffix}");
    let decode_row_symbol = format!("ss_decode_row_{suffix}");

    let mut clif_ir = String::new();
    let mut ctx = module.make_context();
    let mut fb_ctx = FunctionBuilderContext::new();

    // 1. Emit `ss_dispatch_<type>(key_ptr, key_len) -> i32`.
    let dispatch_id = emit_dispatch_fn(
        module,
        &mut ctx,
        &mut fb_ctx,
        &dispatch_symbol,
        plan,
        frontend_cfg,
        ptr_ty,
        endianness,
        opts,
        &mut clif_ir,
    )?;

    // 2. Emit `ss_decode_row_<type>(input_ptr, input_len, ctx_ptr) -> i32`.
    let decode_row_id = emit_decode_row_fn(
        module,
        &mut ctx,
        &mut fb_ctx,
        &decode_row_symbol,
        dispatch_id,
        plan,
        frontend_cfg,
        ptr_ty,
        opts,
        &mut clif_ir,
    )?;

    // 3. Emit native word-comparing dispatchers for every nested object type
    // reachable from `plan` so nested struct validation and Arrow struct
    // decoding run through Cranelift SWAR dispatch instead of string scans.
    let mut nested_plans = Vec::new();
    let mut seen_hashes = HashSet::new();
    seen_hashes.insert(plan.hash);
    collect_nested_plans(plan, &mut nested_plans, &mut seen_hashes);

    let mut nested_dispatchers = Vec::with_capacity(nested_plans.len());
    for sub in nested_plans {
        let sub_suffix = sanitize_symbol(&sub.name);
        let sub_hash = &sub.hash.to_hex()[..8];
        let sub_symbol = format!("ss_dispatch_{sub_suffix}_{sub_hash}");
        let sub_id = emit_dispatch_fn(
            module,
            &mut ctx,
            &mut fb_ctx,
            &sub_symbol,
            sub,
            frontend_cfg,
            ptr_ty,
            endianness,
            opts,
            &mut clif_ir,
        )?;
        nested_dispatchers.push((sub.hash, sub_id, sub_symbol));
    }

    Ok(EmittedTypeFunctions {
        dispatch_id,
        decode_row_id,
        dispatch_symbol,
        decode_row_symbol,
        nested_dispatchers,
        clif_ir,
    })
}

fn collect_nested_plans<'a>(
    plan: &'a TypePlan,
    out: &mut Vec<&'a TypePlan>,
    seen: &mut HashSet<SchemaHash>,
) {
    for field in &plan.fields {
        collect_nested_kind(&field.kind, out, seen);
    }
}

fn collect_nested_kind<'a>(
    kind: &'a FieldValueKind,
    out: &mut Vec<&'a TypePlan>,
    seen: &mut HashSet<SchemaHash>,
) {
    match kind {
        FieldValueKind::Object(sub) => {
            if seen.insert(sub.hash) {
                out.push(sub.as_ref());
                collect_nested_plans(sub.as_ref(), out, seen);
            }
        }
        FieldValueKind::List(inner) | FieldValueKind::Grid(inner) | FieldValueKind::Map(inner) => {
            collect_nested_kind(inner, out, seen);
        }
        FieldValueKind::Scalar(_) | FieldValueKind::Enum { .. } | FieldValueKind::RequiredNull => {}
    }
}

#[allow(clippy::too_many_arguments)]
fn emit_dispatch_fn<M: Module>(
    module: &mut M,
    ctx: &mut Context,
    fb_ctx: &mut FunctionBuilderContext,
    symbol: &str,
    plan: &TypePlan,
    frontend_cfg: TargetFrontendConfig,
    ptr_ty: Type,
    endianness: Endianness,
    opts: &CompileOptions,
    clif_out: &mut String,
) -> Result<FuncId, DataplaneError> {
    let mut sig = module.make_signature();
    sig.params.push(AbiParam::new(ptr_ty)); // key_ptr
    sig.params.push(AbiParam::new(ptr_ty)); // key_len
    sig.returns.push(AbiParam::new(types::I32)); // field_idx or -1

    let func_id = module
        .declare_function(symbol, Linkage::Export, &sig)
        .map_err(|e| DataplaneError::Codegen(format!("declare {symbol}: {e}")))?;

    ctx.clear();
    ctx.func.signature = sig;

    {
        let mut b = FunctionBuilder::new(&mut ctx.func, fb_ctx);
        let entry = b.create_block();
        b.append_block_params_for_function_params(entry);
        b.switch_to_block(entry);
        b.seal_block(entry);

        let key_ptr = b.block_params(entry)[0];
        let key_len = b.block_params(entry)[1];

        let miss_block = b.create_block();

        // Bucket declared field names by exact byte length.
        let mut by_len: BTreeMap<usize, Vec<(usize, &[u8])>> = BTreeMap::new();
        for f in &plan.fields {
            by_len
                .entry(f.name.len())
                .or_default()
                .push((f.index, f.name.as_bytes()));
        }

        if by_len.is_empty() {
            b.ins().jump(miss_block, &[]);
        } else {
            let mut switch = Switch::new();
            let mut len_blocks = Vec::with_capacity(by_len.len());
            for (&len, entries) in &by_len {
                let blk = b.create_block();
                switch.set_entry(len as u128, blk);
                len_blocks.push((blk, entries.as_slice()));
            }
            switch.emit(&mut b, key_len, miss_block);

            for (blk, entries) in len_blocks {
                b.switch_to_block(blk);
                b.seal_block(blk);
                emit_length_bucket(&mut b, key_ptr, entries, miss_block, endianness);
            }
        }

        b.switch_to_block(miss_block);
        b.seal_block(miss_block);
        let neg_one = b.ins().iconst(types::I32, -1);
        b.ins().return_(&[neg_one]);
        b.finalize(frontend_cfg);
    }

    finalize_function(module, func_id, symbol, ctx, opts, clif_out)?;
    Ok(func_id)
}

/// Emits unaligned 8/4/2/1-byte word loads and immediate comparisons in native
/// registers for every field in a single length bucket.
fn emit_length_bucket(
    b: &mut FunctionBuilder<'_>,
    key_ptr: Value,
    entries: &[(usize, &[u8])],
    miss_block: cranelift_codegen::ir::Block,
    endianness: Endianness,
) {
    let flags = MemFlagsData::new();
    for (pos, &(field_idx, bytes)) in entries.iter().enumerate() {
        let next_candidate = if pos + 1 < entries.len() {
            b.create_block()
        } else {
            miss_block
        };
        let mut offset = 0_usize;
        let len = bytes.len();

        while offset < len {
            let rem = len - offset;
            let (cmp, step) = if rem >= 8 {
                let chunk: [u8; 8] = bytes[offset..offset + 8].try_into().unwrap();
                let imm = match endianness {
                    Endianness::Little => u64::from_le_bytes(chunk) as i64,
                    Endianness::Big => u64::from_be_bytes(chunk) as i64,
                };
                let loaded = b.ins().load(types::I64, flags, key_ptr, offset as i32);
                (b.ins().icmp_imm_s(IntCC::Equal, loaded, imm), 8)
            } else if rem >= 4 {
                let chunk: [u8; 4] = bytes[offset..offset + 4].try_into().unwrap();
                let imm = match endianness {
                    Endianness::Little => i64::from(u32::from_le_bytes(chunk)),
                    Endianness::Big => i64::from(u32::from_be_bytes(chunk)),
                };
                let loaded = b.ins().load(types::I32, flags, key_ptr, offset as i32);
                (b.ins().icmp_imm_u(IntCC::Equal, loaded, imm), 4)
            } else if rem >= 2 {
                let chunk: [u8; 2] = bytes[offset..offset + 2].try_into().unwrap();
                let imm = match endianness {
                    Endianness::Little => i64::from(u16::from_le_bytes(chunk)),
                    Endianness::Big => i64::from(u16::from_be_bytes(chunk)),
                };
                let loaded = b.ins().load(types::I16, flags, key_ptr, offset as i32);
                (b.ins().icmp_imm_u(IntCC::Equal, loaded, imm), 2)
            } else {
                let imm = i64::from(bytes[offset]);
                let loaded = b.ins().load(types::I8, flags, key_ptr, offset as i32);
                (b.ins().icmp_imm_u(IntCC::Equal, loaded, imm), 1)
            };
            offset += step;
            let cont = b.create_block();
            b.ins().brif(cmp, cont, &[], next_candidate, &[]);
            b.switch_to_block(cont);
            b.seal_block(cont);
        }

        let hit = b.ins().iconst(types::I32, field_idx as i64);
        b.ins().return_(&[hit]);

        if pos + 1 < entries.len() {
            b.switch_to_block(next_candidate);
            b.seal_block(next_candidate);
        }
    }
}

struct RuntimeImports {
    open_object: FuncRef,
    next_key: FuncRef,
    scan_i64: FuncRef,
    scan_f64: FuncRef,
    scan_bool: FuncRef,
    emit_i64: FuncRef,
    emit_f64: FuncRef,
    emit_bool: FuncRef,
    record_i64_min: FuncRef,
    record_i64_max: FuncRef,
    record_f64_min: FuncRef,
    record_f64_max: FuncRef,
    handle_field: FuncRef,
    handle_unknown: FuncRef,
    record_missing_word: FuncRef,
    finish_row: FuncRef,
    dispatch: FuncRef,
}

fn declare_import<M: Module>(
    module: &mut M,
    func: &mut cranelift_codegen::ir::Function,
    name: &str,
    params: &[Type],
    returns: &[Type],
) -> Result<FuncRef, DataplaneError> {
    let mut sig: Signature = module.make_signature();
    for &ty in params {
        sig.params.push(AbiParam::new(ty));
    }
    for &ty in returns {
        sig.returns.push(AbiParam::new(ty));
    }
    let id = module
        .declare_function(name, Linkage::Import, &sig)
        .map_err(|e| DataplaneError::Codegen(format!("import {name}: {e}")))?;
    Ok(module.declare_func_in_func(id, func))
}

#[allow(clippy::too_many_arguments)]
fn emit_decode_row_fn<M: Module>(
    module: &mut M,
    ctx: &mut Context,
    fb_ctx: &mut FunctionBuilderContext,
    symbol: &str,
    dispatch_id: FuncId,
    plan: &TypePlan,
    frontend_cfg: TargetFrontendConfig,
    ptr_ty: Type,
    opts: &CompileOptions,
    clif_out: &mut String,
) -> Result<FuncId, DataplaneError> {
    let mut sig = module.make_signature();
    sig.params.push(AbiParam::new(ptr_ty)); // input_ptr
    sig.params.push(AbiParam::new(ptr_ty)); // input_len
    sig.params.push(AbiParam::new(ptr_ty)); // ctx_ptr
    sig.returns.push(AbiParam::new(types::I32)); // 0=ok, 1=invalid, -1=syntax, -2=sink

    let func_id = module
        .declare_function(symbol, Linkage::Export, &sig)
        .map_err(|e| DataplaneError::Codegen(format!("declare {symbol}: {e}")))?;

    ctx.clear();
    ctx.func.signature = sig;

    let rt = RuntimeImports {
        open_object: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_open_object",
            &[ptr_ty, ptr_ty, ptr_ty, ptr_ty],
            &[types::I32],
        )?,
        next_key: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_next_key",
            &[ptr_ty, ptr_ty, ptr_ty, types::I8, ptr_ty, ptr_ty, ptr_ty],
            &[types::I32],
        )?,
        scan_i64: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_scan_i64_or_null",
            &[ptr_ty, ptr_ty, ptr_ty, ptr_ty, ptr_ty, types::I32],
            &[types::I32],
        )?,
        scan_f64: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_scan_f64_or_null",
            &[ptr_ty, ptr_ty, ptr_ty, ptr_ty, ptr_ty, types::I32],
            &[types::I32],
        )?,
        scan_bool: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_scan_bool_or_null",
            &[ptr_ty, ptr_ty, ptr_ty, ptr_ty, ptr_ty, types::I32],
            &[types::I32],
        )?,
        emit_i64: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_emit_i64",
            &[ptr_ty, types::I32, types::I64],
            &[types::I32],
        )?,
        emit_f64: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_emit_f64",
            &[ptr_ty, types::I32, types::F64],
            &[types::I32],
        )?,
        emit_bool: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_emit_bool",
            &[ptr_ty, types::I32, types::I8],
            &[types::I32],
        )?,
        record_i64_min: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_record_i64_min",
            &[ptr_ty, types::I32, types::I64],
            &[],
        )?,
        record_i64_max: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_record_i64_max",
            &[ptr_ty, types::I32, types::I64],
            &[],
        )?,
        record_f64_min: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_record_f64_min",
            &[ptr_ty, types::I32, types::F64],
            &[],
        )?,
        record_f64_max: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_record_f64_max",
            &[ptr_ty, types::I32, types::F64],
            &[],
        )?,
        handle_field: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_handle_field",
            &[ptr_ty, ptr_ty, ptr_ty, ptr_ty, types::I32],
            &[types::I32],
        )?,
        handle_unknown: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_handle_unknown",
            &[ptr_ty, ptr_ty, ptr_ty, ptr_ty, ptr_ty, ptr_ty],
            &[types::I32],
        )?,
        record_missing_word: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_record_missing_word",
            &[ptr_ty, types::I32, types::I64],
            &[],
        )?,
        finish_row: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_finish_row",
            &[ptr_ty, ptr_ty, ptr_ty, ptr_ty, types::I32, ptr_ty],
            &[types::I32],
        )?,
        dispatch: module.declare_func_in_func(dispatch_id, &mut ctx.func),
    };

    let ptr_size = u32::from(frontend_cfg.pointer_bytes());
    let word_count = plan.required_mask.len();

    build_decode_row_body(
        &mut ctx.func,
        fb_ctx,
        &rt,
        plan,
        frontend_cfg,
        ptr_ty,
        ptr_size,
        word_count,
    );

    finalize_function(module, func_id, symbol, ctx, opts, clif_out)?;
    Ok(func_id)
}

#[allow(clippy::too_many_arguments, clippy::cognitive_complexity)]
fn build_decode_row_body(
    func: &mut cranelift_codegen::ir::Function,
    fb_ctx: &mut FunctionBuilderContext,
    rt: &RuntimeImports,
    plan: &TypePlan,
    frontend_cfg: TargetFrontendConfig,
    ptr_ty: Type,
    ptr_size: u32,
    word_count: usize,
) {
    let mut b = FunctionBuilder::new(func, fb_ctx);
    let entry = b.create_block();
    b.append_block_params_for_function_params(entry);
    b.switch_to_block(entry);
    b.seal_block(entry);

    let input_ptr = b.block_params(entry)[0];
    let input_len = b.block_params(entry)[1];
    let ctx_ptr = b.block_params(entry)[2];

    let pos_slot =
        b.create_sized_stack_slot(StackSlotData::new(StackSlotKind::ExplicitSlot, ptr_size, 3));
    let key_ptr_slot =
        b.create_sized_stack_slot(StackSlotData::new(StackSlotKind::ExplicitSlot, ptr_size, 3));
    let key_len_slot =
        b.create_sized_stack_slot(StackSlotData::new(StackSlotKind::ExplicitSlot, ptr_size, 3));
    let seen_slot = b.create_sized_stack_slot(StackSlotData::new(
        StackSlotKind::ExplicitSlot,
        (word_count as u32) * 8,
        3,
    ));
    let val_i64_slot =
        b.create_sized_stack_slot(StackSlotData::new(StackSlotKind::ExplicitSlot, 8, 3));
    let val_f64_slot =
        b.create_sized_stack_slot(StackSlotData::new(StackSlotKind::ExplicitSlot, 8, 3));
    let val_bool_slot =
        b.create_sized_stack_slot(StackSlotData::new(StackSlotKind::ExplicitSlot, 8, 3));

    let pos_addr = b.ins().stack_addr(ptr_ty, pos_slot, 0);
    let key_ptr_addr = b.ins().stack_addr(ptr_ty, key_ptr_slot, 0);
    let key_len_addr = b.ins().stack_addr(ptr_ty, key_len_slot, 0);
    let seen_addr = b.ins().stack_addr(ptr_ty, seen_slot, 0);
    let val_i64_addr = b.ins().stack_addr(ptr_ty, val_i64_slot, 0);
    let val_f64_addr = b.ins().stack_addr(ptr_ty, val_f64_slot, 0);
    let val_bool_addr = b.ins().stack_addr(ptr_ty, val_bool_slot, 0);

    let zero_ptr = b.ins().iconst(ptr_ty, 0);
    b.ins().stack_store(ptr_ty, zero_ptr, pos_slot, 0);
    let zero_i64 = b.ins().iconst(types::I64, 0);
    for w in 0..word_count {
        b.ins()
            .stack_store(ptr_ty, zero_i64, seen_slot, (w as i32) * 8);
    }

    // Open root JSON object.
    let open_call = b
        .ins()
        .call(rt.open_object, &[input_ptr, input_len, pos_addr, ctx_ptr]);
    let open_status = b.inst_results(open_call)[0];

    let loop_header = b.create_block();
    b.append_block_param(loop_header, types::I8); // first_flag

    let non_object_exit = b.create_block();
    let is_open = b.ins().icmp_imm_s(IntCC::Equal, open_status, 0);
    let one_i8 = b.ins().iconst(types::I8, 1);
    b.ins()
        .brif(is_open, loop_header, &[one_i8.into()], non_object_exit, &[]);

    // Handle root null / non-object / syntax error.
    b.switch_to_block(non_object_exit);
    b.seal_block(non_object_exit);
    let is_null_root = b.ins().icmp_imm_s(IntCC::Equal, open_status, 1);
    let ret_zero_blk = b.create_block();
    let non_null_root = b.create_block();
    b.ins()
        .brif(is_null_root, ret_zero_blk, &[], non_null_root, &[]);

    b.switch_to_block(ret_zero_blk);
    b.seal_block(ret_zero_blk);
    let z0 = b.ins().iconst(types::I32, 0);
    b.ins().return_(&[z0]);

    b.switch_to_block(non_null_root);
    b.seal_block(non_null_root);
    let is_type_root = b.ins().icmp_imm_s(IntCC::Equal, open_status, 2);
    let ret_type_blk = b.create_block();
    let ret_err_blk = b.create_block();
    b.ins()
        .brif(is_type_root, ret_type_blk, &[], ret_err_blk, &[]);

    b.switch_to_block(ret_type_blk);
    b.seal_block(ret_type_blk);
    let non_obj_rc = b
        .ins()
        .iconst(types::I32, if plan.strict_json { 1 } else { 0 });
    b.ins().return_(&[non_obj_rc]);

    b.switch_to_block(ret_err_blk);
    b.seal_block(ret_err_blk);
    b.ins().return_(&[open_status]);

    // Loop header: scan next key.
    let post_loop = b.create_block();
    let dispatch_block = b.create_block();
    let abort_block = b.create_block();
    b.append_block_param(abort_block, types::I32);

    b.switch_to_block(loop_header);
    let first_flag = b.block_params(loop_header)[0];
    let key_call = b.ins().call(
        rt.next_key,
        &[
            input_ptr,
            input_len,
            pos_addr,
            first_flag,
            key_ptr_addr,
            key_len_addr,
            ctx_ptr,
        ],
    );
    let key_status = b.inst_results(key_call)[0];
    let got_key = b.ins().icmp_imm_s(IntCC::Equal, key_status, 1);
    let not_key_blk = b.create_block();
    b.ins().brif(got_key, dispatch_block, &[], not_key_blk, &[]);

    b.switch_to_block(not_key_blk);
    b.seal_block(not_key_blk);
    let is_end = b.ins().icmp_imm_s(IntCC::Equal, key_status, 0);
    b.ins()
        .brif(is_end, post_loop, &[], abort_block, &[key_status.into()]);

    // Dispatch scanned key via our Cranelift-compiled word-comparing dispatcher.
    b.switch_to_block(dispatch_block);
    b.seal_block(dispatch_block);
    let key_ptr = b.ins().stack_load(ptr_ty, ptr_ty, key_ptr_slot, 0);
    let key_len = b.ins().stack_load(ptr_ty, ptr_ty, key_len_slot, 0);
    let disp_call = b.ins().call(rt.dispatch, &[key_ptr, key_len]);
    let field_idx_val = b.inst_results(disp_call)[0];

    let unknown_block = b.create_block();
    let mut field_blocks = Vec::with_capacity(plan.fields.len());
    if plan.fields.is_empty() {
        b.ins().jump(unknown_block, &[]);
    } else {
        let mut sw = Switch::new();
        for f in &plan.fields {
            let blk = b.create_block();
            sw.set_entry(f.index as u128, blk);
            field_blocks.push((blk, f));
        }
        sw.emit(&mut b, field_idx_val, unknown_block);
    }

    let loop_continue = b.create_block();

    // Emit each field's specialized basic block.
    for (blk, f) in field_blocks {
        b.switch_to_block(blk);
        b.seal_block(blk);
        let f_idx_i32 = b.ins().iconst(types::I32, f.index as i64);
        let word_off = ((f.index / 64) as i32) * 8;
        let bit_mask = (1_u64 << (f.index % 64)) as i64;

        if let Some((min_opt, max_opt)) = f.kind.inline_i64_bounds(&f.constraints) {
            let scan_call = b.ins().call(
                rt.scan_i64,
                &[
                    input_ptr,
                    input_len,
                    pos_addr,
                    val_i64_addr,
                    ctx_ptr,
                    f_idx_i32,
                ],
            );
            let tag = b.inst_results(scan_call)[0];
            let is_err = b.ins().icmp_imm_s(IntCC::SignedLessThan, tag, 0);
            let ok_blk = b.create_block();
            b.ins()
                .brif(is_err, abort_block, &[tag.into()], ok_blk, &[]);

            b.switch_to_block(ok_blk);
            b.seal_block(ok_blk);
            let is_null = b.ins().icmp_imm_s(IntCC::Equal, tag, 0);
            let present_blk = b.create_block();
            b.ins().brif(is_null, loop_continue, &[], present_blk, &[]);

            b.switch_to_block(present_blk);
            b.seal_block(present_blk);
            let cur_mask = b.ins().stack_load(ptr_ty, types::I64, seen_slot, word_off);
            let new_mask = b.ins().bor_imm_s(cur_mask, bit_mask);
            b.ins().stack_store(ptr_ty, new_mask, seen_slot, word_off);

            let is_valid_num = b.ins().icmp_imm_s(IntCC::Equal, tag, 1);
            let check_blk = b.create_block();
            b.ins()
                .brif(is_valid_num, check_blk, &[], loop_continue, &[]);

            b.switch_to_block(check_blk);
            b.seal_block(check_blk);
            let val = b.ins().stack_load(ptr_ty, types::I64, val_i64_slot, 0);
            if let Some(lo) = min_opt {
                let too_low = b.ins().icmp_imm_s(IntCC::SignedLessThan, val, lo);
                let min_err_blk = b.create_block();
                let after_min = b.create_block();
                b.ins().brif(too_low, min_err_blk, &[], after_min, &[]);
                b.switch_to_block(min_err_blk);
                b.seal_block(min_err_blk);
                let lo_val = b.ins().iconst(types::I64, lo);
                b.ins()
                    .call(rt.record_i64_min, &[ctx_ptr, f_idx_i32, lo_val]);
                b.ins().jump(after_min, &[]);
                b.switch_to_block(after_min);
                b.seal_block(after_min);
            }
            if let Some(hi) = max_opt {
                let too_high = b.ins().icmp_imm_s(IntCC::SignedGreaterThan, val, hi);
                let max_err_blk = b.create_block();
                let after_max = b.create_block();
                b.ins().brif(too_high, max_err_blk, &[], after_max, &[]);
                b.switch_to_block(max_err_blk);
                b.seal_block(max_err_blk);
                let hi_val = b.ins().iconst(types::I64, hi);
                b.ins()
                    .call(rt.record_i64_max, &[ctx_ptr, f_idx_i32, hi_val]);
                b.ins().jump(after_max, &[]);
                b.switch_to_block(after_max);
                b.seal_block(after_max);
            }
            let emit_call = b.ins().call(rt.emit_i64, &[ctx_ptr, f_idx_i32, val]);
            let emit_rc = b.inst_results(emit_call)[0];
            let emit_failed = b.ins().icmp_imm_s(IntCC::SignedLessThan, emit_rc, 0);
            b.ins().brif(
                emit_failed,
                abort_block,
                &[emit_rc.into()],
                loop_continue,
                &[],
            );
        } else if let Some((min_opt, max_opt)) = f.kind.inline_f64_bounds(&f.constraints) {
            let scan_call = b.ins().call(
                rt.scan_f64,
                &[
                    input_ptr,
                    input_len,
                    pos_addr,
                    val_f64_addr,
                    ctx_ptr,
                    f_idx_i32,
                ],
            );
            let tag = b.inst_results(scan_call)[0];
            let is_err = b.ins().icmp_imm_s(IntCC::SignedLessThan, tag, 0);
            let ok_blk = b.create_block();
            b.ins()
                .brif(is_err, abort_block, &[tag.into()], ok_blk, &[]);

            b.switch_to_block(ok_blk);
            b.seal_block(ok_blk);
            let is_null = b.ins().icmp_imm_s(IntCC::Equal, tag, 0);
            let present_blk = b.create_block();
            b.ins().brif(is_null, loop_continue, &[], present_blk, &[]);

            b.switch_to_block(present_blk);
            b.seal_block(present_blk);
            let cur_mask = b.ins().stack_load(ptr_ty, types::I64, seen_slot, word_off);
            let new_mask = b.ins().bor_imm_s(cur_mask, bit_mask);
            b.ins().stack_store(ptr_ty, new_mask, seen_slot, word_off);

            let is_valid_num = b.ins().icmp_imm_s(IntCC::Equal, tag, 1);
            let check_blk = b.create_block();
            b.ins()
                .brif(is_valid_num, check_blk, &[], loop_continue, &[]);

            b.switch_to_block(check_blk);
            b.seal_block(check_blk);
            let val = b.ins().stack_load(ptr_ty, types::F64, val_f64_slot, 0);
            if let Some(lo) = min_opt {
                let lo_val = b.ins().f64const(lo);
                let too_low = b.ins().fcmp(FloatCC::LessThan, val, lo_val);
                let min_err_blk = b.create_block();
                let after_min = b.create_block();
                b.ins().brif(too_low, min_err_blk, &[], after_min, &[]);
                b.switch_to_block(min_err_blk);
                b.seal_block(min_err_blk);
                b.ins()
                    .call(rt.record_f64_min, &[ctx_ptr, f_idx_i32, lo_val]);
                b.ins().jump(after_min, &[]);
                b.switch_to_block(after_min);
                b.seal_block(after_min);
            }
            if let Some(hi) = max_opt {
                let hi_val = b.ins().f64const(hi);
                let too_high = b.ins().fcmp(FloatCC::GreaterThan, val, hi_val);
                let max_err_blk = b.create_block();
                let after_max = b.create_block();
                b.ins().brif(too_high, max_err_blk, &[], after_max, &[]);
                b.switch_to_block(max_err_blk);
                b.seal_block(max_err_blk);
                b.ins()
                    .call(rt.record_f64_max, &[ctx_ptr, f_idx_i32, hi_val]);
                b.ins().jump(after_max, &[]);
                b.switch_to_block(after_max);
                b.seal_block(after_max);
            }
            let emit_call = b.ins().call(rt.emit_f64, &[ctx_ptr, f_idx_i32, val]);
            let emit_rc = b.inst_results(emit_call)[0];
            let emit_failed = b.ins().icmp_imm_s(IntCC::SignedLessThan, emit_rc, 0);
            b.ins().brif(
                emit_failed,
                abort_block,
                &[emit_rc.into()],
                loop_continue,
                &[],
            );
        } else if f.kind.is_inline_bool() {
            let scan_call = b.ins().call(
                rt.scan_bool,
                &[
                    input_ptr,
                    input_len,
                    pos_addr,
                    val_bool_addr,
                    ctx_ptr,
                    f_idx_i32,
                ],
            );
            let tag = b.inst_results(scan_call)[0];
            let is_err = b.ins().icmp_imm_s(IntCC::SignedLessThan, tag, 0);
            let ok_blk = b.create_block();
            b.ins()
                .brif(is_err, abort_block, &[tag.into()], ok_blk, &[]);

            b.switch_to_block(ok_blk);
            b.seal_block(ok_blk);
            let is_null = b.ins().icmp_imm_s(IntCC::Equal, tag, 0);
            let present_blk = b.create_block();
            b.ins().brif(is_null, loop_continue, &[], present_blk, &[]);

            b.switch_to_block(present_blk);
            b.seal_block(present_blk);
            let cur_mask = b.ins().stack_load(ptr_ty, types::I64, seen_slot, word_off);
            let new_mask = b.ins().bor_imm_s(cur_mask, bit_mask);
            b.ins().stack_store(ptr_ty, new_mask, seen_slot, word_off);

            let is_valid_bool = b.ins().icmp_imm_s(IntCC::Equal, tag, 1);
            let emit_blk = b.create_block();
            b.ins()
                .brif(is_valid_bool, emit_blk, &[], loop_continue, &[]);

            b.switch_to_block(emit_blk);
            b.seal_block(emit_blk);
            let val = b.ins().stack_load(ptr_ty, types::I8, val_bool_slot, 0);
            let emit_call = b.ins().call(rt.emit_bool, &[ctx_ptr, f_idx_i32, val]);
            let emit_rc = b.inst_results(emit_call)[0];
            let emit_failed = b.ins().icmp_imm_s(IntCC::SignedLessThan, emit_rc, 0);
            b.ins().brif(
                emit_failed,
                abort_block,
                &[emit_rc.into()],
                loop_continue,
                &[],
            );
        } else {
            let call = b.ins().call(
                rt.handle_field,
                &[input_ptr, input_len, pos_addr, ctx_ptr, f_idx_i32],
            );
            let rc = b.inst_results(call)[0];
            let is_err = b.ins().icmp_imm_s(IntCC::SignedLessThan, rc, 0);
            let ok_blk = b.create_block();
            b.ins().brif(is_err, abort_block, &[rc.into()], ok_blk, &[]);

            b.switch_to_block(ok_blk);
            b.seal_block(ok_blk);
            let is_present = b.ins().icmp_imm_s(IntCC::Equal, rc, 1);
            let mark_blk = b.create_block();
            b.ins().brif(is_present, mark_blk, &[], loop_continue, &[]);

            b.switch_to_block(mark_blk);
            b.seal_block(mark_blk);
            let cur_mask = b.ins().stack_load(ptr_ty, types::I64, seen_slot, word_off);
            let new_mask = b.ins().bor_imm_s(cur_mask, bit_mask);
            b.ins().stack_store(ptr_ty, new_mask, seen_slot, word_off);
            b.ins().jump(loop_continue, &[]);
        }
    }

    // Unknown field block.
    b.switch_to_block(unknown_block);
    b.seal_block(unknown_block);
    let unk_call = b.ins().call(
        rt.handle_unknown,
        &[input_ptr, input_len, pos_addr, key_ptr, key_len, ctx_ptr],
    );
    let unk_rc = b.inst_results(unk_call)[0];
    let unk_err = b.ins().icmp_imm_s(IntCC::SignedLessThan, unk_rc, 0);
    b.ins()
        .brif(unk_err, abort_block, &[unk_rc.into()], loop_continue, &[]);

    // Loop back-edge with `first = 0`.
    b.switch_to_block(loop_continue);
    b.seal_block(loop_continue);
    let zero_i8 = b.ins().iconst(types::I8, 0);
    b.ins().jump(loop_header, &[zero_i8.into()]);
    b.seal_block(loop_header);

    // Post-loop: inline required-field bitmask check.
    b.switch_to_block(post_loop);
    b.seal_block(post_loop);
    for (w, &req_mask) in plan.required_mask.iter().enumerate() {
        if req_mask == 0 {
            continue;
        }
        let seen = b
            .ins()
            .stack_load(ptr_ty, types::I64, seen_slot, (w as i32) * 8);
        let not_seen = b.ins().bnot(seen);
        let req_const = b.ins().iconst(types::I64, req_mask as i64);
        let missing = b.ins().band(req_const, not_seen);

        let missing_blk = b.create_block();
        let next_blk = b.create_block();
        b.ins().brif(missing, missing_blk, &[], next_blk, &[]);

        b.switch_to_block(missing_blk);
        b.seal_block(missing_blk);
        let w_i32 = b.ins().iconst(types::I32, w as i64);
        b.ins()
            .call(rt.record_missing_word, &[ctx_ptr, w_i32, missing]);
        b.ins().jump(next_blk, &[]);

        b.switch_to_block(next_blk);
        b.seal_block(next_blk);
    }

    let wc_i32 = b.ins().iconst(types::I32, word_count as i64);
    let fin_call = b.ins().call(
        rt.finish_row,
        &[input_ptr, input_len, pos_addr, seen_addr, wc_i32, ctx_ptr],
    );
    let fin_rc = b.inst_results(fin_call)[0];
    b.ins().return_(&[fin_rc]);

    // Abort block for JSON syntax or sink errors.
    b.switch_to_block(abort_block);
    b.seal_block(abort_block);
    let abort_rc = b.block_params(abort_block)[0];
    b.ins().return_(&[abort_rc]);

    b.finalize(frontend_cfg);
}

// ---- Filter predicate compiler ----

struct FilterImports {
    is_null: FuncRef,
    get_i64: FuncRef,
    get_f64: FuncRef,
    get_bool: FuncRef,
    get_u128: FuncRef,
    cmp_str: FuncRef,
    in_str: FuncRef,
    cmp_col_str: FuncRef,
}

/// Compiles a [`BoundFilterPlan`] into a native short-circuiting predicate
/// function `ss_eval_filter_<hex>(ctx_ptr) -> i32` (`1` = keep, `0` = drop).
pub fn emit_filter_module<M: Module>(
    module: &mut M,
    plan: &BoundFilterPlan,
    opts: &CompileOptions,
) -> Result<EmittedFilterFunction, DataplaneError> {
    let frontend_cfg = module.target_config();
    let ptr_ty = frontend_cfg.pointer_type();
    let eval_symbol = format!("ss_eval_filter_{}", &plan.hash.to_hex()[..16]);

    let mut sig = module.make_signature();
    sig.params.push(AbiParam::new(ptr_ty)); // FilterContext pointer
    sig.returns.push(AbiParam::new(types::I32)); // 1=keep, 0=drop

    let func_id = module
        .declare_function(&eval_symbol, Linkage::Export, &sig)
        .map_err(|e| DataplaneError::Codegen(format!("declare {eval_symbol}: {e}")))?;

    let mut ctx = module.make_context();
    ctx.func.signature = sig;

    let rt = FilterImports {
        is_null: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_row_is_null",
            &[ptr_ty, types::I32],
            &[types::I32],
        )?,
        get_i64: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_row_get_i64",
            &[ptr_ty, types::I32, ptr_ty],
            &[types::I32],
        )?,
        get_f64: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_row_get_f64",
            &[ptr_ty, types::I32, ptr_ty],
            &[types::I32],
        )?,
        get_bool: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_row_get_bool",
            &[ptr_ty, types::I32, ptr_ty],
            &[types::I32],
        )?,
        get_u128: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_row_get_u128",
            &[ptr_ty, types::I32, ptr_ty, ptr_ty],
            &[types::I32],
        )?,
        cmp_str: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_row_cmp_str",
            &[ptr_ty, types::I32, types::I32, types::I32],
            &[types::I32],
        )?,
        in_str: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_row_in_str",
            &[
                ptr_ty,
                types::I32,
                types::I32,
                types::I32,
                types::I32,
                types::I32,
            ],
            &[types::I32],
        )?,
        cmp_col_str: declare_import(
            module,
            &mut ctx.func,
            "ss_rt_row_cmp_col_str",
            &[ptr_ty, types::I32, types::I32, types::I32],
            &[types::I32],
        )?,
    };

    let literal_words;
    let mut fb_ctx = FunctionBuilderContext::new();
    {
        let mut b = FunctionBuilder::new(&mut ctx.func, &mut fb_ctx);
        let entry = b.create_block();
        b.append_block_params_for_function_params(entry);
        b.switch_to_block(entry);
        b.seal_block(entry);

        let ctx_ptr = b.block_params(entry)[0];
        let scratch_i64 =
            b.create_sized_stack_slot(StackSlotData::new(StackSlotKind::ExplicitSlot, 8, 3));
        let scratch_i64_rhs =
            b.create_sized_stack_slot(StackSlotData::new(StackSlotKind::ExplicitSlot, 8, 3));
        let scratch_f64 =
            b.create_sized_stack_slot(StackSlotData::new(StackSlotKind::ExplicitSlot, 8, 3));
        let scratch_f64_rhs =
            b.create_sized_stack_slot(StackSlotData::new(StackSlotKind::ExplicitSlot, 8, 3));
        let scratch_bool =
            b.create_sized_stack_slot(StackSlotData::new(StackSlotKind::ExplicitSlot, 8, 3));
        let scratch_bool_rhs =
            b.create_sized_stack_slot(StackSlotData::new(StackSlotKind::ExplicitSlot, 8, 3));
        let scratch_u128_hi =
            b.create_sized_stack_slot(StackSlotData::new(StackSlotKind::ExplicitSlot, 8, 3));
        let scratch_u128_lo =
            b.create_sized_stack_slot(StackSlotData::new(StackSlotKind::ExplicitSlot, 8, 3));
        // The first field of repr(C) FilterContext is the per-binding table.
        let literals = b.ins().load(ptr_ty, MemFlagsData::new(), ctx_ptr, 0);
        let mut slots = FilterSlots {
            literals,
            next_word: 0,
            ptr_ty,
            ctx_ptr,
            i64_slot: scratch_i64,
            i64_slot_rhs: scratch_i64_rhs,
            f64_slot: scratch_f64,
            f64_slot_rhs: scratch_f64_rhs,
            bool_slot: scratch_bool,
            bool_slot_rhs: scratch_bool_rhs,
            u128_hi_slot: scratch_u128_hi,
            u128_lo_slot: scratch_u128_lo,
        };

        let true_blk = b.create_block();
        let false_blk = b.create_block();
        emit_filter_branch(&mut b, &rt, &mut slots, &plan.root, true_blk, false_blk);
        literal_words = slots.next_word;
        if literal_words > i32::MAX as usize / size_of::<u64>() {
            return Err(DataplaneError::InvalidFilter(
                "literal table too large".into(),
            ));
        }

        b.switch_to_block(true_blk);
        b.seal_block(true_blk);
        let one = b.ins().iconst(types::I32, 1);
        b.ins().return_(&[one]);

        b.switch_to_block(false_blk);
        b.seal_block(false_blk);
        let zero = b.ins().iconst(types::I32, 0);
        b.ins().return_(&[zero]);

        b.finalize(frontend_cfg);
    }

    let mut clif_ir = String::new();
    finalize_function(module, func_id, &eval_symbol, &mut ctx, opts, &mut clif_ir)?;

    Ok(EmittedFilterFunction {
        literal_words,
        eval_id: func_id,
        eval_symbol,
        clif_ir,
    })
}

struct FilterSlots {
    literals: Value,
    next_word: usize,
    ptr_ty: Type,
    ctx_ptr: Value,
    i64_slot: cranelift_codegen::ir::StackSlot,
    i64_slot_rhs: cranelift_codegen::ir::StackSlot,
    f64_slot: cranelift_codegen::ir::StackSlot,
    f64_slot_rhs: cranelift_codegen::ir::StackSlot,
    bool_slot: cranelift_codegen::ir::StackSlot,
    bool_slot_rhs: cranelift_codegen::ir::StackSlot,
    u128_hi_slot: cranelift_codegen::ir::StackSlot,
    u128_lo_slot: cranelift_codegen::ir::StackSlot,
}

impl FilterSlots {
    // Allocate offsets during code generation, never during evaluation:
    // short-circuiting a branch must not shift the next node's operands.
    fn literal(&mut self, b: &mut FunctionBuilder<'_>, ty: Type) -> Value {
        let offset = (self.next_word * size_of::<u64>()) as i32;
        self.next_word += 1;
        b.ins().load(ty, MemFlagsData::new(), self.literals, offset)
    }
}

#[allow(clippy::cognitive_complexity)]
fn emit_filter_branch(
    b: &mut FunctionBuilder<'_>,
    rt: &FilterImports,
    slots: &mut FilterSlots,
    node: &BoundFilterNode,
    true_blk: cranelift_codegen::ir::Block,
    false_blk: cranelift_codegen::ir::Block,
) {
    match node {
        BoundFilterNode::ConstBool(true) => {
            b.ins().jump(true_blk, &[]);
        }
        BoundFilterNode::ConstBool(false) => {
            b.ins().jump(false_blk, &[]);
        }
        BoundFilterNode::Not(inner) => {
            emit_filter_branch(b, rt, slots, inner, false_blk, true_blk);
        }
        BoundFilterNode::AllOf(items) => {
            for (idx, item) in items.iter().enumerate() {
                if idx + 1 == items.len() {
                    emit_filter_branch(b, rt, slots, item, true_blk, false_blk);
                } else {
                    let next_blk = b.create_block();
                    emit_filter_branch(b, rt, slots, item, next_blk, false_blk);
                    b.switch_to_block(next_blk);
                    b.seal_block(next_blk);
                }
            }
        }
        BoundFilterNode::AnyOf(items) => {
            for (idx, item) in items.iter().enumerate() {
                if idx + 1 == items.len() {
                    emit_filter_branch(b, rt, slots, item, true_blk, false_blk);
                } else {
                    let next_blk = b.create_block();
                    emit_filter_branch(b, rt, slots, item, true_blk, next_blk);
                    b.switch_to_block(next_blk);
                    b.seal_block(next_blk);
                }
            }
        }
        BoundFilterNode::IsNull { col, .. } => {
            let col_v = b.ins().iconst(types::I32, *col as i64);
            let call = b.ins().call(rt.is_null, &[slots.ctx_ptr, col_v]);
            let res = b.inst_results(call)[0];
            let word = slots.literal(b, types::I64);
            let expected = b.ins().ireduce(types::I32, word);
            let matched = b.ins().icmp(IntCC::Equal, res, expected);
            b.ins().brif(matched, true_blk, &[], false_blk, &[]);
        }
        BoundFilterNode::CmpI64 { col, op, .. } => {
            let col_v = b.ins().iconst(types::I32, *col as i64);
            let out_addr = b.ins().stack_addr(slots.ptr_ty, slots.i64_slot, 0);
            let call = b.ins().call(rt.get_i64, &[slots.ctx_ptr, col_v, out_addr]);
            let present = b.inst_results(call)[0];
            let cmp_blk = b.create_block();
            let null_target = if op.keeps_null() { true_blk } else { false_blk };
            b.ins().brif(present, cmp_blk, &[], null_target, &[]);
            b.switch_to_block(cmp_blk);
            b.seal_block(cmp_blk);
            let val = b
                .ins()
                .stack_load(slots.ptr_ty, types::I64, slots.i64_slot, 0);
            let cc = match op {
                CmpOp::Eq => IntCC::Equal,
                CmpOp::Ne => IntCC::NotEqual,
                CmpOp::Gt => IntCC::SignedGreaterThan,
                CmpOp::Gte => IntCC::SignedGreaterThanOrEqual,
                CmpOp::Lt => IntCC::SignedLessThan,
                CmpOp::Lte => IntCC::SignedLessThanOrEqual,
            };
            let rhs = slots.literal(b, types::I64);
            let matched = b.ins().icmp(cc, val, rhs);
            b.ins().brif(matched, true_blk, &[], false_blk, &[]);
        }
        BoundFilterNode::BetweenI64 { col, .. } => {
            let col_v = b.ins().iconst(types::I32, *col as i64);
            let out_addr = b.ins().stack_addr(slots.ptr_ty, slots.i64_slot, 0);
            let call = b.ins().call(rt.get_i64, &[slots.ctx_ptr, col_v, out_addr]);
            let present = b.inst_results(call)[0];
            let cmp_blk = b.create_block();
            b.ins().brif(present, cmp_blk, &[], false_blk, &[]);
            b.switch_to_block(cmp_blk);
            b.seal_block(cmp_blk);
            let val = b
                .ins()
                .stack_load(slots.ptr_ty, types::I64, slots.i64_slot, 0);
            let lo = slots.literal(b, types::I64);
            let ge_lo = b.ins().icmp(IntCC::SignedGreaterThanOrEqual, val, lo);
            let hi_blk = b.create_block();
            b.ins().brif(ge_lo, hi_blk, &[], false_blk, &[]);
            b.switch_to_block(hi_blk);
            b.seal_block(hi_blk);
            let hi = slots.literal(b, types::I64);
            let le_hi = b.ins().icmp(IntCC::SignedLessThanOrEqual, val, hi);
            b.ins().brif(le_hi, true_blk, &[], false_blk, &[]);
        }
        BoundFilterNode::InI64 {
            col,
            values,
            negate,
        } => {
            let col_v = b.ins().iconst(types::I32, *col as i64);
            let out_addr = b.ins().stack_addr(slots.ptr_ty, slots.i64_slot, 0);
            let call = b.ins().call(rt.get_i64, &[slots.ctx_ptr, col_v, out_addr]);
            let present = b.inst_results(call)[0];
            let cmp_blk = b.create_block();
            let (hit_target, miss_target, null_target) = if *negate {
                (false_blk, true_blk, true_blk)
            } else {
                (true_blk, false_blk, false_blk)
            };
            b.ins().brif(present, cmp_blk, &[], null_target, &[]);
            b.switch_to_block(cmp_blk);
            b.seal_block(cmp_blk);
            let val = b
                .ins()
                .stack_load(slots.ptr_ty, types::I64, slots.i64_slot, 0);
            for idx in 0..values.len() {
                let target = slots.literal(b, types::I64);
                let eq = b.ins().icmp(IntCC::Equal, val, target);
                if idx + 1 == values.len() {
                    b.ins().brif(eq, hit_target, &[], miss_target, &[]);
                } else {
                    let next_blk = b.create_block();
                    b.ins().brif(eq, hit_target, &[], next_blk, &[]);
                    b.switch_to_block(next_blk);
                    b.seal_block(next_blk);
                }
            }
        }
        BoundFilterNode::CmpF64 { col, op, .. } => {
            let col_v = b.ins().iconst(types::I32, *col as i64);
            let out_addr = b.ins().stack_addr(slots.ptr_ty, slots.f64_slot, 0);
            let call = b.ins().call(rt.get_f64, &[slots.ctx_ptr, col_v, out_addr]);
            let present = b.inst_results(call)[0];
            let cmp_blk = b.create_block();
            let null_target = if op.keeps_null() { true_blk } else { false_blk };
            b.ins().brif(present, cmp_blk, &[], null_target, &[]);
            b.switch_to_block(cmp_blk);
            b.seal_block(cmp_blk);
            let val = b
                .ins()
                .stack_load(slots.ptr_ty, types::F64, slots.f64_slot, 0);
            let rhs = slots.literal(b, types::F64);
            let cc = match op {
                CmpOp::Eq => FloatCC::Equal,
                CmpOp::Ne => FloatCC::NotEqual,
                CmpOp::Gt => FloatCC::GreaterThan,
                CmpOp::Gte => FloatCC::GreaterThanOrEqual,
                CmpOp::Lt => FloatCC::LessThan,
                CmpOp::Lte => FloatCC::LessThanOrEqual,
            };
            let matched = b.ins().fcmp(cc, val, rhs);
            b.ins().brif(matched, true_blk, &[], false_blk, &[]);
        }
        BoundFilterNode::BetweenF64 { col, .. } => {
            let col_v = b.ins().iconst(types::I32, *col as i64);
            let out_addr = b.ins().stack_addr(slots.ptr_ty, slots.f64_slot, 0);
            let call = b.ins().call(rt.get_f64, &[slots.ctx_ptr, col_v, out_addr]);
            let present = b.inst_results(call)[0];
            let cmp_blk = b.create_block();
            b.ins().brif(present, cmp_blk, &[], false_blk, &[]);
            b.switch_to_block(cmp_blk);
            b.seal_block(cmp_blk);
            let val = b
                .ins()
                .stack_load(slots.ptr_ty, types::F64, slots.f64_slot, 0);
            let lo_v = slots.literal(b, types::F64);
            let ge_lo = b.ins().fcmp(FloatCC::GreaterThanOrEqual, val, lo_v);
            let hi_blk = b.create_block();
            b.ins().brif(ge_lo, hi_blk, &[], false_blk, &[]);
            b.switch_to_block(hi_blk);
            b.seal_block(hi_blk);
            let hi_v = slots.literal(b, types::F64);
            let le_hi = b.ins().fcmp(FloatCC::LessThanOrEqual, val, hi_v);
            b.ins().brif(le_hi, true_blk, &[], false_blk, &[]);
        }
        BoundFilterNode::EqBool { col, negate, .. } => {
            let col_v = b.ins().iconst(types::I32, *col as i64);
            let out_addr = b.ins().stack_addr(slots.ptr_ty, slots.bool_slot, 0);
            let call = b.ins().call(rt.get_bool, &[slots.ctx_ptr, col_v, out_addr]);
            let present = b.inst_results(call)[0];
            let cmp_blk = b.create_block();
            let null_target = if *negate { true_blk } else { false_blk };
            b.ins().brif(present, cmp_blk, &[], null_target, &[]);
            b.switch_to_block(cmp_blk);
            b.seal_block(cmp_blk);
            let val = b
                .ins()
                .stack_load(slots.ptr_ty, types::I8, slots.bool_slot, 0);
            let cc = if *negate {
                IntCC::NotEqual
            } else {
                IntCC::Equal
            };
            let word = slots.literal(b, types::I64);
            let rhs = b.ins().ireduce(types::I8, word);
            let matched = b.ins().icmp(cc, val, rhs);
            b.ins().brif(matched, true_blk, &[], false_blk, &[]);
        }
        BoundFilterNode::CmpStr {
            col,
            op,
            literal_idx,
        } => {
            let col_v = b.ins().iconst(types::I32, *col as i64);
            let op_v = b.ins().iconst(types::I32, i64::from(op.tag()));
            let lit_v = b.ins().iconst(types::I32, *literal_idx as i64);
            let call = b
                .ins()
                .call(rt.cmp_str, &[slots.ctx_ptr, col_v, op_v, lit_v]);
            let matched = b.inst_results(call)[0];
            b.ins().brif(matched, true_blk, &[], false_blk, &[]);
        }
        BoundFilterNode::InStr {
            col,
            literal_start,
            literal_len,
            negate,
            ignore_case,
        } => {
            let col_v = b.ins().iconst(types::I32, *col as i64);
            let start_v = b.ins().iconst(types::I32, *literal_start as i64);
            let len_v = b.ins().iconst(types::I32, *literal_len as i64);
            let neg_v = b.ins().iconst(types::I32, i64::from(*negate));
            let icase_v = b.ins().iconst(types::I32, i64::from(*ignore_case));
            let call = b.ins().call(
                rt.in_str,
                &[slots.ctx_ptr, col_v, start_v, len_v, neg_v, icase_v],
            );
            let matched = b.inst_results(call)[0];
            b.ins().brif(matched, true_blk, &[], false_blk, &[]);
        }
        BoundFilterNode::CmpUuid { col, op, .. } => {
            emit_cmp_uuid(b, rt, slots, *col, *op, true_blk, false_blk);
        }
        BoundFilterNode::InUuid {
            col,
            values,
            negate,
        } => {
            emit_in_uuid(
                b,
                rt,
                slots,
                *col,
                values.len(),
                *negate,
                true_blk,
                false_blk,
            );
        }
        BoundFilterNode::CmpColI64 { lhs, op, rhs } => {
            emit_cmp_col_i64(b, rt, slots, *lhs, *op, *rhs, true_blk, false_blk);
        }
        BoundFilterNode::CmpColF64 { lhs, op, rhs } => {
            emit_cmp_col_f64(b, rt, slots, *lhs, *op, *rhs, true_blk, false_blk);
        }
        BoundFilterNode::CmpColBool { lhs, rhs, negate } => {
            emit_cmp_col_bool(b, rt, slots, *lhs, *rhs, *negate, true_blk, false_blk);
        }
        BoundFilterNode::CmpColStr { lhs, op, rhs } => {
            let lhs_v = b.ins().iconst(types::I32, *lhs as i64);
            let op_v = b.ins().iconst(types::I32, i64::from(op.tag()));
            let rhs_v = b.ins().iconst(types::I32, *rhs as i64);
            let call = b
                .ins()
                .call(rt.cmp_col_str, &[slots.ctx_ptr, lhs_v, op_v, rhs_v]);
            let matched = b.inst_results(call)[0];
            b.ins().brif(matched, true_blk, &[], false_blk, &[]);
        }
    }
}

#[allow(clippy::too_many_arguments)]
fn emit_cmp_uuid(
    b: &mut FunctionBuilder<'_>,
    rt: &FilterImports,
    slots: &mut FilterSlots,
    col: usize,
    op: CmpOp,
    true_blk: cranelift_codegen::ir::Block,
    false_blk: cranelift_codegen::ir::Block,
) {
    let col_v = b.ins().iconst(types::I32, col as i64);
    let hi_addr = b.ins().stack_addr(slots.ptr_ty, slots.u128_hi_slot, 0);
    let lo_addr = b.ins().stack_addr(slots.ptr_ty, slots.u128_lo_slot, 0);
    let call = b
        .ins()
        .call(rt.get_u128, &[slots.ctx_ptr, col_v, hi_addr, lo_addr]);
    let present = b.inst_results(call)[0];
    let cmp_blk = b.create_block();
    let null_target = if op.keeps_null() { true_blk } else { false_blk };
    b.ins().brif(present, cmp_blk, &[], null_target, &[]);
    b.switch_to_block(cmp_blk);
    b.seal_block(cmp_blk);

    let hi = b
        .ins()
        .stack_load(slots.ptr_ty, types::I64, slots.u128_hi_slot, 0);
    let lo = b
        .ins()
        .stack_load(slots.ptr_ty, types::I64, slots.u128_lo_slot, 0);
    let rhs_hi = slots.literal(b, types::I64);
    let rhs_lo = slots.literal(b, types::I64);

    match op {
        CmpOp::Eq | CmpOp::Ne => {
            let diff_hi = b.ins().bxor(hi, rhs_hi);
            let diff_lo = b.ins().bxor(lo, rhs_lo);
            let diff = b.ins().bor(diff_hi, diff_lo);
            let cc = if op == CmpOp::Eq {
                IntCC::Equal
            } else {
                IntCC::NotEqual
            };
            let matched = b.ins().icmp_imm_u(cc, diff, 0);
            b.ins().brif(matched, true_blk, &[], false_blk, &[]);
        }
        CmpOp::Gt | CmpOp::Gte | CmpOp::Lt | CmpOp::Lte => {
            let hi_strict_cc = match op {
                CmpOp::Gt | CmpOp::Gte => IntCC::UnsignedGreaterThan,
                CmpOp::Lt | CmpOp::Lte => IntCC::UnsignedLessThan,
                _ => unreachable!(),
            };
            let lo_cc = match op {
                CmpOp::Gt => IntCC::UnsignedGreaterThan,
                CmpOp::Gte => IntCC::UnsignedGreaterThanOrEqual,
                CmpOp::Lt => IntCC::UnsignedLessThan,
                CmpOp::Lte => IntCC::UnsignedLessThanOrEqual,
                _ => unreachable!(),
            };
            let hi_wins = b.ins().icmp(hi_strict_cc, hi, rhs_hi);
            let hi_eq_check = b.create_block();
            b.ins().brif(hi_wins, true_blk, &[], hi_eq_check, &[]);
            b.switch_to_block(hi_eq_check);
            b.seal_block(hi_eq_check);
            let hi_eq = b.ins().icmp(IntCC::Equal, hi, rhs_hi);
            let lo_check = b.create_block();
            b.ins().brif(hi_eq, lo_check, &[], false_blk, &[]);
            b.switch_to_block(lo_check);
            b.seal_block(lo_check);
            let lo_ok = b.ins().icmp(lo_cc, lo, rhs_lo);
            b.ins().brif(lo_ok, true_blk, &[], false_blk, &[]);
        }
    }
}

#[allow(clippy::too_many_arguments)]
fn emit_in_uuid(
    b: &mut FunctionBuilder<'_>,
    rt: &FilterImports,
    slots: &mut FilterSlots,
    col: usize,
    count: usize,
    negate: bool,
    true_blk: cranelift_codegen::ir::Block,
    false_blk: cranelift_codegen::ir::Block,
) {
    let col_v = b.ins().iconst(types::I32, col as i64);
    let hi_addr = b.ins().stack_addr(slots.ptr_ty, slots.u128_hi_slot, 0);
    let lo_addr = b.ins().stack_addr(slots.ptr_ty, slots.u128_lo_slot, 0);
    let call = b
        .ins()
        .call(rt.get_u128, &[slots.ctx_ptr, col_v, hi_addr, lo_addr]);
    let present = b.inst_results(call)[0];
    let cmp_blk = b.create_block();
    let (hit_target, miss_target, null_target) = if negate {
        (false_blk, true_blk, true_blk)
    } else {
        (true_blk, false_blk, false_blk)
    };
    b.ins().brif(present, cmp_blk, &[], null_target, &[]);
    b.switch_to_block(cmp_blk);
    b.seal_block(cmp_blk);

    let hi = b
        .ins()
        .stack_load(slots.ptr_ty, types::I64, slots.u128_hi_slot, 0);
    let lo = b
        .ins()
        .stack_load(slots.ptr_ty, types::I64, slots.u128_lo_slot, 0);
    for idx in 0..count {
        let t_hi = slots.literal(b, types::I64);
        let t_lo = slots.literal(b, types::I64);
        let d_hi = b.ins().bxor(hi, t_hi);
        let d_lo = b.ins().bxor(lo, t_lo);
        let diff = b.ins().bor(d_hi, d_lo);
        let eq = b.ins().icmp_imm_u(IntCC::Equal, diff, 0);
        if idx + 1 == count {
            b.ins().brif(eq, hit_target, &[], miss_target, &[]);
        } else {
            let next_blk = b.create_block();
            b.ins().brif(eq, hit_target, &[], next_blk, &[]);
            b.switch_to_block(next_blk);
            b.seal_block(next_blk);
        }
    }
}

#[allow(clippy::too_many_arguments)]
fn emit_cmp_col_i64(
    b: &mut FunctionBuilder<'_>,
    rt: &FilterImports,
    slots: &FilterSlots,
    lhs: usize,
    op: CmpOp,
    rhs: usize,
    true_blk: cranelift_codegen::ir::Block,
    false_blk: cranelift_codegen::ir::Block,
) {
    let lhs_v = b.ins().iconst(types::I32, lhs as i64);
    let lhs_addr = b.ins().stack_addr(slots.ptr_ty, slots.i64_slot, 0);
    let lhs_call = b.ins().call(rt.get_i64, &[slots.ctx_ptr, lhs_v, lhs_addr]);
    let lhs_present = b.inst_results(lhs_call)[0];

    let rhs_v = b.ins().iconst(types::I32, rhs as i64);
    let rhs_addr = b.ins().stack_addr(slots.ptr_ty, slots.i64_slot_rhs, 0);

    let cmp_blk = b.create_block();
    if op == CmpOp::Ne {
        let rhs_call = b.ins().call(rt.get_i64, &[slots.ctx_ptr, rhs_v, rhs_addr]);
        let rhs_present = b.inst_results(rhs_call)[0];
        let lhs_null_blk = b.create_block();
        let lhs_some_blk = b.create_block();
        b.ins()
            .brif(lhs_present, lhs_some_blk, &[], lhs_null_blk, &[]);
        b.switch_to_block(lhs_null_blk);
        b.seal_block(lhs_null_blk);
        // lhs is null: distinct iff rhs is present.
        b.ins().brif(rhs_present, true_blk, &[], false_blk, &[]);
        b.switch_to_block(lhs_some_blk);
        b.seal_block(lhs_some_blk);
        // lhs is present: if rhs is null -> distinct (true), else compare values.
        b.ins().brif(rhs_present, cmp_blk, &[], true_blk, &[]);
    } else {
        let load_rhs_blk = b.create_block();
        b.ins().brif(lhs_present, load_rhs_blk, &[], false_blk, &[]);
        b.switch_to_block(load_rhs_blk);
        b.seal_block(load_rhs_blk);
        let rhs_call = b.ins().call(rt.get_i64, &[slots.ctx_ptr, rhs_v, rhs_addr]);
        let rhs_present = b.inst_results(rhs_call)[0];
        b.ins().brif(rhs_present, cmp_blk, &[], false_blk, &[]);
    }

    b.switch_to_block(cmp_blk);
    b.seal_block(cmp_blk);
    let a = b
        .ins()
        .stack_load(slots.ptr_ty, types::I64, slots.i64_slot, 0);
    let c = b
        .ins()
        .stack_load(slots.ptr_ty, types::I64, slots.i64_slot_rhs, 0);
    let cc = match op {
        CmpOp::Eq => IntCC::Equal,
        CmpOp::Ne => IntCC::NotEqual,
        CmpOp::Gt => IntCC::SignedGreaterThan,
        CmpOp::Gte => IntCC::SignedGreaterThanOrEqual,
        CmpOp::Lt => IntCC::SignedLessThan,
        CmpOp::Lte => IntCC::SignedLessThanOrEqual,
    };
    let matched = b.ins().icmp(cc, a, c);
    b.ins().brif(matched, true_blk, &[], false_blk, &[]);
}

#[allow(clippy::too_many_arguments)]
fn emit_cmp_col_f64(
    b: &mut FunctionBuilder<'_>,
    rt: &FilterImports,
    slots: &FilterSlots,
    lhs: usize,
    op: CmpOp,
    rhs: usize,
    true_blk: cranelift_codegen::ir::Block,
    false_blk: cranelift_codegen::ir::Block,
) {
    let lhs_v = b.ins().iconst(types::I32, lhs as i64);
    let lhs_addr = b.ins().stack_addr(slots.ptr_ty, slots.f64_slot, 0);
    let lhs_call = b.ins().call(rt.get_f64, &[slots.ctx_ptr, lhs_v, lhs_addr]);
    let lhs_present = b.inst_results(lhs_call)[0];

    let rhs_v = b.ins().iconst(types::I32, rhs as i64);
    let rhs_addr = b.ins().stack_addr(slots.ptr_ty, slots.f64_slot_rhs, 0);

    let cmp_blk = b.create_block();
    if op == CmpOp::Ne {
        let rhs_call = b.ins().call(rt.get_f64, &[slots.ctx_ptr, rhs_v, rhs_addr]);
        let rhs_present = b.inst_results(rhs_call)[0];
        let lhs_null_blk = b.create_block();
        let lhs_some_blk = b.create_block();
        b.ins()
            .brif(lhs_present, lhs_some_blk, &[], lhs_null_blk, &[]);
        b.switch_to_block(lhs_null_blk);
        b.seal_block(lhs_null_blk);
        b.ins().brif(rhs_present, true_blk, &[], false_blk, &[]);
        b.switch_to_block(lhs_some_blk);
        b.seal_block(lhs_some_blk);
        b.ins().brif(rhs_present, cmp_blk, &[], true_blk, &[]);
    } else {
        let load_rhs_blk = b.create_block();
        b.ins().brif(lhs_present, load_rhs_blk, &[], false_blk, &[]);
        b.switch_to_block(load_rhs_blk);
        b.seal_block(load_rhs_blk);
        let rhs_call = b.ins().call(rt.get_f64, &[slots.ctx_ptr, rhs_v, rhs_addr]);
        let rhs_present = b.inst_results(rhs_call)[0];
        b.ins().brif(rhs_present, cmp_blk, &[], false_blk, &[]);
    }

    b.switch_to_block(cmp_blk);
    b.seal_block(cmp_blk);
    let a = b
        .ins()
        .stack_load(slots.ptr_ty, types::F64, slots.f64_slot, 0);
    let c = b
        .ins()
        .stack_load(slots.ptr_ty, types::F64, slots.f64_slot_rhs, 0);
    let cc = match op {
        CmpOp::Eq => FloatCC::Equal,
        CmpOp::Ne => FloatCC::NotEqual,
        CmpOp::Gt => FloatCC::GreaterThan,
        CmpOp::Gte => FloatCC::GreaterThanOrEqual,
        CmpOp::Lt => FloatCC::LessThan,
        CmpOp::Lte => FloatCC::LessThanOrEqual,
    };
    let matched = b.ins().fcmp(cc, a, c);
    b.ins().brif(matched, true_blk, &[], false_blk, &[]);
}

#[allow(clippy::too_many_arguments)]
fn emit_cmp_col_bool(
    b: &mut FunctionBuilder<'_>,
    rt: &FilterImports,
    slots: &FilterSlots,
    lhs: usize,
    rhs: usize,
    negate: bool,
    true_blk: cranelift_codegen::ir::Block,
    false_blk: cranelift_codegen::ir::Block,
) {
    let lhs_v = b.ins().iconst(types::I32, lhs as i64);
    let lhs_addr = b.ins().stack_addr(slots.ptr_ty, slots.bool_slot, 0);
    let lhs_call = b.ins().call(rt.get_bool, &[slots.ctx_ptr, lhs_v, lhs_addr]);
    let lhs_present = b.inst_results(lhs_call)[0];

    let rhs_v = b.ins().iconst(types::I32, rhs as i64);
    let rhs_addr = b.ins().stack_addr(slots.ptr_ty, slots.bool_slot_rhs, 0);

    let cmp_blk = b.create_block();
    if negate {
        let rhs_call = b.ins().call(rt.get_bool, &[slots.ctx_ptr, rhs_v, rhs_addr]);
        let rhs_present = b.inst_results(rhs_call)[0];
        let lhs_null_blk = b.create_block();
        let lhs_some_blk = b.create_block();
        b.ins()
            .brif(lhs_present, lhs_some_blk, &[], lhs_null_blk, &[]);
        b.switch_to_block(lhs_null_blk);
        b.seal_block(lhs_null_blk);
        b.ins().brif(rhs_present, true_blk, &[], false_blk, &[]);
        b.switch_to_block(lhs_some_blk);
        b.seal_block(lhs_some_blk);
        b.ins().brif(rhs_present, cmp_blk, &[], true_blk, &[]);
    } else {
        let load_rhs_blk = b.create_block();
        b.ins().brif(lhs_present, load_rhs_blk, &[], false_blk, &[]);
        b.switch_to_block(load_rhs_blk);
        b.seal_block(load_rhs_blk);
        let rhs_call = b.ins().call(rt.get_bool, &[slots.ctx_ptr, rhs_v, rhs_addr]);
        let rhs_present = b.inst_results(rhs_call)[0];
        b.ins().brif(rhs_present, cmp_blk, &[], false_blk, &[]);
    }

    b.switch_to_block(cmp_blk);
    b.seal_block(cmp_blk);
    let a = b
        .ins()
        .stack_load(slots.ptr_ty, types::I8, slots.bool_slot, 0);
    let c = b
        .ins()
        .stack_load(slots.ptr_ty, types::I8, slots.bool_slot_rhs, 0);
    let cc = if negate {
        IntCC::NotEqual
    } else {
        IntCC::Equal
    };
    let matched = b.ins().icmp(cc, a, c);
    b.ins().brif(matched, true_blk, &[], false_blk, &[]);
}

fn finalize_function<M: Module>(
    module: &mut M,
    func_id: FuncId,
    symbol: &str,
    ctx: &mut Context,
    opts: &CompileOptions,
    clif_out: &mut String,
) -> Result<(), DataplaneError> {
    if opts.verify_ir {
        verify_function(&ctx.func, module.isa())
            .map_err(|e| DataplaneError::Codegen(format!("CLIF verification failed: {e}")))?;
    }
    if opts.capture_clif {
        use std::fmt::Write as _;
        let _ = writeln!(clif_out, "; symbol: {symbol}\n{}", ctx.func.display());
    }
    module
        .define_function(func_id, ctx)
        .map_err(|e| DataplaneError::Codegen(format!("define_function failed: {e}")))?;
    Ok(())
}
