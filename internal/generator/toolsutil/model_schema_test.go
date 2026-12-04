package toolsutil

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	ir "github.com/parable-work/superschematic/ir"
)

const modelFixtureUUIDDescription = "A UUID, hyphenated or as a base62 handle."

// modelFixture is a small document save: a package with one list per
// kind of block, two kinds sharing a large nested shape, a revision
// reference union used twice, and a described field of a named type.
func modelFixture(t *testing.T) JSONSchemaObject {
	t.Helper()
	one := 1
	fields := map[string][]apigen.Param{
		"SaveInput": {
			{Name: "expectedVersion", Type: "Generic.Int64", Required: true},
			{Name: "pkg", Type: "Package", Required: true},
			{Name: "context", Type: "RevisionRef", Required: true},
			{Name: "previous", Type: "RevisionRef"},
			{Name: "home", Type: "Address", Description: "Where the document is filed."},
			{Name: "away", Type: "Address", Required: true},
		},
		"Package": {
			{Name: "pages", Type: "Page", IsArray: true},
			{Name: "panes", Type: "Pane", IsArray: true},
		},
		"Page": {
			{Name: "entityKey", Type: "Identity.UUID", Required: true},
			{Name: "name", Type: "string", Required: true, ValueRules: ir.ValueRules{ValidateMinLength: &one}},
			{Name: "manifest", Type: "Manifest"},
		},
		"Pane": {
			{Name: "entityKey", Type: "Identity.UUID", Required: true},
			{Name: "packageKey", Type: "Identity.UUID", Required: true},
			{Name: "manifest", Type: "Manifest"},
		},
		"Manifest": modelManifestFields(40),
		"ComposedRef": {
			{Name: "kind", Type: "string", Required: true},
			{Name: "refId", Type: "Identity.UUID", Required: true},
		},
		"CommitRef": {
			{Name: "kind", Type: "string", Required: true},
			{Name: "commitId", Type: "Identity.UUID", Required: true},
		},
		"Address": {
			{Name: "line", Type: "string", Required: true},
			{Name: "extra", Type: "Generic.JSON"},
		},
	}
	unions := map[string]apigen.ToolUnionInfo{
		"RevisionRef": {
			Discriminator: "kind",
			Members: []apigen.ToolUnionMemberInfo{
				{Name: "ComposedRef", DiscriminatorValue: "composed_ref"},
				{Name: "CommitRef", DiscriminatorValue: "composed_commit"},
			},
		},
	}
	scalars := map[string]apigen.ScalarJSONSchemaInfo{
		"string":        {Type: "string", Description: "A string value"},
		"Generic.Int64": {CanonicalName: "Generic.Int64", Type: "integer", Description: "A Generic.Int64 value"},
		"Generic.JSON":  {CanonicalName: "Generic.JSON", Type: "any", Description: "Any JSON value."},
		"Identity.UUID": {
			CanonicalName: "Identity.UUID", Type: "string",
			Pattern:     "^([0-9A-Za-z]{1,22}|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$",
			Description: modelFixtureUUIDDescription,
		},
	}
	path := []ToolPathParam{{Name: "rootRefId", TSName: "rootRefId", Type: "Identity.UUID"}}
	return BuildParametersSchema(path, nil, true, "SaveInput", fields, unions, nil, nil, false, scalars,
		func(name, tsName string) string {
			if tsName != "" {
				return tsName
			}
			return name
		},
		apigen.DefaultToolKeys(), nil, nil, nil)
}

func modelManifestFields(count int) []apigen.Param {
	fields := make([]apigen.Param, 0, count)
	for index := 0; index < count; index++ {
		fields = append(fields, apigen.Param{Name: "slot" + string(rune('A'+index%26)) + strings.Repeat("x", index/26), Type: "Identity.UUID"})
	}
	return fields
}

func decodeModelObject(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode %s: %v", raw, err)
	}
	return value
}

func resolveModelDefinition(defs map[string]any, node map[string]any) map[string]any {
	if ref, ok := node["$ref"].(string); ok {
		return defs[strings.TrimPrefix(ref, "#/$defs/")].(map[string]any)
	}
	return node
}

func TestModelInputSchemaWritesSharedShapesOnceAndDropsNameOnlyDescriptions(t *testing.T) {
	parameters := modelFixture(t)
	full, _ := json.Marshal(parameters)
	schema := BuildModelInputSchema(parameters, 0, 1_000_000)

	if schema.Full != nil || schema.Abbreviated != nil {
		t.Fatalf("a schema under budget was abbreviated: %v", schema.Abbreviated)
	}
	if len(schema.Short) >= len(full) {
		t.Fatalf("model schema is %d bytes, parameters %d", len(schema.Short), len(full))
	}
	text := string(schema.Short)
	for _, generated := range []string{
		"rootRefId parameter", "Page object", "Address object", "object union", "Array of",
		"A string value", "A Generic.Int64 value", "x-superschematic",
	} {
		if strings.Contains(text, generated) {
			t.Fatalf("model schema kept %q: %s", generated, text)
		}
	}
	if strings.Count(text, modelFixtureUUIDDescription) != 1 {
		t.Fatalf("an authored scalar description was not written exactly once: %s", text)
	}
	value := decodeModelObject(t, schema.Short)
	defs := value["$defs"].(map[string]any)
	for _, name := range []string{"Manifest", "Identity.UUID", "Address"} {
		if _, ok := defs[name]; !ok {
			t.Fatalf("shared shape %s is not a definition: %s", name, text)
		}
	}
	// The union is used twice, once nullable: the nullable use refers to
	// the same definition through anyOf.
	properties := value["properties"].(map[string]any)
	if properties["context"].(map[string]any)["$ref"] != "#/$defs/RevisionRef" {
		t.Fatalf("context = %v", properties["context"])
	}
	previous := properties["previous"].(map[string]any)["anyOf"].([]any)
	if previous[0].(map[string]any)["$ref"] != "#/$defs/RevisionRef" || previous[1].(map[string]any)["type"] != "null" {
		t.Fatalf("nullable union use = %v", properties["previous"])
	}
	// A union member keeps its fixed discriminator. The union is used
	// twice, so its members are definitions too.
	members := defs["RevisionRef"].(map[string]any)["oneOf"].([]any)
	member := resolveModelDefinition(defs, members[0].(map[string]any))
	kind := member["properties"].(map[string]any)["kind"].(map[string]any)
	if enum := kind["enum"].([]any); len(enum) != 1 || enum[0] != "composed_ref" {
		t.Fatalf("discriminator = %v", kind)
	}
	// A field's description of a named type is the field's: it sits beside
	// the reference, and the definition both fields share has none.
	home := properties["home"].(map[string]any)
	if home["description"] != "Where the document is filed." || home["anyOf"] == nil {
		t.Fatalf("home = %v, want the shared definition with the field's description", home)
	}
	if properties["away"].(map[string]any)["$ref"] != "#/$defs/Address" {
		t.Fatalf("away = %v", properties["away"])
	}
	address := defs["Address"].(map[string]any)
	if _, ok := address["description"]; ok {
		t.Fatalf("Address definition = %v, want no description", address)
	}
	// The internal any type writes every JSON type but null, as the
	// parameters do, and a nullable use adds null.
	extra := address["properties"].(map[string]any)["extra"].(map[string]any)
	anyOf, _ := extra["anyOf"].([]any)
	if len(anyOf) != 2 || anyOf[1].(map[string]any)["type"] != "null" {
		t.Fatalf("extra = %v", extra)
	}
	jsonValue := resolveModelDefinition(defs, anyOf[0].(map[string]any))
	if types, _ := json.Marshal(jsonValue["type"]); string(types) != `["object","array","string","number","boolean"]` {
		t.Fatalf("Generic.JSON = %v", jsonValue)
	}
}

func TestModelInputSchemaAbbreviatesTheLargestShapesToFitItsBudget(t *testing.T) {
	parameters := modelFixture(t)
	unlimited := BuildModelInputSchema(parameters, 0, 1_000_000)
	budget := len(unlimited.Short) - 200
	schema := BuildModelInputSchema(parameters, 0, budget)

	if len(schema.Short) > budget {
		t.Fatalf("short schema is %d characters, budget %d", len(schema.Short), budget)
	}
	if len(schema.Abbreviated) != 1 || schema.Abbreviated[0] != "Manifest" {
		t.Fatalf("abbreviated = %v, want the largest shape only", schema.Abbreviated)
	}
	short := decodeModelObject(t, schema.Short)
	stub := short["$defs"].(map[string]any)["Manifest"].(map[string]any)
	if stub["type"] != "object" || stub["properties"] != nil ||
		!strings.Contains(stub["description"].(string), `"Manifest"`) {
		t.Fatalf("stub = %v", stub)
	}
	// The containers stay visible: the package still lists its kinds.
	pkg := resolveModelDefinition(short["$defs"].(map[string]any), short["properties"].(map[string]any)["pkg"].(map[string]any))
	if kinds := pkg["properties"].(map[string]any); kinds["pages"] == nil || kinds["panes"] == nil {
		t.Fatalf("package lost its kinds: %v", pkg)
	}

	// The full form defines the abbreviated shape under the same name.
	full := decodeModelObject(t, schema.Full)
	manifest := full["$defs"].(map[string]any)["Manifest"].(map[string]any)
	if len(manifest["properties"].(map[string]any)) != 40 {
		t.Fatalf("full form did not restore Manifest: %v", manifest)
	}
	if string(schema.Full) != string(unlimited.Short) {
		t.Fatalf("full form differs from the unabbreviated schema:\n%s\n%s", schema.Full, unlimited.Short)
	}
}

func TestModelInputSchemaStopsWhenNothingIsLeftToAbbreviate(t *testing.T) {
	schema := BuildModelInputSchema(modelFixture(t), 10_000, 100)
	short := decodeModelObject(t, schema.Short)
	defs := short["$defs"].(map[string]any)
	pkg, ok := defs["Package"].(map[string]any)
	if !ok || pkg["properties"] != nil {
		t.Fatalf("the outermost shape was not abbreviated last: %v", defs)
	}
	for name := range defs {
		if name == "Manifest" || name == "Page" || name == "Pane" {
			t.Fatalf("a shape inside an abbreviated one is still listed: %s", name)
		}
	}
}

func TestToolOperationWritesAModelSchemaForAVisibleToolUnderABudget(t *testing.T) {
	parameters := modelFixture(t)
	visible := &ir.OperationMCP{Handle: "save_document", Description: "Saves a document."}
	hidden := &ir.OperationMCP{Handle: "save_document", Hidden: true, HiddenReason: "internal"}
	keys := apigen.DefaultToolKeys()

	if op := NewToolOperation("", nil, visible, nil, false, parameters, keys); op.ModelInputSchema != "" || op.ModelInputSchemaFull != "" {
		t.Fatalf("the core's default wrote a model schema: %s", op.ModelInputSchema)
	}
	keys.ModelInputSchemaBudget = 1_000_000
	for name, mcp := range map[string]*ir.OperationMCP{"hidden": hidden, "without @mcp": nil} {
		if op := NewToolOperation("", nil, mcp, nil, false, parameters, keys); op.ModelInputSchema != "" {
			t.Errorf("a tool %s has a model schema: %s", name, op.ModelInputSchema)
		}
	}
	op := NewToolOperation("", nil, visible, nil, false, parameters, keys)
	if op.ModelInputSchema != string(BuildModelInputSchema(parameters, 0, keys.ModelInputSchemaBudget).Short) || op.ModelInputSchemaFull != "" {
		t.Fatalf("model schema = %s, full %s", op.ModelInputSchema, op.ModelInputSchemaFull)
	}

	// The budget counts the tool's handle, description and guidance.
	docs := &ir.OperationDocs{UseWhen: strings.Repeat("u", 500)}
	fixed := ModelDefinitionFixedChars(visible.Handle, visible.Description, docs.UseWhen, "")
	keys.ModelInputSchemaBudget = fixed + len(op.ModelInputSchema)
	if got := NewToolOperation("", docs, visible, nil, false, parameters, keys); got.ModelInputSchemaFull != "" {
		t.Fatalf("a definition that fits its budget was abbreviated")
	}
	keys.ModelInputSchemaBudget--
	if got := NewToolOperation("", docs, visible, nil, false, parameters, keys); got.ModelInputSchemaFull == "" {
		t.Fatalf("a definition one character over its budget was not abbreviated")
	}
}

func TestModelDefinitionFixedCharsCountsTheRenderedDefinition(t *testing.T) {
	got := ModelDefinitionFixedChars("save_document", " Saves a document. ", "a draft changes", "")
	want := len(`{"description":"Saves a document.\nUse when: a draft changes","name":"save_document"}`) + len(`,"input_schema":`)
	if got != want {
		t.Fatalf("fixed chars = %d, want %d", got, want)
	}
}

// TestAnyJSONAlwaysNullWritesNullForEveryAnyProperty: under
// ToolKeys.AnyJSONAlwaysNull a property of the internal any type lists all
// six JSON types, nullable or not, at any depth, in the parameters and
// the model-facing schema; the core lists null only for a nullable one.
func TestAnyJSONAlwaysNullWritesNullForEveryAnyProperty(t *testing.T) {
	fields := map[string][]apigen.Param{
		"Input": {
			{Name: "payload", Type: "Generic.JSON", Required: true},
			{Name: "extra", Type: "Generic.JSON"},
			{Name: "items", Type: "Generic.JSON", IsArray: true, Required: true},
			{Name: "box", Type: "Box", Required: true},
		},
		"Box": {{Name: "inner", Type: "Generic.JSON", Required: true}},
	}
	scalars := map[string]apigen.ScalarJSONSchemaInfo{
		"Generic.JSON": {CanonicalName: "Generic.JSON", Type: "any", Description: "Any JSON value."},
	}
	build := func(always bool) JSONSchemaObject {
		keys := apigen.DefaultToolKeys()
		keys.AnyJSONAlwaysNull = always
		return BuildParametersSchema(nil, nil, true, "Input", fields, nil, nil, nil, false, scalars,
			func(name, _ string) string { return name }, keys, nil, nil, nil)
	}
	const five = `["object","array","string","number","boolean"]`
	const six = `["object","array","string","number","boolean","null"]`
	typesAt := func(t *testing.T, raw []byte, path ...string) string {
		t.Helper()
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			t.Fatal(err)
		}
		for _, key := range path {
			value = value.(map[string]any)[key]
		}
		encoded, _ := json.Marshal(value.(map[string]any)["type"])
		return string(encoded)
	}
	for _, tc := range []struct {
		always bool
		want   map[string]string
	}{
		{false, map[string]string{"payload": five, "extra": six, "items.items": five, "box.inner": five}},
		{true, map[string]string{"payload": six, "extra": six, "items.items": six, "box.inner": six}},
	} {
		parameters := build(tc.always)
		encoded, err := json.Marshal(parameters)
		if err != nil {
			t.Fatal(err)
		}
		model := BuildModelInputSchema(parameters, 0, 1_000_000).Short
		paths := map[string][]string{
			"payload":     {"properties", "payload"},
			"extra":       {"properties", "extra"},
			"items.items": {"properties", "items", "items"},
			"box.inner":   {"properties", "box", "properties", "inner"},
		}
		for name, want := range tc.want {
			if got := typesAt(t, encoded, paths[name]...); got != want {
				t.Errorf("always %t: parameters %s type = %s, want %s", tc.always, name, got, want)
			}
		}
		// The model schema writes Generic.JSON once, as a required property
		// shows it, and refers to it.
		modelValue := decodeModelObject(t, model)
		payload := modelValue["properties"].(map[string]any)["payload"].(map[string]any)
		if payload["$ref"] != "#/$defs/Generic.JSON" {
			t.Fatalf("always %t: model payload = %v", tc.always, payload)
		}
		if got := typesAt(t, model, "$defs", "Generic.JSON"); got != tc.want["payload"] {
			t.Errorf("always %t: model Generic.JSON type = %s, want %s", tc.always, got, tc.want["payload"])
		}
	}

	// DigestInternalTypes hashes the internal type either way.
	internal := func(always bool) string {
		digest, err := build(always).DigestJSON(true)
		if err != nil {
			t.Fatal(err)
		}
		return string(digest)
	}
	if internal(false) != internal(true) {
		t.Error("the internal-type digest form changes with AnyJSONAlwaysNull")
	}
}
