package stack_test

import (
	"testing"

	"github.com/parable-work/superschematic/internal/stack"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// One search index per environment (#740): a stack names its search
// database with @stack({ search }), which holds the environment's index,
// and every database of the stack with a @searchable table copies its
// index rows there.

// searchStack is a stack of two APIs, each on a database of its own with
// a @searchable table that copies its rows into the environment's index,
// and the search database, which holds that index, with a local
// environment, Dev.
func searchStack() (*ir.Stack, []stack.Service) {
	ref := func(name string, kind ir.SchemaKind) ir.ServiceRef { return ir.ServiceRef{Name: name, Kind: kind} }
	search := ref("search-db", ir.SchemaKindDB)
	s := &ir.Stack{
		Name:         "records-stack",
		Deploy:       []ir.ServiceRef{ref("east", ir.SchemaKindAPI), ref("west", ir.SchemaKindAPI)},
		Search:       &search,
		Environments: []*ir.Environment{{Name: "Dev", Target: "local"}},
	}
	services := []stack.Service{
		{Name: "search-db", Kind: ir.SchemaKindDB, EnvironmentIndex: true},
	}
	for _, name := range []string{"east", "west"} {
		db := ref(name+"-db", ir.SchemaKindDB)
		services = append(services,
			stack.Service{Name: db.Name, Kind: ir.SchemaKindDB, Searchable: true, SearchEnvironment: true, Queues: []string{"SearchIndexWork"}},
			stack.Service{
				Name:         name,
				Kind:         ir.SchemaKindAPI,
				Language:     registry.APILanguageTypeScript,
				Dependencies: []ir.ServiceRef{db},
				Operations:   []stack.Operation{{Name: "Records.search"}},
				Workers:      []ir.Worker{{Name: "IndexSearch", Queue: "SearchIndexWork"}},
			},
		)
	}
	return s, services
}

// TestAStackNamesItsSearchDatabase: the search database joins the stack,
// as a database of its own, and the resolved environment names it as the
// database that holds its search index, with a sql edge from each server
// and worker whose API database copies into it, deduplicated when the
// search database is already the API's database.
func TestAStackNamesItsSearchDatabase(t *testing.T) {
	reg := assemble(t)
	s, services := searchStack()
	env := mustResolve(t, reg, s, services, "Dev")
	if env.Search != "search-db" {
		t.Errorf("the environment's search index is in %q, want search-db", env.Search)
	}
	if db := env.Deployable("search-db"); db == nil || db.Dialect != registry.SQLDialectPostgres {
		t.Errorf("search-db = %+v, want a database on Postgres", db)
	}
	for _, name := range []string{"east-db", "west-db"} {
		if env.Deployable(name) == nil {
			t.Errorf("the stack has no %s", name)
		}
	}
	// Each server and worker whose API database sets SearchEnvironment gets a
	// derived sql edge and binding to search-db.
	hasEdge := func(env *ir.ResolvedEnvironment, from, service string) int {
		count := 0
		for _, e := range env.Edges {
			if e.Kind == ir.EdgeSQL && e.From == from && e.Service.Name == service {
				count++
			}
		}
		return count
	}
	hasBinding := func(env *ir.ResolvedEnvironment, from, field string) bool {
		d := env.Deployable(from)
		if d == nil {
			return false
		}
		for _, b := range d.Bindings {
			if b.Source == ir.BindingDerived && b.Field == field {
				return true
			}
		}
		return false
	}
	for _, from := range []string{"east", "west", "east-index-search", "west-index-search"} {
		if got := hasEdge(env, from, "search-db"); got != 1 {
			t.Errorf("%s -> search-db sql edges = %d, want 1", from, got)
		}
		if !hasBinding(env, from, "SEARCH_DB_DATABASE") {
			t.Errorf("%s has no derived binding for SEARCH_DB_DATABASE", from)
		}
	}

	// When the search database is already the API's own database, no duplicate
	// sql edge is added.
	ref := func(name string, kind ir.SchemaKind) ir.ServiceRef { return ir.ServiceRef{Name: name, Kind: kind} }
	sharedSearch := ref("shared-db", ir.SchemaKindDB)
	sharedStack := &ir.Stack{
		Name:         "shared-search-stack",
		Deploy:       []ir.ServiceRef{ref("shared", ir.SchemaKindAPI)},
		Search:       &sharedSearch,
		Environments: []*ir.Environment{{Name: "Dev", Target: "local"}},
	}
	sharedServices := []stack.Service{
		{Name: "shared-db", Kind: ir.SchemaKindDB, Searchable: true, SearchEnvironment: true, EnvironmentIndex: true, Queues: []string{"SearchIndexWork"}},
		{
			Name:         "shared",
			Kind:         ir.SchemaKindAPI,
			Language:     registry.APILanguageTypeScript,
			Dependencies: []ir.ServiceRef{sharedSearch},
			Operations:   []stack.Operation{{Name: "Records.search"}},
			Workers:      []ir.Worker{{Name: "IndexSearch", Queue: "SearchIndexWork"}},
		},
	}
	sharedEnv := mustResolve(t, reg, sharedStack, sharedServices, "Dev")
	for _, from := range []string{"shared", "shared-index-search"} {
		if got := hasEdge(sharedEnv, from, "shared-db"); got != 1 {
			t.Errorf("%s -> shared-db sql edges = %d, want 1 (deduplicated)", from, got)
		}
	}

	// A stack that names none keeps each database's own index and derives no
	// search-db edge.
	s, services = searchStack()
	s.Search = nil
	for i := range services {
		services[i].SearchEnvironment = false
	}
	env = mustResolve(t, reg, s, services, "Dev")
	if env.Search != "" {
		t.Errorf("a stack with no search database names %q", env.Search)
	}
	for _, from := range []string{"east", "west", "east-index-search", "west-index-search"} {
		if got := hasEdge(env, from, "search-db"); got != 0 {
			t.Errorf("%s has %d edges to search-db without @stack search", from, got)
		}
	}
}

// TestASearchDatabaseIsCheckedAgainstItsSources: a search database without
// the environment's index, a source that keeps its rows to itself, a
// source that copies them with no search database to copy into, and a
// search database placed on SQLite are each refused.
func TestASearchDatabaseIsCheckedAgainstItsSources(t *testing.T) {
	reg := assemble(t)

	s, services := searchStack()
	service(services, "search-db").EnvironmentIndex = false
	_, errs := resolve(t, reg, s, services, "Dev")
	mustFail(t, errs, stack.CodeInvalidStack, "@stack search names search-db, whose config does not set outputs.sql.search.environmentIndex; set it, so search-db holds the environment's search index (#740)")

	s, services = searchStack()
	service(services, "west-db").SearchEnvironment = false
	_, errs = resolve(t, reg, s, services, "Dev")
	mustFail(t, errs, stack.CodeInvalidStack, "DB service west-db has a @searchable table, and its config does not set outputs.sql.search.environment; set it, so its worker copies its index rows into search-db, the stack's search database (#740)")

	s, services = searchStack()
	s.Search = nil
	_, errs = resolve(t, reg, s, services, "Dev")
	mustFail(t, errs, stack.CodeInvalidStack, "DB service east-db sets outputs.sql.search.environment, and the stack names no search database to copy its index rows into; name it with @stack({ search }) (#740), or leave environment out to keep its own index")

	s, services = searchStack()
	service(services, "search-db").Dialects = []string{registry.SQLDialectSQLite}
	_, errs = resolve(t, reg, s, services, "Dev")
	mustFail(t, errs, stack.CodeUnrealizable, "environment Dev places search-db, the stack's search database, on search-db, a sqlite database; an environment's search index is Postgres's alone (#740)")

	s, services = searchStack()
	s.Search = &ir.ServiceRef{Name: "east", Kind: ir.SchemaKindAPI}
	_, errs = resolve(t, reg, s, services, "Dev")
	mustFail(t, errs, stack.CodeKindMismatch, "search names east, a API service; it takes DB services")
}
