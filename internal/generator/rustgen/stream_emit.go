package rustgen

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
)

// streamFieldKind classifies how a struct field is decoded and validated
// directly from JSON tokens in parse_<type>_bytes without allocating a
// serde_json::Value DOM.
type streamFieldKind int

const (
	streamNone streamFieldKind = iota
	streamString
	streamInt
	streamFloat
	streamBool
	streamEnum
	streamObject
)

// StreamFieldSpec holds the metadata needed to stream, validate, default-fill,
// and move a single struct field inside parse_<type>_bytes.
type StreamFieldSpec struct {
	WireName         string
	RustName         string
	Kind             streamFieldKind
	IsArray          bool
	IsMap            bool
	OrderedKeys      bool // BTreeMap when true, HashMap when false
	MapValOptional   bool // map values are Option<T>
	Optional         bool // Rust struct field is Option<...>
	KeepsNull        bool // Rust struct field is Option<Option<...>>, a null Some(None)
	Required         bool // schema field is required
	ElementRequired  bool // list/map element requiredness for scalar/enum
	OmitEmpty        bool // @omitEmpty required list or map: skip validation when absent
	InternalMetadata bool
	IsVersion        bool // _version defaults to 0 when absent
	DefaultJSON      string

	// Scalar / enum / nested object validation details.
	IsScalar            bool
	ScalarCheckFn       string // e.g. "scalars::validate_identity_name_str" / "_num"
	TypeMessage         string // exact type error message matching validate_<type>
	EmptyIsMissing      bool   // scalar treats "" as missing when required
	DecodeFromStr       bool   // true for string-backed newtype scalars (Uuid, DateTime, Decimal)
	ElemRustType        string // element Rust type (e.g. "String", "crate::scalars::IdentityUUID", "crate::enums::Status")
	EnumName            string // schema enum name for error message
	EnumRustPath        string // e.g. "crate::enums::Status" or "crate::types::Status"
	NestedMod           string // e.g. "stream_shipping_address" for local streamable object
	NestedValidateFn    string // e.g. "validate_shipping_address" for @strictJSON wrong-type parity
	NestedStrict        bool   // true when nested object type is @strictJSON
	NestedDenyUnknown   bool   // true when nested object type is @denyUnknownFields
	NestedAllowsUnknown bool   // true when nested object type is @allowUnknownFields
	RulesID             string // static &[rt::Rule] identifier, "" if none
}

// StreamTypeSpec describes a struct eligible for single-pass zero-DOM
// streaming validation + decode in parse_<type>_bytes.
type StreamTypeSpec struct {
	Name                string
	ModName             string
	ParseFn             string
	RustPath            string
	Strict              bool
	DenyUnknownFields   bool
	AllowsUnknownFields bool
	Fields              []StreamFieldSpec
}

// annotateStreamTypeSpecs computes StreamTypeSpec for every eligible
// TypeValidator in a fixed-point pass so structs referencing local nested
// structs (directly, in Vec<T>, or in HashMap/BTreeMap<String, T>) stream
// end-to-end without constructing a serde_json::Value DOM.
func annotateStreamTypeSpecs(
	types []TypeValidator,
	rustTypesByName map[string]*TypeInfo,
	scalars map[string]ScalarValidator,
	scalarRustTypes map[string]string,
	enums map[string]EnumValidator,
) {
	streamableByFn := make(map[string]*StreamTypeSpec, len(types))
	for {
		changed := false
		for i := range types {
			if types[i].Stream != nil {
				continue
			}
			spec := buildStreamTypeSpec(
				types[i],
				rustTypesByName[types[i].Name],
				scalars,
				scalarRustTypes,
				enums,
				streamableByFn,
			)
			if spec != nil {
				types[i].Stream = spec
				streamableByFn[types[i].Fn] = spec
				changed = true
			}
		}
		if !changed {
			break
		}
	}
}

// buildStreamTypeSpec inspects a TypeValidator paired with its generated Rust
// TypeInfo and returns a StreamTypeSpec when every field can be streamed
// directly without building a serde_json::Value DOM. Returning nil causes
// parse_<type>_bytes to fall back to serde_json::from_slice + parse_<type>.
func buildStreamTypeSpec(
	tv TypeValidator,
	rt *TypeInfo,
	scalars map[string]ScalarValidator,
	scalarRustTypes map[string]string,
	enums map[string]EnumValidator,
	streamableNested map[string]*StreamTypeSpec,
) *StreamTypeSpec {
	if rt == nil || rt.WireName != "" || len(rt.Fields) != len(tv.Fields) {
		return nil
	}
	// A @check judges the whole value, as JSON.
	if tv.ChecksID != "" {
		return nil
	}
	defaultsByName := make(map[string]string, len(tv.Defaults))
	for _, d := range tv.Defaults {
		defaultsByName[d.Name] = d.JSON
	}
	rustFieldsByName := make(map[string]FieldInfo, len(rt.Fields))
	for _, rf := range rt.Fields {
		rustFieldsByName[rf.Name] = rf
	}

	fields := make([]StreamFieldSpec, 0, len(tv.Fields))
	for _, fv := range tv.Fields {
		rf, ok := rustFieldsByName[fv.Name]
		if !ok {
			return nil
		}
		// Keep 2D grids, map-of-arrays, and Generic.JSON lossless fields on the DOM path.
		if fv.IsArrayOfArrays || (fv.IsMap && fv.IsArray) || rf.PreserveJSON || rf.KeepsJSONNull {
			return nil
		}
		// Dimensions rule applies only to Embedding.Vector; keep on DOM path.
		for _, rule := range fv.Rules {
			if strings.Contains(rule, "Rule::Dimensions") {
				return nil
			}
		}

		optional := strings.HasPrefix(rf.RustType, "Option<")
		innerType := unwrapOption(rf.RustType)
		if rf.KeepsNull {
			innerType = unwrapOption(innerType)
		}
		elemRustType := innerType
		mapValOptional := false
		if fv.IsMap {
			valType, ok := unwrapMapValue(innerType, rf.OrderedKeys)
			if !ok {
				return nil
			}
			if strings.HasPrefix(valType, "Option<") && strings.HasSuffix(valType, ">") {
				mapValOptional = true
				elemRustType = unwrapOption(valType)
			} else {
				elemRustType = valType
			}
		} else if fv.IsArray {
			if !strings.HasPrefix(innerType, "Vec<") || !strings.HasSuffix(innerType, ">") {
				return nil
			}
			elemRustType = innerType[len("Vec<") : len(innerType)-1]
		}

		spec := StreamFieldSpec{
			WireName:         fv.Name,
			RustName:         rf.RustName,
			IsArray:          fv.IsArray,
			IsMap:            fv.IsMap,
			OrderedKeys:      rf.OrderedKeys,
			MapValOptional:   mapValOptional,
			Optional:         optional,
			KeepsNull:        rf.KeepsNull,
			Required:         fv.Required,
			ElementRequired:  fv.ElementRequired,
			OmitEmpty:        fv.OmitEmpty,
			InternalMetadata: fv.InternalMetadata,
			IsVersion:        rf.IsVersion,
			DefaultJSON:      defaultsByName[fv.Name],
			ElemRustType:     elemRustType,
			RulesID:          fv.RulesID,
		}

		switch fv.Kind {
		case fieldPrimitive:
			switch fv.Primitive {
			case "expect_string":
				if elemRustType != "String" {
					return nil
				}
				spec.Kind = streamString
				spec.TypeMessage = "expected a string"
			case "expect_integer":
				if elemRustType != "i64" {
					return nil
				}
				spec.Kind = streamInt
				spec.TypeMessage = "expected an integer"
			case "expect_number":
				if elemRustType != "f64" {
					return nil
				}
				spec.Kind = streamFloat
				spec.TypeMessage = "expected a number"
			case "expect_boolean":
				if elemRustType != "bool" {
					return nil
				}
				spec.Kind = streamBool
				spec.TypeMessage = "expected a boolean"
			default:
				return nil
			}
		case fieldEnum:
			ev, ok := enums[fv.Check]
			if !ok {
				return nil
			}
			spec.Kind = streamEnum
			spec.TypeMessage = "expected a string"
			spec.EnumName = ev.Name
			spec.EnumRustPath = ev.RustPath
		case fieldScalar:
			sv, ok := scalars[fv.Check]
			if !ok || sv.CoreNormalize {
				return nil
			}
			baseRust := scalarRustTypes[sv.Canonical]
			switch {
			case sv.HasStrCheck():
				// Only stream string scalars backed by String or string-deserializable
				// superscalar types (Uuid, DateTime, Decimal).
				switch {
				case baseRust == "String":
					spec.DecodeFromStr = false
				case strings.HasSuffix(baseRust, "::Uuid") ||
					strings.HasSuffix(baseRust, "::DateTime") ||
					strings.HasSuffix(baseRust, "::Decimal"):
					spec.DecodeFromStr = true
				default:
					return nil
				}
				spec.Kind = streamString
				spec.IsScalar = true
				spec.ScalarCheckFn = "scalars::" + sv.Fn + "_str"
				spec.TypeMessage = sv.TypeMessage
				spec.EmptyIsMissing = sv.EmptyIsMissing
				spec.ElemRustType = baseRust
			case sv.HasNumCheck() && sv.IsInteger:
				if baseRust != "i64" && baseRust != "f64" {
					return nil
				}
				spec.Kind = streamInt
				spec.IsScalar = true
				spec.ScalarCheckFn = "scalars::" + sv.Fn + "_num"
				spec.TypeMessage = sv.TypeMessage
				spec.ElemRustType = baseRust
			case sv.HasNumCheck() && !sv.IsInteger:
				if baseRust != "f64" {
					return nil
				}
				spec.Kind = streamFloat
				spec.IsScalar = true
				spec.ScalarCheckFn = "scalars::" + sv.Fn + "_num"
				spec.TypeMessage = sv.TypeMessage
			default:
				return nil
			}
		case fieldObject:
			nested, ok := streamableNested[fv.Nested]
			if !ok || elemRustType != nested.Name {
				return nil
			}
			spec.Kind = streamObject
			spec.NestedMod = nested.ModName
			spec.NestedValidateFn = fv.Nested
			spec.NestedStrict = nested.Strict
			spec.NestedDenyUnknown = nested.DenyUnknownFields
			spec.NestedAllowsUnknown = nested.AllowsUnknownFields
		default:
			return nil
		}

		fields = append(fields, spec)
	}

	return &StreamTypeSpec{
		Name:                tv.Name,
		ModName:             "stream_" + codegen.ToSnakeCase(tv.Name),
		ParseFn:             tv.ParseFn,
		RustPath:            tv.RustPath,
		Strict:              tv.Strict,
		DenyUnknownFields:   rt.DenyUnknownFields,
		AllowsUnknownFields: tv.AllowsUnknownFields,
		Fields:              fields,
	}
}

func unwrapOption(t string) string {
	if strings.HasPrefix(t, "Option<") && strings.HasSuffix(t, ">") {
		return t[len("Option<") : len(t)-1]
	}
	return t
}

func unwrapMapValue(t string, ordered bool) (string, bool) {
	prefix := "HashMap<String, "
	if ordered {
		prefix = "BTreeMap<String, "
	}
	if !strings.HasPrefix(t, prefix) || !strings.HasSuffix(t, ">") {
		return "", false
	}
	return t[len(prefix) : len(t)-1], true
}

// emitParseBytes emits parse_<type>_bytes (and its reusable private streaming
// module when eligible) for one TypeValidator.
func emitParseBytes(tv TypeValidator) string {
	if tv.Stream == nil {
		return emitFallbackParseBytes(tv.Name, tv.ParseFn, tv.RustPath)
	}
	return emitStreamingParseBytes(*tv.Stream)
}

func emitFallbackParseBytes(name, parseFn, rustPath string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "/// Parses raw JSON bytes as `%s`.\n", name)
	fmt.Fprintf(&b, "pub fn %s_bytes(bytes: &[u8], unknown_fields: rt::UnknownFields) -> Result<%s, rt::ParseError> {\n", parseFn, rustPath)
	b.WriteString("    let value: Value = serde_json::from_slice(bytes).map_err(rt::ParseError::Decode)?;\n")
	fmt.Fprintf(&b, "    %s(value, unknown_fields)\n", parseFn)
	b.WriteString("}")
	return b.String()
}

func emitStreamingParseBytes(s StreamTypeSpec) string {
	var b strings.Builder

	hasDefaults := false
	for _, f := range s.Fields {
		if f.DefaultJSON != "" {
			hasDefaults = true
			break
		}
	}

	// 1. Private composable streaming module usable both at top level and by
	//    parent structs holding this type inline, in Vec<T>, or in maps.
	fmt.Fprintf(&b, "mod %s {\n", s.ModName)
	b.WriteString("    use super::*;\n\n")

	b.WriteString("    #[derive(Default)]\n")
	b.WriteString("    pub(super) struct Raw {\n")
	for i, f := range s.Fields {
		fmt.Fprintf(&b, "        pub(super) f_%d: %s,\n", i, slotValType(f))
	}
	if !s.AllowsUnknownFields {
		b.WriteString("        pub(super) unknown: Vec<String>,\n")
	}
	b.WriteString("    }\n\n")

	b.WriteString("    #[derive(Clone, Copy)]\n")
	if s.AllowsUnknownFields {
		b.WriteString("    pub(super) struct Slot;\n")
	} else {
		b.WriteString("    pub(super) struct Slot {\n")
		b.WriteString("        pub(super) track_unknown: bool,\n")
		b.WriteString("    }\n")
	}
	b.WriteString("    impl<'de> serde::de::DeserializeSeed<'de> for Slot {\n")
	b.WriteString("        type Value = rt::stream::ObjectVal<Raw>;\n")
	b.WriteString("        fn deserialize<D: serde::Deserializer<'de>>(self, deserializer: D) -> Result<Self::Value, D::Error> {\n")
	b.WriteString("            struct V(Slot);\n")
	b.WriteString("            impl<'de> serde::de::Visitor<'de> for V {\n")
	b.WriteString("                type Value = rt::stream::ObjectVal<Raw>;\n")
	b.WriteString("                fn expecting(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {\n")
	b.WriteString("                    formatter.write_str(\"a JSON value\")\n")
	b.WriteString("                }\n")
	b.WriteString("                fn visit_unit<E: serde::de::Error>(self) -> Result<Self::Value, E> { Ok(rt::stream::ObjectVal::Null) }\n")
	b.WriteString("                fn visit_none<E: serde::de::Error>(self) -> Result<Self::Value, E> { Ok(rt::stream::ObjectVal::Null) }\n")
	b.WriteString("                fn visit_bool<E: serde::de::Error>(self, _: bool) -> Result<Self::Value, E> { Ok(rt::stream::ObjectVal::WrongType) }\n")
	b.WriteString("                fn visit_i64<E: serde::de::Error>(self, _: i64) -> Result<Self::Value, E> { Ok(rt::stream::ObjectVal::WrongType) }\n")
	b.WriteString("                fn visit_u64<E: serde::de::Error>(self, _: u64) -> Result<Self::Value, E> { Ok(rt::stream::ObjectVal::WrongType) }\n")
	b.WriteString("                fn visit_f64<E: serde::de::Error>(self, _: f64) -> Result<Self::Value, E> { Ok(rt::stream::ObjectVal::WrongType) }\n")
	b.WriteString("                fn visit_str<E: serde::de::Error>(self, _: &str) -> Result<Self::Value, E> { Ok(rt::stream::ObjectVal::WrongType) }\n")
	b.WriteString("                fn visit_seq<A: serde::de::SeqAccess<'de>>(self, seq: A) -> Result<Self::Value, A::Error> {\n")
	b.WriteString("                    rt::stream::drain_seq(seq)?;\n")
	b.WriteString("                    Ok(rt::stream::ObjectVal::WrongType)\n")
	b.WriteString("                }\n")
	b.WriteString("                #[allow(clippy::too_many_lines)]\n")
	b.WriteString("                fn visit_map<A: serde::de::MapAccess<'de>>(self, mut map: A) -> Result<Self::Value, A::Error> {\n")
	if len(s.Fields) > 0 || !s.AllowsUnknownFields {
		b.WriteString("                    let mut raw = Raw::default();\n")
	} else {
		b.WriteString("                    let raw = Raw::default();\n")
	}
	b.WriteString("                    while let Some(key) = map.next_key::<rt::stream::BorrowedStr<'de>>()? {\n")
	if len(s.Fields) > 0 {
		b.WriteString("                        match key.as_str() {\n")
		for i, f := range s.Fields {
			fmt.Fprintf(&b, "                            %s => raw.f_%d = map.next_value_seed(%s)?,\n", rustutil.Quote(f.WireName), i, slotSeedExpr(f))
		}
		b.WriteString("                            _ => {\n")
		if !s.AllowsUnknownFields {
			b.WriteString("                                if self.0.track_unknown {\n")
			b.WriteString("                                    rt::stream::record_unknown(&mut raw.unknown, key);\n")
			b.WriteString("                                }\n")
		}
		b.WriteString("                                let _ = map.next_value::<serde::de::IgnoredAny>()?;\n")
		b.WriteString("                            }\n")
		b.WriteString("                        }\n")
	} else {
		if !s.AllowsUnknownFields {
			b.WriteString("                        if self.0.track_unknown {\n")
			b.WriteString("                            rt::stream::record_unknown(&mut raw.unknown, key);\n")
			b.WriteString("                        }\n")
		} else {
			b.WriteString("                        let _ = key;\n")
		}
		b.WriteString("                        let _ = map.next_value::<serde::de::IgnoredAny>()?;\n")
	}
	b.WriteString("                    }\n")
	b.WriteString("                    Ok(rt::stream::ObjectVal::Object(raw))\n")
	b.WriteString("                }\n")
	b.WriteString("            }\n")
	b.WriteString("            deserializer.deserialize_any(V(self))\n")
	b.WriteString("        }\n")
	b.WriteString("    }\n\n")

	// check_raw(&Raw) -> ValidationErrors
	needsErrors := s.Strict || len(s.Fields) > 0
	b.WriteString("    #[allow(clippy::too_many_lines)]\n")
	if needsErrors {
		b.WriteString("    pub(super) fn check_raw(raw: &Raw) -> ValidationErrors {\n")
		b.WriteString("        let mut errors = ValidationErrors::new();\n")
	} else {
		b.WriteString("    pub(super) fn check_raw(_raw: &Raw) -> ValidationErrors {\n")
		b.WriteString("        let errors = ValidationErrors::new();\n")
	}
	if s.Strict && !s.AllowsUnknownFields {
		b.WriteString("        for key in &raw.unknown {\n")
		b.WriteString("            errors.add(key.as_str(), \"unknown\", \"unknown field\");\n")
		b.WriteString("        }\n")
	}
	for i, f := range s.Fields {
		emitStreamFieldValidation(&b, i, f, s.Strict)
	}
	b.WriteString("        errors\n")
	b.WriteString("    }\n\n")

	// extract(Raw, fill_defaults: bool) -> Result<RustPath, rt::ParseError>
	b.WriteString("    #[allow(clippy::too_many_lines)]\n")
	if len(s.Fields) == 0 && (!s.DenyUnknownFields || s.AllowsUnknownFields) {
		fmt.Fprintf(&b, "    pub(super) fn extract(_raw: Raw, _fill_defaults: bool) -> Result<%s, rt::ParseError> {\n", s.RustPath)
		fmt.Fprintf(&b, "        Ok(%s {})\n", s.RustPath)
	} else {
		rawParam := "raw: Raw"
		fillParam := "_fill_defaults: bool"
		if hasDefaults {
			rawParam = "mut raw: Raw"
			fillParam = "fill_defaults: bool"
		}
		fmt.Fprintf(&b, "    pub(super) fn extract(%s, %s) -> Result<%s, rt::ParseError> {\n", rawParam, fillParam, s.RustPath)
		if s.DenyUnknownFields && !s.AllowsUnknownFields {
			b.WriteString("        if let Some(first) = raw.unknown.first() {\n")
			b.WriteString("            return Err(rt::ParseError::Decode(<serde_json::Error as serde::de::Error>::unknown_field(first, &[])));\n")
			b.WriteString("        }\n")
		}
		for i, f := range s.Fields {
			if f.DefaultJSON == "" {
				continue
			}
			fmt.Fprintf(&b, "        if fill_defaults && raw.f_%d.is_absent() {\n", i)
			fmt.Fprintf(&b, "            if let Ok(def_val) = serde::de::DeserializeSeed::deserialize(%s, &mut serde_json::Deserializer::from_str(%s)) {\n", slotSeedExpr(f), rustutil.Quote(f.DefaultJSON))
			fmt.Fprintf(&b, "                raw.f_%d = def_val;\n", i)
			b.WriteString("            }\n")
			b.WriteString("        }\n")
		}
		if len(s.Fields) == 0 {
			fmt.Fprintf(&b, "        Ok(%s {})\n", s.RustPath)
		} else {
			fmt.Fprintf(&b, "        Ok(%s {\n", s.RustPath)
			for i, f := range s.Fields {
				fmt.Fprintf(&b, "            %s: %s,\n", f.RustName, emitStreamFieldExtract(i, f))
			}
			b.WriteString("        })\n")
		}
	}
	b.WriteString("    }\n")
	b.WriteString("}\n\n")

	// 2. Public parse_<type>_bytes entrypoint.
	fmt.Fprintf(&b, "/// Parses raw JSON bytes as `%s` in a single streaming pass without\n", s.Name)
	b.WriteString("/// building an intermediate `serde_json::Value` DOM.\n")
	unknownArg := "unknown_fields"
	if s.AllowsUnknownFields {
		unknownArg = "_unknown_fields"
	}
	fmt.Fprintf(&b, "pub fn %s_bytes(bytes: &[u8], %s: rt::UnknownFields) -> Result<%s, rt::ParseError> {\n", s.ParseFn, unknownArg, s.RustPath)

	rawMut := ""
	if hasDefaults {
		rawMut = "mut "
	}
	if s.AllowsUnknownFields {
		fmt.Fprintf(&b, "    let %sraw = rt::stream::parse_object_seed(bytes, %s::Slot)?;\n", rawMut, s.ModName)
	} else {
		if s.Strict || s.DenyUnknownFields {
			b.WriteString("    let track_unknown = true;\n")
		} else {
			b.WriteString("    let track_unknown = unknown_fields == rt::UnknownFields::Refuse;\n")
		}
		fmt.Fprintf(&b, "    let %sraw = rt::stream::parse_object_seed(bytes, %s::Slot { track_unknown })?;\n", rawMut, s.ModName)
	}

	// Fill top-level @default values before validation (matching fill_default semantics).
	for i, f := range s.Fields {
		if f.DefaultJSON == "" {
			continue
		}
		cond := fmt.Sprintf("raw.f_%d.is_absent()", i)
		if !s.Strict {
			cond = fmt.Sprintf("raw.f_%d.is_absent_or_null()", i)
		}
		fmt.Fprintf(&b, "    if %s {\n", cond)
		fmt.Fprintf(&b, "        if let Ok(def_val) = serde::de::DeserializeSeed::deserialize(%s, &mut serde_json::Deserializer::from_str(%s)) {\n", slotSeedExpr(f), rustutil.Quote(f.DefaultJSON))
		fmt.Fprintf(&b, "            raw.f_%d = def_val;\n", i)
		b.WriteString("        }\n")
		b.WriteString("    }\n")
	}

	// Enforce UnknownFields::Refuse before validation (matching prepare_<type>).
	if !s.AllowsUnknownFields {
		b.WriteString("    if unknown_fields == rt::UnknownFields::Refuse && !raw.unknown.is_empty() {\n")
		b.WriteString("        let mut unknown = raw.unknown;\n")
		b.WriteString("        rt::stream::finalize_unknown(&mut unknown);\n")
		b.WriteString("        return Err(rt::ParseError::UnknownFields(unknown));\n")
		b.WriteString("    }\n")
	}

	fmt.Fprintf(&b, "    let errors = %s::check_raw(&raw);\n", s.ModName)
	b.WriteString("    if !errors.is_empty() {\n")
	b.WriteString("        return Err(rt::ParseError::Invalid(errors));\n")
	b.WriteString("    }\n")
	fmt.Fprintf(&b, "    %s::extract(raw, false)\n", s.ModName)
	b.WriteString("}")
	return b.String()
}

func slotValType(f StreamFieldSpec) string {
	elem := elemSlotValType(f)
	if f.IsMap {
		return "rt::stream::MapVal<" + elem + ">"
	}
	if f.IsArray {
		return "rt::stream::ListVal<" + elem + ">"
	}
	return elem
}

func elemSlotValType(f StreamFieldSpec) string {
	switch f.Kind {
	case streamString:
		return "rt::stream::StringVal"
	case streamInt:
		return "rt::stream::IntVal"
	case streamFloat:
		return "rt::stream::FloatVal"
	case streamBool:
		return "rt::stream::BoolVal"
	case streamEnum:
		return "rt::stream::EnumVal<" + f.EnumRustPath + ">"
	case streamObject:
		return "rt::stream::ObjectVal<" + f.NestedMod + "::Raw>"
	default:
		return ""
	}
}

func slotSeedExpr(f StreamFieldSpec) string {
	elem := elemSlotSeedExpr(f)
	if f.IsMap {
		return "rt::stream::MapSlot(" + elem + ")"
	}
	if f.IsArray {
		return "rt::stream::ListSlot(" + elem + ")"
	}
	return elem
}

func elemSlotSeedExpr(f StreamFieldSpec) string {
	switch f.Kind {
	case streamString:
		return "rt::stream::StringSlot"
	case streamInt:
		return "rt::stream::IntSlot"
	case streamFloat:
		return "rt::stream::FloatSlot"
	case streamBool:
		return "rt::stream::BoolSlot"
	case streamEnum:
		return fmt.Sprintf("rt::stream::EnumSlot::new(|s| %s::ALL.iter().copied().find(|m| m.as_str() == s))", f.EnumRustPath)
	case streamObject:
		if f.NestedAllowsUnknown {
			return f.NestedMod + "::Slot"
		}
		if f.NestedStrict || f.NestedDenyUnknown {
			return fmt.Sprintf("%s::Slot { track_unknown: true }", f.NestedMod)
		}
		return fmt.Sprintf("%s::Slot { track_unknown: false }", f.NestedMod)
	default:
		return ""
	}
}

func emitStreamFieldValidation(b *strings.Builder, idx int, f StreamFieldSpec, parentStrict bool) {
	name := rustutil.Quote(f.WireName)
	fieldRef := fmt.Sprintf("raw.f_%d", idx)
	indent := "        "
	if f.OmitEmpty {
		fmt.Fprintf(b, "        if !%s.is_absent() {\n", fieldRef)
		indent = "            "
	}

	if f.IsMap {
		emitMapFieldValidation(b, indent, fieldRef, name, f, parentStrict)
	} else if f.IsArray {
		emitArrayFieldValidation(b, indent, fieldRef, name, f, parentStrict)
	} else {
		emitSingleFieldValidation(b, indent, fieldRef, name, f, parentStrict)
	}

	if f.OmitEmpty {
		b.WriteString("        }\n")
	}
}

func emitSingleFieldValidation(b *strings.Builder, indent, fieldRef, name string, f StreamFieldSpec, parentStrict bool) {
	if f.Kind == streamObject {
		fmt.Fprintf(b, "%smatch &%s {\n", indent, fieldRef)
		if f.Required && !f.InternalMetadata {
			fmt.Fprintf(b, "%s    rt::stream::ObjectVal::Absent | rt::stream::ObjectVal::Null => errors.push(%s, ValidationError::required()),\n", indent, name)
		} else {
			fmt.Fprintf(b, "%s    rt::stream::ObjectVal::Absent | rt::stream::ObjectVal::Null => {},\n", indent)
		}
		if parentStrict {
			fmt.Fprintf(b, "%s    rt::stream::ObjectVal::WrongType => errors.set_result(%s, rt::require_object(Some(&Value::Bool(false)), super::%s)),\n", indent, name, f.NestedValidateFn)
			fmt.Fprintf(b, "%s    rt::stream::ObjectVal::Object(nested) => errors.set_result(%s, rt::stream::require_object_errors(%s::check_raw(nested))),\n", indent, name, f.NestedMod)
		} else {
			fmt.Fprintf(b, "%s    rt::stream::ObjectVal::WrongType => errors.add(%s, \"type\", \"expected an object\"),\n", indent, name)
			fmt.Fprintf(b, "%s    rt::stream::ObjectVal::Object(nested) => errors.nest(%s, %s::check_raw(nested)),\n", indent, name, f.NestedMod)
		}
		fmt.Fprintf(b, "%s}\n", indent)
		return
	}

	emitElemValidation(b, indent, f, "&"+fieldRef, name, f.Required && !f.InternalMetadata, false)
	if f.RulesID != "" {
		emitElemRuleCheck(b, indent, f, "&"+fieldRef, name)
	}
}

func emitArrayFieldValidation(b *strings.Builder, indent, fieldRef, name string, f StreamFieldSpec, parentStrict bool) {
	fmt.Fprintf(b, "%smatch &%s {\n", indent, fieldRef)
	fmt.Fprintf(b, "%s    rt::stream::ListVal::WrongType => errors.add(%s, \"type\", \"expected an array\"),\n", indent, name)
	if f.Required && !f.InternalMetadata {
		fmt.Fprintf(b, "%s    rt::stream::ListVal::Absent | rt::stream::ListVal::Null => errors.push(%s, ValidationError::required()),\n", indent, name)
	} else {
		fmt.Fprintf(b, "%s    rt::stream::ListVal::Absent | rt::stream::ListVal::Null => {}\n", indent)
	}
	fmt.Fprintf(b, "%s    rt::stream::ListVal::Items(items) => {\n", indent)
	fmt.Fprintf(b, "%s        for (index, item) in items.iter().enumerate() {\n", indent)
	fmt.Fprintf(b, "%s            let path = rt::index_path(%s, index);\n", indent, name)
	if f.Kind == streamObject {
		emitNestedObjectElemValidation(b, indent+"            ", f, "item", "path", parentStrict)
	} else {
		emitElemValidation(b, indent+"            ", f, "item", "path", f.ElementRequired, true)
	}
	fmt.Fprintf(b, "%s        }\n", indent)
	if f.RulesID != "" {
		fmt.Fprintf(b, "%s        rt::check_list_rules(&mut errors, %s, items.len(), %s);\n", indent, name, f.RulesID)
		if f.Kind != streamObject {
			fmt.Fprintf(b, "%s        for (index, item) in items.iter().enumerate() {\n", indent)
			emitElemRuleCheck(b, indent+"            ", f, "item", fmt.Sprintf("&rt::index_path(%s, index)", name))
			fmt.Fprintf(b, "%s        }\n", indent)
		}
	}
	// require_elements: null list element is always `required`.
	fmt.Fprintf(b, "%s        for (index, item) in items.iter().enumerate() {\n", indent)
	fmt.Fprintf(b, "%s            if item.is_null() {\n", indent)
	fmt.Fprintf(b, "%s                errors.set(rt::index_path(%s, index), vec![ValidationError::required()]);\n", indent, name)
	fmt.Fprintf(b, "%s            }\n", indent)
	fmt.Fprintf(b, "%s        }\n", indent)
	fmt.Fprintf(b, "%s    }\n", indent)
	fmt.Fprintf(b, "%s}\n", indent)
}

func emitMapFieldValidation(b *strings.Builder, indent, fieldRef, name string, f StreamFieldSpec, parentStrict bool) {
	fmt.Fprintf(b, "%smatch &%s {\n", indent, fieldRef)
	if f.IsScalar || f.Kind == streamEnum {
		if f.Required {
			fmt.Fprintf(b, "%s    rt::stream::MapVal::Absent | rt::stream::MapVal::Null | rt::stream::MapVal::WrongType => errors.push(%s, ValidationError::required()),\n", indent, name)
		} else {
			fmt.Fprintf(b, "%s    rt::stream::MapVal::Absent | rt::stream::MapVal::Null | rt::stream::MapVal::WrongType => {},\n", indent)
		}
	} else if f.Kind == streamObject && parentStrict {
		if f.Required && !f.InternalMetadata {
			fmt.Fprintf(b, "%s    rt::stream::MapVal::Absent | rt::stream::MapVal::Null => errors.push(%s, ValidationError::required()),\n", indent, name)
		} else {
			fmt.Fprintf(b, "%s    rt::stream::MapVal::Absent | rt::stream::MapVal::Null => {},\n", indent)
		}
		fmt.Fprintf(b, "%s    rt::stream::MapVal::WrongType => errors.add(%s, \"object\", \"expected a map\"),\n", indent, name)
	} else {
		if f.Required && !f.InternalMetadata {
			fmt.Fprintf(b, "%s    rt::stream::MapVal::Absent | rt::stream::MapVal::Null => errors.push(%s, ValidationError::required()),\n", indent, name)
		} else {
			fmt.Fprintf(b, "%s    rt::stream::MapVal::Absent | rt::stream::MapVal::Null => {},\n", indent)
		}
		if f.RulesID != "" && f.Required {
			fmt.Fprintf(b, "%s    rt::stream::MapVal::WrongType => errors.push(%s, ValidationError::required()),\n", indent, name)
		} else {
			fmt.Fprintf(b, "%s    rt::stream::MapVal::WrongType => {},\n", indent)
		}
	}
	fmt.Fprintf(b, "%s    rt::stream::MapVal::Entries(entries) => {\n", indent)
	fmt.Fprintf(b, "%s        for (key, entry) in entries {\n", indent)
	fmt.Fprintf(b, "%s            let path = rt::key_path(%s, key);\n", indent, name)
	if f.Kind == streamObject {
		emitNestedObjectElemValidation(b, indent+"            ", f, "entry", "path", parentStrict)
	} else {
		emitElemValidation(b, indent+"            ", f, "entry", "path", f.ElementRequired, true)
	}
	fmt.Fprintf(b, "%s        }\n", indent)
	if f.RulesID != "" {
		fmt.Fprintf(b, "%s        rt::check_list_rules(&mut errors, %s, entries.len(), %s);\n", indent, name, f.RulesID)
		if f.Kind != streamObject {
			fmt.Fprintf(b, "%s        for (key, entry) in entries {\n", indent)
			emitElemRuleCheck(b, indent+"            ", f, "entry", fmt.Sprintf("&rt::key_path(%s, key)", name))
			fmt.Fprintf(b, "%s        }\n", indent)
		}
	}
	fmt.Fprintf(b, "%s    }\n", indent)
	fmt.Fprintf(b, "%s}\n", indent)
}

func emitNestedObjectElemValidation(b *strings.Builder, indent string, f StreamFieldSpec, expr, pathExpr string, parentStrict bool) {
	fmt.Fprintf(b, "%smatch %s {\n", indent, expr)
	if parentStrict {
		fmt.Fprintf(b, "%s    rt::stream::ObjectVal::Absent | rt::stream::ObjectVal::Null => errors.set(%s, vec![ValidationError::required()]),\n", indent, pathExpr)
		fmt.Fprintf(b, "%s    rt::stream::ObjectVal::WrongType => errors.set_result(%s, rt::require_object(Some(&Value::Bool(false)), super::%s)),\n", indent, pathExpr, f.NestedValidateFn)
		fmt.Fprintf(b, "%s    rt::stream::ObjectVal::Object(nested) => errors.set_result(%s, rt::stream::require_object_errors(%s::check_raw(nested))),\n", indent, pathExpr, f.NestedMod)
	} else {
		fmt.Fprintf(b, "%s    rt::stream::ObjectVal::Absent | rt::stream::ObjectVal::Null => {},\n", indent)
		fmt.Fprintf(b, "%s    rt::stream::ObjectVal::WrongType => errors.add(%s, \"type\", \"expected an object\"),\n", indent, pathExpr)
		fmt.Fprintf(b, "%s    rt::stream::ObjectVal::Object(nested) => errors.nest(%s, %s::check_raw(nested)),\n", indent, pathExpr, f.NestedMod)
	}
	fmt.Fprintf(b, "%s}\n", indent)
}

func emitElemValidation(b *strings.Builder, indent string, f StreamFieldSpec, expr, pathExpr string, required, isContainerElem bool) {
	typeMsg := rustutil.Quote(f.TypeMessage)
	// Scalar and enum validators use `errors.set` / `errors.set_result` matching validators.tmpl.
	if f.IsScalar || f.Kind == streamEnum {
		fmt.Fprintf(b, "%smatch %s {\n", indent, expr)
		if required {
			fmt.Fprintf(b, "%s    %s::Absent | %s::Null => errors.set(%s, vec![ValidationError::required()]),\n", indent, elemSlotValEnum(f), elemSlotValEnum(f), pathExpr)
		} else {
			fmt.Fprintf(b, "%s    %s::Absent | %s::Null => {}\n", indent, elemSlotValEnum(f), elemSlotValEnum(f))
		}
		fmt.Fprintf(b, "%s    %s::WrongType => errors.set(%s, vec![ValidationError::new(\"type\", %s)]),\n", indent, elemSlotValEnum(f), pathExpr, typeMsg)
		switch f.Kind {
		case streamString:
			if required && f.EmptyIsMissing {
				fmt.Fprintf(b, "%s    rt::stream::StringVal::Value(text) if text.is_empty() => errors.set(%s, vec![ValidationError::required()]),\n", indent, pathExpr)
			}
			fmt.Fprintf(b, "%s    rt::stream::StringVal::Value(text) => errors.set_result(%s, %s(text)),\n", indent, pathExpr, f.ScalarCheckFn)
		case streamInt:
			fmt.Fprintf(b, "%s    rt::stream::IntVal::Int(n) => errors.set_result(%s, %s(*n as f64)),\n", indent, pathExpr, f.ScalarCheckFn)
			fmt.Fprintf(b, "%s    rt::stream::IntVal::DecodeFail(n) => errors.set_result(%s, %s(*n)),\n", indent, pathExpr, f.ScalarCheckFn)
		case streamFloat:
			fmt.Fprintf(b, "%s    rt::stream::FloatVal::Value(n) => errors.set_result(%s, %s(*n)),\n", indent, pathExpr, f.ScalarCheckFn)
		case streamEnum:
			enumMsg := rustutil.Quote("must be a valid " + f.EnumName + " value")
			fmt.Fprintf(b, "%s    rt::stream::EnumVal::InvalidEnum => errors.set(%s, vec![ValidationError::new(\"enum\", %s)]),\n", indent, pathExpr, enumMsg)
			fmt.Fprintf(b, "%s    rt::stream::EnumVal::Value(_) => {}\n", indent)
		}
		fmt.Fprintf(b, "%s}\n", indent)
		return
	}

	// Primitive validation (expect_string / expect_integer / expect_number / expect_boolean).
	enumName := elemSlotValEnum(f)
	if required && !isContainerElem {
		fmt.Fprintf(b, "%smatch %s {\n", indent, expr)
		fmt.Fprintf(b, "%s    %s::Absent | %s::Null => errors.push(%s, ValidationError::required()),\n", indent, enumName, enumName, pathExpr)
		fmt.Fprintf(b, "%s    %s::WrongType => errors.add(%s, \"type\", %s),\n", indent, enumName, pathExpr, typeMsg)
		fmt.Fprintf(b, "%s    _ => {}\n", indent)
		fmt.Fprintf(b, "%s}\n", indent)
	} else {
		fmt.Fprintf(b, "%sif matches!(%s, %s::WrongType) {\n", indent, expr, enumName)
		fmt.Fprintf(b, "%s    errors.add(%s, \"type\", %s);\n", indent, pathExpr, typeMsg)
		fmt.Fprintf(b, "%s}\n", indent)
	}
}

func emitElemRuleCheck(b *strings.Builder, indent string, f StreamFieldSpec, expr, pathExpr string) {
	switch f.Kind {
	case streamString:
		fmt.Fprintf(b, "%sif let rt::stream::StringVal::Value(text) = %s {\n", indent, expr)
		fmt.Fprintf(b, "%s    rt::stream::check_str_rules(&mut errors, %s, text, %s);\n", indent, pathExpr, f.RulesID)
		fmt.Fprintf(b, "%s}\n", indent)
	case streamInt:
		fmt.Fprintf(b, "%sif let Some(n) = (%s).as_validation_f64() {\n", indent, expr)
		fmt.Fprintf(b, "%s    rt::stream::check_num_rules(&mut errors, %s, n, %s);\n", indent, pathExpr, f.RulesID)
		fmt.Fprintf(b, "%s}\n", indent)
	case streamFloat:
		fmt.Fprintf(b, "%sif let rt::stream::FloatVal::Value(n) = %s {\n", indent, expr)
		fmt.Fprintf(b, "%s    rt::stream::check_num_rules(&mut errors, %s, *n, %s);\n", indent, pathExpr, f.RulesID)
		fmt.Fprintf(b, "%s}\n", indent)
	case streamEnum:
		fmt.Fprintf(b, "%sif let rt::stream::EnumVal::Value(member) = %s {\n", indent, expr)
		fmt.Fprintf(b, "%s    rt::stream::check_str_rules(&mut errors, %s, member.as_str(), %s);\n", indent, pathExpr, f.RulesID)
		fmt.Fprintf(b, "%s}\n", indent)
	}
}

func elemSlotValEnum(f StreamFieldSpec) string {
	switch f.Kind {
	case streamString:
		return "rt::stream::StringVal"
	case streamInt:
		return "rt::stream::IntVal"
	case streamFloat:
		return "rt::stream::FloatVal"
	case streamBool:
		return "rt::stream::BoolVal"
	case streamEnum:
		return "rt::stream::EnumVal"
	case streamObject:
		return "rt::stream::ObjectVal"
	default:
		return ""
	}
}

func emitStreamFieldExtract(idx int, f StreamFieldSpec) string {
	field := fmt.Sprintf("raw.f_%d", idx)
	if !f.KeepsNull {
		return emitStreamValueExtract(field, f)
	}
	slot := elemSlotValEnum(f)
	switch {
	case f.IsMap:
		slot = "rt::stream::MapVal"
	case f.IsArray:
		slot = "rt::stream::ListVal"
	}
	return fmt.Sprintf("match %s { %s::Absent => None, sent => Some(%s) }", field, slot, emitStreamValueExtract("sent", f))
}

func emitStreamValueExtract(field string, f StreamFieldSpec) string {
	wire := rustutil.Quote(f.WireName)
	missingErr := fmt.Sprintf("return Err(rt::ParseError::Decode(<serde_json::Error as serde::de::Error>::missing_field(%s)))", wire)

	if f.IsMap {
		mapType := "std::collections::HashMap"
		if f.OrderedKeys {
			mapType = "std::collections::BTreeMap"
		}
		var elemExtract string
		if f.MapValOptional {
			elemExtract = emitOptionalElemExtractExpr("val", f)
		} else {
			elemExtract = emitElemExtractExpr("val", f, `return rt::stream::decode_type_fail("map value")`)
		}
		extractMap := fmt.Sprintf("entries.into_iter().map(|(k, val)| -> Result<_, rt::ParseError> { Ok((k, %s)) }).collect::<Result<%s<String, _>, rt::ParseError>>()?", elemExtract, mapType)
		if f.Optional {
			return fmt.Sprintf(`match %s { rt::stream::MapVal::Entries(entries) => Some(%s), rt::stream::MapVal::Absent | rt::stream::MapVal::Null => None, rt::stream::MapVal::WrongType => return rt::stream::decode_type_fail("a map") }`, field, extractMap)
		}
		return fmt.Sprintf(`match %s { rt::stream::MapVal::Entries(entries) => %s, rt::stream::MapVal::WrongType => return rt::stream::decode_type_fail("a map"), _ => %s }`, field, extractMap, missingErr)
	}

	if f.IsArray {
		elemExtract := emitElemExtractExpr("item", f, missingErr)
		extractVec := fmt.Sprintf("items.into_iter().map(|item| -> Result<_, rt::ParseError> { Ok(%s) }).collect::<Result<Vec<_>, rt::ParseError>>()?", elemExtract)
		if f.Optional {
			return fmt.Sprintf(`match %s { rt::stream::ListVal::Items(items) => Some(%s), rt::stream::ListVal::Absent | rt::stream::ListVal::Null => None, rt::stream::ListVal::WrongType => return rt::stream::decode_type_fail("an array") }`, field, extractVec)
		}
		return fmt.Sprintf("match %s { rt::stream::ListVal::Items(items) => %s, _ => %s }", field, extractVec, missingErr)
	}

	if f.Optional {
		return emitOptionalElemExtractExpr(field, f)
	}

	if f.IsVersion && f.Kind == streamInt && f.ElemRustType == "i64" {
		return fmt.Sprintf("match %s { rt::stream::IntVal::Int(n) => n, rt::stream::IntVal::DecodeFail(n) => return rt::stream::decode_int_fail(n), rt::stream::IntVal::Absent => 0_i64, _ => %s }", field, missingErr)
	}

	return emitElemExtractExpr(field, f, missingErr)
}

func emitOptionalElemExtractExpr(expr string, f StreamFieldSpec) string {
	switch f.Kind {
	case streamString:
		if f.DecodeFromStr {
			return fmt.Sprintf(`match %s { rt::stream::StringVal::Value(text) => Some(rt::stream::decode_str::<%s>(&text)?), rt::stream::StringVal::Absent | rt::stream::StringVal::Null => None, rt::stream::StringVal::WrongType => return rt::stream::decode_type_fail("a string") }`, expr, f.ElemRustType)
		}
		return fmt.Sprintf(`match %s { rt::stream::StringVal::Value(text) => Some(text), rt::stream::StringVal::Absent | rt::stream::StringVal::Null => None, rt::stream::StringVal::WrongType => return rt::stream::decode_type_fail("a string") }`, expr)
	case streamInt:
		if f.ElemRustType == "f64" {
			return fmt.Sprintf(`match %s { rt::stream::IntVal::Int(n) => Some(n as f64), rt::stream::IntVal::DecodeFail(n) => Some(n), rt::stream::IntVal::Absent | rt::stream::IntVal::Null => None, rt::stream::IntVal::WrongType => return rt::stream::decode_type_fail("an integer") }`, expr)
		}
		return fmt.Sprintf(`match %s { rt::stream::IntVal::Int(n) => Some(n), rt::stream::IntVal::DecodeFail(n) => return rt::stream::decode_int_fail(n), rt::stream::IntVal::Absent | rt::stream::IntVal::Null => None, rt::stream::IntVal::WrongType => return rt::stream::decode_type_fail("an integer") }`, expr)
	case streamFloat:
		return fmt.Sprintf(`match %s { rt::stream::FloatVal::Value(n) => Some(n), rt::stream::FloatVal::Absent | rt::stream::FloatVal::Null => None, rt::stream::FloatVal::WrongType => return rt::stream::decode_type_fail("a number") }`, expr)
	case streamBool:
		return fmt.Sprintf(`match %s { rt::stream::BoolVal::Value(v) => Some(v), rt::stream::BoolVal::Absent | rt::stream::BoolVal::Null => None, rt::stream::BoolVal::WrongType => return rt::stream::decode_type_fail("a boolean") }`, expr)
	case streamEnum:
		return fmt.Sprintf(`match %s { rt::stream::EnumVal::Value(v) => Some(v), rt::stream::EnumVal::Absent | rt::stream::EnumVal::Null => None, _ => return rt::stream::decode_type_fail("an enum string") }`, expr)
	case streamObject:
		return fmt.Sprintf(`match %s { rt::stream::ObjectVal::Object(nested) => Some(%s::extract(nested, true)?), rt::stream::ObjectVal::Absent | rt::stream::ObjectVal::Null => None, rt::stream::ObjectVal::WrongType => return rt::stream::decode_type_fail("an object") }`, expr, f.NestedMod)
	default:
		return "None"
	}
}

func emitElemExtractExpr(expr string, f StreamFieldSpec, missingErr string) string {
	switch f.Kind {
	case streamString:
		if f.DecodeFromStr {
			return fmt.Sprintf("match %s { rt::stream::StringVal::Value(text) => rt::stream::decode_str::<%s>(&text)?, _ => %s }", expr, f.ElemRustType, missingErr)
		}
		return fmt.Sprintf("match %s { rt::stream::StringVal::Value(text) => text, _ => %s }", expr, missingErr)
	case streamInt:
		if f.ElemRustType == "f64" {
			return fmt.Sprintf("match %s { rt::stream::IntVal::Int(n) => n as f64, rt::stream::IntVal::DecodeFail(n) => n, _ => %s }", expr, missingErr)
		}
		return fmt.Sprintf("match %s { rt::stream::IntVal::Int(n) => n, rt::stream::IntVal::DecodeFail(n) => return rt::stream::decode_int_fail(n), _ => %s }", expr, missingErr)
	case streamFloat:
		return fmt.Sprintf("match %s { rt::stream::FloatVal::Value(n) => n, _ => %s }", expr, missingErr)
	case streamBool:
		return fmt.Sprintf("match %s { rt::stream::BoolVal::Value(v) => v, _ => %s }", expr, missingErr)
	case streamEnum:
		return fmt.Sprintf("match %s { rt::stream::EnumVal::Value(v) => v, _ => %s }", expr, missingErr)
	case streamObject:
		return fmt.Sprintf("match %s { rt::stream::ObjectVal::Object(nested) => %s::extract(nested, true)?, _ => %s }", expr, f.NestedMod, missingErr)
	default:
		return missingErr
	}
}
