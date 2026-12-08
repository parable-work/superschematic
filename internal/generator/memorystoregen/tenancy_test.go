package memorystoregen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/memorystoregen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/registry"
)

func tenantInput(t *testing.T, paths naming.LocalPaths) (memorystoregen.Input, string, fixture) {
	t.Helper()
	f := load(t)
	out := t.TempDir()
	cfg := *f.configs[store]
	ctx := registry.GenerateContext{
		Schema: f.schemas[store],
		Config: &cfg,
		Options: registry.Options{
			OutputRoot:     out,
			Paths:          paths,
			Naming:         naming.Default(),
			LoadDependency: f.dependency,
			DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
				c, ok := f.configs[name]
				return c, ok
			},
		},
		LoadDependency: f.dependency,
	}
	in, err := memorystoregen.NewInput(ctx)
	if err != nil {
		t.Fatalf("NewInput: %v", err)
	}
	in.TenantScoped = true
	return in, out, f
}

func TestTenantScopedGenerationAllTargets(t *testing.T) {
	in, out, _ := tenantInput(t, naming.LocalPaths{})

	goDir := filepath.Join(out, "types", "go", store)
	if err := os.MkdirAll(goDir, 0o755); err != nil {
		t.Fatal(err)
	}
	goIn := in
	goIn.Dir = goDir
	if err := memorystoregen.GenerateGo(goIn); err != nil {
		t.Fatalf("GenerateGo: %v", err)
	}
	goSrc, err := os.ReadFile(filepath.Join(goDir, memorystoregen.GoDefinitionsFile))
	if err != nil {
		t.Fatal(err)
	}
	goText := string(goSrc)
	for _, want := range []string{
		`runtime/http/go/tenancy`,
		`func ForTenant(store memorystore.Store, tc tenancy.Context) (memorystore.Store, error)`,
		`func ForContext(ctx context.Context, store memorystore.Store) (memorystore.Store, error)`,
		`ForTenant(tc tenancy.Context`,
		`ForTTLTenant(tc tenancy.Context`,
		`memorystore.ChannelForTenant`,
		`memorystore.KeyForTenant`,
		`memorystore.MemberSetForTenant`,
	} {
		if !strings.Contains(goText, want) {
			t.Errorf("Go definitions missing %q\n%s", want, goText)
		}
	}

	tsDir := filepath.Join(out, "types", "typescript", store)
	if err := os.MkdirAll(tsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tsIn := in
	tsIn.Dir = tsDir
	if err := memorystoregen.GenerateTypeScript(tsIn); err != nil {
		t.Fatalf("GenerateTypeScript: %v", err)
	}
	tsSrc, err := os.ReadFile(filepath.Join(tsDir, memorystoregen.TypeScriptIndexFile))
	if err != nil {
		t.Fatal(err)
	}
	tsText := string(tsSrc)
	for _, want := range []string{
		`tenantMemoryStore`,
		`type MemoryStore`,
		`type TenantContext`,
		`export function forTenant(store: MemoryStore, tenant: TenantContext): MemoryStore`,
	} {
		if !strings.Contains(tsText, want) {
			t.Errorf("TypeScript definitions missing %q\n%s", want, tsText)
		}
	}

	rustDir := filepath.Join(out, "types", "rust", store)
	if err := os.MkdirAll(rustDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rustIn := in
	rustIn.Dir = rustDir
	if err := memorystoregen.GenerateRust(rustIn); err != nil {
		t.Fatalf("GenerateRust: %v", err)
	}
	rustSrc, err := os.ReadFile(filepath.Join(rustDir, "src", "lib.rs"))
	if err != nil {
		t.Fatal(err)
	}
	rustText := string(rustSrc)
	for _, want := range []string{
		`tenancy::TenantContext`,
		`MemoryStore`,
		`TenantMemoryStore`,
		`pub fn for_tenant<S: MemoryStore>(`,
		`memorystore::for_tenant(store, tenant)`,
	} {
		if !strings.Contains(rustText, want) {
			t.Errorf("Rust definitions missing %q\n%s", want, rustText)
		}
	}
}

func TestTenantScopedGoCompileAndIsolate(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	paths := testpaths.Local(t)
	in, out, f := tenantInput(t, paths)

	// Generate shop-cache-common Go types into out/types/go/shop-cache-common.
	commonCfg := *f.configs["shop-cache-common"]
	if _, err := generator.Run(f.schemas["shop-cache-common"], &commonCfg, generator.Options{
		OutputRoot:     out,
		Paths:          paths,
		Naming:         naming.Default(),
		LoadDependency: f.dependency,
		DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
			c, ok := f.configs[name]
			return c, ok
		},
	}); err != nil {
		t.Fatalf("build shop-cache-common: %v", err)
	}

	goDir := generator.TypesDir(out, "go", store)
	if err := os.MkdirAll(goDir, 0o755); err != nil {
		t.Fatal(err)
	}
	in.Dir = goDir
	if err := memorystoregen.GenerateGo(in); err != nil {
		t.Fatalf("GenerateGo: %v", err)
	}

	testSrc := `package shopcache_test

import (
	"context"
	"testing"
	"time"

	shopcache "example.com/schemas/types/go/shop-cache"
	common "example.com/schemas/types/go/shop-cache-common"
	scalars "github.com/parable-work/superscalar/go"
	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
)

func TestTenantIsolation(t *testing.T) {
	base := memorystore.NewInProcess(shopcache.Store)
	defer base.Close()

	id, err := scalars.ParseUUID("3f2a9c1e-7b4d-4e8a-9c2f-1d5e6a7b8c9d")
	if err != nil {
		t.Fatal(err)
	}

	tenantA := tenancy.NewForTest("tenant-a", "a.example.test")
	tenantB := tenancy.NewForTest("tenant-b", "b.example.test")

	storeA, err := shopcache.ForTenant(base, tenantA)
	if err != nil {
		t.Fatalf("ForTenant A: %v", err)
	}
	storeB, err := shopcache.ForContext(tenancy.WithContext(context.Background(), tenantB), base)
	if err != nil {
		t.Fatalf("ForContext B: %v", err)
	}
	if _, err := shopcache.ForContext(context.Background(), base); err == nil {
		t.Fatal("expected error when no tenant in context")
	}

	receipt, err := shopcache.ReceiptSent.For(id)
	if err != nil {
		t.Fatalf("ReceiptSent.For: %v", err)
	}
	claimedA, err := receipt.Claim(context.Background(), storeA)
	if err != nil || !claimedA {
		t.Fatalf("claim A = %v, %v; want true, nil", claimedA, err)
	}
	claimedB, err := receipt.Claim(context.Background(), storeB)
	if err != nil || !claimedB {
		t.Fatalf("claim B = %v, %v; want true, nil (isolated from A)", claimedB, err)
	}

	keyA, err := shopcache.ProductViews.ForTTLTenant(tenantA, time.Hour, id, 20261025, common.Region_North, true, "lbl")
	if err != nil {
		t.Fatalf("ForTTLTenant A: %v", err)
	}
	keyB, err := shopcache.ProductViews.ForTTLTenant(tenantB, time.Hour, id, 20261025, common.Region_North, true, "lbl")
	if err != nil {
		t.Fatalf("ForTTLTenant B: %v", err)
	}
	if keyA.Name() == keyB.Name() {
		t.Fatalf("tenant keys collided: %q", keyA.Name())
	}

	chA, err := shopcache.StockChanged.ForTenant(tenantA, id)
	if err != nil {
		t.Fatalf("StockChanged.ForTenant A: %v", err)
	}
	chB, err := shopcache.StockChanged.ForTenant(tenantB, id)
	if err != nil {
		t.Fatalf("StockChanged.ForTenant B: %v", err)
	}
	if chA.Name() == chB.Name() {
		t.Fatalf("tenant channels collided: %q", chA.Name())
	}
}
`
	if err := os.WriteFile(filepath.Join(goDir, "tenancy_isolation_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	if cmdOut, err := goCommand(goDir, "mod", "tidy"); err != nil {
		t.Skipf("go mod tidy failed (likely offline): %v\n%s", err, cmdOut)
	}
	for _, args := range [][]string{{"vet", "./..."}, {"test", "-count=1", "-run", "^TestTenantIsolation$", "./..."}} {
		if cmdOut, err := goCommand(goDir, args...); err != nil {
			t.Fatalf("go %s in %s: %v\n%s", strings.Join(args, " "), goDir, err, cmdOut)
		}
	}
}
