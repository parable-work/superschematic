//! Reuse a confirmed, original Git bundle upload in other pods of the same run.
//! The backend authorizes each copy. A transfer ID is only a hint.
use std::collections::VecDeque;
use std::sync::{Arc, Mutex};

use tokio::sync::Mutex as AsyncMutex;

use super::{PodsClient, TransferDirection, TransferView};
use crate::bundle_cache::PreparedBundle;
use crate::error::Error;
use crate::forge::CheckClaim;

const PATH: &str = ".repo.bundle";
const MODE: &str = "0600";
const MAX_SOURCES: usize = 64;

#[derive(PartialEq)]
struct Scope {
    run: String,
    repository: String,
    sha: String,
    digest: String,
    bytes: u64,
}

type Slot = Arc<AsyncMutex<Option<String>>>;

#[derive(Default)]
pub(super) struct BundleSources(Mutex<VecDeque<(Scope, Slot)>>);

impl BundleSources {
    fn slot(&self, claim: &CheckClaim, bundle: &PreparedBundle) -> Option<Slot> {
        let run = claim
            .check
            .pipeline_run_id
            .as_ref()
            .filter(|id| !id.trim().is_empty())?;
        if claim.repository.trim().is_empty() || claim.sha.trim().is_empty() {
            return None;
        }
        let key = Scope {
            run: run.clone(),
            repository: claim.repository.clone(),
            sha: claim.sha.clone(),
            digest: bundle.sha256.clone(),
            bytes: bundle.size_bytes,
        };
        let mut entries = self.0.lock().unwrap();
        if let Some((_, slot)) = entries.iter().find(|(scope, _)| scope == &key) {
            return Some(Arc::clone(slot));
        }
        if entries.len() >= MAX_SOURCES {
            // Evict the oldest idle key. If every key is busy, upload normally.
            let index = entries
                .iter()
                .position(|(_, slot)| Arc::strong_count(slot) == 1)?;
            entries.remove(index);
        }
        let slot = Arc::new(AsyncMutex::new(None));
        entries.push_back((key, Arc::clone(&slot)));
        Some(slot)
    }
}

pub(crate) struct BundleUpload {
    pub(crate) reused: bool,
    pub(crate) controller_bytes: u64,
}

fn matches_bundle(view: &TransferView, pod: &str, bundle: &PreparedBundle) -> bool {
    !view.id.is_empty()
        && view
            .id
            .bytes()
            .all(|c| c.is_ascii_alphanumeric() || c == b'-')
        && view.pod_id.as_deref() == Some(pod)
        && view.direction == Some(TransferDirection::Upload)
        && view.workspace_path.as_deref() == Some(PATH)
        && view.file_mode.as_deref() == Some(MODE)
        && view.size_bytes.and_then(|v| u64::try_from(v).ok()) == Some(bundle.size_bytes)
        && view.expected_sha256.as_deref() == Some(bundle.sha256.as_str())
}

impl PodsClient {
    pub(crate) async fn upload_repo_bundle(
        &self,
        pod: &str,
        claim: &CheckClaim,
        bundle: &PreparedBundle,
        inline_limit: u64,
    ) -> Result<BundleUpload, Error> {
        let Some(transfer) = self
            .start_upload(
                pod,
                PATH,
                &bundle.bundle_path,
                Some(MODE),
                inline_limit,
                (&bundle.sha256, bundle.size_bytes),
            )
            .await?
        else {
            return Ok(BundleUpload {
                reused: false,
                controller_bytes: bundle.size_bytes,
            });
        };
        let slot = if transfer.state.as_deref() == Some("staged")
            && matches_bundle(&transfer, pod, bundle)
        {
            self.bundle_sources.slot(claim, bundle)
        } else {
            None
        };
        let committed = |v: &TransferView| {
            v.id == transfer.id
                && v.state.as_deref() == Some("committed")
                && matches_bundle(v, pod, bundle)
        };

        // Only the first uploader holds a key lock across I/O. Cancellation or
        // failure drops its empty slot guard so the next waiter can publish.
        let mut publish = None;
        if let Some(slot) = &slot {
            let guard = slot.lock().await;
            if let Some(source) = guard.clone() {
                drop(guard);
                if source == transfer.id {
                    return Err(Error::Pods("bundle transfer ID repeated".into()));
                }
                match self
                    .complete_with_source(pod, &transfer.id, &bundle.sha256, Some(&source))
                    .await
                {
                    Ok(v) if committed(&v) => {
                        return Ok(BundleUpload {
                            reused: true,
                            controller_bytes: 0,
                        })
                    }
                    Ok(_) => return Err(Error::Pods("unconfirmed bundle reuse".into())),
                    Err(Error::Http { status: 404, .. }) => {
                        // Another caller can refresh the source during this probe.
                        // Never replace its newer entry with a late miss.
                        let mut current = slot.lock().await;
                        if current.as_deref() == Some(&source) || current.is_none() {
                            *current = None;
                            publish = Some(current);
                        }
                    }
                    Err(err) => return Err(err),
                }
            } else {
                publish = Some(guard);
            }
        }
        let (response, controller_bytes) = self
            .send_upload(
                pod,
                &transfer,
                &bundle.bundle_path,
                &bundle.sha256,
                bundle.size_bytes,
            )
            .await?;
        if let (Some(mut guard), Some(response)) = (publish, response) {
            if response.state.as_deref() == Some("committed") {
                if !committed(&response) {
                    return Err(Error::Pods("unconfirmed bundle upload".into()));
                }
                *guard = Some(transfer.id);
            }
        }
        Ok(BundleUpload {
            reused: false,
            controller_bytes,
        })
    }
}
