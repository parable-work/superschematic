// Package loader is superschematic's frontend, the format-dispatching
// service loader: it reads one schema service directory
// (schema.config.{ts,json,yaml} plus src/*.schema.{ts,json,yaml}) through
// the per-format frontends, merges the per-file results into a single Schema
// IR through a registry the caller assembled, and runs the format-agnostic
// validation pass on the assembled schema. Extension modules use it to test
// their kinds and decorators against real fixtures. NewDeclarationProgram
// gives an extension or tool the TypeScript compiler the frontend uses, over
// in-memory declaration files, to evaluate types the schema walker does not.
// The per-format frontends and the checks stay in internal/loader's
// subpackages.
//
// Design: docs/extension-model.md sections 6 and 10.
package loader

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/access"
	"github.com/parable-work/superschematic/internal/loader/accessgrantsops"
	"github.com/parable-work/superschematic/internal/loader/agents"
	"github.com/parable-work/superschematic/internal/loader/audit"
	"github.com/parable-work/superschematic/internal/loader/batchops"
	"github.com/parable-work/superschematic/internal/loader/behaviorfields"
	"github.com/parable-work/superschematic/internal/loader/behaviorops"
	"github.com/parable-work/superschematic/internal/loader/bundles"
	"github.com/parable-work/superschematic/internal/loader/conversations"
	"github.com/parable-work/superschematic/internal/loader/erasure"
	"github.com/parable-work/superschematic/internal/loader/erasureops"
	"github.com/parable-work/superschematic/internal/loader/graphops"
	"github.com/parable-work/superschematic/internal/loader/idempotency"
	"github.com/parable-work/superschematic/internal/loader/identity"
	"github.com/parable-work/superschematic/internal/loader/importops"
	"github.com/parable-work/superschematic/internal/loader/imports"
	"github.com/parable-work/superschematic/internal/loader/jsonreader"
	"github.com/parable-work/superschematic/internal/loader/linkaccess"
	"github.com/parable-work/superschematic/internal/loader/mcpevents"
	"github.com/parable-work/superschematic/internal/loader/mcptasks"
	"github.com/parable-work/superschematic/internal/loader/moderation"
	"github.com/parable-work/superschematic/internal/loader/moderationops"
	"github.com/parable-work/superschematic/internal/loader/notifications"
	"github.com/parable-work/superschematic/internal/loader/richtext"
	"github.com/parable-work/superschematic/internal/loader/rowfeatureops"
	"github.com/parable-work/superschematic/internal/loader/rowrefs"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/loader/schemafile"
	"github.com/parable-work/superschematic/internal/loader/search"
	"github.com/parable-work/superschematic/internal/loader/shareops"
	"github.com/parable-work/superschematic/internal/loader/tenancy"
	"github.com/parable-work/superschematic/internal/loader/triageops"
	"github.com/parable-work/superschematic/internal/loader/tsreader"
	"github.com/parable-work/superschematic/internal/loader/verify"
	"github.com/parable-work/superschematic/internal/loader/versiongraph"
	"github.com/parable-work/superschematic/internal/loader/webhookops"
	"github.com/parable-work/superschematic/internal/loader/yamlreader"
	"github.com/parable-work/superschematic/internal/profile"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// WarningWriter receives the verification pass's warning diagnostics
// (errors fail the load instead). Overridable for tests.
var WarningWriter io.Writer = os.Stderr

// languagePrimitiveNames are the host-language primitives usable directly as
// field types; they resolve without a scalar or type definition.
var languagePrimitiveNames = []string{"string", "number", "boolean"}

// LoadService loads one service directory and returns the v2 Schema IR.
//
// Format dispatch is by file extension: *.schema.ts files go through the
// TypeScript frontend (one Corsa program per service), *.schema.json through
// the JSON reader, and *.schema.yaml / *.schema.yml through the YAML reader.
// One format per service is the convention, but formats can coexist; JSON
// and YAML definitions can reference TypeScript-defined types within the
// service, not the other way around (the TypeScript compiler cannot see
// data-form definitions).
func LoadService(servicePath string, opts ...Option) (*ir.Schema, error) {
	schema, _, err := LoadServiceWithConfig(servicePath, opts...)
	return schema, err
}

// Option adjusts one load. Options carry environment context the service
// directory itself cannot know (e.g. the discovered schema catalog).
type Option func(*loadOptions)

type loadOptions struct {
	profile        *profile.Profiler
	tsProgramCache *tsreader.ProgramCache
	schemaCatalog  map[string]registry.SchemaCatalogEntry
	naming         naming.Naming
	registry       *registry.Registry
	loadDependency func(name string) (*ir.Schema, error)
	// authDBRead marks the load of an authDb for another schema's route
	// sets, which reads no authDb of its own: an authDb is a DB schema,
	// and one that is not fails its reader without a chain of loads.
	authDBRead bool
	// reading names the services whose loads are reading this one as a
	// dependency whose type a RefersTo names, outermost first, so a cycle
	// of such reads is refused instead of read again without end.
	reading []string
	// runModule runs a sidecar document's module (registry.LoadContext's
	// RunModule); nil runs it with the document harness.
	runModule ModuleRunner
	// warn receives the verification pass's warnings (WithWarnings); nil
	// prints them to WarningWriter.
	warn func(*verify.Diagnostic)
	// dialects are the SQL dialects LoadDocuments checks a DB schema's
	// documents for (WithDialects), as a service load reads them from its
	// config's outputs.sql.dialects.
	dialects []string
	// dependencies are pre-loaded dependency schemas supplied to LoadDocuments
	// (WithDependencies), keyed by service name.
	dependencies map[string]*ir.Schema
	// sidecars are sidecar documents supplied to LoadDocuments (WithSidecars),
	// keyed by registered document name.
	sidecars map[string]json.RawMessage
	// compositeDefaults are platform default JSON values supplied to
	// LoadDocuments (WithCompositeDefaults), keyed by target type name.
	compositeDefaults map[string]json.RawMessage
	// search options forwarded to verify.Input for LoadDocuments
	// (WithSearchOptions).
	searchFoldsDiacritics  bool
	searchEnvironment      bool
	searchEnvironmentIndex bool
	// searchIndexTable is the search index's table (WithSearchIndexTable).
	searchIndexTable string
	// formulaSources is which check the sources of the schema's formulas
	// get.
	formulaSources formulaSources
}

// WithDialects names the SQL dialects LoadDocuments checks a database's
// documents for, which a service load reads from its config's
// outputs.sql.dialects instead: a document has no config, so the caller
// says the dialect of the database it plans (D117). Without the option the
// dialects' rules are unchecked, as for an engine's document.
func WithDialects(dialects ...string) Option {
	return func(o *loadOptions) {
		o.dialects = dialects
	}
}

// WithDependencies supplies resolved dependency schemas keyed by service name
// to LoadDocuments, enabling cross-service import checks, external enum
// default validation, and reference resolution without a service directory.
func WithDependencies(deps map[string]*ir.Schema) Option {
	return func(o *loadOptions) {
		o.dependencies = deps
	}
}

// WithSidecars supplies registered sidecar documents keyed by document name
// to LoadDocuments, validated and stored into ir.Schema.Documents as
// loadDocuments reads sidecar files from a service directory.
func WithSidecars(docs map[string]json.RawMessage) Option {
	return func(o *loadOptions) {
		o.sidecars = docs
	}
}

// WithCompositeDefaults supplies platform default JSON values keyed by target
// type name to LoadDocuments, validated and stored into
// ir.Schema.CompositeDefaults as *.platform-default.json sidecars provide in
// a service directory.
func WithCompositeDefaults(defaults map[string]json.RawMessage) Option {
	return func(o *loadOptions) {
		o.compositeDefaults = defaults
	}
}

// WithSearchOptions supplies outputs.sql.search flags to LoadDocuments,
// matching what LoadServiceWithConfig reads from schema.config.
func WithSearchOptions(foldDiacritics, environment, environmentIndex bool) Option {
	return func(o *loadOptions) {
		o.searchFoldsDiacritics = foldDiacritics
		o.searchEnvironment = environment
		o.searchEnvironmentIndex = environmentIndex
	}
}

// WithSearchIndexTable names the table of the search index LoadDocuments
// adds, for a schema whose database another service has an
// ir.SearchIndexTable in (#1325). An empty name keeps that one.
func WithSearchIndexTable(table string) Option {
	return func(o *loadOptions) { o.searchIndexTable = table }
}

// ModuleRunner runs the TypeScript module file of the service at
// servicePath, a sidecar document's, and returns its default export as JSON
// with the files it imported: executor.RunDocument, or what a caller
// recorded of it (D47, amended).
type ModuleRunner func(servicePath, file string) (json.RawMessage, []string, error)

// WithModuleRunner runs each sidecar document's module with run in place
// of the document harness: `stack prepare` records what the harness
// returns, and a stack command given its directory replays it without
// starting Bun.
func WithModuleRunner(run ModuleRunner) Option {
	return func(o *loadOptions) {
		o.runModule = run
	}
}

// WithWarnings hands each warning the verification pass finds to warn
// instead of printing it to [WarningWriter]: `check` reports them with the
// errors, by file and line.
func WithWarnings(warn func(*verify.Diagnostic)) Option {
	return func(o *loadOptions) {
		o.warn = warn
	}
}

// WithNaming supplies the superschematic.toml naming; the verification pass
// uses its npm scope to tell service imports from third-party ones. Without
// the option the defaults apply.
func WithNaming(n naming.Naming) Option {
	return func(o *loadOptions) {
		o.naming = n
	}
}

// WithRegistry supplies the registry the frontends consult: the schema kinds
// and their rules, the decorators (core and extension), the extension and
// document names the data forms may carry. The CLI passes the one registry
// it also hands the generators. Without the option the loader builds a core
// registry from the naming: today's kinds and decorators, nothing more.
func WithRegistry(reg *registry.Registry) Option {
	return func(o *loadOptions) {
		o.registry = reg
	}
}

// registry returns the configured registry or the core fallback.
func (o *loadOptions) registryOrCore() *registry.Registry {
	if o.registry == nil {
		o.registry = registry.New(o.naming.OrDefault())
	}
	return o.registry
}

// WithDependencyLoader supplies how the load reads another service by
// name: the schema its config's authDb names, which an API's user model
// route sets (@userSessions, @userAdministration) read their users from
// (D50). The build commands pass the loader their generators use, so a
// build reads each service once. Without the option the loader reads the
// service of that name beside this one, the layout every build command
// reads, and only for an API with a route set.
func WithDependencyLoader(load func(name string) (*ir.Schema, error)) Option {
	return func(o *loadOptions) {
		o.loadDependency = load
	}
}

// WithProfiler enables phase timing for a load.
func WithProfiler(prof *profile.Profiler) Option {
	return func(o *loadOptions) {
		o.profile = prof
	}
}

// WithSchemaCatalog supplies the discovered schema set (name -> kind/authDb)
// so entity schema references in deploy documents resolve against real
// schemas. Identity resolution only -- the catalog
// adds no build-order edges. Without the option the resolution check is
// skipped (single-schema builds); build-all always supplies it, so CI
// enforces.
func WithSchemaCatalog(catalog map[string]registry.SchemaCatalogEntry) Option {
	return func(o *loadOptions) {
		o.schemaCatalog = catalog
	}
}

// WithTSProgramCache enables the build-all shared TypeScript program. Build
// the cache over every service HasTSFrontend reports; a service it does not
// cover loads through its own program.
func WithTSProgramCache(cache *tsreader.ProgramCache) Option {
	return func(o *loadOptions) {
		o.tsProgramCache = cache
	}
}

// LoadServiceWithConfig is LoadService plus the service configuration; the
// generators need the config's outputs block and service metadata.
func LoadServiceWithConfig(servicePath string, opts ...Option) (*ir.Schema, *schemaconfig.SchemaConfig, error) {
	var o loadOptions
	for _, opt := range opts {
		opt(&o)
	}
	reg := o.registryOrCore()
	if info, err := os.Stat(servicePath); err != nil || !info.IsDir() {
		return nil, nil, fmt.Errorf("service directory not found: %s", servicePath)
	}

	var dataFiles, tsFiles []string
	if err := o.profile.Measure("loader.classify", func() error {
		var err error
		dataFiles, tsFiles, err = classifySchemaFiles(servicePath)
		return err
	}); err != nil {
		return nil, nil, err
	}
	var schema *ir.Schema
	var cfg *schemaconfig.SchemaConfig
	var vin verify.Input
	ts, err := runsTSFrontend(servicePath, tsFiles)
	if err != nil {
		return nil, nil, err
	}
	if ts {
		// The TypeScript frontend owns its program, config read, walk, and
		// validation; cross-service imports land in schema.Imports.
		var tsInput *verify.Input
		if err := o.profile.Measure("loader.tsreader", func() error {
			var err error
			schema, cfg, tsInput, err = tsreader.LoadServiceWithConfig(
				servicePath,
				tsreader.WithProfiler(o.profile),
				tsreader.WithProgramCache(o.tsProgramCache),
				tsreader.WithRegistry(reg),
			)
			return err
		}); err != nil {
			return nil, nil, err
		}
		if err := refuseEngineOutputs(cfg); err != nil {
			return nil, nil, err
		}
		vin = *tsInput
		vin.Naming = o.naming
		vin.Registry = reg
		vin.Dialects = sqlDialects(cfg)
		vin.SearchFoldsDiacritics = searchFoldsDiacritics(cfg)
		vin.SQLEncryption = sqlEncryption(cfg)
		vin.SearchEnvironment = searchEnvironment(cfg)
		vin.SearchEnvironmentIndex = searchEnvironmentIndex(cfg)
		vin.GoServer = goServer(cfg)
		vin.TypeScriptServer = typeScriptServer(cfg)
		vin.MCPServer = mcpServer(cfg)
		vin.MCPInstructions = mcpInstructions(cfg)
		vin.TypesLanguages = typesLanguages(cfg)
		vin.RustOutput = rustOutput(cfg)

		if len(dataFiles) == 0 {
			if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
				return nil, nil, err
			}
			if err := validateHydrated(schema); err != nil {
				return nil, nil, err
			}
			if err := o.profile.Measure("loader.composite-defaults", func() error {
				return loadCompositeDefaults(servicePath, schema, vin.ExternalEnums)
			}); err != nil {
				return nil, nil, err
			}
			if err := o.profile.Measure("loader.default-values", func() error {
				return validateDefaultValues(schema, vin.ExternalEnums)
			}); err != nil {
				return nil, nil, err
			}
			if err := loadDocuments(servicePath, schema, cfg, &o, reg); err != nil {
				return nil, nil, err
			}
			authDB, err := o.authDBFor(servicePath, schema, reg)
			if err != nil {
				return nil, nil, err
			}
			vin.AuthDB = authDB
			if vin.Database, err = o.databaseFor(servicePath, schema, authDB, reg); err != nil {
				return nil, nil, err
			}
			vin.DatabaseDialects = databaseDialects(servicePath, schema, vin.Database, vin.TypeScriptServer, reg)
			vin.DatabaseQueryTables = databaseQueryTables(servicePath, schema, vin.Database)
			if vin.DependencySchemas, err = o.referenceDependenciesFor(servicePath, schema, vin.Dependencies, reg); err != nil {
				return nil, nil, err
			}
			mergeDependencyExternalUnions(&vin)
			var verified *ir.Schema
			err = o.profile.Measure("loader.verify", func() error {
				var err error
				verified, err = o.runVerify(schema, vin)
				return err
			})
			if err == nil {
				err = loadProviders(servicePath, verified, cfg)
			}
			return verified, cfg, err
		}
	} else {
		if err := o.profile.Measure("loader.read-config", func() error {
			var err error
			cfg, err = schemaconfig.ReadFile(servicePath, reg)
			return err
		}); err != nil {
			return nil, nil, err
		}
		if err := refuseEngineOutputs(cfg); err != nil {
			return nil, nil, err
		}
		schema = cfg.NewSchema()
		vin.Dependencies = make(map[string]ir.SchemaKind, len(cfg.Dependencies))
		for _, dep := range cfg.Dependencies {
			vin.Dependencies[dep.Name] = dep.Kind
		}
		vin.Naming = o.naming
		vin.Registry = reg
		vin.Dialects = sqlDialects(cfg)
		vin.SearchFoldsDiacritics = searchFoldsDiacritics(cfg)
		vin.SQLEncryption = sqlEncryption(cfg)
		vin.SearchEnvironment = searchEnvironment(cfg)
		vin.SearchEnvironmentIndex = searchEnvironmentIndex(cfg)
		vin.GoServer = goServer(cfg)
		vin.TypeScriptServer = typeScriptServer(cfg)
		vin.MCPServer = mcpServer(cfg)
		vin.MCPInstructions = mcpInstructions(cfg)
		vin.RustOutput = rustOutput(cfg)
	}

	var errs []error
	if err := o.profile.Measure("loader.data-merge", func() error {
		for _, rel := range dataFiles {
			abs := filepath.Join(servicePath, filepath.FromSlash(rel))
			var doc *schemafile.Document
			var err error
			if strings.HasSuffix(rel, ".schema.json") {
				doc, err = jsonreader.ReadFileWith(abs, rel, reg)
			} else {
				doc, err = yamlreader.ReadFileWith(abs, rel, reg)
			}
			if err != nil {
				errs = append(errs, err)
				continue
			}
			// The data formats carry no per-statement locations; import sites
			// anchor at the declaring file.
			for _, imp := range doc.Imports {
				vin.ImportSites = append(vin.ImportSites, verify.ImportSite{Package: imp.Package, File: rel})
			}
			vin.CapabilityUses = append(vin.CapabilityUses, documentCapabilityUses(doc, rel, reg)...)
			errs = append(errs, schemafile.MergeWith(doc, schema, rel, reg)...)
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	if len(errs) > 0 {
		return nil, nil, errors.Join(errs...)
	}
	if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
		return nil, nil, err
	}
	if err := o.profile.Measure("loader.external-enums", func() error {
		resolved, err := o.externalEnumsFor(servicePath, schema, vin.Dependencies, reg)
		if err != nil {
			return err
		}
		if len(resolved) == 0 {
			return nil
		}
		if vin.ExternalEnums == nil {
			vin.ExternalEnums = resolved
			return nil
		}
		for _, name := range slices.Sorted(maps.Keys(resolved)) {
			enum := resolved[name]
			if existing, exists := vin.ExternalEnums[name]; exists {
				if existing.Owner != enum.Owner {
					return fmt.Errorf("%s: external enum %q is declared by both %s and %s; dependency enum names must be unique", schema.Name, name, existing.Owner, enum.Owner)
				}
				continue
			}
			vin.ExternalEnums[name] = enum
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	if err := o.profile.Measure("loader.composite-defaults", func() error {
		return loadCompositeDefaults(servicePath, schema, vin.ExternalEnums)
	}); err != nil {
		return nil, nil, err
	}

	// The data formats have no compiler-resolved import system: symbols
	// named by the imports blocks are the known externals for validation.
	externals := schemafile.ImportedTypeNames(schema)
	for _, name := range languagePrimitiveNames {
		externals[name] = true
	}
	if err := o.profile.Measure("loader.validate-ir", func() error {
		if validationErrs := schema.Validate(ir.WithKnownExternals(externals)); len(validationErrs) > 0 {
			for _, e := range validationErrs {
				errs = append(errs, fmt.Errorf("%s: %s", schema.Name, e.Error()))
			}
		}
		if err := validateHydrated(schema); err != nil {
			errs = append(errs, err)
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}
	if len(errs) > 0 {
		return nil, nil, errors.Join(errs...)
	}
	// After the IR checks, so a default of a type the schema does not
	// resolve is reported as that, not as a bad default.
	if err := o.profile.Measure("loader.default-values", func() error {
		return validateDefaultValues(schema, vin.ExternalEnums)
	}); err != nil {
		return nil, nil, err
	}

	if err := loadDocuments(servicePath, schema, cfg, &o, reg); err != nil {
		return nil, nil, err
	}
	authDB, err := o.authDBFor(servicePath, schema, reg)
	if err != nil {
		return nil, nil, err
	}
	vin.AuthDB = authDB
	if vin.Database, err = o.databaseFor(servicePath, schema, authDB, reg); err != nil {
		return nil, nil, err
	}
	vin.DatabaseDialects = databaseDialects(servicePath, schema, vin.Database, vin.TypeScriptServer, reg)
	vin.DatabaseQueryTables = databaseQueryTables(servicePath, schema, vin.Database)
	if vin.DependencySchemas, err = o.referenceDependenciesFor(servicePath, schema, vin.Dependencies, reg); err != nil {
		return nil, nil, err
	}

	var verified *ir.Schema
	err = o.profile.Measure("loader.verify", func() error {
		var err error
		verified, err = o.runVerify(schema, vin)
		return err
	})
	if err == nil {
		err = loadProviders(servicePath, verified, cfg)
	}
	return verified, cfg, err
}

// authDBFor reads the schema the config's authDb names, which an API's
// user model route sets read their users from (D50): through the
// dependency loader (WithDependencyLoader), or as the service of that name
// beside this one. It also reads it for an API with an @envVars field that
// takes the name of its identity config field, which the field is when the
// authDb has a User table (verify.TakesIdentityConfigField). It reads
// nothing for any other schema, one that is not an API, one whose config
// names no authDb, or the load of an authDb itself; the verification pass
// refuses the ones that need it.
func (o *loadOptions) authDBFor(servicePath string, schema *ir.Schema, reg *registry.Registry) (*ir.Schema, error) {
	if o.authDBRead || schema.Kind != ir.SchemaKindAPI || schema.AuthDB == "" || schema.AuthDB == schema.Name {
		return nil, nil
	}
	declared := false
	for _, set := range schema.OperationSets {
		declared = declared || set.IsIdentityRoutes()
	}
	reads := "whose User table the user model's routes read"
	if !declared {
		if !verify.TakesIdentityConfigField(schema) {
			return nil, nil
		}
		reads = "whose User table decides whether an @envVars field collides with " + ir.IdentityConfigField(schema.Name) + ", the identity config field"
	}
	load := o.loadDependency
	if load == nil {
		load = func(name string) (*ir.Schema, error) {
			return LoadService(filepath.Join(servicePath, "..", name),
				WithRegistry(reg), WithNaming(o.naming), WithProfiler(o.profile),
				WithSchemaCatalog(o.schemaCatalog), WithTSProgramCache(o.tsProgramCache), WithModuleRunner(o.runModule),
				WithUncheckedFormulas(),
				func(nested *loadOptions) { nested.authDBRead = true })
		}
	}
	authDB, err := load(schema.AuthDB)
	if err != nil {
		return nil, fmt.Errorf("%s: reading the authDb %s, %s: %w", schema.Name, schema.AuthDB, reads, err)
	}
	return authDB, nil
}

// databaseFor reads the API's database (ir.Schema.Database), whose tables
// its @behaviorOperations sets and @behaviorWorker classes name (D103),
// its @tableOperation operations read and write (D106), whose version
// graphs its @graphOperations sets serve (D138), whose @queue classes its
// @worker classes handle (D53), and whose Derived tables its @deriver
// classes fill (D146):
// authDB when the database is the authDb and it is read already, else
// through the dependency loader (WithDependencyLoader) or as the service
// of that name beside this one. For non-behavior workers and derivers,
// standalone loads without WithDependencyLoader read the sibling directory
// only when it exists. It reads nothing for a schema with no such
// set, worker, deriver or operation, one that is not an API, one that
// connects to no one database, or the load of a database itself; the
// verification pass refuses the ones that need it.
func (o *loadOptions) databaseFor(servicePath string, schema, authDB *ir.Schema, reg *registry.Registry) (*ir.Schema, error) {
	if o.authDBRead || schema.Kind != ir.SchemaKindAPI {
		return nil, nil
	}
	required := false
	why := ""
	for _, worker := range schema.Workers {
		if worker == nil {
			continue
		}
		if worker.BehaviorWorker != nil {
			why = "whose tables its @behaviorWorker classes name"
			required = true
		} else if why == "" {
			why = "whose queues its @worker classes handle"
		}
	}
	if len(schema.Derivers) > 0 && why == "" {
		why = "whose Derived tables its @deriver classes fill"
	}
	if schema.HasMCPTaskOperations() && why == "" {
		why = "whose @mcpTasks tables its task-enabled MCP tools store state in"
		required = true
	}
	if schema.HasMCPEventOperations() && why == "" {
		why = "whose @event and @mcpEvents tables its MCP events read from"
		required = true
	}
	for _, set := range schema.OperationSets {
		if set.IsBehaviorOperations() {
			why = "whose tables its @behaviorOperations sets name"
			required = true
		}
		if set.IsGraphOperations() {
			why = "whose version graphs its @graphOperations sets serve"
			required = true
		}
		if set.IsRowFeatureOperations() {
			why = "whose tables' references and files its @rowFeatureOperations sets serve"
			required = true
		}
		if set.IsTriageOperations() {
			why = "whose inbound path's triage its @triageOperations set serves"
			required = true
		}
		if set.IsAccessGrantsOperations() {
			why = "whose active grants its @accessGrantsOperations set lists"
			required = true
		}
		if set.IsShareLinkOperations() {
			why = "whose tables' share links its @shareLinkOperations sets serve"
			required = true
		}
		if set.IsInvitationOperations() {
			why = "whose tables' invitations its @invitationOperations sets serve"
			required = true
		}
		if set.IsErasureOperations() {
			why = "whose @erasureRoot tables its @erasureOperations sets erase"
			required = true
		}
		if set.IsModerationOperations() {
			why = "whose reportable tables and moderation tables its @moderationOperations set serves"
			required = true
		}
		if set.IsWebhookEndpointOperations() {
			why = "whose webhook subscriptions keep the endpoints its @webhookEndpointOperations set serves"
			required = true
		}
	}
	if len(schema.Importers()) > 0 {
		why = "whose tables its @importer classes write"
		required = true
	}
	if schema.HasTableOperations() {
		why = "whose tables its @tableOperation operations read and write"
		required = true
	}
	if schema.HasSubscribableOperations() {
		why = "whose tables its @subscribable operations watch"
		required = true
	}
	if len(schema.IdempotentOperations()) > 0 {
		why = "which keeps the keys of its @idempotent operations"
		required = true
	}
	if schema.Tenancy != nil && why == "" {
		why = "whose @tenant table its tenancy configuration reads"
		required = true
	}
	if why == "" {
		return nil, nil
	}
	db, _, ok := schema.Database()
	if !ok || db == schema.Name {
		return nil, nil
	}
	if db == schema.AuthDB && authDB != nil {
		return authDB, nil
	}
	load := o.loadDependency
	if load == nil {
		if !required {
			sibling := filepath.Join(servicePath, "..", db)
			if info, err := os.Stat(sibling); err != nil || !info.IsDir() {
				return nil, nil
			}
		}
		load = func(name string) (*ir.Schema, error) {
			return LoadService(filepath.Join(servicePath, "..", name),
				WithRegistry(reg), WithNaming(o.naming), WithProfiler(o.profile),
				WithSchemaCatalog(o.schemaCatalog), WithTSProgramCache(o.tsProgramCache), WithModuleRunner(o.runModule),
				WithUncheckedFormulas(),
				func(nested *loadOptions) { nested.authDBRead = true })
		}
	}
	database, err := load(db)
	if err != nil {
		return nil, fmt.Errorf("%s: reading the database %s, %s: %w", schema.Name, db, why, err)
	}
	return database, nil
}

// externalEnumsFor resolves enums imported from declared dependencies for
// data-format (JSON/YAML) schemas, mirroring the TypeScript reader's
// ExternalEnums map so @stateMachine, defaults, and seed rows can use
// imported enums in JSON and YAML schemas alike (D118). Unlike
// referenceDependenciesFor, it runs for any kind that may reference another
// service's types (including DB and General), skipping kinds whose imports
// are sibling sentinels (Stack, Tasks). When no WithDependencyLoader is set
// and a sibling directory does not exist on disk, that dependency is skipped
// cleanly so standalone single-directory data-format loads continue to work.
func (o *loadOptions) externalEnumsFor(servicePath string, schema *ir.Schema, dependencies map[string]ir.SchemaKind, reg *registry.Registry) (map[string]*ir.EnumDef, error) {
	if len(schema.Imports) == 0 || len(dependencies) == 0 {
		return nil, nil
	}
	kind, ok := reg.Kind(string(schema.Kind))
	if !ok || kind.ImportsSiblingSentinels {
		return nil, nil
	}

	// Only load dependencies whose imported symbols are actually referenced in
	// positions where the loader or verifier inspects an external enum
	// (@stateMachine fields, default values, @seedRoles/@seedRows, composite
	// defaults, variant union discriminators, or FilterBy fields). Plain field
	// references to imported object types (such as a fixture declaring a
	// dependency whose directory is absent) never trigger a dependency read.
	referenced := map[string]bool{}
	fieldByName := func(td *ir.TypeDef, name string) *ir.FieldDef {
		if td == nil {
			return nil
		}
		for _, f := range td.Fields {
			if f != nil && f.Name == name {
				return f
			}
		}
		return nil
	}
	mark := func(name string) {
		if name != "" {
			referenced[name] = true
		}
	}
	hasCompositeDefaults := false
	if files, err := compositeDefaultFiles(servicePath); err == nil && len(files) > 0 {
		hasCompositeDefaults = true
	}
	for _, types := range []map[string]*ir.TypeDef{schema.Types, schema.Inputs} {
		for _, td := range types {
			if td == nil {
				continue
			}
			for _, sm := range td.StateMachines {
				if sm == nil {
					continue
				}
				if f := fieldByName(td, sm.Field); f != nil {
					mark(f.TypeRef.Name)
				}
			}
			for _, f := range td.Fields {
				if f == nil {
					continue
				}
				if f.Default != nil {
					mark(f.TypeRef.Name)
				}
				for _, arg := range f.Arguments {
					if arg != nil && arg.Default != nil {
						mark(arg.TypeRef.Name)
					}
				}
				if u := schema.Unions[f.TypeRef.Name]; u != nil && u.IsVariant() {
					if disc := fieldByName(td, u.By); disc != nil {
						mark(disc.TypeRef.Name)
					}
				}
				if hasCompositeDefaults {
					mark(f.TypeRef.Name)
				}
			}
			if len(td.SeedRoles) > 0 {
				if f := fieldByName(td, ir.IdentityRoleNameField); f != nil {
					mark(f.TypeRef.Name)
				}
			}
			if td.SeedRows != nil {
				for _, row := range td.SeedRows.Rows {
					for col := range row {
						if f := fieldByName(td, col); f != nil {
							mark(f.TypeRef.Name)
						}
					}
				}
			}
		}
	}
	for _, set := range schema.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op == nil {
				continue
			}
			for _, arg := range op.Arguments {
				if arg != nil && arg.Default != nil {
					mark(arg.TypeRef.Name)
				}
			}
			if op.Filter != nil {
				if item := schema.Types[op.TypeRef.Name]; item != nil {
					for _, ff := range op.Filter.Fields {
						if ff == nil {
							continue
						}
						if f := fieldByName(item, ff.Name); f != nil {
							mark(f.TypeRef.Name)
						}
					}
				}
			}
		}
	}

	type depImport struct {
		name    string
		pkg     string
		symbols []string
	}
	byName := map[string]*depImport{}
	var names []string
	for _, imp := range schema.Imports {
		if len(imp.Types) == 0 {
			continue
		}
		name := imp.Package
		if i := strings.LastIndex(name, "/"); i >= 0 {
			name = name[i+1:]
		}
		depKind, declared := dependencies[name]
		if name == schema.Name || !declared || !kind.MayReference(string(depKind)) {
			continue
		}
		for _, sym := range imp.Types {
			if !referenced[sym] || schema.Enums[sym] != nil || schema.Types[sym] != nil || schema.Unions[sym] != nil || schema.Scalars[sym] != nil {
				continue
			}
			entry := byName[name]
			if entry == nil {
				entry = &depImport{name: name, pkg: imp.Package}
				byName[name] = entry
				names = append(names, name)
			}
			if !slices.Contains(entry.symbols, sym) {
				entry.symbols = append(entry.symbols, sym)
			}
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	sort.Strings(names)

	reading := append(slices.Clone(o.reading), schema.Name)
	var load func(name string) (*ir.Schema, bool, error)
	if o.loadDependency != nil {
		load = func(name string) (*ir.Schema, bool, error) {
			dep, err := o.loadDependency(name)
			if err != nil {
				return nil, false, err
			}
			return dep, dep != nil, nil
		}
	} else {
		load = func(name string) (*ir.Schema, bool, error) {
			depDir := filepath.Join(servicePath, "..", name)
			info, err := os.Stat(depDir)
			if err != nil {
				if os.IsNotExist(err) {
					return nil, false, nil
				}
				return nil, false, err
			}
			if !info.IsDir() {
				return nil, false, nil
			}
			dep, err := LoadService(depDir,
				WithRegistry(reg), WithNaming(o.naming), WithProfiler(o.profile),
				WithSchemaCatalog(o.schemaCatalog), WithTSProgramCache(o.tsProgramCache), WithModuleRunner(o.runModule),
				WithUncheckedFormulas(),
				func(nested *loadOptions) {
					nested.authDBRead = true
					nested.reading = reading
				})
			if err != nil {
				return nil, false, err
			}
			return dep, dep != nil, nil
		}
	}

	out := map[string]*ir.EnumDef{}
	for _, name := range names {
		if slices.Contains(reading, name) {
			return nil, fmt.Errorf("%s: reading the dependency %s for imported enums: %s is already being read (%s), a cycle", schema.Name, name, name, strings.Join(append(reading, name), " -> "))
		}
		dep, ok, err := load(name)
		if err != nil {
			return nil, fmt.Errorf("%s: reading the dependency %s for imported enums: %w", schema.Name, name, err)
		}
		if !ok {
			continue
		}
		entry := byName[name]
		for _, sym := range entry.symbols {
			if schema.Enums[sym] != nil {
				continue
			}
			enum := dep.Enums[sym]
			if enum == nil {
				continue
			}
			if existing, exists := out[sym]; exists {
				if existing.Owner != entry.pkg {
					return nil, fmt.Errorf("%s: external enum %q is declared by both %s and %s; dependency enum names must be unique", schema.Name, sym, existing.Owner, entry.pkg)
				}
				continue
			}
			copied := *enum
			copied.Values = slices.Clone(enum.Values)
			copied.Owner = entry.pkg
			out[sym] = &copied
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// referenceDependenciesFor reads the dependencies whose types the API's
// references name (D61), and whose types its sorted operations list (D60,
// amended): a RefersTo whose target, or a SortBy operation whose item,
// the schema does not declare and one of its imports lists, from the
// service that import names, through the dependency loader
// (WithDependencyLoader) or as the service of that name beside this one.
// It reads nothing for any other schema, and no service the config does
// not declare as a dependency of a kind the API may reference types from
// (an API's, say): the verification pass refuses that import, and
// ResolveReference a target found in neither. A service already being
// read for this load's chain of references is refused, so a cycle of them
// is an error, not an endless read.
func (o *loadOptions) referenceDependenciesFor(servicePath string, schema *ir.Schema, dependencies map[string]ir.SchemaKind, reg *registry.Registry) (map[string]*ir.Schema, error) {
	if schema.Kind != ir.SchemaKindAPI && schema.Kind != ir.SchemaKindMemoryStore {
		return nil, nil
	}
	kind, _ := reg.Kind(string(schema.Kind))
	var names []string
	// why says what each service is read for, by the first type that names it.
	why := map[string]string{}
	need := func(target, reason string) {
		if schema.Types[target] != nil || schema.Enums[target] != nil || schema.Unions[target] != nil || schema.Scalars[target] != nil {
			return
		}
		for _, imp := range schema.Imports {
			if !slices.Contains(imp.Types, target) {
				continue
			}
			name := imp.Package
			if i := strings.LastIndex(name, "/"); i >= 0 {
				name = name[i+1:]
			}
			depKind, declared := dependencies[name]
			if name == schema.Name || !declared || !kind.MayReference(string(depKind)) || slices.Contains(names, name) {
				continue
			}
			names = append(names, name)
			why[name] = reason
		}
	}
	for _, held := range ir.ReferencesOf(schema) {
		need(held.Ref.Type, "whose type a RefersTo names")
	}
	// A memory store's payloads and the enums of its parts (D75).
	for _, decl := range schema.MemoryStoreDeclarations {
		if decl == nil {
			continue
		}
		if decl.Payload != nil {
			need(decl.Payload.Name, "whose type a channel carries")
		}
		for _, part := range decl.Parts {
			need(part.Type.Name, "whose type a part of a memory store's declaration names")
		}
	}
	for _, set := range schema.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if ir.SortArgument(op) != nil {
				need(op.TypeRef.Name, "whose type a SortBy sorts")
			}
			if op != nil && op.Filter != nil {
				need(op.TypeRef.Name, "whose type a FilterBy filters")
			}
		}
	}
	// The blocks a RichText field may hold are the database's classes: the
	// ones it names, or its column's (#1348).
	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		td := schema.Types[name]
		if td == nil || schema.Kind != ir.SchemaKindAPI {
			continue
		}
		for _, fd := range td.Fields {
			if fd == nil || fd.RichText == nil {
				continue
			}
			const reason = "whose blocks a RichText field may hold"
			for _, block := range fd.RichText.Blocks {
				need(block, reason)
			}
			if td.Source == nil || fd.Virtual {
				continue
			}
			if i := strings.LastIndex(td.Source.Target, "."); i >= 0 {
				service := td.Source.Target[:i]
				if _, declared := dependencies[service]; declared && service != schema.Name && !slices.Contains(names, service) {
					names = append(names, service)
					why[service] = reason
				}
			}
		}
	}
	// When an API declares tenancy and depends on multiple DB services (so
	// schema.Database() does not select a single DB), load its DB dependencies
	// so verify.checkTenancy can locate the @tenant table.
	if schema.Kind == ir.SchemaKindAPI && schema.Tenancy != nil {
		if _, _, singleDB := schema.Database(); !singleDB {
			for _, dep := range schema.Dependencies {
				if dep.Kind == ir.SchemaKindDB && dep.Name != schema.Name && !slices.Contains(names, dep.Name) {
					names = append(names, dep.Name)
					why[dep.Name] = "whose @tenant table its tenancy configuration reads"
				}
			}
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	reading := append(slices.Clone(o.reading), schema.Name)
	load := o.loadDependency
	if load == nil {
		load = func(name string) (*ir.Schema, error) {
			return LoadService(filepath.Join(servicePath, "..", name),
				WithRegistry(reg), WithNaming(o.naming), WithProfiler(o.profile),
				WithSchemaCatalog(o.schemaCatalog), WithTSProgramCache(o.tsProgramCache), WithModuleRunner(o.runModule),
				WithUncheckedFormulas(),
				func(nested *loadOptions) {
					nested.authDBRead = true
					nested.reading = reading
				})
		}
	}
	sort.Strings(names)
	deps := make(map[string]*ir.Schema, len(names))
	for _, name := range names {
		if slices.Contains(reading, name) {
			return nil, fmt.Errorf("%s: reading the dependency %s, %s: %s is already being read for its references (%s), a cycle", schema.Name, name, why[name], name, strings.Join(append(reading, name), " -> "))
		}
		dep, err := load(name)
		if err != nil {
			return nil, fmt.Errorf("%s: reading the dependency %s, %s: %w", schema.Name, name, why[name], err)
		}
		deps[name] = dep
	}
	return deps, nil
}

// runVerify executes the format-agnostic verification pass on the assembled
// schema: warnings go to WithWarnings's function or print to
// [WarningWriter], errors fail the load. A class of a DB schema with no key
// that only @jsonField fields, and other such classes, hold is a JSON
// shape, not a table (inferJSONShapes). Each @stateMachine's transitions
// are put in the order of its enum's members first (D118,
// orderStateMachines). The fields the sound uses of its tables' behaviors
// own join their tables first (behaviorfields.ExpandFields), so the
// behaviors' own checks (verify.CheckBehaviors) read each table's fields
// from a model an index on an owned field does not refuse; once those
// checks hold what the rest relies on, the uses' sub-tables and queues
// join the schema before the pass (D103, behaviorfields.Expand), so an
// index, a uniqueness, a display field, a projection's column and
// @enqueueOnChange may name an owned field as they name the table's own.
// When the checks fail, the pass reports them among its findings, over the
// schema as written but for the owned fields, so a reference to one is not
// reported beside the check that failed. The API's
// @behaviorOperations sets are filled from its database the same way
// (D103, behaviorops.Expand), once their checks pass
// (verify.CheckBehaviorOperations), and its @behaviorWorker classes are
// given their table's deadline queue (behaviorops.ExpandWorkers), once
// theirs do (verify.CheckBehaviorWorkers). A refusal of any of these
// checks fails the load even when the pass finds nothing, so no schema
// loads with an expansion left out. A schema that
// verifies has the sources its formulas give type-checked (#1314,
// checkFormulaSources), its version graphs expanded into ordinary types,
// the tables its User and UserRole traits own added and its user model
// route sets filled from its authDb (D50), any scalar only the generated
// fields use is hydrated from the registry, and the services its stack
// declarations name join its references (D41).
func (o *loadOptions) runVerify(schema *ir.Schema, vin verify.Input) (*ir.Schema, error) {
	reg := vin.Registry
	if reg == nil {
		reg = registry.New(vin.Naming.OrDefault())
	}
	// A schema that uses what the registry's capability profile prohibits
	// fails on that, before anything is inferred or expanded from the
	// prohibited construct.
	if err := verify.CheckCapabilityProfile(schema, vin).Err(); err != nil {
		return nil, err
	}
	// A class with no key that only @jsonField fields hold is a JSON
	// shape, not a table, before anything models the tables.
	inferJSONShapes(schema)
	// A @block class is a JSON shape too, and each RichText field learns
	// what its blocks hold, before anything models the tables (#1348). The
	// checks read what the schema wrote, so they run first.
	if err := verify.CheckRichText(schema, vin).Err(); err != nil {
		return nil, err
	}
	if err := richtext.Expand(schema, vin.DependencySchemas); err != nil {
		return nil, err
	}
	// A @stateMachine's transitions take the order of its enum's members
	// (D118), so the pass and the generators read one order from every
	// form.
	orderStateMachines(schema, vin.ExternalEnums)
	// A table's bundles join it as their parts, ordinary uses, before
	// anything reads its uses (D103's step 5), so every check, expansion
	// and generator below meets the parts alone.
	if err := bundles.Expand(schema, reg); err != nil {
		return nil, err
	}
	// A config member that reads a value of a field and names a to-one
	// relation by its name reads its key (#1129): either form is the same
	// IR before anything checks or reads the configs.
	behaviorfields.NameRelationKeys(schema)
	// A @source view of another service's table reads the fields its
	// behaviors own as the table's own (D103).
	behaviorfields.ExpandExternal(vin.ExternalTypes, reg)
	// A @source view of another service's @audience table reads its
	// audience columns as the table's own (D156), and a @source view of a
	// @teamMembers class reads its team relation (#809).
	access.ExpandExternal(vin.ExternalTypes, vin.Database, vin.AuthDB)
	tenancy.ExpandExternal(vin.ExternalTypes, vin.Database, vin.AuthDB)
	audit.ExpandExternal(vin.ExternalTypes, vin.Database, vin.AuthDB)
	notifications.ExpandExternal(vin.ExternalTypes)
	moderation.ExpandExternal(vin.ExternalTypes)
	agents.ExpandExternal(vin.ExternalTypes)
	mcptasks.ExpandExternal(vin.ExternalTypes)
	mcpevents.ExpandExternal(vin.ExternalTypes)
	imports.ExpandExternal(vin.ExternalTypes)
	erasure.ExpandExternal(vin.ExternalTypes)
	// The table that keeps idempotency keys gets its key and columns
	// before the pass, which checks it as any other table (D140).
	keyScalars, err := idempotency.Expand(schema)
	if err != nil {
		return nil, err
	}
	if len(keyScalars) > 0 {
		if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
			return nil, err
		}
	}
	// The fields the sound uses own join their tables before the
	// behaviors' checks, which read each table's fields from its table
	// model: an index or unique key that names one (a Numbering's number)
	// would otherwise leave the table with no model, and a config that
	// names a field of it would read as naming none. The checks then see
	// the tables the pass below sees, and when they fail, the pass does not
	// add, to a config the build refuses, a finding for each index or
	// trigger that names an owned field.
	if owned := behaviorfields.ExpandFields(schema, reg); len(owned) > 0 {
		if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
			return nil, err
		}
	}
	// An expansion its checks refused is left out, and the pass below
	// reports why; should it find nothing, the checks' refusal fails the
	// load, so no schema loads with its behaviors' tables or operations
	// left out.
	var refused []error
	if err := verify.CheckBehaviors(schema, vin).Err(); err != nil {
		refused = append(refused, err)
	} else {
		// Expand keeps the fields ExpandFields added, and adds the rest.
		owned, err := behaviorfields.Expand(schema, reg)
		if err != nil {
			return nil, err
		}
		// The pass reads the owned fields' scalars as it reads the
		// table's own.
		if len(owned) > 0 {
			if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
				return nil, err
			}
		}
	}
	// The operations of a table's behaviors join their @behaviorOperations
	// sets before the pass (D103), once those sets' checks hold what the
	// expansion relies on, so each meets every check an authored
	// operation meets.
	if err := verify.CheckBehaviorOperations(schema, vin).Err(); err != nil {
		refused = append(refused, err)
	} else {
		added, err := behaviorops.Expand(schema, vin.Database, reg)
		if err != nil {
			return nil, err
		}
		if len(added) > 0 {
			if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
				return nil, err
			}
		}
	}
	// A POST @tableOperation that creates a row of a table whose behaviors
	// declare create parameters (Recurrence, Dependencies, #729) gets an
	// optional behaviors member on its body view, typed by
	// <Type>CreateBehaviors, before the pass, so every check, OpenAPI, the
	// SDKs and the servers read it as any other input member.
	if err := verify.CheckTableCreateBehaviors(schema, vin).Err(); err != nil {
		refused = append(refused, err)
	} else {
		added, err := behaviorops.ExpandCreateBehaviors(schema, vin.Database, reg)
		if err != nil {
			return nil, err
		}
		if len(added) > 0 {
			if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
				return nil, err
			}
		}
	}
	// The operations of a version graph join their @graphOperations sets
	// the same way (D138), with the types they take and return.
	if err := verify.CheckGraphOperations(schema, vin).Err(); err != nil {
		refused = append(refused, err)
	} else {
		added, err := graphops.Expand(schema, vin.Database, reg)
		if err != nil {
			return nil, err
		}
		if len(added) > 0 {
			if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
				return nil, err
			}
		}
	}
	// A table's references and files join their @rowFeatureOperations
	// sets the same way (#723), with the types they take and return.
	if err := verify.CheckRowFeatureOperations(schema, vin).Err(); err != nil {
		refused = append(refused, err)
	} else {
		added, err := rowfeatureops.Expand(schema, vin.Database, reg)
		if err != nil {
			return nil, err
		}
		if len(added) > 0 {
			if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
				return nil, err
			}
		}
	}
	// The inbound path's triage joins its @triageOperations set the same
	// way (#746), with the types it takes and returns.
	if err := verify.CheckTriageOperations(schema, vin).Err(); err != nil {
		refused = append(refused, err)
	} else {
		added, err := triageops.Expand(schema, vin.Database, reg)
		if err != nil {
			return nil, err
		}
		if len(added) > 0 {
			if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
				return nil, err
			}
		}
	}
	// The active grants join their @accessGrantsOperations set the same
	// way (#735), with the type they list.
	if err := verify.CheckAccessGrantsOperations(schema, vin).Err(); err != nil {
		refused = append(refused, err)
	} else {
		added, err := accessgrantsops.Expand(schema, vin.Database, reg)
		if err != nil {
			return nil, err
		}
		if len(added) > 0 {
			if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
				return nil, err
			}
		}
	}
	// A table's share links and its invitations join their
	// @shareLinkOperations and @invitationOperations sets the same way
	// (#1360), with the types they take and return.
	if err := verify.CheckShareOperations(schema, vin).Err(); err != nil {
		refused = append(refused, err)
	} else {
		added, err := shareops.Expand(schema, vin.Database, reg)
		if err != nil {
			return nil, err
		}
		if len(added) > 0 {
			if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
				return nil, err
			}
		}
	}
	// Cross-store erasure routes join their @erasureOperations sets (#926).
	if err := verify.CheckErasureOperations(schema, vin).Err(); err != nil {
		refused = append(refused, err)
	} else {
		added, err := erasureops.Expand(schema, vin.Database, reg)
		if err != nil {
			return nil, err
		}
		if len(added) > 0 {
			if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
				return nil, err
			}
		}
	}
	// Moderation routes (@moderationOperations, #931) expand before the pass
	// so OpenAPI and every SDK see them as ordinary operations.
	if err := verify.CheckModerationOperations(schema, vin).Err(); err != nil {
		refused = append(refused, err)
	} else {
		added, err := moderationops.Expand(schema, vin.Database, reg)
		if err != nil {
			return nil, err
		}
		if len(added) > 0 {
			if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
				return nil, err
			}
		}
	}
	// The routes of the webhook endpoints join their
	// @webhookEndpointOperations set the same way (#821), with the types they
	// take and answer.
	if err := verify.CheckWebhookEndpointOperations(schema, vin).Err(); err != nil {
		refused = append(refused, err)
	} else if added := webhookops.Expand(schema, vin.Database); len(added) > 0 {
		if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
			return nil, err
		}
	}
	// The routes of an @importer class (#820) join it with the types they take
	// and answer with, before the export its lines' list declares. The data
	// formats have no types of another service, and the views the routes
	// answer with are of tables their document need not import.
	if vin.ExternalTypes == nil && len(schema.Importers()) > 0 {
		vin.ExternalTypes = map[string]*ir.TypeDef{}
	}
	if err := verify.CheckImporters(schema, vin).Err(); err != nil {
		refused = append(refused, err)
	} else if added := importops.Expand(schema, vin.Database, vin.ExternalTypes, reg); len(added) > 0 {
		if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
			return nil, err
		}
	}
	// A batch of an update, a delete or a behavior's operation (#819) and
	// an export of a list (#820) join the set that declares them, once the
	// behavior sets hold theirs, so each meets every check an authored
	// operation meets.
	if err := verify.CheckBatchOperations(schema, vin).Err(); err != nil {
		refused = append(refused, err)
	} else if added := batchops.Expand(schema, vin.Database); len(added) > 0 {
		if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
			return nil, err
		}
	}
	// A @behaviorWorker runs its table's behavior queues, which the
	// database's load added (D103): it becomes an ordinary worker of those
	// queues before the pass, once its checks hold that they are there,
	// and the API gains the types of the events it hands to the project's
	// Workers methods (D104).
	if err := verify.CheckBehaviorWorkers(schema, vin).Err(); err != nil {
		refused = append(refused, err)
	} else {
		added, err := behaviorops.ExpandWorkers(schema, vin.Database, reg)
		if err != nil {
			return nil, err
		}
		if len(added) > 0 {
			if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
				return nil, err
			}
		}
	}
	// Per-record access (D156): an @audience table's columns and the access
	// tables' fields join the schema before the pass, so it reads them as
	// the table's own.
	if added := access.Expand(schema); len(added) > 0 {
		if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
			return nil, err
		}
	}
	// Outside parties and inbound messages (D157): the fields of the
	// conversations' classes and the run requests queue join the schema
	// before the references and attachments expansion, so a messages class
	// may hold references and files.
	if added := conversations.Expand(schema); len(added) > 0 {
		if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
			return nil, err
		}
	}
	// References and attachments (D154): the sub-tables of a @references
	// or an @attachments table, and the fields of the queues they name,
	// join the schema before the pass, so it reads them as its own.
	if added := rowrefs.Expand(schema); len(added) > 0 {
		if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
			return nil, err
		}
	}
	// Events, notifications and channels (D153): the fields of the
	// notifier's classes and the channel identities join the schema before
	// the pass, so it reads them as its own.
	if added := notifications.Expand(schema, notifications.Options{EncryptFields: vin.SQLEncryption}); len(added) > 0 {
		if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
			return nil, err
		}
	}
	// Moderation structural tables (#931): reports, restrictions, audit, and
	// escalations queue join the schema before the pass.
	if added := moderation.Expand(schema); len(added) > 0 {
		if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
			return nil, err
		}
	}
	// Agent orchestration (D158): the fields of each @agents class's part
	// that the class does not declare join it before the pass, so it reads
	// them as its own.
	if added := agents.Expand(schema); len(added) > 0 {
		if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
			return nil, err
		}
	}
	// MCP Tasks (SEP-2663) and MCP Events (SEP-3415): fill @mcpTasks and
	// @mcpEvents DB backing tables and queues before verification.
	if added := mcptasks.Expand(schema); len(added) > 0 {
		if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
			return nil, err
		}
	}
	if added := mcpevents.Expand(schema); len(added) > 0 {
		if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
			return nil, err
		}
	}
	// Declared importers (#820): the fields of a database's @imports classes
	// join them before the pass, so it reads them as their own.
	if added := imports.Expand(schema); len(added) > 0 {
		if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
			return nil, err
		}
	}
	// Search across tables (D155): the database's search index and the
	// fields of the queues @searchable names join the schema before the
	// pass, so it reads them as its own.
	if added := search.Expand(schema, search.Options{FoldDiacritics: vin.SearchFoldsDiacritics, Environment: vin.SearchEnvironment, EnvironmentIndex: vin.SearchEnvironmentIndex, Table: vin.SearchIndexTable}); len(added) > 0 {
		if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
			return nil, err
		}
	}
	// Cross-store erasure (#926): fill @erasure("requests"|"manifests"|
	// "servingLeases"|"work") before tenancy and verification.
	if added := erasure.Expand(schema); len(added) > 0 {
		if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
			return nil, err
		}
	}
	// Row-level multi-tenancy (#923): apply defaultScoped, fill
	// @tenantMembers, and propagate TenantScoped to companion and feature
	// tables before verification.
	if added := tenancy.Expand(schema); len(added) > 0 {
		if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
			return nil, err
		}
	}
	// Tamper-evident audit chains and decision receipts (#925): add chain
	// columns/indexes (defaulting scopeField to tenantId on @tenantScoped
	// tables) and auto-fill empty decision receipt tables before verification.
	if added := audit.Expand(schema); len(added) > 0 {
		if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
			return nil, err
		}
	}
	// A type has the checks of the class it extends, and a view or input
	// those of its table whose fields it holds.
	verify.InheritChecks(schema, vin)
	res := verify.Run(schema, vin)
	for _, warning := range res.Warnings {
		if o.warn != nil {
			o.warn(warning)
			continue
		}
		_, _ = fmt.Fprintf(WarningWriter, "warning: %s\n", warning.Error())
	}
	if err := res.Err(); err != nil {
		return nil, err
	}
	if len(refused) > 0 {
		return nil, refused[0]
	}
	if err := o.checkFormulaSources(schema, vin); err != nil {
		return nil, err
	}
	// After the pass, which holds each sink of a behavior worker to the
	// schema: what each resolves to joins the worker's events, for the
	// generators to read (#1096).
	if err := behaviorops.BindEventSinks(schema, vin.Database); err != nil {
		return nil, err
	}
	// After the pass, which holds each field a seed row names to the
	// table's, the fields the expansions filled among them (#625).
	if err := validateSeedRowValues(schema, vin.ExternalEnums); err != nil {
		return nil, err
	}
	added := versiongraph.Expand(schema)
	added = append(added, identity.Expand(schema, identity.Options{ExternalUsers: reg.ExternalUsers(), DirectoryUsers: reg.DirectoryUsers()})...)
	tenancy.ExpandPostVerify(schema)
	if err := erasure.BuildGraphs(schema); err != nil {
		return nil, err
	}
	added = append(added, identity.ExpandRoutes(schema, vin.AuthDB, vin.Naming.OrDefault().IdentityPermissionPrefix)...)
	if len(added) > 0 {
		if err := hydrateScalarsFromRegistry(schema, reg.Scalars()); err != nil {
			return nil, err
		}
	}
	// Which operations a share link alone may reach (#1360), once every set
	// holds its operations and the pass filled what each does to its table.
	linkaccess.Expand(schema, vin.Database, reg)
	// Every MemoryStore schema holds the core's reserved declarations, the
	// shared rate limit's (D75).
	schema.AddReservedMemoryStoreDeclarations()
	// The data forms write a stack's declarations as typed fields, which
	// the TypeScript form's handle recording never sees.
	for _, ref := range ir.StackReferences(schema) {
		schema.AddReference(ref)
	}
	return schema, nil
}

// HydrateScalars fills every ScalarDef schema holds from catalog, as a
// load does (hydrateScalarsFromRegistry). The scalar catalog tool reads the
// builtin scalars through it, so what it records of each one is what a
// compiled schema's ScalarDef of it gives.
func HydrateScalars(schema *ir.Schema, catalog registry.ScalarCatalog) error {
	return hydrateScalarsFromRegistry(schema, catalog)
}

// hydrateScalarsFromRegistry fills every ScalarDef the schema references
// from the scalar catalog: description, primitive, constraints, case and
// reserved words, custom hooks, upload metadata (from an UploadCatalog) and the per-language type
// mappings. A name the catalog does not know is an error when the schema
// declares nothing about it beyond its identity (a TypeScript brand or a
// bare data-form entry, which can only have meant a catalog scalar); a
// data-form scalar that carries its own constraints is left as written.
func hydrateScalarsFromRegistry(schema *ir.Schema, catalog registry.ScalarCatalog) error {
	if schema == nil {
		return nil
	}
	names := slices.Sorted(maps.Keys(schema.Scalars))
	uploads, declaresUploads := catalog.(registry.UploadCatalog)
	var unknown []string
	for _, name := range names {
		scalar := schema.Scalars[name]
		if scalar == nil {
			continue
		}
		metadata, ok := catalog.Scalar(scalar.Name)
		if !ok {
			if isCatalogReference(scalar) {
				unknown = append(unknown, scalar.Name)
			}
			continue
		}

		scalar.Description = metadata.Description
		scalar.LanguagePrimitive, _ = ir.CatalogLanguagePrimitive(metadata.Primitive)
		scalar.Primitive = metadata.Primitive
		scalar.MaxLength = metadata.MaxLength
		scalar.MinLength = metadata.MinLength
		scalar.Maximum = metadata.Maximum
		scalar.Minimum = metadata.Minimum
		scalar.Pattern = metadata.Pattern
		scalar.Format = metadata.Format
		// The catalog's declarations replace any a data form wrote, so a
		// schema cannot declare a catalog scalar case-insensitive that the
		// scalar package does not (D50's login rule reads it).
		scalar.CaseInsensitive = metadata.CaseInsensitive
		scalar.ReservedWords = nil
		if len(metadata.ReservedWords) > 0 {
			scalar.ReservedWords = append([]string(nil), metadata.ReservedWords...)
		}
		scalar.ReservedWordsCaseInsensitive = metadata.ReservedWordsCaseInsensitive
		scalar.ReservedWordsMatchPartial = metadata.ReservedWordsMatchPartial
		scalar.HasCustomNormalize = metadata.HasCustomNormalize
		scalar.HasCustomParse = metadata.HasCustomParse
		scalar.HasCustomValidate = metadata.HasCustomValidate
		// The scalar package's row has no upload fields; a catalog that
		// declares upload scalars carries them beside it.
		if declaresUploads {
			if upload, ok := uploads.Upload(scalar.Name); ok {
				scalar.FileUpload = &upload.FileUpload
				scalar.ImageConstraints = upload.ImageConstraints
			}
		}

		if metadata.SQLType == "" && metadata.JSONSchemaType == "" && metadata.Symbol == "" {
			continue
		}
		if scalar.TypeMappings == nil {
			scalar.TypeMappings = make(map[string]string, 6)
		}
		if metadata.Symbol != "" {
			scalar.TypeMappings["go"] = metadata.Symbol
		}
		// The catalog declares each scalar's TypeScript, Python and Rust
		// types; the generators read them as the per-language mappings.
		if metadata.TypeScriptType != "" {
			scalar.TypeMappings["typescript"] = metadata.TypeScriptType
		}
		if metadata.PythonType != "" {
			scalar.TypeMappings["python"] = metadata.PythonType
		}
		if isRustTypeExpression(metadata.RustType) {
			scalar.TypeMappings["rust"] = metadata.RustType
		}
		if metadata.SQLType != "" {
			scalar.TypeMappings["sql"] = metadata.SQLType
		}
		if metadata.JSONSchemaType != "" {
			scalar.TypeMappings["json_schema"] = metadata.JSONSchemaType
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("unknown scalar %s: not in the scalar registry (%d scalars registered); the schema names it without defining it, so it must come from a registered scalar package or extension", strings.Join(unknown, ", "), len(catalog.Names()))
	}
	return nil
}

// validateHydrated runs the IR checks that read hydrated scalar metadata
// (ir.Schema.ValidateHydrated). Every form reaches it after
// hydrateScalarsFromRegistry, so a scalar the catalog declares as a file
// upload is one by the time Validate<T, { uploadMaxBytes }> is checked, and
// an object scalar is judged by the json_schema mapping it will carry: a
// catalog reference written by name and the object primitive, such as
// Generic.JSON in the form format --to=json writes, has the catalog's.
func validateHydrated(schema *ir.Schema) error {
	var errs []error
	for _, e := range schema.ValidateHydrated() {
		errs = append(errs, fmt.Errorf("%s: %w", schema.Name, e))
	}
	return errors.Join(errs...)
}

// isCatalogReference reports whether def carries nothing but its identity:
// the shape the TypeScript frontend records for a scalar brand and the
// minimal data-form entry. Such a def can only be hydrated from the catalog.
func isCatalogReference(def *ir.ScalarDef) bool {
	return def.Description == "" && def.Primitive == "" && def.Pattern == "" && def.Format == "" &&
		def.MaxLength == 0 && def.MinLength == 0 && def.Minimum == nil && def.Maximum == nil &&
		len(def.ReservedWords) == 0 && def.Example == "" && def.FileUpload == nil && def.ImageConstraints == nil &&
		!def.HasCustomNormalize && !def.HasCustomValidate && !def.HasCustomParse
}

// isRustTypeExpression reports whether a catalog Rust type can stand where
// a type goes. A row may describe its shape as a declaration instead
// (`struct Point { x: f64, y: f64 }`); rustgen then keeps its own mapping
// for the scalar. Every core row names a type, Geo.Location's struct as
// superscalar::metadata::geo_location::Location.
func isRustTypeExpression(rustType string) bool {
	return rustType != "" && !strings.ContainsAny(rustType, "{};")
}

// classifySchemaFiles walks src/ and returns the JSON/YAML schema files and
// the TypeScript schema files (each sorted, slash-normalized, relative to
// the service directory).
// HasTSFrontend reports whether loading servicePath runs the TypeScript
// frontend: the service has a schema.config.ts or a src/**/*.schema.ts file,
// whatever format its config is in. A shared program (WithTSProgramCache)
// must be built over every such service it serves.
func HasTSFrontend(servicePath string) (bool, error) {
	_, tsFiles, err := classifySchemaFiles(servicePath)
	if err != nil {
		return false, err
	}
	return runsTSFrontend(servicePath, tsFiles)
}

// runsTSFrontend is HasTSFrontend over the service's classified TypeScript
// schema files. It refuses a service with more than one config form
// (schemaconfig.Locate).
func runsTSFrontend(servicePath string, tsFiles []string) (bool, error) {
	_, form, _, err := schemaconfig.Locate(servicePath)
	if err != nil {
		return false, err
	}
	return len(tsFiles) > 0 || form == schemaconfig.FormTS, nil
}

func classifySchemaFiles(servicePath string) (dataFiles, tsFiles []string, err error) {
	srcDir := filepath.Join(servicePath, "src")
	walkErr := filepath.WalkDir(srcDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(servicePath, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		switch {
		case strings.HasSuffix(rel, ".schema.ts"):
			tsFiles = append(tsFiles, rel)
		case strings.HasSuffix(rel, ".schema.json"),
			strings.HasSuffix(rel, ".schema.yaml"),
			strings.HasSuffix(rel, ".schema.yml"):
			dataFiles = append(dataFiles, rel)
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, fs.ErrNotExist) {
		return nil, nil, fmt.Errorf("walking %s: %w", srcDir, walkErr)
	}
	sort.Strings(dataFiles)
	sort.Strings(tsFiles)
	return dataFiles, tsFiles, nil
}

// mergeDependencyExternalUnions adds variant unions declared in already-loaded
// Database and DependencySchemas into vin.ExternalUnions without overwriting
// entries already resolved by the TypeScript reader.
func mergeDependencyExternalUnions(vin *verify.Input) {
	addFrom := func(dep *ir.Schema) {
		if dep == nil || len(dep.Unions) == 0 {
			return
		}
		for name, u := range dep.Unions {
			if u == nil || !u.IsVariant() {
				continue
			}
			if vin.ExternalUnions == nil {
				vin.ExternalUnions = make(map[string]*ir.UnionDef)
			}
			if _, exists := vin.ExternalUnions[name]; !exists {
				vin.ExternalUnions[name] = u
			}
		}
	}
	addFrom(vin.Database)
	depNames := slices.Sorted(maps.Keys(vin.DependencySchemas))
	for _, name := range depNames {
		addFrom(vin.DependencySchemas[name])
	}
}
