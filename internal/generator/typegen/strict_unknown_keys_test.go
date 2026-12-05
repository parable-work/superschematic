package typegen

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// strictKeysDependency is the schema strictKeysSchema imports: KeyRemote is
// an ordinary type and KeyRemoteLenient an @allowUnknownFields one that
// holds it.
func strictKeysDependency(t *testing.T) *ir.Schema {
	t.Helper()
	schema := ir.NewSchema("strict-keys-dep", ir.SchemaKindGeneral)
	addTypes(t, schema,
		`{"name":"KeyRemote","role":"EmbeddedStruct","fields":[{"name":"code","typeRef":{"name":"string"},"required":true}]}`,
		`{"name":"KeyRemoteLenient","role":"EmbeddedStruct","allowUnknownFields":true,"fields":[{"name":"code","typeRef":{"name":"string"},"required":true},{"name":"remote","typeRef":{"name":"KeyRemote"}}]}`,
	)
	return schema
}

// strictKeysSchema is fixture-db (for Generic.JSON) plus KeySettings, which
// holds KeyEntry in a list, an optional field and a map, the KeyShape union,
// a Generic.JSON field, the @allowUnknownFields KeyLenient, the @strictJSON
// KeyClosed and the two types of strictKeysDependency; and KeySettingsInput,
// whose optional fields are InputField wrappers.
func strictKeysSchema(t *testing.T) *ir.Schema {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-db"))
	if err != nil {
		t.Fatal(err)
	}
	addTypes(t, schema,
		`{"name":"KeySettings","role":"EmbeddedStruct","fields":[
			{"name":"name","typeRef":{"name":"string"},"required":true},
			{"name":"env","typeRef":{"name":"KeyEntry","isArray":true},"required":true},
			{"name":"sizing","typeRef":{"name":"KeyEntry","isArray":true}},
			{"name":"inner","typeRef":{"name":"KeyEntry"}},
			{"name":"byKey","typeRef":{"name":"KeyEntry","isMap":true}},
			{"name":"shape","typeRef":{"name":"KeyShape"}},
			{"name":"payload","typeRef":{"name":"Generic.JSON"}},
			{"name":"lenient","typeRef":{"name":"KeyLenient"}},
			{"name":"closed","typeRef":{"name":"KeyClosed"}},
			{"name":"remote","typeRef":{"name":"KeyRemote"}},
			{"name":"remoteLenient","typeRef":{"name":"KeyRemoteLenient"}}
		]}`,
		`{"name":"KeyEntry","role":"EmbeddedStruct","fields":[{"name":"name","typeRef":{"name":"string"},"required":true},{"name":"value","typeRef":{"name":"string"}}]}`,
		`{"name":"KeyLenient","role":"EmbeddedStruct","allowUnknownFields":true,"fields":[{"name":"code","typeRef":{"name":"string"},"required":true},{"name":"entry","typeRef":{"name":"KeyEntry"}}]}`,
		`{"name":"KeyClosed","role":"EmbeddedStruct","strictJSON":true,"fields":[{"name":"flag","typeRef":{"name":"boolean"},"required":true}]}`,
		`{"name":"KeyCircle","role":"EmbeddedStruct","fields":[{"name":"radius","typeRef":{"name":"number"},"required":true}]}`,
		`{"name":"KeySquare","role":"EmbeddedStruct","fields":[{"name":"side","typeRef":{"name":"number"},"required":true}]}`,
		`{"name":"KeySettingsInput","role":"APIInput","fields":[
			{"name":"entry","typeRef":{"name":"KeyEntry"}},
			{"name":"entries","typeRef":{"name":"KeyEntry","isArray":true}}
		]}`,
	)
	schema.Unions["KeyShape"] = &ir.UnionDef{Name: "KeyShape", Types: []string{"KeyCircle", "KeySquare"}}
	schema.Imports = append(schema.Imports, ir.Import{Package: "@schemas/strict-keys-dep", Types: []string{"KeyRemote", "KeyRemoteLenient"}})
	return schema
}

func addTypes(t *testing.T, schema *ir.Schema, encoded ...string) {
	t.Helper()
	for _, text := range encoded {
		var model ir.TypeDef
		if err := json.Unmarshal([]byte(text), &model); err != nil {
			t.Fatal(err)
		}
		schema.Types[model.Name] = &model
	}
}

// TestGeneratedStrictDecodersRefuseUndeclaredKeysAtAnyDepth generates a
// types module and the module it imports, drops a test into it and runs it.
// FromJSON, FromYAML and FromMapStrict refuse a key no field reads at the
// root, in a nested object, a list item, a map value, a union member, an
// optional field, an InputField and a type of the imported module, and the
// error names the key's path. A Generic.JSON field keeps any key. An
// @allowUnknownFields type drops its undeclared keys, at the root, nested,
// and in the imported module, while an ordinary type inside it still
// refuses one. A @strictJSON type refuses as before. A key that differs from
// a declared one in case alone is read, as encoding/json reads it.
// FromJSONNonStrict, FromYAMLNonStrict, FromMap and json.Unmarshal accept
// everything they accepted before. A variant field (D149) is checked
// against the member its sibling names.
func TestGeneratedStrictDecodersRefuseUndeclaredKeysAtAnyDepth(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated-module test run in -short mode")
	}
	paths := testpaths.Local(t)
	root := filepath.Join(t.TempDir(), "types", "go")

	dependency := strictKeysDependency(t)
	depOut, err := Generate(dependency, Options{SchemaName: "strict-keys-dep", ModulePath: "example.com/schemas/types/go/strict-keys-dep"})
	if err != nil {
		t.Fatal(err)
	}
	depDir := filepath.Join(root, "strict-keys-dep")
	if err := SetReplacePaths(depOut, paths, depDir); err != nil {
		t.Fatal(err)
	}
	if err := WriteTypes(depOut, depDir); err != nil {
		t.Fatal(err)
	}

	out, err := Generate(strictKeysSchema(t), Options{
		SchemaName:        "strict-keys",
		ModulePath:        "example.com/schemas/types/go/strict-keys",
		Dependencies:      map[string]*ir.Schema{"strict-keys-dep": dependency},
		DependencyModules: map[string]string{"strict-keys-dep": "example.com/schemas/types/go/strict-keys-dep"},
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "strict-keys")
	if err := SetReplacePaths(out, paths, dir); err != nil {
		t.Fatal(err)
	}
	if err := WriteTypes(out, dir); err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(filepath.Join(dir, "types.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"Entry InputField[*KeyEntry]", "Entries InputField[[]KeyEntry]", "Inner *KeyEntry", "ByKey map[string]*KeyEntry", "Shape KeyShape", "Payload *GenericJSON"} {
		if !strings.Contains(strings.Join(strings.Fields(string(source)), " "), field) {
			t.Fatalf("types.go has no field %q; the test no longer covers it", field)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "strict_keys_test.go"), []byte("package "+out.PackageName+"\n"+strictKeysProgram), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, moduleDir := range []string{depDir, dir} {
		tidy := exec.Command("go", "mod", "tidy")
		tidy.Dir = moduleDir
		if output, err := tidy.CombinedOutput(); err != nil {
			t.Skipf("go mod tidy failed (likely offline): %v\n%s", err, output)
		}
	}
	command := exec.Command("go", "test", "-count=1", "-run", "^TestStrictKeys$", ".")
	command.Dir = dir
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("generated strict decoders: %v\n%s", err, output)
	}
	vet := exec.Command("go", "vet", ".")
	vet.Dir = dir
	if output, err := vet.CombinedOutput(); err != nil {
		t.Fatalf("go vet: %v\n%s", err, output)
	}

	t.Run("variant field", func(t *testing.T) {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-variant-field-db"))
		if err != nil {
			t.Fatal(err)
		}
		out, err := Generate(schema, Options{SchemaName: "fixture-variant-field-db", ModulePath: "example.com/schemas/types/go/fixture-variant-field-db"})
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(t.TempDir(), "fixture-variant-field-db")
		if err := SetReplacePaths(out, paths, dir); err != nil {
			t.Fatal(err)
		}
		if err := WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "variant_keys_test.go"), []byte("package "+out.PackageName+"\n"+variantKeysProgram), 0o600); err != nil {
			t.Fatal(err)
		}
		tidy := exec.Command("go", "mod", "tidy")
		tidy.Dir = dir
		if output, err := tidy.CombinedOutput(); err != nil {
			t.Skipf("go mod tidy failed (likely offline): %v\n%s", err, output)
		}
		command := exec.Command("go", "test", "-count=1", "-run", "^TestVariantKeys$", ".")
		command.Dir = dir
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("generated strict decoders: %v\n%s", err, output)
		}
	})
}

// strictKeysProgram is the test strict-keys runs.
const strictKeysProgram = `
import (
	"encoding/json"
	"strings"
	"testing"
)

type decoder func([]byte) error

func viaMap(decode func(map[string]any) error) decoder {
	return func(data []byte) error {
		var value map[string]any
		if err := json.Unmarshal(data, &value); err != nil {
			return err
		}
		return decode(value)
	}
}

func strictDecoders() map[string]decoder {
	return map[string]decoder{
		"KeySettingsFromJSON":       func(data []byte) error { _, err := KeySettingsFromJSON(data); return err },
		"KeySettingsFromYAML":       func(data []byte) error { _, err := KeySettingsFromYAML(data); return err },
		"KeySettingsFromMapStrict":  viaMap(func(value map[string]any) error { _, err := KeySettingsFromMapStrict(value); return err }),
		"(*KeySettings).FromJSON":   func(data []byte) error { var s KeySettings; return s.FromJSON(data) },
		"(*KeySettings).FromYAML":   func(data []byte) error { var s KeySettings; return s.FromYAML(data) },
		"(*KeySettings).FromMapStrict": viaMap(func(value map[string]any) error { var s KeySettings; return s.FromMapStrict(value) }),
	}
}

func lenientDecoders() map[string]decoder {
	return map[string]decoder{
		"KeySettingsFromJSONNonStrict": func(data []byte) error { _, err := KeySettingsFromJSONNonStrict(data); return err },
		"KeySettingsFromYAMLNonStrict": func(data []byte) error { _, err := KeySettingsFromYAMLNonStrict(data); return err },
		"KeySettingsFromMap":           viaMap(func(value map[string]any) error { _, err := KeySettingsFromMap(value); return err }),
		"json.Unmarshal":               func(data []byte) error { var s KeySettings; return json.Unmarshal(data, &s) },
	}
}

func TestStrictKeys(t *testing.T) {
	refused := []struct{ payload, path string }{
		{` + "`" + `{"name":"s","env":[],"sizing":[],"extra":true}` + "`" + `, "extra"},
		{` + "`" + `{"name":"s","env":[{"name":"a","valeu":"1"}]}` + "`" + `, "env[0].valeu"},
		{` + "`" + `{"name":"s","env":[],"sizing":[{"name":"a"},{"name":"b","x":1}]}` + "`" + `, "sizing[1].x"},
		{` + "`" + `{"name":"s","env":[],"inner":{"name":"a","x":1}}` + "`" + `, "inner.x"},
		{` + "`" + `{"name":"s","env":[],"byKey":{"k":{"name":"a","x":1}}}` + "`" + `, "byKey.k.x"},
		{` + "`" + `{"name":"s","env":[],"shape":{"radius":1,"x":1}}` + "`" + `, "shape.x"},
		{` + "`" + `{"name":"s","env":[],"lenient":{"code":"c","future":1,"entry":{"name":"a","x":1}}}` + "`" + `, "lenient.entry.x"},
		{` + "`" + `{"name":"s","env":[],"remote":{"code":"c","x":1}}` + "`" + `, "remote.x"},
		{` + "`" + `{"name":"s","env":[],"remoteLenient":{"code":"c","future":1,"remote":{"code":"c","x":1}}}` + "`" + `, "remoteLenient.remote.x"},
	}
	for _, c := range refused {
		for name, decode := range strictDecoders() {
			err := decode([]byte(c.payload))
			if err == nil || !strings.Contains(err.Error(), "json: unknown field \""+c.path+"\"") {
				t.Errorf("%s(%s) = %v, want unknown field %q", name, c.payload, err, c.path)
			}
		}
		for name, decode := range lenientDecoders() {
			if err := decode([]byte(c.payload)); err != nil {
				t.Errorf("%s refused %s: %v", name, c.payload, err)
			}
		}
	}

	accepted := []string{
		` + "`" + `{"name":"s","env":[],"payload":{"anything":{"deep":[1,{"k":true}]}}}` + "`" + `,
		` + "`" + `{"name":"s","env":[],"lenient":{"code":"c","future":1,"Code":"x","entry":{"name":"a"}}}` + "`" + `,
		` + "`" + `{"name":"s","env":[],"remoteLenient":{"code":"c","future":1,"remote":{"code":"c"}}}` + "`" + `,
		` + "`" + `{"Name":"s","ENV":[{"NAME":"a","Value":"1"}],"shape":{"side":2},"byKey":{"k":{"name":"b"}}}` + "`" + `,
	}
	for _, payload := range accepted {
		for name, decode := range strictDecoders() {
			if err := decode([]byte(payload)); err != nil {
				t.Errorf("%s refused %s: %v", name, payload, err)
			}
		}
		for name, decode := range lenientDecoders() {
			if err := decode([]byte(payload)); err != nil {
				t.Errorf("%s refused %s: %v", name, payload, err)
			}
		}
	}
	settings, err := KeySettingsFromJSON([]byte(accepted[0]))
	if err != nil {
		t.Fatal(err)
	}
	if encoded, _ := json.Marshal(settings.Payload); !strings.Contains(string(encoded), "anything") || !strings.Contains(string(encoded), "deep") {
		t.Errorf("the Generic.JSON field lost its keys: %s", encoded)
	}
	settings, err = KeySettingsFromJSON([]byte(accepted[1]))
	if err != nil {
		t.Fatal(err)
	}
	if settings.Lenient == nil || settings.Lenient.Code != "c" {
		t.Errorf("the lenient type read %+v", settings.Lenient)
	}
	if encoded, _ := json.Marshal(settings.Lenient); strings.Contains(string(encoded), "future") {
		t.Errorf("the lenient type kept an undeclared key: %s", encoded)
	}
	settings, err = KeySettingsFromJSON([]byte(accepted[3]))
	if err != nil {
		t.Fatal(err)
	}
	if settings.Name != "s" || len(settings.Env) != 1 || settings.Env[0].Name != "a" {
		t.Errorf("keys that differ in case alone were not read: %+v", settings)
	}

	// The @strictJSON type refuses its undeclared key on every path, with
	// the error its own decoding gives.
	closed := ` + "`" + `{"name":"s","env":[],"closed":{"flag":true,"x":1}}` + "`" + `
	for name, decode := range strictDecoders() {
		if err := decode([]byte(closed)); err == nil || !strings.Contains(err.Error(), "decode KeyClosed: unknown field \"x\"") {
			t.Errorf("%s(%s) = %v", name, closed, err)
		}
	}
	for name, decode := range lenientDecoders() {
		if err := decode([]byte(closed)); err == nil {
			t.Errorf("%s accepted %s", name, closed)
		}
	}
	if _, err := KeyClosedFromJSON([]byte(` + "`" + `{"flag":true,"x":1}` + "`" + `)); err == nil || err.Error() != "strict decode KeyClosed from JSON: strict decode KeyClosed from map: decode KeyClosed: unknown field \"x\". Its fields are flag" {
		t.Errorf("KeyClosedFromJSON = %v", err)
	}

	// An @allowUnknownFields type at the root drops its own keys and refuses
	// one of an ordinary type inside it.
	if lenient, err := KeyLenientFromJSON([]byte(` + "`" + `{"code":"c","future":1,"entry":{"name":"a"}}` + "`" + `)); err != nil || lenient.Code != "c" {
		t.Errorf("KeyLenientFromJSON = %+v, %v", lenient, err)
	}
	if _, err := KeyLenientFromYAML([]byte("code: c\nfuture: 1\nentry:\n  name: a\n  x: 1\n")); err == nil || !strings.Contains(err.Error(), "json: unknown field \"entry.x\"") {
		t.Errorf("KeyLenientFromYAML = %v, want unknown field entry.x", err)
	}

	// An InputField is checked through its value; null and absent are not.
	for payload, path := range map[string]string{
		` + "`" + `{"entry":{"name":"a","x":1}}` + "`" + `:                 "entry.x",
		` + "`" + `{"entries":[{"name":"a"},{"name":"b","x":1}]}` + "`" + `: "entries[1].x",
	} {
		if _, err := KeySettingsInputFromJSON([]byte(payload)); err == nil || !strings.Contains(err.Error(), "json: unknown field \""+path+"\"") {
			t.Errorf("KeySettingsInputFromJSON(%s) = %v, want unknown field %q", payload, err, path)
		}
		if _, err := KeySettingsInputFromJSONNonStrict([]byte(payload)); err != nil {
			t.Errorf("KeySettingsInputFromJSONNonStrict refused %s: %v", payload, err)
		}
	}
	for _, payload := range []string{` + "`" + `{"entry":null}` + "`" + `, ` + "`" + `{}` + "`" + `, ` + "`" + `{"entry":{"name":"a"},"entries":[]}` + "`" + `} {
		if _, err := KeySettingsInputFromJSON([]byte(payload)); err != nil {
			t.Errorf("KeySettingsInputFromJSON refused %s: %v", payload, err)
		}
	}
}
`

// variantKeysProgram is the test fixture-variant-field-db runs: a review
// step's result is a ReviewResult, which declares no "passed".
const variantKeysProgram = `
import (
	"encoding/json"
	"strings"
	"testing"
)

func TestVariantKeys(t *testing.T) {
	payload := []byte(` + "`" + `{"title":"t","kind":"review","result":{"verdict":"approved","passed":true}}` + "`" + `)
	if _, err := StepFromJSON(payload); err == nil || !strings.Contains(err.Error(), "json: unknown field \"result.passed\"") {
		t.Errorf("StepFromJSON = %v, want unknown field result.passed", err)
	}
	if _, err := StepFromJSONNonStrict(payload); err != nil {
		t.Errorf("StepFromJSONNonStrict: %v", err)
	}
	var step Step
	if err := json.Unmarshal(payload, &step); err != nil {
		t.Errorf("json.Unmarshal: %v", err)
	}
	for _, accepted := range []string{
		` + "`" + `{"title":"t","kind":"review","result":{"verdict":"approved"}}` + "`" + `,
		` + "`" + `{"title":"t","kind":"verify","result":{"passed":true,"checks":[{"name":"n","ok":true}]}}` + "`" + `,
	} {
		if _, err := StepFromJSON([]byte(accepted)); err != nil {
			t.Errorf("StepFromJSON refused %s: %v", accepted, err)
		}
	}
	if _, err := StepFromJSON([]byte(` + "`" + `{"title":"t","kind":"verify","result":{"passed":true,"checks":[{"name":"n","ok":true,"why":"x"}]}}` + "`" + `)); err == nil || !strings.Contains(err.Error(), "json: unknown field \"result.checks[0].why\"") {
		t.Errorf("StepFromJSON = %v, want unknown field result.checks[0].why", err)
	}
}
`
