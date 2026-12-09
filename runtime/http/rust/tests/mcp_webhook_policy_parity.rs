//! The webhook SSRF policy against runtime/http/testdata/mcp_webhook_policy_parity.json,
//! which the Go and TypeScript runtimes run too, and the delivery client's
//! resolver against DNS rebinding.

use serde::Deserialize;
use std::collections::{BTreeMap, HashMap};
use std::net::IpAddr;
use std::path::PathBuf;
use superschematic_http_runtime::mcp::{
    validate_webhook_callback_url, validate_webhook_callback_url_with_policy, WebhookCidr,
    WebhookPolicy, WebhookRefusal, WebhookRefusalReason,
};

#[derive(Deserialize, Default)]
#[serde(rename_all = "camelCase")]
struct PolicyCase {
    #[serde(default)]
    allow_hosts: Vec<String>,
    #[serde(default)]
    allow_cidrs: Vec<String>,
    #[serde(default)]
    allow_http: bool,
    #[serde(default)]
    allow_insecure_localhost: bool,
}

impl PolicyCase {
    fn policy(&self) -> WebhookPolicy {
        WebhookPolicy {
            allow_hosts: self.allow_hosts.clone(),
            allow_cidrs: self
                .allow_cidrs
                .iter()
                .map(|text| text.parse::<WebhookCidr>().expect("a range"))
                .collect(),
            allow_http: self.allow_http,
            allow_insecure_localhost: self.allow_insecure_localhost,
        }
    }
}

#[derive(Deserialize)]
struct UrlCase {
    policy: String,
    url: String,
    want: Option<String>,
}

#[derive(Deserialize)]
struct AddressCase {
    policy: String,
    host: String,
    address: String,
    want: Option<String>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct EnvWant {
    allow_hosts: Vec<String>,
    allow_cidrs: usize,
    allow_http: bool,
}

#[derive(Deserialize)]
struct EnvCase {
    name: String,
    env: HashMap<String, String>,
    #[serde(default)]
    error: Option<String>,
    want: Option<EnvWant>,
}

#[derive(Deserialize)]
struct Corpus {
    reasons: Vec<String>,
    policies: BTreeMap<String, PolicyCase>,
    urls: Vec<UrlCase>,
    addresses: Vec<AddressCase>,
    env: Vec<EnvCase>,
}

fn corpus() -> Corpus {
    let path = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
        .join("../testdata")
        .join("mcp_webhook_policy_parity.json");
    serde_json::from_slice(&std::fs::read(path).expect("the corpus")).expect("the corpus's JSON")
}

fn reason_of(result: Result<(), WebhookRefusal>) -> Option<String> {
    result
        .err()
        .map(|refusal| refusal.reason.as_str().to_owned())
}

#[test]
fn names_every_reason() {
    let mut ours: Vec<&str> = WebhookRefusalReason::ALL
        .iter()
        .map(|r| r.as_str())
        .collect();
    let corpus = corpus();
    let mut theirs: Vec<&str> = corpus.reasons.iter().map(String::as_str).collect();
    ours.sort_unstable();
    theirs.sort_unstable();
    assert_eq!(ours, theirs);
}

#[test]
fn decides_callback_urls() {
    let corpus = corpus();
    for tc in &corpus.urls {
        let policy = corpus.policies[&tc.policy].policy();
        assert_eq!(
            reason_of(policy.check_url(&tc.url)),
            tc.want,
            "{} under {}",
            tc.url,
            tc.policy
        );
    }
}

#[test]
fn decides_resolved_addresses() {
    let corpus = corpus();
    for tc in &corpus.addresses {
        let policy = corpus.policies[&tc.policy].policy();
        let ip: IpAddr = tc.address.parse().expect("an address");
        assert_eq!(
            reason_of(policy.check_address(&tc.host, ip)),
            tc.want,
            "{} at {} under {}",
            tc.host,
            tc.address,
            tc.policy
        );
    }
}

#[test]
fn reads_the_environment() {
    for tc in corpus().env {
        let read = WebhookPolicy::from_lookup(|name| tc.env.get(name).cloned());
        match (&tc.want, read) {
            (None, Err(err)) => {
                let variable = tc.error.as_deref().expect("the variable");
                assert!(err.0.contains(variable), "{}: {err}", tc.name);
            }
            (Some(want), Ok(policy)) => {
                assert_eq!(policy.allow_hosts, want.allow_hosts, "{}", tc.name);
                assert_eq!(policy.allow_cidrs.len(), want.allow_cidrs, "{}", tc.name);
                assert_eq!(policy.allow_http, want.allow_http, "{}", tc.name);
            }
            (want, read) => panic!("{}: got {read:?}, want {}", tc.name, want.is_some()),
        }
    }
}

#[test]
fn keeps_the_localhost_flag() {
    for url in [
        "http://localhost:8080/hook",
        "http://127.0.0.1/x",
        "https://[::1]/x",
    ] {
        assert!(validate_webhook_callback_url(url, true).is_ok(), "{url}");
        let err = validate_webhook_callback_url(url, false).expect_err(url);
        assert_eq!(err.code, -32602);
    }
    let err = validate_webhook_callback_url_with_policy(
        "https://169.254.169.254/latest/meta-data/",
        &WebhookPolicy {
            allow_cidrs: vec!["0.0.0.0/0".parse().expect("a range")],
            ..WebhookPolicy::default()
        },
    )
    .expect_err("metadata");
    assert_eq!(err.data, Some(serde_json::json!({ "reason": "metadata" })));
}

#[cfg(all(feature = "http-client", feature = "server"))]
mod delivery {
    use super::*;
    use reqwest::dns::{Name, Resolve};
    use std::str::FromStr;
    use std::sync::{Arc, Mutex};
    use std::time::Duration;
    use superschematic_http_runtime::mcp::{
        webhook_http_client_with, WebhookLookup, WebhookResolver,
    };
    use tokio::io::{AsyncReadExt, AsyncWriteExt};

    fn answering(ips: Vec<IpAddr>) -> WebhookLookup {
        Arc::new(move |_host| {
            let ips = ips.clone();
            Box::pin(async move { Ok(ips) })
        })
    }

    fn refusal_in(err: &(dyn std::error::Error + 'static)) -> Option<WebhookRefusal> {
        let mut source: Option<&(dyn std::error::Error + 'static)> = Some(err);
        while let Some(err) = source {
            if let Some(refusal) = err.downcast_ref::<WebhookRefusal>() {
                return Some(refusal.clone());
            }
            source = err.source();
        }
        None
    }

    /// A server on a loopback port that answers 204 and records each
    /// request's first line.
    async fn serve() -> (u16, Arc<Mutex<Vec<String>>>) {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0")
            .await
            .expect("bind");
        let port = listener.local_addr().expect("addr").port();
        let seen = Arc::new(Mutex::new(Vec::new()));
        let record = Arc::clone(&seen);
        tokio::spawn(async move {
            while let Ok((mut socket, _)) = listener.accept().await {
                let mut buf = vec![0u8; 4096];
                let n = socket.read(&mut buf).await.unwrap_or(0);
                let text = String::from_utf8_lossy(&buf[..n]).to_string();
                record
                    .lock()
                    .expect("lock")
                    .push(text.lines().next().unwrap_or_default().to_owned());
                let _ = socket
                    .write_all(b"HTTP/1.1 204 No Content\r\nconnection: close\r\n\r\n")
                    .await;
            }
        });
        (port, seen)
    }

    #[tokio::test]
    async fn the_resolver_refuses_a_rebind() {
        let resolver = WebhookResolver::with_lookup(
            WebhookPolicy::default(),
            answering(vec![
                "93.184.216.34".parse().unwrap(),
                "10.0.0.5".parse().unwrap(),
            ]),
        );
        let err = resolve(&resolver, "rebind.example.com")
            .await
            .expect_err("refused");
        let refusal = refusal_in(err.as_ref()).expect("a refusal");
        assert_eq!(refusal.reason, WebhookRefusalReason::Private);

        let empty = WebhookResolver::with_lookup(WebhookPolicy::default(), answering(vec![]));
        let err = resolve(&empty, "nowhere.example.com")
            .await
            .expect_err("refused");
        assert_eq!(
            refusal_in(err.as_ref()).expect("a refusal").reason,
            WebhookRefusalReason::Unresolved
        );

        let public = WebhookResolver::with_lookup(
            WebhookPolicy::default(),
            answering(vec!["93.184.216.34".parse().unwrap()]),
        );
        assert_eq!(
            resolve(&public, "hooks.example.com")
                .await
                .expect("allowed")
                .len(),
            1
        );
    }

    async fn resolve(
        resolver: &WebhookResolver,
        host: &str,
    ) -> Result<Vec<std::net::SocketAddr>, Box<dyn std::error::Error + Send + Sync>> {
        let name = Name::from_str(host).expect("a name");
        Ok(resolver.resolve(name).await?.collect())
    }

    #[tokio::test]
    async fn the_client_connects_to_the_address_it_checked() {
        let (port, seen) = serve().await;
        // hook.test resolves nowhere on the system; the resolver answers
        // the checked loopback address, and the POST reaches it.
        let allowed = webhook_http_client_with(
            WebhookResolver::with_lookup(
                WebhookPolicy {
                    allow_hosts: vec!["hook.test".into()],
                    allow_http: true,
                    ..WebhookPolicy::default()
                },
                answering(vec!["127.0.0.1".parse().unwrap()]),
            ),
            Duration::from_secs(5),
        )
        .expect("client");
        let response = allowed
            .post(format!("http://hook.test:{port}/deliveries"))
            .body("{}")
            .send()
            .await
            .expect("sent");
        assert_eq!(response.status(), 204);

        // Under the default policy the same name rebinds to a refused
        // address: nothing is sent.
        let refused = webhook_http_client_with(
            WebhookResolver::with_lookup(
                WebhookPolicy::default(),
                answering(vec!["127.0.0.1".parse().unwrap()]),
            ),
            Duration::from_secs(5),
        )
        .expect("client");
        let err = refused
            .post(format!("http://rebind.example.com:{port}/deliveries"))
            .body("{}")
            .send()
            .await
            .expect_err("refused");
        assert_eq!(
            refusal_in(&err).expect("a refusal").reason,
            WebhookRefusalReason::Loopback
        );
        assert_eq!(seen.lock().expect("lock").len(), 1);
    }
}
