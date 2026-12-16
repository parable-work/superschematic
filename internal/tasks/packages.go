package tasks

import (
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"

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
	entry, ok := c.tree.Entry(file)
	if !ok || entry.Mode != ModeFile && entry.Mode != ModeExecutable {
		return nil, fmt.Errorf("by \"package\": [deps] copy %q must be a tracked regular file", file)
	}
	data, err := c.tree.Read(file)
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
	c.packages[root] = g
	return g, nil
}

// packageUses refines covering uses to generated package directories. Retain
// the original service output for every schema dependency without a package
// in the closure. A path outside the graph (e.g. SQL) keeps the entire
// covering edge, since its transitive inputs are unknown.
func (c *schemaDepsCache) packageUses(
	file *tasks.File, use tasks.Use, matches map[string]string, covering []tasks.Use,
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
	roots := map[group][]string{}
	var groups []group
	for _, generated := range slices.Sorted(maps.Keys(matches)) {
		member := members[matches[generated]]
		dir := generated
		for g.byDir[dir].ID == "" && path.Dir(dir) != dir {
			dir = path.Dir(dir)
		}
		pkg, found := g.byDir[dir]
		if !found {
			return covering, nil
		}
		if pkg.Service != info[member.Unit].service {
			return nil, fmt.Errorf("package %s belongs to %s but %s covers %s", pkg.Key(), pkg.Service, matches[generated], generated)
		}
		k := group{member.Platform, pkg.Language}
		if roots[k] == nil {
			groups = append(groups, k)
		}
		roots[k] = append(roots[k], pkg.ID)
	}

	selected := map[string]bool{}
	var out []tasks.Use
	for _, k := range groups {
		closure, err := g.graph.Closure(k.language, roots[k])
		if err != nil {
			return nil, err
		}
		byID := g.graph.ByLanguage(k.language)
		for _, id := range closure {
			pkg := byID[id]
			if pkg.Kind == schemadeps.ProviderKind {
				continue
			}
			edge, err := c.packageOutput(file, use, pkg, root, k.platform, unitByPlat)
			if err != nil {
				return nil, err
			}
			selected[edge.Task] = true
			out = append(out, edge)
		}
	}
	for _, edge := range covering {
		if !selected[edge.Task] {
			out = append(out, edge)
		}
	}
	return out, nil
}

type packageOutput struct {
	dir, bundle string
}

func (c *schemaDepsCache) packageOutput(
	file *tasks.File, use tasks.Use, pkg schemadeps.Package, root, platform string,
	unitByPlat map[string]map[string]string,
) (tasks.Use, error) {
	unit := c.serviceToUnit[use.Family][pkg.Service]
	member := unitByPlat[unit][platform]
	dir := path.Join(root, "dist", pkg.Path)
	name := use.Output + "-" + normalizeUnitName(pkg.Key())
	// Keep derived names within a forge's 200-byte output field and
	// represent IDs containing characters outside the task name alphabet.
	if len(name) > 200 || !unitNamePattern.MatchString(name) {
		name = "package-" + tasks.DigestValue(use.Output+"\x00"+pkg.Key())
	}
	result := packageOutput{dir: dir, bundle: use.Output}
	edge := tasks.Use{Task: member, Output: name}
	if prev, exists := c.packageOutputs[member][name]; exists {
		if prev != result {
			return tasks.Use{}, fmt.Errorf("task %s: conflicting package output %q for %s and %s", member, name, prev.dir, dir)
		}
		return edge, nil
	}
	if member == "" || !taskOutputCovers(file.Tasks[member], use.Output, dir) {
		return tasks.Use{}, fmt.Errorf("package %s needs %s from %s but family %s output %s does not cover it", pkg.Key(), dir, pkg.Service, use.Family, use.Output)
	}
	// The covering pass verified direct paths. Apply the same ownership
	// rule to transitive directories discovered only through the graph.
	for _, byPlatform := range unitByPlat {
		if other := byPlatform[platform]; other != member && taskOutputCovers(file.Tasks[other], use.Output, dir) {
			return tasks.Use{}, fmt.Errorf("package %s: multiple members of family %s cover %s", pkg.Key(), use.Family, dir)
		}
	}
	if _, exists := findTaskOutput(file.Tasks[member], name); exists {
		return tasks.Use{}, fmt.Errorf("task %s: conflicting output %q for package %s", member, name, pkg.Key())
	}
	if c.packageOutputs[member] == nil {
		c.packageOutputs[member] = map[string]packageOutput{}
	}
	c.packageOutputs[member][name] = result
	return edge, nil
}

// Only materialize packages used by the plan. Keep declared outputs intact
// for consumers that still read a whole service. Do this once after expansion
// so the order of consumers cannot affect a producer's work hash.
func (c *schemaDepsCache) addPackageOutputs(file *tasks.File) map[tasks.Use]tasks.Use {
	bundles := map[tasks.Use]tasks.Use{}
	for member, dirs := range c.packageOutputs {
		producer := file.Tasks[member]
		for _, name := range slices.Sorted(maps.Keys(dirs)) {
			producer.Outputs = append(producer.Outputs, tasks.Output{
				Name: name, Kind: tasks.OutputPaths, KeyBy: tasks.OutputKeyByContent, Paths: []string{dirs[name].dir},
			})
			bundles[tasks.Use{Task: member, Output: name}] = tasks.Use{Task: member, Output: dirs[name].bundle}
		}
		file.Tasks[member] = producer
	}
	return bundles
}
