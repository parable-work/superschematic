package tasks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/loader/tsreader"
	"github.com/parable-work/superschematic/registry"
)

func testRoot(dir string) string {
	if dir == "." {
		return ""
	}
	return dir
}

// Start at tests so aliases and relative imports can lead outside the
// package. Reuse the same ESM and path resolution as schema planning.
func (g *testGraph) vitest(tree registry.TaskTree, s TestScope, generated testOutputs) error {
	if s.Tests != nil {
		for _, f := range s.Tests {
			if _, ok := tree.Entry(f); ok {
				g.units[f] = true
			}
		}
	} else {
		for _, e := range registry.TaskEntriesUnder(tree.Entries(), testRoot(s.Dir)) {
			if isJSTestFile(e.Path) {
				g.units[e.Path] = true
			}
		}
	}
	var rules []tsconfigPathRule
	if cfg, ok := tree.Entry(path.Join(s.Dir, "tsconfig.json")); ok {
		data, readErr := tree.Read(cfg.Path)
		extends, parsed, err := decodeTSConfig(cfg.Path, data)
		// Treat an unreadable alias map as unknown, even if another
		// reader already refers to the same input by a relative path.
		if readErr != nil || err != nil || len(extends) > 0 || (cfg.Mode != ModeFile && cfg.Mode != ModeExecutable) {
			g.fallback = "unresolved " + cfg.Path
			return nil
		}
		rules = parsed
	}
	idx := buildRootFileIndex("", "", tree.Entries())
	queue := slices.Sorted(maps.Keys(g.units))
	seen := maps.Clone(g.units)
	for i := 0; i < len(queue); i++ {
		file := queue[i]
		e, _ := tree.Entry(file)
		if e.Mode != ModeFile && e.Mode != ModeExecutable {
			g.gaps[file] = "non-regular module"
			continue
		}
		data, err := tree.Read(file)
		if err != nil {
			return err
		}
		src := stripJSComments(data)
		tokens, refs := tokenizeJS(src)
		pattern, unknown := vitestLoads(file, data, src, tokens)
		if pattern != "" && !g.readAssetGlob(tree, file, pattern, generated, s.Inputs) {
			unknown = true
		}
		if unknown {
			g.gaps[file] = "computed import"
		}
		specs, _ := extractJSRefTokens(tokens, refs)
		types := vitestTypeImports(file, tokens, refs)
		for _, spec := range specs {
			// Vite can import the contents of a tracked file as text.
			typeOnly := types[spec]
			spec = strings.TrimSuffix(spec, "?raw")
			var targets []string
			if strings.HasPrefix(spec, ".") {
				targets = append(targets, path.Join(parentDir(file), spec))
			} else {
				for _, rule := range rules {
					targets = append(targets, matchTSConfigPathRule(rule, spec)...)
				}
			}
			for _, target := range targets {
				hits := idx.vitestTargets(target)
				if edge, ok := generated.resolve(target, false); ok && !typeOnly {
					if len(targets) == 1 && len(hits) == 0 {
						g.readGenerated(file, edge)
						continue
					}
					if g.gaps[file] == "" {
						g.gaps[file] = "ambiguous generated import " + spec
					}
				}
				if len(hits) == 0 && !typeOnly && g.gaps[file] == "" && (strings.HasPrefix(spec, ".") || s.Dir == "." || strings.HasPrefix(target, s.Dir+"/")) {
					g.gaps[file] = "unresolved import " + spec
				}
				for _, hit := range hits {
					g.reads[file] = append(g.reads[file], hit.Path)
					if !seen[hit.Path] && isJSSourceFile(hit.Path) {
						queue = append(queue, hit.Path)
						seen[hit.Path] = true
					}
				}
			}
		}
	}
	return nil
}

// Vitest can load a runtime module where the schema scanner resolves a
// declaration. Keep all plausible source, declaration and index siblings
// without changing the scanner's first-match cache.
func (idx *nonServiceIndex) vitestTargets(target string) []registry.TaskTreeEntry {
	hits := idx.resolvePathTarget(target)
	stems := []string{target, path.Join(target, "index")}
	if isJSSourceFile(target) {
		stem := strings.TrimSuffix(target, path.Ext(target))
		stems = []string{strings.TrimSuffix(stem, ".d")}
	}
	out := slices.Clip(hits)
	for _, stem := range stems {
		for _, ext := range []string{".ts", ".tsx", ".mts", ".cts", ".d.ts", ".d.mts", ".d.cts", ".js", ".jsx", ".mjs", ".cjs"} {
			if entry, ok := idx.byPath[stem+ext]; ok && !slices.Contains(hits, entry) {
				out = append(out, entry)
			}
		}
	}
	return out
}

// TypeScript erases import type { ... } and export type { ... }. Keep
// edges to tracked declarations, but a missing declaration alone is not
// a missing runtime read. Check the remaining tokens for a second, live
// import of the same specifier.
func vitestTypeImports(file string, tokens []jsToken, refs []string) map[string]bool {
	switch path.Ext(file) {
	case ".ts", ".tsx", ".mts", ".cts":
	default:
		return nil
	}
	var runtime []jsToken
	var types map[string]bool
	start := 0
	for i := 0; i+2 < len(tokens); i++ {
		t := tokens[i]
		if t.kind != jsTokIdent || (t.val != "import" && t.val != "export") ||
			tokens[i+1].kind != jsTokIdent || tokens[i+1].val != "type" || tokens[i+2].val != "{" {
			continue
		}
		spec, end := scanExportFrom(tokens, i+1)
		if spec == "" {
			continue
		}
		if types == nil {
			types = map[string]bool{}
		}
		types[spec] = true
		runtime = append(runtime, tokens[start:i]...)
		start = end + 1
		i = end
	}
	if types != nil {
		live, _ := extractJSRefTokens(append(runtime, tokens[start:]...), refs)
		for _, spec := range live {
			delete(types, spec)
		}
	}
	return types
}

// Follow both tracked assets and restored files. A tracked match alone
// cannot explain the generated part of a mixed directory.
func (g *testGraph) readAssetGlob(tree registry.TaskTree, file, pattern string, generated testOutputs, inputs []string) bool {
	target := path.Join(parentDir(file), pattern)
	if !fs.ValidPath(target) {
		return false
	}
	files := match(tree, target)
	g.reads[file] = append(g.reads[file], files...)
	if edge, ok := generated.resolve(target, true); ok {
		g.readGenerated(file, edge)
		for _, input := range inputs {
			if matched, _ := path.Match(target, input); matched {
				g.reads[file] = append(g.reads[file], input)
			}
		}
		return true
	}
	for _, src := range generated {
		for _, output := range src.output.Paths {
			if MayWriteUnder(output, path.Dir(target)) {
				return false
			}
		}
	}
	return len(files) > 0
}

// A single relative asset glob with literal options can only read the
// matched files as text or URLs. Leave multiple globs, custom bases,
// custom queries and arbitrary expressions uncertain.
var vitestAssetGlob = regexp.MustCompile(`import\.meta\.glob(?:<string>)?\(\s*["']((?:\./|(?:\.\./)+)(?:[\w-]+/)*\*(?:\.[\w-]+)?)["']\s*,\s*\{\s*` +
	`(?:eager\s*:\s*(?:true|false)\s*,\s*)?query\s*:\s*["']\?(?:raw|url(?:&no-inline)?)["']\s*` +
	`(?:,\s*import\s*:\s*["']default["']\s*)?(?:,\s*eager\s*:\s*(?:true|false)\s*)?,?\s*\}\s*\)`)

func vitestLoads(file string, data, src []byte, tokens []jsToken) (string, bool) {
	// The shared lexer drops the # in private method names. Distinguish
	// #import from the loader for this check only. Module specifiers
	// still come from the original tokens.
	if bytes.Contains(src, []byte("#import")) {
		tokens, _ = tokenizeJS(bytes.ReplaceAll(src, []byte("#import"), []byte("_import")))
	}
	var pattern string
	var members bool
	for i, t := range tokens {
		if t.kind != jsTokIdent || (t.val != "import" && t.val != "require") || i+2 >= len(tokens) {
			continue
		}
		if i > 0 && tokens[i-1].val == "." {
			continue
		}
		if tokens[i+1].val == "(" {
			if tokens[i+2].kind != jsTokString || i+3 >= len(tokens) || tokens[i+3].val != ")" {
				if t.val == "require" && (members || tsreader.OnlyRequireMembers(file, string(data))) {
					members = true
					continue
				}
				return "", true
			}
		}
		if t.val == "import" && tokens[i+1].val == "." && tokens[i+2].val == "meta" && i+4 < len(tokens) && strings.HasPrefix(tokens[i+4].val, "glob") {
			m := vitestAssetGlob.FindSubmatch(src)
			if m == nil || bytes.Count(src, []byte("glob")) != 1 {
				return "", true
			}
			pattern = string(m[1])
		}
	}
	return pattern, false
}

// Include all build tags and both regular and external test packages.
// Follow imports only within this module. Inputs outside its graph cause
// a full recommendation.
func (g *testGraph) goPackages(tree registry.TaskTree, dir string) error {
	manifest := path.Join(dir, "go.mod")
	data, err := tree.Read(manifest)
	if err != nil {
		return err
	}
	module := ""
	for line := range strings.SplitSeq(string(data), "\n") {
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "module" {
			module = strings.Trim(fields[1], `"`)
			break
		}
	}
	if module == "" {
		return fmt.Errorf("missing module in %s", manifest)
	}
	for _, e := range registry.TaskEntriesUnder(tree.Entries(), testRoot(dir)) {
		if path.Ext(e.Path) != ".go" || excludeGoSource(tree, e.Path, dir) {
			continue
		}
		pkg := path.Dir(e.Path)
		if strings.HasSuffix(e.Path, "_test.go") {
			g.units[pkg] = true
		} else {
			// An import reads the package's regular files only. Keep
			// its tests on the test root, separate from this directory.
			g.reads[pkg+"/"] = append(g.reads[pkg+"/"], e.Path)
		}
		g.reads[pkg] = append(g.reads[pkg], e.Path)
		src, err := tree.Read(e.Path)
		if err != nil {
			return err
		}
		f, err := parser.ParseFile(token.NewFileSet(), e.Path, src, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, spec := range f.Imports {
			name, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			if name == module || strings.HasPrefix(name, module+"/") {
				g.reads[e.Path] = append(g.reads[e.Path], path.Join(dir, strings.TrimPrefix(name, module))+"/")
			}
		}
	}
	return nil
}

func excludeGoSource(tree registry.TaskTree, file, dir string) bool {
	for p := file; p != dir && p != "."; p = path.Dir(p) {
		name := path.Base(p)
		if name == "vendor" || name == "testdata" || strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") {
			return true
		}
		if _, nested := tree.Entry(path.Join(p, "go.mod")); nested {
			return true
		}
	}
	return false
}

// Use the planner's own Cargo workspace and path dependency rules. Each
// crate stays indivisible, including integration tests and build scripts.
func (g *testGraph) crates(tree registry.TaskTree, reg *registry.Registry, dir string) error {
	resolver, ok := reg.TaskResolver("rust-crate")
	if !ok || resolver.Units == nil {
		return fmt.Errorf("rust needs the rust-crate task resolver")
	}
	spec, err := json.Marshal(map[string]string{"dir": dir})
	if err != nil {
		return err
	}
	units, err := resolver.Units(registry.TaskUnitsRequest{Tree: tree, Family: "test-impact", Spec: spec})
	if err != nil {
		return err
	}
	resolve := resolver.Resolve
	if resolver.ForPlan != nil {
		resolve = resolver.ForPlan()
	}
	for _, u := range units {
		id := showDir(u.Dir)
		g.units[id] = true
		result, err := resolve(registry.TaskResolveRequest{Tree: tree, Task: id, Spec: u.Spec})
		if err != nil {
			return err
		}
		g.reads[id] = result.Paths
	}
	return nil
}
