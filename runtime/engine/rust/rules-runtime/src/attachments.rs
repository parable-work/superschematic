//! The files of a runtime database's rows (#1325): what a build's
//! `attachments()` serves of an `@attachments` table (D154), by the same
//! statements and checks (`superschematic_http_runtime::orm::rowfeatures`),
//! over the sub-tables, the triggers and the queue a plan writes, and the
//! bucket the host passes in ([`crate::Runtime::with_bucket`]).
//!
//! A file is a read of its row, by its name as by its bytes, and a write of
//! it to attach, caption, file or detach, which needs the row's last level.
//! The bucket is asked with no transaction open: a request that needs it
//! ends in a [`BucketCall`], which a server runs without the runtime's
//! lock, and an upload's bytes read so are held to the row again, in the
//! transaction that makes the file ready.

use std::future::Future;
use std::pin::pin;
use std::sync::Arc;
use std::task::{Context, Poll, Wake, Waker};
use std::thread::Thread;
use std::time::Duration;

use serde_json::{json, Value};
use superschematic_http_runtime::bucket::Bucket;
use superschematic_http_runtime::orm::rowfeatures::steps::{
    delete_objects, sign_download, BegunUpload, UploadRead, UploadToRead,
};
use superschematic_http_runtime::orm::rowfeatures::{
    Attachment, AttachmentsIn, BeginFile, FileOnto, FileRef, RowHost, RowRef,
};
use superschematic_http_runtime::orm::Error;
use superschematic_rules::Refusal;
use superschematic_rules_handler::access::system_caller;
use superschematic_rules_handler::audience::Need;
use superschematic_rules_handler::values::uuid_of;

use crate::background::{Pass, Stop};
use crate::db::Db;
use crate::features::Queue;
use crate::orm::{refusal_of, Asking, Rows, RowsFor};
use crate::queues::Message;
use crate::requests::answer;
use crate::store::RuntimeStore;
use crate::values::internal;

/// How long a signed URL lives: an upload's, and a download's, which is
/// how long an audience that narrows leaves one given before.
const URL_LIVES: Duration = Duration::from_secs(15 * 60);

/// The field of a released queue's message that names its object
/// (`ir.AttachmentsReleasedFields`).
const OBJECT_KEY: &str = "objectKey";

/// What a request asks the bucket.
enum Ask {
    /// The URL a pending file's bytes are PUT to.
    Upload(BegunUpload),
    /// What the bucket holds of an upload.
    Read(UploadToRead),
    /// The URL a file, or a variant of it, is downloaded from.
    Download(Attachment, Option<String>),
}

/// A request's question of the bucket, asked with no transaction open and
/// without the runtime.
pub(crate) struct BucketCall {
    bucket: Arc<dyn Bucket>,
    ask: Ask,
}

/// What the bucket answered: the request's answer, or an upload's bytes,
/// with which the request is made again.
pub(crate) enum Asked {
    Answer(Value),
    Read(UploadRead),
}

impl BucketCall {
    pub async fn run(self) -> Result<Asked, Refusal> {
        let bucket = &*self.bucket;
        let refused = |error: Error| refusal_of(&error);
        match self.ask {
            Ask::Upload(begun) => {
                let (attachment, upload) = begun.sign(bucket).await.map_err(refused)?;
                answer(json!({"attachment": answer(attachment)?, "upload": answer(upload)?}))
                    .map(Asked::Answer)
            }
            Ask::Read(upload) => upload.read(bucket).await.map(Asked::Read).map_err(refused),
            Ask::Download(attachment, variant) => {
                let signed = sign_download(bucket, attachment, variant.as_deref(), Some(URL_LIVES))
                    .await
                    .map_err(refused)?;
                answer(signed).map(Asked::Answer)
            }
        }
    }
}

/// Wakes the thread that waits.
struct Unpark(Thread);

impl Wake for Unpark {
    fn wake(self: Arc<Self>) {
        self.0.unpark();
    }
}

/// The end of a bucket's work, waited for on this thread. A bucket whose
/// client needs an async runtime is waited for on a thread of one's that
/// may block, as the server does.
pub(crate) fn wait<T>(work: impl Future<Output = T>) -> T {
    let waker = Waker::from(Arc::new(Unpark(std::thread::current())));
    let mut work = pin!(work);
    loop {
        match work.as_mut().poll(&mut Context::from_waker(&waker)) {
            Poll::Ready(done) => return done,
            Poll::Pending => std::thread::park(),
        }
    }
}

/// The 404 of a file that is not the row's, whether another row holds it or
/// none does.
fn no_file(row: &RowRef, file: &FileRef) -> Error {
    Error::NotFound(format!(
        "{} {} holds no file {}",
        row.table, row.key, file.id
    ))
}

/// A file of a row, whatever its state.
async fn held<H: RowHost>(
    files: &AttachmentsIn<'_, H>,
    row: &RowRef,
    file: &FileRef,
) -> Result<Attachment, Error> {
    match files.get(file).await {
        Ok(found) if found.key == row.key || uuid_of(&found.key) == uuid_of(&row.key) => Ok(found),
        Ok(_) | Err(Error::NotFound(_)) => Err(no_file(row, file)),
        Err(error) => Err(error),
    }
}

/// A file as one who asks is told of it: the row it was filed from, which
/// `filedFrom` names (`table:key:id`), only where they read that row.
async fn told(host: &RowsFor<'_, '_>, mut file: Attachment) -> Result<Attachment, Error> {
    if let Some(from) = file.filed_from.take() {
        let source = from
            .split_once(':')
            .and_then(|(table, rest)| Some((table, rest.rsplit_once(':')?.0)));
        let seen = match source {
            Some((table, key)) => host.subject().is_none() || host.sees(table, key).await?,
            None => false,
        };
        file.filed_from = seen.then_some(from);
    }
    Ok(file)
}

/// Runs work over the files one who asks may name. A function would take a
/// closure whose future borrows what it is given.
macro_rules! with_files {
    ($store:expr, $asking:expr, |$host:ident, $files:ident| $work:expr) => {{
        let types = $store.types();
        let rows = Rows::over(&mut $store.db);
        let $host = RowsFor::new(&rows, &types, $asking);
        rows.done(async {
            let $files = AttachmentsIn::new($host, types.features.attachments.as_ref())?;
            $work
        })
    }};
}

impl<C: Db> RuntimeStore<C> {
    /// The bucket the host passed in, or why a file has none.
    fn bucket(&self) -> Result<Arc<dyn Bucket>, Refusal> {
        self.bucket
            .clone()
            .ok_or_else(|| internal("this server keeps no files: its host passed it no bucket"))
    }

    fn ask(&self, ask: Ask) -> Result<BucketCall, Refusal> {
        Ok(BucketCall {
            bucket: self.bucket()?,
            ask,
        })
    }

    /// The ready files of a row.
    pub(crate) fn attachments(
        &mut self,
        row: &RowRef,
        asking: &Asking<'_>,
    ) -> Result<Vec<Attachment>, Refusal> {
        self.hold_row(row, asking, &Need::Read)?;
        with_files!(self, asking, |host, files| {
            let mut listed = Vec::new();
            for file in files.list(row).await? {
                listed.push(told(&host, file).await?);
            }
            Ok(listed)
        })
    }

    /// The file a download signs the URL of.
    pub(crate) fn download(
        &mut self,
        row: &RowRef,
        file: &FileRef,
        variant: Option<&str>,
        asking: &Asking<'_>,
    ) -> Result<BucketCall, Refusal> {
        self.hold_row(row, asking, &Need::Read)?;
        let found = with_files!(self, asking, |host, files| {
            held(&files, row, file).await?;
            told(&host, files.downloadable(file).await?).await
        })?;
        self.ask(Ask::Download(found, variant.map(str::to_owned)))
    }

    /// A pending file of a row, which its bytes are uploaded for.
    pub(crate) fn begin_upload(
        &mut self,
        input: &BeginFile,
        asking: &Asking<'_>,
    ) -> Result<BucketCall, Refusal> {
        self.hold_row(&input.to, asking, &Need::Write)?;
        let begun = with_files!(self, asking, |host, files| {
            files.begin_pending(input, Some(URL_LIVES)).await
        })?;
        self.ask(Ask::Upload(begun))
    }

    /// The upload whose bytes the bucket is asked for.
    pub(crate) fn uploading(
        &mut self,
        row: &RowRef,
        file: &FileRef,
        asking: &Asking<'_>,
    ) -> Result<BucketCall, Refusal> {
        self.hold_row(row, asking, &Need::Write)?;
        let upload = with_files!(self, asking, |host, files| {
            held(&files, row, file).await?;
            files.uploading(file).await
        })?;
        self.ask(Ask::Read(upload))
    }

    /// Makes a file ready whose bytes the bucket held as it declared them.
    /// The inner refusal is of other bytes, and its file is removed.
    pub(crate) fn complete_upload(
        &mut self,
        row: &RowRef,
        file: &FileRef,
        read: &UploadRead,
        asking: &Asking<'_>,
    ) -> Result<Result<Attachment, Refusal>, Refusal> {
        let bucket = self.bucket()?;
        self.hold_row(row, asking, &Need::Write)?;
        let done = with_files!(self, asking, |host, files| {
            held(&files, row, file).await?;
            files.complete_read(file, read, &*bucket).await
        })?;
        Ok(done.map_err(|error| refusal_of(&error)))
    }

    pub(crate) fn caption_attachment(
        &mut self,
        row: &RowRef,
        file: &FileRef,
        caption: Option<&str>,
        asking: &Asking<'_>,
    ) -> Result<Attachment, Refusal> {
        self.hold_row(row, asking, &Need::Write)?;
        with_files!(self, asking, |host, files| {
            held(&files, row, file).await?;
            told(&host, files.caption(file, caption).await?).await
        })
    }

    /// Files a row's file onto another, a copy of it or the file itself:
    /// the row it is of points at the one it goes to, so both are written.
    pub(crate) fn file_attachment(
        &mut self,
        row: &RowRef,
        input: &FileOnto,
        asking: &Asking<'_>,
    ) -> Result<Attachment, Refusal> {
        self.hold_row(row, asking, &Need::Write)?;
        self.hold_row(&input.to, asking, &Need::Write)?;
        with_files!(self, asking, |host, files| {
            held(&files, row, &input.file).await?;
            files.file(input).await
        })
    }

    pub(crate) fn remove_attachment(
        &mut self,
        row: &RowRef,
        file: &FileRef,
        asking: &Asking<'_>,
    ) -> Result<(), Refusal> {
        self.hold_row(row, asking, &Need::Write)?;
        with_files!(self, asking, |host, files| {
            held(&files, row, file).await?;
            files.detach(file).await
        })
    }
}

impl RuntimeStore {
    /// Deletes the objects no file names any more, one claim's messages of
    /// each released queue: those of files detached, of rows deleted and of
    /// uploads never completed. It is left to a pass with no bound, since
    /// the bucket is asked for each, and to a server with a bucket.
    pub(crate) fn released_step(&mut self, pass: &mut Pass<'_>) -> Result<bool, Refusal> {
        let Some(bucket) = self.bucket.clone().filter(|_| pass.rounds.is_none()) else {
            return Ok(false);
        };
        self.refresh()?;
        let types = self.types();
        let mut worked = false;
        for name in &types.features.released {
            if let Some(queue) = types.features.queues.get(name) {
                worked |= self.take(queue, |store, message| {
                    store.release(queue, message, &*bucket)?;
                    (pass.between)(store).map_err(Stop::Failed)
                })?;
            }
        }
        Ok(worked)
    }

    /// Removes the uploads of an object never completed, and the object
    /// once no file names it. An object's name is its first file's own, so
    /// no file names it again once none does, and it is deleted with no
    /// transaction open; a delete that fails is tried again.
    fn release(
        &mut self,
        queue: &Queue,
        message: &Message,
        bucket: &dyn Bucket,
    ) -> Result<(), Stop> {
        let object = message.text(OBJECT_KEY)?;
        let system = system_caller();
        let freed = self.unit(|store| {
            let asking = Asking {
                caller: &system,
                reader: None,
                may_read: &|_| true,
            };
            // Files a publish has since dropped name no object, and leave
            // it to who dropped them, as a build's migration does.
            if store.types().features.attachments.is_none() {
                return Ok(Vec::new());
            }
            with_files!(store, &asking, |host, files| {
                Ok(if files.release_rows(object).await? {
                    files.objects_of(object)
                } else {
                    Vec::new()
                })
            })
        })?;
        wait(delete_objects(bucket, &freed)).map_err(|error| refusal_of(&error))?;
        self.unit(|store| {
            if queue.complete(&mut store.db, message)? {
                Ok(())
            } else {
                Err(Stop::Taken)
            }
        })
    }
}
