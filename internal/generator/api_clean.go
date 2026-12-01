package generator

import (
	"os"
	"path/filepath"
	"strings"
)

// apiCleanKeep lists dependency and build-cache directories preserved when
// clearing stale files from api/<service> on a server language switch,
// matching buildcache.CleanOutputDir.
var apiCleanKeep = map[string]bool{
	"node_modules": true,
	"target":       true,
}

// cleanForeignAPIDir clears dir of generated files when it already holds
// artifacts for any API server or env-loader language not listed in
// targetLangs, while keeping node_modules and target. Rebuilding with the same
// language set leaves dir untouched.
func (r run) cleanForeignAPIDir(dir string, targetLangs ...string) error {
	present, err := detectAPILanguages(dir)
	if err != nil {
		return err
	}
	allowed := make(map[string]bool, len(targetLangs))
	for _, lang := range targetLangs {
		if lang != "" {
			allowed[lang] = true
		}
	}
	var foreign []string
	for _, lang := range present {
		if !allowed[lang] {
			foreign = append(foreign, lang)
		}
	}
	if len(foreign) == 0 {
		return nil
	}
	if err := cleanDirWithKeep(dir, apiCleanKeep); err != nil {
		return err
	}
	r.Logf("  - cleared stale %s files in %s\n", strings.Join(foreign, "/"), dir)
	return nil
}

// detectAPILanguages reports which API server/loader languages have generated
// files present in dir. Language-neutral outputs (openapi.json,
// values-schema.json) and dependency caches (node_modules, target) are ignored.
func detectAPILanguages(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var hasGo, hasRust, hasTS bool
	for _, entry := range entries {
		name := entry.Name()
		if apiCleanKeep[name] {
			continue
		}
		if entry.IsDir() {
			if name == "src" {
				if srcEntries, err := os.ReadDir(filepath.Join(dir, name)); err == nil {
					for _, srcEntry := range srcEntries {
						if !srcEntry.IsDir() && strings.HasSuffix(srcEntry.Name(), ".rs") {
							hasRust = true
							break
						}
					}
				}
			}
			continue
		}
		switch {
		case name == "go.mod" || strings.HasSuffix(name, ".go"):
			hasGo = true
		case name == "Cargo.toml":
			hasRust = true
		case name == "package.json" || name == "tsconfig.json" || strings.HasSuffix(name, ".ts"):
			hasTS = true
		}
	}
	var langs []string
	if hasGo {
		langs = append(langs, APILanguageGo)
	}
	if hasRust {
		langs = append(langs, APILanguageRust)
	}
	if hasTS {
		langs = append(langs, APILanguageTypeScript)
	}
	return langs, nil
}

// cleanDirWithKeep removes every top-level entry in dest except those in keep,
// without following symlinks.
func cleanDirWithKeep(dest string, keep map[string]bool) error {
	entries, err := os.ReadDir(dest)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, entry := range entries {
		if keep[entry.Name()] {
			continue
		}
		path := filepath.Join(dest, entry.Name())
		if entry.IsDir() && entry.Type()&os.ModeSymlink == 0 {
			if err := os.RemoveAll(path); err != nil {
				return err
			}
			continue
		}
		if err := os.Remove(path); err != nil {
			return err
		}
	}
	return nil
}
