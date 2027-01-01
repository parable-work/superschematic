package rustgen

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
)

// Zero-derive serde emitters for generated Rust types crates.
//
// Emitting direct `impl serde::Serialize` and `impl<'de> serde::Deserialize<'de>`
// blocks instead of `#[derive(Serialize, Deserialize)]` eliminates `serde_derive`
// proc-macro expansion (syn/quote/proc-macro2) from every generated types crate
// while preserving serde's exact wire format, defaulting, unknown-field checks,
// and custom JSON adapters.

type serdeEnumVariant struct {
	RustName string
	Wire     string
}

type serdeDefaultKind int

const (
	serdeDefaultNone serdeDefaultKind = iota
	serdeDefaultTrait
	serdeDefaultFn
)

type serdeSkipMode int

const (
	serdeSkipNever serdeSkipMode = iota
	serdeSkipAlways
	serdeSkipIfNone
	serdeSkipIfEmpty
)

type serdeField struct {
	RustName        string
	WireName        string
	RustType        string
	Skip            serdeSkipMode
	DefaultKind     serdeDefaultKind
	DefaultFn       string
	DeserializeWith string
	// KeepsNull reads a present null as Some(None) (FieldInfo.KeepsNull).
	KeepsNull bool
}

type serdeStructSpec struct {
	Name              string
	GenericParam      string // e.g. "T" for HistoryRecord<T>
	Fields            []serdeField
	DenyUnknownFields bool
	TryFromType       string // when set, Deserialize delegates via TryFrom<TryFromType>
	QualifySerde      bool   // use `serde::Serialize` / `serde::Deserialize` (scalars.rs)
}

func serdeWireName(rustName, rename string) string {
	if rename != "" {
		return rename
	}
	return strings.TrimPrefix(rustName, "r#")
}

func formatEnumSerde(enumName string, variants []serdeEnumVariant, hasAsStr bool) string {
	var b strings.Builder

	// Serialize
	fmt.Fprintf(&b, "impl Serialize for %s {\n", enumName)
	b.WriteString("    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>\n")
	b.WriteString("    where\n")
	b.WriteString("        S: serde::Serializer,\n")
	b.WriteString("    {\n")
	if hasAsStr {
		b.WriteString("        serializer.serialize_str(self.as_str())\n")
	} else {
		b.WriteString("        let value = match self {\n")
		for _, v := range variants {
			fmt.Fprintf(&b, "            Self::%s => %s,\n", v.RustName, rustutil.Quote(v.Wire))
		}
		b.WriteString("        };\n")
		b.WriteString("        serializer.serialize_str(value)\n")
	}
	b.WriteString("    }\n")
	b.WriteString("}\n\n")

	// Deserialize
	fmt.Fprintf(&b, "impl<'de> Deserialize<'de> for %s {\n", enumName)
	b.WriteString("    fn deserialize<D>(deserializer: D) -> Result<Self, D::Error>\n")
	b.WriteString("    where\n")
	b.WriteString("        D: serde::Deserializer<'de>,\n")
	b.WriteString("    {\n")
	b.WriteString("        const VARIANTS: &[&str] = &[")
	for i, v := range variants {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(rustutil.Quote(v.Wire))
	}
	b.WriteString("];\n")
	b.WriteString("        struct EnumVisitor;\n")
	b.WriteString("        impl<'de> serde::de::Visitor<'de> for EnumVisitor {\n")
	fmt.Fprintf(&b, "            type Value = %s;\n\n", enumName)
	b.WriteString("            fn expecting(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {\n")
	fmt.Fprintf(&b, "                formatter.write_str(%s)\n", rustutil.Quote("variant identifier for "+enumName))
	b.WriteString("            }\n\n")
	b.WriteString("            fn visit_str<E>(self, value: &str) -> Result<Self::Value, E>\n")
	b.WriteString("            where\n")
	b.WriteString("                E: serde::de::Error,\n")
	b.WriteString("            {\n")
	b.WriteString("                match value {\n")
	for _, v := range variants {
		fmt.Fprintf(&b, "                    %s => Ok(%s::%s),\n", rustutil.Quote(v.Wire), enumName, v.RustName)
	}
	b.WriteString("                    _ => Err(E::unknown_variant(value, VARIANTS)),\n")
	b.WriteString("                }\n")
	b.WriteString("            }\n")
	b.WriteString("        }\n")
	b.WriteString("        deserializer.deserialize_str(EnumVisitor)\n")
	b.WriteString("    }\n")
	b.WriteString("}")
	return b.String()
}

func emitEnumSerde(en codegen.EnumInfo) string {
	variants := make([]serdeEnumVariant, len(en.Values))
	for i, v := range en.Values {
		variants[i] = serdeEnumVariant{
			RustName: toRustEnumVariant(v.Name),
			Wire:     v.Value,
		}
	}
	return formatEnumSerde(en.Name, variants, true)
}

func emitBehaviorEnumSerde(en behaviortypes.Enum) string {
	variants := make([]serdeEnumVariant, len(en.Members))
	for i, m := range en.Members {
		variants[i] = serdeEnumVariant{
			RustName: rustBehaviorVariant(m.Name),
			Wire:     m.Value,
		}
	}
	return formatEnumSerde(en.Name, variants, false)
}

func formatStructSerialize(spec serdeStructSpec) string {
	var b strings.Builder
	serTrait := "Serialize"
	if spec.QualifySerde {
		serTrait = "serde::Serialize"
	}

	if spec.GenericParam != "" {
		fmt.Fprintf(&b, "impl<%s: %s> %s for %s<%s> {\n", spec.GenericParam, serTrait, serTrait, spec.Name, spec.GenericParam)
	} else {
		fmt.Fprintf(&b, "impl %s for %s {\n", serTrait, spec.Name)
	}
	b.WriteString("    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>\n")
	b.WriteString("    where\n")
	b.WriteString("        S: serde::Serializer,\n")
	b.WriteString("    {\n")
	b.WriteString("        use serde::ser::SerializeStruct as _;\n")

	var emitted []serdeField
	alwaysCount := 0
	hasConditional := false
	for _, f := range spec.Fields {
		if f.Skip == serdeSkipAlways {
			continue
		}
		emitted = append(emitted, f)
		if f.Skip == serdeSkipNever {
			alwaysCount++
		} else {
			hasConditional = true
		}
	}

	if len(emitted) == 0 {
		fmt.Fprintf(&b, "        serializer.serialize_struct(%s, 0)?.end()\n", rustutil.Quote(spec.Name))
		b.WriteString("    }\n")
		b.WriteString("}")
		return b.String()
	}

	if hasConditional {
		fmt.Fprintf(&b, "        let mut len = %d_usize;\n", alwaysCount)
		for _, f := range emitted {
			switch f.Skip {
			case serdeSkipIfNone:
				fmt.Fprintf(&b, "        if self.%s.is_some() {\n", f.RustName)
				b.WriteString("            len += 1;\n")
				b.WriteString("        }\n")
			case serdeSkipIfEmpty:
				fmt.Fprintf(&b, "        if !self.%s.is_empty() {\n", f.RustName)
				b.WriteString("            len += 1;\n")
				b.WriteString("        }\n")
			}
		}
		fmt.Fprintf(&b, "        let mut state = serializer.serialize_struct(%s, len)?;\n", rustutil.Quote(spec.Name))
	} else {
		fmt.Fprintf(&b, "        let mut state = serializer.serialize_struct(%s, %d)?;\n", rustutil.Quote(spec.Name), alwaysCount)
	}

	for _, f := range emitted {
		wire := rustutil.Quote(f.WireName)
		switch f.Skip {
		case serdeSkipNever:
			fmt.Fprintf(&b, "        state.serialize_field(%s, &self.%s)?;\n", wire, f.RustName)
		case serdeSkipIfNone:
			fmt.Fprintf(&b, "        if let Some(ref value) = self.%s {\n", f.RustName)
			fmt.Fprintf(&b, "            state.serialize_field(%s, value)?;\n", wire)
			b.WriteString("        }\n")
		case serdeSkipIfEmpty:
			fmt.Fprintf(&b, "        if !self.%s.is_empty() {\n", f.RustName)
			fmt.Fprintf(&b, "            state.serialize_field(%s, &self.%s)?;\n", wire, f.RustName)
			b.WriteString("        }\n")
		}
	}

	b.WriteString("        state.end()\n")
	b.WriteString("    }\n")
	b.WriteString("}")
	return b.String()
}

func formatStructDeserialize(spec serdeStructSpec) string {
	var b strings.Builder
	deTrait := "Deserialize"
	if spec.QualifySerde {
		deTrait = "serde::Deserialize"
	}

	if spec.GenericParam != "" {
		fmt.Fprintf(&b, "impl<'de, %s: %s<'de>> %s<'de> for %s<%s> {\n", spec.GenericParam, deTrait, deTrait, spec.Name, spec.GenericParam)
	} else {
		fmt.Fprintf(&b, "impl<'de> %s<'de> for %s {\n", deTrait, spec.Name)
	}
	b.WriteString("    fn deserialize<D>(deserializer: D) -> Result<Self, D::Error>\n")
	b.WriteString("    where\n")
	b.WriteString("        D: serde::Deserializer<'de>,\n")
	b.WriteString("    {\n")

	if spec.TryFromType != "" {
		fmt.Fprintf(&b, "        let wire = %s::deserialize(deserializer)?;\n", spec.TryFromType)
		b.WriteString("        Self::try_from(wire).map_err(serde::de::Error::custom)\n")
		b.WriteString("    }\n")
		b.WriteString("}")
		return b.String()
	}

	if len(spec.Fields) == 0 {
		b.WriteString("        struct StructVisitor;\n")
		b.WriteString("        impl<'de> serde::de::Visitor<'de> for StructVisitor {\n")
		fmt.Fprintf(&b, "            type Value = %s;\n\n", spec.Name)
		b.WriteString("            fn expecting(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {\n")
		fmt.Fprintf(&b, "                formatter.write_str(%s)\n", rustutil.Quote("struct "+spec.Name))
		b.WriteString("            }\n\n")
		b.WriteString("            fn visit_map<A>(self, mut map: A) -> Result<Self::Value, A::Error>\n")
		b.WriteString("            where\n")
		b.WriteString("                A: serde::de::MapAccess<'de>,\n")
		b.WriteString("            {\n")
		if spec.DenyUnknownFields {
			b.WriteString("                if let Some(key) = map.next_key::<String>()? {\n")
			b.WriteString("                    return Err(serde::de::Error::unknown_field(&key, &[]));\n")
			b.WriteString("                }\n")
		} else {
			b.WriteString("                while map.next_entry::<serde::de::IgnoredAny, serde::de::IgnoredAny>()?.is_some() {}\n")
		}
		fmt.Fprintf(&b, "                Ok(%s {})\n", spec.Name)
		b.WriteString("            }\n")
		b.WriteString("        }\n")
		fmt.Fprintf(&b, "        deserializer.deserialize_struct(%s, &[], StructVisitor)\n", rustutil.Quote(spec.Name))
		b.WriteString("    }\n")
		b.WriteString("}")
		return b.String()
	}

	b.WriteString("        const FIELDS: &[&str] = &[")
	for i, f := range spec.Fields {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(rustutil.Quote(f.WireName))
	}
	b.WriteString("];\n\n")

	b.WriteString("        #[allow(clippy::enum_variant_names)]\n")
	b.WriteString("        enum Field {\n")
	for i := range spec.Fields {
		fmt.Fprintf(&b, "            F%d,\n", i)
	}
	if !spec.DenyUnknownFields {
		b.WriteString("            Ignore,\n")
	}
	b.WriteString("        }\n\n")

	b.WriteString("        struct FieldVisitor;\n")
	b.WriteString("        impl<'de> serde::de::Visitor<'de> for FieldVisitor {\n")
	b.WriteString("            type Value = Field;\n\n")
	b.WriteString("            fn expecting(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {\n")
	b.WriteString("                formatter.write_str(\"field identifier\")\n")
	b.WriteString("            }\n\n")
	b.WriteString("            fn visit_str<E>(self, value: &str) -> Result<Self::Value, E>\n")
	b.WriteString("            where\n")
	b.WriteString("                E: serde::de::Error,\n")
	b.WriteString("            {\n")
	b.WriteString("                match value {\n")
	for i, f := range spec.Fields {
		fmt.Fprintf(&b, "                    %s => Ok(Field::F%d),\n", rustutil.Quote(f.WireName), i)
	}
	if spec.DenyUnknownFields {
		b.WriteString("                    _ => Err(E::unknown_field(value, FIELDS)),\n")
	} else {
		b.WriteString("                    _ => Ok(Field::Ignore),\n")
	}
	b.WriteString("                }\n")
	b.WriteString("            }\n")
	b.WriteString("        }\n\n")

	fmt.Fprintf(&b, "        impl<'de> %s<'de> for Field {\n", deTrait)
	b.WriteString("            fn deserialize<D2>(deserializer: D2) -> Result<Self, D2::Error>\n")
	b.WriteString("            where\n")
	b.WriteString("                D2: serde::Deserializer<'de>,\n")
	b.WriteString("            {\n")
	b.WriteString("                deserializer.deserialize_identifier(FieldVisitor)\n")
	b.WriteString("            }\n")
	b.WriteString("        }\n\n")

	if spec.GenericParam != "" {
		fmt.Fprintf(&b, "        struct StructVisitor<%s>(std::marker::PhantomData<%s>);\n", spec.GenericParam, spec.GenericParam)
		fmt.Fprintf(&b, "        impl<'de, %s: %s<'de>> serde::de::Visitor<'de> for StructVisitor<%s> {\n", spec.GenericParam, deTrait, spec.GenericParam)
		fmt.Fprintf(&b, "            type Value = %s<%s>;\n\n", spec.Name, spec.GenericParam)
	} else {
		b.WriteString("        struct StructVisitor;\n")
		b.WriteString("        impl<'de> serde::de::Visitor<'de> for StructVisitor {\n")
		fmt.Fprintf(&b, "            type Value = %s;\n\n", spec.Name)
	}
	b.WriteString("            fn expecting(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {\n")
	fmt.Fprintf(&b, "                formatter.write_str(%s)\n", rustutil.Quote("struct "+spec.Name))
	b.WriteString("            }\n\n")
	b.WriteString("            #[allow(clippy::too_many_lines)]\n")
	b.WriteString("            fn visit_map<A>(self, mut map: A) -> Result<Self::Value, A::Error>\n")
	b.WriteString("            where\n")
	b.WriteString("                A: serde::de::MapAccess<'de>,\n")
	b.WriteString("            {\n")
	for i, f := range spec.Fields {
		fmt.Fprintf(&b, "                let mut f_%d: Option<%s> = None;\n", i, f.RustType)
	}
	b.WriteString("                while let Some(key) = map.next_key::<Field>()? {\n")
	if len(spec.Fields) == 1 && spec.DenyUnknownFields {
		b.WriteString("                    let Field::F0 = key;\n")
		writeFieldArm(&b, "                    ", 0, spec.Fields[0])
	} else {
		b.WriteString("                    match key {\n")
		for i, f := range spec.Fields {
			fmt.Fprintf(&b, "                        Field::F%d => {\n", i)
			writeFieldArm(&b, "                            ", i, f)
			b.WriteString("                        }\n")
		}
		if !spec.DenyUnknownFields {
			b.WriteString("                        Field::Ignore => {\n")
			b.WriteString("                            let _ = map.next_value::<serde::de::IgnoredAny>()?;\n")
			b.WriteString("                        }\n")
		}
		b.WriteString("                    }\n")
	}
	b.WriteString("                }\n")

	for i, f := range spec.Fields {
		switch f.DefaultKind {
		case serdeDefaultFn:
			fmt.Fprintf(&b, "                let f_%d = f_%d.unwrap_or_else(%s);\n", i, i, f.DefaultFn)
		case serdeDefaultTrait:
			fmt.Fprintf(&b, "                let f_%d = f_%d.unwrap_or_default();\n", i, i)
		default:
			if strings.HasPrefix(f.RustType, "Option<") {
				fmt.Fprintf(&b, "                let f_%d = f_%d.unwrap_or_default();\n", i, i)
			} else {
				fmt.Fprintf(&b, "                let f_%d = f_%d.ok_or_else(|| serde::de::Error::missing_field(%s))?;\n", i, i, rustutil.Quote(f.WireName))
			}
		}
	}

	fmt.Fprintf(&b, "                Ok(%s {\n", spec.Name)
	for i, f := range spec.Fields {
		fmt.Fprintf(&b, "                    %s: f_%d,\n", f.RustName, i)
	}
	b.WriteString("                })\n")
	b.WriteString("            }\n")
	b.WriteString("        }\n\n")

	if spec.GenericParam != "" {
		fmt.Fprintf(&b, "        deserializer.deserialize_struct(%s, FIELDS, StructVisitor(std::marker::PhantomData))\n", rustutil.Quote(spec.Name))
	} else {
		fmt.Fprintf(&b, "        deserializer.deserialize_struct(%s, FIELDS, StructVisitor)\n", rustutil.Quote(spec.Name))
	}
	b.WriteString("    }\n")
	b.WriteString("}")
	return b.String()
}

func writeFieldArm(b *strings.Builder, indent string, idx int, f serdeField) {
	fmt.Fprintf(b, "%sif f_%d.is_some() {\n", indent, idx)
	fmt.Fprintf(b, "%s    return Err(serde::de::Error::duplicate_field(%s));\n", indent, rustutil.Quote(f.WireName))
	fmt.Fprintf(b, "%s}\n", indent)
	if f.DeserializeWith != "" {
		// The adapter reads the value or its null, and the outer Option says
		// the key is there.
		value, read := f.RustType, "map.next_value_seed(Seed%d)?"
		if f.KeepsNull {
			value, read = unwrapOption(f.RustType), "Some("+read+")"
		}
		fmt.Fprintf(b, "%sstruct Seed%d;\n", indent, idx)
		fmt.Fprintf(b, "%simpl<'de> serde::de::DeserializeSeed<'de> for Seed%d {\n", indent, idx)
		fmt.Fprintf(b, "%s    type Value = %s;\n", indent, value)
		fmt.Fprintf(b, "%s    fn deserialize<D2>(self, deserializer: D2) -> Result<Self::Value, D2::Error>\n", indent)
		fmt.Fprintf(b, "%s    where\n", indent)
		fmt.Fprintf(b, "%s        D2: serde::Deserializer<'de>,\n", indent)
		fmt.Fprintf(b, "%s    {\n", indent)
		fmt.Fprintf(b, "%s        %s(deserializer)\n", indent, f.DeserializeWith)
		fmt.Fprintf(b, "%s    }\n", indent)
		fmt.Fprintf(b, "%s}\n", indent)
		fmt.Fprintf(b, "%sf_%d = Some("+read+");\n", indent, idx, idx)
	} else if f.KeepsNull {
		fmt.Fprintf(b, "%sf_%d = Some(Some(map.next_value()?));\n", indent, idx)
	} else {
		fmt.Fprintf(b, "%sf_%d = Some(map.next_value()?);\n", indent, idx)
	}
}

func fieldsToSerdeSpec(module *ModuleOutput, name string, fields []FieldInfo, denyUnknown bool, tryFrom string) serdeStructSpec {
	out := make([]serdeField, len(fields))
	for i, f := range fields {
		skip := serdeSkipNever
		if f.SkipSerializing {
			skip = serdeSkipAlways
		} else if !f.Required {
			if !f.WriteNull {
				skip = serdeSkipIfNone
			}
		} else if f.SkipIfEmpty != "" {
			skip = serdeSkipIfEmpty
		}

		defaultKind := serdeDefaultNone
		defaultFn := ""
		if f.HasDefault {
			defaultKind = serdeDefaultFn
			defaultFn = f.DefaultFnName
		} else if f.IsVersion || !f.Required {
			defaultKind = serdeDefaultTrait
		}

		deWith := ""
		if f.KeepsJSONNull {
			deWith = module.OptionalJSONFieldAdapter()
		} else if f.PreserveJSON && f.OrderedKeys {
			deWith = module.OrderedJSONMapAdapter()
		} else if f.PreserveJSON {
			deWith = module.JSONFieldAdapter()
		}

		out[i] = serdeField{
			RustName:        f.RustName,
			WireName:        serdeWireName(f.RustName, f.SerdeRename),
			RustType:        f.RustType,
			Skip:            skip,
			DefaultKind:     defaultKind,
			DefaultFn:       defaultFn,
			DeserializeWith: deWith,
			KeepsNull:       f.KeepsNull,
		}
	}
	return serdeStructSpec{
		Name:              name,
		Fields:            out,
		DenyUnknownFields: denyUnknown,
		TryFromType:       tryFrom,
	}
}

func emitHistoryRecordSerde(module *ModuleOutput) string {
	spec := serdeStructSpec{
		Name:         "HistoryRecord",
		GenericParam: "T",
		Fields: []serdeField{
			{RustName: "version", WireName: "version", RustType: "i64"},
			{RustName: "operation", WireName: "operation", RustType: "String"},
			{RustName: "recorded_at", WireName: "recordedAt", RustType: module.Naming.ScalarRustCrateIdent() + "::DateTime"},
			{RustName: "value", WireName: "value", RustType: "T"},
		},
	}
	return formatStructSerialize(spec) + "\n\n" + formatStructDeserialize(spec)
}

func emitTypeSerde(module *ModuleOutput, t TypeInfo) string {
	spec := fieldsToSerdeSpec(module, t.Name, t.Fields, t.DenyUnknownFields, t.WireName)
	return formatStructSerialize(spec) + "\n\n" + formatStructDeserialize(spec)
}

func emitWireDeserialize(module *ModuleOutput, t TypeInfo) string {
	spec := fieldsToSerdeSpec(module, t.WireName, t.WireFields, t.DenyUnknownFields, "")
	return formatStructDeserialize(spec)
}

func emitBehaviorStructSerde(s behaviortypes.Struct) string {
	fields := make([]serdeField, len(s.Members))
	for i, m := range s.Members {
		skip := serdeSkipNever
		def := serdeDefaultNone
		if !m.Required {
			skip = serdeSkipIfNone
			def = serdeDefaultTrait
		}
		fields[i] = serdeField{
			RustName:    rustBehaviorField(m),
			WireName:    m.JSON,
			RustType:    rustBehaviorType(m.Shape, m.Required),
			Skip:        skip,
			DefaultKind: def,
		}
	}
	spec := serdeStructSpec{Name: s.Name, Fields: fields}
	return formatStructSerialize(spec) + "\n\n" + formatStructDeserialize(spec)
}

func emitOperationStructSerde(s behaviortypes.Struct) string {
	fields := make([]serdeField, len(s.Members))
	for i, m := range s.Members {
		skip := serdeSkipNever
		def := serdeDefaultNone
		deWith := ""
		if !m.Required {
			skip = serdeSkipIfNone
			def = serdeDefaultTrait
			if m.Shape.Nullable {
				deWith = "deserialize_optional_nullable"
			}
		}
		fields[i] = serdeField{
			RustName:        rustBehaviorField(m),
			WireName:        m.JSON,
			RustType:        rustOperationType(m.Shape, m.Required),
			Skip:            skip,
			DefaultKind:     def,
			DeserializeWith: deWith,
		}
	}
	spec := serdeStructSpec{Name: s.Name, Fields: fields}
	return formatStructSerialize(spec) + "\n\n" + formatStructDeserialize(spec)
}

func ormRowFieldsToSerde(members []ORMMember) []serdeField {
	fields := make([]serdeField, len(members))
	for i, m := range members {
		def := serdeDefaultNone
		if m.Default {
			def = serdeDefaultTrait
		}
		fields[i] = serdeField{
			RustName:    m.Name,
			WireName:    serdeWireName(m.Name, m.Rename),
			RustType:    m.Type,
			DefaultKind: def,
		}
	}
	return fields
}

func emitORMRowSerde(table ORMTable) string {
	spec := serdeStructSpec{
		Name:        table.Type + "Row",
		Fields:      ormRowFieldsToSerde(table.Row),
		TryFromType: table.RowWireName,
	}
	return formatStructSerialize(spec) + "\n\n" + formatStructDeserialize(spec)
}

func emitORMRowWireDeserialize(table ORMTable) string {
	spec := serdeStructSpec{
		Name:   table.RowWireName,
		Fields: ormRowFieldsToSerde(table.RowWire),
	}
	return formatStructDeserialize(spec)
}

func emitORMQueryPageKeySerde(page *ORMQueryPage) string {
	fields := make([]serdeField, len(page.Key))
	for i, m := range page.Key {
		skip := serdeSkipNever
		def := serdeDefaultNone
		rustType := m.Type
		if m.Optional {
			skip = serdeSkipIfNone
			def = serdeDefaultTrait
			rustType = "Option<" + m.Type + ">"
		}
		fields[i] = serdeField{
			RustName:    m.Name,
			WireName:    serdeWireName(m.Name, m.Rename),
			RustType:    rustType,
			Skip:        skip,
			DefaultKind: def,
		}
	}
	spec := serdeStructSpec{Name: page.KeyType, Fields: fields}
	return formatStructSerialize(spec) + "\n\n" + formatStructDeserialize(spec)
}

func emitQueueEnqueueSerialize(q QueueInfo) string {
	fields := make([]serdeField, len(q.EnqueueFields))
	for i, f := range q.EnqueueFields {
		var skip serdeSkipMode
		switch f.SkipIf {
		case "":
			skip = serdeSkipNever
		case "Option::is_none":
			skip = serdeSkipIfNone
		default:
			skip = serdeSkipIfEmpty
		}
		fields[i] = serdeField{
			RustName: f.RustName,
			WireName: serdeWireName(f.RustName, f.SerdeRename),
			RustType: f.RustType,
			Skip:     skip,
		}
	}
	return formatStructSerialize(serdeStructSpec{Name: q.Name + "Enqueue", Fields: fields})
}

func emitORMCreateSerialize(table ORMTable) string {
	fields := make([]serdeField, len(table.Create))
	for i, m := range table.Create {
		skip := serdeSkipNever
		rustType := m.Type
		if m.Optional {
			skip = serdeSkipIfNone
			rustType = "Option<" + m.Type + ">"
		}
		fields[i] = serdeField{
			RustName: m.Name,
			WireName: serdeWireName(m.Name, m.Rename),
			RustType: rustType,
			Skip:     skip,
		}
	}
	return formatStructSerialize(serdeStructSpec{Name: table.Type + "Create", Fields: fields})
}

func emitORMUpdateSerialize(table ORMTable) string {
	hasListDelta := false
	for _, m := range table.Update {
		if m.ListDeltaAdd != "" {
			hasListDelta = true
			break
		}
	}
	if !hasListDelta {
		fields := make([]serdeField, len(table.Update))
		for i, m := range table.Update {
			fields[i] = serdeField{
				RustName: m.Name,
				WireName: serdeWireName(m.Name, m.Rename),
				RustType: "Option<" + m.Type + ">",
				Skip:     serdeSkipIfNone,
			}
		}
		return formatStructSerialize(serdeStructSpec{Name: table.Type + "Update", Fields: fields})
	}
	return formatORMUpdateWithListDeltaSerialize(table)
}

func formatORMUpdateWithListDeltaSerialize(table ORMTable) string {
	var b strings.Builder
	name := table.Type + "Update"
	fmt.Fprintf(&b, "impl Serialize for %s {\n", name)
	b.WriteString("    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>\n")
	b.WriteString("    where\n")
	b.WriteString("        S: serde::Serializer,\n")
	b.WriteString("    {\n")
	b.WriteString("        use serde::ser::SerializeStruct as _;\n")
	b.WriteString("        struct ListDelta<'a, T> {\n")
	b.WriteString("            add: Option<&'a [T]>,\n")
	b.WriteString("            remove: Option<&'a [T]>,\n")
	b.WriteString("            max: Option<usize>,\n")
	b.WriteString("        }\n")
	b.WriteString("        impl<T: Serialize> Serialize for ListDelta<'_, T> {\n")
	b.WriteString("            fn serialize<S: serde::Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {\n")
	b.WriteString("                use serde::ser::SerializeStruct as _;\n")
	b.WriteString("                let mut len = 0_usize;\n")
	b.WriteString("                if self.add.is_some() {\n")
	b.WriteString("                    len += 1;\n")
	b.WriteString("                }\n")
	b.WriteString("                if self.remove.is_some() {\n")
	b.WriteString("                    len += 1;\n")
	b.WriteString("                }\n")
	b.WriteString("                if self.max.is_some() {\n")
	b.WriteString("                    len += 1;\n")
	b.WriteString("                }\n")
	b.WriteString("                let mut state = serializer.serialize_struct(\"ListDelta\", len)?;\n")
	b.WriteString("                if let Some(add) = self.add {\n")
	b.WriteString("                    state.serialize_field(\"add\", add)?;\n")
	b.WriteString("                }\n")
	b.WriteString("                if let Some(remove) = self.remove {\n")
	b.WriteString("                    state.serialize_field(\"remove\", remove)?;\n")
	b.WriteString("                }\n")
	b.WriteString("                if let Some(max) = self.max {\n")
	b.WriteString("                    state.serialize_field(\"max\", &max)?;\n")
	b.WriteString("                }\n")
	b.WriteString("                state.end()\n")
	b.WriteString("            }\n")
	b.WriteString("        }\n")
	for _, m := range table.Update {
		if m.ListDeltaAdd == "" {
			continue
		}
		fmt.Fprintf(&b, "        if self.%s.is_some() && (self.%s.is_some() || self.%s.is_some() || self.%s.is_some()) {\n",
			m.Name, m.ListDeltaAdd, m.ListDeltaRemove, m.ListDeltaMax)
		fmt.Fprintf(&b, "            return Err(serde::ser::Error::custom(%s));\n",
			rustutil.Quote(fmt.Sprintf("%s: cannot set both %s and %s/%s/%s", name, m.Name, m.ListDeltaAdd, m.ListDeltaRemove, m.ListDeltaMax)))
		b.WriteString("        }\n")
		fmt.Fprintf(&b, "        if self.%s.is_some() && self.%s.is_none() && self.%s.is_none() {\n",
			m.ListDeltaMax, m.ListDeltaAdd, m.ListDeltaRemove)
		fmt.Fprintf(&b, "            return Err(serde::ser::Error::custom(%s));\n",
			rustutil.Quote(fmt.Sprintf("%s: %s requires %s or %s", name, m.ListDeltaMax, m.ListDeltaAdd, m.ListDeltaRemove)))
		b.WriteString("        }\n")
	}
	b.WriteString("        let mut len = 0_usize;\n")
	for _, m := range table.Update {
		if m.ListDeltaSibling {
			continue
		}
		if m.ListDeltaAdd != "" {
			fmt.Fprintf(&b, "        if self.%s.is_some() || self.%s.is_some() || self.%s.is_some() {\n",
				m.Name, m.ListDeltaAdd, m.ListDeltaRemove)
		} else {
			fmt.Fprintf(&b, "        if self.%s.is_some() {\n", m.Name)
		}
		b.WriteString("            len += 1;\n")
		b.WriteString("        }\n")
	}
	fmt.Fprintf(&b, "        let mut state = serializer.serialize_struct(%s, len)?;\n", rustutil.Quote(name))
	for _, m := range table.Update {
		if m.ListDeltaSibling {
			continue
		}
		wire := rustutil.Quote(serdeWireName(m.Name, m.Rename))
		if m.ListDeltaAdd != "" {
			fmt.Fprintf(&b, "        if let Some(ref value) = self.%s {\n", m.Name)
			fmt.Fprintf(&b, "            state.serialize_field(%s, value)?;\n", wire)
			fmt.Fprintf(&b, "        } else if self.%s.is_some() || self.%s.is_some() {\n", m.ListDeltaAdd, m.ListDeltaRemove)
			b.WriteString("            let delta = ListDelta {\n")
			fmt.Fprintf(&b, "                add: self.%s.as_deref(),\n", m.ListDeltaAdd)
			fmt.Fprintf(&b, "                remove: self.%s.as_deref(),\n", m.ListDeltaRemove)
			fmt.Fprintf(&b, "                max: self.%s,\n", m.ListDeltaMax)
			b.WriteString("            };\n")
			fmt.Fprintf(&b, "            state.serialize_field(%s, &delta)?;\n", wire)
			b.WriteString("        }\n")
		} else {
			fmt.Fprintf(&b, "        if let Some(ref value) = self.%s {\n", m.Name)
			fmt.Fprintf(&b, "            state.serialize_field(%s, value)?;\n", wire)
			b.WriteString("        }\n")
		}
	}
	b.WriteString("        state.end()\n")
	b.WriteString("    }\n")
	b.WriteString("}")
	return b.String()
}

func emitORMFilterSerialize(table ORMTable) string {
	fields := make([]serdeField, len(table.Filter))
	for i, m := range table.Filter {
		skip := serdeSkipIfNone
		rustType := "Option<" + m.Type + ">"
		if m.EmptyList {
			skip = serdeSkipIfEmpty
			rustType = m.Type
		}
		fields[i] = serdeField{
			RustName: m.Name,
			WireName: serdeWireName(m.Name, m.Rename),
			RustType: rustType,
			Skip:     skip,
		}
	}
	return formatStructSerialize(serdeStructSpec{Name: table.Type + "Filter", Fields: fields})
}

// emitInlineStructSerde parses an inline scalar struct mapping (`struct Name { a: T, b: U }`)
// and emits hand-written `serde::Serialize` and `serde::Deserialize` impls.
func emitInlineStructSerde(raw string) string {
	braceIdx := strings.Index(raw, "{")
	if braceIdx == -1 {
		return ""
	}
	header := strings.TrimSpace(raw[:braceIdx])
	name := strings.TrimSpace(strings.TrimPrefix(header, "struct"))
	body := strings.TrimSuffix(strings.TrimSpace(raw[braceIdx+1:]), "}")

	var fields []serdeField
	for _, entry := range strings.Split(body, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		colon := strings.Index(entry, ":")
		if colon == -1 {
			continue
		}
		rustName := strings.TrimSpace(entry[:colon])
		rustType := strings.TrimSpace(entry[colon+1:])
		fields = append(fields, serdeField{
			RustName: rustName,
			WireName: strings.TrimPrefix(rustName, "r#"),
			RustType: rustType,
		})
	}
	spec := serdeStructSpec{
		Name:         name,
		Fields:       fields,
		QualifySerde: true,
	}
	return formatStructSerialize(spec) + "\n\n" + formatStructDeserialize(spec)
}

func emitUnionSerialize(u UnionInfo) string {
	var b strings.Builder
	fmt.Fprintf(&b, "impl Serialize for %s {\n", u.Name)
	b.WriteString("    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>\n")
	b.WriteString("    where\n")
	b.WriteString("        S: serde::Serializer,\n")
	b.WriteString("    {\n")
	b.WriteString("        match self {\n")
	if u.Discriminator != "" {
		tagKey := rustutil.Quote(u.Discriminator)
		for _, m := range u.Members {
			fmt.Fprintf(&b, "            Self::%s(value) => serialize_tagged(serializer, %s, %s, value),\n",
				m.Name, tagKey, rustutil.Quote(m.TagValue))
		}
	} else {
		for _, t := range u.Types {
			fmt.Fprintf(&b, "            Self::%s(value) => value.serialize(serializer),\n", t)
		}
	}
	b.WriteString("        }\n")
	b.WriteString("    }\n")
	b.WriteString("}")
	return b.String()
}

func hasDiscriminatedUnions(unions []UnionInfo) bool {
	for _, u := range unions {
		if u.Discriminator != "" {
			return true
		}
	}
	return false
}

// taggedSerializerHelper is a zero-allocation serde::Serializer wrapper that
// writes a discriminator tag entry first and forwards every field of a member
// struct or map directly to the underlying SerializeMap without buffering into
// serde_json::Value.
const taggedSerializerHelper = `fn serialize_tagged<S, T>(
    serializer: S,
    tag_key: &'static str,
    tag_value: &'static str,
    value: &T,
) -> Result<S::Ok, S::Error>
where
    S: serde::Serializer,
    T: Serialize,
{
    value.serialize(TaggedSerializer {
        inner: serializer,
        tag_key,
        tag_value,
    })
}

struct TaggedSerializer<S> {
    inner: S,
    tag_key: &'static str,
    tag_value: &'static str,
}

struct TaggedMap<M> {
    map: M,
    tag_key: &'static str,
}

impl<M: serde::ser::SerializeMap> serde::ser::SerializeStruct for TaggedMap<M> {
    type Ok = M::Ok;
    type Error = M::Error;

    fn serialize_field<T>(&mut self, key: &'static str, value: &T) -> Result<(), Self::Error>
    where
        T: ?Sized + Serialize,
    {
        if key != self.tag_key {
            self.map.serialize_entry(key, value)?;
        }
        Ok(())
    }

    fn end(self) -> Result<Self::Ok, Self::Error> {
        self.map.end()
    }
}

impl<M: serde::ser::SerializeMap> serde::ser::SerializeMap for TaggedMap<M> {
    type Ok = M::Ok;
    type Error = M::Error;

    fn serialize_key<T>(&mut self, key: &T) -> Result<(), Self::Error>
    where
        T: ?Sized + Serialize,
    {
        self.map.serialize_key(key)
    }

    fn serialize_value<T>(&mut self, value: &T) -> Result<(), Self::Error>
    where
        T: ?Sized + Serialize,
    {
        self.map.serialize_value(value)
    }

    fn end(self) -> Result<Self::Ok, Self::Error> {
        self.map.end()
    }
}

impl<S: serde::Serializer> serde::Serializer for TaggedSerializer<S> {
    type Ok = S::Ok;
    type Error = S::Error;
    type SerializeSeq = serde::ser::Impossible<S::Ok, S::Error>;
    type SerializeTuple = serde::ser::Impossible<S::Ok, S::Error>;
    type SerializeTupleStruct = serde::ser::Impossible<S::Ok, S::Error>;
    type SerializeTupleVariant = serde::ser::Impossible<S::Ok, S::Error>;
    type SerializeMap = TaggedMap<S::SerializeMap>;
    type SerializeStruct = TaggedMap<S::SerializeMap>;
    type SerializeStructVariant = serde::ser::Impossible<S::Ok, S::Error>;

    fn serialize_bool(self, _v: bool) -> Result<Self::Ok, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_i8(self, _v: i8) -> Result<Self::Ok, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_i16(self, _v: i16) -> Result<Self::Ok, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_i32(self, _v: i32) -> Result<Self::Ok, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_i64(self, _v: i64) -> Result<Self::Ok, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_u8(self, _v: u8) -> Result<Self::Ok, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_u16(self, _v: u16) -> Result<Self::Ok, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_u32(self, _v: u32) -> Result<Self::Ok, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_u64(self, _v: u64) -> Result<Self::Ok, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_f32(self, _v: f32) -> Result<Self::Ok, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_f64(self, _v: f64) -> Result<Self::Ok, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_char(self, _v: char) -> Result<Self::Ok, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_str(self, _v: &str) -> Result<Self::Ok, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_bytes(self, _v: &[u8]) -> Result<Self::Ok, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_none(self) -> Result<Self::Ok, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_some<T: ?Sized + Serialize>(self, value: &T) -> Result<Self::Ok, Self::Error> {
        value.serialize(self)
    }
    fn serialize_unit(self) -> Result<Self::Ok, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_unit_struct(self, _name: &'static str) -> Result<Self::Ok, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_unit_variant(self, _name: &'static str, _idx: u32, _var: &'static str) -> Result<Self::Ok, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_newtype_struct<T: ?Sized + Serialize>(self, _name: &'static str, value: &T) -> Result<Self::Ok, Self::Error> {
        value.serialize(self)
    }
    fn serialize_newtype_variant<T: ?Sized + Serialize>(self, _name: &'static str, _idx: u32, _var: &'static str, _value: &T) -> Result<Self::Ok, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_seq(self, _len: Option<usize>) -> Result<Self::SerializeSeq, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_tuple(self, _len: usize) -> Result<Self::SerializeTuple, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_tuple_struct(self, _name: &'static str, _len: usize) -> Result<Self::SerializeTupleStruct, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_tuple_variant(self, _name: &'static str, _idx: u32, _var: &'static str, _len: usize) -> Result<Self::SerializeTupleVariant, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn serialize_map(self, len: Option<usize>) -> Result<Self::SerializeMap, Self::Error> {
        use serde::ser::SerializeMap as _;
        let mut map = self.inner.serialize_map(len.map(|n| n + 1))?;
        map.serialize_entry(self.tag_key, self.tag_value)?;
        Ok(TaggedMap {
            map,
            tag_key: self.tag_key,
        })
    }
    fn serialize_struct(self, _name: &'static str, len: usize) -> Result<Self::SerializeStruct, Self::Error> {
        use serde::ser::SerializeMap as _;
        let mut map = self.inner.serialize_map(Some(len + 1))?;
        map.serialize_entry(self.tag_key, self.tag_value)?;
        Ok(TaggedMap {
            map,
            tag_key: self.tag_key,
        })
    }
    fn serialize_struct_variant(self, _name: &'static str, _idx: u32, _var: &'static str, _len: usize) -> Result<Self::SerializeStructVariant, Self::Error> {
        Err(serde::ser::Error::custom("tagged union member must be a struct or map"))
    }
    fn is_human_readable(&self) -> bool {
        self.inner.is_human_readable()
    }
}`
