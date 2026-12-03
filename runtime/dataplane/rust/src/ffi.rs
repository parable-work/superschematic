//! Panic-safe C-ABI (`extern "C"`) bindings for `superschematic-dataplane-jit`.
//!
//! Exposed when built with the `ffi` feature (enabled by default for standalone
//! `staticlib` / `cdylib` builds; disabled when embedded inside another Rust
//! static archive via `default-features = false`). Matching C99 declarations
//! live in `runtime/dataplane/rust/include/superschematic_dataplane.h`.

#[cfg(feature = "arrow")]
use std::ffi::c_void;
use std::ffi::{c_char, CString};
use std::panic::{catch_unwind, AssertUnwindSafe};
use std::ptr;
use std::slice;
use std::sync::Arc;

#[cfg(feature = "arrow")]
use arrow_array::ffi::{FFI_ArrowArray, FFI_ArrowSchema};
use serde_json::{json, Map, Value};
use superschematic_schema_runtime::{UnknownFields, ValidationErrors};

#[cfg(feature = "arrow")]
use crate::arrow_sink::{
    record_batch_to_arrow_c, ChildTableSpec, CompiledExplodedPipeline, ExplodedBatchSet,
};
use crate::engine::{CompiledFilter, CompiledType, DataplaneEngine};
use crate::filter::FilterExpr;
#[cfg(feature = "arrow")]
use crate::plan::TypePlan;
#[cfg(feature = "arrow")]
use crate::schema::SchemaDocument;

/// Opaque handle to a content-addressed [`DataplaneEngine`].
pub struct SsDpEngine {
    inner: DataplaneEngine,
}

/// Opaque handle to a compiled [`CompiledType`] machine-code kernel.
pub struct SsDpCompiledType {
    inner: Arc<CompiledType>,
}

/// Opaque handle to a compiled [`CompiledFilter`] predicate kernel.
pub struct SsDpCompiledFilter {
    #[cfg_attr(not(feature = "arrow"), allow(dead_code))]
    inner: Arc<CompiledFilter>,
}

/// Opaque handle to a compiled single-pass parent + child-table Arrow pipeline.
#[cfg(feature = "arrow")]
pub struct SsDpExplodedPipeline {
    inner: CompiledExplodedPipeline,
}

/// Opaque handle holding the Arrow [`RecordBatch`]es and validation errors
/// produced by [`ss_dp_exploded_decode_jsonl`].
#[cfg(feature = "arrow")]
pub struct SsDpExplodedBatchSet {
    batches: ExplodedBatchSet,
    row_errors: Vec<(usize, ValidationErrors)>,
}

fn write_cstring_out(out: *mut *mut c_char, text: &str) {
    if out.is_null() {
        return;
    }
    let sanitized = if text.contains('\0') {
        text.replace('\0', " ")
    } else {
        text.to_owned()
    };
    let ptr = CString::new(sanitized)
        .map(CString::into_raw)
        .unwrap_or(ptr::null_mut());
    unsafe {
        *out = ptr;
    }
}

fn clear_out(out: *mut *mut c_char) {
    if !out.is_null() {
        unsafe {
            *out = ptr::null_mut();
        }
    }
}

unsafe fn bytes_from_raw<'a>(ptr: *const u8, len: usize) -> Result<&'a [u8], &'static str> {
    if len == 0 {
        return Ok(&[]);
    }
    if ptr.is_null() {
        return Err("null buffer pointer with non-zero length");
    }
    Ok(slice::from_raw_parts(ptr, len))
}

unsafe fn str_from_raw<'a>(ptr: *const u8, len: usize) -> Result<&'a str, String> {
    let bytes = bytes_from_raw(ptr, len).map_err(str::to_owned)?;
    std::str::from_utf8(bytes).map_err(|e| format!("invalid UTF-8: {e}"))
}

fn errors_to_json_value(errors: &ValidationErrors) -> Value {
    let flat = errors.flatten();
    let mut map = Map::with_capacity(flat.len());
    for (field, list) in flat {
        let items: Vec<Value> = list
            .into_iter()
            .map(|err| {
                json!({
                    "validator": err.validator,
                    "message": err.message,
                })
            })
            .collect();
        map.insert(field, Value::Array(items));
    }
    Value::Object(map)
}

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

/// Allocates a new [`SsDpEngine`] using the host native Cranelift ISA.
///
/// # Safety
/// The returned pointer must eventually be released with [`ss_dp_engine_free`].
#[no_mangle]
pub unsafe extern "C" fn ss_dp_engine_new() -> *mut SsDpEngine {
    catch_unwind(|| {
        Box::into_raw(Box::new(SsDpEngine {
            inner: DataplaneEngine::new(),
        }))
    })
    .unwrap_or(ptr::null_mut())
}

/// Releases an [`SsDpEngine`] previously allocated by [`ss_dp_engine_new`].
/// Passing `NULL` is a no-op.
///
/// # Safety
/// `engine` must be either `NULL` or a live pointer returned by
/// [`ss_dp_engine_new`] that has not already been freed.
#[no_mangle]
pub unsafe extern "C" fn ss_dp_engine_free(engine: *mut SsDpEngine) {
    if engine.is_null() {
        return;
    }
    let _ = catch_unwind(AssertUnwindSafe(|| {
        drop(Box::from_raw(engine));
    }));
}

/// Compiles a type from superschematic Schema IR JSON into native machine code.
///
/// Returns a non-null handle on success, or `NULL` on error (with an error
/// message written to `*err_out` if non-null; free it via [`ss_dp_string_free`]).
///
/// # Safety
/// `engine` must be a valid handle; `schema_ptr`/`type_name_ptr` must be valid
/// for their respective byte lengths; `err_out` must be `NULL` or writable.
#[no_mangle]
pub unsafe extern "C" fn ss_dp_compile_ir_json(
    engine: *const SsDpEngine,
    schema_ptr: *const u8,
    schema_len: usize,
    type_name_ptr: *const u8,
    type_name_len: usize,
    err_out: *mut *mut c_char,
) -> *mut SsDpCompiledType {
    clear_out(err_out);
    let result = catch_unwind(AssertUnwindSafe(
        || -> Result<*mut SsDpCompiledType, String> {
            if engine.is_null() {
                return Err("engine pointer is null".to_owned());
            }
            let schema_json = str_from_raw(schema_ptr, schema_len)?;
            let type_name = str_from_raw(type_name_ptr, type_name_len)?;
            let compiled = (*engine)
                .inner
                .compile_ir_json(schema_json, type_name)
                .map_err(|e| e.to_string())?;
            Ok(Box::into_raw(Box::new(SsDpCompiledType {
                inner: compiled,
            })))
        },
    ));
    match result {
        Ok(Ok(handle)) => handle,
        Ok(Err(msg)) => {
            write_cstring_out(err_out, &msg);
            ptr::null_mut()
        }
        Err(_) => {
            write_cstring_out(err_out, "internal panic during compile_ir_json");
            ptr::null_mut()
        }
    }
}

/// Compiles a `sqlgen` Arrow projection JSON document into native machine code.
/// Pass `prefix_ptr = NULL` / `prefix_len = 0` for the default metadata prefix.
///
/// # Safety
/// `engine` must be a valid handle; non-null buffer pointers must be valid for
/// their lengths; `err_out` must be `NULL` or writable.
#[no_mangle]
pub unsafe extern "C" fn ss_dp_compile_arrow_json(
    engine: *const SsDpEngine,
    arrow_ptr: *const u8,
    arrow_len: usize,
    prefix_ptr: *const u8,
    prefix_len: usize,
    err_out: *mut *mut c_char,
) -> *mut SsDpCompiledType {
    clear_out(err_out);
    let result = catch_unwind(AssertUnwindSafe(
        || -> Result<*mut SsDpCompiledType, String> {
            if engine.is_null() {
                return Err("engine pointer is null".to_owned());
            }
            let arrow_json = str_from_raw(arrow_ptr, arrow_len)?;
            let prefix = if prefix_ptr.is_null() || prefix_len == 0 {
                None
            } else {
                Some(str_from_raw(prefix_ptr, prefix_len)?)
            };
            let compiled = (*engine)
                .inner
                .compile_arrow_projection_json(arrow_json, prefix)
                .map_err(|e| e.to_string())?;
            Ok(Box::into_raw(Box::new(SsDpCompiledType {
                inner: compiled,
            })))
        },
    ));
    match result {
        Ok(Ok(handle)) => handle,
        Ok(Err(msg)) => {
            write_cstring_out(err_out, &msg);
            ptr::null_mut()
        }
        Err(_) => {
            write_cstring_out(err_out, "internal panic during compile_arrow_json");
            ptr::null_mut()
        }
    }
}

/// Releases a compiled type handle. Passing `NULL` is a no-op.
///
/// # Safety
/// `ty` must be either `NULL` or a live handle returned by
/// `ss_dp_compile_*` that has not already been freed.
#[no_mangle]
pub unsafe extern "C" fn ss_dp_type_free(ty: *mut SsDpCompiledType) {
    if ty.is_null() {
        return;
    }
    let _ = catch_unwind(AssertUnwindSafe(|| {
        drop(Box::from_raw(ty));
    }));
}

/// Invokes the Cranelift-compiled SWAR field-key dispatcher directly.
/// Returns the dense field index (`>= 0`) or `-1` if unknown or invalid.
///
/// # Safety
/// `ty` must be valid; `key_ptr` must be valid for `key_len` bytes when non-zero.
#[no_mangle]
pub unsafe extern "C" fn ss_dp_type_dispatch_field(
    ty: *const SsDpCompiledType,
    key_ptr: *const u8,
    key_len: usize,
) -> i32 {
    catch_unwind(AssertUnwindSafe(|| {
        if ty.is_null() {
            return -1;
        }
        let Ok(key) = bytes_from_raw(key_ptr, key_len) else {
            return -1;
        };
        match (*ty).inner.dispatch_field(key) {
            Some(idx) => i32::try_from(idx).unwrap_or(-1),
            None => -1,
        }
    }))
    .unwrap_or(-1)
}

/// Returns the number of top-level fields compiled into `ty`, or `-1` on null.
///
/// # Safety
/// `ty` must be `NULL` or a valid compiled type handle.
#[no_mangle]
pub unsafe extern "C" fn ss_dp_type_field_count(ty: *const SsDpCompiledType) -> i32 {
    if ty.is_null() {
        return -1;
    }
    i32::try_from((*ty).inner.plan().fields.len()).unwrap_or(-1)
}

/// Returns the number of nested object Cranelift SWAR dispatchers compiled into
/// `ty`, or `-1` on null.
///
/// # Safety
/// `ty` must be `NULL` or a valid compiled type handle.
#[no_mangle]
pub unsafe extern "C" fn ss_dp_type_nested_dispatch_count(ty: *const SsDpCompiledType) -> i32 {
    if ty.is_null() {
        return -1;
    }
    i32::try_from((*ty).inner.nested_dispatch_count()).unwrap_or(-1)
}

/// Validates a single JSON object payload zero-DOM through the Cranelift kernel.
///
/// Return values:
/// - `0`: valid (`*errors_json_out` is `NULL`)
/// - `1`: schema validation failed (`*errors_json_out` holds JSON error map; free with [`ss_dp_string_free`])
/// - `-1`: JSON syntax error or invalid arguments (`*err_out` holds message; free with [`ss_dp_string_free`])
///
/// # Safety
/// `ty` must be valid; `json_ptr` must be valid for `json_len` bytes when
/// non-zero; output pointers must be `NULL` or writable.
#[no_mangle]
pub unsafe extern "C" fn ss_dp_type_validate_json(
    ty: *const SsDpCompiledType,
    json_ptr: *const u8,
    json_len: usize,
    refuse_unknown: i32,
    errors_json_out: *mut *mut c_char,
    err_out: *mut *mut c_char,
) -> i32 {
    clear_out(errors_json_out);
    clear_out(err_out);
    let result = catch_unwind(AssertUnwindSafe(|| -> Result<ValidationErrors, String> {
        if ty.is_null() {
            return Err("compiled type pointer is null".to_owned());
        }
        let bytes = bytes_from_raw(json_ptr, json_len).map_err(str::to_owned)?;
        let unknown = if refuse_unknown != 0 {
            UnknownFields::Refuse
        } else {
            UnknownFields::Allow
        };
        (*ty)
            .inner
            .validate_json_bytes(bytes, unknown)
            .map_err(|e| e.to_string())
    }));
    match result {
        Ok(Ok(errors)) => {
            if errors.is_empty() {
                0
            } else {
                let serialized = errors_to_json_value(&errors).to_string();
                write_cstring_out(errors_json_out, &serialized);
                1
            }
        }
        Ok(Err(msg)) => {
            write_cstring_out(err_out, &msg);
            -1
        }
        Err(_) => {
            write_cstring_out(err_out, "internal panic during validate_json");
            -1
        }
    }
}

/// Streams a newline-delimited JSON (JSONL) buffer through the Cranelift kernel
/// in a single FFI crossing.
///
/// Return values:
/// - `0`: every line parsed cleanly; `*summary_json_out` holds
///   `{"totalRows":N,"validRows":V,"invalidRows":I,"errors":[{"row":i,"errors":{...}}]}`.
/// - `-1`: JSON syntax error or invalid arguments (`*err_out` holds message).
///
/// # Safety
/// `ty` must be valid; `jsonl_ptr` must be valid for `jsonl_len` bytes when
/// non-zero; output pointers must be `NULL` or writable.
#[no_mangle]
pub unsafe extern "C" fn ss_dp_type_validate_jsonl_batch(
    ty: *const SsDpCompiledType,
    jsonl_ptr: *const u8,
    jsonl_len: usize,
    refuse_unknown: i32,
    summary_json_out: *mut *mut c_char,
    err_out: *mut *mut c_char,
) -> i32 {
    clear_out(summary_json_out);
    clear_out(err_out);
    let result = catch_unwind(AssertUnwindSafe(|| -> Result<String, String> {
        if ty.is_null() {
            return Err("compiled type pointer is null".to_owned());
        }
        let bytes = bytes_from_raw(jsonl_ptr, jsonl_len).map_err(str::to_owned)?;
        let unknown = if refuse_unknown != 0 {
            UnknownFields::Refuse
        } else {
            UnknownFields::Allow
        };
        let compiled = &(*ty).inner;
        let mut total_rows = 0_usize;
        let mut valid_rows = 0_usize;
        let mut invalid_rows = 0_usize;
        let mut error_entries = Vec::new();
        for line in bytes.split(|&b| b == b'\n') {
            let trimmed = trim_ascii_ws(line);
            if trimmed.is_empty() {
                continue;
            }
            let errs = compiled
                .validate_json_bytes(trimmed, unknown)
                .map_err(|e| format!("row {total_rows}: {e}"))?;
            if errs.is_empty() {
                valid_rows += 1;
            } else {
                invalid_rows += 1;
                error_entries.push(json!({
                    "row": total_rows,
                    "errors": errors_to_json_value(&errs),
                }));
            }
            total_rows += 1;
        }
        Ok(json!({
            "totalRows": total_rows,
            "validRows": valid_rows,
            "invalidRows": invalid_rows,
            "errors": error_entries,
        })
        .to_string())
    }));
    match result {
        Ok(Ok(summary)) => {
            write_cstring_out(summary_json_out, &summary);
            0
        }
        Ok(Err(msg)) => {
            write_cstring_out(err_out, &msg);
            -1
        }
        Err(_) => {
            write_cstring_out(err_out, "internal panic during validate_jsonl_batch");
            -1
        }
    }
}

/// Frees a NUL-terminated UTF-8 string returned by any `ss_dp_*` function.
/// Passing `NULL` is a no-op.
///
/// # Safety
/// `ptr` must be either `NULL` or a string pointer previously written to an
/// output parameter by this library and not yet freed.
#[no_mangle]
pub unsafe extern "C" fn ss_dp_string_free(ptr: *mut c_char) {
    if ptr.is_null() {
        return;
    }
    let _ = catch_unwind(AssertUnwindSafe(|| {
        drop(CString::from_raw(ptr));
    }));
}

// ---- Compiled Filter FFI ----

/// Compiles a JSON-encoded [`FilterExpr`] bound to `ty`'s schema into native
/// Cranelift machine code.
///
/// # Safety
/// `engine` and `ty` must be valid handles; `filter_ptr` must be valid for
/// `filter_len` bytes; `err_out` must be `NULL` or writable.
#[no_mangle]
pub unsafe extern "C" fn ss_dp_compile_filter_json(
    engine: *const SsDpEngine,
    ty: *const SsDpCompiledType,
    filter_ptr: *const u8,
    filter_len: usize,
    err_out: *mut *mut c_char,
) -> *mut SsDpCompiledFilter {
    clear_out(err_out);
    let result = catch_unwind(AssertUnwindSafe(
        || -> Result<*mut SsDpCompiledFilter, String> {
            if engine.is_null() {
                return Err("engine pointer is null".to_owned());
            }
            if ty.is_null() {
                return Err("compiled type pointer is null".to_owned());
            }
            let filter_json = str_from_raw(filter_ptr, filter_len)?;
            let expr: FilterExpr =
                serde_json::from_str(filter_json).map_err(|e| format!("parse filter JSON: {e}"))?;
            let compiled = (*engine)
                .inner
                .compile_filter((*ty).inner.plan(), &expr)
                .map_err(|e| e.to_string())?;
            Ok(Box::into_raw(Box::new(SsDpCompiledFilter {
                inner: compiled,
            })))
        },
    ));
    match result {
        Ok(Ok(handle)) => handle,
        Ok(Err(msg)) => {
            write_cstring_out(err_out, &msg);
            ptr::null_mut()
        }
        Err(_) => {
            write_cstring_out(err_out, "internal panic during compile_filter_json");
            ptr::null_mut()
        }
    }
}

/// Releases a compiled filter handle. Passing `NULL` is a no-op.
///
/// # Safety
/// `filter` must be `NULL` or a live pointer returned by
/// [`ss_dp_compile_filter_json`].
#[no_mangle]
pub unsafe extern "C" fn ss_dp_filter_free(filter: *mut SsDpCompiledFilter) {
    if filter.is_null() {
        return;
    }
    let _ = catch_unwind(AssertUnwindSafe(|| {
        drop(Box::from_raw(filter));
    }));
}

// ---- Apache Arrow C Data Interface & Child-Table Explosion FFI ----

#[cfg(feature = "arrow")]
unsafe fn export_batch_into_c_ptrs(
    batch: &arrow_array::RecordBatch,
    out_array: *mut c_void,
    out_schema: *mut c_void,
) -> Result<(), String> {
    if out_array.is_null() || out_schema.is_null() {
        return Err("out_arrow_array and out_arrow_schema must be non-null".to_owned());
    }
    let (ffi_array, ffi_schema) = record_batch_to_arrow_c(batch).map_err(|e| e.to_string())?;
    ptr::write(out_array.cast::<FFI_ArrowArray>(), ffi_array);
    ptr::write(out_schema.cast::<FFI_ArrowSchema>(), ffi_schema);
    Ok(())
}

#[cfg(feature = "arrow")]
fn row_errors_to_json(row_errors: &[(usize, ValidationErrors)]) -> Value {
    Value::Array(
        row_errors
            .iter()
            .map(|(row, errs)| {
                json!({
                    "row": row,
                    "errors": errors_to_json_value(errs),
                })
            })
            .collect(),
    )
}

/// Streams JSONL bytes directly through the Cranelift kernel into an Apache
/// Arrow `RecordBatch` and transfers ownership zero-copy via the Apache Arrow
/// C Data Interface (`ArrowArray` + `ArrowSchema`).
///
/// When `validate != 0`, per-row validation errors are serialized as a JSON
/// array into `*errors_json_out` (or `NULL` if all rows were valid).
///
/// Returns `0` on success or `-1` on error (`*err_out` populated).
///
/// # Safety
/// `ty`, `out_arrow_array`, and `out_arrow_schema` must be valid pointers
/// (`out_arrow_array` pointing to a writable `ArrowArray` struct and
/// `out_arrow_schema` pointing to a writable `ArrowSchema` struct).
#[cfg(feature = "arrow")]
#[no_mangle]
pub unsafe extern "C" fn ss_dp_type_decode_jsonl_to_arrow_c(
    ty: *const SsDpCompiledType,
    jsonl_ptr: *const u8,
    jsonl_len: usize,
    refuse_unknown: i32,
    validate: i32,
    out_arrow_array: *mut c_void,
    out_arrow_schema: *mut c_void,
    errors_json_out: *mut *mut c_char,
    err_out: *mut *mut c_char,
) -> i32 {
    clear_out(errors_json_out);
    clear_out(err_out);
    let result = catch_unwind(AssertUnwindSafe(|| -> Result<Option<String>, String> {
        if ty.is_null() {
            return Err("compiled type pointer is null".to_owned());
        }
        let bytes = bytes_from_raw(jsonl_ptr, jsonl_len).map_err(str::to_owned)?;
        let unknown = if refuse_unknown != 0 {
            UnknownFields::Refuse
        } else {
            UnknownFields::Allow
        };
        if validate != 0 {
            let (batch, errs) = (*ty)
                .inner
                .decode_jsonl_to_arrow_validated(bytes, unknown)
                .map_err(|e| e.to_string())?;
            export_batch_into_c_ptrs(&batch, out_arrow_array, out_arrow_schema)?;
            if errs.is_empty() {
                Ok(None)
            } else {
                Ok(Some(row_errors_to_json(&errs).to_string()))
            }
        } else {
            let batch = (*ty)
                .inner
                .decode_jsonl_to_arrow(bytes)
                .map_err(|e| e.to_string())?;
            export_batch_into_c_ptrs(&batch, out_arrow_array, out_arrow_schema)?;
            Ok(None)
        }
    }));
    match result {
        Ok(Ok(maybe_errs)) => {
            if let Some(errs_json) = maybe_errs {
                write_cstring_out(errors_json_out, &errs_json);
            }
            0
        }
        Ok(Err(msg)) => {
            write_cstring_out(err_out, &msg);
            -1
        }
        Err(_) => {
            write_cstring_out(err_out, "internal panic during decode_jsonl_to_arrow_c");
            -1
        }
    }
}

/// Decodes JSONL into Arrow, evaluates `filter` via its native Cranelift
/// predicate, compacts matching rows, and exports the compacted batch zero-copy
/// via the Apache Arrow C Data Interface.
///
/// # Safety
/// `ty`, `filter`, `out_arrow_array`, and `out_arrow_schema` must be valid
/// pointers; `matched_rows_out` and `total_rows_out` may be `NULL` or writable.
#[cfg(feature = "arrow")]
#[no_mangle]
pub unsafe extern "C" fn ss_dp_type_decode_and_filter_jsonl_to_arrow_c(
    ty: *const SsDpCompiledType,
    filter: *const SsDpCompiledFilter,
    jsonl_ptr: *const u8,
    jsonl_len: usize,
    out_arrow_array: *mut c_void,
    out_arrow_schema: *mut c_void,
    matched_rows_out: *mut usize,
    total_rows_out: *mut usize,
    err_out: *mut *mut c_char,
) -> i32 {
    clear_out(err_out);
    let result = catch_unwind(AssertUnwindSafe(|| -> Result<(usize, usize), String> {
        if ty.is_null() {
            return Err("compiled type pointer is null".to_owned());
        }
        if filter.is_null() {
            return Err("compiled filter pointer is null".to_owned());
        }
        let bytes = bytes_from_raw(jsonl_ptr, jsonl_len).map_err(str::to_owned)?;
        let batch = (*ty)
            .inner
            .decode_jsonl_to_arrow(bytes)
            .map_err(|e| e.to_string())?;
        let total = batch.num_rows();
        let filtered = (*filter)
            .inner
            .compact_record_batch(&batch)
            .map_err(|e| e.to_string())?;
        let matched = filtered.num_rows();
        export_batch_into_c_ptrs(&filtered, out_arrow_array, out_arrow_schema)?;
        Ok((matched, total))
    }));
    match result {
        Ok(Ok((matched, total))) => {
            if !matched_rows_out.is_null() {
                *matched_rows_out = matched;
            }
            if !total_rows_out.is_null() {
                *total_rows_out = total;
            }
            0
        }
        Ok(Err(msg)) => {
            write_cstring_out(err_out, &msg);
            -1
        }
        Err(_) => {
            write_cstring_out(
                err_out,
                "internal panic during decode_and_filter_jsonl_to_arrow_c",
            );
            -1
        }
    }
}

/// Evaluates `filter` against JSONL rows decoded by `ty` and writes a JSON
/// boolean array (`[true,false,...]`) into `*mask_json_out`.
///
/// # Safety
/// `ty` and `filter` must be valid handles; `mask_json_out` and `err_out` must
/// be `NULL` or writable.
#[cfg(feature = "arrow")]
#[no_mangle]
pub unsafe extern "C" fn ss_dp_filter_eval_jsonl(
    ty: *const SsDpCompiledType,
    filter: *const SsDpCompiledFilter,
    jsonl_ptr: *const u8,
    jsonl_len: usize,
    mask_json_out: *mut *mut c_char,
    err_out: *mut *mut c_char,
) -> i32 {
    clear_out(mask_json_out);
    clear_out(err_out);
    let result = catch_unwind(AssertUnwindSafe(|| -> Result<String, String> {
        if ty.is_null() {
            return Err("compiled type pointer is null".to_owned());
        }
        if filter.is_null() {
            return Err("compiled filter pointer is null".to_owned());
        }
        let bytes = bytes_from_raw(jsonl_ptr, jsonl_len).map_err(str::to_owned)?;
        let batch = (*ty)
            .inner
            .decode_jsonl_to_arrow(bytes)
            .map_err(|e| e.to_string())?;
        let mask = (*filter).inner.filter_record_batch(&batch);
        let bools: Vec<bool> = (0..mask.len()).map(|i| mask.value(i)).collect();
        serde_json::to_string(&bools).map_err(|e| e.to_string())
    }));
    match result {
        Ok(Ok(mask_json)) => {
            write_cstring_out(mask_json_out, &mask_json);
            0
        }
        Ok(Err(msg)) => {
            write_cstring_out(err_out, &msg);
            -1
        }
        Err(_) => {
            write_cstring_out(err_out, "internal panic during filter_eval_jsonl");
            -1
        }
    }
}

/// Compiles a single-pass exploded parent + child-table Arrow pipeline from
/// superschematic Schema IR JSON and a JSON array of [`ChildTableSpec`] objects.
///
/// # Safety
/// `engine` must be valid; buffer pointers must be valid for their lengths;
/// `err_out` must be `NULL` or writable.
#[cfg(feature = "arrow")]
#[no_mangle]
pub unsafe extern "C" fn ss_dp_compile_exploded_pipeline_ir(
    engine: *const SsDpEngine,
    schema_ptr: *const u8,
    schema_len: usize,
    type_name_ptr: *const u8,
    type_name_len: usize,
    specs_ptr: *const u8,
    specs_len: usize,
    err_out: *mut *mut c_char,
) -> *mut SsDpExplodedPipeline {
    clear_out(err_out);
    let result = catch_unwind(AssertUnwindSafe(
        || -> Result<*mut SsDpExplodedPipeline, String> {
            if engine.is_null() {
                return Err("engine pointer is null".to_owned());
            }
            let schema_json = str_from_raw(schema_ptr, schema_len)?;
            let type_name = str_from_raw(type_name_ptr, type_name_len)?;
            let specs_json = str_from_raw(specs_ptr, specs_len)?;
            let doc: SchemaDocument = serde_json::from_str(schema_json)
                .map_err(|e| format!("parse schema IR JSON: {e}"))?;
            let plan = TypePlan::from_ir_schema(&doc, type_name).map_err(|e| e.to_string())?;
            let specs: Vec<ChildTableSpec> = serde_json::from_str(specs_json)
                .map_err(|e| format!("parse child table specs JSON: {e}"))?;
            let pipeline = (*engine)
                .inner
                .compile_exploded_pipeline(plan, &specs)
                .map_err(|e| e.to_string())?;
            Ok(Box::into_raw(Box::new(SsDpExplodedPipeline {
                inner: pipeline,
            })))
        },
    ));
    match result {
        Ok(Ok(handle)) => handle,
        Ok(Err(msg)) => {
            write_cstring_out(err_out, &msg);
            ptr::null_mut()
        }
        Err(_) => {
            write_cstring_out(
                err_out,
                "internal panic during compile_exploded_pipeline_ir",
            );
            ptr::null_mut()
        }
    }
}

/// Releases an exploded pipeline handle. Passing `NULL` is a no-op.
///
/// # Safety
/// `pipe` must be `NULL` or a live handle returned by
/// [`ss_dp_compile_exploded_pipeline_ir`].
#[cfg(feature = "arrow")]
#[no_mangle]
pub unsafe extern "C" fn ss_dp_exploded_pipeline_free(pipe: *mut SsDpExplodedPipeline) {
    if pipe.is_null() {
        return;
    }
    let _ = catch_unwind(AssertUnwindSafe(|| {
        drop(Box::from_raw(pipe));
    }));
}

/// Streams JSONL through `pipe` in one zero-DOM pass, returning an opaque
/// [`SsDpExplodedBatchSet`] handle holding the parent and all child Arrow
/// `RecordBatch`es (export each zero-copy via
/// [`ss_dp_batch_set_export_parent_arrow_c`] and
/// [`ss_dp_batch_set_export_child_arrow_c`]).
///
/// # Safety
/// `pipe` must be valid; `jsonl_ptr` must be valid for `jsonl_len` bytes;
/// `err_out` must be `NULL` or writable.
#[cfg(feature = "arrow")]
#[no_mangle]
pub unsafe extern "C" fn ss_dp_exploded_decode_jsonl(
    pipe: *const SsDpExplodedPipeline,
    jsonl_ptr: *const u8,
    jsonl_len: usize,
    refuse_unknown: i32,
    validate: i32,
    err_out: *mut *mut c_char,
) -> *mut SsDpExplodedBatchSet {
    clear_out(err_out);
    let result = catch_unwind(AssertUnwindSafe(
        || -> Result<*mut SsDpExplodedBatchSet, String> {
            if pipe.is_null() {
                return Err("exploded pipeline pointer is null".to_owned());
            }
            let bytes = bytes_from_raw(jsonl_ptr, jsonl_len).map_err(str::to_owned)?;
            let (batches, row_errors) = if validate != 0 {
                let unknown = if refuse_unknown != 0 {
                    UnknownFields::Refuse
                } else {
                    UnknownFields::Allow
                };
                (*pipe)
                    .inner
                    .decode_jsonl_validated(bytes, unknown)
                    .map_err(|e| e.to_string())?
            } else {
                let batches = (*pipe)
                    .inner
                    .decode_jsonl(bytes)
                    .map_err(|e| e.to_string())?;
                (batches, Vec::new())
            };
            Ok(Box::into_raw(Box::new(SsDpExplodedBatchSet {
                batches,
                row_errors,
            })))
        },
    ));
    match result {
        Ok(Ok(handle)) => handle,
        Ok(Err(msg)) => {
            write_cstring_out(err_out, &msg);
            ptr::null_mut()
        }
        Err(_) => {
            write_cstring_out(err_out, "internal panic during exploded_decode_jsonl");
            ptr::null_mut()
        }
    }
}

/// Writes JSON metadata describing `set` into `*info_json_out`:
/// `{"parentRows":N,"children":{"table":rows,...},"errors":[{"row":i,"errors":{...}}]}`.
///
/// # Safety
/// `set` must be a valid handle; `info_json_out` and `err_out` must be `NULL`
/// or writable.
#[cfg(feature = "arrow")]
#[no_mangle]
pub unsafe extern "C" fn ss_dp_batch_set_info_json(
    set: *const SsDpExplodedBatchSet,
    info_json_out: *mut *mut c_char,
    err_out: *mut *mut c_char,
) -> i32 {
    clear_out(info_json_out);
    clear_out(err_out);
    let result = catch_unwind(AssertUnwindSafe(|| -> Result<String, String> {
        if set.is_null() {
            return Err("batch set pointer is null".to_owned());
        }
        let s = &*set;
        let mut children_map = Map::new();
        for (name, batch) in &s.batches.children {
            children_map.insert(name.clone(), Value::from(batch.num_rows()));
        }
        Ok(json!({
            "parentRows": s.batches.parent.num_rows(),
            "children": Value::Object(children_map),
            "errors": row_errors_to_json(&s.row_errors),
        })
        .to_string())
    }));
    match result {
        Ok(Ok(info)) => {
            write_cstring_out(info_json_out, &info);
            0
        }
        Ok(Err(msg)) => {
            write_cstring_out(err_out, &msg);
            -1
        }
        Err(_) => {
            write_cstring_out(err_out, "internal panic during batch_set_info_json");
            -1
        }
    }
}

/// Exports the parent Arrow `RecordBatch` from `set` zero-copy into the Apache
/// Arrow C Data Interface structs.
///
/// # Safety
/// `set`, `out_arrow_array`, and `out_arrow_schema` must be valid pointers.
#[cfg(feature = "arrow")]
#[no_mangle]
pub unsafe extern "C" fn ss_dp_batch_set_export_parent_arrow_c(
    set: *const SsDpExplodedBatchSet,
    out_arrow_array: *mut c_void,
    out_arrow_schema: *mut c_void,
    err_out: *mut *mut c_char,
) -> i32 {
    clear_out(err_out);
    let result = catch_unwind(AssertUnwindSafe(|| -> Result<(), String> {
        if set.is_null() {
            return Err("batch set pointer is null".to_owned());
        }
        export_batch_into_c_ptrs(&(*set).batches.parent, out_arrow_array, out_arrow_schema)
    }));
    match result {
        Ok(Ok(())) => 0,
        Ok(Err(msg)) => {
            write_cstring_out(err_out, &msg);
            -1
        }
        Err(_) => {
            write_cstring_out(
                err_out,
                "internal panic during batch_set_export_parent_arrow_c",
            );
            -1
        }
    }
}

/// Exports a named child Arrow `RecordBatch` from `set` zero-copy into the
/// Apache Arrow C Data Interface structs.
///
/// # Safety
/// `set`, `name_ptr`, `out_arrow_array`, and `out_arrow_schema` must be valid.
#[cfg(feature = "arrow")]
#[no_mangle]
pub unsafe extern "C" fn ss_dp_batch_set_export_child_arrow_c(
    set: *const SsDpExplodedBatchSet,
    name_ptr: *const u8,
    name_len: usize,
    out_arrow_array: *mut c_void,
    out_arrow_schema: *mut c_void,
    err_out: *mut *mut c_char,
) -> i32 {
    clear_out(err_out);
    let result = catch_unwind(AssertUnwindSafe(|| -> Result<(), String> {
        if set.is_null() {
            return Err("batch set pointer is null".to_owned());
        }
        let name = str_from_raw(name_ptr, name_len)?;
        let batch = (*set)
            .batches
            .children
            .get(name)
            .ok_or_else(|| format!("unknown child table {name:?}"))?;
        export_batch_into_c_ptrs(batch, out_arrow_array, out_arrow_schema)
    }));
    match result {
        Ok(Ok(())) => 0,
        Ok(Err(msg)) => {
            write_cstring_out(err_out, &msg);
            -1
        }
        Err(_) => {
            write_cstring_out(
                err_out,
                "internal panic during batch_set_export_child_arrow_c",
            );
            -1
        }
    }
}

/// Releases an exploded batch set handle (previously exported Arrow C Data
/// Interface batches remain independently valid via Arc buffer ownership).
///
/// # Safety
/// `set` must be `NULL` or a live handle returned by
/// [`ss_dp_exploded_decode_jsonl`].
#[cfg(feature = "arrow")]
#[no_mangle]
pub unsafe extern "C" fn ss_dp_batch_set_free(set: *mut SsDpExplodedBatchSet) {
    if set.is_null() {
        return;
    }
    let _ = catch_unwind(AssertUnwindSafe(|| {
        drop(Box::from_raw(set));
    }));
}
