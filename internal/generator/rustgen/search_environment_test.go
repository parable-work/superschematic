package rustgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader"
)

// TestEnvironmentSearchDefinition verifies that rustgen emits
// environmentSearch on a Postgres search database (even with no user tables),
// omits it on SQLite, and omits it on source databases (#740).
func TestEnvironmentSearchDefinition(t *testing.T) {
	t.Run("fixture-search-index-db", func(t *testing.T) {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-search-index-db"))
		if err != nil {
			t.Fatalf("load fixture-search-index-db: %v", err)
		}
		out, err := Generate(schema, Options{SchemaName: "fixture-search-index-db", SQLite: true})
		if err != nil {
			t.Fatalf("generate fixture-search-index-db: %v", err)
		}
		if out.ORM == nil || out.ORM.Postgres == "" {
			t.Fatalf("expected Postgres ORM output for fixture-search-index-db")
		}
		for _, want := range []string{
			`"environmentSearch":`,
			`"index": "environment_search_index"`,
			`"config": "search_unaccent"`,
		} {
			if !strings.Contains(out.ORM.Postgres, want) {
				t.Errorf("Postgres ORM JSON missing %s:\n%s", want, out.ORM.Postgres)
			}
		}
		if out.ORM.SQLite != "" && strings.Contains(out.ORM.SQLite, "environmentSearch") {
			t.Errorf("SQLite ORM JSON must not contain environmentSearch:\n%s", out.ORM.SQLite)
		}
		dir := t.TempDir()
		if err := WriteTypes(out, dir); err != nil {
			t.Fatalf("write fixture-search-index-db: %v", err)
		}
		ormPath := filepath.Join(dir, "src", "orm.rs")
		if _, err := os.Stat(ormPath); err != nil {
			t.Fatalf("expected orm.rs to be written for search index DB: %v", err)
		}
	})

	t.Run("fixture-search-env-db", func(t *testing.T) {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-search-env-db"))
		if err != nil {
			t.Fatalf("load fixture-search-env-db: %v", err)
		}
		out, err := Generate(schema, Options{SchemaName: "fixture-search-env-db"})
		if err != nil {
			t.Fatalf("generate fixture-search-env-db: %v", err)
		}
		if out.ORM == nil || out.ORM.Postgres == "" {
			t.Fatalf("expected Postgres ORM output for fixture-search-env-db")
		}
		if strings.Contains(out.ORM.Postgres, "environmentSearch") {
			t.Errorf("source DB Postgres ORM JSON must not contain environmentSearch")
		}
	})
}
