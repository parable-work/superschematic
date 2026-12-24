//! Restores and lists of deleted rows (#1360) end to end in the Rust server
//! of fixture-pt-routes-api, run by TestPtRoutesRustRestoreEndToEnd and
//! TestPtRoutesRustRestoreEndToEndOnSQLite: the cases of scenario.json over
//! its generated router, on the database the store module opens.
//!
//! A request names its caller in its Authorization header, a user as
//! `<subject>:<permissions>`.

mod store;

use std::collections::BTreeMap;
use std::sync::Arc;
use std::time::Duration;

use api::runtime::{bearer_token, ApiError, Authenticator, Principal};
use api::{build_router, Handlers};
use async_trait::async_trait;
use axum::body::Body;
use http::Request;
use http_body_util::BodyExt;
use serde_json::Value;
use store::Store;
use tower::ServiceExt;

const BASE62: &[u8; 62] = b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";

/// The UUID 00000000-0000-4000-8000-<n>, `n` in hex, in its wire form,
/// base62.
fn uuid(n: &str) -> String {
    let mut number = (0x4000u128 << 64) | (0x8000u128 << 48) | u128::from_str_radix(n, 16).unwrap();
    let mut digits = Vec::new();
    while number > 0 {
        digits.push(BASE62[(number % 62) as usize]);
        number /= 62;
    }
    digits.reverse();
    String::from_utf8(digits).unwrap()
}

struct Callers;

#[async_trait]
impl Authenticator for Callers {
    async fn authenticate(&self, request: &http::request::Parts) -> Result<Option<Principal>, ApiError> {
        Ok(bearer_token(&request.headers).map(|token| {
            let (who, held) = token.split_once(':').unwrap_or((token, ""));
            Principal::new(who, held.split(',').filter(|permission| !permission.is_empty()))
        }))
    }
}

/// `text` with each `$name` the value saved under it.
fn filled(text: &str, saved: &BTreeMap<String, String>) -> String {
    let mut parts = text.split('$');
    let mut out = parts.next().unwrap_or_default().to_owned();
    for part in parts {
        let end = part.find(|c: char| !c.is_ascii_alphanumeric()).unwrap_or(part.len());
        match saved.get(&part[..end]) {
            Some(value) => out.push_str(value),
            None => {
                out.push('$');
                out.push_str(&part[..end]);
            }
        }
        out.push_str(&part[end..]);
    }
    out
}

/// Asserts `got` holds all `want` says: an object's members, a list whole.
fn holds(at: &str, got: &Value, want: &Value) {
    match want {
        Value::Array(items) => {
            let held = got.as_array().unwrap_or_else(|| panic!("{at}: {got} is no list"));
            assert_eq!(held.len(), items.len(), "{at}: {got}");
            for (i, item) in items.iter().enumerate() {
                holds(&format!("{at}[{i}]"), &held[i], item);
            }
        }
        Value::Object(members) => {
            for (name, value) in members {
                holds(&format!("{at}.{name}"), got.get(name).unwrap_or(&Value::Null), value);
            }
        }
        _ => assert_eq!(got, want, "{at}"),
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn restores() {
    let scenario: Value = serde_json::from_str(include_str!("../scenario.json")).unwrap();
    let store = Store::open().await;
    let router = build_router(store.implementations(Handlers {
        authenticator: Arc::new(Callers),
    }));
    let caller = |who: &str| {
        let [subject, held] = scenario["callers"][who].as_array().unwrap().as_slice() else {
            panic!("{who} is no caller");
        };
        (uuid(subject.as_str().unwrap()), held.as_str().unwrap().to_owned())
    };
    for case in scenario["cases"].as_array().unwrap() {
        let mut saved = BTreeMap::from([("nowhere".to_owned(), uuid("ff"))]);
        for who in scenario["callers"].as_object().unwrap().keys() {
            saved.insert(format!("{who}Id"), caller(who).0);
        }
        for step in case["steps"].as_array().unwrap() {
            let (who, line) = (step["as"].as_str().unwrap(), step["do"].as_str().unwrap());
            let at = format!("{}: {who}: {line}", case["name"]);
            let line = filled(line, &saved);
            let (method, path) = line.split_once(' ').unwrap();
            let (subject, held) = caller(who);
            let mut request = Request::builder()
                .method(method)
                .uri(format!("/api/{path}"))
                .header(http::header::AUTHORIZATION, format!("Bearer {subject}:{held}"));
            let body = match step.get("body") {
                Some(body) => {
                    request = request.header(http::header::CONTENT_TYPE, "application/json");
                    Body::from(filled(&body.to_string(), &saved))
                }
                None => Body::empty(),
            };
            let response = router.clone().oneshot(request.body(body).unwrap()).await.unwrap();
            let status = u64::from(response.status().as_u16());
            let bytes = response.into_body().collect().await.unwrap().to_bytes();
            let text = String::from_utf8(bytes.to_vec()).unwrap();
            assert_eq!(status, step["status"].as_u64().unwrap_or(200), "{at}: {text}");
            let field = step["field"].as_str().unwrap_or("name");
            let names = |rows: &[Value]| -> Value { rows.iter().filter_map(|row| row.get(field).cloned()).collect() };
            if let Some(want) = step.get("lines") {
                let rows: Vec<Value> = text.lines().map(|line| serde_json::from_str(line).unwrap()).collect();
                assert_eq!(&names(&rows), want, "{at}");
                continue;
            }
            let answer: Value = serde_json::from_str(&text).unwrap();
            if let Some(want) = step.get("data") {
                let want = serde_json::from_str(&filled(&want.to_string(), &saved)).unwrap();
                holds(&at, &answer["data"], &want);
            }
            if let Some(want) = step.get("problem") {
                holds(&at, &answer, want);
            }
            if let Some(want) = step.get("list") {
                assert_eq!(&names(answer["data"]["items"].as_array().unwrap()), want, "{at}");
            }
            for (name, member) in step["save"].as_object().into_iter().flatten() {
                let value = answer["data"][member.as_str().unwrap()].as_str();
                saved.insert(name.clone(), value.unwrap_or_else(|| panic!("{at}: {text}")).to_owned());
            }
            if let Some(wait) = step["wait"].as_u64() {
                tokio::time::sleep(Duration::from_millis(wait)).await;
            }
        }
        println!("case: {}", case["name"].as_str().unwrap());
    }
    store.close().await;
}
