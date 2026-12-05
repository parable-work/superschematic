package typegen

import "github.com/parable-work/superschematic/internal/generator/naming"

// applyGoKeys marks the fields and types the [go] keys of JSON scalars,
// decode state and JSON nulls change. At their defaults it marks nothing,
// and types.go is the core's.
//
//   - validate_json_scalars = "off" marks each field of a JSON-like scalar
//     (codegen.ScalarTraits.IsJSONLike) UncheckedJSONScalar and drops the
//     rules copied from its scalar: no validator of the scalar checks its
//     values. Only a JSON-object scalar's fields change, since the Go types
//     hand no other JSON-like scalar's values to a validator.
//   - decode_state_fields = "off" marks every type and field NoDecodeState.
//   - json_list_null_elements = "keep" marks each list of a scalar that holds
//     any JSON value (Generic.JSON) KeepsNullJSONElements.
//   - list_null_elements = "zero" marks each list ZeroesNullElements.
//   - optional_json_null = "absent" marks each field that keeps JSON null
//     (keepsJSONNull) ReadsJSONNullAsAbsent, which then keeps none.
//   - scalar_errors = "core" or "both" sets each field with scalar rules
//     ScalarErrors to that value.
func applyGoKeys(types []TypeInfo, keys naming.GoConfig) {
	for i := range types {
		types[i].NoDecodeState = !keys.WritesDecodeStateFields()
		for j := range types[i].Fields {
			field := &types[i].Fields[j]
			field.NoDecodeState = types[i].NoDecodeState
			if !keys.ValidatesJSONScalars() && field.IsScalar && !field.IsUnion && field.ScalarInfo != nil && field.ScalarInfo.Traits.IsJSONLike {
				field.UncheckedJSONScalar = true
				field.ScalarRules = nil
			}
			if keys.KeepsNullJSONListElements() && field.IsArray && !field.IsMap && field.IsScalar && !field.IsUnion &&
				field.ScalarInfo != nil && field.ScalarInfo.Traits.IsAnyJSON {
				field.KeepsNullJSONElements = true
			}
			if keys.ZeroesNullListElements() && field.IsArray && !field.IsMap {
				field.ZeroesNullElements = true
			}
			if keys.ReadsOptionalJSONNullAsAbsent() && keepsJSONNull(*field) {
				field.ReadsJSONNullAsAbsent = true
			}
			if keys.ReportsCoreScalarErrors() && len(field.ScalarRules) > 0 {
				field.ScalarErrors = keys.ScalarErrors
			}
		}
	}
}

// uncheckedJSONObjectField reports whether field holds values of a
// JSON-object scalar that go.validate_json_scalars = "off" leaves unchecked.
// Validate checks only that a required one holds a value: a list or a map
// that is not nil, or a single value that is not nil. A single value held
// as a Go struct (Geo.Location) is always present, since its zero value is
// a value.
func uncheckedJSONObjectField(field FieldInfo) bool {
	return field.UncheckedJSONScalar && isJSONObjectField(field)
}
