package generator

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/richtypetest"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// The fixture whose page is edited together (#1348): a RichText body in a
// Collaborative table, under an @audience with a comment level, over HTTP,
// its draft's stream and MCP.
const (
	richHostDB  = "fixture-rich-host-db"
	richHostAPI = "fixture-rich-host-api"
)

// The database's own refusal of a page, which the schema knows nothing of,
// so the behaviors' core plans a commit the database then refuses.
const (
	richHostPostgresCheck = `
ALTER TABLE host_page ADD CONSTRAINT rich_host_words CHECK (body::text NOT LIKE '%forbidden%');
`
	richHostSQLiteCheck = `
CREATE TRIGGER rich_host_words BEFORE UPDATE OF body ON host_page WHEN NEW.body LIKE '%forbidden%'
BEGIN SELECT RAISE(ABORT, 'rich_host_words'); END;
`
)

// richHostEnv is the environment of a server of outputRoot's build on
// dialect.
func richHostEnv(t *testing.T, outputRoot, language, dialect string) []string {
	t.Helper()
	source, check := filepath.Join(SQLDir(outputRoot, richHostDB), "create.sql"), richHostPostgresCheck
	if dialect == "sqlite" {
		source, check = filepath.Join(SQLDir(outputRoot, richHostDB), SQLiteSubdir, "create.sql"), richHostSQLiteCheck
	}
	if dialect == "sqlite" {
		return richtypetest.SQLiteOf(t, source, check)
	}
	return richtypetest.PostgresOf(t, os.Getenv(behaviorServerDatabaseEnv), "rich_host_"+strings.ToLower(language), source, check)
}

// richHostLink makes the packages of outputRoot's build, and those of this
// checkout they import, resolve from under outputRoot, and returns bun and
// the generated SDK's module.
func richHostLink(t *testing.T, outputRoot string) (bun, sdk string) {
	t.Helper()
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, "bun not found, which runs the editor against the generated server")
	}
	paths := testpaths.Local(t)
	testpaths.BuildHTTPRuntime(t, bun, paths)
	testpaths.BuildRulesPackage(t, bun, paths)
	testpaths.BuildTypeScriptPackage(t, bun, richHostPackage(t))
	links := map[string]string{
		"superscalar":                  paths.ScalarTypeScript,
		"js-yaml":                      filepath.Join(paths.ScalarTypeScript, "node_modules", "js-yaml"),
		"@superschematic/http-runtime": paths.HTTPRuntimeTypeScript,
		"@superschematic/rules":        paths.RulesTypeScript,
		"hono":                         filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", "hono"),
		"pg":                           filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", "pg"),
	}
	names := naming.Default()
	for _, service := range []string{richHostDB, richHostAPI} {
		links[names.NpmTypesPackage(service)] = filepath.Join(outputRoot, "types", "typescript", service)
	}
	for name, dir := range links {
		link := filepath.Join(outputRoot, "node_modules", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dir, link); err != nil {
			t.Fatal(err)
		}
	}
	return bun, filepath.Join(outputRoot, "sdk", "typescript", richHostAPI, "index.ts")
}

// richHostPackage is the browser half of a RichText field, whose test/host
// holds the scenario.
func richHostPackage(t *testing.T) string {
	return filepath.Join(testpaths.RepoRoot(t), "runtime", "richtext", "typescript")
}

// richHostScenario runs test/host/scenario.ts against the server at base.
func richHostScenario(t *testing.T, bun, sdk, base string) {
	t.Helper()
	scenario := exec.Command(bun, filepath.Join("test", "host", "scenario.ts"))
	scenario.Dir = richHostPackage(t)
	scenario.Env = append(os.Environ(), "RICH_HOST_BASE="+base, "RICH_HOST_SDK="+sdk)
	out, err := scenario.CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatalf("the editor against the server at %s: %v", base, err)
	}
}

// TestRichHostSDKTypes checks the generated SDK's types as a project's page
// meets them (#1348): its session over an SDK's own member and a document of
// loro-crdt, and the field's blocks in the binding. The scenario takes the
// SDK untyped.
func TestRichHostSDKTypes(t *testing.T) {
	outputRoot := testpaths.TempDir(t)
	richTypeBuildOf(t, richHostDB, richHostAPI, outputRoot, APILanguageTypeScript, "sqlite")
	bun, _ := richHostLink(t, outputRoot)
	modules := filepath.Join(richHostPackage(t), "node_modules")
	for name, dir := range map[string]string{
		"@schemas/fixture-rich-host-api-sdk": filepath.Join(outputRoot, "sdk", "typescript", richHostAPI),
		"@superschematic/richtext":           richHostPackage(t),
		"loro-crdt":                          filepath.Join(modules, "loro-crdt"),
	} {
		link := filepath.Join(outputRoot, "node_modules", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dir, link); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{
		"page.ts": richHostTypedPage,
		"tsconfig.json": `{"compilerOptions": {"target": "ES2022", "lib": ["ES2022", "DOM", "DOM.Iterable", "DOM.AsyncIterable"], "module": "ESNext",
  "moduleResolution": "Bundler", "strict": true, "noEmit": true, "skipLibCheck": true, "types": []}, "files": ["page.ts"]}`,
	} {
		if err := os.WriteFile(filepath.Join(outputRoot, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	check := exec.Command(bun, filepath.Join(modules, "typescript", "bin", "tsc"), "-p", "tsconfig.json")
	check.Dir = outputRoot
	if out, err := check.CombinedOutput(); err != nil {
		t.Fatalf("a page over the generated SDK does not type-check: %v\n%s", err, out)
	}
}

const richHostTypedPage = `import { LoroDoc } from 'loro-crdt';
import { bindRichText, type RichTextBinding } from '@superschematic/richtext';
import { FixtureRichHostApiSDK, bindCollaborativeRow, createCollaborativeSession } from '@schemas/fixture-rich-host-api-sdk';
import { HostPageViewBodyRichText } from '@schemas/fixture-rich-host-api-types/validators';

export async function open(sdk: FixtureRichHostApiSDK, id: string): Promise<RichTextBinding> {
  let binding: RichTextBinding | undefined;
  const session = createCollaborativeSession(bindCollaborativeRow(sdk.hostPage.collaborative, id), {
    createDoc: () => new LoroDoc(),
    onPresence: event => binding?.receivePresence(event),
    onReset: ({ doc }) => binding?.rebind(doc),
  });
  await session.connect();
  binding = bindRichText({
    doc: session.doc,
    field: 'body',
    spec: HostPageViewBodyRichText['x-rich-text'],
    sendPresence: state => session.sendPresence(state),
  });
  return binding;
}
`

// TestRichHostTypeScriptServer edits documents through the generated
// TypeScript server of fixture-rich-host-api as an editor in the browser
// does (#1348): the generated SDK's session, a Loro document, the binding
// of @superschematic/richtext, the draft's signals and the MCP tools.
func TestRichHostTypeScriptServer(t *testing.T) {
	richTypeDialects(t, func(t *testing.T, dialect string) {
		outputRoot := testpaths.TempDir(t)
		richTypeBuildOf(t, richHostDB, richHostAPI, outputRoot, APILanguageTypeScript, dialect)
		bun, sdk := richHostLink(t, outputRoot)
		apiDir := APIDir(outputRoot, richHostAPI)
		if err := os.WriteFile(filepath.Join(apiDir, "rich_host_server.ts"), []byte(richHostTypeScriptServer), 0o644); err != nil {
			t.Fatal(err)
		}
		server := exec.Command(bun, "rich_host_server.ts")
		server.Dir = apiDir
		server.Env = append(os.Environ(), richHostEnv(t, outputRoot, APILanguageTypeScript, dialect)...)
		richHostScenario(t, bun, sdk, richtypetest.Start(t, server))
	})
}

// TestRichHostGoServer is TestRichHostTypeScriptServer on the Go server.
func TestRichHostGoServer(t *testing.T) {
	richTypeDialects(t, func(t *testing.T, dialect string) {
		outputRoot := testpaths.TempDir(t)
		richTypeBuildOf(t, richHostDB, richHostAPI, outputRoot, APILanguageGo, dialect)
		bun, sdk := richHostLink(t, outputRoot)
		apiDir := APIDir(outputRoot, richHostAPI)
		open := richHostGoPostgres
		var steps [][]string
		if dialect == "sqlite" {
			open = richHostGoSQLite
			steps = append(steps, []string{"mod", "edit", "-require=modernc.org/sqlite@" + sqliteDriverVersion})
		}
		if err := os.MkdirAll(filepath.Join(apiDir, "cmd", "pages"), 0o755); err != nil {
			t.Fatal(err)
		}
		for name, content := range map[string]string{"main.go": richHostGoServer, "open.go": open} {
			if err := os.WriteFile(filepath.Join(apiDir, "cmd", "pages", name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		for _, args := range append(steps, []string{"mod", "tidy"}, []string{"vet", "./..."}, []string{"build", "-o", "pages", "./cmd/pages"}) {
			cmd := exec.Command("go", args...)
			cmd.Dir = apiDir
			cmd.Env = append(cmd.Environ(), "CGO_LDFLAGS="+archiveLDFlags(t))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("go %s in the generated API module: %v\n%s", strings.Join(args, " "), err, out)
			}
		}
		server := exec.Command(filepath.Join(apiDir, "pages"))
		server.Env = append(os.Environ(), richHostEnv(t, outputRoot, APILanguageGo, dialect)...)
		richHostScenario(t, bun, sdk, richtypetest.Start(t, server))
	})
}

// TestRichHostRustServer is TestRichHostTypeScriptServer on the Rust
// server. It needs cargo.
func TestRichHostRustServer(t *testing.T) {
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the editor against the generated Rust server")
	}
	richTypeDialects(t, func(t *testing.T, dialect string) {
		outputRoot := testpaths.TempDir(t)
		richTypeBuildOf(t, richHostDB, richHostAPI, outputRoot, APILanguageRust, dialect)
		bun, sdk := richHostLink(t, outputRoot)
		crate := filepath.Join(outputRoot, "server", "pages")
		if err := os.MkdirAll(filepath.Join(crate, "src"), 0o755); err != nil {
			t.Fatal(err)
		}
		lock, err := os.ReadFile(filepath.Join(testpaths.Local(t).HTTPRuntimeRust, "Cargo.lock"))
		if err != nil {
			t.Fatal(err)
		}
		open := richHostRustPostgres
		if dialect == "sqlite" {
			open = richHostRustSQLite
		}
		binary := "rich-host-" + dialect
		for name, content := range map[string]string{
			"Cargo.toml":  fmt.Sprintf(richTypeRustManifest, binary, naming.Default().RustAPICrate(richHostAPI), filepath.ToSlash(APIDir(outputRoot, richHostAPI))),
			"Cargo.lock":  string(lock),
			"src/main.rs": richHostRustServer,
			"src/open.rs": open,
		} {
			if err := os.WriteFile(filepath.Join(crate, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		target := os.Getenv("CARGO_TARGET_DIR")
		if target == "" {
			target = filepath.Join(outputRoot, "target")
		}
		build := exec.Command(cargo, "build", "--quiet")
		build.Dir = crate
		build.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("cargo build in %s: %v\n%s", crate, err, out)
		}
		server := exec.Command(filepath.Join(target, "debug", binary))
		server.Env = append(os.Environ(), richHostEnv(t, outputRoot, APILanguageRust, dialect)...)
		richHostScenario(t, bun, sdk, richtypetest.Start(t, server))
	})
}

// richHostTypeScriptServer is the TypeScript server's main: the generated
// router behind an authenticator that takes any bearer token as the
// caller's id, its streams open on the database's changes and signals as a
// generated server's are.
const richHostTypeScriptServer = `import { readFileSync } from 'node:fs';
import { Hono } from 'hono';
import { behaviorSignalHook, createSubscriptionHub, type RequestContext } from '@superschematic/http-runtime';
import { errorHandler, notFoundHandler } from '@superschematic/http-runtime/hono';
import { buildRouter } from './router';

const database = process.env.RICH_TYPE_DATABASE!;
const create = readFileSync(process.env.RICH_TYPE_CREATE!, 'utf8');
const subscriptions = createSubscriptionHub();
const onBehaviorSignals = behaviorSignalHook(subscriptions);

async function open() {
  if (database.startsWith('postgres')) {
    const pg = (await import('pg')).default;
    const pool = new pg.Pool({ connectionString: database, max: 4 });
    await pool.query(create);
    const { createPostgresSubscriptionListener } = await import('@superschematic/http-runtime/postgres');
    await createPostgresSubscriptionListener({ url: database }, subscriptions).start();
    return (await import('@schemas/fixture-rich-host-db-types/orm')).createOrm(pool, { onBehaviorSignals });
  }
  const { Database } = await import('bun:sqlite');
  const raw = new Database(database, { create: true });
  raw.exec(create);
  raw.close();
  const { attachSqliteSubscriptions } = await import('@superschematic/http-runtime');
  const { openSqlite } = await import('@superschematic/http-runtime/sqlite');
  const db = openSqlite(database);
  attachSqliteSubscriptions(db, subscriptions);
  return (await import('@schemas/fixture-rich-host-db-types/orm/sqlite')).createOrm(db, { onBehaviorSignals });
}

const authenticate = Object.assign(
  async (ctx: RequestContext) => {
    const subject = ctx.headers.get('authorization')?.replace(/^Bearer /, '');
    return subject ? { subject, permissions: [] } : null;
  },
  { readsAuthorization: true }
);
const app = new Hono();
app.route('/', buildRouter({}, { authenticate: authenticate as never, orm: (await open()) as never, subscriptions }));
app.notFound(notFoundHandler());
app.onError(errorHandler());
const server = Bun.serve({ port: 0, hostname: '127.0.0.1', idleTimeout: 0, fetch: app.fetch });
console.log('listening on http://127.0.0.1:' + server.port);
`

// richHostGoServer is the Go server's main, as richHostTypeScriptServer.
const richHostGoServer = `package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/http/go/subscribe"
	"go.uber.org/zap"

	api "example.com/schemas/api/fixture-rich-host-api"
	orm "example.com/schemas/orm/fixture-rich-host-db"
)

func main() {
	create, err := os.ReadFile(os.Getenv("RICH_TYPE_CREATE"))
	if err != nil {
		log.Fatal(err)
	}
	hub := subscribe.NewHub()
	db, err := open(context.Background(), os.Getenv("RICH_TYPE_DATABASE"), string(create), hub)
	if err != nil {
		log.Fatal(err)
	}
	orm.OnBehaviorSignals(func(_ context.Context, signals []orm.BehaviorSignal) {
		published := make([]subscribe.BehaviorSignal, len(signals))
		for i, signal := range signals {
			published[i] = subscribe.BehaviorSignal{Table: signal.Table, Key: signal.Key, UseID: signal.UseID, Name: signal.Name, Data: signal.Data, Ephemeral: signal.Ephemeral}
		}
		subscribe.PublishBehaviorSignals(hub, published)
	})
	router := chi.NewRouter()
	caller := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if subject, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
				r = r.WithContext(session.ContextWithPrincipalID(r.Context(), subject))
			}
			next.ServeHTTP(w, r)
		})
	}
	if err := api.RegisterRoutes(router, api.Config{DB: db, Logger: zap.NewNop(), AuthMiddleware: caller, Subscriptions: hub}); err != nil {
		log.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("listening on http://%s\n", listener.Addr())
	log.Fatal(http.Serve(listener, router))
}
`

const richHostGoPostgres = `package main

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/http/go/subscribe"

	orm "example.com/schemas/orm/fixture-rich-host-db"
)

func open(ctx context.Context, url, create string, hub subscribe.Hub) (orm.DatabaseInterface, error) {
	pool, err := pgxpool.New(ctx, url)
	if err != nil {
		return nil, err
	}
	if _, err := pool.Exec(ctx, create); err != nil {
		return nil, err
	}
	if _, err := subscribe.ListenPostgresConfig(ctx, pool.Config().ConnConfig, hub); err != nil {
		return nil, err
	}
	return orm.ConnectWithPool(pool)
}
`

const richHostGoSQLite = `package main

import (
	"context"
	"database/sql"

	"github.com/parable-work/superschematic/runtime/http/go/stackconfig"
	"github.com/parable-work/superschematic/runtime/http/go/subscribe"
	_ "modernc.org/sqlite"

	orm "example.com/schemas/orm/fixture-rich-host-db"
)

func open(ctx context.Context, path, create string, hub subscribe.Hub) (orm.DatabaseInterface, error) {
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	if _, err := raw.ExecContext(ctx, create); err != nil {
		return nil, err
	}
	if err := raw.Close(); err != nil {
		return nil, err
	}
	db, err := subscribe.OpenSQLiteDatabase(stackconfig.Database{URL: "sqlite://" + path}, hub)
	if err != nil {
		return nil, err
	}
	return orm.OpenSQLite(ctx, db)
}
`

// richHostRustServer is the Rust server's main, as
// richHostTypeScriptServer. open.rs opens the database.
const richHostRustServer = `mod open;

use std::sync::Arc;

use api::runtime::subscribe::SubscriptionHub;
use api::runtime::{bearer_token, ApiError, Authenticator, Principal};
use api::{build_router_with, Handlers, Implementations, RouterOptions};
use async_trait::async_trait;

struct Bearer;

#[async_trait]
impl Authenticator for Bearer {
    async fn authenticate(&self, request: &http::request::Parts) -> Result<Option<Principal>, ApiError> {
        Ok(bearer_token(&request.headers).map(|subject| Principal::new(subject, Vec::<&str>::new())))
    }
}

#[tokio::main]
async fn main() -> Result<(), Box<dyn std::error::Error + Send + Sync>> {
    let create = std::fs::read_to_string(std::env::var("RICH_TYPE_CREATE")?)?;
    let hub = SubscriptionHub::new();
    let (db, _listener) = open::open(&std::env::var("RICH_TYPE_DATABASE")?, &create, &hub).await?;
    let implementations = Implementations::new(Handlers { authenticator: Arc::new(Bearer) }, db);
    let router = build_router_with(implementations, RouterOptions { subscriptions: hub, ..RouterOptions::default() });
    let listener = tokio::net::TcpListener::bind(("127.0.0.1", 0)).await?;
    println!("listening on http://{}", listener.local_addr()?);
    axum::serve(listener, router).await?;
    Ok(())
}
`

const richHostRustPostgres = `use api::runtime::postgres::{self, Pool};
use api::runtime::stackconfig::Database;
use api::runtime::subscribe::{spawn_postgres_subscription_listener, PostgresSubscriptionListener, SubscriptionHub};

pub async fn open(
    url: &str,
    create: &str,
    hub: &SubscriptionHub,
) -> Result<(Pool, PostgresSubscriptionListener), Box<dyn std::error::Error + Send + Sync>> {
    let pool = postgres::connect(&Database::Url(url.to_owned()))?;
    pool.get().await?.batch_execute(create).await?;
    let listener = spawn_postgres_subscription_listener(Database::Url(url.to_owned()), hub.clone());
    Ok((pool, listener))
}
`

const richHostRustSQLite = `use std::sync::Arc;

use api::runtime::orm::sqlite::{rusqlite, Database};
use api::runtime::subscribe::{spawn_sqlite_subscription_bridge, SqliteSubscriptionBridge, SubscriptionHub};

pub async fn open(
    path: &str,
    create: &str,
    hub: &SubscriptionHub,
) -> Result<(Arc<Database>, SqliteSubscriptionBridge), Box<dyn std::error::Error + Send + Sync>> {
    rusqlite::Connection::open(path)?.execute_batch(create)?;
    let db = Arc::new(Database::open(path)?);
    let bridge = spawn_sqlite_subscription_bridge(Arc::clone(db.wake()), hub.clone());
    Ok((db, bridge))
}
`
