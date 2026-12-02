package rustgen

import (
	"fmt"
	"strings"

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
)

// StreamFieldSpec holds the metadata needed to stream, validate, default-fill,
// and move a single struct field inside parse_<type>_bytes.
type StreamFieldSpec struct {
	WireName         string
	RustName         string
	Kind             streamFieldKind
	IsArray          bool
	Optional         bool // Rust struct field is Option<...>
	Required         bool // schema field is required
	ElementRequired  bool // list element requiredness for scalar/enum
	InternalMetadata bool
	DefaultJSON      string

	// Scalar / enum validation details.
	IsScalar       bool
	ScalarCheckFn  string // e.g. "scalars::validate_identity_name_str" / "_num"
	TypeMessage    string // exact type error message matching validate_<type>
	EmptyIsMissing bool   // scalar treats "" as missing when required
	DecodeFromStr  bool   // true for string-backed newtype scalars (Uuid, DateTime, Decimal)
	ElemRustType   string // element Rust type (e.g. "String", "crate::scalars::IdentityUUID", "crate::enums::Status")
	EnumName       string // schema enum name for error message
	EnumRustPath   string // e.g. "crate::enums::Status" or "crate::types::Status"
	RulesID        string // static &[rt::Rule] identifier, "" if none
}

// StreamTypeSpec describes a struct eligible for single-pass zero-DOM
// streaming validation + decode in parse_<type>_bytes.
type StreamTypeSpec struct {
	Name                string
	ParseFn             string
	RustPath            string
	Strict              bool
	AllowsUnknownFields bool
	Fields              []StreamFieldSpec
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
) *StreamTypeSpec {
	if rt == nil || rt.WireName != "" || len(rt.Fields) != len(tv.Fields) {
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
		if fv.IsMap || fv.IsArrayOfArrays || rf.PreserveJSON || rf.KeepsJSONNull {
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
		elemRustType := innerType
		if fv.IsArray {
			if !strings.HasPrefix(innerType, "Vec<") || !strings.HasSuffix(innerType, ">") {
				return nil
			}
			elemRustType = innerType[len("Vec<") : len(innerType)-1]
		}

		spec := StreamFieldSpec{
			WireName:         fv.Name,
			RustName:         rf.RustName,
			IsArray:          fv.IsArray,
			Optional:         optional,
			Required:         fv.Required,
			ElementRequired:  fv.ElementRequired,
			InternalMetadata: fv.InternalMetadata,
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
			if !ok {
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
		default:
			return nil
		}

		fields = append(fields, spec)
	}

	return &StreamTypeSpec{
		Name:                tv.Name,
		ParseFn:             tv.ParseFn,
		RustPath:            tv.RustPath,
		Strict:              tv.Strict,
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

// emitParseBytes emits parse_<type>_bytes for one TypeValidator. Eligible
// structs get a single-pass zero-DOM streaming Visitor over
// serde_json::Deserializer::from_slice; structs with nested objects, maps,
// grids, unions, or variant wire types cleanly delegate to parse_<type>.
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
	fmt.Fprintf(&b, "/// Parses raw JSON bytes as `%s` in a single streaming pass without\n", s.Name)
	b.WriteString("/// building an intermediate `serde_json::Value` DOM.\n")
	unknownArg := "unknown_fields"
	if s.AllowsUnknownFields {
		unknownArg = "_unknown_fields"
	}
	fmt.Fprintf(&b, "pub fn %s_bytes(bytes: &[u8], %s: rt::UnknownFields) -> Result<%s, rt::ParseError> {\n", s.ParseFn, unknownArg, s.RustPath)

	// 1. Define the RawFields holder struct.
	b.WriteString("    #[derive(Default)]\n")
	b.WriteString("    struct RawFields {\n")
	for i, f := range s.Fields {
		fmt.Fprintf(&b, "        f_%d: %s,\n", i, slotValType(f))
	}
	if !s.AllowsUnknownFields {
		b.WriteString("        unknown: Vec<String>,\n")
	}
	b.WriteString("    }\n\n")

	// 2. Define the top-level serde Visitor that streams directly into RawFields.
	if s.AllowsUnknownFields {
		b.WriteString("    struct ObjectVisitor;\n")
	} else {
		b.WriteString("    struct ObjectVisitor {\n")
		b.WriteString("        track_unknown: bool,\n")
		b.WriteString("    }\n")
	}
	b.WriteString("    impl<'de> serde::de::Visitor<'de> for ObjectVisitor {\n")
	b.WriteString("        type Value = rt::stream::RawObject<RawFields>;\n")
	b.WriteString("        fn expecting(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {\n")
	b.WriteString("            formatter.write_str(\"a JSON value\")\n")
	b.WriteString("        }\n")
	b.WriteString("        fn visit_bool<E: serde::de::Error>(self, _: bool) -> Result<Self::Value, E> { Ok(rt::stream::RawObject::NotAnObject) }\n")
	b.WriteString("        fn visit_i64<E: serde::de::Error>(self, _: i64) -> Result<Self::Value, E> { Ok(rt::stream::RawObject::NotAnObject) }\n")
	b.WriteString("        fn visit_u64<E: serde::de::Error>(self, _: u64) -> Result<Self::Value, E> { Ok(rt::stream::RawObject::NotAnObject) }\n")
	b.WriteString("        fn visit_f64<E: serde::de::Error>(self, _: f64) -> Result<Self::Value, E> { Ok(rt::stream::RawObject::NotAnObject) }\n")
	b.WriteString("        fn visit_str<E: serde::de::Error>(self, _: &str) -> Result<Self::Value, E> { Ok(rt::stream::RawObject::NotAnObject) }\n")
	b.WriteString("        fn visit_unit<E: serde::de::Error>(self) -> Result<Self::Value, E> { Ok(rt::stream::RawObject::NotAnObject) }\n")
	b.WriteString("        fn visit_none<E: serde::de::Error>(self) -> Result<Self::Value, E> { Ok(rt::stream::RawObject::NotAnObject) }\n")
	b.WriteString("        fn visit_seq<A: serde::de::SeqAccess<'de>>(self, seq: A) -> Result<Self::Value, A::Error> {\n")
	b.WriteString("            rt::stream::drain_seq_not_object(seq)\n")
	b.WriteString("        }\n")
	b.WriteString("        fn visit_map<A: serde::de::MapAccess<'de>>(self, mut map: A) -> Result<Self::Value, A::Error> {\n")
	if len(s.Fields) > 0 || !s.AllowsUnknownFields {
		b.WriteString("            let mut raw = RawFields::default();\n")
	} else {
		b.WriteString("            let raw = RawFields::default();\n")
	}
	b.WriteString("            while let Some(key) = map.next_key::<rt::stream::BorrowedStr<'de>>()? {\n")
	if len(s.Fields) > 0 {
		b.WriteString("                match key.as_str() {\n")
		for i, f := range s.Fields {
			fmt.Fprintf(&b, "                    %s => raw.f_%d = map.next_value_seed(%s)?,\n", rustutil.Quote(f.WireName), i, slotSeedExpr(f))
		}
		b.WriteString("                    _ => {\n")
		if !s.AllowsUnknownFields {
			b.WriteString("                        if self.track_unknown {\n")
			b.WriteString("                            rt::stream::record_unknown(&mut raw.unknown, key);\n")
			b.WriteString("                        }\n")
		}
		b.WriteString("                        let _ = map.next_value::<serde::de::IgnoredAny>()?;\n")
		b.WriteString("                    }\n")
		b.WriteString("                }\n")
	} else {
		if !s.AllowsUnknownFields {
			b.WriteString("                if self.track_unknown {\n")
			b.WriteString("                    rt::stream::record_unknown(&mut raw.unknown, key);\n")
			b.WriteString("                }\n")
		} else {
			b.WriteString("                let _ = key;\n")
		}
		b.WriteString("                let _ = map.next_value::<serde::de::IgnoredAny>()?;\n")
	}
	b.WriteString("            }\n")
	b.WriteString("            Ok(rt::stream::RawObject::Object(raw))\n")
	b.WriteString("        }\n")
	b.WriteString("    }\n\n")

	// 3. Parse the input slice once into RawFields.
	hasDefaults := false
	for _, f := range s.Fields {
		if f.DefaultJSON != "" {
			hasDefaults = true
			break
		}
	}
	rawMut := ""
	if hasDefaults {
		rawMut = "mut "
	}
	if s.AllowsUnknownFields {
		fmt.Fprintf(&b, "    let %sraw = rt::stream::parse_object_bytes(bytes, ObjectVisitor)?;\n", rawMut)
	} else {
		if s.Strict {
			b.WriteString("    let track_unknown = true;\n")
		} else {
			b.WriteString("    let track_unknown = unknown_fields == rt::UnknownFields::Refuse;\n")
		}
		fmt.Fprintf(&b, "    let %sraw = rt::stream::parse_object_bytes(bytes, ObjectVisitor { track_unknown })?;\n", rawMut)
	}

	// 4. Fill @default values before validation (matching fill_default semantics).
	for i, f := range s.Fields {
		if f.DefaultJSON == "" {
			continue
		}
		cond := fmt.Sprintf("matches!(raw.f_%d, %s::Absent)", i, slotValEnum(f))
		if !s.Strict {
			cond = fmt.Sprintf("raw.f_%d.is_absent_or_null()", i)
		}
		fmt.Fprintf(&b, "    if %s {\n", cond)
		fmt.Fprintf(&b, "        if let Ok(def_val) = serde::de::DeserializeSeed::deserialize(%s, &mut serde_json::Deserializer::from_str(%s)) {\n", slotSeedExpr(f), rustutil.Quote(f.DefaultJSON))
		fmt.Fprintf(&b, "            raw.f_%d = def_val;\n", i)
		b.WriteString("        }\n")
		b.WriteString("    }\n")
	}

	// 5. Enforce UnknownFields::Refuse before validation (matching prepare_<type>).
	if !s.AllowsUnknownFields {
		b.WriteString("    if unknown_fields == rt::UnknownFields::Refuse && !raw.unknown.is_empty() {\n")
		b.WriteString("        let mut unknown = raw.unknown;\n")
		b.WriteString("        rt::stream::finalize_unknown(&mut unknown);\n")
		b.WriteString("        return Err(rt::ParseError::UnknownFields(unknown));\n")
		b.WriteString("    }\n")
	}

	// 6. Validate in exact declaration order (matching validate_<type>).
	needsErrors := s.Strict || len(s.Fields) > 0
	if needsErrors {
		b.WriteString("    let mut errors = ValidationErrors::new();\n")
	}
	if s.Strict && !s.AllowsUnknownFields {
		b.WriteString("    for key in &raw.unknown {\n")
		b.WriteString("        errors.add(key.as_str(), \"unknown\", \"unknown field\");\n")
		b.WriteString("    }\n")
	}
	for i, f := range s.Fields {
		emitStreamFieldValidation(&b, i, f)
	}
	if needsErrors {
		b.WriteString("    if !errors.is_empty() {\n")
		b.WriteString("        return Err(rt::ParseError::Invalid(errors));\n")
		b.WriteString("    }\n")
	}

	// 7. Construct the Rust struct directly from the validated slots.
	if len(s.Fields) == 0 {
		b.WriteString("    let _ = raw;\n")
		fmt.Fprintf(&b, "    Ok(%s {})\n", s.RustPath)
	} else {
		fmt.Fprintf(&b, "    Ok(%s {\n", s.RustPath)
		for i, f := range s.Fields {
			fmt.Fprintf(&b, "        %s: %s,\n", f.RustName, emitStreamFieldExtract(i, f))
		}
		b.WriteString("    })\n")
	}
	b.WriteString("}")
	return b.String()
}

func slotValEnum(f StreamFieldSpec) string {
	if f.IsArray {
		return "rt::stream::ListVal"
	}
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
	default:
		return ""
	}
}

func slotValType(f StreamFieldSpec) string {
	elem := elemSlotValType(f)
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
	default:
		return ""
	}
}

func slotSeedExpr(f StreamFieldSpec) string {
	elem := elemSlotSeedExpr(f)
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
	default:
		return ""
	}
}

func emitStreamFieldValidation(b *strings.Builder, idx int, f StreamFieldSpec) {
	name := rustutil.Quote(f.WireName)
	fieldRef := fmt.Sprintf("raw.f_%d", idx)

	if f.IsArray {
		fmt.Fprintf(b, "    match &%s {\n", fieldRef)
		fmt.Fprintf(b, "        rt::stream::ListVal::WrongType => errors.add(%s, \"type\", \"expected an array\"),\n", name)
		if f.Required && !f.InternalMetadata {
			fmt.Fprintf(b, "        rt::stream::ListVal::Absent | rt::stream::ListVal::Null => errors.push(%s, ValidationError::required()),\n", name)
		} else {
			b.WriteString("        rt::stream::ListVal::Absent | rt::stream::ListVal::Null => {}\n")
		}
		b.WriteString("        rt::stream::ListVal::Items(items) => {\n")
		// Element checks matching validators.tmpl order.
		b.WriteString("            for (index, item) in items.iter().enumerate() {\n")
		fmt.Fprintf(b, "                let path = rt::index_path(%s, index);\n", name)
		emitElemValidation(b, f, "item", "path", f.ElementRequired, true)
		b.WriteString("            }\n")
		if f.RulesID != "" {
			fmt.Fprintf(b, "            rt::check_list_rules(&mut errors, %s, items.len(), %s);\n", name, f.RulesID)
			b.WriteString("            for (index, item) in items.iter().enumerate() {\n")
			emitElemRuleCheck(b, f, "item", fmt.Sprintf("&rt::index_path(%s, index)", name))
			b.WriteString("            }\n")
		}
		// require_elements: null list element is always `required`.
		b.WriteString("            for (index, item) in items.iter().enumerate() {\n")
		b.WriteString("                if item.is_null() {\n")
		fmt.Fprintf(b, "                    errors.set(rt::index_path(%s, index), vec![ValidationError::required()]);\n", name)
		b.WriteString("                }\n")
		b.WriteString("            }\n")
		b.WriteString("        }\n")
		b.WriteString("    }\n")
		return
	}

	// Non-array field validation.
	emitElemValidation(b, f, "&"+fieldRef, name, f.Required && !f.InternalMetadata, false)
	if f.RulesID != "" {
		emitElemRuleCheck(b, f, "&"+fieldRef, name)
	}
}

func emitElemValidation(b *strings.Builder, f StreamFieldSpec, expr, pathExpr string, required, isListElem bool) {
	indent := "    "
	if isListElem {
		indent = "                "
	}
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
	if required && !isListElem {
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

func emitElemRuleCheck(b *strings.Builder, f StreamFieldSpec, expr, pathExpr string) {
	indent := "    "
	if f.IsArray {
		indent = "                "
	}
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
	default:
		return ""
	}
}

func emitStreamFieldExtract(idx int, f StreamFieldSpec) string {
	field := fmt.Sprintf("raw.f_%d", idx)
	wire := rustutil.Quote(f.WireName)
	missingErr := fmt.Sprintf("return Err(rt::ParseError::Decode(<serde_json::Error as serde::de::Error>::missing_field(%s)))", wire)

	if f.IsArray {
		elemExtract := emitElemExtractExpr("item", f, missingErr)
		extractVec := fmt.Sprintf("items.into_iter().map(|item| -> Result<_, rt::ParseError> { Ok(%s) }).collect::<Result<Vec<_>, rt::ParseError>>()?", elemExtract)
		if f.Optional {
			return fmt.Sprintf("match %s { rt::stream::ListVal::Items(items) => Some(%s), _ => None }", field, extractVec)
		}
		return fmt.Sprintf("match %s { rt::stream::ListVal::Items(items) => %s, _ => %s }", field, extractVec, missingErr)
	}

	if f.Optional {
		switch f.Kind {
		case streamString:
			if f.DecodeFromStr {
				return fmt.Sprintf("match %s { rt::stream::StringVal::Value(text) => Some(rt::stream::decode_str::<%s>(&text)?), _ => None }", field, f.ElemRustType)
			}
			return fmt.Sprintf("match %s { rt::stream::StringVal::Value(text) => Some(text), _ => None }", field)
		case streamInt:
			if f.ElemRustType == "f64" {
				return fmt.Sprintf("match %s { rt::stream::IntVal::Int(n) => Some(n as f64), rt::stream::IntVal::DecodeFail(n) => Some(n), _ => None }", field)
			}
			return fmt.Sprintf("match %s { rt::stream::IntVal::Int(n) => Some(n), rt::stream::IntVal::DecodeFail(n) => return rt::stream::decode_int_fail(n), _ => None }", field)
		case streamFloat:
			return fmt.Sprintf("match %s { rt::stream::FloatVal::Value(n) => Some(n), _ => None }", field)
		case streamBool:
			return fmt.Sprintf("match %s { rt::stream::BoolVal::Value(v) => Some(v), _ => None }", field)
		case streamEnum:
			return fmt.Sprintf("match %s { rt::stream::EnumVal::Value(v) => Some(v), _ => None }", field)
		}
	}

	return emitElemExtractExpr(field, f, missingErr)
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
	default:
		return missingErr
	}
}
