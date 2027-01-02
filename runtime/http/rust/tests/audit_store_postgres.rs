//! The public Postgres audit API takes borrowed clients and transactions.
//! Exercise the generated column types and ensure the caller owns the
//! commit and tenant settings, even after a failed append.

#![cfg(feature = "postgres")]

use serde_json::json;
use superschematic_http_runtime::audit::{
    verify_export, verify_receipt, AuditSigner, DecisionReceiptBody, GLOBAL_SCOPE_ID,
};
use superschematic_http_runtime::audit_store::postgres::{
    append_audit_chain_tx, export_audit_chain, persist_decision_receipt, read_entries,
    verify_audit_chain,
};
use superschematic_http_runtime::postgres::connect;
use superschematic_http_runtime::stackconfig::Database;

const TENANT: &str = "00000000-0000-4000-8000-0000000000a1";
const OTHER: &str = "00000000-0000-4000-8000-0000000000b2";
const TABLE: &str = "audit\"event?";
const SCOPE: Option<&str> = Some("tenant_id");

#[tokio::test]
async fn postgres_audit_preserves_the_borrowers_scope_and_chain() {
    const URL_ENV: &str = "SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL";
    let Some(url) = std::env::var(URL_ENV).ok().filter(|s| !s.is_empty()) else {
        eprintln!("skipped: {URL_ENV} is unset");
        return;
    };
    let pool = connect(&Database::Url(url)).unwrap();
    let mut client = pool.get().await.unwrap();
    // A CHECK exercises the same tenant setting even on a test cluster
    // where the table owner or a superuser is exempt from RLS.
    client
        .batch_execute(
            r#"
        CREATE TEMP TABLE "audit""event?" (
            id uuid PRIMARY KEY, tenant_id uuid NOT NULL,
            payload jsonb NOT NULL, seq bigint NOT NULL, prev_hash text NOT NULL,
            entry_hash char(64) NOT NULL, created_at timestamptz NOT NULL,
            UNIQUE(tenant_id, seq),
            CHECK (tenant_id::text = coalesce(current_setting('app.tenant_id', true), ''))
        );
        CREATE TEMP TABLE global_event (
            id uuid PRIMARY KEY, payload jsonb NOT NULL, seq bigint UNIQUE NOT NULL,
            prev_hash text NOT NULL, entry_hash text NOT NULL, created_at timestamptz NOT NULL
        );
        CREATE TEMP TABLE decision_receipt (
            id uuid PRIMARY KEY, scope_id text NOT NULL, target_type text NOT NULL,
            target_id text NOT NULL, operation text NOT NULL, outcome text NOT NULL,
            rule_snapshot jsonb NOT NULL, evidence_snapshot jsonb NOT NULL,
            actor_id text NOT NULL, acting_for_id text, receipt_digest text NOT NULL,
            signature text, key_id text, created_at timestamptz NOT NULL
        );
    "#,
        )
        .await
        .unwrap();

    let payload = json!({"b": "scope test", "a": [1, 2, 3]});
    let micros = 1_700_000_000_123_456;
    let tx = client.transaction().await.unwrap();
    tx.execute("SELECT set_config('app.tenant_id', $1, true)", &[&TENANT])
        .await
        .unwrap();
    append_audit_chain_tx(&tx, TABLE, SCOPE, Some(TENANT), &payload, Some(micros))
        .await
        .unwrap();
    tx.rollback().await.unwrap();
    assert!(read_entries(&client, TABLE, SCOPE, Some(TENANT))
        .await
        .unwrap()
        .is_empty());

    let tx = client.transaction().await.unwrap();
    tx.execute("SELECT set_config('app.tenant_id', $1, true)", &[&TENANT])
        .await
        .unwrap();
    let denied = append_audit_chain_tx(&tx, TABLE, SCOPE, Some(OTHER), &payload, Some(micros))
        .await
        .unwrap_err();
    assert!(denied.starts_with("insert audit entry:"));
    tx.rollback().await.unwrap();

    let tx = client.transaction().await.unwrap();
    tx.execute("SELECT set_config('app.tenant_id', $1, true)", &[&TENANT])
        .await
        .unwrap();
    let first = append_audit_chain_tx(&tx, TABLE, SCOPE, Some(TENANT), &payload, Some(micros))
        .await
        .unwrap();
    let second = append_audit_chain_tx(&tx, TABLE, SCOPE, Some(TENANT), &payload, Some(micros + 1))
        .await
        .unwrap();
    assert_eq!(first.seq, 1);
    assert_eq!(second.seq, 2);
    assert_eq!(second.prev_hash, first.entry_hash);
    let global = append_audit_chain_tx(&tx, "global_event", None, Some(""), &payload, Some(micros))
        .await
        .unwrap();
    tx.commit().await.unwrap();

    let signer = AuditSigner::from_seed(&[0x61; 32]).unwrap();
    let bundle = export_audit_chain(&client, TABLE, SCOPE, Some(TENANT), Some(&signer))
        .await
        .unwrap();
    let checked = verify_export(&bundle, Some(&signer.public_key_bytes())).unwrap();
    assert_eq!(checked.head_hash, second.entry_hash);
    assert_eq!(bundle.entries[0].payload, payload);
    assert_eq!(bundle.entries[1].created_at_micros, micros + 1);
    assert!(read_entries(&client, TABLE, SCOPE, Some(OTHER))
        .await
        .unwrap()
        .is_empty());
    let checked = verify_audit_chain(&client, "global_event", None, None)
        .await
        .unwrap();
    assert_eq!(checked.scope_id, GLOBAL_SCOPE_ID);
    assert_eq!(checked.head_hash, global.entry_hash);

    let body = DecisionReceiptBody {
        id: String::new(),
        scope_id: String::new(),
        target_type: "Policy".into(),
        target_id: "p-1".into(),
        operation: "release".into(),
        outcome: "accepted".into(),
        rule_snapshot: json!({"floor": 1}),
        evidence_snapshot: json!({"votes": ["v1"]}),
        actor_id: "user-1".into(),
        acting_for_id: None,
        created_at_micros: 0,
    };
    let receipt = persist_decision_receipt(&client, "decision_receipt", body, Some(&signer))
        .await
        .unwrap();
    verify_receipt(&receipt, Some(&signer.public_key_bytes())).unwrap();
    assert_eq!(receipt.body.scope_id, GLOBAL_SCOPE_ID);
    assert!(receipt.body.created_at_micros > 0);
    let saved = client
        .query_one(
            "SELECT id::text, receipt_digest, signature, acting_for_id FROM decision_receipt",
            &[],
        )
        .await
        .unwrap();
    assert_eq!(saved.get::<_, String>(0), receipt.body.id);
    assert_eq!(saved.get::<_, String>(1), receipt.receipt_digest);
    assert_eq!(saved.get::<_, Option<String>>(2), receipt.signature);
    assert_eq!(saved.get::<_, Option<String>>(3), None);

    #[cfg(feature = "sqlite")]
    {
        use superschematic_http_runtime::audit_store::sqlite::append_audit_chain;
        let mut db = rusqlite::Connection::open_in_memory().unwrap();
        db.execute_batch("CREATE TABLE events (id TEXT, tenant_id TEXT, payload TEXT, seq INTEGER, prev_hash TEXT, entry_hash TEXT, created_at TEXT)").unwrap();
        let sqlite = append_audit_chain(
            &mut db,
            "events",
            SCOPE,
            Some(TENANT),
            &payload,
            Some(micros),
        )
        .unwrap();
        assert_eq!(sqlite.entry_hash, first.entry_hash);
    }
}
