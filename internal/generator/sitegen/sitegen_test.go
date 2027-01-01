package sitegen_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sdkgen"
	"github.com/parable-work/superschematic/internal/generator/sitegen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// shopWeb is a Site schema that calls shop-api, which has @subscribable
// operations, and shop-reports, which has none.
func shopWeb() *ir.Schema {
	return &ir.Schema{
		Name:  "shop-web",
		Kind:  ir.SchemaKindSite,
		Calls: []ir.ServiceRef{{Name: "shop-api", Kind: ir.SchemaKindAPI}, {Name: "shop-reports", Kind: ir.SchemaKindAPI}},
	}
}

func TestScaffoldOutputDirectory(t *testing.T) {
	schema := shopWeb()
	for _, output := range []string{"my dist", "dist\n!src", "./-f"} {
		schema.Site = &ir.SiteConfig{Output: output}
		if _, err := sitegen.Of(schema, naming.Default(), nil, nil, nil); err == nil || !strings.Contains(err.Error(), "site.output") {
			t.Errorf("sitegen.Of with output %q: got %v, want a site.output error", output, err)
		}
	}

	schema.Site = &ir.SiteConfig{Output: `./build\web-v2/`}
	site, err := sitegen.Of(schema, naming.Default(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), schema.Name)
	if _, err := site.Write(dir); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dir, "package.json")); !strings.Contains(got, "rm -rf build/web-v2 && bun build ./index.html --outdir=build/web-v2 ") {
		t.Errorf("unexpected build script in %s", got)
	}
	if got := readFile(t, filepath.Join(dir, ".gitignore")); got != "build/web-v2/\n" {
		t.Errorf("unexpected .gitignore %q", got)
	}
	if got := readFile(t, filepath.Join(dir, "tsconfig.json")); !strings.Contains(got, `"exclude": ["node_modules", "build/web-v2"]`) {
		t.Errorf("unexpected tsconfig.json %s", got)
	}
}

// liveReads names shop-api's live reads alone: getOrder, which takes the
// order's id, and listProducts, which takes no argument.
func liveReads(service string) []sdkgen.LiveReadSignature {
	if service == "shop-api" {
		return []sdkgen.LiveReadSignature{
			{Operation: "order.getOrder", Tool: "order.getOrder"},
			{Operation: "product.listProducts", Tool: "product.listProducts", NoArguments: true},
		}
	}
	return nil
}

// TestTheScaffoldReadsAnAPIThroughItsLiveClient (#698): the scaffold's
// src/main.ts opens the live client beside the SDK of each API with a
// @subscribable operation, naming its reads, reads the first that takes no
// argument and shows its state, and lists the rest by their address alone;
// a scaffold told of no live reads opens none.
func TestTheScaffoldReadsAnAPIThroughItsLiveClient(t *testing.T) {
	site, err := sitegen.Of(shopWeb(), naming.Default(), nil, liveReads, nil)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "shop-web")
	if scaffolded, err := site.Write(dir); err != nil || !scaffolded {
		t.Fatalf("Write = %v, %v", scaffolded, err)
	}
	main := readFile(t, filepath.Join(dir, "src", "main.ts"))
	for _, want := range []string{
		"import { ShopApiLive } from '@schemas/shop-api-sdk/live';",
		"      // shop-api: order.getOrder, product.listProducts\n      shopApi: new ShopApiLive(apis.shopApi.client()),",
		"${name in live ? ', read live' : ''}",
		"read through the live client\n// beside its SDK (#698)",
		"    const query = live.shopApi.product.listProducts();\n",
		"    query.subscribe(show);\n",
	} {
		if !strings.Contains(main, want) {
			t.Errorf("main.ts lacks %q:\n%s", want, main)
		}
	}
	if strings.Contains(main, "ShopReportsLive") {
		t.Errorf("main.ts opens a live client of shop-reports, which has none:\n%s", main)
	}
	if got := sitegen.LiveClassName("shop-api"); got != "ShopApiLive" {
		t.Errorf("LiveClassName = %s", got)
	}

	plain, err := sitegen.Of(shopWeb(), naming.Default(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	plainDir := filepath.Join(t.TempDir(), "shop-web")
	if _, err := plain.Write(plainDir); err != nil {
		t.Fatal(err)
	}
	if main := readFile(t, filepath.Join(plainDir, "src", "main.ts")); strings.Contains(main, "Live") {
		t.Errorf("a scaffold with no live reads opens a live client:\n%s", main)
	}

	// An API whose every read takes an argument is opened, its first read
	// named for the site to call.
	withArgs, err := sitegen.Of(shopWeb(), naming.Default(), nil, func(service string) []sdkgen.LiveReadSignature {
		if service == "shop-api" {
			return []sdkgen.LiveReadSignature{{Operation: "order.getOrder", Tool: "order.getOrder"}}
		}
		return nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	withArgsDir := filepath.Join(t.TempDir(), "shop-web")
	if _, err := withArgs.Write(withArgsDir); err != nil {
		t.Fatal(err)
	}
	main = readFile(t, filepath.Join(withArgsDir, "src", "main.ts"))
	if !strings.Contains(main, "//   const query = live.shopApi.order.getOrder(...);") || strings.Contains(main, "query.subscribe(show)") {
		t.Errorf("a scaffold whose reads all take an argument should name the first and read none:\n%s", main)
	}

	// A build of a site already scaffolded writes its config alone, and
	// reads no API's schema for it.
	asked := false
	again, err := sitegen.Of(shopWeb(), naming.Default(), nil, func(string) []sdkgen.LiveReadSignature { asked = true; return nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if scaffolded, err := again.Write(dir); err != nil || scaffolded || asked {
		t.Errorf("a second Write scaffolded %v, asked for live reads %v: %v", scaffolded, asked, err)
	}
}

// TestTheLiveScaffoldTypeChecks type-checks the scaffold that reads
// shop-api live with the scaffold's own tsconfig, against SDK packages of
// the shapes the build writes: shop-api's with a live client, whose
// constructor takes the SDK's client, and shop-reports' without one.
func TestTheLiveScaffoldTypeChecks(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping tsc in -short mode")
	}
	tsc := filepath.Join(testpaths.Local(t).HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc")
	if _, err := os.Stat(tsc); err != nil {
		testpaths.RequireOrSkipTS(t, "tsc is not installed under runtime/http/typescript (bun install there)")
	}
	for _, ui := range []bool{false, true} {
		t.Run(map[bool]string{false: "sdk", true: "ui"}[ui], func(t *testing.T) {
			liveScaffoldTypeChecks(t, tsc, ui)
		})
	}
}

// liveScaffoldTypeChecks type-checks the scaffold that reads shop-api
// live, and shows its first read through shop-api's form and record
// models when ui is set.
func liveScaffoldTypeChecks(t *testing.T, tsc string, ui bool) {
	t.Helper()
	uis := func(service string) bool { return ui && service == "shop-api" }
	site, err := sitegen.Of(shopWeb(), naming.Default(), nil, liveReads, uis)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "shop-web")
	if _, err := site.Write(dir); err != nil {
		t.Fatal(err)
	}
	if ui {
		writePackage(t, filepath.Join(dir, "node_modules", "@schemas", "shop-api-ui"), map[string]string{
			"package.json": `{"name": "@schemas/shop-api-ui", "type": "module", "exports": {".": {"types": "./index.ts", "import": "./index.ts"}}}`,
			"index.ts": `export type Shape = { readonly kind: 'text' } | { readonly kind: 'money'; readonly currency: string };
export interface RecordField { readonly name: string; readonly label: string; readonly optional: boolean; readonly shape: Shape }
export interface RecordModel { readonly type: string; readonly noun: string; readonly title?: string; readonly summary: readonly string[]; readonly fields: readonly RecordField[] }
export interface OperationModel { readonly operation: string; readonly record?: () => RecordModel }
export function recordField(record: RecordModel, name: string): RecordField | undefined {
  return record.fields.find(field => field.name === name);
}
export function showValue(shape: Shape, value: unknown, record?: { readonly [name: string]: unknown }): string {
  return shape.kind + String(value) + String(record);
}
const ProductRecord: RecordModel = { type: 'Product', noun: 'Product', title: 'name', summary: ['name'], fields: [{ name: 'name', label: 'Name', optional: false, shape: { kind: 'text' } }] };
export const operations = {
  'order.getOrder': { operation: 'order.getOrder' } as OperationModel,
  'product.listProducts': { operation: 'product.listProducts', record: () => ProductRecord } as OperationModel,
} as const;
`,
		})
	}
	sdk := func(name, class string, live bool) {
		pkg := filepath.Join(dir, "node_modules", "@schemas", name+"-sdk")
		exports := `".": {"types": "./index.ts", "import": "./index.ts"}`
		if live {
			exports += `, "./live": {"types": "./live.ts", "import": "./live.ts"}`
		}
		files := map[string]string{
			"package.json": `{"name": "@schemas/` + name + `-sdk", "type": "module", "exports": {` + exports + `}}`,
			"index.ts": `export interface SDKConfig { readonly baseUrl: string; readonly auth?: { readonly token: string } }
export class ` + class + `SDK { constructor(public readonly config: SDKConfig) {} }
`,
		}
		if live {
			files["live.ts"] = `import type { ` + class + `SDK } from './index';
export class Store {}
export type QueryState<T> =
  | { readonly status: 'loading' }
  | { readonly status: 'success'; readonly data: T; readonly stale?: boolean }
  | { readonly status: 'error'; readonly error: Error };
export interface Query<T> {
  readonly key: string;
  subscribe(listener: () => void): () => void;
  getSnapshot(): QueryState<T>;
  retry(): void;
}
export interface Product { readonly id: string; readonly name: string }
export class ProductLive {
  listProducts(params?: { filter?: { inStock?: boolean } }): Query<Product[]> {
    throw new Error(String(params));
  }
}
export class ` + class + `Live {
  public readonly store: Store;
  public readonly product = new ProductLive();
  constructor(public readonly sdk: ` + class + `SDK, options: object | Store = {}) {
    this.store = options instanceof Store ? options : new Store();
  }
}
`
		}
		for file, content := range files {
			if err := os.MkdirAll(pkg, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(pkg, file), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	sdk("shop-api", "ShopApi", true)
	sdk("shop-reports", "ShopReports", false)
	cmd := exec.Command(tsc, "--noEmit", "-p", "tsconfig.json")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("tsc: %v\n%s\n%s", err, out, readFile(t, filepath.Join(dir, "src", "main.ts")))
	}
}

// writePackage writes files into the package at dir.
func writePackage(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for file, content := range files {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// TestTheScaffoldShowsTheFirstReadThroughItsRecord (#699): when the API of
// the scaffold's first read has form and record models, the scaffold
// depends on them and shows each row of the read through the record model
// of the read's operation, its summary fields by label.
func TestTheScaffoldShowsTheFirstReadThroughItsRecord(t *testing.T) {
	site, err := sitegen.Of(shopWeb(), naming.Default(), nil, liveReads, func(service string) bool { return service == "shop-api" })
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "shop-web")
	if _, err := site.Write(dir); err != nil {
		t.Fatal(err)
	}
	main := readFile(t, filepath.Join(dir, "src", "main.ts"))
	for _, want := range []string{
		"import { operations, recordField, showValue, type RecordModel } from '@schemas/shop-api-ui';",
		"const record = models['product.listProducts']?.record?.();",
		"const query = live.shopApi.product.listProducts();",
	} {
		if !strings.Contains(main, want) {
			t.Errorf("main.ts lacks %q:\n%s", want, main)
		}
	}
	if manifest := readFile(t, filepath.Join(dir, "package.json")); !strings.Contains(manifest, `"@schemas/shop-api-ui": "workspace:*"`) {
		t.Errorf("package.json does not depend on shop-api's models:\n%s", manifest)
	}
	if deps := site.Dependencies(); len(deps) != 2 {
		t.Errorf("Dependencies = %v, want the SDKs alone, which the config imports", deps)
	}
}

// TestTheScaffoldInstallsFromItsOwnDirectory (#1050): the scaffold's
// package.json names Bun as its package manager and the generated packages
// as its workspaces, with the checkouts it overrides when there are any,
// and its bunfig.toml saves no lockfile. A site told of no packages has
// none of them. A build of a site already scaffolded changes neither file.
func TestTheScaffoldInstallsFromItsOwnDirectory(t *testing.T) {
	type manifest struct {
		PackageManager string            `json:"packageManager"`
		Workspaces     []string          `json:"workspaces"`
		Overrides      map[string]string `json:"overrides"`
		Dependencies   map[string]string `json:"dependencies"`
	}
	scaffold := func(ws sitegen.Workspace) (string, *sitegen.Site, manifest) {
		t.Helper()
		site, err := sitegen.Of(shopWeb(), naming.Default(), nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		site.Workspace = ws
		dir := filepath.Join(t.TempDir(), "shop-web")
		if _, err := site.Write(dir); err != nil {
			t.Fatal(err)
		}
		var got manifest
		if err := json.Unmarshal([]byte(readFile(t, filepath.Join(dir, "package.json"))), &got); err != nil {
			t.Fatalf("package.json: %v", err)
		}
		if len(got.Dependencies) != 2 {
			t.Errorf("dependencies = %v, want the two SDKs", got.Dependencies)
		}
		return dir, site, got
	}

	ws := sitegen.Workspace{
		SiteWorkspace: tsgen.SiteWorkspace{Root: "../../schemas/dist", Packages: []string{"../../schemas/dist/types/typescript/*", "../../schemas/dist/sdk/typescript/*"}},
		BunVersion:    "1.2.3",
	}
	dir, site, got := scaffold(ws)
	if got.PackageManager != "bun@1.2.3" || strings.Join(got.Workspaces, " ") != strings.Join(ws.Packages, " ") || got.Overrides != nil {
		t.Errorf("package.json = %+v", got)
	}
	bunConfig := readFile(t, filepath.Join(dir, sitegen.BunConfigFile))
	if !strings.HasSuffix(bunConfig, "#   cd ../../schemas/dist && bun install\n[install.lockfile]\nsave = false\n") {
		t.Errorf("%s:\n%s", sitegen.BunConfigFile, bunConfig)
	}

	// The package is the project's once it is written.
	site.Workspace.Packages = []string{"elsewhere/*"}
	before := readFile(t, filepath.Join(dir, "package.json"))
	if scaffolded, err := site.Write(dir); err != nil || scaffolded || readFile(t, filepath.Join(dir, "package.json")) != before {
		t.Errorf("a second Write scaffolded %v (%v) and wrote package.json:\n%s", scaffolded, err, readFile(t, filepath.Join(dir, "package.json")))
	}

	ws.Overrides = []tsutil.Dependency{{Name: "@superschematic/rules", Spec: "file:../../../rules"}, {Name: "superscalar", Spec: "file:../../../superscalar"}}
	if _, _, got := scaffold(ws); len(got.Overrides) != 2 || got.Overrides["@superschematic/rules"] != "file:../../../rules" || got.Overrides["superscalar"] != "file:../../../superscalar" {
		t.Errorf("overrides = %v", got.Overrides)
	}

	dir, _, got = scaffold(sitegen.Workspace{})
	if got.PackageManager != "" || got.Workspaces != nil || got.Overrides != nil {
		t.Errorf("a scaffold told of no packages: %+v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, sitegen.BunConfigFile)); err == nil {
		t.Errorf("a scaffold told of no packages has a %s", sitegen.BunConfigFile)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
