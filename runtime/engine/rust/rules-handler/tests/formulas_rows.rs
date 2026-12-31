//! A lookup, the row before and a set's conditions as inputs of a formula
//! (#1315), through the handler: what a define and a publish refuse, and
//! that a write of the rows they read is heard.

mod common;

use common::Host;
use serde_json::{json, Map, Value};
use superschematic_rules::{Caller, Code};
use superschematic_rules_handler::{serve, Context, Handler, Reading, Request};

fn rate_doc(more: Value) -> Value {
    let mut document = json!({
        "name": "Rate",
        "fields": [
            {"name": "currency", "typeRef": {"name": "string"}, "required": true, "unique": true},
            {"name": "region", "typeRef": {"name": "string"}},
            {"name": "grade", "typeRef": {"name": "number"}},
            {"name": "day", "typeRef": {"name": "Temporal.Date"}, "unique": true},
            {"name": "value", "typeRef": {"name": "number"}},
            {"name": "token", "typeRef": {"name": "string"}, "secret": true},
            {"name": "sealed", "typeRef": {"name": "string"}, "encryptedAtRest": true}
        ],
        "indexes": [
            {"keys": ["region", "grade"], "unique": true},
            {"keys": [{"fields": ["region"], "expression": "lower(region)"}], "unique": true},
            {"keys": ["grade"], "unique": true, "where": "grade > 0"}
        ]
    });
    for (name, value) in more.as_object().into_iter().flatten() {
        document[name.as_str()] = value.clone();
    }
    document
}

fn entry_doc(config: Value) -> Value {
    json!({
        "name": "Entry",
        "fields": [
            {"name": "account", "typeRef": {"name": "string"}},
            {"name": "currency", "typeRef": {"name": "string"}},
            {"name": "region", "typeRef": {"name": "string"}},
            {"name": "grade", "typeRef": {"name": "number"}},
            {"name": "day", "typeRef": {"name": "Temporal.Date"}},
            {"name": "amount", "typeRef": {"name": "number"}},
            {"name": "token", "typeRef": {"name": "string"}, "secret": true},
            {"name": "balance", "typeRef": {"name": "number"}},
            {"name": "converted", "typeRef": {"name": "number"}}
        ],
        "behaviors": [
            {"name": "Formulas", "config": config},
            {"name": "Ordered", "field": "place", "config": {"within": "account"}}
        ]
    })
}

fn item_doc() -> Value {
    json!({
        "name": "Item",
        "fields": [
            {"name": "entry", "typeRef": {"name": "Entry"}, "relation": {"type": "Entry"}},
            {"name": "product", "typeRef": {"name": "Product"}, "relation": {"type": "Product"}},
            {"name": "amount", "typeRef": {"name": "number"}},
            {"name": "extra", "typeRef": {"name": "Generic.JSON"}},
            {"name": "billable", "typeRef": {"name": "boolean"}},
            {"name": "day", "typeRef": {"name": "Temporal.Date"}},
            {"name": "at", "typeRef": {"name": "Temporal.DateTime"}}
        ]
    })
}

fn product_doc() -> Value {
    json!({
        "name": "Product",
        "fields": [
            {"name": "category", "typeRef": {"name": "string"}},
            {"name": "launched", "typeRef": {"name": "Temporal.Date"}},
            {"name": "cost", "typeRef": {"name": "string"}, "secret": true},
            {"name": "tags", "typeRef": {"name": "string", "isArray": true}}
        ]
    })
}

fn config(parts: Value) -> Value {
    let mut config = json!({"permission": "ledger.compute"});
    for (name, value) in parts.as_object().into_iter().flatten() {
        config[name.as_str()] = value.clone();
    }
    config
}

fn lookup(key: Value, from: &str) -> Value {
    config(json!({
        "lookups": {"unit": {"schema": "Rate", "key": key}},
        "fields": {"converted": {"from": [from], "function": "f"}}
    }))
}

fn plain() -> Value {
    config(json!({"fields": {"converted": {"from": ["amount"], "function": "f"}}}))
}

fn publish_refusal(host: &mut Host, type_name: &str) -> String {
    let refusal = host.refused(&Request::Publish {
        type_name: type_name.into(),
        discard: false,
        renames: Vec::new(),
    });
    assert_eq!(refusal.code, Code::InvalidSchema, "{}", refusal.message);
    refusal.message
}

#[test]
fn a_publish_holds_what_a_lookup_and_a_sets_conditions_read() {
    let set = |conditions: Value| {
        let mut set = json!({"schema": "Item", "link": "entry", "fold": "count"});
        for (name, value) in conditions.as_object().into_iter().flatten() {
            set[name.as_str()] = value.clone();
        }
        config(
            json!({"sets": {"items": set}, "fields": {"balance": {"from": ["items"], "function": "f"}}}),
        )
    };
    for (config, expected) in [
        (
            lookup(json!({"value": "amount"}), "unit.value"),
            "lookups: unit: value is no unique key of Rate: a lookup names every field of its key, or of one unique key with no condition and no expression, so it finds one row",
        ),
        (
            lookup(json!({"region": "region"}), "unit.value"),
            "lookups: unit: region is no unique key of Rate",
        ),
        (
            lookup(json!({"grade": "grade"}), "unit.value"),
            "lookups: unit: grade is no unique key of Rate",
        ),
        (
            lookup(json!({"currency": "grade"}), "unit.value"),
            "lookups: unit takes its key's currency, which holds a string, from grade, which holds a number",
        ),
        (
            lookup(json!({"day": "day"}), "unit.value"),
            "lookups: unit takes its key's day from day: a key holds a string, a number, a boolean, an enum's value or an id, and no list, map, JSON or time",
        ),
        (
            lookup(json!({"currency": "token"}), "unit.value"),
            "lookups: unit finds its row by Entry's token, which is secret: a secret is in no operation's result",
        ),
        (
            lookup(json!({"currency": "currency"}), "unit.price"),
            "fields: converted reads unit.price: Rate has no field price",
        ),
        (
            lookup(json!({"currency": "currency"}), "unit.token"),
            "fields: converted reads unit.token, which is secret: a secret is in no operation's result",
        ),
        (
            lookup(json!({"currency": "currency"}), "unit.sealed"),
            "fields: converted reads unit.sealed, which is secret: a secret is in no operation's result",
        ),
        (
            set(json!({"where": {"product.maker.name": "x"}})),
            "sets: items: where's product.maker.name is no field of the row one to-one relation of Item reaches (<relation>.<field>)",
        ),
        (
            set(json!({"or": [{"maker.name": "x"}]})),
            "sets: items: where's maker.name: maker is not a to-one relation of Item (its relations: entry, product)",
        ),
        (
            set(json!({"or": [{"product.tags": "x"}]})),
            "sets: items: where's product.tags: Product has no field tags a set reads",
        ),
        (
            set(json!({"where": {"product.cost": "x"}})),
            "sets: items reads Product's cost, which is secret: a secret is in no operation's result",
        ),
        (
            set(json!({"where": {"extra": "x"}})),
            "sets: items: where holds a string, a number, a boolean, a date or a date-time, and Item's extra holds any JSON value",
        ),
        (
            set(json!({"or": [{"billable": {"gt": 1}}]})),
            "sets: items: where's gt orders a number, a string, a date or a date-time field, and Item's billable holds a boolean",
        ),
        (
            set(json!({"where": {"day": {"lt": "2026-02-30"}}})),
            "sets: items: where's lt tests Item's day, a date, whose operands are the text of one (2026-01-31), against \"2026-02-30\"",
        ),
        (
            set(json!({"or": [{"at": "2026-01-31T09:00:00"}]})),
            "sets: items: where's eq tests Item's at, a date-time, whose operands are the text of one with its zone (2026-01-31T09:00:00Z), against \"2026-01-31T09:00:00\"",
        ),
    ] {
        // The entry is published first with no input beyond its row, so that
        // the item, which points at it, has a version to be read.
        let mut host = Host::new();
        host.publish(product_doc());
        host.publish(rate_doc(json!({})));
        host.publish(entry_doc(plain()));
        host.publish(item_doc());
        host.ok(&Request::Define {
            document: entry_doc(config),
        });
        let message = publish_refusal(&mut host, "Entry");
        assert!(
            message.contains(&format!("type Entry: behavior Formulas config: {expected}")),
            "expected {expected:?} in {message:?}"
        );
    }
}

#[test]
fn a_publish_of_a_looked_up_type_holds_the_lookups_of_it() {
    let mut host = Host::new();
    host.publish(rate_doc(json!({})));
    host.publish(entry_doc(lookup(
        json!({"region": "region", "grade": "grade"}),
        "unit.value",
    )));
    // Without the unique index the lookup would find one of several rows.
    host.ok(&Request::Define {
        document: rate_doc(json!({"indexes": []})),
    });
    let message = publish_refusal(&mut host, "Rate");
    assert!(
        message.contains("type Entry: behavior Formulas config: lookups: unit: region, grade is no unique key of Rate"),
        "{message}"
    );
    // A formula of the rate that reads the entry back closes a circle.
    let mut circle = rate_doc(
        json!({"behaviors": [{"name": "Formulas", "config": config(json!({
        "fields": {"value": {"from": ["entry.converted"], "function": "f"}}}))}]}),
    );
    circle["fields"].as_array_mut().expect("fields").push(
        json!({"name": "entry", "typeRef": {"name": "Entry"}, "relation": {"type": "Entry"}}),
    );
    host.ok(&Request::Define { document: circle });
    let message = publish_refusal(&mut host, "Rate");
    assert!(
        message.contains(
            "fields: Rate.value reads Entry.converted reads Rate.value: formulas that read one another in a circle have no order to compute in"
        ),
        "{message}"
    );
}

// Runtime mode's handler, which takes a type that declares an audience.
fn over_tables(host: &mut Host, request: &Request) -> Result<Value, superschematic_rules::Refusal> {
    host.now += 1;
    let context = Context::new(
        common::admin(),
        host.now,
        "r",
        u128::from(host.now.unsigned_abs()),
    );
    let handler = Handler::new(&host.core, &host.declarations).with_reading(Reading::Queries);
    serve(&handler, &mut host.store, request, &context)
}

#[test]
fn a_type_with_an_audience_is_looked_up_by_none_and_reads_no_row_before() {
    let publish = |type_name: &str| Request::Publish {
        type_name: type_name.into(),
        discard: false,
        renames: Vec::new(),
    };
    let audience = json!({"audience": {"owner": "ownerId"}});
    let owned = |mut document: Value| {
        document["audience"] = audience["audience"].clone();
        document["fields"]
            .as_array_mut()
            .expect("fields")
            .push(json!({"name": "ownerId", "typeRef": {"name": "Identity.UUID"}}));
        document
    };
    let before = config(json!({"before": {"previous": "place"},
        "fields": {"balance": {"from": ["amount", "previous.balance"], "function": "f"}}}));
    // The row before, at the define.
    let mut host = Host::new();
    let refusal = over_tables(
        &mut host,
        &Request::Define {
            document: owned(entry_doc(before)),
        },
    )
    .expect_err("a before of a type with an audience");
    assert!(
        refusal.message.contains(
            "type Entry: behavior Formulas config: before: previous reads the row before of Entry, which declares @audience: a caller places its row beside one it may not see, and reads that row's values"
        ),
        "{}",
        refusal.message
    );
    // A lookup of a type that has an audience, and one that gets it later.
    let expected = "type Entry: behavior Formulas config: lookups: unit: Rate declares @audience, and the key a lookup reads by is a caller's own to write: it would read the values of a row it may not see";
    let by_currency = || entry_doc(lookup(json!({"currency": "currency"}), "unit.value"));
    for audience_first in [true, false] {
        let mut host = Host::new();
        let documents = if audience_first {
            [owned(rate_doc(json!({}))), by_currency()]
        } else {
            [by_currency(), owned(rate_doc(json!({})))]
        };
        let [first, second] = documents;
        for (document, refused) in [(first, false), (second, true)] {
            let name = document["name"].as_str().expect("a name").to_owned();
            if refused && !audience_first {
                over_tables(
                    &mut host,
                    &Request::Define {
                        document: rate_doc(json!({})),
                    },
                )
                .expect("the rate with no audience");
                over_tables(&mut host, &publish("Rate")).expect("its publish");
            }
            over_tables(&mut host, &Request::Define { document }).expect("the define");
            let published = over_tables(&mut host, &publish(&name));
            if refused {
                let refusal = published.expect_err("a lookup of a type with an audience");
                assert!(refusal.message.contains(expected), "{}", refusal.message);
            } else {
                published.expect("the first publish");
            }
        }
    }
}

fn operation(host: &mut Host, id: &str, name: &str, params: Value) -> Value {
    host.as_(
        &Caller::new("computer", ["ledger.compute"]),
        &Request::Operation {
            type_name: "Entry".into(),
            id: id.into(),
            use_id: "Formulas".into(),
            operation: name.into(),
            params,
            preconditions: Map::new(),
            expected_version: None,
        },
    )
    .unwrap_or_else(|refusal| panic!("{name}: {}", refusal.message))
}

// settle settles converted of an entry: its amount at the rate looked up.
fn settle(host: &mut Host, id: &str) -> Value {
    let pending = operation(host, id, "pending", json!({}));
    if let Some(item) = pending["items"].get(0) {
        let of = |name: &str| item["inputs"][name].as_f64().unwrap_or(0.0);
        let value = of("amount") * of("unit.value");
        operation(
            host,
            id,
            "settle",
            json!({"basis": pending["basis"], "values": {"converted": value}}),
        );
    }
    host.get("Entry", id).expect("the entry")["converted"].clone()
}

#[test]
fn a_write_of_a_looked_up_row_reaches_every_entry_that_holds_its_key() {
    let mut host = Host::new();
    host.publish(rate_doc(json!({})));
    host.publish(entry_doc(config(json!({
        "lookups": {"unit": {"schema": "Rate", "key": {"currency": "currency"}}},
        "fields": {"converted": {"from": ["amount", "unit.value"], "function": "f"}}
    }))));
    host.create("Rate", json!({"id": "eur", "currency": "EUR", "value": 2}))
        .expect("a rate");
    for n in 0..250 {
        host.create(
            "Entry",
            json!({"id": format!("e{n:03}"), "currency": "EUR", "amount": n}),
        )
        .expect("an entry");
    }
    host.create(
        "Entry",
        json!({"id": "usd", "currency": "USD", "amount": 1}),
    )
    .expect("an entry");
    host.run_due();
    for id in ["e000", "e001", "e249"] {
        settle(&mut host, id);
    }
    assert_eq!(settle(&mut host, "e249"), json!(498.0));
    host.update("Rate", "eur", json!({"value": 3}))
        .expect("the rate moves");
    // Three commands judge the 250 entries, a hundred at most each, and
    // each goes on where the one before left off.
    let ran = host.run_due();
    let of_rate: Vec<_> = ran
        .iter()
        .filter(
            |ran| matches!(&ran.request, Request::Change { type_name, .. } if type_name == "Rate"),
        )
        .collect();
    assert_eq!(of_rate.len(), 3);
    assert!(ran.iter().all(|ran| ran.outcome.is_ok()));
    for id in ["e001", "e249"] {
        let row = host.get("Entry", id).expect("the entry");
        assert_eq!(row["formulasHasStale"], json!(true), "{id}");
    }
    assert_eq!(settle(&mut host, "e249"), json!(747.0));
}
