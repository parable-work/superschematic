//! What the Rust runtime reads and writes of a tenant's rows by statements
//! of its own on a SQLite file, run by TestRustTenantScopedStatementsOnSQLite
//! over tenant-requests-db, each of whose tables is a Workspace's: what it
//! reads while it authenticates a request (teams, #735, restrictions, #931,
//! and grants, D156), the access log it records the call in, and what the
//! calendar's routes and MCP tool (D152), the search route and its MCP tool
//! (D155) and the active grants' route (#735) serve. SQLite has no row-level
//! security, so a statement that names no tenant answers one tenant's rows
//! to another. tenancy_statements_rust.rs holds the same on Postgres.

use std::collections::HashMap;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use axum::body::Body;
use axum::Router;
use http_body_util::BodyExt;
use runtime::access::routes::{AccessGrantsOperation, AccessGrantsQuery};
use runtime::access::sqlite::{access_log_of, issue_grant, GrantAuthenticator};
use runtime::access::teams::sqlite::SqliteTeams;
use runtime::access::{EndsWhen, IssueGrant, Logged, TeamAuthenticator};
use runtime::mcp::{CallOutcome, EndpointTool};
use runtime::moderation::sqlite::{SqliteRestrictions, SqliteTableRestrictions};
use runtime::moderation::{AuthenticatorOptions, ModerationAuthenticator, RestrictionReader};
use runtime::orm::calendar::sqlite::{calendar_routes, CalendarRoutes, CalendarTool};
use runtime::orm::calendar::{iso, CalendarOptions};
use runtime::orm::search_tables::sqlite::{index_search, search_routes, SearchRoutes, SearchTool};
use runtime::orm::search_tables::{SearchIndexing, SearchOptions};
use runtime::orm::sqlite::{rusqlite, Database, Repositories, Tables};
use runtime::orm::Values;
use runtime::tenancy::{scope_tenant, tenant_layer, TenantContext, TenantResolutionConfig};
use runtime::{bearer_token, ApiError, Authenticator, Credential, CredentialKind, Principal, PrincipalKind};
use serde_json::{json, Value};
use tower::ServiceExt;

const ALPHA: &str = "00000000-0000-4000-8000-0000000000a1";
const BETA: &str = "00000000-0000-4000-8000-0000000000b2";
const PARTY: &str = "3cKSm7Pv2EM8Wl4z4XvMh1";
const ADA: &str = "00000000-0000-4000-8000-0000000000c3";
const BEN: &str = "00000000-0000-4000-8000-0000000000d4";

/// A base62 UUID's hyphenated text, as a table's column holds it.
fn hyphen(base62: &str) -> String {
    const DIGITS: &str = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";
    let n = base62.chars().fold(0u128, |n, c| n * 62 + DIGITS.find(c).unwrap() as u128);
    let h = format!("{n:032x}");
    format!("{}-{}-{}-{}-{}", &h[0..8], &h[8..12], &h[12..16], &h[16..20], &h[20..])
}

fn case(name: &str) {
    println!("case: {name}");
}

static FILES: AtomicUsize = AtomicUsize::new(0);

/// tenant-requests-db in a file of the test's own, removed when it ends,
/// with both tenants and both accounts.
struct File {
    dir: std::path::PathBuf,
    tables: Tables,
}

impl Drop for File {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.dir);
    }
}

impl File {
    fn open() -> Self {
        let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
        let dir = std::env::temp_dir().join(format!("tenancy-rust-sqlite-{nanos}-{}", FILES.fetch_add(1, Ordering::Relaxed)));
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("requests.db");
        let connection = rusqlite::Connection::open(&path).unwrap();
        connection.execute_batch(include_str!("../create.sql")).unwrap();
        connection
            .execute_batch(&format!(
                "INSERT INTO workspace (id, name) VALUES ('{ALPHA}', 'Alpha'), ('{BETA}', 'Beta');
                 INSERT INTO account (id, email) VALUES ('{ADA}', 'ada@example.test'), ('{BEN}', 'ben@example.test');"
            ))
            .unwrap();
        drop(connection);
        let tables = Tables::new(Arc::new(Database::open(&path).unwrap()), types::orm::sqlite_definition);
        Self { dir, tables }
    }

    /// Runs `work` on the tenant's repositories, in a write it commits.
    fn write<T>(&self, tenant: &str, work: impl FnOnce(&Repositories<'_>) -> Result<T, runtime::orm::Error>) -> T {
        let definition = types::orm::sqlite_definition().unwrap();
        self.tables
            .database()
            .write(|connection| {
                // A grant records who made it.
                let repositories = Repositories::new(connection, definition)?.acting(Some(PARTY.to_owned()));
                work(&repositories.with_tenant(TenantContext::for_test(tenant, None)))
            })
            .unwrap()
    }

    /// Creates a row of the tenant's: its key.
    fn create(&self, tenant: &str, table: &str, row: Value) -> String {
        let row: Values = row.as_object().unwrap().clone();
        self.write(tenant, |r| r.table(table)?.create_one(&row))["id"].as_str().unwrap().to_owned()
    }

    /// A meeting of each tenant in ten days, and alpha's viewer role.
    fn calendar(&self) {
        let (now, _) = window();
        self.create(ALPHA, "Role", json!({ "name": "viewer", "permissions": ["meetings.read"] }));
        for (tenant, title) in [(ALPHA, "Alpha's review"), (BETA, "Beta's review")] {
            self.create(tenant, "Meeting", json!({ "title": title, "startsAt": iso(now + 10 * 86_400_000) }));
        }
    }
}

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
    let request = http::Request::builder().header(http::header::AUTHORIZATION, format!("Bearer {credential}"));
    let mut parts = request.body(()).unwrap().into_parts().0;
    if let Some(tenant) = tenant {
        parts.extensions.insert(TenantContext::for_test(tenant, None));
    }
    parts
}

#[tokio::test]
async fn teams_are_the_requests_tenants() {
    case("a caller's teams on SQLite are those of the request's tenant, and a cache keeps each tenant's apart");
    let file = File::open();
    // Ada is in each tenant's inner team, which is in its outer one.
    let team = |tenant: &str, name: &str| file.create(tenant, "Team", json!({ "name": name }));
    let join = |tenant: &str, team: &str, member: &str| file.create(tenant, "TeamMember", json!({ "teamId": team, "member": member }));
    let mut own = HashMap::new();
    for tenant in [ALPHA, BETA] {
        let (inner, outer) = (team(tenant, "Inner"), team(tenant, "Outer"));
        join(tenant, &inner, ADA);
        join(tenant, &outer, &inner);
        own.insert(tenant, [inner, outer]);
    }
    let own = |tenant: &str| {
        let mut teams = own[tenant].each_ref().map(|id| hyphen(id));
        teams.sort();
        teams.to_vec()
    };
    let authenticator = || TeamAuthenticator::new(Arc::new(SqliteTeams::new(file.tables.clone()).unwrap()), Arc::new(Callers));
    let teams_in = async |authenticator: &TeamAuthenticator, tenant: Option<&str>| {
        let mut teams = authenticator.authenticate(&request(tenant, ADA)).await.unwrap().unwrap().teams.unwrap_or_default();
        teams.sort();
        teams
    };
    for authenticator in [authenticator(), authenticator().with_singleflight_ttl(Duration::from_secs(60))] {
        for tenant in [ALPHA, BETA, ALPHA] {
            assert_eq!(teams_in(&authenticator, Some(tenant)).await, own(tenant));
        }
        assert!(teams_in(&authenticator, None).await.is_empty());
        // The task's tenant, for a request made in process that carries none.
        assert_eq!(scope_tenant(TenantContext::for_test(BETA, None), teams_in(&authenticator, None)).await, own(BETA));
    }
}

#[tokio::test]
async fn a_restriction_is_the_requests_tenants() {
    case("a caller's restriction on SQLite is the request's tenant's alone");
    let file = File::open();
    for (tenant, who, reason) in [(ALPHA, ADA, "Spam in alpha"), (BETA, BEN, "Spam in beta")] {
        let ban = json!({ "principalId": who, "kind": "ban", "sanitizedReason": reason, "issuedBy": "moderator", "startsAt": "2026-01-01T00:00:00Z" });
        file.create(tenant, "ModerationRestriction", ban);
    }
    let table = "moderation_restriction";
    let connection = rusqlite::Connection::open(file.tables.database().path()).unwrap();
    let readers: [Arc<dyn RestrictionReader>; 2] = [
        Arc::new(SqliteTableRestrictions::new(file.tables.clone(), table)),
        Arc::new(SqliteRestrictions::new(Arc::new(std::sync::Mutex::new(connection)), table.to_owned())),
    ];
    for reader in readers {
        let authenticator = ModerationAuthenticator::new(reader, Arc::new(Callers), AuthenticatorOptions::default());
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
        // The task's tenant, for a request made in process that carries none.
        let within = scope_tenant(TenantContext::for_test(ALPHA, None), refused(None, ADA)).await;
        assert_eq!(within.as_deref(), Some("Spam in alpha"));
    }
}

#[tokio::test]
async fn a_grant_is_its_tenants() {
    case("a grant's token on SQLite is its holder's in the grant's tenant alone");
    let file = File::open();
    file.calendar();
    let meeting = file.create(ALPHA, "Meeting", json!({ "title": "Planning", "startsAt": "2026-06-01T12:00:00Z" }));
    let input = IssueGrant {
        holder: PARTY.to_owned(),
        holder_kind: PrincipalKind::Party,
        role: "viewer".to_owned(),
        target_type: "Meeting".to_owned(),
        target_id: meeting.clone(),
        starts_at: None,
        ends_at: None,
        // The grant ends with its target's state, which a call reads.
        ends_when: Some(EndsWhen { field: "title".to_owned(), state: "Cancelled".to_owned() }),
    };
    let token = file.write(ALPHA, |r| issue_grant(r, &input)).token;
    let grants = GrantAuthenticator::new(file.tables.clone()).unwrap();
    let holder = grants.authenticate(&request(Some(ALPHA), &token)).await.unwrap().unwrap();
    assert_eq!(holder.subject, PARTY);
    assert_eq!(holder.permissions, ["meetings.read"]);
    for tenant in [Some(BETA), None] {
        let answer = grants.authenticate(&request(tenant, &token)).await;
        assert_eq!(answer.expect_err("another tenant's token").status, http::StatusCode::UNAUTHORIZED);
    }
    let cancelled: Values = json!({ "title": "Cancelled" }).as_object().unwrap().clone();
    file.write(ALPHA, |r| r.table("Meeting")?.update_one(&Value::from(meeting.as_str()), &cancelled, &Default::default()));
    let answer = grants.authenticate(&request(Some(ALPHA), &token)).await;
    assert_eq!(answer.unwrap_err().status, http::StatusCode::UNAUTHORIZED);
}

#[tokio::test]
async fn a_call_is_recorded_in_its_tenant() {
    case("a call made with a grant's token on SQLite is recorded in the tenant's access log");
    let file = File::open();
    let logged = Logged::new(Callers, Arc::new(access_log_of(&file.tables).unwrap().unwrap()));
    let holder = Principal::new(PARTY, Vec::<String>::new())
        .of_kind(PrincipalKind::Party)
        .with_credential(Credential { kind: CredentialKind::Grant, id: ADA.to_owned() });
    let call = logged.called(Some(&holder), "getMeeting", &http::Method::GET);
    scope_tenant(TenantContext::for_test(ALPHA, None), call).await.unwrap();
    let connection = rusqlite::Connection::open(file.tables.database().path()).unwrap();
    let mut statement = connection.prepare("SELECT tenant_id, operation FROM access_entry").unwrap();
    let rows = statement.query_map([], |row| Ok((row.get(0)?, row.get(1)?))).unwrap();
    let rows: Vec<(String, String)> = rows.collect::<Result<_, _>>().unwrap();
    assert_eq!(rows, [(ALPHA.to_owned(), "getMeeting".to_owned())]);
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
    case("the calendar's routes on SQLite serve the request's tenant, and a feed in its own tenant alone");
    let file = File::open();
    file.calendar();
    let router = by_host(calendar_routes(CalendarRoutes::new(file.tables.clone(), Arc::new(Callers))));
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
}

#[tokio::test]
async fn the_calendars_tool_is_the_tenants() {
    case("the calendar's MCP tool on SQLite reads the tenant's calendar");
    let file = File::open();
    file.calendar();
    let tool = CalendarTool { tables: file.tables.clone(), options: CalendarOptions::default() };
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
}

/// What a search route's answer or a tool's result holds: each hit's title,
/// and how many there are.
fn hits(found: &Value) -> (Vec<&str>, u64) {
    let titles = found["items"].as_array().unwrap().iter().map(|item| item["title"].as_str().unwrap()).collect();
    (titles, found["total"].as_u64().unwrap())
}

#[tokio::test]
async fn a_search_is_the_tenants() {
    case("the search route and its MCP tool on SQLite find the request's tenant's rows alone");
    let file = File::open();
    let options = SearchOptions::default();
    for (tenant, title) in [(ALPHA, "Alpha's review"), (BETA, "Beta's review")] {
        let key = file.create(tenant, "Memo", json!({ "title": title, "owner": ADA }));
        let message = SearchIndexing { source_table: "Memo".to_owned(), source_key: key };
        file.tables.database().write(|connection| index_search(connection, types::orm::sqlite_definition()?, &message, &options)).unwrap();
    }
    let routes = || SearchRoutes::new(file.tables.clone(), Arc::new(Callers));
    let tool = SearchTool { tables: file.tables.clone(), options: options.clone() };
    let ada = Principal::new(ADA, Vec::<String>::new());
    let arguments = json!({ "q": "review" }).as_object().unwrap().clone();
    let path = "/api/search?q=review";
    for (host, tenant, title) in [("alpha.test", ALPHA, "Alpha's review"), ("beta.test", BETA, "Beta's review")] {
        let within = TenantContext::for_test(tenant, None);
        // The tenant on the request, or the task's, for one made in process
        // that carries none.
        let router = by_host(search_routes(routes()));
        let on_task = search_routes(routes());
        for (status, text) in [
            call(&router, host, "GET", path, Some(ADA), None).await,
            scope_tenant(within.clone(), call(&on_task, "other.test", "GET", path, Some(ADA), None)).await,
        ] {
            assert_eq!(status, 200, "{text}");
            assert_eq!(hits(&serde_json::from_str::<Value>(&text).unwrap()["data"]), (vec![title], 1));
        }
        let outcome = scope_tenant(within, tool.call(&ada, &arguments)).await.unwrap();
        let CallOutcome::Result(found) = outcome else { panic!("the tool refused its arguments") };
        assert_eq!(hits(&found), (vec![title], 1));
    }
    // With no tenant, no tenant's: the search is refused.
    let (status, text) = call(&by_host(search_routes(routes())), "other.test", "GET", path, Some(ADA), None).await;
    assert_eq!(status, 403, "{text}");
    assert!(tool.call(&ada, &arguments).await.is_err());
}

#[tokio::test]
async fn the_active_grants_are_the_tenants() {
    case("the active grants' route on SQLite lists the request's tenant's grants alone");
    let file = File::open();
    file.create(ALPHA, "Role", json!({ "name": "viewer", "permissions": ["memos.read"] }));
    // Ada's memo in alpha, Ben's in beta, and the party's grant of each,
    // which ends with its target's state, read by the list.
    let shared = |tenant: &str, owner: &str| {
        let memo = file.create(tenant, "Memo", json!({ "title": "Review", "owner": owner }));
        let input = IssueGrant {
            holder: PARTY.to_owned(),
            holder_kind: PrincipalKind::Party,
            role: "viewer".to_owned(),
            target_type: "Memo".to_owned(),
            target_id: memo.clone(),
            starts_at: None,
            ends_at: None,
            ends_when: Some(EndsWhen { field: "title".to_owned(), state: "Closed".to_owned() }),
        };
        let issued = file.write(tenant, |r| issue_grant(r, &input));
        (memo, issued.grant["id"].as_str().unwrap().to_owned())
    };
    let (alpha, on_alpha) = shared(ALPHA, ADA);
    let (beta, on_beta) = shared(BETA, BEN);

    let route = AccessGrantsOperation::new("access.admin", &[("Memo", "owner")]);
    let query = |holder: Option<&str>, table: Option<&str>, key: Option<&str>| {
        AccessGrantsQuery::new(holder.as_ref(), table.as_ref(), key.as_ref()).unwrap()
    };
    let every = || query(None, None, None);
    let of_target = |key: &str| query(None, Some("Memo"), Some(key));
    let of_party = || query(Some(PARTY), None, None);
    let listed = async |tenant: Option<&str>, principal: Principal, query: AccessGrantsQuery| -> Result<Vec<String>, u16> {
        let read = file.tables.active_grants_route(route, Some(principal), query);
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
    for (tenant, elsewhere, own, target, other, owner) in [(ALPHA, BETA, &on_alpha, &alpha, &beta, ADA), (BETA, ALPHA, &on_beta, &beta, &alpha, BEN)] {
        let own = Ok(vec![own.clone()]);
        assert_eq!(listed(Some(tenant), administrator(), every()).await, own);
        assert_eq!(listed(Some(tenant), administrator(), of_target(other)).await, Ok(Vec::new()));
        assert_eq!(listed(Some(tenant), party(), of_party()).await, own);
        // A row's owner lists its grants, in the row's tenant alone.
        assert_eq!(listed(Some(tenant), user(owner), of_target(target)).await, own);
        assert_eq!(listed(Some(elsewhere), user(owner), of_target(target)).await, Err(403));
        // Tables scoped to a tenant list its grants, with no task's.
        let scoped = file.tables.in_tenant(TenantContext::for_test(tenant, None));
        let grants = scoped.active_grants_route(route, Some(administrator()), every()).await.unwrap();
        assert_eq!(grants.as_array().unwrap().len(), 1);
    }
    // With no tenant, no tenant's: the list is refused.
    assert_eq!(listed(None, administrator(), every()).await, Err(403));
    assert_eq!(listed(None, party(), of_party()).await, Err(403));
    assert_eq!(listed(None, user(ADA), of_target(&alpha)).await, Err(403));
}
