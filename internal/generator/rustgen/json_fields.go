package rustgen

import ir "github.com/parable-work/superschematic/ir"

// JSONFieldAdapter is the scalar crate's lossless Generic.JSON deserializer,
// as a path serde's deserialize_with accepts. It parses a value through
// serde_json's RawValue, so every number keeps the digits it was written
// with, and it handles a Value inside Option, Vec and HashMap.
func (o ModuleOutput) JSONFieldAdapter() string {
	return o.Naming.ScalarRustCrateIdent() + "::scalars::json_scalar::serde::deserialize"
}

// OptionalJSONFieldAdapter is the name of the function types.rs defines for
// an optional single Generic.JSON field (FieldInfo.KeepsJSONNull). It reads
// a present value, JSON null included, through JSONFieldAdapter as Some, so
// null stays apart from an absent field.
func (o ModuleOutput) OptionalJSONFieldAdapter() string {
	return "deserialize_optional_generic_json"
}

// hasOptionalJSONFields reports whether any field keeps JSON null.
func hasOptionalJSONFields(types []TypeInfo) bool {
	for _, typ := range types {
		for _, field := range append(append([]FieldInfo{}, typ.Fields...), typ.WireFields...) {
			if field.KeepsJSONNull {
				return true
			}
		}
	}
	return false
}

// readOptionalJSONNullAsAbsent makes each field that keeps JSON null read it
// as None (rust.optional_json_null = "absent"). The field then decodes
// through JSONFieldAdapter at its Option, as an optional list or map of
// Generic.JSON does, and a null there is None, which the field's
// skip_serializing_if leaves out on write. A variant field's wire field,
// which named OptionalJSONFieldAdapter, reads through JSONFieldAdapter too.
// No field keeps JSON null afterwards, so types.rs does not define
// OptionalJSONFieldAdapter.
func readOptionalJSONNullAsAbsent(types []TypeInfo) {
	for i := range types {
		for _, fields := range [][]FieldInfo{types[i].Fields, types[i].WireFields} {
			for j := range fields {
				if fields[j].KeepsJSONNull {
					fields[j].KeepsJSONNull = false
					fields[j].PreserveJSON = true
				}
			}
		}
	}
}

// containsGenericJSON reports whether the type, union or scalar named name
// reaches a Generic.JSON field, following member and field types through
// the schema and its dependencies (imported members and recursive types
// included). A union buffers its input before it picks a member, so a union
// that reaches Generic.JSON must read that buffer losslessly.
func containsGenericJSON(schema *ir.Schema, name string, dependencies map[string]*ir.Schema, seen map[string]bool) bool {
	if name == "Generic.JSON" {
		return true
	}
	owner := runtimeSymbolOwner(schema, name, dependencies, map[string]bool{})
	if owner == nil {
		return false
	}
	key := owner.Name + "/" + name
	if seen[key] {
		return false
	}
	seen[key] = true
	if def := owner.Types[name]; def != nil {
		for _, field := range def.Fields {
			if field != nil && containsGenericJSON(owner, field.TypeRef.Name, dependencies, seen) {
				return true
			}
		}
	}
	if def := owner.Unions[name]; def != nil {
		for _, member := range def.Types {
			if containsGenericJSON(owner, member, dependencies, seen) {
				return true
			}
		}
	}
	return false
}
