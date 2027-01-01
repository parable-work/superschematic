//! End-to-end SQLite media sanitization, magic-byte verification, and
//! derivative pipeline tests (#933).

use std::collections::BTreeMap;
use std::pin::Pin;
use std::sync::{Arc, Mutex};
use std::task::{Context, Poll};

use async_trait::async_trait;
use aws_lc_rs::digest;
use serde_json::{json, Value};
use superschematic_http_runtime::bucket::{
    content_name, Body, Bucket, BucketError, Bytes, ContentBucket, ListOptions, Object, Page,
    PutOptions, PutResult, Reader, SignedUrlMethod, SignedUrlOptions, Stream,
};
use superschematic_http_runtime::orm::file_processing::{
    process_attachment, ProcessAttachmentMessage,
};
use superschematic_http_runtime::orm::rowfeatures::routes::{
    RowFeatureOp, RowFeatureOperation, RowFeatureRequest,
};
use superschematic_http_runtime::orm::rowfeatures::{
    derivative_object_of, preview_object_of, Attachment, AttachmentBucket, AttachmentBucketRef,
    BeginFile, FileOnto, FileRef, FileState, RowRef,
};
use superschematic_http_runtime::orm::sqlite::{rusqlite, Database, Repositories, Tables};
use superschematic_http_runtime::orm::{Definition, Error};
use superschematic_http_runtime::providers::{
    ExtractedText, FileInput, FileProcessor, InspectOptions, MediaMetadata, Preview,
    PreviewOptions, SanitizeOptions, SanitizeResult,
};

type BoxError = Box<dyn std::error::Error + Send + Sync>;

#[derive(Default)]
struct Held {
    objects: BTreeMap<String, (Vec<u8>, Option<String>)>,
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

    fn get_bytes(&self, name: &str) -> Option<Vec<u8>> {
        self.0
            .lock()
            .unwrap()
            .objects
            .get(name)
            .map(|v| v.0.clone())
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
        Ok(held.objects.get(name).map(|v| Self::object(name, v)))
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
            SignedUrlMethod::Put => Ok(format!("https://mem.example/{name}?method=PUT")),
            SignedUrlMethod::Get => {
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

fn png_header(width: u32, height: u32) -> Vec<u8> {
    let mut b = vec![
        0x89, b'P', b'N', b'G', 0x0d, 0x0a, 0x1a, 0x0a, 0, 0, 0, 13, b'I', b'H', b'D', b'R',
    ];
    b.extend_from_slice(&width.to_be_bytes());
    b.extend_from_slice(&height.to_be_bytes());
    b
}

fn jpeg_with_gps_exif(width: u16, height: u16) -> Vec<u8> {
    let exif = b"Exif\0\0MM\0*\0\0\0\x08GPSLatitude=37.7749,GPSLongitude=-122.4194";
    let app1_len = (exif.len() + 2) as u16;
    let mut out = vec![0xff, 0xd8, 0xff, 0xe1];
    out.extend_from_slice(&app1_len.to_be_bytes());
    out.extend_from_slice(exif);
    out.extend_from_slice(&[
        0xff,
        0xc0,
        0x00,
        0x0b,
        0x08,
        (height >> 8) as u8,
        height as u8,
        (width >> 8) as u8,
        width as u8,
        0x01,
        0x01,
        0x11,
        0x00,
        0xff,
        0xd9,
    ]);
    out
}

fn clean_jpeg(width: u16, height: u16) -> Vec<u8> {
    vec![
        0xff,
        0xd8,
        0xff,
        0xc0,
        0x00,
        0x0b,
        0x08,
        (height >> 8) as u8,
        height as u8,
        (width >> 8) as u8,
        width as u8,
        0x01,
        0x01,
        0x11,
        0x00,
        0xff,
        0xd9,
    ]
}

#[derive(Default)]
struct TestImageProcessor {
    decoded: Mutex<usize>,
    unstripped: bool,
}

impl TestImageProcessor {
    fn decoded_count(&self) -> usize {
        *self.decoded.lock().unwrap()
    }
}

#[async_trait]
impl FileProcessor for TestImageProcessor {
    fn media_types(&self) -> Vec<String> {
        vec!["image/*".to_string()]
    }

    async fn extract_text(&self, _file: &FileInput) -> Result<Option<ExtractedText>, BoxError> {
        Ok(None)
    }

    async fn preview(
        &self,
        _file: &FileInput,
        options: &PreviewOptions,
    ) -> Result<Option<Preview>, BoxError> {
        *self.decoded.lock().unwrap() += 1;
        let fmt = options.format.as_deref().unwrap_or("webp");
        let media_type = match fmt {
            "jpeg" => "image/jpeg",
            "png" => "image/png",
            _ => "image/webp",
        };
        Ok(Some(Preview {
            media_type: media_type.to_string(),
            bytes: format!("THUMB:{fmt}").into_bytes(),
            width: 8,
            height: 16,
        }))
    }

    async fn sanitize(
        &self,
        file: &FileInput,
        options: &SanitizeOptions,
    ) -> Result<Option<SanitizeResult>, BoxError> {
        *self.decoded.lock().unwrap() += 1;
        let bytes = if self.unstripped {
            file.bytes.clone()
        } else if options.strip_exif {
            clean_jpeg(8, 16)
        } else {
            clean_jpeg(16, 8)
        };
        let hash = sha256_hex(&bytes);
        Ok(Some(SanitizeResult {
            bytes,
            media_type: "image/jpeg".to_string(),
            sha256: hash,
            metadata: MediaMetadata {
                width: Some(8),
                height: Some(16),
                blurhash: Some("LEHV6nWB2yk8pyo0adR*.7kCMdnj".to_string()),
                duration_ms: None,
                sniffed_media_type: "image/jpeg".to_string(),
            },
            stripped_metadata: options.strip_exif && !self.unstripped,
        }))
    }

    async fn inspect(
        &self,
        _file: &FileInput,
        _options: &InspectOptions,
    ) -> Result<Option<MediaMetadata>, BoxError> {
        Ok(Some(MediaMetadata {
            width: Some(8),
            height: Some(16),
            blurhash: Some("LEHV6nWB2yk8pyo0adR*.7kCMdnj".to_string()),
            duration_ms: None,
            sniffed_media_type: "image/jpeg".to_string(),
        }))
    }
}

fn definition_json(async_queue: bool) -> String {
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
    let derivs = if async_queue {
        json!({
            "queue": "\"media_process\"",
            "queueName": "MediaProcess",
            "blurhash": true,
            "thumbnails": [
                { "name": "thumb", "maxWidth": 256, "maxHeight": 256, "format": "webp" },
                { "name": "preview", "maxWidth": 1024, "maxHeight": 1024, "format": "jpeg" }
            ]
        })
    } else {
        Value::Null
    };
    let holder = |table: &str, row: &str| {
        let mut obj = json!({
            "table": table,
            "row": row,
            "maxFileBytes": 10_485_760,
            "maxRowBytes": 52_428_800,
            "maxFiles": 10,
            "mediaTypes": ["image/*"],
            "released": "\"released\"",
            "mediaColumns": true,
            "verifyMagicBytes": true,
            "sanitize": {
                "stripExif": true,
                "rejectSvgScripts": true,
                "maxImagePixels": 25_000_000
            }
        });
        if !derivs.is_null() {
            obj["derivatives"] = derivs.clone();
        }
        obj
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
            table_def("Photo", "photo"),
            table_def("Album", "album")
        ],
        "attachments": {
            "holders": {
                "Photo": holder("\"photo_attachments\"", "\"photo\""),
                "Album": holder("\"album_attachments\"", "\"album\"")
            }
        }
    })
    .to_string()
}

struct TempDir(std::path::PathBuf);

impl TempDir {
    fn new() -> Self {
        let path = std::env::temp_dir().join(format!(
            "superschematic-media-{}-{}",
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

fn def_inline() -> Result<&'static Definition, Error> {
    static DEF: std::sync::OnceLock<Definition> = std::sync::OnceLock::new();
    Ok(DEF.get_or_init(|| Definition::parse(&definition_json(false)).expect("def")))
}

fn def_async() -> Result<&'static Definition, Error> {
    static DEF: std::sync::OnceLock<Definition> = std::sync::OnceLock::new();
    Ok(DEF.get_or_init(|| Definition::parse(&definition_json(true)).expect("def")))
}

fn open_db(async_queue: bool) -> (TempDir, Arc<Database>, &'static Definition, Tables) {
    let dir = TempDir::new();
    let path = dir.0.join("media.sqlite");
    let conn = rusqlite::Connection::open(&path).expect("sqlite");
    let uuid_default = "(lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)),2) || '-' || substr('89ab',abs(random())%4+1,1) || substr(hex(randomblob(2)),2) || '-' || hex(randomblob(6))))";
    let media_cols = |parent: &str| {
        format!(
            "\"id\" TEXT PRIMARY KEY DEFAULT {uuid_default}, \"{parent}\" TEXT NOT NULL REFERENCES \"{parent}\"(\"id\") ON DELETE CASCADE, \
             \"name\" TEXT NOT NULL, \"media_type\" TEXT NOT NULL, \"size\" INTEGER NOT NULL, \
             \"content_hash\" TEXT NOT NULL, \"object_key\" TEXT NOT NULL, \"caption\" TEXT, \
             \"state\" TEXT NOT NULL DEFAULT 'pending', \"uploaded_by\" TEXT, \
             \"uploaded_at\" TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')), \
             \"expires_at\" TEXT, \"filed_from\" TEXT, \"extraction\" TEXT NOT NULL DEFAULT 'none', \
             \"extracted_text\" TEXT, \"preview\" TEXT NOT NULL DEFAULT 'none', \"preview_object\" TEXT, \
             \"sniffed_media_type\" TEXT, \"width\" INTEGER, \"height\" INTEGER, \"blurhash\" TEXT, \
             \"sanitized\" INTEGER NOT NULL DEFAULT 0, \"derivatives\" TEXT"
        )
    };
    conn.execute_batch(&format!(
        "PRAGMA foreign_keys = ON;
         CREATE TABLE \"photo\" (\"id\" TEXT PRIMARY KEY);
         CREATE TABLE \"photo_attachments\" ({});
         CREATE TABLE \"album\" (\"id\" TEXT PRIMARY KEY);
         CREATE TABLE \"album_attachments\" ({});
         CREATE TABLE \"released\" (\"id\" INTEGER PRIMARY KEY AUTOINCREMENT, \"object_key\" TEXT NOT NULL, \"content_hash\" TEXT NOT NULL, \"reason\" TEXT NOT NULL, \"due_at\" TEXT);
         CREATE TABLE \"media_process\" (\"id\" INTEGER PRIMARY KEY AUTOINCREMENT, \"table_name\" TEXT NOT NULL, \"attachment_id\" TEXT NOT NULL, \"object_key\" TEXT NOT NULL, \"media_type\" TEXT NOT NULL);
         INSERT INTO \"photo\" (\"id\") VALUES ('p1');
         INSERT INTO \"album\" (\"id\") VALUES ('a1');",
        media_cols("photo"),
        media_cols("album"),
    ))
    .expect("ddl");
    drop(conn);
    let db = Arc::new(Database::open(&path).expect("open db"));
    let def_fn = if async_queue { def_async } else { def_inline };
    let def = def_fn().expect("def");
    let tables = Tables::new(db.clone(), def_fn);
    (dir, db, def, tables)
}

#[tokio::test]
async fn refuses_spoofed_content_type_scripted_svg_and_bomb_headers() {
    let (_dir, db, def, _tables) = open_db(false);
    let mem = Arc::new(MemBucket::default());
    let proc = Arc::new(TestImageProcessor::default());

    // 1. HTML spoofed as image/png -> 422 media_type_mismatch + object deleted.
    let html = b"<!DOCTYPE html><html><script>alert(1)</script></html>";
    let (b1, _) = db
        .write(|conn| {
            let repos = Repositories::new(conn, def)?;
            let att = repos.attachments()?;
            let input = BeginFile {
                to: RowRef::new("Photo", "p1"),
                name: "evil.png".to_string(),
                media_type: "image/png".to_string(),
                size: html.len() as u64,
                sha256: sha256_hex(html),
                caption: None,
            };
            superschematic_http_runtime::block_on(att.begin(
                &input,
                mem.as_ref() as &dyn Bucket,
                None,
            ))
        })
        .expect("begin html");
    mem.put(
        &b1.object_key,
        Body::from(html.to_vec()),
        PutOptions::default(),
    )
    .await
    .expect("put");
    let err = db
        .write(|conn| {
            let repos = Repositories::new(conn, def)?;
            let att = repos.attachments()?;
            Ok::<_, Error>(superschematic_http_runtime::block_on(
                att.complete_with_processor(
                    &FileRef::new("Photo", &b1.id),
                    mem.as_ref() as &dyn Bucket,
                    Some(proc.as_ref() as &dyn FileProcessor),
                ),
            ))
        })
        .expect("tx")
        .expect_err("expected mismatch");
    assert!(
        matches!(err, Error::Refused(ref r) if r.code == "media_type_mismatch" && r.status == 422)
    );
    assert!(!mem.has_object(&b1.object_key));

    // 2. Scripted SVG -> 422 media_type_mismatch + object deleted.
    let svg = b"<svg xmlns=\"http://www.w3.org/2000/svg\"><script>alert(1)</script></svg>";
    let (b2, _) = db
        .write(|conn| {
            let repos = Repositories::new(conn, def)?;
            let att = repos.attachments()?;
            let input = BeginFile {
                to: RowRef::new("Photo", "p1"),
                name: "xss.svg".to_string(),
                media_type: "image/svg+xml".to_string(),
                size: svg.len() as u64,
                sha256: sha256_hex(svg),
                caption: None,
            };
            superschematic_http_runtime::block_on(att.begin(
                &input,
                mem.as_ref() as &dyn Bucket,
                None,
            ))
        })
        .expect("begin svg");
    mem.put(
        &b2.object_key,
        Body::from(svg.to_vec()),
        PutOptions::default(),
    )
    .await
    .expect("put");
    let err = db
        .write(|conn| {
            let repos = Repositories::new(conn, def)?;
            let att = repos.attachments()?;
            Ok::<_, Error>(superschematic_http_runtime::block_on(
                att.complete_with_processor(
                    &FileRef::new("Photo", &b2.id),
                    mem.as_ref() as &dyn Bucket,
                    Some(proc.as_ref() as &dyn FileProcessor),
                ),
            ))
        })
        .expect("tx")
        .expect_err("expected svg mismatch");
    assert!(matches!(err, Error::Refused(ref r) if r.code == "media_type_mismatch"));
    assert!(!mem.has_object(&b2.object_key));

    // 3. 50000x50000 PNG bomb header -> 422 image_too_large BEFORE decode + object deleted.
    let bomb = png_header(50_000, 50_000);
    let (b3, _) = db
        .write(|conn| {
            let repos = Repositories::new(conn, def)?;
            let att = repos.attachments()?;
            let input = BeginFile {
                to: RowRef::new("Photo", "p1"),
                name: "bomb.png".to_string(),
                media_type: "image/png".to_string(),
                size: bomb.len() as u64,
                sha256: sha256_hex(&bomb),
                caption: None,
            };
            superschematic_http_runtime::block_on(att.begin(
                &input,
                mem.as_ref() as &dyn Bucket,
                None,
            ))
        })
        .expect("begin bomb");
    mem.put(&b3.object_key, Body::from(bomb), PutOptions::default())
        .await
        .expect("put");
    let err = db
        .write(|conn| {
            let repos = Repositories::new(conn, def)?;
            let att = repos.attachments()?;
            Ok::<_, Error>(superschematic_http_runtime::block_on(
                att.complete_with_processor(
                    &FileRef::new("Photo", &b3.id),
                    mem.as_ref() as &dyn Bucket,
                    Some(proc.as_ref() as &dyn FileProcessor),
                ),
            ))
        })
        .expect("tx")
        .expect_err("expected image_too_large");
    assert!(matches!(err, Error::Refused(ref r) if r.code == "image_too_large" && r.status == 422));
    assert_eq!(proc.decoded_count(), 0);
    assert!(!mem.has_object(&b3.object_key));

    // 4. Inline EXIF strip removes GPS EXIF bytes and deletes raw key.
    let raw_jpg = jpeg_with_gps_exif(16, 8);
    let (b4, _) = db
        .write(|conn| {
            let repos = Repositories::new(conn, def)?;
            let att = repos.attachments()?;
            let input = BeginFile {
                to: RowRef::new("Photo", "p1"),
                name: "gps.jpg".to_string(),
                media_type: "image/jpeg".to_string(),
                size: raw_jpg.len() as u64,
                sha256: sha256_hex(&raw_jpg),
                caption: None,
            };
            superschematic_http_runtime::block_on(att.begin(
                &input,
                mem.as_ref() as &dyn Bucket,
                None,
            ))
        })
        .expect("begin jpg");
    mem.put(&b4.object_key, Body::from(raw_jpg), PutOptions::default())
        .await
        .expect("put");
    let done = db
        .write(|conn| {
            let repos = Repositories::new(conn, def)?;
            let att = repos.attachments()?;
            superschematic_http_runtime::block_on(att.complete_with_processor(
                &FileRef::new("Photo", &b4.id),
                mem.as_ref() as &dyn Bucket,
                Some(proc.as_ref() as &dyn FileProcessor),
            ))
        })
        .expect("inline sanitize");
    assert_eq!(done.state, FileState::Ready);
    assert_eq!(done.sanitized, Some(true));
    assert_eq!(done.width, Some(8));
    assert_eq!(done.height, Some(16));
    assert_ne!(done.object_key, b4.object_key);
    assert!(!mem.has_object(&b4.object_key));
    let clean = mem.get_bytes(&done.object_key).expect("sanitized bytes");
    let clean_str = String::from_utf8_lossy(&clean);
    assert!(!clean_str.contains("Exif"));
    assert!(!clean_str.contains("GPSLatitude"));
}

fn upload_content(
    db: &Database,
    def: &'static Definition,
    bucket: &ContentBucket,
    to: RowRef,
    bytes: &[u8],
    processor: Option<&dyn FileProcessor>,
) -> Result<Attachment, Error> {
    let input = BeginFile {
        to,
        name: "photo.jpg".into(),
        media_type: "image/jpeg".into(),
        size: bytes.len() as u64,
        sha256: sha256_hex(bytes),
        caption: None,
    };
    db.write(|conn| {
        let repos = Repositories::new(conn, def)?;
        let att = repos.attachments()?;
        superschematic_http_runtime::block_on(async {
            let (file, _) = att.begin(&input, bucket, None).await?;
            bucket
                .raw()
                .put(
                    &file.object_key,
                    Body::full(bytes.to_vec()),
                    PutOptions::default(),
                )
                .await
                .expect("put");
            // Commit the cleanup of a refused upload.
            Ok::<_, Error>(
                att.complete_with_processor(
                    &FileRef::new(&file.table, &file.id),
                    bucket,
                    processor,
                )
                .await,
            )
        })
    })?
}

fn process_upload<'b>(
    db: &Database,
    def: &'static Definition,
    bucket: impl Into<AttachmentBucketRef<'b>>,
    file: &Attachment,
    processors: &[Arc<dyn FileProcessor>],
) -> Result<Attachment, Error> {
    let message = ProcessAttachmentMessage {
        table_name: file.table.clone(),
        attachment_id: file.id.clone(),
        object_key: file.object_key.clone(),
        media_type: file.media_type.clone(),
    };
    db.write(|conn| {
        let repos = Repositories::new(conn, def)?;
        let att = repos.attachments()?;
        superschematic_http_runtime::block_on(process_attachment(
            &att, &message, bucket, processors, None,
        ))
    })
}

#[tokio::test]
async fn queued_sanitization_preserves_shared_uploads_and_uses_content_names() {
    let (_dir, db, def, _) = open_db(true);
    let mem = Arc::new(MemBucket::default());
    let bucket = ContentBucket::new(mem.clone(), 0);
    let bytes = jpeg_with_gps_exif(16, 8);
    let photo =
        upload_content(&db, def, &bucket, RowRef::new("Photo", "p1"), &bytes, None).unwrap();
    let album =
        upload_content(&db, def, &bucket, RowRef::new("Album", "a1"), &bytes, None).unwrap();
    assert_eq!(photo.state, FileState::Processing);
    assert_eq!(photo.object_key, album.object_key);
    let readers: Vec<Arc<dyn FileProcessor>> = vec![
        Arc::new(TestImageProcessor {
            unstripped: true,
            ..Default::default()
        }),
        Arc::new(TestImageProcessor::default()),
    ];
    let clean = clean_jpeg(8, 16);
    let key = content_name(&sha256_hex(&clean)).unwrap();
    let first = process_upload(&db, def, &bucket, &photo, &readers).unwrap();
    assert_eq!(first.state, FileState::Ready);
    assert_eq!(first.sanitized, Some(true));
    assert_eq!(first.object_key, key);
    assert_eq!(first.content_hash, sha256_hex(&clean));
    assert_eq!(mem.get_bytes(&key).unwrap(), clean);
    assert_eq!(mem.get_bytes(&photo.object_key).unwrap(), bytes);
    assert!(mem.has_object(&derivative_object_of(&key, "thumb", "webp")));

    // A stale message cannot finish the row. The valid message still
    // needs the upload even though the sanitizer already wrote its output.
    let mut stale = album.clone();
    stale.id = uuid::Uuid::new_v4().to_string();
    assert!(matches!(
        process_upload(&db, def, &bucket, &stale, &readers),
        Err(Error::NotFound(_))
    ));
    assert!(mem.has_object(&album.object_key));

    // Existing workers pass only the plain bucket beneath the content bucket.
    let second = process_upload(&db, def, mem.as_ref(), &album, &readers).unwrap();
    assert_eq!(second.state, FileState::Ready);
    assert_eq!(second.object_key, key);
    assert!(!mem.has_object(&photo.object_key));

    // Already clean bytes retain their key and are safe to serve.
    let same = upload_content(&db, def, &bucket, RowRef::new("Photo", "p1"), &clean, None).unwrap();
    let done = process_upload(&db, def, &bucket, &same, &readers).unwrap();
    assert_eq!(done.sanitized, Some(true));
    assert_eq!(done.object_key, same.object_key);
    assert_eq!(mem.get_bytes(&key).unwrap(), clean);
}

#[tokio::test]
async fn strip_exif_requires_a_safe_result_and_discards_only_unused_bytes() {
    let mem = Arc::new(MemBucket::default());
    let bucket = ContentBucket::new(mem.clone(), 0);
    let bytes = jpeg_with_gps_exif(16, 8);
    let raw = content_name(&sha256_hex(&bytes)).unwrap();
    let unsafe_reader: Arc<dyn FileProcessor> = Arc::new(TestImageProcessor {
        unstripped: true,
        ..Default::default()
    });
    let photo = RowRef::new("Photo", "p1");
    let (_dir, db, def, _) = open_db(false);
    let err = upload_content(
        &db,
        def,
        &bucket,
        photo.clone(),
        &bytes,
        Some(unsafe_reader.as_ref()),
    )
    .expect_err("an inline upload must not publish unstripped bytes");
    assert!(matches!(err, Error::Refused(ref r) if r.code == "sanitize_failed" && r.status == 422));
    assert!(!mem.has_object(&raw));

    let (_dir, db, def, _) = open_db(true);
    let first = upload_content(&db, def, &bucket, photo.clone(), &bytes, None).unwrap();
    let second = upload_content(&db, def, &bucket, photo, &bytes, None).unwrap();
    let readers = [unsafe_reader];
    let failed = process_upload(&db, def, &bucket, &first, &readers).unwrap();
    assert_eq!(failed.state, FileState::Failed);
    assert_ne!(failed.sanitized, Some(true));
    assert!(failed.derivatives.is_none());
    assert_eq!(mem.get_bytes(&raw).unwrap(), bytes);
    let failed = process_upload(&db, def, &bucket, &second, &readers).unwrap();
    assert_eq!(failed.state, FileState::Failed);
    assert!(!mem.has_object(&raw));
}

#[tokio::test]
async fn async_derivatives_409_variant_file_preservation_and_last_release_gc() {
    let (_dir, db, def, tables) = open_db(true);
    let mem = Arc::new(MemBucket::default());
    let proc: Arc<dyn FileProcessor> = Arc::new(TestImageProcessor::default());

    let raw_jpg = jpeg_with_gps_exif(16, 8);
    let (began, _) = db
        .write(|conn| {
            let repos = Repositories::new(conn, def)?;
            let att = repos.attachments()?;
            let input = BeginFile {
                to: RowRef::new("Photo", "p1"),
                name: "vacation.jpg".to_string(),
                media_type: "image/jpeg".to_string(),
                size: raw_jpg.len() as u64,
                sha256: sha256_hex(&raw_jpg),
                caption: None,
            };
            superschematic_http_runtime::block_on(att.begin(
                &input,
                mem.as_ref() as &dyn Bucket,
                None,
            ))
        })
        .expect("begin");
    mem.put(
        &began.object_key,
        Body::from(raw_jpg),
        PutOptions::default(),
    )
    .await
    .expect("put");

    // Complete stages state='processing' and enqueues into media_process.
    let staged = db
        .write(|conn| {
            let repos = Repositories::new(conn, def)?;
            let att = repos.attachments()?;
            superschematic_http_runtime::block_on(att.complete(
                &FileRef::new("Photo", &began.id),
                mem.as_ref() as &dyn Bucket,
            ))
        })
        .expect("complete processing");
    assert_eq!(staged.state, FileState::Processing);

    // Download via RowFeatureOperation returns HTTP 409 attachment_processing and never signs raw key.
    let dl_err = tables
        .row_feature(
            RowFeatureOperation::new("Photo", RowFeatureOp::Download),
            None,
            RowFeatureRequest::new(&"p1")
                .unwrap()
                .with_file(began.id.clone()),
            Some(AttachmentBucket::Plain(mem.clone())),
        )
        .await
        .expect_err("expected 409 while processing");
    assert_eq!(dl_err.status, 409);
    assert_eq!(dl_err.code, "attachment_processing");
    assert!(mem.signed_gets().is_empty());

    // Worker processes the queued message.
    let ready = process_upload(&db, def, mem.as_ref(), &began, std::slice::from_ref(&proc))
        .expect("process_attachment");
    assert_eq!(ready.state, FileState::Ready);
    assert_eq!(ready.sanitized, Some(true));
    assert_eq!(ready.width, Some(8));
    assert_eq!(ready.height, Some(16));
    assert_eq!(
        ready.blurhash.as_deref(),
        Some("LEHV6nWB2yk8pyo0adR*.7kCMdnj")
    );
    let thumb_key = derivative_object_of(&ready.object_key, "thumb", "webp");
    let preview_key = derivative_object_of(&ready.object_key, "preview", "jpeg");
    assert_eq!(
        ready
            .derivatives
            .as_ref()
            .and_then(|d| d.get("thumb"))
            .map(|d| d.key.as_str()),
        Some(thumb_key.as_str())
    );
    assert!(!mem.has_object(&began.object_key));

    // ?variant=thumb signs the thumb derivative key via RowFeatureOperation.
    let dl_val: Value = tables
        .row_feature(
            RowFeatureOperation::new("Photo", RowFeatureOp::Download),
            None,
            RowFeatureRequest::new(&"p1")
                .unwrap()
                .with_file(ready.id.clone())
                .with_variant(Some("thumb".to_string())),
            Some(AttachmentBucket::Plain(mem.clone())),
        )
        .await
        .expect("download thumb");
    assert_eq!(dl_val["variant"], json!("thumb"));
    assert!(dl_val["url"].as_str().unwrap().contains(&thumb_key));

    // Filing onto Album preserves width, height, blurhash, derivatives.
    let filed = db
        .write(|conn| {
            let repos = Repositories::new(conn, def)?;
            let att = repos.attachments()?;
            att.file(&FileOnto {
                file: FileRef::new("Photo", &ready.id),
                to: RowRef::new("Album", "a1"),
                role: None,
                r#move: false,
            })
        })
        .expect("file onto album");
    assert_eq!(filed.width, Some(8));
    assert_eq!(filed.height, Some(16));
    assert_eq!(
        filed.blurhash.as_deref(),
        Some("LEHV6nWB2yk8pyo0adR*.7kCMdnj")
    );
    assert_eq!(
        filed
            .derivatives
            .as_ref()
            .and_then(|d| d.get("thumb"))
            .map(|d| d.key.as_str()),
        Some(thumb_key.as_str())
    );

    let legacy_preview = preview_object_of(&ready.object_key);
    mem.put(
        &legacy_preview,
        Body::from(vec![1u8, 2, 3]),
        PutOptions::default(),
    )
    .await
    .expect("put legacy preview");

    // Detach first row + release -> still referenced by Album -> nothing deleted.
    let rel1 = db
        .write(|conn| {
            let repos = Repositories::new(conn, def)?;
            let att = repos.attachments()?;
            att.detach(&FileRef::new("Photo", &ready.id))?;
            superschematic_http_runtime::block_on(
                att.release(&ready.object_key, mem.as_ref() as &dyn Bucket),
            )
        })
        .expect("rel1");
    assert!(!rel1);
    assert!(mem.has_object(&ready.object_key));
    assert!(mem.has_object(&thumb_key));
    assert!(mem.has_object(&preview_key));

    // Detach second row + release -> last reference gone -> original + preview + derivatives GC'd.
    let rel2 = db
        .write(|conn| {
            let repos = Repositories::new(conn, def)?;
            let att = repos.attachments()?;
            att.detach(&FileRef::new("Album", &filed.id))?;
            superschematic_http_runtime::block_on(
                att.release(&ready.object_key, mem.as_ref() as &dyn Bucket),
            )
        })
        .expect("rel2");
    assert!(rel2);
    assert!(!mem.has_object(&ready.object_key));
    assert!(!mem.has_object(&legacy_preview));
    assert!(!mem.has_object(&thumb_key));
    assert!(!mem.has_object(&preview_key));
}
