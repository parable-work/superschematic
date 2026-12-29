//! Integration and cross-language parity tests for the Cranelift JIT
//! field dispatcher and zero-DOM validator.

use std::collections::BTreeMap;
use std::sync::Arc;
use std::thread;

use serde_json::{json, Value};
use superschematic_dataplane_jit::{
    CompileOptions, DataplaneEngine, FieldDef, SchemaDocument, TypeDef, TypePlan, TypeRef,
    UnknownFields,
};

#[test]
fn compiled_dispatcher_handles_wide_schemas_over_64_fields() {
    let mut fields = Vec::new();
    for i in 0..90 {
        fields.push(FieldDef {
            name: format!("field_{i:02}_col"),
            type_ref: TypeRef {
                name: "integer".to_owned(),
                ..TypeRef::default()
            },
            required: i == 0 || i == 63 || i == 64 || i == 89,
            validate_min: Some(0.0),
            ..FieldDef::default()
        });
    }
    let mut types = BTreeMap::new();
    types.insert(
        "WideAudit".to_owned(),
        TypeDef {
            name: "WideAudit".to_owned(),
            fields,
            strict_json: true,
            ..TypeDef::default()
        },
    );
    let doc = SchemaDocument {
        name: "wide-test".to_owned(),
        kind: "DB".to_owned(),
        types,
        ..SchemaDocument::default()
    };
    let plan = TypePlan::from_ir_schema(&doc, "WideAudit").unwrap();
    let engine = DataplaneEngine::with_options(CompileOptions {
        opt_level: "speed",
        verify_ir: true,
        capture_clif: true,
    });
    let compiled = engine.compile_type_plan(plan).unwrap();

    // Confirm real Cranelift CLIF IR was emitted and verified.
    let clif = compiled.clif_ir();
    assert!(clif.contains("ss_dispatch_wideaudit"));
    assert!(clif.contains("ss_decode_row_wideaudit"));
    assert!(clif.contains("br_table"));
    assert!(clif.contains("bnot"));

    for i in 0..90 {
        let key = format!("field_{i:02}_col");
        assert_eq!(compiled.dispatch_field(key.as_bytes()), Some(i));
    }
    assert_eq!(compiled.dispatch_field(b"unknown_col"), None);
    assert_eq!(compiled.dispatch_field(b""), None);

    // Multi-word required-field bitmask check: bits 0, 63, 64, 89.
    let valid_row =
        br#"{"field_00_col": 1, "field_63_col": 2, "field_64_col": 3, "field_89_col": 4}"#;
    let errs = compiled
        .validate_json_bytes(valid_row, UnknownFields::Refuse)
        .unwrap();
    assert!(errs.is_empty(), "unexpected errors: {errs}");

    // Missing bit 64 & 89 (second u64 word) + negative value (inline CLIF min check) + unknown field.
    let bad_row = br#"{"field_00_col": -5, "field_63_col": 2, "extra": true}"#;
    let errs = compiled
        .validate_json_bytes(bad_row, UnknownFields::Refuse)
        .unwrap();
    let flat = errs.flatten();
    assert_eq!(
        flat.get("field_00_col").map(|v| v[0].validator.as_str()),
        Some("min")
    );
    assert_eq!(
        flat.get("field_64_col").map(|v| v[0].validator.as_str()),
        Some("required")
    );
    assert_eq!(
        flat.get("field_89_col").map(|v| v[0].validator.as_str()),
        Some("required")
    );
    assert_eq!(
        flat.get("extra").map(|v| v[0].validator.as_str()),
        Some("unknown")
    );
}

#[test]
fn the_part_of_an_enum_is_judged_and_tells_two_plans_apart() {
    let schema = |part: Value| {
        let mut field = json!({"name": "channel", "typeRef": {"name": "Channel"}});
        if !part.is_null() {
            field["validateIn"] = part;
        }
        json!({
            "name": "notices",
            "kind": "General",
            "enums": {"Channel": {"name": "Channel", "values": [
                {"name": "Email", "serializedAs": "email"}, {"name": "Push", "serializedAs": "push"}, {"name": "Sms", "serializedAs": "sms"}]}},
            "types": {"Notice": {"name": "Notice", "fields": [field]}}
        })
        .to_string()
    };
    let engine = DataplaneEngine::new();
    let whole = engine
        .compile_ir_json(&schema(Value::Null), "Notice")
        .unwrap();
    let part = engine
        .compile_ir_json(&schema(json!(["email", "push"])), "Notice")
        .unwrap();
    assert_eq!(
        engine.cached_types(),
        2,
        "the part is in the plan's content hash"
    );
    let refused = |compiled: &superschematic_dataplane_jit::CompiledType, channel: &str| {
        let row = json!({ "channel": channel }).to_string();
        let errors = compiled
            .validate_json_bytes(row.as_bytes(), UnknownFields::Refuse)
            .unwrap();
        errors.flatten().get("channel").map(|found| {
            (
                found[0].validator.as_str().to_owned(),
                found[0].message.clone(),
            )
        })
    };
    assert_eq!(refused(&whole, "sms"), None);
    assert_eq!(refused(&part, "push"), None);
    assert_eq!(
        refused(&part, "sms"),
        Some(("in".to_owned(), "must be one of: email, push".to_owned()))
    );
    assert_eq!(
        refused(&part, "fax").map(|(validator, _)| validator),
        Some("enum".to_owned())
    );
}

#[test]
fn concurrent_execution_and_cache_lifecycle() {
    let schema_json = json!({
        "name": "events",
        "kind": "General",
        "types": {
            "Event": {
                "name": "Event",
                "strictJSON": false,
                "fields": [
                    {"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": true},
                    {"name": "email", "typeRef": {"name": "Contact.Email"}, "required": true},
                    {"name": "ip", "typeRef": {"name": "Network.IpAddress"}},
                    {"name": "score", "typeRef": {"name": "number"}, "validateMin": 0, "validateMax": 100},
                    {"name": "active", "typeRef": {"name": "boolean"}, "required": true},
                    {"name": "ts", "typeRef": {"name": "Temporal.DateTime"}, "temporalFormat": "unix_millis"}
                ]
            }
        }
    })
    .to_string();

    let engine = DataplaneEngine::new();
    let c1 = engine.compile_ir_json(&schema_json, "Event").unwrap();
    let c2 = engine.compile_ir_json(&schema_json, "Event").unwrap();
    assert!(Arc::ptr_eq(&c1, &c2), "same schema hash must hit JIT cache");
    assert_eq!(engine.cached_types(), 1);

    let handles: Vec<_> = (0..8)
        .map(|tid| {
            let compiled = Arc::clone(&c1);
            thread::spawn(move || {
                for i in 0..200 {
                    let row = format!(
                        r#"{{"id":"550e8400-e29b-41d4-a716-446655440000","email":"u{tid}_{i}@example.com","ip":"10.0.0.1","score":{},"active":true,"ts":1733140000000}}"#,
                        i % 101
                    );
                    let errs = compiled
                        .validate_json_bytes(row.as_bytes(), UnknownFields::Allow)
                        .unwrap();
                    assert!(errs.is_empty(), "row failed: {errs}");
                }
            })
        })
        .collect();
    for h in handles {
        h.join().unwrap();
    }

    // Drop cache entries and compiled handles cleanly (exercises JITModule::free_memory).
    engine.clear_cache();
    assert_eq!(engine.cached_types(), 0);
    drop(c1);
    drop(c2);
}

#[test]
fn parity_against_superschematic_validation_corpus() {
    let corpus_raw = include_str!("../../../schema/testdata/validation_parity.json");
    let corpus: Value = serde_json::from_str(corpus_raw).unwrap();
    let schema_val = &corpus["schema"];
    let doc: SchemaDocument = serde_json::from_value(schema_val.clone()).unwrap();

    let engine = DataplaneEngine::with_options(CompileOptions {
        opt_level: "speed",
        verify_ir: true,
        capture_clif: false,
    });

    // Compile every non-union parity type from the official corpus.
    let target_types = [
        "ParityMatrix",
        "ListMatrix",
        "PatternMatrix",
        "ScalarRuleMatrix",
        "DigitMatrix",
        "JsonMatrix",
        "ParityToned",
    ];
    let mut compiled = BTreeMap::new();
    for ty in target_types {
        let plan = TypePlan::from_ir_schema(&doc, ty).unwrap();
        compiled.insert(ty, engine.compile_type_plan(plan).unwrap());
    }

    // A plan judges each field alone, so it takes no rule over several.
    let refused = TypePlan::from_ir_schema(&doc, "CheckMatrix").unwrap_err();
    assert!(
        refused
            .to_string()
            .contains("\"CheckMatrix\" declares @check window"),
        "{refused}"
    );

    let mut checked = 0_usize;
    let mut failures = Vec::new();
    for vec in corpus["vectors"].as_array().unwrap() {
        let ty = vec["type"].as_str().unwrap();
        let Some(jit) = compiled.get(ty) else {
            continue;
        };
        // Skip vectors whose expected error comes exclusively from custom
        // superscalar Rust core plugins (e.g., Temporal.Duration / custom core
        // validators) that are marked in the corpus's `core` list.
        if vec
            .get("core")
            .and_then(Value::as_array)
            .is_some_and(|a| !a.is_empty())
        {
            continue;
        }
        let name = vec["name"].as_str().unwrap();
        let payload_bytes = serde_json::to_vec(&vec["payload"]).unwrap();
        let want_map: BTreeMap<String, Vec<String>> = vec["want"]
            .as_object()
            .unwrap()
            .iter()
            .map(|(k, v)| {
                let mut list: Vec<String> = v
                    .as_array()
                    .unwrap()
                    .iter()
                    .map(|x| x.as_str().unwrap().to_owned())
                    .collect();
                list.sort();
                (k.clone(), list)
            })
            .collect();

        let got_errors = jit
            .validate_json_bytes(&payload_bytes, UnknownFields::Allow)
            .unwrap();
        let got_map: BTreeMap<String, Vec<String>> = got_errors
            .flatten()
            .into_iter()
            .map(|(k, errs)| {
                let mut list: Vec<String> = errs.into_iter().map(|e| e.validator).collect();
                list.sort();
                (k, list)
            })
            .collect();

        checked += 1;
        if got_map != want_map {
            failures.push(format!("{ty}::{name}: got {got_map:?}, want {want_map:?}"));
        }
    }

    assert!(
        checked >= 90,
        "expected >= 90 parity vectors, checked {checked}"
    );
    assert!(
        failures.is_empty(),
        "parity mismatches ({} of {checked}):\n{}",
        failures.len(),
        failures.join("\n")
    );
}
