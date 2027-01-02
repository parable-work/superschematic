//! Sandbox command execution and workspace transfers.
use std::collections::{BTreeMap, BTreeSet, VecDeque};
use std::fs;
use std::process::Command;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use superschematic_tasks::{Output, TestReport};
use tokio::task::JoinSet;

use super::check::{Execution, Executor, PackedPaths};
use super::report::execution_diagnostics;
use super::scripts::build_parallel_restore_script;
use super::{
    build_task_run_script, canonical_paths_digest_from_archive, parse_archive_size_marker,
    path_batch, sanitize_component, shell_quote, tail_lines, CheckClaim, Error, ProvisionedPod,
    RestoreBlobJob, WorkerContext, ARCHIVE_SIZE_MARKER, RESTORE_MAX_CONCURRENCY,
};
use crate::log_stream::CheckLogStreamer;
use crate::pods::StartExecutionInput;
use crate::test_reports::{
    build_pack_optional_paths_script, evaluate_test_reports_in_dir, TestReportEvaluation,
    NO_MATCH_MARKER,
};

pub(super) struct PodExecutor<'a> {
    worker: &'a WorkerContext,
    claim: &'a CheckClaim,
    pod: &'a ProvisionedPod,
    epoch: Option<i64>,
    checkout: String,
    timeout: i64,
    sizes: VecDeque<Option<u64>>,
}

impl<'a> PodExecutor<'a> {
    pub(super) fn new(
        worker: &'a WorkerContext,
        claim: &'a CheckClaim,
        pod: &'a ProvisionedPod,
        epoch: Option<i64>,
        checkout: String,
        timeout: i64,
    ) -> Self {
        Self {
            worker,
            claim,
            pod,
            epoch,
            checkout,
            timeout,
            sizes: VecDeque::new(),
        }
    }

    async fn command(
        &self,
        command: &str,
        traceparent: Option<&str>,
        label: &str,
    ) -> Result<(), Error> {
        let (status, logs) = self
            .worker
            .exec_and_wait(
                &self.pod.id,
                command,
                &self.worker.config.workspace_dir,
                self.timeout,
                self.epoch,
                traceparent,
            )
            .await?;
        if status.state != "exited" || status.exit_code != Some(0) {
            return Err(Error::Execution(format!(
                "{label} (state={}, exit_code={:?}{}): {}",
                status.state,
                status.exit_code,
                execution_diagnostics(&status, self.timeout),
                tail_lines(&logs, 20)
            )));
        }
        Ok(())
    }
}

impl Executor for PodExecutor<'_> {
    async fn checkout(&self) -> Result<(), Error> {
        self.command(&self.checkout, None, "git checkout failed")
            .await
    }

    async fn read_file(&self, path: &str) -> Result<Vec<u8>, Error> {
        let pods = self.worker.pods()?;
        if path != "plan.json" {
            return pods.get_file(&self.pod.id, path).await;
        }
        let tmp = self.worker.tmp_dir().join(format!(
            "plan-{}.json",
            sanitize_component(&self.claim.check.id)
        ));
        let downloaded = pods
            .download_file_to_path(
                &self.pod.id,
                path,
                &tmp,
                None,
                self.worker.config.inline_file_limit_bytes,
            )
            .await;
        let result = match downloaded {
            Ok(_) => tokio::fs::read(&tmp).await.map_err(Error::from),
            Err(err) => Err(err),
        };
        let _ = tokio::fs::remove_file(tmp).await;
        result
    }

    async fn put_input(&self, path: &str, bytes: &[u8]) -> Result<String, Error> {
        self.worker
            .pods()?
            .put_file(&self.pod.id, path, bytes, Some("0644"))
            .await?;
        Ok(format!(
            "{}/{path}",
            self.worker.config.workspace_dir.trim_end_matches('/')
        ))
    }

    async fn restore(
        &self,
        blobs: Vec<RestoreBlobJob>,
        scalars: Vec<(String, Vec<u8>)>,
    ) -> Result<u64, Error> {
        let (archives, bytes) = self
            .worker
            .stage_use_files_concurrently(&self.pod.id, &self.claim.repository, blobs, scalars)
            .await?;
        if !archives.is_empty() {
            self.command(
                &build_parallel_restore_script(&archives),
                None,
                "failed to restore upstream outputs",
            )
            .await?;
        }
        Ok(bytes)
    }

    fn environment(&self, declared: &BTreeMap<String, String>) -> BTreeMap<String, String> {
        let mut env = declared.clone();
        self.pod.apply_task_hints(&mut env);
        env
    }

    async fn plan(
        &self,
        argv: &[String],
        traceparent: Option<&str>,
    ) -> Result<Option<Vec<u8>>, Error> {
        // Preserve the single checkout + plan execution and transfer the plan
        // as a file. The event log contains diagnostics only.
        let args = argv
            .iter()
            .map(|arg| shell_quote(arg))
            .collect::<Vec<_>>()
            .join(" ");
        let command = format!("{} && {args} > \"$WS/plan.json\"", self.checkout);
        self.command(&command, traceparent, "plan command failed")
            .await?;
        Ok(None)
    }

    async fn run(
        &self,
        argv: &[String],
        env: &BTreeMap<String, String>,
        traceparent: Option<&str>,
    ) -> Result<Execution, Error> {
        let input = StartExecutionInput {
            argv: None,
            shell: Some(build_task_run_script(argv, env)),
            cwd: Some(self.worker.config.workspace_dir.clone()),
            environment: None,
            timeout_seconds: Some(self.timeout),
            expected_runtime_epoch: self.epoch,
        };
        let streamer = CheckLogStreamer::new(
            self.worker.forge.clone(),
            self.claim.check.id.clone(),
            self.claim.lease_token.clone(),
        );
        let (status, logs, preempted) = self
            .worker
            .exec_in_pod(&self.pod.id, input, traceparent, Some(streamer))
            .await?;
        Ok(Execution::Pod {
            status: Box::new(status),
            logs,
            preempted,
            epoch: self.epoch,
        })
    }

    async fn evaluate(&self, specs: &[TestReport]) -> Result<TestReportEvaluation, Error> {
        self.worker
            .evaluate_test_reports_in_pod(&self.pod.id, self.claim, specs, self.timeout, self.epoch)
            .await
    }

    async fn pack_paths(&mut self, declared: &[Output]) -> Result<PackedPaths, Error> {
        let decl = &declared[0];
        let pods = self.worker.pods()?;
        let pod_id = &self.pod.id;
        let remote_rel = format!(".out-{}.tar.gz", decl.name);
        if self.sizes.is_empty() {
            let (pack_script, count) = path_batch::build_batch(declared)?;
            let (status, logs) = self
                .worker
                .exec_and_wait(
                    pod_id,
                    &pack_script,
                    &self.worker.config.workspace_dir,
                    self.timeout,
                    self.epoch,
                    None,
                )
                .await?;
            if status.state != "exited" || status.exit_code != Some(0) {
                // Successful archives leave a size marker in order. Retain
                // the candidate list if the execution log was truncated.
                let completed = logs
                    .lines()
                    .filter(|line| line.trim().starts_with(ARCHIVE_SIZE_MARKER))
                    .count();
                let first = if completed < count { completed } else { 0 };
                let names: Vec<_> = declared[first..count]
                    .iter()
                    .map(|output| output.name.as_str())
                    .collect();
                return Err(Error::Execution(format!(
                                "failed to pack paths output (pending {names:?}) (state={}, exit_code={:?}{}): {}",
                                status.state,
                                status.exit_code,
                                execution_diagnostics(&status, self.timeout),
                                tail_lines(&logs, 20)
                            )));
            }
            self.sizes = path_batch::archive_sizes(&logs, count);
        }
        let known_size = self.sizes.pop_front().flatten();
        let tmp_archive = self.worker.tmp_dir().join(format!(
            "out-{}-{}.tar.gz",
            sanitize_component(&self.claim.check.id),
            sanitize_component(&decl.name)
        ));
        let dl_res = pods
            .download_file_to_path(
                pod_id,
                &remote_rel,
                &tmp_archive,
                known_size,
                self.worker.config.inline_file_limit_bytes,
            )
            .await;
        let (blob_digest, size_bytes) = match dl_res {
            Ok(pair) => pair,
            Err(err) => {
                let _ = fs::remove_file(&tmp_archive);
                return Err(err);
            }
        };
        let archive_clone = tmp_archive.clone();
        let paths_clone = decl.paths.clone();
        let tmp_root = self.worker.tmp_dir();
        let canonical_res = tokio::task::spawn_blocking(move || {
            canonical_paths_digest_from_archive(&archive_clone, &paths_clone, &tmp_root)
        })
        .await
        .map_err(|err| Error::Execution(format!("digesting output archive: {err}")))?;
        let content_digest = match canonical_res {
            Ok(d) => d,
            Err(err) => {
                let _ = fs::remove_file(&tmp_archive);
                return Err(err);
            }
        };

        Ok(PackedPaths {
            path: tmp_archive,
            content_digest,
            blob_digest,
            bytes: size_bytes,
        })
    }
}

impl WorkerContext {
    async fn stage_use_files_concurrently(
        &self,
        pod_id: &str,
        repository: &str,
        unique_blobs: Vec<RestoreBlobJob>,
        scalar_files: Vec<(String, Vec<u8>)>,
    ) -> Result<(Vec<String>, u64), Error> {
        let remote_archives: Vec<String> = unique_blobs
            .iter()
            .map(|job| job.remote_rel.clone())
            .collect();

        let mut tasks: Vec<StageUseTask> =
            Vec::with_capacity(unique_blobs.len() + scalar_files.len());
        for blob in unique_blobs {
            tasks.push(StageUseTask::Blob(blob));
        }
        for (remote_rel, payload) in scalar_files {
            tasks.push(StageUseTask::Scalar {
                remote_rel,
                payload,
            });
        }

        let mut join_set: JoinSet<Result<u64, Error>> = JoinSet::new();
        let mut total_bytes: u64 = 0;

        let tmp_dir = self.tmp_dir();
        let inline_limit = self.config.inline_file_limit_bytes;

        let pods_client = self.pods()?.clone();
        for task in tasks {
            while join_set.len() >= RESTORE_MAX_CONCURRENCY {
                total_bytes = total_bytes.saturating_add(await_stage_task(&mut join_set).await?);
            }
            let pods = pods_client.clone();
            let store = Arc::clone(&self.store);
            let pod_id = pod_id.to_string();
            let downloads = Arc::clone(&self.downloads);
            let repository = repository.to_owned();
            let tmp_dir = tmp_dir.clone();
            join_set.spawn(async move {
                match task {
                    StageUseTask::Blob(job) => {
                        let download = downloads.acquire(&repository, &job.hex);
                        let blob =
                            download
                                .fetch(store.as_ref(), &tmp_dir)
                                .await?
                                .ok_or_else(|| {
                                    Error::Execution(format!(
                                        "missing output blob for {}.{} (blob:{}) in output store",
                                        job.task, job.output, job.hex
                                    ))
                                })?;
                        downloads.remember(&repository, &job.hex, &download, blob.bytes);
                        pods.upload_file_from_path_with_digest(
                            &pod_id,
                            &job.remote_rel,
                            &blob.path,
                            Some("0644"),
                            inline_limit,
                            Some((&job.hex, blob.bytes)),
                        )
                        .await?;
                        Ok(blob.bytes)
                    }
                    StageUseTask::Scalar {
                        remote_rel,
                        payload,
                    } => {
                        let len = u64::try_from(payload.len()).unwrap_or(u64::MAX);
                        pods.put_file(&pod_id, &remote_rel, &payload, Some("0644"))
                            .await?;
                        Ok(len)
                    }
                }
            });
        }
        while !join_set.is_empty() {
            total_bytes = total_bytes.saturating_add(await_stage_task(&mut join_set).await?);
        }
        Ok((remote_archives, total_bytes))
    }

    async fn evaluate_test_reports_in_pod(
        &self,
        pod_id: &str,
        claim: &CheckClaim,
        specs: &[TestReport],
        timeout_secs: i64,
        runtime_epoch: Option<i64>,
    ) -> Result<TestReportEvaluation, Error> {
        let mut all_paths: Vec<String> = Vec::new();
        let mut seen = BTreeSet::new();
        for spec in specs {
            for p in &spec.paths {
                if seen.insert(p.clone()) {
                    all_paths.push(p.clone());
                }
            }
        }

        let remote_rel = ".test-reports.tar.gz";
        let pack_script = build_pack_optional_paths_script(remote_rel, &all_paths);
        let (status, logs) = self
            .exec_and_wait(
                pod_id,
                &pack_script,
                &self.config.workspace_dir,
                timeout_secs,
                runtime_epoch,
                None,
            )
            .await?;
        if status.state != "exited" || status.exit_code != Some(0) {
            return Err(Error::Execution(format!(
                "failed to pack test reports (state={}, exit_code={:?}{}): {}",
                status.state,
                status.exit_code,
                execution_diagnostics(&status, timeout_secs),
                tail_lines(&logs, 20)
            )));
        }

        static REPORT_SEQ: AtomicUsize = AtomicUsize::new(0);
        let seq = REPORT_SEQ.fetch_add(1, Ordering::Relaxed);
        let slug = sanitize_component(&claim.check.id);
        let unpack_dir = self
            .tmp_dir()
            .join(format!("reports-{slug}-{}-{seq}", std::process::id()));
        let _ = fs::remove_dir_all(&unpack_dir);
        fs::create_dir_all(&unpack_dir)?;

        let no_match = logs.lines().any(|l| l.trim() == NO_MATCH_MARKER);
        if !no_match {
            let known_size = parse_archive_size_marker(&logs);
            let tmp_archive = self.tmp_dir().join(format!(
                "reports-{slug}-{}-{seq}.tar.gz",
                std::process::id()
            ));
            let dl_res = self
                .pods()?
                .download_file_to_path(
                    pod_id,
                    remote_rel,
                    &tmp_archive,
                    known_size,
                    self.config.inline_file_limit_bytes,
                )
                .await;
            if let Err(err) = dl_res {
                let _ = fs::remove_file(&tmp_archive);
                let _ = fs::remove_dir_all(&unpack_dir);
                return Err(err);
            }
            let archive_clone = tmp_archive.clone();
            let unpack_clone = unpack_dir.clone();
            let extract_res = tokio::task::spawn_blocking(move || {
                let out = Command::new("tar")
                    .arg("-xzf")
                    .arg(&archive_clone)
                    .arg("-C")
                    .arg(&unpack_clone)
                    .output()?;
                if !out.status.success() {
                    return Err(Error::Execution(format!(
                        "failed to unpack test reports archive: {}",
                        String::from_utf8_lossy(&out.stderr).trim()
                    )));
                }
                Ok(())
            })
            .await
            .map_err(|err| Error::Execution(format!("unpacking test reports: {err}")))?;
            let _ = fs::remove_file(&tmp_archive);
            if let Err(err) = extract_res {
                let _ = fs::remove_dir_all(&unpack_dir);
                return Err(err);
            }
        }

        let unpack_eval = unpack_dir.clone();
        let specs_owned = specs.to_vec();
        let eval_res = tokio::task::spawn_blocking(move || {
            evaluate_test_reports_in_dir(&unpack_eval, &specs_owned)
        })
        .await
        .map_err(|err| Error::Execution(format!("evaluating test reports: {err}")))?;
        let _ = fs::remove_dir_all(&unpack_dir);
        eval_res
    }
}
enum StageUseTask {
    Blob(RestoreBlobJob),
    Scalar {
        remote_rel: String,
        payload: Vec<u8>,
    },
}

async fn await_stage_task(join_set: &mut JoinSet<Result<u64, Error>>) -> Result<u64, Error> {
    if let Some(joined) = join_set.join_next().await {
        match joined {
            Ok(res) => return res,
            Err(err) => {
                return Err(Error::Execution(format!(
                    "restore use staging task panicked: {err}"
                )));
            }
        }
    }
    Ok(0)
}
