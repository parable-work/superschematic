package rustrestgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader/identity"
	"github.com/parable-work/superschematic/internal/loader/tenancy"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

func multiTenantTestDBSchema() *ir.Schema {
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

	s.Types["Workspace"] = &ir.TypeDef{
		Name:   "Workspace",
		Role:   ir.RoleDBTable,
		Tenant: &ir.TenantDef{HostField: "host"},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "host", TypeRef: strRef, Required: true, Unique: true},
			{Name: "name", TypeRef: strRef, Required: true},
		},
	}
	s.Types["WorkspaceMember"] = &ir.TypeDef{
		Name:          "WorkspaceMember",
		Role:          ir.RoleDBTable,
		TenantMembers: &ir.TenantMembersDef{},
	}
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

	identity.Expand(s, identity.Options{})
	tenancy.Expand(s)
	tenancy.ExpandPostVerify(s)
	return s
}

func multiTenantTestAPISchema(allowGlobalDB bool) *ir.Schema {
	failClosed := true
	s := ir.NewSchema("saas-api", ir.SchemaKindAPI)
	s.Tenancy = &ir.TenancyConfig{
		Resolve:                 ir.TenancyResolveHost,
		FailClosedOnUnknownHost: &failClosed,
	}
	s.Scalars = map[string]*ir.ScalarDef{
		"Identity.UUID": {
			Name:              "Identity.UUID",
			Primitive:         "string",
			LanguagePrimitive: ir.LanguageString,
			TypeMappings:      map[string]string{"sql": "UUID"},
		},
	}

	uuidRef := ir.TypeRef{Name: "Identity.UUID"}
	strRef := ir.TypeRef{Name: "string"}

	s.Types["StatusView"] = &ir.TypeDef{
		Name: "StatusView",
		Role: ir.RoleAPIView,
		Fields: []*ir.FieldDef{
			{Name: "ok", TypeRef: ir.TypeRef{Name: "boolean"}, Required: true},
			{Name: "label", TypeRef: strRef, Required: true},
		},
	}
	s.Types["WhoamiView"] = &ir.TypeDef{
		Name: "WhoamiView",
		Role: ir.RoleAPIView,
		Fields: []*ir.FieldDef{
			{Name: "tenantId", TypeRef: strRef, Required: true},
			{Name: "host", TypeRef: strRef},
			{Name: "bucketPrefix", TypeRef: strRef, Required: true},
			{Name: "cacheValue", TypeRef: strRef},
		},
	}
	s.Types["ProjectView"] = &ir.TypeDef{
		Name:   "ProjectView",
		Role:   ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "saas-db.Project"},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true},
			{Name: "slug", TypeRef: strRef, Required: true},
			{Name: "title", TypeRef: strRef, Required: true},
		},
	}
	s.Types["CreateProjectInput"] = &ir.TypeDef{
		Name:   "CreateProjectInput",
		Role:   ir.RoleAPIInput,
		Source: &ir.SourceRef{Target: "saas-db.Project"},
		Fields: []*ir.FieldDef{
			{Name: "slug", TypeRef: strRef, Required: true},
			{Name: "title", TypeRef: strRef, Required: true},
		},
	}

	publicSet := &ir.OperationSet{
		Name:                      "PublicInfo",
		Public:                    true,
		PublicAllowTenantGlobalDB: allowGlobalDB,
		Operations: []*ir.FieldDef{
			{
				Name:                      "status",
				HTTPMethod:                "GET",
				RestPath:                  "/public/status",
				TypeRef:                   ir.TypeRef{Name: "StatusView"},
				Required:                  true,
				Public:                    true,
				PublicAllowTenantGlobalDB: allowGlobalDB,
			},
		},
	}

	projectsSet := &ir.OperationSet{
		Name: "Projects",
		Operations: []*ir.FieldDef{
			{
				Name:       "createProject",
				HTTPMethod: "POST",
				RestPath:   "/projects",
				Arguments: []*ir.ArgumentDef{
					{Name: "input", TypeRef: ir.TypeRef{Name: "CreateProjectInput"}, Required: true},
				},
				TypeRef:  ir.TypeRef{Name: "ProjectView"},
				Required: true,
				TableOperation: &ir.TableOperation{
					Kind:     ir.TableOperationCreate,
					Database: "saas-db",
					Type:     "Project",
					Input:    "CreateProjectInput",
				},
			},
			{
				Name:       "getProject",
				HTTPMethod: "GET",
				RestPath:   "/projects/{id}",
				Arguments: []*ir.ArgumentDef{
					{Name: "id", TypeRef: uuidRef, Required: true},
				},
				TypeRef:  ir.TypeRef{Name: "ProjectView"},
				Required: true,
				TableOperation: &ir.TableOperation{
					Kind:     ir.TableOperationRead,
					Database: "saas-db",
					Type:     "Project",
					Key:      "id",
				},
			},
			{
				Name:       "listProjects",
				HTTPMethod: "GET",
				RestPath:   "/projects",
				TypeRef:    ir.TypeRef{Name: "ProjectView", IsArray: true},
				Required:   true,
				Page:       &ir.OperationPage{DefaultLimit: 25, MaxLimit: 100},
				Docs: &ir.OperationDocs{
					Title:         "List projects",
					Description:   "List projects for the current tenant.",
					Capability:    "projects.list",
					Lifecycle:     ir.DocsLifecycleActive,
					Visibility:    ir.DocsVisibilityPublic,
					MappingStatus: ir.DocsMappingStatusMapped,
					ReplayMode:    ir.DocsReplayModeReadOnly,
				},
				MCP: &ir.OperationMCP{
					Handle:     "projects_list_projects",
					Invocation: ir.MCPInvocation{Key: "invocationPolicy", Value: "auto"},
				},
				TableOperation: &ir.TableOperation{
					Kind:     ir.TableOperationList,
					Database: "saas-db",
					Type:     "Project",
				},
			},
		},
	}

	workspaceOpsSet := &ir.OperationSet{
		Name: "WorkspaceOps",
		Operations: []*ir.FieldDef{
			{
				Name:       "whoami",
				HTTPMethod: "GET",
				RestPath:   "/workspace/whoami",
				TypeRef:    ir.TypeRef{Name: "WhoamiView"},
				Required:   true,
				Auth:       true,
				Docs: &ir.OperationDocs{
					Title:         "Who am I",
					Description:   "Return caller and tenant identity.",
					Capability:    "workspace.whoami",
					Lifecycle:     ir.DocsLifecycleActive,
					Visibility:    ir.DocsVisibilityPublic,
					MappingStatus: ir.DocsMappingStatusMapped,
					ReplayMode:    ir.DocsReplayModeReadOnly,
				},
				MCP: &ir.OperationMCP{
					Handle:     "workspace_ops_whoami",
					Invocation: ir.MCPInvocation{Key: "invocationPolicy", Value: "auto"},
				},
			},
			{
				Name:       "failInternal",
				HTTPMethod: "GET",
				RestPath:   "/workspace/fail-internal",
				TypeRef:    ir.TypeRef{Name: "StatusView"},
				Required:   true,
			},
		},
	}

	s.OperationSets = []*ir.OperationSet{publicSet, projectsSet, workspaceOpsSet}
	return s
}

func TestTenancyAPIGenerationAndPublicDepsFence(t *testing.T) {
	db := multiTenantTestDBSchema()
	paths := testpaths.Local(t)
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	names := naming.Default()

	t.Run("default_public_deps_omits_db", func(t *testing.T) {
		root := t.TempDir()
		api := multiTenantTestAPISchema(false)
		apiDir := filepath.Join(root, "api", "saas-api")
		typesDir := filepath.Join(root, "types", "rust", "saas-api")
		dbTypesDir := filepath.Join(root, "types", "rust", "saas-db")
		implDir := filepath.Join(root, "impl", "saas-api")

		opts := Options{
			SchemaName:   "saas-api",
			Dependencies: map[string]*ir.Schema{"saas-db": db},
			TypesCrate:   names.RustTypesCrate("saas-api"),
			TypesDir:     typesDir,
			OutputDir:    apiDir,
			Naming:       names,
			Clock:        clock,
			MCP:          true,
		}
		output, err := generateFrom(api, apiSource{}, opts)
		if err != nil {
			t.Fatalf("generateFrom: %v", err)
		}
		if !output.HasTenancy {
			t.Fatalf("expected HasTenancy=true")
		}
		if output.TenancyMode != ir.TenancyResolveHost {
			t.Errorf("TenancyMode = %q, want %q", output.TenancyMode, ir.TenancyResolveHost)
		}
		if !output.FailClosedOnUnknownHost {
			t.Errorf("FailClosedOnUnknownHost = false, want true")
		}
		if !slices.Contains(output.TenantGlobalTables, "User") {
			t.Errorf("TenantGlobalTables = %v, want to include User", output.TenantGlobalTables)
		}
		for _, forbidden := range []string{"Project", "Workspace", "WorkspaceMember"} {
			if slices.Contains(output.TenantGlobalTables, forbidden) {
				t.Errorf("TenantGlobalTables = %v, MUST NOT include %s", output.TenantGlobalTables, forbidden)
			}
		}
		if !output.IsPublicNamespace("public-info") {
			t.Errorf("expected public-info to be a public namespace (namespaces: %v)", output.Namespaces)
		}
		if output.IsPublicNamespace("workspace-ops") {
			t.Errorf("expected workspace-ops NOT to be a public namespace")
		}

		dbTypesRel, err := naming.RelPath(apiDir, dbTypesDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := output.SetDeps(DepsInfo{
			Database:           "saas-db",
			SQLite:             true,
			DatabaseTypesCrate: names.RustTypesCrate("saas-db"),
			DatabaseTypesPath:  dbTypesRel,
			Buckets:            []DepsBucket{{Service: "uploads", Field: "uploads"}},
			MemoryStores:       []DepsMemoryStore{{Service: "cache", Field: "cache"}},
		}); err != nil {
			t.Fatalf("SetDeps: %v", err)
		}
		if err := SetReplacePaths(output, paths, apiDir); err != nil {
			t.Fatal(err)
		}
		if err := WriteAPI(output, apiDir); err != nil {
			t.Fatalf("WriteAPI: %v", err)
		}
		if _, err := WriteImplementationScaffold(output, implDir, apiDir, paths, names); err != nil {
			t.Fatalf("WriteImplementationScaffold: %v", err)
		}

		depsBytes, err := os.ReadFile(filepath.Join(apiDir, "src", "deps.rs"))
		if err != nil {
			t.Fatal(err)
		}
		depsSrc := string(depsBytes)
		if !strings.Contains(depsSrc, "pub struct PublicDeps {") {
			t.Fatalf("deps.rs missing PublicDeps")
		}
		// Extract PublicDeps struct body and assert it has NO `db` and NO `global_db`.
		start := strings.Index(depsSrc, "pub struct PublicDeps {")
		end := strings.Index(depsSrc[start:], "\n}")
		publicStruct := depsSrc[start : start+end]
		if strings.Contains(publicStruct, "pub db:") {
			t.Errorf("PublicDeps MUST NOT expose db:\n%s", publicStruct)
		}
		if strings.Contains(publicStruct, "pub global_db:") {
			t.Errorf("PublicDeps MUST NOT expose global_db when allowTenantGlobalDb is false:\n%s", publicStruct)
		}
		for _, want := range []string{
			"pub fn public_deps(&self) -> PublicDeps",
			"pub fn memory_store_for(",
			"pub fn cache_for_tenant(",
			"pub fn bucket_for(",
			"pub fn uploads_for_tenant(",
			"pub struct SharedBucket(",
			"tenancy: TenantResolutionConfig",
		} {
			if !strings.Contains(depsSrc, want) {
				t.Errorf("deps.rs missing %q", want)
			}
		}

		// Verify router.rs mounts tenant_layer outermost after openapi_router and MCP.
		routerBytes, err := os.ReadFile(filepath.Join(apiDir, "src", "router.rs"))
		if err != nil {
			t.Fatal(err)
		}
		routerSrc := string(routerBytes)
		idxOpenAPI := strings.Index(routerSrc, ".merge(openapi_router(")
		idxTenantLayer := strings.Index(routerSrc, ".layer(tenant_layer(tenancy))")
		if idxOpenAPI < 0 || idxTenantLayer < 0 || idxTenantLayer < idxOpenAPI {
			t.Errorf("router.rs must mount .layer(tenant_layer(tenancy)) outermost after openapi_router (openapi=%d, tenant=%d)", idxOpenAPI, idxTenantLayer)
		}
		for _, want := range []string{
			"pub const TENANCY_MODE: TenancyMode = TenancyMode::Host;",
			"pub const FAIL_CLOSED_ON_UNKNOWN_HOST: bool = true;",
			"pub fn tenancy_config() -> TenantResolutionConfig",
			"tenant: Option<Extension<TenantContext>>,",
			"ctx = ctx.with_tenant(tenant);",
			"ctx.tenant.clone(),",
		} {
			if !strings.Contains(routerSrc, want) {
				t.Errorf("router.rs missing %q", want)
			}
		}

		// Verify scaffold passes PublicDeps to PublicInfo and full Deps to WorkspaceOps.
		implBytes, err := os.ReadFile(filepath.Join(implDir, "src", "lib.rs"))
		if err != nil {
			t.Fatal(err)
		}
		implSrc := string(implBytes)
		for _, want := range []string{
			"let public_deps = Arc::new(deps.public_deps());",
			"public_info: Arc::new(PublicInfo::new(Arc::clone(&public_deps))),",
			"pub struct PublicInfo {\n    pub deps: Arc<PublicDeps>,\n}",
			"pub struct WorkspaceOps {\n    pub deps: Arc<Deps>,\n}",
		} {
			if !strings.Contains(implSrc, want) {
				t.Errorf("implementation scaffold missing %q\n%s", want, implSrc)
			}
		}
	})

	t.Run("allow_tenant_global_db_exposes_only_global_tables", func(t *testing.T) {
		root := t.TempDir()
		api := multiTenantTestAPISchema(true)
		apiDir := filepath.Join(root, "api", "saas-api")
		typesDir := filepath.Join(root, "types", "rust", "saas-api")
		dbTypesDir := filepath.Join(root, "types", "rust", "saas-db")

		opts := Options{
			SchemaName:   "saas-api",
			Dependencies: map[string]*ir.Schema{"saas-db": db},
			TypesCrate:   names.RustTypesCrate("saas-api"),
			TypesDir:     typesDir,
			OutputDir:    apiDir,
			Naming:       names,
			Clock:        clock,
		}
		output, err := generateFrom(api, apiSource{}, opts)
		if err != nil {
			t.Fatalf("generateFrom: %v", err)
		}
		dbTypesRel, err := naming.RelPath(apiDir, dbTypesDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := output.SetDeps(DepsInfo{
			Database:           "saas-db",
			SQLite:             true,
			DatabaseTypesCrate: names.RustTypesCrate("saas-db"),
			DatabaseTypesPath:  dbTypesRel,
		}); err != nil {
			t.Fatalf("SetDeps: %v", err)
		}
		if err := WriteAPI(output, apiDir); err != nil {
			t.Fatalf("WriteAPI: %v", err)
		}
		depsBytes, err := os.ReadFile(filepath.Join(apiDir, "src", "deps.rs"))
		if err != nil {
			t.Fatal(err)
		}
		depsSrc := string(depsBytes)
		if !strings.Contains(depsSrc, "pub global_db: PublicGlobalDb,") {
			t.Errorf("deps.rs missing global_db on PublicDeps when allowTenantGlobalDb is true")
		}
		if !strings.Contains(depsSrc, "pub fn user(") {
			t.Errorf("PublicGlobalRepositories missing @tenantGlobal table user()")
		}
		if strings.Contains(depsSrc, "pub fn project(") {
			t.Errorf("PublicGlobalRepositories MUST NEVER expose @tenantScoped table project()")
		}
		start := strings.Index(depsSrc, "pub struct PublicDeps {")
		end := strings.Index(depsSrc[start:], "\n}")
		if strings.Contains(depsSrc[start:start+end], "pub db:") {
			t.Errorf("PublicDeps MUST still omit raw db even when global_db is enabled")
		}
	})
}

func TestTenancyAPIRuntimeOnAxumAndHostless(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live Rust Axum tenancy test in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping live Rust Axum tenancy test")
	}

	paths := testpaths.Local(t)
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	names := naming.Default()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	db := multiTenantTestDBSchema()
	api := multiTenantTestAPISchema(true)

	dbTypesDir := filepath.Join(root, "types", "rust", "saas-db")
	apiTypesDir := filepath.Join(root, "types", "rust", "saas-api")
	apiDir := filepath.Join(root, "api", "saas-api")
	implDir := filepath.Join(root, "impl", "saas-api")

	// 1. Generate DB types crate (with SQLite ORM).
	dbOut, err := rustgen.Generate(db, rustgen.Options{
		SchemaName: "saas-db",
		SQLite:     true,
		Naming:     names,
		Clock:      clock,
	})
	if err != nil {
		t.Fatalf("rustgen db: %v", err)
	}
	if err := rustgen.SetLocalPaths(dbOut, paths, dbTypesDir); err != nil {
		t.Fatal(err)
	}
	if err := rustgen.WriteTypes(dbOut, dbTypesDir); err != nil {
		t.Fatalf("WriteTypes db: %v", err)
	}

	// 2. Generate API types crate.
	apiTypesOut, err := rustgen.Generate(api, rustgen.Options{
		SchemaName:   "saas-api",
		Dependencies: map[string]*ir.Schema{"saas-db": db},
		Naming:       names,
		Clock:        clock,
	})
	if err != nil {
		t.Fatalf("rustgen api types: %v", err)
	}
	if err := rustgen.SetLocalPaths(apiTypesOut, paths, apiTypesDir); err != nil {
		t.Fatal(err)
	}
	if err := rustgen.WriteTypes(apiTypesOut, apiTypesDir); err != nil {
		t.Fatalf("WriteTypes api: %v", err)
	}

	// 3. Generate API server crate (with MCP, Deps, PublicDeps, GlobalDb, Bucket, MemoryStore).
	opts := Options{
		SchemaName:   "saas-api",
		Dependencies: map[string]*ir.Schema{"saas-db": db},
		TypesCrate:   apiTypesOut.CrateName,
		TypesDir:     apiTypesDir,
		OutputDir:    apiDir,
		Naming:       names,
		Clock:        clock,
		MCP:          true,
	}
	apiOut, err := generateFrom(api, apiSource{}, opts)
	if err != nil {
		t.Fatalf("generateFrom: %v", err)
	}
	dbTypesRel, err := naming.RelPath(apiDir, dbTypesDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := apiOut.SetDeps(DepsInfo{
		Database:           "saas-db",
		SQLite:             true,
		DatabaseTypesCrate: dbOut.CrateName,
		DatabaseTypesPath:  dbTypesRel,
		Buckets:            []DepsBucket{{Service: "uploads", Field: "uploads"}},
		MemoryStores:       []DepsMemoryStore{{Service: "cache", Field: "cache"}},
	}); err != nil {
		t.Fatalf("SetDeps: %v", err)
	}
	if err := SetReplacePaths(apiOut, paths, apiDir); err != nil {
		t.Fatal(err)
	}
	if err := WriteAPI(apiOut, apiDir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}
	if _, err := WriteImplementationScaffold(apiOut, implDir, apiDir, paths, names); err != nil {
		t.Fatalf("WriteImplementationScaffold: %v", err)
	}

	// 4. Generate SQLite DDL for the multi-tenant DB.
	model, err := sqlmigrate.BuildModel(db, sqlgen.Options{SchemaName: "saas-db"}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("BuildModel SQLite: %v", err)
	}
	ddl, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatalf("CreateSQL SQLite: %v", err)
	}

	// 5. Build integration test crate over the generated API crate.
	crateDir := filepath.Join(root, "server", "tenancy-api-test")
	if err := os.MkdirAll(filepath.Join(crateDir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(crateDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("read Cargo.lock: %v", err)
	}
	manifest := fmt.Sprintf(tenancyAPITestManifest,
		apiOut.CrateName, filepath.ToSlash(apiDir),
		dbOut.CrateName, filepath.ToSlash(dbTypesDir),
		filepath.ToSlash(paths.HTTPRuntimeRust),
	)
	for file, content := range map[string]string{
		"Cargo.toml":           manifest,
		"Cargo.lock":           string(lock),
		"src/lib.rs":           "//! Live multi-tenancy Axum + hostless API test.\n",
		"create.sql":           ddl,
		"tests/tenancy_api.rs": tenancyAPIRustTest,
	} {
		if err := os.WriteFile(filepath.Join(crateDir, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(root, "target")
	}

	// Run live Axum + hostless + MCP + error-boundary tests.
	runCargo := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command(cargo, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("cargo %s in %s failed: %v\n%s", strings.Join(args, " "), dir, err, out)
		}
	}

	runCargo(crateDir, "test", "--quiet")
	// Verify the generated implementation scaffold compiles cleanly with PublicDeps fence.
	runCargo(implDir, "check", "--quiet")
	// Verify the generated API crate compiles without the server feature (hostless mode).
	runCargo(apiDir, "check", "--quiet", "--no-default-features")

	// Verify the Postgres variant (including PublicGlobalDb / PublicGlobalConn / PublicGlobalTx) compiles cleanly.
	apiPgDir := filepath.Join(root, "api", "saas-api-pg")
	apiPgOut, err := generateFrom(api, apiSource{}, Options{
		SchemaName:   "saas-api",
		Dependencies: map[string]*ir.Schema{"saas-db": db},
		TypesCrate:   names.RustTypesCrate("saas-api"),
		TypesDir:     apiTypesDir,
		OutputDir:    apiPgDir,
		Naming:       names,
		Clock:        clock,
		MCP:          true,
	})
	if err != nil {
		t.Fatalf("generateFrom Postgres API: %v", err)
	}
	dbTypesRelPg, err := naming.RelPath(apiPgDir, dbTypesDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := apiPgOut.SetDeps(DepsInfo{
		Database:           "saas-db",
		SQLite:             false,
		DatabaseTypesCrate: names.RustTypesCrate("saas-db"),
		DatabaseTypesPath:  dbTypesRelPg,
		Buckets:            []DepsBucket{{Service: "uploads", Field: "uploads"}},
		MemoryStores:       []DepsMemoryStore{{Service: "cache", Field: "cache"}},
	}); err != nil {
		t.Fatalf("SetDeps Postgres: %v", err)
	}
	if err := SetReplacePaths(apiPgOut, paths, apiPgDir); err != nil {
		t.Fatalf("SetReplacePaths Postgres: %v", err)
	}
	if err := WriteAPI(apiPgOut, apiPgDir); err != nil {
		t.Fatalf("WriteAPI Postgres: %v", err)
	}
	runCargo(apiPgDir, "check", "--quiet")
}

const tenancyAPITestManifest = `[package]
name = "rustrestgen-tenancy-api-test"
version = "0.0.0"
edition = "2021"
publish = false

[dev-dependencies]
async-trait = "0.1.89"
axum = "0.8.9"
http = "1"
http-body-util = "0.1"
serde_json = "1.0.149"
tokio = { version = "1.52.2", features = ["macros", "rt-multi-thread"] }
tower = { version = "0.5", features = ["util"] }
tracing = { version = "0.1.41", default-features = false, features = ["std"] }
api = { package = %q, path = %q }
db = { package = %q, path = %q, features = ["sqlite"] }
runtime = { package = "superschematic-http-runtime", path = %q, default-features = false, features = ["server", "sqlite"] }

[workspace]
`

const tenancyAPIRustTest = `use std::collections::HashMap;
use std::sync::Arc;
use std::time::Duration;

use api::types::{StatusView, WhoamiView};
use api::{
    build_router, tenancy_config, Api, Deps, Handlers, Implementations, PublicDeps,
    PublicInfoImplementation, WorkspaceOpsImplementation,
};
use async_trait::async_trait;
use axum::body::Body;
use http::request::Parts;
use http::{Request, StatusCode};
use http_body_util::BodyExt;
use runtime::bucket::{Body as BucketBody, Bucket, InMemoryBucket, PutOptions};
use runtime::memorystore::{InProcessMemoryStore, MemoryStore, Ref as MemoryRef};
use runtime::orm::sqlite::Database;
use runtime::{ApiError, Authenticator, Bytes, Principal, RequestContext};
use serde_json::{json, Value};
use tower::ServiceExt;

const TENANT_ALPHA: &str = "11111111-1111-4111-8111-111111111111";
const TENANT_BETA: &str = "22222222-2222-4222-8222-222222222222";
const USER_ONE: &str = "33333333-3333-4333-8333-333333333333";

struct TestAuth;

#[async_trait]
impl Authenticator for TestAuth {
    async fn authenticate(&self, parts: &Parts) -> Result<Option<Principal>, ApiError> {
        let Some(val) = parts.headers.get("authorization").and_then(|v| v.to_str().ok()) else {
            return Ok(None);
        };
        if val == "Bearer valid-token" {
            return Ok(Some(Principal::new(USER_ONE, Vec::<String>::new())));
        }
        Ok(None)
    }
}

struct PublicImpl {
    deps: Arc<PublicDeps>,
}

impl PublicImpl {
    fn new(deps: Arc<PublicDeps>) -> Self {
        Self { deps }
    }
}

#[async_trait]
impl PublicInfoImplementation for PublicImpl {
    async fn status(&self, _ctx: RequestContext) -> Result<StatusView, ApiError> {
        let users = self
            .deps
            .global_db
            .read(|repos| {
                let found = repos
                    .user()?
                    .find_many(None, &db::orm::FindOptions::default())?;
                Ok::<usize, db::orm::Error>(found.rows.len())
            })
            .await
            .map_err(|_| ApiError::internal("failed reading global users"))?;
        Ok(StatusView {
            ok: true,
            label: format!("users:{users}"),
        })
    }
}

struct WorkspaceImpl {
    deps: Arc<Deps>,
}

#[async_trait]
impl WorkspaceOpsImplementation for WorkspaceImpl {
    async fn whoami(&self, ctx: RequestContext) -> Result<WhoamiView, ApiError> {
        let tenant = ctx
            .tenant()
            .cloned()
            .ok_or_else(|| ApiError::internal("missing tenant context"))?;
        let bucket = self
            .deps
            .bucket_for(tenant.clone())
            .map_err(|_| ApiError::internal("bucket scope failed"))?;
        let prefix = bucket.prefix().to_owned();
        bucket
            .put("marker.txt", BucketBody::full(Bytes::from(tenant.tenant_id().to_owned())), PutOptions::default())
            .await
            .map_err(|_| ApiError::internal("bucket put failed"))?;

        let store = self
            .deps
            .memory_store_for(tenant.clone())
            .map_err(|_| ApiError::internal("store scope failed"))?;
        let key = MemoryRef::new("greeting", "hits");
        let count = store
            .increment(&key, Duration::from_secs(60))
            .await
            .map_err(|_| ApiError::internal("store increment failed"))?;
        let cache_value = Some(format!("{}={count}", store.name()));

        Ok(WhoamiView {
            tenant_id: tenant.tenant_id().to_owned(),
            host: tenant.host().map(str::to_owned),
            bucket_prefix: prefix,
            cache_value,
        })
    }

    async fn fail_internal(&self, _ctx: RequestContext) -> Result<StatusView, ApiError> {
        Err(ApiError::internal(
            "pq: duplicate key value violates unique constraint \"project_tenant_slug_idx\" DETAIL: Key (tenant_id, slug)=(secret)",
        ))
    }
}

fn parse_uuid(s: &str) -> db::IdentityUUID {
    serde_json::from_value(Value::String(s.to_owned())).expect("uuid")
}

async fn send_router(router: &axum::Router, req: Request<Body>) -> (StatusCode, String, String) {
    let resp = router.clone().oneshot(req).await.expect("router call");
    let status = resp.status();
    let content_type = resp
        .headers()
        .get("content-type")
        .and_then(|v| v.to_str().ok())
        .unwrap_or("")
        .to_owned();
    let bytes = resp.into_body().collect().await.expect("body").to_bytes();
    (status, content_type, String::from_utf8_lossy(&bytes).into_owned())
}

#[tokio::test]
async fn axum_and_hostless_multi_tenant_isolation_and_error_boundary() {
    let dir = std::env::temp_dir().join(format!(
        "rustrestgen-tenancy-api-{}",
        std::process::id()
    ));
    let _ = std::fs::create_dir_all(&dir);
    let db_path = dir.join("saas.sqlite");
    let _ = std::fs::remove_file(&db_path);
    std::fs::File::create(&db_path).expect("create sqlite db file");

    let database = Arc::new(Database::open(&db_path).expect("open sqlite database"));
    database
        .write(|conn| -> Result<(), db::orm::Error> {
            conn.execute_batch(include_str!("../create.sql"))
                .map_err(|e| db::orm::Error::Database(e.to_string()))?;
            let repos = db::orm::sqlite::Repositories::new(conn)?;
            repos.workspace()?.create_one(&db::orm::WorkspaceCreate {
                id: Some(parse_uuid(TENANT_ALPHA)),
                host: "alpha.example.com".to_owned(),
                name: "Alpha".to_owned(),
            })?;
            repos.workspace()?.create_one(&db::orm::WorkspaceCreate {
                id: Some(parse_uuid(TENANT_BETA)),
                host: "beta.example.com".to_owned(),
                name: "Beta".to_owned(),
            })?;
            repos.user()?.create_one(&db::orm::UserCreate {
                id: Some(parse_uuid(USER_ONE)),
                email: "alice@example.com".to_owned(),
                display_name: "Alice".to_owned(),
            })?;
            Ok(())
        })
        .expect("seed database");

    let bucket: Arc<dyn Bucket> = Arc::new(InMemoryBucket::new("uploads"));
    let store: Arc<dyn MemoryStore> = Arc::new(InProcessMemoryStore::new("cache"));
    let deps = Arc::new(Deps {
        db: Arc::clone(&database),
        uploads: Arc::clone(&bucket),
        cache: Arc::clone(&store),
        span: tracing::Span::none(),
    });
    let public_deps = Arc::new(deps.public_deps());

    let handlers = Handlers {
        public_info: Arc::new(PublicImpl::new(public_deps)),
        workspace_ops: Arc::new(WorkspaceImpl {
            deps: Arc::clone(&deps),
        }),
        authenticator: Arc::new(TestAuth),
    };

    let hosts: HashMap<String, String> = HashMap::from([
        ("alpha.example.com".to_owned(), TENANT_ALPHA.to_owned()),
        ("beta.example.com".to_owned(), TENANT_BETA.to_owned()),
    ]);
    let tenancy = tenancy_config().with_host_lookup(Arc::new(hosts));

    let implementations = Implementations::new(handlers, Arc::clone(&database), tenancy);
    let router = build_router(implementations.clone());
    let direct_api = Api::new(implementations);

    // 1. Unknown host fails closed with uniform RFC 9457 404 BEFORE auth, tables, and MCP.
    for (method, path) in [
        ("GET", "/api/projects"),
        ("GET", "/api/workspace/whoami"),
        ("POST", "/api/mcp"),
        ("GET", "/api/public/status"),
    ] {
        let req = Request::builder()
            .method(method)
            .uri(path)
            .header("host", "unknown.example.com")
            .body(Body::empty())
            .unwrap();
        let (status, ct, body) = send_router(&router, req).await;
        assert_eq!(status, StatusCode::NOT_FOUND, "unknown host on {method} {path}: {body}");
        assert!(ct.contains("application/problem+json"), "expected problem+json, got {ct}");
        let parsed: Value = serde_json::from_str(&body).expect("problem json");
        assert_eq!(parsed["code"], "not_found");
        assert_eq!(parsed["detail"], "Not found");
        assert!(!body.contains("unknown.example.com"));
        assert!(!body.contains("tenant"));
    }

    // Missing Host header also returns uniform 404.
    let (status, _, body) = send_router(
        &router,
        Request::builder().method("GET").uri("/api/projects").body(Body::empty()).unwrap(),
    )
    .await;
    assert_eq!(status, StatusCode::NOT_FOUND, "missing host body: {body}");

    // /healthz skips TenantMiddleware (falls through to inner router without problem+json 404).
    let (_, health_ct, _) = send_router(
        &router,
        Request::builder()
            .method("GET")
            .uri("/healthz")
            .header("host", "unknown.example.com")
            .body(Body::empty())
            .unwrap(),
    )
    .await;
    assert!(
        !health_ct.contains("application/problem+json"),
        "/healthz must skip tenant middleware, got content-type {health_ct}"
    );

    // Hostless Api::handle also rejects unknown host with uniform 404 before routes and MCP.
    for (method, path) in [("GET", "/api/projects"), ("POST", "/api/mcp")] {
        let resp = direct_api
            .handle(
                Request::builder()
                    .method(method)
                    .uri(path)
                    .header("host", "unknown.example.com")
                    .body(Bytes::new())
                    .unwrap(),
            )
            .await;
        assert_eq!(resp.status(), StatusCode::NOT_FOUND);
        let parsed: Value = serde_json::from_slice(resp.body()).expect("problem json");
        assert_eq!(parsed["code"], "not_found");
        assert_eq!(parsed["detail"], "Not found");
    }

    // 2. Host A vs Host B isolation on @tableOperation routes.
    let create_body = json!({ "slug": "launch", "title": "Alpha Launch" }).to_string();
    let (status, _, alpha_body) = send_router(
        &router,
        Request::builder()
            .method("POST")
            .uri("/api/projects")
            .header("host", "alpha.example.com")
            .header("content-type", "application/json")
            .body(Body::from(create_body))
            .unwrap(),
    )
    .await;
    assert!(status.is_success(), "alpha create failed ({status}): {alpha_body}");
    let alpha_json: Value = serde_json::from_str(&alpha_body).expect("alpha json");
    let alpha_id = alpha_json["data"]["id"].as_str().expect("alpha id").to_owned();

    // Beta inserts identical @unique slug "launch" without conflict!
    let beta_create_body = json!({ "slug": "launch", "title": "Beta Launch" }).to_string();
    let (status, _, beta_body) = send_router(
        &router,
        Request::builder()
            .method("POST")
            .uri("/api/projects")
            .header("host", "beta.example.com")
            .header("content-type", "application/json")
            .body(Body::from(beta_create_body))
            .unwrap(),
    )
    .await;
    assert!(status.is_success(), "beta create failed ({status}): {beta_body}");

    // Alpha reads its own project; Beta reading Alpha's project fails closed with 404.
    let (status, _, _) = send_router(
        &router,
        Request::builder()
            .method("GET")
            .uri(format!("/api/projects/{alpha_id}"))
            .header("host", "alpha.example.com")
            .body(Body::empty())
            .unwrap(),
    )
    .await;
    assert_eq!(status, StatusCode::OK);

    let (status, _, _) = send_router(
        &router,
        Request::builder()
            .method("GET")
            .uri(format!("/api/projects/{alpha_id}"))
            .header("host", "beta.example.com")
            .body(Body::empty())
            .unwrap(),
    )
    .await;
    assert_eq!(status, StatusCode::NOT_FOUND);

    // Listing projects on Host A sees only Alpha Launch; Host B sees only Beta Launch.
    let (status, _, list_alpha) = send_router(
        &router,
        Request::builder()
            .method("GET")
            .uri("/api/projects")
            .header("host", "alpha.example.com")
            .body(Body::empty())
            .unwrap(),
    )
    .await;
    assert_eq!(status, StatusCode::OK);
    let list_alpha_json: Value = serde_json::from_str(&list_alpha).unwrap();
    assert_eq!(list_alpha_json["data"]["items"].as_array().unwrap().len(), 1);
    assert_eq!(list_alpha_json["data"]["items"][0]["title"], "Alpha Launch");

    let (status, _, list_beta) = send_router(
        &router,
        Request::builder()
            .method("GET")
            .uri("/api/projects")
            .header("host", "beta.example.com")
            .body(Body::empty())
            .unwrap(),
    )
    .await;
    assert_eq!(status, StatusCode::OK);
    let list_beta_json: Value = serde_json::from_str(&list_beta).unwrap();
    assert_eq!(list_beta_json["data"]["items"].as_array().unwrap().len(), 1);
    assert_eq!(list_beta_json["data"]["items"][0]["title"], "Beta Launch");

    // 3. Authenticated custom route receives ctx.tenant() and uses deps.bucket_for / memory_store_for.
    let (status, _, _) = send_router(
        &router,
        Request::builder()
            .method("GET")
            .uri("/api/workspace/whoami")
            .header("host", "alpha.example.com")
            .body(Body::empty())
            .unwrap(),
    )
    .await;
    assert_eq!(status, StatusCode::UNAUTHORIZED);

    for (host, expected_tid) in [
        ("alpha.example.com", TENANT_ALPHA),
        ("beta.example.com", TENANT_BETA),
    ] {
        let (status, _, body) = send_router(
            &router,
            Request::builder()
                .method("GET")
                .uri("/api/workspace/whoami")
                .header("host", host)
                .header("authorization", "Bearer valid-token")
                .body(Body::empty())
                .unwrap(),
        )
        .await;
        assert_eq!(status, StatusCode::OK, "whoami on {host}: {body}");
        let v: Value = serde_json::from_str(&body).unwrap();
        assert_eq!(v["data"]["tenantId"], expected_tid);
        assert_eq!(v["data"]["host"], host);
        assert_eq!(v["data"]["bucketPrefix"], format!("tenants/{expected_tid}/"));
        assert_eq!(v["data"]["cacheValue"], format!("cache@{expected_tid}=1"));
    }

    // 4. @publicRoute handler using PublicDeps.global_db reads global User count cleanly.
    let (status, _, pub_body) = send_router(
        &router,
        Request::builder()
            .method("GET")
            .uri("/api/public/status")
            .header("host", "alpha.example.com")
            .body(Body::empty())
            .unwrap(),
    )
    .await;
    assert_eq!(status, StatusCode::OK, "public status: {pub_body}");
    let pub_json: Value = serde_json::from_str(&pub_body).unwrap();
    assert_eq!(pub_json["data"]["ok"], true);
    assert_eq!(pub_json["data"]["label"], "users:1");

    // 5. MCP /api/mcp propagates TenantContext on tools/call across Host A and Host B.
    let mcp_call = json!({
        "jsonrpc": "2.0",
        "id": 1,
        "method": "tools/call",
        "params": {
            "name": "projects_list_projects",
            "arguments": {}
        }
    })
    .to_string();
    for (host, want_title) in [
        ("alpha.example.com", "Alpha Launch"),
        ("beta.example.com", "Beta Launch"),
    ] {
        let (status, _, body) = send_router(
            &router,
            Request::builder()
                .method("POST")
                .uri("/api/mcp")
                .header("host", host)
                .header("content-type", "application/json")
                .header("accept", "application/json, text/event-stream")
                .header("authorization", "Bearer valid-token")
                .body(Body::from(mcp_call.clone()))
                .unwrap(),
        )
        .await;
        assert_eq!(status, StatusCode::OK, "mcp tools/call on {host}: {body}");
        assert!(body.contains(want_title), "mcp body on {host} missing {want_title}: {body}");
        let other = if want_title == "Alpha Launch" { "Beta Launch" } else { "Alpha Launch" };
        assert!(!body.contains(other), "mcp body on {host} leaked {other}: {body}");
    }

    // 6. Closed error boundary: constraint conflict and 500 internal error leak zero DB/SQL details.
    let dup_body = json!({ "slug": "launch", "title": "Dup Alpha" }).to_string();
    let (status, _, conflict_body) = send_router(
        &router,
        Request::builder()
            .method("POST")
            .uri("/api/projects")
            .header("host", "alpha.example.com")
            .header("content-type", "application/json")
            .body(Body::from(dup_body))
            .unwrap(),
    )
    .await;
    assert_eq!(status, StatusCode::CONFLICT, "expected 409 conflict, got {status}: {conflict_body}");
    for forbidden in ["UNIQUE", "sqlite", "tenant_id", "INSERT", "project_slug", "CONSTRAINT"] {
        assert!(
            !conflict_body.contains(forbidden),
            "conflict response leaked {forbidden:?}: {conflict_body}"
        );
    }

    let (status, _, internal_body) = send_router(
        &router,
        Request::builder()
            .method("GET")
            .uri("/api/workspace/fail-internal")
            .header("host", "alpha.example.com")
            .body(Body::empty())
            .unwrap(),
    )
    .await;
    assert_eq!(status, StatusCode::INTERNAL_SERVER_ERROR);
    let internal_json: Value = serde_json::from_str(&internal_body).unwrap();
    assert_eq!(internal_json["detail"], "An unexpected error occurred");
    for forbidden in ["pq:", "project_tenant_slug_idx", "tenant_id", "secret"] {
        assert!(
            !internal_body.contains(forbidden),
            "500 response leaked {forbidden:?}: {internal_body}"
        );
    }

    let _ = std::fs::remove_dir_all(&dir);
}
`
