package rustsdkgen

import (
	"path/filepath"
	"strings"
	"testing"
)

// TestSDKNamesEachOperationsRoute: a namespace's module holds two constants
// for each operation, its HTTP method and its path as the schema declares
// it, named for the operation in upper snake case. TestPoolSDKGolden checks
// those of a behavior member's operations.
func TestSDKNamesEachOperationsRoute(t *testing.T) {
	grid := nestedArraysSDKSource(t)("src", "namespaces", "grid.rs")
	for _, want := range []string{
		"/// The HTTP method of `GridNamespace::get_grid`.\npub const GET_GRID_HTTP_METHOD: &str = \"GET\";",
		"pub const GET_GRID_PATH_TEMPLATE: &str = \"/api/grids/{id}\";",
		"pub const REPLACE_LABELS_HTTP_METHOD: &str = \"PUT\";",
		"pub const REPLACE_LABELS_PATH_TEMPLATE: &str = \"/api/grids/{id}/labels\";",
		"pub const SAVE_GRID_HTTP_METHOD: &str = \"POST\";",
		"pub const SAVE_GRID_PATH_TEMPLATE: &str = \"/api/grids\";",
	} {
		if !strings.Contains(grid, want) {
			t.Errorf("src/namespaces/grid.rs lacks %q", want)
		}
	}
}

// TestSDKClientCallsText: the SDK struct builds a client that follows no
// redirect, one that shows an observer each successful JSON response and
// one that shows an observer every response's status and headers;
// the client says Content-Length: 0 for a POST, PUT or PATCH without a
// body; and an error whose body names no message gets the Go SDK's for
// its status.
func TestSDKClientCallsText(t *testing.T) {
	source := nestedArraysSDKSource(t)
	for file, wants := range map[string][]string{
		filepath.Join("src", "sdk.rs"): {
			"pub fn new_without_redirects(config: ClientConfig) -> Result<Self, SDKError> {",
			"pub fn with_json_response_observer(&self, observer: JsonResponseObserver) -> Self {",
			"pub fn with_response_observer(&self, observer: ResponseObserver) -> Self {",
		},
		filepath.Join("src", "client.rs"): {
			"pub type JsonResponseObserver = Arc<dyn Fn(&Value) + Send + Sync>;",
			"pub fn new_without_redirects(config: ClientConfig) -> Result<Self, SDKError> {\n        Self::build(config, false)",
			"reqwest::redirect::Policy::none()",
			".redirect(redirects)",
			"observer(&data);",
			"pub type ResponseObserver = Arc<dyn Fn(u16, &HeaderMap) + Send + Sync>;",
			"observer(response.status().as_u16(), response.headers());",
			`None if matches!(method, "POST" | "PUT" | "PATCH") => request.header(CONTENT_LENGTH, "0"),`,
		},
		filepath.Join("src", "errors.rs"): {
			`401 => "authentication required",`,
			`403 => "access forbidden",`,
			`429 => "rate limit exceeded",`,
			`_ => "api request failed",`,
		},
	} {
		text := source(file)
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %q", file, want)
			}
		}
	}
}

// clientCallsSDKTest is tests/client_calls.rs of the
// fixture-nested-arrays-api SDK crate, which
// TestNestedArraysSDKCrateBuildsAndRuns builds, with SDK_CRATE replaced by
// the crate's module name: an SDK made with new_without_redirects returns
// a 302 as the call's error where new follows it; a JSON response observer
// sees each successful response's data, and neither an error nor a call of
// the SDK it was made from; a response observer sees the status and the
// headers of every response, an error's and each send's among them; a POST, PUT or PATCH without a body says
// Content-Length: 0; an operation's constants name the route its method
// sends; and an error whose body names no message gets its status's.
const clientCallsSDKTest = `use std::sync::{mpsc, Arc, Mutex};

use reqwest::header::HeaderMap;
use serde_json::{json, Value};
use server::{serve, Reply, Sent};
use SDK_CRATE::namespaces::grid::{
    GET_GRID_HTTP_METHOD, GET_GRID_PATH_TEMPLATE, SAVE_GRID_HTTP_METHOD, SAVE_GRID_PATH_TEMPLATE,
};
use SDK_CRATE::runtime::path_segment;
use SDK_CRATE::types;
use SDK_CRATE::{ClientConfig, FixtureNestedArraysApiSdk, SDKError};

const GRID_ID: &str = "0b9a4e1c-6f2d-4c1a-9b7e-2d5f8a3c1e40";
const OK: Reply = (200, "", r#"{"data":"a","meta":{"requestId":"req-1"}}"#);
const MISSING: Reply = (404, "", r#"{"title":"Not Found","detail":"no such grid","code":"not_found"}"#);
const MOVED: Reply = (302, "Location: /api/elsewhere\r\n", "");

fn config(base_url: String) -> ClientConfig {
    ClientConfig::with_base_url(base_url, None, None)
}

async fn cell(sdk: &FixtureNestedArraysApiSdk) -> Result<String, SDKError> {
    let id: types::IdentityUUID = GRID_ID.parse().unwrap();
    sdk.grid.cell(id, "a".to_string(), None).await
}

/// The path grid.cell sends.
fn cell_path() -> String {
    let id: types::IdentityUUID = GRID_ID.parse().unwrap();
    format!("/api/grids/{}/cells/a", path_segment(&id))
}

fn paths(requests: &mpsc::Receiver<Sent>) -> Vec<String> {
    requests.try_iter().map(|request| request.path).collect()
}

#[tokio::test]
async fn an_sdk_without_redirects_returns_the_redirect() {
    let (base_url, requests) = serve(vec![MOVED, OK]);
    let following = FixtureNestedArraysApiSdk::new(config(base_url)).unwrap();
    assert_eq!(cell(&following).await.unwrap(), "a");
    assert_eq!(paths(&requests), [cell_path(), "/api/elsewhere".to_string()]);

    let (base_url, requests) = serve(vec![MOVED, OK]);
    let staying = FixtureNestedArraysApiSdk::new_without_redirects(config(base_url)).unwrap();
    assert_eq!(cell(&staying).await.unwrap_err().status_code(), Some(302));
    assert_eq!(paths(&requests), [cell_path()]);
}

#[tokio::test]
async fn a_json_response_observer_sees_each_successful_responses_data() {
    let (base_url, _requests) = serve(vec![OK, OK, MISSING]);
    let plain = FixtureNestedArraysApiSdk::new(config(base_url)).unwrap();
    let seen = Arc::new(Mutex::new(Vec::new()));
    let observed = plain.with_json_response_observer({
        let seen = seen.clone();
        Arc::new(move |data: &Value| seen.lock().unwrap().push(data.clone()))
    });
    assert_eq!(cell(&observed).await.unwrap(), "a");
    assert_eq!(*seen.lock().unwrap(), vec![json!("a")]);
    // Neither a call of the SDK it was made from nor an error is observed.
    assert_eq!(cell(&plain).await.unwrap(), "a");
    assert_eq!(cell(&observed).await.unwrap_err().status_code(), Some(404));
    assert_eq!(seen.lock().unwrap().len(), 1);
}

#[tokio::test]
async fn a_response_observer_sees_every_responses_status_and_headers() {
    let (base_url, _requests) = serve(vec![(429, "Retry-After: 1\r\n", "{}"), OK, MISSING, OK]);
    let plain = FixtureNestedArraysApiSdk::new(config(base_url)).unwrap();
    let seen = Arc::new(Mutex::new(Vec::new()));
    let observed = plain.with_response_observer({
        let seen = seen.clone();
        Arc::new(move |status: u16, headers: &HeaderMap| {
            let retry_after = headers.get("retry-after").and_then(|value| value.to_str().ok());
            seen.lock().unwrap().push((status, retry_after.map(str::to_string)));
        })
    });
    // Each send of a call that is sent again, and an error, are observed;
    // a call of the SDK it was made from is not.
    assert_eq!(cell(&observed).await.unwrap(), "a");
    assert_eq!(cell(&observed).await.unwrap_err().status_code(), Some(404));
    assert_eq!(cell(&plain).await.unwrap(), "a");
    assert_eq!(*seen.lock().unwrap(), [(429, Some("1".to_string())), (200, None), (404, None)]);
}

#[tokio::test]
async fn a_post_put_or_patch_without_a_body_says_content_length_zero() {
    let (base_url, requests) = serve(vec![OK; 5]);
    let sdk = FixtureNestedArraysApiSdk::new(config(base_url)).unwrap();
    for (method, length) in [("POST", Some("0")), ("PUT", Some("0")), ("PATCH", Some("0")), ("GET", None), ("DELETE", None)] {
        let answer: String = sdk.client().request_json(method, "/api/things", &[], None, None).await.unwrap();
        assert_eq!(answer, "a");
        let request = requests.recv().unwrap();
        assert_eq!(request.method, method);
        assert_eq!(request.header("content-length"), length, "{method}");
        assert_eq!(request.body, "", "{method}");
    }
}

#[tokio::test]
async fn an_operations_constants_name_the_route_its_method_sends() {
    assert_eq!((GET_GRID_HTTP_METHOD, GET_GRID_PATH_TEMPLATE), ("GET", "/api/grids/{id}"));
    assert_eq!((SAVE_GRID_HTTP_METHOD, SAVE_GRID_PATH_TEMPLATE), ("POST", "/api/grids"));

    let (base_url, requests) = serve(vec![MISSING, MISSING]);
    let sdk = FixtureNestedArraysApiSdk::new(config(base_url)).unwrap();
    let id: types::IdentityUUID = GRID_ID.parse().unwrap();
    sdk.grid.get_grid(id, None).await.unwrap_err();
    let path = GET_GRID_PATH_TEMPLATE.replace("{id}", &path_segment(&id));
    sdk.client()
        .request_json::<Value>(GET_GRID_HTTP_METHOD, &path, &[], None, None)
        .await
        .unwrap_err();
    let by_method = requests.recv().unwrap();
    let by_constants = requests.recv().unwrap();
    assert_eq!((by_constants.method, by_constants.path), (by_method.method, by_method.path));
}

#[test]
fn an_error_whose_body_names_no_message_gets_its_statuss() {
    for (status, body, message) in [
        (401, "", "authentication required"),
        (403, "not json", "access forbidden"),
        (429, "[]", "rate limit exceeded"),
        (500, "{}", "api request failed"),
        (403, r#"{"detail":"not yours"}"#, "not yours"),
    ] {
        let SDKError::Api { message: got, .. } = SDKError::api(status, &HeaderMap::new(), body) else {
            panic!("{status} is no API error");
        };
        assert_eq!(got, message, "{status} {body}");
    }
}
` + sdkTestServer
