package generator

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/stack"
	ir "github.com/parable-work/superschematic/ir"
)

// serverPlanner belongs to one generateServers invocation. No prepared
// API or filesystem observation survives the next build in stack dev.
type serverPlanner struct {
	run
	stackName string
	services  []stack.Service
	facts     stackFacts
	cors      map[string]bool
	search    *servergen.EnvironmentSearchInput

	served    map[string]*servedService
	workspace servergen.TypeScriptWorkspace

	targets     map[string]*serverTarget
	entrypoints map[string]bool
	scaffolding scaffoldIndex
	appDirs     map[string]string
	apps        []*appScaffold

	// Mirrors and workerd bundles need the typed plans as well.
	tsPlans     []*servergen.TypeScriptServer
	tsProviders []string
	rustPlans   []*servergen.RustServer
}

type scaffoldIndex map[string]map[string]bool

// A target adapts its typed plans to the two deferred write passes.
// Keep declaration order within each language and write all scaffolds
// before replacing any entrypoints.
type serverTarget struct {
	appDir         func(repo, service, app string) string
	template, unit string
	checkQueue     func(string, *ir.ResolvedDeployable, []stack.Service) error
	plan           func(*serverTarget, entrypointInput) error

	scaffolds []func() error
	entries   []func() error
}

type entrypointInput struct {
	*ir.ResolvedDeployable
	appDir   string
	cloudSQL []string
	cors     map[string]bool
	search   *servergen.EnvironmentSearchInput
}

func newServerPlanner(r run, name string, services []stack.Service, facts stackFacts, cors map[string]bool, search *servergen.EnvironmentSearchInput) *serverPlanner {
	p := &serverPlanner{run: r, stackName: name, services: services, facts: facts, cors: cors, search: search,
		served: make(map[string]*servedService), entrypoints: make(map[string]bool), scaffolding: make(scaffoldIndex), appDirs: make(map[string]string)}
	n := r.Options.Naming
	p.targets = map[string]*serverTarget{
		APILanguageGo:         {appDir: n.GoAppDir, template: "go_app", unit: "package", plan: p.goEntrypoint, checkQueue: r.checkGoQueue},
		APILanguageTypeScript: {appDir: n.TypeScriptAppDir, template: "typescript_app", unit: "package", plan: p.typeScriptEntrypoint, checkQueue: r.checkTypeScriptQueue},
		// Rust's queue check precedes the implementation check in checkWorkers.
		APILanguageRust: {appDir: n.RustAppDir, template: "rust_app", unit: "crate", plan: p.rustEntrypoint},
	}
	for language := range p.targets {
		p.scaffolding[language] = make(map[string]bool)
	}
	return p
}

type checkGroup func(string, []*ir.ResolvedDeployable, []stack.Service, scaffoldIndex) error

func (p *serverPlanner) planGroup(group []*ir.ResolvedDeployable, check checkGroup) error {
	if check != nil {
		if err := check(p.stackName, group, p.services, p.scaffolding); err != nil {
			return err
		}
	}
	for _, d := range group {
		t := p.targets[d.Language]
		if t == nil {
			p.Logf("  - %s %s: a %s %s, which gets no generated entrypoint yet\n", d.Kind, d.Name, d.Language, d.Kind)
			continue
		}
		in := entrypointInput{ResolvedDeployable: d, cloudSQL: p.facts.cloudSQL[d.Name]}
		switch d.Kind {
		case ir.DeployableServer:
			in.cors, in.search = p.cors, p.search
		case ir.DeployableWorker:
			if t.checkQueue != nil {
				if err := t.checkQueue(p.stackName, d, p.services); err != nil {
					return err
				}
			}
			in.search = p.search
		case ir.DeployableApp:
			in.appDir = t.appDir(p.Options.RepositoryRoot, d.App.API, d.App.Name)
			if other, clash := p.appDirs[in.appDir]; clash {
				return fmt.Errorf("stack %s: app %s and app %s of %s would share the %s at %s; put %s in the naming file's [implementation_paths] %s (D78)", p.stackName, other, d.App.Name, d.App.API, t.unit, in.appDir, naming.ServicePathPlaceholder, t.template)
			}
			p.appDirs[in.appDir] = fmt.Sprintf("%s of %s", d.App.Name, d.App.API)
		}
		if err := t.plan(t, in); err != nil {
			return err
		}
	}
	return nil
}

func (p *serverPlanner) scaffold(in entrypointInput, api string, write func() error) {
	// Jobs, workers, derivers and apps rely on their API's server scaffold.
	if in.Kind != ir.DeployableServer || p.scaffolding[in.Language][api] {
		return
	}
	p.scaffolding[in.Language][api] = true
	t := p.targets[in.Language]
	t.scaffolds = append(t.scaffolds, write)
}

func (p *serverPlanner) entry(t *serverTarget, in entrypointInput, app *appScaffold, noDocker string, write func(string) error) {
	if app != nil {
		p.apps = append(p.apps, app)
	}
	p.entrypoints[in.Name] = true
	t.entries = append(t.entries, func() error {
		dir := servergen.ServerDir(p.Options.OutputRoot, p.stackName, in.Name)
		if err := write(dir); err != nil {
			return err
		}
		if noDocker != "" {
			p.Logf("  - %s %s: no Dockerfile, since %s\n", in.Kind, in.Name, noDocker)
		}
		return nil
	})
}

func (p *serverPlanner) goEntrypoint(t *serverTarget, in entrypointInput) error {
	var server *servergen.Server
	var app *appScaffold
	var scaffolds []scaffold
	var err error
	if in.App != nil {
		server, app, err = p.planGoApp(p.stackName, in.ResolvedDeployable, in.appDir, in.cloudSQL)
	} else {
		server, scaffolds, _, _, err = p.planGo(p.stackName, in.ResolvedDeployable, in.cloudSQL, in.cors, nil, in.search)
	}
	if err != nil {
		return err
	}
	for _, sc := range scaffolds {
		p.scaffold(in, sc.output.SchemaName, func() error { return sc.write(p.run) })
	}
	p.entry(t, in, app, server.NoDocker, func(dir string) error { return servergen.Write(server, dir) })
	return nil
}

func (p *serverPlanner) typeScriptEntrypoint(t *serverTarget, in entrypointInput) error {
	var server *servergen.TypeScriptServer
	var app *appScaffold
	var scaffolds []*tsrestgen.APIOutput
	var providers []string
	var err error
	if in.App != nil {
		server, app, providers, err = p.planTypeScriptApp(p.stackName, in.ResolvedDeployable, in.appDir, in.cloudSQL)
	} else {
		if in.Job != nil {
			withJobRun(in.ResolvedDeployable, p.services)
		}
		bundle := p.facts.bundles[in.Name] || (p.Options.ForceWorkersBundles && in.Kind != ir.DeployableDeriver)
		server, scaffolds, _, providers, err = p.planTypeScript(p.stackName, in.ResolvedDeployable, in.cloudSQL, in.cors, bundle, p.facts.bundleProviders[in.Name], nil, in.search)
	}
	if err != nil {
		return err
	}
	for _, sc := range scaffolds {
		p.scaffold(in, sc.SchemaName, func() error { return p.scaffoldTypeScriptImplementation(sc, p.Options.RepositoryRoot) })
	}
	p.tsPlans = append(p.tsPlans, server)
	p.tsProviders = append(p.tsProviders, providers...)
	p.entry(t, in, app, server.NoDocker, func(dir string) error { return servergen.WriteTypeScript(server, dir) })
	return nil
}

func (p *serverPlanner) rustEntrypoint(t *serverTarget, in entrypointInput) error {
	var server *servergen.RustServer
	var app *appScaffold
	var scaffolds []*rustrestgen.APIOutput
	var err error
	if in.App != nil {
		server, app, err = p.planRustApp(p.stackName, in.ResolvedDeployable, in.appDir)
	} else {
		server, scaffolds, _, err = p.planRust(p.stackName, in.ResolvedDeployable, in.cors, nil, in.search)
	}
	if err != nil {
		return err
	}
	for _, sc := range scaffolds {
		p.scaffold(in, sc.SchemaName, func() error { return p.scaffoldRustImplementation(sc, p.Options.RepositoryRoot) })
	}
	p.rustPlans = append(p.rustPlans, server)
	p.entry(t, in, app, server.NoDocker, func(dir string) error { return servergen.WriteRust(server, dir) })
	return nil
}
