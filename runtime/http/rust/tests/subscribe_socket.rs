//! The multiplexed subscription socket (#927) on a real connection: the
//! upgrade and its accept key, a subscription run as a request to its
//! route, a change, a ping, the client's close; and a session whose client
//! falls behind closing as a slow consumer.

use std::collections::{BTreeMap, HashMap};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use axum::extract::{Path, Query};
use axum::routing::get;
use axum::{Json, Router};
use http::HeaderMap;
use serde_json::{json, Value};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpStream;

use superschematic_http_runtime::subscribe::{
    publish_behavior_signals, BehaviorSignal, OperationSubscribable, SubscribableMode,
    SubscriptionCaller, SubscriptionHub, SubscriptionWatch, DEFAULT_MAX_BACKFILL_ROWS,
};
use superschematic_http_runtime::subscribe_ws::{
    decode_ws_frame, route_request, route_run, serve_multiplex_websocket, ws_accept_key,
    MultiplexConfig, MultiplexOperation, MultiplexSession,
};

static THING_WATCHES: &[SubscriptionWatch] = &[SubscriptionWatch {
    table: "Thing",
    sql_table: "thing",
    key: Some("id"),
    by: &[],
    override_permission: None,
    audience_scoped: false,
}];

fn config(mode: SubscribableMode) -> OperationSubscribable {
    OperationSubscribable {
        watches: THING_WATCHES,
        mode,
        cursor_field: Some("updatedAt"),
        max_backfill_rows: DEFAULT_MAX_BACKFILL_ROWS,
        retention_window_seconds: 0,
        max_streams_per_caller: 8,
        min_interval_ms: 0,
        max_lifetime_seconds: 60,
        rerun_interval_seconds: 0,
    }
}

fn masked_frame(opcode: u8, payload: &[u8]) -> Vec<u8> {
    let mask = [0x11u8, 0x22, 0x33, 0x44];
    let mut out = vec![0x80 | opcode];
    if payload.len() < 126 {
        out.push(0x80 | payload.len() as u8);
    } else {
        out.push(0x80 | 126);
        out.extend_from_slice(&(payload.len() as u16).to_be_bytes());
    }
    out.extend_from_slice(&mask);
    out.extend(payload.iter().enumerate().map(|(i, b)| b ^ mask[i % 4]));
    out
}

struct Client {
    stream: TcpStream,
    buffer: Vec<u8>,
}

impl Client {
    async fn send(&mut self, opcode: u8, payload: &[u8]) {
        self.stream
            .write_all(&masked_frame(opcode, payload))
            .await
            .unwrap();
    }

    /// The next frame from the server: its opcode and payload.
    async fn frame(&mut self) -> (u8, Vec<u8>) {
        loop {
            if let Some((opcode, payload, used)) = decode_ws_frame(&self.buffer) {
                self.buffer.drain(..used);
                return (opcode, payload);
            }
            let mut chunk = [0u8; 4096];
            let read = tokio::time::timeout(Duration::from_secs(5), self.stream.read(&mut chunk))
                .await
                .expect("a frame in time")
                .unwrap();
            assert!(read > 0, "the server closed the connection");
            self.buffer.extend_from_slice(&chunk[..read]);
        }
    }

    async fn json(&mut self) -> Value {
        let (opcode, payload) = self.frame().await;
        assert_eq!(opcode, 0x1, "{}", String::from_utf8_lossy(&payload));
        serde_json::from_slice(&payload).unwrap()
    }
}

#[tokio::test]
async fn the_socket_runs_each_subscription_through_its_route() {
    let hub = SubscriptionHub::new();
    let status = Arc::new(Mutex::new("open".to_owned()));

    // The API's routes: what a subscription's run asks.
    let route_status = Arc::clone(&status);
    let routes: Router = Router::new().route(
        "/api/things/{id}",
        get(
            move |Path(id): Path<String>,
                  Query(query): Query<HashMap<String, String>>,
                  headers: HeaderMap| {
                let status = route_status.lock().unwrap().clone();
                async move {
                    Json(json!({"data": {
                        "id": id,
                        "status": status,
                        "verbose": query.get("verbose").cloned(),
                        "auth": headers.get("authorization").and_then(|v| v.to_str().ok()).map(str::to_owned),
                        "accept": headers.get("accept").and_then(|v| v.to_str().ok()).map(str::to_owned),
                        "upgrade": headers.get("upgrade").is_some(),
                    }}))
                }
            },
        ),
    );

    let socket_hub = hub.clone();
    let socket_routes = routes.clone();
    let app = routes.route(
        "/api/subscriptions",
        get(move |request: axum::extract::Request| {
            let hub = socket_hub.clone();
            let routes = socket_routes.clone();
            async move {
                serve_multiplex_websocket(request, move |parts| {
                    let mut operations = HashMap::new();
                    operations.insert(
                        "getThing".to_owned(),
                        MultiplexOperation {
                            config: config(SubscribableMode::Snapshot),
                            check_open: None,
                            run: route_run(routes, "/api/things/{id}", parts),
                        },
                    );
                    MultiplexConfig {
                        hub,
                        operations,
                        caller: SubscriptionCaller::default(),
                        recheck_auth: None,
                        max_subs_per_connection: 4,
                        max_queue_frames: 0,
                        max_queue_bytes: 0,
                    }
                })
            }
        }),
    );
    let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    tokio::spawn(async move {
        axum::serve(listener, app).await.unwrap();
    });

    // A plain GET is no upgrade.
    let mut plain = TcpStream::connect(addr).await.unwrap();
    plain
        .write_all(b"GET /api/subscriptions HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
        .await
        .unwrap();
    let mut answer = String::new();
    plain.read_to_string(&mut answer).await.unwrap();
    assert!(answer.starts_with("HTTP/1.1 400"), "{answer}");

    // The upgrade, with the key's accept.
    let mut stream = TcpStream::connect(addr).await.unwrap();
    let key = "dGhlIHNhbXBsZSBub25jZQ==";
    stream
        .write_all(
            format!(
                "GET /api/subscriptions HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\nAuthorization: Bearer u1\r\n\r\n"
            )
            .as_bytes(),
        )
        .await
        .unwrap();
    let mut head = Vec::new();
    while !head.ends_with(b"\r\n\r\n") {
        let mut byte = [0u8; 1];
        stream.read_exact(&mut byte).await.unwrap();
        head.push(byte[0]);
    }
    let head = String::from_utf8(head).unwrap().to_ascii_lowercase();
    assert!(head.starts_with("http/1.1 101"), "{head}");
    assert!(
        head.contains(&format!(
            "sec-websocket-accept: {}",
            ws_accept_key(key).to_ascii_lowercase()
        )),
        "{head}"
    );
    let mut client = Client {
        stream,
        buffer: Vec::new(),
    };

    // A subscription: its route's answer, with the path parameter in the
    // path, the other in the query, the socket's credentials, and JSON
    // asked for.
    client
        .send(
            0x1,
            br#"["SUB","s1","getThing",{"id":"t 1","verbose":true}]"#,
        )
        .await;
    let snapshot = client.json().await;
    assert_eq!(snapshot["type"], "snapshot", "{snapshot}");
    assert_eq!(snapshot["subId"], "s1");
    assert_eq!(snapshot["data"]["id"], "t 1", "{snapshot}");
    assert_eq!(snapshot["data"]["status"], "open");
    assert_eq!(snapshot["data"]["verbose"], "true");
    assert_eq!(snapshot["data"]["auth"], "Bearer u1");
    assert_eq!(snapshot["data"]["accept"], "application/json");
    assert_eq!(snapshot["data"]["upgrade"], false);
    assert_eq!(client.json().await["type"], "eose");

    // A change to the row.
    *status.lock().unwrap() = "closed".to_owned();
    hub.notify_table("thing", "t 1");
    let changed = client.json().await;
    assert_eq!(changed["type"], "snapshot", "{changed}");
    assert_eq!(changed["data"]["status"], "closed");

    // A behavior signal about the row is sent as a signal frame, and one
    // about another row not at all (#697, #1169): the pong that follows is
    // the next frame.
    let presence = |key: &str| BehaviorSignal {
        table: "thing".to_owned(),
        key: Some(key.to_owned()),
        use_id: "Collaborative".to_owned(),
        name: "presence".to_owned(),
        data: json!({"clientId": "b-1"}),
        ephemeral: true,
    };
    publish_behavior_signals(&hub, vec![presence("t 1")]);
    assert_eq!(
        client.json().await,
        json!({"type": "signal", "subId": "s1", "signal": {"useId": "Collaborative", "name": "presence", "data": {"clientId": "b-1"}, "ephemeral": true}})
    );
    publish_behavior_signals(&hub, vec![presence("t 2")]);

    // A ping's pong carries its payload.
    client.send(0x9, b"beat").await;
    assert_eq!(client.frame().await, (0xA, b"beat".to_vec()));

    // An unknown operation closes that subscription alone.
    client.send(0x1, br#"["SUB","s2","nope",{}]"#).await;
    let refused = client.json().await;
    assert_eq!(refused["code"], "not_found", "{refused}");

    // The client's close is answered with a close.
    client.send(0x8, &1000u16.to_be_bytes()).await;
    let (opcode, _) = client.frame().await;
    assert_eq!(opcode, 0x8);
    hub.close();
}

#[test]
fn a_route_request_needs_each_path_parameter() {
    let (parts, ()) = http::Request::builder()
        .uri("/api/subscriptions")
        .header("authorization", "Bearer u1")
        .header("sec-websocket-key", "k")
        .header("upgrade", "websocket")
        .body(())
        .unwrap()
        .into_parts();
    let mut params = BTreeMap::new();
    params.insert("tags".to_owned(), json!(["a", "b c"]));
    let err = route_request("/api/things/{id}", &params, &parts).unwrap_err();
    assert_eq!(err.status, 400);
    assert!(err.message.contains("id"), "{}", err.message);

    params.insert("id".to_owned(), json!(7));
    let request = route_request("/api/things/{id}", &params, &parts).unwrap();
    assert_eq!(request.uri(), "/api/things/7?tags=a&tags=b+c");
    assert_eq!(request.headers()["authorization"], "Bearer u1");
    assert!(request.headers().get("sec-websocket-key").is_none());
    assert!(request.headers().get("upgrade").is_none());
}

/// A client that reads nothing past the socket's queue gets
/// `closed("slow_consumer")` for each subscription in place of the frames
/// it had not read, and the socket closes with 1008 (#927).
#[tokio::test]
async fn a_session_past_its_queue_closes_as_a_slow_consumer() {
    let hub = SubscriptionHub::new();
    let mut operations = HashMap::new();
    operations.insert(
        "listThings".to_owned(),
        MultiplexOperation {
            config: config(SubscribableMode::Delta),
            check_open: None,
            run: Arc::new(|_caller, _params| {
                Box::pin(async {
                    Ok(Value::Array(
                        (0..10)
                            .map(|n| json!({"id": format!("t{n}"), "updatedAt": n}))
                            .collect(),
                    ))
                })
            }),
        },
    );
    let (session, mut rx) = MultiplexSession::new(MultiplexConfig {
        hub: hub.clone(),
        operations,
        caller: SubscriptionCaller {
            id: "slow".to_owned(),
            ..Default::default()
        },
        recheck_auth: None,
        max_subs_per_connection: 4,
        max_queue_frames: 4,
        max_queue_bytes: 0,
    });
    session
        .handle_message(r#"["SUB","s1","listThings",{}]"#)
        .await;
    tokio::time::sleep(Duration::from_millis(50)).await;

    let mut frames = Vec::new();
    while let Some(raw) = tokio::time::timeout(Duration::from_secs(2), rx.recv())
        .await
        .unwrap()
    {
        frames.push(serde_json::from_str::<Value>(&raw).unwrap());
    }
    assert_eq!(frames.len(), 1, "{frames:?}");
    assert_eq!(frames[0]["type"], "closed");
    assert_eq!(frames[0]["subId"], "s1");
    assert_eq!(frames[0]["code"], "slow_consumer");
    assert!(session.is_closed());
    assert_eq!(session.close_frame(), (1008, "slow_consumer".to_owned()));
    tokio::time::sleep(Duration::from_millis(20)).await;
    assert_eq!(hub.active_streams(Some("slow")), 0);
}
