package generator

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apideps"
	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/gosdkgen"
	"github.com/parable-work/superschematic/internal/generator/importplan"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustsdkgen"
	"github.com/parable-work/superschematic/internal/generator/sdkgen"
	ir "github.com/parable-work/superschematic/ir"
)

// restInputs are the inputs to both translations of the common API model.
type restInputs struct {
	api       *apigen.APIOutput
	schemas   map[string]*ir.Schema
	authDB    *ir.Schema
	importers *importplan.Plan
}

func (r run) restInputs() (restInputs, error) {
	var in restInputs
	if err := r.measure("output.api.prepare", func() error {
		var err error
		in.api, err = r.APIOutput()
		return err
	}); err != nil {
		return in, err
	}
	var err error
	if in.schemas, err = r.loadDependencySchemas(); err != nil {
		return in, err
	}
	if in.authDB, err = r.authDB(); err != nil {
		return in, err
	}
	in.importers, err = r.importPlan()
	return in, err
}

func (r run) restEnv(in restInputs, opts envgen.Options) (*envgen.ConfigOutput, error) {
	opts.SchemaName = r.Config.Name
	opts.Dependencies = in.schemas
	opts.Naming = r.Options.Naming
	opts.Derived, opts.Callers = true, true
	env, err := envgen.GenerateWithOptions(r.Schema, opts)
	if err != nil {
		return nil, fmt.Errorf("generator: env config for %s: %w", r.Config.Name, err)
	}
	return env, nil
}

// apiDepsBuilder gathers the same resources for each server. Each target
// calls these steps in its existing validation order: Rust checks stores
// before database wiring, Go and TypeScript after calls.
type apiDepsBuilder struct {
	run
	apideps.Core
	language string
	field    func(string) string
	roots    []*ir.Schema // Go types closure, database before SDK clients
}

func (d *apiDepsBuilder) database() error {
	db, _, ok := d.Schema.Database()
	if !ok && len(d.Schema.Workers) > 0 {
		return fmt.Errorf("generator: %s declares workers, and connects to no database, which holds their queues; set its authDb to the DB service that declares them (D53)", d.Config.Name)
	}
	d.Database = db
	return nil
}

// formulaSource names the table field for which the server starts the
// formula evaluator (#1314).
func formulaSource(schema *ir.Schema) string {
	if table, field, ok := firstFormulaSource(schema); ok {
		return table + "." + field
	}
	return ""
}

func (d *apiDepsBuilder) clients() error {
	for _, ref := range d.Schema.Calls {
		name := ref.Name
		if err := d.checkClientOutput(name, d.language); err != nil {
			return err
		}
		call := apideps.Call{Service: name, Field: d.field(name)}
		switch d.language {
		case LangGo:
			schema, err := d.loadCalled(name)
			if err != nil {
				return err
			}
			d.roots = append(d.roots, schema)
			call.Module = d.Options.Naming.GoSDKModule(name)
			call.Alias = toGoPackageName(name) + "sdk"
			call.Client = gosdkgen.ClientTypeName(name)
		case LangTypeScript:
			call.Package = d.Options.Naming.NpmSDKPackage(name)
			call.Client = sdkgen.ClassName(name)
		case LangRust:
			path, err := naming.RelPath(APIDir(d.Options.OutputRoot, d.Config.Name), SDKDir(d.Options.OutputRoot, LangRust, name))
			if err != nil {
				return fmt.Errorf("generator: the Rust SDK of %s from %s: %w", name, d.Config.Name, err)
			}
			call.Crate = d.Options.Naming.RustSDKCrate(name)
			call.Path = path
			call.Client = rustsdkgen.SDKStructName(name)
		}
		d.Calls = append(d.Calls, call)
	}
	return nil
}

// loadCalled loads the schema of an API the service calls.
func (r run) loadCalled(name string) (*ir.Schema, error) {
	schema, err := r.LoadDependency(name)
	if err != nil {
		return nil, fmt.Errorf("generator: load %s, which %s calls: %w", name, r.Config.Name, err)
	}
	return schema, nil
}

// loadMemoryStore loads the schema of a memory store the service lists.
func (r run) loadMemoryStore(name string) (*ir.Schema, error) {
	schema, err := r.LoadDependency(name)
	if err != nil {
		return nil, fmt.Errorf("generator: load %s, a memory store %s lists: %w", name, r.Config.Name, err)
	}
	return schema, nil
}

func (d *apiDepsBuilder) stores() error {
	for _, ref := range d.Schema.Buckets {
		contentAddressed, maxBytes := d.contentBucket(ref.Name)
		d.Buckets = append(d.Buckets, apideps.Bucket{
			Service: ref.Name, Field: d.field(ref.Name),
			ContentAddressed: contentAddressed, MaxBytes: maxBytes,
		})
	}
	refs := d.Schema.MemoryStores
	if ref := d.Schema.RateLimitStore; ref != nil {
		d.RateLimitStore = ref.Name
		if d.language == LangGo {
			// Go also exposes the rate-limit store as a handle, once,
			// even if it is not in memoryStores (D75).
			refs = append(slices.Clone(refs), *ref)
		}
	}
	seen := map[string]bool{}
	for _, ref := range refs {
		if d.language == LangGo {
			if seen[ref.Name] {
				continue
			}
			seen[ref.Name] = true
		}
		store := apideps.MemoryStore{Service: ref.Name, Field: d.field(ref.Name)}
		if err := d.definitions(&store); err != nil {
			return err
		}
		d.MemoryStores = append(d.MemoryStores, store)
	}
	if d.language == LangGo {
		slices.SortFunc(d.MemoryStores, func(a, b apideps.MemoryStore) int { return strings.Compare(a.Service, b.Service) })
	}
	return nil
}

func (d *apiDepsBuilder) definitions(store *apideps.MemoryStore) error {
	name := store.Service
	enabled, known, err := d.memoryStoreDefinitions(name, d.language)
	if err != nil {
		return err
	}
	// Only Go assumes definitions when the build cannot see a config.
	if !enabled && (known || d.language != LangGo) {
		return nil
	}
	switch d.language {
	case LangGo:
		if d.Options.LoadDependency == nil {
			return nil
		}
		schema, err := d.loadMemoryStore(name)
		if err != nil {
			return err
		}
		if store.Modules, err = d.goTypesClosure(schema); err != nil {
			return err
		}
		store.Definitions = d.Options.Naming.GoTypesModule(name)
	case LangTypeScript:
		store.Definitions = d.Options.Naming.NpmTypesPackage(name)
	case LangRust:
		path, err := naming.RelPath(APIDir(d.Options.OutputRoot, d.Config.Name), TypesDir(d.Options.OutputRoot, LangRust, name))
		if err != nil {
			return fmt.Errorf("generator: the Rust definitions of %s from %s: %w", name, d.Config.Name, err)
		}
		store.Definitions, store.DefinitionsPath = d.Options.Naming.RustTypesCrate(name), path
	}
	return nil
}
