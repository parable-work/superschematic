package sitegen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sitegen"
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

// liveReads names shop-api's live reads alone.
func liveReads(service string) []string {
	if service == "shop-api" {
		return []string{"order.getOrder", "product.listProducts"}
	}
	return nil
}

// TestTheScaffoldReadsAnAPIThroughItsLiveClient (#698): the scaffold's
// src/main.ts opens the live client beside the SDK of each API with a
// @subscribable operation, naming its reads, and lists the rest by their
// address alone; a scaffold told of no live reads opens none.
func TestTheScaffoldReadsAnAPIThroughItsLiveClient(t *testing.T) {
	site, err := sitegen.Of(shopWeb(), naming.Default(), nil, liveReads)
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
		"//   const query = live.shopApi.order.getOrder(...);",
		"${name in live ? ', read live' : ''}",
		"read through the live client\n// beside its SDK (#698)",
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

	plain, err := sitegen.Of(shopWeb(), naming.Default(), nil, nil)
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

	// A build of a site already scaffolded writes its config alone, and
	// reads no API's schema for it.
	asked := false
	again, err := sitegen.Of(shopWeb(), naming.Default(), nil, func(string) []string { asked = true; return nil })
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
	site, err := sitegen.Of(shopWeb(), naming.Default(), nil, liveReads)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "shop-web")
	if _, err := site.Write(dir); err != nil {
		t.Fatal(err)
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
export class ` + class + `Live {
  public readonly store: Store;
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

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
