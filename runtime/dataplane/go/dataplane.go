//go:build dataplane_cgo

package dataplane

/*
#cgo CFLAGS: -I${SRCDIR}/../rust/include
#include "superschematic_dataplane.h"
*/
import "C"

import (
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"unsafe"
)

// Engine wraps a content-addressed Cranelift DataplaneEngine.
type Engine struct {
	ptr *C.SsDpEngine
}

// CompiledType wraps a native Cranelift machine-code schema kernel.
type CompiledType struct {
	ptr *C.SsDpCompiledType
}

// NewEngine allocates a new Cranelift DataplaneEngine targeting the host CPU.
func NewEngine() (*Engine, error) {
	ptr := C.ss_dp_engine_new()
	if ptr == nil {
		return nil, errors.New("dataplane: ss_dp_engine_new returned NULL")
	}
	e := &Engine{ptr: ptr}
	runtime.SetFinalizer(e, (*Engine).Close)
	return e, nil
}

// Close releases the underlying Cranelift engine. Safe to call more than once.
func (e *Engine) Close() {
	if e == nil || e.ptr == nil {
		return
	}
	C.ss_dp_engine_free(e.ptr)
	e.ptr = nil
}

func bytePtr(b []byte) *C.uint8_t {
	if len(b) == 0 {
		return nil
	}
	return (*C.uint8_t)(unsafe.Pointer(unsafe.SliceData(b)))
}

func takeCString(ptr *C.char) string {
	if ptr == nil {
		return ""
	}
	defer C.ss_dp_string_free(ptr)
	return C.GoString(ptr)
}

// CompileIRJSON compiles typeName from a superschematic Schema IR JSON document.
func (e *Engine) CompileIRJSON(schemaJSON []byte, typeName string) (*CompiledType, error) {
	if e == nil || e.ptr == nil {
		return nil, errors.New("dataplane: engine is closed")
	}
	typeBytes := []byte(typeName)
	var errOut *C.char
	ptr := C.ss_dp_compile_ir_json(
		e.ptr,
		bytePtr(schemaJSON),
		C.size_t(len(schemaJSON)),
		bytePtr(typeBytes),
		C.size_t(len(typeBytes)),
		&errOut,
	)
	runtime.KeepAlive(schemaJSON)
	runtime.KeepAlive(typeBytes)
	if ptr == nil {
		return nil, fmt.Errorf("dataplane: compile IR %q: %s", typeName, takeCString(errOut))
	}
	ct := &CompiledType{ptr: ptr}
	runtime.SetFinalizer(ct, (*CompiledType).Close)
	return ct, nil
}

// CompileArrowJSON compiles a sqlgen Arrow projection JSON document.
// Pass an empty metadataPrefix to use the default "superschematic." prefix.
func (e *Engine) CompileArrowJSON(arrowJSON []byte, metadataPrefix string) (*CompiledType, error) {
	if e == nil || e.ptr == nil {
		return nil, errors.New("dataplane: engine is closed")
	}
	var prefixBytes []byte
	if metadataPrefix != "" {
		prefixBytes = []byte(metadataPrefix)
	}
	var errOut *C.char
	ptr := C.ss_dp_compile_arrow_json(
		e.ptr,
		bytePtr(arrowJSON),
		C.size_t(len(arrowJSON)),
		bytePtr(prefixBytes),
		C.size_t(len(prefixBytes)),
		&errOut,
	)
	runtime.KeepAlive(arrowJSON)
	runtime.KeepAlive(prefixBytes)
	if ptr == nil {
		return nil, fmt.Errorf("dataplane: compile Arrow projection: %s", takeCString(errOut))
	}
	ct := &CompiledType{ptr: ptr}
	runtime.SetFinalizer(ct, (*CompiledType).Close)
	return ct, nil
}

// Close releases the underlying compiled type handle. Safe to call more than once.
func (ct *CompiledType) Close() {
	if ct == nil || ct.ptr == nil {
		return
	}
	C.ss_dp_type_free(ct.ptr)
	ct.ptr = nil
}

// FieldCount returns the number of top-level fields compiled into ct.
func (ct *CompiledType) FieldCount() int {
	if ct == nil || ct.ptr == nil {
		return 0
	}
	return int(C.ss_dp_type_field_count(ct.ptr))
}

// NestedDispatchCount returns the number of compiled nested struct SWAR dispatchers.
func (ct *CompiledType) NestedDispatchCount() int {
	if ct == nil || ct.ptr == nil {
		return 0
	}
	return int(C.ss_dp_type_nested_dispatch_count(ct.ptr))
}

// DispatchField invokes the Cranelift SWAR field-key dispatcher directly.
func (ct *CompiledType) DispatchField(key []byte) (int, bool) {
	if ct == nil || ct.ptr == nil {
		return -1, false
	}
	idx := int(C.ss_dp_type_dispatch_field(ct.ptr, bytePtr(key), C.size_t(len(key))))
	runtime.KeepAlive(key)
	if idx < 0 {
		return -1, false
	}
	return idx, true
}

// ValidateJSON validates a single JSON object zero-DOM through the Cranelift kernel.
// Returns (nil, nil) when valid, (errors, nil) on schema violations, or (nil, err)
// on JSON syntax or handle errors.
func (ct *CompiledType) ValidateJSON(payload []byte, refuseUnknown bool) (ValidationErrors, error) {
	if ct == nil || ct.ptr == nil {
		return nil, errors.New("dataplane: compiled type is closed")
	}
	var refuse C.int32_t
	if refuseUnknown {
		refuse = 1
	}
	var errsOut *C.char
	var errOut *C.char
	rc := C.ss_dp_type_validate_json(
		ct.ptr,
		bytePtr(payload),
		C.size_t(len(payload)),
		refuse,
		&errsOut,
		&errOut,
	)
	runtime.KeepAlive(payload)
	switch rc {
	case 0:
		return nil, nil
	case 1:
		raw := takeCString(errsOut)
		var out ValidationErrors
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			return nil, fmt.Errorf("dataplane: decode validation errors: %w", err)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("dataplane: validate JSON: %s", takeCString(errOut))
	}
}

// ValidateJSONLBatch streams a JSONL buffer through the Cranelift kernel in a
// single CGO crossing.
func (ct *CompiledType) ValidateJSONLBatch(jsonl []byte, refuseUnknown bool) (*BatchSummary, error) {
	if ct == nil || ct.ptr == nil {
		return nil, errors.New("dataplane: compiled type is closed")
	}
	var refuse C.int32_t
	if refuseUnknown {
		refuse = 1
	}
	var summaryOut *C.char
	var errOut *C.char
	rc := C.ss_dp_type_validate_jsonl_batch(
		ct.ptr,
		bytePtr(jsonl),
		C.size_t(len(jsonl)),
		refuse,
		&summaryOut,
		&errOut,
	)
	runtime.KeepAlive(jsonl)
	if rc != 0 {
		return nil, fmt.Errorf("dataplane: validate JSONL batch: %s", takeCString(errOut))
	}
	raw := takeCString(summaryOut)
	var summary BatchSummary
	if err := json.Unmarshal([]byte(raw), &summary); err != nil {
		return nil, fmt.Errorf("dataplane: decode batch summary: %w", err)
	}
	return &summary, nil
}
