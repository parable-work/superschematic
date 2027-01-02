package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/parable-work/superschematic/fsutil"
	"github.com/parable-work/superschematic/internal/buildcache"
	"github.com/parable-work/superschematic/internal/buildplan"
)

// A service's stamp remains its input hash. Keep a separate list of the
// files actually written, since a generator can skip an expected directory
// or write several environments under one directory. A warm hit only stats
// these paths, ignoring other files a compiler or package manager added.
type stampedFiles struct {
	Input string   `json:"input"`
	Files []string `json:"files"`
}

func stampedFilesPath(outputRoot, name string) string {
	return filepath.Join(outputRoot, ".build-stamps", ".files", name+".json")
}

func writeBuildStamp(outputRoot string, service buildplan.Service, input string) error {
	record := stampedFiles{Input: input}
	skip := buildcache.HashSkipDirs()
	for _, dir := range service.OutputDirs {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				if path == dir && errors.Is(err, fs.ErrNotExist) {
					return nil // This generator produced no output.
				}
				return err
			}
			if d.IsDir() && path != dir && slices.Contains(skip, d.Name()) {
				return filepath.SkipDir
			}
			if !d.Type().IsRegular() {
				return nil
			}
			rel, err := filepath.Rel(outputRoot, path)
			if err != nil {
				return err
			}
			if filepath.IsLocal(rel) {
				record.Files = append(record.Files, filepath.ToSlash(rel))
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	path := stampedFilesPath(outputRoot, service.Name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := fsutil.WriteFileAtomic(path, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return buildcache.WriteStamp(outputRoot, service.Name, input)
}

func invalidateBuildStamp(outputRoot, name string) error {
	if buildcache.ReadStamp(outputRoot, name) != "" {
		if err := buildcache.WriteStamp(outputRoot, name, ""); err != nil {
			return fmt.Errorf("invalidating stamp for %s: %w", name, err)
		}
	}
	return nil
}

func stampedOutputsExist(task buildAllTask, cfg buildcache.Config, entry string) bool {
	data, err := os.ReadFile(stampedFilesPath(cfg.OutputRoot, task.service.Name))
	if errors.Is(err, fs.ErrNotExist) {
		// A build-all stamp written before the file list has only the
		// cache entry's output directories or those the registry expects.
		return stampedDirsExist(entry, filepath.Dir(cfg.SchemasRoot), task.service.OutputDirs)
	}
	var record stampedFiles
	if err != nil || json.Unmarshal(data, &record) != nil || record.Input != task.inputHash {
		return false
	}
	for _, file := range record.Files {
		rel := filepath.FromSlash(file)
		if !filepath.IsLocal(rel) {
			return false
		}
		if info, err := os.Stat(filepath.Join(cfg.OutputRoot, rel)); err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}
