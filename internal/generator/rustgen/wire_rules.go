package rustgen

import "strings"

// The wire rules in the Rust types (ir.FieldDef.WriteNull, OmitEmpty and
// OrderedKeys): what serde writes for a field.
//
//   - @writeNull: the Option has no skip_serializing_if, so None is null.
//   - @omitEmpty: the required list or map has skip_serializing_if with
//     its type's is_empty; its serde default reads the absent key as empty.
//   - @orderedKeys: the map is a BTreeMap, whose keys serde writes in
//     order, where a HashMap's order is random.

// orderedMapType is the BTreeMap of a map field's HashMap.
func orderedMapType(rustType string) string {
	if rest, ok := strings.CutPrefix(rustType, "HashMap<"); ok {
		return "BTreeMap<" + rest
	}
	return rustType
}

// emptyCheckPath is the is_empty function of a required list or map field,
// for skip_serializing_if, such as "Vec::is_empty"; "" for any other type.
func emptyCheckPath(rustType string) string {
	for _, container := range []string{"Vec", "HashMap", "BTreeMap"} {
		if strings.HasPrefix(rustType, container+"<") {
			return container + "::is_empty"
		}
	}
	return ""
}

// mapUse reports which map types types.rs names: a HashMap for a map field
// with no @orderedKeys, and for the map an ordered Generic.JSON map is
// decoded into first; a BTreeMap for an @orderedKeys map; and whether one
// of those holds Generic.JSON values, which OrderedJSONMapAdapter decodes.
func mapUse(types []TypeInfo) (hashMap, bTreeMap, orderedJSON bool) {
	for _, typ := range types {
		for _, field := range append(append([]FieldInfo{}, typ.Fields...), typ.WireFields...) {
			switch {
			case !field.IsMap:
			case !field.OrderedKeys:
				hashMap = true
			default:
				bTreeMap = true
				if field.PreserveJSON {
					hashMap, orderedJSON = true, true
				}
			}
		}
	}
	return hashMap, bTreeMap, orderedJSON
}

// OrderedJSONMapAdapter is the name of the function types.rs defines for an
// @orderedKeys map of Generic.JSON values. The scalar crate's lossless
// adapter (JSONFieldAdapter) reads a HashMap and no BTreeMap, so the
// function decodes through it and then orders the keys.
func (o ModuleOutput) OrderedJSONMapAdapter() string {
	return "deserialize_ordered_generic_json"
}

// JSONFieldTrait is the trait of the containers the scalar crate's lossless
// Generic.JSON adapter reads.
func (o ModuleOutput) JSONFieldTrait() string {
	return o.Naming.ScalarRustCrateIdent() + "::scalars::json_scalar::serde::JsonField"
}
