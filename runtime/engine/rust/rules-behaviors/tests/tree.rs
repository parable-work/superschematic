//! Tree on the pure core (#1360), over the reference host, which keeps
//! deleted rows: the config held to the type; each refusal; a move in one
//! write, with and without an order; a delete that takes the rows below, a
//! restore that brings back what it took and nothing else, and a purge in
//! parts; a row the caller may not see; two moves that would close a cycle
//! together; and how many rounds a tree of a thousand rows takes.

use serde_json::{json, Map, Value};
use superschematic_rules::{
    Action, Answers, Caller, Code, Command, FieldSpec, LockKey, Outcome, ReadRequest, Refusal,
    RowWrite, Step, TypeSpec, UseSpec,
};
use superschematic_rules_behaviors::{core, tree};
use superschematic_rules_testkit::{DeadlineKey, MemoryHost};

const NOW: i64 = 1_000_000;
const DAY: i64 = 86_400_000;

fn page(config: Value, ordered: bool) -> TypeSpec {
    let mut spec = TypeSpec::new("Page");
    if ordered {
        spec = spec.with(UseSpec::on_field(
            "rank",
            "Ordered",
            json!({"within": "parent"}),
        ));
    }
    spec.with(UseSpec::on_type("Tree", config))
        .with_field(FieldSpec::new("id", "Identity.UUID").uncopied())
        .with_field(FieldSpec::new("title", "string"))
        .with_field(FieldSpec::new("slug", "string").uncopied())
        .with_field(FieldSpec::new("owner", "Identity.UserID").owner())
        .with_field(FieldSpec::relation(
            "parentId",
            "Identity.UUID",
            "parent",
            "Page",
        ))
}

fn plain() -> Value {
    json!({"parent": "parent"})
}

fn full() -> Value {
    json!({"parent": "parent", "order": "rank", "label": "title", "trash": {"purgeAfterDays": 30}})
}

fn alice() -> Caller {
    Caller::new("alice", Vec::<String>::new())
}

fn bob() -> Caller {
    Caller::new("bob", Vec::<String>::new())
}

struct Pages(MemoryHost);

type Ran<T> = Result<T, Refusal>;

impl Pages {
    fn new(config: Value, ordered: bool) -> Pages {
        Pages::on(MemoryHost::new(core()), config, ordered)
    }

    fn on(mut host: MemoryHost, config: Value, ordered: bool) -> Pages {
        host.define(page(config, ordered), &alice(), NOW).unwrap();
        host.publish("Page", &alice(), NOW).unwrap();
        host.store_mut().set_soft_deletes(["Page"]);
        Pages(host)
    }

    // Pages by a list of (key, parent), each titled by its key.
    fn holding(mut self, pages: &[(&str, Option<&str>)]) -> Pages {
        for (key, parent) in pages {
            self.create(key, *parent).unwrap();
        }
        self
    }

    fn run_as(&mut self, caller: Caller, action: Action) -> Ran<Value> {
        self.0
            .execute("Page", Command::new(caller, NOW, action))
            .map(|applied| applied.changes.result.clone())
    }

    fn run(&mut self, action: Action) -> Ran<Value> {
        self.run_as(alice(), action)
    }

    fn create(&mut self, key: &str, parent: Option<&str>) -> Ran<Value> {
        self.run(Action::Create {
            id: Some(key.into()),
            own: object(json!({"title": key, "parentId": parent})),
            params: Map::new(),
        })
    }

    fn update(&mut self, key: &str, patch: Value) -> Ran<Value> {
        self.run(Action::Update {
            key: key.into(),
            patch: object(patch),
            list_ops: Default::default(),
        })
    }

    fn delete(&mut self, key: &str) -> Ran<Value> {
        self.run(Action::Delete { key: key.into() })
    }

    fn restore(&mut self, key: &str, patch: Value) -> Ran<Value> {
        self.run(Action::Restore {
            key: key.into(),
            patch: object(patch),
        })
    }

    fn call_as(&mut self, caller: Caller, key: &str, name: &str, params: Value) -> Ran<Value> {
        self.run_as(caller, operation(key, name, params))
    }

    fn call(&mut self, key: &str, name: &str, params: Value) -> Ran<Value> {
        self.call_as(alice(), key, name, params)
    }

    fn live(&self) -> Vec<&str> {
        let rows = self.0.store().rows("Page");
        rows.into_iter().map(|(key, _)| key).collect()
    }

    fn trash(&self) -> Vec<&str> {
        self.0.store().trash("Page")
    }

    fn own(&self, key: &str, field: &str) -> Value {
        let row = self.0.store().row("Page", key).expect(key);
        row.own.get(field).cloned().unwrap_or(Value::Null)
    }

    fn mark(&self, key: &str) -> Option<String> {
        let trashed = self.0.store().trashed("Page", key).expect(key);
        trashed
            .row
            .as_row()
            .owned("Tree", "deletedWith")
            .and_then(Value::as_str)
            .map(str::to_owned)
    }

    fn position(&self, key: &str) -> String {
        let row = self.0.store().row("Page", key).expect(key).as_row();
        let position = row.owned("rank", "position").and_then(Value::as_str);
        position.expect(key).to_owned()
    }

    // The live rows under a parent, by position.
    fn under(&self, parent: Option<&str>) -> Vec<&str> {
        let mut keys: Vec<&str> = self
            .live()
            .into_iter()
            .filter(|key| self.own(key, "parentId") == json!(parent))
            .collect();
        keys.sort_by_key(|key| self.position(key));
        keys
    }

    fn armed(&self, key: &str) -> Option<i64> {
        self.0.store().armed_at(&DeadlineKey {
            type_name: "Page".into(),
            key: key.into(),
            use_id: "Tree".into(),
            name: "purge".into(),
        })
    }

    fn purge_due(&mut self, now: i64) -> usize {
        let ran = self.0.run_due(now, &alice());
        for (at, outcome) in &ran {
            assert!(outcome.is_ok(), "{at:?}: {outcome:?}");
        }
        ran.len()
    }
}

fn object(value: Value) -> Map<String, Value> {
    value.as_object().cloned().expect("an object")
}

fn operation(key: &str, name: &str, params: Value) -> Action {
    Action::Operation {
        key: key.into(),
        use_id: "Tree".into(),
        operation: name.into(),
        params,
    }
}

fn vetoed(outcome: Ran<Value>, code: &str) -> String {
    let refusal = outcome.expect_err(code);
    assert_eq!(refusal.code, Code::Vetoed, "{refusal:?}");
    let written = serde_json::to_value(&refusal).unwrap();
    assert!(
        written.to_string().contains(&format!("\"{code}\"")),
        "{code}: {written}"
    );
    refusal.message
}

fn refused(outcome: Ran<Value>, code: Code) -> String {
    let refusal = outcome.expect_err("refused");
    assert_eq!(refusal.code, code, "{refusal:?}");
    refusal.message
}

// a > b > c > d, a > e, and z beside them.
const SMALL: [(&str, Option<&str>); 6] = [
    ("a", None),
    ("b", Some("a")),
    ("c", Some("b")),
    ("d", Some("c")),
    ("e", Some("a")),
    ("z", None),
];

fn small() -> Pages {
    Pages::new(full(), true).holding(&SMALL)
}

// ---- the config ----

#[test]
fn the_declaration_names_its_deadline_its_codes_and_its_operations() {
    let core = core();
    let declared = core.declaration("Tree").expect("registered");
    assert!(declared.arms_deadlines);
    assert_eq!(declared.purges, ["purge"]);
    assert_eq!(declared.fields, ["deletedWith"]);
    for (name, writes) in [
        (tree::MOVE_TO, true),
        (tree::ANCESTORS, false),
        (tree::SUBTREE, false),
        (tree::COPY, true),
    ] {
        assert_eq!(declared.find_operation(name).expect(name).writes, writes);
    }
}

#[test]
fn a_config_names_a_relation_to_the_table_itself_and_fields_it_has() {
    let refuse = |spec: TypeSpec| {
        let mut host = MemoryHost::new(core());
        let refusal = host.define(spec, &alice(), NOW).expect_err("refused");
        serde_json::to_value(&refusal).unwrap().to_string()
    };
    let cases = [
        (json!({}), "parent"),
        (
            json!({"parent": "title"}),
            "is no to-one relation of Page to itself",
        ),
        (
            json!({"parent": "parent", "label": "name"}),
            "label name is no own field of Page",
        ),
        (
            json!({"parent": "parent", "order": "place"}),
            "order place is no Ordered field of Page",
        ),
        (
            json!({"parent": "parent", "maxDepth": 257}),
            "/config/maxDepth",
        ),
        (json!({"parent": "parent", "maxRows": 0}), "/config/maxRows"),
        (json!({"parent": "parent", "trash": {}}), "purgeAfterDays"),
        (json!({"parent": "parent", "by": 1}), "by"),
    ];
    for (config, said) in cases {
        let message = refuse(page(config.clone(), true));
        assert!(message.contains(said), "{config}: {message}");
    }
    let whole = TypeSpec::new("Page")
        .with(UseSpec::on_field("rank", "Ordered", json!({})))
        .with(UseSpec::on_type(
            "Tree",
            json!({"parent": "parent", "order": "rank"}),
        ))
        .with_field(FieldSpec::relation("parentId", "string", "parent", "Page"));
    assert!(refuse(whole).contains("ordered within the whole table, not within parent"));
    let other = TypeSpec::new("Page")
        .with(UseSpec::on_type("Tree", plain()))
        .with_field(FieldSpec::relation("parentId", "string", "parent", "Book"));
    assert!(refuse(other).contains("is no to-one relation of Page to itself"));
}

#[test]
fn the_parent_stays_while_the_table_has_rows_and_the_rest_may_change() {
    let both = |config: Value| {
        page(config, false).with_field(FieldSpec::relation("homeId", "string", "home", "Page"))
    };
    let mut host = MemoryHost::new(core());
    host.define(both(plain()), &alice(), NOW).unwrap();
    host.publish("Page", &alice(), NOW).unwrap();
    host.define(both(json!({"parent": "home"})), &alice(), NOW)
        .unwrap();
    host.publish("Page", &alice(), NOW).unwrap();
    host.define(both(plain()), &alice(), NOW).unwrap();
    host.publish("Page", &alice(), NOW).unwrap();
    let mut pages = Pages(host).holding(&[("a", None)]);
    pages
        .0
        .define(
            both(json!({"parent": "parent", "maxDepth": 3, "label": "title"})),
            &alice(),
            NOW,
        )
        .unwrap();
    pages.0.publish("Page", &alice(), NOW).unwrap();
    let refusal = pages
        .0
        .define(both(json!({"parent": "home"})), &alice(), NOW)
        .unwrap_err();
    assert!(
        serde_json::to_string(&refusal)
            .unwrap()
            .contains("a tree by parent, which stays while there are instances"),
        "{refusal:?}"
    );
}

// ---- a create and a move ----

#[test]
fn a_create_needs_a_live_parent_and_stays_within_the_depth() {
    let mut pages = Pages::new(json!({"parent": "parent", "maxDepth": 3}), false).holding(&[
        ("a", None),
        ("b", Some("a")),
        ("c", Some("b")),
    ]);
    let said = vetoed(pages.create("d", Some("c")), "too_deep");
    assert!(said.contains("more than 3 levels"), "{said}");
    refused(pages.create("d", Some("none")), Code::NotFound);
    vetoed(pages.create("d", Some("d")), "cycle");
    pages.delete("c").unwrap();
    let said = vetoed(pages.create("d", Some("c")), "parent_deleted");
    assert!(said.contains("Page c is deleted"), "{said}");
    assert_eq!(pages.live(), ["a", "b"]);
}

#[test]
fn no_move_closes_a_cycle() {
    let mut pages = small();
    for under in ["a", "b", "d"] {
        vetoed(pages.call("a", "moveTo", json!({"parent": under})), "cycle");
        vetoed(pages.update("a", json!({"parentId": under})), "cycle");
    }
    assert_eq!(pages.own("a", "parentId"), Value::Null);
}

#[test]
fn a_parent_is_the_same_row_whichever_way_its_uuid_is_written() {
    // 62 and 63 as UUIDs, and the keys a host gives the core for them.
    let (a, b) = ("10", "11");
    let written = |last: &str| format!("00000000-0000-0000-0000-0000000000{last}");
    let mut pages = Pages::new(full(), true).holding(&[(a, None), (b, Some(a)), ("12", Some(a))]);
    vetoed(
        pages.update(a, json!({"parentId": written("3e")})),
        tree::CYCLE,
    );
    vetoed(
        pages.call(a, "moveTo", json!({"parent": written("3E")})),
        tree::CYCLE,
    );
    vetoed(
        pages.update(a, json!({"parentId": written("3f")})),
        tree::CYCLE,
    );

    // The parent a row has is no move, and its place stays.
    let place = pages.position(b);
    pages
        .call(b, "moveTo", json!({"parent": written("3e")}))
        .unwrap();
    pages.update(b, json!({"parentId": written("3e")})).unwrap();
    assert_eq!(pages.position(b), place);

    // A create locks the row its parent names, as a delete of it does.
    let mut driven = Driven::new(Action::Create {
        id: Some("13".into()),
        own: object(json!({"title": "c", "parentId": written("3e")})),
        params: Map::new(),
    });
    let locks = driven.reach_locks(&pages).unwrap();
    assert!(
        locks
            .iter()
            .any(|lock| format!("{lock:?}").contains("Tree/Page/10")),
        "{locks:?}"
    );
}

#[test]
fn a_move_counts_the_rows_below_it_where_it_goes_further_down() {
    let mut pages = Pages::new(json!({"parent": "parent", "maxDepth": 4}), false).holding(&SMALL);
    // b holds c and d: three levels, which fit under a root and no lower.
    pages.create("y", Some("z")).unwrap();
    vetoed(
        pages.call("b", "moveTo", json!({"parent": "y"})),
        "too_deep",
    );
    vetoed(pages.update("b", json!({"parentId": "e"})), "too_deep");
    pages.call("b", "moveTo", json!({"parent": "z"})).unwrap();
    pages.call("c", "moveTo", json!({"parent": "y"})).unwrap();
    assert_eq!(pages.own("c", "parentId"), json!("y"));
}

#[test]
fn a_tree_deeper_than_a_lowered_depth_can_still_move_up() {
    let mut pages = small();
    let shallow = json!({"parent": "parent", "order": "rank", "maxDepth": 2});
    pages.0.define(page(shallow, true), &alice(), NOW).unwrap();
    pages.0.publish("Page", &alice(), NOW).unwrap();
    pages.call("c", "moveTo", json!({"parent": "z"})).unwrap();
    vetoed(
        pages.call("z", "moveTo", json!({"parent": "e"})),
        "too_deep",
    );
}

#[test]
fn move_to_changes_the_parent_and_the_place_in_one_write() {
    let mut pages = small();
    pages.create("f", Some("a")).unwrap();
    assert_eq!(pages.under(Some("a")), ["b", "e", "f"]);
    let version = |pages: &Pages| pages.0.store().row("Page", "z").unwrap().version;
    let moved = pages
        .call("z", "moveTo", json!({"parent": "a", "before": "e"}))
        .unwrap();
    assert_eq!(pages.under(Some("a")), ["b", "z", "e", "f"]);
    assert_eq!(
        moved,
        json!({"parent": "a", "position": pages.position("z")})
    );
    assert_eq!(version(&pages), 2);
    // Within the parent: a place alone, and nothing where it is there.
    pages
        .call("z", "moveTo", json!({"parent": "a", "after": "f"}))
        .unwrap();
    assert_eq!(pages.under(Some("a")), ["b", "e", "f", "z"]);
    assert_eq!(version(&pages), 3);
    for still in [json!({"parent": "a"}), json!({"parent": "a", "after": "f"})] {
        pages.call("z", "moveTo", still).unwrap();
        assert_eq!(version(&pages), 3);
    }
    // With no place, the end; and the top.
    let moved = pages.call("b", "moveTo", json!({"parent": "e"})).unwrap();
    assert_eq!(moved["position"], json!(pages.position("b")));
    let moved = pages.call("b", "moveTo", json!({"parent": null})).unwrap();
    assert_eq!(moved["parent"], Value::Null);
    assert_eq!(pages.under(None), ["a", "b"]);
    // A move beside a row whose position the row held where it was.
    let mut pages = Pages::new(full(), true).holding(&[
        ("a", None),
        ("b", None),
        ("a1", Some("a")),
        ("b1", Some("b")),
        ("b2", Some("b")),
    ]);
    assert_eq!(pages.position("a1"), pages.position("b1"));
    pages
        .call("b1", "moveTo", json!({"parent": "a", "after": "a1"}))
        .unwrap();
    pages
        .call("b2", "moveTo", json!({"parent": "a", "before": "b1"}))
        .unwrap();
    assert_eq!(pages.under(Some("a")), ["a1", "b2", "b1"]);
}

#[test]
fn a_move_beside_a_row_needs_an_order_and_a_child_of_the_new_parent() {
    let mut pages = small();
    let beside = |before: &str| json!({"parent": "z", "before": before});
    refused(
        pages.call("e", "moveTo", beside("b")),
        Code::InvalidArgument,
    );
    refused(pages.call("e", "moveTo", beside("none")), Code::NotFound);
    let both = json!({"parent": "a", "before": "b", "after": "b"});
    refused(pages.call("e", "moveTo", both), Code::InvalidArgument);
    assert_eq!(pages.own("e", "parentId"), json!("a"));
    refused(pages.call("e", "moveTo", json!({})), Code::InvalidArgument);
    let mut pages = Pages::new(plain(), false).holding(&SMALL);
    let said = refused(
        pages.call("e", "moveTo", json!({"parent": "z", "before": "a"})),
        Code::InvalidArgument,
    );
    assert!(said.contains("names no order"), "{said}");
    let moved = pages.call("e", "moveTo", json!({"parent": "z"})).unwrap();
    assert_eq!(moved, json!({"parent": "z"}));
}

// ---- what the caller may reach ----

// Bob reads every page but the ones titled hidden, and edits those titled
// for him.
fn shared(config: Value) -> Pages {
    let host = MemoryHost::new(core())
        .with_read_filter(|caller, _, key, _| caller.subject != "bob" || !key.starts_with("hidden"))
        .with_write_filter(|caller, _, key, _| caller.subject != "bob" || key.starts_with("bob"));
    Pages::on(host, config, true)
}

#[test]
fn a_move_goes_under_a_parent_its_caller_may_edit() {
    let mut pages = shared(full()).holding(&[
        ("bob1", None),
        ("bob2", None),
        ("open", None),
        ("hidden", None),
        ("gone", None),
    ]);
    pages.delete("gone").unwrap();
    let to = |parent: &str| json!({"parent": parent});
    pages.call_as(bob(), "bob1", "moveTo", to("bob2")).unwrap();
    let said = vetoed(
        pages.call_as(bob(), "bob1", "moveTo", to("open")),
        "out_of_reach",
    );
    assert!(said.contains("not edit"), "{said}");
    for (parent, by) in [("hidden", bob()), ("gone", alice()), ("none", bob())] {
        let said = refused(
            pages.call_as(by, "bob1", "moveTo", to(parent)),
            Code::NotFound,
        );
        assert_eq!(said, format!("Page {parent} not found"));
    }
}

#[test]
fn a_hidden_row_below_refuses_the_delete_and_is_not_named() {
    let mut pages = shared(full()).holding(&[
        ("bob1", None),
        ("bob2", Some("bob1")),
        ("hidden", Some("bob2")),
        ("bob3", Some("hidden")),
    ]);
    let delete = |key: &str| Action::Delete { key: key.into() };
    let refusal = pages.run_as(bob(), delete("bob1")).unwrap_err();
    let written = serde_json::to_string(&refusal).unwrap();
    assert!(written.contains("out_of_reach"), "{written}");
    assert!(
        !written.contains("hidden") && !written.contains("bob3"),
        "{written}"
    );
    assert_eq!(pages.live().len(), 4);
    pages.run_as(bob(), delete("bob3")).unwrap();
    pages.run(delete("bob1")).unwrap();
    assert!(pages.live().is_empty());
}

#[test]
fn a_restore_brings_back_no_row_its_caller_may_not_edit() {
    let mut pages = shared(full()).holding(&[
        ("bob1", None),
        ("bob2", Some("bob1")),
        ("hidden", Some("bob2")),
        ("bob3", Some("hidden")),
        ("bob4", Some("bob1")),
    ]);
    let restore = |key: &str| Action::Restore {
        key: key.into(),
        patch: Map::new(),
    };
    pages.delete("bob4").unwrap();
    pages.delete("bob1").unwrap();
    for key in ["bob1", "bob2"] {
        let refusal = pages.run_as(bob(), restore(key)).unwrap_err();
        let written = serde_json::to_string(&refusal).unwrap();
        assert!(written.contains("out_of_reach"), "{written}");
        assert!(
            !written.contains("hidden") && !written.contains("bob3"),
            "{written}"
        );
    }
    assert!(pages.live().is_empty());
    // A row by itself, one whose rows below stay in the trash, and the whole
    // for a caller who may edit it all.
    pages.run_as(bob(), restore("bob3")).unwrap();
    pages.run_as(bob(), restore("bob4")).unwrap();
    assert_eq!(pages.live(), ["bob3", "bob4"]);
    pages.run(restore("bob1")).unwrap();
    assert_eq!(pages.live(), ["bob1", "bob2", "hidden", "bob3", "bob4"]);
}

#[test]
fn a_row_the_caller_may_not_edit_stays_in_the_trash_and_refuses_nothing() {
    // hidden went by itself first, so the restore of the row above it does
    // not ask for it.
    let mut pages = shared(full()).holding(&[("bob1", None), ("hidden", Some("bob1"))]);
    pages.delete("hidden").unwrap();
    let delete = |key: &str| Action::Delete { key: key.into() };
    pages.run_as(bob(), delete("bob1")).unwrap();
    let restore = Action::Restore {
        key: "bob1".into(),
        patch: Map::new(),
    };
    pages.run_as(bob(), restore).unwrap();
    assert_eq!(pages.live(), ["bob1"]);
    assert_eq!(pages.trash(), ["hidden"]);
}

#[test]
fn ancestors_and_subtree_answer_what_the_caller_may_read() {
    let mut pages = shared(full()).holding(&[
        ("top", None),
        ("hidden", Some("top")),
        ("mid", Some("hidden")),
        ("leaf", Some("mid")),
        ("other", Some("top")),
    ]);
    let ancestors = |pages: &mut Pages, by, key: &str| {
        pages.call_as(by, key, "ancestors", json!({})).unwrap()["ancestors"].clone()
    };
    assert_eq!(
        ancestors(&mut pages, alice(), "leaf"),
        json!([{"id": "top", "label": "top"}, {"id": "hidden", "label": "hidden"}, {"id": "mid", "label": "mid"}])
    );
    assert_eq!(
        ancestors(&mut pages, bob(), "leaf"),
        json!([{"id": "top", "label": "top"}, {"id": "mid", "label": "mid"}])
    );
    assert_eq!(ancestors(&mut pages, bob(), "top"), json!([]));

    let subtree =
        |pages: &mut Pages, params| pages.call_as(bob(), "top", "subtree", params).unwrap();
    let other =
        json!({"id": "other", "parent": "top", "depth": 1, "label": "other", "position": "V0001"});
    // mid's parent is there and is not said.
    let mid = json!({"id": "mid", "depth": 2, "label": "mid", "position": "V"});
    let leaf = json!({"id": "leaf", "parent": "mid", "depth": 3, "label": "leaf", "position": "V"});
    assert_eq!(
        subtree(&mut pages, json!({})),
        json!({"rows": [other, mid, leaf]})
    );
    assert_eq!(
        subtree(&mut pages, json!({"depth": 1})),
        json!({"rows": [other]})
    );
    let first = subtree(&mut pages, json!({"limit": 2}));
    assert_eq!(first["rows"], json!([other, mid]));
    let rest = subtree(&mut pages, json!({"limit": 2, "after": first["next"]}));
    assert_eq!(rest, json!({"rows": [leaf]}));
    refused(
        pages.call("top", "subtree", json!({"after": "no cursor"})),
        Code::InvalidArgument,
    );
}

#[test]
fn a_tree_with_no_label_answers_ids_alone() {
    let mut pages = Pages::new(plain(), false).holding(&SMALL);
    let above = pages.call("c", "ancestors", json!({})).unwrap();
    assert_eq!(above, json!({"ancestors": [{"id": "a"}, {"id": "b"}]}));
    let below = pages.call("c", "subtree", json!({})).unwrap();
    assert_eq!(
        below,
        json!({"rows": [{"id": "d", "depth": 1, "parent": "c"}]})
    );
}

// ---- the trash ----

#[test]
fn a_restore_brings_back_what_its_delete_took_and_no_more() {
    let mut pages = small();
    // c went by itself first, with d.
    pages.delete("c").unwrap();
    pages.delete("a").unwrap();
    assert_eq!(pages.live(), ["z"]);
    let marks = ["a", "b", "c", "d", "e"].map(|key| pages.mark(key));
    let marks = marks.each_ref().map(Option::as_deref);
    assert_eq!(marks, [None, Some("a"), None, Some("c"), Some("a")]);
    assert_eq!(pages.armed("a"), Some(NOW + 30 * DAY));
    assert_eq!(pages.armed("b"), None);
    assert_eq!(pages.armed("c"), Some(NOW + 30 * DAY));

    pages.restore("a", json!({})).unwrap();
    assert_eq!(pages.live(), ["a", "b", "e", "z"]);
    assert_eq!(pages.trash(), ["c", "d"]);
    assert_eq!(pages.under(Some("a")), ["b", "e"]);
    assert_eq!(pages.armed("a"), None);
    // The rest comes back where it was.
    pages.restore("c", json!({})).unwrap();
    assert_eq!(pages.own("c", "parentId"), json!("b"));
    assert_eq!(pages.own("d", "parentId"), json!("c"));
    assert!(pages.trash().is_empty());
    let back = pages.0.store().row("Page", "b").unwrap().as_row();
    assert_eq!(back.owned("Tree", "deletedWith"), None);
}

#[test]
fn one_row_of_a_deleted_tree_comes_back_with_its_own_part() {
    let mut pages = small();
    pages.delete("a").unwrap();
    pages.restore("c", json!({})).unwrap();
    // b is in the trash, so c is at the top.
    assert_eq!(pages.live(), ["c", "d", "z"]);
    assert_eq!(pages.own("c", "parentId"), Value::Null);
    assert_eq!(pages.under(None), ["z", "c"]);
    pages.restore("a", json!({})).unwrap();
    assert_eq!(pages.under(Some("a")), ["b", "e"]);
    assert!(pages.trash().is_empty());
    // Deleted again, it is a row of its own in the trash.
    pages.delete("c").unwrap();
    assert_eq!(pages.mark("c"), None);
    assert_eq!(pages.mark("d").as_deref(), Some("c"));
}

#[test]
fn a_restore_goes_under_the_live_parent_its_caller_names() {
    let mut pages = small();
    pages.delete("a").unwrap();
    vetoed(
        pages.restore("c", json!({"parentId": "b"})),
        "parent_deleted",
    );
    vetoed(pages.restore("c", json!({"parentId": "c"})), "cycle");
    refused(
        pages.restore("c", json!({"parentId": "none"})),
        Code::NotFound,
    );
    pages.restore("c", json!({"parentId": "z"})).unwrap();
    assert_eq!(pages.under(Some("z")), ["c"]);
    assert_eq!(pages.own("d", "parentId"), json!("c"));
}

#[test]
fn a_restore_stays_within_the_depth() {
    let config = json!({"parent": "parent", "maxDepth": 4});
    let mut pages = Pages::new(config, false).holding(&SMALL);
    pages.delete("b").unwrap();
    // z > y, and a under it: b's three levels no longer fit under a.
    pages.create("y", Some("z")).unwrap();
    pages.update("a", json!({"parentId": "y"})).unwrap();
    vetoed(pages.restore("b", json!({})), "too_deep");
    pages.restore("b", json!({"parentId": null})).unwrap();
    assert_eq!(pages.own("b", "parentId"), Value::Null);
}

#[test]
fn a_restored_row_whose_position_is_taken_goes_just_after_it() {
    let mut pages = Pages::new(full(), true).holding(&[("a", None), ("b", None), ("c", None)]);
    let held = pages.position("b");
    pages.delete("b").unwrap();
    pages.create("d", None).unwrap();
    pages
        .call("d", "moveTo", json!({"parent": null, "before": "c"}))
        .unwrap();
    assert_eq!(pages.position("d"), held, "the move takes the free place");
    pages.restore("b", json!({})).unwrap();
    assert_eq!(pages.under(None), ["a", "d", "b", "c"]);
}

#[test]
fn a_delete_takes_no_more_than_its_most() {
    let config = json!({"parent": "parent", "maxRows": 3});
    let mut pages = Pages::new(config, false).holding(&SMALL);
    let said = vetoed(pages.delete("a"), "too_many");
    assert!(said.contains("more than 3"), "{said}");
    assert_eq!(pages.live().len(), 6);
    pages.delete("e").unwrap();
    pages.delete("a").unwrap();
    assert_eq!(pages.live(), ["z"]);
}

#[test]
fn a_purge_takes_every_deleted_row_below_deepest_first_and_in_parts() {
    let config = json!({"parent": "parent", "maxRows": 3, "trash": {"purgeAfterDays": 1}});
    let mut pages = Pages::new(config, false).holding(&SMALL);
    pages.delete("c").unwrap();
    pages.delete("a").unwrap();
    assert_eq!(pages.trash().len(), 5);
    // c is due with a. Whichever runs, no row goes before one that points at
    // it, which the host's apply holds as a foreign key does.
    assert_eq!(pages.purge_due(NOW), 0);
    while pages.purge_due(NOW + DAY) > 0 {}
    assert!(pages.trash().is_empty());
    assert_eq!(pages.live(), ["z"]);

    let config = json!({"parent": "parent", "maxRows": 2, "trash": {"purgeAfterDays": 1}});
    let mut pages = Pages::new(config, false).holding(&SMALL);
    for key in ["d", "c", "b", "a"] {
        pages.delete(key).unwrap();
    }
    let purge = |pages: &mut Pages| {
        let action = Action::Deadline {
            key: "a".into(),
            use_id: "Tree".into(),
            name: "purge".into(),
            at: pages.armed("a").unwrap(),
            payload: Value::Null,
        };
        let command = Command::new(alice(), NOW + DAY, action);
        let applied = pages.0.execute("Page", command).unwrap();
        applied
            .changes
            .rows
            .iter()
            .map(|write| write.key().unwrap_or_default().to_owned())
            .collect::<Vec<_>>()
    };
    assert_eq!(purge(&mut pages), ["d", "c"]);
    assert_eq!(pages.armed("a"), Some(NOW + DAY));
    assert_eq!(purge(&mut pages), ["e", "b", "a"][..].to_vec());
}

#[test]
fn without_a_trash_or_a_soft_delete_nothing_is_purged_later() {
    let mut pages = Pages::new(plain(), false).holding(&SMALL);
    pages.delete("a").unwrap();
    assert_eq!(pages.armed("a"), None);
    assert_eq!(pages.trash().len(), 5);

    let mut pages = Pages::new(plain(), false).holding(&SMALL);
    pages.0.store_mut().set_soft_deletes(Vec::<String>::new());
    pages.delete("b").unwrap();
    assert_eq!(pages.live(), ["a", "e", "z"]);
    assert!(pages.trash().is_empty());
}

// ---- at once, and at size ----

// Drives a command by hand: a step at a time, answered from the store.
struct Driven {
    command: Command,
    answers: Answers,
    rounds: usize,
}

impl Driven {
    fn new(action: Action) -> Driven {
        let mut command = Command::new(alice(), NOW, action);
        command.request = "driven".into();
        Driven {
            command,
            answers: Answers::new(),
            rounds: 0,
        }
    }

    fn step(&mut self, pages: &Pages) -> Step {
        let spec = pages.0.store().live("Page").unwrap();
        self.rounds += 1;
        pages.0.core().run(spec, &self.command, &self.answers)
    }

    // To the locks it asks for next, or its outcome.
    fn reach_locks(&mut self, pages: &Pages) -> Result<Vec<LockKey>, Outcome> {
        loop {
            match self.step(pages) {
                Step::Lock(keys) => return Ok(keys),
                Step::Done(outcome) => return Err(outcome),
                Step::Read(requests) => {
                    for request in requests {
                        let answer = pages.0.store().answer(&request).unwrap();
                        self.answers.answer(request, answer);
                    }
                }
            }
        }
    }

    fn finish(&mut self, pages: &Pages) -> Outcome {
        loop {
            match self.reach_locks(pages) {
                Ok(keys) => keys.into_iter().for_each(|key| self.answers.hold(key)),
                Err(outcome) => return outcome,
            }
        }
    }
}

#[test]
fn two_moves_that_would_close_a_cycle_together_run_in_turn() {
    let mut pages = small();
    // z goes under a while a goes under z: each fits alone.
    let mut second = Driven::new(operation("a", "moveTo", json!({"parent": "z"})));
    let locks = second.reach_locks(&pages).expect("it asks for locks");
    let names: Vec<&str> = locks.iter().map(LockKey::as_str).collect();
    assert_eq!(names, ["Tree/Page/z", "Tree/Page/moves"]);
    // The first holds moves till it commits, so the second gets it after.
    pages.call("z", "moveTo", json!({"parent": "a"})).unwrap();
    locks.into_iter().for_each(|key| second.answers.hold(key));
    match second.finish(&pages) {
        Outcome::Refused(refusal) => {
            assert!(serde_json::to_string(&refusal).unwrap().contains("cycle"));
        }
        Outcome::Changed(changes) => panic!("it closed a cycle: {changes:?}"),
    }
}

#[test]
fn a_delete_takes_a_row_made_below_while_it_waited() {
    let mut pages = small();
    let mut delete = Driven::new(Action::Delete { key: "a".into() });
    let locks = delete.reach_locks(&pages).expect("it asks for locks");
    let names: Vec<&str> = locks.iter().map(LockKey::as_str).collect();
    let rows = ["a", "b", "c", "d", "e"].map(|key| format!("Tree/Page/{key}"));
    assert_eq!(names, rows);
    pages.create("new", Some("d")).unwrap();
    locks.into_iter().for_each(|key| delete.answers.hold(key));
    let locks = delete
        .reach_locks(&pages)
        .expect("it asks for the new row's");
    assert_eq!(
        locks.iter().map(LockKey::as_str).collect::<Vec<_>>(),
        ["Tree/Page/new"]
    );
    locks.into_iter().for_each(|key| delete.answers.hold(key));
    let Outcome::Changed(changes) = delete.finish(&pages) else {
        panic!("refused");
    };
    assert_eq!(changes.rows.len(), 6);
}

#[test]
fn a_restore_whose_rows_a_purge_takes_as_it_reads_them_is_not_out_of_reach() {
    let config = json!({"parent": "parent", "trash": {"purgeAfterDays": 1}});
    let mut pages = Pages::new(config, false).holding(&SMALL);
    pages.delete("a").unwrap();
    let mut restore = Driven::new(Action::Restore {
        key: "a".into(),
        patch: Map::new(),
    });
    let mut walks = 0;
    let outcome = loop {
        match restore.step(&pages) {
            Step::Lock(keys) => keys.into_iter().for_each(|key| restore.answers.hold(key)),
            Step::Done(outcome) => break outcome,
            Step::Read(requests) => {
                for request in requests {
                    let walk = matches!(request, ReadRequest::Below { .. });
                    let answer = pages.0.store().answer(&request).unwrap();
                    restore.answers.answer(request, answer);
                    if walk {
                        walks += 1;
                    }
                    // A purge takes no lock, so it may come between two reads.
                    if walk && walks == 1 {
                        assert!(pages.purge_due(NOW + DAY) > 0);
                    }
                }
            }
        }
    };
    assert_eq!(walks, 2);
    // It restores the row alone, which its host then finds gone.
    match outcome {
        Outcome::Changed(changes) => assert!(changes.rows.len() <= 1, "{changes:?}"),
        Outcome::Refused(refusal) => panic!("{refusal:?}"),
    }
}

#[test]
fn a_thousand_rows_take_a_few_rounds() {
    // Ten chains of a hundred under one row.
    let config = json!({"parent": "parent", "order": "rank", "maxDepth": 128, "trash": {"purgeAfterDays": 1}});
    let mut pages = Pages::new(config, true);
    pages.create("top", None).unwrap();
    for chain in 0..10 {
        let mut parent = "top".to_owned();
        for level in 0..100 {
            let key = format!("p{chain}-{level:02}");
            pages.create(&key, Some(&parent)).unwrap();
            parent = key;
        }
    }
    let rounds = |pages: &mut Pages, action: Action| {
        let mut driven = Driven::new(action.clone());
        assert!(matches!(driven.finish(pages), Outcome::Changed(_)));
        pages.run(action).unwrap();
        driven.rounds
    };
    let delete = rounds(&mut pages, Action::Delete { key: "top".into() });
    assert_eq!(pages.trash().len(), 1001);
    let action = Action::Restore {
        key: "top".into(),
        patch: Map::new(),
    };
    let restore = rounds(&mut pages, action);
    assert_eq!(pages.live().len(), 1001);
    let to = operation("p0-00", "moveTo", json!({"parent": null}));
    let moved = rounds(&mut pages, to);
    assert!(
        delete <= 8 && restore <= 8 && moved <= 8,
        "{delete} {restore} {moved}"
    );
}

// ---- copy ----

fn copied(pages: &mut Pages, by: Caller, key: &str, params: Value) -> (String, u64) {
    let made = pages.call_as(by, key, "copy", params).unwrap();
    let id = made["id"].as_str().unwrap().to_owned();
    (id, made["copied"].as_u64().unwrap())
}

#[test]
fn a_copy_makes_new_rows_in_their_order_with_what_a_copy_keeps() {
    let mut pages = small();
    pages.create("f", Some("a")).unwrap();
    pages
        .call("f", "moveTo", json!({"parent": "a", "before": "b"}))
        .unwrap();
    pages
        .update("a", json!({"slug": "home", "id": "a"}))
        .unwrap();
    // The row alone goes beside it, at the end.
    let (one, count) = copied(&mut pages, alice(), "a", json!({}));
    assert_eq!(count, 1);
    assert_eq!(pages.under(None), ["a", "z", one.as_str()]);
    assert_eq!(pages.own(&one, "title"), json!("a"));
    assert_eq!(
        (pages.own(&one, "slug"), pages.own(&one, "id")),
        (Value::Null, Value::Null)
    );
    assert!(pages.under(Some(&one)).is_empty());

    let titles = |pages: &Pages, parent: &str| -> Vec<String> {
        let keys = pages.under(Some(parent));
        keys.iter()
            .map(|key| pages.own(key, "title").as_str().unwrap().to_owned())
            .collect()
    };
    let (deep, count) = copied(
        &mut pages,
        alice(),
        "a",
        json!({"deep": true, "parent": "z"}),
    );
    assert_eq!(count, 6);
    assert_eq!(pages.under(Some("z")), [deep.as_str()]);
    assert_eq!(titles(&pages, &deep), ["f", "b", "e"]);
    let b = pages.under(Some(&deep))[1].to_owned();
    assert_eq!(titles(&pages, &b), ["c"]);
    // The rows copied stay where they are.
    assert_eq!(pages.under(Some("a")), ["f", "b", "e"]);
    // Beside a row, and under itself.
    let (beside, _) = copied(&mut pages, alice(), "e", json!({"before": "b"}));
    assert_eq!(pages.under(Some("a")), ["f", beside.as_str(), "b", "e"]);
    let (inside, count) = copied(
        &mut pages,
        alice(),
        "b",
        json!({"parent": "d", "deep": true}),
    );
    assert_eq!((pages.under(Some("d")), count), (vec![inside.as_str()], 3));
}

#[test]
fn a_copy_leaves_the_rows_it_copies_as_they_are() {
    let mut pages = small();
    let before: Vec<(String, String)> = pages
        .0
        .store()
        .rows("Page")
        .into_iter()
        .map(|(key, row)| (key.to_owned(), format!("{row:?}")))
        .collect();
    let deep = operation("a", "copy", json!({"deep": true, "after": "a"}));
    let applied = pages
        .0
        .execute("Page", Command::new(alice(), NOW, deep))
        .unwrap();
    let made = applied.changes.rows.len();
    assert!(applied
        .changes
        .rows
        .iter()
        .all(|row| matches!(row, RowWrite::Create { .. })));
    assert_eq!(
        made as u64,
        applied.changes.result["copied"].as_u64().unwrap()
    );
    for (key, row) in &before {
        let now = pages.0.store().row("Page", key).unwrap();
        assert_eq!(&format!("{now:?}"), row, "{key}");
    }
}

#[test]
fn a_copy_belongs_to_who_makes_it() {
    let mut pages = small();
    for key in ["a", "b"] {
        pages.update(key, json!({"owner": "alice"})).unwrap();
    }
    let (copy, _) = copied(&mut pages, bob(), "a", json!({"deep": true}));
    assert_eq!(pages.own(&copy, "owner"), json!("bob"));
    for below in pages.under(Some(&copy)) {
        assert_eq!(pages.own(below, "owner"), json!("bob"), "{below}");
    }
    assert_eq!(pages.own("a", "owner"), json!("alice"));
    // No subject: what a create without one leaves, not the first owner.
    let nobody = Caller::new("", Vec::<String>::new());
    let (copy, _) = copied(&mut pages, nobody, "a", json!({}));
    assert_eq!(pages.own(&copy, "owner"), Value::Null);
}

#[test]
fn a_copy_is_held_to_its_most_its_depth_and_its_callers_reach() {
    let config = json!({"parent": "parent", "maxRows": 5, "maxDepth": 4});
    let mut pages = Pages::new(config, false).holding(&SMALL);
    let deep = |parent: Value| json!({"deep": true, "parent": parent});
    vetoed(pages.call("a", "copy", deep(json!("z"))), "too_deep");
    assert_eq!(pages.live().len(), 6);
    assert_eq!(copied(&mut pages, alice(), "a", deep(Value::Null)).1, 5);
    pages.create("f", Some("a")).unwrap();
    vetoed(pages.call("a", "copy", deep(Value::Null)), "too_many");
    refused(
        pages.call("a", "copy", json!({"before": "z"})),
        Code::InvalidArgument,
    );

    let mut pages = shared(full()).holding(&[
        ("bob1", None),
        ("page", Some("bob1")),
        ("hidden", Some("bob1")),
        ("child", Some("hidden")),
        ("open", None),
    ]);
    // What is below a row the caller may not read has no place in the copy.
    let (copy, count) = copied(&mut pages, bob(), "bob1", json!({"deep": true}));
    assert_eq!(count, 2);
    assert_eq!(pages.under(Some(&copy)).len(), 1);
    let to = |parent: &str| json!({"parent": parent});
    vetoed(
        pages.call_as(bob(), "bob1", "copy", to("open")),
        "out_of_reach",
    );
    refused(
        pages.call_as(bob(), "bob1", "copy", to("hidden")),
        Code::NotFound,
    );
}

#[test]
fn a_copied_document_names_the_copies_and_drops_comment_marks() {
    let schema = json!({
        "type": ["object", "null"],
        "x-collaborative-kind": "document",
        "x-rich-text": {"blocks": [{
            "name": "PageCard", "content": "none",
            "attrs": {"type": "object", "additionalProperties": false, "required": ["page"],
                      "properties": {"page": {"type": "string"}, "home": {"type": ["string", "null"]}}},
            "refs": [{"attr": "page", "table": "Page"}, {"attr": "home", "table": "Site"}]
        }]}
    });
    let mut host = MemoryHost::new(core());
    let spec =
        page(plain(), false).with_field(FieldSpec::new("body", "Generic.JSON").with_schema(schema));
    host.define(spec, &alice(), NOW).unwrap();
    host.publish("Page", &alice(), NOW).unwrap();
    let mut pages = Pages(host).holding(&[("a", None), ("b", Some("a")), ("z", None)]);
    let mention =
        |table: &str, key: &str| json!({"type": "mention", "attrs": {"table": table, "key": key}});
    let row = |key: &str| json!({"type": "rowLink", "attrs": {"table": "Page", "key": key}});
    let thread = json!({"type": "comment", "attrs": {"thread": "t1"}});
    let body = json!({"type": "doc", "attrs": {"version": 1}, "content": [
        {"type": "paragraph", "attrs": {"id": "p1"}, "content": [
            {"type": "text", "text": "see "},
            {"type": "text", "text": "this", "marks": [thread]},
            {"type": "text", "text": "b", "marks": [row("b"), thread]},
            {"type": "text", "text": "z", "marks": [row("z")]},
            mention("Page", "a"),
            mention("User", "a"),
        ]},
        {"type": "PageCard", "attrs": {"page": "b", "home": "b"}},
        {"type": "PageCard", "attrs": {"page": "z"}},
    ]});
    pages.update("a", json!({"body": body})).unwrap();
    let (copy, _) = copied(&mut pages, alice(), "a", json!({"deep": true}));
    let below = pages
        .live()
        .into_iter()
        .find(|key| pages.own(key, "parentId") == json!(copy))
        .unwrap()
        .to_owned();
    assert_eq!(
        pages.own(&copy, "body")["content"],
        json!([
            {"type": "paragraph", "attrs": {"id": "p1"}, "content": [
                {"type": "text", "text": "see this"},
                {"type": "text", "text": "b", "marks": [row(&below)]},
                {"type": "text", "text": "z", "marks": [row("z")]},
                mention("Page", &copy),
                mention("User", "a"),
            ]},
            {"type": "PageCard", "attrs": {"page": below, "home": "b"}},
            {"type": "PageCard", "attrs": {"page": "z"}},
        ])
    );
    // A row alone names the rows it named.
    let (one, _) = copied(&mut pages, alice(), "a", json!({}));
    assert_eq!(
        pages.own(&one, "body")["content"][1]["attrs"]["page"],
        json!("b")
    );
}

#[test]
fn a_copy_of_many_rows_takes_rounds_by_its_depth() {
    let mut pages = Pages::new(json!({"parent": "parent", "order": "rank"}), true);
    pages.create("top", None).unwrap();
    for at in 0..200 {
        let parent = if at < 20 {
            "top".to_owned()
        } else {
            format!("p{:03}", at % 20)
        };
        pages.create(&format!("p{at:03}"), Some(&parent)).unwrap();
    }
    let mut copy = Driven::new(operation("top", "copy", json!({"deep": true})));
    let Outcome::Changed(changes) = copy.finish(&pages) else {
        panic!("refused");
    };
    assert_eq!(changes.result["copied"], json!(201));
    assert!(copy.rounds <= 16, "{}", copy.rounds);
}
