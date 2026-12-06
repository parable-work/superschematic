package ext_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/generator"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"

	"example.com/acme/schematic/ext"
)

// shopRatings is a General service whose one type composes acme.Rating in
// the JSON data form; shopRatingsTS is its TypeScript twin, which writes
// @behavior.
const (
	shopRatings   = "testdata/services/shop-ratings"
	shopRatingsTS = "testdata/services/shop-ratings-ts"
)

// TestRatingBehavior: acme declares acme.Rating with no core edit and no
// crate, its rules the declarative vocabulary's; a General schema composes
// it and the IR carries it; the build writes the
// TypeScript types with ProductBehaviors, the behavior's fields under its
// exact name, since every generator of the General pipeline renders
// behaviors (D58); the core registry does not know the behavior.
func TestRatingBehavior(t *testing.T) {
	reg, names := assemble(t)
	rating, ok := reg.Behavior(ext.RatingBehavior)
	if !ok {
		t.Fatalf("%s is not registered (behaviors: %v)", ext.RatingBehavior, reg.BehaviorNames())
	}
	if rating.Extension != ext.Name || len(rating.Operations) != 2 || rating.Operations[0].InvocationPolicy != ext.ConfirmAlways {
		t.Fatalf("%s = %+v", ext.RatingBehavior, rating)
	}
	// Its rules are the declarative vocabulary's (D103's step 5): no Rust
	// crate implements it, in the engine or on the behaviors' core.
	if !rating.Declarative() || rating.Rules.Declared() {
		t.Errorf("%s states rules %t and names a rules crate %t: it is declarative, with no crate", ext.RatingBehavior, rating.Declarative(), rating.Rules.Declared())
	}

	schema, cfg, err := loader.LoadServiceWithConfig(shopRatings, loader.WithRegistry(reg), loader.WithNaming(names))
	if err != nil {
		t.Fatalf("LoadServiceWithConfig: %v", err)
	}
	refs := schema.Types["Product"].Behaviors
	if len(refs) != 1 || refs[0].Name != ext.RatingBehavior || string(refs[0].Config) != `{"maxStars":5}` {
		t.Fatalf("Product behaviors = %+v", refs)
	}
	// The TypeScript twin: @behavior with the config acme's authoring
	// package types gives the same IR.
	tsSchema, err := loader.LoadService(shopRatingsTS, loader.WithRegistry(reg), loader.WithNaming(names))
	if err != nil {
		t.Fatalf("LoadService(%s): %v", shopRatingsTS, err)
	}
	if got, want := irJSON(t, tsSchema, ".schema.ts"), irJSON(t, schema, ".schema.json"); got != want {
		t.Fatalf("the TypeScript and JSON forms give different IR\njson:\n%s\nts:\n%s", want, got)
	}

	out := t.TempDir()
	if _, err := generator.Run(schema, cfg, registry.Options{OutputRoot: out, ServicePath: shopRatings, Naming: names, Registry: reg}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	behaviorsTS, err := os.ReadFile(filepath.Join(out, "types", "typescript", "shop-ratings", "types", "behaviors.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"export interface ProductBehaviors {", "readonly 'acme.Rating': {"} {
		if !strings.Contains(string(behaviorsTS), want) {
			t.Errorf("behaviors.ts lacks %q:\n%s", want, behaviorsTS)
		}
	}

	// A config the declaration rejects fails the load, naming the type and
	// the behavior.
	dir := t.TempDir()
	for _, file := range []string{"schema.config.json", "src/product.schema.json"} {
		data, err := os.ReadFile(filepath.Join(shopRatings, file))
		if err != nil {
			t.Fatal(err)
		}
		data = []byte(strings.Replace(string(data), `"maxStars": 5`, `"maxStars": 20`, 1))
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, file), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := loader.LoadService(dir, loader.WithRegistry(reg), loader.WithNaming(names)); err == nil ||
		!strings.Contains(err.Error(), `type "Product": behavior acme.Rating config: `) {
		t.Fatalf("maxStars 20: err = %v", err)
	}

	core, err := generator.Assemble(registry.DefaultNaming())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := loader.LoadService(shopRatings, loader.WithRegistry(core)); err == nil ||
		!strings.Contains(err.Error(), `behavior "acme.Rating" on type "Product" is not a registered behavior (registered: Aliased, Approvals, Assignment, Blueprint, Budget, Calendar, Comments, Constants, Dependencies, Derived, Holds, Lease, Numbering, Payments, Pool, Presence, Provenance, Reactions, Reconcile, Recurrence, Retries, Revisions, Rollups, Schedules, Seats, StateRules, Stock, Timers, Variants, Workflow)`) {
		t.Fatalf("core registry: err = %v", err)
	}
}

// irJSON is the schema's IR with the owners' format extension dropped.
func irJSON(t *testing.T, schema *ir.Schema, ext string) string {
	t.Helper()
	out, err := json.MarshalIndent(schema, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(out), ext, ".schema")
}
