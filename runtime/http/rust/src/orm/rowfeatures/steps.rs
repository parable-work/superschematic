//! The attachment operations taken apart into the database's steps and the
//! bucket's (#1325), for a host whose statements hold its one writer: it
//! runs `begin_pending`, `uploading` and `complete_read` each in a
//! transaction, and what each answers asks the bucket with none held. The
//! statements, checks and refusals are the ones `begin`, `complete` and
//! `download` run.

use std::time::{Duration, SystemTime};

use super::shared::{
    capture_limit_for, delete_object_keys, read_upload, resolve_variant_key, run_media_completion,
    sign_download_key, sign_upload, upload, AttachmentsIn, BeginFile, RowHost, Uploaded,
};
use super::{Attachment, AttachmentBucketRef, Download, FileRef, Upload};
use crate::bucket::Bucket;
use crate::orm::Error;

/// A pending file whose upload's URL is not signed yet.
#[derive(Debug)]
pub struct BegunUpload {
    attachment: Attachment,
    seconds: u64,
    expires_at: SystemTime,
}

impl BegunUpload {
    /// The pending file, and what a browser PUTs its bytes with.
    pub async fn sign(self, bucket: &dyn Bucket) -> Result<(Attachment, Upload), Error> {
        let url = sign_upload(bucket, &self.attachment, self.seconds).await?;
        let sends = upload(url, &self.attachment.media_type, self.expires_at);
        Ok((self.attachment, sends))
    }
}

/// An upload under way whose bytes the bucket is asked for.
#[derive(Debug)]
pub struct UploadToRead {
    attachment: Attachment,
    capture: usize,
}

impl UploadToRead {
    /// What the bucket holds of the upload: its size, its hash and its
    /// first bytes.
    pub async fn read(self, bucket: &dyn Bucket) -> Result<UploadRead, Error> {
        let uploaded = read_upload(bucket, &self.attachment, self.capture).await?;
        Ok(UploadRead {
            object_key: self.attachment.object_key,
            uploaded,
        })
    }
}

/// What the bucket held of an upload.
pub struct UploadRead {
    object_key: String,
    uploaded: Uploaded,
}

impl<H: RowHost> AttachmentsIn<'_, H> {
    /// `begin` up to its URL: the pending file, held to its row's bounds.
    /// The bucket is one whose objects' names are the files' own.
    pub async fn begin_pending(
        &self,
        input: &BeginFile,
        expires_in: Option<Duration>,
    ) -> Result<BegunUpload, Error> {
        let prepared = self.prepare_begin(input, false, expires_in).await?;
        Ok(BegunUpload {
            attachment: self.insert_pending(input, &prepared).await?,
            seconds: prepared.seconds,
            expires_at: prepared.expires_at,
        })
    }

    /// The upload `complete` checks, once its file is one under way.
    pub async fn uploading(&self, file: &FileRef) -> Result<UploadToRead, Error> {
        let (holder, attachment) = self.pending_upload(file).await?;
        Ok(UploadToRead {
            capture: capture_limit_for(holder, &attachment, false),
            attachment,
        })
    }

    /// The end of `complete`: holds what the bucket held to what the file
    /// declared, and makes it ready. A refusal of the bytes is the inner
    /// one, whose file is removed: the caller commits it. A file that needs
    /// a processor is staged for one, since this step has none.
    pub async fn complete_read(
        &self,
        file: &FileRef,
        read: &UploadRead,
        bucket: &dyn Bucket,
    ) -> Result<Result<Attachment, Error>, Error> {
        let (holder, found) = self.pending_upload(file).await?;
        if found.object_key != read.object_key {
            return Err(Error::Invalid(format!(
                "the bytes read are of {}, and file {} is {}",
                read.object_key, found.id, found.object_key
            )));
        }
        let bucket = AttachmentBucketRef::Plain(bucket);
        let outcome =
            match run_media_completion(file, holder, &found, &read.uploaded, bucket, None).await {
                Err(refused @ Error::Refused(_)) => {
                    self.delete_pending_row(file, holder, &found).await?;
                    return Ok(Err(refused));
                }
                result => result?,
            };
        self.apply_completion(file, holder, &found, &outcome)
            .await
            .map(Ok)
    }

    /// The file a download signs the URL of, once it is ready.
    pub async fn downloadable(&self, file: &FileRef) -> Result<Attachment, Error> {
        Ok(self.ready(file).await?.1)
    }
}

/// A URL that downloads a file [`AttachmentsIn::downloadable`] answered, or
/// a variant of it, until it expires.
pub async fn sign_download(
    bucket: &dyn Bucket,
    attachment: Attachment,
    variant: Option<&str>,
    expires_in: Option<Duration>,
) -> Result<Download, Error> {
    let (object_key, variant) = resolve_variant_key(&attachment, variant)?;
    let (url, expires_at) =
        sign_download_key(bucket, &attachment.id, &object_key, expires_in).await?;
    Ok(Download {
        url,
        expires_at,
        attachment,
        variant,
    })
}

/// Deletes the objects a released message frees
/// ([`AttachmentsIn::objects_of`]), each gone already or not.
pub async fn delete_objects(bucket: &dyn Bucket, objects: &[String]) -> Result<(), Error> {
    delete_object_keys(bucket, objects).await
}
