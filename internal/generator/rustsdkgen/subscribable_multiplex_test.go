package rustsdkgen

// subscribableRustSDKMultiplexTest is tests/subscribable_multiplex.rs of the
// generated SDK crate (#927), beside subscribable_delta.rs, whose helpers
// it does not share: the multiplexed client against fake sockets. It
// checks the server's Sec-WebSocket-Accept, answers a ping, closes its
// socket on close, ends a subscription that falls a buffer behind with a
// slow_consumer error instead of dropping an event, and speaks TLS to an
// https base URL.
const subscribableRustSDKMultiplexTest = `use std::io::{BufRead, BufReader, Read, Write};
use std::net::{TcpListener, TcpStream};
use std::thread;
use std::time::Duration;

use SDK_CRATE::subscribe::websocket_accept;
use SDK_CRATE::{ClientConfig, ShopApiSdk, SubscriptionClientOptions, SubscriptionEvent};

fn read_upgrade(stream: &TcpStream) -> String {
    let mut reader = BufReader::new(stream.try_clone().unwrap());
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
    key
}

fn accept(stream: &mut TcpStream, accept: &str) {
    write!(
        stream,
        "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: {accept}\r\n\r\n"
    )
    .unwrap();
}

/// One client frame: its opcode and unmasked payload.
fn read_frame(stream: &mut TcpStream) -> Option<(u8, Vec<u8>)> {
    let mut head = [0u8; 2];
    stream.read_exact(&mut head).ok()?;
    assert!(head[1] & 0x80 != 0, "a client frame is masked");
    let mut len = u64::from(head[1] & 0x7f);
    if len == 126 {
        let mut ext = [0u8; 2];
        stream.read_exact(&mut ext).ok()?;
        len = u64::from(u16::from_be_bytes(ext));
    }
    let mut mask = [0u8; 4];
    stream.read_exact(&mut mask).ok()?;
    let mut payload = vec![0u8; usize::try_from(len).ok()?];
    stream.read_exact(&mut payload).ok()?;
    for (i, b) in payload.iter_mut().enumerate() {
        *b ^= mask[i % 4];
    }
    Some((head[0] & 0x0f, payload))
}

fn write_frame(stream: &mut TcpStream, opcode: u8, data: &[u8]) {
    let mut frame = vec![0x80 | opcode, u8::try_from(data.len()).unwrap()];
    frame.extend_from_slice(data);
    stream.write_all(&frame).unwrap();
    stream.flush().unwrap();
}

/// Waits for a fake server's thread off the test's one runtime thread, so
/// the client's tasks run meanwhile.
async fn join(handle: thread::JoinHandle<()>) {
    tokio::task::spawn_blocking(move || handle.join().unwrap())
        .await
        .unwrap();
}

fn sdk(base_url: String) -> ShopApiSdk {
    ShopApiSdk::new(ClientConfig::with_base_url(base_url, None, None)).unwrap()
}

fn options(buffer: Option<usize>) -> Option<SubscriptionClientOptions> {
    Some(SubscriptionClientOptions {
        retry_delay: Some(Duration::from_millis(5)),
        max_retry_delay: Some(Duration::from_millis(10)),
        max_consecutive_failures: Some(1),
        buffer,
        ..Default::default()
    })
}

#[test]
fn the_accept_key_is_rfc_6455s() {
    assert_eq!(websocket_accept("dGhlIHNhbXBsZSBub25jZQ=="), "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=");
}

#[tokio::test]
async fn a_wrong_accept_key_is_refused() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let base_url = format!("http://{}", listener.local_addr().unwrap());
    let handle = thread::spawn(move || {
        let (mut stream, _) = listener.accept().unwrap();
        let _ = read_upgrade(&stream);
        accept(&mut stream, "not-the-key");
        thread::sleep(Duration::from_millis(200));
    });
    let client = sdk(base_url).subscriptions(options(None));
    let mut sub = client
        .subscribe("listOrders", serde_json::json!({}), None)
        .await
        .unwrap();
    let err = tokio::time::timeout(Duration::from_secs(5), sub.next())
        .await
        .expect("an answer in time")
        .expect("an event")
        .expect_err("a refused upgrade");
    assert!(err.to_string().contains("Sec-WebSocket-Accept"), "{err}");
    join(handle).await;
}

#[tokio::test]
async fn a_ping_is_answered_and_close_closes_the_socket() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let base_url = format!("http://{}", listener.local_addr().unwrap());
    let handle = thread::spawn(move || {
        let (mut stream, _) = listener.accept().unwrap();
        let key = read_upgrade(&stream);
        accept(&mut stream, &websocket_accept(&key));
        stream.set_read_timeout(Some(Duration::from_secs(5))).unwrap();
        let (opcode, sub) = read_frame(&mut stream).expect("SUB");
        assert_eq!(opcode, 0x1);
        let sub: serde_json::Value = serde_json::from_slice(&sub).unwrap();
        assert_eq!(sub[0], "SUB");
        write_frame(&mut stream, 0x9, b"hb");
        assert_eq!(read_frame(&mut stream), Some((0xA, b"hb".to_vec())), "the ping's pong");
        let item = serde_json::json!({"type": "item", "subId": sub[1], "cursor": "c1", "data": {"id": "ord-1"}});
        write_frame(&mut stream, 0x1, item.to_string().as_bytes());
        let (opcode, payload) = read_frame(&mut stream).expect("a close frame");
        assert_eq!(opcode, 0x8);
        assert_eq!(payload, 1000u16.to_be_bytes());
        // The client shuts its side of the socket after its close.
        let mut rest = Vec::new();
        assert_eq!(stream.read_to_end(&mut rest).unwrap(), 0);
    });
    let client = sdk(base_url).subscriptions(options(None));
    let mut sub = client
        .subscribe("listOrders", serde_json::json!({}), None)
        .await
        .unwrap();
    let ev = tokio::time::timeout(Duration::from_secs(5), sub.next())
        .await
        .expect("an event in time")
        .expect("an event")
        .expect("not an error");
    assert!(matches!(ev, SubscriptionEvent::Item { ref cursor, .. } if cursor == "c1"), "{ev:?}");
    client.close().await;
    assert!(sub.next().await.is_none());
    join(handle).await;
}

#[tokio::test]
async fn a_subscription_a_buffer_behind_ends_as_a_slow_consumer() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let base_url = format!("http://{}", listener.local_addr().unwrap());
    let handle = thread::spawn(move || {
        let (mut stream, _) = listener.accept().unwrap();
        let key = read_upgrade(&stream);
        accept(&mut stream, &websocket_accept(&key));
        stream.set_read_timeout(Some(Duration::from_secs(5))).unwrap();
        let (_, sub) = read_frame(&mut stream).expect("SUB");
        let sub: serde_json::Value = serde_json::from_slice(&sub).unwrap();
        for n in 1..=3 {
            let item = serde_json::json!({"type": "item", "subId": sub[1], "cursor": format!("c{n}"), "data": {"id": n}});
            write_frame(&mut stream, 0x1, item.to_string().as_bytes());
        }
        // The client stops the subscription it ended.
        let (opcode, unsub) = read_frame(&mut stream).expect("UNSUB");
        assert_eq!(opcode, 0x1);
        let unsub: serde_json::Value = serde_json::from_slice(&unsub).unwrap();
        assert_eq!(unsub, serde_json::json!(["UNSUB", sub[1]]));
    });
    // A buffer of two: one event, and the slot kept for the error.
    let client = sdk(base_url).subscriptions(options(Some(2)));
    let mut sub = client
        .subscribe("listOrders", serde_json::json!({}), None)
        .await
        .unwrap();
    // Nothing takes an event until the server sent all three.
    join(handle).await;
    let first = sub.next().await.expect("the first event").expect("not an error");
    assert!(matches!(first, SubscriptionEvent::Item { ref cursor, .. } if cursor == "c1"), "{first:?}");
    let err = sub.next().await.expect("the error").expect_err("a slow consumer");
    let text = err.to_string();
    assert!(text.contains("slow_consumer"), "{text}");
    assert!(text.contains("\"c1\""), "{text}");
    assert!(sub.next().await.is_none());
}

#[tokio::test]
async fn an_https_base_url_speaks_tls() {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let base_url = format!("https://{}", listener.local_addr().unwrap());
    let handle = thread::spawn(move || {
        let (mut stream, _) = listener.accept().unwrap();
        let mut first = [0u8; 1];
        stream.read_exact(&mut first).unwrap();
        // A TLS handshake record, not an HTTP request line.
        assert_eq!(first[0], 0x16);
    });
    let client = sdk(base_url).subscriptions(options(None));
    let mut sub = client
        .subscribe("listOrders", serde_json::json!({}), None)
        .await
        .unwrap();
    let err = tokio::time::timeout(Duration::from_secs(5), sub.next())
        .await
        .expect("an answer in time")
        .expect("an event")
        .expect_err("no TLS server");
    assert!(err.to_string().contains("TLS"), "{err}");
    join(handle).await;
}
`
