//! Deterministic randomized differential parity test suite for
//! `superschematic-dataplane-jit`.
//!
//! Verifies 0-diff parity between Cranelift-compiled native machine code
//! (with `verify_ir: true`) and pure-Rust `serde_json::Value` reference oracles
//! across:
//! 1. Schema validation & nested Arrow materialization (structs, `List<Struct>`,
//!    2D grids, enums, UUIDs, ISO-8601 timestamps, dates, emails, `Generic.JSON`,
//!    Unicode/surrogate escapes, duplicate keys, boundary `i64`s, shuffled keys,
//!    and malformed inputs).
//! 2. Randomized `FilterExpr` trees (all scalar, string/ILIKE, 128-bit UUID,
//!    and column-to-column operators with SQL/rules-handler null semantics) over
//!    both `FilterRowView` and Arrow `RecordBatch` + `compact_record_batch`.
//! 3. Single-pass exploded child-table pipelines (`CompiledExplodedPipeline`)
//!    with shuffled key ordering (child arrays appearing before parent FKs),
//!    multiple child tables, empty/null arrays, duplicate keys, and row errors.

use std::collections::BTreeSet;

use serde_json::{json, Map, Value};
use superschematic_dataplane_jit::scalars::{
    is_valid_email, is_valid_uuid, parse_iso8601_micros, parse_iso_date_days, parse_uuid_u128,
};
use superschematic_dataplane_jit::{
    CmpOp, CompileOptions, DataplaneEngine, FilterExpr, FilterRowView, StrOp, UnknownFields,
};

#[cfg(feature = "arrow")]
use arrow_array::{
    Array, BooleanArray, Float64Array, Int64Array, ListArray, StringArray, StructArray,
    TimestampMicrosecondArray,
};
#[cfg(feature = "arrow")]
use superschematic_dataplane_jit::{ChildTableSpec, SchemaDocument, TypePlan};

/// Deterministic xorshift64* PRNG so differential test runs are 100% reproducible.
struct Rng(u64);

impl Rng {
    fn new(seed: u64) -> Self {
        Self(if seed == 0 {
            0x9E37_79B9_7F4A_7C15
        } else {
            seed
        })
    }

    fn next_u64(&mut self) -> u64 {
        let mut x = self.0;
        x ^= x >> 12;
        x ^= x << 25;
        x ^= x >> 27;
        self.0 = x;
        x.wrapping_mul(0x2545_F491_4F6C_DD1D)
    }

    fn usize(&mut self, upper: usize) -> usize {
        (self.next_u64() as usize) % upper
    }

    fn bool(&mut self) -> bool {
        (self.next_u64() & 1) == 1
    }

    fn chance(&mut self, num: usize, den: usize) -> bool {
        self.usize(den) < num
    }

    fn shuffle<T>(&mut self, slice: &mut [T]) {
        for i in (1..slice.len()).rev() {
            let j = self.usize(i + 1);
            slice.swap(i, j);
        }
    }

    fn pick<'a, T>(&mut self, items: &'a [T]) -> &'a T {
        &items[self.usize(items.len())]
    }
}

// ---------------------------------------------------------------------------
// Suite 1: Randomized Schema Validation & Nested Arrow Materialization Parity
// ---------------------------------------------------------------------------

fn wide_schema_json() -> String {
    json!({
        "name": "parity-suite",
        "kind": "DB",
        "enums": {
            "Tier": {
                "name": "Tier",
                "values": [
                    {"name": "Free", "serializedAs": "FREE"},
                    {"name": "Pro", "serializedAs": "PRO"},
                    {"name": "Enterprise", "serializedAs": "ENTERPRISE"}
                ]
            }
        },
        "types": {
            "Coords": {
                "name": "Coords",
                "role": "Embedded",
                "fields": [
                    {"name": "lat", "typeRef": {"name": "Generic.Float64"}, "required": true, "validateMin": -90, "validateMax": 90},
                    {"name": "lng", "typeRef": {"name": "Generic.Float64"}, "required": true, "validateMin": -180, "validateMax": 180}
                ]
            },
            "Address": {
                "name": "Address",
                "role": "Embedded",
                "fields": [
                    {"name": "city", "typeRef": {"name": "string"}, "required": true, "validateMinLength": 1, "validateMaxLength": 32},
                    {"name": "zip", "typeRef": {"name": "string"}, "validateMaxLength": 12},
                    {"name": "coords", "typeRef": {"name": "Coords"}}
                ]
            },
            "LineItem": {
                "name": "LineItem",
                "role": "Embedded",
                "fields": [
                    {"name": "sku", "typeRef": {"name": "string"}, "required": true, "validateMinLength": 2, "validateMaxLength": 16},
                    {"name": "qty", "typeRef": {"name": "Generic.Int64"}, "required": true, "validateMin": 1, "validateMax": 1000}
                ]
            },
            "EventEnvelope": {
                "name": "EventEnvelope",
                "role": "DBTable",
                "fields": [
                    {"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": true},
                    {"name": "createdAt", "typeRef": {"name": "Temporal.DateTime"}, "required": true},
                    {"name": "shipDate", "typeRef": {"name": "Temporal.Date"}},
                    {"name": "email", "typeRef": {"name": "Contact.Email"}, "required": true},
                    {"name": "title", "typeRef": {"name": "string"}, "required": true, "validateMinLength": 2, "validateMaxLength": 24},
                    {"name": "tier", "typeRef": {"name": "Tier"}, "required": true},
                    {"name": "score", "typeRef": {"name": "Generic.Int64"}, "required": true, "validateMin": -500, "validateMax": 500},
                    {"name": "bigInt", "typeRef": {"name": "Generic.Int64"}},
                    {"name": "ratio", "typeRef": {"name": "Generic.Float64"}, "validateMin": 0, "validateMax": 100},
                    {"name": "active", "typeRef": {"name": "boolean"}, "required": true},
                    {"name": "meta", "typeRef": {"name": "Generic.JSON"}},
                    {"name": "address", "typeRef": {"name": "Address"}},
                    {"name": "items", "typeRef": {"name": "LineItem", "isArray": true}, "validateListMin": 0, "validateListMax": 5},
                    {"name": "grid", "typeRef": {"name": "Generic.Int64", "isArrayOfArrays": true}}
                ]
            }
        }
    })
    .to_string()
}

/// Pure-Rust reference oracle for `EventEnvelope`, returning the set of invalid
/// field paths matching `superschematic-schema-runtime` / `dataplane-jit`.
#[allow(clippy::cognitive_complexity)]
fn oracle_validate_event(obj: &Map<String, Value>, unknown: UnknownFields) -> BTreeSet<String> {
    let known = [
        "id",
        "createdAt",
        "shipDate",
        "email",
        "title",
        "tier",
        "score",
        "bigInt",
        "ratio",
        "active",
        "meta",
        "address",
        "items",
        "grid",
    ];
    let mut bad = BTreeSet::new();

    if unknown == UnknownFields::Refuse {
        for key in obj.keys() {
            if !known.contains(&key.as_str()) {
                bad.insert(key.clone());
            }
        }
    }

    // id: required UUID
    match obj.get("id") {
        None | Some(Value::Null) => {
            bad.insert("id".into());
        }
        Some(Value::String(s)) if is_valid_uuid(s) => {}
        _ => {
            bad.insert("id".into());
        }
    }

    // createdAt: required DateTime
    match obj.get("createdAt") {
        None | Some(Value::Null) => {
            bad.insert("createdAt".into());
        }
        Some(Value::String(s)) if parse_iso8601_micros(s).is_some() => {}
        _ => {
            bad.insert("createdAt".into());
        }
    }

    // shipDate: optional Date
    match obj.get("shipDate") {
        None | Some(Value::Null) => {}
        Some(Value::String(s)) if parse_iso_date_days(s).is_some() => {}
        _ => {
            bad.insert("shipDate".into());
        }
    }

    // email: required Contact.Email
    match obj.get("email") {
        None | Some(Value::Null) => {
            bad.insert("email".into());
        }
        Some(Value::String(s)) if is_valid_email(s) => {}
        _ => {
            bad.insert("email".into());
        }
    }

    // title: required string [2..=24] code points
    match obj.get("title") {
        None | Some(Value::Null) => {
            bad.insert("title".into());
        }
        Some(Value::String(s)) => {
            let cp = s.chars().count();
            if !(2..=24).contains(&cp) {
                bad.insert("title".into());
            }
        }
        _ => {
            bad.insert("title".into());
        }
    }

    // tier: required enum
    match obj.get("tier") {
        None | Some(Value::Null) => {
            bad.insert("tier".into());
        }
        Some(Value::String(s)) if matches!(s.as_str(), "FREE" | "PRO" | "ENTERPRISE") => {}
        _ => {
            bad.insert("tier".into());
        }
    }

    // score: required i64 [-500..=500]
    match obj.get("score") {
        None | Some(Value::Null) => {
            bad.insert("score".into());
        }
        Some(Value::Number(n)) => match n.as_i64() {
            Some(v) if (-500..=500).contains(&v) => {}
            _ => {
                bad.insert("score".into());
            }
        },
        _ => {
            bad.insert("score".into());
        }
    }

    // bigInt: optional i64
    match obj.get("bigInt") {
        None | Some(Value::Null) => {}
        Some(Value::Number(n)) if n.as_i64().is_some() => {}
        _ => {
            bad.insert("bigInt".into());
        }
    }

    // ratio: optional f64 [0..=100]
    match obj.get("ratio") {
        None | Some(Value::Null) => {}
        Some(Value::Number(n)) => match n.as_f64() {
            Some(v) if v.is_finite() && (0.0..=100.0).contains(&v) => {}
            _ => {
                bad.insert("ratio".into());
            }
        },
        _ => {
            bad.insert("ratio".into());
        }
    }

    // active: required bool
    match obj.get("active") {
        None | Some(Value::Null) => {
            bad.insert("active".into());
        }
        Some(Value::Bool(_)) => {}
        _ => {
            bad.insert("active".into());
        }
    }

    // address: optional Address struct
    match obj.get("address") {
        None | Some(Value::Null) => {}
        Some(Value::Object(addr)) => {
            oracle_validate_address(addr, "address", unknown, &mut bad);
        }
        _ => {
            bad.insert("address".into());
        }
    }

    // items: optional List<LineItem> (len <= 5)
    match obj.get("items") {
        None | Some(Value::Null) => {}
        Some(Value::Array(arr)) => {
            if arr.len() > 5 {
                bad.insert("items".into());
            }
            for (idx, elem) in arr.iter().enumerate() {
                let p = format!("items[{idx}]");
                match elem {
                    Value::Object(item) => oracle_validate_line_item(item, &p, unknown, &mut bad),
                    _ => {
                        bad.insert(p);
                    }
                }
            }
        }
        _ => {
            bad.insert("items".into());
        }
    }

    // grid: optional List<List<Int64>>
    match obj.get("grid") {
        None | Some(Value::Null) => {}
        Some(Value::Array(rows)) => {
            for (r, row) in rows.iter().enumerate() {
                let rp = format!("grid[{r}]");
                match row {
                    Value::Array(cells) => {
                        for (c, cell) in cells.iter().enumerate() {
                            let cp = format!("{rp}[{c}]");
                            match cell {
                                Value::Number(n) if n.as_i64().is_some() => {}
                                _ => {
                                    bad.insert(cp);
                                }
                            }
                        }
                    }
                    _ => {
                        bad.insert(rp);
                    }
                }
            }
        }
        _ => {
            bad.insert("grid".into());
        }
    }

    bad
}

fn oracle_validate_address(
    addr: &Map<String, Value>,
    prefix: &str,
    unknown: UnknownFields,
    bad: &mut BTreeSet<String>,
) {
    if unknown == UnknownFields::Refuse {
        for key in addr.keys() {
            if !matches!(key.as_str(), "city" | "zip" | "coords") {
                bad.insert(format!("{prefix}.{key}"));
            }
        }
    }
    match addr.get("city") {
        Some(Value::String(s)) if (1..=32).contains(&s.chars().count()) => {}
        _ => {
            bad.insert(format!("{prefix}.city"));
        }
    }
    match addr.get("zip") {
        None | Some(Value::Null) => {}
        Some(Value::String(s)) if s.chars().count() <= 12 => {}
        _ => {
            bad.insert(format!("{prefix}.zip"));
        }
    }
    match addr.get("coords") {
        None | Some(Value::Null) => {}
        Some(Value::Object(c)) => {
            let cp = format!("{prefix}.coords");
            if unknown == UnknownFields::Refuse {
                for key in c.keys() {
                    if !matches!(key.as_str(), "lat" | "lng") {
                        bad.insert(format!("{cp}.{key}"));
                    }
                }
            }
            match c.get("lat").and_then(Value::as_f64) {
                Some(v) if v.is_finite() && (-90.0..=90.0).contains(&v) => {}
                _ => {
                    bad.insert(format!("{cp}.lat"));
                }
            }
            match c.get("lng").and_then(Value::as_f64) {
                Some(v) if v.is_finite() && (-180.0..=180.0).contains(&v) => {}
                _ => {
                    bad.insert(format!("{cp}.lng"));
                }
            }
        }
        _ => {
            bad.insert(format!("{prefix}.coords"));
        }
    }
}

fn oracle_validate_line_item(
    item: &Map<String, Value>,
    prefix: &str,
    unknown: UnknownFields,
    bad: &mut BTreeSet<String>,
) {
    if unknown == UnknownFields::Refuse {
        for key in item.keys() {
            if !matches!(key.as_str(), "sku" | "qty") {
                bad.insert(format!("{prefix}.{key}"));
            }
        }
    }
    match item.get("sku") {
        Some(Value::String(s)) if (2..=16).contains(&s.chars().count()) => {}
        _ => {
            bad.insert(format!("{prefix}.sku"));
        }
    }
    match item.get("qty") {
        Some(Value::Number(n)) if n.as_i64().is_some_and(|v| (1..=1000).contains(&v)) => {}
        _ => {
            bad.insert(format!("{prefix}.qty"));
        }
    }
}

/// Builds a randomized raw JSON object string (possibly with Unicode surrogate
/// escapes and shuffled key order) plus a parsed `Value` for oracle comparison.
#[allow(clippy::cognitive_complexity)]
fn gen_event_json(rng: &mut Rng, idx: usize, allow_invalid: bool) -> (String, Value) {
    let mut entries: Vec<(String, String)> = Vec::new();

    // id
    if allow_invalid && rng.chance(1, 14) {
        if rng.bool() {
            entries.push(("id".into(), "\"not-a-uuid\"".into()));
        }
        // else omit required id
    } else {
        entries.push((
            "id".into(),
            format!("\"550e8400-e29b-41d4-a716-{:012x}\"", idx + 1),
        ));
    }

    // createdAt
    if allow_invalid && rng.chance(1, 16) {
        entries.push(("createdAt".into(), "\"2026-13-99T99:00:00Z\"".into()));
    } else {
        let ts = *rng.pick(&[
            "\"2026-01-01T00:00:00Z\"",
            "\"2026-06-15T14:30:45.123456Z\"",
            "\"2026-12-31T23:59:59+02:00\"",
            "\"1970-01-01T00:00:00.000Z\"",
        ]);
        entries.push(("createdAt".into(), ts.into()));
    }

    // shipDate (optional)
    match rng.usize(4) {
        0 => {}
        1 => entries.push(("shipDate".into(), "null".into())),
        2 => entries.push(("shipDate".into(), "\"2026-07-04\"".into())),
        _ => {
            if allow_invalid && rng.chance(1, 3) {
                entries.push(("shipDate".into(), "\"2026-02-30\"".into()));
            } else {
                entries.push(("shipDate".into(), "\"2024-02-29\"".into()));
            }
        }
    }

    // email
    if allow_invalid && rng.chance(1, 16) {
        entries.push(("email".into(), "\"missing-at-sign\"".into()));
    } else {
        entries.push(("email".into(), format!("\"user{idx}@example.org\"")));
    }

    // title (with escapes & Unicode surrogate pairs!)
    let valid_titles = [
        "\"alpha\"",
        "\"line1\\nline2\\t\\\\\\\"ok\\\"\"",
        "\"\\u00e9cole\"",
        "\"rocket \\uD83D\\uDE80 ok\"",
        "\"caf\\u00e9 100%\"",
    ];
    let invalid_titles = [
        "\"x\"",
        "\"this title is definitely way longer than twenty four code points\"",
        "42",
    ];
    if allow_invalid && rng.chance(1, 12) {
        entries.push(("title".into(), (*rng.pick(&invalid_titles)).into()));
    } else {
        entries.push(("title".into(), (*rng.pick(&valid_titles)).into()));
    }

    // tier
    if allow_invalid && rng.chance(1, 14) {
        entries.push(("tier".into(), "\"PLATINUM\"".into()));
    } else {
        entries.push((
            "tier".into(),
            (*rng.pick(&["\"FREE\"", "\"PRO\"", "\"ENTERPRISE\""])).into(),
        ));
    }

    // score
    if allow_invalid && rng.chance(1, 12) {
        entries.push(("score".into(), (*rng.pick(&["-501", "501", "12.5"])).into()));
    } else {
        let s = (rng.next_u64() % 1001) as i64 - 500;
        entries.push(("score".into(), s.to_string()));
    }

    // bigInt (extreme i64 values including 2^53 +/- 1, i64::MIN, i64::MAX)
    if rng.chance(3, 4) {
        let v = *rng.pick(&[
            "0",
            "-1",
            "9007199254740991",
            "9007199254740993",
            "-9007199254740993",
            "9223372036854775807",
            "-9223372036854775808",
            "null",
        ]);
        entries.push(("bigInt".into(), v.into()));
    }

    // ratio
    if rng.chance(3, 4) {
        if allow_invalid && rng.chance(1, 10) {
            entries.push(("ratio".into(), (*rng.pick(&["-0.1", "100.5"])).into()));
        } else {
            let v = (rng.next_u64() % 1001) as f64 / 10.0;
            entries.push(("ratio".into(), format!("{v:.1}")));
        }
    }

    // active
    if allow_invalid && rng.chance(1, 16) {
        entries.push(("active".into(), "\"true\"".into()));
    } else {
        entries.push(("active".into(), rng.bool().to_string()));
    }

    // meta (Generic.JSON)
    if rng.chance(2, 3) {
        let m = *rng.pick(&["null", "{\"k\":[1,true,\"z\"]}", "[1,2,3]", "\"raw\"", "42"]);
        entries.push(("meta".into(), m.into()));
    }

    // address (nested struct)
    match rng.usize(4) {
        0 => {}
        1 => entries.push(("address".into(), "null".into())),
        _ => {
            let mut a_fields = Vec::new();
            let bad_city = allow_invalid && rng.chance(1, 12);
            a_fields.push((
                "city",
                if bad_city {
                    "\"\"".to_owned()
                } else {
                    (*rng.pick(&["\"Boston\"", "\"Z\\u00fcrich\"", "\"Tokyo\""])).to_owned()
                },
            ));
            if rng.bool() {
                a_fields.push(("zip", "\"02138\"".to_owned()));
            }
            if rng.bool() {
                let lat = if allow_invalid && rng.chance(1, 12) {
                    "95.0"
                } else {
                    "42.36"
                };
                a_fields.push(("coords", format!("{{\"lng\":-71.06,\"lat\":{lat}}}")));
            }
            rng.shuffle(&mut a_fields);
            let inner = a_fields
                .into_iter()
                .map(|(k, v)| format!("\"{k}\":{v}"))
                .collect::<Vec<_>>()
                .join(",");
            entries.push(("address".into(), format!("{{{inner}}}")));
        }
    }

    // items (List<LineItem>)
    match rng.usize(4) {
        0 => {}
        1 => entries.push(("items".into(), "[]".into())),
        _ => {
            let count = if allow_invalid && rng.chance(1, 14) {
                6
            } else {
                1 + rng.usize(4)
            };
            let mut items = Vec::with_capacity(count);
            for k in 0..count {
                let qty = if allow_invalid && rng.chance(1, 18) {
                    0
                } else {
                    1 + rng.usize(25)
                };
                if rng.bool() {
                    items.push(format!("{{\"sku\":\"SKU-{k}\",\"qty\":{qty}}}"));
                } else {
                    items.push(format!("{{\"qty\":{qty},\"sku\":\"SKU-{k}\"}}"));
                }
            }
            entries.push(("items".into(), format!("[{}]", items.join(","))));
        }
    }

    // grid (2D Int64 grid)
    match rng.usize(4) {
        0 => {}
        1 => entries.push(("grid".into(), "[]".into())),
        _ => {
            let r_cnt = 1 + rng.usize(3);
            let mut rows = Vec::with_capacity(r_cnt);
            for _ in 0..r_cnt {
                let c_cnt = rng.usize(4);
                let mut cells = Vec::with_capacity(c_cnt);
                for _ in 0..c_cnt {
                    let v = (rng.next_u64() % 200) as i64 - 100;
                    cells.push(v.to_string());
                }
                rows.push(format!("[{}]", cells.join(",")));
            }
            entries.push(("grid".into(), format!("[{}]", rows.join(","))));
        }
    }

    // Occasionally inject an extra unknown field.
    if allow_invalid && rng.chance(1, 8) {
        entries.push(("unexpectedExtra".into(), "123".into()));
    }

    rng.shuffle(&mut entries);

    let body = entries
        .iter()
        .map(|(k, v)| format!("\"{k}\":{v}"))
        .collect::<Vec<_>>()
        .join(",");
    let raw = format!("{{{body}}}");
    let parsed: Value = serde_json::from_str(&raw).expect("generated valid JSON syntax");
    (raw, parsed)
}

#[test]
fn randomized_schema_validation_matches_reference_oracle() {
    let engine = DataplaneEngine::with_options(CompileOptions {
        verify_ir: true,
        ..CompileOptions::default()
    });
    let compiled = engine
        .compile_ir_json(&wide_schema_json(), "EventEnvelope")
        .expect("compiles EventEnvelope with verify_ir=true");

    let mut rng = Rng::new(0x55A0_1234_ABCD_EF01);
    let mut saw_invalid = 0_usize;
    let mut saw_valid = 0_usize;

    for i in 0..250 {
        let (raw, parsed) = gen_event_json(&mut rng, i, true);
        let obj = parsed.as_object().expect("JSON object");
        for unknown in [UnknownFields::Allow, UnknownFields::Refuse] {
            let want_paths = oracle_validate_event(obj, unknown);
            let got_errs = compiled
                .validate_json_bytes(raw.as_bytes(), unknown)
                .unwrap_or_else(|e| panic!("row {i} failed to scan: {e}\nraw={raw}"));
            let got_paths: BTreeSet<String> = got_errs.flatten().into_keys().collect();
            assert_eq!(
                got_paths, want_paths,
                "validation parity mismatch on row {i} (unknown={unknown:?})\nraw={raw}\ngot_errs={got_errs:?}"
            );
            if want_paths.is_empty() {
                saw_valid += 1;
            } else {
                saw_invalid += 1;
            }
        }
    }
    assert!(saw_valid > 100, "expected diverse valid cases: {saw_valid}");
    assert!(
        saw_invalid > 50,
        "expected diverse invalid cases: {saw_invalid}"
    );
}

#[cfg(feature = "arrow")]
#[test]
#[allow(clippy::cognitive_complexity)]
fn randomized_nested_arrow_materialization_matches_oracle() {
    let engine = DataplaneEngine::with_options(CompileOptions {
        verify_ir: true,
        ..CompileOptions::default()
    });
    let compiled = engine
        .compile_ir_json(&wide_schema_json(), "EventEnvelope")
        .expect("compiles EventEnvelope");

    let mut rng = Rng::new(0xBEEF_CAFE_0001_0002);
    let mut jsonl = Vec::new();
    let mut expected_rows = Vec::new();
    for i in 0..160 {
        let (raw, parsed) = gen_event_json(&mut rng, i, false);
        jsonl.extend_from_slice(raw.as_bytes());
        jsonl.push(b'\n');
        expected_rows.push(parsed);
    }

    let (batch, errs) = compiled
        .decode_jsonl_to_arrow_validated(&jsonl, UnknownFields::Refuse)
        .expect("decode valid jsonl");
    assert!(errs.is_empty(), "unexpected errors: {errs:?}");
    assert_eq!(batch.num_rows(), expected_rows.len());

    let id_col = batch
        .column_by_name("id")
        .unwrap()
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    let ts_col = batch
        .column_by_name("createdAt")
        .unwrap()
        .as_any()
        .downcast_ref::<TimestampMicrosecondArray>()
        .unwrap();
    let title_col = batch
        .column_by_name("title")
        .unwrap()
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    let score_col = batch
        .column_by_name("score")
        .unwrap()
        .as_any()
        .downcast_ref::<Int64Array>()
        .unwrap();
    let bigint_col = batch
        .column_by_name("bigInt")
        .unwrap()
        .as_any()
        .downcast_ref::<Int64Array>()
        .unwrap();
    let ratio_col = batch
        .column_by_name("ratio")
        .unwrap()
        .as_any()
        .downcast_ref::<Float64Array>()
        .unwrap();
    let active_col = batch
        .column_by_name("active")
        .unwrap()
        .as_any()
        .downcast_ref::<BooleanArray>()
        .unwrap();
    let addr_col = batch
        .column_by_name("address")
        .unwrap()
        .as_any()
        .downcast_ref::<StructArray>()
        .unwrap();
    let items_col = batch
        .column_by_name("items")
        .unwrap()
        .as_any()
        .downcast_ref::<ListArray>()
        .unwrap();
    let grid_col = batch
        .column_by_name("grid")
        .unwrap()
        .as_any()
        .downcast_ref::<ListArray>()
        .unwrap();

    for (r, val) in expected_rows.iter().enumerate() {
        let obj = val.as_object().unwrap();
        assert_eq!(id_col.value(r), obj["id"].as_str().unwrap());
        assert_eq!(
            ts_col.value(r),
            parse_iso8601_micros(obj["createdAt"].as_str().unwrap()).unwrap()
        );
        assert_eq!(title_col.value(r), obj["title"].as_str().unwrap());
        assert_eq!(score_col.value(r), obj["score"].as_i64().unwrap());

        match obj.get("bigInt").and_then(Value::as_i64) {
            Some(v) => {
                assert!(!bigint_col.is_null(r));
                assert_eq!(bigint_col.value(r), v);
            }
            None => assert!(bigint_col.is_null(r)),
        }

        match obj.get("ratio").and_then(Value::as_f64) {
            Some(v) => {
                assert!(!ratio_col.is_null(r));
                assert!((ratio_col.value(r) - v).abs() < 1e-9);
            }
            None => assert!(ratio_col.is_null(r)),
        }

        assert_eq!(active_col.value(r), obj["active"].as_bool().unwrap());

        // Nested StructArray (`address`)
        match obj.get("address").and_then(Value::as_object) {
            Some(addr) => {
                assert!(!addr_col.is_null(r));
                let city = addr_col
                    .column_by_name("city")
                    .unwrap()
                    .as_any()
                    .downcast_ref::<StringArray>()
                    .unwrap();
                assert_eq!(city.value(r), addr["city"].as_str().unwrap());
                let coords = addr_col
                    .column_by_name("coords")
                    .unwrap()
                    .as_any()
                    .downcast_ref::<StructArray>()
                    .unwrap();
                match addr.get("coords").and_then(Value::as_object) {
                    Some(c) => {
                        assert!(!coords.is_null(r));
                        let lat = coords
                            .column_by_name("lat")
                            .unwrap()
                            .as_any()
                            .downcast_ref::<Float64Array>()
                            .unwrap();
                        assert!((lat.value(r) - c["lat"].as_f64().unwrap()).abs() < 1e-9);
                    }
                    None => assert!(coords.is_null(r)),
                }
            }
            None => assert!(addr_col.is_null(r)),
        }

        // List<Struct> (`items`)
        match obj.get("items").and_then(Value::as_array) {
            Some(items) => {
                assert!(!items_col.is_null(r));
                let list_val = items_col.value(r);
                let structs = list_val.as_any().downcast_ref::<StructArray>().unwrap();
                assert_eq!(structs.len(), items.len());
                let skus = structs
                    .column_by_name("sku")
                    .unwrap()
                    .as_any()
                    .downcast_ref::<StringArray>()
                    .unwrap();
                let qtys = structs
                    .column_by_name("qty")
                    .unwrap()
                    .as_any()
                    .downcast_ref::<Int64Array>()
                    .unwrap();
                for (k, item) in items.iter().enumerate() {
                    assert_eq!(skus.value(k), item["sku"].as_str().unwrap());
                    assert_eq!(qtys.value(k), item["qty"].as_i64().unwrap());
                }
            }
            None => assert!(items_col.is_null(r)),
        }

        // 2D Grid (`List<List<Int64>>`)
        match obj.get("grid").and_then(Value::as_array) {
            Some(rows_v) => {
                assert!(!grid_col.is_null(r));
                let outer = grid_col.value(r);
                let inner_lists = outer.as_any().downcast_ref::<ListArray>().unwrap();
                assert_eq!(inner_lists.len(), rows_v.len());
                for (ri, row_v) in rows_v.iter().enumerate() {
                    let expected_cells = row_v.as_array().unwrap();
                    let cell_arr = inner_lists.value(ri);
                    let ints = cell_arr.as_any().downcast_ref::<Int64Array>().unwrap();
                    assert_eq!(ints.len(), expected_cells.len());
                    for (ci, cell_v) in expected_cells.iter().enumerate() {
                        assert_eq!(ints.value(ci), cell_v.as_i64().unwrap());
                    }
                }
            }
            None => assert!(grid_col.is_null(r)),
        }
    }
}

// ---------------------------------------------------------------------------
// Suite 2: Randomized Filter Predicate JIT Differential Parity
// ---------------------------------------------------------------------------

#[derive(Clone, Debug)]
struct FilterTestRow {
    a: Option<i64>,
    b: Option<i64>,
    x: Option<f64>,
    y: Option<f64>,
    flag1: Option<bool>,
    flag2: Option<bool>,
    s1: Option<String>,
    s2: Option<String>,
    u1: Option<String>,
    u2: Option<String>,
}

impl FilterRowView for FilterTestRow {
    fn is_null(&self, col: usize) -> bool {
        match col {
            0 => self.a.is_none(),
            1 => self.b.is_none(),
            2 => self.x.is_none(),
            3 => self.y.is_none(),
            4 => self.flag1.is_none(),
            5 => self.flag2.is_none(),
            6 => self.s1.is_none(),
            7 => self.s2.is_none(),
            8 => self.u1.is_none(),
            9 => self.u2.is_none(),
            _ => true,
        }
    }

    fn get_i64(&self, col: usize) -> Option<i64> {
        match col {
            0 => self.a,
            1 => self.b,
            _ => None,
        }
    }

    fn get_f64(&self, col: usize) -> Option<f64> {
        match col {
            2 => self.x,
            3 => self.y,
            _ => None,
        }
    }

    fn get_bool(&self, col: usize) -> Option<bool> {
        match col {
            4 => self.flag1,
            5 => self.flag2,
            _ => None,
        }
    }

    fn get_str(&self, col: usize) -> Option<&str> {
        match col {
            6 => self.s1.as_deref(),
            7 => self.s2.as_deref(),
            8 => self.u1.as_deref(),
            9 => self.u2.as_deref(),
            _ => None,
        }
    }

    fn get_uuid(&self, col: usize) -> Option<u128> {
        self.get_str(col).and_then(parse_uuid_u128)
    }
}

fn filter_schema_json() -> String {
    json!({
        "name": "filter-parity",
        "kind": "DB",
        "types": {
            "FilterRow": {
                "name": "FilterRow",
                "role": "DBTable",
                "fields": [
                    {"name": "a", "typeRef": {"name": "Generic.Int64"}},
                    {"name": "b", "typeRef": {"name": "Generic.Int64"}},
                    {"name": "x", "typeRef": {"name": "Generic.Float64"}},
                    {"name": "y", "typeRef": {"name": "Generic.Float64"}},
                    {"name": "flag1", "typeRef": {"name": "boolean"}},
                    {"name": "flag2", "typeRef": {"name": "boolean"}},
                    {"name": "s1", "typeRef": {"name": "string"}},
                    {"name": "s2", "typeRef": {"name": "string"}},
                    {"name": "u1", "typeRef": {"name": "Identity.UUID"}},
                    {"name": "u2", "typeRef": {"name": "Identity.UUID"}}
                ]
            }
        }
    })
    .to_string()
}

fn oracle_ilike(haystack: &str, pattern: &str) -> bool {
    let h: Vec<char> = haystack.to_lowercase().chars().collect();
    let p: Vec<char> = pattern.to_lowercase().chars().collect();
    // Classic DP for Postgres ILIKE (% any run, _ single char, \ escape).
    #[derive(Clone, Copy)]
    enum Tok {
        Any,
        One,
        Lit(char),
    }
    let mut toks = Vec::with_capacity(p.len());
    let mut i = 0;
    while i < p.len() {
        match p[i] {
            '\\' if i + 1 < p.len() => {
                toks.push(Tok::Lit(p[i + 1]));
                i += 2;
            }
            '%' => {
                toks.push(Tok::Any);
                i += 1;
            }
            '_' => {
                toks.push(Tok::One);
                i += 1;
            }
            c => {
                toks.push(Tok::Lit(c));
                i += 1;
            }
        }
    }
    let m = toks.len();
    let n = h.len();
    let mut dp = vec![false; n + 1];
    dp[0] = true;
    for tok in toks {
        let mut next = vec![false; n + 1];
        match tok {
            Tok::Any => {
                let mut seen = false;
                for j in 0..=n {
                    if dp[j] {
                        seen = true;
                    }
                    next[j] = seen;
                }
            }
            Tok::One => {
                next[1..=n].copy_from_slice(&dp[..n]);
            }
            Tok::Lit(ch) => {
                for j in 1..=n {
                    next[j] = dp[j - 1] && h[j - 1] == ch;
                }
            }
        }
        dp = next;
        let _ = m;
    }
    dp[n]
}

fn oracle_cmp_ord<T: PartialOrd>(a: T, op: CmpOp, b: T) -> bool {
    match op {
        CmpOp::Eq => a == b,
        CmpOp::Ne => a != b,
        CmpOp::Gt => a > b,
        CmpOp::Gte => a >= b,
        CmpOp::Lt => a < b,
        CmpOp::Lte => a <= b,
    }
}

fn oracle_cmp_str(lhs: &str, op: StrOp, rhs: &str) -> bool {
    match op {
        StrOp::Eq => lhs == rhs,
        StrOp::Ne => lhs != rhs,
        StrOp::ContainsIgnoreCase => lhs.to_lowercase().contains(&rhs.to_lowercase()),
        StrOp::EqIgnoreCase => lhs.to_lowercase() == rhs.to_lowercase(),
        StrOp::NeIgnoreCase => lhs.to_lowercase() != rhs.to_lowercase(),
        StrOp::Gt => lhs > rhs,
        StrOp::Gte => lhs >= rhs,
        StrOp::Lt => lhs < rhs,
        StrOp::Lte => lhs <= rhs,
        StrOp::Ilike => oracle_ilike(lhs, rhs),
    }
}

fn col_idx(name: &str) -> usize {
    match name {
        "a" => 0,
        "b" => 1,
        "x" => 2,
        "y" => 3,
        "flag1" => 4,
        "flag2" => 5,
        "s1" => 6,
        "s2" => 7,
        "u1" => 8,
        "u2" => 9,
        other => panic!("unknown field {other}"),
    }
}

fn eval_filter_oracle(expr: &FilterExpr, row: &FilterTestRow) -> bool {
    match expr {
        FilterExpr::AllOf(items) => items.iter().all(|e| eval_filter_oracle(e, row)),
        FilterExpr::AnyOf(items) => {
            items.is_empty() || items.iter().any(|e| eval_filter_oracle(e, row))
        }
        FilterExpr::Not(inner) => !eval_filter_oracle(inner, row),
        FilterExpr::IsNull { field, is_null } => row.is_null(col_idx(field)) == *is_null,
        FilterExpr::CmpI64 { field, op, value } => match row.get_i64(col_idx(field)) {
            None => *op == CmpOp::Ne,
            Some(v) => oracle_cmp_ord(v, *op, *value),
        },
        FilterExpr::BetweenI64 { field, lo, hi } => match row.get_i64(col_idx(field)) {
            None => false,
            Some(v) => v >= *lo && v <= *hi,
        },
        FilterExpr::InI64 {
            field,
            values,
            negate,
        } => {
            if values.is_empty() {
                return true;
            }
            match row.get_i64(col_idx(field)) {
                None => *negate,
                Some(v) => values.contains(&v) != *negate,
            }
        }
        FilterExpr::CmpF64 { field, op, value } => match row.get_f64(col_idx(field)) {
            None => *op == CmpOp::Ne,
            Some(v) => oracle_cmp_ord(v, *op, *value),
        },
        FilterExpr::BetweenF64 { field, lo, hi } => match row.get_f64(col_idx(field)) {
            None => false,
            Some(v) => v >= *lo && v <= *hi,
        },
        FilterExpr::EqBool {
            field,
            value,
            negate,
        } => match row.get_bool(col_idx(field)) {
            None => *negate,
            Some(v) => (v == *value) != *negate,
        },
        FilterExpr::CmpStr { field, op, value } => match row.get_str(col_idx(field)) {
            None => matches!(op, StrOp::Ne | StrOp::NeIgnoreCase),
            Some(v) => oracle_cmp_str(v, *op, value),
        },
        FilterExpr::InStr {
            field,
            values,
            negate,
            ignore_case,
        } => {
            if values.is_empty() {
                return true;
            }
            match row.get_str(col_idx(field)) {
                None => *negate,
                Some(v) => {
                    let hit = if *ignore_case {
                        let vl = v.to_lowercase();
                        values.iter().any(|t| t.to_lowercase() == vl)
                    } else {
                        values.iter().any(|t| t == v)
                    };
                    hit != *negate
                }
            }
        }
        FilterExpr::CmpUuid { field, op, value } => match row.get_uuid(col_idx(field)) {
            None => *op == CmpOp::Ne,
            Some(v) => oracle_cmp_ord(v, *op, *value),
        },
        FilterExpr::InUuid {
            field,
            values,
            negate,
        } => {
            if values.is_empty() {
                return true;
            }
            match row.get_uuid(col_idx(field)) {
                None => *negate,
                Some(v) => values.contains(&v) != *negate,
            }
        }
        FilterExpr::CmpColI64 { lhs, op, rhs } => {
            match (row.get_i64(col_idx(lhs)), row.get_i64(col_idx(rhs))) {
                (Some(a), Some(b)) => oracle_cmp_ord(a, *op, b),
                (None, None) => false,
                _ => *op == CmpOp::Ne,
            }
        }
        FilterExpr::CmpColF64 { lhs, op, rhs } => {
            match (row.get_f64(col_idx(lhs)), row.get_f64(col_idx(rhs))) {
                (Some(a), Some(b)) => oracle_cmp_ord(a, *op, b),
                (None, None) => false,
                _ => *op == CmpOp::Ne,
            }
        }
        FilterExpr::CmpColBool { lhs, rhs, negate } => {
            match (row.get_bool(col_idx(lhs)), row.get_bool(col_idx(rhs))) {
                (Some(a), Some(b)) => (a == b) != *negate,
                (None, None) => false,
                _ => *negate,
            }
        }
        FilterExpr::CmpColStr { lhs, op, rhs } => {
            match (row.get_str(col_idx(lhs)), row.get_str(col_idx(rhs))) {
                (Some(a), Some(b)) => oracle_cmp_str(a, *op, b),
                (None, None) => false,
                _ => matches!(op, StrOp::Ne | StrOp::NeIgnoreCase),
            }
        }
    }
}

const UUID_POOL: [&str; 5] = [
    "00000000-0000-0000-0000-000000000001",
    "0190f0e2-7b1c-7d4e-8f00-000000000001",
    "0190f0e2-7b1c-7d4e-8f00-000000000002",
    "7fffffff-ffff-ffff-ffff-ffffffffffff",
    "ffffffff-ffff-ffff-ffff-ffffffffffff",
];

const STR_POOL: [&str; 8] = [
    "",
    "alpha",
    "ALPHA",
    "Beta_100%",
    "gamma\\delta",
    "ÉCOLE",
    "école_test",
    "omega",
];

const ILIKE_PATTERNS: [&str; 7] = [
    "%alp%",
    "alpha",
    "beta\\_100\\%",
    "éco%",
    "____a",
    "gamma\\\\d%",
    "%z%",
];

const INT_POOL: [i64; 8] = [i64::MIN, -100, -1, 0, 1, 42, 100, i64::MAX];
const FLOAT_POOL: [f64; 6] = [-100.5, -1.0, 0.0, 1.5, 42.25, 1000.0];

fn gen_filter_rows(rng: &mut Rng, count: usize) -> Vec<FilterTestRow> {
    let mut rows = Vec::with_capacity(count);
    for _ in 0..count {
        let opt_i = |r: &mut Rng| -> Option<i64> {
            if r.chance(1, 5) {
                None
            } else {
                Some(*r.pick(&INT_POOL))
            }
        };
        let opt_f = |r: &mut Rng| -> Option<f64> {
            if r.chance(1, 5) {
                None
            } else {
                Some(*r.pick(&FLOAT_POOL))
            }
        };
        let opt_b = |r: &mut Rng| -> Option<bool> {
            if r.chance(1, 5) {
                None
            } else {
                Some(r.bool())
            }
        };
        let opt_s = |r: &mut Rng| -> Option<String> {
            if r.chance(1, 5) {
                None
            } else {
                Some((*r.pick(&STR_POOL)).to_owned())
            }
        };
        let opt_u = |r: &mut Rng| -> Option<String> {
            if r.chance(1, 5) {
                None
            } else {
                let s = *r.pick(&UUID_POOL);
                Some(if r.bool() {
                    s.to_uppercase()
                } else {
                    s.to_owned()
                })
            }
        };
        rows.push(FilterTestRow {
            a: opt_i(rng),
            b: opt_i(rng),
            x: opt_f(rng),
            y: opt_f(rng),
            flag1: opt_b(rng),
            flag2: opt_b(rng),
            s1: opt_s(rng),
            s2: opt_s(rng),
            u1: opt_u(rng),
            u2: opt_u(rng),
        });
    }
    rows
}

fn gen_cmp_op(rng: &mut Rng) -> CmpOp {
    *rng.pick(&[
        CmpOp::Eq,
        CmpOp::Ne,
        CmpOp::Gt,
        CmpOp::Gte,
        CmpOp::Lt,
        CmpOp::Lte,
    ])
}

fn gen_str_op(rng: &mut Rng) -> StrOp {
    *rng.pick(&[
        StrOp::Eq,
        StrOp::Ne,
        StrOp::ContainsIgnoreCase,
        StrOp::EqIgnoreCase,
        StrOp::NeIgnoreCase,
        StrOp::Gt,
        StrOp::Gte,
        StrOp::Lt,
        StrOp::Lte,
        StrOp::Ilike,
    ])
}

fn gen_filter_expr(rng: &mut Rng, depth: usize) -> FilterExpr {
    if depth > 0 && rng.chance(2, 5) {
        return match rng.usize(3) {
            0 => {
                let n = rng.usize(4);
                FilterExpr::AllOf((0..n).map(|_| gen_filter_expr(rng, depth - 1)).collect())
            }
            1 => {
                let n = rng.usize(4);
                FilterExpr::AnyOf((0..n).map(|_| gen_filter_expr(rng, depth - 1)).collect())
            }
            _ => FilterExpr::Not(Box::new(gen_filter_expr(rng, depth - 1))),
        };
    }

    match rng.usize(14) {
        0 => {
            let field = *rng.pick(&["a", "b", "x", "flag1", "s1", "u1"]);
            FilterExpr::IsNull {
                field: field.into(),
                is_null: rng.bool(),
            }
        }
        1 => FilterExpr::CmpI64 {
            field: (*rng.pick(&["a", "b"])).into(),
            op: gen_cmp_op(rng),
            value: *rng.pick(&INT_POOL),
        },
        2 => {
            let mut lo = *rng.pick(&INT_POOL);
            let mut hi = *rng.pick(&INT_POOL);
            if lo > hi && rng.chance(3, 4) {
                std::mem::swap(&mut lo, &mut hi);
            }
            FilterExpr::BetweenI64 {
                field: (*rng.pick(&["a", "b"])).into(),
                lo,
                hi,
            }
        }
        3 => {
            let n = rng.usize(5);
            let values = (0..n).map(|_| *rng.pick(&INT_POOL)).collect();
            FilterExpr::InI64 {
                field: (*rng.pick(&["a", "b"])).into(),
                values,
                negate: rng.bool(),
            }
        }
        4 => FilterExpr::CmpF64 {
            field: (*rng.pick(&["x", "y"])).into(),
            op: gen_cmp_op(rng),
            value: *rng.pick(&FLOAT_POOL),
        },
        5 => {
            let mut lo = *rng.pick(&FLOAT_POOL);
            let mut hi = *rng.pick(&FLOAT_POOL);
            if lo > hi {
                std::mem::swap(&mut lo, &mut hi);
            }
            FilterExpr::BetweenF64 {
                field: (*rng.pick(&["x", "y"])).into(),
                lo,
                hi,
            }
        }
        6 => FilterExpr::EqBool {
            field: (*rng.pick(&["flag1", "flag2"])).into(),
            value: rng.bool(),
            negate: rng.bool(),
        },
        7 => {
            let op = gen_str_op(rng);
            let value = if op == StrOp::Ilike {
                (*rng.pick(&ILIKE_PATTERNS)).to_owned()
            } else {
                (*rng.pick(&STR_POOL)).to_owned()
            };
            FilterExpr::CmpStr {
                field: (*rng.pick(&["s1", "s2"])).into(),
                op,
                value,
            }
        }
        8 => {
            let n = rng.usize(4);
            let values = (0..n).map(|_| (*rng.pick(&STR_POOL)).to_owned()).collect();
            FilterExpr::InStr {
                field: (*rng.pick(&["s1", "s2"])).into(),
                values,
                negate: rng.bool(),
                ignore_case: rng.bool(),
            }
        }
        9 => FilterExpr::CmpUuid {
            field: (*rng.pick(&["u1", "u2"])).into(),
            op: gen_cmp_op(rng),
            value: parse_uuid_u128(rng.pick(&UUID_POOL)).unwrap(),
        },
        10 => {
            let n = rng.usize(4);
            let values = (0..n)
                .map(|_| parse_uuid_u128(rng.pick(&UUID_POOL)).unwrap())
                .collect();
            FilterExpr::InUuid {
                field: (*rng.pick(&["u1", "u2"])).into(),
                values,
                negate: rng.bool(),
            }
        }
        11 => FilterExpr::CmpColI64 {
            lhs: "a".into(),
            op: gen_cmp_op(rng),
            rhs: "b".into(),
        },
        12 => {
            if rng.bool() {
                FilterExpr::CmpColF64 {
                    lhs: "x".into(),
                    op: gen_cmp_op(rng),
                    rhs: "y".into(),
                }
            } else {
                FilterExpr::CmpColBool {
                    lhs: "flag1".into(),
                    rhs: "flag2".into(),
                    negate: rng.bool(),
                }
            }
        }
        _ => FilterExpr::CmpColStr {
            lhs: "s1".into(),
            op: gen_str_op(rng),
            rhs: "s2".into(),
        },
    }
}

#[test]
fn concurrent_bindings_share_code_and_keep_all_literals_after_eviction() {
    let engine = DataplaneEngine::new();
    let compiled = engine
        .compile_ir_json(&filter_schema_json(), "FilterRow")
        .unwrap();
    let plan = compiled.plan();
    let rows: Vec<_> = UUID_POOL
        .iter()
        .enumerate()
        .map(|(i, uuid)| FilterTestRow {
            a: Some(i64::MIN + i as i64),
            b: (i % 2 == 0).then_some(1),
            x: Some(i as f64 + 0.25),
            y: None,
            flag1: Some(i % 2 == 0),
            flag2: None,
            s1: Some(format!("name-{i}")),
            s2: None,
            u1: Some((*uuid).to_owned()),
            u2: None,
        })
        .collect();
    let expression = |row: &FilterTestRow| {
        let a = row.a.unwrap();
        let x = row.x.unwrap();
        let uuid = row.get_uuid(8).unwrap();
        let name = row.s1.clone().unwrap();
        FilterExpr::AllOf(vec![
            FilterExpr::CmpI64 {
                field: "a".into(),
                op: CmpOp::Eq,
                value: a,
            },
            FilterExpr::BetweenI64 {
                field: "a".into(),
                lo: a,
                hi: a,
            },
            FilterExpr::InI64 {
                field: "a".into(),
                values: vec![0, a],
                negate: false,
            },
            FilterExpr::BetweenF64 {
                field: "x".into(),
                lo: x,
                hi: x,
            },
            FilterExpr::CmpF64 {
                field: "x".into(),
                op: CmpOp::Eq,
                value: x,
            },
            FilterExpr::EqBool {
                field: "flag1".into(),
                value: row.flag1.unwrap(),
                negate: false,
            },
            FilterExpr::IsNull {
                field: "b".into(),
                is_null: row.b.is_none(),
            },
            FilterExpr::CmpStr {
                field: "s1".into(),
                op: StrOp::Eq,
                value: name.clone(),
            },
            FilterExpr::InStr {
                field: "s1".into(),
                values: vec!["other".into(), name],
                negate: false,
                ignore_case: false,
            },
            FilterExpr::CmpUuid {
                field: "u1".into(),
                op: CmpOp::Eq,
                value: uuid,
            },
            FilterExpr::InUuid {
                field: "u1".into(),
                values: vec![0, uuid],
                negate: false,
            },
        ])
    };
    let start = std::sync::Barrier::new(rows.len());
    let kernels = std::thread::scope(|scope| {
        let handles: Vec<_> = rows
            .iter()
            .map(|row| {
                scope.spawn(|| {
                    let expr = expression(row);
                    start.wait();
                    let kernel = engine.compile_filter(plan, &expr).unwrap();
                    assert!(kernel.eval_row(row));
                    kernel
                })
            })
            .collect();
        handles
            .into_iter()
            .map(|h| h.join().unwrap())
            .collect::<Vec<_>>()
    });
    assert_eq!(engine.cached_filters(), 1);
    engine.clear_cache();
    assert_eq!(engine.cached_filters(), 0);
    drop(engine);
    for (i, kernel) in kernels.iter().enumerate() {
        for (j, row) in rows.iter().enumerate() {
            assert_eq!(kernel.eval_row(row), i == j);
        }
    }
}

#[test]
fn randomized_filter_predicates_match_reference_oracle() {
    let engine = DataplaneEngine::with_options(CompileOptions {
        verify_ir: true,
        ..CompileOptions::default()
    });
    let compiled_type = engine
        .compile_ir_json(&filter_schema_json(), "FilterRow")
        .expect("compiles FilterRow");

    let mut rng = Rng::new(0xF117_E400_C0DE_9999);
    let rows = gen_filter_rows(&mut rng, 64);

    #[cfg(feature = "arrow")]
    let batch = {
        let mut jsonl = Vec::new();
        for row in &rows {
            let line = json!({
                "a": row.a,
                "b": row.b,
                "x": row.x,
                "y": row.y,
                "flag1": row.flag1,
                "flag2": row.flag2,
                "s1": row.s1,
                "s2": row.s2,
                "u1": row.u1,
                "u2": row.u2,
            })
            .to_string();
            jsonl.extend_from_slice(line.as_bytes());
            jsonl.push(b'\n');
        }
        compiled_type
            .decode_jsonl_to_arrow(&jsonl)
            .expect("decode FilterRow jsonl")
    };

    for idx in 0..300 {
        let expr = gen_filter_expr(&mut rng, 2);
        // Round-trip FilterExpr through JSON serde on every 10th iteration too.
        let expr = if idx % 10 == 0 {
            let encoded = serde_json::to_string(&expr).expect("serialize FilterExpr");
            serde_json::from_str(&encoded).expect("deserialize FilterExpr")
        } else {
            expr
        };
        let kernel = engine
            .compile_filter(compiled_type.plan(), &expr)
            .unwrap_or_else(|e| panic!("filter {idx} failed to compile: {e}\nexpr={expr:?}"));

        let mut want_mask = Vec::with_capacity(rows.len());
        for (r, row) in rows.iter().enumerate() {
            let want = eval_filter_oracle(&expr, row);
            let got = kernel.eval_row(row);
            assert_eq!(
                got, want,
                "FilterRowView parity mismatch on expr #{idx}, row #{r}\nexpr={expr:?}\nrow={row:?}"
            );
            want_mask.push(want);
        }

        #[cfg(feature = "arrow")]
        {
            let arrow_mask = kernel.filter_record_batch(&batch);
            assert_eq!(arrow_mask.len(), rows.len());
            for (r, &want) in want_mask.iter().enumerate() {
                assert_eq!(
                    arrow_mask.value(r),
                    want,
                    "Arrow filter_record_batch parity mismatch on expr #{idx}, row #{r}\nexpr={expr:?}\nrow={:?}",
                    rows[r]
                );
            }
            if idx % 15 == 0 {
                let compacted = kernel
                    .compact_record_batch(&batch)
                    .expect("compact_record_batch");
                let expected_kept: Vec<usize> = want_mask
                    .iter()
                    .enumerate()
                    .filter_map(|(r, &keep)| keep.then_some(r))
                    .collect();
                assert_eq!(compacted.num_rows(), expected_kept.len());
                let a_col = compacted
                    .column_by_name("a")
                    .unwrap()
                    .as_any()
                    .downcast_ref::<Int64Array>()
                    .unwrap();
                for (out_r, &src_r) in expected_kept.iter().enumerate() {
                    match rows[src_r].a {
                        Some(v) => {
                            assert!(!a_col.is_null(out_r));
                            assert_eq!(a_col.value(out_r), v);
                        }
                        None => assert!(a_col.is_null(out_r)),
                    }
                }
            }
        }
    }
}

// ---------------------------------------------------------------------------
// Suite 3: Randomized Exploded Child-Table Pipeline Differential Parity
// ---------------------------------------------------------------------------

#[cfg(feature = "arrow")]
#[test]
#[allow(clippy::cognitive_complexity)]
fn randomized_exploded_child_table_pipeline_matches_oracle() {
    let schema = json!({
        "name": "explode-parity",
        "kind": "DB",
        "types": {
            "Item": {
                "name": "Item",
                "role": "Embedded",
                "fields": [
                    {"name": "sku", "typeRef": {"name": "string"}, "required": true},
                    {"name": "qty", "typeRef": {"name": "Generic.Int64"}, "required": true, "validateMin": 1}
                ]
            },
            "Note": {
                "name": "Note",
                "role": "Embedded",
                "fields": [
                    {"name": "author", "typeRef": {"name": "string"}, "required": true},
                    {"name": "body", "typeRef": {"name": "string"}}
                ]
            },
            "Order": {
                "name": "Order",
                "role": "DBTable",
                "fields": [
                    {"name": "orderId", "typeRef": {"name": "Identity.UUID"}, "required": true},
                    {"name": "customer", "typeRef": {"name": "string"}, "required": true},
                    {"name": "items", "typeRef": {"name": "Item", "isArray": true}},
                    {"name": "notes", "typeRef": {"name": "Note", "isArray": true}}
                ]
            }
        }
    })
    .to_string();

    let engine = DataplaneEngine::with_options(CompileOptions {
        verify_ir: true,
        ..CompileOptions::default()
    });
    let mut notes_spec = ChildTableSpec::new("notes", "order_notes", "orderId");
    notes_spec.parent_key_column.clear(); // tests default `_parent_<key>` normalization
    let specs = vec![
        ChildTableSpec::new("items", "order_items", "orderId"),
        notes_spec,
    ];
    let doc: SchemaDocument = serde_json::from_str(&schema).expect("parse IR schema");
    let plan = TypePlan::from_ir_schema(&doc, "Order").expect("build Order plan");
    let pipeline = engine
        .compile_exploded_pipeline(plan, &specs)
        .expect("compiles multi-child exploded pipeline");

    let mut rng = Rng::new(0xE0C1_0DE5_2026_0001);
    let mut jsonl = Vec::new();
    let mut oracle_parents: Vec<(String, String)> = Vec::new();
    let mut oracle_items: Vec<(String, String, i64)> = Vec::new();
    let mut oracle_notes: Vec<(String, String, Option<String>)> = Vec::new();
    let mut expected_error_rows: BTreeSet<usize> = BTreeSet::new();

    for i in 0..150 {
        let oid = format!("550e8400-e29b-41d4-a716-{:012x}", i + 1);
        let cust = format!("cust-{i}");
        let mut fields: Vec<(&str, String)> = Vec::new();
        let mut row_invalid = false;

        fields.push(("orderId", format!("\"{oid}\"")));
        fields.push(("customer", format!("\"{cust}\"")));

        // items (0..=4)
        let mut items_vec = Vec::new();
        match rng.usize(4) {
            0 => {}
            1 => fields.push(("items", "null".into())),
            2 => fields.push(("items", "[]".into())),
            _ => {
                let n = 1 + rng.usize(4);
                let mut arr = Vec::with_capacity(n);
                for k in 0..n {
                    let qty = if rng.chance(1, 25) {
                        row_invalid = true;
                        0
                    } else {
                        1 + rng.usize(20) as i64
                    };
                    let sku = format!("S-{i}-{k}");
                    arr.push(format!("{{\"qty\":{qty},\"sku\":\"{sku}\"}}"));
                    items_vec.push((sku, qty));
                }
                fields.push(("items", format!("[{}]", arr.join(","))));
            }
        }

        // notes (0..=3)
        let mut notes_vec = Vec::new();
        match rng.usize(3) {
            0 => {}
            1 => fields.push(("notes", "[]".into())),
            _ => {
                let n = 1 + rng.usize(3);
                let mut arr = Vec::with_capacity(n);
                for k in 0..n {
                    let author = format!("auth-{k}");
                    let body = if rng.bool() {
                        Some(format!("note-{i}-{k}"))
                    } else {
                        None
                    };
                    match &body {
                        Some(b) => {
                            arr.push(format!("{{\"author\":\"{author}\",\"body\":\"{b}\"}}"))
                        }
                        None => arr.push(format!("{{\"author\":\"{author}\"}}")),
                    }
                    notes_vec.push((author, body));
                }
                fields.push(("notes", format!("[{}]", arr.join(","))));
            }
        }

        // Shuffle key order so `items` and `notes` frequently appear BEFORE `orderId`!
        rng.shuffle(&mut fields);
        let body = fields
            .iter()
            .map(|(k, v)| format!("\"{k}\":{v}"))
            .collect::<Vec<_>>()
            .join(",");
        jsonl.extend_from_slice(format!("{{{body}}}\n").as_bytes());

        oracle_parents.push((oid.clone(), cust));
        for (sku, qty) in items_vec {
            oracle_items.push((oid.clone(), sku, qty));
        }
        for (author, body) in notes_vec {
            oracle_notes.push((oid.clone(), author, body));
        }
        if row_invalid {
            expected_error_rows.insert(i);
        }
    }

    let (set, row_errs) = pipeline
        .decode_jsonl_validated(&jsonl, UnknownFields::Refuse)
        .expect("decode exploded jsonl");

    let got_error_rows: BTreeSet<usize> = row_errs.iter().map(|(r, _)| *r).collect();
    assert_eq!(got_error_rows, expected_error_rows);

    // Verify parent batch parity.
    assert_eq!(set.parent.num_rows(), oracle_parents.len());
    let p_oid = set
        .parent
        .column_by_name("orderId")
        .unwrap()
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    let p_cust = set
        .parent
        .column_by_name("customer")
        .unwrap()
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    for (r, (oid, cust)) in oracle_parents.iter().enumerate() {
        assert_eq!(p_oid.value(r), oid);
        assert_eq!(p_cust.value(r), cust);
    }

    // Verify child batch 1 (`order_items`) FK propagation + values.
    let items_batch = set
        .children
        .get("order_items")
        .expect("order_items child batch");
    assert_eq!(items_batch.num_rows(), oracle_items.len());
    let fk = items_batch
        .column_by_name("_parent_orderId")
        .unwrap()
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    let sku = items_batch
        .column_by_name("sku")
        .unwrap()
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    let qty = items_batch
        .column_by_name("qty")
        .unwrap()
        .as_any()
        .downcast_ref::<Int64Array>()
        .unwrap();
    for (r, (w_oid, w_sku, w_qty)) in oracle_items.iter().enumerate() {
        assert_eq!(fk.value(r), w_oid, "order_items FK mismatch at row {r}");
        assert_eq!(sku.value(r), w_sku);
        assert_eq!(qty.value(r), *w_qty);
    }

    // Verify child batch 2 (`order_notes`) FK propagation + nullable column.
    let notes_batch = set
        .children
        .get("order_notes")
        .expect("order_notes child batch");
    assert_eq!(notes_batch.num_rows(), oracle_notes.len());
    let n_fk = notes_batch
        .column_by_name("_parent_orderId")
        .unwrap()
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    let n_author = notes_batch
        .column_by_name("author")
        .unwrap()
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    let n_body = notes_batch
        .column_by_name("body")
        .unwrap()
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    for (r, (w_oid, w_author, w_body)) in oracle_notes.iter().enumerate() {
        assert_eq!(n_fk.value(r), w_oid, "order_notes FK mismatch at row {r}");
        assert_eq!(n_author.value(r), w_author);
        match w_body {
            Some(b) => {
                assert!(!n_body.is_null(r));
                assert_eq!(n_body.value(r), b);
            }
            None => assert!(n_body.is_null(r)),
        }
    }

    assert_eq!(set.parent.num_rows(), 150);
}

#[cfg(feature = "arrow")]
#[test]
fn duplicate_keys_preserve_streaming_arrow_column_alignment() {
    let engine = DataplaneEngine::with_options(CompileOptions {
        verify_ir: true,
        ..CompileOptions::default()
    });
    let compiled = engine
        .compile_ir_json(&wide_schema_json(), "EventEnvelope")
        .expect("compiles EventEnvelope");
    // Row 0 has duplicate `score` and `title`; streaming ArrowBatchSink keeps
    // first-write-wins without misaligning column lengths on subsequent rows.
    let jsonl = concat!(
        r#"{"id":"550e8400-e29b-41d4-a716-000000000001","createdAt":"2026-01-01T00:00:00Z","email":"a@example.org","title":"first","title":"second","tier":"FREE","score":10,"score":99,"active":true}"#,
        "\n",
        r#"{"id":"550e8400-e29b-41d4-a716-000000000002","createdAt":"2026-01-01T00:00:00Z","email":"b@example.org","title":"row-two","tier":"PRO","score":20,"active":false}"#,
        "\n",
    );
    let (batch, errs) = compiled
        .decode_jsonl_to_arrow_validated(jsonl.as_bytes(), UnknownFields::Refuse)
        .expect("decode duplicate-key jsonl");
    assert!(errs.is_empty(), "{errs:?}");
    assert_eq!(batch.num_rows(), 2);
    let scores = batch
        .column_by_name("score")
        .unwrap()
        .as_any()
        .downcast_ref::<Int64Array>()
        .unwrap();
    let titles = batch
        .column_by_name("title")
        .unwrap()
        .as_any()
        .downcast_ref::<StringArray>()
        .unwrap();
    assert_eq!(scores.len(), 2);
    assert_eq!(scores.value(0), 10);
    assert_eq!(scores.value(1), 20);
    assert_eq!(titles.value(0), "first");
    assert_eq!(titles.value(1), "row-two");
}
