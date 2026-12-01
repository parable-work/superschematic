package generator

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/registry"
)

func TestCleanForeignAPIDir(t *testing.T) {
	writeFile := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", path, err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	t.Run("same language does not wipe directory", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(filepath.Join(dir, "go.mod"), "module example.com/api\n")
		writeFile(filepath.Join(dir, "routes.go"), "package api\n")
		writeFile(filepath.Join(dir, "extra.txt"), "keep")

		var log bytes.Buffer
		r := run{GenerateContext: registry.GenerateContext{Options: registry.Options{Log: &log}}}
		if err := r.cleanForeignAPIDir(dir, APILanguageGo); err != nil {
			t.Fatalf("cleanForeignAPIDir: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "extra.txt")); err != nil {
			t.Fatalf("extra.txt should remain on same-language rebuild: %v", err)
		}
		if log.Len() != 0 {
			t.Fatalf("unexpected log on same-language rebuild: %q", log.String())
		}
	})

	t.Run("switching language removes foreign files and preserves node_modules and target", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(filepath.Join(dir, "go.mod"), "module example.com/api\n")
		writeFile(filepath.Join(dir, "routes.go"), "package api\n")
		writeFile(filepath.Join(dir, "node_modules", "dep", "index.js"), "module.exports = 1\n")
		writeFile(filepath.Join(dir, "target", "debug", "artifact"), "bin\n")

		var log bytes.Buffer
		r := run{GenerateContext: registry.GenerateContext{Options: registry.Options{Log: &log}}}
		if err := r.cleanForeignAPIDir(dir, APILanguageTypeScript); err != nil {
			t.Fatalf("cleanForeignAPIDir: %v", err)
		}
		for _, gone := range []string{"go.mod", "routes.go"} {
			if _, err := os.Stat(filepath.Join(dir, gone)); !os.IsNotExist(err) {
				t.Fatalf("%s should have been removed", gone)
			}
		}
		for _, kept := range []string{"node_modules/dep/index.js", "target/debug/artifact"} {
			if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(kept))); err != nil {
				t.Fatalf("%s should be preserved: %v", kept, err)
			}
		}
		if got := log.String(); got == "" {
			t.Fatalf("expected cleanup log message")
		}
	})

	t.Run("rust src directory cleared when switching to go", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(filepath.Join(dir, "Cargo.toml"), "[package]\nname = \"api\"\n")
		writeFile(filepath.Join(dir, "src", "lib.rs"), "pub mod router;\n")
		writeFile(filepath.Join(dir, "target", "debug", "artifact"), "bin\n")

		var log bytes.Buffer
		r := run{GenerateContext: registry.GenerateContext{Options: registry.Options{Log: &log}}}
		if err := r.cleanForeignAPIDir(dir, APILanguageGo); err != nil {
			t.Fatalf("cleanForeignAPIDir: %v", err)
		}
		for _, gone := range []string{"Cargo.toml", "src"} {
			if _, err := os.Stat(filepath.Join(dir, gone)); !os.IsNotExist(err) {
				t.Fatalf("%s should have been removed", gone)
			}
		}
		if _, err := os.Stat(filepath.Join(dir, "target", "debug", "artifact")); err != nil {
			t.Fatalf("target should be preserved: %v", err)
		}
	})

	t.Run("preserved node_modules and target do not trigger false language switch", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(filepath.Join(dir, "package.json"), `{"name":"@schemas/a-api"}`)
		writeFile(filepath.Join(dir, "router.ts"), "export {};\n")
		writeFile(filepath.Join(dir, "node_modules", "dep", "index.js"), "module.exports = 1\n")
		writeFile(filepath.Join(dir, "target", "debug", "artifact"), "bin\n")
		writeFile(filepath.Join(dir, "keep.txt"), "keep")

		var log bytes.Buffer
		r := run{GenerateContext: registry.GenerateContext{Options: registry.Options{Log: &log}}}
		if err := r.cleanForeignAPIDir(dir, APILanguageTypeScript); err != nil {
			t.Fatalf("cleanForeignAPIDir: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "keep.txt")); err != nil {
			t.Fatalf("keep.txt should remain when target/node_modules exist alongside same language: %v", err)
		}
	})

	t.Run("multiple allowed languages keep side-by-side env loaders until one is dropped", func(t *testing.T) {
		dir := t.TempDir()
		writeFile(filepath.Join(dir, "go.mod"), "module example.com/env\n")
		writeFile(filepath.Join(dir, "config.go"), "package config\n")
		writeFile(filepath.Join(dir, "src", "config.rs"), "pub struct Config;\n")
		writeFile(filepath.Join(dir, "keep.txt"), "keep")

		var log bytes.Buffer
		r := run{GenerateContext: registry.GenerateContext{Options: registry.Options{Log: &log}}}
		if err := r.cleanForeignAPIDir(dir, APILanguageGo, APILanguageRust); err != nil {
			t.Fatalf("cleanForeignAPIDir both: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "keep.txt")); err != nil {
			t.Fatalf("keep.txt should remain when both Go and Rust are allowed: %v", err)
		}
		if log.Len() != 0 {
			t.Fatalf("unexpected log when both Go and Rust are allowed: %q", log.String())
		}

		// Dropping Go clears stale Go files when rebuilding Rust alone.
		if err := r.cleanForeignAPIDir(dir, APILanguageRust); err != nil {
			t.Fatalf("cleanForeignAPIDir rust-only: %v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); !os.IsNotExist(err) {
			t.Fatalf("go.mod should have been cleared after dropping Go")
		}
	})
}
