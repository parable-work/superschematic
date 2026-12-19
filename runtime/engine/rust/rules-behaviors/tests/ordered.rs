//! Ordered on the pure core (#1316), through the core's public API over a
//! source in memory that keeps rows and the uses' shared tables: the
//! declaration file's value field, shared table and schemas; the config's
//! within held to an own field or a to-one relation of the table; a create
//! at the end of its group; the moves, each writing one row or none; the
//! groups of a within, a row whose within moves, and the rows that hold
//! none; the ends held to their version; arrange writing the fewest rows;
//! the position no write of the row sets; and within held while the table
//! has rows.

mod support;

use serde_json::{json, Value};
use superschematic_rules::{
    Action, Caller, Command, FieldSpec, Outcome, ReadRequest, SharedRowChange, Side, TypeSpec,
    UseSpec,
};
use superschematic_rules_behaviors::{core, ordered};
use support::{caller, changed, define, refused, result, shape, undescribed, Host, START};

// A sheet's row: its place on a field, the sheet it is of by a to-one
// relation, and a title.
fn row_type(config: Value) -> TypeSpec {
    TypeSpec::new("Row")
        .with(UseSpec::on_field("rank", "Ordered", config))
        .with_field(FieldSpec::new("title", "string"))
        .with_field(FieldSpec::relation(
            "sheetId",
            "Identity.UUID",
            "sheet",
            "Sheet",
        ))
}

// A host of the type's rows whose memory answers a read of them.
fn host_of(spec: TypeSpec) -> Host {
    let mut host = Host::new(core(), spec);
    host.memory.own_type = Some("Row".to_owned());
    host
}

fn alice() -> Caller {
    caller("alice", &[])
}

fn position(host: &Host, key: &str) -> Option<String> {
    host.row(key)
        .owned("rank", "position")
        .and_then(Value::as_str)
        .map(str::to_owned)
}

// The keys of the rows that hold a position, in its order.
fn order(host: &Host, keys: &[&str]) -> Vec<String> {
    let mut placed: Vec<(String, String)> = keys
        .iter()
        .filter_map(|key| position(host, key).map(|position| (position, (*key).to_owned())))
        .collect();
    placed.sort();
    placed.into_iter().map(|(_, key)| key).collect()
}

fn make(host: &mut Host, keys: &[&str]) {
    for key in keys {
        changed(host.create(&alice(), key, json!({"title": key})));
    }
}

fn mv(host: &mut Host, key: &str, operation: &str, params: Value) -> Outcome {
    host.invoke(&alice(), key, "rank", operation, params)
}

fn arrange(host: &mut Host, params: Value) -> Outcome {
    host.run(
        &alice(),
        START,
        Action::TableOperation {
            use_id: "rank".into(),
            operation: "arrange".into(),
            params,
        },
    )
}

/// The declaration file names position its value field, optional, and the
/// shared table ends; the moves and place write a row, and arrange is the
/// table's.
#[test]
fn the_declaration_names_its_value_its_ends_and_its_operations() {
    let file: Value = serde_json::from_str(ordered::DECLARATION).expect("it parses");
    assert_eq!(file["value"], "position");
    assert_eq!(file["fields"][0]["name"], "position");
    assert_eq!(file["fields"][0]["optional"], true);
    let ends = &file["tables"][0];
    assert_eq!(
        [&ends["name"], &ends["key"], &ends["scope"]],
        ["ends", "scope", "schema"]
    );
    let declared = core().declaration("Ordered").expect("registered").clone();
    assert_eq!(declared.value.as_deref(), Some("position"));
    assert!(declared.find_table("ends").expect("ends").shared);
    for name in [
        "moveBefore",
        "moveAfter",
        "moveToStart",
        "moveToEnd",
        "place",
    ] {
        let operation = declared.find_operation(name).expect(name);
        assert!(operation.writes && !operation.table, "{name}");
    }
    let table = declared.find_table_operation("arrange").expect("arrange");
    assert!(table.writes && table.table);
}

/// The checks Ordered writes by hand are the declaration's configSchema and
/// its operations' paramsSchemas, keyword for keyword.
#[test]
fn the_config_and_parameter_checks_are_the_declarations_schemas() {
    let file: Value = serde_json::from_str(ordered::DECLARATION).expect("it parses");
    assert_eq!(
        undescribed(&file["configSchema"]),
        json!({
            "type": "object",
            "additionalProperties": false,
            "properties": {"within": {"type": "string", "pattern": "^[A-Za-z][A-Za-z0-9_]{0,63}$"}}
        })
    );
    let params = |name: &str| {
        let operation = file["operations"]
            .as_array()
            .and_then(|operations| {
                operations
                    .iter()
                    .find(|operation| operation["name"] == name)
            })
            .expect(name);
        undescribed(&operation["paramsSchema"])
    };
    let id = json!({"type": "string", "minLength": 1, "maxLength": 256});
    for name in ["moveBefore", "moveAfter"] {
        assert_eq!(
            params(name),
            json!({"type": "object", "additionalProperties": false, "required": ["id"], "properties": {"id": id}})
        );
    }
    for name in ["moveToStart", "moveToEnd"] {
        assert_eq!(
            params(name),
            json!({"type": "object", "additionalProperties": false, "properties": {}})
        );
    }
    assert_eq!(
        params("place"),
        json!({"type": "object", "additionalProperties": false, "required": ["position"],
               "properties": {"position": {"type": "string", "pattern": "^[0-9A-Za-z]+$"}}})
    );
    assert_eq!(
        params("arrange"),
        json!({"type": "object", "additionalProperties": false, "required": ["ids"],
               "properties": {"ids": {"type": "array", "maxItems": 10000, "items": id}, "within": {}}})
    );

    let core = core();
    assert_eq!(
        shape(&core, &row_type(json!({"within": "sheet-id", "by": "x"}))),
        [
            "/config: unknown key \"by\"",
            "/config/within: must match pattern \"^[A-Za-z][A-Za-z0-9_]{0,63}$\""
        ]
    );
    assert_eq!(
        shape(&core, &row_type(json!({"within": 1}))),
        ["/config/within: must be string"]
    );
    let mut host = host_of(row_type(json!({})));
    make(&mut host, &["a", "b"]);
    let issues = |outcome: Outcome| refused(outcome)["details"]["issues"].clone();
    assert_eq!(
        issues(mv(&mut host, "a", "moveBefore", json!({"x": 1}))),
        json!([
            {"path": "", "message": "must NOT have additional properties: x"},
            {"path": "", "message": "must have required property 'id'"}
        ])
    );
    assert_eq!(
        issues(mv(&mut host, "a", "moveAfter", json!({"id": ""}))),
        json!([{"path": "/id", "message": "must NOT have fewer than 1 characters"}])
    );
    assert_eq!(
        issues(mv(&mut host, "a", "moveToEnd", json!({"id": "b"}))),
        json!([{"path": "", "message": "must NOT have additional properties: id"}])
    );
    assert_eq!(
        issues(mv(&mut host, "a", "place", json!({"position": "a-b"}))),
        json!([{"path": "/position", "message": "must match pattern \"^[0-9A-Za-z]+$\""}])
    );
    assert_eq!(
        issues(arrange(&mut host, json!({"ids": ["a", 2]}))),
        json!([{"path": "/ids/1", "message": "must be string"}])
    );
    assert_eq!(
        issues(arrange(&mut host, json!({}))),
        json!([{"path": "", "message": "must have required property 'ids'"}])
    );
}

/// A within names an own field or a to-one relation of the table, whose
/// key field holds its groups.
#[test]
fn a_within_names_a_field_or_a_relation_of_the_table() {
    let core = core();
    for within in ["sheet", "sheetId", "title"] {
        assert!(
            define(&core, &row_type(json!({"within": within}))).is_ok(),
            "{within}"
        );
    }
    assert_eq!(
        define(&core, &row_type(json!({"within": "board"})))
            .expect_err("refused")
            .message,
        "type Row: field rank: behavior Ordered config: within board is no own field and no to-one relation of Row, so its rows have no group to be ordered in"
    );
}

/// A create goes to the end: the first takes the middle key, each after it
/// a step above the last, so the keys of rows made one after another stay
/// short, and the ends row is inserted and then updated held to its
/// version. A delete leaves the ends where they were.
#[test]
fn a_create_goes_to_the_end_of_its_group() {
    let mut host = host_of(row_type(json!({})));
    let first = changed(host.create(&alice(), "a", json!({"title": "a"})));
    assert_eq!(position(&host, "a").as_deref(), Some("V"));
    assert_eq!(
        serde_json::to_value(&first.shared_rows).unwrap(),
        json!([{"type": "Row", "useId": "rank", "table": "ends", "key": "*",
                "change": {"kind": "insert", "values": {"first": "V", "last": "V", "moves": 1}}}])
    );
    let second = changed(host.create(&alice(), "b", json!({"title": "b"})));
    assert_eq!(position(&host, "b").as_deref(), Some("V0001"));
    assert!(matches!(
        &second.shared_rows[0].change,
        SharedRowChange::Update { expected_version: 1, values }
            if values["first"] == "V" && values["last"] == "V0001" && values["moves"] == 2
    ));
    make(&mut host, &["c", "d", "e", "f", "g", "h"]);
    let keys = ["a", "b", "c", "d", "e", "f", "g", "h"];
    assert_eq!(order(&host, &keys), keys);
    // A delete of the last row leaves the end, so the next create is above
    // every position the group ever gave.
    let last = position(&host, "h").unwrap();
    changed(host.delete(&alice(), "h"));
    make(&mut host, &["i"]);
    assert!(position(&host, "i").unwrap() > last);
    // Five hundred more rows, and moves to each end, hold keys no longer
    // than a step.
    let many: Vec<String> = (0..500).map(|n| format!("m{n:03}")).collect();
    let many: Vec<&str> = many.iter().map(String::as_str).collect();
    make(&mut host, &many);
    for key in &many[..50] {
        changed(mv(&mut host, key, "moveToStart", json!({})));
    }
    assert!(many
        .iter()
        .all(|key| position(&host, key).is_some_and(|position| position.len() <= 5)));
    let read: Vec<String> = order(&host, &many);
    let wanted: Vec<&str> = many[..50]
        .iter()
        .rev()
        .chain(&many[50..])
        .copied()
        .collect();
    assert_eq!(read, wanted);
}

/// A move takes the key between the row named and its neighbor, writes the
/// one row, and writes nothing where the row is there already.
#[test]
fn a_move_writes_one_row_or_none() {
    let mut host = host_of(row_type(json!({})));
    let keys = ["a", "b", "c", "d"];
    make(&mut host, &keys);

    let moved = changed(mv(&mut host, "d", "moveBefore", json!({"id": "b"})));
    assert_eq!(moved.rows.len(), 1);
    assert_eq!(order(&host, &keys), ["a", "d", "b", "c"]);
    let at = position(&host, "d").unwrap();
    assert!(position(&host, "a").unwrap() < at && at < position(&host, "b").unwrap());

    assert_eq!(
        result(mv(&mut host, "a", "moveAfter", json!({"id": "c"})))["position"],
        json!(position(&host, "a"))
    );
    assert_eq!(order(&host, &keys), ["d", "b", "c", "a"]);

    changed(mv(&mut host, "c", "moveToStart", json!({})));
    assert_eq!(order(&host, &keys), ["c", "d", "b", "a"]);
    // The row holds the start its group last gave: nothing is written.
    let again = changed(mv(&mut host, "c", "moveToStart", json!({})));
    assert!(again.rows.is_empty() && again.shared_rows.is_empty());
    changed(mv(&mut host, "c", "moveToEnd", json!({})));
    assert_eq!(order(&host, &keys), ["d", "b", "a", "c"]);

    // Where the row is there already, nothing is written.
    for (key, operation, params) in [
        ("d", "moveBefore", json!({"id": "b"})),
        ("b", "moveAfter", json!({"id": "d"})),
        ("c", "moveToEnd", json!({})),
    ] {
        let held = position(&host, key);
        let unchanged = changed(mv(&mut host, key, operation, params));
        assert!(
            unchanged.rows.is_empty() && unchanged.shared_rows.is_empty(),
            "{key} {operation}: {unchanged:?}"
        );
        assert_eq!(position(&host, key), held);
    }

    // Moves at one place still find a key between.
    for _ in 0..40 {
        changed(mv(&mut host, "a", "moveBefore", json!({"id": "b"})));
        changed(mv(&mut host, "c", "moveBefore", json!({"id": "b"})));
    }
    assert_eq!(order(&host, &keys), ["d", "a", "c", "b"]);
}

/// A move beside a row reads that row and its one neighbor, in the
/// position's order, and not the group's rows (#1316): one neighbor read
/// of the group, on the side the row moves to, the row itself aside.
#[test]
fn a_move_beside_a_row_reads_its_neighbor_and_not_the_group() {
    let mut host = host_of(row_type(json!({"within": "sheet"})));
    for (key, sheet) in [
        ("a1", "s1"),
        ("a2", "s1"),
        ("a3", "s1"),
        ("b1", "s2"),
        ("b2", "s2"),
        ("b3", "s2"),
    ] {
        changed(host.create(&alice(), key, json!({"title": key, "sheetId": sheet})));
    }
    host.memory.across.clear();
    changed(mv(&mut host, "b3", "moveBefore", json!({"id": "b2"})));
    assert_eq!(
        host.memory.across,
        [ReadRequest::neighbor(
            "Row",
            "rank",
            "position",
            json!({"sheetId": "s2"}).as_object().cloned().unwrap(),
            json!(position(&host, "b2")),
            Side::Before,
            ["b3"],
        )]
    );
    assert_eq!(order(&host, &["b1", "b2", "b3"]), ["b1", "b3", "b2"]);

    // The neighbor is the group's: b3 now lies between the positions a1
    // and a2 hold, and is no neighbor of a2, so a3 takes the key between
    // a1 and a2, which is the key b3 took between b1 and b2.
    host.memory.across.clear();
    changed(mv(&mut host, "a3", "moveBefore", json!({"id": "a2"})));
    assert_eq!(position(&host, "a3"), position(&host, "b3"));
    assert_eq!(host.memory.across.len(), 1);

    // A move after a row reads the row above it, and a row with no
    // neighbor on that side reads none.
    host.memory.across.clear();
    changed(mv(&mut host, "a1", "moveAfter", json!({"id": "a2"})));
    assert_eq!(order(&host, &["a1", "a2", "a3"]), ["a3", "a2", "a1"]);
    let [ReadRequest::Neighbor { side, except, .. }] = host.memory.across.as_slice() else {
        panic!("one neighbor read: {:?}", host.memory.across);
    };
    assert_eq!(
        (*side, except.as_slice()),
        (Side::After, &["a1".to_owned()][..])
    );
}

/// A row that holds no position, and one that holds what is no order key
/// (a write around the core), are no neighbors, as they were none among
/// the group's rows: the move takes the key it takes without them.
#[test]
fn a_move_reads_past_a_row_that_holds_no_order_key() {
    let keys = ["a", "b", "c"];
    let mut plain = host_of(row_type(json!({})));
    make(&mut plain, &keys);
    changed(mv(&mut plain, "c", "moveBefore", json!({"id": "b"})));

    let mut host = host_of(row_type(json!({})));
    make(&mut host, &["a", "b", "c", "g", "n"]);
    // g holds a text between a's position and b's that is no order key,
    // and n holds none.
    let between = format!("{}!", position(&host, "a").unwrap());
    assert!(between.as_str() < position(&host, "b").unwrap().as_str());
    let owned = |host: &mut Host, key: &str| {
        host.memory
            .rows
            .get_mut(key)
            .and_then(|row| row.owned.get_mut("rank"))
            .expect("the row's owned fields")
            .remove("position")
    };
    owned(&mut host, "n");
    owned(&mut host, "g");
    host.memory
        .rows
        .get_mut("g")
        .unwrap()
        .owned
        .get_mut("rank")
        .unwrap()
        .insert("position".into(), json!(between));
    host.memory.across.clear();
    changed(mv(&mut host, "c", "moveBefore", json!({"id": "b"})));
    assert_eq!(position(&host, "c"), position(&plain, "c"));
    // The read went on from g to a: two rows read, not the group.
    assert_eq!(host.memory.across.len(), 2, "{:?}", host.memory.across);
    assert!(host
        .memory
        .across
        .iter()
        .all(|read| matches!(read, ReadRequest::Neighbor { .. })));
}

/// A move names another row of the table that holds a position.
#[test]
fn a_move_is_refused_beside_itself_a_missing_row_and_one_with_no_position() {
    let mut host = host_of(row_type(json!({})));
    make(&mut host, &["a", "b"]);
    let message = |outcome: Outcome| {
        let refusal = refused(outcome);
        (
            refusal["code"].as_str().unwrap_or_default().to_owned(),
            refusal["message"].as_str().unwrap_or_default().to_owned(),
        )
    };
    assert_eq!(
        message(mv(&mut host, "a", "moveBefore", json!({"id": "a"}))),
        (
            "invalid_argument".to_owned(),
            "moveBefore: Row a is the row itself".to_owned()
        )
    );
    assert_eq!(
        message(mv(&mut host, "a", "moveAfter", json!({"id": "z"}))),
        ("not_found".to_owned(), "Row z not found".to_owned())
    );
    assert_eq!(
        message(mv(&mut host, "a", "place", json!({"position": "B"}))).1,
        "place is arrange's own: move a row with moveBefore, moveAfter, moveToStart or moveToEnd"
    );
    // The position is the behavior's: no write of the row sets it.
    let refusal = refused(host.update(&alice(), "a", json!({"rank": "B"})));
    assert!(
        refusal["message"]
            .as_str()
            .is_some_and(|message| message.contains("only its operations change it")),
        "{refusal}"
    );
}

/// With within, each of its values is a group with ends of its own, and so
/// are the rows that hold none; a move beside a row of another group is
/// refused; a row whose within moves goes to the end of the group it joins.
#[test]
fn rows_are_ordered_within_each_group() {
    let mut host = host_of(row_type(json!({"within": "sheet"})));
    let at = |host: &mut Host, key: &str, sheet: Value| {
        changed(host.create(&alice(), key, json!({"title": key, "sheetId": sheet})));
    };
    at(&mut host, "a1", json!("s1"));
    at(&mut host, "a2", json!("s1"));
    at(&mut host, "b1", json!("s2"));
    at(&mut host, "n1", Value::Null);
    at(&mut host, "n2", Value::Null);
    // Each group starts at the middle key.
    for first in ["a1", "b1", "n1"] {
        assert_eq!(position(&host, first).as_deref(), Some("V"), "{first}");
    }
    let scopes: Vec<&String> = host.memory.shared.keys().map(|(_, _, key)| key).collect();
    assert_eq!(scopes, ["-", "=s1", "=s2"]);

    let refusal = refused(mv(&mut host, "a1", "moveAfter", json!({"id": "b1"})));
    assert_eq!(
        refusal["message"],
        "moveAfter: Row b1 is of another sheet: rows are ordered within one"
    );
    changed(mv(&mut host, "n2", "moveBefore", json!({"id": "n1"})));
    assert_eq!(order(&host, &["n1", "n2"]), ["n2", "n1"]);

    // a1 joins s2 at its end, and leaves s1's ends where they were.
    changed(host.update(&alice(), "a1", json!({"sheetId": "s2"})));
    assert_eq!(order(&host, &["b1", "a1"]), ["b1", "a1"]);
    // An update of another field moves nothing.
    let held = position(&host, "a1");
    changed(host.update(&alice(), "a1", json!({"title": "renamed"})));
    assert_eq!(position(&host, "a1"), held);
}

/// Two placements that read one group's ends are held to its version: the
/// second's write of the ends names the version it read.
#[test]
fn a_placement_is_held_to_the_version_of_its_groups_ends() {
    let mut host = host_of(row_type(json!({})));
    make(&mut host, &["a", "b", "c"]);
    let moved = changed(mv(&mut host, "c", "moveBefore", json!({"id": "a"})));
    assert!(matches!(
        &moved.shared_rows[0].change,
        SharedRowChange::Update { expected_version: 3, values } if values["moves"] == 4
    ));
    // The start moved down with it, and the end stays the highest given.
    let SharedRowChange::Update { values, .. } = &moved.shared_rows[0].change else {
        panic!("an update of the ends");
    };
    assert_eq!(values["first"], json!(position(&host, "c")));
    assert!(values["last"].as_str() > position(&host, "b").as_deref());
}

/// arrange takes every row of a group in the order wanted and gives the
/// fewest a new position, each through place; it is refused a row that is
/// not the group's, one listed twice and a group's row left out.
#[test]
fn arrange_writes_the_fewest_rows() {
    let mut host = host_of(row_type(json!({})));
    let keys = ["a", "b", "c", "d", "e"];
    make(&mut host, &keys);

    // In order already: nothing is written.
    let same = arrange(&mut host, json!({"ids": keys}));
    assert_eq!(result(same), json!({"moved": []}));

    // One row moved: one row written.
    let before: Vec<Option<String>> = keys.iter().map(|key| position(&host, key)).collect();
    let moved = result(arrange(
        &mut host,
        json!({"ids": ["a", "e", "b", "c", "d"]}),
    ));
    assert_eq!(moved["moved"].as_array().map(Vec::len), Some(1), "{moved}");
    assert_eq!(moved["moved"][0]["id"], "e");
    assert_eq!(order(&host, &keys), ["a", "e", "b", "c", "d"]);
    for (key, held) in keys.iter().zip(&before).filter(|(key, _)| **key != "e") {
        assert_eq!(&position(&host, key), held, "{key} keeps its position");
    }

    // Reversed keeps one row.
    let reversed = result(arrange(
        &mut host,
        json!({"ids": ["d", "c", "b", "e", "a"]}),
    ));
    assert_eq!(reversed["moved"].as_array().map(Vec::len), Some(4));
    assert_eq!(order(&host, &keys), ["d", "c", "b", "e", "a"]);

    let message = |outcome: Outcome| {
        refused(outcome)["message"]
            .as_str()
            .unwrap_or_default()
            .to_owned()
    };
    assert_eq!(
        message(arrange(
            &mut host,
            json!({"ids": ["a", "b", "c", "d", "z"]})
        )),
        "arrange: Row z is no row of the group"
    );
    assert_eq!(
        message(arrange(
            &mut host,
            json!({"ids": ["a", "b", "c", "d", "a"]})
        )),
        "arrange: Row a is listed more than once"
    );
    assert_eq!(
        message(arrange(&mut host, json!({"ids": ["a", "b", "c", "d"]}))),
        "arrange: the group's Row e is not listed; ids are every row of the group"
    );
    assert_eq!(
        message(arrange(&mut host, json!({"ids": keys, "within": "s1"}))),
        "arrange: Row's rows are ordered in one group, so it takes no within"
    );
}

/// arrange names its group when the rows are ordered within one, and gives
/// positions to the rows that hold none.
#[test]
fn arrange_takes_a_group_and_places_rows_with_no_position() {
    let grouped = row_type(json!({"within": "sheet"}));
    let mut host = host_of(grouped);
    for (key, sheet) in [("a", "s1"), ("b", "s1"), ("c", "s2")] {
        changed(host.create(&alice(), key, json!({"title": key, "sheetId": sheet})));
    }
    let refusal = refused(arrange(&mut host, json!({"ids": ["a", "b"]})));
    assert_eq!(
        refusal["message"],
        "arrange: Row's rows are ordered within sheet, so it takes within, the group to arrange (null for the rows that hold none)"
    );
    let moved = result(arrange(
        &mut host,
        json!({"ids": ["b", "a"], "within": "s1"}),
    ));
    assert_eq!(moved["moved"].as_array().map(Vec::len), Some(1));
    assert_eq!(order(&host, &["a", "b"]), ["b", "a"]);
    assert_eq!(position(&host, "c").as_deref(), Some("V"));

    // Rows made before the table composed Ordered hold no position until
    // arrange gives each one.
    let mut host = host_of(TypeSpec::new("Row").with_field(FieldSpec::new("title", "string")));
    make(&mut host, &["x", "y", "z"]);
    host.spec = row_type(json!({}));
    assert_eq!(position(&host, "x"), None);
    let refusal = refused(mv(&mut host, "x", "moveBefore", json!({"id": "y"})));
    assert_eq!(refusal["code"], "conflict");
    assert_eq!(
        refusal["message"],
        "moveBefore: Row y has no position yet: arrange gives every row of its group one"
    );
    let placed = result(arrange(&mut host, json!({"ids": ["z", "x", "y"]})));
    assert_eq!(placed["moved"].as_array().map(Vec::len), Some(3));
    assert_eq!(order(&host, &["x", "y", "z"]), ["z", "x", "y"]);
    // A row with none moves to an end as any other.
    make(&mut host, &["w"]);
    assert_eq!(order(&host, &["x", "y", "z", "w"]), ["z", "x", "y", "w"]);
}

/// Ordered joins and leaves a table with rows; within stays while there
/// are rows.
#[test]
fn within_stays_while_there_are_rows() {
    let before = row_type(json!({"within": "sheet"}));
    let mut host = host_of(before.clone());
    changed(host.create(&alice(), "a", json!({"title": "a", "sheetId": "s1"})));
    let publish = |host: &mut Host, from: &TypeSpec, spec: &TypeSpec| {
        let command = Command::new(
            alice(),
            START,
            Action::Publish {
                from: Some(from.clone()),
            },
        );
        host.core
            .drive(spec, &command, &mut host.memory)
            .into_result()
    };
    let refusal = publish(&mut host, &before, &row_type(json!({}))).expect_err("refused");
    assert_eq!(refusal.code.as_str(), "incompatible_change");
    assert!(
        refusal.message.ends_with(
            "the instances hold positions within sheet, which stays while there are instances: within the whole table two of them may hold one position"
        ),
        "{}",
        refusal.message
    );
    let bare = TypeSpec::new("Row")
        .with_field(FieldSpec::new("title", "string"))
        .with_field(FieldSpec::relation(
            "sheetId",
            "Identity.UUID",
            "sheet",
            "Sheet",
        ));
    publish(&mut host, &before, &bare).expect("it leaves a table with rows");
    publish(&mut host, &bare, &before).expect("it joins a table with rows");
    changed(host.delete(&alice(), "a"));
    publish(&mut host, &before, &row_type(json!({}))).expect("allowed with no rows");
}
