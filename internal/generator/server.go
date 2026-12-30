package generator

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/codeaudit"
	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/goutil"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/stackgen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	"github.com/parable-work/superschematic/internal/loader/tsreader"
	"github.com/parable-work/superschematic/internal/stack"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// serverGenerator is the name of the Stack kind's generator of server
// entrypoints.
const serverGenerator = "server"

// generateServers writes the entrypoint of each Go, TypeScript and Rust
// server of the stack the schema declares under servergen.StackDir
// (docs/stack-model.md, sections 8.1, 8.2 and 8.6), and of each Go,
// TypeScript and Rust job and worker beside them (sections 8.7 and 8.8,
// D52, D53, D65), and scaffolds each served API's implementation that is
// missing, a Go server's in Go, a TypeScript server's in TypeScript and a
// Rust server's in Rust (sections 8.5 and 8.6). The crates of the Rust
// servers, jobs and workers are the members of the output root's Cargo
// workspace, whose root and lockfile it writes (D57, D65). No environment
// changes the servers, the jobs or the workers, but the entrypoint of a Go
// or TypeScript one that some environment connects to a database on Cloud
// SQL links the Cloud SQL connector, or depends on the Node one; a Rust
// one reaches Cloud SQL through its runtime alone. A TypeScript server
// that some environment places on a platform whose artifact is a bundle,
// Cloudflare Workers, gets fetch.ts and bundle.ts beside main.ts (D64).
// It plans every
// entrypoint before it writes anything, so one it refuses leaves the last
// build's entrypoints and every implementation as they were. A build
// without a repository root writes none: the implementations live under it.
func (r run) generateServers() error {
	if r.Options.RepositoryRoot == "" || (r.Outputs != nil && r.Outputs.Server != nil && !r.Outputs.Server.Enabled) {
		r.Skip(serverGenerator)
		return nil
	}
	st := ir.StackOf(r.Schema)
	if st == nil {
		return fmt.Errorf("stack %s: no class declares @stack", r.Config.Name)
	}
	services, err := stackgen.Services(r.GenerateContext, st)
	if err != nil {
		return err
	}
	// An app needs the extensions it names, which this binary may not link
	// (D78): its build is refused before anything is planned, while
	// resolution, plans and stack init read it as any deployable.
	apps, err := stack.Apps(stack.Input{Stack: st, Services: services})
	if err != nil {
		return err
	}
	var linked []string
	if r.Registry != nil {
		linked = r.Registry.Extensions()
	}
	if err := stack.CheckAppExtensions(apps, linked); err != nil {
		return err
	}
	servers, err := stack.Servers(stack.Input{Stack: st, Services: services})
	if err != nil {
		return err
	}
	// What the stack adds to each deployable's image (D144), which each
	// entrypoint's Dockerfile installs and is extended with.
	images, err := stack.Images(stack.Input{Stack: st, Services: services})
	if err != nil {
		return err
	}
	withImages := func(deployables []*ir.ResolvedDeployable) {
		for _, d := range deployables {
			d.Image = images[d.Name]
		}
	}
	withImages(apps)
	withImages(servers)
	facts, err := environmentFacts(r.GenerateContext, st, services)
	if err != nil {
		return err
	}
	cloudSQL := facts.cloudSQL
	envSearch := stackEnvironmentSearch(st, services, facts.environments)
	// The APIs a site of the stack calls, whose servers answer CORS for
	// the sites' origins (D55).
	cors := map[string]bool{}
	for _, svc := range services {
		if svc.Kind == ir.SchemaKindSite {
			for _, call := range svc.Calls {
				cors[call.Name] = true
			}
		}
	}

	importedService := map[string]bool{}
	for _, svc := range services {
		if svc.Import != "" {
			importedService[svc.Name] = true
		}
	}
	isImportedDeployable := func(d *ir.ResolvedDeployable) bool {
		if d == nil {
			return false
		}
		for _, ref := range d.Services {
			if ref.Import != "" || importedService[ref.Name] {
				return true
			}
		}
		if d.Job != nil && importedService[d.Job.API] {
			return true
		}
		if d.Worker != nil && importedService[d.Worker.API] {
			return true
		}
		if d.Deriver != nil && importedService[d.Deriver.API] {
			return true
		}
		if d.App != nil && importedService[d.App.API] {
			return true
		}
		return false
	}
	filterLocalDeployables := func(list []*ir.ResolvedDeployable) []*ir.ResolvedDeployable {
		out := make([]*ir.ResolvedDeployable, 0, len(list))
		for _, d := range list {
			if isImportedDeployable(d) {
				r.Logf("  - %s %s: imported service (prebuilt image; skipping local entrypoint and scaffold)\n", d.Kind, d.Name)
				continue
			}
			out = append(out, d)
		}
		return out
	}

	type planned struct {
		server   *servergen.Server
		scaffold []scaffold
	}
	var plans []planned
	var tsPlans []*servergen.TypeScriptServer
	var tsWorkspaceProviders []string
	var rustPlans []*servergen.RustServer
	scaffolding := map[string]bool{}
	tsScaffolding := map[string]bool{}
	rustScaffolding := map[string]bool{}
	var tsScaffolds []*tsrestgen.APIOutput
	var rustScaffolds []*rustrestgen.APIOutput
	for _, s := range filterLocalDeployables(servers) {
		switch s.Language {
		case APILanguageGo:
			server, scaffolds, err := r.planEntrypoint(st.Name, s, cloudSQL[s.Name], cors, envSearch)
			if err != nil {
				return err
			}
			plans = append(plans, planned{server, scaffolds})
			for _, sc := range scaffolds {
				scaffolding[sc.output.SchemaName] = true
			}
		case APILanguageTypeScript:
			server, scaffolds, providers, err := r.planTypeScriptServer(st.Name, s, cloudSQL[s.Name], cors, facts.bundles[s.Name] || r.Options.ForceWorkersBundles, facts.bundleProviders[s.Name], envSearch)
			if err != nil {
				return err
			}
			tsPlans = append(tsPlans, server)
			tsWorkspaceProviders = append(tsWorkspaceProviders, providers...)
			tsScaffolds = append(tsScaffolds, scaffolds...)
			for _, sc := range scaffolds {
				tsScaffolding[sc.SchemaName] = true
			}
		case APILanguageRust:
			server, scaffolds, err := r.planRustServer(st.Name, s, cors, envSearch)
			if err != nil {
				return err
			}
			rustPlans = append(rustPlans, server)
			rustScaffolds = append(rustScaffolds, scaffolds...)
			for _, sc := range scaffolds {
				rustScaffolding[sc.SchemaName] = true
			}
		default:
			r.Logf("  - server %s: a %s server, which gets no generated entrypoint yet\n", s.Name, s.Language)
		}
	}
	jobs, err := stack.Jobs(stack.Input{Stack: st, Services: services})
	if err != nil {
		return err
	}
	withImages(jobs)
	jobs = filterLocalDeployables(jobs)
	if err := r.checkJobs(st.Name, jobs, services, scaffolding, tsScaffolding, rustScaffolding); err != nil {
		return err
	}
	// The servers' plans scaffold the API of each job and worker, which a
	// server serves.
	for _, j := range jobs {
		switch j.Language {
		case APILanguageGo:
			job, _, err := r.planEntrypoint(st.Name, j, cloudSQL[j.Name], nil, nil)
			if err != nil {
				return err
			}
			plans = append(plans, planned{server: job})
		case APILanguageTypeScript:
			withJobRun(j, services)
			job, _, providers, err := r.planTypeScriptServer(st.Name, j, cloudSQL[j.Name], nil, facts.bundles[j.Name] || r.Options.ForceWorkersBundles, facts.bundleProviders[j.Name], nil)
			if err != nil {
				return err
			}
			tsPlans = append(tsPlans, job)
			tsWorkspaceProviders = append(tsWorkspaceProviders, providers...)
		case APILanguageRust:
			job, _, err := r.planRustServer(st.Name, j, nil, nil)
			if err != nil {
				return err
			}
			rustPlans = append(rustPlans, job)
		default:
			r.Logf("  - job %s: a %s job, which gets no generated entrypoint yet\n", j.Name, j.Language)
		}
	}
	workers, err := stack.Workers(stack.Input{Stack: st, Services: services})
	if err != nil {
		return err
	}
	withImages(workers)
	workers = filterLocalDeployables(workers)
	if err := r.checkWorkers(st.Name, workers, services, scaffolding, tsScaffolding, rustScaffolding); err != nil {
		return err
	}
	for _, w := range workers {
		switch w.Language {
		case APILanguageGo:
			if err := r.checkGoQueue(st.Name, w, services); err != nil {
				return err
			}
			worker, _, err := r.planEntrypoint(st.Name, w, cloudSQL[w.Name], nil, envSearch)
			if err != nil {
				return err
			}
			plans = append(plans, planned{server: worker})
		case APILanguageTypeScript:
			if err := r.checkTypeScriptQueue(st.Name, w, services); err != nil {
				return err
			}
			worker, _, providers, err := r.planTypeScriptServer(st.Name, w, cloudSQL[w.Name], nil, facts.bundles[w.Name] || r.Options.ForceWorkersBundles, facts.bundleProviders[w.Name], envSearch)
			if err != nil {
				return err
			}
			tsPlans = append(tsPlans, worker)
			tsWorkspaceProviders = append(tsWorkspaceProviders, providers...)
		case APILanguageRust:
			worker, _, err := r.planRustServer(st.Name, w, nil, envSearch)
			if err != nil {
				return err
			}
			rustPlans = append(rustPlans, worker)
		default:
			r.Logf("  - worker %s: a %s worker, which gets no generated entrypoint yet\n", w.Name, w.Language)
		}
	}

	derivers, err := stack.Derivers(stack.Input{Stack: st, Services: services})
	if err != nil {
		return err
	}
	withImages(derivers)
	derivers = filterLocalDeployables(derivers)
	if err := r.checkDerivers(st.Name, derivers, services, scaffolding, tsScaffolding, rustScaffolding); err != nil {
		return err
	}
	for _, d := range derivers {
		switch d.Language {
		case APILanguageGo:
			// A Go API's deriver fills tables (D146).
			deriver, _, err := r.planEntrypoint(st.Name, d, cloudSQL[d.Name], nil, nil)
			if err != nil {
				return err
			}
			plans = append(plans, planned{server: deriver})
		case APILanguageTypeScript:
			deriver, _, providers, err := r.planTypeScriptServer(st.Name, d, cloudSQL[d.Name], nil, facts.bundles[d.Name], facts.bundleProviders[d.Name], nil)
			if err != nil {
				return err
			}
			tsPlans = append(tsPlans, deriver)
			tsWorkspaceProviders = append(tsWorkspaceProviders, providers...)
		case APILanguageRust:
			deriver, _, err := r.planRustServer(st.Name, d, nil, nil)
			if err != nil {
				return err
			}
			rustPlans = append(rustPlans, deriver)
		default:
			r.Logf("  - deriver %s: a %s deriver, which gets no generated entrypoint yet\n", d.Name, d.Language)
		}
	}

	var appScaffolds []appScaffold
	appDirs := map[string]string{}
	for _, a := range filterLocalDeployables(apps) {
		var dir, template, kind string
		switch a.Language {
		case APILanguageGo:
			dir, template, kind = r.Options.Naming.GoAppDir(r.Options.RepositoryRoot, a.App.API, a.App.Name), "go_app", "package"
		case APILanguageTypeScript:
			dir, template, kind = r.Options.Naming.TypeScriptAppDir(r.Options.RepositoryRoot, a.App.API, a.App.Name), "typescript_app", "package"
		case APILanguageRust:
			dir, template, kind = r.Options.Naming.RustAppDir(r.Options.RepositoryRoot, a.App.API, a.App.Name), "rust_app", "crate"
		default:
			r.Logf("  - app %s: a %s app, which gets no generated entrypoint yet\n", a.Name, a.Language)
			continue
		}
		if other, clash := appDirs[dir]; clash {
			return fmt.Errorf("stack %s: app %s and app %s of %s would share the %s at %s; put %s in the naming file's [implementation_paths] %s (D78)", st.Name, other, a.App.Name, a.App.API, kind, dir, naming.ServicePathPlaceholder, template)
		}
		appDirs[dir] = fmt.Sprintf("%s of %s", a.App.Name, a.App.API)
		switch a.Language {
		case APILanguageGo:
			app, sc, err := r.planGoApp(st.Name, a, dir, cloudSQL[a.Name])
			if err != nil {
				return err
			}
			plans = append(plans, planned{server: app})
			if sc != nil {
				appScaffolds = append(appScaffolds, *sc)
			}
		case APILanguageTypeScript:
			app, sc, providers, err := r.planTypeScriptApp(st.Name, a, dir, cloudSQL[a.Name])
			if err != nil {
				return err
			}
			tsPlans = append(tsPlans, app)
			tsWorkspaceProviders = append(tsWorkspaceProviders, providers...)
			if sc != nil {
				appScaffolds = append(appScaffolds, *sc)
			}
		case APILanguageRust:
			app, sc, err := r.planRustApp(st.Name, a, dir)
			if err != nil {
				return err
			}
			rustPlans = append(rustPlans, app)
			if sc != nil {
				appScaffolds = append(appScaffolds, *sc)
			}
		}
	}

	// The crate of each environment that builds as one binary (D116), over
	// the APIs its servers serve, whose implementations the servers' plans
	// scaffold.
	embedded, err := r.planEmbedded(st.Name, facts.environments)
	if err != nil {
		return err
	}
	workerdBundles, err := r.planWorkerd(st.Name, facts.environments, tsPlans)
	if err != nil {
		return err
	}

	for _, p := range plans {
		for _, sc := range p.scaffold {
			if err := sc.write(r); err != nil {
				return err
			}
		}
	}
	for _, output := range tsScaffolds {
		if err := r.scaffoldTypeScriptImplementation(output, r.Options.RepositoryRoot); err != nil {
			return err
		}
	}
	for _, output := range rustScaffolds {
		if err := r.scaffoldRustImplementation(output, r.Options.RepositoryRoot); err != nil {
			return err
		}
	}
	for _, sc := range appScaffolds {
		if err := sc.write(r); err != nil {
			return err
		}
	}
	if len(tsPlans) > 0 {
		// The servers and the implementations join the output root's Bun
		// workspace.
		if err := r.writeTypeScriptWorkspace(tsWorkspaceProviders...); err != nil {
			return fmt.Errorf("stack %s: %w", st.Name, err)
		}
		r.noteIgnoredLockfile()
	}
	dir := servergen.StackDir(r.Options.OutputRoot, st.Name)
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("stack %s: %w", st.Name, err)
	}
	if len(plans) == 0 && len(tsPlans) == 0 && len(rustPlans) == 0 {
		// The stack's Rust servers are gone, if it had any: the workspace's
		// root names the other stacks' alone, or is removed, and so do the
		// implementations' mirrors, and no environment has a binary to hold
		// them.
		if err := r.writeEmbedded(st.Name, nil); err != nil {
			return err
		}
		if err := r.writeWorkerd(st.Name, nil); err != nil {
			return err
		}
		if _, err := servergen.WriteRustWorkspace(r.Options.OutputRoot); err != nil {
			return err
		}
		if err := servergen.PruneRustMirrors(r.Options.OutputRoot); err != nil {
			return err
		}
		if err := r.pruneTypeScriptMirrors(); err != nil {
			return err
		}
		r.Skip(serverGenerator)
		return nil
	}
	for _, p := range plans {
		if err := servergen.Write(p.server, servergen.ServerDir(r.Options.OutputRoot, st.Name, p.server.Name)); err != nil {
			return err
		}
		if p.server.Docker == nil {
			r.Logf("  - %s %s: no Dockerfile, since %s\n", p.server.Kind, p.server.Name, p.server.NoDocker)
		}
	}
	for _, server := range tsPlans {
		if err := servergen.WriteTypeScript(server, servergen.ServerDir(r.Options.OutputRoot, st.Name, server.Name)); err != nil {
			return err
		}
		if server.Docker == nil {
			r.Logf("  - %s %s: no Dockerfile, since %s\n", server.Kind, server.Name, server.NoDocker)
		}
	}
	for _, server := range rustPlans {
		if err := servergen.WriteRust(server, servergen.ServerDir(r.Options.OutputRoot, st.Name, server.Name)); err != nil {
			return err
		}
		if server.Docker == nil {
			r.Logf("  - %s %s: no Dockerfile, since %s\n", server.Kind, server.Name, server.NoDocker)
		}
	}
	if err := r.writeTypeScriptMirrors(tsPlans); err != nil {
		return fmt.Errorf("stack %s: %w", st.Name, err)
	}
	if err := r.writeRustMirrors(rustPlans); err != nil {
		return fmt.Errorf("stack %s: %w", st.Name, err)
	}
	if err := r.writeEmbedded(st.Name, embedded); err != nil {
		return fmt.Errorf("stack %s: %w", st.Name, err)
	}
	if err := r.writeWorkerd(st.Name, workerdBundles); err != nil {
		return fmt.Errorf("stack %s: %w", st.Name, err)
	}
	if err := r.writeRustWorkspace(len(rustPlans) > 0); err != nil {
		return fmt.Errorf("stack %s: %w", st.Name, err)
	}
	r.Done(serverGenerator, dir)
	return nil
}

// imageInput is what the stack adds to d's image (D144), for its
// entrypoint's plan: the packages, and the Dockerfile that extends the
// image, which the stack names relative to the repository root. Nil when
// the stack adds nothing.
func (r run) imageInput(d *ir.ResolvedDeployable) *servergen.ImageInput {
	if d.Image == nil {
		return nil
	}
	in := &servergen.ImageInput{Packages: d.Image.Packages, Extend: d.Image.Extend}
	if in.Extend != "" {
		in.ExtendFile = filepath.Join(r.Options.RepositoryRoot, filepath.FromSlash(in.Extend))
	}
	return in
}

// writeRustMirrors brings the mirror of each implementation the stack's
// Rust servers, jobs and workers build against up to date under the output
// root (D65; servergen's mirror.go), once for an implementation two of
// them build against, after the scaffolds are written, then removes the
// mirrors no crate under the output root's server/ depends on any longer,
// whichever stack's. cargo update reads the mirrors next.
func (r run) writeRustMirrors(servers []*servergen.RustServer) error {
	written := map[string]bool{}
	for _, server := range servers {
		for _, m := range server.Mirrors {
			if written[m.Dir] {
				continue
			}
			written[m.Dir] = true
			if err := servergen.WriteRustMirror(m); err != nil {
				return err
			}
		}
	}
	return servergen.PruneRustMirrors(r.Options.OutputRoot)
}

// writeTypeScriptMirrors brings the mirror of each implementation the
// stack's TypeScript servers, jobs and workers build against up to date
// under the output root, when it is not the default one (D65, amended;
// servergen's tsmirror.go), once for an implementation two of them build
// against, after the scaffolds are written, then removes the mirrors no
// package under the output root's server/ depends on any longer,
// whichever stack's. The output root's install reads them next.
func (r run) writeTypeScriptMirrors(servers []*servergen.TypeScriptServer) error {
	written := map[string]bool{}
	for _, server := range servers {
		for _, m := range server.Mirrors {
			if written[m.Dir] {
				continue
			}
			written[m.Dir] = true
			if err := servergen.WriteTypeScriptMirror(m); err != nil {
				return err
			}
		}
	}
	return r.pruneTypeScriptMirrors()
}

// pruneTypeScriptMirrors removes the TypeScript mirrors under the output
// root no server, job or worker package depends on, but the mirrors of the
// project's sites, which their own builds write (generateSite), or, in the
// default output root, which holds none, every one.
func (r run) pruneTypeScriptMirrors() error {
	sites, err := r.sitePackages()
	if err != nil {
		return err
	}
	return servergen.PruneTypeScriptMirrors(r.Options.OutputRoot, tsgen.Mirrored(r.Options.OutputRoot, r.Options.SchemasRoot), sites)
}

// sitePackages returns the names of the project's site packages: each
// package.json at the naming file's [implementation_paths] site template
// under the repository root (D55).
func (r run) sitePackages() ([]string, error) {
	if r.Options.RepositoryRoot == "" {
		return nil, nil
	}
	manifests, err := filepath.Glob(filepath.Join(r.Options.RepositoryRoot, filepath.FromSlash(r.Options.Naming.SiteImplementationGlob()), servergen.TypeScriptPackageFile))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, file := range manifests {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		var pkg struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(data, &pkg) == nil && pkg.Name != "" {
			names = append(names, pkg.Name)
		}
	}
	return names, nil
}

// writeRustWorkspace writes the output root's Cargo workspace for the
// crates of the Rust servers, jobs and workers on disk, every stack's (D57,
// D65), and, when this stack has one, brings its lockfile up to date with cargo (servergen.
// UpdateRustLockfile), which the project commits, and says in one line how
// to commit it when git ignores it. Without cargo on PATH, or when cargo
// cannot resolve the workspace, as after a build of the stack alone,
// before the crates its servers depend on are on disk, it says so in one
// line and leaves the lockfile as it is: the image and the generated CI
// build with --locked from it, and refuse a stale one.
func (r run) writeRustWorkspace(rust bool) error {
	members, err := servergen.WriteRustWorkspace(r.Options.OutputRoot)
	if err != nil || !members || !rust {
		return err
	}
	r.noteIgnoredRustLockfile()
	lockfile := filepath.Join(r.Options.OutputRoot, servergen.RustLockfileName)
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		r.Logf("  - %s: no cargo on PATH to bring it up to date; run cargo update --workspace in %s once every service is built, and commit it\n", lockfile, r.Options.OutputRoot)
		return nil
	}
	if err := servergen.UpdateRustLockfile(cargo, r.Options.OutputRoot); err != nil {
		r.Logf("  - %s: not brought up to date: %v; build every service (superschematic build-all), which runs cargo update --workspace in %s, and commit it\n", lockfile, oneLine(err.Error()), r.Options.OutputRoot)
	}
	return nil
}

// noteIgnoredRustLockfile says, in one line, how to commit the Cargo
// workspace's lockfile when git ignores it, as noteIgnoredLockfile says
// for the Bun workspace's (D51, amended; D57).
func (r run) noteIgnoredRustLockfile() {
	rule, ignored := tsgen.IgnoredFile(r.Options.OutputRoot, servergen.RustLockfileName)
	if !ignored {
		return
	}
	by := "git"
	if rule != "" {
		by = rule
	}
	r.Logf("  - %s is ignored by %s; commit it, so images and CI build the Rust crates it pins: ignore the output root's contents, not the directory (dist/* and !dist/%s in place of dist/; docs/stack-model.md, section 8.6)\n",
		filepath.Join(r.Options.OutputRoot, servergen.RustLockfileName), by, servergen.RustLockfileName)
}

// oneLine is cargo's message s on one line: its lines, trimmed, joined by
// colons, without the blank ones and cargo's "Caused by:" headings.
func oneLine(s string) string {
	var parts []string
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" && line != "Caused by:" {
			parts = append(parts, line)
		}
	}
	return strings.Join(parts, ": ")
}

// noteIgnoredLockfile says, in one line, how to commit the lockfile of the
// output root's Bun workspace when git ignores it (D51, amended): a
// server's image and the generated CI install the versions it pins only
// when the project commits it. The build leaves the project's ignore
// rules as they are.
func (r run) noteIgnoredLockfile() {
	rule, ignored := tsgen.IgnoredLockfile(r.Options.OutputRoot)
	if !ignored {
		return
	}
	by := "git"
	if rule != "" {
		by = rule
	}
	r.Logf("  - %s is ignored by %s; commit it, so images and CI install the TypeScript versions it pins: ignore the output root's contents, not the directory (dist/* and !dist/%s in place of dist/; docs/stack-model.md, section 8.6)\n",
		filepath.Join(r.Options.OutputRoot, tsgen.LockfileName), by, tsgen.LockfileName)
}

// checkJobs refuses a stack one of whose Go APIs declares jobs while its
// implementation declares no NewJobs (D52), one of whose TypeScript APIs
// does while its implementation exports no createJobs, or one of whose
// Rust APIs does while its implementation declares no create_jobs (D65).
// The implementation exists, so it is the engineer's, and the build writes
// into it no more: an API that predates its jobs fails here, saying what to
// add, rather than in the compile of a job's entrypoint, or when Bun runs
// it. An API whose scaffold this build writes, scaffolding in Go,
// tsScaffolding in TypeScript and rustScaffolding in Rust, gets them from
// it.
func (r run) checkJobs(stackName string, jobs []*ir.ResolvedDeployable, services []stack.Service, scaffolding, tsScaffolding, rustScaffolding map[string]bool) error {
	checked := map[string]bool{}
	for _, job := range jobs {
		api := job.Job.API
		if checked[api] {
			continue
		}
		checked[api] = true
		if job.Language == APILanguageRust {
			if rustScaffolding[api] {
				continue
			}
			var methods []string
			for _, svc := range services {
				if svc.Name == api {
					for _, j := range svc.Jobs {
						methods = append(methods, fmt.Sprintf("      async fn %s(&self, shutdown: Shutdown) -> Result<(), BoxError> {\n          // ...\n      }", rustutil.Identifier(j.Name, "run")))
					}
				}
			}
			if err := r.checkRustFunc(stackName, api, "jobs", rustrestgen.JobsFunc, "Jobs", methods, "Deps, Jobs and BoxError are %s's, and Shutdown the HTTP runtime's", "8.7"); err != nil {
				return err
			}
			continue
		}
		if job.Language == APILanguageTypeScript {
			if tsScaffolding[api] {
				continue
			}
			var methods []string
			for _, svc := range services {
				if svc.Name == api {
					for _, j := range svc.Jobs {
						methods = append(methods, fmt.Sprintf("    async %s(signal) {\n      // ...\n    },", tsutil.ToCamelCase(j.Name)))
					}
				}
			}
			if err := r.checkTypeScriptExport(stackName, api, "jobs", tsrestgen.JobsFunc, "JobsConstructor", methods, "8.7"); err != nil {
				return err
			}
			continue
		}
		if scaffolding[api] || job.Language != APILanguageGo {
			continue
		}
		impl, _, err := r.implementation(api)
		if err != nil {
			return err
		}
		exists, err := apigen.ImplementationExists(impl.Dir)
		if err != nil || !exists {
			return err
		}
		declares, err := apigen.DeclaresFunc(impl.Dir, apigen.JobsFunc)
		if err != nil || declares {
			return err
		}
		var methods []string
		for _, svc := range services {
			if svc.Name != api {
				continue
			}
			for _, j := range svc.Jobs {
				methods = append(methods, fmt.Sprintf("\t%s(ctx context.Context) error", goutil.GoPublicIdentifier(j.Name)))
			}
		}
		return fmt.Errorf("stack %s: %s declares jobs, and its implementation at %s, which the build no longer writes into, declares no %s; add\n\n"+
			"\tfunc %s(deps api.Deps) (api.Jobs, error)\n\n"+
			"returning a value with a method per job:\n\n%s\n\n"+
			"where api is %s, whose api.JobsConstructor is %s's signature (docs/stack-model.md, section 8.7)",
			stackName, api, impl.Dir, apigen.JobsFunc, apigen.JobsFunc, strings.Join(methods, "\n"), r.Options.Naming.GoAPIModule(api), apigen.JobsFunc)
	}
	return nil
}

// checkWorkers refuses a stack one of whose Go APIs declares workers while
// its implementation declares no NewWorkers (D53), one of whose
// TypeScript APIs does while its implementation exports no createWorkers,
// or one of whose Rust APIs does while its implementation declares no
// create_workers (D65), as checkJobs refuses one without its jobs: the
// implementation is the engineer's, and the build writes into it no more.
// It refuses a Rust worker of a queue the Rust types of its database leave
// out of src/queues.rs too (checkRustQueue). A behavior worker's deadline
// and change handlers are generated (D103): they need no method of the
// implementation, and an API whose workers are all behavior workers of
// tables that emit no events needs no constructor of them. A behavior
// worker of a table whose behaviors emit events (D104) hands each to a
// method of the API's Workers, one per event (ir.Worker.Events), which
// these refusals list beside the @worker classes' methods.
func (r run) checkWorkers(stackName string, workers []*ir.ResolvedDeployable, services []stack.Service, scaffolding, tsScaffolding, rustScaffolding map[string]bool) error {
	// implemented are the workers of each API whose implementation runs
	// them: @worker classes, and behavior workers whose table's behaviors
	// emit events not forwarded directly to the database's notifier (#713).
	implemented := map[string][]ir.Worker{}
	for _, svc := range services {
		hasNotifier := false
		if r.Options.LoadDependency != nil {
			var dbs []string
			if svc.AuthDB != nil {
				dbs = append(dbs, svc.AuthDB.Name)
			}
			for _, dep := range svc.Dependencies {
				if dep.Kind == ir.SchemaKindDB {
					dbs = append(dbs, dep.Name)
				}
			}
			for _, dbName := range dbs {
				if dbSchema, err := r.Options.LoadDependency(dbName); err == nil && dbSchema != nil {
					if dbSchema.UsesNotifications() && dbSchema.NotifierTable(ir.NotifierDispatch) != nil {
						hasNotifier = true
						break
					}
				}
			}
		}
		for _, worker := range svc.Workers {
			if worker.BehaviorWorker == nil {
				implemented[svc.Name] = append(implemented[svc.Name], worker)
				continue
			}
			var events []ir.BehaviorWorkerEvent
			for _, event := range worker.Events {
				if hasNotifier && apigen.NotifierBehaviorEvent(event.Behavior) {
					continue
				}
				events = append(events, event)
			}
			if len(events) > 0 {
				w := worker
				w.Events = events
				implemented[svc.Name] = append(implemented[svc.Name], w)
			}
		}
	}
	// handles says what an event method handles, for the comment in its
	// body: the event run of Problem's Schedules.
	handles := func(worker ir.Worker, event ir.BehaviorWorkerEvent) string {
		return fmt.Sprintf("the event %s of %s's %s", event.Kind, worker.BehaviorWorker.Type, event.Use)
	}
	checked := map[string]bool{}
	for _, w := range workers {
		if w.Language == APILanguageRust {
			if err := r.checkRustQueue(stackName, w, services); err != nil {
				return err
			}
		}
		if err := checkEventSinkWorker(stackName, w, services); err != nil {
			return err
		}
		api := w.Worker.API
		if checked[api] || len(implemented[api]) == 0 {
			continue
		}
		checked[api] = true
		if w.Language == APILanguageRust {
			if rustScaffolding[api] {
				continue
			}
			var methods []string
			queues, events := false, false
			runtime := r.rustRuntimeQueues(services, api)
			for _, worker := range implemented[api] {
				if worker.BehaviorWorker == nil && runtime[worker.Queue] {
					// A runtime part handles its queue's messages (#620).
					continue
				}
				if worker.BehaviorWorker == nil {
					queues = true
					methods = append(methods, fmt.Sprintf("      async fn %s(&self, message: %s::%s) -> Result<(), BoxError> {\n          // handle a message of %s\n      }", rustutil.Identifier(worker.Name, "handle"), rustrestgen.DatabaseTypesModule, worker.Queue, worker.Queue))
					continue
				}
				for _, event := range worker.Events {
					events = true
					methods = append(methods, fmt.Sprintf("      async fn %s(&self, event: types::%s, run: &EventRun<'_>) -> Result<(), BoxError> {\n          // handle %s\n      }", rustutil.ToSnakeCase(event.Method), event.Event, handles(worker, event)))
				}
			}
			if len(methods) == 0 {
				continue
			}
			names := "Deps, Workers, BoxError and " + rustrestgen.DatabaseTypesModule + ", the Rust types of the database that declares each queue, are %s's"
			switch {
			case events && queues:
				names = "Deps, Workers, BoxError, types, the API's types, behaviors::EventRun and " + rustrestgen.DatabaseTypesModule + ", the Rust types of the database that declares each queue, are %s's"
			case events:
				names = "Deps, Workers, BoxError, types, the API's types, and behaviors::EventRun are %s's"
			}
			if err := r.checkRustFunc(stackName, api, "workers", rustrestgen.WorkersFunc, "Workers", methods, names, "8.8"); err != nil {
				return err
			}
			continue
		}
		if w.Language == APILanguageTypeScript {
			if tsScaffolding[api] {
				continue
			}
			var methods []string
			dispatched := r.typeScriptDispatcherQueues(services, api)
			for _, worker := range implemented[api] {
				if worker.BehaviorWorker == nil && dispatched[worker.Queue] {
					// The agent dispatcher handles its queues' messages (D183).
					continue
				}
				if worker.BehaviorWorker == nil {
					methods = append(methods, fmt.Sprintf("    async %s(message, signal) {\n      // handle a message of %s\n    },", tsutil.ToCamelCase(worker.Name), worker.Queue))
					continue
				}
				for _, event := range worker.Events {
					// An event the schema binds sinks to is no method of
					// Workers: the worker runs its sinks (#1096).
					if len(worker.SinksOf(event.Use, event.Kind)) > 0 {
						continue
					}
					methods = append(methods, fmt.Sprintf("    async %s(event, tx, signal) {\n      // handle %s\n    },", tsutil.ToCamelCase(event.Method), handles(worker, event)))
				}
			}
			if len(methods) > 0 {
				if err := r.checkTypeScriptExport(stackName, api, "workers", tsrestgen.WorkersFunc, "WorkersConstructor", methods, "8.8"); err != nil {
					return err
				}
			}
			if err := r.checkTypeScriptEventSinks(stackName, api, implemented[api]); err != nil {
				return err
			}
			continue
		}
		if scaffolding[api] || w.Language != APILanguageGo {
			continue
		}
		// The runtime handles the notifier's, the dispatcher's, the run
		// requests' and a @searchable declaration's queue (D190, D192,
		// D187): an API whose workers are all of them needs no NewWorkers.
		goWorkers := goImplementedWorkers(implemented[api], r.goRuntimeQueues(services, api))
		if len(goWorkers) == 0 {
			continue
		}
		impl, _, err := r.implementation(api)
		if err != nil {
			return err
		}
		exists, err := apigen.ImplementationExists(impl.Dir)
		if err != nil || !exists {
			return err
		}
		declares, err := apigen.DeclaresFunc(impl.Dir, apigen.WorkersFunc)
		if err != nil || declares {
			return err
		}
		db := w.Worker.Database
		var methods []string
		for _, svc := range services {
			if svc.Name != api {
				continue
			}
			if db == "" && svc.AuthDB != nil {
				db = svc.AuthDB.Name
			}
			for _, dep := range svc.Dependencies {
				if db == "" && dep.Kind == ir.SchemaKindDB {
					db = dep.Name
				}
			}
		}
		events := false
		for _, worker := range goWorkers {
			if worker.BehaviorWorker == nil {
				methods = append(methods, fmt.Sprintf("\t%s(ctx context.Context, msg %s.%s) error", goutil.GoPublicIdentifier(worker.Name), toGoPackageName(db), worker.Queue))
				continue
			}
			for _, event := range worker.Events {
				events = true
				methods = append(methods, fmt.Sprintf("\t%s(ctx context.Context, tx orm.TxInterface, event types.%s) error // handles %s", event.Method, event.Event, handles(worker, event)))
			}
		}
		// The packages an event method names (D104): the database's ORM,
		// whose transaction it writes through, and the API's Go types.
		eventPackages := ""
		if events {
			eventPackages = fmt.Sprintf(", orm is %s, the ORM of that database, and types is %s, the API's Go types", r.Options.Naming.GoORMModule(db), r.Options.Naming.GoTypesModule(api))
		}
		return fmt.Errorf("stack %s: %s declares workers, and its implementation at %s, which the build no longer writes into, declares no %s; add\n\n"+
			"\tfunc %s(deps api.Deps) (api.Workers, error)\n\n"+
			"returning a value with a method per worker:\n\n%s\n\n"+
			"where api is %s, whose api.WorkersConstructor is %s's signature, and %s is %s, the Go types of the database that declares each queue%s (docs/stack-model.md, section 8.8)",
			stackName, api, impl.Dir, apigen.WorkersFunc, apigen.WorkersFunc, strings.Join(methods, "\n"), r.Options.Naming.GoAPIModule(api), apigen.WorkersFunc,
			toGoPackageName(db), r.Options.Naming.GoTypesModule(db), eventPackages)
	}
	return nil
}

// checkDerivers refuses a stack one of whose TypeScript APIs declares
// derivers while its implementation exports no createDerivers, one of
// whose Rust APIs does while its implementation declares no
// create_derivers (D74), or one of whose Go APIs does while its
// implementation declares no NewDerivers (D146), as checkWorkers refuses
// one without its workers: the implementation is the engineer's, and the
// build writes into it no more.
func (r run) checkDerivers(stackName string, derivers []*ir.ResolvedDeployable, services []stack.Service, scaffolding, tsScaffolding, rustScaffolding map[string]bool) error {
	checked := map[string]bool{}
	for _, d := range derivers {
		api := d.Deriver.API
		if checked[api] {
			continue
		}
		checked[api] = true
		var names []string
		for _, svc := range services {
			if svc.Name == api {
				for _, deriver := range svc.Derivers {
					names = append(names, deriver.Name)
				}
			}
		}
		switch d.Language {
		case APILanguageGo:
			if scaffolding[api] {
				continue
			}
			impl, _, err := r.implementation(api)
			if err != nil {
				return err
			}
			exists, err := apigen.ImplementationExists(impl.Dir)
			if err != nil || !exists {
				return err
			}
			declares, err := apigen.DeclaresFunc(impl.Dir, apigen.DeriversFunc)
			if err != nil || declares {
				return err
			}
			var fields []string
			for _, name := range names {
				fields = append(fields, fmt.Sprintf("\t\t%s: ..., // implements api.%sDeriver", goutil.GoPublicIdentifier(name), goutil.GoPublicIdentifier(name)))
			}
			return fmt.Errorf("stack %s: %s declares derivers, and its implementation at %s, which the build no longer writes into, declares no %s; add\n\n"+
				"\tfunc %s(deps api.Deps) (api.Derivers, error)\n\n"+
				"returning the derivers, each a value with a method per derived field it fills:\n\n"+
				"\treturn api.Derivers{\n%s\n\t}, nil\n\n"+
				"where api is %s, whose api.DeriversConstructor is %s's signature (D146)",
				stackName, api, impl.Dir, apigen.DeriversFunc, apigen.DeriversFunc, strings.Join(fields, "\n"), r.Options.Naming.GoAPIModule(api), apigen.DeriversFunc)
		case APILanguageTypeScript:
			if tsScaffolding[api] {
				continue
			}
			var members []string
			for _, name := range names {
				members = append(members, fmt.Sprintf("    %s: {\n      // a method per derived field it fills, which answers it\n    },", tsutil.ToCamelCase(name)))
			}
			if err := r.checkTypeScriptExport(stackName, api, "derivers", tsrestgen.DeriversFunc, "DeriversConstructor", members, "8.6 and D74"); err != nil {
				return err
			}
		case APILanguageRust:
			if rustScaffolding[api] {
				continue
			}
			dir := r.Options.Naming.RustImplementationDir(r.Options.RepositoryRoot, api)
			exists, err := rustrestgen.ImplementationExists(dir)
			if err != nil || !exists {
				return err
			}
			declares, err := rustrestgen.DeclaresFunc(dir, rustrestgen.DeriversFunc)
			if err != nil || declares {
				return err
			}
			var fields []string
			for _, name := range names {
				fields = append(fields, fmt.Sprintf("          %s: Arc::new(...), // implements %sDeriver", rustutil.ToSnakeCase(name), rustutil.ToPascalCase(name)))
			}
			crate := strings.ReplaceAll(r.Options.Naming.RustAPICrate(api), "-", "_")
			return fmt.Errorf("stack %s: %s declares derivers, and its implementation at %s, which the build no longer writes into, declares no %s in %s; add\n\n"+
				"  pub async fn %s(deps: Deps) -> Result<Derivers, BoxError>\n\n"+
				"returning the derivers, each a value that implements its trait, with a method per derived field it fills:\n\n"+
				"  Ok(Derivers {\n%s\n  })\n\n"+
				"where Deps, Derivers, each deriver's trait and BoxError are %s's (D74)",
				stackName, api, dir, rustrestgen.DeriversFunc, rustrestgen.ImplementationLib, rustrestgen.DeriversFunc, strings.Join(fields, "\n"), crate)
		}
	}
	return nil
}

// typeScriptDispatcherQueues are the queues of api's database whose
// @worker a runtime piece runs in TypeScript: the agent dispatcher's
// @agents("requests") queue and its @runRequests queue (D183, D157), the
// notifier's dispatch queue and search's indexing queues; none for a
// database that does not use the agent orchestration, or that cannot be
// read here, whose workers the API's build reads again.
func (r run) typeScriptDispatcherQueues(services []stack.Service, api string) map[string]bool {
	out := map[string]bool{}
	if r.Options.LoadDependency == nil {
		return out
	}
	for _, svc := range services {
		if svc.Name != api {
			continue
		}
		var dbs []string
		if svc.AuthDB != nil {
			dbs = append(dbs, svc.AuthDB.Name)
		}
		for _, dep := range svc.Dependencies {
			if dep.Kind == ir.SchemaKindDB {
				dbs = append(dbs, dep.Name)
			}
		}
		for _, db := range dbs {
			schema, err := r.Options.LoadDependency(db)
			if err != nil || schema == nil {
				continue
			}
			if requests := schema.AgentsTable(ir.AgentRequests); requests != nil {
				out[requests.Name] = true
				if runs := schema.RunRequestsQueue(); runs != nil {
					out[runs.Name] = true
				}
			}
			// And the notifier's and search's (typescript_runtime.go).
			for _, queue := range r.typeScriptRuntimeQueues(db, schema) {
				out[queue] = true
			}
		}
	}
	return out
}

// checkEventSinkWorker refuses a worker that is not TypeScript's when the
// behavior worker it runs declares event sinks (#1096). A TypeScript worker
// runs an event's sinks in the transaction that completes it. The Go and
// Rust generators read no sink: their worker hands every event to its
// method of the implementation's Workers, so the operation the schema
// names would not run and its host sink would hear nothing. The build says
// so here rather than let the declaration pass unread.
func checkEventSinkWorker(stackName string, w *ir.ResolvedDeployable, services []stack.Service) error {
	if w == nil || w.Worker == nil || w.Language == APILanguageTypeScript {
		return nil
	}
	for _, svc := range services {
		if svc.Name != w.Worker.API {
			continue
		}
		for i := range svc.Workers {
			worker := &svc.Workers[i]
			if worker.Name != w.Worker.Name || !worker.HasEventSinks() {
				continue
			}
			language := w.Language
			if language == "" {
				language = APILanguageGo
			}
			return fmt.Errorf("stack %s: worker %s runs %s of %s as a %s worker, and %s declares event sinks (#1096), which a TypeScript worker runs: a %s worker reads none, so the operations and host sinks the schema binds %s's events to would not run; serve %s's workers in TypeScript, or drop the sinks and handle the events in the implementation's Workers",
				stackName, w.Name, worker.Name, svc.Name, language, worker.Name, language, worker.BehaviorWorker.Type, svc.Name)
		}
	}
	return nil
}

// checkTypeScriptEventSinks refuses a TypeScript API one of whose behavior
// workers hands an event to a host sink (#1096) while its implementation
// exists and exports no createEventSinks: the worker's entrypoint builds
// the host's dispatcher with it, and the build no longer writes into the
// implementation, so Bun would fail only when the worker starts.
func (r run) checkTypeScriptEventSinks(stackName, api string, workers []ir.Worker) error {
	hosts := map[string]bool{}
	for i := range workers {
		for _, sink := range workers[i].BoundSinks {
			if sink != nil && sink.Host != nil {
				hosts[sink.Host.Name] = true
			}
		}
	}
	if len(hosts) == 0 {
		return nil
	}
	dir := r.Options.Naming.TypeScriptImplementationDir(r.Options.RepositoryRoot, api)
	exists, err := tsrestgen.ImplementationExists(dir)
	if err != nil || !exists {
		return err
	}
	exports, err := tsrestgen.ExportsName(dir, tsrestgen.EventSinksFunc)
	if err != nil || exports {
		return err
	}
	var handlers []string
	for _, name := range slices.Sorted(maps.Keys(hosts)) {
		handlers = append(handlers, fmt.Sprintf("    async %s(delivery) {\n      // take the event; delivery.eventId is the same on every delivery of it\n    },", tsutil.Quote(name)))
	}
	pkg := r.Options.Naming.NpmAPIPackage(api)
	return fmt.Errorf("stack %s: %s declares event sinks that name host sinks (#1096), and its implementation at %s, which the build no longer writes into, exports no %s; add\n\n"+
		"  export const %s: EventSinksConstructor = deps =>\n    eventSinkDispatcher<EventSinkPayloads>({\n%s\n    });\n\n"+
		"importing EventSinksConstructor and EventSinkPayloads from %s, and eventSinkDispatcher from %s/event-sinks (docs/stack-model.md, section 8.8)",
		stackName, api, dir, tsrestgen.EventSinksFunc, tsrestgen.EventSinksFunc, strings.Join(handlers, "\n"), pkg, r.Options.Naming.HTTPRuntimeNpmPackage)
}

// checkTypeScriptExport refuses a TypeScript API whose implementation
// exists and exports no fn, of the API package's type typ, while the API
// declares what, its jobs or its workers, each a method of methods: the
// build no longer writes into the implementation, and Bun would fail only
// when the job or the worker runs.
func (r run) checkTypeScriptExport(stackName, api, what, fn, typ string, methods []string, section string) error {
	dir := r.Options.Naming.TypeScriptImplementationDir(r.Options.RepositoryRoot, api)
	exists, err := tsrestgen.ImplementationExists(dir)
	if err != nil || !exists {
		return err
	}
	exports, err := tsrestgen.ExportsName(dir, fn)
	if err != nil || exports {
		return err
	}
	return fmt.Errorf("stack %s: %s declares %s, and its implementation at %s, which the build no longer writes into, exports no %s; add\n\n"+
		"  export const %s: %s = deps => ({\n%s\n  });\n\n"+
		"importing %s from %s, the type the entrypoint calls it as (docs/stack-model.md, section %s)",
		stackName, api, what, dir, fn, fn, typ, strings.Join(methods, "\n"), typ, r.Options.Naming.NpmAPIPackage(api), section)
}

// checkTypeScriptManualRoutes refuses a TypeScript API with a
// @manualRouteRegistration operation whose implementation exists and
// exports no createManualRoutes (D51): a server's main.ts builds the
// handlers its router mounts with it, and the build no longer writes into
// the implementation, so one that predates the operation, or the
// entrypoint's handing its handlers to buildRouter, fails here, saying
// what to add, rather than when tsc checks main.ts or Bun runs it.
func (r run) checkTypeScriptManualRoutes(stackName string, output *tsrestgen.APIOutput) error {
	var handlers []string
	for _, ep := range output.ManualEndpoints {
		handlers = append(handlers, fmt.Sprintf("    async %s(c, ctx) {\n      // answer %s %s with a Response\n    },", ep.Name, ep.Method, ep.Path))
	}
	return r.checkTypeScriptExport(stackName, output.SchemaName, "@manualRouteRegistration operations", tsrestgen.ManualRoutesFunc, "ManualRoutesConstructor", handlers, "8.6")
}

// checkGoManualRoutes refuses a Go API with a @manualRouteRegistration
// operation whose implementation, at dir, exists and declares no
// NewManualRoutes (D51): a server's main.go builds the handlers
// RegisterRoutes mounts with it, and the build no longer writes into the
// implementation, so one that predates the operation, or the entrypoint's
// mounting it, fails here, saying what to add, rather than when go builds
// main.go.
func (r run) checkGoManualRoutes(stackName string, output *apigen.APIOutput, dir string) error {
	declares, err := apigen.DeclaresFunc(dir, apigen.ManualRoutesFunc)
	if err != nil || declares {
		return err
	}
	var handlers []string
	for _, ep := range output.ManualEndpoints() {
		handlers = append(handlers, fmt.Sprintf("\t%s: http.HandlerFunc(...), // answers %s %s", ep.ImplName, ep.Method, ep.Path))
	}
	return fmt.Errorf("stack %s: %s declares @manualRouteRegistration operations, and its implementation at %s, which the build no longer writes into, declares no %s; add\n\n"+
		"\tfunc %s(deps api.Deps) (api.ManualRoutes, error)\n\n"+
		"returning an api.ManualRoutes with an http.Handler per operation:\n\n%s\n\n"+
		"where api is %s, whose api.ManualRoutesConstructor is %s's signature (docs/stack-model.md, section 8.5)",
		stackName, output.SchemaName, dir, apigen.ManualRoutesFunc, apigen.ManualRoutesFunc, strings.Join(handlers, "\n"), output.ModulePath, apigen.ManualRoutesFunc)
}

// checkRustFunc refuses a Rust API whose implementation exists and whose
// src/lib.rs declares no fn, which returns the API crate's trait typ,
// while the API declares what, its jobs or its workers, each a method of
// methods (D65): the build no longer writes into the implementation, and
// cargo would fail only when it builds the job's or the worker's crate.
// names, a format of the API crate's name, says whose the names the code
// to add takes are.
func (r run) checkRustFunc(stackName, api, what, fn, typ string, methods []string, names, section string) error {
	dir := r.Options.Naming.RustImplementationDir(r.Options.RepositoryRoot, api)
	exists, err := rustrestgen.ImplementationExists(dir)
	if err != nil || !exists {
		return err
	}
	declares, err := rustrestgen.DeclaresFunc(dir, fn)
	if err != nil || declares {
		return err
	}
	crate := strings.ReplaceAll(r.Options.Naming.RustAPICrate(api), "-", "_")
	return fmt.Errorf("stack %s: %s declares %s, and its implementation at %s, which the build no longer writes into, declares no %s in %s; add\n\n"+
		"  pub async fn %s(deps: Deps) -> Result<Arc<dyn %s>, BoxError>\n\n"+
		"returning a value that implements %s, with a method per %s:\n\n"+
		"  #[async_trait]\n  impl %s for ... {\n%s\n  }\n\n"+
		"where %s (docs/stack-model.md, section %s)",
		stackName, api, what, dir, fn, rustrestgen.ImplementationLib, fn, typ, typ, strings.TrimSuffix(what, "s"), typ, strings.Join(methods, "\n"),
		fmt.Sprintf(names, crate), section)
}

// checkRustManualRoutes refuses a Rust API with a @manualRouteRegistration
// operation whose implementation exists and whose src/lib.rs declares no
// create_manual_routes (D51): a server's main.rs builds the handlers
// build_router_with_manual_routes mounts with it, and the build no longer
// writes into the implementation, so one that predates the operation, or
// the entrypoint's mounting it, fails here, saying what to add, rather
// than when cargo builds the server's crate.
func (r run) checkRustManualRoutes(stackName string, output *rustrestgen.APIOutput) error {
	dir := r.Options.Naming.RustImplementationDir(r.Options.RepositoryRoot, output.SchemaName)
	declares, err := rustrestgen.DeclaresFunc(dir, rustrestgen.ManualRoutesFunc)
	if err != nil || declares {
		return err
	}
	var methods []string
	for _, ep := range output.ManualEndpoints {
		methods = append(methods, fmt.Sprintf("      async fn %s(&self, ctx: RequestContext, request: Request) -> Result<Response, ApiError> {\n          // answer %s %s\n      }", ep.SnakeName(), strings.ToUpper(ep.Method), ep.Path))
	}
	crate := strings.ReplaceAll(r.Options.Naming.RustAPICrate(output.SchemaName), "-", "_")
	return fmt.Errorf("stack %s: %s declares @manualRouteRegistration operations, and its implementation at %s, which the build no longer writes into, declares no %s in %s; add\n\n"+
		"  pub async fn %s(deps: Deps) -> Result<Arc<dyn ManualRoutes>, Box<dyn std::error::Error + Send + Sync>>\n\n"+
		"returning a value that implements ManualRoutes, with a method per operation:\n\n"+
		"  #[async_trait]\n  impl ManualRoutes for ... {\n%s\n  }\n\n"+
		"where Deps and ManualRoutes are %s's, RequestContext and ApiError the HTTP runtime's, and Request and Response axum's (docs/stack-model.md, section 8.6)",
		stackName, output.SchemaName, dir, rustrestgen.ManualRoutesFunc, rustrestgen.ImplementationLib, rustrestgen.ManualRoutesFunc, strings.Join(methods, "\n"), crate)
}

// withJobRun fills in the timeout and the retries of job j, which its @job
// gives in every environment, where stack.Jobs, which resolves no
// environment, leaves them unset: a TypeScript job's scheduled.ts runs its
// tries itself, on Cron Triggers (D64).
func withJobRun(j *ir.ResolvedDeployable, services []stack.Service) {
	if j.Job == nil {
		return
	}
	for _, svc := range services {
		if svc.Name != j.Job.API {
			continue
		}
		for _, job := range svc.Jobs {
			if job.Name != j.Job.Name {
				continue
			}
			j.Job.TimeoutSeconds = ir.DefaultJobTimeoutSeconds
			if job.Timeout != "" {
				// CheckJob refused a timeout that is no whole number of seconds.
				j.Job.TimeoutSeconds, _ = registry.TimeoutSeconds(job.Timeout)
			}
			j.Job.Retries = job.Retries
		}
	}
}

// workerDatabase is the database whose queue the worker w claims: the one
// resolution gives it, or else its API's, its authDb or its one DB
// dependency. Empty when the API connects to none.
func workerDatabase(w *ir.ResolvedDeployable, services []stack.Service) string {
	db := w.Worker.Database
	for _, svc := range services {
		if svc.Name != w.Worker.API || db != "" {
			continue
		}
		if svc.AuthDB != nil {
			db = svc.AuthDB.Name
		}
		for _, dep := range svc.Dependencies {
			if db == "" && dep.Kind == ir.SchemaKindDB {
				db = dep.Name
			}
		}
	}
	return db
}

// checkRustQueue refuses a Rust worker whose queue the Rust types of its
// database leave out of src/queues.rs, as they leave out a queue whose
// message the Rust queue client cannot hold yet (D65), and one of a
// sqlite-first database whose message the SQLite queue client cannot hold
// (D116), as checkTypeScriptQueue refuses a TypeScript one.
func (r run) checkRustQueue(stackName string, w *ir.ResolvedDeployable, services []stack.Service) error {
	db := workerDatabase(w, services)
	if db == "" || r.Options.LoadDependency == nil {
		return nil
	}
	schema, err := r.LoadDependency(db)
	if err != nil {
		return fmt.Errorf("stack %s: worker %s claims a queue of %s: %w", stackName, w.Name, db, err)
	}
	// A worker of a sqlite-first database claims on its SQLite file
	// (D116), by the statements on SQLite its queue's descriptor carries.
	sqliteFirst := false
	for _, svc := range services {
		if svc.Name == db && len(svc.Dialects) > 0 && svc.Dialects[0] == registry.SQLDialectSQLite {
			sqliteFirst = true
		}
	}
	queues, err := rustgen.RustQueues(schema, sqliteFirst)
	if err != nil {
		return fmt.Errorf("stack %s: worker %s claims a queue of %s: %w", stackName, w.Name, db, err)
	}
	for _, q := range queues {
		if q.Name == w.Worker.Queue && q.Unsupported != "" {
			return fmt.Errorf("stack %s: Rust worker %s claims queue %s of %s, which the Rust queue client cannot hold yet: its %s; hold the value in a @jsonField type, or write the worker in Go (D65)", stackName, w.Name, q.Name, db, q.Unsupported)
		}
		if q.Name == w.Worker.Queue && q.SQLiteUnsupported != "" {
			return fmt.Errorf("stack %s: Rust worker %s claims queue %s of %s, whose DB service lists sqlite first, and the SQLite queue client cannot hold its %s; hold the value in a @jsonField type (D53, amended; D116)", stackName, w.Name, q.Name, db, q.SQLiteUnsupported)
		}
	}
	return nil
}

// checkTypeScriptQueue refuses a TypeScript worker whose queue the
// TypeScript types of its database leave out of their ./queues entry, as
// they leave out a queue whose message the TypeScript queue client cannot
// hold yet (D53).
func (r run) checkTypeScriptQueue(stackName string, w *ir.ResolvedDeployable, services []stack.Service) error {
	db := workerDatabase(w, services)
	if db == "" || r.Options.LoadDependency == nil {
		return nil
	}
	schema, err := r.LoadDependency(db)
	if err != nil {
		return fmt.Errorf("stack %s: worker %s claims a queue of %s: %w", stackName, w.Name, db, err)
	}
	sqliteFirst := false
	for _, svc := range services {
		if svc.Name == db && len(svc.Dialects) > 0 && svc.Dialects[0] == registry.SQLDialectSQLite {
			sqliteFirst = true
		}
	}
	queues, err := tsgen.TypeScriptQueues(schema, sqliteFirst)
	if err != nil {
		return fmt.Errorf("stack %s: worker %s claims a queue of %s: %w", stackName, w.Name, db, err)
	}
	for _, q := range queues {
		if q.Name == w.Worker.Queue && q.Unsupported != "" {
			return fmt.Errorf("stack %s: TypeScript worker %s claims queue %s of %s, which the TypeScript queue client cannot hold yet: its %s; hold the value in a @jsonField type, or write the worker in Go (D53)", stackName, w.Name, q.Name, db, q.Unsupported)
		}
		if q.Name == w.Worker.Queue && q.SQLiteUnsupported != "" {
			return fmt.Errorf("stack %s: TypeScript worker %s claims queue %s of %s, whose DB service lists sqlite first, and the SQLite queue client cannot hold its %s; hold the value in a @jsonField type (D53, amended)", stackName, w.Name, q.Name, db, q.SQLiteUnsupported)
		}
	}
	return nil
}

// scaffold is an implementation a server's build writes because it is
// missing, and the module it writes beside it when no go.mod holds it.
type scaffold struct {
	output    *apigen.APIOutput
	impl      servergen.Implementation
	newModule bool
	modules   []servergen.Module
}

func (sc scaffold) write(r run) error {
	written, err := apigen.WriteImplementationScaffold(sc.output, sc.impl.Dir)
	if err != nil {
		return fmt.Errorf("generator: implementation scaffold for %s: %w", sc.output.SchemaName, err)
	}
	if !written {
		return nil
	}
	r.Logf("  + implementation scaffold of %s written to %s\n", sc.output.SchemaName, sc.impl.Dir)
	if sc.newModule {
		if err := servergen.WriteImplementationModule(r.Options.Naming, sc.output.SchemaName, sc.impl, sc.output.ModulePath, sc.modules); err != nil {
			return err
		}
	}
	return nil
}

// stackEnvironmentSearch reads the stack's environment-wide search database
// and source databases from @stack({ search }) and the resolved environments
// (#740). Nil when the stack names no search database.
func stackEnvironmentSearch(st *ir.Stack, services []stack.Service, envs []*ir.ResolvedEnvironment) *servergen.EnvironmentSearchInput {
	if st == nil || st.Search == nil || st.Search.Name == "" {
		return nil
	}
	if len(envs) > 0 && !slices.ContainsFunc(envs, func(e *ir.ResolvedEnvironment) bool { return e != nil && e.Search != "" }) {
		return nil
	}
	var sources []string
	for _, svc := range services {
		if svc.Kind == ir.SchemaKindDB && svc.SearchEnvironment {
			sources = append(sources, svc.Name)
		}
	}
	slices.Sort(sources)
	return &servergen.EnvironmentSearchInput{
		Database: st.Search.Name,
		Sources:  sources,
	}
}

// planEntrypoint plans the entrypoint of deployable s of the stack, a
// server or a job: the Go server output of each API it serves, or of its
// job's API, read as that API's own build reads it, where each
// implementation lives, and every module the build needs. cloudSQL are the
// DB services some environment connects it to on Cloud SQL. It returns the
// implementations that are missing, which the caller scaffolds.
func (r run) planEntrypoint(stackName string, s *ir.ResolvedDeployable, cloudSQL []string, cors map[string]bool, envSearch *servergen.EnvironmentSearchInput) (*servergen.Server, []scaffold, error) {
	server, scaffolds, _, _, err := r.planGo(stackName, s, cloudSQL, cors, nil, envSearch)
	return server, scaffolds, err
}

// planGo plans a Go server's, job's, worker's, deriver's or, with app, app's
// entrypoint (planEntrypoint), returning beside it the missing implementation
// scaffolds and the first API's output and modules.
func (r run) planGo(stackName string, s *ir.ResolvedDeployable, cloudSQL []string, cors map[string]bool, app *servergen.GoAppInput, envSearch *servergen.EnvironmentSearchInput) (*servergen.Server, []scaffold, *apigen.APIOutput, []servergen.Module, error) {
	in := servergen.Input{
		Stack:             stackName,
		Server:            s.Name,
		Dir:               servergen.ServerDir(r.Options.OutputRoot, stackName, s.Name),
		Naming:            r.Options.Naming,
		RepositoryRoot:    r.Options.Naming.BuildContext(r.Options.RepositoryRoot),
		ScalarGo:          r.Options.Paths.ScalarGo,
		Release:           r.Options.ReleaseInfo(),
		CloudSQL:          cloudSQL,
		Image:             r.imageInput(s),
		App:               app,
		EnvironmentSearch: envSearch,
	}
	if s.Job != nil {
		in.Job = &servergen.JobInput{Name: s.Job.Name}
	}
	if s.Worker != nil {
		in.Worker = &servergen.WorkerInput{Name: s.Worker.Name, GraceSeconds: s.Worker.GraceSeconds}
	}
	if s.Deriver != nil {
		in.Deriver = &servergen.DeriverInput{Name: s.Deriver.Name}
	}
	var scaffolds []scaffold
	var first *apigen.APIOutput
	var firstModules []servergen.Module
	var versionGraph, rules bool
	var modules []servergen.Module
	// The API whose router answers the server's POST /api/mcp (D81, #660).
	mcp := ""
	for _, ref := range s.Services {
		output, err := r.servedAPI(stackName, s.Name, ref.Name)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		if output.MCP != nil && s.Kind == ir.DeployableServer {
			if mcp != "" {
				return nil, nil, nil, nil, fmt.Errorf("stack %s: server %s serves %s and %s, which both turn on outputs.api.mcp, and one server answers POST %s for one API; serve them from two servers, or turn mcp off in one (D81)", stackName, s.Name, mcp, ref.Name, tsrestgen.MCPPath)
			}
			mcp = ref.Name
		}
		apiModules := r.goServerModules(output, s.Job != nil)
		if first == nil {
			first, firstModules = output, apiModules
		}
		impl, newModule, err := r.implementation(ref.Name)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		exists, err := apigen.ImplementationExists(impl.Dir)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		if newModule && exists {
			return nil, nil, nil, nil, fmt.Errorf("stack %s: server %s serves %s, whose implementation %s is in no Go module; add a go.mod at it or above it, under %s", stackName, s.Name, ref.Name, impl.Dir, r.Options.RepositoryRoot)
		}
		if !exists {
			scaffolds = append(scaffolds, scaffold{output: output, impl: impl, newModule: newModule, modules: apiModules})
		} else {
			// The build does not edit an existing go.mod, whose replace
			// directives may predate modules the API gained since (D100).
			r.warnGoModuleReplaces(fmt.Sprintf("stack %s: the implementation of %s", stackName, ref.Name), impl, apiModules, "its module needs to build on its own")
			if s.Kind == ir.DeployableServer && output.HasManualRoutes() {
				if err := r.checkGoManualRoutes(stackName, output, impl.Dir); err != nil {
					return nil, nil, nil, nil, err
				}
			}
			// Every entrypoint of an API whose database has the runtime's
			// wiring builds it with NewWiring (D190, D192, D187).
			if err := r.checkGoWiring(stackName, output, impl.Dir); err != nil {
				return nil, nil, nil, nil, err
			}
		}
		if (output.IsPublic && output.UpstreamVersionGraph) || output.Deps.VersionGraph {
			versionGraph = true
		}
		rules = rules || output.Deps.Rules
		in.APIs = append(in.APIs, servergen.APIInput{Output: output, Implementation: impl, CORS: cors[ref.Name]})
		modules = append(modules, apiModules...)
		modules = append(modules, servergen.Module{Path: impl.Module, Dir: impl.ModuleDir, Direct: true})
	}
	if app != nil {
		modules = append(modules, servergen.Module{Path: app.Implementation.Module, Dir: app.Implementation.ModuleDir, Direct: true})
	}
	if envSearch != nil && goUsesEnvironmentSearch(s, in.APIs) {
		n, out := r.Options.Naming, r.Options.OutputRoot
		modules = append(modules,
			servergen.Module{Path: n.GoORMModule(envSearch.Database), Dir: ORMDir(out, envSearch.Database), Direct: true},
			servergen.Module{Path: n.GoTypesModule(envSearch.Database), Dir: TypesDir(out, LangGo, envSearch.Database)},
		)
		if s.Kind == ir.DeployableServer {
			for _, src := range envSearch.Sources {
				modules = append(modules,
					servergen.Module{Path: n.GoORMModule(src), Dir: ORMDir(out, src), Direct: true},
					servergen.Module{Path: n.GoTypesModule(src), Dir: TypesDir(out, LangGo, src)},
				)
			}
		}
	}
	if slices.ContainsFunc(in.APIs, func(a servergen.APIInput) bool { return a.Output.Deps.FormulaSource != "" }) {
		// main.go starts the formula evaluator and gives it to the rules
		// module, which settles with it (#1314). An implementation's module
		// needs neither.
		n, paths, runtimeModule := r.Options.Naming, r.Options.Paths, r.goRuntimeModule()
		modules = append(modules,
			runtimeModule(n.FormulasGoModule, paths.FormulasGo, true),
			runtimeModule(n.RulesGoModule, paths.RulesGo, true),
		)
		in.FormulasGo = paths.FormulasGo
	}
	in.Modules = modules
	if versionGraph {
		in.VersionGraphGo = r.Options.Paths.VersionGraphGo
	}
	if rules {
		in.RulesGo = r.Options.Paths.RulesGo
	}
	server, err := servergen.Plan(in)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	return server, scaffolds, first, firstModules, nil
}

// planTypeScriptServer plans the entrypoint of the TypeScript server s of
// the stack (D51): the TypeScript API package of each API it serves, as
// that API's own build writes it, its EnvConfig, and where each
// implementation lives, at the naming file's [implementation_paths]
// typescript template. cloudSQL are the DB services some environment
// connects it to on Cloud SQL; bundle is true when some environment places
// it on a platform whose artifact is a bundle, Cloudflare Workers, whose
// package then gets fetch.ts and bundle.ts (D64); boundProviders lists, by
// served API service name, the providers bound across all bundle
// environments (#608, #702). It returns the APIs whose implementation is
// missing, which the caller scaffolds, and any workspace: npm provider
// directories to include in the output Bun workspace.
func (r run) planTypeScriptServer(stackName string, s *ir.ResolvedDeployable, cloudSQL []string, cors map[string]bool, bundle bool, boundProviders map[string][]string, envSearch *servergen.EnvironmentSearchInput) (*servergen.TypeScriptServer, []*tsrestgen.APIOutput, []string, error) {
	server, scaffolds, _, providers, err := r.planTypeScript(stackName, s, cloudSQL, cors, bundle, boundProviders, nil, envSearch)
	return server, scaffolds, providers, err
}

// planTypeScript plans a TypeScript server's, job's, worker's, deriver's or,
// with app, app's entrypoint (planTypeScriptServer), returning beside it the
// missing implementation scaffolds, the first API's output, and workspace
// provider directories.
func (r run) planTypeScript(stackName string, s *ir.ResolvedDeployable, cloudSQL []string, cors map[string]bool, bundle bool, boundProviders map[string][]string, app *servergen.TypeScriptAppInput, envSearch *servergen.EnvironmentSearchInput) (*servergen.TypeScriptServer, []*tsrestgen.APIOutput, *tsrestgen.APIOutput, []string, error) {
	out := r.Options.OutputRoot
	in := servergen.TypeScriptInput{
		Stack:              stackName,
		Server:             s.Name,
		Dir:                servergen.ServerDir(out, stackName, s.Name),
		OutputRoot:         out,
		DefaultOutputRoot:  tsgen.DefaultOutputRoot(r.Options.SchemasRoot),
		Naming:             r.Options.Naming,
		RepositoryRoot:     r.Options.Naming.BuildContext(r.Options.RepositoryRoot),
		ImplementationRoot: r.Options.RepositoryRoot,
		PackageDirs:        map[string]string{},
		Paths:              r.Options.Paths,
		CloudSQL:           cloudSQL,
		Image:              r.imageInput(s),
		Workers:            bundle,
		BoundProviders:     boundProviders,
		App:                app,
		EnvironmentSearch:  envSearch,
	}
	if s.Job != nil {
		// A job's timeout and retries are its @job's in every environment;
		// scheduled.ts runs its tries itself (D64).
		in.Job = &servergen.JobInput{Name: s.Job.Name, TimeoutSeconds: s.Job.TimeoutSeconds, Retries: s.Job.Retries}
	}
	if s.Worker != nil {
		in.Worker = &servergen.WorkerInput{Name: s.Worker.Name, GraceSeconds: s.Worker.GraceSeconds}
	}
	if s.Deriver != nil {
		in.Deriver = &servergen.DeriverInput{Name: s.Deriver.Name}
	}
	var scaffolds []*tsrestgen.APIOutput
	var first *tsrestgen.APIOutput
	var workspaceProviders []string
	// The API whose router answers the server's POST /api/mcp (D81).
	mcp := ""
	for _, ref := range s.Services {
		served, err := r.servedRun(stackName, s.Name, ref.Name)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		output, config, err := served.typeScriptAPI()
		if err != nil {
			return nil, nil, nil, nil, err
		}
		if output == nil {
			return nil, nil, nil, nil, fmt.Errorf("stack %s: server %s serves %s, which declares no operations", stackName, s.Name, ref.Name)
		}
		if first == nil {
			first = output
		}
		if output.MCP != nil && s.Kind == ir.DeployableServer {
			if mcp != "" {
				return nil, nil, nil, nil, fmt.Errorf("stack %s: server %s serves %s and %s, which both turn on outputs.api.mcp, and one server answers POST %s for one API; serve them from two servers, or turn mcp off in one (D81)", stackName, s.Name, mcp, ref.Name, tsrestgen.MCPPath)
			}
			mcp = ref.Name
		}
		if err := r.checkIdentityDescriptor(stackName, s.Name, output); err != nil {
			return nil, nil, nil, nil, err
		}
		routes, err := served.APIOutput()
		if err != nil {
			return nil, nil, nil, nil, err
		}
		dir := r.Options.Naming.TypeScriptImplementationDir(r.Options.RepositoryRoot, ref.Name)
		exists, err := tsrestgen.ImplementationExists(dir)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		if !exists {
			scaffolds = append(scaffolds, output)
		} else if _, err := os.Stat(filepath.Join(dir, servergen.TypeScriptPackageFile)); errors.Is(err, fs.ErrNotExist) {
			return nil, nil, nil, nil, fmt.Errorf("stack %s: server %s serves %s, whose implementation %s holds no package.json, by which the Bun workspace links it; add one named %s", stackName, s.Name, ref.Name, dir, r.Options.Naming.NpmImplementationPackage(ref.Name))
		} else {
			// The build no longer writes the implementation, whose
			// package.json predates what the API gained since, such as a
			// worker that hands it the database's messages (D100).
			r.warnScaffoldDependencies(fmt.Sprintf("stack %s: the implementation of %s", stackName, ref.Name), dir, output.ImplementationDependencies(), "its scaffold depends on now")
			if s.Kind == ir.DeployableServer && output.HasManualRoutes() {
				if err := r.checkTypeScriptManualRoutes(stackName, output); err != nil {
					return nil, nil, nil, nil, err
				}
			}
			// Every entrypoint of an API whose Deps holds the agent
			// dispatcher builds it with createAgentOptions (D183).
			if output.HasAgents() {
				options := []string{"    endpoint: 'https://<this server>/api/agents',", "    // providers, notifier, inbound, tools: the rest of createAgents' options"}
				if err := r.checkTypeScriptExport(stackName, output.SchemaName, "a database whose agent dispatcher its Deps holds", tsrestgen.AgentOptionsFunc, "AgentOptionsConstructor", options, "8.6"); err != nil {
					return nil, nil, nil, nil, err
				}
			}
		}
		pkg, err := servergen.ImplementationPackage(r.Options.Naming, ref.Name, dir)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		in.APIs = append(in.APIs, servergen.TypeScriptAPIInput{
			Output:         output,
			Routes:         routes,
			Config:         config,
			Implementation: servergen.TypeScriptImplementation{Dir: dir, Package: pkg},
			CORS:           cors[ref.Name],
		})
		in.PackageDirs[output.PackageName] = APIDir(out, ref.Name)
		in.PackageDirs[pkg] = dir
		for _, call := range output.Deps.Calls {
			in.PackageDirs[call.Package] = SDKDir(out, LangTypeScript, call.Service)
		}
		// providers.ts imports each provider package the API's config lists
		// by its directory (D159), so the image holds that directory too; an
		// npm-named provider with a local file: or workspace: target is also
		// packaged into the image context (#608, #702).
		if p := output.Deps.Providers; p != nil {
			for _, pkg := range p.Packages {
				switch {
				case strings.HasPrefix(pkg.Import, "."):
					pdir := pkg.Dir
					if pdir == "" {
						pdir = filepath.Join(APIDir(out, ref.Name), filepath.FromSlash(pkg.Import))
					}
					in.PackageDirs["provider "+pkg.Name] = pdir
					in.ProviderDirs = append(in.ProviderDirs, pdir)
				case pkg.Dir != "":
					in.PackageDirs["provider "+pkg.Name] = pkg.Dir
					if strings.HasPrefix(pkg.Spec, "workspace:") {
						workspaceProviders = append(workspaceProviders, pkg.Dir)
					}
				}
			}
		}
		if s.Worker != nil && output.Deps.DatabaseTypesPackage != "" {
			// The worker imports its queue's definition from the database's
			// TypeScript types (D53).
			in.PackageDirs[output.Deps.DatabaseTypesPackage] = TypesDir(out, LangTypeScript, output.Deps.Database)
		}
	}
	if app != nil {
		in.PackageDirs[app.Implementation.Package] = app.Implementation.Dir
	}
	if envSearch != nil && tsUsesEnvironmentSearch(s, in.APIs) {
		n := r.Options.Naming
		in.PackageDirs[n.NpmTypesPackage(envSearch.Database)] = TypesDir(out, LangTypeScript, envSearch.Database)
		if s.Kind == ir.DeployableServer {
			for _, src := range envSearch.Sources {
				in.PackageDirs[n.NpmTypesPackage(src)] = TypesDir(out, LangTypeScript, src)
			}
		}
	}
	server, err := servergen.PlanTypeScript(in)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	if server.Docker != nil {
		dirs := make([]string, 0, len(in.APIs)+1)
		for _, api := range in.APIs {
			dirs = append(dirs, api.Implementation.Dir)
		}
		if app != nil {
			dirs = append(dirs, app.Implementation.Dir)
		}
		why, err := escapedImport(dirs, in.RepositoryRoot, server.Docker.Include)
		if err != nil {
			return nil, nil, nil, nil, err
		}
		if why != "" {
			server.Docker, server.NoDocker = nil, why
		}
	}
	return server, scaffolds, first, workspaceProviders, nil
}

// escapedImport says which file of the hand-written packages at dirs imports
// one the image does not hold, or "" when none does: the image takes each
// package whole and nothing beside it, so such an import resolves in the
// checkout and fails in the image.
func escapedImport(dirs []string, repositoryRoot string, include []string) (string, error) {
	held := make([]string, 0, len(include))
	for _, path := range include {
		if !strings.Contains(path, "*") {
			held = append(held, filepath.Join(repositoryRoot, filepath.FromSlash(path)))
		}
	}
	for _, dir := range dirs {
		paths, err := codeaudit.Sources(dir)
		if err != nil {
			return "", err
		}
		for _, path := range paths {
			text, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			// Only a module with a specifier that starts above its own
			// directory can leave the package.
			if !bytes.Contains(text, []byte("../")) {
				continue
			}
			scan, err := tsreader.ScanModule(path, string(text))
			if err != nil {
				// The bundle reports what does not parse.
				continue
			}
			if escapes := codeaudit.Escapes(path, scan, dir, held); len(escapes) > 0 {
				file, err := filepath.Rel(repositoryRoot, path)
				if err != nil {
					file = path
				}
				return fmt.Sprintf("%s:%d imports %s, which lies outside the implementation's package, and the image holds that package, the generated packages and what its dependencies install; move the code into the package, or publish it as a package it depends on", filepath.ToSlash(file), escapes[0].Line, escapes[0].Specifier), nil
			}
		}
	}
	return "", nil
}

// planRustServer plans the entrypoint of the Rust server s of the stack
// (D57), or of its Rust job or worker (D65): the Rust API crate of each API
// it serves, with its Deps, as that API's own build writes it, its
// EnvConfig, and where each implementation lives, at the naming file's
// [implementation_paths] rust template, by the names its Cargo.toml gives
// it. It returns the APIs whose implementation is missing, which the
// caller scaffolds.
func (r run) planRustServer(stackName string, s *ir.ResolvedDeployable, cors map[string]bool, envSearch *servergen.EnvironmentSearchInput) (*servergen.RustServer, []*rustrestgen.APIOutput, error) {
	server, scaffolds, _, err := r.planRust(stackName, s, cors, nil, envSearch)
	return server, scaffolds, err
}

// planRust plans a Rust server's, job's, worker's, deriver's or, with app,
// app's entrypoint (planRustServer), returning beside it the scaffolds of
// the implementations it reads and the crate of the first API it serves.
func (r run) planRust(stackName string, s *ir.ResolvedDeployable, cors map[string]bool, app *servergen.AppInput, envSearch *servergen.EnvironmentSearchInput) (*servergen.RustServer, []*rustrestgen.APIOutput, *rustrestgen.APIOutput, error) {
	out := r.Options.OutputRoot
	in := servergen.RustInput{
		Stack:              stackName,
		Server:             s.Name,
		Dir:                servergen.ServerDir(out, stackName, s.Name),
		OutputRoot:         out,
		Naming:             r.Options.Naming,
		RepositoryRoot:     r.Options.Naming.BuildContext(r.Options.RepositoryRoot),
		ImplementationRoot: r.Options.RepositoryRoot,
		SDKDirs:            map[string]string{},
		DatabaseTypesDirs:  map[string]string{},
		EnvironmentSearch:  envSearch,
		Paths:              r.Options.Paths,
		Image:              r.imageInput(s),
	}
	if s.Job != nil {
		in.Job = &servergen.JobInput{Name: s.Job.Name}
	}
	if s.Worker != nil {
		in.Worker = &servergen.WorkerInput{Name: s.Worker.Name, GraceSeconds: s.Worker.GraceSeconds}
	}
	if s.Deriver != nil {
		in.Deriver = &servergen.DeriverInput{Name: s.Deriver.Name}
	}
	in.App = app
	var scaffolds []*rustrestgen.APIOutput
	var first *rustrestgen.APIOutput
	// The API whose router answers the server's POST /api/mcp (D81, D116).
	mcp := ""
	for _, ref := range s.Services {
		served, err := r.servedRun(stackName, s.Name, ref.Name)
		if err != nil {
			return nil, nil, nil, err
		}
		output, config, err := served.rustAPI()
		if err != nil {
			return nil, nil, nil, err
		}
		if output == nil {
			return nil, nil, nil, fmt.Errorf("stack %s: server %s serves %s, which declares no operations", stackName, s.Name, ref.Name)
		}
		if output.MCP != nil && s.Kind == ir.DeployableServer {
			if mcp != "" {
				return nil, nil, nil, fmt.Errorf("stack %s: server %s serves %s and %s, which both turn on outputs.api.mcp, and one server answers POST %s for one API; serve them from two servers, or turn mcp off in one (D81)", stackName, s.Name, mcp, ref.Name, tsrestgen.MCPPath)
			}
			mcp = ref.Name
		}
		if first == nil {
			first = output
		}
		routes, err := served.APIOutput()
		if err != nil {
			return nil, nil, nil, err
		}
		dir := r.Options.Naming.RustImplementationDir(r.Options.RepositoryRoot, ref.Name)
		exists, err := rustrestgen.ImplementationExists(dir)
		if err != nil {
			return nil, nil, nil, err
		}
		if !exists {
			scaffolds = append(scaffolds, output)
		} else {
			// The build no longer writes the implementation, whose
			// Cargo.toml predates what the API gained since, such as a
			// manual route its handlers answer with axum's types (D100). A
			// build with no runtime checkout to name a path to is refused
			// by the server's plan, below.
			if deps, err := rustrestgen.ImplementationDependencies(output, dir, APIDir(out, ref.Name), r.Options.Paths, r.Options.Naming); err == nil {
				r.warnCrateDependencies(fmt.Sprintf("stack %s: the implementation of %s", stackName, ref.Name), dir, deps, "its scaffold depends on now")
			}
			if s.Kind == ir.DeployableServer && len(output.ManualEndpoints) > 0 {
				if err := r.checkRustManualRoutes(stackName, output); err != nil {
					return nil, nil, nil, err
				}
			}
			if err := r.checkRustWiring(stackName, output); err != nil {
				return nil, nil, nil, err
			}
		}
		impl, err := servergen.ReadRustImplementation(r.Options.Naming, ref.Name, dir)
		if err != nil {
			return nil, nil, nil, err
		}
		in.APIs = append(in.APIs, servergen.RustAPIInput{
			Output:         output,
			Routes:         routes,
			Config:         config,
			Dir:            APIDir(out, ref.Name),
			Implementation: impl,
			CORS:           cors[ref.Name],
		})
		for _, call := range output.Deps.Calls {
			in.SDKDirs[call.Service] = SDKDir(out, LangRust, call.Service)
		}
	}
	if envSearch != nil && rustUsesEnvironmentSearch(s, in.APIs) {
		in.DatabaseTypesDirs[envSearch.Database] = TypesDir(out, LangRust, envSearch.Database)
		if s.Kind == ir.DeployableServer {
			for _, src := range envSearch.Sources {
				in.DatabaseTypesDirs[src] = TypesDir(out, LangRust, src)
			}
		}
	}
	server, err := servergen.PlanRust(in)
	if err != nil {
		return nil, nil, nil, err
	}
	return server, scaffolds, first, nil
}

func goUsesEnvironmentSearch(s *ir.ResolvedDeployable, apis []servergen.APIInput) bool {
	if s.Kind == ir.DeployableWorker {
		if len(apis) != 1 || apis[0].Output.Deps.Wiring == nil || !apis[0].Output.Deps.Wiring.SearchEnvironment {
			return false
		}
		for _, w := range apis[0].Output.Workers {
			if w.Name == s.Worker.Name && w.Runtime == apigen.RuntimeSearch {
				return true
			}
		}
		return false
	}
	return s.Kind == ir.DeployableServer && slices.ContainsFunc(apis, func(a servergen.APIInput) bool {
		return a.Output.Deps.Wiring != nil && a.Output.Deps.Wiring.SearchEnvironment
	})
}

func tsUsesEnvironmentSearch(s *ir.ResolvedDeployable, apis []servergen.TypeScriptAPIInput) bool {
	if s.Kind == ir.DeployableWorker {
		if len(apis) != 1 || !apis[0].Output.HasSearchEnvironment() {
			return false
		}
		for _, w := range apis[0].Output.Workers {
			if w.Name == s.Worker.Name && w.Runtime == tsrestgen.WorkerSearch {
				return true
			}
		}
		return false
	}
	return s.Kind == ir.DeployableServer && slices.ContainsFunc(apis, func(a servergen.TypeScriptAPIInput) bool {
		return a.Output.HasSearchEnvironment()
	})
}

func rustUsesEnvironmentSearch(s *ir.ResolvedDeployable, apis []servergen.RustAPIInput) bool {
	if s.Kind == ir.DeployableWorker {
		if len(apis) != 1 || apis[0].Output.Wiring() == nil || !apis[0].Output.Wiring().SearchEnvironment {
			return false
		}
		for _, w := range apis[0].Output.RuntimeWorkers {
			if w.Name == s.Worker.Name && w.Runtime == rustrestgen.RuntimeSearch {
				return true
			}
		}
		return false
	}
	return s.Kind == ir.DeployableServer && slices.ContainsFunc(apis, func(a servergen.RustAPIInput) bool {
		return a.Output.Wiring() != nil && a.Output.Wiring().SearchEnvironment
	})
}

// checkIdentityDescriptor refuses a TypeScript server of an API over the
// user model (D50) whose authDb generates no TypeScript types: main.ts
// builds the identity store from the identityDescriptor those types
// export, and the server's package depends on them.
func (r run) checkIdentityDescriptor(stackName, server string, output *tsrestgen.APIOutput) error {
	if output.Identity == nil || r.Options.DependencyConfig == nil {
		return nil
	}
	db := output.Identity.AuthDB
	cfg, ok := r.Options.DependencyConfig(db)
	if !ok {
		return nil
	}
	outputs, err := registry.ParseOutputs(cfg.Outputs, r.Registry)
	if err != nil {
		return fmt.Errorf("generator: schema config for %s: %w", db, err)
	}
	if !outputs.TypesEnabled(LangTypeScript) {
		return fmt.Errorf("stack %s: server %s serves %s, which authenticates with the identity runtime over %s, its authDb, whose TypeScript types export the identity descriptor the server's store reads, and %s generates none; enable outputs.types.%s in %s's config", stackName, server, output.SchemaName, db, db, LangTypeScript, db)
	}
	return nil
}

// stackFacts are what the entrypoints of a stack's servers, jobs and
// workers depend on across its environments, which no one environment
// says.
type stackFacts struct {
	// cloudSQL holds, by deployable, the DB services, sorted, that some
	// environment's sql edge connects it to with a Cloud SQL connector
	// configuration. The entrypoint of such a server links the Cloud SQL
	// connector, and no other does (docs/stack-model.md, section 8.1).
	cloudSQL map[string][]string

	// bundles holds the deployables some environment places on a platform
	// whose artifact is a bundle (D64), or runs in workerd on a managed host
	// (hostWorkerd): a TypeScript server's package then holds fetch.ts and
	// bundle.ts.
	bundles map[string]bool

	// bundleProviders holds, by deployable that has at least one bundle
	// environment, the runtime provider names bound across all bundle
	// environments, keyed by API service name (#608, #702).
	bundleProviders map[string]map[string][]string

	// environments are the stack's environments, resolved, in declaration
	// order: one that builds as one binary gets a crate of its own (D116;
	// embedded.go).
	environments []*ir.ResolvedEnvironment
}

// environmentFacts resolves every environment of the stack and reads its
// stackFacts. The stack generator runs first and resolves the same
// environments, so a build whose environment does not resolve stops at
// its error before this runs.
func environmentFacts(c registry.GenerateContext, st *ir.Stack, services []stack.Service) (stackFacts, error) {
	envs, err := stackgen.Resolve(c, st, services)
	if err != nil {
		return stackFacts{}, err
	}
	out := stackFacts{
		cloudSQL:        map[string][]string{},
		bundles:         map[string]bool{},
		bundleProviders: map[string]map[string][]string{},
		environments:    envs,
	}
	for _, env := range envs {
		edges := map[string]*ir.Edge{}
		for _, e := range env.Edges {
			edges[e.ID] = e
		}
		localWorkerd := env.Target == "local" && env.Values != nil && env.Values["runtime"] == "workerd"
		for _, d := range env.Deployables {
			wantsBundle := d.HasBundle() || hostWorkerd(d) || (localWorkerd && d.Language == APILanguageTypeScript && (d.Kind == ir.DeployableServer || d.Kind == ir.DeployableJob || d.Kind == ir.DeployableWorker))
			if wantsBundle {
				out.bundles[d.Name] = true
				byAPI := out.bundleProviders[d.Name]
				if byAPI == nil {
					byAPI = map[string][]string{}
					out.bundleProviders[d.Name] = byAPI
				}
				for _, p := range d.Providers {
					if !slices.Contains(byAPI[p.Service], p.Provider) {
						byAPI[p.Service] = append(byAPI[p.Service], p.Provider)
					}
				}
			}
			for _, b := range d.Bindings {
				e := edges[b.Edge]
				if b.Source != ir.BindingDerived || e == nil || e.Kind != ir.EdgeSQL || !derivesCloudSQL(b.Value) {
					continue
				}
				if !slices.Contains(out.cloudSQL[d.Name], e.Service.Name) {
					out.cloudSQL[d.Name] = append(out.cloudSQL[d.Name], e.Service.Name)
				}
			}
		}
	}
	for _, dbs := range out.cloudSQL {
		slices.Sort(dbs)
	}
	for _, byAPI := range out.bundleProviders {
		for _, names := range byAPI {
			slices.Sort(names)
		}
	}
	return out, nil
}

// hostWorkerd reports whether d is a TypeScript server a managed host runs
// in workerd (tailscale.host with runtime: "workerd"). Its artifact is the
// host's, not a bundle, but its deployer packs what the server's bundle.ts
// writes.
func hostWorkerd(d *ir.ResolvedDeployable) bool {
	return d.HasHost() && d.Host != nil && d.Host.Workerd != nil && d.Kind == ir.DeployableServer && d.Language == APILanguageTypeScript
}

// derivesCloudSQL reports whether a sql edge's derived value, an
// ir.DatabaseConnection in its JSON form, is a Cloud SQL connector
// configuration.
func derivesCloudSQL(value any) bool {
	data, err := json.Marshal(value)
	if err != nil {
		return false
	}
	var conn ir.DatabaseConnection
	return json.Unmarshal(data, &conn) == nil && conn.CloudSQL != nil
}

// servedAPI is the Go server output of the API service a server serves, as
// the API's own build prepares it.
func (r run) servedAPI(stackName, server, service string) (*apigen.APIOutput, error) {
	served, err := r.servedRun(stackName, server, service)
	if err != nil {
		return nil, err
	}
	output, err := served.goServerOutput()
	if err != nil {
		return nil, err
	}
	if output == nil {
		return nil, fmt.Errorf("stack %s: server %s serves %s, which declares no operations", stackName, server, service)
	}
	return output, nil
}

// servedRun is the run of the API service a server serves, as the API's
// own build makes it.
func (r run) servedRun(stackName, server, service string) (run, error) {
	schema, err := r.LoadDependency(service)
	if err != nil {
		return run{}, fmt.Errorf("stack %s: server %s serves %s: %w", stackName, server, service, err)
	}
	cfg, err := r.Options.LoadDependencyConfig(service)
	if err != nil {
		return run{}, fmt.Errorf("stack %s: server %s serves %s: %w", stackName, server, service, err)
	}
	outputs, err := registry.ParseOutputs(cfg.Outputs, r.Registry)
	if err != nil {
		return run{}, fmt.Errorf("schema config for %s: %w", service, err)
	}
	if !outputs.APIEnabled() {
		return run{}, fmt.Errorf("stack %s: server %s serves %s, whose config generates no API server; enable outputs.api in %s's config", stackName, server, service, service)
	}
	opts := r.Options
	opts.Stage = registry.StageAll
	served, _ := newRun(schema, cfg, outputs, opts, r.Registry)
	return served, nil
}

// implementation finds the implementation of service: its package at the
// naming file's [implementation_paths] go template under the repository
// root, and the module that holds it. When no go.mod at the package or
// above it, up to the repository root, holds it, newModule is true and the
// module is the one the scaffold writes into the package.
func (r run) implementation(service string) (impl servergen.Implementation, newModule bool, err error) {
	impl.Dir = r.Options.Naming.GoImplementationDir(r.Options.RepositoryRoot, service)
	module, moduleDir, found, err := servergen.FindModule(impl.Dir, r.Options.RepositoryRoot)
	if err != nil {
		return impl, false, fmt.Errorf("generator: the implementation of %s: %w", service, err)
	}
	if !found {
		module, moduleDir, newModule = servergen.ImplementationModulePath(r.Options.Naming, service), impl.Dir, true
	}
	impl.Module, impl.ModuleDir = module, moduleDir
	if impl.Import, err = servergen.ImportPath(module, moduleDir, impl.Dir); err != nil {
		return impl, false, err
	}
	return impl, newModule, nil
}

// goRuntimeModule gives a runtime module a Go server's build reads: at dir,
// the checkout its [paths] key names, or pinned to the release that
// generates the server, which the module proxy serves (releasePins).
func (r run) goRuntimeModule() func(module, dir string, direct bool) servergen.Module {
	pins := r.releasePins()
	return func(module, dir string, direct bool) servergen.Module {
		m := servergen.Module{Path: module, Dir: dir, Direct: direct}
		if version, ok := pins[module]; ok {
			m.Version, m.Pinned = version, true
		}
		return m
	}
}

// goServerModules lists the modules a Go API server's build reads, each
// with its directory: its own module, the types modules it reaches, the
// ORM of its database, the SDK of each API it calls, and the runtime
// modules, the rules module among them when its database's tables' fields
// are behaviors (D103). The API module and the packages its Deps imports are direct,
// and so are its database's Go types when it authenticates with the
// identity runtime, whose store a server's main.go builds from their
// descriptor; a job's, which builds none, reaches them through the ORM.
// A runtime module no [paths] key names a checkout of is pinned to the
// release that generates the server, which the module proxy serves
// (releasePins).
func (r run) goServerModules(o *apigen.APIOutput, job bool) []servergen.Module {
	out, paths, n := r.Options.OutputRoot, r.Options.Paths, r.Options.Naming
	runtimeModule := r.goRuntimeModule()
	scalar := runtimeModule(n.ScalarGoModule, paths.ScalarGo, false)
	if !scalar.Pinned {
		scalar.Version = "v1.0.0"
	}
	modules := []servergen.Module{
		{Path: o.ModulePath, Dir: APIDir(out, o.SchemaName), Direct: true},
		{Path: o.TypesModule, Dir: TypesDir(out, LangGo, o.SchemaName)},
	}
	if o.Auth.Identity && o.Deps.Database != "" {
		// main.go builds the identity store from the descriptor constant of
		// the database's Go types (D50).
		modules = append(modules, servergen.Module{Path: n.GoTypesModule(o.Deps.Database), Dir: TypesDir(out, LangGo, o.Deps.Database), Direct: !job})
	}
	for _, m := range o.IndirectModules {
		modules = append(modules, servergen.Module{Path: m, Dir: TypesDir(out, LangGo, path.Base(m))})
	}
	if o.Deps.Database != "" {
		modules = append(modules, servergen.Module{Path: o.Deps.ORMModule, Dir: ORMDir(out, o.Deps.Database), Direct: true})
	}
	if o.IsPublic && o.UpstreamSchema != "" {
		modules = append(modules, servergen.Module{Path: o.ORMModule, Dir: ORMDir(out, o.UpstreamSchema), Direct: true})
	}
	for _, call := range o.Deps.Calls {
		modules = append(modules, servergen.Module{Path: call.Module, Dir: SDKDir(out, LangGo, call.Service), Direct: true})
	}
	for _, m := range o.Deps.MemoryStores {
		// The implementation names the store's channels and keys with its
		// Go definitions, which reach the types modules of its payloads
		// and enums (D75).
		if m.Definitions == "" {
			continue
		}
		modules = append(modules, servergen.Module{Path: m.Definitions, Dir: TypesDir(out, LangGo, m.Service)})
		for _, t := range m.Modules {
			modules = append(modules, servergen.Module{Path: t, Dir: TypesDir(out, LangGo, path.Base(t))})
		}
	}
	modules = append(modules,
		runtimeModule(n.HTTPRuntimeGoModule, paths.HTTPRuntimeGo, true),
		runtimeModule(n.SchemaRuntimeGoModule, paths.SchemaRuntimeGo, false),
		runtimeModule(n.SchemaIRGoModule, paths.SchemaIR, false),
		scalar,
	)
	if (o.IsPublic && o.UpstreamVersionGraph) || o.Deps.VersionGraph {
		modules = append(modules, runtimeModule(n.VersionGraphGoModule, paths.VersionGraphGo, false))
	}
	if o.Deps.Rules {
		// The ORM of a database whose tables' fields are behaviors requires
		// the rules module, which links the behaviors' core (D103). A
		// deriver's main.go names its caller and its refusals (D146).
		modules = append(modules, runtimeModule(n.RulesGoModule, paths.RulesGo, o.HasDerivers()))
	}
	if o.Deps.Providers != nil {
		// The API package imports each runtime provider's Go module, which
		// the server replaces with its directory (D159, D184), or requires
		// at its version from the module proxy when the API's config lists
		// it by its module path.
		for _, m := range o.Deps.Providers.Modules {
			if m.Version != "" {
				modules = append(modules, servergen.Module{Path: m.Module, Version: m.Version})
				continue
			}
			modules = append(modules, servergen.Module{Path: m.Module, Dir: m.Dir})
		}
	}
	return modules
}
