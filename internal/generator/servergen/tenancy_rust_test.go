package servergen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/loader/identity"
	"github.com/parable-work/superschematic/internal/loader/tenancy"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

func tenancyRustDBSchema(withIdentity bool, pathSlugKey bool) *ir.Schema {
	s := ir.NewSchema("saas-db", ir.SchemaKindDB)
	s.Tenancy = &ir.TenancyConfig{
		Table:         "Workspace",
		DefaultScoped: true,
	}
	s.Scalars = map[string]*ir.ScalarDef{
		"Identity.UUID": {
			Name:              "Identity.UUID",
			Primitive:         "string",
			LanguagePrimitive: ir.LanguageString,
			TypeMappings:      map[string]string{"sql": "UUID"},
		},
		"Temporal.DateTime": {
			Name:              "Temporal.DateTime",
			Primitive:         "string",
			LanguagePrimitive: ir.LanguageString,
			TypeMappings:      map[string]string{"sql": "TIMESTAMPTZ"},
		},
		"Contact.Email": {
			Name:              "Contact.Email",
			Primitive:         "string",
			LanguagePrimitive: ir.LanguageString,
			TypeMappings:      map[string]string{"sql": "TEXT"},
		},
		"Generic.Int64": {
			Name:              "Generic.Int64",
			Primitive:         "integer",
			LanguagePrimitive: ir.LanguageNumber,
			TypeMappings:      map[string]string{"sql": "BIGINT"},
		},
		"Generic.JSON": {
			Name:              "Generic.JSON",
			Primitive:         "object",
			LanguagePrimitive: ir.LanguageObject,
			TypeMappings:      map[string]string{"sql": "JSONB"},
		},
	}
	uuidRef := ir.TypeRef{Name: "Identity.UUID"}
	strRef := ir.TypeRef{Name: "string"}

	keyField := &ir.FieldDef{Name: "id", TypeRef: uuidRef, Required: true, Key: true}
	if pathSlugKey {
		keyField = &ir.FieldDef{Name: "slug", TypeRef: strRef, Required: true, Key: true}
	}
	wsFields := []*ir.FieldDef{
		keyField,
		{Name: "name", TypeRef: strRef, Required: true},
	}
	var hostField string
	if !pathSlugKey {
		hostField = "host"
		wsFields = append(wsFields, &ir.FieldDef{Name: "host", TypeRef: strRef, Required: true, Unique: true})
	}
	s.Types["Workspace"] = &ir.TypeDef{
		Name:   "Workspace",
		Role:   ir.RoleDBTable,
		Tenant: &ir.TenantDef{HostField: hostField},
		Fields: wsFields,
	}
	if withIdentity {
		s.Types["User"] = &ir.TypeDef{
			Name:         "User",
			Role:         ir.RoleDBTable,
			User:         &ir.UserTrait{Login: "email"},
			TenantGlobal: true,
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
				{Name: "email", TypeRef: ir.TypeRef{Name: "Contact.Email"}, Required: true, Unique: true},
				{Name: "displayName", TypeRef: strRef, Required: true},
			},
		}
		s.Types["UserRole"] = &ir.TypeDef{
			Name:     "UserRole",
			Role:     ir.RoleDBTable,
			UserRole: &ir.UserRoleTrait{},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
				{Name: "name", TypeRef: strRef, Required: true, Unique: true},
				{Name: "permissions", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true},
			},
		}
		s.Types["WorkspaceMember"] = &ir.TypeDef{
			Name:          "WorkspaceMember",
			Role:          ir.RoleDBTable,
			TenantMembers: &ir.TenantMembersDef{},
		}
	}
	s.Types["Project"] = &ir.TypeDef{
		Name:         "Project",
		Role:         ir.RoleDBTable,
		TenantScoped: true,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "slug", TypeRef: strRef, Required: true, Unique: true},
			{Name: "title", TypeRef: strRef, Required: true},
		},
	}
	s.Types["TaskJob"] = &ir.TypeDef{
		Name:         "TaskJob",
		Role:         ir.RoleDBTable,
		TenantScoped: true,
		Queue:        &ir.QueueDef{Lease: "60s", Backoff: "5s", Retain: "3600s"},
		Fields: []*ir.FieldDef{
			{Name: "projectId", TypeRef: uuidRef, Required: true},
			{Name: "action", TypeRef: strRef, Required: true},
		},
	}

	if withIdentity {
		identity.Expand(s, identity.Options{})
	}
	tenancy.Expand(s)
	tenancy.ExpandPostVerify(s)
	return s
}

func tenancyRustAPISchema(mode string, withIdentity bool, withWorker bool) *ir.Schema {
	s := ir.NewSchema("saas-api", ir.SchemaKindAPI)
	failClosed := true
	s.Tenancy = &ir.TenancyConfig{
		Resolve:                 mode,
		FailClosedOnUnknownHost: &failClosed,
	}
	if mode == ir.TenancyResolveIssuerClaim {
		s.Tenancy.IssuerClaim = "org_id"
	}
	s.Dependencies = []ir.ServiceRef{{Name: "saas-db", Kind: ir.SchemaKindDB}}
	if withIdentity {
		s.AuthDB = "saas-db"
	}
	s.Scalars = map[string]*ir.ScalarDef{
		"Identity.UUID": {
			Name:              "Identity.UUID",
			Primitive:         "string",
			LanguagePrimitive: ir.LanguageString,
			TypeMappings:      map[string]string{"sql": "UUID"},
		},
	}
	strRef := ir.TypeRef{Name: "string"}

	s.Types["HealthView"] = &ir.TypeDef{
		Name: "HealthView",
		Role: ir.RoleAPIView,
		Fields: []*ir.FieldDef{
			{Name: "ok", TypeRef: ir.TypeRef{Name: "boolean"}, Required: true},
			{Name: "tenantId", TypeRef: strRef, Required: true},
		},
	}
	s.OperationSets = []*ir.OperationSet{
		{
			Name: "Workspace",
			Operations: []*ir.FieldDef{
				{
					Name:       "status",
					HTTPMethod: "GET",
					RestPath:   "/workspace/status",
					TypeRef:    ir.TypeRef{Name: "HealthView"},
					Required:   true,
					Auth:       withIdentity,
				},
			},
		},
	}
	if withWorker {
		s.Workers = []*ir.Worker{
			{
				Name:        "TaskWorker",
				Queue:       "TaskJob",
				Concurrency: 4,
				Grace:       "30s",
			},
		}
	}
	return s
}

func generateTenancyRustFixtures(
	t *testing.T,
	root string,
	mode string,
	sqlite bool,
	withIdentity bool,
	pathSlugKey bool,
	withWorker bool,
	mutateDB ...func(*ir.Schema),
) (*ir.Schema, *ir.Schema, *apigen.APIOutput, *rustrestgen.APIOutput, *envgen.ConfigOutput, string) {
	t.Helper()
	names := naming.Default()
	paths := testpaths.Local(t)
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))

	db := tenancyRustDBSchema(withIdentity, pathSlugKey)
	for _, mutate := range mutateDB {
		mutate(db)
	}
	api := tenancyRustAPISchema(mode, withIdentity, withWorker)

	dbTypesDir := filepath.Join(root, "types", "rust", "saas-db")
	dbOut, err := rustgen.Generate(db, rustgen.Options{
		SchemaName: "saas-db",
		SQLite:     sqlite,
		Naming:     names,
		Clock:      clock,
	})
	if err != nil {
		t.Fatalf("rustgen.Generate DB: %v", err)
	}
	if err := rustgen.SetLocalPaths(dbOut, paths, dbTypesDir); err != nil {
		t.Fatalf("rustgen.SetLocalPaths DB: %v", err)
	}
	if err := rustgen.WriteTypes(dbOut, dbTypesDir); err != nil {
		t.Fatalf("rustgen.WriteTypes DB: %v", err)
	}

	apiTypesDir := filepath.Join(root, "types", "rust", "saas-api")
	apiTypesOut, err := rustgen.Generate(api, rustgen.Options{
		SchemaName:   "saas-api",
		Dependencies: map[string]*ir.Schema{"saas-db": db},
		Naming:       names,
		Clock:        clock,
	})
	if err != nil {
		t.Fatalf("rustgen.Generate API types: %v", err)
	}
	if err := rustgen.SetLocalPaths(apiTypesOut, paths, apiTypesDir); err != nil {
		t.Fatalf("rustgen.SetLocalPaths API types: %v", err)
	}
	if err := rustgen.WriteTypes(apiTypesOut, apiTypesDir); err != nil {
		t.Fatalf("rustgen.WriteTypes API types: %v", err)
	}

	deps := map[string]*ir.Schema{"saas-db": db}
	routes, err := apigen.Generate(api, apigen.Options{
		SchemaName:   "saas-api",
		Dependencies: deps,
		Provider:     sessionauth.Provider{},
		Naming:       names,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}

	apiDir := filepath.Join(root, "api", "saas-api")
	restOpts := rustrestgen.Options{
		SchemaName:   "saas-api",
		Dependencies: deps,
		TypesCrate:   names.RustTypesCrate("saas-api"),
		TypesDir:     apiTypesDir,
		OutputDir:    apiDir,
		Naming:       names,
		Clock:        clock,
	}
	if withIdentity {
		restOpts.AuthDB = db
	}
	rustAPI, err := rustrestgen.Generate(api, routes, restOpts)
	if err != nil {
		t.Fatalf("rustrestgen.Generate: %v", err)
	}
	dbTypesRel, err := naming.RelPath(apiDir, dbTypesDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := rustAPI.SetDeps(rustrestgen.DepsInfo{
		Database:           "saas-db",
		SQLite:             sqlite,
		DatabaseTypesCrate: names.RustTypesCrate("saas-db"),
		DatabaseTypesPath:  dbTypesRel,
	}); err != nil {
		t.Fatalf("SetDeps: %v", err)
	}

	cfg := &envgen.ConfigOutput{
		SchemaName: "saas-api",
		EnvConfig:  true,
		Derived: []envgen.DerivedField{
			{Kind: ir.EdgeSQL, Service: "saas-db", Key: "SAAS_DB"},
		},
	}
	if withIdentity {
		cfg.IdentityField = "SAAS_API_IDENTITY"
	}
	rustAPI.HasEnvConfig = true
	if err := rustrestgen.SetReplacePaths(rustAPI, paths, apiDir); err != nil {
		t.Fatalf("SetReplacePaths: %v", err)
	}
	if err := rustrestgen.WriteAPI(rustAPI, apiDir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}
	if err := envgen.WriteRustConfig(cfg, apiDir); err != nil {
		t.Fatalf("WriteRustConfig: %v", err)
	}

	return db, api, routes, rustAPI, cfg, apiDir
}

func TestTenancyRustServerMainGeneration(t *testing.T) {
	t.Run("host_mode_with_identity_postgres", func(t *testing.T) {
		root := t.TempDir()
		_, _, routes, rustAPI, cfg, apiDir := generateTenancyRustFixtures(
			t, root, ir.TenancyResolveHost, false, true, false, false,
		)
		srvDir := filepath.Join(root, "server", "saas-stack", "saas-server")
		srv, err := servergen.PlanRust(servergen.RustInput{
			Stack:      "saas-stack",
			Server:     "saas-server",
			Dir:        srvDir,
			OutputRoot: root,
			Naming:     naming.Default(),
			Paths:      testpaths.Local(t),
			APIs: []servergen.RustAPIInput{
				{
					Output: rustAPI,
					Routes: routes,
					Config: cfg,
					Dir:    apiDir,
					Implementation: servergen.RustImplementation{
						Crate: "saas-api-impl",
						Lib:   "saas_api_impl",
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("PlanRust: %v", err)
		}
		if err := servergen.WriteRust(srv, srvDir); err != nil {
			t.Fatalf("WriteRust: %v", err)
		}
		mainBytes, err := os.ReadFile(filepath.Join(srvDir, servergen.RustMainFile))
		if err != nil {
			t.Fatal(err)
		}
		mainRS := string(mainBytes)

		for _, want := range []string{
			"StoreTenantHostLookup",
			"StoreTenantKeyLookup",
			"let saas_api_tenancy = saas_api_api::tenancy_config()",
			".with_host_lookup(Arc::new(StoreTenantHostLookup::new(Arc::clone(",
			"&saas_db_identity_store,",
			".with_key_lookup(Arc::new(StoreTenantKeyLookup::new(Arc::clone(",
			"saas_api_tenancy,",
		} {
			if !strings.Contains(mainRS, want) {
				t.Errorf("host+identity main.rs missing %q:\n%s", want, mainRS)
			}
		}
		for _, unwanted := range []string{"PostgresTenantLookup", "SqliteTenantLookup"} {
			if strings.Contains(mainRS, unwanted) {
				t.Errorf("host+identity main.rs should not emit %q:\n%s", unwanted, mainRS)
			}
		}
	})

	t.Run("host_mode_with_db_lookup_postgres", func(t *testing.T) {
		root := t.TempDir()
		_, _, routes, rustAPI, cfg, apiDir := generateTenancyRustFixtures(
			t, root, ir.TenancyResolveHost, false, false, false, false,
		)
		srvDir := filepath.Join(root, "server", "saas-stack", "saas-server")
		srv, err := servergen.PlanRust(servergen.RustInput{
			Stack:      "saas-stack",
			Server:     "saas-server",
			Dir:        srvDir,
			OutputRoot: root,
			Naming:     naming.Default(),
			Paths:      testpaths.Local(t),
			APIs: []servergen.RustAPIInput{
				{
					Output: rustAPI,
					Routes: routes,
					Config: cfg,
					Dir:    apiDir,
					Implementation: servergen.RustImplementation{
						Crate: "saas-api-impl",
						Lib:   "saas_api_impl",
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("PlanRust: %v", err)
		}
		if err := servergen.WriteRust(srv, srvDir); err != nil {
			t.Fatalf("WriteRust: %v", err)
		}
		mainBytes, err := os.ReadFile(filepath.Join(srvDir, servergen.RustMainFile))
		if err != nil {
			t.Fatal(err)
		}
		mainRS := string(mainBytes)

		for _, want := range []string{
			"use superschematic_http_runtime::tenancy::{self, TenantError, TenantHostLookup, TenantKeyLookup};",
			"struct PostgresTenantLookup",
			"impl TenantHostLookup for PostgresTenantLookup",
			"impl TenantKeyLookup for PostgresTenantLookup",
			"SELECT set_config('app.tenant_bypass', 'on', true)",
			`SELECT CAST(id AS TEXT) FROM workspace WHERE LOWER(host) = LOWER($1) LIMIT 1`,
			"let saas_api_tenancy = saas_api_api::tenancy_config()",
			".with_host_lookup(Arc::clone(&saas_api_tenant_lookup) as Arc<dyn TenantHostLookup>)",
			".with_key_lookup(saas_api_tenant_lookup as Arc<dyn TenantKeyLookup>);",
			"saas_api_api::Implementations::new(saas_api_handlers, saas_api_tenancy)",
		} {
			if !strings.Contains(mainRS, want) {
				t.Errorf("host+db Postgres main.rs missing %q:\n%s", want, mainRS)
			}
		}
	})

	t.Run("path_prefix_mode_with_db_lookup_sqlite", func(t *testing.T) {
		root := t.TempDir()
		_, _, routes, rustAPI, cfg, apiDir := generateTenancyRustFixtures(
			t, root, ir.TenancyResolvePathPrefix, true, false, true, false,
		)
		srvDir := filepath.Join(root, "server", "saas-stack", "saas-server")
		srv, err := servergen.PlanRust(servergen.RustInput{
			Stack:      "saas-stack",
			Server:     "saas-server",
			Dir:        srvDir,
			OutputRoot: root,
			Naming:     naming.Default(),
			Paths:      testpaths.Local(t),
			APIs: []servergen.RustAPIInput{
				{
					Output: rustAPI,
					Routes: routes,
					Config: cfg,
					Dir:    apiDir,
					Implementation: servergen.RustImplementation{
						Crate: "saas-api-impl",
						Lib:   "saas_api_impl",
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("PlanRust: %v", err)
		}
		if err := servergen.WriteRust(srv, srvDir); err != nil {
			t.Fatalf("WriteRust: %v", err)
		}
		mainBytes, err := os.ReadFile(filepath.Join(srvDir, servergen.RustMainFile))
		if err != nil {
			t.Fatal(err)
		}
		mainRS := string(mainBytes)

		for _, want := range []string{
			"use superschematic_http_runtime::orm;",
			"struct SqliteTenantLookup",
			"impl TenantHostLookup for SqliteTenantLookup",
			"impl TenantKeyLookup for SqliteTenantLookup",
			"host_query: None,",
			`SELECT CAST(slug AS TEXT) FROM workspace WHERE CAST(slug AS TEXT) = ?1 LIMIT 1`,
			".read_async(move |conn| -> Result<Option<String>, orm::Error>",
			"saas_api_api::Implementations::new(saas_api_handlers, saas_api_tenancy)",
		} {
			if !strings.Contains(mainRS, want) {
				t.Errorf("path-prefix+db SQLite main.rs missing %q:\n%s", want, mainRS)
			}
		}
	})

	t.Run("issuer_claim_mode_without_identity", func(t *testing.T) {
		root := t.TempDir()
		_, _, routes, rustAPI, cfg, apiDir := generateTenancyRustFixtures(
			t, root, ir.TenancyResolveIssuerClaim, false, false, false, false,
		)
		srvDir := filepath.Join(root, "server", "saas-stack", "saas-server")
		srv, err := servergen.PlanRust(servergen.RustInput{
			Stack:      "saas-stack",
			Server:     "saas-server",
			Dir:        srvDir,
			OutputRoot: root,
			Naming:     naming.Default(),
			Paths:      testpaths.Local(t),
			APIs: []servergen.RustAPIInput{
				{
					Output: rustAPI,
					Routes: routes,
					Config: cfg,
					Dir:    apiDir,
					Implementation: servergen.RustImplementation{
						Crate: "saas-api-impl",
						Lib:   "saas_api_impl",
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("PlanRust: %v", err)
		}
		if err := servergen.WriteRust(srv, srvDir); err != nil {
			t.Fatalf("WriteRust: %v", err)
		}
		mainBytes, err := os.ReadFile(filepath.Join(srvDir, servergen.RustMainFile))
		if err != nil {
			t.Fatal(err)
		}
		mainRS := string(mainBytes)

		for _, want := range []string{
			"let saas_api_tenancy = saas_api_api::tenancy_config();",
			"saas_api_api::Implementations::new(saas_api_handlers, saas_api_tenancy)",
		} {
			if !strings.Contains(mainRS, want) {
				t.Errorf("issuer-claim main.rs missing %q:\n%s", want, mainRS)
			}
		}
		for _, unwanted := range []string{"PostgresTenantLookup", "SqliteTenantLookup", "StoreTenantHostLookup"} {
			if strings.Contains(mainRS, unwanted) {
				t.Errorf("issuer-claim main.rs should not emit %q:\n%s", unwanted, mainRS)
			}
		}
	})

	t.Run("wired_routes_wrapped_with_tenant_layer", func(t *testing.T) {
		root := t.TempDir()
		_, _, routes, rustAPI, cfg, apiDir := generateTenancyRustFixtures(
			t, root, ir.TenancyResolveHost, false, false, false, false,
		)
		rustAPI.Deps.Wiring = &rustrestgen.DepsWiring{
			Calendar: true,
		}
		srvDir := filepath.Join(root, "server", "saas-stack", "saas-server")
		srv, err := servergen.PlanRust(servergen.RustInput{
			Stack:      "saas-stack",
			Server:     "saas-server",
			Dir:        srvDir,
			OutputRoot: root,
			Naming:     naming.Default(),
			Paths:      testpaths.Local(t),
			APIs: []servergen.RustAPIInput{
				{
					Output: rustAPI,
					Routes: routes,
					Config: cfg,
					Dir:    apiDir,
					Implementation: servergen.RustImplementation{
						Crate: "saas-api-impl",
						Lib:   "saas_api_impl",
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("PlanRust: %v", err)
		}
		if err := servergen.WriteRust(srv, srvDir); err != nil {
			t.Fatalf("WriteRust: %v", err)
		}
		mainBytes, err := os.ReadFile(filepath.Join(srvDir, servergen.RustMainFile))
		if err != nil {
			t.Fatal(err)
		}
		mainRS := string(mainBytes)

		if !strings.Contains(mainRS, ".layer(tenancy::tenant_layer(saas_api_implementations.tenancy.clone()))") {
			t.Errorf("wired routes missing tenant_layer wrapper:\n%s", mainRS)
		}
	})
}

func TestTenancyRustWorkerGeneration(t *testing.T) {
	t.Run("postgres_ordinary_worker_tenant_scoped", func(t *testing.T) {
		root := t.TempDir()
		_, _, routes, rustAPI, cfg, apiDir := generateTenancyRustFixtures(
			t, root, ir.TenancyResolveHost, false, false, false, true,
		)
		wDir := filepath.Join(root, "server", "saas-stack", "task-worker")
		srv, err := servergen.PlanRust(servergen.RustInput{
			Stack:      "saas-stack",
			Server:     "task-worker",
			Dir:        wDir,
			OutputRoot: root,
			Naming:     naming.Default(),
			Paths:      testpaths.Local(t),
			Worker:     &servergen.WorkerInput{Name: "TaskWorker", GraceSeconds: 30},
			APIs: []servergen.RustAPIInput{
				{
					Output: rustAPI,
					Routes: routes,
					Config: cfg,
					Dir:    apiDir,
					Implementation: servergen.RustImplementation{
						Crate: "saas-api-impl",
						Lib:   "saas_api_impl",
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("PlanRust Postgres worker: %v", err)
		}
		if !srv.Worker.TenantScoped {
			t.Fatal("expected srv.Worker.TenantScoped == true")
		}
		if err := servergen.WriteRust(srv, wDir); err != nil {
			t.Fatalf("WriteRust: %v", err)
		}
		mainBytes, err := os.ReadFile(filepath.Join(wDir, servergen.RustMainFile))
		if err != nil {
			t.Fatal(err)
		}
		mainRS := string(mainBytes)

		for _, want := range []string{
			"use superschematic_http_runtime::tenancy;",
			"tenancy::current_tenant().ok_or_else(|| -> Failure {",
			"tenancy::scope_tenant(tenant, workers.task_worker(message)).await",
			"worker::run_worker(queue, handle, options, shutdown).await",
		} {
			if !strings.Contains(mainRS, want) {
				t.Errorf("Postgres tenant-scoped worker main.rs missing %q:\n%s", want, mainRS)
			}
		}
	})

	t.Run("sqlite_ordinary_worker_tenant_scoped", func(t *testing.T) {
		root := t.TempDir()
		_, _, routes, rustAPI, cfg, apiDir := generateTenancyRustFixtures(
			t, root, ir.TenancyResolveHost, true, false, false, true,
		)
		wDir := filepath.Join(root, "server", "saas-stack", "task-worker")
		srv, err := servergen.PlanRust(servergen.RustInput{
			Stack:      "saas-stack",
			Server:     "task-worker",
			Dir:        wDir,
			OutputRoot: root,
			Naming:     naming.Default(),
			Paths:      testpaths.Local(t),
			Worker:     &servergen.WorkerInput{Name: "TaskWorker", GraceSeconds: 30},
			APIs: []servergen.RustAPIInput{
				{
					Output: rustAPI,
					Routes: routes,
					Config: cfg,
					Dir:    apiDir,
					Implementation: servergen.RustImplementation{
						Crate: "saas-api-impl",
						Lib:   "saas_api_impl",
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("PlanRust SQLite worker: %v", err)
		}
		if !srv.Worker.TenantScoped {
			t.Fatal("expected srv.Worker.TenantScoped == true")
		}
		if err := servergen.WriteRust(srv, wDir); err != nil {
			t.Fatalf("WriteRust: %v", err)
		}
		mainBytes, err := os.ReadFile(filepath.Join(wDir, servergen.RustMainFile))
		if err != nil {
			t.Fatal(err)
		}
		mainRS := string(mainBytes)

		for _, want := range []string{
			"use superschematic_http_runtime::queue::{QueueDefinition, SqliteQueue};",
			"use superschematic_http_runtime::tenancy;",
			"use superschematic_http_runtime::worker::{self, Options};",
			"let queue = SqliteQueue::<Message>::open(saas_db_pool.path(), definition)",
			"tenancy::current_tenant().ok_or_else(|| -> Failure {",
			"tenancy::scope_tenant(tenant, workers.task_worker(message)).await",
			"worker::run_worker(queue, handle, options, shutdown).await?;",
		} {
			if !strings.Contains(mainRS, want) {
				t.Errorf("SQLite tenant-scoped worker main.rs missing %q:\n%s", want, mainRS)
			}
		}
	})

	behaviorWorkerFixture := func(t *testing.T, sqlite bool) (*servergen.RustServer, string) {
		t.Helper()
		root := t.TempDir()
		_, _, routes, rustAPI, cfg, apiDir := generateTenancyRustFixtures(
			t, root, ir.TenancyResolveHost, sqlite, false, false, false,
		)
		rustAPI.BehaviorWorkers = []rustrestgen.WorkerInfo{
			{
				Name:         "ProjectTimers",
				Concurrency:  2,
				GraceSeconds: 30,
				Behavior: &apigen.BehaviorWorkerInfo{
					Table:                "Project",
					Queues:               []string{"ProjectDeadline", "ProjectChange"},
					DeadlineQueue:        "ProjectDeadline",
					ChangeQueue:          "ProjectChange",
					DeadlineTenantScoped: true,
					ChangeTenantScoped:   true,
				},
				BehaviorQueues: []rustrestgen.BehaviorQueue{
					{
						Queue:   "ProjectDeadline",
						Const:   "PROJECT_DEADLINE_QUEUE",
						Kind:    ir.BehaviorQueueDeadlines,
						Func:    "project_timers_deadlines",
						Handler: "run_project_timers_deadline",
					},
					{
						Queue:   "ProjectChange",
						Const:   "PROJECT_CHANGE_QUEUE",
						Kind:    ir.BehaviorQueueChanges,
						Func:    "project_timers_changes",
						Handler: "run_project_timers_change",
					},
				},
			},
		}
		wDir := filepath.Join(root, "server", "saas-stack", "project-timers")
		srv, err := servergen.PlanRust(servergen.RustInput{
			Stack:      "saas-stack",
			Server:     "project-timers",
			Dir:        wDir,
			OutputRoot: root,
			Naming:     naming.Default(),
			Paths:      testpaths.Local(t),
			Worker:     &servergen.WorkerInput{Name: "ProjectTimers", GraceSeconds: 30},
			APIs: []servergen.RustAPIInput{
				{
					Output: rustAPI,
					Routes: routes,
					Config: cfg,
					Dir:    apiDir,
					Implementation: servergen.RustImplementation{
						Crate: "saas-api-impl",
						Lib:   "saas_api_impl",
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("PlanRust behavior worker (sqlite=%v): %v", sqlite, err)
		}
		if err := servergen.WriteRust(srv, wDir); err != nil {
			t.Fatalf("WriteRust behavior worker (sqlite=%v): %v", sqlite, err)
		}
		mainBytes, err := os.ReadFile(filepath.Join(wDir, servergen.RustMainFile))
		if err != nil {
			t.Fatal(err)
		}
		return srv, string(mainBytes)
	}

	t.Run("postgres_behavior_worker_tenant_scoped", func(t *testing.T) {
		srv, mainRS := behaviorWorkerFixture(t, false)
		if !srv.Worker.HasTenantBehaviorQueue() {
			t.Fatal("expected HasTenantBehaviorQueue() == true")
		}
		for _, want := range []string{
			"use superschematic_http_runtime::tenancy;",
			"use superschematic_http_runtime::worker::{self, Claimed, Options};",
			"move |claimed: Claimed<saas_api_api::database_types::ProjectDeadline>|",
			"move |claimed: Claimed<saas_api_api::database_types::ProjectChange>|",
			"let tenant_id = claimed.tenant_id.as_deref().ok_or_else(|| -> Failure {",
			"let tenant = tenancy::TenantContext::restore_for_worker(tenant_id)?;",
			"tenancy::scope_tenant(tenant, saas_api_api::behaviors::run_project_timers_deadline(&pool, claimed)).await",
			"tenancy::scope_tenant(tenant, saas_api_api::behaviors::run_project_timers_change(&pool, claimed)).await",
		} {
			if !strings.Contains(mainRS, want) {
				t.Errorf("Postgres behavior worker main.rs missing %q:\n%s", want, mainRS)
			}
		}
	})

	t.Run("sqlite_behavior_worker_tenant_scoped", func(t *testing.T) {
		srv, mainRS := behaviorWorkerFixture(t, true)
		if !srv.Worker.HasTenantBehaviorQueue() {
			t.Fatal("expected HasTenantBehaviorQueue() == true")
		}
		for _, want := range []string{
			"use std::time::{Duration, SystemTime};",
			"use superschematic_http_runtime::queue::QueueDefinition;",
			"use superschematic_http_runtime::tenancy;",
			"use superschematic_http_runtime::worker::{self, Claimed, DrainOptions, SqliteWorker, Unit};",
			"use superschematic_http_runtime::{block_on, Shutdown};",
			"let queues = SqliteWorker::new();",
			"let deadlines = QueueDefinition::parse(saas_api_api::database_types::PROJECT_DEADLINE_QUEUE)?;",
			"move |unit: &Unit<'_>, claimed: Claimed<saas_api_api::database_types::ProjectDeadline>, now: SystemTime|",
			"let tenant = tenancy::TenantContext::restore_for_worker(tenant_id)?;",
			"block_on(tenancy::scope_tenant(tenant, async {",
			"saas_api_api::behaviors::run_project_timers_deadline(unit, claimed, now)",
			"saas_api_api::behaviors::run_project_timers_change(unit, claimed, now)",
		} {
			if !strings.Contains(mainRS, want) {
				t.Errorf("SQLite behavior worker main.rs missing %q:\n%s", want, mainRS)
			}
		}
	})
}

// writeEmbeddedTenancy exercises the same API over its SQLite file in a
// single binary. It needs a resolver before constructing Implementations.
func writeEmbeddedTenancy(t *testing.T, root string, api servergen.RustAPIInput) string {
	t.Helper()
	dir := servergen.EmbeddedDir(root, "saas-stack", "Desktop")
	input := servergen.EmbeddedInput{
		Stack: "saas-stack", Environment: "Desktop", Port: 8080, Dir: dir,
		OutputRoot: root, Paths: testpaths.Local(t), Naming: naming.Default(),
		Servers:   []servergen.EmbeddedServerInput{{Name: "saas-server", APIs: []servergen.RustAPIInput{api}}},
		Databases: []servergen.EmbeddedDatabaseInput{{Service: "saas-db", File: "saas.sqlite"}},
		Bound:     []servergen.EmbeddedVariable{{Server: "saas-server", Name: "SAAS_DB_URL", Value: "sqlite:saas.sqlite"}},
	}
	crate, err := servergen.PlanEmbedded(input)
	if err != nil {
		t.Fatal(err)
	}
	if err := servergen.WriteEmbedded(crate, dir); err != nil {
		t.Fatal(err)
	}
	lib, err := os.ReadFile(filepath.Join(dir, servergen.EmbeddedLibFile))
	if err != nil {
		t.Fatal(err)
	}
	code := string(lib)
	resolve := strings.Index(code, "let saas_api_tenancy = saas_api_api::tenancy_config()")
	build := strings.Index(code, "saas_api_api::Implementations::new(")
	if resolve < 0 || build <= resolve || !strings.Contains(code[build:], "saas_api_tenancy") {
		t.Fatal("embedded server must construct the tenant resolver before passing it to the implementation")
	}
	return dir
}

func TestEmbeddedRustTenancy(t *testing.T) {
	root := t.TempDir()
	_, _, routes, api, cfg, dir := generateTenancyRustFixtures(t, root, ir.TenancyResolveHost, true, false, false, false)
	writeEmbeddedTenancy(t, root, servergen.RustAPIInput{
		Output: api, Routes: routes, Config: cfg, Dir: dir,
		Implementation: servergen.RustImplementation{Crate: "saas-api-impl", Lib: "saas_api_impl"},
	})
}

func TestTenancyRustServerAndWorkerCargoCheck(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live Rust cargo check in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping live Rust cargo check")
	}

	paths := testpaths.Local(t)
	lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("read Cargo.lock: %v", err)
	}
	sharedTarget := os.Getenv("CARGO_TARGET_DIR")
	if sharedTarget == "" {
		sharedTarget = filepath.Join(t.TempDir(), "cargo-target")
	}

	checkCase := func(t *testing.T, name string, mode string, sqlite bool, withIdentity bool, withWorker bool, buildWorker bool) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			_, _, routes, rustAPI, cfg, apiDir := generateTenancyRustFixtures(
				t, root, mode, sqlite, withIdentity, false, withWorker,
			)
			implDir := filepath.Join(root, "services", "saas-api", "rust")
			if _, err := rustrestgen.WriteImplementationScaffold(rustAPI, implDir, apiDir, paths, naming.Default()); err != nil {
				t.Fatalf("WriteImplementationScaffold: %v", err)
			}
			implInfo, err := servergen.ReadRustImplementation(naming.Default(), "saas-api", implDir)
			if err != nil {
				t.Fatalf("ReadRustImplementation: %v", err)
			}

			in := servergen.RustInput{
				Stack:      "saas-stack",
				Server:     "saas-server",
				Dir:        filepath.Join(root, "server", "saas-stack", "saas-server"),
				OutputRoot: root,
				Naming:     naming.Default(),
				Paths:      paths,
				APIs: []servergen.RustAPIInput{
					{
						Output:         rustAPI,
						Routes:         routes,
						Config:         cfg,
						Dir:            apiDir,
						Implementation: implInfo,
					},
				},
			}
			if buildWorker {
				in.Server = "task-worker"
				in.Dir = filepath.Join(root, "server", "saas-stack", "task-worker")
				in.Worker = &servergen.WorkerInput{Name: "TaskWorker", GraceSeconds: 30}
			}

			srv, err := servergen.PlanRust(in)
			if err != nil {
				t.Fatalf("PlanRust: %v", err)
			}
			for _, m := range srv.Mirrors {
				if err := servergen.WriteRustMirror(m); err != nil {
					t.Fatalf("WriteRustMirror: %v", err)
				}
			}
			if err := servergen.WriteRust(srv, in.Dir); err != nil {
				t.Fatalf("WriteRust: %v", err)
			}
			relMember, err := filepath.Rel(root, in.Dir)
			if err != nil {
				t.Fatal(err)
			}
			members := codegen.QuoteTOML(filepath.ToSlash(relMember))
			if sqlite && !buildWorker {
				binary := writeEmbeddedTenancy(t, root, in.APIs[0])
				rel, err := filepath.Rel(root, binary)
				if err != nil {
					t.Fatal(err)
				}
				members += ", " + codegen.QuoteTOML(filepath.ToSlash(rel))
			}
			wsManifest := "[workspace]\nresolver = \"2\"\nmembers = [" + members + "]\n"
			if err := os.WriteFile(filepath.Join(root, "Cargo.toml"), []byte(wsManifest), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "Cargo.lock"), lock, 0o644); err != nil {
				t.Fatal(err)
			}

			cmd := exec.Command(cargo, "check", "--quiet", "--workspace")
			cmd.Dir = root
			cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+sharedTarget)
			if out, err := cmd.CombinedOutput(); err != nil {
				mainBytes, _ := os.ReadFile(filepath.Join(in.Dir, servergen.RustMainFile))
				t.Fatalf("cargo check failed: %v\n%s\n--- main.rs ---\n%s", err, out, mainBytes)
			}
		})
	}

	checkCase(t, "postgres_server_db_lookup", ir.TenancyResolveHost, false, false, false, false)
	checkCase(t, "postgres_server_identity_lookup", ir.TenancyResolveHost, false, true, false, false)
	checkCase(t, "sqlite_server_db_lookup", ir.TenancyResolveHost, true, false, false, false)
	checkCase(t, "sqlite_server_identity_lookup", ir.TenancyResolveHost, true, true, false, false)
	checkCase(t, "postgres_worker_tenant_scoped", ir.TenancyResolveHost, false, false, true, true)
	checkCase(t, "sqlite_worker_tenant_scoped", ir.TenancyResolveHost, true, false, true, true)
}

// TestRustTenancyQueriesQuoteIdentifiers: the tenant lookups' SQL quotes
// each identifier as the SQL generators do, a reserved word or a mixed-case
// name in double quotes with its own quotes doubled, so no name reads as
// more of the statement (#1223).
func TestRustTenancyQueriesQuoteIdentifiers(t *testing.T) {
	api := &servergen.RustAPI{TenantTableSQL: "user", TenantKeyColumn: `Key"x`, TenantHostColumn: "host"}
	if got, want := api.TenancyHostQuery(), `SELECT CAST("Key""x" AS TEXT) FROM "user" WHERE LOWER(host) = LOWER($1) LIMIT 1`; got != want {
		t.Errorf("TenancyHostQuery() = %s, want %s", got, want)
	}
	if got, want := api.TenancyKeyQuery(), `SELECT CAST("Key""x" AS TEXT) FROM "user" WHERE CAST("Key""x" AS TEXT) = $1 LIMIT 1`; got != want {
		t.Errorf("TenancyKeyQuery() = %s, want %s", got, want)
	}
}

// TestTenancyRustLookupUsesTableName holds the Rust tenant lookup to the
// tenant table's SQL name, the name @table gives it (D85), not its type
// name in snake case.
func TestTenancyRustLookupUsesTableName(t *testing.T) {
	root := t.TempDir()
	_, _, routes, rustAPI, cfg, apiDir := generateTenancyRustFixtures(
		t, root, ir.TenancyResolveHost, false, false, false, false,
		func(db *ir.Schema) { db.Types["Workspace"].SQLName = "tenant_workspaces" },
	)
	if got, want := routes.TenantTableSQL, "tenant_workspaces"; got != want {
		t.Fatalf("routes.TenantTableSQL = %q, want %q", got, want)
	}
	srvDir := filepath.Join(root, "server", "saas-stack", "saas-server")
	srv, err := servergen.PlanRust(servergen.RustInput{
		Stack:      "saas-stack",
		Server:     "saas-server",
		Dir:        srvDir,
		OutputRoot: root,
		Naming:     naming.Default(),
		Paths:      testpaths.Local(t),
		APIs: []servergen.RustAPIInput{
			{
				Output: rustAPI,
				Routes: routes,
				Config: cfg,
				Dir:    apiDir,
				Implementation: servergen.RustImplementation{
					Crate: "saas-api-impl",
					Lib:   "saas_api_impl",
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("PlanRust: %v", err)
	}
	if err := servergen.WriteRust(srv, srvDir); err != nil {
		t.Fatalf("WriteRust: %v", err)
	}
	mainBytes, err := os.ReadFile(filepath.Join(srvDir, servergen.RustMainFile))
	if err != nil {
		t.Fatal(err)
	}
	mainRS := string(mainBytes)
	if want := `SELECT CAST(id AS TEXT) FROM tenant_workspaces WHERE LOWER(host) = LOWER($1) LIMIT 1`; !strings.Contains(mainRS, want) {
		t.Errorf("main.rs missing %q:\n%s", want, mainRS)
	}
	if strings.Contains(mainRS, "FROM workspace ") {
		t.Errorf("main.rs still reads the tenant from workspace:\n%s", mainRS)
	}
}
