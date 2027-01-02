//! Tests for ahead-of-time native `.o` emission via `cranelift-object`.

#![cfg(feature = "aot")]

use object::{Object, ObjectSymbol};
use serde_json::json;
use superschematic_dataplane_jit::{CompileOptions, DataplaneEngine, SchemaDocument, TypePlan};

fn sample_plan() -> TypePlan {
    let schema = json!({
        "name": "aot-fixture",
        "kind": "DB",
        "types": {
            "OrderRow": {
                "name": "OrderRow",
                "fields": [
                    {"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": true},
                    {"name": "totalCents", "typeRef": {"name": "Generic.Int64"}, "required": true, "validateMin": 0},
                    {"name": "paid", "typeRef": {"name": "boolean"}, "required": true},
                    {"name": "score", "typeRef": {"name": "number"}, "validateMax": 0.5},
                    {"name": "meta", "typeRef": {"name": "Generic.JSON"}}
                ]
            }
        }
    });
    let doc: SchemaDocument = serde_json::from_value(schema).unwrap();
    TypePlan::from_ir_schema(&doc, "OrderRow").unwrap()
}

fn assert_object_contains_symbols(bytes: &[u8], expected: &[&str]) {
    let obj = object::File::parse(bytes).expect("valid ELF/Mach-O/COFF object file");
    let names: Vec<String> = obj
        .symbols()
        .filter_map(|sym| sym.name().ok().map(str::to_owned))
        .collect();
    for sym in expected {
        // Mach-O prepends `_` to C symbol names while ELF keeps them bare.
        let found = names
            .iter()
            .any(|n| n == sym || n.strip_prefix('_') == Some(*sym));
        assert!(
            found,
            "missing expected symbol {sym:?} in emitted object symbols: {names:?}"
        );
    }
}

#[test]
fn emits_valid_host_and_cross_compiled_native_objects() {
    let plan = sample_plan();
    let engine = DataplaneEngine::with_options(CompileOptions {
        opt_level: "speed",
        verify_ir: true,
        capture_clif: true,
    });

    // Host ISA (.o Mach-O on macOS ARM64 or ELF on Linux).
    let host_art = engine.emit_object(&plan, None).unwrap();
    assert!(!host_art.object_bytes.is_empty());
    assert!(host_art.clif_ir.contains("ss_dispatch_orderrow"));
    assert_object_contains_symbols(
        &host_art.object_bytes,
        &[&host_art.dispatch_symbol, &host_art.decode_row_symbol],
    );

    // Cross-compile to Linux x86_64 ELF.
    let x64_art = engine
        .emit_object(&plan, Some("x86_64-unknown-linux-gnu"))
        .unwrap();
    assert_eq!(&x64_art.object_bytes[..4], b"\x7fELF");
    assert_object_contains_symbols(
        &x64_art.object_bytes,
        &[&x64_art.dispatch_symbol, &x64_art.decode_row_symbol],
    );

    // Cross-compile to Linux aarch64 ELF.
    let arm64_art = engine
        .emit_object(&plan, Some("aarch64-unknown-linux-gnu"))
        .unwrap();
    assert_eq!(&arm64_art.object_bytes[..4], b"\x7fELF");
    // AOT must import the same primitive helpers under their C names on both ISAs.
    for object in [&x64_art.object_bytes, &arm64_art.object_bytes] {
        assert_object_contains_symbols(
            object,
            &[
                "ss_rt_emit_i64",
                "ss_rt_emit_f64",
                "ss_rt_emit_bool",
                "ss_rt_record_i64_min",
                "ss_rt_record_f64_max",
            ],
        );
    }

    assert_object_contains_symbols(
        &arm64_art.object_bytes,
        &[&arm64_art.dispatch_symbol, &arm64_art.decode_row_symbol],
    );
}

#[test]
fn emits_nested_struct_dispatcher_symbols_in_object() {
    let schema = json!({
        "name": "nested-aot-fixture",
        "kind": "DB",
        "types": {
            "GeoCoord": {
                "name": "GeoCoord",
                "role": "EmbeddedStruct",
                "fields": [
                    {"name": "lat", "typeRef": {"name": "Generic.Float64"}, "required": true},
                    {"name": "lng", "typeRef": {"name": "Generic.Float64"}, "required": true}
                ]
            },
            "Actor": {
                "name": "Actor",
                "role": "EmbeddedStruct",
                "fields": [
                    {"name": "id", "typeRef": {"name": "string"}, "required": true},
                    {"name": "home", "typeRef": {"name": "GeoCoord"}}
                ]
            },
            "Target": {
                "name": "Target",
                "role": "EmbeddedStruct",
                "fields": [
                    {"name": "kind", "typeRef": {"name": "string"}, "required": true},
                    {"name": "coord", "typeRef": {"name": "GeoCoord"}}
                ]
            },
            "Envelope": {
                "name": "Envelope",
                "role": "DBTable",
                "fields": [
                    {"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": true},
                    {"name": "actor", "typeRef": {"name": "Actor"}},
                    {"name": "targets", "typeRef": {"name": "Target", "isArray": true}}
                ]
            }
        }
    });
    let doc: SchemaDocument = serde_json::from_value(schema).unwrap();
    let plan = TypePlan::from_ir_schema(&doc, "Envelope").unwrap();
    let engine = DataplaneEngine::with_options(CompileOptions {
        opt_level: "speed",
        verify_ir: true,
        capture_clif: true,
    });

    let art = engine
        .emit_object(&plan, Some("x86_64-unknown-linux-gnu"))
        .unwrap();
    // GeoCoord is referenced twice (Actor.home and Target.coord) and should be deduplicated by schema hash.
    assert_eq!(art.nested_dispatch_symbols.len(), 3);
    let mut expected: Vec<&str> = vec![&art.dispatch_symbol, &art.decode_row_symbol];
    for sym in &art.nested_dispatch_symbols {
        expected.push(sym.as_str());
    }
    assert_object_contains_symbols(&art.object_bytes, &expected);
}

#[test]
fn aot_cli_emits_object_archive_header_clif_and_manifest() {
    use std::fs;
    use std::process::Command;

    let tmp = std::env::temp_dir().join(format!("ss_dp_aot_cli_test_{}", std::process::id()));
    let _ = fs::remove_dir_all(&tmp);
    fs::create_dir_all(&tmp).unwrap();

    let schema_path = tmp.join("schema.json");
    let schema = json!({
        "name": "cli-fixture",
        "kind": "DB",
        "types": {
            "Addr": {
                "name": "Addr",
                "role": "EmbeddedStruct",
                "fields": [
                    {"name": "city", "typeRef": {"name": "string"}, "required": true}
                ]
            },
            "Invoice": {
                "name": "Invoice",
                "role": "DBTable",
                "fields": [
                    {"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": true},
                    {"name": "cents", "typeRef": {"name": "Generic.Int64"}, "required": true, "validateMin": 0},
                    {"name": "addr", "typeRef": {"name": "Addr"}}
                ]
            }
        }
    });
    fs::write(&schema_path, schema.to_string()).unwrap();

    let obj_path = tmp.join("invoice.o");
    let archive_path = tmp.join("libinvoice.a");
    let header_path = tmp.join("invoice.h");
    let clif_path = tmp.join("invoice.clif");

    let bin = env!("CARGO_BIN_EXE_superschematic-dataplane-aot");
    let output = Command::new(bin)
        .args([
            "--ir",
            schema_path.to_str().unwrap(),
            "--type",
            "Invoice",
            "--output",
            obj_path.to_str().unwrap(),
            "--archive",
            archive_path.to_str().unwrap(),
            "--header",
            header_path.to_str().unwrap(),
            "--emit-clif",
            clif_path.to_str().unwrap(),
            "--target",
            "x86_64-unknown-linux-gnu",
            "--json",
        ])
        .output()
        .expect("run superschematic-dataplane-aot");

    assert!(
        output.status.success(),
        "AOT CLI failed: stderr={}",
        String::from_utf8_lossy(&output.stderr)
    );
    let manifest: serde_json::Value =
        serde_json::from_slice(&output.stdout).expect("valid JSON manifest");
    assert_eq!(manifest["type"], "Invoice");
    assert_eq!(manifest["target"], "x86_64-unknown-linux-gnu");
    let dispatch_sym = manifest["dispatchSymbol"].as_str().unwrap();
    let decode_sym = manifest["decodeRowSymbol"].as_str().unwrap();
    let nested_syms: Vec<&str> = manifest["nestedDispatchSymbols"]
        .as_array()
        .unwrap()
        .iter()
        .map(|v| v.as_str().unwrap())
        .collect();
    assert_eq!(nested_syms.len(), 1);

    let obj_bytes = fs::read(&obj_path).unwrap();
    assert_eq!(&obj_bytes[..4], b"\x7fELF");
    assert_object_contains_symbols(&obj_bytes, &[dispatch_sym, decode_sym, nested_syms[0]]);

    let archive_bytes = fs::read(&archive_path).unwrap();
    assert!(archive_bytes.starts_with(b"!<arch>\n"));
    assert_eq!(&archive_bytes[68..72], b"\x7fELF");

    let header = fs::read_to_string(&header_path).unwrap();
    assert!(header.contains(dispatch_sym));
    assert!(header.contains(decode_sym));
    assert!(header.contains(nested_syms[0]));

    let clif = fs::read_to_string(&clif_path).unwrap();
    assert!(clif.contains(dispatch_sym));

    let _ = fs::remove_dir_all(&tmp);
}
