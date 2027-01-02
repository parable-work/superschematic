package generator

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// docsExtension registers acme-docs, a generator of every DB and API that
// does not render behaviors (no RendersFieldBehaviors) and must never run.
type docsExtension struct{}

func (docsExtension) Name() string { return "acme" }

func (docsExtension) Register(r *registry.Registry) error {
	return r.RegisterGenerator(registry.GeneratorSpec{
		Name: "acme-docs", Extension: "acme", Kinds: []string{string(ir.SchemaKindDB), string(ir.SchemaKindAPI)},
		Generate: func(registry.GenerateContext) error { return errors.New("acme-docs ran in a preflight") },
	})
}

// CheckPreflight refuses, as a build does before any generator runs, a
// table whose fields are behaviors, or an API that imports one, when an
// enabled generator does not render behaviors (D103); with the core's
// generators alone, which render them, it passes (#649).
func TestCheckPreflightRefusesBehaviorsAGeneratorDoesNotRender(t *testing.T) {
	db := fieldBehaviorsDB(t)
	dbCfg := &schemaconfig.SchemaConfig{Name: db.Name, Kind: ir.SchemaKindDB, Outputs: map[string]any{
		"types": map[string]any{LangGo: map[string]any{"enabled": true}},
	}}
	api := ir.NewSchema("orders-api", ir.SchemaKindAPI)
	api.Imports = []ir.Import{{Package: "@schemas/" + db.Name, Types: []string{"Order"}}}
	apiCfg := &schemaconfig.SchemaConfig{Name: "orders-api", Kind: ir.SchemaKindAPI,
		Dependencies: []schemaconfig.ServiceDependency{{Name: db.Name, Kind: ir.SchemaKindDB}}}
	load := func(name string) (*ir.Schema, error) {
		if name == db.Name {
			return db, nil
		}
		return nil, errors.New("no such service")
	}

	for _, tc := range []struct {
		name   string
		schema *ir.Schema
		cfg    *schemaconfig.SchemaConfig
		want   string
	}{
		{"table", db, dbCfg, "generator: acme-docs does not render behaviors yet: type Order composes behavior Workflow on its field status (D103)"},
		{"import", api, apiCfg, "generator: acme-docs does not render behaviors yet: orders-api imports fixture-workflow-fields-db.Order, which composes behavior Workflow on its field status (D103)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core := Options{Naming: naming.Default(), LoadDependency: load}
			if err := CheckPreflight(tc.schema, tc.cfg, core); err != nil {
				t.Fatalf("CheckPreflight with the core's generators: %v", err)
			}
			extended := core
			extended.Registry = extensionRegistry(t, docsExtension{})
			if err := CheckPreflight(tc.schema, tc.cfg, extended); err == nil || err.Error() != tc.want {
				t.Fatalf("CheckPreflight with acme-docs = %v, want %q", err, tc.want)
			}
		})
	}
}

// CheckPreflight refuses what a build refuses of the keys of Encrypted<T>
// fields (D85): a DB service whose config names no key, and an API server
// that opens its database's ORM without the secret the database's config
// names in its @envVars, on the conditions each server opens the ORM
// (#649).
func TestCheckPreflightChecksEncryptionKeys(t *testing.T) {
	keyed := map[string]any{"enabled": true}
	dbOutputs := func(withKey bool, types ...string) map[string]any {
		langs := map[string]any{LangGo: keyed}
		for _, lang := range types {
			langs[lang] = keyed
		}
		outputs := map[string]any{"types": langs}
		if withKey {
			outputs["sql"] = map[string]any{"encryption": map[string]any{"key": "VaultKeys.VAULT_DB_FIELD_KEYS"}}
		}
		return outputs
	}

	t.Run("database", func(t *testing.T) {
		cfg := &schemaconfig.SchemaConfig{Name: "vault-db", Kind: ir.SchemaKindDB, Outputs: dbOutputs(false)}
		err := CheckPreflight(vaultDB(), cfg, Options{Naming: naming.Default()})
		if err == nil || !strings.Contains(err.Error(), "set outputs.sql.encryption.key in vault-db's config") {
			t.Fatalf("CheckPreflight of a database with no key = %v", err)
		}
		cfg.Outputs = dbOutputs(true)
		if err := CheckPreflight(vaultDB(), cfg, Options{Naming: naming.Default()}); err != nil {
			t.Fatalf("CheckPreflight of a database with a key: %v", err)
		}
	})

	key := &ir.FieldDef{Name: "VAULT_DB_FIELD_KEYS", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Secret: true, InheritedFrom: "VaultKeys"}
	ping := &ir.FieldDef{Name: "ping", TypeRef: ir.TypeRef{Name: "string"}, Required: true, HTTPMethod: "GET", RestPath: "ping"}
	listItems := &ir.FieldDef{Name: "listItems", TypeRef: ir.TypeRef{Name: "string"}, Required: true, HTTPMethod: "GET", RestPath: "items",
		TableOperation: &ir.TableOperation{Kind: "list", Database: "vault-db", Type: "PlaidItem"}}
	apiOf := func(op *ir.FieldDef, fields ...*ir.FieldDef) *ir.Schema {
		api := vaultAPI(fields...)
		api.Dependencies = []ir.ServiceRef{{Name: "vault-db", Kind: ir.SchemaKindDB}}
		if op != nil {
			api.OperationSets = []*ir.OperationSet{{Name: "Vault", Operations: []*ir.FieldDef{op}}}
		}
		return api
	}
	for _, tc := range []struct {
		name     string
		language string
		op       *ir.FieldDef
		dbTypes  []string
		refused  bool
	}{
		{"go server", "GO", ping, nil, true},
		{"go api without operations", "GO", nil, nil, false},
		{"typescript server over the ORM", "TYPESCRIPT", ping, []string{LangTypeScript}, true},
		{"typescript server without the database's types", "TYPESCRIPT", ping, nil, false},
		{"rust server of table operations", "RUST", listItems, nil, true},
		{"rust server of other operations", "RUST", ping, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dbCfg := &schemaconfig.SchemaConfig{Name: "vault-db", Kind: ir.SchemaKindDB, Outputs: dbOutputs(true, tc.dbTypes...)}
			opts := Options{
				Naming: naming.Default(),
				LoadDependency: func(name string) (*ir.Schema, error) {
					if name == "vault-db" {
						return vaultDB(), nil
					}
					return nil, errors.New("no such service")
				},
				DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
					return dbCfg, name == "vault-db"
				},
			}
			cfg := &schemaconfig.SchemaConfig{Name: "vault-api", Kind: ir.SchemaKindAPI, Outputs: map[string]any{
				"types": map[string]any{strings.ToLower(tc.language): keyed},
				"api":   map[string]any{"enabled": true, "language": tc.language},
			}}
			err := CheckPreflight(apiOf(tc.op), cfg, opts)
			want := "vault-api opens the ORM of vault-db, whose Encrypted<T> fields take their keys from the secret VaultKeys.VAULT_DB_FIELD_KEYS"
			if tc.refused {
				if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "its @envVars class holds no field VAULT_DB_FIELD_KEYS") {
					t.Fatalf("CheckPreflight = %v, want it to say %q", err, want)
				}
			} else if err != nil && strings.Contains(err.Error(), "Encrypted<T>") {
				t.Fatalf("CheckPreflight of an API that opens no ORM = %v", err)
			}
			if err := CheckPreflight(apiOf(tc.op, key), cfg, opts); err != nil && strings.Contains(err.Error(), "Encrypted<T>") {
				t.Fatalf("CheckPreflight of an API that holds the key = %v", err)
			}
		})
	}
}

// CheckPreflight refuses a Rust API server over a database with a Formulas
// field that gives its source (#1314) when the naming file does not place
// the evaluator's crate, which is unpublished; placed, it passes. A Go and a
// TypeScript server, whose evaluators are published, pass without a path,
// and so does a field that names its function.
func TestCheckPreflightRefusesAFormulaSourceBehindAServerWithNoEvaluator(t *testing.T) {
	database := func(formula string) *ir.Schema {
		return &ir.Schema{Name: "orders-db", Kind: ir.SchemaKindDB, Types: map[string]*ir.TypeDef{
			"Line": {Name: "Line", Role: ir.RoleDBTable,
				Behaviors: []ir.BehaviorRef{{Name: "Formulas", Implements: true, Config: json.RawMessage(`{"permission": "lines.compute", "fields": {"subtotal": {"from": ["quantity"], ` + formula + `}}}`)}},
				Fields: []*ir.FieldDef{
					{Name: "quantity", TypeRef: ir.TypeRef{Name: "number"}},
					{Name: "subtotal", TypeRef: ir.TypeRef{Name: "number"}},
				}},
		}}
	}
	api := &ir.Schema{Name: "orders-api", Kind: ir.SchemaKindAPI, Types: map[string]*ir.TypeDef{},
		Dependencies: []ir.ServiceRef{{Name: "orders-db", Kind: ir.SchemaKindDB}}}
	const source = `"source": "({ quantity }) => quantity * 2"`
	placed := naming.LocalPaths{RulesAdapterRust: "/checkout/rules-adapter"}
	both := placed
	both.FormulasRust = "/checkout/formulas"
	for _, tc := range []struct {
		language, formula, want string
		paths                   naming.LocalPaths
	}{
		{"GO", source, "", naming.LocalPaths{}},
		{"RUST", source, "schema orders-api: its Rust server opens orders-db, whose Line.subtotal gives its formula's source (#1314), which the server settles through superschematic-formulas, an unpublished crate the naming file's [paths] formulas_rust names, and it is unset", placed},
		{"RUST", source, "", both},
		{"TYPESCRIPT", source, "", naming.LocalPaths{}},
		{"GO", `"function": "lines.subtotal"`, "", naming.LocalPaths{}},
	} {
		t.Run(tc.language+" "+tc.formula[:9], func(t *testing.T) {
			keyed := map[string]any{"enabled": true}
			dbCfg := &schemaconfig.SchemaConfig{Name: "orders-db", Kind: ir.SchemaKindDB, Outputs: map[string]any{"types": map[string]any{LangGo: keyed, LangTypeScript: keyed}}}
			opts := Options{
				Naming: naming.Default(),
				Paths:  tc.paths,
				LoadDependency: func(name string) (*ir.Schema, error) {
					if name == "orders-db" {
						return database(tc.formula), nil
					}
					return nil, errors.New("no such service")
				},
				DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) { return dbCfg, name == "orders-db" },
			}
			cfg := &schemaconfig.SchemaConfig{Name: "orders-api", Kind: ir.SchemaKindAPI, Outputs: map[string]any{
				"types": map[string]any{strings.ToLower(tc.language): keyed},
				"api":   map[string]any{"enabled": true, "language": tc.language},
			}}
			err := CheckPreflight(api, cfg, opts)
			switch {
			case tc.want == "" && err != nil && strings.Contains(err.Error(), "formula"):
				t.Fatalf("CheckPreflight = %v, want no refusal of the formula", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("CheckPreflight = %v, want it to say %q", err, tc.want)
			}
		})
	}
}

// CheckPreflight loads what a Go API server's Deps load of a service the
// build has no config of, an API it calls or a memory store it holds, and
// refuses it as the build does. A server of another language loads neither.
func TestCheckPreflightLoadsTheUnknownServicesAGoServerDoes(t *testing.T) {
	calls := ir.ServiceRef{Name: "billing-api", Kind: ir.SchemaKindAPI}
	store := ir.ServiceRef{Name: "shop-cache", Kind: ir.SchemaKindMemoryStore}
	for _, tc := range []struct {
		name string
		edit func(*ir.Schema)
		want string
	}{
		{"call", func(api *ir.Schema) { api.Calls = []ir.ServiceRef{calls} },
			"generator: load billing-api, which orders-api calls: no such service"},
		{"memory store", func(api *ir.Schema) { api.MemoryStores = []ir.ServiceRef{store} },
			"generator: load shop-cache, a memory store orders-api lists: no such service"},
		{"rate limit store", func(api *ir.Schema) { api.RateLimitStore = &store },
			"generator: load shop-cache, a memory store orders-api lists: no such service"},
	} {
		for _, language := range []string{"GO", "TYPESCRIPT", "RUST"} {
			t.Run(tc.name+" "+language, func(t *testing.T) {
				api := ir.NewSchema("orders-api", ir.SchemaKindAPI)
				tc.edit(api)
				cfg := &schemaconfig.SchemaConfig{Name: "orders-api", Kind: ir.SchemaKindAPI, Outputs: map[string]any{
					"types": map[string]any{strings.ToLower(language): map[string]any{"enabled": true}},
					"api":   map[string]any{"enabled": true, "language": language},
				}}
				err := CheckPreflight(api, cfg, Options{
					Naming:           naming.Default(),
					LoadDependency:   func(string) (*ir.Schema, error) { return nil, errors.New("no such service") },
					DependencyConfig: func(string) (*schemaconfig.SchemaConfig, bool) { return nil, false },
				})
				refused := err != nil && strings.Contains(err.Error(), tc.want)
				if refused != (language == "GO") {
					t.Fatalf("CheckPreflight = %v, want %q of a Go server alone", err, tc.want)
				}
			})
		}
	}
}
