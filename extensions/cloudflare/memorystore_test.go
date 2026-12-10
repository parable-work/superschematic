package cloudflare_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack"
	"github.com/parable-work/superschematic/stack/stacktest"

	"github.com/parable-work/superschematic/extensions/cloudflare"
)

// The cloudflare target places memory stores on `cloudflare.memorystore`,
// backed by SQLite Durable Objects (D75, #652). An environment can also turn
// a store off with `enabled: false`, in which case its Workers open it
// disabled and no Durable Object Worker is deployed.

var shopCache = ir.ServiceRef{Name: "shop-cache", Kind: ir.SchemaKindMemoryStore}

// cacheServices are AcmeShop's services with shop-storefront listing the
// MemoryStore service shop-cache.
func cacheServices() []stack.Service {
	services := append(stacktest.AcmeShop(), stack.Service{Name: shopCache.Name, Kind: shopCache.Kind})
	for i := range services {
		if services[i].Name == stacktest.ShopStorefront.Name {
			services[i].MemoryStores = []ir.ServiceRef{shopCache}
		}
	}
	return services
}

// cacheOff returns the storefront's stack with shop-cache turned off in
// Staging.
func cacheOff() *ir.Stack {
	s := storefrontStack()
	off := false
	staging := s.Environment("Staging")
	staging.Settings = append(staging.Settings, &ir.DeployableSettings{Of: stacktest.Of(shopCache), Enabled: &off})
	return s
}

// TestAMemoryStoreDeploysAsDurableObject: the cloudflare target registers
// `cloudflare.memorystore` and lowers shop-cache to a private SQLite Durable
// Object Worker in PhaseInfrastructure, connected to shop-storefront via a
// cross-script `durable_object_namespace` binding and derived variables.
func TestAMemoryStoreDeploysAsDurableObject(t *testing.T) {
	f := newFixture(t)
	if _, ok := f.reg.Platform(cloudflare.MemoryStorePlatform); !ok {
		t.Fatalf("cloudflare does not register %s", cloudflare.MemoryStorePlatform)
	}
	target, _ := f.reg.Target(cloudflare.Target)
	if got := target.Platforms[ir.DeployableMemoryStore]; got != cloudflare.MemoryStorePlatform {
		t.Fatalf("cloudflare places memory stores on %q, want %q", got, cloudflare.MemoryStorePlatform)
	}

	env, errs := resolveOver(t, f.reg, storefrontStack(), cacheServices(), "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	store := env.Deployable("shop-cache")
	if store == nil || store.Kind != ir.DeployableMemoryStore || store.Platform != cloudflare.MemoryStorePlatform {
		t.Fatalf("shop-cache deployable = %+v", store)
	}

	// All three nodes of the Durable Object Worker live in PhaseInfrastructure
	// so cross-script DO bindings from consumers resolve on first deploy.
	for _, id := range []string{"shop-cache.worker", "shop-cache.version", "shop-cache.deployment"} {
		res := env.Resources.Resource(id)
		if res == nil {
			t.Fatalf("missing resource %s", id)
		}
		if res.Phase != ir.PhaseInfrastructure {
			t.Errorf("%s phase = %q, want %q", id, res.Phase, ir.PhaseInfrastructure)
		}
	}
	worker := env.Resources.Resource("shop-cache.worker")
	if sub, ok := worker.Properties["subdomain"].(map[string]any); !ok || sub["enabled"] != false || sub["previewsEnabled"] != false {
		t.Errorf("shop-cache.worker subdomain = %#v, want disabled", worker.Properties["subdomain"])
	}
	storeVersion := env.Resources.Resource("shop-cache.version")
	if storeVersion.Properties["mainModule"] != cloudflare.MemoryStoreModule {
		t.Errorf("shop-cache.version mainModule = %v, want %s", storeVersion.Properties["mainModule"], cloudflare.MemoryStoreModule)
	}
	if storeVersion.Properties["migrations"] != nil {
		t.Errorf("shop-cache.version migrations = %#v, want nil (use declarative exports so re-deploys do not replay migration tags)", storeVersion.Properties["migrations"])
	}
	if exp := jsonOf(t, storeVersion.Properties["exports"]); !strings.Contains(exp, `"MemoryStoreObject":{"storage":"sqlite","type":"durable-object"}`) {
		t.Errorf("shop-cache.version exports = %s, want MemoryStoreObject sqlite durable-object export", exp)
	}
	if storeVersion.Properties["bindings"] != nil {
		t.Errorf("shop-cache.version bindings = %#v, want nil (Cloudflare refuses DO self-binding alongside migration, code 100123)", storeVersion.Properties["bindings"])
	}

	// Consumer Worker waits for store worker on destroy and store deployment on create.
	sfWorker := env.Resources.Resource("shop-storefront.worker")
	if sfWorker == nil || !slices.Contains(sfWorker.DependsOn, "shop-cache.worker") {
		t.Errorf("shop-storefront.worker dependsOn = %v, want shop-cache.worker", sfWorker.DependsOn)
	}
	sfVersion := env.Resources.Resource("shop-storefront.version")
	if sfVersion == nil || !slices.Contains(sfVersion.DependsOn, "shop-cache.deployment") {
		t.Errorf("shop-storefront.version dependsOn = %v, want shop-cache.deployment", sfVersion.DependsOn)
	}
	if got := jsonOf(t, sfVersion.Properties["bindings"]); !strings.Contains(got, `"type":"durable_object_namespace"`) ||
		!strings.Contains(got, `"name":"SHOP_CACHE_MEMORY_STORE"`) ||
		!strings.Contains(got, `"className":"MemoryStoreObject"`) ||
		!strings.Contains(got, `"SHOP_CACHE_MEMORY_STORE_DURABLE_OBJECT_BINDING"`) ||
		!strings.Contains(got, `"SHOP_CACHE_MEMORY_STORE_STORE"`) {
		t.Errorf("shop-storefront.version bindings missing Durable Object memory store entries: %s", got)
	}

	// Full deploy renders valid Pulumi resources including the DO Worker and binding.
	f.shell[cloudflare.PassphraseEnv] = "the-passphrase"
	ctx := context.Background()
	if _, err := f.cloud.EnsureBucket(ctx, accountID, cloudflare.StateBucket); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	pkg := filepath.Join(root, "dist", "server", "storefront-stack", "shop-storefront")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "bundle.ts"), []byte("// written by the server generator\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	log := &bytes.Buffer{}
	build := &bundleBuild{version: "v1"}
	if _, err := stack.Deploy(ctx, stack.DeployOptions{
		Options: stack.Options{Registry: f.reg, Run: registry.Run{Environment: env}, Dir: t.TempDir(), Log: log},
		Sources: &stack.Sources{OutputRoot: filepath.Join(root, "dist"), RepositoryRoot: root, ImplementationRoot: root, Run: build.run},
	}); err != nil {
		t.Fatalf("deploy: %v\n%s", err, log)
	}
	rendered := f.prov.Rendered()
	for _, id := range []string{"shop-cache.worker", "shop-cache.version", "shop-cache.deployment", "shop-storefront.version"} {
		if rendered.Resources.Resource(id) == nil {
			t.Errorf("deploy omitted resource %s", id)
		}
	}
}

// TestAMemoryStoreTurnedOffDeploys: with `enabled: false` the storefront's
// Staging resolves with the store in Disabled, no node, no edge and no
// binding for it, and deploys: its Worker's version holds no variable of
// the store, so the Worker opens it disabled.
func TestAMemoryStoreTurnedOffDeploys(t *testing.T) {
	f := newFixture(t)
	env, errs := resolveOver(t, f.reg, cacheOff(), cacheServices(), "Staging")
	if errs != nil {
		t.Fatal(errs)
	}
	want := []*ir.DisabledDeployable{{Name: "shop-cache", Kind: ir.DeployableMemoryStore, Services: []ir.ServiceRef{shopCache}, From: "Staging"}}
	if got, w := jsonOf(t, env.Disabled), jsonOf(t, want); got != w {
		t.Errorf("disabled = %s, want %s", got, w)
	}
	if env.Deployable("shop-cache") != nil || len(env.Deployable("shop-storefront").MemoryStores) != 0 {
		t.Error("a store turned off is placed, or the storefront reaches it")
	}
	for _, e := range env.Edges {
		if e.Kind == ir.EdgeMemoryStore {
			t.Errorf("edge %s reaches a store turned off", e.ID)
		}
	}
	for _, b := range env.Deployable("shop-storefront").Bindings {
		if strings.HasPrefix(b.Field, "SHOP_CACHE") {
			t.Errorf("the storefront binds %s", b.Field)
		}
	}

	f.shell[cloudflare.PassphraseEnv] = "the-passphrase"
	ctx := context.Background()
	if _, err := f.cloud.EnsureBucket(ctx, accountID, cloudflare.StateBucket); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	pkg := filepath.Join(root, "dist", "server", "storefront-stack", "shop-storefront")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "bundle.ts"), []byte("// written by the server generator\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	log := &bytes.Buffer{}
	build := &bundleBuild{version: "v1"}
	if _, err := stack.Deploy(ctx, stack.DeployOptions{
		Options: stack.Options{Registry: f.reg, Run: registry.Run{Environment: env}, Dir: t.TempDir(), Log: log},
		Sources: &stack.Sources{OutputRoot: filepath.Join(root, "dist"), RepositoryRoot: root, ImplementationRoot: root, Run: build.run},
	}); err != nil {
		t.Fatalf("deploy: %v\n%s", err, log)
	}
	rendered := f.prov.Rendered()
	for _, res := range rendered.Resources.Resources {
		if strings.Contains(res.ID, "shop-cache") {
			t.Errorf("the deploy rendered %s", res.ID)
		}
	}
	version := rendered.Resources.Resource("shop-storefront.version")
	if version == nil {
		t.Fatal("the deploy rendered no version of the storefront")
	}
	if got := jsonOf(t, version.Properties); strings.Contains(got, "SHOP_CACHE") {
		t.Errorf("the storefront's version holds a variable of the store: %s", got)
	}
}
