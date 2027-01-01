use std::collections::HashMap;
use std::path::Path;

use serde_json::json;
use superschematic_tasks_forge_api_types::validators::{
    validate_append_check_log_input, validate_planned_task, validate_register_runner_input,
    validate_service_spec,
};
use superschematic_tasks_forge_api_types::{
    AppendCheckLogInput, CheckHeartbeatInput, EphemeralMountSpec, RegisterRunnerInput,
    ServiceResourcesSpec, ServiceSpec,
};
use superschematic_tasks_runner::{LocalFileStore, OutputStore};
use superschematic_tasks_sandbox_api_types::validators::{
    validate_complete_transfer_input, validate_create_pod_input, validate_create_transfer_input,
    validate_service_container_spec, validate_write_file_input,
};
use superschematic_tasks_sandbox_api_types::ServiceContainerSpec;

#[test]
fn secret_lease_tokens_are_redacted_in_debug() {
    let hb = CheckHeartbeatInput {
        lease_token: String::from("super-secret-lease-token-xyz"),
    };
    let hb_dbg = format!("{hb:?}");
    assert!(hb_dbg.contains("[secret]"), "expected [secret] in {hb_dbg}");
    assert!(
        !hb_dbg.contains("super-secret-lease-token-xyz"),
        "lease token leaked in Debug: {hb_dbg}"
    );

    let log_in = AppendCheckLogInput {
        lease_token: String::from("another-secret-lease-token"),
        offset: 0,
        chunk: String::from("hello"),
        r#final: Some(true),
    };
    let log_dbg = format!("{log_in:?}");
    assert!(
        log_dbg.contains("[secret]"),
        "expected [secret] in {log_dbg}"
    );
    assert!(
        !log_dbg.contains("another-secret-lease-token"),
        "lease token leaked in Debug: {log_dbg}"
    );
    assert!(
        log_dbg.contains("final: Some(true)"),
        "expected raw-ident field `final` in {log_dbg}"
    );
}

#[test]
fn strict_json_rejects_unknown_fields_on_inputs() {
    let payload = json!({
        "name": "runner-1",
        "trustClass": "untrusted-ci",
        "labels": ["fast"],
        "platforms": ["linux/amd64"],
        "cores": 4,
        "memoryGb": 8,
        "unexpectedTypo": true
    });
    assert!(
        !validate_register_runner_input(&payload).is_empty(),
        "RegisterRunnerInput is @strictJSON and validator must reject unknown keys"
    );
    let err = serde_json::from_value::<RegisterRunnerInput>(payload)
        .expect_err("RegisterRunnerInput serde must reject unknown keys");
    assert!(
        err.to_string().contains("unexpectedTypo") || err.to_string().contains("unknown"),
        "unexpected error: {err}"
    );

    let svc_payload = json!({
        "name": "db",
        "image": "postgres:16",
        "run_as_user": 1000
    });
    assert!(
        !validate_service_spec(&svc_payload).is_empty(),
        "ServiceSpec is @strictJSON and validator must catch snake_case typo `run_as_user`"
    );
    assert!(!validate_service_container_spec(&svc_payload).is_empty());
    serde_json::from_value::<ServiceContainerSpec>(svc_payload.clone())
        .expect_err("ServiceContainerSpec serde must reject unknown keys");
    let err = serde_json::from_value::<ServiceSpec>(svc_payload)
        .expect_err("ServiceSpec serde must reject unknown keys");
    assert!(
        err.to_string().contains("run_as_user") || err.to_string().contains("unknown"),
        "unexpected error: {err}"
    );
}

#[test]
fn both_service_specs_validate_the_shared_fields() {
    let valid = json!({
        "name": "db",
        "image": "postgres:16",
        "ports": [5432],
        "tmpfsMount": "/var/lib/data",
        "ephemeralMounts": [{"mountPath": "/run/db"}],
        "resources": {"memoryMib": 512}
    });
    assert!(validate_service_spec(&valid).is_empty());
    assert!(validate_service_container_spec(&valid).is_empty());

    for (field, value) in [
        ("ports", json!([0])),
        ("ports", json!([70000])),
        ("runAsUser", json!(4_294_967_296_i64)),
        ("tmpfsMount", json!("/")),
        ("tmpfsMount", json!("/var/../etc")),
        ("env", json!({"NESTED": {"bad": 1}})),
        ("command", json!([])),
    ] {
        let mut invalid = valid.clone();
        invalid[field] = value;
        assert!(!validate_service_spec(&invalid).is_empty(), "{invalid}");
        assert!(
            !validate_service_container_spec(&invalid).is_empty(),
            "{invalid}"
        );
    }
}

#[test]
fn scalar_and_security_rules_reject_malicious_inputs() {
    // Path traversal rejected on WriteFileInput and CreateTransferInput.
    assert!(!validate_write_file_input(&json!({
        "path": "../../etc/passwd",
        "contentBase64": "aGVsbG8="
    }))
    .is_empty());

    // Invalid base64 rejected.
    assert!(!validate_write_file_input(&json!({
        "path": "src/main.rs",
        "contentBase64": "not valid base64!!!"
    }))
    .is_empty());

    // Setuid octal mode rejected.
    assert!(!validate_write_file_input(&json!({
        "path": "src/main.rs",
        "contentBase64": "aGVsbG8=",
        "mode": "4755"
    }))
    .is_empty());

    // Valid WriteFileInput accepted.
    assert!(validate_write_file_input(&json!({
        "path": ".tasks-runner/bundle.git",
        "contentBase64": "aGVsbG8=",
        "mode": "0644",
        "expectedSha256": "a".repeat(64)
    }))
    .is_empty());

    // Bad SHA-256 rejected on CompleteTransferInput and CreateTransferInput.
    assert!(!validate_complete_transfer_input(&json!({
        "actualSha256": "not-a-sha256-digest"
    }))
    .is_empty());
    assert!(!validate_create_transfer_input(&json!({
        "direction": "upload",
        "workspacePath": "/absolute/not/allowed",
        "sizeBytes": 10
    }))
    .is_empty());

    // Negative offset / oversized chunk rejected on AppendCheckLogInput.
    assert!(!validate_append_check_log_input(&json!({
        "leaseToken": "tok-1",
        "offset": -1,
        "chunk": "hi"
    }))
    .is_empty());
    assert!(!validate_append_check_log_input(&json!({
        "leaseToken": "tok-1",
        "offset": 0,
        "chunk": "x".repeat(262_145)
    }))
    .is_empty());

    // Invalid cores rejected on PlannedTask.
    assert!(!validate_planned_task(&json!({
        "name": "build",
        "runsOn": ["untrusted-ci"],
        "labels": [],
        "cores": 0,
        "memoryGb": 4,
        "timeoutSeconds": 60,
        "tier": "pr",
        "workHash": "a".repeat(64),
        "hermetic": true,
        "inputDigests": [],
        "uses": []
    }))
    .is_empty());

    // CreatePodInput rejects invalid credential deliveryMode enum.
    assert!(!validate_create_pod_input(&json!({
        "templateId": "tpl-1",
        "credentialBindings": [{
            "name": "cred-1",
            "deliveryMode": "invalid_mode",
            "sourceRef": "ref-1"
        }]
    }))
    .is_empty());
}

#[test]
fn shared_common_types_are_identical_between_forge_and_sandbox() {
    let mount = EphemeralMountSpec {
        mount_path: String::from("/var/lib/buildkit"),
        size_limit_gib: Some(20),
    };
    let res = ServiceResourcesSpec {
        vcpu_millis: Some(2000),
        memory_mib: Some(4096),
        cpu_request_millicores: None,
        cpu_limit_millicores: None,
        memory_request_mib: None,
        memory_limit_mib: None,
        disk_gib: Some(20),
    };
    let forge_svc = ServiceSpec {
        name: String::from("buildkit"),
        image: String::from("moby/buildkit:v0.18.2-rootless"),
        command: None,
        env: Some(HashMap::from([(String::from("FOO"), String::from("bar"))])),
        ports: Some(vec![1234]),
        tmpfs_mount: None,
        rootless_builder: Some(true),
        privileged: None,
        run_as_user: Some(1000),
        run_as_group: Some(1000),
        ephemeral_mounts: Some(vec![mount.clone()]),
        resources: Some(res.clone()),
    };
    let sandbox_mount: superschematic_tasks_sandbox_api_types::EphemeralMountSpec = mount;
    let sandbox_res: superschematic_tasks_sandbox_api_types::ServiceResourcesSpec = res;
    assert_eq!(forge_svc.ephemeral_mounts.unwrap()[0], sandbox_mount);
    assert_eq!(forge_svc.resources.unwrap(), sandbox_res);
}

#[tokio::test]
async fn local_file_store_rejects_traversal_digests_and_shas() {
    let dir = std::env::temp_dir().join(format!("tasks-runner-store-sec-{}", std::process::id()));
    let store = LocalFileStore::new(&dir);
    assert!(store
        .get_blob_to_file("../../etc/passwd", Path::new("/tmp/unused"))
        .await
        .is_err());
    assert!(store.get_plan("../../etc/passwd").await.is_err());
    assert!(store.put_plan("not-hex", b"{}").await.is_err());
}

#[test]
fn env_config_loader_enforces_string_patterns_and_bounds() {
    // Reject non-HTTP forge URL.
    std::env::set_var("TASKS_RUNNER_FORGE_URL", "file:///etc/passwd");
    let err = superschematic_tasks_runner::load_config()
        .expect_err("file:// URL must be rejected by TASKS_RUNNER_FORGE_URL pattern");
    assert!(
        err.to_string().contains("TASKS_RUNNER_FORGE_URL"),
        "unexpected error: {err}"
    );
    std::env::remove_var("TASKS_RUNNER_FORGE_URL");

    // Accept internal single-label HTTP URL (e.g. Kubernetes service DNS).
    std::env::set_var("TASKS_RUNNER_FORGE_URL", "http://forge:4000");
    let cfg = superschematic_tasks_runner::load_config()
        .expect("single-label http://forge:4000 must pass Network.Uri + ^https?://");
    assert_eq!(cfg.tasks_runner_forge_url, "http://forge:4000");
    std::env::remove_var("TASKS_RUNNER_FORGE_URL");

    // Reject path traversal in TASKS_RUNNER_TASK_FILE.
    std::env::set_var("TASKS_RUNNER_TASK_FILE", "../outside/tasks.json");
    let err = superschematic_tasks_runner::load_config()
        .expect_err("path traversal must be rejected by TASKS_RUNNER_TASK_FILE pattern");
    assert!(
        err.to_string().contains("TASKS_RUNNER_TASK_FILE"),
        "unexpected error: {err}"
    );
    std::env::remove_var("TASKS_RUNNER_TASK_FILE");

    // Reject malformed toolchain digest.
    std::env::set_var("TASKS_RUNNER_TOOLCHAIN_DIGEST", "not-a-digest");
    let err = superschematic_tasks_runner::load_config()
        .expect_err("bad digest must be rejected by TASKS_RUNNER_TOOLCHAIN_DIGEST");
    assert!(
        err.to_string().contains("TASKS_RUNNER_TOOLCHAIN_DIGEST"),
        "unexpected error: {err}"
    );
    std::env::remove_var("TASKS_RUNNER_TOOLCHAIN_DIGEST");

    // Reject oversized secret token without leaking its value in ConfigError.
    let huge_secret = format!("secret-marker-{}", "x".repeat(4100));
    std::env::set_var("TASKS_RUNNER_FORGE_TOKEN", &huge_secret);
    let err = superschematic_tasks_runner::load_config()
        .expect_err("oversized token must be rejected by maxLength");
    let msg = err.to_string();
    assert!(msg.contains("TASKS_RUNNER_FORGE_TOKEN"), "got: {msg}");
    assert!(
        !msg.contains("secret-marker-"),
        "secret value leaked into ConfigError: {msg}"
    );
    std::env::remove_var("TASKS_RUNNER_FORGE_TOKEN");
}
