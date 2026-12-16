package tasks

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/tasks"
)

// Register adds the core's two input resolvers to reg: `path`, tracked
// files by path or glob, and `schema`, a schema service's sources with all
// it reaches. Both also discover task family units. The resolvers of a Rust
// crate, a Go module, a JS package and an image are an extension's (D203).
// The `schema` resolver asks reg, once it is assembled, which keys of the
// naming file a build of a service reads (registry.Registry's NamingKeys).
func Register(reg *registry.Registry) error {
	if err := reg.RegisterTaskResolver(registry.TaskResolverSpec{
		Kind:      ir.TaskPathInput,
		Spec:      registry.PathInputSpec(),
		Resolve:   resolvePath,
		UnitsSpec: pathUnitsSpec,
		Units:     unitsPath,
	}); err != nil {
		return err
	}
	return reg.RegisterTaskResolver(registry.TaskResolverSpec{
		Kind: ir.TaskSchemaInput,
		Spec: schemaInputSpec,
		Resolve: func(req registry.TaskResolveRequest) (registry.TaskResolution, error) {
			return resolveSchema(req, reg.NamingKeys)
		},
		UnitsSpec: schemaUnitsSpec,
		Units:     unitsSchema,
	})
}

// resolvePath is the `path` resolver: every tracked file a path or a glob
// of the spec covers and no pattern of `exclude` does. A path with no
// wildcard that covers no tracked file is refused: it is a slip of the
// pen, or a file a task writes, which a task reads through `uses`.
func resolvePath(req registry.TaskResolveRequest) (registry.TaskResolution, error) {
	var spec registry.TaskPathSpec
	if err := json.Unmarshal(req.Spec, &spec); err != nil {
		return registry.TaskResolution{}, err
	}
	for _, pattern := range append(append([]string{}, spec.Paths...), spec.Exclude...) {
		if err := CheckPattern(pattern); err != nil {
			return registry.TaskResolution{}, fmt.Errorf("path %v", err)
		}
	}
	var out registry.TaskResolution
	for _, pattern := range spec.Paths {
		matched := match(req.Tree, pattern)
		if len(matched) == 0 && !hasMagic(pattern) {
			return registry.TaskResolution{}, fmt.Errorf("path %q covers no tracked file of the commit; a file a task writes is read through uses, not as an input", pattern)
		}
		for _, name := range matched {
			if !excluded(spec.Exclude, name) {
				out.Paths = append(out.Paths, name)
			}
		}
	}
	return out, nil
}

func excluded(patterns []string, name string) bool {
	for _, pattern := range patterns {
		if Covers(pattern, name) {
			return true
		}
	}
	return false
}

// pathUnitsSpec is the JSON Schema of a path family's over.spec: the paths
// or globs to scan, the marker filename identifying each unit directory,
// and optional exclusions.
var pathUnitsSpec = json.RawMessage(`{
	"type": "object",
	"required": ["paths", "marker"],
	"additionalProperties": false,
	"properties": {
		"paths": {"type": "array", "minItems": 1, "items": {"type": "string", "minLength": 1}},
		"marker": {"type": "string", "minLength": 1},
		"exclude": {"type": "array", "items": {"type": "string", "minLength": 1}}
	}
}`)

type pathUnitsRequestSpec struct {
	Paths   []string `json:"paths"`
	Marker  string   `json:"marker"`
	Exclude []string `json:"exclude,omitempty"`
}

// unitsPath discovers task family units for the `path` resolver: every
// directory covered by spec.Paths (and not spec.Exclude) holding a tracked
// file named spec.Marker.
func unitsPath(req registry.TaskUnitsRequest) ([]registry.TaskUnit, error) {
	var spec pathUnitsRequestSpec
	if err := json.Unmarshal(req.Spec, &spec); err != nil {
		return nil, err
	}
	for _, pattern := range append(append([]string{}, spec.Paths...), spec.Exclude...) {
		if err := CheckPattern(pattern); err != nil {
			return nil, fmt.Errorf("path %v", err)
		}
	}
	if spec.Marker == "" || spec.Marker == "." || spec.Marker == ".." || strings.ContainsAny(spec.Marker, `/\`) || hasMagic(spec.Marker) {
		return nil, fmt.Errorf("path marker %q must be a single file name with no slash or wildcard", spec.Marker)
	}
	type foundUnit struct {
		dir  string
		file string
	}
	var found []foundUnit
	for _, entry := range req.Tree.Entries() {
		if entry.Mode == ModeSubmodule {
			continue
		}
		if path.Base(entry.Path) != spec.Marker {
			continue
		}
		unitDir := path.Dir(entry.Path)
		if unitDir == "." {
			unitDir = ""
		}
		if !coveredByAny(spec.Paths, entry.Path) || excluded(spec.Exclude, entry.Path) {
			continue
		}
		found = append(found, foundUnit{dir: unitDir, file: entry.Path})
	}
	sort.Slice(found, func(i, j int) bool { return found[i].dir < found[j].dir })

	root := ""
	if len(spec.Paths) == 1 {
		root = tasks.LiteralPrefix(spec.Paths[0])
	}
	units := make([]registry.TaskUnit, 0, len(found))
	for _, item := range found {
		var nested []string
		for _, other := range found {
			if other.dir == item.dir {
				continue
			}
			if item.dir == "" || strings.HasPrefix(other.dir, item.dir+"/") {
				nested = append(nested, other.dir)
			}
		}
		var pathSpec registry.TaskPathSpec
		if item.dir == "" {
			pathSpec.Paths = []string{"**"}
		} else {
			pathSpec.Paths = []string{item.dir}
		}
		if len(nested) > 0 {
			pathSpec.Exclude = nested
		}
		rawSpec, err := tasks.Canonical(pathSpec)
		if err != nil {
			return nil, err
		}
		units = append(units, registry.TaskUnit{
			Dir:    item.dir,
			File:   item.file,
			Root:   root,
			Nested: nested,
			Spec:   rawSpec,
		})
	}
	return units, nil
}

func coveredByAny(patterns []string, name string) bool {
	for _, pattern := range patterns {
		if Covers(pattern, name) {
			return true
		}
	}
	return false
}

// schemaUnitsSpec is the JSON Schema of a schema family's over.spec.
var schemaUnitsSpec = json.RawMessage(`{
	"type": "object",
	"additionalProperties": false,
	"properties": {
		"root": {"type": "string", "minLength": 1},
		"exclude": {"type": "array", "items": {"type": "string", "minLength": 1}}
	}
}`)

type schemaUnitsRequestSpec struct {
	Root    string   `json:"root,omitempty"`
	Exclude []string `json:"exclude,omitempty"`
}

// unitsSchema discovers task family units for the `schema` resolver: every
// schema service of the selected schemas root.
func unitsSchema(req registry.TaskUnitsRequest) ([]registry.TaskUnit, error) {
	var spec schemaUnitsRequestSpec
	if trimmed := bytes.TrimSpace(req.Spec); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if err := json.Unmarshal(trimmed, &spec); err != nil {
			return nil, err
		}
	}
	for _, pattern := range spec.Exclude {
		if err := CheckPattern(pattern); err != nil {
			return nil, fmt.Errorf("schema exclude %v", err)
		}
	}
	roots := SchemaRoots(req.Tree)
	var chosen SchemaRoot
	switch {
	case spec.Root != "":
		want := strings.TrimSuffix(spec.Root, "/")
		found := false
		for _, root := range roots {
			if root.Dir == want {
				chosen = root
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("the commit holds no schemas root at %s", spec.Root)
		}
	case len(roots) == 0:
		return nil, fmt.Errorf("the commit holds no schemas root: no tracked services/<name>/schema.config.{ts,json,yaml}")
	case len(roots) > 1:
		dirs := make([]string, len(roots))
		for i, root := range roots {
			dirs[i] = fmt.Sprintf("%q", root.Dir)
		}
		return nil, fmt.Errorf("the commit holds %d schemas roots (%s); name one with root", len(roots), strings.Join(dirs, ", "))
	default:
		chosen = roots[0]
	}
	units := make([]registry.TaskUnit, 0, len(chosen.Services))
	for _, svc := range chosen.Services {
		dir := chosen.ServiceDir(svc)
		configFile := ""
		for _, name := range schemaconfig.FileNames {
			candidate := path.Join(dir, name)
			if _, ok := req.Tree.Entry(candidate); ok {
				configFile = candidate
				break
			}
		}
		rawSpec, err := tasks.Canonical(SchemaSpec{Service: svc, Root: chosen.Dir, Exclude: spec.Exclude})
		if err != nil {
			return nil, err
		}
		units = append(units, registry.TaskUnit{
			Name: svc,
			Dir:  dir,
			File: configFile,
			Root: chosen.Dir,
			Spec: rawSpec,
		})
	}
	return units, nil
}

// schemaInputSpec is the JSON Schema of a schema input's spec.
var schemaInputSpec = json.RawMessage(`{
	"type": "object",
	"required": ["service"],
	"additionalProperties": false,
	"properties": {
		"service": {"type": "string", "minLength": 1},
		"root": {"type": "string", "minLength": 1},
		"exclude": {"type": "array", "items": {"type": "string", "minLength": 1}}
	}
}`)

// SchemaSpec is a schema input's spec: a schema service by its name, the
// schemas root that holds it when the repository has several with a service
// of that name, and optional path/glob patterns excluded from the resolved
// input set.
type SchemaSpec struct {
	Service string   `json:"service"`
	Root    string   `json:"root,omitempty"`
	Exclude []string `json:"exclude,omitempty"`
}

// SchemaRoot is one schemas root of a commit: the directory whose
// `services` holds a directory per service.
type SchemaRoot struct {
	// Dir is the root's path from the repository root, "" for the
	// repository root itself.
	Dir string
	// Services are the names of the root's services, sorted: each
	// directory of `services` that holds a schema config.
	Services []string
}

// ServiceDir is the directory of the root's service name.
func (r SchemaRoot) ServiceDir(name string) string {
	return path.Join(r.Dir, "services", name)
}

// SchemaRoots finds the schemas roots of a tree: every directory with a
// `services/<name>/schema.config.*` under it.
func SchemaRoots(tree registry.TaskTree) []SchemaRoot {
	services := map[string]map[string]bool{}
	for _, entry := range tree.Entries() {
		dir, file := path.Split(entry.Path)
		isConfig := false
		for _, name := range schemaconfig.FileNames {
			isConfig = isConfig || file == name
		}
		if !isConfig {
			continue
		}
		dir = strings.TrimSuffix(dir, "/")
		parent, name := path.Split(dir)
		parent = strings.TrimSuffix(parent, "/")
		if name == "" || path.Base(parent) != "services" || strings.HasPrefix(name, "_") {
			continue
		}
		root := strings.TrimSuffix(strings.TrimSuffix(parent, "services"), "/")
		if services[root] == nil {
			services[root] = map[string]bool{}
		}
		services[root][name] = true
	}
	roots := make([]SchemaRoot, 0, len(services))
	for dir, names := range services {
		root := SchemaRoot{Dir: dir}
		for name := range names {
			root.Services = append(root.Services, name)
		}
		sort.Strings(root.Services)
		roots = append(roots, root)
	}
	sort.Slice(roots, func(i, j int) bool { return roots[i].Dir < roots[j].Dir })
	return roots
}

// rootOf picks the schemas root a spec names: the one it gives, or the
// one root that holds its service.
func rootOf(tree registry.TaskTree, spec SchemaSpec) (SchemaRoot, error) {
	var holding []SchemaRoot
	for _, root := range SchemaRoots(tree) {
		i := sort.SearchStrings(root.Services, spec.Service)
		if i == len(root.Services) || root.Services[i] != spec.Service {
			continue
		}
		if spec.Root != "" {
			if root.Dir == strings.TrimSuffix(spec.Root, "/") {
				return root, nil
			}
			continue
		}
		holding = append(holding, root)
	}
	switch {
	case spec.Root != "":
		return SchemaRoot{}, fmt.Errorf("the commit holds no schema service %s under %s/services", spec.Service, spec.Root)
	case len(holding) == 0:
		return SchemaRoot{}, fmt.Errorf("the commit holds no schema service %s: no tracked services/%s/schema.config.{ts,json,yaml}", spec.Service, spec.Service)
	case len(holding) > 1:
		dirs := make([]string, len(holding))
		for i, root := range holding {
			dirs[i] = fmt.Sprintf("%q", root.Dir)
		}
		return SchemaRoot{}, fmt.Errorf("the commit holds a schema service %s under %d schemas roots (%s); name one with root", spec.Service, len(holding), strings.Join(dirs, ", "))
	}
	return holding[0], nil
}

// resolveSchema is the `schema` resolver. A schema service resolves to a
// static set that holds everything its build may read of the commit:
//
//   - its own directory;
//   - the directory of every service of its schemas root that its schema
//     definition files (schema.config.*, package.json, tsconfig*.json, src/**,
//     root *.schema.*/*.behavior.*, and any local helpers they import) name,
//     and of every service those name in turn. A service names another by the
//     other's directory name or package name, in its config or schema files:
//     that is how a config lists a dependency and how a schema references a
//     service. Comments in TypeScript, JavaScript, JSONC (including
//     tsconfig*.json), YAML, and TOML files are stripped before matching
//     (preserving strings, template literals, YAML block scalars, and
//     TypeScript triple-slash directives), and Markdown files (.md, .mdx) name
//     no service while remaining in their own service's set;
//   - the exact files transitively imported by executable sidecar documents
//     outside src/ (such as deploy.values.ts and deploy-carrier helper
//     modules), crawled at module-file granularity so authoring imports stay
//     tracked in the build input set without turning a file import (for
//     example importing another service's schema.config) into a whole-service
//     schema dependency;
//   - root-level workspace configuration files of the schemas root
//     (package.json, lockfiles, tsconfig*.json, and any file they extend),
//     plus any non-service file under the schemas root that a reached
//     service (or a referenced shared file) imports by relative path,
//     tsconfig path alias, or package name;
//   - what the naming file says, and not its bytes: its tables and keys
//     as a value (readNaming). A comment, the layout and the order of
//     its keys are no part of it, and neither is [deps], which says where
//     build-all copies the dependency graph and nothing of what a service
//     generates. A root with no naming file says what an empty one does.
//     When the registry bounds what a build of a service of the kind its
//     config names reads of the file, the value holds those keys alone
//     (namingKeysOf), so an edit to another key moves no key of a task
//     that builds it;
//   - but no file in a directory a build writes, by the names the build
//     cache leaves out (SkippedDirs), not the copy of the dependency
//     graph the naming file's [deps] copy names, which a build writes,
//     and no path matching spec.Exclude;
//   - each file the naming file's [cache] inputs lists.
//
// The set is found from tracked text alone, with no schema loaded and
// nothing run, so it is wider than what one build reads and never
// narrower by design. `tasks inputs` checks it after a build against what
// the build read, and names a file the set lacks.
func resolveSchema(req registry.TaskResolveRequest, keysOf NamingKeysFunc) (registry.TaskResolution, error) {
	var spec SchemaSpec
	if err := json.Unmarshal(req.Spec, &spec); err != nil {
		return registry.TaskResolution{}, err
	}
	root, err := rootOf(req.Tree, spec)
	if err != nil {
		return registry.TaskResolution{}, err
	}
	set, err := SchemaInputSet(req.Tree, root, spec.Service, keysOf)
	if err != nil {
		return registry.TaskResolution{}, err
	}
	set, err = FilterSchemaSet(set, spec.Exclude)
	if err != nil {
		return registry.TaskResolution{}, err
	}
	return registry.TaskResolution{Paths: set.Paths, Generated: set.Generated, Values: set.Values}, nil
}

// FilterSchemaSet validates exclude patterns and removes any path they cover
// from set.Paths and set.Shared.
func FilterSchemaSet(set SchemaSet, exclude []string) (SchemaSet, error) {
	if len(exclude) == 0 {
		return set, nil
	}
	for _, pattern := range exclude {
		if err := CheckPattern(pattern); err != nil {
			return SchemaSet{}, fmt.Errorf("schema exclude %v", err)
		}
	}
	filter := func(in []string) []string {
		out := make([]string, 0, len(in))
		for _, p := range in {
			if !excluded(exclude, p) {
				out = append(out, p)
			}
		}
		return out
	}
	set.Paths = filter(set.Paths)
	set.Shared = filter(set.Shared)
	return set, nil
}

// SchemaSet is the static input set of a schema service.
type SchemaSet struct {
	// Services are the services the set holds, the service itself among
	// them, sorted.
	Services []string
	// Paths are the tracked files of the set.
	Paths []string
	// Shared are the files of Paths that belong to no service: the
	// schemas root's own, which are in every service's set.
	Shared []string
	// Generated are the [cache] inputs the commit does not hold.
	Generated []registry.TaskGeneratedPath
	// Values are what the set holds by value: the naming file, by what
	// it says to a build. They are in every service's set, as Shared is,
	// each service's holding the keys of the file a build of it reads.
	Values []registry.TaskValue
	// NamingKeys are the top-level keys and tables of the naming file
	// Values holds, sorted, and nil when it holds the whole file.
	NamingKeys []string
	// Kinds are the kinds the service's config names in its text
	// (ConfigKinds), nil when its text does not settle them.
	Kinds []string
}

// NamingValue names the value of a schemas root's naming file in a
// schema input.
func NamingValue(namingFile string) string { return "naming " + namingFile }

// namingRead is what the schema resolver reads of a naming file: project
// behaviors, task section schemas, where build-all copies the dependency graph,
// and the files generation reads from outside the schemas root.
type namingRead struct {
	NpmScope  string `toml:"npm_scope"`
	Behaviors string `toml:"behaviors"`
	Deps      struct {
		Copy string `toml:"copy"`
	} `toml:"deps"`
	Cache struct {
		Inputs []string `toml:"inputs"`
	} `toml:"cache"`
	Tasks struct {
		Sections map[string]struct {
			File string `toml:"file"`
			Task string `toml:"task"`
		} `toml:"sections"`
	} `toml:"tasks"`
}

// readNaming reads a naming file's bytes: the two tables the resolver
// reads, and what the file says as a value: the document as JSON, its
// keys sorted at every depth, with [deps] left out, and with the keys a
// build reads alone when keys is not nil (namingSays). The value is the
// file's own content and nothing of the binary that reads it. A default
// the file does not spell out is no part of it, since the binary is the
// image's, which is in the task's work hash; and a key this binary does
// not know is part of it and no error here, since the build that reads
// the file is what refuses it. So one binary reads the naming file of
// any commit, as a walk over a history does.
func readNaming(data []byte, name string, keys []string) (namingRead, []byte, error) {
	var read namingRead
	doc := map[string]any{}
	if err := toml.Unmarshal(data, &doc); err != nil {
		return read, nil, fmt.Errorf("naming: parse %s: %w", name, err)
	}
	if err := toml.Unmarshal(data, &read); err != nil {
		return read, nil, fmt.Errorf("naming: parse %s: %w", name, err)
	}
	delete(doc, "deps")
	said, err := json.Marshal(namingSays(doc, data, name, keys))
	if err != nil {
		return read, nil, fmt.Errorf("naming: %s holds a value that is no JSON value: %w", name, err)
	}
	return read, said, nil
}

// SkippedDirs are the directory names a schema input leaves out wherever
// they sit under its schemas root: what a build writes and a tool keeps.
// They are the names the build cache leaves out of a service's digest
// (internal/buildcache), so a file in one cannot change what a service
// generates. A lockfile committed under the output root is one: a build
// of the generated workspace reads it, and a build of the schemas does
// not.
var SkippedDirs = []string{".git", "node_modules", "dist", "bin", "target", "__pycache__", ".venv", ".pytest_cache", ".ruff_cache"}

// skipped reports whether a path of a schemas root sits in a directory a
// schema input leaves out.
func skipped(rootDir, p string) bool {
	rel := strings.TrimPrefix(strings.TrimPrefix(p, rootDir), "/")
	segments := strings.Split(rel, "/")
	for _, segment := range segments[:len(segments)-1] {
		for _, name := range SkippedDirs {
			if segment == name {
				return true
			}
		}
	}
	return false
}

// A service's schema traversal is shared by the covering graph and its
// schema input. Keep sidecar expansion out of this cached state.
type schemaTraversal struct {
	services map[string]bool
	other    map[string]registry.TaskTreeEntry
	rules    []tsconfigPathRule
	visited  map[string]bool
}

type preparedSchemaRoot struct {
	traversals      map[string]schemaTraversal
	root            SchemaRoot
	idents          map[string][]string
	pkgNames        map[string][]string
	byService       map[string][]registry.TaskTreeEntry
	rootShared      []registry.TaskTreeEntry
	rootSharedSeen  map[string]bool
	otherNonService []registry.TaskTreeEntry
	otherIdx        *nonServiceIndex
	allIdx          *nonServiceIndex
	pathRules       []tsconfigPathRule
	allOther        bool
	namingFile      string
	namingData      []byte
	names           namingRead
}

func prepareSchemaRoot(tree registry.TaskTree, root SchemaRoot) (*preparedSchemaRoot, error) {
	plan, _ := tree.(*planTree)
	if plan != nil {
		if prep := plan.schemas[root.Dir]; prep != nil && slices.Equal(prep.root.Services, root.Services) {
			return prep, nil
		}
	}
	rootFiles := under(tree.Entries(), root.Dir)
	byService := map[string][]registry.TaskTreeEntry{}
	var rootShared []registry.TaskTreeEntry
	var otherNonService []registry.TaskTreeEntry
	allRootFiles := make([]registry.TaskTreeEntry, 0, len(rootFiles))
	servicesDir := path.Join(root.Dir, "services") + "/"
	known := map[string]bool{}
	for _, service := range root.Services {
		known[service] = true
	}
	// The naming file is read by what it says. It also says what else is
	// no input: the copy of the dependency graph build-all writes ([deps]
	// copy), which a build produces and none reads. A root with no naming
	// file says what an empty one does.
	namingFile := path.Join(root.Dir, naming.FileName)
	var data []byte
	if _, ok := tree.Entry(namingFile); ok {
		var err error
		if data, err = tree.Read(namingFile); err != nil {
			return nil, err
		}
	}
	names, _, err := readNaming(data, namingFile, nil)
	if err != nil {
		return nil, err
	}
	idents, pkgNames, err := serviceIdentifiers(tree, root, names.NpmScope)
	if err != nil {
		return nil, err
	}
	depsCopy := ""
	if names.Deps.Copy != "" {
		depsCopy = path.Join(path.Dir(root.Dir), names.Deps.Copy)
	}
	for _, entry := range rootFiles {
		if skipped(root.Dir, entry.Path) || entry.Path == depsCopy || entry.Path == namingFile {
			continue
		}
		allRootFiles = append(allRootFiles, entry)
		rest, inServices := strings.CutPrefix(entry.Path, servicesDir)
		if service, _, ok := strings.Cut(rest, "/"); inServices && ok && known[service] {
			byService[service] = append(byService[service], entry)
			continue
		}
		if isRootWorkspaceConfig(root.Dir, entry.Path) {
			rootShared = append(rootShared, entry)
			continue
		}
		otherNonService = append(otherNonService, entry)
	}

	otherIdx, err := buildNonServiceIndex(tree, root.Dir, otherNonService)
	if err != nil {
		return nil, err
	}
	allIdx := buildRootFileIndex(root.Dir, path.Join(root.Dir, "services"), allRootFiles)

	// Parse root-level tsconfig*.json files for shared `extends` targets and
	// `compilerOptions.paths` rules, plus files/directories the naming file
	// registers at registry-assembly time (`behaviors`, `[tasks.sections]`).
	// Any non-service file they name enters rootShared for every service of
	// the root.
	rootSharedSeen := map[string]bool{}
	for _, entry := range rootShared {
		rootSharedSeen[entry.Path] = true
	}
	addRootShared := func(hit registry.TaskTreeEntry) {
		if !rootSharedSeen[hit.Path] {
			rootSharedSeen[hit.Path] = true
			rootShared = append(rootShared, hit)
		}
	}
	if names.Behaviors != "" {
		behDir := path.Join(root.Dir, strings.TrimSuffix(names.Behaviors, "/"))
		for _, hit := range otherIdx.byDir[behDir] {
			addRootShared(hit)
		}
	}
	if len(names.Tasks.Sections) > 0 {
		secNames := slices.Sorted(maps.Keys(names.Tasks.Sections))
		for _, secName := range secNames {
			sec := names.Tasks.Sections[secName]
			for _, rel := range []string{sec.File, sec.Task} {
				if rel == "" {
					continue
				}
				target := path.Join(root.Dir, rel)
				if hit, ok := otherIdx.byPath[target]; ok {
					addRootShared(hit)
				}
			}
		}
	}
	var pathRules []tsconfigPathRule
	allOther := false
	for i := 0; i < len(rootShared); i++ {
		entry := rootShared[i]
		if !isTSConfig(entry.Path) {
			continue
		}
		extends, rules, oversized, err := parseTSConfig(tree, entry)
		if err != nil {
			return nil, err
		}
		if oversized {
			allOther = true
		}
		pathRules = append(pathRules, rules...)
		for _, ext := range extends {
			if strings.HasPrefix(ext, "./") || strings.HasPrefix(ext, "../") {
				target := path.Join(parentDir(entry.Path), ext)
				for _, hit := range otherIdx.resolvePathTarget(target) {
					addRootShared(hit)
				}
			}
		}
	}

	prep := &preparedSchemaRoot{
		root:            root,
		idents:          idents,
		pkgNames:        pkgNames,
		byService:       byService,
		rootShared:      rootShared,
		rootSharedSeen:  rootSharedSeen,
		otherNonService: otherNonService,
		otherIdx:        otherIdx,
		allIdx:          allIdx,
		pathRules:       pathRules,
		allOther:        allOther,
		namingFile:      namingFile,
		namingData:      data,
		names:           names,
	}
	if plan != nil {
		prep.traversals = map[string]schemaTraversal{}
		plan.schemas[root.Dir] = prep
	}
	return prep, nil
}

// isSchemaDefinitionFile reports whether entryPath (under serviceDir) is one
// of a service's own schema-definition or manifest files loaded by the schema
// frontend: schema.config.{ts,json,yaml}, package.json, tsconfig*.json, files
// under src/, or root-level *.schema.{json,yaml,yml} / *.behavior.{json,yaml,yml}.
//
// Files outside this set (such as executable sidecar documents like
// deploy.values.ts or non-src authoring libraries) do not define Schema IR
// types or generated-code dependencies.
func isSchemaDefinitionFile(serviceDir, entryPath string) bool {
	rel, ok := strings.CutPrefix(entryPath, serviceDir+"/")
	if !ok || rel == "" {
		return false
	}
	if strings.HasPrefix(rel, "src/") {
		return true
	}
	if strings.Contains(rel, "/") {
		return false
	}
	for _, cfg := range schemaconfig.FileNames {
		if rel == cfg {
			return true
		}
	}
	if rel == "package.json" || isTSConfig(rel) {
		return true
	}
	lower := strings.ToLower(rel)
	for _, suffix := range []string{
		".schema.json", ".schema.yaml", ".schema.yml",
		".behavior.json", ".behavior.yaml", ".behavior.yml",
	} {
		if strings.HasSuffix(lower, suffix) {
			return true
		}
	}
	return false
}

// reachSchemaDeps returns the transitive set of schema services that name's
// schema-definition files depend on. Sidecar documents outside src/ (such as
// deploy.values.ts) and non-src authoring libraries are excluded so
// by:"covering" closure wires only generated-code schema dependencies.
func (p *preparedSchemaRoot) reachSchemaDeps(tree registry.TaskTree, name string) (map[string]bool, error) {
	reached, _, _, _, err := p.reachSchemaDepsWithState(tree, name)
	return reached, err
}

func (p *preparedSchemaRoot) reachSchemaDepsWithState(
	tree registry.TaskTree,
	name string,
) (map[string]bool, map[string]registry.TaskTreeEntry, []tsconfigPathRule, map[string]bool, error) {
	if state, ok := p.traversals[name]; ok {
		return state.services, state.other, state.rules, state.visited, nil
	}
	// Unified fixpoint over schema-definition files of reached services and
	// referenced non-service files under root.Dir. Any intra-service helper
	// outside src/ that is explicitly imported by a service's schema files is
	// followed into that service's local scan queue, while unimported sidecar
	// documents (such as deploy.values.ts) are left out of schema-dep closure.
	pathRules := append([]tsconfigPathRule(nil), p.pathRules...)
	allOther := p.allOther
	reached := map[string]bool{name: true}
	svcQueue := []string{name}
	reachedOther := map[string]registry.TaskTreeEntry{}
	schemaFilesVisited := map[string]bool{}
	var otherQueue []registry.TaskTreeEntry
	addOther := func(entry registry.TaskTreeEntry) {
		if p.rootSharedSeen[entry.Path] {
			return
		}
		if _, ok := reachedOther[entry.Path]; !ok {
			reachedOther[entry.Path] = entry
			otherQueue = append(otherQueue, entry)
		}
	}
	if allOther {
		for _, entry := range p.otherNonService {
			addOther(entry)
		}
	}

	for len(svcQueue) > 0 || len(otherQueue) > 0 {
		for len(svcQueue) > 0 {
			service := svcQueue[0]
			svcQueue = svcQueue[1:]
			svcDir := p.root.ServiceDir(service)
			svcPrefix := svcDir + "/"
			files := p.byService[service]

			var localQueue []registry.TaskTreeEntry
			localSeen := map[string]bool{}
			for _, f := range files {
				if !isSchemaDefinitionFile(svcDir, f.Path) {
					continue
				}
				localSeen[f.Path] = true
				schemaFilesVisited[f.Path] = true
				localQueue = append(localQueue, f)
				if isTSConfig(f.Path) {
					_, rules, oversized, err := parseTSConfig(tree, f)
					if err != nil {
						return nil, nil, nil, nil, err
					}
					if oversized {
						allOther = true
					}
					pathRules = append(pathRules, rules...)
				}
			}

			for len(localQueue) > 0 {
				entry := localQueue[0]
				localQueue = localQueue[1:]
				named, err := namedServices(tree, []registry.TaskTreeEntry{entry}, service, p.root.Dir, p.idents, p.pkgNames, pathRules)
				if err != nil {
					return nil, nil, nil, nil, err
				}
				for _, other := range named {
					if !reached[other] {
						reached[other] = true
						svcQueue = append(svcQueue, other)
					}
				}
				refs, oversized, err := collectNonServiceRefs(tree, []registry.TaskTreeEntry{entry}, p.otherIdx, pathRules)
				if err != nil {
					return nil, nil, nil, nil, err
				}
				if oversized {
					allOther = true
				}
				for _, hit := range refs {
					addOther(hit)
				}
				// Follow intra-service JS/TS imports into helper files outside
				// src/ so local schema helpers still contribute schema deps.
				localHits, err := collectIntraServiceJSRefs(tree, entry, svcPrefix, p.allIdx, pathRules)
				if err != nil {
					return nil, nil, nil, nil, err
				}
				for _, hit := range localHits {
					if !localSeen[hit.Path] {
						localSeen[hit.Path] = true
						schemaFilesVisited[hit.Path] = true
						localQueue = append(localQueue, hit)
					}
				}
			}
		}
		for len(otherQueue) > 0 {
			entry := otherQueue[0]
			otherQueue = otherQueue[1:]
			if isTSConfig(entry.Path) {
				_, rules, oversized, err := parseTSConfig(tree, entry)
				if err != nil {
					return nil, nil, nil, nil, err
				}
				if oversized {
					allOther = true
				}
				pathRules = append(pathRules, rules...)
			}
			named, err := namedServices(tree, []registry.TaskTreeEntry{entry}, "", p.root.Dir, p.idents, p.pkgNames, pathRules)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			for _, other := range named {
				if !reached[other] {
					reached[other] = true
					svcQueue = append(svcQueue, other)
				}
			}
			refs, oversized, err := collectNonServiceRefs(tree, []registry.TaskTreeEntry{entry}, p.otherIdx, pathRules)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			if oversized {
				allOther = true
			}
			for _, hit := range refs {
				addOther(hit)
			}
		}
		if allOther {
			for _, entry := range p.otherNonService {
				addOther(entry)
			}
		}
	}
	if p.traversals != nil {
		p.traversals[name] = schemaTraversal{reached, reachedOther, pathRules, schemaFilesVisited}
	}
	return reached, reachedOther, pathRules, schemaFilesVisited, nil
}

type jsReferences struct {
	specifiers []string
	services   []string
}

func schemaJSRefs(tree registry.TaskTree, file string, data []byte) ([]string, []string) {
	plan, _ := tree.(*planTree)
	if plan != nil {
		if refs, ok := plan.imports[file]; ok {
			return refs.specifiers, refs.services
		}
	}
	specifiers, services := extractJSRefs(stripComments(file, data))
	if plan != nil {
		plan.imports[file] = jsReferences{specifiers, services}
	}
	return specifiers, services
}

// collectIntraServiceJSRefs returns tracked files inside svcPrefix referenced
// via JS/TS module specifiers from entry. Oversized files are already handled
// fail-safe by namedServices/collectNonServiceRefs.
func collectIntraServiceJSRefs(
	tree registry.TaskTree,
	entry registry.TaskTreeEntry,
	svcPrefix string,
	allIdx *nonServiceIndex,
	pathRules []tsconfigPathRule,
) ([]registry.TaskTreeEntry, error) {
	if (entry.Mode != ModeFile && entry.Mode != ModeExecutable) || !isJSSourceFile(entry.Path) || isJSTestFile(entry.Path) {
		return nil, nil
	}
	data, err := tree.Read(entry.Path)
	var tooLarge *TooLargeError
	if errors.As(err, &tooLarge) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, nil
	}
	specifiers, _ := schemaJSRefs(tree, entry.Path, data)
	dir := parentDir(entry.Path)
	var out []registry.TaskTreeEntry
	seen := map[string]bool{}
	add := func(hit registry.TaskTreeEntry) {
		if strings.HasPrefix(hit.Path, svcPrefix) && !seen[hit.Path] {
			seen[hit.Path] = true
			out = append(out, hit)
		}
	}
	for _, spec := range specifiers {
		if strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") {
			for _, hit := range allIdx.resolvePathTarget(path.Join(dir, spec)) {
				add(hit)
			}
			continue
		}
		for _, rule := range pathRules {
			for _, target := range matchTSConfigPathRule(rule, spec) {
				for _, hit := range allIdx.resolvePathTarget(target) {
					add(hit)
				}
			}
		}
	}
	return out, nil
}

func (p *preparedSchemaRoot) reach(tree registry.TaskTree, name string) (map[string]bool, map[string]registry.TaskTreeEntry, error) {
	reached, reachedExtra, pathRules, schemaFilesVisited, err := p.reachSchemaDepsWithState(tree, name)
	if err != nil {
		return nil, nil, err
	}

	// A sidecar may widen its own input, never the service closure used
	// to derive generated package dependencies.
	if p.traversals != nil {
		reached = maps.Clone(reached)
		reachedExtra = maps.Clone(reachedExtra)
		pathRules = slices.Clip(pathRules)
	}
	// Crawl executable sidecar documents (files outside schema-definition
	// files, such as deploy.values.ts) at module-file granularity so build
	// inputs stay sound for every authoring import without dragging unrelated
	// services' full directories into reached or set.Paths.
	inReachedService := func(filePath string) bool {
		if svc := serviceFromPath(p.root.Dir, filePath, p.idents); svc != "" {
			return reached[svc]
		}
		return false
	}

	authoringSeen := map[string]bool{}
	var authoringQueue []registry.TaskTreeEntry
	parsedSvcTSConfig := map[string]bool{}
	reachedNames := slices.Sorted(maps.Keys(reached))
	for _, svc := range reachedNames {
		parsedSvcTSConfig[svc] = true
		for _, f := range p.byService[svc] {
			if schemaFilesVisited[f.Path] {
				continue
			}
			if (f.Mode != ModeFile && f.Mode != ModeExecutable) || isMarkdown(f.Path) || isJSTestFile(f.Path) {
				continue
			}
			if !authoringSeen[f.Path] {
				authoringSeen[f.Path] = true
				authoringQueue = append(authoringQueue, f)
			}
		}
	}

	addAuthoring := func(hit registry.TaskTreeEntry) error {
		if !p.rootSharedSeen[hit.Path] && !inReachedService(hit.Path) {
			reachedExtra[hit.Path] = hit
		}
		if authoringSeen[hit.Path] || schemaFilesVisited[hit.Path] {
			return nil
		}
		authoringSeen[hit.Path] = true
		authoringQueue = append(authoringQueue, hit)
		if svc := serviceFromPath(p.root.Dir, hit.Path, p.idents); svc != "" && !parsedSvcTSConfig[svc] {
			parsedSvcTSConfig[svc] = true
			for _, f := range p.byService[svc] {
				if isTSConfig(f.Path) {
					_, rules, _, err := parseTSConfig(tree, f)
					if err != nil {
						return err
					}
					pathRules = append(pathRules, rules...)
				}
			}
		}
		return nil
	}

	failSafeAll := func() {
		for _, svc := range p.root.Services {
			reached[svc] = true
		}
		for _, entry := range p.otherNonService {
			if !p.rootSharedSeen[entry.Path] {
				reachedExtra[entry.Path] = entry
			}
		}
	}

	addServiceSchemaFiles := func(svc string) error {
		if reached[svc] {
			return nil
		}
		svcDir := p.root.ServiceDir(svc)
		for _, f := range p.byService[svc] {
			if !isSchemaDefinitionFile(svcDir, f.Path) || isJSTestFile(f.Path) {
				continue
			}
			if err := addAuthoring(f); err != nil {
				return err
			}
		}
		return nil
	}

	// Walk package names in service order so the first failing service's
	// error, and the order authoring files are queued, do not depend on map
	// iteration (D94).
	pkgServices := slices.Sorted(maps.Keys(p.pkgNames))
	for len(authoringQueue) > 0 {
		entry := authoringQueue[0]
		authoringQueue = authoringQueue[1:]
		if (entry.Mode != ModeFile && entry.Mode != ModeExecutable) || isMarkdown(entry.Path) || isJSTestFile(entry.Path) {
			continue
		}
		data, err := tree.Read(entry.Path)
		var tooLarge *TooLargeError
		if errors.As(err, &tooLarge) {
			failSafeAll()
			break
		}
		if err != nil {
			return nil, nil, err
		}
		if bytes.IndexByte(data, 0) >= 0 {
			continue
		}
		dir := parentDir(entry.Path)

		if isJSSourceFile(entry.Path) {
			specifiers, _ := schemaJSRefs(tree, entry.Path, data)
			for _, spec := range specifiers {
				if strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") {
					for _, hit := range p.allIdx.resolvePathTarget(path.Join(dir, spec)) {
						if err := addAuthoring(hit); err != nil {
							return nil, nil, err
						}
					}
					continue
				}
				for _, rule := range pathRules {
					for _, target := range matchTSConfigPathRule(rule, spec) {
						for _, hit := range p.allIdx.resolvePathTarget(target) {
							if err := addAuthoring(hit); err != nil {
								return nil, nil, err
							}
						}
					}
				}
				for _, svc := range pkgServices {
					for _, pkg := range p.pkgNames[svc] {
						if spec == pkg {
							if err := addServiceSchemaFiles(svc); err != nil {
								return nil, nil, err
							}
							break
						}
						if sub, ok := strings.CutPrefix(spec, pkg+"/"); ok {
							hits := p.allIdx.resolvePathTarget(path.Join(p.root.ServiceDir(svc), sub))
							if len(hits) > 0 {
								for _, hit := range hits {
									if err := addAuthoring(hit); err != nil {
										return nil, nil, err
									}
								}
							} else if err := addServiceSchemaFiles(svc); err != nil {
								return nil, nil, err
							}
							break
						}
					}
				}
				for _, pkgDir := range p.otherIdx.pkgDirs {
					for _, pkgName := range p.otherIdx.pkgNames[pkgDir] {
						if spec == pkgName || strings.HasPrefix(spec, pkgName+"/") {
							for _, hit := range p.otherIdx.byDir[pkgDir] {
								if err := addAuthoring(hit); err != nil {
									return nil, nil, err
								}
							}
							break
						}
					}
				}
			}
			continue
		}

		cleaned := stripComments(entry.Path, data)
		for _, tok := range extractPathTokens(entry.Path, cleaned) {
			if strings.HasPrefix(tok, "./") || strings.HasPrefix(tok, "../") {
				for _, hit := range p.allIdx.resolvePathTarget(path.Join(dir, tok)) {
					if err := addAuthoring(hit); err != nil {
						return nil, nil, err
					}
				}
				continue
			}
			for _, rule := range pathRules {
				for _, target := range matchTSConfigPathRule(rule, tok) {
					for _, hit := range p.allIdx.resolvePathTarget(target) {
						if err := addAuthoring(hit); err != nil {
							return nil, nil, err
						}
					}
				}
			}
		}
		for _, pkgDir := range p.otherIdx.pkgDirs {
			for _, pkgName := range p.otherIdx.pkgNames[pkgDir] {
				if holdsName(cleaned, pkgName) {
					for _, hit := range p.otherIdx.byDir[pkgDir] {
						if err := addAuthoring(hit); err != nil {
							return nil, nil, err
						}
					}
					break
				}
			}
		}
	}

	return reached, reachedExtra, nil
}

// SchemaInputSet computes the static input set of the root's service
// name. keysOf says which keys of the naming file a build of a service
// of a kind reads; nil holds the whole file in every set.
func SchemaInputSet(tree registry.TaskTree, root SchemaRoot, name string, keysOf NamingKeysFunc) (SchemaSet, error) {
	if i := sort.SearchStrings(root.Services, name); i == len(root.Services) || root.Services[i] != name {
		return SchemaSet{}, fmt.Errorf("the commit holds no schema service %s under %s", name, path.Join(root.Dir, "services"))
	}
	prep, err := prepareSchemaRoot(tree, root)
	if err != nil {
		return SchemaSet{}, err
	}
	keys, kinds := namingKeysOf(tree, root, name, keysOf)
	_, said, err := readNaming(prep.namingData, prep.namingFile, keys)
	if err != nil {
		return SchemaSet{}, err
	}
	reached, reachedOther, err := prep.reach(tree, name)
	if err != nil {
		return SchemaSet{}, err
	}

	set := SchemaSet{NamingKeys: keys, Kinds: kinds}
	pathSeen := map[string]bool{}
	addPath := func(p string) {
		if !pathSeen[p] {
			pathSeen[p] = true
			set.Paths = append(set.Paths, p)
		}
	}
	for service := range reached {
		set.Services = append(set.Services, service)
		for _, entry := range prep.byService[service] {
			addPath(entry.Path)
		}
	}
	sort.Strings(set.Services)
	for _, entry := range prep.rootShared {
		addPath(entry.Path)
		set.Shared = append(set.Shared, entry.Path)
	}
	sort.Strings(set.Shared)
	for p := range reachedOther {
		addPath(p)
	}

	// The naming file's [cache] inputs: files generation reads from
	// outside the schemas root. One the commit does not hold is a file a
	// task writes.
	// An entry is relative to the parent of the schemas root, as the
	// build cache reads it.
	for _, rel := range prep.names.Cache.Inputs {
		file := path.Join(path.Dir(root.Dir), rel)
		if root.Dir == "" || file == ".." || strings.HasPrefix(file, "../") {
			return SchemaSet{}, fmt.Errorf("%s: [cache] inputs names %q, which is outside the repository, so no commit holds it", prep.namingFile, rel)
		}
		if _, ok := tree.Entry(file); ok {
			addPath(file)
			continue
		}
		set.Generated = append(set.Generated, registry.TaskGeneratedPath{Path: file, From: prep.namingFile})
	}
	set.Values = []registry.TaskValue{{Name: NamingValue(prep.namingFile), Data: said}}
	sort.Strings(set.Paths)
	return set, nil
}

// serviceIdentifiers returns, for each service of the root:
//   - idents: its directory name and package name(s) (used for manifests and
//     non-JS config files).
//   - pkgNames: its package.json name (when present) and scoped package name
//     derived from npm_scope (used for matching JS/TS module specifiers without
//     colliding with bare identifiers or enum values).
func serviceIdentifiers(tree registry.TaskTree, root SchemaRoot, npmScope string) (idents, pkgNames map[string][]string, err error) {
	idents = make(map[string][]string, len(root.Services))
	pkgNames = make(map[string][]string, len(root.Services))
	scope := strings.TrimSuffix(strings.TrimSpace(npmScope), "/")
	for _, service := range root.Services {
		idents[service] = []string{service}
		var pkgs []string
		addPkg := func(p string) {
			if p == "" {
				return
			}
			for _, existing := range pkgs {
				if existing == p {
					return
				}
			}
			pkgs = append(pkgs, p)
			if p != service {
				for _, existing := range idents[service] {
					if existing == p {
						return
					}
				}
				idents[service] = append(idents[service], p)
			}
		}
		if scope != "" {
			addPkg(scope + "/" + service)
		}
		manifest := path.Join(root.ServiceDir(service), "package.json")
		if _, ok := tree.Entry(manifest); ok {
			data, err := tree.Read(manifest)
			if err != nil {
				return nil, nil, err
			}
			var pkg struct {
				Name string `json:"name"`
			}
			if err := json.Unmarshal(data, &pkg); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", manifest, err)
			}
			addPkg(pkg.Name)
		}
		if len(pkgs) > 0 {
			pkgNames[service] = pkgs
		}
	}
	return idents, pkgNames, nil
}

// namedServices returns the services referenced by the tracked files of a
// service (or referenced non-service files under rootDir), sorted. A file over
// the tree's limit is not read, and the service is then taken to name every
// service: what the scan cannot see it cannot rule out. A symbolic link, a
// submodule, a Markdown file (.md, .mdx), and a file with a NUL byte name
// nothing. Comments in TypeScript, JavaScript, JSONC (including tsconfig*.json),
// YAML, and TOML files are stripped before scanning.
//
// TypeScript and JavaScript files are scanned structurally for real module
// specifiers (import/export-from, dynamic import, require, triple-slash
// reference directives) and inline service({ name: "..." }) sentinel calls so
// domain string literals (such as enum values) do not create false edges.
func namedServices(
	tree registry.TaskTree,
	files []registry.TaskTreeEntry,
	self, rootDir string,
	idents, pkgNames map[string][]string,
	pathRules []tsconfigPathRule,
) ([]string, error) {
	named := map[string]bool{}
	all := func() []string {
		out := make([]string, 0, len(idents))
		for service := range idents {
			if service != self {
				out = append(out, service)
			}
		}
		sort.Strings(out)
		return out
	}
	for _, entry := range files {
		if entry.Mode != ModeFile && entry.Mode != ModeExecutable {
			continue
		}
		if isMarkdown(entry.Path) {
			continue
		}
		isJS := isJSSourceFile(entry.Path)
		if isJS {
			if isJSTestFile(entry.Path) {
				continue
			}
		} else if !isSchemaManifestOrDataFile(entry.Path) {
			continue
		}
		data, err := tree.Read(entry.Path)
		var tooLarge *TooLargeError
		if errors.As(err, &tooLarge) {
			return all(), nil
		}
		if err != nil {
			return nil, err
		}
		if bytes.IndexByte(data, 0) >= 0 {
			continue
		}
		if isJS {
			specifiers, serviceNames := schemaJSRefs(tree, entry.Path, data)
			for _, svc := range serviceNames {
				if svc != self {
					if _, ok := idents[svc]; ok {
						named[svc] = true
					}
				}
			}
			dir := parentDir(entry.Path)
			for _, spec := range specifiers {
				if strings.HasPrefix(spec, "./") || strings.HasPrefix(spec, "../") {
					resolved := path.Clean(path.Join(dir, spec))
					if target := serviceFromPath(rootDir, resolved, idents); target != "" && target != self {
						named[target] = true
					}
					continue
				}
				for service, pkgs := range pkgNames {
					if service == self || named[service] {
						continue
					}
					for _, pkg := range pkgs {
						if spec == pkg || strings.HasPrefix(spec, pkg+"/") {
							named[service] = true
							break
						}
					}
				}
				for _, rule := range pathRules {
					for _, targetPath := range matchTSConfigPathRule(rule, spec) {
						if target := serviceFromPath(rootDir, path.Clean(targetPath), idents); target != "" && target != self {
							named[target] = true
						}
					}
				}
			}
			continue
		}
		data = stripComments(entry.Path, data)
		for service, names := range idents {
			if service == self || named[service] {
				continue
			}
			for _, name := range names {
				if holdsName(data, name) {
					named[service] = true
					break
				}
			}
		}
	}
	out := make([]string, 0, len(named))
	for service := range named {
		out = append(out, service)
	}
	sort.Strings(out)
	return out, nil
}

// holdsName reports whether text holds name as a whole name: not as a
// part of a longer one, so `shop` is not found in `shop-api`.
func holdsName(text []byte, name string) bool {
	needle := []byte(name)
	for at := 0; ; {
		i := bytes.Index(text[at:], needle)
		if i < 0 {
			return false
		}
		start, end := at+i, at+i+len(needle)
		if (start == 0 || !nameByte(text[start-1])) && (end == len(text) || !nameByte(text[end])) {
			return true
		}
		at = start + 1
	}
}

// nameByte reports whether b may be part of a service's or a package's
// name.
func nameByte(b byte) bool {
	return b == '-' || b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}
