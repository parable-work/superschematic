package local

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/registry"
)

// The sources an environment's processes are built or run from: the
// directories outside the output root the generated entrypoint modules
// reach. They are found as each language's own tool finds them, from the
// manifests the stack's build wrote: a go.mod's replace directives, a
// Cargo.toml's path dependencies, and the packages of the output root's
// Bun workspace a package.json names. So an implementation, a package it
// shares with another, a runtime provider and a checkout [paths] names are
// each found the same way, wherever the project keeps them.

// Source is a directory whose files a process or a site is built from.
type Source struct {
	// Dir is the directory, absolute.
	Dir string

	// Language is the language whose files count: LanguageGo,
	// LanguageRust or LanguageTypeScript.
	Language string

	// CopiedBy, when set, is the schema service whose build copies Dir
	// into the output root, where the processes are built from (D65): an
	// edit to Dir reaches them through that service's build. CopiedTo is
	// the copy.
	CopiedBy, CopiedTo string

	// skip are the directories under Dir that hold none of its files.
	skip []string
}

// Mirror is a directory outside the output root that a service's build
// copies into it (D65): the implementation of an API, which the stack's
// build copies, an app's package, or a site's, which the site's build
// copies.
type Mirror struct{ Dir, Service string }

// Sources returns the sources of the environment of req, whose stack is
// built into req.OutputRoot, sorted by directory: those of each server,
// job, worker, deriver and app, and the package of each site that is
// built. A site that runs its dev server, which reads its edits itself, is
// left out, unless the dev server runs in a mirror of its package. mirrors
// names what each directory under the output root's impl/ is a copy of.
func (p *Provisioner) Sources(req registry.ProvisionRequest, mirrors map[string]Mirror) ([]Source, error) {
	prog, err := ProgramOf(req.Environment)
	if err != nil {
		return nil, err
	}
	outputRoot, err := filepath.Abs(req.OutputRoot)
	if err != nil {
		return nil, err
	}
	found := &sourceSet{outputRoot: outputRoot, mirrors: mirrors, byDir: map[string]Source{}}
	entrypoint := func(language, module string) error {
		dir := filepath.Join(outputRoot, filepath.FromSlash(module))
		switch language {
		case LanguageTypeScript:
			return found.addPackages(dir)
		case LanguageRust:
			return found.addCrates(dir)
		}
		return found.addModules(dir)
	}
	for _, s := range prog.Servers {
		if err := entrypoint(s.Language, s.Module); err != nil {
			return nil, fmt.Errorf("local: the sources of %s %s: %w", s.what(), s.Deployable, err)
		}
	}
	for _, j := range prog.Jobs {
		if err := entrypoint(j.Language, j.Module); err != nil {
			return nil, fmt.Errorf("local: the sources of job %s: %w", j.Deployable, err)
		}
	}
	var outputs []string
	for _, s := range prog.Sites {
		dir, err := siteDir(req, s)
		if err != nil {
			return nil, err
		}
		m, mirrored := mirrors[dir]
		if p.runsDevServer(s) {
			if mirrored {
				found.add(dir, LanguageTypeScript)
			}
		} else if err := found.addPackages(dir); err != nil {
			return nil, fmt.Errorf("local: the sources of site %s: %w", s.Deployable, err)
		}
		if mirrored {
			dir = m.Dir
		}
		outputs = append(outputs, filepath.Join(dir, filepath.FromSlash(s.Output)))
	}
	out := make([]Source, 0, len(found.byDir))
	for _, dir := range slices.Sorted(maps.Keys(found.byDir)) {
		src := found.byDir[dir]
		// What a site's build writes is no edit, and lies in more than its
		// package: a Go module at the repository's root holds every site's.
		src.skip = append(src.skip, outputs...)
		out = append(out, src)
	}
	return out, nil
}

// sourceSet collects the sources of an environment.
type sourceSet struct {
	outputRoot string
	mirrors    map[string]Mirror
	byDir      map[string]Source
	crates     map[string]bool
	workspace  *bunWorkspace
}

// add adds dir, unless it is generated: one under the output root is, but
// for a mirror, whose original is the source.
func (s *sourceSet) add(dir, language string) {
	src := Source{Dir: dir, Language: language}
	if within(s.outputRoot, dir) {
		m, ok := s.mirrors[dir]
		if !ok {
			return
		}
		src.Dir, src.CopiedBy, src.CopiedTo = m.Dir, m.Service, dir
	}
	src.skip = []string{s.outputRoot}
	if language == LanguageTypeScript {
		// What the package's own build writes.
		src.skip = append(src.skip, filepath.Join(src.Dir, "dist"))
	}
	if _, ok := s.byDir[src.Dir]; !ok {
		s.byDir[src.Dir] = src
	}
}

// within reports whether path is dir or lies in it.
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// addModules adds the directories the go.mod in dir replaces modules with.
// Go reads the replace directives of the module it builds alone, so dir's
// name every one.
func (s *sourceSet) addModules(dir string) error {
	data, err := os.ReadFile(filepath.Join(dir, servergen.ModFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, target := range servergen.GoModReplaces(data) {
		if !strings.HasPrefix(target, "./") && !strings.HasPrefix(target, "../") && !filepath.IsAbs(target) {
			continue // a module path
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, filepath.FromSlash(target))
		}
		s.add(filepath.Clean(target), LanguageGo)
	}
	return nil
}

// cargoManifest is what of a Cargo.toml names a path dependency.
type cargoManifest struct {
	Dependencies map[string]any `toml:"dependencies"`
	Build        map[string]any `toml:"build-dependencies"`
	Target       map[string]struct {
		Dependencies map[string]any `toml:"dependencies"`
		Build        map[string]any `toml:"build-dependencies"`
	} `toml:"target"`
	Workspace *struct {
		Dependencies map[string]any `toml:"dependencies"`
	} `toml:"workspace"`
}

// addCrates adds the crates the crate in dir depends on by path, and
// theirs in turn.
func (s *sourceSet) addCrates(dir string) error {
	if s.crates == nil {
		s.crates = map[string]bool{}
	}
	if s.crates[dir] {
		return nil
	}
	s.crates[dir] = true
	var manifest cargoManifest
	_, err := toml.DecodeFile(filepath.Join(dir, "Cargo.toml"), &manifest)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read %s: %w", filepath.Join(dir, "Cargo.toml"), err)
	}
	tables := []map[string]any{manifest.Dependencies, manifest.Build}
	for _, platform := range slices.Sorted(maps.Keys(manifest.Target)) {
		t := manifest.Target[platform]
		tables = append(tables, t.Dependencies, t.Build)
	}
	for _, table := range tables {
		for _, name := range slices.Sorted(maps.Keys(table)) {
			fields, ok := table[name].(map[string]any)
			if !ok {
				continue
			}
			base := dir
			if inherited, _ := fields["workspace"].(bool); inherited {
				if fields, base = workspaceDependency(dir, name); fields == nil {
					continue
				}
			}
			target, ok := fields["path"].(string)
			if !ok {
				continue
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(base, filepath.FromSlash(target))
			}
			target = filepath.Clean(target)
			s.add(target, LanguageRust)
			if err := s.addCrates(target); err != nil {
				return err
			}
		}
	}
	return nil
}

// workspaceDependency is what the workspace the crate in dir belongs to
// says of its dependency name (workspace = true), and the workspace's
// root; nil for none.
func workspaceDependency(dir, name string) (map[string]any, string) {
	for root := dir; ; root = filepath.Dir(root) {
		var manifest cargoManifest
		if _, err := toml.DecodeFile(filepath.Join(root, "Cargo.toml"), &manifest); err == nil && manifest.Workspace != nil {
			fields, _ := manifest.Workspace.Dependencies[name].(map[string]any)
			return fields, root
		}
		if root == filepath.Dir(root) {
			return nil, ""
		}
	}
}

// addPackages adds the packages the package in dir runs with, itself
// included, that are no registry's.
func (s *sourceSet) addPackages(dir string) error {
	if s.workspace == nil {
		w, err := readBunWorkspace(s.outputRoot)
		if err != nil {
			return err
		}
		s.workspace = w
	}
	for _, pkg := range s.workspace.packages(dir) {
		s.add(pkg, LanguageTypeScript)
	}
	return nil
}

// bunWorkspace is the Bun workspace of an output root: the directory of
// each package it links, by name.
type bunWorkspace struct {
	root      string
	members   map[string]string
	overrides map[string]string

	// providers are the packages the generated API packages import by path
	// (D159).
	providers []string
}

// packageManifest is what of a package.json names its packages.
type packageManifest struct {
	Name                 string            `json:"name"`
	Workspaces           []string          `json:"workspaces"`
	Overrides            map[string]string `json:"overrides"`
	Dependencies         map[string]string `json:"dependencies"`
	DevDependencies      map[string]string `json:"devDependencies"`
	OptionalDependencies map[string]string `json:"optionalDependencies"`
	PeerDependencies     map[string]string `json:"peerDependencies"`
}

func readPackageManifest(dir string) (packageManifest, error) {
	var manifest packageManifest
	data, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return manifest, err
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return manifest, fmt.Errorf("read %s: %w", filepath.Join(dir, "package.json"), err)
	}
	return manifest, nil
}

// readBunWorkspace reads the workspace whose root is outputRoot. A member
// whose package.json does not parse is left out: Bun's install says so.
func readBunWorkspace(outputRoot string) (*bunWorkspace, error) {
	w := &bunWorkspace{root: outputRoot, members: map[string]string{}}
	manifest, err := readPackageManifest(outputRoot)
	if errors.Is(err, fs.ErrNotExist) {
		return w, nil
	}
	if err != nil {
		return nil, err
	}
	w.overrides = manifest.Overrides
	dirs := map[string]bool{}
	for _, pattern := range manifest.Workspaces {
		pattern, out := strings.CutPrefix(pattern, tsgen.LeftOutPattern)
		matches, err := filepath.Glob(filepath.Join(outputRoot, filepath.FromSlash(pattern)))
		if err != nil {
			return nil, fmt.Errorf("the workspace %s: %w", outputRoot, err)
		}
		for _, dir := range matches {
			dirs[dir] = !out
		}
	}
	for _, dir := range slices.Sorted(maps.Keys(dirs)) {
		if member, err := readPackageManifest(dir); dirs[dir] && err == nil && member.Name != "" {
			w.members[member.Name] = dir
		}
	}
	if w.providers, err = tsgen.WorkspaceProviderDirs(outputRoot); err != nil {
		return nil, err
	}
	return w, nil
}

// packages returns dir and the directory of every package it depends on,
// directly or through another, that is no registry's: a member of the
// workspace, or one a package.json or the workspace's overrides name by
// path. They are sorted.
func (w *bunWorkspace) packages(dir string) []string {
	seen := map[string]bool{}
	queue := []string{dir}
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		if seen[dir] {
			continue
		}
		seen[dir] = true
		if filepath.Dir(dir) == filepath.Join(w.root, "api") {
			queue = append(queue, w.providers...)
		}
		manifest, err := readPackageManifest(dir)
		if err != nil {
			continue
		}
		for _, deps := range []map[string]string{manifest.Dependencies, manifest.DevDependencies, manifest.OptionalDependencies, manifest.PeerDependencies} {
			for _, name := range slices.Sorted(maps.Keys(deps)) {
				if target := w.resolve(dir, name, deps[name]); target != "" {
					queue = append(queue, target)
				}
			}
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// resolve is the directory of the package dir names as name with spec, or
// "" for a registry's.
func (w *bunWorkspace) resolve(dir, name, spec string) string {
	if override, ok := w.overrides[name]; ok {
		dir, spec = w.root, override
	}
	for _, scheme := range []string{"file:", "link:"} {
		if target, ok := strings.CutPrefix(spec, scheme); ok {
			if !filepath.IsAbs(target) {
				target = filepath.Join(dir, filepath.FromSlash(target))
			}
			if _, err := os.Stat(filepath.Join(target, "package.json")); err != nil {
				return ""
			}
			return filepath.Clean(target)
		}
	}
	return w.members[name]
}

// Files calls visit with the path and the information of each file of the
// source: what an edit to its code changes. It passes over node_modules
// and hidden directories, a Cargo target directory, the output root, what
// a build of the package itself writes, and tests. A file or a directory
// removed while it walks is passed over.
func (s Source) Files(visit func(path string, info fs.FileInfo)) {
	_ = filepath.WalkDir(s.Dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			if path != s.Dir && s.skips(path, entry.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !s.reads(entry.Name()) {
			return nil
		}
		// The build reads what a link names.
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			visit(path, info)
		}
		return nil
	})
}

// cacheTag marks a directory of files a tool can write again, as Cargo
// marks its target directory (https://bford.info/cachedir/).
const cacheTag = "CACHEDIR.TAG"

func (s Source) skips(dir, name string) bool {
	if strings.HasPrefix(name, ".") || name == "node_modules" || slices.Contains(s.skip, dir) {
		return true
	}
	if _, err := os.Stat(filepath.Join(dir, cacheTag)); err == nil {
		return true
	}
	switch s.Language {
	case LanguageGo:
		// Go builds no package in testdata, in a vendor directory with
		// -mod=mod, or under a name that begins with an underscore, and a
		// directory with a go.mod is another module.
		if name == "testdata" || name == "vendor" || strings.HasPrefix(name, "_") {
			return true
		}
		_, err := os.Stat(filepath.Join(dir, servergen.ModFile))
		return err == nil
	case LanguageRust:
		return filepath.Dir(dir) == s.Dir && (name == "tests" || name == "benches" || name == "examples" || name == "target")
	}
	return name == "__tests__"
}

// goExtensions are the extensions of the files of a Go module the watch
// reads beside go.mod and go.sum: Go's own, and those a package embeds
// most, SQL and templates. An embedded file of another kind waits for the
// next edit.
var goExtensions = []string{".go", ".sql", ".html", ".tmpl"}

// reads reports whether a file of the source named name is code.
func (s Source) reads(name string) bool {
	if strings.HasPrefix(name, ".") || strings.HasSuffix(name, "~") {
		return false
	}
	ext := path.Ext(name)
	if s.Language == LanguageGo {
		return name == servergen.ModFile || name == "go.sum" || slices.Contains(goExtensions, ext) && !strings.HasSuffix(name, "_test.go")
	}
	switch ext {
	case ".log", ".tmp", ".swp", ".tsbuildinfo", ".sqlite", ".sqlite-shm", ".sqlite-wal", ".db", ".db-shm", ".db-wal":
		return false
	}
	return !strings.Contains(name, ".test.") && !strings.Contains(name, ".spec.")
}

// digestPackages is a digest of the code a TypeScript deployable whose
// package is at dir runs: the files of every package packages returns, and
// the workspace's manifest and lockfile, which say which versions of a
// registry's packages it runs with.
func digestPackages(outputRoot, dir string, skip ...string) (string, error) {
	root, err := filepath.Abs(outputRoot)
	if err != nil {
		return "", err
	}
	if dir, err = filepath.Abs(dir); err != nil {
		return "", err
	}
	w, err := readBunWorkspace(root)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, name := range []string{"package.json", tsgen.LockfileName} {
		if err := digestFile(h, name, filepath.Join(root, name)); err != nil {
			return "", err
		}
	}
	for _, pkg := range w.packages(dir) {
		if err := digestSource(h, Source{Dir: pkg, Language: LanguageTypeScript, skip: skip}); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// digestSource writes the files of s and their names to h.
func digestSource(h io.Writer, s Source) error {
	var files []string
	s.Files(func(path string, _ fs.FileInfo) { files = append(files, path) })
	for _, file := range files {
		if err := digestFile(h, file, file); err != nil {
			return err
		}
	}
	return nil
}

// digestFile writes the file at path to h, as name. One that does not
// exist writes its name alone.
func digestFile(h io.Writer, name, path string) error {
	_, _ = fmt.Fprintf(h, "%q\n", name)
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(h, "%d\n", info.Size())
	_, err = io.Copy(h, f)
	return err
}
