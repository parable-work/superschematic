//! Common loopback HTTP/1 test fixtures. Each integration test is compiled
//! as its own crate and uses a different subset of these helpers.
#![allow(dead_code)]

use std::collections::{HashMap, VecDeque};
use std::path::Path;
use std::process::Command;
use std::sync::Arc;

use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::TcpListener;

pub struct TempDir(tempfile::TempDir);

impl TempDir {
    pub fn new(prefix: &str) -> Self {
        Self(tempfile::Builder::new().prefix(prefix).tempdir().unwrap())
    }

    pub fn path(&self) -> &Path {
        self.0.path()
    }
}

pub fn hex_sha256(bytes: &[u8]) -> String {
    superschematic_tasks_runner::store::hex_encode(&Sha256::digest(bytes))
}

pub fn run_git(dir: &Path, args: &[&str]) -> String {
    let out = Command::new("git")
        .current_dir(dir)
        .args(args)
        .output()
        .expect("run git");
    assert!(
        out.status.success(),
        "git {args:?} in {} failed: {}",
        dir.display(),
        String::from_utf8_lossy(&out.stderr)
    );
    String::from_utf8_lossy(&out.stdout).trim().to_string()
}

#[derive(Debug, Clone)]
pub struct HttpRequest {
    pub method: String,
    /// Raw request target, including the query.
    pub target: String,
    pub path: String,
    pub query: String,
    pub headers: HashMap<String, String>,
    pub body: Vec<u8>,
}

pub struct HttpResponse {
    status: u16,
    content_type: String,
    extra_headers: Vec<(String, String)>,
    body: Vec<u8>,
}

impl HttpResponse {
    pub fn json(status: u16, mut value: Value) -> Self {
        if let Some(obj) = value.as_object_mut() {
            if obj.contains_key("data") {
                obj.entry("meta")
                    .or_insert_with(|| json!({"requestId":"req-test"}));
            }
        }
        Self::bytes(
            status,
            "application/json",
            serde_json::to_vec(&value).unwrap(),
        )
    }

    pub fn bytes(status: u16, content_type: &str, body: Vec<u8>) -> Self {
        Self {
            status,
            content_type: content_type.to_owned(),
            extra_headers: Vec::new(),
            body,
        }
    }

    pub fn text(status: u16, content_type: &str, text: impl Into<String>) -> Self {
        Self::bytes(status, content_type, text.into().into_bytes())
    }

    pub fn sse(body: impl Into<String>, last_seq: Option<i64>) -> Self {
        let mut reply = Self::text(200, "text/event-stream", body);
        if let Some(seq) = last_seq {
            reply
                .extra_headers
                .push(("X-Last-Event-Seq".into(), seq.to_string()));
        }
        reply
    }
}

impl From<(u16, String, String)> for HttpResponse {
    fn from((status, content_type, text): (u16, String, String)) -> Self {
        Self::text(status, &content_type, text)
    }
}

pub async fn start_server<R>(handler: impl Fn(HttpRequest) -> R + Send + Sync + 'static) -> String
where
    R: Into<HttpResponse>,
{
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    let handler = Arc::new(handler);
    tokio::spawn(async move {
        while let Ok((mut stream, _)) = listener.accept().await {
            let handler = Arc::clone(&handler);
            tokio::spawn(async move {
                if let Some(req) = read_http_request(&mut stream).await {
                    write_http_response(&mut stream, handler(req).into()).await;
                }
            });
        }
    });
    format!("http://{addr}")
}

pub async fn write_http_response(stream: &mut tokio::net::TcpStream, resp: HttpResponse) {
    if resp.status == 0 {
        // Simulate losing the reply after the server received the request.
        return;
    }
    let reason = axum::http::StatusCode::from_u16(resp.status)
        .unwrap()
        .canonical_reason()
        .unwrap_or("Status");
    let mut head = format!(
        "HTTP/1.1 {} {}\r\nContent-Type: {}\r\nContent-Length: {}\r\nConnection: close\r\n",
        resp.status,
        reason,
        resp.content_type,
        resp.body.len()
    );
    for (k, v) in &resp.extra_headers {
        head.push_str(&format!("{k}: {v}\r\n"));
    }
    head.push_str("\r\n");
    let _ = stream.write_all(head.as_bytes()).await;
    let _ = stream.write_all(&resp.body).await;
    let _ = stream.shutdown().await;
}

pub async fn read_http_request(stream: &mut tokio::net::TcpStream) -> Option<HttpRequest> {
    let mut buf = Vec::new();
    let mut chunk = [0u8; 8192];
    let header_end = loop {
        let n = stream.read(&mut chunk).await.ok()?;
        if n == 0 {
            return None;
        }
        buf.extend_from_slice(&chunk[..n]);
        if let Some(pos) = buf.windows(4).position(|w| w == b"\r\n\r\n") {
            break pos;
        }
    };
    let head = String::from_utf8_lossy(&buf[..header_end]).into_owned();
    let mut lines = head.split("\r\n");
    let req_line = lines.next()?;
    let mut parts = req_line.split_whitespace();
    let method = parts.next()?.to_string();
    let target = parts.next()?.to_string();
    let (path, query) = target.split_once('?').unwrap_or((&target, ""));
    let (path, query) = (path.to_owned(), query.to_owned());
    let mut content_length: usize = 0;
    let mut chunked = false;
    let mut headers = HashMap::new();
    for line in lines {
        if let Some((k, v)) = line.split_once(':') {
            let key = k.trim().to_ascii_lowercase();
            let val = v.trim();
            if key == "content-length" {
                content_length = val.parse().unwrap_or(0);
            } else if key == "transfer-encoding" && val.to_ascii_lowercase().contains("chunked") {
                chunked = true;
            }
            headers.insert(key, val.to_string());
        }
    }
    let body_start = header_end + 4;
    let mut raw_body = buf[body_start..].to_vec();
    if chunked {
        loop {
            if let Some(decoded) = try_decode_chunked(&raw_body) {
                raw_body = decoded;
                break;
            }
            let n = stream.read(&mut chunk).await.ok()?;
            if n == 0 {
                break;
            }
            raw_body.extend_from_slice(&chunk[..n]);
        }
    } else {
        while raw_body.len() < content_length {
            let n = stream.read(&mut chunk).await.ok()?;
            if n == 0 {
                break;
            }
            raw_body.extend_from_slice(&chunk[..n]);
        }
        raw_body.truncate(content_length);
    }
    Some(HttpRequest {
        method,
        target,
        query,
        path,
        headers,
        body: raw_body,
    })
}

fn try_decode_chunked(raw: &[u8]) -> Option<Vec<u8>> {
    let mut out = Vec::new();
    let mut idx = 0;
    loop {
        let crlf = raw[idx..].windows(2).position(|w| w == b"\r\n")?;
        let size_str = std::str::from_utf8(&raw[idx..idx + crlf]).ok()?;
        let size_hex = size_str.split(';').next()?.trim();
        let size = usize::from_str_radix(size_hex, 16).ok()?;
        idx += crlf + 2;
        if size == 0 {
            if raw.len() >= idx + 2 {
                return Some(out);
            }
            return None;
        }
        if raw.len() < idx + size + 2 {
            return None;
        }
        out.extend_from_slice(&raw[idx..idx + size]);
        idx += size + 2;
    }
}

/// Reply helpers for runners with a FIFO claim queue. Individual cases
/// keep their own report and log handlers, including injected failures.
pub struct FakeForge;

impl FakeForge {
    pub fn registered(id: &str) -> HttpResponse {
        HttpResponse::json(201, json!({"data":{"id":id}}))
    }
    pub fn claim(queue: &mut VecDeque<Value>) -> HttpResponse {
        HttpResponse::json(200, json!({"data":queue.pop_front()}))
    }
    pub fn heartbeat() -> HttpResponse {
        HttpResponse::json(200, json!({"data":{"ok":true}}))
    }
    pub fn log() -> HttpResponse {
        HttpResponse::json(200, json!({"data":{"nextOffset":0,"bytesStored":0}}))
    }
}

pub struct FakePods;
impl FakePods {
    pub fn capabilities(profile: &str) -> HttpResponse {
        HttpResponse::json(200, json!({"data":{"profiles":[{"profileId":profile}]}}))
    }
    pub fn accepted(status: u16, id: &str) -> HttpResponse {
        HttpResponse::json(status, json!({"data":{"podId":id}}))
    }
    pub fn ready(id: &str) -> HttpResponse {
        HttpResponse::json(
            200,
            json!({"data":{"id":id,"state":"running","runtimeEpoch":1,"readiness":{"commandsReady":true}}}),
        )
    }
}
