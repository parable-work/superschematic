package resolvers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/scanner"
	"go/token"
	"path"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/mod/modfile"

	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/tasks"
)

// resolveGoModule is the `go-module` resolver. A Go module resolves to:
//
//   - every tracked file under its directory, without the modules nested
//     in it, which are their own;
//   - each module a `replace` of its go.mod points at by a path, and each
//     those point at in turn;
//   - the go.work above it, with its go.work.sum, and each module the
//     workspace uses that one of the modules above requires.
//
// Tracked Go source files of each resolved module (outside nested modules,
// `testdata`, and `.`/`_` directories) are also scanned for `//go:embed`
// directives; any embedded path or pattern that matches no tracked file is
// reported as generated.
//
// A replaced module the commit does not hold is reported as generated.
// So is every directory a go.work uses and the commit does not hold: the
// go command refuses a workspace with a member it cannot load, so the
// task cannot run without what writes it.
//
// The module cache and the network are not the commit's: go.sum, which
// is the module's, holds them to what was fetched.
func resolveGoModule(req registry.TaskResolveRequest) (registry.TaskResolution, error) {
	return newGoResolver()(req)
}

type goFiles struct {
	patterns map[string][]string
	modules  map[string]*modfile.File
}

func newGoResolver() registry.TaskResolveFunc {
	files := &goFiles{patterns: map[string][]string{}, modules: map[string]*modfile.File{}}
	return files.resolve
}

func (files *goFiles) resolve(req registry.TaskResolveRequest) (registry.TaskResolution, error) {
	var spec unitSpec
	if err := json.Unmarshal(req.Spec, &spec); err != nil {
		return registry.TaskResolution{}, err
	}
	dir, err := cleanDir(spec.Dir)
	if err != nil {
		return registry.TaskResolution{}, err
	}
	if !has(req.Tree, file(dir, "go.mod")) {
		return registry.TaskResolution{}, fmt.Errorf("the commit holds no Go module at %s: no tracked %s", show(dir), file(dir, "go.mod"))
	}
	g := &goResolution{resolution: newResolution(req.Tree), goFiles: files, requires: map[string]bool{}}
	if err := g.module(dir, ""); err != nil {
		return registry.TaskResolution{}, err
	}
	if err := g.workspace(dir); err != nil {
		return registry.TaskResolution{}, err
	}
	return g.result(), nil
}

// unitsGoModule discovers the Go modules under an optional directory (`.` by
// default): one unit per tracked `go.mod`, skipping paths inside
// `node_modules/` or `.git/`.
func unitsGoModule(req registry.TaskUnitsRequest) ([]registry.TaskUnit, error) {
	dir, err := parseOptDir(req.Spec)
	if err != nil {
		return nil, err
	}
	var units []registry.TaskUnit
	for _, entry := range registry.TaskEntriesUnder(req.Tree.Entries(), dir) {
		if path.Base(entry.Path) != "go.mod" || hasSegment(entry.Path, "node_modules", ".git") {
			continue
		}
		modDir := parentOf(entry.Path)
		spec, err := encodeSpec(unitSpec{Dir: show(modDir)})
		if err != nil {
			return nil, err
		}
		units = append(units, registry.TaskUnit{
			Dir:    modDir,
			File:   entry.Path,
			Root:   dir,
			Nested: nested(req.Tree, modDir, "go.mod"),
			Spec:   spec,
		})
	}
	sort.Slice(units, func(i, j int) bool { return units[i].Dir < units[j].Dir })
	return units, nil
}

type goResolution struct {
	*resolution
	*goFiles
	// requires are the module paths the modules taken so far require.
	requires map[string]bool
}

// parseGoMod reads a go.mod of the commit.
func (g *goResolution) parseGoMod(name string) (*modfile.File, error) {
	if parsed, ok := g.modules[name]; ok {
		return parsed, nil
	}
	data, err := g.tree.Read(name)
	if err != nil {
		return nil, err
	}
	// The strict parse: the lax one skips `replace`, which is what a
	// module's local dependencies are read from.
	parsed, err := modfile.Parse(name, data, nil)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	g.modules[name] = parsed
	return parsed, nil
}

// module takes the module at dir, which the go.mod named from points at.
func (g *goResolution) module(dir, from string) error {
	manifest := file(dir, "go.mod")
	if !has(g.tree, manifest) {
		g.generate(show(dir), from)
		return nil
	}
	if !g.visit(manifest) {
		return nil
	}
	parsed, err := g.parseGoMod(manifest)
	if err != nil {
		return err
	}
	nestedDirs := nested(g.tree, dir, "go.mod")
	g.addUnder(dir, nestedDirs)
	if err := g.embeds(dir, nestedDirs); err != nil {
		return err
	}
	for _, req := range parsed.Require {
		g.requires[req.Mod.Path] = true
	}
	for _, replace := range parsed.Replace {
		if replace.New.Version != "" || !modfile.IsDirectoryPath(replace.New.Path) {
			continue
		}
		target, err := joinDir(dir, replace.New.Path, manifest)
		if err != nil {
			return err
		}
		if err := g.module(target, manifest); err != nil {
			return err
		}
	}
	return nil
}

// workspace takes the go.work at or above dir: the file, its sum, and
// each module it uses that a module taken so far requires. A used
// directory the commit does not hold is generated.
func (g *goResolution) workspace(dir string) error {
	var work string
	for _, above := range ancestors(dir) {
		if has(g.tree, file(above, "go.work")) {
			work = file(above, "go.work")
			break
		}
	}
	if work == "" {
		return nil
	}
	data, err := g.tree.Read(work)
	if err != nil {
		return err
	}
	parsed, err := modfile.ParseWork(work, data, nil)
	if err != nil {
		return fmt.Errorf("%s: %w", work, err)
	}
	g.add(work)
	g.add(work + ".sum")
	workDir := parentOf(work)
	// The used modules by their module path. One the modules above
	// require is taken, and what it requires may take another.
	used := map[string]string{}
	for _, use := range parsed.Use {
		target, err := joinDir(workDir, use.Path, work)
		if err != nil {
			return err
		}
		manifest := file(target, "go.mod")
		if !has(g.tree, manifest) {
			g.generate(show(target), work)
			continue
		}
		mod, err := g.parseGoMod(manifest)
		if err != nil {
			return err
		}
		if mod.Module != nil {
			used[mod.Module.Mod.Path] = target
		}
	}
	for changed := true; changed; {
		changed = false
		for modPath, target := range used {
			if !g.requires[modPath] || g.seen[file(target, "go.mod")] {
				continue
			}
			if err := g.module(target, work); err != nil {
				return err
			}
			changed = true
		}
	}
	return nil
}

// embeds scans tracked `.go` source files under dir (excluding nested modules
// and directories the go tool skips: `testdata`, `.` and `_` prefixes) for
// `//go:embed` directives and reports any embedded path or pattern that
// matches no tracked file as generated.
func (g *goResolution) embeds(dir string, nestedDirs []string) error {
	for _, entry := range registry.TaskEntriesUnder(g.tree.Entries(), dir) {
		if entry.Mode != "100644" && entry.Mode != "100755" {
			continue
		}
		if !strings.HasSuffix(entry.Path, ".go") {
			continue
		}
		if within(entry.Path, nestedDirs) {
			continue
		}
		rel := entry.Path
		if dir != "" {
			rel = strings.TrimPrefix(entry.Path, dir+"/")
		}
		if skipGoSourceDir(parentOf(rel)) {
			continue
		}
		patterns, cached := g.patterns[entry.Path]
		if !cached {
			data, err := g.tree.Read(entry.Path)
			if err != nil {
				if strings.Contains(err.Error(), "a resolver reads") {
					continue
				}
				return err
			}
			patterns = scanGoEmbeds(entry.Path, data)
			g.patterns[entry.Path] = patterns
		}
		if len(patterns) == 0 {
			continue
		}
		pkgDir := parentOf(entry.Path)
		for _, pat := range patterns {
			if err := g.recordEmbed(pkgDir, pat, entry.Path); err != nil {
				return err
			}
		}
	}
	return nil
}

// skipGoSourceDir reports whether a directory relative to a Go module root is
// skipped by the go tool (`testdata`, or a directory starting with `.` or `_`).
func skipGoSourceDir(relDir string) bool {
	if relDir == "" {
		return false
	}
	for _, seg := range strings.Split(relDir, "/") {
		if seg == "testdata" || strings.HasPrefix(seg, ".") || strings.HasPrefix(seg, "_") {
			return true
		}
	}
	return false
}

// scanGoEmbeds returns the embed patterns declared by `//go:embed` directives
// in a Go source file that imports `"embed"`. Using go/scanner avoids false
// positives inside string literals and block comments without failing on
// partial or build-tagged syntax.
func scanGoEmbeds(filename string, src []byte) []string {
	if !bytes.Contains(src, []byte("//go:embed")) || !bytes.Contains(src, []byte(`"embed"`)) {
		return nil
	}
	fset := token.NewFileSet()
	f := fset.AddFile(filename, -1, len(src))
	var s scanner.Scanner
	s.Init(f, src, nil, scanner.ScanComments)

	var (
		hasEmbedImport bool
		patterns       []string
	)
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.STRING && lit == `"embed"` {
			hasEmbedImport = true
			continue
		}
		if tok != token.COMMENT {
			continue
		}
		if !strings.HasPrefix(lit, "//go:embed") {
			continue
		}
		rest := lit[len("//go:embed"):]
		if len(rest) == 0 || (rest[0] != ' ' && rest[0] != '\t') {
			continue
		}
		patterns = append(patterns, parseGoEmbedPatterns(rest)...)
	}
	if !hasEmbedImport {
		return nil
	}
	return patterns
}

// parseGoEmbedPatterns splits the argument list of a `//go:embed` directive
// following Go's quoting rules (space/tab separated, optional double-quoted or
// backtick-quoted patterns).
func parseGoEmbedPatterns(line string) []string {
	var out []string
	s := strings.TrimRight(line, "\r\n")
	for len(s) > 0 {
		s = strings.TrimLeft(s, " \t")
		if len(s) == 0 {
			break
		}
		switch s[0] {
		case '"':
			i := 1
			for i < len(s) {
				if s[i] == '\\' && i+1 < len(s) {
					i += 2
					continue
				}
				if s[i] == '"' {
					i++
					break
				}
				i++
			}
			tok := s[:i]
			s = s[i:]
			if unq, err := strconv.Unquote(tok); err == nil && unq != "" {
				out = append(out, unq)
			}
		case '`':
			end := strings.IndexByte(s[1:], '`')
			if end < 0 {
				return out
			}
			tok := s[1 : 1+end]
			s = s[2+end:]
			if tok != "" {
				out = append(out, tok)
			}
		default:
			i := strings.IndexAny(s, " \t")
			if i < 0 {
				out = append(out, s)
				s = ""
			} else {
				out = append(out, s[:i])
				s = s[i:]
			}
		}
	}
	return out
}

// recordEmbed checks whether an embed pattern in pkgDir matches any tracked
// file in the tree and reports it as generated when it does not.
func (g *goResolution) recordEmbed(pkgDir, rawPattern, from string) error {
	pat := strings.TrimPrefix(rawPattern, "all:")
	if pat == "" || strings.HasPrefix(pat, "/") || strings.Contains(pat, `\`) {
		return nil
	}
	for _, seg := range strings.Split(pat, "/") {
		if seg == ".." {
			return nil
		}
	}
	full := path.Join(pkgDir, pat)
	if full == "." {
		full = ""
	}
	if !strings.ContainsAny(pat, "*?[") {
		if has(g.tree, full) || len(registry.TaskEntriesUnder(g.tree.Entries(), full)) > 0 {
			return nil
		}
		g.generate(show(full), from)
		return nil
	}
	prefix := literalPrefix(full)
	for _, entry := range registry.TaskEntriesUnder(g.tree.Entries(), prefix) {
		if tasks.Covers(full, entry.Path) {
			return nil
		}
	}
	gen := prefix
	if gen == "" {
		gen = pkgDir
	}
	g.generate(show(gen), from)
	return nil
}
