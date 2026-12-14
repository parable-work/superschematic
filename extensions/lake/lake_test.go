package lake_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/lake"
	"github.com/parable-work/superschematic/generator"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

func TestConfigStrictDecoding(t *testing.T) {
	toml := `
[extension.lake]
enabled = true
dialect = "postgres"
manifest_path = "/.well-known/lake"
query_path = "/_lake/sql"
max_rows = 5000
exclude_tables = ["sessions"]
`
	naming, err := registry.ParseNaming([]byte(toml), "superschematic.toml")
	if err != nil {
		t.Fatalf("ParseNaming: %v", err)
	}
	if _, err := generator.Assemble(naming, lake.Extension{}); err != nil {
		t.Fatalf("Assemble valid config: %v", err)
	}

	for _, tc := range []struct {
		name string
		toml string
	}{
		{"unknown-key", "[extension.lake]\nbogus = 1\n"},
		{"bad-dialect", "[extension.lake]\ndialect = \"mysql\"\n"},
		{"bad-manifest-path", "[extension.lake]\nmanifest_path = \"well-known\"\n"},
		{"zero-max-rows", "[extension.lake]\nmax_rows = 0\n"},
	} {
		n, err := registry.ParseNaming([]byte(tc.toml), "superschematic.toml")
		if err != nil {
			t.Fatalf("%s: ParseNaming: %v", tc.name, err)
		}
		if _, err := generator.Assemble(n, lake.Extension{}); err == nil {
			t.Errorf("%s: expected Assemble error, got nil", tc.name)
		}
	}
}

func TestEndToEndGenerateLakeArtifacts(t *testing.T) {
	naming, err := registry.ParseNaming([]byte(""), "superschematic.toml")
	if err != nil {
		t.Fatalf("ParseNaming: %v", err)
	}
	reg, err := generator.Assemble(naming, lake.Extension{})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}

	tmp := t.TempDir()
	dbDir := filepath.Join(tmp, "prospect-tracker-db")
	if err := os.MkdirAll(filepath.Join(dbDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgJSON := `{
  "name": "prospect-tracker-db",
  "kind": "DB",
  "outputs": {
    "types": {
      "go": {
        "enabled": true
      }
    },
    "lake": {
      "enabled": true,
      "dialect": "sqlite",
      "excludeTables": ["internal_tokens"]
    }
  }
}`
	if err := os.WriteFile(filepath.Join(dbDir, "schema.config.json"), []byte(cfgJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	schemaJSON := `{
  "name": "prospect-tracker-db",
  "kind": "DB",
  "scalars": {
    "Identity.UUID": { "name": "Identity.UUID", "languagePrimitive": "string", "typeMappings": { "sql": "UUID" } }
  },
  "types": {
    "DealNote": {
      "name": "DealNote",
      "role": "DBTable",
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "prospectId", "typeRef": { "name": "string" }, "required": true },
        { "name": "note", "typeRef": { "name": "string" }, "required": true },
        { "name": "amountCents", "typeRef": { "name": "number" }, "required": false },
        { "name": "active", "typeRef": { "name": "boolean" }, "required": true },
        { "name": "secretApiKey", "typeRef": { "name": "string" }, "required": false, "secret": true },
        { "name": "updatedAt", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "InternalTokens": {
      "name": "InternalTokens",
      "role": "DBTable",
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true }
      ]
    }
  }
}`
	if err := os.WriteFile(filepath.Join(dbDir, "src", "deal_note.schema.json"), []byte(schemaJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	dbSchema, dbCfg, err := loader.LoadServiceWithConfig(dbDir, loader.WithRegistry(reg), loader.WithNaming(naming))
	if err != nil {
		t.Fatalf("LoadServiceWithConfig: %v", err)
	}
	outRoot := filepath.Join(tmp, "dist")
	if _, err := generator.Run(dbSchema, dbCfg, registry.Options{
		ServicePath: dbDir,
		OutputRoot:  outRoot,
		Paths:       naming.LocalPaths(tmp),
		Naming:      naming,
		Registry:    reg,
	}); err != nil {
		t.Fatalf("generator.Run: %v", err)
	}

	lakeDir := filepath.Join(outRoot, "lake", "prospect-tracker-db")
	manifestBytes, err := os.ReadFile(filepath.Join(lakeDir, "manifest.json"))
	if err != nil {
		t.Fatalf("read manifest.json: %v", err)
	}
	var manifest lake.Manifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		t.Fatalf("parse manifest.json: %v", err)
	}
	if manifest.Service != "prospect-tracker-db" || manifest.Dialect != "sqlite" || manifest.Revision == "" {
		t.Fatalf("unexpected manifest header: %+v", manifest)
	}
	if len(manifest.Tables) != 1 || manifest.Tables[0].Name != "deal_note" {
		t.Fatalf("expected only deal_note table (internal_tokens excluded), got %+v", manifest.Tables)
	}
	tbl := manifest.Tables[0]
	if tbl.UpdatedAtColumn == nil || *tbl.UpdatedAtColumn != "updated_at" {
		t.Fatalf("expected updated_at column, got %v", tbl.UpdatedAtColumn)
	}
	for _, col := range tbl.Columns {
		if strings.Contains(col.Name, "secret") {
			t.Fatalf("@secret column %q must never be exposed in lake manifest", col.Name)
		}
	}

	tsBytes, err := os.ReadFile(filepath.Join(lakeDir, "lake.ts"))
	if err != nil {
		t.Fatalf("read lake.ts: %v", err)
	}
	if !strings.Contains(string(tsBytes), "createAppLakeRoutes") || !strings.Contains(string(tsBytes), "@superschematic/http-runtime/lake") {
		t.Fatalf("unexpected lake.ts:\n%s", string(tsBytes))
	}

	rsBytes, err := os.ReadFile(filepath.Join(lakeDir, "lake.rs"))
	if err != nil {
		t.Fatalf("read lake.rs: %v", err)
	}
	if !strings.Contains(string(rsBytes), "pub fn app_lake_router") || !strings.Contains(string(rsBytes), "superschematic_http_runtime::lake") {
		t.Fatalf("unexpected lake.rs:\n%s", string(rsBytes))
	}
}

func TestDirsWithoutLoadedSchema(t *testing.T) {
	naming, err := registry.ParseNaming([]byte("[extension.lake]\nenabled = true\n"), "superschematic.toml")
	if err != nil {
		t.Fatalf("ParseNaming: %v", err)
	}
	reg, err := generator.Assemble(naming, lake.Extension{})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}

	var spec *registry.GeneratorSpec
	for i := range reg.Pipeline(string(ir.SchemaKindDB)) {
		s := reg.Pipeline(string(ir.SchemaKindDB))[i]
		if s.Name == lake.Name {
			spec = &s
			break
		}
	}
	if spec == nil || spec.Dirs == nil {
		t.Fatalf("lake generator spec or Dirs callback not registered on DB pipeline")
	}

	outRoot := t.TempDir()
	// ExpectedOutputDirs invokes Dirs with Schema == nil and Config populated.
	gotFromConfig := spec.Dirs(registry.GenerateContext{
		Config:  &schemaconfig.SchemaConfig{Name: "billing-db", Kind: ir.SchemaKindDB},
		Options: registry.Options{OutputRoot: outRoot},
	})
	want := filepath.Join(outRoot, "lake", "billing-db")
	if len(gotFromConfig) != 1 || gotFromConfig[0] != want {
		t.Fatalf("Dirs(Schema=nil, Config=billing-db) = %v, want [%s]", gotFromConfig, want)
	}

	// Schema name takes precedence when both are present.
	gotFromSchema := spec.Dirs(registry.GenerateContext{
		Schema:  &ir.Schema{Name: "orders-db"},
		Config:  &schemaconfig.SchemaConfig{Name: "billing-db", Kind: ir.SchemaKindDB},
		Options: registry.Options{OutputRoot: outRoot},
	})
	wantSchema := filepath.Join(outRoot, "lake", "orders-db")
	if len(gotFromSchema) != 1 || gotFromSchema[0] != wantSchema {
		t.Fatalf("Dirs(Schema=orders-db) = %v, want [%s]", gotFromSchema, wantSchema)
	}

	// Neither Schema nor Config set returns nil without panicking.
	if gotEmpty := spec.Dirs(registry.GenerateContext{Options: registry.Options{OutputRoot: outRoot}}); gotEmpty != nil {
		t.Fatalf("Dirs(Schema=nil, Config=nil) = %v, want nil", gotEmpty)
	}
}
