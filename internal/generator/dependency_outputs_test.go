package generator

import (
	"errors"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

func TestGoDepsSingleBuildUsesFirstDialect(t *testing.T) {
	db := ir.NewSchema("notes-db", ir.SchemaKindDB)
	api := ir.NewSchema("notes-api", ir.SchemaKindAPI)
	api.AuthDB = db.Name
	reg := CoreRegistry(naming.Default())
	cfg := &schemaconfig.SchemaConfig{Name: api.Name, Kind: api.Kind}
	sqlite := &schemaconfig.SchemaConfig{Name: db.Name, Kind: db.Kind, Outputs: map[string]any{
		"types": map[string]any{LangGo: map[string]any{"enabled": true}},
		"sql":   map[string]any{"dialects": []any{"sqlite", "postgres"}},
	}}
	for _, tc := range []struct {
		name, wantDialect string
		indexed           bool
		loadErr           error
	}{
		{name: "single", wantDialect: registry.SQLDialectSQLite},
		{name: "indexed", indexed: true, wantDialect: registry.SQLDialectSQLite},
		{name: "unreadable", loadErr: errors.New("unreadable config"), wantDialect: registry.SQLDialectPostgres},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			opts := Options{
				Naming:         naming.Default(),
				Registry:       reg,
				LoadDependency: func(string) (*ir.Schema, error) { return db, nil },
				LoadDependencyConfig: func(name string) (*schemaconfig.SchemaConfig, error) {
					reads++
					if tc.indexed || name != db.Name {
						t.Fatalf("unexpected config read for %q", name)
					}
					if tc.loadErr != nil {
						return nil, tc.loadErr
					}
					return sqlite, nil
				},
			}
			if tc.indexed {
				opts.DependencyConfig = func(name string) (*schemaconfig.SchemaConfig, bool) { return sqlite, name == db.Name }
			}
			r, _ := newRun(api, cfg, &registry.Outputs{}, opts, reg)
			deps, _, err := r.goDeps(&apigen.APIOutput{SchemaName: api.Name, Naming: opts.Naming})
			if err != nil {
				t.Fatal(err)
			}
			if want := tc.wantDialect == registry.SQLDialectSQLite; deps.SQLite != want {
				t.Errorf("Deps.SQLite = %v, want %v", deps.SQLite, want)
			}
			if dialect, err := r.databaseDialect(); err != nil || dialect != tc.wantDialect {
				t.Errorf("databaseDialect() = %q, %v, want %q", dialect, err, tc.wantDialect)
			}
			if !tc.indexed && reads != 1 {
				t.Errorf("read config %d times, want once per run", reads)
			}
		})
	}
}

func TestDependencyConfigWithoutRunMemo(t *testing.T) {
	r := run{registry.GenerateContext{Registry: CoreRegistry(naming.Default())}}
	r.Options.DependencyConfig = func(string) (*schemaconfig.SchemaConfig, bool) { return nil, false }
	r.Options.LoadDependencyConfig = func(name string) (*schemaconfig.SchemaConfig, error) {
		return &schemaconfig.SchemaConfig{Name: name, Kind: ir.SchemaKindBucket, ContentAddressed: true, MaxBytes: 512}, nil
	}
	if content, size := r.contentBucket("media"); !content || size != 512 {
		t.Errorf("contentBucket = %v, %d, want true, 512", content, size)
	}
}

func TestPreflightChecksFallbackDependencyOutputs(t *testing.T) {
	api := ir.NewSchema("orders", ir.SchemaKindAPI)
	api.OperationSets = []*ir.OperationSet{{Name: "Orders", Operations: []*ir.FieldDef{{Name: "list"}}}}
	api.Calls = []ir.ServiceRef{{Name: "catalog", Kind: ir.SchemaKindAPI}}
	cfg := &schemaconfig.SchemaConfig{Name: api.Name, Kind: api.Kind, Outputs: map[string]any{
		"types": map[string]any{LangGo: map[string]any{"enabled": true}},
		"api":   map[string]any{"enabled": true, "language": APILanguageGo},
	}}
	dep := &schemaconfig.SchemaConfig{Name: "catalog", Kind: ir.SchemaKindAPI}
	opts := Options{LoadDependencyConfig: func(string) (*schemaconfig.SchemaConfig, error) { return dep, nil }}
	if err := CheckPreflight(api, cfg, opts); err == nil || !strings.Contains(err.Error(), "enable outputs.sdk.go in catalog's config") {
		t.Fatalf("missing SDK: %v", err)
	}
	dep.Outputs = map[string]any{"unknown": true}
	if err := CheckPreflight(api, cfg, opts); err == nil || !strings.Contains(err.Error(), "schema config for catalog") {
		t.Fatalf("invalid outputs: %v", err)
	}
}
