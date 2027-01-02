package cli

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/parable-work/superschematic/internal/buildcache"
	"github.com/parable-work/superschematic/internal/buildplan"
	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/sitegen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/loader/tsreader"
	"github.com/parable-work/superschematic/internal/profile"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/schemadeps"
)

// buildAllFlags holds one build-all command's flag values.
type buildAllFlags struct {
	out        string
	profile    bool
	cache      bool
	cacheRoot  string
	parallel   bool
	isolatedTS bool
	skipFormat bool
	namingPath string
	depsCopy   string
	scaffold   bool
}

func newBuildAllCmd(a *app) *cobra.Command {
	flags := &buildAllFlags{}
	cmd := &cobra.Command{
		Use:   "build-all <services-root>",
		Short: "Build all schema services in one process",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runBuildAll(cmd, a, flags, args[0])
		},
	}
	cmd.Flags().StringVar(&flags.out, "out", "", "output root for generated artifacts (default <services-root>/../dist)")
	cmd.Flags().BoolVar(&flags.profile, "profile", false, "emit build phase timings to stderr")
	cmd.Flags().BoolVar(&flags.cache, "cache", false, "share schema outputs across worktrees via a content-addressed cache")
	cmd.Flags().StringVar(&flags.cacheRoot, "cache-root", "", "schema output cache root (default: SUPERSCHEMATIC_BUILD_CACHE_DIR, then [cache] root, then the XDG cache directory)")
	cmd.Flags().BoolVar(&flags.parallel, "parallel", false, "build independent schemas concurrently within each dependency phase")
	cmd.Flags().BoolVar(&flags.isolatedTS, "isolated-ts-programs", false, "use one TypeScript compiler program per schema service instead of the build-all shared program")
	cmd.Flags().BoolVar(&flags.skipFormat, "skip-format", false, "skip developer-friendly formatting for generated files")
	cmd.Flags().BoolVar(&flags.scaffold, "scaffold", false, "write the implementation scaffold of each Go, TypeScript or Rust API whose package is missing, at the [implementation_paths] template of its language")
	addNamingFlag(cmd, &flags.namingPath, "(default <services-root>/../superschematic.toml)")
	cmd.Flags().StringVar(&flags.depsCopy, "deps-copy", "", "also write the dependency graph to this path (default: [deps] copy in the naming file, relative to the repository root)")
	return cmd
}

type buildAllTask struct {
	service    buildplan.Service
	inputHash  string
	outputRels []string
	// tree is the digest of the service's own directory, which its cache
	// entry records beside the depfiles its build wrote.
	tree string
	// apiLanguage is build --with-deps's --api-language, set on the
	// target's task only. build-all leaves it empty.
	apiLanguage                     string
	skipFormat, forceWorkersBundles bool
}

// key keeps the ordinary build-all key for ordinary builds. A CLI override
// changes the output without changing the schema inputs. Include it in both
// the lookup and the post-build key, only for the services it affects.
func (t buildAllTask) key(base string) string {
	if t.apiLanguage == "" && !t.forceWorkersBundles && !t.skipFormat {
		return base
	}
	input := fmt.Sprintf("%s|api:%q|workers:%t|skipFormat:%t", base, t.apiLanguage, t.forceWorkersBundles, t.skipFormat)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(input)))
}

type sharedSchemaCache struct {
	mu      sync.Mutex
	schemas map[string]*ir.Schema
	// A stack command shares its schemaVersion with the build. Keep the
	// matching configs for the later migration model and any earlier loads.
	configs map[string]*schemaconfig.SchemaConfig
}

func newSharedSchemaCache() *sharedSchemaCache {
	return &sharedSchemaCache{schemas: make(map[string]*ir.Schema)}
}

func (c *sharedSchemaCache) get(name string) (*ir.Schema, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	schema, ok := c.schemas[name]
	return schema, ok
}

func (c *sharedSchemaCache) loaded(name string) *buildServiceResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	if cfg := c.configs[name]; cfg != nil {
		return &buildServiceResult{Schema: c.schemas[name], Config: cfg}
	}
	return nil
}

func (c *sharedSchemaCache) set(name string, schema *ir.Schema, cfg *schemaconfig.SchemaConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.schemas[name] = schema
	if c.configs != nil {
		c.configs[name] = cfg
	}
}

func runBuildAll(cmd *cobra.Command, a *app, flags *buildAllFlags, servicesRootArg string) error {
	root, err := openServicesRoot(filepath.Clean(servicesRootArg))
	if err != nil {
		return err
	}
	servicesRoot, schemasRoot := root.dir, root.schemasRoot

	outputRoot := flags.out
	if outputRoot == "" {
		outputRoot = filepath.Join(servicesRoot, "..", "dist")
	}
	outputRoot, err = filepath.Abs(outputRoot)
	if err != nil {
		return fmt.Errorf("resolving output root: %w", err)
	}
	repoRoot := filepath.Dir(schemasRoot)
	cacheConfig := buildcache.Config{SchemasRoot: schemasRoot, OutputRoot: outputRoot, ToolDigest: a.toolDigest}

	// Resolved before any schema loads: the loader and generators take it as
	// an option; schemadeps (EmitFromDist, below) reads the active value.
	activeNaming, reg, resolvedImports, err := root.openNaming(cmd.Context(), a, flags.namingPath)
	if err != nil {
		return err
	}
	importCatalog := newImportedCatalog(resolvedImports)
	depsCopy := activeNaming.DepsCopyPath(repoRoot)
	if flags.depsCopy != "" {
		if depsCopy, err = filepath.Abs(flags.depsCopy); err != nil {
			return fmt.Errorf("resolving --deps-copy: %w", err)
		}
	}

	// A config may import a sibling's sentinel (D34), so every sentinel is
	// written before discovery reads the configs.
	if err := buildplan.EnsureSentinels(servicesRoot, reg, cmd.OutOrStdout()); err != nil {
		return err
	}
	trees := stampSourceTrees(servicesRoot, schemasRoot, activeNaming)
	services, err := buildplan.DiscoverWith(servicesRoot, outputRoot, reg)
	if err != nil {
		return err
	}
	if len(services) == 0 {
		return fmt.Errorf("no schema services found")
	}

	names := make([]string, 0, len(services))
	for _, service := range services {
		names = append(names, service.Name)
	}
	mode := "sequential"
	if flags.parallel {
		mode = "parallel"
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Discovered %d schema services: %s (mode: %s)\n", len(services), strings.Join(names, ", "), mode)

	cacheRoot := ""
	if flags.cache {
		cacheRoot = flags.cacheRoot
		if cacheRoot == "" {
			cacheRoot = buildcache.DefaultRoot(activeNaming.Cache.Root)
		}
	} else if err := os.RemoveAll(filepath.Join(outputRoot, ".build-stamps")); err != nil {
		return err
	}

	profileTotals := newProfileTotals()
	errWriter := cmd.ErrOrStderr()
	if flags.profile {
		errWriter = io.MultiWriter(cmd.ErrOrStderr(), profileTotals)
	}

	ctx := buildAllTaskContext{
		outputRoot:     outputRoot,
		schemasRoot:    schemasRoot,
		repoRoot:       repoRoot,
		cacheRoot:      cacheRoot,
		loadOpts:       serviceLoadOptions(services, activeNaming, reg, importCatalog),
		schemaCache:    newSharedSchemaCache(),
		profileWriter:  errWriter,
		profileEnabled: flags.profile,
		skipFormat:     flags.skipFormat,
		naming:         activeNaming,
		registry:       reg,
		loaded:         newLoadedServices(),
		imports:        importCatalog,
		trees:          trees,
	}
	if flags.scaffold {
		ctx.scaffoldRoot = repoRoot
	}
	if cacheRoot != "" {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Cache: %s\n", cacheRoot)
	}
	plan, err := ctx.plan(cmd, services, services, cacheConfig, nil, cacheRoot != "")
	if err != nil {
		return err
	}
	var importedServices []buildplan.Service
	if importCatalog != nil {
		importedServices, err = importCatalog.buildReferencedClients(
			services, outputRoot, repoRoot, schemasRoot, activeNaming, reg, flags.skipFormat, cmd.OutOrStdout(),
		)
		if err != nil {
			return err
		}
	}
	allServicesForDist := append(append([]buildplan.Service(nil), services...), importedServices...)
	// finish runs once every service's output is in place, whether this run
	// built it, restored it from the cache or found it up to date. The graph
	// and the hooks read the output root, so they run on a build-all that
	// built nothing too; a hook that skipped then would leave its merged
	// output a function of which services happened to rebuild.
	finish := func() error {
		if flags.profile {
			profileTotals.print(cmd.OutOrStdout())
		}
		if err := writeTypeScriptWorkspaceRoot(outputRoot, schemasRoot, allServicesForDist, activeNaming); err != nil {
			return err
		}
		if err := emitSchemaDeps(cmd, outputRoot, depsCopy, allServicesForDist, reg.PackageDirs()); err != nil {
			return err
		}
		hookContext := registry.BuildAllContext{
			ServiceNames: names,
			Services:     hookServices(services),
			SchemaFor:    ctx.schemaCache.get,
			RepoRoot:     repoRoot,
			OutputRoot:   outputRoot,
			Naming:       activeNaming,
			Log:          cmd.OutOrStdout(),
		}
		if err := runBuildAllHooks(cmd.Context(), reg.BuildAllHooks(), hookContext); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\nAll %d schema services built successfully\n", len(services))
		return nil
	}
	if len(plan.remaining) == 0 {
		return finish()
	}
	if !flags.isolatedTS {
		tsServiceDirs, err := tsServiceDirectories(services)
		if err != nil {
			return err
		}
		if len(tsServiceDirs) > 0 {
			ctx.tsProgramCache = tsreader.NewProgramCache(tsServiceDirs)
			defer ctx.tsProgramCache.Close()
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Shared TypeScript program: %d service(s)\n", len(tsServiceDirs))
		}
	}

	steps := buildplan.Steps(plan.remaining)
	if !flags.parallel {
		if err := executeBuildSteps(cmd, steps, plan.tasks, ctx); err != nil {
			return err
		}
	} else {
		phases, err := buildplan.GroupIntoPhases(steps, plan.resolved)
		if err != nil {
			return err
		}
		for i, phase := range phases {
			phaseNames := make([]string, 0, len(phase))
			for _, step := range phase {
				phaseNames = append(phaseNames, stepLabel(step))
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Phase %d/%d: %s\n", i+1, len(phases), strings.Join(phaseNames, ", "))
			if err := executeBuildAllPhase(cmd, phase, plan.tasks, ctx); err != nil {
				return err
			}
		}
	}

	return finish()
}

// hookServices is the per-service view a BuildAllHook gets: every
// discovered service in build order with the output directories the cache
// stores and restores, so a hook can read a service this run did not load.
func hookServices(services []buildplan.Service) []registry.BuildAllService {
	out := make([]registry.BuildAllService, 0, len(services))
	for _, service := range services {
		out = append(out, registry.BuildAllService{
			Name:       service.Name,
			Kind:       string(service.Config.Kind),
			Dir:        service.Dir,
			OutputDirs: append([]string(nil), service.OutputDirs...),
		})
	}
	return out
}

// writeTypeScriptWorkspaceRoot writes the manifest that makes the generated
// TypeScript packages and the TypeScript implementations, or outside the
// default output root their mirrors (D65, amended), one Bun workspace
// rooted at the output root (tsgen.WorkspaceRoot, D51) when any service
// has a TypeScript package. The TypeScript generators write it beside the
// package they build; a service restored from the cache or found up to
// date brings back only its own package, and the implementations the root
// leaves out depend on every package on disk (D51, amended), so build-all
// writes it once every service is in place, before the dependency graph
// reads the output root.
func writeTypeScriptWorkspaceRoot(outputRoot, schemasRoot string, services []buildplan.Service, n naming.Naming) error {
	repoRoot := filepath.Dir(schemasRoot)
	for _, service := range services {
		for _, dir := range []string{
			generator.TypesDir(outputRoot, registry.LangTypeScript, service.Name),
			generator.SDKDir(outputRoot, registry.LangTypeScript, service.Name),
		} {
			if slices.Contains(service.OutputDirs, dir) {
				return tsgen.WorkspaceRoot{
					OutputRoot:     outputRoot,
					RepositoryRoot: repoRoot,
					Mirrored:       tsgen.Mirrored(outputRoot, schemasRoot),
					Naming:         n,
					Paths:          n.LocalPaths(repoRoot),
					Providers:      workspaceProviderDirs(services),
				}.Write()
			}
		}
	}
	return nil
}

// workspaceProviderDirs returns the resolved directories of any npm-named
// runtime providers declared with a workspace: spec across services (#608).
func workspaceProviderDirs(services []buildplan.Service) []string {
	var out []string
	for _, svc := range services {
		if svc.Config == nil {
			continue
		}
		for _, entry := range svc.Config.Providers {
			if !schemaconfig.IsProviderPackageName(entry) {
				continue
			}
			resolved, err := schemaconfig.ResolveProviderPackage(svc.Dir, entry)
			if err != nil || !strings.HasPrefix(strings.TrimSpace(resolved.Spec), "workspace:") || resolved.Dir == "" {
				continue
			}
			real, err := filepath.EvalSymlinks(resolved.Dir)
			if err != nil {
				continue
			}
			if !slices.Contains(strings.Split(filepath.ToSlash(filepath.Clean(real)), "/"), "node_modules") {
				out = append(out, real)
			}
		}
	}
	return out
}

// runBuildAllHooks runs the hooks in registration order and stops at the
// first failure. The error names the hook: once extensions register hooks,
// "creating <dir>: permission denied" alone does not say whose hook failed.
func runBuildAllHooks(ctx context.Context, hooks []registry.BuildAllHook, bc registry.BuildAllContext) error {
	for _, hook := range hooks {
		if err := hook.Run(ctx, bc); err != nil {
			return fmt.Errorf("build-all hook %s: %w", hook.Name, err)
		}
	}
	return nil
}

// emitSchemaDeps writes the package graph to <out>/.deps.json and, when
// copyPath is set, to that copy. Every discovered service's expected output
// directories say which service produced which package: that is each
// package's service field, and a package under no service's directory fails
// the build rather than entering the graph unowned. dirs are the
// extensions' package directories (registry.PackageDir), whose packages
// enter the graph too, and so do the runtime provider packages each API's
// config lists (D159, #608), with an edge from the API package that links
// each one.
func emitSchemaDeps(cmd *cobra.Command, outputRoot, copyPath string, services []buildplan.Service, dirs []registry.PackageDir) error {
	extra := make([]schemadeps.PackageDir, len(dirs))
	for i, d := range dirs {
		extra[i] = schemadeps.PackageDir{Language: d.Language, Dir: d.Dir, Kind: d.Kind}
	}
	producers := make(map[string]string)
	for _, service := range services {
		for _, dir := range service.OutputDirs {
			rel, err := filepath.Rel(outputRoot, dir)
			if err != nil {
				return err
			}
			producers[filepath.ToSlash(rel)] = service.Name
		}
	}
	providers, err := graphProviders(services)
	if err != nil {
		return fmt.Errorf("emitting %s: %w", schemadeps.DepsFileName, err)
	}
	if err := schemadeps.EmitWithProviders(outputRoot, producers, copyPath, providers, extra...); err != nil {
		return fmt.Errorf("emitting %s: %w", schemadeps.DepsFileName, err)
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Wrote %s\n", schemadeps.DepsPath(outputRoot))
	if copyPath != "" {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Wrote %s\n", copyPath)
	}
	return nil
}

type serviceBuildPlan struct {
	remaining []buildplan.Service
	tasks     map[string]buildAllTask
	resolved  map[string]bool
}

// plan hashes against the full discovery, including services that a schema
// references without a build edge, but only resolves and schedules selected.
// A closure trusts local stamps only. Shared restores, stores and cleaning
// remain opt-in for build-all --cache.
func (ctx *buildAllTaskContext) plan(cmd *cobra.Command, services, selected []buildplan.Service, cfg buildcache.Config, apiLanguage map[string]string, reuseStamps bool) (*serviceBuildPlan, error) {
	ctx.serviceByName = make(map[string]buildplan.Service, len(services))
	for _, service := range services {
		ctx.serviceByName[service.Name] = service
	}
	ctx.hasher = buildcache.NewInputHasher(services, cfg, ctx.naming).WithCache(ctx.cacheRoot).WithRegistry(ctx.registry)
	hashes := ctx.hasher.HashAll(services)
	plan := &serviceBuildPlan{tasks: make(map[string]buildAllTask), resolved: make(map[string]bool)}
	for _, service := range selected {
		name := service.Name
		if language := apiLanguage[name]; language != "" {
			// Scaffold and output checks must see the same language as generation.
			overridden, err := withAPILanguage(service.Config, language)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			service.Config = overridden
			service.OutputDirs, err = generator.ExpectedOutputDirs(cfg.OutputRoot, overridden, service.Dir, ctx.registry)
			if err != nil {
				return nil, err
			}
		}
		task := buildAllTask{
			service:             service,
			apiLanguage:         apiLanguage[name],
			skipFormat:          ctx.skipFormat,
			forceWorkersBundles: ctx.forceWorkersBundles && service.Config.Kind == ir.SchemaKindStack,
			tree:                ctx.hasher.Tree(name),
		}
		task.inputHash = task.key(hashes[name])
		if ctx.cacheRoot != "" {
			for _, dir := range service.OutputDirs {
				rel, err := filepath.Rel(ctx.repoRoot, dir)
				if err != nil {
					return nil, err
				}
				task.outputRels = append(task.outputRels, filepath.ToSlash(rel))
			}
		}
		if reuseStamps && !ctx.needsBuild(service, services) {
			ok, action, postTree := resolveBuildAllTask(task, ctx.hasher, ctx.trees, ctx.cacheRoot, cfg, cmd.ErrOrStderr())
			if postTree != "" {
				// Restoring projections.lock changed the tree of a dependency.
				ctx.hasher.UpdateTree(service, postTree)
				hashes = ctx.hasher.HashAll(services)
			}
			if ok {
				if err := pruneServiceOutputs(ctx.outputRoot, name, service.OutputDirs, cmd.OutOrStdout()); err != nil {
					return nil, err
				}
				if err := buildcache.WriteServiceOutputs(ctx.outputRoot, name, service.OutputDirs); err != nil {
					return nil, fmt.Errorf("recording outputs for %s: %w", name, err)
				}
				plan.resolved[name] = true
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  OK: %s (%s)\n", name, action)
				continue
			}
		}
		plan.remaining = append(plan.remaining, service)
		plan.tasks[name] = task
	}
	if ctx.cacheRoot != "" {
		for _, service := range plan.remaining {
			if err := invalidateBuildStamp(ctx.outputRoot, service.Name); err != nil {
				return nil, err
			}
			for _, dir := range service.OutputDirs {
				if err := buildcache.CleanOutputDir(dir); err != nil {
					return nil, fmt.Errorf("cleaning output dir for %s: %w", service.Name, err)
				}
			}
		}
	}
	return plan, nil
}

// Stamps only cover generated outputs. Scaffolds, site configuration and
// mirrors can need work even if every generated output is present.
func (ctx *buildAllTaskContext) needsBuild(service buildplan.Service, services []buildplan.Service) bool {
	return (ctx.scaffoldRoot != "" && ctx.implementationNeedsBuild(service, false)) ||
		ctx.stackNeedsImplementation(service, services) ||
		siteNeedsConfig(service, ctx.repoRoot, ctx.naming) || siteNeedsMirror(service, ctx.outputRoot, ctx.schemasRoot)
}

// Each API server builds after the SDKs of the APIs it calls.
func executeBuildSteps(cmd *cobra.Command, steps []buildplan.Step, tasks map[string]buildAllTask, ctx buildAllTaskContext) error {
	for _, step := range steps {
		// stack dev --watch ends its command's context on Ctrl-C.
		if ctx := cmd.Context(); ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		postTree, err := executeBuildAllStep(cmd.OutOrStdout(), cmd.ErrOrStderr(), tasks[step.Service.Name], step.Stage, ctx)
		if err != nil {
			return err
		}
		if postTree != "" {
			ctx.hasher.UpdateTree(step.Service, postTree)
		}
	}
	return nil
}

func resolveBuildAllTask(task buildAllTask, hasher *buildcache.InputHasher, trees *sourceTrees, cacheRoot string, cfg buildcache.Config, errOut io.Writer) (bool, string, string) {
	name := task.service.Name
	entry := ""
	if cacheRoot != "" {
		entry = buildcache.FindEntry(cacheRoot, "schemas", name, task.inputHash)
	}
	if buildcache.ReadStamp(cfg.OutputRoot, name) == task.inputHash && stampedOutputsExist(task, cfg, entry) {
		action := "up to date"
		if entry == "" && cacheRoot != "" {
			if err := buildcache.StoreEntry(cacheRoot, "schemas", name, task.inputHash, cfg.SchemasRoot, task.outputRels, task.tree, task.service.Dir); err != nil {
				_, _ = fmt.Fprintf(errOut, "    cache store failed for %s: %v\n", name, err)
			} else {
				action += ", cache backfilled"
			}
		}
		return true, action, ""
	}

	if entry == "" {
		return false, "", ""
	}
	if err := invalidateBuildStamp(cfg.OutputRoot, name); err != nil {
		return false, "", ""
	}
	if _, err := buildcache.RestoreEntry(entry, cfg.SchemasRoot); err != nil {
		_, _ = fmt.Fprintf(errOut, "    cache restore failed for %s: %v; rebuilding\n", name, err)
		_ = buildcache.DropEntry(cacheRoot, "schemas", name, task.inputHash)
		return false, "", ""
	}
	// A restore may write projections.lock. With a file saved meanwhile the
	// tree is not what the entry was built from, and the stamp stays under
	// the key it was found by, which the next build does not compute.
	stampHash := task.inputHash
	postTree := ""
	if currentTree := buildcache.TreeDigest(task.service.Dir); currentTree != task.tree && len(trees.edited(task.service.Dir)) == 0 {
		postTree = currentTree
		if hasher != nil {
			stampHash = task.key(hasher.RecomputeWithTree(task.service, currentTree))
		}
	}
	if err := writeBuildStamp(cfg.OutputRoot, task.service, stampHash); err != nil {
		_, _ = fmt.Fprintf(errOut, "    stamp write failed for %s: %v; rebuilding\n", name, err)
		return false, "", postTree
	}
	return true, "restored from cache", postTree
}

func stampedDirsExist(entry string, repoRoot string, expectedDirs []string) bool {
	if entry == "" {
		return outputDirsExist(expectedDirs)
	}
	rels, err := buildcache.EntryOutputRels(entry)
	if err != nil {
		return false
	}
	dirs := make([]string, 0, len(rels))
	for _, rel := range rels {
		dirs = append(dirs, filepath.Join(repoRoot, filepath.FromSlash(rel)))
	}
	return outputDirsExist(dirs)
}

func outputDirsExist(dirs []string) bool {
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return false
		}
		hasGeneratedOutput := false
		for _, entry := range entries {
			if entry.Name() != "node_modules" && entry.Name() != "target" {
				hasGeneratedOutput = true
				break
			}
		}
		if !hasGeneratedOutput {
			return false
		}
	}
	return true
}

type buildAllTaskContext struct {
	outputRoot     string
	schemasRoot    string
	repoRoot       string
	cacheRoot      string
	loadOpts       []loader.Option
	schemaCache    *sharedSchemaCache
	tsProgramCache *tsreader.ProgramCache
	serviceByName  map[string]buildplan.Service
	profileWriter  io.Writer
	profileEnabled bool
	skipFormat     bool
	naming         naming.Naming
	registry       *registry.Registry

	// The hasher is refreshed between phases when a build changes its tree.
	hasher *buildcache.InputHasher

	// scaffoldRoot is the repository root under --scaffold, else empty.
	scaffoldRoot string

	// forceWorkersBundles is generator.Options.ForceWorkersBundles.
	forceWorkersBundles bool

	// clock is generator.Options.Clock.
	clock codegen.Clock

	// loaded hands each split service's base stage result to its server
	// stage.
	loaded *loadedServices

	// imports resolves cross-repo imported services from [imports.<alias>].
	imports *importedCatalog

	// trees are the services' files as they were before the build read any.
	trees *sourceTrees
}

// loadedServices holds what each split service's base stage loaded until
// its server stage takes it. Steps of one phase run concurrently.
type loadedServices struct {
	mu      sync.Mutex
	results map[string]*buildServiceResult
}

func newLoadedServices() *loadedServices {
	return &loadedServices{results: map[string]*buildServiceResult{}}
}

func (l *loadedServices) put(name string, result *buildServiceResult) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.results[name] = result
}

func (l *loadedServices) take(name string) *buildServiceResult {
	l.mu.Lock()
	defer l.mu.Unlock()
	result := l.results[name]
	delete(l.results, name)
	return result
}

// implementationNeedsBuild checks for a missing implementation scaffold.
// When building a stack, refresh its mirrors too. The project's source
// files are outside the schema input hash. Rust always uses mirrors and
// TypeScript uses them outside the default workspace (D65).
func (ctx *buildAllTaskContext) implementationNeedsBuild(service buildplan.Service, forStack bool) bool {
	if service.Config.Kind != ir.SchemaKindAPI {
		return false
	}
	outputs, err := registry.ParseOutputs(service.Config.Outputs, ctx.registry)
	if err != nil || !outputs.APIEnabled() {
		return false
	}
	var exists bool
	switch outputs.API.Language {
	case registry.APILanguageGo:
		exists, err = apigen.ImplementationExists(ctx.naming.GoImplementationDir(ctx.repoRoot, service.Name))
	case registry.APILanguageTypeScript:
		if forStack && tsgen.Mirrored(ctx.outputRoot, ctx.schemasRoot) {
			return true
		}
		exists, err = tsrestgen.ImplementationExists(ctx.naming.TypeScriptImplementationDir(ctx.repoRoot, service.Name))
	case registry.APILanguageRust:
		if forStack {
			return true
		}
		exists, err = rustrestgen.ImplementationExists(ctx.naming.RustImplementationDir(ctx.repoRoot, service.Name))
	default:
		return false
	}
	return err == nil && !exists
}

// siteNeedsConfig reports whether service is a site whose package, at the
// [implementation_paths] site template under repoRoot, holds no typed
// browser config: the site's build writes it there, and scaffolds the
// package when it is missing, outside the outputs the cache stores (D55).
func siteNeedsConfig(service buildplan.Service, repoRoot string, names naming.Naming) bool {
	if service.Config.Kind != ir.SchemaKindSite {
		return false
	}
	_, err := os.Stat(filepath.Join(names.SiteImplementationDir(repoRoot, service.Name), sitegen.ConfigFile))
	return err != nil
}

// siteNeedsMirror reports whether service is a site and outputRoot is not
// the default one: the site's build there brings its mirror up to date with
// its package, which the cache's inputs do not cover, so it builds on
// every run (D65, amended).
func siteNeedsMirror(service buildplan.Service, outputRoot, schemasRoot string) bool {
	return service.Config.Kind == ir.SchemaKindSite && tsgen.Mirrored(outputRoot, schemasRoot)
}

// stackNeedsImplementation checks the APIs a stack's last build recorded
// as references (D41) and every API they call for scaffolds and mirrors.
func (ctx *buildAllTaskContext) stackNeedsImplementation(service buildplan.Service, services []buildplan.Service) bool {
	if service.Config.Kind != ir.SchemaKindStack {
		return false
	}
	byName := make(map[string]buildplan.Service, len(services))
	for _, s := range services {
		byName[s.Name] = s
	}
	seen := map[string]bool{}
	queue := buildcache.ReadSchemaReferences(ctx.schemasRoot, service.Name).References
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		member, ok := byName[name]
		if seen[name] || !ok || member.Config.Kind != ir.SchemaKindAPI {
			continue
		}
		seen[name] = true
		if ctx.implementationNeedsBuild(member, true) {
			return true
		}
		for _, call := range member.Config.Calls {
			queue = append(queue, call.Name)
		}
	}
	return false
}

// stepLabel names a step in build-all's log: the service, and the stage
// when the step builds part of it.
func stepLabel(step buildplan.Step) string {
	if step.Stage == buildplan.StageAll {
		return step.Service.Name
	}
	return fmt.Sprintf("%s (%s)", step.Service.Name, step.Stage)
}

type phaseWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (w phaseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.w.Write(p)
}

func executeBuildAllPhase(cmd *cobra.Command, phase []buildplan.Step, taskByName map[string]buildAllTask, ctx buildAllTaskContext) error {
	// Cobra accepts arbitrary writers, including a single buffer shared
	// by stdout, stderr and the profiler. Serialize writes across all three.
	var mu sync.Mutex
	out := phaseWriter{&mu, cmd.OutOrStdout()}
	errOut := phaseWriter{&mu, cmd.ErrOrStderr()}
	ctx.profileWriter = phaseWriter{&mu, ctx.profileWriter}

	var wg sync.WaitGroup
	errCh := make(chan error, len(phase))
	postTrees := make([]string, len(phase))
	for i, step := range phase {
		task := taskByName[step.Service.Name]
		wg.Add(1)
		go func() {
			defer wg.Done()
			postTree, err := executeBuildAllStep(out, errOut, task, step.Stage, ctx)
			if err != nil {
				errCh <- err
				return
			}
			postTrees[i] = postTree
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			return err
		}
	}
	if ctx.hasher != nil {
		for i, postTree := range postTrees {
			if postTree != "" {
				ctx.hasher.UpdateTree(phase[i].Service, postTree)
			}
		}
	}
	return nil
}

// executeBuildAllStep runs one stage of a service's build. A base stage
// keeps what it loaded for the service's server stage; a whole or server
// stage finishes the service: it stores the cache entry and writes the
// stamp over every output. When the build wrote files inside service.Dir
// (such as projections.lock), it returns the updated tree digest so the
// caller can refresh the hasher before dependent services run. When someone
// else did, or changed another file the service's key covers, which of the
// two the output holds is not known: it stores and stamps nothing and
// returns no digest.
func executeBuildAllStep(out, errOut io.Writer, task buildAllTask, stage buildplan.Stage, ctx buildAllTaskContext) (string, error) {
	service := task.service
	var prof *profile.Profiler
	if ctx.profileEnabled {
		prof = profile.New(service.Name, ctx.profileWriter)
	}
	var loaded *buildServiceResult
	generatorStage := registry.StageAll
	switch stage {
	case buildplan.StageBase:
		generatorStage = registry.StageBase
	case buildplan.StageServer:
		generatorStage = registry.StageServer
		if loaded = ctx.loaded.take(service.Name); loaded == nil {
			return "", fmt.Errorf("%s: the server stage ran before the base stage", service.Name)
		}
	}
	if loaded == nil {
		loaded = ctx.schemaCache.loaded(service.Name)
	}
	result, err := buildService(buildServiceOptions{
		ServicePath: service.Dir,
		OutputRoot:  ctx.outputRoot,
		SchemasRoot: ctx.schemasRoot,
		Paths:       ctx.naming.LocalPaths(ctx.repoRoot),
		// The load reads an API's authDb from the build's schema cache.
		LoadOptions: append(buildAllTaskLoadOptions(ctx), loader.WithDependencyLoader(func(name string) (*ir.Schema, error) {
			return loadBuildAllDependency(name, ctx, prof)
		})),
		LoadDependency: func(name string) (*ir.Schema, error) {
			return loadBuildAllDependency(name, ctx, prof)
		},
		DependencyConfig: ctx.imports.wrapDependencyConfig(func(name string) (*schemaconfig.SchemaConfig, bool) {
			dep, ok := ctx.serviceByName[name]
			return dep.Config, ok
		}),
		LoadDependencyConfig: ctx.imports.wrapLoadDependencyConfig(func(name string) (*schemaconfig.SchemaConfig, error) {
			dep, ok := ctx.serviceByName[name]
			if !ok {
				return nil, fmt.Errorf("schema service %s not found", name)
			}
			return dep.Config, nil
		}),
		DependencyFieldNames: ctx.imports.fieldNamesFunc(),
		DependencyArtifacts:  ctx.imports.artifactsFunc(),
		Log:                  out,
		Profile:              prof,
		SkipFormat:           task.skipFormat,
		Naming:               ctx.naming,
		Registry:             ctx.registry,
		APILanguage:          task.apiLanguage,

		Stage:               generatorStage,
		Loaded:              loaded,
		ImplementationRoot:  ctx.scaffoldRoot,
		ForceWorkersBundles: task.forceWorkersBundles,
		Clock:               ctx.clock,
		WroteSource:         ctx.trees.wrote,
	})
	if err != nil {
		return "", fmt.Errorf("%s: %w", service.Name, err)
	}
	ctx.schemaCache.set(service.Name, result.Schema, result.Config)
	if stage == buildplan.StageBase {
		ctx.loaded.put(service.Name, result)
		return "", nil
	}
	// The build wrote the authoring-import depfile; the stored key and the
	// stamp must include it (see buildcache/authoring.go). Storing under the
	// pre-build hash would let a worktree with different import contents
	// false-hit this entry. The stamp is written without --cache too: it is
	// the key a later step (an image build, a CI cache) reads to tell whether
	// the generated output is current.
	inputHash := task.key(ctx.hasher.Recompute(service))
	postTree := ""
	postHash := inputHash
	if currentTree := buildcache.TreeDigest(service.Dir); currentTree != task.tree {
		postTree = currentTree
		postHash = task.key(ctx.hasher.RecomputeWithTree(service, currentTree))
	}
	// Compared after every file of the key was read for it, so one saved
	// since is either out of the key or found here.
	if edited := ctx.editedSources(service); len(edited) > 0 {
		if err := invalidateBuildStamp(ctx.outputRoot, service.Name); err != nil {
			return "", fmt.Errorf("%s: %w", service.Name, err)
		}
		for i, file := range edited {
			edited[i] = diagnosticPath(file)
		}
		without := "not stamped"
		if ctx.cacheRoot != "" {
			without = "not cached or stamped"
		}
		_, _ = fmt.Fprintf(out, "  OK: %s (built, %s: %s changed while it built)\n", service.Name, without, listSome(edited))
		return "", nil
	}
	if ctx.cacheRoot != "" {
		if err := buildcache.StoreEntry(ctx.cacheRoot, "schemas", service.Name, inputHash, ctx.schemasRoot, task.outputRels, task.tree, service.Dir); err != nil {
			_, _ = fmt.Fprintf(errOut, "    cache store failed for %s: %v\n", service.Name, err)
		}
		// When the build wrote projections.lock (or another file inside
		// service.Dir), also store under the post-write key so a later
		// checkout that already has projections.lock (or a second run in
		// this checkout after dist is removed) hits the cache too.
		if postTree != "" && postHash != inputHash {
			if err := buildcache.StoreEntry(ctx.cacheRoot, "schemas", service.Name, postHash, ctx.schemasRoot, task.outputRels, postTree, service.Dir); err != nil {
				_, _ = fmt.Fprintf(errOut, "    cache store failed for %s: %v\n", service.Name, err)
			}
		}
		if err := buildcache.PruneEntries(ctx.cacheRoot, "schemas", service.Name, 5); err != nil {
			_, _ = fmt.Fprintf(errOut, "    cache prune failed for %s: %v\n", service.Name, err)
		}
	}
	if err := writeBuildStamp(ctx.outputRoot, service, postHash); err != nil {
		return postTree, fmt.Errorf("%s: write stamp: %w", service.Name, err)
	}
	if ctx.cacheRoot != "" {
		_, _ = fmt.Fprintf(out, "  OK: %s (built, cached)\n", service.Name)
		return postTree, nil
	}
	_, _ = fmt.Fprintf(out, "  OK: %s (built)\n", service.Name)
	return postTree, nil
}

func loadBuildAllDependency(name string, ctx buildAllTaskContext, prof *profile.Profiler) (*ir.Schema, error) {
	if schema, ok := ctx.schemaCache.get(name); ok {
		return schema, nil
	}
	service, ok := ctx.serviceByName[name]
	if !ok {
		if ctx.imports != nil {
			_, svc, err := ctx.imports.lookup(name)
			if err != nil {
				return nil, err
			}
			if svc != nil {
				ctx.schemaCache.set(name, svc.Schema, svc.Config)
				return svc.Schema, nil
			}
		}
		return nil, fmt.Errorf("schema service %s not found", name)
	}
	loadOpts := append([]loader.Option(nil), ctx.loadOpts...)
	if ctx.tsProgramCache != nil {
		loadOpts = append(loadOpts, loader.WithTSProgramCache(ctx.tsProgramCache))
	}
	loadOpts = append(loadOpts, loader.WithProfiler(prof))
	schema, cfg, err := loader.LoadServiceWithConfig(service.Dir, loadOpts...)
	if err != nil {
		return nil, err
	}
	ctx.schemaCache.set(name, schema, cfg)
	return schema, nil
}

func buildAllTaskLoadOptions(ctx buildAllTaskContext) []loader.Option {
	loadOpts := append([]loader.Option(nil), ctx.loadOpts...)
	if ctx.tsProgramCache != nil {
		loadOpts = append(loadOpts, loader.WithTSProgramCache(ctx.tsProgramCache))
	}
	return loadOpts
}

// tsServiceDirectories lists the services the shared TypeScript program
// covers: every one whose load runs the TypeScript frontend, which includes
// a service with a data-form config and src/*.schema.ts files.
func tsServiceDirectories(services []buildplan.Service) ([]string, error) {
	var dirs []string
	for _, service := range services {
		ts, err := loader.HasTSFrontend(service.Dir)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", service.Name, err)
		}
		if ts {
			dirs = append(dirs, service.Dir)
		}
	}
	sort.Strings(dirs)
	return dirs, nil
}

type profileTotals struct {
	mu     sync.Mutex
	totals map[string]profileTotal
}

type profileTotal struct {
	duration int
	count    int
}

func newProfileTotals() *profileTotals {
	return &profileTotals{totals: make(map[string]profileTotal)}
}

func (p *profileTotals) Write(data []byte) (int, error) {
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) != 4 || parts[0] != "superschematic-profile" {
			continue
		}
		phase := strings.TrimPrefix(parts[2], "phase=")
		durationText := strings.TrimPrefix(parts[3], "duration_ms=")
		duration, err := strconv.Atoi(durationText)
		if err != nil || phase == parts[2] {
			continue
		}
		p.mu.Lock()
		total := p.totals[phase]
		total.duration += duration
		total.count++
		p.totals[phase] = total
		p.mu.Unlock()
	}
	return len(data), nil
}

func (p *profileTotals) print(w io.Writer) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.totals) == 0 {
		return
	}
	type item struct {
		phase string
		total profileTotal
	}
	items := make([]item, 0, len(p.totals))
	for phase, total := range p.totals {
		items = append(items, item{phase: phase, total: total})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].total.duration == items[j].total.duration {
			return items[i].phase < items[j].phase
		}
		return items[i].total.duration > items[j].total.duration
	})
	_, _ = fmt.Fprintln(w, "\nProfile summary (top cumulative phases):")
	limit := 15
	if len(items) < limit {
		limit = len(items)
	}
	for _, item := range items[:limit] {
		_, _ = fmt.Fprintf(w, "  %s: %dms across %d samples\n", item.phase, item.total.duration, item.total.count)
	}
}
