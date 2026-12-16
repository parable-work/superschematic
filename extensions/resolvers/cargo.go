package resolvers

import (
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/parable-work/superschematic/registry"
)

// resolveRustCrate is the `rust-crate` resolver. A crate resolves to:
//
//   - every tracked file under its directory, without the crates nested
//     in it, which are their own;
//   - each crate one of its dependency tables names by a path
//     (`dependencies`, `dev-dependencies`, `build-dependencies`, and the
//     same under each `target`), and each those name in turn. A
//     dependency written `workspace = true` is read from the workspace's
//     `[workspace.dependencies]`;
//   - each crate a `[patch]` or `[replace]` of it or of its workspace
//     points at by a path;
//   - schema dist files that compiled Rust sources name with literal
//     #[path], include!, include_str! or include_bytes! paths;
//   - the workspace root's Cargo.toml and Cargo.lock, plus the Cargo.toml
//     manifest (and transitive path-dependency manifests) of each sibling
//     workspace member without pulling sibling source trees, because Cargo
//     loads the entire workspace manifest graph before building any member;
//   - the `.cargo/config.toml` and `rust-toolchain.toml` of its directory
//     and of each directory above it.
//
// A directory that is itself a workspace, a root package's or a virtual
// manifest's, resolves to each of its members too.
//
// The resolver reports missing path dependencies and literal workspace
// members as generated. It marks a directory manifest-only when only the
// sibling manifest walk reaches it. Read Cargo.toml directly because
// `cargo metadata` fails before a build has written the generated crates.
func resolveRustCrate(req registry.TaskResolveRequest) (registry.TaskResolution, error) {
	return newCargoResolver()(req)
}

// Only facts from one file or from the fixed tree are shared. Workspaces,
// dependency traversal, dev edges and read strength are per input.
type cargoFiles struct {
	manifests map[string]map[string]any
	roots     []string
	includes  map[string][]rustInclude
}

func newCargoResolver() registry.TaskResolveFunc {
	files := &cargoFiles{manifests: map[string]map[string]any{}, includes: map[string][]rustInclude{}}
	return files.resolve
}

func (files *cargoFiles) resolve(req registry.TaskResolveRequest) (registry.TaskResolution, error) {
	var spec unitSpec
	if err := json.Unmarshal(req.Spec, &spec); err != nil {
		return registry.TaskResolution{}, err
	}
	dir, err := cleanDir(spec.Dir)
	if err != nil {
		return registry.TaskResolution{}, err
	}
	if !has(req.Tree, file(dir, "Cargo.toml")) {
		return registry.TaskResolution{}, fmt.Errorf("the commit holds no Rust crate at %s: no tracked %s", show(dir), file(dir, "Cargo.toml"))
	}
	c := &cargoResolution{resolution: newResolution(req.Tree), cargoFiles: files}
	if err := c.crate(dir, "", true); err != nil {
		return registry.TaskResolution{}, err
	}
	if err := c.schemaReads(); err != nil {
		return registry.TaskResolution{}, err
	}
	return c.result(), nil
}

// unitsRustCrate discovers the Rust crates under an optional directory (`.` by
// default). When dir holds a workspace manifest (`[workspace]`), it enumerates
// the workspace's tracked members (less `exclude`) plus dir itself if it also
// declares `[package]`. Otherwise it scans under dir for every tracked
// `Cargo.toml` that declares a `[package]` table.
func unitsRustCrate(req registry.TaskUnitsRequest) ([]registry.TaskUnit, error) {
	dir, err := parseOptDir(req.Spec)
	if err != nil {
		return nil, err
	}
	c := &cargoResolution{resolution: newResolution(req.Tree), cargoFiles: &cargoFiles{manifests: map[string]map[string]any{}}}

	var crateDirs []string
	isWorkspace := false
	if has(req.Tree, file(dir, "Cargo.toml")) {
		m, err := c.manifest(dir)
		if err != nil {
			return nil, err
		}
		if ws := table(m, "workspace"); ws != nil {
			isWorkspace = true
			included, _, err := cargoWorkspaceMembers(req.Tree, dir, ws)
			if err != nil {
				return nil, err
			}
			if table(m, "package") != nil {
				crateDirs = append(crateDirs, dir)
			}
			crateDirs = append(crateDirs, included...)
		}
	}
	if !isWorkspace {
		for _, entry := range registry.TaskEntriesUnder(req.Tree.Entries(), dir) {
			if path.Base(entry.Path) != "Cargo.toml" || hasSegment(entry.Path, "node_modules", ".git") {
				continue
			}
			crateDirs = append(crateDirs, parentOf(entry.Path))
		}
	}

	var units []registry.TaskUnit
	for _, crateDir := range crateDirs {
		if hasSegment(crateDir, "node_modules", ".git") {
			continue
		}
		m, err := c.manifest(crateDir)
		if err != nil {
			return nil, err
		}
		pkg := table(m, "package")
		if pkg == nil {
			continue
		}
		name, _ := pkg["name"].(string)
		spec, err := encodeSpec(unitSpec{Dir: show(crateDir)})
		if err != nil {
			return nil, err
		}
		units = append(units, registry.TaskUnit{
			Name:   name,
			Dir:    crateDir,
			File:   file(crateDir, "Cargo.toml"),
			Root:   dir,
			Nested: nested(req.Tree, crateDir, "Cargo.toml"),
			Spec:   spec,
		})
	}
	sort.Slice(units, func(i, j int) bool { return units[i].Dir < units[j].Dir })
	return units, nil
}

type cargoResolution struct {
	*resolution
	*cargoFiles
}

// manifest reads the Cargo.toml of dir.
func (c *cargoResolution) manifest(dir string) (map[string]any, error) {
	name := file(dir, "Cargo.toml")
	if m, ok := c.manifests[name]; ok {
		return m, nil
	}
	data, err := c.tree.Read(name)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := toml.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	c.manifests[name] = m
	return m, nil
}

// table reads a table of a manifest by its keys, nil when it has none.
func table(m map[string]any, keys ...string) map[string]any {
	for _, key := range keys {
		next, ok := m[key].(map[string]any)
		if !ok {
			return nil
		}
		m = next
	}
	return m
}

// crate takes the crate at dir, which the manifest named from points at.
// includeDev controls whether `[dev-dependencies]` are walked: true for the
// resolved target crate and direct members of a resolved workspace root, and
// false for transitive path dependencies (whose dev-dependencies Cargo never
// compiles when building a consumer).
func (c *cargoResolution) crate(dir, from string, includeDev bool) error {
	name := file(dir, "Cargo.toml")
	if !has(c.tree, name) {
		c.generate(show(dir), from)
		return nil
	}
	firstVisit := c.visit(name)
	walkDev := includeDev && c.visit("dev:"+name)
	if !firstVisit && !walkDev {
		return nil
	}
	m, err := c.manifest(dir)
	if err != nil {
		return err
	}
	// The workspace the crate belongs to: its own, or the nearest above
	// it, or the one `package.workspace` names.
	wsDir, ws, err := c.workspaceOf(dir, m, "")
	if err != nil {
		return err
	}
	if firstVisit {
		c.addUnder(dir, nested(c.tree, dir, "Cargo.toml"))
		for _, above := range ancestors(dir) {
			for _, config := range []string{".cargo/config.toml", ".cargo/config", "rust-toolchain.toml", "rust-toolchain"} {
				c.add(file(above, config))
			}
		}
		if ws != nil {
			// Only the target crate's own workspace loads its Cargo.lock,
			// workspace-level [patch]/[replace] tables, and sibling member
			// manifests. A path dependency reached from another crate (for
			// example from a standalone [workspace] crate) only reads its
			// enclosing workspace's Cargo.toml when it actually inherits
			// `workspace = true` metadata or dependencies; Cargo never loads
			// unrelated sibling members of an external workspace.
			if from == "" {
				c.add(file(wsDir, "Cargo.toml"))
				c.add(file(wsDir, "Cargo.lock"))
				if err := c.patches(wsDir, ws); err != nil {
					return err
				}
				if dir != wsDir {
					if err := c.workspaceManifests(wsDir, ws); err != nil {
						return err
					}
				}
			} else if manifestInheritsWorkspace(m, walkDev) {
				c.add(file(wsDir, "Cargo.toml"))
			}
		}
		if from == "" {
			if err := c.patches(dir, m); err != nil {
				return err
			}
		}
	} else if ws != nil && from != "" && manifestInheritsWorkspace(m, walkDev) {
		c.add(file(wsDir, "Cargo.toml"))
	}

	// The dependency tables, the crate's and each target's.
	var kinds []string
	if firstVisit {
		kinds = append(kinds, "dependencies", "build-dependencies")
	}
	if walkDev {
		kinds = append(kinds, "dev-dependencies")
	}
	for _, t := range cargoDepTables(m) {
		for _, kind := range kinds {
			deps := table(t, kind)
			for _, dep := range slices.Sorted(maps.Keys(deps)) {
				spec, ok := deps[dep].(map[string]any)
				if !ok {
					continue
				}
				if rel, ok := spec["path"].(string); ok {
					if err := c.dependency(dir, rel, name); err != nil {
						return err
					}
					continue
				}
				if inherited, _ := spec["workspace"].(bool); inherited && ws != nil {
					shared, _ := table(ws, "workspace", "dependencies")[dep].(map[string]any)
					if rel, ok := shared["path"].(string); ok {
						if err := c.dependency(wsDir, rel, file(wsDir, "Cargo.toml")); err != nil {
							return err
						}
					}
				}
			}
		}
	}

	// A workspace's members, when dir is the target workspace itself.
	if firstVisit && from == "" {
		if workspace := table(m, "workspace"); workspace != nil {
			return c.members(dir, workspace)
		}
	}
	return nil
}

// cargoDepTables returns the manifest itself followed by each `[target.*]` table
// in deterministic key order.
func cargoDepTables(m map[string]any) []map[string]any {
	tables := []map[string]any{m}
	targets := table(m, "target")
	for _, key := range slices.Sorted(maps.Keys(targets)) {
		if t, ok := targets[key].(map[string]any); ok {
			tables = append(tables, t)
		}
	}
	return tables
}

// manifestInheritsWorkspace reports whether m contains any `workspace = true`
// inheritance in `[package]`, `[lints]`, or the active dependency tables.
func manifestInheritsWorkspace(m map[string]any, includeDev bool) bool {
	if pkg := table(m, "package"); pkg != nil {
		for _, v := range pkg {
			if sub, ok := v.(map[string]any); ok {
				if inherited, _ := sub["workspace"].(bool); inherited {
					return true
				}
			}
		}
	}
	if lints := table(m, "lints"); lints != nil {
		if inherited, _ := lints["workspace"].(bool); inherited {
			return true
		}
	}
	kinds := []string{"dependencies", "build-dependencies"}
	if includeDev {
		kinds = append(kinds, "dev-dependencies")
	}
	for _, t := range cargoDepTables(m) {
		for _, kind := range kinds {
			for _, v := range table(t, kind) {
				if spec, ok := v.(map[string]any); ok {
					if inherited, _ := spec["workspace"].(bool); inherited {
						return true
					}
				}
			}
		}
	}
	return false
}

// dependency takes the crate a manifest in dir names by the path rel.
func (c *cargoResolution) dependency(dir, rel, from string) error {
	target, err := joinDir(dir, rel, from)
	if err != nil {
		return err
	}
	return c.crate(target, from, false)
}

// patches takes each crate a `[patch]` or `[replace]` of the manifest in
// dir points at by a path: it stands in for a dependency of the crates
// that build with the manifest.
func (c *cargoResolution) patches(dir string, m map[string]any) error {
	from := file(dir, "Cargo.toml")
	sources := []map[string]any{table(m, "replace")}
	patch := table(m, "patch")
	for _, registryName := range slices.Sorted(maps.Keys(patch)) {
		if t, ok := patch[registryName].(map[string]any); ok {
			sources = append(sources, t)
		}
	}
	for _, source := range sources {
		for _, dep := range slices.Sorted(maps.Keys(source)) {
			spec, ok := source[dep].(map[string]any)
			if !ok {
				continue
			}
			if rel, ok := spec["path"].(string); ok {
				if err := c.dependency(dir, rel, from); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// workspaceOf finds the workspace a crate builds in: its own manifest
// when it has `[workspace]`, the manifest `package.workspace` names, or
// the nearest manifest above it that has `[workspace]`. It returns nil
// for a crate that is its own.
func (c *cargoResolution) workspaceOf(dir string, m map[string]any, access registry.TaskGeneratedAccess) (string, map[string]any, error) {
	if table(m, "workspace") != nil {
		return dir, m, nil
	}
	if rel, ok := table(m, "package")["workspace"].(string); ok {
		wsDir, err := joinDir(dir, rel, file(dir, "Cargo.toml"))
		if err != nil {
			return "", nil, err
		}
		if !has(c.tree, file(wsDir, "Cargo.toml")) {
			c.recordGenerated(registry.TaskGeneratedPath{Path: show(wsDir), From: file(dir, "Cargo.toml"), Access: access})
			return "", nil, nil
		}
		ws, err := c.manifest(wsDir)
		return wsDir, ws, err
	}
	for _, above := range ancestors(dir)[1:] {
		if !has(c.tree, file(above, "Cargo.toml")) {
			continue
		}
		ws, err := c.manifest(above)
		if err != nil {
			return "", nil, err
		}
		if table(ws, "workspace") != nil {
			return above, ws, nil
		}
	}
	return "", nil, nil
}

// cargoWorkspaceMembers returns the tracked member directories of the Cargo
// workspace at dir (less excluded directories), along with the member patterns
// that matched no tracked crate.
func cargoWorkspaceMembers(tree registry.TaskTree, dir string, workspace map[string]any) (included []string, unmatched []string, err error) {
	from := file(dir, "Cargo.toml")
	patterns := stringList(workspace["members"])
	found, unmatched, err := members(tree, dir, patterns, "Cargo.toml")
	if err != nil {
		return nil, nil, err
	}
	var excluded []string
	for _, rel := range stringList(workspace["exclude"]) {
		target, err := joinDir(dir, rel, from)
		if err != nil {
			return nil, nil, err
		}
		excluded = append(excluded, target)
	}
	for _, member := range found {
		skip := false
		for _, ex := range excluded {
			skip = skip || member == ex || within(member, []string{ex})
		}
		if skip {
			continue
		}
		included = append(included, member)
	}
	return included, unmatched, nil
}

// members takes each member of the workspace at dir: a crate a member
// pattern names and no `exclude` path holds. A member with no wildcard
// that the commit does not hold is generated, and so is the directory a
// pattern that names no crate starts at.
func (c *cargoResolution) members(dir string, workspace map[string]any) error {
	from := file(dir, "Cargo.toml")
	included, unmatched, err := cargoWorkspaceMembers(c.tree, dir, workspace)
	if err != nil {
		return err
	}
	for _, member := range included {
		if err := c.crate(member, from, true); err != nil {
			return err
		}
	}
	for _, pattern := range unmatched {
		if prefix := literalPrefix(pattern); prefix != "" && prefix != dir {
			c.generate(prefix, from)
		}
	}
	return nil
}

// workspaceManifests walks the workspace's member manifests and their
// transitive path-dependency manifests without pulling sibling source trees.
// Cargo parses every member's Cargo.toml and requires every literal member
// and every member's path dependencies to exist before building any single
// crate in the workspace.
func (c *cargoResolution) workspaceManifests(wsDir string, ws map[string]any) error {
	if !c.visit("ws-manifests:" + wsDir) {
		return nil
	}
	workspace := table(ws, "workspace")
	if workspace == nil {
		return nil
	}
	wsFrom := file(wsDir, "Cargo.toml")
	included, unmatched, err := cargoWorkspaceMembers(c.tree, wsDir, workspace)
	if err != nil {
		return err
	}
	for _, member := range included {
		if err := c.manifestOnly(member, wsFrom); err != nil {
			return err
		}
	}
	for _, pattern := range unmatched {
		if !strings.ContainsAny(pattern, "*?[") && pattern != wsDir {
			c.recordGenerated(registry.TaskGeneratedPath{Path: show(pattern), From: wsFrom, Access: registry.TaskCargoManifest})
		}
	}
	return nil
}

// manifestOnly adds dir's Cargo.toml (without its source files) and follows
// its path dependencies and patches at the manifest level, reporting any
// untracked path dependency as generated.
func (c *cargoResolution) manifestOnly(dir, from string) error {
	name := file(dir, "Cargo.toml")
	if !has(c.tree, name) {
		c.recordGenerated(registry.TaskGeneratedPath{Path: show(dir), From: from, Access: registry.TaskCargoManifest})
		return nil
	}
	if !c.visit("manifest:" + name) {
		return nil
	}
	c.add(name)
	m, err := c.manifest(dir)
	if err != nil {
		return err
	}
	wsDir, ws, err := c.workspaceOf(dir, m, registry.TaskCargoManifest)
	if err != nil {
		return err
	}
	// Follow [patch] and [replace] path entries at the manifest level.
	patchSources := []map[string]any{table(m, "replace")}
	patch := table(m, "patch")
	for _, registryName := range slices.Sorted(maps.Keys(patch)) {
		if t, ok := patch[registryName].(map[string]any); ok {
			patchSources = append(patchSources, t)
		}
	}
	for _, source := range patchSources {
		for _, dep := range slices.Sorted(maps.Keys(source)) {
			spec, ok := source[dep].(map[string]any)
			if !ok {
				continue
			}
			if rel, ok := spec["path"].(string); ok {
				target, err := joinDir(dir, rel, name)
				if err != nil {
					return err
				}
				if err := c.manifestOnly(target, name); err != nil {
					return err
				}
			}
		}
	}
	// Follow dependency tables at the manifest level.
	tables := []map[string]any{m}
	targets := table(m, "target")
	for _, key := range slices.Sorted(maps.Keys(targets)) {
		if t, ok := targets[key].(map[string]any); ok {
			tables = append(tables, t)
		}
	}
	for _, t := range tables {
		for _, kind := range []string{"dependencies", "dev-dependencies", "build-dependencies"} {
			deps := table(t, kind)
			for _, dep := range slices.Sorted(maps.Keys(deps)) {
				spec, ok := deps[dep].(map[string]any)
				if !ok {
					continue
				}
				if rel, ok := spec["path"].(string); ok {
					target, err := joinDir(dir, rel, name)
					if err != nil {
						return err
					}
					if err := c.manifestOnly(target, name); err != nil {
						return err
					}
					continue
				}
				if inherited, _ := spec["workspace"].(bool); inherited && ws != nil {
					shared, _ := table(ws, "workspace", "dependencies")[dep].(map[string]any)
					if rel, ok := shared["path"].(string); ok {
						wsFrom := file(wsDir, "Cargo.toml")
						target, err := joinDir(wsDir, rel, wsFrom)
						if err != nil {
							return err
						}
						if err := c.manifestOnly(target, wsFrom); err != nil {
							return err
						}
					}
				}
			}
		}
	}
	return nil
}

// stringList reads a manifest's list of strings.
func stringList(value any) []string {
	list, _ := value.([]any)
	out := make([]string, 0, len(list))
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
