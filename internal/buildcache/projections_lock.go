package buildcache

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ProjectionsLockFile matches generator.ProjectionsLockFile: the record
// beside a DB service's schema config that holds each built projection
// migration stamp (D102). A build writes it inside the service directory,
// outside the output directories under dist, so a cache entry carries it
// alongside the entry's outputs and depfiles.
const ProjectionsLockFile = "projections.lock"

type manifestFile struct {
	Rel    string `json:"rel"`
	SHA256 string `json:"sha256"`
}

type stagedProjectionsLock struct {
	dest string
	data []byte
}

func entryProjectionsLockPath(entry string) string {
	return filepath.Join(entry, ProjectionsLockFile)
}

// isSafeProjectionsLockRel reports whether rel is a clean repo-relative
// slash path pointing to a projections.lock file inside the repository.
func isSafeProjectionsLockRel(rel string) bool {
	if rel == "" || strings.Contains(rel, "\\") {
		return false
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if filepath.IsAbs(clean) || filepath.VolumeName(clean) != "" {
		return false
	}
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return false
	}
	return filepath.Base(clean) == ProjectionsLockFile
}

// stageProjectionsLock copies <serviceDir>/projections.lock into a staged
// cache entry when the file exists, returning its manifest metadata.
// Services without a projections.lock (or calls with empty serviceDir)
// return (nil, nil).
func stageProjectionsLock(staging, repoRoot, serviceDir string) (*manifestFile, error) {
	if serviceDir == "" {
		return nil, nil
	}
	servicePath := serviceDir
	if !filepath.IsAbs(servicePath) {
		servicePath = filepath.Join(repoRoot, filepath.FromSlash(serviceDir))
	}
	lockPath := filepath.Join(servicePath, ProjectionsLockFile)
	data, err := os.ReadFile(lockPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}

	rel, err := repoRelativeLockPath(repoRoot, servicePath)
	if err != nil {
		return nil, fmt.Errorf("staging %s: %w", ProjectionsLockFile, err)
	}
	if err := os.WriteFile(entryProjectionsLockPath(staging), data, 0o644); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	return &manifestFile{
		Rel:    rel,
		SHA256: hex.EncodeToString(sum[:]),
	}, nil
}

func repoRelativeLockPath(repoRoot, servicePath string) (string, error) {
	lockPath := filepath.Join(servicePath, ProjectionsLockFile)
	rel, err := filepath.Rel(repoRoot, lockPath)
	if err == nil {
		slash := filepath.ToSlash(filepath.Clean(rel))
		if isSafeProjectionsLockRel(slash) {
			return slash, nil
		}
	}
	repoReal, repoErr := filepath.EvalSymlinks(repoRoot)
	serviceReal, svcErr := filepath.EvalSymlinks(servicePath)
	if repoErr == nil && svcErr == nil {
		rel, err = filepath.Rel(repoReal, filepath.Join(serviceReal, ProjectionsLockFile))
		if err == nil {
			slash := filepath.ToSlash(filepath.Clean(rel))
			if isSafeProjectionsLockRel(slash) {
				return slash, nil
			}
		}
	}
	return "", fmt.Errorf("service path %q is outside repository root %q", servicePath, repoRoot)
}

// loadStagedProjectionsLock reads and validates the entry's staged
// projections.lock before RestoreEntry modifies repoRoot. Older cache
// entries (and services without projections) have m.ProjectionsLock == nil
// and return (nil, nil), leaving any existing file on disk untouched.
func loadStagedProjectionsLock(entry, repoRoot string, m manifest) (*stagedProjectionsLock, error) {
	if m.ProjectionsLock == nil {
		return nil, nil
	}
	if !isSafeProjectionsLockRel(m.ProjectionsLock.Rel) {
		return nil, fmt.Errorf("cache entry %s is damaged: invalid %s path %q", filepath.Base(entry), ProjectionsLockFile, m.ProjectionsLock.Rel)
	}
	if m.ProjectionsLock.SHA256 == "" {
		return nil, fmt.Errorf("cache entry %s is damaged: missing %s digest", filepath.Base(entry), ProjectionsLockFile)
	}
	data, err := os.ReadFile(entryProjectionsLockPath(entry))
	if err != nil {
		return nil, fmt.Errorf("cache entry %s is damaged: reading %s: %w", filepath.Base(entry), ProjectionsLockFile, err)
	}
	sum := sha256.Sum256(data)
	got := hex.EncodeToString(sum[:])
	if got != m.ProjectionsLock.SHA256 {
		return nil, fmt.Errorf("cache entry %s is damaged: %s digest %s does not match manifest %s", filepath.Base(entry), ProjectionsLockFile, got, m.ProjectionsLock.SHA256)
	}
	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return nil, err
	}
	cleanRel := filepath.Clean(filepath.FromSlash(m.ProjectionsLock.Rel))
	dest := filepath.Join(absRoot, cleanRel)
	if !within(dest, absRoot) {
		return nil, fmt.Errorf("cache entry %s is damaged: %s destination %q escapes repository root", filepath.Base(entry), ProjectionsLockFile, m.ProjectionsLock.Rel)
	}
	return &stagedProjectionsLock{dest: dest, data: data}, nil
}

// writeStagedProjectionsLock atomically writes a validated projections.lock
// back into repoRoot, ensuring no symlink along the parent path escapes
// repoRoot.
func writeStagedProjectionsLock(repoRoot string, staged *stagedProjectionsLock) error {
	if staged == nil {
		return nil
	}
	absRoot, err := filepath.Abs(repoRoot)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(absRoot, 0o755); err != nil {
		return err
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return err
	}
	dir := filepath.Dir(staged.dest)
	if err := ensureDirWithinRoot(absRoot, realRoot, dir); err != nil {
		return err
	}
	if info, err := os.Lstat(staged.dest); err == nil && info.IsDir() {
		return fmt.Errorf("restoring %s: destination %s is a directory", ProjectionsLockFile, staged.dest)
	}
	return writeFileAtomic(staged.dest, staged.data, 0o644)
}

func ensureDirWithinRoot(absRoot, realRoot, dir string) error {
	rel, err := filepath.Rel(absRoot, dir)
	if err != nil {
		return err
	}
	if rel == "." {
		return nil
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("restoring %s: destination directory %q escapes repository root", ProjectionsLockFile, dir)
	}
	cur := absRoot
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				if err := os.Mkdir(cur, 0o755); err != nil {
					return err
				}
				continue
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			realCur, err := filepath.EvalSymlinks(cur)
			if err != nil {
				return fmt.Errorf("restoring %s: resolving symlink %s: %w", ProjectionsLockFile, cur, err)
			}
			if !within(realCur, realRoot) {
				return fmt.Errorf("restoring %s: symlink %s escapes repository root", ProjectionsLockFile, cur)
			}
			continue
		}
		if !info.IsDir() {
			return fmt.Errorf("restoring %s: %s is not a directory", ProjectionsLockFile, cur)
		}
	}
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	if !within(realDir, realRoot) {
		return fmt.Errorf("restoring %s: destination directory %s escapes repository root", ProjectionsLockFile, dir)
	}
	return nil
}

func writeFileAtomic(dest string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(dest)
	tmp, err := os.CreateTemp(dir, "."+ProjectionsLockFile+".tmp-*")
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
