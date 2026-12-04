package topcoat_test

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/registry"
)

const agentActivityService = "fixture-agent-activity-api"

// TestActivityFeedUIGeneratesForAgentRuns verifies that Topcoat generates
// activity.rs and mounts the semantic Activity Feed (with Polished/Raw toggle)
// on @agents("runs") detail pages while leaving unrelated fixtures untouched (#943).
func TestActivityFeedUIGeneratesForAgentRuns(t *testing.T) {
	files, _ := readCrate(t, registry.DefaultNaming(), agentActivityService, pagesOutputs())
	act, ok := files["activity.rs"]
	if !ok {
		t.Fatalf("fixture-agent-activity-api did not emit activity.rs")
	}
	for _, want := range []string{
		`pub async fn agent_runs_activity_feed(`,
		`project_run_activity`,
		`ss-activity-feed`,
		`ss-activity-view-toggle`,
		`?view=polished`,
		`?view=raw`,
		`ss-activity-detail`,
		`"update_order"`,
	} {
		if !strings.Contains(act, want) {
			t.Errorf("activity.rs lacks %s", want)
		}
	}
	if lib := files["lib.rs"]; !strings.Contains(lib, "pub mod activity;") {
		t.Errorf("lib.rs lacks pub mod activity;")
	}
	pages := files["pages.rs"]
	for _, want := range []string{
		`use crate::activity;`,
		`activity::agent_runs_activity_feed(record: record)`,
	} {
		if !strings.Contains(pages, want) {
			t.Errorf("pages.rs lacks %s", want)
		}
	}

	// Unrelated fixture (fixture-pages-api) must not emit activity.rs.
	plain, _ := readCrate(t, registry.DefaultNaming(), "fixture-pages-api", pagesOutputs())
	if _, hasAct := plain["activity.rs"]; hasAct {
		t.Errorf("fixture-pages-api should not emit activity.rs")
	}
}

// TestActivityFeedServesTopcoatAppWithPolishedAndRawToggle builds the generated
// Topcoat crate, runs cargo clippy -D warnings and cargo test, and verifies both
// Polished semantic cards and Raw transcript toggle render valid HTML (#943).
func TestActivityFeedServesTopcoatAppWithPolishedAndRawToggle(t *testing.T) {
	cargoTestCrateWith(t, agentActivityService, agentActivityAppTest, crateOptions{
		outputs: pagesOutputs(),
		devDependencies: `serde_json = "1.0.149"
`,
	})
}

const agentActivityAppTest = `use std::sync::Arc;

use async_trait::async_trait;
use schemas_fixture_agent_activity_api_topcoat::RouterBuilderFixtureAgentActivityApiExt;
use schemas_fixture_agent_activity_api_topcoat::api::runtime::{ApiError, RequestContext};
use schemas_fixture_agent_activity_api_topcoat::api::{
    AgentRunsGetAgentRunArgs, AgentRunsImplementation, Implementations, OrdersImplementation,
    OrdersUpdateOrderArgs, types,
};
use serde_json::json;
use topcoat::router::{Body, Router, RouterBuilderDiscoverExt, StatusCode, to_bytes};

#[path = "support/enter.rs"]
mod enter;

fn dt(value: &str) -> types::TemporalDateTime {
    serde_json::from_value(json!(value)).unwrap()
}

fn sample_run() -> types::AgentRunView {
    types::AgentRunView {
        id: "run-42".to_owned(),
        agent_name: "Ops Bot".to_owned(),
        status: "done".to_owned(),
        outcome: Some("done".to_owned()),
        usage_integrity: Some("exact".to_owned()),
        started_at: Some(dt("2026-12-01T10:00:00Z")),
        ended_at: Some(dt("2026-12-01T10:00:10Z")),
        transcript: Some(json!([
            {
                "at": "2026-12-01T10:00:01Z",
                "kind": "completion",
                "toolCalls": [
                    { "id": "tc_mcp", "name": "update_order", "input": { "id": "ord-7" } },
                    { "id": "tc_vfs", "name": "bash", "input": { "command": "api update_order --id ord-7" } }
                ]
            },
            {
                "at": "2026-12-01T10:00:02Z",
                "kind": "message",
                "role": "tool",
                "toolCallId": "tc_mcp",
                "content": "{\"status\":\"shipped\"}"
            },
            {
                "at": "2026-12-01T10:00:03Z",
                "kind": "message",
                "role": "tool",
                "toolCallId": "tc_vfs",
                "content": "{\"status\":\"shipped\"}"
            },
            {
                "at": "2026-12-01T10:00:04Z",
                "kind": "note",
                "content": "keepalive ping"
            }
        ])),
    }
}

struct RunsImpl;

#[async_trait]
impl AgentRunsImplementation for RunsImpl {
    async fn list_agent_runs(&self, _ctx: RequestContext) -> Result<Vec<types::AgentRunView>, ApiError> {
        Ok(vec![sample_run()])
    }

    async fn get_agent_run(
        &self,
        _ctx: RequestContext,
        args: AgentRunsGetAgentRunArgs,
    ) -> Result<types::AgentRunView, ApiError> {
        if args.id == "run-42" {
            Ok(sample_run())
        } else {
            Err(ApiError::not_found("run not found"))
        }
    }
}

#[async_trait]
impl OrdersImplementation for RunsImpl {
    async fn update_order(
        &self,
        _ctx: RequestContext,
        args: OrdersUpdateOrderArgs,
    ) -> Result<types::OrderView, ApiError> {
        Ok(types::OrderView {
            id: args.id,
            title: "Order".to_owned(),
        })
    }
}

async fn get_html(router: &Router, uri: &str) -> (StatusCode, http::HeaderMap, String) {
    let req = http::Request::builder()
        .method("GET")
        .uri(uri)
        .body(Body::empty())
        .unwrap();
    let resp = router.handle(req).await;
    let status = resp.status();
    let headers = resp.headers().clone();
    let bytes = to_bytes(resp.into_body(), 1024 * 1024).await.unwrap();
    (status, headers, String::from_utf8(bytes.to_vec()).unwrap())
}

#[tokio::test]
async fn agent_run_detail_renders_polished_activity_feed_and_raw_toggle() {
    let handler = Arc::new(RunsImpl);
    let impls = Implementations {
        agent_runs: handler.clone(),
        orders: handler,
    };
    let router = Router::builder()
        .discover()
        .fixture_agent_activity_api(impls)
        .build();

    // 1. Default Polished view
    let (status, headers, polished) = get_html(&router, "/console/agent-runs/run-42").await;
    assert_eq!(status, StatusCode::OK, "polished html: {polished}");
    enter::check_page("polished activity feed", &headers, &polished);
    let feed_start = polished.find("ss-activity-feed").expect("activity feed section present");
    let feed_polished = &polished[feed_start..];
    assert!(feed_polished.contains("data-view-mode=\"polished\""), "html: {feed_polished}");
    assert!(feed_polished.contains("data-activity-class=\"api_op\""), "html: {feed_polished}");
    assert_eq!(
        feed_polished.matches("Updated Order #ord-7 -&gt; shipped").count(),
        2,
        "both MCP and ./vfs api calls should lift into identical api_op cards: {feed_polished}"
    );
    assert!(feed_polished.contains("Usage: exact"), "html: {feed_polished}");
    assert!(feed_polished.contains("Run finished (done)"), "html: {feed_polished}");
    assert!(feed_polished.contains("href=\"?view=raw\""), "html: {feed_polished}");
    assert!(
        !feed_polished.contains("keepalive ping"),
        "suppressed noise must stay hidden in Polished mode: {feed_polished}"
    );

    // 2. Raw view (?view=raw)
    let (status_raw, raw_headers, raw_html) = get_html(&router, "/console/agent-runs/run-42?view=raw").await;
    assert_eq!(status_raw, StatusCode::OK, "raw html: {raw_html}");
    enter::check_page("raw activity feed", &raw_headers, &raw_html);
    let raw_start = raw_html.find("ss-activity-feed").expect("activity feed section present");
    let feed_raw = &raw_html[raw_start..];
    assert!(feed_raw.contains("data-view-mode=\"raw\""), "html: {feed_raw}");
    assert!(feed_raw.contains("ss-activity-raw-list"), "html: {feed_raw}");
    assert!(feed_raw.contains("keepalive ping"), "raw mode must expose full redacted transcript");
}
`
