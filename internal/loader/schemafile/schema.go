package schemafile

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"weak"

	invopop "github.com/invopop/jsonschema"
	validator "github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/jsonschemas"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// schemaResourceName is the meta-schema file name; Naming.MetaSchemaURL
// turns it into the $id the validator registers the schema-file JSON Schema
// under.
const schemaResourceName = "schema-file.json"

// generateDefinition reflects the on-disk document model into an exhaustive
// JSON Schema. The schema is generated from the Go structs so it can never
// drift from the IR: every object sets additionalProperties: false, so
// unknown keys and unknown decorator names are rejected.
//
// The registry supplies what the structs cannot: the schema kinds, the
// extension names and their decorators (closing every "extensions" slot),
// the sidecar documents (closing "documents"), the behaviors (closing a
// type's "behaviors" entries), @display's argument schema (a type's
// "display") and @paginated's (an operation's "page").
//
// The root is a oneOf over the multi-definition Document and the
// single-definition forms (a TypeDef, or an Enum / Union / Scalar /
// OperationSet file carrying a "kind" discriminator).
//
// With profiled set and a capability profile registered
// (registry.CapabilityProfile), the schema is narrowed to the profile: the
// kinds a document and a service reference may name, the behaviors and
// bundles a type may list, and the properties core decorators and type
// wrappers write (restrictToProfile). Without a profile the two documents
// are the same bytes.
func generateDefinition(reg *registry.Registry, profiled bool) ([]byte, error) {
	if _, ok := reg.CapabilityProfile(); !ok {
		profiled = false
	}
	kinds := reg.Kinds()
	if profiled {
		kinds = allowedKinds(reg)
	}
	r := &invopop.Reflector{Anonymous: true}
	reflected := r.Reflect(&Document{})

	raw, err := json.Marshal(reflected)
	if err != nil {
		return nil, fmt.Errorf("marshaling reflected schema: %w", err)
	}
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("decoding reflected schema: %w", err)
	}

	defs, ok := root["$defs"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("reflected schema has no $defs")
	}

	// Closed value sets the reflector cannot see (named string types are
	// inlined as plain strings).
	patches := []struct {
		def      string
		property string
		values   []string
	}{
		{"Document", "kind", kinds},
		{"ServiceRef", "kind", kinds},
		{"TypeDef", "role", roleNames()},
		{"ScalarDef", "languagePrimitive", []string{
			string(ir.LanguageString), string(ir.LanguageNumber),
			string(ir.LanguageBoolean), string(ir.LanguageObject),
		}},
		{"FieldDef", "httpMethod", []string{"GET", "POST", "PUT", "PATCH", "DELETE"}},
		{"FieldDef", "paramType", []string{"query"}},
		{"FieldDef", "conflictUnit", []string{
			ir.ConflictUnitAtomic, ir.ConflictUnitKeyed, ir.ConflictUnitJSONSchema, ir.ConflictUnitExcluded,
		}},
		{"GraphMemberConfig", "conflictUnit", []string{ir.ConflictUnitMember}},
		{"ServiceCallers", "mode", []string{string(ir.ServiceCallersRequire), string(ir.ServiceCallersAllow)}},
		{"MemoryStoreDeclaration", "kind", []string{
			string(ir.MemoryStoreChannel), string(ir.MemoryStoreCounter), string(ir.MemoryStoreClaim),
			string(ir.MemoryStoreSet),
		}},
		{"MemoryStorePart", "format", []string{
			string(ir.MemoryStorePartString), string(ir.MemoryStorePartInteger),
			string(ir.MemoryStorePartBoolean), string(ir.MemoryStorePartEnum),
		}},
		{"OperationDocs", "lifecycle", []string{
			string(ir.DocsLifecycleDraft), string(ir.DocsLifecycleExperimental),
			string(ir.DocsLifecycleActive), string(ir.DocsLifecycleDeprecated),
			string(ir.DocsLifecycleRetired),
		}},
		{"OperationDocs", "visibility", []string{
			string(ir.DocsVisibilityPublic), string(ir.DocsVisibilityInternal),
			string(ir.DocsVisibilityPreview),
		}},
		{"OperationDocs", "mappingStatus", []string{
			string(ir.DocsMappingStatusMapped), string(ir.DocsMappingStatusUncertain),
		}},
		{"OperationDocs", "replayMode", []string{
			string(ir.DocsReplayModeReadOnly), string(ir.DocsReplayModeIdempotent),
			string(ir.DocsReplayModeCompareAndSwap),
		}},
	}
	for _, p := range patches {
		if err := constrainProperty(defs, p.def, p.property, p.values); err != nil {
			return nil, err
		}
	}

	if err := addMCPInvocationProperty(defs, reg.ToolInvocationPolicy()); err != nil {
		return nil, err
	}

	if err := constrainEnumTitles(defs); err != nil {
		return nil, err
	}

	if err := constrainEnqueueConditionLists(defs); err != nil {
		return nil, err
	}

	if err := openGraphEpochValues(defs); err != nil {
		return nil, err
	}

	if err := closeExtensionSlots(defs, reg); err != nil {
		return nil, err
	}

	if err := closeBehaviors(defs, reg, profiled); err != nil {
		return nil, err
	}

	if err := closeBundles(defs, reg, profiled); err != nil {
		return nil, err
	}

	if err := behaviorWorkerQueue(defs); err != nil {
		return nil, err
	}

	if err := constrainEventSinks(defs); err != nil {
		return nil, err
	}

	if err := replaceDisplayDefs(defs, reg); err != nil {
		return nil, err
	}

	if err := replacePageDefs(defs, reg); err != nil {
		return nil, err
	}

	if err := addEncoderDefaults(defs); err != nil {
		return nil, err
	}

	if err := replaceCheckDefs(defs); err != nil {
		return nil, err
	}

	if err := replaceIndexKeyDef(defs); err != nil {
		return nil, err
	}

	// After every pass that reads a definition's properties, and before
	// the single-definition forms copy them.
	if profiled {
		if err := restrictToProfile(defs, reg); err != nil {
			return nil, err
		}
	}

	// Single-definition file forms: the definition shape plus a required
	// "kind" discriminator. A single TypeDef file needs no variant because
	// "role" is already a required TypeDef property.
	singles := []struct {
		fileDef string
		baseDef string
		kind    string
	}{
		{"EnumFile", "EnumDef", "Enum"},
		{"UnionFile", "UnionDef", "Union"},
		{"ScalarFile", "ScalarDef", "Scalar"},
		{"OperationSetFile", "OperationSet", "OperationSet"},
	}
	for _, s := range singles {
		variant, err := singleDefVariant(defs, s.baseDef, s.kind)
		if err != nil {
			return nil, err
		}
		defs[s.fileDef] = variant
	}

	delete(root, "$ref")
	n := reg.Naming()
	root["$id"] = n.MetaSchemaURL(schemaResourceName)
	root["title"] = n.SchemaLanguage + " schema file"
	root["description"] = "A " + n.SchemaLanguage + " source file in the JSON or YAML projection: a multi-definition document mirroring the Schema IR, or a single definition object."
	root["oneOf"] = []any{
		map[string]any{"$ref": "#/$defs/Document"},
		map[string]any{"$ref": "#/$defs/TypeDef"},
		map[string]any{"$ref": "#/$defs/EnumFile"},
		map[string]any{"$ref": "#/$defs/UnionFile"},
		map[string]any{"$ref": "#/$defs/ScalarFile"},
		map[string]any{"$ref": "#/$defs/OperationSetFile"},
	}

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

// constrainProperty sets an enum constraint on a named property of a $defs entry.
func constrainProperty(defs map[string]any, defName, property string, values []string) error {
	def, ok := defs[defName].(map[string]any)
	if !ok {
		return fmt.Errorf("generated schema is missing the %s definition", defName)
	}
	props, ok := def["properties"].(map[string]any)
	if !ok {
		return fmt.Errorf("generated schema definition %s has no properties", defName)
	}
	prop, ok := props[property].(map[string]any)
	if !ok {
		return fmt.Errorf("generated schema definition %s has no %q property", defName, property)
	}
	enum := make([]any, len(values))
	for i, v := range values {
		enum[i] = v
	}
	prop["enum"] = enum
	return nil
}

// constrainEnumTitles holds an enum member's title to its rule (D48,
// amended): ir.EnumTitlePattern, whose classes are explicit so Go, Ajv
// and Rust read it alike, and no "*/", the rule Schema.Validate holds the
// IR to. That two members of an enum take two titles, ignoring case, a
// JSON Schema cannot say: Schema.Validate, which the loader runs on every
// form, holds it.
func constrainEnumTitles(defs map[string]any) error {
	props, err := propertiesOf(defs, "EnumValueDef")
	if err != nil {
		return err
	}
	title, ok := props["title"].(map[string]any)
	if !ok {
		return fmt.Errorf("$defs/EnumValueDef has no title")
	}
	title["description"] = "The member's reader-facing label: no ASCII control character, U+2028 or U+2029, no space at either end, and no */."
	title["pattern"] = ir.EnumTitlePattern
	title["not"] = map[string]any{"pattern": `\*/`}
	return nil
}

// constrainEnqueueConditionLists types the elements of EnqueueCondition's
// `in` and `notIn` lists as string, number or boolean literals (#659): the
// reflector emits `items: true` for Go's `[]any`, which neither validates
// element types nor gives schemafiletypes a schema object.
func constrainEnqueueConditionLists(defs map[string]any) error {
	props, err := propertiesOf(defs, "EnqueueCondition")
	if err != nil {
		return err
	}
	for _, name := range []string{"in", "notIn"} {
		prop, ok := props[name].(map[string]any)
		if !ok {
			return fmt.Errorf("$defs/EnqueueCondition has no %q property", name)
		}
		prop["items"] = map[string]any{
			"oneOf": []any{
				map[string]any{"type": "string"},
				map[string]any{"type": "number"},
				map[string]any{"type": "boolean"},
			},
		}
	}
	return nil
}

// openGraphEpochValues writes the schema of the values an epoch step fills a
// column with and maps (@versionGraph epochs, #1254), any JSON value, as an
// object that says nothing: the reflector emits `true` for Go's `any`, which
// gives schemafiletypes no schema object.
func openGraphEpochValues(defs map[string]any) error {
	fill, err := propertiesOf(defs, "GraphEpochFill")
	if err != nil {
		return err
	}
	fill["value"] = map[string]any{}
	replace, err := propertiesOf(defs, "GraphEpochMap")
	if err != nil {
		return err
	}
	replace["values"] = map[string]any{
		"type":  "array",
		"items": map[string]any{"type": "array", "items": map[string]any{}},
	}
	return nil
}

// replaceCheckDefs writes the $defs of a @check's conditions, whose keys are
// the names of a type's fields beside the groups' (ir.CheckCondition), and
// of what a test compares with, a value or { field } (ir.CheckOperand). The
// reflector sees the Go structs, which their own JSON does not look like.
func replaceCheckDefs(defs map[string]any) error {
	value := []any{map[string]any{"type": "string"}, map[string]any{"type": "number"}, map[string]any{"type": "boolean"}}
	oneOf := func(ref string) map[string]any {
		return map[string]any{"oneOf": append([]any{map[string]any{"$ref": "#/$defs/" + ref}}, value...)}
	}
	conditions := map[string]any{"type": "array", "minItems": 1, "items": map[string]any{"$ref": "#/$defs/CheckCondition"}}
	fields := map[string]any{"type": "array", "minItems": 2, "uniqueItems": true, "items": map[string]any{"type": "string"}, "default": []any{}}
	for _, name := range []string{"CheckCondition", "CheckOperand", "CheckHas", "CheckTest"} {
		if _, ok := defs[name]; !ok {
			return fmt.Errorf("the reflected schema has no $defs/%s", name)
		}
	}
	defs["CheckCondition"] = map[string]any{
		"type":          "object",
		"minProperties": 1,
		"properties": map[string]any{
			ir.CheckAllOf: conditions, ir.CheckAnyOf: conditions, ir.CheckHasValue: map[string]any{"$ref": "#/$defs/CheckHas"},
		},
		"additionalProperties": oneOf("CheckTest"),
		"description":          "A condition over the fields of one value, all parts of which must hold: tests by the field's name, or a value the field must equal, and the groups allOf, anyOf and hasValue.",
	}
	defs["CheckHas"] = map[string]any{
		"type": "object", "minProperties": 1, "additionalProperties": false,
		"properties":  map[string]any{ir.CheckExactlyOne: fields, ir.CheckAllOrNone: fields},
		"description": "Which of several fields have a value, whatever it is: exactly one of them, or all or none. Each list that is set must hold.",
	}
	defs["CheckOperand"] = oneOf("CheckFieldRef")
	defs["CheckOperand"].(map[string]any)["description"] = "What a test compares a field with: another field of the value, or a value."
	defs["CheckFieldRef"] = map[string]any{
		"type": "object", "additionalProperties": false, "required": []any{"field"},
		"properties":  map[string]any{"field": map[string]any{"type": "string", "minLength": 1}},
		"description": "Another field of the value, by its name.",
	}
	props, err := propertiesOf(defs, "CheckTest")
	if err != nil {
		return err
	}
	for _, name := range []string{"in", "notIn"} {
		props[name] = map[string]any{"type": "array", "minItems": 1, "uniqueItems": true, "items": map[string]any{"oneOf": value}, "default": []any{}}
	}
	return nil
}

// replaceIndexKeyDef writes the $defs of an index's key, which is a field's
// name, after a minus sign in descending order, or an expression's object
// (ir.IndexKey). The reflector sees the Go struct, which its own JSON does
// not look like.
func replaceIndexKeyDef(defs map[string]any) error {
	if _, ok := defs["IndexKey"]; !ok {
		return fmt.Errorf("the reflected schema has no $defs/IndexKey")
	}
	defs["IndexKey"] = map[string]any{
		"oneOf": []any{
			map[string]any{"type": "string", "pattern": "^-?[^-]"},
			map[string]any{"$ref": "#/$defs/IndexExpression"},
		},
		"description": "A key of an index: a field's name, after a minus sign for descending order, or an expression over the table's columns.",
	}
	defs["IndexExpression"] = map[string]any{
		"type": "object", "additionalProperties": false, "required": []any{"fields", "expression"},
		"properties": map[string]any{
			"fields": map[string]any{
				"type": "array", "uniqueItems": true, "items": map[string]any{"type": "string"},
				"description": "The fields whose columns the expression reads, each once; none for one that reads none.",
			},
			"expression": map[string]any{"type": "string", "minLength": 1, "description": "The SQL expression whose value the key is, over the table's column names."},
			"ops":        map[string]any{"type": "string", "minLength": 1, "description": "The operator class of this key alone."},
			"desc":       map[string]any{"type": "boolean", "default": false, "description": "Orders the key from its highest value to its lowest."},
		},
		"description": "A key of an index that is an expression over the table's columns.",
	}
	return nil
}

// addMCPInvocationProperty adds the registry's invocation policy key to the
// mcp record, with its values as the enum and its default as the default,
// which the readers fill in for a visible tool that omits the key. The IR
// struct carries the policy without a fixed key (ir.MCPInvocation), so the
// reflector cannot see it.
func addMCPInvocationProperty(defs map[string]any, policy registry.ToolInvocationPolicy) error {
	props, err := propertiesOf(defs, "OperationMCP")
	if err != nil {
		return err
	}
	if _, taken := props[policy.Key]; taken {
		return fmt.Errorf("$defs/OperationMCP already has a %q property", policy.Key)
	}
	enum := make([]any, len(policy.Values))
	for i, value := range policy.Values {
		enum[i] = value
	}
	props[policy.Key] = map[string]any{"type": "string", "enum": enum, "default": policy.Default}
	return nil
}

// addEncoderDefaults gives every property the Go encoder omits at one value
// that value as its default: an omitempty string, bool or number that is
// not a pointer (its zero value) and an omitempty slice or map (empty). A
// decoded document holds no such value, since the decoder cannot tell it
// from an absent key, so a reader in another language that drops a
// property equal to its default writes the document as the Go reader
// decodes it. A raw JSON value (json.RawMessage, a behavior's config) is
// omitted when empty, which is how the readers store {} (see
// ir.CanonicalizeBehaviors), so its default is {}. A pointer keeps its zero
// value and has no default, and neither does a struct, which the encoder
// never omits. An omitempty interface (an environment's literal env value)
// is omitted when nil, so its default is null. OperationMCP's encoder omits
// its keys as its struct tags say.
func addEncoderDefaults(defs map[string]any) error {
	seen := map[reflect.Type]bool{}
	var visit func(t reflect.Type) error
	var visitFields func(t reflect.Type, defName string, props map[string]any) error
	visit = func(t reflect.Type) error {
		for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Map {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct || seen[t] {
			return nil
		}
		seen[t] = true
		props, err := propertiesOf(defs, t.Name())
		if err != nil {
			return err
		}
		return visitFields(t, t.Name(), props)
	}
	visitFields = func(t reflect.Type, defName string, props map[string]any) error {
		for i := range t.NumField() {
			field := t.Field(i)
			name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
			// An embedded struct with no key of its own (ir.ValueRules)
			// writes its keys beside the embedding struct's, as the encoder
			// and the reflector inline them.
			if field.Anonymous && name == "" && field.Type.Kind() == reflect.Struct {
				if err := visitFields(field.Type, defName, props); err != nil {
					return err
				}
				continue
			}
			// A jsonschema:"-" field is IR the loader writes (an Origin
			// marker), never a data-form key, so the reflected schema has
			// no property for it.
			schemaTag, _, _ := strings.Cut(field.Tag.Get("jsonschema"), ",")
			if !field.IsExported() || name == "-" || schemaTag == "-" {
				continue
			}
			if name == "" {
				name = field.Name
			}
			if err := visit(field.Type); err != nil {
				return err
			}
			omitted, ok := omittedValue(field.Type)
			if !ok || !slices.Contains(strings.Split(options, ","), "omitempty") {
				continue
			}
			prop, ok := props[name].(map[string]any)
			if !ok {
				return fmt.Errorf("$defs/%s has no %q property", defName, name)
			}
			prop["default"] = omitted
		}
		return nil
	}
	return visit(reflect.TypeFor[Document]())
}

// omittedValue is the value an omitempty field of type t is omitted at,
// and false for a type the encoder writes whatever its value.
func omittedValue(t reflect.Type) (any, bool) {
	if t == reflect.TypeFor[json.RawMessage]() {
		return map[string]any{}, true
	}
	switch t.Kind() {
	case reflect.String:
		return "", true
	case reflect.Bool:
		return false, true
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return 0, true
	case reflect.Slice:
		return []any{}, true
	case reflect.Map:
		return map[string]any{}, true
	case reflect.Interface:
		return nil, true
	}
	return nil, false
}

// singleDefVariant deep-copies a $defs entry and adds the required "kind"
// discriminator the single-definition file form carries.
func singleDefVariant(defs map[string]any, baseDef, kind string) (map[string]any, error) {
	base, ok := defs[baseDef].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("generated schema is missing the %s definition", baseDef)
	}
	raw, err := json.Marshal(base)
	if err != nil {
		return nil, err
	}
	var variant map[string]any
	if err := json.Unmarshal(raw, &variant); err != nil {
		return nil, err
	}
	props, ok := variant["properties"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("generated schema definition %s has no properties", baseDef)
	}
	props["kind"] = map[string]any{"const": kind}
	required, _ := variant["required"].([]any)
	variant["required"] = append(required, "kind")
	return variant, nil
}

func roleNames() []string {
	return []string{
		string(ir.RoleDBTable), string(ir.RoleAPIView), string(ir.RoleAPIInput),
		string(ir.RoleEmbeddedStruct), string(ir.RoleAPIOperationSet),
		string(ir.RoleTrait), string(ir.RoleProjection), string(ir.RoleQuery),
	}
}

// extensionSlots lists the $defs that carry an "extensions" property and
// the decorator targets whose specs may appear under each extension there.
// FieldDef serves both fields and operations (an operation is a FieldDef).
// The root Document has no decorator target: no decorator vocabulary exists
// for the schema root, so each registered extension's root value is an open
// object the extension owns.
var extensionSlots = []struct {
	def     string
	targets []registry.DecoratorTarget
}{
	{"Document", nil},
	{"TypeDef", []registry.DecoratorTarget{registry.TargetType}},
	{"FieldDef", []registry.DecoratorTarget{registry.TargetField, registry.TargetOperation}},
	{"OperationSet", []registry.DecoratorTarget{registry.TargetOperationSet}},
}

// closeExtensionSlots replaces every open "extensions" object with one
// closed to the registered extension names, each closed to that extension's
// decorators for the slot's targets (DecoratorSpec.Args, or {"const": true}
// for an argument-less decorator), and "documents" on the Document with an
// object closed to the registered document names and their schemas.
func closeExtensionSlots(defs map[string]any, reg *registry.Registry) error {
	for _, slot := range extensionSlots {
		props, err := propertiesOf(defs, slot.def)
		if err != nil {
			return err
		}
		if _, ok := props["extensions"]; !ok {
			return fmt.Errorf("$defs/%s has no extensions property", slot.def)
		}
		if slot.targets == nil {
			extProps := map[string]any{}
			for _, name := range reg.Extensions() {
				extProps[name] = map[string]any{"type": "object"}
			}
			props["extensions"] = closedObject(extProps)
			continue
		}
		byExt := map[string]map[string]any{}
		for _, name := range reg.Extensions() {
			byExt[name] = map[string]any{}
		}
		for _, spec := range reg.Decorators() {
			if spec.Extension == "" || !slices.Contains(slot.targets, spec.Target) {
				continue
			}
			args := any(map[string]any{"const": true})
			if spec.Args != nil {
				var decoded any
				if err := json.Unmarshal(spec.Args, &decoded); err != nil {
					return fmt.Errorf("decorator @%s Args: %w", spec.Name, err)
				}
				args = decoded
			}
			byExt[spec.Extension][spec.Name] = args
		}
		extProps := map[string]any{}
		for name, decorators := range byExt {
			extProps[name] = closedObject(decorators)
		}
		props["extensions"] = closedObject(extProps)
	}

	docProps, err := propertiesOf(defs, "Document")
	if err != nil {
		return err
	}
	documents := map[string]any{}
	for _, spec := range reg.Documents() {
		var schema any = map[string]any{"type": "object"}
		if spec.Schema != nil {
			var decoded any
			if err := json.Unmarshal(spec.Schema, &decoded); err != nil {
				return fmt.Errorf("document %q Schema: %w", spec.Name, err)
			}
			schema = decoded
		}
		documents[spec.Name] = schema
	}
	docProps["documents"] = closedObject(documents)
	return nil
}

// closeBehaviors replaces the reflected $defs/BehaviorRef, whose config is
// any JSON, with one closed to the registry's behaviors: name is one of the
// registered names, field names the anchor field of a field-anchored use
// and implements marks a use a table implements (D103), and each
// behavior's config is checked against its
// config schema, as a decorator's argument is checked against its Args. A
// behavior without a config schema takes none, which the empty closed
// object expresses ({} is also how an absent config is stored). A config
// schema that rejects {} makes the key required. With no behavior
// registered a type's behaviors list takes no entry (maxItems 0) and name
// has no enum, since JSON Schema asks for at least one value in an enum and
// ajv refuses an empty one. With profiled set, the behaviors are the ones
// the registry's capability profile allows.
func closeBehaviors(defs map[string]any, reg *registry.Registry, profiled bool) error {
	if _, ok := defs["BehaviorRef"]; !ok {
		return fmt.Errorf("generated schema is missing the BehaviorRef definition")
	}
	typeProps, err := propertiesOf(defs, "TypeDef")
	if err != nil {
		return err
	}
	list, ok := typeProps["behaviors"].(map[string]any)
	if !ok {
		return fmt.Errorf("$defs/TypeDef has no behaviors property")
	}
	behaviors := reg.Behaviors()
	if profiled {
		behaviors = slices.DeleteFunc(behaviors, func(b registry.Behavior) bool { return !reg.AllowsBehavior(b.Name) })
	}
	names := make([]any, 0, len(behaviors))
	branches := make([]any, 0, len(behaviors))
	for _, b := range behaviors {
		names = append(names, b.Name)
		config := any(closedObject(nil))
		if b.ConfigSchema != nil {
			if err := json.Unmarshal(b.ConfigSchema, &config); err != nil {
				return fmt.Errorf("behavior %s configSchema: %w", b.Name, err)
			}
			if b.Name == ir.WorkflowBehavior {
				if err := widenWorkflowTransitions(config); err != nil {
					return fmt.Errorf("behavior %s configSchema: %w", b.Name, err)
				}
			}
		}
		then := map[string]any{"properties": map[string]any{"config": config}}
		if b.ConfigRequired() {
			then["required"] = []any{"config"}
		}
		branches = append(branches, map[string]any{
			"if":   map[string]any{"properties": map[string]any{"name": map[string]any{"const": b.Name}}},
			"then": then,
		})
	}
	name := map[string]any{"type": "string"}
	if len(names) > 0 {
		name["enum"] = names
	} else {
		list["maxItems"] = 0
	}
	def := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []any{"name"},
		"properties": map[string]any{
			"name":       name,
			"field":      map[string]any{"type": "string"},
			"implements": map[string]any{"type": "boolean"},
			"config":     map[string]any{},
		},
	}
	if len(branches) > 0 {
		def["allOf"] = branches
	}
	defs["BehaviorRef"] = def
	return nil
}

// widenWorkflowTransitions widens Workflow's transitions[].from and
// transitions[].to in the schema-file JSON Schema so JSON and YAML schema
// files may list states in the short form (D109): either a string or a
// non-empty array of unique strings. The readers expand listed transitions on
// field-anchored and table-implemented uses before validating against
// Workflow's plain configSchema and before storing canonical IR.
func widenWorkflowTransitions(config any) error {
	obj, ok := config.(map[string]any)
	if !ok {
		return fmt.Errorf("expected an object schema")
	}
	props, ok := obj["properties"].(map[string]any)
	if !ok {
		return fmt.Errorf("missing properties")
	}
	transitions, ok := props["transitions"].(map[string]any)
	if !ok {
		return fmt.Errorf("missing transitions property")
	}
	items, ok := transitions["items"].(map[string]any)
	if !ok {
		return fmt.Errorf("missing transitions.items")
	}
	itemProps, ok := items["properties"].(map[string]any)
	if !ok {
		return fmt.Errorf("missing transitions.items.properties")
	}
	for _, key := range []string{"from", "to"} {
		end, ok := itemProps[key].(map[string]any)
		if !ok {
			return fmt.Errorf("missing transitions.items.properties.%s", key)
		}
		widened := map[string]any{
			"oneOf": []any{
				map[string]any{"type": "string"},
				map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "string"},
					"minItems":    1,
					"uniqueItems": true,
				},
			},
		}
		if desc, ok := end["description"]; ok {
			widened["description"] = desc
		}
		itemProps[key] = widened
	}
	return nil
}

// closeBundles replaces the reflected $defs/BundleRef, whose settings are
// any JSON, with one closed to the registry's bundles (D103, step 5): name
// is one of the registered names, and each bundle's settings are checked
// against its settings schema, as a behavior's config is against its
// config schema. A bundle without a settings schema takes none, which the
// empty closed object expresses; one whose schema rejects {} makes the
// key required. With no bundle registered a type's bundles list takes no
// entry (maxItems 0) and name has no enum. With profiled set, the bundles
// are the ones the registry's capability profile allows.
func closeBundles(defs map[string]any, reg *registry.Registry, profiled bool) error {
	if _, ok := defs["BundleRef"]; !ok {
		return fmt.Errorf("generated schema is missing the BundleRef definition")
	}
	typeProps, err := propertiesOf(defs, "TypeDef")
	if err != nil {
		return err
	}
	list, ok := typeProps["bundles"].(map[string]any)
	if !ok {
		return fmt.Errorf("$defs/TypeDef has no bundles property")
	}
	bundles := reg.Bundles()
	if profiled {
		bundles = slices.DeleteFunc(bundles, func(b registry.Bundle) bool { return !reg.AllowsBundle(b.Name) })
	}
	names := make([]any, 0, len(bundles))
	branches := make([]any, 0, len(bundles))
	for _, b := range bundles {
		names = append(names, b.Name)
		settings := any(closedObject(nil))
		if len(b.SettingsSchema) > 0 {
			if err := json.Unmarshal(b.SettingsSchema, &settings); err != nil {
				return fmt.Errorf("bundle %s settingsSchema: %w", b.Name, err)
			}
		}
		then := map[string]any{"properties": map[string]any{"settings": settings}}
		if b.SettingsRequired() {
			then["required"] = []any{"settings"}
		}
		branches = append(branches, map[string]any{
			"if":   map[string]any{"properties": map[string]any{"name": map[string]any{"const": b.Name}}},
			"then": then,
		})
	}
	name := map[string]any{"type": "string"}
	if len(names) > 0 {
		name["enum"] = names
	} else {
		list["maxItems"] = 0
	}
	def := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"required":             []any{"name"},
		"properties": map[string]any{
			"name":     name,
			"settings": map[string]any{},
		},
	}
	if len(branches) > 0 {
		def["allOf"] = branches
	}
	defs["BundleRef"] = def
	return nil
}

// behaviorWorkerQueue makes a worker's queue required unless it is a
// behavior worker (D103), whose queue the build adds: the reflected
// $defs/Worker requires queue, as an authored @worker names one. A
// behavior worker that names a queue too is the verification pass's to
// refuse, in its words.
func behaviorWorkerQueue(defs map[string]any) error {
	def, ok := defs["Worker"].(map[string]any)
	if !ok {
		return fmt.Errorf("generated schema is missing the Worker definition")
	}
	props, _ := def["properties"].(map[string]any)
	if _, ok := props["behaviorWorker"]; !ok {
		return fmt.Errorf("$defs/Worker has no behaviorWorker property")
	}
	required, _ := def["required"].([]any)
	kept := []any{}
	for _, name := range required {
		if name != "queue" {
			kept = append(kept, name)
		}
	}
	def["required"] = kept
	def["if"] = map[string]any{"not": map[string]any{"required": []any{"behaviorWorker"}}}
	def["then"] = map[string]any{"required": []any{"queue"}}
	return nil
}

// constrainEventSinks closes what a behavior worker's sink holds (#1096),
// which the reflector cannot see: a source of its map is a string of the
// source pattern (ir.EventSinkSourcePattern), so nothing but event.key,
// event.at, event.id or one payload field is one, and a constant is a
// string, a number or a boolean. A host sink's name is held to its
// pattern. The reflected map values are any string and any value.
func constrainEventSinks(defs map[string]any) error {
	props, err := propertiesOf(defs, "EventSink")
	if err != nil {
		return err
	}
	sources, ok := props["map"].(map[string]any)
	if !ok {
		return fmt.Errorf("$defs/EventSink has no map property")
	}
	sources["additionalProperties"] = map[string]any{"type": "string", "pattern": ir.EventSinkSourcePattern}
	constants, ok := props["constants"].(map[string]any)
	if !ok {
		return fmt.Errorf("$defs/EventSink has no constants property")
	}
	constants["additionalProperties"] = map[string]any{
		"oneOf": []any{
			map[string]any{"type": "string"},
			map[string]any{"type": "number"},
			map[string]any{"type": "boolean"},
		},
	}
	host, ok := props["host"].(map[string]any)
	if !ok {
		return fmt.Errorf("$defs/EventSink has no host property")
	}
	host["pattern"] = ir.EventSinkHostPattern
	return nil
}

// replaceDisplayDefs replaces the reflected $defs/TypeDisplay and
// $defs/DisplayState with the $defs of the registered @display spec's Args
// (D48), and $defs/FieldDisplay and $defs/DisplayCurrency with the field
// @display spec's (D48, amended), whose currency is a code or the
// reflected DisplayCurrency's object, a field: a type's display is the decorator's argument, so the data forms
// are held to the schema the TypeScript frontend holds the argument to,
// which says what the reflection cannot (at least one member, the state
// names, the transition keys, the closed tones). Each replacement must
// name the members the IR struct does, so the two cannot drift apart.
func replaceDisplayDefs(defs map[string]any, reg *registry.Registry) error {
	if err := replaceDefsWithArgs(defs, reg, "display", registry.TargetType, "TypeDisplay", "DisplayState"); err != nil {
		return err
	}
	return replaceDefsWithArgs(defs, reg, "display", registry.TargetField, "FieldDisplay", "DisplayCurrency")
}

// replacePageDefs replaces the reflected $defs/OperationPage with the
// $defs of the registered @paginated spec's Args (D60): an operation's page
// is the decorator's argument, so the data forms are held to the schema the
// TypeScript frontend holds it to, which bounds each limit. The
// replacement must name the members ir.OperationPage does, so the two
// cannot drift apart.
func replacePageDefs(defs map[string]any, reg *registry.Registry) error {
	return replaceDefsWithArgs(defs, reg, "paginated", registry.TargetOperation, "OperationPage")
}

// replaceDefsWithArgs replaces the reflected $defs names with the $defs of
// the Args of the decorator @name on target, refusing a replacement whose
// properties are not the reflected struct's.
func replaceDefsWithArgs(defs map[string]any, reg *registry.Registry, name string, target registry.DecoratorTarget, names ...string) error {
	spec, ok := reg.Decorator(name, target)
	if !ok || spec.Args == nil {
		return fmt.Errorf("the registry has no @%s decorator with Args", name)
	}
	var args struct {
		Defs map[string]map[string]any `json:"$defs"`
	}
	if err := json.Unmarshal(spec.Args, &args); err != nil {
		return fmt.Errorf("decorator @%s Args: %w", name, err)
	}
	for _, def := range names {
		reflected, err := propertiesOf(defs, def)
		if err != nil {
			return err
		}
		registered, _ := args.Defs[def]["properties"].(map[string]any)
		if !slices.Equal(slices.Sorted(maps.Keys(reflected)), slices.Sorted(maps.Keys(registered))) {
			return fmt.Errorf("@%s Args $defs/%s has the properties %v, but ir.%s has %v", name, def, slices.Sorted(maps.Keys(registered)), def, slices.Sorted(maps.Keys(reflected)))
		}
		defs[def] = args.Defs[def]
	}
	return nil
}

// closedObject is a JSON Schema object admitting exactly the given
// properties, all optional.
func closedObject(properties map[string]any) map[string]any {
	obj := map[string]any{"type": "object", "additionalProperties": false}
	if len(properties) > 0 {
		obj["properties"] = properties
	}
	return obj
}

func propertiesOf(defs map[string]any, defName string) (map[string]any, error) {
	def, ok := defs[defName].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("$defs/%s missing", defName)
	}
	props, ok := def["properties"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("$defs/%s has no properties", defName)
	}
	return props, nil
}

// compiled is the JSON Schema and its per-definition validators for one
// registry, built once per registry composition per process. bytes is the
// document `superschematic json-schema` prints, narrowed to the registry's
// capability profile when it has one. defs validate against the document
// that is not narrowed: the readers hold a file to the whole grammar, and
// the verification pass reports what the profile prohibits, by name and
// with the profile's (verify.CheckCapabilityProfile). With no profile the
// two are one document.
type compiled struct {
	once  sync.Once
	bytes []byte
	err   error
	defs  map[string]*validator.Schema
}

// compiledKey identifies a cache entry. The weak pointer lets a registry that
// is no longer referenced (test registries, mostly) be collected together with
// its compiled schema instead of pinning several megabytes each; the extension
// list makes a registry that gains an extension after its first Decode
// recompile rather than validate against the stale core-only schema, and the
// profile's name does the same for a registry that gains a capability
// profile.
type compiledKey struct {
	reg        weak.Pointer[registry.Registry]
	extensions string
	profile    string
}

var (
	compiledByRegistry sync.Map // compiledKey -> *compiled

	coreOnce     sync.Once
	coreRegistry *registry.Registry
)

// core is the registry the registry-less entry points (Decode, Merge,
// Definition) use: the core kinds and decorators under the default naming.
func core() *registry.Registry {
	coreOnce.Do(func() {
		coreRegistry = registry.New(naming.Default())
	})
	return coreRegistry
}

// orCore lets every *With entry point accept nil for the core registry.
func orCore(reg *registry.Registry) *registry.Registry {
	if reg == nil {
		return core()
	}
	return reg
}

// Definition returns the schema-file JSON Schema for the core registry.
// Callers holding a registry use DefinitionFor.
func Definition() ([]byte, error) {
	return DefinitionFor(core())
}

// DefinitionFor returns the canonical schema-file JSON Schema document for a
// registry (nil for the core one): what `superschematic json-schema` emits and what
// both readers validate against. For a registry with a capability profile
// it is narrowed to the profile, so an editor refuses what the profile
// prohibits; the readers validate against the document that is not, and
// the verification pass names the profile and the construct. The result is
// cached per registry.
func DefinitionFor(reg *registry.Registry) ([]byte, error) {
	c := ensureCompiled(orCore(reg))
	return c.bytes, c.err
}

// ensureCompiled generates the JSON Schema and compiles a validator per
// dispatchable definition, once per registry.
func ensureCompiled(reg *registry.Registry) *compiled {
	profile, _ := reg.CapabilityProfile()
	key := compiledKey{reg: weak.Make(reg), extensions: strings.Join(reg.Extensions(), ","), profile: profile.Name}
	entry, loaded := compiledByRegistry.LoadOrStore(key, &compiled{})
	if !loaded {
		runtime.AddCleanup(reg, func(k compiledKey) { compiledByRegistry.Delete(k) }, key)
	}
	c := entry.(*compiled)
	c.once.Do(func() {
		c.bytes, c.err = generateDefinition(reg, true)
		if c.err != nil {
			return
		}
		grammar := c.bytes
		if profile.Name != "" {
			if grammar, c.err = generateDefinition(reg, false); c.err != nil {
				return
			}
		}

		c.defs, c.err = definitionValidators(reg.Naming().MetaSchemaURL(schemaResourceName), grammar)
	})
	return c
}

// recentDefinitions holds the validators of the documents compiled last,
// by a document's URL and bytes. Registries that generate the same
// document share its validators: every core registry generates one
// document, and a process that builds a registry a load (the tests do,
// thousands of times) compiled it for each, several megabytes and most of
// the load's time. Only a few are kept, the one used longest ago dropped
// first, so registries with documents of their own (test registries,
// mostly) pin no more than that many between them. Validators are never
// written to.
var recentDefinitions struct {
	sync.Mutex
	entries []definitionEntry // most recently used first
}

type definitionEntry struct {
	url, document string
	defs          map[string]*validator.Schema
}

const recentDefinitionsKept = 4

// definitionValidators compiles a validator per dispatchable definition of
// the schema-file JSON Schema document registered under resourceURL, or
// returns the ones a registry with the same document compiled.
func definitionValidators(resourceURL string, document []byte) (map[string]*validator.Schema, error) {
	recentDefinitions.Lock()
	for i, entry := range recentDefinitions.entries {
		if entry.url == resourceURL && entry.document == string(document) {
			copy(recentDefinitions.entries[1:i+1], recentDefinitions.entries[:i])
			recentDefinitions.entries[0] = entry
			recentDefinitions.Unlock()
			return entry.defs, nil
		}
	}
	recentDefinitions.Unlock()

	defs, err := compileDefinitions(resourceURL, document)
	if err != nil {
		return nil, err
	}
	recentDefinitions.Lock()
	defer recentDefinitions.Unlock()
	entries := append([]definitionEntry{{url: resourceURL, document: string(document), defs: defs}}, recentDefinitions.entries...)
	if len(entries) > recentDefinitionsKept {
		entries = entries[:recentDefinitionsKept]
	}
	recentDefinitions.entries = entries
	return defs, nil
}

func compileDefinitions(resourceURL string, document []byte) (map[string]*validator.Schema, error) {
	compiler, err := jsonschemas.Compiler(resourceURL, document)
	if err != nil {
		return nil, fmt.Errorf("reading generated JSON Schema: %w", err)
	}
	defs := make(map[string]*validator.Schema)
	for _, defName := range []string{"Document", "TypeDef", "EnumFile", "UnionFile", "ScalarFile", "OperationSetFile"} {
		sch, err := compiler.Compile(resourceURL + "#/$defs/" + defName)
		if err != nil {
			return nil, fmt.Errorf("compiling generated JSON Schema (%s): %w", defName, err)
		}
		defs[defName] = sch
	}
	return defs, nil
}

// validateAgainstDef validates a JSON payload against one named definition of
// the schema-file JSON Schema. Dispatching to the specific definition (rather
// than the root oneOf) keeps validation errors pointed at the actual shape.
func validateAgainstDef(reg *registry.Registry, data []byte, defName, source string) error {
	c := ensureCompiled(reg)
	if c.err != nil {
		return c.err
	}
	sch, ok := c.defs[defName]
	if !ok {
		return fmt.Errorf("no compiled JSON Schema definition %q", defName)
	}
	if err := jsonschemas.Validate(sch, data); err != nil {
		return fmt.Errorf("%s: %w", source, err)
	}
	return nil
}
