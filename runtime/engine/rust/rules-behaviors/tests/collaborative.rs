//! Collaborative CRDT behavior on the pure core (#697): concurrent Loro
//! text/map/movable-list merges, validation gate keeping the committed row
//! valid, explicit commit vs autoCommit, discardDraft, truncated commit
//! history, size and rate limits, and draft/presence signals.

#[path = "support/soft.rs"]
mod soft;
mod support;

use base64::engine::general_purpose::STANDARD as BASE64;
use base64::Engine as _;
use loro::{ExportMode, LoroDoc};
use serde_json::{json, Value};
use soft::Soft;
use superschematic_rules::{Action, Caller, FieldSpec, TypeSpec, UseSpec};
use superschematic_rules_behaviors::core;
use support::{caller, changed, result, veto_of, Host};

fn note_spec(config: Value) -> TypeSpec {
    let mut title = FieldSpec::new("title", "string");
    title.schema = Some(json!({
        "type": "string",
        "minLength": 3,
        "maxLength": 40,
        "x-collaborative-kind": "text"
    }));
    let mut body = FieldSpec::new("body", "string");
    body.schema = Some(json!({
        "type": "string",
        "x-collaborative-kind": "text"
    }));
    let mut meta = FieldSpec::new("meta", "Generic.JSON");
    meta.schema = Some(json!({
        "type": "object",
        "x-collaborative-kind": "map"
    }));
    let mut tags = FieldSpec::new("tags", "string[]");
    tags.schema = Some(json!({
        "type": "array",
        "items": { "type": "string" },
        "maxItems": 4,
        "x-collaborative-kind": "list"
    }));

    TypeSpec::new("Note")
        .with_field(title)
        .with_field(body)
        .with_field(meta)
        .with_field(tags)
        .with(UseSpec::on_type("Collaborative", config))
}

fn alice() -> Caller {
    caller("alice", &["notes.write"])
}

fn bob() -> Caller {
    caller("bob", &["notes.write"])
}

fn decode_doc(snapshot_b64: &str, peer_id: u64) -> LoroDoc {
    let bytes = BASE64.decode(snapshot_b64).expect("valid snapshot b64");
    let doc = LoroDoc::new();
    doc.set_peer_id(peer_id).unwrap();
    doc.import(&bytes).expect("import snapshot");
    doc
}

fn op(host: &mut Host, who: &Caller, now: i64, key: &str, name: &str, params: Value) -> Value {
    let outcome = host.run(
        who,
        now,
        Action::Operation {
            key: key.into(),
            use_id: "Collaborative".into(),
            operation: name.into(),
            params,
        },
    );
    result(outcome)
}

#[test]
fn concurrent_edits_converge_and_auto_commit() {
    let mut host = Host::new(
        core(),
        note_spec(json!({
            "fields": ["title", "body", "meta", "tags"],
            "autoCommit": true,
            "history": { "enabled": true, "maxEntries": 3 }
        })),
    );

    changed(host.create(
        &alice(),
        "n1",
        json!({
            "title": "Hello",
            "body": "World",
            "meta": { "author": "alice" },
            "tags": ["a", "b"]
        }),
    ));

    let draft = op(&mut host, &alice(), 1_010, "n1", "readDraft", json!({}));
    let snap = draft["snapshot"].as_str().unwrap();

    // Alice and Bob fork from the same snapshot and edit concurrently.
    let doc_a = decode_doc(snap, 101);
    let vv_a = doc_a.oplog_vv();
    doc_a.get_text("body").insert(5, " from Alice").unwrap();
    doc_a.get_map("meta").insert("reviewed", true).unwrap();
    doc_a.commit();
    let upd_a = BASE64.encode(doc_a.export(ExportMode::updates(&vv_a)).unwrap());

    let doc_b = decode_doc(snap, 202);
    let vv_b = doc_b.oplog_vv();
    doc_b.get_text("body").insert(0, "Hi ").unwrap();
    doc_b.get_movable_list("tags").mov(0, 1).unwrap();
    doc_b.get_movable_list("tags").push("c").unwrap();
    doc_b.commit();
    let upd_b = BASE64.encode(doc_b.export(ExportMode::updates(&vv_b)).unwrap());

    let out_a = host.run(
        &alice(),
        1_020,
        Action::Operation {
            key: "n1".into(),
            use_id: "Collaborative".into(),
            operation: "applyUpdate".into(),
            params: json!({ "update": upd_a, "clientId": "tab-a" }),
        },
    );
    let cs_a = changed(out_a);
    assert_eq!(cs_a.signals.len(), 2); // draftUpdate + draftCommitted
    assert_eq!(cs_a.signals[0].name, "draftUpdate");
    assert_eq!(cs_a.signals[1].name, "draftCommitted");
    assert_eq!(cs_a.result["committed"], json!(true));
    assert_eq!(cs_a.result["seq"], json!(1));
    assert_eq!(cs_a.result["lastEditor"], json!("alice"));

    let res_b = op(
        &mut host,
        &bob(),
        1_030,
        "n1",
        "applyUpdate",
        json!({ "update": upd_b, "clientId": "tab-b" }),
    );
    assert_eq!(res_b["committed"], json!(true));
    assert_eq!(res_b["seq"], json!(2));
    assert_eq!(res_b["lastEditor"], json!("bob"));
    assert_eq!(res_b["values"]["body"], json!("Hi World from Alice"));
    assert_eq!(
        res_b["values"]["meta"],
        json!({ "author": "alice", "reviewed": true })
    );
    assert_eq!(res_b["values"]["tags"], json!(["b", "a", "c"]));

    // The committed row reflects the converged valid state.
    let row = host.memory.rows.get("n1").unwrap();
    assert_eq!(row.own.get("body"), Some(&json!("Hi World from Alice")));
    assert_eq!(row.own.get("tags"), Some(&json!(["b", "a", "c"])));

    // History recorded both commits.
    let hist = op(&mut host, &alice(), 1_040, "n1", "listHistory", json!({}));
    assert_eq!(hist["items"].as_array().unwrap().len(), 2);
    assert_eq!(hist["items"][1]["lastEditor"], json!("bob"));
}

#[test]
fn invalid_draft_stays_pending_until_fixed_leaving_row_valid() {
    let mut host = Host::new(
        core(),
        note_spec(json!({
            "fields": ["title", "body", "tags"],
            "autoCommit": true
        })),
    );

    changed(host.create(
        &alice(),
        "n1",
        json!({ "title": "Valid Title", "body": "Initial", "tags": ["x"] }),
    ));

    let draft = op(&mut host, &alice(), 1_010, "n1", "readDraft", json!({}));
    let doc_a = decode_doc(draft["snapshot"].as_str().unwrap(), 101);
    let vv0 = doc_a.oplog_vv();
    let len = doc_a.get_text("title").len_unicode();
    doc_a.get_text("title").delete(0, len).unwrap();
    doc_a.get_text("title").insert(0, "Hi").unwrap();
    doc_a.commit();
    let bad_upd = BASE64.encode(doc_a.export(ExportMode::updates(&vv0)).unwrap());

    let res = op(
        &mut host,
        &alice(),
        1_020,
        "n1",
        "applyUpdate",
        json!({ "update": bad_upd }),
    );
    assert_eq!(res["committed"], json!(false));
    assert_eq!(res["pending"], json!(true));
    assert!(!res["pendingReasons"].as_array().unwrap().is_empty());
    assert_eq!(res["pendingReasons"][0]["field"], json!("title"));

    // Committed row is still untouched.
    assert_eq!(
        host.memory.rows.get("n1").unwrap().own.get("title"),
        Some(&json!("Valid Title"))
    );

    // Explicit commit refuses with invalid_draft.
    let commit_out = host.run(
        &alice(),
        1_025,
        Action::Operation {
            key: "n1".into(),
            use_id: "Collaborative".into(),
            operation: "commit".into(),
            params: json!({}),
        },
    );
    assert_eq!(veto_of(commit_out).0, "invalid_draft");

    // Bob fixes the title to be >= 3 chars; auto-commit now succeeds.
    let vv1 = doc_a.oplog_vv();
    doc_a.get_text("title").insert(2, " there").unwrap();
    doc_a.commit();
    let fix_upd = BASE64.encode(doc_a.export(ExportMode::updates(&vv1)).unwrap());

    let fixed = op(
        &mut host,
        &bob(),
        1_030,
        "n1",
        "applyUpdate",
        json!({ "update": fix_upd }),
    );
    assert_eq!(fixed["committed"], json!(true));
    assert_eq!(fixed["pending"], json!(false));
    assert_eq!(fixed["pendingReasons"], json!([]));
    assert_eq!(fixed["contributors"], json!(["alice", "bob"]));
    assert_eq!(fixed["lastEditor"], json!("bob"));
    assert_eq!(
        host.memory.rows.get("n1").unwrap().own.get("title"),
        Some(&json!("Hi there"))
    );
}

#[test]
fn explicit_commit_discard_and_truncated_history() {
    let mut host = Host::new(
        core(),
        note_spec(json!({
            "fields": ["title", "body"],
            "autoCommit": false,
            "history": { "enabled": true, "maxEntries": 2 }
        })),
    );

    changed(host.create(
        &alice(),
        "n1",
        json!({ "title": "Title 0", "body": "Start" }),
    ));

    for i in 1..=3_i64 {
        let draft = op(
            &mut host,
            &alice(),
            1_000 + i * 100,
            "n1",
            "readDraft",
            json!({}),
        );
        let doc = decode_doc(draft["snapshot"].as_str().unwrap(), 100 + i as u64);
        let vv = doc.oplog_vv();
        doc.get_text("body").insert(0, &format!("{i}:")).unwrap();
        doc.commit();
        let upd = BASE64.encode(doc.export(ExportMode::updates(&vv)).unwrap());

        let applied = op(
            &mut host,
            &alice(),
            1_010 + i * 100,
            "n1",
            "applyUpdate",
            json!({ "update": upd }),
        );
        assert_eq!(applied["committed"], json!(false));
        assert_eq!(applied["pending"], json!(true));

        let committed = op(
            &mut host,
            &bob(),
            1_020 + i * 100,
            "n1",
            "commit",
            json!({}),
        );
        assert_eq!(committed["committed"], json!(true));
        // Multi-editor attribution: lastEditor is alice (the editor), committedBy is bob.
        assert_eq!(committed["lastEditor"], json!("alice"));
    }

    // History is truncated to maxEntries=2 (entries 2 and 3 kept).
    let hist = op(&mut host, &alice(), 2_000, "n1", "listHistory", json!({}));
    let items = hist["items"].as_array().unwrap();
    assert_eq!(items.len(), 2);
    assert_eq!(items[0]["entry"], json!(2));
    assert_eq!(items[1]["entry"], json!(3));

    // Apply an edit and discard it; draft reverts to committed body.
    let committed_body = host
        .memory
        .rows
        .get("n1")
        .unwrap()
        .own
        .get("body")
        .cloned()
        .unwrap();
    let draft = op(&mut host, &alice(), 2_010, "n1", "readDraft", json!({}));
    let doc = decode_doc(draft["snapshot"].as_str().unwrap(), 999);
    let vv = doc.oplog_vv();
    doc.get_text("body").insert(0, "UNWANTED ").unwrap();
    doc.commit();
    let upd = BASE64.encode(doc.export(ExportMode::updates(&vv)).unwrap());
    op(
        &mut host,
        &alice(),
        2_020,
        "n1",
        "applyUpdate",
        json!({ "update": upd }),
    );

    let discarded = op(&mut host, &alice(), 2_030, "n1", "discardDraft", json!({}));
    assert_eq!(discarded["discarded"], json!(true));
    assert_eq!(discarded["values"]["body"], committed_body);
}

#[test]
fn enforces_limits_rate_limiting_and_ephemeral_presence() {
    let mut host = Host::new(
        core(),
        note_spec(json!({
            "fields": ["title", "body"],
            "autoCommit": false,
            "maxUpdateBytes": 128,
            "maxUpdatesPerMinute": 2
        })),
    );

    changed(host.create(&alice(), "n1", json!({ "title": "Title", "body": "Body" })));

    // Update exceeding maxUpdateBytes is refused.
    let huge = BASE64.encode(vec![0_u8; 200]);
    let err = host.run(
        &alice(),
        1_010,
        Action::Operation {
            key: "n1".into(),
            use_id: "Collaborative".into(),
            operation: "applyUpdate".into(),
            params: json!({ "update": huge }),
        },
    );
    assert_eq!(veto_of(err).0, "update_too_large");

    // Rate limit: 2 updates allowed per minute, 3rd refused, allowed after 60s.
    let draft = op(&mut host, &alice(), 1_020, "n1", "readDraft", json!({}));
    let doc = decode_doc(draft["snapshot"].as_str().unwrap(), 501);
    for (idx, ts) in [(0, 1_030), (1, 1_040)] {
        let vv = doc.oplog_vv();
        doc.get_text("body").insert(idx, "x").unwrap();
        doc.commit();
        let upd = BASE64.encode(doc.export(ExportMode::updates(&vv)).unwrap());
        op(
            &mut host,
            &alice(),
            ts,
            "n1",
            "applyUpdate",
            json!({ "update": upd }),
        );
    }
    let vv = doc.oplog_vv();
    doc.get_text("body").insert(2, "x").unwrap();
    doc.commit();
    let upd3 = BASE64.encode(doc.export(ExportMode::updates(&vv)).unwrap());
    let rate_err = host.run(
        &alice(),
        1_050,
        Action::Operation {
            key: "n1".into(),
            use_id: "Collaborative".into(),
            operation: "applyUpdate".into(),
            params: json!({ "update": upd3 }),
        },
    );
    assert_eq!(veto_of(rate_err).0, "rate_limited");

    // After 60 seconds, window resets and succeeds.
    op(
        &mut host,
        &alice(),
        62_000,
        "n1",
        "applyUpdate",
        json!({ "update": upd3 }),
    );

    // Ephemeral presence signal is accepted and kept nowhere.
    let sig_out = host.run(
        &alice(),
        62_100,
        Action::Signal {
            key: "n1".into(),
            use_id: "Collaborative".into(),
            name: "presence".into(),
            data: json!({ "clientId": "tab-a", "state": { "cursor": 4 } }),
        },
    );
    let sig_cs = changed(sig_out);
    assert!(sig_cs.rows.is_empty());
    assert!(sig_cs.sub_rows.is_empty());
    assert_eq!(sig_cs.signals.len(), 1);
    assert_eq!(sig_cs.signals[0].name, "presence");

    // sendPresence operation also emits presence signal with zero row/sub-row writes.
    let op_pres = host.run(
        &alice(),
        62_200,
        Action::Operation {
            key: "n1".into(),
            use_id: "Collaborative".into(),
            operation: "sendPresence".into(),
            params: json!({ "clientId": "tab-a", "state": { "cursor": 9 } }),
        },
    );
    let op_pres_cs = changed(op_pres);
    assert!(op_pres_cs.rows.is_empty());
    assert!(op_pres_cs.sub_rows.is_empty());
    assert_eq!(op_pres_cs.signals.len(), 1);
    assert_eq!(op_pres_cs.signals[0].name, "presence");
    assert_eq!(op_pres_cs.signals[0].data["clientId"], "tab-a");
    assert_eq!(op_pres_cs.result["sent"], true);
}

#[test]
fn pending_draft_does_not_write_main_row_and_defer_commit_reason_holds_draft() {
    let mut host = Host::new(
        core(),
        note_spec(json!({
            "fields": ["title", "body"],
            "autoCommit": false
        })),
    );
    changed(host.create(
        &alice(),
        "v1",
        json!({ "title": "Committed", "body": "Initial" }),
    ));

    let draft = op(&mut host, &alice(), 1_010, "v1", "draft", json!({}));
    assert_eq!(draft["values"]["title"], "Committed");
    let doc = decode_doc(draft["snapshot"].as_str().unwrap(), 601);
    let vv = doc.oplog_vv();
    doc.get_text("body").insert(7, " keystroke").unwrap();
    doc.commit();
    let upd = BASE64.encode(doc.export(ExportMode::updates(&vv)).unwrap());

    // Pending draft update writes zero user collaborative fields (`own` is
    // empty) so committed row values stay untouched until commit.
    let pending_cs = changed(host.run(
        &alice(),
        1_020,
        Action::Operation {
            key: "v1".into(),
            use_id: "Collaborative".into(),
            operation: "applyUpdate".into(),
            params: json!({ "update": upd }),
        },
    ));
    for row_write in &pending_cs.rows {
        if let superschematic_rules::RowWrite::Update { own, .. } = row_write {
            assert!(
                own.is_empty(),
                "pending draft update must not modify own collaborative columns"
            );
        }
    }
    assert_eq!(pending_cs.result["committed"], false);
    assert_eq!(pending_cs.result["pending"], true);

    // Explicit commit produces exactly ONE RowWrite on the main row.
    let commit_cs = changed(host.run(
        &alice(),
        1_030,
        Action::Operation {
            key: "v1".into(),
            use_id: "Collaborative".into(),
            operation: "commit".into(),
            params: json!({}),
        },
    ));
    assert_eq!(commit_cs.rows.len(), 1);
    assert_eq!(commit_cs.result["committed"], true);
    assert_eq!(host.row("v1").own["body"], "Initial keystroke");

    // Host DB-constraint fallback (_deferCommitReason) keeps draft pending with
    // zero RowWrite even when autoCommit/commit=true.
    let vv2 = doc.oplog_vv();
    doc.get_text("title").insert(9, " Dup").unwrap();
    doc.commit();
    let upd2 = BASE64.encode(doc.export(ExportMode::updates(&vv2)).unwrap());
    let deferred_cs = changed(host.run(
        &alice(),
        1_040,
        Action::Operation {
            key: "v1".into(),
            use_id: "Collaborative".into(),
            operation: "applyUpdate".into(),
            params: json!({
                "update": upd2,
                "commit": true,
                "_deferCommitReason": {
                    "code": "db_constraint",
                    "message": "duplicate key value violates unique constraint"
                }
            }),
        },
    ));
    for row_write in &deferred_cs.rows {
        if let superschematic_rules::RowWrite::Update { own, .. } = row_write {
            assert!(own.is_empty());
        }
    }
    assert_eq!(deferred_cs.result["committed"], false);
    assert_eq!(deferred_cs.result["pending"], true);
    assert_eq!(
        deferred_cs.result["pendingReasons"][0]["code"],
        "db_constraint"
    );
    assert_eq!(host.row("v1").own["title"], "Committed");

    // discardDraft resets pending edits without modifying own columns.
    let discard_cs = changed(host.run(
        &alice(),
        1_050,
        Action::Operation {
            key: "v1".into(),
            use_id: "Collaborative".into(),
            operation: "discardDraft".into(),
            params: json!({}),
        },
    ));
    for row_write in &discard_cs.rows {
        if let superschematic_rules::RowWrite::Update { own, .. } = row_write {
            assert!(own.is_empty());
        }
    }
    assert_eq!(discard_cs.result["discarded"], true);
    let after_discard = op(&mut host, &alice(), 1_060, "v1", "readDraft", json!({}));
    assert_eq!(after_discard["pending"], false);
    assert_eq!(after_discard["values"]["title"], "Committed");
}

#[test]
fn compacts_pending_updates_and_enforces_max_document_bytes() {
    let mut host = Host::new(
        core(),
        note_spec(json!({
            "fields": ["title", "body"],
            "autoCommit": false,
            "compactAfterUpdates": 2,
            "maxDocumentBytes": 1024
        })),
    );
    changed(host.create(
        &alice(),
        "c1",
        json!({ "title": "Compact", "body": "Start" }),
    ));

    let draft = op(&mut host, &alice(), 1_010, "c1", "readDraft", json!({}));
    let doc = decode_doc(draft["snapshot"].as_str().unwrap(), 701);

    let vv1 = doc.oplog_vv();
    doc.get_text("body").insert(5, " one").unwrap();
    doc.commit();
    let r1 = op(
        &mut host,
        &alice(),
        1_020,
        "c1",
        "applyUpdate",
        json!({ "update": BASE64.encode(doc.export(ExportMode::updates(&vv1)).unwrap()) }),
    );
    assert_eq!(r1["compacted"], false);

    // Second pending update hits compactAfterUpdates=2 and compacts into snapshot.
    let vv2 = doc.oplog_vv();
    doc.get_text("body").insert(9, " two").unwrap();
    doc.commit();
    let r2 = op(
        &mut host,
        &alice(),
        1_030,
        "c1",
        "applyUpdate",
        json!({ "update": BASE64.encode(doc.export(ExportMode::updates(&vv2)).unwrap()) }),
    );
    assert_eq!(r2["compacted"], true);

    // Oversized document growth is refused with document_too_large (use
    // pseudo-random incompressible text so Loro's LZ4 snapshot exceeds 1024B).
    let vv3 = doc.oplog_vv();
    let mut state: u64 = 0x1234_5678_9abc_def0;
    let mut big_payload = String::with_capacity(2400);
    const ALPHABET: &[u8] =
        b"abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789!@#%^&*()_+-=[]{}|;:,.<>?";
    for _ in 0..2400 {
        state = state
            .wrapping_mul(6364136223846793005)
            .wrapping_add(1442695040888963407);
        let idx = ((state >> 33) as usize) % ALPHABET.len();
        big_payload.push(ALPHABET[idx] as char);
    }
    doc.get_text("body").insert(0, &big_payload).unwrap();
    doc.commit();
    let err = host.run(
        &alice(),
        1_040,
        Action::Operation {
            key: "c1".into(),
            use_id: "Collaborative".into(),
            operation: "applyUpdate".into(),
            params: json!({ "update": BASE64.encode(doc.export(ExportMode::updates(&vv3)).unwrap()) }),
        },
    );
    assert_eq!(veto_of(err).0, "document_too_large");
}

#[test]
fn shallow_snapshot_compaction_triggers_after_threshold() {
    let mut host = Host::new(
        core(),
        note_spec(json!({
            "fields": ["title", "body"],
            "autoCommit": true,
            "shallowAfterCommits": 2
        })),
    );
    changed(host.create(&alice(), "s1", json!({ "title": "Shallow", "body": "v0" })));

    let draft0 = op(&mut host, &alice(), 1_010, "s1", "readDraft", json!({}));
    let doc = decode_doc(draft0["snapshot"].as_str().unwrap(), 801);

    // Commit 1: not yet shallow
    let vv1 = doc.oplog_vv();
    doc.get_text("body").insert(2, "-v1").unwrap();
    doc.commit();
    op(
        &mut host,
        &alice(),
        1_020,
        "s1",
        "applyUpdate",
        json!({ "update": BASE64.encode(doc.export(ExportMode::updates(&vv1)).unwrap()) }),
    );
    let draft1 = op(&mut host, &alice(), 1_025, "s1", "readDraft", json!({}));
    assert_eq!(draft1["shallow"], false);

    // Commit 2: reaches shallowAfterCommits=2 -> stored snapshot becomes shallow!
    let vv2 = doc.oplog_vv();
    doc.get_text("body").insert(5, "-v2").unwrap();
    doc.commit();
    op(
        &mut host,
        &alice(),
        1_030,
        "s1",
        "applyUpdate",
        json!({ "update": BASE64.encode(doc.export(ExportMode::updates(&vv2)).unwrap()) }),
    );
    let draft2 = op(&mut host, &alice(), 1_035, "s1", "readDraft", json!({}));
    assert_eq!(draft2["shallow"], true);
    assert_eq!(draft2["values"]["body"], "v0-v1-v2");

    // Subsequent edits built on the shallow snapshot still merge and commit cleanly.
    let doc_after = decode_doc(draft2["snapshot"].as_str().unwrap(), 802);
    let vv3 = doc_after.oplog_vv();
    doc_after.get_text("body").insert(8, "-v3").unwrap();
    doc_after.commit();
    let res3 = op(
        &mut host,
        &alice(),
        1_040,
        "s1",
        "applyUpdate",
        json!({ "update": BASE64.encode(doc_after.export(ExportMode::updates(&vv3)).unwrap()) }),
    );
    assert_eq!(res3["committed"], true);
    assert_eq!(host.row("s1").own["body"], "v0-v1-v2-v3");
}

#[test]
fn ordinary_update_syncs_snapshot_and_disabled_history_refuses() {
    let mut host = Host::new(
        core(),
        note_spec(json!({
            "fields": ["title", "body"]
        })),
    );
    changed(host.create(
        &alice(),
        "o1",
        json!({ "title": "Original", "body": "Start" }),
    ));

    // listHistory refuses with no_history when history.enabled is false.
    let err = host.run(
        &alice(),
        1_010,
        Action::Operation {
            key: "o1".into(),
            use_id: "Collaborative".into(),
            operation: "listHistory".into(),
            params: json!({}),
        },
    );
    assert_eq!(veto_of(err).0, "no_history");

    // Ordinary row update syncs into Collaborative's Loro snapshot via after_change.
    let mut patch = serde_json::Map::new();
    patch.insert("title".into(), json!("Server Updated"));
    patch.insert("body".into(), json!("Replaced"));
    changed(host.run(
        &alice(),
        1_020,
        Action::Update {
            key: "o1".into(),
            patch,
            list_ops: std::collections::BTreeMap::new(),
        },
    ));
    let draft = op(&mut host, &alice(), 1_030, "o1", "readDraft", json!({}));
    assert_eq!(draft["values"]["title"], "Server Updated");
    assert_eq!(draft["values"]["body"], "Replaced");
    assert_eq!(draft["pending"], false);
}

// A field of Text.Markdown carries its scalar's pattern, `^[\s\S]*$`, in
// its schema, as the layout gives it (#1168): a merged draft of any text
// holds to it and commits.
#[test]
fn a_markdown_field_whose_pattern_has_white_space_commits() {
    let mut title = FieldSpec::new("title", "string");
    title.schema = Some(json!({
        "type": "string",
        "x-collaborative-kind": "text"
    }));
    let mut content = FieldSpec::new("content", "Text.Markdown");
    content.schema = Some(json!({
        "type": ["string", "null"],
        "pattern": "^[\\s\\S]*$",
        "x-collaborative-kind": "text"
    }));
    let spec = TypeSpec::new("Note")
        .with_field(title)
        .with_field(content)
        .with(UseSpec::on_type(
            "Collaborative",
            json!({ "fields": ["title", "content"], "history": { "enabled": true } }),
        ));
    let mut host = Host::new(core(), spec);
    changed(host.create(
        &alice(),
        "n1",
        json!({ "title": "Launch brief", "content": "The plan." }),
    ));

    let draft = op(&mut host, &alice(), 1_010, "n1", "readDraft", json!({}));
    let doc = decode_doc(draft["snapshot"].as_str().unwrap(), 101);
    let vv = doc.oplog_vv();
    doc.get_text("content").insert(0, "Ada was here. ").unwrap();
    doc.get_text("content")
        .insert(23, "\n\n- one\n- two")
        .unwrap();
    doc.commit();
    let update = BASE64.encode(doc.export(ExportMode::updates(&vv)).unwrap());

    let out = op(
        &mut host,
        &alice(),
        1_020,
        "n1",
        "applyUpdate",
        json!({ "update": update, "clientId": "tab-a" }),
    );
    assert_eq!(out["pendingReasons"], json!([]), "{out}");
    assert_eq!(out["committed"], json!(true), "{out}");
    assert_eq!(
        out["values"]["content"],
        json!("Ada was here. The plan.\n\n- one\n- two")
    );
    let row = host.memory.rows.get("n1").unwrap();
    assert_eq!(
        row.own.get("content"),
        Some(&json!("Ada was here. The plan.\n\n- one\n- two"))
    );
    let hist = op(&mut host, &alice(), 1_030, "n1", "listHistory", json!({}));
    assert_eq!(hist["items"].as_array().unwrap().len(), 1);
}

/// The draft stays over a delete, and a restore's patch is written into it as
/// an update's is (#1360), so the draft's next commit keeps it.
#[test]
fn a_restores_patch_reaches_the_draft() {
    let config = json!({"fields": ["title", "body", "meta", "tags"], "autoCommit": true});
    let mut host = Soft::new(core(), [note_spec(config)]);
    host.create(
        "Note",
        &alice(),
        1_000,
        "n1",
        json!({"title": "Hello", "body": "World", "meta": {}, "tags": []}),
    )
    .unwrap();
    host.delete("Note", &alice(), 1_010, "n1").unwrap();
    host.restore("Note", &alice(), 1_020, "n1", json!({"body": "Again"}))
        .unwrap();
    let draft = host
        .call(
            "Note",
            &alice(),
            1_030,
            "n1",
            "Collaborative.readDraft",
            json!({}),
        )
        .unwrap();
    let doc = decode_doc(draft["snapshot"].as_str().unwrap(), 101);
    assert_eq!(doc.get_text("body").to_string(), "Again");
    assert_eq!(doc.get_text("title").to_string(), "Hello");
}

/// Somebody with the row open: their copy of the draft.
struct Session {
    doc: LoroDoc,
    now: i64,
}

impl Session {
    fn open(host: &mut Host, peer: u64) -> Self {
        let draft = op(host, &bob(), 1_000, "n1", "readDraft", json!({}));
        Session {
            doc: decode_doc(draft["snapshot"].as_str().expect("a snapshot"), peer),
            now: 1_000,
        }
    }

    // hear runs a write another person makes and takes what it signals, as
    // the generated client does.
    fn hear(&mut self, host: &mut Host, action: Action) {
        self.now += 10;
        let changes = changed(host.run(&alice(), self.now, action));
        let updates: Vec<&Value> = changes
            .signals
            .iter()
            .filter(|signal| signal.name == "draftUpdate")
            .map(|signal| &signal.data)
            .collect();
        let [update] = updates[..] else {
            panic!("one update of the draft, not {updates:?}");
        };
        assert_eq!(update["committed"], json!(true));
        let bytes = BASE64
            .decode(update["update"].as_str().expect("bytes"))
            .expect("base64");
        let status = self.doc.import(&bytes).expect("it imports");
        assert_eq!(status.pending, None, "an edit is missing");
        assert_eq!(self.shown(), Value::Object(host.row("n1").own.clone()));
    }

    fn shown(&self) -> Value {
        json!({
            "title": self.doc.get_text("title").to_string(),
            "body": self.doc.get_text("body").to_string(),
            "meta": serde_json::to_value(self.doc.get_map("meta").get_deep_value()).unwrap(),
            "tags": serde_json::to_value(self.doc.get_movable_list("tags").get_deep_value()).unwrap(),
        })
    }

    // send makes an edit and sends it, which has to commit.
    fn send(&mut self, host: &mut Host, edit: impl FnOnce(&LoroDoc)) {
        self.now += 10;
        let from = self.doc.oplog_vv();
        edit(&self.doc);
        self.doc.commit();
        let update = self.doc.export(ExportMode::updates(&from)).unwrap();
        let sent = op(
            host,
            &bob(),
            self.now,
            "n1",
            "applyUpdate",
            json!({ "update": BASE64.encode(update), "clientId": "bob" }),
        );
        assert_eq!(sent["committed"], json!(true), "{sent}");
        assert_eq!(self.shown(), Value::Object(host.row("n1").own.clone()));
    }
}

/// Whatever plain field an update or a restored revision writes, an open
/// editor is told, or every edit they make after it waits for a change they
/// never get (#1360).
#[test]
fn an_open_editor_gets_a_write_of_any_field_and_can_go_on() {
    let first = json!({
        "title": "Hello",
        "body": "World",
        "meta": { "author": "alice" },
        "tags": ["a", "b"]
    });
    for patch in [
        json!({ "title": "Renamed" }),
        json!({ "body": "Rewritten" }),
        json!({ "meta": { "author": "carol", "seen": { "by": ["dan"] } } }),
        json!({ "tags": ["c"] }),
        json!({ "title": "Renamed", "body": "", "meta": {}, "tags": [] }),
    ] {
        let spec = note_spec(json!({ "fields": ["title", "body", "meta", "tags"] }))
            .with(UseSpec::on_type("Revisions", json!({})));
        let mut host = Host::new(core(), spec);
        changed(host.create(&alice(), "n1", first.clone()));
        let mut open = Session::open(&mut host, 101);

        let update = Action::Update {
            key: "n1".into(),
            patch: support::object(patch.clone()),
            list_ops: Default::default(),
        };
        open.hear(&mut host, update);
        open.send(&mut host, |doc| {
            doc.get_text("title").insert(0, "My ").unwrap();
            doc.get_movable_list("tags").push("mine").unwrap();
        });

        let restore = Action::Operation {
            key: "n1".into(),
            use_id: "Revisions".into(),
            operation: "restoreRevision".into(),
            params: json!({ "revision": 1 }),
        };
        open.hear(&mut host, restore);
        assert_eq!(open.shown(), first, "{patch}");
        open.send(&mut host, |doc| {
            doc.get_text("body").insert(5, "!").unwrap();
        });
        assert_eq!(open.shown()["body"], json!("World!"), "{patch}");
    }
}

/// A write of one field leaves the others' part of the draft as it is, so
/// what somebody changes in a list or a map meanwhile is the one they saw.
#[test]
fn a_write_of_one_field_does_not_write_the_others_again() {
    let spec = note_spec(json!({ "fields": ["title", "body", "meta", "tags"] }));
    let mut host = Host::new(core(), spec);
    let own = json!({ "title": "Hello", "body": "World", "meta": { "by": { "name": "al" } },
        "tags": ["a", "b"] });
    changed(host.create(&alice(), "n1", own));
    let open = Session::open(&mut host, 101);
    let from = open.doc.oplog_vv();
    open.doc.get_movable_list("tags").delete(0, 1).unwrap();
    let by = open.doc.get_by_str_path("meta/by").expect("by");
    let by = by.into_container().expect("a container");
    by.into_map().expect("a map").insert("name", "bo").unwrap();
    open.doc.commit();
    let update = open.doc.export(ExportMode::updates(&from)).unwrap();
    changed(host.update_at(&alice(), 1_010, "n1", json!({ "title": "Renamed" })));
    let sent = json!({ "update": BASE64.encode(update), "clientId": "bob" });
    let sent = op(&mut host, &bob(), 1_020, "n1", "applyUpdate", sent);
    assert_eq!(sent["values"]["tags"], json!(["b"]));
    assert_eq!(sent["values"]["title"], json!("Renamed"));
    assert_eq!(sent["values"]["meta"], json!({ "by": { "name": "bo" } }));
}
