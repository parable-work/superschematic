use std::collections::HashMap;
use std::path::PathBuf;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use http::header::{HeaderName, HeaderValue};
use http::{HeaderMap, Method};
use serde::Deserialize;
use superschematic_http_runtime::download::{
    content_disposition, download_bytes_response, entity_tag, if_none_match_names, parse_http_date,
    FileDownload, FileSpec,
};

fn testdata_path(name: &str) -> PathBuf {
    PathBuf::from(env!("CARGO_MANIFEST_DIR"))
        .join("..")
        .join("testdata")
        .join(name)
}

#[derive(Deserialize)]
struct ContentDispositionCorpus {
    vectors: Vec<ContentDispositionVector>,
}

#[derive(Deserialize)]
struct ContentDispositionVector {
    name: String,
    filename: String,
    header: String,
}

#[test]
fn content_disposition_matches_parity_corpus() {
    let raw = std::fs::read_to_string(testdata_path("content_disposition_parity.json"))
        .expect("read content_disposition_parity.json");
    let corpus: ContentDispositionCorpus =
        serde_json::from_str(&raw).expect("parse content_disposition_parity.json");
    assert!(!corpus.vectors.is_empty());
    for v in &corpus.vectors {
        let got = content_disposition(Some(&v.filename), None);
        assert_eq!(got, v.header, "vector {}", v.name);
    }
}

#[derive(Deserialize)]
struct FileAnswerCorpus {
    etags: Vec<EtagVector>,
    dates: Vec<DateVector>,
    matches: Vec<MatchVector>,
    answers: Vec<AnswerVector>,
}

#[derive(Deserialize)]
struct EtagVector {
    name: String,
    tag: String,
    header: Option<String>,
    #[serde(default)]
    refused: bool,
}

#[derive(Deserialize)]
struct DateVector {
    name: String,
    value: String,
    seconds: Option<i64>,
}

#[derive(Deserialize)]
struct MatchVector {
    name: String,
    header: String,
    etag: String,
    names: bool,
}

#[derive(Deserialize)]
struct AnswerVector {
    name: String,
    download: DownloadDef,
    file: FileDef,
    method: String,
    request: HashMap<String, String>,
    status: u16,
    body: Option<String>,
    headers: HashMap<String, Option<String>>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct DownloadDef {
    content_type: String,
    #[serde(default)]
    content_types: Vec<String>,
    filename: Option<String>,
    disposition: Option<String>,
    cache_control: Option<String>,
    sandbox: Option<serde_json::Value>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct FileDef {
    filename: Option<String>,
    content_type: Option<String>,
    etag: Option<String>,
    last_modified: Option<String>,
    #[serde(default)]
    headers: HashMap<String, String>,
}

fn parse_rfc3339_utc(text: &str) -> SystemTime {
    // Simple RFC 3339 UTC parser for parity test vectors like "2026-03-01T00:00:00.900Z".
    let date_part = &text[0..10];
    let time_part = &text[11..19];
    let year: i64 = date_part[0..4].parse().unwrap();
    let month: i64 = date_part[5..7].parse().unwrap();
    let day: i64 = date_part[8..10].parse().unwrap();
    let hour: i64 = time_part[0..2].parse().unwrap();
    let minute: i64 = time_part[3..5].parse().unwrap();
    let second: i64 = time_part[6..8].parse().unwrap();
    let mut nanos: u32 = 0;
    let rest = &text[19..];
    if let Some(after_dot) = rest.strip_prefix('.') {
        let frac = after_dot.trim_end_matches('Z');
        nanos = format!("{frac:0<9}").parse().unwrap();
    }
    let y = if month <= 2 { year - 1 } else { year };
    let era = y.div_euclid(400);
    let yoe = y.rem_euclid(400);
    let mp = if month > 2 { month - 3 } else { month + 9 };
    let doy = (153 * mp + 2) / 5 + day - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    let days = era * 146_097 + doe - 719_468;
    let secs = (days * 86_400 + hour * 3600 + minute * 60 + second) as u64;
    UNIX_EPOCH + Duration::new(secs, nanos)
}

#[test]
fn file_answer_matches_parity_corpus() {
    let raw = std::fs::read_to_string(testdata_path("file_answer_parity.json"))
        .expect("read file_answer_parity.json");
    let corpus: FileAnswerCorpus =
        serde_json::from_str(&raw).expect("parse file_answer_parity.json");

    for v in &corpus.etags {
        let got = entity_tag(&v.tag);
        if v.refused {
            assert!(
                got.is_err(),
                "etag vector {} should fail, got {:?}",
                v.name,
                got
            );
        } else {
            assert_eq!(
                got.as_deref(),
                Ok(v.header.as_deref().unwrap()),
                "etag vector {}",
                v.name
            );
        }
    }

    for v in &corpus.dates {
        let got = parse_http_date(&v.value);
        assert_eq!(got, v.seconds, "date vector {}", v.name);
    }

    for v in &corpus.matches {
        let got = if_none_match_names(&v.header, &v.etag);
        assert_eq!(got, v.names, "match vector {}", v.name);
    }

    for v in &corpus.answers {
        let content_type: &'static str =
            Box::leak(v.download.content_type.clone().into_boxed_str());
        let content_types: &'static [&'static str] = Box::leak(
            v.download
                .content_types
                .iter()
                .map(|s| &*Box::leak(s.clone().into_boxed_str()))
                .collect::<Vec<&'static str>>()
                .into_boxed_slice(),
        );
        let filename: Option<&'static str> = v
            .download
            .filename
            .as_ref()
            .map(|s| &*Box::leak(s.clone().into_boxed_str()));
        let disposition: Option<&'static str> = v
            .download
            .disposition
            .as_ref()
            .map(|s| &*Box::leak(s.clone().into_boxed_str()));
        let cache_control: Option<&'static str> = v
            .download
            .cache_control
            .as_ref()
            .map(|s| &*Box::leak(s.clone().into_boxed_str()));
        let (sandbox, sandbox_allow): (bool, &'static [&'static str]) = match &v.download.sandbox {
            Some(serde_json::Value::Bool(b)) => (*b, &[]),
            Some(serde_json::Value::Array(items)) => {
                let tokens: &'static [&'static str] = Box::leak(
                    items
                        .iter()
                        .map(|val| &*Box::leak(val.as_str().unwrap().to_owned().into_boxed_str()))
                        .collect::<Vec<&'static str>>()
                        .into_boxed_slice(),
                );
                (true, tokens)
            }
            _ => (false, &[]),
        };
        let spec = FileSpec {
            content_type,
            content_types,
            filename,
            disposition,
            cache_control,
            sandbox,
            sandbox_allow,
        };
        let mut file = FileDownload::new("hello");
        file.filename = v.file.filename.clone();
        file.content_type = v.file.content_type.clone();
        file.etag = v.file.etag.clone();
        file.last_modified = v.file.last_modified.as_deref().map(parse_rfc3339_utc);
        for (k, val) in &v.file.headers {
            file.headers.insert(
                HeaderName::from_bytes(k.as_bytes()).unwrap(),
                HeaderValue::from_str(val).unwrap(),
            );
        }
        let method = Method::from_bytes(v.method.as_bytes()).unwrap();
        let mut req_headers = HeaderMap::new();
        for (k, val) in &v.request {
            req_headers.insert(
                HeaderName::from_bytes(k.as_bytes()).unwrap(),
                HeaderValue::from_str(val).unwrap(),
            );
        }
        let resp = download_bytes_response(Ok(file), &spec, &method, &req_headers, Some("req-1"));
        assert_eq!(resp.status().as_u16(), v.status, "answer vector {}", v.name);
        if let Some(want_body) = &v.body {
            assert_eq!(
                resp.body().as_ref(),
                want_body.as_bytes(),
                "answer vector {} body",
                v.name
            );
        }
        for (name, want) in &v.headers {
            let got = resp
                .headers()
                .get(name.as_str())
                .and_then(|val| val.to_str().ok());
            assert_eq!(
                got,
                want.as_deref(),
                "answer vector {} header {}",
                v.name,
                name
            );
        }
    }
}

/// A header of several values is a list of policies, as one value with
/// commas is: the sandbox joins the first that keeps a directive, and no
/// value's sandbox stands in for the spec's (#1047).
#[test]
fn sandboxed_policy_reads_each_value_of_the_header() {
    use superschematic_http_runtime::download::sandboxed_policy;

    let sandbox = "sandbox allow-scripts";
    for (policies, want) in [
        (vec![], "sandbox allow-scripts"),
        (vec![""], "sandbox allow-scripts"),
        (
            vec![
                "default-src 'none'",
                "sandbox allow-same-origin; img-src data:",
            ],
            "sandbox allow-scripts; default-src 'none', img-src data:",
        ),
        (
            vec!["sandbox allow-same-origin", "SANDBOX"],
            "sandbox allow-scripts",
        ),
        (
            vec!["sandbox allow-same-origin", "frame-ancestors 'self'"],
            "sandbox allow-scripts; frame-ancestors 'self'",
        ),
    ] {
        assert_eq!(
            sandboxed_policy(sandbox, policies.iter().copied()),
            want,
            "{policies:?}"
        );
    }

    // Each value of the file's header reaches the answer's one policy.
    let spec = FileSpec {
        content_type: "text/html",
        content_types: &[],
        filename: None,
        disposition: None,
        cache_control: None,
        sandbox: true,
        sandbox_allow: &["allow-scripts"],
    };
    let mut file = FileDownload::new("<p>hi</p>");
    let name = HeaderName::from_static("content-security-policy");
    file.headers.append(
        name.clone(),
        HeaderValue::from_static("frame-ancestors 'self'"),
    );
    file.headers.append(
        name.clone(),
        HeaderValue::from_static("sandbox allow-modals; img-src data:"),
    );
    let resp = download_bytes_response(Ok(file), &spec, &Method::GET, &HeaderMap::new(), None);
    let sent: Vec<_> = resp.headers().get_all(&name).iter().collect();
    assert_eq!(
        sent,
        ["sandbox allow-scripts; frame-ancestors 'self', img-src data:"]
    );
}
