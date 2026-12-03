"""Python ctypes bridge for the Cranelift-compiled superschematic data-plane JIT.

Loads ``libsuperschematic_dataplane_jit.{dylib,so,dll}`` built from
``runtime/dataplane/rust`` and exposes content-addressed schema compilation,
native SWAR field dispatch, zero-DOM JSON validation, and single-crossing JSONL
batch validation with zero third-party Python dependencies.
"""

from __future__ import annotations

import ctypes
import json
import os
import sys
from pathlib import Path
from typing import Any


class DataplaneError(RuntimeError):
    """Raised when schema compilation, JSON syntax scanning, or FFI calls fail."""


def _default_lib_name() -> str:
    if sys.platform == "darwin":
        return "libsuperschematic_dataplane_jit.dylib"
    if sys.platform == "win32":
        return "superschematic_dataplane_jit.dll"
    return "libsuperschematic_dataplane_jit.so"


def find_library_path(explicit: str | os.PathLike[str] | None = None) -> Path:
    """Locates the compiled ``superschematic_dataplane_jit`` shared library."""
    if explicit is not None:
        path = Path(explicit)
        if not path.is_file():
            raise FileNotFoundError(f"dataplane shared library not found at {path}")
        return path

    env_path = os.environ.get("SUPERSCHEMATIC_DATAPLANE_LIB")
    if env_path:
        path = Path(env_path)
        if not path.is_file():
            raise FileNotFoundError(
                f"SUPERSCHEMATIC_DATAPLANE_LIB points to missing file: {path}"
            )
        return path

    lib_name = _default_lib_name()
    rust_dir = Path(__file__).resolve().parent.parent / "rust"
    candidates = [
        rust_dir / "target" / "release" / lib_name,
        rust_dir / "target" / "debug" / lib_name,
    ]
    for candidate in candidates:
        if candidate.is_file():
            return candidate

    searched = ", ".join(str(c) for c in candidates)
    raise FileNotFoundError(
        f"could not locate {lib_name} (searched: {searched}); "
        "build with `cargo build --manifest-path runtime/dataplane/rust/Cargo.toml --release` "
        "or set SUPERSCHEMATIC_DATAPLANE_LIB"
    )


def _load_cdll(lib_path: str | os.PathLike[str] | None = None) -> ctypes.CDLL:
    path = find_library_path(lib_path)
    lib = ctypes.CDLL(str(path))

    lib.ss_dp_engine_new.argtypes = []
    lib.ss_dp_engine_new.restype = ctypes.c_void_p

    lib.ss_dp_engine_free.argtypes = [ctypes.c_void_p]
    lib.ss_dp_engine_free.restype = None

    lib.ss_dp_compile_ir_json.argtypes = [
        ctypes.c_void_p,
        ctypes.c_char_p,
        ctypes.c_size_t,
        ctypes.c_char_p,
        ctypes.c_size_t,
        ctypes.POINTER(ctypes.c_void_p),
    ]
    lib.ss_dp_compile_ir_json.restype = ctypes.c_void_p

    lib.ss_dp_compile_arrow_json.argtypes = [
        ctypes.c_void_p,
        ctypes.c_char_p,
        ctypes.c_size_t,
        ctypes.c_char_p,
        ctypes.c_size_t,
        ctypes.POINTER(ctypes.c_void_p),
    ]
    lib.ss_dp_compile_arrow_json.restype = ctypes.c_void_p

    lib.ss_dp_type_free.argtypes = [ctypes.c_void_p]
    lib.ss_dp_type_free.restype = None

    lib.ss_dp_type_dispatch_field.argtypes = [
        ctypes.c_void_p,
        ctypes.c_char_p,
        ctypes.c_size_t,
    ]
    lib.ss_dp_type_dispatch_field.restype = ctypes.c_int32

    lib.ss_dp_type_field_count.argtypes = [ctypes.c_void_p]
    lib.ss_dp_type_field_count.restype = ctypes.c_int32

    lib.ss_dp_type_nested_dispatch_count.argtypes = [ctypes.c_void_p]
    lib.ss_dp_type_nested_dispatch_count.restype = ctypes.c_int32

    lib.ss_dp_type_validate_json.argtypes = [
        ctypes.c_void_p,
        ctypes.c_char_p,
        ctypes.c_size_t,
        ctypes.c_int32,
        ctypes.POINTER(ctypes.c_void_p),
        ctypes.POINTER(ctypes.c_void_p),
    ]
    lib.ss_dp_type_validate_json.restype = ctypes.c_int32

    lib.ss_dp_type_validate_jsonl_batch.argtypes = [
        ctypes.c_void_p,
        ctypes.c_char_p,
        ctypes.c_size_t,
        ctypes.c_int32,
        ctypes.POINTER(ctypes.c_void_p),
        ctypes.POINTER(ctypes.c_void_p),
    ]
    lib.ss_dp_type_validate_jsonl_batch.restype = ctypes.c_int32

    lib.ss_dp_string_free.argtypes = [ctypes.c_void_p]
    lib.ss_dp_string_free.restype = None

    return lib


def _take_owned_string(lib: ctypes.CDLL, ptr: ctypes.c_void_p) -> str:
    if not ptr.value:
        return ""
    try:
        return ctypes.string_at(ptr.value).decode("utf-8")
    finally:
        lib.ss_dp_string_free(ptr)


def _to_utf8_bytes(data: str | bytes | bytearray) -> bytes:
    if isinstance(data, bytes):
        return data
    if isinstance(data, bytearray):
        return bytes(data)
    return data.encode("utf-8")


class CompiledType:
    """Native Cranelift machine-code kernel compiled for one schema type."""

    def __init__(self, lib: ctypes.CDLL, handle: int) -> None:
        self._lib = lib
        self._handle: int | None = handle

    def _require_handle(self) -> int:
        if self._handle is None:
            raise DataplaneError("CompiledType handle has been closed")
        return self._handle

    def close(self) -> None:
        if self._handle is not None:
            self._lib.ss_dp_type_free(self._handle)
            self._handle = None

    def __enter__(self) -> CompiledType:
        return self

    def __exit__(self, *_exc: object) -> None:
        self.close()

    def __del__(self) -> None:
        try:
            self.close()
        except Exception:
            pass

    @property
    def field_count(self) -> int:
        return int(self._lib.ss_dp_type_field_count(self._require_handle()))

    @property
    def nested_dispatch_count(self) -> int:
        return int(self._lib.ss_dp_type_nested_dispatch_count(self._require_handle()))

    def dispatch_field(self, key: str | bytes) -> int | None:
        """Runs the Cranelift SWAR field-key dispatcher, returning the field index or None."""
        raw = _to_utf8_bytes(key)
        idx = int(
            self._lib.ss_dp_type_dispatch_field(self._require_handle(), raw, len(raw))
        )
        return None if idx < 0 else idx

    def validate_json(
        self, payload: str | bytes | bytearray, *, refuse_unknown: bool = False
    ) -> dict[str, list[dict[str, str]]]:
        """Validates one JSON object zero-DOM; returns {} when valid or a field->errors dict."""
        raw = _to_utf8_bytes(payload)
        errs_ptr = ctypes.c_void_p()
        err_ptr = ctypes.c_void_p()
        rc = int(
            self._lib.ss_dp_type_validate_json(
                self._require_handle(),
                raw,
                len(raw),
                1 if refuse_unknown else 0,
                ctypes.byref(errs_ptr),
                ctypes.byref(err_ptr),
            )
        )
        if rc == 0:
            return {}
        if rc == 1:
            return json.loads(_take_owned_string(self._lib, errs_ptr))
        msg = _take_owned_string(self._lib, err_ptr)
        raise DataplaneError(msg or f"validate_json failed with code {rc}")

    def validate_jsonl_batch(
        self, jsonl: str | bytes | bytearray, *, refuse_unknown: bool = False
    ) -> dict[str, Any]:
        """Streams a JSONL buffer through the Cranelift kernel in one FFI crossing."""
        raw = _to_utf8_bytes(jsonl)
        summary_ptr = ctypes.c_void_p()
        err_ptr = ctypes.c_void_p()
        rc = int(
            self._lib.ss_dp_type_validate_jsonl_batch(
                self._require_handle(),
                raw,
                len(raw),
                1 if refuse_unknown else 0,
                ctypes.byref(summary_ptr),
                ctypes.byref(err_ptr),
            )
        )
        if rc == 0:
            return json.loads(_take_owned_string(self._lib, summary_ptr))
        msg = _take_owned_string(self._lib, err_ptr)
        raise DataplaneError(msg or f"validate_jsonl_batch failed with code {rc}")


class DataplaneEngine:
    """Content-addressed Cranelift JIT engine exposed to Python via ctypes."""

    def __init__(self, lib_path: str | os.PathLike[str] | None = None) -> None:
        self._lib = _load_cdll(lib_path)
        handle = self._lib.ss_dp_engine_new()
        if not handle:
            raise DataplaneError("ss_dp_engine_new returned NULL")
        self._handle: int | None = int(handle)

    def _require_handle(self) -> int:
        if self._handle is None:
            raise DataplaneError("DataplaneEngine handle has been closed")
        return self._handle

    def close(self) -> None:
        if self._handle is not None:
            self._lib.ss_dp_engine_free(self._handle)
            self._handle = None

    def __enter__(self) -> DataplaneEngine:
        return self

    def __exit__(self, *_exc: object) -> None:
        self.close()

    def __del__(self) -> None:
        try:
            self.close()
        except Exception:
            pass

    def compile_ir_json(
        self, schema_json: str | bytes | dict[str, Any], type_name: str
    ) -> CompiledType:
        """Compiles a type from superschematic Schema IR JSON."""
        raw_schema = (
            json.dumps(schema_json).encode("utf-8")
            if isinstance(schema_json, dict)
            else _to_utf8_bytes(schema_json)
        )
        raw_type = type_name.encode("utf-8")
        err_ptr = ctypes.c_void_p()
        handle = self._lib.ss_dp_compile_ir_json(
            self._require_handle(),
            raw_schema,
            len(raw_schema),
            raw_type,
            len(raw_type),
            ctypes.byref(err_ptr),
        )
        if not handle:
            raise DataplaneError(
                _take_owned_string(self._lib, err_ptr) or "compile_ir_json failed"
            )
        return CompiledType(self._lib, int(handle))

    def compile_arrow_json(
        self,
        arrow_json: str | bytes | dict[str, Any],
        *,
        metadata_prefix: str | None = None,
    ) -> CompiledType:
        """Compiles a sqlgen Arrow projection JSON schema."""
        raw_arrow = (
            json.dumps(arrow_json).encode("utf-8")
            if isinstance(arrow_json, dict)
            else _to_utf8_bytes(arrow_json)
        )
        raw_prefix = metadata_prefix.encode("utf-8") if metadata_prefix else None
        err_ptr = ctypes.c_void_p()
        handle = self._lib.ss_dp_compile_arrow_json(
            self._require_handle(),
            raw_arrow,
            len(raw_arrow),
            raw_prefix,
            len(raw_prefix) if raw_prefix else 0,
            ctypes.byref(err_ptr),
        )
        if not handle:
            raise DataplaneError(
                _take_owned_string(self._lib, err_ptr) or "compile_arrow_json failed"
            )
        return CompiledType(self._lib, int(handle))
