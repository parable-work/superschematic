package generator

import (
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apideps"
	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Each target exposes the same services. Go also adds a rate-limit store
// when needed, and sorts handles. Other targets preserve declaration order.
func TestAPIDependenciesByTarget(t *testing.T) {
	api := ir.NewSchema("cart", ir.SchemaKindAPI)
	api.AuthDB = "cart-db"
	api.Calls = []ir.ServiceRef{{Name: "item-prices", Kind: ir.SchemaKindAPI}}
	api.Buckets = []ir.ServiceRef{{Name: "order-files", Kind: ir.SchemaKindBucket}}
	api.MemoryStores = []ir.ServiceRef{{Name: "stock-cache", Kind: ir.SchemaKindMemoryStore}, {Name: "cart-cache", Kind: ir.SchemaKindMemoryStore}}
	api.RateLimitStore = &ir.ServiceRef{Name: "limits", Kind: ir.SchemaKindMemoryStore}
	reg := CoreRegistry(naming.Default())
	cfg := &schemaconfig.SchemaConfig{Name: api.Name, Kind: api.Kind}
	opts := Options{
		Naming: naming.Default(), Registry: reg, OutputRoot: t.TempDir(),
		LoadDependency: func(name string) (*ir.Schema, error) {
			switch name {
			case "item-prices":
				return ir.NewSchema(name, ir.SchemaKindAPI), nil
			case api.AuthDB:
				return ir.NewSchema(name, ir.SchemaKindDB), nil
			default:
				return ir.NewSchema(name, ir.SchemaKindMemoryStore), nil
			}
		},
		DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
			switch name {
			case "order-files":
				return &schemaconfig.SchemaConfig{Name: name, Kind: ir.SchemaKindBucket, ContentAddressed: true, MaxBytes: 512}, true
			case "stock-cache":
				return &schemaconfig.SchemaConfig{Name: name, Kind: ir.SchemaKindMemoryStore, Outputs: map[string]any{
					"types": map[string]any{
						LangGo:         map[string]any{"enabled": true},
						LangTypeScript: map[string]any{"enabled": true},
						LangRust:       map[string]any{"enabled": true},
					},
				}}, true
			default:
				return nil, false
			}
		},
	}
	r, _ := newRun(api, cfg, &registry.Outputs{}, opts, reg)
	goDeps, roots, err := r.goDeps(&apigen.APIOutput{SchemaName: api.Name, Naming: opts.Naming})
	if err != nil {
		t.Fatal(err)
	}
	if len(roots) != 2 || roots[0].Name != api.AuthDB || roots[1].Name != "item-prices" {
		t.Fatalf("Go roots %v, want database then SDK", roots)
	}
	tsDeps, err := r.typeScriptDeps()
	if err != nil {
		t.Fatal(err)
	}
	rustDeps, err := r.rustDeps(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		language       string
		deps           apideps.Core
		client, bucket string
		stores         []string
	}{
		{LangGo, goDeps.Core(), "ItemPrices", "OrderFiles", []string{"cart-cache", "limits", "stock-cache"}},
		{LangTypeScript, tsDeps.Core(), "itemPrices", "orderFiles", []string{"stock-cache", "cart-cache"}},
		{LangRust, rustDeps.Core(), "item_prices", "order_files", []string{"stock-cache", "cart-cache"}},
	} {
		t.Run(tc.language, func(t *testing.T) {
			d := tc.deps
			if d.Database != api.AuthDB || d.RateLimitStore != "limits" {
				t.Errorf("database %q, rate-limit store %q", d.Database, d.RateLimitStore)
			}
			if len(d.Calls) != 1 || d.Calls[0].Field != tc.client || d.Calls[0].Client == "" || d.Calls[0].Service != "item-prices" {
				t.Errorf("calls %+v, want client %s", d.Calls, tc.client)
			}
			if len(d.Buckets) != 1 || d.Buckets[0] != (apideps.Bucket{Service: "order-files", Field: tc.bucket, ContentAddressed: true, MaxBytes: 512}) {
				t.Errorf("buckets %+v, want content-addressed %s", d.Buckets, tc.bucket)
			}
			var stores []string
			for _, store := range d.MemoryStores {
				stores = append(stores, store.Service)
				// Without a config only Go assumes a store writes definitions.
				want := store.Service == "stock-cache" || tc.language == LangGo
				if (store.Definitions != "") != want || (store.DefinitionsPath != "") != (want && tc.language == LangRust) {
					t.Errorf("store %+v, want definitions %t", store, want)
				}
			}
			if !slices.Equal(stores, tc.stores) {
				t.Errorf("stores %v, want %v", stores, tc.stores)
			}
		})
	}

	// A store also referenced by rateLimitStore only gets one Go handle.
	api.RateLimitStore = &api.MemoryStores[0]
	goDeps, _, err = r.goDeps(&apigen.APIOutput{SchemaName: api.Name, Naming: opts.Naming})
	if err != nil {
		t.Fatal(err)
	}
	if len(goDeps.MemoryStores) != 2 || goDeps.RateLimitStore != "stock-cache" {
		t.Fatalf("Go rate-limit store %q, handles %+v", goDeps.RateLimitStore, goDeps.MemoryStores)
	}
}

// A common builder must not change which error a build reports first.
// Go and TypeScript check worker queues first. Rust validates stores first.
func TestAPIDependencyErrorOrder(t *testing.T) {
	api := ir.NewSchema("cart", ir.SchemaKindAPI)
	api.Workers = []*ir.Worker{{Name: "Prepare", Queue: "Orders"}}
	api.MemoryStores = []ir.ServiceRef{{Name: "cart-cache", Kind: ir.SchemaKindMemoryStore}}
	reg := CoreRegistry(naming.Default())
	opts := Options{
		Naming: naming.Default(), Registry: reg,
		DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
			return &schemaconfig.SchemaConfig{Name: name, Kind: ir.SchemaKindMemoryStore, Outputs: map[string]any{"unknown": true}}, true
		},
	}
	r, _ := newRun(api, &schemaconfig.SchemaConfig{Name: api.Name, Kind: api.Kind}, &registry.Outputs{}, opts, reg)
	_, _, goErr := r.goDeps(&apigen.APIOutput{SchemaName: api.Name})
	_, tsErr := r.typeScriptDeps()
	_, rustErr := r.rustDeps(nil)
	for _, tc := range []struct {
		lang string
		err  error
		want string
	}{
		{LangGo, goErr, "cart declares workers, and connects to no database"},
		{LangTypeScript, tsErr, "cart declares workers, and connects to no database"},
		{LangRust, rustErr, "schema config for cart-cache"},
	} {
		if tc.err == nil || !strings.Contains(tc.err.Error(), tc.want) {
			t.Errorf("%s first error = %v, want %q", tc.lang, tc.err, tc.want)
		}
	}
}
