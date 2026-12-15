package servergen

import (
	"fmt"
	"slices"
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
func (s *Server) planGoEnvironmentSearch(in Input, databases map[string]*Database, taken *codegen.NameAllocator) {
	if in.EnvironmentSearch == nil || in.EnvironmentSearch.Database == "" {
		return
	}
	isSearchWorker := s.Worker != nil && s.Worker.Runtime == apigen.RuntimeSearch && len(s.APIs) == 1 && s.APIs[0].Wiring != nil && s.APIs[0].Wiring.SearchEnvironment
	hasServerSearch := !s.Background() && s.App == nil && slices.ContainsFunc(s.APIs, func(a *API) bool {
		return a.Wiring != nil && a.Wiring.SearchEnvironment
	})
	if !isSearchWorker && !hasServerSearch {
		return
	}

	n := in.Naming.OrDefault()
	searchDB := in.EnvironmentSearch.Database
	db := databases[searchDB]
	if db == nil {
		db = &Database{
			Service:     searchDB,
			Var:         taken.Take(varStem(searchDB)),
			Package:     taken.Take(packageName(searchDB) + "orm"),
			Module:      n.GoORMModule(searchDB),
			Field:       n.DerivedFields.FieldNames().Field(ir.EdgeSQL, searchDB),
			LoadFromEnv: true,
		}
		databases[searchDB] = db
		s.Databases = append(s.Databases, db)
		if slices.Contains(in.CloudSQL, searchDB) && !slices.Contains(s.CloudSQL, searchDB) {
			s.CloudSQL = append(s.CloudSQL, searchDB)
		}
	}

	env := &GoEnvironmentSearch{Database: db}
	if hasServerSearch {
		for _, src := range in.EnvironmentSearch.Sources {
			if existing := databases[src]; existing != nil {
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
		for _, a := range s.APIs {
			if a.Wiring != nil && a.Wiring.SearchEnvironment {
				a.EnvironmentSearch = env
			}
		}
	}
	if isSearchWorker {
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
func (s *TypeScriptServer) planTypeScriptEnvironmentSearch(in TypeScriptInput, databases map[string]*TypeScriptDatabase, taken *codegen.NameAllocator) {
	if in.EnvironmentSearch == nil || in.EnvironmentSearch.Database == "" {
		return
	}
	isSearchWorker := s.Worker != nil && s.Worker.Handler == "indexSearchMessage" && len(in.APIs) == 1 && in.APIs[0].Output.HasSearchEnvironment()
	hasServerSearch := !s.Background() && s.App == nil && slices.ContainsFunc(in.APIs, func(a TypeScriptAPIInput) bool {
		return a.Output.HasSearchEnvironment()
	})
	if !isSearchWorker && !hasServerSearch {
		return
	}

	n := in.Naming.OrDefault()
	searchDB := in.EnvironmentSearch.Database
	db := databases[searchDB]
	if db == nil {
		pkg := n.NpmTypesPackage(searchDB)
		stem := varStem(searchDB)
		db = &TypeScriptDatabase{
			Service:           searchDB,
			Var:               taken.Take(stem + "Pool"),
			Field:             n.DerivedFields.FieldNames().Field(ir.EdgeSQL, searchDB),
			LoadFromEnv:       true,
			ORM:               taken.Take("create" + strings.ToUpper(stem[:1]) + stem[1:] + "Orm"),
			ORMModule:         pkg + tsgen.ORMEntry,
			ORMPackage:        pkg,
			EnvironmentSearch: taken.Take(stem + "EnvironmentSearch"),
		}
		databases[searchDB] = db
		s.Databases = append(s.Databases, db)
		if slices.Contains(in.CloudSQL, searchDB) && !slices.Contains(s.CloudSQL, searchDB) {
			s.CloudSQL = append(s.CloudSQL, searchDB)
		}
	} else {
		stem := varStem(searchDB)
		if db.ORM == "" {
			pkg := n.NpmTypesPackage(searchDB)
			db.ORM = taken.Take("create" + strings.ToUpper(stem[:1]) + stem[1:] + "Orm")
			db.ORMModule = pkg + tsgen.ORMEntry
			db.ORMPackage = pkg
		}
		if db.EnvironmentSearch == "" {
			db.EnvironmentSearch = taken.Take(stem + "EnvironmentSearch")
		}
	}

	env := &TypeScriptEnvironmentSearch{
		Var:      taken.Take("environmentSearch"),
		Database: db,
	}
	if hasServerSearch {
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
		for i, a := range in.APIs {
			if a.Output.HasSearchEnvironment() {
				s.APIs[i].EnvironmentSearch = env
			}
		}
	}
	if isSearchWorker {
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
func (s *RustServer) planRustEnvironmentSearch(in RustInput, databases map[string]*RustDatabase, taken *codegen.NameAllocator) error {
	if in.EnvironmentSearch == nil || in.EnvironmentSearch.Database == "" {
		return nil
	}
	isSearchWorker := s.Worker != nil && s.Worker.Runtime == rustrestgen.RuntimeSearch && len(in.APIs) == 1 && in.APIs[0].Output.Wiring() != nil && in.APIs[0].Output.Wiring().SearchEnvironment
	hasServerSearch := !s.Background() && s.App == nil && slices.ContainsFunc(in.APIs, func(a RustAPIInput) bool {
		return a.Output.Wiring() != nil && a.Output.Wiring().SearchEnvironment
	})
	if !isSearchWorker && !hasServerSearch {
		return nil
	}

	n := in.Naming.OrDefault()
	searchDB := in.EnvironmentSearch.Database
	db := databases[searchDB]
	if db == nil {
		db = &RustDatabase{
			Service:     searchDB,
			Var:         taken.Take(rustStem(searchDB) + "_pool"),
			Field:       n.DerivedFields.FieldNames().Field(ir.EdgeSQL, searchDB),
			LoadFromEnv: true,
		}
		databases[searchDB] = db
		s.Databases = append(s.Databases, db)
	}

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
	if hasServerSearch {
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

	for i, a := range in.APIs {
		if a.Output.Wiring() == nil || !a.Output.Wiring().SearchEnvironment || s.APIs[i].Wiring == nil {
			continue
		}
		if hasServerSearch || isSearchWorker {
			s.APIs[i].Wiring.EnvironmentSearch = env
		}
	}
	return nil
}
