package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/buildplan"
	"github.com/parable-work/superschematic/internal/console"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/stackgen"
	"github.com/parable-work/superschematic/internal/imports"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/stack"
	"github.com/parable-work/superschematic/internal/stack/local"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// stackCommands are the constructors of the `stack` group's subcommands
// (docs/stack-model.md, section 11.1). A file of this package adds its own
// with one call, in an init function:
//
//	func init() { registerStackCommands(newStackPlanCmd, newStackDeployCmd) }
//
// Targets and provisioners add no commands: they plug into these.
var stackCommands []func(*app) *cobra.Command

// registerStackCommands adds subcommands to the `stack` group.
func registerStackCommands(constructors ...func(*app) *cobra.Command) {
	stackCommands = append(stackCommands, constructors...)
}

func init() { registerStackCommands(newStackDevCmd) }

// newStackCmd is the `stack` group: the commands that run and deploy a
// stack's environments.
func newStackCmd(a *app) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "stack",
		Short: "Run and deploy the environments of a stack",
		Long: `The stack commands run and deploy the environments a Stack service declares
(docs/stack-model.md). Each builds the stack and the services it reaches, reads
the environment the build resolved from <output-root>/stack/<stack>/<environment>/
environment.json, and applies it through the provisioner its target names.`,
	}
	for _, newCmd := range stackCommands {
		cmd.AddCommand(newCmd(a))
	}
	return cmd
}

// stackProject is a stack service and the schemas root around it, as the
// stack commands open it: its naming, its registry, and every service
// discovery finds beside it.
type stackProject struct {
	// dir is the stack service's directory; servicesRoot its parent, and
	// schemasRoot the parent of that.
	dir          string
	servicesRoot string
	schemasRoot  string
	// outputRoot is where the build writes, --out or <schemas-root>/dist.
	outputRoot string
	toolDigest string

	names    naming.Naming
	reg      *registry.Registry
	imports  *importedCatalog
	services []buildplan.Service
	// stack is the stack service; its name is the stack's.
	stack buildplan.Service

	// opened is when the project began to open, and files what its schemas
	// root held then (stampSchemas), before it read any.
	opened time.Time
	files  map[string]fileStamp

	// clock stamps what the build writes, when a caller sets it
	// (closureBuild.clock).
	clock codegen.Clock
}

// stackFlagUsage is the --stack flag's usage text, shared by every stack
// command that takes it.
const stackFlagUsage = "the Stack service directory (default: the working directory when it is one, else the one Stack service under ./services when the working directory holds superschematic.toml, else under ./schemas/services)"

// defaultServicesRoot returns the services root a stack command uses under
// cwd when none is named: <cwd>/services when cwd holds superschematic.toml,
// else <cwd>/schemas/services, matching new service.
func defaultServicesRoot(cwd string) string {
	if info, err := os.Stat(filepath.Join(cwd, naming.FileName)); err == nil && !info.IsDir() {
		return filepath.Join(cwd, initServicesDir)
	}
	return filepath.Join(cwd, defaultSchemasRoot, initServicesDir)
}

// servicesRoot is a directory of schema services and its parent.
type servicesRoot struct {
	dir, schemasRoot string
}

// openServicesRoot resolves an optional services path before a command
// opens naming, so it can check its other inputs before resolving imports.
func openServicesRoot(dir string) (*servicesRoot, error) {
	if dir == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return nil, fmt.Errorf("reading working directory: %w", err)
		}
		dir = defaultServicesRoot(cwd)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolving services root: %w", err)
	}
	if info, err := os.Stat(abs); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("services root not found: %s", abs)
	}
	return &servicesRoot{dir: abs, schemasRoot: filepath.Dir(abs)}, nil
}

// openNaming resolves imports referenced by the services under this root.
// Stack init opens naming with all imports, before adding a new service.
func (r *servicesRoot) openNaming(ctx context.Context, a *app, namingPath string) (naming.Naming, *registry.Registry, map[string]*imports.ResolvedImport, error) {
	return a.openNamingForServices(ctx, namingPath, r.schemasRoot, serviceDirectories(r.dir))
}

// serviceDirectories lists the directories of servicesRoot, whose services'
// imports a build of any of them resolves.
func serviceDirectories(servicesRoot string) []string {
	var dirs []string
	if entries, err := os.ReadDir(servicesRoot); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				dirs = append(dirs, filepath.Join(servicesRoot, e.Name()))
			}
		}
	}
	return dirs
}

// openStackProject opens the stack service at dir, or, when dir is empty,
// the one Stack service of the working directory or of its default
// services root (./services when the working directory holds
// superschematic.toml, else ./schemas/services).
func openStackProject(cmd *cobra.Command, a *app, dir, out, namingPath string) (*stackProject, error) {
	var err error
	p := &stackProject{toolDigest: a.toolDigest}
	if dir == "" {
		p.dir, p.servicesRoot, err = defaultStackLocation(a, namingPath)
		if err != nil {
			return nil, err
		}
	} else {
		p.dir, err = filepath.Abs(dir)
		if err != nil {
			return nil, err
		}
		if info, err := os.Stat(p.dir); err != nil || !info.IsDir() {
			return nil, fmt.Errorf("stack service directory not found: %s", dir)
		}
		p.servicesRoot = filepath.Dir(p.dir)
	}
	p.schemasRoot = filepath.Dir(p.servicesRoot)
	p.opened, p.files = time.Now(), stampSchemas(p.schemasRoot, p.servicesRoot, namingPath)
	var resolvedImports map[string]*imports.ResolvedImport
	if p.names, p.reg, resolvedImports, err = a.openNamingWithImports(cmd.Context(), namingPath, p.schemasRoot); err != nil {
		return nil, err
	}
	p.imports = newImportedCatalog(resolvedImports)
	p.outputRoot = out
	if p.outputRoot == "" {
		p.outputRoot = filepath.Join(p.schemasRoot, "dist")
	}
	if p.outputRoot, err = filepath.Abs(p.outputRoot); err != nil {
		return nil, err
	}
	// A config may import a sibling's sentinel (D34), and discovery reads
	// every config.
	if err := buildplan.EnsureSentinels(p.servicesRoot, p.reg, cmd.OutOrStdout()); err != nil {
		return nil, err
	}
	if p.services, err = buildplan.DiscoverWith(p.servicesRoot, p.outputRoot, p.reg); err != nil {
		return nil, err
	}
	if p.dir == "" {
		if p.dir, err = p.findStackService(); err != nil {
			return nil, err
		}
	}
	for _, service := range p.services {
		if filepath.Clean(service.Dir) == p.dir {
			p.stack = service
		}
	}
	switch {
	case p.stack.Name == "":
		return nil, fmt.Errorf("%s is not a schema service under %s", p.dir, p.servicesRoot)
	case p.stack.Config.Kind != ir.SchemaKindStack:
		return nil, fmt.Errorf("%s is a %s service; the stack commands take a %s service", p.stack.Name, p.stack.Config.Kind, ir.SchemaKindStack)
	}
	return p, nil
}

// defaultStackLocation checks whether cwd itself names the stack. Otherwise
// leave the service name open until discovery has read the default root.
func defaultStackLocation(a *app, namingPath string) (string, string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", "", err
	}
	if _, reg, err := a.openNaming(namingPath, filepath.Dir(filepath.Dir(cwd))); err == nil {
		if cfg, err := buildplan.ReadConfig(cwd, reg); err == nil && cfg.Kind == ir.SchemaKindStack {
			return cwd, filepath.Dir(cwd), nil
		}
	}
	servicesRoot := defaultServicesRoot(cwd)
	if info, err := os.Stat(servicesRoot); err != nil || !info.IsDir() {
		rel, err := filepath.Rel(cwd, servicesRoot)
		if err != nil {
			rel = servicesRoot
		}
		return "", "", fmt.Errorf("the working directory is not a %s service and has no %s; name the stack service directory", ir.SchemaKindStack, filepath.ToSlash(rel))
	}
	return "", servicesRoot, nil
}

func (p *stackProject) findStackService() (string, error) {
	var stacks []string
	for _, service := range p.services {
		if service.Config.Kind == ir.SchemaKindStack {
			stacks = append(stacks, service.Dir)
		}
	}
	switch len(stacks) {
	case 1:
		return stacks[0], nil
	case 0:
		return "", fmt.Errorf("no %s service under %s; name the stack service directory", ir.SchemaKindStack, p.servicesRoot)
	}
	return "", fmt.Errorf("several %s services under %s (%s); name the one to run", ir.SchemaKindStack, p.servicesRoot, strings.Join(stacks, ", "))
}

// openVersion reuses the discovery, sentinels and imports of this command.
// It stamps the services before it loads any, and takes their configs as
// discovery read them.
func (p *stackProject) openVersion() (*schemaVersion, error) {
	trees := stampSourceTrees(p.servicesRoot, p.schemasRoot, p.names).withConfigsOf(p.files)
	version, err := discoveredSchemaVersion(p.servicesRoot, p.services, p.names, p.reg, p.imports)
	if err != nil {
		return nil, err
	}
	version.trees = trees
	return version, nil
}

// build builds the stack service and every service it reaches, each with
// its dependencies, as build --with-deps builds one service: the stack's
// references (its deploy and expose entries, its declared deployables'
// services, its settings' handles) and their closures. The stack builds
// last, after every service whose IR and outputs its environments and
// server entrypoints read.
func (p *stackProject) build(cmd *cobra.Command, version *schemaVersion, forceWorkersBundles bool) error {
	schema, _, err := version.load(p.stack.Name)
	if err != nil {
		return err
	}
	closure, err := p.closure(schema)
	if err != nil {
		return err
	}
	return p.buildServices(cmd, version, closure, forceWorkersBundles)
}

// closure returns the stack service, whose schema is schema, after every
// service it reaches.
func (p *stackProject) closure(schema *ir.Schema) ([]buildplan.Service, error) {
	roots := []string{p.stack.Name}
	for _, ref := range ir.StackReferences(schema) {
		if !slices.Contains(roots, ref.Name) {
			roots = append(roots, ref.Name)
		}
	}
	reached := map[string]bool{}
	for _, root := range roots {
		closure, err := buildplan.Closure(p.services, root)
		if err != nil {
			return nil, err
		}
		for _, service := range closure {
			reached[service.Name] = true
		}
	}
	var closure []buildplan.Service
	for _, service := range p.services {
		if reached[service.Name] && service.Name != p.stack.Name {
			closure = append(closure, service)
		}
	}
	return append(closure, p.stack), nil
}

// buildServices builds services, some of the stack's closure in its order,
// with what version loaded of them.
func (p *stackProject) buildServices(cmd *cobra.Command, version *schemaVersion, closure []buildplan.Service, forceWorkersBundles bool) error {
	return buildClosure(cmd, p.reg, p.names, p.services, closure, p.stack.Name, closureBuild{
		outputRoot:          p.outputRoot,
		schemasRoot:         p.schemasRoot,
		toolDigest:          p.toolDigest,
		version:             version,
		trees:               version.trees,
		importCatalog:       p.imports,
		forceWorkersBundles: forceWorkersBundles,
		clock:               p.clock,
	})
}

// environments reads every environment the build resolved for the stack,
// in name order.
func (p *stackProject) environments() ([]*ir.ResolvedEnvironment, error) {
	dir := stackgen.OutDir(p.outputRoot, p.stack.Name)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("stack %s: no resolved environments in %s; build the stack first: %w", p.stack.Name, dir, err)
	}
	var envs []*ir.ResolvedEnvironment
	for _, entry := range entries {
		if entry.IsDir() {
			env, err := p.environment(entry.Name())
			if err != nil {
				return nil, err
			}
			envs = append(envs, env)
		}
	}
	return envs, nil
}

// environment reads one environment the build resolved for the stack.
func (p *stackProject) environment(name string) (*ir.ResolvedEnvironment, error) {
	path := stack.EnvironmentPath(p.outputRoot, p.stack.Name, name)
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("stack %s has no environment %s (no %s)", p.stack.Name, name, path)
	}
	if err != nil {
		return nil, err
	}
	return stack.Unmarshal(data)
}

// programDir is where a provisioner renders an environment's program:
// `<output-root>/program/<stack>/<environment>`.
func programDir(outputRoot, stackName, environment string) string {
	return filepath.Join(outputRoot, "program", stackName, environment)
}

// stackDevFlags holds `stack dev`'s flag values.
type stackDevFlags struct {
	environment string
	out         string
	namingPath  string
	removeData  bool
	buildSites  bool
	rustCodegen string
	runtime     string

	// watch is --watch, interval --interval, and intervalSet whether it
	// was given (cli/stack_dev_watch.go).
	watch       bool
	interval    time.Duration
	intervalSet bool

	// consolePort is --console-port, and consoleSet whether it was given:
	// without it, the console is served on a port derived for the
	// checkout (local.ConsolePort).
	consolePort int
	consoleSet  bool
}

func newStackDevCmd(a *app) *cobra.Command {
	flags := &stackDevFlags{}
	cmd := &cobra.Command{
		Use:   "dev [<stack-service-dir>]",
		Short: "Run a local environment of a stack until Ctrl-C",
		Long: `Dev builds the stack service and every service it reaches, each with its
dependencies, then runs the stack's environment on the local target
(docs/stack-model.md, section 8.3): a Postgres container with a database per
DB schema, each migrated to the schema's model with superschematic-migrate,
or for a DB schema that lists sqlite first a SQLite file under the
environment's state directory, migrated the same way (section 18.13);
a fake-gcs-server container with a bucket per Bucket service the stack
reaches, when it reaches one (section 8.9); and each server built from its
entrypoint module at
<output-root>/server/<stack>/<server> and run as a process with its resolved
config, callees first, each waited on until it answers /readyz. Each job is
built from its entrypoint module the same way and runs on its schedule,
never two runs of one job at once, until Ctrl-C; superschematic stack run
runs one once, from another terminal. Each site is built once with its
build script and served from a file server of its own with its config; a
site whose config names a dev server (site.dev) runs it instead, with its
port in PORT, behind a proxy on the site's port that serves the dev server,
WebSocket upgrades and all, and each API the site calls under
/api/<service>, so the page, its hot reload and the APIs share one origin
and a session cookie needs no CORS (D82); --build-sites builds those
sites too. Every process's output is printed with its name in front. In a project whose naming file names no
superscalar checkout ([paths] scalar_go), a release of superschematic
first fetches the static archives it ships for this machine into the
user's cache, and the Go builds take CGO_LDFLAGS pointing at them, after
any set; superschematic env prints the same for a go build by hand. Dev stays in the foreground until Ctrl-C, then
stops the servers and the containers, which keep their data for the next
run: the databases, and the buckets' objects, as the SQLite files and the
buckets' directories stay.
A memory store's container keeps no data: its Valkey saves nothing to
disk, so every run starts it empty. --remove-data removes the containers
and their data, and the SQLite files and the buckets' directories,
instead.

Dev serves the console over the environment on 127.0.0.1 (#700): its
pages at /, and their API under /api/. Its port is shifted by the
checkout as the servers' are, and printed once the environment is up;
--console-port names another, and --console-port 0 serves none. A
console that cannot start, as when its port is taken, is reported and
the environment runs on without it. It shows
what the environment places; each database's migration status, which
superschematic-migrate status --json reads; each DB service's tables
through the schema's types, a page at a time, with the filters their
repositories have, which superschematic-migrate read reads in a
transaction that cannot write, an Encrypted<T> or @secret column shown
masked, its value never read; each queue's waiting, claimed, done and
dead messages; each job's schedule and the runs stack dev started; each
process's output; and the lines of every process that carry one trace's
ID. What it changes is what the command line may: it retries or drops a
queue's dead messages with the document stack queue runs, and runs a job
as stack run does. It answers only a request to a loopback host, and a
write only from its own pages.

Each checkout of the repository runs the environment in containers of its
own, named for a hash of its state directory, on ports shifted by it, so
two worktrees run one stack at once; --remove-data removes this
checkout's alone. A container an older superschematic created for the
environment, which names no checkout, stays with its data: dev prints the
docker rm that removes it.

With --watch, dev looks for edits every --interval and applies each to the
environment while it runs: it checks the services the edit touched,
generates them, the ones that depend on them and the stack again, builds
every process, migrates the databases whose schemas changed and restarts
the processes whose code or config changed, printing one line for the
edit. An edit that does not check or build is printed and changes nothing.
One whose migration deletes data, or may fail on the rows a table holds,
is held: change or undo it, or start stack dev again, which applies it, or
does not start when a row refuses it. A process that exits is printed and
starts again with the next edit, where without --watch it ends the
environment. --watch is refused for an environment that runs as one
process: a binary, or one on workerd.

The environment is --environment, or the stack's one environment on the local
target. A secret a server reads comes from
<schemas-root>/.superschematic/local/<stack>/<environment>/secrets.env, a line
<Type>.<FIELD>=<value> per secret; the .superschematic directory ignores
itself in git, and no secret reaches the output root. The keys that sign the
calls between servers are generated beside it.

An environment that builds as one binary, as one on the embedded target
does (D116), runs as the one process it is: --environment names it, or it
is the stack's one such environment when the stack has none on the local
target. Dev migrates each database's SQLite file under the state
directory as the local target does, from the model the file recorded to
the schema's, builds the binary as stack build builds one that is no
release, and runs it on 127.0.0.1 at the environment's port until Ctrl-C.
The console serves over it as over a local environment, and reads and
changes the binary's SQLite files with the migration runner; it keeps the
binary's lines as the process binary, and runs no job, as the binary runs
none.

Without a directory, dev runs the working directory when it is a Stack
service, else the one Stack service under ./services when the working
directory holds superschematic.toml, else under ./schemas/services.

Examples:
  superschematic stack dev ./schemas/services/shop-stack
  superschematic stack dev --watch
  superschematic stack dev --environment Dev --remove-data`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := ""
			if len(args) == 1 {
				dir = args[0]
			}
			flags.consoleSet = cmd.Flags().Changed("console-port")
			flags.intervalSet = cmd.Flags().Changed("interval")
			return runStackDev(cmd, a, flags, dir)
		},
	}
	cmd.Flags().StringVarP(&flags.environment, "environment", "e", "", "the environment to run (default the stack's one environment on the local target)")
	cmd.Flags().StringVar(&flags.out, "out", "", "output root for generated artifacts (default <schemas-root>/dist)")
	addNamingFlag(cmd, &flags.namingPath, "(default <stack-service-dir>/../../superschematic.toml)")
	cmd.Flags().BoolVar(&flags.removeData, "remove-data", false, "on exit, remove this checkout's containers of the environment and their data, the Postgres databases and the buckets' objects, and the SQLite files and the buckets' directories, instead of stopping them (a memory store keeps no data either way)")
	cmd.Flags().BoolVar(&flags.buildSites, "build-sites", false, "build each site once and serve its files, a site with a dev server (site.dev) too, as a deploy does, in place of running its dev server")
	cmd.Flags().IntVar(&flags.consolePort, "console-port", 0, "serve the console, its pages and their API, over the environment on 127.0.0.1 at this port; 0 serves none (default a port shifted by the checkout)")
	cmd.Flags().StringVar(&flags.rustCodegen, "rust-codegen", "", "Rust codegen backend for local dev builds: llvm (default) or cranelift (opt-in nightly cg_clif dev profile; overrides SUPERSCHEMATIC_RUST_CODEGEN and [rust] dev_codegen_backend)")
	cmd.Flags().StringVar(&flags.runtime, "runtime", "", "TypeScript runtime for local dev: bun (default) or workerd (overrides SUPERSCHEMATIC_LOCAL_RUNTIME and local.runtime)")
	cmd.Flags().BoolVar(&flags.watch, "watch", false, "apply each edit to a schema or to the code the environment runs: check, generate and build what it changes, migrate the databases, and restart the processes it changed")
	cmd.Flags().DurationVar(&flags.interval, "interval", defaultWatchInterval, "with --watch, how often to look for edits")
	// The flag's name before the storage emulator's container joined
	// Postgres's (D54): it removes both.
	cmd.Flags().BoolVar(&flags.removeData, "remove-database", false, "")
	_ = cmd.Flags().MarkDeprecated("remove-database", "use --remove-data, which removes the storage emulator's data with the Postgres container's")
	return cmd
}

// localEnvironment picks the environment stack dev runs: the one named, or
// the stack's one environment on the local target.
func (p *stackProject) localEnvironment(name string) (*ir.ResolvedEnvironment, error) {
	if name != "" {
		env, err := p.environment(name)
		if err != nil {
			return nil, err
		}
		if env.Target != local.Target {
			return nil, fmt.Errorf("environment %s of stack %s is on target %s; stack dev runs an environment on the %s target", name, p.stack.Name, env.Target, local.Target)
		}
		return env, nil
	}
	envs, err := p.environments()
	if err != nil {
		return nil, err
	}
	var found []*ir.ResolvedEnvironment
	var names []string
	for _, env := range envs {
		if env.Target == local.Target {
			found = append(found, env)
			names = append(names, env.Environment)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return nil, fmt.Errorf("stack %s has no environment on the %s target; declare one, @environment({ target: %q })", p.stack.Name, local.Target, local.Target)
	}
	return nil, fmt.Errorf("stack %s has several environments on the %s target (%s); pick one with --environment", p.stack.Name, local.Target, strings.Join(names, ", "))
}

// writeModels writes the model of each DB schema a database of env hosts
// into the program's models directory, as the local provisioner reads
// them: what each migration plans to. It returns each such DB schema with
// its model, by name, which the console describes.
func (version *schemaVersion) writeModels(env *ir.ResolvedEnvironment, dir string) (map[string]console.Service, error) {
	modelsDir := filepath.Join(dir, local.ModelsDir)
	if err := os.RemoveAll(modelsDir); err != nil {
		return nil, err
	}
	var hosted []*ir.ResolvedDeployable
	for _, d := range env.Deployables {
		if d.Kind == ir.DeployableDatabase {
			hosted = append(hosted, d)
		}
	}
	if len(hosted) == 0 {
		return nil, nil
	}
	if err := os.MkdirAll(modelsDir, 0o755); err != nil {
		return nil, err
	}
	services := map[string]console.Service{}
	for _, d := range hosted {
		for _, svc := range d.Services {
			model, err := version.model(svc.Name, sqlmigrate.Dialect(d.Dialect))
			if err != nil {
				return nil, fmt.Errorf("the model of %s: %w", svc.Name, err)
			}
			data, err := model.CanonicalJSON()
			if err != nil {
				return nil, err
			}
			if err := os.WriteFile(filepath.Join(modelsDir, svc.Name+".json"), append(data, '\n'), 0o644); err != nil {
				return nil, err
			}
			// version.model loaded the schema, so this reads it back.
			schema, _, err := version.load(svc.Name)
			if err != nil {
				return nil, err
			}
			services[svc.Name] = console.Service{Schema: schema, Model: model}
		}
	}
	return services, nil
}

// The local provisioner's optional methods stack dev uses: where it
// writes, the wait on its servers, and the removal of the containers.
type (
	outputSetter         interface{ SetOutput(io.Writer) }
	siteBuilder          interface{ SetBuildSites(bool) }
	rustCodegenSetter    interface{ SetRustCodegen(string) }
	runtimeSetter        interface{ SetRuntime(string) }
	workerdProjectSetter interface{ SetWorkerdProjectDir(string) }
	waiter               interface {
		Wait(context.Context, registry.ProvisionRequest) error
	}
	purger interface {
		Purge(context.Context, registry.ProvisionRequest) error
	}
)

// The stack source directory can contain its own npm dependencies even
// when --out puts the generated workspace outside the repository.
func (p *stackProject) setLocalRuntime(prov registry.Provisioner, runtime string) {
	if s, ok := prov.(runtimeSetter); ok {
		s.SetRuntime(runtime)
	}
	if runtime == local.RuntimeWorkerd {
		if s, ok := prov.(workerdProjectSetter); ok {
			s.SetWorkerdProjectDir(p.dir)
		}
	}
}

// cleanupTimeout bounds stopping an environment after Ctrl-C or a failure.
const cleanupTimeout = 2 * time.Minute

// Allow the embedded server's ten-second request drain before forcing
// either dev process group to exit.
const devStopTimeout = 15 * time.Second

// resolveStackDevRustCodegen picks the Rust codegen backend for `stack dev` in
// precedence order: --rust-codegen flag > SUPERSCHEMATIC_RUST_CODEGEN env >
// superschematic.toml [rust] dev_codegen_backend > default ("llvm").
func resolveStackDevRustCodegen(flagVal, envVal string, rust naming.RustConfig) (string, error) {
	if strings.TrimSpace(flagVal) != "" {
		return local.ValidateRustCodegen(flagVal)
	}
	if strings.TrimSpace(envVal) != "" {
		return local.ValidateRustCodegen(envVal)
	}
	if rust.UsesCraneliftDevCodegen() {
		return local.RustCodegenCranelift, nil
	}
	return local.RustCodegenLLVM, nil
}

// resolveStackDevRuntime picks the TypeScript runtime for `stack dev` and
// `stack run` in precedence order: --runtime flag > SUPERSCHEMATIC_LOCAL_RUNTIME
// env > local environment's `runtime` value > default ("bun").
func resolveStackDevRuntime(flagVal, envVal string, env *ir.ResolvedEnvironment) (string, error) {
	if strings.TrimSpace(flagVal) != "" {
		return local.ValidateRuntime(flagVal)
	}
	if strings.TrimSpace(envVal) != "" {
		return local.ValidateRuntime(envVal)
	}
	return local.EnvironmentRuntime(env), nil
}

func runStackDev(cmd *cobra.Command, a *app, flags *stackDevFlags, dir string) error {
	if flags.consolePort < 0 || flags.consolePort > 65535 {
		return fmt.Errorf("--console-port %d: name a port from 1 to 65535, or 0 to serve no console", flags.consolePort)
	}
	if strings.TrimSpace(flags.rustCodegen) != "" {
		if _, err := local.ValidateRustCodegen(flags.rustCodegen); err != nil {
			return err
		}
	}
	overrideRuntime := ""
	if strings.TrimSpace(flags.runtime) != "" {
		var err error
		if overrideRuntime, err = local.ValidateRuntime(flags.runtime); err != nil {
			return err
		}
	} else if strings.TrimSpace(os.Getenv(local.RuntimeEnv)) != "" {
		var err error
		if overrideRuntime, err = local.ValidateRuntime(os.Getenv(local.RuntimeEnv)); err != nil {
			return err
		}
	}
	if err := checkWatchFlags(flags, overrideRuntime); err != nil {
		return err
	}
	p, err := openStackProject(cmd, a, dir, flags.out, flags.namingPath)
	if err != nil {
		return err
	}
	rustCodegen, err := resolveStackDevRustCodegen(flags.rustCodegen, os.Getenv(local.RustCodegenEnv), p.names.Rust)
	if err != nil {
		return err
	}
	var watch *stackWatch
	if flags.watch {
		if watch, err = newStackWatch(cmd, a, p, flags); err != nil {
			return err
		}
	}
	version, err := p.openVersion()
	if err != nil {
		return err
	}
	defer version.close()
	if err := p.build(cmd, version, overrideRuntime == local.RuntimeWorkerd); err != nil {
		return err
	}
	env, err := p.devEnvironment(flags.environment)
	if err != nil {
		return err
	}
	tsRuntime, err := resolveStackDevRuntime(flags.runtime, os.Getenv(local.RuntimeEnv), env)
	if err != nil {
		return err
	}
	if flags.watch {
		if err := checkWatchEnvironment(env, tsRuntime); err != nil {
			return err
		}
	}
	// An environment that builds as one binary runs as the one process it
	// is (D116).
	if env.IsBinary() {
		return runStackDevBinary(cmd, p, version, env, flags)
	}
	// An environment on the self-hosted `workerd` target runs its generated
	// bundle directly under `workerd serve` with local D1 persistence.
	if env.Target == workerdTargetName {
		return runStackDevWorkerd(cmd, p, version, env, flags)
	}
	spec, ok := p.reg.Provisioner(env.Provisioner)
	if !ok {
		return fmt.Errorf("environment %s names provisioner %q, which is not registered", env.Environment, env.Provisioner)
	}
	program := programDir(p.outputRoot, env.Stack, env.Environment)
	hosted, err := version.writeModels(env, program)
	version.close() // Release the checker before serving.
	if err != nil {
		return err
	}
	stateDir, err := local.EnsureStateDir(p.schemasRoot, env.Stack, env.Environment)
	if err != nil {
		return err
	}
	out := cmd.OutOrStdout()
	port, err := consolePort(flags, p.schemasRoot, env)
	if err != nil {
		return err
	}
	// The console keeps each process's lines as stack dev prints them.
	var output *console.OutputLog
	if port > 0 {
		output = console.NewOutputLog(0)
		out = output.Tee(out)
	}
	prov := spec.Provisioner
	if s, ok := prov.(outputSetter); ok {
		s.SetOutput(out)
	}
	devSites := !flags.buildSites
	if s, ok := prov.(siteBuilder); ok {
		s.SetBuildSites(flags.buildSites)
	} else {
		devSites = false
	}
	if rustCodegen != "" {
		if s, ok := prov.(rustCodegenSetter); ok {
			s.SetRustCodegen(rustCodegen)
		}
	}
	if tsRuntime != "" {
		p.setLocalRuntime(prov, tsRuntime)
	}
	buildEnv, err := releaseBuildEnv(cmd.Context(), p.names, env, out)
	if err != nil {
		return err
	}
	req := registry.ProvisionRequest{
		Environment:    env,
		Dir:            program,
		OutputRoot:     p.outputRoot,
		RepositoryRoot: filepath.Dir(p.schemasRoot),
		Backend:        local.StateBackend(stateDir),
		BuildEnv:       buildEnv,
	}
	if watch != nil {
		if err := watch.start(prov, req, hosted, out); err != nil {
			return err
		}
	}
	if err := prov.Render(env, program); err != nil {
		return err
	}
	printImageNotice(out, env)
	_, _ = fmt.Fprintf(out, "\nRunning stack %s environment %s (program %s)\n", env.Stack, env.Environment, program)

	// From here on Ctrl-C stops what runs, rather than the command.
	ctx, stop := interruptible(cmd)
	defer stop()
	cleanup := func() error {
		cctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()
		if pr, ok := prov.(purger); ok && flags.removeData {
			return pr.Purge(cctx, req)
		}
		return prov.Destroy(cctx, req)
	}
	for _, step := range env.DeployOrder {
		if err := prov.Apply(ctx, req, *step); err != nil {
			return errors.Join(err, cleanup())
		}
	}
	printLocalSummary(out, env, stateDir, devSites)
	if port > 0 {
		served := startWatchedConsole(ctx, out, port, env, hosted, consoleLive{prov: prov, req: req}, output)
		defer served.stop()
		if watch != nil {
			watch.shown = func() {
				if _, err := served.show(ctx, watch.req.Environment, watch.hosted, consoleLive{prov: prov, req: watch.req}, output); err != nil {
					_, _ = fmt.Fprintf(out, "Console: it shows the environment as it was: %v\n", err)
				}
			}
		}
	}

	var runErr error
	if watch != nil {
		watch.run(ctx)
		req = watch.req
	} else if w, ok := prov.(waiter); ok {
		runErr = w.Wait(ctx, req)
	} else {
		<-ctx.Done()
	}
	_, _ = fmt.Fprintf(out, "\nStopping stack %s environment %s\n", env.Stack, env.Environment)
	return errors.Join(runErr, cleanup())
}

// printImageNotice says once, as stack dev starts, what the stack adds to
// the image of each deployable it runs (D144): stack dev runs each as a
// process on this machine and installs nothing, so the packages an image
// would hold, and whatever the Dockerfile that extends it adds, are the
// developer's to have. It prints nothing when the stack adds nothing.
func printImageNotice(w io.Writer, env *ir.ResolvedEnvironment) {
	var lines []string
	for _, d := range env.Deployables {
		if d.Image == nil {
			continue
		}
		var parts []string
		if len(d.Image.Packages) > 0 {
			parts = append(parts, "packages "+strings.Join(d.Image.Packages, ", "))
		}
		if d.Image.Extend != "" {
			parts = append(parts, "extended with "+d.Image.Extend)
		}
		lines = append(lines, fmt.Sprintf("  %-8s %-24s %s", d.Kind, d.Name, strings.Join(parts, "; ")))
	}
	if len(lines) == 0 {
		return
	}
	sort.Strings(lines)
	_, _ = fmt.Fprintf(w, "\nStack %s adds to these images, and stack dev runs each deployable as a process on this machine and installs nothing.\n"+
		"Install what each needs here to run it as its image does (D144):\n%s\n", env.Stack, strings.Join(lines, "\n"))
}

// printLocalSummary prints where each server, site and database of a
// running local environment is reached, when each job runs, and what each
// worker handles. With devSites, a site with a dev server says so, and
// where its APIs are on its origin (D82); a built site with an origin
// says where the APIs of it are (D91).
func printLocalSummary(w io.Writer, env *ir.ResolvedEnvironment, stateDir string, devSites bool) {
	var lines []string
	for _, d := range env.Deployables {
		switch {
		case d.Kind == ir.DeployableServer:
			if address, ok := d.Address.(string); ok {
				lines = append(lines, fmt.Sprintf("  server   %-24s %s", d.Name, address))
			}
		case d.Kind == ir.DeployableJob && d.Job != nil && d.Job.Schedule != "":
			start := ""
			if d.Job.OnDeploy {
				start = ", and once at each start"
			}
			lines = append(lines, fmt.Sprintf("  job      %-24s on %s (%s)%s", d.Name, d.Job.Schedule, d.Job.TimeZone, start))
		case d.Kind == ir.DeployableJob && d.Job != nil && d.Job.OnDeploy:
			lines = append(lines, fmt.Sprintf("  job      %-24s once at each start, and on demand: superschematic stack run %s %s", d.Name, env.Environment, d.Name))
		case d.Kind == ir.DeployableJob:
			lines = append(lines, fmt.Sprintf("  job      %-24s on demand: superschematic stack run %s %s", d.Name, env.Environment, d.Name))
		case d.Kind == ir.DeployableSite:
			address, ok := d.PublicAddress.(string)
			// A site with an origin serves the APIs of it under their paths,
			// built or on its dev server (D91); a dev server's proxy without
			// one serves every API the site calls (D82).
			apis := "its APIs"
			var origin []string
			if d.Site != nil {
				for _, api := range d.Site.Origin {
					origin = append(origin, api.Service)
				}
			}
			if len(origin) > 0 {
				apis = strings.Join(origin, ", ")
			}
			switch {
			case !ok:
			case devSites && d.Site != nil && d.Site.Dev != nil:
				lines = append(lines, fmt.Sprintf("  site     %-24s %s, its dev server (bun run %s) and %s under %s<service>", d.Name, address, d.Site.Dev.Command, apis, ir.SiteDevAPIPrefix))
			case len(origin) > 0:
				lines = append(lines, fmt.Sprintf("  site     %-24s %s, its build and %s under %s<service>", d.Name, address, apis, ir.SiteDevAPIPrefix))
			default:
				lines = append(lines, fmt.Sprintf("  site     %-24s %s", d.Name, address))
			}
		case d.Kind == ir.DeployableWorker && d.Worker != nil && d.Worker.Instances == 0:
			lines = append(lines, fmt.Sprintf("  worker   %-24s off: queue %s waits", d.Name, d.Worker.Queue))
		case d.Kind == ir.DeployableWorker && d.Worker != nil:
			lines = append(lines, fmt.Sprintf("  worker   %-24s handles %s of %s, %d at a time", d.Name, d.Worker.Queue, d.Worker.Database, d.Worker.Concurrency))
		case d.Kind == ir.DeployableDeriver && d.Deriver != nil && d.Deriver.Instances == 0:
			lines = append(lines, fmt.Sprintf("  deriver  %-24s off: the derived fields of %s wait", d.Name, strings.Join(d.Deriver.Schemas, ", ")))
		case d.Kind == ir.DeployableDeriver && d.Deriver != nil:
			lines = append(lines, fmt.Sprintf("  deriver  %-24s fills the derived fields of %s, %d at a time", d.Name, strings.Join(d.Deriver.Schemas, ", "), d.Deriver.Concurrency))
		case d.Kind == ir.DeployableApp && d.App != nil && !d.App.Enabled:
			lines = append(lines, fmt.Sprintf("  app      %-24s off", d.Name))
		case d.Kind == ir.DeployableApp && d.App != nil:
			// An app is its API's own HTTP program (D78), at its address.
			if address, ok := d.Address.(string); ok {
				lines = append(lines, fmt.Sprintf("  app      %-24s %s, %s of %s", d.Name, address, d.App.Name, d.App.API))
			}
		}
	}
	for _, res := range env.Resources.Resources {
		switch res.Type {
		case local.TypeDatabase:
			lines = append(lines, fmt.Sprintf("  database %-24s %v", res.Properties["service"], res.Properties["url"]))
		case local.TypeSQLiteDatabase:
			// A sqlite-first database's file, under the state directory (D64).
			if file, ok := res.Properties["file"].(string); ok {
				lines = append(lines, fmt.Sprintf("  database %-24s %s", res.Properties["service"], local.SQLiteURL(filepath.Join(stateDir, filepath.FromSlash(file)))))
			}
		case local.TypeBucket:
			lines = append(lines, fmt.Sprintf("  bucket   %-24s %v/%v", res.Properties["service"], res.Properties["endpoint"], res.Properties["name"]))
		case local.TypeDirectory:
			// A bucket in a directory, under the state directory (#1088).
			if dir, ok := res.Properties["dir"].(string); ok {
				lines = append(lines, fmt.Sprintf("  bucket   %-24s %s", res.Properties["service"], filepath.Join(stateDir, filepath.FromSlash(dir))))
			}
		}
	}
	sort.Strings(lines)
	_, _ = fmt.Fprintf(w, "\nStack %s environment %s is running:\n%s\n  state    %s\nPress Ctrl-C to stop.\n",
		env.Stack, env.Environment, strings.Join(lines, "\n"), stateDir)
}
