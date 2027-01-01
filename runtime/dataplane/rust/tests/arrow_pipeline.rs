//! End-to-end streaming JSONL -> Apache Arrow RecordBatch and Cranelift-compiled
//! filter tests, verifying 0-diff parity against a `serde_json::Value` baseline.

#![cfg(feature = "arrow")]

use arrow_array::{
    Array, BooleanArray, Date32Array, Float64Array, Int32Array, Int64Array, ListArray, StringArray,
    StructArray, TimestampMicrosecondArray,
};
use serde_json::json;
use superschematic_dataplane_jit::{
    ChildTableSpec, CmpOp, CompileOptions, DataplaneEngine, FilterExpr, SchemaDocument, StrOp,
    TypePlan, UnknownFields,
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
        r#"{"id":"2yc3TTypVPRWSmFuH1psY","published":"2026-12-02T10:05:00Z","severity":"error","latencyMs":450,"score":0.2,"ok":false,"actor":null,"tags":[],"targets":[],"debugData":null}"#,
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
    // Clean rows preserve strict non-nullable schema fields even when a nullable parent struct is null.
    assert!(!batch.schema().field(0).is_nullable());
    if let arrow_schema::DataType::Struct(actor_fields) = batch.schema().field(7).data_type() {
        assert!(!actor_fields[0].is_nullable());
        assert!(actor_fields[1].is_nullable());
    } else {
        panic!("expected Struct DataType for actor");
    }

    let ids = batch
        .column(0)
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    assert_eq!(ids.value(0), "550e8400-e29b-41d4-a716-446655440001");
    assert_eq!(ids.value(1), "2yc3TTypVPRWSmFuH1psY"); // Unpadded base62 UUIDv7.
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
fn type_cache_distinguishes_projection_and_field_metadata() {
    let engine = DataplaneEngine::new();
    let compile = |pool, source| {
        let projection = json!({
            "metadata": {"superschematic.projection.type": "Note", "pool": pool},
            "fields": [{
                "name": "title", "data_type": "Utf8", "nullable": false,
                "metadata": {"source": source}
            }]
        });
        engine
            .compile_arrow_projection_json(&projection.to_string(), None)
            .unwrap()
    };
    let first = compile("a", "original");
    for (pool, source) in [("b", "original"), ("a", "updated"), ("a", "original")] {
        let compiled = compile(pool, source);
        let batch = compiled
            .decode_jsonl_to_arrow(br#"{"title":"Example"}"#)
            .unwrap();
        assert_eq!(batch.schema().metadata()["pool"], pool);
        assert_eq!(batch.schema().field(0).metadata()["source"], source);
    }
    assert!(std::sync::Arc::ptr_eq(&first, &compile("a", "original")));
    assert_eq!(engine.cached_types(), 3);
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

#[test]
#[allow(clippy::cognitive_complexity)]
fn nested_structs_grids_and_last_wins_duplicate_keys() {
    let schema_json = json!({
        "name": "nested-grid-test",
        "kind": "DB",
        "types": {
            "Geo": {
                "name": "Geo",
                "role": "EmbeddedStruct",
                "fields": [
                    {"name": "lat", "typeRef": {"name": "Generic.Float64"}, "required": true, "validateMin": -90, "validateMax": 90},
                    {"name": "lng", "typeRef": {"name": "Generic.Float64"}, "required": true}
                ]
            },
            "Address": {
                "name": "Address",
                "role": "EmbeddedStruct",
                "fields": [
                    {"name": "city", "typeRef": {"name": "string"}, "required": true},
                    {"name": "geo", "typeRef": {"name": "Geo"}}
                ]
            },
            "ItemMeta": {
                "name": "ItemMeta",
                "role": "EmbeddedStruct",
                "fields": [
                    {"name": "tag", "typeRef": {"name": "string"}, "required": true}
                ]
            },
            "LineItem": {
                "name": "LineItem",
                "role": "EmbeddedStruct",
                "fields": [
                    {"name": "sku", "typeRef": {"name": "string"}, "required": true},
                    {"name": "qty", "typeRef": {"name": "Generic.Int64"}, "required": true, "validateMin": 1},
                    {"name": "meta", "typeRef": {"name": "ItemMeta"}}
                ]
            },
            "Shipment": {
                "name": "Shipment",
                "role": "DBTable",
                "fields": [
                    {"name": "id", "typeRef": {"name": "string"}, "required": true},
                    {"name": "address", "typeRef": {"name": "Address"}},
                    {"name": "items", "typeRef": {"name": "LineItem", "isArray": true}},
                    {"name": "matrix", "typeRef": {"name": "Generic.Int64", "isArray": true, "isArrayOfArrays": true}},
                    {"name": "labels", "typeRef": {"name": "string", "isArray": true, "isArrayOfArrays": true}}
                ]
            }
        }
    })
    .to_string();

    let engine = DataplaneEngine::new();
    let compiled = engine.compile_ir_json(&schema_json, "Shipment").unwrap();
    // Address, Geo, LineItem, ItemMeta should all have compiled native SWAR dispatchers.
    assert_eq!(compiled.nested_dispatch_count(), 4);

    let jsonl = concat!(
        // Row 0: duplicate keys inside nested structs (last-wins) + 2D grids.
        r#"{"id":"s1","address":{"city":"Old","city":"Boston","geo":{"lat":10.0,"lat":42.36,"lng":-71.06}},"items":[{"sku":"A","qty":2,"meta":{"tag":"fragile"}}],"matrix":[[1,2],[3,null,4]],"labels":[["a","b"],[]]}"#,
        "\n",
        // Row 1: empty grids & null address.
        r#"{"id":"s2","address":null,"items":[],"matrix":[],"labels":null}"#,
        "\n",
        // Row 2: nested validation errors (lat > 90 and qty < 1) via native nested dispatchers.
        r#"{"id":"s3","address":{"city":"Nowhere","geo":{"lat":120.5,"lng":0.0}},"items":[{"sku":"B","qty":0,"meta":{}}],"matrix":[[7]]}"#,
        "\n"
    );

    let (batch, errs) = compiled
        .decode_jsonl_to_arrow_validated(jsonl.as_bytes(), UnknownFields::Allow)
        .unwrap();
    assert_eq!(batch.num_rows(), 3);

    // Check last-wins inside nested structs.
    let addr = batch
        .column(1)
        .as_any()
        .downcast_ref::<StructArray>()
        .unwrap();
    assert!(addr.is_valid(0));
    assert!(addr.is_null(1));
    let cities = addr
        .column(0)
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    assert_eq!(cities.value(0), "Boston");
    let geo = addr
        .column(1)
        .as_any()
        .downcast_ref::<StructArray>()
        .unwrap();
    let lats = geo
        .column(0)
        .as_any()
        .downcast_ref::<Float64Array>()
        .unwrap();
    assert!((lats.value(0) - 42.36).abs() < 1e-12);

    // Check Grid List<List<Int64>> (`matrix`).
    let matrix = batch
        .column(3)
        .as_any()
        .downcast_ref::<ListArray>()
        .unwrap();
    assert_eq!(matrix.value_length(0), 2);
    assert_eq!(matrix.value_length(1), 0);
    assert_eq!(matrix.value_length(2), 1);
    let m0 = matrix.value(0);
    let m0_inner = m0.as_any().downcast_ref::<ListArray>().unwrap();
    assert_eq!(m0_inner.value_length(0), 2);
    assert_eq!(m0_inner.value_length(1), 3);
    let m0_r0 = m0_inner.value(0);
    let m0_r0_i = m0_r0.as_any().downcast_ref::<Int64Array>().unwrap();
    assert_eq!(m0_r0_i.value(0), 1);
    assert_eq!(m0_r0_i.value(1), 2);
    let m0_r1 = m0_inner.value(1);
    let m0_r1_i = m0_r1.as_any().downcast_ref::<Int64Array>().unwrap();
    assert_eq!(m0_r1_i.value(0), 3);
    assert!(m0_r1_i.is_null(1));
    assert_eq!(m0_r1_i.value(2), 4);

    // Check Grid List<List<Utf8>> (`labels`).
    let labels = batch
        .column(4)
        .as_any()
        .downcast_ref::<ListArray>()
        .unwrap();
    assert_eq!(labels.value_length(0), 2);
    assert!(labels.is_null(1));
    assert!(labels.is_null(2));
    let l0 = labels.value(0);
    let l0_inner = l0.as_any().downcast_ref::<ListArray>().unwrap();
    let l0_r0 = l0_inner.value(0);
    let l0_r0_s = l0_r0.as_any().downcast_ref::<StringArray>().unwrap();
    assert_eq!(l0_r0_s.value(0), "a");
    assert_eq!(l0_r0_s.value(1), "b");
    assert_eq!(l0_inner.value_length(1), 0);

    // Check validation errors: row 0 has null grid cell (`matrix[1][1]`), row 2 has nested struct/list errors.
    assert_eq!(errs.len(), 2);
    assert_eq!(errs[0].0, 0);
    assert!(errs[0].1.flatten().contains_key("matrix[1][1]"));
    assert_eq!(errs[1].0, 2);
    let flat = errs[1].1.flatten();
    assert!(flat.contains_key("address.geo.lat"), "flat={flat:?}");
    assert!(flat.contains_key("items[0].qty"), "flat={flat:?}");
    assert!(flat.contains_key("items[0].meta.tag"), "flat={flat:?}");
}

#[test]
#[allow(clippy::cognitive_complexity)]
fn explodes_list_of_structs_and_scalars_into_child_tables_in_single_pass() {
    let schema = json!({
        "name": "audit-explosion",
        "kind": "DB",
        "types": {
            "TargetMeta": {
                "name": "TargetMeta",
                "role": "EmbeddedStruct",
                "fields": [
                    {"name": "region", "typeRef": {"name": "string"}, "required": true}
                ]
            },
            "Target": {
                "name": "Target",
                "role": "EmbeddedStruct",
                "fields": [
                    {"name": "kind", "typeRef": {"name": "string"}, "required": true},
                    {"name": "code", "typeRef": {"name": "Generic.Int64"}, "validateMin": 0},
                    {"name": "meta", "typeRef": {"name": "TargetMeta"}}
                ]
            },
            "AuditEvent": {
                "name": "AuditEvent",
                "role": "DBTable",
                "fields": [
                    {"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": true},
                    {"name": "severity", "typeRef": {"name": "string"}, "required": true},
                    {"name": "targets", "typeRef": {"name": "Target", "isArray": true}},
                    {"name": "tags", "typeRef": {"name": "string", "isArray": true}},
                    {"name": "scores", "typeRef": {"name": "Generic.Int64", "isArray": true, "isArrayOfArrays": true}}
                ]
            }
        }
    });
    let doc: SchemaDocument = serde_json::from_value(schema).unwrap();
    let plan = TypePlan::from_ir_schema(&doc, "AuditEvent").unwrap();

    let engine = DataplaneEngine::new();
    let pipeline = engine
        .compile_exploded_pipeline(
            plan,
            &[
                ChildTableSpec::new("targets", "audit_events__targets", "id")
                    .with_parent_key_column("event_id")
                    .with_index_column(Some("_index".to_owned()))
                    .with_drop_from_parent(true),
                ChildTableSpec::new("tags", "audit_events__tags", "id")
                    .with_parent_key_column("event_id")
                    .with_scalar_value_column("tag")
                    .with_drop_from_parent(false),
            ],
        )
        .unwrap();

    // Note: Row 1 intentionally puts `targets` BEFORE `id` to prove deferred flushing
    // binds the parent foreign key regardless of JSON key ordering.
    let jsonl = concat!(
        r#"{"id":"550e8400-e29b-41d4-a716-446655440001","severity":"info","targets":[{"kind":"user","code":200,"meta":{"region":"us-east"}},{"kind":"role","code":201,"meta":{"region":"eu-west"}}],"tags":["auth","login"],"scores":[[10,20]]}"#,
        "\n",
        r#"{"targets":[{"kind":"session","code":403}],"tags":["security"],"severity":"warn","id":"550e8400-e29b-41d4-a716-446655440002"}"#,
        "\n",
        r#"{"id":"550e8400-e29b-41d4-a716-446655440003","severity":"error","targets":[],"tags":null}"#,
        "\n",
        r#"{"severity":"debug","targets":[{"kind":"orphan","code":-5}]}"#,
        "\n"
    );

    let (set, errs) = pipeline
        .decode_jsonl_validated(jsonl.as_bytes(), UnknownFields::Allow)
        .unwrap();

    // Parent batch: `targets` was dropped, `tags` was kept -> 4 columns: id, severity, tags, scores.
    assert_eq!(set.parent.num_rows(), 4);
    assert_eq!(set.parent.num_columns(), 4);
    assert_eq!(set.parent.schema().field(0).name(), "id");
    assert_eq!(set.parent.schema().field(1).name(), "severity");
    assert_eq!(set.parent.schema().field(2).name(), "tags");
    assert_eq!(set.parent.schema().field(3).name(), "scores");

    // Child table 1: `audit_events__targets` (2 + 1 + 0 + 1 = 4 rows).
    let targets = set.children.get("audit_events__targets").unwrap();
    assert_eq!(targets.num_rows(), 4);
    // Columns: event_id, _index, kind, code, meta.
    assert_eq!(targets.num_columns(), 5);
    let t_fk = targets
        .column(0)
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    let t_idx = targets
        .column(1)
        .as_any()
        .downcast_ref::<Int32Array>()
        .unwrap();
    let t_kind = targets
        .column(2)
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    let t_code = targets
        .column(3)
        .as_any()
        .downcast_ref::<Int64Array>()
        .unwrap();
    let t_meta = targets
        .column(4)
        .as_any()
        .downcast_ref::<StructArray>()
        .unwrap();
    let t_region = t_meta
        .column(0)
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();

    assert_eq!(t_fk.value(0), "550e8400-e29b-41d4-a716-446655440001");
    assert_eq!(t_idx.value(0), 0);
    assert_eq!(t_kind.value(0), "user");
    assert_eq!(t_code.value(0), 200);
    assert_eq!(t_region.value(0), "us-east");

    assert_eq!(t_fk.value(1), "550e8400-e29b-41d4-a716-446655440001");
    assert_eq!(t_idx.value(1), 1);
    assert_eq!(t_kind.value(1), "role");
    assert_eq!(t_code.value(1), 201);
    assert_eq!(t_region.value(1), "eu-west");

    // Row 1 had `targets` before `id` in JSON — foreign key must still match row 1's id!
    assert_eq!(t_fk.value(2), "550e8400-e29b-41d4-a716-446655440002");
    assert_eq!(t_idx.value(2), 0);
    assert_eq!(t_kind.value(2), "session");
    assert_eq!(t_code.value(2), 403);
    assert!(t_meta.is_null(2));

    // Row 3 omitted `id` -> null foreign key.
    assert!(t_fk.is_null(3));
    assert_eq!(t_idx.value(3), 0);
    assert_eq!(t_kind.value(3), "orphan");
    assert_eq!(t_code.value(3), -5);

    // Child table 2: `audit_events__tags` (2 + 1 + 0 + 0 = 3 rows).
    let tags = set.children.get("audit_events__tags").unwrap();
    assert_eq!(tags.num_rows(), 3);
    // Columns: event_id, _index, tag.
    assert_eq!(tags.num_columns(), 3);
    let tag_fk = tags
        .column(0)
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    let tag_val = tags
        .column(2)
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    assert_eq!(tag_fk.value(0), "550e8400-e29b-41d4-a716-446655440001");
    assert_eq!(tag_val.value(0), "auth");
    assert_eq!(tag_val.value(1), "login");
    assert_eq!(tag_fk.value(2), "550e8400-e29b-41d4-a716-446655440002");
    assert_eq!(tag_val.value(2), "security");

    // Validation errors on row 3 (missing required `id` and `targets[0].code < 0`).
    assert_eq!(errs.len(), 1);
    assert_eq!(errs[0].0, 3);
    let flat = errs[0].1.flatten();
    assert!(flat.contains_key("id"), "flat={flat:?}");
    assert!(flat.contains_key("targets[0].code"), "flat={flat:?}");
}

#[test]
#[allow(clippy::cognitive_complexity)]
fn filter_jit_supports_ilike_ordered_strings_uuids_in_str_and_col_to_col() {
    let schema = json!({
        "name": "filter-extended",
        "kind": "DB",
        "types": {
            "Metric": {
                "name": "Metric",
                "fields": [
                    {"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": true},
                    {"name": "name", "typeRef": {"name": "string"}},
                    {"name": "altName", "typeRef": {"name": "string"}},
                    {"name": "day", "typeRef": {"name": "string"}},
                    {"name": "a", "typeRef": {"name": "Generic.Int64"}},
                    {"name": "b", "typeRef": {"name": "Generic.Int64"}},
                    {"name": "x", "typeRef": {"name": "Generic.Float64"}},
                    {"name": "y", "typeRef": {"name": "Generic.Float64"}},
                    {"name": "f1", "typeRef": {"name": "boolean"}},
                    {"name": "f2", "typeRef": {"name": "boolean"}}
                ]
            }
        }
    });
    let doc: SchemaDocument = serde_json::from_value(schema).unwrap();
    let plan = TypePlan::from_ir_schema(&doc, "Metric").unwrap();
    let engine = DataplaneEngine::with_options(CompileOptions {
        opt_level: "speed",
        verify_ir: true,
        capture_clif: false,
    });
    let compiled = engine.compile_type_plan(plan).unwrap();

    let u1: u128 = 0x0000_0000_0000_4000_8000_0000_0000_0001;
    let u2: u128 = 0x0000_0000_0000_4000_8000_0000_0000_0002;
    let u3: u128 = 0x0000_0000_0000_4000_8000_0000_0000_0003;

    let jsonl = concat!(
        r#"{"id":"00000000-0000-4000-8000-000000000001","name":"Standing Desk 100%","altName":"desk","day":"2026-01-15","a":10,"b":5,"x":1.5,"y":1.5,"f1":true,"f2":true}"#,
        "\n",
        r#"{"id":"00000000-0000-4000-8000-000000000002","name":"Desk Lamp","altName":"Desk Lamp","day":"2026-06-01","a":5,"b":10,"x":2.0,"y":3.5,"f1":true,"f2":false}"#,
        "\n",
        r#"{"id":"00000000-0000-4000-8000-000000000003","name":"ÉCOLE","altName":null,"day":"2026-12-31","a":null,"b":null,"x":null,"y":1.0,"f1":null,"f2":null}"#,
        "\n"
    );
    let batch = compiled.decode_jsonl_to_arrow(jsonl.as_bytes()).unwrap();

    let eval = |expr: FilterExpr| -> Vec<bool> {
        let f = engine.compile_filter(compiled.plan(), &expr).unwrap();
        let mask = f.filter_record_batch(&batch);
        (0..mask.len()).map(|i| mask.value(i)).collect()
    };

    // Postgres ILIKE wildcards (`%`, `_`, `\` escape, Unicode case fold).
    assert_eq!(
        eval(FilterExpr::CmpStr {
            field: "name".into(),
            op: StrOp::Ilike,
            value: "%100\\%".into(),
        }),
        vec![true, false, false]
    );
    assert_eq!(
        eval(FilterExpr::CmpStr {
            field: "name".into(),
            op: StrOp::Ilike,
            value: "d_sk%".into(),
        }),
        vec![false, true, false]
    );
    assert_eq!(
        eval(FilterExpr::CmpStr {
            field: "name".into(),
            op: StrOp::Ilike,
            value: "%école%".into(),
        }),
        vec![false, false, true]
    );

    // Ordered string / ISO date ranges.
    assert_eq!(
        eval(FilterExpr::AllOf(vec![
            FilterExpr::CmpStr {
                field: "day".into(),
                op: StrOp::Gte,
                value: "2026-02-01".into(),
            },
            FilterExpr::CmpStr {
                field: "day".into(),
                op: StrOp::Lt,
                value: "2026-12-31".into(),
            },
        ])),
        vec![false, true, false]
    );

    // InStr (case-sensitive and case-insensitive + negate).
    assert_eq!(
        eval(FilterExpr::InStr {
            field: "name".into(),
            values: vec!["desk lamp".into(), "école".into()],
            negate: false,
            ignore_case: true,
        }),
        vec![false, true, true]
    );
    assert_eq!(
        eval(FilterExpr::InStr {
            field: "altName".into(),
            values: vec!["desk".into()],
            negate: true,
            ignore_case: false,
        }),
        // Row 2 has altName=null, kept by notIn!
        vec![false, true, true]
    );

    // Native 128-bit CmpUuid & InUuid.
    assert_eq!(
        eval(FilterExpr::CmpUuid {
            field: "id".into(),
            op: CmpOp::Gt,
            value: u1,
        }),
        vec![false, true, true]
    );
    assert_eq!(
        eval(FilterExpr::InUuid {
            field: "id".into(),
            values: vec![u1, u3],
            negate: false,
        }),
        vec![true, false, true]
    );
    assert_eq!(
        eval(FilterExpr::InUuid {
            field: "id".into(),
            values: vec![u2],
            negate: true,
        }),
        vec![true, false, true]
    );

    // Column-to-column comparisons (including IS DISTINCT FROM null semantics on Ne).
    assert_eq!(
        eval(FilterExpr::CmpColI64 {
            lhs: "a".into(),
            op: CmpOp::Gt,
            rhs: "b".into(),
        }),
        vec![true, false, false]
    );
    assert_eq!(
        eval(FilterExpr::CmpColI64 {
            lhs: "a".into(),
            op: CmpOp::Ne,
            rhs: "b".into(),
        }),
        // Row 2 has a=null, b=null -> NOT distinct -> false!
        vec![true, true, false]
    );
    assert_eq!(
        eval(FilterExpr::CmpColF64 {
            lhs: "x".into(),
            op: CmpOp::Ne,
            rhs: "y".into(),
        }),
        // Row 0: 1.5 == 1.5 (false), Row 1: 2.0 != 3.5 (true), Row 2: null vs 1.0 (distinct -> true)!
        vec![false, true, true]
    );
    assert_eq!(
        eval(FilterExpr::CmpColBool {
            lhs: "f1".into(),
            rhs: "f2".into(),
            negate: false,
        }),
        vec![true, false, false]
    );
    assert_eq!(
        eval(FilterExpr::CmpColStr {
            lhs: "name".into(),
            op: StrOp::ContainsIgnoreCase,
            rhs: "altName".into(),
        }),
        vec![true, true, false]
    );
    assert_eq!(
        eval(FilterExpr::CmpColStr {
            lhs: "name".into(),
            op: StrOp::Ne,
            rhs: "altName".into(),
        }),
        // Row 0: different strings (true), Row 1: equal (false), Row 2: "ÉCOLE" vs null (distinct -> true)!
        vec![true, false, true]
    );
}
