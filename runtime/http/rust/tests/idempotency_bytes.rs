//! Exercise the direct API as a host without an async runtime does.

use std::future::Future;
use std::sync::Arc;
use std::task::{Context, Poll, Waker};

use bytes::Bytes;
use http::header::{CACHE_CONTROL, CONTENT_LENGTH, CONTENT_TYPE, RETRY_AFTER};
use http::request::Parts;
use http::{Request, Response, StatusCode};
use superschematic_http_runtime::idempotency::{
    check_bytes, run_bytes, MemoryStore, Store, DEFAULT_IN_FLIGHT, DEFAULT_TTL, KEY_HEADER,
    REPLAY_HEADER,
};
use superschematic_http_runtime::{PROBLEM_CONTENT_TYPE, REQUEST_ID_HEADER};

// The memory store and the handlers below are ready on the first poll.
fn ready<T>(future: impl Future<Output = T>) -> T {
    let mut future = std::pin::pin!(future);
    match future
        .as_mut()
        .poll(&mut Context::from_waker(Waker::noop()))
    {
        Poll::Ready(value) => value,
        Poll::Pending => panic!("the bytes path waited for a runtime"),
    }
}

fn check(store: &Arc<dyn Store>, parts: &Parts, body: &Bytes) -> Option<Response<Bytes>> {
    ready(check_bytes(
        store,
        "orders.create",
        DEFAULT_TTL,
        true,
        DEFAULT_IN_FLIGHT,
        parts,
        body,
        None,
        None,
    ))
}

fn run(
    store: &Arc<dyn Store>,
    parts: &Parts,
    body: &Bytes,
    reply: impl FnOnce() -> Response<Bytes>,
) -> Response<Bytes> {
    ready(run_bytes(
        Arc::clone(store),
        "orders.create",
        DEFAULT_TTL,
        true,
        DEFAULT_IN_FLIGHT,
        parts,
        body,
        None,
        None,
        || std::future::ready(reply()),
    ))
}

#[test]
fn a_check_never_claims_a_key_and_replays_the_original_problem_bytes() {
    let store: Arc<dyn Store> = Arc::new(MemoryStore::new());
    let (mut parts, body) = Request::post("/orders?tag=one")
        .header(KEY_HEADER, "a")
        .header(KEY_HEADER, "b")
        .header(REQUEST_ID_HEADER, "first")
        .body(Bytes::from_static(b"item"))
        .unwrap()
        .into_parts();
    assert!(check(&store, &parts, &body).is_none());
    let first = run(&store, &parts, &body, || {
        Response::builder()
            .status(StatusCode::CONFLICT)
            .header(CONTENT_TYPE, PROBLEM_CONTENT_TYPE)
            .header(CONTENT_LENGTH, "2")
            .body(Bytes::from_static(b"{}"))
            .unwrap()
    });
    assert!(!first.headers().contains_key(CONTENT_LENGTH));
    assert_eq!(first.body(), r#"{"requestId":"first"}"#);
    parts.headers.insert(KEY_HEADER, "a, b".parse().unwrap());
    parts
        .headers
        .insert(REQUEST_ID_HEADER, "next".parse().unwrap());
    for reply in [
        check(&store, &parts, &body).unwrap(),
        run(&store, &parts, &body, || panic!("replay ran the handler")),
    ] {
        assert_eq!(reply.status(), first.status());
        assert_eq!(reply.body(), first.body());
        assert_eq!(reply.headers()[CONTENT_TYPE], PROBLEM_CONTENT_TYPE);
        assert_eq!(reply.headers()[CACHE_CONTROL], "no-store");
        assert_eq!(reply.headers()[REPLAY_HEADER], "true");
    }
    parts.uri = "/orders?tag=two".parse().unwrap();
    let refused = check(&store, &parts, &body).unwrap();
    let again = run(&store, &parts, &body, || panic!("mismatch ran the handler"));
    assert_eq!(refused.status(), StatusCode::UNPROCESSABLE_ENTITY);
    assert_eq!(refused.status(), again.status());
    assert_eq!(refused.body(), again.body());
}

#[test]
fn a_failed_reply_releases_the_key_but_dropping_inline_work_leaves_it_running() {
    let store: Arc<dyn Store> = Arc::new(MemoryStore::new());
    let (parts, body) = Request::post("/orders")
        .header(KEY_HEADER, "k")
        .body(Bytes::new())
        .unwrap()
        .into_parts();
    let failed = run(&store, &parts, &body, || {
        Response::builder()
            .status(StatusCode::BAD_GATEWAY)
            .body(Bytes::from_static(b"offline"))
            .unwrap()
    });
    assert_eq!(failed.body(), "offline");
    assert!(check(&store, &parts, &body).is_none());
    {
        let mut pending = std::pin::pin!(run_bytes(
            Arc::clone(&store),
            "orders.create",
            DEFAULT_TTL,
            true,
            DEFAULT_IN_FLIGHT,
            &parts,
            &body,
            None,
            None,
            std::future::pending,
        ));
        assert!(pending
            .as_mut()
            .poll(&mut Context::from_waker(Waker::noop()))
            .is_pending());
    }
    let busy = check(&store, &parts, &body).unwrap();
    assert_eq!(busy.status(), StatusCode::CONFLICT);
    assert!(busy.headers().contains_key(RETRY_AFTER));
}
