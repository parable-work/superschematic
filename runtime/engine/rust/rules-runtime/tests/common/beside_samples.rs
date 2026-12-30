//! A plan that tries a draft's formulas (#1320) on types that point at a
//! compiled service's (#1325): the draft is served with what it borrows, the
//! rows are the ones a list by the plan's caller answers, held to the page
//! they inherit their audience from, and no page is a row of a sample.

use serde_json::{json, Value};
use superschematic_rules::{Caller, Code};
use superschematic_rules_runtime::{Binaries, Drain, Runtime};

use super::audience::{create, does, text, uuid};
use super::beside::{deploy, field, person, titles, Both, Site, ANN};
use super::beside_audience::{callers, opened, published, On, EVERYONES, LINK, LINKED, PUBLIC};
use super::formulas::{evaluator, formulas};
use super::rowfeatures::publish;
use super::{host, key, Clock};

const LENGTH: &str = "({ title }) => title.length";
const TENS: &str = "({ title }) => title.length * 10";

/// `records-db` with the size of each record's title and each part's, which
/// a source gives, and a note beside them that points at nothing.
fn sized(mut document: Value, from: &str, source: &str) -> Value {
    document["types"]["Note"] = json!({"name": "Note", "role": "DBTable", "fields": [key(),
        {"name": "title", "typeRef": {"name": "string"}, "required": true}]});
    for type_name in ["Note", "Record", "Part"] {
        let Some(type_def) = document["types"].get_mut(type_name) else {
            continue;
        };
        let from = if type_name == "Record" { from } else { "title" };
        let used = formulas(json!({"fields": {"size": {"from": [from], "source": source}}}));
        match type_def.get_mut("behaviors").and_then(Value::as_array_mut) {
            Some(uses) => uses.push(used),
            None => type_def["behaviors"] = json!([used]),
        }
        let fields = type_def["fields"].as_array_mut().expect("the fields");
        fields.push(field("size", "number"));
    }
    document
}

/// What a plan makes stale, with a sample of each, as `caller` asks for it.
fn sampled(runtime: &mut Runtime, caller: &Caller, draft: &Value, rows: usize) -> Vec<Value> {
    let plan = json!({"kind": "plan", "documents": [draft], "sample": rows});
    let plan = does(runtime, caller, plan);
    plan["stale"].as_array().expect("what is stale").clone()
}

/// The types of the entries, in order of their names.
fn types(entries: &[Value]) -> Vec<String> {
    let mut types: Vec<String> = entries.iter().map(|entry| text(&entry["type"])).collect();
    types.sort();
    types
}

pub fn a_draft_is_tried_on_what_its_caller_reads(site: &dyn Site, binaries: &Binaries) {
    let compiled = opened(true, true, &[]);
    deploy(site, binaries, &compiled);
    On::page(site, EVERYONES, "everyone", &[]);
    On::page(site, PUBLIC, "public", &[]);
    On::page(site, LINKED, "named", &[LINK]);
    let clock = Clock::now();
    let server = |compiled: &Value| {
        host(&|| site.open(), binaries, &clock)
            .with_formulas(evaluator())
            .with_drain(Drain::WhenAsked)
            .with_beside(vec![compiled.clone()])
            .expect("the compiled service's documents")
    };
    let ann = person(ANN);

    // A draft that is the first to point at a page is served with it, and
    // tries what is published already.
    let mut runtime = server(&compiled);
    let mut alone = published(true, true);
    alone["types"] = json!({});
    publish(&mut runtime, sized(alone, "title", LENGTH));
    does(
        &mut runtime,
        &ann,
        create("Note", json!({"title": "beech"})),
    );
    let first = sized(published(true, true), "title", TENS);
    let entries = sampled(&mut runtime, &ann, &first, 5);
    assert_eq!(types(&entries), ["Note"], "{entries:?}");
    assert_eq!(
        entries[0]["samples"][0]["fields"],
        json!({"size": {"value": 50, "was": 5}}),
        "{entries:?}"
    );

    publish(&mut runtime, sized(published(true, true), "title", LENGTH));
    let mut at = Both {
        site,
        binaries,
        clock: clock.clone(),
        runtime,
    };
    for (page, title) in [(EVERYONES, "elm"), (PUBLIC, "rowan"), (LINKED, "hazel")] {
        On::make(&mut at, page, title);
    }
    let mut own = json!({"title": "yew", "owner": uuid(ANN), "pageId": uuid(EVERYONES)});
    own["audience"] = json!("private");
    does(&mut at.runtime, &ann, create("Record", own));
    at.runtime.run_due().expect("the background");

    // Each caller is given what a list answers it, of the records and of the
    // parts, whose audience is a page's through a record's.
    let mut callers: Vec<(&str, Caller)> = callers().into();
    callers.push(("the owner", ann.clone()));
    let read: [&[&str]; 5] = [
        &["elm", "rowan"],
        &["rowan"],
        &["hazel", "rowan"],
        &["rowan"],
        &["elm", "hazel", "rowan", "yew"],
    ];
    for ((name, caller), read) in callers.iter().zip(read) {
        assert_eq!(
            titles(&mut at.runtime, caller, "Record", Value::Null),
            read,
            "{name}"
        );
        for rows in [1, 20] {
            let entries = sampled(&mut at.runtime, caller, &first, rows);
            assert_eq!(types(&entries), ["Note", "Part", "Record"], "{entries:?}");
            for entry in &entries {
                let list = json!({"kind": "list", "type": entry["type"],
                    "sort": [{"field": "id"}], "limit": rows});
                let listed = does(&mut at.runtime, caller, list);
                let expected: Vec<Value> = listed["items"]
                    .as_array()
                    .expect("the rows")
                    .iter()
                    .map(|row| {
                        let size = text(&row["title"]).len();
                        json!({"key": row["id"], "fields": {
                            "size": {"value": size * 10, "was": size}}})
                    })
                    .collect();
                assert_eq!(entry["samples"], json!(expected), "{name}: {entry}");
            }
        }
    }

    // No formula reads a page, so no step on one could stop a sample.
    let reads = sized(published(true, true), "page.title", LENGTH);
    let plan = json!({"kind": "plan", "documents": [reads], "sample": 3});
    let refused = at.runtime.answer(&ann, &plan).expect_err("a page's title");
    assert_eq!(refused.code, Code::InvalidSchema, "{refused:?}");
    assert!(refused.message.contains("page.title"), "{refused:?}");

    // Once no page may be public, neither may a record: a guest is given
    // none of them by a draft that says so.
    at.sql("UPDATE page SET audience = 'everyone' WHERE audience = 'public'");
    let compiled = opened(false, true, &[]);
    deploy(site, binaries, &compiled);
    let guest = &callers[1].1;
    let next = sized(published(false, true), "title", TENS);
    let entries = sampled(&mut server(&compiled), guest, &next, 20);
    assert_eq!(types(&entries), ["Note", "Part", "Record"], "{entries:?}");
    for entry in &entries {
        let given = &entry["samples"];
        match entry["type"].as_str().expect("a type") {
            "Note" => assert_eq!(given.as_array().map(Vec::len), Some(1), "{entry}"),
            // Postgres changes a function, and the records are read by what
            // their lists have come to mean.
            _ if site.postgres() => assert_eq!(given, &json!([]), "{entry}"),
            name => assert_eq!(
                entry["samplesSkipped"],
                json!(format!(
                    "the plan changes the table {}",
                    name.to_lowercase()
                )),
                "{entry}"
            ),
        }
    }
}
