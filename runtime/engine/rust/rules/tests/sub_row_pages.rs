//! A page of a sub-table (#1360): `View::sub_rows_page` answers what the
//! page of the whole table as the run has it would be, whatever the run
//! wrote before it and whether the host answers the page or, knowing
//! nothing of one, every row; and it asks a host for no more than it needs.

use std::collections::BTreeMap;

use serde_json::{json, Map, Value};
use superschematic_rules::{
    Action, Answer, Behavior, Caller, Command, Condition, ConfigError, ConfigTarget, Core, Cx,
    Declaration, Hook, LockKey, Outcome, ReadRequest, Refusal, Row, Source, SubRow, SubRowsPage,
    TableDecl, TypeSpec, UseSpec,
};

/// Keeps notes on a row, writes the ones an operation is told to and reads
/// the page it is asked for.
struct Notes;

fn page_of(params: &Value) -> SubRowsPage {
    SubRowsPage {
        condition: params
            .get("where")
            .map(|held| serde_json::from_value(held.clone()).expect("a condition")),
        after: params.get("after").and_then(Value::as_str).map(Into::into),
        descending: params["descending"] == json!(true),
        limit: params
            .get("limit")
            .and_then(Value::as_u64)
            .map(|limit| limit as usize),
        without: params
            .get("without")
            .map(|fields| serde_json::from_value(fields.clone()).expect("fields"))
            .unwrap_or_default(),
    }
}

impl Behavior for Notes {
    type Config = ();

    fn declaration(&self) -> Declaration {
        Declaration::new("Notes")
            .sub_table(TableDecl::new("notes", "number", ["kind", "body"]))
            .operation("page", true)
    }

    fn parse_config(&self, _raw: &Value, _target: &ConfigTarget<'_>) -> Result<(), ConfigError> {
        Ok(())
    }

    fn operation(&self, cx: &Cx<'_, ()>, _name: &str, params: &Value) -> Hook<Value> {
        for write in params["writes"].as_array().into_iter().flatten() {
            let key = write["key"].as_str().unwrap_or_default();
            let values = write["values"].as_object().cloned().unwrap_or_default();
            match write["kind"].as_str() {
                Some("insert") => cx.insert_row("notes", key, values)?,
                Some("update") => cx.update_row("notes", key, values)?,
                _ => cx.delete_row("notes", key)?,
            }
        }
        let rows = cx.sub_rows_page("notes", &page_of(params))?;
        Ok(serde_json::to_value(rows).expect("rows"))
    }
}

/// A host of one row and its notes, which answers a page as asked, or every
/// row as one that knows of none does.
struct Host {
    rows: Vec<SubRow>,
    pages: bool,
    asked: Vec<Value>,
}

impl Source for Host {
    fn answer(&mut self, request: &ReadRequest) -> Result<Answer, Refusal> {
        match request {
            ReadRequest::Row { .. } => Ok(Answer::Row(Some(Row {
                version: 1,
                ..Row::default()
            }))),
            ReadRequest::SubRows { .. } => {
                let mut asked = serde_json::to_value(request).expect("a request");
                let members = asked.as_object_mut().expect("members");
                for member in ["kind", "type", "key", "useId", "table"] {
                    members.remove(member);
                }
                self.asked.push(asked);
                let page = request.page().expect("a sub-table read's page");
                if let Some(condition) = &page.condition {
                    assert!(
                        page.without
                            .iter()
                            .all(|field| !condition.0.contains_key(field)),
                        "a condition tests a field the page leaves out"
                    );
                }
                Ok(Answer::SubRows(if self.pages {
                    page.of(Some("number"), self.rows.clone())
                } else {
                    self.rows.clone()
                }))
            }
            other => panic!("not a read of these tests: {other:?}"),
        }
    }

    fn lock(&mut self, _key: &LockKey) -> Result<(), Refusal> {
        Ok(())
    }
}

fn notes() -> Vec<SubRow> {
    serde_json::from_value(json!([
        {"key": "1", "values": {"kind": "a", "body": "one"}},
        {"key": "2", "values": {"body": "two"}},
        {"key": "4", "values": {"kind": "a", "body": "four"}},
        {"key": "5", "values": {"kind": "b", "body": "five"}},
        {"key": "7", "values": {"kind": "a", "body": "seven"}},
    ]))
    .expect("notes")
}

fn read(host: &mut Host, page: &Value, writes: &Value) -> Outcome {
    let mut params = page.clone();
    params["writes"] = writes.clone();
    let core = Core::new().with(Notes);
    let spec = TypeSpec::new("Page").with(UseSpec::on_type("Notes", None));
    let command = Command::new(
        Caller::new("ada", Vec::<String>::new()),
        1000,
        Action::Operation {
            key: "p1".into(),
            use_id: "Notes".into(),
            operation: "page".into(),
            params,
        },
    );
    core.drive(&spec, &command, host)
}

fn answered(host: &mut Host, page: &Value, writes: &Value) -> Vec<SubRow> {
    match read(host, page, writes) {
        Outcome::Changed(changes) => serde_json::from_value(changes.result).expect("rows"),
        Outcome::Refused(refusal) => panic!("{refusal:?}"),
    }
}

/// Every page over every set of writes is the page of the whole table with
/// the writes on it, whether the host answers pages or not.
#[test]
fn a_page_is_the_page_of_the_table_as_the_run_has_it() {
    let writes = [
        json!([]),
        json!([{"kind": "insert", "key": "3", "values": {"kind": "a", "body": "three"}}]),
        json!([{"kind": "insert", "key": "9", "values": {"kind": "a", "body": "nine"}}]),
        json!([{"kind": "update", "key": "2", "values": {"kind": "a"}}]),
        json!([{"kind": "update", "key": "7", "values": {"kind": null, "body": "7"}}]),
        json!([{"kind": "delete", "key": "1"}]),
        json!([{"kind": "delete", "key": "7"}, {"kind": "delete", "key": "4"}]),
        json!([
            {"kind": "insert", "key": "3", "values": {"body": "three"}},
            {"kind": "update", "key": "3", "values": {"kind": "a"}},
            {"kind": "delete", "key": "5"},
            {"kind": "update", "key": "1", "values": {"kind": null}},
        ]),
        json!([
            {"kind": "delete", "key": "4"},
            {"kind": "insert", "key": "4", "values": {"body": "again"}},
        ]),
        // An update of a row the table does not hold makes none.
        json!([{"kind": "update", "key": "6", "values": {"kind": "a"}}]),
    ];
    let conditions = [
        None,
        Some(json!({"kind": {"eq": "a"}})),
        Some(json!({"kind": {"isNull": true}})),
        Some(json!({"number": {"in": ["1", "3", "7"]}})),
    ];
    let mut checked = 0;
    for writes in &writes {
        let table = {
            let mut whole = Host {
                rows: notes(),
                pages: true,
                asked: Vec::new(),
            };
            answered(&mut whole, &json!({}), writes)
        };
        for condition in &conditions {
            for after in [
                None,
                Some(""),
                Some("0"),
                Some("2"),
                Some("3"),
                Some("5"),
                Some("9"),
            ] {
                for descending in [false, true] {
                    for limit in [None, Some(1), Some(2), Some(10)] {
                        for without in [json!([]), json!(["body"]), json!(["kind", "body"])] {
                            let mut page = json!({"without": without});
                            if let Some(condition) = condition {
                                page["where"] = condition.clone();
                            }
                            if let Some(after) = after {
                                page["after"] = json!(after);
                            }
                            if descending {
                                page["descending"] = json!(true);
                            }
                            if let Some(limit) = limit {
                                page["limit"] = json!(limit);
                            }
                            let expected = page_of(&page).of(Some("number"), table.clone());
                            for pages in [true, false] {
                                let mut host = Host {
                                    rows: notes(),
                                    pages,
                                    asked: Vec::new(),
                                };
                                assert_eq!(
                                    answered(&mut host, &page, writes),
                                    expected,
                                    "page {page} over {writes}, pages {pages}, asked {:?}",
                                    host.asked
                                );
                                checked += 1;
                            }
                        }
                    }
                }
            }
        }
    }
    assert_eq!(checked, 10 * 4 * 7 * 2 * 4 * 3 * 2);
}

/// What the host is asked for: the page itself, one row more for each row
/// the run deleted, and every row when an update may have made one meet the
/// condition.
#[test]
fn a_page_asks_for_no_more_than_the_runs_writes_need() {
    let last = json!({"descending": true, "limit": 1, "without": ["body"]});
    let of_a = json!({"where": {"kind": {"eq": "a"}}, "limit": 2, "without": ["kind", "body"]});
    let delete = json!([{"kind": "delete", "key": "7"}, {"kind": "delete", "key": "7"}]);
    let update = json!([{"kind": "update", "key": "2", "values": {"kind": "a"}}]);
    let made = json!([
        {"kind": "insert", "key": "9", "values": {"body": "nine"}},
        {"kind": "update", "key": "9", "values": {"kind": "a"}},
    ]);
    for (page, writes, asked) in [
        (&last, &json!([]), last.clone()),
        (
            &last,
            &delete,
            json!({"descending": true, "limit": 2, "without": ["body"]}),
        ),
        (&last, &update, last.clone()),
        // The core tests the condition again, so it reads the field the
        // page leaves out.
        (
            &of_a,
            &json!([]),
            json!({"where": {"kind": {"eq": "a"}}, "limit": 2, "without": ["body"]}),
        ),
        (
            &of_a,
            &made,
            json!({"where": {"kind": {"eq": "a"}}, "limit": 2, "without": ["body"]}),
        ),
        (&of_a, &update, json!({"without": ["body"]})),
        // An order alone says nothing of every row.
        (&json!({"descending": true}), &json!([]), json!({})),
    ] {
        let mut host = Host {
            rows: notes(),
            pages: true,
            asked: Vec::new(),
        };
        answered(&mut host, page, writes);
        assert_eq!(host.asked, [asked], "page {page} over {writes}");
    }
    // A page of nothing asks for nothing.
    let mut host = Host {
        rows: notes(),
        pages: true,
        asked: Vec::new(),
    };
    assert!(answered(&mut host, &json!({"limit": 0}), &json!([])).is_empty());
    let before_the_first = json!({"after": "", "descending": true});
    assert!(answered(&mut host, &before_the_first, &json!([])).is_empty());
    assert!(host.asked.is_empty());
    // Every key is past the empty one, which a host may read as none given.
    let all = json!({"after": "", "limit": 9});
    assert_eq!(answered(&mut host, &all, &json!([])), notes());
    assert_eq!(host.asked, [json!({"limit": 9})]);
}

/// A page cannot leave out the table's key or a field the table does not
/// declare.
#[test]
fn a_page_leaves_out_declared_fields_alone() {
    for field in ["number", "size"] {
        let mut host = Host {
            rows: notes(),
            pages: true,
            asked: Vec::new(),
        };
        let Outcome::Refused(refusal) = read(&mut host, &json!({"without": [field]}), &json!([]))
        else {
            panic!("a page without {field} is refused");
        };
        assert!(
            refusal.message.contains(&format!(
                "sub_rows_page(notes): {field} is not a field of the table a page can leave out"
            )),
            "{}",
            refusal.message
        );
    }
}

/// The page a host that holds its rows in memory makes, by the use's
/// declared key field.
#[test]
fn the_core_makes_a_page_for_a_host_that_holds_the_rows() {
    let core = Core::new().with(Notes);
    let spec = TypeSpec::new("Page").with(UseSpec::on_type("Notes", None));
    let page = SubRowsPage::last(1)
        .meeting(Condition::new().test("number", "ne", json!("7")))
        .without(["kind"]);
    assert_eq!(
        core.page_sub_rows(Some(&spec), "Notes", "notes", &page, notes()),
        [SubRow::new(
            "5",
            BTreeMap::from([("body".to_owned(), json!("five"))])
                .into_iter()
                .collect::<Map<_, _>>()
        )]
    );
}
