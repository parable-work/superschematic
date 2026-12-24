package generator

import (
	"encoding/json"

	"github.com/parable-work/superschematic/internal/generator/cigen"
	"github.com/parable-work/superschematic/internal/generator/memorystoregen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/sitegen"
	"github.com/parable-work/superschematic/internal/generator/stackgen"
	"github.com/parable-work/superschematic/internal/generator/tasksgen"
	"github.com/parable-work/superschematic/internal/stack/generic"
	"github.com/parable-work/superschematic/internal/stack/local"
	inttasks "github.com/parable-work/superschematic/internal/tasks"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// sqlOutputSchema is the JSON Schema of outputs.sql. registry.ParseOutputs
// checks the dialects themselves, so it can say why it refuses a list.
var sqlOutputSchema = json.RawMessage(`{
	"type": "object",
	"additionalProperties": false,
	"properties": {
		"migrationsDir": {"type": "string"},
		"viewOwner": {"type": "string", "pattern": "^[a-z][a-z0-9_]*$"},
		"viewOwners": {
			"type": "object",
			"propertyNames": {"pattern": "^[a-z][a-z0-9_]*$"},
			"additionalProperties": {"type": "string", "pattern": "^[a-z][a-z0-9_]*$"}
		},
		"sourceSchema": {"type": "string", "pattern": "^[a-z][a-z0-9_]*$"},
		"dialects": {"type": "array", "items": {"type": "string"}},
		"encryption": {
			"type": "object",
			"additionalProperties": false,
			"required": ["key"],
			"properties": {"key": {"type": "string"}}
		},
		"systemActor": {
			"type": "object",
			"additionalProperties": false,
			"required": ["id"],
			"properties": {
				"id": {"type": "string", "pattern": "^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$"},
				"name": {"type": "string", "minLength": 1}
			}
		},
		"requireUpdatedBy": {"type": "boolean"},
		"importPermission": {"type": "string", "minLength": 1},
		"conformanceTrace": {"type": "boolean"},
		"search": {
			"type": "object",
			"additionalProperties": false,
			"properties": {"foldDiacritics": {"type": "boolean"}, "environment": {"type": "boolean"}, "environmentIndex": {"type": "boolean"}}
		},
		"behaviorWake": {
			"type": "object",
			"additionalProperties": false,
			"required": ["schema"],
			"properties": {"schema": {"type": "string", "pattern": "^[a-z_][a-z0-9_]*$", "maxLength": 63}}
		},
		"rowRuleViews": {
			"type": "object",
			"additionalProperties": {
				"type": "object",
				"additionalProperties": false,
				"anyOf": [
					{"required": ["by"]},
					{"required": ["overridePermission"]}
				],
				"properties": {
					"by": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}},
					"overridePermission": {"type": "string", "minLength": 1}
				}
			}
		},
		"defaultRowRulePermission": {"type": "string", "minLength": 1}
	}
}`)

// ciOutputSchema is the JSON Schema of outputs.ci: each key a CI
// renderer's name, each value its options. registry.ParseOutputs checks the
// names against the registered renderers, the branch, the install
// directory and the Rust codegen backend (so its refusal names the choices).
// TestCoreOutputSchemasHoldThePublishedMembers holds its members to
// schema-config's CiRendererConfig.
var ciOutputSchema = json.RawMessage(`{
	"type": "object",
	"minProperties": 1,
	"additionalProperties": {
		"type": "object",
		"additionalProperties": false,
		"properties": {
			"branch": {"type": "string", "minLength": 1},
			"install": {"type": "string", "minLength": 1},
			"rustCodegen": {"type": "string", "minLength": 1}
		}
	}
}`)

// typesGenerator is the name of the core generator behind outputs.types.
const typesGenerator = "types"

// ormGenerator is the name of the core generator of the Go ORM.
const ormGenerator = "orm"

// RegisterCore adds the core generators to reg, the core's one target,
// `local`, with its platforms, connectors and provisioner
// (internal/stack/local), which a binary with no extension linked runs
// `stack dev` on, and the core's one CI renderer, `github` (D47). The kinds
// are registered by registry.New; this half lives here because the
// generator closures call the dispatch methods of this package, and the
// local target's provisioner plans migrations with sqlmigrate, which
// registry cannot import. Core registers no documents and no build-all
// hooks; extensions do.
//
// Registration order fixes Registry.OutputKeys: types, sql, api, sdk, ci is
// the order the ParseOutputs error lists.
func RegisterCore(reg *registry.Registry) error {
	specs := []registry.GeneratorSpec{
		{
			Name:      typesGenerator,
			OutputKey: "types",
			// Each language's types write <T>Behaviors for a type of a
			// General schema that composes behaviors with @behavior: each
			// behavior's fields as a read returns them, narrowed by the
			// type's config (D16). A table whose fields are behaviors
			// (D103) holds their owned fields as fields of its own, and its
			// TypeScript repositories read them and run the behaviors'
			// operations through the core.
			RendersFieldBehaviors: true,
			Dirs: func(c registry.GenerateContext) []string {
				var dirs []string
				for _, lang := range c.Outputs.EnabledTypeLanguages() {
					dirs = append(dirs, TypesDir(c.Options.OutputRoot, lang, c.Config.Name))
				}
				return dirs
			},
			Generate: func(c registry.GenerateContext) error {
				return run{c}.generateTypes()
			},
		},
		{
			// SQL DDL and the Go ORM are implied by the DB kind; the outputs
			// block has no switch for them. outputs.sql places and owns the
			// generated projection view migrations and lists the dialects
			// the DDL is written for.
			Name:         "sql",
			OutputKey:    "sql",
			OutputSchema: sqlOutputSchema,
			// A table whose fields are behaviors gets their owned fields'
			// columns and @optimistic's _version (D103).
			RendersFieldBehaviors: true,
			Dirs: func(c registry.GenerateContext) []string {
				return []string{SQLDir(c.Options.OutputRoot, c.Config.Name)}
			},
			Generate: func(c registry.GenerateContext) error {
				r := run{c}
				return r.measure("output.sql", r.generateSQL)
			},
		},
		{
			Name: ormGenerator,
			// A table whose fields are behaviors (D103) is rendered: its
			// repository reads the owned fields, leaves them out of its
			// inputs and runs creates, updates, deletes and each use's
			// operations through the core.
			RendersFieldBehaviors: true,
			Dirs: func(c registry.GenerateContext) []string {
				return []string{ORMDir(c.Options.OutputRoot, c.Config.Name)}
			},
			Generate: func(c registry.GenerateContext) error {
				r := run{c}
				return r.measure("output.orm", r.generateORM)
			},
		},
		{
			Name:       "api",
			OutputKey:  "api",
			ReadsCalls: true,
			// A table whose fields are behaviors (D103) is rendered: the
			// API's types carry its owned fields, and its
			// @behaviorOperations sets' operations are generated handlers
			// that run them through the core.
			RendersFieldBehaviors: true,
			Dirs: func(c registry.GenerateContext) []string {
				dirs := []string{APIDir(c.Options.OutputRoot, c.Config.Name)}
				// The standalone package beside the server (#1098).
				if c.Outputs.APIStandalone() {
					dirs = append(dirs, StandaloneDir(c.Options.OutputRoot, c.Config.Name))
				}
				return dirs
			},
			Enabled: func(c registry.GenerateContext) (bool, string) {
				return c.Outputs.APIEnabled(), ""
			},
			Generate: func(c registry.GenerateContext) error {
				r := run{c}
				return r.measure("output.api", r.generateAPI)
			},
		},
		{
			Name:      "sdks",
			OutputKey: "sdk",
			// A table whose fields are behaviors (D103) is rendered: the
			// SDKs' types read its owned fields, which no generated input
			// carries, and each @behaviorOperations set's operations sit
			// under their field (sdk.order.status.transition).
			RendersFieldBehaviors: true,
			Dirs: func(c registry.GenerateContext) []string {
				var dirs []string
				for _, lang := range c.Outputs.EnabledSDKLanguages() {
					dirs = append(dirs, SDKDir(c.Options.OutputRoot, lang, c.Config.Name))
				}
				// The form and record models beside the TypeScript SDK (#699).
				if c.Outputs.SDKUI() {
					dirs = append(dirs, UIDir(c.Options.OutputRoot, LangTypeScript, c.Config.Name))
				}
				return dirs
			},
			Generate: func(c registry.GenerateContext) error {
				return run{c}.generateSDKs()
			},
		},
		{
			// The standalone env-var loader for schemas whose kind has no API
			// path; a no-op when the schema declares no @envVars class. Its
			// languages follow outputs.types (envLoaderLanguages).
			Name: "envConfig",
			// It reads the @envVars class alone, which composes no
			// behavior.
			RendersFieldBehaviors: true,
			Dirs: func(c registry.GenerateContext) []string {
				return []string{APIDir(c.Options.OutputRoot, c.Config.Name)}
			},
			Generate: func(c registry.GenerateContext) error {
				r := run{c}
				return r.measure("output.env-config", func() error {
					return r.generateEnvConfig(envLoaderLanguages(c.Outputs)...)
				})
			},
		},
		{
			// The Stack kind's one output: each environment of the stack,
			// resolved, at stack/<stack>/<environment>/environment.json
			// (docs/stack-model.md, section 5.1).
			Name:  stackgen.Name,
			Kinds: []string{string(ir.SchemaKindStack)},
			Dirs: func(c registry.GenerateContext) []string {
				return []string{stackgen.OutDir(c.Options.OutputRoot, c.Config.Name)}
			},
			Generate: func(c registry.GenerateContext) error {
				return run{c}.measure("output.stack", func() error { return stackgen.Generate(c) })
			},
		},
		{
			// The Go entrypoint of each server of the stack, a module with
			// its Dockerfile at server/<stack>/<server>, and the scaffold of
			// each served API's implementation that is missing
			// (docs/stack-model.md, sections 8.1, 8.2 and 8.5).
			Name:         serverGenerator,
			Kinds:        []string{string(ir.SchemaKindStack)},
			OutputKey:    "server",
			OutputSchema: json.RawMessage(`{"type":"object","properties":{"enabled":{"type":"boolean"}},"additionalProperties":false}`),
			Dirs: func(c registry.GenerateContext) []string {
				if c.Outputs != nil && c.Outputs.Server != nil && !c.Outputs.Server.Enabled {
					return nil
				}
				return []string{servergen.StackDir(c.Options.OutputRoot, c.Config.Name)}
			},
			Generate: func(c registry.GenerateContext) error {
				r := run{c}
				return r.measure("output.server", r.generateServers)
			},
		},
		{
			// The MemoryStore kind's one generator (D75): the store's
			// inventory.json at memorystore/<service>, and the typed
			// definitions of each language outputs.types enables at
			// types/<lang>/<service> (internal/generator/memorystoregen).
			// It reads outputs.types, which the types generator claims,
			// and so takes no output key of its own.
			Name:  memorystoregen.Name,
			Kinds: []string{string(ir.SchemaKindMemoryStore)},
			Dirs: func(c registry.GenerateContext) []string {
				return memorystoregen.Dirs(c, TypesDir)
			},
			Generate: func(c registry.GenerateContext) error {
				return run{c}.measure("output.memorystore", func() error { return memorystoregen.Generate(c, TypesDir) })
			},
		},
		{
			// The Site kind's one output: the typed browser config in the
			// site's package at the naming file's [implementation_paths]
			// site template, which it scaffolds once when it is missing
			// (docs/stack-model.md, section 8.10, D55). It writes nothing
			// under the output root but the Bun workspace's root.
			Name:  sitegen.Name,
			Kinds: []string{string(ir.SchemaKindSite)},
			Dirs:  func(registry.GenerateContext) []string { return nil },
			Generate: func(c registry.GenerateContext) error {
				r := run{c}
				return r.measure("output.site", r.generateSite)
			},
		},
		{
			// The stack's CI, by each renderer outputs.ci names, at
			// ci/<stack>/<renderer>, installed under the repository root
			// (docs/stack-model.md, section 11.3).
			Name:         cigen.Name,
			Kinds:        []string{string(ir.SchemaKindStack)},
			OutputKey:    cigen.Name,
			OutputSchema: ciOutputSchema,
			Dirs: func(c registry.GenerateContext) []string {
				return []string{cigen.OutDir(c.Options.OutputRoot, c.Config.Name)}
			},
			Enabled: cigen.Enabled,
			Generate: func(c registry.GenerateContext) error {
				return run{c}.measure("output.ci", func() error { return cigen.Generate(c) })
			},
		},
		{
			// The project's rules crate of a DB schema whose tables compose
			// a behavior a class or an extension declares with the Rust
			// crate that runs it on the core (D103's step 5):
			// rules/rust/<schema> (internal/generator/rulescore). It writes
			// nothing for a schema whose tables compose the core's
			// behaviors alone, which the stock core runs. It claims no
			// directory: whether it writes one depends on the schema,
			// which the build cache's surface (ExpectedOutputDirs) does not
			// read, and a claimed directory a schema leaves absent would
			// keep a cached service from being up to date. It removes the
			// crate itself when the schema no longer needs one.
			Name:                  rulescoreGenerator,
			Kinds:                 []string{string(ir.SchemaKindDB)},
			RendersFieldBehaviors: true,
			Generate: func(c registry.GenerateContext) error {
				return run{c}.measure("output.rules-rust", run{c}.generateRulesCore)
			},
		},
		{
			// The Tasks kind's one output: the task file, at
			// tasks/<service>/tasks.json, which the tasks-install hook
			// installs where outputs.tasks.install says (D203).
			Name:         tasksgen.Name,
			Kinds:        []string{string(ir.SchemaKindTasks)},
			OutputKey:    tasksgen.Name,
			OutputSchema: tasksgen.OutputSchema,
			Dirs: func(c registry.GenerateContext) []string {
				return []string{tasksgen.OutDir(c.Options.OutputRoot, c.Config.Name)}
			},
			Generate: func(c registry.GenerateContext) error {
				return run{c}.measure("output.tasks", func() error { return tasksgen.Generate(c) })
			},
		},
	}
	for _, spec := range specs {
		if err := reg.RegisterGenerator(spec); err != nil {
			return err
		}
	}
	if err := reg.RegisterCIRenderer(cigen.GitHub()); err != nil {
		return err
	}
	// The part of a task file the github renderer reads when it renders a
	// Tasks service: the workflow's triggers and each job's placement
	// (D203).
	if err := reg.RegisterTaskSection(cigen.GitHubTaskSection()); err != nil {
		return err
	}
	// The Tasks kind's input resolvers, `path` and `schema`, and the hook
	// that installs each Tasks service's file on every build-all (D203).
	if err := inttasks.Register(reg); err != nil {
		return err
	}
	if err := reg.RegisterBuildAllHook(tasksgen.Hook()); err != nil {
		return err
	}
	// The generic connector joins deployables of two providers that no
	// connector names (D63), so every binary that links a second target
	// can mix them.
	if err := generic.Register(reg); err != nil {
		return err
	}
	return local.Register(reg)
}

// envLoaderLanguages picks the languages of the standalone env-var loaders
// from outputs.types: Go when the Go types are on, Rust when the Rust types
// are, both when both are, and none (the values schema alone) when neither
// is. The Go loader requires, replaces and imports the Go types module, so
// without that module it could not compile. The TypeScript and Python
// loaders are not standalone: generateTSTypes and generatePyTypes write them
// into their types packages.
func envLoaderLanguages(outputs *registry.Outputs) []string {
	var languages []string
	for _, lang := range []string{LangGo, LangRust} {
		if outputs.TypesEnabled(lang) {
			languages = append(languages, lang)
		}
	}
	return languages
}
