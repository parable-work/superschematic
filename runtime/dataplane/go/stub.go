//go:build !dataplane_cgo

package dataplane

// Engine is a stub placeholder when built without `-tags dataplane_cgo`.
type Engine struct{}

// CompiledType is a stub placeholder when built without `-tags dataplane_cgo`.
type CompiledType struct{}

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
