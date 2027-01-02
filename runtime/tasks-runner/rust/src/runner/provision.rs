//! Pod admission, readiness, and workspace staging.
use super::scripts::{
    build_bundle_checkout_script, build_clone_checkout_script, build_shallow_checkout_script,
};
use super::{CheckClaim, Error, PodResourcesInput, ProvisionedPod, WorkerContext, BUNDLE_BASE_REF};
use crate::bundle_cache::{BundleRequest, PreparedBundle};
use crate::config::GitMode;
use crate::forge::ServiceSpec;
use crate::pods::{
    CreatePodInput, CreateTemplateInput, CredentialBindingSpec, CredentialDeliveryMode,
    CredentialSourceKind, ServiceContainerSpec,
};
use crate::telemetry::TraceContext;
use std::collections::HashMap;
use std::time::{Duration, Instant};

impl WorkerContext {
    async fn resolve_template_for_claim(&self, claim: &CheckClaim) -> Result<String, Error> {
        let default_template_id = self
            .default_template_id
            .as_deref()
            .ok_or_else(|| Error::Pods("runner not bootstrapped: missing template_id".into()))?;
        let Some(digest) = claim
            .image_digest
            .as_deref()
            .filter(|d| !d.trim().is_empty())
        else {
            return Ok(default_template_id.to_string());
        };
        let Some(image_ref) = self.config.image_map.get(digest) else {
            return Ok(default_template_id.to_string());
        };

        let mut cache = self.templates.lock().await;
        if let Some(existing) = cache.get(digest) {
            return Ok(existing.clone());
        }
        let short = superschematic_tasks::digest_value(digest);
        let name = format!("tasks-runner-{}-{}", self.config.name, &short[..12]);
        let template_id = self
            .pods()?
            .ensure_template(CreateTemplateInput {
                name,
                digest: digest.to_string(),
                image_ref: image_ref.clone(),
                default_workdir: Some(self.config.workspace_dir.clone()),
            })
            .await?;
        cache.insert(digest.to_string(), template_id.clone());
        Ok(template_id)
    }

    async fn provision_pod(
        &self,
        claim: &CheckClaim,
        traceparent: Option<&str>,
        key: &str,
        deadline: Option<tokio::time::Instant>,
        preemption_retried: bool,
    ) -> Result<ProvisionedPod, Error> {
        let template_id = self.resolve_template_for_claim(claim).await?;
        let pipeline_run_id = claim.check.pipeline_run_id.clone().unwrap_or_default();
        let mut context = HashMap::from([
            (String::from("repository"), claim.repository.clone()),
            (String::from("check_id"), claim.check.id.clone()),
            (String::from("pipeline_run_id"), pipeline_run_id),
            (String::from("sha"), claim.sha.clone()),
            (String::from("task"), claim.check.name.clone()),
        ]);
        if preemption_retried {
            context.insert(String::from("preemption_retried"), String::from("true"));
        } else {
            let spot_mode = std::env::var("TASKS_RUNNER_SPOT_MODE").unwrap_or_default();
            let has_services = claim.services.as_ref().is_some_and(|s| !s.is_empty());
            if spot_eligible_for_claim(
                &spot_mode,
                &claim.check.name,
                claim.check.name == "plan",
                has_services,
                preemption_retried,
            ) {
                context.insert(String::from("spot_eligible"), String::from("true"));
            }
        }
        let labels = HashMap::from([
            (String::from("runner"), self.config.name.clone()),
            (String::from("check"), claim.check.name.clone()),
            (String::from("repository"), claim.repository.clone()),
            (String::from("task"), claim.check.name.clone()),
        ]);

        let cache_mounts = if self.config.cache_mounts.is_empty() {
            None
        } else {
            Some(self.config.cache_mounts.clone())
        };
        let services = claim
            .services
            .as_ref()
            .filter(|s| !s.is_empty())
            .map(|specs| specs.iter().map(service_spec_to_container).collect());
        let resources = pod_resources_for_claim(claim);
        let credential_bindings = credential_bindings_for_claim(claim);

        let mut req = CreatePodInput {
            template_id,
            trust_class: Some(self.config.pods_trust_class.clone()),
            base_id: self.config.pods_base_id.clone(),
            workdir: Some(self.config.workspace_dir.clone()),
            resources,
            cache_mounts,
            services,
            credential_bindings,
            context: Some(context),
            labels: Some(labels),
        };
        let mut idempotency_key = key.to_owned();
        let pods = self.pods()?;
        // A compatibility retry is another create request. Do not start one
        // after the replacement has consumed the readiness budget.
        for attempt in 0..=3 {
            if deadline.is_some_and(|end| tokio::time::Instant::now() >= end) {
                return Err(Error::Pods("pod readiness deadline expired".into()));
            }
            match pods
                .create_pod_with_trace(&idempotency_key, req.clone(), traceparent)
                .await
            {
                Ok(id) => {
                    return Ok(ProvisionedPod {
                        id,
                        resources: req.resources,
                    })
                }
                Err(Error::Http {
                    status: 400,
                    ref message,
                    ..
                }) if attempt < 3 => {
                    let had_context = req.context.is_some();
                    let had_others = (
                        req.base_id.is_some(),
                        req.workdir.is_some(),
                        req.resources.is_some(),
                        req.cache_mounts.is_some(),
                        req.services.is_some(),
                        req.credential_bindings.is_some(),
                    );
                    if !strip_unknown_pod_fields(&mut req, message) {
                        return Err(Error::Http {
                            status: 400,
                            url: "pods.create_pod".into(),
                            message: message.clone(),
                        });
                    }
                    let only_context_stripped = had_context
                        && req.context.is_none()
                        && had_others
                            == (
                                req.base_id.is_some(),
                                req.workdir.is_some(),
                                req.resources.is_some(),
                                req.cache_mounts.is_some(),
                                req.services.is_some(),
                                req.credential_bindings.is_some(),
                            );
                    idempotency_key = if attempt == 0 && only_context_stripped {
                        format!("{key}-nocontext")
                    } else {
                        format!("{key}-compat-{}", attempt + 1)
                    };
                }
                Err(err) => return Err(err),
            }
        }
        unreachable!("the last create always returns its result")
    }

    pub(super) async fn prepare_workspace<'a>(
        &self,
        claim: &CheckClaim,
        parent_ctx: Option<&TraceContext>,
        pool: &str,
        active: &'a mut Option<ProvisionedPod>,
        preemption_retried: bool,
    ) -> Result<(&'a ProvisionedPod, Option<i64>, String, f64, f64), Error> {
        // Only fetch after admission. Always finish readiness, even on a Git
        // error, so the caller can delete the active pod (including a replacement).
        let (accepted, admission) = tokio::sync::oneshot::channel();
        let provision = async {
            let phase = self.telemetry.phase("pod.provision", parent_ctx, pool);
            let ready = self
                .provision_ready_pod(
                    claim,
                    phase.span.traceparent().as_deref(),
                    active,
                    accepted,
                    preemption_retried,
                )
                .await;
            let prov_secs = phase.span.elapsed_secs();
            let ready = phase.finish(ready);
            ready.map(|(pod, epoch)| (pod, epoch, prov_secs))
        };
        let prepare = async {
            if self.config.git_mode == GitMode::Clone {
                return Ok(None);
            }
            admission
                .await
                .map_err(|_| Error::Pods("pod was not admitted".into()))?;
            let mut phase = self.telemetry.phase("bundle.prepare", parent_ctx, pool);
            let result = self.prepare_repo_bundle(claim).await;
            phase.cache_hit(result.as_ref().is_ok_and(|b| b.cache_hit));
            let elapsed = phase.span.elapsed_secs();
            let result = phase.finish(result);
            result.map(|bundle| Some((bundle, elapsed)))
        };
        let (ready, prepared) = tokio::join!(provision, prepare);
        let (pod, epoch, prov_secs) = ready?;
        let stage_start = Instant::now();
        let checkout = self
            .stage_repo_in_pod(pod, claim, prepared?, parent_ctx, pool)
            .await?;
        let stage_secs = stage_start.elapsed().as_secs_f64();
        Ok((pod, epoch, checkout, prov_secs, stage_secs))
    }

    // Keep the active ID in the caller for cleanup on every error path. No
    // repository staging or execution is reachable until this method returns.
    async fn provision_ready_pod<'a>(
        &self,
        claim: &CheckClaim,
        traceparent: Option<&str>,
        active: &'a mut Option<ProvisionedPod>,
        accepted: tokio::sync::oneshot::Sender<()>,
        preemption_retried: bool,
    ) -> Result<(&'a ProvisionedPod, Option<i64>), Error> {
        let pods = self.pods()?;
        // A reacquired check keeps its ID, but the earlier Pod can already be
        // terminal. Scope retries to this acquisition without exposing the lease token.
        let mut bytes = [0; 16];
        getrandom::fill(&mut bytes)
            .map_err(|err| Error::Pods(format!("cannot create pod request key: {err}")))?;
        let key = format!(
            "check-{}-{:032x}",
            claim.check.id,
            u128::from_be_bytes(bytes)
        );
        let id = &active
            .insert(
                self.provision_pod(claim, traceparent, &key, None, preemption_retried)
                    .await?,
            )
            .id;
        let _ = accepted.send(());
        let timeout = Duration::from_secs(self.config.pod_ready_timeout_secs);
        let deadline = tokio::time::Instant::now() + timeout;
        let expired = |_| Error::Pods("timed out waiting for pod readiness".into());
        let ready = tokio::time::timeout_at(deadline, pods.wait_pod_ready(id, timeout))
            .await
            .map_err(expired)?;
        // Only recover an exhausted readiness read. Terminal pod states,
        // ambiguous creation failures and service startup are not replayable.
        let epoch = match ready {
            Err(Error::Http {
                status: code @ (408 | 502..=504),
                ..
            }) if claim.services.as_ref().is_none_or(Vec::is_empty) => {
                let old = id.clone();
                tokio::time::timeout_at(deadline, async {
                    pods.delete_pod(&old).await?;
                    pods.wait_for_termination(&old).await?;
                    *active = None;
                    self.forge
                        .heartbeat_check(&claim.check.id, &claim.lease_token)
                        .await
                })
                .await
                .map_err(expired)??;
                eprintln!(
                    "warning: check {} replacing pod {old} after readiness HTTP {code}",
                    claim.check.id
                );
                // Never abandon an in-flight create. Keep its ID for deletion
                // even when the response arrives after the readiness deadline.
                let id = &active
                    .insert(
                        self.provision_pod(
                            claim,
                            traceparent,
                            &format!("{key}-replacement"),
                            Some(deadline),
                            true,
                        )
                        .await?,
                    )
                    .id;
                if *id == old {
                    return Err(Error::Pods("replacement returned the previous pod".into()));
                }
                let remaining = deadline
                    .checked_duration_since(tokio::time::Instant::now())
                    .ok_or_else(|| Error::Pods("pod readiness deadline expired".into()))?;
                tokio::time::timeout_at(deadline, async {
                    let epoch = pods.wait_pod_ready(id, remaining).await?;
                    self.forge
                        .heartbeat_check(&claim.check.id, &claim.lease_token)
                        .await?;
                    Ok::<_, Error>(epoch)
                })
                .await
                .map_err(expired)??
            }
            result => result?,
        };
        if tokio::time::Instant::now() >= deadline {
            return Err(Error::Pods("pod readiness deadline expired".into()));
        }
        Ok((active.as_ref().expect("ready pod"), epoch))
    }

    async fn stage_repo_in_pod(
        &self,
        pod: &ProvisionedPod,
        claim: &CheckClaim,
        bundle: Option<(PreparedBundle, f64)>,
        parent_ctx: Option<&TraceContext>,
        pool: &str,
    ) -> Result<String, Error> {
        let mut phase = self.telemetry.phase("bundle.fetch", parent_ctx, pool);
        let warm_base = self.config.pods_base_id.is_some();
        match bundle {
            None => {
                phase.cache_hit(false);
                phase.transfer(0);
                phase.finish(Ok(()))?;
                Ok(build_clone_checkout_script(
                    &claim.git_clone_url,
                    &claim.sha,
                    claim.base_ref.as_deref(),
                    claim.base_sha.as_deref(),
                    warm_base,
                ))
            }
            Some((prepared, prepare_secs)) => {
                let cache_hit = prepared.cache_hit;
                let size_bytes = prepared.size_bytes;
                phase.cache_hit(cache_hit);
                phase.transfer(size_bytes);
                let upload_res = self
                    .pods()?
                    .upload_repo_bundle(
                        &pod.id,
                        claim,
                        &prepared,
                        self.config.inline_file_limit_bytes,
                    )
                    .await;
                let upload_secs = phase.span.elapsed_secs();
                if let Ok(upload) = &upload_res {
                    phase.span.set_bool("ci.bundle.reused", upload.reused);
                    eprintln!(
                        "bundle check={:?} hit={cache_hit} bytes={size_bytes} prepare_s={prepare_secs:.3} upload_s={upload_secs:.3} ok=true reused={} controller_bytes={}",
                        claim.check.id, upload.reused, upload.controller_bytes
                    );
                }
                if upload_res.is_err() {
                    eprintln!(
                        "bundle check={:?} hit={cache_hit} bytes={size_bytes} prepare_s={prepare_secs:.3} upload_s={upload_secs:.3} ok=false",
                        claim.check.id
                    );
                }
                phase.finish(upload_res)?;
                let base_ref = prepared
                    .base_branch
                    .as_deref()
                    .map(|branch| (BUNDLE_BASE_REF, branch));
                if self.config.git_mode == GitMode::Shallow {
                    Ok(build_shallow_checkout_script(
                        &prepared.head_ref,
                        &claim.sha,
                        base_ref,
                        warm_base,
                        pod.checkout_workers(),
                    ))
                } else {
                    Ok(build_bundle_checkout_script(
                        &prepared.head_ref,
                        &claim.sha,
                        base_ref,
                        warm_base,
                        pod.checkout_workers(),
                    ))
                }
            }
        }
    }

    async fn prepare_repo_bundle(&self, claim: &CheckClaim) -> Result<PreparedBundle, Error> {
        let req = BundleRequest::from_claim(
            &self.config,
            claim,
            self.config.git_mode == GitMode::Shallow,
        );
        self.bundle_cache.get_or_build(req, &self.repo_locks).await
    }
}
fn service_spec_to_container(spec: &ServiceSpec) -> ServiceContainerSpec {
    ServiceContainerSpec {
        name: spec.name.clone(),
        image: spec.image.clone(),
        command: spec.command.clone().filter(|c| !c.is_empty()),
        env: spec.env.clone(),
        ports: spec.ports.clone(),
        tmpfs_mount: spec.tmpfs_mount.clone(),
        rootless_builder: spec.rootless_builder,
        privileged: spec.privileged.filter(|&b| b),
        run_as_user: spec.run_as_user,
        run_as_group: spec.run_as_group,
        ephemeral_mounts: spec.ephemeral_mounts.clone(),
        resources: spec.resources.clone(),
    }
}

fn pod_resources_for_claim(claim: &CheckClaim) -> Option<PodResourcesInput> {
    let vcpu_millis = claim
        .cores
        .filter(|&c| c > 0)
        .map(|c| c.saturating_mul(1000));
    let memory_mib = claim
        .memory_gb
        .filter(|&m| m > 0)
        .map(|m| m.saturating_mul(1024));
    if vcpu_millis.is_none() && memory_mib.is_none() {
        return None;
    }
    Some(PodResourcesInput {
        vcpu_millis,
        memory_mib,
        disk_gib: None,
    })
}

fn credential_bindings_for_claim(claim: &CheckClaim) -> Option<Vec<CredentialBindingSpec>> {
    let refs = claim.credential_bindings.as_ref()?;
    let bindings: Vec<CredentialBindingSpec> = refs
        .iter()
        .map(|s| s.trim())
        .filter(|s| !s.is_empty())
        .map(|policy_ref| CredentialBindingSpec {
            name: policy_ref.to_string(),
            delivery_mode: Some(CredentialDeliveryMode::Proxy),
            source_kind: Some(CredentialSourceKind::Identityref),
            source_ref: policy_ref.to_string(),
            source_version: None,
            policy_ref: Some(policy_ref.to_string()),
            upstream_ref: None,
            target_env: None,
            base_url_env: None,
            target_path: None,
            file_mode: None,
        })
        .collect();
    if bindings.is_empty() {
        None
    } else {
        Some(bindings)
    }
}

fn strip_unknown_pod_fields(req: &mut CreatePodInput, message: &str) -> bool {
    let lower = message.to_ascii_lowercase();
    if !lower.contains("unknown") {
        return false;
    }
    let mut changed = false;
    if req.context.is_some() && lower.contains("context") {
        req.context = None;
        changed = true;
    }
    if req.base_id.is_some() && (lower.contains("baseid") || lower.contains("base_id")) {
        req.base_id = None;
        changed = true;
    }
    if req.workdir.is_some() && lower.contains("workdir") {
        req.workdir = None;
        changed = true;
    }
    if req.resources.is_some() && lower.contains("resources") {
        req.resources = None;
        changed = true;
    }
    if req.cache_mounts.is_some()
        && (lower.contains("cachemounts") || lower.contains("cache_mounts"))
    {
        req.cache_mounts = None;
        changed = true;
    }
    if req.services.is_some() && lower.contains("services") {
        req.services = None;
        changed = true;
    }
    if req.credential_bindings.is_some()
        && (lower.contains("credentialbindings") || lower.contains("credential_bindings"))
    {
        req.credential_bindings = None;
        changed = true;
    }
    if !changed {
        // Fallback: if the server rejected unknown fields without naming one
        // we matched above, strip any remaining optional extension fields.
        for slot in [
            req.context.is_some(),
            req.base_id.is_some(),
            req.workdir.is_some(),
            req.resources.is_some(),
            req.cache_mounts.is_some(),
            req.services.is_some(),
            req.credential_bindings.is_some(),
        ] {
            if slot {
                changed = true;
            }
        }
        req.context = None;
        req.base_id = None;
        req.workdir = None;
        req.resources = None;
        req.cache_mounts = None;
        req.services = None;
        req.credential_bindings = None;
    }
    changed
}

/// Decides whether a check attempt is eligible for Spot/preemptible placement.
///
/// Never routes `plan`, checks requiring service sidecars, or preemption replays
/// onto Spot so replayed checks always finish on On-Demand nodes.
pub(super) fn spot_eligible_for_claim(
    mode: &str,
    check_name: &str,
    is_plan: bool,
    has_services: bool,
    preemption_retried: bool,
) -> bool {
    if is_plan || has_services || preemption_retried {
        return false;
    }
    match mode.trim().to_ascii_lowercase().as_str() {
        "shards" => check_name.contains("-shard-"),
        "all_non_plan" | "all" => true,
        _ => false,
    }
}
