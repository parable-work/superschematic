//! Development mode with a formula evaluator (#1314): what a define
//! refuses, a write that settles the row's sources in its transaction for a
//! caller who holds no permission, a batch, a source that never ends, and a
//! publish that moves a source, which computes the type's rows again.

#![cfg(feature = "formulas")]

use std::sync::Arc;

use serde_json::{json, Map, Value};
use superschematic_rules::{Caller, Refusal};
use superschematic_rules_dev::formulas::{Evaluator, Options};
use superschematic_rules_dev::Dev;
use superschematic_rules_handler::Request;

const TIMES: &str = "({ quantity, price }) => quantity * price";

fn dev() -> Dev {
    let evaluator = Evaluator::deferred(Options {
        steps: 2_000_000,
        ..Options::default()
    })
    .expect("the limits are ones a host has");
    Dev::memory()
        .expect("SQLite opens")
        .with_clock(|| 1_767_225_600_000)
        .with_formulas(Arc::new(evaluator))
}

fn line(source: &str) -> Request {
    let number = |name: &str| json!({"name": name, "typeRef": {"name": "number"}});
    Request::Define {
        document: json!({"name": "Line",
        "fields": [number("quantity"), number("price"), number("total"), number("double")],
        "behaviors": [{"name": "Formulas", "config": {"permission": "lines.compute", "fields": {
            "double": {"from": ["total"], "source": "({ total }) => total * 2"},
            "total": {"from": ["quantity", "price"], "source": source}
        }}}]}),
    }
}

fn publish() -> Request {
    Request::Publish {
        type_name: "Line".into(),
        discard: false,
        renames: Vec::new(),
    }
}

fn object(value: Value) -> Map<String, Value> {
    value.as_object().cloned().expect("an object")
}

fn create(quantity: u32, price: u32) -> Request {
    Request::Create {
        type_name: "Line".into(),
        data: object(json!({"quantity": quantity, "price": price})),
        params: Map::new(),
    }
}

/// A request of a caller who holds no permission.
fn ask(dev: &mut Dev, request: &Request) -> Result<Value, Refusal> {
    dev.request(&Caller::new("alice", Vec::<String>::new()), request)
}

fn get(dev: &mut Dev, id: &Value) -> Value {
    let request = Request::Get {
        type_name: "Line".into(),
        id: id.as_str().expect("an id").into(),
    };
    ask(dev, &request).expect("read")
}

fn computed(row: &Value) -> (&Value, &Value) {
    (&row["total"], &row["double"])
}

#[test]
fn a_host_with_an_evaluator_settles_the_sources_of_a_write() {
    let mut plain = Dev::memory().expect("SQLite opens");
    let refused = ask(&mut plain, &line(TIMES)).expect_err("no evaluator");
    assert!(refused.message.contains("evaluator"), "{refused:?}");

    let mut dev = dev();
    for (source, why) in [
        ("({ quantity }) => {", "total's source is refused"),
        ("42", "total's source is refused"),
    ] {
        let refused = ask(&mut dev, &line(source)).expect_err(source);
        assert!(refused.message.contains(why), "{refused:?}");
    }

    ask(&mut dev, &line(TIMES)).expect("defined");
    ask(&mut dev, &publish()).expect("published");
    let row = ask(&mut dev, &create(3, 4)).expect("created");
    assert_eq!(computed(&row), (&json!(12), &json!(24)), "{row}");
    assert_eq!(row["formulasHasStale"], json!(false), "{row}");
    assert_eq!(
        computed(&get(&mut dev, &row["id"])),
        (&json!(12), &json!(24))
    );

    let batch: Request = serde_json::from_value(json!({"kind": "batch", "items": [
        {"kind": "create", "type": "Line", "data": {"quantity": 1, "price": 2}},
        {"kind": "update", "type": "Line", "id": row["id"], "patch": {"price": 5}}
    ]}))
    .expect("a batch");
    let answered = ask(&mut dev, &batch).expect("the batch");
    assert_eq!(computed(&answered["results"][0]), (&json!(2), &json!(4)));
    assert_eq!(computed(&answered["results"][1]), (&json!(15), &json!(30)));

    // A publish that moves a source computes the rows that stand again, by
    // the new one.
    ask(
        &mut dev,
        &line("({ quantity, price }) => quantity * price + 1"),
    )
    .expect("defined");
    ask(&mut dev, &publish()).expect("published");
    let read = get(&mut dev, &row["id"]);
    assert_eq!(computed(&read), (&json!(16), &json!(32)), "{read}");

    // A source that never ends is its field's error, and the host goes on.
    let endless = "({ quantity, price }) => { while (quantity > 9) {} return quantity * price; }";
    ask(&mut dev, &line(endless)).expect("defined");
    ask(&mut dev, &publish()).expect("published");
    let row = ask(&mut dev, &create(10, 1)).expect("the write stands");
    assert_eq!(row["quantity"], json!(10), "{row}");
    assert_eq!(row["formulasErrors"]["total"]["class"], "timeout", "{row}");
    assert_eq!(row["formulasErrors"]["double"]["class"], "input", "{row}");
    let row = ask(&mut dev, &create(2, 3)).expect("created");
    assert_eq!(computed(&row), (&json!(6), &json!(12)));
}
