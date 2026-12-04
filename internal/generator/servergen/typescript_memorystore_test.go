package servergen_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	ir "github.com/parable-work/superschematic/ir"
)

// TestTypeScriptMemoryStoreWiring: ts-shop lists the memory store ts-cache
// and counts its rate limits there, and ts-pricing lists it too (D75).
// ts-merged-stack's one server serves both, so its main.ts opens the store
// once, from the first listing API's config field, hands it to both Deps,
// gives ts-shop's router the shared rate limit, closes it on shutdown and
// keeps /readyz from asking for it; its package depends on the Redis
// client. The Workers entry of ts-workers-stack's ts-pricing holds the store
// disabled and imports no Redis entry.
func TestTypeScriptMemoryStoreWiring(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadTypeScriptFixture(t)
	f.build(t, repoRoot, tsFakePaths(repoRoot), append(slices.Clone(tsAPIs), tsMergedStack, tsWorkersStack)...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	read := func(dir, file string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	merged := servergen.ServerDir(out, tsMergedStack, tsMergedServer)
	main := read(merged, servergen.TypeScriptMainFile)
	if n := strings.Count(main, "= await openMemoryStore('ts-cache', 'TS_CACHE_MEMORY_STORE', "); n != 1 {
		t.Errorf("main.ts opens ts-cache %d times, want once:\n%s", n, main)
	}
	for _, want := range []string{
		"import { openRedisMemoryStore } from '@superschematic/http-runtime/redis';",
		"tsCache: tsCacheStore,",
		"rateLimit: { store: memoryStoreRateLimitStore(tsCacheStore, 'ts-shop') }",
		".finally(() => Promise.allSettled(memoryStores.map(store => store.close())))",
		"return disabledMemoryStore(service);",
	} {
		if !strings.Contains(main, want) {
			t.Errorf("main.ts holds no %q", want)
		}
	}
	if n := strings.Count(main, "tsCache: tsCacheStore,"); n != 2 {
		t.Errorf("main.ts hands ts-cache to %d Deps, want 2", n)
	}
	if strings.Count(main, "memoryStoreRateLimitStore(") != 1 {
		t.Errorf("only ts-shop names a rateLimitStore, yet main.ts gives another router the shared limit")
	}
	if i := strings.Index(main, "const dependencies"); i >= 0 {
		end := strings.Index(main[i:], "];")
		if strings.Contains(main[i:i+end], "ts-cache") {
			t.Errorf("/readyz asks for the memory store: %s", main[i:i+end])
		}
	}
	if pkg := read(merged, servergen.TypeScriptPackageFile); !strings.Contains(pkg, `"@redis/client": "5.12.1"`) {
		t.Errorf("the server's package.json does not depend on the Redis client:\n%s", pkg)
	}

	workers := servergen.ServerDir(out, tsWorkersStack, "ts-pricing")
	fetch := read(workers, servergen.TypeScriptFetchFile)
	for _, want := range []string{
		"const tsCacheStore = openWorkersMemoryStore('ts-cache', 'TS_CACHE_MEMORY_STORE', tsPricingConfig.TS_CACHE_MEMORY_STORE);",
		"openDurableObjectMemoryStore(binding(env, connection.durableObject.binding, 'durableObject'), connection, { logger })",
		"return disabledMemoryStore(service);",
	} {
		if !strings.Contains(fetch, want) {
			t.Errorf("fetch.ts missing %q:\n%s", want, fetch)
		}
	}
	if strings.Contains(fetch, "/redis") || strings.Contains(fetch, "openRedisMemoryStore") {
		t.Errorf("fetch.ts imports the Redis entry:\n%s", fetch)
	}
}

// TestTypeScriptWiresSharedMCPConfirmationStore verifies that a TypeScript
// server wires memoryStoreConfirmationStore into RouterOptions.mcp in main.ts
// when the API has confirming MCP tools and a memory store (#668), and
// conditionally wires it in Workers fetch.ts only when the Durable Object
// memory store is available (falling back to in-process when disabled, #652).
func TestTypeScriptWiresSharedMCPConfirmationStore(t *testing.T) {
	in := servergen.TypeScriptInput{
		Stack:   "shop-stack",
		Server:  "shop-api",
		Dir:     t.TempDir(),
		Workers: true,
		APIs: []servergen.TypeScriptAPIInput{{
			Output: &tsrestgen.APIOutput{
				SchemaName:   "shop-api",
				PackageName:  "@schemas/shop-api-api",
				HasEnvConfig: true,
				MCP: &tsrestgen.MCPInfo{
					Confirming: []string{"cancel_order"},
				},
				Deps: tsrestgen.DepsInfo{
					MemoryStores:       []tsrestgen.DepsMemoryStore{{Service: "shop-cache", Field: "shopCache"}},
					RateLimitStore:     "shop-cache",
					MCPConfirmationKey: "MCP_CONFIRMATION_KEY",
				},
			},
			Routes: &apigen.APIOutput{SchemaName: "shop-api"},
			Config: &envgen.ConfigOutput{
				SchemaName: "shop-api",
				Fields:     []envgen.ConfigField{{Key: "MCP_CONFIRMATION_KEY", Secret: true}},
				Derived: []envgen.DerivedField{
					{Key: "SHOP_CACHE_MEMORY_STORE", Kind: ir.EdgeMemoryStore, Service: "shop-cache"},
				},
			},
			Implementation: servergen.TypeScriptImplementation{Package: "@schemas/shop-api-implementation"},
		}},
	}
	s, err := servergen.PlanTypeScript(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := servergen.WriteTypeScript(s, in.Dir); err != nil {
		t.Fatal(err)
	}
	mainBytes, err := os.ReadFile(filepath.Join(in.Dir, servergen.TypeScriptMainFile))
	if err != nil {
		t.Fatal(err)
	}
	main := string(mainBytes)
	for _, want := range []string{
		"memoryStoreConfirmationStore",
		"mcp: { confirmationKey: shopApiConfig.MCP_CONFIRMATION_KEY, confirmationStore: memoryStoreConfirmationStore(shopCacheStore, 'shop-api') }",
	} {
		if !strings.Contains(main, want) {
			t.Errorf("main.ts missing %q:\n%s", want, main)
		}
	}
	fetchBytes, err := os.ReadFile(filepath.Join(in.Dir, servergen.TypeScriptFetchFile))
	if err != nil {
		t.Fatal(err)
	}
	fetch := string(fetchBytes)
	for _, want := range []string{
		"memoryStoreConfirmationStore",
		"openDurableObjectMemoryStore",
		"mcp: { confirmationKey: shopApiConfig.MCP_CONFIRMATION_KEY, ...(shopCacheStore.available() ? { confirmationStore: memoryStoreConfirmationStore(shopCacheStore, 'shop-api') } : {}) }",
	} {
		if !strings.Contains(fetch, want) {
			t.Errorf("fetch.ts missing %q:\n%s", want, fetch)
		}
	}
}
