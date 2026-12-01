package rustrestgen

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

const webhooksService = "fixture-webhooks-api"

// TestWriteRustAPIGoldenWebhooks pins the crate for fixture-webhooks-api:
// webhook.receiveStripeEvent (@hmacVerified stripe),
// webhook.receiveGithubEvent (@hmacVerified github),
// webhook.receiveRawGithubEvent (@hmacVerified github,
// @manualRouteRegistration) and event.getEvent, which is not a webhook.
// Implementations needs a verifier for both providers, the manual
// operation's included, and build_router wraps each mounted webhook route in
// webhook_verified, outside the route's RouteControls: stripe's
// @rateLimit and github's @requirePermission. Regenerate with:
// go test ./internal/generator/rustrestgen -run TestWriteRustAPIGoldenWebhooks -update
func TestWriteRustAPIGoldenWebhooks(t *testing.T) {
	output := generateRustAPI(t, webhooksService, false, "", nil)
	if want := []string{"github", "stripe"}; !slices.Equal(output.WebhookProviders, want) {
		t.Errorf("WebhookProviders = %v, want %v", output.WebhookProviders, want)
	}
	generated := writeGoldenAPI(t, webhooksService, output)
	router := generated["src/router.rs"]
	for _, want := range []string{
		"let route = RouteControls::under(transport)\n        .rate_limiter(limits.of(&crate::operations::WEBHOOK_RECEIVE_STRIPE_EVENT))\n        .apply(post(handle_webhook_receive_stripe_event));\n    router = router.route(\n        \"/api/webhooks/stripe\",\n        webhook_verified(\n            route,\n            Arc::clone(&state.implementations.webhook_verifiers[\"stripe\"]),",
		"let route = RouteControls::under(transport)\n        .authorize(Arc::clone(&state.implementations.authenticator), &[\"webhooks.receive\"])\n        .operation(\"receiveGithubEvent\")\n        .apply(post(handle_webhook_receive_github_event));\n    router = router.route(\n        \"/api/webhooks/github\",\n        webhook_verified(\n            route,\n            Arc::clone(&state.implementations.webhook_verifiers[\"github\"]),",
		`router = router.route("/api/events/{id}", get(handle_event_get_event));`,
	} {
		if !strings.Contains(router, want) {
			t.Errorf("router.rs missing %q", want)
		}
	}
}

// TestWebhooksAPICrateBuildsAndRoutes runs cargo test on the Rust API crate
// of fixture-webhooks-api with webhooksRouterTest: build_router panics
// without a verifier for each provider, a provider's verifier runs before
// the rate limit, the permission check, the handler and its body extractor,
// the handler receives the body the verifier read, the manual route runs
// the verifier once the service wraps it in webhook_verified, and a route
// that is not a webhook runs none. A webhook's input drops the keys its
// type does not declare unless the type is @strictJSON (D87).
func TestWebhooksAPICrateBuildsAndRoutes(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, webhooksService))
	if err != nil {
		t.Fatalf("load %s: %v", webhooksService, err)
	}
	addNestedWebhookFixtures(t, schema)
	cargoTestAPICrate(t, webhooksService, schema, "webhooks", webhooksRouterTest)
}

// addNestedWebhookFixtures extends fixture-webhooks-api in memory with a
// webhook operation whose input reaches nested open objects, closed
// @strictJSON and @denyUnknownFields objects, arrays, 2D arrays, maps,
// maps of arrays, discriminated and untagged unions, variants, and cyclic
// self-referential and mutually recursive types (D87, #666).
func addNestedWebhookFixtures(t *testing.T, schema *ir.Schema) {
	t.Helper()
	kindOpen, kindStrict, kindDeny := "open", "strict", "deny"
	schema.Enums["VariantMode"] = &ir.EnumDef{
		Name: "VariantMode",
		Values: []ir.EnumValueDef{
			{Name: "Open", SerializedAs: "open"},
			{Name: "Strict", SerializedAs: "strict"},
			{Name: "Deny", SerializedAs: "deny"},
		},
	}
	schema.Types["OpenDetail"] = &ir.TypeDef{
		Name: "OpenDetail",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "code", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "label", TypeRef: ir.TypeRef{Name: "string"}},
		},
	}
	schema.Types["StrictDetail"] = &ir.TypeDef{
		Name:       "StrictDetail",
		Role:       ir.RoleEmbeddedStruct,
		StrictJSON: true,
		Fields: []*ir.FieldDef{
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "inner", TypeRef: ir.TypeRef{Name: "OpenDetail"}},
		},
	}
	schema.Types["DenyDetail"] = &ir.TypeDef{
		Name:              "DenyDetail",
		Role:              ir.RoleEmbeddedStruct,
		DenyUnknownFields: true,
		Fields: []*ir.FieldDef{
			{Name: "token", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "inner", TypeRef: ir.TypeRef{Name: "OpenDetail"}},
		},
	}
	schema.Types["DiscOpen"] = &ir.TypeDef{
		Name: "DiscOpen",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "kind", TypeRef: ir.TypeRef{Name: "string"}, Required: true, InternalMetadata: true, Default: &kindOpen},
			{Name: "value", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "detail", TypeRef: ir.TypeRef{Name: "OpenDetail"}},
		},
	}
	schema.Types["DiscStrict"] = &ir.TypeDef{
		Name:       "DiscStrict",
		Role:       ir.RoleEmbeddedStruct,
		StrictJSON: true,
		Fields: []*ir.FieldDef{
			{Name: "kind", TypeRef: ir.TypeRef{Name: "string"}, Required: true, InternalMetadata: true, Default: &kindStrict},
			{Name: "strict_val", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.Types["DiscDeny"] = &ir.TypeDef{
		Name:              "DiscDeny",
		Role:              ir.RoleEmbeddedStruct,
		DenyUnknownFields: true,
		Fields: []*ir.FieldDef{
			{Name: "kind", TypeRef: ir.TypeRef{Name: "string"}, Required: true, InternalMetadata: true, Default: &kindDeny},
			{Name: "deny_val", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.Unions["DiscPayload"] = &ir.UnionDef{
		Name:  "DiscPayload",
		Types: []string{"DiscOpen", "DiscStrict", "DiscDeny"},
	}
	schema.Types["UntaggedDeny"] = &ir.TypeDef{
		Name:              "UntaggedDeny",
		Role:              ir.RoleEmbeddedStruct,
		DenyUnknownFields: true,
		Fields: []*ir.FieldDef{
			{Name: "deny_key", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.Types["UntaggedOpen"] = &ir.TypeDef{
		Name: "UntaggedOpen",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "open_key", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "detail", TypeRef: ir.TypeRef{Name: "OpenDetail"}},
		},
	}
	schema.Types["UntaggedStrict"] = &ir.TypeDef{
		Name:       "UntaggedStrict",
		Role:       ir.RoleEmbeddedStruct,
		StrictJSON: true,
		Fields: []*ir.FieldDef{
			{Name: "strict_key", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.Unions["UntaggedPayload"] = &ir.UnionDef{
		Name:  "UntaggedPayload",
		Types: []string{"UntaggedDeny", "UntaggedOpen", "UntaggedStrict"},
	}
	schema.Unions["StepVariant"] = &ir.UnionDef{
		Name:  "StepVariant",
		Types: []string{"OpenDetail", "StrictDetail", "DenyDetail"},
		By:    "variant_mode",
		Arms: map[string]string{
			"open":   "OpenDetail",
			"strict": "StrictDetail",
			"deny":   "DenyDetail",
		},
	}
	schema.Types["TreeNode"] = &ir.TypeDef{
		Name: "TreeNode",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "label", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "next", TypeRef: ir.TypeRef{Name: "TreeNode"}},
			{Name: "children", TypeRef: ir.TypeRef{Name: "TreeNode", IsArray: true}},
		},
	}
	schema.Types["CycleA"] = &ir.TypeDef{
		Name: "CycleA",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "a", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "b", TypeRef: ir.TypeRef{Name: "CycleB"}},
		},
	}
	schema.Types["CycleB"] = &ir.TypeDef{
		Name: "CycleB",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "b", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "a", TypeRef: ir.TypeRef{Name: "CycleA"}},
		},
	}
	schema.Types["ComplexWebhookEvent"] = &ir.TypeDef{
		Name: "ComplexWebhookEvent",
		Role: ir.RoleAPIInput,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "open", TypeRef: ir.TypeRef{Name: "OpenDetail"}},
			{Name: "strict_child", TypeRef: ir.TypeRef{Name: "StrictDetail"}},
			{Name: "deny_child", TypeRef: ir.TypeRef{Name: "DenyDetail"}},
			{Name: "items", TypeRef: ir.TypeRef{Name: "OpenDetail", IsArray: true}},
			{Name: "strict_items", TypeRef: ir.TypeRef{Name: "StrictDetail", IsArray: true}},
			{Name: "matrix", TypeRef: ir.TypeRef{Name: "OpenDetail", IsArray: true, IsArrayOfArrays: true}},
			{Name: "by_key", TypeRef: ir.TypeRef{Name: "OpenDetail", IsMap: true}},
			{Name: "groups", TypeRef: ir.TypeRef{Name: "OpenDetail", IsMap: true, IsArray: true}},
			{Name: "disc", TypeRef: ir.TypeRef{Name: "DiscPayload"}},
			{Name: "untagged", TypeRef: ir.TypeRef{Name: "UntaggedPayload"}},
			{Name: "variant_mode", TypeRef: ir.TypeRef{Name: "VariantMode"}},
			{Name: "variant_data", TypeRef: ir.TypeRef{Name: "StepVariant"}},
			{Name: "tree", TypeRef: ir.TypeRef{Name: "TreeNode"}},
			{Name: "cycle", TypeRef: ir.TypeRef{Name: "CycleA"}},
		},
	}
	for _, set := range schema.OperationSets {
		if set.Name == "WebhookMutations" {
			set.Operations = append(set.Operations, &ir.FieldDef{
				Name:       "receiveComplexEvent",
				TypeRef:    ir.TypeRef{Name: "EventReceipt"},
				Required:   true,
				HTTPMethod: "POST",
				RestPath:   "webhooks/complex",
				Webhook:    true,
				Public:     true,
				Arguments: []*ir.ArgumentDef{
					{Name: "event", TypeRef: ir.TypeRef{Name: "ComplexWebhookEvent"}, Required: true},
				},
			})
			return
		}
	}
	t.Fatalf("schema %s has no WebhookMutations operation set", schema.Name)
}

// webhooksRouterTest is tests/webhooks.rs of the generated API crate, with
// API_CRATE and RUNTIME_CRATE replaced by the crates' module names. Each
// provider's verifier compares a header with a keyed FNV-1a hash of the
// body, standing in for the HMAC a provider sends, and records that it ran.
const webhooksRouterTest = `use std::collections::HashMap;
use std::panic::{catch_unwind, AssertUnwindSafe};
use std::sync::{Arc, Mutex};

use API_CRATE::{
    build_router, types, webhook_verified, EventGetEventArgs, EventImplementation, Implementations,
    WebhookImplementation, WebhookReceiveComplexEventArgs, WebhookReceiveGithubEventArgs,
    WebhookReceiveLedgerEventArgs, WebhookReceivePlaidEventArgs, WebhookReceiveStripeEventArgs,
    WebhookVerifier,
};
use RUNTIME_CRATE::{bearer_token, error_response, ApiError, Authenticator, Principal, RequestContext};
use async_trait::async_trait;
use axum::body::{to_bytes, Body};
use axum::extract::Request;
use axum::http::request::Parts;
use axum::http::StatusCode;
use axum::middleware::Next;
use axum::response::{IntoResponse, Response};
use axum::routing::post;
use axum::Router;
use serde_json::{json, Value};
use tower::ServiceExt;

type Log = Arc<Mutex<Vec<String>>>;

fn signature(secret: &str, body: &[u8]) -> String {
    let mut hash: u64 = 0xcbf29ce484222325;
    for byte in secret.as_bytes().iter().chain(body) {
        hash ^= u64::from(*byte);
        hash = hash.wrapping_mul(0x100000001b3);
    }
    format!("{hash:016x}")
}

struct Signed {
    provider: &'static str,
    header: &'static str,
    log: Log,
}

#[async_trait]
impl WebhookVerifier for Signed {
    async fn verify(&self, request: Request, next: Next) -> Response {
        self.log.lock().unwrap().push(format!("verify {}", self.provider));
        let (parts, body) = request.into_parts();
        let Ok(bytes) = to_bytes(body, 1 << 20).await else {
            return error_response(ApiError::bad_request("The body could not be read")).into_response();
        };
        let sent = parts.headers.get(self.header).and_then(|value| value.to_str().ok());
        if sent != Some(signature(self.provider, &bytes).as_str()) {
            return error_response(ApiError::unauthorized("The webhook signature does not match")).into_response();
        }
        next.run(Request::from_parts(parts, Body::from(bytes))).await
    }
}

// Tokens takes the bearer token as the caller's subject, holding
// webhooks.receive unless the token is "outsider".
struct Tokens {
    log: Log,
}

#[async_trait]
impl Authenticator for Tokens {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        self.log.lock().unwrap().push("authenticate".to_string());
        Ok(bearer_token(&request.headers).map(|token| {
            let permissions: &[&str] = if token == "outsider" { &[] } else { &["webhooks.receive"] };
            Principal::new(token, permissions.iter().copied())
        }))
    }
}

struct Events {
    log: Log,
}

fn receipt(id: String) -> types::EventReceipt {
    types::EventReceipt { id, received: true }
}

#[async_trait]
impl EventImplementation for Events {
    async fn get_event(&self, _ctx: RequestContext, args: EventGetEventArgs) -> Result<types::EventReceipt, ApiError> {
        self.log.lock().unwrap().push("get_event".to_string());
        Ok(receipt(args.id))
    }
}

#[async_trait]
impl WebhookImplementation for Events {
    async fn receive_stripe_event(&self, _ctx: RequestContext, args: WebhookReceiveStripeEventArgs) -> Result<types::EventReceipt, ApiError> {
        let event = serde_json::to_string(&args.input).unwrap();
        self.log.lock().unwrap().push(format!("receive_stripe_event {event}"));
        Ok(receipt(args.input.id))
    }
    async fn receive_github_event(&self, ctx: RequestContext, args: WebhookReceiveGithubEventArgs) -> Result<types::EventReceipt, ApiError> {
        let caller = ctx.principal.map(|principal| principal.subject).unwrap_or_default();
        self.log.lock().unwrap().push(format!("receive_github_event {} {} from {caller}", args.id, args.action));
        Ok(receipt(args.id))
    }
    async fn receive_plaid_event(&self, _ctx: RequestContext, args: WebhookReceivePlaidEventArgs) -> Result<types::EventReceipt, ApiError> {
        let event = serde_json::to_string(&args.input).unwrap();
        self.log.lock().unwrap().push(format!("receive_plaid_event {event}"));
        Ok(receipt(args.input.item_id))
    }
    async fn receive_ledger_event(&self, _ctx: RequestContext, args: WebhookReceiveLedgerEventArgs) -> Result<types::EventReceipt, ApiError> {
        self.log.lock().unwrap().push(format!("receive_ledger_event {}", args.input.id));
        Ok(receipt(args.input.id))
    }
    async fn receive_complex_event(&self, _ctx: RequestContext, args: WebhookReceiveComplexEventArgs) -> Result<types::EventReceipt, ApiError> {
        let event = serde_json::to_string(&args.input).unwrap();
        self.log.lock().unwrap().push(format!("receive_complex_event {event}"));
        Ok(receipt(args.input.id))
    }
}

fn verifier(provider: &'static str, log: &Log) -> Arc<dyn WebhookVerifier> {
    let header = if provider == "stripe" { "stripe-signature" } else { "x-hub-signature-256" };
    Arc::new(Signed { provider, header, log: log.clone() })
}

fn implementations(log: &Log, providers: &[&'static str]) -> Implementations {
    let events = Arc::new(Events { log: log.clone() });
    Implementations {
        event: events.clone(),
        webhook: events,
        authenticator: Arc::new(Tokens { log: log.clone() }),
        webhook_verifiers: providers.iter().map(|provider| (provider.to_string(), verifier(provider, log))).collect::<HashMap<_, _>>(),
    }
}

fn router(log: &Log) -> Router {
    build_router(implementations(log, &["stripe", "github"]))
}

// send answers the status and the JSON body, or null for an empty body.
async fn send(router: Router, method: &str, uri: &str, body: &str, signed_by: Option<&str>, token: Option<&str>) -> (StatusCode, Value) {
    let mut request = axum::http::Request::builder().method(method).uri(uri).header("content-type", "application/json");
    if let Some(provider) = signed_by {
        let header = if provider == "stripe" { "stripe-signature" } else { "x-hub-signature-256" };
        request = request.header(header, signature(provider, body.as_bytes()));
    }
    if let Some(token) = token {
        request = request.header("authorization", format!("Bearer {token}"));
    }
    let response = router.oneshot(request.body(Body::from(body.to_string())).unwrap()).await.unwrap();
    let status = response.status();
    let bytes = to_bytes(response.into_body(), usize::MAX).await.unwrap();
    if bytes.is_empty() {
        return (status, Value::Null);
    }
    (status, serde_json::from_slice(&bytes).unwrap_or(Value::Null))
}

fn entries(log: &Log) -> Vec<String> {
    log.lock().unwrap().clone()
}

#[test]
fn build_router_panics_without_a_verifier_for_each_provider() {
    let log = Log::default();
    let missing = implementations(&log, &["stripe"]);
    assert_eq!(
        missing.validate_implementations(),
        Err("Implementations.webhook_verifiers for provider github is required".to_string())
    );
    let panic = catch_unwind(AssertUnwindSafe(|| build_router(missing))).unwrap_err();
    let message = panic.downcast_ref::<String>().cloned().unwrap_or_default();
    assert_eq!(message, "Implementations.webhook_verifiers for provider github is required");
    assert!(implementations(&log, &["stripe", "github"]).validate_implementations().is_ok());
}

#[tokio::test]
async fn a_signed_event_reaches_the_handler_with_the_body_the_verifier_read() {
    let log = Log::default();
    let body = r#"{"id":"evt_1","type":"invoice.paid"}"#;
    let (status, envelope) = send(router(&log), "POST", "/api/webhooks/stripe", body, Some("stripe"), None).await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(envelope["data"], json!({"id": "evt_1", "received": true}));
    assert_eq!(
        entries(&log),
        vec!["verify stripe".to_string(), r#"receive_stripe_event {"id":"evt_1","type":"invoice.paid"}"#.to_string()]
    );
}

// An unsigned request is refused before the handler, and before its Json
// extractor would refuse a body that is not JSON.
#[tokio::test]
async fn an_unsigned_event_is_refused_before_the_handler_and_its_extractor() {
    let log = Log::default();
    for (path, body, signed_by) in [
        ("/api/webhooks/stripe", r#"{"id":"evt_2"}"#, None),
        ("/api/webhooks/stripe", "not json", None),
        ("/api/webhooks/github", r#"{"id":"d1","action":"opened"}"#, Some("stripe")),
    ] {
        let (status, envelope) = send(router(&log), "POST", path, body, signed_by, Some("octocat")).await;
        assert_eq!(status, StatusCode::UNAUTHORIZED, "{path} {body}");
        assert_eq!(envelope["code"], "unauthorized", "{path} {body}");
    }
    assert_eq!(entries(&log), vec!["verify stripe", "verify stripe", "verify github"]);

    let (status, _) = send(router(&log), "POST", "/api/webhooks/github", r#"{"id":"d1","action":"opened"}"#, Some("github"), Some("octocat")).await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(entries(&log).last().unwrap(), "receive_github_event d1 opened from octocat");
}

// stripe is @rateLimit({ requestsPerMinute: 1 }): an unsigned request is
// refused by the verifier and takes no token from the bucket.
#[tokio::test]
async fn the_verifier_runs_before_the_rate_limit() {
    let log = Log::default();
    let router = router(&log);
    let body = r#"{"id":"evt_3","type":"invoice.paid"}"#;
    let (status, _) = send(router.clone(), "POST", "/api/webhooks/stripe", body, None, None).await;
    assert_eq!(status, StatusCode::UNAUTHORIZED);
    let (status, _) = send(router.clone(), "POST", "/api/webhooks/stripe", body, Some("stripe"), None).await;
    assert_eq!(status, StatusCode::OK);
    let (status, envelope) = send(router.clone(), "POST", "/api/webhooks/stripe", body, Some("stripe"), None).await;
    assert_eq!(status, StatusCode::TOO_MANY_REQUESTS);
    assert_eq!(envelope["code"], "too_many_requests");
    let (status, _) = send(router, "POST", "/api/webhooks/stripe", body, None, None).await;
    assert_eq!(status, StatusCode::UNAUTHORIZED);
    assert_eq!(
        entries(&log),
        vec!["verify stripe", "verify stripe", r#"receive_stripe_event {"id":"evt_3","type":"invoice.paid"}"#, "verify stripe", "verify stripe"]
    );
}

// github is @requirePermission(["webhooks.receive"]): the verifier runs
// first, so an unsigned request costs no authentication.
#[tokio::test]
async fn the_verifier_runs_before_the_permission_check() {
    let log = Log::default();
    let body = r#"{"id":"d2","action":"closed"}"#;
    let (status, _) = send(router(&log), "POST", "/api/webhooks/github", body, None, Some("octocat")).await;
    assert_eq!(status, StatusCode::UNAUTHORIZED);
    assert_eq!(entries(&log), vec!["verify github"]);

    let (status, envelope) = send(router(&log), "POST", "/api/webhooks/github", body, Some("github"), None).await;
    assert_eq!(status, StatusCode::UNAUTHORIZED);
    assert_eq!(envelope["detail"], "Authentication required");
    let (status, envelope) = send(router(&log), "POST", "/api/webhooks/github", body, Some("github"), Some("outsider")).await;
    assert_eq!(status, StatusCode::FORBIDDEN);
    assert_eq!(envelope["code"], "forbidden");
    assert_eq!(entries(&log), vec!["verify github", "verify github", "authenticate", "verify github", "authenticate"]);
}

#[tokio::test]
async fn a_route_that_is_not_a_webhook_runs_no_verifier() {
    let log = Log::default();
    let (status, envelope) = send(router(&log), "GET", "/api/events/evt_1", "", None, None).await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(envelope["data"], json!({"id": "evt_1", "received": true}));
    assert_eq!(entries(&log), vec!["get_event"]);

    let (status, _) = send(router(&log), "GET", "/api/webhooks/stripe", "", None, None).await;
    assert_eq!(status, StatusCode::METHOD_NOT_ALLOWED);
    assert_eq!(entries(&log), vec!["get_event"]);
}

// A webhook's input drops the keys its type does not declare, at the top
// level and in a nested @allowUnknownFields type, and checks the ones it
// declares (D87).
#[tokio::test]
async fn a_webhook_input_drops_the_keys_its_type_does_not_declare() {
    let log = Log::default();
    let body = r#"{"webhook_type":"TRANSACTIONS","webhook_code":"SYNC_UPDATES_AVAILABLE","item_id":"item-1","environment":"sandbox","Item_Id":"another","error":{"error_code":"ITEM_LOGIN_REQUIRED","error_message":"the login changed"}}"#;
    let (status, envelope) = send(router(&log), "POST", "/api/webhooks/plaid", body, None, None).await;
    assert_eq!(status, StatusCode::OK, "{envelope}");
    let entry = entries(&log).pop().unwrap();
    let event: Value = serde_json::from_str(entry.strip_prefix("receive_plaid_event ").unwrap()).unwrap();
    assert_eq!(
        event,
        json!({"webhook_type": "TRANSACTIONS", "webhook_code": "SYNC_UPDATES_AVAILABLE", "item_id": "item-1", "error": {"error_code": "ITEM_LOGIN_REQUIRED"}})
    );

    let missing = r#"{"webhook_type":"TRANSACTIONS","webhook_code":"SYNC_UPDATES_AVAILABLE","environment":"sandbox"}"#;
    let (status, envelope) = send(router(&log), "POST", "/api/webhooks/plaid", missing, None, None).await;
    assert_eq!(status, StatusCode::BAD_REQUEST);
    assert_eq!(envelope["details"]["reason"], "validation failed", "{envelope}");
    assert_eq!(envelope["errors"]["item_id"][0]["validator"], "required", "{envelope}");
    let mistyped = r#"{"webhook_type":"TRANSACTIONS","webhook_code":7,"item_id":"item-1","environment":"sandbox"}"#;
    let (status, envelope) = send(router(&log), "POST", "/api/webhooks/plaid", mistyped, None, None).await;
    assert_eq!(status, StatusCode::BAD_REQUEST);
    assert_eq!(envelope["errors"]["webhook_code"][0]["validator"], "type", "{envelope}");
    assert_eq!(entries(&log).len(), 1);
}

// A webhook's input whose type is @strictJSON refuses a key the type does
// not declare (D87).
#[tokio::test]
async fn a_strict_json_webhook_input_refuses_a_key_its_type_does_not_declare() {
    let log = Log::default();
    let body = r#"{"id":"ledger-1","environment":"sandbox"}"#;
    let (status, envelope) = send(router(&log), "POST", "/api/webhooks/ledger", body, None, None).await;
    assert_eq!(status, StatusCode::BAD_REQUEST);
    assert_eq!(envelope["details"]["reason"], "unknown fields: environment", "{envelope}");
    let (status, _) = send(router(&log), "POST", "/api/webhooks/ledger", r#"{"id":"ledger-1"}"#, None, None).await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(entries(&log), vec!["receive_ledger_event ledger-1"]);
}

// webhook.receiveRawGithubEvent is @manualRouteRegistration: build_router
// does not mount it, and the service's route runs the github verifier once
// it is wrapped in webhook_verified.
#[tokio::test]
async fn the_service_wraps_its_manual_route_in_webhook_verified() {
    let log = Log::default();
    let body = r#"{"payload":"ping"}"#;
    let (status, _) = send(router(&log), "POST", "/api/webhooks/github/raw", body, Some("github"), None).await;
    assert_eq!(status, StatusCode::NOT_FOUND);

    let raw = webhook_verified(post(|body: String| async move { format!(r#"{{"raw":{body}}}"#) }), verifier("github", &log));
    let mounted = || router(&log).route("/api/webhooks/github/raw", raw.clone());
    let (status, received) = send(mounted(), "POST", "/api/webhooks/github/raw", body, Some("github"), None).await;
    assert_eq!(status, StatusCode::OK);
    assert_eq!(received, json!({"raw": {"payload": "ping"}}));
    let (status, _) = send(mounted(), "POST", "/api/webhooks/github/raw", body, None, None).await;
    assert_eq!(status, StatusCode::UNAUTHORIZED);
    assert_eq!(entries(&log), vec!["verify github", "verify github"]);
}

// Nested structs, arrays, 2D arrays, maps, maps of arrays, discriminated
// unions, untagged unions, variants, and cyclic graphs under UnknownFields::Allow
// drop unknown and case-mismatched keys on open types while closed nested types
// (@strictJSON and @denyUnknownFields) keep rejecting them (#666).
#[tokio::test]
async fn nested_webhook_input_strips_open_types_and_rejects_closed_types() {
    let log = Log::default();
    let accepted = json!({
        "id": "cx-1",
        "top_extra": 1,
        "Id": "wrong-case",
        "open": {"code": "ok", "Code": "wrong-case", "extra": 2},
        "strict_child": {"name": "s1", "inner": {"code": "in1", "extra": 3}},
        "deny_child": {"token": "t1", "inner": {"code": "in2", "extra": 4}},
        "items": [{"code": "a", "extra": 1}, {"code": "b", "Code": "drop"}],
        "strict_items": [{"name": "si1", "inner": {"code": "in3", "extra": 5}}],
        "matrix": [[{"code": "m1", "extra": 1}], [{"code": "m2", "extra": 2}]],
        "by_key": {"k1": {"code": "d1", "extra": 1}},
        "groups": {"g1": [{"code": "gl1", "extra": 1}]},
        "disc": {"kind": "open", "value": "v1", "extra": 9, "detail": {"code": "dd1", "extra": 10}},
        "untagged": {"open_key": "u1", "extra": 11, "detail": {"code": "ud1", "extra": 12}},
        "variant_mode": "open",
        "variant_data": {"code": "vo1", "extra": 13},
        "tree": {"label": "root", "extra": 1, "next": {"label": "child", "extra": 2}, "children": [{"label": "leaf", "extra": 3}]},
        "cycle": {"a": "a1", "extra": 1, "b": {"b": "b1", "extra": 2, "a": {"a": "a2", "extra": 3}}}
    });
    let (status, envelope) = send(router(&log), "POST", "/api/webhooks/complex", &accepted.to_string(), None, None).await;
    assert_eq!(status, StatusCode::OK, "{envelope}");
    let entry = entries(&log).pop().unwrap();
    let got: Value = serde_json::from_str(entry.strip_prefix("receive_complex_event ").unwrap()).unwrap();
    assert_eq!(
        got,
        json!({
            "id": "cx-1",
            "open": {"code": "ok"},
            "strict_child": {"name": "s1", "inner": {"code": "in1"}},
            "deny_child": {"token": "t1", "inner": {"code": "in2"}},
            "items": [{"code": "a"}, {"code": "b"}],
            "strict_items": [{"name": "si1", "inner": {"code": "in3"}}],
            "matrix": [[{"code": "m1"}], [{"code": "m2"}]],
            "by_key": {"k1": {"code": "d1"}},
            "groups": {"g1": [{"code": "gl1"}]},
            "disc": {"kind": "open", "value": "v1", "detail": {"code": "dd1"}},
            "untagged": {"open_key": "u1", "detail": {"code": "ud1"}},
            "variant_mode": "open",
            "variant_data": {"code": "vo1"},
            "tree": {"label": "root", "next": {"label": "child"}, "children": [{"label": "leaf"}]},
            "cycle": {"a": "a1", "b": {"b": "b1", "a": {"a": "a2"}}}
        })
    );

    // Closed nested types (@strictJSON and @denyUnknownFields) must reject
    // unknown and case-mismatched keys at every position.
    let refused_cases = [
        ("strict child unknown", json!({"id": "r1", "strict_child": {"name": "s", "bogus": 1}})),
        ("strict child case mismatch", json!({"id": "r2", "strict_child": {"Name": "s"}})),
        ("deny child unknown", json!({"id": "r3", "deny_child": {"token": "t", "bogus": 1}})),
        ("deny child case mismatch", json!({"id": "r4", "deny_child": {"Token": "t"}})),
        ("strict array element unknown", json!({"id": "r5", "strict_items": [{"name": "s", "bogus": 1}]})),
        ("disc strict unknown", json!({"id": "r6", "disc": {"kind": "strict", "strict_val": "v", "bogus": 1}})),
        ("disc deny unknown", json!({"id": "r7", "disc": {"kind": "deny", "deny_val": "v", "bogus": 1}})),
        ("untagged strict unknown", json!({"id": "r8", "untagged": {"strict_key": "s", "bogus": 1}})),
        ("untagged deny unknown", json!({"id": "r9", "untagged": {"deny_key": "d", "bogus": 1}})),
        ("variant strict unknown", json!({"id": "r10", "variant_mode": "strict", "variant_data": {"name": "s", "bogus": 1}})),
        ("variant deny unknown", json!({"id": "r11", "variant_mode": "deny", "variant_data": {"token": "t", "bogus": 1}})),
    ];
    for (label, body) in refused_cases {
        let (status, envelope) = send(router(&log), "POST", "/api/webhooks/complex", &body.to_string(), None, None).await;
        assert_eq!(status, StatusCode::BAD_REQUEST, "{label}: {envelope}");
    }
    // Valid closed union and variant arms still succeed.
    let valid_closed = [
        json!({"id": "ok1", "disc": {"kind": "strict", "strict_val": "v"}}),
        json!({"id": "ok2", "disc": {"kind": "deny", "deny_val": "v"}}),
        json!({"id": "ok3", "untagged": {"strict_key": "s"}}),
        json!({"id": "ok4", "untagged": {"deny_key": "d"}}),
        json!({"id": "ok5", "variant_mode": "strict", "variant_data": {"name": "s", "inner": {"code": "c", "extra": 1}}}),
        json!({"id": "ok6", "variant_mode": "deny", "variant_data": {"token": "t", "inner": {"code": "c", "extra": 1}}}),
    ];
    for body in valid_closed {
        let (status, envelope) = send(router(&log), "POST", "/api/webhooks/complex", &body.to_string(), None, None).await;
        assert_eq!(status, StatusCode::OK, "{body}: {envelope}");
    }
}
`
