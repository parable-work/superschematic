package generator

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/stackgen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/loader/verify"
	"github.com/parable-work/superschematic/internal/stack"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// CheckPreflight runs, for one loaded service, the checks a build makes of
// the schema and the configs before or while its generators run, without
// generating or writing any files (D72, #649), so check reports what only a
// build reported:
//   - behaviors an enabled generator does not render (refuseBehaviors,
//     refuseImportedBehaviorTypes, D103);
//   - types dependencies (refuseMissingDependencyTypes): each language in
//     outputs.types must be enabled in every dependency whose types the
//     service imports;
//   - API server dependencies (when outputs.api is enabled): Go, TypeScript,
//     and Rust server requirements on their database's outputs.types.<lang>
//     and each called API's outputs.sdk.<lang>;
//   - the keys of Encrypted<T> fields (D85): a DB service's config names
//     one, and each API server that opens the DB's ORM holds that secret in
//     its @envVars (checkEncryptionKeys);
//   - a Formulas field that gives its source (#1314): a Go API server has
//     no evaluator to run one, and a Rust one takes it from a checkout
//     (checkFormulaSources);
//   - an API's @erasureOperations over a database that lists sqlite first,
//     which no runtime has an erasure store for (checkErasure);
//   - a Stack service's environments (checkStack, #1130): each resolves as
//     the stack generator resolves it, a provider of each runtime feature
//     its APIs use among the checks, with nothing written.
//
// Dependencies absent from opts.DependencyConfig are skipped rather than
// failing.
func CheckPreflight(schema *ir.Schema, cfg *schemaconfig.SchemaConfig, opts Options) error {
	if schema == nil || cfg == nil {
		return nil
	}
	opts.Naming = opts.Naming.OrDefault()
	if opts.Registry == nil {
		core, err := assembleCore(opts.Naming)
		if err != nil {
			return fmt.Errorf("generator: no registry given and the core alone cannot serve the naming: %w", err)
		}
		opts.Registry = core
	}
	reg := opts.Registry

	outputs, err := registry.ParseOutputs(cfg.Outputs, reg)
	if err != nil {
		return fmt.Errorf("schema config for %s: %w", cfg.Name, err)
	}
	kind, ok := reg.Kind(string(schema.Kind))
	if !ok {
		return nil
	}
	if err := refuseORMWithoutGoTypes(kind.Name, outputs, reg); err != nil {
		return fmt.Errorf("schema config for %s: %w", cfg.Name, err)
	}

	r, _ := newRun(schema, cfg, outputs, opts, reg)
	pipeline := reg.Pipeline(kind.Name)
	enabled := make([]registry.GeneratorSpec, 0, len(pipeline))
	for _, gen := range pipeline {
		if gen.Enabled != nil {
			if ok, _ := gen.Enabled(r.GenerateContext); !ok {
				continue
			}
		}
		enabled = append(enabled, gen)
	}

	var problems []error
	// The build refuses a behavior an enabled generator does not render
	// before any generator runs, so a refusal here ends the run as it would
	// end the build.
	if err := r.refuseBehaviors(enabled); err != nil {
		return err
	}
	if err := r.refuseImportedBehaviorTypes(enabled); err != nil {
		return err
	}
	if err := r.refuseMissingDependencyTypes(enabled); err != nil {
		problems = append(problems, err)
	}
	if err := r.checkAPIDependencyOutputs(); err != nil {
		problems = append(problems, err)
	}
	if err := r.checkEncryptionKeys(enabled); err != nil {
		problems = append(problems, err)
	}
	if err := r.checkFormulaSources(); err != nil {
		problems = append(problems, err)
	}
	if err := r.checkShareServed(); err != nil {
		problems = append(problems, err)
	}
	if err := r.checkWebhookEndpointsServed(); err != nil {
		problems = append(problems, err)
	}
	if err := r.checkErasure(); err != nil {
		problems = append(problems, err)
	}
	if err := r.checkStack(); err != nil {
		problems = append(problems, err)
	}
	return errors.Join(problems...)
}

// shareServers are the languages whose generated server and runtime hold a
// caller to public rows, share links and guests, and run the operations of
// @shareLinkOperations and @invitationOperations and the row feature
// mentions (#1360, #1348). A language joins once all of it is built.
var shareServers = map[string]bool{APILanguageGo: true, APILanguageRust: true, APILanguageTypeScript: true}

// checkShareServed refuses an API server of a language that is not one of
// shareServers, over a database with public rows, share links, invitations
// or guests, or with an operation that shares a row or lists whom it
// mentions. All of it decides who may read a row: a server that knew no
// guest would show one what is everyone's, so nothing is left to an
// implementation or served in part. The first such operation or table is
// named. A database the check cannot load is reported by its own check.
func (r run) checkShareServed() error {
	if r.Schema.Kind != ir.SchemaKindAPI || !r.Outputs.APIEnabled() || shareServers[r.Outputs.API.Language] {
		return nil
	}
	refuse := func(what, does string) error {
		return fmt.Errorf("schema %s: %s %s, and a %s server does not hold its callers to share links, guests and public rows yet (#1360)", r.Config.Name, what, does, r.Outputs.API.Language)
	}
	for _, set := range r.Schema.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			switch {
			case op == nil:
			case op.ShareLinkOperation != nil, op.InvitationOperation != nil:
				return refuse(set.Name+"."+op.Name, "shares a row")
			case op.RowFeatureOperation != nil && op.RowFeatureOperation.Operation == "mentions":
				return refuse(set.Name+"."+op.Name, "lists the people a row mentions")
			}
		}
	}
	db, _, ok := r.Schema.Database()
	if !ok {
		return nil
	}
	schema, err := r.LoadDependency(db)
	if err != nil || schema == nil {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		td, where := schema.Types[name], db+"'s "+name
		switch {
		case td == nil:
		case td.Audience != nil && td.Audience.Public:
			return refuse(where, "has public rows")
		case td.ShareLinks != nil, td.Invitations != nil:
			return refuse(where, "keeps who a row is shared with")
		case td.TenantMembers != nil && td.TenantMembers.Guests, td.User != nil && td.User.Guest != "":
			return refuse(where, "marks guests")
		}
	}
	return nil
}

// checkErasure refuses an API server whose @erasureOperations (#926) erase
// rows of a database that lists sqlite first: the erasure stores of the
// TypeScript, Go and Rust runtimes run on Postgres alone, so its routes
// would have nothing to run through.
func (r run) checkErasure() error {
	if r.Schema.Kind != ir.SchemaKindAPI || !r.Outputs.APIEnabled() {
		return nil
	}
	i := slices.IndexFunc(r.Schema.OperationSets, func(set *ir.OperationSet) bool { return set != nil && set.IsErasureOperations() })
	if i < 0 {
		return nil
	}
	db, _, ok := r.Schema.Database()
	if !ok {
		return nil
	}
	return r.checkDependencyOutput(db, func(o *registry.Outputs) bool { return o.SQLDialects()[0] != registry.SQLDialectSQLite },
		"schema %s: %s declares @erasureOperations (#926), and %s lists sqlite first in its outputs.sql.dialects: a server's erasure service runs on Postgres alone; list postgres first in %s's config, or remove the set",
		r.Config.Name, r.Schema.OperationSets[i].Name, db, db)
}

// checkFormulaSources refuses a Go API server over a database one of whose
// tables gives a Formulas field its source (#1314), and a Rust one whose
// naming file names no evaluator. The behaviors' core runs no function: a
// host with an evaluator runs a source, and there is one for TypeScript
// (@superschematic/formulas) and one for Rust (superschematic-formulas,
// unpublished, which the server depends on by path). Behind a server with
// none the field would never hold a value, so the build says so, as it
// refuses a Go or a Rust worker of event sinks (#1096). The first such
// field is reported, tables in name order and fields in name order. A
// database the check cannot load is reported by its own check.
func (r run) checkFormulaSources() error {
	if r.Schema.Kind != ir.SchemaKindAPI || !r.Outputs.APIEnabled() {
		return nil
	}
	language := map[string]string{APILanguageGo: "Go", APILanguageRust: "Rust"}[r.Outputs.API.Language]
	if language == "" {
		return nil
	}
	db, _, ok := r.Schema.Database()
	if !ok {
		return nil
	}
	schema, err := r.LoadDependency(db)
	if err != nil || schema == nil {
		return nil
	}
	if table, field, ok := firstFormulaSource(schema); ok {
		if language == "Rust" {
			return rustFormulaPaths(r.Options.Paths, fmt.Sprintf("schema %s: its Rust server opens %s, whose %s.%s gives its formula's source (#1314)", r.Config.Name, db, table, field))
		}
		return fmt.Errorf("schema %s: its %s server opens %s, whose %s.%s gives its formula's source (#1314), which a host with an evaluator runs: a %s server has none, so the field would never hold a value; name a function for the field and settle it from the implementation, or serve %s in TypeScript or Rust, whose servers have one",
			r.Config.Name, language, db, table, field, language, r.Config.Name)
	}
	return nil
}

// rustFormulaPaths refuses a Rust server that settles formulas' sources
// (#1314) when the naming file leaves unset a crate it does so with, both
// unpublished: the behaviors' adapter and the evaluator.
func rustFormulaPaths(paths naming.LocalPaths, what string) error {
	for _, c := range []struct{ dir, crate, key, checkout string }{
		{paths.RulesAdapterRust, rustrestgen.RulesAdapterCrate, "rules_adapter_rust", "runtime/engine/rust/rules-adapter"},
		{paths.FormulasRust, servergen.FormulasCrate, "formulas_rust", "runtime/engine/rust/formulas"},
	} {
		if c.dir == "" {
			return fmt.Errorf("%s, which the server settles through %s, an unpublished crate the naming file's [paths] %s names, and it is unset; set it to a superschematic checkout's %s, or name a function for the field and settle it from the implementation", what, c.crate, c.key, c.checkout)
		}
	}
	return nil
}

// firstFormulaSource is the first Formulas field of schema's tables that
// gives its source (#1314), tables in name order and fields in name order:
// what a Go server is refused for, and what a TypeScript or a Rust server
// makes its evaluator for.
func firstFormulaSource(schema *ir.Schema) (table, field string, ok bool) {
	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		td := schema.Types[name]
		if td == nil {
			continue
		}
		for _, ref := range td.Behaviors {
			if ref.Name != "Formulas" || len(ref.Config) == 0 {
				continue
			}
			var config struct {
				Fields map[string]struct {
					Source *string `json:"source"`
				} `json:"fields"`
			}
			if json.Unmarshal(ref.Config, &config) != nil {
				continue
			}
			for _, field := range slices.Sorted(maps.Keys(config.Fields)) {
				if config.Fields[field].Source != nil {
					return td.Name, field, true
				}
			}
		}
	}
	return "", "", false
}

// checkStack resolves every environment of the stack a Stack service
// declares, as the stack generator does before it writes them
// (stackgen.Resolve), and writes nothing (#1130). Resolution reads the
// declared stack and the facts of the services it reaches, nothing a
// generator built, so each refusal it makes is the build's: each is a
// diagnostic at the file that declares the stack. What reads a built
// output (an app's extensions, the server entrypoints) stays the build's.
func (r run) checkStack() error {
	_, err := r.resolveStack()
	if err == nil {
		return nil
	}
	file := stackFile(r.Schema)
	var problems []error
	for _, failure := range unjoin(err) {
		var errs *stack.Errors
		if !errors.As(failure, &errs) {
			problems = append(problems, failure)
			continue
		}
		for _, e := range errs.List {
			problems = append(problems, &verify.Diagnostic{
				Severity: verify.SeverityError,
				File:     file,
				Msg:      fmt.Sprintf("stack %s environment %s does not resolve: %s: %s", errs.Stack, errs.Environment, e.Code, e.Message),
			})
		}
	}
	return errors.Join(problems...)
}

// CheckStackConflicts returns the warnings a build of a Stack service gives
// of two of its environments that could not be deployed beside each other
// (stack.Conflicts), each at the file that declares the stack, and writes
// nothing. A stack that does not resolve has none: CheckPreflight reports
// why it does not.
func CheckStackConflicts(schema *ir.Schema, cfg *schemaconfig.SchemaConfig, opts Options) []*verify.Diagnostic {
	if schema == nil || cfg == nil || schema.Kind != ir.SchemaKindStack || opts.Registry == nil {
		return nil
	}
	opts.Naming = opts.Naming.OrDefault()
	outputs, err := registry.ParseOutputs(cfg.Outputs, opts.Registry)
	if err != nil {
		return nil
	}
	r, _ := newRun(schema, cfg, outputs, opts, opts.Registry)
	envs, err := r.resolveStack()
	if err != nil {
		return nil
	}
	var out []*verify.Diagnostic
	for _, conflict := range stack.Conflicts(opts.Registry, envs) {
		out = append(out, &verify.Diagnostic{Severity: verify.SeverityWarning, File: stackFile(schema), Msg: conflict})
	}
	return out
}

// resolveStack resolves every environment of the stack a Stack service
// declares, and returns none for a service that declares no stack.
func (r run) resolveStack() ([]*ir.ResolvedEnvironment, error) {
	if r.Schema.Kind != ir.SchemaKindStack {
		return nil, nil
	}
	st := ir.StackOf(r.Schema)
	if st == nil {
		return nil, nil
	}
	c := r.GenerateContext
	if c.Options.LoadDependencyConfig == nil && c.Options.DependencyConfig != nil {
		known := c.Options.DependencyConfig
		c.Options.LoadDependencyConfig = func(name string) (*schemaconfig.SchemaConfig, error) {
			if cfg, ok := known(name); ok {
				return cfg, nil
			}
			return nil, fmt.Errorf("schema service %s not found", name)
		}
	}
	services, err := stackgen.Services(c, st)
	if err != nil {
		return nil, err
	}
	return stackgen.Resolve(c, st, services)
}

// stackFile is the file of schema's class that declares @stack, "" when
// none does.
func stackFile(schema *ir.Schema) string {
	for _, name := range slices.Sorted(maps.Keys(schema.Types)) {
		if td := schema.Types[name]; td != nil && td.Stack != nil {
			return td.Owner
		}
	}
	return ""
}

// unjoin is the errors err joins, or err alone.
func unjoin(err error) []error {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		return joined.Unwrap()
	}
	return []error{err}
}

// checkEncryptionKeys refuses what a build refuses of the keys of
// Encrypted<T> fields (D85), on the conditions the build meets them: a DB
// service's ORM (generateORM) refuses a config that names no key, and an
// API server that opens its database's ORM refuses an @envVars class that
// lacks the secret the database's config names (fieldKeysField): the Go
// server whenever it serves operations (goDeps), the TypeScript server when
// Deps.orm holds the database's repositories (typeScriptORM), and the Rust
// server when it serves table or row feature operations (rustFieldKeys).
func (r run) checkEncryptionKeys(enabled []registry.GeneratorSpec) error {
	switch r.Schema.Kind {
	case ir.SchemaKindDB:
		if slices.ContainsFunc(enabled, func(gen registry.GeneratorSpec) bool { return gen.Name == ormGenerator }) {
			return r.checkEncryptionKey()
		}
		return nil
	case ir.SchemaKindAPI:
	default:
		return nil
	}
	if !r.Outputs.APIEnabled() {
		return nil
	}
	db, _, ok := r.Schema.Database()
	if !ok {
		return nil
	}
	hasOps := slices.ContainsFunc(r.Schema.OperationSets, func(set *ir.OperationSet) bool {
		return set != nil && len(set.Operations) > 0
	})
	if !hasOps {
		return nil
	}
	// A database the check cannot load is reported by its own check.
	schema, err := r.LoadDependency(db)
	if err != nil {
		return nil
	}
	switch r.Outputs.API.Language {
	case APILanguageGo:
	case APILanguageTypeScript:
		if orm, err := r.typeScriptORM(db, ""); err != nil || orm == "" {
			return err
		}
	case APILanguageRust:
		return r.rustFieldKeys(db, &rustrestgen.DepsInfo{})
	default:
		return nil
	}
	_, err = r.fieldKeysField(db, schema)
	return err
}

// checkAPIDependencyOutputs checks the cross-service output switches an API
// server's generated package requires on its database and called APIs.
func (r run) checkAPIDependencyOutputs() error {
	if r.Schema.Kind != ir.SchemaKindAPI || !r.Outputs.APIEnabled() || r.Options.DependencyConfig == nil {
		return nil
	}
	hasOps := slices.ContainsFunc(r.Schema.OperationSets, func(set *ir.OperationSet) bool {
		return set != nil && len(set.Operations) > 0
	})
	var problems []error
	switch r.Outputs.API.Language {
	case APILanguageGo:
		if !hasOps {
			return nil
		}
		if db, _, ok := r.Schema.Database(); ok {
			if err := r.checkDependencyOutput(db, func(o *registry.Outputs) bool { return o.TypesEnabled(LangGo) },
				"generator: the Go server of %s holds the ORM of %s in its Deps, and %s generates none; enable outputs.types.%s in %s's config",
				r.Config.Name, db, db, LangGo, db); err != nil {
				problems = append(problems, err)
			}
		}
		for _, call := range r.Schema.Calls {
			if err := r.checkDependencyOutput(call.Name, func(o *registry.Outputs) bool { return o.SDKEnabled(LangGo) },
				"generator: the Go server of %s holds a client of %s in its Deps, and %s generates none; enable outputs.sdk.%s in %s's config",
				r.Config.Name, call.Name, call.Name, LangGo, call.Name); err != nil {
				problems = append(problems, err)
			}
		}
	case APILanguageTypeScript:
		if db, _, ok := r.Schema.Database(); ok {
			if len(r.Schema.Workers) > 0 || len(r.Schema.Derivers) > 0 {
				if err := r.checkTypeScriptQueuesOutputs(db); err != nil {
					problems = append(problems, err)
				}
			} else if hasOps && r.typeScriptNeedsORM() {
				if err := r.checkDependencyOutput(db, func(o *registry.Outputs) bool { return o.TypesEnabled(LangTypeScript) },
					"generator: the TypeScript server of %s runs its database operations through Deps.orm, the repositories %s's TypeScript types export, and %s generates none; enable outputs.types.%s in %s's config",
					r.Config.Name, db, db, LangTypeScript, db); err != nil {
					problems = append(problems, err)
				}
			}
		}
		if hasOps {
			for _, call := range r.Schema.Calls {
				if err := r.checkDependencyOutput(call.Name, func(o *registry.Outputs) bool { return o.SDKEnabled(LangTypeScript) },
					"generator: the TypeScript server of %s holds a client of %s in its Deps, and %s generates none; enable outputs.sdk.%s in %s's config",
					r.Config.Name, call.Name, call.Name, LangTypeScript, call.Name); err != nil {
					problems = append(problems, err)
				}
			}
		}
	case APILanguageRust:
		if db, _, ok := r.Schema.Database(); ok {
			if len(r.Schema.Workers) > 0 || len(r.Schema.Derivers) > 0 {
				if err := r.checkRustQueuesOutputs(db); err != nil {
					problems = append(problems, err)
				}
			} else if hasOps {
				if _, err := r.checkRustTableTypesOutputs(db); err != nil {
					problems = append(problems, err)
				}
			}
		}
		if hasOps {
			for _, call := range r.Schema.Calls {
				if err := r.checkDependencyOutput(call.Name, func(o *registry.Outputs) bool { return o.SDKEnabled(LangRust) },
					"generator: the Rust server of %s holds a client of %s in its Deps, and %s generates none; enable outputs.sdk.%s in %s's config",
					r.Config.Name, call.Name, call.Name, LangRust, call.Name); err != nil {
					problems = append(problems, err)
				}
			}
		}
	}
	return errors.Join(problems...)
}

// typeScriptNeedsORM reports whether a TypeScript API server requires
// Deps.orm (the repositories exported by its database's TypeScript types).
func (r run) typeScriptNeedsORM() bool {
	if r.Schema.HasTableOperations() {
		return true
	}
	return slices.ContainsFunc(r.Schema.OperationSets, func(set *ir.OperationSet) bool {
		return set != nil && (set.IsBehaviorOperations() ||
			set.IsGraphOperations() ||
			set.IsRowFeatureOperations() ||
			set.IsAccessGrantsOperations() ||
			set.IsShareLinkOperations() ||
			set.IsInvitationOperations() ||
			set.IsErasureOperations() ||
			set.IsTriageOperations() ||
			set.IsModerationOperations() ||
			set.IsImporter())
	})
}

// checkDependencyOutput verifies that service enables the output checked by
// enabled when its config is known via Options.DependencyConfig.
func (r run) checkDependencyOutput(service string, enabled func(*registry.Outputs) bool, format string, args ...any) error {
	if r.Options.DependencyConfig == nil {
		return nil
	}
	cfg, ok := r.Options.DependencyConfig(service)
	if !ok || cfg == nil {
		return nil
	}
	outputs, err := registry.ParseOutputs(cfg.Outputs, r.Registry)
	if err != nil {
		return fmt.Errorf("generator: schema config for %s: %w", service, err)
	}
	if !enabled(outputs) {
		return fmt.Errorf(format, args...)
	}
	return nil
}

// checkTypeScriptQueuesOutputs checks that db enables outputs.types.typescript
// for a TypeScript API with workers or derivers.
func (r run) checkTypeScriptQueuesOutputs(db string) error {
	if len(r.Schema.Workers) == 0 {
		return r.checkDependencyOutput(db, func(o *registry.Outputs) bool { return o.TypesEnabled(LangTypeScript) },
			"generator: the TypeScript derivers of %s fill types of %s, whose TypeScript types type their methods, and %s generates none; enable outputs.types.%s in %s's config (D74)",
			r.Config.Name, db, db, LangTypeScript, db)
	}
	return r.checkDependencyOutput(db, func(o *registry.Outputs) bool { return o.TypesEnabled(LangTypeScript) },
		"generator: the TypeScript workers of %s handle the queues of %s, whose TypeScript types declare the messages and the queues' definitions, and %s generates none; enable outputs.types.%s in %s's config (D53)",
		r.Config.Name, db, db, LangTypeScript, db)
}

// checkRustQueuesOutputs checks that db enables outputs.types.rust for a Rust
// API with workers or derivers.
func (r run) checkRustQueuesOutputs(db string) error {
	if len(r.Schema.Workers) == 0 {
		return r.checkDependencyOutput(db, func(o *registry.Outputs) bool { return o.TypesEnabled(LangRust) },
			"generator: the Rust derivers of %s fill tables of %s, whose Rust types type their methods, and %s generates none; enable outputs.types.%s in %s's config (D146)",
			r.Config.Name, db, db, LangRust, db)
	}
	return r.checkDependencyOutput(db, func(o *registry.Outputs) bool { return o.TypesEnabled(LangRust) },
		"generator: the Rust workers of %s handle the queues of %s, whose Rust types declare the messages and hold the queues' descriptors, and %s generates none; enable outputs.types.%s in %s's config (D65)",
		r.Config.Name, db, db, LangRust, db)
}

// checkRustTableTypesOutputs reports whether a Rust API needs its database's
// Rust types crate for table/graph/row/behavior/files/wiring features and
// verifies that db enables outputs.types.rust when its config is known.
func (r run) checkRustTableTypesOutputs(db string) (bool, error) {
	graphs := slices.ContainsFunc(r.Schema.OperationSets, func(set *ir.OperationSet) bool { return set != nil && set.IsGraphOperations() })
	rows := slices.ContainsFunc(r.Schema.OperationSets, func(set *ir.OperationSet) bool {
		return set != nil && (set.IsRowFeatureOperations() || set.IsAccessGrantsOperations() || set.IsShareLinkOperations() || set.IsInvitationOperations() || set.IsErasureOperations() || set.IsTriageOperations() || set.IsModerationOperations() || set.IsImporter())
	})
	files := r.rustFiles(db)
	held := false
	if slices.ContainsFunc(r.Schema.OperationSets, func(set *ir.OperationSet) bool { return set != nil && set.IsBehaviorOperations() }) {
		schema, err := r.LoadDependency(db)
		if err != nil {
			return false, fmt.Errorf("generator: load %s, the database of %s, whose behavior operations keep to their caller's reach: %w", db, r.Config.Name, err)
		}
		held = schema != nil && (len(schema.AudienceTables()) > 0 || schema.AccessGrantsTable() != nil)
	}
	if !r.Schema.HasTableOperations() && !graphs && !rows && !files && !held && !r.rustWires(db) {
		return false, nil
	}
	if r.Options.DependencyConfig != nil {
		if cfg, ok := r.Options.DependencyConfig(db); ok {
			outputs, err := registry.ParseOutputs(cfg.Outputs, r.Registry)
			if err != nil {
				return true, fmt.Errorf("generator: schema config for %s: %w", db, err)
			}
			if !outputs.TypesEnabled(LangRust) && files && !rows && !r.Schema.HasTableOperations() && !graphs {
				return true, fmt.Errorf("generator: the Rust server of %s runs the file processor's pass over the attachments of %s, which its Rust types hold, and %s generates none; enable outputs.types.%s in %s's config (#614)", r.Config.Name, db, db, LangRust, db)
			}
			if !outputs.TypesEnabled(LangRust) && rows && !r.Schema.HasTableOperations() && !graphs {
				return true, fmt.Errorf("generator: the Rust server of %s serves the references and files, or the active grants, of tables of %s through its repositories, which its Rust types hold, and %s generates none; enable outputs.types.%s in %s's config (#723, #735)", r.Config.Name, db, db, LangRust, db)
			}
			if !outputs.TypesEnabled(LangRust) && !r.Schema.HasTableOperations() && !graphs {
				return true, fmt.Errorf("generator: the Rust server of %s checks the caller's reach of the rows its behavior operations run on through the repositories of %s, whose rows keep to a caller and which its Rust types hold, and %s generates none; enable outputs.types.%s in %s's config (D156, D181)", r.Config.Name, db, db, LangRust, db)
			}
			if !outputs.TypesEnabled(LangRust) && !r.Schema.HasTableOperations() {
				return true, fmt.Errorf("generator: the Rust server of %s serves the operations of a version graph of %s through its facade, which its Rust types hold, and %s generates none; enable outputs.types.%s in %s's config (D138)", r.Config.Name, db, db, LangRust, db)
			}
			if !outputs.TypesEnabled(LangRust) {
				return true, fmt.Errorf("generator: the Rust server of %s serves its @tableOperation operations from the repositories of %s, which its Rust types hold, and %s generates none; enable outputs.types.%s in %s's config (D106, D116)", r.Config.Name, db, db, LangRust, db)
			}
		}
	}
	return true, nil
}
