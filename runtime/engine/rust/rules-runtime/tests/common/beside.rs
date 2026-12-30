//! Published types that point at the tables of a service a build deploys in
//! the same database (#1325). `pages-db` is that service: its tables are
//! made by its own plans, from the binary a runtime environment carries,
//! and its rows are written by plain SQL, as another server's repositories
//! write them. `records-db` is published beside it.

use std::io::Write;
use std::process::{Command, Stdio};
use std::sync::atomic::{AtomicBool, AtomicUsize, Ordering};
use std::sync::mpsc::{channel, Receiver, Sender};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use serde_json::{json, Map, Value};
use superschematic_rules::formulas::{FormulaError, FormulaRunner};
use superschematic_rules::{Caller, Code, Refusal};
use superschematic_rules_handler::access::system_caller;
use superschematic_rules_runtime::{Binaries, Drain, HostTransaction, Publish, Runtime, Within};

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
    /// Runs work in a transaction the compiled service's server opens on its
    /// own connection, and commits when the work says so, else rolls back.
    fn transact(&self, work: &mut dyn FnMut(HostTransaction<'_>) -> bool);
}

pub(super) const LEVELS: [&str; 3] = ["read", "comment", "edit"];

/// `pages-db`: pages in a tree, each with the audience of the page above it
/// unless it has its own, in a space anyone reads. `more` are fields a
/// version of it has beside the ones the published types need.
pub(super) fn pages(more: &[Value]) -> Value {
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

pub(super) fn field(name: &str, of: &str) -> Value {
    json!({"name": name, "typeRef": {"name": of}})
}

/// `records-db`: a record goes with its page and has its audience, a pin
/// outlives its page, a hold keeps it, and a link is a reference to it.
pub(super) fn records() -> Value {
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

pub(super) fn person(n: u128) -> Caller {
    Caller::new(uuid(n), Vec::<String>::new())
}

/// A key as its column's text holds it.
pub(super) fn column(n: u128) -> String {
    uuid::Uuid::from_u128((0x4000_u128 << 64) | (0x8000_u128 << 48) | n).to_string()
}

pub(super) const ANN: u128 = 0xa1;
pub(super) const BEN: u128 = 0xb2;
const CAL: u128 = 0xc3;

/// The pages: Ann's, which Ben reads and Cal edits, with one under it that
/// has the same audience; one Ann keeps; and Ben's own.
pub(super) const SHARED: u128 = 1;
const UNDER: u128 = 2;
pub(super) const KEPT: u128 = 3;
const BENS: u128 = 4;
const SPACE: u128 = 0x5a;

fn dialect(site: &dyn Site) -> &'static str {
    if site.postgres() {
        "postgres"
    } else {
        "sqlite"
    }
}

/// The plan of a deploy of `pages-db`, from the model the database records
/// of it.
pub(super) fn deploy_plan(site: &dyn Site, binaries: &Binaries, document: &Value) -> Value {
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
    planned(
        binaries,
        dialect(site),
        std::slice::from_ref(document),
        from,
    )
    .plan
}

/// Deploys `pages-db` as its build does, by the runner's binary.
pub(super) fn deploy(site: &dyn Site, binaries: &Binaries, document: &Value) {
    let plan = deploy_plan(site, binaries, document);
    applied(binaries, &site.url(), &plan).unwrap_or_else(|refused| panic!("{refused}"));
}

/// Applies a plan by the runner's binary, or answers what it refused.
fn applied(binaries: &Binaries, url: &str, plan: &Value) -> Result<(), String> {
    ran(binaries, url, plan, "all")
}

/// Runs a phase of a plan by the runner's binary.
pub(super) fn ran(binaries: &Binaries, url: &str, plan: &Value, phase: &str) -> Result<(), String> {
    let mut child = Command::new(&binaries.migrate)
        .args([
            "apply",
            "--plan",
            "-",
            "--phase",
            phase,
            "--database-url",
            url,
        ])
        .stdin(Stdio::piped())
        .stdout(Stdio::null())
        .stderr(Stdio::piped())
        .spawn()
        .expect("the runner starts");
    child
        .stdin
        .take()
        .expect("stdin")
        .write_all(plan.to_string().as_bytes())
        .expect("the plan");
    let output = child.wait_with_output().expect("the runner ends");
    if output.status.success() {
        Ok(())
    } else {
        Err(String::from_utf8_lossy(&output.stderr).into_owned())
    }
}

/// A list of keys as SQL writes one.
pub(super) fn list(site: &dyn Site, ids: &[u128]) -> String {
    let ids: Vec<String> = ids.iter().map(|n| column(*n)).collect();
    if site.postgres() {
        format!("'{{{}}}'::uuid[]", ids.join(","))
    } else {
        format!("'{}'", json!(ids))
    }
}

pub(super) fn sql(site: &dyn Site, statement: &str) {
    site.run(statement)
        .unwrap_or_else(|error| panic!("{statement}: {error}"));
}

/// A database of both services, with a runtime that serves the published
/// one.
pub(super) struct Both<'a> {
    pub site: &'a dyn Site,
    pub binaries: &'a Binaries,
    pub clock: Clock,
    pub runtime: Runtime,
}

impl<'a> Both<'a> {
    fn open(site: &'a dyn Site, binaries: &'a Binaries, compiled: &Value) -> Both<'a> {
        Both::of(site, binaries, compiled, records())
    }

    pub fn of(
        site: &'a dyn Site,
        binaries: &'a Binaries,
        compiled: &Value,
        published: Value,
    ) -> Both<'a> {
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
        Both::over(site, binaries, compiled, published)
    }

    /// The published service beside the one the database holds.
    pub fn over(
        site: &'a dyn Site,
        binaries: &'a Binaries,
        compiled: &Value,
        published: Value,
    ) -> Both<'a> {
        let clock = Clock::now();
        let mut runtime = host(&|| site.open(), binaries, &clock)
            .with_drain(Drain::WhenAsked)
            .with_beside(vec![compiled.clone()])
            .expect("the compiled service's documents");
        publish(&mut runtime, published);
        Both {
            site,
            binaries,
            clock,
            runtime,
        }
    }

    /// Another server of the environment, given none of the compiled
    /// service's documents.
    pub fn another(&self) -> Runtime {
        host(&|| self.site.open(), self.binaries, &self.clock).with_drain(Drain::WhenAsked)
    }

    /// A row of a published type about a page, made by a caller.
    pub fn make(&mut self, caller: &Caller, type_name: &str, title: &str, page: u128) -> String {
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

    pub fn sql(&self, statement: &str) {
        sql(self.site, statement);
    }
}

pub(super) fn about(type_name: &str, title: &str, caller: &Caller, page: u128) -> Value {
    let mut data = json!({"title": title, "pageId": uuid(page)});
    if type_name == "Record" {
        data["owner"] = json!(super::audience::of(caller));
    }
    create(type_name, data)
}

pub(super) fn titles(
    runtime: &mut Runtime,
    caller: &Caller,
    type_name: &str,
    filter: Value,
) -> Vec<String> {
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

/// A page that is public, or that a share link of the compiled service's
/// opens, is there for a guest and for a link with nobody signed in as its
/// audience says, and so is the record that has its audience; what everyone
/// reads is the members'.
pub fn a_public_page_is_there_for_a_guest_and_a_link(site: &dyn Site, binaries: &Binaries) {
    let opened = |mut document: Value, type_name: &str| {
        document["types"][type_name]["audience"]["public"] = json!(true);
        document["types"][type_name]["audience"]["links"] = json!("ShareLink");
        document
    };
    let mut compiled = opened(pages(&[]), "Page");
    compiled["types"]["ShareLink"] =
        json!({"name": "ShareLink", "role": "DBTable", "shareLinks": {}, "fields": []});
    let mut at = Both::of(site, binaries, &compiled, opened(records(), "Record"));
    let ann = person(ANN);
    let (guest, link) = (person(0xd4).of_kind("guest"), person(0xe5).of_kind("link"));
    for (page, title) in [(SHARED, "a"), (UNDER, "b"), (KEPT, "c")] {
        at.make(&ann, "Pin", title, page);
        at.make(&ann, "Record", title, page);
    }
    // Shared is public, with Under below it, and Kept a link's to read.
    at.sql(&format!(
        "UPDATE page SET audience = 'public' WHERE id = '{}'",
        column(SHARED)
    ));
    at.sql(&format!(
        "UPDATE page SET audience = 'named', audience_named = {} WHERE id = '{}'",
        list(site, &[0xe5]),
        column(KEPT)
    ));
    let paged = json!({"page": {"title": {"isNull": false}}});
    // A link reads types that a link may open alone, and a pin is of none.
    let mut read = |caller: &Caller, pins: &[&str], records: &[&str]| {
        assert_eq!(at.titles(caller, "Pin", paged.clone()), pins, "{caller:?}");
        for filter in [Value::Null, paged.clone()] {
            assert_eq!(at.titles(caller, "Record", filter), records, "{caller:?}");
        }
    };
    let ben = person(BEN);
    read(&ann, &["a", "b", "c"], &["a", "b", "c"]);
    read(&ben, &["a", "b"], &["a", "b"]);
    read(&guest, &["a", "b"], &["a", "b"]);
    read(&link, &[], &["a", "b", "c"]);
    // Everyone is every member, and neither a guest nor a link.
    sql(
        site,
        &format!(
            "UPDATE page SET audience = 'everyone' WHERE id = '{}'",
            column(SHARED)
        ),
    );
    read(&ben, &["a", "b"], &["a", "b"]);
    read(&guest, &[], &[]);
    read(&link, &[], &["c"]);
    // A link's table is no more a request's than a page's.
    let links = json!({"kind": "list", "type": "ShareLink"});
    assert_eq!(refused(&mut at.runtime, &ann, links).code, Code::NotFound);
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

pub(super) fn row(type_name: &str, id: &str) -> Value {
    json!({"table": type_name, "key": id})
}

pub(super) fn points(kind: &str, link: &str, to: Value) -> Value {
    json!({"kind": kind, "type": "Link", "id": link, "to": to})
}

pub(super) fn keys(rows: &Value, member: &str) -> Vec<String> {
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
/// no page, though the compiled service keeps an index of its own.
pub fn a_search_finds_published_rows(site: &dyn Site, binaries: &Binaries) {
    let mut compiled = pages(&[]);
    compiled["types"]["Page"]["searchable"] = json!({"title": "title", "queue": "PageIndexing"});
    compiled["types"]["PageIndexing"] = json!({"name": "PageIndexing", "role": "EmbeddedStruct", "queue": {"retries": 1}, "fields": []});
    let mut at = Both::open(site, binaries, &compiled);
    let (ann, ben, cal) = (person(ANN), person(BEN), person(CAL));
    let shared = at.make(&ann, "Record", "oak shared", SHARED);
    let kept = at.make(&ann, "Record", "oak kept", KEPT);
    // What the compiled service's own server indexes of a page.
    let page = column(SHARED);
    at.sql(&format!(
        "INSERT INTO search_index (id, source_table, source_key, title, agents, indexed_at) VALUES ('{page}', 'Page', '{page}', 'oak page', 'follow-role', '2026-12-30T00:00:00Z')"
    ));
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
    // Its index and its queue are as its server left them.
    assert_eq!(site.read("SELECT source_table FROM search_index"), ["Page"]);
    let queued = "SELECT DISTINCT source_table FROM page_indexing_queue";
    assert_eq!(site.read(queued), ["Page"]);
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

/// The runner refuses a deploy of the compiled service that would take what
/// the published tables point at, and every row stays: a column of the page
/// a record's audience rests on, and on SQLite the page's table made again,
/// whose drop would run the relations' actions.
pub fn a_deploy_that_takes_what_is_pointed_at_is_refused(site: &dyn Site, binaries: &Binaries) {
    let before = pages(&[field("rank", "string")]);
    let mut at = Both::open(site, binaries, &before);
    let ann = person(ANN);
    let record = at.make(&ann, "Record", "record", SHARED);
    at.make(&ann, "Pin", "pin", SHARED);
    let mut stands = |refused: Result<(), String>, said: &[&str]| {
        let refused = refused.expect_err("a deploy that breaks the published types");
        for said in ["records-db", "Record.page"].iter().chain(said) {
            assert!(refused.contains(said), "{said}: {refused}");
        }
        assert_eq!(
            site.read("SELECT title FROM page ORDER BY title"),
            ["Bens", "Kept", "Shared", "Under"]
        );
        assert_eq!(at.titles(&ann, "Pin", titled("Shared")), ["pin"]);
        let held = does(&mut at.runtime, &ann, get("Record", &record));
        assert_eq!(held["pageId"], json!(uuid(SHARED)));
    };

    let mut fewer = before.clone();
    fewer["types"]["Page"]["audience"]["levels"] = json!(["read", "edit"]);
    let plan = deploy_plan(site, binaries, &fewer);
    let refused = applied(binaries, &site.url(), &plan);
    stands(refused, &["effective_comment"]);
    if site.postgres() {
        return;
    }
    let plan = deploy_plan(site, binaries, &pages(&[field("rank", "Generic.Int64")]));
    let refused = applied(binaries, &site.url(), &plan);
    stands(refused, &["drops table page"]);
    // By the runner an embedded environment deploys with, too.
    let plan = superschematic_migrate::read_plan(plan.to_string().as_bytes()).expect("a plan");
    let conn = rusqlite::Connection::open(site.url()).expect("the file");
    let refused = superschematic_migrate::Runner::new(&conn)
        .and_then(|mut runner| runner.apply(&plan, superschematic_migrate::Phase::All));
    stands(
        refused.map(drop).map_err(|error| error.to_string()),
        &["drops table page"],
    );
}

/// An evaluator that takes every source, and at one check it is told of
/// waits for the test to do its part: a publish checks its sources once
/// more between its plan and the plan's apply.
struct Meanwhile {
    checks: AtomicUsize,
    waits_at: AtomicUsize,
    waits: Mutex<(Sender<()>, Receiver<()>)>,
}

impl FormulaRunner for Meanwhile {
    fn check(&self, _source: &str) -> Result<(), FormulaError> {
        let check = self.checks.fetch_add(1, Ordering::SeqCst) + 1;
        if check == self.waits_at.load(Ordering::SeqCst) {
            let waits = self.waits.lock().expect("the test's part");
            waits.0.send(()).expect("the test waits");
            waits.1.recv_timeout(PATIENCE).expect("the test's part");
        }
        Ok(())
    }

    fn evaluate(&self, _source: &str, _inputs: &Map<String, Value>) -> Result<Value, FormulaError> {
        Ok(Value::Null)
    }
}

const PATIENCE: Duration = Duration::from_secs(30);

/// A deploy of the compiled service between a publish's plan and its apply
/// is seen by the runner, which reads what the layout borrows, and nothing
/// is published.
pub fn a_publish_is_refused_once_the_compiled_service_moved(site: &dyn Site, binaries: &Binaries) {
    deploy(site, binaries, &pages(&[]));
    let (reached, at_apply) = channel();
    let (go_on, waits) = channel();
    let meanwhile = Arc::new(Meanwhile {
        checks: AtomicUsize::new(0),
        waits_at: AtomicUsize::new(0),
        waits: Mutex::new((reached, waits)),
    });
    let clock = Clock::now();
    let mut runtime = host(&|| site.open(), binaries, &clock)
        .with_beside(vec![pages(&[])])
        .expect("the documents")
        .with_formulas(meanwhile.clone());
    let mut documents = records();
    documents["types"]["Line"] = json!({"name": "Line", "role": "DBTable",
        "behaviors": [{"name": "Formulas", "implements": true, "config": {
            "permission": "lines.compute",
            "fields": {"total": {"from": ["quantity"], "source": "({ quantity }) => quantity"}}}}],
        "fields": [key(), field("quantity", "number"), field("total", "number")]});
    let mut publishes = Publish::of(vec![documents]);
    let plan = runtime.plan(&publishes).expect("a plan");
    for hazard in plan["hazards"].as_array().expect("hazards") {
        publishes = publishes.allow(text(&hazard["id"]));
    }
    // A publish plans as the plan did, and then checks the sources again.
    let planned = meanwhile.checks.swap(0, Ordering::SeqCst);
    meanwhile.waits_at.store(planned + 1, Ordering::SeqCst);

    let mut fewer = pages(&[]);
    fewer["types"]["Page"]["audience"]["levels"] = json!(["read", "edit"]);
    let refusal = std::thread::scope(|scope| {
        let publishing = scope.spawn(|| runtime.publish(&publishes));
        at_apply.recv_timeout(PATIENCE).expect("the publish's plan");
        deploy(site, binaries, &fewer);
        go_on.send(()).expect("the publish waits");
        publishing.join().expect("the publish")
    })
    .expect_err("pages-db has moved on");
    for said in ["pages-db", "effective_comment", "plan the publish again"] {
        assert!(refusal.message.contains(said), "{refusal:?}");
    }
    let types = does(&mut runtime, &person(ANN), json!({"kind": "types"}));
    assert_eq!(types, json!([]));
    let made = if site.postgres() {
        "SELECT relname::text FROM pg_class WHERE relname IN ('record', 'pin', 'link')"
    } else {
        "SELECT name FROM sqlite_schema WHERE name IN ('record', 'pin', 'link')"
    };
    assert!(site.read(made).is_empty());
}

/// Runs a statement of the compiled service's in its server's transaction.
fn writes(tx: HostTransaction<'_>, sql: &str) {
    match tx {
        HostTransaction::Sqlite(conn) => conn.execute_batch(sql).expect("the server's statement"),
        #[cfg(feature = "postgres")]
        HostTransaction::Postgres(transaction) => tokio::task::block_in_place(|| {
            tokio::runtime::Handle::current()
                .block_on(transaction.batch_execute(sql))
                .expect("the server's statement");
        }),
    }
}

/// Waits until a deploy, its plan begun, waits for the page's table, which
/// the transaction has a row of. On SQLite the transaction has the file, and
/// a deploy does not begin.
fn await_deploy(tx: HostTransaction<'_>) {
    match tx {
        HostTransaction::Sqlite(_) => {}
        #[cfg(feature = "postgres")]
        HostTransaction::Postgres(transaction) => tokio::task::block_in_place(|| {
            let waiting =
                "SELECT 1 FROM pg_locks WHERE NOT granted AND relation = 'page'::regclass";
            let since = std::time::Instant::now();
            while tokio::runtime::Handle::current()
                .block_on(transaction.query(waiting, &[]))
                .expect("the locks")
                .is_empty()
            {
                assert!(since.elapsed() < PATIENCE, "the deploy waits for the table");
                std::thread::sleep(Duration::from_millis(20));
            }
        }),
    }
}

/// A request inside the compiled service's transaction.
fn within(
    runtime: &mut Runtime,
    tx: HostTransaction<'_>,
    caller: &Caller,
    request: &Value,
) -> Within {
    runtime
        .answer_within(tx, "", caller, request)
        .unwrap_or_else(|stopped| panic!("{request} stopped: {stopped:?}"))
}

/// The compiled service's server writes a page and, by the runtime, the
/// record that points at it, in one transaction: both stand or neither. The
/// record has the audience of the page written a statement before, and a
/// page is no more a request's inside than outside.
pub fn a_host_writes_a_page_and_its_record_together_or_neither(
    site: &dyn Site,
    binaries: &Binaries,
) {
    const NEW: u128 = 0x99;
    let at = Both::open(site, binaries, &pages(&[]));
    let mut runtime = at.another().with_drain(Drain::AfterEachRequest);
    let (ann, ben) = (person(ANN), person(BEN));
    let page = format!(
        "INSERT INTO page (id, title, owner, audience) VALUES ('{}', 'New', '{}', 'private')",
        column(NEW),
        column(ANN)
    );
    let shares = format!(
        "UPDATE page SET audience = 'named', audience_named = {} WHERE id = '{}'",
        list(site, &[BEN]),
        column(NEW)
    );
    let count = "SELECT title FROM page WHERE title = 'New'";
    let of_new = about("Record", "oak", &ann, NEW);
    let of_page = json!({"kind": "get", "type": "Page", "id": uuid(NEW)});
    let outside = refused(&mut runtime, &ann, of_page.clone());

    for commits in [false, true] {
        let mut after = None;
        site.transact(&mut |tx| {
            // The page is not there before its row is.
            let early = within(&mut runtime, tx, &ann, &of_new).response;
            assert!(early.is_err(), "{early:?}");
            writes(tx, &page);
            // Nor for a caller who may not read it.
            let theirs = within(&mut runtime, tx, &ben, &about("Record", "x", &ben, NEW)).response;
            let theirs = theirs.expect_err("a page Ben may not read");
            let early = early.expect_err("no page yet");
            assert_eq!((theirs.code, theirs.message), (early.code, early.message));

            let made = within(&mut runtime, tx, &ann, &of_new);
            let id = text(&made.response.expect("a record")["id"]);
            let get = get("Record", &id);
            let mut reads = |tx| within(&mut runtime, tx, &ben, &get).response;
            assert_eq!(reads(tx).expect_err("Ann's").code, Code::NotFound);
            writes(tx, &shares);
            assert_eq!(reads(tx).expect("shared")["title"], "oak");

            let inside = within(&mut runtime, tx, &ann, &of_page).response;
            assert_eq!(inside.expect_err("no request's"), outside);
            let backlinks = json!({"kind": "backlinks", "type": "Page", "id": uuid(NEW)});
            let linked = within(&mut runtime, tx, &ben, &backlinks).response;
            assert_eq!(linked.expect("backlinks")["items"], json!([]));
            after = Some(made.after);
            commits
        });
        let stand: &[&str] = if commits { &["New"] } else { &[] };
        assert_eq!(site.read(count), stand);
        let records: &[&str] = if commits { &["oak"] } else { &[] };
        assert_eq!(titles(&mut runtime, &ben, "Record", Value::Null), records);
        if commits {
            // What the request left to do is done: the record is indexed.
            let after = after.expect("a request ran");
            runtime.committed(after).expect("the queues");
        }
        let search = json!({"kind": "search", "q": "oak"});
        let found = does(&mut runtime, &ben, search);
        assert_eq!(found["items"].as_array().map(Vec::len), Some(records.len()));
    }
}

/// A request inside the compiled service's transaction reads where its
/// deploys took its tables, as one outside does, while the transaction has
/// rows of them locked and a deploy waits for it.
pub fn a_host_transaction_follows_the_compiled_service(site: &dyn Site, binaries: &Binaries) {
    let mut at = Both::open(site, binaries, &pages(&[field("note", "string")]));
    let ann = person(ANN);
    at.make(&ann, "Pin", "pin", SHARED);
    let by = |filter: Value| json!({"kind": "list", "type": "Pin", "filter": filter});
    let by_note = by(json!({"page": {"note": {"isNull": true}}}));
    let runtime = &mut at.runtime;
    let locks = format!(
        "UPDATE page SET title = 'Renamed' WHERE id = '{}'",
        column(SHARED)
    );
    let count = |answer: Result<Value, Refusal>| {
        answer.map(|page| page["items"].as_array().map(Vec::len).unwrap_or_default())
    };

    let next = deploy_plan(site, binaries, &pages(&[field("label", "string")]));
    let url = site.url();
    let deployed = std::thread::scope(|scope| {
        let mut deploying = None;
        site.transact(&mut |tx| {
            writes(tx, &locks);
            let before = within(runtime, tx, &ann, &by_note).response;
            assert_eq!(count(before).expect("a note"), 1);
            deploying = Some(scope.spawn(|| applied(binaries, &url, &next)));
            await_deploy(tx);
            for request in [&by_note, &by(titled("Renamed"))] {
                let during = within(runtime, tx, &ann, request).response;
                assert_eq!(count(during).expect("still there"), 1, "{request}");
            }
            let made = within(runtime, tx, &ann, &about("Pin", "more", &ann, SHARED));
            made.response.expect("a pin");
            true
        });
        deploying.expect("a deploy").join().expect("the runner")
    });
    deployed.unwrap_or_else(|refused| panic!("{refused}"));

    let outside = refused(runtime, &ann, by_note.clone());
    assert!(outside.message.contains("note"), "{outside:?}");
    let mut another = at.another();
    site.transact(&mut |tx| {
        writes(tx, &locks);
        // A server whose types are of the model before, and one that has
        // read none yet.
        for runtime in [&mut at.runtime, &mut another] {
            let inside = within(runtime, tx, &ann, &by_note).response;
            assert_eq!(inside.expect_err("no field"), outside);
            let by_title = within(runtime, tx, &ann, &by(titled("Renamed"))).response;
            assert_eq!(count(by_title).expect("the pins"), 2);
        }
        false
    });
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
