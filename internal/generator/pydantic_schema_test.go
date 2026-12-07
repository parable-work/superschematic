package generator

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/pygen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// flowParametersFile is the file flowParametersExtension ships a model's
// schema in, in the Go types module and in the Python types module.
const flowParametersFile = "flow_parameters.schema.json"

// flowParametersExtension is an extension that ships the Pydantic schema of
// FlowParameters with a General service's types, as an extension that
// registers a flow's parameter schema does: its generator, appended to the
// General pipeline, runs after the types generator and writes the schema
// into the Go types module and the Python types module.
type flowParametersExtension struct{}

func (flowParametersExtension) Name() string { return "flows" }

func (flowParametersExtension) Register(r *registry.Registry) error {
	return r.RegisterGenerator(registry.GeneratorSpec{
		Name: "flowParameters", Extension: "flows", Kinds: []string{string(ir.SchemaKindGeneral)},
		Generate: func(c registry.GenerateContext) error {
			encoded, err := PydanticModelJSONSchema(c, "FlowParameters")
			if err != nil {
				return err
			}
			goDir := TypesDir(c.Options.OutputRoot, "go", c.Config.Name)
			for _, dir := range []string{goDir, PythonTypesModuleDir(c)} {
				if err := os.WriteFile(filepath.Join(dir, flowParametersFile), encoded, 0o644); err != nil {
					return err
				}
			}
			c.Done("flow-parameters", goDir)
			return nil
		},
	})
}

// flowParametersService is a General service with FlowParameters, a closed
// model that holds another, and the types outputs of languages.
func flowParametersService(languages ...string) (*ir.Schema, *schemaconfig.SchemaConfig) {
	schema := ir.NewSchema("flow-contracts", ir.SchemaKindGeneral)
	schema.Scalars["Identity.UUID"] = &ir.ScalarDef{
		Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString,
		Description:  "UUID v4 with automatic base62 encoding for client-facing APIs",
		Pattern:      `^[0-9a-fA-F-]{36}$`,
		TypeMappings: map[string]string{"python": "str", "go": "string"},
	}
	schema.Types["Dispatch"] = &ir.TypeDef{
		Name: "Dispatch", Role: ir.RoleEmbeddedStruct, StrictJSON: true,
		Fields: []*ir.FieldDef{
			{Name: "sync_job_id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			{Name: "attempt", TypeRef: ir.TypeRef{Name: "number"}},
		},
	}
	schema.Types["FlowParameters"] = &ir.TypeDef{
		Name: "FlowParameters", Role: ir.RoleEmbeddedStruct, StrictJSON: true,
		Fields: []*ir.FieldDef{{Name: "dispatch", TypeRef: ir.TypeRef{Name: "Dispatch"}, Required: true}},
	}
	types := map[string]any{}
	for _, language := range languages {
		types[language] = map[string]any{"enabled": true}
	}
	cfg := &schemaconfig.SchemaConfig{
		Name: "flow-contracts", Kind: ir.SchemaKindGeneral,
		Outputs: map[string]any{"types": types},
	}
	return schema, cfg
}

// TestAnExtensionShipsAModelsPydanticSchema: an extension's generator reads
// the Pydantic schema of a model of the service it generates
// (PydanticModelJSONSchema) and writes it into the Go types module and the
// Python types module (TypesDir, PythonTypesModuleDir). The files are
// there after the run and after a second run over the same output, which
// the types generator cleans first. With python3 and pydantic, the file
// the Python package holds is the schema Python writes from the package's
// own model, read the way a program reads a package's data.
func TestAnExtensionShipsAModelsPydanticSchema(t *testing.T) {
	reg := extensionRegistry(t, flowParametersExtension{})
	schema, cfg := flowParametersService("go", "python")
	root := t.TempDir()
	moduleName := pygen.ModuleNameFor(cfg.Name, reg.Naming())
	goDir := TypesDir(root, "go", cfg.Name)
	pyDir := filepath.Join(TypesDir(root, "python", cfg.Name), moduleName)

	var want []byte
	for run := 1; run <= 2; run++ {
		result, err := Run(schema, cfg, Options{OutputRoot: root, Registry: reg})
		if err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		if result.Outputs["flow-parameters"] != goDir {
			t.Fatalf("run %d: flow-parameters output = %q, want %q", run, result.Outputs["flow-parameters"], goDir)
		}
		for _, dir := range []string{goDir, pyDir} {
			got, err := os.ReadFile(filepath.Join(dir, flowParametersFile))
			if err != nil {
				t.Fatalf("run %d: %v", run, err)
			}
			if want == nil {
				want = got
			}
			if !bytes.Equal(got, want) {
				t.Errorf("run %d: %s/%s differs from the first file written", run, dir, flowParametersFile)
			}
		}
	}
	for _, line := range []string{
		`  "$schema": "https://json-schema.org/draft/2020-12/schema",`,
		`      "$ref": "#/$defs/Dispatch"`,
		`  "title": "FlowParameters",`,
	} {
		if !strings.Contains(string(want), line+"\n") {
			t.Errorf("the schema has no line %q:\n%s", line, want)
		}
	}
	if !bytes.HasSuffix(want, []byte("}\n")) {
		t.Errorf("the schema does not end with one newline:\n%q", want[max(0, len(want)-8):])
	}

	pythonPath, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}
	if err := exec.Command(pythonPath, "-c", "import pydantic").Run(); err != nil {
		t.Skip("pydantic not available")
	}
	script := strings.Join([]string{
		"import importlib, json, sys",
		"from importlib.resources import files",
		"sys.path.insert(0, sys.argv[1])",
		"model = importlib.import_module(sys.argv[2] + '.types').FlowParameters",
		"schema = model.model_json_schema(by_alias=True)",
		"schema['$schema'] = 'https://json-schema.org/draft/2020-12/schema'",
		"shipped = files(sys.argv[2]).joinpath(sys.argv[3]).read_text(encoding='utf-8')",
		"written = json.dumps(schema, indent=2, sort_keys=True) + '\\n'",
		"sys.exit(0 if shipped == written else 'the shipped schema is not the one Python writes:\\n' + written)",
	}, "\n")
	cmd := exec.Command(pythonPath, "-c", script, TypesDir(root, "python", cfg.Name), moduleName, flowParametersFile)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("python: %v\n%s", err, out)
	}
}

// TestPydanticModelJSONSchemaNeedsPythonTypes: a service that generates no
// Python types has no model the schema is of, and the run fails with that.
func TestPydanticModelJSONSchemaNeedsPythonTypes(t *testing.T) {
	reg := extensionRegistry(t, flowParametersExtension{})
	schema, cfg := flowParametersService("go")
	_, err := Run(schema, cfg, Options{OutputRoot: t.TempDir(), Registry: reg})
	want := "the Pydantic schema of FlowParameters: flow-contracts generates no Python types"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Run error = %v, want it to contain %q", err, want)
	}
}
