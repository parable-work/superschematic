package tsreader

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/loader/verify"
	"github.com/parable-work/superschematic/internal/profile"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// languagePrimitiveNames are the host-language primitives usable directly as
// field types; they resolve without a scalar or type definition.
var languagePrimitiveNames = []string{"string", "number", "boolean"}

// Option adjusts one TypeScript frontend load.
type Option func(*options)

type options struct {
	profile      *profile.Profiler
	programCache *ProgramCache
	registry     *registry.Registry
}

// WithRegistry supplies the registry the walker dispatches decorators
// through and reads kind rules from. Without it the frontend uses a core
// registry built from the default naming.
func WithRegistry(reg *registry.Registry) Option {
	return func(o *options) {
		o.registry = reg
	}
}

// coreRegistry is the frontend's fallback when no registry is supplied:
// core kinds and decorators under the default naming. It is not finalized;
// the loader resolves no pipelines.
func coreRegistry() *registry.Registry {
	return registry.New(naming.Default())
}

// WithProfiler enables phase timing for the TypeScript frontend.
func WithProfiler(prof *profile.Profiler) Option {
	return func(o *options) {
		o.profile = prof
	}
}

// WithProgramCache enables the build-all shared TypeScript program.
func WithProgramCache(cache *ProgramCache) Option {
	return func(o *options) {
		o.programCache = cache
	}
}

// LoadService is the TypeScript frontend entrypoint: it loads one service
// directory (schema.config.{ts,json,yaml} + src/*.schema.ts) and returns the
// v2 Schema IR plus the context the format-agnostic verification pass needs
// (dependency kinds, import sites with locations, compiler-resolved @source
// targets). The caller -- the format-dispatching loader -- runs the pass.
//
// The pipeline is: create one Corsa program per service from its
// tsconfig.json; gate on compiler diagnostics (a type error in a schema file
// IS a schema error); statically read the config; walk every schema file's
// AST into IR; then run the IR-level validation. All schema mistakes come
// back as a SchemaErrorList with file:line:col locations.
func LoadService(servicePath string) (*ir.Schema, *verify.Input, error) {
	schema, _, in, err := LoadServiceWithConfig(servicePath)
	return schema, in, err
}

// ReadServiceConfig statically reads just the service configuration from a
// TypeScript-form service directory: program construction plus the
// defineConfig read, with no diagnostics gating and no schema walk. Build-plan
// discovery uses it to read every service's config without paying for (or
// being blocked by) a full load.
func ReadServiceConfig(servicePath string, reg *registry.Registry) (*SchemaConfig, error) {
	return withConfigWalker(servicePath, reg, func(w *walker, sp *serviceProgram) (*SchemaConfig, error) {
		return readConfig(w, sp.servicePath, sp.configFile)
	})
}

// ReadServiceIdentity reads only the name and kind of a TypeScript-form
// service config, the two facts a sentinel is made of. It evaluates no other
// key, so it reads a config that imports a sibling's sentinel before that
// sentinel exists: the sentinel sweep uses it, and runs before discovery
// (D34).
func ReadServiceIdentity(servicePath string, reg *registry.Registry) (*SchemaConfig, error) {
	return withConfigWalker(servicePath, reg, func(w *walker, sp *serviceProgram) (*SchemaConfig, error) {
		if sp.configFile == nil {
			return schemaconfig.ReadFile(sp.servicePath, w.reg)
		}
		if _, _, _, err := schemaconfig.Locate(sp.servicePath); err != nil {
			return nil, err
		}
		return readConfigIdentityTS(w, sp.configFile)
	})
}

// withConfigWalker builds the service's program and a walker over it that
// carries no schema, and passes both to read.
func withConfigWalker(servicePath string, reg *registry.Registry, read func(*walker, *serviceProgram) (*SchemaConfig, error)) (*SchemaConfig, error) {
	if reg == nil {
		reg = coreRegistry()
	}
	sp, err := newServiceProgram(servicePath, nil, nil)
	if err != nil {
		return nil, err
	}
	defer sp.close()

	bootstrap := &walker{
		checker:     sp.checker(),
		packages:    newPackageIndex(),
		sp:          sp,
		servicePath: sp.servicePath,
		reg:         reg,
	}
	return read(bootstrap, sp)
}

// LoadServiceWithConfig is LoadService plus the statically-read service
// configuration; the generators need the config's outputs block.
func LoadServiceWithConfig(servicePath string, opts ...Option) (*ir.Schema, *SchemaConfig, *verify.Input, error) {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	if o.registry == nil {
		o.registry = coreRegistry()
	}
	// A service the shared program was not built over gets its own program.
	cache := o.programCache
	if cache != nil && !cache.covers(servicePath) {
		cache = nil
	}
	if cache != nil {
		unlock := cache.lockLoad()
		defer unlock()
	}

	var sp *serviceProgram
	if err := o.profile.Measure("tsreader.program", func() error {
		var err error
		sp, err = newServiceProgram(servicePath, o.profile, cache)
		return err
	}); err != nil {
		return nil, nil, nil, err
	}
	defer sp.close()

	var diagErrs SchemaErrorList
	if err := o.profile.Measure("tsreader.diagnostics", func() error {
		diagErrs = sp.diagnostics()
		return nil
	}); err != nil {
		return nil, nil, nil, err
	}
	if len(diagErrs) > 0 {
		return nil, nil, nil, diagErrs
	}

	packages := newPackageIndex()

	// The config read shares the walker's evaluator; kind is unknown until
	// the config is read, so the bootstrap walker carries no schema.
	bootstrap := &walker{
		checker:     sp.checker(),
		packages:    packages,
		sp:          sp,
		servicePath: sp.servicePath,
		reg:         o.registry,
	}
	var cfg *SchemaConfig
	if err := o.profile.Measure("tsreader.config", func() error {
		var err error
		cfg, err = readConfig(bootstrap, sp.servicePath, sp.configFile)
		return err
	}); err != nil {
		return nil, nil, nil, err
	}

	schema := cfg.NewSchema()
	w := newWalker(sp, cfg, schema, packages, o.registry)
	if err := o.profile.Measure("tsreader.walk", func() error {
		for _, file := range sp.schemaFiles {
			w.walkFile(file)
		}
		w.finishIdentityTraits()
		w.finishQueries()
		w.finishImports()
		return nil
	}); err != nil {
		return nil, nil, nil, err
	}

	if len(w.errs) > 0 {
		return nil, nil, nil, w.errs
	}

	externals := make(map[string]bool, len(w.externals)+len(languagePrimitiveNames))
	for name := range w.externals {
		externals[name] = true
	}
	for _, name := range languagePrimitiveNames {
		externals[name] = true
	}
	var errs SchemaErrorList
	if err := o.profile.Measure("tsreader.validate-ir", func() error {
		if validationErrs := schema.Validate(ir.WithKnownExternals(externals)); len(validationErrs) > 0 {
			for _, e := range validationErrs {
				errs = append(errs, &SchemaError{Msg: fmt.Sprintf("%s: %s", cfg.Name, e.Error())})
			}
		}
		return nil
	}); err != nil {
		return nil, nil, nil, err
	}
	if len(errs) > 0 {
		return nil, nil, nil, errs
	}

	deps := make(map[string]ir.SchemaKind, len(cfg.Dependencies))
	for _, dep := range cfg.Dependencies {
		deps[dep.Name] = dep.Kind
	}
	in := &verify.Input{
		Locations:      w.locations,
		Dependencies:   deps,
		ImportSites:    w.importSites,
		CapabilityUses: w.capabilityUses,
		ExternalTypes:  w.externalTypes,
		ExternalEnums:  w.externalEnums,
		ExternalUnions: w.externalUnions,
	}
	return schema, cfg, in, nil
}
