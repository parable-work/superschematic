package typegen

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// requiredKeysNaming names the method RequiredKeys.
func requiredKeysNaming() naming.Naming {
	var n naming.Naming
	n.Go.RequiredKeysMethod = "RequiredKeys"
	return n
}

// widgetsSchema is an API schema with a JSON view, Widget, its input,
// WidgetInput, which converts to it with ToWidget, and an input whose
// fields are all optional.
func widgetsSchema() *ir.Schema {
	def := func(v string) *string { return &v }
	schema := ir.NewSchema("widgets", ir.SchemaKindAPI)
	schema.Types["Widget"] = &ir.TypeDef{Name: "Widget", Role: ir.RoleAPIView, JsonField: true, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "label", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "note", TypeRef: ir.TypeRef{Name: "string"}},
		{Name: "size", TypeRef: ir.TypeRef{Name: "number"}, Required: true, Default: def("3")},
	}}
	schema.Types["WidgetInput"] = &ir.TypeDef{Name: "WidgetInput", Role: ir.RoleAPIInput, Fields: []*ir.FieldDef{
		{Name: "label", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "note", TypeRef: ir.TypeRef{Name: "string"}},
	}}
	schema.Types["WidgetSearch"] = &ir.TypeDef{Name: "WidgetSearch", Role: ir.RoleAPIInput, Fields: []*ir.FieldDef{
		{Name: "text", TypeRef: ir.TypeRef{Name: "string"}},
	}}
	return schema
}

// requiredKeysOf maps each type of output to its RequiredKeys.
func requiredKeysOf(output *ModuleOutput) map[string][]string {
	got := map[string][]string{}
	for _, typ := range output.Types {
		got[typ.Name] = typ.RequiredKeys
	}
	return got
}

// TestRequiredKeysMethodIsOffByDefault: without go.required_keys_method no
// type has required keys and types.go writes no such method.
func TestRequiredKeysMethodIsOffByDefault(t *testing.T) {
	output := generateLimits(t, loadDB(t), "fixture-db", nil, naming.Naming{})
	for _, typ := range output.Types {
		if typ.RequiredKeys != nil {
			t.Errorf("%s has required keys %q without the key", typ.Name, typ.RequiredKeys)
		}
	}
	dir := t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "types.go"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "go.required_keys_method") || strings.Contains(string(data), "RequiredKeys()") {
		t.Error("types.go writes a required-keys method without the key")
	}
}

func loadDB(t *testing.T) *ir.Schema {
	t.Helper()
	db, _ := limitSchemas(t)
	return db
}

// TestRequiredKeysMethodListsTheRequiredKeys: under the key each object and
// input type lists, in field order, the JSON keys its schema requires and
// gives no @default: a nullable or optional field is out, a defaulted one
// is out, the row's _version of a versioned table is in, a nested type
// lists its own, and an input type whose fields are all optional lists
// none. types.go writes the method with the list.
func TestRequiredKeysMethodListsTheRequiredKeys(t *testing.T) {
	db, api := limitSchemas(t)
	general, _ := loadFixture(t, "fixture-general")
	for _, tc := range []struct {
		name   string
		output *ModuleOutput
		want   map[string][]string
	}{
		{"fixture-db", generateLimits(t, db, "fixture-db", nil, requiredKeysNaming()), map[string][]string{
			"Auditable":  {"createdAt"},
			"Tenant":     {"createdAt", "name", "slug", "email", "metadata", "users", "_version"},
			"TenantUser": {"createdAt", "tenant", "_version"},
		}},
		{"fixture-api", generateLimits(t, api, "fixture-api", map[string]*ir.Schema{"fixture-db": db}, requiredKeysNaming()), map[string][]string{
			"TenantView":        {"id", "name", "userCount", "internalDebugLabel"},
			"CreateTenantInput": {"name", "slug"},
		}},
		{"fixture-general", generateLimits(t, general, "fixture-general", nil, requiredKeysNaming()), map[string][]string{
			"FixtureConfig": {"DATABASE_URL", "JWT_SECRET"},
			"FixtureFilter": {"kind", "minCents"},
			"RetryPolicy":   {"maxAttempts"},
		}},
		{"widgets", generateLimits(t, widgetsSchema(), "widgets", nil, requiredKeysNaming()), map[string][]string{
			"Widget":       {"id", "label"},
			"WidgetInput":  {"label"},
			"WidgetSearch": {},
		}},
	} {
		got := requiredKeysOf(tc.output)
		for name, keys := range got {
			want, ok := tc.want[name]
			if !ok {
				t.Errorf("%s: unexpected type %s with keys %q", tc.name, name, keys)
				continue
			}
			if keys == nil || !slices.Equal(keys, want) {
				t.Errorf("%s: %s's required keys = %#v, want %#v", tc.name, name, keys, want)
			}
		}
		for name := range tc.want {
			if _, ok := got[name]; !ok {
				t.Errorf("%s: no type %s", tc.name, name)
			}
		}
	}

	output := generateLimits(t, db, "fixture-db", nil, requiredKeysNaming())
	widgets := generateLimits(t, widgetsSchema(), "widgets", nil, requiredKeysNaming())
	for _, tc := range []struct {
		output *ModuleOutput
		want   string
	}{
		{output, `func (*Tenant) RequiredKeys() []string {
	return []string{"createdAt", "name", "slug", "email", "metadata", "users", "_version"}
}`},
		{widgets, `func (*WidgetSearch) RequiredKeys() []string {
	return []string{}
}`},
	} {
		dir := t.TempDir()
		if err := WriteTypes(tc.output, dir); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(filepath.Join(dir, "types.go"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), tc.want) {
			t.Errorf("types.go lacks:\n%s", tc.want)
		}
	}
}

// TestRequiredKeysMethodRefusesANameTheStructsHold: a name that a field's
// Go name or an input type's To<Output> conversion already holds fails the
// generation, naming the key and the member.
func TestRequiredKeysMethodRefusesANameTheStructsHold(t *testing.T) {
	for _, tc := range []struct {
		schema *ir.Schema
		name   string
		method string
		want   string
	}{
		{loadDB(t), "fixture-db", "Slug", `go.required_keys_method "Slug" is the Go name of the field Tenant.slug`},
		{widgetsSchema(), "widgets", "ToWidget", `go.required_keys_method "ToWidget" is the method that converts WidgetInput to Widget`},
	} {
		var n naming.Naming
		n.Go.RequiredKeysMethod = tc.method
		_, err := Generate(tc.schema, Options{SchemaName: tc.name, ModulePath: "example.com/schemas/types/go/" + tc.name, Naming: n})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s under %q: err = %v, want it to hold %q", tc.name, tc.method, err, tc.want)
		}
	}
}

// TestRequiredKeysReservedListsTheStructMethods: naming.RequiredKeysReserved
// is the set of exported methods types.tmpl writes on a struct with a
// fixed name, so the naming file refuses each and no other.
func TestRequiredKeysReservedListsTheStructMethods(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("templates", "types.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	var methods []string
	for _, m := range regexp.MustCompile(`(?m)^func \((?:[a-z]+ )?\*?\{\{\.Name\}\}\) ([A-Z]\w*)\(`).FindAllStringSubmatch(string(data), -1) {
		if !slices.Contains(methods, m[1]) {
			methods = append(methods, m[1])
		}
	}
	slices.Sort(methods)
	reserved := slices.Sorted(slices.Values(naming.RequiredKeysReserved))
	if !slices.Equal(methods, reserved) {
		t.Errorf("types.tmpl writes %q on a struct; naming.RequiredKeysReserved is %q", methods, reserved)
	}
}

// TestRequiredKeysMethodRunsInTheGeneratedModule builds fixture-db's and
// fixture-api's modules under the key and runs a test in each that asks
// the types for their keys through an interface assertion: a versioned
// table with required, nullable and defaulted fields, the nested type its
// list holds, an embedded base, a view and an input type. It runs
// outside -short.
func TestRequiredKeysMethodRunsInTheGeneratedModule(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated-module run in -short mode")
	}
	db, api := limitSchemas(t)
	dbOut := generateLimits(t, db, "fixture-db", nil, requiredKeysNaming())
	apiOut := generateLimits(t, api, "fixture-api", map[string]*ir.Schema{"fixture-db": db}, requiredKeysNaming())
	paths := testpaths.Local(t)
	root := filepath.Join(t.TempDir(), "types", "go")
	for name, output := range map[string]*ModuleOutput{"fixture-db": dbOut, "fixture-api": apiOut} {
		dir := filepath.Join(root, name)
		if err := SetReplacePaths(output, paths, dir); err != nil {
			t.Fatal(err)
		}
		if err := WriteTypes(output, dir); err != nil {
			t.Fatal(err)
		}
	}
	tests := map[string]string{
		"fixture-db": `
	check(t, &Tenant{}, "createdAt", "name", "slug", "email", "metadata", "users", "_version")
	check(t, &TenantUser{}, "createdAt", "tenant", "_version")
	check(t, &Auditable{}, "createdAt")
	tenant := Tenant{Users: []TenantUser{{}}}
	check(t, &tenant.Users[0], "createdAt", "tenant", "_version")
`,
		"fixture-api": `
	check(t, &TenantView{}, "id", "name", "userCount", "internalDebugLabel")
	check(t, &CreateTenantInput{}, "name", "slug")
	var notAStruct any = TenantListStatus("active")
	if _, ok := notAStruct.(requiredKeys); ok {
		t.Error("an enum has the method")
	}
`,
	}
	for _, name := range []string{"fixture-db", "fixture-api"} {
		dir := filepath.Join(root, name)
		pkg := map[string]string{"fixture-db": dbOut.PackageName, "fixture-api": apiOut.PackageName}[name]
		code := strings.NewReplacer("PACKAGE", pkg, "CHECKS", tests[name]).Replace(requiredKeysModuleTest)
		if err := os.WriteFile(filepath.Join(dir, "required_keys_test.go"), []byte(code), 0o644); err != nil {
			t.Fatal(err)
		}
		tidy := exec.Command("go", "mod", "tidy")
		tidy.Dir = dir
		if out, err := tidy.CombinedOutput(); err != nil {
			t.Skipf("go mod tidy failed (likely offline): %v\n%s", err, out)
		}
		run := exec.Command("go", "test", "-count=1", ".")
		run.Dir = dir
		if out, err := run.CombinedOutput(); err != nil {
			t.Fatalf("generated %s module: %v\n%s", name, err, out)
		}
	}
}

// requiredKeysModuleTest runs in a generated module: CHECKS calls check on
// the module's types.
const requiredKeysModuleTest = `package PACKAGE

import (
	"slices"
	"testing"
)

type requiredKeys interface{ RequiredKeys() []string }

func check(t *testing.T, value any, want ...string) {
	t.Helper()
	typed, ok := value.(requiredKeys)
	if !ok {
		t.Fatalf("%T has no RequiredKeys method", value)
	}
	if got := typed.RequiredKeys(); !slices.Equal(got, want) {
		t.Errorf("%T.RequiredKeys() = %q, want %q", value, got, want)
	}
}

func TestRequiredKeys(t *testing.T) {
CHECKS}
`
