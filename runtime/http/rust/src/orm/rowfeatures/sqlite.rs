//! References and attachments on a SQLite file (D154, D182, #611): the
//! Postgres members' statements in SQLite's words, run on the connection
//! the repositories were opened over, in the caller's transaction, which
//! a write that locks opens with `TransactionBehavior::Immediate`, as any
//! write of more than one statement there does. The trigger of a target's
//! table clears the references to a row it deletes, and the trigger of a
//! file's table releases an object no file of it names, whatever writes
//! the rows, as on Postgres.
//!
//! The members that read and write the database alone answer at once, as
//! the SQLite repositories do. Those that reach a bucket too (`begin`,
//! `complete`, `download`, `release`) are async, since a bucket answers
//! over the network: the database's statements run when first polled, on
//! the connection, and the bucket's call is awaited after them. On a
//! blocking thread of tokio, block on one with its runtime's handle.

use std::collections::HashSet;
use std::future::Future;
use std::pin::pin;
use std::task::{Context, Poll, Waker};
use std::time::Duration;

use rusqlite::params_from_iter;
use rusqlite::types::{Value as SqlValue, ValueRef};
use serde_json::{json, Value};

use super::shared::{
    capture_limit_for, check_uploaded_bytes, content_held, delete_object_keys, holder_needs_media,
    key_batches, key_field, keys_of, read_upload, resolve_variant_key, run_media_completion,
    scoped_by_tenant, sign_download_key, sign_upload, upload, wake_files_search, AttachmentsIn,
    BeginFile, FileOnto, ReferencesIn, RowHost, Sql,
};
use super::{
    Attachment, AttachmentBucketRef, AttachmentsHolder, Backlinks, Download, FileRef,
    FinishProcessingInput, PendingFile, Processed, ProcessingKind, Reference, RowRef,
    RowReferencesDefinition, Upload,
};
use crate::orm::sqlite::{failure, Repositories};
use crate::orm::{AccessCaller, Error, FindOptions, Values};
use crate::providers::FileProcessor;

/// The SQLite repositories as the members' host.
pub(super) struct SqliteHost<'r, 'a> {
    repositories: &'r Repositories<'a>,
}

/// A JSON value as SQLite binds it: a string its text, a number an
/// integer or a real, a boolean 1 or 0, null NULL, and a list or an object
/// its JSON text.
fn bind(value: &Value) -> SqlValue {
    match value {
        Value::Null => SqlValue::Null,
        Value::Bool(b) => SqlValue::Integer(i64::from(*b)),
        Value::Number(n) => match (n.as_i64(), n.as_f64()) {
            (Some(i), _) => SqlValue::Integer(i),
            (None, Some(x)) => SqlValue::Real(x),
            _ => SqlValue::Text(n.to_string()),
        },
        Value::String(text) => SqlValue::Text(text.clone()),
        other => SqlValue::Text(other.to_string()),
    }
}

/// A cell as JSON: text a string, an integer or a real a number, NULL
/// null.
fn cell(value: ValueRef<'_>) -> Result<Value, String> {
    Ok(match value {
        ValueRef::Null => Value::Null,
        ValueRef::Integer(i) => Value::from(i),
        ValueRef::Real(x) => Value::from(x),
        ValueRef::Text(text) => Value::String(
            std::str::from_utf8(text)
                .map_err(|err| err.to_string())?
                .to_owned(),
        ),
        ValueRef::Blob(_) => return Err("a blob is no value a row feature reads".to_owned()),
    })
}

impl RowHost for SqliteHost<'_, '_> {
    fn sql(&self) -> Sql {
        Sql::SQLITE
    }

    fn tenant_scoped(&self, table: &str) -> bool {
        scoped_by_tenant(self.repositories.definition(), table)
    }

    fn references(&self) -> Option<&RowReferencesDefinition> {
        self.repositories.definition().references.as_ref()
    }

    async fn query(&self, sql: &str, args: &[Value]) -> Result<Vec<Vec<Value>>, Error> {
        if let Some(trace) = self.repositories.session().trace {
            trace(sql);
        }
        let connection = self.repositories.connection();
        let mut prepared = connection
            .prepare_cached(sql)
            .map_err(|err| failure(sql, &err))?;
        let columns = prepared.column_count();
        let mut rows = prepared
            .query(params_from_iter(args.iter().map(bind)))
            .map_err(|err| failure(sql, &err))?;
        let mut out = Vec::new();
        while let Some(row) = rows.next().map_err(|err| failure(sql, &err))? {
            let mut cells = Vec::with_capacity(columns);
            for i in 0..columns {
                let value = row.get_ref(i).map_err(|err| failure(sql, &err))?;
                cells.push(cell(value).map_err(|err| Error::Definition(format!("{sql}: {err}")))?);
            }
            out.push(cells);
        }
        Ok(out)
    }

    async fn execute(&self, sql: &str, args: &[Value]) -> Result<u64, Error> {
        if let Some(trace) = self.repositories.session().trace {
            trace(sql);
        }
        let changed = self
            .repositories
            .connection()
            .prepare_cached(sql)
            .and_then(|mut prepared| prepared.execute(params_from_iter(args.iter().map(bind))))
            .map_err(|err| failure(sql, &err))?;
        Ok(changed as u64)
    }

    fn in_transaction(&self) -> bool {
        !self.repositories.connection().is_autocommit()
    }

    async fn visible_keys(&self, table: &str, keys: &[String]) -> Result<HashSet<String>, Error> {
        let key = key_field(self.repositories.definition(), table)?;
        let mut seen = HashSet::new();
        for (filter, limit) in key_batches(key, keys) {
            let options = FindOptions {
                limit: Some(limit),
                skip_count: true,
                ..FindOptions::default()
            };
            let found = self
                .repositories
                .table(table)?
                .find_many(Some(&filter), &options)?;
            seen.extend(keys_of(key, &found.rows));
        }
        Ok(seen)
    }

    async fn sees(&self, table: &str, key: &str) -> Result<bool, Error> {
        let column = key_field(self.repositories.definition(), table)?;
        let filter = Values::from_iter([(column.to_owned(), json!({ "eq": key }))]);
        Ok(self.repositories.table(table)?.count(Some(&filter))? > 0)
    }

    async fn require_write(&self, table: &str, key: &str) -> Result<(), Error> {
        self.repositories
            .table(table)?
            .reach(&Value::from(key), true)
    }

    fn files_changed(&self, table: &str) {
        wake_files_search(self.repositories.definition(), table);
    }

    fn user(&self) -> Option<&str> {
        self.repositories.session().user.as_deref()
    }

    fn subject(&self) -> Option<&str> {
        self.repositories
            .session()
            .access
            .as_ref()
            .and_then(|a| a.subject.as_deref())
    }

    fn caller(&self) -> Option<&AccessCaller> {
        self.repositories.session().access.as_ref()
    }

    fn tenant(&self) -> Option<&str> {
        self.repositories
            .session()
            .tenant
            .as_ref()
            .map(crate::tenancy::TenantContext::tenant_id)
    }

    fn system_bypass(&self) -> bool {
        self.repositories.session().system_bypass
    }
}

/// Runs work whose statements run on a SQLite connection, which never
/// waits.
pub(in crate::orm) fn now<T>(work: impl Future<Output = Result<T, Error>>) -> Result<T, Error> {
    let mut work = pin!(work);
    match work.as_mut().poll(&mut Context::from_waker(Waker::noop())) {
        Poll::Ready(out) => out,
        Poll::Pending => Err(Error::Database(
            "the SQLite repository waited, which it never does".to_owned(),
        )),
    }
}

// ---- references ----

/// The reference operations of SQLite repositories whose database
/// declares `@references` or Comments (`Repositories::references`), the
/// Postgres `References`' on a connection: each answers at once.
pub struct References<'r, 'a>(ReferencesIn<'a, SqliteHost<'r, 'a>>);

impl<'r, 'a> References<'r, 'a> {
    pub(in crate::orm) fn new(repositories: &'r Repositories<'a>) -> Result<Self, Error> {
        let definition = repositories.definition().references.as_ref();
        ReferencesIn::new(SqliteHost { repositories }, definition).map(Self)
    }

    /// Makes `from` point at `to` with `role` (`""` for none), once per
    /// target and role; answers the reference, the one there when it was
    /// there. A reader who sees neither row is told the same of each: it
    /// is not there. In the caller's transaction.
    pub fn add(&self, from: &RowRef, to: &RowRef, role: &str) -> Result<Reference, Error> {
        now(self.0.add(from, to, role))
    }

    /// Stops `from` pointing at `to` with `role`, or with any role but
    /// [`DOCUMENT_ROLE`](super::DOCUMENT_ROLE) when `role` is `None`;
    /// answers how many it removed.
    pub fn remove(&self, from: &RowRef, to: &RowRef, role: Option<&str>) -> Result<u64, Error> {
        now(self.0.remove(from, to, role))
    }

    /// The references `row` holds, oldest first, each to a row the reader
    /// can read: a target the reader cannot read is left out.
    pub fn of(&self, row: &RowRef) -> Result<Vec<Reference>, Error> {
        now(self.0.of(row))
    }

    /// The rows that point at `row`, across every table, each one the
    /// reader can read, most recent first, at most `limit` (100 unless
    /// set). Only the owner of a row whose audience is not everyone hears
    /// how many rows they cannot see point at it (D156).
    pub fn referenced_by(&self, row: &RowRef, limit: Option<u32>) -> Result<Backlinks, Error> {
        now(self.0.referenced_by(row, limit))
    }
}

// ---- attachments ----

/// The attachment operations of SQLite repositories whose database
/// declares `@attachments` (`Repositories::attachments`), the Postgres
/// `Attachments`' on a connection.
pub struct Attachments<'r, 'a>(AttachmentsIn<'a, SqliteHost<'r, 'a>>);

impl<'r, 'a> Attachments<'r, 'a> {
    pub(in crate::orm) fn new(repositories: &'r Repositories<'a>) -> Result<Self, Error> {
        let definition = repositories.definition().attachments.as_ref();
        AttachmentsIn::new(SqliteHost { repositories }, definition).map(Self)
    }

    /// Starts an upload of a file to its row: the file, written in the
    /// caller's transaction when first polled, and a URL the bucket signs,
    /// which the browser PUTs the bytes to until `expires_in` (an hour
    /// unless set). Over a [`crate::bucket::ContentBucket`] (D142), objects
    /// are named `sha256/<hex>`; when the bucket already holds the hash with
    /// matching size, the file is marked ready directly and the returned
    /// upload is `None`.
    pub async fn begin<'b>(
        &self,
        input: &BeginFile,
        bucket: impl Into<AttachmentBucketRef<'b>>,
        expires_in: Option<Duration>,
    ) -> Result<(Attachment, Option<Upload>), Error> {
        let bucket = bucket.into();
        let prepared = now(self
            .0
            .prepare_begin(input, bucket.content().is_some(), expires_in))?;
        if let Some(content) = bucket.content() {
            let needs_media = holder_needs_media(prepared.holder);
            if !needs_media
                && content_held(content, &input.sha256, &prepared.object_key, input.size).await?
            {
                let attachment = now(self.0.insert_ready(input, &prepared))?;
                return Ok((attachment, None));
            }
        }
        let attachment = now(self.0.insert_pending(input, &prepared))?;
        let url = sign_upload(bucket.raw(), &attachment, prepared.seconds).await?;
        Ok((
            attachment,
            Some(upload(url, &input.media_type, prepared.expires_at)),
        ))
    }

    /// Returns the `@attachments` holder policy for `table`, if declared (#933).
    pub fn holder(&self, table: &str) -> Option<&AttachmentsHolder> {
        self.0.holder_for(table)
    }

    /// Checks an upload's bytes, read back from the bucket, against size,
    /// SHA-256, magic bytes, and pixel caps (#933), and makes the file ready
    /// or stages it as `processing`.
    pub async fn complete<'b>(
        &self,
        file: &FileRef,
        bucket: impl Into<AttachmentBucketRef<'b>>,
    ) -> Result<Attachment, Error> {
        self.complete_with_processor(file, bucket, None).await
    }

    /// Completes an upload with an optional [`FileProcessor`] for inline
    /// sanitization and derivative generation (#933).
    pub async fn complete_with_processor<'b>(
        &self,
        file: &FileRef,
        bucket: impl Into<AttachmentBucketRef<'b>>,
        processor: Option<&dyn FileProcessor>,
    ) -> Result<Attachment, Error> {
        let bucket = bucket.into();
        let (holder, found) = now(self.0.pending_upload(file))?;
        let capture = capture_limit_for(holder, &found, processor.is_some());
        let uploaded = read_upload(bucket.raw(), &found, capture).await?;
        if let Err(err) = check_uploaded_bytes(file, holder, &found, &uploaded) {
            now(self.0.delete_pending_row(file, holder, &found))?;
            if matches!(&err, Error::Refused(r) if r.code == "media_type_mismatch" || r.code == "image_too_large")
                && now(self.0.object_refs(&found.object_key))? == 0
            {
                let _ = bucket.raw().delete(&found.object_key).await;
            }
            return Err(err);
        }
        let outcome = run_media_completion(holder, &found, &uploaded, bucket, processor).await?;
        let completed = now(self.0.apply_completion(file, holder, &found, &outcome))?;
        if let Some(old_key) = &outcome.replaced_object_key {
            if now(self.0.object_refs(old_key))? == 0 {
                let _ = bucket.raw().delete(old_key).await;
            }
        }
        Ok(completed)
    }

    /// Transitions a `processing` attachment to `ready` or `failed` (#933).
    pub fn finish_processing(&self, input: &FinishProcessingInput) -> Result<Attachment, Error> {
        now(self.0.finish_processing(input))
    }

    /// The ready files of `row`, oldest first.
    pub fn list(&self, row: &RowRef) -> Result<Vec<Attachment>, Error> {
        now(self.0.list(row))
    }

    /// One file of a table's row.
    pub fn get(&self, file: &FileRef) -> Result<Attachment, Error> {
        now(self.0.get(file))
    }

    /// A URL that downloads the file's bytes until it expires (an hour
    /// unless set), and the file, whose preview this first view asks.
    pub async fn download<'b>(
        &self,
        file: &FileRef,
        bucket: impl Into<AttachmentBucketRef<'b>>,
        expires_in: Option<Duration>,
    ) -> Result<Download, Error> {
        self.download_variant(file, bucket, None, expires_in).await
    }

    /// Signs a download URL for either the original file or a named
    /// derivative variant (`?variant=thumb|preview`, #933). Refuses
    /// `processing` attachments with HTTP 409 `attachment_processing`.
    pub async fn download_variant<'b>(
        &self,
        file: &FileRef,
        bucket: impl Into<AttachmentBucketRef<'b>>,
        variant: Option<&str>,
        expires_in: Option<Duration>,
    ) -> Result<Download, Error> {
        let (holder, found) = now(self.0.ready(file))?;
        let (target_key, signed_variant) = resolve_variant_key(&found, variant)?;
        let (url, expires_at) =
            sign_download_key(bucket.into().raw(), &found.id, &target_key, expires_in).await?;
        let attachment = now(self.0.viewed(holder, file, found))?;
        Ok(Download {
            url,
            expires_at,
            attachment,
            variant: signed_variant,
        })
    }

    /// Sets the file's caption, or clears it with `None`.
    pub fn caption(&self, file: &FileRef, caption: Option<&str>) -> Result<Attachment, Error> {
        now(self.0.caption(file, caption))
    }

    /// Removes the file from its row; its object is released once no file
    /// names it.
    pub fn detach(&self, file: &FileRef) -> Result<(), Error> {
        now(self.0.detach(file))
    }

    /// Files the file onto another row, which may be of another table,
    /// with no second upload: a copy that names the same object, or with
    /// `move` the file itself. When the file's table keeps references that
    /// may point at the other row's table, its row then points at it, with
    /// `role` (`filed` unless set). In the caller's transaction.
    pub fn file(&self, input: &FileOnto) -> Result<Attachment, Error> {
        now(self.0.file(input))
    }

    /// A released message's work: the uploads never completed that named
    /// the object removed, in the caller's transaction when first polled,
    /// and the object and its preview's deleted from the bucket once no
    /// file names it. Answers whether it deleted the object.
    pub async fn release<'b>(
        &self,
        object_key: &str,
        bucket: impl Into<AttachmentBucketRef<'b>>,
    ) -> Result<bool, Error> {
        if !now(self.0.release_rows(object_key))? {
            return Ok(false);
        }
        let keys = self.0.objects_of(object_key);
        delete_object_keys(bucket.into().raw(), &keys).await?;
        Ok(true)
    }

    /// The objects whose extraction or preview a processor has yet to
    /// make, each once, oldest first, at most `limit` (100 unless set).
    /// Under the system bypass with no tenant, a tenant-scoped table's
    /// files of every tenant are read, each object once per tenant, with
    /// `tenant_id` naming the tenant (#1080).
    pub fn pending(
        &self,
        kind: ProcessingKind,
        limit: Option<u32>,
    ) -> Result<Vec<PendingFile>, Error> {
        now(self.0.pending(kind, limit))
    }

    /// Records what a file processor made of an object on every file of
    /// the active tenant that names it; answers how many.
    pub fn processed(
        &self,
        object_key: &str,
        extraction: Option<&Processed>,
        preview: Option<&Processed>,
    ) -> Result<u64, Error> {
        now(self.0.processed(object_key, None, extraction, preview))
    }

    /// [`Self::processed`] on the files of `tenant_id`, a tenant `pending`
    /// named under the system bypass (#1080): the session holds that
    /// tenant or the bypass.
    pub fn processed_in_tenant(
        &self,
        tenant_id: &str,
        object_key: &str,
        extraction: Option<&Processed>,
        preview: Option<&Processed>,
    ) -> Result<u64, Error> {
        now(self
            .0
            .processed(object_key, Some(tenant_id), extraction, preview))
    }
}
