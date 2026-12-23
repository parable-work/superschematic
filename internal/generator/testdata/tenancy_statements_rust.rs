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
//! resolved a read finds nothing: it never bypasses the policies, which
//! would answer one tenant's rows to another.

use std::collections::HashMap;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use axum::body::Body;
use axum::Router;
use http_body_util::BodyExt;
use runtime::access::{access_log_of, issue_grant, GrantAuthenticator, IssueGrant, Logged, PostgresTeams, TeamAuthenticator};
use runtime::mcp::{CallOutcome, EndpointTool};
use runtime::moderation::postgres::PostgresRestrictions;
use runtime::moderation::{AuthenticatorOptions, ModerationAuthenticator};
use runtime::orm::calendar::{calendar_routes, read_calendar, CalendarOptions, CalendarRead, CalendarRoutes, CalendarTool};
use runtime::orm::postgres::{deadpool_postgres, tokio_postgres, Repositories, Tables};
use runtime::orm::search_tables::{
    index_environment_search, reindex_environment_search, EnvironmentCopy, EnvironmentIndex, Indexed, SearchIndexing, SearchOptions,
};
use runtime::orm::{Definition, Error, Values};
use runtime::tenancy::{scope_tenant, tenant_layer, TenantContext, TenantResolutionConfig};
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

/// The calendar's window: the 45 days from now.
fn window() -> (i64, i64) {
    let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_millis() as i64;
    (now, now + 45 * 86_400_000)
}

/// An answer of the calendar's routes to a call `who` makes of `host`: its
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
    let hosts = HashMap::from([("alpha.test".to_owned(), ALPHA.to_owned()), ("beta.test".to_owned(), BETA.to_owned())]);
    // A host of no tenant reaches the routes with none.
    let tenants = TenantResolutionConfig::host(Arc::new(hosts)).with_fail_closed_on_unknown_host(false);
    let router = calendar_routes(CalendarRoutes::new(tables, Arc::new(Callers))).layer(tenant_layer(tenants));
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
