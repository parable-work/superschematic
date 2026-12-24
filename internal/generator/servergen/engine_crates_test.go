package servergen

import (
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// cargoManifest is what a Cargo.toml says of the paths cargo reads.
type cargoManifest struct {
	doc       map[string]any
	workspace map[string]any
}

func readCargoManifest(file string) (cargoManifest, error) {
	m := cargoManifest{}
	if _, err := toml.DecodeFile(file, &m.doc); err != nil {
		return m, err
	}
	m.workspace, _ = m.doc["workspace"].(map[string]any)
	return m, nil
}

// paths are the path dependencies the manifest names, an optional one and
// one of a target included, and with dev its dev-dependencies: cargo
// resolves a workspace member's, and leaves another path dependency's.
func (m cargoManifest) paths(dev bool) []string {
	var out []string
	tables := func(at map[string]any) {
		kinds := []string{"dependencies", "build-dependencies"}
		if dev {
			kinds = append(kinds, "dev-dependencies")
		}
		for _, kind := range kinds {
			deps, _ := at[kind].(map[string]any)
			for _, dep := range deps {
				if table, ok := dep.(map[string]any); ok {
					if p, ok := table["path"].(string); ok {
						out = append(out, p)
					}
				}
			}
		}
	}
	tables(m.doc)
	targets, _ := m.doc["target"].(map[string]any)
	for _, target := range targets {
		if table, ok := target.(map[string]any); ok {
			tables(table)
		}
	}
	if m.workspace != nil {
		tables(m.workspace)
	}
	return out
}

// inherits reports whether a table under v takes a value from the crate's
// workspace (`workspace = true`), which cargo reads its manifest for.
func inherits(v any) bool {
	table, ok := v.(map[string]any)
	if !ok {
		return false
	}
	if table["workspace"] == true {
		return true
	}
	for _, inner := range table {
		if inherits(inner) {
			return true
		}
	}
	return false
}

// outsideEngineCrates walks the manifests under root from the engine's
// Cargo workspace and returns every path outside it that cargo reads to
// load it, relative to root: each crate a member reaches by path, and for
// one that inherits from a workspace of its own, that workspace's manifest
// and members. absent are the crates whose manifest is not on disk.
func outsideEngineCrates(t *testing.T, root string) (reached, absent []string) {
	t.Helper()
	const engine = "runtime/engine/rust"
	abs := func(p string) string { return filepath.Join(root, filepath.FromSlash(p)) }
	top, err := readCargoManifest(abs(engine + "/Cargo.toml"))
	if err != nil {
		t.Fatal(err)
	}
	members, _ := top.workspace["members"].([]any)
	if len(members) == 0 {
		t.Fatalf("%s/Cargo.toml names no members", engine)
	}
	var queue []string
	for _, member := range members {
		queue = append(queue, path.Join(engine, member.(string)))
	}
	seen := map[string]bool{}
	for len(queue) > 0 {
		crate := queue[0]
		queue = queue[1:]
		if seen[crate] {
			continue
		}
		seen[crate] = true
		inside := strings.HasPrefix(crate, engine+"/")
		if !inside {
			reached = append(reached, crate)
		}
		m, err := readCargoManifest(abs(crate + "/Cargo.toml"))
		if os.IsNotExist(err) && !inside {
			absent = append(absent, crate)
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range m.paths(inside) {
			queue = append(queue, path.Join(crate, p))
		}
		if inside || m.workspace != nil || !inherits(m.doc) {
			continue
		}
		for dir := path.Dir(crate); dir != "."; dir = path.Dir(dir) {
			parent, err := readCargoManifest(abs(dir + "/Cargo.toml"))
			if err != nil || parent.workspace == nil {
				continue
			}
			reached = append(reached, dir+"/Cargo.toml")
			globs, _ := parent.workspace["members"].([]any)
			for _, glob := range globs {
				dirs, err := filepath.Glob(abs(path.Join(dir, glob.(string))))
				if err != nil {
					t.Fatal(err)
				}
				for _, d := range dirs {
					rel, err := filepath.Rel(root, d)
					if err != nil {
						t.Fatal(err)
					}
					reached = append(reached, filepath.ToSlash(rel))
				}
			}
			break
		}
	}
	slices.Sort(reached)
	return slices.Compact(reached), absent
}

// TestEngineCratesAreTheWorkspacesPathDependencies: engineCrates, which a
// Dockerfile's rules stage copies beside the engine's Cargo workspace, are
// the paths outside it that cargo reads to load it: a member's path
// dependency that is not among them fails `cargo build` in the image with
// no Cargo.toml to read, though the crate it builds does not use it, and
// one the workspace no longer reaches is copied for nothing.
func TestEngineCratesAreTheWorkspacesPathDependencies(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	reached, absent := outsideEngineCrates(t, root)
	covers := func(listed, p string) bool { return p == listed || strings.HasPrefix(p, listed+"/") }
	for _, p := range reached {
		if !slices.ContainsFunc(engineCrates, func(listed string) bool { return covers(listed, p) }) {
			t.Errorf("runtime/engine/rust reaches %s by path, and engineCrates lacks it", p)
		}
	}
	for _, listed := range engineCrates {
		if slices.ContainsFunc(reached, func(p string) bool { return covers(listed, p) }) {
			continue
		}
		// superscalar's checkout is not in the repository: without it, its
		// workspace's manifest is known from no file here.
		if strings.HasPrefix(listed, "third_party/") && len(absent) > 0 {
			continue
		}
		t.Errorf("engineCrates lists %s, which runtime/engine/rust does not reach", listed)
	}
	for _, crate := range absent {
		if !strings.HasPrefix(crate, "third_party/") {
			t.Errorf("runtime/engine/rust reaches %s, which has no Cargo.toml", crate)
		}
	}
}
