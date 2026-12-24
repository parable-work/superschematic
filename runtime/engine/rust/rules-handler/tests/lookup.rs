//! Development-mode integration tests for a lookup (#1315): one row read
//! by a unique key's values, as a get answers it. The key names exactly
//! the fields of one unique key: a field marked `unique`, the fields of a
//! unique index, or the type's key. A key that names none, a secret field,
//! a partial index and a value of another kind are refused, each named; no
//! row is `not_found`; and the request reads as its caller.

mod common;

use common::{object, Host};
use serde_json::{json, Value};
use superschematic_rules::{Caller, Code};
use superschematic_rules_handler::http::{route, Answer, HttpRequest, Routed};
use superschematic_rules_handler::{
    serve, tools, Context, Declarations, Handler, MemoryStore, Policy, Request,
};

fn model_doc() -> Value {
    json!({"name": "Model",
    "behaviors": [
        {"name": "Workflow", "field": "status", "config": {"states": ["draft", "live"], "transitions": [{"from": "draft", "to": "live"}]}}
    ],
    "fields": [
        {"name": "id", "typeRef": {"name": "string"}, "key": true},
        {"name": "slug", "typeRef": {"name": "string"}, "required": true, "unique": true},
        {"name": "rank", "typeRef": {"name": "Generic.Int64"}, "unique": true},
        {"name": "ref", "typeRef": {"name": "Identity.UUID"}, "unique": true},
        {"name": "source", "typeRef": {"name": "string"}},
        {"name": "externalId", "typeRef": {"name": "number"}},
        {"name": "alias", "typeRef": {"name": "string"}},
        {"name": "retired", "typeRef": {"name": "boolean"}},
        {"name": "token", "typeRef": {"name": "string"}, "unique": true, "secret": true},
        {"name": "day", "typeRef": {"name": "Temporal.Date"}, "unique": true},
        {"name": "meta", "typeRef": {"name": "Generic.JSON"}, "unique": true},
        {"name": "title", "typeRef": {"name": "string"}}
    ],
    "indexes": [
        {"keys": ["source", "externalId"], "unique": true},
        {"keys": ["alias"], "unique": true, "where": "retired IS NOT TRUE"}
    ]})
}

/// A type whose one unique key is its own: a lookup reads by it and no
/// tool is listed, since a get does.
fn plain_doc() -> Value {
    json!({"name": "Plain", "fields": [
        {"name": "title", "typeRef": {"name": "string"}}
    ]})
}

const REF: &str = "0190a6e2-3c4b-7d5e-8f60-112233445566";

fn models() -> Host {
    let mut host = Host::new();
    host.publish(model_doc());
    host.publish(plain_doc());
    for row in [
        json!({"id": "m1", "slug": "openai/gpt-5", "rank": 1, "ref": REF, "source": "crm", "externalId": 42, "title": "one"}),
        json!({"id": "m2", "slug": "acme/small", "rank": 2, "source": "crm", "externalId": 43, "title": "two"}),
        json!({"id": "m3", "slug": "acme/large", "source": "erp", "externalId": 42, "title": "three"}),
    ] {
        host.create("Model", row).expect("a model");
    }
    host
}

fn lookup(type_name: &str, key: Value) -> Request {
    Request::Lookup {
        type_name: type_name.into(),
        key: object(key),
    }
}

#[test]
fn a_lookup_answers_the_row_a_unique_keys_values_name_as_a_get_does() {
    let mut host = models();
    let got = host.get("Model", "m1").expect("a get");
    // A unique field, whose value holds a slash.
    assert_eq!(
        host.ok(&lookup("Model", json!({"slug": "openai/gpt-5"}))),
        got
    );
    assert_eq!(got["status"], "draft", "a behavior's fields are read too");
    assert_eq!(got["_version"], 1);
    // A whole number, written either way.
    assert_eq!(host.ok(&lookup("Model", json!({"rank": 2})))["id"], "m2");
    assert_eq!(host.ok(&lookup("Model", json!({"rank": 2.0})))["id"], "m2");
    // A UUID, in either of its forms, as a list's eq compares one.
    assert_eq!(host.ok(&lookup("Model", json!({"ref": REF})))["id"], "m1");
    let listed = host.ok(&Request::List {
        type_name: "Model".into(),
        filter: json!({"ref": {"eq": REF.to_uppercase()}}),
        sort: Vec::new(),
        limit: None,
        cursor: None,
        deleted: false,
    });
    assert_eq!(listed["items"][0]["id"], "m1");
    assert_eq!(
        host.ok(&lookup("Model", json!({"ref": REF.to_uppercase()})))["id"],
        "m1"
    );
    // A unique index over two fields, its fields in any order.
    assert_eq!(
        host.ok(&lookup("Model", json!({"externalId": 42, "source": "erp"})))["id"],
        "m3"
    );
    assert_eq!(
        host.ok(&lookup("Model", json!({"source": "crm", "externalId": 42})))["id"],
        "m1"
    );
    // The type's own key, which a get reads by.
    assert_eq!(host.ok(&lookup("Model", json!({"id": "m2"}))), {
        host.get("Model", "m2").expect("a get")
    });

    // An update moves what a key names; a delete leaves it naming no row.
    host.update("Model", "m2", json!({"slug": "acme/medium"}))
        .expect("an update");
    assert_eq!(
        host.ok(&lookup("Model", json!({"slug": "acme/medium"})))["id"],
        "m2"
    );
    for key in [
        json!({"slug": "acme/small"}),
        json!({"slug": "OPENAI/GPT-5"}),
        json!({"rank": 9}),
        json!({"source": "erp", "externalId": 43}),
        json!({"id": "m9"}),
        json!({"ref": "0190a6e2-3c4b-7d5e-8f60-000000000000"}),
    ] {
        let refusal = host.refused(&lookup("Model", key.clone()));
        assert_eq!(refusal.code, Code::NotFound, "{key}");
        assert_eq!(refusal.status, 404, "{key}");
    }
    assert_eq!(
        host.refused(&lookup("Model", json!({"source": "erp", "externalId": 43})))
            .message,
        "no Model holds source \"erp\" and externalId 43"
    );
    host.ok(&Request::Delete {
        type_name: "Model".into(),
        id: "m3".into(),
        preconditions: object(json!({})),
        expected_version: None,
    });
    assert_eq!(
        host.refused(&lookup("Model", json!({"slug": "acme/large"})))
            .code,
        Code::NotFound
    );

    // A type with no unique key beside its own is read by that.
    let plain = host
        .create("Plain", json!({"title": "p"}))
        .expect("a plain row");
    let id = plain["id"].as_str().expect("an id").to_owned();
    assert_eq!(host.ok(&lookup("Plain", json!({"id": id}))), plain);
}

#[test]
fn a_lookup_refuses_a_key_that_names_no_unique_key_each_by_name() {
    let mut host = models();
    for (key, says) in [
        (
            json!({"title": "one"}),
            "lookup of Model: a key names the fields of one unique key of Model (id; slug; rank; ref; day; meta; source and externalId), not title",
        ),
        (
            json!({}),
            "lookup of Model: a key names the fields of one unique key of Model (id; slug; rank; ref; day; meta; source and externalId), not none",
        ),
        (
            json!({"source": "crm"}),
            "lookup of Model: a key names the fields of one unique key of Model (id; slug; rank; ref; day; meta; source and externalId), not source",
        ),
        (
            json!({"slug": "a", "rank": 1}),
            "lookup of Model: a key names the fields of one unique key of Model (id; slug; rank; ref; day; meta; source and externalId), not slug, rank",
        ),
        (
            json!({"nope": 1}),
            "lookup of Model: a key names the fields of one unique key of Model (id; slug; rank; ref; day; meta; source and externalId), not nope",
        ),
        // A secret is read by no request, whatever index holds it.
        (
            json!({"token": "t"}),
            "lookup of Model: token is secret, and a lookup reads a row by no secret",
        ),
        // A partial index's values may be held by rows it leaves out.
        (
            json!({"alias": "a"}),
            "lookup of Model: the unique index on alias holds only the rows its where keeps, so its values name no one row; a key names the fields of one unique key of Model (id; slug; rank; ref; day; meta; source and externalId)",
        ),
        // A value a write of its field would refuse.
        (
            json!({"slug": 42}),
            "lookup of Model: slug must be a string",
        ),
        (
            json!({"slug": null}),
            "lookup of Model: slug must be a string",
        ),
        (
            json!({"slug": ["a"]}),
            "lookup of Model: slug must be a string",
        ),
        (
            json!({"rank": "1"}),
            "lookup of Model: rank must be a whole number",
        ),
        (
            json!({"rank": 1.5}),
            "lookup of Model: rank must be a whole number",
        ),
        (
            json!({"ref": "not-a-uuid"}),
            "lookup of Model: ref must be a UUID, hyphenated or in its base62 form",
        ),
        (
            json!({"source": "crm", "externalId": "42"}),
            "lookup of Model: externalId must be a number",
        ),
        (
            json!({"day": "March"}),
            "lookup of Model: day must be a date, YYYY-MM-DD",
        ),
        (
            json!({"meta": {"a": 1}}),
            "lookup of Model: meta holds JSON, and a lookup reads a row by no JSON value",
        ),
        (
            json!({"id": 7}),
            "lookup of Model: id must be a string",
        ),
    ] {
        let refusal = host.refused(&lookup("Model", key.clone()));
        assert_eq!(refusal.code, Code::InvalidArgument, "{key}");
        assert_eq!(refusal.message, says, "{key}");
    }
    let refusal = host.refused(&lookup("Ghost", json!({"id": "x"})));
    assert_eq!(refusal.code, Code::NotFound);
    assert_eq!(refusal.message, "type Ghost has no published version");
}

#[test]
fn a_lookup_reads_as_its_caller_by_the_route_and_by_the_tool() {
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
            "Model.read",
            "Model.write",
            "Plain.read",
            "Plain.write",
        ],
    );
    for document in [model_doc(), plain_doc()] {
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
        type_name: "Model".into(),
        data: object(json!({"id": "m1", "slug": "a/b", "title": "one"})),
        params: object(json!({})),
    };
    as_(&mut store, &owner, &create).expect("created");
    let by_slug = lookup("Model", json!({"slug": "a/b"}));
    let get = Request::Get {
        type_name: "Model".into(),
        id: "m1".into(),
    };
    assert_eq!(
        as_(&mut store, &owner, &by_slug).expect("a lookup"),
        as_(&mut store, &owner, &get).expect("a get")
    );
    // The policy is asked what it is asked of a get: a caller who may not
    // read the type is refused both alike, whether or not a row holds the
    // key.
    let writer = Caller::new("writer", ["Model.write"]);
    let refused_get = as_(&mut store, &writer, &get).unwrap_err();
    for key in [json!({"slug": "a/b"}), json!({"slug": "none"})] {
        let refusal = as_(&mut store, &writer, &lookup("Model", key)).unwrap_err();
        assert_eq!(refusal.code, Code::Forbidden);
        assert_eq!(refusal.message, refused_get.message);
    }

    // The tool is listed for a reader of a type with a unique key beside
    // its own, and a call of it makes the request.
    let offered = |store: &mut MemoryStore, caller: &Caller, name: &str| {
        let context = Context::new(caller.clone(), 1_000_000, "tools", 9 << 64 | 0x4000 << 64);
        let listed = serve(&handler, store, &Request::Tools, &context).expect("tools");
        listed
            .as_array()
            .expect("a list")
            .iter()
            .find(|entry| entry["tool"]["name"] == name)
            .cloned()
    };
    assert!(offered(&mut store, &writer, "model_lookup").is_none());
    assert!(offered(&mut store, &owner, "plain_lookup").is_none());
    assert!(offered(&mut store, &owner, "plain_get").is_some());
    let tool = offered(&mut store, &owner, "model_lookup").expect("a reader is offered the lookup");
    assert_eq!(tool["tool"]["annotations"]["readOnlyHint"], true);
    let made = tools::request_of(&tool["call"], &object(json!({"key": {"slug": "a/b"}})))
        .expect("a request");
    assert_eq!(made, by_slug);
    assert_eq!(
        tools::request_of(&tool["call"], &object(json!({"key": "a/b"})))
            .unwrap_err()
            .message,
        "key is an object of one unique key's values"
    );
    // The request reads back from its JSON, as a host hands it over.
    let text = serde_json::to_value(&by_slug).expect("JSON");
    assert_eq!(
        text,
        json!({"kind": "lookup", "type": "Model", "key": {"slug": "a/b"}})
    );
    assert_eq!(
        serde_json::from_value::<Request>(text).expect("a request"),
        by_slug
    );

    // The route reads the key from the query string, as JSON.
    let routed = |query: &str| {
        route(
            &HttpRequest {
                method: "GET".into(),
                path: "/namespaces/east/schemas/Model/lookup".into(),
                query: query.into(),
                headers: Vec::new(),
                body: None,
            },
            "q1",
        )
    };
    let Routed::Handle {
        namespace,
        request,
        answer,
    } = routed("key=%7B%22source%22%3A%22crm%22%2C%22externalId%22%3A42%7D")
    else {
        panic!("a lookup routes to the handler");
    };
    assert_eq!(namespace, "east");
    assert_eq!(answer, Answer::Row, "a row, with its entity tag");
    assert_eq!(
        *request,
        lookup("Model", json!({"source": "crm", "externalId": 42}))
    );
    for (query, detail) in [
        (
            "",
            "A lookup needs the query parameter key: a JSON object of one unique key's values",
        ),
        ("key=a%2Fb", "Invalid query parameter key: a JSON object"),
        ("key=%5B1%5D", "Invalid query parameter key: a JSON object"),
        ("key=%7B%7D&slug=a", "Unknown query parameter slug"),
    ] {
        let Routed::Answer(response) = routed(query) else {
            panic!("{query} is refused");
        };
        assert_eq!(response.status, 400);
        let body: Value = serde_json::from_slice(&response.body).expect("a problem");
        assert_eq!(body["detail"], detail);
    }
}
