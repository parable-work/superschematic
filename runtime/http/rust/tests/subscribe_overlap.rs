use std::collections::{BTreeMap, HashMap, HashSet};
use std::sync::atomic::{AtomicBool, AtomicI64, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use http_body_util::BodyExt;
use serde_json::{json, Value};

use superschematic_http_runtime::memorystore::{DisabledMemoryStore, InProcessMemoryStore, Ref};
use superschematic_http_runtime::singleflight::{SingleflightCache, SingleflightOptions};
use superschematic_http_runtime::subscribe::{
    attach_memory_store_subscriptions, publish_behavior_signals, serve_subscription_with_options,
    subscription_changes_ref, BehaviorSignal, OperationSubscribable, ServeSubscriptionOptions,
    ServeSubscriptionParams, SubscribableMode, SubscriptionCaller, SubscriptionErrorEvent,
    SubscriptionHub, SubscriptionNotice, SubscriptionSignal, SubscriptionWatch,
    SubscriptionWatchFilter, DEFAULT_MAX_BACKFILL_ROWS,
};
use superschematic_http_runtime::subscribe_ws::{
    decode_ws_frame, encode_ws_close_frame, encode_ws_text_frame, ws_accept_key, MultiplexConfig,
    MultiplexOperation, MultiplexSession,
};

static ISSUE_WATCHES: &[SubscriptionWatch] = &[SubscriptionWatch {
    table: "Issue",
    sql_table: "issue",
    key: None,
    by: &[],
    override_permission: None,
    audience_scoped: true,
}];

fn delta_config(retention_window_seconds: u64) -> OperationSubscribable {
    OperationSubscribable {
        watches: ISSUE_WATCHES,
        mode: SubscribableMode::Delta,
        cursor_field: Some("updatedAt"),
        max_backfill_rows: DEFAULT_MAX_BACKFILL_ROWS,
        retention_window_seconds,
        max_streams_per_caller: 200,
        min_interval_ms: 0,
        max_lifetime_seconds: 60,
        rerun_interval_seconds: 0,
    }
}

async fn next_sse_events(body: &mut axum::body::Body, timeout: Duration) -> Vec<(String, String)> {
    let Ok(Some(Ok(frame))) = tokio::time::timeout(timeout, body.frame()).await else {
        return Vec::new();
    };
    let Ok(bytes) = frame.into_data() else {
        return Vec::new();
    };
    let text = String::from_utf8_lossy(&bytes);
    let mut out = Vec::new();
    for block in text.split("\n\n") {
        let mut ev = String::new();
        let mut data = String::new();
        for line in block.lines() {
            if let Some(rest) = line.strip_prefix("event:") {
                ev = rest.trim().to_owned();
            } else if let Some(rest) = line.strip_prefix("data:") {
                if !data.is_empty() {
                    data.push('\n');
                }
                data.push_str(rest.trim_start());
            }
        }
        if !ev.is_empty() || !data.is_empty() {
            out.push((ev, data));
        }
    }
    out
}

// Compare the actual SSE stream and multiplexed session after each read.
// The SSE event name replaces "type", and only cursor frames carry an ID.
#[tokio::test]
async fn delta_resume_refresh_and_not_found_match_on_both_transports() {
    use superschematic_http_runtime::subscribe_outbound::OutboundReceiver;

    async fn expect(
        body: &mut axum::body::Body,
        rx: &mut OutboundReceiver<String>,
        event: &str,
        payload: Value,
    ) {
        let timeout = Duration::from_secs(2);
        let chunk = tokio::time::timeout(timeout, body.frame())
            .await
            .unwrap()
            .unwrap()
            .unwrap()
            .into_data()
            .unwrap();
        let id = payload["cursor"]
            .as_str()
            .map(|cursor| format!("id: {cursor}\n"))
            .unwrap_or_default();
        assert_eq!(chunk, format!("event: {event}\ndata: {payload}\n{id}\n"));
        let raw = tokio::time::timeout(timeout, rx.recv())
            .await
            .unwrap()
            .unwrap();
        let mut ws: Value = serde_json::from_str(&raw).unwrap();
        assert_eq!(
            ws.as_object_mut().unwrap().remove("type"),
            Some(json!(event))
        );
        assert_eq!(ws, payload);
    }

    let hub = SubscriptionHub::new();
    let mut config = delta_config(0);
    config.cursor_field = Some("rev");
    config.max_backfill_rows = 2;
    let a = json!({"id":"a", "rev":"A"});
    let b = json!({"id":"b", "rev":"B"});
    let c = json!({"id":"c", "rev":"C"});
    let page = Arc::new(Mutex::new(Ok(json!({"items":[a,b,c]}))));
    let current = Arc::clone(&page);
    let mut body = serve_subscription_with_options(
        ServeSubscriptionParams {
            config,
            hub: hub.clone(),
            path_params: BTreeMap::new(),
            caller: SubscriptionCaller::default(),
            last_event_id: Some("A|a".into()),
            recheck_auth: None,
            run: Box::new(move |_| Box::pin(std::future::ready(current.lock().unwrap().clone()))),
        },
        ServeSubscriptionOptions {
            sub_id: Some("s".into()),
            ..Default::default()
        },
    )
    .into_body();

    let current = Arc::clone(&page);
    let op = MultiplexOperation {
        config,
        check_open: None,
        run: Arc::new(move |_, _| Box::pin(std::future::ready(current.lock().unwrap().clone()))),
    };
    let (session, mut rx) = MultiplexSession::new(MultiplexConfig {
        hub: hub.clone(),
        operations: HashMap::from([("list".to_owned(), op)]),
        caller: SubscriptionCaller::default(),
        recheck_auth: None,
        max_subs_per_connection: 1,
        max_queue_frames: 0,
        max_queue_bytes: 0,
    });
    session
        .handle_message(r#"["SUB","s","list",{},"A|a"]"#)
        .await;
    expect(
        &mut body,
        &mut rx,
        "item",
        json!({"subId":"s","cursor":"B|b","data":b}),
    )
    .await;
    expect(
        &mut body,
        &mut rx,
        "eose",
        json!({"subId":"s","cursor":"B|b"}),
    )
    .await;

    // A was suppressed on resume, B delivered. Only C is new on a full read.
    hub.notify_all();
    expect(
        &mut body,
        &mut rx,
        "item",
        json!({"subId":"s","cursor":"C|c","data":c}),
    )
    .await;

    // The new version sorts earlier. It precedes the gone frame, whose
    // cursor still carries the high watermark and whose payload has no row.
    let revised = json!({"id":"c","rev":"A","note":"changed"});
    *page.lock().unwrap() = Ok(json!([a, revised]));
    hub.notify_all();
    expect(
        &mut body,
        &mut rx,
        "item",
        json!({"subId":"s","cursor":"A|c","data":revised}),
    )
    .await;
    expect(
        &mut body,
        &mut rx,
        "gone",
        json!({"subId":"s","cursor":"C|c","id":"b"}),
    )
    .await;

    *page.lock().unwrap() = Ok(revised);
    hub.notify_all();
    expect(
        &mut body,
        &mut rx,
        "gone",
        json!({"subId":"s","cursor":"C|c","id":"a"}),
    )
    .await;
    *page.lock().unwrap() = Err(SubscriptionErrorEvent {
        status: 404,
        code: "not_found".into(),
        message: "Missing".into(),
    });
    hub.notify_all();
    expect(
        &mut body,
        &mut rx,
        "gone",
        json!({"subId":"s","cursor":"C|c","id":"c"}),
    )
    .await;
    hub.notify_all();
    expect(
        &mut body,
        &mut rx,
        "closed",
        json!({"subId":"s","code":"not_found","status":404,"message":"Missing"}),
    )
    .await;
    assert_eq!(session.active_count(), 0);
    session.socket_closed();
    hub.close();
}

#[tokio::test]
async fn overlap_race_100_parallel_subscriptions_miss_zero_writes() {
    let hub = SubscriptionHub::new();
    let rows = Arc::new(Mutex::new(BTreeMap::<String, i64>::new()));
    let seq = Arc::new(AtomicI64::new(0));
    for i in 1..=5 {
        let s = seq.fetch_add(1, Ordering::SeqCst) + 1;
        rows.lock().unwrap().insert(format!("init-{i}"), 1000 + s);
    }

    let writer_hub = hub.clone();
    let writer_rows = Arc::clone(&rows);
    let writer_seq = Arc::clone(&seq);
    let writer = tokio::spawn(async move {
        for w in 1..=10 {
            tokio::time::sleep(Duration::from_millis(1)).await;
            let s = writer_seq.fetch_add(1, Ordering::SeqCst) + 1;
            let id = format!("live-{w}");
            writer_rows.lock().unwrap().insert(id.clone(), 2000 + s);
            writer_hub.notify(SubscriptionNotice {
                table: "issue".to_owned(),
                key: id,
                seq: Some(s),
                ..Default::default()
            });
        }
    });

    let mut bodies = Vec::with_capacity(100);
    for idx in 0..100 {
        let rows_c = Arc::clone(&rows);
        let resp = serve_subscription_with_options(
            ServeSubscriptionParams {
                config: delta_config(0),
                hub: hub.clone(),
                path_params: BTreeMap::new(),
                caller: SubscriptionCaller {
                    id: format!("user-{idx}"),
                    ..Default::default()
                },
                last_event_id: None,
                recheck_auth: None,
                run: Box::new(move |_| {
                    let rows_c = Arc::clone(&rows_c);
                    Box::pin(async move {
                        tokio::time::sleep(Duration::from_millis((idx % 4 + 1) as u64)).await;
                        let snap: Vec<Value> = rows_c
                            .lock()
                            .unwrap()
                            .iter()
                            .map(|(k, v)| json!({"id": k, "updatedAt": v}))
                            .collect();
                        Ok(Value::Array(snap))
                    })
                }),
            },
            ServeSubscriptionOptions {
                sub_id: Some(format!("sub-{idx}")),
                ..Default::default()
            },
        );
        assert_eq!(resp.status(), http::StatusCode::OK);
        bodies.push(resp.into_body());
    }

    writer.await.unwrap();

    // Final write after all opens completed.
    let s = seq.fetch_add(1, Ordering::SeqCst) + 1;
    rows.lock()
        .unwrap()
        .insert("after-all".to_owned(), 3000 + s);
    let expected: HashSet<String> = rows.lock().unwrap().keys().cloned().collect();
    hub.notify(SubscriptionNotice {
        table: "issue".to_owned(),
        key: "after-all".to_owned(),
        seq: Some(s),
        ..Default::default()
    });

    let mut handles = Vec::with_capacity(bodies.len());
    for mut body in bodies {
        let expected = expected.clone();
        handles.push(tokio::spawn(async move {
            let mut seen = HashSet::new();
            let mut saw_eose = false;
            let deadline = Instant::now() + Duration::from_secs(5);
            while seen.len() < expected.len() || !saw_eose {
                assert!(
                    Instant::now() < deadline,
                    "missing items: saw {}/{}, eose={saw_eose}",
                    seen.len(),
                    expected.len()
                );
                let events = next_sse_events(&mut body, Duration::from_secs(2)).await;
                assert!(!events.is_empty(), "stream ended early");
                for (ev, data) in events {
                    let parsed: Value = serde_json::from_str(&data).unwrap();
                    if ev == "item" {
                        if let Some(id) = parsed["data"]["id"].as_str() {
                            seen.insert(id.to_owned());
                        }
                    } else if ev == "eose" {
                        saw_eose = true;
                    }
                }
            }
            assert_eq!(seen, expected);
        }));
    }
    for h in handles {
        h.await.unwrap();
    }
    hub.close();
}

#[tokio::test]
async fn audience_revocation_emits_gone_with_zero_row_fields() {
    let hub = SubscriptionHub::new();
    let bob_can_see_1 = Arc::new(AtomicBool::new(true));
    let bob_can_see_2 = Arc::new(AtomicBool::new(true));
    let calls = Arc::new(AtomicUsize::new(0));

    let s1 = Arc::clone(&bob_can_see_1);
    let s2 = Arc::clone(&bob_can_see_2);
    let calls_c = Arc::clone(&calls);
    let hub_c = hub.clone();

    let resp = serve_subscription_with_options(
        ServeSubscriptionParams {
            config: delta_config(0),
            hub: hub.clone(),
            path_params: BTreeMap::new(),
            caller: SubscriptionCaller {
                id: "bob".to_owned(),
                ..Default::default()
            },
            last_event_id: None,
            recheck_auth: None,
            run: Box::new(move |_| {
                let s1 = Arc::clone(&s1);
                let s2 = Arc::clone(&s2);
                let calls_c = Arc::clone(&calls_c);
                let hub_c = hub_c.clone();
                Box::pin(async move {
                    let n = calls_c.fetch_add(1, Ordering::SeqCst) + 1;
                    let mut out = Vec::new();
                    if s1.load(Ordering::Acquire) {
                        out.push(json!({
                            "id": "issue-1",
                            "updatedAt": "2026-01-01T00:00:01Z",
                            "title": "Shared",
                            "secretBody": "TOP SECRET"
                        }));
                    }
                    if s2.load(Ordering::Acquire) {
                        out.push(json!({
                            "id": "issue-2",
                            "updatedAt": "2026-01-01T00:00:02Z",
                            "title": "MidBackfill",
                            "secretBody": "CLASSIFIED"
                        }));
                    }
                    if n == 1 {
                        // Audience downgrade landing DURING backfill!
                        s2.store(false, Ordering::Release);
                        hub_c.notify_table("issue", "issue-2");
                    }
                    Ok(Value::Array(out))
                })
            }),
        },
        ServeSubscriptionOptions {
            sub_id: Some("bob-sub".to_owned()),
            ..Default::default()
        },
    );

    let mut body = resp.into_body();
    let mut collected = Vec::new();
    while collected.len() < 4 {
        let evs = next_sse_events(&mut body, Duration::from_secs(2)).await;
        assert!(!evs.is_empty());
        collected.extend(evs);
    }
    assert_eq!(collected[0].0, "item");
    assert_eq!(collected[1].0, "item");
    assert_eq!(collected[2].0, "eose");
    assert_eq!(collected[3].0, "gone");
    let flush_gone: Value = serde_json::from_str(&collected[3].1).unwrap();
    assert_eq!(flush_gone["id"], "issue-2");
    assert_eq!(flush_gone.as_object().unwrap().len(), 3);
    assert!(!collected[3].1.contains("CLASSIFIED"));

    // Narrow issue-1 while live.
    bob_can_see_1.store(false, Ordering::Release);
    hub.notify_table("issue", "issue-1");
    let live_evs = next_sse_events(&mut body, Duration::from_secs(2)).await;
    assert_eq!(live_evs[0].0, "gone");
    let live_gone: Value = serde_json::from_str(&live_evs[0].1).unwrap();
    assert_eq!(live_gone["id"], "issue-1");
    assert_eq!(live_gone.as_object().unwrap().len(), 3);
    assert!(!live_evs[0].1.contains("TOP SECRET"));
    hub.close();
}

#[tokio::test]
async fn multiplex_ws_20_subs_unsub_and_auth_expiry() {
    let hub = SubscriptionHub::new();
    let channels = Arc::new(Mutex::new(HashMap::<String, Vec<Value>>::new()));
    for i in 0..20 {
        channels.lock().unwrap().insert(
            format!("ch-{i}"),
            vec![json!({"id": format!("m-{i}-1"), "updatedAt": "2026-01-01T00:00:01Z"})],
        );
    }
    let auth_ok = Arc::new(AtomicBool::new(true));

    static MSG_BY: &[SubscriptionWatchFilter] = &[SubscriptionWatchFilter {
        column: "channel_id",
        param: Some("channelId"),
    }];
    static MSG_WATCHES: &[SubscriptionWatch] = &[SubscriptionWatch {
        table: "Message",
        sql_table: "message",
        key: None,
        by: MSG_BY,
        override_permission: None,
        audience_scoped: false,
    }];

    let ch_run = Arc::clone(&channels);
    let mut ops = HashMap::new();
    ops.insert(
        "listMessages".to_owned(),
        MultiplexOperation {
            config: OperationSubscribable {
                watches: MSG_WATCHES,
                mode: SubscribableMode::Delta,
                cursor_field: Some("updatedAt"),
                max_backfill_rows: 100,
                retention_window_seconds: 0,
                max_streams_per_caller: 64,
                min_interval_ms: 0,
                max_lifetime_seconds: 60,
                rerun_interval_seconds: 0,
            },
            check_open: None,
            run: Arc::new(move |_caller, params| {
                let ch_run = Arc::clone(&ch_run);
                Box::pin(async move {
                    let ch = params
                        .get("channelId")
                        .and_then(Value::as_str)
                        .unwrap_or_default()
                        .to_owned();
                    let list = ch_run.lock().unwrap().get(&ch).cloned().unwrap_or_default();
                    Ok(Value::Array(list))
                })
            }),
        },
    );

    let auth_c = Arc::clone(&auth_ok);
    let (session, mut rx) = MultiplexSession::new(MultiplexConfig {
        hub: hub.clone(),
        operations: ops,
        caller: SubscriptionCaller {
            id: "alice".to_owned(),
            ..Default::default()
        },
        recheck_auth: Some(Arc::new(Box::new(move || {
            let auth_c = Arc::clone(&auth_c);
            Box::pin(async move {
                if auth_c.load(Ordering::Acquire) {
                    Ok(SubscriptionCaller {
                        id: "alice".to_owned(),
                        ..Default::default()
                    })
                } else {
                    Err(SubscriptionErrorEvent {
                        status: 401,
                        code: "unauthorized".to_owned(),
                        message: "Session expired".to_owned(),
                    })
                }
            })
        }))),
        max_subs_per_connection: 20,
        max_queue_frames: 256,
        max_queue_bytes: 0,
    });

    for i in 0..20 {
        session
            .handle_message(&format!(
                r#"["SUB","sub-{i}","listMessages",{{"channelId":"ch-{i}"}}]"#
            ))
            .await;
    }
    assert_eq!(session.active_count(), 20);

    // Wait for 20 eose frames.
    let mut eose = 0;
    while eose < 20 {
        let raw = tokio::time::timeout(Duration::from_secs(2), rx.recv())
            .await
            .unwrap()
            .unwrap();
        let v: Value = serde_json::from_str(&raw).unwrap();
        if v["type"] == "eose" {
            eose += 1;
        }
    }

    // 21st sub rejected with 429 too_many_subscriptions.
    session
        .handle_message(r#"["SUB","sub-overflow","listMessages",{"channelId":"ch-0"}]"#)
        .await;
    let ov_raw = tokio::time::timeout(Duration::from_secs(2), rx.recv())
        .await
        .unwrap()
        .unwrap();
    let ov: Value = serde_json::from_str(&ov_raw).unwrap();
    assert_eq!(ov["type"], "closed");
    assert_eq!(ov["code"], "too_many_subscriptions");
    assert_eq!(ov["status"], 429);

    // UNSUB sub-3.
    session.handle_message(r#"["UNSUB","sub-3"]"#).await;
    assert_eq!(session.active_count(), 19);
    let unsub_raw = rx.recv().await.unwrap();
    let unsub: Value = serde_json::from_str(&unsub_raw).unwrap();
    assert_eq!(unsub["code"], "unsubscribed");

    // Auth expiry closes all 19 remaining subs cleanly.
    auth_ok.store(false, Ordering::Release);
    let mut by = BTreeMap::new();
    by.insert("channel_id".to_owned(), "ch-0".to_owned());
    hub.notify(SubscriptionNotice {
        table: "message".to_owned(),
        key: "m-0-2".to_owned(),
        by: Some(by),
        ..Default::default()
    });

    let mut unauth_closed = 0;
    while unauth_closed < 19 {
        let raw = tokio::time::timeout(Duration::from_secs(2), rx.recv())
            .await
            .unwrap()
            .unwrap();
        let v: Value = serde_json::from_str(&raw).unwrap();
        if v["type"] == "closed" && v["code"] == "unauthorized" {
            unauth_closed += 1;
        }
    }
    assert!(session.is_closed());
    assert_eq!(session.active_count(), 0);

    // Verify RFC 6455 helper round-trip.
    assert_eq!(
        ws_accept_key("dGhlIHNhbXBsZSBub25jZQ=="),
        "s3pPLMBiTxaQ9kYGzzhZRbK+xOo="
    );
    let encoded = encode_ws_text_frame(b"hello");
    let (op, payload, consumed) = decode_ws_frame(&encoded).unwrap();
    assert_eq!(op, 0x1);
    assert_eq!(payload, b"hello");
    assert_eq!(consumed, encoded.len());
    let close_f = encode_ws_close_frame(1000, "bye");
    let (cop, _, _) = decode_ws_frame(&close_f).unwrap();
    assert_eq!(cop, 0x8);
}

#[tokio::test]
async fn drain_jitter_500_clients_local_echo_dedup_expired_cursor_and_singleflight() {
    // 1. Drain jitter across 500 clients.
    let hub = SubscriptionHub::new();
    let times = Arc::new(Mutex::new(Vec::<Duration>::with_capacity(500)));
    let start = Instant::now();
    let mut _guards = Vec::with_capacity(500);
    for _ in 0..500 {
        let t = Arc::clone(&times);
        _guards.push(hub.on_close(Arc::new(move || {
            t.lock().unwrap().push(start.elapsed());
        })));
    }
    hub.drain(Duration::from_millis(80)).await;
    let mut snap = times.lock().unwrap().clone();
    assert_eq!(snap.len(), 500);
    snap.sort();
    let spread = snap.last().unwrap().saturating_sub(*snap.first().unwrap());
    assert!(
        spread >= Duration::from_millis(30),
        "expected jitter spread >= 30ms, got {spread:?}"
    );

    // 2. Local-echo dedup over InProcessMemoryStore.
    let store = Arc::new(InProcessMemoryStore::new("sub-bus"));
    let ch = Ref::new("changes", "changes:all");
    let hub_a = SubscriptionHub::with_replica_id("rep-a");
    let hub_b = SubscriptionHub::with_replica_id("rep-b");
    let seen_a = Arc::new(AtomicUsize::new(0));
    let seen_b = Arc::new(AtomicUsize::new(0));
    let sa = Arc::clone(&seen_a);
    let sb = Arc::clone(&seen_b);
    let _ga = hub_a.register(
        &["issue"],
        "",
        Arc::new(move |_| {
            sa.fetch_add(1, Ordering::SeqCst);
        }),
    );
    let _gb = hub_b.register(
        &["issue"],
        "",
        Arc::new(move |_| {
            sb.fetch_add(1, Ordering::SeqCst);
        }),
    );

    let ba =
        attach_memory_store_subscriptions(Arc::clone(&store) as _, ch.clone(), hub_a.clone()).await;
    let bb = attach_memory_store_subscriptions(Arc::clone(&store) as _, ch, hub_b.clone()).await;

    hub_a.notify_local(SubscriptionNotice {
        table: "issue".to_owned(),
        key: "k-1".to_owned(),
        event_id: Some("evt-1".to_owned()),
        ..Default::default()
    });
    tokio::time::sleep(Duration::from_millis(30)).await;
    assert_eq!(seen_a.load(Ordering::SeqCst), 1);
    assert_eq!(seen_b.load(Ordering::SeqCst), 1);
    ba.close().await;
    bb.close().await;

    // 3. Expired cursor emits reset("cursor_expired").
    let reset_hub = SubscriptionHub::new();
    let fixed_now_ms = 1_780_315_200_000_i64; // 2026-06-01T12:00:00Z
    let resp = serve_subscription_with_options(
        ServeSubscriptionParams {
            config: delta_config(3600),
            hub: reset_hub.clone(),
            path_params: BTreeMap::new(),
            caller: SubscriptionCaller {
                id: "alice".to_owned(),
                ..Default::default()
            },
            last_event_id: Some("2026-06-01T09:00:00Z|old-1".to_owned()),
            recheck_auth: None,
            run: Box::new(|_| {
                Box::pin(async {
                    Ok(json!([{"id": "fresh-1", "updatedAt": "2026-06-01T11:59:00Z"}]))
                })
            }),
        },
        ServeSubscriptionOptions {
            sub_id: Some("s-reset".to_owned()),
            now_ms: Some(Arc::new(move || fixed_now_ms)),
            ..Default::default()
        },
    );
    let mut body = resp.into_body();
    let mut evs = Vec::new();
    while evs.len() < 3 {
        evs.extend(next_sse_events(&mut body, Duration::from_secs(2)).await);
    }
    assert_eq!(evs[0].0, "reset");
    assert!(evs[0].1.contains("cursor_expired"));
    assert_eq!(evs[1].0, "item");
    assert!(evs[1].1.contains("fresh-1"));
    assert_eq!(evs[2].0, "eose");
    reset_hub.close();

    // 4. SingleflightCache: 50 concurrent misses -> 1 DB read + fallback on timeout + default TTL=0.
    let cache = SingleflightCache::<Vec<String>>::new(SingleflightOptions {
        ttl: Duration::from_millis(200),
        leader_timeout: Duration::from_millis(40),
        ..Default::default()
    });
    let reads = Arc::new(AtomicUsize::new(0));
    let mut sf_handles = Vec::with_capacity(50);
    for _ in 0..50 {
        let c = cache.clone();
        let r = Arc::clone(&reads);
        sf_handles.push(tokio::spawn(async move {
            c.get_or_load("alice", |ctx| {
                let r = Arc::clone(&r);
                async move {
                    r.fetch_add(1, Ordering::SeqCst);
                    ctx.mark_checkout();
                    tokio::time::sleep(Duration::from_millis(15)).await;
                    Ok::<_, String>(vec!["team-a".to_owned()])
                }
            })
            .await
            .unwrap()
        }));
    }
    for h in sf_handles {
        assert_eq!(h.await.unwrap(), vec!["team-a".to_owned()]);
    }
    assert_eq!(reads.load(Ordering::SeqCst), 1);

    // Leader timeout fallback.
    let c1 = cache.clone();
    let slow_leader = tokio::spawn(async move {
        c1.get_or_load("slow", |_| async {
            tokio::time::sleep(Duration::from_millis(120)).await;
            Ok::<_, String>(vec!["slow".to_owned()])
        })
        .await
        .unwrap()
    });
    tokio::time::sleep(Duration::from_millis(5)).await;
    let fallback = cache
        .get_or_load("slow", |_| async {
            Ok::<_, String>(vec!["fallback".to_owned()])
        })
        .await
        .unwrap();
    assert_eq!(fallback, vec!["fallback".to_owned()]);
    let _ = slow_leader.await;

    // Default TTL is zero (no caching).
    let no_cache = SingleflightCache::<usize>::new(SingleflightOptions::default());
    assert!(no_cache.ttl().is_zero());
    let n = Arc::new(AtomicUsize::new(0));
    let n1 = Arc::clone(&n);
    let v1 = no_cache
        .get_or_load("k", |_| {
            let n1 = Arc::clone(&n1);
            async move { Ok::<_, ()>(n1.fetch_add(1, Ordering::SeqCst) + 1) }
        })
        .await
        .unwrap();
    let n2 = Arc::clone(&n);
    let v2 = no_cache
        .get_or_load("k", |_| {
            let n2 = Arc::clone(&n2);
            async move { Ok::<_, ()>(n2.fetch_add(1, Ordering::SeqCst) + 1) }
        })
        .await
        .unwrap();
    assert_eq!((v1, v2), (1, 2));
}

// A subscription on the multiplexed socket runs on the clock (#1053): with
// no notice it runs once its rerun interval after its last run, and sends
// the answer only when it changed. tokio's clock is paused.
#[tokio::test(start_paused = true)]
async fn multiplex_ws_rerun_interval_runs_on_the_clock() {
    static PRESENCE_WATCHES: &[SubscriptionWatch] = &[SubscriptionWatch {
        table: "Presence",
        sql_table: "presence",
        key: None,
        by: &[],
        override_permission: None,
        audience_scoped: false,
    }];
    let hub = SubscriptionHub::new();
    let quiet = Arc::new(AtomicBool::new(false));
    let runs = Arc::new(AtomicUsize::new(0));
    let quiet_c = Arc::clone(&quiet);
    let runs_c = Arc::clone(&runs);
    let mut ops = HashMap::new();
    ops.insert(
        "presence".to_owned(),
        MultiplexOperation {
            config: OperationSubscribable {
                watches: PRESENCE_WATCHES,
                mode: SubscribableMode::Snapshot,
                cursor_field: None,
                max_backfill_rows: DEFAULT_MAX_BACKFILL_ROWS,
                retention_window_seconds: 0,
                max_streams_per_caller: 4,
                min_interval_ms: 0,
                max_lifetime_seconds: 60,
                rerun_interval_seconds: 5,
            },
            check_open: None,
            run: Arc::new(move |_caller, _params| {
                let quiet_c = Arc::clone(&quiet_c);
                let runs_c = Arc::clone(&runs_c);
                Box::pin(async move {
                    runs_c.fetch_add(1, Ordering::SeqCst);
                    Ok(json!({"quiet": quiet_c.load(Ordering::Acquire)}))
                })
            }),
        },
    );
    let (session, mut rx) = MultiplexSession::new(MultiplexConfig {
        hub: hub.clone(),
        operations: ops,
        caller: SubscriptionCaller {
            id: "alice".to_owned(),
            ..Default::default()
        },
        recheck_auth: None,
        max_subs_per_connection: 4,
        max_queue_frames: 64,
        max_queue_bytes: 0,
    });
    session
        .handle_message(r#"["SUB","s1","presence",{}]"#)
        .await;
    for want in ["snapshot", "eose"] {
        let raw = tokio::time::timeout(Duration::from_secs(2), rx.recv())
            .await
            .unwrap()
            .unwrap();
        let v: Value = serde_json::from_str(&raw).unwrap();
        assert_eq!(v["type"], want, "got: {raw}");
    }

    tokio::time::sleep(Duration::from_millis(4900)).await;
    assert_eq!(runs.load(Ordering::SeqCst), 1);
    tokio::time::sleep(Duration::from_millis(200)).await;
    assert_eq!(runs.load(Ordering::SeqCst), 2);
    assert!(rx.try_recv().is_err(), "an unchanged answer sends nothing");

    quiet.store(true, Ordering::Release);
    tokio::time::sleep(Duration::from_millis(5000)).await;
    let raw = tokio::time::timeout(Duration::from_secs(2), rx.recv())
        .await
        .unwrap()
        .unwrap();
    let v: Value = serde_json::from_str(&raw).unwrap();
    assert_eq!(v["type"], "snapshot", "got: {raw}");
    assert_eq!(v["data"]["quiet"], true, "got: {raw}");
    hub.close();
}

/// A server attaches its hubs while its store is still connecting, since
/// opening a store never waits for it (D75). The bridge subscribes all the
/// same, so once the store is up a notice one replica's hub hears wakes the
/// other's (#696). A disabled store is no error: the hub keeps to its own
/// replica.
#[tokio::test]
async fn memory_store_bridge_attached_before_the_store_is_up() {
    let store = Arc::new(InProcessMemoryStore::new("shop-cache"));
    store.set_available(false);
    let ch = subscription_changes_ref("shop-db").unwrap();
    assert_eq!(ch.declaration, "subscription-changes");
    assert_eq!(ch.name, "subscription-changes:shop-db");
    let hub_a = SubscriptionHub::with_replica_id("rep-a");
    let hub_b = SubscriptionHub::with_replica_id("rep-b");
    let seen_b = Arc::new(AtomicUsize::new(0));
    let sb = Arc::clone(&seen_b);
    let _gb = hub_b.register(
        &["order"],
        "",
        Arc::new(move |_| {
            sb.fetch_add(1, Ordering::SeqCst);
        }),
    );
    let ba =
        attach_memory_store_subscriptions(Arc::clone(&store) as _, ch.clone(), hub_a.clone()).await;
    let bb =
        attach_memory_store_subscriptions(Arc::clone(&store) as _, ch.clone(), hub_b.clone()).await;
    store.set_available(true);
    hub_a.notify_local(SubscriptionNotice {
        table: "order".to_owned(),
        key: "o-1".to_owned(),
        event_id: Some("evt-1".to_owned()),
        ..Default::default()
    });
    tokio::time::sleep(Duration::from_millis(30)).await;
    assert_eq!(seen_b.load(Ordering::SeqCst), 1);

    let disabled = attach_memory_store_subscriptions(
        Arc::new(DisabledMemoryStore::new("shop-cache")),
        ch,
        hub_a.clone(),
    )
    .await;
    disabled.close().await;
    ba.close().await;
    bb.close().await;
}

/// A behavior signal one replica publishes reaches a stream on another
/// through their memory store (#696, #1169), its signal intact.
#[tokio::test]
async fn memory_store_bridge_carries_behavior_signals() {
    let store = Arc::new(InProcessMemoryStore::new("shop-cache"));
    let ch = subscription_changes_ref("shop-db").unwrap();
    let hub_a = SubscriptionHub::with_replica_id("rep-a");
    let hub_b = SubscriptionHub::with_replica_id("rep-b");
    let heard: Arc<Mutex<Vec<SubscriptionNotice>>> = Arc::default();
    let heard_b = Arc::clone(&heard);
    let _gb = hub_b.register(
        &["note"],
        "",
        Arc::new(move |notice| {
            if let Some(notice) = notice {
                heard_b.lock().unwrap().push(notice.clone());
            }
        }),
    );
    let ba =
        attach_memory_store_subscriptions(Arc::clone(&store) as _, ch.clone(), hub_a.clone()).await;
    let bb = attach_memory_store_subscriptions(Arc::clone(&store) as _, ch, hub_b.clone()).await;
    publish_behavior_signals(
        &hub_a,
        vec![BehaviorSignal {
            table: "note".to_owned(),
            key: Some("n-1".to_owned()),
            use_id: "Collaborative".to_owned(),
            name: "draftCommitted".to_owned(),
            data: json!({"committedBy": "bob", "seq": 2}),
            ephemeral: false,
        }],
    );
    tokio::time::sleep(Duration::from_millis(30)).await;
    {
        let heard = heard.lock().unwrap();
        assert_eq!(heard.len(), 1, "{heard:?}");
        assert_eq!(heard[0].origin.as_deref(), Some("rep-a"));
        assert_eq!(
            heard[0].signal,
            Some(SubscriptionSignal {
                use_id: "Collaborative".to_owned(),
                name: "draftCommitted".to_owned(),
                data: json!({"committedBy": "bob", "seq": 2}),
                ephemeral: false,
            })
        );
    }
    ba.close().await;
    bb.close().await;
}
