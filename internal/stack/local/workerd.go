package local

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/workerdconfig"
)

const (
	workerdBundlesSubdir = "bundles"
	workerdDataSubdir    = "data"
	workerdConfigFile    = "config.capnp"
	workerdControlFile   = "control.json"
	workerdD1MapFile     = "d1-paths.json"
	workerdBundleScript  = "bundle.ts"
	workerdMainFile      = "main.js"
	workerdInputHashFile = ".input-hash"
)

// workerdControlInfo is persisted at <stateDir>/workerd/control.json while a
// local workerd instance is running so `stack run` from another terminal can
// trigger TypeScript jobs inside the live workerd process.
type workerdControlInfo struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

// runningWorkerd tracks the single `workerd serve --experimental` process
// running all TypeScript servers, workers, jobs and built static sites for one
// local environment.
type runningWorkerd struct {
	proc       Process
	output     []*prefixWriter
	stateDir   string
	controlURL string
	token      string

	// Active deployables accumulated across rollout waves.
	servers map[string]*Server
	jobs    map[string]*Job
	sites   map[string]workerdBuiltSite
}

type workerdBuiltSite struct {
	site *Site
	root string
}

// SetRuntime configures the TypeScript execution runtime ("bun" or "workerd")
// for local dev and local job runs (#1085).
func (p *Provisioner) SetRuntime(runtime string) {
	p.mu.Lock()
	p.Runtime = runtime
	p.mu.Unlock()
}

// effectiveRuntime resolves the active TypeScript runtime for env in
// precedence order: Provisioner.Runtime > SUPERSCHEMATIC_LOCAL_RUNTIME >
// env.Values["runtime"] > RuntimeBun.
func (p *Provisioner) effectiveRuntime(env *ir.ResolvedEnvironment) (string, error) {
	p.mu.Lock()
	raw := p.Runtime
	p.mu.Unlock()
	if strings.TrimSpace(raw) != "" {
		return ValidateRuntime(raw)
	}
	if envVal := strings.TrimSpace(os.Getenv(RuntimeEnv)); envVal != "" {
		return ValidateRuntime(envVal)
	}
	return EnvironmentRuntime(env), nil
}

// isWorkerdDeployable reports whether d executes as a TypeScript Worker inside
// local workerd mode (servers, jobs and queue/behavior workers; Go/Rust/Apps
// and Derivers continue running as native local processes).
func isWorkerdDeployable(d *ir.ResolvedDeployable) bool {
	if d == nil || !strings.EqualFold(d.Language, LanguageTypeScript) {
		return false
	}
	switch d.Kind {
	case ir.DeployableServer, ir.DeployableJob, ir.DeployableWorker:
		return true
	}
	return false
}

// isWorkerdServer reports whether a Program Server runs inside local workerd
// mode: TypeScript servers and workers (not derivers or apps).
func isWorkerdServer(s *Server) bool {
	if s == nil || s.Language != LanguageTypeScript {
		return false
	}
	return s.Kind == "" || s.Kind == "worker"
}

// needsStorageContainer reports whether prog's fake-gcs-server container is
// required under runtime rt. In workerd mode, when every Bucket consumer is a
// TypeScript deployable running on workerd, buckets run on workerd's native R2
// with no Docker container.
func needsStorageContainer(env *ir.ResolvedEnvironment, rt string) bool {
	if rt != RuntimeWorkerd || env == nil {
		return true
	}
	byName := deployablesByName(env)
	sawEdge := false
	for _, e := range env.Edges {
		if e == nil || e.Kind != ir.EdgeBucket {
			continue
		}
		sawEdge = true
		if !isWorkerdDeployable(byName[e.From]) {
			return true
		}
	}
	if !sawEdge {
		// No explicit bucket edge recorded: only require Docker if a non-TS
		// code deployable exists.
		for _, d := range env.Deployables {
			if d.Kind.RunsCode() && !isWorkerdDeployable(d) {
				return true
			}
		}
	}
	return false
}

// needsMemoryStoreContainer reports whether prog's Valkey container is
// required under runtime rt. In workerd mode, when every MemoryStore consumer
// is a TypeScript deployable running on workerd, memory stores run on the
// embedded MemoryStoreObject SQLite Durable Object with no Docker container.
func needsMemoryStoreContainer(env *ir.ResolvedEnvironment, rt string) bool {
	if rt != RuntimeWorkerd || env == nil {
		return true
	}
	byName := deployablesByName(env)
	sawEdge := false
	for _, e := range env.Edges {
		if e == nil || e.Kind != ir.EdgeMemoryStore {
			continue
		}
		sawEdge = true
		if !isWorkerdDeployable(byName[e.From]) {
			return true
		}
	}
	if !sawEdge {
		for _, d := range env.Deployables {
			if d.Kind.RunsCode() && !isWorkerdDeployable(d) {
				return true
			}
		}
	}
	return false
}

// skipContainer reports whether container id is replaced by native workerd
// storage under runtime rt.
func skipContainer(env *ir.ResolvedEnvironment, rt, containerID string) bool {
	if rt != RuntimeWorkerd {
		return false
	}
	switch containerID {
	case StorageContainer:
		return !needsStorageContainer(env, rt)
	case MemoryStoreContainer:
		return !needsMemoryStoreContainer(env, rt)
	}
	return false
}

func deployablesByName(env *ir.ResolvedEnvironment) map[string]*ir.ResolvedDeployable {
	out := map[string]*ir.ResolvedDeployable{}
	if env == nil {
		return out
	}
	for _, d := range env.Deployables {
		out[d.Name] = d
	}
	return out
}

// workerdBinary locates the `workerd` executable: Provisioner.Workerd,
// SUPERSCHEMATIC_WORKERD, PATH, or a repository-local fallback under
// runtime/http/typescript/test/workerd/node_modules/.bin/workerd.
func (p *Provisioner) workerdBinary(repoRoot string) (string, error) {
	if p.Workerd != "" {
		return p.Workerd, nil
	}
	if envPath := strings.TrimSpace(os.Getenv(WorkerdEnv)); envPath != "" {
		return envPath, nil
	}
	if found, err := p.runner().LookPath("workerd"); err == nil {
		return found, nil
	}
	var candidates []string
	if repoRoot != "" {
		candidates = append(candidates, filepath.Join(repoRoot, "runtime", "http", "typescript", "test", "workerd", "node_modules", ".bin", "workerd"))
	}
	if cwd, err := os.Getwd(); err == nil {
		dir := cwd
		for i := 0; i < 6; i++ {
			candidates = append(candidates, filepath.Join(dir, "runtime", "http", "typescript", "test", "workerd", "node_modules", ".bin", "workerd"))
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	for _, c := range candidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("local: workerd is not on PATH and %s is not set; install workerd (https://workerd.dev) or set %s to its binary path to run stack dev with --runtime workerd", WorkerdEnv, WorkerdEnv)
}

// workerdD1Path returns the materialized D1 SQLite file path for service under
// stateDir if recorded in <stateDir>/workerd/d1-paths.json and present on disk.
func workerdD1Path(stateDir, service string) (string, bool) {
	if stateDir == "" || service == "" {
		return "", false
	}
	data, err := os.ReadFile(filepath.Join(stateDir, WorkerdDir, workerdD1MapFile))
	if err != nil {
		return "", false
	}
	var mapping map[string]string
	if err := json.Unmarshal(data, &mapping); err != nil {
		return "", false
	}
	rel, ok := mapping[service]
	if !ok || rel == "" {
		return "", false
	}
	abs := rel
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(stateDir, filepath.FromSlash(rel))
	}
	if _, err := os.Stat(abs); err != nil {
		return "", false
	}
	return abs, true
}

// ensureWorkerdD1Files materializes each SQLite database's underlying SQLite
// file inside <stateDir>/workerd/data/d1/D1Database/ using a fast one-shot
// `workerd test --experimental` probe, and records the service -> relative path
// mapping in <stateDir>/workerd/d1-paths.json so `superschematic-migrate` and
// the dev console read and migrate the exact SQLite file D1 serves.
func (p *Provisioner) ensureWorkerdD1Files(ctx context.Context, req registry.ProvisionRequest, dbs []*SQLiteDatabase) error {
	if len(dbs) == 0 {
		return nil
	}
	stateDir, err := stateDirOf(req.Backend)
	if err != nil {
		return fmt.Errorf("local: environment %s has SQLite databases, but %w", req.Environment.Environment, err)
	}
	workDir := filepath.Join(stateDir, WorkerdDir)
	d1DataDir := filepath.Join(workDir, workerdDataSubdir, "d1")
	d1ObjectDir := filepath.Join(d1DataDir, "D1Database")
	if err := os.MkdirAll(d1DataDir, 0o755); err != nil {
		return fmt.Errorf("local: create workerd D1 directory: %w", err)
	}
	mapPath := filepath.Join(workDir, workerdD1MapFile)
	mapping := map[string]string{}
	if data, err := os.ReadFile(mapPath); err == nil {
		_ = json.Unmarshal(data, &mapping)
	}

	var missing []*SQLiteDatabase
	for _, db := range dbs {
		if path, ok := workerdD1Path(stateDir, db.Service); ok && path != "" {
			continue
		}
		missing = append(missing, db)
	}
	if len(missing) == 0 {
		return nil
	}

	workerdBin, err := p.workerdBinary(req.RepositoryRoot)
	if err != nil {
		return err
	}

	listD1Files := func() map[string]bool {
		out := map[string]bool{}
		entries, err := os.ReadDir(d1ObjectDir)
		if err != nil {
			return out
		}
		for _, e := range entries {
			name := e.Name()
			if !e.IsDir() && strings.HasSuffix(name, ".sqlite") && name != "metadata.sqlite" {
				out[name] = true
			}
		}
		return out
	}

	probeDir := filepath.Join(workDir, "d1-init")
	if err := os.MkdirAll(probeDir, 0o755); err != nil {
		return fmt.Errorf("local: create workerd D1 init directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(probeDir) }()

	probeJS := filepath.Join(probeDir, "probe.js")
	if err := os.WriteFile(probeJS, []byte("export default { async test(ctrl, env) { await env.DB.prepare('SELECT 1').run(); } };\n"), 0o644); err != nil {
		return err
	}

	for _, db := range missing {
		before := listD1Files()
		propsJSON, _ := json.Marshal(map[string]string{"database": db.Service})
		capnp := fmt.Sprintf(`using Workerd = import "/workerd/workerd.capnp";
const config :Workerd.Config = (
  services = [
    (name = "d1-storage", disk = (path = %s, writable = true)),
    (name = "d1", worker = (
      modules = [(name = "d1.js", bundled = "/workerd/d1.js")],
      compatibilityDate = %s,
      durableObjectNamespaces = [(className = "D1Database", uniqueKey = "D1Database", enableSql = true)],
      durableObjectStorage = (localDisk = "d1-storage"),
      bindings = [(name = "DATABASE", durableObjectNamespace = "D1Database")],
    )),
    (name = "probe", worker = (
      modules = [(name = "probe.js", esModule = embed "probe.js")],
      compatibilityDate = %s,
      bindings = [
        (name = "DB", wrapped = (moduleName = "cloudflare-internal:d1-api", innerBindings = [(name = "fetcher", service = (name = "d1", props = (json = %s)))])),
      ],
    )),
  ],
);
`, capnpQuote(filepath.ToSlash(d1DataDir)), capnpQuote(workerdInternalCompatDate), capnpQuote(workerdCompatDate), capnpQuote(string(propsJSON)))
		cfgPath := filepath.Join(probeDir, "init.capnp")
		if err := os.WriteFile(cfgPath, []byte(capnp), 0o644); err != nil {
			return err
		}
		if _, err := p.runner().Run(ctx, Command{
			Path: workerdBin,
			Args: []string{"test", "--experimental", cfgPath},
			Dir:  probeDir,
			Env:  os.Environ(),
		}); err != nil {
			return fmt.Errorf("local: initialize workerd D1 database %s: %w", db.Service, err)
		}
		after := listD1Files()
		var created string
		for _, name := range slices.Sorted(maps.Keys(after)) {
			if !before[name] {
				created = name
				break
			}
		}
		if created == "" {
			// File already existed before this run (e.g. d1-paths.json was removed);
			// pick the unique unmapped sqlite file if there is one.
			mapped := map[string]bool{}
			for _, rel := range mapping {
				mapped[filepath.Base(rel)] = true
			}
			var unmapped []string
			for _, name := range slices.Sorted(maps.Keys(after)) {
				if !mapped[name] {
					unmapped = append(unmapped, name)
				}
			}
			if len(unmapped) == 1 {
				created = unmapped[0]
			}
		}
		if created == "" {
			return fmt.Errorf("local: initialize workerd D1 database %s: no SQLite file found in %s", db.Service, d1ObjectDir)
		}
		absPath := filepath.Join(d1ObjectDir, created)
		relPath, err := filepath.Rel(stateDir, absPath)
		if err != nil {
			relPath = absPath
		}
		mapping[db.Service] = filepath.ToSlash(relPath)
		p.printf("create database %s: %s, a workerd D1 SQLite database", db.Service, absPath)
	}

	encoded, err := json.MarshalIndent(mapping, "", "  ")
	if err != nil {
		return err
	}
	encoded = append(encoded, '\n')
	if err := os.WriteFile(mapPath, encoded, 0o644); err != nil {
		return fmt.Errorf("local: write workerd D1 path map: %w", err)
	}
	return nil
}

// bundleWorkerdDeployable bundles a TypeScript server, job or worker into
// <stateDir>/workerd/bundles/<deployable>/ using `bun bundle.ts`, skipping
// work when the input hash matches the previous bundle.
func (p *Provisioner) bundleWorkerdDeployable(ctx context.Context, req registry.ProvisionRequest, bun, deployable, moduleRel, stateDir string) (string, []workerdModule, error) {
	moduleDir := filepath.Join(req.OutputRoot, filepath.FromSlash(moduleRel))
	bundleScript := filepath.Join(moduleDir, workerdBundleScript)
	if info, err := os.Stat(bundleScript); err != nil || info.IsDir() {
		return "", nil, fmt.Errorf("local: %s: no %s in %s; rebuild the stack with --runtime workerd or set local: { runtime: %q } in the stack schema", deployable, workerdBundleScript, moduleDir, RuntimeWorkerd)
	}
	workDir := filepath.Join(stateDir, WorkerdDir)
	bundleDir := filepath.Join(workDir, workerdBundlesSubdir, deployable)
	inputHash := workerdBundleInputHash(req.OutputRoot, moduleDir)
	hashFile := filepath.Join(bundleDir, workerdInputHashFile)
	mainJS := filepath.Join(bundleDir, workerdMainFile)
	cached := false
	if inputHash != "" {
		if prev, err := os.ReadFile(hashFile); err == nil && strings.TrimSpace(string(prev)) == inputHash {
			if info, err := os.Stat(mainJS); err == nil && !info.IsDir() {
				cached = true
			}
		}
	}
	if !cached {
		if err := os.RemoveAll(bundleDir); err != nil {
			return "", nil, fmt.Errorf("local: reset workerd bundle %s: %w", deployable, err)
		}
		if err := os.MkdirAll(filepath.Dir(bundleDir), 0o755); err != nil {
			return "", nil, fmt.Errorf("local: create workerd bundles directory: %w", err)
		}
		p.printf("bundle %s: bun %s (%s)", deployable, workerdBundleScript, moduleRel)
		if _, err := p.runner().Run(ctx, Command{
			Path: bun,
			Args: []string{workerdBundleScript, bundleDir},
			Dir:  moduleDir,
			Env:  os.Environ(),
		}); err != nil {
			return "", nil, fmt.Errorf("local: bundle %s for workerd: %w", deployable, err)
		}
		if inputHash != "" {
			_ = os.WriteFile(hashFile, []byte(inputHash+"\n"), 0o644)
		}
	}
	modules, err := readWorkerdBundleModules(workDir, bundleDir)
	if err != nil {
		return "", nil, fmt.Errorf("local: bundle %s: %w", deployable, err)
	}
	return bundleDir, modules, nil
}

// readWorkerdBundleModules lists main.js first followed by any *.wasm modules
// in bundleDir, with paths relative to workDir.
func readWorkerdBundleModules(workDir, bundleDir string) ([]workerdModule, error) {
	mainPath := filepath.Join(bundleDir, workerdMainFile)
	if info, err := os.Stat(mainPath); err != nil || info.IsDir() {
		return nil, fmt.Errorf("bundle wrote no %s in %s", workerdMainFile, bundleDir)
	}
	relMain, err := filepath.Rel(workDir, mainPath)
	if err != nil {
		relMain = mainPath
	}
	modules := []workerdModule{{Name: workerdMainFile, Path: filepath.ToSlash(relMain)}}
	entries, err := os.ReadDir(bundleDir)
	if err != nil {
		return nil, err
	}
	var wasmNames []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".wasm") {
			wasmNames = append(wasmNames, e.Name())
		}
	}
	slices.Sort(wasmNames)
	for _, name := range wasmNames {
		p := filepath.Join(bundleDir, name)
		rel, err := filepath.Rel(workDir, p)
		if err != nil {
			rel = p
		}
		modules = append(modules, workerdModule{Name: name, Path: filepath.ToSlash(rel), Wasm: true})
	}
	return modules, nil
}

// workerdBundleInputHash computes a deterministic SHA-256 digest of moduleDir
// plus any workspace-linked dependencies' source files and root manifests so
// unchanged deployables skip re-bundling across `stack dev` restarts while
// edits to implementation packages invalidate immediately.
func workerdBundleInputHash(outputRoot, moduleDir string) string {
	h := sha256.New()
	hashFile := func(label, path string) {
		data, err := os.ReadFile(path)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(h, "F:%s:%d\n", label, len(data))
		_, _ = h.Write(data)
	}
	hashTree := func(prefix, root string) {
		var files []string
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				base := d.Name()
				if base == "node_modules" || base == ".git" || base == "dist" {
					return filepath.SkipDir
				}
				return nil
			}
			files = append(files, p)
			return nil
		})
		slices.Sort(files)
		for _, f := range files {
			rel, _ := filepath.Rel(root, f)
			hashFile(prefix+"/"+filepath.ToSlash(rel), f)
		}
	}
	hashTree("mod", moduleDir)
	hashFile("root/package.json", filepath.Join(outputRoot, "package.json"))
	hashFile("root/bun.lock", filepath.Join(outputRoot, "bun.lock"))

	// Follow workspace/local dependencies declared in moduleDir/package.json so
	// implementation edits invalidate the bundle cache.
	pkgData, err := os.ReadFile(filepath.Join(moduleDir, "package.json"))
	if err == nil {
		var pkg struct {
			Dependencies map[string]string `json:"dependencies"`
		}
		if json.Unmarshal(pkgData, &pkg) == nil {
			for _, dep := range slices.Sorted(maps.Keys(pkg.Dependencies)) {
				spec := pkg.Dependencies[dep]
				if !strings.HasPrefix(spec, "workspace:") && !strings.HasPrefix(spec, "file:") {
					continue
				}
				link := filepath.Join(outputRoot, "node_modules", filepath.FromSlash(dep))
				if resolved, err := filepath.EvalSymlinks(link); err == nil {
					hashTree("dep/"+dep, resolved)
				}
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ensureWorkerdState returns (creating if absent) the runningWorkerd entry for
// environment key k.
func (p *Provisioner) ensureWorkerdState(k, stateDir string) *runningWorkerd {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.workerd == nil {
		p.workerd = map[string]*runningWorkerd{}
	}
	rw := p.workerd[k]
	if rw == nil {
		rw = &runningWorkerd{
			stateDir: stateDir,
			servers:  map[string]*Server{},
			jobs:     map[string]*Job{},
			sites:    map[string]workerdBuiltSite{},
		}
		p.workerd[k] = rw
	}
	return rw
}

// startWorkerdServers bundles TypeScript servers/workers in servers, updates
// the environment's shared workerd process, and waits for readiness on each
// HTTP server port.
func (p *Provisioner) startWorkerdServers(ctx context.Context, req registry.ProvisionRequest, prog *Program, servers []*Server) error {
	if len(servers) == 0 {
		return nil
	}
	stateDir, err := stateDirOf(req.Backend)
	if err != nil {
		return fmt.Errorf("local: workerd runtime requires a state directory: %w", err)
	}
	k := key(req.Environment)
	rw := p.ensureWorkerdState(k, stateDir)
	p.mu.Lock()
	for _, s := range servers {
		rw.servers[s.Deployable] = s
	}
	p.mu.Unlock()
	if err := p.syncWorkerd(ctx, req, prog); err != nil {
		return err
	}
	for _, s := range servers {
		if s.URL == "" {
			p.printf("%s %s is running (workerd)", s.what(), s.Deployable)
			continue
		}
		p.printf("%s is ready at %s (workerd)", s.Deployable, s.URL)
	}
	return nil
}

// registerWorkerdJob bundles a TypeScript job and adds it to the environment's
// workerd process so scheduled runs, onDeploy runs, console "Run now" and
// `stack run` invoke its `scheduled.ts` entrypoint.
func (p *Provisioner) registerWorkerdJob(ctx context.Context, req registry.ProvisionRequest, prog *Program, j *Job) error {
	stateDir, err := stateDirOf(req.Backend)
	if err != nil {
		return fmt.Errorf("local: workerd runtime requires a state directory: %w", err)
	}
	k := key(req.Environment)
	rw := p.ensureWorkerdState(k, stateDir)
	p.mu.Lock()
	rw.jobs[j.Deployable] = j
	p.mu.Unlock()
	return p.syncWorkerd(ctx, req, prog)
}

// registerWorkerdSite registers a built static site to be served natively via
// workerd AssetsService + embedded site.js and reloads the environment's
// workerd process.
func (p *Provisioner) registerWorkerdSite(ctx context.Context, req registry.ProvisionRequest, prog *Program, s *Site, root string) error {
	stateDir, err := stateDirOf(req.Backend)
	if err != nil {
		return fmt.Errorf("local: workerd runtime requires a state directory: %w", err)
	}
	k := key(req.Environment)
	rw := p.ensureWorkerdState(k, stateDir)
	p.mu.Lock()
	rw.sites[s.Deployable] = workerdBuiltSite{site: s, root: root}
	p.mu.Unlock()
	return p.syncWorkerd(ctx, req, prog)
}

// syncWorkerd bundles any active TypeScript deployables, writes config.capnp
// and embedded scripts into <stateDir>/workerd/, restarts the shared `workerd
// serve --experimental` process, waits for readiness on control and all active
// TS server/site ports, and writes control.json.
func (p *Provisioner) syncWorkerd(ctx context.Context, req registry.ProvisionRequest, prog *Program) error {
	if req.OutputRoot == "" {
		return errors.New("local: the request names no output root, where the build wrote each deployable's entrypoint module")
	}
	stateDir, err := stateDirOf(req.Backend)
	if err != nil {
		return fmt.Errorf("local: workerd runtime requires a state directory: %w", err)
	}
	k := key(req.Environment)
	p.mu.Lock()
	rw := p.workerd[k]
	if rw == nil {
		p.mu.Unlock()
		return nil
	}
	servers := make([]*Server, 0, len(rw.servers))
	for _, name := range slices.Sorted(maps.Keys(rw.servers)) {
		servers = append(servers, rw.servers[name])
	}
	jobs := make([]*Job, 0, len(rw.jobs))
	for _, name := range slices.Sorted(maps.Keys(rw.jobs)) {
		jobs = append(jobs, rw.jobs[name])
	}
	sites := make([]workerdBuiltSite, 0, len(rw.sites))
	for _, name := range slices.Sorted(maps.Keys(rw.sites)) {
		sites = append(sites, rw.sites[name])
	}
	p.mu.Unlock()

	if len(servers) == 0 && len(jobs) == 0 && len(sites) == 0 {
		return nil
	}

	bun, err := p.lookPath("bun")
	if err != nil {
		return err
	}
	if err := p.installWorkspace(ctx, req.OutputRoot, bun); err != nil {
		return err
	}
	workerdBin, err := p.workerdBinary(req.RepositoryRoot)
	if err != nil {
		return err
	}

	// Collect all secrets needed across active TS servers and jobs.
	var envSets [][]EnvVar
	for _, s := range servers {
		envSets = append(envSets, s.Env)
	}
	for _, j := range jobs {
		envSets = append(envSets, j.Env)
	}
	secrets, err := p.secretsFor(req, envSets)
	if err != nil {
		return err
	}
	outputs, err := p.runOutputs(req, prog)
	if err != nil {
		return err
	}

	workDir := filepath.Join(stateDir, WorkerdDir)
	dataDir := filepath.Join(workDir, workerdDataSubdir)
	for _, sub := range []string{workDir, dataDir, filepath.Join(dataDir, "d1"), filepath.Join(dataDir, "do"), filepath.Join(dataDir, "r2"), filepath.Join(dataDir, "workflows"), filepath.Join(dataDir, "cron")} {
		if err := os.MkdirAll(sub, 0o755); err != nil {
			return fmt.Errorf("local: create workerd directory %s: %w", sub, err)
		}
	}

	// Bundle each active TS server, worker, and job.
	modulesByDeployable := map[string][]workerdModule{}
	for _, s := range servers {
		_, mods, err := p.bundleWorkerdDeployable(ctx, req, bun, s.Deployable, s.Module, stateDir)
		if err != nil {
			return err
		}
		modulesByDeployable[s.Deployable] = mods
	}
	for _, j := range jobs {
		_, mods, err := p.bundleWorkerdDeployable(ctx, req, bun, j.Deployable, j.Module, stateDir)
		if err != nil {
			return err
		}
		modulesByDeployable[j.Deployable] = mods
	}

	// Stop any previous workerd process for this environment before checking
	// ports and starting the updated graph.
	if err := p.stopWorkerdProcess(k); err != nil {
		return err
	}

	// Verify ports are free before spawning workerd.
	for _, s := range servers {
		if s.Port != 0 && p.runner().PortInUse(s.Port) {
			return fmt.Errorf("local: %s %s: port %d is in use, by another program or a server an earlier run left behind; stop it, or give %s another port with its port setting", s.what(), s.Deployable, s.Port, s.Deployable)
		}
	}
	for _, st := range sites {
		if st.site.Port != 0 && p.runner().PortInUse(st.site.Port) {
			return fmt.Errorf("local: site %s: port %d is in use, by another program or a site an earlier run left behind; stop it, or give %s another port with its port setting", st.site.Deployable, st.site.Port, st.site.Deployable)
		}
	}

	controlPort, err := findFreeLoopbackPort()
	if err != nil {
		return fmt.Errorf("local: allocate workerd control port: %w", err)
	}
	controlToken, err := randomHexToken(24)
	if err != nil {
		return fmt.Errorf("local: generate workerd control token: %w", err)
	}

	spec, secretEnv, err := buildWorkerdSpec(req, prog, workDir, dataDir, controlPort, controlToken, servers, jobs, sites, modulesByDeployable, secrets, outputs)
	if err != nil {
		return err
	}

	// Write embedded helper scripts beside config.capnp.
	if spec.HasMemoryStore {
		if err := os.WriteFile(filepath.Join(workDir, "memorystore-object.js"), []byte(workerdconfig.MemoryStoreObjectScript), 0o644); err != nil {
			return fmt.Errorf("local: write memorystore-object.js: %w", err)
		}
	}
	if len(spec.Sites) > 0 {
		if err := os.WriteFile(filepath.Join(workDir, "site.js"), []byte(workerdconfig.SiteScript), 0o644); err != nil {
			return fmt.Errorf("local: write site.js: %w", err)
		}
	}
	if err := os.WriteFile(filepath.Join(workDir, "control.js"), []byte(workerdControlScript), 0o644); err != nil {
		return fmt.Errorf("local: write control.js: %w", err)
	}

	capnpText, err := renderWorkerdCapnp(spec)
	if err != nil {
		return fmt.Errorf("local: render workerd config: %w", err)
	}
	cfgPath := filepath.Join(workDir, workerdConfigFile)
	if err := os.WriteFile(cfgPath, []byte(capnpText), 0o644); err != nil {
		return fmt.Errorf("local: write %s: %w", cfgPath, err)
	}

	// Build process env: inherited OS env + WORKERD_SECRET_* (secrets never touch disk).
	procEnv := append(os.Environ(), secretEnv...)
	c := p.out()
	stdout, stderr := c.writer("workerd"), c.writer("workerd")
	proc, err := p.runner().Start(Command{
		Path:   workerdBin,
		Args:   []string{"serve", "--experimental", cfgPath},
		Dir:    workDir,
		Env:    procEnv,
		Stdout: stdout,
		Stderr: stderr,
	})
	if err != nil {
		return fmt.Errorf("local: start workerd: %w", err)
	}

	controlURL := fmt.Sprintf("http://%s:%d", Loopback, controlPort)
	p.mu.Lock()
	rw.proc = proc
	rw.output = []*prefixWriter{stdout, stderr}
	rw.controlURL = controlURL
	rw.token = controlToken
	p.mu.Unlock()

	// Wait for internal control endpoint and every active HTTP server port.
	if err := p.waitWorkerdURL(ctx, proc, controlURL+"/healthz", "workerd control"); err != nil {
		_ = p.stopWorkerdProcess(k)
		return err
	}
	for _, s := range servers {
		if s.Port == 0 || s.Readiness == ReadinessStarted {
			continue
		}
		if err := p.waitWorkerdURL(ctx, proc, s.URL+s.Readiness, s.Deployable); err != nil {
			_ = p.stopWorkerdProcess(k)
			return err
		}
	}
	for _, st := range sites {
		if st.site.Port == 0 {
			continue
		}
		if err := p.waitWorkerdURL(ctx, proc, st.site.URL+"/__superschematic/config.json", "site "+st.site.Deployable); err != nil {
			_ = p.stopWorkerdProcess(k)
			return err
		}
	}

	// Persist control.json so `stack run` from another terminal can reach the live process.
	ctrlData, err := json.Marshal(workerdControlInfo{URL: controlURL, Token: controlToken})
	if err == nil {
		_ = os.WriteFile(filepath.Join(workDir, workerdControlFile), append(ctrlData, '\n'), 0o600)
	}
	return nil
}

// buildWorkerdSpec translates the active local Program deployables, edges,
// resolved outputs and secrets into a deterministic workerdSpec plus the
// WORKERD_SECRET_* process env variables.
func buildWorkerdSpec(
	req registry.ProvisionRequest,
	prog *Program,
	workDir, dataDir string,
	controlPort int,
	controlToken string,
	servers []*Server,
	jobs []*Job,
	sites []workerdBuiltSite,
	modulesByDeployable map[string][]workerdModule,
	secrets map[string]string,
	outputs map[string]map[string]any,
) (workerdSpec, []string, error) {
	env := req.Environment
	spec := workerdSpec{
		WorkDir:      workDir,
		DataDir:      dataDir,
		ControlPort:  controlPort,
		ControlToken: controlToken,
	}

	byName := deployablesByName(env)
	edgesByID := map[string]*ir.Edge{}
	for _, e := range env.Edges {
		edgesByID[e.ID] = e
	}
	serverByDeployable := map[string]*Server{}
	for _, s := range prog.Servers {
		serverByDeployable[s.Deployable] = s
	}
	tsActiveServers := map[string]bool{}
	for _, s := range servers {
		if s.Port > 0 {
			tsActiveServers[s.Deployable] = true
		}
	}

	secretSet := map[string]workerdSecret{}
	secretEnvMap := map[string]string{}
	externalSet := map[string]workerdExternal{}

	// Collect OTEL_* variables from host environment (excluding OTEL_SERVICE_NAME,
	// matching processEnviron).
	otelVars := map[string]string{}
	for _, kv := range os.Environ() {
		name, val, ok := strings.Cut(kv, "=")
		if ok && strings.HasPrefix(name, otelPrefix) && name != otelServiceName {
			otelVars[name] = val
		}
	}

	// Map active TS queue/behavior workers so writers receive QUEUE_WAKES and
	// workflow bindings to wake them immediately on enqueue.
	type activeDrainer struct {
		deployable   string
		workflowName string
		wakeBinding  string
		database     string
		queues       []string
	}
	var drainers []activeDrainer
	for _, s := range servers {
		if s.Kind != "worker" {
			continue
		}
		d := byName[s.Deployable]
		if d == nil || d.Worker == nil {
			continue
		}
		queues := d.Worker.Queues
		if len(queues) == 0 && d.Worker.Queue != "" {
			queues = []string{d.Worker.Queue}
		}
		drainers = append(drainers, activeDrainer{
			deployable:   s.Deployable,
			workflowName: capnpServiceID("wake-", s.Deployable),
			wakeBinding:  workerdWakeBinding(s.Deployable),
			database:     d.Worker.Database,
			queues:       queues,
		})
	}

	translateDeployable := func(deployable, kind string, port int, entries []EnvVar) (workerdWorker, error) {
		svcPrefix := "srv-"
		if kind == "job" {
			svcPrefix = "job-"
		} else if kind == "worker" {
			svcPrefix = "wrk-"
		}
		w := workerdWorker{
			ServiceName:      capnpServiceID(svcPrefix, deployable),
			Deployable:       deployable,
			Kind:             kind,
			Port:             port,
			Modules:          modulesByDeployable[deployable],
			CompatDate:       workerdCompatDate,
			CompatFlags:      []string{"nodejs_compat"},
			TextBindings:     map[string]string{},
			SecretBindings:   map[string]string{},
			D1Bindings:       map[string]string{},
			R2Bindings:       map[string]string{},
			ServiceBindings:  map[string]string{},
			WorkflowBindings: map[string]string{},
		}
		for _, k := range slices.Sorted(maps.Keys(otelVars)) {
			w.TextBindings[k] = otelVars[k]
		}
		for _, v := range entries {
			if v.Secret != "" {
				w.SecretBindings[v.Name] = v.Secret
				envVar := workerdconfig.SecretEnvVar(v.Secret)
				secretSet[v.Secret] = workerdSecret{ID: v.Secret, EnvVar: envVar}
				secretEnvMap[envVar] = secrets[v.Secret]
				continue
			}
			val, err := resolveValue(v.Value, req.Parameters, outputs)
			if err != nil {
				return workerdWorker{}, fmt.Errorf("local: %s %s: env %s: %w", kind, deployable, v.Name, err)
			}
			w.TextBindings[v.Name] = val
		}

		// Convert derived local bindings to Workers runtime bindings.
		d := byName[deployable]
		connectedDBs := map[string]bool{}
		if d != nil {
			for _, b := range d.Bindings {
				if b.Source != ir.BindingDerived || b.Edge == "" {
					continue
				}
				e := edgesByID[b.Edge]
				if e == nil {
					continue
				}
				switch e.Kind {
				case ir.EdgeSQL:
					connectedDBs[e.Service.Name] = true
					target := byName[e.To]
					if target != nil && target.Platform == SQLitePlatform {
						delete(w.TextBindings, b.Field+"_URL")
						w.TextBindings[b.Field+"_D1_BINDING"] = b.Field
						w.TextBindings[b.Field+"_D1_DATABASE"] = e.Service.Name
						w.D1Bindings[b.Field] = e.Service.Name
						spec.HasD1 = true
					}
					// Postgres edges keep <FIELD>_URL for direct TCP via workersPostgresPool (#1084).
				case ir.EdgeBucket:
					bucketName := w.TextBindings[b.Field+"_NAME"]
					if bucketName == "" {
						bucketName = BucketName(e.Service.Name)
						w.TextBindings[b.Field+"_NAME"] = bucketName
					}
					delete(w.TextBindings, b.Field+"_ENDPOINT")
					w.TextBindings[b.Field+"_BINDING"] = b.Field
					w.R2Bindings[b.Field] = bucketName
					spec.HasR2 = true
				case ir.EdgeMemoryStore:
					delete(w.TextBindings, b.Field+"_URL")
					delete(w.TextBindings, b.Field+"_AUTH")
					w.TextBindings[b.Field+"_DURABLE_OBJECT_BINDING"] = b.Field
					w.TextBindings[b.Field+"_DURABLE_OBJECT_CLASS_NAME"] = "MemoryStoreObject"
					w.TextBindings[b.Field+"_DURABLE_OBJECT_SCRIPT_NAME"] = "memorystore"
					w.MemoryStoreBindings = append(w.MemoryStoreBindings, b.Field)
					spec.HasMemoryStore = true
				case ir.EdgeHTTP:
					if e.To == deployable {
						// Self-calls stay in-process in fetch.ts.
						continue
					}
					w.TextBindings[b.Field+"_BINDING_NAME"] = b.Field
					w.TextBindings[b.Field+"_BINDING_WORKER"] = e.To
					if tsActiveServers[e.To] {
						w.ServiceBindings[b.Field] = capnpServiceID("srv-", e.To)
					} else if callee := serverByDeployable[e.To]; callee != nil && callee.Port > 0 {
						extName := capnpServiceID("ext-", e.To)
						externalSet[extName] = workerdExternal{
							ServiceName: extName,
							Address:     fmt.Sprintf("%s:%d", Loopback, callee.Port),
						}
						w.ServiceBindings[b.Field] = extName
					}
				}
			}
		}
		slices.Sort(w.MemoryStoreBindings)

		// Attach Workflows & Crons for workers and jobs.
		if kind == "worker" {
			wfName := capnpServiceID("wake-", deployable)
			w.Workflows = append(w.Workflows, workerdWorkflow{Name: wfName, ClassName: ir.QueueWakeClass})
			w.Crons = []string{"* * * * *"}
		} else if kind == "job" {
			wfName := capnpServiceID("job-", deployable)
			w.Workflows = append(w.Workflows, workerdWorkflow{Name: wfName, ClassName: ir.JobRunClass})
		}

		// Wire QUEUE_WAKES for every active TS queue drainer on a DB this
		// deployable connects to.
		wakesByQueue := map[string][]map[string]any{}
		for _, dr := range drainers {
			if dr.deployable == deployable || !connectedDBs[dr.database] {
				continue
			}
			w.WorkflowBindings[dr.wakeBinding] = dr.workflowName
			for _, q := range dr.queues {
				qKey := dr.database + "/" + q
				wakesByQueue[qKey] = append(wakesByQueue[qKey], map[string]any{"binding": dr.wakeBinding})
			}
		}
		if len(wakesByQueue) > 0 {
			encoded, err := json.Marshal(wakesByQueue)
			if err != nil {
				return workerdWorker{}, err
			}
			w.TextBindings[ir.QueueWakesVariable] = string(encoded)
		}
		return w, nil
	}

	for _, s := range servers {
		kind := "server"
		if s.Kind == "worker" {
			kind = "worker"
		}
		w, err := translateDeployable(s.Deployable, kind, s.Port, s.Env)
		if err != nil {
			return workerdSpec{}, nil, err
		}
		spec.Workers = append(spec.Workers, w)
	}
	for _, j := range jobs {
		w, err := translateDeployable(j.Deployable, "job", 0, j.Env)
		if err != nil {
			return workerdSpec{}, nil, err
		}
		spec.Workers = append(spec.Workers, w)
	}

	// Build site specs for built static sites.
	for _, st := range sites {
		s := st.site
		cfgBytes, err := json.Marshal(s.Config)
		if err != nil {
			return workerdSpec{}, nil, err
		}
		runFirst := []string{"/__superschematic/*", "/.well-known/*"}
		siteBindings := map[string]string{}
		var originEntries []map[string]string
		if len(s.Origin) > 0 {
			// Map each origin service to either a native TS service binding or
			// its loopback URL for Go/Rust processes.
			serviceToDeployable := map[string]string{}
			for _, d := range env.Deployables {
				if d.Kind == ir.DeployableServer {
					for _, svc := range d.Services {
						serviceToDeployable[svc.Name] = d.Name
					}
				}
			}
			for _, service := range slices.Sorted(maps.Keys(s.Origin)) {
				apiPath := ir.SiteDevAPIPrefix + service
				runFirst = append(runFirst, apiPath, apiPath+"/*")
				dep := serviceToDeployable[service]
				if dep != "" && tsActiveServers[dep] {
					bindingName := "ORIGIN_" + ir.EnvName(service)
					siteBindings[bindingName] = capnpServiceID("srv-", dep)
					originEntries = append(originEntries, map[string]string{"path": apiPath, "binding": bindingName})
				} else {
					originEntries = append(originEntries, map[string]string{"path": apiPath, "url": s.Origin[service]})
				}
			}
		}
		originJSON := ""
		if len(originEntries) > 0 {
			b, err := json.Marshal(originEntries)
			if err != nil {
				return workerdSpec{}, nil, err
			}
			originJSON = string(b)
		}
		spec.Sites = append(spec.Sites, workerdSite{
			ServiceName:       capnpServiceID("site-", s.Deployable),
			AssetsServiceName: capnpServiceID("site-assets-", s.Deployable),
			Deployable:        s.Deployable,
			Port:              s.Port,
			RootDir:           st.root,
			Fallback:          s.Fallback,
			ConfigJSON:        string(cfgBytes),
			OriginJSON:        originJSON,
			RunWorkerFirst:    runFirst,
			ServiceBindings:   siteBindings,
		})
	}

	for _, id := range slices.Sorted(maps.Keys(secretSet)) {
		spec.Secrets = append(spec.Secrets, secretSet[id])
	}
	for _, name := range slices.Sorted(maps.Keys(externalSet)) {
		spec.Externals = append(spec.Externals, externalSet[name])
	}
	var secretEnv []string
	for _, k := range slices.Sorted(maps.Keys(secretEnvMap)) {
		secretEnv = append(secretEnv, k+"="+secretEnvMap[k])
	}
	return spec, secretEnv, nil
}

func workerdWakeBinding(worker string) string {
	var b strings.Builder
	b.WriteString("WAKE_")
	for _, r := range worker {
		switch {
		case r >= 'a' && r <= 'z':
			b.WriteRune(r - 'a' + 'A')
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

// waitWorkerdURL polls url until it returns HTTP 200 or proc exits.
func (p *Provisioner) waitWorkerdURL(ctx context.Context, proc Process, targetURL, label string) error {
	deadline := time.Now().Add(p.readyTimeout())
	for {
		select {
		case <-proc.Done():
			return fmt.Errorf("local: workerd exited before %s was ready: %s", label, exitReason(proc.Err()))
		default:
		}
		code, err := p.runner().Get(ctx, targetURL)
		if err == nil && code == 200 {
			return nil
		}
		if time.Now().After(deadline) {
			reason := fmt.Sprintf("status %d", code)
			if err != nil {
				reason = err.Error()
			}
			return fmt.Errorf("local: %s is not ready at %s after %s: %s", label, targetURL, p.readyTimeout(), reason)
		}
		select {
		case <-proc.Done():
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(p.pollInterval()):
		}
	}
}

// stopWorkerdProcess stops the live workerd process for key k while retaining
// the accumulated server/job/site maps (used when reloading across waves).
func (p *Provisioner) stopWorkerdProcess(k string) error {
	p.mu.Lock()
	rw := p.workerd[k]
	if rw == nil || rw.proc == nil {
		p.mu.Unlock()
		return nil
	}
	proc := rw.proc
	output := rw.output
	stateDir := rw.stateDir
	rw.proc = nil
	rw.output = nil
	rw.controlURL = ""
	rw.token = ""
	p.mu.Unlock()

	if stateDir != "" {
		_ = os.Remove(filepath.Join(stateDir, WorkerdDir, workerdControlFile))
	}
	err := proc.Stop(p.stopTimeout())
	for _, w := range output {
		w.Flush()
	}
	if err != nil {
		return fmt.Errorf("local: stop workerd: %w", err)
	}
	return nil
}

// stopWorkerd stops the workerd process for key k and clears its state.
func (p *Provisioner) stopWorkerd(k string) error {
	err := p.stopWorkerdProcess(k)
	p.mu.Lock()
	delete(p.workerd, k)
	p.mu.Unlock()
	return err
}

// runWorkerdJob invokes a TypeScript job's `scheduled.ts` entrypoint under
// local workerd: via the live workerd control endpoint when `stack dev` is
// running, or via a one-shot `workerd test --experimental` run otherwise.
func (p *Provisioner) runWorkerdJob(ctx context.Context, req registry.ProvisionRequest, prog *Program, j *Job) error {
	stateDir, err := stateDirOf(req.Backend)
	if err != nil {
		return fmt.Errorf("local: job %s: workerd runtime requires a state directory: %w", j.Deployable, err)
	}
	// First check if a live workerd instance for this environment is running
	// (either in-process via stack dev or in another terminal via control.json).
	ctrl, ok := p.liveWorkerdControl(key(req.Environment), stateDir)
	if ok {
		return p.invokeWorkerdControlJob(ctx, ctrl, j.Deployable)
	}
	// Standalone `stack run` (no live workerd): run a one-shot `workerd test`
	// against <stateDir>/workerd/data.
	return p.runStandaloneWorkerdJob(ctx, req, prog, j, stateDir)
}

func (p *Provisioner) liveWorkerdControl(k, stateDir string) (workerdControlInfo, bool) {
	p.mu.Lock()
	if rw := p.workerd[k]; rw != nil && rw.proc != nil && rw.controlURL != "" {
		info := workerdControlInfo{URL: rw.controlURL, Token: rw.token}
		p.mu.Unlock()
		return info, true
	}
	p.mu.Unlock()

	data, err := os.ReadFile(filepath.Join(stateDir, WorkerdDir, workerdControlFile))
	if err != nil {
		return workerdControlInfo{}, false
	}
	var info workerdControlInfo
	if err := json.Unmarshal(data, &info); err != nil || info.URL == "" || info.Token == "" {
		return workerdControlInfo{}, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	code, err := p.runner().Get(ctx, info.URL+"/healthz")
	if err != nil || code != 200 {
		return workerdControlInfo{}, false
	}
	return info, true
}

func (p *Provisioner) invokeWorkerdControlJob(ctx context.Context, ctrl workerdControlInfo, deployable string) error {
	endpoint := ctrl.URL + "/run-job/" + url.PathEscape(deployable)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+ctrl.Token)
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return fmt.Errorf("local: invoke workerd job %s: %w", deployable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	var payload struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &payload) == nil && payload.Error != "" {
		return errors.New(payload.Error)
	}
	return fmt.Errorf("workerd job %s failed with status %d: %s", deployable, resp.StatusCode, strings.TrimSpace(string(body)))
}

// runStandaloneWorkerdJob bundles j and executes its `scheduled()` handler via
// a one-shot `workerd test --experimental` process sharing <stateDir>/workerd/data.
func (p *Provisioner) runStandaloneWorkerdJob(ctx context.Context, req registry.ProvisionRequest, prog *Program, j *Job, stateDir string) error {
	if req.OutputRoot == "" {
		return errors.New("local: the request names no output root, where the build wrote each job's entrypoint module")
	}
	bun, err := p.lookPath("bun")
	if err != nil {
		return err
	}
	if err := p.installWorkspace(ctx, req.OutputRoot, bun); err != nil {
		return err
	}
	workerdBin, err := p.workerdBinary(req.RepositoryRoot)
	if err != nil {
		return err
	}
	if len(prog.SQLiteDatabases) > 0 {
		if err := p.ensureWorkerdD1Files(ctx, req, prog.SQLiteDatabases); err != nil {
			return err
		}
	}
	_, mods, err := p.bundleWorkerdDeployable(ctx, req, bun, j.Deployable, j.Module, stateDir)
	if err != nil {
		return err
	}
	secrets, err := p.secretsFor(req, [][]EnvVar{j.Env})
	if err != nil {
		return err
	}
	outputs, err := p.runOutputs(req, prog)
	if err != nil {
		return err
	}
	workDir := filepath.Join(stateDir, WorkerdDir)
	dataDir := filepath.Join(workDir, workerdDataSubdir)
	for _, sub := range []string{workDir, dataDir, filepath.Join(dataDir, "d1"), filepath.Join(dataDir, "do"), filepath.Join(dataDir, "r2"), filepath.Join(dataDir, "workflows")} {
		if err := os.MkdirAll(sub, 0o755); err != nil {
			return err
		}
	}
	spec, secretEnv, err := buildWorkerdSpec(req, prog, workDir, dataDir, 0, "", nil, []*Job{j}, nil, map[string][]workerdModule{j.Deployable: mods}, secrets, outputs)
	if err != nil {
		return err
	}
	if spec.HasMemoryStore {
		if err := os.WriteFile(filepath.Join(workDir, "memorystore-object.js"), []byte(workerdconfig.MemoryStoreObjectScript), 0o644); err != nil {
			return err
		}
	}
	// Append a one-shot test runner worker that invokes the job's scheduled().
	runnerJS := fmt.Sprintf("export default { async test(ctrl, env) { const res = await env.TARGET_JOB.scheduled({ cron: 'manual', scheduledTime: Date.now() }); if (res && res.outcome && res.outcome !== 'ok') throw new Error('job failed: ' + res.outcome); } };\n")
	runnerFile := "job-runner-" + capnpServiceID("", j.Deployable) + ".js"
	if err := os.WriteFile(filepath.Join(workDir, runnerFile), []byte(runnerJS), 0o644); err != nil {
		return err
	}
	defer func() { _ = os.Remove(filepath.Join(workDir, runnerFile)) }()

	jobSvcName := capnpServiceID("job-", j.Deployable)
	spec.Workers = append(spec.Workers, workerdWorker{
		ServiceName:     "job-runner",
		Deployable:      "job-runner",
		Kind:            "test",
		Modules:         []workerdModule{{Name: runnerFile, Path: runnerFile}},
		CompatDate:      workerdCompatDate,
		CompatFlags:     []string{"service_binding_extra_handlers"},
		ServiceBindings: map[string]string{"TARGET_JOB": jobSvcName},
	})
	capnpText, err := renderWorkerdCapnp(spec)
	if err != nil {
		return err
	}
	cfgPath := filepath.Join(workDir, "job-run-"+capnpServiceID("", j.Deployable)+".capnp")
	if err := os.WriteFile(cfgPath, []byte(capnpText), 0o644); err != nil {
		return err
	}
	defer func() { _ = os.Remove(cfgPath) }()

	c := p.out()
	stdout, stderr := c.writer(j.Deployable), c.writer(j.Deployable)
	defer func() {
		stdout.Flush()
		stderr.Flush()
	}()
	procEnv := append(os.Environ(), secretEnv...)
	proc, err := p.runner().Start(Command{
		Path:   workerdBin,
		Args:   []string{"test", "--experimental", cfgPath, "job-runner"},
		Dir:    workDir,
		Env:    procEnv,
		Stdout: stdout,
		Stderr: stderr,
	})
	if err != nil {
		return err
	}
	select {
	case <-proc.Done():
		return proc.Err()
	case <-ctx.Done():
		_ = proc.Stop(p.stopTimeout())
		return ctx.Err()
	}
}

func findFreeLoopbackPort() (int, error) {
	l, err := net.Listen("tcp", Loopback+":0")
	if err != nil {
		return 0, err
	}
	defer func() { _ = l.Close() }()
	addr, ok := l.Addr().(*net.TCPAddr)
	if !ok {
		return 0, errors.New("unexpected listener address type")
	}
	return addr.Port, nil
}

func randomHexToken(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}
