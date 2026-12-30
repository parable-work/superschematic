//! A Markdown column that becomes a RichText field (#1348), through
//! fixture-adopt-doc-db's Rust repositories: the rich text guide's "From a
//! Markdown column". TestAdoptDocInRust runs the cases on a SQLite file the
//! build's DDL is applied to, and, with RECURRENCE_TEST_DATABASE_URL, on
//! Postgres in a schema of the test's own.
//!
//! The two dialects' repositories have the same methods, SQLite's without
//! an await, so one macro writes the cases for both.

use std::time::{SystemTime, UNIX_EPOCH};

use runtime::orm::postgres::{deadpool_postgres, tokio_postgres};
use runtime::orm::sqlite::{rusqlite, Database};
use serde_json::{json, Value};
use superschematic_rules_behaviors::document;
use types::orm::{
    Caller, Equals, Error, MemoCreate, MemoFilter, MemoUpdate, PageOptions, SharedMemoCollaborativeApplyUpdateParams,
    SharedMemoCollaborativeCommitParams, SharedMemoCollaborativeEditDocumentParams, SharedMemoCollaborativeReadDraftParams,
    SharedMemoCollaborativeReadDraftResult, SharedMemoCreate, SharedMemoUpdate, Text, WriteOptions,
};
use types::validators::{MEMO_BODY_RICH_TEXT, SHARED_MEMO_BODY_RICH_TEXT};
use types::{IdentityUUID, RichText};

const PLAN: &str = "# Plan

Read [the brief](https://example.com/brief) and [the notes](/notes) *first*.

1. Agree the date
   - with the team
   - with the venue
2. Send it

- [x] Book the room
- [ ] Order lunch

<Badge label=\"draft\" />
";

fn memo_body(text: &str) -> Value {
    document::from_markdown(text, Some(MEMO_BODY_RICH_TEXT.schema()))
}

fn memo_text(body: &Value) -> String {
    document::to_markdown(body, Some(MEMO_BODY_RICH_TEXT.schema()), false).unwrap()
}

/// The memos whose document is still to be made: a text, and no document.
fn waiting() -> MemoFilter {
    MemoFilter {
        notes: Some(Text { is_null: Some(false), ..Text::default() }),
        body: Some(Equals { is_null: Some(true), ..Equals::default() }),
        ..MemoFilter::default()
    }
}

fn paragraph() -> Value {
    json!({ "type": "doc", "content": [{ "type": "paragraph" }] })
}

/// What a draft holds: whether an edit waits in it, its notes, and its body
/// as text.
fn held(draft: &SharedMemoCollaborativeReadDraftResult) -> (bool, String, String) {
    let notes = draft.values["notes"].as_str().unwrap_or_default().to_owned();
    let body = match &draft.values["body"] {
        Value::Null => String::new(),
        body => document::to_markdown(body, Some(SHARED_MEMO_BODY_RICH_TEXT.schema()), false).unwrap(),
    };
    (draft.pending, notes, body)
}

/// The cases of one dialect, a module of functions over its repositories,
/// each `async` with `.await` after every call on Postgres.
macro_rules! cases {
    ($module:ident, $repositories:ty, [$($asynchronous:tt)*], [$($wait:tt)*]) => {
        mod $module {
            use super::*;

            type Repositories<'a> = $repositories;

            /// The rich text guide's snippet, one batch: the memos whose
            /// document the field refuses are added to `refused`, each with
            /// why, and the answer is where the next batch starts.
            pub $($asynchronous)* fn fill_page(
                repos: &Repositories<'_>,
                after: Option<Value>,
                refused: &mut Vec<(IdentityUUID, String)>,
            ) -> Result<Option<Value>, Error> {
                let memos = repos.memo()?;
                let page = memos.find_page(Some(&waiting()), &PageOptions { after, limit: Some(2), ..PageOptions::default() })$($wait)*?;
                for memo in page.rows {
                    let notes = memo.notes.unwrap_or_default();
                    let body = document::from_markdown(&notes, Some(MEMO_BODY_RICH_TEXT.schema()));
                    // A row somebody has written since keeps its document.
                    let row = MemoFilter { id: Some(Equals { eq: Some(memo.id), ..Equals::default() }), ..waiting() };
                    let update = MemoUpdate { body: Some(Some(RichText(body))), ..MemoUpdate::default() };
                    match memos.update_many(Some(&row), &update)$($wait)* {
                        Err(Error::Invalid(reason)) => refused.push((memo.id, reason)),
                        written => drop(written?),
                    }
                }
                Ok(page.next)
            }

            /// The guide's snippet for a table whose editors hold drafts,
            /// one row of it.
            $($asynchronous)* fn fill_shared(repos: &Repositories<'_>, id: &IdentityUUID) -> Result<(), Error> {
                repos.shared_memo_collaborative()?.commit(id, &SharedMemoCollaborativeCommitParams { expected_seq: None }, &WriteOptions::default())$($wait)*?;
                let memo = repos.shared_memo()?.get_one(id)$($wait)*?;
                let (Some(notes), None) = (memo.notes, memo.body) else { return Ok(()) };
                let body = document::from_markdown(&notes, Some(SHARED_MEMO_BODY_RICH_TEXT.schema()));
                let update = SharedMemoUpdate { body: Some(Some(RichText(body))), ..SharedMemoUpdate::default() };
                let fence = WriteOptions { expected_version: Some(memo.version), ..WriteOptions::default() };
                repos.shared_memo()?.update_one(id, &update, &fence)$($wait)*?;
                Ok(())
            }

            $($asynchronous)* fn fill(repos: &Repositories<'_>) -> Vec<(IdentityUUID, String)> {
                let mut refused = Vec::new();
                let mut after = None;
                loop {
                    after = fill_page(repos, after, &mut refused)$($wait)*.unwrap();
                    if after.is_none() {
                        return refused;
                    }
                }
            }

            $($asynchronous)* fn create(repos: &Repositories<'_>, notes: Option<&str>, body: Option<Value>) -> IdentityUUID {
                let memo = MemoCreate { id: None, title: "memo".to_owned(), notes: notes.map(str::to_owned), body: body.map(RichText) };
                repos.memo().unwrap().create_one(&memo)$($wait)*.unwrap().id
            }

            $($asynchronous)* fn body(repos: &Repositories<'_>, id: &IdentityUUID) -> Option<Value> {
                repos.memo().unwrap().get_one(id)$($wait)*.unwrap().body.map(|body| body.0)
            }

            $($asynchronous)* fn shared(repos: &Repositories<'_>, notes: &str) -> IdentityUUID {
                let memo = SharedMemoCreate { id: None, title: "shared".to_owned(), notes: Some(notes.to_owned()), body: None };
                repos.shared_memo().unwrap().create_one(&memo)$($wait)*.unwrap().id
            }

            $($asynchronous)* fn draft(repos: &Repositories<'_>, id: &IdentityUUID) -> SharedMemoCollaborativeReadDraftResult {
                let drafts = repos.shared_memo_collaborative().unwrap();
                drafts.read_draft(id, &SharedMemoCollaborativeReadDraftParams { include_snapshot: None, since_seq: None }, &WriteOptions::default())$($wait)*.unwrap()
            }

            $($asynchronous)* fn typed(repos: &Repositories<'_>, id: &IdentityUUID, text: &str) {
                let params = json!({ "field": "body", "format": "markdown", "edits": [{ "insert": text, "at": "end" }] });
                let params: SharedMemoCollaborativeEditDocumentParams = serde_json::from_value(params).unwrap();
                repos.shared_memo_collaborative().unwrap().edit_document(id, &params, &WriteOptions::default())$($wait)*.unwrap();
            }

            /// A row somebody has typed in, in the text and, with `begun`,
            /// in the document, and nobody has committed.
            $($asynchronous)* fn drafted(repos: &Repositories<'_>, begun: bool) -> IdentityUUID {
                let id = shared(repos, "Saved.")$($wait)*;
                let other = shared(repos, "Typed.")$($wait)*;
                let update = draft(repos, &other)$($wait)*.snapshot.unwrap();
                let params = SharedMemoCollaborativeApplyUpdateParams { update, client_id: None, commit: None };
                repos.shared_memo_collaborative().unwrap().apply_update(&id, &params, &WriteOptions::default())$($wait)*.unwrap();
                if begun {
                    typed(repos, &id, "Begun.")$($wait)*;
                }
                assert!(draft(repos, &id)$($wait)*.pending);
                id
            }

            pub $($asynchronous)* fn run(repos: &Repositories<'_>) {
                let case = |name: &str| println!("case: {name}, on {}", stringify!($module));

                let texts = [PLAN, "One line.", "", "12", "<div>kept as text</div>", "a\n\n---\n\n```js\nlet a = 1;\n```\n"];
                let mut ids = Vec::new();
                for text in texts {
                    ids.push(create(repos, Some(text), None)$($wait)*);
                }
                let bare = create(repos, None, None)$($wait)*;
                let written = create(repos, Some("old"), Some(paragraph()))$($wait)*;
                assert_eq!(fill(repos)$($wait)*, []);
                for (id, text) in ids.iter().zip(texts) {
                    let body = body(repos, id)$($wait)*.unwrap();
                    assert_eq!(MEMO_BODY_RICH_TEXT.check(&body), [], "{text}");
                    assert_eq!(memo_body(&memo_text(&body)), body, "{text}");
                }
                let plan = body(repos, &ids[0])$($wait)*.unwrap();
                assert_eq!(memo_text(&plan), PLAN);
                let kinds: Vec<_> = plan["content"].as_array().unwrap().iter().map(|block| block["type"].as_str().unwrap()).collect();
                assert_eq!(kinds, ["heading", "paragraph", "orderedList", "taskList", "Badge"]);
                // No text is no document, and what somebody wrote stays.
                assert_eq!(body(repos, &bare)$($wait)*, None);
                assert_eq!(body(repos, &written)$($wait)*, Some(paragraph()));
                case("a Markdown column fills the document beside it, in batches");

                let before = create(repos, Some("before"), None)$($wait)*;
                // The badge has no label, which it must have.
                let bad = create(repos, Some("x\n\n<Badge />"), None)$($wait)*;
                let later = create(repos, Some("later"), None)$($wait)*;
                let refused = fill(repos)$($wait)*;
                assert_eq!(refused.len(), 1);
                assert_eq!(refused[0].0, bad);
                assert!(refused[0].1.contains("/content/1/attrs/label: bad_attr"), "{}", refused[0].1);
                assert_eq!(body(repos, &bad)$($wait)*, None);
                assert!(body(repos, &before)$($wait)*.is_some());
                assert!(body(repos, &later)$($wait)*.is_some());
                // Mended, it is filled by the next run.
                let mended = MemoUpdate { notes: Some(Some("x\n\n<Badge label=\"mended\" />".to_owned())), ..MemoUpdate::default() };
                repos.memo().unwrap().update_one(&bad, &mended, &WriteOptions::default())$($wait)*.unwrap();
                assert_eq!(fill(repos)$($wait)*, []);
                assert!(body(repos, &bad)$($wait)*.is_some());
                case("a row whose document the field refuses is left, and the rest are filled");

                let id = drafted(repos, true)$($wait)*;
                let saved = document::from_markdown("Saved.", Some(SHARED_MEMO_BODY_RICH_TEXT.schema()));
                let update = SharedMemoUpdate { body: Some(Some(RichText(saved))), ..SharedMemoUpdate::default() };
                repos.shared_memo().unwrap().update_one(&id, &update, &WriteOptions::default())$($wait)*.unwrap();
                // What was typed in either field and not committed is gone.
                assert_eq!(held(&draft(repos, &id)$($wait)*), (false, "Saved.".to_owned(), "Saved.\n".to_owned()));
                case("a draft that waits starts again from what is written");

                for begun in [false, true] {
                    let id = drafted(repos, begun)$($wait)*;
                    fill_shared(repos, &id)$($wait)*.unwrap();
                    let (pending, notes, body) = held(&draft(repos, &id)$($wait)*);
                    // The two texts were typed at one time, so either may
                    // come first.
                    assert!(notes == "Saved.Typed." || notes == "Typed.Saved.", "{notes}");
                    assert!(!pending);
                    // A document somebody has begun is theirs.
                    assert_eq!(body, if begun { "Begun.\n".to_owned() } else { format!("{notes}\n") });
                }
                // A row with no draft is filled too, and is edited from what
                // was written.
                let id = shared(repos, PLAN)$($wait)*;
                fill_shared(repos, &id)$($wait)*.unwrap();
                typed(repos, &id, "More.")$($wait)*;
                assert_eq!(held(&draft(repos, &id)$($wait)*), (true, PLAN.to_owned(), format!("{PLAN}\nMore.\n")));
                case("a draft committed first is what the document is filled from");
            }
        }
    };
}

cases!(sqlite, types::orm::sqlite::Repositories<'a>, [], []);
cases!(postgres, types::orm::postgres::Repositories<'a, deadpool_postgres::Transaction<'a>>, [async], [.await]);

fn editor() -> Caller {
    Caller { subject: "00000000-0000-4000-8000-0000000000a1".to_owned(), ..Caller::default() }
}

fn unique() -> u128 {
    SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos()
}

#[test]
fn a_markdown_column_becomes_a_document_on_sqlite() {
    let dir = std::env::temp_dir().join(format!("rich-adopt-rust-{}", unique()));
    std::fs::create_dir_all(&dir).unwrap();
    let path = dir.join("memos.db");
    rusqlite::Connection::open(&path).unwrap().execute_batch(include_str!("../create.sql")).unwrap();
    let database = Database::open(&path).unwrap();
    database
        .write(|connection| {
            sqlite::run(&types::orm::sqlite::Repositories::new(connection)?.with_caller(editor()));
            Ok::<_, Error>(())
        })
        .unwrap();
    drop(database);
    let _ = std::fs::remove_dir_all(&dir);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn a_markdown_column_becomes_a_document_on_postgres() {
    let Ok(url) = std::env::var("RECURRENCE_TEST_DATABASE_URL") else {
        println!("set RECURRENCE_TEST_DATABASE_URL to run the same cases on Postgres");
        return;
    };
    let config: tokio_postgres::Config = url.parse().unwrap();
    let (admin, connection) = config.connect(tokio_postgres::NoTls).await.unwrap();
    tokio::spawn(connection);
    let schema = format!("rich_adopt_rust_{}", unique());
    admin.batch_execute(&format!("CREATE SCHEMA {schema}")).await.unwrap();
    let mut scoped = config.clone();
    scoped.options(format!("-c search_path={schema},public"));
    let manager = deadpool_postgres::Manager::new(scoped, tokio_postgres::NoTls);
    let pool = deadpool_postgres::Pool::builder(manager).max_size(1).build().unwrap();
    let mut client = pool.get().await.unwrap();
    client.batch_execute(include_str!("../create.pg.sql")).await.unwrap();
    let tx = client.transaction().await.unwrap();
    postgres::run(&types::orm::postgres::Repositories::new(&tx).unwrap().with_caller(editor())).await;
    tx.commit().await.unwrap();
    admin.batch_execute(&format!("DROP SCHEMA {schema} CASCADE")).await.unwrap();
}
