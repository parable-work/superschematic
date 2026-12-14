package topcoat_test

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/registry"
)

// panelsService is the extension's own fixture whose item is a row of a
// table with three behaviors (#587): Stock, whose fields, movements and
// writes its panel shows, Rollups, whose view it reads, and Workflow on
// status, whose transition it runs.
const (
	panelsService = "fixture-panels-api"
	panelsDB      = "fixture-panels-db"
)

func panelsDBOutputs() map[string]map[string]any {
	return map[string]map[string]any{panelsDB: {
		"types": map[string]any{"rust": map[string]any{"enabled": true}, "go": map[string]any{"enabled": true}},
		"sql":   map[string]any{"dialects": []any{"sqlite", "postgres"}},
	}}
}

// TestBehaviorPanelsAreWritten checks the item's page of fixture-panels-api:
// a panel per use of the table's behaviors, each with the fields the use
// owns, its views and a form per operation that writes, and a page per
// form; the item's own fields apart from the panels'; and a read that asks
// for arguments left out, with why.
func TestBehaviorPanelsAreWritten(t *testing.T) {
	files, log := readCrate(t, registry.DefaultNaming(), panelsService, pagesOutputs())
	pages, views := files["pages.rs"], files["views.rs"]
	for _, want := range []string{
		`<section class="ss-section ss-panel" data-behavior="Stock" data-use="Stock">`,
		`<section class="ss-section ss-panel" data-behavior="Rollups" data-use="Rollups">`,
		`<section class="ss-section ss-panel" data-behavior="Workflow" data-use="status">`,
		`item_own_detail(record: record.clone(), choices: choices.clone())`,
		`item_stock_fields(record: record, choices: choices.clone())`,
		`crate::api::behaviors::run_view(&crate::setup(cx)?.implementations.behaviors, &ctx, "Item", key, "Rollups").await`,
		`"listStockMovements",`,
		`#[page(POST "/console/items/{item_id}/stock/receive-stock")]`,
		`#[page(POST "/console/items/{item_id}/status/transition")]`,
		`items_item(item_id: item_id, panel_stock_receive_stock: Some((form, sent.errors)))`,
		`action=(format!("{href}/stock/receive-stock")) class="ss-action" data-operation="receiveStock"`,
	} {
		if !strings.Contains(pages, want) {
			t.Errorf("pages.rs lacks %s", want)
		}
	}
	if strings.Contains(pages, "checkHold") {
		t.Errorf("pages.rs reads checkHold, which asks for arguments")
	}
	for _, want := range []string{
		`pub async fn item_own_detail(`,
		`pub async fn item_stock_fields(`,
		`pub async fn item_status_fields(`,
		`data-use="Stock"`,
	} {
		if !strings.Contains(views, want) {
			t.Errorf("views.rs lacks %s", want)
		}
	}
	// The own part holds the table's fields, and Stock's part its own.
	own := views[strings.Index(views, "pub async fn item_own_detail("):strings.Index(views, "pub async fn item_stock_fields(")]
	if !strings.Contains(own, `data-field="title"`) || strings.Contains(own, `data-field="stockOnHand"`) || strings.Contains(own, `data-field="status"`) {
		t.Errorf("item_own_detail shows the wrong fields:\n%s", own)
	}
	if !strings.Contains(log, "no panel view for item-behaviors.stockCheckHold: it asks for arguments") {
		t.Errorf("the build log does not say why checkHold has no view:\n%s", log)
	}
}

// TestBehaviorPanelsServeATopcoatApp builds fixture-panels-api over
// fixture-panels-db's SQLite DDL, runs cargo clippy with warnings denied
// and cargo test: the item's page shows its panels, a panel's form posts
// through the behaviors' core and the page reads the panel again, a
// refusal renders the form again or on its own.
func TestBehaviorPanelsServeATopcoatApp(t *testing.T) {
	cargoTestCrateWith(t, panelsService, panelsAppTest, crateOptions{
		outputs:      pagesOutputs(),
		dependencies: []string{panelsDB},
		depOutputs:   panelsDBOutputs(),
		devDependencies: `serde_json = "1.0.149"
`,
	})
}

const panelsAppTest = `use std::path::PathBuf;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;

use async_trait::async_trait;
use http::request::Parts;
use schemas_fixture_panels_api_topcoat::api::behaviors::Behaviors;
use schemas_fixture_panels_api_topcoat::api::runtime::orm::sqlite::{rusqlite, Database};
use schemas_fixture_panels_api_topcoat::api::runtime::{
    ApiError, Authenticator, Principal, PrincipalKind, RequestContext,
};
use schemas_fixture_panels_api_topcoat::api::{
    types, Implementations, ItemsGetItemArgs, ItemsImplementation,
};
use schemas_fixture_panels_api_topcoat::pages::Settings;
use schemas_fixture_panels_api_topcoat::{PageAuthenticator, RouterBuilderFixturePanelsApiExt};
use serde_json::{json, Map};
use topcoat::context::Cx;
use topcoat::router::request::parts;
use topcoat::router::{header, to_bytes, Body, Router, RouterBuilderDiscoverExt, StatusCode};

#[path = "support/enter.rs"]
mod enter;

const SQLITE_DDL: &str = include_str!(concat!(
    env!("CARGO_MANIFEST_DIR"),
    "/../../sql/fixture-panels-db/sqlite/create.sql"
));

const ITEM: &str = "11111111-1111-4111-8111-111111111111";

static NEXT_DB: AtomicU64 = AtomicU64::new(1);

struct NoRequests;

#[async_trait]
impl Authenticator for NoRequests {
    async fn authenticate(&self, _parts: &Parts) -> Result<Option<Principal>, ApiError> {
        Ok(None)
    }
}

/// alice reads items and adjusts stock; viewer only reads them.
struct Callers;

#[async_trait]
impl PageAuthenticator for Callers {
    async fn principal(&self, cx: &Cx) -> Result<Option<Principal>, ApiError> {
        let Some(who) = parts(cx).headers.get("x-caller").and_then(|v| v.to_str().ok()) else {
            return Ok(None);
        };
        let permissions = match who {
            "alice" => vec!["items.read".to_owned(), "stock.adjust".to_owned()],
            "viewer" => vec!["items.read".to_owned()],
            _ => return Ok(None),
        };
        Ok(Some(Principal {
            subject: who.to_owned(),
            kind: PrincipalKind::User,
            permissions,
            claims: Map::new(),
            acting_for: None,
            grants: None,
            teams: None,
            credential: None,
            assurance: None,
        }))
    }
}

/// The service's items, read from the database the behaviors write, so
/// the item's page shows what a panel's form changed.
struct Items(PathBuf);

impl Items {
    fn read(&self) -> Vec<types::Item> {
        let conn = rusqlite::Connection::open(&self.0).unwrap();
        let mut statement = conn
            .prepare("SELECT id, title, stock_on_hand, stock_held, stock_low, status, _version FROM item ORDER BY id")
            .unwrap();
        statement
            .query_map([], |row| {
                let item = json!({
                    "id": row.get::<_, String>(0)?,
                    "title": row.get::<_, String>(1)?,
                    "stockOnHand": row.get::<_, Option<i64>>(2)?,
                    "stockHeld": row.get::<_, Option<i64>>(3)?,
                    "stockLow": row.get::<_, Option<bool>>(4)?,
                    "status": row.get::<_, String>(5)?,
                    "_version": row.get::<_, i64>(6)?,
                });
                Ok(serde_json::from_value(item).unwrap())
            })
            .unwrap()
            .map(Result::unwrap)
            .collect()
    }
}

#[async_trait]
impl ItemsImplementation for Items {
    async fn list_items(&self, _ctx: RequestContext) -> Result<Vec<types::Item>, ApiError> {
        Ok(self.read())
    }

    async fn get_item(&self, _ctx: RequestContext, args: ItemsGetItemArgs) -> Result<types::Item, ApiError> {
        self.read()
            .into_iter()
            .find(|item| item.id.as_ref() == Some(&args.id))
            .ok_or_else(|| ApiError::not_found("Item not found"))
    }
}

fn wire_uuid(hyphenated: &str) -> String {
    let id: types::IdentityUUID = serde_json::from_value(json!(hyphenated)).unwrap();
    serde_json::to_value(id).unwrap().as_str().unwrap().to_owned()
}

async fn send(router: &Router, method: &str, uri: &str, caller: &str, body: &str) -> (StatusCode, Option<String>, String) {
    let mut req = http::Request::builder().method(method).uri(uri);
    if !caller.is_empty() {
        req = req.header("x-caller", caller);
    }
    if method == "POST" {
        req = req.header(header::CONTENT_TYPE, "application/x-www-form-urlencoded");
    }
    let resp = router.handle(req.body(Body::from(body.to_owned())).unwrap()).await;
    let status = resp.status();
    let headers = resp.headers().clone();
    let location = headers.get(header::LOCATION).map(|v| v.to_str().unwrap().to_owned());
    let bytes = to_bytes(resp.into_body(), usize::MAX).await.unwrap();
    let html = String::from_utf8(bytes.to_vec()).unwrap();
    enter::check_page(uri, &headers, &html);
    (status, location, html)
}

/// The part of the page inside the panel of the use, from its section's
/// start to its end.
fn panel<'a>(html: &'a str, use_id: &str) -> &'a str {
    let start = html
        .find(&format!(r#"data-use="{use_id}">"#))
        .unwrap_or_else(|| panic!("no {use_id} panel in {html}"));
    let end = html[start..].find("</section>").map_or(html.len(), |end| start + end);
    &html[start..end]
}

#[tokio::test]
async fn panels_show_and_run_a_tables_behaviors_over_sqlite() {
    let dir = std::env::temp_dir().join(format!(
        "ss-topcoat-panels-{}-{}",
        std::process::id(),
        NEXT_DB.fetch_add(1, Ordering::Relaxed)
    ));
    std::fs::create_dir_all(&dir).unwrap();
    let path = dir.join("panels.sqlite");
    {
        let conn = rusqlite::Connection::open(&path).unwrap();
        conn.execute_batch(SQLITE_DDL).unwrap();
        conn.execute(
            "INSERT INTO item (id, title, stock_on_hand, stock_held, stock_low, status, _version) VALUES (?1, 'Pump', 0, 0, 0, 'draft', 1)",
            [ITEM],
        )
        .unwrap();
        for (id, body) in [
            ("22222222-2222-4222-8222-222222222222", "Check the seals"),
            ("33333333-3333-4333-8333-333333333333", "Order a spare"),
        ] {
            conn.execute(
                "INSERT INTO note (id, item_id, body, status, _version) VALUES (?1, ?2, ?3, 'open', 1)",
                [id, ITEM, body],
            )
            .unwrap();
        }
    }
    let db = Arc::new(Database::open(&path).unwrap());
    let implementations = Implementations {
        items: Arc::new(Items(path.clone())),
        authenticator: Arc::new(NoRequests),
        behaviors: Behaviors::new(db),
    };
    let app = Router::builder()
        .discover()
        .with(Settings::new().title("Stockroom").sign_in("/sign-in"))
        .fixture_panels_api(implementations, Callers)
        .build();

    let item = format!("/console/items/{}", wire_uuid(ITEM));

    // A caller who is not signed in is refused the item's page.
    let (status, _, html) = send(&app, "GET", &item, "", "").await;
    assert_eq!(status, StatusCode::UNAUTHORIZED, "{html}");

    // The item's page: its own fields, then a panel per use, each with the
    // fields the use owns, its views and a form per operation that writes.
    let (status, _, html) = send(&app, "GET", &item, "alice", "").await;
    assert_eq!(status, StatusCode::OK, "{html}");
    let own = &html[..html.find("ss-panel").unwrap()];
    assert!(own.contains(r#"data-field="title""#), "{own}");
    assert!(!own.contains(r#"data-field="stockOnHand""#), "{own}");
    let stock = panel(&html, "Stock");
    assert!(stock.contains(r#"<h2>Stock</h2>"#), "{stock}");
    assert!(stock.contains(r#"data-field="stockOnHand""#), "{stock}");
    assert!(stock.contains(r#"data-operation="listStockMovements""#), "{stock}");
    assert!(stock.contains(r#"data-operation="receiveStock""#), "{stock}");
    assert!(stock.contains(r#"data-operation="countStock""#), "{stock}");
    let rollups = panel(&html, "Rollups");
    assert!(rollups.contains(r#"data-operation="view""#), "{rollups}");
    assert!(rollups.contains(r#"data-field="notes""#), "{rollups}");
    assert!(rollups.contains(">2<"), "{rollups}");
    let status_panel = panel(&html, "status");
    assert!(status_panel.contains(r#"data-field="status""#), "{status_panel}");
    assert!(status_panel.contains(r#"data-operation="transition""#), "{status_panel}");

    // Receiving stock runs the behavior and goes back to the item's page,
    // which reads the panel again: the count and the movement.
    let receive = format!("{item}/stock/receive-stock");
    let (status, location, html) = send(&app, "POST", &receive, "alice", "quantity=5&reason=Delivery").await;
    assert_eq!(status, StatusCode::SEE_OTHER, "{html}");
    assert_eq!(location.as_deref(), Some(item.as_str()));
    let (_, _, html) = send(&app, "GET", &item, "alice", "").await;
    let stock = panel(&html, "Stock");
    assert!(stock.contains(r#"<div data-field="stockOnHand"><dt>Stock on hand</dt><dd>5</dd></div>"#), "{stock}");
    assert!(stock.contains("Delivery"), "{stock}");

    // A form its parse refuses renders the item's page again, 422, the
    // form as sent with its error.
    let (status, _, html) = send(&app, "POST", &receive, "alice", "quantity=&reason=Late").await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{html}");
    let stock = panel(&html, "Stock");
    assert!(stock.contains("Late"), "{stock}");
    assert!(stock.contains(r#"aria-invalid="true""#), "{stock}");

    // The core refuses a caller without the use's permission, which the
    // page renders on its own.
    let (status, _, html) = send(&app, "POST", &receive, "viewer", "quantity=1&reason=Found").await;
    assert_eq!(status, StatusCode::FORBIDDEN, "{html}");
    assert!(html.contains("ss-refusal"), "{html}");

    // A transition moves the status, which its panel shows.
    let (status, _, html) = send(&app, "POST", &format!("{item}/status/transition"), "alice", "to=live").await;
    assert_eq!(status, StatusCode::SEE_OTHER, "{html}");
    let (_, _, html) = send(&app, "GET", &item, "alice", "").await;
    let status_panel = panel(&html, "status");
    assert!(status_panel.contains(">live<") || status_panel.contains(">Live<"), "{status_panel}");
}
`
