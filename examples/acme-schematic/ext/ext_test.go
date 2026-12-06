package ext_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/cli"
	"github.com/parable-work/superschematic/generator"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"

	"example.com/acme/schematic/ext"
)

// schemasRoot is the example's schemas root, relative to this package.
const schemasRoot = "../schemas"

func assemble(t *testing.T) (*registry.Registry, registry.Naming) {
	t.Helper()
	names, err := registry.LoadNaming(schemasRoot)
	if err != nil {
		t.Fatalf("LoadNaming: %v", err)
	}
	reg, err := generator.Assemble(names, ext.Extension{})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	return reg, names
}

func TestExtensionRegistersEverySurface(t *testing.T) {
	reg, names := assemble(t)

	// The core is not an extension; only the ones passed to Assemble list.
	if got := reg.Extensions(); strings.Join(got, ",") != "acme" {
		t.Fatalf("Extensions = %v, want acme", got)
	}
	if got := reg.Kinds(); strings.Join(got, ",") != "API,Bucket,Catalog,DB,General,MemoryStore,Site,Stack,Tasks" {
		t.Fatalf("Kinds = %v, want the core kinds plus Catalog", got)
	}

	var pipeline []string
	for _, gen := range reg.Pipeline(ext.Kind) {
		pipeline = append(pipeline, gen.Name)
	}
	if strings.Join(pipeline, ",") != "types,catalog,acmeManifest" {
		t.Fatalf("Catalog pipeline = %v, want types, catalog, then the manifest appended", pipeline)
	}
	for _, kind := range []string{"DB", "API", "General"} {
		last := reg.Pipeline(kind)
		if len(last) == 0 || last[len(last)-1].Name != "acmeManifest" {
			t.Fatalf("%s pipeline = %v, want acmeManifest appended", kind, last)
		}
	}

	var docs []string
	for _, doc := range reg.Documents() {
		docs = append(docs, doc.Name)
	}
	if strings.Join(docs, ",") != ext.DocumentName {
		t.Fatalf("Documents = %v, want only %s", docs, ext.DocumentName)
	}
	if got := reg.AuthProviders(); strings.Join(got, ",") != "apikey,session" {
		t.Fatalf("AuthProviders = %v, want apikey and session", got)
	}
	uploads, ok := reg.Scalars().(registry.UploadCatalog)
	if !ok {
		t.Fatal("Scalars() is not the acme catalog: it declares no upload scalars")
	}
	if _, ok := uploads.Upload(ext.PhotoScalar); !ok {
		t.Fatalf("the acme catalog does not declare %s a file upload", ext.PhotoScalar)
	}
	if got, want := len(reg.Scalars().Names()), len(registry.CoreScalars().Names())+1; got != want {
		t.Fatalf("acme catalog has %d scalars, want the core's plus %s (%d)", got, ext.PhotoScalar, want)
	}
	if names.AuthProvider != "apikey" {
		t.Fatalf("naming selects %q, want apikey", names.AuthProvider)
	}
	var hooks []string
	for _, hook := range reg.BuildAllHooks() {
		hooks = append(hooks, hook.Name)
	}
	// The core's hook installs a Tasks service's task file (D203).
	if strings.Join(hooks, ",") != "tasks-install,acmeInventory" {
		t.Fatalf("BuildAllHooks = %v, want the core's tasks-install, then acmeInventory", hooks)
	}
	for _, kind := range []string{"DB", "API", "General", ext.Kind} {
		var scoped bool
		for _, check := range reg.Checks(kind) {
			scoped = scoped || check.Name == ext.ProjectionScopeRule
		}
		if scoped != (kind == "DB") {
			t.Fatalf("%s checks include %s: %v, want it on DB only", kind, ext.ProjectionScopeRule, scoped)
		}
	}
}

// TestInventoryHookReadsOutputDirs runs the hook the way build-all does after
// every service came from the cache: no IR for any service, only their
// output directories.
func TestInventoryHookReadsOutputDirs(t *testing.T) {
	reg, names := assemble(t)
	// The core registers one hook of its own, which installs a Tasks
	// service's task file (D203); acme's follows it.
	var hooks []registry.BuildAllHook
	for _, hook := range reg.BuildAllHooks() {
		if hook.Extension == ext.Name {
			hooks = append(hooks, hook)
		}
	}
	if len(hooks) != 1 {
		t.Fatalf("acme's BuildAllHooks = %v, want one", hooks)
	}
	out := t.TempDir()
	var services []registry.BuildAllService
	for _, m := range []ext.Manifest{
		{Service: "shop-db", Kind: "DB", Region: "eu", Types: []string{"Product"}},
		{Service: "shop-catalog", Kind: ext.Kind, Region: "eu", Types: []string{"Bundle", "Product"}},
	} {
		dir := ext.ManifestDir(out, m.Service)
		writeJSON(t, filepath.Join(dir, "manifest.json"), m)
		services = append(services, registry.BuildAllService{
			Name:       m.Service,
			Kind:       m.Kind,
			OutputDirs: []string{filepath.Join(out, "types", "go", m.Service), dir},
		})
	}
	bc := registry.BuildAllContext{
		Services:   services,
		SchemaFor:  func(string) (*ir.Schema, bool) { return nil, false },
		OutputRoot: out,
		Naming:     names,
		Log:        new(bytes.Buffer),
	}
	if err := hooks[0].Run(context.Background(), bc); err != nil {
		t.Fatalf("acmeInventory: %v", err)
	}
	var inventory ext.Inventory
	readJSON(t, ext.InventoryPath(out), &inventory)
	if len(inventory.Services) != 2 || inventory.Services[0].Service != "shop-db" || inventory.Services[1].Kind != ext.Kind {
		t.Fatalf("inventory = %+v, want shop-db then shop-catalog", inventory)
	}

	// A service whose manifest is missing from its output fails the hook
	// instead of dropping out of the inventory.
	if err := os.Remove(filepath.Join(ext.ManifestDir(out, "shop-catalog"), "manifest.json")); err != nil {
		t.Fatal(err)
	}
	err := hooks[0].Run(context.Background(), bc)
	if err == nil || !strings.Contains(err.Error(), "shop-catalog") {
		t.Fatalf("acmeInventory with a missing manifest: err = %v, want shop-catalog named", err)
	}
}

func TestCoreRegistryHasNoAcmeSurface(t *testing.T) {
	reg, err := generator.Assemble(registry.DefaultNaming())
	if err != nil {
		t.Fatalf("Assemble core: %v", err)
	}
	if got := reg.Kinds(); strings.Join(got, ",") != "API,Bucket,DB,General,MemoryStore,Site,Stack,Tasks" {
		t.Fatalf("core Kinds = %v, want no Catalog", got)
	}
	if len(reg.Documents()) != 0 {
		t.Fatalf("core Documents = %v, want none", reg.Documents())
	}
	if got := reg.AuthProviders(); strings.Join(got, ",") != "session" {
		t.Fatalf("core AuthProviders = %v, want session only", got)
	}
	if _, ok := reg.Scalars().Scalar(ext.PhotoScalar); ok {
		t.Fatalf("core Scalars knows %s", ext.PhotoScalar)
	}
}

func TestUnknownExtensionConfigKeyFailsAssembly(t *testing.T) {
	names, err := registry.ParseNaming([]byte("[extension.acme]\nregion = \"eu\"\nshelves = 3\n"), "superschematic.toml")
	if err != nil {
		t.Fatalf("ParseNaming: %v", err)
	}
	_, err = generator.Assemble(names, ext.Extension{})
	if err == nil || !strings.Contains(err.Error(), `unknown key "shelves"`) {
		t.Fatalf("Assemble err = %v, want the unknown key named", err)
	}
}

func TestCatalogServiceLoadsAndGenerates(t *testing.T) {
	reg, names := assemble(t)
	servicePath := filepath.Join(schemasRoot, "services", "shop-catalog")

	schema, cfg, err := loader.LoadServiceWithConfig(servicePath, loader.WithRegistry(reg), loader.WithNaming(names))
	if err != nil {
		t.Fatalf("LoadServiceWithConfig: %v", err)
	}
	if string(schema.Kind) != ext.Kind {
		t.Fatalf("Kind = %q, want %s", schema.Kind, ext.Kind)
	}

	shelf, ok, err := ext.ShelfOf(field(t, schema, "Product", "sku"))
	if err != nil || !ok {
		t.Fatalf("ShelfOf(Product.sku) = %v, %v, %v; want the @shelf payload", shelf, ok, err)
	}
	if shelf.Aisle != 3 || shelf.Bay != "B" {
		t.Fatalf("Product.sku shelf = %+v, want aisle 3 bay B", shelf)
	}
	if _, ok, _ := ext.ShelfOf(field(t, schema, "Product", "name")); ok {
		t.Fatal("Product.name carries a shelf it never declared")
	}
	for _, c := range []struct {
		typeName, fieldName string
		want                bool
	}{{"Product", "sku", true}, {"Product", "barcode", false}, {"Bundle", "code", true}} {
		if got, err := ext.IsFeedKey(field(t, schema, c.typeName, c.fieldName)); err != nil || got != c.want {
			t.Fatalf("IsFeedKey(%s.%s) = %v, %v; want %v", c.typeName, c.fieldName, got, err, c.want)
		}
	}
	// @crossSell names a class as a value; the IR holds {"class": "Product"}.
	if got := string(schema.Types["Bundle"].Extensions[ext.Name]); got != `{"crossSell":{"with":{"class":"Product"}}}` {
		t.Fatalf("Bundle extensions.acme = %s, want the @crossSell class reference", got)
	}
	if with, ok, err := ext.CrossSellOf(schema.Types["Bundle"]); err != nil || !ok || with != "Product" {
		t.Fatalf("CrossSellOf(Bundle) = %q, %v, %v; want Product", with, ok, err)
	}
	if _, ok, _ := ext.CrossSellOf(schema.Types["Product"]); ok {
		t.Fatal("Product carries a @crossSell it never declared")
	}

	// Acme.Photo comes from the acme scalar catalog with its upload
	// metadata, so Validate<Acme.Photo, { uploadMaxBytes }> passes the
	// file-upload check that runs after hydration.
	photo := schema.Scalars[ext.PhotoScalar]
	if photo == nil || photo.FileUpload == nil || photo.FileUpload.MaxSize != ext.PhotoUpload.FileUpload.MaxSize || photo.FileUpload.Category != "image" {
		t.Fatalf("%s = %+v, want the catalog's upload metadata", ext.PhotoScalar, photo)
	}
	if bound := field(t, schema, "Product", "photo").ValidateUploadMaxBytes; bound == nil || *bound != 2<<20 {
		t.Fatalf("Product.photo uploadMaxBytes = %v, want 2 MiB", bound)
	}

	raw, ok := schema.Documents[ext.DocumentName]
	if !ok {
		t.Fatalf("Documents = %v, want %s loaded from the sidecar", schema.Documents, ext.DocumentName)
	}
	var doc ext.CatalogConfig
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode %s: %v", ext.DocumentName, err)
	}
	if doc.Region != "eu" || doc.Currency != "EUR" || doc.Aisles != 16 {
		t.Fatalf("catalog.config = %+v, want the sidecar's values", doc)
	}

	out := t.TempDir()
	var log bytes.Buffer
	result, err := generator.Run(schema, cfg, registry.Options{
		OutputRoot:  out,
		ServicePath: servicePath,
		Naming:      names,
		Registry:    reg,
		Log:         &log,
	})
	if err != nil {
		t.Fatalf("Generate: %v\n%s", err, log.String())
	}
	for _, key := range []string{"catalog", ext.DocumentName, "acmeManifest"} {
		if _, ok := result.Outputs[key]; !ok {
			t.Fatalf("Outputs = %v, want %q", result.Outputs, key)
		}
	}

	var catalog ext.Catalog
	readJSON(t, filepath.Join(ext.CatalogDir(out, "shop-catalog"), "catalog.json"), &catalog)
	if len(catalog.Shelves) != 3 || catalog.Shelves["Bundle.code"].Aisle != 12 {
		t.Fatalf("catalog.json = %+v, want the three shelved fields", catalog)
	}
	if len(catalog.FeedKeys) != 2 || strings.Join(catalog.FeedKeys["Product"], ",") != "sku" || strings.Join(catalog.FeedKeys["Bundle"], ",") != "code" {
		t.Fatalf("catalog.json feedKeys = %v, want Product sku and Bundle code", catalog.FeedKeys)
	}
	if len(catalog.CrossSells) != 1 || catalog.CrossSells["Bundle"] != "Product" {
		t.Fatalf("catalog.json crossSells = %v, want Bundle beside Product", catalog.CrossSells)
	}
	var config ext.CatalogConfig
	readJSON(t, filepath.Join(ext.CatalogDir(out, "shop-catalog"), "config.json"), &config)
	if config != doc {
		t.Fatalf("config.json = %+v, want %+v", config, doc)
	}
	var manifest ext.Manifest
	readJSON(t, filepath.Join(ext.ManifestDir(out, "shop-catalog"), "manifest.json"), &manifest)
	if manifest.Kind != ext.Kind || manifest.Region != "eu" || strings.Join(manifest.Types, ",") != "Bundle,Product" {
		t.Fatalf("manifest.json = %+v, want Catalog kind, region eu, both types", manifest)
	}
}

// TestFieldDirectivesSurviveTheDataFormWriters: format writes the Catalog
// service's TypeScript file through the IR as YAML and as JSON, and each
// twin, loaded as its own service, gives the TypeScript load's types, with
// @feedKey and @shelf in every field's extensions.acme slot and @crossSell's
// class, written {"class": "Product"}, in Bundle's. Only the file that owns
// each type differs.
func TestFieldDirectivesSurviveTheDataFormWriters(t *testing.T) {
	reg, names := assemble(t)
	servicePath := filepath.Join(schemasRoot, "services", "shop-catalog")
	fromTS, err := loader.LoadService(servicePath, loader.WithRegistry(reg), loader.WithNaming(names))
	if err != nil {
		t.Fatalf("LoadService(TypeScript): %v", err)
	}
	want := typesWithoutOwner(t, fromTS)

	for _, format := range []string{"yaml", "json"} {
		t.Run(format, func(t *testing.T) {
			var out, errOut bytes.Buffer
			cmd := cli.New(cli.Config{Name: "acme-schematic"}, ext.Extension{})
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)
			cmd.SetArgs([]string{"format", "--to=" + format, "--stdout", filepath.Join(servicePath, "src", "catalog.schema.ts")})
			if err := cmd.Execute(); err != nil {
				t.Fatalf("format --to=%s: %v\n%s", format, err, errOut.String())
			}

			twin := t.TempDir()
			sidecar, err := os.ReadFile(filepath.Join(servicePath, "catalog.config.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			files := map[string][]byte{
				"schema.config.json":           []byte(`{"name": "shop-catalog", "kind": "Catalog", "outputs": {"catalog": {"enabled": true}}}`),
				"catalog.config.yaml":          sidecar,
				"src/catalog.schema." + format: out.Bytes(),
			}
			for name, body := range files {
				path := filepath.Join(twin, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, body, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			fromData, err := loader.LoadService(twin, loader.WithRegistry(reg), loader.WithNaming(names))
			if err != nil {
				t.Fatalf("LoadService(%s twin): %v\n%s", format, err, out.String())
			}
			if got := typesWithoutOwner(t, fromData); got != want {
				t.Fatalf("%s twin types differ from the TypeScript load:\n got %s\nwant %s", format, got, want)
			}
			if key, err := ext.IsFeedKey(field(t, fromData, "Product", "sku")); err != nil || !key {
				t.Fatalf("%s twin: IsFeedKey(Product.sku) = %v, %v; want true", format, key, err)
			}
			if with, ok, err := ext.CrossSellOf(fromData.Types["Bundle"]); err != nil || !ok || with != "Product" {
				t.Fatalf("%s twin: CrossSellOf(Bundle) = %q, %v, %v; want Product", format, with, ok, err)
			}
		})
	}
}

// TestAcmePhotoRoundTripsThroughTypeScript: format --to=ts imports the
// Acme namespace from @acme/schema, the package acme's scalar catalog names
// for it, so a data-form Catalog schema with an Acme.Photo field, written to
// TypeScript, loads back with the catalog's upload metadata and gives the
// data form's types. Imported from superscalar, which has no Acme, it would
// not compile. The schema is a Catalog's: @acme/schema's decorators are
// all Catalog's, so another kind may not import it.
func TestAcmePhotoRoundTripsThroughTypeScript(t *testing.T) {
	reg, names := assemble(t)
	config := `{"name": "album", "kind": "Catalog", "outputs": {}}`
	jsonService := writeService(t, map[string]string{
		"schema.config.json": config,
		"src/album.schema.json": `{
			"name": "album",
			"kind": "Catalog",
			"scalars": {
				"Acme.Photo": {"name": "Acme.Photo", "languagePrimitive": "string"},
				"Identity.Name": {"name": "Identity.Name", "languagePrimitive": "string"}
			},
			"types": {
				"Album": {
					"name": "Album",
					"role": "EmbeddedStruct",
					"fields": [
						{"name": "title", "typeRef": {"name": "Identity.Name"}, "required": true},
						{"name": "cover", "typeRef": {"name": "Acme.Photo"}, "required": true}
					]
				}
			}
		}`,
	})
	fromJSON, err := loader.LoadService(jsonService, loader.WithRegistry(reg), loader.WithNaming(names))
	if err != nil {
		t.Fatalf("LoadService(JSON): %v", err)
	}

	var out, errOut bytes.Buffer
	cmd := cli.New(cli.Config{Name: "acme-schematic"}, ext.Extension{})
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetArgs([]string{"format", "--to=ts", "--stdout", filepath.Join(jsonService, "src", "album.schema.json")})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("format --to=ts: %v\n%s", err, errOut.String())
	}
	for _, line := range []string{`import { Acme } from "@acme/schema";`, `import { Identity } from "superscalar";`} {
		if !strings.Contains(out.String(), line+"\n") {
			t.Fatalf("format --to=ts wrote no %s:\n%s", line, out.String())
		}
	}

	base, err := filepath.Abs(filepath.Join(schemasRoot, "tsconfig.base.json"))
	if err != nil {
		t.Fatal(err)
	}
	tsconfig, err := json.Marshal(map[string]any{"extends": filepath.ToSlash(base), "include": []string{"src/**/*.ts"}})
	if err != nil {
		t.Fatal(err)
	}
	tsService := writeService(t, map[string]string{
		"schema.config.json":  config,
		"tsconfig.json":       string(tsconfig),
		"src/album.schema.ts": out.String(),
	})
	fromTS, err := loader.LoadService(tsService, loader.WithRegistry(reg), loader.WithNaming(names))
	if err != nil {
		t.Fatalf("LoadService(TypeScript): %v\n%s", err, out.String())
	}
	if got, want := typesWithoutOwner(t, fromTS), typesWithoutOwner(t, fromJSON); got != want {
		t.Fatalf("TypeScript types differ from the JSON load:\n got %s\nwant %s", got, want)
	}
	photo := fromTS.Scalars[ext.PhotoScalar]
	if photo == nil || photo.FileUpload == nil || photo.FileUpload.MaxSize != ext.PhotoUpload.FileUpload.MaxSize {
		t.Fatalf("%s = %+v, want the catalog's upload metadata", ext.PhotoScalar, photo)
	}
}

// writeService writes files, keyed by slash path, into a new temporary
// service directory and returns it.
func writeService(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// typesWithoutOwner is the IR of a schema's types as JSON, without the
// file each type came from.
func typesWithoutOwner(t *testing.T, schema *ir.Schema) string {
	t.Helper()
	types := make(map[string]ir.TypeDef, len(schema.Types))
	for name, td := range schema.Types {
		copied := *td
		copied.Owner = ""
		types[name] = copied
	}
	b, err := json.Marshal(types)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestShelfOnNonCatalogSchemaIsRejected(t *testing.T) {
	reg, names := assemble(t)
	root := t.TempDir()
	service := filepath.Join(root, "services", "bad-db")
	if err := os.MkdirAll(filepath.Join(service, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"schema.config.json": `{"name": "bad-db", "kind": "DB", "outputs": {}}`,
		"src/bad.schema.json": `{
			"name": "bad-db",
			"kind": "DB",
			"types": {
				"Thing": {
					"name": "Thing",
					"role": "DBTable",
					"fields": [{"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": true, "extensions": {"acme": {"shelf": {"aisle": 1}}}}]
				}
			}
		}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(service, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_, err := loader.LoadService(service, loader.WithRegistry(reg), loader.WithNaming(names))
	if err == nil {
		t.Fatal("a DB schema carrying @shelf loaded; the decorator is Catalog-only")
	}
	if !strings.Contains(err.Error(), "shelf") {
		t.Fatalf("err = %v, want it to name the decorator", err)
	}
}

// TestCrossSellOfAnUnknownClassIsRejected: the data forms write
// @crossSell's class by name, and the loader fails a name the schema neither
// declares nor imports, naming it. The TypeScript form cannot reach this:
// the compiler resolves the class.
func TestCrossSellOfAnUnknownClassIsRejected(t *testing.T) {
	reg, names := assemble(t)
	service := t.TempDir()
	if err := os.MkdirAll(filepath.Join(service, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"schema.config.json": `{"name": "shop-catalog", "kind": "Catalog", "outputs": {}}`,
		"src/catalog.schema.yaml": `types:
  Bundle:
    name: Bundle
    role: EmbeddedStruct
    extensions:
      acme:
        crossSell: { with: { class: Product } }
    fields:
      - name: code
        typeRef: { name: string }
        required: true
`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(service, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_, err := loader.LoadService(service, loader.WithRegistry(reg), loader.WithNaming(names))
	want := `type "Bundle": @crossSell names class "Product", which this schema neither declares nor imports`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("err = %v, want it to contain %q", err, want)
	}
}

// TestProjectionPolicyRequiresTheShopScope: acme's check on the core
// DB kind refuses a projection view whose first where rule does not bind
// acme.shop_id, in any authoring form; the core registry loads the same
// schema, because the core requires no rule of its own.
func TestProjectionPolicyRequiresTheShopScope(t *testing.T) {
	reg, names := assemble(t)
	shopDB, err := loader.LoadService(filepath.Join(schemasRoot, "services", "shop-db"), loader.WithRegistry(reg), loader.WithNaming(names))
	if err != nil {
		t.Fatalf("shop-db binds the scope and must load: %v", err)
	}
	if stock := shopDB.Types["ShopStock"]; stock == nil || stock.Role != ir.RoleProjection || stock.Projection.Pool != "storefront" {
		t.Fatalf("ShopStock projection = %+v", stock)
	}

	root := t.TempDir()
	service := filepath.Join(root, "services", "leaky-db")
	if err := os.MkdirAll(filepath.Join(service, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"schema.config.json": `{"name": "leaky-db", "kind": "DB", "outputs": {}}`,
		"src/leaky.schema.json": `{
			"name": "leaky-db",
			"kind": "DB",
			"scalars": {"Identity.UUID": {"name": "Identity.UUID", "languagePrimitive": "string"}},
			"types": {
				"Stock": {
					"name": "Stock",
					"role": "DBTable",
					"fields": [
						{"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": true, "key": true},
						{"name": "shop", "typeRef": {"name": "Identity.UUID"}, "required": true},
						{"name": "quantity", "typeRef": {"name": "number"}, "required": true}
					]
				},
				"AllStock": {
					"name": "AllStock",
					"role": "Projection",
					"projection": {
						"pool": "storefront",
						"name": "all_stock",
						"migration": "20260923120001",
						"source": "Stock",
						"predicates": [{"column": "base.shop", "setting": "acme.shop_id", "optional": true}]
					},
					"fields": [{"name": "quantity", "typeRef": {"name": "number"}, "required": true}]
				}
			}
		}`,
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(service, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	_, err = loader.LoadService(service, loader.WithRegistry(reg), loader.WithNaming(names))
	if err == nil || !strings.Contains(err.Error(), "AllStock: the first where rule of a projection must bind acme.shop_id") {
		t.Fatalf("an optional scope binding passed acme's policy: %v", err)
	}

	core, err := generator.Assemble(registry.DefaultNaming())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loader.LoadService(service, loader.WithRegistry(core)); err != nil {
		t.Fatalf("the core registry must load a projection with any rules: %v", err)
	}
}

func field(t *testing.T, schema *ir.Schema, typeName, fieldName string) *ir.FieldDef {
	t.Helper()
	td, ok := schema.Types[typeName]
	if !ok {
		t.Fatalf("type %s missing from the IR", typeName)
	}
	for _, fd := range td.Fields {
		if fd.Name == fieldName {
			return fd
		}
	}
	t.Fatalf("%s.%s missing from the IR", typeName, fieldName)
	return nil
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
}

// TestDeclaredFieldsChecksLabelDeclarations runs the fields command's
// program over the example's labels: a relative import between declaration
// files resolves, and each field carries the compiler's type.
func TestDeclaredFieldsChecksLabelDeclarations(t *testing.T) {
	fields, err := ext.DeclaredFields("../labels", "shelf-label.d.ts", "ShelfLabel")
	if err != nil {
		t.Fatalf("DeclaredFields: %v", err)
	}
	var got []string
	for _, field := range fields {
		got = append(got, field.Name+": "+field.Type)
	}
	want := "sku: string, price: number, currency: Currency, location: Location, promo: string | undefined"
	if strings.Join(got, ", ") != want {
		t.Fatalf("fields = %s, want %s", strings.Join(got, ", "), want)
	}
	if _, err := ext.DeclaredFields("../labels", "shelf-label.d.ts", "Shelf"); err == nil || !strings.Contains(err.Error(), "declares no interface or type alias Shelf") {
		t.Fatalf("unknown type: err = %v", err)
	}
}

func TestDeclaredFieldsReportsLocatedDiagnostics(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bad.d.ts"), []byte("export interface Bad { price: Money; }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := ext.DeclaredFields(dir, "bad.d.ts", "Bad")
	if err == nil || !strings.HasPrefix(err.Error(), "bad.d.ts:1:31: ") || !strings.Contains(err.Error(), "Money") {
		t.Fatalf("err = %v, want the unknown name located at bad.d.ts:1:31", err)
	}
}

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}
