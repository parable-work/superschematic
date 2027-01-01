//! The file processor's pass (D154, D159, D185, #603): the twin of the
//! TypeScript runtime's `processFiles`
//! (`runtime/http/typescript/src/file-processing.ts`) and of the Go
//! runtime's `fileprocessing.Process`.
//!
//! Attachments' `pending` and `processed` are its seam. An upload's
//! `complete` asks a file's text (extraction pending), and a file's first
//! view (`download`) asks its preview (preview pending). [`process_files`]
//! takes what is pending, oldest first, reads each object's bytes from the
//! bucket, and hands them to the file processors the environment's `files`
//! slots name, in slot order: the first that reads the media type and
//! answers wins. The text is recorded as the file's `extracted_text` on
//! every file that names the object, which search's triggers hear and
//! index with its row (D155). The preview is put beside the object, at
//! [`preview_object_of`], and recorded as the file's preview.
//!
//! A file is recorded failed, so it is not asked again, when no processor
//! reads it, when it holds more than `max_bytes`, when its object is gone,
//! or when a processor fails on it. The reason is logged, `a file was not
//! processed`, without the file's bytes or text. A pass does not retry a
//! file within itself, as the TypeScript pass does not: a processor that
//! fails once ends the file failed. An error of the database's, listing
//! what is pending or recording a failure, is the pass's own, which its
//! caller's job or worker retries.
//!
//! With tenancy, repositories scoped to a tenant take that tenant's files.
//! Repositories under the system bypass (`as_system`), as a job's pass
//! runs, read every tenant's pending files, and each file's result is
//! recorded on that file's tenant's rows alone (#1080).
//!
//! It runs within its caller's invocation, a job's or a worker's, over the
//! repositories' `attachments()` on Postgres or on a SQLite file, in the
//! caller's transaction or none:
//!
//! ```ignore
//! let orm = Repositories::new(&client)?;
//! let run = process_files(&orm.attachments()?, &FileProcessingOptions::new(&providers, bucket.as_ref())).await?;
//! ```

use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};

use super::rowfeatures::media_sniff::{
    read_image_dimensions, sniff_media_type, DEFAULT_MAX_IMAGE_PIXELS,
};
use super::rowfeatures::{
    derivative_object_of, preview_object_of, Attachment, AttachmentBucketRef, AttachmentDerivative,
    AttachmentsHolder, FileState, FinishProcessingInput, PendingFile, Processed, ProcessingKind,
    ProcessingState, ROW_FEATURE_STATUS,
};
use super::Error;
use crate::bucket::{content_name, Body, Bucket, BucketError, PutOptions, CONTENT_PREFIX};
use crate::providers::{
    reads_media_type, FileInput, FileProcessor, InspectOptions, PreviewOptions, Providers,
    RuntimeInterface, SanitizeOptions,
};

/// The largest object a pass reads unless set: 25 MiB.
pub const DEFAULT_PROCESS_MAX_BYTES: u64 = 25 * 1024 * 1024;

/// How many objects of each kind one pass takes unless set.
pub const DEFAULT_PROCESS_LIMIT: u32 = 20;

/// How large a preview may be unless set: 320 by 160.
pub fn default_preview() -> PreviewOptions {
    PreviewOptions {
        max_width: Some(320),
        max_height: Some(160),
        format: None,
    }
}

/// What a pass reads and records of the attachments: the repositories'
/// `attachments()`, on Postgres or on a SQLite file.
#[allow(async_fn_in_trait)]
pub trait PendingFiles {
    /// The objects whose extraction or preview a processor has yet to
    /// make, each once, oldest first, at most `limit`.
    async fn pending(&self, kind: ProcessingKind, limit: u32) -> Result<Vec<PendingFile>, Error>;

    /// Records what a processor made of an object, on every file that
    /// names it.
    async fn processed(
        &self,
        object_key: &str,
        extraction: Option<&Processed>,
        preview: Option<&Processed>,
    ) -> Result<u64, Error>;

    /// Records what a processor made of `file`, inside the tenant
    /// `pending` named for it when it read every tenant's files under the
    /// system bypass (#1080); [`Self::processed`] unless overridden.
    async fn processed_file(
        &self,
        file: &PendingFile,
        extraction: Option<&Processed>,
        preview: Option<&Processed>,
    ) -> Result<u64, Error> {
        self.processed(&file.object_key, extraction, preview).await
    }
}

/// What [`process_attachment`] reads and writes for async media sanitization
/// and derivative generation (#933).
#[allow(async_fn_in_trait)]
pub trait MediaAttachments {
    fn holder(&self, table: &str) -> Option<&AttachmentsHolder>;
    async fn finish_processing(&self, input: &FinishProcessingInput) -> Result<Attachment, Error>;
    /// Counts pending, processing and ready files on all holders that need
    /// these bytes. Keep the object if a custom repository cannot count.
    async fn object_refs(&self, _object_key: &str) -> Result<u64, Error> {
        Ok(1)
    }
}

#[cfg(feature = "postgres")]
impl<C: super::postgres::CoreClient> MediaAttachments
    for super::rowfeatures::Attachments<'_, '_, C>
{
    fn holder(&self, table: &str) -> Option<&AttachmentsHolder> {
        super::rowfeatures::Attachments::holder(self, table)
    }

    async fn finish_processing(&self, input: &FinishProcessingInput) -> Result<Attachment, Error> {
        super::rowfeatures::Attachments::finish_processing(self, input).await
    }

    async fn object_refs(&self, object_key: &str) -> Result<u64, Error> {
        super::rowfeatures::Attachments::object_refs(self, object_key).await
    }
}

#[cfg(feature = "sqlite")]
impl MediaAttachments for super::rowfeatures::sqlite::Attachments<'_, '_> {
    fn holder(&self, table: &str) -> Option<&AttachmentsHolder> {
        super::rowfeatures::sqlite::Attachments::holder(self, table)
    }

    async fn finish_processing(&self, input: &FinishProcessingInput) -> Result<Attachment, Error> {
        super::rowfeatures::sqlite::Attachments::finish_processing(self, input)
    }

    async fn object_refs(&self, object_key: &str) -> Result<u64, Error> {
        super::rowfeatures::sqlite::Attachments::object_refs(self, object_key)
    }
}

#[cfg(feature = "postgres")]
impl<C: super::postgres::CoreClient> PendingFiles for super::rowfeatures::Attachments<'_, '_, C> {
    async fn pending(&self, kind: ProcessingKind, limit: u32) -> Result<Vec<PendingFile>, Error> {
        super::rowfeatures::Attachments::pending(self, kind, Some(limit)).await
    }

    async fn processed(
        &self,
        object_key: &str,
        extraction: Option<&Processed>,
        preview: Option<&Processed>,
    ) -> Result<u64, Error> {
        super::rowfeatures::Attachments::processed(self, object_key, extraction, preview).await
    }

    async fn processed_file(
        &self,
        file: &PendingFile,
        extraction: Option<&Processed>,
        preview: Option<&Processed>,
    ) -> Result<u64, Error> {
        match &file.tenant_id {
            Some(tenant) => {
                super::rowfeatures::Attachments::processed_in_tenant(
                    self,
                    tenant,
                    &file.object_key,
                    extraction,
                    preview,
                )
                .await
            }
            None => {
                super::rowfeatures::Attachments::processed(
                    self,
                    &file.object_key,
                    extraction,
                    preview,
                )
                .await
            }
        }
    }
}

#[cfg(feature = "sqlite")]
impl PendingFiles for super::rowfeatures::sqlite::Attachments<'_, '_> {
    async fn pending(&self, kind: ProcessingKind, limit: u32) -> Result<Vec<PendingFile>, Error> {
        super::rowfeatures::sqlite::Attachments::pending(self, kind, Some(limit))
    }

    async fn processed(
        &self,
        object_key: &str,
        extraction: Option<&Processed>,
        preview: Option<&Processed>,
    ) -> Result<u64, Error> {
        super::rowfeatures::sqlite::Attachments::processed(self, object_key, extraction, preview)
    }

    async fn processed_file(
        &self,
        file: &PendingFile,
        extraction: Option<&Processed>,
        preview: Option<&Processed>,
    ) -> Result<u64, Error> {
        match &file.tenant_id {
            Some(tenant) => super::rowfeatures::sqlite::Attachments::processed_in_tenant(
                self,
                tenant,
                &file.object_key,
                extraction,
                preview,
            ),
            None => super::rowfeatures::sqlite::Attachments::processed(
                self,
                &file.object_key,
                extraction,
                preview,
            ),
        }
    }
}

/// What [`process_files`] reads beside the attachments.
#[derive(Clone)]
pub struct FileProcessingOptions<'a> {
    /// The providers the environment configures: every `files` slot it
    /// fills is asked, in slot order.
    pub providers: &'a Providers,
    /// The bucket the attachments' objects are in, which a preview is put
    /// in too.
    pub bucket: &'a dyn Bucket,
    /// How large a preview may be: [`DEFAULT_PREVIEW`] unless set.
    pub preview: Option<PreviewOptions>,
    /// The largest object read, in bytes: [`DEFAULT_PROCESS_MAX_BYTES`]
    /// unless set. A larger one is recorded failed.
    pub max_bytes: Option<u64>,
    /// How many objects of each kind a pass takes:
    /// [`DEFAULT_PROCESS_LIMIT`] unless set.
    pub limit: Option<u32>,
}

impl<'a> FileProcessingOptions<'a> {
    /// The options of a pass over `bucket` with the processors of
    /// `providers`, and every default.
    pub fn new(providers: &'a Providers, bucket: &'a dyn Bucket) -> Self {
        Self {
            providers,
            bucket,
            preview: None,
            max_bytes: None,
            limit: None,
        }
    }
}

/// What one pass did.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct FileProcessingRun {
    /// Objects whose text was recorded.
    pub extracted: u32,
    /// Objects whose preview was put and recorded.
    pub previewed: u32,
    /// Objects recorded failed, of either kind.
    pub failed: u32,
}

/// One pass over what is pending: up to `limit` objects whose text has
/// yet to be extracted, then up to `limit` whose preview has yet to be
/// made.
///
/// # Errors
///
/// The database's, listing what is pending or recording a file failed.
pub async fn process_files<A: PendingFiles + ?Sized>(
    attachments: &A,
    options: &FileProcessingOptions<'_>,
) -> Result<FileProcessingRun, Error> {
    let limit = options.limit.unwrap_or(DEFAULT_PROCESS_LIMIT).max(1);
    let max_bytes = options.max_bytes.unwrap_or(DEFAULT_PROCESS_MAX_BYTES);
    let preview = options.preview.clone().unwrap_or_else(default_preview);
    let slots: Vec<String> = options
        .providers
        .configured(Some(RuntimeInterface::Files))
        .into_iter()
        .map(|c| c.slot)
        .collect();
    let mut run = FileProcessingRun::default();
    for kind in [ProcessingKind::Extraction, ProcessingKind::Preview] {
        for file in attachments.pending(kind, limit).await? {
            match process_one(
                attachments,
                options,
                &slots,
                &file,
                kind,
                max_bytes,
                &preview,
            )
            .await
            {
                Ok(()) => match kind {
                    ProcessingKind::Extraction => run.extracted += 1,
                    ProcessingKind::Preview => run.previewed += 1,
                },
                Err(reason) => {
                    tracing::warn!(
                        objectKey = %file.object_key,
                        mediaType = %file.media_type,
                        kind = kind_name(kind),
                        reason = %reason,
                        "a file was not processed"
                    );
                    let failed = Processed {
                        state: ProcessingState::Failed,
                        value: None,
                    };
                    match kind {
                        ProcessingKind::Extraction => {
                            attachments
                                .processed_file(&file, Some(&failed), None)
                                .await?
                        }
                        ProcessingKind::Preview => {
                            attachments
                                .processed_file(&file, None, Some(&failed))
                                .await?
                        }
                    };
                    run.failed += 1;
                }
            }
        }
    }
    Ok(run)
}

fn kind_name(kind: ProcessingKind) -> &'static str {
    match kind {
        ProcessingKind::Extraction => "extraction",
        ProcessingKind::Preview => "preview",
    }
}

/// Makes one object's text or preview and records it: an error is why it
/// was not, which [`process_files`] records failed.
async fn process_one<A: PendingFiles + ?Sized>(
    attachments: &A,
    options: &FileProcessingOptions<'_>,
    slots: &[String],
    file: &PendingFile,
    kind: ProcessingKind,
    max_bytes: u64,
    preview: &PreviewOptions,
) -> Result<(), String> {
    let mut readers: Vec<std::sync::Arc<dyn FileProcessor>> = Vec::new();
    for slot in slots {
        let processor = options
            .providers
            .files(slot)
            .map_err(|err| err.to_string())?;
        if reads_media_type(&processor.media_types(), &file.media_type) {
            readers.push(processor);
        }
    }
    if readers.is_empty() {
        return Err(format!(
            "no files slot of the environment reads {}",
            file.media_type
        ));
    }
    let bytes = read_object(options.bucket, &file.object_key, max_bytes).await?;
    let input = FileInput {
        media_type: file.media_type.clone(),
        bytes,
        name: None,
    };
    match kind {
        ProcessingKind::Extraction => {
            let mut text = None;
            for processor in &readers {
                if let Some(answer) = processor
                    .extract_text(&input)
                    .await
                    .map_err(|err| err.to_string())?
                {
                    text = Some(answer.text);
                    break;
                }
            }
            let Some(text) = text else {
                return Err(format!(
                    "no file processor extracts the text of {}",
                    file.media_type
                ));
            };
            let done = Processed {
                state: ProcessingState::Done,
                value: Some(text),
            };
            attachments
                .processed_file(file, Some(&done), None)
                .await
                .map_err(|err| err.to_string())?;
        }
        ProcessingKind::Preview => {
            let mut made = None;
            for processor in &readers {
                if let Some(answer) = processor
                    .preview(&input, preview)
                    .await
                    .map_err(|err| err.to_string())?
                {
                    made = Some(answer);
                    break;
                }
            }
            let Some(made) = made else {
                return Err(format!("no file processor previews {}", file.media_type));
            };
            let object = preview_object_of(&file.object_key);
            options
                .bucket
                .put(
                    &object,
                    Body::full(made.bytes),
                    PutOptions::content_type(made.media_type),
                )
                .await
                .map_err(|err| err.to_string())?;
            let done = Processed {
                state: ProcessingState::Done,
                value: Some(object),
            };
            attachments
                .processed_file(file, None, Some(&done))
                .await
                .map_err(|err| err.to_string())?;
        }
    }
    Ok(())
}

/// One message from an `@attachments` `derivatives.queue` (#933).
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ProcessAttachmentMessage {
    pub table_name: String,
    pub attachment_id: String,
    pub object_key: String,
    pub media_type: String,
}

/// The bytes and metadata to publish after an upload, or its next state
/// if a worker needs to process it first.
pub(super) struct CompletionOutcome {
    pub state: FileState,
    pub object_key: String,
    pub replaced_object_key: Option<String>,
    pub media_type: String,
    pub size: u64,
    pub content_hash: Option<String>,
    pub sniffed_media_type: Option<String>,
    pub width: Option<u64>,
    pub height: Option<u64>,
    pub blurhash: Option<String>,
    pub sanitized: bool,
    pub derivatives: Option<BTreeMap<String, AttachmentDerivative>>,
}

impl CompletionOutcome {
    /// Check dimensions before handing any bytes to a decoder.
    pub(super) fn new(
        holder: &AttachmentsHolder,
        object_key: &str,
        media_type: &str,
        size: u64,
        head: &[u8],
    ) -> Result<Self, Error> {
        let dims = read_image_dimensions(head);
        if let (Some(d), Some(san)) = (dims, &holder.sanitize) {
            let cap = pixel_limit(san.max_image_pixels);
            let pixels = u64::from(d.width) * u64::from(d.height);
            if pixels > cap {
                return Err(Error::refused(
                    "image_too_large",
                    ROW_FEATURE_STATUS,
                    format!(
                        "image dimensions {}x{} exceed maxImagePixels limit of {cap}",
                        d.width, d.height
                    ),
                    Some(super::Values::from_iter([
                        ("width".into(), d.width.into()),
                        ("height".into(), d.height.into()),
                        ("pixels".into(), pixels.into()),
                        ("maxImagePixels".into(), cap.into()),
                    ])),
                ));
            }
        }
        Ok(Self {
            state: FileState::Ready,
            object_key: object_key.to_owned(),
            replaced_object_key: None,
            media_type: media_type.to_owned(),
            size,
            content_hash: None,
            sniffed_media_type: (holder.verify_magic_bytes
                || holder.sanitize.is_some()
                || holder.media_columns)
                .then(|| sniff_media_type(head).to_owned()),
            width: dims.map(|d| u64::from(d.width)),
            height: dims.map(|d| u64::from(d.height)),
            blurhash: None,
            sanitized: false,
            derivatives: None,
        })
    }

    fn metadata(&mut self, meta: crate::providers::MediaMetadata) {
        self.width = meta.width.map(u64::from).or(self.width);
        self.height = meta.height.map(u64::from).or(self.height);
        self.blurhash = meta.blurhash;
    }
}

fn pixel_limit(configured: u64) -> u64 {
    if configured == 0 {
        DEFAULT_MAX_IMAGE_PIXELS
    } else {
        configured
    }
}

/// Inline completion and queued processing publish the same sanitized
/// bytes, dimensions, BlurHash and thumbnails. Only the caller knows when
/// the old object is no longer referenced (#1484).
pub(super) async fn media_pipeline(
    holder: &AttachmentsHolder,
    mut outcome: CompletionOutcome,
    mut input: FileInput,
    readers: &[&dyn FileProcessor],
    bucket: AttachmentBucketRef<'_>,
) -> Result<CompletionOutcome, Error> {
    if let Some(san) = holder.sanitize.as_ref().filter(|s| s.strip_exif) {
        let opts = SanitizeOptions {
            strip_exif: true,
            canonicalize_mp4: san.canonicalize_mp4,
            max_image_pixels: Some(pixel_limit(san.max_image_pixels)),
        };
        let mut result = None;
        for processor in readers {
            let answer = processor
                .sanitize(&input, &opts)
                .await
                .map_err(|e| Error::Database(format!("sanitize file: {e}")))?;
            if let Some(safe) = answer.filter(|r| r.stripped_metadata) {
                result = Some(safe);
                break;
            }
        }
        let Some(safe) = result else {
            return Err(Error::refused(
                "sanitize_failed",
                ROW_FEATURE_STATUS,
                format!("no file processor sanitizes {}", input.media_type),
                None,
            ));
        };
        // A worker may receive only the raw bucket. In that case begin's
        // canonical sha256/<hex> name distinguishes it from attachments/<uuid>.
        let content = bucket.content().is_some()
            || outcome
                .object_key
                .strip_prefix(CONTENT_PREFIX)
                .is_some_and(|hash| content_name(hash).is_ok());
        let key = if content {
            content_name(&safe.sha256).map_err(|e| Error::Database(e.to_string()))?
        } else {
            format!("attachments/{}", uuid::Uuid::new_v4())
        };
        if key != outcome.object_key {
            bucket
                .raw()
                .put(
                    &key,
                    Body::full(safe.bytes.clone()),
                    PutOptions::content_type(safe.media_type.clone()).if_absent(),
                )
                .await
                .map_err(|e| Error::Database(format!("put sanitized file: {e}")))?;
            outcome.replaced_object_key = Some(outcome.object_key);
            outcome.object_key = key;
        }
        outcome.media_type = safe.media_type.clone();
        outcome.size = safe.bytes.len() as u64;
        outcome.content_hash = Some(safe.sha256);
        outcome.sanitized = true;
        outcome.metadata(safe.metadata);
        input.media_type = safe.media_type;
        input.bytes = safe.bytes;
    }

    if let Some(derivs) = &holder.derivatives {
        if derivs.blurhash && outcome.blurhash.is_none() {
            for processor in readers {
                if let Some(meta) = processor
                    .inspect(&input, &InspectOptions { blurhash: true })
                    .await
                    .map_err(|e| Error::Database(format!("inspect file: {e}")))?
                {
                    outcome.metadata(meta);
                    break;
                }
            }
        }

        let mut derivatives = BTreeMap::new();
        for thumb in &derivs.thumbnails {
            let opts = PreviewOptions {
                max_width: Some(thumb.max_width),
                max_height: Some(thumb.max_height),
                format: Some(thumb.format.clone()),
            };
            for processor in readers {
                let Some(prev) = processor
                    .preview(&input, &opts)
                    .await
                    .map_err(|e| Error::Database(format!("thumbnail {}: {e}", thumb.name)))?
                else {
                    continue;
                };
                let key = derivative_object_of(&outcome.object_key, &thumb.name, &thumb.format);
                let size = prev.bytes.len() as u64;
                bucket
                    .raw()
                    .put(
                        &key,
                        Body::full(prev.bytes),
                        PutOptions::content_type(prev.media_type.clone()),
                    )
                    .await
                    .map_err(|e| Error::Database(format!("put derivative {key}: {e}")))?;
                derivatives.insert(
                    thumb.name.clone(),
                    AttachmentDerivative {
                        key,
                        width: u64::from(prev.width),
                        height: u64::from(prev.height),
                        media_type: prev.media_type,
                        size,
                    },
                );
                break;
            }
        }
        outcome.derivatives = (!derivatives.is_empty()).then_some(derivatives);
    }
    Ok(outcome)
}

/// Processes one message from an `@attachments` `derivatives.queue` (#933).
/// A replaced or rejected upload can be removed only after the row changes
/// state and no other file needs the raw bytes.
pub async fn process_attachment<'b, A: MediaAttachments + ?Sized>(
    attachments: &A,
    message: &ProcessAttachmentMessage,
    bucket: impl Into<AttachmentBucketRef<'b>>,
    processors: &[std::sync::Arc<dyn FileProcessor>],
    max_bytes: Option<u64>,
) -> Result<Attachment, Error> {
    let bucket = bucket.into();
    let max_bytes = max_bytes.unwrap_or(DEFAULT_PROCESS_MAX_BYTES);
    let holder = attachments
        .holder(&message.table_name)
        .ok_or_else(|| Error::NotFound(format!("{} holds no attachments", message.table_name)))?;
    let readers: Vec<&dyn FileProcessor> = processors
        .iter()
        .filter(|p| reads_media_type(&p.media_types(), &message.media_type))
        .map(|p| p.as_ref())
        .collect();

    let work = async {
        let bytes = read_object(bucket.raw(), &message.object_key, max_bytes)
            .await
            .map_err(Error::Database)?;
        let outcome = CompletionOutcome::new(
            holder,
            &message.object_key,
            &message.media_type,
            bytes.len() as u64,
            &bytes,
        )?;
        let input = FileInput {
            media_type: message.media_type.clone(),
            bytes,
            name: None,
        };
        media_pipeline(holder, outcome, input, &readers, bucket).await
    }
    .await;

    let (finish, discard) = match work {
        Ok(done) => (
            FinishProcessingInput {
                table: message.table_name.clone(),
                id: message.attachment_id.clone(),
                state: done.state,
                object_key: Some(done.object_key),
                media_type: Some(done.media_type),
                size: Some(done.size),
                content_hash: done.content_hash,
                sniffed_media_type: done.sniffed_media_type,
                width: done.width,
                height: done.height,
                blurhash: done.blurhash,
                sanitized: Some(done.sanitized),
                derivatives: done.derivatives,
            },
            done.replaced_object_key,
        ),
        Err(reason) => {
            tracing::warn!(
                tableName = %message.table_name,
                attachmentId = %message.attachment_id,
                objectKey = %message.object_key,
                reason = %reason,
                "attachment processing failed"
            );
            let discard = holder.sanitize.as_ref().is_some_and(|s| s.strip_exif);
            (
                FinishProcessingInput {
                    table: message.table_name.clone(),
                    id: message.attachment_id.clone(),
                    state: FileState::Failed,
                    object_key: None,
                    media_type: None,
                    size: None,
                    content_hash: None,
                    sniffed_media_type: None,
                    width: None,
                    height: None,
                    blurhash: None,
                    sanitized: None,
                    derivatives: None,
                },
                discard.then(|| message.object_key.clone()),
            )
        }
    };
    let attachment = attachments.finish_processing(&finish).await?;
    if let Some(key) = discard {
        if attachments.object_refs(&key).await? == 0 {
            let _ = bucket.raw().delete(&key).await;
        }
    }
    Ok(attachment)
}

/// The bytes of the object `name`, refused past `max_bytes` or when it is
/// gone.
async fn read_object(bucket: &dyn Bucket, name: &str, max_bytes: u64) -> Result<Vec<u8>, String> {
    let mut reader = match bucket.get(name).await {
        Ok(reader) => reader,
        Err(BucketError::NotFound { .. }) => return Err(format!("object {name} is gone")),
        Err(err) => return Err(err.to_string()),
    };
    if reader.object.size > max_bytes {
        return Err(format!(
            "object {name} holds {} bytes, more than the {max_bytes} a pass reads",
            reader.object.size
        ));
    }
    let mut out = Vec::new();
    while let Some(chunk) = reader.chunk().await.map_err(|err| err.to_string())? {
        if (out.len() + chunk.len()) as u64 > max_bytes {
            return Err(format!(
                "object {name} holds more than the {max_bytes} bytes a pass reads"
            ));
        }
        out.extend_from_slice(&chunk);
    }
    Ok(out)
}
