//! Content-addressed `@attachments` (D142) and row-feature routes (`limit`
//! on `backlinks`, `captionAttachment`) over SQLite.

use std::collections::BTreeMap;
use std::pin::Pin;
use std::sync::{Arc, Mutex};
use std::task::{Context, Poll};

use async_trait::async_trait;
use aws_lc_rs::digest;
use serde_json::{json, Value};
use superschematic_http_runtime::bucket::{
    content_name, Body, Bucket, BucketError, Bytes, ContentBucket, ListOptions, Object, Page,
    PutOptions, PutResult, Reader, SignedUrlOptions, Stream,
};
use superschematic_http_runtime::orm::rowfeatures::routes::{
    RowFeatureOp, RowFeatureOperation, RowFeatureRequest,
};
use superschematic_http_runtime::orm::rowfeatures::{
    preview_object_of, AttachmentBucket, BeginFile, FileRef, FileState, ProcessingState, RowRef,
};
use superschematic_http_runtime::orm::sqlite::{rusqlite, Database, Repositories, Tables};
use superschematic_http_runtime::orm::{Definition, Error};

#[derive(Default)]
struct Held {
    objects: BTreeMap<String, (Vec<u8>, Option<String>)>,
    signed_puts: Vec<String>,
    signed_gets: Vec<String>,
}

#[derive(Default)]
struct MemBucket(Mutex<Held>);

impl MemBucket {
    fn object(name: &str, held: &(Vec<u8>, Option<String>)) -> Object {
        Object {
            name: name.to_string(),
            size: held.0.len() as u64,
            content_type: held.1.clone(),
            updated: None,
        }
    }

    fn has_object(&self, name: &str) -> bool {
        self.0.lock().unwrap().objects.contains_key(name)
    }

    fn signed_puts(&self) -> Vec<String> {
        self.0.lock().unwrap().signed_puts.clone()
    }

    fn signed_gets(&self) -> Vec<String> {
        self.0.lock().unwrap().signed_gets.clone()
    }
}

struct Once(Option<Bytes>);

impl Stream for Once {
    type Item = Result<Bytes, BucketError>;

    fn poll_next(mut self: Pin<&mut Self>, _cx: &mut Context<'_>) -> Poll<Option<Self::Item>> {
        Poll::Ready(self.0.take().map(Ok))
    }
}

#[async_trait]
impl Bucket for MemBucket {
    fn name(&self) -> &str {
        "mem"
    }

    async fn put(
        &self,
        name: &str,
        body: Body,
        options: PutOptions,
    ) -> Result<PutResult, BucketError> {
        let bytes = body.as_bytes().expect("bytes").to_vec();
        let mut held = self.0.lock().unwrap();
        if let Some(there) = held.objects.get(name).filter(|_| options.if_absent) {
            return Ok(PutResult {
                object: Self::object(name, there),
                created: false,
            });
        }
        let stored = (bytes, options.content_type);
        let object = Self::object(name, &stored);
        held.objects.insert(name.to_string(), stored);
        Ok(PutResult {
            object,
            created: true,
        })
    }

    async fn head(&self, name: &str) -> Result<Option<Object>, BucketError> {
        let held = self.0.lock().unwrap();
        Ok(held
            .objects
            .get(name)
            .map(|there| Self::object(name, there)))
    }

    async fn get(&self, name: &str) -> Result<Reader, BucketError> {
        let held = self.0.lock().unwrap();
        let Some(there) = held.objects.get(name) else {
            return Err(BucketError::NotFound {
                bucket: "mem".to_string(),
                object: name.to_string(),
            });
        };
        Ok(Reader::new(
            Self::object(name, there),
            Once(Some(Bytes::from(there.0.clone()))),
        ))
    }

    async fn delete(&self, name: &str) -> Result<(), BucketError> {
        let mut held = self.0.lock().unwrap();
        if held.objects.remove(name).is_none() {
            return Err(BucketError::NotFound {
                bucket: "mem".to_string(),
                object: name.to_string(),
            });
        }
        Ok(())
    }

    async fn list(&self, _options: ListOptions) -> Result<Page, BucketError> {
        Ok(Page::default())
    }

    async fn signed_url(
        &self,
        name: &str,
        options: SignedUrlOptions,
    ) -> Result<String, BucketError> {
        let mut held = self.0.lock().unwrap();
        match options.method {
            superschematic_http_runtime::bucket::SignedUrlMethod::Put => {
                held.signed_puts.push(name.to_string());
                Ok(format!("https://mem.example/{name}?method=PUT"))
            }
            superschematic_http_runtime::bucket::SignedUrlMethod::Get => {
                held.signed_gets.push(name.to_string());
                Ok(format!("https://mem.example/{name}?method=GET"))
            }
        }
    }
}

fn sha256_hex(bytes: &[u8]) -> String {
    let sum = digest::digest(&digest::SHA256, bytes);
    sum.as_ref().iter().map(|b| format!("{b:02x}")).collect()
}

fn definition_json() -> String {
    let table_def = |name: &str, sql_table: &str| {
        json!({
            "name": name,
            "table": sql_table,
            "key": "id",
            "columns": [
                {
                    "name": "id",
                    "column": "id",
                    "quoted": "\"id\"",
                    "qualified": format!("\"{sql_table}\".\"id\""),
                    "sqlType": "TEXT",
                    "required": true,
                    "key": true,
                    "filter": ["eq", "in"]
                }
            ],
            "statements": {
                "columns": "\"id\"",
                "qualifiedColumns": format!("\"{sql_table}\".\"id\""),
                "getOne": format!("SELECT \"id\" FROM \"{sql_table}\" WHERE \"id\" = ?1"),
                "findOne": format!("SELECT %s FROM \"{sql_table}\"%s LIMIT 1"),
                "findMany": format!("SELECT %s FROM \"{sql_table}\"%s%s%s"),
                "count": format!("SELECT COUNT(*) FROM \"{sql_table}\"%s")
            }
        })
    };
    json!({
        "dialect": "sqlite",
        "defaultLimit": 100,
        "maxParameters": 32766,
        "clauses": {
            "eq": "%s = ?%d",
            "ne": "%s <> ?%d",
            "gt": "%s > ?%d",
            "gte": "%s >= ?%d",
            "lt": "%s < ?%d",
            "lte": "%s <= ?%d",
            "ilike": "LOWER(%s) LIKE LOWER(?%d)",
            "in": "%s IN (%s)",
            "noneOf": "%s NOT IN (%s)",
            "isNull": "%s IS NULL",
            "isNotNull": "%s IS NOT NULL",
            "search": "1=1",
            "exists": "EXISTS (%s)",
            "notExists": "NOT EXISTS (%s)",
            "set": "%s = ?%d",
            "setNull": "%s = NULL",
            "pageKey": "%s > ?%d",
            "placeholder": "?%d",
            "or": "(%s OR %s)",
            "group": "(%s)",
            "where": " WHERE ",
            "and": " AND ",
            "orderBy": " ORDER BY %s",
            "orderTerm": "%s %s",
            "limit": " LIMIT %d",
            "offset": " OFFSET %d",
            "changed": "%s IS NOT ?%d",
            "never": "0 = 1",
            "null": "NULL"
        },
        "tables": [
            table_def("Ticket", "ticket"),
            table_def("Note", "note")
        ],
        "references": {
            "holders": {
                "Ticket": {
                    "table": "\"ticket_references\"",
                    "row": "\"ticket\"",
                    "maxPerRow": 100
                }
            },
            "targets": {
                "Ticket": { "table": "\"ticket\"", "key": "\"id\"" },
                "Note": { "table": "\"note\"", "key": "\"id\"" }
            }
        },
        "attachments": {
            "holders": {
                "Ticket": {
                    "table": "\"ticket_attachments\"",
                    "row": "\"ticket\"",
                    "maxFileBytes": 1048576,
                    "maxRowBytes": 10485760,
                    "maxFiles": 10,
                    "released": "\"released\""
                },
                "Note": {
                    "table": "\"note_attachments\"",
                    "row": "\"note\"",
                    "maxFileBytes": 1048576,
                    "maxRowBytes": 10485760,
                    "maxFiles": 10,
                    "released": "\"released\""
                }
            }
        }
    })
    .to_string()
}

struct TempDir(std::path::PathBuf);

impl TempDir {
    fn new() -> Self {
        let path = std::env::temp_dir().join(format!(
            "superschematic-rf-content-{}-{}",
            std::process::id(),
            uuid::Uuid::new_v4().simple()
        ));
        std::fs::create_dir_all(&path).unwrap();
        Self(path)
    }
}

impl Drop for TempDir {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.0);
    }
}

fn setup_db() -> (TempDir, Arc<Database>, Definition) {
    let dir = TempDir::new();
    let path = dir.0.join("rf.sqlite");
    let uuid_default = "(lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)),2) || '-' || substr('89ab',abs(random())%4+1,1) || substr(hex(randomblob(2)),2) || '-' || hex(randomblob(6))))";
    let ddl = format!(
        r#"
        CREATE TABLE "ticket" ("id" TEXT PRIMARY KEY);
        CREATE TABLE "note" ("id" TEXT PRIMARY KEY);
        CREATE TABLE "ticket_references" (
            "id" TEXT PRIMARY KEY DEFAULT {uuid_default},
            "ticket" TEXT NOT NULL REFERENCES "ticket"("id") ON DELETE CASCADE,
            "target_table" TEXT NOT NULL,
            "target_key" TEXT NOT NULL,
            "role" TEXT NOT NULL DEFAULT '',
            "added_by" TEXT,
            "added_at" TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
            UNIQUE ("ticket", "target_table", "target_key", "role")
        );
        CREATE TABLE "ticket_attachments" (
            "id" TEXT PRIMARY KEY DEFAULT {uuid_default},
            "ticket" TEXT NOT NULL REFERENCES "ticket"("id") ON DELETE CASCADE,
            "name" TEXT NOT NULL,
            "media_type" TEXT NOT NULL,
            "size" INTEGER NOT NULL,
            "content_hash" TEXT NOT NULL,
            "object_key" TEXT NOT NULL,
            "caption" TEXT,
            "state" TEXT NOT NULL DEFAULT 'pending',
            "uploaded_by" TEXT,
            "uploaded_at" TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
            "expires_at" TEXT,
            "filed_from" TEXT,
            "extraction" TEXT NOT NULL DEFAULT 'none',
            "extracted_text" TEXT,
            "preview" TEXT NOT NULL DEFAULT 'none',
            "preview_object" TEXT
        );
        CREATE TABLE "note_attachments" (
            "id" TEXT PRIMARY KEY DEFAULT {uuid_default},
            "note" TEXT NOT NULL REFERENCES "note"("id") ON DELETE CASCADE,
            "name" TEXT NOT NULL,
            "media_type" TEXT NOT NULL,
            "size" INTEGER NOT NULL,
            "content_hash" TEXT NOT NULL,
            "object_key" TEXT NOT NULL,
            "caption" TEXT,
            "state" TEXT NOT NULL DEFAULT 'pending',
            "uploaded_by" TEXT,
            "uploaded_at" TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
            "expires_at" TEXT,
            "filed_from" TEXT,
            "extraction" TEXT NOT NULL DEFAULT 'none',
            "extracted_text" TEXT,
            "preview" TEXT NOT NULL DEFAULT 'none',
            "preview_object" TEXT
        );
        CREATE TABLE "released" (
            "id" INTEGER PRIMARY KEY AUTOINCREMENT,
            "object_key" TEXT NOT NULL,
            "content_hash" TEXT NOT NULL,
            "reason" TEXT NOT NULL,
            "due_at" TEXT
        );
        INSERT INTO "ticket" ("id") VALUES ('t1'), ('t2'), ('t3');
        INSERT INTO "note" ("id") VALUES ('n1');
        "#
    );
    let conn = rusqlite::Connection::open(&path).unwrap();
    conn.execute_batch(&ddl).unwrap();
    drop(conn);
    let db = Arc::new(Database::open(&path).unwrap());
    let def = Definition::parse(&definition_json()).unwrap();
    (dir, db, def)
}

fn definition_static() -> Result<&'static Definition, Error> {
    static DEF: std::sync::OnceLock<Definition> = std::sync::OnceLock::new();
    Ok(DEF.get_or_init(|| Definition::parse(&definition_json()).unwrap()))
}

#[tokio::test]
async fn content_addressed_attachments_and_routes_on_sqlite() {
    let (_dir, db, def) = setup_db();
    let raw = Arc::new(MemBucket::default());
    let content = ContentBucket::new(raw.clone() as Arc<dyn Bucket>, 0);
    let tables = Tables::new(db.clone(), definition_static);

    let payload = b"rust content-addressed payload";
    let hash = sha256_hex(payload);
    let want_key = content_name(&hash).unwrap();

    // 1. BeginUpload via route over ContentBucket when absent -> pending + upload URL on sha256/<hex>.
    let first: Value = tables
        .row_feature(
            RowFeatureOperation::new("Ticket", RowFeatureOp::BeginUpload),
            None,
            RowFeatureRequest::new(&"t1")
                .unwrap()
                .with_body(&json!({
                    "name": "first.txt",
                    "mediaType": "text/plain",
                    "size": payload.len(),
                    "sha256": hash,
                }))
                .unwrap(),
            Some(AttachmentBucket::Content(content.clone())),
        )
        .await
        .unwrap();
    assert_eq!(first["attachment"]["objectKey"], want_key);
    assert_eq!(first["attachment"]["state"], "pending");
    assert_eq!(first["upload"]["method"], "PUT");
    assert_eq!(raw.signed_puts(), vec![want_key.clone()]);

    let first_id = first["attachment"]["id"].as_str().unwrap().to_owned();
    raw.put(
        &want_key,
        Body::full(payload.to_vec()),
        PutOptions::content_type("text/plain"),
    )
    .await
    .unwrap();

    // Complete upload via route.
    let completed: Value = tables
        .row_feature(
            RowFeatureOperation::new("Ticket", RowFeatureOp::CompleteUpload),
            None,
            RowFeatureRequest::new(&"t1")
                .unwrap()
                .with_file(first_id.clone()),
            Some(AttachmentBucket::Content(content.clone())),
        )
        .await
        .unwrap();
    assert_eq!(completed["state"], "ready");

    // 2. CaptionAttachment route sets and clears caption.
    let captioned: Value = tables
        .row_feature(
            RowFeatureOperation::new("Ticket", RowFeatureOp::CaptionAttachment),
            None,
            RowFeatureRequest::new(&"t1")
                .unwrap()
                .with_file(first_id.clone())
                .with_body(&json!({ "caption": "My caption" }))
                .unwrap(),
            None,
        )
        .await
        .unwrap();
    assert_eq!(captioned["caption"], "My caption");

    let cleared: Value = tables
        .row_feature(
            RowFeatureOperation::new("Ticket", RowFeatureOp::CaptionAttachment),
            None,
            RowFeatureRequest::new(&"t1")
                .unwrap()
                .with_file(first_id.clone())
                .with_body(&json!({ "caption": null }))
                .unwrap(),
            None,
        )
        .await
        .unwrap();
    assert!(cleared.get("caption").is_none());

    // 3. Second BeginUpload of same bytes on Note -> dedup hit: ready directly, no upload field, no extra signed PUT.
    let second: Value = tables
        .row_feature(
            RowFeatureOperation::new("Note", RowFeatureOp::BeginUpload),
            None,
            RowFeatureRequest::new(&"n1")
                .unwrap()
                .with_body(&json!({
                    "name": "reused.txt",
                    "mediaType": "text/plain",
                    "size": payload.len(),
                    "sha256": hash,
                    "caption": "reused",
                }))
                .unwrap(),
            Some(AttachmentBucket::Content(content.clone())),
        )
        .await
        .unwrap();
    assert_eq!(second["attachment"]["objectKey"], want_key);
    assert_eq!(second["attachment"]["state"], "ready");
    assert_eq!(second["attachment"]["extraction"], "pending");
    assert!(second["attachment"].get("expiresAt").is_none());
    assert!(second.get("upload").is_none());
    assert_eq!(raw.signed_puts(), vec![want_key.clone()]);
    let second_id = second["attachment"]["id"].as_str().unwrap().to_owned();

    // 4. Size mismatch does NOT skip upload signing.
    let bad_size = db
        .write(|conn| {
            let repos = Repositories::new(conn, &def)?;
            let att = repos.attachments()?;
            let input = BeginFile {
                to: RowRef::new("Ticket", "t1"),
                name: "bad.txt".into(),
                media_type: "text/plain".into(),
                size: payload.len() as u64 + 3,
                sha256: hash.clone(),
                caption: None,
            };
            superschematic_http_runtime::block_on(att.begin(&input, &content, None))
        })
        .unwrap();
    assert_eq!(bad_size.0.state, FileState::Pending);
    assert!(bad_size.1.is_some());
    let mismatch = db
        .write(|conn| {
            let repos = Repositories::new(conn, &def)?;
            let att = repos.attachments()?;
            let err = superschematic_http_runtime::block_on(
                att.complete(&FileRef::new("Ticket", &bad_size.0.id), &content),
            );
            Ok::<_, Error>(err)
        })
        .unwrap();
    assert!(matches!(mismatch, Err(Error::Refused(r)) if r.code == "mismatch"));

    // 5. Download signs GET on sha256/<hex>.
    let dl: Value = tables
        .row_feature(
            RowFeatureOperation::new("Note", RowFeatureOp::Download),
            None,
            RowFeatureRequest::new(&"n1")
                .unwrap()
                .with_file(second_id.clone()),
            Some(AttachmentBucket::Content(content.clone())),
        )
        .await
        .unwrap();
    assert!(dl["url"].as_str().unwrap().contains(&want_key));
    assert_eq!(raw.signed_gets(), vec![want_key.clone()]);

    // 6. Release refcounts across Ticket and Note before deleting object and preview.
    raw.put(
        &preview_object_of(&want_key),
        Body::full(b"preview".to_vec()),
        PutOptions::content_type("text/plain"),
    )
    .await
    .unwrap();
    db.write(|conn| {
        let repos = Repositories::new(conn, &def)?;
        repos
            .attachments()?
            .detach(&FileRef::new("Ticket", &first_id))?;
        let deleted = superschematic_http_runtime::block_on(
            repos.attachments()?.release(&want_key, &content),
        )?;
        assert!(!deleted);
        Ok::<_, Error>(())
    })
    .unwrap();
    assert!(raw.has_object(&want_key));

    db.write(|conn| {
        let repos = Repositories::new(conn, &def)?;
        repos
            .attachments()?
            .detach(&FileRef::new("Note", &second_id))?;
        let deleted = superschematic_http_runtime::block_on(
            repos.attachments()?.release(&want_key, &content),
        )?;
        assert!(deleted);
        Ok::<_, Error>(())
    })
    .unwrap();
    assert!(!raw.has_object(&want_key));
    assert!(!raw.has_object(&preview_object_of(&want_key)));

    // 7. Backlinks limit query parameter threads through route and rejects invalid limits with 422.
    for t in ["t1", "t2", "t3"] {
        tables
            .row_feature(
                RowFeatureOperation::new("Ticket", RowFeatureOp::AddReference),
                None,
                RowFeatureRequest::new(&t)
                    .unwrap()
                    .with_body(&json!({ "to": { "table": "Note", "key": "n1" }, "role": "about" }))
                    .unwrap(),
                None,
            )
            .await
            .unwrap();
    }
    let limited: Value = tables
        .row_feature(
            RowFeatureOperation::new("Note", RowFeatureOp::Backlinks),
            None,
            RowFeatureRequest::new(&"n1").unwrap().with_limit(Some(2)),
            None,
        )
        .await
        .unwrap();
    assert_eq!(limited["items"].as_array().unwrap().len(), 2);

    let invalid = tables
        .row_feature(
            RowFeatureOperation::new("Note", RowFeatureOp::Backlinks),
            None,
            RowFeatureRequest::new(&"n1").unwrap().with_limit(Some(0)),
            None,
        )
        .await
        .unwrap_err();
    assert_eq!(invalid.status, http::StatusCode::UNPROCESSABLE_ENTITY);

    // Silence unused ProcessingState import check.
    let _ = ProcessingState::Pending;
}
