//! Development-mode integration tests for groups and totals (#1318):
//! types defined as JSON documents, with no generated code, and an
//! `aggregate` of their rows. A totals row is the grouping by no field; a
//! pivot is one by two; a date-time and a date key by the day, the week or
//! the month they fall in, a date-time's in the request's time zone; the
//! groups read in their keys' order and page by a cursor; a field a
//! behavior computes at a read is no key and no measure; and the request
//! reads as its caller.

mod common;

use common::{object, Host};
use serde_json::{json, Value};
use superschematic_rules::{Caller, Code};
use superschematic_rules_handler::aggregate::{Bucket, GroupBy, Measure, Op};
use superschematic_rules_handler::http::{route, HttpRequest, Routed};
use superschematic_rules_handler::{
    serve, tools, Context, Declarations, Handler, MemoryStore, Policy, Request,
};

const HOUR: i64 = 3_600_000;

fn project_doc() -> Value {
    json!({"name": "Project", "fields": [
        {"name": "id", "typeRef": {"name": "string"}, "key": true},
        {"name": "name", "typeRef": {"name": "string"}, "required": true}
    ]})
}

fn expense_doc() -> Value {
    json!({"name": "Expense",
    "behaviors": [
        {"name": "Workflow", "field": "status", "config": {"states": ["draft", "filed"], "transitions": [{"from": "draft", "to": "filed"}]}},
        {"name": "Timers", "config": {"deadlines": {"nudge": {"start": {"create": true}, "afterMs": HOUR, "then": {"transition": "filed"}}}}}
    ],
    "fields": [
        {"name": "id", "typeRef": {"name": "string"}, "key": true},
        {"name": "title", "typeRef": {"name": "string"}, "required": true},
        {"name": "amount", "typeRef": {"name": "number"}},
        {"name": "units", "typeRef": {"name": "Generic.Int64"}},
        {"name": "category", "typeRef": {"name": "string"}},
        {"name": "spentOn", "typeRef": {"name": "Temporal.Date"}},
        {"name": "paidAt", "typeRef": {"name": "Temporal.DateTime"}},
        {"name": "meta", "typeRef": {"name": "Generic.JSON"}},
        {"name": "project", "typeRef": {"name": "Project"}, "relation": {"type": "Project"}}
    ]})
}

/// Five expenses: two of travel and two of food over two projects, the
/// days around the first of March 2026, and one that holds an amount and
/// little else.
fn expenses() -> Host {
    let mut host = Host::new();
    host.publish(project_doc());
    host.publish(expense_doc());
    for (id, name) in [("p1", "Launch"), ("p2", "Office")] {
        host.create("Project", json!({"id": id, "name": name}))
            .expect("a project");
    }
    for row in [
        json!({"id": "e1", "title": "a", "amount": 10, "units": 1, "category": "travel", "spentOn": "2026-03-01", "paidAt": "2026-03-01T03:30:00.000Z", "projectId": "p1"}),
        json!({"id": "e2", "title": "b", "amount": 20.5, "units": 2, "category": "travel", "spentOn": "2026-03-02", "paidAt": "2026-03-02T12:00:00.000Z", "projectId": "p1"}),
        json!({"id": "e3", "title": "c", "amount": 5, "units": 3, "category": "food", "spentOn": "2026-02-27", "paidAt": "2026-02-27T23:00:00.000Z", "projectId": "p2"}),
        json!({"id": "e4", "title": "d", "amount": 2.5, "category": "food", "spentOn": "2026-03-09", "paidAt": "2026-03-09T00:00:00.000Z", "projectId": "p2", "meta": {"note": "split"}}),
        json!({"id": "e5", "title": "e", "amount": 100, "units": 5}),
    ] {
        host.create("Expense", row).expect("an expense");
    }
    for id in ["e2", "e3"] {
        host.ok(&Request::Operation {
            type_name: "Expense".into(),
            id: id.into(),
            use_id: "status".into(),
            operation: "transition".into(),
            params: json!({"to": "filed"}),
            preconditions: object(json!({})),
            expected_version: None,
        });
    }
    host
}

fn by(field: &str) -> GroupBy {
    GroupBy {
        field: field.into(),
        bucket: None,
    }
}

fn bucketed(field: &str, bucket: Bucket) -> GroupBy {
    GroupBy {
        field: field.into(),
        bucket: Some(bucket),
    }
}

fn measure(name: &str, op: Op, field: Option<&str>) -> Measure {
    Measure {
        name: name.into(),
        op,
        field: field.map(str::to_owned),
    }
}

fn aggregate(group_by: Vec<GroupBy>, measures: Vec<Measure>) -> Request {
    Request::Aggregate {
        type_name: "Expense".into(),
        filter: Value::Null,
        group_by,
        measures,
        time_zone: None,
        limit: None,
        cursor: None,
    }
}

fn filtered(request: Request, given: Value) -> Request {
    match request {
        Request::Aggregate {
            type_name,
            group_by,
            measures,
            time_zone,
            limit,
            cursor,
            ..
        } => Request::Aggregate {
            type_name,
            filter: given,
            group_by,
            measures,
            time_zone,
            limit,
            cursor,
        },
        other => other,
    }
}

fn in_zone(request: Request, zone: &str) -> Request {
    match request {
        Request::Aggregate {
            type_name,
            filter,
            group_by,
            measures,
            limit,
            cursor,
            ..
        } => Request::Aggregate {
            type_name,
            filter,
            group_by,
            measures,
            time_zone: Some(zone.into()),
            limit,
            cursor,
        },
        other => other,
    }
}

fn paged(request: Request, limit: usize, cursor: Option<&str>) -> Request {
    match request {
        Request::Aggregate {
            type_name,
            filter,
            group_by,
            measures,
            time_zone,
            ..
        } => Request::Aggregate {
            type_name,
            filter,
            group_by,
            measures,
            time_zone,
            limit: Some(limit),
            cursor: cursor.map(str::to_owned),
        },
        other => other,
    }
}

/// Each group as `[key, measures]`.
fn groups(answer: &Value) -> Vec<Value> {
    answer["groups"]
        .as_array()
        .expect("groups")
        .iter()
        .map(|group| json!([group["key"], group["measures"]]))
        .collect()
}

#[test]
fn a_grouping_by_no_field_is_the_totals_row() {
    let mut host = expenses();
    let totals = aggregate(
        Vec::new(),
        vec![
            measure("n", Op::Count, None),
            measure("total", Op::Sum, Some("amount")),
            measure("least", Op::Min, Some("amount")),
            measure("most", Op::Max, Some("amount")),
            measure("mean", Op::Avg, Some("amount")),
            measure("withUnits", Op::Count, Some("units")),
            measure("units", Op::Sum, Some("units")),
            measure("firstPaid", Op::Min, Some("paidAt")),
            measure("lastSpent", Op::Max, Some("spentOn")),
            measure("lastTitle", Op::Max, Some("title")),
        ],
    );
    let answer = host.ok(&totals);
    assert_eq!(
        answer,
        json!({"groups": [{"key": {}, "measures": {
            "n": 5, "total": 138, "least": 2.5, "most": 100, "mean": 27.6,
            "withUnits": 4, "units": 11,
            "firstPaid": "2026-02-27T23:00:00.000Z", "lastSpent": "2026-03-09", "lastTitle": "e"
        }}], "next": null})
    );
    // The rows a filter keeps, a relation's filter among them.
    let launch = host.ok(&filtered(
        totals.clone(),
        json!({"project": {"name": {"eq": "Launch"}}}),
    ));
    assert_eq!(launch["groups"][0]["measures"]["n"], 2);
    assert_eq!(launch["groups"][0]["measures"]["total"], json!(30.5));
    // Over no row it is still one row: a count and a sum of 0, and no
    // least, greatest or mean.
    let none = host.ok(&filtered(totals, json!({"amount": {"gt": 1000}})));
    assert_eq!(
        none["groups"][0]["measures"],
        json!({"n": 0, "total": 0, "least": null, "most": null, "mean": null,
            "withUnits": 0, "units": 0, "firstPaid": null, "lastSpent": null, "lastTitle": null})
    );
    // With no measure named it counts.
    assert_eq!(
        host.ok(&aggregate(Vec::new(), Vec::new())),
        json!({"groups": [{"key": {}, "measures": {"count": 5}}], "next": null})
    );
}

#[test]
fn rows_group_by_up_to_three_fields_in_their_keys_order() {
    let mut host = expenses();
    // One field: a row with no value of it is the last group.
    let by_category = host.ok(&aggregate(vec![by("category")], Vec::new()));
    assert_eq!(
        groups(&by_category),
        [
            json!([{"category": "food"}, {"count": 2}]),
            json!([{"category": "travel"}, {"count": 2}]),
            json!([{"category": null}, {"count": 1}]),
        ]
    );
    // Two: a field a behavior keeps in the row, and an own one.
    let pivot = host.ok(&aggregate(
        vec![by("status"), by("category")],
        vec![
            measure("n", Op::Count, None),
            measure("total", Op::Sum, Some("amount")),
        ],
    ));
    assert_eq!(
        groups(&pivot),
        [
            json!([{"status": "draft", "category": "food"}, {"n": 1, "total": 2.5}]),
            json!([{"status": "draft", "category": "travel"}, {"n": 1, "total": 10}]),
            json!([{"status": "draft", "category": null}, {"n": 1, "total": 100}]),
            json!([{"status": "filed", "category": "food"}, {"n": 1, "total": 5}]),
            json!([{"status": "filed", "category": "travel"}, {"n": 1, "total": 20.5}]),
        ]
    );
    // A relation's key, a number and the row's key are keys too.
    let by_project = host.ok(&aggregate(
        vec![by("projectId")],
        vec![measure("total", Op::Sum, Some("amount"))],
    ));
    assert_eq!(
        groups(&by_project),
        [
            json!([{"projectId": "p1"}, {"total": 30.5}]),
            json!([{"projectId": "p2"}, {"total": 7.5}]),
            json!([{"projectId": null}, {"total": 100}]),
        ]
    );
    let by_units = host.ok(&aggregate(vec![by("units")], Vec::new()));
    let units: Vec<&Value> = by_units["groups"]
        .as_array()
        .expect("groups")
        .iter()
        .map(|group| &group["key"]["units"])
        .collect();
    assert_eq!(
        units,
        [&json!(1), &json!(2), &json!(3), &json!(5), &Value::Null]
    );
    let by_key = host.ok(&aggregate(vec![by("id")], Vec::new()));
    assert_eq!(by_key["groups"].as_array().map(Vec::len), Some(5));
    // Three fields are the most.
    let three = host.ok(&aggregate(
        vec![by("status"), by("category"), by("projectId")],
        Vec::new(),
    ));
    assert_eq!(three["groups"].as_array().map(Vec::len), Some(5));
}

#[test]
fn a_date_keys_by_the_day_the_week_or_the_month_it_falls_in() {
    let mut host = expenses();
    let counted = |host: &mut Host, request: Request| -> Vec<Value> {
        let answer = host.ok(&request);
        answer["groups"]
            .as_array()
            .expect("groups")
            .iter()
            .map(|group| {
                let key = group["key"].as_object().expect("a key");
                json!([key.values().next(), group["measures"]["count"]])
            })
            .collect()
    };
    let month = aggregate(vec![bucketed("paidAt", Bucket::Month)], Vec::new());
    assert_eq!(
        counted(&mut host, month.clone()),
        [
            json!(["2026-02", 1]),
            json!(["2026-03", 3]),
            json!([null, 1])
        ]
    );
    // Half past three on the first of March in UTC is still February in
    // New York.
    assert_eq!(
        counted(&mut host, in_zone(month, "America/New_York")),
        [
            json!(["2026-02", 2]),
            json!(["2026-03", 2]),
            json!([null, 1])
        ]
    );
    // A week is named by its Monday: the first of March 2026 was a Sunday.
    assert_eq!(
        counted(
            &mut host,
            aggregate(vec![bucketed("paidAt", Bucket::Week)], Vec::new())
        ),
        [
            json!(["2026-02-23", 2]),
            json!(["2026-03-02", 1]),
            json!(["2026-03-09", 1]),
            json!([null, 1])
        ]
    );
    assert_eq!(
        counted(
            &mut host,
            aggregate(vec![bucketed("paidAt", Bucket::Day)], Vec::new())
        )
        .len(),
        5
    );
    // A date is read as it is, in no zone.
    assert_eq!(
        counted(
            &mut host,
            in_zone(
                aggregate(vec![bucketed("spentOn", Bucket::Month)], Vec::new()),
                "America/New_York"
            )
        ),
        [
            json!(["2026-02", 1]),
            json!(["2026-03", 3]),
            json!([null, 1])
        ]
    );
    // An instant a behavior keeps: every row entered its state at the
    // host's clock, the first of January 1970.
    assert_eq!(
        counted(
            &mut host,
            aggregate(vec![bucketed("statusEnteredAt", Bucket::Day)], Vec::new())
        ),
        [json!(["1970-01-01", 5])]
    );
    // With no bucket a date-time keys by its instant.
    assert_eq!(
        counted(&mut host, aggregate(vec![by("paidAt")], Vec::new()))[0],
        json!(["2026-02-27T23:00:00.000Z", 1])
    );
}

#[test]
fn the_groups_page_by_a_cursor() {
    let mut host = expenses();
    let request = aggregate(vec![by("category")], Vec::new());
    let first = host.ok(&paged(request.clone(), 1, None));
    assert_eq!(
        groups(&first),
        [json!([{"category": "food"}, {"count": 2}])]
    );
    let cursor = first["next"].as_str().expect("a cursor").to_owned();
    let second = host.ok(&paged(request.clone(), 1, Some(&cursor)));
    assert_eq!(
        groups(&second),
        [json!([{"category": "travel"}, {"count": 2}])]
    );
    let cursor = second["next"].as_str().expect("a cursor").to_owned();
    let third = host.ok(&paged(request.clone(), 1, Some(&cursor)));
    assert_eq!(groups(&third), [json!([{"category": null}, {"count": 1}])]);
    assert_eq!(third["next"], Value::Null);
    // A page that ends with the last group has no next.
    let rest = host.ok(&paged(request.clone(), 2, Some("[\"food\"]")));
    assert_eq!(rest["groups"].as_array().map(Vec::len), Some(2));
    assert_eq!(rest["next"], Value::Null);
    for (cursor, limit) in [("nonsense", 1), ("[1]", 1), ("[\"a\", \"b\"]", 1)] {
        let refusal = host.refused(&paged(request.clone(), limit, Some(cursor)));
        assert_eq!(
            refusal.message,
            "aggregate of Expense: the cursor is not one this grouping returned"
        );
    }
    for limit in [0, 1001] {
        let refusal = host.refused(&paged(request.clone(), limit, None));
        assert_eq!(
            refusal.message,
            "aggregate of Expense: limit must be 1 to 1000"
        );
    }
}

#[test]
fn a_grouping_is_held_to_the_types_fields() {
    let mut host = expenses();
    let count = Vec::new;
    for (request, message) in [
        (
            aggregate(vec![by("status"), by("category"), by("projectId"), by("units")], count()),
            "groupBy names 4 fields, and a grouping takes at most 3",
        ),
        (
            aggregate(vec![by("category"), by("category")], count()),
            "groupBy names category twice",
        ),
        (
            aggregate(vec![by("color")], count()),
            "Expense has no field color a grouping takes",
        ),
        // A field a behavior computes at a read is no key and no measure.
        (
            aggregate(vec![by("timersDeadlines")], count()),
            "Expense has no field timersDeadlines a grouping takes",
        ),
        (
            aggregate(Vec::new(), vec![measure("n", Op::Count, Some("timersDeadlines"))]),
            "measure n: Expense has no field timersDeadlines a measure takes",
        ),
        (
            aggregate(vec![by("meta")], count()),
            "meta holds values no grouping keys by",
        ),
        (
            aggregate(vec![bucketed("category", Bucket::Month)], count()),
            "category is no date-time and no date, and a bucket takes one",
        ),
        (
            aggregate(Vec::new(), vec![measure("total", Op::Sum, Some("category"))]),
            "measure total: sum takes a number, which category is not",
        ),
        (
            aggregate(Vec::new(), vec![measure("least", Op::Min, Some("meta"))]),
            "measure least: min takes a number, a date-time, a date or text, which meta is not",
        ),
        (
            aggregate(Vec::new(), vec![measure("mean", Op::Avg, None)]),
            "measure mean: avg takes a field",
        ),
        (
            aggregate(
                Vec::new(),
                vec![measure("n", Op::Count, None), measure("n", Op::Sum, Some("amount"))],
            ),
            "two measures are named n",
        ),
        (
            aggregate(Vec::new(), vec![measure("a b", Op::Count, None)]),
            "a measure's name is a letter or _ and then letters, digits and _, at most 64, not \"a b\"",
        ),
        (
            in_zone(aggregate(Vec::new(), count()), "Mars/Olympus"),
            "timeZone: \"Mars/Olympus\" is not a time zone of the IANA database the core bundles",
        ),
        (
            aggregate(
                Vec::new(),
                (0..17).map(|n| measure(&format!("m{n}"), Op::Count, None)).collect(),
            ),
            "it asks for 17 measures, and a request takes at most 16",
        ),
    ] {
        let refusal = host.refused(&request);
        assert_eq!(refusal.code, Code::InvalidArgument, "{request:?}");
        assert_eq!(refusal.message, format!("aggregate of Expense: {message}"));
    }
    // The filter is a list's, refused as a list refuses it.
    let refusal = host.refused(&filtered(
        aggregate(Vec::new(), count()),
        json!({"color": {"eq": "red"}}),
    ));
    assert_eq!(
        refusal.message,
        "filter of Expense: Expense has no field color a filter takes"
    );
    // A type with no published version.
    let refusal = host.refused(&Request::Aggregate {
        type_name: "Ghost".into(),
        filter: Value::Null,
        group_by: Vec::new(),
        measures: Vec::new(),
        time_zone: None,
        limit: None,
        cursor: None,
    });
    assert_eq!(refusal.code, Code::NotFound);
}

#[test]
fn it_reads_as_its_caller_and_the_route_and_the_tool_make_it() {
    let core = superschematic_rules_behaviors::core();
    let declarations = Declarations::ported();
    let mut store = MemoryStore::new();
    let policy = Policy::from_json(&json!({"rules": [
        {"action": ["define", "publish"], "require": "schemas"},
        {"action": "read", "require": "{schema}.read"},
        {"action": "write", "require": "{schema}.write"}
    ]}))
    .expect("the policy reads");
    let handler = Handler::new(&core, &declarations).with_policy(&policy);
    let mut n = 0u128;
    let mut as_ = |store: &mut MemoryStore, caller: &Caller, request: &Request| {
        n += 1;
        let context = Context::new(
            caller.clone(),
            1_000_000,
            format!("r{n}"),
            n << 64 | 0x4000 << 64,
        );
        serve(&handler, store, request, &context)
    };
    let owner = Caller::new(
        "owner",
        [
            "schemas",
            "Project.read",
            "Project.write",
            "Expense.read",
            "Expense.write",
        ],
    );
    for document in [project_doc(), expense_doc()] {
        let type_name = document["name"].as_str().expect("a name").to_owned();
        as_(&mut store, &owner, &Request::Define { document }).expect("defined");
        let publish = Request::Publish {
            type_name,
            discard: false,
            renames: Vec::new(),
        };
        as_(&mut store, &owner, &publish).expect("published");
    }
    let create = Request::Create {
        type_name: "Expense".into(),
        data: object(json!({"id": "e1", "title": "a", "amount": 4})),
        params: object(json!({})),
    };
    as_(&mut store, &owner, &create).expect("created");
    let totals = aggregate(Vec::new(), vec![measure("total", Op::Sum, Some("amount"))]);
    assert_eq!(
        as_(&mut store, &owner, &totals).expect("totals")["groups"][0]["measures"]["total"],
        4
    );
    // A caller who may not read the type's rows reads no total of them.
    let writer = Caller::new("writer", ["Expense.write"]);
    let refusal = as_(&mut store, &writer, &totals).unwrap_err();
    assert_eq!(refusal.code, Code::Forbidden);

    // The tool is offered with the type's other reads, and a call of it
    // makes the request.
    let offered = |store: &mut MemoryStore, caller: &Caller| {
        let context = Context::new(caller.clone(), 1_000_000, "tools", 9 << 64 | 0x4000 << 64);
        let listed = serve(&handler, store, &Request::Tools, &context).expect("tools");
        listed
            .as_array()
            .expect("a list")
            .iter()
            .find(|entry| entry["tool"]["name"] == "expense_aggregate")
            .cloned()
    };
    assert!(offered(&mut store, &writer).is_none());
    let tool = offered(&mut store, &owner).expect("a reader is offered the aggregate");
    let arguments = object(json!({
        "filter": {"amount": {"gt": 1}},
        "groupBy": [{"field": "category"}, {"field": "paidAt", "bucket": "week"}],
        "measures": [{"name": "total", "op": "sum", "field": "amount"}, {"name": "n", "op": "count"}],
        "timeZone": "Europe/Berlin",
        "limit": 10
    }));
    let made = tools::request_of(&tool["call"], &arguments).expect("a request");
    let expected = Request::Aggregate {
        type_name: "Expense".into(),
        filter: json!({"amount": {"gt": 1}}),
        group_by: vec![by("category"), bucketed("paidAt", Bucket::Week)],
        measures: vec![
            measure("total", Op::Sum, Some("amount")),
            measure("n", Op::Count, None),
        ],
        time_zone: Some("Europe/Berlin".into()),
        limit: Some(10),
        cursor: None,
    };
    assert_eq!(made, expected);
    // The request reads back from its JSON, as a host hands it over.
    let text = serde_json::to_value(&expected).expect("JSON");
    assert_eq!(
        text,
        json!({"kind": "aggregate", "type": "Expense", "filter": {"amount": {"gt": 1}},
            "groupBy": [{"field": "category"}, {"field": "paidAt", "bucket": "week"}],
            "measures": [{"name": "total", "op": "sum", "field": "amount"}, {"name": "n", "op": "count"}],
            "timeZone": "Europe/Berlin", "limit": 10, "cursor": null})
    );
    assert_eq!(
        serde_json::from_value::<Request>(text).expect("a request"),
        expected
    );

    // The route reads the same from a query string.
    let get = |query: &str| {
        route(
            &HttpRequest {
                method: "GET".into(),
                path: "/namespaces/east/schemas/Expense/aggregate".into(),
                query: query.into(),
                headers: Vec::new(),
                body: None,
            },
            "q1",
        )
    };
    let Routed::Handle {
        namespace, request, ..
    } = get("groupBy=category,paidAt:week&measures=total:sum:amount,n:count&timeZone=Europe%2FBerlin&limit=10&filter[amount][gt]=1")
    else {
        panic!("an aggregate routes to the handler");
    };
    assert_eq!(namespace, "east");
    let Request::Aggregate {
        group_by,
        measures,
        time_zone,
        limit,
        filter,
        ..
    } = *request
    else {
        panic!("an aggregate");
    };
    assert_eq!(
        group_by,
        vec![by("category"), bucketed("paidAt", Bucket::Week)]
    );
    assert_eq!(
        measures,
        vec![
            measure("total", Op::Sum, Some("amount")),
            measure("n", Op::Count, None)
        ]
    );
    assert_eq!(
        (time_zone.as_deref(), limit),
        (Some("Europe/Berlin"), Some(10))
    );
    assert_eq!(filter, json!({"$query": [["amount", "gt", "1"]]}));
    for (query, detail) in [
        (
            "groupBy=paidAt:year",
            "Invalid query parameter groupBy: paidAt:year names no bucket (day, week, month)",
        ),
        (
            "measures=total:add:amount",
            "Invalid query parameter measures: total:add:amount is not name:op or name:op:field, op being count, sum, min, max or avg",
        ),
        ("order=asc", "Unknown query parameter order"),
    ] {
        let Routed::Answer(response) = get(query) else {
            panic!("{query} is refused");
        };
        assert_eq!(response.status, 400);
        let body: Value = serde_json::from_slice(&response.body).expect("a problem");
        assert_eq!(body["detail"], detail);
    }
}
