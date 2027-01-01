//! C-ABI (`extern "C"`) host runtime helpers invoked by Cranelift-compiled
//! machine code via `JITBuilder::symbol`.
//!
//! Keeping lexical scanning, complex scalar checks, nested recursion, Arrow
//! buffer growth, and cold-path error formatting in Rust lets the Cranelift
//! kernels stay tight, branch-minimal, and register-resident while guaranteeing
//! zero-DOM streaming execution.

use std::collections::HashMap;
use std::slice;

use cranelift_jit::JITBuilder;
use superschematic_schema_runtime::{
    index_path, key_path, UnknownFields, ValidationError, ValidationErrors,
};

use crate::filter::{BoundFilterPlan, FilterRowView, StrOp};
use crate::plan::{
    FieldValueKind, ScalarKind, SchemaHash, TemporalFormat, TypePlan, ValueConstraints,
};
use crate::scalars::{
    epoch_to_micros, parse_iso8601_micros, parse_iso_date_days, validate_string_scalar,
};
use crate::scanner::{
    decode_string_span, parse_f64_bytes, parse_integer_bytes, JsonCursor, JsonKind, ScanError,
};

/// Native Cranelift field-key dispatcher signature (`(key_ptr, key_len) -> field_idx | -1`).
pub type DispatchFn = unsafe extern "C" fn(*const u8, usize) -> i32;

/// Content-addressed map of compiled Cranelift field dispatchers for nested
/// object types inside a [`TypePlan`].
pub type NestedDispatcherMap = HashMap<SchemaHash, DispatchFn>;

/// Sink receiving decoded column values emitted by a Cranelift row kernel.
pub trait RowSink {
    fn begin_row(&mut self) -> Result<(), String> {
        Ok(())
    }
    fn emit_i64(&mut self, _field_idx: usize, _value: i64) -> Result<(), String> {
        Ok(())
    }
    fn emit_f64(&mut self, _field_idx: usize, _value: f64) -> Result<(), String> {
        Ok(())
    }
    fn emit_bool(&mut self, _field_idx: usize, _value: bool) -> Result<(), String> {
        Ok(())
    }
    fn emit_str(&mut self, _field_idx: usize, _value: &str) -> Result<(), String> {
        Ok(())
    }
    fn emit_timestamp_micros(&mut self, _field_idx: usize, _micros: i64) -> Result<(), String> {
        Ok(())
    }
    fn emit_date_days(&mut self, _field_idx: usize, _days: i32) -> Result<(), String> {
        Ok(())
    }
    fn emit_raw_json(&mut self, _field_idx: usize, _raw: &[u8]) -> Result<(), String> {
        Ok(())
    }
    fn emit_null(&mut self, _field_idx: usize) -> Result<(), String> {
        Ok(())
    }
    fn finish_row(&mut self, _seen_mask: &[u64]) -> Result<(), String> {
        Ok(())
    }
    fn finish_row_with_errors(
        &mut self,
        seen_mask: &[u64],
        _errors: &mut ValidationErrors,
    ) -> Result<(), String> {
        self.finish_row(seen_mask)
    }
}

/// Execution context passed as an opaque pointer into `ss_decode_row_*`.
pub struct DecodeContext<'a> {
    pub plan: &'a TypePlan,
    pub sink: &'a mut dyn RowSink,
    pub unknown_fields: UnknownFields,
    pub errors: &'a mut ValidationErrors,
    pub validate: bool,
    /// Bitmask of top-level `List<Object>` field indices (0..63) whose element
    /// validation is performed downstream by a child Cranelift kernel in
    /// `RowSink::finish_row_with_errors` (eliminating double parsing).
    pub defer_list_validation_mask: u64,
    pub nested_dispatchers: Option<&'a NestedDispatcherMap>,
    pub key_scratch: Vec<u8>,
    pub val_scratch: Vec<u8>,
    pub scan_error: Option<ScanError>,
    pub sink_error: Option<String>,
}

impl<'a> DecodeContext<'a> {
    pub fn new(
        plan: &'a TypePlan,
        sink: &'a mut dyn RowSink,
        unknown_fields: UnknownFields,
        errors: &'a mut ValidationErrors,
        validate: bool,
    ) -> Self {
        Self {
            plan,
            sink,
            unknown_fields,
            errors,
            validate,
            defer_list_validation_mask: 0,
            nested_dispatchers: None,
            key_scratch: Vec::new(),
            val_scratch: Vec::new(),
            scan_error: None,
            sink_error: None,
        }
    }

    pub fn with_nested_dispatchers(mut self, map: &'a NestedDispatcherMap) -> Self {
        self.nested_dispatchers = Some(map);
        self
    }
}

/// Execution context passed into `ss_eval_filter_*`.
#[repr(C)]
pub struct FilterContext<'a> {
    /// Must remain first: CLIF loads this pointer at offset zero.
    pub numeric_literals: *const u64,
    pub plan: &'a BoundFilterPlan,
    pub row: &'a dyn FilterRowView,
}

/// Registers every `extern "C"` helper symbol on a Cranelift [`JITBuilder`].
pub fn register_runtime_symbols(builder: &mut JITBuilder) {
    builder.symbol("ss_rt_open_object", ss_rt_open_object as *const u8);
    builder.symbol("ss_rt_next_key", ss_rt_next_key as *const u8);
    builder.symbol(
        "ss_rt_scan_i64_or_null",
        ss_rt_scan_i64_or_null as *const u8,
    );
    builder.symbol(
        "ss_rt_scan_f64_or_null",
        ss_rt_scan_f64_or_null as *const u8,
    );
    builder.symbol(
        "ss_rt_scan_bool_or_null",
        ss_rt_scan_bool_or_null as *const u8,
    );
    builder.symbol("ss_rt_emit_i64", ss_rt_emit_i64 as *const u8);
    builder.symbol("ss_rt_emit_f64", ss_rt_emit_f64 as *const u8);
    builder.symbol("ss_rt_emit_bool", ss_rt_emit_bool as *const u8);
    builder.symbol("ss_rt_record_i64_min", ss_rt_record_i64_min as *const u8);
    builder.symbol("ss_rt_record_i64_max", ss_rt_record_i64_max as *const u8);
    builder.symbol("ss_rt_record_f64_min", ss_rt_record_f64_min as *const u8);
    builder.symbol("ss_rt_record_f64_max", ss_rt_record_f64_max as *const u8);
    builder.symbol("ss_rt_handle_field", ss_rt_handle_field as *const u8);
    builder.symbol("ss_rt_handle_unknown", ss_rt_handle_unknown as *const u8);
    builder.symbol(
        "ss_rt_record_missing_word",
        ss_rt_record_missing_word as *const u8,
    );
    builder.symbol("ss_rt_finish_row", ss_rt_finish_row as *const u8);
    // Filter runtime helpers.
    builder.symbol("ss_rt_row_is_null", ss_rt_row_is_null as *const u8);
    builder.symbol("ss_rt_row_get_i64", ss_rt_row_get_i64 as *const u8);
    builder.symbol("ss_rt_row_get_f64", ss_rt_row_get_f64 as *const u8);
    builder.symbol("ss_rt_row_get_bool", ss_rt_row_get_bool as *const u8);
    builder.symbol("ss_rt_row_get_u128", ss_rt_row_get_u128 as *const u8);
    builder.symbol("ss_rt_row_cmp_str", ss_rt_row_cmp_str as *const u8);
    builder.symbol("ss_rt_row_in_str", ss_rt_row_in_str as *const u8);
    builder.symbol("ss_rt_row_cmp_col_str", ss_rt_row_cmp_col_str as *const u8);
}

#[inline]
unsafe fn input_slice<'a>(ptr: *const u8, len: usize) -> &'a [u8] {
    if len == 0 {
        &[]
    } else {
        slice::from_raw_parts(ptr, len)
    }
}

/// Opens the top-level JSON object.
///
/// Returns:
/// - `0`: `{` consumed; proceed into field loop.
/// - `1`: top-level `null` (accepted for non-`@strictJSON`, error recorded for `@strictJSON`).
/// - `2`: non-object JSON value (error recorded if `strict_json`).
/// - `-1`: invalid JSON syntax.
/// - `-2`: sink begin_row error.
///
/// # Safety
/// Called only by Cranelift-compiled kernels with valid non-null `pos_out` and
/// `ctx_ptr` pointers and an `input_ptr`/`input_len` byte slice valid for the
/// duration of the call.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_open_object(
    input_ptr: *const u8,
    input_len: usize,
    pos_out: *mut usize,
    ctx_ptr: *mut DecodeContext<'_>,
) -> i32 {
    let ctx = &mut *ctx_ptr;
    let bytes = input_slice(input_ptr, input_len);
    let mut cur = JsonCursor::new(bytes);
    match cur.peek_kind() {
        JsonKind::Object => {
            if let Err(err) = cur.expect_byte(b'{') {
                ctx.scan_error = Some(err);
                return -1;
            }
            if let Err(err) = ctx.sink.begin_row() {
                ctx.sink_error = Some(err);
                return -2;
            }
            *pos_out = cur.pos();
            0
        }
        JsonKind::Null => {
            if let Err(err) = cur.read_null().and_then(|()| cur.expect_eof()) {
                ctx.scan_error = Some(err);
                return -1;
            }
            *pos_out = cur.pos();
            1
        }
        JsonKind::Invalid => {
            ctx.scan_error = Some(ScanError {
                offset: cur.pos(),
                message: "invalid JSON input",
            });
            -1
        }
        _ => {
            if let Err(err) = cur.skip_value().and_then(|_| cur.expect_eof()) {
                ctx.scan_error = Some(err);
                return -1;
            }
            if ctx.validate && ctx.plan.strict_json {
                ctx.errors.add("$", "object", "expected an object");
            }
            *pos_out = cur.pos();
            2
        }
    }
}

/// Scans the next key of the open JSON object.
///
/// Returns:
/// - `1`: key scanned; `*key_ptr_out` / `*key_len_out` hold UTF-8 bytes.
/// - `0`: closing `}` reached.
/// - `-1`: JSON syntax error.
///
/// # Safety
/// Called only by Cranelift-compiled kernels with valid pointers for
/// `pos_inout`, `key_ptr_out`, `key_len_out`, `ctx_ptr`, and the input slice.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_next_key(
    input_ptr: *const u8,
    input_len: usize,
    pos_inout: *mut usize,
    first: i8,
    key_ptr_out: *mut *const u8,
    key_len_out: *mut usize,
    ctx_ptr: *mut DecodeContext<'_>,
) -> i32 {
    let ctx = &mut *ctx_ptr;
    let bytes = input_slice(input_ptr, input_len);
    let mut cur = JsonCursor::from_pos(bytes, *pos_inout);
    match cur.next_object_key(first != 0) {
        Ok(None) => {
            *pos_inout = cur.pos();
            0
        }
        Ok(Some(span)) => {
            *pos_inout = cur.pos();
            if !span.escaped {
                *key_ptr_out = span.raw.as_ptr();
                *key_len_out = span.raw.len();
                1
            } else {
                match decode_string_span(span, &mut ctx.key_scratch) {
                    Ok(decoded) => {
                        *key_ptr_out = decoded.as_ptr();
                        *key_len_out = decoded.len();
                        1
                    }
                    Err(err) => {
                        ctx.scan_error = Some(err);
                        -1
                    }
                }
            }
        }
        Err(err) => {
            ctx.scan_error = Some(err);
            -1
        }
    }
}

/// Scans an integer field value or `null`.
///
/// Returns:
/// - `1`: integer parsed into `*val_out`.
/// - `0`: JSON `null`.
/// - `2`: present non-integer value (skipped; `"type"` error recorded when validating).
/// - `-1`: JSON syntax error.
///
/// # Safety
/// Called only by Cranelift-compiled kernels with valid pointers and an
/// in-bounds `field_idx`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_scan_i64_or_null(
    input_ptr: *const u8,
    input_len: usize,
    pos_inout: *mut usize,
    val_out: *mut i64,
    ctx_ptr: *mut DecodeContext<'_>,
    field_idx: i32,
) -> i32 {
    let ctx = &mut *ctx_ptr;
    let bytes = input_slice(input_ptr, input_len);
    let mut cur = JsonCursor::from_pos(bytes, *pos_inout);
    let field = &ctx.plan.fields[field_idx as usize];
    match cur.peek_kind() {
        JsonKind::Null => {
            if let Err(err) = cur.read_null() {
                ctx.scan_error = Some(err);
                return -1;
            }
            *pos_inout = cur.pos();
            if let Err(err) = ctx.sink.emit_null(field.index) {
                ctx.sink_error = Some(err);
                return -2;
            }
            0
        }
        JsonKind::Number => match cur.read_number_raw() {
            Ok(raw) => {
                *pos_inout = cur.pos();
                if let Some(v) = parse_integer_bytes(raw) {
                    *val_out = v;
                    1
                } else {
                    if ctx.validate {
                        ctx.errors.add(&field.name, "type", "expected an integer");
                    }
                    2
                }
            }
            Err(err) => {
                ctx.scan_error = Some(err);
                -1
            }
        },
        _ => match cur.skip_value() {
            Ok(_) => {
                *pos_inout = cur.pos();
                if ctx.validate {
                    ctx.errors.add(&field.name, "type", "expected an integer");
                }
                2
            }
            Err(err) => {
                ctx.scan_error = Some(err);
                -1
            }
        },
    }
}

/// Scans a finite `f64` field value or `null`.
///
/// # Safety
/// Called only by Cranelift-compiled kernels with valid pointers and an
/// in-bounds `field_idx`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_scan_f64_or_null(
    input_ptr: *const u8,
    input_len: usize,
    pos_inout: *mut usize,
    val_out: *mut f64,
    ctx_ptr: *mut DecodeContext<'_>,
    field_idx: i32,
) -> i32 {
    let ctx = &mut *ctx_ptr;
    let bytes = input_slice(input_ptr, input_len);
    let mut cur = JsonCursor::from_pos(bytes, *pos_inout);
    let field = &ctx.plan.fields[field_idx as usize];
    match cur.peek_kind() {
        JsonKind::Null => {
            if let Err(err) = cur.read_null() {
                ctx.scan_error = Some(err);
                return -1;
            }
            *pos_inout = cur.pos();
            if let Err(err) = ctx.sink.emit_null(field.index) {
                ctx.sink_error = Some(err);
                return -2;
            }
            0
        }
        JsonKind::Number => match cur.read_number_raw() {
            Ok(raw) => {
                *pos_inout = cur.pos();
                if let Some(v) = parse_f64_bytes(raw) {
                    *val_out = v;
                    1
                } else {
                    if ctx.validate {
                        ctx.errors.add(&field.name, "type", "expected a number");
                    }
                    2
                }
            }
            Err(err) => {
                ctx.scan_error = Some(err);
                -1
            }
        },
        _ => match cur.skip_value() {
            Ok(_) => {
                *pos_inout = cur.pos();
                if ctx.validate {
                    ctx.errors.add(&field.name, "type", "expected a number");
                }
                2
            }
            Err(err) => {
                ctx.scan_error = Some(err);
                -1
            }
        },
    }
}

/// Scans a boolean field value or `null`.
///
/// # Safety
/// Called only by Cranelift-compiled kernels with valid pointers and an
/// in-bounds `field_idx`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_scan_bool_or_null(
    input_ptr: *const u8,
    input_len: usize,
    pos_inout: *mut usize,
    val_out: *mut i8,
    ctx_ptr: *mut DecodeContext<'_>,
    field_idx: i32,
) -> i32 {
    let ctx = &mut *ctx_ptr;
    let bytes = input_slice(input_ptr, input_len);
    let mut cur = JsonCursor::from_pos(bytes, *pos_inout);
    let field = &ctx.plan.fields[field_idx as usize];
    match cur.peek_kind() {
        JsonKind::Null => {
            if let Err(err) = cur.read_null() {
                ctx.scan_error = Some(err);
                return -1;
            }
            *pos_inout = cur.pos();
            if let Err(err) = ctx.sink.emit_null(field.index) {
                ctx.sink_error = Some(err);
                return -2;
            }
            0
        }
        JsonKind::Bool => match cur.read_bool() {
            Ok(b) => {
                *pos_inout = cur.pos();
                *val_out = i8::from(b);
                1
            }
            Err(err) => {
                ctx.scan_error = Some(err);
                -1
            }
        },
        _ => match cur.skip_value() {
            Ok(_) => {
                *pos_inout = cur.pos();
                if ctx.validate {
                    ctx.errors.add(&field.name, "type", "expected a boolean");
                }
                2
            }
            Err(err) => {
                ctx.scan_error = Some(err);
                -1
            }
        },
    }
}

/// Emits an `i64` field value into the active row sink.
///
/// # Safety
/// Called only by Cranelift-compiled kernels with a valid `ctx_ptr`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_emit_i64(
    ctx_ptr: *mut DecodeContext<'_>,
    field_idx: i32,
    val: i64,
) -> i32 {
    let ctx = &mut *ctx_ptr;
    match ctx.sink.emit_i64(field_idx as usize, val) {
        Ok(()) => 0,
        Err(err) => {
            ctx.sink_error = Some(err);
            -2
        }
    }
}

/// Emits an `f64` field value into the active row sink.
///
/// # Safety
/// Called only by Cranelift-compiled kernels with a valid `ctx_ptr`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_emit_f64(
    ctx_ptr: *mut DecodeContext<'_>,
    field_idx: i32,
    val: f64,
) -> i32 {
    let ctx = &mut *ctx_ptr;
    match ctx.sink.emit_f64(field_idx as usize, val) {
        Ok(()) => 0,
        Err(err) => {
            ctx.sink_error = Some(err);
            -2
        }
    }
}

/// Emits a boolean field value into the active row sink.
///
/// # Safety
/// Called only by Cranelift-compiled kernels with a valid `ctx_ptr`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_emit_bool(
    ctx_ptr: *mut DecodeContext<'_>,
    field_idx: i32,
    val: i8,
) -> i32 {
    let ctx = &mut *ctx_ptr;
    match ctx.sink.emit_bool(field_idx as usize, val != 0) {
        Ok(()) => 0,
        Err(err) => {
            ctx.sink_error = Some(err);
            -2
        }
    }
}

/// Records an integer minimum bound violation on the active `DecodeContext`.
///
/// # Safety
/// Called only by Cranelift-compiled kernels with a valid `ctx_ptr` and in-bounds `field_idx`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_record_i64_min(
    ctx_ptr: *mut DecodeContext<'_>,
    field_idx: i32,
    min: i64,
) {
    let ctx = &mut *ctx_ptr;
    if ctx.validate {
        let field = &ctx.plan.fields[field_idx as usize];
        ctx.errors
            .add(&field.name, "min", format!("must be at least {min}"));
    }
}

/// Records an integer maximum bound violation on the active `DecodeContext`.
///
/// # Safety
/// Called only by Cranelift-compiled kernels with a valid `ctx_ptr` and in-bounds `field_idx`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_record_i64_max(
    ctx_ptr: *mut DecodeContext<'_>,
    field_idx: i32,
    max: i64,
) {
    let ctx = &mut *ctx_ptr;
    if ctx.validate {
        let field = &ctx.plan.fields[field_idx as usize];
        ctx.errors
            .add(&field.name, "max", format!("must be at most {max}"));
    }
}

/// Records a floating-point minimum bound violation on the active `DecodeContext`.
///
/// # Safety
/// Called only by Cranelift-compiled kernels with a valid `ctx_ptr` and in-bounds `field_idx`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_record_f64_min(
    ctx_ptr: *mut DecodeContext<'_>,
    field_idx: i32,
    min: f64,
) {
    let ctx = &mut *ctx_ptr;
    if ctx.validate {
        let field = &ctx.plan.fields[field_idx as usize];
        ctx.errors
            .add(&field.name, "min", format!("must be at least {min}"));
    }
}

/// Records a floating-point maximum bound violation on the active `DecodeContext`.
///
/// # Safety
/// Called only by Cranelift-compiled kernels with a valid `ctx_ptr` and in-bounds `field_idx`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_record_f64_max(
    ctx_ptr: *mut DecodeContext<'_>,
    field_idx: i32,
    max: f64,
) {
    let ctx = &mut *ctx_ptr;
    if ctx.validate {
        let field = &ctx.plan.fields[field_idx as usize];
        ctx.errors
            .add(&field.name, "max", format!("must be at most {max}"));
    }
}

/// Handles strings, semantic scalars, enums, `Generic.JSON`, nested objects,
/// lists, grids, maps, and `RequiredNull` fields without DOM allocation.
///
/// Returns `1` if a present non-null value was seen, `0` if absent/null,
/// `-1` on JSON syntax error, `-2` on sink error.
///
/// # Safety
/// Called only by Cranelift-compiled kernels with valid pointers and an
/// in-bounds `field_idx`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_handle_field(
    input_ptr: *const u8,
    input_len: usize,
    pos_inout: *mut usize,
    ctx_ptr: *mut DecodeContext<'_>,
    field_idx: i32,
) -> i32 {
    let ctx = &mut *ctx_ptr;
    let bytes = input_slice(input_ptr, input_len);
    let mut cur = JsonCursor::from_pos(bytes, *pos_inout);
    let field = &ctx.plan.fields[field_idx as usize];
    let defer_list_elems = ctx.validate
        && field.index < 64
        && (ctx.defer_list_validation_mask & (1_u64 << field.index)) != 0
        && matches!(field.kind, FieldValueKind::List(_));
    let res = if defer_list_elems {
        handle_deferred_list_field(&mut cur, &field.name, field.index, ctx.sink, ctx.errors)
    } else {
        handle_field_value(
            &mut cur,
            &field.kind,
            &field.constraints,
            &field.name,
            ctx.plan.strict_json,
            ctx.validate,
            Some(field.index),
            ctx.sink,
            ctx.errors,
            &mut ctx.val_scratch,
            ctx.nested_dispatchers,
        )
    };
    *pos_inout = cur.pos();
    match res {
        Ok(present) => i32::from(present),
        Err(FieldHandleErr::Scan(err)) => {
            ctx.scan_error = Some(err);
            -1
        }
        Err(FieldHandleErr::Sink(err)) => {
            ctx.sink_error = Some(err);
            -2
        }
    }
}

enum FieldHandleErr {
    Scan(ScanError),
    Sink(String),
}

impl From<ScanError> for FieldHandleErr {
    fn from(value: ScanError) -> Self {
        Self::Scan(value)
    }
}

fn handle_deferred_list_field(
    cur: &mut JsonCursor<'_>,
    path: &str,
    col: usize,
    sink: &mut dyn RowSink,
    errors: &mut ValidationErrors,
) -> Result<bool, FieldHandleErr> {
    match cur.peek_kind() {
        JsonKind::Null => {
            cur.read_null()?;
            sink.emit_null(col).map_err(FieldHandleErr::Sink)?;
            Ok(false)
        }
        JsonKind::Array => {
            let raw = cur.skip_value()?;
            sink.emit_raw_json(col, raw).map_err(FieldHandleErr::Sink)?;
            Ok(true)
        }
        _ => {
            cur.skip_value()?;
            errors.add(path, "type", "expected an array");
            Ok(true)
        }
    }
}

#[allow(clippy::too_many_arguments, clippy::cognitive_complexity)]
fn handle_field_value(
    cur: &mut JsonCursor<'_>,
    kind: &FieldValueKind,
    constraints: &ValueConstraints,
    path: &str,
    strict_parent: bool,
    validate: bool,
    emit_col: Option<usize>,
    sink: &mut dyn RowSink,
    errors: &mut ValidationErrors,
    scratch: &mut Vec<u8>,
    nested_dispatchers: Option<&NestedDispatcherMap>,
) -> Result<bool, FieldHandleErr> {
    if matches!(kind, FieldValueKind::RequiredNull) {
        if cur.peek_kind() == JsonKind::Null {
            cur.read_null()?;
            if let Some(col) = emit_col {
                sink.emit_null(col).map_err(FieldHandleErr::Sink)?;
            }
            return Ok(true);
        }
        cur.skip_value()?;
        if validate {
            errors.add(path, "type", "expected null");
        }
        return Ok(true);
    }

    if cur.peek_kind() == JsonKind::Null {
        cur.read_null()?;
        if let Some(col) = emit_col {
            sink.emit_null(col).map_err(FieldHandleErr::Sink)?;
        }
        return Ok(false);
    }

    match kind {
        FieldValueKind::Scalar(sk) => handle_scalar_value(
            cur,
            *sk,
            constraints,
            path,
            validate,
            emit_col,
            sink,
            errors,
            scratch,
        ),
        FieldValueKind::Enum { name, values } => {
            if cur.peek_kind() != JsonKind::String {
                cur.skip_value()?;
                if validate {
                    errors.add(path, "type", "expected a string");
                }
                return Ok(true);
            }
            let span = cur.read_string_span()?;
            let text = decode_string_span(span, scratch)?;
            if validate && !values.iter().any(|v| v == text) {
                errors.add(path, "enum", format!("must be a valid {name} value"));
            } else if validate
                && !constraints.allowed.is_empty()
                && !constraints.allowed.iter().any(|v| v == text)
            {
                errors.add(
                    path,
                    "in",
                    format!("must be one of: {}", constraints.allowed.join(", ")),
                );
            }
            if let Some(col) = emit_col {
                sink.emit_str(col, text).map_err(FieldHandleErr::Sink)?;
            }
            Ok(true)
        }
        FieldValueKind::Object(sub_plan) => {
            if cur.peek_kind() != JsonKind::Object {
                cur.skip_value()?;
                if validate {
                    errors.add(path, "type", "expected an object");
                }
                return Ok(true);
            }
            let raw_start = cur.pos();
            let raw_obj = cur.skip_value()?;
            if validate {
                let mut nested_errs = ValidationErrors::new();
                validate_nested_object(sub_plan, raw_obj, &mut nested_errs, nested_dispatchers)?;
                if !nested_errs.is_empty() {
                    if strict_parent {
                        errors.add(path, "object", nested_errs.to_string());
                    } else {
                        errors.nest(path, nested_errs);
                    }
                }
            }
            if let Some(col) = emit_col {
                let _ = raw_start;
                sink.emit_raw_json(col, raw_obj)
                    .map_err(FieldHandleErr::Sink)?;
            }
            Ok(true)
        }
        FieldValueKind::List(inner) => {
            if cur.peek_kind() != JsonKind::Array {
                cur.skip_value()?;
                if validate {
                    errors.add(path, "type", "expected an array");
                }
                return Ok(true);
            }
            if !validate {
                let raw = cur.skip_value()?;
                if let Some(col) = emit_col {
                    sink.emit_raw_json(col, raw).map_err(FieldHandleErr::Sink)?;
                }
                return Ok(true);
            }
            let raw_start = cur.pos();
            cur.expect_byte(b'[')?;
            let mut count = 0_usize;
            let mut first = true;
            let mut key_buf = Vec::new();
            let mut val_buf = Vec::new();
            while cur.next_array_item(first)? {
                first = false;
                if cur.peek_kind() == JsonKind::Null {
                    cur.read_null()?;
                    errors.push(index_path(path, count), ValidationError::required());
                } else if let FieldValueKind::Object(sub_plan) = inner.as_ref() {
                    if cur.peek_kind() != JsonKind::Object {
                        cur.skip_value()?;
                        errors.add(index_path(path, count), "type", "expected an object");
                    } else {
                        let raw_obj = cur.skip_value()?;
                        let mut nested_errs = ValidationErrors::new();
                        validate_nested_object_with_bufs(
                            sub_plan,
                            raw_obj,
                            &mut nested_errs,
                            nested_dispatchers,
                            &mut key_buf,
                            &mut val_buf,
                        )?;
                        if !nested_errs.is_empty() {
                            let item_path = index_path(path, count);
                            if strict_parent {
                                errors.add(item_path, "object", nested_errs.to_string());
                            } else {
                                errors.nest(item_path, nested_errs);
                            }
                        }
                    }
                } else {
                    let item_path = index_path(path, count);
                    handle_field_value(
                        cur,
                        inner,
                        constraints,
                        &item_path,
                        strict_parent,
                        true,
                        None,
                        sink,
                        errors,
                        &mut val_buf,
                        nested_dispatchers,
                    )?;
                }
                count += 1;
            }
            let raw_end = cur.pos();
            check_list_bounds(errors, path, count, constraints);
            if let Some(col) = emit_col {
                sink.emit_raw_json(col, &cur.input()[raw_start..raw_end])
                    .map_err(FieldHandleErr::Sink)?;
            }
            Ok(true)
        }
        FieldValueKind::Grid(inner) => {
            if cur.peek_kind() != JsonKind::Array {
                cur.skip_value()?;
                if validate {
                    errors.add(path, "type", "expected an array");
                }
                return Ok(true);
            }
            let raw_start = cur.pos();
            cur.expect_byte(b'[')?;
            let mut row_count = 0_usize;
            let mut first_row = true;
            while cur.next_array_item(first_row)? {
                first_row = false;
                let row_path = index_path(path, row_count);
                if cur.peek_kind() == JsonKind::Null {
                    cur.read_null()?;
                    if validate {
                        errors.push(row_path, ValidationError::required());
                    }
                } else if cur.peek_kind() != JsonKind::Array {
                    cur.skip_value()?;
                    if validate {
                        errors.add(row_path, "type", "expected an array");
                    }
                } else {
                    cur.expect_byte(b'[')?;
                    let mut col_idx = 0_usize;
                    let mut first_item = true;
                    while cur.next_array_item(first_item)? {
                        first_item = false;
                        let item_path = index_path(&row_path, col_idx);
                        if cur.peek_kind() == JsonKind::Null {
                            cur.read_null()?;
                            if validate {
                                errors.push(item_path, ValidationError::required());
                            }
                        } else {
                            let mut elem_scratch = Vec::new();
                            handle_field_value(
                                cur,
                                inner,
                                constraints,
                                &item_path,
                                strict_parent,
                                validate,
                                None,
                                sink,
                                errors,
                                &mut elem_scratch,
                                nested_dispatchers,
                            )?;
                        }
                        col_idx += 1;
                    }
                }
                row_count += 1;
            }
            let raw_end = cur.pos();
            if validate {
                check_list_bounds(errors, path, row_count, constraints);
            }
            if let Some(col) = emit_col {
                sink.emit_raw_json(col, &cur.input()[raw_start..raw_end])
                    .map_err(FieldHandleErr::Sink)?;
            }
            Ok(true)
        }
        FieldValueKind::Map(inner) => {
            if cur.peek_kind() != JsonKind::Object {
                cur.skip_value()?;
                if validate {
                    errors.add(path, "object", "expected a map");
                }
                return Ok(true);
            }
            let raw_start = cur.pos();
            cur.expect_byte(b'{')?;
            let mut count = 0_usize;
            let mut first = true;
            let mut key_buf = Vec::new();
            while let Some(key_span) = cur.next_object_key(first)? {
                first = false;
                let key = decode_string_span(key_span, &mut key_buf)?;
                let entry_path = key_path(path, key);
                if cur.peek_kind() == JsonKind::Null {
                    cur.read_null()?;
                    if validate {
                        errors.push(entry_path, ValidationError::required());
                    }
                } else {
                    let mut elem_scratch = Vec::new();
                    handle_field_value(
                        cur,
                        inner,
                        constraints,
                        &entry_path,
                        strict_parent,
                        validate,
                        None,
                        sink,
                        errors,
                        &mut elem_scratch,
                        nested_dispatchers,
                    )?;
                }
                count += 1;
            }
            let raw_end = cur.pos();
            if validate {
                check_list_bounds(errors, path, count, constraints);
            }
            if let Some(col) = emit_col {
                sink.emit_raw_json(col, &cur.input()[raw_start..raw_end])
                    .map_err(FieldHandleErr::Sink)?;
            }
            Ok(true)
        }
        FieldValueKind::RequiredNull => unreachable!(),
    }
}

#[allow(clippy::too_many_arguments, clippy::cognitive_complexity)]
fn handle_scalar_value(
    cur: &mut JsonCursor<'_>,
    sk: ScalarKind,
    constraints: &ValueConstraints,
    path: &str,
    validate: bool,
    emit_col: Option<usize>,
    sink: &mut dyn RowSink,
    errors: &mut ValidationErrors,
    scratch: &mut Vec<u8>,
) -> Result<bool, FieldHandleErr> {
    match sk {
        ScalarKind::AnyJson => {
            let raw = cur.skip_value()?;
            if let Some(col) = emit_col {
                sink.emit_raw_json(col, raw).map_err(FieldHandleErr::Sink)?;
            }
            Ok(true)
        }
        ScalarKind::StructuredObject => {
            let kind = cur.peek_kind();
            let raw = cur.skip_value()?;
            if validate && !matches!(kind, JsonKind::Object | JsonKind::String) {
                errors.add(path, "type", "expected a JSON object");
            }
            if let Some(col) = emit_col {
                sink.emit_raw_json(col, raw).map_err(FieldHandleErr::Sink)?;
            }
            Ok(true)
        }
        ScalarKind::StructuredArray | ScalarKind::Vector => {
            let kind = cur.peek_kind();
            if kind == JsonKind::Array {
                let start = cur.pos();
                cur.expect_byte(b'[')?;
                let mut len = 0_usize;
                let mut first = true;
                while cur.next_array_item(first)? {
                    first = false;
                    cur.skip_value()?;
                    len += 1;
                }
                let raw = &cur.input()[start..cur.pos()];
                if validate {
                    if let Some(dims) = constraints.dimensions {
                        if len != dims {
                            errors.add(
                                path,
                                "dimensions",
                                format!("must have exactly {dims} dimensions"),
                            );
                        }
                    }
                }
                if let Some(col) = emit_col {
                    sink.emit_raw_json(col, raw).map_err(FieldHandleErr::Sink)?;
                }
                Ok(true)
            } else if kind == JsonKind::String {
                let start = cur.pos();
                let span = cur.read_string_span()?;
                let raw = &cur.input()[start..cur.pos()];
                if validate {
                    if let Some(dims) = constraints.dimensions {
                        let text = decode_string_span(span, scratch)?;
                        if let Some(len) = count_json_array_text_len(text.as_bytes()) {
                            if len != dims {
                                errors.add(
                                    path,
                                    "dimensions",
                                    format!("must have exactly {dims} dimensions"),
                                );
                            }
                        }
                    }
                }
                if let Some(col) = emit_col {
                    sink.emit_raw_json(col, raw).map_err(FieldHandleErr::Sink)?;
                }
                Ok(true)
            } else {
                cur.skip_value()?;
                if validate {
                    errors.add(path, "type", "expected a JSON array");
                }
                Ok(true)
            }
        }
        ScalarKind::Int64 | ScalarKind::Int32 | ScalarKind::Int16 => {
            if cur.peek_kind() != JsonKind::Number {
                cur.skip_value()?;
                if validate {
                    errors.add(path, "type", "expected an integer");
                }
                return Ok(true);
            }
            let raw = cur.read_number_raw()?;
            if let Some(v) = parse_integer_bytes(raw) {
                if validate {
                    check_numeric_bounds_i64(errors, path, v, constraints);
                }
                if let Some(col) = emit_col {
                    sink.emit_i64(col, v).map_err(FieldHandleErr::Sink)?;
                }
            } else if validate {
                errors.add(path, "type", "expected an integer");
            }
            Ok(true)
        }
        ScalarKind::Float64 | ScalarKind::Float32 => {
            if cur.peek_kind() != JsonKind::Number {
                cur.skip_value()?;
                if validate {
                    errors.add(path, "type", "expected a number");
                }
                return Ok(true);
            }
            let raw = cur.read_number_raw()?;
            if let Some(v) = parse_f64_bytes(raw) {
                if validate {
                    check_numeric_bounds_f64(errors, path, v, constraints);
                }
                if let Some(col) = emit_col {
                    sink.emit_f64(col, v).map_err(FieldHandleErr::Sink)?;
                }
            } else if validate {
                errors.add(path, "type", "expected a number");
            }
            Ok(true)
        }
        ScalarKind::Boolean => {
            if cur.peek_kind() != JsonKind::Bool {
                cur.skip_value()?;
                if validate {
                    errors.add(path, "type", "expected a boolean");
                }
                return Ok(true);
            }
            let b = cur.read_bool()?;
            if let Some(col) = emit_col {
                sink.emit_bool(col, b).map_err(FieldHandleErr::Sink)?;
            }
            Ok(true)
        }
        ScalarKind::DateTime(fmt) if fmt != TemporalFormat::Iso8601 => {
            if cur.peek_kind() == JsonKind::Number {
                let raw = cur.read_number_raw()?;
                match parse_integer_bytes(raw).and_then(|n| epoch_to_micros(n, fmt)) {
                    Some(micros) => {
                        if let Some(col) = emit_col {
                            sink.emit_timestamp_micros(col, micros)
                                .map_err(FieldHandleErr::Sink)?;
                        }
                    }
                    None => {
                        if validate {
                            errors.add(path, "parse", "invalid Temporal.DateTime");
                        }
                    }
                }
                Ok(true)
            } else if cur.peek_kind() == JsonKind::String {
                let span = cur.read_string_span()?;
                let text = decode_string_span(span, scratch)?;
                if let Some(micros) = parse_iso8601_micros(text) {
                    if let Some(col) = emit_col {
                        sink.emit_timestamp_micros(col, micros)
                            .map_err(FieldHandleErr::Sink)?;
                    }
                } else if validate {
                    errors.add(path, "parse", "invalid Temporal.DateTime");
                }
                Ok(true)
            } else {
                cur.skip_value()?;
                if validate {
                    errors.add(path, "type", "expected a timestamp");
                }
                Ok(true)
            }
        }
        ScalarKind::DateTime(TemporalFormat::Iso8601) => {
            if cur.peek_kind() != JsonKind::String {
                cur.skip_value()?;
                if validate {
                    errors.add(path, "type", "expected a string");
                }
                return Ok(true);
            }
            let span = cur.read_string_span()?;
            let text = decode_string_span(span, scratch)?;
            if text.is_empty() && constraints.empty_is_missing {
                if let Some(col) = emit_col {
                    sink.emit_null(col).map_err(FieldHandleErr::Sink)?;
                }
                return Ok(false);
            }
            let parsed = parse_iso8601_micros(text);
            if validate {
                let mut field_errs = Vec::new();
                validate_string_scalar(
                    if parsed.is_some() {
                        ScalarKind::PlainString
                    } else {
                        sk
                    },
                    text,
                    span.ascii,
                    constraints,
                    &mut field_errs,
                );
                if !field_errs.is_empty() {
                    errors.set(path, field_errs);
                }
            }
            if let Some(col) = emit_col {
                if let Some(micros) = parsed {
                    sink.emit_timestamp_micros(col, micros)
                        .map_err(FieldHandleErr::Sink)?;
                } else {
                    sink.emit_null(col).map_err(FieldHandleErr::Sink)?;
                }
            }
            Ok(true)
        }
        ScalarKind::Date => {
            if cur.peek_kind() != JsonKind::String {
                cur.skip_value()?;
                if validate {
                    errors.add(path, "type", "expected a string");
                }
                return Ok(true);
            }
            let span = cur.read_string_span()?;
            let text = decode_string_span(span, scratch)?;
            if text.is_empty() && constraints.empty_is_missing {
                if let Some(col) = emit_col {
                    sink.emit_null(col).map_err(FieldHandleErr::Sink)?;
                }
                return Ok(false);
            }
            let parsed = parse_iso_date_days(text);
            if validate {
                let mut field_errs = Vec::new();
                validate_string_scalar(
                    if parsed.is_some() {
                        ScalarKind::PlainString
                    } else {
                        sk
                    },
                    text,
                    span.ascii,
                    constraints,
                    &mut field_errs,
                );
                if !field_errs.is_empty() {
                    errors.set(path, field_errs);
                }
            }
            if let Some(col) = emit_col {
                if let Some(days) = parsed {
                    sink.emit_date_days(col, days)
                        .map_err(FieldHandleErr::Sink)?;
                } else {
                    sink.emit_null(col).map_err(FieldHandleErr::Sink)?;
                }
            }
            Ok(true)
        }
        _ => {
            if cur.peek_kind() != JsonKind::String {
                cur.skip_value()?;
                if validate {
                    errors.add(path, "type", "expected a string");
                }
                return Ok(true);
            }
            let span = cur.read_string_span()?;
            let text = decode_string_span(span, scratch)?;
            if text.is_empty() && constraints.empty_is_missing {
                if let Some(col) = emit_col {
                    sink.emit_str(col, text).map_err(FieldHandleErr::Sink)?;
                }
                return Ok(false);
            }
            if validate {
                let mut field_errs = Vec::new();
                validate_string_scalar(sk, text, span.ascii, constraints, &mut field_errs);
                if !field_errs.is_empty() {
                    errors.set(path, field_errs);
                }
            }
            if let Some(col) = emit_col {
                sink.emit_str(col, text).map_err(FieldHandleErr::Sink)?;
            }
            Ok(true)
        }
    }
}

/// Looks up `key` on `plan` via its Cranelift SWAR dispatcher when compiled,
/// falling back to `plan.field_index(key)` otherwise.
#[inline]
pub(crate) fn dispatch_plan_key(
    plan: &TypePlan,
    key: &str,
    nested_dispatchers: Option<&NestedDispatcherMap>,
) -> Option<usize> {
    if let Some(&dispatch_fn) = nested_dispatchers.and_then(|m| m.get(&plan.hash)) {
        // SAFETY: `dispatch_fn` was compiled by `emit_dispatch_fn` for `plan`
        // inside a `JITModule` kept alive by the active `CompiledType`.
        let idx = unsafe { dispatch_fn(key.as_bytes().as_ptr(), key.len()) };
        return if idx >= 0 { Some(idx as usize) } else { None };
    }
    plan.field_index(key)
}

fn validate_nested_object(
    plan: &TypePlan,
    raw: &[u8],
    errors: &mut ValidationErrors,
    nested_dispatchers: Option<&NestedDispatcherMap>,
) -> Result<(), FieldHandleErr> {
    let mut key_buf = Vec::new();
    let mut val_buf = Vec::new();
    validate_nested_object_with_bufs(
        plan,
        raw,
        errors,
        nested_dispatchers,
        &mut key_buf,
        &mut val_buf,
    )
}

fn validate_nested_object_with_bufs(
    plan: &TypePlan,
    raw: &[u8],
    errors: &mut ValidationErrors,
    nested_dispatchers: Option<&NestedDispatcherMap>,
    key_buf: &mut Vec<u8>,
    val_buf: &mut Vec<u8>,
) -> Result<(), FieldHandleErr> {
    struct NoopSink;
    impl RowSink for NoopSink {}
    let mut noop = NoopSink;
    let mut cur = JsonCursor::new(raw);
    cur.expect_byte(b'{')?;
    let words = plan.required_mask.len();
    let mut seen_stack = [0_u64; 4];
    let mut seen_heap = Vec::new();
    let seen: &mut [u64] = if words <= seen_stack.len() {
        &mut seen_stack[..words]
    } else {
        seen_heap.resize(words, 0);
        &mut seen_heap
    };
    let mut first = true;
    while let Some(key_span) = cur.next_object_key(first)? {
        first = false;
        let key = decode_string_span(key_span, key_buf)?;
        if let Some(idx) = dispatch_plan_key(plan, key, nested_dispatchers) {
            let field = &plan.fields[idx];
            let present = handle_field_value(
                &mut cur,
                &field.kind,
                &field.constraints,
                &field.name,
                plan.strict_json,
                true,
                None,
                &mut noop,
                errors,
                val_buf,
                nested_dispatchers,
            )?;
            if present {
                seen[idx / 64] |= 1_u64 << (idx % 64);
            }
        } else {
            cur.skip_value()?;
            if plan.strict_json {
                errors.add(key, "unknown", "unknown field");
            }
        }
    }
    for (word_idx, &req) in plan.required_mask.iter().enumerate() {
        let missing = req & !seen[word_idx];
        record_missing_bits(plan, errors, word_idx, missing);
    }
    Ok(())
}

fn count_json_array_text_len(bytes: &[u8]) -> Option<usize> {
    let mut cur = JsonCursor::new(bytes);
    if cur.peek_kind() != JsonKind::Array {
        return None;
    }
    cur.expect_byte(b'[').ok()?;
    let mut len = 0_usize;
    let mut first = true;
    while cur.next_array_item(first).ok()? {
        first = false;
        cur.skip_value().ok()?;
        len += 1;
    }
    cur.expect_eof().ok()?;
    Some(len)
}

pub(crate) fn check_list_bounds(
    errors: &mut ValidationErrors,
    path: &str,
    len: usize,
    constraints: &ValueConstraints,
) {
    if let Some(min) = constraints.list_min {
        if len < min {
            errors.add(
                path,
                "listMin",
                format!("must contain at least {min} items"),
            );
        }
    }
    if let Some(max) = constraints.list_max {
        if len > max {
            errors.add(path, "listMax", format!("must contain at most {max} items"));
        }
    }
}

fn check_numeric_bounds_i64(
    errors: &mut ValidationErrors,
    path: &str,
    val: i64,
    constraints: &ValueConstraints,
) {
    if let Some(min) = constraints.min_i64 {
        if val < min {
            errors.add(path, "min", format!("must be at least {min}"));
        }
    }
    if let Some(max) = constraints.max_i64 {
        if val > max {
            errors.add(path, "max", format!("must be at most {max}"));
        }
    }
    #[allow(clippy::cast_precision_loss)]
    let f = val as f64;
    if let Some(min) = constraints.min_f64 {
        if f < min {
            errors.add(path, "min", format!("must be at least {min}"));
        }
    }
    if let Some(max) = constraints.max_f64 {
        if f > max {
            errors.add(path, "max", format!("must be at most {max}"));
        }
    }
}

fn check_numeric_bounds_f64(
    errors: &mut ValidationErrors,
    path: &str,
    val: f64,
    constraints: &ValueConstraints,
) {
    if let Some(min) = constraints.min_i64 {
        #[allow(clippy::cast_precision_loss)]
        let lo = min as f64;
        if val < lo {
            errors.add(path, "min", format!("must be at least {min}"));
        }
    }
    if let Some(max) = constraints.max_i64 {
        #[allow(clippy::cast_precision_loss)]
        let hi = max as f64;
        if val > hi {
            errors.add(path, "max", format!("must be at most {max}"));
        }
    }
    if let Some(min) = constraints.min_f64 {
        if val < min {
            errors.add(path, "min", format!("must be at least {min}"));
        }
    }
    if let Some(max) = constraints.max_f64 {
        if val > max {
            errors.add(path, "max", format!("must be at most {max}"));
        }
    }
}

/// Skips an unknown JSON field without allocating a DOM, recording an
/// `"unknown"` error when `@strictJSON` or `UnknownFields::Refuse` applies.
///
/// # Safety
/// Called only by Cranelift-compiled kernels with valid pointers and byte
/// slices for input and key.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_handle_unknown(
    input_ptr: *const u8,
    input_len: usize,
    pos_inout: *mut usize,
    key_ptr: *const u8,
    key_len: usize,
    ctx_ptr: *mut DecodeContext<'_>,
) -> i32 {
    let ctx = &mut *ctx_ptr;
    let bytes = input_slice(input_ptr, input_len);
    let mut cur = JsonCursor::from_pos(bytes, *pos_inout);
    if let Err(err) = cur.skip_value() {
        ctx.scan_error = Some(err);
        return -1;
    }
    *pos_inout = cur.pos();
    if ctx.validate
        && !ctx.plan.allow_unknown_fields
        && (ctx.plan.strict_json || ctx.unknown_fields == UnknownFields::Refuse)
    {
        let key_bytes = input_slice(key_ptr, key_len);
        if let Ok(key_str) = std::str::from_utf8(key_bytes) {
            ctx.errors.add(key_str, "unknown", "unknown field");
        }
    }
    0
}

/// Records `"required"` errors for every set bit in `missing_bits`.
///
/// # Safety
/// Called only by Cranelift-compiled kernels with a valid `ctx_ptr`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_record_missing_word(
    ctx_ptr: *mut DecodeContext<'_>,
    word_idx: i32,
    missing_bits: u64,
) {
    let ctx = &mut *ctx_ptr;
    if !ctx.validate {
        return;
    }
    record_missing_bits(ctx.plan, ctx.errors, word_idx as usize, missing_bits);
}

fn record_missing_bits(
    plan: &TypePlan,
    errors: &mut ValidationErrors,
    word_idx: usize,
    mut bits: u64,
) {
    while bits != 0 {
        let tz = bits.trailing_zeros() as usize;
        let idx = word_idx * 64 + tz;
        if let Some(field) = plan.fields.get(idx) {
            if matches!(field.kind, FieldValueKind::RequiredNull)
                || errors.get(&field.name).is_none()
            {
                errors.push(&field.name, ValidationError::required());
            }
        }
        bits &= bits - 1;
    }
}

/// Completes the row: validates trailing EOF, aligns unseen sink columns, and
/// returns `0` when valid, `1` when validation errors were recorded, `-1` on
/// trailing JSON syntax error, or `-2` on sink error.
///
/// # Safety
/// Called only by Cranelift-compiled kernels with valid pointers and a
/// `seen_ptr` slice of length `word_count`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_finish_row(
    input_ptr: *const u8,
    input_len: usize,
    pos_inout: *mut usize,
    seen_ptr: *const u64,
    word_count: i32,
    ctx_ptr: *mut DecodeContext<'_>,
) -> i32 {
    let ctx = &mut *ctx_ptr;
    let bytes = input_slice(input_ptr, input_len);
    let mut cur = JsonCursor::from_pos(bytes, *pos_inout);
    if let Err(err) = cur.expect_eof() {
        ctx.scan_error = Some(err);
        return -1;
    }
    *pos_inout = cur.pos();
    let seen = slice::from_raw_parts(seen_ptr, word_count as usize);
    if let Err(err) = ctx.sink.finish_row_with_errors(seen, ctx.errors) {
        ctx.sink_error = Some(err);
        return -2;
    }
    i32::from(!ctx.errors.is_empty())
}

// ---- Filter C-ABI helpers ----

/// Returns `1` if column `col` is null in the current filter row, else `0`.
///
/// # Safety
/// Called only by Cranelift-compiled filter kernels with a valid `ctx_ptr`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_row_is_null(ctx_ptr: *const FilterContext<'_>, col: i32) -> i32 {
    let ctx = &*ctx_ptr;
    i32::from(ctx.row.is_null(col as usize))
}

/// Reads an `i64` column value into `*out_val`, returning `1` if non-null or `0` if null.
///
/// # Safety
/// Called only by Cranelift-compiled filter kernels with valid `ctx_ptr` and `out_val`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_row_get_i64(
    ctx_ptr: *const FilterContext<'_>,
    col: i32,
    out_val: *mut i64,
) -> i32 {
    let ctx = &*ctx_ptr;
    match ctx.row.get_i64(col as usize) {
        Some(v) => {
            *out_val = v;
            1
        }
        None => 0,
    }
}

/// Reads an `f64` column value into `*out_val`, returning `1` if non-null or `0` if null.
///
/// # Safety
/// Called only by Cranelift-compiled filter kernels with valid `ctx_ptr` and `out_val`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_row_get_f64(
    ctx_ptr: *const FilterContext<'_>,
    col: i32,
    out_val: *mut f64,
) -> i32 {
    let ctx = &*ctx_ptr;
    match ctx.row.get_f64(col as usize) {
        Some(v) => {
            *out_val = v;
            1
        }
        None => 0,
    }
}

/// Reads a boolean column value into `*out_val`, returning `1` if non-null or `0` if null.
///
/// # Safety
/// Called only by Cranelift-compiled filter kernels with valid `ctx_ptr` and `out_val`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_row_get_bool(
    ctx_ptr: *const FilterContext<'_>,
    col: i32,
    out_val: *mut i8,
) -> i32 {
    let ctx = &*ctx_ptr;
    match ctx.row.get_bool(col as usize) {
        Some(v) => {
            *out_val = i8::from(v);
            1
        }
        None => 0,
    }
}

/// Reads a 128-bit UUID column value into `(*out_hi, *out_lo)` (big-endian halves),
/// returning `1` if present or `0` if null / not a UUID.
///
/// # Safety
/// Called only by Cranelift-compiled filter kernels with valid `ctx_ptr`,
/// `out_hi`, and `out_lo`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_row_get_u128(
    ctx_ptr: *const FilterContext<'_>,
    col: i32,
    out_hi: *mut u64,
    out_lo: *mut u64,
) -> i32 {
    let ctx = &*ctx_ptr;
    match ctx.row.get_uuid(col as usize) {
        Some(v) => {
            *out_hi = (v >> 64) as u64;
            *out_lo = v as u64;
            1
        }
        None => 0,
    }
}

#[inline]
fn str_eq_ignore_case(a: &str, b: &str) -> bool {
    if a.is_ascii() && b.is_ascii() {
        a.eq_ignore_ascii_case(b)
    } else {
        a.to_lowercase() == b.to_lowercase()
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum IlikePiece {
    Any,
    One,
    Char(char),
}

/// Postgres-compatible `ILIKE` matcher (`%` any run, `_` any single char,
/// `\` escapes the next character, Unicode case-folded).
pub(crate) fn ilike_matches(text: &str, pattern: &str) -> bool {
    let text_chars: Vec<char> = text.chars().flat_map(char::to_lowercase).collect();
    let mut pieces: Vec<IlikePiece> = Vec::new();
    let mut chars = pattern.chars();
    while let Some(c) = chars.next() {
        match c {
            '%' => pieces.push(IlikePiece::Any),
            '_' => pieces.push(IlikePiece::One),
            '\\' => {
                if let Some(next) = chars.next() {
                    pieces.extend(next.to_lowercase().map(IlikePiece::Char));
                }
            }
            c => pieces.extend(c.to_lowercase().map(IlikePiece::Char)),
        }
    }
    let (mut t, mut p) = (0_usize, 0_usize);
    let mut star: Option<(usize, usize)> = None;
    while t < text_chars.len() {
        match pieces.get(p) {
            Some(IlikePiece::Any) => {
                star = Some((p, t));
                p += 1;
            }
            Some(IlikePiece::One) => {
                t += 1;
                p += 1;
            }
            Some(IlikePiece::Char(c)) if *c == text_chars[t] => {
                t += 1;
                p += 1;
            }
            _ => match star {
                Some((at, from)) => {
                    p = at + 1;
                    t = from + 1;
                    star = Some((at, from + 1));
                }
                None => return false,
            },
        }
    }
    pieces[p..].iter().all(|piece| *piece == IlikePiece::Any)
}

#[inline]
fn eval_str_op(val: &str, op: StrOp, rhs: &str) -> bool {
    match op {
        StrOp::Eq => val == rhs,
        StrOp::Ne => val != rhs,
        StrOp::ContainsIgnoreCase => val.to_lowercase().contains(&rhs.to_lowercase()),
        StrOp::EqIgnoreCase => str_eq_ignore_case(val, rhs),
        StrOp::NeIgnoreCase => !str_eq_ignore_case(val, rhs),
        StrOp::Gt => val > rhs,
        StrOp::Gte => val >= rhs,
        StrOp::Lt => val < rhs,
        StrOp::Lte => val <= rhs,
        StrOp::Ilike => ilike_matches(val, rhs),
    }
}

/// Evaluates string filter comparisons against an interned literal.
///
/// # Safety
/// Called only by Cranelift-compiled filter kernels with a valid `ctx_ptr` and
/// an in-bounds `literal_idx`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_row_cmp_str(
    ctx_ptr: *const FilterContext<'_>,
    col: i32,
    op_tag: i32,
    literal_idx: i32,
) -> i32 {
    let ctx = &*ctx_ptr;
    let Some(op) = StrOp::from_tag(op_tag) else {
        return 0;
    };
    let needle = &ctx.plan.string_literals[literal_idx as usize];
    match ctx.row.get_str(col as usize) {
        None => i32::from(op.keeps_null()),
        Some(val) => i32::from(eval_str_op(val, op, needle)),
    }
}

/// Evaluates string set membership (`in` / `notIn`) against a contiguous slice
/// of interned literals `[start_idx .. start_idx + len)`.
///
/// # Safety
/// Called only by Cranelift-compiled filter kernels with valid `ctx_ptr` and
/// in-bounds `start_idx..start_idx + len`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_row_in_str(
    ctx_ptr: *const FilterContext<'_>,
    col: i32,
    start_idx: i32,
    len: i32,
    negate: i32,
    ignore_case: i32,
) -> i32 {
    let ctx = &*ctx_ptr;
    let neg = negate != 0;
    let icase = ignore_case != 0;
    let Some(val) = ctx.row.get_str(col as usize) else {
        return i32::from(neg);
    };
    let start = start_idx as usize;
    let end = start + (len as usize);
    let found = ctx.plan.string_literals[start..end].iter().any(|cand| {
        if icase {
            str_eq_ignore_case(val, cand)
        } else {
            val == cand
        }
    });
    i32::from(found != neg)
}

/// Evaluates column-to-column string comparisons (`Ne` / `NeIgnoreCase` use
/// `IS DISTINCT FROM` null semantics).
///
/// # Safety
/// Called only by Cranelift-compiled filter kernels with a valid `ctx_ptr`.
#[no_mangle]
pub unsafe extern "C" fn ss_rt_row_cmp_col_str(
    ctx_ptr: *const FilterContext<'_>,
    lhs_col: i32,
    op_tag: i32,
    rhs_col: i32,
) -> i32 {
    let ctx = &*ctx_ptr;
    let Some(op) = StrOp::from_tag(op_tag) else {
        return 0;
    };
    let lhs = ctx.row.get_str(lhs_col as usize);
    let rhs = ctx.row.get_str(rhs_col as usize);
    match (lhs, rhs) {
        (Some(a), Some(b)) => i32::from(eval_str_op(a, op, b)),
        (None, None) => 0,
        (Some(_), None) | (None, Some(_)) => i32::from(op.keeps_null()),
    }
}
