package loader

import (
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestSiblingReadScope(t *testing.T) {
	root := writeService(t, map[string]string{
		"plans/schema.config.json":   `{"name":"plans","kind":"General","outputs":{}}`,
		"plans/src/plan.schema.json": `{"enums":{"Tier":{"name":"Tier","values":[{"name":"Free","serializedAs":"free"}]}}}`,
	})
	read := func(o *loadOptions, from string, use siblingRead) *ir.Schema {
		t.Helper()
		s, err := o.sibling(filepath.Join(root, from), from, "plans", use)
		if err != nil || s == nil {
			t.Fatalf("read from %s: %v, %v", from, s, err)
		}
		return s
	}
	var first, second loadOptions
	plans := read(&first, "api", importedEnums)
	if plans != read(&first, "api", requiredDatabase) || plans != read(&first, "other", referencedTypes) {
		t.Fatal("one load built the same service more than once")
	}
	if plans == read(&second, "api", importedEnums) {
		t.Fatal("a new load reused a previous load's schema")
	}
	first.reading = []string{"plans"}
	if _, err := first.sibling(filepath.Join(root, "api"), "api", "plans", requiredDatabase); err == nil || !strings.Contains(err.Error(), "plans -> api -> plans") {
		t.Fatalf("cycle through a cached database = %v", err)
	}
}

func TestOptionalSiblingDoesNotSatisfyARequiredRead(t *testing.T) {
	var o loadOptions
	path := filepath.Join(t.TempDir(), "api")
	for _, use := range []siblingRead{optionalDatabase, importedEnums} {
		if dep, err := o.sibling(path, "api", "absent", use); err != nil || dep != nil {
			t.Fatalf("missing optional sibling = %v, %v", dep, err)
		}
	}
	if _, err := o.sibling(path, "api", "absent", requiredDatabase); err == nil {
		t.Fatal("missing required database was accepted")
	}
}

// Loading the default reads the enum first. Resolving the reference
// later in the same load must not build the same General service again.
func TestSiblingLoaderIsCalledOnceAcrossConsumers(t *testing.T) {
	root := writeService(t, map[string]string{
		"shelf-types/schema.config.json": `{"name":"shelf-types","kind":"General","outputs":{}}`,
		"shelf-types/src/shelf.schema.json": `{
            "enums":{"Tier":{"name":"Tier","values":[{"name":"Free","serializedAs":"free"},{"name":"Pro","serializedAs":"pro"}]}},
            "types":{"ShelfView":{"name":"ShelfView","role":"EmbeddedStruct","display":{"titleField":"title"},
                "fields":[{"name":"id","typeRef":{"name":"string"},"required":true},{"name":"title","typeRef":{"name":"string"},"required":true}]}}
        }`,
		"shop-api/schema.config.json": `{"name":"shop-api","kind":"API","dependencies":[{"name":"shelf-types","kind":"General"}],"outputs":{}}`,
		"shop-api/src/shop.schema.json": `{
            "imports":[{"package":"@schemas/shelf-types","types":["Tier","ShelfView"]}],
            "types":{"PlaceInput":{"name":"PlaceInput","role":"APIInput","fields":[
                {"name":"tier","typeRef":{"name":"Tier"},"required":true,"default":"free"},
                {"name":"shelfId","typeRef":{"name":"string"},"required":true,"references":{"type":"ShelfView","value":"id"}}
            ]}},
            "operationSets":[{"name":"Shelves","operations":[
                {"name":"listShelves","httpMethod":"GET","restPath":"shelves","typeRef":{"name":"ShelfView","isArray":true},"required":true}
            ]}]
        }`,
	})
	calls := 0
	load := WithDependencyLoader(func(name string) (*ir.Schema, error) {
		calls++
		return LoadService(filepath.Join(root, name))
	})
	for want := 1; want <= 2; want++ {
		if _, err := LoadService(filepath.Join(root, "shop-api"), load); err != nil {
			t.Fatal(err)
		}
		if calls != want {
			t.Fatalf("after %d loads, dependency read %d times", want, calls)
		}
	}
}
