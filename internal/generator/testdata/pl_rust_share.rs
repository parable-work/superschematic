//! Public rows, share links, guests, invitations and mentions (#1360, #1348)
//! end to end in the Rust server of fixture-share-api, run by
//! TestPlRustShareEndToEnd and TestPlRustShareEndToEndOnSQLite over the
//! database the store module opens.

mod store;

use std::collections::BTreeSet;
use std::future::Future;
use std::sync::Arc;

use api::runtime::access::grant_token_hash;
use api::runtime::orm::search_tables::SearchRequest;
use api::runtime::orm::{AccessCaller, Definition};
use api::runtime::stackconfig::{Cors, Database as DatabaseConfig};
use api::runtime::tenancy::{TenancyMode, TenantError, TenantHostLookup, TenantResolutionConfig};
use api::runtime::{bearer_token, ActingFor, ApiError, Authenticator, Principal, PrincipalKind, RequestContext};
use api::wiring::{Wire, Wired, WiringDeps};
use api::{build_router, types, Handlers, PagesImplementation};
use async_trait::async_trait;
use axum::body::Body;
use axum::Router;
use http::{Request, StatusCode};
use http_body_util::BodyExt;
use serde_json::{json, Value};
use store::Store;
use tower::ServiceExt;

const MEMBERS: &str = "00000000-0000-8000-8000-000000000e01";
const LEVELS: [&str; 3] = ["read", "comment", "edit"];

/// The id `n` of a kind of thing, hyphenated.
fn id(kind: &str, n: usize) -> String {
    format!("{kind}0000000-0000-4000-8000-{n:012}")
}

/// A UUID in the form an answer holds it, base62.
fn wire(id: &str) -> String {
    const DIGITS: &[u8; 62] = b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";
    let mut number = u128::from_str_radix(&id.replace('-', ""), 16).unwrap();
    let mut digits = Vec::new();
    while number > 0 {
        digits.push(DIGITS[(number % 62) as usize]);
        number /= 62;
    }
    digits.reverse();
    String::from_utf8(digits).unwrap()
}

/// The token of the link `n`.
fn token(n: usize) -> String {
    format!("link_{n:0>43}")
}

/// Who asks: the principal the project's own authenticator would make of the
/// request's credential, and the link whose token the request carries.
#[derive(Clone, Default)]
struct Caller {
    name: String,
    principal: Option<Principal>,
    link: Option<usize>,
}

impl Caller {
    fn nobody() -> Self {
        Self { name: "nobody".into(), ..Self::default() }
    }
    fn person(name: &str, subject: &str) -> Self {
        Self { name: name.into(), principal: Some(Principal::new(subject, Vec::<String>::new())), link: None }
    }
    fn guest(name: &str, subject: &str) -> Self {
        let mut caller = Self::person(name, subject);
        caller.principal = caller.principal.map(Principal::as_guest);
        caller
    }
    fn holding(mut self, permission: &str) -> Self {
        self.principal.as_mut().unwrap().permissions.push(permission.into());
        self
    }
    fn of_team(mut self, team: &str) -> Self {
        self.principal.as_mut().unwrap().teams = Some(vec![team.into()]);
        self
    }
    /// An agent run that acts for the caller.
    fn agent(mut self, subject: &str) -> Self {
        let person = self.principal.as_mut().unwrap();
        let guest = person.guest;
        *person = Principal::new(subject, Vec::<String>::new())
            .of_kind(PrincipalKind::Agent)
            .acting_for(ActingFor::user(person.subject.clone()));
        person.guest = guest;
        self.name = format!("the agent run of {}", self.name);
        self
    }
    fn with_link(mut self, link: usize) -> Self {
        self.name = format!("{} with link {link}", self.name);
        self.link = Some(link);
        self
    }
    fn alone(&self) -> bool {
        self.principal.is_none() && self.link.is_some()
    }
    /// The caller as the runtime knows it behind the route.
    fn resolved(&self) -> Option<Principal> {
        match (&self.principal, self.link) {
            (None, None) => None,
            (None, Some(link)) => Some(Principal::share_link(id("b", link))),
            (Some(principal), link) => {
                let mut principal = principal.clone();
                principal.links = link.map(|link| vec![id("b", link)]);
                Some(principal)
            }
        }
    }
}

/// The project's own authenticator: a bearer token holds the principal as
/// JSON, and anything else is a bad credential.
struct Callers;

#[async_trait]
impl Authenticator for Callers {
    async fn authenticate(&self, request: &http::request::Parts) -> Result<Option<Principal>, ApiError> {
        let Some(token) = bearer_token(&request.headers) else {
            return Ok(None);
        };
        let Ok(said) = serde_json::from_str::<Value>(token) else {
            return Err(ApiError::unauthorized("Bad credential"));
        };
        let texts = |name: &str| -> Vec<String> { serde_json::from_value(said[name].clone()).unwrap() };
        let mut principal = Principal::new(said["subject"].as_str().unwrap(), texts("permissions"));
        if said["guest"] == true {
            principal = principal.as_guest();
        }
        if said["teams"].is_array() {
            principal.teams = Some(texts("teams"));
        }
        if let Some(person) = said["for"].as_str() {
            principal = principal.of_kind(PrincipalKind::Agent).acting_for(ActingFor::user(person));
        }
        Ok(Some(principal))
    }
}

fn credential(principal: &Principal) -> String {
    json!({
        "subject": principal.subject, "permissions": principal.permissions, "guest": principal.guest,
        "teams": principal.teams, "for": principal.acting_for.as_ref().map(|person| person.subject.clone()),
    })
    .to_string()
}

struct Hosts;

#[async_trait]
impl TenantHostLookup for Hosts {
    async fn resolve_host(&self, host: &str) -> Result<Option<String>, TenantError> {
        Ok(match host {
            "one.test" => Some(id("0", 1)),
            "two.test" => Some(id("0", 2)),
            _ => None,
        })
    }
}

struct Defaults;
impl Wire for Defaults {}

struct Counting(Arc<Store>);

#[async_trait]
impl PagesImplementation for Counting {
    async fn count_pages(&self, ctx: RequestContext) -> Result<types::PageCount, ApiError> {
        let tenant = ctx.tenant.as_ref().unwrap().tenant_id();
        let caller = AccessCaller::of(ctx.principal.as_ref());
        let [found, _] = self.0.found(titled(&self.0, |_| ()), tenant, caller, "Page").await;
        Ok(serde_json::from_value(json!({ "count": found.len() })).unwrap())
    }
    async fn recent_pages(&self, _: RequestContext) -> Result<types::PageCount, ApiError> {
        Ok(serde_json::from_value(json!({ "count": 0 })).unwrap())
    }
}

/// The definition with a declared query over each table's titles, changed.
fn titled(store: &Store, change: impl Fn(&mut Definition)) -> &'static Definition {
    let mut definition = store.definition().clone();
    for (name, table) in [("Page", "page"), ("Note", "note"), ("Board", "board")] {
        let audience = &definition.table(name).unwrap().audience.clone().unwrap();
        let query = json!({
            "name": format!("titles{name}"),
            "text": format!("SELECT d.title FROM {table} d WHERE %A{{0}} AND %T{{0}} ORDER BY d.id"),
            "params": [],
            "row": [{ "name": "title", "column": "title", "required": true }],
            "tenant": [{ "alias": "d", "table": name, "column": "d.tenant_id" }],
            "audience": [{
                "effective": "d.effective_audience", "agents": "d.effective_agents",
                "members": audience.members, "public": audience.public, "links": audience.links,
            }],
        });
        definition.queries.push(serde_json::from_value(query).unwrap());
    }
    change(&mut definition);
    Box::leak(Box::new(definition))
}

struct World {
    store: Arc<Store>,
    router: Router,
    wired: Wired,
}

struct Answer {
    status: StatusCode,
    text: String,
}

impl Answer {
    fn json(&self) -> Value {
        serde_json::from_str(&self.text).unwrap_or(Value::Null)
    }
    fn data(&self) -> Value {
        self.json()["data"].clone()
    }
    fn code(&self) -> String {
        self.json()["code"].as_str().unwrap_or_default().to_owned()
    }
}

impl World {
    async fn open() -> Self {
        let store = Arc::new(Store::open().await);
        store
            .exec(&format!(
                "INSERT INTO workspace (id, host) VALUES ('{}', 'one.test'), ('{}', 'two.test')",
                id("0", 1),
                id("0", 2)
            ))
            .await;
        let config = api::config::EnvConfig {
            fixture_share_db_database: DatabaseConfig::Url("unused".into()),
            fixture_share_api_cors: Cors { origins: Vec::new() },
        };
        let wired = Wired::new(&WiringDeps { db: store.db.clone(), config }, Arc::new(Defaults)).unwrap();
        let handlers = wired
            .handlers(Handlers { pages: Arc::new(Counting(Arc::clone(&store))), authenticator: Arc::new(Callers) })
            .unwrap();
        let tenancy = TenantResolutionConfig::new(TenancyMode::Host).with_host_lookup(Arc::new(Hosts));
        let implementations = store.implementations(handlers, tenancy.clone());
        let parts = wired.routes(&implementations).layer(api::runtime::tenancy::tenant_layer(tenancy));
        let router = build_router(implementations).merge(parts);
        Self { store, router, wired }
    }

    async fn ask(&self, caller: &Caller, method: &str, path: &str, body: Option<Value>) -> Answer {
        let link = caller.link.map(token);
        let credential = caller.principal.as_ref().map(credential);
        self.send("one.test", credential.as_deref(), link.as_deref(), method, path, body).await
    }

    async fn send(
        &self,
        host: &str,
        credential: Option<&str>,
        link: Option<&str>,
        method: &str,
        path: &str,
        body: Option<Value>,
    ) -> Answer {
        let mut request = Request::builder().method(method).uri(path).header("host", host);
        if let Some(credential) = credential {
            request = request.header("authorization", format!("Bearer {credential}"));
        }
        if let Some(link) = link {
            request = request.header("share-link", link);
        }
        let body = match body {
            Some(body) => {
                request = request.header("content-type", "application/json");
                Body::from(body.to_string())
            }
            None => Body::empty(),
        };
        let response = self.router.clone().oneshot(request.body(body).unwrap()).await.unwrap();
        let status = response.status();
        let bytes = response.into_body().collect().await.unwrap().to_bytes();
        Answer { status, text: String::from_utf8(bytes.to_vec()).unwrap() }
    }

    /// Makes the link `n` to a page or a note.
    async fn link(&self, n: usize, level: &str, target: (&str, &str)) {
        let (table, key) = target;
        self.store
            .exec(&format!(
                "INSERT INTO share_link (id, tenant_id, target_type, target_id, level, token_hash, created_by) \
                 VALUES ('{}', '{}', '{table}', '{key}', '{level}', '{}', '{}')",
                id("b", n),
                id("0", 1),
                grant_token_hash(&token(n)),
                id("a", 1),
            ))
            .await;
    }
}

/// Runs a test over a database of its own, which goes whatever becomes of
/// the test.
async fn over<F: Future<Output = ()> + Send + 'static>(test: impl FnOnce(Arc<World>) -> F) {
    let world = Arc::new(World::open().await);
    let ran = tokio::spawn(test(Arc::clone(&world))).await;
    world.store.close().await;
    if let Err(failed) = ran {
        std::panic::resume_unwind(failed.into_panic());
    }
}

/// A row of the truth table.
struct Row {
    id: String,
    parent: Option<usize>,
    audience: &'static str,
    everyone: usize,
    owner: String,
    lists: [Vec<String>; 3],
}

/// What a table's audience takes.
#[derive(Clone, Copy)]
struct Kind {
    public: bool,
    links: bool,
}

/// Whether a caller holds a level of a row, said in the contract's words,
/// with no resolved column: the reference the runtime is held to.
fn may(kind: Kind, rows: &[Row], caller: &Caller, at: usize, level: usize) -> bool {
    let row = &rows[at];
    if caller.alone() && !kind.links {
        return false;
    }
    let mut ids = Vec::new();
    let mut member = false;
    if let Some(principal) = &caller.principal {
        ids.push(principal.subject.clone());
        ids.extend(principal.acting_for.iter().map(|person| person.subject.clone()));
        ids.extend(principal.teams.iter().flatten().cloned());
        member = !principal.guest;
    }
    ids.extend(caller.link.map(|link| id("b", link)));
    if !kind.public && !kind.links && row.audience == "everyone" {
        return member || caller.principal.is_none();
    }
    let owns = ids.contains(&row.owner);
    let listed = row.lists[level..].iter().flatten().any(|named| ids.contains(named));
    let open = level <= row.everyone;
    match row.audience {
        "public" => level == 0 || open && member || owns || listed,
        "everyone" => open && member || owns || listed,
        "private" => owns,
        "named" => owns || listed,
        "inherit" => match row.parent {
            None => owns || kind.links && listed,
            Some(parent) => may(kind, rows, caller, parent, level) || kind.links && listed,
        },
        other => unreachable!("{other}"),
    }
}

/// The people, teams and links some rows name, and who asks as each.
fn callers() -> Vec<Caller> {
    let person = |n| id("a", n);
    let mut callers = vec![
        Caller::nobody(),
        Caller::person("a member no row names", &person(1)),
        Caller::guest("a guest no row names", &person(2)),
        Caller::person("a member", &person(3)),
        Caller::person("another member", &person(4)),
        Caller::guest("a guest", &person(5)),
        Caller::guest("another guest", &person(6)),
        Caller::person("a member by a team", &person(7)).of_team(&id("c", 1)),
        Caller::guest("a guest by a team", &person(8)).of_team(&id("c", 2)),
        Caller::person("an owner", &person(9)),
        Caller::guest("a guest who owns", &person(10)),
        Caller::nobody().with_link(1),
        Caller::nobody().with_link(2),
        Caller::nobody().with_link(3),
        Caller::person("a member no row names", &person(1)).with_link(1),
        Caller::guest("a guest no row names", &person(2)).with_link(2),
    ];
    for n in [3, 5] {
        let agent = callers[n].clone().agent(&id("d", n));
        callers.push(agent);
    }
    callers
}

/// The rows: every audience, at every level everyone may hold, alone and
/// under each other one, naming some of the callers at some level each.
fn table(kind: Kind) -> Vec<Row> {
    let mut audiences = vec!["everyone", "private", "named"];
    if kind.public {
        audiences.push("public");
        audiences.push("inherit");
    }
    let mut named: Vec<String> = (3..=6).map(|n| id("a", n)).collect();
    named.extend([id("c", 1), id("c", 2)]);
    if kind.links {
        named.extend([id("b", 1), id("b", 2)]);
    }
    let mut rows: Vec<Row> = Vec::new();
    let mut row = |parent: Option<usize>, audience: &'static str, everyone: usize| {
        let n = rows.len();
        let mut lists: [Vec<String>; 3] = Default::default();
        // The rows of a table with neither public rows nor links that are
        // everyone's keep no list.
        if audience != "private" && (kind.links || kind.public || audience != "everyone") {
            for (at, principal) in named.iter().enumerate() {
                // An even spread: each principal in one list of half the rows.
                let slot = (n * 7 + at * 5 + (n / 6) * (at + 1)) % 6;
                let kept = match slot {
                    0 => true,
                    1 => kind.public,
                    2 => kind.links,
                    _ => false,
                };
                if kept {
                    lists[slot].push(principal.clone());
                }
            }
        }
        rows.push(Row {
            id: id("1", n),
            parent,
            audience,
            everyone,
            owner: id("a", 9 + n % 2),
            lists,
        });
        n
    };
    let mut tops = Vec::new();
    // A table with no comments has no level for them.
    let levels: &[usize] = if kind.public { &[0, 1, 2] } else { &[0, 2] };
    for audience in &audiences {
        for &everyone in levels {
            tops.push(row(None, audience, everyone));
        }
    }
    if kind.public {
        for top in tops {
            for audience in &audiences {
                let below = row(Some(top), audience, 1);
                if *audience == "inherit" {
                    row(Some(below), "inherit", 0);
                }
            }
        }
    }
    rows
}

/// The titles of the rows that `keep` keeps.
fn titles(rows: &[Row], keep: impl Fn(usize) -> bool) -> BTreeSet<String> {
    (0..rows.len()).filter(|at| keep(*at)).map(|at| format!("walnut {at}")).collect()
}

fn as_set(titles: Vec<String>) -> BTreeSet<String> {
    let count = titles.len();
    let set: BTreeSet<String> = titles.into_iter().filter(|title| title.starts_with("walnut")).collect();
    assert!(set.len() <= count);
    set
}

fn texts(items: &Value, field: &str) -> Vec<String> {
    items.as_array().unwrap_or_else(|| panic!("no list: {items}")).iter().map(|item| item[field].as_str().unwrap().to_owned()).collect()
}

const PAGE: Kind = Kind { public: true, links: true };
const NOTE: Kind = Kind { public: false, links: true };
const BOARD: Kind = Kind { public: false, links: false };

async fn fill(store: &Store, name: &str, kind: Kind, rows: &[Row]) {
    for (at, row) in rows.iter().enumerate() {
        let mut columns = vec![
            ("tenant_id", format!("'{}'", id("0", 1))),
            ("id", format!("'{}'", row.id)),
            ("title", format!("'walnut {at}'")),
            ("created_by", format!("'{}'", row.owner)),
            ("audience", format!("'{}'", row.audience)),
            ("audience_named", Store::list(&row.lists[0])),
        ];
        if kind.links {
            columns.push(("audience_everyone", format!("'{}'", LEVELS[row.everyone])));
            columns.push(("audience_edit", Store::list(&row.lists[2])));
        }
        if kind.public {
            columns.push(("audience_comment", Store::list(&row.lists[1])));
            if let Some(parent) = row.parent {
                columns.push(("parent_id", format!("'{}'", rows[parent].id)));
            }
        }
        let (names, values): (Vec<_>, Vec<_>) = columns.into_iter().unzip();
        store.exec(&format!("INSERT INTO {name} ({}) VALUES ({})", names.join(", "), values.join(", "))).await;
    }
}

/// Every caller by every audience by every level, asked through each way a
/// page is read (#1360, section 14.1 of the contract).
#[tokio::test(flavor = "multi_thread")]
async fn every_caller_reads_what_the_audiences_say() {
    over(|world| async move {
        let store = &world.store;
        let rows = table(PAGE);
        fill(store, "page", PAGE, &rows).await;
        for (n, level) in [(1, "read"), (2, "comment"), (3, "read")] {
            world.link(n, level, ("Page", &rows[0].id)).await;
        }
        // A page everyone reads, which each page points at and which points
        // at each of them.
        let hub = id("9", 1);
        store
            .exec(&format!(
                "INSERT INTO page (tenant_id, id, title, created_by, audience) VALUES ('{0}', '{hub}', 'hub', '{1}', 'public')",
                id("0", 1),
                id("a", 1)
            ))
            .await;
        for row in &rows {
            for (from, to) in [(&hub, &row.id), (&row.id, &hub)] {
                store
                    .exec(&format!(
                        "INSERT INTO page_references (tenant_id, page_id, target_table, target_key) VALUES ('{}', '{from}', 'Page', '{to}')",
                        id("0", 1)
                    ))
                    .await;
            }
        }
        store.index().await;
        let definition = titled(store, |_| ());
        for caller in callers() {
            let name = &caller.name;
            let want = titles(&rows, |at| may(PAGE, &rows, &caller, at, 0));
            let resolved = caller.resolved();
            // Past the routes: the repositories, a declared query, the search.
            let [found, asked] =
                store.found(definition, &id("0", 1), AccessCaller::of(resolved.as_ref()), "Page").await;
            assert_eq!(as_set(found), want, "{name}: findMany");
            assert_eq!(as_set(asked), want, "{name}: a query");
            let keys: BTreeSet<String> =
                rows.iter().enumerate().filter(|(at, _)| may(PAGE, &rows, &caller, *at, 0)).map(|(_, row)| wire(&row.id)).collect();
            let search = SearchRequest { q: "walnut".into(), limit: Some(100), ..Default::default() };
            let mut hits = BTreeSet::new();
            for offset in [0, 100] {
                let page = SearchRequest { offset: Some(offset), ..search.clone() };
                hits.extend(store.search(&id("0", 1), resolved.as_ref(), &page).await);
            }
            assert_eq!(hits, keys, "{name}: search");
            // Each page on its public route, which asks who calls of a link
            // alone: with none, everyone is nobody there.
            let there = if caller.link.is_some() { caller.clone() } else { Caller::nobody() };
            for (at, row) in rows.iter().enumerate() {
                let got = world.ask(&caller, "GET", &format!("/api/site/pages/{}", row.id), None).await;
                let want = if may(PAGE, &rows, &there, at, 0) { 200 } else { 404 };
                assert_eq!(got.status, want, "{name}: the public route of {at} ({}): {}", row.audience, got.text);
            }
            if caller.principal.is_none() && caller.link.is_none() {
                for path in ["pages", "pages/export-pages", "pages/count", &format!("page/{hub}/references")] {
                    let got = world.ask(&caller, "GET", &format!("/api/{path}"), None).await;
                    assert_eq!(got.status, 401, "{name}: {path}: {}", got.text);
                }
                continue;
            }
            let list = world.ask(&caller, "GET", "/api/pages?limit=100", None).await;
            assert_eq!(list.status, 200, "{name}: {}", list.text);
            let mut listed = texts(&list.data()["items"], "title");
            let mut cursor = list.data()["next"].as_str().map(str::to_owned);
            while let Some(after) = cursor {
                let next = world.ask(&caller, "GET", &format!("/api/pages?limit=100&cursor={after}"), None).await;
                assert_eq!(next.status, 200, "{name}: {}", next.text);
                listed.extend(texts(&next.data()["items"], "title"));
                cursor = next.data()["next"].as_str().map(str::to_owned);
            }
            assert_eq!(as_set(listed), want, "{name}: the list");
            let count = world.ask(&caller, "GET", "/api/pages/count", None).await;
            assert_eq!(count.data()["count"], want.len() + 1, "{name}: the count: {}", count.text);
            let export = world.ask(&caller, "GET", "/api/pages/export-pages", None).await;
            assert_eq!(export.status, 200, "{name}: {}", export.text);
            let lines = export.text.lines().map(|line| serde_json::from_str::<Value>(line).unwrap());
            let exported = lines.filter_map(|line| line["title"].as_str().map(str::to_owned)).collect();
            assert_eq!(as_set(exported), want, "{name}: the export");
            let references = world.ask(&caller, "GET", &format!("/api/page/{hub}/references"), None).await;
            assert_eq!(references.status, 200, "{name}: {}", references.text);
            let pointed: BTreeSet<String> = references
                .data()
                .as_array()
                .unwrap()
                .iter()
                .map(|reference| reference["to"]["key"].as_str().unwrap().to_owned())
                .collect();
            assert_eq!(pointed, keys, "{name}: references");
            let backlinks = world.ask(&caller, "GET", &format!("/api/page/{hub}/backlinks?limit=1000"), None).await;
            assert_eq!(backlinks.status, 200, "{name}: {}", backlinks.text);
            let held: BTreeSet<String> = texts(&backlinks.data()["items"], "key").into_iter().collect();
            assert_eq!(held, keys, "{name}: backlinks");
            assert!(backlinks.data()["hidden"].is_null(), "{name}: a public page hides nothing: {}", backlinks.text);
            for (at, row) in rows.iter().enumerate() {
                let holds = |level| may(PAGE, &rows, &caller, at, level);
                let of = format!("{name}: page {at} ({} everyone {})", row.audience, LEVELS[row.everyone]);
                let got = world.ask(&caller, "GET", &format!("/api/pages/{}", row.id), None).await;
                assert_eq!(got.status, if holds(0) { 200 } else { 404 }, "{of}: {}", got.text);
                let view = world.ask(&caller, "GET", &format!("/api/page/{}/comments/view", row.id), None).await;
                assert_eq!(view.status, if holds(0) { 200 } else { 404 }, "{of}: the comments: {}", view.text);
                let agent = caller.principal.as_ref().is_some_and(|p| p.kind == PrincipalKind::Agent);
                if agent {
                    continue;
                }
                let post = json!({ "body": "a word" });
                let post = world.ask(&caller, "POST", &format!("/api/page/{}/comments/post", row.id), Some(post)).await;
                let want = if !holds(0) { 404 } else if holds(1) { 200 } else { 403 };
                assert_eq!(post.status, want, "{of}: a comment: {}", post.text);
                let change = json!({ "title": format!("walnut {at}") });
                let change = world.ask(&caller, "PATCH", &format!("/api/pages/{}", row.id), Some(change)).await;
                let want = if caller.alone() { 401 } else if !holds(0) { 404 } else if holds(2) { 200 } else { 403 };
                assert_eq!(change.status, want, "{of}: a change: {}", change.text);
            }
        }
    })
    .await;
}

/// The same over a table with links alone, one with neither, and the pages as
/// a table with public rows alone would hold them.
#[tokio::test(flavor = "multi_thread")]
async fn tables_with_fewer_options() {
    over(|world| async move {
        let store = &world.store;
        let definition = titled(store, |_| ());
        let (notes, boards) = (table(NOTE), table(BOARD));
        fill(store, "note", NOTE, &notes).await;
        fill(store, "board", BOARD, &boards).await;
        for (n, level) in [(1, "read"), (2, "read"), (3, "read")] {
            world.link(n, level, ("Note", &notes[0].id)).await;
        }
        // Without links a row that inherits holds no list of its own, so the
        // rows at the top say what public rows alone do.
        let pages: Vec<Row> = table(PAGE).into_iter().filter(|row| row.parent.is_none() && row.audience != "inherit").collect();
        fill(store, "page", PAGE, &pages).await;
        let public = Kind { public: true, links: false };
        let without = titled(store, |definition| {
            for table in &mut definition.tables {
                if table.name == "Page" {
                    table.audience.as_mut().unwrap().links = false;
                }
            }
            for query in &mut definition.queries {
                if query.name == "titlesPage" {
                    query.audience[0].links = false;
                }
            }
        });
        for caller in callers() {
            let name = &caller.name;
            for (type_name, definition, kind, rows) in [
                ("Note", definition, NOTE, &notes),
                ("Board", definition, BOARD, &boards),
                ("Page", without, public, &pages),
            ] {
                let want = titles(rows, |at| may(kind, rows, &caller, at, 0));
                let access = AccessCaller::of(caller.resolved().as_ref());
                let [found, asked] = store.found(definition, &id("0", 1), access, type_name).await;
                assert_eq!(as_set(found), want, "{name}: findMany of {type_name}");
                assert_eq!(as_set(asked), want, "{name}: a query of {type_name}");
            }
            for (path, kind, rows) in [("notes", NOTE, &notes), ("boards", BOARD, &boards)] {
                let list = world.ask(&caller, "GET", &format!("/api/{path}?limit=100"), None).await;
                if caller.principal.is_none() && (caller.link.is_none() || path == "boards") {
                    assert_eq!(list.status, 401, "{name}: {path}: {}", list.text);
                    continue;
                }
                assert_eq!(list.status, 200, "{name}: {path}: {}", list.text);
                let want = titles(rows, |at| may(kind, rows, &caller, at, 0));
                assert_eq!(as_set(texts(&list.data()["items"], "title")), want, "{name}: {path}");
            }
        }
    })
    .await;
}
