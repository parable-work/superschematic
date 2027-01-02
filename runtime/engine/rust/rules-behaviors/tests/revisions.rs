//! Revisions on the pure core (D16, D103 step 4), through the core's public
//! API over a source in memory: the declaration's owned field, computed
//! field and sub-tables; the config held to its schema; a revision at a
//! create and at each change, none at a change of nothing, read a page at
//! a time; the review step's guard, its permission and its states; an
//! approval's write of the own fields through Cx::update, its revision kept
//! with its proposal; propose's evidence, checked against other types' rows
//! as the run reads them; and the config held while the table has rows.
//! And what a history is for (#1360): changes that follow each other in one
//! revision, names, restores, and the old ones deleted, each reading and
//! writing as many rows on a long history as on a short one.

#[path = "support/soft.rs"]
mod soft;
mod support;

use serde_json::{json, Value};
use soft::{vetoed, Soft};
use superschematic_rules::{
    Action, Answer, Command, Core, FieldSpec, Outcome, ReadRequest, Refusal, Row, RowWrite, Source,
    SubRow, TypeSpec, UseSpec,
};
use superschematic_rules_behaviors::{core, revisions};
use support::{caller, changed, define, refused, result, shape, veto_of, Host};

const USE: &str = "Revisions";

fn document(config: Value) -> TypeSpec {
    TypeSpec::new("Document")
        .with(UseSpec::on_type(USE, config))
        .with_field(FieldSpec::new("title", "string"))
        .with_field(FieldSpec::new("body", "string"))
}

fn reviewed() -> Host {
    Host::new(
        core(),
        document(json!({"review": {"permission": "documents.review"}})),
    )
}

fn revisions_of(host: &mut Host, key: &str, params: Value) -> Value {
    result(host.invoke(&caller("alice", &[]), key, USE, "listRevisions", params))
}

#[test]
fn the_declaration_keeps_its_number_owned_its_count_computed_and_two_sub_tables() {
    let registered = core();
    let declaration = registered.declaration(revisions::NAME).expect("registered");
    assert!(declaration.has_field(revisions::REVISION));
    assert!(!declaration.is_computed(revisions::REVISION));
    assert!(declaration.is_computed(revisions::PENDING_PROPOSALS));
    let tables: Vec<(&str, Option<&str>)> = declaration
        .tables
        .iter()
        .map(|table| (table.name.as_str(), table.key.as_deref()))
        .collect();
    assert_eq!(
        tables,
        [
            ("revisions", Some("revision")),
            ("proposals", Some("proposal"))
        ]
    );
    assert!(define(&core(), &document(json!({}))).is_ok());
    assert_eq!(
        shape(&core(), &document(json!({"review": {}, "keeps": 3}))),
        [
            "/config: unknown key \"keeps\"",
            "/config/review: must have required property 'permission'"
        ]
    );
}

#[test]
fn listing_proposals_reports_a_states_type_or_its_value() {
    let mut host = reviewed();
    let alice = caller("alice", &[]);
    changed(host.create(&alice, "d1", json!({"title": "Plan"})));
    let mut issues = |params: Value| {
        refused(host.invoke(&alice, "d1", USE, "listProposals", params))["details"]["issues"]
            .clone()
    };
    assert_eq!(
        issues(json!({"state": 1, "extra": true, "limit": 0})),
        json!([
            {"path": "", "message": "must NOT have additional properties: extra"},
            {"path": "/limit", "message": "must be >= 1"},
            {"path": "/state", "message": "must be string"}
        ])
    );
    assert_eq!(
        issues(json!({"state": "other"})),
        json!([{"path": "/state", "message": r#"must be equal to one of the allowed values: "pending", "approved", "rejected""#}])
    );
}

#[test]
fn a_create_keeps_revision_one_and_each_change_the_next_and_a_change_of_nothing_none() {
    let mut host = reviewed();
    let alice = caller("alice", &[]);
    changed(host.create(&alice, "d1", json!({"title": "Plan"})));
    changed(host.update(&alice, "d1", json!({"body": "Draft."})));
    let same = changed(host.update(&alice, "d1", json!({"body": "Draft."})));
    assert!(same.sub_rows.is_empty(), "{:?}", same.sub_rows);
    assert_eq!(host.row("d1").owned[USE]["revision"], json!(2));
    let first = revisions_of(&mut host, "d1", json!({"limit": 1}));
    assert_eq!(first["items"][0]["data"], json!({"title": "Plan"}));
    let next = first["next"].as_str().expect("a cursor").to_owned();
    let second = revisions_of(&mut host, "d1", json!({"limit": 1, "cursor": next}));
    assert_eq!(
        second,
        json!({"items": [{"revision": 2, "data": {"title": "Plan", "body": "Draft."}, "createdBy": "alice", "createdAt": support::START}], "next": null})
    );
    let missing = refused(host.invoke(&alice, "d1", USE, "getRevision", json!({"revision": 3})));
    assert_eq!(
        (missing["code"].clone(), missing["message"].clone()),
        (
            json!("not_found"),
            json!("Document d1 has revisions 1 to 2, not revision 3")
        )
    );
}

#[test]
fn review_needs_its_config_and_its_permission_and_an_approval_writes_through_an_update() {
    let wes = caller("wes", &[]);
    let rae = caller("rae", &["documents.review"]);
    let mut plain = Host::new(core(), document(json!({})));
    changed(plain.create(&wes, "d1", json!({"title": "Plan"})));
    let (code, _) =
        veto_of(plain.invoke(&wes, "d1", USE, "propose", json!({"patch": {"title": "X"}})));
    assert_eq!(code, "no_review");

    let mut host = reviewed();
    changed(host.create(&wes, "d1", json!({"title": "Plan"})));
    let nothing = refused(host.invoke(
        &wes,
        "d1",
        USE,
        "propose",
        json!({"patch": {"title": "Plan"}}),
    ));
    assert_eq!(
        nothing["details"]["issues"],
        json!([{"path": "/patch", "message": "changes nothing: Document d1 already has these fields"}])
    );
    let proposed = result(host.invoke(
        &wes,
        "d1",
        USE,
        "propose",
        json!({"patch": {"body": "Proposed."}, "note": "Fills it in."}),
    ));
    assert_eq!(
        [&proposed["id"], &proposed["state"], &proposed["base"]],
        [&json!(1), &json!("pending"), &json!(1)]
    );
    assert_eq!(host.row("d1").own.get("body"), None);
    assert_eq!(
        host.read_fields("d1", USE, "proposals")[revisions::PENDING_PROPOSALS],
        json!(1)
    );
    let forbidden = refused(host.invoke(&wes, "d1", USE, "approve", json!({"proposal": 1})));
    assert_eq!(
        forbidden["message"],
        "wes may not approve a proposal on Document d1: it needs permission documents.review"
    );
    let approval = changed(host.invoke(&rae, "d1", USE, "approve", json!({"proposal": 1})));
    let RowWrite::Update { own, owned, .. } = &approval.rows[0] else {
        panic!("{:?}", approval.rows)
    };
    assert_eq!(own.get("body"), Some(&json!("Proposed.")));
    assert_eq!(owned[USE]["revision"], json!(2));
    assert_eq!(
        [
            &approval.result["state"],
            &approval.result["reviewedBy"],
            &approval.result["revision"]
        ],
        [&json!("approved"), &json!("rae"), &json!(2)]
    );
    let kept = result(host.invoke(&rae, "d1", USE, "getRevision", json!({"revision": 2})));
    assert_eq!(
        [&kept["data"], &kept["proposal"], &kept["createdBy"]],
        [
            &json!({"title": "Plan", "body": "Proposed."}),
            &json!(1),
            &json!("rae")
        ]
    );
    let (code, details) = veto_of(host.invoke(&rae, "d1", USE, "approve", json!({"proposal": 1})));
    assert_eq!(
        (code.as_str(), details),
        ("not_pending", json!({"proposal": 1, "state": "approved"}))
    );
    let unknown = refused(host.invoke(&rae, "d1", USE, "reject", json!({"proposal": 7})));
    assert_eq!(
        unknown["details"]["issues"],
        json!([{"path": "/proposal", "message": "Document d1 has no proposal 7"}])
    );
}

#[test]
fn evidence_is_checked_against_the_rows_the_run_reads_and_kept_as_given() {
    let wes = caller("wes", &[]);
    let mut host = reviewed();
    let note = TypeSpec::new("Note").with_field(FieldSpec::new("title", "string"));
    host.memory.specs.insert("Note".into(), note);
    host.memory
        .specs
        .insert("Document".into(), host.spec.clone());
    host.memory.others.insert(
        ("Note".into(), "n1".into()),
        Row {
            own: support::object(json!({"title": "n1"})),
            owned: Default::default(),
            version: 1,
        },
    );
    changed(host.create(&wes, "d1", json!({"title": "Plan"})));
    changed(host.create(&wes, "d2", json!({"title": "Brief"})));
    changed(host.update(&wes, "d2", json!({"body": "v2"})));
    let cited = result(host.invoke(
        &wes,
        "d1",
        USE,
        "propose",
        json!({"patch": {"body": "Cited."}, "evidence": [{"schema": "Note", "id": "n1"}, {"schema": "Document", "id": "d2", "revision": 2}]}),
    ));
    assert_eq!(
        cited["evidence"],
        json!([{"schema": "Note", "id": "n1"}, {"schema": "Document", "id": "d2", "revision": 2}])
    );
    let refusal = refused(host.invoke(
        &wes,
        "d1",
        USE,
        "propose",
        json!({"patch": {"body": "Again."}, "evidence": [
            {"schema": "Nope", "id": "n2"},
            {"schema": "Note", "id": "n9"},
            {"schema": "Note", "id": "n1", "revision": 1},
            {"schema": "Document", "id": "d2", "revision": 3}
        ]}),
    ));
    assert_eq!(
        refusal["details"]["issues"],
        json!([
            {"path": "/evidence/0/schema", "message": "Nope is not a type of this database"},
            {"path": "/evidence/1/id", "message": "Note n9 does not exist"},
            {"path": "/evidence/2/revision", "message": "Note does not compose Revisions, so Note n1 has no revision to cite"},
            {"path": "/evidence/3/revision", "message": "Document d2 has revisions 1 to 2, not 3"}
        ])
    );
}

#[test]
fn revisions_stays_on_a_table_with_rows_and_its_review_may_change() {
    let alice = caller("alice", &[]);
    let mut host = reviewed();
    changed(host.create(&alice, "d1", json!({"title": "Plan"})));
    let before = host.spec.clone();
    let publish = |host: &mut Host, after: &TypeSpec| {
        let command = Command::new(
            alice.clone(),
            support::START,
            Action::Publish {
                from: Some(before.clone()),
            },
        );
        host.core
            .drive(after, &command, &mut host.memory)
            .into_result()
    };
    let removed = publish(&mut host, &TypeSpec::new("Document")).expect_err("refused");
    assert_eq!(removed.code.as_str(), "incompatible_change");
    assert!(
        removed.message.ends_with(
            "behavior Revisions cannot be removed from type Document, which has instances: the revisions and proposals its instances have would stay behind with nothing to delete them"
        ),
        "{}",
        removed.message
    );
    assert!(publish(&mut host, &document(json!({}))).is_ok());
}

/// A restore records a revision of what its patch changed, and none when it
/// changed nothing (#1360).
#[test]
fn a_restore_records_a_revision_of_its_patch_alone() {
    let who = caller("alice", &[]);
    let mut host = Soft::new(core(), [document(json!({}))]);
    host.create("Document", &who, 1, "d1", json!({"title": "One"}))
        .unwrap();
    for (patch, revision) in [(json!({}), 1), (json!({"title": "Two"}), 2)] {
        host.delete("Document", &who, 2, "d1").unwrap();
        host.restore("Document", &who, 3, "d1", patch).unwrap();
        assert_eq!(
            host.owned("Document", "d1", USE, revisions::REVISION),
            revision
        );
        let kept = host.sub_rows("Document", "d1", USE, "revisions").len();
        assert_eq!(json!(kept), revision);
    }
}

// ---- a history a person can use (#1360) ----

const MINUTE: i64 = 60_000;
const DAY: i64 = 86_400_000;

/// A page of a wiki: its audience, where it sits and its owner are fields
/// of it, as a host marks them.
fn page(config: Value) -> TypeSpec {
    TypeSpec::new("Page")
        .with(UseSpec::on_type(USE, config))
        .with_field(FieldSpec::new("title", "string").required())
        .with_field(FieldSpec::new("body", "Generic.JSON"))
        .with_field(FieldSpec::new("icon", "string"))
        .with_field(FieldSpec::new("state", "string").required())
        .with_field(FieldSpec::relation("parentId", "Identity.UUID", "parent", "Page").unrestored())
        .with_field(FieldSpec::new("audience", "string").unrestored())
        .with_field(FieldSpec::new("ownerId", "Identity.UUID").unrestored())
}

/// Pages, and who writes them.
struct Wiki(Soft);

impl Wiki {
    fn new(config: Value) -> Wiki {
        let mut wiki = Wiki(Soft::new(core(), [page(config)]));
        wiki.create("p1");
        wiki
    }

    fn create(&mut self, key: &str) {
        let own = json!({"title": "Page", "state": "draft"});
        self.0
            .create("Page", &caller("ann", &[]), 0, key, own)
            .unwrap();
    }

    fn write(&mut self, who: &str, now: i64, patch: Value) {
        self.0
            .update("Page", &caller(who, &[]), now, "p1", patch)
            .unwrap();
    }

    fn call(&mut self, now: i64, operation: &str, params: Value) -> Result<Value, Refusal> {
        let who = caller("ann", &["review"]);
        let operation = format!("{USE}.{operation}");
        self.0.call("Page", &who, now, "p1", &operation, params)
    }

    fn done(&mut self, now: i64, operation: &str, params: Value) -> Value {
        self.call(now, operation, params).expect("it runs")
    }

    fn items(&mut self, params: Value) -> Vec<Value> {
        self.done(0, "listRevisions", params)["items"]
            .as_array()
            .expect("items")
            .clone()
    }

    fn latest(&self) -> i64 {
        self.0
            .owned("Page", "p1", USE, "revision")
            .as_i64()
            .expect("a revision")
    }

    fn numbers(&self) -> Vec<i64> {
        self.0
            .sub_rows("Page", "p1", USE, "revisions")
            .iter()
            .map(|(key, _)| key.parse().expect("a number"))
            .collect()
    }
}

fn folding() -> Value {
    json!({"fold": {"quietMinutes": 5}, "review": {"permission": "review"}})
}

#[test]
fn fold_and_keep_are_held_to_their_schema() {
    assert!(define(
        &core(),
        &page(json!({"fold": {"quietMinutes": 60}, "keep": {"days": 3650}}))
    )
    .is_ok());
    assert_eq!(
        shape(
            &core(),
            &page(json!({"fold": {"quietMinutes": 61}, "keep": {}}))
        ),
        [
            "/config/fold/quietMinutes: must be <= 60",
            "/config/keep: must have required property 'days'"
        ]
    );
    assert_eq!(
        shape(
            &core(),
            &page(json!({"fold": true, "keep": {"days": 0.5, "for": 1}}))
        ),
        [
            "/config/fold: must be object",
            "/config/keep: unknown key \"for\"",
            "/config/keep/days: must be >= 1",
            "/config/keep/days: must be integer"
        ]
    );
}

#[test]
fn letters_typed_one_after_another_make_one_revision() {
    let mut wiki = Wiki::new(folding());
    let mut typed = String::new();
    for (n, letter) in ('a'..='z').enumerate() {
        typed.push(letter);
        wiki.write("ann", 120 * (n as i64 + 1), json!({"title": typed}));
    }
    assert_eq!(
        wiki.items(json!({})),
        [
            json!({"revision": 1, "data": {"title": typed, "state": "draft"},
            "createdBy": "ann", "createdAt": 0, "updatedAt": 26 * 120, "editors": ["ann"]})
        ]
    );
    assert_eq!(wiki.latest(), 1);
}

#[test]
fn two_people_who_write_at_once_are_both_editors_of_one_revision() {
    let mut wiki = Wiki::new(folding());
    for (n, who) in ["bob", "ann", "bob", "cy"].into_iter().enumerate() {
        wiki.write(
            who,
            MINUTE * (n as i64 + 1),
            json!({"title": format!("{who} {n}")}),
        );
    }
    let items = wiki.items(json!({"data": false}));
    assert_eq!(items.len(), 1);
    assert_eq!(items[0]["editors"], json!(["ann", "bob", "cy"]));
    assert_eq!(items[0]["createdBy"], "ann");
    assert_eq!(items[0].get("data"), None);
}

#[test]
fn a_pause_and_an_hour_each_start_a_revision() {
    let mut wiki = Wiki::new(folding());
    // A minute short of the pause, over and over, until the hour is over.
    for n in 1..=16 {
        wiki.write("ann", 4 * MINUTE * n, json!({"title": format!("t{n}")}));
    }
    let made: Vec<Value> = wiki
        .items(json!({}))
        .iter()
        .map(|item| json!([item["createdAt"], item["updatedAt"]]))
        .collect();
    let at = |minutes: i64| minutes * MINUTE;
    assert_eq!(made, [json!([0, at(56)]), json!([at(60), at(64)])]);
    // The pause itself is no longer in it.
    wiki.write("ann", at(69) - 1, json!({"title": "in time"}));
    assert_eq!(wiki.latest(), 2);
    wiki.write("ann", at(74) - 1, json!({"title": "late"}));
    assert_eq!(wiki.latest(), 3);
}

#[test]
fn a_name_a_proposal_and_an_approval_each_end_a_revision() {
    // A name, and a name taken away.
    let mut wiki = Wiki::new(folding());
    wiki.done(1, "nameRevision", json!({"revision": 1, "name": "First"}));
    wiki.write("ann", 2, json!({"title": "two"}));
    assert_eq!(wiki.latest(), 2);
    wiki.done(3, "nameRevision", json!({"revision": 2, "name": "Second"}));
    wiki.done(4, "nameRevision", json!({"revision": 2, "name": null}));
    wiki.write("ann", 5, json!({"title": "three"}));
    assert_eq!(wiki.latest(), 3);

    // A proposal ends the revision it was made against, whatever becomes of
    // it, and one that is approved ends the one it makes.
    let proposed = wiki.done(6, "propose", json!({"patch": {"title": "four"}}));
    assert_eq!(proposed["base"], 3);
    wiki.done(7, "approve", json!({"proposal": 1}));
    assert_eq!(wiki.latest(), 4);
    wiki.write("ann", 8, json!({"title": "five"}));
    assert_eq!(wiki.latest(), 5);
    wiki.done(9, "propose", json!({"patch": {"title": "six"}}));
    wiki.write("ann", 10, json!({"title": "six"}));
    assert_eq!(wiki.latest(), 6);
    // An approval that changes nothing names the revision there is, which
    // takes no more.
    let approved = wiki.done(11, "approve", json!({"proposal": 2}));
    assert_eq!(approved["revision"], 6);
    wiki.write("ann", 12, json!({"title": "seven"}));
    assert_eq!(wiki.latest(), 7);
    let titles: Vec<Value> = wiki
        .items(json!({}))
        .iter()
        .map(|item| item["data"]["title"].clone())
        .collect();
    assert_eq!(
        titles,
        ["Page", "two", "three", "four", "five", "six", "seven"]
    );
}

#[test]
fn a_name_is_trimmed_kept_with_who_gave_it_and_taken_away() {
    let mut wiki = Wiki::new(json!({}));
    wiki.write("bob", 1, json!({"title": "Two"}));
    let named = wiki.done(
        5,
        "nameRevision",
        json!({"revision": 1, "name": "  Sent to print "}),
    );
    assert_eq!(
        named,
        json!({"revision": 1, "createdBy": "ann", "createdAt": 0,
            "name": "Sent to print", "namedBy": "ann", "namedAt": 5})
    );
    // The same name again says nothing new.
    let again = wiki.done(
        6,
        "nameRevision",
        json!({"revision": 1, "name": "Sent to print"}),
    );
    assert_eq!(again["namedAt"], 5);
    // Two may have one name.
    wiki.done(
        7,
        "nameRevision",
        json!({"revision": 2, "name": "Sent to print"}),
    );
    assert_eq!(wiki.items(json!({"named": true})).len(), 2);
    let bare = wiki.done(8, "nameRevision", json!({"revision": 1, "name": null}));
    assert_eq!(
        bare,
        json!({"revision": 1, "createdBy": "ann", "createdAt": 0})
    );
    let named: Vec<Value> = wiki
        .items(json!({"named": true, "data": false}))
        .iter()
        .map(|item| item["revision"].clone())
        .collect();
    assert_eq!(named, [2]);

    let longest = "é".repeat(200);
    wiki.done(
        9,
        "nameRevision",
        json!({"revision": 1, "name": format!(" {longest} ")}),
    );
    for (name, message) in [
        (json!(""), "must NOT have fewer than 1 characters"),
        (json!("  "), "must NOT have fewer than 1 characters"),
        (
            json!(format!("{longest}é")),
            "must NOT have more than 200 characters",
        ),
        (json!(7), "must be string,null"),
    ] {
        let refusal = wiki
            .call(10, "nameRevision", json!({"revision": 1, "name": name}))
            .expect_err("refused");
        assert_eq!(
            refusal.details.expect("details")["issues"][0]["message"],
            message
        );
    }
    let missing = wiki
        .call(10, "nameRevision", json!({"revision": 3, "name": "x"}))
        .expect_err("refused");
    assert_eq!(
        missing.message,
        "Page p1 has revisions 1 to 2, not revision 3"
    );
}

#[test]
fn a_list_is_read_from_either_end_and_no_cursor_serves_both() {
    let mut wiki = Wiki::new(json!({}));
    for n in 2..=5 {
        wiki.write("ann", n, json!({"title": format!("t{n}")}));
    }
    let mut read = |params: Value| {
        let page = wiki.done(0, "listRevisions", params);
        let numbers: Vec<i64> = page["items"]
            .as_array()
            .expect("items")
            .iter()
            .map(|item| item["revision"].as_i64().expect("a number"))
            .collect();
        (numbers, page["next"].clone())
    };
    let (numbers, newer) = read(json!({"limit": 2}));
    assert_eq!(numbers, [1, 2]);
    assert_eq!(
        read(json!({"limit": 3, "cursor": newer})),
        (vec![3, 4, 5], Value::Null)
    );
    let (numbers, older) = read(json!({"limit": 2, "newest": true}));
    assert_eq!(numbers, [5, 4]);
    let (numbers, last) = read(json!({"limit": 2, "newest": true, "cursor": older}));
    assert_eq!(numbers, [3, 2]);
    assert_eq!(
        read(json!({"limit": 2, "newest": true, "cursor": last})),
        (vec![1], Value::Null)
    );
    for params in [
        json!({"cursor": older}),
        json!({"cursor": newer, "newest": true}),
    ] {
        let refusal = wiki.call(0, "listRevisions", params).expect_err("refused");
        assert_eq!(
            refusal.details.expect("details")["issues"],
            json!([{"path": "/cursor", "message": "is not a cursor this operation returned"}])
        );
    }
}

#[test]
fn a_restore_writes_what_a_revision_holds_as_a_revision_of_its_own() {
    let mut wiki = Wiki::new(folding());
    let body = json!({"kind": "note", "meta": {"a": 1, "b": [1, 2]}});
    wiki.write(
        "ann",
        1,
        json!({"body": body, "audience": "private", "parentId": "p7"}),
    );
    wiki.done(2, "nameRevision", json!({"revision": 1, "name": "Good"}));
    wiki.write(
        "bob",
        3,
        json!({
            "title": "Later", "icon": "star", "state": "ready", "audience": "everyone",
            "parentId": "p9", "ownerId": "bob",
            "body": {"kind": "essay", "meta": {"a": null, "c": 3}, "more": true},
        }),
    );
    let done = wiki.done(4, "restoreRevision", json!({"revision": 1}));
    assert_eq!(
        done,
        json!({"restored": true, "revision": 3, "fields": ["title", "body", "icon", "state"]})
    );
    // Who may read it, where it sits and whose it is stay.
    let own = wiki.0.row("Page", "p1").own;
    assert_eq!(
        Value::Object(own),
        json!({"title": "Page", "state": "draft", "body": body,
            "audience": "everyone", "parentId": "p9", "ownerId": "bob"})
    );
    let items = wiki.items(json!({"newest": true, "limit": 1, "data": false}));
    assert_eq!(
        items,
        [json!({"revision": 3, "createdBy": "ann", "createdAt": 4, "restoredFrom": 1})]
    );

    // What is there already is no restore, and makes no revision.
    let again = wiki.done(5, "restoreRevision", json!({"revision": 1}));
    assert_eq!(
        again,
        json!({"restored": false, "revision": 3, "fields": []})
    );
    assert_eq!(wiki.latest(), 3);
    // The one a restore made takes no change.
    wiki.write("ann", 6, json!({"title": "On from there"}));
    assert_eq!(wiki.latest(), 4);
    // Undone by the same means, one field of it alone.
    let undone = wiki.done(
        7,
        "restoreRevision",
        json!({"revision": 2, "fields": ["icon"]}),
    );
    assert_eq!(
        undone,
        json!({"restored": true, "revision": 5, "fields": ["icon"]})
    );
    assert_eq!(wiki.0.row("Page", "p1").own["title"], "On from there");
}

#[test]
fn a_restore_refuses_the_fields_that_say_who_reads_the_row_and_where_it_sits() {
    let mut wiki = Wiki::new(json!({}));
    wiki.write(
        "ann",
        1,
        json!({"audience": "private", "parentId": "p2", "ownerId": "bob"}),
    );
    for field in ["audience", "parentId", "ownerId"] {
        let refusal = wiki
            .call(
                2,
                "restoreRevision",
                json!({"revision": 1, "fields": ["title", field]}),
            )
            .expect_err("refused");
        assert_eq!(
            refusal.message,
            format!("behavior Revisions vetoes restoreRevision of Page p1: a restore does not change {field} of Page p1")
        );
        assert_eq!(
            vetoed(Err(refusal)),
            ("not_restorable".to_owned(), json!({"field": field}))
        );
    }
    let refusal = wiki
        .call(
            2,
            "restoreRevision",
            json!({"revision": 1, "fields": ["titel"]}),
        )
        .expect_err("refused");
    assert_eq!(
        refusal.details.expect("details")["issues"],
        json!([{"path": "/fields/0", "message": "titel is not a field of Page"}])
    );
    assert_eq!(wiki.latest(), 2);
}

/// A table that has changed since the revision (#1360): a field that is gone
/// is left out, and one that came after is cleared where it may be.
#[test]
fn a_restore_across_a_change_of_the_table_writes_the_fields_it_has() {
    let mut host = Host::new(
        core(),
        TypeSpec::new("Page")
            .with(UseSpec::on_type(USE, json!({})))
            .with_field(FieldSpec::new("name", "string"))
            .with_field(FieldSpec::new("body", "string")),
    );
    let ann = caller("ann", &[]);
    changed(host.create(&ann, "p1", json!({"name": "Old", "body": "text"})));
    host.spec = page(json!({}));
    let row = host.memory.rows.get_mut("p1").expect("the row");
    row.own = support::object(json!({"title": "New", "state": "draft", "icon": "star"}));
    let done = result(host.invoke(&ann, "p1", USE, "restoreRevision", json!({"revision": 1})));
    assert_eq!(done["fields"], json!(["body", "icon"]));
    assert_eq!(
        Value::Object(host.row("p1").own.clone()),
        json!({"title": "New", "state": "draft", "body": "text"})
    );
    let done = result(host.invoke(
        &ann,
        "p1",
        USE,
        "restoreRevision",
        json!({"revision": 1, "fields": ["name", "title"]}),
    ));
    assert_eq!(done["restored"], json!(false));
}

#[test]
fn a_revision_with_no_name_goes_when_its_days_are_over_and_no_other_does() {
    let mut wiki = Wiki::new(json!({"keep": {"days": 10}, "review": {"permission": "review"}}));
    let expire = |wiki: &Wiki| wiki.0.armed_at("Page", "p1", USE, "expire");
    // The latest never goes, so a row with no other has nothing armed.
    assert_eq!(expire(&wiki), None);
    for n in 2..=8 {
        wiki.write("ann", n * DAY, json!({"title": format!("t{n}")}));
        assert_eq!(
            expire(&wiki),
            Some(12 * DAY),
            "one deadline, the oldest's end"
        );
    }
    wiki.done(
        8 * DAY,
        "nameRevision",
        json!({"revision": 2, "name": "Kept"}),
    );
    // Made against 8, and it cites 4 of its own row; approved, it makes 9.
    let evidence = json!([{"schema": "Page", "id": "p1", "revision": 4}]);
    wiki.done(
        8 * DAY,
        "propose",
        json!({"patch": {"title": "t9"}, "evidence": evidence}),
    );
    wiki.done(9 * DAY, "approve", json!({"proposal": 1}));
    wiki.write("ann", 9 * DAY, json!({"title": "t10"}));

    assert_eq!(wiki.0.fall_due(12 * DAY), ["expire"]);
    assert_eq!(wiki.numbers(), [2, 3, 4, 5, 6, 7, 8, 9, 10]);
    // Revision 4 replaced 3 on day 4: a run deletes 3 and passes the ones
    // that stay.
    assert_eq!(expire(&wiki), Some(14 * DAY));
    assert_eq!(wiki.0.fall_due(14 * DAY), ["expire"]);
    assert_eq!(wiki.numbers(), [2, 4, 5, 6, 7, 8, 9, 10]);
    assert_eq!(expire(&wiki), Some(16 * DAY));
    // Late, one run takes every one due, and none is left to wait for.
    assert_eq!(wiki.0.fall_due(90 * DAY), ["expire"]);
    assert_eq!(wiki.numbers(), [2, 4, 8, 9, 10]);
    assert_eq!(expire(&wiki), None);

    // What is gone is said to be gone.
    let gone = wiki
        .call(0, "getRevision", json!({"revision": 5}))
        .expect_err("gone");
    assert_eq!(gone.message, "Page p1 no longer keeps revision 5");
    // A name taken away gives the revision its days again. The one that
    // replaced it is gone, so they are over with that one's.
    wiki.done(
        90 * DAY,
        "nameRevision",
        json!({"revision": 2, "name": null}),
    );
    assert_eq!(expire(&wiki), Some(12 * DAY));
    assert_eq!(wiki.0.fall_due(90 * DAY), ["expire"]);
    assert_eq!(wiki.numbers(), [4, 8, 9, 10]);
}

/// What a page said for a hundred days is there for the full days after the
/// edit that replaced it (#1360): its own age counts for nothing.
#[test]
fn a_revision_keeps_its_days_from_when_it_was_replaced() {
    let mut wiki = Wiki::new(json!({"keep": {"days": 90}, "fold": {"quietMinutes": 5}}));
    let expire = |wiki: &Wiki| wiki.0.armed_at("Page", "p1", USE, "expire");
    wiki.write("ann", 100 * DAY, json!({"title": "edited"}));
    assert_eq!(expire(&wiki), Some(190 * DAY));
    // What folds into the new one does not move the end of the old.
    wiki.write("ann", 100 * DAY + MINUTE, json!({"title": "again"}));
    assert_eq!(wiki.latest(), 2);
    assert_eq!(expire(&wiki), Some(190 * DAY));
    assert!(wiki.0.fall_due(190 * DAY - 1).is_empty());
    assert_eq!(wiki.numbers(), [1, 2]);
    assert_eq!(wiki.0.fall_due(190 * DAY), ["expire"]);
    assert_eq!(wiki.numbers(), [2]);
}

/// A name between two revisions does not hide when the first was replaced.
#[test]
fn a_named_revision_still_says_when_it_replaced_the_one_before() {
    let mut wiki = Wiki::new(json!({"keep": {"days": 10}}));
    let expire = |wiki: &Wiki| wiki.0.armed_at("Page", "p1", USE, "expire");
    wiki.write("ann", 20 * DAY, json!({"title": "two"}));
    wiki.done(
        20 * DAY,
        "nameRevision",
        json!({"revision": 2, "name": "Kept"}),
    );
    wiki.write("ann", 25 * DAY, json!({"title": "three"}));
    wiki.write("ann", 26 * DAY, json!({"title": "four"}));
    assert_eq!(expire(&wiki), Some(30 * DAY));
    assert_eq!(wiki.0.fall_due(30 * DAY), ["expire"]);
    assert_eq!(wiki.numbers(), [2, 3, 4]);
    assert_eq!(expire(&wiki), Some(36 * DAY));
    // Its name taken away, 2 has its days from when 3 replaced it.
    wiki.done(
        30 * DAY,
        "nameRevision",
        json!({"revision": 2, "name": null}),
    );
    assert_eq!(expire(&wiki), Some(35 * DAY));
}

/// A revision a proposal holds never goes, so once its days are over the
/// deadline is for the first that does, and not in the past at each change.
#[test]
fn a_change_arms_no_run_for_a_revision_a_proposal_holds() {
    let mut wiki = Wiki::new(json!({"keep": {"days": 10}, "review": {"permission": "review"}}));
    let expire = |wiki: &Wiki| wiki.0.armed_at("Page", "p1", USE, "expire");
    let propose = |wiki: &mut Wiki, day: i64| {
        wiki.done(
            day * DAY,
            "propose",
            json!({"patch": {"title": "proposed"}}),
        );
    };
    propose(&mut wiki, 0);
    wiki.write("ann", DAY, json!({"title": "two"}));
    propose(&mut wiki, 1);
    assert_eq!(wiki.0.fall_due(11 * DAY), ["expire"]);
    assert_eq!(wiki.numbers(), [1, 2]);
    // Both that were replaced are held: there is nothing to wait for.
    wiki.write("ann", 20 * DAY, json!({"title": "three"}));
    assert_eq!(expire(&wiki), None);
    // Now 3 was replaced, and goes on day 31.
    wiki.write("ann", 21 * DAY, json!({"title": "four"}));
    assert_eq!(expire(&wiki), Some(31 * DAY));
    wiki.write("ann", 22 * DAY, json!({"title": "five"}));
    assert_eq!(expire(&wiki), Some(31 * DAY));
    // Of a row with very many proposals a change reads no more than so many,
    // and leaves the rest to the run.
    for _ in 0..199 {
        propose(&mut wiki, 22);
    }
    wiki.write("ann", 23 * DAY, json!({"title": "six"}));
    assert_eq!(expire(&wiki), Some(11 * DAY));
    assert_eq!(wiki.0.fall_due(23 * DAY), ["expire"]);
    assert_eq!(expire(&wiki), Some(31 * DAY));
    assert_eq!(wiki.0.fall_due(31 * DAY), ["expire"]);
    assert_eq!(wiki.numbers(), [1, 2, 4, 5, 6]);
}

#[test]
fn a_restored_row_deletes_its_old_revisions_again() {
    let mut wiki = Wiki::new(json!({"keep": {"days": 10}}));
    let ann = caller("ann", &[]);
    wiki.write("ann", DAY, json!({"title": "two"}));
    wiki.0.delete("Page", &ann, DAY, "p1").unwrap();
    assert_eq!(wiki.0.armed("Page", "p1"), []);
    wiki.0
        .restore("Page", &ann, 2 * DAY, "p1", json!({}))
        .unwrap();
    assert_eq!(wiki.0.armed_at("Page", "p1", USE, "expire"), Some(11 * DAY));
    wiki.0.fall_due(11 * DAY);
    assert_eq!(wiki.numbers(), [2]);
}

/// A host that answers a page of a sub-table and counts the rows it read
/// and what they held.
struct Counting<'a> {
    host: &'a mut Host,
    core: &'a Core,
    rows: usize,
    with_data: usize,
}

impl Source for Counting<'_> {
    fn answer(&mut self, request: &ReadRequest) -> Result<Answer, Refusal> {
        let answer = self.host.memory.answer(request)?;
        let (ReadRequest::SubRows { use_id, table, .. }, Answer::SubRows(rows)) =
            (request, &answer)
        else {
            return Ok(answer);
        };
        let page = request.page().expect("a page");
        let rows: Vec<SubRow> =
            self.core
                .page_sub_rows(Some(&self.host.spec), use_id, table, &page, rows.clone());
        self.rows += rows.len();
        self.with_data += rows
            .iter()
            .filter(|row| row.value("data").is_some())
            .count();
        Ok(Answer::SubRows(rows))
    }
}

/// On a row with 5,000 revisions, whatever is done reads what it answers and
/// two or three rows beside, and writes one (#1360).
#[test]
fn a_long_history_costs_a_change_nothing() {
    let mut host = Host::new(
        core(),
        page(json!({"fold": {"quietMinutes": 5}, "keep": {"days": 30},
            "review": {"permission": "review"}})),
    );
    let ann = caller("ann", &["review"]);
    changed(host.create(&ann, "p1", json!({"title": "Page", "state": "draft"})));
    let now = 5_000 * MINUTE;
    for n in 1..=5_000_i64 {
        let at = (
            "p1".to_owned(),
            USE.to_owned(),
            "revisions".to_owned(),
            format!("{n:010}"),
        );
        let values = json!({"data": {"title": format!("t{n}"), "state": "draft"},
            "createdBy": "ann", "createdAt": n * MINUTE});
        host.memory.sub_rows.insert(at, support::object(values));
    }
    host.memory
        .rows
        .get_mut("p1")
        .and_then(|row| row.owned.get_mut(USE))
        .expect("the use")
        .insert("revision".into(), json!(5_000));

    let update = |title: &str| Action::Update {
        key: "p1".into(),
        patch: support::object(json!({"title": title})),
        list_ops: Default::default(),
    };
    let operation = |name: &str, params: Value| Action::Operation {
        key: "p1".into(),
        use_id: USE.into(),
        operation: name.into(),
        params,
    };
    // Each command, when, and the rows it reads, those of them read
    // with what they hold, and the rows of the sub-tables it writes.
    for (action, at, rows, with_data, written) in [
        (update("folded"), now + 1, 1, 0, 1),
        (update("a new one"), now + 60 * MINUTE, 3, 0, 1),
        (
            operation("nameRevision", json!({"revision": 9, "name": "Nine"})),
            now,
            1,
            0,
            1,
        ),
        (
            operation("nameRevision", json!({"revision": 9, "name": null})),
            now,
            3,
            0,
            1,
        ),
        (
            operation("getRevision", json!({"revision": 2_500})),
            now,
            1,
            1,
            0,
        ),
        (
            operation(
                "listRevisions",
                json!({"newest": true, "limit": 20, "data": false}),
            ),
            now,
            21,
            0,
            0,
        ),
        (
            operation("restoreRevision", json!({"revision": 2_500})),
            now,
            3,
            1,
            1,
        ),
        (
            operation("propose", json!({"patch": {"title": "proposed"}})),
            now,
            1,
            0,
            1,
        ),
        (
            operation("approve", json!({"proposal": 1})),
            now + 1,
            3,
            0,
            2,
        ),
    ] {
        let name = format!("{action:?}");
        let command = Command::new(ann.clone(), at, action).with_request("r1");
        let (spec, core) = (host.spec.clone(), core());
        let mut counting = Counting {
            host: &mut host,
            core: &core,
            rows: 0,
            with_data: 0,
        };
        let outcome = core.drive(&spec, &command, &mut counting);
        let read = (counting.rows, counting.with_data);
        let Outcome::Changed(changes) = outcome else {
            panic!("{name}: {outcome:?}");
        };
        assert_eq!(read, (rows, with_data), "{name}: what it read");
        assert_eq!(changes.sub_rows.len(), written, "{name}: what it wrote");
        host.memory.apply(&command, &changes);
    }

    // The deadline deletes 200 and comes due again at once.
    let far = now + 365 * DAY;
    let gone = |host: &Host| 5_003 - host.sub_rows("p1", USE, "revisions").len();
    for run in 1..=3 {
        let ran = host.fall_due(far, &caller("runner", &[]));
        assert_eq!(ran.len(), 1, "run {run}");
        assert_eq!(gone(&host), 200 * run);
    }
}

/// Evidence that another row's next change would write over is refused, and
/// so is one that row no longer keeps (#1360).
#[test]
fn evidence_names_a_revision_that_stays_as_it_was_cited() {
    let wes = caller("wes", &[]);
    let mut host = Host::new(core(), page(folding()));
    host.memory.specs.insert("Page".into(), host.spec.clone());
    let own = json!({"title": "Page", "state": "draft"});
    changed(host.create(&wes, "p1", own.clone()));
    changed(host.create(&wes, "p2", own));
    let propose = |host: &mut Host, now: i64, id: &str, title: &str| {
        let params = json!({"patch": {"title": title},
            "evidence": [{"schema": "Page", "id": id, "revision": 1}]});
        host.invoke_at(&wes, now, "p1", USE, "propose", params)
    };
    let (code, details) = veto_of(propose(&mut host, support::START, "p2", "a"));
    assert_eq!(
        (code.as_str(), details),
        (
            "revision_open",
            json!({"schema": "Page", "id": "p2", "revision": 1})
        )
    );
    // Its own row's latest is closed by the proposal itself.
    result(propose(&mut host, support::START, "p1", "b"));
    // Once the pause is over nothing goes into it.
    let later = support::START + 5 * MINUTE;
    result(propose(&mut host, later, "p2", "c"));
    // And at once, when a person named it.
    changed(host.create(&wes, "p3", json!({"title": "Page", "state": "draft"})));
    let name = json!({"revision": 1, "name": "Done"});
    changed(host.invoke(&wes, "p3", USE, "nameRevision", name));
    result(propose(&mut host, support::START, "p3", "d"));

    // One its row's keep deleted.
    let mut kept = Host::new(
        core(),
        page(json!({"keep": {"days": 1}, "review": {"permission": "r"}})),
    );
    kept.memory.specs.insert("Page".into(), kept.spec.clone());
    for (key, title) in [("p1", "One"), ("p2", "One")] {
        changed(kept.create(&wes, key, json!({"title": title, "state": "draft"})));
    }
    changed(kept.update(&wes, "p2", json!({"title": "Two"})));
    kept.fall_due(support::START + DAY, &caller("runner", &[]));
    let refusal = refused(propose(&mut kept, support::START + DAY, "p2", "e"));
    assert_eq!(
        refusal["details"]["issues"],
        json!([{"path": "/evidence/0/revision", "message": "Page p2 no longer keeps revision 1"}])
    );
}

/// A secret field is kept for a restore and an approval, and is in nothing an
/// operation answers; a proposal names the ones it changes.
#[test]
fn a_secret_field_is_kept_and_not_answered() {
    let door = TypeSpec::new("Door")
        .with(UseSpec::on_type(
            USE,
            json!({"review": {"permission": "review"}}),
        ))
        .with_field(FieldSpec::new("name", "string"))
        .with_field(FieldSpec::new("pin", "string").secret());
    let mut doors = Soft::new(core(), [door]);
    let ann = caller("ann", &["review"]);
    let own = json!({"name": "front", "pin": "4711"});
    doors.create("Door", &ann, 0, "d1", own).unwrap();
    doors
        .update("Door", &ann, 1, "d1", json!({"pin": "4712"}))
        .unwrap();
    let mut call = |operation: &str, params: Value| {
        let answer = doors
            .call("Door", &ann, 2, "d1", &format!("{USE}.{operation}"), params)
            .unwrap();
        assert!(!answer.to_string().contains("471"), "{operation}: {answer}");
        answer
    };
    for item in call("listRevisions", json!({}))["items"]
        .as_array()
        .unwrap()
    {
        assert_eq!(item["data"], json!({"name": "front"}));
    }
    assert_eq!(
        call("getRevision", json!({"revision": 1}))["data"],
        json!({"name": "front"})
    );
    // The two revisions differ by the pin alone, and the first one's is back.
    let restored = call("restoreRevision", json!({"revision": 1}));
    assert_eq!(restored["fields"], json!(["pin"]));
    // A patch of no secret names none, and one that clears it does.
    let plain = call("propose", json!({"patch": {"name": "back"}}));
    assert_eq!(plain.get("secrets"), None);
    let cleared = call("propose", json!({"patch": {"name": "back", "pin": null}}));
    let settled = call("approve", json!({"proposal": cleared["id"]}));
    let rejected = call("propose", json!({"patch": {"pin": "4713"}}));
    let rejected = call("reject", json!({"proposal": rejected["id"]}));
    for (proposal, patch) in [
        (&cleared, json!({"name": "back"})),
        (&settled, json!({"name": "back"})),
        (&rejected, json!({})),
    ] {
        assert_eq!(
            (&proposal["patch"], &proposal["secrets"]),
            (&patch, &json!(["pin"])),
            "{proposal}"
        );
    }
}

#[test]
fn evidence_reads_citations_together_and_history_only_when_needed() {
    let wes = caller("wes", &[]);
    let mut host = Soft::new(
        core(),
        [page(folding()), document(json!({})), TypeSpec::new("Note")],
    );
    for key in ["p1", "p2", "p3"] {
        host.create("Page", &wes, 0, key, json!({"title":key,"state":"draft"}))
            .unwrap();
    }
    host.create("Document", &wes, 0, "d1", json!({"title":"a"}))
        .unwrap();
    host.create("Note", &wes, 0, "n1", json!({})).unwrap();
    let propose = |evidence: Value| {
        host.steps(
            "Page",
            &wes,
            DAY,
            Action::Operation {
                key: "p1".into(),
                use_id: USE.into(),
                operation: "propose".into(),
                params: json!({"patch":{"title":"new"},"evidence":evidence}),
            },
        )
    };
    let evidence = json!([
        {"schema":"Page","id":"p2","revision":1},
        {"schema":"Document","id":"d1","revision":1},
        {"schema":"Page","id":"p3","revision":1},
        {"schema":"Note","id":"n1"},
        {"schema":"Page","id":"p1","revision":1}
    ]);
    let (steps, outcome) = propose(evidence.clone());
    // The proposal already has its own row and type. Read the other
    // pages and foreign specs together, then just the histories of the
    // foldable pages alongside the foreign rows.
    assert_eq!(steps.len(), 5, "{steps:?}");
    assert_eq!(
        steps[1].reads(),
        [
            ReadRequest::row("Page", "p2"),
            ReadRequest::spec("Document"),
            ReadRequest::row("Page", "p3"),
            ReadRequest::spec("Note"),
        ]
    );
    let second = steps[2].reads();
    assert_eq!(second.len(), 4);
    for (index, id) in [(0, "p2"), (2, "p3")] {
        assert!(matches!(
            &second[index], ReadRequest::SubRows { type_name, key, table, .. }
            if type_name == "Page" && key == id && table == "revisions"
        ));
    }
    assert_eq!(second[1], ReadRequest::row("Document", "d1"));
    assert_eq!(second[3], ReadRequest::row("Note", "n1"));
    assert_eq!(result(outcome)["evidence"], evidence);
    let (steps, outcome) =
        propose(json!([{"schema":"Missing","id":"m1"},{"schema":"Note","id":"n2"}]));
    assert_eq!(steps.len(), 3, "{steps:?}");
    assert_eq!(
        steps[1].reads(),
        [ReadRequest::spec("Missing"), ReadRequest::spec("Note")]
    );
    assert_eq!(steps[2].reads(), [ReadRequest::row("Note", "n2")]);
    let issues = refused(outcome)["details"]["issues"].clone();
    assert_eq!(issues[0]["path"], "/evidence/0/schema");
    assert_eq!(issues[1]["path"], "/evidence/1/id");
}
