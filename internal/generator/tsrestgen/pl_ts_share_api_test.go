package tsrestgen

import (
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// plTsShareAPI is the API over plTsShareDB, whose pages are opened by links,
// shared by address, public, and mention people (#1360, #1348).
const (
	plTsShareAPI = "fixture-share-api"
	plTsShareDB  = "fixture-share-db"
)

// plTsShareFixture is plTsShareAPI with its database and apigen's endpoints
// for it, whose getPage is a subscription read again every second too, and
// whose operations are served over MCP.
func plTsShareFixture(t *testing.T) apiFixture {
	t.Helper()
	reg := registry.New(naming.Default())
	load := func(name string) *ir.Schema {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		return schema
	}
	schema, deps := load(plTsShareAPI), map[string]*ir.Schema{plTsShareDB: load(plTsShareDB)}
	every := 1
	for _, set := range schema.OperationSets {
		for _, op := range set.Operations {
			if op.Name == "getPage" {
				op.Subscribable = &ir.SubscribableConfig{RerunIntervalSeconds: &every, Watches: []string{"Page"}}
			}
		}
	}
	endpoints, err := apigen.Generate(schema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     plTsShareAPI,
		Dependencies:   deps,
		Clock:          fixedClock,
		ToolInvocation: reg.ToolInvocationPolicy(),
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return apiFixture{name: plTsShareAPI, schema: schema, deps: deps, endpoints: endpoints, registry: reg, mcp: true, depsInfo: DepsInfo{
		Database:             plTsShareDB,
		Dialect:              "postgres",
		ORM:                  "FixtureShareDbOrm",
		DatabaseTypesPackage: "@schemas/fixture-share-db-types",
	}}
}

// TestPlTsShareAPI serves plTsShareAPI's generated router under bun over the
// generated repositories, on both dialects, in two tenants: what a link
// alone reaches, what each link and credential is answered with, and who may
// share a page, invite to it and list whom it mentions (#1360, #1348).
func TestPlTsShareAPI(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			plTsDialect(t, dialect)
			fixture := plTsShareFixture(t)
			fixture.sqlite = dialect == "sqlite"
			tree := materializeAPI(t, fixture)
			tree.typeCheck(t)
			plTsRun(t, tree, "pl_ts_share_api_runtime.test.ts", 10, plTsCreateSQL(t, fixture, tree, plTsShareDB, dialect)...)
		})
	}
}

// plTsWrittenFixture is fixture-pl-ts-written-api with its database, served
// over MCP too: pages written together that links open and that mention
// people, with no tenants.
func plTsWrittenFixture(t *testing.T) apiFixture {
	t.Helper()
	const api, db = "fixture-pl-ts-written-api", "fixture-pl-ts-written-db"
	reg := registry.New(naming.Default())
	load := func(name string) *ir.Schema {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		return schema
	}
	schema, deps := load(api), map[string]*ir.Schema{db: load(db)}
	endpoints, err := apigen.Generate(schema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     api,
		Dependencies:   deps,
		Clock:          fixedClock,
		ToolInvocation: reg.ToolInvocationPolicy(),
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return apiFixture{name: api, schema: schema, deps: deps, endpoints: endpoints, registry: reg, mcp: true, depsInfo: DepsInfo{
		Database:             db,
		Dialect:              "postgres",
		ORM:                  "FixturePlTsWrittenDbOrm",
		DatabaseTypesPackage: "@schemas/fixture-pl-ts-written-db-types",
	}}
}

// TestPlTsWrittenPages serves the drafts of pages under bun on both dialects:
// what a link alone and a guest reach of them (#1360), and whom an edit
// mentions that may not read the page, which its writer is told (#1348).
func TestPlTsWrittenPages(t *testing.T) {
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			plTsDialect(t, dialect)
			fixture := plTsWrittenFixture(t)
			fixture.sqlite = dialect == "sqlite"
			tree := materializeAPI(t, fixture)
			plTsRun(t, tree, "pl_ts_written_runtime.test.ts", 5, plTsCreateSQL(t, fixture, tree, "fixture-pl-ts-written-db", dialect)...)
		})
	}
}
