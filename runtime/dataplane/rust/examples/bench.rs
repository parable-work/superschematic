//! Benchmark comparing zero-DOM Cranelift JIT streaming JSONL -> Arrow
//! materialization & validation against a generic `serde_json::Value` DOM
//! baseline on a realistic wide audit-log schema.
//!
//! Run with:
//!   cargo +1.99.0 run --release --example bench

use std::sync::Arc;
use std::time::Instant;

use arrow_array::builder::{
    BooleanBuilder, Float64Builder, Int64Builder, StringBuilder, TimestampMicrosecondBuilder,
};
use arrow_array::{Array, ArrayRef, Int64Array, RecordBatch, StringArray};
use arrow_schema::{DataType, Field, Schema, TimeUnit};
use serde_json::{json, Value};
use superschematic_dataplane_jit::scalars::{is_valid_email, is_valid_uuid, parse_iso8601_micros};
use superschematic_dataplane_jit::{
    ChildTableSpec, CmpOp, DataplaneEngine, FilterExpr, SchemaDocument, StrOp, TypePlan,
    UnknownFields,
};

const NUM_ROWS: usize = 50_000;

fn build_schema_json() -> String {
    json!({
        "name": "audit-bench",
        "kind": "DB",
        "enums": {
            "Outcome": {
                "name": "Outcome",
                "values": [
                    {"name": "Success", "serializedAs": "SUCCESS"},
                    {"name": "Failure", "serializedAs": "FAILURE"},
                    {"name": "Skipped", "serializedAs": "SKIPPED"}
                ]
            }
        },
        "types": {
            "AuditRecord": {
                "name": "AuditRecord",
                "role": "DBTable",
                "fields": [
                    {"name": "uuid", "typeRef": {"name": "Identity.UUID"}, "required": true},
                    {"name": "published", "typeRef": {"name": "Temporal.DateTime"}, "required": true},
                    {"name": "eventType", "typeRef": {"name": "string"}, "required": true, "validateMaxLength": 128},
                    {"name": "outcome", "typeRef": {"name": "Outcome"}, "required": true},
                    {"name": "actorEmail", "typeRef": {"name": "Contact.Email"}, "required": true},
                    {"name": "clientIp", "typeRef": {"name": "Network.IpAddress"}},
                    {"name": "latencyMs", "typeRef": {"name": "Generic.Int64"}, "required": true, "validateMin": 0, "validateMax": 600000},
                    {"name": "statusCode", "typeRef": {"name": "Generic.Int64"}, "required": true, "validateMin": 100, "validateMax": 599},
                    {"name": "riskScore", "typeRef": {"name": "Generic.Float64"}, "validateMin": 0, "validateMax": 1},
                    {"name": "privileged", "typeRef": {"name": "boolean"}, "required": true},
                    {"name": "debugContext", "typeRef": {"name": "Generic.JSON"}}
                ]
            }
        }
    })
    .to_string()
}

fn generate_jsonl(rows: usize) -> Vec<u8> {
    let mut buf = Vec::with_capacity(rows * 340);
    let outcomes = ["SUCCESS", "FAILURE", "SKIPPED"];
    let events = [
        "user.session.start",
        "policy.evaluate_sign_on",
        "application.lifecycle.update",
        "system.api_token.create",
    ];
    for i in 0..rows {
        let outcome = outcomes[i % outcomes.len()];
        let event = events[i % events.len()];
        let latency = (i * 17) % 1500;
        let status = if i % 10 == 0 { 403 } else { 200 };
        let risk = ((i % 100) as f64) / 100.0;
        let priv_flag = i % 7 == 0;
        let line = format!(
            r#"{{"uuid":"550e8400-e29b-41d4-a716-{i:012x}","published":"2026-12-02T10:{:02}:{:02}.123456Z","eventType":"{event}","outcome":"{outcome}","actorEmail":"user{i}@example.com","clientIp":"10.{}.{}.{}","latencyMs":{latency},"statusCode":{status},"riskScore":{risk:.2},"privileged":{priv_flag},"debugContext":{{"attempts":1,"region":"us-east-1","requestId":"req-{i}","tags":["prod","edge"]}}}}"#,
            (i / 60) % 60,
            i % 60,
            (i / 65536) % 256,
            (i / 256) % 256,
            i % 256,
        );
        buf.extend_from_slice(line.as_bytes());
        buf.push(b'\n');
    }
    buf
}

fn baseline_dom_decode(jsonl: &[u8]) -> RecordBatch {
    let schema = Arc::new(Schema::new(vec![
        Field::new("uuid", DataType::Utf8, false),
        Field::new(
            "published",
            DataType::Timestamp(TimeUnit::Microsecond, Some(Arc::from("UTC"))),
            false,
        ),
        Field::new("eventType", DataType::Utf8, false),
        Field::new("outcome", DataType::Utf8, false),
        Field::new("actorEmail", DataType::Utf8, false),
        Field::new("clientIp", DataType::Utf8, true),
        Field::new("latencyMs", DataType::Int64, false),
        Field::new("statusCode", DataType::Int64, false),
        Field::new("riskScore", DataType::Float64, true),
        Field::new("privileged", DataType::Boolean, false),
        Field::new("debugContext", DataType::Utf8, true),
    ]));

    let mut uuid_b = StringBuilder::with_capacity(NUM_ROWS, NUM_ROWS * 36);
    let mut pub_b = TimestampMicrosecondBuilder::with_capacity(NUM_ROWS).with_timezone("UTC");
    let mut evt_b = StringBuilder::with_capacity(NUM_ROWS, NUM_ROWS * 28);
    let mut out_b = StringBuilder::with_capacity(NUM_ROWS, NUM_ROWS * 8);
    let mut email_b = StringBuilder::with_capacity(NUM_ROWS, NUM_ROWS * 24);
    let mut ip_b = StringBuilder::with_capacity(NUM_ROWS, NUM_ROWS * 15);
    let mut lat_b = Int64Builder::with_capacity(NUM_ROWS);
    let mut st_b = Int64Builder::with_capacity(NUM_ROWS);
    let mut risk_b = Float64Builder::with_capacity(NUM_ROWS);
    let mut priv_b = BooleanBuilder::with_capacity(NUM_ROWS);
    let mut dbg_b = StringBuilder::with_capacity(NUM_ROWS, NUM_ROWS * 96);

    for line in jsonl.split(|&b| b == b'\n') {
        if line.is_empty() {
            continue;
        }
        let val: Value = serde_json::from_slice(line).unwrap();
        let obj = val.as_object().unwrap();

        let u = obj.get("uuid").and_then(Value::as_str).unwrap();
        assert!(is_valid_uuid(u));
        uuid_b.append_value(u);

        let p = obj.get("published").and_then(Value::as_str).unwrap();
        pub_b.append_value(parse_iso8601_micros(p).unwrap());

        let ev = obj.get("eventType").and_then(Value::as_str).unwrap();
        assert!(ev.chars().count() <= 128);
        evt_b.append_value(ev);

        let oc = obj.get("outcome").and_then(Value::as_str).unwrap();
        assert!(matches!(oc, "SUCCESS" | "FAILURE" | "SKIPPED"));
        out_b.append_value(oc);

        let em = obj.get("actorEmail").and_then(Value::as_str).unwrap();
        assert!(is_valid_email(em));
        email_b.append_value(em);

        match obj.get("clientIp").and_then(Value::as_str) {
            Some(ip) => {
                assert!(ip.parse::<std::net::IpAddr>().is_ok());
                ip_b.append_value(ip);
            }
            None => ip_b.append_null(),
        }

        let lat = obj.get("latencyMs").and_then(Value::as_i64).unwrap();
        assert!((0..=600_000).contains(&lat));
        lat_b.append_value(lat);

        let st = obj.get("statusCode").and_then(Value::as_i64).unwrap();
        assert!((100..=599).contains(&st));
        st_b.append_value(st);

        match obj.get("riskScore").and_then(Value::as_f64) {
            Some(r) => {
                assert!((0.0..=1.0).contains(&r));
                risk_b.append_value(r);
            }
            None => risk_b.append_null(),
        }

        priv_b.append_value(obj.get("privileged").and_then(Value::as_bool).unwrap());

        match obj.get("debugContext") {
            Some(v) if !v.is_null() => dbg_b.append_value(v.to_string()),
            _ => dbg_b.append_null(),
        }
    }

    let cols: Vec<ArrayRef> = vec![
        Arc::new(uuid_b.finish()),
        Arc::new(pub_b.finish()),
        Arc::new(evt_b.finish()),
        Arc::new(out_b.finish()),
        Arc::new(email_b.finish()),
        Arc::new(ip_b.finish()),
        Arc::new(lat_b.finish()),
        Arc::new(st_b.finish()),
        Arc::new(risk_b.finish()),
        Arc::new(priv_b.finish()),
        Arc::new(dbg_b.finish()),
    ];
    RecordBatch::try_new(schema, cols).unwrap()
}

fn main() {
    let schema_json = build_schema_json();
    let jsonl = generate_jsonl(NUM_ROWS);
    let mb = (jsonl.len() as f64) / (1024.0 * 1024.0);
    println!("Workload: {NUM_ROWS} rows, {mb:.2} MiB JSONL, 11 typed columns + Generic.JSON");

    let t_compile = Instant::now();
    let engine = DataplaneEngine::new();
    let compiled = engine.compile_ir_json(&schema_json, "AuditRecord").unwrap();
    let compile_ms = t_compile.elapsed().as_secs_f64() * 1000.0;
    println!("Cranelift JIT compile time: {compile_ms:.2} ms");

    // Warmup
    let _ = compiled.decode_jsonl_to_arrow(&jsonl[..4096.min(jsonl.len())]);

    let t_base = Instant::now();
    let base_batch = baseline_dom_decode(&jsonl);
    let base_ms = t_base.elapsed().as_secs_f64() * 1000.0;

    let t_jit_val = Instant::now();
    let (jit_batch_val, errs) = compiled
        .decode_jsonl_to_arrow_validated(&jsonl, UnknownFields::Allow)
        .unwrap();
    let jit_val_ms = t_jit_val.elapsed().as_secs_f64() * 1000.0;
    assert!(errs.is_empty());

    let t_jit_fast = Instant::now();
    let jit_batch_fast = compiled.decode_jsonl_to_arrow(&jsonl).unwrap();
    let jit_fast_ms = t_jit_fast.elapsed().as_secs_f64() * 1000.0;

    // 0-diff parity check on rows & columns.
    assert_eq!(base_batch.num_rows(), jit_batch_val.num_rows());
    assert_eq!(base_batch.num_rows(), jit_batch_fast.num_rows());
    for col_idx in 0..base_batch.num_columns() {
        assert_eq!(
            base_batch.column(col_idx).as_ref(),
            jit_batch_val.column(col_idx).as_ref(),
            "column {col_idx} parity mismatch"
        );
    }

    // Benchmark compiled filter over the 50k-row Arrow batch.
    let filter_expr = FilterExpr::AllOf(vec![
        FilterExpr::CmpI64 {
            field: "statusCode".to_owned(),
            op: CmpOp::Eq,
            value: 403,
        },
        FilterExpr::CmpI64 {
            field: "latencyMs".to_owned(),
            op: CmpOp::Gte,
            value: 500,
        },
        FilterExpr::CmpStr {
            field: "outcome".to_owned(),
            op: StrOp::Ne,
            value: "SKIPPED".to_owned(),
        },
    ]);
    let filter = engine
        .compile_filter(compiled.plan(), &filter_expr)
        .unwrap();
    let t_filt = Instant::now();
    let mask = filter.filter_record_batch(&jit_batch_val);
    let filt_ms = t_filt.elapsed().as_secs_f64() * 1000.0;

    let t_compact = Instant::now();
    let compacted = filter.compact_record_batch(&jit_batch_val).unwrap();
    let compact_ms = t_compact.elapsed().as_secs_f64() * 1000.0;

    // Verify filter matches Rust loop.
    let st_col = jit_batch_val
        .column(7)
        .as_any()
        .downcast_ref::<Int64Array>()
        .unwrap();
    let lat_col = jit_batch_val
        .column(6)
        .as_any()
        .downcast_ref::<Int64Array>()
        .unwrap();
    let out_col = jit_batch_val
        .column(3)
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    let mut matched = 0_usize;
    for r in 0..NUM_ROWS {
        let expect =
            st_col.value(r) == 403 && lat_col.value(r) >= 500 && out_col.value(r) != "SKIPPED";
        assert_eq!(mask.value(r), expect);
        if expect {
            matched += 1;
        }
    }
    assert_eq!(compacted.num_rows(), matched);

    println!(
        "Baseline (serde_json::Value DOM + validate + Arrow): {base_ms:.2} ms ({:.1} MiB/s)",
        mb / (base_ms / 1000.0)
    );
    println!(
        "Cranelift JIT (zero-DOM validate + Arrow):           {jit_val_ms:.2} ms ({:.1} MiB/s) -> {:.2}x faster",
        mb / (jit_val_ms / 1000.0),
        base_ms / jit_val_ms
    );
    println!(
        "Cranelift JIT (zero-DOM decode -> Arrow):            {jit_fast_ms:.2} ms ({:.1} MiB/s) -> {:.2}x faster",
        mb / (jit_fast_ms / 1000.0),
        base_ms / jit_fast_ms
    );
    println!("Cranelift JIT filter ({NUM_ROWS} Arrow rows, {matched} matched): {filt_ms:.2} ms");
    println!("Cranelift JIT filter + Arrow compaction ({matched} kept): {compact_ms:.2} ms");

    bench_exploded_child_tables(&engine);
}

const EXPLODE_PARENTS: usize = 25_000;
const ITEMS_PER_ORDER: usize = 4;

fn bench_exploded_child_tables(engine: &DataplaneEngine) {
    let schema_json = json!({
        "name": "orders-explode-bench",
        "kind": "DB",
        "types": {
            "LineItem": {
                "name": "LineItem",
                "role": "Embedded",
                "fields": [
                    {"name": "sku", "typeRef": {"name": "string"}, "required": true},
                    {"name": "qty", "typeRef": {"name": "Generic.Int64"}, "required": true, "validateMin": 1},
                    {"name": "unitCents", "typeRef": {"name": "Generic.Int64"}, "required": true, "validateMin": 0}
                ]
            },
            "Order": {
                "name": "Order",
                "role": "DBTable",
                "fields": [
                    {"name": "orderId", "typeRef": {"name": "Identity.UUID"}, "required": true},
                    {"name": "customer", "typeRef": {"name": "string"}, "required": true},
                    {"name": "totalCents", "typeRef": {"name": "Generic.Int64"}, "required": true, "validateMin": 0},
                    {"name": "items", "typeRef": {"name": "LineItem", "isArray": true}}
                ]
            }
        }
    })
    .to_string();

    // Place `items` BEFORE `orderId` so the benchmark exercises deferred FK backpatching too.
    let mut jsonl = Vec::with_capacity(EXPLODE_PARENTS * 260);
    for i in 0..EXPLODE_PARENTS {
        let mut items = String::with_capacity(180);
        items.push('[');
        let mut total = 0_i64;
        for k in 0..ITEMS_PER_ORDER {
            if k > 0 {
                items.push(',');
            }
            let qty = ((i + k) % 10 + 1) as i64;
            let cents = (((i * 3 + k * 7) % 5000) + 100) as i64;
            total += qty * cents;
            items.push_str(&format!(
                r#"{{"sku":"SKU-{k:02}-{:04}","qty":{qty},"unitCents":{cents}}}"#,
                i % 10_000
            ));
        }
        items.push(']');
        let line = format!(
            r#"{{"items":{items},"customer":"cust-{i}","totalCents":{total},"orderId":"550e8400-e29b-41d4-a716-{i:012x}"}}"#
        );
        jsonl.extend_from_slice(line.as_bytes());
        jsonl.push(b'\n');
    }
    let mb = (jsonl.len() as f64) / (1024.0 * 1024.0);
    let total_children = EXPLODE_PARENTS * ITEMS_PER_ORDER;
    println!(
        "\nExploded Workload: {EXPLODE_PARENTS} parents + {total_children} child rows ({mb:.2} MiB JSONL, child array before FK)"
    );

    let mut spec = ChildTableSpec::new("items", "order_items", "orderId");
    spec.index_column = None;
    let specs = vec![spec];
    let doc: SchemaDocument = serde_json::from_str(&schema_json).unwrap();
    let plan = TypePlan::from_ir_schema(&doc, "Order").unwrap();
    let pipeline = engine.compile_exploded_pipeline(plan, &specs).unwrap();

    // Baseline: serde_json::Value DOM + manual parent/child Arrow builders.
    let t_base = Instant::now();
    let parent_schema = Arc::new(Schema::new(vec![
        Field::new("orderId", DataType::Utf8, false),
        Field::new("customer", DataType::Utf8, false),
        Field::new("totalCents", DataType::Int64, false),
    ]));
    let child_schema = Arc::new(Schema::new(vec![
        Field::new("_parent_orderId", DataType::Utf8, true),
        Field::new("sku", DataType::Utf8, false),
        Field::new("qty", DataType::Int64, false),
        Field::new("unitCents", DataType::Int64, false),
    ]));
    let mut p_oid = StringBuilder::with_capacity(EXPLODE_PARENTS, EXPLODE_PARENTS * 36);
    let mut p_cust = StringBuilder::with_capacity(EXPLODE_PARENTS, EXPLODE_PARENTS * 12);
    let mut p_tot = Int64Builder::with_capacity(EXPLODE_PARENTS);
    let mut c_fk = StringBuilder::with_capacity(total_children, total_children * 36);
    let mut c_sku = StringBuilder::with_capacity(total_children, total_children * 12);
    let mut c_qty = Int64Builder::with_capacity(total_children);
    let mut c_cents = Int64Builder::with_capacity(total_children);
    for line in jsonl.split(|&b| b == b'\n') {
        if line.is_empty() {
            continue;
        }
        let val: Value = serde_json::from_slice(line).unwrap();
        let obj = val.as_object().unwrap();
        let oid = obj["orderId"].as_str().unwrap();
        assert!(is_valid_uuid(oid));
        p_oid.append_value(oid);
        p_cust.append_value(obj["customer"].as_str().unwrap());
        let tot = obj["totalCents"].as_i64().unwrap();
        assert!(tot >= 0);
        p_tot.append_value(tot);
        for item in obj["items"].as_array().unwrap() {
            let io = item.as_object().unwrap();
            c_fk.append_value(oid);
            c_sku.append_value(io["sku"].as_str().unwrap());
            let q = io["qty"].as_i64().unwrap();
            assert!(q >= 1);
            c_qty.append_value(q);
            let u = io["unitCents"].as_i64().unwrap();
            assert!(u >= 0);
            c_cents.append_value(u);
        }
    }
    let base_parent = RecordBatch::try_new(
        parent_schema,
        vec![
            Arc::new(p_oid.finish()),
            Arc::new(p_cust.finish()),
            Arc::new(p_tot.finish()),
        ],
    )
    .unwrap();
    let base_child = RecordBatch::try_new(
        child_schema,
        vec![
            Arc::new(c_fk.finish()),
            Arc::new(c_sku.finish()),
            Arc::new(c_qty.finish()),
            Arc::new(c_cents.finish()),
        ],
    )
    .unwrap();
    let base_ms = t_base.elapsed().as_secs_f64() * 1000.0;

    // Cranelift JIT single-pass exploded pipeline (validated + fast decode).
    let t_jit_val = Instant::now();
    let (set, errs) = pipeline
        .decode_jsonl_validated(&jsonl, UnknownFields::Refuse)
        .unwrap();
    let jit_val_ms = t_jit_val.elapsed().as_secs_f64() * 1000.0;
    assert!(errs.is_empty());

    let t_jit_fast = Instant::now();
    let set_fast = pipeline.decode_jsonl(&jsonl).unwrap();
    let jit_fast_ms = t_jit_fast.elapsed().as_secs_f64() * 1000.0;

    let jit_child = set.children.get("order_items").unwrap();
    let jit_child_fast = set_fast.children.get("order_items").unwrap();
    assert_eq!(base_parent.num_rows(), set.parent.num_rows());
    assert_eq!(base_child.num_rows(), jit_child.num_rows());
    assert_eq!(base_child.num_rows(), jit_child_fast.num_rows());
    for col in 0..base_parent.num_columns() {
        assert_eq!(
            base_parent.column(col).as_ref(),
            set.parent.column(col).as_ref()
        );
    }
    for col in 0..base_child.num_columns() {
        assert_eq!(
            base_child.column(col).as_ref(),
            jit_child.column(col).as_ref()
        );
    }

    println!(
        "Baseline (serde_json::Value DOM + explode -> Arrow):   {base_ms:.2} ms ({:.1} MiB/s)",
        mb / (base_ms / 1000.0)
    );
    println!(
        "Cranelift JIT (validate + explode + FK backpatch):     {jit_val_ms:.2} ms ({:.1} MiB/s) -> {:.2}x faster",
        mb / (jit_val_ms / 1000.0),
        base_ms / jit_val_ms
    );
    println!(
        "Cranelift JIT (zero-DOM explode + FK backpatch):       {jit_fast_ms:.2} ms ({:.1} MiB/s) -> {:.2}x faster",
        mb / (jit_fast_ms / 1000.0),
        base_ms / jit_fast_ms
    );
}
