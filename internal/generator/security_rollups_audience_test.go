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

const (
	secBoardsDBConfig = `{
  "name": "sec-boards-db",
  "kind": "DB",
  "outputs": {
    "sql": { "dialects": ["postgres"] },
    "types": { "go": { "enabled": true } }
  }
}`
	secBoardsDBSchema = `import { Contact, Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import {
  AutoGenerate,
  HasMany,
  Relation,
  Rollups,
  User,
  Workflow,
  audience,
  key,
  team,
  teamMembers,
  unique,
} from "@superschematic/db";

export abstract class Account implements User<{ login: "email" }> {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  email: Contact.Email;
}

@team()
@audience<Group>({})
export abstract class Group {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;
  createdBy: Identity.UUID;
}

@teamMembers()
export abstract class GroupMember {}

@audience<Card>({ inheritFrom: "group" })
export abstract class Card {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
  createdBy: Identity.UUID;
  group: Relation<Group, { onDelete: "RESTRICT" }>;
  board: Nullable<Relation<Board, { onDelete: "SET NULL" }>>;
  status: Workflow<{
    states: ["backlog", "in_review", "done"];
    transitions: [
      { from: "backlog"; to: "in_review" },
      { from: "in_review"; to: "done" },
      { from: "backlog"; to: "done" },
    ];
    outcomes: { done: "success" };
  }>;
}

export abstract class Board
  implements
    Rollups<Board, {
      rollups: {
        cards: { schema: "Card"; link: "board"; function: "count" };
        byStatus: { schema: "Card"; link: "board"; function: "countBy"; field: "status" };
        allDone: { schema: "Card"; link: "board"; function: "all"; outcomes: ["success"]; gatedStates: ["archived"] };
      };
    }>
{
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
  status: Workflow<{
    states: ["active", "archived"];
    transitions: [{ from: "active"; to: "archived" }];
  }>;
  cards: HasMany<Card>;
}
`
	secBoardsAPIConfig = `{
  "name": "sec-boards-api",
  "kind": "API",
  "dependencies": [
    { "name": "sec-boards-db", "kind": "DB" }
  ],
  "outputs": {
    "api": { "enabled": true, "language": "GO" },
    "types": { "go": { "enabled": true } }
  }
}`
	secBoardsAPISchema = `import { Generic, Identity } from "superscalar";
import { Nullable } from "@superschematic/schema";
import {
  Authenticated,
  HttpMethod,
  auth,
  behaviorOperations,
  computed,
  paginated,
  rest,
  source,
  tableOperation,
} from "@superschematic/api";
import { Board, Card } from "@schemas/sec-boards-db";

@source(Board)
export abstract class BoardView {
  id: Identity.UUID;
  title: string;
  status: string;
  @computed("rollups.values")
  progress: Generic.JSON;
}

@source(Card)
export abstract class CardView {
  id: Identity.UUID;
  title: string;
  boardId: Nullable<Identity.UUID>;
  status: string;
}

export class Boards extends Authenticated {
  @rest(HttpMethod.GET, "boards/{id}")
  @tableOperation()
  getBoard(id: Identity.UUID): BoardView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "boards")
  @paginated()
  @tableOperation()
  listBoards(): BoardView[] {
    throw new Error("schema declaration only");
  }
}

export class Cards extends Authenticated {
  @rest(HttpMethod.GET, "cards")
  @paginated()
  @tableOperation()
  listCards(): CardView[] {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.GET, "cards/{id}")
  @tableOperation()
  getCard(id: Identity.UUID): CardView {
    throw new Error("schema declaration only");
  }
}

@behaviorOperations(Board)
@auth
export abstract class BoardActions {}
`
)

// TestSecurityRollupsAudienceEndToEnd verifies Report 2 (#1008) for BOTH
// generated Go (SQLite and Postgres) and Rust (Postgres) servers: a Rollups
// read for a caller (@computed("rollups.values") and /rollups/view) counts
// only rows the caller may read by the linked table's @audience, while a
// Workflow transition guard gated by Rollups keeps counting every live row.
func TestSecurityRollupsAudienceEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Rollups audience security E2E tests in -short mode")
	}
	paths := testpaths.Local(t)
	dsn := securityPostgresDSN()

	t.Run("go", func(t *testing.T) {
		archive := filepath.Join(paths.RulesGo, "lib", runtime.GOOS+"_"+runtime.GOARCH, "libsuperschematic_rules.a")
		if _, err := os.Stat(archive); err != nil {
			t.Skipf("the behaviors' core archive is not staged at %s", archive)
		}
		for _, dialect := range []string{"sqlite", "postgres"} {
			t.Run(dialect, func(t *testing.T) {
				if dialect == "postgres" && dsn == "" {
					t.Skip("set SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL to run Postgres half")
				}
				dialects := []any{"postgres", "sqlite"}
				if dialect == "sqlite" {
					dialects = []any{"sqlite", "postgres"}
				}
				outputRoot := testpaths.TempDir(t)
				stageSecurityServices(
					t, paths, outputRoot,
					"sec-boards-db", "sec-boards-api",
					secBoardsDBConfig, secBoardsDBSchema, secBoardsAPIConfig, secBoardsAPISchema,
					APILanguageGo, dialects,
				)
				apiDir := APIDir(outputRoot, "sec-boards-api")
				if err := os.MkdirAll(filepath.Join(apiDir, "testdata"), 0o755); err != nil {
					t.Fatal(err)
				}
				ddlPath := filepath.Join(apiDir, "testdata", "create.sql")
				if dialect == "sqlite" {
					raw, err := os.ReadFile(filepath.Join(SQLDir(outputRoot, "sec-boards-db"), SQLiteSubdir, "create.sql"))
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(ddlPath, raw, 0o644); err != nil {
						t.Fatal(err)
					}
				} else {
					pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, "sec-boards-db"), "create.sql"), ddlPath)
				}
				if err := os.WriteFile(filepath.Join(apiDir, "rollups_audience_security_test.go"), []byte(secRollupsAudienceGoTest), 0o644); err != nil {
					t.Fatal(err)
				}
				env := []string{
					"CGO_LDFLAGS=" + archiveLDFlags(t),
					"SEC_BOARDS_DIALECT=" + dialect,
					"SEC_BOARDS_DSN=" + dsn,
				}
				for _, args := range [][]string{{"mod", "tidy"}, {"vet", "."}, {"test", "-v", "-count=1", "-run", "TestRollupsAudienceSecurity", "."}} {
					goIn(t, apiDir, env, args...)
				}
			})
		}
	})

	t.Run("rust", func(t *testing.T) {
		if dsn == "" {
			t.Skip("set SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL to run Rust Rollups audience E2E test")
		}
		cargo, err := exec.LookPath("cargo")
		if err != nil {
			t.Skip("cargo not found")
		}
		outputRoot := testpaths.TempDir(t)
		stageSecurityServices(
			t, paths, outputRoot,
			"sec-boards-db", "sec-boards-api",
			secBoardsDBConfig, secBoardsDBSchema, secBoardsAPIConfig, secBoardsAPISchema,
			APILanguageRust, []any{"postgres"},
		)
		apiDir := APIDir(outputRoot, "sec-boards-api")
		dbTypesDir := TypesDir(outputRoot, "rust", "sec-boards-db")
		crateDir := filepath.Join(outputRoot, "server", "sec-rollups-audience")
		for _, dir := range []string{"src", "tests"} {
			if err := os.MkdirAll(filepath.Join(crateDir, dir), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, "sec-boards-db"), "create.sql"), filepath.Join(crateDir, "create.sql"))
		lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
		if err != nil {
			t.Fatal(err)
		}
		manifest := fmt.Sprintf(secRollupsAudienceRustManifest,
			naming.Default().RustAPICrate("sec-boards-api"), filepath.ToSlash(apiDir),
			naming.Default().RustTypesCrate("sec-boards-db"), filepath.ToSlash(dbTypesDir),
			filepath.ToSlash(paths.HTTPRuntimeRust),
		)
		for name, content := range map[string]string{
			"Cargo.toml":                     manifest,
			"Cargo.lock":                     string(lock),
			"src/lib.rs":                     "//! Rollups audience security E2E test crate.\n",
			"tests/rollups_audience_test.rs": secRollupsAudienceRustTest,
		} {
			if err := os.WriteFile(filepath.Join(crateDir, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		target := os.Getenv("CARGO_TARGET_DIR")
		if target == "" {
			target = filepath.Join(outputRoot, "target")
		}
		for _, args := range [][]string{
			{"clippy", "--quiet", "--manifest-path", filepath.Join(apiDir, "Cargo.toml"), "--", "-D", "warnings"},
			{"test", "--quiet"},
		} {
			cmd := exec.Command(cargo, args...)
			cmd.Dir = crateDir
			cmd.Env = append(os.Environ(),
				"CARGO_TARGET_DIR="+target,
				"SEC_BOARDS_DSN="+dsn,
			)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("cargo %s failed: %v\n%s", strings.Join(args, " "), err, out)
			}
			t.Logf("cargo %s:\n%s", args[0], out)
		}
	})
}

const secRollupsAudienceGoTest = `package secboardsapi_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	rules "github.com/parable-work/superschematic/runtime/rules/go"
	"go.uber.org/zap"
	_ "modernc.org/sqlite"

	api "example.com/schemas/api/sec-boards-api"
	orm "example.com/schemas/orm/sec-boards-db"
	dbtypes "example.com/schemas/types/go/sec-boards-db"
)

type boardsDB interface {
	orm.DatabaseInterface
	Teams(ctx context.Context, ids []string) ([]string, error)
}

func openBoardsDB(t *testing.T) boardsDB {
	t.Helper()
	ctx := context.Background()
	ddl, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("SEC_BOARDS_DIALECT") == "sqlite" {
		raw, err := sql.Open("sqlite", orm.SQLiteDSN(filepath.Join(t.TempDir(), "boards.sqlite")))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
			t.Fatalf("apply sqlite ddl: %v", err)
		}
		db, err := orm.OpenSQLite(ctx, raw)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)
		return db
	}
	dsn := os.Getenv("SEC_BOARDS_DSN")
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("sec_rollups_go_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE") })
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(ddl)); err != nil {
		pool.Close()
		t.Fatalf("apply postgres ddl: %v", err)
	}
	db, err := orm.ConnectWithPool(pool)
	if err != nil {
		pool.Close()
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

func sortedJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRollupsAudienceSecurity(t *testing.T) {
	ctx := context.Background()
	db := openBoardsDB(t)

	bearerAuth := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if subject, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && subject != "" {
				c := session.ContextWithPrincipalID(r.Context(), subject)
				r = r.WithContext(c)
			}
			next.ServeHTTP(w, r)
		})
	}

	router := chi.NewRouter()
	router.Use(session.TeamAuthenticator(db, bearerAuth))
	if err := api.RegisterRoutes(router, api.Config{DB: db, Logger: zap.NewNop()}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	adminID, _ := dbtypes.ParseIdentityUUID("00000000-0000-4000-8000-000000000001")
	memberID, _ := dbtypes.ParseIdentityUUID("11111111-1111-4111-8111-111111111111")
	outsiderID, _ := dbtypes.ParseIdentityUUID("22222222-2222-4222-8222-222222222222")

	sys := orm.AsSystem(ctx)
	for _, acc := range []struct {
		id    dbtypes.IdentityUUID
		email string
	}{
		{adminID, "admin@boards.test"},
		{memberID, "member@boards.test"},
		{outsiderID, "outsider@boards.test"},
	} {
		email, err := dbtypes.ParseContactEmail(acc.email)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.GetAccountRepository().CreateOne(sys, &dbtypes.Account{Id: &acc.id, Email: email}); err != nil {
			t.Fatalf("seed account %s: %v", acc.email, err)
		}
	}

	asAdmin := orm.WithUserID(ctx, adminID)
	pubGroup, err := db.GetGroupRepository().CreateOne(asAdmin, &dbtypes.Group{Name: "Public Group", Audience: "everyone", AgentAccess: "followRole"})
	if err != nil {
		t.Fatalf("create public group: %v", err)
	}
	secGroup, err := db.GetGroupRepository().CreateOne(asAdmin, &dbtypes.Group{Name: "Secret Group", Audience: "named", AgentAccess: "followRole"})
	if err != nil {
		t.Fatalf("create secret group: %v", err)
	}
	named := []dbtypes.IdentityUUID{*secGroup.Id}
	if _, err := db.GetGroupRepository().UpdateOne(asAdmin, *secGroup.Id, &orm.GroupUpdate{AudienceNamed: &named}); err != nil {
		t.Fatalf("update secret group audienceNamed: %v", err)
	}
	if _, err := db.GetGroupMemberRepository().CreateOne(sys, &dbtypes.GroupMember{Team: dbtypes.Group{Id: secGroup.Id}, Member: memberID}); err != nil {
		t.Fatalf("add member to secret group: %v", err)
	}

	board, err := db.GetBoardRepository().CreateOne(asAdmin, &orm.BoardCreate{Title: "Release Board"})
	if err != nil {
		t.Fatalf("create board: %v", err)
	}
	pubCard, err := db.GetCardRepository().CreateOne(asAdmin, &orm.CardCreate{
		Title: "Public Card",
		Group: dbtypes.Group{Id: pubGroup.Id},
		Board: &dbtypes.Board{Id: board.Id},
	})
	if err != nil {
		t.Fatalf("create public card: %v", err)
	}
	secCard, err := db.GetCardRepository().CreateOne(asAdmin, &orm.CardCreate{
		Title: "Secret Card",
		Group: dbtypes.Group{Id: secGroup.Id},
		Board: &dbtypes.Board{Id: board.Id},
	})
	if err != nil {
		t.Fatalf("create secret card: %v", err)
	}

	moveCtx := orm.WithBehaviorCaller(sys, rules.Caller{Subject: memberID.String()})
	if _, err := db.GetCardRepository().Status().Transition(moveCtx, *pubCard.Id, orm.CardStatusTransitionParams{To: "done"}); err != nil {
		t.Fatalf("move public card: %v", err)
	}
	if _, err := db.GetCardRepository().Status().Transition(moveCtx, *secCard.Id, orm.CardStatusTransitionParams{To: "in_review"}); err != nil {
		t.Fatalf("move secret card: %v", err)
	}

	call := func(subject, method, path string, body any) (int, map[string]any) {
		var payload []byte
		if body != nil {
			payload, _ = json.Marshal(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, server.URL+"/api"+path, bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+subject)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}

	outsiderSub := outsiderID.String()
	memberSub := memberID.String()
	boardKey := board.Id.String()

	// Outsider lists cards -> sees only publicCard; GET secretCard -> 404.
	st, outCards := call(outsiderSub, http.MethodGet, "/cards", nil)
	if st != http.StatusOK || len(outCards["data"].(map[string]any)["items"].([]any)) != 1 {
		t.Fatalf("outsider cards: %d %v", st, outCards)
	}
	if st, _ := call(outsiderSub, http.MethodGet, "/cards/"+secCard.Id.String(), nil); st != http.StatusNotFound {
		t.Fatalf("outsider get secretCard = %d, want 404", st)
	}

	const wantOutsider = ` + "`" + `{"allDone":true,"byStatus":{"done":1},"cards":1}` + "`" + `
	const wantMember = ` + "`" + `{"allDone":false,"byStatus":{"done":1,"in_review":1},"cards":2}` + "`" + `

	// Outsider @computed on GET /boards/{id}, GET /boards, and GET /board/{id}/rollups/view -> sees ONLY 1 card.
	st, outBoard := call(outsiderSub, http.MethodGet, "/boards/"+boardKey, nil)
	if st != http.StatusOK {
		t.Fatalf("outsider getBoard: %d %v", st, outBoard)
	}
	if got := sortedJSON(t, outBoard["data"].(map[string]any)["progress"]); got != wantOutsider {
		t.Fatalf("outsider getBoard progress = %s, want %s", got, wantOutsider)
	}
	st, outList := call(outsiderSub, http.MethodGet, "/boards", nil)
	if st != http.StatusOK {
		t.Fatalf("outsider listBoards: %d %v", st, outList)
	}
	if got := sortedJSON(t, outList["data"].(map[string]any)["items"].([]any)[0].(map[string]any)["progress"]); got != wantOutsider {
		t.Fatalf("outsider listBoards progress = %s, want %s", got, wantOutsider)
	}
	st, outView := call(outsiderSub, http.MethodGet, "/board/"+boardKey+"/rollups/view", nil)
	if st != http.StatusOK {
		t.Fatalf("outsider rollups/view: %d %v", st, outView)
	}
	if got := sortedJSON(t, outView["data"].(map[string]any)["values"]); got != wantOutsider {
		t.Fatalf("outsider rollups/view = %s, want %s", got, wantOutsider)
	}

	// Member lists cards -> sees 2 cards; GET /boards/{id} and GET /board/{id}/rollups/view -> sees BOTH cards.
	st, memCards := call(memberSub, http.MethodGet, "/cards", nil)
	if st != http.StatusOK || len(memCards["data"].(map[string]any)["items"].([]any)) != 2 {
		t.Fatalf("member cards: %d %v", st, memCards)
	}
	st, memBoard := call(memberSub, http.MethodGet, "/boards/"+boardKey, nil)
	if st != http.StatusOK {
		t.Fatalf("member getBoard: %d %v", st, memBoard)
	}
	if got := sortedJSON(t, memBoard["data"].(map[string]any)["progress"]); got != wantMember {
		t.Fatalf("member getBoard progress = %s, want %s", got, wantMember)
	}
	st, memView := call(memberSub, http.MethodGet, "/board/"+boardKey+"/rollups/view", nil)
	if st != http.StatusOK {
		t.Fatalf("member rollups/view: %d %v", st, memView)
	}
	if got := sortedJSON(t, memView["data"].(map[string]any)["values"]); got != wantMember {
		t.Fatalf("member rollups/view = %s, want %s", got, wantMember)
	}

	// Workflow transition guard (allDone) MUST still count the hidden secretCard even when triggered by outsider!
	if st, body := call(outsiderSub, http.MethodPost, "/board/"+boardKey+"/status/transition", map[string]any{"to": "archived"}); st != http.StatusConflict {
		t.Fatalf("outsider archive while secret card is in_review = %d %v, want 409", st, body)
	}
	if _, err := db.GetCardRepository().Status().Transition(moveCtx, *secCard.Id, orm.CardStatusTransitionParams{To: "done"}); err != nil {
		t.Fatalf("move secret card to done: %v", err)
	}
	if st, body := call(outsiderSub, http.MethodPost, "/board/"+boardKey+"/status/transition", map[string]any{"to": "archived"}); st != http.StatusOK {
		t.Fatalf("outsider archive after all cards done = %d %v, want 200", st, body)
	}
}
`

const secRollupsAudienceRustManifest = `[package]
name = "sec-rollups-audience"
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
api = { package = %q, path = %q }
db = { package = %q, path = %q, features = ["postgres"] }
runtime = { package = "superschematic-http-runtime", path = %q, default-features = false, features = ["server", "postgres"] }

[workspace]
`

const secRollupsAudienceRustTest = `use std::sync::Arc;

use api::database_types::orm::postgres_definition;
use api::database_types::orm::{Caller, WriteOptions};
use api::runtime::access::{PostgresTeams, TeamAuthenticator};
use api::runtime::orm::postgres::Tables;
use api::runtime::orm::Values;
use api::runtime::postgres::{self, Pool};
use api::runtime::stackconfig::Database;
use api::runtime::{ApiError, Authenticator, Principal};
use api::{build_router, Handlers, Implementations};
use async_trait::async_trait;
use axum::body::Body;
use http::{Method, Request, StatusCode};
use http_body_util::BodyExt;
use serde_json::{json, Value};
use tower::ServiceExt;

const ADMIN_ID: &str = "00000000-0000-4000-8000-000000000001";
const MEMBER_ID: &str = "11111111-1111-4111-8111-111111111111";
const OUTSIDER_ID: &str = "22222222-2222-4222-8222-222222222222";

struct Bearer;

#[async_trait]
impl Authenticator for Bearer {
    async fn authenticate(&self, request: &http::request::Parts) -> Result<Option<Principal>, ApiError> {
        let subject = request
            .headers
            .get(http::header::AUTHORIZATION)
            .and_then(|v| v.to_str().ok())
            .and_then(|v| v.strip_prefix("Bearer "))
            .filter(|s| !s.is_empty());
        Ok(subject.map(|s| Principal::new(s, Vec::<String>::new())))
    }
}

#[tokio::test]
async fn rollups_audience_filtering_and_guard_integrity() {
    let url = std::env::var("SEC_BOARDS_DSN").expect("SEC_BOARDS_DSN");
    let schema = format!("sec_rollups_rs_{}", std::process::id());
    let admin = postgres::connect(&Database::Url(url.clone())).expect("admin pool");
    admin
        .get()
        .await
        .expect("admin conn")
        .batch_execute(&format!("CREATE SCHEMA {schema}"))
        .await
        .expect("create schema");

    let sep = if url.contains('?') { '&' } else { '?' };
    let scoped = format!("{url}{sep}options=-c%20search_path%3D{schema}%2Cpublic");
    let pool: Pool = postgres::connect(&Database::Url(scoped)).expect("scoped pool");
    pool.get()
        .await
        .expect("scoped conn")
        .batch_execute(include_str!("../create.sql"))
        .await
        .expect("apply create.sql");

    let tables = Tables::new(pool.clone(), postgres_definition);
    let teams = PostgresTeams::new(tables).expect("PostgresTeams");
    let auth = Arc::new(TeamAuthenticator::new(Arc::new(teams), Arc::new(Bearer)));
    let router = build_router(Implementations::new(
        Handlers { authenticator: auth },
        pool.clone(),
    ));

    // Seed accounts, groups, membership, board, and two cards.
    let (board_id, pub_card_id, sec_card_id) = {
        let mut client = pool.get().await.expect("conn");
        let tx = client.transaction().await.expect("tx");
        let sys_repos = db::orm::postgres::Repositories::new(&tx).expect("repos");
        for (id, email) in [
            (ADMIN_ID, "admin@boards.test"),
            (MEMBER_ID, "member@boards.test"),
            (OUTSIDER_ID, "outsider@boards.test"),
        ] {
            let mut vals = Values::new();
            vals.insert("id".into(), Value::String(id.into()));
            vals.insert("email".into(), Value::String(email.into()));
            sys_repos.account().unwrap().untyped().create_one(&vals).await.expect("create account");
        }

        let admin_repos = db::orm::postgres::Repositories::new(&tx)
            .expect("admin repos")
            .acting(Some(ADMIN_ID.to_owned()))
            .with_caller(Caller {
                subject: ADMIN_ID.to_owned(),
                permissions: Vec::new(),
                stands_in: false,
                ..Default::default()
            });

        let mut pg_vals = Values::new();
        pg_vals.insert("name".into(), json!("Public Group"));
        pg_vals.insert("audience".into(), json!("everyone"));
        let pub_group = admin_repos.group().unwrap().untyped().create_one(&pg_vals).await.expect("public group");

        let mut sg_vals = Values::new();
        sg_vals.insert("name".into(), json!("Secret Group"));
        sg_vals.insert("audience".into(), json!("named"));
        let sec_group = admin_repos.group().unwrap().untyped().create_one(&sg_vals).await.expect("secret group");
        let sec_group_id = sec_group["id"].clone();

        let mut sg_upd = Values::new();
        sg_upd.insert("audienceNamed".into(), json!([sec_group_id]));
        admin_repos.group().unwrap().untyped().update_one(&sec_group_id, &sg_upd, &WriteOptions::default()).await.expect("update secret group");

        let mut gm_vals = Values::new();
        gm_vals.insert("teamId".into(), sec_group_id.clone());
        gm_vals.insert("member".into(), json!(MEMBER_ID));
        sys_repos.group_member().unwrap().untyped().create_one(&gm_vals).await.expect("create group member");

        let mut b_vals = Values::new();
        b_vals.insert("title".into(), json!("Release Board"));
        let board = admin_repos.board().unwrap().untyped().create_one(&b_vals).await.expect("create board");
        let board_id = board["id"].clone();

        let mut pc_vals = Values::new();
        pc_vals.insert("title".into(), json!("Public Card"));
        pc_vals.insert("groupId".into(), pub_group["id"].clone());
        pc_vals.insert("boardId".into(), board_id.clone());
        let pub_card = admin_repos.card().unwrap().untyped().create_one(&pc_vals).await.expect("create public card");

        let mut sc_vals = Values::new();
        sc_vals.insert("title".into(), json!("Secret Card"));
        sc_vals.insert("groupId".into(), sec_group_id);
        sc_vals.insert("boardId".into(), board_id.clone());
        let sec_card = admin_repos.card().unwrap().untyped().create_one(&sc_vals).await.expect("create secret card");

        let typed = db::orm::postgres::Repositories::new(&tx).expect("typed").with_caller(Caller {
            subject: MEMBER_ID.to_owned(),
            permissions: Vec::new(),
            stands_in: false,
            ..Default::default()
        });
        typed.card().unwrap().untyped().operation("status", "transition", &pub_card["id"], &json!({"to": "done"}), &WriteOptions::default()).await.expect("move pub card");
        typed.card().unwrap().untyped().operation("status", "transition", &sec_card["id"], &json!({"to": "in_review"}), &WriteOptions::default()).await.expect("move sec card");
        tx.commit().await.expect("commit");
        (
            board_id.as_str().unwrap().to_owned(),
            pub_card["id"].as_str().unwrap().to_owned(),
            sec_card["id"].as_str().unwrap().to_owned(),
        )
    };

    let call = |subject: &str, method: Method, path: &str, body: Option<Value>| {
        let router = router.clone();
        let subject = subject.to_owned();
        let path = path.to_owned();
        async move {
            let mut req = Request::builder()
                .method(method)
                .uri(format!("/api{path}"))
                .header(http::header::AUTHORIZATION, format!("Bearer {subject}"));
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

    // Outsider lists cards -> sees only pub_card; GET sec_card -> 404.
    let (st, out_cards) = call(OUTSIDER_ID, Method::GET, "/cards", None).await;
    assert_eq!(st, StatusCode::OK, "{out_cards}");
    let out_items = out_cards["data"]["items"].as_array().unwrap();
    assert_eq!(out_items.len(), 1);
    assert_eq!(out_items[0]["id"], json!(pub_card_id));
    assert_eq!(call(OUTSIDER_ID, Method::GET, &format!("/cards/{sec_card_id}"), None).await.0, StatusCode::NOT_FOUND);

    let want_outsider = json!({"cards": 1, "byStatus": {"done": 1}, "allDone": true});
    let want_member = json!({"cards": 2, "byStatus": {"done": 1, "in_review": 1}, "allDone": false});

    // Outsider @computed on GET /boards/{id}, GET /boards, and GET /board/{id}/rollups/view -> ONLY 1 card!
    let (st, out_board) = call(OUTSIDER_ID, Method::GET, &format!("/boards/{board_id}"), None).await;
    assert_eq!(st, StatusCode::OK, "{out_board}");
    assert_eq!(out_board["data"]["progress"], want_outsider);

    let (st, out_list) = call(OUTSIDER_ID, Method::GET, "/boards", None).await;
    assert_eq!(st, StatusCode::OK, "{out_list}");
    assert_eq!(out_list["data"]["items"][0]["progress"], want_outsider);

    let (st, out_view) = call(OUTSIDER_ID, Method::GET, &format!("/board/{board_id}/rollups/view"), None).await;
    assert_eq!(st, StatusCode::OK, "{out_view}");
    assert_eq!(out_view["data"]["values"], want_outsider);

    // Member lists cards -> 2 cards; GET /boards/{id} and GET /board/{id}/rollups/view -> BOTH cards!
    let (st, mem_cards) = call(MEMBER_ID, Method::GET, "/cards", None).await;
    assert_eq!(st, StatusCode::OK, "{mem_cards}");
    assert_eq!(mem_cards["data"]["items"].as_array().unwrap().len(), 2);

    let (st, mem_board) = call(MEMBER_ID, Method::GET, &format!("/boards/{board_id}"), None).await;
    assert_eq!(st, StatusCode::OK, "{mem_board}");
    assert_eq!(mem_board["data"]["progress"], want_member);

    let (st, mem_view) = call(MEMBER_ID, Method::GET, &format!("/board/{board_id}/rollups/view"), None).await;
    assert_eq!(st, StatusCode::OK, "{mem_view}");
    assert_eq!(mem_view["data"]["values"], want_member);

    // Workflow transition guard (allDone) MUST still count the hidden secret card!
    let (st, veto) = call(OUTSIDER_ID, Method::POST, &format!("/board/{board_id}/status/transition"), Some(json!({"to": "archived"}))).await;
    assert_eq!(st, StatusCode::CONFLICT, "guard must veto: {veto}");

    // Move secret card to done -> archiving succeeds.
    {
        let mut client = pool.get().await.expect("conn");
        let tx = client.transaction().await.expect("tx");
        let typed = db::orm::postgres::Repositories::new(&tx).expect("typed").with_caller(Caller {
            subject: MEMBER_ID.to_owned(),
            permissions: Vec::new(),
            stands_in: false,
            ..Default::default()
        });
        typed.card().unwrap().untyped().operation("status", "transition", &json!(sec_card_id), &json!({"to": "done"}), &WriteOptions::default()).await.expect("move sec card to done");
        tx.commit().await.expect("commit");
    }
    let (st, archived) = call(OUTSIDER_ID, Method::POST, &format!("/board/{board_id}/status/transition"), Some(json!({"to": "archived"}))).await;
    assert_eq!(st, StatusCode::OK, "archive after all done: {archived}");

    drop(router);
    drop(pool);
    admin
        .get()
        .await
        .expect("admin conn")
        .batch_execute(&format!("DROP SCHEMA IF EXISTS {schema} CASCADE"))
        .await
        .expect("drop schema");
}
`
