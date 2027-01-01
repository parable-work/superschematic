package local

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Applying an edit to an environment that runs: stack dev --watch
// (docs/stack-model.md, section 8.3). Reload brings the environment a
// Provisioner with Watch applied to the one the last build resolved, and
// restarts the processes the edit changed alone. What an edit changed is
// read from what each process runs, not traced from the edited file: a
// process keeps the fingerprint of its command, its environment and its
// code, a Go or Rust binary's bytes or the files of the TypeScript packages
// it runs, and one whose fingerprint is as it was keeps running.
//
// Everything is built, and every migration planned, before anything stops,
// so an edit that does not compile leaves the environment as it runs. The
// database changes before its servers restart, so for a moment a server
// of the previous version may run on the new schema and fail a request.
//
// A TypeScript process reads its modules from the output root and the
// implementation's package as it starts, with no build of its own: one an
// edit breaks fails as it starts, and is down until the next edit starts
// it. A TypeScript job reads them at each run.

// watchedEnvironment is what Watch keeps of an environment.
type watchedEnvironment struct {
	// infrastructure is the digest of the program's containers, databases,
	// buckets and key pairs the infrastructure steps last applied.
	infrastructure string

	// models is the hash of the model each database is at, by its node.
	models map[string]string

	// applied holds every container, SQLite file and directory the
	// environment had since the first step, so Destroy stops and Purge
	// removes the ones an edit dropped from the stack.
	applied Program

	// supervise is the context the jobs run under (Supervise), nil while
	// none run; jobs are the ones that do, by their node.
	supervise context.Context
	jobs      map[string]*supervisedJob
}

// supervisedJob is a job's schedule while it runs.
type supervisedJob struct {
	stop context.CancelFunc
	done chan struct{}
}

// SetWatch sets Watch, for the command that runs the provisioner.
func (p *Provisioner) SetWatch(watch bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Watch = watch
}

// watchedOf returns what Watch keeps of the environment k names. The
// caller holds p.mu.
func (p *Provisioner) watchedOf(k string) *watchedEnvironment {
	if p.watched == nil {
		p.watched = map[string]*watchedEnvironment{}
	}
	w := p.watched[k]
	if w == nil {
		w = &watchedEnvironment{models: map[string]string{}, jobs: map[string]*supervisedJob{}}
		p.watched[k] = w
	}
	return w
}

// noteApplied keeps what of prog outlives its processes, with Watch.
func (p *Provisioner) noteApplied(req registry.ProvisionRequest, prog *Program) {
	if !p.Watch {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.watchedOf(key(req.Environment))
	w.applied = *withNodesOf(&w.applied, prog)
	w.infrastructure = infrastructureDigest(prog)
}

// withDropped is prog with the containers, SQLite files and directories
// the environment had before an edit dropped them.
func (p *Provisioner) withDropped(req registry.ProvisionRequest, prog *Program) *Program {
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.watched[key(req.Environment)]
	if w == nil {
		return prog
	}
	return withNodesOf(prog, &w.applied)
}

// withNodesOf is prog with each container, SQLite file and directory of
// other it does not hold.
func withNodesOf(prog, other *Program) *Program {
	out := *prog
	for _, c := range other.Containers {
		if !slices.ContainsFunc(out.Containers, func(have *Container) bool { return have.Name == c.Name }) {
			out.Containers = append(slices.Clone(out.Containers), c)
		}
	}
	for _, db := range other.SQLiteDatabases {
		if !slices.ContainsFunc(out.SQLiteDatabases, func(have *SQLiteDatabase) bool { return have.File == db.File }) {
			out.SQLiteDatabases = append(slices.Clone(out.SQLiteDatabases), db)
		}
	}
	for _, d := range other.Directories {
		if !slices.ContainsFunc(out.Directories, func(have *Directory) bool { return have.Dir == d.Dir }) {
			out.Directories = append(slices.Clone(out.Directories), d)
		}
	}
	return &out
}

// infrastructureDigest is a digest of what the infrastructure steps apply.
func infrastructureDigest(prog *Program) string {
	data, err := json.Marshal([]any{prog.Containers, prog.Databases, prog.SQLiteDatabases, prog.Buckets, prog.Directories, prog.KeyPairs})
	if err != nil {
		return ""
	}
	return digestOf(string(data))
}

func digestOf(parts ...string) string {
	h := sha256.New()
	for _, part := range parts {
		_, _ = fmt.Fprintf(h, "%d:%s\n", len(part), part)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// noteMigrated keeps the model the migration left its database at.
func (p *Provisioner) noteMigrated(req registry.ProvisionRequest, planned *plannedMigration) {
	if !p.Watch {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.watchedOf(key(req.Environment)).models[planned.migration.Resource] = planned.toHash
}

// forgetMigrated has the next Reload ask the database of m where it is.
func (p *Provisioner) forgetMigrated(req registry.ProvisionRequest, m *Migration) {
	if !p.Watch {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.watchedOf(key(req.Environment)).models, m.Resource)
}

// serverIsReady keeps that the server was ready and, with Watch, says so
// when it exits by itself.
func (p *Provisioner) serverIsReady(k string, s *Server) {
	rs := p.find(k, s.ID)
	if rs == nil {
		return
	}
	p.mu.Lock()
	rs.ready = true
	p.mu.Unlock()
	if p.Watch {
		go p.reportExit(rs.proc, rs.output, func() bool { return rs.stopping }, rs.server.what()+" "+rs.server.Deployable)
	}
}

// devServerAnswers is serverIsReady of a site's dev server.
func (p *Provisioner) devServerAnswers(rs *runningSite) {
	if p.Watch {
		go p.reportExit(rs.proc, rs.output, func() bool { return rs.stopping }, "site "+rs.site.Deployable+"'s dev server")
	}
}

// reportExit waits until proc exits and says so, unless the provisioner
// stops it: with Watch an exit leaves the rest of the environment running.
func (p *Provisioner) reportExit(proc Process, output []*prefixWriter, stopping func() bool, what string) {
	<-proc.Done()
	p.mu.Lock()
	stopped := stopping()
	p.mu.Unlock()
	if stopped {
		return
	}
	for _, w := range output {
		w.Flush()
	}
	p.printf("%s exited: %s; the next edit starts it again", what, exitReason(proc.Err()))
}

// serverFingerprint is a digest of what a built server runs: its command,
// its environment and its code.
func (p *Provisioner) serverFingerprint(req registry.ProvisionRequest, b builtServer) (string, error) {
	return fingerprint(req, b.server.Language, b.cmd, b.staged)
}

// jobFingerprint is serverFingerprint of a built job.
func (p *Provisioner) jobFingerprint(req registry.ProvisionRequest, b *builtJob) (string, error) {
	return fingerprint(req, b.job.Language, Command{Path: b.binary, Args: b.args, Dir: b.module, Env: b.env}, "")
}

// fingerprint is a digest of cmd and of the code it runs: the binary's
// bytes, or the files of the packages a TypeScript entrypoint runs. A
// Topcoat app's code is its binary and its asset bundle: the directory it
// runs from, or staged, where the next one waits.
func fingerprint(req registry.ProvisionRequest, language string, cmd Command, staged string) (string, error) {
	var code string
	var err error
	switch {
	case language == LanguageTypeScript:
		code, err = digestPackages(req.OutputRoot, cmd.Dir)
	case staged != "" || isBundled(req, cmd.Path):
		dir := staged
		if dir == "" {
			dir = filepath.Dir(cmd.Path)
		}
		code, err = digestDirectory(dir)
	default:
		h := sha256.New()
		err = digestFile(h, "binary", cmd.Path)
		code = hex.EncodeToString(h.Sum(nil))
	}
	if err != nil {
		return "", fmt.Errorf("local: read what %s runs: %w", cmd.Dir, err)
	}
	return digestOf(append(append([]string{code, cmd.Path, cmd.Dir}, cmd.Args...), cmd.Env...)...), nil
}

// isBundled reports whether binary is a Topcoat app's, which runs from a
// directory of its own under AppsDir.
func isBundled(req registry.ProvisionRequest, binary string) bool {
	apps, err := filepath.Abs(filepath.Join(req.Dir, AppsDir))
	return err == nil && within(apps, binary)
}

// digestDirectory is a digest of every file under dir, by its path there.
func digestDirectory(dir string) (string, error) {
	h := sha256.New()
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		return digestFile(h, filepath.ToSlash(rel), path)
	})
	return hex.EncodeToString(h.Sum(nil)), err
}

// siteFingerprint is a digest of what a site serves, its package at dir:
// its node, and for a site that is built, the code of its package and of
// the packages it is built with. A dev server reads its code itself.
func (p *Provisioner) siteFingerprint(req registry.ProvisionRequest, s *Site, dir string) (string, error) {
	node, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	if p.runsDevServer(s) {
		return digestOf("dev server", string(node), dir), nil
	}
	code, err := digestPackages(req.OutputRoot, dir, filepath.Join(dir, filepath.FromSlash(s.Output)))
	if err != nil {
		return "", fmt.Errorf("local: read the package of site %s: %w", s.Deployable, err)
	}
	return digestOf("build", string(node), dir, code), nil
}

// pinnedDir is the directory, under the program directory, that holds the
// binary each Go and Rust job runs, with Watch: the one its last
// successful Reload built, so a schedule runs the version the servers do
// while a later build fails.
const pinnedDir = "pinned"

// pinJob has the job run from a copy of its binary no build writes over.
func (p *Provisioner) pinJob(req registry.ProvisionRequest, b *builtJob) error {
	if b.job.Language == LanguageTypeScript {
		return nil // it runs from its source
	}
	if _, err := os.Stat(b.binary); errors.Is(err, os.ErrNotExist) {
		return nil // the run says it is not there
	}
	dir, err := filepath.Abs(filepath.Join(req.Dir, pinnedDir, b.job.Deployable, short(b.fingerprint)))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("local: job %s: %w", b.job.Deployable, err)
	}
	b.pinned = filepath.Join(dir, filepath.Base(b.binary))
	if err := placeBinary(b.binary, b.pinned); err != nil {
		return fmt.Errorf("local: job %s: %w", b.job.Deployable, err)
	}
	b.binary = b.pinned
	return nil
}

// servedDir is the directory, under the program directory, that holds the
// files each built site serves, with Watch: a copy of what its build wrote,
// by the site's fingerprint, which no later build writes over. So an edit
// that is held or fails once the site is built changes no page, and one
// undone has its site as it was.
const servedDir = "sites"

func siteCopy(req registry.ProvisionRequest, s *Site, fingerprint string) (string, error) {
	return filepath.Abs(filepath.Join(req.Dir, servedDir, s.Deployable, short(fingerprint)))
}

// copySite copies what the site's build wrote at root, and returns the
// copy. One there is whole.
func copySite(req registry.ProvisionRequest, s *Site, root, fingerprint string) (string, error) {
	dir, err := siteCopy(req, s, fingerprint)
	if err != nil {
		return "", err
	}
	partial := dir + ".partial"
	err = errors.Join(os.RemoveAll(partial), os.RemoveAll(dir))
	if err == nil {
		err = os.CopyFS(partial, os.DirFS(root))
	}
	if err == nil {
		err = os.Rename(partial, dir)
	}
	if err != nil {
		return "", fmt.Errorf("local: site %s: copy its build: %w", s.Deployable, err)
	}
	return dir, nil
}

// stageSite returns the copy of the site's build that fingerprint names,
// which it builds unless a Reload before this one did.
func (p *Provisioner) stageSite(ctx context.Context, req registry.ProvisionRequest, s *Site, dir, bun, fingerprint string) (string, error) {
	staged, err := siteCopy(req, s, fingerprint)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(staged); err == nil {
		return staged, nil
	}
	root, err := p.buildSite(ctx, s, dir, bun)
	if err != nil {
		return "", err
	}
	return copySite(req, s, root, fingerprint)
}

// pruneSites removes each copy of a site's build that the environment does
// not serve and that is not among staged. One it cannot remove is left to
// the next time.
func (p *Provisioner) pruneSites(req registry.ProvisionRequest, staged ...builtSite) {
	if !p.Watch {
		return
	}
	keep := map[string]bool{}
	for _, b := range staged {
		keep[b.root] = true
	}
	p.mu.Lock()
	for _, rs := range p.sites[key(req.Environment)] {
		keep[rs.root] = true
	}
	p.mu.Unlock()
	dir, err := filepath.Abs(filepath.Join(req.Dir, servedDir))
	if err != nil {
		return
	}
	sites, _ := os.ReadDir(dir)
	for _, site := range sites {
		copies, _ := os.ReadDir(filepath.Join(dir, site.Name()))
		for _, c := range copies {
			if path := filepath.Join(dir, site.Name(), c.Name()); !keep[path] {
				_ = os.RemoveAll(path)
			}
		}
	}
}

// Supervise runs each job the environment's rollout built on its schedule,
// as Wait does, until stop is called, which stops the runs going and
// returns once they ended. Unlike Wait it ends on no process's exit, which
// is printed, and Reload replaces the schedule of a job an edit changed.
func (p *Provisioner) Supervise(ctx context.Context, req registry.ProvisionRequest) (stop func()) {
	k := key(req.Environment)
	ctx, cancel := context.WithCancel(ctx)
	p.mu.Lock()
	w := p.watchedOf(k)
	w.supervise = ctx
	jobs := slices.Clone(p.jobs[k])
	p.mu.Unlock()
	for _, b := range jobs {
		p.superviseJob(req, b, false)
	}
	return func() {
		cancel()
		p.mu.Lock()
		running := w.jobs
		w.jobs, w.supervise = map[string]*supervisedJob{}, nil
		p.mu.Unlock()
		for _, j := range running {
			<-j.done
		}
	}
}

// superviseJob runs the job on its schedule until the environment is
// supervised no more or the job is replaced; first, with now, once, as a
// job that runs on every deploy runs after a rollout.
func (p *Provisioner) superviseJob(req registry.ProvisionRequest, b *builtJob, now bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w := p.watchedOf(key(req.Environment))
	if w.supervise == nil || (b.job.Schedule == "" && !now) {
		return
	}
	ctx, cancel := context.WithCancel(w.supervise)
	j := &supervisedJob{stop: cancel, done: make(chan struct{})}
	w.jobs[b.job.ID] = j
	go func() {
		defer close(j.done)
		defer cancel()
		if now {
			if err := p.runDeployJob(ctx, req, b); err != nil && ctx.Err() == nil {
				p.printf("job %s: %v", b.job.Deployable, err)
			}
		}
		if b.job.Schedule != "" {
			p.schedule(ctx, req, b)
		}
	}()
}

// dropJob ends the job's schedule, stops its run in progress, and removes
// the binary it ran from, unless next runs from it too.
func (p *Provisioner) dropJob(k string, b, next *builtJob) {
	p.mu.Lock()
	w := p.watchedOf(k)
	running := w.jobs[b.job.ID]
	delete(w.jobs, b.job.ID)
	if next == nil {
		p.jobs[k] = slices.DeleteFunc(slices.Clone(p.jobs[k]), func(other *builtJob) bool { return other.job.ID == b.job.ID })
	}
	p.mu.Unlock()
	if running != nil {
		running.stop()
		<-running.done
	}
	if b.pinned != "" && (next == nil || next.pinned != b.pinned) {
		_ = os.RemoveAll(filepath.Dir(b.pinned))
	}
}

// Reloaded is what a Reload changed, each a deployable's name, or a DB
// service's in Migrated. Started are the processes and sites that did not
// run before it, Restarted the ones that did, Stopped the ones the stack
// no longer holds, Failed the ones that did not start or were not ready in
// time, which the next Reload starts again, and Jobs the jobs whose next
// run is of the edit. Kept counts the processes, sites and jobs the edit
// left as they were.
type Reloaded struct {
	Migrated, Started, Restarted, Stopped, Failed, Jobs []string
	Kept                                                int
}

// Changed reports whether the environment is no longer as it was before.
func (r *Reloaded) Changed() bool {
	return len(r.Migrated)+len(r.Started)+len(r.Restarted)+len(r.Stopped)+len(r.Failed)+len(r.Jobs) > 0
}

// HeldError is a Reload that changed nothing, because a migration of the
// edit deletes data, or a row the database holds may refuse it: each of
// Hazards is a step of such a one.
type HeldError struct{ Hazards []HeldHazard }

// HeldHazard is a hazard of the migration of the DB service Service. Table
// is the table, which has rows, whose rows may refuse the step; it is empty
// for a step that deletes data.
type HeldHazard struct{ Service, ID, Reason, Table string }

func (e *HeldError) Error() string {
	lines := make([]string, len(e.Hazards))
	for i, h := range e.Hazards {
		lines[i] = h.Service + ": " + h.ID + ": " + h.Reason
	}
	return "local: the migration is held: " + strings.Join(lines, "; ")
}

// Reload applies the environment of req, as the stack's build resolved it
// after an edit, over the one this provisioner applied with Watch, and
// returns what it changed. In order:
//
//   - it builds every server and job, and each site whose files changed.
//     A failure returns here, and everything runs on as it did;
//   - it applies the infrastructure steps, when a container, a database, a
//     bucket or a key pair changed;
//   - it plans every migration. When a step of one deletes data, or may
//     fail on a row of a table that has some, it returns a *HeldError,
//     having migrated and restarted nothing. One that stopped part way goes
//     on and is not held;
//   - it renders the program, and applies the migrations. One that fails,
//     or that another stopped part way holds back, is a *MigrationError,
//     and everything runs on;
//   - it stops what the stack no longer holds, and what moves to another
//     port, callers first;
//   - it rolls each wave out, callees first: a process whose fingerprint
//     is as it was and that still runs is kept, and every other is
//     stopped, started and waited on. A process that fails to start does
//     not hold back the rest; its error is among the one returned;
//   - it replaces the schedule of each job that changed, stopping the
//     job's run in progress, and runs one that runs on every deploy again.
//
// A process that exited, or was never ready, is started again. Reload is
// for the bun runtime alone.
func (p *Provisioner) Reload(ctx context.Context, req registry.ProvisionRequest) (*Reloaded, error) {
	if !p.Watch {
		return nil, errors.New("local: the provisioner applied the environment without Watch, and keeps nothing to reload it from")
	}
	if req.Environment == nil {
		return nil, errors.New("local: no environment")
	}
	rt, err := p.effectiveRuntime(req.Environment)
	if err != nil {
		return nil, err
	}
	if rt != RuntimeBun {
		return nil, fmt.Errorf("local: the %s runtime runs the environment's TypeScript as one process, which Reload does not restart", rt)
	}
	prog, err := ProgramOf(req.Environment)
	if err != nil {
		return nil, err
	}
	r := &reload{p: p, req: req, prog: prog, rt: rt, k: key(req.Environment), result: &Reloaded{}}
	if err := r.build(ctx); err != nil {
		return r.result, err
	}
	if err := r.infrastructure(ctx); err != nil {
		return r.result, err
	}
	if err := r.identify(); err != nil {
		return r.result, err
	}
	if err := r.migrate(ctx); err != nil {
		return r.result, err
	}
	return r.result, r.rollOut(ctx)
}

// reload is one Reload.
type reload struct {
	p      *Provisioner
	req    registry.ProvisionRequest
	prog   *Program
	rt     string
	k      string
	result *Reloaded

	servers []builtServer
	jobs    []*builtJob
	sites   []builtSite
}

// builtSite is a site that is built, or whose dev server is to run: root
// is the copy of what its build wrote, and dir its package.
type builtSite struct {
	site                   *Site
	dir, root, fingerprint string
}

// build builds everything the program runs, stopping nothing.
func (r *reload) build(ctx context.Context) error {
	p, req := r.p, r.req
	p.building.Lock()
	defer p.building.Unlock()
	// A secret with no value fails before a build does.
	var envs [][]EnvVar
	for _, s := range r.prog.Servers {
		envs = append(envs, s.Env)
	}
	for _, j := range r.prog.Jobs {
		envs = append(envs, j.Env)
	}
	if _, err := p.secretsFor(req, envs); err != nil {
		return err
	}
	// The edit may have changed what the workspace links.
	p.mu.Lock()
	delete(p.installed, req.OutputRoot)
	p.mu.Unlock()
	binaries, err := rustBinaries(req.OutputRoot, r.prog)
	if err != nil {
		return err
	}
	for _, s := range r.prog.Servers {
		module, err := serverModule(req, s)
		if err != nil {
			return err
		}
		tool, err := p.lookPath(toolOf(s.Language))
		if err != nil {
			return err
		}
		b, err := p.buildServer(ctx, req, s, module, tool, binaries[s.ID], true)
		if err != nil {
			return err
		}
		r.servers = append(r.servers, b)
	}
	for _, j := range r.prog.Jobs {
		module := filepath.Join(req.OutputRoot, filepath.FromSlash(j.Module))
		if info, err := os.Stat(module); err != nil || !info.IsDir() {
			return fmt.Errorf("local: job %s: no entrypoint module at %s; the stack's build writes it (docs/stack-model.md, section 8.7)", j.Deployable, module)
		}
		b, err := p.compileJob(ctx, req, r.prog, j, module)
		if err != nil {
			return err
		}
		r.jobs = append(r.jobs, b)
	}
	if len(r.prog.Sites) == 0 {
		return nil
	}
	bun, err := p.lookPath("bun")
	if err != nil {
		return err
	}
	for _, s := range r.prog.Sites {
		b := builtSite{site: s}
		if b.dir, err = siteDir(req, s); err != nil {
			return err
		}
		if err := p.InstallWorkspace(ctx, req.OutputRoot, bun); err != nil {
			return err
		}
		if b.fingerprint, err = p.siteFingerprint(req, s, b.dir); err != nil {
			return err
		}
		if !p.runsDevServer(s) {
			if running := p.findSite(r.k, s.ID); running != nil && running.fingerprint == b.fingerprint {
				b.root = running.root
			} else if b.root, err = p.stageSite(ctx, req, s, b.dir, bun, b.fingerprint); err != nil {
				return err
			}
		}
		r.sites = append(r.sites, b)
	}
	p.pruneSites(req, r.sites...)
	return nil
}

// infrastructure applies the infrastructure steps when what they apply
// changed: a migration is planned against a database that exists, and a
// process's environment reads key pairs that do.
func (r *reload) infrastructure(ctx context.Context) error {
	r.p.mu.Lock()
	same := r.p.watchedOf(r.k).infrastructure == infrastructureDigest(r.prog)
	r.p.mu.Unlock()
	if same {
		return nil
	}
	for _, step := range r.req.Environment.DeployOrder {
		if step.Step == ir.StepInfrastructure {
			if err := r.p.apply(ctx, r.req, r.prog, *step); err != nil {
				// The next edit applies it again.
				r.p.mu.Lock()
				r.p.watchedOf(r.k).infrastructure = ""
				r.p.mu.Unlock()
				return err
			}
		}
	}
	return nil
}

// identify gives each server and job its environment and its fingerprint.
func (r *reload) identify() error {
	outputs, err := r.p.runOutputs(r.req, r.prog)
	if err != nil {
		return err
	}
	for i := range r.servers {
		b := &r.servers[i]
		secrets, err := r.p.secretsFor(r.req, [][]EnvVar{b.server.Env})
		if err != nil {
			return err
		}
		if b.cmd.Env, err = serverEnv(b.server, secrets, r.req.Parameters, outputs); err != nil {
			return fmt.Errorf("local: %s %s: %w", b.server.what(), b.server.Deployable, err)
		}
		if b.fingerprint, err = r.p.serverFingerprint(r.req, *b); err != nil {
			return err
		}
	}
	for _, b := range r.jobs {
		if b.env, err = r.p.jobEnviron(r.req, r.prog, b.job); err != nil {
			return err
		}
		if b.fingerprint, err = r.p.jobFingerprint(r.req, b); err != nil {
			return err
		}
	}
	return nil
}

// migrate plans every migration, holds the reload when one deletes data or
// may fail on the rows there are, and otherwise renders the program and
// applies them. A database at the model this provisioner left it at is
// asked nothing. One at the model the edit wants runs on, as at a start,
// even where it holds part of another edit's migration: only its next
// migration waits for that one.
//
// A migration that goes on from part way is not held. What began it is a
// reload that found none of its steps to hold, or a start, which the line of
// a held edit offers; and no change of the edit can take its place.
func (r *reload) migrate(ctx context.Context) error {
	var planned []*plannedMigration
	held := &HeldError{}
	for _, m := range r.prog.Migrations {
		to, err := targetModel(r.req, m)
		if err != nil {
			return err
		}
		hash, err := to.Hash()
		if err != nil {
			return err
		}
		r.p.mu.Lock()
		at := r.p.watchedOf(r.k).models[m.Resource]
		r.p.mu.Unlock()
		if at == hash {
			continue
		}
		plan, err := r.p.planMigration(ctx, r.req, m)
		if err != nil {
			return err
		}
		if plan.plan == nil {
			if plan.unfinished != nil {
				r.p.printf("migrate %s: %v", m.Service, plan.unfinished.Err)
			}
			r.p.noteMigrated(r.req, plan)
			continue
		}
		if plan.unfinished != nil {
			return plan.unfinished
		}
		if !plan.resumes {
			hazards, err := r.holds(ctx, plan)
			if err != nil {
				return err
			}
			held.Hazards = append(held.Hazards, hazards...)
		}
		planned = append(planned, plan)
	}
	if len(held.Hazards) > 0 {
		return held
	}
	if err := r.p.Render(r.req.Environment, r.req.Dir); err != nil {
		return err
	}
	for _, plan := range planned {
		if err := r.p.applyMigration(ctx, r.req, plan); err != nil {
			return err
		}
		if plan.plan.From != plan.plan.To {
			r.result.Migrated = append(r.result.Migrated, plan.migration.Service)
		}
	}
	return nil
}

// holds returns the hazards of the plan that hold it: each step that
// deletes data, and each that a row may refuse, when its table has one.
func (r *reload) holds(ctx context.Context, planned *plannedMigration) ([]HeldHazard, error) {
	m := planned.migration
	hazards := planned.plan.Hazards()
	var tables []string
	for _, h := range hazards {
		if h.Rows != "" {
			tables = append(tables, h.Rows)
		}
	}
	filled, err := r.p.tablesWithRows(ctx, r.req, planned, tables)
	if err != nil {
		return nil, err
	}
	var held []HeldHazard
	for _, h := range hazards {
		if h.Class == sqlmigrate.HazardDestructive || filled[h.Rows] {
			held = append(held, HeldHazard{Service: m.Service, ID: h.ID, Reason: h.Reason, Table: h.Rows})
		}
	}
	return held, nil
}

// tablesWithRows asks the database of planned which of tables hold a row.
func (p *Provisioner) tablesWithRows(ctx context.Context, req registry.ProvisionRequest, planned *plannedMigration, tables []string) (map[string]bool, error) {
	filled := map[string]bool{}
	slices.Sort(tables)
	tables = slices.Compact(tables)
	if len(tables) == 0 {
		return filled, nil
	}
	m := planned.migration
	selects := make([]string, len(tables))
	for i, table := range tables {
		name, err := json.Marshal(table)
		if err != nil {
			return nil, err
		}
		selects[i] = fmt.Sprintf("SELECT %s WHERE EXISTS (SELECT 1 FROM %s)", sqlutil.QuoteLiteral(string(name)), sqlutil.QuoteIdentifierAlways(table))
	}
	document := map[string]any{"version": 1, "service": m.Service, "rows": strings.Join(selects, " UNION ALL ")}
	if m.dialect() == sqlmigrate.SQLite {
		document["dialect"] = string(sqlmigrate.SQLite)
	}
	data, err := json.Marshal(document)
	if err != nil {
		return nil, err
	}
	out, err := p.runDocumentAt(ctx, req.Environment, m.Service, planned.url, "read", data)
	if err != nil {
		return nil, err
	}
	var read struct {
		Rows []string `json:"rows"`
	}
	if err := json.Unmarshal(out, &read); err != nil {
		return nil, fmt.Errorf("local: migrate %s: which tables hold rows: %w", m.Service, err)
	}
	for _, table := range read.Rows {
		filled[table] = true
	}
	return filled, nil
}

// rollOut stops what the program no longer holds and brings every process,
// job and site to what was built, callees first.
func (r *reload) rollOut(ctx context.Context) error {
	p, k := r.p, r.k
	ran := r.runningNow()
	errs := []error{r.stopMoved()}
	for _, step := range r.req.Environment.DeployOrder {
		if step.Step != ir.StepRollout {
			continue
		}
		if ctx.Err() != nil {
			return errors.Join(append(errs, ctx.Err())...)
		}
		in := func(id string) bool { return slices.Contains(step.Resources, id) }
		var started []builtServer
		for _, b := range r.servers {
			if !in(b.server.ID) {
				continue
			}
			if p.runsAs(k, b) {
				r.result.Kept++
				continue
			}
			if err := p.startServer(k, r.req, b); err != nil {
				r.failed(&errs, b.server.Deployable, err)
				continue
			}
			started = append(started, b)
		}
		for _, b := range started {
			if err := p.awaitServer(ctx, k, b.server); err != nil {
				r.failed(&errs, b.server.Deployable, err)
				continue
			}
			r.changed(b.server.Deployable, ran[b.server.ID])
		}
		for _, b := range r.jobs {
			if in(b.job.ID) {
				errs = append(errs, r.replaceJob(b))
			}
		}
		for _, b := range r.sites {
			if !in(b.site.ID) {
				continue
			}
			if rs := p.findSite(k, b.site.ID); rs != nil && rs.fingerprint == b.fingerprint {
				r.result.Kept++
				continue
			}
			if err := r.startSite(ctx, b); err != nil {
				r.failed(&errs, b.site.Deployable, err)
				continue
			}
			r.changed(b.site.Deployable, ran[b.site.ID])
		}
	}
	p.pruneSites(r.req, r.sites...)
	return errors.Join(errs...)
}

// runningNow holds the node of each process and site that runs.
func (r *reload) runningNow() map[string]bool {
	p := r.p
	p.mu.Lock()
	servers, sites := slices.Clone(p.running[r.k]), slices.Clone(p.sites[r.k])
	p.mu.Unlock()
	now := map[string]bool{}
	for _, rs := range servers {
		now[rs.server.ID] = !exited(rs.proc)
	}
	for _, rs := range sites {
		now[rs.site.ID] = rs.proc == nil || !exited(rs.proc)
	}
	return now
}

func exited(proc Process) bool {
	select {
	case <-proc.Done():
		return true
	default:
		return false
	}
}

func (r *reload) changed(deployable string, ran bool) {
	if ran {
		r.result.Restarted = append(r.result.Restarted, deployable)
		return
	}
	r.result.Started = append(r.result.Started, deployable)
}

func (r *reload) failed(errs *[]error, deployable string, err error) {
	*errs = append(*errs, err)
	r.result.Failed = append(r.result.Failed, deployable)
}

// stopMoved stops each site, process and job the program no longer holds,
// and each site and process whose port it changed, which another may take:
// the last started first, so callers stop before their callees.
func (r *reload) stopMoved() error {
	p, k := r.p, r.k
	p.mu.Lock()
	sites, servers, jobs := slices.Clone(p.sites[k]), slices.Clone(p.running[k]), slices.Clone(p.jobs[k])
	p.mu.Unlock()
	var errs []error
	for _, rs := range slices.Backward(sites) {
		now := r.prog.site(rs.site.ID)
		if now == nil {
			r.result.Stopped = append(r.result.Stopped, rs.site.Deployable)
		} else if now.Port == rs.site.Port && devPort(now) == devPort(rs.site) {
			continue
		}
		errs = append(errs, p.stopSite(k, rs.site.ID))
	}
	for _, rs := range slices.Backward(servers) {
		now := r.prog.server(rs.server.ID)
		if now == nil {
			r.result.Stopped = append(r.result.Stopped, rs.server.Deployable)
		} else if now.Port == rs.server.Port {
			continue
		}
		errs = append(errs, p.stopServer(k, rs.server.ID))
	}
	for _, b := range jobs {
		if r.prog.job(b.job.ID) == nil {
			p.dropJob(k, b, nil)
			r.result.Stopped = append(r.result.Stopped, b.job.Deployable)
		}
	}
	return errors.Join(errs...)
}

func devPort(s *Site) int {
	if s.Dev == nil {
		return 0
	}
	return s.Dev.Port
}

// startSite serves the site in place of what this provisioner serves of
// it: its dev server, or the files its build wrote.
func (r *reload) startSite(ctx context.Context, b builtSite) error {
	if r.p.runsDevServer(b.site) {
		bun, err := r.p.lookPath("bun")
		if err != nil {
			return err
		}
		return r.p.startDevSite(ctx, r.req, b.site, b.dir, bun, b.fingerprint)
	}
	return r.p.serveSite(ctx, r.req, r.rt, b.site, b.root, b.fingerprint)
}

// replaceJob has the job run as b from its next run on, when what it runs,
// or when, changed.
func (r *reload) replaceJob(b *builtJob) error {
	p := r.p
	old := p.builtJob(r.req, b.job.Deployable)
	if old != nil && old.fingerprint == b.fingerprint && sameSchedule(old.job, b.job) {
		r.result.Kept++
		return nil
	}
	if err := p.pinJob(r.req, b); err != nil {
		return err
	}
	if old != nil {
		p.dropJob(r.k, old, b)
	}
	p.keepJob(r.k, b)
	runs := old == nil || old.fingerprint != b.fingerprint
	p.superviseJob(r.req, b, runs && runsOnDeploy(r.req.Environment, b.job))
	r.result.Jobs = append(r.result.Jobs, b.job.Deployable)
	return nil
}

// sameSchedule reports whether two versions of a job run at the same
// times, for as long, with as many tries.
func sameSchedule(a, b *Job) bool {
	return a.Schedule == b.Schedule && a.TimeZone == b.TimeZone && a.TimeoutSeconds == b.TimeoutSeconds && a.Retries == b.Retries
}

// runsAs reports whether this provisioner runs the server as b built it:
// it was ready, it has not exited, and what it runs is what b runs.
func (p *Provisioner) runsAs(k string, b builtServer) bool {
	rs := p.find(k, b.server.ID)
	if rs == nil || rs.fingerprint != b.fingerprint || rs.server.Readiness != b.server.Readiness {
		return false
	}
	p.mu.Lock()
	ready := rs.ready
	p.mu.Unlock()
	return ready && !exited(rs.proc)
}

// findSite returns the site this provisioner serves as id, or nil when it
// serves none or its dev server exited.
func (p *Provisioner) findSite(k, id string) *runningSite {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, rs := range p.sites[k] {
		if rs.site.ID == id && (rs.proc == nil || !exited(rs.proc)) {
			return rs
		}
	}
	return nil
}
