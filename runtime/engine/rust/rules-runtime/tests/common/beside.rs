//! Published types that point at the tables of a service a build deploys in
//! the same database (#1325). `pages-db` is that service: its tables are
//! made by its own plans, from the binary a runtime environment carries,
//! and its rows are written by plain SQL, as another server's repositories
//! write them. `records-db` is published beside it.

use std::sync::atomic::{AtomicBool, Ordering};

use serde_json::{json, Value};
use superschematic_rules::{Caller, Code};
use superschematic_rules_handler::access::system_caller;
use superschematic_rules_runtime::{Binaries, Drain, Publish, Runtime};

use super::audience::{
    create, does, get, host, http as ask_http, lacks, refused, text, unseen, update, uuid,
};
use super::rowfeatures::publish;
use super::{key, planned, run, scalars, Clock};

/// The database a scenario runs on, as the compiled service's own server
/// and deploy reach it.
pub trait Site {
    fn postgres(&self) -> bool;
    /// The host of a runtime over the database, as another server opens it.
    fn open(&self) -> Runtime;
    /// The database as the migration runner names it.
    fn url(&self) -> String;
    /// Runs statements in one transaction, or says why they failed.
    fn run(&self, statements: &str) -> Result<(), String>;
    /// The rows of a query of one text column.
    fn read(&self, query: &str) -> Vec<String>;
}

const LEVELS: [&str; 3] = ["read", "comment", "edit"];

/// `pages-db`: pages in a tree, each with the audience of the page above it
/// unless it has its own, in a space anyone reads. `more` are fields a
/// version of it has beside the ones the published types need.
fn pages(more: &[Value]) -> Value {
    let field = |name: &str, of: &str| json!({"name": name, "typeRef": {"name": of}});
    let mut fields = vec![
        key(),
        json!({"name": "owner", "typeRef": {"name": "Identity.UUID"}, "required": true}),
        json!({"name": "title", "typeRef": {"name": "string"}, "required": true}),
        json!({"name": "parent", "typeRef": {"name": "Page"}, "relation": {"type": "Page", "onDelete": "CASCADE"}}),
        json!({"name": "space", "typeRef": {"name": "Space"}, "relation": {"type": "Space", "onDelete": "SET NULL"}}),
        field("deletedAt", "Temporal.DateTime"),
    ];
    fields.extend(more.iter().cloned());
    json!({"name": "pages-db", "kind": "DB", "scalars": scalars(), "types": {
        "Page": {"name": "Page", "role": "DBTable",
            "audience": {"owner": "owner", "inheritFrom": "parent", "levels": LEVELS},
            "fields": fields},
        "Space": {"name": "Space", "role": "DBTable",
            "fields": [key(), {"name": "name", "typeRef": {"name": "string"}, "required": true}]}
    }})
}

fn field(name: &str, of: &str) -> Value {
    json!({"name": name, "typeRef": {"name": of}})
}

/// `records-db`: a record goes with its page and has its audience, a pin
/// outlives its page, a hold keeps it, and a link is a reference to it.
fn records() -> Value {
    let to = |target: &str, on_delete: &str| json!({"name": target.to_lowercase(), "typeRef": {"name": target}, "relation": {"type": target, "onDelete": on_delete}});
    let owner = || json!({"name": "owner", "typeRef": {"name": "Identity.UUID"}, "required": true});
    let title = || json!({"name": "title", "typeRef": {"name": "string"}, "required": true});
    json!({"name": "records-db", "kind": "DB", "scalars": scalars(), "types": {
        "Record": {"name": "Record", "role": "DBTable",
            "audience": {"owner": "owner", "inheritFrom": "page", "levels": LEVELS},
            "searchable": {"title": "title", "queue": "Indexing"},
            "fields": [key(), owner(), title(), to("Page", "CASCADE")]},
        "Pin": {"name": "Pin", "role": "DBTable", "fields": [key(), title(), to("Page", "SET NULL")]},
        "Hold": {"name": "Hold", "role": "DBTable", "fields": [key(), title(), to("Page", "RESTRICT")]},
        "Link": {"name": "Link", "role": "DBTable",
            "rowReferences": {"tables": ["Page", "Record"], "cleared": "Cleared"},
            "fields": [key(), title()]},
        "Indexing": {"name": "Indexing", "role": "EmbeddedStruct", "queue": {"retries": 1}, "fields": []},
        "Cleared": {"name": "Cleared", "role": "EmbeddedStruct", "queue": {"retries": 1}, "fields": []}
    }})
}

fn person(n: u128) -> Caller {
    Caller::new(uuid(n), Vec::<String>::new())
}

/// A key as its column's text holds it.
fn column(n: u128) -> String {
    uuid::Uuid::from_u128((0x4000_u128 << 64) | (0x8000_u128 << 48) | n).to_string()
}

const ANN: u128 = 0xa1;
const BEN: u128 = 0xb2;
const CAL: u128 = 0xc3;

/// The pages: Ann's, which Ben reads and Cal edits, with one under it that
/// has the same audience; one Ann keeps; and Ben's own.
const SHARED: u128 = 1;
const UNDER: u128 = 2;
const KEPT: u128 = 3;
const BENS: u128 = 4;
const SPACE: u128 = 0x5a;

fn dialect(site: &dyn Site) -> &'static str {
    if site.postgres() {
        "postgres"
    } else {
        "sqlite"
    }
}

/// Deploys `pages-db` as its build does: the plan from the model the
/// database records of it, applied by the runner.
fn deploy(site: &dyn Site, binaries: &Binaries, document: &Value) {
    let state = if site.postgres() {
        "SELECT coalesce(to_regclass('superschematic_schema_state')::text, '')"
    } else {
        "SELECT name FROM sqlite_schema WHERE name = 'superschematic_schema_state'"
    };
    let recorded = if site.read(state).iter().any(|name| !name.is_empty()) {
        site.read("SELECT model FROM superschematic_schema_state WHERE service = 'pages-db'")
    } else {
        Vec::new()
    };
    let from = recorded.first().map_or(Value::Null, |model| {
        serde_json::from_str(model).expect("the recorded model")
    });
    let plan = planned(
        binaries,
        dialect(site),
        std::slice::from_ref(document),
        from,
    )
    .plan;
    run(
        &binaries.migrate,
        &["apply", "--plan", "-", "--database-url", &site.url()],
        plan.to_string().as_bytes(),
    );
}

/// A list of keys as SQL writes one.
fn list(site: &dyn Site, ids: &[u128]) -> String {
    let ids: Vec<String> = ids.iter().map(|n| column(*n)).collect();
    if site.postgres() {
        format!("'{{{}}}'::uuid[]", ids.join(","))
    } else {
        format!("'{}'", json!(ids))
    }
}

fn sql(site: &dyn Site, statement: &str) {
    site.run(statement)
        .unwrap_or_else(|error| panic!("{statement}: {error}"));
}

/// A database of both services, with a runtime that serves the published
/// one.
struct Both<'a> {
    site: &'a dyn Site,
    binaries: &'a Binaries,
    clock: Clock,
    runtime: Runtime,
}

impl<'a> Both<'a> {
    fn open(site: &'a dyn Site, binaries: &'a Binaries, compiled: &Value) -> Both<'a> {
        deploy(site, binaries, compiled);
        sql(
            site,
            &format!(
                "INSERT INTO space (id, name) VALUES ('{}', 'plans')",
                column(SPACE)
            ),
        );
        for (n, title, owner, more, values) in [
            (
                SHARED,
                "Shared",
                ANN,
                "audience, audience_named, audience_edit",
                format!("'named', {}, {}", list(site, &[BEN]), list(site, &[CAL])),
            ),
            (
                UNDER,
                "Under",
                ANN,
                "audience, parent_id",
                format!("'inherit', '{}'", column(SHARED)),
            ),
            (KEPT, "Kept", ANN, "audience", "'private'".to_owned()),
            (BENS, "Bens", BEN, "audience", "'private'".to_owned()),
        ] {
            sql(
                site,
                &format!(
                    "INSERT INTO page (id, title, owner, space_id, {more}) VALUES ('{}', '{title}', '{}', '{}', {values})",
                    column(n),
                    column(owner),
                    column(SPACE)
                ),
            );
        }
        let clock = Clock::now();
        let mut runtime = host(&|| site.open(), binaries, &clock)
            .with_drain(Drain::WhenAsked)
            .with_beside(vec![compiled.clone()])
            .expect("the compiled service's documents");
        publish(&mut runtime, records());
        Both {
            site,
            binaries,
            clock,
            runtime,
        }
    }

    /// Another server of the environment, given none of the compiled
    /// service's documents.
    fn another(&self) -> Runtime {
        host(&|| self.site.open(), self.binaries, &self.clock).with_drain(Drain::WhenAsked)
    }

    /// A row of a published type about a page, made by a caller.
    fn make(&mut self, caller: &Caller, type_name: &str, title: &str, page: u128) -> String {
        let made = does(
            &mut self.runtime,
            caller,
            about(type_name, title, caller, page),
        );
        text(&made["id"])
    }

    /// The titles of the rows of a type a filter keeps for a caller.
    fn titles(&mut self, caller: &Caller, type_name: &str, filter: Value) -> Vec<String> {
        titles(&mut self.runtime, caller, type_name, filter)
    }

    fn sql(&self, statement: &str) {
        sql(self.site, statement);
    }
}

fn about(type_name: &str, title: &str, caller: &Caller, page: u128) -> Value {
    let mut data = json!({"title": title, "pageId": uuid(page)});
    if type_name == "Record" {
        data["owner"] = json!(super::audience::of(caller));
    }
    create(type_name, data)
}

fn titles(runtime: &mut Runtime, caller: &Caller, type_name: &str, filter: Value) -> Vec<String> {
    let page = does(
        runtime,
        caller,
        json!({"kind": "list", "type": type_name, "filter": filter, "sort": [{"field": "title"}]}),
    );
    page["items"]
        .as_array()
        .expect("items")
        .iter()
        .map(|row| text(&row["title"]))
        .collect()
}

fn titled(title: &str) -> Value {
    json!({"page": {"title": {"eq": title}}})
}

/// A caller points at the pages they read and at no other, reads through a
/// relation what they read of its page, and a published row that inherits
/// its page's audience goes with it as the compiled service changes it.
pub fn rows_answer_as_their_page_says(site: &dyn Site, binaries: &Binaries) {
    let mut at = Both::open(site, binaries, &pages(&[]));
    let (ann, ben, cal) = (person(ANN), person(BEN), person(CAL));

    // A page the caller may not read is one that is not there, on a create
    // and on an update.
    for (type_name, caller) in [("Record", &ben), ("Pin", &ben)] {
        unseen(
            &mut at.runtime,
            caller,
            &uuid(KEPT),
            &about(type_name, "x", caller, KEPT),
        );
    }
    let bens = at.make(&ben, "Pin", "ben's", SHARED);
    let to_kept = json!({"pageId": uuid(KEPT)});
    unseen(
        &mut at.runtime,
        &ben,
        &uuid(KEPT),
        &update("Pin", &bens, to_kept),
    );
    does(
        &mut at.runtime,
        &ben,
        update("Pin", &bens, json!({"pageId": uuid(BENS)})),
    );

    // A filter through the relation, and through the page's own, says
    // nothing of a page the caller does not read.
    at.make(&ann, "Pin", "kept", KEPT);
    at.make(&ann, "Pin", "shared", SHARED);
    assert_eq!(at.titles(&ann, "Pin", titled("Kept")), ["kept"]);
    assert!(at.titles(&ben, "Pin", titled("Kept")).is_empty());
    assert_eq!(at.titles(&ben, "Pin", titled("Bens")), ["ben's"]);
    let plans = json!({"page": {"space": {"name": {"eq": "plans"}}}});
    assert_eq!(at.titles(&ann, "Pin", plans.clone()), ["kept", "shared"]);
    assert_eq!(at.titles(&ben, "Pin", plans), ["ben's", "shared"]);
    let above = json!({"page": {"parent": {"title": {"eq": "Shared"}}}});
    at.make(&ann, "Pin", "under", UNDER);
    assert_eq!(at.titles(&cal, "Pin", above), ["under"]);

    // A record has its page's audience, at its levels.
    let shared = at.make(&ann, "Record", "a", SHARED);
    let under = at.make(&ann, "Record", "b", UNDER);
    let kept = at.make(&ann, "Record", "c", KEPT);
    assert_eq!(at.titles(&ben, "Record", Value::Null), ["a", "b"]);
    assert_eq!(at.titles(&ann, "Record", Value::Null), ["a", "b", "c"]);
    unseen(&mut at.runtime, &ben, &kept, &get("Record", &kept));
    let retitle = |id: &str| update("Record", id, json!({"title": "a"}));
    lacks(&mut at.runtime, &ben, "edit", retitle(&shared));
    does(&mut at.runtime, &cal, retitle(&shared));

    // The compiled service takes the page from its readers.
    at.sql(&format!(
        "UPDATE page SET audience = 'private' WHERE id = '{}'",
        column(SHARED)
    ));
    assert!(at.titles(&ben, "Record", Value::Null).is_empty());
    unseen(&mut at.runtime, &ben, &under, &get("Record", &under));
    unseen(
        &mut at.runtime,
        &ben,
        &uuid(SHARED),
        &about("Pin", "x", &ben, SHARED),
    );
    // It moves a page under another, whose audience the page then has.
    at.sql(&format!(
        "UPDATE page SET parent_id = '{}' WHERE id = '{}'",
        column(BENS),
        column(UNDER)
    ));
    assert_eq!(at.titles(&ben, "Record", Value::Null), ["b"]);
    assert_eq!(at.titles(&cal, "Record", Value::Null), Vec::<String>::new());
    // Gives one to everyone.
    at.sql(&format!(
        "UPDATE page SET audience = 'everyone' WHERE id = '{}'",
        column(KEPT)
    ));
    assert_eq!(at.titles(&cal, "Record", Value::Null), ["c"]);
    assert_eq!(at.titles(&ben, "Pin", titled("Kept")), ["kept"]);
}

/// A page its server deletes softly is not there to point at or to filter
/// by, and the rows that point at it stay; one it deletes takes, frees or
/// keeps the published rows, as each relation says.
pub fn a_deleted_page_leaves_what_each_relation_says(site: &dyn Site, binaries: &Binaries) {
    let mut at = Both::open(site, binaries, &pages(&[]));
    let ann = person(ANN);
    let record = at.make(&ann, "Record", "record", UNDER);
    let pin = at.make(&ann, "Pin", "pin", UNDER);
    let hold = at.make(&ann, "Hold", "hold", UNDER);

    let now = if site.postgres() {
        "now()"
    } else {
        "'2026-01-01T00:00:00.000Z'"
    };
    let under = column(UNDER);
    at.sql(&format!(
        "UPDATE page SET deleted_at = {now} WHERE id = '{under}'"
    ));
    unseen(
        &mut at.runtime,
        &ann,
        &uuid(UNDER),
        &about("Pin", "x", &ann, UNDER),
    );
    assert!(at.titles(&ann, "Pin", titled("Under")).is_empty());
    assert_eq!(
        does(&mut at.runtime, &ann, get("Pin", &pin))["pageId"],
        json!(uuid(UNDER))
    );
    // The record stays with the audience its page had.
    assert_eq!(at.titles(&ann, "Record", Value::Null), ["record"]);
    assert_eq!(at.titles(&person(BEN), "Record", Value::Null), ["record"]);
    at.sql(&format!(
        "UPDATE page SET deleted_at = NULL WHERE id = '{under}'"
    ));
    assert_eq!(at.titles(&ann, "Pin", titled("Under")), ["pin"]);

    // The hold keeps the page, and the page above it, which it goes with.
    let delete = |n: u128| format!("DELETE FROM page WHERE id = '{}'", column(n));
    for n in [UNDER, SHARED] {
        let kept = site.run(&delete(n)).expect_err("a held page");
        assert!(kept.to_lowercase().contains("foreign key"), "{kept}");
    }
    does(
        &mut at.runtime,
        &ann,
        json!({"kind": "delete", "type": "Hold", "id": hold}),
    );
    at.sql(&delete(SHARED));
    let gone = refused(&mut at.runtime, &ann, get("Record", &record));
    assert_eq!(gone.code, Code::NotFound, "{gone:?}");
    assert_eq!(
        does(&mut at.runtime, &ann, get("Pin", &pin))["pageId"],
        Value::Null
    );
}

fn row(type_name: &str, id: &str) -> Value {
    json!({"table": type_name, "key": id})
}

fn points(kind: &str, link: &str, to: Value) -> Value {
    json!({"kind": kind, "type": "Link", "id": link, "to": to})
}

fn keys(rows: &Value, member: &str) -> Vec<String> {
    let mut keys: Vec<String> = rows
        .as_array()
        .unwrap_or_else(|| panic!("{rows} is no list"))
        .iter()
        .map(|row| text(row.pointer(member).expect("a key")))
        .collect();
    keys.sort();
    keys
}

/// A reference to a page is given to who reads the page, the page's
/// backlinks are the one thing asked of it, over every way to ask, and the
/// delete of the page clears the references to it.
pub fn a_page_is_referenced_and_has_backlinks(site: &dyn Site, binaries: &Binaries) {
    let mut at = Both::open(site, binaries, &pages(&[]));
    let (ann, ben) = (person(ANN), person(BEN));
    let link = text(&does(&mut at.runtime, &ann, create("Link", json!({"title": "l"})))["id"]);
    for page in [SHARED, KEPT] {
        does(
            &mut at.runtime,
            &ann,
            points("addReference", &link, row("Page", &uuid(page))),
        );
    }
    let held = json!({"kind": "references", "type": "Link", "id": link});
    let mut both = vec![uuid(SHARED), uuid(KEPT)];
    both.sort();
    let to = |rows: &Value| keys(rows, "/to/key");
    assert_eq!(to(&does(&mut at.runtime, &ann, held.clone())), both);
    assert_eq!(
        to(&does(&mut at.runtime, &ben, held.clone())),
        [uuid(SHARED)]
    );
    unseen(
        &mut at.runtime,
        &ben,
        &uuid(KEPT),
        &points("addReference", &link, row("Page", &uuid(KEPT))),
    );

    // Who reads the page reads what points at it, and no one else.
    let backlinks = |page: u128| json!({"kind": "backlinks", "type": "Page", "id": uuid(page)});
    for caller in [&ann, &ben] {
        let linked = does(&mut at.runtime, caller, backlinks(SHARED));
        assert_eq!(keys(&linked["items"], "/key"), [link.as_str()]);
    }
    unseen(&mut at.runtime, &ben, &uuid(KEPT), &backlinks(KEPT));
    let path = |page: u128| format!("/schemas/Page/instances/{}/backlinks", uuid(page));
    let answer = ask_http(&mut at.runtime, &ben, ("GET", &path(SHARED)), None, &[]);
    assert_eq!(answer.status, 200, "{:?}", answer.json());
    assert_eq!(
        keys(&answer.json()["data"]["items"], "/key"),
        [link.as_str()]
    );
    let answer = ask_http(&mut at.runtime, &ben, ("GET", &path(KEPT)), None, &[]);
    assert_eq!(answer.status, 404, "{:?}", answer.json());
    let mut call = |id: u128| {
        let arguments = json!({"id": uuid(id)});
        at.runtime
            .call_tool(
                &ben,
                "page_backlinks",
                arguments.as_object().expect("arguments"),
            )
            .expect("the tools")
            .expect("the tool")
    };
    assert_eq!(
        keys(&call(SHARED).expect("backlinks")["items"], "/key"),
        [link.as_str()]
    );
    assert_eq!(call(KEPT).expect_err("unread").code, Code::NotFound);

    at.sql(&format!("DELETE FROM page WHERE id = '{}'", column(SHARED)));
    at.runtime.run_due().expect("the background");
    assert_eq!(to(&does(&mut at.runtime, &ann, held)), [uuid(KEPT)]);
}

/// A search finds the published rows, each held to its page's audience, and
/// no page.
pub fn a_search_finds_published_rows(site: &dyn Site, binaries: &Binaries) {
    let mut at = Both::open(site, binaries, &pages(&[]));
    let (ann, ben, cal) = (person(ANN), person(BEN), person(CAL));
    let shared = at.make(&ann, "Record", "oak shared", SHARED);
    let kept = at.make(&ann, "Record", "oak kept", KEPT);
    at.runtime.run_due().expect("the background");
    let search = json!({"kind": "search", "q": "oak"});
    let mut found = |caller: &Caller| {
        keys(
            &does(&mut at.runtime, caller, search.clone())["items"],
            "/key",
        )
    };
    let mut both = vec![shared.clone(), kept];
    both.sort();
    assert_eq!(found(&ann), both);
    assert_eq!(found(&ben), [shared.as_str()]);
    let of_pages = json!({"kind": "search", "q": "Shared", "tables": ["Page"]});
    let refusal = refused(&mut at.runtime, &ann, of_pages);
    assert_eq!(refusal.code, Code::InvalidArgument, "{refusal:?}");
    // The page's audience is the index's too, as it changes.
    at.sql(&format!(
        "UPDATE page SET audience = 'private' WHERE id = '{}'",
        column(SHARED)
    ));
    at.runtime.run_due().expect("the background");
    let mut found = |caller: &Caller| {
        does(&mut at.runtime, caller, search.clone())["items"]
            .as_array()
            .map(Vec::len)
    };
    assert_eq!((found(&ben), found(&cal)), (Some(0), Some(0)));
    assert_eq!(found(&system_caller()), Some(2));
}

/// No request is of a compiled type, over the handler, the routes and the
/// tools, and nothing that lists what is served lists one.
pub fn no_request_is_of_a_compiled_type(site: &dyn Site, binaries: &Binaries) {
    let mut at = Both::open(site, binaries, &pages(&[]));
    let ann = person(ANN);
    let id = uuid(SHARED);
    let served = does(&mut at.runtime, &ann, json!({"kind": "types"}));
    let mut names: Vec<String> = served
        .as_array()
        .expect("types")
        .iter()
        .map(|one| text(&one["name"]))
        .collect();
    names.sort();
    assert_eq!(names, ["Hold", "Link", "Pin", "Record"]);
    for type_name in ["Page", "Space"] {
        for more in [
            json!({"kind": "describe"}),
            json!({"kind": "get", "id": id}),
            json!({"kind": "lookup", "key": {"id": id}}),
            json!({"kind": "list"}),
            json!({"kind": "aggregate", "measures": [{"name": "n", "op": "count"}]}),
            json!({"kind": "create", "data": {"title": "x"}}),
            json!({"kind": "update", "id": id, "patch": {"title": "x"}}),
            json!({"kind": "upsert", "key": {"id": id}, "data": {"title": "x"}}),
            json!({"kind": "delete", "id": id}),
            json!({"kind": "restore", "id": id}),
            json!({"kind": "references", "id": id}),
            json!({"kind": "attachments", "id": id}),
            json!({"kind": "operation", "id": id, "use": "Comments", "operation": "post", "params": {}}),
        ] {
            let mut request = more;
            request["type"] = json!(type_name);
            let refusal = refused(&mut at.runtime, &ann, request.clone());
            assert_eq!(refusal.code, Code::NotFound, "{request}: {refusal:?}");
            assert!(
                refusal.message.contains("pages-db"),
                "{request}: {refusal:?}"
            );
        }
    }
    let item = json!({"kind": "batch", "items": [{"kind": "delete", "type": "Page", "id": id}]});
    assert_eq!(refused(&mut at.runtime, &ann, item).code, Code::NotFound);
    for (method, path, body) in [
        ("GET", "/schemas/Page".to_owned(), None),
        ("GET", "/schemas/Page/describe".to_owned(), None),
        ("GET", "/schemas/Page/instances".to_owned(), None),
        ("GET", format!("/schemas/Page/instances/{id}"), None),
        ("DELETE", format!("/schemas/Page/instances/{id}"), None),
        (
            "POST",
            "/schemas/Page/instances".to_owned(),
            Some(json!({"data": {"title": "x"}})),
        ),
    ] {
        let answer = ask_http(&mut at.runtime, &ann, (method, &path), body, &[]);
        assert_eq!(answer.status, 404, "{method} {path}: {:?}", answer.json());
    }
    let tools: Vec<String> = at
        .runtime
        .tools(&ann)
        .expect("the tools")
        .iter()
        .map(|tool| text(&tool["tool"]["name"]))
        .filter(|name| name.starts_with("page") || name.starts_with("space"))
        .collect();
    assert_eq!(tools, ["page_backlinks"], "what a Link's reference asks");
    for name in ["page_get", "page_create", "page_update", "page_delete"] {
        let arguments = json!({"id": id, "data": {"title": "x"}, "patch": {"title": "x"}});
        let answer = at
            .runtime
            .call_tool(&ann, name, arguments.as_object().expect("arguments"))
            .expect("the tools");
        assert!(answer.is_none_or(|answer| answer.is_err()), "{name}");
    }
    #[cfg(feature = "server")]
    over_mcp(at.runtime, ann, &id);
    assert_eq!(
        site.read("SELECT title FROM page ORDER BY title"),
        ["Bens", "Kept", "Shared", "Under"]
    );
}

/// The MCP endpoint lists and calls the tools the runtime has: a page's
/// backlinks, and no other of a page.
#[cfg(feature = "server")]
fn over_mcp(runtime: Runtime, caller: Caller, page: &str) {
    use std::sync::{Arc, Mutex};

    use superschematic_rules_runtime::server::{dev_callers, router, Options};
    use tower::ServiceExt;

    let app = router(
        Arc::new(Mutex::new(runtime)),
        Options::new(dev_callers(Some(caller))),
    );
    let ask = |method: &str, params: Value| -> Value {
        let body = json!({"jsonrpc": "2.0", "id": 1, "method": method, "params": params});
        let request = http::Request::post("/namespaces/default/mcp")
            .header("accept", "application/json, text/event-stream")
            .header("content-type", "application/json")
            .body(axum::body::Body::from(body.to_string()))
            .expect("a request");
        let answer = tokio::runtime::Runtime::new()
            .expect("a runtime")
            .block_on(async {
                let answer = app.clone().oneshot(request).await.expect("an answer");
                axum::body::to_bytes(answer.into_body(), usize::MAX)
                    .await
                    .expect("its body")
            });
        let answer = String::from_utf8_lossy(&answer);
        let data = answer
            .lines()
            .find_map(|line| line.strip_prefix("data: "))
            .unwrap_or(&answer);
        serde_json::from_str(data).unwrap_or_else(|error| panic!("{answer}: {error}"))
    };
    let listed = ask("tools/list", json!({}));
    let of_pages: Vec<&str> = listed["result"]["tools"]
        .as_array()
        .unwrap_or_else(|| panic!("{listed}"))
        .iter()
        .filter_map(|tool| tool["name"].as_str())
        .filter(|name| name.starts_with("page"))
        .collect();
    assert_eq!(of_pages, ["page_backlinks"]);
    let call = |name: &str| {
        ask(
            "tools/call",
            json!({"name": name, "arguments": {"id": page}}),
        )
    };
    let read = call("page_backlinks");
    assert_eq!(
        read["result"]["structuredContent"]["items"],
        json!([]),
        "{read}"
    );
    for name in ["page_get", "page_delete"] {
        let refused = call(name);
        assert!(
            refused["error"].is_object() || refused["result"]["isError"] == true,
            "{name}: {refused}"
        );
    }
}

/// The compiled service's deploy adds, drops and retypes columns under the
/// runtime, which goes on serving with no restart, as does a server given
/// none of its documents. What is gone is no field, and what is new is one
/// from the next publish on.
pub fn a_deploy_goes_on_under_the_runtime(site: &dyn Site, binaries: &Binaries) {
    let before = pages(&[field("note", "string"), field("rank", "string")]);
    let mut at = Both::open(site, binaries, &before);
    let (ann, ben) = (person(ANN), person(BEN));
    at.make(&ann, "Pin", "pin", SHARED);
    at.make(&ann, "Record", "record", SHARED);
    at.sql(&format!(
        "UPDATE page SET note = 'n', rank = '7' WHERE id = '{}'",
        column(SHARED)
    ));
    let mut other = at.another();
    let by = |name: &str, value: Value| json!({"page": {name: {"eq": value}}});
    for runtime in [&mut at.runtime, &mut other] {
        for filter in [by("note", json!("n")), by("rank", json!("7"))] {
            assert_eq!(titles(runtime, &ben, "Pin", filter), ["pin"]);
        }
    }

    // SQLite has no change of a column's type: its plan makes the table
    // again, which the runner refuses of one published types point at.
    let mut after = vec![field("label", "string")];
    after.push(if site.postgres() {
        field("rank", "Generic.Int64")
    } else {
        field("rank", "string")
    });
    let after = pages(&after);
    deploy(site, binaries, &after);
    at.sql(&format!(
        "UPDATE page SET label = 'l' WHERE id = '{}'",
        column(SHARED)
    ));
    let gone: &[(&str, Value)] = if site.postgres() {
        &[("note", json!("n")), ("rank", json!("7"))]
    } else {
        &[("note", json!("n"))]
    };
    for runtime in [&mut at.runtime, &mut other] {
        assert_eq!(titles(runtime, &ben, "Pin", titled("Shared")), ["pin"]);
        assert_eq!(titles(runtime, &ben, "Record", Value::Null), ["record"]);
        for (name, value) in gone.iter().chain([&("label", json!("l"))]) {
            let filter = json!({"kind": "list", "type": "Pin", "filter": by(name, value.clone())});
            let refusal = refused(runtime, &ben, filter);
            assert!(refusal.message.contains(name), "{refusal:?}");
        }
    }
    for runtime in [&mut at.runtime, &mut other] {
        does(runtime, &ben, about("Pin", "more", &ben, SHARED));
    }

    // The next publish is planned with the documents deployed, and reads
    // what they hold.
    let mut next = host(&|| site.open(), binaries, &at.clock)
        .with_beside(vec![after])
        .expect("the documents");
    publish(&mut next, records());
    for runtime in [&mut at.runtime, &mut other, &mut next] {
        assert_eq!(
            titles(runtime, &ben, "Pin", by("label", json!("l"))),
            ["more", "more", "pin"]
        );
    }
    // The documents of the version before are refused.
    let stale = at.runtime.plan(&Publish::of(vec![records()]));
    let stale = stale.expect_err("pages-db has moved on");
    assert!(stale.message.contains("pages-db"), "{stale:?}");
}

/// Requests are answered while the compiled service's deploys run, whatever
/// step they are at.
pub fn a_deploy_in_progress_stops_no_request(site: &dyn Site, binaries: &Binaries) {
    let without = pages(&[]);
    let with = pages(&[field("note", "string"), field("rank", "string")]);
    let mut at = Both::open(site, binaries, &with);
    let ben = person(BEN);
    let pin = at.make(&ben, "Pin", "pin", SHARED);
    let points = update("Pin", &pin, json!({"pageId": uuid(SHARED)}));
    let mut serving = at.another();
    let done = AtomicBool::new(false);
    let answered = std::thread::scope(|scope| {
        let asks = scope.spawn(|| {
            let mut answered = 0;
            while !done.load(Ordering::SeqCst) {
                assert_eq!(titles(&mut serving, &ben, "Pin", titled("Shared")), ["pin"]);
                assert!(titles(&mut serving, &ben, "Pin", titled("Kept")).is_empty());
                does(&mut serving, &ben, points.clone());
                answered += 1;
                // A request on SQLite holds the file's write lock, which the
                // deploy waits for.
                std::thread::sleep(std::time::Duration::from_millis(5));
            }
            answered
        });
        for document in [&without, &with, &without] {
            deploy(site, binaries, document);
        }
        done.store(true, Ordering::SeqCst);
        asks.join()
    });
    let answered = answered.unwrap_or_else(|panic| std::panic::resume_unwind(panic));
    assert!(
        answered > 2,
        "{answered} rounds of requests while it deployed"
    );
}

/// A publish over a record that points at a compiled type is made on a host
/// that has the compiled service's documents, whoever made its plan, and a
/// publisher names no such documents.
pub fn a_publish_is_made_where_the_documents_are(site: &dyn Site, binaries: &Binaries) {
    let at = Both::open(site, binaries, &pages(&[]));
    let mut other = at.another();
    let publishes = Publish::of(vec![records()]);
    for refusal in [
        other.plan(&publishes).expect_err("no documents"),
        other.publish(&publishes).expect_err("no documents"),
    ] {
        assert_eq!(refusal.code, Code::InvalidArgument, "{refusal:?}");
        for said in ["pages-db", "Record.page", "with_beside"] {
            assert!(refusal.message.contains(said), "{refusal:?}");
        }
    }
    let mut elsewhere = pages(&[]);
    elsewhere["name"] = json!("wiki-db");
    let mut other = at.another().with_beside(vec![elsewhere]).expect("wiki-db");
    let refusal = other.plan(&publishes).expect_err("another service's");
    assert!(refusal.message.contains("wiki-db"), "{refusal:?}");

    // A plan made elsewhere, beside the service as it was before a deploy.
    let model = |service: &str| -> Value {
        let model = site.read(&format!(
            "SELECT model FROM superschematic_schema_state WHERE service = '{service}'"
        ));
        serde_json::from_str(&model[0]).expect("a model")
    };
    let request = json!({"version": 1, "dialect": dialect(site), "documents": [records()], "from": model("records-db"),
        "layout": true, "beside": {"documents": [pages(&[])], "model": model("pages-db")}});
    let answer = run(
        &binaries.superschematic,
        &["migrate", "plan", "--request", "-"],
        request.to_string().as_bytes(),
    );
    let answer: Value = serde_json::from_slice(&answer).expect("the planner's JSON");
    let mut made = Publish::of(vec![records()]);
    made.planned = Some(superschematic_rules_runtime::Planned {
        plan: answer["plan"].clone(),
        layout: answer["layout"].clone(),
    });
    let mut with = at
        .another()
        .with_beside(vec![pages(&[])])
        .expect("the documents");
    with.plan(&made).expect("the plan stands");
    deploy(site, binaries, &pages(&[field("label", "string")]));
    let refusal = with.plan(&made).expect_err("pages-db has moved on");
    assert_eq!(refusal.class, "PlanBaselineError", "{refusal:?}");

    // What a publisher sends is not read as the host's.
    let body =
        json!({"documents": [records()], "beside": {"documents": [pages(&[])], "model": null}});
    let mut other = at.another();
    let answer = ask_http(
        &mut other,
        &Caller::new(uuid(ANN), ["publish"]),
        ("POST", "/publish"),
        Some(body),
        &[],
    );
    assert!(answer.status >= 400, "{:?}", answer.json());
}

/// A database the compiled service was never deployed to publishes types
/// that point at none of its, and one that does is told to deploy it.
pub fn a_database_without_the_compiled_service(site: &dyn Site, binaries: &Binaries) {
    let clock = Clock::now();
    let mut runtime = host(&|| site.open(), binaries, &clock)
        .with_beside(vec![pages(&[])])
        .expect("the documents");
    let refusal = runtime
        .publish(&Publish::of(vec![records()]))
        .expect_err("no page is there");
    assert!(
        refusal.message.contains("pages-db") && refusal.message.contains("deploy it first"),
        "{refusal:?}"
    );
    let alone = json!({"name": "records-db", "kind": "DB", "scalars": scalars(), "types": {
        "Pin": {"name": "Pin", "role": "DBTable", "fields": [key(), field("title", "string")]}
    }});
    publish(&mut runtime, alone);
    let ann = person(ANN);
    does(&mut runtime, &ann, create("Pin", json!({"title": "alone"})));
    assert_eq!(titles(&mut runtime, &ann, "Pin", Value::Null), ["alone"]);
    // Its deploy comes later, and a publish then points at its pages.
    deploy(site, binaries, &pages(&[]));
    publish(&mut runtime, records());
    assert_eq!(titles(&mut runtime, &ann, "Pin", Value::Null), ["alone"]);
    let nowhere = refused(&mut runtime, &ann, about("Pin", "x", &ann, SHARED));
    assert!(nowhere.message.contains("does not exist"), "{nowhere:?}");
}
