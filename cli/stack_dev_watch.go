package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/buildplan"
	"github.com/parable-work/superschematic/internal/console"
	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	"github.com/parable-work/superschematic/internal/loader/verify"
	"github.com/parable-work/superschematic/internal/stack/local"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// `superschematic stack dev --watch` applies each edit to the environment
// it runs (docs/stack-model.md, section 8.3). It polls, as check --watch
// does (D72), what the environment is built from: the schema tree, and the
// sources of its processes, which the local provisioner names
// (local.Provisioner.Sources). Once an edit settles it
//
//   - checks the services the edited files belong to, as check --watch
//     does, and stops there when one has an error;
//   - generates those services, the ones that depend on them and the stack
//     again. An edit to an implementation alone generates nothing;
//   - has the provisioner build everything, migrate what the schemas
//     changed and restart the processes the edit changed
//     (local.Provisioner.Reload).
//
// Nothing an edit does ends the command: an error is printed, and the next
// edit tries again. A service whose build failed is generated again with
// the next edit, whatever that one touches.

// devReloader is what of the local provisioner stack dev --watch uses.
type devReloader interface {
	SetWatch(bool)
	Sources(req registry.ProvisionRequest, mirrors map[string]local.Mirror) ([]local.Source, error)
	Supervise(ctx context.Context, req registry.ProvisionRequest) (stop func())
	Reload(ctx context.Context, req registry.ProvisionRequest) (*local.Reloaded, error)
}

// defaultWatchInterval is how often a watch looks for edits.
const defaultWatchInterval = 200 * time.Millisecond

// errWatchRuns refuses --watch for an environment that runs as one process.
func errWatchRuns(what string) error {
	return fmt.Errorf("--watch: %s, which --watch does not restart; it runs the Go, Rust and Bun processes of an environment on the %s target. Run stack dev without --watch, and start it again after an edit", what, local.Target)
}

// checkWatchFlags refuses an --interval there is no watch for, or that
// never looks, and --watch with a runtime, named by a flag or the process's
// environment, that runs every TypeScript deployable as one process.
func checkWatchFlags(flags *stackDevFlags, runtime string) error {
	switch {
	case flags.intervalSet && !flags.watch:
		return fmt.Errorf("--interval %s: it is how often --watch looks for edits; give --watch too", flags.interval)
	case flags.watch && flags.interval <= 0:
		return fmt.Errorf("--interval %s: look for edits at some interval", flags.interval)
	case flags.watch && runtime == local.RuntimeWorkerd:
		return errWatchRuns("the " + local.RuntimeWorkerd + " runtime runs the environment's TypeScript as one process")
	}
	return nil
}

// checkWatchEnvironment refuses --watch over an environment that runs as
// one process.
func checkWatchEnvironment(env *ir.ResolvedEnvironment, runtime string) error {
	switch {
	case env.IsBinary():
		return errWatchRuns("environment " + env.Environment + " builds as one binary")
	case env.Target == workerdTargetName:
		return errWatchRuns("environment " + env.Environment + " is on the " + workerdTargetName + " target, which runs as one process")
	case runtime == local.RuntimeWorkerd:
		return errWatchRuns("environment " + env.Environment + " runs its TypeScript in the " + local.RuntimeWorkerd + " runtime, as one process")
	}
	return nil
}

// stackWatch is one stack dev --watch.
type stackWatch struct {
	cmd     *cobra.Command
	app     *app
	flags   *stackDevFlags
	out     io.Writer
	project *stackProject

	// prov is the provisioner the environment was started with. Each
	// opened project registers one of its own, which knows none of the
	// environment's processes.
	prov devReloader

	// req is the environment as the last build resolved it, which the
	// next Reload applies and the command's end stops, and hosted its
	// databases' schemas.
	req    registry.ProvisionRequest
	hosted map[string]console.Service

	// shown has the console serve what runs.
	shown func()

	// checker checks the whole services root. It ran once before the
	// first build, since it knows the edges only a load finds, such as the
	// servers a stack names, once it loaded every service.
	checker *checker

	// seen is the files as of the last edit, which the environment runs or
	// which failed to.
	seen watchedFiles

	// began is when the build that wrote the output root last began.
	began time.Time

	// sources are what the environment's processes are built from.
	sources []local.Source

	// dirty are the services to check and generate with the next edit,
	// and full whether every one is, with the project opened again: a
	// config or the naming file changed, or a service came or went.
	// generated are the services generated since stack dev started.
	dirty     map[string]bool
	full      bool
	generated map[string]bool

	// walk is how long the last look at the files took.
	walk time.Duration
}

// watchedFiles are the files a look found, stamped: the schema tree's,
// whose edit is checked and generated, and those of the sources, whose
// edit is built.
type watchedFiles struct {
	schemas, sources map[string]fileStamp
}

func (f watchedFiles) equal(other watchedFiles) bool {
	return maps.Equal(f.schemas, other.schemas) && maps.Equal(f.sources, other.sources)
}

// editedSince reports whether an edit made the files f of the ones before.
func (f watchedFiles) editedSince(before watchedFiles) bool {
	return len(changedFiles(before.schemas, f.schemas)) > 0 || len(changedFiles(before.sources, f.sources)) > 0
}

// newStackWatch begins the watch of project, whose first build is yet to
// run: it checks every service, and what the check finds is the build's to
// report. The edits it looks for are those saved since the project began to
// open, which read the naming file and the configs, or may have: the check
// and the first build go by what it read.
func newStackWatch(cmd *cobra.Command, a *app, project *stackProject, flags *stackDevFlags) (*stackWatch, error) {
	c, err := newChecker(a, flags.namingPath, project.servicesRoot)
	if err != nil {
		return nil, err
	}
	c.ctx, c.ofStack = cmd.Context(), true
	c.runSettled(nil)
	// Some generated files name the time of their build. One time for
	// every build of the watch leaves a file an edit does not change as it
	// is, and so the processes that run it.
	project.clock = codegen.FixedClock(codegen.DefaultClock()())
	w := &stackWatch{cmd: cmd, app: a, flags: flags, project: project, checker: c, dirty: map[string]bool{}, generated: map[string]bool{}, shown: func() {}}
	w.seen.schemas = maps.Clone(project.files)
	w.follow()
	w.began = time.Now()
	return w, nil
}

// follow adds to the files seen the ones only the project and its check name:
// the manifests of what the build scaffolds, the behaviors, the providers and
// the files of imports. One modified since the project began to open stays
// out, and the next look takes it for an edit, but for a manifest, which the
// build reads when it runs.
func (w *stackWatch) follow() {
	manifests := w.checker.scaffoldManifests()
	schemas := stampSchemas(w.project.schemasRoot, w.project.servicesRoot, w.flags.namingPath)
	for path, stamp := range w.schemaFiles() {
		if _, ok := schemas[path]; ok {
			continue // the project stamped it as it opened, or it is an edit
		}
		if _, ok := w.seen.schemas[path]; !ok && (manifests[path] != nil || !stamp.modified.After(w.project.opened)) {
			w.seen.schemas[path] = stamp
		}
	}
}

// start has the watch follow the environment of req, which the first build
// resolved and prov is yet to start: it finds and stamps the sources. It
// prints to out.
func (w *stackWatch) start(prov registry.Provisioner, req registry.ProvisionRequest, hosted map[string]console.Service, out io.Writer) error {
	reloader, ok := prov.(devReloader)
	if !ok {
		return fmt.Errorf("--watch: provisioner %s applies no edit to an environment it runs", req.Environment.Provisioner)
	}
	reloader.SetWatch(true)
	w.prov, w.req, w.hosted, w.out = reloader, req, hosted, out
	if err := w.absorb(); err != nil {
		return err
	}
	for _, name := range w.reach() {
		w.generated[name] = true
	}
	return nil
}

// run applies each edit until ctx ends.
func (w *stackWatch) run(ctx context.Context) {
	stopJobs := w.prov.Supervise(ctx, w.req)
	defer stopJobs()
	w.cmd.SetContext(ctx)
	w.checker.ctx = ctx
	w.printf("\nWatching %s and the code the environment runs for edits\n", diagnosticPath(w.checker.servicesRoot))
	last := w.seen
	for {
		// A look at a large module may take longer than the interval.
		select {
		case <-ctx.Done():
			return
		case <-time.After(max(w.flags.interval, w.walk)):
		}
		last = w.poll(ctx, last)
	}
}

// poll looks at the files, applies the edit they hold once it is over, and
// returns what it found; last is what the look before found. An edit is over
// once two looks find the same files: an editor that saves many, or a branch
// being checked out, is one edit.
func (w *stackWatch) poll(ctx context.Context, last watchedFiles) watchedFiles {
	now := w.look()
	if now.equal(last) {
		if now.editedSince(w.seen) {
			w.round(ctx, now)
		} else {
			w.seen = now // with the re-exports a build added
		}
	}
	return now
}

func (w *stackWatch) printf(format string, args ...any) {
	_, _ = fmt.Fprintf(w.out, format, args...)
}

func (w *stackWatch) look() watchedFiles {
	start := time.Now()
	defer func() { w.walk = time.Since(start) }()
	return watchedFiles{schemas: w.schemaFiles(), sources: w.sourceFiles()}
}

// schemaFiles stamps the files whose edit changes what the build
// generates: what check --watch reads, the files of the stack's imports
// among them, the project's behaviors, and the manifest of each package that
// provides a runtime.
func (w *stackWatch) schemaFiles() map[string]fileStamp {
	files := w.checker.snapshot()
	if dir := w.project.names.BehaviorsDir(); dir != "" {
		_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if entry.IsDir() {
				if path != dir && (strings.HasPrefix(entry.Name(), ".") || entry.Name() == "node_modules") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasPrefix(entry.Name(), ".") {
				stampFile(files, path)
			}
			return nil
		})
	}
	for _, dir := range workspaceProviderDirs(w.project.services) {
		stampFile(files, filepath.Join(dir, tsutil.ManifestFile))
	}
	return files
}

// sourceFiles stamps the files of the sources, and the environment's
// secrets, which its processes get as they start.
func (w *stackWatch) sourceFiles() map[string]fileStamp {
	files := map[string]fileStamp{}
	for _, src := range w.sources {
		src.Files(func(path string, info fs.FileInfo) {
			files[path] = fileStamp{modified: info.ModTime(), size: info.Size()}
		})
	}
	if info, err := os.Stat(w.secretsPath()); err == nil {
		files[w.secretsPath()] = fileStamp{modified: info.ModTime(), size: info.Size()}
	}
	return files
}

func (w *stackWatch) secretsPath() string {
	return filepath.Join(local.StateDir(w.project.schemasRoot, w.req.Environment.Stack, w.req.Environment.Environment), local.SecretsFile)
}

// copied reports whether the copy of the source holds the file at path as
// it is.
func copied(src local.Source, path string) bool {
	rel, err := filepath.Rel(src.Dir, path)
	if err != nil {
		return false
	}
	own, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	other, err := os.ReadFile(filepath.Join(src.CopiedTo, rel))
	return err == nil && bytes.Equal(own, other)
}

// mirrors names the directory outside the output root each mirror under it
// is a copy of, with the service whose build copies it (D65, D78).
func (w *stackWatch) mirrors() map[string]local.Mirror {
	out := map[string]local.Mirror{}
	repoRoot, names, outputRoot, stackName := filepath.Dir(w.project.schemasRoot), w.project.names, w.project.outputRoot, w.project.stack.Name
	for _, service := range w.project.services {
		switch service.Config.Kind {
		case ir.SchemaKindSite:
			out[servergen.MirrorDir(outputRoot, service.Name)] = local.Mirror{Dir: names.SiteImplementationDir(repoRoot, service.Name), Service: service.Name}
		case ir.SchemaKindAPI:
			outputs, err := registry.ParseOutputs(service.Config.Outputs, w.project.reg)
			if err != nil || !outputs.APIEnabled() {
				continue
			}
			implementation, app := names.TypeScriptImplementationDir, names.TypeScriptAppDir
			switch outputs.API.Language {
			case registry.APILanguageTypeScript:
			case registry.APILanguageRust:
				implementation, app = names.RustImplementationDir, names.RustAppDir
			default:
				continue // Go builds the implementation where it is
			}
			out[servergen.MirrorDir(outputRoot, service.Name)] = local.Mirror{Dir: implementation(repoRoot, service.Name), Service: stackName}
			for _, d := range w.req.Environment.Deployables {
				if d.Kind == ir.DeployableApp && d.App != nil && d.App.API == service.Name {
					out[servergen.AppMirrorDir(outputRoot, service.Name, d.App.Name)] = local.Mirror{Dir: app(repoRoot, service.Name, d.App.Name), Service: stackName}
				}
			}
		}
	}
	return out
}

// reach returns the services the stack's build builds, or nil when the
// stack service did not load.
func (w *stackWatch) reach() []string {
	schema := w.checker.schemas[w.project.stack.Name]
	if schema == nil {
		return nil
	}
	closure, err := w.project.closure(schema)
	if err != nil {
		return nil
	}
	names := make([]string, len(closure))
	for i, service := range closure {
		names[i] = service.Name
	}
	return names
}

// errNotApplied is the error of an edit whose findings are printed.
var errNotApplied = errors.New("the check found errors")

// round applies the edit now holds, and prints what it did in one line.
func (w *stackWatch) round(ctx context.Context, now watchedFiles) {
	start := time.Now()
	schemas, sources := changedFiles(w.seen.schemas, now.schemas), changedFiles(w.seen.sources, now.sources)
	w.seen = now
	files := slices.Concat(schemas, sources)
	slices.Sort(files)
	files = slices.Compact(files)
	for i, file := range files {
		files[i] = diagnosticPath(file)
	}

	if len(schemas) > 0 {
		if services := w.checker.servicesOf(schemas); services == nil {
			w.full = true
		} else {
			for _, name := range services {
				w.dirty[name] = true
			}
		}
	}
	for _, file := range sources {
		for _, src := range w.sources {
			if src.CopiedBy != "" && strings.HasPrefix(file, src.Dir+string(filepath.Separator)) {
				w.dirty[src.CopiedBy] = true
			}
		}
	}

	changed := fmt.Sprintf("%s changed: %s", start.Format("15:04:05"), listSome(files))
	took := func() string { return fmt.Sprintf("(%.1fs)", time.Since(start).Seconds()) }
	did := &local.Reloaded{}
	reached, err := w.generate(ctx)
	if err == nil {
		if !reached && len(sources) == 0 {
			return // no service of this stack
		}
		did, err = w.prov.Reload(ctx, w.req)
	}
	if ctx.Err() != nil {
		return // the command's end says so
	}
	var held *local.HeldError
	var stopped *local.MigrationError
	switch {
	case errors.As(err, &held):
		for _, h := range held.Hazards {
			w.printf("%s: %s: %s\n", h.Service, h.ID, h.Reason)
		}
		w.printf("%s; held: %s %s\n", changed, describeHeld(held), took())
		return
	case errors.As(err, &stopped):
		w.printf("Error: %v\n", err)
		if did.Changed() {
			w.shown()
			changed += "; migrated " + strings.Join(did.Migrated, ", ")
		}
		w.printf("%s; not applied: %s %s\n", changed, describeStopped(stopped), took())
		return
	case err != nil && !errors.Is(err, errNotApplied):
		w.printf("Error: %v\n", err)
	}
	if did.Changed() || err == nil {
		w.shown()
		w.printf("%s; %s %s\n", changed, describeReloaded(did), took())
		return
	}
	w.printf("%s; not applied: the environment runs on as it was %s\n", changed, took())
}

// listSome lists the first names of a long list, and counts the rest.
func listSome(names []string) string {
	const most = 5
	if len(names) <= most {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:most], ", "), len(names)-most)
}

// describeHeld says why an edit's migration is held, and how to go on.
func describeHeld(held *local.HeldError) string {
	deletes := false
	var tables []string
	for _, h := range held.Hazards {
		if h.Table == "" {
			deletes = true
		} else if !slices.Contains(tables, h.Table) {
			tables = append(tables, h.Table)
		}
	}
	if len(tables) == 0 {
		return "this edit's migration deletes data. Restart stack dev to apply it, or undo the edit."
	}
	why := "rows of " + strings.Join(tables, ", ") + " may refuse this edit's migration"
	if deletes {
		why = "this edit's migration deletes data, and rows of " + strings.Join(tables, ", ") + " may refuse it"
	}
	return why + ". Change or undo the edit, or restart stack dev, which tries the migration and does not start if a row refuses it."
}

// describeStopped says what a migration that did not apply left of its
// database, and how to go on.
func describeStopped(stopped *local.MigrationError) string {
	switch stopped.Left {
	case local.LeftNothing:
		return fmt.Sprintf("the migration of %s changed nothing, and every process runs on as it was. Change or undo the edit, or put right what stopped it and save again.", stopped.Service)
	case local.LeftExpanded:
		return fmt.Sprintf("the migration of %s added what its edit adds and stopped before it removed anything; every process runs on as it was. Put right what stopped it and save again, or save another edit, which takes its place.", stopped.Service)
	}
	line := fmt.Sprintf("the migration of %s began and did not finish, so its database holds part of that edit; every process runs on as it was. Put right in the database what stopped it and save that edit again as it was: no other edit to its schema applies before, nor does that one with its SQL corrected. Or start over without the environment's data (stack dev --remove-data).", stopped.Service)
	if stopped.Left == local.LeftExpanding {
		line += " With the edit undone, edits that leave its schema alone apply."
	}
	return line
}

// describeReloaded says what a reload did.
func describeReloaded(did *local.Reloaded) string {
	var parts []string
	for _, part := range []struct {
		did   string
		names []string
	}{
		{"migrated", did.Migrated},
		{"started", did.Started},
		{"restarted", did.Restarted},
		{"stopped", did.Stopped},
		{"did not start", did.Failed},
		{"replaced job", did.Jobs},
	} {
		if len(part.names) > 0 {
			parts = append(parts, part.did+" "+strings.Join(part.names, ", "))
		}
	}
	if did.Kept > 0 || len(parts) == 0 {
		parts = append(parts, fmt.Sprintf("kept %d", did.Kept))
	}
	return strings.Join(parts, "; ")
}

// generate checks the services the edit changed and generates them again
// with the ones that depend on them and the stack, then reads the
// environment the stack's build resolved. It reports whether any of them
// was the stack's; an edit to an implementation the build does not copy
// leaves nothing to generate. An error leaves the services to the next
// edit.
func (w *stackWatch) generate(ctx context.Context) (bool, error) {
	if !w.full && len(w.dirty) == 0 {
		return false, nil
	}
	changed := slices.Sorted(maps.Keys(w.dirty))
	if w.full {
		changed = nil
	}
	followed := w.checker.imports
	report := w.checker.runSettled(changed)
	w.checker.followImports(w.seen.schemas, followed)
	followIndexes(w.seen.schemas)
	if w.full {
		if err := w.reopen(); err != nil {
			if report.Errors > 0 {
				// A config or a naming file that does not load is a finding.
				return true, w.refuse(report)
			}
			return true, err
		}
	}
	reach := w.reach()
	if findings := findingsOf(report, reach); findings.Errors > 0 {
		return true, w.refuse(findings)
	}
	if reach == nil {
		return true, fmt.Errorf("stack %s did not load", w.project.stack.Name)
	}

	// What to generate: what depends on an edited service, and what the
	// stack did not reach before.
	build := map[string]bool{}
	for _, service := range buildplan.Dependents(w.project.services, slices.Collect(maps.Keys(w.dirty)), w.checker.referencesOf) {
		build[service.Name] = true
	}
	var closure []buildplan.Service
	for _, service := range w.project.services {
		if service.Name != w.project.stack.Name && slices.Contains(reach, service.Name) && (w.full || build[service.Name] || !w.generated[service.Name]) {
			closure = append(closure, service)
		}
	}
	for name := range w.generated {
		if !slices.Contains(reach, name) {
			delete(w.generated, name) // an edit to it is not followed
		}
	}
	if !w.full && len(closure) == 0 && !build[w.project.stack.Name] {
		w.dirty = map[string]bool{}
		return false, nil
	}
	w.began = time.Now()
	// A version loads each service once, so an edit needs one of its own.
	version, err := w.project.openVersion()
	if err != nil {
		return true, err
	}
	defer version.close()
	if err := w.project.buildServices(w.cmd, version, append(closure, w.project.stack), false); err != nil {
		return true, err
	}
	if err := w.resolve(ctx, version); err != nil {
		return true, err
	}
	for _, service := range closure {
		w.generated[service.Name] = true
	}
	w.dirty, w.full = map[string]bool{}, false
	if err := w.absorb(); err != nil {
		// The build of the manifest that does not read says why.
		w.printf("watch: %v; the directories watched are as they were\n", err)
	}
	return true, nil
}

// refuse prints the findings of a check that stops an edit.
func (w *stackWatch) refuse(report checkReport) error {
	if err := writeCheckReport(w.out, report, false, true); err != nil {
		return err
	}
	return errNotApplied
}

// reopen opens the project again, after an edit to its naming file or to a
// service's config.
func (w *stackWatch) reopen() error {
	project, err := openStackProject(w.cmd, w.app, w.project.dir, w.flags.out, w.flags.namingPath)
	if err != nil {
		return err
	}
	if project.stack.Name != w.project.stack.Name {
		return fmt.Errorf("stack %s is now named %s; start stack dev again to run it", w.project.stack.Name, project.stack.Name)
	}
	codegen, err := resolveStackDevRustCodegen(w.flags.rustCodegen, os.Getenv(local.RustCodegenEnv), project.names.Rust)
	if err != nil {
		return err
	}
	if s, ok := w.prov.(rustCodegenSetter); ok {
		s.SetRustCodegen(codegen)
	}
	project.clock = w.project.clock
	w.project = project
	w.follow()
	return nil
}

// findingsOf is report with the services of reach, and their findings,
// alone; every one when reach is nil, since what the stack reaches is not
// known.
func findingsOf(report checkReport, reach []string) checkReport {
	if reach == nil {
		return report
	}
	out := report
	out.Errors, out.Warnings = 0, 0
	out.Checked, out.Services, out.Diagnostics = nil, nil, nil
	for _, name := range report.Checked {
		if slices.Contains(reach, name) {
			out.Checked = append(out.Checked, name)
		}
	}
	for _, service := range report.Services {
		if slices.Contains(reach, service.Name) {
			out.Services = append(out.Services, service)
		}
	}
	for _, d := range report.Diagnostics {
		if d.Service != "" && !slices.Contains(reach, d.Service) {
			continue
		}
		out.Diagnostics = append(out.Diagnostics, d)
		if d.Severity == string(verify.SeverityError) {
			out.Errors++
		} else {
			out.Warnings++
		}
	}
	out.OK = out.Errors == 0
	return out
}

// resolve reads the environment the stack's build of version resolved, and
// has the next reload apply it.
func (w *stackWatch) resolve(ctx context.Context, version *schemaVersion) error {
	last := w.req.Environment
	env, err := w.project.environment(last.Environment)
	if err != nil {
		return fmt.Errorf("%w; start stack dev again to run another", err)
	}
	runtime, err := resolveStackDevRuntime(w.flags.runtime, os.Getenv(local.RuntimeEnv), env)
	if err != nil {
		return err
	}
	if env.Target != last.Target || env.Provisioner != last.Provisioner || env.IsBinary() || runtime == local.RuntimeWorkerd {
		return fmt.Errorf("environment %s no longer runs as processes on the %s target; start stack dev again to run it", last.Environment, local.Target)
	}
	hosted, err := version.writeModels(env, w.req.Dir)
	if err != nil {
		return err
	}
	if w.full || w.req.BuildEnv == nil {
		if w.req.BuildEnv, err = releaseBuildEnv(ctx, w.project.names, env, w.out); err != nil {
			return err
		}
	}
	w.req.Environment, w.hosted = env, hosted
	return nil
}

// absorb finds the sources of the environment the last build wrote, and
// stamps what that build read and wrote: the sources, a projection's lock,
// and the manifest of an implementation it scaffolded. A schema file edited
// while it ran keeps its stamp of before, so the next look finds the edit;
// so does a source the build copies, unless the copy holds the edit.
func (w *stackWatch) absorb() error {
	sources, err := w.prov.Sources(w.req, w.mirrors())
	if err == nil {
		w.sources = sources
	}
	manifests := w.checker.scaffoldManifests()
	for path, stamp := range w.schemaFiles() {
		_, had := w.seen.schemas[path]
		if filepath.Base(path) == generator.ProjectionsLockFile || !had && manifests[path] != nil {
			w.seen.schemas[path] = stamp
		}
	}
	w.seen.sources = w.sourceFiles()
	for _, src := range w.sources {
		if src.CopiedBy == "" {
			continue
		}
		src.Files(func(path string, info fs.FileInfo) {
			if info.ModTime().After(w.began) && manifests[path] == nil && !copied(src, path) {
				delete(w.seen.sources, path)
			}
		})
	}
	return err
}
