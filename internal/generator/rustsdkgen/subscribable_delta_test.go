package rustsdkgen

// subscribableRustSDKDeltaTest runs the generated crate against fake servers
// that send #927's delta frames and a fake multiplexed socket
// (TestRustSDKSubscribableLiveSSE writes it beside subscribable.rs): a delta
// list yields its rows, a cursor resumes, a reset clears it, a 401 on an
// open stream refreshes once, and a multiplexed reset keeps its
// subscription without a second SUB.
const subscribableRustSDKDeltaTest = `use std::io::{BufRead, BufReader, Read, Write};
use std::net::{TcpListener, TcpStream};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::Duration;

use SDK_CRATE::{ClientConfig, ShopApiSdk, SubscribeOptions, SubscriptionEvent};

fn read_request_line(stream: &TcpStream) -> String {
    let mut reader = BufReader::new(stream.try_clone().unwrap());
    let mut line = String::new();
    reader.read_line(&mut line).unwrap();
    loop {
        let mut h = String::new();
        reader.read_line(&mut h).unwrap();
        if h.trim_end().is_empty() {
            break;
        }
    }
    line.trim_end().to_string()
}

/// The request line of a WebSocket upgrade and its Sec-WebSocket-Key.
fn read_upgrade(stream: &TcpStream) -> (String, String) {
    let mut reader = BufReader::new(stream.try_clone().unwrap());
    let mut line = String::new();
    reader.read_line(&mut line).unwrap();
    let mut key = String::new();
    loop {
        let mut h = String::new();
        reader.read_line(&mut h).unwrap();
        if h.trim_end().is_empty() {
            break;
        }
        if let Some((name, value)) = h.split_once(':') {
            if name.trim().eq_ignore_ascii_case("sec-websocket-key") {
                key = value.trim().to_string();
            }
        }
    }
    (line.trim_end().to_string(), key)
}

fn send_stream(stream: &mut TcpStream, body: &str) {
    write!(
        stream,
        "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
        body.len()
    )
    .unwrap();
    stream.flush().unwrap();
}

#[tokio::test]
async fn delta_list_yields_rows_and_resumes_by_cursor() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let base_url = format!("http://{}", listener.local_addr().unwrap());
    let lines: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
    let lines_server = Arc::clone(&lines);
    let handle = thread::spawn(move || {
        let bodies = [
            concat!(
                "id: 01|ord-1\nevent: item\ndata: {\"subId\":\"listOrders\",\"cursor\":\"01|ord-1\",\"data\":{\"id\":\"ord-1\",\"status\":\"open\"}}\n\n",
                "id: 02|ord-2\nevent: item\ndata: {\"subId\":\"listOrders\",\"cursor\":\"02|ord-2\",\"data\":{\"id\":\"ord-2\",\"status\":\"paid\"}}\n\n",
                "id: 02|ord-2\nevent: eose\ndata: {\"subId\":\"listOrders\",\"cursor\":\"02|ord-2\"}\n\n",
                "id: 03|ord-1\nevent: gone\ndata: {\"subId\":\"listOrders\",\"cursor\":\"03|ord-1\",\"id\":\"ord-1\"}\n\n",
                "event: closed\ndata: {\"subId\":\"listOrders\",\"code\":\"server_draining\"}\n\n",
            ),
            "event: reset\ndata: {\"subId\":\"listOrders\",\"reason\":\"cursor_expired\"}\n\n",
            concat!(
                "id: 04|ord-3\nevent: item\ndata: {\"subId\":\"listOrders\",\"cursor\":\"04|ord-3\",\"data\":{\"id\":\"ord-3\",\"status\":\"new\"}}\n\n",
                "event: error\ndata: {\"status\":403,\"code\":\"forbidden\",\"message\":\"revoked\"}\n\n",
            ),
        ];
        for body in bodies {
            let (mut stream, _) = listener.accept().unwrap();
            lines_server.lock().unwrap().push(read_request_line(&stream));
            send_stream(&mut stream, body);
        }
    });

    let seen: Arc<Mutex<Vec<String>>> = Arc::new(Mutex::new(Vec::new()));
    let (eose, gone, reset, closed) = (Arc::clone(&seen), Arc::clone(&seen), Arc::clone(&seen), Arc::clone(&seen));
    let opts = SubscribeOptions {
        retry_delay: Some(Duration::from_millis(5)),
        max_retry_delay: Some(Duration::from_millis(10)),
        on_eose: Some(Arc::new(move |ev| eose.lock().unwrap().push(format!("eose {}", ev.cursor)))),
        on_gone: Some(Arc::new(move |ev| gone.lock().unwrap().push(format!("gone {}", ev.id)))),
        on_reset: Some(Arc::new(move |ev| reset.lock().unwrap().push(format!("reset {}", ev.reason)))),
        on_closed: Some(Arc::new(move |ev| closed.lock().unwrap().push(format!("closed {}", ev.code)))),
        ..Default::default()
    };
    let sdk = ShopApiSdk::new(ClientConfig::with_base_url(base_url, None, None)).unwrap();
    let mut stream = sdk.orders.subscribe_list_orders(Some(opts)).unwrap();
    let mut rows = Vec::new();
    loop {
        match stream.next().await.expect("an item or the terminal error") {
            Ok(row) => rows.push(format!("{}={}", row.id, row.status)),
            Err(err) => {
                assert_eq!(err.status_code(), Some(403), "{err:?} rows={rows:?} seen={:?} lines={:?}", seen.lock().unwrap(), lines.lock().unwrap());
                break;
            }
        }
    }
    handle.join().unwrap();
    assert_eq!(rows, ["ord-1=open", "ord-2=paid", "ord-3=new"]);
    assert_eq!(
        *seen.lock().unwrap(),
        ["eose 02|ord-2", "gone ord-1", "closed server_draining", "reset cursor_expired"]
    );
    assert_eq!(
        *lines.lock().unwrap(),
        [
            "GET /api/orders HTTP/1.1",
            "GET /api/orders?cursor=03%7Cord-1 HTTP/1.1",
            "GET /api/orders HTTP/1.1",
        ]
    );
}

#[tokio::test]
async fn open_stream_401_refreshes_once_until_a_value() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let base_url = format!("http://{}", listener.local_addr().unwrap());
    let handle = thread::spawn(move || {
        let closed = "event: closed\ndata: {\"subId\":\"getOrder\",\"code\":\"unauthorized\",\"status\":401,\"message\":\"expired\"}\n\n";
        let first = format!("id: 1:a\nevent: data\ndata: {{\"id\":\"ord-1\",\"status\":\"open\"}}\n\n{closed}");
        for body in [first.as_str(), closed] {
            let (mut stream, _) = listener.accept().unwrap();
            let _ = read_request_line(&stream);
            send_stream(&mut stream, body);
        }
    });

    let refreshes = Arc::new(AtomicUsize::new(0));
    let counter = Arc::clone(&refreshes);
    let mut cfg = ClientConfig::with_base_url(base_url, Some("tok".to_string()), None);
    cfg.refresh_auth_token = Some(Arc::new(move || {
        counter.fetch_add(1, Ordering::SeqCst);
        Box::pin(async { Ok("fresh-tok".to_string()) })
    }));
    let sdk = ShopApiSdk::new(cfg).unwrap();
    let opts = SubscribeOptions {
        retry_delay: Some(Duration::from_millis(5)),
        ..Default::default()
    };
    let mut stream = sdk.orders.subscribe_get_order("ord-1".to_string(), Some(opts)).unwrap();
    let first = stream.next().await.expect("first").expect("first ok");
    assert_eq!(first.status, "open");
    let err = stream.next().await.expect("terminal").expect_err("a 401");
    assert_eq!(err.status_code(), Some(401));
    assert!(stream.next().await.is_none());
    handle.join().unwrap();
    assert_eq!(refreshes.load(Ordering::SeqCst), 1);
}

fn read_ws_text(stream: &mut TcpStream) -> Option<String> {
    let mut head = [0u8; 2];
    stream.read_exact(&mut head).ok()?;
    let mut len = u64::from(head[1] & 0x7f);
    if len == 126 {
        let mut ext = [0u8; 2];
        stream.read_exact(&mut ext).ok()?;
        len = u64::from(u16::from_be_bytes(ext));
    } else if len == 127 {
        let mut ext = [0u8; 8];
        stream.read_exact(&mut ext).ok()?;
        len = u64::from_be_bytes(ext);
    }
    let mut mask = [0u8; 4];
    if head[1] & 0x80 != 0 {
        stream.read_exact(&mut mask).ok()?;
    }
    let mut payload = vec![0u8; usize::try_from(len).ok()?];
    stream.read_exact(&mut payload).ok()?;
    for (i, b) in payload.iter_mut().enumerate() {
        *b ^= mask[i % 4];
    }
    match head[0] & 0x0f {
        0x1 | 0x2 => String::from_utf8(payload).ok(),
        0x8 => None,
        _ => Some(String::new()),
    }
}

fn write_ws_text(stream: &mut TcpStream, text: &str) {
    let data = text.as_bytes();
    let mut frame = vec![0x81u8];
    if data.len() <= 125 {
        frame.push(u8::try_from(data.len()).unwrap());
    } else {
        frame.push(126);
        frame.extend_from_slice(&u16::try_from(data.len()).unwrap().to_be_bytes());
    }
    frame.extend_from_slice(data);
    stream.write_all(&frame).unwrap();
    stream.flush().unwrap();
}

#[tokio::test]
async fn multiplexed_reset_keeps_the_subscription() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let base_url = format!("http://{}", listener.local_addr().unwrap());
    let subs: Arc<Mutex<Vec<serde_json::Value>>> = Arc::new(Mutex::new(Vec::new()));
    let subs_server = Arc::clone(&subs);
    let handle = thread::spawn(move || {
        let (mut stream, _) = listener.accept().unwrap();
        let (line, key) = read_upgrade(&stream);
        assert_eq!(line, "GET /api/subscriptions HTTP/1.1");
        write!(
            stream,
            "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: {}\r\n\r\n",
            SDK_CRATE::subscribe::websocket_accept(&key)
        )
        .unwrap();
        stream.set_read_timeout(Some(Duration::from_millis(300))).unwrap();
        while let Some(text) = read_ws_text(&mut stream) {
            let Ok(frame) = serde_json::from_str::<serde_json::Value>(&text) else {
                continue;
            };
            if frame[0] != "SUB" {
                continue;
            }
            let sub_id = frame[1].as_str().unwrap_or_default().to_string();
            subs_server.lock().unwrap().push(frame);
            for out in [
                serde_json::json!({"type": "reset", "subId": sub_id, "reason": "cursor_expired"}),
                serde_json::json!({"type": "item", "subId": sub_id, "cursor": "c1", "data": {"id": "ord-1", "status": "open"}}),
                serde_json::json!({"type": "eose", "subId": sub_id, "cursor": "c1"}),
            ] {
                write_ws_text(&mut stream, &out.to_string());
            }
        }
    });

    let sdk = ShopApiSdk::new(ClientConfig::with_base_url(base_url, None, None)).unwrap();
    let client = sdk.subscriptions(None);
    let mut sub = client
        .subscribe("listOrders", serde_json::json!({}), Some("stale".to_string()))
        .await
        .unwrap();
    let mut kinds = Vec::new();
    for _ in 0..3 {
        let ev = tokio::time::timeout(Duration::from_secs(5), sub.next())
            .await
            .expect("an event in time")
            .expect("an event")
            .expect("not an error");
        kinds.push(match ev {
            SubscriptionEvent::Reset(_) => "reset",
            SubscriptionEvent::Item { .. } => "item",
            SubscriptionEvent::Eose(_) => "eose",
            _ => "other",
        });
    }
    assert_eq!(kinds, ["reset", "item", "eose"]);
    handle.join().unwrap();
    let subs = subs.lock().unwrap();
    assert_eq!(subs.len(), 1, "{subs:?}");
    assert_eq!(subs[0][4], "stale");
}
`
