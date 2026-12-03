//go:build !dataplane_cgo

package dataplane

// Engine is a stub placeholder when built without `-tags dataplane_cgo`.
type Engine struct{}

// CompiledType is a stub placeholder when built without `-tags dataplane_cgo`.
type CompiledType struct{}

// CompiledFilter is a stub placeholder when built without `-tags dataplane_cgo`.
type CompiledFilter struct{}

// ExplodedPipeline is a stub placeholder when built without `-tags dataplane_cgo`.
type ExplodedPipeline struct{}

// ExplodedBatchSet is a stub placeholder when built without `-tags dataplane_cgo`.
type ExplodedBatchSet struct{}

// ArrowBatch is a stub placeholder when built without `-tags dataplane_cgo`.
type ArrowBatch struct{}

// NewEngine returns ErrNotBuilt when compiled without `-tags dataplane_cgo`.
func NewEngine() (*Engine, error) {
	return nil, ErrNotBuilt
}

// Close is a no-op on the stub engine.
func (*Engine) Close() {}

// CompileIRJSON returns ErrNotBuilt when compiled without `-tags dataplane_cgo`.
func (*Engine) CompileIRJSON([]byte, string) (*CompiledType, error) {
	return nil, ErrNotBuilt
}

// CompileArrowJSON returns ErrNotBuilt when compiled without `-tags dataplane_cgo`.
func (*Engine) CompileArrowJSON([]byte, string) (*CompiledType, error) {
	return nil, ErrNotBuilt
}

// CompileFilterJSON returns ErrNotBuilt when compiled without `-tags dataplane_cgo`.
func (*Engine) CompileFilterJSON(*CompiledType, []byte) (*CompiledFilter, error) {
	return nil, ErrNotBuilt
}

// CompileExplodedPipelineIR returns ErrNotBuilt when compiled without `-tags dataplane_cgo`.
func (*Engine) CompileExplodedPipelineIR([]byte, string, []ChildTableSpec) (*ExplodedPipeline, error) {
	return nil, ErrNotBuilt
}

// Close is a no-op on the stub compiled type.
func (*CompiledType) Close() {}

// FieldCount returns 0 on the stub compiled type.
func (*CompiledType) FieldCount() int { return 0 }

// NestedDispatchCount returns 0 on the stub compiled type.
func (*CompiledType) NestedDispatchCount() int { return 0 }

// DispatchField always reports unknown on the stub compiled type.
func (*CompiledType) DispatchField([]byte) (int, bool) { return -1, false }

// ValidateJSON returns ErrNotBuilt when compiled without `-tags dataplane_cgo`.
func (*CompiledType) ValidateJSON([]byte, bool) (ValidationErrors, error) {
	return nil, ErrNotBuilt
}

// ValidateJSONLBatch returns ErrNotBuilt when compiled without `-tags dataplane_cgo`.
func (*CompiledType) ValidateJSONLBatch([]byte, bool) (*BatchSummary, error) {
	return nil, ErrNotBuilt
}

// DecodeJSONLToArrow returns ErrNotBuilt when compiled without `-tags dataplane_cgo`.
func (*CompiledType) DecodeJSONLToArrow([]byte, bool, bool) (*ArrowBatch, []BatchErrorEntry, error) {
	return nil, nil, ErrNotBuilt
}

// DecodeAndFilterJSONLToArrow returns ErrNotBuilt when compiled without `-tags dataplane_cgo`.
func (*CompiledType) DecodeAndFilterJSONLToArrow(*CompiledFilter, []byte) (*ArrowBatch, int, int, error) {
	return nil, 0, 0, ErrNotBuilt
}

// Close is a no-op on the stub compiled filter.
func (*CompiledFilter) Close() {}

// EvalJSONL returns ErrNotBuilt when compiled without `-tags dataplane_cgo`.
func (*CompiledFilter) EvalJSONL(*CompiledType, []byte) ([]bool, error) {
	return nil, ErrNotBuilt
}

// Close is a no-op on the stub exploded pipeline.
func (*ExplodedPipeline) Close() {}

// DecodeJSONL returns ErrNotBuilt when compiled without `-tags dataplane_cgo`.
func (*ExplodedPipeline) DecodeJSONL([]byte, bool, bool) (*ExplodedBatchSet, error) {
	return nil, ErrNotBuilt
}

// Close is a no-op on the stub batch set.
func (*ExplodedBatchSet) Close() {}

// Info returns ErrNotBuilt when compiled without `-tags dataplane_cgo`.
func (*ExplodedBatchSet) Info() (*ExplodedBatchInfo, error) { return nil, ErrNotBuilt }

// ExportParentArrow returns ErrNotBuilt when compiled without `-tags dataplane_cgo`.
func (*ExplodedBatchSet) ExportParentArrow() (*ArrowBatch, error) { return nil, ErrNotBuilt }

// ExportChildArrow returns ErrNotBuilt when compiled without `-tags dataplane_cgo`.
func (*ExplodedBatchSet) ExportChildArrow(string) (*ArrowBatch, error) { return nil, ErrNotBuilt }

// Close is a no-op on the stub Arrow batch.
func (*ArrowBatch) Close() {}

// NumRows returns 0 on the stub Arrow batch.
func (*ArrowBatch) NumRows() int64 { return 0 }

// NumColumns returns 0 on the stub Arrow batch.
func (*ArrowBatch) NumColumns() int64 { return 0 }

// ColumnNames returns nil on the stub Arrow batch.
func (*ArrowBatch) ColumnNames() []string { return nil }

// ColumnFormats returns nil on the stub Arrow batch.
func (*ArrowBatch) ColumnFormats() []string { return nil }

// Pointers returns (0, 0) on the stub Arrow batch.
func (*ArrowBatch) Pointers() (uintptr, uintptr) { return 0, 0 }

// DetachPointers returns (0, 0) on the stub Arrow batch.
func (*ArrowBatch) DetachPointers() (uintptr, uintptr) { return 0, 0 }
