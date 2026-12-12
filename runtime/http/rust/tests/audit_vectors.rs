use std::path::Path;

use serde_json::Value;
use superschematic_http_runtime::audit::{
    canonical_json, compute_entry_hash, parse_ed25519_public_key, verify_export, verify_receipt,
    AuditSigner, ChainExportBundle, DecisionReceipt,
};

#[test]
fn http_runtime_matches_shared_audit_vectors_byte_for_byte() {
    let path = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../../testdata/audit_vectors.json");
    let raw = std::fs::read_to_string(&path).expect("read testdata/audit_vectors.json");
    let doc: Value = serde_json::from_str(&raw).expect("parse testdata/audit_vectors.json");

    for case in doc["canonicalJson"].as_array().unwrap() {
        let got = canonical_json(&case["input"]).unwrap();
        assert_eq!(got, case["expected"].as_str().unwrap());
    }

    for case in doc["entryHashes"].as_array().unwrap() {
        let scope = case["scopeId"].as_str().unwrap();
        let seq = case["seq"].as_i64().unwrap();
        let prev = case["prevHash"].as_str().unwrap();
        let micros = case["createdAtMicros"].as_i64().unwrap();
        let got_canon = canonical_json(&case["payload"]).unwrap();
        assert_eq!(got_canon, case["canonicalPayload"].as_str().unwrap());
        let got_hash = compute_entry_hash(scope, seq, prev, micros, &got_canon);
        assert_eq!(got_hash, case["entryHash"].as_str().unwrap());
    }

    let seed_hex = doc["signing"]["seedHex"].as_str().unwrap();
    let signer = AuditSigner::parse(seed_hex).unwrap();
    assert_eq!(signer.key_id(), doc["signing"]["keyId"].as_str().unwrap());
    let pub_bytes =
        parse_ed25519_public_key(doc["signing"]["publicKeyPem"].as_str().unwrap()).unwrap();
    assert_eq!(pub_bytes, signer.public_key_bytes());

    let receipt: DecisionReceipt = serde_json::from_value(doc["receipt"].clone()).unwrap();
    verify_receipt(&receipt, Some(&pub_bytes)).unwrap();

    let bundle: ChainExportBundle = serde_json::from_value(doc["exportBundle"].clone()).unwrap();
    verify_export(&bundle, Some(&pub_bytes)).unwrap();
}

// A timestamp whose month, day, hour, minute or second is out of its range
// is refused, as the engine's audit crate refuses it, rather than read as
// some other instant (or, for day 00, underflowing the calendar maths).
#[test]
fn parse_utc_micros_refuses_a_field_out_of_its_range() {
    use superschematic_http_runtime::audit::parse_utc_micros;
    assert!(parse_utc_micros("2026-12-11T23:59:60Z").is_ok());
    for bad in [
        "2026-00-10T00:00:00Z",
        "2026-13-10T00:00:00Z",
        "2026-02-00T00:00:00Z",
        "2026-02-32T00:00:00Z",
        "2026-02-10T24:00:00Z",
        "2026-02-10T00:60:00Z",
        "2026-02-10T00:00:61Z",
    ] {
        assert!(parse_utc_micros(bad).is_err(), "{bad} parsed");
    }
}
