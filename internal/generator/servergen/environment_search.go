package servergen

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	ir "github.com/parable-work/superschematic/ir"
)

// EnvironmentSearchInput describes the stack's environment-wide search index
// (@stack({ search }), #740): the search database service name and the sorted
// source database service names (those setting outputs.sql.search.environment)
// whose index rows are copied into it.
type EnvironmentSearchInput struct {
	// Database is the stack's search database service name.
	Database string
	// Sources are the DB service names in the stack with SearchEnvironment,
	// sorted.
	Sources []string
}

// searchAPIs selects the APIs that read the shared index, or the single
// search worker that copies changes to it. No other deployable opens it.
func searchAPIs[A any](search *EnvironmentSearchInput, kind string, searchWorker bool, apis []A, uses func(A) bool) []int {
	if search == nil || search.Database == "" {
		return nil
	}
	if kind != "server" && (kind != "worker" || !searchWorker || len(apis) != 1) {
		return nil
	}
	var selected []int
	for i, api := range apis {
		if uses(api) {
			selected = append(selected, i)
		}
	}
	return selected
}

// GoEnvironmentSearch holds the planned Go environment search wiring for a
// server or search worker (#740).
type GoEnvironmentSearch struct {
	// Database is the search database connection (deduplicated against
	// s.Databases when the search database is already one of the API's DBs).
	Database *Database
	// Sources are all source DBs whose CrossTableDefinitions are passed into
	// EnvironmentSearchRoutesOptions.Sources on servers.
	Sources []GoEnvironmentSearchSource
	// ExtraSources are source DB ORM packages not already in s.Databases,
	// imported solely for their static CrossTableDefinitions().
	ExtraSources []GoEnvironmentSearchSource
}

// GoEnvironmentSearchSource is one source DB's ORM import in a Go server.
type GoEnvironmentSearchSource struct {
	Service string
	Package string
	Module  string
}

// GoEnvironmentCopy holds the planned Go environment search copy options for a
// @searchable worker (#740).
type GoEnvironmentCopy struct {
	Database string
	Index    *Database
}

// planGoEnvironmentSearch wires the stack's environment search database into a
// Go server or @searchable worker when in.EnvironmentSearch is set (#740).
func (s *Server) planGoEnvironmentSearch(in Input, p *DeployablePlan[Database, Client], taken *codegen.NameAllocator) {
	selected := searchAPIs(in.EnvironmentSearch, p.Kind, s.Worker != nil && s.Worker.Runtime == apigen.RuntimeSearch, s.APIs, func(a *API) bool {
		return a.Wiring != nil && a.Wiring.SearchEnvironment
	})
	if len(selected) == 0 {
		return
	}

	n := in.Naming.OrDefault()
	searchDB := in.EnvironmentSearch.Database
	db := p.extraDatabase(searchDB, &s.Databases, func() *Database {
		includeCloudSQL(&s.CloudSQL, in.CloudSQL, searchDB)
		return &Database{
			Service:     searchDB,
			Var:         taken.Take(varStem(searchDB)),
			Package:     taken.Take(packageName(searchDB) + "orm"),
			Module:      n.GoORMModule(searchDB),
			Field:       n.DerivedFields.FieldNames().Field(ir.EdgeSQL, searchDB),
			LoadFromEnv: true,
		}
	})

	env := &GoEnvironmentSearch{Database: db}
	if p.Kind == "server" {
		for _, src := range in.EnvironmentSearch.Sources {
			if existing := p.databases[src]; existing != nil {
				env.Sources = append(env.Sources, GoEnvironmentSearchSource{
					Service: src,
					Package: existing.Package,
					Module:  existing.Module,
				})
				continue
			}
			entry := GoEnvironmentSearchSource{
				Service: src,
				Package: taken.Take(packageName(src) + "orm"),
				Module:  n.GoORMModule(src),
			}
			env.Sources = append(env.Sources, entry)
			env.ExtraSources = append(env.ExtraSources, entry)
		}
		for _, i := range selected {
			s.APIs[i].EnvironmentSearch = env
		}
	}
	if p.Kind == "worker" {
		s.APIs[0].EnvironmentCopy = &GoEnvironmentCopy{
			Database: s.Worker.Database.Service,
			Index:    db,
		}
	}
	s.EnvironmentSearch = env
}

// TypeScriptEnvironmentSearch holds the planned TypeScript environment search
// wiring for a server (#740).
type TypeScriptEnvironmentSearch struct {
	// Var is the local constant holding { index, sources } in main.ts/fetch.ts.
	Var string
	// Database is the search database (deduplicated against s.Databases).
	Database *TypeScriptDatabase
	// Sources are the source DB OrmDefinition imports for searchEnvironment.
	Sources []TypeScriptEnvironmentSource
}

// TypeScriptEnvironmentSource is one source DB's static OrmDefinition import.
type TypeScriptEnvironmentSource struct {
	Service string
	Const   string
	Var     string
	Module  string
	Package string
}

// TypeScriptEnvironmentCopy holds the planned TypeScript environment copy
// constant for a @searchable worker (#740).
type TypeScriptEnvironmentCopy struct {
	Var      string
	Database string
	Index    *TypeScriptDatabase
}

// planTypeScriptEnvironmentSearch wires the stack's environment search
// database into a TypeScript server or @searchable worker (#740).
func (s *TypeScriptServer) planTypeScriptEnvironmentSearch(in TypeScriptInput, p *DeployablePlan[TypeScriptDatabase, TypeScriptClient], taken *codegen.NameAllocator) {
	selected := searchAPIs(in.EnvironmentSearch, p.Kind, s.Worker != nil && s.Worker.Handler == "indexSearchMessage", in.APIs, func(a TypeScriptAPIInput) bool {
		return a.Output.HasSearchEnvironment()
	})
	if len(selected) == 0 {
		return
	}

	n := in.Naming.OrDefault()
	searchDB := in.EnvironmentSearch.Database
	stem := varStem(searchDB)
	db := p.extraDatabase(searchDB, &s.Databases, func() *TypeScriptDatabase {
		includeCloudSQL(&s.CloudSQL, in.CloudSQL, searchDB)
		return &TypeScriptDatabase{
			Service:     searchDB,
			Var:         taken.Take(stem + "Pool"),
			Field:       n.DerivedFields.FieldNames().Field(ir.EdgeSQL, searchDB),
			LoadFromEnv: true,
		}
	})
	if db.ORM == "" {
		pkg := n.NpmTypesPackage(searchDB)
		db.ORM = taken.Take("create" + strings.ToUpper(stem[:1]) + stem[1:] + "Orm")
		db.ORMModule = pkg + tsgen.ORMEntry
		db.ORMPackage = pkg
	}
	if db.EnvironmentSearch == "" {
		db.EnvironmentSearch = taken.Take(stem + "EnvironmentSearch")
	}

	env := &TypeScriptEnvironmentSearch{
		Var:      taken.Take("environmentSearch"),
		Database: db,
	}
	if p.Kind == "server" {
		for _, src := range in.EnvironmentSearch.Sources {
			pkg := n.NpmTypesPackage(src)
			constName := tsgen.ORMConst(src)
			env.Sources = append(env.Sources, TypeScriptEnvironmentSource{
				Service: src,
				Const:   constName,
				Var:     taken.Take(constName),
				Module:  pkg + tsgen.ORMEntry,
				Package: pkg,
			})
		}
		for _, i := range selected {
			s.APIs[i].EnvironmentSearch = env
		}
	}
	if p.Kind == "worker" {
		s.Worker.EnvironmentCopy = &TypeScriptEnvironmentCopy{
			Var:      taken.Take("environmentSearchCopy"),
			Database: s.Worker.Database.Service,
			Index:    db,
		}
	}
	s.EnvironmentSearch = env
}

// RustEnvironmentSearch holds the planned Rust environment search wiring for a
// server or search worker (#740).
type RustEnvironmentSearch struct {
	// Database is the search database pool (deduplicated against s.Databases).
	Database *RustDatabase
	// IndexAlias is the Rust crate alias of the search database's types crate.
	IndexAlias string
	// Sources are the source database definitions for servers (empty for
	// workers, which only copy their own DB).
	Sources []RustEnvironmentSearchSource
	// Crates are all DB types crates needed for environment search, sorted by
	// crate name.
	Crates []RustEnvironmentSearchCrate
}

// RustEnvironmentSearchSource is one source DB's static definition entry.
type RustEnvironmentSearchSource struct {
	Service string
	Alias   string
}

// RustEnvironmentSearchCrate is a database Rust types crate added to
// Cargo.toml and imported in main.rs for environment search.
type RustEnvironmentSearchCrate struct {
	Service string
	Crate   string
	Alias   string
}

// planRustEnvironmentSearch wires the stack's environment search database into
// a Rust server or @searchable worker (#740).
func (s *RustServer) planRustEnvironmentSearch(in RustInput, p *DeployablePlan[RustDatabase, RustClient], taken *codegen.NameAllocator) error {
	selected := searchAPIs(in.EnvironmentSearch, p.Kind, s.Worker != nil && s.Worker.Runtime == rustrestgen.RuntimeSearch, in.APIs, func(a RustAPIInput) bool {
		return a.Output.Wiring() != nil && a.Output.Wiring().SearchEnvironment
	})
	if len(selected) == 0 {
		return nil
	}

	n := in.Naming.OrDefault()
	searchDB := in.EnvironmentSearch.Database
	db := p.extraDatabase(searchDB, &s.Databases, func() *RustDatabase {
		return &RustDatabase{
			Service:     searchDB,
			Var:         taken.Take(rustStem(searchDB) + "_pool"),
			Field:       n.DerivedFields.FieldNames().Field(ir.EdgeSQL, searchDB),
			LoadFromEnv: true,
		}
	})

	aliases := map[string]string{}
	var crates []RustEnvironmentSearchCrate
	addCrate := func(service string) (string, error) {
		if alias, ok := aliases[service]; ok {
			return alias, nil
		}
		if _, ok := in.DatabaseTypesDirs[service]; !ok {
			return "", fmt.Errorf("stack %s: %s %s: no directory for the Rust types crate of database %s (needed for environment search)", in.Stack, s.Kind, in.Server, service)
		}
		alias := taken.Take(rustStem(service) + "_types")
		aliases[service] = alias
		crates = append(crates, RustEnvironmentSearchCrate{
			Service: service,
			Crate:   n.RustTypesCrate(service),
			Alias:   alias,
		})
		return alias, nil
	}

	indexAlias, err := addCrate(searchDB)
	if err != nil {
		return err
	}
	env := &RustEnvironmentSearch{
		Database:   db,
		IndexAlias: indexAlias,
	}
	if p.Kind == "server" {
		for _, src := range in.EnvironmentSearch.Sources {
			alias, err := addCrate(src)
			if err != nil {
				return err
			}
			env.Sources = append(env.Sources, RustEnvironmentSearchSource{
				Service: src,
				Alias:   alias,
			})
		}
	}
	env.Crates = crates
	s.EnvironmentSearch = env

	for _, i := range selected {
		if s.APIs[i].Wiring != nil {
			s.APIs[i].Wiring.EnvironmentSearch = env
		}
	}
	return nil
}
