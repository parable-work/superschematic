//! Panic-safe C-ABI (`extern "C"`) bindings for `superschematic-dataplane-jit`.
//!
//! Exposed when built with the `ffi` feature (enabled by default for standalone
//! `staticlib` / `cdylib` builds; disabled when embedded inside another Rust
//! static archive via `default-features = false`). Matching C99 declarations
//! live in `runtime/dataplane/rust/include/superschematic_dataplane.h`.

use std::ffi::{c_char, CString};
use std::panic::{catch_unwind, AssertUnwindSafe};
use std::ptr;
use std::slice;
use std::sync::Arc;

use serde_json::{json, Map, Value};
use superschematic_schema_runtime::{UnknownFields, ValidationErrors};

use crate::engine::{CompiledType, DataplaneEngine};

/// Opaque handle to a content-addressed [`DataplaneEngine`].
pub struct SsDpEngine {
    inner: DataplaneEngine,
}

/// Opaque handle to a compiled [`CompiledType`] machine-code kernel.
pub struct SsDpCompiledType {
    inner: Arc<CompiledType>,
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
