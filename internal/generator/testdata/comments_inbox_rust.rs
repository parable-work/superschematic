//! fixture-comments-inbox-db end to end in the Rust repositories and
//! runtime (#713, D153, D154, D157), run by TestRustCommentsInboxEndToEnd:
//! tickets, some private to their owner, whose Comments emits its mentions
//! and replies, and the notifier's tables and dispatch queue. Each case
//! runs on the database RUST_E2E_STORE names (tests/backend): a SQLite
//! file with the build's SQLite DDL applied, or a schema of the test's own
//! at RUST_E2E_DATABASE_URL with create.sql applied. The cases are the
//! TypeScript repositories' (tsgen's comments_inbox.test.ts), and each
//! prints its answers, which the Go test holds equal on the two databases.

mod backend;

use std::time::Duration;

use backend::{answer, Backend};
use runtime::orm::notify::{same_id, Notifier, RecipientRef};
use runtime::orm::{AccessCaller, Caller, Values, WriteOptions};
use runtime::queue::QueueDefinition;
use runtime::worker::WorkerQueue;
use runtime::Principal;
use serde_json::{json, Value};

fn values(value: Value) -> Values {
    value.as_object().cloned().unwrap()
}

fn case(name: &str) {
    println!("case: {name}");
}

fn text(row: &Values, member: &str) -> String {
    match row.get(member) {
        Some(Value::String(s)) => s.clone(),
        Some(Value::Null) | None => String::new(),
        Some(other) => other.to_string(),
    }
}

struct World {
    backend: Backend,
    notifier: Notifier,
    ann: String,
    ben: String,
    cal: String,
    /// A ticket of Ann's that everyone reads.
    open: String,
    /// A ticket of Ann's that she alone reads.
    closed: String,
}

async fn world() -> World {
    let backend = Backend::open(
        "comments-inbox-rust",
        include_str!("../create.sqlite.sql"),
        include_str!("../create.sql"),
    )
    .await;
    let dispatch = QueueDefinition::parse(types::queues::NOTICE_WORK_QUEUE).unwrap();
    let notifier = Notifier::new(backend.store(), dispatch).unwrap();
    let mut w = World {
        backend,
        notifier,
        ann: String::new(),
        ben: String::new(),
        cal: String::new(),
        open: String::new(),
        closed: String::new(),
    };
    let (ann, ben, cal, open, closed) = w.seed().await;
    w.ann = ann;
    w.ben = ben;
    w.cal = cal;
    w.open = open;
    w.closed = closed;
    w
}

impl World {
    async fn seed(&self) -> (String, String, String, String, String) {
        let account = |email: &str| values(json!({ "email": email }));
        let mentions = values(json!({
            "name": "Mentions",
            "eventKind": "comments.mentioned",
            "recipients": [{ "payload": "subjects" }],
        }));
        let replies = values(json!({
            "name": "Replies",
            "eventKind": "comments.replied",
            "urgency": "digest",
            "recipients": [{ "payload": "subjects" }],
        }));
        match &self.backend {
            Backend::Sqlite { database, .. } => database
                .write(|conn| {
                    let r = types::orm::sqlite::Repositories::new(conn)?.as_system();
                    let ann = text(&r.untyped().table("Account")?.create_one(&account("ann@example.test"))?, "id");
                    let ben = text(&r.untyped().table("Account")?.create_one(&account("ben@example.test"))?, "id");
                    let cal = text(&r.untyped().table("Account")?.create_one(&account("cal@example.test"))?, "id");
                    let tickets = r.untyped().table("Ticket")?;
                    let open = tickets.create_one(&values(json!({ "title": "Boiler pressure low", "owner": ann })))?;
                    let closed = tickets.create_one(&values(json!({ "title": "Annual review", "owner": ann, "audience": "private" })))?;
                    let routes = r.untyped().table("NoticeRoute")?;
                    routes.create_one(&mentions)?;
                    routes.create_one(&replies)?;
                    Ok::<_, runtime::orm::Error>((ann, ben, cal, text(&open, "id"), text(&closed, "id")))
                })
                .unwrap(),
            Backend::Postgres { pool, .. } => {
                let mut client = pool.get().await.unwrap();
                let tx = client.transaction().await.unwrap();
                let r = types::orm::postgres::Repositories::new(&tx).unwrap().as_system();
                let ann = text(&r.untyped().table("Account").unwrap().create_one(&account("ann@example.test")).await.unwrap(), "id");
                let ben = text(&r.untyped().table("Account").unwrap().create_one(&account("ben@example.test")).await.unwrap(), "id");
                let cal = text(&r.untyped().table("Account").unwrap().create_one(&account("cal@example.test")).await.unwrap(), "id");
                let tickets = r.untyped().table("Ticket").unwrap();
                let open = tickets.create_one(&values(json!({ "title": "Boiler pressure low", "owner": ann }))).await.unwrap();
                let closed = tickets
                    .create_one(&values(json!({ "title": "Annual review", "owner": ann, "audience": "private" })))
                    .await
                    .unwrap();
                let routes = r.untyped().table("NoticeRoute").unwrap();
                routes.create_one(&mentions).await.unwrap();
                routes.create_one(&replies).await.unwrap();
                drop(r);
                tx.commit().await.unwrap();
                (ann, ben, cal, text(&open, "id"), text(&closed, "id"))
            }
        }
    }

    /// Runs `operation` of the ticket's Comments as `caller`.
    async fn call(&self, caller: Caller, ticket: &str, operation: &str, params: Value) -> Result<Value, runtime::orm::Error> {
        let reader = Principal::new(caller.subject.clone(), Vec::<String>::new());
        match &self.backend {
            Backend::Sqlite { database, .. } => database.write(|conn| {
                let repos = types::orm::sqlite::Repositories::new(conn)?
                    .acting(Some(caller.subject.clone()))
                    .with_access(AccessCaller::of(Some(&reader)))
                    .with_caller(caller);
                repos
                    .untyped()
                    .table("Ticket")?
                    .operation("comments", operation, &json!(ticket), &params, &WriteOptions::default())
            }),
            Backend::Postgres { pool, .. } => {
                let mut client = pool.get().await.unwrap();
                let tx = client.transaction().await.unwrap();
                let repos = types::orm::postgres::Repositories::new(&tx)
                    .unwrap()
                    .acting(Some(caller.subject.clone()))
                    .with_access(AccessCaller::of(Some(&reader)))
                    .with_caller(caller);
                let out = repos
                    .untyped()
                    .table("Ticket")?
                    .operation("comments", operation, &json!(ticket), &params, &WriteOptions::default())
                    .await;
                drop(repos);
                if out.is_ok() {
                    tx.commit().await.unwrap();
                }
                out
            }
        }
    }

    async fn post(&self, user: &str, ticket: &str, params: Value) -> Value {
        self.call(as_user(user), ticket, "post", params).await.unwrap()
    }

    /// The caller's unread on the ticket, read through the core as it.
    async fn unread(&self, user: &str, ticket: &str) -> Result<Value, runtime::orm::Error> {
        let caller = as_user(user);
        let reader = Principal::new(caller.subject.clone(), Vec::<String>::new());
        let view = match &self.backend {
            Backend::Sqlite { database, .. } => database.read(|conn| {
                let repos = types::orm::sqlite::Repositories::new(conn)?
                    .acting(Some(caller.subject.clone()))
                    .with_access(AccessCaller::of(Some(&reader)))
                    .with_caller(caller);
                repos.untyped().table("Ticket")?.view("comments", &json!(ticket))
            }),
            Backend::Postgres { pool, .. } => {
                let mut client = pool.get().await.unwrap();
                let tx = client.transaction().await.unwrap();
                let repos = types::orm::postgres::Repositories::new(&tx)
                    .unwrap()
                    .acting(Some(caller.subject.clone()))
                    .with_access(AccessCaller::of(Some(&reader)))
                    .with_caller(caller);
                let out = repos.untyped().table("Ticket")?.view("comments", &json!(ticket)).await;
                drop(repos);
                if out.is_ok() {
                    tx.commit().await.unwrap();
                }
                out
            }
        }?;
        Ok(view.get("unread").cloned().unwrap_or(Value::Null))
    }

    /// Hands every event the tickets' Comments emitted to the notifier,
    /// each in the transaction that spends it, then runs the dispatch
    /// queue until it is empty; returns the kinds handed, in the order the
    /// command wrote them: on Postgres each message's created_at is its
    /// statement's clock, and on SQLite, whose CURRENT_TIMESTAMP two
    /// messages of one command share, its rowid.
    async fn deliver(&self) -> Vec<String> {
        let mut kinds = Vec::new();
        match &self.backend {
            Backend::Sqlite { database, .. } => {
                database
                    .write(|conn| {
                        let events: Vec<(String, String, String, Option<String>)> = {
                            let mut stmt = conn
                                .prepare(
                                    "SELECT id, row_key, kind, payload FROM ticket_event_queue WHERE state = 'ready' ORDER BY created_at, rowid",
                                )
                                .map_err(|err| runtime::orm::sqlite::failure("select events", &err))?;
                            let rows = stmt
                                .query_map([], |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?, row.get(3)?)))
                                .map_err(|err| runtime::orm::sqlite::failure("query events", &err))?;
                            rows.collect::<Result<Vec<_>, _>>()
                                .map_err(|err| runtime::orm::sqlite::failure("read events", &err))?
                        };
                        for (id, key, kind, payload_text) in events {
                            let payload: Option<Value> = payload_text.map(|text| serde_json::from_str(&text).unwrap());
                            kinds.push(kind.clone());
                            self.notifier
                                .from_behavior_event_sqlite(conn, "Ticket", "comments", &kind, &key, payload.as_ref())
                                .unwrap();
                            conn.execute("DELETE FROM ticket_event_queue WHERE id = ?1", [&id])
                                .map_err(|err| runtime::orm::sqlite::failure("delete event", &err))?;
                        }
                        Ok::<_, runtime::orm::Error>(())
                    })
                    .unwrap();
            }
            Backend::Postgres { pool, .. } => {
                let mut client = pool.get().await.unwrap();
                let tx = client.transaction().await.unwrap();
                let events = tx
                    .query(
                        "SELECT id::text AS id, row_key::text AS row_key, kind, payload::text AS payload FROM ticket_event_queue WHERE state = 'ready' ORDER BY created_at, id FOR UPDATE",
                        &[],
                    )
                    .await
                    .unwrap();
                for event in &events {
                    let (id, key, kind): (String, String, String) = (event.get("id"), event.get("row_key"), event.get("kind"));
                    let payload: Option<Value> = event.get::<_, Option<String>>("payload").map(|text| serde_json::from_str(&text).unwrap());
                    kinds.push(kind.clone());
                    self.notifier
                        .from_behavior_event(&tx, "Ticket", "comments", &kind, &key, payload.as_ref())
                        .await
                        .unwrap();
                    tx.execute("DELETE FROM ticket_event_queue WHERE id::text = $1", &[&id]).await.unwrap();
                }
                tx.commit().await.unwrap();
            }
        }
        let queue = self.notifier.worker_queue();
        for _ in 0..50 {
            let claims = queue.claim(20, Duration::from_secs(30)).await.unwrap();
            if claims.is_empty() {
                return kinds;
            }
            for claim in claims {
                self.notifier.handle(claim.message).await.unwrap();
                queue.complete(&claim.id, &claim.token).await.unwrap();
            }
        }
        panic!("the dispatch queue did not drain");
    }

    /// The user's notices in the order of their messages: each one's kind,
    /// ticket and message.
    async fn notices_of(&self, user: &str) -> Vec<(String, String, i64)> {
        let mut notices = self.notifier.inbox(&RecipientRef::user(user), &[], None).await.unwrap();
        notices.sort_by_key(|n| payload_of(n)["message"].as_i64().unwrap_or_default());
        notices
            .iter()
            .map(|n| (text(n, "eventKind"), same_id(&text(n, "subjectKey")), payload_of(n)["message"].as_i64().unwrap_or_default()))
            .collect()
    }

    async fn payloads_of(&self, user: &str) -> Vec<Value> {
        let mut notices = self.notifier.inbox(&RecipientRef::user(user), &[], None).await.unwrap();
        notices.sort_by_key(|n| payload_of(n)["message"].as_i64().unwrap_or_default());
        notices.iter().map(payload_of).collect()
    }

    async fn stored_message(&self) -> (String, String, String) {
        match &self.backend {
            Backend::Sqlite { database, .. } => database
                .read(|conn| {
                    conn.query_row("SELECT author, for_subject, via FROM ticket_comments_messages", [], |row| {
                        Ok((row.get::<_, String>(0)?, row.get::<_, String>(1)?, row.get::<_, String>(2)?))
                    })
                    .map_err(|err| runtime::orm::sqlite::failure("select message", &err))
                })
                .unwrap(),
            Backend::Postgres { pool, .. } => {
                let client = pool.get().await.unwrap();
                let row = client
                    .query_one("SELECT author, for_subject, via FROM ticket_comments_messages", &[])
                    .await
                    .unwrap();
                (row.get(0), row.get(1), row.get(2))
            }
        }
    }

    fn label_notices(&self, notices: &[(String, String, i64)]) -> Value {
        let open = same_id(&self.open);
        let closed = same_id(&self.closed);
        Value::Array(
            notices
                .iter()
                .map(|(kind, key, msg)| {
                    let ticket = if key == &open {
                        "open"
                    } else if key == &closed {
                        "closed"
                    } else {
                        key.as_str()
                    };
                    json!([kind, ticket, msg])
                })
                .collect(),
        )
    }

    async fn drop(self) {
        self.backend.drop_database().await;
    }
}

/// A notice's payload, the JSON its column holds.
fn payload_of(notice: &Values) -> Value {
    match notice.get("payload") {
        Some(Value::String(text)) => serde_json::from_str(text).unwrap_or(Value::Null),
        Some(other) => other.clone(),
        None => Value::Null,
    }
}

fn as_user(user: &str) -> Caller {
    Caller {
        subject: user.to_owned(),
        ..Caller::default()
    }
}

fn id_of(message: &Value) -> i64 {
    message["id"].as_i64().unwrap()
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn comments_inbox() {
    {
        case("a mention reaches the mentioned principal's inbox, and a principal who cannot read the row is not notified");
        let w = world().await;
        let posted = w
            .post(&w.ann, &w.open, json!({ "body": "Can you look at the gauge?", "mentions": [w.ben, w.cal, w.ann] }))
            .await;
        // Ben may not read the closed ticket: mentioned there, he hears nothing.
        w.post(&w.ann, &w.closed, json!({ "body": "Notes for the review", "mentions": [w.ben] })).await;
        let kinds = w.deliver().await;
        assert_eq!(kinds, ["mentioned", "mentioned"]);
        let want = vec![("comments.mentioned".to_owned(), same_id(&w.open), id_of(&posted))];
        let ben_notices = w.notices_of(&w.ben).await;
        let cal_notices = w.notices_of(&w.cal).await;
        let ann_notices = w.notices_of(&w.ann).await;
        assert_eq!(ben_notices, want);
        assert_eq!(cal_notices, want);
        assert!(ann_notices.is_empty(), "the author is never among a message's subjects");
        let payload = w.payloads_of(&w.ben).await.remove(0);
        assert_eq!(payload["author"], json!(w.ann));
        assert_eq!(payload["subjects"], json!([w.ben, w.cal]));
        assert_eq!(payload["excerpt"], json!("Can you look at the gauge?"));
        let held = w
            .backend
            .texts("SELECT subject_key FROM notice", "SELECT subject_key FROM notice")
            .await
            .iter()
            .filter(|key| same_id(key) == same_id(&w.closed))
            .count();
        assert_eq!(held, 0, "nothing records that Ben was skipped on the closed ticket");
        answer(
            "mentions",
            json!({
                "kinds": kinds,
                "ben": w.label_notices(&ben_notices),
                "cal": w.label_notices(&cal_notices),
                "ann": w.label_notices(&ann_notices),
                "held": held,
            }),
        );
        w.drop().await;
    }

    {
        case("a reply reaches the thread's followers, a follower it mentions once, and never its author");
        let w = world().await;
        let top = w.post(&w.ben, &w.open, json!({ "body": "The pump hums." })).await;
        let second = w.post(&w.ann, &w.open, json!({ "body": "Since when?", "thread": id_of(&top) })).await;
        let third = w
            .post(&w.cal, &w.open, json!({ "body": "Since Monday.", "thread": id_of(&top), "mentions": [w.ann] }))
            .await;
        let kinds = w.deliver().await;
        assert_eq!(kinds, ["replied", "mentioned", "replied"]);
        let ben_notices = w.notices_of(&w.ben).await;
        let ann_notices = w.notices_of(&w.ann).await;
        let cal_notices = w.notices_of(&w.cal).await;
        assert_eq!(
            ben_notices,
            vec![
                ("comments.replied".to_owned(), same_id(&w.open), id_of(&second)),
                ("comments.replied".to_owned(), same_id(&w.open), id_of(&third)),
            ]
        );
        assert_eq!(ann_notices, vec![("comments.mentioned".to_owned(), same_id(&w.open), id_of(&third))]);
        assert!(cal_notices.is_empty());
        let notices = w.notifier.inbox(&RecipientRef::user(&w.ben), &[], None).await.unwrap();
        assert!(notices.iter().all(|n| text(n, "urgency") == "digest"), "{notices:?}");
        answer(
            "replies",
            json!({
                "kinds": kinds,
                "ben": w.label_notices(&ben_notices),
                "ann": w.label_notices(&ann_notices),
                "cal": w.label_notices(&cal_notices),
            }),
        );
        w.drop().await;
    }

    {
        case("markRead clears a reader's unread, and follow turns a thread's replies on and off");
        let w = world().await;
        let first = w.post(&w.ann, &w.open, json!({ "body": "Gauge reads 0.8 bar." })).await;
        // No marker yet: nothing counts as unread until Cal first reads.
        assert_eq!(w.unread(&w.cal, &w.open).await.unwrap(), json!(0));
        let read = w.call(as_user(&w.cal), &w.open, "markRead", json!({ "upTo": id_of(&first) })).await.unwrap();
        assert_eq!(read, json!({ "readUpTo": 1, "unread": 0 }));
        let second = w.post(&w.ann, &w.open, json!({ "body": "Refilled to 1.4." })).await;
        let third = w.post(&w.ann, &w.open, json!({ "body": "Holding." })).await;
        assert_eq!(w.unread(&w.cal, &w.open).await.unwrap(), json!(2));
        assert_eq!(w.unread(&w.ann, &w.open).await.unwrap(), json!(0), "Ann wrote them");
        let read = w.call(as_user(&w.cal), &w.open, "markRead", json!({ "upTo": id_of(&second) })).await.unwrap();
        assert_eq!(read, json!({ "readUpTo": 2, "unread": 1 }));
        let read = w.call(as_user(&w.cal), &w.open, "markRead", json!({ "upTo": id_of(&third) })).await.unwrap();
        assert_eq!(read, json!({ "readUpTo": 3, "unread": 0 }));
        assert_eq!(w.unread(&w.cal, &w.open).await.unwrap(), json!(0));
        // The view reads as its caller: Ben may not read the closed ticket.
        assert!(w.unread(&w.ben, &w.closed).await.is_err(), "Ben read the closed ticket's view");

        let on = w.call(as_user(&w.cal), &w.open, "follow", json!({ "thread": id_of(&first), "on": true })).await.unwrap();
        assert_eq!(on, json!({ "thread": id_of(&first), "following": true }));
        let reply = w.post(&w.ben, &w.open, json!({ "body": "Valve was shut.", "thread": id_of(&first) })).await;
        let off = w.call(as_user(&w.cal), &w.open, "follow", json!({ "thread": id_of(&first), "on": false })).await.unwrap();
        assert_eq!(off, json!({ "thread": id_of(&first), "following": false }));
        let later = w.post(&w.ben, &w.open, json!({ "body": "Opened it.", "thread": id_of(&first) })).await;
        w.deliver().await;
        let cal_notices = w.notices_of(&w.cal).await;
        let ann_notices = w.notices_of(&w.ann).await;
        assert_eq!(cal_notices, vec![("comments.replied".to_owned(), same_id(&w.open), id_of(&reply))]);
        assert_eq!(
            ann_notices,
            vec![
                ("comments.replied".to_owned(), same_id(&w.open), id_of(&reply)),
                ("comments.replied".to_owned(), same_id(&w.open), id_of(&later)),
            ]
        );
        answer(
            "read_follow",
            json!({
                "cal": w.label_notices(&cal_notices),
                "ann": w.label_notices(&ann_notices),
            }),
        );
        w.drop().await;
    }

    {
        case("a message posted for a sender over a channel records its via and its for");
        let w = world().await;
        // An agent run writes in Ben's name a text Ben sent over SMS.
        let agent = Caller {
            subject: "run-1".to_owned(),
            kind: Some("agent".to_owned()),
            acting_for: Some(w.ben.clone()),
            channel: Some("sms".to_owned()),
            ..Caller::default()
        };
        let posted = w
            .call(agent, &w.open, "post", json!({ "body": "Running late, there by 4.", "mentions": [w.cal, w.ben] }))
            .await
            .unwrap();
        assert_eq!((posted["author"].clone(), posted["for"].clone(), posted["via"].clone()), (json!("run-1"), json!(w.ben), json!("sms")));
        let read = w.call(as_user(&w.cal), &w.open, "getMessage", json!({ "message": id_of(&posted) })).await.unwrap();
        assert_eq!((read["for"].clone(), read["via"].clone()), (json!(w.ben), json!("sms")));
        let stored = w.stored_message().await;
        assert_eq!(stored, ("run-1".to_owned(), w.ben.clone(), "sms".to_owned()));
        // A call over the API names no channel.
        let plain = w.post(&w.ann, &w.open, json!({ "body": "Thanks." })).await;
        assert!(plain.get("via").is_none() && plain.get("for").is_none(), "{plain}");
        w.deliver().await;
        let ben_notices = w.notices_of(&w.ben).await;
        let cal_notices = w.notices_of(&w.cal).await;
        assert!(ben_notices.is_empty(), "Ben, whom it was written for, hears nothing of it");
        let payload = w.payloads_of(&w.cal).await.remove(0);
        assert_eq!(payload["author"], json!("run-1"));
        assert_eq!(payload["forSubject"], json!(w.ben));
        assert_eq!(payload["via"], json!("sms"));
        assert_eq!(payload["subjects"], json!([w.cal]));
        answer(
            "via_for",
            json!({
                "stored": [stored.0, if stored.1 == w.ben { "ben" } else { stored.1.as_str() }, stored.2],
                "ben": w.label_notices(&ben_notices),
                "cal": w.label_notices(&cal_notices),
                "via": payload["via"],
            }),
        );
        w.drop().await;
    }
}
