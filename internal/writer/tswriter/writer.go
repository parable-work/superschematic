// Package tswriter is the TypeScript back end of the schema writer:
// Document -> *.schema.ts source text. It is the inverse of tsreader.
//
// The writer emits exactly the authoring surface the tsreader walks: import
// statements grouped by source package, decorator syntax with arguments,
// generic wrapper forms (Nullable, Default, Validate, AutoGenerate, ...),
// heritage clauses reconstructed from RawHeritage and the user model's
// traits, and IR Comment metadata as '//' comments above each node.
//
// TypeScript is the only format that cannot carry the full IR: schema-level
// comments, schema-level extension data and documents, descriptions on the
// schema and on type, enum and operation-set definitions, unions, map-typed
// fields, and scalar metadata beyond the language primitive have no TypeScript
// authoring form. Node-level extension data (on types, fields, operation sets,
// and operations) renders as the linked registry's decorators. The writer
// returns a descriptive error rather than silently dropping unsupported
// content.
package tswriter

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemafile"
	"github.com/parable-work/superschematic/internal/migrateplan/lower"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Context supplies service-level information a single document cannot carry.
// All fields are optional; a nil Context restricts the writer to what the
// document itself declares.
type Context struct {
	// Enums maps service-wide enum names to definitions, for rendering
	// Default<Enum, Enum.Member> values when the enum lives in another file.
	Enums map[string]*ir.EnumDef

	// DefLocations maps same-service definition names to the extension-free
	// schema file base that declares them (e.g. "src/orders.schema"), for
	// relative imports of definitions declared in sibling files.
	DefLocations map[string]string

	// Base is this document's own extension-free schema file base, used to
	// compute relative import paths.
	Base string

	// Scalars is the scalar catalog the document was read with. A scalar
	// the document declares may carry what its row says, such as the
	// json_schema mapping the TypeScript form records of an extension's
	// JSON scalar, and the TypeScript form leaves that to the catalog. The
	// catalog also names the npm package an extension's namespace is
	// imported from (registry.NpmPackageCatalog). Nil is the core catalog.
	Scalars registry.ScalarCatalog

	// Registry is the registry the document was read with, whose behaviors'
	// declarations say how a field-anchored use's field type is written: a
	// value a create gives takes its type before its config (D147), and whose
	// registered extension decorators map node-level Extensions slots back to
	// TypeScript decorators (#633). Nil uses the core registry for behaviors
	// and refuses node-level extension data.
	Registry *registry.Registry

	// Tables writes a General document's type that composes a behavior on
	// the type, D16's @behavior form, as the table it publishes as in
	// runtime and compiled mode (D117, internal/migrateplan/lower), which
	// format --to=ts does to a file: a class with a key, a behavior whose
	// declaration names a value field as that field's type (`status:
	// Workflow<{ ... }>`), and every other behavior one the class
	// implements. The file then belongs to a DB service. Without it, as a
	// General service is written whole, the type keeps @behavior, which a
	// General service holds.
	Tables bool
}

// Write renders a document as TypeScript schema source.
func Write(doc *schemafile.Document) ([]byte, error) {
	return WriteContext(doc, nil)
}

// WriteContext renders a document as TypeScript schema source with
// service-level context for cross-file references, and with ctx.Tables a
// General document's types that compose behaviors on the type as the
// tables they publish as.
func WriteContext(doc *schemafile.Document, ctx *Context) ([]byte, error) {
	if ctx == nil {
		ctx = &Context{}
	}
	if ctx.Tables {
		values := lower.CoreValues()
		if ctx.Registry != nil {
			values = lower.RegistryValues(ctx.Registry)
		}
		lowered, err := lower.Document(doc, values)
		if err != nil {
			return nil, err
		}
		doc = lowered
	}
	e := &emitter{
		doc:        doc,
		ctx:        ctx,
		pkgImports: make(map[string]map[string]bool),
		relImports: make(map[string]map[string]bool),
		localNames: make(map[string]importBinding),
		extAliases: make(map[importBinding]string),
	}
	e.emitDocument()
	if len(e.errs) > 0 {
		return nil, errors.Join(e.errs...)
	}

	var out strings.Builder
	e.renderImports(&out)
	body := strings.TrimLeft(e.body.String(), "\n")
	if out.Len() > 0 && body != "" {
		out.WriteString("\n")
	}
	out.WriteString(body)
	return []byte(out.String()), nil
}

// emitter accumulates the file body and the imports the body requires.
type emitter struct {
	doc  *schemafile.Document
	ctx  *Context
	body strings.Builder

	// pkgImports maps package names to imported symbols.
	pkgImports map[string]map[string]bool

	// relImports maps relative module specifiers to imported symbols.
	relImports map[string]map[string]bool

	// localNames maps each local identifier imported into the file to its
	// resolved module specifier and exported symbol name.
	localNames map[string]importBinding

	// extAliases caches the chosen local identifier for each extension
	// decorator (resolved package + exported name) across uses in one file.
	extAliases map[importBinding]string

	errs []error
}

func (e *emitter) failf(format string, args ...any) {
	e.errs = append(e.errs, fmt.Errorf(format, args...))
}

// symbolPackages maps every toolchain symbol the writer emits to its
// declaring package; use folds each onto the specifier the active naming's
// [package_aliases] table gives it.
var symbolPackages = map[string]string{
	// @superschematic/schema
	"Default": "@superschematic/schema", "Nullable": "@superschematic/schema",
	// RichText is exported by @superschematic/db too, which an API schema
	// may not import.
	"RichText": "@superschematic/schema",
	"Validate": "@superschematic/schema", "Secret": "@superschematic/schema", "trait": "@superschematic/schema",
	"Variant": "@superschematic/schema",
	"Runtime": "@superschematic/schema", "RequiredNull": "@superschematic/schema",
	"source": "@superschematic/schema", "temporalFormat": "@superschematic/schema", "virtual": "@superschematic/schema",
	"decrypted":         "@superschematic/schema",
	"denyUnknownFields": "@superschematic/schema", "strictJSON": "@superschematic/schema", "allowUnknownFields": "@superschematic/schema",
	"purpose": "@superschematic/schema", "behavior": "@superschematic/schema", "display": "@superschematic/schema",
	"uiControl": "@superschematic/schema", "stateMachine": "@superschematic/schema", "fenced": "@superschematic/schema", "check": "@superschematic/schema",
	"writeNull": "@superschematic/schema", "omitEmpty": "@superschematic/schema", "orderedKeys": "@superschematic/schema",
	// jsonField is exported by both @superschematic/schema and @superschematic/db; emit the
	// @superschematic/schema import so General schemas (which do not stage @superschematic/db)
	// round-trip.
	"jsonField": "@superschematic/schema",
	// @superschematic/db
	"index": "@superschematic/db", "rawSql": "@superschematic/db", "key": "@superschematic/db",
	"searchField": "@superschematic/db", "blindIndex": "@superschematic/db", "sourceMustProject": "@superschematic/db", "halfvec": "@superschematic/db", "unique": "@superschematic/db",
	"versioned": "@superschematic/db", "optimistic": "@superschematic/db", "queue": "@superschematic/db", "enqueueOnChange": "@superschematic/db", "notifyChanges": "@superschematic/db",
	"seedRoles": "@superschematic/db", "seedRows": "@superschematic/db", "agents": "@superschematic/db",
	"calendarSource": "@superschematic/db", "event": "@superschematic/db", "notifier": "@superschematic/db",
	"channelIdentities": "@superschematic/db", "references": "@superschematic/db", "attachments": "@superschematic/db",
	"block":      "@superschematic/db",
	"searchable": "@superschematic/db", "audience": "@superschematic/db", "accessGrants": "@superschematic/db",
	"shareLinks": "@superschematic/db", "invitations": "@superschematic/db", "mentions": "@superschematic/db",
	"tenant": "@superschematic/db", "tenantMembers": "@superschematic/db", "tenantScoped": "@superschematic/db", "tenantGlobal": "@superschematic/db",
	"accessLog": "@superschematic/db", "team": "@superschematic/db", "teamMembers": "@superschematic/db", "party": "@superschematic/db", "conversations": "@superschematic/db", "runRequests": "@superschematic/db",
	"projection": "@superschematic/db", "join": "@superschematic/db", "query": "@superschematic/db", "column": "@superschematic/db", "table": "@superschematic/db",
	"versionGraph": "@superschematic/db", "graphMember": "@superschematic/db", "conflictUnit": "@superschematic/db",
	"AutoGenerate": "@superschematic/db", "HasMany": "@superschematic/db", "JsonField": "@superschematic/db",
	"ManyToMany": "@superschematic/db", "Relation": "@superschematic/db", "ForeignKey": "@superschematic/db",
	"User": "@superschematic/db", "UserRole": "@superschematic/db", "Mergeable": "@superschematic/db", "IdempotencyKeys": "@superschematic/db",
	// @superschematic/api
	"Authenticated": "@superschematic/api", "Encrypted": "@superschematic/api",
	"auth": "@superschematic/api", "publicRoute": "@superschematic/api",
	"bodyLimit": "@superschematic/api", "manualRouteRegistration": "@superschematic/api", "httpBinaryStream": "@superschematic/api",
	"rateLimit": "@superschematic/api", "requireOwnership": "@superschematic/api",
	"requirePermission": "@superschematic/api", "rest": "@superschematic/api",
	"requireService": "@superschematic/api", "allowService": "@superschematic/api",
	"timeout": "@superschematic/api", "uiHidden": "@superschematic/api", "computed": "@superschematic/api",
	"HttpMethod": "@superschematic/api", "EncryptedField": "@superschematic/api", "QueryParam": "@superschematic/api",
	"RefersTo": "@superschematic/api", "SearchQuery": "@superschematic/api", "SortBy": "@superschematic/api", "FilterBy": "@superschematic/api",
	"FileUpload": "@superschematic/api", "FileDownload": "@superschematic/api",
	"mcp": "@superschematic/api", "userSessions": "@superschematic/api", "userAdministration": "@superschematic/api", "behaviorOperations": "@superschematic/api", "graphOperations": "@superschematic/api", "rowFeatureOperations": "@superschematic/api", "triageOperations": "@superschematic/api", "accessGrantsOperations": "@superschematic/api",
	"shareLinkOperations": "@superschematic/api", "invitationOperations": "@superschematic/api", "linkAccess": "@superschematic/api",
	"job": "@superschematic/api", "worker": "@superschematic/api", "behaviorWorker": "@superschematic/api", "deriver": "@superschematic/api", "app": "@superschematic/api",
	"paginated": "@superschematic/api", "tableOperation": "@superschematic/api", "idempotent": "@superschematic/api", "autonomy": "@superschematic/api", "subscribable": "@superschematic/api",
	// @superschematic/schema-config
	"envVars": "@superschematic/schema-config", "providers": "@superschematic/schema-config",
	// @superschematic/stack
	"stack": "@superschematic/stack", "server": "@superschematic/stack",
	"database": "@superschematic/stack", "environment": "@superschematic/stack",
	// @superschematic/tasks
	"tasks": "@superschematic/tasks", "task": "@superschematic/tasks",
}

// use records a toolchain symbol import and returns the symbol for inline use.
func (e *emitter) use(symbol string) string {
	pkg, ok := symbolPackages[symbol]
	if !ok {
		e.failf("internal: symbol %q has no package mapping", symbol)
		return symbol
	}
	e.importSymbol(naming.Active().Specifier(pkg), symbol)
	return symbol
}

// useAs records an aliased import of symbol from the declaring package pkg
// and returns the alias. @superschematic/api (operations) and
// @superschematic/schema (fields) both export docs and icon; the aliases
// keep a file that uses both unambiguous.
func (e *emitter) useAs(pkg, symbol, alias string) string {
	e.importSymbol(naming.Active().Specifier(pkg), symbol+" as "+alias)
	return alias
}

func (e *emitter) importSymbol(pkg, symbol string) {
	if e.pkgImports[pkg] == nil {
		e.pkgImports[pkg] = make(map[string]bool)
	}
	e.pkgImports[pkg][symbol] = true
	exported, local := parseImportEntry(symbol)
	e.localNames[local] = importBinding{source: pkg, symbol: exported}
}

func (e *emitter) importRelative(module, symbol string) {
	if e.relImports[module] == nil {
		e.relImports[module] = make(map[string]bool)
	}
	e.relImports[module][symbol] = true
	exported, local := parseImportEntry(symbol)
	e.localNames[local] = importBinding{source: module, symbol: exported}
}

// renderImports writes the import block: packages sorted by name, then
// relative modules, each with sorted named imports.
func (e *emitter) renderImports(out *strings.Builder) {
	for _, pkg := range slices.Sorted(maps.Keys(e.pkgImports)) {
		fmt.Fprintf(out, "import { %s } from %q;\n", strings.Join(slices.Sorted(maps.Keys(e.pkgImports[pkg])), ", "), pkg)
	}
	for _, module := range slices.Sorted(maps.Keys(e.relImports)) {
		fmt.Fprintf(out, "import { %s } from %q;\n", strings.Join(slices.Sorted(maps.Keys(e.relImports[module])), ", "), module)
	}
}

// emitDocument renders every definition in the document in a deterministic,
// declaration-order-safe sequence: enums, types (topologically sorted so
// base classes precede subclasses), and operation sets.
func (e *emitter) emitDocument() {
	if e.doc.Comment != "" || e.doc.Description != "" {
		e.failf("schema-level comments and descriptions have no TypeScript form; they are document metadata in JSON and YAML only")
	}
	if len(e.doc.Extensions) > 0 || len(e.doc.Documents) > 0 {
		e.failf("schema-level extension data and documents have no TypeScript form; they are document metadata in JSON and YAML only")
	}
	for _, name := range slices.Sorted(maps.Keys(e.doc.Unions)) {
		if !e.doc.Unions[name].IsVariant() {
			e.failf("union %s: unions have no TypeScript authoring form but a variant union's (Variant<By, Arms>, D149)", name)
		}
	}
	e.checkScalars()

	for _, name := range slices.Sorted(maps.Keys(e.doc.Enums)) {
		e.emitEnum(e.doc.Enums[name])
	}
	for _, name := range e.sortedTypes() {
		e.emitType(e.doc.Types[name])
	}
	for _, name := range slices.Sorted(maps.Keys(e.doc.Unions)) {
		if def := e.doc.Unions[name]; def.IsVariant() {
			e.emitVariant(def)
		}
	}
	for _, set := range e.doc.OperationSets {
		e.emitOperationSet(set)
	}
	for _, job := range e.doc.Jobs {
		e.emitJob(job)
	}
	for _, worker := range e.doc.Workers {
		e.emitWorker(worker)
	}
	for _, deriver := range e.doc.Derivers {
		e.emitDeriver(deriver)
	}
	for _, app := range e.doc.Apps {
		e.emitApp(app)
	}
	for _, policy := range e.doc.ClassificationPolicies {
		e.emitClassificationPolicy(policy)
	}
	for _, decl := range e.doc.MemoryStoreDeclarations {
		e.emitMemoryStoreDeclaration(decl)
	}
}

// emitApp renders an app as the class the reader reads it from (D78):
// `@app({ extensions: ["<extension>", ...], readiness: "<path>", http:
// false, callsApi: true })` on an abstract class with no members, each
// option where the app sets it, or `@app()` when it sets none.
func (e *emitter) emitApp(app *ir.App) {
	if app == nil {
		return
	}
	var options []string
	if len(app.Extensions) > 0 {
		options = append(options, "extensions: "+stringListLiteral(app.Extensions))
	}
	if app.Readiness != "" {
		options = append(options, "readiness: "+quote(app.Readiness))
	}
	if app.HTTP != nil {
		options = append(options, "http: "+strconv.FormatBool(*app.HTTP))
	}
	if app.CallsAPI {
		options = append(options, "callsApi: true")
	}
	args := ""
	if len(options) > 0 {
		args = objectLiteral(options)
	}
	e.body.WriteString("\n")
	e.comment("", app.Comment)
	fmt.Fprintf(&e.body, "@%s(%s)\nexport abstract class %s {}\n", e.use("app"), args, e.ident(app.Name, "app"))
}

// emitClassificationPolicy renders a @classificationPolicy declaration (#924).
func (e *emitter) emitClassificationPolicy(policy *ir.ClassificationPolicyDef) {
	if policy == nil {
		return
	}
	className := policy.ClassName
	if className == "" {
		className = policy.Name
	}
	args := objectLiteral([]string{
		"name: " + quote(policy.Name),
		"levels: " + stringListLiteral(policy.Levels),
	})
	e.body.WriteString("\n")
	e.comment("", policy.Comment)
	fmt.Fprintf(&e.body, "@%s(%s)\nexport abstract class %s {}\n", e.use("classificationPolicy"), args, e.ident(className, "classificationPolicy"))
}

// emitDeriver renders a deriver as the class the reader reads it from
// (D74): `@deriver({ schemas: ["<type>", ...], ... })` on an abstract class
// with no members, or `@deriver()` when it sets nothing. Each schema is the
// name of a table of the API's database, which the schema need not import.
func (e *emitter) emitDeriver(deriver *ir.Deriver) {
	if deriver == nil {
		return
	}
	var parts []string
	if len(deriver.Schemas) > 0 {
		var schemas []string
		for _, schema := range deriver.Schemas {
			schemas = append(schemas, quote(schema))
		}
		parts = append(parts, "schemas: ["+strings.Join(schemas, ", ")+"]")
	}
	if deriver.Concurrency != 0 {
		parts = append(parts, fmt.Sprintf("concurrency: %d", deriver.Concurrency))
	}
	if deriver.BatchSize != 0 {
		parts = append(parts, fmt.Sprintf("batchSize: %d", deriver.BatchSize))
	}
	args := ""
	if len(parts) > 0 {
		args = objectLiteral(parts)
	}
	e.body.WriteString("\n")
	e.comment("", deriver.Comment)
	fmt.Fprintf(&e.body, "@%s(%s)\nexport abstract class %s {}\n", e.use("deriver"), args, e.ident(deriver.Name, "deriver"))
}

// emitWorker renders a worker as the class the reader reads it from (D53):
// `@worker({ queue: <class>, ... })` on an abstract class with no members.
// The queue is a class the schema imports, which the document's imports
// name.
func (e *emitter) emitWorker(worker *ir.Worker) {
	if worker == nil {
		return
	}
	if worker.BehaviorWorker != nil {
		e.emitBehaviorWorker(worker)
		return
	}
	imported := false
	for _, imp := range e.doc.Imports {
		if slices.Contains(imp.Types, worker.Queue) {
			e.importSymbol(imp.Package, worker.Queue)
			imported = true
			break
		}
	}
	if !imported {
		e.failf("worker %s: queue %s is not covered by the document's imports", worker.Name, worker.Queue)
	}
	parts := []string{"queue: " + e.ident(worker.Queue, "queue")}
	if worker.Concurrency != 0 {
		parts = append(parts, fmt.Sprintf("concurrency: %d", worker.Concurrency))
	}
	if worker.Grace != "" {
		parts = append(parts, "grace: "+quote(worker.Grace))
	}
	if worker.MCP {
		parts = append(parts, "mcp: true")
	}
	e.body.WriteString("\n")
	e.comment("", worker.Comment)
	fmt.Fprintf(&e.body, "@%s(%s)\nexport abstract class %s {}\n", e.use("worker"), objectLiteral(parts), e.ident(worker.Name, "worker"))
}

// emitBehaviorWorker renders a behavior worker as the class the reader
// reads it from (D103): `@behaviorWorker(Ticket, { concurrency, grace,
// permissions })`, each option only when set, on an abstract class with no
// members. Its queue is the loader's, which it never writes.
func (e *emitter) emitBehaviorWorker(worker *ir.Worker) {
	table := worker.BehaviorWorker.Type
	imported := false
	for _, imp := range e.doc.Imports {
		if slices.Contains(imp.Types, table) {
			e.importSymbol(imp.Package, table)
			imported = true
			break
		}
	}
	if !imported {
		e.failf("worker %s: table %s is not covered by the document's imports", worker.Name, table)
	}
	args := e.ident(table, "type")
	var parts []string
	if worker.Concurrency != 0 {
		parts = append(parts, fmt.Sprintf("concurrency: %d", worker.Concurrency))
	}
	if worker.Grace != "" {
		parts = append(parts, "grace: "+quote(worker.Grace))
	}
	if len(worker.BehaviorWorker.Permissions) > 0 {
		parts = append(parts, "permissions: "+stringListLiteral(worker.BehaviorWorker.Permissions))
	}
	if sinks := worker.BehaviorWorker.Sinks; len(sinks) > 0 {
		items := make([]string, 0, len(sinks))
		for _, sink := range sinks {
			if sink != nil {
				items = append(items, e.eventSinkLiteral(worker, sink))
			}
		}
		parts = append(parts, "sinks: ["+strings.Join(items, ", ")+"]")
	}
	if len(parts) > 0 {
		args += ", " + objectLiteral(parts)
	}
	e.body.WriteString("\n")
	e.comment("", worker.Comment)
	fmt.Fprintf(&e.body, "@%s(%s)\nexport abstract class %s {}\n", e.use("behaviorWorker"), args, e.ident(worker.Name, "worker"))
}

// eventSinkLiteral renders one sink of a behavior worker as the object the
// reader reads it from (#1096): its use and kind, its target, a host sink's
// payload the class itself, and its map and constants, their members in
// name order.
func (e *emitter) eventSinkLiteral(worker *ir.Worker, sink *ir.EventSink) string {
	parts := []string{"use: " + quote(sink.Use), "kind: " + quote(sink.Kind)}
	if sink.Operation != "" {
		parts = append(parts, "operation: "+quote(sink.Operation))
	}
	if sink.Host != "" {
		parts = append(parts, "host: "+quote(sink.Host))
	}
	if sink.Payload != "" {
		if _, declared := e.doc.Types[sink.Payload]; !declared {
			e.failf("worker %s: the payload %s of host sink %s is not a type of the document", worker.Name, sink.Payload, sink.Host)
		}
		parts = append(parts, "payload: "+e.ident(sink.Payload, "type"))
	}
	if len(sink.Map) > 0 {
		members := make([]string, 0, len(sink.Map))
		for _, name := range slices.Sorted(maps.Keys(sink.Map)) {
			members = append(members, propertyName(name)+": "+quote(sink.Map[name]))
		}
		parts = append(parts, "map: "+objectLiteral(members))
	}
	if len(sink.Constants) > 0 {
		members := make([]string, 0, len(sink.Constants))
		for _, name := range slices.Sorted(maps.Keys(sink.Constants)) {
			members = append(members, propertyName(name)+": "+valueLiteral(sink.Constants[name]))
		}
		parts = append(parts, "constants: "+objectLiteral(members))
	}
	return objectLiteral(parts)
}

// queueArgs renders @queue's argument (D53): the options it sets, or none.
func queueArgs(def *ir.QueueDef) string {
	var parts []string
	if def.Retries != nil {
		parts = append(parts, fmt.Sprintf("retries: %d", *def.Retries))
	}
	if def.Backoff != "" {
		parts = append(parts, "backoff: "+quote(def.Backoff))
	}
	if def.MaxBackoff != "" {
		parts = append(parts, "maxBackoff: "+quote(def.MaxBackoff))
	}
	if def.Lease != "" {
		parts = append(parts, "lease: "+quote(def.Lease))
	}
	if def.Retain != "" {
		parts = append(parts, "retain: "+quote(def.Retain))
	}
	if def.Key != "" {
		parts = append(parts, "key: "+quote(def.Key))
	}
	if len(def.Keys) > 0 {
		// A key over several fields is a list (D80).
		parts = append(parts, "key: "+stringListLiteral(def.Keys))
	}
	if def.OnDuplicate != "" {
		parts = append(parts, "onDuplicate: "+quote(def.OnDuplicate))
	}
	if def.Serialize {
		parts = append(parts, "serialize: true")
	}
	if len(parts) == 0 {
		return ""
	}
	return objectLiteral(parts)
}

// enqueueOnChangeArgs renders @enqueueOnChange's arguments (D80): the
// queue's class, then its writes, fields, conditions and message.
func enqueueOnChangeArgs(def *ir.EnqueueOnChange) string {
	strs := func(items []string) string {
		quoted := make([]string, len(items))
		for i, item := range items {
			quoted[i] = quote(item)
		}
		return "[" + strings.Join(quoted, ", ") + "]"
	}
	parts := []string{"on: " + strs(def.On)}
	if len(def.Fields) > 0 {
		parts = append(parts, "fields: "+strs(def.Fields))
	}
	if len(def.When) > 0 {
		parts = append(parts, "when: "+enqueueConditionsLiteral(def.When))
	}
	var message []string
	for _, field := range slices.Sorted(maps.Keys(def.Message)) {
		message = append(message, propertyName(field)+": "+quote(def.Message[field]))
	}
	parts = append(parts, "message: "+objectLiteral(message))
	if def.DelaySeconds > 0 {
		parts = append(parts, fmt.Sprintf("delaySeconds: %d", def.DelaySeconds))
	}
	if def.Backfill {
		parts = append(parts, "backfill: true")
	}
	if def.Of != "" {
		parts = append(parts, "of: "+quote(def.Of))
	}
	return def.Queue + ", " + objectLiteral(parts)
}

// enqueueConditionsLiteral renders an @enqueueOnChange's or an @event
// raise's when conditions (D80, #659).
func enqueueConditionsLiteral(when []*ir.EnqueueCondition) string {
	conditions := make([]string, len(when))
	for i, c := range when {
		cond := []string{"field: " + quote(c.Field)}
		switch {
		case c.IsNull:
			cond = append(cond, "isNull: true")
		case c.NotNull:
			cond = append(cond, "notNull: true")
		case c.Equals != nil:
			literal, _ := json.Marshal(c.Equals)
			cond = append(cond, "equals: "+string(literal))
		case c.NotEquals != nil:
			literal, _ := json.Marshal(c.NotEquals)
			cond = append(cond, "notEquals: "+string(literal))
		case len(c.In) > 0:
			literal, _ := json.Marshal(c.In)
			cond = append(cond, "in: "+string(literal))
		case len(c.NotIn) > 0:
			literal, _ := json.Marshal(c.NotIn)
			cond = append(cond, "notIn: "+string(literal))
		case c.Gt != nil:
			literal, _ := json.Marshal(c.Gt)
			cond = append(cond, "gt: "+string(literal))
		case c.Gte != nil:
			literal, _ := json.Marshal(c.Gte)
			cond = append(cond, "gte: "+string(literal))
		case c.Lt != nil:
			literal, _ := json.Marshal(c.Lt)
			cond = append(cond, "lt: "+string(literal))
		case c.Lte != nil:
			literal, _ := json.Marshal(c.Lte)
			cond = append(cond, "lte: "+string(literal))
		default:
			literal, _ := json.Marshal(c.Equals)
			cond = append(cond, "equals: "+string(literal))
		}
		conditions[i] = objectLiteral(cond)
	}
	return "[" + strings.Join(conditions, ", ") + "]"
}

// stateMachineArgs renders @stateMachine's options (D118): the field, each
// state's moves keyed by the state, the terminal states and, when the
// machine has one, the null start. The IR holds a state as the value its
// enum member serializes to; TypeScript names the member, as a field's
// Default does, and writes a return to null as null. The enum is the
// field's, imported when another file of the schema declares it, as the
// field's own type is. A machine on a dependency's enum is not written:
// the schema does not hold that enum's members.
func (e *emitter) stateMachineArgs(def *ir.TypeDef, machine *ir.StateMachine) string {
	owner := fmt.Sprintf("type %s: @stateMachine on %s", def.Name, machine.Field)
	var field *ir.FieldDef
	for _, fd := range def.Fields {
		if fd.Name == machine.Field {
			field = fd
		}
	}
	if field == nil {
		e.failf("%s: %s has no field %s", owner, def.Name, machine.Field)
		return "{}"
	}
	enum := e.lookupEnum(field.TypeRef.Name)
	if enum == nil {
		e.failf("%s: the field is typed by %s, which the schema does not declare, so the members its states name are not known; a machine on a dependency's enum has no TypeScript writer", owner, field.TypeRef.Name)
		return "{}"
	}
	// The field may be one a base class of another file declares.
	enumName := e.renderTypeName(field.TypeRef.Name, owner)
	member := func(state string) string {
		if value := enum.MemberSerializedAs(state); value != nil {
			return enumName + "." + value.Name
		}
		e.failf("%s: state %q is not a member of enum %s", owner, state, enum.Name)
		return quote(state)
	}
	members := func(states []string, toNull bool) string {
		items := make([]string, 0, len(states)+1)
		if toNull {
			items = append(items, "null")
		}
		for _, state := range states {
			items = append(items, member(state))
		}
		return "[" + strings.Join(items, ", ") + "]"
	}
	transitions := make([]string, 0, len(machine.Transitions))
	for _, tr := range machine.Transitions {
		transitions = append(transitions, "["+member(tr.From)+"]: "+members(tr.To, tr.ToNull))
	}
	parts := []string{
		"field: " + quote(machine.Field),
		"transitions: " + objectLiteral(transitions),
		"terminal: " + members(machine.Terminal, false),
	}
	if len(machine.FromNull) > 0 {
		parts = append(parts, "fromNull: "+members(machine.FromNull, false))
	}
	return objectLiteral(parts)
}

// fencedArgs renders @fenced's options (D119): the fence's field and, when
// it lists them, the fields it covers, in the order written.
func fencedArgs(fence *ir.Fence) string {
	parts := []string{"field: " + quote(fence.Field)}
	if len(fence.Covers) > 0 {
		parts = append(parts, "covers: "+stringListLiteral(fence.Covers))
	}
	return objectLiteral(parts)
}

// seedRolesArgs renders @seedRoles's list (D88): each role's name and
// permissions, in declaration order.
func seedRolesArgs(seeds []*ir.RoleSeed) string {
	roles := make([]string, 0, len(seeds))
	for _, seed := range seeds {
		permissions := make([]string, len(seed.Permissions))
		for i, p := range seed.Permissions {
			permissions[i] = quote(p)
		}
		roles = append(roles, objectLiteral([]string{"name: " + quote(seed.Name), "permissions: [" + strings.Join(permissions, ", ") + "]"}))
	}
	return "[" + strings.Join(roles, ", ") + "]"
}

// seedRowsArgs renders @seedRows's rows (#625), each as the JSON value the
// IR holds, keys sorted, and its key when the schema names one.
func seedRowsArgs(seeds *ir.SeedRows) string {
	rows := make([]string, 0, len(seeds.Rows))
	for _, row := range seeds.Rows {
		var value any
		if data, err := json.Marshal(row); err == nil && json.Unmarshal(data, &value) == nil {
			rows = append(rows, valueLiteral(value))
		}
	}
	args := "[" + strings.Join(rows, ", ") + "]"
	if len(seeds.Key) > 0 {
		args += ", " + objectLiteral([]string{"key: " + stringListLiteral(seeds.Key)})
	}
	return args
}

// emitJob renders a job as the class the reader reads it from (D52):
// `@job({ ... })` on an abstract class with no members.
func (e *emitter) emitJob(job *ir.Job) {
	if job == nil {
		return
	}
	var parts []string
	if job.Schedule != "" {
		parts = append(parts, "schedule: "+quote(job.Schedule))
	}
	if job.TimeZone != "" {
		parts = append(parts, "timeZone: "+quote(job.TimeZone))
	}
	if job.Timeout != "" {
		parts = append(parts, "timeout: "+quote(job.Timeout))
	}
	if job.Retries != 0 {
		parts = append(parts, fmt.Sprintf("retries: %d", job.Retries))
	}
	arg := ""
	if len(parts) > 0 {
		arg = objectLiteral(parts)
	}
	e.body.WriteString("\n")
	e.comment("", job.Comment)
	fmt.Fprintf(&e.body, "@%s(%s)\nexport abstract class %s {}\n", e.use("job"), arg, e.ident(job.Name, "job"))
}

// checkScalars verifies every declared scalar is expressible: TypeScript
// schemas reference scalars through the scalar library's branded namespaces, so
// a scalar must use a namespaced name and carry no metadata beyond its
// language primitive (the scalar registry owns the rich metadata).
func (e *emitter) checkScalars() {
	for _, name := range slices.Sorted(maps.Keys(e.doc.Scalars)) {
		def := e.doc.Scalars[name]
		if !strings.Contains(name, ".") {
			e.failf("scalar %s: TypeScript schemas can only reference namespaced %s scalars", name, naming.Active().ScalarNpmPackage)
			continue
		}
		bare := *def
		bare.Name = ""
		bare.LanguagePrimitive = ""
		stripScalarLibHydratedMetadata(name, &bare, e.ctx.Scalars)
		if !reflect.DeepEqual(bare, ir.ScalarDef{}) {
			e.failf("scalar %s: declares metadata beyond its language primitive, which TypeScript schemas cannot express (scalar metadata lives in superscalar)", name)
		}
	}
}

// stripScalarLibHydratedMetadata clears what def holds of its catalog row,
// which the TypeScript form does not write: the row comes from catalog, or
// from the core table when catalog is nil.
func stripScalarLibHydratedMetadata(name string, def *ir.ScalarDef, catalog registry.ScalarCatalog) {
	if def == nil {
		return
	}
	if catalog == nil {
		catalog = registry.CoreScalars()
	}
	metadata, ok := catalog.Scalar(name)
	if !ok {
		return
	}

	if def.Description == metadata.Description {
		def.Description = ""
	}
	if def.Primitive == metadata.Primitive {
		def.Primitive = ""
	}
	if lp, _ := ir.CatalogLanguagePrimitive(metadata.Primitive); def.LanguagePrimitive == lp {
		def.LanguagePrimitive = ""
	}
	if def.MaxLength == metadata.MaxLength {
		def.MaxLength = 0
	}
	if def.MinLength == metadata.MinLength {
		def.MinLength = 0
	}
	if equalOptionalInt64(def.Maximum, metadata.Maximum) {
		def.Maximum = nil
	}
	if equalOptionalInt64(def.Minimum, metadata.Minimum) {
		def.Minimum = nil
	}
	if def.Pattern == metadata.Pattern {
		def.Pattern = ""
	}
	if def.Format == metadata.Format {
		def.Format = ""
	}
	if def.CaseInsensitive == metadata.CaseInsensitive {
		def.CaseInsensitive = false
	}
	if slices.Equal(def.ReservedWords, metadata.ReservedWords) || len(def.ReservedWords) == 0 && len(metadata.ReservedWords) == 0 {
		def.ReservedWords = nil
	}
	if def.ReservedWordsCaseInsensitive == metadata.ReservedWordsCaseInsensitive {
		def.ReservedWordsCaseInsensitive = false
	}
	if def.ReservedWordsMatchPartial == metadata.ReservedWordsMatchPartial {
		def.ReservedWordsMatchPartial = false
	}
	def.HasCustomNormalize = false
	def.HasCustomParse = false
	def.HasCustomValidate = false

	if def.TypeMappings == nil {
		return
	}
	cleaned := make(map[string]string, len(def.TypeMappings))
	for key, value := range def.TypeMappings {
		switch {
		case key == "go" && value == metadata.Symbol:
			continue
		case key == "typescript" && (value == metadata.TypeScriptType || value == metadata.GoType):
			continue
		case key == "python" && value == metadata.PythonType:
			continue
		case key == "rust" && (value == metadata.RustType || value == metadata.Symbol):
			continue
		case key == "sql" && value == metadata.SQLType:
			continue
		case key == "json_schema" && value == metadata.JSONSchemaType:
			continue
		default:
			cleaned[key] = value
		}
	}
	if len(cleaned) == 0 {
		def.TypeMappings = nil
		return
	}
	def.TypeMappings = cleaned
}

func equalOptionalInt64(left, right *int64) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// sortedTypes returns type names topologically sorted so heritage, @source,
// @graphMember, @enqueueOnChange and @versionGraph queue targets, the tables and queues
// @references, @attachments and @searchable name, the classes a Stack or Task
// declaration names, and classes named by extension decorators are declared
// before the classes that reference them (decorator arguments and extends
// clauses are value positions in TypeScript: forward references do not
// compile). The @environment classes come last, in declaration order
// (ir.EnvironmentNames), since the reader numbers them by their place.
func (e *emitter) sortedTypes() []string {
	var names []string
	for _, name := range slices.Sorted(maps.Keys(e.doc.Types)) {
		if def := e.doc.Types[name]; def == nil || def.Environment == nil {
			names = append(names, name)
		}
	}
	environments := ir.EnvironmentNames(e.doc.Types)
	names = append(names, environments...)
	deps := make(map[string][]string, len(names))
	for _, name := range names {
		def := e.doc.Types[name]
		var d []string
		if def.Extends != "" {
			if _, ok := e.doc.Types[def.Extends]; ok {
				d = append(d, def.Extends)
			}
		}
		for _, tr := range def.Implements {
			if _, ok := e.doc.Types[tr.Name]; ok {
				d = append(d, tr.Name)
			}
		}
		if def.Source != nil {
			if target, ok := e.localSourceTarget(def.Source.Target); ok {
				if _, declared := e.doc.Types[target]; declared {
					d = append(d, target)
				}
			}
		}
		// @graphMember names its root and its parent's type as values,
		// which a class may not use before its declaration; a member may
		// name itself.
		if member := def.GraphMember; member != nil {
			for _, target := range []string{member.Graph, parentOf(member)} {
				if _, ok := e.doc.Types[target]; ok && target != name {
					d = append(d, target)
				}
			}
		}
		// @enqueueOnChange names its queue's class as a value.
		for _, change := range def.EnqueueOnChange {
			if _, ok := e.doc.Types[change.Queue]; ok && change.Queue != name {
				d = append(d, change.Queue)
			}
		}
		// @versionGraph's enqueueOnCommit and enqueueOnRelease name their
		// queues' classes as values (D138).
		if graph := def.VersionGraph; graph != nil {
			for _, queue := range []string{graph.EnqueueOnCommit, graph.EnqueueOnRelease} {
				if _, ok := e.doc.Types[queue]; ok && queue != name {
					d = append(d, queue)
				}
			}
		}
		// A Stack declaration names a declared deployable by its class.
		for _, ref := range stackClassRefs(def) {
			if _, ok := e.doc.Types[ref]; ok && ref != name {
				d = append(d, ref)
			}
		}
		// A feature declaration names the tables and queues it keeps to
		// by their classes (D154, D155).
		for _, ref := range tableFeatureClassRefs(def) {
			if _, ok := e.doc.Types[ref]; ok && ref != name {
				d = append(d, ref)
			}
		}
		// A task names the tasks it uses and follows by their classes.
		for _, ref := range taskClassRefs(def) {
			if _, ok := e.doc.Types[ref]; ok && ref != name {
				d = append(d, ref)
			}
		}
		// Extension decorators on a type or its fields may name local classes as values.
		for _, ref := range extensionClassRefs(def) {
			if _, ok := e.doc.Types[ref]; ok && ref != name {
				d = append(d, ref)
			}
		}
		deps[name] = d
	}

	var order []string
	state := make(map[string]int, len(names)) // 0 unvisited, 1 visiting, 2 done
	var visit func(string)
	visit = func(name string) {
		switch state[name] {
		case 1:
			e.failf("type %s: heritage cycle detected", name)
			return
		case 2:
			return
		}
		state[name] = 1
		for _, dep := range deps[name] {
			visit(dep)
		}
		state[name] = 2
		order = append(order, name)
	}
	for _, name := range names {
		visit(name)
	}

	// The environments with an order come first, and the reader numbers
	// the classes in the order they are written, so those must be written
	// first and in their order. An environment whose order comes before the
	// class it extends cannot be: the parent is written first. Those
	// without an order come by name, which no order declared, so their
	// parents may move them.
	var written []string
	ordered := 0
	for _, name := range order {
		if def := e.doc.Types[name]; def != nil && def.Environment != nil {
			written = append(written, name)
			if def.Environment.Order > 0 {
				ordered++
			}
		}
	}
	if !slices.Equal(written[:ordered], environments[:ordered]) {
		e.failf("the @environment classes in their order, %s, have no TypeScript form: a class is declared after the class it extends, so the reader would number them %s",
			strings.Join(environments[:ordered], ", "), strings.Join(written, ", "))
	}
	return order
}

// stackClassRefs returns the declared deployables' classes def's Stack
// declarations name: @stack's exposed classes and each settings element's
// of.
func stackClassRefs(def *ir.TypeDef) []string {
	var refs []string
	if def.Stack != nil {
		for _, ref := range def.Stack.Expose {
			if ref.Deployable != "" {
				refs = append(refs, ref.Deployable)
			}
		}
	}
	if def.Environment != nil {
		for _, settings := range def.Environment.Settings {
			if settings != nil && settings.Of.Deployable != "" {
				refs = append(refs, settings.Of.Deployable)
			}
		}
	}
	return refs
}

// localSourceTarget resolves an @source target ("svc.Type") to the local
// type name when the target lives in this service.
func (e *emitter) localSourceTarget(target string) (string, bool) {
	i := strings.LastIndex(target, ".")
	if i < 0 {
		return target, true
	}
	if target[:i] == e.doc.Name {
		return target[i+1:], true
	}
	return "", false
}

// commentRuleRunes are the characters tsreader's undecorated treats as a
// rule or a banner's runs (internal/loader/tsreader/jsdoc.go).
const commentRuleRunes = "-=*#~_+/"

// comment writes an IR comment as '//' lines at the given indent, refusing
// a comment that tsreader would strip lines from on reread under the
// default attached comment rules (D100): a leading rule or banner, a
// rule-framed head title, or a trailing rule.
func (e *emitter) comment(indent, text string) {
	if text == "" {
		return
	}
	if losesDecorationOnReread(text) {
		e.failf("comment %q has no TypeScript authoring form: the reader strips leading rules or banners, rule-framed titles, and trailing rules under attached comments (D100)", text)
		return
	}
	for _, line := range strings.Split(text, "\n") {
		if line == "" {
			e.body.WriteString(indent)
			e.body.WriteString("//\n")
			continue
		}
		e.body.WriteString(indent)
		e.body.WriteString("// ")
		e.body.WriteString(line)
		e.body.WriteString("\n")
	}
}

// losesDecorationOnReread reports whether emitting text as '//' lines would
// lose lines when tsreader reads it back under the default attached comment
// rules (D100): a leading rule or banner, a rule-framed head title, or a
// trailing rule. It mirrors tsreader's undecorated over the trimmed lines
// commentLine produces.
func losesDecorationOnReread(text string) bool {
	raw := strings.Split(text, "\n")
	lines := make([]string, len(raw))
	for i, line := range raw {
		lines[i] = strings.TrimSpace(line)
	}
	return len(undecoratedLines(lines)) != len(lines)
}

// undecoratedLines mirrors tsreader's undecorated (jsdoc.go) so the writer
// refuses any comment that would lose lines on reread.
func undecoratedLines(lines []string) []string {
	start := 0
head:
	for start < len(lines) {
		switch line := lines[start]; {
		case isCommentRule(line) || isCommentBanner(line):
			start++
		case start > 0 && line == "":
			start++
		case start > 0 && start+1 < len(lines) && isCommentRule(lines[start-1]) && isCommentRule(lines[start+1]):
			start += 2
		default:
			break head
		}
	}
	end := len(lines)
	for end > start && isCommentRule(lines[end-1]) {
		end--
		for end > start && lines[end-1] == "" {
			end--
		}
	}
	return lines[start:end]
}

// isCommentRule mirrors tsreader's isRule (jsdoc.go).
func isCommentRule(line string) bool {
	n := 0
	for _, r := range line {
		switch {
		case strings.ContainsRune(commentRuleRunes, r):
			n++
		case r != ' ' && r != '\t':
			return false
		}
	}
	return n >= 3
}

// isCommentBanner mirrors tsreader's isBanner (jsdoc.go).
func isCommentBanner(line string) bool {
	left := len(line) - len(strings.TrimLeft(line, commentRuleRunes))
	right := len(line) - len(strings.TrimRight(line, commentRuleRunes))
	if left < 3 || right < 3 || left+right >= len(line) {
		return false
	}
	title := line[left : len(line)-right]
	return strings.HasPrefix(title, " ") && strings.HasSuffix(title, " ") && strings.TrimSpace(title) != ""
}

var identifierRe = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

// ident validates a name renders as a bare TypeScript identifier.
func (e *emitter) ident(name, what string) string {
	if !identifierRe.MatchString(name) {
		e.failf("%s %q is not a valid TypeScript identifier", what, name)
	}
	return name
}

// quote renders a TypeScript double-quoted string literal.
func quote(s string) string {
	out := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`, "\r", `\r`, "\t", `\t`).Replace(s)
	return `"` + out + `"`
}

// parentOf returns the parent type a graph member names, or "".
func parentOf(member *ir.GraphMemberConfig) string {
	if member.Parent == nil {
		return ""
	}
	return member.Parent.Of
}
