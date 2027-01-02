//go:build dataplane_cgo

package dataplane

/*
#cgo CFLAGS: -I${SRCDIR}/../rust/include
#include <stdlib.h>
#include "superschematic_dataplane.h"

static void ss_dp_release_arrow_array(struct ArrowArray *a) {
    if (a != NULL && a->release != NULL) {
        a->release(a);
    }
}

static void ss_dp_release_arrow_schema(struct ArrowSchema *s) {
    if (s != NULL && s->release != NULL) {
        s->release(s);
    }
}

static const struct ArrowSchema *ss_dp_schema_child(const struct ArrowSchema *s, int64_t idx) {
    return s->children[idx];
}
*/
import "C"

import (
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"unsafe"
)

// A C pointer does not keep its Go owner reachable. Keep each owner alive
// through the last native access so its finalizer cannot race that access.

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
	runtime.KeepAlive(e)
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
	runtime.KeepAlive(e)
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
	count := int(C.ss_dp_type_field_count(ct.ptr))
	runtime.KeepAlive(ct)
	return count
}

// NestedDispatchCount returns the number of compiled nested struct SWAR dispatchers.
func (ct *CompiledType) NestedDispatchCount() int {
	if ct == nil || ct.ptr == nil {
		return 0
	}
	count := int(C.ss_dp_type_nested_dispatch_count(ct.ptr))
	runtime.KeepAlive(ct)
	return count
}

// DispatchField invokes the Cranelift SWAR field-key dispatcher directly.
func (ct *CompiledType) DispatchField(key []byte) (int, bool) {
	if ct == nil || ct.ptr == nil {
		return -1, false
	}
	idx := int(C.ss_dp_type_dispatch_field(ct.ptr, bytePtr(key), C.size_t(len(key))))
	runtime.KeepAlive(ct)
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
	runtime.KeepAlive(ct)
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
	runtime.KeepAlive(ct)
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

// CompiledFilter wraps a Cranelift-compiled native filter predicate kernel.
type CompiledFilter struct {
	ptr *C.SsDpCompiledFilter
}

// ExplodedPipeline wraps a compiled single-pass parent + child-table Arrow pipeline.
type ExplodedPipeline struct {
	ptr *C.SsDpExplodedPipeline
}

// ExplodedBatchSet holds parent + child Arrow RecordBatches from an exploded decode.
type ExplodedBatchSet struct {
	ptr *C.SsDpExplodedBatchSet
}

// ArrowBatch owns a C-heap-allocated Apache Arrow C Data Interface pair
// (struct ArrowArray, struct ArrowSchema), ready for zero-copy import into
// Apache Arrow Go (cdata.ImportCArrowRecordBatch) via Pointers/DetachPointers.
type ArrowBatch struct {
	array  *C.struct_ArrowArray
	schema *C.struct_ArrowSchema
}

func allocArrowBatch() *ArrowBatch {
	arr := (*C.struct_ArrowArray)(C.calloc(1, C.sizeof_struct_ArrowArray))
	schema := (*C.struct_ArrowSchema)(C.calloc(1, C.sizeof_struct_ArrowSchema))
	b := &ArrowBatch{array: arr, schema: schema}
	runtime.SetFinalizer(b, (*ArrowBatch).Close)
	return b
}

// Close releases the Arrow C Data Interface buffers and frees the C structs.
func (b *ArrowBatch) Close() {
	if b == nil {
		return
	}
	if b.array != nil {
		C.ss_dp_release_arrow_array(b.array)
		C.free(unsafe.Pointer(b.array))
		b.array = nil
	}
	if b.schema != nil {
		C.ss_dp_release_arrow_schema(b.schema)
		C.free(unsafe.Pointer(b.schema))
		b.schema = nil
	}
}

// NumRows returns the number of rows in the Arrow RecordBatch.
func (b *ArrowBatch) NumRows() int64 {
	if b == nil || b.array == nil {
		return 0
	}
	count := int64(b.array.length)
	runtime.KeepAlive(b)
	return count
}

// NumColumns returns the number of top-level columns in the Arrow RecordBatch.
func (b *ArrowBatch) NumColumns() int64 {
	if b == nil || b.schema == nil {
		return 0
	}
	count := int64(b.schema.n_children)
	runtime.KeepAlive(b)
	return count
}

// ColumnNames returns the column names exposed in ArrowSchema.
func (b *ArrowBatch) ColumnNames() []string {
	n := b.NumColumns()
	if n <= 0 {
		return nil
	}
	names := make([]string, n)
	for i := int64(0); i < n; i++ {
		child := C.ss_dp_schema_child(b.schema, C.int64_t(i))
		if child != nil && child.name != nil {
			names[i] = C.GoString(child.name)
		}
	}
	runtime.KeepAlive(b)
	return names
}

// ColumnFormats returns the Arrow C Data Interface format strings for each column.
func (b *ArrowBatch) ColumnFormats() []string {
	n := b.NumColumns()
	if n <= 0 {
		return nil
	}
	formats := make([]string, n)
	for i := int64(0); i < n; i++ {
		child := C.ss_dp_schema_child(b.schema, C.int64_t(i))
		if child != nil && child.format != nil {
			formats[i] = C.GoString(child.format)
		}
	}
	runtime.KeepAlive(b)
	return formats
}

// Pointers borrows the raw C-heap addresses of (ArrowArray*, ArrowSchema*).
// The addresses do not keep b alive. Call runtime.KeepAlive(b) after the last
// use of either address, or use DetachPointers to transfer ownership.
func (b *ArrowBatch) Pointers() (uintptr, uintptr) {
	if b == nil {
		return 0, 0
	}
	array := uintptr(unsafe.Pointer(b.array))
	schema := uintptr(unsafe.Pointer(b.schema))
	runtime.KeepAlive(b)
	return array, schema
}

// DetachPointers transfers ownership of the C-heap ArrowArray and ArrowSchema
// pointers to the caller (e.g. Arrow Go's cdata importer); Close becomes a no-op.
func (b *ArrowBatch) DetachPointers() (uintptr, uintptr) {
	if b == nil {
		return 0, 0
	}
	arrPtr := uintptr(unsafe.Pointer(b.array))
	schemaPtr := uintptr(unsafe.Pointer(b.schema))
	b.array = nil
	b.schema = nil
	return arrPtr, schemaPtr
}

// CompileFilterJSON compiles a FilterExpr JSON document bound to ct's schema.
func (e *Engine) CompileFilterJSON(ct *CompiledType, filterJSON []byte) (*CompiledFilter, error) {
	if e == nil || e.ptr == nil {
		return nil, errors.New("dataplane: engine is closed")
	}
	if ct == nil || ct.ptr == nil {
		return nil, errors.New("dataplane: compiled type is closed")
	}
	var errOut *C.char
	ptr := C.ss_dp_compile_filter_json(
		e.ptr,
		ct.ptr,
		bytePtr(filterJSON),
		C.size_t(len(filterJSON)),
		&errOut,
	)
	runtime.KeepAlive(e)
	runtime.KeepAlive(ct)
	runtime.KeepAlive(filterJSON)
	if ptr == nil {
		return nil, fmt.Errorf("dataplane: compile filter: %s", takeCString(errOut))
	}
	f := &CompiledFilter{ptr: ptr}
	runtime.SetFinalizer(f, (*CompiledFilter).Close)
	return f, nil
}

// Close releases the underlying compiled filter handle.
func (f *CompiledFilter) Close() {
	if f == nil || f.ptr == nil {
		return
	}
	C.ss_dp_filter_free(f.ptr)
	f.ptr = nil
}

// EvalJSONL evaluates f over JSONL rows decoded by ct, returning the per-row mask.
func (f *CompiledFilter) EvalJSONL(ct *CompiledType, jsonl []byte) ([]bool, error) {
	if f == nil || f.ptr == nil {
		return nil, errors.New("dataplane: compiled filter is closed")
	}
	if ct == nil || ct.ptr == nil {
		return nil, errors.New("dataplane: compiled type is closed")
	}
	var maskOut *C.char
	var errOut *C.char
	rc := C.ss_dp_filter_eval_jsonl(
		ct.ptr,
		f.ptr,
		bytePtr(jsonl),
		C.size_t(len(jsonl)),
		&maskOut,
		&errOut,
	)
	runtime.KeepAlive(f)
	runtime.KeepAlive(ct)
	runtime.KeepAlive(jsonl)
	if rc != 0 {
		return nil, fmt.Errorf("dataplane: filter eval JSONL: %s", takeCString(errOut))
	}
	raw := takeCString(maskOut)
	var mask []bool
	if err := json.Unmarshal([]byte(raw), &mask); err != nil {
		return nil, fmt.Errorf("dataplane: decode filter mask: %w", err)
	}
	return mask, nil
}

// DecodeJSONLToArrow streams JSONL directly into a zero-copy Arrow C Data
// Interface batch (and optional per-row validation errors when validate is true).
func (ct *CompiledType) DecodeJSONLToArrow(jsonl []byte, refuseUnknown, validate bool) (*ArrowBatch, []BatchErrorEntry, error) {
	if ct == nil || ct.ptr == nil {
		return nil, nil, errors.New("dataplane: compiled type is closed")
	}
	var refuse, valFlag C.int32_t
	if refuseUnknown {
		refuse = 1
	}
	if validate {
		valFlag = 1
	}
	batch := allocArrowBatch()
	var errsOut *C.char
	var errOut *C.char
	rc := C.ss_dp_type_decode_jsonl_to_arrow_c(
		ct.ptr,
		bytePtr(jsonl),
		C.size_t(len(jsonl)),
		refuse,
		valFlag,
		unsafe.Pointer(batch.array),
		unsafe.Pointer(batch.schema),
		&errsOut,
		&errOut,
	)
	runtime.KeepAlive(ct)
	runtime.KeepAlive(batch)
	runtime.KeepAlive(jsonl)
	if rc != 0 {
		batch.Close()
		return nil, nil, fmt.Errorf("dataplane: decode JSONL to Arrow: %s", takeCString(errOut))
	}
	var rowErrors []BatchErrorEntry
	if errsOut != nil {
		raw := takeCString(errsOut)
		if err := json.Unmarshal([]byte(raw), &rowErrors); err != nil {
			batch.Close()
			return nil, nil, fmt.Errorf("dataplane: decode row errors: %w", err)
		}
	}
	return batch, rowErrors, nil
}

// DecodeAndFilterJSONLToArrow decodes JSONL into Arrow, evaluates filter via
// Cranelift machine code, compacts matching rows, and returns the Arrow batch
// along with (matchedRows, totalRows).
func (ct *CompiledType) DecodeAndFilterJSONLToArrow(filter *CompiledFilter, jsonl []byte) (*ArrowBatch, int, int, error) {
	if ct == nil || ct.ptr == nil {
		return nil, 0, 0, errors.New("dataplane: compiled type is closed")
	}
	if filter == nil || filter.ptr == nil {
		return nil, 0, 0, errors.New("dataplane: compiled filter is closed")
	}
	batch := allocArrowBatch()
	var matched, total C.size_t
	var errOut *C.char
	rc := C.ss_dp_type_decode_and_filter_jsonl_to_arrow_c(
		ct.ptr,
		filter.ptr,
		bytePtr(jsonl),
		C.size_t(len(jsonl)),
		unsafe.Pointer(batch.array),
		unsafe.Pointer(batch.schema),
		&matched,
		&total,
		&errOut,
	)
	runtime.KeepAlive(ct)
	runtime.KeepAlive(filter)
	runtime.KeepAlive(batch)
	runtime.KeepAlive(jsonl)
	if rc != 0 {
		batch.Close()
		return nil, 0, 0, fmt.Errorf("dataplane: decode and filter JSONL: %s", takeCString(errOut))
	}
	return batch, int(matched), int(total), nil
}

// CompileExplodedPipelineIR compiles a single-pass exploded parent + child-table
// Arrow pipeline from Schema IR JSON and child table specifications.
func (e *Engine) CompileExplodedPipelineIR(schemaJSON []byte, typeName string, specs []ChildTableSpec) (*ExplodedPipeline, error) {
	if e == nil || e.ptr == nil {
		return nil, errors.New("dataplane: engine is closed")
	}
	specsJSON, err := json.Marshal(specs)
	if err != nil {
		return nil, fmt.Errorf("dataplane: marshal child specs: %w", err)
	}
	typeBytes := []byte(typeName)
	var errOut *C.char
	ptr := C.ss_dp_compile_exploded_pipeline_ir(
		e.ptr,
		bytePtr(schemaJSON),
		C.size_t(len(schemaJSON)),
		bytePtr(typeBytes),
		C.size_t(len(typeBytes)),
		bytePtr(specsJSON),
		C.size_t(len(specsJSON)),
		&errOut,
	)
	runtime.KeepAlive(e)
	runtime.KeepAlive(schemaJSON)
	runtime.KeepAlive(typeBytes)
	runtime.KeepAlive(specsJSON)
	if ptr == nil {
		return nil, fmt.Errorf("dataplane: compile exploded pipeline %q: %s", typeName, takeCString(errOut))
	}
	p := &ExplodedPipeline{ptr: ptr}
	runtime.SetFinalizer(p, (*ExplodedPipeline).Close)
	return p, nil
}

// Close releases the underlying exploded pipeline handle.
func (p *ExplodedPipeline) Close() {
	if p == nil || p.ptr == nil {
		return
	}
	C.ss_dp_exploded_pipeline_free(p.ptr)
	p.ptr = nil
}

// DecodeJSONL streams JSONL into an ExplodedBatchSet in one pass.
func (p *ExplodedPipeline) DecodeJSONL(jsonl []byte, refuseUnknown, validate bool) (*ExplodedBatchSet, error) {
	if p == nil || p.ptr == nil {
		return nil, errors.New("dataplane: exploded pipeline is closed")
	}
	var refuse, valFlag C.int32_t
	if refuseUnknown {
		refuse = 1
	}
	if validate {
		valFlag = 1
	}
	var errOut *C.char
	ptr := C.ss_dp_exploded_decode_jsonl(
		p.ptr,
		bytePtr(jsonl),
		C.size_t(len(jsonl)),
		refuse,
		valFlag,
		&errOut,
	)
	runtime.KeepAlive(p)
	runtime.KeepAlive(jsonl)
	if ptr == nil {
		return nil, fmt.Errorf("dataplane: exploded decode JSONL: %s", takeCString(errOut))
	}
	bs := &ExplodedBatchSet{ptr: ptr}
	runtime.SetFinalizer(bs, (*ExplodedBatchSet).Close)
	return bs, nil
}

// Close releases the underlying batch set handle.
func (s *ExplodedBatchSet) Close() {
	if s == nil || s.ptr == nil {
		return
	}
	C.ss_dp_batch_set_free(s.ptr)
	s.ptr = nil
}

// Info returns the row counts and validation errors for the exploded batch set.
func (s *ExplodedBatchSet) Info() (*ExplodedBatchInfo, error) {
	if s == nil || s.ptr == nil {
		return nil, errors.New("dataplane: batch set is closed")
	}
	var infoOut *C.char
	var errOut *C.char
	rc := C.ss_dp_batch_set_info_json(s.ptr, &infoOut, &errOut)
	runtime.KeepAlive(s)
	if rc != 0 {
		return nil, fmt.Errorf("dataplane: batch set info: %s", takeCString(errOut))
	}
	raw := takeCString(infoOut)
	var info ExplodedBatchInfo
	if err := json.Unmarshal([]byte(raw), &info); err != nil {
		return nil, fmt.Errorf("dataplane: decode batch set info: %w", err)
	}
	return &info, nil
}

// ExportParentArrow exports the parent Arrow RecordBatch zero-copy via C Data Interface.
func (s *ExplodedBatchSet) ExportParentArrow() (*ArrowBatch, error) {
	if s == nil || s.ptr == nil {
		return nil, errors.New("dataplane: batch set is closed")
	}
	batch := allocArrowBatch()
	var errOut *C.char
	rc := C.ss_dp_batch_set_export_parent_arrow_c(
		s.ptr,
		unsafe.Pointer(batch.array),
		unsafe.Pointer(batch.schema),
		&errOut,
	)
	runtime.KeepAlive(s)
	runtime.KeepAlive(batch)
	if rc != 0 {
		batch.Close()
		return nil, fmt.Errorf("dataplane: export parent Arrow: %s", takeCString(errOut))
	}
	return batch, nil
}

// ExportChildArrow exports a named child Arrow RecordBatch zero-copy via C Data Interface.
func (s *ExplodedBatchSet) ExportChildArrow(tableName string) (*ArrowBatch, error) {
	if s == nil || s.ptr == nil {
		return nil, errors.New("dataplane: batch set is closed")
	}
	nameBytes := []byte(tableName)
	batch := allocArrowBatch()
	var errOut *C.char
	rc := C.ss_dp_batch_set_export_child_arrow_c(
		s.ptr,
		bytePtr(nameBytes),
		C.size_t(len(nameBytes)),
		unsafe.Pointer(batch.array),
		unsafe.Pointer(batch.schema),
		&errOut,
	)
	runtime.KeepAlive(s)
	runtime.KeepAlive(batch)
	runtime.KeepAlive(nameBytes)
	if rc != 0 {
		batch.Close()
		return nil, fmt.Errorf("dataplane: export child Arrow %q: %s", tableName, takeCString(errOut))
	}
	return batch, nil
}
