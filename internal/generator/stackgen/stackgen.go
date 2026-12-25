// Package stackgen is the Stack kind's generator (docs/stack-model.md,
// sections 4 and 5): it reads the stack a Stack schema declares, loads every
// service the stack reaches, resolves each environment and writes it to
// `<output-root>/stack/<stack>/<environment>/environment.json`. A stack that
// does not resolve fails the build with every problem resolution found,
// which is level 1 of section 10.
package stackgen

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/typegen"
	"github.com/parable-work/superschematic/internal/stack"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Name is the generator's name in the Stack kind's pipeline.
const Name = "stack"

// OutDir is where the environments of the stack the service declares are
// written: a stack takes its service's name.
func OutDir(outputRoot, service string) string {
	return filepath.Join(outputRoot, "stack", service)
}

// Generate resolves every environment of the stack c.Schema declares and
// writes each one's environment.json under OutDir, which it empties first so
// a removed environment leaves no file behind. Nothing is written unless
// every environment resolves. Two environments that could not be deployed
// beside each other are a warning (stack.Conflicts).
func Generate(c registry.GenerateContext) error {
	st := ir.StackOf(c.Schema)
	if st == nil {
		return fmt.Errorf("stack %s: no class declares @stack", c.Config.Name)
	}
	services, err := Services(c, st)
	if err != nil {
		return err
	}
	resolved, err := Resolve(c, st, services)
	if err != nil {
		return err
	}
	for _, conflict := range stack.Conflicts(c.Registry, resolved) {
		c.Warnf("%s", conflict)
	}
	dir := OutDir(c.Options.OutputRoot, st.Name)
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("stack %s: %w", st.Name, err)
	}
	for _, env := range resolved {
		if _, err := stack.Write(c.Options.OutputRoot, env); err != nil {
			return err
		}
	}
	if len(resolved) == 0 {
		c.Skip(Name)
		return nil
	}
	c.Done(Name, dir)
	return nil
}

// Resolve resolves every environment of st over services, in declaration
// order, in the checkout c.Options.SchemasRoot names. When any fails to
// resolve it returns none of them, and every failing environment's
// problems together.
func Resolve(c registry.GenerateContext, st *ir.Stack, services []stack.Service) ([]*ir.ResolvedEnvironment, error) {
	schemasRoot := ""
	if c.Options.SchemasRoot != "" {
		var err error
		if schemasRoot, err = stack.CanonicalSchemasRoot(c.Options.SchemasRoot); err != nil {
			return nil, fmt.Errorf("stack %s: %w", st.Name, err)
		}
	}
	var resolved []*ir.ResolvedEnvironment
	var failures []error
	for _, env := range st.Environments {
		out, err := stack.Resolve(c.Registry, stack.Input{Stack: st, Services: services, Environment: env.Name, SchemasRoot: schemasRoot})
		if err != nil {
			failures = append(failures, err)
			continue
		}
		resolved = append(resolved, out)
	}
	if len(failures) > 0 {
		return nil, errors.Join(failures...)
	}
	return resolved, nil
}

// Services loads the facts of every service st reaches, as resolution
// collects them: its entry points and the services its declared
// deployables serve and host, and from each API service its authDb, its
// DB dependencies, its calls, its buckets and its memory stores. Each is loaded with
// c.LoadDependency, its
// outputs come from c.Options.LoadDependencyConfig, and Service reads the
// facts from the two. A handle to a service of the wrong kind is loaded
// all the same, so resolution reports the mismatch.
func Services(c registry.GenerateContext, st *ir.Stack) ([]stack.Service, error) {
	if c.Options.LoadDependencyConfig == nil {
		return nil, fmt.Errorf("stack %s: the build reads no service configs (Options.LoadDependencyConfig)", st.Name)
	}
	seen := map[string]bool{}
	type queueItem struct {
		name        string
		importAlias string
	}
	var queue []queueItem
	reach := func(defaultImport string, refs ...ir.ServiceRef) {
		for _, ref := range refs {
			if ref.Name != "" && !seen[ref.Name] {
				seen[ref.Name] = true
				alias := ref.Import
				if alias == "" {
					alias = defaultImport
				}
				queue = append(queue, queueItem{name: ref.Name, importAlias: alias})
			}
		}
	}
	reach("", st.Deploy...)
	for _, decl := range st.Deployables {
		if decl != nil {
			reach("", decl.Serves...)
			reach("", decl.Hosts...)
		}
	}
	var services []stack.Service
	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]
		svc, err := loadService(c, item.name, item.importAlias)
		if err != nil {
			return nil, fmt.Errorf("stack %s: service %s: %w", st.Name, item.name, err)
		}
		services = append(services, svc)
		if svc.Kind == ir.SchemaKindSite {
			// A site reaches the APIs it calls (D55).
			reach(item.importAlias, svc.Calls...)
			continue
		}
		if svc.Kind != ir.SchemaKindAPI {
			continue
		}
		if svc.AuthDB != nil {
			reach(item.importAlias, *svc.AuthDB)
		}
		for _, dep := range svc.Dependencies {
			if dep.Kind == ir.SchemaKindDB {
				reach(item.importAlias, dep)
			}
		}
		reach(item.importAlias, svc.Calls...)
		reach(item.importAlias, svc.Buckets...)
		reach(item.importAlias, svc.MemoryStores...)
	}
	return services, nil
}

// loadService loads one service's IR, config and imported schemas and reads
// its facts.
func loadService(c registry.GenerateContext, name, importAlias string) (stack.Service, error) {
	lookupKey := name
	if importAlias != "" {
		lookupKey = importAlias + ":" + name
	}
	schema, err := c.LoadDependency(lookupKey)
	if err != nil {
		return stack.Service{}, err
	}
	cfg, err := c.Options.LoadDependencyConfig(lookupKey)
	if err != nil {
		return stack.Service{}, err
	}
	outputs, err := registry.ParseOutputs(cfg.Outputs, c.Registry)
	if err != nil {
		return stack.Service{}, fmt.Errorf("schema config: %w", err)
	}
	var imported map[string]*ir.Schema
	if schema.Kind == ir.SchemaKindAPI {
		for _, imp := range schema.Imports {
			dep := typegen.DependencyServiceName(imp.Package)
			if imported[dep] != nil {
				continue
			}
			depKey := dep
			if importAlias != "" {
				depKey = importAlias + ":" + dep
			}
			depSchema, err := c.LoadDependency(depKey)
			if err != nil {
				return stack.Service{}, fmt.Errorf("load %s, whose types it imports: %w", dep, err)
			}
			if imported == nil {
				imported = map[string]*ir.Schema{}
			}
			imported[dep] = depSchema
		}
	}
	svc, err := Service(schema, outputs, imported)
	if err != nil {
		return stack.Service{}, err
	}
	// When an API service keeps its @envVars class in a General dependency
	// (e.g. web-api -> web-apis-env) or a sibling <service>-env General schema,
	// resolve that config so SchemaKind.Stack validates and binds its env vars.
	if schema.Kind == ir.SchemaKindAPI && svc.Config == nil {
		if cfg, err := loadFallbackAPIConfig(c, schema, importAlias); err != nil {
			return stack.Service{}, err
		} else if cfg != nil {
			svc.Config = cfg
		}
	}
	svc.Import = importAlias
	if c.Options.DependencyFieldNames != nil {
		svc.FieldNames = c.Options.DependencyFieldNames(lookupKey)
	}
	if c.Options.DependencyArtifacts != nil {
		svc.Artifacts = c.Options.DependencyArtifacts(lookupKey)
	}
	if schema.Kind == ir.SchemaKindAPI {
		if svc.Identity, err = declaresUserModel(c, schema, cfg.Public); err != nil {
			return stack.Service{}, err
		}
		if svc.Features, err = RuntimeFeaturesOf(c.Registry, schema, c.LoadDependency); err != nil {
			return stack.Service{}, err
		}
	}
	if schema.Kind == ir.SchemaKindSite {
		if svc.Site, err = SiteOf(schema, c.Options.Naming); err != nil {
			return stack.Service{}, err
		}
	}
	return svc, nil
}

// declaresUserModel reports whether the server of the API schema
// authenticates with the identity runtime (D50): whether the database its
// Go server's auth reads, its authDb or, for a public API, its one DB-kind
// dependency, has a User table, as the api generator reads it.
func declaresUserModel(c registry.GenerateContext, schema *ir.Schema, public bool) (bool, error) {
	name := schema.AuthDB
	if name == "" && public {
		for _, dep := range schema.Dependencies {
			if dep.Kind != ir.SchemaKindDB {
				continue
			}
			if name != "" {
				return false, nil
			}
			name = dep.Name
		}
	}
	if name == "" {
		return false, nil
	}
	db, err := c.LoadDependency(name)
	if err != nil {
		return false, fmt.Errorf("load %s, the auth database of %s: %w", name, schema.Name, err)
	}
	return db.UserTable() != nil, nil
}

// loadFallbackAPIConfig loads an API service's @envVars config from a declared
// General dependency or sibling "<service>-env" General schema when the API
// schema declares no @envVars class of its own.
func loadFallbackAPIConfig(c registry.GenerateContext, schema *ir.Schema, importAlias string) (*stack.Config, error) {
	loadCandidate := func(depName string) (*stack.Config, error) {
		key := depName
		if importAlias != "" {
			key = importAlias + ":" + depName
		}
		depSchema, err := c.LoadDependency(key)
		if err != nil || depSchema == nil || depSchema.Kind != ir.SchemaKindGeneral {
			return nil, nil
		}
		var depImported map[string]*ir.Schema
		for _, imp := range depSchema.Imports {
			sub := typegen.DependencyServiceName(imp.Package)
			if depImported[sub] != nil {
				continue
			}
			subKey := sub
			if importAlias != "" {
				subKey = importAlias + ":" + sub
			}
			subSchema, subErr := c.LoadDependency(subKey)
			if subErr != nil || subSchema == nil {
				continue
			}
			if depImported == nil {
				depImported = map[string]*ir.Schema{}
			}
			depImported[sub] = subSchema
		}
		return configOf(depSchema, depImported)
	}

	for _, dep := range schema.Dependencies {
		if dep.Kind != ir.SchemaKindGeneral {
			continue
		}
		cfg, err := loadCandidate(dep.Name)
		if err != nil {
			return nil, err
		}
		if cfg != nil {
			return cfg, nil
		}
	}
	return loadCandidate(schema.Name + "-env")
}

// SiteOf reads what a Site service builds and where its code is (D55): its
// config with every default filled in, its dev server's among them (D82),
// and its package at the naming file's [implementation_paths] site
// template, relative to the repository root, where the provisioners and
// the deploy find it.
func SiteOf(schema *ir.Schema, n naming.Naming) (*ir.ResolvedSite, error) {
	cfg := ir.SiteConfig{}
	if schema.Site != nil {
		cfg = *schema.Site
	}
	if err := cfg.Check(); err != nil {
		return nil, fmt.Errorf("site %s: %w", schema.Name, err)
	}
	cfg = cfg.WithDefaults()
	return &ir.ResolvedSite{
		Dir:      n.SiteImplementationPath(schema.Name),
		Build:    cfg.Build,
		Output:   cfg.Output,
		Fallback: cfg.Fallback,
		Dev:      cfg.Dev,
	}, nil
}

// RuntimeFeaturesOf returns the runtime features the API schema uses
// (D159), each with the interface it needs, as the features reg holds
// decide from the schema and the DB schemas it connects to, its authDb and
// its DB dependencies, which load reads. With no feature registered it
// loads nothing and returns nil.
func RuntimeFeaturesOf(reg *registry.Registry, schema *ir.Schema, load func(string) (*ir.Schema, error)) ([]ir.RuntimeFeatureUse, error) {
	if reg == nil || schema == nil || len(reg.RuntimeFeatures()) == 0 {
		return nil, nil
	}
	databases := map[string]*ir.Schema{}
	var names []string
	if schema.AuthDB != "" {
		names = append(names, schema.AuthDB)
	}
	for _, dep := range schema.Dependencies {
		if dep.Kind == ir.SchemaKindDB {
			names = append(names, dep.Name)
		}
	}
	for _, name := range names {
		if databases[name] != nil || name == schema.Name {
			continue
		}
		db, err := load(name)
		if err != nil {
			return nil, fmt.Errorf("load %s, a database of %s, for its runtime features: %w", name, schema.Name, err)
		}
		databases[name] = db
	}
	return reg.RuntimeFeaturesUsed(registry.RuntimeFeatureInput{API: schema, Databases: databases}), nil
}
