package generator

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/pgtest"
	ir "github.com/parable-work/superschematic/ir"
)

// importerAPI is the API over importerDB whose @importer classes (#820)
// keep their files in importerFiles.
const (
	importerAPI   = "fixture-importer-api"
	importerDB    = "fixture-importer-db"
	importerFiles = "fixture-importer-files"
)

// importerBuild builds importerAPI, a server in language, and what it
// reads into outputRoot as build-all does, the database listing dialect
// first, and writes the database's create.sql to createSQL.
func importerBuild(t *testing.T, outputRoot, dialect, language, createSQL string) {
	t.Helper()
	buildFixtures(t, outputRoot, []string{importerFiles, importerDB, importerAPI}, func(_ map[string]*ir.Schema, configs map[string]*schemaconfig.SchemaConfig) {
		configs[importerDB].Outputs["sql"] = map[string]any{"dialects": []any{dialect, map[string]string{"postgres": "sqlite", "sqlite": "postgres"}[dialect]}}
		configs[importerAPI].Outputs["api"] = map[string]any{"enabled": true, "language": language, "mcp": true}
		configs[importerAPI].Outputs["types"] = map[string]any{strings.ToLower(language): map[string]any{"enabled": true}}
		delete(configs[importerAPI].Outputs, "sdk")
	})
	if err := os.MkdirAll(filepath.Dir(createSQL), 0o755); err != nil {
		t.Fatal(err)
	}
	if dialect != "sqlite" {
		pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, importerDB), "create.sql"), createSQL)
		return
	}
	create, err := os.ReadFile(filepath.Join(SQLDir(outputRoot, importerDB), SQLiteSubdir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(createSQL, create, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestImporterRowOperationsAreTheWorkers: the one-row operations an import's
// lines run are the worker's alone. No route, OpenAPI document, SDK, tool or
// permission catalog of the API names one, or a type of theirs.
func TestImporterRowOperationsAreTheWorkers(t *testing.T) {
	root := t.TempDir()
	every := map[string]any{}
	for _, language := range []string{"go", "typescript", "python", "rust"} {
		every[language] = map[string]any{"enabled": true}
	}
	buildFixtures(t, root, []string{importerFiles, importerDB, importerAPI}, func(_ map[string]*ir.Schema, configs map[string]*schemaconfig.SchemaConfig) {
		configs[importerDB].Outputs["types"], configs[importerAPI].Outputs["types"], configs[importerAPI].Outputs["sdk"] = every, every, every
		configs[importerAPI].Outputs["api"] = map[string]any{"enabled": true, "language": "GO", "mcp": true}
	})
	hidden := regexp.MustCompile(`(?i)(read|find|create|update)[_-]?row\b|imports/rows|Imports(Create|Change)?Row(Key)?\b`)
	files, started := 0, false
	check := func(path string) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		files++
		started = started || strings.Contains(string(data), "/api/contact-imports")
		if found := hidden.Find(data); found != nil {
			t.Errorf("%s names %s, which only a worker runs", strings.TrimPrefix(path, root), found)
		}
	}
	api := APIDir(root, importerAPI)
	for _, name := range []string{"openapi.json", "permissions.json", "mcp.go", "routes.go"} {
		check(filepath.Join(api, name))
	}
	if err := filepath.WalkDir(filepath.Join(root, "sdk"), func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			check(path)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if files < 20 || !started {
		t.Fatalf("%d files name no route of the importer", files)
	}
}
