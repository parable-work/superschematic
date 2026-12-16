package tasks

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/parable-work/superschematic/registry"
)

// isRootWorkspaceConfig reports whether entryPath is a direct child of rootDir
// that holds workspace-wide configuration read by schema builds: package
// manifests, lockfiles, and root TypeScript configuration files.
func isRootWorkspaceConfig(rootDir, entryPath string) bool {
	if parentDir(entryPath) != rootDir {
		return false
	}
	base := path.Base(entryPath)
	switch base {
	case "package.json",
		"bun.lock",
		"bun.lockb",
		"pnpm-lock.yaml",
		"pnpm-workspace.yaml",
		"package-lock.json",
		"yarn.lock",
		".npmrc",
		"tsconfig.json":
		return true
	}
	return strings.HasPrefix(base, "tsconfig.") && strings.HasSuffix(base, ".json")
}

func parentDir(p string) string {
	dir := path.Dir(p)
	if dir == "." {
		return ""
	}
	return dir
}

type tsconfigPathRule struct {
	baseDir string
	pattern string
	targets []string
}

type nonServiceIndex struct {
	targets     map[string][]registry.TaskTreeEntry
	rootDir     string
	servicesDir string
	entries     []registry.TaskTreeEntry
	byPath      map[string]registry.TaskTreeEntry
	byDir       map[string][]registry.TaskTreeEntry
	pkgDirs     []string
	pkgNames    map[string][]string // pkgDir -> [pkgName]
}

// buildRootFileIndex builds a path/directory lookup index over all non-skipped
// tracked files under rootDir (both service and non-service files) without
// reading file contents. servicesDir is excluded from directory-level wildcard
// resolution so a bare ".." from a service directory never sweeps every
// service under services/.
func buildRootFileIndex(rootDir, servicesDir string, entries []registry.TaskTreeEntry) *nonServiceIndex {
	idx := &nonServiceIndex{
		targets:     map[string][]registry.TaskTreeEntry{},
		rootDir:     rootDir,
		servicesDir: servicesDir,
		entries:     entries,
		byPath:      make(map[string]registry.TaskTreeEntry, len(entries)),
		byDir:       map[string][]registry.TaskTreeEntry{},
	}
	for _, entry := range entries {
		idx.byPath[entry.Path] = entry
		dir := parentDir(entry.Path)
		for {
			idx.byDir[dir] = append(idx.byDir[dir], entry)
			if dir == rootDir || dir == "" {
				break
			}
			dir = parentDir(dir)
		}
	}
	return idx
}

func buildNonServiceIndex(tree registry.TaskTree, rootDir string, entries []registry.TaskTreeEntry) (*nonServiceIndex, error) {
	idx := buildRootFileIndex(rootDir, "", entries)
	idx.pkgNames = map[string][]string{}
	for _, entry := range entries {
		if path.Base(entry.Path) == "package.json" && (entry.Mode == ModeFile || entry.Mode == ModeExecutable) {
			data, err := tree.Read(entry.Path)
			var tooLarge *TooLargeError
			if errors.As(err, &tooLarge) {
				continue
			}
			if err != nil {
				return nil, err
			}
			var pkg struct {
				Name string `json:"name"`
			}
			if err := json.Unmarshal(data, &pkg); err == nil && pkg.Name != "" {
				pkgDir := parentDir(entry.Path)
				if _, exists := idx.pkgNames[pkgDir]; !exists {
					idx.pkgDirs = append(idx.pkgDirs, pkgDir)
				}
				idx.pkgNames[pkgDir] = append(idx.pkgNames[pkgDir], pkg.Name)
			}
		}
	}
	sort.Strings(idx.pkgDirs)
	return idx, nil
}

// resolvePathTarget maps a repository-relative candidate path (from a relative
// import or tsconfig path target) to the tracked files it names.
func (idx *nonServiceIndex) resolvePathTarget(candidate string) []registry.TaskTreeEntry {
	// Different service traversals resolve the same relative imports. Cache
	// both hits and misses in this index, bounded by the size of its tree.
	if hits, ok := idx.targets[candidate]; ok {
		return hits
	}
	hits := idx.lookupPathTarget(candidate)
	if len(idx.targets) < len(idx.entries) {
		idx.targets[candidate] = hits
	}
	return hits
}

func (idx *nonServiceIndex) lookupPathTarget(candidate string) []registry.TaskTreeEntry {
	candidate = strings.TrimSuffix(path.Clean(candidate), "/")
	if candidate == "." || candidate == ".." || strings.HasPrefix(candidate, "../") {
		return nil
	}
	// Never sweep the entire schemas root or services/ directory when a
	// relative reference walks up to rootDir or servicesDir (for example
	// "../.."). Root workspace configs are already handled separately by
	// isRootWorkspaceConfig.
	if candidate == idx.rootDir || (idx.servicesDir != "" && candidate == idx.servicesDir) {
		return nil
	}
	if idx.rootDir != "" && !strings.HasPrefix(candidate, idx.rootDir+"/") {
		return nil
	}
	if entry, ok := idx.byPath[candidate]; ok {
		return []registry.TaskTreeEntry{entry}
	}
	// ESM TypeScript imports often use .js/.mjs/.cjs extensions for .ts sources.
	for _, swap := range [][2]string{
		{".js", ".ts"},
		{".js", ".tsx"},
		{".jsx", ".tsx"},
		{".mjs", ".mts"},
		{".cjs", ".cts"},
	} {
		if strings.HasSuffix(candidate, swap[0]) {
			alt := strings.TrimSuffix(candidate, swap[0]) + swap[1]
			if entry, ok := idx.byPath[alt]; ok {
				return []registry.TaskTreeEntry{entry}
			}
		}
	}
	for _, ext := range []string{
		".ts", ".tsx", ".mts", ".cts", ".d.ts",
		".js", ".jsx", ".mjs", ".cjs",
		".json", ".yaml", ".yml", ".toml",
	} {
		if entry, ok := idx.byPath[candidate+ext]; ok {
			return []registry.TaskTreeEntry{entry}
		}
	}
	for _, indexName := range []string{
		"index.ts", "index.tsx", "index.mts", "index.cts", "index.d.ts",
		"index.js", "index.jsx", "index.mjs", "index.cjs",
	} {
		if entry, ok := idx.byPath[path.Join(candidate, indexName)]; ok {
			return []registry.TaskTreeEntry{entry}
		}
	}
	if files := idx.byDir[candidate]; len(files) > 0 {
		return files
	}
	return nil
}

// parseTSConfig reads extends targets and compilerOptions.paths from a
// tsconfig*.json file after comment stripping.
func parseTSConfig(tree registry.TaskTree, entry registry.TaskTreeEntry) (extends []string, rules []tsconfigPathRule, oversized bool, err error) {
	if entry.Mode != ModeFile && entry.Mode != ModeExecutable {
		return nil, nil, false, nil
	}
	data, err := tree.Read(entry.Path)
	var tooLarge *TooLargeError
	if errors.As(err, &tooLarge) {
		return nil, nil, true, nil
	}
	if err != nil {
		return nil, nil, false, err
	}
	// Schema scans retain their fallback to relative path references
	// even when this config cannot be decoded.
	extends, rules, _ = decodeTSConfig(entry.Path, data)
	return extends, rules, false, nil
}

func decodeTSConfig(file string, data []byte) (extends []string, rules []tsconfigPathRule, err error) {
	stripped := stripComments(file, data)
	var cfg struct {
		Extends         json.RawMessage `json:"extends"`
		CompilerOptions struct {
			BaseURL string              `json:"baseUrl"`
			Paths   map[string][]string `json:"paths"`
		} `json:"compilerOptions"`
	}
	if err := json.Unmarshal(stripped, &cfg); err != nil {
		return nil, nil, err
	}
	if len(cfg.Extends) > 0 {
		var single string
		var list []string
		if json.Unmarshal(cfg.Extends, &single) == nil && single != "" {
			extends = append(extends, single)
		} else if json.Unmarshal(cfg.Extends, &list) == nil {
			extends = append(extends, list...)
		}
	}
	baseDir := parentDir(file)
	if cfg.CompilerOptions.BaseURL != "" {
		baseDir = path.Join(baseDir, cfg.CompilerOptions.BaseURL)
	}
	patterns := slices.Sorted(maps.Keys(cfg.CompilerOptions.Paths))
	for _, pattern := range patterns {
		rules = append(rules, tsconfigPathRule{
			baseDir: baseDir,
			pattern: pattern,
			targets: cfg.CompilerOptions.Paths[pattern],
		})
	}
	return extends, rules, nil
}

func isTSConfig(filePath string) bool {
	base := path.Base(filePath)
	return base == "tsconfig.json" || (strings.HasPrefix(base, "tsconfig.") && strings.HasSuffix(base, ".json"))
}

// collectNonServiceRefs scans files for relative path references, tsconfig path
// aliases, and non-service package names pointing to files in idx.
func collectNonServiceRefs(
	tree registry.TaskTree,
	files []registry.TaskTreeEntry,
	idx *nonServiceIndex,
	pathRules []tsconfigPathRule,
) (matched []registry.TaskTreeEntry, oversized bool, err error) {
	if len(idx.entries) == 0 {
		return nil, false, nil
	}
	seen := map[string]bool{}
	addEntry := func(e registry.TaskTreeEntry) {
		if !seen[e.Path] {
			seen[e.Path] = true
			matched = append(matched, e)
		}
	}
	for _, entry := range files {
		if entry.Mode != ModeFile && entry.Mode != ModeExecutable {
			continue
		}
		if isMarkdown(entry.Path) {
			continue
		}
		data, err := tree.Read(entry.Path)
		var tooLarge *TooLargeError
		if errors.As(err, &tooLarge) {
			return idx.entries, true, nil
		}
		if err != nil {
			return nil, false, err
		}
		if bytes.IndexByte(data, 0) >= 0 {
			continue
		}
		cleaned := stripComments(entry.Path, data)
		dir := parentDir(entry.Path)
		tokens := extractPathTokens(entry.Path, cleaned)
		for _, tok := range tokens {
			if strings.HasPrefix(tok, "./") || strings.HasPrefix(tok, "../") {
				resolved := path.Join(dir, tok)
				for _, hit := range idx.resolvePathTarget(resolved) {
					addEntry(hit)
				}
				continue
			}
			for _, rule := range pathRules {
				for _, target := range matchTSConfigPathRule(rule, tok) {
					for _, hit := range idx.resolvePathTarget(target) {
						addEntry(hit)
					}
				}
			}
		}
		for _, pkgDir := range idx.pkgDirs {
			for _, pkgName := range idx.pkgNames[pkgDir] {
				if holdsName(cleaned, pkgName) {
					for _, hit := range idx.byDir[pkgDir] {
						addEntry(hit)
					}
					break
				}
			}
		}
	}
	return matched, false, nil
}

func matchTSConfigPathRule(rule tsconfigPathRule, spec string) []string {
	var out []string
	if star := strings.IndexByte(rule.pattern, '*'); star >= 0 {
		prefix := rule.pattern[:star]
		suffix := rule.pattern[star+1:]
		if !strings.HasPrefix(spec, prefix) || !strings.HasSuffix(spec, suffix) || len(spec) < len(prefix)+len(suffix) {
			return nil
		}
		captured := spec[len(prefix) : len(spec)-len(suffix)]
		for _, target := range rule.targets {
			replaced := strings.Replace(target, "*", captured, 1)
			out = append(out, path.Join(rule.baseDir, replaced))
		}
		return out
	}
	if spec != rule.pattern {
		return nil
	}
	for _, target := range rule.targets {
		out = append(out, path.Join(rule.baseDir, target))
	}
	return out
}

// extractPathTokens extracts string literals (and unquoted relative path values
// in YAML) from comment-stripped source text.
func extractPathTokens(filePath string, data []byte) []string {
	var out []string
	seen := map[string]bool{}
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || len(s) > 512 || strings.ContainsAny(s, "\r\n\t ") {
			return
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for i := 0; i < len(data); i++ {
		q := data[i]
		if q != '"' && q != '\'' && q != '`' {
			continue
		}
		start := i + 1
		i++
		for i < len(data) && data[i] != q {
			if data[i] == '\\' && i+1 < len(data) {
				i += 2
				continue
			}
			if data[i] == '\n' && q != '`' {
				break
			}
			i++
		}
		if i < len(data) && data[i] == q {
			add(string(data[start:i]))
		}
	}
	ext := strings.ToLower(path.Ext(filePath))
	if ext == ".yaml" || ext == ".yml" {
		for _, field := range strings.Fields(string(data)) {
			trimmed := strings.Trim(field, `"'[],{}`)
			if strings.HasPrefix(trimmed, "./") || strings.HasPrefix(trimmed, "../") {
				add(trimmed)
			}
		}
	}
	return out
}
