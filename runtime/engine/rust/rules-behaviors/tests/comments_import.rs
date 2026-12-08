//! Comments' batch 6 on the pure core (`comments-contract.md`, "Batch 6"),
//! over a source in memory: a reply that reopens its resolved thread under
//! the config's reopenOnReply (#1048), at each point a reply comes to
//! stand; and the time a post and a resolve may give under the config's
//! importPermission (#1044), each refusal of the import's rule in its
//! order, writing nothing.

mod support;

use serde_json::{json, Value};
use superschematic_rules::{Caller, FieldSpec, TypeSpec, UseSpec};
use superschematic_rules_behaviors::{comments, core};
use support::{caller, changed, define, refused, result, shape, undescribed, veto_of, Host, START};

const USE: &str = "Comments";
const IMPORT: &str = "reviews.import";

fn review(config: Value) -> TypeSpec {
    TypeSpec::new("Review")
        .with(UseSpec::on_type(USE, config))
        .with_field(FieldSpec::new("title", "string"))
}

// A host of one review, r1, which alice made.
fn host_of(config: Value) -> Host {
    let mut host = Host::new(core(), review(config));
    changed(host.create(&caller("alice", &[]), "r1", json!({"title": "Plan"})));
    host
}

fn invoke(host: &mut Host, by: &Caller, operation: &str, params: Value) -> Value {
    result(host.invoke(by, "r1", USE, operation, params))
}

// The record of a message, as alice reads it.
fn message(host: &mut Host, id: i64) -> Value {
    invoke(
        host,
        &caller("alice", &[]),
        "getMessage",
        json!({"message": id}),
    )
}

// The rows of the conversation's messages and its shared row, as JSON: what
// a refusal must leave as it was.
fn held(host: &Host) -> Value {
    json!({
        "messages": serde_json::to_value(host.sub_rows("r1", USE, comments::MESSAGES)).unwrap(),
        "deliveries": serde_json::to_value(host.sub_rows("r1", USE, comments::DELIVERIES)).unwrap(),
        "follows": serde_json::to_value(host.sub_rows("r1", USE, comments::FOLLOWS)).unwrap(),
        "conversations": format!("{:?}", host.memory.shared),
    })
}

fn threads(host: &Host) -> Value {
    host.read_fields("r1", USE, comments::MESSAGES)[comments::THREADS].clone()
}

// One issue of a refused operation's parameters: its code, pointer and
// message.
fn issue_of(error: &Value) -> (String, String, String) {
    let issues = error["details"]["issues"].as_array().expect("issues");
    assert_eq!(issues.len(), 1, "{error}");
    (
        error["code"].as_str().unwrap_or_default().to_owned(),
        issues[0]["path"].as_str().unwrap_or_default().to_owned(),
        issues[0]["message"].as_str().unwrap_or_default().to_owned(),
    )
}

/// Without reopenOnReply a reply leaves a resolved thread resolved, as
/// before the setting.
#[test]
fn a_reply_leaves_a_resolved_thread_resolved_without_reopen_on_reply() {
    for config in [json!({}), json!({"reopenOnReply": false})] {
        let mut host = host_of(config);
        let (alice, bob) = (caller("alice", &[]), caller("bob", &[]));
        invoke(&mut host, &alice, "post", json!({"body": "Ship it?"}));
        invoke(&mut host, &alice, "resolve", json!({"thread": 1}));
        let reply = invoke(
            &mut host,
            &bob,
            "post",
            json!({"body": "Wait.", "thread": 1}),
        );
        assert_eq!(reply["thread"], json!(1));
        assert_eq!(
            message(&mut host, 1)["resolved"],
            json!({"by": "alice", "at": START})
        );
        assert_eq!(threads(&host), json!({"open": 0, "resolved": 1}));
    }
}

/// With reopenOnReply a reply reopens its resolved thread in its own
/// command, whoever replies: bob is neither the thread's author nor a
/// holder of resolvePermission, and may not reopen it himself. The thread's
/// row is left as reopen leaves it. A top-level post, a reaction and an
/// edit reopen nothing.
#[test]
fn a_reply_reopens_a_resolved_thread_with_reopen_on_reply_whoever_replies() {
    let config = json!({"reopenOnReply": true, "resolvePermission": "reviews.resolve"});
    let mut host = host_of(config.clone());
    let (alice, bob) = (caller("alice", &[]), caller("bob", &[]));
    invoke(&mut host, &alice, "post", json!({"body": "Ship it?"}));
    invoke(&mut host, &alice, "resolve", json!({"thread": 1}));
    assert_eq!(threads(&host), json!({"open": 0, "resolved": 1}));
    // The setting lets the reply reopen it, not a permission of bob's.
    let (code, _) = veto_of(host.invoke(&bob, "r1", USE, "reopen", json!({"thread": 1})));
    assert_eq!(code, "not_author");
    // A top-level post and a reaction leave it resolved.
    invoke(&mut host, &bob, "post", json!({"body": "Another matter."}));
    invoke(
        &mut host,
        &bob,
        "react",
        json!({"message": 1, "emoji": "eyes"}),
    );
    assert!(message(&mut host, 1)["resolved"].is_object());
    // The reply reopens it, in the command that posts it.
    let posted = changed(host.invoke(
        &bob,
        "r1",
        USE,
        "post",
        json!({"body": "Wait.", "thread": 1}),
    ));
    let written: Vec<Value> = serde_json::to_value(&posted.sub_rows)
        .unwrap()
        .as_array()
        .cloned()
        .unwrap_or_default()
        .into_iter()
        .filter(|row| row["table"] == json!("messages") && row["key"] == json!("0000000001"))
        .collect();
    assert_eq!(written.len(), 1, "{written:?}");
    assert_eq!(
        written[0]["change"]["values"],
        json!({"resolvedBy": null, "resolvedFor": null, "resolvedAt": null})
    );
    assert_eq!(posted.result["id"], json!(3));
    let top = message(&mut host, 1);
    assert!(top.get("resolved").is_none(), "{top}");
    assert_eq!(top["replies"], json!(1));
    assert_eq!(threads(&host), json!({"open": 2, "resolved": 0}));
    // The thread's row is as a reopen by its author leaves it.
    let mut other = host_of(config);
    invoke(&mut other, &alice, "post", json!({"body": "Ship it?"}));
    invoke(&mut other, &alice, "resolve", json!({"thread": 1}));
    invoke(&mut other, &alice, "reopen", json!({"thread": 1}));
    assert_eq!(
        serde_json::to_value(&host.sub_rows("r1", USE, comments::MESSAGES)[0]).unwrap(),
        serde_json::to_value(&other.sub_rows("r1", USE, comments::MESSAGES)[0]).unwrap()
    );
    // Resolved again, an edit of the reply reopens nothing, and a reply in
    // a thread that is open writes nothing of its top-level message.
    invoke(&mut host, &alice, "resolve", json!({"thread": 1}));
    invoke(
        &mut host,
        &bob,
        "edit",
        json!({"message": 3, "body": "Wait a day."}),
    );
    assert!(message(&mut host, 1)["resolved"].is_object());
    invoke(&mut host, &alice, "reopen", json!({"thread": 1}));
    let again = changed(host.invoke(
        &bob,
        "r1",
        USE,
        "post",
        json!({"body": "Still here.", "thread": 1}),
    ));
    assert!(serde_json::to_value(&again.sub_rows)
        .unwrap()
        .as_array()
        .unwrap()
        .iter()
        .all(|row| row["key"] != json!("0000000001")));
}

/// A streamed reply reopens its thread when it comes to stand: at its
/// finish, at an interrupt that keeps what was written, its idle deadline's
/// included, and never at its begin, at an append or at an interrupt that
/// leaves no text.
#[test]
fn a_streamed_reply_reopens_its_thread_when_it_comes_to_stand() {
    let mut host = host_of(json!({"reopenOnReply": true}));
    let (alice, bob) = (caller("alice", &[]), caller("bob", &[]));
    invoke(&mut host, &alice, "post", json!({"body": "Ship it?"}));
    let resolved = |host: &mut Host| {
        invoke(host, &alice, "resolve", json!({"thread": 1}));
    };
    // begin and appendDraft hold a place and reopen nothing; finish does.
    resolved(&mut host);
    let begun = invoke(&mut host, &bob, "begin", json!({"thread": 1}));
    let id = begun["id"].clone();
    assert_eq!(begun["state"], json!("composing"));
    invoke(
        &mut host,
        &bob,
        "appendDraft",
        json!({"message": id, "text": "Wait"}),
    );
    assert!(message(&mut host, 1)["resolved"].is_object());
    let finished = invoke(&mut host, &bob, "finish", json!({"message": id}));
    assert_eq!(finished["state"], json!("posted"));
    assert!(message(&mut host, 1).get("resolved").is_none());
    // An interrupt that keeps the draft stands, and reopens.
    resolved(&mut host);
    let begun = invoke(&mut host, &bob, "begin", json!({"thread": 1}));
    let id = begun["id"].clone();
    invoke(
        &mut host,
        &bob,
        "appendDraft",
        json!({"message": id, "text": "On second"}),
    );
    let stopped = invoke(&mut host, &bob, "interrupt", json!({"message": id}));
    assert_eq!(stopped["state"], json!("interrupted"));
    assert!(message(&mut host, 1).get("resolved").is_none());
    // An interrupt of a draft with no text deletes it: nothing stands, and
    // the thread stays resolved.
    resolved(&mut host);
    let begun = invoke(&mut host, &bob, "begin", json!({"thread": 1}));
    let stopped = invoke(
        &mut host,
        &bob,
        "interrupt",
        json!({"message": begun["id"]}),
    );
    assert_eq!(stopped["state"], json!("deleted"));
    assert!(message(&mut host, 1)["resolved"].is_object());
    // The idle deadline's interrupt, as the runner, reopens it too.
    let begun = invoke(&mut host, &bob, "begin", json!({"thread": 1}));
    invoke(
        &mut host,
        &bob,
        "appendDraft",
        json!({"message": begun["id"], "text": "Half a thou"}),
    );
    let fired = host.fall_due(
        START + comments::DEFAULT_COMPOSE_TIMEOUT_MS,
        &caller("runner", &[]),
    );
    assert_eq!(fired.len(), 1);
    for (_, outcome) in fired {
        changed(outcome);
    }
    assert_eq!(
        message(&mut host, begun["id"].as_i64().unwrap())["state"],
        json!("interrupted")
    );
    assert!(message(&mut host, 1).get("resolved").is_none());
}

/// A reply in the thread of a deleted top-level message leaves its resolve
/// as it is, as reopen refuses a deleted thread.
#[test]
fn a_reply_in_a_deleted_threads_leaves_its_resolve() {
    let mut host = host_of(json!({"reopenOnReply": true}));
    let (alice, bob) = (caller("alice", &[]), caller("bob", &[]));
    invoke(&mut host, &alice, "post", json!({"body": "Ship it?"}));
    invoke(&mut host, &alice, "resolve", json!({"thread": 1}));
    invoke(&mut host, &alice, "deleteMessage", json!({"message": 1}));
    invoke(
        &mut host,
        &bob,
        "post",
        json!({"body": "Too late?", "thread": 1}),
    );
    let top = message(&mut host, 1);
    assert_eq!(top["state"], json!("deleted"));
    assert_eq!(top["resolved"], json!({"by": "alice", "at": START}));
}

/// A post that gives postedAt, by a caller who holds importPermission,
/// writes that time as the message's createdAt and postedAt; everything
/// else is a post's. A post that gives none is as before, whatever the
/// config and whoever posts.
#[test]
fn a_post_takes_the_time_it_was_posted_at_from_a_holder_of_import_permission() {
    let mut host = host_of(json!({"importPermission": IMPORT, "editWindowMs": 1000}));
    let ivy = caller("ivy", &[IMPORT]);
    let old = START - 500_000;
    let top = invoke(
        &mut host,
        &ivy,
        "post",
        json!({"body": "From the old system.", "postedAt": old, "mentions": ["bob"]}),
    );
    assert_eq!(
        [
            &top["id"],
            &top["stand"],
            &top["createdAt"],
            &top["postedAt"]
        ],
        [&json!(1), &json!(1), &json!(old), &json!(old)]
    );
    assert_eq!(top["author"], json!("ivy"));
    let row = &host.sub_rows("r1", USE, comments::MESSAGES)[0];
    assert_eq!(
        [row.value("createdAt"), row.value("postedAt")],
        [Some(&json!(old)), Some(&json!(old))]
    );
    // Its delivery and its author's follow are a post's, at the command's
    // time.
    let deliveries = host.sub_rows("r1", USE, comments::DELIVERIES);
    assert_eq!(deliveries.len(), 1);
    assert_eq!(deliveries[0].value("createdAt"), Some(&json!(START)));
    // A reply at its thread's time, and one at the command's, are taken.
    let reply = invoke(
        &mut host,
        &ivy,
        "post",
        json!({"body": "Its reply.", "thread": 1, "postedAt": old}),
    );
    assert_eq!(reply["postedAt"], json!(old));
    let now = invoke(
        &mut host,
        &ivy,
        "post",
        json!({"body": "Imported now.", "postedAt": START}),
    );
    assert_eq!(now["postedAt"], json!(START));
    // lastMessageAt is the greatest postedAt, whatever the order of the
    // posts: an older message imported later leaves it.
    invoke(
        &mut host,
        &ivy,
        "post",
        json!({"body": "Older still.", "postedAt": old - 5}),
    );
    assert_eq!(
        host.read_fields("r1", USE, comments::MESSAGES)[comments::LAST_MESSAGE_AT],
        json!(START)
    );
    assert_eq!(message(&mut host, 1)["lastReplyAt"], json!(old));
    // The edit window counts from the time given: the import's author may
    // not edit a message imported from before it.
    let (code, details) = veto_of(host.invoke(
        &ivy,
        "r1",
        USE,
        "edit",
        json!({"message": 1, "body": "Changed."}),
    ));
    assert_eq!(code, "edit_window_passed");
    assert_eq!(
        details,
        json!({"message": 1, "postedAt": old, "editWindowMs": 1000})
    );
    // A post that gives no time is the clock's, for a holder and for
    // another, with the permission in the config or not.
    let plain = invoke(&mut host, &ivy, "post", json!({"body": "Today."}));
    assert_eq!(
        [&plain["createdAt"], &plain["postedAt"]],
        [&json!(START), &json!(START)]
    );
    let bob = invoke(
        &mut host,
        &caller("bob", &[]),
        "post",
        json!({"body": "Today too."}),
    );
    assert_eq!(bob["postedAt"], json!(START));
    let mut bare = host_of(json!({}));
    let posted = invoke(&mut bare, &ivy, "post", json!({"body": "Today."}));
    assert_eq!(posted["postedAt"], json!(START));
}

/// The import's rule on post, in its order, each refusal writing nothing
/// and taking no id: no importPermission in the config, a caller without
/// it, a time after the command's, and a reply before its thread.
#[test]
fn a_post_that_gives_its_time_is_held_to_the_imports_rule_in_its_order() {
    let old = START - 1000;
    // 1: a config that names no importPermission lets nobody, a caller
    // holding every permission included, and whatever else the post gives.
    let mut bare = host_of(json!({"moderatePermission": "reviews.moderate"}));
    let before = held(&bare);
    for params in [
        json!({"body": "x", "postedAt": old}),
        json!({"body": "x", "postedAt": START + 1}),
        json!({"body": "x", "postedAt": old, "thread": 9}),
    ] {
        let (code, details) = veto_of(bare.invoke(
            &caller("ivy", &[IMPORT, "reviews.moderate", "reviews"]),
            "r1",
            USE,
            "post",
            params,
        ));
        assert_eq!(code, "not_configured");
        assert_eq!(details, json!({"permission": "importPermission"}));
    }
    assert_eq!(held(&bare), before);

    // 2: a caller who does not hold it is forbidden, in forbidden's words,
    // before anything of the conversation is read: a thread that is not
    // there and a time after the clock's are not told.
    let mut host =
        host_of(json!({"importPermission": IMPORT, "moderatePermission": "reviews.moderate"}));
    let ivy = caller("ivy", &[IMPORT]);
    let bob = caller("bob", &[]);
    invoke(
        &mut host,
        &ivy,
        "post",
        json!({"body": "First.", "postedAt": old}),
    );
    invoke(
        &mut host,
        &bob,
        "post",
        json!({"body": "Mine.", "clientId": "c1"}),
    );
    let before = held(&host);
    for params in [
        json!({"body": "x", "postedAt": old}),
        json!({"body": "x", "postedAt": START + 1}),
        json!({"body": "x", "postedAt": old, "thread": 9}),
        // A retry by its clientId is refused too: it returns nothing.
        json!({"body": "Mine.", "clientId": "c1", "postedAt": old}),
    ] {
        let error = refused(host.invoke(&bob, "r1", USE, "post", params));
        assert_eq!(
            error,
            json!({"class": "EngineError", "code": "forbidden", "message": "bob may not post on Review r1: it needs permission reviews.import"})
        );
    }
    // A near-miss name does not grant, nor does another permission of the
    // config, nor a service standing in for an end user.
    for near in [
        caller("mallory", &["reviews.importer"]),
        caller("mallory", &["reviews.import.all"]),
        caller("mallory", &["Reviews.import"]),
        caller("mallory", &["review.import"]),
        caller("mallory", &["reviews.moderate"]),
        Caller::standing_in("mallory"),
    ] {
        let error = refused(host.invoke(
            &near,
            "r1",
            USE,
            "post",
            json!({"body": "x", "postedAt": old}),
        ));
        assert_eq!(error["code"], json!("forbidden"), "{near:?}");
    }
    // The conversation is as it was: no message, no delivery, no follow,
    // and no id or stand taken.
    assert_eq!(held(&host), before);

    // 3: a time after the command's.
    let error = refused(host.invoke(
        &ivy,
        "r1",
        USE,
        "post",
        json!({"body": "x", "postedAt": START + 1}),
    ));
    assert_eq!(
        issue_of(&error),
        (
            "invalid_argument".to_owned(),
            "/postedAt".to_owned(),
            format!("must not be after now ({START})")
        )
    );
    // It comes before the thread is looked for.
    let error = refused(host.invoke(
        &ivy,
        "r1",
        USE,
        "post",
        json!({"body": "x", "postedAt": START + 1, "thread": 9}),
    ));
    assert_eq!(issue_of(&error).1, "/postedAt");
    // 4: a reply before its thread's top-level message, after the thread's
    // own checks.
    let error = refused(host.invoke(
        &ivy,
        "r1",
        USE,
        "post",
        json!({"body": "x", "postedAt": old - 1, "thread": 1}),
    ));
    assert_eq!(
        issue_of(&error),
        (
            "invalid_argument".to_owned(),
            "/postedAt".to_owned(),
            format!("must not be before thread 1, posted at {old}")
        )
    );
    let (code, _) = veto_of(host.invoke(
        &ivy,
        "r1",
        USE,
        "post",
        json!({"body": "x", "postedAt": old - 1, "thread": 9}),
    ));
    assert_eq!(code, "no_message");
    // A top-level message is held to no thread.
    assert_eq!(held(&host), before);
    let earlier = invoke(
        &mut host,
        &ivy,
        "post",
        json!({"body": "Before the first.", "postedAt": old - 1, "clientId": "i1"}),
    );
    // The refusals took no id: the next message is the third.
    assert_eq!(earlier["id"], json!(3));
    assert_eq!(earlier["stand"], json!(3));
    // A holder's retry returns its message as it is, and writes nothing.
    let before = held(&host);
    let retried = changed(host.invoke(
        &ivy,
        "r1",
        USE,
        "post",
        json!({"body": "Again.", "postedAt": old, "clientId": "i1"}),
    ));
    assert_eq!(retried.result, earlier);
    assert!(retried.sub_rows.is_empty() && retried.shared_rows.is_empty());
    assert_eq!(held(&host), before);
}

/// resolve takes the time its thread was resolved at the same way: written
/// for a holder of importPermission, and held to the rule's four checks in
/// their order. The permission lets nobody resolve another's thread.
#[test]
fn a_resolve_takes_the_time_it_was_resolved_at_under_the_same_rule() {
    let old = START - 1000;
    let mut host = host_of(json!({"importPermission": IMPORT}));
    let ivy = caller("ivy", &[IMPORT]);
    let (alice, bob) = (caller("alice", &[]), caller("bob", &[]));
    invoke(
        &mut host,
        &ivy,
        "post",
        json!({"body": "First.", "postedAt": old}),
    );
    invoke(&mut host, &alice, "post", json!({"body": "Second."}));
    let before = held(&host);
    // 2: forbidden, for the thread's own author too, and before the thread
    // is looked for.
    for (by, thread) in [(&alice, 2), (&bob, 1), (&bob, 9)] {
        let error = refused(host.invoke(
            by,
            "r1",
            USE,
            "resolve",
            json!({"thread": thread, "resolvedAt": old}),
        ));
        assert_eq!(
            error,
            json!({"class": "EngineError", "code": "forbidden", "message": format!("{} may not resolve on Review r1: it needs permission reviews.import", by.subject)})
        );
    }
    let error = refused(host.invoke(
        &caller("mallory", &["reviews.importer"]),
        "r1",
        USE,
        "resolve",
        json!({"thread": 1, "resolvedAt": old}),
    ));
    assert_eq!(error["code"], json!("forbidden"));
    // 3: a time after the command's, before the thread is looked for.
    for thread in [1, 9] {
        let error = refused(host.invoke(
            &ivy,
            "r1",
            USE,
            "resolve",
            json!({"thread": thread, "resolvedAt": START + 1}),
        ));
        assert_eq!(
            issue_of(&error),
            (
                "invalid_argument".to_owned(),
                "/resolvedAt".to_owned(),
                format!("must not be after now ({START})")
            )
        );
    }
    // The thread's own checks come next: the permission resolves nobody
    // else's thread.
    let (code, _) = veto_of(host.invoke(
        &ivy,
        "r1",
        USE,
        "resolve",
        json!({"thread": 2, "resolvedAt": START}),
    ));
    assert_eq!(code, "not_author");
    // 4: a time before the thread was posted.
    let error = refused(host.invoke(
        &ivy,
        "r1",
        USE,
        "resolve",
        json!({"thread": 1, "resolvedAt": old - 1}),
    ));
    assert_eq!(
        issue_of(&error),
        (
            "invalid_argument".to_owned(),
            "/resolvedAt".to_owned(),
            format!("must not be before thread 1, posted at {old}")
        )
    );
    assert_eq!(held(&host), before);
    assert_eq!(threads(&host), json!({"open": 2, "resolved": 0}));
    // With the permission and a time in order, the thread is resolved at
    // it, by the caller.
    let resolved = invoke(
        &mut host,
        &ivy,
        "resolve",
        json!({"thread": 1, "resolvedAt": old + 10}),
    );
    assert_eq!(resolved["resolved"], json!({"by": "ivy", "at": old + 10}));
    // A resolve that gives no time is the clock's, whoever resolves.
    let plain = invoke(&mut host, &alice, "resolve", json!({"thread": 2}));
    assert_eq!(plain["resolved"], json!({"by": "alice", "at": START}));

    // 1: a config that names no importPermission lets nobody.
    let mut bare = host_of(json!({"resolvePermission": "reviews.resolve"}));
    invoke(&mut bare, &alice, "post", json!({"body": "First."}));
    let before = held(&bare);
    for thread in [1, 9] {
        let (code, details) = veto_of(bare.invoke(
            &caller("ivy", &[IMPORT, "reviews.resolve"]),
            "r1",
            USE,
            "resolve",
            json!({"thread": thread, "resolvedAt": START + 1}),
        ));
        assert_eq!(code, "not_configured");
        assert_eq!(details, json!({"permission": "importPermission"}));
    }
    assert_eq!(held(&bare), before);
}

/// The other operations take no time: reopen, begin and finish refuse the
/// member as their paramsSchemas do, for a holder of importPermission too.
#[test]
fn reopen_begin_and_finish_take_no_time() {
    let mut host = host_of(json!({"importPermission": IMPORT}));
    let ivy = caller("ivy", &[IMPORT]);
    invoke(&mut host, &ivy, "post", json!({"body": "First."}));
    invoke(&mut host, &ivy, "resolve", json!({"thread": 1}));
    let begun = invoke(&mut host, &ivy, "begin", json!({}));
    let before = held(&host);
    for (operation, params, member) in [
        (
            "reopen",
            json!({"thread": 1, "resolvedAt": START}),
            "resolvedAt",
        ),
        ("begin", json!({"postedAt": START}), "postedAt"),
        (
            "finish",
            json!({"message": begun["id"], "body": "x", "postedAt": START}),
            "postedAt",
        ),
        (
            "resolve",
            json!({"thread": 1, "postedAt": START}),
            "postedAt",
        ),
        (
            "post",
            json!({"body": "x", "resolvedAt": START}),
            "resolvedAt",
        ),
    ] {
        let error = refused(host.invoke(&ivy, "r1", USE, operation, params));
        assert_eq!(
            issue_of(&error),
            (
                "invalid_argument".to_owned(),
                String::new(),
                format!("must NOT have additional properties: {member}")
            ),
            "{operation}"
        );
    }
    // A time is a whole number of milliseconds from the epoch.
    for (given, message) in [
        (json!("2026-01-01T00:00:00Z"), "must be integer"),
        (json!(1.5), "must be integer"),
        (json!(-1), "must be >= 0"),
    ] {
        let error = refused(host.invoke(
            &ivy,
            "r1",
            USE,
            "post",
            json!({"body": "x", "postedAt": given}),
        ));
        assert_eq!(
            issue_of(&error),
            (
                "invalid_argument".to_owned(),
                "/postedAt".to_owned(),
                message.to_owned()
            )
        );
    }
    assert_eq!(held(&host), before);
}

/// An imported reply reopens its resolved thread only when it was posted at
/// or after the time the thread was resolved at: one posted before was
/// there when the thread was resolved.
#[test]
fn an_imported_reply_from_before_its_threads_resolve_does_not_reopen_it() {
    let mut host = host_of(json!({"importPermission": IMPORT, "reopenOnReply": true}));
    let ivy = caller("ivy", &[IMPORT]);
    let (posted, resolved) = (START - 3000, START - 1000);
    invoke(
        &mut host,
        &ivy,
        "post",
        json!({"body": "Ship it?", "postedAt": posted}),
    );
    invoke(
        &mut host,
        &ivy,
        "resolve",
        json!({"thread": 1, "resolvedAt": resolved}),
    );
    // A reply from between the post and the resolve leaves it resolved.
    invoke(
        &mut host,
        &ivy,
        "post",
        json!({"body": "Yes.", "thread": 1, "postedAt": resolved - 1}),
    );
    assert_eq!(
        message(&mut host, 1)["resolved"],
        json!({"by": "ivy", "at": resolved})
    );
    assert_eq!(threads(&host), json!({"open": 0, "resolved": 1}));
    // One from the time it was resolved at, or after, reopens it.
    invoke(
        &mut host,
        &ivy,
        "post",
        json!({"body": "Wait.", "thread": 1, "postedAt": resolved}),
    );
    assert!(message(&mut host, 1).get("resolved").is_none());
    invoke(
        &mut host,
        &ivy,
        "resolve",
        json!({"thread": 1, "resolvedAt": resolved}),
    );
    // And so does a reply that gives no time, by anyone.
    invoke(
        &mut host,
        &caller("bob", &[]),
        "post",
        json!({"body": "Wait.", "thread": 1}),
    );
    assert!(message(&mut host, 1).get("resolved").is_none());
    assert_eq!(threads(&host), json!({"open": 1, "resolved": 0}));
}

/// The config takes both members as the declaration file's schema has
/// them, and refuses another type in the schema's words; the two
/// operations' parameters are the file's.
#[test]
fn the_config_and_the_parameters_are_the_declaration_files() {
    let file: Value = serde_json::from_str(comments::DECLARATION).expect("the declaration parses");
    let config = undescribed(&file["configSchema"]);
    assert_eq!(
        config["properties"]["importPermission"],
        json!({"minLength": 1, "type": "string"})
    );
    assert_eq!(
        config["properties"]["reopenOnReply"],
        json!({"type": "boolean"})
    );
    let params = |name: &str| {
        undescribed(
            &file["operations"]
                .as_array()
                .expect("operations")
                .iter()
                .find(|operation| operation["name"] == name)
                .expect("declared")["paramsSchema"],
        )
    };
    let time = json!({"minimum": 0, "type": "integer"});
    assert_eq!(params("post")["properties"]["postedAt"], time);
    assert_eq!(params("resolve")["properties"]["resolvedAt"], time);
    for (name, member) in [
        ("reopen", "resolvedAt"),
        ("begin", "postedAt"),
        ("finish", "postedAt"),
        ("interrupt", "postedAt"),
        ("edit", "postedAt"),
    ] {
        let schema = params(name);
        assert_eq!(schema["additionalProperties"], json!(false), "{name}");
        assert!(schema["properties"].get(member).is_none(), "{name}");
    }
    assert!(define(
        &core(),
        &review(json!({"importPermission": "reviews.import", "reopenOnReply": true}))
    )
    .is_ok());
    assert!(define(&core(), &review(json!({"reopenOnReply": false}))).is_ok());
    assert_eq!(
        shape(
            &core(),
            &review(json!({"importPermission": "", "reopenOnReply": "yes"}))
        ),
        [
            "/config/importPermission: must NOT have fewer than 1 characters",
            "/config/reopenOnReply: must be boolean",
        ]
    );
    assert_eq!(
        shape(
            &core(),
            &review(json!({"importPermission": true, "reopenOnReply": 1}))
        ),
        [
            "/config/importPermission: must be string",
            "/config/reopenOnReply: must be boolean",
        ]
    );
}
