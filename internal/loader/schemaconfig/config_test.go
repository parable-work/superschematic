package schemaconfig

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

func writeConfig(t *testing.T, name, contents string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// kindList is a KindSet over a fixed list; it stands in for the registry,
// which this package cannot import. coreKinds is the three kinds the core
// registers.
type kindList []string

func (k kindList) KnowsKind(kind ir.SchemaKind) bool {
	for _, name := range k {
		if name == string(kind) {
			return true
		}
	}
	return false
}

func (k kindList) Kinds() []string { return k }

var coreKinds = kindList{"API", "DB", "General"}

func TestReadFileValidJSON(t *testing.T) {
	dir := writeConfig(t, "schema.config.json", `{
		"name": "web-db",
		"kind": "DB",
		"dependencies": [{"name": "enums", "kind": "General"}],
		"outputs": {"types": {"go": {"enabled": true}}}
	}`)
	cfg, err := ReadFile(dir, coreKinds)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if cfg.Name != "web-db" || string(cfg.Kind) != "DB" {
		t.Errorf("cfg identity = %q/%q", cfg.Name, cfg.Kind)
	}
	if len(cfg.Dependencies) != 1 || cfg.Dependencies[0].Name != "enums" {
		t.Errorf("dependencies = %+v", cfg.Dependencies)
	}
}

func TestReadFileValidYAML(t *testing.T) {
	dir := writeConfig(t, "schema.config.yaml", `name: web-api
kind: API
public: true
authDb: web-db
dependencies:
  - { name: web-db, kind: DB }
outputs:
  api: { enabled: true }
  sdk:
    typescript: { enabled: true }
`)
	cfg, err := ReadFile(dir, coreKinds)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !cfg.Public || cfg.AuthDB != "web-db" {
		t.Errorf("cfg = %+v", cfg)
	}
}

// An extension generator's output key reaches the registry from a data-form
// config, as it does from schema.config.ts: the embedded schema checks the
// core sections and leaves other keys to registry.ParseOutputs, which knows
// the registered generators and their OutputSchema.
func TestReadFileAcceptsAnExtensionOutputKey(t *testing.T) {
	dir := writeConfig(t, "schema.config.yaml", `name: shop
kind: DB
outputs:
  types: { go: { enabled: true } }
  catalog: { enabled: true }
`)
	cfg, err := ReadFile(dir, coreKinds)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if _, ok := cfg.Outputs["catalog"]; !ok {
		t.Errorf("outputs = %+v, want the catalog section kept", cfg.Outputs)
	}
	// Opening outputs to extension keys leaves the core sections closed,
	// the API server language included.
	for _, outputs := range []string{
		`{"types": {"go": {"enabled": "yes"}}}`,
		`{"api": {"enabled": true, "language": "TYPESCRIPT2"}}`,
		`{"api": {"enabled": true, "langauge": "TYPESCRIPT"}}`,
	} {
		bad := writeConfig(t, "schema.config.json", `{"name": "shop", "kind": "API", "outputs": `+outputs+`}`)
		if _, err := ReadFile(bad, coreKinds); err == nil {
			t.Errorf("a malformed core section was accepted: %s", outputs)
		}
	}
	good := writeConfig(t, "schema.config.json", `{"name": "shop", "kind": "API", "outputs": {"api": {"enabled": true, "language": "TYPESCRIPT"}}}`)
	if _, err := ReadFile(good, coreKinds); err != nil {
		t.Errorf("the TypeScript API server: %v", err)
	}
}

// TestReadFileTakesMCPDispatchOnTheRustSDKAlone: the config's JSON Schema
// lets outputs.sdk.rust carry mcpDispatch, a boolean, and no other
// language's SDK.
func TestReadFileTakesMCPDispatchOnTheRustSDKAlone(t *testing.T) {
	config := func(sdk string) string {
		return `{"name": "shop-api", "kind": "API", "outputs": {"types": {"go": {"enabled": true}, "rust": {"enabled": true}}, "sdk": ` + sdk + `}}`
	}
	if _, err := ReadFile(writeConfig(t, "schema.config.json", config(`{"rust": {"enabled": true, "mcpDispatch": true}}`)), coreKinds); err != nil {
		t.Errorf("ReadFile refused outputs.sdk.rust.mcpDispatch: %v", err)
	}
	for _, sdk := range []string{
		`{"go": {"enabled": true, "mcpDispatch": true}}`,
		`{"python": {"enabled": true, "mcpDispatch": true}}`,
		`{"typescript": {"enabled": true, "mcpDispatch": true}}`,
		`{"rust": {"enabled": true, "mcpDispatch": "yes"}}`,
	} {
		_, err := ReadFile(writeConfig(t, "schema.config.json", config(sdk)), coreKinds)
		if err == nil || !strings.Contains(err.Error(), "mcpDispatch") {
			t.Errorf("ReadFile(%s) = %v, want a refusal that names mcpDispatch", sdk, err)
		}
	}
}

func TestReadFileRejectsUnknownKeys(t *testing.T) {
	dir := writeConfig(t, "schema.config.json", `{
		"name": "web-db", "kind": "DB", "outputs": {}, "sparkles": true
	}`)
	_, err := ReadFile(dir, coreKinds)
	if err == nil {
		t.Fatal("ReadFile accepted an unknown key")
	}
	if !strings.Contains(err.Error(), "sparkles") {
		t.Errorf("error %q does not mention the unknown key", err.Error())
	}
}

func TestReadFileRequiresOutputs(t *testing.T) {
	dir := writeConfig(t, "schema.config.json", `{"name": "web-db", "kind": "DB"}`)
	if _, err := ReadFile(dir, coreKinds); err == nil {
		t.Fatal("ReadFile accepted a config without outputs")
	}
}

func TestReadFileRejectsMalformedDependencies(t *testing.T) {
	dir := writeConfig(t, "schema.config.json", `{
		"name": "web-db", "kind": "DB", "outputs": {},
		"dependencies": [{"name": "enums"}]
	}`)
	if _, err := ReadFile(dir, coreKinds); err == nil {
		t.Fatal("ReadFile accepted a dependency without a kind")
	}

	dir = writeConfig(t, "schema.config.json", `{
		"name": "web-db", "kind": "DB", "outputs": {},
		"dependencies": [{"name": "enums", "kind": "Genral"}]
	}`)
	_, err := ReadFile(dir, coreKinds)
	if err == nil {
		t.Fatal("ReadFile accepted a dependency of a kind the set does not know")
	}
	if !strings.Contains(err.Error(), `kind "Genral"`) || !strings.Contains(err.Error(), "registered kinds: API, DB, General") {
		t.Errorf("error %q does not name the bad dependency kind and the registered kinds", err.Error())
	}
}

// TestValidateShapeRejectsUnknownKind: the JSON Schema leaves kind open (an
// extension may register any name), so this check is where a typo in kind
// is caught, and the message has to list the kinds the binary knows or the
// author cannot tell a typo from a missing extension.
func TestReadFileReadsCallsAndTheIRRecordsEveryReference(t *testing.T) {
	dir := writeConfig(t, "schema.config.yaml", `name: shop-orders
kind: API
authDb: shop-db
dependencies:
  - { name: shop-db, kind: DB }
calls:
  - { name: shop-api, kind: API }
outputs: {}
`)
	cfg, err := ReadFile(dir, coreKinds)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	want := []ServiceDependency{{Name: "shop-api", Kind: ir.SchemaKindAPI}}
	if !reflect.DeepEqual(cfg.Calls, want) {
		t.Errorf("calls = %+v, want %+v", cfg.Calls, want)
	}
	if cfg.AuthDBKind != "" {
		t.Errorf("a data-form authDb is a name, so AuthDBKind = %q, want empty", cfg.AuthDBKind)
	}

	schema := cfg.NewSchema()
	if schema.Name != "shop-orders" || schema.Kind != ir.SchemaKindAPI || schema.AuthDB != "shop-db" {
		t.Errorf("schema identity = %q/%q, authDb %q", schema.Name, schema.Kind, schema.AuthDB)
	}
	if want := []ir.ServiceRef{{Name: "shop-db", Kind: ir.SchemaKindDB}}; !reflect.DeepEqual(schema.Dependencies, want) {
		t.Errorf("schema dependencies = %+v, want %+v", schema.Dependencies, want)
	}
	if want := []ir.ServiceRef{{Name: "shop-api", Kind: ir.SchemaKindAPI}}; !reflect.DeepEqual(schema.Calls, want) {
		t.Errorf("schema calls = %+v, want %+v", schema.Calls, want)
	}

	bare := (&SchemaConfig{Name: "shop-db", Kind: ir.SchemaKindDB}).NewSchema()
	if bare.AuthDB != "" || bare.Dependencies != nil || bare.Calls != nil {
		t.Errorf("a config without references gives the IR none: %+v %+v %+v", bare.AuthDB, bare.Dependencies, bare.Calls)
	}
}

func TestValidateShapeChecksCalls(t *testing.T) {
	api := func(calls ...ServiceDependency) *SchemaConfig {
		return &SchemaConfig{Name: "shop-orders", Kind: ir.SchemaKindAPI, Calls: calls}
	}
	for _, tc := range []struct {
		name string
		cfg  *SchemaConfig
		want string
	}{
		{"on a DB service", &SchemaConfig{Name: "shop-db", Kind: ir.SchemaKindDB, Calls: []ServiceDependency{{Name: "shop-api", Kind: ir.SchemaKindAPI}}}, "schema config for shop-db sets calls, which only an API or a Site service may set (this service is kind DB)"},
		{"a DB handle", api(ServiceDependency{Name: "shop-db", Kind: ir.SchemaKindDB}), `schema config for shop-orders calls shop-db, a handle of kind "DB"; calls names API services only`},
		{"no name", api(ServiceDependency{Kind: ir.SchemaKindAPI}), "schema config for shop-orders has a calls entry with no name"},
		{"itself", api(ServiceDependency{Name: "shop-orders", Kind: ir.SchemaKindAPI}), "schema config for shop-orders calls itself"},
		{"twice", api(ServiceDependency{Name: "shop-api", Kind: ir.SchemaKindAPI}, ServiceDependency{Name: "shop-api", Kind: ir.SchemaKindAPI}), "schema config for shop-orders calls shop-api more than once"},
		{"an authDb of unknown kind", &SchemaConfig{Name: "shop-orders", Kind: ir.SchemaKindAPI, AuthDB: "shop-db", AuthDBKind: "Nope"}, `schema config for shop-orders has an authDb of unknown kind "Nope" (registered kinds: API, DB, General)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateShapeWith(tc.cfg, coreKinds)
			if err == nil || err.Error() != tc.want {
				t.Errorf("ValidateShapeWith error = %v, want %q", err, tc.want)
			}
		})
	}
	if _, err := ValidateShapeWith(api(ServiceDependency{Name: "shop-api", Kind: ir.SchemaKindAPI}), coreKinds); err != nil {
		t.Errorf("an API calling another API: %v", err)
	}
}

// TestBucketsAndTheBucketKind: an API's config lists Bucket services in
// buckets, which the IR records, and a Bucket service's config holds a
// name and a kind and nothing else (D54).
func TestBucketsAndTheBucketKind(t *testing.T) {
	kinds := append(kindList{}, coreKinds...)
	kinds = append(kinds, string(ir.SchemaKindBucket))
	dir := writeConfig(t, "schema.config.yaml", `name: shop-api
kind: API
buckets:
  - { name: shop-media, kind: Bucket }
outputs: {}
`)
	cfg, err := ReadFile(dir, kinds)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	want := []ir.ServiceRef{{Name: "shop-media", Kind: ir.SchemaKindBucket}}
	if schema := cfg.NewSchema(); !reflect.DeepEqual(schema.Buckets, want) {
		t.Errorf("schema buckets = %+v, want %+v", schema.Buckets, want)
	}
	if _, err := ReadFile(writeConfig(t, "schema.config.yaml", "name: shop-media\nkind: Bucket\noutputs: {}\n"), kinds); err != nil {
		t.Errorf("a Bucket service's config: %v", err)
	}

	media := ServiceDependency{Name: "shop-media", Kind: ir.SchemaKindBucket}
	api := func(buckets ...ServiceDependency) *SchemaConfig {
		return &SchemaConfig{Name: "shop-api", Kind: ir.SchemaKindAPI, Buckets: buckets}
	}
	for _, tc := range []struct {
		name string
		cfg  *SchemaConfig
		want string
	}{
		{"on a DB service", &SchemaConfig{Name: "shop-db", Kind: ir.SchemaKindDB, Buckets: []ServiceDependency{media}}, "schema config for shop-db sets buckets, which only an API service may set (this service is kind DB)"},
		{"an API handle", api(ServiceDependency{Name: "shop-orders", Kind: ir.SchemaKindAPI}), `schema config for shop-api lists shop-orders in buckets, a handle of kind "API"; buckets names Bucket services only`},
		{"no name", api(ServiceDependency{Kind: ir.SchemaKindBucket}), "schema config for shop-api has a buckets entry with no name"},
		{"twice", api(media, media), "schema config for shop-api lists bucket shop-media more than once"},
		{"a bucket with outputs", &SchemaConfig{Name: "shop-media", Kind: ir.SchemaKindBucket, Outputs: map[string]any{"types": map[string]any{}}}, "schema config for shop-media sets outputs; a Bucket service generates nothing, so its outputs are {}"},
		{"a bucket with dependencies", &SchemaConfig{Name: "shop-media", Kind: ir.SchemaKindBucket, Dependencies: []ServiceDependency{{Name: "shop-db", Kind: ir.SchemaKindDB}}}, "schema config for shop-media sets authDb or dependencies; a Bucket service names no other service, and the APIs that use it list it in their buckets"},
		{"a public bucket", &SchemaConfig{Name: "shop-media", Kind: ir.SchemaKindBucket, Public: true}, "schema config for shop-media sets public; a Bucket service is private, and a browser reaches an object through a signed URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateShapeWith(tc.cfg, kinds)
			if err == nil || err.Error() != tc.want {
				t.Errorf("ValidateShapeWith error = %v, want %q", err, tc.want)
			}
		})
	}
}

// TestMemoryStoresAndTheMemoryStoreKind: an API's config lists
// MemoryStore services in memoryStores and may name one its
// rateLimitStore, which the IR lists among its memory stores whether or
// not memoryStores names it; a MemoryStore service's config names no
// authDb, is not public and has types alone among its outputs (D75).
func TestMemoryStoresAndTheMemoryStoreKind(t *testing.T) {
	kinds := append(kindList{}, coreKinds...)
	kinds = append(kinds, string(ir.SchemaKindMemoryStore), string(ir.SchemaKindBucket))
	dir := writeConfig(t, "schema.config.yaml", `name: shop-api
kind: API
memoryStores:
  - { name: shop-cache, kind: MemoryStore }
rateLimitStore: { name: shop-limits, kind: MemoryStore }
outputs: {}
`)
	cfg, err := ReadFile(dir, kinds)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	schema := cfg.NewSchema()
	want := []ir.ServiceRef{{Name: "shop-cache", Kind: ir.SchemaKindMemoryStore}, {Name: "shop-limits", Kind: ir.SchemaKindMemoryStore}}
	if !reflect.DeepEqual(schema.MemoryStores, want) {
		t.Errorf("schema memory stores = %+v, want %+v", schema.MemoryStores, want)
	}
	if !reflect.DeepEqual(schema.RateLimitStore, &ir.ServiceRef{Name: "shop-limits", Kind: ir.SchemaKindMemoryStore}) {
		t.Errorf("schema rate limit store = %+v", schema.RateLimitStore)
	}
	listed := &SchemaConfig{Name: "shop-api", Kind: ir.SchemaKindAPI,
		MemoryStores:   []ServiceDependency{{Name: "shop-cache", Kind: ir.SchemaKindMemoryStore}},
		RateLimitStore: &ServiceDependency{Name: "shop-cache", Kind: ir.SchemaKindMemoryStore}}
	if got := listed.NewSchema().MemoryStores; len(got) != 1 {
		t.Errorf("a rateLimitStore memoryStores lists is listed once: %+v", got)
	}
	if _, err := ReadFile(writeConfig(t, "schema.config.yaml", "name: shop-cache\nkind: MemoryStore\ndependencies:\n  - { name: shop-common, kind: General }\noutputs:\n  types:\n    go: { enabled: true }\n"), kinds); err != nil {
		t.Errorf("a MemoryStore service's config: %v", err)
	}

	cache := ServiceDependency{Name: "shop-cache", Kind: ir.SchemaKindMemoryStore}
	api := func(stores ...ServiceDependency) *SchemaConfig {
		return &SchemaConfig{Name: "shop-api", Kind: ir.SchemaKindAPI, MemoryStores: stores}
	}
	for _, tc := range []struct {
		name string
		cfg  *SchemaConfig
		want string
	}{
		{"on a DB service", &SchemaConfig{Name: "shop-db", Kind: ir.SchemaKindDB, MemoryStores: []ServiceDependency{cache}}, "schema config for shop-db sets memoryStores or rateLimitStore, which only an API service may set (this service is kind DB)"},
		{"a rateLimitStore on a General service", &SchemaConfig{Name: "shop-common", Kind: ir.SchemaKindGeneral, RateLimitStore: &cache}, "schema config for shop-common sets memoryStores or rateLimitStore, which only an API service may set (this service is kind General)"},
		{"a Bucket handle", api(ServiceDependency{Name: "shop-media", Kind: ir.SchemaKindBucket}), `schema config for shop-api lists shop-media in memoryStores, a handle of kind "Bucket"; memoryStores names MemoryStore services only`},
		{"no name", api(ServiceDependency{Kind: ir.SchemaKindMemoryStore}), "schema config for shop-api has a memoryStores entry with no name"},
		{"twice", api(cache, cache), "schema config for shop-api lists memory store shop-cache more than once"},
		{"a rateLimitStore of another kind", &SchemaConfig{Name: "shop-api", Kind: ir.SchemaKindAPI, RateLimitStore: &ServiceDependency{Name: "shop-media", Kind: ir.SchemaKindBucket}}, `schema config for shop-api names shop-media its rateLimitStore, a handle of kind "Bucket"; rateLimitStore names a MemoryStore service`},
		{"a store with an authDb", &SchemaConfig{Name: "shop-cache", Kind: ir.SchemaKindMemoryStore, AuthDB: "shop-db"}, "schema config for shop-cache sets authDb; a MemoryStore service authenticates no one, and the APIs that use it list it in their memoryStores"},
		{"a public store", &SchemaConfig{Name: "shop-cache", Kind: ir.SchemaKindMemoryStore, Public: true}, "schema config for shop-cache sets public; a MemoryStore service is reached only by the workloads of the APIs that list it"},
		{"a store with an api", &SchemaConfig{Name: "shop-cache", Kind: ir.SchemaKindMemoryStore, Outputs: map[string]any{"api": map[string]any{"enabled": true}}}, "schema config for shop-cache sets outputs.api; a MemoryStore service's outputs are its definitions, outputs.types, in go, typescript or rust"},
		{"a store in Python", &SchemaConfig{Name: "shop-cache", Kind: ir.SchemaKindMemoryStore, Outputs: map[string]any{"types": map[string]any{"python": map[string]any{"enabled": true}}}}, "schema config for shop-cache sets outputs.types.python; a MemoryStore service's definitions are written in go, typescript or rust"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateShapeWith(tc.cfg, kinds)
			if err == nil || err.Error() != tc.want {
				t.Errorf("ValidateShapeWith error = %v, want %q", err, tc.want)
			}
		})
	}
}

// TestValidateMemoryStoresDeterministicError verifies that when a MemoryStore
// config has multiple invalid outputs or target languages, validateMemoryStores
// always reports the lexicographically first key (D94, #671).
func TestValidateMemoryStoresDeterministicError(t *testing.T) {
	kinds := append(kindList{}, coreKinds...)
	kinds = append(kinds, string(ir.SchemaKindMemoryStore))
	multiOutputs := &SchemaConfig{
		Name: "shop-cache",
		Kind: ir.SchemaKindMemoryStore,
		Outputs: map[string]any{
			"sql": map[string]any{"enabled": true},
			"api": map[string]any{"enabled": true},
			"sdk": map[string]any{"enabled": true},
		},
	}
	wantOutput := "schema config for shop-cache sets outputs.api; a MemoryStore service's outputs are its definitions, outputs.types, in go, typescript or rust"
	multiLangs := &SchemaConfig{
		Name: "shop-cache",
		Kind: ir.SchemaKindMemoryStore,
		Outputs: map[string]any{
			"types": map[string]any{
				"zig":    map[string]any{"enabled": true},
				"java":   map[string]any{"enabled": true},
				"python": map[string]any{"enabled": true},
			},
		},
	}
	wantLang := "schema config for shop-cache sets outputs.types.java; a MemoryStore service's definitions are written in go, typescript or rust"
	for range 50 {
		if _, err := ValidateShapeWith(multiOutputs, kinds); err == nil || err.Error() != wantOutput {
			t.Fatalf("multiOutputs error = %v, want %q", err, wantOutput)
		}
		if _, err := ValidateShapeWith(multiLangs, kinds); err == nil || err.Error() != wantLang {
			t.Fatalf("multiLangs error = %v, want %q", err, wantLang)
		}
	}
}

// TestValidateShapeTakesCIOnAStackOnly: outputs.ci writes a stack's
// workflow (D47), so a config of another kind that sets it is refused.
func TestValidateShapeTakesCIOnAStackOnly(t *testing.T) {
	ci := map[string]any{"ci": map[string]any{"github": map[string]any{}}}
	kinds := append(kindList{}, coreKinds...)
	kinds = append(kinds, string(ir.SchemaKindStack))
	_, err := ValidateShapeWith(&SchemaConfig{Name: "shop-api", Kind: ir.SchemaKindAPI, Outputs: ci}, kinds)
	want := "schema config for shop-api sets outputs.ci, which only a Stack service may set: the generated CI deploys a stack's environments (this service is kind API)"
	if err == nil || err.Error() != want {
		t.Errorf("ValidateShapeWith error = %v, want %q", err, want)
	}
	if _, err := ValidateShapeWith(&SchemaConfig{Name: "shop-stack", Kind: ir.SchemaKindStack, Outputs: ci}, kinds); err != nil {
		t.Errorf("a stack with outputs.ci: %v", err)
	}
}

func TestValidateShapeRejectsUnknownKind(t *testing.T) {
	_, err := ValidateShapeWith(&SchemaConfig{Name: "x", Kind: ir.SchemaKind("DBB")}, coreKinds)
	if err == nil {
		t.Fatal("ValidateShapeWith accepted a kind the set does not know")
	}
	want := `schema config for x has unknown kind "DBB" (registered kinds: API, DB, General)`
	if err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}

	// The set is the caller's: a kind an extension registers is accepted
	// and shows up in the list for the next typo.
	withPlatform := append(kindList{}, coreKinds...)
	withPlatform = append(withPlatform, "Platform")
	if _, err := ValidateShapeWith(&SchemaConfig{Name: "x", Kind: ir.SchemaKind("Platform")}, withPlatform); err != nil {
		t.Errorf("ValidateShapeWith rejected a kind the set knows: %v", err)
	}
	_, err = ValidateShapeWith(&SchemaConfig{Name: "x", Kind: ir.SchemaKind("Platfrom")}, withPlatform)
	if err == nil || !strings.Contains(err.Error(), "registered kinds: API, DB, General, Platform") {
		t.Errorf("error %q does not list the extension kind", err)
	}
}

// TestReadFileNamesTheRegisteredKindsOnATypo is the data-form path end to
// end: the JSON Schema accepts any string for kind, so the typo reaches
// ValidateShapeWith and the diagnostic must name the kinds.
func TestReadFileNamesTheRegisteredKindsOnATypo(t *testing.T) {
	dir := writeConfig(t, "schema.config.json", `{"name": "web-db", "kind": "DBB", "outputs": {}}`)
	_, err := ReadFile(dir, coreKinds)
	if err == nil {
		t.Fatal("ReadFile accepted kind DBB")
	}
	if !strings.Contains(err.Error(), `unknown kind "DBB"`) || !strings.Contains(err.Error(), "registered kinds: API, DB, General") {
		t.Errorf("error %q does not name the typo and the registered kinds", err.Error())
	}
}

func TestReadFileMissing(t *testing.T) {
	if _, err := ReadFile(t.TempDir(), coreKinds); err == nil {
		t.Fatal("ReadFile succeeded with no config present")
	}
}

// TestEmbeddedDefinitionIsCurrent regenerates the JSON Schema from
// @superschematic/schema-config and diffs it against the embedded artifact, so the
// checked-in copy cannot drift from the TypeScript contract. Skipped when
// bun or the package's node_modules are unavailable, and failed instead
// under SUPERSCHEMATIC_REQUIRE_TS_CHECKS=1 (CI installs packages/ first).
//
// ts-json-schema-generator writes no trailing newline and the repo's
// end-of-file-fixer hook adds one, so the comparison ignores a single
// trailing newline on either side.
func TestEmbeddedDefinitionIsCurrent(t *testing.T) {
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, "bun not installed")
	}
	pkgDir, err := filepath.Abs(filepath.Join("..", "..", "..", "packages", "schema-config"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(pkgDir, "node_modules")); err != nil {
		testpaths.RequireOrSkipTS(t, "packages/schema-config dependencies not installed (run bun install in packages/)")
	}

	out := filepath.Join(t.TempDir(), "schema-config.schema.json")
	cmd := exec.Command(bun, "run", "ts-json-schema-generator",
		"--path", "src/index.ts",
		"--type", "SchemaConfigDocument",
		"--id", "superschematic://schema-config.schema.json",
		"--out", out)
	cmd.Dir = pkgDir
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("regenerating schema: %v\n%s", err, output)
	}

	regenerated, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSuffix(string(regenerated), "\n") != strings.TrimSuffix(string(definitionBytes), "\n") {
		t.Error("embedded schema-config.schema.json is stale; run: cd packages/schema-config && bun run gen-json-schema")
	}
}

// TestReadFileReadsASitesDevServer: the data forms carry a Site's dev
// server as the TypeScript form does (D82), and the schema refuses a
// member it does not take.
func TestReadFileReadsASitesDevServer(t *testing.T) {
	kinds := append(kindList{"Site"}, coreKinds...)
	dir := writeConfig(t, "schema.config.yaml", `name: shop-web
kind: Site
site:
  build: build
  dev: { command: vite, port: 5173 }
`)
	cfg, err := ReadFile(dir, kinds)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if cfg.Site == nil || cfg.Site.Dev == nil || *cfg.Site.Dev != (ir.SiteDevConfig{Command: "vite", Port: 5173}) {
		t.Fatalf("site = %+v", cfg.Site)
	}
	dir = writeConfig(t, "schema.config.json", `{"name": "shop-web", "kind": "Site", "site": {"dev": {"script": "dev"}}}`)
	if _, err := ReadFile(dir, kinds); err == nil || !strings.Contains(err.Error(), "script") {
		t.Fatalf("ReadFile of a dev server with a script: %v", err)
	}
}

// TestReadFileTakesStandaloneOnAnAPIsOutput: outputs.api.standalone
// (#1098) is a key of the API's output, a boolean, which a data-form
// config carries as the TypeScript form does.
func TestReadFileTakesStandaloneOnAnAPIsOutput(t *testing.T) {
	cfg, err := ReadFile(writeConfig(t, "schema.config.json", `{"name": "shop-api", "kind": "API", "outputs": {"api": {"enabled": true, "language": "TYPESCRIPT", "standalone": true}}}`), coreKinds)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if api, _ := cfg.Outputs["api"].(map[string]any); api["standalone"] != true {
		t.Errorf("outputs.api = %v", cfg.Outputs["api"])
	}
	_, err = ReadFile(writeConfig(t, "schema.config.json", `{"name": "shop-api", "kind": "API", "outputs": {"api": {"enabled": true, "standalone": "yes"}}}`), coreKinds)
	if err == nil || !strings.Contains(err.Error(), "standalone") {
		t.Errorf("a standalone that is no boolean: %v", err)
	}
}

// TestClientVersionsIsAnAPIsAlone: clientVersions (D143) is read from a
// data-form config into the schema, and refused on a service that is no
// API, which serves no request.
func TestClientVersionsIsAnAPIsAlone(t *testing.T) {
	cfg, err := ReadFile(writeConfig(t, "schema.config.yaml", "name: shop-api\nkind: API\nclientVersions: true\noutputs: {}\n"), coreKinds)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !cfg.ClientVersions || !cfg.NewSchema().ClientVersions {
		t.Errorf("clientVersions: true reads as %+v", cfg)
	}
	if cfg, err := ReadFile(writeConfig(t, "schema.config.json", `{"name": "shop-api", "kind": "API", "outputs": {}}`), coreKinds); err != nil || cfg.ClientVersions || cfg.NewSchema().ClientVersions {
		t.Errorf("a config without clientVersions: %+v, %v", cfg, err)
	}
	_, err = ReadFile(writeConfig(t, "schema.config.yaml", "name: shop-db\nkind: DB\nclientVersions: true\noutputs: {}\n"), coreKinds)
	if err == nil || !strings.Contains(err.Error(), "schema config for shop-db sets clientVersions, which only an API service may set (this service is kind DB)") {
		t.Errorf("clientVersions on a DB service: %v", err)
	}
	if _, err := ReadFile(writeConfig(t, "schema.config.yaml", "name: shop-api\nkind: API\nclientVersions: yes please\noutputs: {}\n"), coreKinds); err == nil {
		t.Error("clientVersions that is no boolean was read")
	}
}

// TestContentAddressedIsABucketsAlone: a Bucket service's contentAddressed
// and maxBytes (D142) are read from a data-form config; maxBytes is 32 MiB
// when absent; and each is refused where it means nothing: on a service
// that is no Bucket, maxBytes without contentAddressed, and a maxBytes
// that is not above 0.
func TestContentAddressedIsABucketsAlone(t *testing.T) {
	kinds := append(kindList{}, coreKinds...)
	kinds = append(kinds, string(ir.SchemaKindBucket))
	cfg, err := ReadFile(writeConfig(t, "schema.config.yaml", "name: shop-blobs\nkind: Bucket\ncontentAddressed: true\nmaxBytes: 1048576\noutputs: {}\n"), kinds)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if !cfg.ContentAddressed || cfg.MaxBytes != 1<<20 || cfg.ContentMaxBytes() != 1<<20 {
		t.Errorf("config = %+v", cfg)
	}
	cfg, err = ReadFile(writeConfig(t, "schema.config.json", `{"name": "shop-blobs", "kind": "Bucket", "contentAddressed": true, "outputs": {}}`), kinds)
	if err != nil || !cfg.ContentAddressed || cfg.MaxBytes != 0 || cfg.ContentMaxBytes() != ir.DefaultContentMaxBytes || ir.DefaultContentMaxBytes != 32<<20 {
		t.Errorf("a content-addressed bucket with no maxBytes: %+v, %v", cfg, err)
	}
	for config, want := range map[string]string{
		"name: shop-api\nkind: API\ncontentAddressed: true\noutputs: {}\n":                    "schema config for shop-api sets contentAddressed, which only a Bucket service may set (this service is kind API)",
		"name: shop-blobs\nkind: Bucket\nmaxBytes: 1024\noutputs: {}\n":                       "schema config for shop-blobs sets maxBytes without contentAddressed",
		"name: shop-blobs\nkind: Bucket\ncontentAddressed: true\nmaxBytes: -1\noutputs: {}\n": "schema config for shop-blobs sets maxBytes to -1; it is a whole number of bytes above 0",
	} {
		if _, err := ReadFile(writeConfig(t, "schema.config.yaml", config), kinds); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", config, err, want)
		}
	}
	if _, err := ReadFile(writeConfig(t, "schema.config.yaml", "name: shop-blobs\nkind: Bucket\ncontentAddressed: true\nmaxBytes: 1.5\noutputs: {}\n"), kinds); err == nil {
		t.Error("a maxBytes that is no whole number was read")
	}
}

func TestTenancyConfigValidationAndCopy(t *testing.T) {
	// Valid DB tenancy config.
	dbDir := writeConfig(t, "schema.config.json", `{
		"name": "app-db",
		"kind": "DB",
		"tenancy": {"table": "Workspace", "defaultScoped": true},
		"outputs": {}
	}`)
	dbCfg, err := ReadFile(dbDir, coreKinds)
	if err != nil {
		t.Fatalf("ReadFile(DB): %v", err)
	}
	dbSchema := dbCfg.NewSchema()
	if dbSchema.Tenancy == nil || dbSchema.Tenancy.Table != "Workspace" || !dbSchema.Tenancy.DefaultScoped {
		t.Fatalf("DB schema.Tenancy = %+v", dbSchema.Tenancy)
	}

	// Valid API tenancy config for each resolve mode.
	for _, mode := range []string{ir.TenancyResolveHost, ir.TenancyResolvePathPrefix, ir.TenancyResolveIssuerClaim} {
		apiDir := writeConfig(t, "schema.config.yaml", "name: app-api\nkind: API\ntenancy:\n  resolve: "+mode+"\n  failClosedOnUnknownHost: false\n  issuerClaim: tenant_id\noutputs: {}\n")
		apiCfg, err := ReadFile(apiDir, coreKinds)
		if err != nil {
			t.Fatalf("ReadFile(API %s): %v", mode, err)
		}
		apiSchema := apiCfg.NewSchema()
		if apiSchema.Tenancy == nil || apiSchema.Tenancy.Resolve != mode || apiSchema.Tenancy.FailsClosedOnUnknownHost() || apiSchema.Tenancy.IssuerClaim != "tenant_id" {
			t.Fatalf("API schema.Tenancy (%s) = %+v", mode, apiSchema.Tenancy)
		}
		// Ensure FailClosedOnUnknownHost pointer is deep-copied.
		*apiSchema.Tenancy.FailClosedOnUnknownHost = true
		if *apiCfg.Tenancy.FailClosedOnUnknownHost {
			t.Errorf("mutating schema.Tenancy.FailClosedOnUnknownHost mutated cfg.Tenancy")
		}
	}

	// Invalid shapes via ReadFile and ValidateShapeWith.
	failClosed := true
	refused := []struct {
		name string
		cfg  *SchemaConfig
		want string
	}{
		{
			name: "DB with resolve",
			cfg:  &SchemaConfig{Name: "app-db", Kind: ir.SchemaKindDB, Tenancy: &TenancyConfig{Resolve: ir.TenancyResolveHost}},
			want: "API tenancy options",
		},
		{
			name: "DB with failClosedOnUnknownHost",
			cfg:  &SchemaConfig{Name: "app-db", Kind: ir.SchemaKindDB, Tenancy: &TenancyConfig{FailClosedOnUnknownHost: &failClosed}},
			want: "API tenancy options",
		},
		{
			name: "DB with issuerClaim",
			cfg:  &SchemaConfig{Name: "app-db", Kind: ir.SchemaKindDB, Tenancy: &TenancyConfig{IssuerClaim: "tid"}},
			want: "API tenancy options",
		},
		{
			name: "API with table",
			cfg:  &SchemaConfig{Name: "app-api", Kind: ir.SchemaKindAPI, Tenancy: &TenancyConfig{Table: "Workspace"}},
			want: "DB tenancy options",
		},
		{
			name: "API with defaultScoped",
			cfg:  &SchemaConfig{Name: "app-api", Kind: ir.SchemaKindAPI, Tenancy: &TenancyConfig{DefaultScoped: true}},
			want: "DB tenancy options",
		},
		{
			name: "API with invalid resolve",
			cfg:  &SchemaConfig{Name: "app-api", Kind: ir.SchemaKindAPI, Tenancy: &TenancyConfig{Resolve: "subdomain"}},
			want: `tenancy.resolve to "subdomain"`,
		},
		{
			name: "General with tenancy",
			cfg:  &SchemaConfig{Name: "shared", Kind: ir.SchemaKindGeneral, Tenancy: &TenancyConfig{Table: "Workspace"}},
			want: "only a DB or API service may set",
		},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateShapeWith(tc.cfg, coreKinds)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("ValidateShapeWith error = %v, want substring %q", err, tc.want)
			}
		})
	}

	// JSON Schema rejects invalid resolve mode and unknown keys under tenancy.
	for _, bad := range []string{
		`{"name": "app-api", "kind": "API", "tenancy": {"resolve": "subdomain"}, "outputs": {}}`,
		`{"name": "app-db", "kind": "DB", "tenancy": {"bogus": true}, "outputs": {}}`,
	} {
		if _, err := ReadFile(writeConfig(t, "schema.config.json", bad), coreKinds); err == nil {
			t.Errorf("ReadFile accepted invalid tenancy JSON: %s", bad)
		}
	}
}
