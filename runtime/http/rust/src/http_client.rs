//! The `http-client` feature: [`HttpFetcher`], a reqwest client that fetches
//! an issuer's JWKS for [`crate::JwtServiceAuthenticator`] and asks the
//! Google metadata server for [`crate::GoogleIdTokenSource`]. It uses the
//! runtime's TLS ([`crate::tls`], rustls on aws-lc-rs), the generated Rust
//! SDKs' too, so a service that also calls other APIs builds one TLS stack.

use crate::{HttpGetter, KeyFetcher};
use async_trait::async_trait;
use std::time::Duration;

/// A request gives up after this long.
const TIMEOUT: Duration = Duration::from_secs(10);
/// A larger answer is refused: a JWKS or an ID token is a few kilobytes.
const MAX_BODY_BYTES: usize = 1024 * 1024;

/// An HTTP client for JWKS fetches and the metadata server. [`HttpFetcher::new`]
/// trusts the system's roots; a JWKS served under a private CA (a Kubernetes
/// API server's) needs a client that trusts it, passed to
/// [`HttpFetcher::from_client`].
#[derive(Clone, Debug)]
pub struct HttpFetcher {
    client: Result<reqwest::Client, String>,
}

impl HttpFetcher {
    pub fn new() -> Self {
        Self {
            client: reqwest::Client::builder()
                .timeout(TIMEOUT)
                .build()
                .map_err(|err| format!("building the HTTP client: {err}")),
        }
    }

    pub fn from_client(client: reqwest::Client) -> Self {
        Self { client: Ok(client) }
    }

    async fn request(&self, url: &str, headers: &[(&str, &str)]) -> Result<Vec<u8>, String> {
        let client = self.client.as_ref().map_err(Clone::clone)?;
        let mut request = client.get(url);
        for (name, value) in headers {
            request = request.header(*name, *value);
        }
        let mut response = request
            .send()
            .await
            .map_err(|err| format!("GET {url}: {err}"))?;
        let status = response.status();
        if !status.is_success() {
            return Err(format!("GET {url}: {status}"));
        }
        let mut body = Vec::new();
        while let Some(chunk) = response
            .chunk()
            .await
            .map_err(|err| format!("GET {url}: {err}"))?
        {
            if body.len() + chunk.len() > MAX_BODY_BYTES {
                return Err(format!("GET {url}: the answer is too large"));
            }
            body.extend_from_slice(&chunk);
        }
        Ok(body)
    }
}

impl Default for HttpFetcher {
    fn default() -> Self {
        Self::new()
    }
}

#[async_trait]
impl KeyFetcher for HttpFetcher {
    async fn fetch(&self, url: &str, bearer: Option<&str>) -> Result<Vec<u8>, String> {
        match bearer {
            Some(token) => {
                let authorization = format!("Bearer {token}");
                self.request(url, &[("authorization", &authorization)])
                    .await
            }
            None => self.request(url, &[]).await,
        }
    }

    /// Fetches with a client of its own that trusts the certificates of
    /// `ca` alone, in place of the system's roots, within the same timeout
    /// and size limit: a client passed to [`HttpFetcher::from_client`] does
    /// not serve this fetch.
    async fn fetch_trusting(
        &self,
        url: &str,
        bearer: Option<&str>,
        ca: &[u8],
    ) -> Result<Vec<u8>, String> {
        let certificates = reqwest::Certificate::from_pem_bundle(ca)
            .map_err(|err| format!("jwksCaFile: {err}"))?;
        if certificates.is_empty() {
            return Err("jwksCaFile holds no PEM certificate".to_string());
        }
        let trusting = Self {
            client: reqwest::Client::builder()
                .timeout(TIMEOUT)
                .tls_certs_only(certificates)
                .build()
                .map_err(|err| format!("building the HTTP client for jwksCaFile: {err}")),
        };
        trusting.fetch(url, bearer).await
    }
}

#[async_trait]
impl HttpGetter for HttpFetcher {
    async fn get(&self, url: &str, headers: &[(&str, &str)]) -> Result<Vec<u8>, String> {
        self.request(url, headers).await
    }
}

#[cfg(all(test, feature = "server"))]
mod tests {
    use super::*;
    use crate::jws::testing::Signer;
    use crate::{JwtServiceAuthenticator, ServiceAuthConfig, ServiceCaller, SERVICE_AUTHORIZATION};
    use axum::http::{HeaderMap, StatusCode};
    use axum::routing::get;
    use axum::Router;
    use serde_json::{json, Value};
    use std::time::{SystemTime, UNIX_EPOCH};

    /// A CA and a certificate for 127.0.0.1 it signed, as a Kubernetes
    /// cluster's CA signs its API server's, made in `dir` with the openssl
    /// command: the CA's PEM, the certificate's and its PKCS#8 key's. None
    /// without the command.
    fn cluster_tls(dir: &std::path::Path) -> Option<(Vec<u8>, Vec<u8>, Vec<u8>)> {
        std::fs::create_dir_all(dir).unwrap();
        let openssl = |args: &str| {
            std::process::Command::new("openssl")
                .args(args.split_whitespace())
                .current_dir(dir)
                .output()
                .is_ok_and(|out| out.status.success())
        };
        std::fs::write(
            dir.join("ext.cnf"),
            "subjectAltName=IP:127.0.0.1\nextendedKeyUsage=serverAuth\n",
        )
        .unwrap();
        let made = openssl(
            "req -x509 -newkey rsa:2048 -nodes -keyout ca.key -out ca.crt -days 2 \
             -subj /CN=cluster-ca -addext basicConstraints=critical,CA:TRUE \
             -addext keyUsage=critical,keyCertSign",
        ) && openssl(
            "req -newkey rsa:2048 -nodes -keyout server.key -out server.csr -subj /CN=kubernetes",
        ) && openssl(
            "x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial \
             -out server.crt -days 2 -extfile ext.cnf",
        );
        if !made {
            return None;
        }
        let read = |name: &str| std::fs::read(dir.join(name)).unwrap();
        Some((read("ca.crt"), read("server.crt"), read("server.key")))
    }

    /// Serves `body` over TLS, with `cert` and its `key`, as a Kubernetes
    /// API server serves `/openid/v1/jwks`: to a request with
    /// `Authorization: Bearer k8s`, and 403 to any other.
    fn serve_tls(cert: &[u8], key: &[u8], body: String) -> String {
        use rustls::pki_types::pem::PemObject;
        use rustls::pki_types::{CertificateDer, PrivateKeyDer};
        use std::io::{Read, Write};
        let chain = CertificateDer::pem_slice_iter(cert)
            .collect::<Result<Vec<_>, _>>()
            .unwrap();
        let key = PrivateKeyDer::from_pem_slice(key).unwrap();
        let provider = std::sync::Arc::new(rustls::crypto::aws_lc_rs::default_provider());
        let config = std::sync::Arc::new(
            rustls::ServerConfig::builder_with_provider(provider)
                .with_safe_default_protocol_versions()
                .unwrap()
                .with_no_client_auth()
                .with_single_cert(chain, key)
                .unwrap(),
        );
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let port = listener.local_addr().unwrap().port();
        std::thread::spawn(move || {
            for stream in listener.incoming().flatten() {
                // A client that does not trust the CA ends the handshake.
                let Ok(connection) = rustls::ServerConnection::new(config.clone()) else {
                    continue;
                };
                let mut tls = rustls::StreamOwned::new(connection, stream);
                let mut request = Vec::new();
                let mut buf = [0u8; 1024];
                while !request.windows(4).any(|w| w == b"\r\n\r\n") {
                    match tls.read(&mut buf) {
                        Ok(0) | Err(_) => break,
                        Ok(n) => request.extend_from_slice(&buf[..n]),
                    }
                }
                let request = String::from_utf8_lossy(&request).to_ascii_lowercase();
                let (status, body) = if request.contains("authorization: bearer k8s") {
                    ("200 OK", body.as_str())
                } else {
                    ("403 Forbidden", "")
                };
                let _ = write!(
                    tls,
                    "HTTP/1.1 {status}\r\ncontent-length: {}\r\nconnection: close\r\n\r\n{body}",
                    body.len()
                );
                tls.conn.send_close_notify();
                let _ = tls.flush();
            }
        });
        format!("https://127.0.0.1:{port}")
    }

    #[tokio::test]
    async fn a_fetch_trusts_the_ca_file_in_place_of_the_system_roots() {
        let dir = std::env::temp_dir().join(format!("sa-ca-{}", std::process::id()));
        let Some((ca, cert, key)) = cluster_tls(&dir) else {
            eprintln!("skipped: no openssl command to make the certificates with");
            return;
        };
        let signer = Signer::ed25519(9);
        let base = serve_tls(
            &cert,
            &key,
            json!({ "keys": [signer.jwk("ed-1")] }).to_string(),
        );
        let url = format!("{base}/openid/v1/jwks");
        let fetcher = HttpFetcher::new();
        assert!(fetcher.fetch_trusting(&url, Some("k8s"), &ca).await.is_ok());
        let err = fetcher.fetch(&url, Some("k8s")).await.unwrap_err();
        assert!(err.contains(&url), "{err}");
        let err = fetcher
            .fetch_trusting(&url, Some("k8s"), b"no certificate")
            .await
            .unwrap_err();
        assert!(err.contains("jwksCaFile"), "{err}");

        // Through the authenticator: the issuer's CA file and token file.
        std::fs::write(dir.join("token"), "k8s\n").unwrap();
        let config: ServiceAuthConfig = serde_json::from_value(json!({
            "issuers": [{
                "issuer": "https://kubernetes.default.svc.cluster.local", "audience": "http://shop-api.shop.svc.cluster.local",
                "algorithms": ["EdDSA"], "jwksUrl": url,
                "jwksBearerTokenFile": dir.join("token").display().to_string(),
                "jwksCaFile": dir.join("ca.crt").display().to_string(),
                "maxLifetimeSeconds": 600,
                "callers": { "system:serviceaccount:shop:orders": { "deployable": "orders", "serves": ["shop-orders"] } }
            }]
        }))
        .unwrap();
        let authenticator = JwtServiceAuthenticator::new(config).unwrap();
        let now = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_secs();
        let token = signer.token(
            &json!({ "alg": "EdDSA", "kid": "ed-1" }),
            &json!({
                "iss": "https://kubernetes.default.svc.cluster.local", "aud": "http://shop-api.shop.svc.cluster.local",
                "sub": "system:serviceaccount:shop:orders", "iat": now, "exp": now + 600
            }),
        );
        let mut headers = HeaderMap::new();
        headers.insert(
            SERVICE_AUTHORIZATION,
            format!("Bearer {token}").parse().unwrap(),
        );
        assert_eq!(
            authenticator.verify(&headers).await.unwrap(),
            Some(ServiceCaller::new(
                "orders",
                ["shop-orders"],
                "system:serviceaccount:shop:orders"
            ))
        );
        std::fs::remove_dir_all(&dir).unwrap();
    }

    /// Serves `/jwks` to a request with `Authorization: Bearer k8s`, and
    /// `/identity` to one with `Metadata-Flavor: Google`; 403 otherwise.
    async fn serve(jwks: Value) -> String {
        let app = Router::new()
            .route(
                "/jwks",
                get(move |headers: HeaderMap| async move {
                    match headers.get("authorization").map(|v| v.to_str().unwrap()) {
                        Some("Bearer k8s") => Ok(jwks.to_string()),
                        _ => Err(StatusCode::FORBIDDEN),
                    }
                }),
            )
            .route(
                "/identity",
                get(|headers: HeaderMap| async move {
                    match headers.get("metadata-flavor").map(|v| v.to_str().unwrap()) {
                        Some("Google") => Ok("a.b.c"),
                        _ => Err(StatusCode::FORBIDDEN),
                    }
                }),
            );
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let address = listener.local_addr().unwrap();
        tokio::spawn(async move { axum::serve(listener, app).await.unwrap() });
        format!("http://{address}")
    }

    #[tokio::test]
    async fn a_fetch_sends_the_bearer_and_refuses_an_answer_that_is_not_2xx() {
        let base = serve(json!({ "keys": [] })).await;
        let fetcher = HttpFetcher::new();
        let url = format!("{base}/jwks");
        let body = fetcher.fetch(&url, Some("k8s")).await.unwrap();
        assert_eq!(body, br#"{"keys":[]}"#);
        let err = fetcher.fetch(&url, None).await.unwrap_err();
        assert!(err.contains("403"), "{err}");

        let identity = format!("{base}/identity");
        let token = fetcher
            .get(&identity, &[("Metadata-Flavor", "Google")])
            .await
            .unwrap();
        assert_eq!(token, b"a.b.c");
        assert!(fetcher.get(&identity, &[]).await.is_err());
    }

    #[tokio::test]
    async fn the_authenticator_fetches_a_jwks_over_http_by_default() {
        let signer = Signer::ed25519(8);
        let base = serve(json!({ "keys": [signer.jwk("ed-1")] })).await;
        let dir = std::env::temp_dir().join(format!("sa-http-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let file = dir.join("token");
        std::fs::write(&file, "k8s").unwrap();
        let config: ServiceAuthConfig = serde_json::from_value(json!({
            "issuers": [{
                "issuer": "https://cluster.test", "audience": "shop-api",
                "algorithms": ["EdDSA"], "jwksUrl": format!("{base}/jwks"),
                "jwksBearerTokenFile": file.display().to_string(),
                "callers": { "sa:orders": { "deployable": "orders", "serves": ["shop-orders"] } }
            }]
        }))
        .unwrap();
        let authenticator = JwtServiceAuthenticator::new(config).unwrap();
        let now = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .unwrap()
            .as_secs();
        let token = signer.token(
            &json!({ "alg": "EdDSA", "kid": "ed-1" }),
            &json!({ "iss": "https://cluster.test", "aud": "shop-api", "sub": "sa:orders", "exp": now + 60 }),
        );
        let mut headers = HeaderMap::new();
        headers.insert(
            SERVICE_AUTHORIZATION,
            format!("Bearer {token}").parse().unwrap(),
        );
        assert_eq!(
            authenticator.verify(&headers).await.unwrap(),
            Some(ServiceCaller::new("orders", ["shop-orders"], "sa:orders"))
        );
        std::fs::remove_dir_all(&dir).unwrap();
    }
}
