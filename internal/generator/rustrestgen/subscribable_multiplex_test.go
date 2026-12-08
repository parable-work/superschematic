package rustrestgen

// multiplexRouterTest follows subscribableRouterTest and deltaRouterTest in
// one test file (#927): a generated Rust router serves its multiplexed
// socket at outputs.api.subscriptions.multiplexWebSocket on a real
// connection. A subscription runs through its operation's route with the
// socket's credentials: listTenants' delta backfill and a change's item and
// gone, getTenant's snapshot and a change, a socket with no credentials
// refused by the route, and a revoked session closing every subscription
// and the socket with 4401. It mirrors apigen's
// TestSubscribableGoDeltaAndMultiplexLive.
const multiplexRouterTest = `
mod multiplex_socket {
    use super::*;
    use RUNTIME_CRATE::subscribe_ws::{decode_ws_frame, ws_accept_key};
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    use tokio::net::TcpStream;

    fn masked(opcode: u8, payload: &[u8]) -> Vec<u8> {
        let mask = [0x5au8, 0x01, 0xa5, 0x10];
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

    struct Socket {
        stream: TcpStream,
        buffer: Vec<u8>,
    }

    impl Socket {
        async fn open(addr: std::net::SocketAddr, authorization: Option<&str>) -> Socket {
            let mut stream = TcpStream::connect(addr).await.unwrap();
            let key = "x3JJHMbDL1EzLkh9GBhXDw==";
            let auth = authorization
                .map(|value| format!("Authorization: {value}\r\n"))
                .unwrap_or_default();
            stream
                .write_all(
                    format!(
                        "GET /api/subscriptions HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\n{auth}\r\n"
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
            let accept = format!("sec-websocket-accept: {}", ws_accept_key(key).to_ascii_lowercase());
            assert!(head.contains(&accept), "{head}");
            Socket { stream, buffer: Vec::new() }
        }

        async fn send(&mut self, text: &str) {
            self.stream.write_all(&masked(0x1, text.as_bytes())).await.unwrap();
        }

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

        async fn json(&mut self) -> serde_json::Value {
            let (opcode, payload) = self.frame().await;
            assert_eq!(opcode, 0x1, "{}", String::from_utf8_lossy(&payload));
            serde_json::from_slice(&payload).unwrap()
        }
    }

    #[tokio::test]
    async fn generated_rust_multiplex_socket_end_to_end() {
        let tenant_id = "11111111-1111-4111-8111-111111111111";
        let a = "aaaaaaaa-1111-4111-8111-111111111111";
        let b = "bbbbbbbb-1111-4111-8111-111111111111";
        let (aw, bw) = (wire_id(a), wire_id(b));
        let name = Arc::new(Mutex::new("Acme Alpha".to_string()));
        let rows = Arc::new(Mutex::new(vec![(a, 3.0), (b, 5.0)]));
        let allowed = Arc::new(AtomicBool::new(true));
        let hub = SubscriptionHub::new();
        let tenants = Arc::new(StubTenants {
            name: Arc::clone(&name),
            rows: Arc::clone(&rows),
        });
        let impls = Implementations {
            session: tenants.clone(),
            tenant: tenants,
            authenticator: Arc::new(RevocableAuth {
                allowed: Arc::clone(&allowed),
            }),
        };
        let options = RouterOptions {
            subscriptions: hub.clone(),
            ..RouterOptions::default()
        };
        let app = build_router_with(impls, options);
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        tokio::spawn(async move {
            axum::serve(listener, app).await.unwrap();
        });

        let mut socket = Socket::open(addr, Some("Bearer u1:tenants.read")).await;

        // 1. listTenants' delta backfill through its route: an item per row,
        // then eose.
        socket
            .send(&format!(r#"["SUB","s1","listTenants",{{"ids":"{a}"}}]"#))
            .await;
        let first = socket.json().await;
        assert_eq!((first["type"].as_str(), first["subId"].as_str()), (Some("item"), Some("s1")), "{first}");
        assert_eq!(first["data"]["id"], aw.as_str(), "{first}");
        let second = socket.json().await;
        assert_eq!(second["data"]["id"], bw.as_str(), "{second}");
        let end = socket.json().await;
        assert_eq!(end["type"], "eose", "{end}");
        assert_eq!(end["cursor"], format!("00000000000000000005|{bw}"));

        // 2. getTenant's snapshot by its namespaced name, a path parameter
        // and a query parameter.
        socket
            .send(&format!(
                r#"["SUB","s2","tenant.getTenant",{{"id":"{tenant_id}","includeArchived":false}}]"#
            ))
            .await;
        let snapshot = socket.json().await;
        assert_eq!(snapshot["type"], "snapshot", "{snapshot}");
        assert_eq!(snapshot["subId"], "s2");
        assert_eq!(snapshot["data"]["name"], "Acme Alpha", "{snapshot}");
        assert_eq!(socket.json().await["type"], "eose");

        // 3. A change to the list: the changed row's item, then gone for
        // the row that left. getTenant's watch is narrowed to its key.
        *rows.lock().unwrap() = vec![(b, 9.0)];
        hub.notify_table("tenant", b);
        let changed = socket.json().await;
        assert_eq!(changed["type"], "item", "{changed}");
        assert_eq!(changed["cursor"], format!("00000000000000000009|{bw}"));
        let gone = socket.json().await;
        assert_eq!((gone["type"].as_str(), gone["id"].as_str()), (Some("gone"), Some(aw.as_str())), "{gone}");

        // 4. A change to the tenant: getTenant's new snapshot; the list's
        // answer stands, so it sends nothing.
        *name.lock().unwrap() = "Acme Beta".to_string();
        hub.notify_table("tenant", tenant_id);
        let renamed = socket.json().await;
        assert_eq!((renamed["type"].as_str(), renamed["subId"].as_str()), (Some("snapshot"), Some("s2")), "{renamed}");
        assert_eq!(renamed["data"]["name"], "Acme Beta");

        // 5. A socket with no credentials: the route refuses the run, which
        // closes that subscription with the route's status.
        let mut anonymous = Socket::open(addr, None).await;
        anonymous
            .send(&format!(r#"["SUB","a1","getTenant",{{"id":"{tenant_id}","includeArchived":false}}]"#))
            .await;
        let refused = anonymous.json().await;
        assert_eq!(refused["type"], "closed", "{refused}");
        assert_eq!(refused["subId"], "a1");
        assert_eq!(refused["status"], 401, "{refused}");

        // 6. A revoked session closes every subscription with 401, then the
        // socket with 4401.
        allowed.store(false, Ordering::Release);
        hub.notify_table("tenant", tenant_id);
        let mut closed = Vec::new();
        for _ in 0..2 {
            let frame = socket.json().await;
            assert_eq!(frame["type"], "closed", "{frame}");
            assert_eq!(frame["code"], "unauthorized", "{frame}");
            assert_eq!(frame["status"], 401, "{frame}");
            closed.push(frame["subId"].as_str().unwrap().to_string());
        }
        closed.sort();
        assert_eq!(closed, ["s1", "s2"]);
        let (opcode, payload) = socket.frame().await;
        assert_eq!(opcode, 0x8);
        assert_eq!(u16::from_be_bytes([payload[0], payload[1]]), 4401);
        hub.close();
    }
}
`
