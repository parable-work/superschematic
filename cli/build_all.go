package cli

import (
	"context"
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
	apiLanguage string
}

type sharedSchemaCache struct {
	mu      sync.Mutex
	schemas map[string]*ir.Schema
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

func (c *sharedSchemaCache) set(name string, schema *ir.Schema) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.schemas[name] = schema
}

func runBuildAll(cmd *cobra.Command, a *app, flags *buildAllFlags, servicesRootArg string) error {
	servicesRoot, err := filepath.Abs(servicesRootArg)
	if err != nil {
		return fmt.Errorf("resolving services root: %w", err)
	}
	if info, err := os.Stat(servicesRoot); err != nil || !info.IsDir() {
		return fmt.Errorf("services root not found: %s", servicesRoot)
	}

	outputRoot := flags.out
	if outputRoot == "" {
		outputRoot = filepath.Join(servicesRoot, "..", "dist")
	}
	outputRoot, err = filepath.Abs(outputRoot)
	if err != nil {
		return fmt.Errorf("resolving output root: %w", err)
	}
	schemasRoot := filepath.Dir(servicesRoot)
	repoRoot := filepath.Dir(schemasRoot)
	cacheConfig := buildcache.Config{SchemasRoot: schemasRoot, OutputRoot: outputRoot, ToolDigest: a.toolDigest}

	// Resolved before any schema loads: the loader and generators take it as
	// an option; schemadeps (EmitFromDist, below) reads the active value.
	var discoveredDirs []string
	if entries, readErr := os.ReadDir(servicesRoot); readErr == nil {
		for _, e := range entries {
			if e.IsDir() {
				discoveredDirs = append(discoveredDirs, filepath.Join(servicesRoot, e.Name()))
			}
		}
	}
	activeNaming, reg, resolvedImports, err := a.openNamingForServices(cmd.Context(), flags.namingPath, filepath.Join(servicesRoot, ".."), discoveredDirs)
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

	// The discovery pass doubles as the schema catalog: entity schema
	// references in deploy documents resolve against it without adding build-order edges.
	catalog := make(map[string]registry.SchemaCatalogEntry, len(services))
	for _, service := range services {
		catalog[service.Name] = registry.SchemaCatalogEntry{Kind: string(service.Config.Kind), AuthDB: service.Config.AuthDB}
	}
	loadOpts := []loader.Option{loader.WithSchemaCatalog(catalog), loader.WithNaming(activeNaming), loader.WithRegistry(reg)}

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

	tasks, hasher, hashes, err := makeBuildAllTasks(services, cacheConfig, cacheRoot, activeNaming, reg)
	if err != nil {
		return err
	}

	scaffoldRoot := ""
	if flags.scaffold {
		scaffoldRoot = repoRoot
	}
	resolved := make(map[string]bool)
	if cacheRoot != "" {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Cache: %s\n", cacheRoot)
		for i := range tasks {
			task := tasks[i]
			// The cache stores the generated outputs, not the scaffold,
			// so a service whose implementation --scaffold must write
			// builds, and so does a stack one of whose servers serves an
			// API with no implementation, which the stack's build
			// scaffolds.
			if scaffoldRoot != "" && needsImplementationScaffold(task.service, scaffoldRoot, activeNaming, reg) {
				continue
			}
			if stackNeedsImplementationScaffold(task.service, services, schemasRoot, activeNaming, reg) {
				continue
			}
			if siteNeedsConfig(task.service, repoRoot, activeNaming) || siteNeedsMirror(task.service, outputRoot, schemasRoot) {
				continue
			}
			ok, action, postTree := resolveBuildAllTask(task, hasher, cacheRoot, cacheConfig, cmd.ErrOrStderr())
			if ok {
				if err := pruneServiceOutputs(outputRoot, task.service.Name, task.service.OutputDirs, cmd.OutOrStdout()); err != nil {
					return err
				}
				if err := buildcache.WriteServiceOutputs(outputRoot, task.service.Name, task.service.OutputDirs); err != nil {
					return fmt.Errorf("recording outputs for %s: %w", task.service.Name, err)
				}
				resolved[task.service.Name] = true
				_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  OK: %s (%s)\n", task.service.Name, action)
			}
			if postTree != "" {
				// Restoring a cache entry wrote a file inside service.Dir
				// (such as projections.lock). Refresh the hasher and
				// downstream task hashes so dependents match the post-write
				// cache entries stored when this service built.
				hasher.UpdateTree(task.service, postTree)
				hashes = hasher.HashAll(services)
				for j := i + 1; j < len(tasks); j++ {
					tasks[j].inputHash = hashes[tasks[j].service.Name]
					tasks[j].tree = hasher.Tree(tasks[j].service.Name)
				}
			}
		}
	}

	remaining := make([]buildAllTask, 0, len(tasks))
	remainingServices := make([]buildplan.Service, 0, len(tasks))
	for _, task := range tasks {
		if resolved[task.service.Name] {
			continue
		}
		remaining = append(remaining, task)
		remainingServices = append(remainingServices, task.service)
		if cacheRoot != "" {
			for _, dir := range task.service.OutputDirs {
				if err := buildcache.CleanOutputDir(dir); err != nil {
					return fmt.Errorf("cleaning output dir for %s: %w", task.service.Name, err)
				}
			}
		}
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
	schemaCache := newSharedSchemaCache()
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
			SchemaFor:    schemaCache.get,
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
	if len(remaining) == 0 {
		return finish()
	}

	taskByName := make(map[string]buildAllTask, len(remaining))
	for _, task := range remaining {
		taskByName[task.service.Name] = task
	}

	serviceByName := make(map[string]buildplan.Service, len(services))
	var tsProgramCache *tsreader.ProgramCache
	for _, service := range services {
		serviceByName[service.Name] = service
	}
	if !flags.isolatedTS {
		tsServiceDirs, err := tsServiceDirectories(services)
		if err != nil {
			return err
		}
		if len(tsServiceDirs) > 0 {
			tsProgramCache = tsreader.NewProgramCache(tsServiceDirs)
			defer tsProgramCache.Close()
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Shared TypeScript program: %d service(s)\n", len(tsServiceDirs))
		}
	}

	ctx := buildAllTaskContext{
		outputRoot:     outputRoot,
		schemasRoot:    schemasRoot,
		repoRoot:       repoRoot,
		cacheRoot:      cacheRoot,
		loadOpts:       loadOpts,
		schemaCache:    schemaCache,
		tsProgramCache: tsProgramCache,
		serviceByName:  serviceByName,
		profileWriter:  errWriter,
		profileEnabled: flags.profile,
		skipFormat:     flags.skipFormat,
		naming:         activeNaming,
		registry:       reg,
		hasher:         hasher,
		hashes:         hashes,
		scaffoldRoot:   scaffoldRoot,
		loaded:         newLoadedServices(),
		imports:        importCatalog,
	}
	// The build orders outputs: each API's server builds after the SDKs
	// of the APIs it calls (docs/stack-model.md, section 3.3).
	steps := buildplan.Steps(remainingServices)
	if !flags.parallel {
		for _, step := range steps {
			postTree, err := executeBuildAllStep(cmd, taskByName[step.Service.Name], step.Stage, ctx)
			if err != nil {
				return err
			}
			if postTree != "" && ctx.hasher != nil {
				ctx.hasher.UpdateTree(step.Service, postTree)
			}
		}
	} else {
		phases, err := buildplan.GroupIntoPhases(steps, resolved)
		if err != nil {
			return err
		}
		for i, phase := range phases {
			phaseNames := make([]string, 0, len(phase))
			for _, step := range phase {
				phaseNames = append(phaseNames, stepLabel(step))
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Phase %d/%d: %s\n", i+1, len(phases), strings.Join(phaseNames, ", "))
			if err := executeBuildAllPhase(cmd, phase, taskByName, ctx); err != nil {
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

func makeBuildAllTasks(services []buildplan.Service, cfg buildcache.Config, cacheRoot string, names naming.Naming, reg *registry.Registry) ([]buildAllTask, *buildcache.InputHasher, map[string]string, error) {
	// Every build writes a stamp, cached or not, so the input hashes are
	// always computed. With a cache, a service that dist holds no build
	// of hashes with the depfiles its entry kept, so a fresh checkout
	// restores it. Each hash covers the keys of the naming file a build
	// of its service's kind reads (D203).
	repoRoot := filepath.Dir(cfg.SchemasRoot)
	hasher := buildcache.NewInputHasher(services, cfg, names).WithCache(cacheRoot).WithRegistry(reg)
	hashes := hasher.HashAll(services)
	tasks := make([]buildAllTask, 0, len(services))
	for _, service := range services {
		rels := make([]string, 0, len(service.OutputDirs))
		for _, dir := range service.OutputDirs {
			rel, err := filepath.Rel(repoRoot, dir)
			if err != nil {
				return nil, nil, nil, err
			}
			rels = append(rels, filepath.ToSlash(rel))
		}
		tasks = append(tasks, buildAllTask{
			service:    service,
			inputHash:  hashes[service.Name],
			outputRels: rels,
			tree:       hasher.Tree(service.Name),
		})
	}
	return tasks, hasher, hashes, nil
}

func resolveBuildAllTask(task buildAllTask, hasher *buildcache.InputHasher, cacheRoot string, cfg buildcache.Config, errOut io.Writer) (bool, string, string) {
	name := task.service.Name
	entry := buildcache.FindEntry(cacheRoot, "schemas", name, task.inputHash)
	if buildcache.ReadStamp(cfg.OutputRoot, name) == task.inputHash && stampedOutputsExist(entry, filepath.Dir(cfg.SchemasRoot), task.service.OutputDirs) {
		action := "up to date"
		if entry == "" {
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
	if _, err := buildcache.RestoreEntry(entry, cfg.SchemasRoot); err != nil {
		_, _ = fmt.Fprintf(errOut, "    cache restore failed for %s: %v; rebuilding\n", name, err)
		_ = buildcache.DropEntry(cacheRoot, "schemas", name, task.inputHash)
		return false, "", ""
	}
	stampHash := task.inputHash
	postTree := ""
	if currentTree := buildcache.TreeDigest(task.service.Dir); currentTree != task.tree {
		postTree = currentTree
		if hasher != nil {
			stampHash = hasher.RecomputeWithTree(task.service, currentTree)
		}
	}
	if err := buildcache.WriteStamp(cfg.OutputRoot, name, stampHash); err != nil {
		_, _ = fmt.Fprintf(errOut, "    stamp write failed for %s: %v; rebuilding\n", name, err)
		return false, "", postTree
	}
	return true, "restored from cache", postTree
}

func stampedOutputsExist(entry string, repoRoot string, expectedDirs []string) bool {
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

	// hasher and hashes support the post-build input-hash recompute: the
	// build writes the authoring-import depfile, and the stored cache key
	// must reflect it (see buildcache/authoring.go). hashes is read-only
	// after construction, so concurrent phase tasks may share it.
	hasher *buildcache.InputHasher
	hashes map[string]string

	// scaffoldRoot is the repository root under --scaffold, else empty.
	scaffoldRoot string

	// forceWorkersBundles is generator.Options.ForceWorkersBundles.
	forceWorkersBundles bool

	// loaded hands each split service's base stage result to its server
	// stage.
	loaded *loadedServices

	// imports resolves cross-repo imported services from [imports.<alias>].
	imports *importedCatalog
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

// needsImplementationScaffold reports whether service is a Go or
// TypeScript API whose implementation package, at the
// [implementation_paths] template of its language under repoRoot, is
// missing, so --scaffold must build it to write one.
func needsImplementationScaffold(service buildplan.Service, repoRoot string, names naming.Naming, reg *registry.Registry) bool {
	if service.Config.Kind != ir.SchemaKindAPI {
		return false
	}
	outputs, err := registry.ParseOutputs(service.Config.Outputs, reg)
	if err != nil || !outputs.APIEnabled() {
		return false
	}
	var exists bool
	switch outputs.API.Language {
	case registry.APILanguageGo:
		exists, err = apigen.ImplementationExists(names.GoImplementationDir(repoRoot, service.Name))
	case registry.APILanguageTypeScript:
		exists, err = tsrestgen.ImplementationExists(names.TypeScriptImplementationDir(repoRoot, service.Name))
	case registry.APILanguageRust:
		exists, err = rustrestgen.ImplementationExists(names.RustImplementationDir(repoRoot, service.Name))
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

// stackNeedsImplementationScaffold reports whether service is a stack
// that serves a Go or TypeScript API whose implementation is missing,
// which the stack's build scaffolds (docs/stack-model.md, sections 8.5 and
// 8.6). The APIs a stack
// serves are those its last build recorded as its references (D41) and
// every API they call; a stack with no record builds anyway.
func stackNeedsImplementationScaffold(service buildplan.Service, services []buildplan.Service, schemasRoot string, names naming.Naming, reg *registry.Registry) bool {
	if service.Config.Kind != ir.SchemaKindStack {
		return false
	}
	byName := make(map[string]buildplan.Service, len(services))
	for _, s := range services {
		byName[s.Name] = s
	}
	seen := map[string]bool{}
	queue := buildcache.ReadSchemaReferences(schemasRoot, service.Name).References
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		member, ok := byName[name]
		if seen[name] || !ok || member.Config.Kind != ir.SchemaKindAPI {
			continue
		}
		seen[name] = true
		if needsImplementationScaffold(member, filepath.Dir(schemasRoot), names, reg) {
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

func executeBuildAllPhase(cmd *cobra.Command, phase []buildplan.Step, taskByName map[string]buildAllTask, ctx buildAllTaskContext) error {
	var wg sync.WaitGroup
	errCh := make(chan error, len(phase))
	postTrees := make([]string, len(phase))
	for i, step := range phase {
		task := taskByName[step.Service.Name]
		wg.Add(1)
		go func() {
			defer wg.Done()
			postTree, err := executeBuildAllStep(cmd, task, step.Stage, ctx)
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
// caller can refresh the hasher before dependent services run.
func executeBuildAllStep(cmd *cobra.Command, task buildAllTask, stage buildplan.Stage, ctx buildAllTaskContext) (string, error) {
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
		Log:                  cmd.OutOrStdout(),
		Profile:              prof,
		SkipFormat:           ctx.skipFormat,
		Naming:               ctx.naming,
		Registry:             ctx.registry,
		APILanguage:          task.apiLanguage,

		Stage:               generatorStage,
		Loaded:              loaded,
		ImplementationRoot:  ctx.scaffoldRoot,
		ForceWorkersBundles: ctx.forceWorkersBundles,
	})
	if err != nil {
		return "", fmt.Errorf("%s: %w", service.Name, err)
	}
	ctx.schemaCache.set(service.Name, result.Schema)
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
	inputHash := task.inputHash
	if ctx.hasher != nil {
		inputHash = ctx.hasher.Recompute(service)
	}
	postTree := ""
	postHash := inputHash
	if ctx.hasher != nil {
		if currentTree := buildcache.TreeDigest(service.Dir); currentTree != task.tree {
			postTree = currentTree
			postHash = ctx.hasher.RecomputeWithTree(service, currentTree)
		}
	}
	if ctx.cacheRoot != "" {
		if err := buildcache.StoreEntry(ctx.cacheRoot, "schemas", service.Name, inputHash, ctx.schemasRoot, task.outputRels, task.tree, service.Dir); err != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "    cache store failed for %s: %v\n", service.Name, err)
		}
		// When the build wrote projections.lock (or another file inside
		// service.Dir), also store under the post-write key so a later
		// checkout that already has projections.lock (or a second run in
		// this checkout after dist is removed) hits the cache too.
		if postTree != "" && postHash != inputHash {
			if err := buildcache.StoreEntry(ctx.cacheRoot, "schemas", service.Name, postHash, ctx.schemasRoot, task.outputRels, postTree, service.Dir); err != nil {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "    cache store failed for %s: %v\n", service.Name, err)
			}
		}
		if err := buildcache.PruneEntries(ctx.cacheRoot, "schemas", service.Name, 5); err != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "    cache prune failed for %s: %v\n", service.Name, err)
		}
	}
	// build --with-deps runs this task without input hashes and writes no
	// stamp.
	if postHash != "" {
		if err := buildcache.WriteStamp(ctx.outputRoot, service.Name, postHash); err != nil {
			return postTree, fmt.Errorf("%s: write stamp: %w", service.Name, err)
		}
	}
	if ctx.cacheRoot != "" {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  OK: %s (built, cached)\n", service.Name)
		return postTree, nil
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  OK: %s (built)\n", service.Name)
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
				ctx.schemaCache.set(name, svc.Schema)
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
	schema, _, err := loader.LoadServiceWithConfig(service.Dir, loadOpts...)
	if err != nil {
		return nil, err
	}
	ctx.schemaCache.set(name, schema)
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
