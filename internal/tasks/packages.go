package tasks

import (
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/schemadeps"
	"github.com/parable-work/superschematic/tasks"
)

// packageGraph indexes the committed build-all graph. A plan must be a
// function of the commit, even in a checkout with stale generated manifests.
type packageGraph struct {
	graph schemadeps.Graph
	byDir map[string]schemadeps.Package
}

func (c *schemaDepsCache) loadPackages(root string) (*packageGraph, error) {
	if g := c.packages[root]; g != nil {
		return g, nil
	}
	// The covering pass has already resolved the direct services.
	prep := c.preparedByDir[root]
	if prep == nil || prep.names.Deps.Copy == "" {
		return nil, fmt.Errorf("schema root %q: by \"package\" requires a tracked [deps] copy from build-all", root)
	}
	file := path.Join(path.Dir(root), prep.names.Deps.Copy)
	g, err := readPackageGraph(c.tree, root, file)
	if err == nil {
		c.packages[root] = g
	}
	return g, err
}

func readPackageGraph(tree registry.TaskTree, root, file string) (*packageGraph, error) {
	entry, ok := tree.Entry(file)
	if !ok || entry.Mode != ModeFile && entry.Mode != ModeExecutable {
		return nil, fmt.Errorf("by \"package\": [deps] copy %q must be a tracked regular file", file)
	}
	data, err := tree.Read(file)
	if err != nil {
		return nil, err
	}
	g := &packageGraph{byDir: map[string]schemadeps.Package{}}
	if err := json.Unmarshal(data, &g.graph); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if g.graph.Version != schemadeps.GraphVersion {
		return nil, fmt.Errorf("%s: unsupported package graph version %d", file, g.graph.Version)
	}
	seen := map[string]bool{}
	for _, pkg := range g.graph.Packages {
		if pkg.Language == "" || pkg.ID == "" || seen[pkg.Key()] {
			return nil, fmt.Errorf("%s: invalid or duplicate package %q", file, pkg.Key())
		}
		seen[pkg.Key()] = true
		// Runtime providers point outside dist. Their tracked files remain
		// ordinary consumer inputs, never outputs of a schema build.
		if pkg.Kind == schemadeps.ProviderKind {
			continue
		}
		if pkg.Service == "" || tasks.CheckPath(pkg.Path) != nil || tasks.HasWildcard(pkg.Path) {
			return nil, fmt.Errorf("%s: package %s requires an owning service and literal directory under dist, got %q", file, pkg.Key(), pkg.Path)
		}
		dir := path.Join(root, "dist", pkg.Path)
		if prev, found := g.byDir[dir]; found {
			return nil, fmt.Errorf("%s: packages %s and %s share %s", file, prev.Key(), pkg.Key(), dir)
		}
		g.byDir[dir] = pkg
	}
	// One consumer can restore multiple packages concurrently. Two packages
	// must never supply files under the same directory.
	for _, dir := range slices.Sorted(maps.Keys(g.byDir)) {
		for parent := path.Dir(dir); parent != path.Dir(parent); parent = path.Dir(parent) {
			if outer, ok := g.byDir[parent]; ok {
				return nil, fmt.Errorf("%s: package %s overlaps %s at %s", file, g.byDir[dir].Key(), outer.Key(), dir)
			}
		}
	}
	return g, nil
}

func (g *packageGraph) containing(file string) (string, schemadeps.Package, bool) {
	for ; path.Dir(file) != file; file = path.Dir(file) {
		if p, ok := g.byDir[file]; ok {
			return file, p, true
		}
	}
	return "", schemadeps.Package{}, false
}

type packageMatch struct {
	producer string
	access   registry.TaskGeneratedAccess
}

type packageRoots struct {
	all, full []string
}

// A compiled crate needs every package in its dependency closure, even if
// a sibling manifest also references that package.
func (r *packageRoots) closure(g *schemadeps.Graph, language string) ([]string, map[string]bool, error) {
	all, err := g.Closure(language, r.all)
	if err != nil || len(r.full) == len(r.all) {
		return all, nil, err
	}
	full, err := g.Closure(language, r.full)
	if err != nil {
		return nil, nil, err
	}
	manifests := make(map[string]bool, len(all))
	for _, id := range all {
		manifests[id] = true
	}
	for _, id := range full {
		delete(manifests, id)
	}
	return all, manifests, nil
}

// packageUses refines covering uses to generated package directories. Retain
// the original service output for every schema dependency without a package
// in the closure. An opaque data read can select individual files.
// An unmodelled code dependency needs its whole service and dependencies.
func (c *schemaDepsCache) packageUses(
	file *tasks.File, use tasks.Use, matches map[string]packageMatch, covering []tasks.Use,
	members map[string]memberMeta, unitByPlat map[string]map[string]string,
) ([]tasks.Use, error) {
	info := c.unitInfo[use.Family]
	root := info[members[covering[0].Task].Unit].rootDir
	g, err := c.loadPackages(root)
	if err != nil {
		return nil, err
	}
	// Group the direct manifest paths before following package dependencies.
	// Many different files can live within one package.
	type group struct{ platform, language string }
	roots := map[group]*packageRoots{}
	direct := map[string]bool{}
	bundles := map[string]bool{}
	literals := map[string][]string{}
	var groups []group
	for _, generated := range slices.Sorted(maps.Keys(matches)) {
		match := matches[generated]
		member := members[match.producer]
		dir, pkg, found := g.containing(generated)
		if !found && match.access == registry.TaskLiteralFile {
			if tasks.CheckPath(generated) != nil || tasks.HasWildcard(generated) || strings.ContainsAny(generated, "\x00\r\n") {
				return nil, fmt.Errorf("invalid literal file %q from %s", generated, match.producer)
			}
			literals[match.producer] = append(literals[match.producer], generated)
			continue
		}
		direct[match.producer] = true
		if !found {
			bundles[match.producer] = true
			continue
		}
		if pkg.Service != info[member.Unit].service {
			return nil, fmt.Errorf("package %s belongs to %s but %s covers %s", pkg.Key(), pkg.Service, match.producer, generated)
		}
		k := group{member.Platform, pkg.Language}
		if roots[k] == nil {
			roots[k] = &packageRoots{}
			groups = append(groups, k)
		}
		roots[k].all = append(roots[k].all, pkg.ID)
		if match.access != registry.TaskCargoManifest || pkg.Language != "rust" || generated != dir {
			roots[k].full = append(roots[k].full, pkg.ID)
		}
	}

	// Keep the schema closure of unmapped code whole. A literal file
	// must never replace a service required independently by another input.
	indirect := map[string]bool{}
	if len(bundles) > 0 || len(literals) > 0 {
		for _, producer := range slices.Sorted(maps.Keys(direct)) {
			member := members[producer]
			deps, err := c.reachedServices(root, info[member.Unit].service)
			if err != nil {
				return nil, err
			}
			for _, svc := range deps {
				unit := c.serviceToUnit[use.Family][svc]
				target := unitByPlat[unit][member.Platform]
				if target != "" && target != producer {
					indirect[target] = true
					if bundles[producer] {
						bundles[target] = true
					}
				}
			}
		}
	}

	selected := map[string]bool{}
	var out []tasks.Use
	for _, k := range groups {
		closure, manifests, err := roots[k].closure(&g.graph, k.language)
		if err != nil {
			return nil, err
		}
		byID := g.graph.ByLanguage(k.language)
		for _, id := range closure {
			pkg := byID[id]
			if pkg.Kind == schemadeps.ProviderKind {
				continue
			}
			unit := c.serviceToUnit[use.Family][pkg.Service]
			member := unitByPlat[unit][k.platform]
			dir := path.Join(root, "dist", pkg.Path)
			if err := c.checkPackageOwner(file, use, pkg, dir, member, k.platform, unitByPlat); err != nil {
				return nil, err
			}
			if bundles[member] {
				continue
			}
			name, paths := packagePaths(use.Output, pkg, dir, manifests[id])
			edge, err := c.addPackageOutput(file, member, use.Output, name, paths)
			if err != nil {
				return nil, err
			}
			selected[edge.Task] = true
			out = append(out, edge)
		}
	}
	// Opaque file reads have no import graph. Store the sorted set as
	// one output per producer so identical readers reuse a single archive.
	for _, member := range slices.Sorted(maps.Keys(literals)) {
		if bundles[member] || indirect[member] && !selected[member] {
			continue
		}
		paths := literals[member]
		name := "files-" + tasks.DigestValue(use.Output+"\x00"+strings.Join(paths, "\x00"))
		edge, err := c.addPackageOutput(file, member, use.Output, name, paths)
		if err != nil {
			return nil, err
		}
		selected[member] = true
		out = append(out, edge)
	}
	for _, edge := range covering {
		if !selected[edge.Task] {
			out = append(out, edge)
		}
	}
	return out, nil
}

type packageOutput struct {
	bundle string
	paths  []string
}

// Cargo must find a target when it loads each sibling's manifest.
func cargoManifestPaths(dir string) []string {
	return []string{path.Join(dir, "Cargo.toml"), path.Join(dir, "src/lib.rs")}
}

func packagePaths(bundle string, pkg schemadeps.Package, dir string, manifestOnly bool) (string, []string) {
	name := bundle + "-" + normalizeUnitName(pkg.Key())
	identity := bundle + "\x00" + pkg.Key()
	paths := []string{dir}
	// Only built-in Rust libraries have a known target layout. Extension
	// packages can have binaries, build scripts or custom library paths.
	if manifestOnly && pkg.Language == "rust" && (pkg.Kind == "types" || pkg.Kind == "sdk" || pkg.Kind == "api") {
		name += "-manifest"
		identity += "\x00manifest"
		paths = cargoManifestPaths(dir)
	}
	if len(name) > 200 || !unitNamePattern.MatchString(name) {
		name = "package-" + tasks.DigestValue(identity)
	}
	return name, paths
}

// A concrete task uniquely identifies its family, unit and platform.
type packageOwner struct{ member, output, dir string }

// The covering pass verified direct paths. Apply the same ownership
// rule to transitive directories discovered only through the graph.
func (c *schemaDepsCache) checkPackageOwner(file *tasks.File, use tasks.Use, pkg schemadeps.Package, dir, member, platform string,
	unitByPlat map[string]map[string]string) error {
	key := packageOwner{member, use.Output, dir}
	if c.checked[key] {
		return nil
	}
	if member == "" || !taskOutputCovers(file.Tasks[member], use.Output, dir) {
		return fmt.Errorf("package %s needs %s from %s but family %s output %s does not cover it", pkg.Key(), dir, pkg.Service, use.Family, use.Output)
	}
	for _, byPlatform := range unitByPlat {
		if other := byPlatform[platform]; other != member && taskOutputCovers(file.Tasks[other], use.Output, dir) {
			return fmt.Errorf("package %s: multiple members of family %s cover %s", pkg.Key(), use.Family, dir)
		}
	}
	c.checked[key] = true
	return nil
}

func (c *schemaDepsCache) addPackageOutput(file *tasks.File, member, bundle, name string, paths []string) (tasks.Use, error) {
	edge := tasks.Use{Task: member, Output: name}
	if prev, exists := c.packageOutputs[member][name]; exists {
		if prev.bundle != bundle || !slices.Equal(prev.paths, paths) {
			return tasks.Use{}, fmt.Errorf("task %s: conflicting package output %q for %v and %v", member, name, prev.paths, paths)
		}
		return edge, nil
	}
	if _, exists := findTaskOutput(file.Tasks[member], name); exists {
		return tasks.Use{}, fmt.Errorf("task %s: conflicting output %q for %v", member, name, paths)
	}
	if c.packageOutputs[member] == nil {
		c.packageOutputs[member] = map[string]packageOutput{}
	}
	c.packageOutputs[member][name] = packageOutput{bundle: bundle, paths: paths}
	return edge, nil
}

// Only materialize packages used by the plan. Keep declared outputs intact
// for consumers that still read a whole service. Do this once after expansion
// so the order of consumers cannot affect a producer's work hash.
func (c *schemaDepsCache) addPackageOutputs(file *tasks.File) map[tasks.Use]tasks.Use {
	if len(c.packageOutputs) == 0 {
		return nil
	}
	// A unit override can add the whole parent output after its family
	// selected packages. Avoid restoring the same files twice and omit
	// projections no consumer still needs.
	bundles := map[tasks.Use]tasks.Use{}
	for _, name := range file.Names() {
		consumer := file.Tasks[name]
		used := make(map[tasks.Use]bool, len(consumer.Uses))
		for _, u := range consumer.Uses {
			used[u] = true
		}
		consumer.Uses = slices.DeleteFunc(consumer.Uses, func(u tasks.Use) bool {
			pkg, ok := c.packageOutputs[u.Task][u.Output]
			if !ok {
				return false
			}
			parent := tasks.Use{Task: u.Task, Output: pkg.bundle}
			if used[parent] {
				return true
			}
			bundles[u] = parent
			return false
		})
		file.Tasks[name] = consumer
	}
	for member, dirs := range c.packageOutputs {
		producer := file.Tasks[member]
		for _, name := range slices.Sorted(maps.Keys(dirs)) {
			if _, ok := bundles[tasks.Use{Task: member, Output: name}]; !ok {
				continue
			}
			producer.Outputs = append(producer.Outputs, tasks.Output{
				Name: name, Kind: tasks.OutputPaths, KeyBy: tasks.OutputKeyByContent, Paths: dirs[name].paths,
			})
		}
		file.Tasks[member] = producer
	}
	return bundles
}
