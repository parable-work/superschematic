package topcoat_test

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/registry"
)

// triageService is the loader's fixture whose @triageOperations set serves
// the inbound path's triage of fixture-parties-db (#746), and triageDB its
// database, whose Rust types its types name (the party table, Contact).
const (
	triageService = "fixture-triage-api"
	triageDB      = "fixture-parties-db"
)

// triageDBOutputs are fixture-parties-db's outputs as the Topcoat crate's
// build reads them: its Rust types (and its Go types, which the Go ORM a
// DB service always writes imports) and its SQLite DDL, so the test runs
// the generated triage handlers over a real SQLite Inbound path (#746).
func triageDBOutputs() map[string]map[string]any {
	return map[string]map[string]any{triageDB: {
		"types": map[string]any{"rust": map[string]any{"enabled": true}, "go": map[string]any{"enabled": true}},
		"sql":   map[string]any{"dialects": []any{"sqlite", "postgres"}},
	}}
}

// TestTheTriageIsAConsolePage builds fixture-triage-api's crate with the
// pages on (#746): its triage operations describe a resource of their own,
// the held messages, at /console/triage, with a list filtered by channel
// that pages, an item's page with its detail and its files, and the settle
// and dismiss forms on it, the settle's party a picker of the contacts
// listContacts lists and its trust a select; the nav offers the list to a
// caller the list's guard admits, the triage permission's holder.
func TestTheTriageIsAConsolePage(t *testing.T) {
	files, log := readCrateWithDependencies(t, registry.DefaultNaming(), triageService, pagesOutputs(), triageDBOutputs())
	pages := files["pages.rs"]
	for _, want := range []string{
		`pub const RESOURCES: &[&str] = &[`,
		`let link = Link { href: "/console/triage", label: "Held messages", icon: Some("inbox") };`,
		`#[page("/console/triage")]`,
		`pub async fn triage_list_page(cx: &Cx, Form(filter): Form<TriageTriageArgsForm>)`,
		`#[page("/console/triage/{triage_id}")]`,
		`#[page(POST "/console/triage/{triage_id}/dismiss")]`,
		`#[page(POST "/console/triage/{triage_id}/settle")]`,
		`references::triage_settle_onto_args_form_choices(cx, form, choices.clone())`,
		`<button type="submit">"Settle onto a party"</button>`,
		`<button type="submit">"Dismiss"</button>`,
	} {
		if !strings.Contains(pages, want) {
			t.Errorf("fixture-triage-api's pages.rs lacks %s", want)
		}
	}
	views := files["views.rs"]
	for _, want := range []string{
		`triage_attachment_table(rows: record.attachments, choices: choices.under("attachments"))`,
		`<dt>"From"</dt>`,
		`<dt>"Received"</dt>`,
	} {
		if !strings.Contains(views, want) {
			t.Errorf("fixture-triage-api's views.rs lacks %s", want)
		}
	}
	if forms := files["forms.rs"]; !strings.Contains(forms, `"Trust the sender's address"`) || !strings.Contains(forms, `<option value="verified"`) {
		t.Errorf("fixture-triage-api's forms.rs has no trust select:\n%s", forms)
	}
	if strings.Contains(log, "no page") && strings.Contains(log, "triage") {
		t.Errorf("the build log leaves a triage operation out of the pages:\n%s", log)
	}
}

// TestTheTriagePagesServeATopcoatApp builds fixture-triage-api's crates
// with the pages on, over fixture-parties-db's Rust types and SQLite DDL,
// and runs cargo clippy, then cargo test, with triageAppTest: the generated
// triage handlers run over a real SQLite-backed Inbound instance (#746).
func TestTheTriagePagesServeATopcoatApp(t *testing.T) {
	cargoTestCrateWith(t, triageService, triageAppTest, crateOptions{
		outputs:      pagesOutputs(),
		dependencies: []string{triageDB},
		depOutputs:   triageDBOutputs(),
		devDependencies: `bytes = "1"
futures-core = "0.3"
serde_json = "1.0.149"
`,
	})
}

const triageAppTest = `use std::collections::HashMap;
use std::pin::Pin;
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex};
use std::task::{Context, Poll};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use async_trait::async_trait;
use bytes::Bytes;
use futures_core::Stream;
use http::request::Parts;
use schemas_fixture_triage_api_topcoat::api::database_types;
use schemas_fixture_triage_api_topcoat::api::runtime::access::IssueGrant;
use schemas_fixture_triage_api_topcoat::api::runtime::bucket::{
    Body, Bucket, BucketError, ListOptions, Object, Page as BucketPage, PutOptions, PutResult,
    Reader, SignedUrlOptions,
};
use schemas_fixture_triage_api_topcoat::api::runtime::orm::inbound::{Inbound, ReceivedMessage};
use schemas_fixture_triage_api_topcoat::api::runtime::orm::notify::Notifier;
use schemas_fixture_triage_api_topcoat::api::runtime::orm::sqlite::{rusqlite, Database};
use schemas_fixture_triage_api_topcoat::api::runtime::orm::store::Store;
use schemas_fixture_triage_api_topcoat::api::runtime::orm::Values;
use schemas_fixture_triage_api_topcoat::api::runtime::providers::InboundAttachment;
use schemas_fixture_triage_api_topcoat::api::runtime::queue::QueueDefinition;
use schemas_fixture_triage_api_topcoat::api::runtime::{
    ApiError, Authenticator, Principal, PrincipalKind, RequestContext,
};
use schemas_fixture_triage_api_topcoat::api::{types, ContactImplementation, Implementations};
use schemas_fixture_triage_api_topcoat::pages::Settings;
use schemas_fixture_triage_api_topcoat::{PageAuthenticator, RouterBuilderFixtureTriageApiExt};
use serde_json::{json, Value};
use topcoat::context::Cx;
use topcoat::router::request::parts;
use topcoat::router::{header, to_bytes, Body as HttpBody, Router, RouterBuilderDiscoverExt, StatusCode};

#[path = "support/enter.rs"]
mod enter;

const SQLITE_DDL: &str = include_str!(concat!(
    env!("CARGO_MANIFEST_DIR"),
    "/../../sql/fixture-parties-db/sqlite/create.sql"
));

static NEXT_DB: AtomicU64 = AtomicU64::new(1);

fn values(v: Value) -> Values {
    match v {
        Value::Object(map) => map,
        _ => Values::new(),
    }
}

fn text(row: &Values, field: &str) -> String {
    row.get(field)
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_owned()
}

fn uuid(text: &str) -> types::IdentityUUID {
    serde_json::from_value(json!(text)).unwrap()
}

fn wire(text: &str) -> String {
    serde_json::to_value(uuid(text))
        .unwrap()
        .as_str()
        .unwrap()
        .to_owned()
}

type Objects = HashMap<String, (Vec<u8>, Option<String>)>;

#[derive(Default)]
struct MemoryBucket {
    objects: Mutex<Objects>,
}

struct Once(Option<Bytes>);

impl Stream for Once {
    type Item = Result<Bytes, BucketError>;
    fn poll_next(mut self: Pin<&mut Self>, _: &mut Context<'_>) -> Poll<Option<Self::Item>> {
        Poll::Ready(self.0.take().map(Ok))
    }
}

#[async_trait]
impl Bucket for MemoryBucket {
    fn name(&self) -> &str {
        "memory/files"
    }

    async fn put(
        &self,
        name: &str,
        body: Body,
        options: PutOptions,
    ) -> Result<PutResult, BucketError> {
        let bytes = body.as_bytes().cloned().unwrap_or_default();
        let size = bytes.len() as u64;
        self.objects
            .lock()
            .unwrap()
            .insert(name.to_owned(), (bytes.to_vec(), options.content_type.clone()));
        let object = Object {
            name: name.to_owned(),
            size,
            content_type: options.content_type,
            updated: None,
        };
        Ok(PutResult {
            object,
            created: true,
        })
    }

    async fn head(&self, name: &str) -> Result<Option<Object>, BucketError> {
        Ok(self.objects.lock().unwrap().get(name).map(|(bytes, ct)| Object {
            name: name.to_owned(),
            size: bytes.len() as u64,
            content_type: ct.clone(),
            updated: None,
        }))
    }

    async fn get(&self, name: &str) -> Result<Reader, BucketError> {
        let Some((bytes, content_type)) = self.objects.lock().unwrap().get(name).cloned() else {
            return Err(BucketError::NotFound {
                bucket: "memory/files".into(),
                object: name.into(),
            });
        };
        let object = Object {
            name: name.to_owned(),
            size: bytes.len() as u64,
            content_type,
            updated: None,
        };
        Ok(Reader::new(object, Once(Some(Bytes::from(bytes)))))
    }

    async fn delete(&self, name: &str) -> Result<(), BucketError> {
        self.objects.lock().unwrap().remove(name);
        Ok(())
    }

    async fn list(&self, _options: ListOptions) -> Result<BucketPage, BucketError> {
        Ok(BucketPage::default())
    }

    async fn signed_url(&self, name: &str, options: SignedUrlOptions) -> Result<String, BucketError> {
        Ok(format!("https://files.test/{name}?method={}", options.method.as_str()))
    }
}

struct Contacts(Vec<types::ContactView>);

#[async_trait]
impl ContactImplementation for Contacts {
    async fn list_contacts(&self, _ctx: RequestContext) -> Result<Vec<types::ContactView>, ApiError> {
        Ok(self.0.clone())
    }
}

// The JSON API's callers: none, since these tests drive the pages.
struct NoRequests;

#[async_trait]
impl Authenticator for NoRequests {
    async fn authenticate(&self, _request: &Parts) -> Result<Option<Principal>, ApiError> {
        Ok(None)
    }
}

// A page's caller, by the x-caller header: the staff, who settle triage
// and read the contacts, a clerk, who reads the contacts alone, or none.
struct Callers;

#[async_trait]
impl PageAuthenticator for Callers {
    async fn principal(&self, cx: &Cx) -> Result<Option<Principal>, ApiError> {
        let caller = parts(cx)
            .headers
            .get("x-caller")
            .and_then(|value| value.to_str().ok())
            .unwrap_or_default();
        let permissions: &[&str] = match caller {
            "staff" => &["parties.triage", "contacts.read"],
            "clerk" => &["contacts.read"],
            _ => return Ok(None),
        };
        Ok(Some(Principal::new(caller, permissions.iter().copied())))
    }
}

struct Fixture {
    app: Router,
    inbound: Inbound,
    fay: String,
    dee: String,
    gate: String,
    hello: String,
    mail: String,
    dir: std::path::PathBuf,
}

impl Drop for Fixture {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.dir);
    }
}

async fn fixture() -> Fixture {
    let seq = NEXT_DB.fetch_add(1, Ordering::Relaxed);
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap()
        .as_nanos();
    let dir = std::env::temp_dir().join(format!(
        "triage-topcoat-{}-{seq}-{nanos}",
        std::process::id()
    ));
    std::fs::create_dir_all(&dir).unwrap();
    let path = dir.join("triage.sqlite");
    {
        let conn = rusqlite::Connection::open(&path).unwrap();
        conn.execute_batch(SQLITE_DDL).unwrap();
    }
    let db = Arc::new(Database::open(&path).unwrap());
    let store: Store = database_types::orm::sqlite::tables(Arc::clone(&db)).into();
    let dispatch = QueueDefinition::parse(database_types::queues::NOTICE_WORK_QUEUE).unwrap();
    let runs = QueueDefinition::parse(database_types::queues::RUN_REQUEST_QUEUE).unwrap();
    let notifier = Notifier::new(store.clone(), dispatch).unwrap();
    let bucket = Arc::new(MemoryBucket::default());
    let inbound = Inbound::new(store.clone(), notifier, runs)
        .unwrap()
        .with_bucket(bucket);

    let (fay, dee) = {
        let mut client = store.client().await.unwrap();
        let tx = client.transaction().await.unwrap();
        let def = store.definition().unwrap();
        let repos = tx.db().repositories(def).unwrap().as_system();
        repos
            .table("Role")
            .unwrap()
            .create_one(&values(json!({
                "name": "contractor",
                "permissions": ["reports.write"],
                "reaches": ["Report:job"],
            })))
            .await
            .unwrap();
        let fay = text(
            &repos
                .table("Contact")
                .unwrap()
                .create_one(&values(json!({ "name": "Fay" })))
                .await
                .unwrap(),
            "id",
        );
        let dee = text(
            &repos
                .table("Contact")
                .unwrap()
                .create_one(&values(json!({ "name": "Dee" })))
                .await
                .unwrap(),
            "id",
        );
        let job = text(
            &repos
                .table("Job")
                .unwrap()
                .create_one(&values(json!({ "title": "Fix the gate" })))
                .await
                .unwrap(),
            "id",
        );
        repos
            .issue_grant(&IssueGrant {
                holder: fay.clone(),
                holder_kind: PrincipalKind::Party,
                role: "contractor".to_owned(),
                target_type: "Job".to_owned(),
                target_id: job,
                starts_at: None,
                ends_at: None,
                ends_when: None,
            })
            .await
            .unwrap();
        drop(repos);
        tx.commit().await.unwrap();
        (fay, dee)
    };

    let base = UNIX_EPOCH + Duration::from_secs(1_795_860_000);
    let mut gate_msg = ReceivedMessage::of("sms", "+15550100041", "Gate fixed");
    gate_msg.slot = Some("SMS".to_owned());
    gate_msg.received_at = Some(base);
    gate_msg.attachments = vec![InboundAttachment {
        name: "gate.png".to_owned(),
        media_type: "image/png".to_owned(),
        bytes: vec![0x89, b'P', b'N', b'G', 0x0d, 0x0a, 0x1a, 0x0a],
    }];
    let gate = inbound.receive(gate_msg).await.unwrap().message.unwrap();

    let mut hello_msg = ReceivedMessage::of("sms", "+15550100043", "Hello?");
    hello_msg.slot = Some("SMS".to_owned());
    hello_msg.received_at = Some(base + Duration::from_secs(60));
    let hello = inbound.receive(hello_msg).await.unwrap().message.unwrap();

    let mut mail_msg = ReceivedMessage::of("email", "someone@example.test", "Who is this?");
    mail_msg.slot = Some("EMAIL".to_owned());
    mail_msg.received_at = Some(base + Duration::from_secs(120));
    let mail = inbound.receive(mail_msg).await.unwrap().message.unwrap();

    let contacts = vec![
        types::ContactView {
            id: uuid(&fay),
            name: "Fay".to_owned(),
        },
        types::ContactView {
            id: uuid(&dee),
            name: "Dee".to_owned(),
        },
    ];
    let implementations = Implementations {
        contact: Arc::new(Contacts(contacts)),
        authenticator: Arc::new(NoRequests),
        inbound: inbound.clone(),
    };
    let app = Router::builder()
        .discover()
        .with(Settings::new().title("Office").sign_in("/sign-in"))
        .fixture_triage_api(implementations, Callers)
        .build();
    Fixture {
        app,
        inbound,
        fay,
        dee,
        gate,
        hello,
        mail,
        dir,
    }
}

struct Answer {
    status: StatusCode,
    html: String,
    location: Option<String>,
}

async fn send(router: &Router, method: &str, uri: &str, caller: &str, body: &str) -> Answer {
    let mut request = http::Request::builder().method(method).uri(uri);
    if !caller.is_empty() {
        request = request.header("x-caller", caller);
    }
    if method == "POST" {
        request = request.header(header::CONTENT_TYPE, "application/x-www-form-urlencoded");
    }
    let response = router
        .handle(request.body(HttpBody::from(body.to_owned())).unwrap())
        .await;
    let (status, headers) = (response.status(), response.headers().clone());
    let location = headers
        .get(header::LOCATION)
        .map(|value| value.to_str().unwrap().to_owned());
    let bytes = to_bytes(response.into_body(), usize::MAX).await.unwrap();
    let html = String::from_utf8(bytes.to_vec()).unwrap();
    enter::check_page(uri, &headers, &html);
    Answer {
        status,
        html,
        location,
    }
}

async fn get(router: &Router, uri: &str, caller: &str) -> Answer {
    send(router, "GET", uri, caller, "").await
}

async fn post(router: &Router, uri: &str, caller: &str, body: &str) -> Answer {
    send(router, "POST", uri, caller, body).await
}

#[tokio::test]
async fn the_held_messages_are_offered_and_listed_to_the_triage_permission_alone() {
    let f = fixture().await;
    let index = get(&f.app, "/console", "staff").await;
    assert_eq!(index.status, StatusCode::OK, "{}", index.html);
    assert!(
        index.html.contains(r#"<a href="/console/triage"><span class="ss-icon" data-icon="inbox" aria-hidden="true"></span>Held messages</a>"#),
        "{}",
        index.html
    );

    let list = get(&f.app, "/console/triage", "staff").await;
    assert_eq!(list.status, StatusCode::OK, "{}", list.html);
    assert!(list.html.contains("<h1>Held messages</h1>"), "{}", list.html);
    for (id, from) in [
        (&f.mail, "someone@example.test"),
        (&f.hello, "+15550100043"),
        (&f.gate, "+15550100041"),
    ] {
        let link = format!(r#"<a href="/console/triage/{}">{from}</a>"#, wire(id));
        assert!(list.html.contains(&link), "the list lacks {link}: {}", list.html);
    }
    // The filter is the channel.
    assert!(list.html.contains(r#"name="channel""#), "{}", list.html);

    // A clerk is offered no list, and is refused it and a message's page.
    let index = get(&f.app, "/console", "clerk").await;
    assert!(!index.html.contains("/console/triage"), "a clerk is offered the triage: {}", index.html);
    let refused = get(&f.app, "/console/triage", "clerk").await;
    assert_eq!(refused.status, StatusCode::FORBIDDEN, "{}", refused.html);
    assert!(!refused.html.contains("Gate fixed"), "{}", refused.html);
    let refused = get(&f.app, &format!("/console/triage/{}", wire(&f.gate)), "clerk").await;
    assert_eq!(refused.status, StatusCode::FORBIDDEN, "{}", refused.html);
    // Signed out, the list asks for a sign-in.
    let refused = get(&f.app, "/console/triage", "").await;
    assert_eq!(refused.status, StatusCode::UNAUTHORIZED, "{}", refused.html);
}

#[tokio::test]
async fn the_held_messages_page_and_filter_by_channel() {
    let f = fixture().await;
    let first = get(&f.app, "/console/triage?limit=2", "staff").await;
    assert_eq!(first.status, StatusCode::OK, "{}", first.html);
    assert!(
        first.html.contains("someone@example.test") && first.html.contains("+15550100043"),
        "{}",
        first.html
    );
    assert!(!first.html.contains("+15550100041"), "{}", first.html);
    let next = first.html.split(r#"<a rel="next" href=""#).nth(1).unwrap_or_default();
    let next = next.split('"').next().unwrap_or_default().replace("&amp;", "&");
    assert!(next.starts_with("/console/triage?"), "no next page's link: {}", first.html);
    let second = get(&f.app, &next, "staff").await;
    assert_eq!(second.status, StatusCode::OK, "{}", second.html);
    assert!(
        second.html.contains("+15550100041") && !second.html.contains("someone@example.test"),
        "{}",
        second.html
    );

    let texts = get(&f.app, "/console/triage?channel=email", "staff").await;
    assert_eq!(texts.status, StatusCode::OK, "{}", texts.html);
    assert!(
        texts.html.contains("someone@example.test") && !texts.html.contains("+15550100043"),
        "{}",
        texts.html
    );
}

#[tokio::test]
async fn a_held_message_shows_its_sender_its_channel_its_body_and_its_files_and_settles_onto_a_contact() {
    let f = fixture().await;
    let gate_id = wire(&f.gate);
    let item = get(&f.app, &format!("/console/triage/{gate_id}"), "staff").await;
    assert_eq!(item.status, StatusCode::OK, "{}", item.html);
    for want in [
        "<h1>+15550100041</h1>".to_owned(),
        r#"class="ss-section ss-conversation ss-triage-message" data-kind="triage""#.to_owned(),
        r#"class="ss-message ss-message-inbound" data-direction="inbound""#.to_owned(),
        r#"class="ss-direction-badge" data-direction="inbound""#.to_owned(),
        r#"class="ss-channel-badge" data-channel="sms""#.to_owned(),
        r#"<div data-field="fromAddress"><dt>From</dt><dd>+15550100041</dd></div>"#.to_owned(),
        r#"<div data-field="channel"><dt>Channel</dt><dd>sms</dd></div>"#.to_owned(),
        r#"<div data-field="body"><dt>Body</dt><dd>Gate fixed</dd></div>"#.to_owned(),
        "gate.png".to_owned(),
        "image/png".to_owned(),
        format!(r#"<form method="post" action="/console/triage/{gate_id}/settle" class="ss-action" data-action="settle">"#),
        format!(r#"<form method="post" action="/console/triage/{gate_id}/dismiss" class="ss-action" data-action="dismiss">"#),
        // The party is a select of the contacts listContacts lists.
        format!(r#"<option value="{}">Fay</option>"#, wire(&f.fay)),
        format!(r#"<option value="{}">Dee</option>"#, wire(&f.dee)),
        r#"<option value="verified""#.to_owned(),
        "Trust the sender's address".to_owned(),
    ] {
        assert!(item.html.contains(&want), "the message's page lacks {want}: {}", item.html);
    }

    let settled = post(
        &f.app,
        &format!("/console/triage/{gate_id}/settle"),
        "staff",
        &format!("party={}&trust=entered", wire(&f.fay)),
    )
    .await;
    assert_eq!(settled.status, StatusCode::SEE_OTHER, "{}", settled.html);
    assert_eq!(
        settled.location.as_deref(),
        Some(format!("/console/triage/{gate_id}").as_str())
    );
    let gate_row = f.inbound.message(&f.gate).await.unwrap().unwrap();
    assert_eq!(text(&gate_row, "party"), f.fay);
    assert_eq!(text(&gate_row, "triage"), "closed");
    assert_eq!(text(&gate_row, "triageClosedBy"), "staff");

    let shown = get(&f.app, &format!("/console/triage/{gate_id}"), "staff").await;
    assert!(shown.html.contains(r#"<data value="closed">"#), "{}", shown.html);
    let list = get(&f.app, "/console/triage", "staff").await;
    assert!(!list.html.contains("+15550100041"), "a settled message is still listed: {}", list.html);

    // A settle of a message no longer held is the operation's 409, at the form.
    let again = post(
        &f.app,
        &format!("/console/triage/{gate_id}/settle"),
        "staff",
        &format!("party={}&trust=entered", wire(&f.dee)),
    )
    .await;
    assert_eq!(again.status, StatusCode::CONFLICT, "{}", again.html);
    assert!(again.html.contains("is no longer held in triage"), "{}", again.html);

    // A clerk may not settle.
    let refused = post(
        &f.app,
        &format!("/console/triage/{}/settle", wire(&f.hello)),
        "clerk",
        &format!("party={}&trust=entered", wire(&f.fay)),
    )
    .await;
    assert_eq!(refused.status, StatusCode::FORBIDDEN, "{}", refused.html);
}

#[tokio::test]
async fn dismissing_a_held_message_takes_it_out_of_the_list() {
    let f = fixture().await;
    let hello_id = wire(&f.hello);
    let mail_id = wire(&f.mail);
    let dismissed = post(
        &f.app,
        &format!("/console/triage/{hello_id}/dismiss"),
        "staff",
        &format!("message={hello_id}"),
    )
    .await;
    assert_eq!(dismissed.status, StatusCode::SEE_OTHER, "{}", dismissed.html);
    let list = get(&f.app, "/console/triage", "staff").await;
    assert!(!list.html.contains("+15550100043"), "a dismissed message is still listed: {}", list.html);
    let refused = post(
        &f.app,
        &format!("/console/triage/{mail_id}/dismiss"),
        "clerk",
        &format!("message={mail_id}"),
    )
    .await;
    assert_eq!(refused.status, StatusCode::FORBIDDEN, "{}", refused.html);
}
`
