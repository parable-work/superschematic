package rustgen

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The validators of a Rust types crate (src/validators.rs, D31) check a JSON
// value against its schema type as the generated TypeScript validators do
// (tsgen's validator_*.tmpl, D14): one error per failing value, named by the
// rule it breaks, at the value's wire path. Each check below names the
// TypeScript block it ports, so the two read side by side.

// Kinds of value a field holds, which decide the blocks of its check.
const (
	// fieldScalar is a semantic scalar, checked by its scalar validator.
	fieldScalar = "scalar"
	// fieldRichText is a RichText field's document (#1348), checked by the
	// schema runtime against the field's spec.
	fieldRichText = "richText"
	// fieldEnum is a local or imported enum, checked by its enum validator.
	fieldEnum = "enum"
	// fieldObject is another type this crate generates, validated nested.
	fieldObject = "object"
	// fieldSelf is the type itself: validated nested unless the type is
	// @strictJSON, as tsgen leaves it out of a strict type's nested types.
	fieldSelf = "self"
	// fieldPrimitive is a builtin string, number or boolean.
	fieldPrimitive = "primitive"
	// fieldUnion is a union with a validator (UnionValidator): its value is
	// validated as the member the union picks, as in TypeScript.
	fieldUnion = "union"
	// fieldVariant is a variant field (D149): its value is validated as the
	// member its sibling names (validate_<union>_by).
	fieldVariant = "variant"
	// fieldOther is anything else (an object type of a crate with no
	// validators, a union one of whose members has none, the object
	// primitive): only its presence is checked, as in TypeScript.
	fieldOther = "other"
)

// Kinds of scalar validator body.
const (
	scalarString     = "string"
	scalarNumber     = "number"
	scalarStructured = "structured"
	scalarOpaque     = "opaque"
)

// ValidatorsInfo is what validators.tmpl renders.
type ValidatorsInfo struct {
	// RuntimeCrate and RegistryExpr are how the module names the schema
	// runtime crate and the scalar registry.
	RuntimeCrate string
	RegistryExpr string

	Scalars []ScalarValidator
	Enums   []EnumValidator
	Types   []TypeValidator
	Unions  []UnionValidator

	// ReadSource is the structural predicate's tables and interpreter
	// (renderRustReads), "" without a union.
	ReadSource string

	// CallsCore is true when a scalar validator asks the scalar core for
	// its verdict (coerce_lenient), ParsesCore when one runs a scalar's
	// parse, ValidatesJSON when one hands the core a value's JSON text, and
	// NormalizesCore when prepare_<type> normalizes a string-backed scalar;
	// validators.rs then defines the helper and the crate depends on the
	// scalar crate.
	CallsCore      bool
	ParsesCore     bool
	ValidatesJSON  bool
	NormalizesCore bool
	// AnyUnionNormalizes is true when at least one union in Unions calls a
	// member's normalize_<type>, so MemberNormalize is emitted.
	AnyUnionNormalizes bool
}

// HasScalars reports whether validators.rs declares its scalars module.
func (v *ValidatorsInfo) HasScalars() bool { return len(v.Scalars) > 0 }

// ScalarValidator is validate_<scalar> and validate_<scalar>_required.
type ScalarValidator struct {
	Canonical string
	Fn        string
	Kind      string

	// TypeMessage is the message of the one type error for a value of
	// another JSON type.
	TypeMessage string

	// EmptyIsMissing is true for a scalar TypeScript holds as a plain
	// string: the required check takes "" for no value.
	EmptyIsMissing bool

	MinLength, MaxLength int
	// PatternStatic names the scalar's compiled pattern.
	PatternStatic, Pattern string

	ReservedWords                []string
	ReservedWordsCaseInsensitive bool
	ReservedWordsMatchPartial    bool

	IsInteger bool
	// Minimum and Maximum are the bounds as decimal integers, the form
	// their messages print, and MinimumF64 and MaximumF64 as f64 literals;
	// all empty when unset.
	Minimum, Maximum       string
	MinimumF64, MaximumF64 string

	// Structured is "object" or "array" for a JSON object or array scalar.
	Structured string

	// CoreValidate asks the scalar core once the rules pass; CoreParse runs
	// the scalar's parse on a JSON-shaped value. CoreValidateJSON hands an
	// any-JSON scalar's value to the core's validate as JSON text, as
	// superscalar's TypeScript binding validates Generic.JSON. CoreNormalize
	// rewrites string-backed scalars with HasCustomNormalize before validation
	// in prepare_<type>.
	CoreValidate     bool
	CoreParse        bool
	CoreValidateJSON bool
	CoreNormalize    bool
}

// HasRules reports whether the scalar's body checks its value against a
// rule of its own, and so needs it by name.
func (s ScalarValidator) HasRules() bool {
	switch s.Kind {
	case scalarString:
		return s.MinLength > 0 || s.MaxLength > 0 || s.Pattern != "" || len(s.ReservedWords) > 0
	case scalarNumber:
		return s.Minimum != "" || s.Maximum != ""
	}
	return false
}

// HasStrCheck reports whether this scalar emits a DOM-free `_str(&str)` check
// usable by both `validate_<scalar>` and streaming `parse_<type>_bytes`.
func (s ScalarValidator) HasStrCheck() bool {
	return s.Kind == scalarString && !s.CoreParse && !s.CoreValidateJSON
}

// HasNumCheck reports whether this scalar emits a DOM-free `_num(f64)` check
// usable by both `validate_<scalar>` and streaming `parse_<type>_bytes`.
func (s ScalarValidator) HasNumCheck() bool {
	return s.Kind == scalarNumber && !s.CoreValidate && !s.CoreParse && !s.CoreValidateJSON
}

// EnumValidator is validate_<enum> and validate_<enum>_required.
type EnumValidator struct {
	Name string
	Fn   string
	// RustPath is the enum's Rust type, whose ALL lists its values.
	RustPath string
}

// TypeValidator is validate_<type>, validate_<type>_required,
// prepare_<type> and parse_<type>.
type TypeValidator struct {
	Name        string
	Fn          string
	NormalizeFn string
	PrepareFn   string
	ParseFn     string
	FieldsID    string
	RustPath    string
	Strict      bool
	Fields      []FieldValidator
	Defaults    []FieldDefault
	Patterns    []PatternStatic
	// NeedsNormalize is true when normalize_<type> rewrites at least one
	// field or nested object/union.
	NeedsNormalize bool
	// AllowsUnknownFields is @allowUnknownFields (D87): prepare_<type>
	// drops the keys the type does not declare, whatever its caller's
	// policy.
	AllowsUnknownFields bool

	// ChecksID names the static that holds the type's @check declarations,
	// "" for a type with none. Checks are the declarations, each a Rust
	// literal of its JSON, and CheckRelations the to-one relations they
	// read, each a pair of the field and the related type's key.
	ChecksID       string
	Checks         []string
	CheckRelations []string

	// Stream holds the single-pass zero-DOM streaming plan for
	// parse_<type>_bytes when every field can be streamed directly; nil falls
	// back to serde_json::from_slice + parse_<type>.
	Stream *StreamTypeSpec
}

// CollectsErrors reports whether validate_<type> can add an error: a
// @strictJSON type's can, and so can that of a type with a @check or with a
// field that has a check of its own. Only then is its errors binding
// `let mut`: rustc's unused_mut lint warns about a `let mut` that nothing
// changes.
func (t TypeValidator) CollectsErrors() bool {
	if t.Strict || t.ChecksID != "" {
		return true
	}
	for _, f := range t.Fields {
		if f.HasChecks(t.Strict) {
			return true
		}
	}
	return false
}

// UnionValidator is validate_<union>, prepare_<union> and parse_<union>:
// a union's value is validated as the member the union picks, as the
// TypeScript validate<Union> validates it. A union gets one when every
// member has a validator of this crate or of its dependency's.
type UnionValidator struct {
	Name           string
	Fn             string
	PickFn         string
	NormalizeFn    string
	PrepareFn      string
	ParseFn        string
	RustPath       string
	NeedsNormalize bool
	// Discriminator is the field whose value names the member, when the
	// union dispatches by it; "" for a union serde decodes by shape.
	Discriminator string
	Members       []UnionMemberValidator

	// By and Arms make the union a variant union (D149), which writes
	// validate_<union>_by.
	By   string
	Arms []codegen.UnionArmIndex
}

// UnionMemberValidator is one member of a UnionValidator: its variant, the
// discriminator value that names it, its normalize_<type>, its prepare_<type>
// (which fills its defaults and validates it), and its parse_<type>_bytes (for
// zero-DOM discriminated union decoding).
type UnionMemberValidator struct {
	Variant      string
	TagValue     string
	NormalizeFn  string
	PrepareFn    string
	ParseBytesFn string
}

// FieldValidator is one field's checks in validate_<type>.
type FieldValidator struct {
	Name string
	Kind string

	Required, InternalMetadata      bool
	IsArray, IsArrayOfArrays, IsMap bool

	// OmitEmpty is a required list or map a writer leaves out when it is
	// empty (@omitEmpty): its checks run only when the key is there.
	OmitEmpty bool

	// Check is the validator a scalar or enum value runs, and Nested the
	// type validator of a nested object; both are Rust paths without the
	// _required suffix.
	Check  string
	Nested string

	// ElementRequired is whether a scalar or enum value inside the field
	// (an element, a map value) runs the required variant of Check.
	ElementRequired bool

	// Primitive is the runtime's type check of a builtin primitive field.
	Primitive string

	// By is a variant field's sibling, by its wire name (D149).
	By string

	// NormalizeScalar is the canonical scalar name to normalize in place when
	// the field holds a string-backed scalar with HasCustomNormalize.
	NormalizeScalar string
	// NormalizeNested is the Rust path to normalize_<type> / normalize_<union>
	// / normalize_<union>_by when a nested object/union/variant field needs
	// recursive scalar normalization.
	NormalizeNested string
	// FieldType is the schema type name referenced by this field, used to
	// compute recursive normalization closure in buildValidators.
	FieldType string

	// RichTextID names the static that checks a RichText field's document,
	// and RichTextSpec is the field's JSON Schema (#1348).
	RichTextID   string
	RichTextSpec string

	// RulesID names the field's own rules (fieldRules); empty for none.
	RulesID string
	Rules   []string
}

// HasChecks reports whether the field has any block in validate_<type>.
func (f FieldValidator) HasChecks(strict bool) bool {
	switch {
	case f.IsArray && !f.IsMap:
		return true
	case f.Kind == fieldScalar || f.Kind == fieldEnum || f.Kind == fieldPrimitive || f.Kind == fieldRichText:
		return true
	case f.Kind == fieldObject || f.Kind == fieldUnion || f.Kind == fieldVariant || (f.Kind == fieldSelf && !strict):
		return true
	case f.Required && !f.InternalMetadata:
		return true
	}
	return f.RulesID != ""
}

// FieldDefault is a @default a parse fills in, as JSON text.
type FieldDefault struct {
	Name string
	JSON string
}

// PatternStatic is a compiled pattern of a field rule.
type PatternStatic struct {
	ID     string
	Source string
}

// validatorInputs is what buildValidators reads from Generate.
type validatorInputs struct {
	schema        *ir.Schema
	scalars       []codegen.ScalarInfo
	rustScalars   []ScalarInfo
	types         []codegen.TypeInfo
	rustTypes     []TypeInfo
	localEnums    []codegen.EnumInfo
	importedEnums []codegen.EnumInfo
	// importedObjects maps an object type a dependency declares, and
	// generates with validators, to that dependency crate's validators
	// module, which a nested field of the type is validated with.
	importedObjects map[string]string
	// unions are the crate's own unions, and importedUnions maps a union a
	// dependency declares, whose crate validates it, to that crate's
	// validators module.
	unions         []UnionInfo
	importedUnions map[string]string
	// dependencies are the schemas a variant field's union (D149) may be
	// declared by.
	dependencies map[string]*ir.Schema
	// readModel is the structural predicate the unions pick their members
	// by (D31, amended), nil without a union.
	readModel  *codegen.ReadModel
	enumLookup codegen.EnumLookup
	naming     naming.Naming
}

// buildValidators builds the validators of every scalar the schema uses,
// every enum a type field holds, and every type the crate generates.
func buildValidators(in validatorInputs) *ValidatorsInfo {
	info := &ValidatorsInfo{
		RuntimeCrate: in.naming.SchemaRuntimeRustCrateIdent(),
		RegistryExpr: in.naming.ScalarRustRegistryExpr(),
	}

	scalarFns := map[string]string{}
	scalarsByCheck := map[string]ScalarValidator{}
	scalarRustTypes := map[string]string{}
	for _, rs := range in.rustScalars {
		scalarRustTypes[rs.CanonicalName] = rs.RustType
	}
	anyJSON := map[string]bool{}
	for _, s := range in.scalars {
		sv := buildScalarValidator(s, in.schema.Scalars[s.Name])
		info.Scalars = append(info.Scalars, sv)
		checkPath := "scalars::" + sv.Fn
		scalarFns[s.Name] = checkPath
		scalarsByCheck[checkPath] = sv
		anyJSON[s.Name] = s.Traits.IsAnyJSON
		info.CallsCore = info.CallsCore || sv.CoreValidate || sv.Kind == scalarStructured
		info.ParsesCore = info.ParsesCore || sv.CoreParse
		info.ValidatesJSON = info.ValidatesJSON || sv.CoreValidateJSON
	}

	enumFns := map[string]string{}
	enumsByCheck := map[string]EnumValidator{}
	for _, e := range in.localEnums {
		enumFns[e.Name] = validatorFnName(e.Name)
		ev := EnumValidator{Name: e.Name, Fn: enumFns[e.Name], RustPath: "crate::enums::" + e.Name}
		info.Enums = append(info.Enums, ev)
		enumsByCheck[ev.Fn] = ev
	}
	importedEnums := map[string]bool{}
	for _, e := range in.importedEnums {
		importedEnums[e.Name] = true
	}

	generated := map[string]bool{}
	for _, t := range in.types {
		generated[t.Name] = true
	}
	unionFns := map[string]string{}
	for name, module := range in.importedUnions {
		unionFns[name] = module + "::" + validatorFnName(name)
	}
	for _, u := range in.unions {
		uv, ok := buildUnionValidator(u, generated, in.importedObjects)
		if !ok {
			continue
		}
		info.Unions = append(info.Unions, uv)
		unionFns[u.Name] = uv.Fn
	}

	if in.readModel != nil {
		fns := make(map[string]string, len(scalarFns))
		for name, fn := range scalarFns {
			fns[name] = fn
		}
		normScalars := map[string]bool{}
		for _, sv := range info.Scalars {
			if sv.CoreNormalize {
				normScalars[sv.Canonical] = true
			}
		}
		denyUnknown := map[string]bool{}
		for name, td := range in.schema.Types {
			if td != nil && td.DenyUnknownFields {
				denyUnknown[name] = true
			}
		}
		for _, dep := range in.dependencies {
			if dep == nil {
				continue
			}
			for name, td := range dep.Types {
				if td != nil && td.DenyUnknownFields {
					denyUnknown[name] = true
				}
			}
		}
		info.ReadSource = renderRustReads(in.readModel, fns, normScalars, denyUnknown)
		for _, name := range in.readModel.ScalarNames() {
			if normScalars[name] {
				info.NormalizesCore = true
				break
			}
		}
	}

	rustTypesByName := make(map[string]*TypeInfo, len(in.rustTypes))
	for i := range in.rustTypes {
		rustTypesByName[in.rustTypes[i].Name] = &in.rustTypes[i]
	}

	for _, t := range in.types {
		tv := TypeValidator{
			Name:                t.Name,
			Fn:                  validatorFnName(t.Name),
			NormalizeFn:         "normalize_" + codegen.ToSnakeCase(t.Name),
			PrepareFn:           "prepare_" + codegen.ToSnakeCase(t.Name),
			ParseFn:             "parse_" + codegen.ToSnakeCase(t.Name),
			FieldsID:            constName(t.Name) + "_FIELDS",
			RustPath:            "crate::types::" + t.Name,
			Strict:              t.StrictJSON,
			AllowsUnknownFields: t.AllowUnknownFields,
		}
		if err := setChecks(&tv, t); err != nil {
			panic(err) // The loader has read each one from the same JSON.
		}
		rulesIDs := map[string]bool{}
		for _, f := range t.Fields {
			fv := FieldValidator{
				Name:             f.Name,
				FieldType:        f.Type,
				Required:         f.Required,
				InternalMetadata: f.InternalMetadata,
				IsArray:          f.IsArray,
				IsArrayOfArrays:  f.IsArrayOfArrays,
				IsMap:            f.IsMap,
				OmitEmpty:        f.OmitEmpty && f.Required && (f.IsArray || f.IsMap),
			}
			switch {
			case f.RichText != nil:
				fv.Kind = fieldRichText
				fv.RichTextID = RichTextStatic(t.Name, f.Name)
				fv.RichTextSpec = f.RichText.Spec
			case f.IsScalar && scalarFns[f.Type] != "":
				fv.Kind = fieldScalar
				fv.Check = scalarFns[f.Type]
				if sv, ok := scalarsByCheck[fv.Check]; ok && sv.CoreNormalize {
					fv.NormalizeScalar = sv.Canonical
				}
			case in.enumLookup != nil && in.enumLookup(f.Type):
				fv.Kind = fieldEnum
				if enumFns[f.Type] == "" && importedEnums[f.Type] {
					// An imported enum is aliased in types.rs; its validator
					// is generated here from the alias.
					enumFns[f.Type] = validatorFnName(f.Type)
					ev := EnumValidator{Name: f.Type, Fn: enumFns[f.Type], RustPath: "crate::types::" + f.Type}
					info.Enums = append(info.Enums, ev)
					enumsByCheck[ev.Fn] = ev
				}
				fv.Check = enumFns[f.Type]
			case !f.IsScalar && f.Type == t.Name:
				fv.Kind = fieldSelf
				fv.Nested = tv.Fn
			case !f.IsScalar && generated[f.Type]:
				fv.Kind = fieldObject
				fv.Nested = validatorFnName(f.Type)
			case !f.IsScalar && in.importedObjects[f.Type] != "":
				// A dependency's object type, validated by its own crate
				// (D14, amended).
				fv.Kind = fieldObject
				fv.Nested = in.importedObjects[f.Type] + "::" + validatorFnName(f.Type)
			case !f.IsScalar && unionFns[f.Type] != "" && variantBy(in, t.Name, f.Name) != "":
				// A variant field (D149): validated as the member its
				// sibling names.
				fv.Kind = fieldVariant
				fv.Nested = unionFns[f.Type] + "_by"
				fv.By = variantBy(in, t.Name, f.Name)
			case !f.IsScalar && unionFns[f.Type] != "":
				fv.Kind = fieldUnion
				fv.Nested = unionFns[f.Type]
			case primitiveCheck(f) != "":
				fv.Kind = fieldPrimitive
				fv.Primitive = primitiveCheck(f)
			default:
				fv.Kind = fieldOther
			}
			if fv.Check == "" && (fv.Kind == fieldScalar || fv.Kind == fieldEnum) {
				fv.Kind = fieldOther
			}
			// A value inside a field holds the field's requiredness, except
			// that a map value of an any-JSON scalar may be null (tsgen's
			// mapScalarValueRequired and mapArrayElementRequired).
			fv.ElementRequired = f.Required && (!f.IsMap || !anyJSON[f.Type])

			rules := fieldRules(f)
			digits := digitRuleExprs(f.Digits)
			if len(rules) > 0 || len(digits) > 0 {
				fv.RulesID = uniqueID(constName(t.Name)+"_"+constName(f.Name)+"_RULES", rulesIDs)
				for _, rule := range rules {
					expr, pattern := ruleExpr(rule, fv.RulesID)
					if pattern != nil {
						tv.Patterns = append(tv.Patterns, *pattern)
					}
					fv.Rules = append(fv.Rules, expr)
				}
				fv.Rules = append(fv.Rules, digits...)
			}
			tv.Fields = append(tv.Fields, fv)

			if literal, ok := defaultJSON(f, in.enumLookup, in.localEnums, in.importedEnums); ok {
				tv.Defaults = append(tv.Defaults, FieldDefault{Name: f.Name, JSON: literal})
			}
		}
		info.Types = append(info.Types, tv)
	}
	annotateNormalizations(info, in.importedObjects, in.importedUnions)
	annotateStreamTypeSpecs(info.Types, rustTypesByName, scalarsByCheck, scalarRustTypes, enumsByCheck)
	return info
}

// checksID names the static that holds a type's @check declarations.
func checksID(typeName string) string { return constName(typeName) + "_CHECKS" }

// setChecks gives tv the @check declarations of t.
func setChecks(tv *TypeValidator, t codegen.TypeInfo) error {
	if len(t.Checks) == 0 {
		return nil
	}
	tv.ChecksID = checksID(t.Name)
	for _, check := range t.Checks {
		declaration, err := codegen.CheckJSON(check, nil, true)
		if err != nil {
			return err
		}
		tv.Checks = append(tv.Checks, rustutil.RawString(declaration))
	}
	for _, read := range t.CheckReads {
		if read.RelatedKey != "" {
			tv.CheckRelations = append(tv.CheckRelations, "("+rustutil.Quote(read.Field.Name)+", "+rustutil.Quote(read.RelatedKey)+")")
		}
	}
	return nil
}

// annotateNormalizations computes the fixed-point closure of types and unions
// that need scalar normalization, wires NormalizeNested on nested fields, and
// sets NormalizesCore / AnyUnionNormalizes on info.
func annotateNormalizations(info *ValidatorsInfo, importedObjects, importedUnions map[string]string) {
	normalizes := make(map[string]bool)
	for name := range importedObjects {
		normalizes[name] = true
	}
	for name := range importedUnions {
		normalizes[name] = true
	}
	for i := range info.Types {
		for _, f := range info.Types[i].Fields {
			if f.NormalizeScalar != "" {
				normalizes[info.Types[i].Name] = true
				info.NormalizesCore = true
				break
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for i := range info.Types {
			t := &info.Types[i]
			if normalizes[t.Name] {
				continue
			}
			for _, f := range t.Fields {
				switch f.Kind {
				case fieldObject, fieldSelf, fieldUnion, fieldVariant:
					if normalizes[f.FieldType] {
						normalizes[t.Name] = true
						changed = true
					}
				}
				if normalizes[t.Name] {
					break
				}
			}
		}
		for i := range info.Unions {
			u := &info.Unions[i]
			if normalizes[u.Name] {
				continue
			}
			for _, m := range u.Members {
				if normalizes[m.Variant] {
					normalizes[u.Name] = true
					changed = true
					break
				}
			}
		}
	}

	normalizePath := make(map[string]string, len(info.Types)+len(info.Unions)+len(importedObjects)+len(importedUnions))
	for _, t := range info.Types {
		normalizePath[t.Name] = t.NormalizeFn
	}
	for _, u := range info.Unions {
		normalizePath[u.Name] = u.NormalizeFn
	}
	for name, module := range importedObjects {
		normalizePath[name] = module + "::normalize_" + codegen.ToSnakeCase(name)
	}
	for name, module := range importedUnions {
		normalizePath[name] = module + "::normalize_" + codegen.ToSnakeCase(name)
	}

	for i := range info.Types {
		t := &info.Types[i]
		for j := range t.Fields {
			f := &t.Fields[j]
			if f.NormalizeScalar != "" {
				t.NeedsNormalize = true
				continue
			}
			if !normalizes[f.FieldType] {
				continue
			}
			switch f.Kind {
			case fieldObject, fieldSelf, fieldUnion:
				if fn := normalizePath[f.FieldType]; fn != "" {
					f.NormalizeNested = fn
					t.NeedsNormalize = true
				}
			case fieldVariant:
				if fn := normalizePath[f.FieldType]; fn != "" {
					f.NormalizeNested = fn + "_by"
					t.NeedsNormalize = true
				}
			}
		}
	}
	for i := range info.Unions {
		u := &info.Unions[i]
		if normalizes[u.Name] {
			u.NeedsNormalize = true
			info.AnyUnionNormalizes = true
		}
	}
}

// variantBy is the wire name of the sibling that names the member of the
// variant field typeName.field (D149), or "" when the field is none.
func variantBy(in validatorInputs, typeName, field string) string {
	td := in.schema.Types[typeName]
	if td == nil {
		td = in.schema.Inputs[typeName]
	}
	if td == nil {
		return ""
	}
	for _, fd := range td.Fields {
		if fd != nil && fd.Name == field {
			if v := codegen.VariantFieldOf(td, fd, in.schema, in.dependencies); v != nil {
				return v.ByKey()
			}
		}
	}
	return ""
}

// buildUnionValidator builds a union's validator, or reports false when a
// member has no prepare_<type>: neither this crate nor its dependency's
// generates it with validators.
func buildUnionValidator(u UnionInfo, generated map[string]bool, importedObjects map[string]string) (UnionValidator, bool) {
	uv := UnionValidator{
		Name:          u.Name,
		Fn:            validatorFnName(u.Name),
		PickFn:        "pick_" + codegen.ToSnakeCase(u.Name),
		NormalizeFn:   "normalize_" + codegen.ToSnakeCase(u.Name),
		PrepareFn:     "prepare_" + codegen.ToSnakeCase(u.Name),
		ParseFn:       "parse_" + codegen.ToSnakeCase(u.Name),
		RustPath:      "crate::unions::" + u.Name,
		Discriminator: u.Discriminator,
		By:            u.By,
		Arms:          u.Arms,
	}
	for _, m := range u.Members {
		snake := codegen.ToSnakeCase(m.Name)
		normalize := "normalize_" + snake
		prepare := "prepare_" + snake
		parseBytes := "parse_" + snake + "_bytes"
		switch {
		case generated[m.Name]:
		case importedObjects[m.Name] != "":
			normalize = importedObjects[m.Name] + "::" + normalize
			prepare = importedObjects[m.Name] + "::" + prepare
			parseBytes = importedObjects[m.Name] + "::" + parseBytes
		default:
			return UnionValidator{}, false
		}
		uv.Members = append(uv.Members, UnionMemberValidator{
			Variant:      m.Name,
			TagValue:     m.TagValue,
			NormalizeFn:  normalize,
			PrepareFn:    prepare,
			ParseBytesFn: parseBytes,
		})
	}
	return uv, len(uv.Members) > 0
}

// buildScalarValidator ports tsgen's validator_scalar.tmpl for one scalar.
func buildScalarValidator(s codegen.ScalarInfo, def *ir.ScalarDef) ScalarValidator {
	symbol := strings.TrimSpace(s.Tokens.Symbol)
	if symbol == "" {
		symbol = s.Name
	}
	sv := ScalarValidator{
		Canonical:  s.Name,
		Fn:         validatorFnName(symbol),
		Kind:       scalarOpaque,
		Structured: s.Traits.StructuredJSON,
	}
	hasJSONParse := s.HasCustomParse && s.Traits.IsJSONLike
	tsType := typeScriptScalarType(s, def)
	sv.EmptyIsMissing = tsType == "string" || sv.Structured != ""

	switch {
	case sv.Structured != "":
		sv.Kind = scalarStructured
	case s.Primitive == ir.LanguageString && !hasJSONParse && !s.Traits.IsAnyJSON:
		sv.Kind = scalarString
		sv.TypeMessage = "expected string value"
		if tsType == "JSDate" {
			sv.TypeMessage = "expected a date-time string"
		}
		sv.MinLength, sv.MaxLength = s.MinLength, s.MaxLength
		if s.Pattern != "" {
			sv.Pattern = s.Pattern
			sv.PatternStatic = constName(symbol) + "_PATTERN"
		}
		sv.ReservedWordsCaseInsensitive = s.ReservedWordsCaseInsensitive
		sv.ReservedWordsMatchPartial = s.ReservedWordsMatchPartial
		for _, word := range s.ReservedWords {
			if s.ReservedWordsCaseInsensitive {
				word = strings.ToLower(word)
			}
			sv.ReservedWords = append(sv.ReservedWords, word)
		}
	case s.Primitive == ir.LanguageNumber:
		sv.Kind = scalarNumber
		sv.IsInteger = s.Traits.IsIntegerLike
		sv.TypeMessage = "must be a number"
		if sv.IsInteger {
			sv.TypeMessage = "must be an integer"
		}
		if s.Minimum != nil {
			sv.Minimum = strconv.FormatInt(*s.Minimum, 10)
			sv.MinimumF64 = sv.Minimum + "_f64"
		}
		if s.Maximum != nil {
			sv.Maximum = strconv.FormatInt(*s.Maximum, 10)
			sv.MaximumF64 = sv.Maximum + "_f64"
		}
	}
	sv.CoreValidateJSON = s.HasCustomValidate && s.Traits.IsAnyJSON
	sv.CoreValidate = s.HasCustomValidate && sv.Structured == "" && !sv.CoreValidateJSON
	sv.CoreParse = hasJSONParse && !s.HasCustomValidate && sv.Structured == ""
	sv.CoreNormalize = s.HasCustomNormalize && sv.Kind == scalarString && !s.Traits.IsDurationLike && !s.Traits.IsDateTimeLike
	return sv
}

// typeScriptScalarType is the type tsgen gives the scalar (its TSType): the
// scalar's typescript mapping, else the type tsgen's tsTypes.InferType gives its
// primitive, and JSDate for a date-time scalar whatever its mapping.
func typeScriptScalarType(s codegen.ScalarInfo, def *ir.ScalarDef) string {
	if s.Traits.IsDateTimeLike {
		return "JSDate"
	}
	if def != nil {
		if mapping, ok := def.TypeMappings["typescript"]; ok && mapping != "" {
			return mapping
		}
	}
	traits := codegen.GuessScalarTraits(s.Name)
	switch s.Primitive {
	case ir.LanguageString:
		if traits.IsDateTimeLike {
			return "JSDate"
		}
		if traits.IsJSONLike || traits.IsObjectLike || traits.IsLocationLike {
			return "object"
		}
		return "string"
	case ir.LanguageNumber:
		return "number"
	case ir.LanguageBoolean:
		return "boolean"
	}
	return "object"
}

// primitiveCheck is the runtime's type check of a field typed with a
// builtin primitive (tsgen's primitiveCheck), or "" for any other field.
func primitiveCheck(f codegen.FieldInfo) string {
	if f.IsScalar {
		return ""
	}
	switch f.Type {
	case codegen.PrimitiveString:
		return "expect_string"
	case codegen.PrimitiveNumber:
		return "expect_number"
	case codegen.PrimitiveBoolean:
		return "expect_boolean"
	}
	return ""
}

// fieldRules returns the field's own @validate rules that can fail for its
// type (tsgen's fieldRules and ruleApplies): not the required rule, and not
// the rules copied from its scalar, which the scalar validator checks.
func fieldRules(f codegen.FieldInfo) []codegen.ValidationRule {
	var rules []codegen.ValidationRule
	for _, rule := range f.Validations {
		if rule.Validator == "required" || rule.FromScalar || !ruleApplies(f, rule.Validator) {
			continue
		}
		rules = append(rules, rule)
	}
	return rules
}

// ruleApplies reports whether a rule can fail for a value of the field's
// type: a builtin primitive's value of another JSON type is "type", so a
// string rule applies to a string field only and a range rule to a number
// field only.
func ruleApplies(f codegen.FieldInfo, validator string) bool {
	stringRule := validator == "minLength" || validator == "maxLength" || validator == "pattern"
	rangeRule := validator == "min" || validator == "max"
	switch primitiveCheck(f) {
	case "expect_string":
		return !rangeRule
	case "expect_number":
		return !stringRule
	case "expect_boolean":
		return !stringRule && !rangeRule
	}
	return true
}

// ruleExpr renders one rule as a runtime Rule, with the static its pattern
// compiles into.
func ruleExpr(rule codegen.ValidationRule, rulesID string) (string, *PatternStatic) {
	message := rustutil.Quote(rule.Message)
	switch rule.Validator {
	case "minLength":
		return fmt.Sprintf("rt::Rule::MinLength(%d, %s)", intValue(rule.Value), message), nil
	case "maxLength":
		return fmt.Sprintf("rt::Rule::MaxLength(%d, %s)", intValue(rule.Value), message), nil
	case "listMin":
		return fmt.Sprintf("rt::Rule::ListMin(%d, %s)", intValue(rule.Value), message), nil
	case "listMax":
		return fmt.Sprintf("rt::Rule::ListMax(%d, %s)", intValue(rule.Value), message), nil
	case "min":
		return fmt.Sprintf("rt::Rule::Min(%s, %s)", f64Literal(floatValue(rule.Value)), message), nil
	case "max":
		return fmt.Sprintf("rt::Rule::Max(%s, %s)", f64Literal(floatValue(rule.Value)), message), nil
	case "in":
		return fmt.Sprintf("rt::Rule::In(&[%s], %s)", quotedMembers(rule, ", "), message), nil
	case "pattern":
		pattern := &PatternStatic{ID: strings.TrimSuffix(rulesID, "_RULES") + "_PATTERN", Source: fmt.Sprint(rule.Value)}
		return fmt.Sprintf("rt::Rule::Pattern(&%s, %s)", pattern.ID, message), pattern
	}
	return "", nil
}

// quotedMembers are the members Validate's in allows, as Rust strings.
func quotedMembers(rule codegen.ValidationRule, separator string) string {
	members, _ := rule.Value.([]string)
	out := make([]string, len(members))
	for i, member := range members {
		out[i] = rustutil.Quote(member)
	}
	return strings.Join(out, separator)
}

// digitRuleExprs renders a field's digit rules (D84) as runtime Rules,
// which check_value_rules checks on each value after the field's others.
func digitRuleExprs(d *codegen.DigitRules) []string {
	if d == nil {
		return nil
	}
	var exprs []string
	if d.Decimal {
		exprs = append(exprs,
			fmt.Sprintf("rt::Rule::Precision(%d, %s)", d.IntegerDigits, rustutil.Quote(d.PrecisionMessage())),
			fmt.Sprintf("rt::Rule::Scale(%d, %s)", d.Scale, rustutil.Quote(d.ScaleMessage())))
	}
	if d.Dimensions > 0 {
		exprs = append(exprs, fmt.Sprintf("rt::Rule::Dimensions(%d, %s)", d.Dimensions, rustutil.Quote(d.DimensionsMessage())))
	}
	return exprs
}

// defaultJSON is the field's @default as JSON text, for a parse to fill in
// when the key is missing: the literals tsgen and rustgen render, as JSON.
func defaultJSON(f codegen.FieldInfo, enumLookup codegen.EnumLookup, enumSets ...[]codegen.EnumInfo) (string, bool) {
	if f.Default == nil {
		return "", false
	}
	raw := *f.Default
	trimmed := strings.TrimSpace(raw)
	switch codegen.ClassifyDefault(f, enumLookup) {
	case codegen.DefaultLiteralBool:
		switch strings.ToLower(trimmed) {
		case "true", "false":
			return strings.ToLower(trimmed), true
		}
	case codegen.DefaultLiteralInt:
		if _, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
			return trimmed, true
		}
	case codegen.DefaultLiteralFloat:
		if v, err := strconv.ParseFloat(trimmed, 64); err == nil {
			return strconv.FormatFloat(v, 'g', -1, 64), true
		}
	case codegen.DefaultLiteralString:
		return rustutil.Quote(raw), true
	case codegen.DefaultLiteralEnum:
		for _, enums := range enumSets {
			for _, e := range enums {
				if e.Name != f.Type {
					continue
				}
				for _, v := range e.Values {
					if v.Name == raw || v.Value == raw {
						return rustutil.Quote(v.Value), true
					}
				}
			}
		}
	case codegen.DefaultLiteralEmptyArray:
		return "[]", true
	case codegen.DefaultLiteralEmptyMap:
		return "{}", true
	case codegen.DefaultLiteralJSON:
		return codegen.JSONDefault(raw)
	}
	return "", false
}

// validatorFnName is validate_<name> in snake case.
func validatorFnName(name string) string {
	return "validate_" + codegen.ToSnakeCase(name)
}

// constName is name as a Rust constant: SCREAMING_SNAKE_CASE of its
// letters and digits.
func constName(name string) string {
	snake := codegen.ToSnakeCase(name)
	var b strings.Builder
	for _, r := range strings.ToUpper(snake) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" || (out[0] >= '0' && out[0] <= '9') {
		out = "F_" + out
	}
	return out
}

// RichTextStatic is the static of validators.rs that checks the documents
// of a type's RichText field.
func RichTextStatic(typeName, field string) string {
	return constName(typeName) + "_" + constName(field) + "_RICH_TEXT"
}

// uniqueID returns id, or id with a numeric suffix when taken.
func uniqueID(id string, taken map[string]bool) string {
	candidate := codegen.UniqueName(id, "_", func(name string) bool { return taken[name] })
	taken[candidate] = true
	return candidate
}

// f64Literal renders v as a Rust f64 literal, in fixed notation so an
// integral value reads as one.
func f64Literal(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64) + "_f64"
}

// fieldChecksData is what the fieldChecks template renders: one field and
// whether its type is @strictJSON.
type fieldChecksData struct {
	Field  FieldValidator
	Strict bool
}

func fieldData(f FieldValidator, t TypeValidator) fieldChecksData {
	return fieldChecksData{Field: f, Strict: t.Strict}
}

func intValue(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}

func floatValue(v any) float64 {
	switch n := v.(type) {
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case float64:
		return n
	}
	return 0
}

// rustStrings renders values as the items of a Rust string slice literal.
func rustStrings(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = rustutil.Quote(value)
	}
	return strings.Join(quoted, ", ")
}

// fieldNames renders the fields' wire names as the items of a Rust string
// slice literal.
func fieldNames(fields []FieldValidator) string {
	names := make([]string, len(fields))
	for i, f := range fields {
		names[i] = f.Name
	}
	return rustStrings(names)
}
