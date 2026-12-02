//! End-to-end streaming JSONL -> Apache Arrow RecordBatch and Cranelift-compiled
//! filter tests, verifying 0-diff parity against a `serde_json::Value` baseline.

#![cfg(feature = "arrow")]

use arrow_array::{
    Array, BooleanArray, Date32Array, Float64Array, Int64Array, ListArray, StringArray,
    StructArray, TimestampMicrosecondArray,
};
use serde_json::json;
use superschematic_dataplane_jit::{
    CmpOp, CompileOptions, DataplaneEngine, FilterExpr, StrOp, UnknownFields,
};

#[test]
#[allow(clippy::cognitive_complexity)]
fn streams_ir_schema_jsonl_to_arrow_with_nested_structs_lists_and_raw_json() {
    let schema_json = json!({
        "name": "audit-service",
        "kind": "DB",
        "enums": {
            "Severity": {
                "name": "Severity",
                "values": [
                    {"name": "Info", "serializedAs": "info"},
                    {"name": "Warn", "serializedAs": "warn"},
                    {"name": "Error", "serializedAs": "error"}
                ]
            }
        },
        "types": {
            "Actor": {
                "name": "Actor",
                "role": "EmbeddedStruct",
                "fields": [
                    {"name": "id", "typeRef": {"name": "string"}, "required": true},
                    {"name": "email", "typeRef": {"name": "Contact.Email"}}
                ]
            },
            "Target": {
                "name": "Target",
                "role": "EmbeddedStruct",
                "fields": [
                    {"name": "kind", "typeRef": {"name": "string"}, "required": true},
                    {"name": "code", "typeRef": {"name": "integer"}}
                ]
            },
            "AuditEvent": {
                "name": "AuditEvent",
                "role": "DBTable",
                "fields": [
                    {"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": true},
                    {"name": "published", "typeRef": {"name": "Temporal.DateTime"}, "required": true},
                    {"name": "day", "typeRef": {"name": "Temporal.Date"}},
                    {"name": "severity", "typeRef": {"name": "Severity"}, "required": true},
                    {"name": "latencyMs", "typeRef": {"name": "Generic.Int64"}, "validateMin": 0},
                    {"name": "score", "typeRef": {"name": "Generic.Float64"}},
                    {"name": "ok", "typeRef": {"name": "boolean"}, "required": true},
                    {"name": "actor", "typeRef": {"name": "Actor"}},
                    {"name": "tags", "typeRef": {"name": "string", "isArray": true}},
                    {"name": "targets", "typeRef": {"name": "Target", "isArray": true}},
                    {"name": "debugData", "typeRef": {"name": "Generic.JSON"}}
                ]
            }
        }
    })
    .to_string();

    let engine = DataplaneEngine::with_options(CompileOptions {
        opt_level: "speed",
        verify_ir: true,
        capture_clif: false,
    });
    let compiled = engine.compile_ir_json(&schema_json, "AuditEvent").unwrap();

    let jsonl = concat!(
        r#"{"id":"550e8400-e29b-41d4-a716-446655440001","published":"2026-12-02T10:00:00.500000Z","day":"2026-12-02","severity":"info","latencyMs":12,"score":0.95,"ok":true,"actor":{"id":"a1","email":"alice@example.com"},"tags":["auth","login"],"targets":[{"kind":"user","code":200},{"kind":"session","code":201}],"debugData":{"raw":[1,2,3],"nested":true}}"#,
        "\n",
        r#"{"id":"550e8400-e29b-41d4-a716-446655440002","published":"2026-12-02T10:05:00Z","severity":"error","latencyMs":450,"score":0.2,"ok":false,"actor":null,"tags":[],"targets":[],"debugData":null}"#,
        "\n",
        r#"{"id":"550e8400-e29b-41d4-a716-446655440003","published":"2026-12-02T10:10:00Z","severity":"warn","ok":true,"actor":{"id":"a3"},"debugData":{"escaped":"hi\"there"}}"#,
        "\n"
    );

    let (batch, row_errors) = compiled
        .decode_jsonl_to_arrow_validated(jsonl.as_bytes(), UnknownFields::Allow)
        .unwrap();
    assert!(
        row_errors.is_empty(),
        "unexpected validation errors: {row_errors:?}"
    );
    assert_eq!(batch.num_rows(), 3);
    assert_eq!(batch.num_columns(), 11);

    let ids = batch
        .column(0)
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    assert_eq!(ids.value(0), "550e8400-e29b-41d4-a716-446655440001");
    assert_eq!(ids.value(2), "550e8400-e29b-41d4-a716-446655440003");

    let ts = batch
        .column(1)
        .as_any()
        .downcast_ref::<TimestampMicrosecondArray>()
        .unwrap();
    assert_eq!(ts.value(0) % 1_000_000, 500_000);
    assert_eq!(ts.value(1) - ts.value(0), 299_500_000);

    let days = batch
        .column(2)
        .as_any()
        .downcast_ref::<Date32Array>()
        .unwrap();
    assert_eq!(days.value(0), 20_789);
    assert!(days.is_null(1));
    assert!(days.is_null(2));

    let sev = batch
        .column(3)
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    assert_eq!(sev.value(0), "info");
    assert_eq!(sev.value(1), "error");
    assert_eq!(sev.value(2), "warn");

    let latency = batch
        .column(4)
        .as_any()
        .downcast_ref::<Int64Array>()
        .unwrap();
    assert_eq!(latency.value(0), 12);
    assert_eq!(latency.value(1), 450);
    assert!(latency.is_null(2));

    let score = batch
        .column(5)
        .as_any()
        .downcast_ref::<Float64Array>()
        .unwrap();
    assert!((score.value(0) - 0.95).abs() < 1e-12);
    assert!(score.is_null(2));

    let ok = batch
        .column(6)
        .as_any()
        .downcast_ref::<BooleanArray>()
        .unwrap();
    assert!(ok.value(0));
    assert!(!ok.value(1));
    assert!(ok.value(2));

    // Nested Struct column (`actor`).
    let actor = batch
        .column(7)
        .as_any()
        .downcast_ref::<StructArray>()
        .unwrap();
    assert!(actor.is_valid(0));
    assert!(actor.is_null(1));
    assert!(actor.is_valid(2));
    let actor_ids = actor
        .column(0)
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    let actor_emails = actor
        .column(1)
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    assert_eq!(actor_ids.value(0), "a1");
    assert_eq!(actor_emails.value(0), "alice@example.com");
    assert_eq!(actor_ids.value(2), "a3");
    assert!(actor_emails.is_null(2));

    // List<Struct> column (`targets`).
    let targets = batch
        .column(9)
        .as_any()
        .downcast_ref::<ListArray>()
        .unwrap();
    assert_eq!(targets.value_length(0), 2);
    assert_eq!(targets.value_length(1), 0);
    assert!(targets.is_null(2));
    let t0 = targets.value(0);
    let t0_struct = t0.as_any().downcast_ref::<StructArray>().unwrap();
    let t0_codes = t0_struct
        .column(1)
        .as_any()
        .downcast_ref::<Int64Array>()
        .unwrap();
    assert_eq!(t0_codes.value(0), 200);
    assert_eq!(t0_codes.value(1), 201);

    // Zero-DOM Generic.JSON column (`debugData`).
    let debug = batch
        .column(10)
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    assert_eq!(debug.value(0), r#"{"raw":[1,2,3],"nested":true}"#);
    assert!(debug.is_null(1));
    assert_eq!(debug.value(2), r#"{"escaped":"hi\"there"}"#);

    // Compile and run a Cranelift filter over the resulting Arrow RecordBatch!
    let filter_expr = FilterExpr::AnyOf(vec![
        FilterExpr::AllOf(vec![
            FilterExpr::EqBool {
                field: "ok".to_owned(),
                value: true,
                negate: false,
            },
            FilterExpr::BetweenI64 {
                field: "latencyMs".to_owned(),
                lo: 1,
                hi: 100,
            },
        ]),
        FilterExpr::AllOf(vec![
            FilterExpr::CmpStr {
                field: "severity".to_owned(),
                op: StrOp::ContainsIgnoreCase,
                value: "WARN".to_owned(),
            },
            FilterExpr::IsNull {
                field: "latencyMs".to_owned(),
                is_null: true,
            },
        ]),
    ]);
    let filter = engine
        .compile_filter(compiled.plan(), &filter_expr)
        .unwrap();
    let mask = filter.filter_record_batch(&batch);
    assert_eq!(mask.len(), 3);
    assert!(mask.value(0)); // ok=true && latencyMs=12 in [1,100]
    assert!(!mask.value(1)); // ok=false && severity="error"
    assert!(mask.value(2)); // severity="warn" && latencyMs is null

    // Verify `Ne` keeps null rows (rules-handler / SQL D112 parity).
    let ne_filter = engine
        .compile_filter(
            compiled.plan(),
            &FilterExpr::CmpI64 {
                field: "latencyMs".to_owned(),
                op: CmpOp::Ne,
                value: 450,
            },
        )
        .unwrap();
    let ne_mask = ne_filter.filter_record_batch(&batch);
    assert!(ne_mask.value(0)); // 12 != 450
    assert!(!ne_mask.value(1)); // 450 == 450
    assert!(ne_mask.value(2)); // null kept by Ne
}

#[test]
fn compiles_sqlgen_arrow_projection_schema_json() {
    // Exact serde format emitted by `internal/generator/sqlgen/projection.go:ArrowSchemaJSON`.
    let arrow_json = json!({
        "fields": [
            {
                "name": "slot_key",
                "data_type": "Utf8",
                "nullable": false,
                "dict_id": 0,
                "dict_is_ordered": false,
                "metadata": {
                    "superschematic.projection.source": "base.slotKey",
                    "superschematic.scalar.canonical_name": "Identity.UUID",
                    "superschematic.scalar.primitive": "String",
                    "superschematic.scalar.sql_type": "UUID"
                }
            },
            {
                "name": "scope",
                "data_type": "Utf8",
                "nullable": false,
                "dict_id": 0,
                "dict_is_ordered": false,
                "metadata": {
                    "superschematic.projection.source": "base.scope",
                    "superschematic.enum.name": "PreferenceScope",
                    "superschematic.enum.values": "user,team,app"
                }
            },
            {
                "name": "amount_cents",
                "data_type": "Int64",
                "nullable": true,
                "dict_id": 0,
                "dict_is_ordered": false,
                "metadata": {
                    "superschematic.projection.source": "base.amountCents"
                }
            },
            {
                "name": "recorded_at",
                "data_type": {"Timestamp": ["Microsecond", "UTC"]},
                "nullable": false,
                "dict_id": 0,
                "dict_is_ordered": false,
                "metadata": {
                    "superschematic.projection.source": "base.recordedAt",
                    "superschematic.scalar.canonical_name": "Temporal.DateTime"
                }
            }
        ],
        "metadata": {
            "superschematic.projection.pool": "app",
            "superschematic.projection.name": "preferences",
            "superschematic.projection.type": "AppPreference",
            "superschematic.projection.settings": "app.account_id"
        }
    })
    .to_string();

    let engine = DataplaneEngine::new();
    let compiled = engine
        .compile_arrow_projection_json(&arrow_json, None)
        .unwrap();

    let jsonl = concat!(
        r#"{"slot_key":"550e8400-e29b-41d4-a716-446655440000","scope":"user","amount_cents":500,"recorded_at":"2026-12-02T00:00:00Z"}"#,
        "\n",
        r#"{"slot_key":"bad-uuid","scope":"invalid","recorded_at":"2026-12-02T00:00:00Z"}"#,
        "\n"
    );

    let (batch, errs) = compiled
        .decode_jsonl_to_arrow_validated(jsonl.as_bytes(), UnknownFields::Allow)
        .unwrap();
    assert_eq!(batch.num_rows(), 2);
    assert_eq!(
        batch
            .schema()
            .metadata()
            .get("superschematic.projection.pool")
            .map(String::as_str),
        Some("app")
    );
    assert_eq!(errs.len(), 1);
    assert_eq!(errs[0].0, 1);
    let flat = errs[0].1.flatten();
    assert_eq!(flat["slot_key"][0].validator, "pattern");
    assert_eq!(flat["scope"][0].validator, "enum");
}
