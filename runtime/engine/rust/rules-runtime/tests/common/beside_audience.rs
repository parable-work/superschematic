//! Deploys of a compiled service that change what its stored values mean to
//! the types published beside it (#1325), and leave their columns where
//! they were: a list with no value that was a public page's and is
//! everyone's, signed in; a reader who could write and may only read; a row
//! that is deleted and there. A published row that inherits holds a copy of
//! its page's lists, so each case reads it every way there is, on the way
//! through the deploy, after it, and after the next publish.

use serde_json::{json, Value};
use superschematic_rules::{Caller, Code};
use superschematic_rules_runtime::{Binaries, Publish, Runtime};

use super::audience::{create, does, get, http, lacks, operation, refused, text, update, uuid};
use super::beside::{
    about, column, deploy, deploy_plan, field, keys, list, pages, person, points, ran, records,
    row, sql, titles, Both, Site, ANN, BEN, LEVELS,
};
use super::rowfeatures::publish;
use super::{host, key};

/// A page everyone reads, one that is public, and one Ann shares by a link.
pub(super) const EVERYONES: u128 = 0x11;
pub(super) const PUBLIC: u128 = 0x12;
pub(super) const LINKED: u128 = 0x13;
pub(super) const LINK: u128 = 0xe5;

/// `pages-db`, whose pages may be public and be opened by a share link.
pub(super) fn opened(public: bool, links: bool, more: &[Value]) -> Value {
    let mut document = pages(more);
    if links {
        document["types"]["ShareLink"] =
            json!({"name": "ShareLink", "role": "DBTable", "shareLinks": {}, "fields": []});
    }
    open(&mut document, "Page", public, links);
    document
}

fn open(document: &mut Value, type_name: &str, public: bool, links: bool) {
    let audience = &mut document["types"][type_name]["audience"];
    if public {
        audience["public"] = json!(true);
    }
    if links {
        audience["links"] = json!("ShareLink");
    }
}

/// `records-db`, whose record has the audience of its page and whose part
/// has the record's, each open as the page is.
pub(super) fn published(public: bool, links: bool) -> Value {
    let mut document = records();
    document["types"]["Part"] = json!({"name": "Part", "role": "DBTable",
        "audience": {"owner": "owner", "inheritFrom": "record", "levels": LEVELS},
        "fields": [key(),
            {"name": "owner", "typeRef": {"name": "Identity.UUID"}, "required": true},
            {"name": "title", "typeRef": {"name": "string"}, "required": true},
            {"name": "record", "typeRef": {"name": "Record"}, "relation": {"type": "Record", "onDelete": "CASCADE"}}]});
    let record = &mut document["types"]["Record"];
    record["behaviors"] = json!([{"name": "Moderation", "implements": true, "config": {
        "reasons": ["spam"], "moderatorPermission": "records.moderate",
        "tombstoneField": "note", "authorField": "owner"}}]);
    record["fields"]
        .as_array_mut()
        .expect("fields")
        .push(field("note", "string"));
    for type_name in ["Record", "Part"] {
        open(&mut document, type_name, public, links);
    }
    document
}

/// A page with a record on it, a part of the record, and a link that points
/// at the page and at the record.
pub(super) struct On {
    page: u128,
    title: &'static str,
    record: String,
    part: String,
    link: String,
}

impl On {
    pub fn page(site: &dyn Site, page: u128, audience: &str, readers: &[u128]) {
        sql(
            site,
            &format!(
                "INSERT INTO page (id, title, owner, audience, audience_named) VALUES ('{}', 'Page', '{}', '{audience}', {})",
                column(page),
                column(ANN),
                list(site, readers)
            ),
        );
    }

    /// What Ann publishes about a page, which its record's report is an
    /// event of.
    pub fn make(at: &mut Both<'_>, page: u128, title: &'static str) -> On {
        let ann = person(ANN);
        let record = at.make(&ann, "Record", title, page);
        let part = json!({"title": title, "owner": uuid(ANN), "recordId": record});
        let part = text(&does(&mut at.runtime, &ann, create("Part", part))["id"]);
        let link = create("Link", json!({"title": title}));
        let link = text(&does(&mut at.runtime, &ann, link)["id"]);
        for to in [row("Page", &uuid(page)), row("Record", &record)] {
            does(&mut at.runtime, &ann, points("addReference", &link, to));
        }
        let report = operation(
            "Record",
            &record,
            "Moderation",
            "report",
            json!({"reason": "spam"}),
        );
        does(&mut at.runtime, &ann, report);
        On {
            page,
            title,
            record,
            part,
            link,
        }
    }

    /// Whether a caller reads what is on the page, which every way to ask
    /// must agree on.
    fn read_by(&self, runtime: &mut Runtime, caller: &Caller) -> bool {
        let mut ways: Vec<(&str, bool)> = Vec::new();
        for (type_name, id) in [("Record", &self.record), ("Part", &self.part)] {
            let got = runtime.answer(caller, &get(type_name, id));
            if let Err(refusal) = &got {
                assert_eq!(refusal.code, Code::NotFound, "{refusal:?}");
            }
            ways.push(("get", got.is_ok()));
            let all = titles(runtime, caller, type_name, Value::Null);
            ways.push(("list", all.iter().any(|title| title == self.title)));
            let count = json!({"kind": "aggregate", "type": type_name,
                "groupBy": [], "measures": [{"name": "n", "op": "count"}], "filter": {"title": {"eq": self.title}}});
            let count = does(runtime, caller, count);
            ways.push(("count", count["groups"][0]["measures"]["n"] == json!(1)));
        }
        // Through the page itself.
        let by_page = json!({"page": {"title": {"eq": "Page"}}});
        let filtered = titles(runtime, caller, "Record", by_page);
        ways.push((
            "a filter by the page",
            filtered.iter().any(|title| title == self.title),
        ));
        let search = json!({"kind": "search", "q": self.title});
        let found = does(runtime, caller, search);
        ways.push(("search", !keys(&found["items"], "/key").is_empty()));
        for to in [row("Page", &uuid(self.page)), row("Record", &self.record)] {
            let linked = json!({"kind": "backlinks", "type": to["table"], "id": to["key"]});
            ways.push(("backlinks", runtime.answer(caller, &linked).is_ok()));
        }
        // A link with nobody signed in reads no row of a type none opens.
        if caller.kind.as_deref() != Some("link") {
            let held = json!({"kind": "references", "type": "Link", "id": self.link});
            let held = does(runtime, caller, held);
            let both = held.as_array().map(Vec::len);
            assert!(matches!(both, Some(0 | 2)), "{held}");
            ways.push(("references", both == Some(2)));
        }
        let events = http(runtime, caller, ("GET", "/events"), None, &[]).json();
        let events = events["data"]["events"].as_array().expect("the events");
        ways.push((
            "event",
            events
                .iter()
                .any(|event| event["instanceId"] == json!(self.record)),
        ));

        let reads = ways[0].1;
        assert!(
            ways.iter().all(|(_, way)| *way == reads),
            "{caller:?} reads {} by some ways alone: {ways:?}",
            self.title
        );
        reads
    }
}

/// Who asks: a member, a guest, a share link with nobody signed in, and an
/// agent run that acts for a guest.
pub(super) fn callers() -> [(&'static str, Caller); 4] {
    let mut agent = person(0xa9).of_kind("agent");
    agent.acting_for = Some(uuid(0xd4));
    agent.acting_for_kind = Some("guest".into());
    [
        ("a member", person(BEN)),
        ("a guest", person(0xd4).of_kind("guest")),
        ("a link", person(LINK).of_kind("link")),
        ("a guest's agent", agent),
    ]
}

/// Holds the server that published, and one started since, to who reads
/// what is on each page: a member, a guest, a link and a guest's agent, in
/// order.
fn hold(when: &str, at: &mut Both<'_>, on: &[(&On, [bool; 4])]) {
    let mut started = at.another();
    for (server, runtime) in [("the first", &mut at.runtime), ("another", &mut started)] {
        for (on, expected) in on {
            for ((name, caller), expected) in callers().iter().zip(expected) {
                assert_eq!(
                    on.read_by(runtime, caller),
                    *expected,
                    "{when}, {server} server: {name} reads {}",
                    on.title
                );
            }
        }
    }
}

/// A host with the documents the compiled service had before its deploy
/// publishes nothing over them: the record would name the model the
/// database is at, and say of its pages what they were.
fn publishes_nothing(at: &mut Both<'_>, document: Value) {
    let publish = Publish::of(vec![document]);
    for refused in [at.runtime.plan(&publish), at.runtime.publish(&publish)] {
        let refused = refused.expect_err("documents of an earlier deploy");
        for said in ["pages-db", "not the documents of the deployed version"] {
            assert!(refused.message.contains(said), "{refused:?}");
        }
    }
}

const ALL: [bool; 4] = [true; 4];
const MEMBERS: [bool; 4] = [true, false, false, false];
const BY_LINK: [bool; 4] = [false, false, true, false];
const NO_ONE: [bool; 4] = [false; 4];

/// A deploy after which no page may be public: everyone, signed in, is a
/// list with no value, which was anybody's, or the members' where a link
/// may still open a page. The runtime was published with the first, so it
/// lets members alone in by such a list, from the step of the plan that
/// changes what the database writes on.
fn public_goes(site: &dyn Site, binaries: &Binaries, linked_before: bool, links: bool) {
    let note = [field("note", "string")];
    deploy(site, binaries, &opened(true, linked_before, &[]));
    On::page(site, EVERYONES, "everyone", &[]);
    On::page(site, PUBLIC, "public", &[]);
    On::page(site, LINKED, "named", &[LINK]);
    let mut at = Both::over(
        site,
        binaries,
        &opened(true, linked_before, &[]),
        published(true, linked_before),
    );
    let everyones = On::make(&mut at, EVERYONES, "elm");
    let public = On::make(&mut at, PUBLIC, "ash");
    let linked = On::make(&mut at, LINKED, "oak");
    at.runtime.run_due().expect("the background");
    let by_link = |links: bool| if links { BY_LINK } else { NO_ONE };
    let as_published = [
        (&everyones, MEMBERS),
        // A link opens no row of a type that takes none, a public one too.
        (&public, [true, true, linked_before, true]),
        (&linked, by_link(linked_before)),
    ];
    hold("published", &mut at, &as_published);

    // A deploy that leaves the audience alone leaves everybody what they
    // read.
    deploy(site, binaries, &opened(true, linked_before, &note));
    hold("another field deployed", &mut at, &as_published);

    // A page is public still, so the deploy stops where it resolves the
    // pages again. Postgres takes the function that does back with the step;
    // SQLite has the trigger of an insert already, and not the update's.
    let next = opened(false, links, &[]);
    let plan = deploy_plan(site, binaries, &next);
    let stopped = ran(binaries, &site.url(), &plan, "all").expect_err("a public page");
    assert!(stopped.contains("audience is none of"), "{stopped}");
    let closed = [
        (&everyones, MEMBERS),
        (&public, MEMBERS),
        (&linked, by_link(links)),
    ];
    let part_way = if site.postgres() {
        as_published
    } else {
        closed
    };
    hold("part way", &mut at, &part_way);
    at.sql(&format!(
        "UPDATE page SET audience = 'everyone' WHERE id = '{}'",
        column(PUBLIC)
    ));

    for (when, phase) in [("the contract pending", "expand"), ("deployed", "contract")] {
        ran(binaries, &site.url(), &plan, phase).unwrap_or_else(|refused| panic!("{refused}"));
        // What was a public record's alone is everyone's.
        let resolved = site.read(&format!(
            "SELECT coalesce(CAST(effective_audience AS text), 'none') FROM record WHERE title = '{}'",
            everyones.title
        ));
        assert_eq!(resolved == ["none"], !links, "{resolved:?}");
        publishes_nothing(&mut at, published(true, linked_before));
        hold(when, &mut at, &closed);
    }

    // The next publish declares what the pages do.
    let mut next = host(&|| site.open(), binaries, &at.clock)
        .with_beside(vec![next])
        .expect("the documents");
    publish(&mut next, published(false, links));
    hold("published again", &mut at, &closed);
}

/// Pages may be opened by a link and be public no more.
pub fn public_goes_and_links_stay(site: &dyn Site, binaries: &Binaries) {
    public_goes(site, binaries, true, true);
}

/// Pages may be neither: a link whose id a page still names opens it no
/// more.
pub fn public_goes_with_links(site: &dyn Site, binaries: &Binaries) {
    public_goes(site, binaries, true, false);
}

/// Pages that no link opened: nothing but what a list means is another.
pub fn public_alone_goes(site: &dyn Site, binaries: &Binaries) {
    public_goes(site, binaries, false, false);
}

/// A deploy after which a page may be public: everyone, signed in, is the
/// members' principal in the lists, by which a member goes on reading, and a
/// page made public is there for a guest from the next publish on.
pub fn public_comes_to_a_page(site: &dyn Site, binaries: &Binaries) {
    let note = [field("note", "string")];
    deploy(site, binaries, &opened(false, false, &note));
    On::page(site, EVERYONES, "everyone", &[]);
    On::page(site, PUBLIC, "everyone", &[]);
    On::page(site, LINKED, "named", &[LINK]);
    let compiled = opened(false, false, &note);
    let mut at = Both::over(site, binaries, &compiled, published(false, false));
    let everyones = On::make(&mut at, EVERYONES, "elm");
    let public = On::make(&mut at, PUBLIC, "ash");
    let linked = On::make(&mut at, LINKED, "oak");
    at.runtime.run_due().expect("the background");
    hold(
        "published",
        &mut at,
        &[(&everyones, MEMBERS), (&public, MEMBERS), (&linked, NO_ONE)],
    );

    let next = opened(true, true, &[]);
    let plan = deploy_plan(site, binaries, &next);
    let closed = [(&everyones, MEMBERS), (&public, MEMBERS), (&linked, NO_ONE)];
    for (when, phase) in [("the contract pending", "expand"), ("deployed", "contract")] {
        ran(binaries, &site.url(), &plan, phase).unwrap_or_else(|refused| panic!("{refused}"));
        at.sql(&format!(
            "UPDATE page SET audience = 'public' WHERE id = '{}'",
            column(PUBLIC)
        ));
        hold(when, &mut at, &closed);
        at.sql(&format!(
            "UPDATE page SET audience = 'everyone' WHERE id = '{}'",
            column(PUBLIC)
        ));
        publishes_nothing(&mut at, published(false, false));
        hold(when, &mut at, &closed);
    }
    at.sql(&format!(
        "UPDATE page SET audience = 'public' WHERE id = '{}'",
        column(PUBLIC)
    ));

    let mut next = host(&|| site.open(), binaries, &at.clock)
        .with_beside(vec![next])
        .expect("the documents");
    publish(&mut next, published(true, true));
    hold(
        "published again",
        &mut at,
        &[(&everyones, MEMBERS), (&public, ALL), (&linked, BY_LINK)],
    );
}

/// A deploy after which a page lists levels: who reads it may no more
/// change it, so nobody writes a published row that has its audience, or
/// makes one on it, until a publish declares the levels. A row with an
/// audience of its own is written as it was.
pub fn levels_come_to_a_page(site: &dyn Site, binaries: &Binaries) {
    let flat = |mut document: Value, type_name: &str| {
        document["types"][type_name]["audience"]
            .as_object_mut()
            .expect("an audience")
            .shift_remove("levels");
        document
    };
    let compiled = flat(pages(&[]), "Page");
    deploy(site, binaries, &compiled);
    On::page(site, EVERYONES, "named", &[BEN]);
    let mut at = Both::over(site, binaries, &compiled, flat(records(), "Record"));
    let (ann, ben) = (person(ANN), person(BEN));
    let record = at.make(&ben, "Record", "elm", EVERYONES);
    let mut own = about("Record", "ash", &ben, EVERYONES);
    own["data"]["audience"] = json!("private");
    let own = text(&does(&mut at.runtime, &ben, own)["id"]);
    let renames = |id: &str| update("Record", id, json!({"title": "fir"}));

    let plan = deploy_plan(site, binaries, &pages(&[]));
    for phase in ["expand", "contract"] {
        ran(binaries, &site.url(), &plan, phase).unwrap_or_else(|refused| panic!("{refused}"));
        let mut other = at.another();
        for runtime in [&mut at.runtime, &mut other] {
            for caller in [&ann, &ben] {
                assert_eq!(
                    does(runtime, caller, get("Record", &record))["title"],
                    "elm"
                );
                lacks(runtime, caller, "edit", renames(&record));
                let made = about("Record", "x", caller, EVERYONES);
                lacks(runtime, caller, "edit", made);
            }
            does(
                runtime,
                &ben,
                update("Record", &own, json!({"title": "ash"})),
            );
            // A pin has no audience, and points at a page its caller reads.
            does(runtime, &ben, about("Pin", "pin", &ben, EVERYONES));
        }
        publishes_nothing(&mut at, flat(records(), "Record"));
    }

    let mut next = host(&|| site.open(), binaries, &at.clock)
        .with_beside(vec![pages(&[])])
        .expect("the documents");
    publish(&mut next, records());
    lacks(&mut next, &ben, "edit", renames(&record));
    does(&mut next, &ann, renames(&record));
}

/// A deploy after which a page is kept when it is deleted: one its server
/// deletes is not there to point at or to filter by, as one it removes is
/// not.
pub fn a_page_comes_to_keep_its_deleted(site: &dyn Site, binaries: &Binaries) {
    let mut compiled = pages(&[]);
    compiled["types"]["Page"]["fields"]
        .as_array_mut()
        .expect("fields")
        .retain(|field| field["name"] != "deletedAt");
    let mut at = Both::of(site, binaries, &compiled, records());
    let ann = person(ANN);
    at.make(&ann, "Pin", "elm", super::beside::SHARED);
    at.make(&ann, "Pin", "ash", super::beside::KEPT);
    let paged = json!({"page": {"title": {"isNull": false}}});
    assert_eq!(
        titles(&mut at.runtime, &ann, "Pin", paged.clone()),
        ["ash", "elm"]
    );

    let plan = deploy_plan(site, binaries, &pages(&[]));
    ran(binaries, &site.url(), &plan, "expand").unwrap_or_else(|refused| panic!("{refused}"));
    let now = if site.postgres() {
        "now()"
    } else {
        "'2026-01-01T00:00:00.000Z'"
    };
    at.sql(&format!(
        "UPDATE page SET deleted_at = {now} WHERE id = '{}'",
        column(super::beside::KEPT)
    ));
    let on_kept = about("Pin", "x", &ann, super::beside::KEPT);
    let mut other = at.another();
    for phase in ["expand", "contract"] {
        ran(binaries, &site.url(), &plan, phase).unwrap_or_else(|refused| panic!("{refused}"));
        for runtime in [&mut at.runtime, &mut other] {
            assert_eq!(
                titles(runtime, &ann, "Pin", paged.clone()),
                ["elm"],
                "{phase}"
            );
            let gone = refused(runtime, &ann, on_kept.clone());
            assert!(gone.message.contains("does not exist"), "{gone:?}");
        }
        publishes_nothing(&mut at, records());
    }
}
