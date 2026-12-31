package generator

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/gosdkgen"
	"github.com/parable-work/superschematic/internal/generator/goutil"
	"github.com/parable-work/superschematic/internal/generator/importplan"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/ormgen"
	"github.com/parable-work/superschematic/internal/generator/pygen"
	"github.com/parable-work/superschematic/internal/generator/pysdkgen"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/rustsdkgen"
	"github.com/parable-work/superschematic/internal/generator/sdkgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/generator/tsuigen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	"github.com/parable-work/superschematic/internal/generator/typegen"
	"github.com/parable-work/superschematic/internal/loader/behaviorops"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/loader/verify"
	"github.com/parable-work/superschematic/internal/queryverify"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Per-artifact generation steps, one per output kind. Steps record an output
// as skipped when the schema cannot produce it (e.g. an SDK for a schema with
// no operations) so `superschematic build` reports the full requested surface.

// generateTypes runs the per-language type-library generators selected by
// outputs.types.
func (r run) generateTypes() error {
	for _, lang := range r.Outputs.EnabledTypeLanguages() {
		switch lang {
		case "go":
			if err := r.measure("output.types-go", r.generateGoTypes); err != nil {
				return err
			}
		case "typescript":
			if err := r.measure("output.types-typescript", r.generateTSTypes); err != nil {
				return err
			}
		case "python":
			if err := r.measure("output.types-python", r.generatePyTypes); err != nil {
				return err
			}
		case "rust":
			if err := r.measure("output.types-rust", r.generateRustTypes); err != nil {
				return err
			}
		default:
			r.Skip("types-" + lang)
		}
	}
	return nil
}

func codegenProfilePrefixes(outputPhase string) []string {
	return []string{"generator.codegen", "generator." + outputPhase + ".codegen"}
}

// loadDependencySchemas loads the IR for every declared service dependency,
// keyed by service name. Generators use these to classify imported symbols.
func (r run) loadDependencySchemas() (map[string]*ir.Schema, error) {
	done := r.Options.Profile.Start("generator.load-dependencies")
	defer done()

	if len(r.Config.Dependencies) == 0 {
		return nil, nil
	}

	deps := make(map[string]*ir.Schema, len(r.Config.Dependencies))
	for _, dep := range r.Config.Dependencies {
		depSchema, err := r.LoadDependency(dep.Name)
		if err != nil {
			if r.Options.LoadDependency == nil {
				return nil, fmt.Errorf("generator: schema %s declares dependencies but no dependency loader is configured", r.Config.Name)
			}
			return nil, fmt.Errorf("generator: load dependency %s: %w", dep.Name, err)
		}
		deps[dep.Name] = depSchema
	}
	return deps, nil
}

// goTypesClosure returns the module paths of the Go types modules the types
// module of schema imports, directly or through one another, sorted. Go
// takes no replace directive from a dependency's go.mod, so every generated
// Go module built on that types module requires and replaces each of them
// itself; otherwise a local build fetches the next hop from the network.
// The walk follows each schema's IR imports and keeps the dependencies
// typegen imports a module for (typegen.ImportedDependencies).
func (r run) goTypesClosure(schema *ir.Schema) ([]string, error) {
	seen := map[string]bool{schema.Name: true}
	var modules []string
	for queue := []*ir.Schema{schema}; len(queue) > 0; queue = queue[1:] {
		current := queue[0]
		deps := make(map[string]*ir.Schema, len(current.Imports))
		for _, imp := range current.Imports {
			name := typegen.DependencyServiceName(imp.Package)
			if deps[name] != nil {
				continue
			}
			dep, err := r.LoadDependency(name)
			if err != nil {
				return nil, fmt.Errorf("generator: load dependency %s of %s: %w", name, current.Name, err)
			}
			deps[name] = dep
		}
		imported, err := typegen.ImportedDependencies(current, deps)
		if err != nil {
			return nil, fmt.Errorf("generator: go types imports of %s: %w", current.Name, err)
		}
		for _, name := range imported {
			if seen[name] {
				continue
			}
			seen[name] = true
			modules = append(modules, r.Options.Naming.GoTypesModule(name))
			queue = append(queue, deps[name])
		}
	}
	sort.Strings(modules)
	return modules, nil
}

// runMemo is the state one generator run shares across its pipeline: the
// dependency IRs loaded so far and the API output apigen produced. The
// context's LoadDependency and APIOutput closures are its methods.
type runMemo struct {
	r                 run
	dependencySchemas map[string]*ir.Schema
	apiOutput         *apigen.APIOutput
	apiOutputReady    bool
	envConfig         *envgen.ConfigOutput
	envConfigReady    bool
}

// buildEnvConfig resolves the schema's @envVars contract once per run for
// the generators that derive configuration from it (the standalone env
// loader, document generators). Returns (nil, nil) when the schema declares
// no @envVars type.
func (m *runMemo) buildEnvConfig() (*envgen.ConfigOutput, error) {
	if m.envConfigReady {
		return m.envConfig, nil
	}
	r := m.r
	deps, err := r.loadDependencySchemas()
	if err != nil {
		return nil, err
	}
	output, err := envgen.GenerateWithOptions(r.Schema, envgen.Options{
		SchemaName:   r.Config.Name,
		Dependencies: deps,
		Naming:       r.Options.Naming,
	})
	if err != nil {
		return nil, fmt.Errorf("generator: env config for %s: %w", r.Config.Name, err)
	}
	m.envConfig = output
	m.envConfigReady = true
	return output, nil
}

func (m *runMemo) loadDependency(name string) (*ir.Schema, error) {
	if depSchema, ok := m.dependencySchemas[name]; ok {
		return depSchema, nil
	}
	if m.r.Options.LoadDependency == nil {
		return nil, fmt.Errorf("dependency loader is not configured")
	}
	depSchema, err := m.r.Options.LoadDependency(name)
	if err != nil {
		return nil, err
	}
	if m.dependencySchemas == nil {
		m.dependencySchemas = make(map[string]*ir.Schema)
	}
	m.dependencySchemas[name] = depSchema
	return depSchema, nil
}

// releasePins are the runtime modules every generated Go module takes from
// the module proxy, at the release that generates it: each no [paths] key
// names a checkout of (D47, amended). A binary built from a checkout pins
// none, and each go.mod requires them at versions only a checkout's
// replace resolves.
func (r run) releasePins() naming.Pins {
	return r.Options.Naming.ReleasePins(r.Options.Paths, r.Options.ReleaseInfo())
}

// generateGoTypes emits the Go type-library module.
func (r run) generateGoTypes() error {
	var deps map[string]*ir.Schema
	depModules := map[string]string{}
	var closure []string
	if err := r.measure("output.types-go.prepare", func() error {
		var err error
		deps, err = r.loadDependencySchemas()
		if err != nil {
			return err
		}
		depModules = make(map[string]string, len(deps))
		for name := range deps {
			depModules[name] = r.Options.Naming.GoTypesModule(name)
		}
		closure, err = r.goTypesClosure(r.Schema)
		return err
	}); err != nil {
		return err
	}

	projections, err := r.goCaptureProjections(deps)
	if err != nil {
		return fmt.Errorf("generator: go types for %s: %w", r.Config.Name, err)
	}
	var output *typegen.ModuleOutput
	if err := r.measure("output.types-go.generate", func() error {
		var err error
		output, err = typegen.Generate(r.Schema, typegen.Options{
			SchemaName:        r.Config.Name,
			ModulePath:        r.Options.Naming.GoTypesModule(r.Config.Name),
			Dependencies:      deps,
			DependencyModules: depModules,
			ModuleClosure:     closure,
			Naming:            r.Options.Naming,
			Registry:          r.Registry,
			Projections:       projections,
			Clock:             r.Options.Clock,
		})
		return err
	}); err != nil {
		return fmt.Errorf("generator: go types for %s: %w", r.Config.Name, err)
	}

	dir := TypesDir(r.Options.OutputRoot, "go", r.Config.Name)
	if err := r.measure("output.types-go.prepare", func() error {
		typegen.SetReleasePins(output, r.releasePins())
		return typegen.SetReplacePaths(output, r.Options.Paths, dir)
	}); err != nil {
		return fmt.Errorf("generator: go types for %s: %w", r.Config.Name, err)
	}
	if err := r.measure("output.types-go.write", func() error {
		return typegen.WriteTypesWithProfile(output, dir, r.Options.Profile, r.Options.SkipFormat, codegenProfilePrefixes("output.types-go")...)
	}); err != nil {
		return fmt.Errorf("generator: go types for %s: %w", r.Config.Name, err)
	}

	r.Done("types-go", dir)
	return nil
}

// goCaptureProjections renders the schema's @projection views as its
// create.sql does, with the build's SQL options, for the Go types'
// capture functions (D168). It renders none when the naming file's
// [go.projection_capture] table is off or the schema declares no view.
func (r run) goCaptureProjections(deps map[string]*ir.Schema) ([]sqlgen.ProjectionView, error) {
	if !r.Options.Naming.Go.ProjectionCapture.Enabled() || len(r.Schema.Projections()) == 0 {
		return nil, nil
	}
	ddl, err := sqlgen.Generate(r.Schema, SQLOptions(r.Config, r.Outputs, deps, r.Options.Naming))
	if err != nil {
		return nil, fmt.Errorf("projection capture: %w", err)
	}
	if ddl == nil {
		return nil, nil
	}
	return ddl.Projections, nil
}

// generateTSTypes emits the TypeScript type package.
func (r run) generateTSTypes() error {
	var deps map[string]*ir.Schema
	depPackages := map[string]string{}
	if err := r.measure("output.types-typescript.prepare", func() error {
		var err error
		deps, err = r.loadDependencySchemas()
		if err != nil {
			return err
		}
		depPackages = make(map[string]string, len(deps))
		for name := range deps {
			depPackages[name] = r.Options.Naming.NpmTypesPackage(name)
		}
		return nil
	}); err != nil {
		return err
	}

	var output *tsgen.ModuleOutput
	if err := r.measure("output.types-typescript.generate", func() error {
		var err error
		output, err = tsgen.Generate(r.Schema, tsgen.Options{
			SchemaName:         r.Config.Name,
			Dependencies:       deps,
			DependencyPackages: depPackages,
			Naming:             r.Options.Naming,
			Registry:           r.Registry,
			SQLite:             r.Outputs.SQLDialect(registry.SQLDialectSQLite),
			NoPostgres:         !r.Outputs.SQLDialect(registry.SQLDialectPostgres),
			Actor:              r.ormActor(),
			Clock:              r.Options.Clock,
			ConformanceTrace:   r.Outputs.SQLConformanceTrace(),
		})
		return err
	}); err != nil {
		return fmt.Errorf("generator: typescript types for %s: %w", r.Config.Name, err)
	}

	dir := TypesDir(r.Options.OutputRoot, "typescript", r.Config.Name)
	if err := r.measure("output.types-typescript.prepare", func() error {
		if err := tsgen.SetScalarLibSpec(output, r.Options.Paths, dir); err != nil {
			return err
		}
		return tsgen.SetVersionGraphLibSpec(output, r.Options.Paths, dir)
	}); err != nil {
		return fmt.Errorf("generator: typescript types for %s: %w", r.Config.Name, err)
	}
	if err := r.measure("output.types-typescript.write", func() error {
		if err := tsgen.WriteTypesWithProfile(output, dir, r.Options.Profile, r.Options.SkipFormat, codegenProfilePrefixes("output.types-typescript")...); err != nil {
			return err
		}
		// Sibling packages resolve each other through workspace:*, so the
		// output root is a Bun workspace root (see tsgen.WorkspaceRoot).
		return r.writeTypeScriptWorkspace()
	}); err != nil {
		return fmt.Errorf("generator: typescript types for %s: %w", r.Config.Name, err)
	}
	r.Done("types-typescript", dir)

	// An @envVars class also gets its TypeScript env loader, config.ts, in
	// the same package; tsgen exports it as "./config".
	if !output.HasEnvConfig {
		return nil
	}
	if err := r.measure("output.types-typescript.env-config", func() error {
		envOutput, err := envgen.GenerateWithOptions(r.Schema, envgen.Options{
			SchemaName:   r.Config.Name,
			Dependencies: deps,
			Naming:       r.Options.Naming,
		})
		if err != nil {
			return err
		}
		return envgen.WriteTypeScriptConfig(envOutput, dir)
	}); err != nil {
		return fmt.Errorf("generator: typescript env config for %s: %w", r.Config.Name, err)
	}
	r.Done("env-config-typescript", dir)
	return nil
}

// pyTypes is the Python type package of the run's schema as generatePyTypes
// writes it, and the dependency schemas it read.
func (r run) pyTypes() (*pygen.ModuleOutput, map[string]*ir.Schema, error) {
	deps, err := r.loadDependencySchemas()
	if err != nil {
		return nil, nil, err
	}
	output, err := pygen.Generate(r.Schema, pygen.Options{
		SchemaName:       r.Config.Name,
		Dependencies:     deps,
		Naming:           r.Options.Naming,
		Registry:         r.Registry,
		ImportPermission: r.Outputs.ImportPermission(),
		Clock:            r.Options.Clock,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("generator: python types for %s: %w", r.Config.Name, err)
	}
	return output, deps, nil
}

// PydanticModelJSONSchema is the JSON Schema of typeName, a model of the
// Python type package the types generator writes for the service c
// generates: the bytes Python writes for the model's
// model_json_schema(by_alias=True) with $schema added, through
// json.dumps(indent=2, sort_keys=True) and a final newline
// (pygen.PydanticModelJSONSchema, which lists the shapes it supports and
// refuses the rest). It is an error when the service generates no Python
// types, since there is then no model the schema is of. An extension that
// ships a model's schema beside the types (a Prefect deployment's
// parameter schema, say) reads it here.
func PydanticModelJSONSchema(c registry.GenerateContext, typeName string) ([]byte, error) {
	r := run{c}
	if !r.Outputs.TypesEnabled("python") {
		return nil, fmt.Errorf("generator: the Pydantic schema of %s: %s generates no Python types", typeName, r.Config.Name)
	}
	output, _, err := r.pyTypes()
	if err != nil {
		return nil, err
	}
	encoded, err := pygen.PydanticModelJSONSchema(output, typeName)
	if err != nil {
		return nil, fmt.Errorf("generator: %s: %w", r.Config.Name, err)
	}
	return encoded, nil
}

// PythonTypesModuleDir is the directory of the module the types generator
// writes the Python types of the service c generates into: the one named
// after the service inside TypesDir(root, "python", service), which holds
// __init__.py and types.py and which Python imports. A file an extension
// ships with the package goes here.
func PythonTypesModuleDir(c registry.GenerateContext) string {
	return filepath.Join(TypesDir(c.Options.OutputRoot, "python", c.Config.Name), pygen.ModuleNameFor(c.Config.Name, c.Options.Naming))
}

// generatePyTypes emits the Python type package.
func (r run) generatePyTypes() error {
	output, deps, err := r.pyTypes()
	if err != nil {
		return err
	}

	dir := TypesDir(r.Options.OutputRoot, "python", r.Config.Name)
	if err := pygen.SetVersionGraphPath(output, r.Options.Paths, dir); err != nil {
		return fmt.Errorf("generator: python types for %s: %w", r.Config.Name, err)
	}
	if err := pygen.WriteTypes(output, dir); err != nil {
		return fmt.Errorf("generator: python types for %s: %w", r.Config.Name, err)
	}

	r.Done("types-python", dir)

	// An @envVars class also gets its Python env loader, config.py, in the
	// package's module directory; a service imports it as <module>.config.
	envOutput, err := envgen.GenerateWithOptions(r.Schema, envgen.Options{
		SchemaName:   r.Config.Name,
		Dependencies: deps,
		Naming:       r.Options.Naming,
	})
	if err != nil {
		return fmt.Errorf("generator: python env config for %s: %w", r.Config.Name, err)
	}
	if envOutput == nil || envOutput.TypeName == "" {
		return nil
	}
	moduleDir := filepath.Join(dir, output.PythonModuleName)
	if err := r.measure("output.types-python.env-config", func() error {
		return envgen.WritePythonConfig(envOutput, moduleDir, pygen.ScalarSymbols(output))
	}); err != nil {
		return fmt.Errorf("generator: python env config for %s: %w", r.Config.Name, err)
	}
	r.Done("env-config-python", moduleDir)
	return nil
}

// generateRustTypes emits the Rust type crate.
func (r run) generateRustTypes() error {
	deps, err := r.loadDependencySchemas()
	if err != nil {
		return err
	}

	depCrates := make(map[string]string, len(deps))
	for name := range deps {
		depCrates[name] = r.Options.Naming.RustTypesCrate(name)
	}

	output, err := rustgen.Generate(r.Schema, rustgen.Options{
		SchemaName:       r.Config.Name,
		Dependencies:     deps,
		DependencyCrates: depCrates,
		Naming:           r.Options.Naming,
		Registry:         r.Registry,
		SQLite:           r.Outputs.SQLDialect(registry.SQLDialectSQLite),
		Actor:            r.ormActor(),
		Clock:            r.Options.Clock,
		ConformanceTrace: r.Outputs.SQLConformanceTrace(),
	})
	if err != nil {
		return fmt.Errorf("generator: rust types for %s: %w", r.Config.Name, err)
	}

	dir := TypesDir(r.Options.OutputRoot, "rust", r.Config.Name)
	if err := rustgen.SetLocalPaths(output, r.Options.Paths, dir); err != nil {
		return fmt.Errorf("generator: rust types for %s: %w", r.Config.Name, err)
	}
	// The repositories write a table that composes behaviors through the
	// core (D103, D116), by two unpublished crates the naming file names;
	// without them the crate binds no core, and such a write is refused.
	if output.ORM != nil && output.ORM.Rules && !output.BindsRules() {
		r.Warnf("%s: the Rust repositories of %s write no row: each composes behaviors (D103), which they run through %s and %s, unpublished crates the naming file's [paths] rules_adapter_rust and rules_behaviors_rust name, and one is unset; set them to a superschematic checkout's runtime/engine/rust/rules-adapter and runtime/engine/rust/rules-behaviors, or a create, an update and a delete of such a row are refused (D116)",
			r.Config.Name, joinAnd(output.ORM.RulesTables), rustgen.RulesAdapterCrate, rustgen.RulesBehaviorsCrate)
	}
	if err := rustgen.WriteTypes(output, dir); err != nil {
		return fmt.Errorf("generator: rust types for %s: %w", r.Config.Name, err)
	}

	r.Done("types-rust", dir)
	return nil
}

// generateSQL emits SQL DDL for DB schemas.
func (r run) generateSQL() error {
	deps, err := r.loadDependencySchemas()
	if err != nil {
		return err
	}
	opts := SQLOptions(r.Config, r.Outputs, deps, r.Options.Naming)
	opts.Clock = r.Options.Clock
	output, err := sqlgen.Generate(r.Schema, opts)
	if err != nil {
		return fmt.Errorf("generator: sql for %s: %w", r.Config.Name, err)
	}
	if output == nil {
		r.Skip("sql")
		return nil
	}
	// A projection's migration, once built, is never rewritten (D102): the
	// service's projections.lock records the files each stamp names, and a
	// stamp whose files would change fails the build before it writes.
	var stamps *ProjectionsLock
	var stampsChanged bool
	// A re-stamped view's down migration replays its earlier migration
	// from the service's own migrations directory (D128).
	if err := sqlgen.ReplayPreviousViews(output.Projections, ownMigrationsDir(r.Options.ServicePath, r.Outputs)); err != nil {
		return fmt.Errorf("generator: sql for %s: %w", r.Config.Name, err)
	}
	if r.Options.ServicePath != "" {
		stamps, stampsChanged, err = checkProjectionStamps(r.Options.ServicePath, ownMigrationsDir(r.Options.ServicePath, r.Outputs), output.Projections, r.Options.RewriteMigrations)
		if err != nil {
			return fmt.Errorf("generator: sql for %s: %w", r.Config.Name, err)
		}
	}
	// A DB service's queries are the ones its queries.lock verified on
	// Postgres (D86); the build reads the lock and runs no database.
	if r.Options.ServicePath != "" {
		if err := queryverify.CheckLock(r.Options.ServicePath, r.Schema); err != nil {
			return fmt.Errorf("generator: sql for %s: %w", r.Config.Name, err)
		}
	}

	dir := SQLDir(r.Options.OutputRoot, r.Config.Name)
	if err := sqlgen.WriteDDL(output, dir); err != nil {
		return fmt.Errorf("generator: sql for %s: %w", r.Config.Name, err)
	}

	// Projection migrations land next to the service's hand-written ones
	// when outputs.sql.migrationsDir says where those are; otherwise they
	// stay under the output root.
	migrationsDir := filepath.Join(dir, sqlgen.ProjectionsSubdir, "migrations")
	if subdir := r.Outputs.SQLMigrationsDir(); subdir != "" {
		if r.Options.ServicePath == "" {
			return fmt.Errorf("generator: sql for %s: outputs.sql.migrationsDir needs the service path", r.Config.Name)
		}
		migrationsDir = filepath.Join(r.Options.ServicePath, filepath.FromSlash(subdir))
	}
	if err := sqlgen.WriteProjections(r.Schema, output, dir, migrationsDir); err != nil {
		return fmt.Errorf("generator: sql projections for %s: %w", r.Config.Name, err)
	}
	if len(output.Projections) > 0 {
		r.Logf("  + sql projections: %d view migration(s) in %s\n", len(output.Projections), migrationsDir)
	}
	if stampsChanged {
		path := filepath.Join(r.Options.ServicePath, ProjectionsLockFile)
		if err := WriteProjectionsLock(path, stamps); err != nil {
			return fmt.Errorf("generator: sql projections for %s: %w", r.Config.Name, err)
		}
		r.Logf("  + sql projections: recorded the migration stamps built in %s\n", path)
	}

	if r.Outputs.SQLDialect(registry.SQLDialectSQLite) {
		if err := writeSQLiteDDL(r.Schema, opts, dir); err != nil {
			return fmt.Errorf("generator: sql for %s: %w", r.Config.Name, err)
		}
	}

	r.Done("sql", dir)
	return nil
}

// SQLiteSubdir is the directory under the SQL output where the SQLite DDL
// is written, for a service whose outputs.sql.dialects lists sqlite.
const SQLiteSubdir = "sqlite"

// writeSQLiteDDL writes <dir>/sqlite/create.sql: the SQLite plan from an
// empty database, rendered as one script (D27). A schema that uses a
// feature the SQLite dialect does not support fails the build.
func writeSQLiteDDL(schema *ir.Schema, opts sqlgen.Options, dir string) error {
	model, err := sqlmigrate.BuildModel(schema, opts, sqlmigrate.SQLite)
	if err != nil {
		return err
	}
	script, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		return err
	}
	sqliteDir := filepath.Join(dir, SQLiteSubdir)
	if err := os.MkdirAll(sqliteDir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(sqliteDir, "create.sql"), []byte(script), 0o644)
}

// generateORM emits the Go ORM for DB schemas.
func (r run) generateORM() error {
	if err := r.checkEncryptionKey(); err != nil {
		return err
	}
	// Dependencies name the imported unions a JSONB field decodes through,
	// and their types modules get replace lines in the ORM's go.mod.
	deps, err := r.loadDependencySchemas()
	if err != nil {
		return fmt.Errorf("generator: load ORM dependencies for %s: %w", r.Config.Name, err)
	}
	closure, err := r.goTypesClosure(r.Schema)
	if err != nil {
		return err
	}
	var output *ormgen.ORMOutput
	if err := r.measure("output.orm.generate", func() error {
		var err error
		output, err = ormgen.Generate(r.Schema, ormgen.Options{
			SchemaName:       r.Config.Name,
			ModulePath:       r.Options.Naming.GoORMModule(r.Config.Name),
			TypesModule:      r.Options.Naming.GoTypesModule(r.Config.Name),
			Naming:           r.Options.Naming,
			Dependencies:     deps,
			ModuleClosure:    closure,
			SQLite:           r.Outputs.SQLDialect(registry.SQLDialectSQLite),
			Actor:            r.ormActor(),
			Registry:         r.Registry,
			Clock:            r.Options.Clock,
			ConformanceTrace: r.Outputs.SQLConformanceTrace(),
		})
		return err
	}); err != nil {
		return fmt.Errorf("generator: orm for %s: %w", r.Config.Name, err)
	}
	if output == nil {
		r.Skip("orm")
		return nil
	}

	dir := ORMDir(r.Options.OutputRoot, r.Config.Name)
	if err := r.measure("output.orm.prepare", func() error {
		ormgen.SetReleasePins(output, r.releasePins())
		return ormgen.SetReplacePaths(output, r.Options.Paths, dir)
	}); err != nil {
		return fmt.Errorf("generator: orm for %s: %w", r.Config.Name, err)
	}
	if err := r.measure("output.orm.write", func() error {
		return ormgen.WriteORMWithProfile(output, dir, r.Options.Profile, r.Options.SkipFormat, codegenProfilePrefixes("output.orm")...)
	}); err != nil {
		return fmt.Errorf("generator: orm for %s: %w", r.Config.Name, err)
	}

	r.Done("orm", dir)
	return nil
}

// warnGoTableOperationsUnserved warns of each @tableOperation the Go
// server writes no handler for yet (D106), with why: a projection, a view
// that holds more than single values, a default it cannot write. Each
// stays a method of the implementation's interface, to be written by
// hand, and the API's other table operations are served.
func (r run) warnGoTableOperationsUnserved() error {
	if !r.Schema.HasTableOperations() {
		return nil
	}
	output, err := r.APIOutput()
	if err != nil || output == nil {
		return err
	}
	unserved, err := apigen.UnservedTableOperations(output)
	if err != nil {
		return fmt.Errorf("generator: go api for %s: %w", r.Config.Name, err)
	}
	for _, op := range unserved {
		r.Warnf("%s: the Go server writes no handler for %s, a @tableOperation (D106): %s; it stays a method of the implementation's interface, to be written by hand, with the same route and types",
			r.Config.Name, op.Operation, op.Reason)
	}
	return nil
}

// generateAPI dispatches API server generation by implementation language.
func (r run) generateAPI() error {
	if proto := r.Outputs.API.Protocol; proto != APIProtocolREST {
		return fmt.Errorf("generator: schema %s requests unsupported API protocol %q", r.Config.Name, proto)
	}
	if !r.Outputs.APIStandalone() {
		// The standalone package an earlier build wrote goes when the
		// switch is off (#1098).
		if err := r.removeStandalone(); err != nil {
			return err
		}
	}
	// No runtime erases rows of a SQLite database (#926).
	if err := r.checkErasure(); err != nil {
		return fmt.Errorf("generator: %w", err)
	}
	// A Rust server runs a formula's source from a checkout alone (#1314).
	if err := r.checkFormulaSources(); err != nil {
		return fmt.Errorf("generator: %w", err)
	}
	if err := r.checkShareServed(); err != nil {
		return fmt.Errorf("generator: %w", err)
	}
	if err := r.checkWebhookEndpointsServed(); err != nil {
		return fmt.Errorf("generator: %w", err)
	}
	switch lang := r.Outputs.API.Language; lang {
	case APILanguageGo:
		if err := r.warnGoTableOperationsUnserved(); err != nil {
			return err
		}
		return r.generateGoAPI()
	case APILanguageRust:
		return r.generateRustAPI()
	case APILanguageTypeScript:
		return r.generateTypeScriptAPI()
	default:
		return fmt.Errorf("generator: schema %s requests unsupported API language %q (expected %s, %s, or %s)", r.Config.Name, lang, APILanguageGo, APILanguageRust, APILanguageTypeScript)
	}
}

// generateTypeScriptAPI emits the TypeScript (Hono) REST API package from the
// shared apigen output, with its Deps (deps.ts) and, when the API has a
// configuration, its EnvConfig and loadEnvConfig (config.ts): the @envVars
// settings, whose loader is config.ts in the generated types package
// (generateTSTypes), joined with the fields its edges derive (D51). The
// values-schema.json beside the package lists the settings and the derived
// fields. Under Options.ImplementationRoot it scaffolds a missing
// implementation.
func (r run) generateTypeScriptAPI() error {
	output, envOutput, err := r.typeScriptAPI()
	if err != nil {
		return err
	}
	dir := APIDir(r.Options.OutputRoot, r.Config.Name)
	if err := r.cleanForeignAPIDir(dir, APILanguageTypeScript); err != nil {
		return fmt.Errorf("generator: typescript api for %s: %w", r.Config.Name, err)
	}
	if output == nil && r.Outputs.APIStandalone() {
		return fmt.Errorf("generator: outputs.api.standalone is set on %s, which declares no operation: there is no API to bundle; remove standalone, or declare an operation", r.Config.Name)
	}
	if output != nil {
		if err := r.measure("output.api.write", func() error {
			if err := tsrestgen.WriteAPI(output, dir); err != nil {
				return err
			}
			if output.HasEnvConfig {
				if err := envgen.WriteTypeScriptEnvConfig(envOutput, dir); err != nil {
					return err
				}
			}
			if r.Outputs.APIStandalone() {
				// The standalone package (#1098), a member of the
				// workspace the root then lists.
				if err := r.generateStandalone(output); err != nil {
					return err
				}
			}
			return r.writeTypeScriptWorkspace()
		}); err != nil {
			return fmt.Errorf("generator: typescript api for %s: %w", r.Config.Name, err)
		}
		r.Done("api-typescript", dir)
		if r.Options.ImplementationRoot != "" {
			if err := r.measure("output.api.scaffold-implementation", func() error {
				return r.scaffoldTypeScriptImplementation(output, r.Options.ImplementationRoot)
			}); err != nil {
				return err
			}
		}
		if subdir := r.Outputs.API.ScaffoldsOutputDir; subdir != "" {
			scaffoldsDir := filepath.Join(r.Options.ServicePath, subdir)
			var scaffolds *codegen.ScaffoldResult
			if err := r.measure("output.api.write-scaffolds", func() error {
				var err error
				scaffolds, err = tsrestgen.WriteScaffolds(output, scaffoldsDir)
				return err
			}); err != nil {
				return fmt.Errorf("generator: typescript api scaffolds for %s: %w", r.Config.Name, err)
			}
			r.Logf("  + api scaffolds: %d created, %d skipped (existing) in %s\n",
				len(scaffolds.Generated), len(scaffolds.Skipped), scaffoldsDir)
		}
	}

	if envOutput == nil || (envOutput.TypeName == "" && len(envOutput.Derived) == 0 && envOutput.ListedCallersField == "" && !envOutput.ClientVersions) {
		return nil
	}
	if err := envgen.WriteValuesSchema(envOutput, dir); err != nil {
		return fmt.Errorf("generator: env config for %s: %w", r.Config.Name, err)
	}
	r.Done("env-values-schema", dir)
	return nil
}

// authDB is the schema the API's config names as its authDb, whose User
// table every server of the API and its TypeScript SDK read (D50): with
// one, a server authenticates with the identity runtime and the SDK takes a
// cookie session's credentials. It is nil when the config names no authDb
// or names the API itself, and nil when the build configures no dependency
// loader and the API serves none of the user model's routes, so a build
// that loads no dependency writes what it wrote before the model. Every
// other authDb that does not load is an error.
func (r run) authDB() (*ir.Schema, error) {
	name := r.Config.AuthDB
	if name == "" || name == r.Config.Name {
		return nil, nil
	}
	if r.Options.LoadDependency == nil && !servesIdentityRoutes(r.Schema) {
		return nil, nil
	}
	schema, err := r.LoadDependency(name)
	if err != nil {
		return nil, fmt.Errorf("generator: load %s, the authDb of %s, whose User table its servers read (D50): %w", name, r.Config.Name, err)
	}
	return schema, nil
}

// servesIdentityRoutes reports whether schema has one of the user model's
// operations, which the loader expands from @userSessions and
// @userAdministration.
func servesIdentityRoutes(schema *ir.Schema) bool {
	for _, set := range schema.OperationSets {
		for _, op := range set.Operations {
			if op.IdentityOperation != "" {
				return true
			}
		}
	}
	return false
}

// typeScriptAPI is the TypeScript API package of the run's schema, with
// its Deps and whether it has an EnvConfig, as the API's own build writes
// it, and the env config it writes beside it: nil for a schema without
// operations. A stack's build reads the same output for each API its
// TypeScript servers serve (generateServers).
func (r run) typeScriptAPI() (*tsrestgen.APIOutput, *envgen.ConfigOutput, error) {
	var apiOutput *apigen.APIOutput
	if err := r.measure("output.api.prepare", func() error {
		var err error
		apiOutput, err = r.APIOutput()
		return err
	}); err != nil {
		return nil, nil, err
	}
	deps, err := r.loadDependencySchemas()
	if err != nil {
		return nil, nil, err
	}
	authDB, err := r.authDB()
	if err != nil {
		return nil, nil, err
	}
	importers, err := r.importPlan()
	if err != nil {
		return nil, nil, err
	}
	output, err := tsrestgen.Generate(r.Schema, apiOutput, tsrestgen.Options{
		SchemaName:   r.Config.Name,
		Dependencies: deps,
		Naming:       r.Options.Naming,
		Clock:        r.Options.Clock,
		AuthDB:       authDB,
		// The router serves the visible @mcp tools at POST /api/mcp (D81).
		MCP:              r.Outputs.APIEnabled() && r.Outputs.API.MCP,
		MCPInstructions:  r.Outputs.MCPInstructions(),
		ConformanceTrace: r.Outputs.APIConformanceTrace(),
		Subscriptions:    r.apiSubscriptionsConfig(),
		Importers:        importers,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("generator: typescript api for %s: %w", r.Config.Name, err)
	}
	dialect, err := r.databaseDialect()
	if err != nil {
		return nil, nil, err
	}
	envOutput, err := envgen.GenerateWithOptions(r.Schema, envgen.Options{
		SchemaName:      r.Config.Name,
		Dependencies:    deps,
		Naming:          r.Options.Naming,
		Derived:         true,
		Callers:         true,
		DatabaseDialect: dialect,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("generator: env config for %s: %w", r.Config.Name, err)
	}
	if output == nil {
		return nil, envOutput, nil
	}
	tsDeps, err := r.typeScriptDeps()
	if err != nil {
		return nil, nil, err
	}
	tsDeps.Dialect = dialect
	if tsDeps.Database != "" {
		orm, err := r.typeScriptORM(tsDeps.Database, dialect)
		if err != nil {
			return nil, nil, err
		}
		if orm != "" {
			// Deps holds the database's repositories, from its types'
			// ./orm entry (D79), which open with the keys of its
			// Encrypted<T> fields, which the API's config holds (D85).
			tsDeps.ORM = orm
			tsDeps.DatabaseTypesPackage = r.Options.Naming.NpmTypesPackage(tsDeps.Database)
			schema, err := r.LoadDependency(tsDeps.Database)
			if err != nil {
				return nil, nil, fmt.Errorf("generator: load %s, the database of %s: %w", tsDeps.Database, r.Config.Name, err)
			}
			if dialect == "" || dialect == "postgres" {
				// Deps holds the facade of each version graph the database
				// declares (#1033), which runs on Postgres.
				graphs, err := tsrestgen.DepsGraphsOf(schema)
				if err != nil {
					return nil, nil, fmt.Errorf("generator: the version graphs of %s, the database of %s: %w", tsDeps.Database, r.Config.Name, err)
				}
				tsDeps.Graphs = graphs
			}
			keys, err := r.fieldKeysField(tsDeps.Database, schema)
			if err != nil {
				return nil, nil, err
			}
			if keys != nil {
				tsDeps.ORMFieldKeys = keys.Name
			}
			// A table whose Formulas field gives its source (#1314): the
			// entrypoints make the evaluator and open Deps.orm with it.
			if table, field, ok := firstFormulaSource(schema); ok {
				tsDeps.FormulaSource = table + "." + field
			}
			// A database that uses the agent orchestration puts its
			// dispatcher in Deps, over the repositories (D158, D183).
			if requests := schema.AgentsTable(ir.AgentRequests); requests != nil {
				tsDeps.Agents = &tsrestgen.DepsAgents{Requests: requests.Name}
				if runs := schema.RunRequestsQueue(); runs != nil {
					tsDeps.Agents.RunRequests = runs.Name
				}
			}
			// The rest of the runtime pieces the server wires over the
			// repositories (typescript_runtime.go).
			typeScriptRuntime(&tsDeps, schema)
		}
	}
	// The runtime providers of the API's slots (D159).
	if tsDeps.Providers, err = r.typeScriptProviders(); err != nil {
		return nil, nil, err
	}
	// The MCP endpoint signs the confirmations of the tools that ask with
	// the secret the API's config names, which its @envVars holds (D93).
	confirmationKey, err := r.mcpConfirmationKeyField(output.MCP)
	if err != nil {
		return nil, nil, err
	}
	if confirmationKey != nil {
		tsDeps.MCPConfirmationKey = confirmationKey.Name
	}
	if err := output.SetDeps(tsDeps); err != nil {
		return nil, nil, fmt.Errorf("generator: %w", err)
	}
	// Deps.ts declares the derivers, typed by the database's types (D146).
	if err := output.SetDerivers(apiOutput.TableDerivers); err != nil {
		return nil, nil, fmt.Errorf("generator: %w", err)
	}
	output.HasEnvConfig = envOutput != nil
	return output, envOutput, nil
}

// databaseDialect returns the first dialect the DB service of the API's
// database lists in its outputs.sql.dialects, which types the TypeScript
// API's Deps.db and its database field (D64; docs/stack-model.md, section
// 18.6): postgres for a pg Pool, sqlite for a SqlDatabase. It is empty for
// an API with no database, and postgres when the build has no config for
// the database, as for a build of IR alone.
func (r run) databaseDialect() (string, error) {
	dialects, err := r.databaseDialects()
	if err != nil || len(dialects) == 0 {
		return "", err
	}
	return dialects[0], nil
}

// databaseDialects are the dialects the database of the run's API lists, in
// its config's order; none for an API that connects to no database.
func (r run) databaseDialects() ([]string, error) {
	db, _, ok := r.Schema.Database()
	if !ok {
		return nil, nil
	}
	var cfg *schemaconfig.SchemaConfig
	if r.Options.DependencyConfig != nil {
		cfg, _ = r.Options.DependencyConfig(db)
	}
	if cfg == nil && r.Options.LoadDependencyConfig != nil {
		loaded, err := r.Options.LoadDependencyConfig(db)
		if err != nil {
			return nil, fmt.Errorf("generator: read the config of %s, the database of %s, whose first dialect types its Deps.db: %w", db, r.Config.Name, err)
		}
		cfg = loaded
	}
	if cfg == nil {
		return []string{registry.SQLDialectPostgres}, nil
	}
	outputs, err := registry.ParseOutputs(cfg.Outputs, r.Registry)
	if err != nil {
		return nil, fmt.Errorf("generator: schema config for %s: %w", db, err)
	}
	return outputs.SQLDialects(), nil
}

// importPlan is the plan of the API's @importer classes (#820), nil for an
// API with none.
func (r run) importPlan() (*importplan.Plan, error) {
	if len(r.Schema.Importers()) == 0 {
		return nil, nil
	}
	dialects, err := r.databaseDialects()
	if err != nil {
		return nil, err
	}
	name, _, _ := r.Schema.Database()
	db, err := r.LoadDependency(name)
	if err != nil {
		return nil, fmt.Errorf("generator: load %s, the database of %s, which keeps its imports (#820): %w", name, r.Config.Name, err)
	}
	plan, err := importplan.Of(r.Schema, db, dialects)
	if err != nil {
		return nil, fmt.Errorf("generator: %w", err)
	}
	return plan, nil
}

// typeScriptDeps returns what the TypeScript API's Deps holds beside its
// config and logger (D51): a pg Pool for the API's database, its authDb or
// its one DB-kind dependency, a client of each calls entry's TypeScript
// SDK, the HTTP runtime's Bucket per buckets entry (D54), and its
// MemoryStore per memory store it lists (D75), with the package of the
// store's definitions, which the implementation's scaffold depends on,
// when its outputs write them. A callee whose config the build has must
// generate that SDK; the database needs nothing generated, since the pool
// is pg's.
func (r run) typeScriptDeps() (tsrestgen.DepsInfo, error) {
	var deps tsrestgen.DepsInfo
	if db, _, ok := r.Schema.Database(); ok {
		deps.Database = db
		pkg, err := r.typeScriptQueuesPackage(db)
		if err != nil {
			return deps, err
		}
		deps.DatabaseTypesPackage = pkg
	} else if len(r.Schema.Workers) > 0 {
		return deps, fmt.Errorf("generator: %s declares workers, and connects to no database, which holds their queues; set its authDb to the DB service that declares them (D53)", r.Config.Name)
	}
	for _, call := range r.Schema.Calls {
		if r.Options.DependencyConfig != nil {
			if cfg, ok := r.Options.DependencyConfig(call.Name); ok {
				outputs, err := registry.ParseOutputs(cfg.Outputs, r.Registry)
				if err != nil {
					return deps, fmt.Errorf("generator: schema config for %s: %w", call.Name, err)
				}
				if !outputs.SDKEnabled(LangTypeScript) {
					return deps, fmt.Errorf("generator: the TypeScript server of %s holds a client of %s in its Deps, and %s generates none; enable outputs.sdk.%s in %s's config", r.Config.Name, call.Name, call.Name, LangTypeScript, call.Name)
				}
			}
		}
		deps.Calls = append(deps.Calls, tsrestgen.DepsCall{
			Service: call.Name,
			Field:   tsutil.ToCamelCase(call.Name),
			Package: r.Options.Naming.NpmSDKPackage(call.Name),
			Client:  sdkgen.ClassName(call.Name),
		})
	}
	for _, b := range r.Schema.Buckets {
		contentAddressed, maxBytes := r.contentBucket(b.Name)
		deps.Buckets = append(deps.Buckets, tsrestgen.DepsBucket{Service: b.Name, Field: tsutil.ToCamelCase(b.Name), ContentAddressed: contentAddressed, MaxBytes: maxBytes})
	}
	for _, m := range r.Schema.MemoryStores {
		store := tsrestgen.DepsMemoryStore{Service: m.Name, Field: tsutil.ToCamelCase(m.Name)}
		definitions, _, err := r.memoryStoreDefinitions(m.Name, LangTypeScript)
		if err != nil {
			return deps, err
		}
		if definitions {
			store.Definitions = r.Options.Naming.NpmTypesPackage(m.Name)
		}
		deps.MemoryStores = append(deps.MemoryStores, store)
	}
	if r.Schema.RateLimitStore != nil {
		deps.RateLimitStore = r.Schema.RateLimitStore.Name
	}
	return deps, nil
}

// typeScriptORM is the type of the repositories the TypeScript API's
// Deps.orm holds (D79), which the ./orm entry of db's TypeScript types
// exports: db, the API's database, generates TypeScript types, whose orm.ts
// runs over Deps.db, a pool on Postgres or, for a DB service that lists
// sqlite first, a SQLite file or a D1 binding on its statements there
// (D116), and has a table. Empty otherwise, and for a build that loads no
// dependency or has no config for db.
func (r run) typeScriptORM(db, dialect string) (string, error) {
	if r.Options.LoadDependency == nil {
		return "", nil
	}
	var cfg *schemaconfig.SchemaConfig
	if r.Options.DependencyConfig != nil {
		cfg, _ = r.Options.DependencyConfig(db)
	}
	if cfg == nil && r.Options.LoadDependencyConfig != nil {
		loaded, err := r.Options.LoadDependencyConfig(db)
		if err != nil {
			return "", fmt.Errorf("generator: read the config of %s, the database of %s, whose TypeScript types hold the repositories Deps.orm takes: %w", db, r.Config.Name, err)
		}
		cfg = loaded
	}
	if cfg == nil {
		return "", nil
	}
	outputs, err := registry.ParseOutputs(cfg.Outputs, r.Registry)
	if err != nil {
		return "", fmt.Errorf("generator: schema config for %s: %w", db, err)
	}
	if !outputs.TypesEnabled(LangTypeScript) {
		return "", nil
	}
	schema, err := r.LoadDependency(db)
	if err != nil {
		return "", fmt.Errorf("generator: load %s, the database of %s, whose tables Deps.orm holds the repositories of: %w", db, r.Config.Name, err)
	}
	if len(sqlutil.TableTypes(schema)) == 0 {
		return "", nil
	}
	return tsgen.ORMTypeName(db) + "Orm", nil
}

// typeScriptQueuesPackage is the TypeScript types package of db, the
// database of the TypeScript API, when the API declares a worker (D53): it
// declares the queues' messages, which the API's Workers take, and their
// definitions, which the worker claims with and the implementation
// enqueues with. Each worker must handle a queue of db, whose TypeScript
// types must be generated. A deriver's methods are typed by db's tables too
// (D146). An API with no worker and no deriver loads no database here, and
// its implementation adds the types' dependency itself to enqueue.
func (r run) typeScriptQueuesPackage(db string) (string, error) {
	if len(r.Schema.Workers) == 0 && len(r.Schema.Derivers) == 0 {
		return "", nil
	}
	schema, err := r.LoadDependency(db)
	if err != nil {
		return "", fmt.Errorf("generator: load %s, the database of %s, whose queues its workers handle or whose types its derivers fill: %w", db, r.Config.Name, err)
	}
	if err := checkWorkerQueues(r.Schema, db, schema); err != nil {
		return "", err
	}
	if err := r.checkTypeScriptQueuesOutputs(db); err != nil {
		return "", err
	}
	return r.Options.Naming.NpmTypesPackage(db), nil
}

// scaffoldTypeScriptImplementation writes the scaffold of the API's
// TypeScript implementation under repoRoot, at the naming file's
// [implementation_paths] typescript template, when that package is
// missing (D51), and warns of dependencies an existing implementation's
// package.json lacks (D100).
func (r run) scaffoldTypeScriptImplementation(output *tsrestgen.APIOutput, repoRoot string) error {
	dir := r.Options.Naming.TypeScriptImplementationDir(repoRoot, output.SchemaName)
	written, err := tsrestgen.WriteImplementationScaffold(output, dir)
	if err != nil {
		return fmt.Errorf("generator: implementation scaffold for %s: %w", output.SchemaName, err)
	}
	if written {
		r.Logf("  + implementation scaffold of %s written to %s\n", output.SchemaName, dir)
		return nil
	}
	r.warnScaffoldDependencies(fmt.Sprintf("the implementation of %s", output.SchemaName), dir, output.ImplementationDependencies(), "its scaffold depends on now")
	return nil
}

// writeTypeScriptWorkspace writes the Bun workspace root at the output
// root, whose members are the generated TypeScript packages and the
// TypeScript implementations under the repository root (D51), or, in an
// output root other than the default one, the implementations' mirrors
// under impl/ (D65, amended). Every build of one output root writes the
// same file.
func (r run) writeTypeScriptWorkspace(providers ...string) error {
	extra := append([]string(nil), providers...)
	if r.Schema != nil {
		for _, p := range r.Schema.Providers {
			if p == nil || p.Npm == "" || !strings.HasPrefix(strings.TrimSpace(p.NpmSpec), "workspace:") || p.Dir == "" {
				continue
			}
			if real, err := filepath.EvalSymlinks(p.Dir); err == nil && !isInsideNodeModules(real) {
				extra = append(extra, real)
			}
		}
	}
	return tsgen.WorkspaceRoot{
		OutputRoot:     r.Options.OutputRoot,
		RepositoryRoot: r.Options.RepositoryRoot,
		Mirrored:       tsgen.Mirrored(r.Options.OutputRoot, r.Options.SchemasRoot),
		Naming:         r.Options.Naming,
		Paths:          r.Options.Paths,
		Providers:      extra,
	}.Write()
}

// resolveUpstreamAuth determines the DB schema backing authentication for a
// public API: the authDb config value when set, otherwise the single DB-kind
// dependency. A non-public API carries no upstream auth, except the IR of an
// authDb that declares the user model (D50), as authDB loads it, whose
// server authenticates with the identity runtime whether or not the API is
// public: it returns that IR alone, with no name, so the upstream ORM
// wiring stays public's.
func (r run) resolveUpstreamAuth() (string, *ir.Schema, error) {
	if !r.Config.Public {
		upstream, err := r.authDB()
		if err != nil || upstream == nil || upstream.UserTable() == nil {
			return "", nil, err
		}
		return "", upstream, nil
	}

	name := r.Config.AuthDB
	if name == "" {
		for _, dep := range r.Config.Dependencies {
			if dep.Kind != ir.SchemaKindDB {
				continue
			}
			if name != "" {
				return "", nil, fmt.Errorf("generator: public API schema %s has multiple DB dependencies; set authDb to pick the auth store", r.Config.Name)
			}
			name = dep.Name
		}
	}
	if name == "" {
		return "", nil, fmt.Errorf("generator: public API schema %s requires an authDb config value or a DB-kind dependency", r.Config.Name)
	}

	upstream, err := r.LoadDependency(name)
	if err != nil {
		if r.Options.LoadDependency == nil {
			return "", nil, fmt.Errorf("generator: schema %s requires upstream schema %s but no dependency loader is configured", r.Config.Name, name)
		}
		return "", nil, fmt.Errorf("generator: load upstream auth schema %s: %w", name, err)
	}
	return name, upstream, nil
}

// apiSubscriptionsConfig translates outputs.api.subscriptions into
// apigen.SubscriptionsConfig (#927), or nil when unset.
func (r run) apiSubscriptionsConfig() *apigen.SubscriptionsConfig {
	if r.Outputs == nil || r.Outputs.APISubscriptions() == nil {
		return nil
	}
	return &apigen.SubscriptionsConfig{
		SSE:                     r.Outputs.SubscriptionsSSEEnabled(),
		MultiplexWebSocket:      r.Outputs.SubscriptionsMultiplexWebSocket(),
		MaxSubsPerConnection:    r.Outputs.SubscriptionsMaxSubsPerConnection(),
		DrainJitterMs:           r.Outputs.SubscriptionsDrainJitterMs(),
		SingleflightAuthCacheMs: r.Outputs.SubscriptionsSingleflightAuthCacheMs(),
		MaxQueueFrames:          r.Outputs.SubscriptionsMaxQueueFrames(),
		MaxQueueBytes:           r.Outputs.SubscriptionsMaxQueueBytes(),
	}
}

// buildAPIOutput assembles the apigen output consumed by both the API server
// writer and the SDK generators. Returns (nil, nil) when the schema declares
// no operations.
func (m *runMemo) buildAPIOutput() (*apigen.APIOutput, error) {
	if m.apiOutputReady {
		return m.apiOutput, nil
	}
	r := m.r

	done := r.Options.Profile.Start("generator.build-api-output")
	defer done()

	deps, err := r.loadDependencySchemas()
	if err != nil {
		return nil, err
	}
	moduleDeps := make([]string, 0, len(deps))
	for name := range deps {
		moduleDeps = append(moduleDeps, r.Options.Naming.GoTypesModule(name))
	}
	sort.Strings(moduleDeps)

	upstreamName, upstreamIR, err := r.resolveUpstreamAuth()
	if err != nil {
		return nil, err
	}
	provider, err := r.Registry.SelectedAuthProvider()
	if err != nil {
		return nil, err
	}
	tableDerivers, err := r.tableDerivers(deps)
	if err != nil {
		return nil, err
	}

	idempotencyTable, err := r.idempotencyTable()
	if err != nil {
		return nil, err
	}
	output, err := apigen.Generate(r.Schema, apigen.Options{
		SchemaName:         r.Config.Name,
		ModulePath:         r.Options.Naming.GoAPIModule(r.Config.Name),
		TypesModule:        r.Options.Naming.GoTypesModule(r.Config.Name),
		ModuleDependencies: moduleDeps,
		Dependencies:       deps,
		IsPublic:           r.Config.Public,
		UpstreamSchema:     upstreamName,
		UpstreamIR:         upstreamIR,
		Naming:             r.Options.Naming,
		Provider:           provider,
		Clock:              r.Options.Clock,
		Subscriptions:      r.apiSubscriptionsConfig(),
		OpenAPIHooks:       r.Registry.OpenAPIHooks(),
		ToolHooks:          r.Registry.ToolHooks(),
		RateLimitKeys:      r.Registry.RateLimitKeys(),
		IdempotencyTable:   idempotencyTable,
		ToolInvocation:     r.Registry.ToolInvocationPolicy(),
		RawBodyChecks:      r.Registry.RawBodyChecks(),
		InputDecodeAnswers: r.Registry.InputDecodeAnswers(),
		TableDerivers:      tableDerivers,
		// The catalog lists Constants' and StateRules' permission under an
		// operation that updates a row of their table, which the core
		// checks on the write (D104).
		WritePermissions: func(op *ir.FieldDef) []string {
			// A batch checks what the operation it repeats does (#819).
			return behaviorops.WritePermissions(r.Schema, r.Schema.RepeatedOperation(op), deps)
		},
		ConformanceTrace: r.Outputs.APIConformanceTrace(),
	})
	if err != nil {
		return nil, fmt.Errorf("generator: api for %s: %w", r.Config.Name, err)
	}
	m.apiOutput = output
	m.apiOutputReady = true
	return output, nil
}

// generateGoAPI emits the Go REST API server, route scaffolds, and the
// env-var loader. Schemas with @envVars config but no operations still get
// their env loader via the standalone path.
func (r run) generateGoAPI() error {
	output, err := r.goServerOutput()
	if err != nil {
		return err
	}
	if output == nil {
		return r.generateEnvConfig(LangGo)
	}

	dir := APIDir(r.Options.OutputRoot, r.Config.Name)
	if err := r.measure("output.api.prepare", func() error {
		apigen.SetReleasePins(output, r.releasePins())
		return apigen.SetReplacePaths(output, r.Options.Paths, dir)
	}); err != nil {
		return fmt.Errorf("generator: api for %s: %w", r.Config.Name, err)
	}
	if err := r.cleanForeignAPIDir(dir, APILanguageGo); err != nil {
		return fmt.Errorf("generator: api for %s: %w", r.Config.Name, err)
	}
	if err := r.measure("output.api.write", func() error {
		if err := apigen.WriteAPIWithProfile(output, dir, r.Options.Profile, r.Options.SkipFormat, codegenProfilePrefixes("output.api")...); err != nil {
			return err
		}
		// An API whose only configuration is its callers field has no
		// EnvConfig, since its entrypoint reads the field itself; its
		// values-schema.json lists the field, which a deployment outside a
		// stack sets.
		if output.EnvConfig == nil && r.Schema.HasServiceCallers() {
			return envgen.WriteValuesSchema(envgen.CallersValues(r.Config.Name, r.Options.Naming), dir)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("generator: api for %s: %w", r.Config.Name, err)
	}
	r.Done("api", dir)

	if r.Options.ImplementationRoot != "" {
		if err := r.measure("output.api.scaffold-implementation", func() error {
			return r.scaffoldGoImplementation(output)
		}); err != nil {
			return err
		}
	}

	if subdir := r.Outputs.API.ScaffoldsOutputDir; subdir != "" {
		scaffoldsDir := filepath.Join(r.Options.ServicePath, subdir)
		var scaffolds *codegen.ScaffoldResult
		if err := r.measure("output.api.write-scaffolds", func() error {
			var err error
			scaffolds, err = apigen.WriteScaffoldsWithProfile(output, scaffoldsDir, r.Options.Profile, r.Options.SkipFormat, codegenProfilePrefixes("output.api.write-scaffolds")...)
			return err
		}); err != nil {
			return fmt.Errorf("generator: api scaffolds for %s: %w", r.Config.Name, err)
		}
		r.Logf("  + api scaffolds: %d created, %d skipped (existing) in %s\n",
			len(scaffolds.Generated), len(scaffolds.Skipped), scaffoldsDir)
	}
	return nil
}

// goServerOutput is the Go server's own copy of the API output: the
// shared output with the server's config (EnvConfig), its Deps and the
// modules its go.mod reaches. It is nil for a schema without operations.
// The server entrypoint of a stack reads the same output for each API it
// serves (generateServers).
func (r run) goServerOutput() (*apigen.APIOutput, error) {
	var output *apigen.APIOutput
	if err := r.measure("output.api.prepare", func() error {
		var err error
		output, err = r.APIOutput()
		return err
	}); err != nil {
		return nil, err
	}
	if output == nil {
		return nil, nil
	}
	apiOutput := *output
	output = &apiOutput

	if err := r.measure("output.api.generate-env", func() error {
		envConfig, err := envgen.GenerateWithOptions(r.Schema, envgen.Options{
			SchemaName: r.Config.Name,
			Naming:     r.Options.Naming,
			Derived:    true,
		})
		if err != nil {
			return err
		}
		output.EnvConfig = envConfig
		return nil
	}); err != nil {
		return nil, fmt.Errorf("generator: env config for %s: %w", r.Config.Name, err)
	}

	// The Go server alone needs the modules the types modules reach, so
	// they go on this copy rather than the output the other generators
	// share. Deps adds the ORM of the API's database and the SDK of each
	// API it calls, whose types modules the server reaches through them.
	deps, roots, err := r.goDeps(output)
	if err != nil {
		return nil, err
	}
	if err := output.SetDeps(deps); err != nil {
		return nil, fmt.Errorf("generator: %w", err)
	}
	// Deps.go declares the derivers of tables, typed by the database's Go
	// types (D146).
	if len(output.TableDerivers) > 0 {
		fieldTypes := func(table string) (map[string]string, error) {
			db, err := r.LoadDependency(deps.Database)
			if err != nil {
				return nil, err
			}
			return typegen.FieldTypes(db, typegen.Options{SchemaName: deps.Database, ModulePath: deps.DatabaseTypes, Naming: r.Options.Naming, Registry: r.Registry}, table, deps.DatabaseTypesAlias+".")
		}
		if err := output.SetDerivers(output.TableDerivers, fieldTypes); err != nil {
			return nil, fmt.Errorf("generator: %w", err)
		}
	}
	if output.UpstreamSchema != "" {
		upstream, err := r.LoadDependency(output.UpstreamSchema)
		if err != nil {
			return nil, fmt.Errorf("generator: load upstream auth schema %s: %w", output.UpstreamSchema, err)
		}
		roots = append(roots, upstream)
	}
	for _, root := range append([]*ir.Schema{r.Schema}, roots...) {
		closure, err := r.goTypesClosure(root)
		if err != nil {
			return nil, err
		}
		if root != r.Schema {
			closure = append(closure, r.Options.Naming.GoTypesModule(root.Name))
		}
		output.AddIndirectModules(closure)
	}
	// Its router serves the visible @mcp tools at POST /api/mcp (D81,
	// #660).
	if output.MCP, err = r.goMCP(output); err != nil {
		return nil, fmt.Errorf("generator: go api for %s: %w", r.Config.Name, err)
	}
	return output, nil
}

// goDeps returns what the Go server's Deps holds beside its config and
// logger (docs/stack-model.md, section 8.5): the ORM of the API's database,
// its authDb or its one DB-kind dependency, a Go SDK client per calls
// entry, and a bucket per buckets entry, which needs nothing generated
// (D54). It also returns their schemas, whose Go types modules the server
// reaches through the ORM and the SDKs. A dependency whose config the
// build has must generate what Deps imports: the database its Go types,
// and so its ORM, and each callee its Go SDK. A database a table of which
// composes a behavior, by implements or on a field (D103), has an ORM that
// requires the rules module, which go.mod then requires and replaces too
// (DepsInfo.Rules).
func (r run) goDeps(output *apigen.APIOutput) (apigen.DepsInfo, []*ir.Schema, error) {
	var deps apigen.DepsInfo
	var roots []*ir.Schema
	// database is the API's database's schema, whose @attachments the
	// file processor's pass reads (apigen.WithFiles).
	var database *ir.Schema
	needs := func(service, what, lang string, enabled func(*registry.Outputs) bool) error {
		if r.Options.DependencyConfig == nil {
			return nil
		}
		cfg, ok := r.Options.DependencyConfig(service)
		if !ok {
			return nil
		}
		outputs, err := registry.ParseOutputs(cfg.Outputs, r.Registry)
		if err != nil {
			return fmt.Errorf("generator: schema config for %s: %w", service, err)
		}
		if !enabled(outputs) {
			return fmt.Errorf("generator: the Go server of %s holds %s in its Deps, and %s generates none; enable outputs.%s.%s in %s's config", r.Config.Name, what, service, lang, LangGo, service)
		}
		return nil
	}
	if db, _, ok := r.Schema.Database(); ok {
		if err := needs(db, "the ORM of "+db, "types", func(o *registry.Outputs) bool { return o.TypesEnabled(LangGo) }); err != nil {
			return deps, nil, err
		}
		schema, err := r.LoadDependency(db)
		if err != nil {
			return deps, nil, fmt.Errorf("generator: load %s, the database of %s: %w", db, r.Config.Name, err)
		}
		deps.Database = db
		deps.ORMModule = r.Options.Naming.GoORMModule(db)
		deps.VersionGraph = apigen.DeclaresVersionGraph(schema)
		deps.Rules = apigen.DeclaresTableBehaviors(schema)
		// A table whose Formulas field gives its source (#1314): the
		// entrypoints start the evaluator.
		if table, field, ok := firstFormulaSource(schema); ok {
			deps.FormulaSource = table + "." + field
		}
		if deps.StateEnums, err = behaviortypes.FieldEnumNames(schema, r.Registry); err != nil {
			return deps, nil, fmt.Errorf("generator: the state fields of %s: %w", db, err)
		}
		deps.Queues = len(schema.Queues()) > 0
		deps.Signals = declaresBehaviorSignals(schema)
		deps.Checks = apigen.DeclaresChecks(schema)
		if deps.MergesPart, err = apigen.DeclaresMergeParts(schema, nil); err != nil {
			return deps, nil, fmt.Errorf("generator: the merges of %s: %w", db, err)
		}
		deps.Access, deps.AccessHeld, deps.AccessLog = apigen.DeclaresAccess(schema)
		// The Go server refuses the platform features of its database it
		// does not serve yet (D180), as the loader does when it reads it.
		if err := verify.GoServerDatabaseErr(r.Schema, schema); err != nil {
			return deps, nil, err
		}
		// A Go API's Deps.DB is the ORM of its database's first dialect
		// (D116): over a pool, or over the SQLite file.
		if r.Options.DependencyConfig != nil {
			if cfg, ok := r.Options.DependencyConfig(db); ok {
				outputs, err := registry.ParseOutputs(cfg.Outputs, r.Registry)
				if err != nil {
					return deps, nil, fmt.Errorf("generator: schema config for %s: %w", db, err)
				}
				deps.SQLite = outputs.SQLDialects()[0] == registry.SQLDialectSQLite
			}
		}
		// The runtime the generated server wires over the database: its
		// notifier, dispatcher and inbound path, its calendar and search,
		// and its grants (D190, D192, D187, D180).
		deps.Wiring = apigen.WiringOf(schema, deps.SQLite)
		database = schema
		// The ORM opens with the keys of the database's Encrypted<T>
		// fields, which the API's config holds (D85).
		keys, err := r.fieldKeysField(db, schema)
		if err != nil {
			return deps, nil, err
		}
		if keys != nil && output.EnvConfig != nil {
			for _, f := range output.EnvConfig.Fields {
				if f.Key == keys.Name {
					deps.FieldKeys = f.GoName
				}
			}
		}
		if db != output.UpstreamSchema {
			roots = append(roots, schema)
		}
		if len(r.Schema.Workers) > 0 {
			if err := checkWorkerQueues(r.Schema, db, schema); err != nil {
				return deps, nil, err
			}
		}
		// A worker's messages and a deriver's fields are the database's Go
		// types (D53, D146).
		if len(r.Schema.Workers) > 0 || len(output.TableDerivers) > 0 {
			deps.DatabaseTypes = r.Options.Naming.GoTypesModule(db)
			deps.DatabaseTypesAlias = toGoPackageName(db)
			output.AddIndirectModules([]string{deps.DatabaseTypes})
		}
	} else if len(r.Schema.Workers) > 0 {
		return deps, nil, fmt.Errorf("generator: %s declares workers, and connects to no database, which holds their queues; set its authDb to the DB service that declares them (D53)", r.Config.Name)
	}
	for _, call := range r.Schema.Calls {
		if err := needs(call.Name, "a client of "+call.Name, "sdk", func(o *registry.Outputs) bool { return o.SDKEnabled(LangGo) }); err != nil {
			return deps, nil, err
		}
		schema, err := r.LoadDependency(call.Name)
		if err != nil {
			return deps, nil, fmt.Errorf("generator: load %s, which %s calls: %w", call.Name, r.Config.Name, err)
		}
		roots = append(roots, schema)
		deps.Calls = append(deps.Calls, apigen.DepsCall{
			Service: call.Name,
			Field:   goutil.GoPublicIdentifier(call.Name),
			Module:  r.Options.Naming.GoSDKModule(call.Name),
			Alias:   toGoPackageName(call.Name) + "sdk",
			Client:  gosdkgen.ClientTypeName(call.Name),
		})
	}
	for _, b := range r.Schema.Buckets {
		contentAddressed, maxBytes := r.contentBucket(b.Name)
		deps.Buckets = append(deps.Buckets, apigen.DepsBucket{Service: b.Name, Field: goutil.GoPublicIdentifier(b.Name), ContentAddressed: contentAddressed, MaxBytes: maxBytes})
	}
	stores, err := r.goMemoryStores()
	if err != nil {
		return deps, nil, err
	}
	deps.MemoryStores = stores
	if ref := r.Schema.RateLimitStore; ref != nil {
		deps.RateLimitStore = ref.Name
	}
	// The runtime providers of the API's slots (D159, D184), whose Go
	// modules go.mod replaces with their directories, but for one listed
	// by its module path from the module cache, which it requires at its
	// version.
	providers, err := apigen.ProvidersOf(r.Schema, output.EnvConfig, deps.Access)
	if err != nil {
		return deps, nil, fmt.Errorf("generator: %w", err)
	}
	if providers != nil {
		apiDir := APIDir(r.Options.OutputRoot, r.Config.Name)
		for i := range providers.Modules {
			m := &providers.Modules[i]
			if m.Version != "" {
				continue
			}
			if m.Dir == "" {
				return deps, nil, fmt.Errorf("generator: the Go server of %s links runtime provider %s, whose directory the loader did not read", r.Config.Name, m.Name)
			}
			if m.ReplacePath, err = naming.RelPath(apiDir, m.Dir); err != nil {
				return deps, nil, err
			}
		}
	}
	deps.Providers = providers
	if deps.Importers, err = r.goImporters(deps, database); err != nil {
		return deps, nil, err
	}
	deps.Wiring = apigen.WithFiles(deps.Wiring, database, providers, deps.SQLite)
	return deps, roots, nil
}

// goImporters is what the Go server's importers.go holds of the API's
// @importer classes (#820); nil for an API with none.
func (r run) goImporters(deps apigen.DepsInfo, database *ir.Schema) (*apigen.DepsImporters, error) {
	plan, err := r.importPlan()
	if err != nil || plan == nil {
		return nil, err
	}
	document, err := plan.JSON()
	if err != nil {
		return nil, fmt.Errorf("generator: %w", err)
	}
	out := &apigen.DepsImporters{Plan: document, Queue: plan.Queue, Retries: ir.DefaultQueueRetries}
	if queue := database.Types[plan.Queue].Queue; queue.Retries != nil {
		out.Retries = *queue.Retries
	}
	if out.Buckets, err = apigen.ImporterBuckets(r.Config.Name, deps, plan.Buckets()); err != nil {
		return nil, fmt.Errorf("generator: %w", err)
	}
	return out, nil
}

// goMemoryStores are the memory stores the API lists, its rateLimitStore
// among them, each a memorystore.Store in Deps (D75), with the module of
// the store's Go definitions when its outputs write them, and the Go types
// modules those reach.
func (r run) goMemoryStores() ([]apigen.DepsMemoryStore, error) {
	var stores []apigen.DepsMemoryStore
	seen := map[string]bool{}
	refs := slices.Clone(r.Schema.MemoryStores)
	if ref := r.Schema.RateLimitStore; ref != nil {
		refs = append(refs, *ref)
	}
	for _, ref := range refs {
		if seen[ref.Name] {
			continue
		}
		seen[ref.Name] = true
		m := apigen.DepsMemoryStore{Service: ref.Name, Field: goutil.GoPublicIdentifier(ref.Name)}
		// A build that cannot see the store's config takes its Go
		// definitions all the same, as Go's always have.
		enabled, known, err := r.memoryStoreDefinitions(ref.Name, LangGo)
		if err != nil {
			return nil, err
		}
		if (enabled || !known) && r.Options.LoadDependency != nil {
			schema, err := r.LoadDependency(ref.Name)
			if err != nil {
				return nil, fmt.Errorf("generator: load %s, a memory store %s lists: %w", ref.Name, r.Config.Name, err)
			}
			if m.Modules, err = r.goTypesClosure(schema); err != nil {
				return nil, err
			}
			m.Definitions = r.Options.Naming.GoTypesModule(ref.Name)
		}
		stores = append(stores, m)
	}
	slices.SortFunc(stores, func(a, b apigen.DepsMemoryStore) int { return strings.Compare(a.Service, b.Service) })
	return stores, nil
}

// memoryStoreDefinitions reports whether the build of store, a memory
// store the API lists, writes its definitions in lang (D75), which the
// API's implementation then depends on: its outputs.types.<lang>, and
// known reports whether the build has the store's config to tell. A
// TypeScript or Rust manifest that names a package no build writes fails
// its install, so those take no definitions the build cannot see. A config
// the build cannot read is one it cannot see: the store's own build
// reports why.
func (r run) memoryStoreDefinitions(store, lang string) (enabled, known bool, err error) {
	var cfg *schemaconfig.SchemaConfig
	if r.Options.DependencyConfig != nil {
		cfg, _ = r.Options.DependencyConfig(store)
	}
	if cfg == nil && r.Options.LoadDependencyConfig != nil {
		cfg, _ = r.Options.LoadDependencyConfig(store)
	}
	if cfg == nil {
		return false, false, nil
	}
	outputs, err := registry.ParseOutputs(cfg.Outputs, r.Registry)
	if err != nil {
		return false, false, fmt.Errorf("generator: schema config for %s: %w", store, err)
	}
	return outputs.TypesEnabled(lang), true, nil
}

// idempotencyTable names the table of the API's database that keeps the
// keys of its @idempotent operations (D140), nil for an API with none. The
// loader's check found the table in the database, which is read again
// here for its names.
func (r run) idempotencyTable() (*ir.IdempotencyTable, error) {
	operations := r.Schema.IdempotentOperations()
	if len(operations) == 0 {
		return nil, nil
	}
	database, _, ok := r.Schema.Database()
	if !ok {
		return nil, fmt.Errorf("generator: %s has @idempotent operations (%s) and connects to no database, which keeps their keys (D140)", r.Config.Name, strings.Join(operations, ", "))
	}
	schema, err := r.LoadDependency(database)
	if err != nil {
		return nil, fmt.Errorf("generator: load %s, the database of %s, which keeps the keys of its @idempotent operations (D140): %w", database, r.Config.Name, err)
	}
	table, err := sqlutil.IdempotencyTableOf(schema)
	if err != nil {
		return nil, fmt.Errorf("generator: the idempotency keys of %s: %w", r.Config.Name, err)
	}
	return table, nil
}

// contentBucket reports whether the Bucket service named bucket names its
// objects by their content, and the largest it then puts (D142): what its
// own config says, which the build reads as it reads a memory store's. A
// config the build cannot read is a plain bucket's: the bucket's own build
// reports why.
func (r run) contentBucket(bucket string) (contentAddressed bool, maxBytes int64) {
	var cfg *schemaconfig.SchemaConfig
	if r.Options.DependencyConfig != nil {
		cfg, _ = r.Options.DependencyConfig(bucket)
	}
	if cfg == nil && r.Options.LoadDependencyConfig != nil {
		cfg, _ = r.Options.LoadDependencyConfig(bucket)
	}
	if cfg == nil || !cfg.ContentAddressed {
		return false, 0
	}
	return true, cfg.ContentMaxBytes()
}

// checkWorkerQueues refuses a worker of api whose queue is no @queue class
// of db, the database the API connects to, whose schema is dbSchema (D53):
// a worker claims through its API's connection, so its queue lives there.
func checkWorkerQueues(api *ir.Schema, db string, dbSchema *ir.Schema) error {
	for _, worker := range api.Workers {
		if worker == nil {
			continue
		}
		if td := dbSchema.Types[worker.Queue]; td == nil || td.Queue == nil {
			var queues []string
			for _, q := range dbSchema.Queues() {
				queues = append(queues, q.Name)
			}
			declared := "none"
			if len(queues) > 0 {
				declared = strings.Join(queues, ", ")
			}
			return fmt.Errorf("generator: worker %s of %s handles %s, which is no @queue class of %s, the database %s connects to (its queues: %s); a worker's queue is a queue of its API's authDb, or of its one DB dependency (D53)",
				worker.Name, api.Name, worker.Queue, db, api.Name, declared)
		}
	}
	return nil
}

// scaffoldGoImplementation writes the scaffold of the API's Go
// implementation under Options.ImplementationRoot, at the naming file's
// [implementation_paths] go template, when that package is missing, and
// warns when an existing implementation's go.mod lacks replace directives
// for the modules the API needs (D100).
func (r run) scaffoldGoImplementation(output *apigen.APIOutput) error {
	root := r.Options.ImplementationRoot
	dir := r.Options.Naming.GoImplementationDir(root, r.Config.Name)
	written, err := apigen.WriteImplementationScaffold(output, dir)
	if err != nil {
		return fmt.Errorf("generator: implementation scaffold for %s: %w", r.Config.Name, err)
	}
	if written {
		r.Logf("  + implementation scaffold written to %s\n", dir)
		return nil
	}
	module, moduleDir, found, err := servergen.FindModule(dir, root)
	if err != nil {
		r.Warnf("the implementation of %s, at %s: reading its go.mod: %v", output.SchemaName, r.repositoryPath(dir), err)
		return nil
	}
	if !found {
		return nil
	}
	impl := servergen.Implementation{Dir: dir, Module: module, ModuleDir: moduleDir}
	r.warnGoModuleReplaces(fmt.Sprintf("the implementation of %s", output.SchemaName), impl, r.goServerModules(output, false), "its module needs to build on its own")
	return nil
}

// toGoPackageName lowers a service name to the letters and digits of a Go
// package name: shop-api is shopapi.
func toGoPackageName(service string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(service) {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteRune(c)
		}
	}
	return b.String()
}

// RustAPIOf is the Rust REST API crate the api generator writes for the
// service c generates, as generateRustAPI builds it: nil for a schema
// without operations. An extension that writes Rust beside it reads its
// operations, their Args structs and result types from here instead of
// deriving them again.
func RustAPIOf(c registry.GenerateContext) (*rustrestgen.APIOutput, error) {
	output, _, err := run{c}.rustAPI()
	return output, err
}

// RustAPIOfService is the Rust REST API crate the api generator writes for
// service, a dependency of the run's schema, as that service's own build
// makes it: a run of the service, from LoadDependency and
// Options.LoadDependencyConfig, as a stack's server builds the API it
// serves (servedRun). It is nil when the service's config generates no API
// server, its server is not Rust, or its schema has no operations. An
// extension that calls a dependency's crate in-process, the Topcoat crate
// of an API that hosts another's (D61, amended), reads its operations here.
func RustAPIOfService(c registry.GenerateContext, service string) (*rustrestgen.APIOutput, error) {
	r := run{c}
	if r.Options.LoadDependencyConfig == nil {
		return nil, fmt.Errorf("generator: the Rust API of %s: the build reads no dependency's config", service)
	}
	schema, err := r.LoadDependency(service)
	if err != nil {
		return nil, fmt.Errorf("generator: the Rust API of %s: %w", service, err)
	}
	cfg, err := r.Options.LoadDependencyConfig(service)
	if err != nil {
		return nil, fmt.Errorf("generator: the Rust API of %s: %w", service, err)
	}
	outputs, err := registry.ParseOutputs(cfg.Outputs, r.Registry)
	if err != nil {
		return nil, fmt.Errorf("schema config for %s: %w", service, err)
	}
	if !outputs.APIEnabled() || outputs.API.Language != registry.APILanguageRust {
		return nil, nil
	}
	opts := r.Options
	opts.Stage = registry.StageAll
	served, _ := newRun(schema, cfg, outputs, opts, r.Registry)
	output, _, err := served.rustAPI()
	return output, err
}

// rustAPI is the Rust REST API crate of the run's schema, with its Deps,
// and the env config it writes beside it, src/config.rs: the @envVars
// settings and every field a stack sets for the API, its derived fields,
// its callers field, its CORS field and, for an API over the user model,
// its identity config field (D57). It is nil without operations. A stack's
// build reads the same output for each API its Rust servers serve.
func (r run) rustAPI() (*rustrestgen.APIOutput, *envgen.ConfigOutput, error) {
	var apiOutput *apigen.APIOutput
	if err := r.measure("output.api.prepare", func() error {
		var err error
		apiOutput, err = r.APIOutput()
		return err
	}); err != nil {
		return nil, nil, err
	}
	deps, err := r.loadDependencySchemas()
	if err != nil {
		return nil, nil, err
	}
	authDB, err := r.authDB()
	if err != nil {
		return nil, nil, err
	}
	importers, err := r.importPlan()
	if err != nil {
		return nil, nil, err
	}
	output, err := rustrestgen.Generate(r.Schema, apiOutput, rustrestgen.Options{
		SchemaName:   r.Config.Name,
		Dependencies: deps,
		TypesCrate:   r.Options.Naming.RustTypesCrate(r.Config.Name),
		TypesDir:     TypesDir(r.Options.OutputRoot, "rust", r.Config.Name),
		OutputDir:    APIDir(r.Options.OutputRoot, r.Config.Name),
		Naming:       r.Options.Naming,
		Clock:        r.Options.Clock,
		AuthDB:       authDB,
		// The router serves the visible @mcp tools at POST /api/mcp (D81,
		// D116).
		MCP:              r.Outputs.APIEnabled() && r.Outputs.API.MCP,
		MCPInstructions:  r.Outputs.MCPInstructions(),
		ConformanceTrace: r.Outputs.APIConformanceTrace(),
		Subscriptions:    r.apiSubscriptionsConfig(),
		Importers:        importers,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("generator: rust api for %s: %w", r.Config.Name, err)
	}
	if output == nil {
		return nil, nil, nil
	}
	if output.MCP != nil {
		// The MCP endpoint signs the confirmations of the tools that ask
		// with the secret the API's config names, which its @envVars holds
		// (D93).
		confirmationKey, err := r.mcpConfirmationKeyField(output.MCP.Endpoint)
		if err != nil {
			return nil, nil, err
		}
		if confirmationKey != nil {
			output.MCP.ConfirmationKey = confirmationKey.Name
		}
	}
	rustDeps, err := r.rustDeps(deps)
	if err != nil {
		return nil, nil, err
	}
	// Deps.rs declares the derivers, typed by the Rust types of the
	// database whose tables they fill (D146).
	fieldTypes := func(schema string) (map[string]string, error) {
		db, err := r.LoadDependency(rustDeps.Database)
		if err != nil {
			return nil, err
		}
		return rustgen.FieldTypes(db, schema, rustrestgen.DatabaseTypesModule+"::")
	}
	if err := output.SetDerivers(apiOutput.TableDerivers, fieldTypes); err != nil {
		return nil, nil, fmt.Errorf("generator: %w", err)
	}
	if err := output.SetDeps(rustDeps); err != nil {
		return nil, nil, fmt.Errorf("generator: %w", err)
	}
	envOutput, err := envgen.GenerateWithOptions(r.Schema, envgen.Options{
		SchemaName:   r.Config.Name,
		Dependencies: deps,
		Naming:       r.Options.Naming,
		Derived:      true,
		Callers:      true,
		CORS:         true,
		Identity:     output.Identity != nil,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("generator: env config for %s: %w", r.Config.Name, err)
	}
	output.HasEnvConfig = envOutput != nil
	return output, envOutput, nil
}

// rustDeps returns what the Rust API's Deps holds beside its config and
// its span (D57): a Postgres pool for the API's database, its authDb or
// its one DB-kind dependency, and a client of each calls entry's Rust SDK,
// which the API crate depends on by path. A callee whose config the build
// has must generate that SDK; the database needs nothing generated, since
// the pool is the runtime's, unless the API declares workers, whose
// messages are the database's Rust types (rustQueueTypes, D65); and the
// HTTP runtime's Bucket per buckets entry (D54), which needs nothing
// generated either; and its MemoryStore per memory store it lists (D75),
// with the crate of the store's definitions, which the implementation's
// scaffold depends on, when its outputs write them.
func (r run) rustDeps(schemas map[string]*ir.Schema) (rustrestgen.DepsInfo, error) {
	var deps rustrestgen.DepsInfo
	for _, b := range r.Schema.Buckets {
		contentAddressed, maxBytes := r.contentBucket(b.Name)
		deps.Buckets = append(deps.Buckets, rustrestgen.DepsBucket{Service: b.Name, Field: rustrestgen.DepsField(b.Name), ContentAddressed: contentAddressed, MaxBytes: maxBytes})
	}
	apiDir := APIDir(r.Options.OutputRoot, r.Config.Name)
	for _, m := range r.Schema.MemoryStores {
		store := rustrestgen.DepsMemoryStore{Service: m.Name, Field: rustrestgen.DepsField(m.Name)}
		definitions, _, err := r.memoryStoreDefinitions(m.Name, LangRust)
		if err != nil {
			return deps, err
		}
		if definitions {
			path, err := naming.RelPath(apiDir, TypesDir(r.Options.OutputRoot, LangRust, m.Name))
			if err != nil {
				return deps, fmt.Errorf("generator: the Rust definitions of %s from %s: %w", m.Name, r.Config.Name, err)
			}
			store.Definitions, store.DefinitionsPath = r.Options.Naming.RustTypesCrate(m.Name), path
		}
		deps.MemoryStores = append(deps.MemoryStores, store)
	}
	if r.Schema.RateLimitStore != nil {
		deps.RateLimitStore = r.Schema.RateLimitStore.Name
	}
	if db, _, ok := r.Schema.Database(); ok {
		deps.Database = db
		// A Rust API's Deps.db is the client of its database's first
		// dialect (D116): a pool, or the SQLite file.
		var dbCfg *schemaconfig.SchemaConfig
		if r.Options.DependencyConfig != nil {
			dbCfg, _ = r.Options.DependencyConfig(db)
		}
		if dbCfg == nil && r.Options.LoadDependencyConfig != nil {
			dbCfg, _ = r.Options.LoadDependencyConfig(db)
		}
		dbRustTypes := false
		if dbCfg != nil {
			outputs, err := registry.ParseOutputs(dbCfg.Outputs, r.Registry)
			if err != nil {
				return deps, fmt.Errorf("generator: schema config for %s: %w", db, err)
			}
			deps.SQLite = outputs.SQLDialects()[0] == registry.SQLDialectSQLite
			dbRustTypes = outputs.TypesEnabled(LangRust)
		}
		if err := r.rustQueueTypes(db, apiDir, &deps); err != nil {
			return deps, err
		}
		deps.FileProcessing = r.rustFiles(db)
		if err := r.rustFieldKeys(db, &deps); err != nil {
			return deps, err
		}
		if schema, err := r.LoadDependency(db); err == nil && schema != nil {
			// A table whose Formulas field gives its source (#1314): the
			// entrypoints start the evaluator.
			if table, field, ok := firstFormulaSource(schema); ok {
				deps.FormulaSource = table + "." + field
			}
		}
		if deps.DatabaseTypesCrate == "" && dbRustTypes && r.schemaHasSourceFilter(db) {
			path, err := naming.RelPath(apiDir, TypesDir(r.Options.OutputRoot, LangRust, db))
			if err != nil {
				return deps, fmt.Errorf("generator: the Rust types of %s from %s: %w", db, r.Config.Name, err)
			}
			deps.DatabaseTypesCrate = r.Options.Naming.RustTypesCrate(db)
			deps.DatabaseTypesPath = path
		}
	} else if len(r.Schema.Workers) > 0 {
		return deps, fmt.Errorf("generator: %s declares workers, and connects to no database, which holds their queues; set its authDb to the DB service that declares them (D53)", r.Config.Name)
	}
	if err := r.rustBehaviorDeps(apiDir, &deps); err != nil {
		return deps, err
	}
	for _, call := range r.Schema.Calls {
		if r.Options.DependencyConfig != nil {
			if cfg, ok := r.Options.DependencyConfig(call.Name); ok {
				outputs, err := registry.ParseOutputs(cfg.Outputs, r.Registry)
				if err != nil {
					return deps, fmt.Errorf("generator: schema config for %s: %w", call.Name, err)
				}
				if !outputs.SDKEnabled(LangRust) {
					return deps, fmt.Errorf("generator: the Rust server of %s holds a client of %s in its Deps, and %s generates none; enable outputs.sdk.%s in %s's config", r.Config.Name, call.Name, call.Name, LangRust, call.Name)
				}
			}
		}
		path, err := naming.RelPath(apiDir, SDKDir(r.Options.OutputRoot, LangRust, call.Name))
		if err != nil {
			return deps, fmt.Errorf("generator: the Rust SDK of %s from %s: %w", call.Name, r.Config.Name, err)
		}
		deps.Calls = append(deps.Calls, rustrestgen.DepsCall{
			Service: call.Name,
			Field:   rustrestgen.DepsField(call.Name),
			Crate:   r.Options.Naming.RustSDKCrate(call.Name),
			Path:    path,
			Client:  rustsdkgen.SDKStructName(call.Name),
		})
	}
	return deps, nil
}

func (r run) schemaHasSourceFilter(db string) bool {
	prefix := db + "."
	for _, set := range r.Schema.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op == nil || op.Filter == nil || !op.TypeRef.IsArray {
				continue
			}
			td := r.Schema.Types[op.TypeRef.Name]
			if td != nil && td.Source != nil && strings.HasPrefix(td.Source.Target, prefix) {
				return true
			}
		}
	}
	return false
}

// rustQueueTypes sets the Rust types crate of db, the database of the Rust
// API whose crate is at apiDir, in deps when the API declares a worker
// (D65): they declare the queues' messages, which the API's Workers take,
// and hold their descriptors, which the worker claims with and the
// implementation enqueues with. Each worker must handle a queue of db,
// whose Rust types must be generated. A deriver's methods are typed by
// db's tables too (D146). An API with no worker and no deriver loads no
// database here.
func (r run) rustQueueTypes(db, apiDir string, deps *rustrestgen.DepsInfo) error {
	if len(r.Schema.Workers) == 0 && len(r.Schema.Derivers) == 0 {
		return r.rustTableTypes(db, apiDir, deps)
	}
	schema, err := r.LoadDependency(db)
	if err != nil {
		return fmt.Errorf("generator: load %s, the database of %s, whose queues its workers handle or whose tables its derivers fill: %w", db, r.Config.Name, err)
	}
	if err := checkWorkerQueues(r.Schema, db, schema); err != nil {
		return err
	}
	if err := r.checkRustQueuesOutputs(db); err != nil {
		return err
	}
	path, err := naming.RelPath(apiDir, TypesDir(r.Options.OutputRoot, LangRust, db))
	if err != nil {
		return fmt.Errorf("generator: the Rust types of %s from %s: %w", db, r.Config.Name, err)
	}
	deps.DatabaseTypesCrate = r.Options.Naming.RustTypesCrate(db)
	deps.DatabaseTypesPath = path
	return nil
}

// rustTableTypes sets the Rust types of db, the database of the API whose
// crate is at apiDir, in deps when the API has an operation marked
// @tableOperation (D106, D116): its handlers are served from the tables'
// repositories, which the types crate's src/orm.rs holds. The Rust types
// of db must be generated. An API with a @graphOperations set needs them
// too (D138): its operations run through each graph's facade there, and
// read its roots and refs through the repositories. So does an API with a
// @behaviorOperations set over a database whose rows keep to a caller, an
// @audience table or grants (D156, D181): each operation checks the
// caller's reach of its row through the repositories before the core runs.
// So does an API with a @rowFeatureOperations set (#723): its operations
// run through the repositories' references and attachments; and one with
// an @accessGrantsOperations set (#735), whose route reads the grants and
// a target's owner through them.
func (r run) rustTableTypes(db, apiDir string, deps *rustrestgen.DepsInfo) error {
	needed, err := r.checkRustTableTypesOutputs(db)
	if err != nil {
		return err
	}
	if !needed {
		return nil
	}
	path, err := naming.RelPath(apiDir, TypesDir(r.Options.OutputRoot, LangRust, db))
	if err != nil {
		return fmt.Errorf("generator: the Rust types of %s from %s: %w", db, r.Config.Name, err)
	}
	deps.DatabaseTypesCrate = r.Options.Naming.RustTypesCrate(db)
	deps.DatabaseTypesPath = path
	return nil
}

// generateRustAPI emits the Rust REST API crate, its src/config.rs (the
// @envVars loader and the EnvConfig its Deps holds, D57) and its route
// scaffolds, and under Options.ImplementationRoot it scaffolds a missing
// implementation crate. A schema without operations gets its env loader
// from the standalone path.
func (r run) generateRustAPI() error {
	output, envOutput, err := r.rustAPI()
	if err != nil {
		return err
	}
	if output == nil {
		return r.generateEnvConfig(LangRust)
	}
	// Each @tableOperation the Rust server writes no handler for yet
	// (D106, D116) stays a method of the implementation's interface, and
	// the API's other table operations are served.
	for _, op := range output.UnservedTables {
		r.Warnf("%s: the Rust server writes no handler for %s, a @tableOperation (D106): %s; it stays a method of the implementation's interface, to be written by hand, with the same route and types",
			r.Config.Name, op.Operation, op.Reason)
	}

	dir := APIDir(r.Options.OutputRoot, r.Config.Name)
	if err := rustrestgen.SetReplacePaths(output, r.Options.Paths, dir); err != nil {
		return fmt.Errorf("generator: rust api for %s: %w", r.Config.Name, err)
	}
	if err := r.cleanForeignAPIDir(dir, APILanguageRust); err != nil {
		return fmt.Errorf("generator: rust api for %s: %w", r.Config.Name, err)
	}
	if err := rustrestgen.WriteAPI(output, dir); err != nil {
		return fmt.Errorf("generator: rust api for %s: %w", r.Config.Name, err)
	}
	r.Done("api-rust", dir)
	if envOutput != nil {
		if err := envgen.WriteRustConfig(envOutput, dir); err != nil {
			return fmt.Errorf("generator: env config for %s: %w", r.Config.Name, err)
		}
		r.Done("env-config", dir)
	}

	if r.Options.ImplementationRoot != "" {
		if err := r.measure("output.api.scaffold-implementation", func() error {
			return r.scaffoldRustImplementation(output, r.Options.ImplementationRoot)
		}); err != nil {
			return err
		}
	}

	if subdir := r.Outputs.API.ScaffoldsOutputDir; subdir != "" {
		scaffoldsDir := filepath.Join(r.Options.ServicePath, subdir)
		scaffolds, err := rustrestgen.WriteScaffolds(output, scaffoldsDir)
		if err != nil {
			return fmt.Errorf("generator: rust api scaffolds for %s: %w", r.Config.Name, err)
		}
		r.Logf("  + api scaffolds: %d created, %d skipped (existing) in %s\n",
			len(scaffolds.Generated), len(scaffolds.Skipped), scaffoldsDir)
	}
	return nil
}

// scaffoldRustImplementation writes the scaffold of the API's Rust
// implementation crate under repoRoot, at the naming file's
// [implementation_paths] rust template, when that crate is missing (D57),
// and warns of dependencies an existing crate's Cargo.toml lacks (D100).
func (r run) scaffoldRustImplementation(output *rustrestgen.APIOutput, repoRoot string) error {
	dir := r.Options.Naming.RustImplementationDir(repoRoot, output.SchemaName)
	apiDir := APIDir(r.Options.OutputRoot, output.SchemaName)
	written, err := rustrestgen.WriteImplementationScaffold(output, dir, apiDir, r.Options.Paths, r.Options.Naming)
	if err != nil {
		return fmt.Errorf("generator: implementation scaffold for %s: %w", output.SchemaName, err)
	}
	if written {
		r.Logf("  + implementation scaffold of %s written to %s\n", output.SchemaName, dir)
		return nil
	}
	if deps, err := rustrestgen.ImplementationDependencies(output, dir, apiDir, r.Options.Paths, r.Options.Naming); err == nil {
		r.warnCrateDependencies(fmt.Sprintf("the implementation of %s", output.SchemaName), dir, deps, "its scaffold depends on now")
	}
	return nil
}

// generateEnvConfig emits the standalone env-var loaders for schemas whose
// API path does not write them: env-only schemas (no operations). It writes
// one loader per language, LangGo or LangRust, side by side with one values
// schema; no language writes the values schema alone (see
// envLoaderLanguages). Silently does nothing when the schema declares no
// @envVars type.
func (r run) generateEnvConfig(languages ...string) error {
	deps, err := r.loadDependencySchemas()
	if err != nil {
		return err
	}

	output, err := envgen.GenerateWithOptions(r.Schema, envgen.Options{
		SchemaName:   r.Config.Name,
		Dependencies: deps,
		Naming:       r.Options.Naming,
	})
	if err != nil {
		return fmt.Errorf("generator: env config for %s: %w", r.Config.Name, err)
	}
	if output == nil {
		return nil
	}

	dir := APIDir(r.Options.OutputRoot, r.Config.Name)
	targetLangs := make([]string, 0, len(languages))
	for _, lang := range languages {
		switch lang {
		case LangGo:
			targetLangs = append(targetLangs, APILanguageGo)
		case LangRust:
			targetLangs = append(targetLangs, APILanguageRust)
		default:
			return fmt.Errorf("generator: env config for %s: no env loader is written in %q", r.Config.Name, lang)
		}
	}
	if err := r.cleanForeignAPIDir(dir, targetLangs...); err != nil {
		return fmt.Errorf("generator: env config for %s: %w", r.Config.Name, err)
	}
	for _, lang := range languages {
		switch lang {
		case LangGo:
			if output.IndirectModules, err = r.goTypesClosure(r.Schema); err != nil {
				return err
			}
			if err = envgen.SetReplacePaths(output, r.Options.Paths, dir); err != nil {
				return fmt.Errorf("generator: env config replace paths for %s: %w", r.Config.Name, err)
			}
			envgen.SetReleasePins(output, r.releasePins())
			err = envgen.WriteConfigModule(output, dir)
		case LangRust:
			err = envgen.WriteRustConfig(output, dir)
		}
		if err != nil {
			return fmt.Errorf("generator: env config for %s: %w", r.Config.Name, err)
		}
	}
	if len(languages) == 0 {
		if err := envgen.WriteValuesSchema(output, dir); err != nil {
			return fmt.Errorf("generator: env config for %s: %w", r.Config.Name, err)
		}
	}

	r.Done("env-config", dir)
	// The TypeScript and Python loaders live in their types packages
	// (generateTSTypes, generatePyTypes), so only a run with none of the
	// four has no loader.
	if len(languages) == 0 && !r.Outputs.TypesEnabled(LangTypeScript) && !r.Outputs.TypesEnabled(LangPython) {
		r.Logf("  - env-config: values-schema.json only, no loader; enable outputs.types.go for the Go loader, which imports the Go types, outputs.types.rust for the Rust one, outputs.types.typescript for the TypeScript one, or outputs.types.python for the Python one\n")
	}
	return nil
}

// generateSDKs runs the per-language client SDK generators selected by
// outputs.sdk.
func (r run) generateSDKs() error {
	for _, lang := range r.Outputs.EnabledSDKLanguages() {
		switch lang {
		case LangTypeScript:
			if err := r.measure("output.sdk-typescript", r.generateTypeScriptSDK); err != nil {
				return err
			}
		case LangGo:
			if err := r.measure("output.sdk-go", r.generateGoSDK); err != nil {
				return err
			}
		case LangPython:
			if err := r.measure("output.sdk-python", r.generatePythonSDK); err != nil {
				return err
			}
		case LangRust:
			if err := r.measure("output.sdk-rust", r.generateRustSDK); err != nil {
				return err
			}
		default:
			r.Skip("sdk-" + lang)
		}
	}
	return nil
}

// generateTypeScriptSDK emits the TypeScript client SDK with LLM tool-call
// bindings. The SDK parses responses with the generated TS types package, so
// the type output is regenerated here for its parseable type set.
func (r run) generateTypeScriptSDK() error {
	var apiOutput *apigen.APIOutput
	if err := r.measure("output.sdk-typescript.prepare", func() error {
		var err error
		apiOutput, err = r.APIOutput()
		return err
	}); err != nil {
		return err
	}
	if apiOutput == nil {
		r.Skip("sdk-typescript")
		return nil
	}

	var deps map[string]*ir.Schema
	depPackages := map[string]string{}
	if err := r.measure("output.sdk-typescript.prepare", func() error {
		var err error
		deps, err = r.loadDependencySchemas()
		if err != nil {
			return err
		}
		depPackages = make(map[string]string, len(deps))
		for name := range deps {
			depPackages[name] = r.Options.Naming.NpmTypesPackage(name)
		}
		return nil
	}); err != nil {
		return err
	}
	var tsOutput *tsgen.ModuleOutput
	if err := r.measure("output.sdk-typescript.generate-types", func() error {
		var err error
		tsOutput, err = tsgen.Generate(r.Schema, tsgen.Options{
			SchemaName:         r.Config.Name,
			Dependencies:       deps,
			DependencyPackages: depPackages,
			Naming:             r.Options.Naming,
			Registry:           r.Registry,
			Clock:              r.Options.Clock,
		})
		return err
	}); err != nil {
		return fmt.Errorf("generator: typescript sdk for %s: %w", r.Config.Name, err)
	}

	var sdkOutput *sdkgen.SDKOutput
	if err := r.measure("output.sdk-typescript.generate", func() error {
		var err error
		sdkOutput, err = sdkgen.Generate(apiOutput, tsgen.ParseableTypeNames(tsOutput), r.Options.Clock)
		return err
	}); err != nil {
		return fmt.Errorf("generator: typescript sdk for %s: %w", r.Config.Name, err)
	}
	// An API whose authDb has a User table verifies the session cookie
	// another API's login set, so its SDK takes the credentials mode too
	// (D50).
	if sdkOutput != nil && !sdkOutput.CookieSessions {
		authDB, err := r.authDB()
		if err != nil {
			return err
		}
		sdkOutput.CookieSessions = authDB != nil && authDB.UserTable() != nil
	}
	// A browser's SDK may load superscalar on its first call (D82).
	if sdkOutput != nil {
		sdkOutput.LazyValidation = r.Outputs.SDKLazyValidation()
	}

	dir := SDKDir(r.Options.OutputRoot, "typescript", r.Config.Name)
	if err := r.measure("output.sdk-typescript.write", func() error {
		if err := sdkgen.WriteSDKWithToolsProfiled(sdkOutput, apiOutput, dir, r.Options.Clock, r.Options.Profile, r.Options.SkipFormat, codegenProfilePrefixes("output.sdk-typescript")...); err != nil {
			return err
		}
		return r.writeTypeScriptWorkspace()
	}); err != nil {
		return fmt.Errorf("generator: typescript sdk for %s: %w", r.Config.Name, err)
	}

	r.Done("sdk-typescript", dir)
	if r.Outputs.SDKUI() {
		return r.measure("output.ui-typescript", func() error {
			return r.generateTypeScriptUI(deps, apiOutput, sdkOutput)
		})
	}
	return nil
}

// generateTypeScriptUI writes the API's form and record models, and
// React's components over them, beside its TypeScript SDK (#699): a
// package of its own at UIDir, a member of the Bun workspace that a Site
// calling the API imports.
func (r run) generateTypeScriptUI(deps map[string]*ir.Schema, apiOutput *apigen.APIOutput, sdkOutput *sdkgen.SDKOutput) error {
	pkg, err := tsuigen.Generate(tsuigen.Options{
		Schema:       r.Schema,
		Dependencies: deps,
		API:          apiOutput,
		SDK:          sdkOutput,
		Naming:       r.Options.Naming,
		Note:         func(note string) { r.Logf("  - %s: %s\n", tsuigen.Name, note) },
	})
	if err != nil {
		return fmt.Errorf("generator: typescript ui for %s: %w", r.Config.Name, err)
	}
	dir := UIDir(r.Options.OutputRoot, LangTypeScript, r.Config.Name)
	if err := pkg.Write(dir); err != nil {
		return fmt.Errorf("generator: typescript ui for %s: %w", r.Config.Name, err)
	}
	if err := r.writeTypeScriptWorkspace(); err != nil {
		return err
	}
	r.Done(tsuigen.Name, dir)
	return nil
}

// generateGoSDK emits the Go client SDK with LLM tool-call bindings.
func (r run) generateGoSDK() error {
	var apiOutput *apigen.APIOutput
	if err := r.measure("output.sdk-go.prepare", func() error {
		var err error
		apiOutput, err = r.APIOutput()
		return err
	}); err != nil {
		return err
	}
	if apiOutput == nil {
		r.Skip("sdk-go")
		return nil
	}

	modulePath := r.Options.Naming.GoSDKModule(r.Config.Name)
	var sdkOutput *gosdkgen.SDKOutput
	if err := r.measure("output.sdk-go.generate", func() error {
		var err error
		sdkOutput, err = gosdkgen.Generate(apiOutput, modulePath, "sdk", r.Options.Clock)
		return err
	}); err != nil {
		return fmt.Errorf("generator: go sdk for %s: %w", r.Config.Name, err)
	}

	closure, err := r.goTypesClosure(r.Schema)
	if err != nil {
		return err
	}
	sdkOutput.IndirectModules = closure

	dir := SDKDir(r.Options.OutputRoot, "go", r.Config.Name)
	typesDir := TypesDir(r.Options.OutputRoot, "go", r.Config.Name)
	if err := gosdkgen.SetReplacePaths(sdkOutput, r.Options.Paths, dir); err != nil {
		return fmt.Errorf("generator: go sdk for %s: %w", r.Config.Name, err)
	}
	gosdkgen.SetReleasePins(sdkOutput, r.releasePins())
	if err := r.measure("output.sdk-go.write", func() error {
		return gosdkgen.WriteSDKWithToolsProfiled(sdkOutput, apiOutput, dir, typesDir, r.Options.Clock, r.Options.Profile, r.Options.SkipFormat, codegenProfilePrefixes("output.sdk-go")...)
	}); err != nil {
		return fmt.Errorf("generator: go sdk for %s: %w", r.Config.Name, err)
	}

	r.Done("sdk-go", dir)
	return nil
}

// generatePythonSDK emits the Python client SDK. Package naming defaults are
// derived inside pysdkgen from the API output's schema name.
func (r run) generatePythonSDK() error {
	apiOutput, err := r.APIOutput()
	if err != nil {
		return err
	}
	if apiOutput == nil {
		r.Skip("sdk-python")
		return nil
	}

	sdkOutput, err := pysdkgen.Generate(apiOutput, "", "", r.Options.Clock)
	if err != nil {
		return fmt.Errorf("generator: python sdk for %s: %w", r.Config.Name, err)
	}

	dir := SDKDir(r.Options.OutputRoot, "python", r.Config.Name)
	if err := pysdkgen.WriteSDK(sdkOutput, dir); err != nil {
		return fmt.Errorf("generator: python sdk for %s: %w", r.Config.Name, err)
	}

	r.Done("sdk-python", dir)
	return nil
}

// generateRustSDK emits the Rust client SDK with LLM tool-call bindings.
func (r run) generateRustSDK() error {
	apiOutput, err := r.APIOutput()
	if err != nil {
		return err
	}
	if apiOutput == nil {
		r.Skip("sdk-rust")
		return nil
	}

	crateName := r.Options.Naming.RustSDKCrate(r.Config.Name)
	sdkOutput, err := rustsdkgen.Generate(apiOutput, crateName, r.Options.Naming.RustTypesCrate(r.Config.Name), r.Options.Clock)
	if err != nil {
		return fmt.Errorf("generator: rust sdk for %s: %w", r.Config.Name, err)
	}
	// An MCP server written in Rust calls the SDK's tools by name
	// (outputs.sdk.rust.mcpDispatch).
	if sdkOutput != nil {
		sdkOutput.MCPDispatch = r.Outputs.RustSDKMCPDispatch()
	}

	dir := SDKDir(r.Options.OutputRoot, "rust", r.Config.Name)
	typesDir := TypesDir(r.Options.OutputRoot, "rust", r.Config.Name)
	if err := rustsdkgen.WriteSDKWithTools(sdkOutput, apiOutput, dir, typesDir, r.Options.Clock); err != nil {
		return fmt.Errorf("generator: rust sdk for %s: %w", r.Config.Name, err)
	}

	r.Done("sdk-rust", dir)
	return nil
}

// declaresBehaviorSignals reports whether a table of schema composes a
// behavior that declares signals (registry.EmitsSignals, D77's primitive
// 2), whose Go ORM reports them once their transaction commits (#1169).
func declaresBehaviorSignals(schema *ir.Schema) bool {
	for _, td := range schema.Types {
		for _, ref := range td.TableBehaviors() {
			if registry.EmitsSignals(ref.Name) {
				return true
			}
		}
	}
	return false
}
