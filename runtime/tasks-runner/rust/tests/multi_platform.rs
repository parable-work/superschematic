use std::collections::BTreeMap;
use std::path::PathBuf;

use serde_json::json;
use superschematic_tasks::{decode_file, decode_plan};
use superschematic_tasks_runner::{
    forge, translate_plan, ExecutorMode, GitMode, RunnerConfig, DEFAULT_INLINE_FILE_LIMIT_BYTES,
};

fn test_runner_config() -> RunnerConfig {
    RunnerConfig {
        executor: ExecutorMode::Sandbox,
        forge_url: String::from("http://127.0.0.1:1"),
        forge_token: None,
        pods_url: String::from("http://127.0.0.1:2"),
        pods_token: None,
        pods_template_id: None,
        pods_base_id: None,
        pods_image_ref: String::from("local:shell"),
        pods_trust_class: String::from("untrusted"),
        cache_mounts: Vec::new(),
        image_map: BTreeMap::new(),
        workspace_dir: String::from("/workspace"),
        pod_ready_timeout_secs: 30,
        inline_file_limit_bytes: DEFAULT_INLINE_FILE_LIMIT_BYTES,
        toolchain_digest: None,
        host_workdir: None,
        host_env_allow: Vec::new(),
        name: String::from("multi-plat-runner"),
        trust_class: String::from("ci-default"),
        platform: String::from("linux/amd64"),
        labels: Vec::new(),
        section: String::from("runner"),
        task_file: String::from("ci/tasks.json"),
        plan_bin: String::from("superschematic"),
        plan_image_digest: None,
        output_store: PathBuf::from("/tmp/multi-plat-store"),
        output_store_url: None,
        output_store_token: None,
        gcs_metadata_url: None,
        listen_addr: None,
        cores: 4,
        memory_gb: 8,
        hardware_class: None,
        runtime_class: None,
        storage_tier: None,
        max_concurrency: 2,
        poll_interval_ms: 10,
        git_mode: GitMode::Bundle,
        once: true,
    }
}

#[test]
fn translate_plan_preserves_multi_platform_profiles_sections_and_inherited_services() {
    let linux_amd64_img = "sha256:1111111111111111111111111111111111111111111111111111111111111111";
    let linux_arm64_img = "sha256:2222222222222222222222222222222222222222222222222222222222222222";
    let darwin_tc = "sha256:3333333333333333333333333333333333333333333333333333333333333333";
    let svc_digest = "sha256:4444444444444444444444444444444444444444444444444444444444444444";
    let sha = "a".repeat(40);

    let file_json = json!({
        "version": 2,
        "platforms": {
            "darwin/arm64": {
                "toolchain": darwin_tc,
                "sections": {
                    "runner": {
                        "runsOn": ["native-macos"],
                        "labels": ["arch=arm64", "os=darwin"]
                    }
                }
            },
            "linux/amd64": {
                "image": linux_amd64_img,
                "sections": {
                    "runner": {
                        "runsOn": ["ci-amd64"],
                        "labels": ["arch=amd64"]
                    }
                }
            },
            "linux/arm64": {
                "image": linux_arm64_img,
                "sections": {
                    "runner": {
                        "runsOn": ["ci-arm64"],
                        "labels": ["arch=arm64"]
                    }
                }
            }
        },
        "tasks": {
            "build": {
                "run": ["make", "build", "TARGET={platform}"],
                "platforms": ["darwin/arm64", "linux/amd64", "linux/arm64"],
                "services": [
                    {
                        "name": "cache",
                        "image": format!("redis@{svc_digest}"),
                        "command": ["redis-server", "--save", ""]
                    }
                ],
                "hermetic": true,
                "sections": {
                    "runner": {
                        "cores": 4,
                        "memoryGb": 8
                    }
                }
            }
        },
        "families": {
            "unit-test": {
                "over": { "kind": "go-module" },
                "run": ["go", "test", "./..."],
                "platforms": ["linux/amd64", "linux/arm64"],
                "services": [
                    {
                        "name": "dind",
                        "image": format!("docker@{svc_digest}"),
                        "privileged": true
                    }
                ],
                "hermetic": true
            }
        }
    });

    // Simulate an expanded plan emitted by `tasks plan`, including one member
    // (`build-linux-arm64`) whose plan entry omits `image`/`sections` to verify
    // fallback resolution through `sourceTask` and `file.platforms[platform]`.
    let plan_json = json!({
        "version": 2,
        "keyVersion": "4:sha256",
        "commit": sha,
        "base": "6".repeat(64),
        "order": [
            "build-darwin-arm64",
            "build-linux-amd64",
            "build-linux-arm64",
            "unit-test-core-linux-amd64"
        ],
        "tasks": {
            "build-darwin-arm64": {
                "workHash": "1".repeat(64),
                "baseWorkHash": "5".repeat(64),
                "key": "a".repeat(64),
                "inputs": [],
                "sourceTask": "build",
                "platform": "darwin/arm64",
                "toolchain": darwin_tc,
                "run": ["make", "build", "TARGET=darwin/arm64"],
                "sections": {
                    "runner": {
                        "runsOn": ["native-macos"],
                        "labels": ["arch=arm64", "os=darwin"],
                        "cores": 4,
                        "memoryGb": 8
                    }
                }
            },
            "build-linux-amd64": {
                "workHash": "2".repeat(64),
                "key": "b".repeat(64),
                "inputs": [],
                "sourceTask": "build",
                "platform": "linux/amd64",
                "image": linux_amd64_img,
                "run": ["make", "build", "TARGET=linux/amd64"],
                "sections": {
                    "runner": {
                        "runsOn": ["ci-amd64"],
                        "labels": ["arch=amd64"],
                        "cores": 4,
                        "memoryGb": 8,
                        "services": [
                            { "name": "cache", "image": "redis:7", "ports": [6379] }
                        ]
                    }
                }
            },
            "build-linux-arm64": {
                "workHash": "3".repeat(64),
                "key": "c".repeat(64),
                "inputs": [],
                "sourceTask": "build",
                "platform": "linux/arm64",
                "run": ["make", "build", "TARGET=linux/arm64"]
            },
            "unit-test-core-linux-amd64": {
                "workHash": "4".repeat(64),
                "key": "d".repeat(64),
                "inputs": [],
                "family": "unit-test",
                "unit": "core",
                "unitDir": "pkg/core",
                "platform": "linux/amd64",
                "image": linux_amd64_img,
                "run": ["go", "test", "./..."],
                "sections": {
                    "runner": {
                        "runsOn": ["ci-amd64"],
                        "labels": ["arch=amd64"],
                        "services": [
                            { "name": "dind", "image": "docker:27-dind", "ports": [2375] }
                        ]
                    }
                }
            }
        }
    });

    let file = decode_file(&serde_json::to_vec(&file_json).unwrap()).expect("decode task file");
    let plan = decode_plan(&serde_json::to_vec(&plan_json).unwrap()).expect("decode plan");
    let claim: forge::CheckClaim = serde_json::from_value(json!({
        "check": { "id": "chk-plan", "name": "plan", "pipelineRunId": "run-mp", "sha": sha },
        "repository": "acme/multi",
        "gitCloneUrl": "https://example.invalid/repo.git",
        "sha": sha,
        "uses": [],
        "leaseToken": "lease-mp"
    }))
    .expect("decode claim");

    let submitted = translate_plan(&plan, &file, &test_runner_config(), &claim)
        .expect("translate multi-platform plan");
    assert_eq!(submitted.tasks.len(), 4);
    assert_eq!(submitted.tasks[0].base_work_hash, Some("5".repeat(64)));
    assert!(submitted.tasks[1].base_work_hash.is_none());

    assert_darwin_task(&submitted.tasks[0], darwin_tc);
    assert_linux_amd64_task(&submitted.tasks[1], linux_amd64_img);
    assert_linux_arm64_fallback_task(&submitted.tasks[2], linux_arm64_img);
    assert_family_member_task(&submitted.tasks[3]);

    // All expanded tasks have distinct work hashes and input keys.
    assert_ne!(submitted.tasks[0].work_hash, submitted.tasks[1].work_hash);
    assert_ne!(submitted.tasks[1].work_hash, submitted.tasks[2].work_hash);
    assert_ne!(submitted.tasks[0].input_key, submitted.tasks[1].input_key);
    assert_ne!(submitted.tasks[1].input_key, submitted.tasks[2].input_key);
}

fn assert_darwin_task(mac: &forge::PlannedTask, darwin_tc: &str) {
    assert_eq!(mac.name, "build-darwin-arm64");
    assert_eq!(mac.platform.as_deref(), Some("darwin/arm64"));
    assert_eq!(mac.toolchain.as_deref(), Some(darwin_tc));
    assert_eq!(mac.image_digest, None);
    assert_eq!(mac.runs_on, vec!["native-macos"]);
    assert_eq!(mac.labels, vec!["arch=arm64", "os=darwin"]);
    assert_eq!(mac.cores, 4);
    assert_eq!(mac.memory_gb, 8);
    let mac_svcs = mac.services.as_ref().expect("inherited core services");
    assert_eq!(mac_svcs.len(), 1);
    assert_eq!(mac_svcs[0].name, "cache");
    assert_eq!(
        mac_svcs[0].command.as_deref(),
        Some(
            &[
                "redis-server".to_string(),
                "--save".to_string(),
                String::new()
            ][..]
        )
    );
}

fn assert_linux_amd64_task(amd64: &forge::PlannedTask, linux_amd64_img: &str) {
    assert_eq!(amd64.name, "build-linux-amd64");
    assert_eq!(amd64.platform.as_deref(), Some("linux/amd64"));
    assert_eq!(amd64.image_digest.as_deref(), Some(linux_amd64_img));
    assert_eq!(amd64.toolchain, None);
    assert_eq!(amd64.runs_on, vec!["ci-amd64"]);
    let amd64_svcs = amd64.services.as_ref().expect("merged services");
    assert_eq!(amd64_svcs[0].image, "redis:7");
    assert_eq!(amd64_svcs[0].ports, Some(vec![6379]));
    assert_eq!(
        amd64_svcs[0].command.as_deref(),
        Some(
            &[
                "redis-server".to_string(),
                "--save".to_string(),
                String::new()
            ][..]
        )
    );
}

fn assert_linux_arm64_fallback_task(arm64: &forge::PlannedTask, linux_arm64_img: &str) {
    assert_eq!(arm64.name, "build-linux-arm64");
    assert_eq!(arm64.platform.as_deref(), Some("linux/arm64"));
    assert_eq!(arm64.image_digest.as_deref(), Some(linux_arm64_img));
    assert_eq!(arm64.toolchain, None);
    assert_eq!(arm64.runs_on, vec!["ci-arm64"]);
    assert_eq!(arm64.labels, vec!["arch=arm64"]);
    assert_eq!(arm64.cores, 4);
    assert_eq!(arm64.memory_gb, 8);
    assert!(arm64
        .services
        .as_ref()
        .is_some_and(|s| s.len() == 1 && s[0].command.is_some()));
}

fn assert_family_member_task(fam: &forge::PlannedTask) {
    assert_eq!(fam.name, "unit-test-core-linux-amd64");
    assert_eq!(fam.platform.as_deref(), Some("linux/amd64"));
    let fam_svcs = fam.services.as_ref().expect("family services");
    assert_eq!(fam_svcs[0].name, "dind");
    assert_eq!(fam_svcs[0].image, "docker:27-dind");
    assert_eq!(fam_svcs[0].privileged, Some(true));
}
