package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/registry"
)

// TestEnvironmentSearchCrossTables verifies that a search database with no
// @searchable or @calendarSource tables still emits crosstable.go with
// WithEnvironment(...) (#740), and a source database with
// outputs.sql.search.environment emits CrossTableDefinitions() and implements
// crosstable.EnvironmentSource on crossTablesHost.
func TestEnvironmentSearchCrossTables(t *testing.T) {
	t.Run("fixture-search-index-db", func(t *testing.T) {
		reg := registry.New(naming.Default())
		schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-search-index-db"), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load fixture-search-index-db: %v", err)
		}
		output, err := Generate(schema, Options{
			SchemaName:  "fixture-search-index-db",
			ModulePath:  "example.com/schemas/orm/fixture-search-index-db",
			TypesModule: "example.com/schemas/types/go/fixture-search-index-db",
			Registry:    reg,
			Clock:       codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		})
		if err != nil {
			t.Fatalf("generate fixture-search-index-db: %v", err)
		}
		if output.CrossTables == nil || output.CrossTables.EnvironmentSearch == "" {
			t.Fatalf("expected EnvironmentSearch on fixture-search-index-db CrossTables, got %+v", output.CrossTables)
		}
		if !output.RequiresSchemaRuntime() {
			t.Errorf("expected RequiresSchemaRuntime() to be true for search index database")
		}
		dir := t.TempDir()
		if err := WriteORM(output, dir); err != nil {
			t.Fatalf("write fixture-search-index-db: %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "crosstable.go"))
		if err != nil {
			t.Fatalf("read crosstable.go: %v", err)
		}
		text := string(raw)
		for _, want := range []string{
			`.WithEnvironment(`,
			`environment_search_index`,
			`search_unaccent`,
		} {
			if !strings.Contains(text, want) {
				t.Errorf("fixture-search-index-db crosstable.go missing %q:\n%s", want, text)
			}
		}
		if strings.Contains(text, "EnvironmentSource") {
			t.Errorf("fixture-search-index-db should not implement EnvironmentSource")
		}
	})

	t.Run("fixture-search-env-db", func(t *testing.T) {
		reg := registry.New(naming.Default())
		schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-search-env-db"), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load fixture-search-env-db: %v", err)
		}
		output, err := Generate(schema, Options{
			SchemaName:  "fixture-search-env-db",
			ModulePath:  "example.com/schemas/orm/fixture-search-env-db",
			TypesModule: "example.com/schemas/types/go/fixture-search-env-db",
			Registry:    reg,
			Clock:       codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		})
		if err != nil {
			t.Fatalf("generate fixture-search-env-db: %v", err)
		}
		if output.CrossTables == nil || !output.CrossTables.SearchesEnvironment {
			t.Fatalf("expected SearchesEnvironment on fixture-search-env-db CrossTables, got %+v", output.CrossTables)
		}
		dir := t.TempDir()
		if err := WriteORM(output, dir); err != nil {
			t.Fatalf("write fixture-search-env-db: %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "crosstable.go"))
		if err != nil {
			t.Fatalf("read crosstable.go: %v", err)
		}
		text := string(raw)
		for _, want := range []string{
			"func CrossTableDefinitions() *crosstable.Definitions",
			"var _ crosstable.EnvironmentSource = crossTablesHost{}",
			"func (h crossTablesHost) ReachCondition(",
			"func (h crossTablesHost) GrantsTable() string",
			"func (h crossTablesHost) CopiedGrants(",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("fixture-search-env-db crosstable.go missing %q:\n%s", want, text)
			}
		}
		if strings.Contains(text, ".WithEnvironment(") {
			t.Errorf("fixture-search-env-db should not call WithEnvironment")
		}
	})
}
