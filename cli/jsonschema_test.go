package cli

import (
	"bytes"
	"encoding/json"
	"maps"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	validator "github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const loaderTestdata = "../loader/testdata/services"

// compileSchema asserts the emitted bytes are a JSON Schema the validator
// can compile.
func compileSchema(t *testing.T, data []byte, name string) {
	t.Helper()
	resource, err := validator.UnmarshalJSON(bytes.NewReader(data))
	require.NoError(t, err)
	compiler := validator.NewCompiler()
	require.NoError(t, compiler.AddResource(name, resource))
	_, err = compiler.Compile(name)
	require.NoError(t, err)
}

func TestJSONSchemaCommand(t *testing.T) {
	buf := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(buf)
	root.SetArgs([]string{"json-schema"})

	require.NoError(t, root.Execute())

	var doc map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &doc))
	assert.Contains(t, doc, "oneOf")
	assert.Contains(t, doc, "$defs")
	compileSchema(t, buf.Bytes(), "superschematic://schema-file.json")
}

func TestJSONSchemaCommand_Config(t *testing.T) {
	buf := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(buf)
	root.SetArgs([]string{"json-schema", "--config"})

	require.NoError(t, root.Execute())

	var doc map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &doc))
	assert.Equal(t, "superschematic://schema-config.schema.json", doc["$id"])
	compileSchema(t, buf.Bytes(), "superschematic://schema-config.schema.json")
}

// TestJSONSchemaCommand_CheckReport: --check-report prints the schema of
// what check --json writes, which names every field the document has and
// requires the ones it always has, and passes over one it does not name.
func TestJSONSchemaCommand_CheckReport(t *testing.T) {
	buf := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(buf)
	root.SetArgs([]string{"json-schema", "--check-report"})
	require.NoError(t, root.Execute())
	compileSchema(t, buf.Bytes(), "superschematic://cli/check-report.schema.json")

	type object struct {
		Required             []string                   `json:"required"`
		Properties           map[string]json.RawMessage `json:"properties"`
		AdditionalProperties json.RawMessage            `json:"additionalProperties"`
	}
	var doc struct {
		object
		Defs map[string]object `json:"$defs"`
	}
	require.NoError(t, json.Unmarshal(buf.Bytes(), &doc))
	for _, tc := range []struct {
		name   string
		value  any
		schema object
	}{
		{"report", checkReport{}, doc.object},
		{"service", checkServiceReport{}, doc.Defs["service"]},
		{"diagnostic", checkDiagnostic{}, doc.Defs["diagnostic"]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var fields, always []string
			for field := range reflect.TypeOf(tc.value).Fields() {
				name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
				fields = append(fields, name)
				if options != "omitempty" {
					always = append(always, name)
				}
			}
			assert.ElementsMatch(t, fields, slices.Collect(maps.Keys(tc.schema.Properties)))
			assert.ElementsMatch(t, always, tc.schema.Required)
			assert.Empty(t, tc.schema.AdditionalProperties, "a later version 1 document has fields this one has not")
		})
	}

	root = New(Config{})
	root.SetOut(new(bytes.Buffer))
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"json-schema", "--check-report", "--task-plan"})
	assert.ErrorContains(t, root.Execute(), "none of the others can be")
}

func TestBuildCommand_JSONService(t *testing.T) {
	buf := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(buf)
	root.SetArgs([]string{"build", filepath.Join(loaderTestdata, "fixture-db-json"), "--out", t.TempDir()})

	require.NoError(t, root.Execute())
	assert.Contains(t, buf.String(), "Loaded schema fixture-db (kind DB)")
}

func TestBuildCommand_YAMLService(t *testing.T) {
	buf := new(bytes.Buffer)
	root := New(Config{})
	root.SetOut(buf)
	root.SetArgs([]string{"build", filepath.Join(loaderTestdata, "fixture-general-yaml"), "--out", t.TempDir()})

	require.NoError(t, root.Execute())
	assert.Contains(t, buf.String(), "Loaded schema fixture-general (kind General)")
}
