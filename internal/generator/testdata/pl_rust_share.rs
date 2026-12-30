//! Public rows, share links, guests, invitations and mentions (#1360, #1348)
//! end to end in the Rust server of fixture-share-api, run by
//! TestPlRustShareEndToEnd and TestPlRustShareEndToEndOnSQLite over the
//! database the store module opens.

// Each test file uses a part of it.
#[allow(dead_code)]
mod store;

use std::collections::BTreeSet;
use std::future::Future;
use std::sync::{Arc, Mutex, Once};

use api::runtime::access::grant_token_hash;
use api::runtime::orm::search_tables::SearchRequest;
use api::runtime::orm::{self, AccessCaller, Definition};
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
    static LOG: Once = Once::new();
    LOG.call_once(|| {
        let levels = tracing_subscriber::filter::LevelFilter::DEBUG;
        tracing_subscriber::fmt().with_max_level(levels).with_ansi(false).with_writer(|| Log).init();
    });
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
            assert_eq!(as_set(world.pages(&caller, "").await), want, "{name}: the list");
            // Through its parent (#1402): under one the caller reads, and at
            // the top of what it reads.
            let under = |at: usize| rows[at].parent.filter(|parent| may(PAGE, &rows, &caller, *parent, 0));
            for (filter, inside) in [("true", false), ("false", true)] {
                let want = titles(&rows, |at| may(PAGE, &rows, &caller, at, 0) && under(at).is_some() == inside);
                let filter = format!("&filter%5Bwithin%5D%5BisNull%5D={filter}");
                assert_eq!(as_set(world.pages(&caller, &filter).await), want, "{name}: the list by {filter}");
            }
            for parent in (0..rows.len()).step_by(7) {
                let want = titles(&rows, |at| may(PAGE, &rows, &caller, at, 0) && under(at) == Some(parent));
                let filter = format!("&filter%5Bwithin%5D={}", rows[parent].id);
                assert_eq!(as_set(world.pages(&caller, &filter).await), want, "{name}: the list under {parent}");
            }
            // What the link opens is one answer, whoever sends it (#1401).
            let opened = world.ask(&caller, "GET", "/api/page/links/opened", None).await;
            match caller.link {
                None => assert_eq!(opened.status, 404, "{name}: no link: {}", opened.text),
                Some(link) => {
                    let alone = Caller::nobody().with_link(link);
                    match (0..2).rev().find(|level| may(PAGE, &rows, &alone, 0, *level)) {
                        None => assert_eq!((opened.status.as_u16(), opened.code().as_str()), (403, "link_ended"), "{name}: {}", opened.text),
                        Some(level) => assert_eq!(
                            opened.data(),
                            json!({ "targetType": "Page", "targetId": wire(&rows[0].id), "level": LEVELS[level] }),
                            "{name}: {}",
                            opened.text
                        ),
                    }
                }
            }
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
                // What the caller may do with the page (#1400).
                let access = world.ask(&caller, "GET", &format!("/api/page/{}/access", row.id), None).await;
                match (0..3).rev().find(|level| holds(*level) && !(caller.alone() && *level == 2)) {
                    None => assert_eq!(access.status, 404, "{of}: the access: {}", access.text),
                    Some(level) => {
                        let owns = caller.principal.as_ref().is_some_and(|principal| {
                            principal.subject == row.owner || principal.acting_for.as_ref().is_some_and(|person| person.subject == row.owner)
                        });
                        let want = json!({ "level": LEVELS[level], "shares": level == 2 && owns });
                        assert_eq!(access.data(), want, "{of}: the access: {}", access.text);
                    }
                }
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

/// How many rows that point at a page a reader does not see is said to the
/// owner of a page that is not everyone's, and to nobody else (#1360).
#[tokio::test(flavor = "multi_thread")]
async fn the_owner_of_a_restricted_page_is_told_what_is_hidden() {
    over(|world| async move {
        let pages = Pages::new(&world).await;
        // Two pages of somebody else's that nobody but they read, and one
        // the owner reads, point at each page.
        for n in [1, 2] {
            let sql = format!(
                "INSERT INTO page (tenant_id, id, title, created_by, audience) VALUES ('{}', '{}', 'theirs', '{}', 'private')",
                id("0", 1),
                id("6", n),
                id("a", 70)
            );
            world.store.exec(&sql).await;
        }
        let shown = Pages::key("public");
        for audience in ["everyone", "private", "named", "inherit"] {
            for from in [id("6", 1), id("6", 2), shown.clone()] {
                let to = Pages::key(audience);
                let sql = format!(
                    "INSERT INTO page_references (tenant_id, page_id, target_table, target_key) VALUES ('{}', '{from}', 'Page', '{to}')",
                    id("0", 1)
                );
                world.store.exec(&sql).await;
            }
        }
        let reader = Caller::person("a reader", &id("a", 32));
        let guest = Caller::guest("a guest who edits", &id("a", 34));
        let owner_as_guest = Caller::guest("the owner, a guest", &id("a", 20));
        for (audience, caller, hidden) in [
            ("named", &pages.owner, Some(2)),
            ("private", &pages.owner, Some(2)),
            ("inherit", &pages.owner, Some(2)),
            // Everyone's is not restricted for a member, and is for a guest.
            ("everyone", &pages.owner, None),
            ("everyone", &owner_as_guest, Some(2)),
            ("named", &reader, None),
            ("named", &guest, None),
            ("everyone", &reader, None),
        ] {
            let path = format!("/api/page/{}/backlinks", Pages::key(audience));
            let got = world.ask(caller, "GET", &path, None).await;
            let name = &caller.name;
            assert_eq!(got.status, 200, "{audience}: {name}: {}", got.text);
            assert_eq!(texts(&got.data()["items"], "key"), [wire(&shown)], "{audience}: {name}");
            assert_eq!(got.data()["hidden"].as_u64(), hidden, "{audience}: {name}: {}", got.text);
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
            // A table with no level between reading and writing (#1400).
            for (at, row) in notes.iter().enumerate() {
                let got = world.ask(&caller, "GET", &format!("/api/note/{}/access", row.id), None).await;
                let level = [0, 2].into_iter().rev().find(|level| may(NOTE, &notes, &caller, at, *level) && !(caller.alone() && *level == 2));
                match level {
                    _ if caller.principal.is_none() && caller.link.is_none() => assert_eq!(got.status, 401, "{name}: {}", got.text),
                    None => assert_eq!(got.status, 404, "{name}: note {at}: {}", got.text),
                    Some(level) => assert_eq!(got.data()["level"], LEVELS[level], "{name}: note {at}: {}", got.text),
                }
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

/// Everything the server logged, at every level.
static LOGGED: Mutex<Vec<u8>> = Mutex::new(Vec::new());

struct Log;

impl std::io::Write for Log {
    fn write(&mut self, bytes: &[u8]) -> std::io::Result<usize> {
        LOGGED.lock().unwrap().extend_from_slice(bytes);
        Ok(bytes.len())
    }
    fn flush(&mut self) -> std::io::Result<()> {
        Ok(())
    }
}

fn logged(text: &str) -> bool {
    String::from_utf8_lossy(&LOGGED.lock().unwrap()).contains(text)
}

/// The pages the tests of routes and operations share: one per audience,
/// owned by the first member, who may share it.
struct Pages {
    owner: Caller,
}

impl Pages {
    fn key(audience: &str) -> String {
        id("5", ["everyone", "private", "named", "public", "inherit"].iter().position(|held| *held == audience).unwrap() + 1)
    }

    /// `named` names an editor (30), one with the permission (31), a reader
    /// (32), a commenter (33) and a guest who edits (34).
    async fn new(world: &World) -> Self {
        for audience in ["everyone", "private", "named", "public", "inherit"] {
            let named = audience != "private";
            let list = |ids: Vec<String>| Store::list(if named { &ids } else { &[] }).to_string();
            world
                .store
                .exec(&format!(
                    "INSERT INTO page (tenant_id, id, title, created_by, audience, audience_named, audience_comment, audience_edit) \
                     VALUES ('{}', '{}', '{audience}', '{}', '{audience}', {}, {}, {})",
                    id("0", 1),
                    Self::key(audience),
                    id("a", 20),
                    list(vec![id("a", 32)]),
                    list(vec![id("a", 33)]),
                    list(vec![id("a", 30), id("a", 31), id("a", 34)]),
                ))
                .await;
        }
        Self { owner: Caller::person("the owner", &id("a", 20)) }
    }
}

impl World {
    async fn text(&self, sql: &str) -> Option<String> {
        self.store.rows(sql).await.into_iter().next().and_then(|row| row.into_iter().next().flatten())
    }

    /// A page's column, its text as the database writes it.
    async fn page(&self, key: &str, column: &str) -> String {
        self.text(&format!("SELECT CAST({column} AS TEXT) FROM page WHERE id = '{key}'")).await.unwrap_or_default()
    }

    /// Makes a link by the owner's own request: its id, hyphenated, and its
    /// token.
    async fn made(&self, pages: &Pages, key: &str, level: &str) -> (String, String) {
        let made = self.ask(&pages.owner, "POST", &format!("/api/page/{key}/links"), Some(json!({ "level": level }))).await;
        assert_eq!(made.status, 200, "{}", made.text);
        let token = made.data()["token"].as_str().unwrap().to_owned();
        let kept = self
            .text(&format!("SELECT CAST(id AS TEXT) FROM share_link WHERE token_hash = '{}'", grant_token_hash(&token)))
            .await
            .unwrap();
        assert_eq!(made.data()["link"]["id"], wire(&kept));
        (kept, token)
    }

    async fn holding(&self, link: &str, method: &str, path: &str, body: Option<Value>) -> Answer {
        self.send("one.test", None, Some(link), method, path, body).await
    }

    /// The titles of every page a caller lists by `filter`, page by page.
    async fn pages(&self, caller: &Caller, filter: &str) -> Vec<String> {
        let mut titles = Vec::new();
        let mut after = String::new();
        loop {
            let got = self.ask(caller, "GET", &format!("/api/pages?limit=100{filter}{after}"), None).await;
            assert_eq!(got.status, 200, "{}: {filter}: {}", caller.name, got.text);
            titles.extend(texts(&got.data()["items"], "title"));
            match got.data()["next"].as_str() {
                Some(cursor) => after = format!("&cursor={cursor}"),
                None => return titles,
            }
        }
    }
}

/// A link alone over every route of the API (section 14.3): the open ones
/// are those of TestPlBuildOpenToLinks, and any other one answers 401 as it
/// does with no credential.
#[tokio::test(flavor = "multi_thread")]
async fn a_link_alone_reaches_the_open_routes() {
    over(|world| async move {
        let pages = Pages::new(&world).await;
        let page = Pages::key("public");
        let (_, token) = world.made(&pages, &page, "comment").await;
        let open: BTreeSet<&str> = [
            "NotesGetNote", "NotesListNotes",
            "PageCommentsGetMessage", "PageCommentsListEdits", "PageCommentsListMessages", "PageCommentsListPinned",
            "PageCommentsListReactions", "PageCommentsPost", "PageCommentsReact", "PageCommentsView",
            "PageTreeAncestors", "PageTreeSubtree", "PageFeaturesBacklinks", "PageFeaturesReferences",
            "PageFeaturesAccess", "NoteFeaturesAccess", "PageLinksOpened", "NoteLinksOpened",
            "PagesCountPages", "PagesExportPages", "PagesGetPage", "PagesListPages", "SiteSitePage",
        ]
        .into();
        let document = world.ask(&Caller::nobody(), "GET", "/api/openapi.json", None).await.json();
        let mut seen = BTreeSet::new();
        for (path, methods) in document["paths"].as_object().unwrap() {
            for (method, operation) in methods.as_object().unwrap() {
                let Some(name) = operation["operationId"].as_str().and_then(|id| id.strip_suffix("Handler")) else {
                    continue;
                };
                let path = path.replace("{id}", &page).replace("{link}", &id("b", 9)).replace("{invitation}", &id("b", 9));
                let method = method.to_uppercase();
                let body = (method != "GET").then(|| json!({}));
                let got = world.holding(&token, &method, &path, body.clone()).await;
                if open.contains(name) {
                    assert_ne!(got.status, 401, "{name} is open: {}", got.text);
                    seen.insert(name.to_owned());
                } else {
                    assert_eq!(got.status, 401, "{name} is closed: {}", got.text);
                    let nobody = world.ask(&Caller::nobody(), &method, &path, body).await;
                    assert_eq!((nobody.status, nobody.code()), (got.status, got.code()), "{name}: as with no credential");
                }
            }
        }
        assert_eq!(seen.iter().map(String::as_str).collect::<BTreeSet<_>>(), open);
        // The routes the runtime adds beside the API's.
        for path in ["/api/search?q=public", "/api/notices", "/api/notices/unread"] {
            let got = world.holding(&token, "GET", path, None).await;
            assert!([401, 404].contains(&got.status.as_u16()), "{path}: {}", got.text);
        }
        assert_eq!(world.holding(&token, "GET", "/api/search?q=public", None).await.status, 401);
    })
    .await;
}

/// Behind @linkAccess() a hand-written operation has the repositories, which
/// refuse a link alone every kind of write, whatever the row's lists say.
#[tokio::test(flavor = "multi_thread")]
async fn a_link_alone_writes_no_row() {
    over(|world| async move {
        let _pages = Pages::new(&world).await;
        let link = Principal::share_link(id("b", 1));
        let key = Pages::key("named");
        // A link a list names at `edit`, which no operation puts there.
        world
            .store
            .exec(&format!("UPDATE page SET audience_edit = {} WHERE id = '{key}'", Store::list(&[id("b", 1)])))
            .await;
        let tables: orm::store::Store = world.wired.tables.clone().into();
        let tenant = api::runtime::tenancy::TenantContext::for_test(id("0", 1), None);
        let mut client = tables.client().await.unwrap();
        let values = |value: Value| value.as_object().unwrap().clone();
        for what in ["create", "update", "update many", "delete", "restore", "delete for good"] {
            let tx = client.transaction_in_tenant(&tenant).await.unwrap();
            let repositories = tx
                .db()
                .repositories(tables.definition().unwrap())
                .unwrap()
                .with_tenant(tenant.clone())
                .with_access(AccessCaller::of(Some(&link)))
                .with_caller(orm::Caller::of(Some(&link)))
                .with_rules_of(&tables);
            let page = repositories.table("Page").unwrap();
            let at = json!(key);
            assert!(page.get_one(&at).await.is_ok(), "the link reads the page");
            let title = values(json!({ "title": "changed" }));
            let refused = match what {
                "create" => page.create_one(&title).await.err(),
                "update" => page.update_one(&at, &title, &Default::default()).await.err(),
                "update many" => page.update_many(None, &title).await.err(),
                "delete" => page.delete_one(&at, &Default::default()).await.err(),
                "restore" => page.restore(&at, &title, &Default::default()).await.err(),
                _ => page.hard_delete_one(&at).await.err(),
            };
            let refused = ApiError::from(refused.unwrap_or_else(|| panic!("a link alone may {what}")));
            assert_eq!(refused.status, 403, "{what}: {refused:?}");
        }
        assert_eq!(world.page(&key, "title").await, "named");
        assert_eq!(world.text("SELECT CAST(COUNT(*) AS TEXT) FROM page").await.unwrap(), "5");
    })
    .await;
}

/// A link that opens nothing answers the same whyever it does, alone and
/// signed in, on a public route too (section 14.4).
#[tokio::test(flavor = "multi_thread")]
async fn a_link_that_opens_nothing() {
    over(|world| async move {
        let pages = Pages::new(&world).await;
        let key = Pages::key("private");
        let (_, good) = world.made(&pages, &key, "read").await;
        let (revoked, revoked_token) = world.made(&pages, &key, "read").await;
        let (ended, ended_token) = world.made(&pages, &key, "comment").await;
        let (elsewhere, other_table) = world.made(&pages, &key, "read").await;
        let (_, edit) = world.made(&pages, &key, "edit").await;
        let past = "2020-01-01T00:00:00.000Z";
        world.store.exec(&format!("UPDATE share_link SET revoked_at = '{past}' WHERE id = '{revoked}'")).await;
        world.store.exec(&format!("UPDATE share_link SET ends_at = '{past}' WHERE id = '{ended}'")).await;
        // A table the schema opened to links once, and opens no more.
        world.store.exec(&format!("UPDATE share_link SET target_type = 'Board' WHERE id = '{elsewhere}'")).await;
        let someone = credential(&Principal::new(id("a", 21), Vec::<String>::new()));
        let unknown = format!("link_{}", "x".repeat(43));
        let mut answers = BTreeSet::new();
        for (why, host, link) in [
            ("unknown", "one.test", unknown.as_str()),
            ("malformed", "one.test", "link_short"),
            ("no token at all", "one.test", "%%%"),
            ("ended", "one.test", &ended_token),
            ("revoked", "one.test", &revoked_token),
            ("of a table links open no more", "one.test", &other_table),
            ("of another tenant", "two.test", &good),
        ] {
            for who in [None, Some(someone.as_str())] {
                for path in ["pages", &format!("pages/{key}"), &format!("site/pages/{key}"), "page/links/opened"] {
                    let got = world.send(host, who, Some(link), "GET", &format!("/api/{path}"), None).await;
                    assert_eq!((got.status.as_u16(), got.code().as_str()), (403, "link_ended"), "{why}: {path}: {}", got.text);
                    let mut said = got.json();
                    said.as_object_mut().unwrap().remove("requestId");
                    answers.insert(said.to_string());
                }
            }
        }
        assert_eq!(answers.len(), 1, "one answer tells nobody why: {answers:?}");
        // One that opens its page, alone, signed in and on the public route.
        for who in [None, Some(someone.as_str())] {
            for path in [format!("pages/{key}"), format!("site/pages/{key}")] {
                let got = world.send("one.test", who, Some(&good), "GET", &format!("/api/{path}"), None).await;
                assert_eq!(got.status, 200, "{path}: {}", got.text);
            }
        }
        // Without the link neither sees it.
        assert_eq!(world.send("one.test", Some(&someone), None, "GET", &format!("/api/pages/{key}"), None).await.status, 404);
        // A link of level edit lets a person in who accepts it, alone nobody.
        let got = world.holding(&edit, "GET", &format!("/api/pages/{key}"), None).await;
        assert_eq!((got.status.as_u16(), got.code().as_str()), (401, "sign_in_required"), "{}", got.text);
        let got = world.send("one.test", Some(&someone), Some(&edit), "GET", &format!("/api/pages/{key}"), None).await;
        assert_eq!(got.status, 404, "an edit link nobody accepted adds nothing: {}", got.text);
        // A bad credential beside a good link is a bad credential.
        let got = world.send("one.test", Some("bad"), Some(&good), "GET", &format!("/api/pages/{key}"), None).await;
        assert_eq!((got.status.as_u16(), got.code().as_str()), (401, "unauthorized"), "{}", got.text);
        // The owner makes the page private again, and the link opens nothing.
        let private = Some(json!({ "audience": "private" }));
        assert_eq!(world.ask(&pages.owner, "PATCH", &format!("/api/pages/{key}"), private).await.status, 200);
        assert_eq!(world.holding(&good, "GET", &format!("/api/pages/{key}"), None).await.status, 404);
        let got = world.holding(&good, "GET", "/api/page/links/opened", None).await;
        assert_eq!((got.status.as_u16(), got.code().as_str()), (403, "link_ended"), "{}", got.text);
        for token in [good, revoked_token, ended_token, other_table, edit] {
            assert!(!logged(&token), "a token was logged");
        }
    })
    .await;
}

/// The id of every member, in a list, as an owner, a subject, a team and
/// whom an agent acts for: refused, and nobody becomes a member by it.
#[tokio::test(flavor = "multi_thread")]
async fn the_id_of_every_member_is_refused() {
    over(|world| async move {
        let pages = Pages::new(&world).await;
        for field in ["audienceNamed", "audienceComment", "audienceEdit"] {
            let body = json!({ "title": "t", "audience": "named", field: [MEMBERS] });
            let got = world.ask(&pages.owner, "POST", "/api/pages", Some(body)).await;
            assert_eq!(got.status, 400, "{field}: {}", got.text);
        }
        let mut team = Caller::person("a member by a claimed team", &id("a", 21)).of_team(MEMBERS);
        let mut agent = Caller::guest("a guest", MEMBERS).agent(&id("d", 1));
        for (caller, why) in [
            (&mut Caller::person("one who claims it", MEMBERS), "subject"),
            (&mut Caller::guest("a guest who claims it", MEMBERS), "subject"),
            (&mut team, "team"),
            (&mut agent, "whom it acts for"),
        ] {
            for path in ["/api/pages", "/api/notes", "/api/boards"] {
                let got = world.ask(caller, "GET", path, None).await;
                assert_eq!(got.status, 401, "{why}: {path}: {}", got.text);
            }
            let access = AccessCaller::of(caller.principal.as_ref());
            assert!(!access.audience_ids().contains(&MEMBERS.to_owned()), "{why}");
        }
    })
    .await;
}

/// Who asks for a share operation, and what each is answered before the
/// operation looks at anything else.
fn askers(pages: &Pages) -> Vec<(Caller, u16)> {
    vec![
        (pages.owner.clone(), 200),
        (Caller::person("an editor", &id("a", 30)), 403),
        (Caller::person("an editor with the permission", &id("a", 31)).holding("pages.share"), 200),
        (Caller::person("a reader with the permission", &id("a", 32)).holding("pages.share"), 403),
        (Caller::person("a commenter", &id("a", 33)), 403),
        (Caller::person("a stranger", &id("a", 40)).holding("pages.share"), 404),
        (Caller::guest("a guest", &id("a", 41)), 404),
        (Caller::guest("a guest who edits", &id("a", 34)), 403),
        (Caller::nobody().with_link(1), 401),
        (Caller::nobody(), 401),
    ]
}

/// The operations of links, invitations and mentions, by everyone who may
/// ask (section 14.5).
#[tokio::test(flavor = "multi_thread")]
async fn whoever_may_share_a_page_runs_its_operations() {
    over(|world| async move {
        let pages = Pages::new(&world).await;
        let key = Pages::key("named");
        world.link(1, "read", ("Page", &Pages::key("public"))).await;
        for (caller, want) in askers(&pages) {
            let name = &caller.name;
            let asked = |answer: &Answer, what: &str| {
                assert_eq!(answer.status, want, "{name}: {what}: {}", answer.text);
                want == 200
            };
            let at = |path: &str| format!("/api/page/{key}/{path}");
            asked(&world.ask(&caller, "GET", &at("links"), None).await, "the links");
            asked(&world.ask(&caller, "GET", &at("invitations"), None).await, "the invitations");
            let made = world.ask(&caller, "POST", &at("links"), Some(json!({ "level": "comment" }))).await;
            let link = if asked(&made, "a link") {
                let token = made.data()["token"].as_str().unwrap().to_owned();
                assert!(token.starts_with("link_") && token.len() == 48, "{name}: {token}");
                let listed = world.ask(&caller, "GET", &at("links"), None).await;
                assert!(!listed.text.contains(&token) && !listed.text.contains(&grant_token_hash(&token)), "{name}: {}", listed.text);
                assert_eq!(listed.data()[0]["id"], made.data()["link"]["id"], "{name}: the newest first");
                assert_eq!(listed.data()[0]["createdBy"], wire(&caller.principal.as_ref().unwrap().subject));
                assert!(!logged(&token), "{name}: a token was logged");
                made.data()["link"]["id"].as_str().unwrap().to_owned()
            } else {
                world.made(&pages, &key, "comment").await.0
            };
            asked(&world.ask(&caller, "POST", &at(&format!("links/{link}/revoke")), Some(json!({}))).await, "revoking a link");
            let address = json!({ "email": format!("{}@Example.com ", name.replace(' ', ".")), "level": "read" });
            let invited = world.ask(&caller, "POST", &at("invitations"), Some(address.clone())).await;
            if asked(&invited, "an invitation") {
                assert_eq!(invited.data()["email"], format!("{}@example.com", name.replace(' ', ".")).to_lowercase());
            } else {
                assert_eq!(world.ask(&pages.owner, "POST", &at("invitations"), Some(address)).await.status, 200);
            }
            let listed = world.ask(&pages.owner, "GET", &at("invitations"), None).await;
            let invitation = listed.data()[0]["id"].as_str().unwrap().to_owned();
            let path = at(&format!("invitations/{invitation}/revoke"));
            asked(&world.ask(&caller, "POST", &path, Some(json!({}))).await, "revoking an invitation");
            // Who may share the page is told so (#1400).
            let access = world.ask(&caller, "GET", &at("access"), None).await;
            match want {
                200 | 403 => assert_eq!(access.data()["shares"], want == 200, "{name}: the access: {}", access.text),
                // The link is another page's.
                401 if caller.alone() => assert_eq!(access.status, 404, "{name}: the access: {}", access.text),
                _ => assert_eq!(access.status, want, "{name}: the access: {}", access.text),
            }
            // Whom the page mentions is for those who may edit it.
            let mentions = world.ask(&caller, "GET", &at("mentions"), None).await;
            let edits = [id("a", 20), id("a", 30), id("a", 31), id("a", 34)];
            let subject = caller.principal.as_ref().map(|person| person.subject.clone());
            let want = if subject.is_some_and(|subject| edits.contains(&subject)) { 200 } else { want };
            assert_eq!(mentions.status, want, "{name}: the mentions: {}", mentions.text);
        }
        // What no page is asked about before the caller is.
        for (body, what) in [
            (json!({ "level": "own" }), "a level the table does not have"),
            (json!({ "level": "read", "endsAt": "2020-01-01T00:00:00.000Z" }), "an end in the past"),
            (json!({}), "no level"),
        ] {
            let got = world.ask(&pages.owner, "POST", &format!("/api/page/{key}/links"), Some(body)).await;
            assert_eq!(got.status, 400, "{what}: {}", got.text);
        }
        let bad = json!({ "email": "nobody", "level": "read" });
        let got = world.ask(&pages.owner, "POST", &format!("/api/page/{key}/invitations"), Some(bad)).await;
        assert_eq!(got.status, 400, "a bad address: {}", got.text);
        // Another page's link and invitation are not this one's.
        let other = Pages::key("public");
        let (link, _) = world.made(&pages, &key, "read").await;
        let got = world.ask(&pages.owner, "POST", &format!("/api/page/{other}/links/{link}/revoke"), Some(json!({}))).await;
        assert_eq!(got.status, 404, "another page's link: {}", got.text);
        let got = world.ask(&pages.owner, "POST", &format!("/api/note/{key}/links/{link}/revoke"), Some(json!({}))).await;
        assert_eq!(got.status, 404, "another table's link: {}", got.text);
    })
    .await;
}

/// What a page in the trash was given is listed and taken back by whoever may
/// share it, and nothing new is given to it. Once it is restored, only what is
/// left opens it.
#[tokio::test(flavor = "multi_thread")]
async fn what_a_page_in_the_trash_was_given_is_taken_back() {
    over(|world| async move {
        let pages = Pages::new(&world).await;
        let key = Pages::key("named");
        // The link of the asker who has nothing else, another page's.
        world.link(1, "read", ("Page", &Pages::key("public"))).await;
        let (kept, kept_token) = world.made(&pages, &key, "read").await;
        let (link, token) = world.made(&pages, &key, "read").await;
        let (edit, edit_token) = world.made(&pages, &key, "edit").await;
        let at = |path: &str| format!("/api/page/{key}/{path}");
        let address = json!({ "email": "x@example.com", "level": "read" });
        let invited = world.ask(&pages.owner, "POST", &at("invitations"), Some(address.clone())).await;
        let invited = invited.data()["id"].as_str().unwrap().to_owned();
        world.store.exec(&format!("UPDATE page SET deleted_at = '2020-01-01T00:00:00.000Z' WHERE id = '{key}'")).await;
        // The database counts that write itself.
        let before = world.page(&key, "_version").await;
        for (path, body) in [("links", json!({ "level": "read" })), ("invitations", address)] {
            let got = world.ask(&pages.owner, "POST", &at(path), Some(body)).await;
            assert_eq!(got.status, 404, "{path} of a page in the trash: {}", got.text);
        }
        let revokes = [format!("links/{link}/revoke"), format!("links/{edit}/revoke"), format!("invitations/{invited}/revoke")];
        // Who may share it last: what the others ask changes nothing.
        for (caller, want) in askers(&pages).into_iter().rev() {
            for path in ["links", "invitations"] {
                let got = world.ask(&caller, "GET", &at(path), None).await;
                assert_eq!(got.status, want, "{}: the {path}: {}", caller.name, got.text);
            }
            for path in &revokes {
                let got = world.ask(&caller, "POST", &at(path), Some(json!({}))).await;
                assert_eq!(got.status, want, "{}: {path}: {}", caller.name, got.text);
                assert!(want != 200 || got.data()["revokedAt"].is_string(), "{}", got.text);
            }
        }
        let listed = world.ask(&pages.owner, "GET", &at("links"), None).await;
        assert_eq!(listed.data().as_array().map(Vec::len), Some(3), "{}", listed.text);
        assert_eq!(world.page(&key, "_version").await, before, "a page in the trash was written");
        world.store.exec(&format!("UPDATE page SET deleted_at = NULL WHERE id = '{key}'")).await;
        let read = format!("/api/pages/{key}");
        assert_eq!(world.holding(&token, "GET", &read, None).await.code(), "link_ended");
        let accept = Some(json!({ "token": edit_token }));
        let guest = Caller::guest("a guest", &id("a", 41));
        assert_eq!(world.ask(&guest, "POST", "/api/page/links/accept", accept).await.code(), "link_ended");
        assert_eq!(world.holding(&kept_token, "GET", &read, None).await.status, 200);
        let got = world.ask(&pages.owner, "POST", &at(&format!("links/{kept}/revoke")), Some(json!({}))).await;
        assert_eq!(got.status, 200, "{}", got.text);
        assert_eq!(world.holding(&kept_token, "GET", &read, None).await.code(), "link_ended");
    })
    .await;
}

/// A link made, revoked and accepted on a page of each audience.
#[tokio::test(flavor = "multi_thread")]
async fn a_links_life() {
    over(|world| async move {
        let pages = Pages::new(&world).await;
        for audience in ["everyone", "private", "named", "public", "inherit"] {
            let key = Pages::key(audience);
            let named = if audience == "private" { "named" } else { audience };
            for (level, list) in [("read", "audience_named"), ("comment", "audience_comment")] {
                let before: i64 = world.page(&key, "_version").await.parse().unwrap();
                let (link, token) = world.made(&pages, &key, level).await;
                assert!(world.page(&key, list).await.contains(&link), "{audience}: the {level} list");
                assert_eq!(world.page(&key, "audience").await, named, "{audience}: after a {level} link");
                assert_eq!(world.page(&key, "updated_by").await, id("a", 20), "{audience}");
                assert!(world.page(&key, "_version").await.parse::<i64>().unwrap() > before, "{audience}: the version");
                assert_eq!(world.holding(&token, "GET", &format!("/api/pages/{key}"), None).await.status, 200, "{audience}");
                let post = Some(json!({ "body": "a word" }));
                let post = world.holding(&token, "POST", &format!("/api/page/{key}/comments/post"), post).await;
                assert_eq!(post.status, if level == "read" { 403 } else { 200 }, "{audience}: {level}: {}", post.text);
                for _ in 0..2 {
                    let path = format!("/api/page/{key}/links/{link}/revoke");
                    let got = world.ask(&pages.owner, "POST", &path, Some(json!({}))).await;
                    assert_eq!(got.status, 200, "{audience}: {}", got.text);
                    assert!(got.data()["revokedAt"].is_string(), "{}", got.text);
                }
                assert!(!world.page(&key, list).await.contains(&link), "{audience}: the {level} list, revoked");
                assert_eq!(world.page(&key, "audience").await, named, "{audience}: revoked");
                assert_eq!(world.holding(&token, "GET", &format!("/api/pages/{key}"), None).await.code(), "link_ended");
            }
            // An edit link waits for a person.
            if audience == "private" {
                let reset = Some(json!({ "audience": "private" }));
                assert_eq!(world.ask(&pages.owner, "PATCH", &format!("/api/pages/{key}"), reset).await.status, 200);
            }
            let (link, token) = world.made(&pages, &key, "edit").await;
            assert_eq!(world.page(&key, "audience").await, named, "{audience}: after an edit link");
            for list in ["audience_named", "audience_comment", "audience_edit"] {
                assert!(!world.page(&key, list).await.contains(&link), "{audience}: an edit link is in no list");
            }
            let accept = |token: &str| Some(json!({ "token": token }));
            let path = "/api/page/links/accept";
            let guest = Caller::guest("a guest", &id("a", 41));
            assert_eq!(world.holding(&token, "POST", path, accept(&token)).await.code(), "sign_in_required");
            // What it opens is told to a person who has not accepted it, and
            // to its page's owner, and accepts nothing (#1401).
            let opened = "/api/page/links/opened";
            assert_eq!(world.holding(&token, "GET", opened, None).await.code(), "sign_in_required");
            for who in [&guest, &pages.owner] {
                let who = credential(who.principal.as_ref().unwrap());
                let got = world.send("one.test", Some(&who), Some(&token), "GET", opened, None).await;
                assert_eq!(got.data(), json!({ "targetType": "Page", "targetId": wire(&key), "level": "edit" }), "{audience}: {}", got.text);
                let got = world.send("one.test", Some(&who), Some(&token), "GET", "/api/note/links/opened", None).await;
                assert_eq!(got.code(), "link_ended", "{audience}: another table's: {}", got.text);
                for (sql, back) in [
                    ("audience = 'private'", format!("audience = '{named}'")),
                    ("deleted_at = '2020-01-01T00:00:00.000Z'", "deleted_at = NULL".to_owned()),
                ] {
                    world.store.exec(&format!("UPDATE page SET {sql} WHERE id = '{key}'")).await;
                    let got = world.send("one.test", Some(&who), Some(&token), "GET", opened, None).await;
                    assert_eq!(got.code(), "link_ended", "{audience}: {sql}: {}", got.text);
                    world.store.exec(&format!("UPDATE page SET {back} WHERE id = '{key}'")).await;
                }
            }
            assert_eq!(world.ask(&Caller::nobody(), "POST", path, accept(&token)).await.status, 401);
            // Only a person accepts, whomever an agent's run acts for and
            // whatever it sends.
            for agent in [guest.clone().agent(&id("d", 1)), pages.owner.clone().agent(&id("d", 1)), guest.clone().agent("a run")] {
                for sent in [token.as_str(), "nonsense"] {
                    let got = world.ask(&agent, "POST", path, accept(sent)).await;
                    assert_eq!((got.status.as_u16(), got.code().as_str()), (403, "forbidden"), "{}: {}", agent.name, got.text);
                }
            }
            for list in ["audience_named", "audience_comment", "audience_edit"] {
                assert!(!world.page(&key, list).await.contains(&id("a", 41)), "{audience}: a run accepted for the guest");
            }
            for times in 1..=2 {
                let got = world.ask(&guest, "POST", path, accept(&token)).await;
                assert_eq!(got.status, 200, "{audience}: accepting {times}: {}", got.text);
                assert_eq!(got.data(), json!({ "targetType": "Page", "targetId": got.data()["targetId"], "level": "edit" }));
                assert_eq!(world.page(&key, "audience_edit").await.matches(&id("a", 41)).count(), 1, "{audience}: once");
            }
            assert_eq!(world.page(&key, "audience").await, named, "{audience}: accepted");
            let change = Some(json!({ "title": "by the guest" }));
            assert_eq!(world.ask(&guest, "PATCH", &format!("/api/pages/{key}"), change.clone()).await.status, 200, "{audience}");
            let revoke = format!("/api/page/{key}/links/{link}/revoke");
            assert_eq!(world.ask(&pages.owner, "POST", &revoke, Some(json!({}))).await.status, 200);
            assert_eq!(world.ask(&guest, "PATCH", &format!("/api/pages/{key}"), change).await.status, 200, "{audience}: stays");
            assert_eq!(world.ask(&guest, "POST", path, accept(&token)).await.code(), "link_ended", "{audience}: revoked");
            // A link that only reads is accepted and changes nothing.
            let (_, reads) = world.made(&pages, &key, "read").await;
            let before = world.page(&key, "_version").await;
            assert_eq!(world.ask(&guest, "POST", path, accept(&reads)).await.data()["level"], "read");
            assert_eq!(world.page(&key, "_version").await, before);
            // Another table's operation knows nothing of the page's link.
            let got = world.ask(&guest, "POST", "/api/note/links/accept", accept(&reads)).await;
            assert_eq!((got.status.as_u16(), got.code().as_str()), (403, "link_ended"), "{}", got.text);
            assert!(!logged(&token) && !logged(&reads), "a token was logged");
        }
        let links = || world.text("SELECT CAST(COUNT(*) AS TEXT) FROM share_link");
        let before = links().await;
        world.store.refuse_changes().await;
        let path = format!("/api/page/{}/links", Pages::key("named"));
        let got = world.ask(&pages.owner, "POST", &path, Some(json!({ "level": "read" }))).await;
        assert_ne!(got.status, 200, "{}", got.text);
        assert_eq!(links().await, before, "a list the page refused leaves no link");
        // The log these tests search for tokens is the server's.
        assert!(logged("refused"), "the server's log is kept");
    })
    .await;
}

/// A page its owner made private is closed to whoever its lists and links
/// name, until the owner shares it again, and then to all but whom it is
/// shared with (#1360).
#[tokio::test(flavor = "multi_thread")]
async fn a_private_page_is_closed() {
    over(|world| async move {
        let pages = Pages::new(&world).await;
        let key = Pages::key("named");
        let (page, share) = (format!("/api/pages/{key}"), format!("/api/page/{key}"));
        let accept = |token: &str| Some(json!({ "token": token }));
        let open = || async {
            let sql = "SELECT CAST((SELECT COUNT(*) FROM share_link WHERE revoked_at IS NULL) + (SELECT COUNT(*) FROM invitation WHERE revoked_at IS NULL AND accepted_at IS NULL) AS TEXT)";
            world.text(sql).await.unwrap()
        };
        // Those of another page, and an accepted invitation of this one, are
        // never touched.
        let other = Pages::key("everyone");
        let (_, elsewhere) = world.made(&pages, &other, "read").await;
        let there = Some(json!({ "level": "read", "email": "other@example.com" }));
        assert_eq!(world.ask(&pages.owner, "POST", &format!("/api/page/{other}/invitations"), there).await.status, 200);
        let taken = Some(json!({ "level": "read", "email": "taken@example.com" }));
        assert_eq!(world.ask(&pages.owner, "POST", &format!("{share}/invitations"), taken).await.status, 200);
        world.store.exec("UPDATE invitation SET accepted_at = '2020-01-01T00:00:00.000Z' WHERE email = 'taken@example.com'").await;
        let bo = Caller::person("bo", &id("a", 61));
        let cy = Caller::guest("cy", &id("a", 62));
        // Every list names bo.
        let set = |audience: &str| {
            let ids = Store::list(&[id("a", 61)]);
            format!("UPDATE page SET audience = '{audience}', audience_named = {ids}, audience_comment = {ids}, audience_edit = {ids} WHERE id = '{key}'")
        };
        let close = || Some(json!({ "audience": "private" }));
        let lists = || async { [world.page(&key, "audience_named").await, world.page(&key, "audience_comment").await, world.page(&key, "audience_edit").await] };
        for (how, level) in [("links", "read"), ("links", "comment"), ("links", "edit"), ("invitations", "read"), ("invitations", "edit")] {
            world.store.exec(&set("named")).await;
            assert_eq!(world.ask(&bo, "GET", &page, None).await.status, 200, "shared with bo");
            let (_, edit) = world.made(&pages, &key, "edit").await;
            let (read_link, read) = world.made(&pages, &key, "read").await;
            let (_, comment) = world.made(&pages, &key, "comment").await;
            let before = json!({ "level": "edit", "email": "before@example.com" });
            let before = world.ask(&pages.owner, "POST", &format!("{share}/invitations"), Some(before)).await;
            assert_eq!(before.status, 200, "{}", before.text);
            let before_id = before.data()["id"].clone();
            let version = || async { world.page(&key, "_version").await.parse::<i64>().unwrap() };
            let shared = version().await;
            assert_eq!(world.ask(&pages.owner, "PATCH", &page, close()).await.status, 200);
            // What one write of an audience adds to the version: on SQLite
            // the trigger that resolves it counts too.
            let one_write = version().await - shared;

            // Neither a link from before nor who holds it opens anything.
            let before = (world.page(&key, "_version").await, lists().await);
            for (who, token) in [(&cy, &edit), (&cy, &read), (&bo, &edit), (&bo, &comment)] {
                let got = world.ask(who, "POST", "/api/page/links/accept", accept(token)).await;
                assert_eq!((got.status.as_u16(), got.code().as_str()), (403, "link_ended"), "{}: {}", who.name, got.text);
            }
            // The owner's own changes nothing either, and says so.
            for token in [&edit, &read] {
                let got = world.ask(&pages.owner, "POST", "/api/page/links/accept", accept(token)).await;
                assert_eq!(got.status, 200, "{}", got.text);
            }
            assert_eq!(world.page(&key, "audience").await, "private");
            assert_eq!((world.page(&key, "_version").await, lists().await), before, "nothing is written");
            for who in [&bo, &cy] {
                assert_eq!(world.ask(who, "GET", &page, None).await.status, 404, "{} reads nothing", who.name);
            }
            assert_eq!(world.holding(&read, "GET", &page, None).await.status, 404);

            // Revoked, a link leaves the list, and the page stays closed.
            let revoke = format!("{share}/links/{read_link}/revoke");
            assert_eq!(world.ask(&pages.owner, "POST", &revoke, Some(json!({}))).await.status, 200);
            assert!(!world.page(&key, "audience_named").await.contains(&read_link));
            assert_eq!(world.page(&key, "audience").await, "private");

            // The owner shares the page again, in one write of it.
            let closed = version().await;
            let body = match how {
                "links" => json!({ "level": level }),
                _ => json!({ "level": level, "email": format!("{level}@example.com") }),
            };
            let got = world.ask(&pages.owner, "POST", &format!("{share}/{how}"), Some(body)).await;
            assert_eq!(got.status, 200, "{how} {level}: {}", got.text);
            assert_eq!(world.page(&key, "audience").await, "named", "{how} {level}");
            assert!((1..=one_write).contains(&(version().await - closed)), "{how} {level}: one write");
            assert_eq!(world.page(&key, "updated_by").await, id("a", 20));
            assert!(lists().await.iter().all(|list| !list.contains(&id("a", 61))), "{how} {level}: every list is emptied");
            assert_eq!(world.ask(&bo, "GET", &page, None).await.status, 404, "{how} {level}: bo is not back");
            // What was given of the page before is revoked, and what opened
            // it is not; the other page's two stay.
            assert_eq!(open().await, "3", "{how} {level}");
            let kept = world.ask(&pages.owner, "GET", &format!("{share}/invitations"), None).await.data();
            let kept = kept.as_array().unwrap().iter().find(|kept| kept["id"] == before_id).unwrap();
            assert!(kept["revokedAt"].is_string(), "{how} {level}: the invitation from before: {kept}");
            for token in [&edit, &read, &comment] {
                for who in [&cy, &pages.owner] {
                    let got = world.ask(who, "POST", "/api/page/links/accept", accept(token)).await;
                    assert_eq!((got.status.as_u16(), got.code().as_str()), (403, "link_ended"), "{}: {}", who.name, got.text);
                }
                assert_eq!(world.holding(token, "GET", &page, None).await.code(), "link_ended");
            }
            assert_eq!(world.holding(&elsewhere, "GET", &format!("/api/pages/{other}"), None).await.status, 200);
            if how == "links" && level != "edit" {
                let token = got.data()["token"].as_str().unwrap().to_owned();
                assert_eq!(world.holding(&token, "GET", &page, None).await.status, 200, "{level}: the new link reads it");
            }
        }
        // An invitation to an address that has one is the one that stays.
        let twice = |level: &str| Some(json!({ "level": level, "email": "twice@example.com" }));
        let first = world.ask(&pages.owner, "POST", &format!("{share}/invitations"), twice("read")).await.data()["id"].clone();
        assert_eq!(world.ask(&pages.owner, "PATCH", &page, close()).await.status, 200);
        let again = world.ask(&pages.owner, "POST", &format!("{share}/invitations"), twice("comment")).await.data();
        assert_eq!((&again["id"], &again["revokedAt"]), (&first, &Value::Null), "{again}");
        assert_eq!(open().await, "3");
        // The owner who says themselves who may read revokes nothing.
        world.store.exec(&set("private")).await;
        let named = Some(json!({ "audience": "named" }));
        assert_eq!(world.ask(&pages.owner, "PATCH", &page, named).await.status, 200);
        assert_eq!(open().await, "3");
        // The owner who accepts their own link is not put in a list.
        let (_, edit) = world.made(&pages, &key, "edit").await;
        let before = (world.page(&key, "_version").await, lists().await);
        assert_eq!(world.ask(&pages.owner, "POST", "/api/page/links/accept", accept(&edit)).await.status, 200);
        assert_eq!((world.page(&key, "_version").await, lists().await), before);

        // A page that refuses the write keeps no link and no invitation.
        world.store.exec(&set("private")).await;
        let kept = || async {
            let sql = "SELECT CAST((SELECT COUNT(*) FROM share_link) + (SELECT COUNT(*) FROM invitation) AS TEXT)";
            world.text(sql).await
        };
        let before = kept().await;
        world.store.refuse_changes().await;
        for (path, body) in [("links", json!({ "level": "edit" })), ("invitations", json!({ "level": "read", "email": "new@example.com" }))] {
            let got = world.ask(&pages.owner, "POST", &format!("{share}/{path}"), Some(body)).await;
            assert_ne!(got.status, 200, "{path}: {}", got.text);
        }
        assert_eq!(kept().await, before);
        assert_eq!(world.page(&key, "audience").await, "private");
    })
    .await;
}

/// An invitation says nothing of whether its address has an account, and an
/// address holds one open invitation to a page (section 14.6).
#[tokio::test(flavor = "multi_thread")]
async fn an_invitations_life() {
    over(|world| async move {
        let pages = Pages::new(&world).await;
        let key = Pages::key("private");
        world.store.exec(&format!("INSERT INTO person (id, email, name) VALUES ('{}', 'known@example.com', 'K')", id("a", 50))).await;
        let path = format!("/api/page/{key}/invitations");
        let invite = |email: &str, level: &str| Some(json!({ "email": email, "level": level }));
        let mut shapes = Vec::new();
        for email in ["known@example.com", "unknown@example.com"] {
            let got = world.ask(&pages.owner, "POST", &path, invite(email, "read")).await;
            assert_eq!(got.status, 200, "{}", got.text);
            let mut said = got.data();
            for own in ["id", "email", "createdAt"] {
                said.as_object_mut().unwrap().remove(own);
            }
            shapes.push(said);
        }
        assert_eq!(shapes[0], shapes[1], "an address with an account answers as one without");
        assert_eq!(world.page(&key, "audience").await, "named", "an invitation opens a private page");
        assert_eq!(world.page(&key, "effective_audience").await.matches('-').count(), 4, "to its owner alone, so far");
        let again = world.ask(&pages.owner, "POST", &path, invite(" Known@Example.COM", "edit")).await;
        assert_eq!(again.status, 200, "{}", again.text);
        assert_eq!(again.data()["level"], "edit");
        let listed = world.ask(&pages.owner, "GET", &path, None).await.data();
        assert_eq!(listed.as_array().unwrap().len(), 2, "inviting twice updates: {listed}");
        let invitation = again.data()["id"].as_str().unwrap().to_owned();
        let accepted = "UPDATE invitation SET accepted_at = '2020-01-01T00:00:00.000Z' WHERE email = 'known@example.com'";
        world.store.exec(accepted).await;
        let got = world.ask(&pages.owner, "POST", &format!("{path}/{invitation}/revoke"), Some(json!({}))).await;
        assert_eq!(got.status, 409, "an accepted one: {}", got.text);
        let fresh = world.ask(&pages.owner, "POST", &path, invite("known@example.com", "read")).await;
        assert_eq!(fresh.status, 200, "{}", fresh.text);
        assert_ne!(fresh.data()["id"], invitation.as_str(), "an accepted one is not open");
        for _ in 0..2 {
            let open = fresh.data()["id"].as_str().unwrap().to_owned();
            let got = world.ask(&pages.owner, "POST", &format!("{path}/{open}/revoke"), Some(json!({}))).await;
            assert!(got.status == 200 && got.data()["revokedAt"].is_string(), "{}", got.text);
        }
    })
    .await;
}
