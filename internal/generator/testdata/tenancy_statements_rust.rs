//! What the Rust runtime reads of a tenant's rows by statements of its own
//! for the calendar (D152) and an environment's search (#740), under
//! row-level security, run by TestRustTenantScopedStatementsEndToEnd: each
//! table of fixture-recurrence-db and fixture-search-env-db is a
//! Workspace's. Each create.sql is applied in a schema of its own at
//! TENANCY_TEST_DATABASE_URL, whose rows the database's own role seeds, and
//! the runtime's statements run as a role that is no superuser, which the
//! policies hold.
//!
//! What it reads while it authenticates a request (grants, D156, teams,
//! #735, and restrictions, #931), and what the calendar's routes and MCP
//! tool serve, run over tenant-requests-db. A server authenticates in the
//! tenant the request resolved (the tenant layer runs first). With none
//! resolved a read finds nothing or is refused: it never bypasses the
//! policies, which would answer one tenant's rows to another.
//!
//! So do the search routes and MCP tools (D155, and #740's over
//! tenant-index-db), the active grants' route (#735), and whom the notifier
//! says reads a row (D153); a run's token (D158) resolves over
//! fixture-agent-runs-db, each table a Workspace's.
//!
//! Last, what the notifier, the inbound path (D157, over
//! fixture-parties-db) and the agent dispatcher read and write of their own
//! tables is the task's tenant's, and an environment's index that is a
//! tenant's holds each row in its own. TestRustTenantScopedRuntimeEndToEnd
//! runs their whole suites in one tenant; the cases here hold two apart.

use std::collections::{BTreeMap, HashMap};
use std::future::Future;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use axum::body::Body;
use axum::Router;
use http_body_util::BodyExt;
use runtime::access::routes::{AccessGrantsOperation, AccessGrantsQuery};
use runtime::access::{access_log_of, issue_grant, GrantAuthenticator, IssueGrant, Logged, PostgresTeams, TeamAuthenticator};
use runtime::mcp::{CallOutcome, EndpointTool};
use runtime::moderation::postgres::PostgresRestrictions;
use runtime::moderation::{AuthenticatorOptions, ModerationAuthenticator};
use runtime::orm::agents::{AgentRunRequest, Agents};
use runtime::orm::calendar::{calendar_routes, read_calendar, CalendarOptions, CalendarRead, CalendarRoutes, CalendarTool};
use runtime::orm::inbound::{Inbound, ReceivedMessage, SendInput};
use runtime::orm::notify::{
    AddIdentity, NoticeWork, Notifier, PullInboxSinceOptions, RecipientRef, RegisterPushDevice, ReplyInput, RoutedEvent, RoutedEvents, RoutedHost,
};
use runtime::orm::parties::PartyRef;
use runtime::orm::postgres::{deadpool_postgres, tokio_postgres, Repositories, Tables};
use runtime::orm::search_tables::{
    environment_search_routes, index_environment_search, reindex_environment_search, search_routes, EnvironmentCopy, EnvironmentIndex,
    EnvironmentSearchOptions, EnvironmentSearchRoutes, EnvironmentSearchTool, Indexed, SearchIndexing, SearchOptions, SearchRoutes, SearchTool,
};
use runtime::orm::{Definition, Error, Values};
use runtime::providers::{
    providers_from, ChannelAdapter, ChannelDeliveryMode, ChannelHealth, ConfigValue, DeliveryState, OutboundMessage, OutboundWake,
    ProviderDefinition, ProviderInstance, Providers, ProvidersOptions, RuntimeInterface, SendResult, WakeSendResult,
};
use runtime::queue::QueueDefinition;
use runtime::tenancy::{scope_tenant, tenant_layer, TenantContext, TenantResolutionConfig};
use runtime::worker::WorkerQueue;
use runtime::{bearer_token, ApiError, Authenticator, Principal, PrincipalKind};
use serde_json::{json, Value};
use tower::ServiceExt;

const ALPHA: &str = "00000000-0000-4000-8000-0000000000a1";
const BETA: &str = "00000000-0000-4000-8000-0000000000b2";
const PARTY: &str = "3cKSm7Pv2EM8Wl4z4XvMh1";

type Repos<'a> = Repositories<'a, deadpool_postgres::Transaction<'a>>;

struct Database {
    definition: &'static Definition,
    /// The database's own role, a superuser no policy holds.
    owner: deadpool_postgres::Pool,
    /// The application's role, which the policies hold.
    app: deadpool_postgres::Pool,
    admin: tokio_postgres::Client,
    schema: String,
}

fn pool(config: &tokio_postgres::Config) -> deadpool_postgres::Pool {
    let manager = deadpool_postgres::Manager::new(config.clone(), tokio_postgres::NoTls);
    deadpool_postgres::Pool::builder(manager).max_size(2).build().unwrap()
}

/// Runs `work` in a transaction of the pool's repositories, kept to
/// `tenant`, and commits it.
async fn tx<T>(
    pool: &deadpool_postgres::Pool,
    definition: &Definition,
    tenant: &str,
    work: impl AsyncFnOnce(&Repos<'_>) -> Result<T, Error>,
) -> Result<T, Error> {
    let mut client = pool.get().await.unwrap();
    let tx = client.transaction().await.unwrap();
    // A grant records who made it.
    let repos = Repositories::new(&tx, definition)?.acting(Some(PARTY.to_owned())).with_tenant(TenantContext::for_test(tenant, None));
    let out = work(&repos).await?;
    drop(repos);
    tx.commit().await.unwrap();
    Ok(out)
}

static SCHEMAS: AtomicUsize = AtomicUsize::new(0);

impl Database {
    /// A schema of its own with `ddl` applied, and `seed` run in it.
    async fn open(name: &str, definition: &'static Definition, ddl: &str, seed: &str) -> Self {
        let url = std::env::var("TENANCY_TEST_DATABASE_URL").expect("TENANCY_TEST_DATABASE_URL names the database");
        let mut config: tokio_postgres::Config = url.parse().unwrap();
        let (admin, connection) = config.connect(tokio_postgres::NoTls).await.unwrap();
        tokio::spawn(connection);
        let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
        let schema = format!("tenancy_{name}_{nanos}_{}", SCHEMAS.fetch_add(1, Ordering::Relaxed));
        admin.batch_execute(&format!("CREATE SCHEMA {schema}")).await.unwrap();
        config.options(format!("-c search_path={schema},public"));
        let owner = pool(&config);
        let client = owner.get().await.unwrap();
        client.batch_execute(ddl).await.unwrap();
        client.batch_execute(seed).await.unwrap();
        client
            .batch_execute(&format!(
                "CREATE ROLE {schema} LOGIN PASSWORD 'tenancy' NOSUPERUSER NOBYPASSRLS;
                 GRANT USAGE ON SCHEMA {schema} TO {schema};
                 GRANT ALL ON ALL TABLES IN SCHEMA {schema} TO {schema};
                 GRANT ALL ON ALL SEQUENCES IN SCHEMA {schema} TO {schema}"
            ))
            .await
            .unwrap();
        drop(client);
        config.user(&schema).password("tenancy");
        Self { definition, owner, app: pool(&config), admin, schema }
    }

    /// Creates a row of the tenant's as the database's own role: its key.
    async fn create(&self, tenant: &str, table: &str, row: Value) -> String {
        tx(&self.owner, self.definition, tenant, async |r| {
            let row: Values = row.as_object().unwrap().clone();
            Ok(r.table(table)?.create_one(&row).await?["id"].as_str().unwrap().to_owned())
        })
        .await
        .unwrap()
    }

    async fn drop(self) {
        let Self { owner, app, admin, schema, .. } = self;
        app.close();
        owner.close();
        admin
            .batch_execute(&format!("DROP OWNED BY {schema}; DROP SCHEMA {schema} CASCADE; DROP ROLE {schema}"))
            .await
            .unwrap();
    }
}

fn workspaces() -> String {
    format!("INSERT INTO workspace (id, name) VALUES ('{ALPHA}', 'Alpha'), ('{BETA}', 'Beta');")
}

/// A base62 UUID's hyphenated text, as the queue's message holds it.
fn hyphen(base62: &str) -> String {
    const DIGITS: &str = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";
    let n = base62.chars().fold(0u128, |n, c| n * 62 + DIGITS.find(c).unwrap() as u128);
    let h = format!("{n:032x}");
    format!("{}-{}-{}-{}-{}", &h[0..8], &h[8..12], &h[12..16], &h[16..20], &h[20..])
}

fn case(name: &str) {
    println!("case: {name}");
}

#[tokio::test]
async fn the_calendar_is_the_tenants() {
    case("the calendar as a transaction's first statement holds the occurrences of the tenant's rows alone");
    // A filing of each tenant, with an occurrence due in ten days.
    let seed = format!(
        "{}
         INSERT INTO filing (tenant_id, title) VALUES ('{ALPHA}', 'Alpha''s return'), ('{BETA}', 'Beta''s return');
         INSERT INTO filing_recurrence_occurrences (tenant_id, filing_id, key, due, due_at, state)
           SELECT tenant_id, id, 'first', now() + interval '10 days', now() + interval '10 days', 'open' FROM filing",
        workspaces()
    );
    let db = Database::open("calendar", calendar_types::orm::postgres_definition().unwrap(), include_str!("../create_calendar.sql"), &seed).await;
    let worker = Principal::new("worker", ["filings.work"]);
    let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_millis() as i64;
    let read = CalendarRead {
        from: now.to_string(),
        to: (now + 45 * 86_400_000).to_string(),
        sources: Some(vec!["filing".to_owned()]),
        ..CalendarRead::default()
    };
    for (tenant, title) in [(ALPHA, "Alpha's return"), (BETA, "Beta's return")] {
        let calendar = tx(&db.app, db.definition, tenant, async |r| read_calendar(r, Some(&worker), &read, &CalendarOptions::default()).await)
            .await
            .unwrap();
        assert_eq!(calendar.entries.iter().map(|entry| entry.title.as_str()).collect::<Vec<_>>(), [title]);
    }
    db.drop().await;
}

/// The source database, each tenant with a note, and the environment's
/// search database; the notes' keys, alpha's and then beta's.
async fn environment() -> (Database, Database, [String; 2]) {
    let source = Database::open("source", source_types::orm::postgres_definition().unwrap(), include_str!("../create_source.sql"), &workspaces()).await;
    let index = Database::open("index", index_types::orm::postgres_definition().unwrap(), include_str!("../create_index.sql"), "").await;
    let note = async |tenant, title: &str| source.create(tenant, "Note", json!({ "project": "p1", "title": title })).await;
    let notes = [note(ALPHA, "Harbour lights").await, note(BETA, "Harbour bridge").await];
    (source, index, notes)
}

/// The rows the environment's index holds, tombstones left out: each
/// title, and how many entries its reach has.
async fn copied(index: &Database) -> Vec<(String, i32)> {
    let client = index.owner.get().await.unwrap();
    let rows = client
        .query("SELECT title, COALESCE(cardinality(reach), 0) FROM environment_search_index WHERE text_hash IS NOT NULL ORDER BY title", &[])
        .await
        .unwrap();
    rows.iter().map(|row| (row.get(0), row.get(1))).collect()
}

/// Indexes a source's row and copies it, as its queue's worker does.
async fn copy_row(source: &Database, index: &Database, table: &str, key: &str) -> Indexed {
    let client = index.app.get().await.unwrap();
    let copy = EnvironmentCopy { database: "app", index: EnvironmentIndex::new(&client, index.definition) };
    let message = SearchIndexing { source_table: table.to_owned(), source_key: hyphen(key) };
    let mut worker = source.app.get().await.unwrap();
    index_environment_search(&mut worker, source.definition, &copy, &message, &SearchOptions::default()).await.unwrap()
}

/// Grants the party alpha's note, through a role that reaches nothing else.
async fn grant(source: &Database, note: &str) -> String {
    source.create(ALPHA, "Role", json!({ "name": "viewer", "permissions": [], "reaches": [] })).await;
    let input = IssueGrant {
        holder: PARTY.to_owned(),
        holder_kind: PrincipalKind::Party,
        role: "viewer".to_owned(),
        target_type: "Note".to_owned(),
        target_id: note.to_owned(),
        starts_at: None,
        ends_at: None,
        ends_when: None,
    };
    let issued = tx(&source.app, source.definition, ALPHA, async |r| issue_grant(r, &input).await).await.unwrap();
    issued.grant["id"].as_str().unwrap().to_owned()
}

#[tokio::test]
async fn a_row_and_its_reach_are_copied() {
    case("a row and the reach of its tenant's grants are copied to the environment's index");
    let (source, index, notes) = environment().await;
    for note in &notes {
        assert_eq!(copy_row(&source, &index, "Note", note).await, Indexed::Indexed);
    }
    assert_eq!(copied(&index).await, [("Harbour bridge".to_owned(), 0), ("Harbour lights".to_owned(), 0)]);
    // A grant's own message, and a row's copy after it, hold its reach.
    let granted = grant(&source, &notes[0]).await;
    let expected = [("Harbour bridge".to_owned(), 0), ("Harbour lights".to_owned(), 1)];
    assert_eq!(copy_row(&source, &index, "Grant", &granted).await, Indexed::Grant);
    assert_eq!(copied(&index).await, expected);
    for note in &notes {
        copy_row(&source, &index, "Note", note).await;
    }
    assert_eq!(copied(&index).await, expected);
    source.drop().await;
    index.drop().await;
}

#[tokio::test]
async fn a_reindex_copies_every_tenants_rows() {
    case("a reindex of the environment's index keeps and copies the rows of every tenant");
    let (source, index, notes) = environment().await;
    grant(&source, &notes[0]).await;
    for note in &notes {
        copy_row(&source, &index, "Note", note).await;
    }
    let client = index.app.get().await.unwrap();
    let copy = EnvironmentCopy { database: "app", index: EnvironmentIndex::new(&client, index.definition) };
    let mut worker = source.app.get().await.unwrap();
    assert_eq!(reindex_environment_search(&mut worker, source.definition, &copy, None, Some(1)).await.unwrap(), 2);
    assert_eq!(copied(&index).await, [("Harbour bridge".to_owned(), 0), ("Harbour lights".to_owned(), 1)]);
    // The setting is each transaction's: the connection keeps none.
    let left: Option<String> = worker.query_one("SELECT current_setting('app.tenant_bypass', true)", &[]).await.unwrap().get(0);
    assert_eq!(left.unwrap_or_default(), "");
    drop(worker);
    drop(client);
    source.drop().await;
    index.drop().await;
}

const ADA: &str = "00000000-0000-4000-8000-0000000000c3";
const BEN: &str = "00000000-0000-4000-8000-0000000000d4";

/// The user whose subject the bearer credential is, as an identity service
/// would establish it.
struct Callers;

#[async_trait::async_trait]
impl Authenticator for Callers {
    async fn authenticate(&self, request: &http::request::Parts) -> Result<Option<Principal>, ApiError> {
        Ok(bearer_token(&request.headers).map(|subject| Principal::new(subject, Vec::<String>::new())))
    }
}

/// A request `credential` makes, in the tenant the tenant layer resolved,
/// or in none.
fn request(tenant: Option<&str>, credential: &str) -> http::request::Parts {
    let mut parts = http::Request::builder()
        .header(http::header::AUTHORIZATION, format!("Bearer {credential}"))
        .body(())
        .unwrap()
        .into_parts()
        .0;
    if let Some(tenant) = tenant {
        parts.extensions.insert(TenantContext::for_test(tenant, None));
    }
    parts
}

/// tenant-requests-db with `seed`, and its tables as the application's role
/// reaches them.
async fn requests(seed: &str) -> (Database, Tables) {
    let accounts = format!("INSERT INTO account (id, email) VALUES ('{ADA}', 'ada@example.test'), ('{BEN}', 'ben@example.test');");
    let seed = format!("{}{accounts}{seed}", workspaces());
    let db = Database::open("requests", requests_types::orm::postgres_definition().unwrap(), include_str!("../create_requests.sql"), &seed).await;
    let tables = Tables::new(db.app.clone(), requests_types::orm::postgres_definition);
    (db, tables)
}

/// Neither setting outlives a read's transaction on the pool's connections.
async fn no_setting_is_left(db: &Database) {
    let clients = [db.app.get().await.unwrap(), db.app.get().await.unwrap()];
    for client in &clients {
        let row = client
            .query_one("SELECT COALESCE(current_setting('app.tenant_id', true), ''), COALESCE(current_setting('app.tenant_bypass', true), '')", &[])
            .await
            .unwrap();
        assert_eq!((row.get::<_, String>(0), row.get::<_, String>(1)), (String::new(), String::new()));
    }
}

#[tokio::test]
async fn teams_are_the_requests_tenants() {
    case("a caller's teams are those of the request's tenant, and a cache keeps each tenant's apart");
    // Ada is in each tenant's inner team, which is in its outer one.
    let team = |tenant: &str, n: u32| format!("00000000-0000-4000-8000-0000000{}{n:03}", &tenant[34..]);
    let mut seed = String::new();
    for tenant in [ALPHA, BETA] {
        let (inner, outer) = (team(tenant, 1), team(tenant, 2));
        seed += &format!(
            "INSERT INTO team (id, tenant_id, name) VALUES ('{inner}', '{tenant}', 'Inner'), ('{outer}', '{tenant}', 'Outer');
             INSERT INTO team_member (tenant_id, team, member) VALUES ('{tenant}', '{inner}', '{ADA}'), ('{tenant}', '{outer}', '{inner}');"
        );
    }
    let (db, tables) = requests(&seed).await;
    let authenticator = || TeamAuthenticator::new(Arc::new(PostgresTeams::new(tables.clone()).unwrap()), Arc::new(Callers));
    let teams_in = async |authenticator: &TeamAuthenticator, tenant: Option<&str>| {
        let mut teams = authenticator.authenticate(&request(tenant, ADA)).await.unwrap().unwrap().teams.unwrap_or_default();
        teams.sort();
        teams
    };
    let own = |tenant| vec![team(tenant, 1), team(tenant, 2)];
    for authenticator in [authenticator(), authenticator().with_singleflight_ttl(Duration::from_secs(60))] {
        for tenant in [ALPHA, BETA, ALPHA] {
            assert_eq!(teams_in(&authenticator, Some(tenant)).await, own(tenant));
        }
        assert!(teams_in(&authenticator, None).await.is_empty());
        // The task's tenant, for a request made in process that carries none.
        assert_eq!(scope_tenant(TenantContext::for_test(BETA, None), teams_in(&authenticator, None)).await, own(BETA));
    }
    no_setting_is_left(&db).await;
    db.drop().await;
}

#[tokio::test]
async fn a_restriction_is_the_requests_tenants() {
    case("a caller's restriction is the request's tenant's alone");
    let ban = |tenant: &str, who: &str, reason: &str| {
        format!(
            "INSERT INTO moderation_restriction (tenant_id, principal_id, kind, sanitized_reason, issued_by, starts_at)
               VALUES ('{tenant}', '{who}', 'ban', '{reason}', 'moderator', now() - interval '1 day');"
        )
    };
    let (db, tables) = requests(&(ban(ALPHA, ADA, "Spam in alpha") + &ban(BETA, BEN, "Spam in beta"))).await;
    // The owner's role, which the policies do not hold, is held to the
    // tenant by the statement itself.
    let owner = Tables::new(db.owner.clone(), requests_types::orm::postgres_definition);
    for tables in [&tables, &owner] {
        let authenticator = ModerationAuthenticator::new(
            Arc::new(PostgresRestrictions::from_tables(tables, "moderation_restriction")),
            Arc::new(Callers),
            AuthenticatorOptions::default(),
        );
        let refused = async |tenant: Option<&str>, who: &str| {
            let answer = authenticator.authenticate(&request(tenant, who)).await;
            answer.err().map(|err| {
                assert_eq!(err.code, "account_banned", "{err:?}");
                err.message
            })
        };
        assert_eq!(refused(Some(ALPHA), ADA).await.as_deref(), Some("Spam in alpha"));
        assert_eq!(refused(Some(ALPHA), BEN).await, None);
        assert_eq!(refused(Some(BETA), BEN).await.as_deref(), Some("Spam in beta"));
        assert_eq!(refused(Some(BETA), ADA).await, None);
        // With no tenant, no tenant's.
        assert_eq!(refused(None, ADA).await, None);
        assert_eq!(refused(None, BEN).await, None);
    }
    no_setting_is_left(&db).await;
    db.drop().await;
}

const VIEWER: &str = "INSERT INTO role (name, permissions) VALUES ('viewer', ARRAY['meetings.read']);";

/// Grants the party alpha's meeting: the grant's token.
async fn meeting_grant(db: &Database) -> String {
    let meeting = db.create(ALPHA, "Meeting", json!({ "title": "Alpha's review", "startsAt": "2026-06-01T12:00:00Z" })).await;
    let input = IssueGrant {
        holder: PARTY.to_owned(),
        holder_kind: PrincipalKind::Party,
        role: "viewer".to_owned(),
        target_type: "Meeting".to_owned(),
        target_id: meeting,
        starts_at: None,
        ends_at: None,
        // The grant ends with its target's state, which a call reads.
        ends_when: Some(runtime::access::EndsWhen { field: "title".to_owned(), state: "Cancelled".to_owned() }),
    };
    tx(&db.app, db.definition, ALPHA, async |r| issue_grant(r, &input).await).await.unwrap().token
}

#[tokio::test]
async fn a_grant_is_its_tenants() {
    case("a grant's token is its holder's in the grant's tenant alone");
    let (db, tables) = requests(VIEWER).await;
    let token = meeting_grant(&db).await;
    let grants = GrantAuthenticator::new(tables).unwrap();
    let holder = grants.authenticate(&request(Some(ALPHA), &token)).await.unwrap().unwrap();
    assert_eq!(holder.subject, PARTY);
    assert_eq!(holder.permissions, ["meetings.read"]);
    for tenant in [Some(BETA), None] {
        assert_eq!(grants.authenticate(&request(tenant, &token)).await.unwrap_err().status, http::StatusCode::UNAUTHORIZED);
    }
    let client = db.owner.get().await.unwrap();
    client.batch_execute("UPDATE meeting SET title = 'Cancelled'").await.unwrap();
    assert_eq!(grants.authenticate(&request(Some(ALPHA), &token)).await.unwrap_err().status, http::StatusCode::UNAUTHORIZED);
    drop(client);
    no_setting_is_left(&db).await;
    db.drop().await;
}

#[tokio::test]
async fn a_call_is_recorded_in_its_tenant() {
    case("a call made with a grant's token is recorded in the tenant's access log");
    let (db, tables) = requests("").await;
    let logged = Logged::new(Callers, Arc::new(access_log_of(&tables).unwrap().unwrap()));
    let holder = Principal::new(PARTY, Vec::<String>::new()).of_kind(PrincipalKind::Party).with_credential(runtime::Credential {
        kind: runtime::CredentialKind::Grant,
        id: ADA.to_owned(),
    });
    let call = logged.called(Some(&holder), "getMeeting", &http::Method::GET);
    scope_tenant(TenantContext::for_test(ALPHA, None), call).await.unwrap();
    let client = db.owner.get().await.unwrap();
    let rows = client.query("SELECT tenant_id::text, operation FROM access_entry", &[]).await.unwrap();
    let rows: Vec<(String, String)> = rows.iter().map(|row| (row.get(0), row.get(1))).collect();
    assert_eq!(rows, [(ALPHA.to_owned(), "getMeeting".to_owned())]);
    drop(client);
    no_setting_is_left(&db).await;
    db.drop().await;
}

/// A meeting of each tenant, in ten days.
fn meetings() -> String {
    format!(
        "{VIEWER}
         INSERT INTO meeting (tenant_id, title, starts_at)
           VALUES ('{ALPHA}', 'Alpha''s review', now() + interval '10 days'), ('{BETA}', 'Beta''s review', now() + interval '10 days');"
    )
}

/// The routes as alpha.test and beta.test serve them, each its tenant's; any
/// other host reaches them with no tenant.
fn by_host(routes: Router) -> Router {
    let hosts = HashMap::from([("alpha.test".to_owned(), ALPHA.to_owned()), ("beta.test".to_owned(), BETA.to_owned())]);
    routes.layer(tenant_layer(TenantResolutionConfig::host(Arc::new(hosts)).with_fail_closed_on_unknown_host(false)))
}

/// The calendar's window: the 45 days from now.
fn window() -> (i64, i64) {
    let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_millis() as i64;
    (now, now + 45 * 86_400_000)
}

/// An answer of a router's routes to a call `who` makes of `host`: its
/// status and its text.
async fn call(router: &Router, host: &str, method: &str, path: &str, who: Option<&str>, body: Option<Value>) -> (u16, String) {
    let mut request = http::Request::builder().method(method).uri(path).header(http::header::HOST, host);
    if let Some(who) = who {
        request = request.header(http::header::AUTHORIZATION, format!("Bearer {who}"));
    }
    let body = body.map_or_else(Body::empty, |body| Body::from(body.to_string()));
    let response = router.clone().oneshot(request.body(body).unwrap()).await.unwrap();
    let status = response.status().as_u16();
    let bytes = response.into_body().collect().await.unwrap().to_bytes();
    (status, String::from_utf8(bytes.to_vec()).unwrap())
}

#[tokio::test]
async fn the_calendars_routes_are_the_tenants() {
    case("the calendar's routes serve the request's tenant, and a feed in its own tenant alone");
    let (db, tables) = requests(&meetings()).await;
    let router = by_host(calendar_routes(CalendarRoutes::new(tables, Arc::new(Callers))));
    let (from, to) = window();
    let read = format!("/api/calendar?from={from}&to={to}");
    for (host, own, other) in [("alpha.test", "Alpha's review", "Beta's review"), ("beta.test", "Beta's review", "Alpha's review")] {
        let (status, text) = call(&router, host, "GET", &read, Some(ADA), None).await;
        assert_eq!(status, 200, "{text}");
        assert!(text.contains(own) && !text.contains(other), "{text}");
    }
    // With no tenant, no tenant's.
    let (_, text) = call(&router, "other.test", "GET", &read, Some(ADA), None).await;
    assert!(!text.contains("review"), "{text}");

    // A feed: issued, fetched, rotated and revoked in alpha, and no feed
    // in beta or in no tenant.
    let feed = |answer: &str| -> (String, String) {
        let data = serde_json::from_str::<Value>(answer).unwrap()["data"].clone();
        (data["id"].as_str().unwrap().to_owned(), data["path"].as_str().unwrap().to_owned())
    };
    let ask = json!({ "role": "viewer", "detail": "full" });
    let (status, text) = call(&router, "alpha.test", "POST", "/api/calendar/feeds", Some(ADA), Some(ask)).await;
    assert_eq!(status, 201, "{text}");
    let (id, path) = feed(&text);
    let (status, text) = call(&router, "alpha.test", "GET", &path, None, None).await;
    assert_eq!(status, 200, "{text}");
    assert!(text.contains("Alpha's review") && !text.contains("Beta's review"), "{text}");
    for host in ["beta.test", "other.test"] {
        assert_eq!(call(&router, host, "GET", &path, None, None).await.0, 401);
        assert_eq!(call(&router, host, "POST", &format!("/api/calendar/feeds/{id}/rotate"), Some(ADA), None).await.0, 404);
        assert_eq!(call(&router, host, "DELETE", &format!("/api/calendar/feeds/{id}"), Some(ADA), None).await.0, 404);
    }
    let (status, text) = call(&router, "alpha.test", "POST", &format!("/api/calendar/feeds/{id}/rotate"), Some(ADA), None).await;
    assert_eq!(status, 200, "{text}");
    let (rotated, fresh) = feed(&text);
    assert_eq!(call(&router, "alpha.test", "GET", &path, None, None).await.0, 401);
    assert_eq!(call(&router, "alpha.test", "GET", &fresh, None, None).await.0, 200);
    assert_eq!(call(&router, "alpha.test", "DELETE", &format!("/api/calendar/feeds/{rotated}"), Some(ADA), None).await.0, 204);
    assert_eq!(call(&router, "alpha.test", "GET", &fresh, None, None).await.0, 401);
    no_setting_is_left(&db).await;
    db.drop().await;
}

#[tokio::test]
async fn the_calendars_tool_is_the_tenants() {
    case("the calendar's MCP tool reads the tenant's calendar");
    let (db, tables) = requests(&meetings()).await;
    let tool = CalendarTool { tables, options: CalendarOptions::default() };
    let (from, to) = window();
    let arguments = json!({ "from": from.to_string(), "to": to.to_string() }).as_object().unwrap().clone();
    let ada = Principal::new(ADA, Vec::<String>::new());
    for (tenant, title) in [(ALPHA, "Alpha's review"), (BETA, "Beta's review")] {
        let outcome = scope_tenant(TenantContext::for_test(tenant, None), tool.call(&ada, &arguments)).await.unwrap();
        let CallOutcome::Result(calendar) = outcome else { panic!("the tool refused its arguments") };
        let titles: Vec<&str> = calendar["entries"].as_array().unwrap().iter().map(|entry| entry["title"].as_str().unwrap()).collect();
        assert_eq!(titles, [title]);
    }
    // With no tenant, no tenant's.
    if let Ok(CallOutcome::Result(calendar)) = tool.call(&ada, &arguments).await {
        assert_eq!(calendar["entries"], json!([]));
    }
    no_setting_is_left(&db).await;
    db.drop().await;
}

/// What a search route's answer or a tool's result holds: each hit's title,
/// and how many there are.
fn hits(found: &Value) -> (Vec<&str>, u64) {
    let titles = found["items"].as_array().unwrap().iter().map(|item| item["title"].as_str().unwrap()).collect();
    (titles, found["total"].as_u64().unwrap())
}

/// Holds a search route and a search tool to the tenant each call is made
/// in: a memo of each tenant matches the words.
async fn searches(routes: Router, tool: &dyn EndpointTool) {
    let router = by_host(routes);
    let ada = Principal::new(ADA, Vec::<String>::new());
    let arguments = json!({ "q": "review" }).as_object().unwrap().clone();
    for (host, tenant, title) in [("alpha.test", ALPHA, "Alpha's review"), ("beta.test", BETA, "Beta's review")] {
        let (status, text) = call(&router, host, "GET", "/api/search?q=review", Some(ADA), None).await;
        assert_eq!(status, 200, "{text}");
        assert_eq!(hits(&serde_json::from_str::<Value>(&text).unwrap()["data"]), (vec![title], 1));
        let outcome = scope_tenant(TenantContext::for_test(tenant, None), tool.call(&ada, &arguments)).await.unwrap();
        let CallOutcome::Result(found) = outcome else { panic!("the tool refused its arguments") };
        assert_eq!(hits(&found), (vec![title], 1));
    }
    // With no tenant, no tenant's: the search is refused.
    let (status, text) = call(&router, "other.test", "GET", "/api/search?q=review", Some(ADA), None).await;
    assert_eq!(status, 403, "{text}");
    assert!(!text.contains("review"), "{text}");
    assert!(tool.call(&ada, &arguments).await.is_err());
}

#[tokio::test]
async fn a_search_is_the_tenants() {
    case("the search route and its MCP tool find the request's tenant's rows alone");
    let seed = format!(
        "INSERT INTO search_index (tenant_id, source_table, source_key, title)
           VALUES ('{ALPHA}', 'Memo', gen_random_uuid()::text, 'Alpha''s review'), ('{BETA}', 'Memo', gen_random_uuid()::text, 'Beta''s review');"
    );
    let (db, tables) = requests(&seed).await;
    // The owner's role, which the policies do not hold, is held to the
    // tenant by the statement itself.
    for tables in [tables, Tables::new(db.owner.clone(), requests_types::orm::postgres_definition)] {
        let tool = SearchTool { tables: tables.clone(), options: SearchOptions::default() };
        searches(search_routes(SearchRoutes::new(tables, Arc::new(Callers))), &tool).await;
    }
    no_setting_is_left(&db).await;
    db.drop().await;
}

#[tokio::test]
async fn an_environments_search_is_the_tenants() {
    case("the environment's search route and its MCP tool find the request's tenant's rows alone");
    let seed = format!(
        "{}
         INSERT INTO environment_search_index (tenant_id, database, source_table, source_key, title, version)
           VALUES ('{ALPHA}', 'app', 'Memo', gen_random_uuid()::text, 'Alpha''s review', 1),
                  ('{BETA}', 'app', 'Memo', gen_random_uuid()::text, 'Beta''s review', 2);",
        workspaces()
    );
    let definition = tenant_index_types::orm::postgres_definition;
    let db = Database::open("tenant_index", definition().unwrap(), include_str!("../create_tenant_index.sql"), &seed).await;
    let sources = BTreeMap::from([("app".to_owned(), requests_types::orm::postgres_definition().unwrap())]);
    for pool in [&db.app, &db.owner] {
        let index = Tables::new(pool.clone(), definition);
        let tool = EnvironmentSearchTool { index: index.clone(), sources: sources.clone(), options: EnvironmentSearchOptions::default() };
        searches(environment_search_routes(EnvironmentSearchRoutes::new(index, sources.clone(), Arc::new(Callers))), &tool).await;
    }
    no_setting_is_left(&db).await;
    db.drop().await;
}

/// A grant to `holder` of a row through the role `role`: its key and token.
async fn grants_row(db: &Database, tenant: &str, holder: (&str, PrincipalKind), role: &str, target: (&str, &str)) -> (String, String) {
    let input = IssueGrant {
        holder: holder.0.to_owned(),
        holder_kind: holder.1,
        role: role.to_owned(),
        target_type: target.0.to_owned(),
        target_id: target.1.to_owned(),
        starts_at: None,
        ends_at: None,
        ends_when: None,
    };
    let issued = tx(&db.app, db.definition, tenant, async |r| issue_grant(r, &input).await).await.unwrap();
    (issued.grant["id"].as_str().unwrap().to_owned(), issued.token)
}

#[tokio::test]
async fn the_active_grants_are_the_tenants() {
    case("the active grants' route lists the request's tenant's grants alone");
    let (db, tables) = requests(VIEWER).await;
    // Ada's memo in alpha, Ben's in beta, and the party's grant of each;
    // alpha's ends with its target's state, which the list reads.
    let memo = async |tenant, owner: &str| db.create(tenant, "Memo", json!({ "title": "Review", "owner": owner })).await;
    let (alpha, beta) = (memo(ALPHA, ADA).await, memo(BETA, BEN).await);
    let (on_alpha, _) = grants_row(&db, ALPHA, (PARTY, PrincipalKind::Party), "viewer", ("Memo", &alpha)).await;
    let (on_beta, _) = grants_row(&db, BETA, (PARTY, PrincipalKind::Party), "viewer", ("Memo", &beta)).await;
    let client = db.owner.get().await.unwrap();
    client.batch_execute("UPDATE \"grant\" SET ends_when_field = 'title', ends_when_state = 'Closed'").await.unwrap();
    drop(client);

    let route = AccessGrantsOperation::new("access.admin", &[("Memo", "owner")]);
    let query = |holder: Option<&str>, table: Option<&str>, key: Option<&str>| {
        AccessGrantsQuery::new(holder.as_ref(), table.as_ref(), key.as_ref()).unwrap()
    };
    let every = || query(None, None, None);
    let of_target = |key: &str| query(None, Some("Memo"), Some(key));
    let of_party = || query(Some(PARTY), None, None);
    let listed = async |tenant: Option<&str>, principal: Principal, query: AccessGrantsQuery| -> Result<Vec<String>, u16> {
        let read = tables.active_grants_route(route, Some(principal), query);
        let answer = match tenant {
            Some(tenant) => scope_tenant(TenantContext::for_test(tenant, None), read).await,
            None => read.await,
        };
        answer
            .map(|grants| grants.as_array().unwrap().iter().map(|grant| grant["id"].as_str().unwrap().to_owned()).collect())
            .map_err(|err| err.status.as_u16())
    };
    let administrator = || Principal::new(ADA, ["access.admin"]);
    let user = |who: &str| Principal::new(who, Vec::<String>::new());
    let party = || Principal::new(PARTY, Vec::<String>::new()).of_kind(PrincipalKind::Party);
    for (tenant, own, target, other, owner) in [(ALPHA, &on_alpha, &alpha, &beta, ADA), (BETA, &on_beta, &beta, &alpha, BEN)] {
        let own = Ok(vec![own.clone()]);
        assert_eq!(listed(Some(tenant), administrator(), every()).await, own);
        assert_eq!(listed(Some(tenant), administrator(), of_target(other)).await, Ok(Vec::new()));
        assert_eq!(listed(Some(tenant), party(), of_party()).await, own);
        // A row's owner lists its grants, in the row's tenant alone.
        assert_eq!(listed(Some(tenant), user(owner), of_target(target)).await, own);
        let elsewhere = if tenant == ALPHA { BETA } else { ALPHA };
        assert_eq!(listed(Some(elsewhere), user(owner), of_target(target)).await, Err(403));
    }
    // With no tenant, no tenant's: the list is refused.
    assert_eq!(listed(None, administrator(), every()).await, Err(403));
    assert_eq!(listed(None, party(), of_party()).await, Err(403));
    assert_eq!(listed(None, user(ADA), of_target(&alpha)).await, Err(403));
    no_setting_is_left(&db).await;
    db.drop().await;
}

/// A run of alpha's, running and acting for the principal `acting_for`
/// names, a kind, an id and a party's table.
fn run(id: &str, acting_for: (&str, &str, &str)) -> String {
    let (kind, subject, table) = acting_for;
    format!(
        "INSERT INTO agent_run (id, tenant_id, status, agent, agent_name, definition_version, \"trigger\", targets, acting_for_kind, acting_for, acting_for_table)
           VALUES ('{id}', '{ALPHA}', 'running', gen_random_uuid(), 'reviewer', 1, 'manual', '[]', '{kind}', '{subject}', NULLIF('{table}', ''));"
    )
}

#[tokio::test]
async fn a_runs_token_is_its_tenants() {
    case("a run's token is the run's principal in the run's tenant alone");
    const FOR_ADA: &str = "00000000-0000-4000-8000-0000000000e5";
    const FOR_CUSTOMER: &str = "00000000-0000-4000-8000-0000000000e6";
    const TASK: &str = "00000000-0000-4000-8000-0000000000f7";
    // The agent may do more than whom it acts for: a user by its role, or a
    // customer by its grant, each read in the run's tenant.
    let seed = format!(
        "{}
         INSERT INTO account (id, email) VALUES ('{ADA}', 'ada@example.test');
         INSERT INTO task (id, tenant_id, title, state) VALUES ('{TASK}', '{ALPHA}', 'Fix the pump', 'open');
         INSERT INTO role (name, permissions, reaches)
           VALUES ('worker-agent', ARRAY['tasks.read', 'tasks.write', 'invoices.pay'], ARRAY['TaskNote:task', 'Invoice:task']),
                  ('reader', ARRAY['tasks.read'], NULL),
                  ('customer', ARRAY['tasks.write'], ARRAY['TaskNote:task']);
         INSERT INTO user_role_grant (tenant_id, user_id, role_id) SELECT '{ALPHA}', '{ADA}', id FROM role WHERE name = 'reader';
         INSERT INTO user_role_grant (tenant_id, user_id, role_id) SELECT '{BETA}', '{ADA}', id FROM role WHERE name = 'customer';
         {}{}",
        workspaces(),
        run(FOR_ADA, ("user", ADA, "")),
        run(FOR_CUSTOMER, ("party", &hyphen(PARTY), "Customer")),
    );
    let definition = agents_types::orm::postgres_definition;
    let db = Database::open("agents", definition().unwrap(), include_str!("../create_agents.sql"), &seed).await;
    let on_task = ("Task", TASK);
    let (_, for_ada) = grants_row(&db, ALPHA, (FOR_ADA, PrincipalKind::Agent), "worker-agent", on_task).await;
    let (_, for_customer) = grants_row(&db, ALPHA, (FOR_CUSTOMER, PrincipalKind::Agent), "worker-agent", on_task).await;
    grants_row(&db, ALPHA, (PARTY, PrincipalKind::Party), "customer", on_task).await;

    let requests = QueueDefinition::parse(agents_types::queues::AGENT_RUN_REQUEST_QUEUE).unwrap();
    let agents = Agents::new(Tables::new(db.app.clone(), definition), requests, "http://127.0.0.1:9/api/agents").unwrap();
    let runs = agents.authenticator(None).unwrap();
    for (run, token, permission, reaches) in
        [(FOR_ADA, &for_ada, "tasks.read", vec!["Invoice", "TaskNote"]), (FOR_CUSTOMER, &for_customer, "tasks.write", vec!["TaskNote"])]
    {
        let as_requested = runs.authenticate(&request(Some(ALPHA), token)).await.unwrap().unwrap();
        // The agent routes read the token in the task's tenant.
        let as_served = scope_tenant(TenantContext::for_test(ALPHA, None), agents.principal_of(token)).await.unwrap().unwrap();
        for principal in [as_requested, as_served] {
            assert_eq!((principal.kind, hyphen(&principal.subject)), (PrincipalKind::Agent, run.to_owned()));
            assert_eq!(principal.permissions, [permission]);
            let grants = principal.grants.as_ref().unwrap();
            assert_eq!(grants.iter().map(|grant| hyphen(&grant.target_id)).collect::<Vec<_>>(), [TASK]);
            assert_eq!(grants[0].reaches.keys().map(String::as_str).collect::<Vec<_>>(), reaches);
        }
        for tenant in [Some(BETA), None] {
            assert_eq!(runs.authenticate(&request(tenant, token)).await.unwrap_err().status, http::StatusCode::UNAUTHORIZED);
        }
        assert!(scope_tenant(TenantContext::for_test(BETA, None), agents.principal_of(token)).await.unwrap().is_none());
        assert!(agents.principal_of(token).await.unwrap().is_none());
    }
    no_setting_is_left(&db).await;
    db.drop().await;
}

/// tenant-requests-db with what decides who reads a memo: Ada is in a team
/// of each tenant and has a role in each, and the party has a grant of a
/// memo of alpha's.
struct Readers {
    db: Database,
    tables: Tables,
    /// Alpha's memo whose audience is Ben and alpha's team.
    teams: String,
    /// Alpha's memo whose audience is Ben and beta's team, by its id.
    others: String,
    /// Alpha's memo everyone sees, which the party has a grant of.
    open: String,
    /// Alpha's memo everyone sees, and no grant's.
    ungranted: String,
}

/// What a reader reads of alpha's memos, and the permissions it holds:
/// `teams`, `others`, `open` and `ungranted`.
type Read = ([bool; 4], Option<Vec<String>>);

impl Readers {
    async fn open() -> Self {
        let team = |tenant: &str| format!("00000000-0000-4000-8000-0000000{}001", &tenant[34..]);
        let mut seed = "INSERT INTO role (name, permissions) VALUES ('viewer', ARRAY['alpha.read']), ('editor', ARRAY['beta.write']);".to_owned();
        for (tenant, role) in [(ALPHA, "viewer"), (BETA, "editor")] {
            let team = team(tenant);
            seed += &format!(
                "INSERT INTO team (id, tenant_id, name) VALUES ('{team}', '{tenant}', 'Reviewers');
                 INSERT INTO team_member (tenant_id, team, member) VALUES ('{tenant}', '{team}', '{ADA}');
                 INSERT INTO user_role_grant (tenant_id, user_id, role_id) SELECT '{tenant}', '{ADA}', id FROM role WHERE name = '{role}';"
            );
        }
        let (db, tables) = requests(&seed).await;
        let memo = async |audience: Option<String>| {
            let row = match audience {
                Some(team) => json!({ "title": "Review", "owner": BEN, "audience": "named", "audienceNamed": [team] }),
                None => json!({ "title": "Review", "owner": BEN }),
            };
            db.create(ALPHA, "Memo", row).await
        };
        let (teams, others) = (memo(Some(team(ALPHA))).await, memo(Some(team(BETA))).await);
        let (open, ungranted) = (memo(None).await, memo(None).await);
        grants_row(&db, ALPHA, (PARTY, PrincipalKind::Party), "viewer", ("Memo", &open)).await;
        Self { db, tables, teams, others, open, ungranted }
    }

    fn memos(&self) -> [String; 4] {
        [self.teams.clone(), self.others.clone(), self.open.clone(), self.ungranted.clone()]
    }

    fn notifier(&self) -> Notifier {
        Notifier::new(self.tables.clone(), QueueDefinition::parse(requests_types::queues::NOTICE_WORK_QUEUE).unwrap()).unwrap()
    }
}

/// Ada, and the party.
fn readers() -> [RecipientRef; 2] {
    let party = RecipientRef { kind: "party".to_owned(), id: PARTY.to_owned(), table: None };
    [RecipientRef::user(ADA), party]
}

/// What Ada and the party read of alpha's memos in alpha, and that Ada's
/// role there is what it may do.
fn in_alpha() -> [Read; 2] {
    [([true, false, true, true], Some(vec!["alpha.read".to_owned()])), ([false, false, true, false], None)]
}

#[tokio::test]
async fn a_reader_is_the_tenants() {
    case("a reader reads a row through its teams, grants and roles in the task's tenant alone");
    let fixture = Readers::open().await;
    let notifier = fixture.notifier();
    let read = async |tenant: Option<&str>| {
        let mut out = Vec::new();
        for reader in readers() {
            let mut reads = [false; 4];
            for (slot, memo) in reads.iter_mut().zip(fixture.memos()) {
                let read = notifier.reads_row(Some(&reader), "Memo", &memo);
                *slot = match tenant {
                    Some(tenant) => scope_tenant(TenantContext::for_test(tenant, None), read).await.unwrap(),
                    None => read.await.unwrap_or(false),
                };
            }
            out.push(reads);
        }
        out
    };
    assert_eq!(read(Some(ALPHA)).await, in_alpha().map(|(reads, _)| reads));
    for tenant in [Some(BETA), None] {
        assert_eq!(read(tenant).await, [[false; 4]; 2]);
    }
    no_setting_is_left(&fixture.db).await;
    fixture.db.drop().await;
}

/// What each reader read as an event was routed, in the route's
/// transaction, after the event's row was read as the system.
struct Hook {
    memos: [String; 4],
    read: Mutex<Vec<Read>>,
}

#[async_trait::async_trait]
impl RoutedEvents for Hook {
    async fn routed(&self, host: &RoutedHost<'_, '_>, event: &RoutedEvent) -> Result<(), runtime::BoxError> {
        host.record("Memo", event.key.as_deref().unwrap()).await?;
        for reader in readers() {
            let mut reads = [false; 4];
            for (slot, memo) in reads.iter_mut().zip(&self.memos) {
                *slot = host.reads(Some(&reader), "Memo", memo).await?;
            }
            let held = host.current_permissions(&reader).await?;
            self.read.lock().unwrap().push((reads, held));
        }
        Ok(())
    }
}

#[tokio::test]
async fn a_routed_events_reader_is_the_tenants() {
    case("a routed event's reader is held to the teams, grants and roles of the event's tenant");
    let fixture = Readers::open().await;
    let routed = async |tenant: &str| {
        let hook = Arc::new(Hook { memos: fixture.memos(), read: Mutex::default() });
        let notifier = fixture.notifier().with_routed_events(hook.clone());
        let event = json!({ "id": ADA, "table": "Memo", "key": fixture.teams, "kind": "memo.shared" });
        let work = NoticeWork { step: "route".to_owned(), event: Some(event), ..NoticeWork::default() };
        // The dispatch queue's worker runs a message in its tenant.
        scope_tenant(TenantContext::for_test(tenant, None), notifier.handle(work)).await.unwrap();
        let read = std::mem::take(&mut *hook.read.lock().unwrap());
        read
    };
    assert_eq!(routed(ALPHA).await, in_alpha());
    // The event of a tenant with none of the memos.
    assert_eq!(routed(BETA).await, [([false; 4], Some(vec!["beta.write".to_owned()])), ([false; 4], None)]);
    no_setting_is_left(&fixture.db).await;
    fixture.db.drop().await;
}

/// `work`, in the tenant's scope when there is one, as the tenant layer and
/// a queue's worker run a request and a message.
async fn within<T>(tenant: Option<&str>, work: impl Future<Output = T>) -> T {
    match tenant {
        Some(tenant) => scope_tenant(TenantContext::for_test(tenant, None), Box::pin(work)).await,
        None => Box::pin(work).await,
    }
}

/// The rows a query of the database's own role answers, each column text.
async fn rows(db: &Database, sql: &str) -> Vec<Vec<String>> {
    let client = db.owner.get().await.unwrap();
    let rows = client.query(sql, &[]).await.unwrap();
    rows.iter().map(|row| (0..row.len()).map(|i| row.get::<_, Option<String>>(i).unwrap_or_default()).collect()).collect()
}

/// A stand-in relay of one channel kind: a text's address and words, or,
/// for `push`, a wake's device. A push service carries no words.
struct Relay {
    kind: &'static str,
    sent: Arc<Mutex<Vec<(String, String)>>>,
}

#[async_trait::async_trait]
impl ChannelAdapter for Relay {
    fn kind(&self) -> &str {
        self.kind
    }

    fn delivery_mode(&self) -> ChannelDeliveryMode {
        if self.kind == "push" {
            ChannelDeliveryMode::Wake
        } else {
            ChannelDeliveryMode::Content
        }
    }

    async fn send(&self, message: &OutboundMessage) -> Result<SendResult, runtime::BoxError> {
        let mut sent = self.sent.lock().unwrap();
        sent.push((message.to.clone(), message.body.clone()));
        Ok(SendResult { provider_message_id: format!("sms-{}", sent.len()), state: DeliveryState::Sent })
    }

    async fn send_wake(&self, wake: &OutboundWake) -> Result<WakeSendResult, runtime::BoxError> {
        self.sent.lock().unwrap().push((wake.device_handle.clone(), String::new()));
        Ok(WakeSendResult { provider_message_id: "wake".to_owned(), state: DeliveryState::Sent, token_invalid: false })
    }

    async fn health(&self) -> Result<ChannelHealth, runtime::BoxError> {
        Ok(ChannelHealth { ok: true, detail: None })
    }
}

type Outbox = Arc<Mutex<Vec<(String, String)>>>;

/// The one channel of `kind`, and what it sent.
fn relay(kind: &'static str) -> (Arc<Providers>, Outbox) {
    let sent = Outbox::default();
    let outbox = sent.clone();
    let operations = if kind == "push" { vec!["sendWake"] } else { vec!["inbound"] };
    let providers = providers_from(ProvidersOptions {
        slots: BTreeMap::from([("RELAY".to_owned(), "channel".to_owned())]),
        config: BTreeMap::from([("RELAY".to_owned(), ConfigValue::Text("relay".to_owned()))]),
        definitions: vec![ProviderDefinition::new("relay", RuntimeInterface::Channel, move |_, _| {
            Ok(ProviderInstance::Channel(Arc::new(Relay { kind, sent: sent.clone() })))
        })
        .with_operations(operations)],
        manifests: BTreeMap::new(),
    })
    .unwrap();
    (Arc::new(providers), outbox)
}

/// Ada's phone in each tenant.
const PHONES: [(&str, &str); 2] = [(ALPHA, "+15550100001"), (BETA, "+15550100002")];

/// What the notifier of each tenant holds: a route of a shared memo to its
/// owner, Ada's address there, everyone's channel, and what a reply on it
/// may do.
fn notifier_seed(channel: &str) -> String {
    let mut seed = String::new();
    for (tenant, phone) in PHONES {
        seed += &format!(
            "INSERT INTO notice_route (tenant_id, name, event_kind, recipients) VALUES ('{tenant}', 'Shared memos', 'memo.shared', '[{{\"path\": \"owner\"}}]');
             INSERT INTO notice_preference (tenant_id, event_kind, urgency, channels) VALUES ('{tenant}', '*', '*', ARRAY['{channel}']);
             INSERT INTO channel_identity (tenant_id, kind, address, principal_kind, principal, trust, verified_at)
               VALUES ('{tenant}', 'phone', '{phone}', 'user', '{ADA}', 'verified', now());"
        );
    }
    seed
}

fn dispatch_queue() -> QueueDefinition {
    QueueDefinition::parse(requests_types::queues::NOTICE_WORK_QUEUE).unwrap()
}

/// Runs the due messages of the dispatch queue that are `tenant`'s, each in
/// it, as the queue's worker does.
async fn drain(notifier: &Notifier, tenant: &str) {
    within(Some(tenant), async {
        let queue = notifier.worker_queue();
        for _ in 0..20 {
            let claims = queue.claim(20, Duration::from_secs(30)).await.unwrap();
            if claims.is_empty() {
                return;
            }
            for claim in claims {
                notifier.handle(claim.message).await.unwrap();
                queue.complete(&claim.id, &claim.token).await.unwrap();
            }
        }
        panic!("the dispatch queue did not drain");
    })
    .await;
}

fn shared(memo: &str) -> NoticeWork {
    let event = json!({ "id": BEN, "table": "Memo", "key": memo, "kind": "memo.shared" });
    NoticeWork { step: "route".to_owned(), event: Some(event), ..NoticeWork::default() }
}

/// A hook that writes a row of the event's tenant beside its route, whose
/// transaction it commits or is lost with.
struct Writes;

#[async_trait::async_trait]
impl RoutedEvents for Writes {
    async fn routed(&self, host: &RoutedHost<'_, '_>, event: &RoutedEvent) -> Result<(), runtime::BoxError> {
        let found = host.record("Memo", event.key.as_deref().unwrap()).await?;
        let title = if found.is_some() { "Found" } else { "Gone" };
        let db = host.db();
        let mut repositories = db.repositories(requests_types::orm::postgres_definition().unwrap())?.as_system();
        if let Some(tenant) = runtime::tenancy::current_tenant() {
            repositories = repositories.with_tenant(tenant);
        }
        let row = json!({ "title": title, "startsAt": "2026-06-01T12:00:00Z" });
        repositories.table("Meeting")?.create_one(row.as_object().unwrap()).await?;
        Ok(())
    }
}

#[tokio::test]
async fn a_notice_is_its_tenants() {
    case("an event is routed, delivered and answered in its tenant alone, and what its hook wrote is kept");
    let seed = notifier_seed("sms")
        + &format!("INSERT INTO channel_trust (tenant_id, channel_kind, level, permissions) VALUES ('{ALPHA}', 'sms', 'standard', '{{}}');");
    let (db, tables) = requests(&seed).await;
    let memo = db.create(ALPHA, "Memo", json!({ "title": "Review", "owner": ADA })).await;
    let (providers, sent) = relay("sms");
    let notifier = Notifier::new(tables, dispatch_queue()).unwrap().with_providers(providers).with_routed_events(Arc::new(Writes));

    // Routed in another tenant the record is gone, and routed in none the
    // tables are refused: no notice, and no row the hook wrote in none.
    within(Some(BETA), notifier.handle(shared(&memo))).await.unwrap();
    assert!(notifier.handle(shared(&memo)).await.is_err());
    assert_eq!(rows(&db, "SELECT tenant_id::text, title FROM meeting").await, [[BETA, "Gone"]]);
    assert!(rows(&db, "SELECT id::text FROM notice").await.is_empty());

    within(Some(ALPHA), notifier.handle(shared(&memo))).await.unwrap();
    assert_eq!(rows(&db, "SELECT tenant_id::text, title FROM meeting ORDER BY 1").await, [[ALPHA, "Found"], [BETA, "Gone"]]);
    assert_eq!(rows(&db, "SELECT tenant_id::text, recipient::text, state FROM notice").await, [[ALPHA, ADA, "unread"]]);
    drain(&notifier, BETA).await;
    assert!(sent.lock().unwrap().is_empty());
    drain(&notifier, ALPHA).await;
    assert_eq!(sent.lock().unwrap().iter().map(|(to, _)| to.as_str()).collect::<Vec<_>>(), [PHONES[0].1]);
    assert_eq!(rows(&db, "SELECT tenant_id::text, state FROM delivery").await, [[ALPHA, "sent"]]);

    let ada = RecipientRef::user(ADA);
    let inbox = within(Some(ALPHA), notifier.inbox(&ada, &[], None)).await.unwrap();
    assert_eq!(inbox.len(), 1);
    let notice = inbox[0]["id"].as_str().unwrap().to_owned();
    assert!(within(Some(BETA), notifier.inbox(&ada, &[], None)).await.unwrap().is_empty());
    assert!(within(Some(BETA), notifier.mark_read(&ada, &notice)).await.is_err());
    assert!(within(Some(BETA), notifier.acknowledge(&ada, &notice, None)).await.is_err());
    // With no tenant, no tenant's.
    assert!(notifier.inbox(&ada, &[], None).await.is_err());
    within(Some(ALPHA), notifier.mark_read(&ada, &notice)).await.unwrap();

    // Alpha's address is no one's in beta, and beta's Ada has no such
    // notice.
    let ack = || ReplyInput::of("sms", PHONES[0].1, "ACK 1");
    assert_eq!(within(Some(BETA), notifier.reply(ack())).await.unwrap().outcome, "unknown");
    let in_beta = within(Some(BETA), notifier.reply(ReplyInput::of("sms", PHONES[1].1, "ACK 1"))).await.unwrap();
    assert_eq!(in_beta.outcome, "refused");
    assert!(notifier.reply(ack()).await.is_err());
    assert_eq!(rows(&db, "SELECT state FROM notice").await, [["read"]]);
    assert_eq!(within(Some(ALPHA), notifier.reply(ack())).await.unwrap().outcome, "done");
    assert_eq!(rows(&db, "SELECT state FROM notice").await, [["acknowledged"]]);
    assert_eq!(
        rows(&db, "SELECT tenant_id::text, outcome FROM reply ORDER BY 1, 2").await,
        [[ALPHA, "done"], [BETA, "refused"], [BETA, "unknown"]]
    );
    no_setting_is_left(&db).await;
    db.drop().await;
}

#[tokio::test]
async fn an_identity_is_its_tenants() {
    case("an address is added, verified by its code and resolved in its tenant alone");
    let (db, tables) = requests("").await;
    let (providers, sent) = relay("sms");
    let notifier = Notifier::new(tables, dispatch_queue()).unwrap().with_providers(providers);
    let input = || AddIdentity { kind: "phone".to_owned(), address: PHONES[0].1.to_owned(), principal: RecipientRef::user(ADA), trust: None };
    assert!(notifier.add_identity(input()).await.is_err());
    let added = within(Some(ALPHA), notifier.add_identity(input())).await.unwrap();
    let id = added["id"].as_str().unwrap();
    for tenant in [Some(BETA), None] {
        assert!(within(tenant, notifier.start_verification(id, "verify")).await.is_err());
    }
    within(Some(ALPHA), notifier.start_verification(id, "verify")).await.unwrap();
    let words = sent.lock().unwrap()[0].1.clone();
    let code: String = words.chars().filter(char::is_ascii_digit).collect();
    assert!(!within(Some(BETA), notifier.confirm_identity(id, &code)).await.unwrap());
    assert!(within(Some(ALPHA), notifier.confirm_identity(id, &code)).await.unwrap());
    let resolved = async |tenant| within(tenant, notifier.resolve_sender("phone", PHONES[0].1)).await.map(|found| found.len());
    assert_eq!(resolved(Some(ALPHA)).await.unwrap(), 1);
    assert_eq!(resolved(Some(BETA)).await.unwrap(), 0);
    assert!(resolved(None).await.is_err());
    no_setting_is_left(&db).await;
    db.drop().await;
}

#[tokio::test]
async fn a_push_device_is_its_tenants() {
    case("a push device is registered, woken, pulled for and revoked in its tenant alone");
    let (db, tables) = requests(&notifier_seed("push")).await;
    let memo = db.create(ALPHA, "Memo", json!({ "title": "Review", "owner": ADA })).await;
    let (providers, sent) = relay("push");
    let notifier = Notifier::new(tables, dispatch_queue()).unwrap().with_providers(providers);
    let ada = RecipientRef::user(ADA);
    let device = |token: &str, session: &str| RegisterPushDevice {
        platform: "fcm".to_owned(),
        device_token: token.to_owned(),
        wake_capability: None,
        key_attestation: None,
        session: Some(session.to_owned()),
    };
    assert!(notifier.register_push_device(&ada, device("nowhere", ALPHA)).await.is_err());
    let in_alpha = within(Some(ALPHA), notifier.register_push_device(&ada, device("alphas", ALPHA))).await.unwrap();
    within(Some(BETA), notifier.register_push_device(&ada, device("betas", BETA))).await.unwrap();
    let live = "SELECT tenant_id::text FROM push_device WHERE revoked_at IS NULL ORDER BY 1";
    assert_eq!(rows(&db, live).await, [[ALPHA], [BETA]]);

    within(Some(ALPHA), notifier.handle(shared(&memo))).await.unwrap();
    drain(&notifier, ALPHA).await;
    assert_eq!(sent.lock().unwrap().iter().map(|(to, _)| to.as_str()).collect::<Vec<_>>(), ["alphas"]);
    let pulled = async |tenant| within(tenant, notifier.pull_inbox_since(&ada, PullInboxSinceOptions::default())).await.map(|pull| pull.notices.len());
    assert_eq!(pulled(Some(ALPHA)).await.unwrap(), 1);
    assert_eq!(pulled(Some(BETA)).await.unwrap(), 0);
    assert!(pulled(None).await.is_err());

    let _ = within(Some(BETA), notifier.revoke_push_device(&ada, &in_alpha.id, None)).await;
    let _ = within(Some(BETA), notifier.revoke_session_push_devices(ALPHA)).await;
    let _ = notifier.revoke_session_push_devices(ALPHA).await;
    assert_eq!(rows(&db, live).await, [[ALPHA], [BETA]]);
    within(Some(BETA), notifier.revoke_session_push_devices(BETA)).await.unwrap();
    assert_eq!(rows(&db, live).await, [[ALPHA]]);
    within(Some(BETA), notifier.revoke_principal_push_devices(ADA, None)).await.unwrap();
    assert_eq!(rows(&db, live).await, [[ALPHA]]);
    within(Some(ALPHA), notifier.revoke_push_device(&ada, &in_alpha.id, None)).await.unwrap();
    assert!(rows(&db, live).await.is_empty());
    no_setting_is_left(&db).await;
    db.drop().await;
}

#[tokio::test]
async fn a_run_is_its_tenants() {
    case("an agent's run starts in its tenant alone, and the grants of one that did not start are revoked");
    const TASK: &str = "00000000-0000-4000-8000-0000000000f7";
    let seed = format!(
        "{}
         INSERT INTO account (id, email) VALUES ('{ADA}', 'ada@example.test');
         INSERT INTO task (id, tenant_id, title, state) VALUES ('{TASK}', '{ALPHA}', 'Fix the pump', 'open');
         INSERT INTO role (name, permissions, reaches) VALUES ('worker-agent', ARRAY['tasks.read'], ARRAY['TaskNote:task']);
         INSERT INTO agent_budget (id, tenant_id, name, budget_limit) VALUES
           ('{ALPHA}', '{ALPHA}', 'every agent', 100000), ('{BETA}', '{BETA}', 'every agent', 100000);
         INSERT INTO agent_control (tenant_id, total_id) VALUES ('{ALPHA}', '{ALPHA}'), ('{BETA}', '{BETA}');",
        workspaces(),
    );
    let db = Database::open("runs", agents_types::orm::postgres_definition().unwrap(), include_str!("../create_agents.sql"), &seed).await;
    let requests = QueueDefinition::parse(agents_types::queues::AGENT_RUN_REQUEST_QUEUE).unwrap();
    // No sandbox is configured, so an instance fails to start.
    let agents = Agents::new(agents_types::orm::postgres::tables(db.app.clone()), requests, "http://127.0.0.1:9/api/agents").unwrap();
    let ada = Principal::new(ADA, ["agents"]);
    let reviewer = json!({ "name": "reviewer", "role": "worker-agent", "task": "look", "tools": [] }).as_object().unwrap().clone();
    assert!(agents.define(&ada, reviewer.clone()).await.is_err());
    within(Some(ALPHA), agents.define(&ada, reviewer)).await.unwrap();
    let start = || -> AgentRunRequest {
        serde_json::from_value(json!({ "step": "start", "trigger": "route", "agent": "reviewer", "subjectTable": "Task", "subjectKey": TASK })).unwrap()
    };
    let runs = "SELECT tenant_id::text, attempts::text FROM agent_run";
    for tenant in [Some(BETA), None] {
        // No such agent there: a refusal, and no run of alpha's.
        let _ = within(tenant, agents.handle(start())).await;
        assert!(rows(&db, &format!("{runs} WHERE tenant_id = '{ALPHA}'")).await.is_empty());
    }
    within(Some(ALPHA), agents.handle(start())).await.unwrap();
    assert_eq!(rows(&db, &format!("{runs} WHERE tenant_id = '{ALPHA}'")).await, [[ALPHA, "1"]]);
    assert_eq!(rows(&db, "SELECT tenant_id::text, (revoked_at IS NOT NULL)::text FROM \"grant\"").await, [[ALPHA, "true"]]);
    no_setting_is_left(&db).await;
    db.drop().await;
}

#[tokio::test]
async fn a_partys_message_is_its_tenants() {
    case("a party's message asks for a run in the party's tenant, and waits as a stranger's in another");
    let definition = parties_types::orm::postgres_definition;
    let seed = format!(
        "{} INSERT INTO role (name, permissions, reaches) VALUES ('contractor', ARRAY['reports.write'], ARRAY['Report:job']);",
        workspaces()
    );
    let db = Database::open("parties", definition().unwrap(), include_str!("../create_parties.sql"), &seed).await;
    let phone = PHONES[0].1;
    let dee = db.create(ALPHA, "Contact", json!({ "name": "Dee" })).await;
    let job = db.create(ALPHA, "Job", json!({ "title": "Fix the gate" })).await;
    let identity = json!({
        "kind": "phone", "address": phone, "principalKind": "party", "principalTable": "Contact",
        "principal": dee, "trust": "verified", "verifiedAt": "2026-01-01T00:00:00Z",
    });
    db.create(ALPHA, "ChannelIdentity", identity).await;
    let (granted, _) = grants_row(&db, ALPHA, (&dee, PrincipalKind::Party), "contractor", ("Job", &job)).await;

    let tables = Tables::new(db.app.clone(), definition);
    let (providers, sent) = relay("sms");
    let dispatch = QueueDefinition::parse(parties_types::queues::NOTICE_WORK_QUEUE).unwrap();
    let notifier = Notifier::new(tables.clone(), dispatch).unwrap().with_providers(providers.clone());
    let runs = QueueDefinition::parse(parties_types::queues::RUN_REQUEST_QUEUE).unwrap();
    let inbound = Inbound::new(tables, notifier, runs).unwrap().with_providers(providers);
    let text = |id: &str| ReceivedMessage {
        slot: Some("RELAY".to_owned()),
        provider_message_id: Some(id.to_owned()),
        ..ReceivedMessage::of("sms", phone, "The gate is stuck")
    };
    assert!(inbound.receive(text("none")).await.is_err());
    let stranger = within(Some(BETA), inbound.receive(text("beta"))).await.unwrap();
    assert_eq!((stranger.outcome.as_str(), stranger.party), ("unknown", None));
    let known = within(Some(ALPHA), inbound.receive(text("alpha"))).await.unwrap();
    assert_eq!((known.outcome.as_str(), known.grant.as_deref()), ("run", Some(granted.as_str())));
    assert_eq!(rows(&db, "SELECT tenant_id::text FROM run_request_queue").await, [[ALPHA]]);

    // The held message is beta's to settle, and the thread is alpha's to
    // answer.
    let staff = Principal::new(ADA, ["parties.message", "parties.triage"]);
    let held = async |tenant| within(tenant, inbound.triage(&staff, None)).await.map(|held| held.len());
    assert_eq!(held(Some(BETA)).await.unwrap(), 1);
    assert_eq!(held(Some(ALPHA)).await.unwrap(), 0);
    assert!(held(None).await.is_err());
    let party = PartyRef { table: "Contact".to_owned(), key: dee.clone() };
    let answer = || SendInput::new(staff.clone(), party.clone(), "sms", "On our way");
    assert!(within(Some(BETA), inbound.send(answer())).await.map_or(true, |sent| sent.outcome != "sent"));
    assert!(sent.lock().unwrap().is_empty());
    within(Some(ALPHA), inbound.send(answer())).await.unwrap();
    assert_eq!(sent.lock().unwrap().as_slice(), [(phone.to_owned(), "On our way".to_owned())]);
    no_setting_is_left(&db).await;
    db.drop().await;
}

/// The source database and the environment's search database whose index is
/// a tenant's; the notes' keys, alpha's and then beta's.
async fn tenants_environment() -> (Database, Database, [String; 2]) {
    let source = Database::open("source", source_types::orm::postgres_definition().unwrap(), include_str!("../create_source.sql"), &workspaces()).await;
    let definition = tenant_index_types::orm::postgres_definition().unwrap();
    let index = Database::open("tenant_index", definition, include_str!("../create_tenant_index.sql"), &workspaces()).await;
    let note = async |tenant, title: &str| source.create(tenant, "Note", json!({ "project": "p1", "title": title })).await;
    let notes = [note(ALPHA, "Harbour lights").await, note(BETA, "Harbour bridge").await];
    (source, index, notes)
}

/// The rows of the tenant's index: each one's tenant, title and how many
/// entries its reach has, with tombstones as they are.
const OF_TENANTS: &str = "SELECT tenant_id::text, title, COALESCE(cardinality(reach), 0)::text FROM environment_search_index ORDER BY 1, 2";

#[tokio::test]
async fn a_tenants_index_holds_each_rows_tenant() {
    case("a row, its reach and its tombstone are copied to a tenant's environment index in the row's tenant");
    let (source, index, notes) = tenants_environment().await;
    // The queue's worker runs each message in its tenant.
    let copy = async |tenant, table: &str, key: &str| within(tenant, copy_row(&source, &index, table, key)).await;
    for (tenant, note) in [ALPHA, BETA].into_iter().zip(&notes) {
        assert_eq!(copy(Some(tenant), "Note", note).await, Indexed::Indexed);
    }
    assert_eq!(rows(&index, OF_TENANTS).await, [[ALPHA, "Harbour lights", "0"], [BETA, "Harbour bridge", "0"]]);
    let granted = grant(&source, &notes[0]).await;
    assert_eq!(copy(Some(ALPHA), "Grant", &granted).await, Indexed::Grant);
    let reached = [[ALPHA, "Harbour lights", "1"], [BETA, "Harbour bridge", "0"]];
    assert_eq!(rows(&index, OF_TENANTS).await, reached);
    // A row found with no tenant resolved is copied in its own.
    copy(None, "Note", &notes[0]).await;
    copy(None, "Grant", &granted).await;
    assert_eq!(rows(&index, OF_TENANTS).await, reached);
    // A row that is gone leaves its tombstone in its message's tenant.
    let client = source.owner.get().await.unwrap();
    client.batch_execute(&format!("DELETE FROM note WHERE tenant_id = '{BETA}'")).await.unwrap();
    drop(client);
    assert_eq!(copy(Some(BETA), "Note", &notes[1]).await, Indexed::Removed);
    assert_eq!(rows(&index, OF_TENANTS).await, [[ALPHA, "Harbour lights", "1"], [BETA, "", "0"]]);
    no_setting_is_left(&index).await;
    source.drop().await;
    index.drop().await;
}

#[tokio::test]
async fn a_reindex_of_a_tenants_index_keeps_each_tenants_rows() {
    case("a reindex copies every tenant's rows to a tenant's environment index, each in its tenant, and deletes what is gone");
    let (source, index, notes) = tenants_environment().await;
    grant(&source, &notes[0]).await;
    for (tenant, note) in [ALPHA, BETA].into_iter().zip(&notes) {
        within(Some(tenant), copy_row(&source, &index, "Note", note)).await;
    }
    let client = index.owner.get().await.unwrap();
    let stale = format!(
        "DELETE FROM environment_search_index WHERE tenant_id = '{BETA}';
         INSERT INTO environment_search_index (tenant_id, database, source_table, source_key, title, version, text_hash)
           VALUES ('{ALPHA}', 'app', 'Note', gen_random_uuid()::text, 'Gone', 1, repeat('0', 64)), ('{BETA}', 'app', 'Note', gen_random_uuid()::text, 'Gone', 1, repeat('0', 64));"
    );
    client.batch_execute(&stale).await.unwrap();
    drop(client);
    let client = index.app.get().await.unwrap();
    let copy = EnvironmentCopy { database: "app", index: EnvironmentIndex::new(&client, index.definition) };
    let mut worker = source.app.get().await.unwrap();
    assert_eq!(reindex_environment_search(&mut worker, source.definition, &copy, None, Some(1)).await.unwrap(), 2);
    drop((client, worker));
    assert_eq!(rows(&index, OF_TENANTS).await, [[ALPHA, "Harbour lights", "1"], [BETA, "Harbour bridge", "0"]]);
    no_setting_is_left(&index).await;
    source.drop().await;
    index.drop().await;
}
