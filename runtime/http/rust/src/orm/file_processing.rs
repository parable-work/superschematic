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
    derivative_object_of, preview_object_of, Attachment, AttachmentDerivative, AttachmentsHolder,
    FileState, FinishProcessingInput, PendingFile, Processed, ProcessingKind, ProcessingState,
};
use super::Error;
use crate::bucket::{Body, Bucket, BucketError, PutOptions};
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
}

#[cfg(feature = "sqlite")]
impl MediaAttachments for super::rowfeatures::sqlite::Attachments<'_, '_> {
    fn holder(&self, table: &str) -> Option<&AttachmentsHolder> {
        super::rowfeatures::sqlite::Attachments::holder(self, table)
    }

    async fn finish_processing(&self, input: &FinishProcessingInput) -> Result<Attachment, Error> {
        super::rowfeatures::sqlite::Attachments::finish_processing(self, input)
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

/// Processes one message from an `@attachments` `derivatives.queue` (#933):
/// runs sanitization (writing a new object key and deleting the raw unsanitized
/// object immediately), computes BlurHash/dimensions, generates declarative
/// thumbnails, and transitions `processing -> ready` (or `failed` on error).
pub async fn process_attachment<A: MediaAttachments + ?Sized>(
    attachments: &A,
    message: &ProcessAttachmentMessage,
    bucket: &dyn Bucket,
    processors: &[std::sync::Arc<dyn FileProcessor>],
    max_bytes: Option<u64>,
) -> Result<Attachment, Error> {
    let max_bytes = max_bytes.unwrap_or(DEFAULT_PROCESS_MAX_BYTES);
    let holder = attachments.holder(&message.table_name);
    let readers: Vec<&std::sync::Arc<dyn FileProcessor>> = processors
        .iter()
        .filter(|p| reads_media_type(&p.media_types(), &message.media_type))
        .collect();

    let work: Result<FinishProcessingInput, String> = async {
        let bytes = read_object(bucket, &message.object_key, max_bytes).await?;
        let sniffed = sniff_media_type(&bytes).to_owned();
        let dims = read_image_dimensions(&bytes);
        let mut width = dims.map(|d| u64::from(d.width));
        let mut height = dims.map(|d| u64::from(d.height));

        if let (Some(d), Some(san)) = (dims, holder.and_then(|h| h.sanitize.as_ref())) {
            let cap = if san.max_image_pixels > 0 {
                san.max_image_pixels
            } else {
                DEFAULT_MAX_IMAGE_PIXELS
            };
            if u64::from(d.width).saturating_mul(u64::from(d.height)) > cap {
                return Err(format!(
                    "image dimensions {}x{} exceed maxImagePixels {cap}",
                    d.width, d.height
                ));
            }
        }

        let mut final_key = message.object_key.clone();
        let mut final_media_type = message.media_type.clone();
        let mut final_size = bytes.len() as u64;
        let mut final_hash = None;
        let mut working = bytes;
        let mut blurhash = None;
        let mut sanitized = false;

        if let Some(san) = holder
            .and_then(|h| h.sanitize.as_ref())
            .filter(|s| s.strip_exif)
        {
            let cap = if san.max_image_pixels > 0 {
                san.max_image_pixels
            } else {
                DEFAULT_MAX_IMAGE_PIXELS
            };
            let input = FileInput {
                media_type: final_media_type.clone(),
                bytes: working.clone(),
                name: None,
            };
            let opts = SanitizeOptions {
                strip_exif: san.strip_exif,
                canonicalize_mp4: san.canonicalize_mp4,
                max_image_pixels: Some(cap),
            };
            let mut result = None;
            for p in &readers {
                if let Some(res) = p.sanitize(&input, &opts).await.map_err(|e| e.to_string())? {
                    result = Some(res);
                    break;
                }
            }
            let Some(res) = result else {
                return Err(format!("no file processor sanitizes {final_media_type}"));
            };
            let new_key = format!("attachments/{}", uuid::Uuid::new_v4());
            bucket
                .put(
                    &new_key,
                    Body::full(res.bytes.clone()),
                    PutOptions::content_type(res.media_type.clone()),
                )
                .await
                .map_err(|e| e.to_string())?;
            let old_key = final_key;
            final_key = new_key;
            final_media_type = res.media_type;
            final_size = res.bytes.len() as u64;
            final_hash = Some(res.sha256);
            working = res.bytes;
            sanitized = true;
            if let Some(w) = res.metadata.width {
                width = Some(u64::from(w));
            }
            if let Some(h) = res.metadata.height {
                height = Some(u64::from(h));
            }
            if res.metadata.blurhash.is_some() {
                blurhash = res.metadata.blurhash;
            }
            if old_key != final_key {
                match bucket.delete(&old_key).await {
                    Ok(()) | Err(BucketError::NotFound { .. }) => {}
                    Err(e) => return Err(e.to_string()),
                }
            }
        }

        if holder
            .and_then(|h| h.derivatives.as_ref())
            .is_some_and(|d| d.blurhash)
            && blurhash.is_none()
        {
            let input = FileInput {
                media_type: final_media_type.clone(),
                bytes: working.clone(),
                name: None,
            };
            for p in &readers {
                if let Some(meta) = p
                    .inspect(&input, &InspectOptions { blurhash: true })
                    .await
                    .map_err(|e| e.to_string())?
                {
                    if let Some(w) = meta.width {
                        width = Some(u64::from(w));
                    }
                    if let Some(h) = meta.height {
                        height = Some(u64::from(h));
                    }
                    if meta.blurhash.is_some() {
                        blurhash = meta.blurhash;
                    }
                    break;
                }
            }
        }

        let mut derivatives = BTreeMap::new();
        if let Some(derivs) = holder.and_then(|h| h.derivatives.as_ref()) {
            let input = FileInput {
                media_type: final_media_type.clone(),
                bytes: working,
                name: None,
            };
            for thumb in &derivs.thumbnails {
                let opts = PreviewOptions {
                    max_width: Some(thumb.max_width),
                    max_height: Some(thumb.max_height),
                    format: Some(thumb.format.clone()),
                };
                for p in &readers {
                    if let Some(prev) = p.preview(&input, &opts).await.map_err(|e| e.to_string())? {
                        let key = derivative_object_of(&final_key, &thumb.name, &thumb.format);
                        let size = prev.bytes.len() as u64;
                        bucket
                            .put(
                                &key,
                                Body::full(prev.bytes),
                                PutOptions::content_type(prev.media_type.clone()),
                            )
                            .await
                            .map_err(|e| e.to_string())?;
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
            }
        }

        Ok(FinishProcessingInput {
            table: message.table_name.clone(),
            id: message.attachment_id.clone(),
            state: FileState::Ready,
            object_key: Some(final_key),
            media_type: Some(final_media_type),
            size: Some(final_size),
            content_hash: final_hash,
            sniffed_media_type: Some(sniffed),
            width,
            height,
            blurhash,
            sanitized: Some(sanitized),
            derivatives: (!derivatives.is_empty()).then_some(derivatives),
        })
    }
    .await;

    match work {
        Ok(done) => attachments.finish_processing(&done).await,
        Err(reason) => {
            tracing::warn!(
                tableName = %message.table_name,
                attachmentId = %message.attachment_id,
                objectKey = %message.object_key,
                reason = %reason,
                "attachment processing failed"
            );
            if holder
                .and_then(|h| h.sanitize.as_ref())
                .is_some_and(|s| s.strip_exif)
            {
                let _ = bucket.delete(&message.object_key).await;
            }
            attachments
                .finish_processing(&FinishProcessingInput {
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
                })
                .await
        }
    }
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
