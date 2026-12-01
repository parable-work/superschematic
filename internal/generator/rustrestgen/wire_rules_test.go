package rustrestgen

import (
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/loader"
)

// TestRustSDKCallsTheRustServerWithWireRules serves the Rust router of
// apigen's wire-rules-api and calls it through its Rust SDK
// (wireRulesRoundtripTest). The SDK and the router read and write an
// input type and a result with the wire rules through the types crate: a
// BTreeMap of an @orderedKeys map and the None of a @writeNull field cross
// the wire and come back equal, an @omitEmpty list and map the SDK leaves
// out arrive empty, and the response's bytes hold the null, lack the empty
// list and map, and have the map's keys in order.
func TestRustSDKCallsTheRustServerWithWireRules(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join("..", "apigen", "testdata", "services", "wire-rules-api"))
	if err != nil {
		t.Fatalf("load wire-rules-api: %v", err)
	}
	cargoTestRoundtrip(t, "wire-rules-api", schema, "sdk_roundtrip", wireRulesRoundtripTest)
}

// wireRulesRoundtripTest is tests/sdk_roundtrip.rs of wire-rules-api's API
// crate.
const wireRulesRoundtripTest = `use std::collections::BTreeMap;
use std::sync::Arc;

use API_CRATE::{
    build_router, Implementations, ManifestImplementation, ManifestSealManifestArgs, ManifestStampManifestArgs,
};
use RUNTIME_CRATE::{ApiError, RequestContext};
use SDK_CRATE::{types, ClientConfig, WireRulesApiSdk};
use async_trait::async_trait;
use axum::body::{to_bytes, Body};
use axum::http::{Request, StatusCode};
use tower::ServiceExt;

fn map(entries: &[(&str, &str)]) -> BTreeMap<String, String> {
    entries.iter().map(|(key, value)| (key.to_string(), value.to_string())).collect()
}

struct Manifests;

#[async_trait]
impl ManifestImplementation for Manifests {
    async fn seal_manifest(&self, _ctx: RequestContext, args: ManifestSealManifestArgs) -> Result<types::Manifest, ApiError> {
        Ok(types::Manifest {
            label: args.input.dock,
            note: None,
            tags: None,
            names: args.input.names,
            labels: args.input.labels,
            digests: map(&[("z", "1"), ("a", "2")]),
        })
    }
    async fn stamp_manifest(&self, _ctx: RequestContext, args: ManifestStampManifestArgs) -> Result<types::Manifest, ApiError> {
        Ok(args.input)
    }
}

` + serveRouter + `
async fn sdk() -> WireRulesApiSdk {
    let base_url = serve(Implementations { manifest: Arc::new(Manifests) }).await;
    WireRulesApiSdk::new(ClientConfig::with_base_url(base_url, None, None)).unwrap()
}

#[tokio::test]
async fn an_input_and_a_result_with_the_rules_cross_the_wire() {
    let sdk = sdk().await;
    // The empty list and map the SDK leaves out arrive as empty.
    let dispatch = types::DispatchInput { dock: "d".to_string(), names: vec![], labels: BTreeMap::new() };
    assert_eq!(
        serde_json::to_string(&dispatch).unwrap(),
        "{\"dock\":\"d\"}"
    );
    let sealed = sdk.manifest.seal_manifest(dispatch, None).await.unwrap();
    assert_eq!(
        sealed,
        types::Manifest {
            label: "d".to_string(),
            note: None,
            tags: None,
            names: vec![],
            labels: BTreeMap::new(),
            digests: map(&[("a", "2"), ("z", "1")]),
        }
    );

    let dispatch = types::DispatchInput { dock: "d".to_string(), names: vec!["n".to_string()], labels: map(&[("b", "1"), ("a", "2")]) };
    let sealed = sdk.manifest.seal_manifest(dispatch, None).await.unwrap();
    assert_eq!((sealed.names, sealed.labels), (vec!["n".to_string()], map(&[("a", "2"), ("b", "1")])));

    for manifest in [
        types::Manifest { label: "m".to_string(), note: None, tags: None, names: vec![], labels: BTreeMap::new(), digests: BTreeMap::new() },
        types::Manifest {
            label: "m".to_string(),
            note: Some(String::new()),
            tags: Some(vec![]),
            names: vec!["x".to_string()],
            labels: map(&[("k", "v")]),
            digests: map(&[("d", "1")]),
        },
    ] {
        assert_eq!(sdk.manifest.stamp_manifest(manifest.clone(), None).await.unwrap(), manifest);
    }
}

#[tokio::test]
async fn the_router_writes_the_rules() {
    let router = build_router(Implementations { manifest: Arc::new(Manifests) });
    let request = Request::builder()
        .method("PUT")
        .uri("/api/manifests/stamp")
        .header("content-type", "application/json")
        .body(Body::from("{\"label\":\"m\",\"digests\":{\"z\":\"1\",\"a\":\"2\"}}"))
        .unwrap();
    let response = router.oneshot(request).await.unwrap();
    let status = response.status();
    let body = String::from_utf8(to_bytes(response.into_body(), usize::MAX).await.unwrap().to_vec()).unwrap();
    assert_eq!(status, StatusCode::OK, "{body}");
    // The router writes the result's keys in its own order, inside its
    // envelope: the nulls are there, the empty list and map are not, and
    // the map's keys are in order.
    for part in ["\"note\":null", "\"tags\":null", "\"digests\":{\"a\":\"2\",\"z\":\"1\"}"] {
        assert!(body.contains(part), "{body} does not hold {part}");
    }
    for part in ["\"names\"", "\"labels\""] {
        assert!(!body.contains(part), "{body} holds {part}");
    }
}
`
