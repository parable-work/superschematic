package rustrestgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

func withSubscribableGetTenant(schema *ir.Schema) {
	maxStreams := 2
	minInterval := 15
	maxLifetime := 30
	for _, set := range schema.OperationSets {
		for _, op := range set.Operations {
			if op.Name == "getTenant" {
				op.Subscribable = &ir.SubscribableConfig{
					Watches:             []string{"Tenant"},
					MaxStreamsPerCaller: &maxStreams,
					MinIntervalMs:       &minInterval,
					MaxLifetimeSeconds:  &maxLifetime,
					ResolvedWatches: []ir.SubscriptionWatch{
						{Table: "Tenant", SQLTable: "tenant", Key: "id"},
					},
				}
			}
		}
	}
}

func TestSubscribableRustRoutesGeneration(t *testing.T) {
	dbSchema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-db"))
	if err != nil {
		t.Fatalf("load fixture-db: %v", err)
	}
	output := generateRustAPI(t, "fixture-api", true, "fixture-db", dbSchema, withoutEncryption, withSubscribableGetTenant)
	if !output.HasSubscribableEndpoints() {
		t.Fatal("expected HasSubscribableEndpoints() == true")
	}

	outDir := t.TempDir()
	output.RuntimeDepPath = "../runtime"
	if err := WriteAPI(output, outDir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}
	routerBytes, err := os.ReadFile(filepath.Join(outDir, "src", "router.rs"))
	if err != nil {
		t.Fatalf("read router.rs: %v", err)
	}
	routerSrc := string(routerBytes)
	for _, want := range []string{
		"SUBSCRIBABLE_TENANT_GET_TENANT",
		`sql_table: "tenant"`,
		`key: Some("id")`,
		"max_streams_per_caller: 2",
		"pub subscriptions: SubscriptionHub",
		"if accepts_event_stream(&headers)",
		"serve_subscription_with_options(ServeSubscriptionParams",
		`sub_id: Some("getTenant".to_owned()),`,
		`.or_else(|| ctx.query_params.get("cursor").cloned())`,
		"extract_subscription_payload(resp)",
		// An anonymous caller's streams are counted by its address (#927).
		"extensions: http::Extensions,",
		"let client = subscription_client_address(&extensions);",
		"&recheck_client,",
	} {
		if !strings.Contains(routerSrc, want) {
			t.Errorf("router.rs missing %q", want)
		}
	}
}

func TestSubscribableRustDeltaAndMultiplexGeneration(t *testing.T) {
	dbSchema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-db"))
	if err != nil {
		t.Fatalf("load fixture-db: %v", err)
	}
	maxBackfill := 300
	retention := 900
	output := generateRustAPI(t, "fixture-api", true, "fixture-db", dbSchema, withoutEncryption, func(s *ir.Schema) {
		withSubscribableGetTenant(s)
		for _, set := range s.OperationSets {
			for _, op := range set.Operations {
				if op.Name == "getTenant" && op.Subscribable != nil {
					op.Subscribable.Mode = ir.SubscribableModeDelta
					op.Subscribable.CursorField = "updatedAt"
					op.Subscribable.MaxBackfillRows = &maxBackfill
					op.Subscribable.RetentionWindowSeconds = &retention
					op.Subscribable.ResolvedWatches[0].AudienceScoped = true
				}
			}
		}
	})
	output.Subscriptions = &apigen.SubscriptionsConfig{
		SSE:                  true,
		MultiplexWebSocket:   "/api/subscriptions",
		MaxSubsPerConnection: 16,
		DrainJitterMs:        4000,
		MaxQueueFrames:       12,
		MaxQueueBytes:        32768,
	}
	outDir := t.TempDir()
	output.RuntimeDepPath = "../runtime"
	if err := WriteAPI(output, outDir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}
	routerBytes, err := os.ReadFile(filepath.Join(outDir, "src", "router.rs"))
	if err != nil {
		t.Fatal(err)
	}
	routerSrc := string(routerBytes)
	for _, want := range []string{
		"audience_scoped: true",
		"mode: SubscribableMode::Delta",
		`cursor_field: Some("updatedAt")`,
		"max_backfill_rows: 300",
		"retention_window_seconds: 900",
		`pub const MULTIPLEX_WEBSOCKET_PATH: &str = "/api/subscriptions";`,
		"pub const MULTIPLEX_MAX_SUBS_PER_CONNECTION: usize = 16;",
		// The socket is mounted, and runs each subscription through its
		// route (#927).
		"let multiplex_state = Arc::clone(&state);",
		"with_multiplex_websocket(app, multiplex_state)",
		"MULTIPLEX_WEBSOCKET_PATH,",
		`run: route_run(routes.clone(), "/api/tenants/{id}", Arc::clone(&parts)),`,
		`operations.insert("getTenant".to_owned(), operation);`,
		"max_subs_per_connection: MULTIPLEX_MAX_SUBS_PER_CONNECTION,",
		// The slow-consumer bounds of outputs.api.subscriptions bound the
		// socket and each route's stream (#927).
		"pub const SUBSCRIPTION_MAX_QUEUE_FRAMES: usize = 12;",
		"pub const SUBSCRIPTION_MAX_QUEUE_BYTES: usize = 32768;",
		"max_queue_frames: SUBSCRIPTION_MAX_QUEUE_FRAMES,",
		"max_queue_bytes: SUBSCRIPTION_MAX_QUEUE_BYTES,",
	} {
		if !strings.Contains(routerSrc, want) {
			t.Errorf("router.rs missing %q", want)
		}
	}
	for _, want := range []string{"max_queue_frames: SUBSCRIPTION_MAX_QUEUE_FRAMES,", "max_queue_bytes: SUBSCRIPTION_MAX_QUEUE_BYTES,"} {
		if got := strings.Count(routerSrc, want); got != 2 {
			t.Errorf("router.rs holds %q %d times, want twice: the socket and the route's stream", want, got)
		}
	}
	if strings.Contains(routerSrc, "max_queue_frames: 0,") {
		t.Errorf("router.rs leaves the socket's bound at the runtime's default:\n%s", routerSrc)
	}
}

func TestSubscribableRustAPICrateLiveSSE(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-api"))
	if err != nil {
		t.Fatalf("load fixture-api: %v", err)
	}
	withoutEncryption(schema)
	withSubscribableGetTenant(schema)
	withDeltaListTenants(schema)
	// The multiplexed socket is mounted at its path, as Go's and
	// TypeScript's are (#927). The slow-consumer bounds the config sets,
	// the runtime's defaults here, compile into the socket and each
	// route's stream.
	cargoTestAPICrateWith(t, "fixture-api", schema, "subscribable_live", subscribableRouterTest+deltaRouterTest+multiplexRouterTest, cargoOptions{
		subscriptions: &apigen.SubscriptionsConfig{SSE: true, MultiplexWebSocket: "/api/subscriptions", MaxQueueFrames: 256, MaxQueueBytes: 1 << 20},
	})
}

const subscribableRouterTest = `use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use API_CRATE::{
    build_router_with, types, Implementations, RouterOptions, SessionImplementation,
    TenantCreateTenantArgs, TenantGetTenantArgs, TenantImplementation, TenantListTenantsArgs,
    TenantUpdateSecretArgs,
};
use RUNTIME_CRATE::subscribe::SubscriptionHub;
use RUNTIME_CRATE::{bearer_token, ApiError, Authenticator, Principal, RequestContext};
use async_trait::async_trait;
use axum::body::{Body, HttpBody};
use axum::http::request::Parts;
use axum::http::{Request, StatusCode};
use serde_json::json;
use tower::ServiceExt;

struct RevocableAuth {
    allowed: Arc<AtomicBool>,
}

#[async_trait]
impl Authenticator for RevocableAuth {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        if !self.allowed.load(Ordering::Acquire) {
            return Err(ApiError::unauthorized("session revoked"));
        }
        Ok(bearer_token(&request.headers).map(|token| {
            let (subject, permissions) = token.split_once(':').unwrap_or((token, ""));
            Principal::new(subject, permissions.split(',').filter(|p| !p.is_empty()))
        }))
    }
}

struct StubTenants {
    name: Arc<Mutex<String>>,
    // listTenants' rows: a tenant's id and its userCount (#927's delta list).
    rows: Arc<Mutex<Vec<(&'static str, f64)>>>,
}

fn uuid(text: &str) -> types::IdentityUUID {
    serde_json::from_value(json!(text)).unwrap()
}

fn view(id: types::IdentityUUID, name: &str) -> types::TenantView {
    types::TenantView {
        id,
        name: name.to_string(),
        user_count: 3.0,
        internal_debug_label: String::new(),
    }
}

#[async_trait]
impl SessionImplementation for StubTenants {
    async fn current_tenant(&self, _ctx: RequestContext) -> Result<types::TenantView, ApiError> {
        Ok(view(uuid("0"), "me"))
    }
}

#[async_trait]
impl TenantImplementation for StubTenants {
    async fn list_tenants(
        &self,
        _ctx: RequestContext,
        _args: TenantListTenantsArgs,
    ) -> Result<Vec<types::TenantView>, ApiError> {
        let rows = self.rows.lock().unwrap().clone();
        Ok(rows
            .into_iter()
            .map(|(id, users)| types::TenantView {
                user_count: users,
                ..view(uuid(id), "T")
            })
            .collect())
    }
    async fn create_tenant(
        &self,
        _ctx: RequestContext,
        args: TenantCreateTenantArgs,
    ) -> Result<types::TenantView, ApiError> {
        Ok(view(uuid("1"), &args.input.name))
    }
    async fn get_tenant(
        &self,
        _ctx: RequestContext,
        args: TenantGetTenantArgs,
    ) -> Result<types::TenantView, ApiError> {
        let name = self.name.lock().unwrap().clone();
        Ok(view(args.id, &name))
    }
    async fn update_secret(
        &self,
        _ctx: RequestContext,
        args: TenantUpdateSecretArgs,
    ) -> Result<types::TenantView, ApiError> {
        Ok(view(args.id, &args.secret))
    }
}

async fn next_chunk(body: &mut Body) -> Option<String> {
    let mut pinned = std::pin::Pin::new(body);
    let frame = tokio::time::timeout(
        Duration::from_secs(2),
        std::future::poll_fn(|cx| pinned.as_mut().poll_frame(cx)),
    )
    .await
    .ok()??
    .ok()?;
    let bytes = frame.into_data().ok()?;
    Some(String::from_utf8_lossy(&bytes).into_owned())
}

#[tokio::test]
async fn generated_rust_subscribable_route_end_to_end() {
    let tenant_id = "11111111-1111-4111-8111-111111111111";
    // The trigger's notice holds the key hyphenated (<column>::text); a
    // client names the row by the id a response wrote, base62 (#1078).
    let tenant_wire_id = "WCfTognyye34UJm92NqYz";
    let name = Arc::new(Mutex::new("Acme Alpha".to_string()));
    let allowed = Arc::new(AtomicBool::new(true));
    let hub = SubscriptionHub::new();

    let tenants = Arc::new(StubTenants {
        name: Arc::clone(&name),
        rows: Arc::new(Mutex::new(Vec::new())),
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

    // 1. Plain GET without Accept: text/event-stream returns JSON envelope.
    let json_resp = app
        .clone()
        .oneshot(
            Request::builder()
                .uri(format!("/api/tenants/{tenant_id}?includeArchived=false"))
                .header("authorization", "Bearer u1:tenants.read")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(json_resp.status(), StatusCode::OK);
    let ct = json_resp
        .headers()
        .get("content-type")
        .unwrap()
        .to_str()
        .unwrap();
    assert!(ct.contains("application/json"), "got {ct}");

    // 2. Open SSE stream, verify initial data frame and live update.
    let sse_resp = app
        .clone()
        .oneshot(
            Request::builder()
                .uri(format!("/api/tenants/{tenant_wire_id}?includeArchived=false"))
                .header("authorization", "Bearer u1:tenants.read")
                .header("accept", "text/event-stream")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(sse_resp.status(), StatusCode::OK);
    let sse_ct = sse_resp
        .headers()
        .get("content-type")
        .unwrap()
        .to_str()
        .unwrap();
    assert!(sse_ct.starts_with("text/event-stream"), "got {sse_ct}");

    let mut body = sse_resp.into_body();
    let first = next_chunk(&mut body).await.expect("first SSE frame");
    assert!(first.contains("event: data"), "first: {first}");
    assert!(first.contains("Acme Alpha"), "first: {first}");

    *name.lock().unwrap() = "Acme Beta".to_string();
    hub.notify_table("tenant", tenant_id);
    let second = next_chunk(&mut body).await.expect("second SSE frame");
    assert!(second.contains("event: data"), "second: {second}");
    assert!(second.contains("Acme Beta"), "second: {second}");

    // 3. Second stream opens (cap=2), third returns 429.
    let sse2 = app
        .clone()
        .oneshot(
            Request::builder()
                .uri(format!("/api/tenants/{tenant_id}?includeArchived=false"))
                .header("authorization", "Bearer u1:tenants.read")
                .header("accept", "text/event-stream")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(sse2.status(), StatusCode::OK);

    let sse3 = app
        .clone()
        .oneshot(
            Request::builder()
                .uri(format!("/api/tenants/{tenant_id}?includeArchived=false"))
                .header("authorization", "Bearer u1:tenants.read")
                .header("accept", "text/event-stream")
                .body(Body::empty())
                .unwrap(),
        )
        .await
        .unwrap();
    assert_eq!(sse3.status(), StatusCode::TOO_MANY_REQUESTS);
    drop(sse2);

    // 4. Revoke auth and notify -> emits terminal event: error with 401.
    allowed.store(false, Ordering::Release);
    hub.notify_table("tenant", tenant_id);
    let err_chunk = next_chunk(&mut body).await.expect("error SSE frame");
    assert!(err_chunk.contains("event: error"), "err: {err_chunk}");
    assert!(err_chunk.contains(r#""status":401"#), "err: {err_chunk}");
    hub.close();
}
`
