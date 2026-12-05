//! Moderation behavior on the pure core (#931): report deduplication, reason
//! validation, moderator-only removal and restoration, tombstone masking on
//! read_view and composed Comments reads, and never leaking reporter IDs or
//! internal removal metadata to non-moderators.

mod support;

use serde_json::{json, Value};
use superschematic_rules::{Action, Caller, FieldSpec, Outcome, TypeSpec, UseSpec};
use superschematic_rules_behaviors::{core, moderation};
use support::{caller, changed, result, veto_of, Host};

fn moderation_config() -> Value {
    json!({
        "reasons": ["spam", "harassment", "impersonation", "illegal", "other"],
        "moderatorPermission": "moderation.act",
        "escalatePermission": "moderation.escalate",
        "tombstoneField": "body",
        "authorField": "createdBy"
    })
}

fn post_spec() -> TypeSpec {
    TypeSpec::new("Post")
        .with(UseSpec::on_type("Comments", json!({})))
        .with(UseSpec::on_type("Moderation", moderation_config()))
        .with_field(FieldSpec::new("body", "string"))
        .with_field(FieldSpec::new("createdBy", "Identity.UUID"))
}

fn member(id: &str) -> Caller {
    caller(id, &[])
}

fn moderator(id: &str) -> Caller {
    caller(id, &["moderation.act"])
}

fn hosting() -> Host {
    let mut host = Host::new(core(), post_spec());
    changed(host.create(
        &member("author-1"),
        "post-1",
        json!({ "body": "offensive text", "createdBy": "author-1" }),
    ));
    host
}

fn read_view_as(host: &mut Host, who: &Caller, key: &str) -> Value {
    let outcome = host.run(
        who,
        2_000_000,
        Action::Read {
            key: key.to_owned(),
        },
    );
    match outcome {
        Outcome::Changed(changes) => changes.result,
        other => panic!("expected Changed from Action::Read, got {other:?}"),
    }
}

#[test]
fn report_validates_reason_deduplicates_per_caller_and_never_leaks_reporters() {
    let mut host = hosting();

    // Reject unknown reason
    let (code, _) = veto_of(host.invoke(
        &member("reporter-1"),
        "post-1",
        moderation::NAME,
        moderation::REPORT,
        json!({ "reason": "not-a-reason" }),
    ));
    assert_eq!(code, moderation::INVALID_REASON);

    // First report succeeds
    let ok = result(host.invoke(
        &member("reporter-1"),
        "post-1",
        moderation::NAME,
        moderation::REPORT,
        json!({ "reason": "spam", "note": "bot link" }),
    ));
    assert_eq!(ok, json!({ "reported": true, "reason": "spam" }));

    // Duplicate open report from same caller is refused
    let (code, _) = veto_of(host.invoke(
        &member("reporter-1"),
        "post-1",
        moderation::NAME,
        moderation::REPORT,
        json!({ "reason": "harassment" }),
    ));
    assert_eq!(code, moderation::DUPLICATE_REPORT);

    // Another caller can still report the same item
    let second = result(host.invoke(
        &member("reporter-2"),
        "post-1",
        moderation::NAME,
        moderation::REPORT,
        json!({ "reason": "harassment", "note": "private note" }),
    ));
    assert_eq!(second, json!({ "reported": true, "reason": "harassment" }));

    // Read view never exposes reporter IDs or notes
    let view = read_view_as(&mut host, &member("reader-1"), "post-1");
    let view_text = serde_json::to_string(&view).expect("serialize view");
    assert!(!view_text.contains("reporter-1"));
    assert!(!view_text.contains("reporter-2"));
    assert!(!view_text.contains("bot link"));
    assert!(!view_text.contains("private note"));
    assert_eq!(view[moderation::NAME][moderation::TOMBSTONE], Value::Null);
}

#[test]
fn remove_and_restore_require_moderator_and_mask_tombstone_and_comments() {
    let mut host = hosting();

    // Post a comment before removal
    let comment = result(host.invoke(
        &member("author-1"),
        "post-1",
        "Comments",
        "post",
        json!({ "body": "a follow-up comment" }),
    ));
    let comment_id = comment["id"].as_i64().expect("comment id");

    // File two reports
    result(host.invoke(
        &member("reporter-1"),
        "post-1",
        moderation::NAME,
        moderation::REPORT,
        json!({ "reason": "spam" }),
    ));
    result(host.invoke(
        &member("reporter-2"),
        "post-1",
        moderation::NAME,
        moderation::REPORT,
        json!({ "reason": "harassment" }),
    ));

    // Non-moderator cannot remove
    let (code, _) = veto_of(host.invoke(
        &member("reporter-1"),
        "post-1",
        moderation::NAME,
        moderation::REMOVE,
        json!({ "reason": "Violates community guidelines" }),
    ));
    assert_eq!(code, moderation::PERMISSION_DENIED);

    // Moderator removes post
    let removed = result(host.invoke(
        &moderator("mod-1"),
        "post-1",
        moderation::NAME,
        moderation::REMOVE,
        json!({ "reason": "Violates community guidelines" }),
    ));
    assert_eq!(removed["removed"], json!(true));
    assert_eq!(removed["reason"], json!("Violates community guidelines"));
    assert_eq!(removed["clearedReports"], json!(2));

    // Non-moderator read_view gets sanitized tombstone without removedBy or reporters
    let reader_view = read_view_as(&mut host, &member("reader-1"), "post-1");
    assert_eq!(
        reader_view[moderation::NAME][moderation::TOMBSTONE],
        json!({
            "removed": true,
            "reason": "Violates community guidelines"
        })
    );
    let reader_text = serde_json::to_string(&reader_view).expect("serialize");
    assert!(!reader_text.contains("mod-1"));
    assert!(!reader_text.contains("reporter-1"));

    // Moderator read_view includes removedBy and removedAt
    let mod_view = read_view_as(&mut host, &moderator("mod-1"), "post-1");
    assert_eq!(
        mod_view[moderation::NAME][moderation::TOMBSTONE]["removedBy"],
        json!("mod-1")
    );

    // Non-moderator Comments reads mask message body and attach tombstone metadata
    let listed = result(host.invoke(
        &member("reader-1"),
        "post-1",
        "Comments",
        "listMessages",
        json!({}),
    ));
    assert_eq!(listed["items"][0]["body"], Value::Null);
    assert_eq!(
        listed["items"][0]["tombstone"],
        json!({
            "removed": true,
            "reason": "Violates community guidelines"
        })
    );

    let single = result(host.invoke(
        &member("reader-1"),
        "post-1",
        "Comments",
        "getMessage",
        json!({ "message": comment_id }),
    ));
    assert_eq!(single["body"], Value::Null);
    assert_eq!(
        single["tombstone"]["reason"],
        json!("Violates community guidelines")
    );

    // Moderator Comments reads still see original body
    let mod_listed = result(host.invoke(
        &moderator("mod-1"),
        "post-1",
        "Comments",
        "listMessages",
        json!({}),
    ));
    assert_eq!(mod_listed["items"][0]["body"], json!("a follow-up comment"));

    // Non-moderator cannot restore
    let (code, _) = veto_of(host.invoke(
        &member("author-1"),
        "post-1",
        moderation::NAME,
        moderation::RESTORE,
        json!({ "reason": "appeal" }),
    ));
    assert_eq!(code, moderation::PERMISSION_DENIED);

    // Moderator restores post
    let restored = result(host.invoke(
        &moderator("mod-1"),
        "post-1",
        moderation::NAME,
        moderation::RESTORE,
        json!({ "reason": "Cleared on appeal" }),
    ));
    assert_eq!(
        restored,
        json!({ "restored": true, "reason": "Cleared on appeal" })
    );

    // Restoring a live row fails with not_removed
    let (code, _) = veto_of(host.invoke(
        &moderator("mod-1"),
        "post-1",
        moderation::NAME,
        moderation::RESTORE,
        json!({ "reason": "again" }),
    ));
    assert_eq!(code, moderation::NOT_REMOVED);

    // After restore, Comments are visible again and previous reporter can file a new report
    let after_restore = result(host.invoke(
        &member("reader-1"),
        "post-1",
        "Comments",
        "listMessages",
        json!({}),
    ));
    assert_eq!(
        after_restore["items"][0]["body"],
        json!("a follow-up comment")
    );

    let re_report = result(host.invoke(
        &member("reporter-1"),
        "post-1",
        moderation::NAME,
        moderation::REPORT,
        json!({ "reason": "spam" }),
    ));
    assert_eq!(re_report["reported"], json!(true));
}
