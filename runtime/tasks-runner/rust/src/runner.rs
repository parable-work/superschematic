use std::collections::BTreeMap;
use std::fs;
use std::path::PathBuf;
use std::process::Command;
use std::time::{Duration, Instant};

use serde_json::json;
use sha2::{Digest, Sha256};
use superschematic_tasks::{
    decode_file, decode_plan, digest_image, digest_value, has_wildcard, File, Output, Plan,
    OUTPUT_IMAGE, OUTPUT_PATHS, OUTPUT_VALUE,
};

use crate::config::{GitMode, RunnerConfig, RunnerServiceStatus};
use crate::error::Error;
use crate::forge::{
    AttestationEvidence, CheckClaim, CheckResult, ClaimCheckInput, ForgeClient, OutputKind,
    RegisterRunnerInput, ReportCheckInput, ReportCheckOutputInput, ReportPlanInput,
};
use crate::plan::translate_plan;
use crate::pods::{
    execution_has_attestation, execution_is_terminal, CreatePodInput, CreateTemplateInput,
    ExecutionView, PodsClient, StartExecutionInput,
};

const WORKSPACE_DIR: &str = "/workspace";
const LEASE_RENEW_INTERVAL: Duration = Duration::from_secs(15);

/// Stateful CI runner orchestrating the forge claim loop and pod executions.
pub struct Runner {
    config: RunnerConfig,
    forge: ForgeClient,
    pods: PodsClient,
    runner_id: Option<String>,
    template_id: Option<String>,
    sandbox_profile: String,
}

#[derive(Debug, Clone)]
struct ResolvedTaskSpec {
    run: Vec<String>,
    env: BTreeMap<String, String>,
    outputs: Vec<Output>,
}

impl Runner {
    /// Creates a runner from `config`.
    pub fn new(config: RunnerConfig) -> Result<Self, Error> {
        let forge = ForgeClient::new(config.forge_url.clone(), config.forge_token.clone())?;
        let pods = PodsClient::new(config.pods_url.clone(), config.pods_token.clone())?;
        Ok(Self {
            config,
            forge,
            pods,
            runner_id: None,
            template_id: None,
            sandbox_profile: String::from("default"),
        })
    }

    /// Creates a runner with custom clients (useful in tests).
    pub fn with_clients(config: RunnerConfig, forge: ForgeClient, pods: PodsClient) -> Self {
        Self {
            config,
            forge,
            pods,
            runner_id: None,
            template_id: None,
            sandbox_profile: String::from("default"),
        }
    }

    /// Returns a snapshot of this runner's service status.
    pub fn status(&self) -> RunnerServiceStatus {
        RunnerServiceStatus {
            runner_id: self.runner_id.clone(),
            name: self.config.name.clone(),
            trust_class: self.config.trust_class.clone(),
            platform: self.config.platform.clone(),
            git_mode: self.config.git_mode,
            sandbox_profile_id: Some(self.sandbox_profile.clone()),
            template_id: self.template_id.clone(),
            healthy: self.runner_id.is_some() && self.template_id.is_some(),
        }
    }

    /// Queries pod capabilities, ensures a pod template exists, and registers
    /// this runner with the forge.
    pub async fn bootstrap(&mut self) -> Result<String, Error> {
        fs::create_dir_all(self.blobs_dir())?;
        fs::create_dir_all(self.plans_dir())?;
        fs::create_dir_all(self.git_dir())?;

        if let Ok(caps) = self.pods.capabilities().await {
            if let Some(first) = caps.profiles.first() {
                if !first.profile_id.is_empty() {
                    self.sandbox_profile = first.profile_id.clone();
                }
            }
        }

        let template_id = match &self.config.pods_template_id {
            Some(id) if !id.is_empty() => id.clone(),
            _ => {
                let digest = self.config.plan_image_digest.clone().unwrap_or_else(|| {
                    format!(
                        "sha256:{}",
                        sha256_hex(self.config.pods_image_ref.as_bytes())
                    )
                });
                self.pods
                    .ensure_template(CreateTemplateInput {
                        name: format!("tasks-runner-{}", self.config.name),
                        digest,
                        image_ref: self.config.pods_image_ref.clone(),
                        default_workdir: Some(WORKSPACE_DIR.to_string()),
                    })
                    .await?
            }
        };
        self.template_id = Some(template_id);

        let runner_id = self
            .forge
            .register(RegisterRunnerInput {
                name: self.config.name.clone(),
                trust_class: self.config.trust_class.clone(),
                labels: self.config.labels.clone(),
                platforms: vec![self.config.platform.clone()],
                cores: i64::from(self.config.cores),
                memory_gb: i64::from(self.config.memory_gb),
            })
            .await?;
        self.runner_id = Some(runner_id.clone());
        Ok(runner_id)
    }

    /// Runs the claim-and-execute loop. In `--once` mode, drains all available
    /// checks until `claim` returns `null` and returns the count of executed checks.
    pub async fn run(&mut self) -> Result<usize, Error> {
        if self.runner_id.is_none() {
            self.bootstrap().await?;
        }
        let runner_id = self.runner_id.clone().expect("bootstrapped runner_id");
        let mut processed = 0usize;
        let mut last_heartbeat = Instant::now();

        loop {
            if last_heartbeat.elapsed() >= LEASE_RENEW_INTERVAL {
                let _ = self.forge.heartbeat_runner(&runner_id).await;
                last_heartbeat = Instant::now();
            }

            let claimed = self
                .forge
                .claim(ClaimCheckInput {
                    runner_id: runner_id.clone(),
                    labels: self.config.labels.clone(),
                    free_cores: i64::from(self.config.cores),
                    free_memory_gb: i64::from(self.config.memory_gb),
                })
                .await?;

            match claimed {
                Some(claim) => {
                    self.execute_claimed_check(&claim).await?;
                    processed += 1;
                }
                None => {
                    if self.config.once {
                        return Ok(processed);
                    }
                    tokio::time::sleep(Duration::from_millis(self.config.poll_interval_ms)).await;
                }
            }
        }
    }

    /// Executes one claimed check (either `plan` or a concrete task).
    pub async fn execute_claimed_check(&self, claim: &CheckClaim) -> Result<(), Error> {
        let start = Instant::now();
        let pod_id = self.provision_pod(claim).await?;
        let outcome = if claim.check.name == "plan" {
            self.run_plan_in_pod(&pod_id, claim, start).await
        } else {
            self.run_task_in_pod(&pod_id, claim, start).await
        };
        let delete_res = self.pods.delete_pod(&pod_id).await;
        if let Err(ref err) = delete_res {
            eprintln!("warning: failed to terminate pod {pod_id}: {err}");
        }
        if let Err(ref err) = outcome {
            // Best-effort error report so the check does not hang in running state.
            let _ = self
                .forge
                .report_check(
                    &claim.check.id,
                    ReportCheckInput {
                        lease_token: claim.lease_token.clone(),
                        result: CheckResult::Errored,
                        summary: format!("runner error: {err}"),
                        runner_seconds: elapsed_seconds(start),
                        image_digest: claim
                            .image_digest
                            .clone()
                            .or_else(|| self.config.plan_image_digest.clone()),
                        toolchain: claim.toolchain.clone(),
                        platform: Some(
                            claim
                                .platform
                                .clone()
                                .unwrap_or_else(|| self.config.platform.clone()),
                        ),
                        evidence: AttestationEvidence {
                            fetched_sha: claim.sha.clone(),
                            snapshot: pod_id.clone(),
                            sandbox: self.sandbox_profile.clone(),
                        },
                        outputs: Vec::new(),
                    },
                )
                .await;
        }
        outcome
    }

    async fn provision_pod(&self, claim: &CheckClaim) -> Result<String, Error> {
        let template_id = self
            .template_id
            .clone()
            .ok_or_else(|| Error::Pods("runner not bootstrapped: missing template_id".into()))?;
        let pipeline_run_id = claim.check.pipeline_run_id.clone().unwrap_or_default();
        let context = json!({
            "repository": claim.repository,
            "check_id": claim.check.id,
            "pipeline_run_id": pipeline_run_id,
            "sha": claim.sha,
            "task": claim.check.name,
        });
        let labels = json!({
            "runner": self.config.name,
            "check": claim.check.name,
            "repository": claim.repository,
            "task": claim.check.name,
        });

        let mut req = CreatePodInput {
            template_id,
            trust_class: Some(self.config.pods_trust_class.clone()),
            context: Some(context),
            labels: Some(labels),
        };
        let idempotency_key = format!("check-{}", claim.check.id);
        match self.pods.create_pod(&idempotency_key, req.clone()).await {
            Ok(pod_id) => Ok(pod_id),
            Err(Error::Http {
                status: 400,
                ref message,
                ..
            }) if is_unknown_context_error(message) => {
                req.context = None;
                let fallback_key = format!("check-{}-nocontext", claim.check.id);
                self.pods.create_pod(&fallback_key, req).await
            }
            Err(err) => Err(err),
        }
    }

    async fn run_plan_in_pod(
        &self,
        pod_id: &str,
        claim: &CheckClaim,
        start: Instant,
    ) -> Result<(), Error> {
        let ready_timeout = Duration::from_secs(self.config.pod_ready_timeout_secs);
        let runtime_epoch = self.pods.wait_pod_ready(pod_id, ready_timeout).await?;
        let timeout_secs = claim.timeout_seconds.unwrap_or(1800).max(60);

        let checkout_cmd = self.stage_repo_in_pod(pod_id, claim).await?;
        let plan_cmd = format!(
            "{checkout_cmd} && {} tasks plan {} --file {} > \"$WS/plan.json\"",
            shell_quote(&self.config.plan_bin),
            shell_quote(&claim.sha),
            shell_quote(&self.config.task_file),
        );

        let (status, logs) = self
            .exec_and_wait(
                pod_id,
                claim,
                &plan_cmd,
                WORKSPACE_DIR,
                timeout_secs,
                runtime_epoch,
            )
            .await?;

        if status.state != "exited" || status.exit_code != Some(0) {
            return Err(Error::Execution(format!(
                "plan command failed (state={}, exit_code={:?}): {}",
                status.state,
                status.exit_code,
                tail_lines(&logs, 20)
            )));
        }

        let plan_bytes = self.pods.get_file(pod_id, "plan.json").await?;
        let task_file_path = format!("repo/{}", self.config.task_file);
        let file_bytes = self.pods.get_file(pod_id, &task_file_path).await?;

        let plan = decode_plan(&plan_bytes)?;
        let file = decode_file(&file_bytes)?;

        // Cache the raw decoded plan by commit SHA so downstream expanded
        // family and multi-platform tasks can read their resolved run/env/outputs.
        let cached_plan = self.plans_dir().join(format!("{}.json", claim.sha));
        let _ = fs::write(&cached_plan, &plan_bytes);

        let forge_plan = translate_plan(&plan, &file, &self.config, claim)?;

        let _ = self
            .forge
            .report_plan(
                &claim.check.id,
                ReportPlanInput {
                    lease_token: claim.lease_token.clone(),
                    image_digest: claim
                        .image_digest
                        .clone()
                        .or_else(|| self.config.plan_image_digest.clone()),
                    toolchain: claim.toolchain.clone(),
                    platform: Some(
                        claim
                            .platform
                            .clone()
                            .unwrap_or_else(|| self.config.platform.clone()),
                    ),
                    runner_seconds: elapsed_seconds(start),
                    evidence: AttestationEvidence {
                        fetched_sha: claim.sha.clone(),
                        snapshot: pod_id.to_string(),
                        sandbox: self.sandbox_profile.clone(),
                    },
                    plan: forge_plan,
                },
            )
            .await?;
        Ok(())
    }

    async fn run_task_in_pod(
        &self,
        pod_id: &str,
        claim: &CheckClaim,
        start: Instant,
    ) -> Result<(), Error> {
        let ready_timeout = Duration::from_secs(self.config.pod_ready_timeout_secs);
        let runtime_epoch = self.pods.wait_pod_ready(pod_id, ready_timeout).await?;
        let timeout_secs = claim.timeout_seconds.unwrap_or(1800).max(60);

        let checkout_cmd = self.stage_repo_in_pod(pod_id, claim).await?;
        let (clone_status, clone_logs) = self
            .exec_and_wait(
                pod_id,
                claim,
                &checkout_cmd,
                WORKSPACE_DIR,
                timeout_secs,
                runtime_epoch,
            )
            .await?;
        if clone_status.state != "exited" || clone_status.exit_code != Some(0) {
            return Err(Error::Execution(format!(
                "git checkout failed (state={}, exit_code={:?}): {}",
                clone_status.state,
                clone_status.exit_code,
                tail_lines(&clone_logs, 20)
            )));
        }

        let task_file_path = format!("repo/{}", self.config.task_file);
        let file_bytes = self.pods.get_file(pod_id, &task_file_path).await?;
        let file = decode_file(&file_bytes)?;
        let cached_plan = self.load_cached_plan(&claim.sha);
        let spec = resolve_task_spec(&claim.check.name, &file, cached_plan.as_ref())?;

        // Restore upstream outputs before running the task.
        self.restore_uses(pod_id, claim, timeout_secs, runtime_epoch)
            .await?;

        // Run the task command with its declared environment inside repo.
        let run_script = build_task_run_script(&spec.run, &spec.env);
        let (exec_status, logs) = self
            .exec_and_wait(
                pod_id,
                claim,
                &run_script,
                WORKSPACE_DIR,
                timeout_secs,
                runtime_epoch,
            )
            .await?;

        let result = match (exec_status.state.as_str(), exec_status.exit_code) {
            ("exited", Some(0)) => CheckResult::Passed,
            ("exited", _) => CheckResult::Failed,
            _ => CheckResult::Errored,
        };

        let mut outputs = Vec::new();
        if result == CheckResult::Passed {
            outputs = self
                .collect_outputs(pod_id, claim, &spec.outputs, timeout_secs, runtime_epoch)
                .await?;
        }

        let summary = format_summary(&exec_status, &logs);

        let _ = self
            .forge
            .report_check(
                &claim.check.id,
                ReportCheckInput {
                    lease_token: claim.lease_token.clone(),
                    result,
                    summary,
                    runner_seconds: elapsed_seconds(start),
                    image_digest: claim.image_digest.clone(),
                    toolchain: claim.toolchain.clone(),
                    platform: Some(
                        claim
                            .platform
                            .clone()
                            .unwrap_or_else(|| self.config.platform.clone()),
                    ),
                    evidence: AttestationEvidence {
                        fetched_sha: claim.sha.clone(),
                        snapshot: pod_id.to_string(),
                        sandbox: self.sandbox_profile.clone(),
                    },
                    outputs,
                },
            )
            .await?;
        Ok(())
    }

    async fn restore_uses(
        &self,
        pod_id: &str,
        claim: &CheckClaim,
        timeout_secs: i64,
        runtime_epoch: Option<i64>,
    ) -> Result<(), Error> {
        let mut restore_cmds = Vec::new();
        let uses = claim.uses.as_deref().unwrap_or(&[]);
        for (idx, u) in uses.iter().enumerate() {
            let Some(val) = u.value.as_deref() else {
                continue;
            };
            if let Some(hex) = val.strip_prefix("blob:") {
                let blob_path = self.blobs_dir().join(format!("{hex}.tar.gz"));
                if !blob_path.exists() {
                    return Err(Error::Execution(format!(
                        "missing output blob for {}.{} ({val}) at {}",
                        u.task,
                        u.output,
                        blob_path.display()
                    )));
                }
                let bytes = fs::read(&blob_path)?;
                let remote_rel = format!(".restore-{idx}.tar.gz");
                self.pods
                    .put_file(pod_id, &remote_rel, &bytes, Some("0644"))
                    .await?;
                restore_cmds.push(format!("tar -xzf \"$WS/{remote_rel}\" -C \"$WS/repo\""));
            } else {
                let remote_rel = format!(".task-uses/{}/{}", u.task, u.output);
                let mut payload = val.as_bytes().to_vec();
                if !payload.ends_with(b"\n") {
                    payload.push(b'\n');
                }
                self.pods
                    .put_file(pod_id, &remote_rel, &payload, Some("0644"))
                    .await?;
            }
        }
        if !restore_cmds.is_empty() {
            let script = format!("set -e; WS=\"$PWD\"; {}", restore_cmds.join(" && "));
            let (status, logs) = self
                .exec_and_wait(
                    pod_id,
                    claim,
                    &script,
                    WORKSPACE_DIR,
                    timeout_secs,
                    runtime_epoch,
                )
                .await?;
            if status.state != "exited" || status.exit_code != Some(0) {
                return Err(Error::Execution(format!(
                    "failed to restore upstream outputs (state={}, exit_code={:?}): {}",
                    status.state,
                    status.exit_code,
                    tail_lines(&logs, 20)
                )));
            }
        }
        Ok(())
    }

    async fn collect_outputs(
        &self,
        pod_id: &str,
        claim: &CheckClaim,
        declared: &[Output],
        timeout_secs: i64,
        runtime_epoch: Option<i64>,
    ) -> Result<Vec<ReportCheckOutputInput>, Error> {
        let mut out = Vec::with_capacity(declared.len());
        for decl in declared {
            match decl.kind.as_str() {
                OUTPUT_PATHS | "" => {
                    let remote_rel = format!(".out-{}.tar.gz", decl.name);
                    let pack_script = build_pack_paths_script(&remote_rel, &decl.paths);
                    let (status, logs) = self
                        .exec_and_wait(
                            pod_id,
                            claim,
                            &pack_script,
                            WORKSPACE_DIR,
                            timeout_secs,
                            runtime_epoch,
                        )
                        .await?;
                    if status.state != "exited" || status.exit_code != Some(0) {
                        return Err(Error::Execution(format!(
                            "failed to pack paths output {:?} (state={}, exit_code={:?}): {}",
                            decl.name,
                            status.state,
                            status.exit_code,
                            tail_lines(&logs, 20)
                        )));
                    }
                    let archive = self.pods.get_file(pod_id, &remote_rel).await?;
                    let digest = sha256_hex(&archive);
                    let dest = self.blobs_dir().join(format!("{digest}.tar.gz"));
                    fs::write(&dest, &archive)?;
                    out.push(ReportCheckOutputInput {
                        name: decl.name.clone(),
                        kind: OutputKind::Paths,
                        value: format!("blob:{digest}"),
                        content_digest: Some(digest),
                    });
                }
                OUTPUT_VALUE => {
                    let remote_rel = format!(".task-outputs/{}", decl.name);
                    let bytes = self.pods.get_file(pod_id, &remote_rel).await?;
                    let value = String::from_utf8_lossy(&bytes)
                        .trim_end_matches(['\r', '\n'])
                        .to_string();
                    let digest = digest_value(&value);
                    out.push(ReportCheckOutputInput {
                        name: decl.name.clone(),
                        kind: OutputKind::Value,
                        value,
                        content_digest: Some(digest),
                    });
                }
                OUTPUT_IMAGE => {
                    let remote_rel = format!(".task-outputs/{}", decl.name);
                    let bytes = self.pods.get_file(pod_id, &remote_rel).await?;
                    let raw = String::from_utf8_lossy(&bytes);
                    let canonical = digest_image(&raw)?;
                    out.push(ReportCheckOutputInput {
                        name: decl.name.clone(),
                        kind: OutputKind::Image,
                        value: canonical.clone(),
                        content_digest: Some(canonical),
                    });
                }
                other => {
                    return Err(Error::Execution(format!(
                        "unsupported output kind {other:?} for output {:?}",
                        decl.name
                    )));
                }
            }
        }
        Ok(out)
    }

    async fn exec_and_wait(
        &self,
        pod_id: &str,
        claim: &CheckClaim,
        shell: &str,
        cwd: &str,
        timeout_seconds: i64,
        expected_runtime_epoch: Option<i64>,
    ) -> Result<(ExecutionView, String), Error> {
        let exec_id = self
            .pods
            .start_execution(
                pod_id,
                StartExecutionInput {
                    argv: None,
                    shell: Some(shell.to_string()),
                    cwd: Some(cwd.to_string()),
                    environment: None,
                    timeout_seconds: Some(timeout_seconds),
                    expected_runtime_epoch,
                },
            )
            .await?;

        let mut last_lease_renew = Instant::now();
        let status = loop {
            let st = self.pods.get_execution(pod_id, &exec_id).await?;
            if execution_is_terminal(&st) {
                break st;
            }
            if last_lease_renew.elapsed() >= LEASE_RENEW_INTERVAL {
                let _ = self
                    .forge
                    .heartbeat_check(&claim.check.id, &claim.lease_token)
                    .await;
                last_lease_renew = Instant::now();
            }
            tokio::time::sleep(self.pods.poll_interval()).await;
        };

        let logs = self
            .pods
            .read_execution_events(pod_id, &exec_id)
            .await
            .unwrap_or_default();
        Ok((status, logs))
    }

    async fn stage_repo_in_pod(&self, pod_id: &str, claim: &CheckClaim) -> Result<String, Error> {
        match self.config.git_mode {
            GitMode::Clone => Ok(build_clone_checkout_script(
                &claim.git_clone_url,
                &claim.sha,
            )),
            GitMode::Bundle => {
                let (ref_name, bundle_bytes) = self.prepare_repo_bundle(claim).await?;
                self.pods
                    .put_file(pod_id, ".repo.bundle", &bundle_bytes, Some("0600"))
                    .await?;
                Ok(build_bundle_checkout_script(&ref_name, &claim.sha))
            }
        }
    }

    async fn prepare_repo_bundle(&self, claim: &CheckClaim) -> Result<(String, Vec<u8>), Error> {
        let git_dir = self.git_dir();
        let repo_slug = sanitize_component(&claim.repository);
        let check_slug = sanitize_component(&claim.check.id);
        let clone_url = claim.git_clone_url.clone();
        let sha = claim.sha.clone();
        let forge_token = self.config.forge_token.clone();

        tokio::task::spawn_blocking(move || {
            fs::create_dir_all(&git_dir)?;
            let mirror_dir = git_dir.join(format!("{repo_slug}.git"));
            if !mirror_dir.exists() {
                run_host_git(&["init", "--bare", "-q"], Some(&mirror_dir), true)?;
            }

            let mut auth_args: Vec<String> = Vec::new();
            if let Some(ref tok) = forge_token {
                if !tok.is_empty() {
                    auth_args.push("-c".to_string());
                    auth_args.push(format!("http.extraHeader=Authorization: Bearer {tok}"));
                }
            }

            // Try direct SHA fetch first; fall back to fetching all heads/tags
            // for git servers that do not allow uploadpack.allowReachableSHA1InWant.
            let mirror_str = mirror_dir.to_string_lossy().into_owned();
            let mut direct_args: Vec<String> = vec!["-C".into(), mirror_str.clone()];
            direct_args.extend(auth_args.iter().cloned());
            direct_args.extend([
                "fetch".into(),
                "-q".into(),
                "--no-tags".into(),
                clone_url.clone(),
                sha.clone(),
            ]);

            if run_host_git_vec(&direct_args).is_err() {
                let mut fallback_args: Vec<String> = vec!["-C".into(), mirror_str.clone()];
                fallback_args.extend(auth_args.iter().cloned());
                fallback_args.extend([
                    "fetch".into(),
                    "-q".into(),
                    "--no-tags".into(),
                    clone_url.clone(),
                    "+refs/heads/*:refs/heads/*".into(),
                    "+refs/tags/*:refs/tags/*".into(),
                ]);
                run_host_git_vec(&fallback_args)?;
            }

            let commit_obj = format!("{sha}^{{commit}}");
            run_host_git_vec(&[
                "-C".into(),
                mirror_str.clone(),
                "cat-file".into(),
                "-e".into(),
                commit_obj,
            ])?;

            let ref_name = format!("refs/tmp/{check_slug}");
            let bundle_path = git_dir.join(format!("{check_slug}.bundle"));
            let _ = fs::remove_file(&bundle_path);

            run_host_git_vec(&[
                "-C".into(),
                mirror_str.clone(),
                "update-ref".into(),
                ref_name.clone(),
                sha.clone(),
            ])?;

            let bundle_str = bundle_path.to_string_lossy().into_owned();
            let create_res = run_host_git_vec(&[
                "-C".into(),
                mirror_str.clone(),
                "bundle".into(),
                "create".into(),
                "-q".into(),
                bundle_str,
                ref_name.clone(),
            ]);
            let _ = run_host_git_vec(&[
                "-C".into(),
                mirror_str,
                "update-ref".into(),
                "-d".into(),
                ref_name.clone(),
            ]);
            create_res?;

            let bytes = fs::read(&bundle_path)?;
            let _ = fs::remove_file(&bundle_path);
            Ok((ref_name, bytes))
        })
        .await
        .map_err(|err| Error::Execution(format!("host git bundle task failed: {err}")))?
    }

    fn blobs_dir(&self) -> PathBuf {
        self.config.output_store.join("blobs")
    }

    fn plans_dir(&self) -> PathBuf {
        self.config.output_store.join("plans")
    }

    fn git_dir(&self) -> PathBuf {
        self.config.output_store.join("git")
    }

    fn load_cached_plan(&self, sha: &str) -> Option<Plan> {
        let path = self.plans_dir().join(format!("{sha}.json"));
        let bytes = fs::read(path).ok()?;
        decode_plan(&bytes).ok()
    }
}

fn resolve_task_spec(
    name: &str,
    file: &File,
    cached_plan: Option<&Plan>,
) -> Result<ResolvedTaskSpec, Error> {
    if let Some(plan) = cached_plan {
        if let Some(pt) = plan.tasks.get(name) {
            if let Some(ref run) = pt.run {
                if !run.is_empty() {
                    return Ok(ResolvedTaskSpec {
                        run: run.clone(),
                        env: pt.env.clone().unwrap_or_default(),
                        outputs: pt.outputs.clone().unwrap_or_default(),
                    });
                }
            }
        }
    }
    let task = file.tasks.get(name).ok_or_else(|| {
        Error::Execution(format!(
            "task {name:?} not found in task file or cached plan"
        ))
    })?;
    Ok(ResolvedTaskSpec {
        run: task.run.clone(),
        env: task.env.clone(),
        outputs: task.outputs.clone(),
    })
}

fn build_clone_checkout_script(clone_url: &str, sha: &str) -> String {
    let url_q = shell_quote(clone_url);
    let sha_q = shell_quote(sha);
    format!(
        "set -e; export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*'; \
         WS=\"$PWD\"; rm -rf \"$WS/repo\"; git clone {url_q} \"$WS/repo\"; cd \"$WS/repo\"; \
         if ! git checkout --detach {sha_q} 2>/dev/null; then \
           git fetch --depth 1 origin {sha_q} && git checkout --detach FETCH_HEAD; \
         fi; \
         actual=$(git rev-parse HEAD); \
         [ \"$actual\" = {sha_q} ]"
    )
}

fn build_bundle_checkout_script(ref_name: &str, sha: &str) -> String {
    let ref_q = shell_quote(ref_name);
    let sha_q = shell_quote(sha);
    format!(
        "set -e; export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*'; \
         WS=\"$PWD\"; rm -rf \"$WS/repo\"; \
         git init -q \"$WS/repo\"; \
         git -C \"$WS/repo\" fetch -q --no-tags \"$WS/.repo.bundle\" {ref_q}; \
         git -C \"$WS/repo\" checkout -q --detach FETCH_HEAD; \
         rm -f \"$WS/.repo.bundle\"; \
         cd \"$WS/repo\"; \
         actual=$(git rev-parse HEAD); \
         [ \"$actual\" = {sha_q} ]"
    )
}

fn is_unknown_context_error(message: &str) -> bool {
    let lower = message.to_ascii_lowercase();
    lower.contains("context") && lower.contains("unknown")
}

fn sanitize_component(raw: &str) -> String {
    let mut out = String::with_capacity(raw.len());
    for ch in raw.chars() {
        if ch.is_ascii_alphanumeric() || matches!(ch, '-' | '_') {
            out.push(ch);
        } else {
            out.push('_');
        }
    }
    if out.is_empty() {
        String::from("repo")
    } else {
        out
    }
}

fn run_host_git(
    args: &[&str],
    target_dir: Option<&PathBuf>,
    create_dir: bool,
) -> Result<(), Error> {
    let mut cmd = Command::new("git");
    cmd.args(args);
    if let Some(dir) = target_dir {
        if create_dir {
            cmd.arg(dir);
        }
    }
    let output = cmd.output()?;
    if !output.status.success() {
        let stderr = String::from_utf8_lossy(&output.stderr);
        return Err(Error::Execution(format!(
            "host git {:?} failed (status {:?}): {}",
            args,
            output.status.code(),
            stderr.trim()
        )));
    }
    Ok(())
}

fn run_host_git_vec(args: &[String]) -> Result<(), Error> {
    let output = Command::new("git").args(args).output()?;
    if !output.status.success() {
        let stderr = String::from_utf8_lossy(&output.stderr);
        // Never leak Authorization headers if an auth-bearing command fails.
        let safe_args: Vec<&str> = args
            .iter()
            .map(|a| {
                if a.starts_with("http.extraHeader=") {
                    "http.extraHeader=<redacted>"
                } else {
                    a.as_str()
                }
            })
            .collect();
        return Err(Error::Execution(format!(
            "host git {safe_args:?} failed (status {:?}): {}",
            output.status.code(),
            stderr.trim()
        )));
    }
    Ok(())
}

fn build_task_run_script(argv: &[String], env: &BTreeMap<String, String>) -> String {
    let mut parts = vec![
        String::from("set -e"),
        String::from(
            "export GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=safe.directory GIT_CONFIG_VALUE_0='*'",
        ),
        String::from("WS=\"$PWD\""),
        String::from("mkdir -p \"$WS/.task-outputs\" \"$WS/.task-uses\""),
        String::from("export TASK_OUTPUTS=\"$WS/.task-outputs\""),
        String::from("export TASK_USES=\"$WS/.task-uses\""),
        String::from("cd \"$WS/repo\""),
    ];
    for (k, v) in env {
        parts.push(format!("export {k}={}", shell_quote(v)));
    }
    let cmd = argv
        .iter()
        .map(|arg| shell_quote(arg))
        .collect::<Vec<_>>()
        .join(" ");
    parts.push(format!("exec {cmd}"));
    parts.join("; ")
}

fn build_pack_paths_script(remote_rel: &str, paths: &[String]) -> String {
    let any_glob = paths.iter().any(|p| has_wildcard(p));
    let rel_q = shell_quote(remote_rel);
    if any_glob {
        let globs = paths
            .iter()
            .map(|p| shell_glob(p))
            .collect::<Vec<_>>()
            .join(" ");
        format!(
            "set -e; WS=\"$PWD\"; cd \"$WS/repo\"; bash -e -c {} _ \"$WS/{}\"",
            shell_quote(&format!(
                "shopt -s globstar nullglob dotglob; tar -czf \"$1\" -- {globs}"
            )),
            remote_rel
        )
    } else {
        let args = paths
            .iter()
            .map(|p| shell_quote(p))
            .collect::<Vec<_>>()
            .join(" ");
        format!("set -e; WS=\"$PWD\"; cd \"$WS/repo\"; tar -czf \"$WS/\"{rel_q} -- {args}")
    }
}

fn format_summary(status: &ExecutionView, logs: &str) -> String {
    let att_note = if execution_has_attestation(status) {
        "attestation=present"
    } else {
        "attestation=none"
    };
    let head = format!(
        "state={} exit_code={} {}",
        status.state,
        status
            .exit_code
            .map(|c| c.to_string())
            .unwrap_or_else(|| "none".to_string()),
        att_note
    );
    let tail = tail_lines(logs, 20);
    if tail.is_empty() {
        head
    } else {
        format!("{head}\n{tail}")
    }
}

fn tail_lines(text: &str, max_lines: usize) -> String {
    let lines: Vec<&str> = text.lines().collect();
    let start = lines.len().saturating_sub(max_lines);
    lines[start..].join("\n")
}

fn elapsed_seconds(start: Instant) -> i64 {
    i64::try_from(start.elapsed().as_secs().max(1)).unwrap_or(i64::MAX)
}

/// POSIX single-quote shell escaping.
pub(crate) fn shell_quote(s: &str) -> String {
    if s.is_empty() {
        return "''".to_string();
    }
    let mut out = String::with_capacity(s.len() + 2);
    out.push('\'');
    for ch in s.chars() {
        if ch == '\'' {
            out.push_str("'\\''");
        } else {
            out.push(ch);
        }
    }
    out.push('\'');
    out
}

/// Escapes a repository-relative glob pattern for bash expansion while keeping
/// `*`, `?`, `[`, `]` unquoted.
fn shell_glob(pattern: &str) -> String {
    let mut out = String::with_capacity(pattern.len() + 4);
    let mut chunk = String::new();
    let flush = |chunk: &mut String, out: &mut String| {
        if !chunk.is_empty() {
            out.push_str(&shell_quote(chunk));
            chunk.clear();
        }
    };
    for ch in pattern.chars() {
        if matches!(ch, '*' | '?' | '[' | ']') {
            flush(&mut chunk, &mut out);
            out.push(ch);
        } else {
            chunk.push(ch);
        }
    }
    flush(&mut chunk, &mut out);
    out
}

fn sha256_hex(bytes: &[u8]) -> String {
    let digest = Sha256::digest(bytes);
    let mut out = String::with_capacity(64);
    for b in digest {
        out.push_str(&format!("{b:02x}"));
    }
    out
}
