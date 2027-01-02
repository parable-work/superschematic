// Package resolvers is the official extension that resolves the common
// units of a repository as inputs of a task (D203): a Go module, a Rust
// crate, a JS package and an image. A Tasks schema names one as an input,
//
//	inputs: [{ kind: "go-module", spec: { dir: "go/shop-api" } }]
//
// and the plan keys the task on the tracked files the unit resolves to.
// The core resolves a path and a schema service; a unit of a toolchain is
// an extension's, since which toolchains a repository builds with is the
// repository's (D10). It registers through the public registry package
// alone, as any extension does, in a Go module of its own (D1).
//
// Each resolver keeps the rules of the seam (registry.TaskResolverSpec).
// It reads tracked files only, through the tree it is given. It parses
// manifests and runs no build tool: `cargo metadata` and `go list` fail
// on a commit whose generated members do not exist yet, and they run code
// on a tree somebody else wrote. It starts no process and uses no
// network. A path a tracked file names and the commit does not hold, such as
// a module a build writes, is reported as generated, and the plan then
// requires the task to use an output that covers it.
//
// What a unit resolves to is the unit's own directory, without the units
// nested in it, and each unit of the repository it names in its manifest,
// with the workspace's manifests and lockfiles that decide how it builds.
// It is wider than what one build of the unit reads and never narrower by
// design. A file a unit reads from outside itself and names in no
// manifest needs a path input unless the resolver recognizes the read.
// The Rust resolver also follows direct, file-relative literals under
// a schema root's dist directory. Macro expressions and runtime reads
// still need explicit inputs.
package resolvers

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/tasks"
)

// Name is the extension's name.
const Name = "resolvers"

// The input kinds the extension resolves.
const (
	GoModule  = "go-module"
	RustCrate = "rust-crate"
	JSPackage = "js-package"
	Image     = "image"
)

// Extension is what a binary passes to cli.New.
type Extension struct{}

// Name implements registry.Extension.
func (Extension) Name() string { return Name }

// Register implements registry.Extension: one resolver per kind.
func (Extension) Register(r *registry.Registry) error {
	for _, spec := range []registry.TaskResolverSpec{
		{Kind: GoModule, Spec: dirSpec, Resolve: resolveGoModule, ForPlan: newGoResolver, UnitsSpec: optDirUnitsSpec, Units: unitsGoModule, Actions: goActions},
		{Kind: RustCrate, Spec: dirSpec, Resolve: resolveRustCrate, ForPlan: newCargoResolver, UnitsSpec: optDirUnitsSpec, Units: unitsRustCrate, Actions: rustActions},
		{Kind: JSPackage, Spec: jsSpecSchema, Resolve: resolveJSPackage, UnitsSpec: jsUnitsSpec, Units: unitsJSPackage, Actions: jsActions},
		{Kind: Image, Spec: imageSpec, Resolve: resolveImage, UnitsSpec: imageUnitsSpec, Units: unitsImage},
	} {
		spec.Extension = Name
		if err := r.RegisterTaskResolver(spec); err != nil {
			return err
		}
	}
	return nil
}

// dirSpec is the JSON Schema of the spec of a unit named by its
// directory.
var dirSpec = []byte(`{
	"type": "object",
	"required": ["dir"],
	"additionalProperties": false,
	"properties": {
		"dir": {"type": "string", "minLength": 1}
	}
}`)

// optDirUnitsSpec is the JSON Schema of the over.spec for a unit kind that
// takes an optional root directory (`.` by default).
var optDirUnitsSpec = []byte(`{
	"type": "object",
	"additionalProperties": false,
	"properties": {
		"dir": {"type": "string", "minLength": 1}
	}
}`)

// unitSpec is the spec of a unit named by its directory: the directory
// that holds its manifest, from the repository root, `.` for the root
// itself.
type unitSpec struct {
	Dir string `json:"dir"`
}

// unmarshalOptSpec decodes an optional JSON spec into dst. An empty or null
// raw spec leaves dst at its zero value.
func unmarshalOptSpec(raw json.RawMessage, dst any) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	return json.Unmarshal(trimmed, dst)
}

// parseOptDir reads an optional `{dir}` spec and normalizes it from the
// repository root, defaulting to "" (the repository root).
func parseOptDir(raw json.RawMessage) (string, error) {
	var spec unitSpec
	if err := unmarshalOptSpec(raw, &spec); err != nil {
		return "", err
	}
	if spec.Dir == "" {
		return "", nil
	}
	return cleanDir(spec.Dir)
}

// encodeSpec encodes a discovered unit's input spec as canonical JSON.
func encodeSpec(v any) (json.RawMessage, error) {
	data, err := tasks.Canonical(v)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(data), nil
}

// hasSegment reports whether any slash-separated segment of p equals one of
// names.
func hasSegment(p string, names ...string) bool {
	for _, seg := range strings.Split(p, "/") {
		for _, name := range names {
			if seg == name {
				return true
			}
		}
	}
	return false
}

// resolution gathers what an input resolves to.
type resolution struct {
	tree      registry.TaskTree
	paths     map[string]bool
	generated map[string]registry.TaskGeneratedPath
	seen      map[string]bool
}

func newResolution(tree registry.TaskTree) *resolution {
	return &resolution{
		tree: tree, paths: map[string]bool{}, seen: map[string]bool{},
		generated: map[string]registry.TaskGeneratedPath{},
	}
}

// readSource reads a tracked source file for an optional scan for generated
// inputs. Oversized files still count as inputs, but any embeds or includes
// they reference must be declared explicitly. Manifest reads stay strict.
func (r *resolution) readSource(name string) ([]byte, error) {
	data, err := r.tree.Read(name)
	var large *registry.TaskFileTooLargeError
	if errors.As(err, &large) {
		return nil, nil
	}
	return data, err
}

// add takes a tracked file, when the commit holds it, and reports
// whether it does.
func (r *resolution) add(file string) bool {
	if _, ok := r.tree.Entry(file); !ok {
		return false
	}
	r.paths[file] = true
	return true
}

// addUnder takes every tracked file under dir but those inside one of
// the nested directories.
func (r *resolution) addUnder(dir string, nested []string) {
	// Each nested directory's prefix is made once: a repository's root
	// module holds every other, and its files are tried against each.
	prefixes := make([]string, len(nested))
	for i, inner := range nested {
		prefixes[i] = inner + "/"
	}
	for _, entry := range registry.TaskEntriesUnder(r.tree.Entries(), dir) {
		own := true
		for _, prefix := range prefixes {
			if strings.HasPrefix(entry.Path, prefix) {
				own = false
				break
			}
		}
		if own {
			r.paths[entry.Path] = true
		}
	}
}

// generate reports a path a tracked file names and the commit does not hold.
func (r *resolution) generate(p, from string) {
	r.recordGenerated(registry.TaskGeneratedPath{Path: p, From: from})
}

// A full read wins in either order. If two narrower reads disagree,
// request the full output and choose a stable source for diagnostics.
func (r *resolution) recordGenerated(g registry.TaskGeneratedPath) {
	if prev, ok := r.generated[g.Path]; ok {
		if prev.Access == "" || prev.Access == g.Access {
			return
		}
		if g.Access != "" {
			g.Access = ""
			g.From = min(prev.From, g.From)
		}
	}
	r.generated[g.Path] = g
}

// visit reports whether a unit is met for the first time.
func (r *resolution) visit(key string) bool {
	if r.seen[key] {
		return false
	}
	r.seen[key] = true
	return true
}

func (r *resolution) result() registry.TaskResolution {
	out := registry.TaskResolution{}
	for p := range r.paths {
		out.Paths = append(out.Paths, p)
	}
	sort.Strings(out.Paths)
	for _, g := range r.generated {
		out.Generated = append(out.Generated, g)
	}
	sort.Slice(out.Generated, func(i, j int) bool { return out.Generated[i].Path < out.Generated[j].Path })
	return out
}

// has reports whether the commit holds a file.
func has(tree registry.TaskTree, file string) bool {
	_, ok := tree.Entry(file)
	return ok
}

// cleanDir reads a directory a spec or a manifest names, from the
// repository root. The root itself is "", written `.`.
func cleanDir(dir string) (string, error) {
	if strings.Contains(dir, `\`) || strings.HasPrefix(dir, "/") {
		return "", fmt.Errorf("%q is no directory of the repository: write it from the repository root, slash-separated", dir)
	}
	clean := path.Clean(dir)
	if clean == "." {
		return "", nil
	}
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%q is outside the repository", dir)
	}
	return clean, nil
}

// joinDir resolves a path a manifest in dir names, relative to dir. It
// fails for a path that leaves the repository or is absolute, which no
// commit holds.
func joinDir(dir, rel, from string) (string, error) {
	if strings.HasPrefix(rel, "/") || strings.Contains(rel, `\`) {
		return "", fmt.Errorf("%s names %q, an absolute path, which no commit holds", from, rel)
	}
	joined := path.Join(dir, rel)
	if joined == "." {
		return "", nil
	}
	if joined == ".." || strings.HasPrefix(joined, "../") {
		return "", fmt.Errorf("%s names %q, which is outside the repository, so no commit holds it", from, rel)
	}
	return joined, nil
}

// file names a file of dir.
func file(dir, name string) string { return path.Join(dir, name) }

// show names a directory for an error: the root as `.`.
func show(dir string) string {
	if dir == "" {
		return "."
	}
	return dir
}

// within reports whether p sits inside one of the directories.
func within(p string, dirs []string) bool {
	for _, dir := range dirs {
		if strings.HasPrefix(p, dir+"/") {
			return true
		}
	}
	return false
}

// nested returns the directories under dir, dir itself left out, that
// hold a file named marker: the units nested in a unit, whose files are
// their own.
func nested(tree registry.TaskTree, dir, marker string) []string {
	var out []string
	for _, entry := range registry.TaskEntriesUnder(tree.Entries(), dir) {
		if path.Base(entry.Path) != marker || hasSegment(entry.Path, "node_modules", ".git") {
			continue
		}
		if parent := parentOf(entry.Path); parent != dir {
			out = append(out, parent)
		}
	}
	sort.Strings(out)
	return out
}

// parentOf is the directory that holds p, "" for the root.
func parentOf(p string) string {
	parent := path.Dir(p)
	if parent == "." {
		return ""
	}
	return parent
}

// ancestors returns dir and each directory above it, the root last.
func ancestors(dir string) []string {
	out := []string{dir}
	for dir != "" {
		dir = parentOf(dir)
		out = append(out, dir)
	}
	return out
}

// matchDir reports whether a workspace's member pattern names dir
// exactly: its segments match dir's one for one, `*`, `?` and `[...]`
// within a segment and `**` for any number of segments.
func matchDir(pattern, dir string) bool {
	return matchExact(strings.Split(pattern, "/"), strings.Split(dir, "/"))
}

func matchExact(pattern, name []string) bool {
	for len(pattern) > 0 {
		if pattern[0] == "**" {
			for skip := 0; skip <= len(name); skip++ {
				if matchExact(pattern[1:], name[skip:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		if ok, err := path.Match(pattern[0], name[0]); err != nil || !ok {
			return false
		}
		pattern, name = pattern[1:], name[1:]
	}
	return len(name) == 0
}

// literalPrefix is the leading segments of a pattern that hold no
// wildcard.
func literalPrefix(pattern string) string {
	segments := strings.Split(pattern, "/")
	n := 0
	for n < len(segments) && !strings.ContainsAny(segments[n], "*?[") {
		n++
	}
	return strings.Join(segments[:n], "/")
}

// members returns the directories that hold a file named marker and that
// one of a workspace's member patterns names, each pattern relative to
// the workspace's directory, with the patterns that named none. A member
// may sit outside the workspace's directory (`../sibling`), so each
// pattern is looked for where it starts. A pattern that starts with `!`
// takes directories out.
func members(tree registry.TaskTree, wsDir string, patterns []string, marker string) (dirs []string, unmatched []string, err error) {
	taken := map[string]bool{}
	var order []string
	for _, pattern := range patterns {
		negate := strings.HasPrefix(pattern, "!")
		pattern = strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(pattern, "!"), "./"), "/")
		full, err := joinDir(wsDir, pattern, file(wsDir, marker))
		if err != nil {
			return nil, nil, err
		}
		found := false
		for _, entry := range registry.TaskEntriesUnder(tree.Entries(), literalPrefix(full)) {
			if path.Base(entry.Path) != marker {
				continue
			}
			candidate := parentOf(entry.Path)
			if candidate == wsDir || !matchDir(full, candidate) {
				continue
			}
			found = true
			if _, seen := taken[candidate]; !seen {
				order = append(order, candidate)
			}
			taken[candidate] = !negate
		}
		if !found && !negate {
			unmatched = append(unmatched, full)
		}
	}
	for _, candidate := range order {
		if taken[candidate] {
			dirs = append(dirs, candidate)
		}
	}
	sort.Strings(dirs)
	return dirs, unmatched, nil
}
