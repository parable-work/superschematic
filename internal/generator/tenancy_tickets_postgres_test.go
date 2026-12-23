package generator

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// The tenancy end-to-end case of #1079 and #1080 for generated Go and Rust
// servers on Postgres; tsrestgen's TestTenancyPostgresNumberingTimersAndFiles
// is its TypeScript twin. A tenant-scoped ticket table composes Numbering,
// scoped by a link and across the table, and Timers, whose behaviors keep
// rows of their own at a create; it holds files too.

const (
	tenancyTicketsDBConfig = `{
  "name": "tickets-db",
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
	tenancyTicketsDBSchema = `import { Contact, Identity } from "superscalar";
import {
  AutoGenerate,
  Numbering,
  Relation,
  Timers,
  User,
  UserRole,
  Workflow,
  attachments,
  key,
  queue,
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

// One message per object a file named, once the file is gone.
@queue()
export abstract class FileReleased {}

export abstract class Desk {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;
}

@attachments<Ticket>({ released: FileReleased })
export abstract class Ticket
  implements
    Timers<Ticket, {
      deadlines: {
        expire: { start: { create: true }; afterMs: 3600000; then: { transition: "expired"; from: ["open"] } };
      };
    }>
{
  @key
  id: AutoGenerate<Identity.UUID>;
  desk: Relation<Desk, { onDelete: "RESTRICT" }>;
  title: string;
  number: Numbering<{ format: "{seq}"; scope: { link: "desk" } }>;
  reference: Numbering<{ format: "T-{seq}" }>;
  status: Workflow<{
    states: ["open", "expired"];
    transitions: [{ from: "open"; to: "expired" }];
  }>;
}
`
	tenancyTicketsAPIConfig = `{
  "name": "tickets-api",
  "kind": "API",
  "authDb": "tickets-db",
  "dependencies": [
    { "name": "tickets-db", "kind": "DB" }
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
	tenancyTicketsAPISchema = `import { Identity } from "superscalar";
import {
  Authenticated,
  HttpMethod,
  SortBy,
  paginated,
  requirePermission,
  rest,
  source,
  tableOperation,
  userSessions,
} from "@superschematic/api";
import { Nullable } from "@superschematic/schema";
import { Desk, Ticket } from "@schemas/tickets-db";

@source(Desk)
export abstract class DeskView {
  id: Identity.UUID;
  name: string;
}

@source(Desk)
export abstract class CreateDeskInput {
  name: string;
}

@source(Ticket)
export abstract class TicketView {
  id: Identity.UUID;
  deskId: Identity.UUID;
  title: string;
  status: string;
}

@source(Ticket)
export abstract class CreateTicketInput {
  title: string;
}

@source(Ticket)
export abstract class UpdateTicketInput {
  title: Nullable<string>;
}

@userSessions({ register: true })
export abstract class Auth {}

export class Tickets extends Authenticated {
  @rest(HttpMethod.POST, "desks")
  @requirePermission(["tickets.write"])
  @tableOperation()
  createDesk(input: CreateDeskInput): DeskView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "desks/{deskId}/tickets")
  @requirePermission(["tickets.write"])
  @tableOperation()
  createTicket(deskId: Identity.UUID, input: CreateTicketInput): TicketView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "tickets")
  @requirePermission(["tickets.write"])
  @paginated({ defaultLimit: 1, maxLimit: 1, defaultSort: "title" })
  @tableOperation({ export: true })
  listTickets(sort: SortBy<TicketView, ["title"]>): TicketView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.PATCH, "tickets/{id}")
  @requirePermission(["tickets.write"])
  @tableOperation({ batch: true })
  updateTicket(id: Identity.UUID, input: UpdateTicketInput): TicketView {
    throw new Error("schema declaration only");
  }
}
`
)

// tenancyTicketsRustAPISchema is tenancyTicketsAPISchema with a files
// slot, so the Rust crate holds the file processor's pass,
// files::process_pending_files.
const tenancyTicketsRustAPISchema = tenancyTicketsAPISchema + `
@envVars
@providers({ PREVIEWS: "files" })
export abstract class TicketsApiConfig {
  PREVIEWS: Nullable<string>;
}
`

// TestTenancyTicketsPostgresEndToEnd creates tickets in two tenants through
// generated Go and Rust servers, under a superuser connection and a
// NOSUPERUSER NOBYPASSRLS role (#1079): each create answers 200, each
// tenant counts from 1, and each deadline row is its ticket's tenant's. It
// then runs the file processor's pass once with no tenant, as a job does
// (#1080): one pending file of each tenant is processed, each result
// recorded in its own tenant.
func TestTenancyTicketsPostgresEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live Postgres tenancy tickets E2E tests in -short mode")
	}
	adminDSN := securityPostgresDSN()
	if adminDSN == "" {
		t.Skip("set SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL to run live Postgres tenancy tickets E2E tests")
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
			"tickets-db", "tickets-api",
			tenancyTicketsDBConfig, tenancyTicketsDBSchema, tenancyTicketsAPIConfig, tenancyTicketsAPISchema,
			APILanguageGo, []any{"postgres"},
		)
		apiDir := APIDir(outputRoot, "tickets-api")
		if err := os.MkdirAll(filepath.Join(apiDir, "testdata"), 0o755); err != nil {
			t.Fatal(err)
		}
		pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, "tickets-db"), "create.sql"), filepath.Join(apiDir, "testdata", "create.sql"))
		if err := os.WriteFile(filepath.Join(apiDir, "tenancy_tickets_test.go"), []byte(tenancyTicketsGoTest), 0o644); err != nil {
			t.Fatal(err)
		}
		env := []string{
			"CGO_LDFLAGS=" + archiveLDFlags(t),
			"TK_PG_ADMIN_DSN=" + adminDSN,
			"TK_PG_SCHEMA=tenancy_tickets_go_" + securityRandomHex(t),
			"TK_PG_ROLE=tenancy_tickets_go_app_" + securityRandomHex(t),
		}
		for _, args := range [][]string{{"mod", "tidy"}, {"vet", "."}, {"test", "-v", "-count=1", "-run", "TestTenancyTickets", "."}} {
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
			"tickets-db", "tickets-api",
			tenancyTicketsDBConfig, tenancyTicketsDBSchema,
			// A provider that implements files, which the slot takes.
			strings.Replace(tenancyTicketsAPIConfig, `"tenancy": {`,
				`"providers": ["{{repo}}/examples/runtime-providers/rust/text-preview"],
  "tenancy": {`, 1),
			strings.Replace(tenancyTicketsRustAPISchema, `import { Desk, Ticket } from "@schemas/tickets-db";`,
				`import { Desk, Ticket } from "@schemas/tickets-db";
import { envVars, providers } from "@superschematic/schema-config";`, 1),
			APILanguageRust, []any{"postgres"},
		)
		apiDir := APIDir(outputRoot, "tickets-api")
		dbTypesDir := TypesDir(outputRoot, "rust", "tickets-db")
		crateDir := filepath.Join(outputRoot, "server", "tenancy-tickets")
		for _, dir := range []string{"src", "tests"} {
			if err := os.MkdirAll(filepath.Join(crateDir, dir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, "tickets-db"), "create.sql"), filepath.Join(crateDir, "create.sql"))
		lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
		if err != nil {
			t.Fatal(err)
		}
		manifest := fmt.Sprintf(tenancyTicketsRustManifest,
			naming.Default().RustAPICrate("tickets-api"), filepath.ToSlash(apiDir),
			naming.Default().RustTypesCrate("tickets-db"), filepath.ToSlash(dbTypesDir),
			filepath.ToSlash(paths.HTTPRuntimeRust),
		)
		for name, content := range map[string]string{
			"Cargo.toml":                    manifest,
			"Cargo.lock":                    string(lock),
			"src/lib.rs":                    "//! Tenancy tickets E2E test crate.\n",
			"tests/tenancy_tickets_test.rs": tenancyTicketsRustTest,
		} {
			if err := os.WriteFile(filepath.Join(crateDir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		target := os.Getenv("CARGO_TARGET_DIR")
		if target == "" {
			target = filepath.Join(outputRoot, "target")
		}
		pgRole := "tenancy_tickets_rs_app_" + securityRandomHex(t)
		const pgPass = "testpass"
		clippy := exec.Command(cargo, "clippy", "--quiet", "--manifest-path", filepath.Join(apiDir, "Cargo.toml"), "--", "-D", "warnings")
		clippy.Dir = crateDir
		clippy.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
		if out, err := clippy.CombinedOutput(); err != nil {
			t.Fatalf("cargo clippy of the generated API failed: %v\n%s", err, out)
		}
		cmd := exec.Command(cargo, "test", "--quiet", "--", "--test-threads=1")
		cmd.Dir = crateDir
		cmd.Env = append(os.Environ(),
			"CARGO_TARGET_DIR="+target,
			"TK_PG_ADMIN_DSN="+adminDSN,
			"TK_PG_ROLE_DSN="+securityRoleDSN(t, adminDSN, pgRole, pgPass),
			"TK_PG_SCHEMA=tenancy_tickets_rs_"+securityRandomHex(t),
			"TK_PG_ROLE="+pgRole,
			"TK_PG_PASS="+pgPass,
			// What the API's config loads; the test builds its own pool.
			"TICKETS_DB_DATABASE_URL="+adminDSN,
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("cargo test failed: %v\n%s", err, out)
		}
		t.Logf("cargo test:\n%s", out)
	})
}

const tenancyTicketsGoTest = `package ticketsapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/parable-work/superschematic/runtime/http/go/bucket"
	"github.com/parable-work/superschematic/runtime/http/go/fileprocessing"
	"github.com/parable-work/superschematic/runtime/http/go/identity"
	"github.com/parable-work/superschematic/runtime/http/go/providers"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"go.uber.org/zap"

	api "example.com/schemas/api/tickets-api"
	orm "example.com/schemas/orm/tickets-db"
	dbtypes "example.com/schemas/types/go/tickets-db"
)

// upper reads text, and extracts it upper-cased.
type upper struct{}

func (upper) MediaTypes() []string { return []string{"text/*"} }

func (upper) ExtractText(_ context.Context, file providers.FileInput) (*providers.ExtractedText, error) {
	return &providers.ExtractedText{Text: strings.ToUpper(string(file.Bytes))}, nil
}

func (upper) Preview(context.Context, providers.FileInput, providers.PreviewOptions) (*providers.Preview, error) {
	return nil, nil
}

func TestTenancyTickets(t *testing.T) {
	ctx := context.Background()
	adminDSN := os.Getenv("TK_PG_ADMIN_DSN")
	pgSchema := os.Getenv("TK_PG_SCHEMA")
	pgRole := os.Getenv("TK_PG_ROLE")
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
	admin, err := pgxpool.NewWithConfig(ctx, schemaCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	if _, err := admin.Exec(ctx, string(ddl)); err != nil {
		t.Fatalf("apply create.sql: %v", err)
	}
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

	registry, err := providers.From(providers.Options{
		Slots:  map[string]providers.Interface{"FILES": providers.Files},
		Config: map[string]providers.ConfigValue{"FILES": providers.Text("upper")},
		Definitions: []providers.Definition{providers.MustDefine(providers.Definition{
			Name:       "upper",
			Implements: providers.Files,
			Create: func(context.Context, providers.Settings, providers.Context) (any, error) {
				return upper{}, nil
			},
		})},
	})
	if err != nil {
		t.Fatal(err)
	}

	runScenario := func(t *testing.T, label, dsn, tenantA, tenantB string) {
		hostA := "alpha-" + label + ".tickets.test"
		hostB := "beta-" + label + ".tickets.test"
		for _, ws := range [][2]string{{tenantA, hostA}, {tenantB, hostB}} {
			if _, err := admin.Exec(ctx, "INSERT INTO workspace (id, hostname, name) VALUES ($1::uuid, $2, $2)", ws[0], ws[1]); err != nil {
				t.Fatal(err)
			}
		}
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
		if (label == "nobypassrls") == (isSuper || canBypassRLS) {
			t.Fatalf("%s: rolsuper=%v rolbypassrls=%v", label, isSuper, canBypassRLS)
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
		role, err := idStore.CreateRole(ctx, "agent_"+label, []string{"tickets.write"})
		if err != nil {
			t.Fatal(err)
		}
		pwHash, err := identity.HashPassword("correct-horse-battery-staple", idSvc.Config().Argon2Params())
		if err != nil {
			t.Fatal(err)
		}
		email := "agent-" + label + "@tickets.test"
		user, err := idStore.CreateUser(ctx, identity.NewUser{Login: email, Name: "Agent", PasswordHash: pwHash, At: now})
		if err != nil {
			t.Fatal(err)
		}
		userUUID, _ := dbtypes.ParseIdentityUUID(user.ID)
		for _, tenant := range []string{tenantA, tenantB} {
			ws, _ := dbtypes.ParseIdentityUUID(tenant)
			if _, err := db.WorkspaceMember.CreateOne(ctx, &dbtypes.WorkspaceMember{Tenant: dbtypes.Workspace{Id: &ws}, User: dbtypes.Account{Id: &userUUID}}); err != nil {
				t.Fatal(err)
			}
		}
		if err := idStore.GrantRole(orm.WithTenant(ctx, tenancy.NewForTest(tenantA, hostA)), user.ID, role.ID, now); err != nil {
			t.Fatal(err)
		}
		if err := idStore.GrantRole(orm.WithTenant(ctx, tenancy.NewForTest(tenantB, hostB)), user.ID, role.ID, now); err != nil {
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
		call := func(host, path string, body any) (int, map[string]any) {
			payload, _ := json.Marshal(body)
			req := httptest.NewRequest(http.MethodPost, "https://"+host+"/api"+path, bytes.NewReader(payload))
			req.Host = host
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			var out map[string]any
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			return rec.Code, out
		}

		// #1079: a create on a table with Numbering and Timers, in each tenant.
		desks := map[string]string{}
		for _, d := range [][2]string{{hostA, "Support A"}, {hostB, "Support B"}} {
			status, body := call(d[0], "/desks", map[string]any{"name": d[1]})
			if status != http.StatusOK {
				t.Fatalf("create desk on %s: %d %v", d[0], status, body)
			}
			desks[d[0]] = body["data"].(map[string]any)["id"].(string)
		}
		tickets := map[string]string{}
		for _, tk := range [][2]string{{hostA, "A first"}, {hostA, "A second"}, {hostB, "B first"}} {
			status, body := call(tk[0], "/desks/"+desks[tk[0]]+"/tickets", map[string]any{"title": tk[1]})
			if status != http.StatusOK || body["data"].(map[string]any)["status"] != "open" {
				t.Fatalf("create ticket %q: %d %v", tk[1], status, body)
			}
			tickets[tk[1]] = body["data"].(map[string]any)["id"].(string)
		}

		// #819: a batch reaches the rows of the request's tenant alone. The
		// other tenant's is no row, and one that continues writes the rest.
		batch := map[string]any{"ids": []string{tickets["A first"], tickets["B first"]}, "input": map[string]any{"title": "A first"}}
		status, body := call(hostA, "/tickets/batch-update-ticket", batch)
		if details, _ := body["details"].(map[string]any); status != http.StatusNotFound || !reflect.DeepEqual(details["batch"], map[string]any{"id": tickets["B first"], "index": 1.0}) {
			t.Fatalf("a batch over another tenant's ticket: %d %v", status, body)
		}
		batch["onError"] = "continue"
		status, body = call(hostA, "/tickets/batch-update-ticket", batch)
		if status != http.StatusOK {
			t.Fatalf("a batch that continues: %d %v", status, body)
		}
		if results := body["data"].(map[string]any)["results"].([]any); results[0].(map[string]any)["ok"] != true || results[1].(map[string]any)["problem"].(map[string]any)["status"] != 404.0 {
			t.Fatalf("a batch that continues: %v", results)
		}
		// #820: an export reads the request's tenant on every page.
		for host, want := range map[string][]string{hostA: {"A first", "A second"}, hostB: {"B first"}} {
			req := httptest.NewRequest(http.MethodGet, "https://"+host+"/api/tickets/export-tickets", nil)
			req.Host = host
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			lines := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
			if rec.Code != http.StatusOK || len(lines) != len(want)+1 || lines[len(want)] != fmt.Sprintf("{\"$end\":{\"rows\":%d}}", len(want)) {
				t.Fatalf("the export on %s: %d %v", host, rec.Code, lines)
			}
			for i, title := range want {
				if !strings.Contains(lines[i], "\""+title+"\"") {
					t.Fatalf("the export on %s: line %d is %s, want %q", host, i, lines[i], title)
				}
			}
		}
		rows, err := admin.Query(ctx, "SELECT tenant_id::text, title, number, reference FROM ticket WHERE tenant_id = ANY($1::uuid[]) ORDER BY title", []string{tenantA, tenantB})
		if err != nil {
			t.Fatal(err)
		}
		var got [][4]string
		for rows.Next() {
			var r [4]string
			if err := rows.Scan(&r[0], &r[1], &r[2], &r[3]); err != nil {
				t.Fatal(err)
			}
			got = append(got, r)
		}
		rows.Close()
		want := [][4]string{
			{tenantA, "A first", "1", "T-1"},
			{tenantA, "A second", "2", "T-2"},
			// Each tenant counts from 1, across the table as within a desk.
			{tenantB, "B first", "1", "T-1"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("numbered tickets = %v, want %v", got, want)
		}
		var deadlines, ownTenant int
		if err := admin.QueryRow(ctx, "SELECT count(*), count(*) FILTER (WHERE d.tenant_id = t.tenant_id AND d.name = 'expire' AND d.due_at IS NOT NULL) FROM ticket_timers_deadlines d JOIN ticket t ON t.id = d.ticket_id WHERE t.tenant_id = ANY($1::uuid[])", []string{tenantA, tenantB}).Scan(&deadlines, &ownTenant); err != nil {
			t.Fatal(err)
		}
		if deadlines != 3 || ownTenant != 3 {
			t.Fatalf("deadline rows = %d, in their ticket's tenant = %d; want 3 and 3", deadlines, ownTenant)
		}

		// #1080: one pending file in each tenant, and one pass with no tenant.
		files := bucket.NewMemory("mem")
		want2 := map[string][2]string{}
		for i, f := range [][2]string{{tenantA, "A first"}, {tenantB, "B first"}} {
			key := "attachments/" + label + "-" + string(rune('a'+i))
			text := "file of " + f[1]
			if _, err := files.Put(ctx, key, strings.NewReader(text), bucket.PutOptions{ContentType: "text/plain"}); err != nil {
				t.Fatal(err)
			}
			if _, err := admin.Exec(ctx, "INSERT INTO ticket_attachments (tenant_id, ticket_id, name, media_type, size, content_hash, object_key, state, extraction) SELECT $1::uuid, id, 'notes.txt', 'text/plain', $3, $4, $5, 'ready', 'pending' FROM ticket WHERE tenant_id = $1::uuid AND title = $2",
				f[0], f[1], len(text), strings.Repeat(string(rune('0'+i)), 64), key); err != nil {
				t.Fatal(err)
			}
			want2[key] = [2]string{f[0], strings.ToUpper(text)}
		}
		if _, err := db.Attachments().Pending(ctx, "extraction", 10); err == nil {
			t.Fatal("Pending with no tenant and no bypass should still refuse")
		}
		run, err := fileprocessing.Process(ctx, fileprocessing.Options{Attachments: db.Attachments(), Providers: registry, Bucket: files})
		if err != nil {
			t.Fatalf("Process with no tenant: %v", err)
		}
		if run != (fileprocessing.Run{Extracted: 2}) {
			t.Fatalf("run = %+v, want two extracted", run)
		}
		processed, err := admin.Query(ctx, "SELECT tenant_id::text, object_key, extraction, coalesce(extracted_text, '') FROM ticket_attachments WHERE tenant_id = ANY($1::uuid[])", []string{tenantA, tenantB})
		if err != nil {
			t.Fatal(err)
		}
		seen := 0
		for processed.Next() {
			var tenant, key, state, text string
			if err := processed.Scan(&tenant, &key, &state, &text); err != nil {
				t.Fatal(err)
			}
			if w := want2[key]; state != "done" || tenant != w[0] || text != w[1] {
				t.Fatalf("file %s = %s %s %q, want done in %s with %q", key, tenant, state, text, w[0], w[1])
			}
			seen++
		}
		processed.Close()
		if seen != 2 {
			t.Fatalf("files = %d, want 2", seen)
		}
	}

	t.Run("superuser", func(t *testing.T) {
		runScenario(t, "superuser", adminDSN, "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222")
	})
	t.Run("nobypassrls", func(t *testing.T) {
		u, err := url.Parse(adminDSN)
		if err != nil {
			t.Fatal(err)
		}
		u.User = url.UserPassword(pgRole, pgPass)
		runScenario(t, "nobypassrls", u.String(), "33333333-3333-4333-8333-333333333333", "44444444-4444-4444-8444-444444444444")
	})
}
`

const tenancyTicketsRustManifest = `[package]
name = "tenancy-tickets"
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
tracing = { version = "0.1.41", default-features = false, features = ["std"] }
api = { package = %q, path = %q, features = ["identity-postgres"] }
db = { package = %q, path = %q, features = ["postgres"] }
runtime = { package = "superschematic-http-runtime", path = %q, default-features = false, features = ["server", "postgres", "identity-postgres"] }

[workspace]
`
const tenancyTicketsRustTest = `use std::collections::HashMap;
use std::pin::Pin;
use std::sync::{Arc, Mutex};
use std::task::{Context, Poll};
use std::time::{Duration, UNIX_EPOCH};

use api::identity as api_identity;
use api::{build_router, tenancy_config, Handlers, Implementations};
use async_trait::async_trait;
use axum::body::Body;
use deadpool_postgres::{Manager, Pool};
use http::{Method, Request, StatusCode};
use http_body_util::BodyExt;
use runtime::bucket::{
    Body as BucketBody, Bucket, BucketError, ListOptions, Object, Page, PutOptions, PutResult,
    Reader, SignedUrlOptions, Stream,
};
use runtime::identity::{
    hash_password, parse_uuid, Argon2Params, Config as IdentityConfig, IdentityAuthenticator,
    LoginInput, NewUser, PostgresPool, Store, StoreTenantHostLookup,
};
use runtime::providers::{
    providers_from, ConfigValue, ExtractedText, FileInput, FileProcessor, Preview, PreviewOptions,
    ProviderDefinition, ProviderInstance, Providers, ProvidersOptions, RuntimeInterface,
};
use runtime::BoxError;
use serde_json::{json, Value};
use tokio_postgres::NoTls;
use tower::ServiceExt;

/// A bucket in memory.
#[derive(Default)]
struct MemoryBucket {
    objects: Mutex<HashMap<String, Vec<u8>>>,
}

/// One chunk, then the end.
struct Once(Option<bytes_of::Bytes>);

mod bytes_of {
    pub use axum::body::Bytes;
}

impl Stream for Once {
    type Item = Result<bytes_of::Bytes, BucketError>;
    fn poll_next(mut self: Pin<&mut Self>, _: &mut Context<'_>) -> Poll<Option<Self::Item>> {
        Poll::Ready(self.0.take().map(Ok))
    }
}

#[async_trait]
impl Bucket for MemoryBucket {
    fn name(&self) -> &str {
        "mem"
    }

    async fn put(&self, name: &str, body: BucketBody, options: PutOptions) -> Result<PutResult, BucketError> {
        let bytes = body.as_bytes().cloned().unwrap_or_default().to_vec();
        let size = bytes.len() as u64;
        self.objects.lock().unwrap().insert(name.to_owned(), bytes);
        let object = Object { name: name.to_owned(), size, content_type: options.content_type, updated: None };
        Ok(PutResult { object, created: true })
    }

    async fn head(&self, name: &str) -> Result<Option<Object>, BucketError> {
        Ok(self.objects.lock().unwrap().get(name).map(|bytes| Object {
            name: name.to_owned(),
            size: bytes.len() as u64,
            content_type: None,
            updated: None,
        }))
    }

    async fn get(&self, name: &str) -> Result<Reader, BucketError> {
        let Some(bytes) = self.objects.lock().unwrap().get(name).cloned() else {
            return Err(BucketError::NotFound { bucket: "mem".into(), object: name.into() });
        };
        let object = Object { name: name.to_owned(), size: bytes.len() as u64, content_type: None, updated: None };
        Ok(Reader::new(object, Once(Some(bytes_of::Bytes::from(bytes)))))
    }

    async fn delete(&self, name: &str) -> Result<(), BucketError> {
        self.objects.lock().unwrap().remove(name);
        Ok(())
    }

    async fn list(&self, _options: ListOptions) -> Result<Page, BucketError> {
        Ok(Page::default())
    }

    async fn signed_url(&self, name: &str, _options: SignedUrlOptions) -> Result<String, BucketError> {
        Ok(format!("memory://mem/{name}"))
    }
}

/// A file processor of text: a file's text is its bytes, upper-cased.
struct Upper;

#[async_trait]
impl FileProcessor for Upper {
    fn media_types(&self) -> Vec<String> {
        vec!["text/*".to_owned()]
    }

    async fn extract_text(&self, file: &FileInput) -> Result<Option<ExtractedText>, BoxError> {
        Ok(Some(ExtractedText { text: String::from_utf8_lossy(&file.bytes).to_uppercase(), ..ExtractedText::default() }))
    }

    async fn preview(&self, _file: &FileInput, _options: &PreviewOptions) -> Result<Option<Preview>, BoxError> {
        Ok(None)
    }
}

fn file_processors() -> Providers {
    let mut options = ProvidersOptions::default();
    options.slots.insert("PREVIEWS".to_owned(), "files".to_owned());
    options.config.insert("PREVIEWS".to_owned(), ConfigValue::Text("upper".to_owned()));
    options.definitions.push(ProviderDefinition::new("upper", RuntimeInterface::Files, |_, _| {
        Ok(ProviderInstance::Files(Arc::new(Upper)))
    }));
    providers_from(options).unwrap()
}

fn pool_for(dsn: &str, schema: &str) -> Pool {
    let sep = if dsn.contains('?') { '&' } else { '?' };
    let scoped = format!("{dsn}{sep}options=-c%20search_path%3D{schema}%2Cpublic");
    let cfg: tokio_postgres::Config = scoped.parse().expect("parse DSN");
    Pool::builder(Manager::new(cfg, NoTls)).max_size(4).build().expect("build pool")
}

async fn admin(admin_dsn: &str, schema: &str) -> tokio_postgres::Client {
    let pool_dsn = {
        let sep = if admin_dsn.contains('?') { '&' } else { '?' };
        format!("{admin_dsn}{sep}options=-c%20search_path%3D{schema}%2Cpublic")
    };
    let (client, conn) = tokio_postgres::connect(&pool_dsn, NoTls).await.expect("admin connect");
    tokio::spawn(async move { let _ = conn.await; });
    client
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
             ALTER ROLE {role} SET search_path TO {schema}, public;"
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
        .batch_execute(&format!("DROP SCHEMA IF EXISTS {schema} CASCADE;\nDROP OWNED BY {role};\nDROP ROLE IF EXISTS {role};"))
        .await;
}

async fn run_scenario(label: &str, admin_dsn: &str, dsn: &str, schema: &str, tenant_a: &str, tenant_b: &str) {
    let host_a = format!("alpha-{label}.tickets.test");
    let host_b = format!("beta-{label}.tickets.test");
    let admin = admin(admin_dsn, schema).await;
    for (tenant, host) in [(tenant_a, &host_a), (tenant_b, &host_b)] {
        admin
            .execute("INSERT INTO workspace (id, hostname, name) VALUES ($1::text::uuid, $2, $2)", &[&tenant, &host])
            .await
            .expect("insert workspace");
    }
    let pool = pool_for(dsn, schema);
    {
        let client = pool.get().await.expect("pool conn");
        let row = client
            .query_one("SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user", &[])
            .await
            .expect("inspect role");
        let bypasses: bool = row.get(0);
        assert_eq!(bypasses, label != "nobypassrls", "{label}: the role's RLS bypass");
    }

    let now = UNIX_EPOCH + Duration::from_secs(1_791_460_800);
    let identity_store: Arc<dyn Store> = Arc::new(api_identity::store(PostgresPool::new(pool.clone())).expect("identity store"));
    let id_cfg = IdentityConfig::parse(
        br#"{"password": {"argon2": {"memoryKiB": 64, "iterations": 1, "parallelism": 1}}, "cookie": {"secure": false}}"#,
    )
    .expect("identity config");
    let identity_service = Arc::new(
        api_identity::service(Arc::clone(&identity_store), id_cfg)
            .expect("identity service")
            .with_clock(Arc::new(move || now)),
    );
    let role = identity_store
        .create_role(&format!("agent_{label}"), &["tickets.write".to_owned()])
        .await
        .expect("create role");
    let pw_hash = hash_password("correct-horse-battery-staple", Argon2Params { memory_kib: 64, iterations: 1, parallelism: 1 })
        .expect("hash password");
    let email = format!("agent-{label}@tickets.test");
    let user = identity_store
        .create_user(NewUser { login: email.clone(), name: "Agent".to_owned(), password_hash: pw_hash, at: now })
        .await
        .expect("create user");
    let user_uuid = parse_uuid(&user.id).expect("parse user uuid").hyphenated().to_string();
    for tid in [tenant_a, tenant_b] {
        admin
            .execute(
                "INSERT INTO workspace_member (tenant_id, user_id, created_at) VALUES ($1::text::uuid, $2::text::uuid, now())",
                &[&tid, &user_uuid],
            )
            .await
            .expect("add workspace member");
        identity_store.grant_role_in_tenant(tid, &user.id, &role.id, now).await.expect("grant role");
    }
    let token = identity_service
        .login(&LoginInput { login: email, password: "correct-horse-battery-staple".to_owned(), session: "bearer".to_owned() })
        .await
        .expect("login")
        .token;

    let authenticator = Arc::new(IdentityAuthenticator::new(Arc::clone(&identity_service)));
    let tenancy = tenancy_config().with_host_lookup(Arc::new(StoreTenantHostLookup::new(Arc::clone(&identity_store))));
    let router = build_router(Implementations::new(Handlers {}, authenticator, pool.clone(), tenancy));
    let call = |host: String, path: String, body: Value| {
        let router = router.clone();
        let token = token.clone();
        async move {
            let req = Request::builder()
                .method(Method::POST)
                .uri(format!("/api{path}"))
                .header(http::header::HOST, &host)
                .header(http::header::AUTHORIZATION, format!("Bearer {token}"))
                .header(http::header::CONTENT_TYPE, "application/json")
                .body(Body::from(body.to_string()))
                .unwrap();
            let res = router.oneshot(req).await.unwrap();
            let status = res.status();
            let bytes = res.into_body().collect().await.unwrap().to_bytes();
            (status, serde_json::from_slice::<Value>(&bytes).unwrap_or(Value::Null))
        }
    };

    // #1079: a create on a table with Numbering and Timers, in each tenant.
    let mut desks = HashMap::new();
    for (host, name) in [(&host_a, "Support A"), (&host_b, "Support B")] {
        let (st, desk) = call(host.clone(), "/desks".into(), json!({"name": name})).await;
        assert_eq!(st, StatusCode::OK, "create desk: {desk}");
        desks.insert(host.clone(), desk["data"]["id"].as_str().unwrap().to_owned());
    }
    let mut tickets = HashMap::new();
    for (host, title) in [(&host_a, "A first"), (&host_a, "A second"), (&host_b, "B first")] {
        let (st, ticket) = call(host.clone(), format!("/desks/{}/tickets", desks[host]), json!({"title": title})).await;
        assert_eq!(st, StatusCode::OK, "create ticket {title}: {ticket}");
        assert_eq!(ticket["data"]["status"], json!("open"));
        tickets.insert(title, ticket["data"]["id"].as_str().unwrap().to_owned());
    }

    // #819: a batch reaches the rows of the request's tenant alone. The
    // other tenant's is no row, and one that continues writes the rest.
    let batch = |on_error: &str| json!({"ids": [tickets["A first"], tickets["B first"]], "input": {"title": "A first"}, "onError": on_error});
    let (st, refused) = call(host_a.clone(), "/tickets/batch-update-ticket".into(), batch("abort")).await;
    assert_eq!(st, StatusCode::NOT_FOUND, "a batch over another tenant's ticket: {refused}");
    assert_eq!(refused["details"], json!({"batch": {"id": tickets["B first"], "index": 1}}));
    let (st, part) = call(host_a.clone(), "/tickets/batch-update-ticket".into(), batch("continue")).await;
    assert_eq!(st, StatusCode::OK, "a batch that continues: {part}");
    let results = &part["data"]["results"];
    assert_eq!((&results[0]["ok"], &results[1]["ok"], &results[1]["problem"]["status"]), (&json!(true), &json!(false), &json!(404)));
    // #820: an export reads the request's tenant on every page.
    for (host, want) in [(&host_a, vec!["A first", "A second"]), (&host_b, vec!["B first"])] {
        let req = Request::builder()
            .uri("/api/tickets/export-tickets")
            .header(http::header::HOST, host)
            .header(http::header::AUTHORIZATION, format!("Bearer {token}"))
            .body(Body::empty())
            .unwrap();
        let res = router.clone().oneshot(req).await.unwrap();
        assert_eq!(res.status(), StatusCode::OK);
        let bytes = res.into_body().collect().await.unwrap().to_bytes();
        let mut lines: Vec<Value> = std::str::from_utf8(&bytes).unwrap().lines().map(|line| serde_json::from_str(line).unwrap()).collect();
        assert_eq!(lines.pop(), Some(json!({"$end": {"rows": want.len()}})));
        assert_eq!(lines.iter().map(|line| line["title"].as_str().unwrap()).collect::<Vec<_>>(), want, "the export on {host}");
    }
    let numbered: Vec<(String, String, String, String)> = admin
        .query(
            "SELECT tenant_id::text, title, number, reference FROM ticket WHERE tenant_id::text = ANY($1) ORDER BY title",
            &[&vec![tenant_a, tenant_b]],
        )
        .await
        .expect("read tickets")
        .iter()
        .map(|r| (r.get(0), r.get(1), r.get(2), r.get(3)))
        .collect();
    let row = |t: &str, title: &str, n: &str, r: &str| (t.to_owned(), title.to_owned(), n.to_owned(), r.to_owned());
    assert_eq!(
        numbered,
        vec![
            row(tenant_a, "A first", "1", "T-1"),
            row(tenant_a, "A second", "2", "T-2"),
            // Each tenant counts from 1, across the table as within a desk.
            row(tenant_b, "B first", "1", "T-1"),
        ]
    );
    let deadlines = admin
        .query_one(
            "SELECT count(*), count(*) FILTER (WHERE d.tenant_id = t.tenant_id AND d.name = 'expire' AND d.due_at IS NOT NULL) FROM ticket_timers_deadlines d JOIN ticket t ON t.id = d.ticket_id WHERE t.tenant_id::text = ANY($1)",
            &[&vec![tenant_a, tenant_b]],
        )
        .await
        .expect("read deadlines");
    assert_eq!((deadlines.get::<_, i64>(0), deadlines.get::<_, i64>(1)), (3, 3), "deadline rows, and those in their ticket's tenant");

    // #1080: one pending file in each tenant, and one pass with no tenant.
    let bucket = Arc::new(MemoryBucket::default());
    let mut want = Vec::new();
    for (i, (tenant, title)) in [(tenant_a, "A first"), (tenant_b, "B first")].into_iter().enumerate() {
        let key = format!("attachments/{label}-{i}");
        let text = format!("file of {title}");
        bucket.objects.lock().unwrap().insert(key.clone(), text.clone().into_bytes());
        let size = text.len() as i64;
        let hash = i.to_string().repeat(64);
        admin
            .execute(
                "INSERT INTO ticket_attachments (tenant_id, ticket_id, name, media_type, size, content_hash, object_key, state, extraction) SELECT $1::text::uuid, id, 'notes.txt', 'text/plain', $3, $4, $5, 'ready', 'pending' FROM ticket WHERE tenant_id = $1::text::uuid AND title = $2",
                &[&tenant, &title, &size, &hash, &key],
            )
            .await
            .expect("insert file");
        want.push((tenant.to_owned(), key, "done".to_owned(), text.to_uppercase()));
    }
    let deps = api::Deps {
        config: api::config::load_env_config().unwrap(),
        providers: Arc::new(file_processors()),
        db: pool.clone(),
        span: tracing::Span::none(),
    };
    let run = api::files::process_pending_files(&deps, bucket.clone()).await.expect("the pass with no tenant");
    assert_eq!((run.extracted, run.previewed, run.failed), (2, 0, 0), "{run:?}");
    let processed: Vec<(String, String, String, String)> = admin
        .query(
            "SELECT tenant_id::text, object_key, extraction, coalesce(extracted_text, '') FROM ticket_attachments WHERE tenant_id::text = ANY($1) ORDER BY object_key",
            &[&vec![tenant_a, tenant_b]],
        )
        .await
        .expect("read files")
        .iter()
        .map(|r| (r.get(0), r.get(1), r.get(2), r.get(3)))
        .collect();
    assert_eq!(processed, want);
}

#[tokio::test]
async fn tenancy_tickets_number_time_and_process_files_per_tenant() {
    let admin_dsn = std::env::var("TK_PG_ADMIN_DSN").expect("TK_PG_ADMIN_DSN");
    let role_dsn = std::env::var("TK_PG_ROLE_DSN").expect("TK_PG_ROLE_DSN");
    let schema = std::env::var("TK_PG_SCHEMA").expect("TK_PG_SCHEMA");
    let role = std::env::var("TK_PG_ROLE").expect("TK_PG_ROLE");
    let pass = std::env::var("TK_PG_PASS").expect("TK_PG_PASS");
    setup_schema(&admin_dsn, &schema, &role, &pass).await;
    let res = tokio::spawn({
        let admin_dsn = admin_dsn.clone();
        let schema = schema.clone();
        async move {
            run_scenario("superuser", &admin_dsn, &admin_dsn, &schema, "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222").await;
            run_scenario("nobypassrls", &admin_dsn, &role_dsn, &schema, "33333333-3333-4333-8333-333333333333", "44444444-4444-4444-8444-444444444444").await;
        }
    })
    .await;
    teardown_schema(&admin_dsn, &schema, &role).await;
    res.expect("tenancy tickets scenarios");
}
`
