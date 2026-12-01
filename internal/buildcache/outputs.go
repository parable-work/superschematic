package buildcache

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ServiceOutputsDir is the directory under an output root that records the
// service-scoped output directories each service's last build wrote. On the
// next build of that service, any recorded directory its config no longer
// produces is removed before generation runs; unowned directories with no
// record are left untouched so schemadeps still refuses them.
const ServiceOutputsDir = ".build-outputs"

type serviceOutputsRecord struct {
	Outputs []string `json:"outputs"`
}

func serviceOutputsPath(outputRoot, name string) string {
	return filepath.Join(outputRoot, ServiceOutputsDir, name+".json")
}

func isSafeServiceName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	return !strings.ContainsAny(name, `/\`)
}

// isSafeOutputRel reports whether rel is a clean slash-separated path strictly
// inside the output root and outside its dot-prefixed metadata entries.
func isSafeOutputRel(rel string) bool {
	if rel == "" || strings.Contains(rel, `\`) {
		return false
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if filepath.IsAbs(clean) || filepath.VolumeName(clean) != "" {
		return false
	}
	slash := filepath.ToSlash(clean)
	if slash == "." || slash == ".." || strings.HasPrefix(slash, "../") {
		return false
	}
	if strings.HasPrefix(slash, ".") {
		return false
	}
	for _, part := range strings.Split(slash, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func normalizeOutputRels(outputRoot string, dirs []string) ([]string, error) {
	if len(dirs) == 0 {
		return nil, nil
	}
	absRoot, err := filepath.Abs(outputRoot)
	if err != nil {
		return nil, fmt.Errorf("resolving output root: %w", err)
	}
	realRoot, _ := filepath.EvalSymlinks(absRoot)

	var rels []string
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		absDir, err := filepath.Abs(dir)
		if err != nil {
			return nil, fmt.Errorf("resolving output directory %s: %w", dir, err)
		}
		rel, err := filepath.Rel(absRoot, absDir)
		slash := ""
		if err == nil {
			cand := filepath.ToSlash(filepath.Clean(rel))
			if isSafeOutputRel(cand) {
				slash = cand
			}
		}
		if slash == "" && realRoot != "" {
			if realDir, rerr := filepath.EvalSymlinks(absDir); rerr == nil {
				if rrel, rerr := filepath.Rel(realRoot, realDir); rerr == nil {
					cand := filepath.ToSlash(filepath.Clean(rrel))
					if isSafeOutputRel(cand) {
						slash = cand
					}
				}
			}
		}
		if slash != "" {
			rels = append(rels, slash)
		}
	}
	return sortedUnique(rels), nil
}

// ReadServiceOutputs returns the sorted output directories (relative to
// outputRoot, in slash form) recorded by the service's last build, or nil when
// no record exists.
func ReadServiceOutputs(outputRoot, name string) ([]string, error) {
	if !isSafeServiceName(name) {
		return nil, fmt.Errorf("invalid service name %q", name)
	}
	data, err := os.ReadFile(serviceOutputsPath(outputRoot, name))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var rec serviceOutputsRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, fmt.Errorf("parsing recorded outputs for %s: %w", name, err)
	}
	rels := make([]string, 0, len(rec.Outputs))
	for _, raw := range rec.Outputs {
		if !isSafeOutputRel(raw) {
			return nil, fmt.Errorf("invalid recorded output directory %q for %s", raw, name)
		}
		rels = append(rels, filepath.ToSlash(filepath.Clean(filepath.FromSlash(raw))))
	}
	return sortedUnique(rels), nil
}

// WriteServiceOutputs records the service's expected output directories under
// outputRoot/.build-outputs/<name>.json. When currentDirs contains no
// directories under outputRoot, any existing record is removed.
func WriteServiceOutputs(outputRoot, name string, currentDirs []string) error {
	if !isSafeServiceName(name) {
		return fmt.Errorf("invalid service name %q", name)
	}
	rels, err := normalizeOutputRels(outputRoot, currentDirs)
	if err != nil {
		return err
	}
	path := serviceOutputsPath(outputRoot, name)
	if len(rels) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("removing empty output record for %s: %w", name, err)
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(serviceOutputsRecord{Outputs: rels}, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomicNamed(path, append(data, '\n'), 0o644)
}

// PruneStaleOutputs removes any output directory recorded by name's last build
// under outputRoot that currentDirs no longer includes. Only directories
// strictly inside outputRoot are eligible for removal; any recorded path that
// escapes outputRoot returns an error. It returns the sorted relative paths
// that existed on disk and were removed.
func PruneStaleOutputs(outputRoot, name string, currentDirs []string) ([]string, error) {
	prev, err := ReadServiceOutputs(outputRoot, name)
	if err != nil {
		return nil, err
	}
	if len(prev) == 0 {
		return nil, nil
	}
	currentRels, err := normalizeOutputRels(outputRoot, currentDirs)
	if err != nil {
		return nil, err
	}
	currentSet := make(map[string]bool, len(currentRels))
	for _, rel := range currentRels {
		currentSet[rel] = true
	}

	absRoot, err := filepath.Abs(outputRoot)
	if err != nil {
		return nil, fmt.Errorf("resolving output root: %w", err)
	}
	if _, err := os.Stat(absRoot); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, fmt.Errorf("resolving output root symlinks: %w", err)
	}

	var removed []string
	for _, rel := range prev {
		if currentSet[rel] || isAncestorOfAny(rel, currentRels) {
			continue
		}
		pruned, err := removeOutputRel(absRoot, realRoot, rel)
		if err != nil {
			return removed, fmt.Errorf("pruning %s for %s: %w", rel, name, err)
		}
		if pruned {
			removed = append(removed, rel)
		}
	}
	return removed, nil
}

func isAncestorOfAny(candidate string, rels []string) bool {
	prefix := candidate + "/"
	for _, rel := range rels {
		if strings.HasPrefix(rel, prefix) {
			return true
		}
	}
	return false
}

// removeOutputRel safely removes rel under absRoot, verifying that no ancestor
// symlink traverses outside realRoot and that the target itself stays strictly
// inside realRoot. It returns true when a path existed and was removed.
func removeOutputRel(absRoot, realRoot, rel string) (bool, error) {
	if !isSafeOutputRel(rel) {
		return false, fmt.Errorf("path %q escapes output root", rel)
	}
	parts := strings.Split(rel, "/")
	cur := absRoot
	for _, part := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			return false, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			realCur, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return false, fmt.Errorf("resolving symlink %s: %w", cur, err)
			}
			if !within(realCur, realRoot) {
				return false, fmt.Errorf("symlink %s escapes output root", cur)
			}
			continue
		}
		if !info.IsDir() {
			return false, nil
		}
	}

	target := filepath.Join(absRoot, filepath.FromSlash(rel))
	info, err := os.Lstat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if err := os.Remove(target); err != nil {
			return false, err
		}
		return true, nil
	}
	realTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		return false, err
	}
	if realTarget == realRoot || !within(realTarget, realRoot) {
		return false, fmt.Errorf("target %s escapes output root", target)
	}
	if err := os.RemoveAll(target); err != nil {
		return false, err
	}
	return true, nil
}

func writeFileAtomicNamed(dest string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dest)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(dest)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		return err
	}
	cleanup = false
	return nil
}
