package pygen

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

const uuidPattern = `^([0-9A-Za-z]{1,22}|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$`

// pydanticSchemaOf is PydanticModelJSONSchema of typeName in the module
// Generate builds for schema.
func pydanticSchemaOf(t *testing.T, schema *ir.Schema, typeName string) ([]byte, error) {
	t.Helper()
	output, err := Generate(schema, Options{SchemaName: schema.Name})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	return PydanticModelJSONSchema(output, typeName)
}

// parameterContractFixture is the shape of a flow's parameter contract: a
// closed model that holds another, whose fields are a UUID and an optional
// string map, under snake_case names.
func parameterContractFixture() *ir.Schema {
	schema := ir.NewSchema("prefect-fixture", ir.SchemaKindGeneral)
	schema.Scalars["Identity.UUID"] = &ir.ScalarDef{
		Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString,
		Description:  "UUID v4 with automatic base62 encoding for client-facing APIs",
		Pattern:      uuidPattern,
		TypeMappings: map[string]string{"python": "str"},
	}
	schema.Scalars["Generic.StringMap"] = &ir.ScalarDef{
		Name: "Generic.StringMap", LanguagePrimitive: ir.LanguageString, HasCustomParse: true,
		Description:  "A string-to-string map stored as JSON",
		TypeMappings: map[string]string{"python": "Dict[str, str]", "json_schema": "object"},
	}
	schema.Types["IngestConnectorDispatch"] = &ir.TypeDef{
		Name: "IngestConnectorDispatch", Role: ir.RoleEmbeddedStruct, StrictJSON: true,
		Comment: "Prefect binds wire keys to Python parameter names, so these stay snake_case.",
		Fields: []*ir.FieldDef{
			{Name: "sync_job_id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			{Name: "trace_context", TypeRef: ir.TypeRef{Name: "Generic.StringMap"}},
		},
	}
	schema.Types["IngestConnectorFlowParameters"] = &ir.TypeDef{
		Name: "IngestConnectorFlowParameters", Role: ir.RoleEmbeddedStruct, StrictJSON: true,
		Fields: []*ir.FieldDef{
			{Name: "dispatch", TypeRef: ir.TypeRef{Name: "IngestConnectorDispatch"}, Required: true},
		},
	}
	return schema
}

// pydanticParameterContractSchema is what
// IngestConnectorFlowParameters.model_json_schema(by_alias=True) returns
// for the fixture's generated model, plus $schema, through
// json.dumps(indent=2, sort_keys=True). The pattern is the one scalars.py
// compiles: Python's dialect of the schema's, whose "$" is "\Z"
// (patterndialect).
const pydanticParameterContractSchema = `{
  "$defs": {
    "IngestConnectorDispatch": {
      "additionalProperties": false,
      "description": "Prefect binds wire keys to Python parameter names, so these stay snake_case.",
      "properties": {
        "sync_job_id": {
          "description": "UUID v4 with automatic base62 encoding for client-facing APIs",
          "pattern": "^([0-9A-Za-z]{1,22}|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})\\Z",
          "title": "Sync Job Id",
          "type": "string"
        },
        "trace_context": {
          "anyOf": [
            {
              "additionalProperties": {
                "type": "string"
              },
              "description": "A string-to-string map stored as JSON",
              "type": "object"
            },
            {
              "type": "null"
            }
          ],
          "default": null,
          "title": "Trace Context"
        }
      },
      "required": [
        "sync_job_id"
      ],
      "title": "IngestConnectorDispatch",
      "type": "object"
    }
  },
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "additionalProperties": false,
  "description": "IngestConnectorFlowParameters type",
  "properties": {
    "dispatch": {
      "$ref": "#/$defs/IngestConnectorDispatch"
    }
  },
  "required": [
    "dispatch"
  ],
  "title": "IngestConnectorFlowParameters",
  "type": "object"
}
`

// TestPydanticModelJSONSchemaOfAParameterContract pins the bytes of a
// parameter contract's schema: a deployment's stored schema is compared
// with them byte for byte, so they may not move.
func TestPydanticModelJSONSchemaOfAParameterContract(t *testing.T) {
	got, err := pydanticSchemaOf(t, parameterContractFixture(), "IngestConnectorFlowParameters")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != pydanticParameterContractSchema {
		t.Fatalf("schema differs from pydantic's\n--- got\n%s--- want\n%s", got, pydanticParameterContractSchema)
	}
}

// pydanticShapesFixture holds every shape PydanticModelJSONSchema supports:
// each standard scalar base with the Field rules it takes, the primitives,
// lists, lists of lists, maps, optional fields of each, and a model held
// alone, optional, in a list and in a map, under camelCase and snake_case
// names, with docs Python's docstring rules change.
func pydanticShapesFixture() *ir.Schema {
	schema := ir.NewSchema("shapes-fixture", ir.SchemaKindGeneral)
	minCount, maxCount := int64(1), int64(9007199254740991)
	minRatio, maxRatio := int64(0), int64(1)
	schema.Scalars["Identity.UUID"] = &ir.ScalarDef{
		Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString,
		Description: "UUID v4 → base62, “quoted” and \"plain\", café \\ backslash",
		Pattern:     uuidPattern, TypeMappings: map[string]string{"python": "str"},
	}
	schema.Scalars["Text.Slug"] = &ir.ScalarDef{
		Name: "Text.Slug", LanguagePrimitive: ir.LanguageString,
		Description: "A slug", MinLength: 2, MaxLength: 63, Pattern: `^[a-z0-9"\-]+$`, Example: "my-slug → x",
		TypeMappings: map[string]string{"python": "str"},
	}
	schema.Scalars["Generic.Int64"] = &ir.ScalarDef{
		Name: "Generic.Int64", LanguagePrimitive: ir.LanguageNumber,
		Description: "A whole number", Minimum: &minCount, Maximum: &maxCount, Example: "42",
		TypeMappings: map[string]string{"python": "int"},
	}
	schema.Scalars["Generic.Ratio"] = &ir.ScalarDef{
		Name: "Generic.Ratio", LanguagePrimitive: ir.LanguageNumber,
		Description: "A ratio", Minimum: &minRatio, Maximum: &maxRatio, TypeMappings: map[string]string{"python": "float"},
	}
	schema.Scalars["Generic.Flag"] = &ir.ScalarDef{
		Name: "Generic.Flag", LanguagePrimitive: ir.LanguageBoolean,
		TypeMappings: map[string]string{"python": "bool"},
	}
	schema.Scalars["Generic.StringMap"] = &ir.ScalarDef{
		Name: "Generic.StringMap", LanguagePrimitive: ir.LanguageString, HasCustomParse: true,
		Description: "A string-to-string map stored as JSON", Example: `{"b": "two", "a": "one"}`,
		TypeMappings: map[string]string{"python": "Dict[str, str]", "json_schema": "object"},
	}
	schema.Types["Leaf"] = &ir.TypeDef{
		Name: "Leaf", Role: ir.RoleEmbeddedStruct,
		Comment: "A leaf.\n\tIts second line is indented with a tab.\n\nIts last line follows a blank one.",
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			{Name: "slug", TypeRef: ir.TypeRef{Name: "Text.Slug"}},
			{Name: "count", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true},
			{Name: "ratio", TypeRef: ir.TypeRef{Name: "Generic.Ratio"}},
			{Name: "enabled", TypeRef: ir.TypeRef{Name: "Generic.Flag"}, Required: true},
			{Name: "labels", TypeRef: ir.TypeRef{Name: "Generic.StringMap"}, Required: true},
		},
	}
	schema.Types["Shapes"] = &ir.TypeDef{
		Name: "Shapes", Role: ir.RoleEmbeddedStruct, StrictJSON: true,
		Fields: []*ir.FieldDef{
			{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "subTitle", TypeRef: ir.TypeRef{Name: "string"}},
			{Name: "weight", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
			{Name: "is_ready", TypeRef: ir.TypeRef{Name: "boolean"}},
			{Name: "tags", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true},
			{Name: "optionalTags", TypeRef: ir.TypeRef{Name: "Text.Slug", IsArray: true}},
			{Name: "grid", TypeRef: ir.TypeRef{Name: "number", IsArray: true, IsArrayOfArrays: true}, Required: true},
			{Name: "counts", TypeRef: ir.TypeRef{Name: "Generic.Int64", IsMap: true}, Required: true},
			{Name: "optionalCounts", TypeRef: ir.TypeRef{Name: "Generic.Int64", IsMap: true}},
			{Name: "optionalLists", TypeRef: ir.TypeRef{Name: "string", IsArray: true, IsMap: true}},
			{Name: "leaf", TypeRef: ir.TypeRef{Name: "Leaf"}, Required: true},
			{Name: "optionalLeaf", TypeRef: ir.TypeRef{Name: "Leaf"}},
			{Name: "leaves", TypeRef: ir.TypeRef{Name: "Leaf", IsArray: true}, Required: true},
			{Name: "leafByName", TypeRef: ir.TypeRef{Name: "Leaf", IsMap: true}},
		},
	}
	return schema
}

// TestPydanticModelJSONSchemaIsPydantics: for every shape the function
// supports, its bytes are the ones Python writes from the generated
// package's model. It needs python3 with pydantic.
func TestPydanticModelJSONSchemaIsPydantics(t *testing.T) {
	pythonPath, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	if err := exec.Command(pythonPath, "-c", "import pydantic").Run(); err != nil {
		t.Skip("pydantic not available")
	}
	for _, fixture := range []struct {
		schema *ir.Schema
		models []string
	}{
		{parameterContractFixture(), []string{"IngestConnectorFlowParameters", "IngestConnectorDispatch"}},
		{pydanticShapesFixture(), []string{"Shapes", "Leaf"}},
	} {
		output, err := Generate(fixture.schema, Options{SchemaName: fixture.schema.Name})
		if err != nil {
			t.Fatalf("generate %s: %v", fixture.schema.Name, err)
		}
		dir := t.TempDir()
		if err := WriteTypes(output, dir); err != nil {
			t.Fatalf("write %s: %v", fixture.schema.Name, err)
		}
		script := strings.Join([]string{
			"import importlib, json, sys",
			"sys.path.insert(0, sys.argv[1])",
			"types = importlib.import_module(sys.argv[2] + '.types')",
			"out = {}",
			"for name in sys.argv[3:]:",
			"    schema = getattr(types, name).model_json_schema(by_alias=True)",
			"    schema['$schema'] = '" + JSONSchemaDraft202012 + "'",
			"    out[name] = json.dumps(schema, indent=2, sort_keys=True) + '\\n'",
			"json.dump(out, sys.stdout)",
		}, "\n")
		cmd := exec.Command(pythonPath, append([]string{"-c", script, dir, output.PythonModuleName}, fixture.models...)...)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		printed, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: python: %v\n%s", fixture.schema.Name, err, stderr.String())
		}
		var want map[string]string
		if err := json.Unmarshal(printed, &want); err != nil {
			t.Fatalf("%s: python's output: %v", fixture.schema.Name, err)
		}
		for _, model := range fixture.models {
			got, err := PydanticModelJSONSchema(output, model)
			if err != nil {
				t.Errorf("%s.%s: %v", fixture.schema.Name, model, err)
				continue
			}
			if string(got) != want[model] {
				t.Errorf("%s.%s differs from pydantic's\n--- got\n%s--- want\n%s", fixture.schema.Name, model, got, want[model])
			}
		}
	}
}

// TestPydanticModelJSONSchemaRefusesUnmodelledShapes: a shape whose schema
// the function does not model is an error that names it, not a schema
// Pydantic would not write.
func TestPydanticModelJSONSchemaRefusesUnmodelledShapes(t *testing.T) {
	cases := map[string]struct {
		edit func(*ir.Schema)
		want string
	}{
		"default": {
			edit: func(s *ir.Schema) {
				value := "\"x\""
				s.Types["IngestConnectorDispatch"].Fields[0].Default = &value
			},
			want: "@default is not supported",
		},
		"enum": {
			edit: func(s *ir.Schema) {
				s.Enums["Mode"] = &ir.EnumDef{Name: "Mode", Values: []ir.EnumValueDef{{Name: "A"}}}
				s.Types["IngestConnectorDispatch"].Fields[0].TypeRef = ir.TypeRef{Name: "Mode"}
			},
			want: "type Mode is not a scalar or a model of this schema",
		},
		"recursive": {
			edit: func(s *ir.Schema) {
				s.Types["IngestConnectorDispatch"].Fields[1].TypeRef = ir.TypeRef{Name: "IngestConnectorDispatch"}
			},
			want: "recursive model IngestConnectorDispatch",
		},
		"unknown root": {
			edit: func(s *ir.Schema) { delete(s.Types, "IngestConnectorFlowParameters") },
			want: "IngestConnectorFlowParameters is not a model",
		},
		"date-time scalar": {
			edit: func(s *ir.Schema) {
				s.Scalars["Temporal.DateTime"] = &ir.ScalarDef{
					Name: "Temporal.DateTime", LanguagePrimitive: ir.LanguageString,
					TypeMappings: map[string]string{"python": "datetime.datetime"},
				}
				s.Types["IngestConnectorDispatch"].Fields[0].TypeRef = ir.TypeRef{Name: "Temporal.DateTime"}
			},
			want: "scalar Temporal.DateTime is not a standard scalar",
		},
		"length on a map scalar": {
			edit: func(s *ir.Schema) { s.Scalars["Generic.StringMap"].MaxLength = 10 },
			want: "a length limit on a Dict[str, str] is not supported",
		},
		"fractional example": {
			edit: func(s *ir.Schema) { s.Scalars["Generic.StringMap"].Example = `{"a": 1.5}` },
			want: "is not an integer",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			schema := parameterContractFixture()
			tc.edit(schema)
			_, err := pydanticSchemaOf(t, schema, "IngestConnectorFlowParameters")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

// The expected values below are what CPython returns.
func TestPythonTitle(t *testing.T) {
	for name, want := range map[string]string{
		"sync_job_id": "Sync Job Id",
		"syncJobId":   "Syncjobid",
		"_version":    "Version",
		"abc2def":     "Abc2Def",
		"a__b":        "A  B",
		"URLPath":     "Urlpath",
	} {
		if got := pythonTitle(name); got != want {
			t.Errorf("pythonTitle(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestCleandocMatchesPydanticDescriptions(t *testing.T) {
	for doc, want := range map[string]string{
		// types.tmpl wraps the class doc in "\n    " ... "\n    ".
		"\n    One line.\n    ":                    "One line.",
		"\n    First line\n# second line\n    ":    "    First line\n# second line\n    ",
		"\n    Tab\there\n    ":                    "Tab here",
		"\n    Two\n    indented\n    lines\n    ": "Two\nindented\nlines",
	} {
		if got := cleandoc(doc); got != want {
			t.Errorf("cleandoc(%q) = %q, want %q", doc, got, want)
		}
	}
}

func TestWritePythonJSONEscapesLikeEnsureASCII(t *testing.T) {
	var buf bytes.Buffer
	if err := writePythonJSON(&buf, map[string]any{"k": "é😀\u007f<&>\x01\"\\\n", "e": map[string]any{}, "l": []any{}}, 0); err != nil {
		t.Fatal(err)
	}
	want := `{
  "e": {},
  "k": "\u00e9\ud83d\ude00\u007f<&>\u0001\"\\\n",
  "l": []
}`
	if buf.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", buf.String(), want)
	}
}
