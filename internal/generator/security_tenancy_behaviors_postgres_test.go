package generator

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

func securityPostgresDSN() string {
	for _, env := range []string{
		"SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL",
		"SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL",
		"SUPERSCHEMATIC_RULES_TEST_DATABASE_URL",
	} {
		if dsn := os.Getenv(env); dsn != "" {
			return dsn
		}
	}
	return ""
}

func securityRandomHex(t *testing.T) string {
	t.Helper()
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(buf[:])
}

func securityRoleDSN(t *testing.T, adminDSN, role, password string) string {
	t.Helper()
	u, err := url.Parse(adminDSN)
	if err != nil {
		t.Fatalf("parse Postgres DSN: %v", err)
	}
	u.User = url.UserPassword(role, password)
	return u.String()
}

// stageSecurityService writes a TypeScript-SDL DB + API service pair into a
// temp workspace pointing at the local packages and builds both via
// generator.Run for language (APILanguageGo or APILanguageRust) and dialects.
func stageSecurityServices(
	t *testing.T,
	paths naming.LocalPaths,
	outputRoot string,
	dbName, apiName string,
	dbConfig, dbSchemaTS, apiConfig, apiSchemaTS string,
	language string,
	dialects []any,
) {
	t.Helper()
	stageServices(t, paths, outputRoot, dbName, apiName, dbConfig, dbSchemaTS, apiConfig, apiSchemaTS, func(service string, cfg *schemaconfig.SchemaConfig) {
		switch service {
		case dbName:
			types := map[string]any{"go": map[string]any{"enabled": true}}
			if language == APILanguageRust {
				types["rust"] = map[string]any{"enabled": true}
			}
			cfg.Outputs = map[string]any{
				"types": types,
				"sql":   map[string]any{"dialects": dialects},
			}
		case apiName:
			lang := "go"
			if language == APILanguageRust {
				lang = "rust"
			}
			cfg.Outputs = map[string]any{
				"types": map[string]any{lang: map[string]any{"enabled": true}},
				"api":   map[string]any{"enabled": true, "language": language},
			}
		}
	})
}

// stageServices is stageSecurityServices with configure setting each
// service's outputs, by its name, in place of the language and dialects.
func stageServices(
	t *testing.T,
	paths naming.LocalPaths,
	outputRoot string,
	dbName, apiName string,
	dbConfig, dbSchemaTS, apiConfig, apiSchemaTS string,
	configure func(service string, cfg *schemaconfig.SchemaConfig),
) {
	t.Helper()
	srcRoot := t.TempDir()
	dbDir := filepath.Join(srcRoot, dbName)
	apiDir := filepath.Join(srcRoot, apiName)
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	write := func(path, content string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tsconfig := `{
  "compilerOptions": {
    "target": "ES2022",
    "module": "ESNext",
    "moduleResolution": "Bundler",
    "lib": ["ES2022"],
    "strict": true,
    "strictPropertyInitialization": false,
    "experimentalDecorators": true,
    "emitDecoratorMetadata": false,
    "esModuleInterop": true,
    "skipLibCheck": true,
    "noEmit": true,
    "baseUrl": ".",
    "paths": {
      "@superschematic/api": ["` + filepath.ToSlash(filepath.Join(repoRoot, "packages/api/src/index.ts")) + `"],
      "@superschematic/db": ["` + filepath.ToSlash(filepath.Join(repoRoot, "packages/db/src/index.ts")) + `"],
      "@superschematic/schema": ["` + filepath.ToSlash(filepath.Join(repoRoot, "packages/schema/src/index.ts")) + `"],
      "@superschematic/schema-config": ["` + filepath.ToSlash(filepath.Join(repoRoot, "packages/schema-config/src/index.ts")) + `"],
      "superscalar": ["` + filepath.ToSlash(filepath.Join(repoRoot, "third_party/superscalar/bindings/typescript/src/index.ts")) + `"],
      "@schemas/` + dbName + `": ["` + filepath.ToSlash(filepath.Join(dbDir, "src/index.ts")) + `"]
    }
  },
  "include": ["src/**/*.ts"]
}`
	write(filepath.Join(dbDir, "package.json"), `{"name":"@schemas/`+dbName+`","private":true}`+"\n")
	write(filepath.Join(dbDir, "tsconfig.json"), tsconfig)
	write(filepath.Join(dbDir, "schema.config.json"), dbConfig)
	write(filepath.Join(dbDir, "src", "index.ts"), `export * from "./models.schema";`+"\n")
	write(filepath.Join(dbDir, "src", "models.schema.ts"), dbSchemaTS)

	// {{repo}} in the API's config is the repository's root, relative to
	// the service's directory, as a provider's directory is.
	toRepo, err := filepath.Rel(apiDir, repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(apiDir, "tsconfig.json"), tsconfig)
	write(filepath.Join(apiDir, "schema.config.json"), strings.ReplaceAll(apiConfig, "{{repo}}", filepath.ToSlash(toRepo)))
	write(filepath.Join(apiDir, "src", "index.ts"), `export * from "./api.schema";`+"\n")
	write(filepath.Join(apiDir, "src", "api.schema.ts"), apiSchemaTS)

	dirs := map[string]string{dbName: dbDir, apiName: apiDir}
	for _, service := range []string{dbName, apiName} {
		schema, cfg, err := loader.LoadServiceWithConfig(dirs[service])
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		configure(service, cfg)
		if _, err := Run(schema, cfg, Options{
			OutputRoot: outputRoot,
			Paths:      paths,
			Naming:     naming.Default(),
			Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			LoadDependency: func(name string) (*ir.Schema, error) {
				return loader.LoadService(dirs[name])
			},
			DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
				_, depCfg, err := loader.LoadServiceWithConfig(dirs[name])
				if err != nil {
					return nil, false
				}
				configure(name, depCfg)
				return depCfg, true
			},
		}); err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
	}
}

const (
	secOrdersDBConfig = `{
  "name": "sec-orders-db",
  "kind": "DB",
  "tenancy": {
    "table": "Workspace",
    "defaultScoped": true
  },
  "outputs": {
    "sql": { "dialects": ["postgres"] },
    "types": { "go": { "enabled": true } }
  }
}`
	secOrdersDBSchema = `import { Contact, Identity } from "superscalar";
import {
  AutoGenerate,
  HasMany,
  Relation,
  Rollups,
  Seats,
  User,
  UserRole,
  Workflow,
  key,
  tenant,
  tenantGlobal,
  tenantMembers,
  unique,
} from "@superschematic/db";

@tenant({ hostField: "hostname" })
export abstract class Workspace {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  hostname: string;
  name: string;
}

@tenantMembers()
export abstract class WorkspaceMember {}

export abstract class Account implements User<{ login: "email"; name: "name" }> {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  email: Contact.Email;
  name: string;
}

@tenantGlobal()
export abstract class Role implements UserRole {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  name: string;
  permissions: string[];
}

export abstract class Order
  implements
    Rollups<Order, {
      rollups: {
        items: { schema: "OrderItem"; link: "order"; function: "count" };
      };
    }>,
    Seats<Order, {
      seats: {
        owner: { max: 1; take: "orders.own" };
      };
    }>
{
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
  status: Workflow<{
    states: ["draft", "placed"];
    transitions: [{ from: "draft"; to: "placed"; permission: "orders.place" }];
  }>;
  items: HasMany<OrderItem>;
}

export abstract class OrderItem {
  @key
  id: AutoGenerate<Identity.UUID>;
  order: Relation<Order>;
  name: string;
  status: Workflow<{
    states: ["open", "packed"];
    transitions: [{ from: "open"; to: "packed" }];
  }>;
}
`
	secOrdersAPIConfig = `{
  "name": "sec-orders-api",
  "kind": "API",
  "authDb": "sec-orders-db",
  "dependencies": [
    { "name": "sec-orders-db", "kind": "DB" }
  ],
  "tenancy": {
    "resolve": "host",
    "failClosedOnUnknownHost": true
  },
  "outputs": {
    "api": { "enabled": true, "language": "GO" },
    "types": { "go": { "enabled": true } }
  }
}`
	secOrdersAPISchema = `import { Generic, Identity } from "superscalar";
import {
  Authenticated,
  HttpMethod,
  auth,
  behaviorOperations,
  computed,
  requirePermission,
  rest,
  source,
  tableOperation,
  userSessions,
} from "@superschematic/api";
import { Order, OrderItem } from "@schemas/sec-orders-db";

@source(Order)
export abstract class OrderView {
  id: Identity.UUID;
  title: string;
  status: string;
  @computed("rollups.values")
  summary: Generic.JSON;
}

@source(Order)
export abstract class CreateOrderInput {
  title: string;
}

@source(Order)
export abstract class UpdateOrderInput {
  title?: string;
}

@source(OrderItem)
export abstract class OrderItemView {
  id: Identity.UUID;
  orderId: Identity.UUID;
  name: string;
}

@source(OrderItem)
export abstract class CreateOrderItemInput {
  name: string;
}

@userSessions({ register: true })
export abstract class Auth {}

export class Orders extends Authenticated {
  @rest(HttpMethod.POST, "orders")
  @requirePermission(["orders.write"])
  @tableOperation()
  createOrder(input: CreateOrderInput): OrderView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "orders/{id}")
  @requirePermission(["orders.read"])
  @tableOperation()
  getOrder(id: Identity.UUID): OrderView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "orders/{id}")
  @requirePermission(["orders.write"])
  @tableOperation()
  updateOrder(id: Identity.UUID, input: UpdateOrderInput): OrderView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "orders/{orderId}/items")
  @requirePermission(["orders.write"])
  @tableOperation()
  createOrderItem(orderId: Identity.UUID, input: CreateOrderItemInput): OrderItemView {
    throw new Error("schema declaration only");
  }
}

@behaviorOperations(Order)
@auth
export abstract class OrderActions {}
`
)

// TestSecurityTenancyBehaviorsPostgresEndToEnd verifies Report 1 on Postgres
// for BOTH generated Go and Rust servers under BOTH a superuser connection
// (bypassing RLS) and a NOSUPERUSER NOBYPASSRLS role (enforcing RLS).
func TestSecurityTenancyBehaviorsPostgresEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live Postgres tenancy behaviors security E2E tests in -short mode")
	}
	adminDSN := securityPostgresDSN()
	if adminDSN == "" {
		t.Skip("set SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL to run live Postgres tenancy behaviors security E2E tests")
	}
	paths := testpaths.Local(t)

	t.Run("go", func(t *testing.T) {
		archive := filepath.Join(paths.RulesGo, "lib", runtime.GOOS+"_"+runtime.GOARCH, "libsuperschematic_rules.a")
		if _, err := os.Stat(archive); err != nil {
			t.Skipf("the behaviors' core archive is not staged at %s", archive)
		}
		outputRoot := testpaths.TempDir(t)
		stageSecurityServices(
			t, paths, outputRoot,
			"sec-orders-db", "sec-orders-api",
			secOrdersDBConfig, secOrdersDBSchema, secOrdersAPIConfig, secOrdersAPISchema,
			APILanguageGo, []any{"postgres"},
		)
		apiDir := APIDir(outputRoot, "sec-orders-api")
		if err := os.MkdirAll(filepath.Join(apiDir, "testdata"), 0o755); err != nil {
			t.Fatal(err)
		}
		pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, "sec-orders-db"), "create.sql"), filepath.Join(apiDir, "testdata", "create.sql"))
		if err := os.WriteFile(filepath.Join(apiDir, "tenancy_behaviors_security_test.go"), []byte(secTenancyBehaviorsGoTest), 0o644); err != nil {
			t.Fatal(err)
		}
		env := []string{
			"CGO_LDFLAGS=" + archiveLDFlags(t),
			"SEC_PG_ADMIN_DSN=" + adminDSN,
			"SEC_PG_SCHEMA=sec_tenancy_go_" + securityRandomHex(t),
			"SEC_PG_ROLE=sec_tenancy_go_app_" + securityRandomHex(t),
		}
		for _, args := range [][]string{{"mod", "tidy"}, {"vet", "."}, {"test", "-v", "-count=1", "-run", "TestTenancyBehaviorsSecurity", "."}} {
			goIn(t, apiDir, env, args...)
		}
	})

	t.Run("rust", func(t *testing.T) {
		cargo, err := exec.LookPath("cargo")
		if err != nil {
			t.Skip("cargo not found")
		}
		outputRoot := testpaths.TempDir(t)
		stageSecurityServices(
			t, paths, outputRoot,
			"sec-orders-db", "sec-orders-api",
			secOrdersDBConfig, secOrdersDBSchema, secOrdersAPIConfig, secOrdersAPISchema,
			APILanguageRust, []any{"postgres"},
		)
		apiDir := APIDir(outputRoot, "sec-orders-api")
		dbTypesDir := TypesDir(outputRoot, "rust", "sec-orders-db")
		crateDir := filepath.Join(outputRoot, "server", "sec-tenancy-behaviors")
		for _, dir := range []string{"src", "tests"} {
			if err := os.MkdirAll(filepath.Join(crateDir, dir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, "sec-orders-db"), "create.sql"), filepath.Join(crateDir, "create.sql"))
		lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
		if err != nil {
			t.Fatal(err)
		}
		manifest := fmt.Sprintf(secTenancyBehaviorsRustManifest,
			naming.Default().RustAPICrate("sec-orders-api"), filepath.ToSlash(apiDir),
			naming.Default().RustTypesCrate("sec-orders-db"), filepath.ToSlash(dbTypesDir),
			filepath.ToSlash(paths.HTTPRuntimeRust),
		)
		for name, content := range map[string]string{
			"Cargo.toml":                      manifest,
			"Cargo.lock":                      string(lock),
			"src/lib.rs":                      "//! Tenancy behaviors security E2E test crate.\n",
			"tests/tenancy_behaviors_test.rs": secTenancyBehaviorsRustTest,
		} {
			if err := os.WriteFile(filepath.Join(crateDir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		target := os.Getenv("CARGO_TARGET_DIR")
		if target == "" {
			target = filepath.Join(outputRoot, "target")
		}
		pgSchema := "sec_tenancy_rs_" + securityRandomHex(t)
		pgRole := "sec_tenancy_rs_app_" + securityRandomHex(t)
		const pgPass = "testpass"
		roleDSN := securityRoleDSN(t, adminDSN, pgRole, pgPass)
		for _, args := range [][]string{
			{"clippy", "--quiet", "--manifest-path", filepath.Join(apiDir, "Cargo.toml"), "--", "-D", "warnings"},
			{"test", "--quiet", "--", "--test-threads=1"},
		} {
			cmd := exec.Command(cargo, args...)
			cmd.Dir = crateDir
			cmd.Env = append(os.Environ(),
				"CARGO_TARGET_DIR="+target,
				"SEC_PG_ADMIN_DSN="+adminDSN,
				"SEC_PG_ROLE_DSN="+roleDSN,
				"SEC_PG_SCHEMA="+pgSchema,
				"SEC_PG_ROLE="+pgRole,
				"SEC_PG_PASS="+pgPass,
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("cargo %s failed: %v\n%s", strings.Join(args, " "), err, out)
			}
			t.Logf("cargo %s:\n%s", args[0], out)
		}
	})
}

const secTenancyBehaviorsGoTest = `package secordersapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/parable-work/superschematic/runtime/http/go/identity"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"go.uber.org/zap"

	api "example.com/schemas/api/sec-orders-api"
	orm "example.com/schemas/orm/sec-orders-db"
	dbtypes "example.com/schemas/types/go/sec-orders-db"
)

func buildRoleDSN(t *testing.T, adminDSN, role, password string) string {
	t.Helper()
	u, err := url.Parse(adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(role, password)
	return u.String()
}

func TestTenancyBehaviorsSecurity(t *testing.T) {
	ctx := context.Background()
	adminDSN := os.Getenv("SEC_PG_ADMIN_DSN")
	pgSchema := os.Getenv("SEC_PG_SCHEMA")
	pgRole := os.Getenv("SEC_PG_ROLE")
	const pgPass = "testpass"
	ddl, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}

	adminPool, err := pgxpool.New(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(adminPool.Close)

	if _, err := adminPool.Exec(ctx, "CREATE SCHEMA "+pgSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := adminPool.Exec(ctx, "CREATE ROLE "+pgRole+" LOGIN PASSWORD '"+pgPass+"' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = adminPool.Exec(bg, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1", pgRole)
		_, _ = adminPool.Exec(bg, "DROP SCHEMA IF EXISTS "+pgSchema+" CASCADE")
		_, _ = adminPool.Exec(bg, "DROP OWNED BY "+pgRole)
		_, _ = adminPool.Exec(bg, "DROP ROLE IF EXISTS "+pgRole)
	})

	schemaCfg, err := pgxpool.ParseConfig(adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	schemaCfg.ConnConfig.RuntimeParams["search_path"] = pgSchema + ",public"
	setupPool, err := pgxpool.NewWithConfig(ctx, schemaCfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := setupPool.Exec(ctx, string(ddl)); err != nil {
		setupPool.Close()
		t.Fatalf("apply create.sql: %v", err)
	}
	setupPool.Close()

	for _, stmt := range []string{
		"GRANT USAGE ON SCHEMA " + pgSchema + " TO " + pgRole,
		"GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA " + pgSchema + " TO " + pgRole,
		"GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA " + pgSchema + " TO " + pgRole,
		"GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA " + pgSchema + " TO " + pgRole,
		"ALTER ROLE " + pgRole + " SET search_path TO " + pgSchema + ", public",
	} {
		if _, err := adminPool.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}

	const hostA = "alpha.orders.test"
	const hostB = "beta.orders.test"
	const tenantA = "11111111-1111-4111-8111-111111111111"
	const tenantB = "22222222-2222-4222-8222-222222222222"
	if _, err := adminPool.Exec(ctx, "INSERT INTO "+pgSchema+".workspace (id, hostname, name) VALUES ($1::uuid, $2, $3)", tenantA, hostA, "Tenant A"); err != nil {
		t.Fatal(err)
	}
	if _, err := adminPool.Exec(ctx, "INSERT INTO "+pgSchema+".workspace (id, hostname, name) VALUES ($1::uuid, $2, $3)", tenantB, hostB, "Tenant B"); err != nil {
		t.Fatal(err)
	}

	runScenario := func(t *testing.T, label, dsn, email string) {
		cfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		cfg.ConnConfig.RuntimeParams["search_path"] = pgSchema + ",public"
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)

		var isSuper, canBypassRLS bool
		if err := pool.QueryRow(ctx, "SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user").Scan(&isSuper, &canBypassRLS); err != nil {
			t.Fatal(err)
		}
		if label == "nobypassrls" {
			if isSuper || canBypassRLS {
				t.Fatalf("expected NOSUPERUSER NOBYPASSRLS, got rolsuper=%v rolbypassrls=%v", isSuper, canBypassRLS)
			}
		} else if !isSuper && !canBypassRLS {
			t.Fatalf("expected superuser/BYPASSRLS, got rolsuper=%v rolbypassrls=%v", isSuper, canBypassRLS)
		}

		db, err := orm.ConnectWithPool(pool)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)

		sqlDB := stdlib.OpenDBFromPool(pool)
		t.Cleanup(func() { _ = sqlDB.Close() })
		idStore, err := identity.NewSQLStore(sqlDB, identity.Postgres, []byte(dbtypes.IdentityDescriptor))
		if err != nil {
			t.Fatal(err)
		}
		idSvc, err := api.NewIdentity(idStore, identity.Config{})
		if err != nil {
			t.Fatal(err)
		}

		now := time.Now().UTC()
		role, err := idStore.CreateRole(ctx, "operator_"+label, []string{"orders.read", "orders.write", "orders.place", "orders.own"})
		if err != nil {
			t.Fatal(err)
		}
		pwHash, err := identity.HashPassword("correct-horse-battery-staple", idSvc.Config().Argon2Params())
		if err != nil {
			t.Fatal(err)
		}
		user, err := idStore.CreateUser(ctx, identity.NewUser{Login: email, Name: "Alice", PasswordHash: pwHash, At: now})
		if err != nil {
			t.Fatal(err)
		}
		wsA, _ := dbtypes.ParseIdentityUUID(tenantA)
		wsB, _ := dbtypes.ParseIdentityUUID(tenantB)
		userUUID, _ := dbtypes.ParseIdentityUUID(user.ID)
		if _, err := db.WorkspaceMember.CreateOne(ctx, &dbtypes.WorkspaceMember{Tenant: dbtypes.Workspace{Id: &wsA}, User: dbtypes.Account{Id: &userUUID}}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.WorkspaceMember.CreateOne(ctx, &dbtypes.WorkspaceMember{Tenant: dbtypes.Workspace{Id: &wsB}, User: dbtypes.Account{Id: &userUUID}}); err != nil {
			t.Fatal(err)
		}
		ctxA := orm.WithTenant(ctx, tenancy.NewForTest(tenantA, hostA))
		ctxB := orm.WithTenant(ctx, tenancy.NewForTest(tenantB, hostB))
		if err := idStore.GrantRole(ctxA, user.ID, role.ID, now); err != nil {
			t.Fatal(err)
		}
		if err := idStore.GrantRole(ctxB, user.ID, role.ID, now); err != nil {
			t.Fatal(err)
		}
		issued, err := idSvc.Login(ctx, identity.LoginInput{Login: email, Password: "correct-horse-battery-staple", Session: identity.TransportBearer})
		if err != nil || issued.Result.Token == nil {
			t.Fatalf("login: %v", err)
		}
		token := *issued.Result.Token

		router := chi.NewRouter()
		if err := api.RegisterRoutes(router, api.Config{DB: db, Identity: idSvc, Logger: zap.NewNop()}); err != nil {
			t.Fatal(err)
		}

		call := func(host, method, path string, body any) (int, map[string]any) {
			var payload []byte
			if body != nil {
				payload, _ = json.Marshal(body)
			}
			req := httptest.NewRequest(method, "https://"+host+"/api"+path, bytes.NewReader(payload))
			req.Host = host
			req.Header.Set("Authorization", "Bearer "+token)
			if body != nil {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			var out map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			return rec.Code, out
		}

		// 1. Create order + item + take seat in Tenant A.
		status, body := call(hostA, http.MethodPost, "/orders", map[string]any{"title": "Alpha Order " + label})
		if status != http.StatusOK {
			t.Fatalf("create order: %d %v", status, body)
		}
		orderID := body["data"].(map[string]any)["id"].(string)

		status, body = call(hostA, http.MethodPost, "/orders/"+orderID+"/items", map[string]any{"name": "Widget"})
		if status != http.StatusOK {
			t.Fatalf("create order item: %d %v", status, body)
		}
		status, body = call(hostA, http.MethodPost, "/order/"+orderID+"/seats/take-seat", map[string]any{"seat": "owner"})
		if status != http.StatusOK {
			t.Fatalf("take seat: %d %v", status, body)
		}

		// 2. Verify Tenant A reads succeed.
		status, body = call(hostA, http.MethodGet, "/orders/"+orderID, nil)
		if status != http.StatusOK || body["data"].(map[string]any)["status"] != "draft" {
			t.Fatalf("read order A: %d %v", status, body)
		}
		status, body = call(hostA, http.MethodGet, "/order/"+orderID+"/rollups/view", nil)
		if status != http.StatusOK {
			t.Fatalf("rollups view A: %d %v", status, body)
		}
		status, body = call(hostA, http.MethodPost, "/order/"+orderID+"/seats/list-seats", map[string]any{})
		if status != http.StatusOK {
			t.Fatalf("list seats A: %d %v", status, body)
		}

		// 3. From Tenant B, every table and behavior operation on Tenant A's order MUST answer 404.
		for _, check := range []struct {
			name, method, path string
			body               any
		}{
			{"GET order", http.MethodGet, "/orders/" + orderID, nil},
			{"PATCH order", http.MethodPatch, "/orders/" + orderID, map[string]any{"title": "Hijacked"}},
			{"POST transition", http.MethodPost, "/order/" + orderID + "/status/transition", map[string]any{"to": "placed"}},
			{"GET rollups/view", http.MethodGet, "/order/" + orderID + "/rollups/view", nil},
			{"POST list-seats", http.MethodPost, "/order/" + orderID + "/seats/list-seats", map[string]any{}},
			{"POST take-seat", http.MethodPost, "/order/" + orderID + "/seats/take-seat", map[string]any{"seat": "owner"}},
		} {
			st, b := call(hostB, check.method, check.path, check.body)
			if st != http.StatusNotFound {
				t.Fatalf("%s from Tenant B: status = %d, want 404 (body=%v)", check.name, st, b)
			}
		}

		// 4. Confirm Tenant A's row did NOT move.
		status, body = call(hostA, http.MethodGet, "/orders/"+orderID, nil)
		if status != http.StatusOK || body["data"].(map[string]any)["status"] != "draft" || body["data"].(map[string]any)["title"] != "Alpha Order "+label {
			t.Fatalf("order A mutated across tenants: %d %v", status, body)
		}

		// 5. Legitimate transition in Tenant A succeeds.
		status, body = call(hostA, http.MethodPost, "/order/"+orderID+"/status/transition", map[string]any{"to": "placed"})
		if status != http.StatusOK {
			t.Fatalf("transition order A: %d %v", status, body)
		}
		status, body = call(hostA, http.MethodGet, "/orders/"+orderID, nil)
		if status != http.StatusOK || body["data"].(map[string]any)["status"] != "placed" {
			t.Fatalf("order A after transition: %d %v", status, body)
		}

		// 6. Fail closed when no tenant is active on the ORM behavior store.
		oid, err := dbtypes.ParseIdentityUUID(orderID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.GetOrderRepository().Rollups().View(ctx, oid); err == nil {
			t.Fatal("expected missing tenant error on Rollups().View without tenant context")
		}
	}

	t.Run("superuser", func(t *testing.T) {
		runScenario(t, "superuser", adminDSN, "alice-super@orders.test")
	})
	t.Run("nobypassrls", func(t *testing.T) {
		runScenario(t, "nobypassrls", buildRoleDSN(t, adminDSN, pgRole, pgPass), "alice-rls@orders.test")
	})
}
`

const secTenancyBehaviorsRustManifest = `[package]
name = "sec-tenancy-behaviors"
version = "0.0.0"
edition = "2021"
publish = false

[dev-dependencies]
async-trait = "0.1.89"
axum = "0.8.9"
deadpool-postgres = { version = "0.14.2", default-features = false, features = ["rt_tokio_1"] }
http = "1"
http-body-util = "0.1"
serde_json = "1.0.149"
tokio = { version = "1.52.2", features = ["macros", "rt-multi-thread"] }
tokio-postgres = { version = "0.7.18", features = ["with-uuid-1"] }
tower = { version = "0.5", features = ["util"] }
api = { package = %q, path = %q, features = ["identity-postgres"] }
db = { package = %q, path = %q, features = ["postgres"] }
runtime = { package = "superschematic-http-runtime", path = %q, default-features = false, features = ["server", "postgres", "identity-postgres"] }

[workspace]
`

const secTenancyBehaviorsRustTest = `use std::sync::Arc;
use std::time::{Duration, UNIX_EPOCH};

use api::identity as api_identity;
use api::{build_router, tenancy_config, Handlers, Implementations};
use axum::body::Body;
use deadpool_postgres::{Manager, Pool};
use http::{Method, Request, StatusCode};
use http_body_util::BodyExt;
use runtime::identity::{
    hash_password, parse_uuid, Argon2Params, Config as IdentityConfig, IdentityAuthenticator,
    LoginInput, NewUser, PostgresPool, Store, StoreTenantHostLookup,
};
use serde_json::{json, Value};
use tokio_postgres::NoTls;
use tower::ServiceExt;

const HOST_A: &str = "alpha.orders.test";
const HOST_B: &str = "beta.orders.test";
const TENANT_A: &str = "11111111-1111-4111-8111-111111111111";
const TENANT_B: &str = "22222222-2222-4222-8222-222222222222";

fn pool_for(dsn: &str, schema: &str) -> Pool {
    let sep = if dsn.contains('?') { '&' } else { '?' };
    let scoped = format!("{dsn}{sep}options=-c%20search_path%3D{schema}%2Cpublic");
    let cfg: tokio_postgres::Config = scoped.parse().expect("parse DSN");
    let mgr = Manager::new(cfg, NoTls);
    Pool::builder(mgr).max_size(4).build().expect("build pool")
}

async fn setup_schema(admin_dsn: &str, schema: &str, role: &str, pass: &str) {
    let (client, conn) = tokio_postgres::connect(admin_dsn, NoTls).await.expect("admin connect");
    tokio::spawn(async move { let _ = conn.await; });
    let ddl = include_str!("../create.sql");
    client
        .batch_execute(&format!(
            "CREATE SCHEMA {schema};\n\
             CREATE ROLE {role} LOGIN PASSWORD '{pass}' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;\n\
             SET search_path TO {schema}, public;\n\
             {ddl}\n\
             GRANT USAGE ON SCHEMA {schema} TO {role};\n\
             GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA {schema} TO {role};\n\
             GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA {schema} TO {role};\n\
             GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA {schema} TO {role};\n\
             ALTER ROLE {role} SET search_path TO {schema}, public;\n\
             INSERT INTO workspace (id, hostname, name) VALUES ('{TENANT_A}'::uuid, '{HOST_A}', 'Tenant A');\n\
             INSERT INTO workspace (id, hostname, name) VALUES ('{TENANT_B}'::uuid, '{HOST_B}', 'Tenant B');"
        ))
        .await
        .expect("setup schema and NOBYPASSRLS role");
}

async fn teardown_schema(admin_dsn: &str, schema: &str, role: &str) {
    let (client, conn) = tokio_postgres::connect(admin_dsn, NoTls).await.expect("admin connect");
    tokio::spawn(async move { let _ = conn.await; });
    let _ = client
        .execute("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1", &[&role])
        .await;
    let _ = client
        .batch_execute(&format!(
            "DROP SCHEMA IF EXISTS {schema} CASCADE;\n\
             DROP OWNED BY {role};\n\
             DROP ROLE IF EXISTS {role};"
        ))
        .await;
}

async fn run_scenario(label: &str, dsn: &str, schema: &str, email: &str) {
    let pool = pool_for(dsn, schema);
    {
        let client = pool.get().await.expect("pool conn");
        let row = client
            .query_one("SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user", &[])
            .await
            .expect("inspect role");
        let rolsuper: bool = row.get(0);
        let rolbypassrls: bool = row.get(1);
        if label == "nobypassrls" {
            assert!(!rolsuper && !rolbypassrls, "expected NOSUPERUSER NOBYPASSRLS");
        } else {
            assert!(rolsuper || rolbypassrls, "expected superuser/BYPASSRLS");
        }
    }

    let now = UNIX_EPOCH + Duration::from_secs(1_791_460_800);
    let pg_client = PostgresPool::new(pool.clone());
    let identity_store: Arc<dyn Store> = Arc::new(api_identity::store(pg_client).expect("identity store"));
    let id_cfg = IdentityConfig::parse(
        br#"{
          "password": {"argon2": {"memoryKiB": 64, "iterations": 1, "parallelism": 1}},
          "cookie": {"secure": false},
          "trustedOrigins": ["http://alpha.orders.test", "http://beta.orders.test"]
        }"#,
    )
    .expect("identity config");
    let identity_service = Arc::new(
        api_identity::service(Arc::clone(&identity_store), id_cfg)
            .expect("identity service")
            .with_clock(Arc::new(move || now)),
    );

    let role = identity_store
        .create_role(
            &format!("operator_{label}"),
            &[
                "orders.read".to_owned(),
                "orders.write".to_owned(),
                "orders.place".to_owned(),
                "orders.own".to_owned(),
            ],
        )
        .await
        .expect("create role");
    let pw_hash = hash_password(
        "correct-horse-battery-staple",
        Argon2Params { memory_kib: 64, iterations: 1, parallelism: 1 },
    )
    .expect("hash password");
    let user = identity_store
        .create_user(NewUser {
            login: email.to_owned(),
            name: "Alice".to_owned(),
            password_hash: pw_hash,
            at: now,
        })
        .await
        .expect("create user");
    let user_uuid = parse_uuid(&user.id)
        .expect("parse user uuid")
        .hyphenated()
        .to_string();
    {
        let client = pool.get().await.expect("pool conn");
        for tid in [TENANT_A, TENANT_B] {
            client
                .execute(
                    "INSERT INTO workspace_member (tenant_id, user_id, created_at) VALUES ($1::text::uuid, $2::text::uuid, now())",
                    &[&tid, &user_uuid],
                )
                .await
                .expect("add workspace member");
        }
    }
    identity_store
        .grant_role_in_tenant(TENANT_A, &user.id, &role.id, now)
        .await
        .expect("grant role A");
    identity_store
        .grant_role_in_tenant(TENANT_B, &user.id, &role.id, now)
        .await
        .expect("grant role B");

    let login = identity_service
        .login(&LoginInput {
            login: email.to_owned(),
            password: "correct-horse-battery-staple".to_owned(),
            session: "bearer".to_owned(),
        })
        .await
        .expect("login");
    let token = login.token;

    let authenticator = Arc::new(IdentityAuthenticator::new(Arc::clone(&identity_service)));
    let host_lookup = Arc::new(StoreTenantHostLookup::new(Arc::clone(&identity_store)));
    let tenancy = tenancy_config().with_host_lookup(host_lookup);
    let router = build_router(Implementations::new(
        Handlers {},
        authenticator,
        pool.clone(),
        tenancy,
    ));

    let call = |host: &str, method: Method, path: &str, body: Option<Value>| {
        let router = router.clone();
        let token = token.clone();
        let host = host.to_owned();
        let path = path.to_owned();
        async move {
            let mut req = Request::builder()
                .method(method)
                .uri(format!("/api{path}"))
                .header(http::header::HOST, &host)
                .header(http::header::AUTHORIZATION, format!("Bearer {token}"));
            let req_body = match body {
                Some(v) => {
                    req = req.header(http::header::CONTENT_TYPE, "application/json");
                    Body::from(v.to_string())
                }
                None => Body::empty(),
            };
            let res = router.oneshot(req.body(req_body).unwrap()).await.unwrap();
            let status = res.status();
            let bytes = res.into_body().collect().await.unwrap().to_bytes();
            let parsed = if bytes.is_empty() {
                Value::Null
            } else {
                serde_json::from_slice(&bytes).unwrap_or(Value::Null)
            };
            (status, parsed)
        }
    };

    // 1. Create Order + OrderItem + take seat in Tenant A.
    let (st, created) = call(HOST_A, Method::POST, "/orders", Some(json!({"title": format!("Alpha Order {label}")}))).await;
    assert_eq!(st, StatusCode::OK, "create order: {created}");
    let order_id = created["data"]["id"].as_str().expect("order id").to_owned();

    let (st, item) = call(HOST_A, Method::POST, &format!("/orders/{order_id}/items"), Some(json!({"name": "Widget"}))).await;
    assert_eq!(st, StatusCode::OK, "create item: {item}");

    let (st, seat) = call(HOST_A, Method::POST, &format!("/order/{order_id}/seats/take-seat"), Some(json!({"seat": "owner"}))).await;
    assert_eq!(st, StatusCode::OK, "take seat: {seat}");

    // 2. Verify Tenant A reads succeed.
    let (st, read_a) = call(HOST_A, Method::GET, &format!("/orders/{order_id}"), None).await;
    assert_eq!(st, StatusCode::OK, "read order A: {read_a}");
    assert_eq!(read_a["data"]["status"], json!("draft"));
    assert_eq!(read_a["data"]["summary"], json!({"items": 1}));

    let (st, rollups_a) = call(HOST_A, Method::GET, &format!("/order/{order_id}/rollups/view"), None).await;
    assert_eq!(st, StatusCode::OK, "rollups view A: {rollups_a}");
    assert_eq!(rollups_a["data"]["values"], json!({"items": 1}));

    let (st, seats_a) = call(HOST_A, Method::POST, &format!("/order/{order_id}/seats/list-seats"), Some(json!({}))).await;
    assert_eq!(st, StatusCode::OK, "list seats A: {seats_a}");
    assert_eq!(seats_a["data"]["items"].as_array().map(|a| a.len()), Some(1));

    // 3. From Tenant B, every operation on Tenant A's order MUST return 404.
    assert_eq!(call(HOST_B, Method::GET, &format!("/orders/{order_id}"), None).await.0, StatusCode::NOT_FOUND);
    assert_eq!(call(HOST_B, Method::PATCH, &format!("/orders/{order_id}"), Some(json!({"title": "Hijacked"}))).await.0, StatusCode::NOT_FOUND);
    assert_eq!(call(HOST_B, Method::POST, &format!("/order/{order_id}/status/transition"), Some(json!({"to": "placed"}))).await.0, StatusCode::NOT_FOUND);
    assert_eq!(call(HOST_B, Method::GET, &format!("/order/{order_id}/rollups/view"), None).await.0, StatusCode::NOT_FOUND);
    assert_eq!(call(HOST_B, Method::POST, &format!("/order/{order_id}/seats/list-seats"), Some(json!({}))).await.0, StatusCode::NOT_FOUND);
    assert_eq!(call(HOST_B, Method::POST, &format!("/order/{order_id}/seats/take-seat"), Some(json!({"seat": "owner"}))).await.0, StatusCode::NOT_FOUND);

    // 4. Confirm Tenant A's row did NOT move.
    let (st, still_draft) = call(HOST_A, Method::GET, &format!("/orders/{order_id}"), None).await;
    assert_eq!(st, StatusCode::OK);
    assert_eq!(still_draft["data"]["status"], json!("draft"));
    assert_eq!(still_draft["data"]["title"], json!(format!("Alpha Order {label}")));

    // 5. Legitimate transition in Tenant A succeeds.
    let (st, moved) = call(HOST_A, Method::POST, &format!("/order/{order_id}/status/transition"), Some(json!({"to": "placed"}))).await;
    assert_eq!(st, StatusCode::OK, "transition A: {moved}");
    assert_eq!(moved["data"]["to"], json!("placed"));
    let (st, after) = call(HOST_A, Method::GET, &format!("/orders/{order_id}"), None).await;
    assert_eq!(st, StatusCode::OK);
    assert_eq!(after["data"]["status"], json!("placed"));
}

#[tokio::test]
async fn tenancy_behaviors_isolated_under_superuser_and_nobypassrls() {
    let admin_dsn = std::env::var("SEC_PG_ADMIN_DSN").expect("SEC_PG_ADMIN_DSN");
    let role_dsn = std::env::var("SEC_PG_ROLE_DSN").expect("SEC_PG_ROLE_DSN");
    let schema = std::env::var("SEC_PG_SCHEMA").expect("SEC_PG_SCHEMA");
    let role = std::env::var("SEC_PG_ROLE").expect("SEC_PG_ROLE");
    let pass = std::env::var("SEC_PG_PASS").expect("SEC_PG_PASS");

    setup_schema(&admin_dsn, &schema, &role, &pass).await;
    let res = tokio::spawn({
        let admin_dsn = admin_dsn.clone();
        let role_dsn = role_dsn.clone();
        let schema = schema.clone();
        async move {
            run_scenario("superuser", &admin_dsn, &schema, "alice-super@orders.test").await;
            run_scenario("nobypassrls", &role_dsn, &schema, "alice-rls@orders.test").await;
        }
    })
    .await;
    teardown_schema(&admin_dsn, &schema, &role).await;
    res.expect("tenancy behaviors scenarios");
}
`
