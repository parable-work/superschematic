"""Python ctypes bridge for the Cranelift-compiled superschematic data-plane JIT.

Loads ``libsuperschematic_dataplane_jit.{dylib,so,dll}`` built from
``runtime/dataplane/rust`` and exposes:
- Content-addressed schema compilation (IR JSON and sqlgen Arrow projection JSON)
- Native Cranelift SWAR field-key dispatch
- Zero-DOM JSON and single-crossing JSONL batch validation
- Zero-copy Apache Arrow C Data Interface export (``ArrowBatchHandle``) compatible
  with PyArrow (``RecordBatch._import_from_c``), Polars, and DuckDB
- Single-pass exploded parent + child-table Arrow pipelines
- Cranelift-compiled filter predicates (JSONL mask + fused decode-and-filter Arrow export)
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


class ArrowSchema(ctypes.Structure):
    """Standard Apache Arrow C Data Interface ArrowSchema struct."""


_ARROW_SCHEMA_RELEASE = ctypes.CFUNCTYPE(None, ctypes.POINTER(ArrowSchema))
ArrowSchema._fields_ = [
    ("format", ctypes.c_char_p),
    ("name", ctypes.c_char_p),
    ("metadata", ctypes.c_char_p),
    ("flags", ctypes.c_int64),
    ("n_children", ctypes.c_int64),
    ("children", ctypes.POINTER(ctypes.POINTER(ArrowSchema))),
    ("dictionary", ctypes.POINTER(ArrowSchema)),
    ("release", _ARROW_SCHEMA_RELEASE),
    ("private_data", ctypes.c_void_p),
]


class ArrowArray(ctypes.Structure):
    """Standard Apache Arrow C Data Interface ArrowArray struct."""


_ARROW_ARRAY_RELEASE = ctypes.CFUNCTYPE(None, ctypes.POINTER(ArrowArray))
ArrowArray._fields_ = [
    ("length", ctypes.c_int64),
    ("null_count", ctypes.c_int64),
    ("offset", ctypes.c_int64),
    ("n_buffers", ctypes.c_int64),
    ("n_children", ctypes.c_int64),
    ("buffers", ctypes.POINTER(ctypes.c_void_p)),
    ("children", ctypes.POINTER(ctypes.POINTER(ArrowArray))),
    ("dictionary", ctypes.POINTER(ArrowArray)),
    ("release", _ARROW_ARRAY_RELEASE),
    ("private_data", ctypes.c_void_p),
]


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

    # Filter & Arrow C Data Interface exports.
    lib.ss_dp_compile_filter_json.argtypes = [
        ctypes.c_void_p,
        ctypes.c_void_p,
        ctypes.c_char_p,
        ctypes.c_size_t,
        ctypes.POINTER(ctypes.c_void_p),
    ]
    lib.ss_dp_compile_filter_json.restype = ctypes.c_void_p

    lib.ss_dp_filter_free.argtypes = [ctypes.c_void_p]
    lib.ss_dp_filter_free.restype = None

    lib.ss_dp_type_decode_jsonl_to_arrow_c.argtypes = [
        ctypes.c_void_p,
        ctypes.c_char_p,
        ctypes.c_size_t,
        ctypes.c_int32,
        ctypes.c_int32,
        ctypes.c_void_p,
        ctypes.c_void_p,
        ctypes.POINTER(ctypes.c_void_p),
        ctypes.POINTER(ctypes.c_void_p),
    ]
    lib.ss_dp_type_decode_jsonl_to_arrow_c.restype = ctypes.c_int32

    lib.ss_dp_type_decode_and_filter_jsonl_to_arrow_c.argtypes = [
        ctypes.c_void_p,
        ctypes.c_void_p,
        ctypes.c_char_p,
        ctypes.c_size_t,
        ctypes.c_void_p,
        ctypes.c_void_p,
        ctypes.POINTER(ctypes.c_size_t),
        ctypes.POINTER(ctypes.c_size_t),
        ctypes.POINTER(ctypes.c_void_p),
    ]
    lib.ss_dp_type_decode_and_filter_jsonl_to_arrow_c.restype = ctypes.c_int32

    lib.ss_dp_filter_eval_jsonl.argtypes = [
        ctypes.c_void_p,
        ctypes.c_void_p,
        ctypes.c_char_p,
        ctypes.c_size_t,
        ctypes.POINTER(ctypes.c_void_p),
        ctypes.POINTER(ctypes.c_void_p),
    ]
    lib.ss_dp_filter_eval_jsonl.restype = ctypes.c_int32

    lib.ss_dp_compile_exploded_pipeline_ir.argtypes = [
        ctypes.c_void_p,
        ctypes.c_char_p,
        ctypes.c_size_t,
        ctypes.c_char_p,
        ctypes.c_size_t,
        ctypes.c_char_p,
        ctypes.c_size_t,
        ctypes.POINTER(ctypes.c_void_p),
    ]
    lib.ss_dp_compile_exploded_pipeline_ir.restype = ctypes.c_void_p

    lib.ss_dp_exploded_pipeline_free.argtypes = [ctypes.c_void_p]
    lib.ss_dp_exploded_pipeline_free.restype = None

    lib.ss_dp_exploded_decode_jsonl.argtypes = [
        ctypes.c_void_p,
        ctypes.c_char_p,
        ctypes.c_size_t,
        ctypes.c_int32,
        ctypes.c_int32,
        ctypes.POINTER(ctypes.c_void_p),
    ]
    lib.ss_dp_exploded_decode_jsonl.restype = ctypes.c_void_p

    lib.ss_dp_batch_set_info_json.argtypes = [
        ctypes.c_void_p,
        ctypes.POINTER(ctypes.c_void_p),
        ctypes.POINTER(ctypes.c_void_p),
    ]
    lib.ss_dp_batch_set_info_json.restype = ctypes.c_int32

    lib.ss_dp_batch_set_export_parent_arrow_c.argtypes = [
        ctypes.c_void_p,
        ctypes.c_void_p,
        ctypes.c_void_p,
        ctypes.POINTER(ctypes.c_void_p),
    ]
    lib.ss_dp_batch_set_export_parent_arrow_c.restype = ctypes.c_int32

    lib.ss_dp_batch_set_export_child_arrow_c.argtypes = [
        ctypes.c_void_p,
        ctypes.c_char_p,
        ctypes.c_size_t,
        ctypes.c_void_p,
        ctypes.c_void_p,
        ctypes.POINTER(ctypes.c_void_p),
    ]
    lib.ss_dp_batch_set_export_child_arrow_c.restype = ctypes.c_int32

    lib.ss_dp_batch_set_free.argtypes = [ctypes.c_void_p]
    lib.ss_dp_batch_set_free.restype = None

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


def _bitmap_is_valid(validity_ptr: int | None, index: int) -> bool:
    if not validity_ptr:
        return True
    byte_val = ctypes.c_uint8.from_address(validity_ptr + (index >> 3)).value
    return bool((byte_val >> (index & 7)) & 1)


class ArrowBatchHandle:
    """RAII owner of an Apache Arrow C Data Interface ``(ArrowArray, ArrowSchema)`` pair."""

    def __init__(self, array: ArrowArray, schema: ArrowSchema) -> None:
        self._array = array
        self._schema = schema
        self._closed = False

    def _require_open(self) -> None:
        if self._closed:
            raise DataplaneError("ArrowBatchHandle has been closed or transferred")

    def close(self) -> None:
        if self._closed:
            return
        self._closed = True
        if bool(self._array.release):
            self._array.release(ctypes.byref(self._array))
        if bool(self._schema.release):
            self._schema.release(ctypes.byref(self._schema))

    def __enter__(self) -> ArrowBatchHandle:
        return self

    def __exit__(self, *_exc: object) -> None:
        self.close()

    def __del__(self) -> None:
        try:
            self.close()
        except Exception:
            pass

    @property
    def num_rows(self) -> int:
        self._require_open()
        return int(self._array.length)

    @property
    def num_columns(self) -> int:
        self._require_open()
        return int(self._schema.n_children)

    @property
    def column_names(self) -> list[str]:
        self._require_open()
        return [
            self._schema.children[i].contents.name.decode("utf-8")
            for i in range(self._schema.n_children)
        ]

    @property
    def column_formats(self) -> list[str]:
        self._require_open()
        return [
            self._schema.children[i].contents.format.decode("utf-8")
            for i in range(self._schema.n_children)
        ]

    def c_pointers(self) -> tuple[int, int]:
        """Returns ``(arrow_array_ptr, arrow_schema_ptr)`` addresses."""
        self._require_open()
        return (ctypes.addressof(self._array), ctypes.addressof(self._schema))

    def to_pyarrow(self) -> Any:
        """Zero-copy import into a ``pyarrow.RecordBatch`` (transfers ownership)."""
        self._require_open()
        import pyarrow as pa  # type: ignore[import-not-found]

        arr_ptr, schema_ptr = self.c_pointers()
        batch = pa.RecordBatch._import_from_c(arr_ptr, schema_ptr)
        self._closed = True
        return batch

    def column_int64(self, col_idx: int) -> list[int | None]:
        """Reads an Int64 / Int32 / Timestamp column directly from Arrow C buffers."""
        self._require_open()
        fmt = self._schema.children[col_idx].contents.format.decode("utf-8")
        child = self._array.children[col_idx].contents
        validity = child.buffers[0]
        data_ptr = child.buffers[1]
        offset = int(child.offset)
        length = int(child.length)
        if fmt == "i":
            ctype: Any = ctypes.c_int32
            stride = 4
        elif fmt in ("l", "tsu:UTC"):
            ctype = ctypes.c_int64
            stride = 8
        else:
            raise DataplaneError(f"column {col_idx} has format {fmt!r}, expected integer")
        out: list[int | None] = []
        for row in range(length):
            idx = offset + row
            if not _bitmap_is_valid(validity, idx):
                out.append(None)
            else:
                out.append(int(ctype.from_address(data_ptr + idx * stride).value))
        return out

    def column_utf8(self, col_idx: int) -> list[str | None]:
        """Reads a Utf8 column directly from Arrow C Data Interface buffers."""
        self._require_open()
        fmt = self._schema.children[col_idx].contents.format.decode("utf-8")
        if fmt != "u":
            raise DataplaneError(f"column {col_idx} has format {fmt!r}, expected 'u' (Utf8)")
        child = self._array.children[col_idx].contents
        validity = child.buffers[0]
        offsets_ptr = child.buffers[1]
        data_ptr = child.buffers[2]
        offset = int(child.offset)
        length = int(child.length)
        out: list[str | None] = []
        for row in range(length):
            idx = offset + row
            if not _bitmap_is_valid(validity, idx):
                out.append(None)
                continue
            start = int(ctypes.c_int32.from_address(offsets_ptr + idx * 4).value)
            end = int(ctypes.c_int32.from_address(offsets_ptr + (idx + 1) * 4).value)
            if end == start:
                out.append("")
            else:
                out.append(ctypes.string_at(data_ptr + start, end - start).decode("utf-8"))
        return out


class CompiledFilter:
    """Cranelift-compiled native filter predicate handle."""

    def __init__(self, lib: ctypes.CDLL, handle: int) -> None:
        self._lib = lib
        self._handle: int | None = handle

    def _require_handle(self) -> int:
        if self._handle is None:
            raise DataplaneError("CompiledFilter handle has been closed")
        return self._handle

    def close(self) -> None:
        if self._handle is not None:
            self._lib.ss_dp_filter_free(self._handle)
            self._handle = None

    def __enter__(self) -> CompiledFilter:
        return self

    def __exit__(self, *_exc: object) -> None:
        self.close()

    def __del__(self) -> None:
        try:
            self.close()
        except Exception:
            pass

    def eval_jsonl(
        self, compiled_type: CompiledType, jsonl: str | bytes | bytearray
    ) -> list[bool]:
        """Evaluates this filter over JSONL rows decoded by ``compiled_type``."""
        raw = _to_utf8_bytes(jsonl)
        mask_ptr = ctypes.c_void_p()
        err_ptr = ctypes.c_void_p()
        rc = int(
            self._lib.ss_dp_filter_eval_jsonl(
                compiled_type._require_handle(),
                self._require_handle(),
                raw,
                len(raw),
                ctypes.byref(mask_ptr),
                ctypes.byref(err_ptr),
            )
        )
        if rc == 0:
            return list(json.loads(_take_owned_string(self._lib, mask_ptr)))
        msg = _take_owned_string(self._lib, err_ptr)
        raise DataplaneError(msg or f"filter_eval_jsonl failed with code {rc}")


class ExplodedBatchSet:
    """Parent + child Arrow batches returned by ``ExplodedPipeline.decode_jsonl``."""

    def __init__(self, lib: ctypes.CDLL, handle: int) -> None:
        self._lib = lib
        self._handle: int | None = handle

    def _require_handle(self) -> int:
        if self._handle is None:
            raise DataplaneError("ExplodedBatchSet handle has been closed")
        return self._handle

    def close(self) -> None:
        if self._handle is not None:
            self._lib.ss_dp_batch_set_free(self._handle)
            self._handle = None

    def __enter__(self) -> ExplodedBatchSet:
        return self

    def __exit__(self, *_exc: object) -> None:
        self.close()

    def __del__(self) -> None:
        try:
            self.close()
        except Exception:
            pass

    def info(self) -> dict[str, Any]:
        """Returns ``{"parentRows": N, "children": {...}, "errors": [...]}``."""
        info_ptr = ctypes.c_void_p()
        err_ptr = ctypes.c_void_p()
        rc = int(
            self._lib.ss_dp_batch_set_info_json(
                self._require_handle(),
                ctypes.byref(info_ptr),
                ctypes.byref(err_ptr),
            )
        )
        if rc == 0:
            return json.loads(_take_owned_string(self._lib, info_ptr))
        msg = _take_owned_string(self._lib, err_ptr)
        raise DataplaneError(msg or f"batch_set_info_json failed with code {rc}")

    def export_parent_arrow(self) -> ArrowBatchHandle:
        """Exports the parent RecordBatch zero-copy via Arrow C Data Interface."""
        arr = ArrowArray()
        schema = ArrowSchema()
        err_ptr = ctypes.c_void_p()
        rc = int(
            self._lib.ss_dp_batch_set_export_parent_arrow_c(
                self._require_handle(),
                ctypes.byref(arr),
                ctypes.byref(schema),
                ctypes.byref(err_ptr),
            )
        )
        if rc == 0:
            return ArrowBatchHandle(arr, schema)
        msg = _take_owned_string(self._lib, err_ptr)
        raise DataplaneError(msg or f"export_parent_arrow failed with code {rc}")

    def export_child_arrow(self, table_name: str) -> ArrowBatchHandle:
        """Exports a named child RecordBatch zero-copy via Arrow C Data Interface."""
        raw_name = table_name.encode("utf-8")
        arr = ArrowArray()
        schema = ArrowSchema()
        err_ptr = ctypes.c_void_p()
        rc = int(
            self._lib.ss_dp_batch_set_export_child_arrow_c(
                self._require_handle(),
                raw_name,
                len(raw_name),
                ctypes.byref(arr),
                ctypes.byref(schema),
                ctypes.byref(err_ptr),
            )
        )
        if rc == 0:
            return ArrowBatchHandle(arr, schema)
        msg = _take_owned_string(self._lib, err_ptr)
        raise DataplaneError(msg or f"export_child_arrow({table_name!r}) failed: {rc}")


class ExplodedPipeline:
    """Single-pass parent + child-table Arrow streaming pipeline compiled via Cranelift."""

    def __init__(self, lib: ctypes.CDLL, handle: int) -> None:
        self._lib = lib
        self._handle: int | None = handle

    def _require_handle(self) -> int:
        if self._handle is None:
            raise DataplaneError("ExplodedPipeline handle has been closed")
        return self._handle

    def close(self) -> None:
        if self._handle is not None:
            self._lib.ss_dp_exploded_pipeline_free(self._handle)
            self._handle = None

    def __enter__(self) -> ExplodedPipeline:
        return self

    def __exit__(self, *_exc: object) -> None:
        self.close()

    def __del__(self) -> None:
        try:
            self.close()
        except Exception:
            pass

    def decode_jsonl(
        self,
        jsonl: str | bytes | bytearray,
        *,
        refuse_unknown: bool = False,
        validate: bool = True,
    ) -> ExplodedBatchSet:
        raw = _to_utf8_bytes(jsonl)
        err_ptr = ctypes.c_void_p()
        handle = self._lib.ss_dp_exploded_decode_jsonl(
            self._require_handle(),
            raw,
            len(raw),
            1 if refuse_unknown else 0,
            1 if validate else 0,
            ctypes.byref(err_ptr),
        )
        if not handle:
            raise DataplaneError(
                _take_owned_string(self._lib, err_ptr) or "exploded_decode_jsonl failed"
            )
        return ExplodedBatchSet(self._lib, int(handle))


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

    def decode_jsonl_to_arrow(
        self,
        jsonl: str | bytes | bytearray,
        *,
        refuse_unknown: bool = False,
        validate: bool = False,
    ) -> tuple[ArrowBatchHandle, list[dict[str, Any]]]:
        """Decodes JSONL directly into a zero-copy Arrow C Data Interface batch."""
        raw = _to_utf8_bytes(jsonl)
        arr = ArrowArray()
        schema = ArrowSchema()
        errs_ptr = ctypes.c_void_p()
        err_ptr = ctypes.c_void_p()
        rc = int(
            self._lib.ss_dp_type_decode_jsonl_to_arrow_c(
                self._require_handle(),
                raw,
                len(raw),
                1 if refuse_unknown else 0,
                1 if validate else 0,
                ctypes.byref(arr),
                ctypes.byref(schema),
                ctypes.byref(errs_ptr),
                ctypes.byref(err_ptr),
            )
        )
        if rc == 0:
            errs_str = _take_owned_string(self._lib, errs_ptr)
            errs = json.loads(errs_str) if errs_str else []
            return ArrowBatchHandle(arr, schema), errs
        msg = _take_owned_string(self._lib, err_ptr)
        raise DataplaneError(msg or f"decode_jsonl_to_arrow failed with code {rc}")

    def decode_and_filter_jsonl_to_arrow(
        self,
        compiled_filter: CompiledFilter,
        jsonl: str | bytes | bytearray,
    ) -> tuple[ArrowBatchHandle, int, int]:
        """Decodes JSONL, filters via Cranelift machine code, and exports compacted Arrow."""
        raw = _to_utf8_bytes(jsonl)
        arr = ArrowArray()
        schema = ArrowSchema()
        matched = ctypes.c_size_t()
        total = ctypes.c_size_t()
        err_ptr = ctypes.c_void_p()
        rc = int(
            self._lib.ss_dp_type_decode_and_filter_jsonl_to_arrow_c(
                self._require_handle(),
                compiled_filter._require_handle(),
                raw,
                len(raw),
                ctypes.byref(arr),
                ctypes.byref(schema),
                ctypes.byref(matched),
                ctypes.byref(total),
                ctypes.byref(err_ptr),
            )
        )
        if rc == 0:
            return ArrowBatchHandle(arr, schema), int(matched.value), int(total.value)
        msg = _take_owned_string(self._lib, err_ptr)
        raise DataplaneError(
            msg or f"decode_and_filter_jsonl_to_arrow failed with code {rc}"
        )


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

    def compile_filter(
        self, compiled_type: CompiledType, filter_expr: str | bytes | dict[str, Any]
    ) -> CompiledFilter:
        """Compiles a FilterExpr JSON predicate bound to ``compiled_type``."""
        raw_filter = (
            json.dumps(filter_expr).encode("utf-8")
            if isinstance(filter_expr, dict)
            else _to_utf8_bytes(filter_expr)
        )
        err_ptr = ctypes.c_void_p()
        handle = self._lib.ss_dp_compile_filter_json(
            self._require_handle(),
            compiled_type._require_handle(),
            raw_filter,
            len(raw_filter),
            ctypes.byref(err_ptr),
        )
        if not handle:
            raise DataplaneError(
                _take_owned_string(self._lib, err_ptr) or "compile_filter failed"
            )
        return CompiledFilter(self._lib, int(handle))

    def compile_exploded_pipeline_ir(
        self,
        schema_json: str | bytes | dict[str, Any],
        type_name: str,
        child_specs: str | bytes | list[dict[str, Any]],
    ) -> ExplodedPipeline:
        """Compiles a single-pass exploded parent + child-table Arrow pipeline."""
        raw_schema = (
            json.dumps(schema_json).encode("utf-8")
            if isinstance(schema_json, dict)
            else _to_utf8_bytes(schema_json)
        )
        raw_type = type_name.encode("utf-8")
        raw_specs = (
            json.dumps(child_specs).encode("utf-8")
            if isinstance(child_specs, list)
            else _to_utf8_bytes(child_specs)
        )
        err_ptr = ctypes.c_void_p()
        handle = self._lib.ss_dp_compile_exploded_pipeline_ir(
            self._require_handle(),
            raw_schema,
            len(raw_schema),
            raw_type,
            len(raw_type),
            raw_specs,
            len(raw_specs),
            ctypes.byref(err_ptr),
        )
        if not handle:
            raise DataplaneError(
                _take_owned_string(self._lib, err_ptr)
                or "compile_exploded_pipeline_ir failed"
            )
        return ExplodedPipeline(self._lib, int(handle))
