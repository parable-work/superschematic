package tsrestgen

import (
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/checktest"
	"github.com/parable-work/superschematic/loader"
)

// TestGeneratedRouterHoldsValuesToAPartOfAnEnum type-checks the generated
// package of fixture-enum-part-api and sends its router
// checktest.PartRequests, which the Go and Rust routers answer alike.
func TestGeneratedRouterHoldsValuesToAPartOfAnEnum(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, checktest.PartFixture))
	if err != nil {
		t.Fatal(err)
	}
	endpoints, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: checktest.PartFixture, Clock: fixedClock})
	if err != nil {
		t.Fatal(err)
	}
	answers := checktest.SetPartRequests(t)
	tree := materializeAPI(t, apiFixture{name: checktest.PartFixture, schema: schema, endpoints: endpoints})
	tree.typeCheck(t)
	tree.runTest(t, "enum_part_runtime.test.ts")
	checktest.CheckPartAnswers(t, answers)
}
