package tsgen

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/naming"
)

// providerRuntimeImportRE matches the HTTP runtime's /providers subpath import
// written by tsrestgen into api/*/providers.ts.
var providerRuntimeImportRE = regexp.MustCompile(`(?m)from\s+['"]([^'"]+)/providers['"]`)

// PathProvidersNeedingRuntimeLink returns the subset of dirs whose package.json
// does not declare runtimePkg in dependencies, devDependencies,
// peerDependencies, or optionalDependencies (#807).
//
// Directories are deduplicated by physical path in input order. A directory
// with no package.json or a non-JSON manifest is kept so callers preserve the
// fallback link, matching Dockerfile planning when a manifest is absent.
func PathProvidersNeedingRuntimeLink(dirs []string, runtimePkg string) ([]string, error) {
	if runtimePkg == "" {
		runtimePkg = naming.Default().HTTPRuntimeNpmPackage
	}
	seen := map[string]bool{}
	var need []string
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		phys := dir
		if abs, err := filepath.Abs(dir); err == nil {
			phys = naming.PhysicalPath(abs)
		}
		if seen[phys] {
			continue
		}
		seen[phys] = true
		declares, err := packageDeclaresDependency(dir, runtimePkg)
		if err != nil {
			return nil, err
		}
		if !declares {
			need = append(need, dir)
		}
	}
	return need, nil
}

// packageDeclaresDependency reports whether dir/package.json declares dep in
// dependencies, devDependencies, peerDependencies, or optionalDependencies.
// A missing or non-JSON package.json reports false with nil error.
func packageDeclaresDependency(dir, dep string) (bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var manifest struct {
		Dependencies         map[string]string `json:"dependencies"`
		DevDependencies      map[string]string `json:"devDependencies"`
		PeerDependencies     map[string]string `json:"peerDependencies"`
		OptionalDependencies map[string]string `json:"optionalDependencies"`
	}
	if json.Unmarshal(data, &manifest) != nil {
		return false, nil
	}
	for _, deps := range []map[string]string{
		manifest.Dependencies,
		manifest.DevDependencies,
		manifest.PeerDependencies,
		manifest.OptionalDependencies,
	} {
		if spec, ok := deps[dep]; ok && strings.TrimSpace(spec) != "" {
			return true, nil
		}
	}
	return false, nil
}

// WorkspaceHTTPRuntimePackage returns the HTTP runtime npm package name used by
// generated api/*/providers.ts files under outputRoot, falling back to
// naming.Default().HTTPRuntimeNpmPackage when none is recorded there.
func WorkspaceHTTPRuntimePackage(outputRoot string) (string, error) {
	if outputRoot != "" {
		matches, err := filepath.Glob(filepath.Join(outputRoot, "api", "*", "providers.ts"))
		if err != nil {
			return "", err
		}
		slices.Sort(matches)
		for _, file := range matches {
			data, err := os.ReadFile(file)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return "", err
			}
			for _, m := range providerRuntimeImportRE.FindAllStringSubmatch(string(data), -1) {
				if isValidNpmPackageName(m[1]) {
					return m[1], nil
				}
			}
		}
	}
	return naming.Default().HTTPRuntimeNpmPackage, nil
}

// isValidNpmPackageName reports whether pkg is a safe, bare npm package name
// (scoped "@scope/name" or unscoped "name") with no path traversal segments.
func isValidNpmPackageName(pkg string) bool {
	if pkg == "" || strings.HasPrefix(pkg, ".") || strings.HasPrefix(pkg, "/") || strings.Contains(pkg, `\`) {
		return false
	}
	parts := strings.Split(pkg, "/")
	if strings.HasPrefix(pkg, "@") {
		if len(parts) != 2 || len(parts[0]) < 2 || parts[1] == "" {
			return false
		}
	} else if len(parts) != 1 {
		return false
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// LinkWorkspaceProviderRuntime links the workspace's installed HTTP runtime
// package into node_modules of each path provider in outputRoot whose
// package.json does not declare it (#807).
//
// Call this after `bun install` in outputRoot so directory-listed providers
// outside the project resolve the exact runtime copy the workspace installed.
// Existing real files or directories at the destination are never clobbered;
// stale or broken symlinks are replaced cleanly.
func LinkWorkspaceProviderRuntime(outputRoot string) error {
	if outputRoot == "" {
		return nil
	}
	providerDirs, err := workspaceAllProviderDirs(outputRoot)
	if err != nil {
		return err
	}
	if len(providerDirs) == 0 {
		return nil
	}
	runtimePkg, err := WorkspaceHTTPRuntimePackage(outputRoot)
	if err != nil {
		return err
	}
	needLink, err := PathProvidersNeedingRuntimeLink(providerDirs, runtimePkg)
	if err != nil {
		return err
	}
	if len(needLink) == 0 {
		return nil
	}
	runtimeTarget, err := findWorkspaceRuntime(outputRoot, runtimePkg, providerDirs)
	if err != nil {
		return err
	}
	for _, pdir := range needLink {
		if err := linkProviderRuntime(pdir, runtimePkg, runtimeTarget); err != nil {
			return err
		}
	}
	return nil
}

// workspaceAllProviderDirs returns the sorted, physically deduplicated
// directories of path providers in outputRoot: those imported by generated
// api/*/providers.ts files plus any non-generated workspace members whose
// package.json declares a superschematic.provider manifest.
func workspaceAllProviderDirs(outputRoot string) ([]string, error) {
	discovered, err := WorkspaceProviderDirs(outputRoot)
	if err != nil {
		return nil, err
	}
	fromManifest, err := workspaceDeclaredProviderDirs(outputRoot)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var dirs []string
	add := func(dir string) error {
		abs, err := filepath.Abs(dir)
		if err != nil {
			return err
		}
		phys := naming.PhysicalPath(abs)
		if seen[phys] {
			return nil
		}
		seen[phys] = true
		dirs = append(dirs, abs)
		return nil
	}
	for _, dir := range discovered {
		if err := add(dir); err != nil {
			return nil, err
		}
	}
	for _, dir := range fromManifest {
		if err := add(dir); err != nil {
			return nil, err
		}
	}
	slices.Sort(dirs)
	return dirs, nil
}

// workspaceDeclaredProviderDirs returns workspace member directories listed in
// outputRoot/package.json (outside generated package directories) whose
// package.json declares a superschematic.provider object.
func workspaceDeclaredProviderDirs(outputRoot string) ([]string, error) {
	members, err := workspaceMemberDirs(outputRoot, true)
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, dir := range members {
		ok, err := packageDeclaresProvider(dir)
		if err != nil {
			return nil, err
		}
		if ok {
			dirs = append(dirs, dir)
		}
	}
	return dirs, nil
}

// workspaceMemberDirs returns the sorted, physically deduplicated member
// directories matching outputRoot/package.json's workspaces patterns, honoring
// `!` exclusions. When skipGenerated is true, standard generated package globs
// under outputRoot are skipped.
func workspaceMemberDirs(outputRoot string, skipGenerated bool) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(outputRoot, "package.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var manifest struct {
		Workspaces []string `json:"workspaces"`
	}
	if json.Unmarshal(data, &manifest) != nil {
		return nil, nil
	}
	excluded := map[string]bool{}
	for _, pattern := range manifest.Workspaces {
		if member, ok := strings.CutPrefix(pattern, LeftOutPattern); ok {
			excluded[path.Clean(member)] = true
		}
	}
	seen := map[string]bool{}
	var dirs []string
	for _, pattern := range manifest.Workspaces {
		if strings.HasPrefix(pattern, LeftOutPattern) {
			continue
		}
		if skipGenerated && (slices.Contains(workspacePackagePatterns, pattern) || pattern == UIPackagePattern || pattern == StandalonePackagePattern || pattern == MirrorRoot+"/*") {
			continue
		}
		matches, err := filepath.Glob(filepath.Join(outputRoot, filepath.FromSlash(pattern), "package.json"))
		if err != nil {
			return nil, err
		}
		for _, m := range matches {
			dir := filepath.Dir(m)
			if rel, err := naming.PhysicalRelPath(outputRoot, dir); err == nil && excluded[path.Clean(rel)] {
				continue
			}
			abs, err := filepath.Abs(dir)
			if err != nil {
				return nil, err
			}
			phys := naming.PhysicalPath(abs)
			if seen[phys] {
				continue
			}
			seen[phys] = true
			dirs = append(dirs, abs)
		}
	}
	slices.Sort(dirs)
	return dirs, nil
}

// packageDeclaresProvider reports whether dir/package.json contains a non-null
// superschematic.provider declaration.
func packageDeclaresProvider(dir string) (bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var manifest struct {
		Superschematic *struct {
			Provider json.RawMessage `json:"provider"`
		} `json:"superschematic"`
	}
	if json.Unmarshal(data, &manifest) != nil || manifest.Superschematic == nil {
		return false, nil
	}
	raw := strings.TrimSpace(string(manifest.Superschematic.Provider))
	return raw != "" && raw != "null", nil
}

// findWorkspaceRuntime locates the workspace's installed copy of runtimePkg
// under outputRoot (resolved through symlinks), skipping providerDirs so a
// stale symlink inside a provider package is never picked up as the source.
func findWorkspaceRuntime(outputRoot, runtimePkg string, providerDirs []string) (string, error) {
	if !isValidNpmPackageName(runtimePkg) {
		return "", fmt.Errorf("invalid HTTP runtime package name %q", runtimePkg)
	}
	pkgRel := filepath.FromSlash(runtimePkg)
	check := func(candidate string) (string, bool) {
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			return "", false
		}
		info, err := os.Stat(resolved)
		if err != nil || !info.IsDir() {
			return "", false
		}
		return resolved, true
	}
	if resolved, ok := check(filepath.Join(outputRoot, "node_modules", pkgRel)); ok {
		return resolved, nil
	}
	globs := []string{
		filepath.Join(outputRoot, "server", "*", "*", "node_modules", pkgRel),
		filepath.Join(outputRoot, "api", "*", "node_modules", pkgRel),
		filepath.Join(outputRoot, "types", "typescript", "*", "node_modules", pkgRel),
		filepath.Join(outputRoot, MirrorRoot, "*", "node_modules", pkgRel),
	}
	for _, pattern := range globs {
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return "", err
		}
		slices.Sort(matches)
		for _, m := range matches {
			if resolved, ok := check(m); ok {
				return resolved, nil
			}
		}
	}
	providerSet := map[string]bool{}
	for _, dir := range providerDirs {
		if abs, err := filepath.Abs(dir); err == nil {
			providerSet[naming.PhysicalPath(abs)] = true
		}
	}
	members, err := workspaceMemberDirs(outputRoot, true)
	if err != nil {
		return "", err
	}
	for _, dir := range members {
		if providerSet[naming.PhysicalPath(dir)] {
			continue
		}
		if resolved, ok := check(filepath.Join(dir, "node_modules", pkgRel)); ok {
			return resolved, nil
		}
	}
	return "", fmt.Errorf("installed %s not found in Bun workspace at %s", runtimePkg, outputRoot)
}

// linkProviderRuntime links runtimeTarget into providerDir/node_modules/<runtimePkg>.
// A real directory or file already at the destination is left untouched; an
// existing symlink is replaced if it is broken or points elsewhere.
func linkProviderRuntime(providerDir, runtimePkg, runtimeTarget string) error {
	dest := filepath.Join(providerDir, "node_modules", filepath.FromSlash(runtimePkg))
	targetPhys := naming.PhysicalPath(runtimeTarget)
	info, err := os.Lstat(dest)
	if err == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			return nil
		}
		if resolved, err := filepath.EvalSymlinks(dest); err == nil && naming.PhysicalPath(resolved) == targetPhys {
			return nil
		}
		if err := os.Remove(dest); err != nil {
			return fmt.Errorf("replace stale link %s: %w", dest, err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("stat %s: %w", dest, err)
	}
	scopeDir := filepath.Dir(dest)
	if err := os.MkdirAll(scopeDir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", scopeDir, err)
	}
	linkTarget := targetPhys
	if rel, err := filepath.Rel(naming.PhysicalPath(scopeDir), targetPhys); err == nil {
		linkTarget = rel
	}
	if err := os.Symlink(linkTarget, dest); err != nil {
		return fmt.Errorf("link %s -> %s: %w", dest, linkTarget, err)
	}
	return nil
}
