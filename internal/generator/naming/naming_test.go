package naming

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestLoadMissingFileReturnsDefaults(t *testing.T) {
	got, err := Load(t.TempDir())
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(got, Default()) {
		t.Fatalf("missing file must yield Default(), got %+v", got)
	}
	if got.GoTypesModule("web-db") != "example.com/schemas/types/go/web-db" {
		t.Errorf("GoTypesModule = %q", got.GoTypesModule("web-db"))
	}
}

func TestLoadFileOverridesAndKeepsUnsetDefaults(t *testing.T) {
	root := t.TempDir()
	content := "go_module_root = \"example.com/acme/schemas\"\nnpm_scope = \"@acme\"\nrust_crate_prefix = \"acme-\"\n"
	if err := os.WriteFile(filepath.Join(root, FileName), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := Load(root)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.GoModuleRoot != "example.com/acme/schemas" {
		t.Errorf("GoModuleRoot = %q", got.GoModuleRoot)
	}
	if got.NpmTypesPackage("orders") != "@acme/orders-types" {
		t.Errorf("NpmTypesPackage = %q", got.NpmTypesPackage("orders"))
	}
	if got.RustSDKCrate("orders") != "acme-orders-sdk" {
		t.Errorf("RustSDKCrate = %q", got.RustSDKCrate("orders"))
	}
	if got.ScalarGoModule != Default().ScalarGoModule {
		t.Errorf("unset key must keep default, got %q", got.ScalarGoModule)
	}
	if got.PythonSDKModule("orders") != "schemas_orders_sdk" {
		t.Errorf("PythonSDKModule = %q", got.PythonSDKModule("orders"))
	}
}

func TestLoadMalformedFileErrors(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, FileName), []byte("go_module_root = \n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Load(root)
	if err == nil {
		t.Fatal("malformed TOML must error")
	}
	if !strings.Contains(err.Error(), FileName) {
		t.Errorf("error must name the file, got %v", err)
	}
}

func TestLoadUnknownKeyErrors(t *testing.T) {
	_, err := Parse([]byte("go_module_rot = \"x\"\n"), "test.toml")
	if err == nil {
		t.Fatal("unknown key must error")
	}
	if !strings.Contains(err.Error(), "go_module_rot") {
		t.Errorf("error must name the key, got %v", err)
	}
}

func TestParseKeepsExtensionTables(t *testing.T) {
	src := "npm_scope = \"@acme\"\n\n[extension.acme]\nauth_provider = \"acme-sso\"\nretries = 3\n\n[extension.acme.lake]\nbucket = \"gs://acme\"\n\n[extension.other]\nflag = true\n"
	got, err := Parse([]byte(src), "test.toml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got.NpmScope != "@acme" {
		t.Errorf("NpmScope = %q", got.NpmScope)
	}
	acme, ok := got.ExtensionConfig("acme")
	if !ok {
		t.Fatal("ExtensionConfig(acme) must be present")
	}
	if acme["auth_provider"] != "acme-sso" {
		t.Errorf("auth_provider = %v", acme["auth_provider"])
	}
	if acme["retries"] != int64(3) {
		t.Errorf("retries = %v (%T)", acme["retries"], acme["retries"])
	}
	lake, ok := acme["lake"].(map[string]any)
	if !ok || lake["bucket"] != "gs://acme" {
		t.Errorf("nested table lake = %v", acme["lake"])
	}
	if _, ok := got.ExtensionConfig("other"); !ok {
		t.Error("ExtensionConfig(other) must be present")
	}
	if _, ok := got.ExtensionConfig("missing"); ok {
		t.Error("ExtensionConfig(missing) must report absent")
	}
	if _, ok := Default().ExtensionConfig("acme"); ok {
		t.Error("Default() carries no extension tables")
	}
}

func TestParseExtensionTablesSurviveOrDefaultAndSetActive(t *testing.T) {
	t.Cleanup(func() { SetActive(Default()) })
	got, err := Parse([]byte("[extension.acme]\nk = \"v\"\n"), "test.toml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got.GoModuleRoot != Default().GoModuleRoot {
		t.Errorf("naming keys must keep defaults, got %q", got.GoModuleRoot)
	}
	SetActive(got)
	cfg, ok := Active().ExtensionConfig("acme")
	if !ok || cfg["k"] != "v" {
		t.Errorf("Active().ExtensionConfig(acme) = %v, %v", cfg, ok)
	}
}

func TestParseRejectsUnknownTopLevelKeyNextToExtensionTable(t *testing.T) {
	_, err := Parse([]byte("go_module_rot = \"x\"\n\n[extension.acme]\nk = \"v\"\n"), "test.toml")
	if err == nil {
		t.Fatal("unknown top-level key must error even when extension tables are present")
	}
	if !strings.Contains(err.Error(), "go_module_rot") {
		t.Errorf("error must name the key, got %v", err)
	}
	if strings.Contains(err.Error(), "extension.acme") {
		t.Errorf("error must not blame the extension table, got %v", err)
	}
}

func TestParseReadsPathsTable(t *testing.T) {
	n, err := Parse([]byte("[paths]\nscalar_go = \"vendor/scalars/go\"\nhttp_runtime_rust = \"runtime/http/rust\"\nschema_runtime_rust = \"runtime/schema/rust\"\nrules_adapter_rust = \"runtime/engine/rust/rules-adapter\"\nrules_behaviors_rust = \"runtime/engine/rust/rules-behaviors\"\nformulas_rust = \"runtime/engine/rust/formulas\"\nformulas_go = \"runtime/formulas/go\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if n.Paths.ScalarGo != "vendor/scalars/go" {
		t.Fatalf("Paths.ScalarGo = %q", n.Paths.ScalarGo)
	}
	local := n.LocalPaths("/repo")
	if want := filepath.Join("/repo", "vendor", "scalars", "go"); local.ScalarGo != want {
		t.Fatalf("LocalPaths.ScalarGo = %q, want %q", local.ScalarGo, want)
	}
	if want := filepath.Join("/repo", "runtime", "http", "rust"); local.HTTPRuntimeRust != want {
		t.Fatalf("LocalPaths.HTTPRuntimeRust = %q, want %q", local.HTTPRuntimeRust, want)
	}
	if want := filepath.Join("/repo", "runtime", "schema", "rust"); local.SchemaRuntimeRust != want {
		t.Fatalf("LocalPaths.SchemaRuntimeRust = %q, want %q", local.SchemaRuntimeRust, want)
	}
	if want := filepath.Join("/repo", "runtime", "engine", "rust", "rules-adapter"); local.RulesAdapterRust != want {
		t.Fatalf("LocalPaths.RulesAdapterRust = %q, want %q", local.RulesAdapterRust, want)
	}
	if want := filepath.Join("/repo", "runtime", "engine", "rust", "rules-behaviors"); local.RulesBehaviorsRust != want {
		t.Fatalf("LocalPaths.RulesBehaviorsRust = %q, want %q", local.RulesBehaviorsRust, want)
	}
	if want := filepath.Join("/repo", "runtime", "engine", "rust", "formulas"); local.FormulasRust != want {
		t.Fatalf("LocalPaths.FormulasRust = %q, want %q", local.FormulasRust, want)
	}
	if want := filepath.Join("/repo", "runtime", "formulas", "go"); local.FormulasGo != want {
		t.Fatalf("LocalPaths.FormulasGo = %q, want %q", local.FormulasGo, want)
	}
	if local.SchemaIR != "" {
		t.Fatalf("unset key must resolve to empty, got %q", local.SchemaIR)
	}
	if got := Default().LocalPaths("/repo"); got != (LocalPaths{}) {
		t.Fatalf("LocalPaths with no [paths] = %+v, want empty", got)
	}
	rel, err := RelPath("/repo/schemas/dist/types/go/svc", local.ScalarGo)
	if err != nil || rel != "../../../../../vendor/scalars/go" {
		t.Fatalf("RelPath = %q, %v", rel, err)
	}
	if rel, err := RelPath("/repo/out", ""); err != nil || rel != "" {
		t.Fatalf("RelPath of unset target = %q, %v; want empty", rel, err)
	}
	if _, err := Parse([]byte("[paths]\nbogus = \"x\"\n"), "test"); err == nil {
		t.Fatal("Parse accepted an unknown [paths] key")
	}
}

// TestBuildContext: the server images build from the repository root unless
// [paths] build_context names a directory, which may lie above it.
func TestBuildContext(t *testing.T) {
	root := filepath.Join("/checkout", "examples", "shop")
	if got := Default().BuildContext(root); got != root {
		t.Fatalf("BuildContext with no [paths] = %q, want the repository root %q", got, root)
	}
	n, err := Parse([]byte("[paths]\nbuild_context = \"../..\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := n.BuildContext(root), filepath.Join("/checkout"); got != want {
		t.Fatalf("BuildContext = %q, want %q", got, want)
	}
}

// TestParseRejectsAbsolutePaths: LocalPaths joins every [paths] value under
// the repository root, so an absolute value would point generated manifests
// at <root>/<value>, a directory that does not exist. The keys come from the
// struct tags, so a key added without the check fails here.
func TestParseRejectsAbsolutePaths(t *testing.T) {
	fields := reflect.TypeOf(PathsConfig{})
	for i := range fields.NumField() {
		key := fields.Field(i).Tag.Get("toml")
		for _, value := range []string{"/Users/me/superschematic/third_party/superscalar/go", t.TempDir()} {
			_, err := Parse([]byte("[paths]\n"+key+" = '"+value+"'\n"), "superschematic.toml")
			if err == nil {
				t.Errorf("paths.%s = %q: Parse accepted an absolute path", key, value)
				continue
			}
			for _, want := range []string{"superschematic.toml", "paths." + key, "relative to the parent of the schemas root"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("paths.%s = %q: err = %v, want it to contain %q", key, value, err, want)
				}
			}
		}
		n, err := Parse([]byte("[paths]\n"+key+" = 'third_party/superscalar/go'\n"), "superschematic.toml")
		if err != nil {
			t.Errorf("paths.%s: a relative path must parse, got %v", key, err)
			continue
		}
		if got := reflect.ValueOf(n.LocalPaths("/repo")).FieldByName(fields.Field(i).Name).String(); got != filepath.Join("/repo", "third_party", "superscalar", "go") {
			t.Errorf("paths.%s resolved to %q, want it under /repo", key, got)
		}
	}
}

func TestParseReadsCacheTable(t *testing.T) {
	n, err := Parse([]byte(`
[cache]
root = "~/superschematic-cache"
inputs = ["the scalar package/permissions.yml", "docs/extra.yml"]
`), "superschematic.toml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if n.Cache.Root != "~/superschematic-cache" {
		t.Fatalf("Cache.Root = %q", n.Cache.Root)
	}
	want := []string{"the scalar package/permissions.yml", "docs/extra.yml"}
	if !reflect.DeepEqual(n.Cache.Inputs, want) {
		t.Fatalf("Cache.Inputs = %v, want %v", n.Cache.Inputs, want)
	}
	if n.NpmScope != Default().NpmScope {
		t.Fatalf("[cache] changed NpmScope to %q", n.NpmScope)
	}

	_, err = Parse([]byte("[cache]\nroots = \"x\"\n"), "superschematic.toml")
	if err == nil || !strings.Contains(err.Error(), "cache.roots") {
		t.Fatalf("unknown [cache] key: err = %v, want cache.roots rejected", err)
	}
}

func TestParseReadsDepsTable(t *testing.T) {
	n, err := Parse([]byte("[deps]\ncopy = \"schemas/deps.json\"\n"), "superschematic.toml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if n.Deps.Copy != "schemas/deps.json" {
		t.Fatalf("Deps.Copy = %q", n.Deps.Copy)
	}
	if want := filepath.Join("/repo", "schemas", "deps.json"); n.DepsCopyPath("/repo") != want {
		t.Fatalf("DepsCopyPath = %q, want %q", n.DepsCopyPath("/repo"), want)
	}
	if got := Default().DepsCopyPath("/repo"); got != "" {
		t.Fatalf("DepsCopyPath with no [deps] = %q, want empty", got)
	}

	_, err = Parse([]byte("[deps]\npath = \"x\"\n"), "superschematic.toml")
	if err == nil || !strings.Contains(err.Error(), "deps.path") {
		t.Fatalf("unknown [deps] key: err = %v, want deps.path rejected", err)
	}
}

// TestParseRejectsAbsoluteDepsAndCachePaths: DepsCopyPath and the build
// cache join [deps] copy and each [cache] inputs entry under the repository
// root, so an absolute value would write the graph to <root>/<value>, or
// hash a missing file that no edit invalidates.
func TestParseRejectsAbsoluteDepsAndCachePaths(t *testing.T) {
	for _, value := range []string{"/Users/me/deps.json", t.TempDir()} {
		for _, tc := range []struct{ file, key string }{
			{"[deps]\ncopy = '" + value + "'\n", "deps.copy"},
			{"[cache]\ninputs = ['" + value + "']\n", "cache.inputs[0]"},
			{"[cache]\ninputs = ['docs/extra.yml', '" + value + "']\n", "cache.inputs[1]"},
		} {
			_, err := Parse([]byte(tc.file), "superschematic.toml")
			if err == nil {
				t.Errorf("%s = %q: Parse accepted an absolute path", tc.key, value)
				continue
			}
			for _, want := range []string{"superschematic.toml", tc.key + " ", "relative to the parent of the schemas root"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%s = %q: err = %v, want it to contain %q", tc.key, value, err, want)
				}
			}
		}
	}
}

// TestParseAcceptsAbsoluteCacheRoot: [cache] root is not repo-relative, so
// the check on inputs must not reach it.
func TestParseAcceptsAbsoluteCacheRoot(t *testing.T) {
	root := t.TempDir()
	n, err := Parse([]byte("[cache]\nroot = '"+root+"'\ninputs = ['docs/extra.yml']\n"), "superschematic.toml")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if n.Cache.Root != root {
		t.Fatalf("Cache.Root = %q, want %q", n.Cache.Root, root)
	}
}

func TestParseRejectsUnknownTopLevelTable(t *testing.T) {
	_, err := Parse([]byte("[extensions.acme]\nk = \"v\"\n"), "test.toml")
	if err == nil {
		t.Fatal("a top-level table other than [extension] must error")
	}
	if !strings.Contains(err.Error(), "extensions.acme.k") {
		t.Errorf("error must name the offending key path, got %v", err)
	}
}

// TestParseRejectsGoModulePathsThatAreNot: a Go module key holds a path
// the generators write into go.mod directives and Go imports, so one with
// a quote, a space or a line break is refused rather than written (#1223).
func TestParseRejectsGoModulePathsThatAreNot(t *testing.T) {
	for _, file := range []string{
		`go_module_root = "example.com/a\"b"`,
		`go_module_root = "example.com/a b"`,
		`schema_runtime_go_module = "example.com/x\nreplace evil => ../evil"`,
		`ptr_go_module = "/abs/path"`,
	} {
		if _, err := Parse([]byte(file+"\n"), "test.toml"); err == nil || !strings.Contains(err.Error(), "is not a Go module path") {
			t.Errorf("Parse(%s) = %v, want it refused as no Go module path", file, err)
		}
	}
	if _, err := Parse([]byte(`go_module_root = "github.com/acme/schemas-go_v2.x~1"`+"\n"), "test.toml"); err != nil {
		t.Errorf("a Go module path is refused: %v", err)
	}
}

func TestParseDoesNotValidateInsideExtensionTables(t *testing.T) {
	got, err := Parse([]byte("[extension.acme]\nauth_provder = \"typo\"\n"), "test.toml")
	if err != nil {
		t.Fatalf("keys inside [extension.x] are the extension's to validate, got %v", err)
	}
	cfg, ok := got.ExtensionConfig("acme")
	if !ok || cfg["auth_provder"] != "typo" {
		t.Errorf("typo key must be kept verbatim, got %v", cfg)
	}
}

func TestOrDefaultFillsEmptyFields(t *testing.T) {
	got := Naming{NpmScope: "@acme"}.OrDefault()
	if got.NpmScope != "@acme" {
		t.Errorf("set field must survive, got %q", got.NpmScope)
	}
	if got.GoModuleRoot != Default().GoModuleRoot {
		t.Errorf("empty field must be filled, got %q", got.GoModuleRoot)
	}
	if got.ScalarRustCrateIdent() != "superscalar" {
		t.Errorf("ScalarRustCrateIdent = %q", got.ScalarRustCrateIdent())
	}
}

// TestRustValidatorCoordinates: a generated Rust validator imports the
// schema runtime crate and reads the scalar registry through
// ScalarRustRegistryExpr, whose default follows a renamed scalar crate.
func TestRustValidatorCoordinates(t *testing.T) {
	d := Default()
	if d.SchemaRuntimeRustCrate != "superschematic-schema-runtime" || d.SchemaRuntimeRustCrateIdent() != "superschematic_schema_runtime" {
		t.Errorf("schema runtime crate = %q (%q)", d.SchemaRuntimeRustCrate, d.SchemaRuntimeRustCrateIdent())
	}
	if got := d.ScalarRustRegistryExpr(); got != "superscalar::Registry::builtin()" {
		t.Errorf("default ScalarRustRegistryExpr = %q", got)
	}
	if got := (Naming{ScalarRustCrate: "acme-scalars-core"}).OrDefault().ScalarRustRegistryExpr(); got != "acme_scalars_core::Registry::builtin()" {
		t.Errorf("renamed scalar crate: ScalarRustRegistryExpr = %q", got)
	}
	n, err := Parse([]byte("scalar_rust_crate = \"acme-scalars-core\"\nscalar_rust_registry = \"acme_scalars_core::registry()\"\nschema_runtime_rust_crate = \"acme-schema-runtime\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if got := n.ScalarRustRegistryExpr(); got != "acme_scalars_core::registry()" {
		t.Errorf("ScalarRustRegistryExpr = %q, want the configured expression", got)
	}
	if got := n.SchemaRuntimeRustCrateIdent(); got != "acme_schema_runtime" {
		t.Errorf("SchemaRuntimeRustCrateIdent = %q", got)
	}
}

func TestNpmTypesPackageKeepsSingleSuffix(t *testing.T) {
	n := Default()
	if n.NpmTypesPackage("connectors-web-types") != "@schemas/connectors-web-types" {
		t.Errorf("got %q", n.NpmTypesPackage("connectors-web-types"))
	}
	if n.NpmTypesPackage("web-db") != "@schemas/web-db-types" {
		t.Errorf("got %q", n.NpmTypesPackage("web-db"))
	}
}

// TestNpmServerPackage: a TypeScript server's package is named after its
// stack and its name in lower case, a capital starting a word.
func TestNpmServerPackage(t *testing.T) {
	n := Default()
	for server, want := range map[string]string{
		"shop-storefront": "@schemas/shop-stack-shop-storefront-server",
		"ShopStorefront":  "@schemas/shop-stack-shop-storefront-server",
		"Storefront":      "@schemas/shop-stack-storefront-server",
		"APIGateway":      "@schemas/shop-stack-apigateway-server",
	} {
		if got := n.NpmServerPackage("shop-stack", server); got != want {
			t.Errorf("NpmServerPackage(shop-stack, %s) = %q, want %q", server, got, want)
		}
	}
}

// TestPhysicalRelPath: a path Bun resolves from an output root under a
// symbolic link climbs from the link's target, which is where Bun runs,
// and descends to the target as it is named, through a link on the way;
// with no link it is RelPath's.
func TestPhysicalRelPath(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"real/out", "repo/runtime", "elsewhere/checkout"} {
		if err := os.MkdirAll(filepath.Join(base, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"linked": "real", "repo/third_party": "../elsewhere"} {
		if err := os.Symlink(target, filepath.Join(base, link)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ out, target, want string }{
		{"repo/dist", "repo/runtime", "../runtime"},
		{"linked/out", "repo/runtime", "../../repo/runtime"},
		{"linked/out/not-yet/built", "repo/runtime", "../../../../repo/runtime"},
		{"repo/dist", "repo/third_party/checkout", "../third_party/checkout"},
	} {
		got, err := PhysicalRelPath(filepath.Join(base, tc.out), filepath.Join(base, tc.target))
		if err != nil || got != tc.want {
			t.Errorf("PhysicalRelPath(%s, %s) = %q, %v; want %q", tc.out, tc.target, got, err, tc.want)
		}
		// Where the output root exists, the path reaches the target from its
		// physical path, as Bun resolves it.
		if from, err := filepath.EvalSymlinks(filepath.Join(base, tc.out)); err == nil {
			if _, err := os.Stat(filepath.Join(from, filepath.FromSlash(got))); err != nil {
				t.Errorf("%s from %s does not reach %s: %v", got, from, tc.target, err)
			}
		}
	}
	if got, err := PhysicalRelPath(filepath.Join(base, "repo/dist"), ""); got != "" || err != nil {
		t.Errorf("an unset target = %q, %v; want none", got, err)
	}
}

func TestSetActiveFillsDefaults(t *testing.T) {
	t.Cleanup(func() { SetActive(Default()) })
	SetActive(Naming{GoModuleRoot: "example.com/acme/schemas"})
	got := Active()
	if got.GoModuleRoot != "example.com/acme/schemas" {
		t.Errorf("GoModuleRoot = %q", got.GoModuleRoot)
	}
	if got.NpmScope != Default().NpmScope {
		t.Errorf("NpmScope must fall back to default, got %q", got.NpmScope)
	}
}

func TestDiscoverWalksUpFromFile(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, FileName), []byte(`npm_scope = "@acme"`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(root, "services", "svc", "src")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(nested, "x.schema.ts")
	if err := os.WriteFile(file, []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := Discover(file)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if got.NpmScope != "@acme" {
		t.Errorf("NpmScope = %q, want @acme", got.NpmScope)
	}
	if got.GoModuleRoot != Default().GoModuleRoot {
		t.Errorf("GoModuleRoot = %q, want default", got.GoModuleRoot)
	}
}

func TestDiscoverWithoutFileReturnsDefaults(t *testing.T) {
	got, err := Discover(t.TempDir())
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if !reflect.DeepEqual(got, Default()) {
		t.Errorf("Discover without file = %+v, want defaults", got)
	}
}

func TestAuthoringPackagesDefaultToTodaysSetAndIncludeTheScalarPackage(t *testing.T) {
	d := Default()
	want := []string{
		"@superschematic/api", "@superschematic/db", "@superschematic/deploy",
		"@superschematic/schema", "@superschematic/schema-config", "superscalar",
	}
	if !reflect.DeepEqual(d.AuthoringPackages, want) {
		t.Fatalf("Default().AuthoringPackages = %v, want %v", d.AuthoringPackages, want)
	}
	if d.AuthoringScope() != "@superschematic" {
		t.Errorf("AuthoringScope() = %q, want @superschematic", d.AuthoringScope())
	}

	fork := Naming{ScalarNpmPackage: "@acme/scalars"}.OrDefault()
	if got := fork.AuthoringPackages[len(fork.AuthoringPackages)-1]; got != "@acme/scalars" {
		t.Errorf("renamed scalar package not appended: %v", fork.AuthoringPackages)
	}
	if fork.AuthoringScope() != "@superschematic" {
		t.Errorf("the scalar package is outside the scope check, got %q", fork.AuthoringScope())
	}
	mixed := Naming{AuthoringPackages: []string{"@acme/a", "@other/b"}}.OrDefault()
	if mixed.AuthoringScope() != "" {
		t.Errorf("mixed scopes must yield no common scope, got %q", mixed.AuthoringScope())
	}

	explicit, err := Parse([]byte(`authoring_packages = ["@acme/schematic"]`), "test.toml")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(explicit.AuthoringPackages, []string{"@acme/schematic", "superscalar"}) {
		t.Errorf("explicit list = %v", explicit.AuthoringPackages)
	}
}

// TestPackageAliasesFoldSpecifiersOntoDeclaringPackages: DeclaringPackage
// follows the [package_aliases] table and is the identity for anything not
// in it; Specifier inverts it, preferring the alphabetically first alias so
// output is stable when several specifiers share a target.
func TestPackageAliasesFoldSpecifiersOntoDeclaringPackages(t *testing.T) {
	n := Default()
	if got := n.DeclaringPackage("@superschematic/db"); got != "@superschematic/db" {
		t.Errorf("identity without aliases: got %q", got)
	}
	if got := n.Specifier("@superschematic/db"); got != "@superschematic/db" {
		t.Errorf("identity without aliases: got %q", got)
	}
	n.PackageAliases = map[string]string{
		"@acme/db":     "@superschematic/db",
		"@acme/legacy": "@superschematic/db",
	}
	if got := n.DeclaringPackage("@acme/db"); got != "@superschematic/db" {
		t.Errorf("DeclaringPackage(@acme/db) = %q", got)
	}
	if got := n.DeclaringPackage("@acme/api"); got != "@acme/api" {
		t.Errorf("unaliased specifier must be its own package, got %q", got)
	}
	if got := n.Specifier("@superschematic/db"); got != "@acme/db" {
		t.Errorf("Specifier(@superschematic/db) = %q, want the first alias", got)
	}
}

// TestParseReadsPackageAliases: the table round-trips from the toml file.
func TestParseReadsPackageAliases(t *testing.T) {
	n, err := Parse([]byte(`[package_aliases]
"@acme/db" = "@superschematic/db"
`), "superschematic.toml")
	if err != nil {
		t.Fatal(err)
	}
	if got := n.DeclaringPackage("@acme/db"); got != "@superschematic/db" {
		t.Errorf("DeclaringPackage(@acme/db) = %q", got)
	}
}

func TestMetadataKeyPrefixDefaultsAndOverrides(t *testing.T) {
	if got := Default().MetadataKeyPrefix; got != "superschematic." {
		t.Errorf("default MetadataKeyPrefix = %q", got)
	}
	got, err := Parse([]byte("metadata_key_prefix = \"acme.\"\n"), "superschematic.toml")
	if err != nil {
		t.Fatal(err)
	}
	if got.MetadataKeyPrefix != "acme." {
		t.Errorf("MetadataKeyPrefix = %q, want the file's value", got.MetadataKeyPrefix)
	}
	if (Naming{}).OrDefault().MetadataKeyPrefix != "superschematic." {
		t.Error("an empty MetadataKeyPrefix must fill from the defaults")
	}
}

func TestVendorExtensionPrefixDefaultsOverridesValidationAndVendorKey(t *testing.T) {
	if got := Default().VendorExtensionPrefix; got != "x-superschematic" {
		t.Errorf("default VendorExtensionPrefix = %q", got)
	}
	if got := (Naming{}).OrDefault().VendorExtensionPrefix; got != "x-superschematic" {
		t.Errorf("empty Naming.OrDefault().VendorExtensionPrefix = %q, want x-superschematic", got)
	}
	for _, value := range []string{"x-acme", "x-acme_corp-2", "x-a", "x-9"} {
		got, err := Parse([]byte("vendor_extension_prefix = \""+value+"\"\n"), "superschematic.toml")
		if err != nil {
			t.Fatalf("vendor_extension_prefix = %q: %v", value, err)
		}
		if got.VendorExtensionPrefix != value {
			t.Errorf("VendorExtensionPrefix = %q, want %q", got.VendorExtensionPrefix, value)
		}
	}
	empty, err := Parse([]byte("vendor_extension_prefix = \"\"\n"), "superschematic.toml")
	if err != nil {
		t.Fatalf("empty vendor_extension_prefix should keep default, got %v", err)
	}
	if empty.VendorExtensionPrefix != "x-superschematic" {
		t.Errorf("empty VendorExtensionPrefix = %q, want default", empty.VendorExtensionPrefix)
	}
	for _, value := range []string{"acme", "x-", "x--acme", "x-_acme", "X-acme", "x-acme.v1", "x-acme foo", "x-acme/foo"} {
		_, err := Parse([]byte("vendor_extension_prefix = \""+value+"\"\n"), "superschematic.toml")
		if err == nil || !strings.Contains(err.Error(), "vendor_extension_prefix") {
			t.Errorf("vendor_extension_prefix = %q: err = %v, want a vendor_extension_prefix error", value, err)
		}
	}

	if got := Default().VendorKey(""); got != "x-superschematic" {
		t.Errorf("Default().VendorKey(\"\") = %q", got)
	}
	if got := Default().VendorKey("docs"); got != "x-superschematic-docs" {
		t.Errorf("Default().VendorKey(\"docs\") = %q", got)
	}
	if got := (Naming{}).VendorKey(""); got != "x-superschematic" {
		t.Errorf("(Naming{}).VendorKey(\"\") = %q", got)
	}
	if got := (Naming{}).VendorKey("scalar"); got != "x-superschematic-scalar" {
		t.Errorf("(Naming{}).VendorKey(\"scalar\") = %q", got)
	}
	custom := Naming{VendorExtensionPrefix: "x-acme"}
	if got := custom.VendorKey(""); got != "x-acme" {
		t.Errorf("custom.VendorKey(\"\") = %q", got)
	}
	if got := custom.VendorKey("reference"); got != "x-acme-reference" {
		t.Errorf("custom.VendorKey(\"reference\") = %q", got)
	}
}

// TestIdentityPermissionPrefixDefaultsAndOverrides: the administration
// routes' permissions take the prefix (D50), "identity" by default; a file
// may set another of a permission's form, and any other value fails the
// load.
func TestIdentityPermissionPrefixDefaultsAndOverrides(t *testing.T) {
	if got := Default().IdentityPermissionPrefix; got != ir.DefaultIdentityPermissionPrefix {
		t.Errorf("default IdentityPermissionPrefix = %q", got)
	}
	if (Naming{}).OrDefault().IdentityPermissionPrefix != "identity" {
		t.Error("an empty IdentityPermissionPrefix must fill from the defaults")
	}
	for _, value := range []string{"acme", "acme.identity", "acme_iam-2.users"} {
		got, err := Parse([]byte("identity_permission_prefix = \""+value+"\"\n"), "superschematic.toml")
		if err != nil {
			t.Fatalf("identity_permission_prefix = %q: %v", value, err)
		}
		if got.IdentityPermissionPrefix != value {
			t.Errorf("IdentityPermissionPrefix = %q, want the file's %q", got.IdentityPermissionPrefix, value)
		}
	}
	empty, err := Parse([]byte("identity_permission_prefix = \"\"\n"), "superschematic.toml")
	if err != nil {
		t.Fatalf("an empty value keeps the default, got %v", err)
	}
	if empty.IdentityPermissionPrefix != "identity" {
		t.Errorf("empty IdentityPermissionPrefix = %q, want the default", empty.IdentityPermissionPrefix)
	}
	for _, value := range []string{"acme.", ".acme", "acme..iam", "acme iam", "acme:iam", "acme/*"} {
		_, err := Parse([]byte("identity_permission_prefix = \""+value+"\"\n"), "superschematic.toml")
		if err == nil || !strings.Contains(err.Error(), "identity_permission_prefix") {
			t.Errorf("identity_permission_prefix = %q: err = %v, want an identity_permission_prefix error", value, err)
		}
	}
}

func TestScalarJSDocTagIsUnsetByDefaultAndMustBeATagName(t *testing.T) {
	if Default().ScalarJSDocTag != "" || (Naming{}).OrDefault().ScalarJSDocTag != "" {
		t.Error("the default must write no tag line")
	}
	got, err := Parse([]byte("scalar_jsdoc_tag = \"acmeScalar\"\n"), "superschematic.toml")
	if err != nil {
		t.Fatal(err)
	}
	if got.ScalarJSDocTag != "acmeScalar" {
		t.Errorf("ScalarJSDocTag = %q, want the file's value", got.ScalarJSDocTag)
	}
	for _, value := range []string{"@scalar", "scalar tag", "9scalar", "scalar*/", "a-b"} {
		_, err := Parse([]byte("scalar_jsdoc_tag = \""+value+"\"\n"), "superschematic.toml")
		if err == nil || !strings.Contains(err.Error(), "scalar_jsdoc_tag") {
			t.Errorf("scalar_jsdoc_tag = %q: err = %v, want a scalar_jsdoc_tag error", value, err)
		}
	}
}

func TestModelInputSchemaBudgetIsOffByDefaultAndNotNegative(t *testing.T) {
	if Default().ModelInputSchemaBudget != 0 || (Naming{}).OrDefault().ModelInputSchemaBudget != 0 {
		t.Error("the default must write no model schema")
	}
	got, err := Parse([]byte("model_input_schema_budget = 7000\n"), "superschematic.toml")
	if err != nil {
		t.Fatal(err)
	}
	if got.ModelInputSchemaBudget != 7000 {
		t.Errorf("ModelInputSchemaBudget = %d, want the file's value", got.ModelInputSchemaBudget)
	}
	if _, err := Parse([]byte("model_input_schema_budget = -1\n"), "superschematic.toml"); err == nil || !strings.Contains(err.Error(), "model_input_schema_budget") {
		t.Errorf("model_input_schema_budget = -1: err = %v, want a model_input_schema_budget error", err)
	}
}

func TestToolAnyJSONNullIsNullableByDefault(t *testing.T) {
	if got := Default().ToolAnyJSONNull; got != ToolAnyJSONNullNullable {
		t.Errorf("default ToolAnyJSONNull = %q", got)
	}
	if got := (Naming{}).OrDefault().ToolAnyJSONNull; got != ToolAnyJSONNullNullable {
		t.Errorf("filled ToolAnyJSONNull = %q", got)
	}
	got, err := Parse([]byte("tool_any_json_null = \"always\"\n"), "superschematic.toml")
	if err != nil {
		t.Fatal(err)
	}
	if got.ToolAnyJSONNull != ToolAnyJSONNullAlways {
		t.Errorf("ToolAnyJSONNull = %q, want the file's value", got.ToolAnyJSONNull)
	}
	for _, value := range []string{"never", "Always", "on"} {
		if _, err := Parse([]byte("tool_any_json_null = \""+value+"\"\n"), "superschematic.toml"); err == nil || !strings.Contains(err.Error(), "tool_any_json_null") {
			t.Errorf("tool_any_json_null = %q: err = %v, want a tool_any_json_null error", value, err)
		}
	}
}

func TestHistoryActorSettingDefaultsAndOverrides(t *testing.T) {
	if got := Default().HistoryActorSetting; got != "superschematic.history_actor_id" {
		t.Errorf("default HistoryActorSetting = %q", got)
	}
	got, err := Parse([]byte("history_actor_setting = \"acme.audit.actor\"\n"), "superschematic.toml")
	if err != nil {
		t.Fatal(err)
	}
	if got.HistoryActorSetting != "acme.audit.actor" {
		t.Errorf("HistoryActorSetting = %q, want the file's value", got.HistoryActorSetting)
	}
	if (Naming{}).OrDefault().HistoryActorSetting != "superschematic.history_actor_id" {
		t.Error("an empty HistoryActorSetting must fill from the defaults")
	}
	empty, err := Parse([]byte("history_actor_setting = \"\"\n"), "superschematic.toml")
	if err != nil {
		t.Fatalf("an empty value keeps the default, got %v", err)
	}
	if empty.HistoryActorSetting != "superschematic.history_actor_id" {
		t.Errorf("empty HistoryActorSetting = %q, want the default", empty.HistoryActorSetting)
	}
}

// TestHistoryActorSettingRejectsNonSettingNames: the value lands in a SQL
// string literal and must be a name Postgres takes for a custom setting.
func TestHistoryActorSettingRejectsNonSettingNames(t *testing.T) {
	for _, value := range []string{"actor", "acme.", ".actor", "acme.1actor", "acme.actor'; DROP TABLE recipe; --", "acme actor.id"} {
		_, err := Parse([]byte("history_actor_setting = \""+value+"\"\n"), "superschematic.toml")
		if err == nil || !strings.Contains(err.Error(), "history_actor_setting") {
			t.Errorf("history_actor_setting %q: err = %v, want a history_actor_setting error", value, err)
		}
	}
}

// TestImplementationPaths: each language's implementation directory is its
// template under the repository root, typescript/{service} by default for
// TypeScript (D51) and rust/{service} for Rust (D57); the workspace pattern
// replaces the service with *; a template that is absolute or names no
// service is refused.
func TestImplementationPaths(t *testing.T) {
	d := Default()
	if got, want := d.TypeScriptImplementationDir("/repo", "shop-api"), filepath.Join("/repo", "typescript", "shop-api"); got != want {
		t.Fatalf("TypeScriptImplementationDir = %q, want %q", got, want)
	}
	if got, want := d.GoImplementationDir("/repo", "shop-api"), filepath.Join("/repo", "go", "shop-api"); got != want {
		t.Fatalf("GoImplementationDir = %q, want %q", got, want)
	}
	if got, want := d.RustImplementationDir("/repo", "shop-api"), filepath.Join("/repo", "rust", "shop-api"); got != want {
		t.Fatalf("RustImplementationDir = %q, want %q", got, want)
	}
	if got := d.RustImplementationCrate("shop-api"); got != "schemas-shop-api-implementation" {
		t.Fatalf("RustImplementationCrate = %q", got)
	}
	if got := d.TypeScriptImplementationGlob(); got != "typescript/*" {
		t.Fatalf("TypeScriptImplementationGlob = %q", got)
	}
	if got := d.NpmImplementationPackage("shop-api"); got != "@schemas/shop-api-implementation" {
		t.Fatalf("NpmImplementationPackage = %q", got)
	}
	if got := d.NpmWorkspacePackage(); got != "@schemas/workspace" {
		t.Fatalf("NpmWorkspacePackage = %q", got)
	}

	n, err := Parse([]byte("[implementation_paths]\ntypescript = \"services/{service}/ts\"\nrust = \"services/{service}/rs\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := n.TypeScriptImplementationDir("/repo", "shop-api"), filepath.Join("/repo", "services", "shop-api", "ts"); got != want {
		t.Fatalf("TypeScriptImplementationDir = %q, want %q", got, want)
	}
	if got := n.TypeScriptImplementationGlob(); got != "services/*/ts" {
		t.Fatalf("TypeScriptImplementationGlob = %q", got)
	}
	if got, want := n.RustImplementationDir("/repo", "shop-api"), filepath.Join("/repo", "services", "shop-api", "rs"); got != want {
		t.Fatalf("RustImplementationDir = %q, want %q", got, want)
	}
	if got := n.ImplementationPaths.Go; got != "go/{service}" {
		t.Fatalf("an unset go template = %q, want the default", got)
	}
	if got := (Naming{}).RustImplementationDir("/repo", "shop-api"); got != filepath.Join("/repo", "rust", "shop-api") {
		t.Fatalf("an empty naming's RustImplementationDir = %q, want the default", got)
	}

	for _, tc := range []struct{ key, value, want string }{
		{"typescript", "/abs/{service}", "implementation_paths.typescript \"/abs/{service}\" is an absolute path"},
		{"typescript", "typescript/impl", "implementation_paths.typescript \"typescript/impl\" does not contain {service}"},
		{"go", "go/impl", "implementation_paths.go \"go/impl\" does not contain {service}"},
		{"rust", "/abs/{service}", "implementation_paths.rust \"/abs/{service}\" is an absolute path"},
		{"rust", "rust/impl", "implementation_paths.rust \"rust/impl\" does not contain {service}"},
	} {
		_, err := Parse([]byte("[implementation_paths]\n"+tc.key+" = \""+tc.value+"\"\n"), "test")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("implementation_paths.%s = %q: err = %v, want it to contain %q", tc.key, tc.value, err, tc.want)
		}
	}
}

// TestRustAppPaths: an app's crate is at the [implementation_paths]
// rust_app template, apps/{app} by default, with the app's name in kebab
// case and its API's; a template without {app} is refused; and the app's
// crates are named after the API and the app (D78).
func TestRustAppPaths(t *testing.T) {
	d := Default()
	if got, want := d.RustAppDir("/repo", "shop-stock", "StockBackoffice"), filepath.Join("/repo", "apps", "stock-backoffice"); got != want {
		t.Fatalf("RustAppDir = %q, want %q", got, want)
	}
	if got := (Naming{}).RustAppDir("/repo", "shop-stock", "Backoffice"); got != filepath.Join("/repo", "apps", "backoffice") {
		t.Fatalf("an empty naming's RustAppDir = %q, want the default", got)
	}
	if got := d.RustAppImplementationCrate("shop-stock", "Backoffice"); got != "schemas-shop-stock-backoffice-app" {
		t.Fatalf("RustAppImplementationCrate = %q", got)
	}
	if got := d.RustAppCrate("shop-stack", "shop-stock-backoffice"); got != "schemas-shop-stack-shop-stock-backoffice-app" {
		t.Fatalf("RustAppCrate = %q", got)
	}
	n, err := Parse([]byte("[implementation_paths]\nrust_app = \"rust-impl/{service}-{app}\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := n.RustAppDir("/repo", "shop-stock", "Backoffice"), filepath.Join("/repo", "rust-impl", "shop-stock-backoffice"); got != want {
		t.Fatalf("RustAppDir = %q, want %q", got, want)
	}
	for _, tc := range []struct{ value, want string }{
		{"/abs/{app}", "implementation_paths.rust_app \"/abs/{app}\" is an absolute path"},
		{"apps/{service}", "implementation_paths.rust_app \"apps/{service}\" does not contain {app}"},
	} {
		_, err := Parse([]byte("[implementation_paths]\nrust_app = \""+tc.value+"\"\n"), "test")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("implementation_paths.rust_app = %q: err = %v, want it to contain %q", tc.value, err, tc.want)
		}
	}
}

// TestGoAndTypeScriptAppPaths verifies go_app and typescript_app templates,
// their default dirs, glob expansion, npm package names, and validation (#654).
func TestGoAndTypeScriptAppPaths(t *testing.T) {
	d := Default()
	if got, want := d.GoAppDir("/repo", "shop-stock", "StockBackoffice"), filepath.Join("/repo", "apps", "stock-backoffice"); got != want {
		t.Fatalf("GoAppDir = %q, want %q", got, want)
	}
	if got, want := (Naming{}).GoAppDir("/repo", "shop-stock", "Backoffice"), filepath.Join("/repo", "apps", "backoffice"); got != want {
		t.Fatalf("empty naming GoAppDir = %q, want %q", got, want)
	}
	if got, want := d.TypeScriptAppDir("/repo", "shop-stock", "StockBackoffice"), filepath.Join("/repo", "apps", "stock-backoffice"); got != want {
		t.Fatalf("TypeScriptAppDir = %q, want %q", got, want)
	}
	if got, want := (Naming{}).TypeScriptAppDir("/repo", "shop-stock", "Backoffice"), filepath.Join("/repo", "apps", "backoffice"); got != want {
		t.Fatalf("empty naming TypeScriptAppDir = %q, want %q", got, want)
	}
	if got, want := d.TypeScriptAppGlob(), "apps/*"; got != want {
		t.Fatalf("TypeScriptAppGlob = %q, want %q", got, want)
	}
	if got, want := d.NpmAppImplementationPackage("shop-stock", "Backoffice"), "@schemas/shop-stock-backoffice-app"; got != want {
		t.Fatalf("NpmAppImplementationPackage = %q, want %q", got, want)
	}
	if got, want := d.NpmAppPackage("shop-stack", "shop-stock-backoffice"), "@schemas/shop-stack-shop-stock-backoffice-app"; got != want {
		t.Fatalf("NpmAppPackage = %q, want %q", got, want)
	}
	n, err := Parse([]byte("[implementation_paths]\ngo_app = \"go-apps/{service}-{app}\"\ntypescript_app = \"ts-apps/{service}/{app}\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := n.GoAppDir("/repo", "shop-stock", "Backoffice"), filepath.Join("/repo", "go-apps", "shop-stock-backoffice"); got != want {
		t.Fatalf("GoAppDir = %q, want %q", got, want)
	}
	if got, want := n.TypeScriptAppDir("/repo", "shop-stock", "Backoffice"), filepath.Join("/repo", "ts-apps", "shop-stock", "backoffice"); got != want {
		t.Fatalf("TypeScriptAppDir = %q, want %q", got, want)
	}
	if got, want := n.TypeScriptAppGlob(), "ts-apps/*/*"; got != want {
		t.Fatalf("TypeScriptAppGlob = %q, want %q", got, want)
	}
	for _, tc := range []struct{ key, value, want string }{
		{"go_app", "/abs/{app}", "implementation_paths.go_app \"/abs/{app}\" is an absolute path"},
		{"go_app", "apps/{service}", "implementation_paths.go_app \"apps/{service}\" does not contain {app}"},
		{"typescript_app", "/abs/{app}", "implementation_paths.typescript_app \"/abs/{app}\" is an absolute path"},
		{"typescript_app", "apps/{service}", "implementation_paths.typescript_app \"apps/{service}\" does not contain {app}"},
	} {
		_, err := Parse([]byte("[implementation_paths]\n"+tc.key+" = \""+tc.value+"\"\n"), "test")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("implementation_paths.%s = %q: err = %v, want it to contain %q", tc.key, tc.value, err, tc.want)
		}
	}
}
