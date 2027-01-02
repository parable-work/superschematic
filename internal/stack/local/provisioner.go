package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/parable-work/superschematic/childenv"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/migraterunner"
)

// MigrateEnv names the environment variable that locates the migration
// runner, `superschematic-migrate` (runtime/migrate/README.md), when it is
// not on PATH as MigrateBinary. Both are migraterunner's.
const (
	MigrateEnv    = migraterunner.Env
	MigrateBinary = migraterunner.Binary

	// RustCodegenEnv selects the Rust codegen backend for local stack dev
	// builds when Provisioner.RustCodegen is unset ("llvm" or "cranelift").
	RustCodegenEnv       = "SUPERSCHEMATIC_RUST_CODEGEN"
	RustCodegenLLVM      = "llvm"
	RustCodegenCranelift = "cranelift"

	// DefaultRustCraneliftNightly matches tools.env's RUST_CRANELIFT_NIGHTLY.
	DefaultRustCraneliftNightly = "nightly-2026-12-01"
	rustCraneliftToolchainEnv   = "RUST_CRANELIFT_TOOLCHAIN"
)

// rustCraneliftLLVMPinnedCrates are crypto, bigint, and SIMD crates pinned
// back to LLVM when building Rust deployables with rustc_codegen_cranelift.
var rustCraneliftLLVMPinnedCrates = []string{
	"aes-gcm",
	"argon2",
	"num-bigint-dig",
	"rand",
	"ring",
	"rsa",
	"safe_arch",
	"sha2",
	"vsimd",
	"zmij",
}

// ValidateRustCodegen normalizes and validates a --rust-codegen /
// SUPERSCHEMATIC_RUST_CODEGEN value ("" or "llvm" or "cranelift").
func ValidateRustCodegen(mode string) (string, error) {
	normalized := strings.ToLower(strings.TrimSpace(mode))
	switch normalized {
	case "", RustCodegenLLVM:
		return RustCodegenLLVM, nil
	case RustCodegenCranelift:
		return RustCodegenCranelift, nil
	default:
		return "", fmt.Errorf("local: unsupported rust codegen %q (want %q or %q)", mode, RustCodegenLLVM, RustCodegenCranelift)
	}
}

// inheritedVariables are the variables of the provisioner's own
// environment a server process inherits: what a program needs to run on
// the machine. Nothing else leaks in, so a variable a server reads is one
// its environment binds.
var inheritedVariables = []string{
	"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "TMP", "TEMP",
	"LANG", "LC_ALL", "LC_CTYPE", "TZ", "SYSTEMROOT",
	"SSL_CERT_FILE", "SSL_CERT_DIR", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
}

// otelPrefix begins the names of OpenTelemetry's variables, which a server,
// job or worker process inherits too (D67): trace export is off unless the
// developer's shell names an OTLP endpoint, and then every deployable sends
// its spans there. OTEL_SERVICE_NAME is left out, since one value would name
// every deployable alike over the name its entrypoint gives it.
const otelPrefix = "OTEL_"

// otelServiceName is the one OpenTelemetry variable no process inherits.
const otelServiceName = "OTEL_SERVICE_NAME"

// Provisioner is the local provisioner (docs/stack-model.md, section 8.3).
// It applies a local environment's graph to the machine, a step of the
// deploy order at a time:
//
//   - infrastructure: it starts the Postgres container and the storage
//     emulator's, the checkout's own, creating each when it is missing and
//     keeping its data when it is stopped, says how to remove a container
//     of the environment an older superschematic named for no checkout,
//     waits until each is ready, and creates each database and each bucket
//     that is missing (D54), and each sqlite-first database's SQLite file
//     under the environment's state directory (D64);
//   - migrate expand: it plans each hosted DB schema's migration from the
//     model its database recorded to the model the deploy wrote into
//     ModelsDir, and applies it with the migration runner, expand and
//     contract back to back: as an environment starts, no server of a
//     previous version runs; as Reload applies an edit, one may, until
//     its own restart. migrate contract has nothing left to run;
//   - rollout: it builds each Go server's entrypoint module with `go
//     build`, and each Rust server's crate with `cargo build --release
//     --locked` into the program directory's RustTargetDir (D57), and
//     installs the output root's Bun workspace once for the TypeScript
//     servers, whose main.ts Bun runs as it is (D51); it starts
//     each server with its environment (its literals, its secrets from the
//     environment's secrets file, its derived variables, and PORT), and
//     waits until it answers ReadinessPath;
//   - jobs: it runs once each job that runs on every deploy, which its
//     rollout wave built, now that every server runs, and waits for it
//     (D52, amended); a failed run is logged and stops nothing.
//
// Each process's output reaches Out a line at a time, prefixed with its
// name. The processes run until Destroy, which stops them and the
// containers, keeping the containers' data and the SQLite files; Purge
// removes the containers and their data too: the databases, the SQLite
// files and the buckets' objects.
//
// The zero value runs commands with os/exec and writes to os.Stdout. A
// Provisioner keeps the processes it started in memory, so the one that
// applied an environment is the one that destroys it.
type Provisioner struct {
	// Runner does what the provisioner does to the machine; nil is
	// os/exec.
	Runner Runner

	// Out takes the provisioner's progress and every process's output;
	// nil is os.Stdout.
	Out io.Writer

	// Migrate is the path of the migration runner; empty is MigrateEnv's
	// value, or MigrateBinary on PATH.
	Migrate string

	// ReadyTimeout bounds the wait for each container and each server's
	// readiness; zero is a minute.
	ReadyTimeout time.Duration

	// StopTimeout is how long a server has to exit after SIGTERM before
	// it is killed; zero is ten seconds.
	StopTimeout time.Duration

	// PollInterval is the wait between two readiness probes; zero is
	// 200ms.
	PollInterval time.Duration

	// Clock is the time the jobs' schedules read; nil is the system's.
	Clock Clock

	// BuildSites builds each site once and serves its files, a site with
	// a dev server too, in place of running the dev server (D82): stack
	// dev --build-sites.
	BuildSites bool

	// RustCodegen selects the Rust codegen backend for local builds:
	// "" or "llvm" (default, cargo build --release --locked) or "cranelift"
	// (opt-in nightly cg_clif dev-profile build with per-package LLVM pins).
	RustCodegen string

	// Runtime selects the TypeScript execution runtime for local dev:
	// "" or "bun" (default) or "workerd" (#1085).
	Runtime string

	// Workerd is the path of the `workerd` executable when Runtime is
	// "workerd". An empty value uses WorkerdEnv, PATH, the project's npm
	// dependencies or the repository's test installation, in that order.
	Workerd string

	// Watch keeps what Reload needs to apply an edit to the environment
	// this provisioner applied (reload.go): stack dev --watch. It is set
	// before the first step is applied.
	Watch bool

	mu      sync.Mutex
	console *console
	running map[string][]*runningServer

	// workerd holds the shared local workerd process per environment when
	// Runtime is "workerd" (#1085).
	workerd           map[string]*runningWorkerd
	workerdProjectDir string

	// installed are the output roots whose Bun workspace this provisioner
	// installed: one `bun install` serves every TypeScript server of every
	// wave.
	installed map[string]bool

	// jobs are the jobs each environment's rollout built, which Wait runs
	// on their schedules (jobs.go).
	jobs map[string][]*builtJob

	// runs are the runs of each environment's jobs this provisioner
	// started, by environment and job, the oldest first (JobRuns).
	runs map[string]map[string][]*JobRun

	// sites are the file servers of each environment's sites (sites.go).
	sites map[string][]*runningSite

	// watched is what Watch keeps of each environment (reload.go).
	watched map[string]*watchedEnvironment

	// building holds one build of an environment's code back while another
	// runs, with Watch: Reload's, and a job's the console asked for.
	building sync.Mutex
}

var _ registry.Provisioner = (*Provisioner)(nil)

// runningServer is a server process the provisioner started.
type runningServer struct {
	server *Server
	proc   Process
	output []*prefixWriter

	// fingerprint is what the process runs, ready whether it was ready
	// once, and stopping whether the provisioner stops it: what Reload
	// reads, and what tells an exit from a stop (reload.go).
	fingerprint string
	ready       bool
	stopping    bool
}

// SetOutput replaces Out: where the provisioner registered with the target
// writes for the command that runs it.
func (p *Provisioner) SetOutput(w io.Writer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Out = w
	p.console = nil
}

// SetBuildSites sets BuildSites, for the command that runs the
// provisioner registered with the target (D82).
func (p *Provisioner) SetBuildSites(build bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.BuildSites = build
}

// SetRustCodegen sets RustCodegen, for the command that runs the provisioner.
func (p *Provisioner) SetRustCodegen(mode string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.RustCodegen = mode
}

func (p *Provisioner) runner() Runner {
	if p.Runner == nil {
		return execRunner{}
	}
	return p.Runner
}

func (p *Provisioner) out() *console {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.console == nil {
		w := p.Out
		if w == nil {
			w = os.Stdout
		}
		p.console = &console{out: w}
	}
	return p.console
}

func (p *Provisioner) printf(format string, args ...any) { p.out().printf(format, args...) }

func (p *Provisioner) readyTimeout() time.Duration {
	if p.ReadyTimeout > 0 {
		return p.ReadyTimeout
	}
	return time.Minute
}

func (p *Provisioner) stopTimeout() time.Duration {
	if p.StopTimeout > 0 {
		return p.StopTimeout
	}
	return 10 * time.Second
}

func (p *Provisioner) pollInterval() time.Duration {
	if p.PollInterval > 0 {
		return p.PollInterval
	}
	return 200 * time.Millisecond
}

// key names an environment among the ones the provisioner runs.
func key(env *ir.ResolvedEnvironment) string { return env.Stack + "/" + env.Environment }

// Render writes the environment's program, ProgramFile, into dir.
func (p *Provisioner) Render(env *ir.ResolvedEnvironment, dir string) error {
	prog, err := ProgramOf(env)
	if err != nil {
		return err
	}
	data, err := prog.Marshal()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("local: render: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ProgramFile), data, 0o644); err != nil {
		return fmt.Errorf("local: render: %w", err)
	}
	return nil
}

// Plan returns what applying the environment would start or change: a
// container to create, start or replace, a database or a bucket to
// create, a migration to apply, and each server to start, or to restart
// when this provisioner runs it already.
func (p *Provisioner) Plan(ctx context.Context, req registry.ProvisionRequest) ([]registry.PlannedChange, error) {
	prog, err := p.program(req)
	if err != nil {
		return nil, err
	}
	rt, err := p.effectiveRuntime(req.Environment)
	if err != nil {
		return nil, err
	}
	if err := checkDirectoriesRuntime(req.Environment, rt, prog); err != nil {
		return nil, err
	}
	var activeContainers []*Container
	for _, c := range prog.Containers {
		if !skipContainer(req.Environment, rt, c.ID) {
			activeContainers = append(activeContainers, c)
		}
	}
	var changes []registry.PlannedChange
	running := map[string]bool{}
	if len(activeContainers) > 0 {
		docker, err := p.lookPath("docker")
		if err != nil {
			return nil, err
		}
		for _, c := range activeContainers {
			state, err := p.inspect(ctx, docker, c)
			if err != nil {
				return nil, err
			}
			switch {
			case !state.exists:
				changes = append(changes, registry.PlannedChange{Resource: c.ID, Action: "create"})
			case state.mismatch(c) != "":
				changes = append(changes, registry.PlannedChange{Resource: c.ID, Action: "replace"})
			case !state.running:
				changes = append(changes, registry.PlannedChange{Resource: c.ID, Action: "start"})
			default:
				running[c.ID] = p.containerReady(ctx, docker, c) == nil
			}
		}
		exists := map[string]bool{}
		for _, db := range prog.Databases {
			if running[db.Container] {
				c := prog.container(db.Container)
				if exists[db.ID], err = p.databaseExists(ctx, docker, c, db); err != nil {
					return nil, err
				}
			}
			if !exists[db.ID] {
				changes = append(changes, registry.PlannedChange{Resource: db.ID, Action: "create"})
			}
		}
		for _, m := range prog.Migrations {
			if m.File != "" {
				continue // a SQLite file's, below
			}
			pending := true
			if exists[m.Resource] {
				if pending, err = p.migrationPending(ctx, req, m); err != nil {
					return nil, err
				}
			}
			if pending {
				changes = append(changes, registry.PlannedChange{Resource: m.Resource, Action: "migrate"})
			}
		}
		for _, b := range prog.Buckets {
			if skipContainer(req.Environment, rt, b.Container) {
				continue
			}
			exists := false
			if running[b.Container] {
				if exists, err = p.bucketExists(ctx, b); err != nil {
					return nil, err
				}
			}
			if !exists {
				changes = append(changes, registry.PlannedChange{Resource: b.ID, Action: "create"})
			}
		}
	}
	if len(prog.SQLiteDatabases) > 0 {
		dir, err := stateDirOf(req.Backend)
		if err != nil {
			return nil, fmt.Errorf("local: environment %s has SQLite databases, but %w", req.Environment.Environment, err)
		}
		exists := map[string]bool{}
		for _, db := range prog.SQLiteDatabases {
			targetPath := db.path(dir)
			if rt == RuntimeWorkerd {
				if d1Path, ok := workerdD1Path(dir, db.Service); ok {
					targetPath = d1Path
				} else {
					changes = append(changes, registry.PlannedChange{Resource: db.ID, Action: "create"})
					continue
				}
			}
			if _, err := os.Stat(targetPath); err == nil {
				exists[db.ID] = true
			} else {
				changes = append(changes, registry.PlannedChange{Resource: db.ID, Action: "create"})
			}
		}
		for _, m := range prog.Migrations {
			if m.File == "" {
				continue
			}
			pending := true
			if exists[m.Resource] {
				if pending, err = p.migrationPending(ctx, req, m); err != nil {
					return nil, err
				}
			}
			if pending {
				changes = append(changes, registry.PlannedChange{Resource: m.Resource, Action: "migrate"})
			}
		}
	}
	if len(prog.Directories) > 0 {
		dir, err := stateDirOf(req.Backend)
		if err != nil {
			return nil, fmt.Errorf("local: environment %s has buckets in directories, but %w", req.Environment.Environment, err)
		}
		for _, b := range prog.Directories {
			if info, err := os.Stat(b.path(dir)); err != nil || !info.IsDir() {
				changes = append(changes, registry.PlannedChange{Resource: b.ID, Action: "create"})
			}
		}
	}
	if len(prog.KeyPairs) > 0 {
		dir, err := stateDirOf(req.Backend)
		if err != nil {
			return nil, fmt.Errorf("local: environment %s has key pairs, but %w", req.Environment.Environment, err)
		}
		now := p.clock().Now()
		for _, k := range prog.KeyPairs {
			action, err := keyAction(dir, k, now)
			switch {
			case err != nil, action == keyCreated:
				changes = append(changes, registry.PlannedChange{Resource: k.ID, Action: "create"})
			case action == keyRotated:
				changes = append(changes, registry.PlannedChange{Resource: k.ID, Action: "replace"})
			}
		}
	}
	started := map[string]bool{}
	p.mu.Lock()
	for _, rs := range p.running[key(req.Environment)] {
		started[rs.server.ID] = true
	}
	p.mu.Unlock()
	for _, s := range prog.Servers {
		action := "start"
		if started[s.ID] {
			action = "restart"
		}
		changes = append(changes, registry.PlannedChange{Resource: s.ID, Action: action})
	}
	for _, j := range prog.Jobs {
		changes = append(changes, registry.PlannedChange{Resource: j.ID, Action: "build"})
	}
	for _, s := range prog.Sites {
		changes = append(changes, registry.PlannedChange{Resource: s.ID, Action: "build"})
	}
	return changes, nil
}

// Apply applies one step of the environment's deploy order.
func (p *Provisioner) Apply(ctx context.Context, req registry.ProvisionRequest, step ir.DeployStep) error {
	prog, err := p.program(req)
	if err != nil {
		return err
	}
	return p.apply(ctx, req, prog, step)
}

// apply is Apply of a step of prog, the request's program.
func (p *Provisioner) apply(ctx context.Context, req registry.ProvisionRequest, prog *Program, step ir.DeployStep) error {
	p.noteApplied(req, prog)
	rt, err := p.effectiveRuntime(req.Environment)
	if err != nil {
		return err
	}
	if step.Step == ir.StepJobs {
		return p.runDeployJobs(ctx, req, step.Deployables)
	}
	if step.Step == ir.StepMigrate {
		if step.Migration == ir.MigrationContract {
			if len(step.Deployables) > 0 {
				p.printf("migrate contract: %s ran its contract steps with its expand steps", strings.Join(step.Deployables, ", "))
			}
			return nil
		}
		for _, m := range prog.Migrations {
			if slices.Contains(step.Deployables, m.Database) {
				if err := p.migrate(ctx, req, m); err != nil {
					return err
				}
			}
		}
		return nil
	}
	var containers []*Container
	var databases []*Database
	var sqliteDatabases []*SQLiteDatabase
	var buckets []*Bucket
	var directories []*Directory
	var keyPairs []*KeyPair
	var servers []*Server
	var jobs []*Job
	var sites []*Site
	for _, id := range step.Resources {
		if c := prog.container(id); c != nil {
			if !skipContainer(req.Environment, rt, c.ID) {
				containers = append(containers, c)
			}
		} else if db := prog.database(id); db != nil {
			databases = append(databases, db)
		} else if lite := prog.sqliteDatabase(id); lite != nil {
			sqliteDatabases = append(sqliteDatabases, lite)
		} else if b := prog.bucket(id); b != nil {
			if !skipContainer(req.Environment, rt, b.Container) {
				buckets = append(buckets, b)
			}
		} else if b := prog.directory(id); b != nil {
			directories = append(directories, b)
		} else if k := prog.keyPair(id); k != nil {
			keyPairs = append(keyPairs, k)
		} else if s := prog.server(id); s != nil {
			servers = append(servers, s)
		} else if j := prog.job(id); j != nil {
			jobs = append(jobs, j)
		} else if site := prog.site(id); site != nil {
			sites = append(sites, site)
		} else {
			return fmt.Errorf("local: step %s applies %s, which is not in the program", step.Step, id)
		}
	}
	if len(sqliteDatabases) > 0 {
		if rt == RuntimeWorkerd {
			if err := p.ensureWorkerdD1Files(ctx, req, sqliteDatabases); err != nil {
				return err
			}
		} else {
			dir, err := stateDirOf(req.Backend)
			if err != nil {
				return fmt.Errorf("local: environment %s has SQLite databases to keep, but %w", req.Environment.Environment, err)
			}
			for _, db := range sqliteDatabases {
				created, err := ensureSQLiteFile(db.path(dir))
				if err != nil {
					return fmt.Errorf("local: create database %s: %w", db.Service, err)
				}
				if created {
					p.printf("create database %s: %s, a SQLite file", db.Service, db.path(dir))
				}
			}
		}
	}
	if len(directories) > 0 {
		if err := checkDirectoriesRuntime(req.Environment, rt, prog); err != nil {
			return err
		}
		dir, err := stateDirOf(req.Backend)
		if err != nil {
			return fmt.Errorf("local: environment %s has buckets in directories to keep, but %w", req.Environment.Environment, err)
		}
		for _, b := range directories {
			created, err := ensureDirectory(b.path(dir))
			if err != nil {
				return fmt.Errorf("local: create bucket %s: %w", b.Service, err)
			}
			if created {
				p.printf("create bucket %s: %s, a directory", b.Service, b.path(dir))
			}
		}
	}
	if len(keyPairs) > 0 {
		dir, err := stateDirOf(req.Backend)
		if err != nil {
			return fmt.Errorf("local: environment %s has key pairs to keep, but %w", req.Environment.Environment, err)
		}
		now := p.clock().Now()
		for _, k := range keyPairs {
			_, rotates, action, err := ensureKey(dir, k, now, nil)
			if err != nil {
				return err
			}
			switch action {
			case keyCreated:
				p.printf("create key pair %s: %s signs its calls to %s with it while it is the younger slot; it rotates at %s", k.ID, k.Caller, k.Callee, FormatRotates(rotates))
			case keyRotated:
				p.printf("rotate key pair %s: its rotation time passed; the new key rotates at %s", k.ID, FormatRotates(rotates))
			}
		}
	}
	if len(containers) > 0 || len(databases) > 0 || len(buckets) > 0 {
		docker, err := p.lookPath("docker")
		if err != nil {
			return err
		}
		ready := map[string]bool{}
		waitReady := func(c *Container) error {
			if ready[c.ID] {
				return nil
			}
			ready[c.ID] = true
			return p.waitContainer(ctx, docker, c)
		}
		for _, c := range containers {
			if err := p.ensureContainer(ctx, docker, c); err != nil {
				return err
			}
		}
		if len(containers) > 0 {
			p.noticeContainersOfNoCheckout(ctx, docker, req.Environment, containers)
		}
		for _, c := range containers {
			if err := waitReady(c); err != nil {
				return err
			}
		}
		for _, db := range databases {
			c := prog.container(db.Container)
			if err := waitReady(c); err != nil {
				return err
			}
			if err := p.ensureDatabase(ctx, docker, c, db); err != nil {
				return err
			}
		}
		for _, b := range buckets {
			if err := waitReady(prog.container(b.Container)); err != nil {
				return err
			}
			if err := p.ensureBucket(ctx, b); err != nil {
				return err
			}
		}
	}
	if len(servers) > 0 {
		if err := p.startServers(ctx, req, prog, servers); err != nil {
			return err
		}
	}
	if len(jobs) > 0 {
		if err := p.buildJobs(ctx, req, prog, jobs); err != nil {
			return err
		}
	}
	if len(sites) > 0 {
		return p.startSites(ctx, req, sites)
	}
	return nil
}

// Destroy stops the environment's servers, callers first, then its
// containers, which keep their data for the next run.
func (p *Provisioner) Destroy(ctx context.Context, req registry.ProvisionRequest) error {
	return p.destroy(ctx, req, false)
}

// Purge stops the environment's servers, and removes its containers with
// their data: the databases, and the buckets and their objects. The
// containers are the program's, the checkout's own; a container of another
// checkout, or of none, stays.
func (p *Provisioner) Purge(ctx context.Context, req registry.ProvisionRequest) error {
	return p.destroy(ctx, req, true)
}

func (p *Provisioner) destroy(ctx context.Context, req registry.ProvisionRequest, purge bool) error {
	if req.Environment == nil {
		return errors.New("local: no environment to destroy")
	}
	prog, err := ProgramOf(req.Environment)
	if err != nil {
		return err
	}
	rt, err := p.effectiveRuntime(req.Environment)
	if err != nil {
		return err
	}
	prog = p.withDropped(req, prog)
	errs := []error{p.stopSites(key(req.Environment)), p.stopWorkerd(key(req.Environment)), p.stopServers(key(req.Environment))}
	p.pruneSites(req)
	if purge {
		if dir, err := stateDirOf(req.Backend); err == nil {
			workDir := filepath.Join(dir, WorkerdDir)
			if _, statErr := os.Stat(workDir); statErr == nil {
				if err := os.RemoveAll(workDir); err != nil {
					errs = append(errs, fmt.Errorf("local: remove workerd state %s: %w", workDir, err))
				} else {
					p.printf("removed workerd state %s", workDir)
				}
			}
		}
	}
	if purge && len(prog.SQLiteDatabases) > 0 {
		// The SQLite files are the environment's data as the containers'
		// volumes are; Destroy keeps them, Purge removes them.
		if dir, err := stateDirOf(req.Backend); err != nil {
			errs = append(errs, fmt.Errorf("local: environment %s has SQLite databases to remove, but %w", req.Environment.Environment, err))
		} else {
			for _, db := range prog.SQLiteDatabases {
				removed, err := removeSQLiteFile(db.path(dir))
				switch {
				case err != nil:
					errs = append(errs, fmt.Errorf("local: remove database %s: %w", db.Service, err))
				case removed:
					p.printf("removed database %s, the SQLite file %s", db.Service, db.path(dir))
				}
			}
		}
	}
	if purge && len(prog.Directories) > 0 {
		// A bucket's directory is the environment's data as a SQLite file
		// is; Destroy keeps it, Purge removes it.
		if dir, err := stateDirOf(req.Backend); err != nil {
			errs = append(errs, fmt.Errorf("local: environment %s has buckets in directories to remove, but %w", req.Environment.Environment, err))
		} else {
			for _, b := range prog.Directories {
				removed, err := removeDirectory(b.path(dir))
				switch {
				case err != nil:
					errs = append(errs, fmt.Errorf("local: remove bucket %s: %w", b.Service, err))
				case removed:
					p.printf("removed bucket %s, the directory %s", b.Service, b.path(dir))
				}
			}
		}
	}
	var activeContainers []*Container
	for _, c := range prog.Containers {
		if !skipContainer(req.Environment, rt, c.ID) {
			activeContainers = append(activeContainers, c)
		}
	}
	if len(activeContainers) > 0 {
		docker, err := p.lookPath("docker")
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		for _, c := range activeContainers {
			state, err := p.inspect(ctx, docker, c)
			switch {
			case err != nil:
				errs = append(errs, err)
			case !state.exists, !purge && !state.running:
			case purge:
				if _, err := p.runner().Run(ctx, Command{Path: docker, Args: []string{"rm", "--force", "--volumes", c.Name}}); err != nil {
					errs = append(errs, fmt.Errorf("local: remove container %s: %w", c.Name, err))
				} else {
					p.printf("removed container %s and its data", c.Name)
				}
			default:
				if _, err := p.runner().Run(ctx, Command{Path: docker, Args: []string{"stop", c.Name}}); err != nil {
					errs = append(errs, fmt.Errorf("local: stop container %s: %w", c.Name, err))
				} else {
					p.printf("stopped container %s; its data stays for the next run", c.Name)
				}
			}
		}
	}
	return errors.Join(errs...)
}

// Outputs returns each node's outputs: a container's name, host and port,
// a database's name and URL, a bucket's name and endpoint, and a server's
// URL and port.
func (p *Provisioner) Outputs(_ context.Context, req registry.ProvisionRequest) (map[string]map[string]any, error) {
	if req.Environment == nil {
		return nil, errors.New("local: no environment")
	}
	prog, err := ProgramOf(req.Environment)
	if err != nil {
		return nil, err
	}
	out := prog.outputs()
	if dir, err := stateDirOf(req.Backend); err == nil {
		prog.sqliteOutputs(dir, out)
		prog.directoryOutputs(dir, out)
		for _, k := range prog.KeyPairs {
			if key, rotates, err := readSlot(dir, k.ID); err == nil {
				public, err := json.Marshal(key.Public())
				if err != nil {
					return nil, err
				}
				out[k.ID] = map[string]any{"kid": key.Kid, "publicJwk": string(public), "rotates": FormatRotates(rotates)}
			}
		}
	}
	return out, nil
}

func (prog *Program) outputs() map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, c := range prog.Containers {
		out[c.ID] = map[string]any{"name": c.Name, "host": c.Host, "port": c.HostPort}
	}
	for _, db := range prog.Databases {
		out[db.ID] = map[string]any{"name": db.Name, "url": db.URL}
	}
	for _, b := range prog.Buckets {
		out[b.ID] = map[string]any{"name": b.Name, "endpoint": b.Endpoint}
	}
	for _, s := range prog.Servers {
		if s.URL == "" {
			continue // a worker's process: no port, no URL (D53)
		}
		out[s.ID] = map[string]any{"url": s.URL, "port": s.Port}
	}
	for _, s := range prog.Sites {
		out[s.ID] = map[string]any{"url": s.URL, "port": s.Port}
	}
	return out
}

// Wait blocks until ctx is done, and returns nil, or until a server, a
// worker (D53) or a site's dev server (D82) of the environment exits, and
// returns an error that names it. Meanwhile it runs
// each job the rollout built on its schedule (jobs.go): a job's run that
// ends, however it ends, never stops the environment. Before it returns,
// it stops the runs going.
func (p *Provisioner) Wait(ctx context.Context, req registry.ProvisionRequest) error {
	if req.Environment == nil {
		return errors.New("local: no environment")
	}
	jobsCtx, stopJobs := context.WithCancel(ctx)
	scheduled := make(chan struct{})
	go func() {
		defer close(scheduled)
		p.scheduleJobs(jobsCtx, req)
	}()
	defer func() {
		stopJobs()
		<-scheduled
	}()
	p.mu.Lock()
	servers := slices.Clone(p.running[key(req.Environment)])
	sites := slices.Clone(p.sites[key(req.Environment)])
	var workerdProc Process
	if rw := p.workerd[key(req.Environment)]; rw != nil {
		workerdProc = rw.proc
	}
	p.mu.Unlock()
	exited := make(chan error, len(servers)+len(sites)+1)
	watch := func(proc Process, describe func() error) {
		go func() {
			select {
			case <-proc.Done():
				exited <- describe()
			case <-ctx.Done():
			}
		}()
	}
	if workerdProc != nil {
		watch(workerdProc, func() error {
			return fmt.Errorf("local: workerd exited: %v", exitReason(workerdProc.Err()))
		})
	}
	for _, rs := range servers {
		watch(rs.proc, func() error {
			return fmt.Errorf("local: %s %s exited: %v", rs.server.what(), rs.server.Deployable, exitReason(rs.proc.Err()))
		})
	}
	// A site's dev server is a process of the environment as a server is
	// (D82).
	for _, rs := range sites {
		if rs.proc != nil {
			watch(rs.proc, func() error {
				return fmt.Errorf("local: site %s's dev server exited: %v", rs.site.Deployable, exitReason(rs.proc.Err()))
			})
		}
	}
	select {
	case <-ctx.Done():
		return nil
	case err := <-exited:
		return err
	}
}

func exitReason(err error) string {
	if err == nil {
		return "exit status 0"
	}
	return err.Error()
}

// program reads the program Render wrote for the request's environment.
func (p *Provisioner) program(req registry.ProvisionRequest) (*Program, error) {
	if req.Environment == nil {
		return nil, errors.New("local: no environment")
	}
	for _, param := range req.Environment.Parameters {
		if _, ok := req.Parameters[param]; !ok {
			return nil, fmt.Errorf("local: environment %s needs a value for parameter %s", req.Environment.Environment, param)
		}
	}
	return readProgram(req.Environment, req.Dir)
}

func (p *Provisioner) lookPath(name string) (string, error) {
	path, err := p.runner().LookPath(name)
	if err != nil {
		switch name {
		case "docker":
			return "", fmt.Errorf("local: docker is not on PATH; the local target runs Postgres and the storage emulator in Docker containers: %w", err)
		case "go":
			return "", fmt.Errorf("local: go is not on PATH; the local target builds each Go server with go build: %w", err)
		case "bun":
			return "", fmt.Errorf("local: bun is not on PATH; the local target runs each TypeScript server on Bun (https://bun.sh): %w", err)
		case "cargo":
			return "", fmt.Errorf("local: cargo is not on PATH; the local target builds each Rust server, job and worker with cargo build: %w", err)
		}
		return "", fmt.Errorf("local: %s is not on PATH: %w", name, err)
	}
	return path, nil
}

// noSuchContainer reports whether a docker command failed because the
// container does not exist.
func noSuchContainer(err error) bool {
	return stderrContains(err, "no such container") || stderrContains(err, "no such object")
}

// containerState is what `docker container inspect` says of a container.
type containerState struct {
	exists   bool
	running  bool
	image    string
	bindings map[string][]struct {
		HostIP   string `json:"HostIp"`
		HostPort string `json:"HostPort"`
	}
}

// mismatch describes how the container differs from c, or is empty.
func (s containerState) mismatch(c *Container) string {
	var diffs []string
	if s.image != c.Image {
		diffs = append(diffs, fmt.Sprintf("it runs %s, not %s", s.image, c.Image))
	}
	published := false
	for _, b := range s.bindings[fmt.Sprintf("%d/tcp", c.ContainerPort)] {
		if b.HostPort == strconv.Itoa(c.HostPort) && (b.HostIP == c.Host || (c.Host == Loopback && b.HostIP == "")) {
			published = true
		}
	}
	if !published {
		diffs = append(diffs, fmt.Sprintf("it does not publish port %d on %s:%d", c.ContainerPort, c.Host, c.HostPort))
	}
	return strings.Join(diffs, ", and ")
}

// containerReady checks once whether a running container is ready: its
// readiness command succeeds inside it, or it answers its readiness path,
// and the port it publishes takes connections, which Docker's port proxy
// may do a moment after the container's own process listens. A container
// that names no readiness is ready once its port takes connections.
func (p *Provisioner) containerReady(ctx context.Context, docker string, c *Container) error {
	if r := c.Readiness; r != nil {
		switch {
		case len(r.Exec) > 0:
			if _, err := p.runner().Run(ctx, Command{Path: docker, Args: append([]string{"exec", c.Name}, r.Exec...)}); err != nil {
				return err
			}
		case r.HTTP != "":
			url := fmt.Sprintf("http://%s:%d%s", c.Host, c.HostPort, r.HTTP)
			code, err := p.runner().Get(ctx, url)
			if err != nil {
				return err
			}
			if code != 200 {
				return fmt.Errorf("%s answers %d", url, code)
			}
		}
	}
	if !p.runner().PortInUse(c.HostPort) {
		return fmt.Errorf("nothing takes connections on %s:%d", c.Host, c.HostPort)
	}
	return nil
}

const inspectFormat = `{{.State.Running}}|{{.Config.Image}}|{{json .HostConfig.PortBindings}}`

func (p *Provisioner) inspect(ctx context.Context, docker string, c *Container) (containerState, error) {
	out, err := p.runner().Run(ctx, Command{Path: docker, Args: []string{"container", "inspect", "--format", inspectFormat, c.Name}})
	if err != nil {
		if noSuchContainer(err) {
			return containerState{}, nil
		}
		return containerState{}, fmt.Errorf("local: inspect container %s: %w", c.Name, err)
	}
	parts := strings.SplitN(strings.TrimSpace(string(out)), "|", 3)
	if len(parts) != 3 {
		return containerState{}, fmt.Errorf("local: inspect container %s: unexpected output %q", c.Name, out)
	}
	state := containerState{exists: true, running: parts[0] == "true", image: parts[1]}
	if parts[2] != "" && parts[2] != "null" {
		if err := json.Unmarshal([]byte(parts[2]), &state.bindings); err != nil {
			return containerState{}, fmt.Errorf("local: inspect container %s: port bindings: %w", c.Name, err)
		}
	}
	return state, nil
}

// ensureContainer creates the container when it is missing and starts it
// when it is stopped. It refuses one that runs another image or publishes
// another port, whose data it would otherwise have to throw away.
func (p *Provisioner) ensureContainer(ctx context.Context, docker string, c *Container) error {
	state, err := p.inspect(ctx, docker, c)
	if err != nil {
		return err
	}
	if !state.exists {
		args := []string{"run", "--detach", "--name", c.Name}
		labels := make([]string, 0, len(c.Labels))
		for k, v := range c.Labels {
			labels = append(labels, k+"="+v)
		}
		sort.Strings(labels)
		for _, label := range labels {
			args = append(args, "--label", label)
		}
		for _, v := range c.Env {
			args = append(args, "--env", v.Name+"="+v.Value.(string))
		}
		if len(c.Command) > 0 {
			args = append(args, "--entrypoint", c.Command[0])
		}
		args = append(args, "--publish", fmt.Sprintf("%s:%d:%d", c.Host, c.HostPort, c.ContainerPort), c.Image)
		if len(c.Command) > 1 {
			args = append(args, c.Command[1:]...)
		}
		args = append(args, c.Args...)
		p.printf("create container %s from %s on %s:%d", c.Name, c.Image, c.Host, c.HostPort)
		if _, err := p.runner().Run(ctx, Command{Path: docker, Args: args}); err != nil {
			return fmt.Errorf("local: create container %s: %w", c.Name, err)
		}
		return nil
	}
	if diff := state.mismatch(c); diff != "" {
		return fmt.Errorf("local: container %s exists, but %s; remove it (docker rm --force --volumes %s, which deletes its data) and run again", c.Name, diff, c.Name)
	}
	if state.running {
		p.printf("container %s runs", c.Name)
		return nil
	}
	p.printf("start container %s", c.Name)
	if _, err := p.runner().Run(ctx, Command{Path: docker, Args: []string{"start", c.Name}}); err != nil {
		return fmt.Errorf("local: start container %s: %w", c.Name, err)
	}
	return nil
}

// noticeContainersOfNoCheckout prints how to remove each container of the
// environment that names no checkout: one an older superschematic created
// before each checkout's containers had names of their own (D30, amended),
// which holds the environment's data from then. The provisioner runs the
// checkout's containers in its place and never removes it, so its data
// stays until the person removes it. It says nothing when the environment's
// own containers name no checkout either, and nothing when Docker cannot
// list the containers: the notice is no step of the deploy.
func (p *Provisioner) noticeContainersOfNoCheckout(ctx context.Context, docker string, env *ir.ResolvedEnvironment, containers []*Container) {
	for _, c := range containers {
		if c.Labels[LabelCheckout] == "" {
			return
		}
	}
	out, err := p.runner().Run(ctx, Command{Path: docker, Args: []string{
		"container", "ls", "--all",
		"--filter", "label=" + LabelStack + "=" + env.Stack,
		"--filter", "label=" + LabelEnvironment + "=" + env.Environment,
		"--format", `{{.Names}}|{{.State}}|{{.Label "` + LabelCheckout + `"}}`,
	}})
	if err != nil {
		return
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		parts := strings.SplitN(line, "|", 3)
		if len(parts) != 3 || parts[0] == "" || parts[2] != "" {
			continue
		}
		name, state := parts[0], parts[1]
		remove := "docker rm --force --volumes " + name
		if state == "running" {
			p.printf("container %s of stack %s environment %s names no checkout: an older superschematic created it, and it still runs, maybe for another checkout's stack dev; this checkout runs its own containers, and once nothing uses the old one, %s removes it and its data", name, env.Stack, env.Environment, remove)
			continue
		}
		p.printf("container %s of stack %s environment %s names no checkout: an older superschematic created it, and this checkout runs its own containers instead; %s removes the old one and its data", name, env.Stack, env.Environment, remove)
	}
}

// waitContainer waits until a container is ready (containerReady): the
// Postgres container once Postgres answers on TCP, which it does only once
// the image's first-run initialization is done, and the storage emulator's
// once it answers its list of buckets.
func (p *Provisioner) waitContainer(ctx context.Context, docker string, c *Container) error {
	deadline := time.Now().Add(p.readyTimeout())
	for {
		err := p.containerReady(ctx, docker, c)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("local: container %s is not ready after %s: %w", c.Name, p.readyTimeout(), err)
		}
		if err := sleep(ctx, p.pollInterval()); err != nil {
			return err
		}
	}
}

// bucketExists asks the storage emulator whether the bucket exists.
func (p *Provisioner) bucketExists(ctx context.Context, b *Bucket) (bool, error) {
	code, err := p.runner().Get(ctx, b.Endpoint+StorageReadinessPath+"/"+b.Name)
	switch {
	case err != nil:
		return false, fmt.Errorf("local: look for bucket %s: %w", b.Name, err)
	case code == 200:
		return true, nil
	case code == 404:
		return false, nil
	}
	return false, fmt.Errorf("local: look for bucket %s: the storage emulator answers %d", b.Name, code)
}

// ensureBucket creates the bucket on the storage emulator when it is
// missing, through the emulator's JSON API.
func (p *Provisioner) ensureBucket(ctx context.Context, b *Bucket) error {
	exists, err := p.bucketExists(ctx, b)
	if err != nil {
		return err
	}
	if exists {
		p.printf("bucket %s exists", b.Name)
		return nil
	}
	body, err := json.Marshal(map[string]string{"name": b.Name})
	if err != nil {
		return err
	}
	p.printf("create bucket %s for %s", b.Name, b.Service)
	code, err := p.runner().Post(ctx, b.Endpoint+StorageReadinessPath+"?project="+StorageProject, body)
	switch {
	case err != nil:
		return fmt.Errorf("local: create bucket %s: %w", b.Name, err)
	case code == 409:
		return nil
	case code < 200 || code > 299:
		return fmt.Errorf("local: create bucket %s: the storage emulator answers %d", b.Name, code)
	}
	return nil
}

// databaseNamePattern is the shape of a database's name, checked again
// before it reaches a command.
var databaseNamePattern = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

func psql(docker string, c *Container, sql string) Command {
	return Command{Path: docker, Args: []string{
		"exec", c.Name, "psql", "--host", Loopback, "--port", strconv.Itoa(c.ContainerPort), "--username", PostgresUser,
		"--dbname", "postgres", "--tuples-only", "--no-align", "--command", sql,
	}}
}

func (p *Provisioner) databaseExists(ctx context.Context, docker string, c *Container, db *Database) (bool, error) {
	if !databaseNamePattern.MatchString(db.Name) {
		return false, fmt.Errorf("local: database name %q is not a lower-case identifier", db.Name)
	}
	out, err := p.runner().Run(ctx, psql(docker, c, "SELECT 1 FROM pg_database WHERE datname = '"+db.Name+"'"))
	if err != nil {
		return false, fmt.Errorf("local: look for database %s: %w", db.Name, err)
	}
	return strings.TrimSpace(string(out)) == "1", nil
}

// ensureDatabase creates the database when it is missing.
func (p *Provisioner) ensureDatabase(ctx context.Context, docker string, c *Container, db *Database) error {
	exists, err := p.databaseExists(ctx, docker, c, db)
	if err != nil {
		return err
	}
	if exists {
		p.printf("database %s exists", db.Name)
		return nil
	}
	p.printf("create database %s for %s", db.Name, db.Service)
	if _, err := p.runner().Run(ctx, Command{Path: docker, Args: []string{
		"exec", c.Name, "createdb", "--host", Loopback, "--port", strconv.Itoa(c.ContainerPort), "--username", PostgresUser, db.Name,
	}}); err != nil {
		return fmt.Errorf("local: create database %s: %w", db.Name, err)
	}
	return nil
}

// startServers builds each Go server's entrypoint module and each Rust
// server's crate, and installs the output root's Bun workspace once for
// the TypeScript servers, then starts each server, and waits until every
// one is ready. A server this provisioner already runs is stopped first.
func (p *Provisioner) startServers(ctx context.Context, req registry.ProvisionRequest, prog *Program, servers []*Server) error {
	if req.OutputRoot == "" {
		return errors.New("local: the request names no output root, where the build wrote each server's entrypoint module")
	}
	rt, err := p.effectiveRuntime(req.Environment)
	if err != nil {
		return err
	}
	if rt == RuntimeWorkerd {
		var native, workerdServers []*Server
		for _, s := range servers {
			if isWorkerdServer(s) {
				workerdServers = append(workerdServers, s)
			} else {
				native = append(native, s)
			}
		}
		if len(native) > 0 {
			if err := p.startNativeServers(ctx, req, prog, native); err != nil {
				return err
			}
		}
		if len(workerdServers) > 0 {
			if err := p.startWorkerdServers(ctx, req, prog, workerdServers); err != nil {
				return err
			}
		}
		return nil
	}
	return p.startNativeServers(ctx, req, prog, servers)
}

func (p *Provisioner) startNativeServers(ctx context.Context, req registry.ProvisionRequest, prog *Program, servers []*Server) error {
	envs := make([][]EnvVar, len(servers))
	for i, s := range servers {
		envs[i] = s.Env
	}
	secrets, err := p.secretsFor(req, envs)
	if err != nil {
		return err
	}
	tools := map[string]string{}
	for _, s := range servers {
		if tools[s.Language] == "" {
			if tools[s.Language], err = p.lookPath(toolOf(s.Language)); err != nil {
				return err
			}
		}
	}
	var builds []builtServer
	outputs, err := p.runOutputs(req, prog)
	if err != nil {
		return err
	}
	var binaries map[string]string
	for _, s := range servers {
		module, err := serverModule(req, s)
		if err != nil {
			return err
		}
		env, err := serverEnv(s, secrets, req.Parameters, outputs)
		if err != nil {
			return fmt.Errorf("local: %s %s: %w", s.what(), s.Deployable, err)
		}
		if s.Language == LanguageRust && binaries == nil {
			if binaries, err = rustBinaries(req.OutputRoot, prog); err != nil {
				return err
			}
		}
		b, err := p.buildServer(ctx, req, s, module, tools[s.Language], binaries[s.ID], false)
		if err != nil {
			return err
		}
		b.cmd.Env = env
		builds = append(builds, b)
	}
	k := key(req.Environment)
	for _, b := range builds {
		if err := p.startServer(k, req, b); err != nil {
			return err
		}
	}
	for _, b := range builds {
		if err := p.awaitServer(ctx, k, b.server); err != nil {
			return err
		}
	}
	return nil
}

// builtServer is a server whose code is built: the command that runs it.
type builtServer struct {
	server *Server
	cmd    Command

	// staged, when set, is the directory that holds a Topcoat app's binary
	// and its asset bundle until the app starts from it, moved to where
	// cmd.Path names it (Reload).
	staged string

	// fingerprint is what the command runs, which Watch keeps.
	fingerprint string
}

// serverModule is the directory of the server's entrypoint module.
func serverModule(req registry.ProvisionRequest, s *Server) (string, error) {
	module := filepath.Join(req.OutputRoot, filepath.FromSlash(s.Module))
	if info, err := os.Stat(module); err != nil || !info.IsDir() {
		return "", fmt.Errorf("local: %s %s: no entrypoint module at %s; the stack's build writes it (docs/stack-model.md, section 8.1)", s.what(), s.Deployable, module)
	}
	return module, nil
}

// buildServer builds the server whose entrypoint module is at module with
// tool, its language's, and returns it with the command that runs it, its
// environment left out. binary is the name a Rust server's crate gives its
// binary. With stage, a Topcoat app's asset bundle is staged, and the one
// the app runs with stays as it is.
func (p *Provisioner) buildServer(ctx context.Context, req registry.ProvisionRequest, s *Server, module, tool, binary string, stage bool) (builtServer, error) {
	b := builtServer{server: s, cmd: Command{Dir: module}}
	var err error
	switch s.Language {
	case LanguageTypeScript:
		if err := p.InstallWorkspace(ctx, req.OutputRoot, tool); err != nil {
			return b, err
		}
		b.cmd.Path, b.cmd.Args = tool, []string{TypeScriptEntrypoint}
		return b, nil
	case LanguageRust:
		if b.cmd.Path, err = p.buildRust(ctx, req, s.crate(), tool, binary); err != nil {
			return b, err
		}
		if s.Kind == "app" {
			if b.cmd.Path, b.staged, err = p.bundleAppAssets(ctx, req, s, b.cmd.Path, stage); err != nil {
				return b, err
			}
		}
		return b, nil
	}
	if b.cmd.Path, err = filepath.Abs(filepath.Join(req.Dir, filepath.FromSlash(s.Binary))); err != nil {
		return b, err
	}
	p.printf("build %s: go build %s", s.Deployable, s.Module)
	if err := p.runBuild(ctx, Command{Path: tool, Args: []string{"build", "-o", b.cmd.Path, "."}, Dir: module}, p.goBuildEnv(req)); err != nil {
		return b, fmt.Errorf("local: build %s %s: %w", s.what(), s.Deployable, err)
	}
	return b, nil
}

// startServer starts a built server, stopping first the one this
// provisioner runs in its place.
func (p *Provisioner) startServer(k string, req registry.ProvisionRequest, b builtServer) error {
	if p.Watch && b.fingerprint == "" {
		var err error
		if b.fingerprint, err = p.serverFingerprint(req, b); err != nil {
			return err
		}
	}
	if err := p.stopServer(k, b.server.ID); err != nil {
		return err
	}
	if b.server.Port != 0 && p.runner().PortInUse(b.server.Port) {
		return fmt.Errorf("local: %s %s: port %d is in use, by another program or a server an earlier run left behind; stop it, or give %s another port with its port setting", b.server.what(), b.server.Deployable, b.server.Port, b.server.Deployable)
	}
	if b.staged != "" {
		if err := placeStaged(b.staged, filepath.Dir(b.cmd.Path)); err != nil {
			return fmt.Errorf("local: app %s: %w", b.server.Deployable, err)
		}
	}
	c := p.out()
	stdout, stderr := c.writer(b.server.Deployable), c.writer(b.server.Deployable)
	cmd := b.cmd
	cmd.Stdout, cmd.Stderr = stdout, stderr
	proc, err := p.runner().Start(cmd)
	if err != nil {
		return fmt.Errorf("local: start %s %s: %w", b.server.what(), b.server.Deployable, err)
	}
	p.mu.Lock()
	if p.running == nil {
		p.running = map[string][]*runningServer{}
	}
	p.running[k] = append(p.running[k], &runningServer{server: b.server, proc: proc, output: []*prefixWriter{stdout, stderr}, fingerprint: b.fingerprint})
	p.mu.Unlock()
	if b.server.URL == "" {
		p.printf("start %s %s", b.server.what(), b.server.Deployable)
		return nil
	}
	p.printf("start %s on %s", b.server.Deployable, b.server.URL)
	return nil
}

// awaitServer waits until a started server is ready, and says so.
func (p *Provisioner) awaitServer(ctx context.Context, k string, s *Server) error {
	if err := p.waitReady(ctx, k, s); err != nil {
		return err
	}
	p.serverIsReady(k, s)
	if s.URL == "" {
		p.printf("%s %s is running", s.what(), s.Deployable)
		return nil
	}
	p.printf("%s is ready at %s", s.Deployable, s.URL)
	return nil
}

// TypeScriptEntrypoint is the file of a TypeScript server's entrypoint
// module that Bun runs (docs/stack-model.md, section 8.6).
const TypeScriptEntrypoint = "main.ts"

// toolOf is the executable that builds or runs a server written in
// language.
func toolOf(language string) string {
	switch language {
	case LanguageTypeScript:
		return "bun"
	case LanguageRust:
		return "cargo"
	}
	return "go"
}

// article is the indefinite article of what: "an app", "a worker".
func article(what string) string {
	if strings.HasPrefix(what, "a") {
		return "an"
	}
	return "a"
}

// rustCrate is the crate of a Rust server, worker or job: its node's ID,
// what it is, its deployable, and its entrypoint module, relative to the
// output root.
type rustCrate struct{ id, what, deployable, module string }

func (s *Server) crate() rustCrate { return rustCrate{s.ID, s.what(), s.Deployable, s.Module} }
func (j *Job) crate() rustCrate    { return rustCrate{j.ID, "job", j.Deployable, j.Module} }

// buildRust builds the crate of a Rust server, worker or job with `cargo
// build --release --locked` in its entrypoint module into the program
// directory's Cargo target directory, RustTargetDir, and returns the path
// of its binary there, target/release/<binary> (D57, D65). The target
// directory lies outside the deployable's directory, which each build of
// the stack empties, so a rebuild compiles only what changed, and every
// Rust deployable of the environment shares it, so the dependencies they
// share compile once. --locked builds the versions the crate's Cargo.lock
// pins, and refuses a crate with none or a stale one; --quiet leaves
// cargo's progress out of a failure, whose diagnostics reach the user in
// the error, as `go build`'s do.
func (p *Provisioner) buildRust(ctx context.Context, req registry.ProvisionRequest, c rustCrate, cargo, binary string) (string, error) {
	mode, err := p.rustCodegen()
	if err != nil {
		return "", err
	}
	module := filepath.Join(req.OutputRoot, filepath.FromSlash(c.module))
	if mode == RustCodegenCranelift {
		return p.buildRustCranelift(ctx, req, c, cargo, module, binary)
	}
	target, err := filepath.Abs(filepath.Join(req.Dir, RustTargetDir))
	if err != nil {
		return "", err
	}
	args := []string{"build", "--release", "--locked", "--quiet", "--target-dir", target}
	features, err := rustFeaturesOf(req.Environment, c.deployable)
	if err != nil {
		return "", err
	}
	if features != "" {
		args = append(args, "--features", features)
		p.printf("build %s: cargo build --release --locked --features %s in %s", c.deployable, features, c.module)
	} else {
		p.printf("build %s: cargo build --release --locked in %s", c.deployable, c.module)
	}
	if err := p.runBuild(ctx, Command{Path: cargo, Args: args, Dir: module}, nil); err != nil {
		return "", fmt.Errorf("local: build %s %s: %w", c.what, c.deployable, err)
	}
	return filepath.Join(target, "release", binary), nil
}

// rustCodegen is the codegen backend the provisioner builds Rust crates
// with: Provisioner.RustCodegen, else RustCodegenEnv's, else LLVM's.
func (p *Provisioner) rustCodegen() (string, error) {
	p.mu.Lock()
	rawMode := p.RustCodegen
	p.mu.Unlock()
	if rawMode == "" {
		rawMode = os.Getenv(RustCodegenEnv)
	}
	return ValidateRustCodegen(rawMode)
}

// rustFeaturesOf are the features, comma-separated, a Rust deployable's
// crate is built with beyond its defaults (RustFeatures): bucket-local
// for one with a bucket in a directory (#1088).
func rustFeaturesOf(env *ir.ResolvedEnvironment, deployable string) (string, error) {
	if env == nil {
		return "", nil
	}
	for _, d := range env.Deployables {
		if d == nil || d.Name != deployable {
			continue
		}
		features, err := RustFeatures(*d)
		if err != nil {
			return "", fmt.Errorf("local: %s %s: %w", d.Kind, d.Name, err)
		}
		return strings.Join(features, ","), nil
	}
	return "", nil
}

func (p *Provisioner) buildRustCranelift(ctx context.Context, req registry.ProvisionRequest, c rustCrate, cargo, module, binary string) (string, error) {
	target, err := filepath.Abs(filepath.Join(req.Dir, RustCraneliftTargetDir))
	if err != nil {
		return "", err
	}
	toolchain := strings.TrimSpace(os.Getenv(rustCraneliftToolchainEnv))
	if toolchain == "" {
		toolchain = DefaultRustCraneliftNightly
	}
	args := []string{
		"+" + toolchain,
		"build",
		"--locked",
		"--quiet",
		"--target-dir", target,
		"-Zcodegen-backend",
	}
	features, err := rustFeaturesOf(req.Environment, c.deployable)
	if err != nil {
		return "", err
	}
	if features != "" {
		args = append(args, "--features", features)
	}
	for _, pkg := range rustCraneliftLLVMPins(req.OutputRoot, module) {
		args = append(args, "--config", fmt.Sprintf("profile.dev.package.%s.codegen-backend=\"llvm\"", pkg))
	}
	cranelift := func(env []string) []string {
		env = setEnvVar(env, "CARGO_PROFILE_DEV_CODEGEN_BACKEND", "cranelift")
		env = setEnvVar(env, "CARGO_PROFILE_DEV_DEBUG", "0")
		if runtime.GOARCH == "arm64" {
			const abiFlag = "-Cunsafe-allow-abi-mismatch=target-feature"
			rustflags := getEnvVar(env, "RUSTFLAGS")
			if !strings.Contains(rustflags, abiFlag) {
				if rustflags != "" {
					rustflags += " "
				}
				rustflags += abiFlag
				env = setEnvVar(env, "RUSTFLAGS", rustflags)
			}
		}
		return env
	}
	p.printf("build %s: cargo +%s build --locked (cranelift) in %s", c.deployable, toolchain, c.module)
	if err := p.runBuild(ctx, Command{Path: cargo, Args: args, Dir: module}, cranelift); err != nil {
		return "", fmt.Errorf("local: build %s %s: %w", c.what, c.deployable, err)
	}
	return filepath.Join(target, "debug", binary), nil
}

func rustCraneliftLLVMPins(outputRoot, module string) []string {
	var data []byte
	for _, candidate := range []string{
		filepath.Join(outputRoot, "Cargo.lock"),
		filepath.Join(module, "Cargo.lock"),
	} {
		if b, err := os.ReadFile(candidate); err == nil {
			data = b
			break
		}
	}
	if len(data) == 0 {
		return nil
	}
	content := string(data)
	var pinned []string
	for _, pkg := range rustCraneliftLLVMPinnedCrates {
		if strings.Contains(content, fmt.Sprintf("name = %q", pkg)) {
			pinned = append(pinned, pkg)
		}
	}
	return pinned
}

func getEnvVar(env []string, key string) string {
	prefix := key + "="
	for _, entry := range env {
		if val, ok := strings.CutPrefix(entry, prefix); ok {
			return val
		}
	}
	return ""
}

func setEnvVar(env []string, key, value string) []string {
	prefix := key + "="
	for i, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			env[i] = prefix + value
			return env
		}
	}
	return append(env, prefix+value)
}

// rustBinaries returns the binary each Rust server, worker and job of the
// program builds, by its node's ID, as its crate's Cargo.toml names it
// (rustBinary). Every Rust deployable of the environment builds into one
// target directory, where two binaries of one name would be one file, so
// it refuses two whose crates name the same binary.
func rustBinaries(outputRoot string, prog *Program) (map[string]string, error) {
	var crates []rustCrate
	for _, s := range prog.Servers {
		if s.Language == LanguageRust {
			crates = append(crates, s.crate())
		}
	}
	for _, j := range prog.Jobs {
		if j.Language == LanguageRust {
			crates = append(crates, j.crate())
		}
	}
	binaries := map[string]string{}
	builtBy := map[string]rustCrate{}
	for _, c := range crates {
		name, err := rustBinary(filepath.Join(outputRoot, filepath.FromSlash(c.module)), c.what)
		if err != nil {
			return nil, fmt.Errorf("local: %s %s: %w", c.what, c.deployable, err)
		}
		if other, taken := builtBy[name]; taken {
			both := fmt.Sprintf("%s %s and %s %s", other.what, other.deployable, c.what, c.deployable)
			if other.what == c.what {
				both = fmt.Sprintf("%ss %s and %s", c.what, other.deployable, c.deployable)
			}
			return nil, fmt.Errorf("local: %s both build a binary named %s into one Cargo target directory, %s; name each crate's binary after its deployable", both, name, RustTargetDir)
		}
		builtBy[name] = c
		binaries[c.id] = name
	}
	return binaries, nil
}

// rustBinary returns the binary the Rust crate in dir, a server's, a
// job's or a worker's (what), builds, as its Cargo.toml names it: its one
// `[[bin]]`'s name, or else its package's, which is the name cargo gives
// the binary of src/main.rs.
func rustBinary(dir, what string) (string, error) {
	path := filepath.Join(dir, "Cargo.toml")
	var manifest struct {
		Package struct {
			Name string `toml:"name"`
		} `toml:"package"`
		Bin []struct {
			Name string `toml:"name"`
		} `toml:"bin"`
	}
	if _, err := toml.DecodeFile(path, &manifest); errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("no Cargo.toml in %s, the crate the stack's build writes for a Rust %s (D57, D65)", dir, what)
	} else if err != nil {
		return "", fmt.Errorf("read %s: %w", path, err)
	}
	name := manifest.Package.Name
	switch len(manifest.Bin) {
	case 0:
	case 1:
		name = manifest.Bin[0].Name
	default:
		return "", fmt.Errorf("%s declares %d binaries; %s %s's crate builds one", path, len(manifest.Bin), article(what), what)
	}
	if !binaryNamePattern.MatchString(name) {
		return "", fmt.Errorf("%s names no binary cargo builds: its [package] name, or its one [[bin]]'s, is %q", path, name)
	}
	return name, nil
}

// binaryNamePattern is the shape of a binary's name cargo accepts, and so
// a name that stays one file in the target directory.
var binaryNamePattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// InstallWorkspace installs the Bun workspace whose root is the output
// root, which links each TypeScript server to the generated packages and
// the implementations it imports, unless this provisioner installed it
// already. The build writes the root's package.json; the install writes
// the lockfile beside it, or brings the one there up to date, as an
// engineer's own bun install does, so the lockfile the project commits
// (D51, amended) follows the schemas through stack dev. It is not frozen:
// the generated CI's frozen install is what refuses a stale lockfile.
//
// A root built for one stack leaves out, with `!` patterns, the
// implementations and sites whose generated packages the stack's build
// did not write (tsgen.WorkspaceRoot; D51, amended). Bun drops from the
// lockfile what the manifest no longer names, so the install of such a
// partial workspace runs with --no-save: it installs the versions the
// lockfile pins and leaves it as it is, pinning the whole workspace, as
// the project commits it.
//
// After `bun install`, any directory-listed runtime provider package whose
// package.json omits the workspace's HTTP runtime package gets a symlink to
// the workspace's installed copy under its own node_modules, matching a
// server's Docker image (#807).
func (p *Provisioner) InstallWorkspace(ctx context.Context, outputRoot, bun string) error {
	p.mu.Lock()
	done := p.installed[outputRoot]
	p.mu.Unlock()
	if done {
		return nil
	}
	leftOut, err := tsgen.WorkspaceLeftOut(outputRoot)
	if err != nil {
		return fmt.Errorf("local: no Bun workspace at %s, whose package.json the stack's build writes for its TypeScript servers (docs/stack-model.md, section 8.6): %w", outputRoot, err)
	}
	args := []string{"install"}
	if len(leftOut) > 0 {
		args = append(args, "--no-save")
		p.printf("install the TypeScript workspace: bun install --no-save in %s, which leaves out %s, whose packages this output root lacks, and keeps its lockfile as it is", outputRoot, strings.Join(leftOut, ", "))
	} else {
		p.printf("install the TypeScript workspace: bun install in %s", outputRoot)
	}
	if err := p.runBuild(ctx, Command{Path: bun, Args: args, Dir: outputRoot}, nil); err != nil {
		return fmt.Errorf("local: install the TypeScript workspace at %s: %w", outputRoot, err)
	}
	if err := tsgen.LinkWorkspaceProviderRuntime(outputRoot); err != nil {
		return fmt.Errorf("local: link HTTP runtime into path providers for %s: %w", outputRoot, err)
	}
	p.mu.Lock()
	if p.installed == nil {
		p.installed = map[string]bool{}
	}
	p.installed[outputRoot] = true
	p.mu.Unlock()
	return nil
}

// runOutputs are the outputs a process's env references resolve against:
// the program's, and each key pair's, its private key included, read from
// the environment's state directory, where applying its infrastructure
// generated them.
func (p *Provisioner) runOutputs(req registry.ProvisionRequest, prog *Program) (map[string]map[string]any, error) {
	outputs := prog.outputs()
	if len(prog.SQLiteDatabases) > 0 {
		dir, err := stateDirOf(req.Backend)
		if err != nil {
			return nil, fmt.Errorf("local: environment %s has SQLite databases, but %w", req.Environment.Environment, err)
		}
		prog.sqliteOutputs(dir, outputs)
	}
	if len(prog.Directories) > 0 {
		dir, err := stateDirOf(req.Backend)
		if err != nil {
			return nil, fmt.Errorf("local: environment %s has buckets in directories, but %w", req.Environment.Environment, err)
		}
		prog.directoryOutputs(dir, outputs)
	}
	keys, err := p.keysFor(req, prog)
	if err != nil {
		return nil, err
	}
	for _, id := range slices.Sorted(maps.Keys(keys)) {
		key := keys[id].key
		private, err := json.Marshal(key)
		if err != nil {
			return nil, err
		}
		public, err := json.Marshal(key.Public())
		if err != nil {
			return nil, err
		}
		outputs[id] = map[string]any{"kid": key.Kid, "publicJwk": string(public), "privateJwk": string(private), "rotates": FormatRotates(keys[id].rotates)}
	}
	return outputs, nil
}

// goBuildEnv adds to a child's environment what `go build` runs a server
// module with. Each
// module stands alone, so a go.work above the output root, which does not
// list it, is off. The build writes no go.sum, so the module's own go.mod
// and go.sum may change: -mod=mod replaces any -mod in GOFLAGS. Only the
// server module's files change, never the implementation packages it
// requires. The request's BuildEnv comes last, so it wins: the CGO_LDFLAGS
// that point cgo's linker at the release's static archives (D47, amended).
// With Watch the binary holds no version control stamp, so a commit, or
// the work tree's first edit, changes no binary whose code it leaves as it
// was, and Reload keeps its process.
func (p *Provisioner) goBuildEnv(req registry.ProvisionRequest) func([]string) []string {
	return func(env []string) []string {
		var flags []string
		for _, flag := range strings.Fields(getEnvVar(env, "GOFLAGS")) {
			if !strings.HasPrefix(flag, "-mod=") {
				flags = append(flags, flag)
			}
		}
		flags = append(flags, "-mod=mod")
		if p.Watch {
			flags = append(flags, "-buildvcs=false")
		}
		env = append(env, "GOWORK=off", "GOFLAGS="+strings.Join(flags, " "))
		for _, name := range slices.Sorted(maps.Keys(req.BuildEnv)) {
			env = append(env, name+"="+req.BuildEnv[name])
		}
		return env
	}
}

// runBuild runs cmd, a build or install of the project's code: Go's build,
// cargo's (which runs every dependency's build script and procedural
// macros) or Bun's install (which runs their install scripts). Its
// environment is childenv's (D47): none of the credentials this process
// holds, a scratch home, and the toolchains' own homes kept; with, when
// not nil, adds what this build sets over it.
func (p *Provisioner) runBuild(ctx context.Context, cmd Command, with func([]string) []string) error {
	env, cleanup, err := childenv.Environ()
	if err != nil {
		return err
	}
	defer cleanup()
	if with != nil {
		env = with(env)
	}
	cmd.Env = env
	cmd.Group = p.Watch
	_, err = p.runner().Run(ctx, cmd)
	return err
}

// waitReady probes a server's readiness path until it answers 200. A
// process ready once it starts, a worker's (D53), is ready unless it has
// exited already.
func (p *Provisioner) waitReady(ctx context.Context, k string, s *Server) error {
	rs := p.find(k, s.ID)
	if rs == nil {
		return fmt.Errorf("local: %s %s is not running", s.what(), s.Deployable)
	}
	if s.Readiness == ReadinessStarted {
		select {
		case <-rs.proc.Done():
			return fmt.Errorf("local: %s %s exited as it started: %s", s.what(), s.Deployable, exitReason(rs.proc.Err()))
		default:
			return nil
		}
	}
	url := s.URL + s.Readiness
	if s.Readiness == ReadinessListening {
		url = s.URL
	}
	deadline := time.Now().Add(p.readyTimeout())
	for {
		select {
		case <-rs.proc.Done():
			return fmt.Errorf("local: %s %s exited before it was ready: %s", s.what(), s.Deployable, exitReason(rs.proc.Err()))
		default:
		}
		if s.Readiness == ReadinessListening {
			// An app is ready once it listens on its port (D78): a dial
			// alone, since a probe that listened could take the port from
			// the app as it binds it.
			if p.runner().Listens(s.Port) {
				return nil
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("local: %s %s does not listen at %s after %s; it listens on the port in %s", s.what(), s.Deployable, url, p.readyTimeout(), PortVariable)
			}
		} else {
			code, err := p.runner().Get(ctx, url)
			if err == nil && code == 200 {
				return nil
			}
			if time.Now().After(deadline) {
				reason := fmt.Sprintf("status %d", code)
				if err != nil {
					reason = err.Error()
				}
				return fmt.Errorf("local: %s %s is not ready at %s after %s: %s", s.what(), s.Deployable, url, p.readyTimeout(), reason)
			}
		}
		select {
		case <-rs.proc.Done():
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(p.pollInterval()):
		}
	}
}

func (p *Provisioner) find(k, id string) *runningServer {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, rs := range p.running[k] {
		if rs.server.ID == id {
			return rs
		}
	}
	return nil
}

// stopServer stops the server this provisioner runs as id, if it runs one.
func (p *Provisioner) stopServer(k, id string) error {
	p.mu.Lock()
	var rs *runningServer
	list := p.running[k]
	for i, candidate := range list {
		if candidate.server.ID == id {
			rs = candidate
			p.running[k] = slices.Delete(slices.Clone(list), i, i+1)
			break
		}
	}
	p.mu.Unlock()
	if rs == nil {
		return nil
	}
	return p.stop(rs)
}

// stopServers stops every server of an environment, the last started
// first, so callers stop before their callees.
func (p *Provisioner) stopServers(k string) error {
	p.mu.Lock()
	list := p.running[k]
	delete(p.running, k)
	p.mu.Unlock()
	var errs []error
	for i := len(list) - 1; i >= 0; i-- {
		errs = append(errs, p.stop(list[i]))
	}
	return errors.Join(errs...)
}

func (p *Provisioner) stop(rs *runningServer) error {
	p.mu.Lock()
	rs.stopping = true
	p.mu.Unlock()
	select {
	case <-rs.proc.Done():
	default:
		p.printf("stop %s", rs.server.Deployable)
	}
	err := rs.proc.Stop(p.stopTimeout())
	for _, w := range rs.output {
		w.Flush()
	}
	if err != nil {
		return fmt.Errorf("local: stop %s %s: %w", rs.server.what(), rs.server.Deployable, err)
	}
	return nil
}

// slotKey is a key slot's key pair and when it rotates.
type slotKey struct {
	key     JWK
	rotates time.Time
}

// keysFor reads every key pair of the environment from its state
// directory, where applying its infrastructure generated them, with the
// time each rotates.
func (p *Provisioner) keysFor(req registry.ProvisionRequest, prog *Program) (map[string]slotKey, error) {
	if len(prog.KeyPairs) == 0 {
		return nil, nil
	}
	dir, err := stateDirOf(req.Backend)
	if err != nil {
		return nil, fmt.Errorf("local: environment %s has key pairs, but %w", req.Environment.Environment, err)
	}
	keys := map[string]slotKey{}
	for _, k := range prog.KeyPairs {
		key, rotates, err := readSlot(dir, k.ID)
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("local: no key pair %s in %s; apply the environment's infrastructure first", k.ID, filepath.Join(dir, KeysDir))
		}
		if err != nil {
			return nil, err
		}
		keys[k.ID] = slotKey{key: key, rotates: rotates}
	}
	return keys, nil
}

// secretsFor reads the environment's secrets file when a server or a job
// reads a secret, given each one's env, and refuses a secret that has no
// value.
func (p *Provisioner) secretsFor(req registry.ProvisionRequest, envs [][]EnvVar) (map[string]string, error) {
	var ids []string
	for _, env := range envs {
		for _, v := range env {
			if v.Secret != "" && !slices.Contains(ids, v.Secret) {
				ids = append(ids, v.Secret)
			}
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	dir, err := stateDirOf(req.Backend)
	if err != nil {
		return nil, fmt.Errorf("local: environment %s reads secrets, but %w", req.Environment.Environment, err)
	}
	path := filepath.Join(dir, SecretsFile)
	secrets, err := ReadSecrets(path)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, id := range ids {
		if _, ok := secrets[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("local: environment %s has no value for secret %s: set each in %s, a line <Type>.<FIELD>=<value> per secret (%s=<value>)",
			req.Environment.Environment, strings.Join(missing, ", "), path, missing[0])
	}
	return secrets, nil
}

// serverEnv is a server process's whole environment: the variables it
// inherits, each of its env entries, and PORT.
func serverEnv(s *Server, secrets, params map[string]string, outputs map[string]map[string]any) ([]string, error) {
	env, err := processEnviron(s.Env, secrets, params, outputs)
	if err != nil {
		return nil, err
	}
	if s.Port == 0 {
		return env, nil // a worker's process listens on no port (D53)
	}
	return append(env, PortVariable+"="+strconv.Itoa(s.Port)), nil
}

// processEnviron is the environment of a server or a job process before
// any variable the platform sets itself: the variables it inherits,
// OpenTelemetry's among them, and each of its env entries, a secret read
// from secrets and a value with its references resolved.
func processEnviron(entries []EnvVar, secrets, params map[string]string, outputs map[string]map[string]any) ([]string, error) {
	var env []string
	for _, name := range inheritedVariables {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	var otel []string
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, otelPrefix) && name != otelServiceName {
			otel = append(otel, kv)
		}
	}
	slices.Sort(otel)
	env = append(env, otel...)
	for _, v := range entries {
		if v.Secret != "" {
			env = append(env, v.Name+"="+secrets[v.Secret])
			continue
		}
		value, err := resolveValue(v.Value, params, outputs)
		if err != nil {
			return nil, fmt.Errorf("env %s: %w", v.Name, err)
		}
		env = append(env, v.Name+"="+value)
	}
	return env, nil
}

// resolveValue renders a value as an environment variable's text: a string
// as it is, a number and a boolean as JSON writes them, a parameter as the
// run's value, an output as the program's, and a concatenation joined.
func resolveValue(v any, params map[string]string, outputs map[string]map[string]any) (string, error) {
	switch v := v.(type) {
	case nil:
		return "", nil
	case string:
		return v, nil
	case bool:
		return strconv.FormatBool(v), nil
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	case int:
		return strconv.Itoa(v), nil
	case ir.Parameter:
		value, ok := params[string(v)]
		if !ok {
			return "", fmt.Errorf("the run gives no value for parameter %s", v)
		}
		return value, nil
	case ir.Output:
		value, ok := outputs[v.Resource][v.Name]
		if !ok {
			return "", fmt.Errorf("resource %s has no output %s", v.Resource, v.Name)
		}
		return resolveValue(value, params, outputs)
	case ir.Concat:
		var b strings.Builder
		for _, part := range v {
			s, err := resolveValue(part, params, outputs)
			if err != nil {
				return "", err
			}
			b.WriteString(s)
		}
		return b.String(), nil
	}
	data, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
