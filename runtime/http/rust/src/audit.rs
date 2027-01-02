//! Tamper-evident hash-chained audit logs (`@auditChain`) and signed,
//! offline-verifiable decision receipts (#925).
//!
//! The engine and HTTP runtime share the audit core, verified against
//! Go and TypeScript using `testdata/audit_vectors.json`. HTTP adds the
//! version graph release receipt builder.

use serde_json::Value;

#[doc(inline)]
pub use superschematic_schema_runtime::audit::*;

/// Input for minting a canonical decision receipt for a `@versionGraph` release (D138, #925).
#[derive(Clone, Debug)]
pub struct VersionGraphReleaseReceiptInput {
    pub id: String,
    pub scope_id: String,
    pub target_type: String,
    pub root_id: String,
    pub release_tag: String,
    pub commit_hash: String,
    pub parent_commit_hash: String,
    pub outcome: String,
    pub actor_id: String,
    pub acting_for_id: Option<String>,
    pub rule_snapshot: Option<Value>,
    pub evidence_snapshot: Option<Value>,
    pub created_at_micros: i64,
}

/// Build a canonical [`DecisionReceiptBody`] for a `@versionGraph` release (#925).
pub fn build_version_graph_release_receipt(
    input: VersionGraphReleaseReceiptInput,
) -> DecisionReceiptBody {
    let scope_id = if input.scope_id.is_empty() {
        GLOBAL_SCOPE_ID.to_owned()
    } else {
        input.scope_id
    };
    let outcome = if input.outcome.is_empty() {
        "accepted".to_owned()
    } else {
        input.outcome
    };
    let operation = if input.release_tag.is_empty() {
        "versionGraph.release".to_owned()
    } else {
        format!("versionGraph.release:{}", input.release_tag)
    };
    let rule_snapshot = input.rule_snapshot.unwrap_or_else(|| {
        serde_json::json!({
            "kind": "versionGraph.release",
            "releaseTag": input.release_tag,
            "commitHash": input.commit_hash,
            "parentCommitHash": input.parent_commit_hash,
        })
    });
    let evidence_snapshot = input.evidence_snapshot.unwrap_or_else(|| {
        serde_json::json!({
            "rootId": input.root_id,
            "commitHash": input.commit_hash,
        })
    });
    DecisionReceiptBody {
        id: input.id,
        scope_id,
        target_type: input.target_type,
        target_id: input.root_id,
        operation,
        outcome,
        rule_snapshot,
        evidence_snapshot,
        actor_id: input.actor_id,
        acting_for_id: input.acting_for_id,
        created_at_micros: input.created_at_micros,
    }
}
