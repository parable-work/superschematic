package envgen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

func TestSearchDatabaseDerivedField(t *testing.T) {
	schema := &ir.Schema{
		Name:   "east-api",
		Kind:   ir.SchemaKindAPI,
		AuthDB: "east-db",
	}

	out, err := envgen.GenerateWithOptions(schema, envgen.Options{
		SchemaName:      "east-api",
		Naming:          naming.Default(),
		Derived:         true,
		DatabaseDialect: "sqlite",
		SearchDatabase:  "search-db",
	})
	if err != nil {
		t.Fatalf("GenerateWithOptions: %v", err)
	}
	if len(out.Derived) != 2 {
		t.Fatalf("Derived = %+v, want 2 fields", out.Derived)
	}
	searchField := out.Derived[1]
	if searchField.Key != "SEARCH_DB_DATABASE" || searchField.Service != "search-db" || searchField.From != "search" || searchField.Kind != ir.EdgeSQL || searchField.Dialect != "" {
		t.Fatalf("search derived field = %+v", searchField)
	}

	// Go config.go
	goDir := t.TempDir()
	if err := envgen.WriteConfig(out, goDir); err != nil {
		t.Fatalf("WriteConfig: %v", err)
	}
	goText, err := os.ReadFile(filepath.Join(goDir, "config.go"))
	if err != nil {
		t.Fatalf("read config.go: %v", err)
	}
	for _, want := range []string{
		"SearchDbDatabase stackconfig.Database",
		`stackconfig.LoadDatabaseFrom("SEARCH_DB_DATABASE", os.Getenv)`,
		"the stack's search database (#740)",
	} {
		if !strings.Contains(string(goText), want) {
			t.Errorf("config.go missing %q:\n%s", want, goText)
		}
	}

	// TypeScript config.ts (search DB stays Postgres Database even when primary DB is sqlite)
	tsDir := t.TempDir()
	if err := envgen.WriteTypeScriptEnvConfig(out, tsDir); err != nil {
		t.Fatalf("WriteTypeScriptEnvConfig: %v", err)
	}
	tsText, err := os.ReadFile(filepath.Join(tsDir, envgen.TypeScriptEnvConfigFile))
	if err != nil {
		t.Fatalf("read config.ts: %v", err)
	}
	for _, want := range []string{
		"readonly SEARCH_DB_DATABASE: Database;",
		`loadDatabase("SEARCH_DB_DATABASE"`,
		"the stack's search database (#740)",
	} {
		if !strings.Contains(string(tsText), want) {
			t.Errorf("config.ts missing %q:\n%s", want, tsText)
		}
	}

	// Rust src/config.rs
	rustDir := t.TempDir()
	if err := envgen.WriteRustConfig(out, rustDir); err != nil {
		t.Fatalf("WriteRustConfig: %v", err)
	}
	rustText, err := os.ReadFile(filepath.Join(rustDir, "src", "config.rs"))
	if err != nil {
		t.Fatalf("read src/config.rs: %v", err)
	}
	for _, want := range []string{
		"pub search_db_database: Database,",
		`stackconfig::load_database("SEARCH_DB_DATABASE")`,
		"search database (#740)",
	} {
		if !strings.Contains(string(rustText), want) {
			t.Errorf("src/config.rs missing %q:\n%s", want, rustText)
		}
	}

	// Deduplication when SearchDatabase is already the API's database.
	dedup, err := envgen.GenerateWithOptions(schema, envgen.Options{
		SchemaName:     "east-api",
		Naming:         naming.Default(),
		Derived:        true,
		SearchDatabase: "east-db",
	})
	if err != nil {
		t.Fatalf("deduplicated GenerateWithOptions: %v", err)
	}
	if len(dedup.Derived) != 1 {
		t.Fatalf("deduplicated Derived = %+v, want 1 field", dedup.Derived)
	}

	// Collision with an @envVars field is refused.
	colliding := &ir.Schema{
		Name:   "east-api",
		Kind:   ir.SchemaKindAPI,
		AuthDB: "east-db",
		Types: map[string]*ir.TypeDef{
			"EastConfig": {
				Name:    "EastConfig",
				EnvVars: true,
				Fields: []*ir.FieldDef{
					{Name: "SEARCH_DB_DATABASE_URL", TypeRef: ir.TypeRef{Name: "string"}},
				},
			},
		},
	}
	if _, err := envgen.GenerateWithOptions(colliding, envgen.Options{
		SchemaName:     "east-api",
		Naming:         naming.Default(),
		Derived:        true,
		SearchDatabase: "search-db",
	}); err == nil || !strings.Contains(err.Error(), "collides with SEARCH_DB_DATABASE") {
		t.Errorf("expected collision error for SEARCH_DB_DATABASE_URL, got %v", err)
	}
}
