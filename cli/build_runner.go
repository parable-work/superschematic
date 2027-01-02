package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"

	"github.com/parable-work/superschematic/internal/buildcache"
	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/profile"
	"github.com/parable-work/superschematic/internal/sentinel"
	"github.com/parable-work/superschematic/internal/writer"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

type buildServiceOptions struct {
	ServicePath string
	OutputRoot  string
	// SchemasRoot is the schemas root the command resolved. The
	// authoring-import depfile goes under it, not under OutputRoot.
	SchemasRoot    string
	Paths          naming.LocalPaths
	LoadOptions    []loader.Option
	LoadDependency func(name string) (*ir.Schema, error)
	Log            io.Writer
	Profile        *profile.Profiler
	EmitIR         bool
	SkipFormat     bool
	Naming         naming.Naming
	Registry       *registry.Registry

	// DependencyConfig is generator.Options.DependencyConfig: build-all and
	// build --with-deps set it, a single build leaves it nil.
	DependencyConfig func(name string) (*schemaconfig.SchemaConfig, bool)

	// LoadDependencyConfig is generator.Options.LoadDependencyConfig: every
	// build sets it.
	LoadDependencyConfig func(name string) (*schemaconfig.SchemaConfig, error)

	// DependencyFieldNames is generator.Options.DependencyFieldNames: returns
	// per-service [derived_fields] for imported prebuilt binaries.
	DependencyFieldNames func(name string) *ir.DerivedFieldNames
	DependencyArtifacts  func(name string) map[string]ir.PrebuiltImage

	// APILanguage, when set, replaces the loaded config's
	// outputs.api.language (build --api-language).
	APILanguage string

	// Stage runs part of the service's generators (generator.Options.Stage):
	// build-all and build --with-deps split a service whose API calls one
	// built after it into a base and a server stage.
	Stage registry.BuildStage

	// Loaded is the schema and config already read by this command, either
	// to resolve the stack or to build the base stage.
	Loaded *buildServiceResult

	// ImplementationRoot is generator.Options.ImplementationRoot: the
	// repository root under build --scaffold, else empty.
	ImplementationRoot string

	// RewriteMigrations is generator.Options.RewriteMigrations: build
	// --rewrite-migration's stamps, else empty.
	RewriteMigrations []string

	// WroteSource is generator.Options.WroteSource: a build that stamps its
	// services sets it.
	WroteSource func(path string, content []byte)

	// ForceWorkersBundles is generator.Options.ForceWorkersBundles.
	ForceWorkersBundles bool
	// Clock is generator.Options.Clock.
	Clock codegen.Clock
}

type buildServiceResult struct {
	Schema          *ir.Schema
	Config          *schemaconfig.SchemaConfig
	GeneratorResult *generator.Result
}

// withAPILanguage returns a copy of cfg whose outputs.api.language is
// language, leaving cfg as it was. The config must enable outputs.api; the
// generator then checks that it enables the types the language's server
// needs, as it checks a committed language.
func withAPILanguage(cfg *schemaconfig.SchemaConfig, language string) (*schemaconfig.SchemaConfig, error) {
	api, _ := cfg.Outputs["api"].(map[string]any)
	if enabled, _ := api["enabled"].(bool); !enabled {
		return nil, fmt.Errorf("--api-language %s: %s does not enable outputs.api", language, cfg.Name)
	}
	overridden := *cfg
	overridden.Outputs = maps.Clone(cfg.Outputs)
	apiOutput := maps.Clone(api)
	apiOutput["language"] = language
	overridden.Outputs["api"] = apiOutput
	return &overridden, nil
}

func buildService(opts buildServiceOptions) (*buildServiceResult, error) {
	if opts.Loaded != nil && opts.Stage == registry.StageServer {
		return generateService(opts, opts.Loaded.Schema, opts.Loaded.Config)
	}
	prof := opts.Profile
	loadOpts := append([]loader.Option(nil), opts.LoadOptions...)
	loadOpts = append(loadOpts, loader.WithProfiler(prof), loader.WithNaming(opts.Naming), loader.WithRegistry(opts.Registry))

	var schema *ir.Schema
	var cfg *schemaconfig.SchemaConfig
	if opts.Loaded != nil {
		schema, cfg = opts.Loaded.Schema, opts.Loaded.Config
	} else if err := prof.Measure("build.load", func() error {
		var err error
		schema, cfg, err = loader.LoadServiceWithConfig(opts.ServicePath, loadOpts...)
		return err
	}); err != nil {
		return nil, err
	}
	if opts.APILanguage != "" {
		overridden, err := withAPILanguage(cfg, opts.APILanguage)
		if err != nil {
			return nil, err
		}
		cfg = overridden
	}

	if opts.EmitIR {
		out, err := json.MarshalIndent(schema, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("marshaling IR: %w", err)
		}
		_, _ = fmt.Fprintln(opts.Log, string(out))
		return &buildServiceResult{Schema: schema, Config: cfg}, nil
	}

	_, _ = fmt.Fprintf(opts.Log, "Loaded schema %s (kind %s): %d types, %d enums, %d scalars, %d operation sets\n",
		schema.Name, schema.Kind, len(schema.Types), len(schema.Enums), len(schema.Scalars), len(schema.OperationSets))

	if err := prof.Measure("build.service-sentinel", func() error {
		if !hasServiceSentinel(opts.ServicePath, cfg, opts.Registry) {
			return nil
		}
		changed, err := sentinel.EmitHandle(opts.ServicePath, cfg, opts.Registry, sentinel.HandleTypesOf(schema))

		if err != nil {
			return fmt.Errorf("emitting service sentinel: %w", err)
		}
		if changed {
			_, _ = fmt.Fprintf(opts.Log, "  + sentinel written (%s)\n", sentinel.GeneratedFile)
		} else {
			_, _ = fmt.Fprintln(opts.Log, "  - sentinel up to date")
		}
		tablesChanged, err := emitGeneratedTables(opts.ServicePath, schema, opts.Registry)
		if err != nil {
			return err
		}
		if tablesChanged {
			_, _ = fmt.Fprintf(opts.Log, "  + generated tables written (%s)\n", sentinel.TablesFile)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	return generateService(opts, schema, cfg)
}

// emitGeneratedTables writes the declarations of the tables a DB schema's
// version graphs generate beside the service's sentinel
// (sentinel.TablesFile), so a TypeScript schema can name one in @source
// (#1031), and removes the file when the schema generates none. It reports
// whether anything on disk changed.
func emitGeneratedTables(servicePath string, schema *ir.Schema, reg *registry.Registry) (bool, error) {
	content, err := writer.GeneratedTables(schema, reg)
	if err != nil {
		return false, fmt.Errorf("declaring the generated tables: %w", err)
	}
	changed, err := sentinel.EmitTables(servicePath, content)
	if err != nil {
		return false, fmt.Errorf("writing %s: %w", sentinel.TablesFile, err)
	}
	return changed, nil
}

// hasServiceSentinel reports whether the service at servicePath has a
// sentinel, the handle other configs import (D34), which a build or a check
// writes from its loaded schema: a TypeScript service whose kind has one.
func hasServiceSentinel(servicePath string, cfg *schemaconfig.SchemaConfig, reg *registry.Registry) bool {
	if _, err := os.Stat(filepath.Join(servicePath, "tsconfig.json")); err != nil {
		return false
	}
	return !sentinel.Skips(reg, cfg.Kind)
}

// generateService runs the generators of opts.Stage on a loaded service.
// The base and the whole stage also write the authoring-import depfile;
// the server stage leaves it to the base stage before it.
func generateService(opts buildServiceOptions, schema *ir.Schema, cfg *schemaconfig.SchemaConfig) (*buildServiceResult, error) {
	prof := opts.Profile
	outputRoot := opts.OutputRoot
	if outputRoot == "" {
		outputRoot = filepath.Join(opts.ServicePath, "..", "..", "dist")
	}
	absOutputRoot, err := filepath.Abs(outputRoot)
	if err != nil {
		return nil, fmt.Errorf("resolving output root: %w", err)
	}

	// The repository root is the parent of the schemas root, as the
	// commands resolve it.
	repositoryRoot := ""
	if opts.SchemasRoot != "" {
		repositoryRoot = filepath.Dir(opts.SchemasRoot)
	}

	// Prune output directories that this service's previous build produced
	// under absOutputRoot and its config no longer lists (once per service,
	// on the base or whole stage, since ExpectedOutputDirs covers every
	// stage). Unowned directories with no record stay untouched so
	// schemadeps still refuses them.
	var expectedDirs []string
	if opts.Stage != registry.StageServer {
		expectedDirs, err = generator.ExpectedOutputDirs(absOutputRoot, cfg, opts.ServicePath, opts.Registry)
		if err != nil {
			return nil, err
		}
		// A standalone build or failed stage can replace files without
		// writing a new stamp. Invalidate any previous one before modifying
		// the output, even when this command does not use stamps.
		if err := invalidateBuildStamp(absOutputRoot, cfg.Name); err != nil {
			return nil, err
		}
		if err := pruneServiceOutputs(absOutputRoot, cfg.Name, expectedDirs, opts.Log); err != nil {
			return nil, err
		}
	}

	var result *generator.Result
	if err := prof.Measure("build.generate", func() error {
		var err error
		result, err = generator.Run(schema, cfg, generator.Options{
			OutputRoot:     absOutputRoot,
			ServicePath:    opts.ServicePath,
			Paths:          opts.Paths,
			LoadDependency: opts.LoadDependency,
			Log:            opts.Log,
			Profile:        prof,
			SkipFormat:     opts.SkipFormat,
			Naming:         opts.Naming,
			Registry:       opts.Registry,

			DependencyConfig:     opts.DependencyConfig,
			LoadDependencyConfig: opts.LoadDependencyConfig,
			DependencyFieldNames: opts.DependencyFieldNames,
			DependencyArtifacts:  opts.DependencyArtifacts,
			Stage:                opts.Stage,
			ImplementationRoot:   opts.ImplementationRoot,
			ForceWorkersBundles:  opts.ForceWorkersBundles,
			Clock:                opts.Clock,
			RewriteMigrations:    opts.RewriteMigrations,
			WroteSource:          opts.WroteSource,
			RepositoryRoot:       repositoryRoot,
			SchemasRoot:          opts.SchemasRoot,
		})
		return err
	}); err != nil {
		return nil, err
	}

	if opts.Stage == registry.StageServer {
		_, _ = fmt.Fprintf(opts.Log, "Server stage complete: %d outputs generated, %d skipped\n",
			len(result.Outputs), len(result.Skipped))
		return &buildServiceResult{Schema: schema, Config: cfg, GeneratorResult: result}, nil
	}

	// Persist the sidecar documents' crawled module graph for cache
	// invalidation. Runs for single-schema builds
	// too, so a direct `superschematic build` refreshes the depfile.
	if err := prof.Measure("build.authoring-imports", func() error {
		hasDocs := len(schema.Documents) > 0
		return buildcache.WriteAuthoringImports(opts.SchemasRoot, schema.Name, opts.ServicePath, schema.AuthoringImports, hasDocs)
	}); err != nil {
		return nil, err
	}
	// The same for the services the schema's decorator arguments name
	// (D41), which only a load finds.
	if err := prof.Measure("build.schema-references", func() error {
		return buildcache.WriteSchemaReferences(opts.SchemasRoot, schema.Name, schema.References, schema.IdentitySentinels)
	}); err != nil {
		return nil, err
	}
	if err := prof.Measure("build.service-outputs", func() error {
		return buildcache.WriteServiceOutputs(absOutputRoot, cfg.Name, expectedDirs)
	}); err != nil {
		return nil, err
	}

	label := "Build"
	if opts.Stage == registry.StageBase {
		label = "Base stage"
	}
	_, _ = fmt.Fprintf(opts.Log, "%s complete: %d outputs generated, %d skipped\n",
		label, len(result.Outputs), len(result.Skipped))
	return &buildServiceResult{Schema: schema, Config: cfg, GeneratorResult: result}, nil
}

// pruneServiceOutputs removes output directories recorded by service's last
// build under outputRoot that expectedDirs no longer lists, logging each
// directory removed.
func pruneServiceOutputs(outputRoot, service string, expectedDirs []string, log io.Writer) error {
	pruned, err := buildcache.PruneStaleOutputs(outputRoot, service, expectedDirs)
	if err != nil {
		return fmt.Errorf("pruning stale outputs for %s: %w", service, err)
	}
	if log != nil {
		for _, rel := range pruned {
			_, _ = fmt.Fprintf(log, "  - pruned stale output %s\n", rel)
		}
	}
	return nil
}
