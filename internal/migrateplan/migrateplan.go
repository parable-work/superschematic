// Package migrateplan plans a database's migration from schema documents
// and the model the database recorded (D117): the planner a runtime
// environment runs at a publish, with no service directory, no git ref and
// no build. The documents are the data form of one DB service's schemas,
// as `format --to=json` writes them, and the planner is the compiler's: the
// loader reads them, sqlgen's model resolves them and D27's diff plans
// between the models. `migrate plan --documents` and `migrate plan
// --request` call it, and so may a caller in process.
package migrateplan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/jsonreader"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/loader/schemafile"
	"github.com/parable-work/superschematic/internal/migrateplan/lower"
	"github.com/parable-work/superschematic/internal/queryverify"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/stack/local"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/migraterunner"
)

// sqlGenerator is the core generator that writes create.sql: a kind whose
// pipeline runs it has a database to migrate.
const sqlGenerator = "sql"

// queriesDatabaseEnv names the Postgres server used when QueryCheck leaves
// DatabaseURL empty, matching cli.QueriesDatabaseEnv.
const queriesDatabaseEnv = "SUPERSCHEMATIC_QUERIES_DATABASE_URL"

// SQLConfig holds optional SQL settings a DB service's schema.config
// outputs.sql block would otherwise carry: projection view ownership,
// source schema qualification, and search options.
type SQLConfig struct {
	ViewOwner    string                    `json:"viewOwner,omitempty"`
	ViewOwners   map[string]string         `json:"viewOwners,omitempty"`
	SourceSchema string                    `json:"sourceSchema,omitempty"`
	Search       *registry.SQLSearchConfig `json:"search,omitempty"`
	// BehaviorWake, RowRuleViews, and DefaultRowRulePermission are
	// outputs.sql.behaviorWake (#1095), rowRuleViews (#1097), and
	// defaultRowRulePermission, whose objects a plan creates and drops.
	BehaviorWake             *registry.SQLBehaviorWakeConfig          `json:"behaviorWake,omitempty"`
	RowRuleViews             map[string]registry.SQLRowRuleViewConfig `json:"rowRuleViews,omitempty"`
	DefaultRowRulePermission string                                   `json:"defaultRowRulePermission,omitempty"`
}

// QueryCheck configures Postgres @query preparation against the new model's
// create.sql (D86). When Describe is set, it prepares the describe document
// directly; otherwise queryverify.Verify runs through Runner (or
// $SUPERSCHEMATIC_MIGRATE / PATH) against DatabaseURL (or
// $SUPERSCHEMATIC_QUERIES_DATABASE_URL, else Image in Docker).
type QueryCheck struct {
	Context     context.Context
	Describe    func(ctx context.Context, doc queryverify.Document) (*queryverify.Result, error)
	Runner      string
	DatabaseURL string
	Image       string
	Log         func(format string, args ...any)
}

// Source is one schema document, as `format --to=json` writes it, and the
// name its errors give it: a file's path, or its place in a request
// ("documents[1]").
type Source struct {
	Name string
	Data []byte
}

// Env is what a plan from documents takes from its caller and not from the
// documents: the registry, whose kinds, decorators, behaviors and
// extensions a document may use, as the binary assembles it, the naming,
// the DB service development mode's General documents lower into, and
// optional SQL config settings, sidecars, cross-service dependencies,
// reader schemas, and Postgres @query verification.
type Env struct {
	Registry *registry.Registry
	Naming   naming.Naming
	// Service names the DB service General documents lower into (D117,
	// internal/migrateplan/lower); empty takes the name every one of them
	// shares. A DB service's documents name their service themselves, and
	// it must be this one when it is given.
	Service string
	// SQL holds optional outputs.sql settings (viewOwner, sourceSchema,
	// search) that a service directory's schema.config would supply.
	SQL *SQLConfig
	// Sidecars holds optional registered sidecar documents keyed by
	// document name (ir.Schema.Documents).
	Sidecars map[string]json.RawMessage
	// CompositeDefaults holds optional platform default JSON values keyed
	// by target type name (ir.Schema.CompositeDefaults).
	CompositeDefaults map[string]json.RawMessage
	// Dependencies holds cross-service dependency schemas' documents keyed
	// by service name (e.g. "shop-common" for "@schemas/shop-common").
	Dependencies map[string][]Source
	// DependencySchemas holds pre-loaded cross-service dependency schemas
	// keyed by service name. When both Dependencies and DependencySchemas
	// name the same service, DependencySchemas takes precedence.
	DependencySchemas map[string]*ir.Schema
	// Readers holds reader services' schema documents (each entry is one
	// API or General reader service's documents) whose @source views read
	// the database's tables, so Plan emits api-breaking hazards.
	Readers [][]Source
	// ReaderSchemas holds pre-loaded API or General reader schemas whose
	// @source views read the database's tables.
	ReaderSchemas []*ir.Schema
	// Beside is the compiled service that stands in the same database, whose
	// types the documents may point at (#1325); nil for none.
	Beside *BesideService
	// QueryCheck prepares Postgres @query declarations on the new model
	// (D86). When nil on Postgres, Documents refuses schemas that declare
	// queries.
	QueryCheck *QueryCheck

	// recorded is the model a plan is made from, which its schema keeps the
	// search index's table of (searchIndexTable).
	recorded *sqlmigrate.Model
	// besidePlan lives only on the copy of Env for one Answer or Documents.
	besidePlan *besidePlan
	// checkFormulas type-checks the sources the documents' formulas give
	// (#1314) against what runtime mode hands them: for a request of a
	// runtime environment, which is about to serve them. A plan of
	// documents for anything else is of their tables, and names no host
	// whose values a source is held to.
	checkFormulas bool
}

// ReadSources reads a stream of schema documents, JSON values one after
// another as `format --to=json --stdout` prints them, and names each
// "<label> #<n>". A stream with no document is refused.
func ReadSources(r io.Reader, label string) ([]Source, error) {
	decoder := json.NewDecoder(r)
	var sources []Source
	for {
		var value json.RawMessage
		err := decoder.Decode(&value)
		if errors.Is(err, io.EOF) {
			break
		}
		name := fmt.Sprintf("%s #%d", label, len(sources)+1)
		if err != nil {
			return nil, fmt.Errorf("%s: not JSON: %w", name, err)
		}
		sources = append(sources, Source{Name: name, Data: value})
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("%s holds no schema document", label)
	}
	return sources, nil
}

// Load reads one DB service's schema documents into its schema, checked
// for dialect as a build of the service checks it for each dialect its
// config lists. Every document names the service and its kind, as `format
// --to=json` writes them, and every one the same: a publish takes a
// database's schemas whole (D117). The kind must be one that has a
// database. A document of the data form is checked against its JSON
// Schema and merged as a service load merges its files; the documents name
// no other service, since nothing beside them resolves one, but the
// compiled one env is beside: a type they point at of it joins the schema,
// reduced and marked borrowed (#1325).
//
// Documents that are all General are development mode's, each an instance
// type and its behaviors, and lower to the tables of the DB service
// env.Service names, or of the name they share (lower.Documents): a
// Workflow on the type is the field `status: Workflow<{ ... }>`, and the
// type's other behaviors are ones its table implements.
func Load(sources []Source, dialect sqlmigrate.Dialect, env Env) (*ir.Schema, error) {
	if len(sources) == 0 {
		return nil, errors.New("no schema documents: a plan from documents takes every schema document of one DB service, as format --to=json writes them")
	}
	reg := env.registry()
	compiled, err := env.compiled(dialect)
	if err != nil {
		return nil, err
	}
	docs := make([]loader.SourcedDocument, 0, len(sources))
	for _, source := range sources {
		doc, err := jsonreader.ReadWith(source.Data, source.Name, reg)
		if err != nil {
			return nil, fmt.Errorf("not a schema document: %w", err)
		}
		if doc.Name == "" || doc.Kind == "" {
			return nil, fmt.Errorf("%s: the document names no service (name) or no kind (kind); a plan from documents reads both from each document, as format --to=json writes them", source.Name)
		}
		doc = compiled.withoutImports(doc, env)
		for _, imp := range doc.Imports {
			depName := depServiceName(imp.Package, env.Naming)
			if depName == "" || !env.hasDependency(depName) {
				return nil, fmt.Errorf("%s: the document imports %s from %s; a plan from documents takes one DB service's documents and resolves no other service", source.Name, strings.Join(imp.Types, ", "), imp.Package)
			}
		}
		docs = append(docs, loader.SourcedDocument{Source: source.Name, Document: doc})
	}
	docs, err = lowered(docs, env.Service, reg)
	if err != nil {
		return nil, err
	}
	first := docs[0].Document
	if env.Service != "" && first.Name != env.Service {
		return nil, fmt.Errorf("%s is a document of %s, and the plan is of %s: a plan from documents takes one DB service's documents", docs[0].Source, first.Name, env.Service)
	}
	for _, sourced := range docs[1:] {
		if sourced.Document.Name != first.Name {
			return nil, fmt.Errorf("%s is a document of %s, and %s of %s: a plan from documents takes one DB service's documents", docs[0].Source, first.Name, sourced.Source, sourced.Document.Name)
		}
	}
	if !hasDatabase(reg, string(first.Kind)) {
		return nil, fmt.Errorf("%s is of kind %s, which has no database; plan a DB service's documents", first.Name, first.Kind)
	}
	if compiled != nil {
		if docs, err = compiled.borrow(docs); err != nil {
			return nil, err
		}
	}
	deps, err := env.resolveDependencies()
	if err != nil {
		return nil, err
	}
	for _, sourced := range docs {
		for _, imp := range sourced.Document.Imports {
			depName := depServiceName(imp.Package, env.Naming)
			dep := deps[depName]
			for _, typeName := range imp.Types {
				if !schemaDeclares(dep, typeName) {
					return nil, fmt.Errorf("%s: imported type %s is not declared by dependency service %s", sourced.Source, typeName, depName)
				}
			}
		}
	}
	loaderOpts := []loader.Option{
		loader.WithRegistry(reg),
		loader.WithNaming(env.Naming),
		loader.WithDialects(string(dialect)),
	}
	if len(deps) > 0 {
		loaderOpts = append(loaderOpts, loader.WithDependencies(deps))
	}
	if len(env.Sidecars) > 0 {
		loaderOpts = append(loaderOpts, loader.WithSidecars(env.Sidecars))
	}
	if len(env.CompositeDefaults) > 0 {
		loaderOpts = append(loaderOpts, loader.WithCompositeDefaults(env.CompositeDefaults))
	}
	if env.SQL != nil && env.SQL.Search != nil {
		loaderOpts = append(loaderOpts, loader.WithSearchOptions(
			env.SQL.Search.FoldDiacritics,
			env.SQL.Search.Environment,
			env.SQL.Search.EnvironmentIndex,
		))
	}
	if table := compiled.searchIndexTable(env.recorded); table != "" {
		loaderOpts = append(loaderOpts, loader.WithSearchIndexTable(table))
	}
	if env.checkFormulas {
		loaderOpts = append(loaderOpts, loader.WithRuntimeFormulas())
	} else {
		loaderOpts = append(loaderOpts, loader.WithUncheckedFormulas())
	}
	schema, err := loader.LoadDocuments(docs, loaderOpts...)
	if err != nil || compiled == nil {
		return schema, err
	}
	if err := compiled.checkLoaded(schema); err != nil {
		return nil, err
	}
	return schema, nil
}

// lowered lowers documents that are all General, development mode's, to
// the documents of the DB service named, or of the name they share
// (D117); any other documents are returned as they are.
func lowered(docs []loader.SourcedDocument, service string, reg *registry.Registry) ([]loader.SourcedDocument, error) {
	names := make([]string, len(docs))
	general := make([]*schemafile.Document, len(docs))
	for i, sourced := range docs {
		if sourced.Document.Kind != ir.SchemaKindGeneral {
			return docs, nil
		}
		names[i] = sourced.Document.Name
		general[i] = sourced.Document
	}
	service, err := lower.Service(names, service)
	if err != nil {
		return nil, fmt.Errorf("%w (service, --service)", err)
	}
	tables, err := lower.Documents(general, service, lower.RegistryValues(reg))
	if err != nil {
		return nil, err
	}
	out := make([]loader.SourcedDocument, len(docs))
	for i, sourced := range docs {
		out[i] = loader.SourcedDocument{Source: sourced.Source, Document: tables[i]}
	}
	return out, nil
}

// hasDatabase reports whether a schema of kind has a database: whether
// its kind's pipeline runs the sql generator.
func hasDatabase(reg *registry.Registry, kind string) bool {
	return slices.ContainsFunc(reg.Pipeline(kind), func(gen registry.GeneratorSpec) bool { return gen.Name == sqlGenerator })
}

// Model resolves a schema Load read to its model in dialect, applying any
// optional SQL config settings (viewOwner, sourceSchema, search) and
// cross-service dependency schemas provided by env.
func Model(schema *ir.Schema, dialect sqlmigrate.Dialect, env Env) (*sqlmigrate.Model, error) {
	deps, err := env.resolveDependencies()
	if err != nil {
		return nil, err
	}
	cfg := &schemaconfig.SchemaConfig{Name: schema.Name, Kind: schema.Kind}
	return sqlmigrate.BuildModel(schema, generator.SQLOptions(cfg, env.sqlOutputs(), deps, env.Naming), dialect)
}

// Documents reads the sources (Load), prepares Postgres @query declarations
// when env.QueryCheck is configured (refusing Postgres @query declarations
// otherwise), and resolves them to their model in dialect (Model).
func Documents(sources []Source, dialect sqlmigrate.Dialect, env Env) (*ir.Schema, *sqlmigrate.Model, error) {
	deps, err := env.resolveDependencies()
	if err != nil {
		return nil, nil, err
	}
	if len(deps) > 0 {
		env.DependencySchemas = deps
	}
	env = env.forPlan(dialect)
	schema, err := Load(sources, dialect, env)
	if err != nil {
		return nil, nil, err
	}
	if dialect == sqlmigrate.Postgres && len(schema.Queries()) > 0 {
		if env.QueryCheck == nil {
			return nil, nil, fmt.Errorf("%s declares queries (@query), which a Postgres plan prepares on the new model first (D86) and a plan from documents does not: plan the service directory", schema.Name)
		}
		if err := verifyPostgresQueries(schema, deps, env); err != nil {
			return nil, nil, err
		}
	}
	cfg := &schemaconfig.SchemaConfig{Name: schema.Name, Kind: schema.Kind}
	opts := generator.SQLOptions(cfg, env.sqlOutputs(), deps, env.Naming)
	var model *sqlmigrate.Model
	if b := env.besidePlan; b != nil && b.compiled.model != nil {
		model, b.tables, err = sqlmigrate.BuildModelWithBorrowed(schema, opts, dialect)
		if err == nil {
			b.schema = schema
			err = b.compiled.checkBorrowed(schema, model, b.tables)
		}
	} else {
		model, err = sqlmigrate.BuildModel(schema, opts, dialect)
	}
	if err != nil {
		return nil, nil, err
	}
	return schema, model, nil
}

// CheckModel checks that from, the model a database recorded, is a model
// this compiler plans from, of service in dialect.
func CheckModel(from *sqlmigrate.Model, service string, dialect sqlmigrate.Dialect) error {
	switch {
	case from.Version != sqlmigrate.ModelVersion:
		return fmt.Errorf("model version %d; this compiler reads version %d", from.Version, sqlmigrate.ModelVersion)
	case from.Service != service:
		return fmt.Errorf("the model is %s's, not %s's", from.Service, service)
	case from.Dialect != dialect:
		return fmt.Errorf("the model is for %s, not %s", from.Dialect, dialect)
	}
	return nil
}

// ReadModel decodes a model's JSON, as `superschematic-migrate status
// --model` prints it, refusing a member a model does not have.
func ReadModel(data []byte) (*sqlmigrate.Model, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var model sqlmigrate.Model
	if err := decoder.Decode(&model); err != nil {
		return nil, fmt.Errorf("not a model (%w)", err)
	}
	return &model, nil
}

// Plan plans the migration from the model a database recorded, from, to
// the model the documents resolve to; a nil from is an empty database. It
// is a plan with no readers: the documents are one DB service's, and the
// services that read its tables are not among them.
func Plan(sources []Source, from *sqlmigrate.Model, dialect sqlmigrate.Dialect, renames []sqlmigrate.Rename, env Env) (*sqlmigrate.Plan, error) {
	_, planned, err := planDocuments(sources, from, dialect, renames, env)
	return planned, err
}

// planDocuments is Plan with the schema the documents load as.
func planDocuments(sources []Source, from *sqlmigrate.Model, dialect sqlmigrate.Dialect, renames []sqlmigrate.Rename, env Env) (*ir.Schema, *sqlmigrate.Plan, error) {
	env.recorded = from
	schema, to, err := Documents(sources, dialect, env)
	if err != nil {
		return nil, nil, err
	}
	if from != nil {
		if err := CheckModel(from, schema.Name, dialect); err != nil {
			return nil, nil, fmt.Errorf("from: %w", err)
		}
	}
	readers, err := env.resolveReaders()
	if err != nil {
		return nil, nil, err
	}
	var before, after [][]sqlmigrate.Read
	for _, reader := range readers {
		readsFrom, err := sqlmigrate.SourceReads(reader, schema.Name, from)
		if err != nil {
			return nil, nil, fmt.Errorf("reader %s: %w", reader.Name, err)
		}
		readsTo, err := sqlmigrate.SourceReads(reader, schema.Name, to)
		if err != nil {
			return nil, nil, fmt.Errorf("reader %s: %w", reader.Name, err)
		}
		reads := sqlmigrate.MergeReads(readsFrom, readsTo)
		before = append(before, reads)
		after = append(after, reads)
	}
	diffed, err := sqlmigrate.Diff(from, to, sqlmigrate.Options{
		Renames:       renames,
		ReadersBefore: sqlmigrate.MergeReads(before...),
		ReadersAfter:  sqlmigrate.MergeReads(after...),
	})
	if err != nil {
		return nil, nil, err
	}
	return schema, diffed, nil
}

// Layout is the layout document of the tables of a schema Load read, as a
// runtime handler serves them in a database of dialect
// (behaviorlayout.RuntimeOf, D117), with their features
// (rustgen.RuntimeFeaturesOf, #1325), in canonical JSON: what a runtime
// environment records next to the model a publish takes its database to,
// so that no part of it derives the layout again.
func Layout(schema *ir.Schema, dialect sqlmigrate.Dialect, env Env) (json.RawMessage, error) {
	layout, err := behaviorlayout.RuntimeOf(schema, env.registry())
	if err != nil {
		return nil, err
	}
	features, err := rustgen.RuntimeFeaturesOf(schema, dialect == sqlmigrate.SQLite)
	if err != nil {
		return nil, err
	}
	if features != nil {
		if layout.Features, err = json.Marshal(features); err != nil {
			return nil, err
		}
	}
	if layout.Borrowed != nil {
		compiled, err := env.compiled(dialect)
		if err != nil {
			return nil, err
		}
		if err := compiled.layBorrowed(layout.Borrowed, schema, dialect, env); err != nil {
			return nil, err
		}
	}
	data, err := json.Marshal(layout)
	if err != nil {
		return nil, err
	}
	return ir.CanonicalJSON(data)
}

// ParseHazardClasses reads hazard class names, or all for every class, in
// the order of sqlmigrate.HazardClasses, each once.
func ParseHazardClasses(values []string) ([]sqlmigrate.HazardClass, error) {
	want := map[sqlmigrate.HazardClass]bool{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "all" {
			for _, class := range sqlmigrate.HazardClasses {
				want[class] = true
			}
			continue
		}
		class := sqlmigrate.HazardClass(value)
		if !slices.Contains(sqlmigrate.HazardClasses, class) {
			names := make([]string, 0, len(sqlmigrate.HazardClasses))
			for _, class := range sqlmigrate.HazardClasses {
				names = append(names, string(class))
			}
			return nil, fmt.Errorf("%q is not a hazard class: want %s, or all", value, strings.Join(names, ", "))
		}
		want[class] = true
	}
	var classes []sqlmigrate.HazardClass
	for _, class := range sqlmigrate.HazardClasses {
		if want[class] {
			classes = append(classes, class)
		}
	}
	return classes, nil
}

// CheckHazardID refuses an id that is not <class>:<subject> of a known
// class, as a plan lists its hazards.
func CheckHazardID(id string) error {
	class, _, ok := strings.Cut(id, ":")
	if !ok || !slices.Contains(sqlmigrate.HazardClasses, sqlmigrate.HazardClass(class)) {
		return fmt.Errorf("%q is not a hazard id: want <class>:<subject>, as the plan lists it", id)
	}
	return nil
}

// registry returns the env's registry, or the core's for its naming.
func (env Env) registry() *registry.Registry {
	if env.Registry != nil {
		return env.Registry
	}
	return generator.CoreRegistry(env.Naming.OrDefault())
}

// sqlOutputs converts env.SQL into registry.Outputs for generator.SQLOptions.
func (env Env) sqlOutputs() *registry.Outputs {
	if env.SQL == nil {
		return &registry.Outputs{}
	}
	return &registry.Outputs{
		SQL: &registry.SQLOutputConfig{
			ViewOwner:                env.SQL.ViewOwner,
			ViewOwners:               env.SQL.ViewOwners,
			SourceSchema:             env.SQL.SourceSchema,
			Search:                   env.SQL.Search,
			BehaviorWake:             env.SQL.BehaviorWake,
			RowRuleViews:             env.SQL.RowRuleViews,
			DefaultRowRulePermission: env.SQL.DefaultRowRulePermission,
		},
	}
}

func (env Env) hasDependency(name string) bool {
	if env.DependencySchemas != nil && env.DependencySchemas[name] != nil {
		return true
	}
	_, ok := env.Dependencies[name]
	return ok
}

func depServiceName(pkg string, n naming.Naming) string {
	prefix := n.OrDefault().NpmServicePackagePrefix()
	if rest, ok := strings.CutPrefix(pkg, prefix); ok && rest != "" {
		return rest
	}
	return ""
}

func schemaDeclares(schema *ir.Schema, name string) bool {
	if schema == nil {
		return false
	}
	if _, ok := schema.Types[name]; ok {
		return true
	}
	if _, ok := schema.Enums[name]; ok {
		return true
	}
	if _, ok := schema.Unions[name]; ok {
		return true
	}
	if _, ok := schema.Scalars[name]; ok {
		return true
	}
	return false
}

// resolveDependencies loads every cross-service dependency schema named by
// env.DependencySchemas and env.Dependencies. DependencySchemas entries take
// precedence over Dependencies entries of the same name.
func (env Env) resolveDependencies() (map[string]*ir.Schema, error) {
	if len(env.DependencySchemas) == 0 && len(env.Dependencies) == 0 {
		return nil, nil
	}
	reg := env.registry()
	resolved := make(map[string]*ir.Schema, len(env.DependencySchemas)+len(env.Dependencies))
	for _, name := range slices.Sorted(maps.Keys(env.DependencySchemas)) {
		if schema := env.DependencySchemas[name]; schema != nil {
			resolved[name] = schema
		}
	}
	visiting := map[string]bool{}
	var loadDep func(name string) (*ir.Schema, error)
	loadDep = func(name string) (*ir.Schema, error) {
		if schema, ok := resolved[name]; ok {
			return schema, nil
		}
		if visiting[name] {
			return nil, fmt.Errorf("dependency %s: cyclic dependency", name)
		}
		depSources, ok := env.Dependencies[name]
		if !ok || len(depSources) == 0 {
			return nil, fmt.Errorf("dependency %s: no schema documents", name)
		}
		visiting[name] = true
		defer delete(visiting, name)

		docs := make([]loader.SourcedDocument, 0, len(depSources))
		nestedDeps := map[string]*ir.Schema{}
		for _, source := range depSources {
			doc, err := jsonreader.ReadWith(source.Data, source.Name, reg)
			if err != nil {
				return nil, fmt.Errorf("dependency %s: not a schema document: %w", name, err)
			}
			if doc.Name == "" || doc.Kind == "" {
				return nil, fmt.Errorf("dependency %s: %s: the document names no service (name) or no kind (kind)", name, source.Name)
			}
			if doc.Name != name {
				return nil, fmt.Errorf("dependency %s: %s is a document of %s, not %s", name, source.Name, doc.Name, name)
			}
			for _, imp := range doc.Imports {
				nestedName := depServiceName(imp.Package, env.Naming)
				if nestedName == "" || !env.hasDependency(nestedName) {
					return nil, fmt.Errorf("dependency %s: %s imports %s from %s, which is not provided in dependencies", name, source.Name, strings.Join(imp.Types, ", "), imp.Package)
				}
				nestedSchema, err := loadDep(nestedName)
				if err != nil {
					return nil, err
				}
				for _, typeName := range imp.Types {
					if !schemaDeclares(nestedSchema, typeName) {
						return nil, fmt.Errorf("dependency %s: %s: imported type %s is not declared by dependency service %s", name, source.Name, typeName, nestedName)
					}
				}
				nestedDeps[nestedName] = nestedSchema
			}
			docs = append(docs, loader.SourcedDocument{Source: source.Name, Document: doc})
		}
		opts := []loader.Option{loader.WithRegistry(reg), loader.WithNaming(env.Naming), loader.WithUncheckedFormulas()}
		if len(nestedDeps) > 0 {
			opts = append(opts, loader.WithDependencies(nestedDeps))
		}
		schema, err := loader.LoadDocuments(docs, opts...)
		if err != nil {
			return nil, fmt.Errorf("dependency %s: %w", name, err)
		}
		resolved[name] = schema
		return schema, nil
	}
	for _, name := range slices.Sorted(maps.Keys(env.Dependencies)) {
		if _, err := loadDep(name); err != nil {
			return nil, err
		}
	}
	return resolved, nil
}

// resolveReaders loads reader services from env.ReaderSchemas and env.Readers,
// checking that every reader is a kind that may hold @source views (API or
// General in the core).
func (env Env) resolveReaders() ([]*ir.Schema, error) {
	if len(env.ReaderSchemas) == 0 && len(env.Readers) == 0 {
		return nil, nil
	}
	reg := env.registry()
	var out []*ir.Schema
	checkKind := func(schema *ir.Schema) error {
		kind, ok := reg.Kind(string(schema.Kind))
		if !ok || kind.SourceProjectionRole == "" {
			return fmt.Errorf("reader %s is of kind %s; a reader is an API or General service", schema.Name, schema.Kind)
		}
		return nil
	}
	for _, schema := range env.ReaderSchemas {
		if schema == nil {
			continue
		}
		if err := checkKind(schema); err != nil {
			return nil, err
		}
		out = append(out, schema)
	}
	for i, readerSources := range env.Readers {
		if len(readerSources) == 0 {
			return nil, fmt.Errorf("readers[%d]: no schema documents", i)
		}
		docs := make([]loader.SourcedDocument, 0, len(readerSources))
		for _, source := range readerSources {
			doc, err := jsonreader.ReadWith(source.Data, source.Name, reg)
			if err != nil {
				return nil, fmt.Errorf("readers[%d]: not a schema document: %w", i, err)
			}
			if doc.Name == "" || doc.Kind == "" {
				return nil, fmt.Errorf("readers[%d]: %s: the document names no service (name) or no kind (kind)", i, source.Name)
			}
			docs = append(docs, loader.SourcedDocument{Source: source.Name, Document: doc})
		}
		schema, err := loader.LoadDocuments(docs, loader.WithRegistry(reg), loader.WithNaming(env.Naming))
		if err != nil {
			return nil, fmt.Errorf("readers[%d]: %w", i, err)
		}
		if err := checkKind(schema); err != nil {
			return nil, err
		}
		out = append(out, schema)
	}
	return out, nil
}

// verifyPostgresQueries prepares schema's @query statements on Postgres
// against its generated create.sql (D86).
func verifyPostgresQueries(schema *ir.Schema, deps map[string]*ir.Schema, env Env) error {
	createSQL, err := postgresCreateSQL(schema, deps, env)
	if err != nil {
		return err
	}
	queries, err := sqlutil.QueriesOf(schema, nil)
	if err != nil {
		return err
	}
	if len(queries) == 0 {
		return nil
	}
	ctx := env.QueryCheck.Context
	if ctx == nil {
		ctx = context.Background()
	}
	var problems []string
	if env.QueryCheck.Describe != nil {
		result, err := env.QueryCheck.Describe(ctx, queryverify.DocumentOf(createSQL, queries))
		if err != nil {
			return err
		}
		if result == nil {
			return errors.New("query describe returned a nil result")
		}
		_, problems = queryverify.Judge(queries, result)
	} else {
		runner := env.QueryCheck.Runner
		if runner == "" {
			path, err := migraterunner.Find("it prepares the queries on Postgres")
			if err != nil {
				return err
			}
			runner = path
		}
		url := env.QueryCheck.DatabaseURL
		if url == "" {
			url = os.Getenv(queriesDatabaseEnv)
		}
		image := env.QueryCheck.Image
		if image == "" {
			image = local.DefaultPostgresImage
			if queryverify.NeedsVectors(schema) {
				image = local.DefaultVectorPostgresImage
			}
		}
		_, problems, err = queryverify.Verify(ctx, queryverify.Options{
			Schema:      schema,
			CreateSQL:   createSQL,
			DatabaseURL: url,
			Image:       image,
			Runner:      runner,
			Log:         env.QueryCheck.Log,
		})
		if err != nil {
			return err
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("the queries of %s do not hold against its model:\n  %s", schema.Name, strings.Join(problems, "\n  "))
	}
	return nil
}

func postgresCreateSQL(schema *ir.Schema, deps map[string]*ir.Schema, env Env) (string, error) {
	cfg := &schemaconfig.SchemaConfig{Name: schema.Name, Kind: schema.Kind}
	output, err := sqlgen.Generate(schema, generator.SQLOptions(cfg, env.sqlOutputs(), deps, env.Naming))
	if err != nil {
		return "", fmt.Errorf("sql for %s: %w", schema.Name, err)
	}
	if output == nil {
		return "", nil
	}
	dir, err := os.MkdirTemp("", "superschematic-create-sql-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if err := sqlgen.WriteDDL(output, dir); err != nil {
		return "", err
	}
	data, err := os.ReadFile(filepath.Join(dir, "create.sql"))
	if err != nil {
		return "", err
	}
	return string(data), nil
}
