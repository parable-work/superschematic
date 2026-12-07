package rustrestgen

import ir "github.com/parable-work/superschematic/ir"

// withDeltaListTenants makes listTenants a delta subscription (#927) whose
// cursor is the row's userCount.
func withDeltaListTenants(schema *ir.Schema) {
	minInterval := 0
	for _, set := range schema.OperationSets {
		for _, op := range set.Operations {
			if op.Name == "listTenants" {
				op.Subscribable = &ir.SubscribableConfig{
					Watches:       []string{"Tenant"},
					Mode:          ir.SubscribableModeDelta,
					CursorField:   "userCount",
					MinIntervalMs: &minInterval,
					ResolvedWatches: []ir.SubscriptionWatch{
						{Table: "Tenant", SQLTable: "tenant"},
					},
				}
			}
		}
	}
}

// deltaRouterTest follows subscribableRouterTest in one test file: a
// generated Rust route's delta stream sends the backfill's items and eose,
// a change's item and gone, resumes by ?cursor=, and names the operation as
// each frame's subId.
const deltaRouterTest = `
struct SseFrame {
    id: Option<String>,
    event: String,
    data: serde_json::Value,
}

async fn read_frames(body: &mut Body, buffer: &mut String, count: usize) -> Vec<SseFrame> {
    let mut frames = Vec::new();
    while frames.len() < count {
        if let Some(end) = buffer.find("\n\n") {
            let block: String = buffer.drain(..end + 2).collect();
            let mut frame = SseFrame { id: None, event: String::new(), data: serde_json::Value::Null };
            for line in block.lines() {
                if let Some(v) = line.strip_prefix("id:") {
                    frame.id = Some(v.trim_start().to_owned());
                } else if let Some(v) = line.strip_prefix("event:") {
                    frame.event = v.trim_start().to_owned();
                } else if let Some(v) = line.strip_prefix("data:") {
                    frame.data = serde_json::from_str(v.trim_start()).unwrap();
                }
            }
            if !frame.event.is_empty() {
                frames.push(frame);
            }
            continue;
        }
        let chunk = next_chunk(body).await.expect("an SSE chunk");
        buffer.push_str(&chunk);
    }
    frames
}

fn wire_id(id: &str) -> String {
    serde_json::to_value(uuid(id)).unwrap().as_str().unwrap().to_owned()
}

fn want_frame(frame: &SseFrame, event: &str, row: &str) {
    assert_eq!(frame.event, event, "{:?} {}", frame.id, frame.data);
    assert_eq!(frame.data["subId"], "listTenants", "{}", frame.data);
    assert!(frame.data.get("type").is_none(), "{}", frame.data);
    match event {
        "item" => assert_eq!(frame.data["data"]["id"], row, "{}", frame.data),
        "gone" => {
            assert_eq!(frame.data["id"], row, "{}", frame.data);
            assert_eq!(frame.data.as_object().unwrap().len(), 3, "{}", frame.data);
        }
        _ => {}
    }
    assert_eq!(frame.id.as_deref(), frame.data["cursor"].as_str(), "{}", frame.data);
}

#[tokio::test]
async fn generated_rust_delta_route_end_to_end() {
    let a = "aaaaaaaa-1111-4111-8111-111111111111";
    let b = "bbbbbbbb-1111-4111-8111-111111111111";
    let (aw, bw) = (wire_id(a), wire_id(b));
    let rows = Arc::new(Mutex::new(vec![(a, 3.0), (b, 5.0)]));
    let hub = SubscriptionHub::new();
    let tenants = Arc::new(StubTenants {
        name: Arc::new(Mutex::new(String::new())),
        rows: Arc::clone(&rows),
    });
    let impls = Implementations {
        session: tenants.clone(),
        tenant: tenants,
        authenticator: Arc::new(RevocableAuth {
            allowed: Arc::new(AtomicBool::new(true)),
        }),
    };
    let options = RouterOptions {
        subscriptions: hub.clone(),
        ..RouterOptions::default()
    };
    let app = build_router_with(impls, options);
    let open = |query: String| {
        let app = app.clone();
        async move {
            let resp = app
                .oneshot(
                    Request::builder()
                        .uri(format!("/api/tenants?ids={a}{query}"))
                        .header("authorization", "Bearer u1:tenants.read")
                        .header("accept", "text/event-stream")
                        .body(Body::empty())
                        .unwrap(),
                )
                .await
                .unwrap();
            assert_eq!(resp.status(), StatusCode::OK);
            resp.into_body()
        }
    };

    // 1. Backfill: an item per row in cursor order, then eose at the last cursor.
    let mut body = open(String::new()).await;
    let mut buffer = String::new();
    let backfill = read_frames(&mut body, &mut buffer, 3).await;
    want_frame(&backfill[0], "item", &aw);
    assert_eq!(backfill[0].id.as_deref(), Some(format!("00000000000000000003|{aw}").as_str()));
    want_frame(&backfill[1], "item", &bw);
    want_frame(&backfill[2], "eose", "");
    let eose = backfill[2].id.clone().unwrap();
    assert_eq!(eose, format!("00000000000000000005|{bw}"));

    // 2. A change: the changed row's item, then gone for the row that left.
    *rows.lock().unwrap() = vec![(b, 7.0)];
    hub.notify_table("tenant", b);
    let change = read_frames(&mut body, &mut buffer, 2).await;
    want_frame(&change[0], "item", &bw);
    want_frame(&change[1], "gone", &aw);

    // 3. A resume by ?cursor= sends only the rows after it.
    let mut resumed = open(format!("&cursor={}", eose.replace('|', "%7C"))).await;
    let mut resumed_buffer = String::new();
    let again = read_frames(&mut resumed, &mut resumed_buffer, 2).await;
    want_frame(&again[0], "item", &bw);
    want_frame(&again[1], "eose", "");
    hub.close();
}
`
