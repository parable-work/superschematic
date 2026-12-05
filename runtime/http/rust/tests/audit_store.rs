#![cfg(feature = "sqlite")]

use serde_json::json;
use superschematic_http_runtime::audit::{
    build_version_graph_release_receipt, verify_export, verify_receipt, AuditError, AuditSigner,
    VersionGraphReleaseReceiptInput,
};
use superschematic_http_runtime::audit_store::sqlite::{
    append_audit_chain, export_audit_chain, persist_decision_receipt, verify_audit_chain,
};

#[test]
fn sqlite_audit_chain_immutability_tamper_and_receipts() {
    let mut conn = rusqlite::Connection::open_in_memory().expect("open sqlite");
    conn.execute_batch(
        r#"
        CREATE TABLE "audit_event" (
            "id" TEXT PRIMARY KEY,
            "tenant_id" TEXT NOT NULL,
            "payload" TEXT NOT NULL,
            "seq" INTEGER NOT NULL,
            "prev_hash" TEXT NOT NULL,
            "entry_hash" TEXT NOT NULL,
            "created_at" TEXT NOT NULL
        );
        CREATE UNIQUE INDEX "idx_audit_event_scope_seq" ON "audit_event" ("tenant_id", "seq");
        CREATE TRIGGER "audit_event_audit_chain_immutable_update"
        BEFORE UPDATE ON "audit_event"
        BEGIN
            SELECT RAISE(ABORT, 'audit_chain_immutable: audit_event is append-only');
        END;
        CREATE TRIGGER "audit_event_audit_chain_immutable_delete"
        BEFORE DELETE ON "audit_event"
        BEGIN
            SELECT RAISE(ABORT, 'audit_chain_immutable: audit_event is append-only');
        END;

        CREATE TABLE "decision_receipt" (
            "id" TEXT PRIMARY KEY,
            "scope_id" TEXT NOT NULL,
            "target_type" TEXT NOT NULL,
            "target_id" TEXT NOT NULL,
            "operation" TEXT NOT NULL,
            "outcome" TEXT NOT NULL,
            "rule_snapshot" TEXT NOT NULL,
            "evidence_snapshot" TEXT NOT NULL,
            "actor_id" TEXT NOT NULL,
            "acting_for_id" TEXT,
            "receipt_digest" TEXT NOT NULL,
            "signature" TEXT,
            "key_id" TEXT,
            "created_at" TEXT NOT NULL
        );
        CREATE TRIGGER "decision_receipt_audit_chain_immutable_update"
        BEFORE UPDATE ON "decision_receipt"
        BEGIN
            SELECT RAISE(ABORT, 'audit_chain_immutable: decision_receipt is append-only');
        END;
        CREATE TRIGGER "decision_receipt_audit_chain_immutable_delete"
        BEFORE DELETE ON "decision_receipt"
        BEGIN
            SELECT RAISE(ABORT, 'audit_chain_immutable: decision_receipt is append-only');
        END;
        "#,
    )
    .expect("create schema");

    for i in 1..=3 {
        let r = append_audit_chain(
            &mut conn,
            "audit_event",
            Some("tenant_id"),
            Some("tenant-a"),
            &json!({"action": format!("a-{i}"), "n": i}),
            Some(1_700_000_000_000_000 + i * 1000),
        )
        .expect("append a");
        assert_eq!(r.seq, i);
    }
    for i in 1..=2 {
        let r = append_audit_chain(
            &mut conn,
            "audit_event",
            Some("tenant_id"),
            Some("tenant-b"),
            &json!({"action": format!("b-{i}"), "n": i}),
            Some(1_700_000_000_000_000 + i * 1000),
        )
        .expect("append b");
        assert_eq!(r.seq, i);
    }

    let signer = AuditSigner::from_seed(&[0x61u8; 32]).expect("signer");
    let verified_a = verify_audit_chain(&conn, "audit_event", Some("tenant_id"), Some("tenant-a"))
        .expect("verify a");
    assert_eq!(verified_a.entry_count, 3);
    assert_eq!(verified_a.head_seq, 3);

    let bundle = export_audit_chain(
        &conn,
        "audit_event",
        Some("tenant_id"),
        Some("tenant-a"),
        Some(&signer),
    )
    .expect("export");
    let exp_res = verify_export(&bundle, Some(&signer.public_key_bytes())).expect("verify export");
    assert_eq!(exp_res.head_hash, verified_a.head_hash);

    // Direct UPDATE and DELETE must be rejected by triggers.
    assert!(conn
        .execute(
            "UPDATE \"audit_event\" SET \"payload\" = '{\"tampered\":true}' WHERE \"seq\" = 2",
            [],
        )
        .is_err());
    assert!(conn
        .execute("DELETE FROM \"audit_event\" WHERE \"seq\" = 2", [])
        .is_err());

    // Out-of-band tamper detected at exact (tenant-a, seq=2).
    conn.execute_batch(
        r#"
        DROP TRIGGER "audit_event_audit_chain_immutable_update";
        UPDATE "audit_event" SET "payload" = '{"action":"tampered"}' WHERE "tenant_id" = 'tenant-a' AND "seq" = 2;
        "#,
    )
    .expect("tamper row");

    let err = verify_audit_chain(&conn, "audit_event", Some("tenant_id"), Some("tenant-a"))
        .expect_err("must detect tamper");
    assert!(
        matches!(err, AuditError::EntryHashMismatch { ref scope_id, seq, .. } if scope_id == "tenant-a" && seq == 2),
        "unexpected error: {err:?}"
    );

    // Persist and verify a signed @versionGraph release receipt.
    let body = build_version_graph_release_receipt(VersionGraphReleaseReceiptInput {
        id: "rcpt-rs-1".into(),
        scope_id: "tenant-a".into(),
        target_type: "PolicyGraph".into(),
        root_id: "root-9".into(),
        release_tag: "v3.1.0".into(),
        commit_hash: "deadbeef1234".into(),
        parent_commit_hash: "001122334455".into(),
        outcome: "accepted".into(),
        actor_id: "user-ops".into(),
        acting_for_id: None,
        rule_snapshot: None,
        evidence_snapshot: None,
        created_at_micros: 1_700_000_005_000_000,
    });
    let saved = persist_decision_receipt(&conn, "decision_receipt", body, Some(&signer))
        .expect("persist receipt");
    verify_receipt(&saved, Some(&signer.public_key_bytes())).expect("verify receipt");
    assert!(conn
        .execute(
            "UPDATE \"decision_receipt\" SET \"outcome\" = 'refused'",
            []
        )
        .is_err());
}
