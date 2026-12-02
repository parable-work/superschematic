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
    assert_object_contains_symbols(
        &arm64_art.object_bytes,
        &[&arm64_art.dispatch_symbol, &arm64_art.decode_row_symbol],
    );
}
