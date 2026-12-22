//! Integration tests for Wave multi-tenancy primitives, ORM tenant scoping,
//! TenantMemoryStore, TenantBucket, InMemoryBucket, per-tenant Identity, and
//! the closed RFC 9457 error-sanitization boundary (#923).

use std::sync::{Arc, Mutex};
use std::time::Duration;

use serde_json::{json, Value};
use superschematic_http_runtime::bucket::{
    Body as BucketBody, Bucket, BucketError, InMemoryBucket, ListOptions, PutOptions,
    SignedUrlOptions, TenantBucket,
};
use superschematic_http_runtime::handle::block_on;
use superschematic_http_runtime::memorystore::{
    check_segment, for_tenant, full_name, Handler, InProcessMemoryStore, MemoryStore,
    MemoryStoreError, Ref, Subscription,
};
use superschematic_http_runtime::tenancy::{
    check_tenant_id, normalize_host, ResolvedFrom, TenantContext, TenantError, MAX_TENANT_ID_BYTES,
};
use superschematic_http_runtime::{
    error_bytes_response, problem_body, problem_bytes_response, ApiError, RequestContext,
};

#[test]
fn tenant_context_validation_and_opacity() {
    assert!(check_tenant_id("tenant-alpha").is_ok());
    assert!(check_tenant_id("01960a1b-2c3d-7e4f-8a9b-0c1d2e3f4a5b").is_ok());
    assert!(check_tenant_id(&"a".repeat(MAX_TENANT_ID_BYTES)).is_ok());

    assert_eq!(check_tenant_id(""), Err(TenantError::Empty));
    assert!(TenantContext::restore_for_worker("").is_err());

    let long_id = "a".repeat(MAX_TENANT_ID_BYTES + 1);
    assert!(matches!(
        check_tenant_id(&long_id),
        Err(TenantError::TooLong { .. })
    ));
    assert!(TenantContext::restore_for_worker(long_id).is_err());

    for bad in [
        "has space",
        "tab\tid",
        "line\nbreak",
        "ctrl\x00nul",
        "ctrl\x1funit",
        "del\x7fbyte",
        "slash/id",
        "back\\slash",
        "dot..dot",
        "colon:id",
        "glob*id",
        "glob?id",
        "glob[id",
        "glob]id",
        "at@id",
    ] {
        assert!(
            matches!(check_tenant_id(bad), Err(TenantError::InvalidChar { .. })),
            "expected InvalidChar for {bad:?}"
        );
        assert!(
            TenantContext::restore_for_worker(bad).is_err(),
            "restore_for_worker must reject {bad:?}"
        );
    }

    let worker_tc = TenantContext::restore_for_worker("tenant-alpha").expect("valid worker tenant");
    assert_eq!(worker_tc.tenant_id(), "tenant-alpha");
    assert_eq!(worker_tc.resolved_from(), ResolvedFrom::Worker);
    assert_eq!(worker_tc.host(), None);

    let test_tc = TenantContext::for_test("tenant-beta", Some("beta.example.com".to_owned()));
    assert_eq!(test_tc.tenant_id(), "tenant-beta");
    assert_eq!(test_tc.resolved_from(), ResolvedFrom::Test);
    assert_eq!(test_tc.host(), Some("beta.example.com"));

    let ctx = RequestContext::default().with_tenant(test_tc.clone());
    assert_eq!(ctx.tenant(), Some(&test_tc));

    // Host normalization: lowercase, strip :port, reject malformed.
    assert_eq!(
        normalize_host("ACME.Example.COM:8443").unwrap(),
        "acme.example.com"
    );
    assert_eq!(
        normalize_host("shop.example.com").unwrap(),
        "shop.example.com"
    );
    assert_eq!(normalize_host("[::1]:8080").unwrap(), "[::1]");
    for bad_host in [
        "",
        "   ",
        "bad host",
        "evil.com/path",
        "host:notaport",
        "host:99999",
        "host\r\nEvil: 1",
    ] {
        assert!(
            normalize_host(bad_host).is_err(),
            "expected malformed host error for {bad_host:?}"
        );
    }
}

#[test]
fn tenant_memory_store_isolates_keys_and_channels() {
    block_on(async {
        let base = Arc::new(InProcessMemoryStore::new("cache"));
        let tc_alpha = TenantContext::for_test("tenant-alpha", None);
        let tc_beta = TenantContext::for_test("tenant-beta", None);

        let store_alpha = for_tenant(Arc::clone(&base), tc_alpha).expect("alpha store");
        let store_beta = for_tenant(Arc::clone(&base), tc_beta).expect("beta store");

        assert_eq!(store_alpha.name(), "cache@tenant-alpha");
        assert_eq!(store_beta.name(), "cache@tenant-beta");

        let counter = Ref::new("counter", "counter:item-1");
        assert_eq!(
            store_alpha.full_key(&counter),
            "cache@tenant-alpha:counter:item-1"
        );
        assert_eq!(
            store_beta.full_key(&counter),
            "cache@tenant-beta:counter:item-1"
        );

        let ttl = Duration::from_secs(60);
        assert_eq!(store_alpha.increment(&counter, ttl).await.unwrap(), 1);
        assert_eq!(store_alpha.increment(&counter, ttl).await.unwrap(), 2);
        assert_eq!(store_beta.count(&counter).await.unwrap(), 0);
        assert_eq!(store_beta.increment(&counter, ttl).await.unwrap(), 1);
        assert_eq!(store_alpha.count(&counter).await.unwrap(), 2);

        let claim_key = Ref::new("lock", "lock:job-9");
        assert!(store_alpha.claim(&claim_key, ttl).await.unwrap());
        assert!(!store_alpha.claim(&claim_key, ttl).await.unwrap());
        assert!(store_beta.claim(&claim_key, ttl).await.unwrap());

        store_alpha.delete(&counter).await.unwrap();
        assert_eq!(store_alpha.count(&counter).await.unwrap(), 0);
        assert_eq!(store_beta.count(&counter).await.unwrap(), 1);

        // A set's members are kept apart by tenant on an identical Ref.
        let viewers = Ref::new("page-viewers", "page-viewers:p1");
        store_alpha.add(&viewers, "ada", ttl, 8).await.unwrap();
        store_beta.add(&viewers, "bob", ttl, 8).await.unwrap();
        store_beta.add(&viewers, "cy", ttl, 8).await.unwrap();
        store_beta.remove(&viewers, "cy").await.unwrap();
        assert_eq!(store_alpha.members(&viewers, 8).await.unwrap(), ["ada"]);
        assert_eq!(store_beta.members(&viewers, 8).await.unwrap(), ["bob"]);
        assert!(base.members(&viewers, 8).await.unwrap().is_empty());
        store_alpha.delete(&viewers).await.unwrap();
        assert!(store_alpha.members(&viewers, 8).await.unwrap().is_empty());
        assert_eq!(store_beta.members(&viewers, 8).await.unwrap(), ["bob"]);

        // Pub/sub isolation across tenants on identical Ref.
        let chan = Ref::new("events", "events:updated");
        let got_alpha: Arc<Mutex<Vec<Vec<u8>>>> = Arc::new(Mutex::new(Vec::new()));
        let got_beta: Arc<Mutex<Vec<Vec<u8>>>> = Arc::new(Mutex::new(Vec::new()));
        let got_alpha_h = Arc::clone(&got_alpha);
        let got_beta_h = Arc::clone(&got_beta);

        let _sub_alpha = store_alpha
            .subscribe(
                &chan,
                Arc::new(move |msg| got_alpha_h.lock().unwrap().push(msg.to_vec())),
            )
            .await
            .unwrap();
        let _sub_beta = store_beta
            .subscribe(
                &chan,
                Arc::new(move |msg| got_beta_h.lock().unwrap().push(msg.to_vec())),
            )
            .await
            .unwrap();

        store_alpha.publish(&chan, b"alpha-only").await.unwrap();
        store_beta.publish(&chan, b"beta-only").await.unwrap();

        assert_eq!(*got_alpha.lock().unwrap(), vec![b"alpha-only".to_vec()]);
        assert_eq!(*got_beta.lock().unwrap(), vec![b"beta-only".to_vec()]);

        // Delimiter rejection on segments.
        for bad in [
            "", "a:b", "a*b", "a?b", "a[b", "a]b", "a@b", "a\\b", "a\x00b",
        ] {
            assert!(check_segment(bad).is_err(), "segment {bad:?} must fail");
        }
    });
}

/// A store that takes no prefix: it hands every call to the in-process
/// store it holds and leaves `with_name_prefix` at its default, as a
/// store written outside this crate does.
struct NoPrefixStore(Arc<InProcessMemoryStore>);

#[async_trait::async_trait]
impl MemoryStore for NoPrefixStore {
    fn name(&self) -> &str {
        self.0.name()
    }
    fn available(&self) -> bool {
        self.0.available()
    }
    async fn publish(&self, channel: &Ref, data: &[u8]) -> Result<(), MemoryStoreError> {
        self.0.publish(channel, data).await
    }
    async fn subscribe(
        &self,
        channel: &Ref,
        handler: Handler,
    ) -> Result<Subscription, MemoryStoreError> {
        self.0.subscribe(channel, handler).await
    }
    async fn increment(&self, key: &Ref, ttl: Duration) -> Result<i64, MemoryStoreError> {
        self.0.increment(key, ttl).await
    }
    async fn count(&self, key: &Ref) -> Result<i64, MemoryStoreError> {
        self.0.count(key).await
    }
    async fn claim(&self, key: &Ref, ttl: Duration) -> Result<bool, MemoryStoreError> {
        self.0.claim(key, ttl).await
    }
    async fn delete(&self, key: &Ref) -> Result<(), MemoryStoreError> {
        self.0.delete(key).await
    }
    async fn add(
        &self,
        set: &Ref,
        member: &str,
        ttl: Duration,
        max_members: usize,
    ) -> Result<(), MemoryStoreError> {
        self.0.add(set, member, ttl, max_members).await
    }
    async fn remove(&self, set: &Ref, member: &str) -> Result<(), MemoryStoreError> {
        self.0.remove(set, member).await
    }
    async fn members(
        &self,
        set: &Ref,
        max_members: usize,
    ) -> Result<Vec<String>, MemoryStoreError> {
        self.0.members(set, max_members).await
    }
    async fn close(&self) {}
}

/// A tenant's name opens with `@<tenant>:`, which no declaration's name
/// can, so a tenant's key is its own whatever the tenant is called: here
/// the tenant has the name `tenant` and a declaration's name, and that
/// declaration's first part has another declaration's name.
#[test]
fn tenant_names_are_apart_from_names_outside_every_tenant() {
    block_on(async {
        let ttl = Duration::from_secs(60);
        assert_eq!(
            full_name("cache", &Ref::new("views", "@hits:views")),
            "cache@hits:views"
        );
        assert_eq!(
            full_name("cache", &Ref::new("hits", "hits:views")),
            "cache:hits:views"
        );

        for tenant_id in ["hits", "tenant"] {
            let base = Arc::new(InProcessMemoryStore::new("cache"));
            // Keys outside every tenant that the tenant's names resemble.
            let plain = [
                Ref::new("hits", "hits:views"),
                Ref::new("tenant", format!("tenant:{tenant_id}:views")),
            ];
            for key in &plain {
                assert_eq!(base.increment(key, ttl).await.unwrap(), 1);
            }

            let views = Ref::new("views", "views");
            let tenant = TenantContext::for_test(tenant_id, None);
            let scoped = for_tenant(NoPrefixStore(Arc::clone(&base)), tenant.clone()).unwrap();
            assert_eq!(
                scoped.increment(&views, ttl).await.unwrap(),
                1,
                "tenant {tenant_id}: its key counts from its own first increment"
            );

            // The tenant's view of the built-in store holds the same key.
            let view = for_tenant(Arc::clone(&base), tenant).unwrap();
            assert_eq!(view.count(&views).await.unwrap(), 1);
            assert_eq!(view.increment(&views, ttl).await.unwrap(), 2);

            for key in &plain {
                assert_eq!(
                    base.count(key).await.unwrap(),
                    1,
                    "tenant {tenant_id}: {} keeps its own count",
                    key.name
                );
            }
        }
    });
}

#[test]
fn tenant_bucket_isolates_objects_strips_prefixes_and_rejects_traversal() {
    block_on(async {
        let backing = InMemoryBucket::new("assets");
        let tc_alpha = TenantContext::for_test("tenant-alpha", None);
        let tc_beta = TenantContext::for_test("tenant-beta", None);

        let bucket_alpha = TenantBucket::new(backing.clone(), tc_alpha).expect("alpha bucket");
        let bucket_beta = TenantBucket::new(backing.clone(), tc_beta).expect("beta bucket");

        let put_a = bucket_alpha
            .put(
                "docs/readme.txt",
                BucketBody::full("hello alpha"),
                PutOptions::content_type("text/plain"),
            )
            .await
            .unwrap();
        assert!(put_a.created);
        assert_eq!(put_a.object.name, "docs/readme.txt");

        let put_b = bucket_beta
            .put(
                "docs/readme.txt",
                BucketBody::full("hello beta"),
                PutOptions::content_type("text/plain"),
            )
            .await
            .unwrap();
        assert!(put_b.created);
        assert_eq!(put_b.object.name, "docs/readme.txt");

        bucket_alpha
            .put(
                "secret.bin",
                BucketBody::full("top-secret"),
                PutOptions::default(),
            )
            .await
            .unwrap();

        // Backing store holds tenants/<id>/ prefixed keys.
        assert_eq!(
            backing.raw_names(),
            vec![
                "tenants/tenant-alpha/docs/readme.txt",
                "tenants/tenant-alpha/secret.bin",
                "tenants/tenant-beta/docs/readme.txt",
            ]
        );

        // Head, get, and list strip tenants/<id>/ and isolate across tenants.
        let head_a = bucket_alpha.head("docs/readme.txt").await.unwrap().unwrap();
        assert_eq!(head_a.name, "docs/readme.txt");
        assert!(bucket_beta.head("secret.bin").await.unwrap().is_none());
        assert!(matches!(
            bucket_beta.get("secret.bin").await,
            Err(BucketError::NotFound { .. })
        ));
        assert!(matches!(
            bucket_beta.delete("secret.bin").await,
            Err(BucketError::NotFound { .. })
        ));

        let reader_a = bucket_alpha.get("docs/readme.txt").await.unwrap();
        assert_eq!(reader_a.object.name, "docs/readme.txt");
        assert_eq!(reader_a.bytes().await.unwrap(), b"hello alpha");

        let reader_b = bucket_beta.get("docs/readme.txt").await.unwrap();
        assert_eq!(reader_b.object.name, "docs/readme.txt");
        assert_eq!(reader_b.bytes().await.unwrap(), b"hello beta");

        let list_a = bucket_alpha.list(ListOptions::default()).await.unwrap();
        let names_a: Vec<&str> = list_a.objects.iter().map(|o| o.name.as_str()).collect();
        assert_eq!(names_a, vec!["docs/readme.txt", "secret.bin"]);

        let list_a_docs = bucket_alpha
            .list(ListOptions::prefix("docs/"))
            .await
            .unwrap();
        let names_a_docs: Vec<&str> = list_a_docs
            .objects
            .iter()
            .map(|o| o.name.as_str())
            .collect();
        assert_eq!(names_a_docs, vec!["docs/readme.txt"]);

        let list_b = bucket_beta.list(ListOptions::default()).await.unwrap();
        let names_b: Vec<&str> = list_b.objects.iter().map(|o| o.name.as_str()).collect();
        assert_eq!(names_b, vec!["docs/readme.txt"]);

        let url = bucket_alpha
            .signed_url(
                "docs/readme.txt",
                SignedUrlOptions::get(Duration::from_secs(60)),
            )
            .await
            .unwrap();
        assert!(url.contains("tenants/tenant-alpha/docs/readme.txt"));

        // Path traversal and invalid key rejection.
        for bad in [
            "",
            "/leading.txt",
            "trailing/",
            "../tenant-beta/docs/readme.txt",
            "docs/../secret.bin",
            "docs//readme.txt",
            "docs\\readme.txt",
            "bad\x00key",
            "bad\nkey",
        ] {
            assert!(
                matches!(
                    bucket_alpha
                        .put(bad, BucketBody::full("x"), PutOptions::default())
                        .await,
                    Err(BucketError::InvalidName(_))
                ),
                "put must reject {bad:?} with InvalidName"
            );
            assert!(
                matches!(
                    bucket_alpha.head(bad).await,
                    Err(BucketError::InvalidName(_))
                ),
                "head must reject {bad:?} with InvalidName"
            );
            assert!(
                matches!(
                    bucket_alpha.get(bad).await,
                    Err(BucketError::InvalidName(_))
                ),
                "get must reject {bad:?} with InvalidName"
            );
            assert!(
                matches!(
                    bucket_alpha.delete(bad).await,
                    Err(BucketError::InvalidName(_))
                ),
                "delete must reject {bad:?} with InvalidName"
            );
        }

        for bad_prefix in [
            "/leading",
            "../escape",
            "docs/../escape",
            "docs//sub",
            "docs\\sub",
            "bad\x00prefix",
        ] {
            assert!(
                matches!(
                    bucket_alpha.list(ListOptions::prefix(bad_prefix)).await,
                    Err(BucketError::InvalidName(_))
                ),
                "list must reject prefix {bad_prefix:?} with InvalidName"
            );
        }
    });
}

#[test]
fn closed_error_boundary_sanitizes_5xx_problem_bodies() {
    let raw_secret = "pq: relation \"secret_orders\" violates uq_secret_slug key (tenant_id, slug)=(t1, dup) SQLSTATE 23505";

    for (err, expected_detail) in [
        (
            ApiError::internal(raw_secret)
                .with_details(json!({"sql": "SELECT * FROM secret_orders"}))
                .with_errors(json!({"db": [{"message": raw_secret}]})),
            "An unexpected error occurred",
        ),
        (
            ApiError::service_unavailable(raw_secret)
                .with_details(json!({"host": "10.0.0.5:5432"})),
            "An unexpected error occurred",
        ),
        (
            ApiError::not_implemented(raw_secret),
            "An unexpected error occurred",
        ),
        (ApiError::gateway_timeout(raw_secret), "Gateway Timeout"),
    ] {
        let body = problem_body(&err, Some("req-42"));
        assert_eq!(body["detail"], expected_detail);
        assert!(
            body.get("details").is_none(),
            "5xx must omit details: {body}"
        );
        assert!(body.get("errors").is_none(), "5xx must omit errors: {body}");
        let serialized = body.to_string();
        assert!(!serialized.contains("secret_orders"));
        assert!(!serialized.contains("uq_secret_slug"));
        assert!(!serialized.contains("23505"));
        assert!(!serialized.contains("10.0.0.5"));

        let bytes_resp = error_bytes_response(err);
        let parsed: Value = serde_json::from_slice(bytes_resp.body()).unwrap();
        assert_eq!(parsed["detail"], expected_detail);
        assert!(parsed.get("details").is_none());
        assert!(parsed.get("errors").is_none());
    }

    // Pre-built 5xx problem is also sanitized by problem_bytes_response.
    let raw_problem = json!({
        "type": "about:blank",
        "title": "Internal Server Error",
        "status": 500,
        "detail": raw_secret,
        "code": "internal_error",
        "details": {"leak": true},
        "errors": {"field": ["leak"]}
    });
    let resp = problem_bytes_response(raw_problem, Some("req-99"));
    let parsed: Value = serde_json::from_slice(resp.body()).unwrap();
    assert_eq!(parsed["detail"], "An unexpected error occurred");
    assert!(parsed.get("details").is_none());
    assert!(parsed.get("errors").is_none());

    // 4xx client errors preserve their safe detail.
    let client_err = ApiError::not_found("Not found");
    let client_body = problem_body(&client_err, None);
    assert_eq!(client_body["status"], 404);
    assert_eq!(client_body["detail"], "Not found");
}

#[cfg(feature = "server")]
mod server_tests {
    use std::collections::HashMap;
    use std::sync::Arc;

    use async_trait::async_trait;
    use axum::body::Body;
    use axum::routing::get;
    use axum::{Json, Router};
    use http::{HeaderMap, Request, StatusCode};
    use serde_json::{json, Value};
    use superschematic_http_runtime::tenancy::{
        current_tenant, tenant_layer, TenancyMode, TenantClaimExtractor, TenantContext,
        TenantError, TenantResolutionConfig,
    };
    use superschematic_http_runtime::PROBLEM_CONTENT_TYPE;
    use tower::ServiceExt;

    async fn echo_tenant(req: Request<Body>) -> Json<Value> {
        let ext = req.extensions().get::<TenantContext>().map(|tc| {
            (
                tc.tenant_id().to_owned(),
                format!("{:?}", tc.resolved_from()),
                tc.host().map(str::to_owned),
            )
        });
        let task_local = current_tenant().map(|tc| tc.tenant_id().to_owned());
        Json(json!({
            "ext": ext,
            "taskLocal": task_local,
        }))
    }

    async fn read_json(resp: axum::response::Response) -> (StatusCode, String, Value) {
        let status = resp.status();
        let ct = resp
            .headers()
            .get("content-type")
            .and_then(|v| v.to_str().ok())
            .unwrap_or("")
            .to_owned();
        let bytes = axum::body::to_bytes(resp.into_body(), usize::MAX)
            .await
            .unwrap();
        let body: Value = serde_json::from_slice(&bytes).unwrap();
        (status, ct, body)
    }

    #[tokio::test]
    async fn tenant_middleware_host_resolution_normalization_and_uniform_404() {
        let mut hosts = HashMap::new();
        hosts.insert("acme.example.com".to_owned(), "tenant-acme".to_owned());

        let config = TenantResolutionConfig::host(Arc::new(hosts));
        let app = Router::new()
            .route("/items", get(echo_tenant))
            .route("/healthz", get(echo_tenant))
            .route("/readyz", get(echo_tenant))
            .layer(tenant_layer(config));

        // Normalized mixed-case Host with port resolves cleanly.
        let req = Request::builder()
            .uri("/items")
            .header("host", "ACME.Example.COM:8443")
            .body(Body::empty())
            .unwrap();
        let (status, _, body) = read_json(app.clone().oneshot(req).await.unwrap()).await;
        assert_eq!(status, StatusCode::OK);
        assert_eq!(body["ext"][0], "tenant-acme");
        assert_eq!(body["ext"][1], "Host");
        assert_eq!(body["ext"][2], "acme.example.com");
        assert_eq!(body["taskLocal"], "tenant-acme");

        // Unknown host and malformed host return identical uniform RFC 9457 404.
        let req_unknown = Request::builder()
            .uri("/items")
            .header("host", "unknown.example.com")
            .body(Body::empty())
            .unwrap();
        let (st_u, ct_u, body_u) = read_json(app.clone().oneshot(req_unknown).await.unwrap()).await;
        assert_eq!(st_u, StatusCode::NOT_FOUND);
        assert_eq!(ct_u, PROBLEM_CONTENT_TYPE);
        assert_eq!(
            body_u,
            json!({
                "type": "about:blank",
                "title": "Not Found",
                "status": 404,
                "detail": "Not found",
                "code": "not_found",
            })
        );

        let req_malformed = Request::builder()
            .uri("/items")
            .header("host", "bad host:99999")
            .body(Body::empty())
            .unwrap();
        let (st_m, ct_m, body_m) =
            read_json(app.clone().oneshot(req_malformed).await.unwrap()).await;
        assert_eq!(st_m, StatusCode::NOT_FOUND);
        assert_eq!(ct_m, PROBLEM_CONTENT_TYPE);
        assert_eq!(body_m, body_u);

        // Default skip_paths (/healthz, /readyz) bypass tenant resolution.
        for path in ["/healthz", "/readyz"] {
            let req = Request::builder()
                .uri(path)
                .header("host", "unknown.example.com")
                .body(Body::empty())
                .unwrap();
            let (st, _, body) = read_json(app.clone().oneshot(req).await.unwrap()).await;
            assert_eq!(st, StatusCode::OK, "path {path} must bypass tenant layer");
            assert!(body["ext"].is_null());
            assert!(body["taskLocal"].is_null());
        }
    }

    struct HeaderClaimExtractor;

    #[async_trait]
    impl TenantClaimExtractor for HeaderClaimExtractor {
        async fn extract_claim(
            &self,
            headers: &HeaderMap,
            claim_name: &str,
        ) -> Result<Option<String>, TenantError> {
            let header_name = format!("x-claim-{claim_name}");
            Ok(headers
                .get(header_name.as_str())
                .and_then(|v| v.to_str().ok())
                .map(str::to_owned))
        }
    }

    #[tokio::test]
    async fn tenant_middleware_path_prefix_and_issuer_claim_modes() {
        let mut keys = HashMap::new();
        keys.insert("alpha".to_owned(), "tenant-alpha".to_owned());

        let path_app = Router::new()
            .route("/{tenant}/items", get(echo_tenant))
            .layer(tenant_layer(TenantResolutionConfig::path_prefix(Arc::new(
                keys,
            ))));

        let ok_req = Request::builder()
            .uri("/alpha/items")
            .body(Body::empty())
            .unwrap();
        let (st, _, body) = read_json(path_app.clone().oneshot(ok_req).await.unwrap()).await;
        assert_eq!(st, StatusCode::OK);
        assert_eq!(body["ext"][0], "tenant-alpha");
        assert_eq!(body["ext"][1], "PathPrefix");

        let miss_req = Request::builder()
            .uri("/ghost/items")
            .body(Body::empty())
            .unwrap();
        let (st_miss, _, body_miss) =
            read_json(path_app.clone().oneshot(miss_req).await.unwrap()).await;
        assert_eq!(st_miss, StatusCode::NOT_FOUND);
        assert_eq!(body_miss["code"], "not_found");
        assert_eq!(body_miss["detail"], "Not found");

        let claim_cfg = TenantResolutionConfig::issuer_claim(Arc::new(HeaderClaimExtractor))
            .with_issuer_claim("tid");
        assert_eq!(claim_cfg.mode, TenancyMode::IssuerClaim);
        let claim_app = Router::new()
            .route("/items", get(echo_tenant))
            .layer(tenant_layer(claim_cfg));

        let ok_claim = Request::builder()
            .uri("/items")
            .header("x-claim-tid", "tenant-claim-1")
            .body(Body::empty())
            .unwrap();
        let (st_c, _, body_c) = read_json(claim_app.clone().oneshot(ok_claim).await.unwrap()).await;
        assert_eq!(st_c, StatusCode::OK);
        assert_eq!(body_c["ext"][0], "tenant-claim-1");
        assert_eq!(body_c["ext"][1], "IssuerClaim");

        let no_claim = Request::builder()
            .uri("/items")
            .body(Body::empty())
            .unwrap();
        let (st_nc, _, _) = read_json(claim_app.clone().oneshot(no_claim).await.unwrap()).await;
        assert_eq!(st_nc, StatusCode::NOT_FOUND);
    }
}

#[cfg(feature = "sqlite")]
mod sqlite_orm_tests {
    use std::sync::{Arc, OnceLock};

    use serde_json::{json, Value};
    use superschematic_http_runtime::handle::block_on;
    use superschematic_http_runtime::orm::routes::{
        refusal_of, TableOperation, TableOutcome, TableRequest,
    };
    use superschematic_http_runtime::orm::sqlite::{rusqlite, Database, Repositories, Tables};
    use superschematic_http_runtime::orm::{
        Constraint, ConstraintKind, Definition, Error, FindOptions, UpsertOptions, Values,
        WriteOptions,
    };
    use superschematic_http_runtime::page::PageRequest;
    use superschematic_http_runtime::queue::{
        enqueue_sqlite, enqueue_sqlite_in_tenant, QueueDefinition, SqliteQueue,
    };
    use superschematic_http_runtime::tenancy::{ResolvedFrom, TenantContext};
    use superschematic_http_runtime::worker::restore_tenant_context;
    use superschematic_http_runtime::{problem_body, ApiError};

    const TENANT_ITEM_SQLITE: &str = r#"{
      "dialect": "sqlite",
      "clauses": {
        "eq": "%s = ?%d", "ne": "%s IS NOT ?%d", "gt": "%s > ?%d", "gte": "%s >= ?%d",
        "lt": "%s < ?%d", "lte": "%s <= ?%d", "ilike": "%s LIKE ?%d", "in": "%s IN (%s)",
        "noneOf": "(%s IN (%s)) IS NOT 1", "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
        "search": "%s LIKE ?%d", "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
        "set": "%s = ?%d", "setNull": "%s = NULL", "pageKey": "page_key.%s", "placeholder": "?%d",
        "default": "", "or": " OR ", "group": "(%s)", "where": " WHERE ", "and": " AND ",
        "orderBy": " ORDER BY ", "orderTerm": "%s %s", "limit": " LIMIT %d", "offset": " OFFSET %d",
        "changed": "(%s) IS NOT (%s)", "never": "FALSE", "null": "NULL"
      },
      "defaultLimit": 100,
      "tables": [{
        "name": "Item",
        "table": "item",
        "key": "id",
        "softDelete": true,
        "tenantScoped": true,
        "tenantColumn": "tenant_id",
        "columns": [
          {"name": "id", "column": "id", "field": "id", "qualified": "item.id", "key": true, "required": true, "filter": ["eq"]},
          {"name": "slug", "column": "slug", "field": "slug", "qualified": "item.slug", "required": true, "filter": ["eq"]},
          {"name": "title", "column": "title", "field": "title", "qualified": "item.title", "required": true, "filter": ["eq"]},
          {"name": "deletedAt", "column": "deleted_at", "field": "deletedAt", "qualified": "item.deleted_at", "timestamp": true, "audit": "deletedAt"}
        ],
        "uniqueKeys": {
          "slug": {
            "conflict": "(\"tenant_id\", \"slug\")",
            "keep": "slug = excluded.slug",
            "rows": "SELECT \"id\", \"slug\", \"title\", \"deleted_at\" FROM item WHERE (\"tenant_id\", \"slug\") IN (VALUES %s)",
            "held": "",
            "expression": false
          }
        },
        "statements": {
          "columns": "\"id\", \"slug\", \"title\", \"deleted_at\"",
          "qualifiedColumns": "item.id, item.slug, item.title, item.deleted_at",
          "getOne": "SELECT \"id\", \"slug\", \"title\", \"deleted_at\" FROM item WHERE id = ?1",
          "live": " AND deleted_at IS NULL",
          "liveWhere": " WHERE deleted_at IS NULL",
          "liveCondition": "item.deleted_at IS NULL",
          "findMany": "SELECT %s FROM item%s%s%s",
          "count": "SELECT COUNT(*) FROM item%s",
          "page": "SELECT %s FROM item%s ORDER BY %s LIMIT %d",
          "pageOrder": "item.id ASC",
          "pageKeyExists": "SELECT EXISTS (SELECT 1 FROM item WHERE item.id = ?1)",
          "insert": "INSERT INTO item (%s) VALUES (%s) RETURNING %s",
          "update": "UPDATE item SET %s WHERE id = ?%d",
          "returning": " RETURNING \"id\", \"slug\", \"title\", \"deleted_at\"",
          "softDelete": "UPDATE item SET deleted_at = ?1 WHERE id = ?2 AND deleted_at IS NULL",
          "delete": "DELETE FROM item WHERE id = ?1",
          "upsert": "INSERT INTO item (%s) VALUES %s ON CONFLICT %s DO UPDATE SET %s%s RETURNING \"id\", \"slug\", \"title\", \"deleted_at\"",
          "tenantColumn": "tenant_id",
          "tenantCondition": "item.\"tenant_id\" = ?%d",
          "tenantAnd": " AND \"tenant_id\" = ?%d"
        }
      }],
      "queries": [{
        "name": "listTenantItems",
        "text": "SELECT i.id, i.title FROM item i WHERE %T{0} ORDER BY i.id ASC",
        "params": [],
        "row": [
          {"name": "id", "column": "id", "required": true},
          {"name": "title", "column": "title", "required": true}
        ],
        "tenant": [
          {"alias": "i", "table": "Item", "column": "i.\"tenant_id\""}
        ]
      }]
    }"#;

    fn static_definition() -> Result<&'static Definition, Error> {
        static DEF: OnceLock<Definition> = OnceLock::new();
        Ok(DEF.get_or_init(|| Definition::parse(TENANT_ITEM_SQLITE).expect("definition")))
    }

    fn values(v: Value) -> Values {
        v.as_object().expect("json object").clone()
    }

    fn setup_item_db() -> rusqlite::Connection {
        let conn = rusqlite::Connection::open_in_memory().expect("open");
        conn.execute_batch(
            "CREATE TABLE item (
                id TEXT PRIMARY KEY,
                tenant_id TEXT NOT NULL,
                slug TEXT NOT NULL,
                title TEXT NOT NULL,
                deleted_at TEXT,
                UNIQUE(tenant_id, slug)
            );",
        )
        .expect("ddl");
        conn
    }

    #[test]
    fn sqlite_orm_fail_closed_and_system_bypass() {
        let definition = Definition::parse(TENANT_ITEM_SQLITE).expect("definition");
        let conn = setup_item_db();
        let tc_alpha = TenantContext::for_test("tenant-alpha", None);
        let id1 = json!("id-1");

        // Fail closed when no tenant context is active.
        let repos_none = Repositories::new(&conn, &definition).unwrap();
        let items_none = repos_none.table("Item").unwrap();
        assert!(matches!(
            items_none.find_many(None, &FindOptions::default()),
            Err(Error::NoTenant(_))
        ));
        assert!(matches!(items_none.get_one(&id1), Err(Error::NoTenant(_))));
        assert!(matches!(
            items_none.create_one(&values(json!({"id": "id-1", "slug": "s", "title": "t"}))),
            Err(Error::NoTenant(_))
        ));
        assert!(matches!(
            items_none.update_one(
                &id1,
                &values(json!({"title": "x"})),
                &WriteOptions::default()
            ),
            Err(Error::NoTenant(_))
        ));
        assert!(matches!(
            items_none.delete_one(&id1, &WriteOptions::default()),
            Err(Error::NoTenant(_))
        ));

        // Seed rows for two tenants so as_system() sees both.
        {
            let repos_a = Repositories::new(&conn, &definition)
                .unwrap()
                .with_tenant(tc_alpha.clone());
            repos_a
                .table("Item")
                .unwrap()
                .create_one(&values(json!({"id": "a1", "slug": "s1", "title": "A"})))
                .unwrap();
            let repos_b = Repositories::new(&conn, &definition)
                .unwrap()
                .with_tenant(TenantContext::for_test("tenant-beta", None));
            repos_b
                .table("Item")
                .unwrap()
                .create_one(&values(json!({"id": "b1", "slug": "s1", "title": "B"})))
                .unwrap();
        }

        // as_system() allows cross-tenant reads, but inserts still require a tenant.
        let repos_sys = Repositories::new(&conn, &definition).unwrap().as_system();
        let items_sys = repos_sys.table("Item").unwrap();
        let all = items_sys.find_many(None, &FindOptions::default()).unwrap();
        assert_eq!(all.rows.len(), 2);

        let insert_no_tenant = items_sys.create_one(&values(json!({
            "id": "item-sys",
            "slug": "sys",
            "title": "Should Fail"
        })));
        assert!(matches!(insert_no_tenant, Err(Error::NoTenant(_))));

        // Tables::serve_in_tenant threads TenantContext into route execution.
        let path = std::env::temp_dir().join(format!(
            "superschematic_tenancy_sqlite_{}.db",
            std::process::id()
        ));
        let _ = std::fs::remove_file(&path);
        {
            let file_conn = rusqlite::Connection::open(&path).expect("open file db");
            file_conn
                .execute_batch(
                    "CREATE TABLE item (
                        id TEXT PRIMARY KEY,
                        tenant_id TEXT NOT NULL,
                        slug TEXT NOT NULL,
                        title TEXT NOT NULL,
                        deleted_at TEXT,
                        UNIQUE(tenant_id, slug)
                    );
                    INSERT INTO item (id, tenant_id, slug, title) VALUES ('a1', 'tenant-alpha', 's1', 'Only Alpha');
                    INSERT INTO item (id, tenant_id, slug, title) VALUES ('b1', 'tenant-beta', 's1', 'Only Beta');",
                )
                .expect("seed file db");
        }
        let database = Arc::new(Database::open(&path).expect("open Database"));
        let tables = Tables::new(database, static_definition);
        static LIST_OP: OnceLock<TableOperation> = OnceLock::new();
        let list_op = LIST_OP.get_or_init(|| {
            TableOperation::parse(r#"{"kind":"list","type":"Item","view":["id","slug","title"]}"#)
                .unwrap()
        });
        let outcome = block_on(tables.serve_in_tenant(
            list_op,
            None,
            tc_alpha,
            TableRequest {
                page: Some(PageRequest::first(20)),
                ..TableRequest::default()
            },
        ))
        .expect("serve_in_tenant alpha");
        let TableOutcome::Page(page) = outcome else {
            panic!("expected Page outcome");
        };
        assert_eq!(page.items.len(), 1);
        assert_eq!(page.items[0]["id"], "a1");
        let _ = std::fs::remove_file(&path);
    }

    #[test]
    fn sqlite_orm_tenant_isolation_and_unique_keys() {
        let definition = Definition::parse(TENANT_ITEM_SQLITE).expect("definition");
        let conn = setup_item_db();

        let tc_alpha = TenantContext::for_test("tenant-alpha", None);
        let tc_beta = TenantContext::for_test("tenant-beta", None);
        let item_a1 = json!("item-a1");

        // Tenant Alpha and Tenant Beta can insert identical @unique slugs.
        let alpha_row = {
            let repos_a = Repositories::new(&conn, &definition)
                .unwrap()
                .with_tenant(tc_alpha.clone());
            repos_a
                .table("Item")
                .unwrap()
                .create_one(&values(json!({
                    "id": "item-a1",
                    "slug": "welcome",
                    "title": "Alpha Welcome"
                })))
                .unwrap()
        };
        assert_eq!(alpha_row["title"], "Alpha Welcome");

        let beta_row = {
            let repos_b = Repositories::new(&conn, &definition)
                .unwrap()
                .with_tenant(tc_beta.clone());
            repos_b
                .table("Item")
                .unwrap()
                .create_one(&values(json!({
                    "id": "item-b1",
                    "slug": "welcome",
                    "title": "Beta Welcome"
                })))
                .unwrap()
        };
        assert_eq!(beta_row["title"], "Beta Welcome");

        // Duplicate slug within SAME tenant fails with Unique constraint.
        {
            let repos_a = Repositories::new(&conn, &definition)
                .unwrap()
                .with_tenant(tc_alpha.clone());
            let dup = repos_a.table("Item").unwrap().create_one(&values(json!({
                "id": "item-a2",
                "slug": "welcome",
                "title": "Dup"
            })));
            assert!(matches!(
                dup,
                Err(Error::Constraint(Constraint {
                    kind: ConstraintKind::Unique,
                    ..
                }))
            ));
        }

        // Cross-tenant isolation on get_one, find_many, update_one, delete_one.
        {
            let repos_b = Repositories::new(&conn, &definition)
                .unwrap()
                .acting(Some("00000000-0000-4000-8000-000000000002".to_owned()))
                .with_tenant(tc_beta.clone());
            let items_b = repos_b.table("Item").unwrap();
            assert!(matches!(items_b.get_one(&item_a1), Err(Error::NotFound(_))));
            let found_b = items_b.find_many(None, &FindOptions::default()).unwrap();
            assert_eq!(found_b.rows.len(), 1);
            assert_eq!(found_b.rows[0]["id"], "item-b1");

            assert!(matches!(
                items_b.update_one(
                    &item_a1,
                    &values(json!({"title": "Tampered"})),
                    &WriteOptions::default()
                ),
                Err(Error::NotFound(_))
            ));
            let del_res = items_b.delete_one(&item_a1, &WriteOptions::default());
            assert!(
                matches!(del_res, Err(Error::NotFound(_))),
                "expected NotFound, got {del_res:?}"
            );
        }

        // Tenant Alpha row remained untouched.
        {
            let repos_a = Repositories::new(&conn, &definition)
                .unwrap()
                .with_tenant(tc_alpha);
            let row = repos_a
                .table("Item")
                .unwrap()
                .get_one(&item_a1)
                .expect("alpha row still exists");
            assert_eq!(row["title"], "Alpha Welcome");
        }

        // Upsert on tenant-scoped unique key updates only the caller's tenant row.
        let repos_b = Repositories::new(&conn, &definition)
            .unwrap()
            .with_tenant(tc_beta);
        let upserted = repos_b
            .table("Item")
            .unwrap()
            .upsert_one(
                &values(json!({
                    "id": "item-b-ignored",
                    "slug": "welcome",
                    "title": "Beta Updated"
                })),
                &["slug"],
                &values(json!({"title": "Beta Updated"})),
                UpsertOptions::default(),
            )
            .unwrap();
        assert_eq!(upserted.row["title"], "Beta Updated");
        assert_eq!(upserted.row["id"], "item-b1");
    }

    #[test]
    fn sqlite_declared_query_tenant_marks() {
        let definition = Definition::parse(TENANT_ITEM_SQLITE).expect("definition");
        let conn = setup_item_db();
        conn.execute_batch(
            "INSERT INTO item (id, tenant_id, slug, title) VALUES ('a1', 'tenant-alpha', 's1', 'Alpha One');
             INSERT INTO item (id, tenant_id, slug, title) VALUES ('b1', 'tenant-beta', 's1', 'Beta One');",
        )
        .unwrap();

        let tc_alpha = TenantContext::for_test("tenant-alpha", None);
        let tc_beta = TenantContext::for_test("tenant-beta", None);

        // Missing tenant fails closed.
        let repos_none = Repositories::new(&conn, &definition).unwrap();
        assert!(matches!(
            repos_none.query_many::<_, Value>("listTenantItems", &json!({})),
            Err(Error::NoTenant(_))
        ));

        // Tenant Alpha sees only Alpha rows.
        let repos_a = Repositories::new(&conn, &definition)
            .unwrap()
            .with_tenant(tc_alpha);
        let rows_a: Vec<Value> = repos_a.query_many("listTenantItems", &json!({})).unwrap();
        assert_eq!(rows_a.len(), 1);
        assert_eq!(rows_a[0]["id"], "a1");

        // Tenant Beta sees only Beta rows.
        let repos_b = Repositories::new(&conn, &definition)
            .unwrap()
            .with_tenant(tc_beta);
        let rows_b: Vec<Value> = repos_b.query_many("listTenantItems", &json!({})).unwrap();
        assert_eq!(rows_b.len(), 1);
        assert_eq!(rows_b[0]["id"], "b1");

        // System bypass sees all rows.
        let repos_sys = Repositories::new(&conn, &definition).unwrap().as_system();
        let rows_all: Vec<Value> = repos_sys.query_many("listTenantItems", &json!({})).unwrap();
        assert_eq!(rows_all.len(), 2);
    }

    #[tokio::test]
    async fn sqlite_tenant_scoped_queue_enqueue_claim_and_worker_restore() {
        let path = std::env::temp_dir().join(format!(
            "superschematic_tenancy_queue_{}.db",
            std::process::id()
        ));
        let _ = std::fs::remove_file(&path);
        let conn = rusqlite::Connection::open(&path).unwrap();
        conn.execute_batch(
            "CREATE TABLE jobs_queue (
                id TEXT DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-' || substr('89ab', 1 + (random() & 3), 1) || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))) NOT NULL,
                tenant_id TEXT NOT NULL,
                payload TEXT NOT NULL,
                state TEXT DEFAULT 'ready' NOT NULL,
                attempts INTEGER DEFAULT 0 NOT NULL,
                due_at TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
                claim_expires_at TEXT,
                claim_token TEXT,
                traceparent TEXT,
                last_error TEXT,
                created_at TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
                updated_at TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
                PRIMARY KEY (id)
            );",
        )
        .unwrap();

        let queue = QueueDefinition::parse(
            r#"{
              "name": "Jobs",
              "table": "jobs_queue",
              "tenantScoped": true,
              "retries": 3,
              "backoffSeconds": 1,
              "maxBackoffSeconds": 10,
              "leaseSeconds": 30,
              "retainSeconds": 0,
              "fields": [
                {"name": "payload", "column": "payload"}
              ],
              "statements": {
                "insert": "INSERT INTO jobs_queue",
                "dueIn": "clock_timestamp() + make_interval(secs => $1)",
                "expire": "SELECT 1",
                "claim": "SELECT 1",
                "complete": "SELECT 1",
                "fail": "SELECT 1",
                "extend": "SELECT 1",
                "release": "SELECT 1",
                "prune": "SELECT 1"
              },
              "sqliteStatements": {
                "insert": "INSERT INTO jobs_queue",
                "dueIn": "strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '+' || (?1) || ' seconds')",
                "expire": "UPDATE jobs_queue SET state = 'dead', claim_token = NULL, claim_expires_at = NULL WHERE state = 'claimed' AND claim_expires_at <= strftime('%Y-%m-%dT%H:%M:%fZ', 'now') AND attempts > ?1",
                "claim": "UPDATE jobs_queue SET state = 'claimed', attempts = attempts + 1, claim_token = lower(hex(randomblob(16))), claim_expires_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '+' || (?2) || ' seconds'), updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now') WHERE id IN (SELECT id FROM jobs_queue WHERE (state = 'ready' AND due_at <= strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) OR (state = 'claimed' AND claim_expires_at <= strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) ORDER BY due_at, id LIMIT ?1) RETURNING id, claim_token, attempts, payload, traceparent, tenant_id",
                "complete": "DELETE FROM jobs_queue WHERE id = ?1 AND claim_token = ?2 AND state = 'claimed'",
                "fail": "UPDATE jobs_queue SET state = 'dead' WHERE id = ?1 AND claim_token = ?2 AND state = 'claimed' RETURNING state",
                "extend": "UPDATE jobs_queue SET claim_expires_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '+' || (?3) || ' seconds') WHERE id = ?1 AND claim_token = ?2 AND state = 'claimed'",
                "release": "UPDATE jobs_queue SET state = 'ready', attempts = MAX(attempts - 1, 0), claim_token = NULL, claim_expires_at = NULL WHERE id = ?1 AND claim_token = ?2 AND state = 'claimed'",
                "prune": "DELETE FROM jobs_queue WHERE state = 'done' LIMIT ?2"
              }
            }"#,
        )
        .expect("parse queue");

        // Enqueue without tenant fails closed.
        let no_tenant_err = enqueue_sqlite(&conn, &queue, &json!({"payload": "hello"}));
        assert!(
            no_tenant_err.is_err(),
            "enqueue without tenant must fail closed"
        );

        // Enqueue with tenant succeeds and claim carries tenant_id.
        let tc = TenantContext::for_test("tenant-alpha", None);
        enqueue_sqlite_in_tenant(&conn, &queue, &json!({"payload": "hello"}), &tc)
            .expect("enqueue in tenant");

        let lease = queue.lease();
        let sqlite_q: SqliteQueue<Value> =
            SqliteQueue::new(conn, queue).expect("open sqlite queue");
        let claims = sqlite_q.claim(10, lease).await.expect("claim");
        assert_eq!(claims.len(), 1);
        assert_eq!(claims[0].tenant_id.as_deref(), Some("tenant-alpha"));

        let restored = claims[0]
            .tenant_context()
            .expect("restore ok")
            .expect("some tenant");
        assert_eq!(restored.tenant_id(), "tenant-alpha");
        assert_eq!(restored.resolved_from(), ResolvedFrom::Worker);

        let via_worker = restore_tenant_context("tenant-beta").expect("worker helper");
        assert_eq!(via_worker.tenant_id(), "tenant-beta");
        assert_eq!(via_worker.resolved_from(), ResolvedFrom::Worker);

        let _ = std::fs::remove_file(&path);
    }

    #[test]
    fn orm_error_sanitization_leaks_zero_db_internals() {
        let definition = Definition::parse(TENANT_ITEM_SQLITE).expect("definition");
        let table = definition.table("Item").unwrap();
        let op = TableOperation::parse(
            r#"{"kind":"create","type":"Item","view":["id","slug","title"],"body":["slug","title"]}"#,
        )
        .unwrap();

        let forbidden_substrings = [
            "uq_secret_slug",
            "fk_secret_org",
            "chk_secret_amount",
            "nn_secret_col",
            "secret_tbl",
            "SQLSTATE",
            "23505",
            "42501",
            "(t1, dup)",
        ];

        let make_errors = || {
            vec![
                Error::Database(
                    "pq: relation \"secret_tbl\" failed SQLSTATE 23505 key (t1, dup)".to_owned(),
                ),
                Error::NoTenant("missing tenant on secret_tbl".to_owned()),
                Error::AccessRefused { message: "Access denied".to_owned(), needs: None },
                Error::Constraint(Constraint {
                    kind: ConstraintKind::Unique,
                    columns: vec![],
                    constraint: Some("uq_secret_slug".to_owned()),
                    message: "duplicate key value violates unique constraint \"uq_secret_slug\" Detail: Key (t1, dup) already exists".to_owned(),
                }),
                Error::Constraint(Constraint {
                    kind: ConstraintKind::ForeignKey,
                    columns: vec![],
                    constraint: Some("fk_secret_org".to_owned()),
                    message: "insert on table \"secret_tbl\" violates foreign key constraint \"fk_secret_org\"".to_owned(),
                }),
                Error::Constraint(Constraint {
                    kind: ConstraintKind::NotNull,
                    columns: vec![],
                    constraint: Some("nn_secret_col".to_owned()),
                    message: "null value in column \"nn_secret_col\" of relation \"secret_tbl\"".to_owned(),
                }),
                Error::Constraint(Constraint {
                    kind: ConstraintKind::Check,
                    columns: vec![],
                    constraint: Some("chk_secret_amount".to_owned()),
                    message: "new row for relation \"secret_tbl\" violates check constraint \"chk_secret_amount\"".to_owned(),
                }),
            ]
        };

        for err in make_errors() {
            let api_direct = ApiError::from(err);
            let body_direct = problem_body(&api_direct, Some("req-1")).to_string();
            for leak in forbidden_substrings {
                assert!(
                    !body_direct.contains(leak),
                    "ApiError::from leaked {leak:?} in {body_direct}"
                );
            }
        }

        for err in make_errors() {
            let api_refusal = refusal_of(&op, table, err);
            let body_refusal = problem_body(&api_refusal, Some("req-2")).to_string();
            for leak in forbidden_substrings {
                assert!(
                    !body_refusal.contains(leak),
                    "refusal_of leaked {leak:?} in {body_refusal}"
                );
            }
        }

        // Verify specific status codes.
        let no_tenant = ApiError::from(Error::NoTenant("missing".to_owned()));
        assert_eq!(no_tenant.status.as_u16(), 403);
        let rls_denied = ApiError::from(Error::AccessRefused {
            message: "Access denied".to_owned(),
            needs: None,
        });
        assert_eq!(rls_denied.status.as_u16(), 403);
        let db_err = ApiError::from(Error::Database("internal sql".to_owned()));
        assert_eq!(db_err.status.as_u16(), 500);
        assert_eq!(
            problem_body(&db_err, None)["detail"],
            "An unexpected error occurred"
        );
    }
}

#[cfg(all(feature = "server", feature = "identity-sqlite"))]
mod identity_tenancy_tests {
    use std::sync::Arc;
    use std::time::{Duration, SystemTime, UNIX_EPOCH};

    use axum::body::Body;
    use axum::routing::{get, post};
    use axum::{Json, Router};
    use http::header::{COOKIE, SET_COOKIE};
    use http::{Request, StatusCode};
    use serde_json::{json, Value};
    use superschematic_http_runtime::identity::{
        hash_password, parse_uuid, uuid_to_base62, Argon2Params, Client, Config,
        IdentityAuthenticator, LoginInput, NewUser, Rusqlite, Scalars, Service, SqlStore, Store,
        StoreTenantHostLookup, UserSessions, OP_ME,
    };
    use superschematic_http_runtime::tenancy::{tenant_layer, TenantResolutionConfig};
    use superschematic_http_runtime::{Authenticator, RouteControls};
    use tower::ServiceExt;

    struct SimpleScalars;

    impl Scalars for SimpleScalars {
        fn parse(&self, scalar: &str, value: &str) -> Option<Result<String, String>> {
            match scalar {
                "Contact.Email" => Some(Ok(value.trim().to_lowercase())),
                "Identity.Name" => Some(Ok(value.to_owned())),
                "Identity.UUID" => Some(
                    parse_uuid(value)
                        .map(uuid_to_base62)
                        .ok_or_else(|| "invalid uuid".to_owned()),
                ),
                _ => None,
            }
        }
    }

    const TENANT_IDENTITY_DESCRIPTOR: &str = r#"{
      "version": 1,
      "user": {
        "type": "User",
        "table": "users",
        "columns": {"key": "id", "login": "email", "name": "name"},
        "keyScalar": "Identity.UUID",
        "loginScalar": "Contact.Email",
        "nameScalar": "Identity.Name"
      },
      "session": {
        "table": "sessions",
        "columns": {
          "id": "id",
          "user": "user_id",
          "tokenHash": "token_hash",
          "createdAt": "created_at",
          "expiresAt": "expires_at",
          "lastSeenAt": "last_seen_at",
          "revokedAt": "revoked_at"
        }
      },
      "credential": {
        "table": "user_credentials",
        "columns": {
          "id": "id",
          "user": "user_id",
          "passwordHash": "password_hash",
          "passwordChangedAt": "password_changed_at",
          "disabledAt": "disabled_at",
          "pendingAt": "pending_at"
        }
      },
      "role": {
        "type": "Role",
        "table": "roles",
        "columns": {"key": "id", "name": "name", "permissions": "permissions"},
        "keyScalar": "Identity.UUID"
      },
      "roleGrant": {
        "table": "user_role_grants",
        "columns": {
          "id": "id",
          "user": "user_id",
          "role": "role_id",
          "grantedAt": "granted_at",
          "tenant": "tenant_id"
        }
      },
      "tenancy": {
        "tenantTable": "workspaces",
        "tenantKey": "id",
        "hostColumn": "host",
        "members": {
          "table": "workspace_members",
          "columns": {
            "id": "id",
            "tenant": "workspace_id",
            "user": "user_id",
            "createdAt": "created_at",
            "revokedAt": "revoked_at"
          }
        }
      }
    }"#;

    const SCHEMA_DDL: &str = "
        CREATE TABLE workspaces (
            id TEXT PRIMARY KEY,
            host TEXT NOT NULL UNIQUE
        );
        CREATE TABLE users (
            id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(4))) || '-' || lower(hex(randomblob(2))) || '-4' || substr(lower(hex(randomblob(2))),2) || '-a' || substr(lower(hex(randomblob(2))),2) || '-' || lower(hex(randomblob(6)))),
            email TEXT NOT NULL UNIQUE COLLATE NOCASE,
            name TEXT NOT NULL
        );
        CREATE TABLE user_credentials (
            id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(4))) || '-' || lower(hex(randomblob(2))) || '-4' || substr(lower(hex(randomblob(2))),2) || '-a' || substr(lower(hex(randomblob(2))),2) || '-' || lower(hex(randomblob(6)))),
            user_id TEXT NOT NULL UNIQUE,
            password_hash TEXT NOT NULL,
            password_changed_at TEXT NOT NULL,
            disabled_at TEXT,
            pending_at TEXT
        );
        CREATE TABLE sessions (
            id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(4))) || '-' || lower(hex(randomblob(2))) || '-4' || substr(lower(hex(randomblob(2))),2) || '-a' || substr(lower(hex(randomblob(2))),2) || '-' || lower(hex(randomblob(6)))),
            user_id TEXT NOT NULL,
            token_hash TEXT NOT NULL UNIQUE,
            created_at TEXT NOT NULL,
            expires_at TEXT NOT NULL,
            last_seen_at TEXT,
            revoked_at TEXT
        );
        CREATE TABLE roles (
            id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(4))) || '-' || lower(hex(randomblob(2))) || '-4' || substr(lower(hex(randomblob(2))),2) || '-a' || substr(lower(hex(randomblob(2))),2) || '-' || lower(hex(randomblob(6)))),
            name TEXT NOT NULL UNIQUE,
            permissions TEXT NOT NULL
        );
        CREATE TABLE user_role_grants (
            id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(4))) || '-' || lower(hex(randomblob(2))) || '-4' || substr(lower(hex(randomblob(2))),2) || '-a' || substr(lower(hex(randomblob(2))),2) || '-' || lower(hex(randomblob(6)))),
            tenant_id TEXT NOT NULL,
            user_id TEXT NOT NULL,
            role_id TEXT NOT NULL,
            granted_at TEXT NOT NULL,
            UNIQUE(tenant_id, user_id, role_id)
        );
        CREATE TABLE workspace_members (
            id TEXT PRIMARY KEY,
            workspace_id TEXT NOT NULL,
            user_id TEXT NOT NULL,
            created_at TEXT NOT NULL,
            revoked_at TEXT
        );
    ";

    #[tokio::test]
    async fn per_tenant_identity_host_resolution_roles_and_membership_revocation() {
        let now = UNIX_EPOCH + Duration::from_secs(1_791_460_800);
        let conn = rusqlite::Connection::open_in_memory().expect("open sqlite");
        conn.execute_batch(SCHEMA_DDL).expect("create schema");
        let client: Arc<dyn Client> = Arc::new(Rusqlite::new(conn).expect("Rusqlite"));

        // Seed two workspaces.
        client
            .execute(
                "INSERT INTO workspaces (id, host) VALUES ('ws-alpha', 'alpha.example.com')",
                &[],
            )
            .await
            .unwrap();
        client
            .execute(
                "INSERT INTO workspaces (id, host) VALUES ('ws-beta', 'beta.example.com')",
                &[],
            )
            .await
            .unwrap();

        let sql_store = Arc::new(
            SqlStore::new(
                Arc::clone(&client),
                TENANT_IDENTITY_DESCRIPTOR,
                Arc::new(SimpleScalars),
            )
            .expect("SqlStore"),
        );
        let store_dyn: Arc<dyn Store> = sql_store.clone();
        assert!(store_dyn.has_tenancy());
        assert!(store_dyn.has_tenant_members());
        assert!(store_dyn.has_tenant_role_grants());

        let config = Config::parse(
            br#"{
              "password": {"argon2": {"memoryKiB": 64, "iterations": 1, "parallelism": 1}},
              "cookie": {"secure": false},
              "trustedOrigins": ["http://alpha.example.com", "http://beta.example.com"]
            }"#,
        )
        .expect("config");

        let hash = hash_password(
            "super-secret-pass",
            Argon2Params {
                memory_kib: 64,
                iterations: 1,
                parallelism: 1,
            },
        )
        .unwrap();

        let alice = store_dyn
            .create_user(NewUser {
                login: "alice@example.com".to_owned(),
                name: "Alice".to_owned(),
                password_hash: hash,
                at: now,
            })
            .await
            .expect("create alice");

        let admin_role = store_dyn
            .create_role(
                "admin",
                &["items.read".to_owned(), "items.write".to_owned()],
            )
            .await
            .expect("admin role");
        let viewer_role = store_dyn
            .create_role("viewer", &["items.read".to_owned()])
            .await
            .expect("viewer role");

        // Add Alice as member of both workspaces (store DB user UUID for FK match).
        let alice_db_uuid = parse_uuid(&alice.id).unwrap().hyphenated().to_string();
        client
            .execute(
                "INSERT INTO workspace_members (id, workspace_id, user_id, created_at, revoked_at) VALUES ('m-a', 'ws-alpha', ?, '2026-10-08T12:00:00Z', NULL)",
                &[alice_db_uuid.as_str().into()],
            )
            .await
            .unwrap();
        client
            .execute(
                "INSERT INTO workspace_members (id, workspace_id, user_id, created_at, revoked_at) VALUES ('m-b', 'ws-beta', ?, '2026-10-08T12:00:00Z', NULL)",
                &[alice_db_uuid.as_str().into()],
            )
            .await
            .unwrap();

        // Grant admin in Workspace A and viewer in Workspace B.
        store_dyn
            .grant_role_in_tenant("ws-alpha", &alice.id, &admin_role.id, now)
            .await
            .unwrap();
        store_dyn
            .grant_role_in_tenant("ws-beta", &alice.id, &viewer_role.id, now)
            .await
            .unwrap();

        let service = Arc::new(
            Service::new(Arc::clone(&store_dyn), config)
                .expect("service")
                .with_clock(Arc::new(move || now)),
        );

        // Sign in globally via cookie session.
        let issued = service
            .login(&LoginInput {
                login: "alice@example.com".to_owned(),
                password: "super-secret-pass".to_owned(),
                session: "cookie".to_owned(),
            })
            .await
            .expect("login");
        let cookie_header = format!("{}={}", service.config().cookie_name(), issued.token);

        let auth: Arc<dyn Authenticator> =
            Arc::new(IdentityAuthenticator::new(Arc::clone(&service)));

        let host_lookup = Arc::new(StoreTenantHostLookup::new(Arc::clone(&store_dyn)));
        let tenant_cfg = TenantResolutionConfig::host(host_lookup);

        let sessions = UserSessions::default();
        let read_route = RouteControls::new()
            .authorize(Arc::clone(&auth), &["items.read"])
            .apply(get(|| async { Json(json!({"ok": "read"})) }));
        let write_route = RouteControls::new()
            .authorize(auth, &["items.write"])
            .apply(post(|| async { Json(json!({"ok": "write"})) }));

        let app = Router::new()
            .route("/items", read_route)
            .route("/items/write", write_route)
            .merge(service.router(Some(&sessions), None))
            .layer(tenant_layer(tenant_cfg));

        let send = |method: &'static str, path: &'static str, host: &'static str| {
            let app = app.clone();
            let cookie_header = cookie_header.clone();
            async move {
                let mut builder = Request::builder()
                    .method(method)
                    .uri(path)
                    .header("host", host)
                    .header(COOKIE, cookie_header);
                if method == "POST" {
                    builder = builder.header("origin", format!("http://{host}"));
                }
                let resp = app
                    .oneshot(builder.body(Body::empty()).unwrap())
                    .await
                    .unwrap();
                let status = resp.status();
                let set_cookie = resp.headers().get(SET_COOKIE).cloned();
                let bytes = axum::body::to_bytes(resp.into_body(), usize::MAX)
                    .await
                    .unwrap();
                let body: Value = serde_json::from_slice(&bytes).unwrap();
                (status, set_cookie, body)
            }
        };

        // Workspace A: admin permissions (read + write) and role "admin".
        let (st_me_a, _, body_me_a) = send("GET", "/auth/me", "alpha.example.com").await;
        assert_eq!(st_me_a, StatusCode::OK, "me alpha: {body_me_a}");
        let roles_a: Vec<&str> = body_me_a["data"]["roles"]
            .as_array()
            .unwrap()
            .iter()
            .map(|r| r["name"].as_str().unwrap())
            .collect();
        assert_eq!(roles_a, vec!["admin"]);
        let _ = OP_ME;

        let (st_write_a, _, _) = send("POST", "/items/write", "alpha.example.com").await;
        assert_eq!(st_write_a, StatusCode::OK);

        // Workspace B with SAME global cookie: viewer permissions ONLY.
        let (st_me_b, _, body_me_b) = send("GET", "/auth/me", "beta.example.com").await;
        assert_eq!(st_me_b, StatusCode::OK, "me beta: {body_me_b}");
        let roles_b: Vec<&str> = body_me_b["data"]["roles"]
            .as_array()
            .unwrap()
            .iter()
            .map(|r| r["name"].as_str().unwrap())
            .collect();
        assert_eq!(roles_b, vec!["viewer"]);

        let (st_read_b, _, _) = send("GET", "/items", "beta.example.com").await;
        assert_eq!(st_read_b, StatusCode::OK);

        let (st_write_b, _, _) = send("POST", "/items/write", "beta.example.com").await;
        assert_eq!(st_write_b, StatusCode::FORBIDDEN);

        // Unknown host fails closed with uniform 404 BEFORE auth.
        let (st_unknown, _, body_unknown) = send("GET", "/items", "ghost.example.com").await;
        assert_eq!(st_unknown, StatusCode::NOT_FOUND);
        assert_eq!(body_unknown["code"], "not_found");
        assert_eq!(body_unknown["detail"], "Not found");

        // Revoke Alice's membership in Workspace A only.
        client
            .execute(
                "UPDATE workspace_members SET revoked_at = '2026-10-08T12:05:00Z' WHERE id = 'm-a'",
                &[],
            )
            .await
            .unwrap();

        // Workspace A immediately rejects with 403 WITHOUT clearing the global cookie.
        let (st_revoked_a, set_cookie_a, body_revoked_a) =
            send("GET", "/items", "alpha.example.com").await;
        assert_eq!(
            st_revoked_a,
            StatusCode::FORBIDDEN,
            "revoked alpha: {body_revoked_a}"
        );
        assert_eq!(body_revoked_a["code"], "forbidden");
        assert!(
            set_cookie_a.is_none(),
            "revoking tenant membership must not clear global session cookie"
        );

        // Workspace B continues working with the exact same global session cookie.
        let (st_still_b, _, _) = send("GET", "/items", "beta.example.com").await;
        assert_eq!(st_still_b, StatusCode::OK);

        let _ = SystemTime::now();
    }

    /// An MCP task of a tenant (#1269) is narrowed to the roles its user
    /// holds in that tenant, as a request at the tenant's host is; a user
    /// who is no longer the tenant's member, and a tenant that is gone,
    /// are errors, so the worker fails the task and runs nothing.
    #[cfg(any(feature = "postgres", feature = "sqlite"))]
    #[tokio::test]
    async fn mcp_task_permissions_are_the_tasks_tenants() {
        use superschematic_http_runtime::mcp::{IdentityTaskPermissions, McpTaskPermissions};
        use superschematic_http_runtime::tenancy::{scope_tenant, TenantContext};

        let now = UNIX_EPOCH + Duration::from_secs(1_791_460_800);
        let conn = rusqlite::Connection::open_in_memory().expect("open sqlite");
        conn.execute_batch(SCHEMA_DDL).expect("create schema");
        let client: Arc<dyn Client> = Arc::new(Rusqlite::new(conn).expect("Rusqlite"));
        for (id, host) in [
            ("ws-alpha", "alpha.example.com"),
            ("ws-beta", "beta.example.com"),
        ] {
            client
                .execute(
                    "INSERT INTO workspaces (id, host) VALUES (?, ?)",
                    &[id.into(), host.into()],
                )
                .await
                .unwrap();
        }
        let store: Arc<dyn Store> = Arc::new(
            SqlStore::new(
                Arc::clone(&client),
                TENANT_IDENTITY_DESCRIPTOR,
                Arc::new(SimpleScalars),
            )
            .expect("SqlStore"),
        );
        let alice = store
            .create_user(NewUser {
                login: "alice@example.com".to_owned(),
                name: "Alice".to_owned(),
                password_hash: "hash".to_owned(),
                at: now,
            })
            .await
            .expect("create alice");
        let admin = store
            .create_role(
                "admin",
                &["items.read".to_owned(), "items.write".to_owned()],
            )
            .await
            .unwrap();
        let viewer = store
            .create_role("viewer", &["items.read".to_owned()])
            .await
            .unwrap();
        let alice_key = parse_uuid(&alice.id).unwrap().hyphenated().to_string();
        for (id, workspace) in [("m-a", "ws-alpha"), ("m-b", "ws-beta")] {
            client
                .execute(
                    "INSERT INTO workspace_members (id, workspace_id, user_id, created_at, revoked_at) VALUES (?, ?, ?, '2026-10-08T12:00:00Z', NULL)",
                    &[id.into(), workspace.into(), alice_key.as_str().into()],
                )
                .await
                .unwrap();
        }
        store
            .grant_role_in_tenant("ws-alpha", &alice.id, &admin.id, now)
            .await
            .unwrap();
        store
            .grant_role_in_tenant("ws-beta", &alice.id, &viewer.id, now)
            .await
            .unwrap();

        let permissions = IdentityTaskPermissions::new(Arc::clone(&store));
        let held = |tenant: &'static str| {
            let permissions = &permissions;
            let subject = alice.id.clone();
            scope_tenant(TenantContext::for_test(tenant, None), async move {
                permissions.current(&subject).await
            })
        };
        let mut in_alpha = held("ws-alpha").await.unwrap().unwrap();
        in_alpha.sort();
        assert_eq!(in_alpha, ["items.read", "items.write"]);
        assert_eq!(
            held("ws-beta").await.unwrap().unwrap(),
            ["items.read"],
            "the roles she holds in the task's tenant alone"
        );

        client
            .execute(
                "UPDATE workspace_members SET revoked_at = '2026-10-08T12:05:00Z' WHERE id = 'm-a'",
                &[],
            )
            .await
            .unwrap();
        let revoked = held("ws-alpha").await.unwrap_err().to_string();
        assert!(
            revoked.contains("is no longer a member of the task's tenant ws-alpha"),
            "{revoked}"
        );
        assert!(held("ws-beta").await.is_ok());

        client
            .execute("DELETE FROM workspaces WHERE id = 'ws-beta'", &[])
            .await
            .unwrap();
        let gone = held("ws-beta").await.unwrap_err().to_string();
        assert!(gone.contains("the task's tenant ws-beta is gone"), "{gone}");
    }
}
