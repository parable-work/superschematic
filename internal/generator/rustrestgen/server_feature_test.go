package rustrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// TestHostlessServerFeatureBuildsAndDispatchesWithoutAxumOrTokio verifies D116's
// `server` Cargo feature: a generated Rust API crate built with
// `--no-default-features` links neither axum nor tokio (nor tower-layer /
// tower-service), passes `cargo clippy --no-default-features -- -D warnings`,
// and dispatches requests through `Api::handle` driven by `runtime::block_on`
// across route matching, path/query/body decoding, auth/permissions, HEAD,
// 405, 404, OpenAPI, and MCP.
func TestHostlessServerFeatureBuildsAndDispatchesWithoutAxumOrTokio(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargoPath, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping hostless Rust API build")
	}
	paths := testpaths.Local(t)

	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-api"))
	if err != nil {
		t.Fatalf("load fixture-api: %v", err)
	}
	withoutEncryption(schema)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	typesDir := filepath.Join(root, "types", "rust", "fixture-api")
	apiDir := filepath.Join(root, "api", "fixture-api")

	typesOutput, err := rustgen.Generate(schema, rustgen.Options{SchemaName: "fixture-api", Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("rustgen.Generate: %v", err)
	}
	if err := rustgen.WriteTypes(typesOutput, typesDir); err != nil {
		t.Fatalf("rustgen.WriteTypes: %v", err)
	}
	output, err := generateFrom(schema, apiSource{}, Options{
		SchemaName: "fixture-api",
		TypesCrate: naming.Default().RustTypesCrate("fixture-api"),
		TypesDir:   typesDir,
		OutputDir:  apiDir,
		Clock:      nestedArraysClock,
		MCP:        true,
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if err := SetReplacePaths(output, paths, apiDir); err != nil {
		t.Fatalf("set replace paths: %v", err)
	}
	if err := WriteAPI(output, apiDir); err != nil {
		t.Fatalf("write api: %v", err)
	}

	cargoToml, err := os.ReadFile(filepath.Join(apiDir, "Cargo.toml"))
	if err != nil {
		t.Fatal(err)
	}
	cargoToml = append(cargoToml, []byte("\n"+testpaths.RustPatch(paths, naming.Default()))...)
	if err := os.WriteFile(filepath.Join(apiDir, "Cargo.toml"), cargoToml, 0o644); err != nil {
		t.Fatal(err)
	}

	testSrc := strings.NewReplacer(
		"API_CRATE", strings.ReplaceAll(output.CrateName, "-", "_"),
		"RUNTIME_CRATE", output.RuntimeCrateIdent,
	).Replace(hostlessDirectHandleTest)
	if err := os.MkdirAll(filepath.Join(apiDir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "tests", "hostless.rs"), []byte(testSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	targetDir := os.Getenv("CARGO_TARGET_DIR")
	if targetDir == "" {
		targetDir = filepath.Join(t.TempDir(), "target")
	}

	run := func(args ...string) string {
		cmd := exec.Command(cargoPath, args...)
		cmd.Dir = apiDir
		cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+targetDir)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("cargo %s failed: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}

	// Verify the hostless dependency tree excludes axum, tokio, tower-layer, and tower-service.
	tree := run("tree", "--no-default-features", "--edges", "normal")
	for _, forbidden := range []string{"axum ", "tokio ", "tower-layer ", "tower-service "} {
		if strings.Contains(tree, forbidden) {
			t.Fatalf("cargo tree --no-default-features unexpectedly includes %q:\n%s", strings.TrimSpace(forbidden), tree)
		}
	}

	run("clippy", "--no-default-features", "--all-targets", "--", "-D", "warnings")
	run("test", "--no-default-features", "--test", "hostless")
}

const hostlessDirectHandleTest = `use std::sync::Arc;

use API_CRATE::{
    types, Api, Implementations, SessionImplementation, TenantCreateTenantArgs,
    TenantGetTenantArgs, TenantImplementation, TenantListTenantsArgs, TenantUpdateSecretArgs,
};
use RUNTIME_CRATE::{
    bearer_token, block_on, ApiError, Authenticator, Bytes, Principal, RequestContext,
    RouterOptions,
};
use async_trait::async_trait;
use http::{header::ALLOW, request::Parts, Method, Request, StatusCode};
use serde_json::{json, Value};

struct Users;

#[async_trait]
impl Authenticator for Users {
    async fn authenticate(&self, request: &Parts) -> Result<Option<Principal>, ApiError> {
        Ok(bearer_token(&request.headers).map(|token| {
            let (subject, permissions) = token.split_once(':').unwrap_or((token, ""));
            Principal::new(subject, permissions.split(',').filter(|p| !p.is_empty()))
        }))
    }
}

struct Tenants;

fn uuid(digit: &str) -> types::IdentityUUID {
    serde_json::from_value(json!(format!("00000000-0000-0000-0000-00000000000{digit}"))).unwrap()
}

fn view(id: types::IdentityUUID, name: &str, ctx: &RequestContext) -> types::TenantView {
    let who = ctx
        .principal
        .as_ref()
        .map(|p| p.subject.clone())
        .unwrap_or_default();
    types::TenantView {
        id,
        name: name.to_string(),
        user_count: 1.0,
        internal_debug_label: who,
    }
}

#[async_trait]
impl SessionImplementation for Tenants {
    async fn current_tenant(&self, ctx: RequestContext) -> Result<types::TenantView, ApiError> {
        Ok(view(uuid("0"), "me", &ctx))
    }
}

#[async_trait]
impl TenantImplementation for Tenants {
    async fn list_tenants(
        &self,
        ctx: RequestContext,
        args: TenantListTenantsArgs,
    ) -> Result<Vec<types::TenantView>, ApiError> {
        Ok(args
            .ids
            .into_iter()
            .map(|id| view(id, "listed", &ctx))
            .collect())
    }

    async fn create_tenant(
        &self,
        ctx: RequestContext,
        args: TenantCreateTenantArgs,
    ) -> Result<types::TenantView, ApiError> {
        Ok(view(uuid("9"), &args.input.name, &ctx))
    }

    async fn get_tenant(
        &self,
        ctx: RequestContext,
        args: TenantGetTenantArgs,
    ) -> Result<types::TenantView, ApiError> {
        let label = if args.include_archived {
            "archived"
        } else {
            "live"
        };
        Ok(view(args.id, label, &ctx))
    }

    async fn update_secret(
        &self,
        ctx: RequestContext,
        args: TenantUpdateSecretArgs,
    ) -> Result<types::TenantView, ApiError> {
        Ok(view(args.id, &args.secret, &ctx))
    }
}

fn build_api() -> Api {
    let impls = Implementations {
        session: Arc::new(Tenants),
        tenant: Arc::new(Tenants),
        authenticator: Arc::new(Users),
    };
    let mut options = RouterOptions::default();
    options.mcp = options
        .mcp
        .with_confirmation_key("0123456789abcdef0123456789abcdef");
    Api::with(impls, options)
}

fn send(
    api: &Api,
    method: Method,
    uri: &str,
    auth: Option<&str>,
    body: Option<Value>,
) -> http::Response<Bytes> {
    let mut builder = Request::builder().method(method).uri(uri);
    if let Some(token) = auth {
        builder = builder.header("authorization", format!("Bearer {token}"));
    }
    if body.is_some() {
        builder = builder.header("content-type", "application/json");
    }
    let bytes = body
        .map(|v| Bytes::from(v.to_string()))
        .unwrap_or_default();
    let request = builder.body(bytes).unwrap();
    block_on(api.handle(request))
}

#[test]
fn hostless_api_dispatches_routes_auth_openapi_and_mcp_without_axum_or_tokio() {
    let api = build_api();

    // Unauthenticated -> 401 with X-Request-Id.
    let unauth = send(&api, Method::GET, "/api/auth/me", None, None);
    assert_eq!(unauth.status(), StatusCode::UNAUTHORIZED);
    assert!(unauth.headers().contains_key("x-request-id"));

    // Insufficient permission -> 403.
    let forbidden = send(
        &api,
        Method::GET,
        "/api/tenants/00000000-0000-0000-0000-000000000001",
        Some("alice:tenants.write"),
        None,
    );
    assert_eq!(forbidden.status(), StatusCode::FORBIDDEN);

    // Path + query parameter decoding.
    let fetched = send(
        &api,
        Method::GET,
        "/api/tenants/00000000-0000-0000-0000-000000000002?includeArchived=true",
        Some("alice:tenants.read"),
        None,
    );
    assert_eq!(fetched.status(), StatusCode::OK);
    let body: Value = serde_json::from_slice(fetched.body()).unwrap();
    assert_eq!(body["data"]["name"], "archived");
    assert_eq!(body["data"]["internalDebugLabel"], "alice");

    // HEAD on GET returns 200 with empty body.
    let head = send(
        &api,
        Method::HEAD,
        "/api/auth/me",
        Some("alice:"),
        None,
    );
    assert_eq!(head.status(), StatusCode::OK);
    assert!(head.body().is_empty());

    // POST JSON body validation and success.
    let created = send(
        &api,
        Method::POST,
        "/api/tenants",
        Some("alice:tenants.write"),
        Some(json!({ "name": "Acme", "slug": "acme" })),
    );
    assert_eq!(created.status(), StatusCode::OK);
    let created_body: Value = serde_json::from_slice(created.body()).unwrap();
    assert_eq!(created_body["data"]["name"], "Acme");

    let bad_input = send(
        &api,
        Method::POST,
        "/api/tenants",
        Some("alice:tenants.write"),
        Some(json!({ "name": "Acme", "slug": "acme", "extra": true })),
    );
    assert_eq!(bad_input.status(), StatusCode::BAD_REQUEST);

    // 405 Method Not Allowed with Allow header, and 404 Not Found.
    let wrong_method = send(&api, Method::DELETE, "/api/auth/me", Some("alice:"), None);
    assert_eq!(wrong_method.status(), StatusCode::METHOD_NOT_ALLOWED);
    let allow = wrong_method.headers()[ALLOW].to_str().unwrap();
    assert!(allow.contains("GET") && allow.contains("HEAD"), "allow={allow}");

    let missing = send(&api, Method::GET, "/api/does-not-exist", Some("alice:"), None);
    assert_eq!(missing.status(), StatusCode::NOT_FOUND);
    assert!(missing.headers().contains_key("x-request-id"));

    // OpenAPI document served directly.
    let openapi = send(&api, Method::GET, "/api/openapi.json", None, None);
    assert_eq!(openapi.status(), StatusCode::OK);
    let doc: Value = serde_json::from_slice(openapi.body()).unwrap();
    assert!(doc["paths"].is_object());

    // MCP endpoint tools/list works directly through DirectEndpoint.
    let mut mcp_req = Request::builder()
        .method(Method::POST)
        .uri("/api/mcp")
        .header("authorization", "Bearer alice:tenants.read")
        .header("content-type", "application/json")
        .header("accept", "application/json, text/event-stream")
        .body(Bytes::from(
            json!({
                "jsonrpc": "2.0",
                "id": 1,
                "method": "tools/list",
                "params": {}
            })
            .to_string(),
        ))
        .unwrap();
    let _ = &mut mcp_req;
    let mcp_resp = block_on(api.handle(mcp_req));
    assert_eq!(mcp_resp.status(), StatusCode::OK);
}
`
