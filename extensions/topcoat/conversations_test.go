package topcoat_test

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/registry"
)

const (
	commentsService      = "fixture-comments-api"
	commentsDB           = "fixture-comments-db"
	conversationsService = "fixture-conversations-api"
)

func commentsDBOutputs() map[string]map[string]any {
	return map[string]map[string]any{commentsDB: {
		"types": map[string]any{"rust": map[string]any{"enabled": true}, "go": map[string]any{"enabled": true}},
		"sql":   map[string]any{"dialects": []any{"sqlite", "postgres"}},
	}}
}

// TestConversationUIGeneratesForCommentsAndD157 checks the generated Topcoat
// conversation modules for standalone Comments, combined CRUD + Comments + D157
// conversations, triage held-message cards, and non-behavior Comment collections.
func TestConversationUIGeneratesForCommentsAndD157(t *testing.T) {
	// 1. Standalone behavior-only Comments API (fixture-comments-api).
	files, _ := readCrate(t, registry.DefaultNaming(), commentsService, pagesOutputs())
	if _, ok := files["pages.rs"]; !ok {
		t.Fatalf("fixture-comments-api did not emit pages.rs")
	}
	conv, ok := files["conversations.rs"]
	if !ok {
		t.Fatalf("fixture-comments-api did not emit conversations.rs")
	}
	for _, want := range []string{
		`#[page("/console/ticket/{id}/comments")]`,
		`#[page(POST "/console/ticket/{id}/comments/post")]`,
		`#[page(POST "/console/ticket/{id}/comments/edit")]`,
		`#[page(POST "/console/ticket/{id}/comments/delete")]`,
		`#[page(POST "/console/ticket/{id}/comments/react")]`,
		`#[page(POST "/console/ticket/{id}/comments/unreact")]`,
		`#[page(POST "/console/ticket/{id}/comments/mark-read")]`,
		`has_permission(principal.as_ref(), "tickets.moderate")`,
		`crate::api::behaviors::run_operation`,
	} {
		if !strings.Contains(conv, want) {
			t.Errorf("fixture-comments-api conversations.rs lacks %s", want)
		}
	}
	if lib := files["lib.rs"]; !strings.Contains(lib, "pub mod conversations;") {
		t.Errorf("fixture-comments-api lib.rs lacks pub mod conversations;")
	}

	// 2. Combined CRUD + Comments + D157 conversations (fixture-conversations-api).
	files, _ = readCrate(t, registry.DefaultNaming(), conversationsService, pagesOutputs())
	pages := files["pages.rs"]
	conv = files["conversations.rs"]
	for _, want := range []string{
		`use crate::conversations;`,
		`conversations::tickets_comments_section(ticket_id: ticket_id.clone())`,
		`conversations::conversations_messages_timeline(rows: rows, choices: choices)`,
		`class="ss-form ss-conversation-compose"`,
	} {
		if !strings.Contains(pages, want) {
			t.Errorf("fixture-conversations-api pages.rs lacks %s", want)
		}
	}
	for _, want := range []string{
		`pub async fn tickets_comments_section(cx: &Cx, ticket_id: String)`,
		`#[page("/console/tickets/{ticket_id}/comments")]`,
		`#[page(POST "/console/tickets/{ticket_id}/comments/post")]`,
		`pub async fn conversations_messages_timeline(`,
		`ss-message-inbound`,
		`ss-message-outbound`,
		`ss-channel-badge`,
		`ss-direction-badge`,
		`crate::support::date_time_text(&ts_raw)`,
		`crate::support::format_epoch_ms(ts_ms)`,
	} {
		if !strings.Contains(conv, want) {
			t.Errorf("fixture-conversations-api conversations.rs lacks %s", want)
		}
	}

	// 3. Triage detail page receives a held-message conversation card.
	files, _ = readCrateWithDependencies(t, registry.DefaultNaming(), triageService, pagesOutputs(), triageDBOutputs())
	if !strings.Contains(files["pages.rs"], `conversations::triage_triage_card(record: record.clone())`) {
		t.Errorf("fixture-triage-api pages.rs lacks triage_triage_card call")
	}
	triageConv := files["conversations.rs"]
	for _, want := range []string{
		`pub async fn triage_triage_card(`,
		`ss-section ss-conversation ss-triage-message`,
		`ss-message-inbound`,
		`ss-direction-badge`,
		`ss-channel-badge`,
		`ss-message-attachments`,
	} {
		if !strings.Contains(triageConv, want) {
			t.Errorf("fixture-triage-api conversations.rs lacks %s", want)
		}
	}

	// 4. Non-behavior, non-D157 Comment collection (fixture-pages-api) stays untouched.
	files, _ = readCrate(t, registry.DefaultNaming(), "fixture-pages-api", pagesOutputs())
	if _, hasConv := files["conversations.rs"]; hasConv {
		t.Errorf("fixture-pages-api should not emit conversations.rs for plain Comment sub-resource")
	}
}

// TestConversationUIStandaloneCommentsServesATopcoatApp builds fixture-comments-api
// over real SQLite (fixture-comments-db), runs cargo clippy -D warnings and cargo test.
func TestConversationUIStandaloneCommentsServesATopcoatApp(t *testing.T) {
	cargoTestCrateWith(t, commentsService, standaloneCommentsAppTest, crateOptions{
		outputs:      pagesOutputs(),
		dependencies: []string{commentsDB},
		depOutputs:   commentsDBOutputs(),
		devDependencies: `serde_json = "1.0.149"
`,
	})
}

// TestConversationUICommentsAndD157ServeATopcoatApp builds fixture-conversations-api
// over real SQLite (fixture-comments-db), runs cargo clippy -D warnings and cargo test,
// exercising both Comments behavior threads (inline + dedicated pages, replies, reactions,
// edit/delete, unread/mark-read, permission hiding, moderator checks) and D157 inbound/outbound
// message timelines + inline composer.
func TestConversationUICommentsAndD157ServeATopcoatApp(t *testing.T) {
	cargoTestCrateWith(t, conversationsService, conversationsAppTest, crateOptions{
		appends:      map[string]string{"src/support.rs": conversationClockTest},
		outputs:      pagesOutputs(),
		dependencies: []string{commentsDB},
		depOutputs:   commentsDBOutputs(),
		devDependencies: `serde_json = "1.0.149"
`,
	})
}

// Exercise the same formatter that the timeline and triage cards use.
const conversationClockTest = `
#[test]
fn conversation_timestamp_is_validated_before_formatting() {
    assert_eq!(date_time_text("2024-03-01T00:30:00.123+01:00"), "29 Feb 2024, 23:30 UTC");
    assert_eq!(date_time_text("2026-12-31t23:30-01:00"), "1 Jan 2027, 00:30 UTC");
    assert_eq!(format_epoch_ms(-1).0, "1969-12-31T23:59:59Z");
    for value in [
        "2026-10-09T14:30oopsZ", "2026-10-09T14:30:61Z", "2026-10-09T14:30:1Z",
        "2026-10-09T14:30:15.Z", "2026-10-09T14:30:15.3x+02:00",
        "2026-10-09T14:30:00+24:00", "2025-02-29T14:30Z",
    ] {
        assert_eq!(date_time_text(value), value);
    }
}
`

const standaloneCommentsAppTest = `use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::Arc;

use async_trait::async_trait;
use http::request::Parts;
use schemas_fixture_comments_api_topcoat::api::behaviors::Behaviors;
use schemas_fixture_comments_api_topcoat::api::runtime::orm::sqlite::{rusqlite, Database};
use schemas_fixture_comments_api_topcoat::api::runtime::{
    ApiError, Authenticator, Principal, PrincipalKind,
};
use schemas_fixture_comments_api_topcoat::api::{types, Implementations};
use schemas_fixture_comments_api_topcoat::pages::Settings;
use schemas_fixture_comments_api_topcoat::{
    PageAuthenticator, RouterBuilderFixtureCommentsApiExt,
};
use serde_json::{json, Map};
use topcoat::context::Cx;
use topcoat::router::request::parts;
use topcoat::router::{header, to_bytes, Body, Router, RouterBuilderDiscoverExt, StatusCode};

#[path = "support/enter.rs"]
mod enter;

const SQLITE_DDL: &str = include_str!(concat!(
    env!("CARGO_MANIFEST_DIR"),
    "/../../sql/fixture-comments-db/sqlite/create.sql"
));

static NEXT_DB: AtomicU64 = AtomicU64::new(1);

struct NoRequests;

#[async_trait]
impl Authenticator for NoRequests {
    async fn authenticate(&self, _parts: &Parts) -> Result<Option<Principal>, ApiError> {
        Ok(None)
    }
}

struct Callers;

#[async_trait]
impl PageAuthenticator for Callers {
    async fn principal(&self, cx: &Cx) -> Result<Option<Principal>, ApiError> {
        let Some(who) = parts(cx).headers.get("x-caller").and_then(|v| v.to_str().ok()) else {
            return Ok(None);
        };
        Ok(Some(Principal {
            subject: who.to_owned(),
            kind: PrincipalKind::User,
            permissions: Vec::new(),
            claims: Map::new(),
            acting_for: None,
            ..Principal::default()
        }))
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
    let location = headers
        .get(header::LOCATION)
        .map(|v| v.to_str().unwrap().to_owned());
    let bytes = to_bytes(resp.into_body(), usize::MAX).await.unwrap();
    let html = String::from_utf8(bytes.to_vec()).unwrap();
    enter::check_page(uri, &headers, &html);
    (status, location, html)
}

#[tokio::test]
async fn standalone_comments_thread_renders_and_posts_over_sqlite() {
    let dir = std::env::temp_dir().join(format!(
        "ss-topcoat-standalone-comments-{}-{}",
        std::process::id(),
        NEXT_DB.fetch_add(1, Ordering::Relaxed)
    ));
    std::fs::create_dir_all(&dir).unwrap();
    let path = dir.join("comments.sqlite");
    {
        let conn = rusqlite::Connection::open(&path).unwrap();
        conn.execute_batch(SQLITE_DDL).unwrap();
        conn.execute(
            "INSERT INTO ticket (id, title, _version) VALUES (?1, ?2, 1)",
            ["11111111-1111-4111-8111-111111111111", "Fix pump"],
        )
        .unwrap();
    }
    let db = Arc::new(Database::open(&path).unwrap());

    let implementations = Implementations {
        authenticator: Arc::new(NoRequests),
        behaviors: Behaviors::new(db),
    };
    let app = Router::builder()
        .discover()
        .with(Settings::new().title("Support").sign_in("/sign-in"))
        .fixture_comments_api(implementations, Callers)
        .build();

    let ticket_id = wire_uuid("11111111-1111-4111-8111-111111111111");
    let path = format!("/console/ticket/{ticket_id}/comments");

    // Signed-out caller gets 401 with sign-in link.
    let (status, _, html) = send(&app, "GET", &path, "", "").await;
    assert_eq!(status, StatusCode::UNAUTHORIZED, "{html}");
    assert!(html.contains("/sign-in?next="), "{html}");

    // Signed-in caller sees empty thread + compose form.
    let (status, _, html) = send(&app, "GET", &path, "alice", "").await;
    assert_eq!(status, StatusCode::OK, "{html}");
    assert!(html.contains("No messages yet."), "{html}");
    assert!(html.contains(r#"class="ss-form ss-conversation-compose""#), "{html}");

    // Posting a comment redirects 303 and persists in SQLite.
    let (status, loc, html) = send(&app, "POST", &format!("{path}/post"), "alice", "body=Pump+checked").await;
    assert_eq!(status, StatusCode::SEE_OTHER, "{html}");
    assert_eq!(loc.as_deref(), Some(path.as_str()));

    let (status, _, html) = send(&app, "GET", &path, "alice", "").await;
    assert_eq!(status, StatusCode::OK, "{html}");
    assert!(html.contains("Pump checked"), "{html}");
    assert!(html.contains(r#"<span class="ss-message-author">alice</span>"#), "{html}");
}
`

const conversationsAppTest = `use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};

use async_trait::async_trait;
use http::request::Parts;
use schemas_fixture_conversations_api_topcoat::api::behaviors::Behaviors;
use schemas_fixture_conversations_api_topcoat::api::runtime::orm::{
    self,
    sqlite::{rusqlite, Database},
};
use schemas_fixture_conversations_api_topcoat::api::runtime::{
    ActingFor, ApiError, Authenticator, Principal, PrincipalKind, RequestContext,
};
use schemas_fixture_conversations_api_topcoat::api::{
    types, ConversationsImplementation, ConversationsGetConversationArgs,
    ConversationsListConversationMessagesArgs, ConversationsSendConversationMessageArgs,
    Implementations, TicketsGetTicketArgs, TicketsImplementation,
};
use schemas_fixture_conversations_api_topcoat::pages::Settings;
use schemas_fixture_conversations_api_topcoat::{
    PageAuthenticator, RouterBuilderFixtureConversationsApiExt,
};
use serde_json::{json, Map};
use topcoat::context::Cx;
use topcoat::router::request::parts;
use topcoat::router::{header, to_bytes, Body, Router, RouterBuilderDiscoverExt, StatusCode};

#[path = "support/enter.rs"]
mod enter;

const SQLITE_DDL: &str = include_str!(concat!(
    env!("CARGO_MANIFEST_DIR"),
    "/../../sql/fixture-comments-db/sqlite/create.sql"
));

static NEXT_DB: AtomicU64 = AtomicU64::new(1);

fn uuid(hyphenated: &str) -> types::IdentityUUID {
    serde_json::from_value(json!(hyphenated)).unwrap()
}

fn wire(hyphenated: &str) -> String {
    serde_json::to_value(uuid(hyphenated))
        .unwrap()
        .as_str()
        .unwrap()
        .to_owned()
}

fn dt(iso: &str) -> types::TemporalDateTime {
    serde_json::from_value(json!(iso)).unwrap()
}

struct NoRequests;

#[async_trait]
impl Authenticator for NoRequests {
    async fn authenticate(&self, _parts: &Parts) -> Result<Option<Principal>, ApiError> {
        Ok(None)
    }
}

struct Callers;

#[async_trait]
impl PageAuthenticator for Callers {
    async fn principal(&self, cx: &Cx) -> Result<Option<Principal>, ApiError> {
        let Some(who) = parts(cx).headers.get("x-caller").and_then(|v| v.to_str().ok()) else {
            return Ok(None);
        };
        let (subject, permissions, acting_for) = match who {
            "alice" => (
                "alice",
                vec![
                    "tickets.read".to_owned(),
                    "tickets.comments".to_owned(),
                    "conversations.read".to_owned(),
                    "messages.send".to_owned(),
                ],
                None,
            ),
            "alice_sms" => (
                "alice",
                vec!["tickets.read".to_owned(), "tickets.comments".to_owned()],
                Some(ActingFor {
                    subject: "customer-42".to_owned(),
                    kind: Some(PrincipalKind::User),
                }),
            ),
            "bob" => (
                "bob",
                vec![
                    "tickets.read".to_owned(),
                    "tickets.comments".to_owned(),
                    "conversations.read".to_owned(),
                ],
                None,
            ),
            "mod" => (
                "mod",
                vec![
                    "tickets.read".to_owned(),
                    "tickets.comments".to_owned(),
                    "tickets.moderate".to_owned(),
                ],
                None,
            ),
            "viewer" => (
                "viewer",
                vec!["tickets.read".to_owned(), "conversations.read".to_owned()],
                None,
            ),
            _ => return Ok(None),
        };
        Ok(Some(Principal {
            subject: subject.to_owned(),
            kind: PrincipalKind::User,
            permissions,
            claims: Map::new(),
            acting_for,
            ..Principal::default()
        }))
    }
}

struct TicketsSvc(Vec<types::TicketView>);

#[async_trait]
impl TicketsImplementation for TicketsSvc {
    async fn list_tickets(&self, _ctx: RequestContext) -> Result<Vec<types::TicketView>, ApiError> {
        Ok(self.0.clone())
    }

    async fn get_ticket(
        &self,
        _ctx: RequestContext,
        args: TicketsGetTicketArgs,
    ) -> Result<types::TicketView, ApiError> {
        self.0
            .iter()
            .find(|t| t.id == args.id)
            .cloned()
            .ok_or_else(|| ApiError::not_found("Ticket not found"))
    }
}

struct ConversationsSvc {
    conversations: Vec<types::ConversationView>,
    messages: Mutex<Vec<types::ConversationMessageView>>,
}

#[async_trait]
impl ConversationsImplementation for ConversationsSvc {
    async fn list_conversations(
        &self,
        _ctx: RequestContext,
    ) -> Result<Vec<types::ConversationView>, ApiError> {
        Ok(self.conversations.clone())
    }

    async fn get_conversation(
        &self,
        _ctx: RequestContext,
        args: ConversationsGetConversationArgs,
    ) -> Result<types::ConversationView, ApiError> {
        self.conversations
            .iter()
            .find(|c| c.id == args.id)
            .cloned()
            .ok_or_else(|| ApiError::not_found("Conversation not found"))
    }

    async fn list_conversation_messages(
        &self,
        _ctx: RequestContext,
        _args: ConversationsListConversationMessagesArgs,
    ) -> Result<Vec<types::ConversationMessageView>, ApiError> {
        Ok(self.messages.lock().unwrap().clone())
    }

    async fn send_conversation_message(
        &self,
        ctx: RequestContext,
        args: ConversationsSendConversationMessageArgs,
    ) -> Result<types::ConversationMessageView, ApiError> {
        let mut msgs = self.messages.lock().unwrap();
        let next = types::ConversationMessageView {
            id: uuid("33333333-3333-4333-8333-333333333333"),
            direction: "outbound".to_owned(),
            via: args.input.via.unwrap_or_else(|| "sms".to_owned()),
            from_address: "+15550199999".to_owned(),
            author: ctx.principal.map(|p| p.subject),
            for_subject: None,
            party: Some("Fay".to_owned()),
            subject: None,
            body: args.input.body,
            at: dt("2026-10-10T12:00:00Z"),
            trust: None,
            state: Some("sent".to_owned()),
            in_reply_to: None,
            attachments: None,
        };
        msgs.push(next.clone());
        Ok(next)
    }
}

async fn send(
    router: &Router,
    method: &str,
    uri: &str,
    caller: &str,
    body: &str,
) -> (StatusCode, Option<String>, String) {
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
    let location = headers
        .get(header::LOCATION)
        .map(|v| v.to_str().unwrap().to_owned());
    let bytes = to_bytes(resp.into_body(), usize::MAX).await.unwrap();
    let html = String::from_utf8(bytes.to_vec()).unwrap();
    enter::check_page(uri, &headers, &html);
    (status, location, html)
}

async fn build_app() -> (Router, Arc<Database>, String, String) {
    let dir = std::env::temp_dir().join(format!(
        "ss-topcoat-conversations-{}-{}",
        std::process::id(),
        NEXT_DB.fetch_add(1, Ordering::Relaxed)
    ));
    std::fs::create_dir_all(&dir).unwrap();
    let ticket_uuid = "11111111-1111-4111-8111-111111111111";
    let conv_uuid = "22222222-2222-4222-8222-222222222222";

    let path = dir.join("conv.sqlite");
    {
        let conn = rusqlite::Connection::open(&path).unwrap();
        conn.execute_batch(SQLITE_DDL).unwrap();
        conn.execute(
            "INSERT INTO ticket (id, title, _version) VALUES (?1, ?2, 1)",
            [ticket_uuid, "Broken valve"],
        )
        .unwrap();
    }
    let db = Arc::new(Database::open(&path).unwrap());

    let tickets = TicketsSvc(vec![types::TicketView {
        id: uuid(ticket_uuid),
        title: "Broken valve".to_owned(),
    }]);
    let conversations = ConversationsSvc {
        conversations: vec![types::ConversationView {
            id: uuid(conv_uuid),
            title: "Fay SMS thread".to_owned(),
            channel_kind: "sms".to_owned(),
            address: "+15550100041".to_owned(),
        }],
        messages: Mutex::new(vec![
            types::ConversationMessageView {
                id: uuid("aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"),
                direction: "inbound".to_owned(),
                via: "sms".to_owned(),
                from_address: "+15550100041".to_owned(),
                author: None,
                for_subject: None,
                party: Some("Fay".to_owned()),
                subject: Some("Gate inquiry".to_owned()),
                body: "Is the gate open?".to_owned(),
                at: dt("2026-10-09T14:30:00Z"),
                trust: Some("verified".to_owned()),
                state: None,
                in_reply_to: None,
                attachments: Some(vec![types::MessageAttachmentView {
                    name: "photo.jpg".to_owned(),
                    media_type: "image/jpeg".to_owned(),
                }]),
            },
            types::ConversationMessageView {
                id: uuid("bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"),
                direction: "outbound".to_owned(),
                via: "sms".to_owned(),
                from_address: "+15550199999".to_owned(),
                author: Some("agent:desk".to_owned()),
                for_subject: Some("customer-1".to_owned()),
                party: Some("Fay".to_owned()),
                subject: None,
                body: "Yes, open until 18:00.".to_owned(),
                at: dt("2026-10-09T14:35:00Z"),
                trust: None,
                state: Some("sent".to_owned()),
                in_reply_to: Some("msg-1".to_owned()),
                attachments: None,
            },
        ]),
    };

    let implementations = Implementations {
        tickets: Arc::new(tickets),
        conversations: Arc::new(conversations),
        authenticator: Arc::new(NoRequests),
        behaviors: Behaviors::new(Arc::clone(&db)),
    };
    let app = Router::builder()
        .discover()
        .with(Settings::new().title("Desk").sign_in("/sign-in"))
        .fixture_conversations_api(implementations, Callers)
        .build();
    (app, db, wire(ticket_uuid), wire(conv_uuid))
}

#[tokio::test]
async fn comments_thread_supports_inline_section_replies_edit_react_unread_delete_and_permissions() {
    let (app, db, ticket_id, _) = build_app().await;
    let item_path = format!("/console/tickets/{ticket_id}");
    let thread_path = format!("{item_path}/comments");

    // 1. Viewer (tickets.read only, no tickets.comments) sees the ticket detail page
    // WITHOUT the conversation section or compose form, and gets 403 on thread routes.
    let (status, _, html) = send(&app, "GET", &item_path, "viewer", "").await;
    assert_eq!(status, StatusCode::OK, "{html}");
    assert!(html.contains("Broken valve"), "{html}");
    assert!(!html.contains("ss-conversation"), "viewer should not see conversation: {html}");
    assert!(!html.contains("ss-conversation-compose"), "{html}");

    let (status, _, _) = send(&app, "GET", &thread_path, "viewer", "").await;
    assert_eq!(status, StatusCode::FORBIDDEN);
    let (status, _, _) = send(&app, "POST", &format!("{thread_path}/post"), "viewer", "body=Nope").await;
    assert_eq!(status, StatusCode::FORBIDDEN);

    // 2. Alice posts a top-level comment from the ticket detail page (return_to = item_path).
    let (status, _, html) = send(&app, "GET", &item_path, "alice", "").await;
    assert_eq!(status, StatusCode::OK, "{html}");
    assert!(html.contains(r#"class="ss-section ss-conversation""#), "{html}");
    assert!(html.contains(r#"class="ss-form ss-conversation-compose""#), "{html}");

    let (status, loc, html) = send(
        &app,
        "POST",
        &format!("{thread_path}/post"),
        "alice",
        &format!("body=Valve+inspected&return_to={item_path}"),
    )
    .await;
    assert_eq!(status, StatusCode::SEE_OTHER, "{html}");
    assert_eq!(loc.as_deref(), Some(item_path.as_str()));

    // 3. Alice posts a second message acting for customer-42, and we record its channel (via = "sms").
    let (status, _, html) = send(
        &app,
        "POST",
        &format!("{thread_path}/post"),
        "alice_sms",
        "body=Customer+confirmed",
    )
    .await;
    assert_eq!(status, StatusCode::SEE_OTHER, "{html}");
    db.write_async(|conn| {
        let updated = conn
            .execute(
                "UPDATE ticket_comments_messages SET via = 'sms' WHERE body = 'Customer confirmed'",
                [],
            )
            .unwrap();
        assert_eq!(updated, 1);
        Ok::<(), orm::Error>(())
    })
    .await
    .unwrap();

    // 4. Bob sees both messages as unread, sees Reply and React, but NOT Edit or Delete on alice's messages.
    let (status, _, html) = send(&app, "GET", &thread_path, "bob", "").await;
    assert_eq!(status, StatusCode::OK, "{html}");
    assert!(html.contains("Valve inspected"), "{html}");
    assert!(html.contains("Customer confirmed"), "{html}");
    assert!(html.contains(r#"data-channel="sms""#), "missing via badge: {html}");
    assert!(html.contains("for customer-42"), "missing for badge: {html}");
    assert!(html.contains("ss-message-unread"), "missing unread indicator: {html}");
    assert!(html.contains("ss-conversation-reply"), "{html}");
    assert!(html.contains("ss-conversation-react"), "{html}");
    assert!(!html.contains("ss-conversation-edit"), "non-author non-moderator should not see edit: {html}");
    assert!(!html.contains("ss-conversation-delete"), "non-author non-moderator should not see delete: {html}");

    // 5. Bob replies to message #1 using parent_id + quotes, reacts with +1, and marks read.
    let (status, _, html) = send(
        &app,
        "POST",
        &format!("{thread_path}/post"),
        "bob",
        "body=Will+replace+seal&parent_id=1&quotes=1",
    )
    .await;
    assert_eq!(status, StatusCode::SEE_OTHER, "{html}");

    let (status, _, html) = send(
        &app,
        "POST",
        &format!("{thread_path}/react"),
        "bob",
        "message=1&emoji=%2B1",
    )
    .await;
    assert_eq!(status, StatusCode::SEE_OTHER, "{html}");

    let (status, _, html) = send(
        &app,
        "POST",
        &format!("{thread_path}/mark-read"),
        "bob",
        "up_to=99",
    )
    .await;
    assert_eq!(status, StatusCode::SEE_OTHER, "{html}");

    let (status, _, html) = send(&app, "GET", &thread_path, "bob", "").await;
    assert_eq!(status, StatusCode::OK, "{html}");
    assert!(html.contains(r#"<ol class="ss-message-replies">"#), "missing nested reply list: {html}");
    assert!(html.contains("Will replace seal"), "{html}");
    assert!(html.contains("In reply to message #1"), "missing quote context: {html}");
    assert!(html.contains(r#"data-emoji="+1""#), "missing reaction: {html}");
    assert!(html.contains(r#"data-mine="true""#), "missing mine flag: {html}");
    assert!(!html.contains("ss-message-unread"), "mark-read did not clear unread: {html}");

    // 6. Moderator (tickets.moderate) sees Edit and Delete on alice's message, edits #1, deletes #2.
    let (status, _, html) = send(&app, "GET", &thread_path, "mod", "").await;
    assert_eq!(status, StatusCode::OK, "{html}");
    assert!(html.contains("ss-conversation-edit"), "moderator should see edit: {html}");
    assert!(html.contains("ss-conversation-delete"), "moderator should see delete: {html}");

    let (status, _, html) = send(
        &app,
        "POST",
        &format!("{thread_path}/edit"),
        "mod",
        "message=1&body=Valve+inspected+and+tagged",
    )
    .await;
    assert_eq!(status, StatusCode::SEE_OTHER, "{html}");

    let (status, _, html) = send(
        &app,
        "POST",
        &format!("{thread_path}/delete"),
        "mod",
        "message=2",
    )
    .await;
    assert_eq!(status, StatusCode::SEE_OTHER, "{html}");

    // 7. Verify edited indicator and soft-deleted placeholder on the ticket detail page!
    let (status, _, html) = send(&app, "GET", &item_path, "alice", "").await;
    assert_eq!(status, StatusCode::OK, "{html}");
    assert!(html.contains("Valve inspected and tagged"), "{html}");
    assert!(html.contains(r#"<span class="ss-message-edited">(edited)</span>"#), "{html}");
    assert!(html.contains("ss-message-deleted"), "{html}");
    assert!(html.contains("Message deleted."), "{html}");
}

#[tokio::test]
async fn d157_conversation_timeline_renders_inbound_outbound_badges_and_inline_composer() {
    let (app, _db, _, conv_id) = build_app().await;
    let conv_path = format!("/console/conversations/{conv_id}");
    let msgs_path = format!("{conv_path}/messages");

    // 1. Alice (conversations.read + messages.send) sees inbound/outbound timeline + inline compose form.
    let (status, _, html) = send(&app, "GET", &msgs_path, "alice", "").await;
    assert_eq!(status, StatusCode::OK, "{html}");
    for want in [
        r#"class="ss-conversation" data-kind="messages""#,
        r#"class="ss-timeline ss-messages""#,
        r#"class="ss-message ss-message-inbound" data-direction="inbound""#,
        r#"class="ss-message ss-message-outbound" data-direction="outbound""#,
        r#"class="ss-channel-badge" data-channel="sms""#,
        r#"class="ss-trust-badge" data-trust="verified""#,
        r#"<span class="ss-party-badge">Fay</span>"#,
        r#"<span class="ss-for-badge">for customer-1</span>"#,
        r#"class="ss-status-badge" data-state="sent""#,
        "Gate inquiry",
        "Is the gate open?",
        "photo.jpg (image/jpeg)",
        "Yes, open until 18:00.",
        "In reply to msg-1",
        r#"class="ss-form ss-conversation-compose""#,
    ] {
        assert!(html.contains(want), "D157 timeline lacks {want}:\n{html}");
    }

    // Also embedded on /console/conversations/{id} detail page.
    let (status, _, html) = send(&app, "GET", &conv_path, "alice", "").await;
    assert_eq!(status, StatusCode::OK, "{html}");
    assert!(html.contains("ss-message-inbound"), "{html}");
    assert!(html.contains("ss-message-outbound"), "{html}");
    assert!(html.contains("ss-conversation-compose"), "{html}");

    // 2. Viewer (conversations.read only, NO messages.send) sees timeline WITHOUT inline compose form.
    let (status, _, html) = send(&app, "GET", &msgs_path, "viewer", "").await;
    assert_eq!(status, StatusCode::OK, "{html}");
    assert!(html.contains("Is the gate open?"), "{html}");
    assert!(!html.contains("ss-conversation-compose"), "viewer lacks messages.send: {html}");

    // 3. Alice sends a new outbound reply through the inline composer (POST .../messages/new).
    let (status, loc, html) = send(
        &app,
        "POST",
        &format!("{msgs_path}/new"),
        "alice",
        "body=See+you+soon!&via=sms",
    )
    .await;
    assert_eq!(status, StatusCode::SEE_OTHER, "{html}");
    assert_eq!(loc.as_deref(), Some(msgs_path.as_str()));

    let (status, _, html) = send(&app, "GET", &msgs_path, "alice", "").await;
    assert_eq!(status, StatusCode::OK, "{html}");
    assert!(html.contains("See you soon!"), "{html}");
}
`
