//! Pure, zero-I/O tamper-evident hash chaining and signed decision receipt core (#925).
//!
//! Implements deterministic canonical JSON, length-prefixed TLV SHA-256 entry
//! hashing (`HASH_VERSION = 2`), microsecond storage-precision truncation
//! (`to_storage_precision`) matching Postgres `TIMESTAMPTZ`, chain verification,
//! and (on native targets) Ed25519 checkpoint and decision receipt signing and
//! offline verification.

#[doc(inline)]
pub use superschematic_schema_runtime::audit::*;

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::{json, Value};

    #[test]
    fn canonical_json_sorts_keys_and_escapes_cleanly() {
        let value = json!({
            "z": 1,
            "a": { "d": true, "b": null, "c": "hello\n<world>&\"\\" },
            "m": [3, 2, 1]
        });
        assert_eq!(
            canonical_json(&value).unwrap(),
            r#"{"a":{"b":null,"c":"hello\n<world>&\"\\","d":true},"m":[3,2,1],"z":1}"#
        );
    }

    #[test]
    fn timestamp_parser_checks_calendar_and_zone_before_hashing() {
        assert_eq!(
            parse_utc_micros("1970-01-01 00:59:59.9999999999+01").unwrap(),
            -1
        );
        for invalid in [
            "2026-02-29T01:00:00Z",
            "2026-02-28T23:59:59+24:00",
            "2026-02-28T23:59:59+01:60",
            "2026-02-28T23:59:5\u{20ac}Z",
        ] {
            assert_eq!(
                parse_utc_micros(invalid),
                Err(AuditError::InvalidTimestamp(invalid.to_owned()))
            );
        }
    }

    #[test]
    fn storage_precision_truncates_nanoseconds() {
        let micros = to_storage_precision(1_735_689_600, 123_456_789);
        assert_eq!(micros, 1_735_689_600_123_456);
        let formatted = format_utc_micros(micros);
        assert_eq!(formatted, "2025-01-01T00:00:00.123456Z");
        assert_eq!(parse_utc_micros(&formatted).unwrap(), micros);
        assert_eq!(
            parse_utc_micros("2025-01-01T00:00:00.123456789Z").unwrap(),
            micros
        );
    }

    #[test]
    fn verify_chain_detects_tampering_reordering_deletion_and_scope_lift() {
        let scope = "ws-alpha";
        let t1 = 1_735_689_600_000_000;
        let t2 = 1_735_689_601_000_000;
        let t3 = 1_735_689_602_000_000;
        let p1 = json!({"action": "create", "target": "doc-1"});
        let p2 = json!({"action": "approve", "target": "doc-1"});
        let p3 = json!({"action": "release", "target": "doc-1"});

        let h1 = compute_entry_hash_value(scope, 1, GENESIS_HASH, t1, &p1).unwrap();
        let h2 = compute_entry_hash_value(scope, 2, &h1, t2, &p2).unwrap();
        let h3 = compute_entry_hash_value(scope, 3, &h2, t3, &p3).unwrap();

        let chain = vec![
            ChainEntry {
                scope_id: scope.into(),
                seq: 1,
                prev_hash: GENESIS_HASH.into(),
                entry_hash: h1.clone(),
                created_at_micros: t1,
                payload: p1,
            },
            ChainEntry {
                scope_id: scope.into(),
                seq: 2,
                prev_hash: h1,
                entry_hash: h2.clone(),
                created_at_micros: t2,
                payload: p2,
            },
            ChainEntry {
                scope_id: scope.into(),
                seq: 3,
                prev_hash: h2,
                entry_hash: h3.clone(),
                created_at_micros: t3,
                payload: p3,
            },
        ];

        let res = verify_chain(&chain, &VerifyChainOptions::default()).unwrap();
        assert_eq!(res.entry_count, 3);
        assert_eq!(res.head_seq, 3);
        assert_eq!(res.head_hash, h3);

        // 1. Modify payload of seq 2.
        let mut modified = chain.clone();
        modified[1].payload = json!({"action": "tampered", "target": "doc-1"});
        assert!(matches!(
            verify_chain(&modified, &VerifyChainOptions::default()),
            Err(AuditError::EntryHashMismatch { scope_id, seq: 2, .. }) if scope_id == scope
        ));

        // 2. Reorder seq 2 and seq 3.
        let mut reordered = chain.clone();
        reordered.swap(1, 2);
        assert!(matches!(
            verify_chain(&reordered, &VerifyChainOptions::default()),
            Err(AuditError::SequenceMismatch { scope_id, expected_seq: 2, actual_seq: 3 }) if scope_id == scope
        ));

        // 3. Delete middle row (seq 2).
        let deleted = vec![chain[0].clone(), chain[2].clone()];
        assert!(matches!(
            verify_chain(&deleted, &VerifyChainOptions::default()),
            Err(AuditError::SequenceMismatch { scope_id, expected_seq: 2, actual_seq: 3 }) if scope_id == scope
        ));

        // 4. Cross-scope lift: copy entry into ws-beta keeping hash.
        let mut lifted = vec![chain[0].clone()];
        lifted[0].scope_id = "ws-beta".into();
        assert!(matches!(
            verify_chain(
                &lifted,
                &VerifyChainOptions {
                    expected_scope_id: Some("ws-beta".into()),
                    ..Default::default()
                }
            ),
            Err(AuditError::EntryHashMismatch { scope_id, seq: 1, .. }) if scope_id == "ws-beta"
        ));
    }

    #[test]
    fn shared_cross_language_vectors_match_byte_for_byte() {
        let raw = include_str!("../../../../../testdata/audit_vectors.json");
        let doc: Value = serde_json::from_str(raw).expect("parse audit_vectors.json");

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

        #[cfg(not(target_arch = "wasm32"))]
        check_signatures(&doc);
    }

    #[cfg(not(target_arch = "wasm32"))]
    fn check_signatures(doc: &Value) {
        let seed_hex = doc["signing"]["seedHex"].as_str().unwrap();
        let signer = AuditSigner::parse(seed_hex).unwrap();
        assert_eq!(signer.key_id(), doc["signing"]["keyId"].as_str().unwrap());
        let pub_bytes =
            parse_ed25519_public_key(doc["signing"]["publicKeyPem"].as_str().unwrap()).unwrap();
        assert_eq!(pub_bytes, signer.public_key_bytes());

        let receipt: DecisionReceipt = serde_json::from_value(doc["receipt"].clone()).unwrap();
        verify_receipt(&receipt, Some(&pub_bytes)).unwrap();

        let bundle: ChainExportBundle =
            serde_json::from_value(doc["exportBundle"].clone()).unwrap();
        verify_export(&bundle, Some(&pub_bytes)).unwrap();
    }
}
