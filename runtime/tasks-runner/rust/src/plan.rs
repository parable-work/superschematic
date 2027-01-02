use std::collections::HashMap;

use serde_json::Value;
use superschematic_tasks::{
    File, Plan, PlanTask, Service as TaskService, TaskKeyState, OUTPUT_KEY_BY_CONTENT,
    OUTPUT_KEY_BY_KEY,
};

use crate::config::RunnerConfig;
use crate::error::Error;
use crate::forge::{
    CheckClaim, EphemeralMountSpec, InputDigest, OutputKeyBy, PlannedTask, PlannedTaskUse,
    ServiceResourcesSpec, ServiceSpec, ShardingSpec, SubmittedPlan,
};

#[derive(Debug, Clone)]
struct SectionMeta {
    runs_on: Vec<String>,
    labels: Vec<String>,
    cores: i64,
    memory_gb: i64,
    timeout_seconds: i64,
    tier: String,
    services: Vec<ServiceSpec>,
    sharding: Option<ShardingSpec>,
}

impl SectionMeta {
    fn defaults(cfg: &RunnerConfig) -> Self {
        Self {
            runs_on: vec![cfg.trust_class.clone()],
            labels: Vec::new(),
            cores: 1,
            memory_gb: 1,
            timeout_seconds: 1800,
            tier: String::from("ci"),
            services: Vec::new(),
            sharding: None,
        }
    }

    fn apply_section(&mut self, val: &Value) {
        let Some(obj) = val.as_object() else {
            return;
        };
        if let Some(arr) = obj.get("runsOn").and_then(Value::as_array) {
            let values: Vec<String> = arr
                .iter()
                .filter_map(Value::as_str)
                .map(ToString::to_string)
                .collect();
            if !values.is_empty() {
                self.runs_on = values;
            }
        } else if let Some(single) = obj.get("runsOn").and_then(Value::as_str) {
            if !single.is_empty() {
                self.runs_on = vec![single.to_string()];
            }
        }
        if let Some(arr) = obj.get("labels").and_then(Value::as_array) {
            self.labels = arr
                .iter()
                .filter_map(Value::as_str)
                .map(ToString::to_string)
                .collect();
        }
        if let Some(n) = obj.get("cores").and_then(Value::as_i64) {
            if n > 0 {
                self.cores = n;
            }
        }
        if let Some(n) = obj.get("memoryGb").and_then(Value::as_i64) {
            if n > 0 {
                self.memory_gb = n;
            }
        }
        if let Some(n) = obj.get("timeoutSeconds").and_then(Value::as_i64) {
            if n > 0 {
                self.timeout_seconds = n;
            }
        }
        if let Some(t) = obj.get("tier").and_then(Value::as_str) {
            if !t.is_empty() {
                self.tier = t.to_string();
            }
        }
        if let Some(arr) = obj.get("services").and_then(Value::as_array) {
            let parsed: Vec<ServiceSpec> = arr.iter().filter_map(parse_service_spec).collect();
            self.services = parsed;
        }
        if let Some(val) = obj.get("sharding") {
            if val.is_null() {
                self.sharding = None;
            } else if let Some(spec) = parse_sharding_spec(val) {
                self.sharding = Some(spec);
            }
        }
    }
}

fn parse_sharding_spec(val: &Value) -> Option<ShardingSpec> {
    let obj = val.as_object()?;
    let max_shards = positive_i64(obj.get("maxShards").or_else(|| obj.get("max_shards")))?;
    let target_duration_seconds = positive_i64(
        obj.get("targetDurationSeconds")
            .or_else(|| obj.get("target_duration_seconds")),
    )?;
    let min_shards = positive_i64(obj.get("minShards").or_else(|| obj.get("min_shards")))
        .unwrap_or(1)
        .clamp(1, max_shards);
    Some(ShardingSpec {
        min_shards,
        max_shards,
        target_duration_seconds,
    })
}

fn parse_service_spec(val: &Value) -> Option<ServiceSpec> {
    let obj = val.as_object()?;
    let name = obj.get("name")?.as_str()?.trim();
    let image = obj.get("image")?.as_str()?.trim();
    if name.is_empty() || image.is_empty() {
        return None;
    }
    let command = obj
        .get("command")
        .and_then(Value::as_array)
        .and_then(|arr| {
            let parsed: Option<Vec<String>> = arr
                .iter()
                .map(|v| v.as_str().map(ToString::to_string))
                .collect();
            parsed.filter(|c| !c.is_empty())
        });
    let env = obj.get("env").and_then(Value::as_object).and_then(|map| {
        let mut parsed = HashMap::new();
        for (k, v) in map {
            if let Some(s) = v.as_str() {
                parsed.insert(k.clone(), s.to_string());
            }
        }
        if parsed.is_empty() {
            None
        } else {
            Some(parsed)
        }
    });
    let ports = obj.get("ports").and_then(Value::as_array).map(|arr| {
        arr.iter()
            .filter_map(Value::as_i64)
            .filter(|p| (1..=65_535).contains(p))
            .collect::<Vec<_>>()
    });
    let tmpfs_mount = obj
        .get("tmpfsMount")
        .or_else(|| obj.get("tmpfs_mount"))
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .map(ToString::to_string);
    let rootless_builder = obj
        .get("rootlessBuilder")
        .or_else(|| obj.get("rootless_builder"))
        .and_then(Value::as_bool);
    let privileged = obj
        .get("privileged")
        .and_then(Value::as_bool)
        .filter(|&b| b);
    let run_as_user = positive_i64(obj.get("runAsUser").or_else(|| obj.get("run_as_user")));
    let run_as_group = positive_i64(obj.get("runAsGroup").or_else(|| obj.get("run_as_group")));
    let ephemeral_mounts = obj
        .get("ephemeralMounts")
        .or_else(|| obj.get("ephemeral_mounts"))
        .and_then(Value::as_array)
        .map(|arr| {
            arr.iter()
                .filter_map(parse_ephemeral_mount)
                .collect::<Vec<_>>()
        })
        .filter(|m| !m.is_empty());
    let resources = obj.get("resources").and_then(parse_service_resources);
    Some(ServiceSpec {
        name: name.to_string(),
        image: image.to_string(),
        command,
        env,
        ports: ports.filter(|p| !p.is_empty()),
        tmpfs_mount,
        rootless_builder,
        privileged,
        run_as_user,
        run_as_group,
        ephemeral_mounts,
        resources,
    })
}

fn merge_task_services(target: &mut Vec<ServiceSpec>, declared: &[TaskService]) {
    if declared.is_empty() {
        return;
    }
    if target.is_empty() {
        *target = declared
            .iter()
            .map(|svc| ServiceSpec {
                name: svc.name.clone(),
                image: svc.image.clone(),
                command: (!svc.command.is_empty()).then(|| svc.command.clone()),
                env: None,
                ports: None,
                tmpfs_mount: None,
                rootless_builder: None,
                privileged: svc.privileged.then_some(true),
                run_as_user: None,
                run_as_group: None,
                ephemeral_mounts: None,
                resources: None,
            })
            .collect();
        return;
    }
    for svc in target.iter_mut() {
        if let Some(d) = declared.iter().find(|d| d.name == svc.name) {
            if svc.command.is_none() && !d.command.is_empty() {
                svc.command = Some(d.command.clone());
            }
            if svc.privileged.is_none() && d.privileged {
                svc.privileged = Some(true);
            }
        }
    }
}

fn positive_i64(val: Option<&Value>) -> Option<i64> {
    val.and_then(Value::as_i64).filter(|&n| n > 0)
}

fn parse_ephemeral_mount(val: &Value) -> Option<EphemeralMountSpec> {
    let obj = val.as_object()?;
    let mount_path = obj
        .get("mountPath")
        .or_else(|| obj.get("mount_path"))
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|s| !s.is_empty())?
        .to_string();
    let size_limit_gib = positive_i64(
        obj.get("sizeLimitGib")
            .or_else(|| obj.get("size_limit_gib")),
    );
    Some(EphemeralMountSpec {
        mount_path,
        size_limit_gib,
    })
}

fn parse_service_resources(val: &Value) -> Option<ServiceResourcesSpec> {
    let obj = val.as_object()?;
    let spec = ServiceResourcesSpec {
        vcpu_millis: positive_i64(obj.get("vcpuMillis").or_else(|| obj.get("vcpu_millis"))),
        memory_mib: positive_i64(obj.get("memoryMib").or_else(|| obj.get("memory_mib"))),
        cpu_request_millicores: positive_i64(
            obj.get("cpuRequestMillicores")
                .or_else(|| obj.get("cpu_request_millicores")),
        ),
        cpu_limit_millicores: positive_i64(
            obj.get("cpuLimitMillicores")
                .or_else(|| obj.get("cpu_limit_millicores")),
        ),
        memory_request_mib: positive_i64(
            obj.get("memoryRequestMib")
                .or_else(|| obj.get("memory_request_mib")),
        ),
        memory_limit_mib: positive_i64(
            obj.get("memoryLimitMib")
                .or_else(|| obj.get("memory_limit_mib")),
        ),
        disk_gib: positive_i64(obj.get("diskGib").or_else(|| obj.get("disk_gib"))),
    };
    if spec.vcpu_millis.is_none()
        && spec.memory_mib.is_none()
        && spec.cpu_request_millicores.is_none()
        && spec.cpu_limit_millicores.is_none()
        && spec.memory_request_mib.is_none()
        && spec.memory_limit_mib.is_none()
        && spec.disk_gib.is_none()
    {
        None
    } else {
        Some(spec)
    }
}

/// Translates a decoded [`Plan`] and [`File`] into the forge's [`SubmittedPlan`]
/// payload while preserving `plan.order`.
pub fn translate_plan(
    plan: &Plan,
    file: &File,
    cfg: &RunnerConfig,
    claim: &CheckClaim,
) -> Result<SubmittedPlan, Error> {
    let mut base_meta = SectionMeta::defaults(cfg);
    if let Some(sec) = file.sections.get(&cfg.section) {
        base_meta.apply_section(sec);
    }
    if let Some(sec) = plan.sections.get(&cfg.section) {
        base_meta.apply_section(sec);
    }

    let mut tasks_out = Vec::with_capacity(plan.order.len());
    for name in &plan.order {
        let plan_task = plan.tasks.get(name).ok_or_else(|| {
            Error::Execution(format!(
                "plan order references task {name:?} missing from plan.tasks"
            ))
        })?;

        let platform = resolve_task_platform(plan_task, file, name);
        let (image_digest, toolchain) =
            resolve_task_env(plan_task, file, name, platform.as_deref(), claim, cfg);

        let source_task = file.tasks.get(name).or_else(|| {
            (!plan_task.source_task.is_empty())
                .then(|| file.tasks.get(&plan_task.source_task))
                .flatten()
        });
        let source_family = (!plan_task.family.is_empty())
            .then(|| file.families.get(&plan_task.family))
            .flatten();

        let mut meta = base_meta.clone();
        if let Some(ref plat) = platform {
            if let Some(prof) = file.platforms.get(plat) {
                if let Some(sec) = prof.sections.get(&cfg.section) {
                    meta.apply_section(sec);
                }
            }
        }
        if let Some(file_task) = source_task {
            if let Some(sec) = file_task.sections.get(&cfg.section) {
                meta.apply_section(sec);
            }
        } else if let Some(fam) = source_family {
            if let Some(sec) = fam.sections.get(&cfg.section) {
                meta.apply_section(sec);
            }
        }
        if let Some(sec) = plan_task.sections.get(&cfg.section) {
            meta.apply_section(sec);
        }
        if let Some(file_task) = source_task {
            merge_task_services(&mut meta.services, &file_task.services);
        } else if let Some(fam) = source_family {
            merge_task_services(&mut meta.services, &fam.services);
        }

        let work_hash = if !plan_task.work_hash.is_empty() {
            plan_task.work_hash.clone()
        } else {
            file.work_hash(name)?
        };

        let (hermetic, input_key, pre_key) = match plan_task.key_state()? {
            TaskKeyState::Ready(k) => (true, Some(k.to_string()), None),
            TaskKeyState::Pending { pre_key, .. } => (true, None, Some(pre_key.to_string())),
            TaskKeyState::NonHermetic => (false, None, None),
        };

        let input_digests = plan_task
            .inputs
            .iter()
            .map(|inp| InputDigest {
                kind: inp.kind.clone(),
                digest: inp.digest.clone(),
                files: i64::try_from(inp.files).unwrap_or(i64::MAX),
            })
            .collect();

        let uses = plan_task
            .uses
            .iter()
            .map(|u| PlannedTaskUse {
                task: u.task.clone(),
                output: u.output.clone(),
                key_by: lookup_output_key_by(plan, file, &u.task, &u.output),
            })
            .collect();

        tasks_out.push(PlannedTask {
            name: name.clone(),
            runs_on: meta.runs_on,
            labels: meta.labels,
            cores: meta.cores,
            memory_gb: meta.memory_gb,
            timeout_seconds: meta.timeout_seconds,
            tier: meta.tier,
            work_hash,
            base_work_hash: plan_task.base_work_hash.clone(),
            hermetic,
            input_key,
            pre_key,
            input_digests,
            image_digest,
            toolchain,
            platform,
            uses,
            services: if meta.services.is_empty() {
                None
            } else {
                Some(meta.services)
            },
            sharding: meta.sharding,
        });
    }

    Ok(SubmittedPlan {
        version: i64::from(plan.version),
        commit: plan.commit.clone(),
        base: if plan.base.is_empty() {
            None
        } else {
            Some(plan.base.clone())
        },
        key_version: plan.key_version.clone(),
        tasks: tasks_out,
    })
}

fn resolve_task_platform(plan_task: &PlanTask, file: &File, name: &str) -> Option<String> {
    if !plan_task.platform.is_empty() {
        return Some(plan_task.platform.clone());
    }
    let plat = file.platform_of(name);
    if !plat.is_empty() {
        return Some(plat.to_string());
    }
    None
}

fn resolve_task_env(
    plan_task: &PlanTask,
    file: &File,
    name: &str,
    platform: Option<&str>,
    claim: &CheckClaim,
    cfg: &RunnerConfig,
) -> (Option<String>, Option<String>) {
    // Respect the task's own declared environment (from expanded plan metadata
    // or the committed task file) before falling back to the plan claim's
    // environment so a host-executed plan never overwrites container-image
    // tasks and vice versa.
    if !plan_task.toolchain.is_empty() {
        return (None, Some(plan_task.toolchain.clone()));
    }
    if !plan_task.image.is_empty() {
        return (Some(plan_task.image.clone()), None);
    }
    if let Some(plat) = platform {
        let (own_img, own_tc) = if let Some(t) = file.tasks.get(name).or_else(|| {
            (!plan_task.source_task.is_empty())
                .then(|| file.tasks.get(&plan_task.source_task))
                .flatten()
        }) {
            (t.image.as_str(), t.toolchain.as_str())
        } else if let Some(fam) = (!plan_task.family.is_empty())
            .then(|| file.families.get(&plan_task.family))
            .flatten()
        {
            (fam.image.as_str(), fam.toolchain.as_str())
        } else {
            ("", "")
        };
        let (img, tc) = file.resolve_env(plat, own_img, own_tc);
        if !tc.is_empty() {
            return (None, Some(tc.to_string()));
        }
        if !img.is_empty() {
            return (Some(img.to_string()), None);
        }
    }
    let file_tc = file.toolchain_of(name);
    if !file_tc.is_empty() {
        return (None, Some(file_tc.to_string()));
    }
    let file_img = file.image_of(name);
    if !file_img.is_empty() {
        return (Some(file_img.to_string()), None);
    }
    if let Some(ref tc) = claim.toolchain {
        if !tc.is_empty() {
            return (None, Some(tc.clone()));
        }
    }
    if let Some(ref digest) = claim.image_digest {
        if !digest.is_empty() {
            return (Some(digest.clone()), None);
        }
    }
    if let Some(ref digest) = cfg.plan_image_digest {
        if !digest.is_empty() {
            return (Some(digest.clone()), None);
        }
    }
    if let Some(ref tc) = cfg.toolchain_digest {
        if !tc.is_empty() {
            return (None, Some(tc.clone()));
        }
    }
    (None, None)
}

fn lookup_output_key_by(
    plan: &Plan,
    file: &File,
    task_name: &str,
    output_name: &str,
) -> OutputKeyBy {
    let raw = if let Some(pt) = plan.tasks.get(task_name) {
        pt.outputs
            .as_ref()
            .and_then(|outs| outs.iter().find(|o| o.name == output_name))
            .map(|o| o.effective_key_by())
    } else {
        None
    }
    .or_else(|| {
        file.tasks
            .get(task_name)
            .and_then(|t| t.outputs.iter().find(|o| o.name == output_name))
            .map(|o| o.effective_key_by())
    })
    .unwrap_or(OUTPUT_KEY_BY_KEY);

    match raw {
        OUTPUT_KEY_BY_CONTENT => OutputKeyBy::Content,
        _ => OutputKeyBy::Key,
    }
}
