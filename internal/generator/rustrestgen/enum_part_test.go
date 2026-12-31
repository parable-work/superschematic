package rustrestgen

import (
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/checktest"
	"github.com/parable-work/superschematic/loader"
)

// TestRustRouterHoldsValuesToAPartOfAnEnum serves fixture-enum-part-api's
// Rust router and sends it checktest.PartRequests, which the Go and
// TypeScript routers answer alike.
func TestRustRouterHoldsValuesToAPartOfAnEnum(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, checktest.PartFixture))
	if err != nil {
		t.Fatal(err)
	}
	answers := checktest.SetPartRequests(t)
	cargoTestAPICrate(t, checktest.PartFixture, schema, "enum_part", enumPartRouterTest)
	checktest.CheckPartAnswers(t, answers)
}

// enumPartRouterTest is tests/enum_part.rs of the generated API crate.
const enumPartRouterTest = `use std::sync::Arc;

use API_CRATE::{
    build_router, types, Implementations, NoticesAddNoticeArgs, NoticesByChannelArgs, NoticesImplementation,
    NoticesLastArgs, NoticesTellArgs,
};
use RUNTIME_CRATE::{ApiError, RequestContext};
use async_trait::async_trait;
use axum::body::{to_bytes, Body};
use axum::http::Request;
use serde_json::{json, Value};
use tower::ServiceExt;

struct Notices;

fn view(channel: types::Channel) -> Result<types::NoticeView, ApiError> {
    serde_json::from_value(json!({ "channel": channel })).map_err(|err| ApiError::internal(err.to_string()))
}

#[async_trait]
impl NoticesImplementation for Notices {
    async fn add_notice(&self, _: RequestContext, args: NoticesAddNoticeArgs) -> Result<types::NoticeView, ApiError> {
        view(args.input.channel)
    }
    async fn tell(&self, _: RequestContext, args: NoticesTellArgs) -> Result<types::NoticeView, ApiError> {
        view(args.channel)
    }
    async fn by_channel(&self, _: RequestContext, args: NoticesByChannelArgs) -> Result<types::NoticeView, ApiError> {
        view(args.channel)
    }
    async fn last(&self, _: RequestContext, args: NoticesLastArgs) -> Result<types::NoticeView, ApiError> {
        view(args.channel)
    }
}

#[tokio::test]
async fn enum_part() {
    let requests: Value =
        serde_json::from_str(&std::fs::read_to_string(std::env::var("PART_REQUESTS").unwrap()).unwrap()).unwrap();
    let mut answers = Vec::new();
    for request in requests.as_array().unwrap() {
        let router = build_router(Implementations { notices: Arc::new(Notices) });
        let body = request.get("body").map_or_else(String::new, Value::to_string);
        let sent = Request::builder()
            .method(request["method"].as_str().unwrap())
            .uri(request["path"].as_str().unwrap())
            .header("content-type", "application/json")
            .body(Body::from(body))
            .unwrap();
        let response = router.oneshot(sent).await.unwrap();
        let status = response.status().as_u16();
        let bytes = to_bytes(response.into_body(), usize::MAX).await.unwrap();
        let body: Value = serde_json::from_slice(&bytes).unwrap();
        answers.push(json!({ "name": request["name"], "status": status, "body": body }));
    }
    std::fs::write(std::env::var("PART_ANSWERS").unwrap(), Value::from(answers).to_string()).unwrap();
}
`
