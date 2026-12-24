package apigen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// A live list of a table that needs a caller, a sidebar or a trash, runs the
// caller's check again as its route does: requireTableCaller wraps a
// HandlerFunc, and a recheck is of handlers.
func TestASubscribableListRechecksItsCaller(t *testing.T) {
	api, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-pt-servers-api"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-pt-servers-db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, set := range api.OperationSets {
		for _, op := range set.Operations {
			if op.Name == "listDeletedPages" {
				op.Subscribable = &ir.SubscribableConfig{Watches: []string{"Page"}, ResolvedWatches: []ir.SubscriptionWatch{{Table: "Page", SQLTable: "page"}}}
			}
		}
	}
	output, err := apigen.Generate(api, apigen.Options{
		Provider: sessionauth.Provider{}, SchemaName: "fixture-pt-servers-api",
		ModulePath: "example.com/schemas/api/fixture-pt-servers-api", TypesModule: "example.com/schemas/types/go/fixture-pt-servers-api",
		UpstreamSchema: "fixture-pt-servers-db", UpstreamIR: db, Dependencies: map[string]*ir.Schema{"fixture-pt-servers-db": db},
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := apigen.WriteAPI(output, dir); err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(filepath.Join(dir, "subscribable.go"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "func(next gohttp.Handler) gohttp.Handler { return requireTableCaller(next.ServeHTTP) },"; !strings.Contains(string(source), want) {
		t.Errorf("subscribable.go has no %s", want)
	}
}
