// Package verify is the format-agnostic validation pass on the assembled
// Schema IR. It runs after every reader (TypeScript, JSON, YAML), before
// generation, and owns the checks that are properties of the IR rather than
// of any one authoring syntax: schema-kind / import-path compatibility,
// cross-kind type-reference rules, the classes decorator arguments name,
// full @source structural verification, the registry's capability profile,
// trait shape checks, version graph declarations, the one @envVars class
// that is a service's config (D94),
// the User and UserRole traits and the user model's route sets, a table's
// behavior operations (D103), projection view
// declarations, the fields Encrypted<T> stores and the names @table and
// @column give tables and columns (D85), the contexts that
// refuse an array of arrays, the arguments
// that cannot be EncryptedField<T>, the GET and DELETE operations that
// cannot be encrypted, the operations @paginated cannot page, the service
// clauses an operation cannot take,
// @index placement, keys and options, @rawSql's placement and SQL, each type's
// behaviors against their declarations, each type's @display against the
// type and its Workflow, each RefersTo against its target and the
// operation that lists it, each SearchQuery against its operation, each
// SortBy against its page and its item, the kind's own KindSpec.Verify and
// every registered CheckSpec.
//
// The readers stay responsible for syntax-level invariants (wildcard
// imports, decorator argument shapes); this pass is what makes those rules
// hold for every format, including the data forms that have no compiler.
package verify

import (
	"errors"
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/batchops"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Severity classifies a diagnostic.
type Severity string

const (
	// SeverityError marks a diagnostic that fails the build.
	SeverityError Severity = "error"

	// SeverityWarning marks a diagnostic that is reported but does not fail
	// the build (e.g. an omitted @sourceMustProject field).
	SeverityWarning Severity = "warning"
)

// Diagnostic is one verification finding with an optional source location.
type Diagnostic struct {
	// Severity classifies the finding.
	Severity Severity

	// File is the schema source file the finding points at ("" when the
	// finding has no file-level anchor).
	File string

	// Line and Col are the 1-based source location, when known (0 when the
	// finding is file-level or location-free).
	Line int
	Col  int

	// Msg is the human-readable message.
	Msg string

	// Source is the place in a formula's source (#1314) a finding of one
	// is at, which Msg says in words; nil for any other finding.
	Source *SourcePlace
}

// SourcePlace is a place in the source a formula field gives, and what is
// wrong there.
type SourcePlace struct {
	// Type and Field are the table and its formula field.
	Type, Field string

	// Line and Col are 1-based, within the source.
	Line, Col int

	// Msg is what the checker says of the place.
	Msg string
}

// Error formats the diagnostic as file:line:col: message, degrading
// gracefully when location detail is missing.
func (d *Diagnostic) Error() string {
	switch {
	case d.File != "" && d.Line > 0:
		return fmt.Sprintf("%s:%d:%d: %s", d.File, d.Line, d.Col, d.Msg)
	case d.File != "":
		return fmt.Sprintf("%s: %s", d.File, d.Msg)
	}
	return d.Msg
}

// ImportSite is one import occurrence in a schema source file. The readers
// collect sites so kind/import violations carry the import statement's
// source location; the data formats supply file-level locations.
type ImportSite struct {
	// Package is the imported package name (e.g. "@superschematic/db",
	// "@schemas/web-db").
	Package string

	// File is the source file containing the import.
	File string

	// Line and Col are the 1-based location of the import statement (0 when
	// the format cannot provide one).
	Line int
	Col  int
}

// SourceLocation points to a declaration. Lines and columns are one-based.
// A data reader can supply just the file when it has no token positions.
type SourceLocation struct {
	File      string
	Line, Col int
}

// Input is the reader-supplied context the pass needs beyond the schema
// itself. Every field is optional; missing context narrows what the pass
// can check rather than failing it.
type Input struct {
	// Locations maps declaration paths (Type, Type.field, Set, Set.method)
	// to their authored positions. Generated members fall back to the class.
	Locations map[string]SourceLocation

	// Dependencies maps dependency service names to their schema kinds, from
	// the service's schema.config. The cross-kind type-reference rules key
	// off this.
	Dependencies map[string]ir.SchemaKind

	// ImportSites lists every package import occurrence with its location.
	ImportSites []ImportSite

	// CapabilityUses lists every core decorator and type wrapper the
	// sources write, with its location, for the registry's capability
	// profile (checkCapabilityProfile). The readers fill it only when the
	// registry has a profile.
	CapabilityUses []CapabilityUse

	// ExternalTypes maps service-qualified type names (e.g. "web-db.User")
	// to their flattened definitions, for @source targets declared in other
	// services. The TypeScript frontend resolves these through the compiler;
	// the data formats have no resolver, so a cross-service @source target
	// without an entry here is a hard error.
	ExternalTypes map[string]*ir.TypeDef

	// ExternalEnums contains compiler-resolved enum definitions referenced by
	// TypeScript fields. The composite-default validator uses their serialized
	// values without treating dependency enums as local declarations.
	ExternalEnums map[string]*ir.EnumDef

	// ExternalUnions contains compiler-resolved variant union definitions
	// referenced from dependency schemas (D149), so checkVariants verifies
	// dependent fields, operations and views at load time without waiting for
	// code generation.
	ExternalUnions map[string]*ir.UnionDef

	// Dialects are the SQL dialects a DB service's config lists
	// (outputs.sql.dialects), which the loader reads from the config. A
	// fence's checks read them (D119): on SQLite an @optimistic table's
	// bump is an update of its own. Nil when the loader has no config to
	// read them from, which leaves the dialects' rules unchecked.
	Dialects []string

	// SearchFoldsDiacritics is outputs.sql.search.foldDiacritics (#740):
	// the database's search index folds diacritics, which the search
	// expansion reads.
	SearchFoldsDiacritics bool

	// SearchIndexTable is the table of the database's search index where it
	// is not ir.SearchIndexTable (#1325).
	SearchIndexTable string

	// SQLEncryption reports a DB service whose outputs.sql.encryption
	// names its field keys (D85): the notifications expansion seals a push
	// device's token at rest then (#932).
	SQLEncryption bool

	// SearchEnvironment is outputs.sql.search.environment (#740): the
	// database's index rows are copied into its environment's index, and
	// SearchEnvironmentIndex is outputs.sql.search.environmentIndex: the
	// database holds that index. checkSearchEnvironment refuses either on
	// a database that lists SQLite.
	SearchEnvironment, SearchEnvironmentIndex bool

	// GoServer is an API whose server is Go (outputs.api, language GO or
	// unset, with the Go types on), which the loader reads from the config.
	// checkGoFeatures refuses in it, and in its Database, each platform
	// feature the Go server does not serve yet (D180).
	GoServer bool

	// TypeScriptServer is an API whose server is TypeScript (outputs.api
	// enabled, language TYPESCRIPT), which the loader reads from the
	// config. A merge it serves over a sqlite-first database is refused
	// (D147, D182, sqlite_features.go).
	TypeScriptServer bool

	// MCPServer is an API whose enabled server serves MCP (outputs.api.mcp),
	// which the loader reads from the config. @userSessions({ oauth })
	// (#695) needs it in a TypeScript server, whose MCP endpoint the grants
	// sign Claude's connectors in to.
	MCPServer bool

	// MCPInstructions is outputs.api.mcpInstructions: domain guidance returned
	// to MCP clients on initialize, which the loader reads from the config.
	// checkMCPHygiene inspects it for prompt anti-patterns as non-blocking
	// warnings.
	MCPInstructions string

	// DatabaseDialects are the SQL dialects the config of the API's
	// database lists (outputs.sql.dialects), postgres alone when it lists
	// none, which the loader reads from the config of the DB service beside
	// the API's. The first one is the database a TypeScript server opens
	// (D64). Nil when the loader has no such config to read, which leaves
	// the rules over them unchecked.
	DatabaseDialects []string

	// TypesLanguages are the languages whose types a DB service's config
	// enables (outputs.types), sorted, which the loader reads from the
	// config. The features whose SQLite tables only some languages'
	// repositories read on SQLite are held to them (D182,
	// sqlite_features.go). Nil when the loader has no config to read them
	// from, which leaves those rules unchecked.
	TypesLanguages []string

	// RustOutput names the output of the service's config that builds Rust
	// (D181): "outputs.types.rust" for a DB service's Rust types,
	// "outputs.api.language: rust" for an API's Rust server; empty when it
	// builds none, or when the loader has no config to read. The features
	// of D152 to D159 the Rust outputs do not serve yet are refused for it
	// (checkRustFeatures).
	RustOutput string

	// Naming supplies the npm scope that marks an import as a schema
	// service reference. The loader fills it from loader.WithNaming; empty
	// fields fall back to naming.Default().
	Naming naming.Naming

	// Registry supplies the per-kind import and cross-kind reference rules
	// (KindSpec) and the authoring package set. The loader fills it from
	// loader.WithRegistry; nil falls back to a core registry built from
	// Naming.
	Registry *registry.Registry

	// AuthDB is the loaded schema the config's authDb names, which the
	// user model's route sets read their users from (D50), and whose User
	// table gives the API its identity config field (checkDerivedFields).
	// The loader reads it for an API with a @userSessions or
	// @userAdministration set, or with an @envVars field that takes the
	// identity config field's name (TakesIdentityConfigField), and leaves
	// it nil otherwise.
	AuthDB *ir.Schema

	// Database is the loaded schema of the API's database
	// (ir.Schema.Database), which @behaviorOperations sets read their
	// tables from (D103), @tableOperation operations theirs (D106),
	// @worker classes their @queue classes from (D53), and @deriver
	// classes their Derived tables from (D146). The loader reads it for
	// an API with any of those and leaves it nil otherwise.
	Database *ir.Schema

	// DatabaseQueryTables maps declared @query names of Database to the
	// watched DB table schema type names recorded in its queries.lock
	// (#696). Nil when queries.lock is absent or carries no table entries,
	// in which case checkSubscribable derives them from the query's SQL.
	DatabaseQueryTables map[string][]string

	// DependencySchemas holds the loaded schemas of the dependencies whose
	// types a RefersTo names (D61), or a SortBy or FilterBy operation
	// lists (D60, amended; D106), or a MemoryStore schema's payloads and
	// enum parts name (D75), by service name, which ResolveReference reads
	// a target and its options from, and checkSorts and checkFilters an
	// item, when the schema does not declare it. The loader reads a
	// dependency only for a reference or a sorted or filtered list that
	// names a type the schema imports from it, and leaves the map nil
	// otherwise.
	DependencySchemas map[string]*ir.Schema
}

// registry returns in.Registry or the core fallback.
func (in Input) registry() *registry.Registry {
	if in.Registry != nil {
		return in.Registry
	}
	return registry.New(in.Naming)
}

// Result aggregates the diagnostics of one verification run.
type Result struct {
	locations map[string]SourceLocation

	// Errors lists the findings that fail the build.
	Errors []*Diagnostic

	// Warnings lists the findings that are reported without failing the build.
	Warnings []*Diagnostic
}

func newResult(in Input) *Result {
	return &Result{locations: in.Locations}
}

// location falls back through enclosing declarations. In a reader without
// positions the original file or owner is still the best available anchor.
func (r *Result) location(path, fallback string) SourceLocation {
	for path != "" && len(r.locations) > 0 {
		if at, ok := r.locations[path]; ok {
			return at
		}
		i := strings.LastIndexByte(path, '.')
		if i < 0 {
			break
		}
		path = path[:i]
	}
	return SourceLocation{File: fallback}
}

func (r *Result) errorOn(path, file, format string, args ...any) {
	at := r.location(path, file)
	r.errorAt(at.File, at.Line, at.Col, format, args...)
}

func (r *Result) typeError(td *ir.TypeDef, format string, args ...any) {
	r.errorOn(td.Name, td.Owner, format, args...)
}

func (r *Result) fieldError(td *ir.TypeDef, field string, format string, args ...any) {
	r.errorOn(td.Name+"."+field, td.Owner, format, args...)
}

func (r *Result) warnOn(path, file, format string, args ...any) {
	at := r.location(path, file)
	r.Warnings = append(r.Warnings, &Diagnostic{
		Severity: SeverityWarning, File: at.File, Line: at.Line, Col: at.Col,
		Msg: fmt.Sprintf(format, args...),
	})
}

// Err joins all error diagnostics into a single error, or nil when the
// schema verified clean.
func (r *Result) Err() error {
	if len(r.Errors) == 0 {
		return nil
	}
	errs := make([]error, len(r.Errors))
	for i, d := range r.Errors {
		errs[i] = d
	}
	return errors.Join(errs...)
}

func (r *Result) errorAt(file string, line, col int, format string, args ...any) {
	r.Errors = append(r.Errors, &Diagnostic{
		Severity: SeverityError,
		File:     file, Line: line, Col: col,
		Msg: fmt.Sprintf(format, args...),
	})
}

func (r *Result) errorf(file string, format string, args ...any) {
	r.errorAt(file, 0, 0, format, args...)
}

// Errorf records a file-level error; it is the registry.VerifyReporter
// surface a KindSpec.Verify reports through.
func (r *Result) Errorf(file string, format string, args ...any) {
	r.errorf(file, format, args...)
}

// Warnf records a file-level warning; see Errorf.
func (r *Result) Warnf(file string, format string, args ...any) {
	r.warnf(file, format, args...)
}

func (r *Result) warnf(file string, format string, args ...any) {
	r.warnOn("", file, format, args...)
}

// CheckBehaviors runs the behaviors' checks alone (checkBehaviors), which
// Run runs among the rest: each behavior is registered and configured as
// its declaration says, and each field-anchored use is what the loader's
// pass that adds its fields relies on (checkFieldAnchors). The loader runs
// it before that pass, which it runs before Run, so every check that
// resolves a field by its name (an index, a projection's column,
// @enqueueOnChange) reads the fields a behavior owns as the table's own
// (D103).
func CheckBehaviors(schema *ir.Schema, in Input) *Result {
	r := newResult(in)
	checkBehaviors(schema, in.registry(), r)
	return r
}

// Run executes the full verification pass on an assembled schema. The pass
// canonicalizes derived @source metadata (Virtual, OmittedFromSource) as it
// verifies, so the IR a generator sees is exactly what verification proved.
// The names the schema declares are held to an identifier every target
// language holds (checkNames), whatever form the schema is written in.
// The kind's own KindSpec.Verify, when it has one, runs after the core
// checks, then every registered CheckSpec for the kind.
func Run(schema *ir.Schema, in Input) *Result {
	r := newResult(in)
	// A nil registry is the core's, which has no profile.
	if in.Registry != nil {
		checkCapabilityProfile(schema, in, in.Registry, r)
	}
	checkImports(schema, in, r)
	checkNames(schema, r)
	checkClassRefs(schema, r)
	checkEncryptedFields(schema, r)
	checkUnknownFields(schema, r)
	checkSQLNames(schema, r)
	checkSQLText(schema, r)
	checkSourceProjections(schema, in, r)
	checkTraits(schema, r)
	checkRuntimeFields(schema, r)
	checkVersioned(schema, r)
	checkVersionGraphs(schema, r)
	checkIdentity(schema, in, r)
	checkMergeable(schema, r)
	checkIdentityRoutes(schema, in, r)
	checkIdempotency(schema, in, r)
	checkBehaviorOperations(schema, in, r)
	checkGraphOperations(schema, in, r)
	checkRowFeatureOperations(schema, in, r)
	checkTriageOperations(schema, in, r)
	checkAccessGrantsOperations(schema, in, r)
	checkShareOperations(schema, in, r)
	checkLinkAccess(schema, r)
	checkErasureOperations(schema, in, r)
	checkModerationOperations(schema, in, r)
	checkWebhookEndpointOperations(schema, in, r)
	checkImporters(schema, in, r)
	checkBatchOperations(schema, in, r)
	checkWritableBy(schema, in, r)
	checkProjections(schema, in, r)
	checkArraysOfArrays(schema, r)
	checkEncryptedArguments(schema, r)
	checkEncryptedOperations(schema, r)
	checkMiddleware(schema, r)
	checkPages(schema, r)
	checkFileTransfers(schema, r)
	checkHTTPBinaryStreams(schema, r)
	checkMCPToolsLeftOut(schema, r)
	checkPublicRoutes(schema, r)
	checkOperationRoutes(schema, r)
	checkServiceCallers(schema, r)
	checkJobs(schema, r)
	checkQueues(schema, r)
	checkEnqueueOnChange(schema, in, r)
	checkNotifyChanges(schema, r)
	checkChecks(schema, in, r)
	checkUUIDVersions(schema, r)
	checkEnumRules(schema, in, r)
	checkStateMachines(schema, in, r)
	checkFences(schema, in, r)
	checkAccess(schema, in, r)
	checkShare(schema, in, r)
	checkIFC(schema, r)
	checkTenancy(schema, in, r)
	checkAudit(schema, in, r)
	checkErasure(schema, in, r)
	checkRowFeatures(schema, in, r)
	checkCalendarSources(schema, r)
	checkSearchables(schema, in, r)
	checkSearchEnvironment(schema, in, r)
	checkNotifications(schema, in, r)
	checkModeration(schema, in, r)
	checkAgents(schema, in, r)
	checkMCPTasks(schema, in, r)
	checkMCPEvents(schema, in, r)
	checkParties(schema, in, r)
	checkSQLiteVersioned(schema, in, r)
	checkGoFeatures(schema, in, r)
	checkRustFeatures(schema, in, r)
	checkWorkers(schema, in, r)
	checkBehaviorWorkers(schema, in, r)
	checkEventSinks(schema, in, r)
	checkDerivers(schema, in, r)
	checkMemoryStore(schema, in, r)
	checkApps(schema, r)
	checkEnvVarsTypes(schema, r)
	checkDerivedFields(schema, in, r)
	checkIndexTables(schema, r)
	checkIndexKeys(schema, in, r)
	checkIndexOptions(schema, r)
	checkVectorColumns(schema, r)
	checkDefaultNow(schema, r)
	checkLocalDateTime(schema, r)
	checkSeedRoles(schema, in, r)
	checkSeedRows(schema, in, r)
	checkForeignKeys(schema, in, r)
	checkRelationSetDefault(schema, in, r)
	checkJSONDefaults(schema, r)
	checkRawSQL(schema, r)
	checkQueries(schema, r)
	checkSearchColumns(schema, r)
	reg := in.registry()
	checkBehaviors(schema, reg, r)
	checkDisplays(schema, reg, r)
	checkReferences(schema, in, r)
	checkSearches(schema, r)
	checkSorts(schema, in, r)
	checkFilters(schema, in, r)
	checkTableOperations(schema, in, r)
	// A batch and an export take the documents and the tool of the
	// operation they repeat, which the check above filled (#819, #820).
	batchops.Document(schema)
	checkMCPCollisions(schema, r)
	checkMCPHygiene(schema, in, r)
	checkSchemaHygiene(schema, in, r)
	checkSubscribable(schema, in, r)
	checkVariants(schema, in, r)
	if kind, ok := reg.Kind(string(schema.Kind)); ok && kind.Verify != nil {
		kind.Verify(schema, r)
	}
	for _, check := range reg.Checks(string(schema.Kind)) {
		check.Verify(schema, r)
	}
	return r
}
