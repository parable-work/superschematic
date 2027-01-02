use std::collections::BTreeMap;
use std::fs;
use std::path::PathBuf;
use std::sync::atomic::{AtomicU64, Ordering};

use serde_json::{json, Value};
use sha2::{Digest, Sha256};
use superschematic_tasks::{
    canonical_json, check_path, check_pattern, complete_key, covers, decode_file, decode_plan,
    digest_image, digest_paths, digest_paths_with_matches, digest_value, has_wildcard,
    literal_prefix, match_exact, matched_paths, may_write_under, platform_slug, split_platform,
    Await, AwaitedValue, File, Input, Output, Plan, PlanInput, PlanTask, PlatformProfile, Service,
    Task, TaskKeyState, TestReport, Use, AWAIT_BY_CONTENT, AWAIT_BY_KEY, FILE_VERSION, INPUT_PATH,
    OUTPUT_IMAGE, OUTPUT_KEY_BY_CONTENT, OUTPUT_KEY_BY_KEY, OUTPUT_PATHS, OUTPUT_VALUE,
    PLAN_VERSION, TEST_REPORT_JUNIT,
};

fn sha256_hex(s: &str) -> String {
    let digest = Sha256::digest(s.as_bytes());
    let mut out = String::with_capacity(64);
    for b in digest {
        out.push_str(&format!("{b:02x}"));
    }
    out
}

struct TempDir(PathBuf);

impl TempDir {
    fn new(label: &str) -> Self {
        static COUNTER: AtomicU64 = AtomicU64::new(0);
        let id = COUNTER.fetch_add(1, Ordering::Relaxed);
        let dir = std::env::temp_dir().join(format!(
            "superschematic-tasks-{label}-{}-{id}",
            std::process::id()
        ));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).expect("create temp dir");
        Self(dir)
    }

    fn path(&self) -> &std::path::Path {
        &self.0
    }
}

impl Drop for TempDir {
    fn drop(&mut self) {
        let _ = fs::remove_dir_all(&self.0);
    }
}

fn write_file(root: &std::path::Path, rel: &str, content: &str, executable: bool) {
    let p = root.join(rel);
    if let Some(parent) = p.parent() {
        fs::create_dir_all(parent).expect("create parent dirs");
    }
    fs::write(&p, content).expect("write file");
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let mode = if executable { 0o755 } else { 0o644 };
        fs::set_permissions(&p, fs::Permissions::from_mode(mode)).expect("chmod");
    }
    #[cfg(not(unix))]
    let _ = executable;
}

#[test]
fn golden_task_file_and_plans_round_trip_byte_for_byte() {
    let tasks_golden: &[u8] =
        include_bytes!("../../../../internal/tasks/testdata/tasks.golden.json");
    let plan_sha1_golden: &[u8] =
        include_bytes!("../../../../internal/tasks/testdata/plan.sha1.golden.json");
    let plan_sha256_golden: &[u8] =
        include_bytes!("../../../../internal/tasks/testdata/plan.sha256.golden.json");

    let file = decode_file(tasks_golden).expect("decode tasks.golden.json");
    assert_eq!(file.version, FILE_VERSION);
    assert_eq!(file.names(), vec!["lint", "schema-build", "smoke", "test"]);
    let reencoded_file = file.encode().expect("encode tasks.golden.json");
    assert_eq!(
        String::from_utf8(reencoded_file).unwrap(),
        String::from_utf8(tasks_golden.to_vec()).unwrap(),
        "tasks.golden.json round-trip drifted"
    );

    for (label, golden) in [
        ("plan.sha1.golden.json", plan_sha1_golden),
        ("plan.sha256.golden.json", plan_sha256_golden),
    ] {
        let plan = decode_plan(golden).unwrap_or_else(|e| panic!("decode {label}: {e}"));
        assert_eq!(plan.version, PLAN_VERSION);
        assert_eq!(plan.order, vec!["lint", "schema-build", "test", "smoke"]);
        assert!(matches!(
            plan.tasks["lint"].key_state().unwrap(),
            TaskKeyState::Ready(_)
        ));
        assert_eq!(
            plan.tasks["smoke"].key_state().unwrap(),
            TaskKeyState::NonHermetic
        );
        let reencoded = plan
            .encode()
            .unwrap_or_else(|e| panic!("encode {label}: {e}"));
        assert_eq!(
            String::from_utf8(reencoded).unwrap(),
            String::from_utf8(golden.to_vec()).unwrap(),
            "{label} round-trip drifted"
        );
    }

    // Verify canonical work_hash parity for every task in tasks.golden.json
    // against the exact SHA-256 digests pinned in Go's tasks/tasks_test.go.
    for (name, expected) in [
        (
            "lint",
            "de01c0115184212e135b3746b2fc91f5180bc28b65af3228b72c42e0dfddd487",
        ),
        (
            "schema-build",
            "5acce099389c00d300d527d9cca80bb5642b4aaa01062c9055e94ebf7e855231",
        ),
        (
            "smoke",
            "16163f1a724701f2a636d6bf473d25b9c0a461082eed11dd5e7ef6e2c3fd9c25",
        ),
        (
            "test",
            "6929dfc7b616d8e9354c48661053df7c0c642f793dcb4b6bfe9fc0a795a44921",
        ),
    ] {
        assert_eq!(
            file.work_hash(name).unwrap(),
            expected,
            "work_hash({name:?}) must match Go byte-for-byte"
        );
    }
}

#[test]
fn canonical_json_is_key_order_independent_and_no_html_escape() {
    let a: Value = serde_json::from_str(r#"{"z":1,"a":{"d":"x<y&z>","b":2}}"#).unwrap();
    let b: Value = serde_json::from_str(r#"{"a":{"b":2,"d":"x<y&z>"},"z":1}"#).unwrap();
    let ca = canonical_json(&a).unwrap();
    let cb = canonical_json(&b).unwrap();
    assert_eq!(ca, cb);
    assert_eq!(
        String::from_utf8(ca).unwrap(),
        r#"{"a":{"b":2,"d":"x<y&z>"},"z":1}"#
    );
}

#[test]
fn multi_platform_profiles_toolchain_and_work_hash() {
    let img_linux = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918";
    let img_arm = "sha256:7b2f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2919";
    let tc_a = "sha256:1111111111111111111111111111111111111111111111111111111111111111";
    let tc_b = "sha256:2222222222222222222222222222222222222222222222222222222222222222";

    assert_eq!(platform_slug("darwin/arm64"), "darwin-arm64");
    assert_eq!(split_platform("linux/amd64"), ("linux", "amd64"));

    let mut platforms = BTreeMap::new();
    platforms.insert(
        "linux/arm64".to_string(),
        PlatformProfile {
            image: img_arm.to_string(),
            toolchain: String::new(),
            sections: BTreeMap::new(),
        },
    );
    platforms.insert(
        "darwin/arm64".to_string(),
        PlatformProfile {
            image: String::new(),
            toolchain: tc_a.to_string(),
            sections: BTreeMap::from([("github".to_string(), json!({"runsOn": "macos-15"}))]),
        },
    );

    let mut tasks = BTreeMap::new();
    tasks.insert(
        "linux-test".to_string(),
        Task {
            run: vec!["go".into(), "test".into()],
            inputs: vec![],
            uses: vec![],
            after: vec![],
            outputs: vec![],
            test_reports: vec![],
            services: vec![],
            env: BTreeMap::new(),
            image: String::new(),
            toolchain: String::new(),
            platform: String::new(),
            platforms: vec![],
            hermetic: true,
            sections: BTreeMap::new(),
        },
    );
    tasks.insert(
        "darwin-test".to_string(),
        Task {
            run: vec!["swift".into(), "test".into()],
            inputs: vec![],
            uses: vec![],
            after: vec![],
            outputs: vec![],
            test_reports: vec![],
            services: vec![],
            env: BTreeMap::new(),
            image: String::new(),
            toolchain: String::new(),
            platform: "darwin/arm64".to_string(),
            platforms: vec![],
            hermetic: true,
            sections: BTreeMap::new(),
        },
    );
    tasks.insert(
        "build".to_string(),
        Task {
            run: vec!["build".into(), "--target".into(), "{platform}".into()],
            inputs: vec![Input {
                kind: INPUT_PATH.to_string(),
                spec: Some(json!({"paths": ["src"]})),
            }],
            uses: vec![],
            after: vec![],
            outputs: vec![Output {
                name: "bin".into(),
                kind: OUTPUT_PATHS.into(),
                paths: vec!["dist/{platform.os}-{platform.arch}/app".into()],
                key_by: OUTPUT_KEY_BY_CONTENT.into(),
            }],
            test_reports: vec![],
            services: vec![],
            env: BTreeMap::new(),
            image: String::new(),
            toolchain: String::new(),
            platform: String::new(),
            platforms: vec!["darwin/arm64".into(), "linux/amd64".into()],
            hermetic: true,
            sections: BTreeMap::new(),
        },
    );

    let file = File {
        version: FILE_VERSION,
        image: img_linux.to_string(),
        toolchain: String::new(),
        platform: "linux/amd64".to_string(),
        platforms,
        tasks,
        families: BTreeMap::new(),
        sections: BTreeMap::new(),
    };

    let encoded = file.encode().expect("encode file");
    let mut decoded = decode_file(&encoded).expect("decode file");
    assert_eq!(decoded.image_of("linux-test"), img_linux);
    assert_eq!(decoded.toolchain_of("linux-test"), "");
    assert_eq!(decoded.image_of("darwin-test"), "");
    assert_eq!(decoded.toolchain_of("darwin-test"), tc_a);
    assert_eq!(decoded.resolve_env("linux/arm64", "", ""), (img_arm, ""));

    // Work hash omits toolchain when empty (matches image-only canonical JSON).
    let linux_work_json =
        String::from_utf8(canonical_json(&decoded.work("linux-test").unwrap()).unwrap()).unwrap();
    assert!(!linux_work_json.contains("toolchain"));

    // Changing toolchain changes work_hash.
    let h1 = decoded.work_hash("darwin-test").unwrap();
    decoded.platforms.get_mut("darwin/arm64").unwrap().toolchain = tc_b.to_string();
    let h2 = decoded.work_hash("darwin-test").unwrap();
    assert_ne!(h1, h2);

    assert_eq!(
        Output {
            name: "x".into(),
            kind: OUTPUT_VALUE.into(),
            paths: vec![],
            key_by: String::new(),
        }
        .effective_key_by(),
        OUTPUT_KEY_BY_KEY
    );
    assert_eq!(
        Output {
            name: "x".into(),
            kind: OUTPUT_IMAGE.into(),
            paths: vec![],
            key_by: OUTPUT_KEY_BY_CONTENT.into(),
        }
        .effective_key_by(),
        OUTPUT_KEY_BY_CONTENT
    );
}

#[test]
fn plan_three_key_states_and_strict_refusals() {
    let key = "ab".repeat(32);
    let pre_key = "cd".repeat(32);
    let tc = "sha256:1111111111111111111111111111111111111111111111111111111111111111";
    let img = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918";

    let mut tasks = BTreeMap::new();
    tasks.insert(
        "build-darwin-arm64".to_string(),
        PlanTask {
            work_hash: key.clone(),
            base_work_hash: None,
            key: Some(key.clone()),
            pre_key: None,
            awaits: vec![],
            inputs: vec![PlanInput {
                kind: INPUT_PATH.into(),
                digest: key.clone(),
                files: 3,
            }],
            uses: vec![],
            after: vec![],
            sections: BTreeMap::new(),
            family: String::new(),
            unit: String::new(),
            unit_dir: String::new(),
            unit_file: String::new(),
            source_task: "build".into(),
            platform: "darwin/arm64".into(),
            image: String::new(),
            toolchain: tc.into(),
            run: Some(vec!["swift".into(), "build".into()]),
            env: None,
            outputs: None,
            test_reports: None,
        },
    );
    tasks.insert(
        "test".to_string(),
        PlanTask {
            work_hash: key.clone(),
            base_work_hash: None,
            key: None,
            pre_key: Some(pre_key.clone()),
            awaits: vec![Await {
                task: "build-darwin-arm64".into(),
                output: "bin".into(),
                by: AWAIT_BY_CONTENT.into(),
            }],
            inputs: vec![],
            uses: vec![Use {
                task: "build-darwin-arm64".into(),
                output: "bin".into(),
                ..Use::default()
            }],
            after: vec![],
            sections: BTreeMap::new(),
            family: String::new(),
            unit: String::new(),
            unit_dir: String::new(),
            unit_file: String::new(),
            source_task: String::new(),
            platform: String::new(),
            image: String::new(),
            toolchain: String::new(),
            run: None,
            env: None,
            outputs: None,
            test_reports: None,
        },
    );
    tasks.insert(
        "smoke".to_string(),
        PlanTask {
            work_hash: key.clone(),
            base_work_hash: None,
            key: None,
            pre_key: None,
            awaits: vec![],
            inputs: vec![],
            uses: vec![],
            after: vec!["test".into()],
            sections: BTreeMap::new(),
            family: String::new(),
            unit: String::new(),
            unit_dir: String::new(),
            unit_file: String::new(),
            source_task: String::new(),
            platform: String::new(),
            image: String::new(),
            toolchain: String::new(),
            run: None,
            env: None,
            outputs: None,
            test_reports: None,
        },
    );

    let plan = Plan {
        version: PLAN_VERSION,
        key_version: "3:sha1".into(),
        commit: "1".repeat(40),
        base: String::new(),
        order: vec!["build-darwin-arm64".into(), "test".into(), "smoke".into()],
        tasks,
        sections: BTreeMap::new(),
    };
    let data = plan.encode().expect("encode plan");
    let text = String::from_utf8(data.clone()).unwrap();
    assert!(text.contains("\"key\": null"));

    let decoded = decode_plan(&data).expect("decode plan");
    assert_eq!(
        decoded.tasks["build-darwin-arm64"].key_state().unwrap(),
        TaskKeyState::Ready(&key)
    );
    assert_eq!(decoded.tasks["build-darwin-arm64"].source_task, "build");
    assert_eq!(decoded.tasks["build-darwin-arm64"].toolchain, tc);
    assert_eq!(
        decoded.tasks["test"].key_state().unwrap(),
        TaskKeyState::Pending {
            pre_key: &pre_key,
            awaits: &[Await {
                task: "build-darwin-arm64".into(),
                output: "bin".into(),
                by: AWAIT_BY_CONTENT.into(),
            }]
        }
    );
    assert_eq!(
        decoded.tasks["smoke"].key_state().unwrap(),
        TaskKeyState::NonHermetic
    );

    // Invalid task files refused.
    for bad in [
        r#"{"version":3,"tasks":{}}"#.to_string(),
        r#"{"version":0,"tasks":{}}"#.to_string(),
        r#"{"tasks":{}}"#.to_string(),
        r#"{"version":2,"unknown":1,"tasks":{}}"#.to_string(),
        format!(r#"{{"version":2,"image":"{img}","toolchain":"{tc}","tasks":{{}}}}"#),
        format!(
            r#"{{"version":2,"platforms":{{"darwin/arm64":{{"image":"{img}","toolchain":"{tc}"}}}},"tasks":{{}}}}"#
        ),
        r#"{"version":2,"tasks":{"a":{"run":["true"],"hermetic":true,"platform":"linux/amd64","platforms":["linux/amd64"]}}}"#.to_string(),
        format!(r#"{{"version":1,"toolchain":"{tc}","tasks":{{}}}}"#),
        format!(
            r#"{{"version":1,"platforms":{{"darwin/arm64":{{"toolchain":"{tc}"}}}},"tasks":{{}}}}"#
        ),
        r#"{"version":2,"tasks":{"a":{"run":["true"],"uses":[{"task":"b","output":"out","by":"unit"}]}}}"#.to_string(),
        r#"{"version":2,"tasks":{"a":{"run":["true"],"uses":[{"task":"b","output":"out","by":"covering","optional":true}]}}}"#.to_string(),
        r#"{"version":2,"tasks":{}} {"extra":true}"#.to_string(),
    ] {
        assert!(
            decode_file(bad.as_bytes()).is_err(),
            "decode_file should reject {bad}"
        );
    }

    // Only a family can provide package outputs.
    let package = r#"{"version":2,"tasks":{"app":{"run":["test"],"uses":[{"family":"gen","output":"out","by":"package"}],"hermetic":true}}}"#;
    let decoded_pkg = decode_file(package.as_bytes()).expect("decode package use");
    assert_eq!(decoded_pkg.tasks["app"].uses[0].by, "package");
    assert!(decode_file(package.replace("family", "task").as_bytes()).is_err());

    // Single-task covering use is accepted in v2.
    let single_covering = r#"{"version":2,"tasks":{"gen":{"run":["gen"],"outputs":[{"name":"out","kind":"paths","paths":["dist/**"]}],"hermetic":true},"app":{"run":["test"],"uses":[{"task":"gen","output":"out","by":"covering"}],"hermetic":true}}}"#;
    let decoded_cov = decode_file(single_covering.as_bytes()).expect("decode single task covering");
    assert_eq!(decoded_cov.tasks["app"].uses[0].by, "covering");

    // Invalid plans refused.
    let commit = "1".repeat(40);
    for bad in [
        // Missing key and preKey
        format!(
            r#"{{"version":2,"keyVersion":"3:sha1","commit":"{commit}","order":["a"],"tasks":{{"a":{{"workHash":"{key}"}}}}}}"#
        ),
        // Both key:null and preKey
        format!(
            r#"{{"version":2,"keyVersion":"3:sha1","commit":"{commit}","order":["a"],"tasks":{{"a":{{"workHash":"{key}","key":null,"preKey":"{pre_key}","awaits":[{{"task":"b","output":"o","by":"content"}}]}}}}}}"#
        ),
        // Both image and toolchain
        format!(
            r#"{{"version":2,"keyVersion":"3:sha1","commit":"{commit}","order":["a"],"tasks":{{"a":{{"workHash":"{key}","key":"{key}","image":"{img}","toolchain":"{tc}"}}}}}}"#
        ),
        // v1 with sourceTask
        format!(
            r#"{{"version":1,"keyVersion":"3:sha1","commit":"{commit}","order":["a"],"tasks":{{"a":{{"workHash":"{key}","key":"{key}","sourceTask":"build"}}}}}}"#
        ),
        // v1 with preKey
        format!(
            r#"{{"version":1,"keyVersion":"3:sha1","commit":"{commit}","order":["a"],"tasks":{{"a":{{"workHash":"{key}","preKey":"{pre_key}","awaits":[{{"task":"b","output":"o","by":"content"}}]}}}}}}"#
        ),
        // Version 3
        format!(
            r#"{{"version":3,"keyVersion":"3:sha1","commit":"{commit}","order":["a"],"tasks":{{"a":{{"workHash":"{key}","key":"{key}"}}}}}}"#
        ),
        // Concrete plan refuses family use
        format!(
            r#"{{"version":2,"keyVersion":"3:sha1","commit":"{commit}","order":["a"],"tasks":{{"a":{{"workHash":"{key}","key":"{key}","uses":[{{"family":"f","output":"bin"}}]}}}}}}"#
        ),
        // Unknown field
        format!(
            r#"{{"version":2,"keyVersion":"3:sha1","commit":"{commit}","order":["a"],"extra":true,"tasks":{{"a":{{"workHash":"{key}","key":"{key}"}}}}}}"#
        ),
    ] {
        assert!(
            decode_plan(bad.as_bytes()).is_err(),
            "decode_plan should reject {bad}"
        );
    }
}

#[test]
fn complete_key_parity_with_go() {
    let pre = "12".repeat(32);
    let val_a = "aa".repeat(32);
    let val_b = "bb".repeat(32);
    let img_val = format!("sha256:{}", "cc".repeat(32));

    let got = complete_key(
        &pre,
        &[AwaitedValue {
            task: "build".into(),
            output: "bin".into(),
            by: AWAIT_BY_CONTENT.into(),
            value: val_a.clone(),
        }],
    )
    .unwrap();
    assert_eq!(
        got,
        sha256_hex(&format!(
            "superschematic-task-key\npre {pre}\ncontent build bin {val_a}\n"
        ))
    );

    let c = AwaitedValue {
        task: "zeta".into(),
        output: "bin".into(),
        by: AWAIT_BY_CONTENT.into(),
        value: val_a.clone(),
    };
    let k = AwaitedValue {
        task: "alpha".into(),
        output: "pkg".into(),
        by: AWAIT_BY_KEY.into(),
        value: val_b.clone(),
    };
    let k1 = complete_key(&pre, &[c.clone(), k.clone()]).unwrap();
    let k2 = complete_key(&pre, &[k, c]).unwrap();
    assert_eq!(k1, k2);
    assert_eq!(
        k1,
        sha256_hex(&format!(
            "superschematic-task-key\npre {pre}\ncontent zeta bin {val_a}\nuse alpha pkg {val_b}\n"
        ))
    );

    // Validation failures match Go's digest_test.go.
    assert!(complete_key(
        "short",
        &[AwaitedValue {
            task: "a".into(),
            output: "b".into(),
            by: AWAIT_BY_CONTENT.into(),
            value: val_a.clone(),
        }]
    )
    .is_err());
    assert!(complete_key(&pre, &[]).is_err());
    assert!(complete_key(
        &pre,
        &[
            AwaitedValue {
                task: "build".into(),
                output: "bin".into(),
                by: AWAIT_BY_CONTENT.into(),
                value: val_a.clone(),
            },
            AwaitedValue {
                task: "build".into(),
                output: "bin".into(),
                by: AWAIT_BY_KEY.into(),
                value: val_b,
            },
        ]
    )
    .is_err());
    assert!(complete_key(
        &pre,
        &[AwaitedValue {
            task: "build".into(),
            output: "bin".into(),
            by: AWAIT_BY_KEY.into(),
            value: img_val,
        }]
    )
    .is_err());
}

#[test]
fn digest_value_image_and_paths_parity_with_go() {
    assert_eq!(
        digest_value(""),
        "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
    );
    assert_eq!(digest_value("hello\n"), sha256_hex("hello\n"));

    let valid_img = format!("sha256:{}", "0a".repeat(32));
    assert_eq!(digest_image(&valid_img).unwrap(), valid_img);
    assert_eq!(
        digest_image(&format!("  \t{valid_img}\n ")).unwrap(),
        valid_img
    );
    assert!(digest_image("ubuntu:24.04").is_err());
    assert!(digest_image(&format!("repo@{valid_img}")).is_err());

    let tmp = TempDir::new("digest");
    write_file(tmp.path(), "dist/a.txt", "alpha", false);
    write_file(tmp.path(), "dist/sub/b.txt", "beta", false);
    write_file(tmp.path(), "dist/bin/tool", "#!/bin/sh\n", true);
    write_file(tmp.path(), "other/ignore.txt", "ignored", false);
    fs::create_dir_all(tmp.path().join("dist/empty")).unwrap();

    #[cfg(unix)]
    {
        std::os::unix::fs::symlink("a.txt", tmp.path().join("dist/link")).unwrap();
    }

    let patterns = ["dist", "dist/a.txt", "dist/**"];
    let (got, manifest) = digest_paths_with_matches(tmp.path(), &patterns).unwrap();
    let expected_paths = [
        "dist/a.txt",
        "dist/bin/tool",
        #[cfg(unix)]
        "dist/link",
        "dist/sub/b.txt",
    ];
    assert_eq!(manifest, expected_paths);
    assert_eq!(matched_paths(tmp.path(), &patterns).unwrap(), manifest);
    assert_eq!(digest_paths(tmp.path(), &patterns).unwrap(), got);
    let mut expected_lines = vec![
        format!("100644 dist/a.txt {}", sha256_hex("alpha")),
        format!("100644 dist/sub/b.txt {}", sha256_hex("beta")),
    ];
    #[cfg(unix)]
    {
        expected_lines.push(format!(
            "100755 dist/bin/tool {}",
            sha256_hex("#!/bin/sh\n")
        ));
        expected_lines.push(format!("120000 dist/link {}", sha256_hex("a.txt")));
    }
    #[cfg(not(unix))]
    {
        expected_lines.push(format!(
            "100644 dist/bin/tool {}",
            sha256_hex("#!/bin/sh\n")
        ));
    }
    expected_lines.sort();
    let expected = sha256_hex(&(expected_lines.join("\n") + "\n"));
    assert_eq!(got, expected);

    for pattern in ["missing/**", "dist/empty"] {
        assert!(matched_paths(tmp.path(), &[pattern]).unwrap().is_empty());
        assert!(digest_paths(tmp.path(), &[pattern]).is_err());
    }
    for patterns in [vec![], vec!["../outside"], vec!["/absolute"]] {
        assert!(matched_paths(tmp.path(), &patterns).is_err());
        assert!(digest_paths(tmp.path(), &patterns).is_err());
    }
}

#[cfg(unix)]
#[test]
fn path_matches_never_follow_link_prefixes_or_accept_special_files() {
    let tmp = TempDir::new("paths");
    write_file(tmp.path(), "outside/file", "private", false);
    let root = tmp.path().join("root");
    fs::create_dir(&root).unwrap();
    std::os::unix::fs::symlink("../outside", root.join("link")).unwrap();

    let (digest, manifest) = digest_paths_with_matches(&root, &["**"]).unwrap();
    assert_eq!(manifest, ["link"]);
    assert_eq!(
        digest,
        sha256_hex(&format!("120000 link {}\n", sha256_hex("../outside")))
    );
    // ** can match zero segments, but must never enumerate the target.
    assert_eq!(matched_paths(&root, &["link/**"]).unwrap(), ["link"]);
    for pattern in ["link/file", "link/*", "link/sub/**"] {
        assert!(matched_paths(&root, &[pattern]).unwrap().is_empty());
        assert!(digest_paths(&root, &[pattern]).is_err());
    }

    let _socket = std::os::unix::net::UnixListener::bind(root.join("sock")).unwrap();
    assert!(matched_paths(&root, &["sock"]).is_err());
    assert!(digest_paths(&root, &["**"]).is_err());
}

#[test]
fn pattern_helpers_parity_with_go() {
    for (pat, name, want) in [
        ("go.mod", "go.mod", true),
        ("go.mod", "go.sum", false),
        ("go", "go/main.go", true),
        ("go", "go/pkg/deep/file.go", true),
        ("go", "golang/main.go", false),
        ("go/*.go", "go/main.go", true),
        ("go/*.go", "go/pkg/main.go", false),
        ("go/**", "go/pkg/main.go", true),
        ("go/**/*.go", "go/main.go", true),
        ("go/**/*.go", "go/a/b/main.go", true),
        ("go/**/*.go", "go/a/b/main.rs", false),
        ("**/*.proto", "api/v1/shop.proto", true),
        ("docs/[a-c]*.md", "docs/build.md", true),
        ("docs/[a-c]*.md", "docs/readme.md", false),
        ("a/b/c", "a/b", false),
    ] {
        assert_eq!(covers(pat, name), want, "covers({pat:?}, {name:?})");
    }

    for (pat, name, want) in [
        ("services/api", "services/api", true),
        ("services/api", "services/api/sub", false),
        ("services/api/**", "services/api", true),
        ("services/api/**", "services/api/sub", true),
        ("services/*", "services/api", true),
        ("services/*", "services/api/sub", false),
        ("**/testdata/**", "go/api/testdata/fixture", true),
        ("**/testdata/**", "testdata/fixture", true),
        ("**/testdata/**", "go/api/src", false),
    ] {
        assert_eq!(
            match_exact(pat, name),
            want,
            "match_exact({pat:?}, {name:?})"
        );
    }

    for (pat, dir, want) in [
        ("schemas/dist/types", "schemas/dist", true),
        ("schemas/*/types", "schemas/dist", true),
        ("schemas/dist", "schemas/dist", true),
        ("schemas", "schemas/dist", true),
        ("**/*.json", "schemas/dist", true),
        ("schemas/distx/types", "schemas/dist", false),
        ("schemas/[a-c]*/types", "schemas/dist", false),
    ] {
        assert_eq!(
            may_write_under(pat, dir),
            want,
            "may_write_under({pat:?}, {dir:?})"
        );
    }

    for ok in [
        "go",
        "go/**",
        "go/**/*.go",
        "**/*.proto",
        "a/b/c.txt",
        "docs/[a-c]*.md",
    ] {
        assert!(check_pattern(ok).is_ok(), "check_pattern({ok:?})");
    }
    for bad in [
        "",
        "/etc",
        "../other",
        ".",
        "a//b",
        r"a\b",
        "go/**.go",
        "docs/[a-c",
    ] {
        assert!(check_pattern(bad).is_err(), "check_pattern({bad:?})");
    }
    assert!(check_path("docs/[a-c").is_ok());

    assert_eq!(literal_prefix("go/api"), "go/api");
    assert_eq!(literal_prefix("go/*/main.go"), "go");
    assert_eq!(literal_prefix("schemas/dist/**"), "schemas/dist");
    assert_eq!(literal_prefix("**/*.proto"), "");
    assert!(!has_wildcard("go/api"));
    assert!(has_wildcard("go/*"));
}

#[test]
fn service_privileged_roundtrip_and_work_hash() {
    let img = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918";
    let make_file = |privileged: bool| {
        let mut tasks = BTreeMap::new();
        tasks.insert(
            "integ".to_string(),
            Task {
                run: vec!["go".into(), "test".into(), "./...".into()],
                inputs: vec![],
                uses: vec![],
                after: vec![],
                outputs: vec![],
                test_reports: vec![],
                services: vec![Service {
                    name: "dind".into(),
                    image: format!("docker@{img}"),
                    command: vec![],
                    privileged,
                }],
                env: BTreeMap::new(),
                image: String::new(),
                toolchain: String::new(),
                platform: String::new(),
                platforms: vec![],
                hermetic: true,
                sections: BTreeMap::new(),
            },
        );
        File {
            version: FILE_VERSION,
            image: img.to_string(),
            toolchain: String::new(),
            platform: "linux/amd64".to_string(),
            platforms: BTreeMap::new(),
            tasks,
            families: BTreeMap::new(),
            sections: BTreeMap::new(),
        }
    };

    let f_false = make_file(false);
    let raw_false = String::from_utf8(f_false.encode().expect("encode false")).unwrap();
    assert!(
        !raw_false.contains("privileged"),
        "privileged=false must be omitted: {raw_false}"
    );
    let h_false = f_false.work_hash("integ").unwrap();

    let f_true = make_file(true);
    let raw_true = String::from_utf8(f_true.encode().expect("encode true")).unwrap();
    assert!(
        raw_true.contains("\"privileged\": true"),
        "privileged=true missing: {raw_true}"
    );
    let decoded = decode_file(raw_true.as_bytes()).expect("decode true");
    assert!(decoded.tasks["integ"].services[0].privileged);
    let h_true = decoded.work_hash("integ").unwrap();
    assert_ne!(h_true, h_false);
}

#[test]
fn service_command_roundtrip_and_work_hash() {
    let img = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918";
    let make_file = |command: Vec<String>| {
        let mut tasks = BTreeMap::new();
        tasks.insert(
            "integ".to_string(),
            Task {
                run: vec!["go".into(), "test".into(), "./...".into()],
                inputs: vec![],
                uses: vec![],
                after: vec![],
                outputs: vec![],
                test_reports: vec![],
                services: vec![Service {
                    name: "cache".into(),
                    image: format!("redis@{img}"),
                    command,
                    privileged: false,
                }],
                env: BTreeMap::new(),
                image: String::new(),
                toolchain: String::new(),
                platform: String::new(),
                platforms: vec![],
                hermetic: true,
                sections: BTreeMap::new(),
            },
        );
        File {
            version: 2,
            image: img.into(),
            toolchain: String::new(),
            platform: "linux/amd64".into(),
            platforms: BTreeMap::new(),
            sections: BTreeMap::new(),
            tasks,
            families: BTreeMap::new(),
        }
    };

    let f_empty = make_file(vec![]);
    let raw_empty = String::from_utf8(f_empty.encode().expect("encode empty")).unwrap();
    assert!(
        !raw_empty.contains("command"),
        "empty command must be omitted: {raw_empty}"
    );
    let h_empty = f_empty.work_hash("integ").unwrap();

    let cmd: Vec<String> = vec![
        "redis-server".into(),
        "--save".into(),
        "".into(),
        "--appendonly".into(),
        "no".into(),
    ];
    let f_cmd = make_file(cmd.clone());
    let raw_cmd = String::from_utf8(f_cmd.encode().expect("encode command")).unwrap();
    assert!(
        raw_cmd.contains("\"command\""),
        "command missing: {raw_cmd}"
    );
    let decoded = decode_file(raw_cmd.as_bytes()).expect("decode command");
    assert_eq!(decoded.tasks["integ"].services[0].command, cmd);
    let h_cmd = decoded.work_hash("integ").unwrap();
    assert_ne!(h_cmd, h_empty);
}

#[test]
fn test_reports_roundtrip_and_work_hash() {
    let img = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918";
    let make_file = |reports: Vec<TestReport>| {
        let mut tasks = BTreeMap::new();
        tasks.insert(
            "unit".to_string(),
            Task {
                run: vec!["go".into(), "test".into(), "./...".into()],
                inputs: vec![],
                uses: vec![],
                after: vec![],
                outputs: vec![],
                test_reports: reports,
                services: vec![],
                env: BTreeMap::new(),
                image: String::new(),
                toolchain: String::new(),
                platform: String::new(),
                platforms: vec![],
                hermetic: true,
                sections: BTreeMap::new(),
            },
        );
        File {
            version: FILE_VERSION,
            image: img.to_string(),
            toolchain: String::new(),
            platform: "linux/amd64".to_string(),
            platforms: BTreeMap::new(),
            tasks,
            families: BTreeMap::new(),
            sections: BTreeMap::new(),
        }
    };

    let f_empty = make_file(vec![]);
    let raw_empty = String::from_utf8(f_empty.encode().expect("encode empty")).unwrap();
    assert!(
        !raw_empty.contains("testReports"),
        "omitted testReports must stay absent: {raw_empty}"
    );
    let h_empty = f_empty.work_hash("unit").unwrap();

    let f_reports = make_file(vec![TestReport {
        format: TEST_REPORT_JUNIT.into(),
        paths: vec!["reports/junit.xml".into()],
        min_tests: 5,
        min_passed: 4,
        forbid_skip_patterns: vec!["no database".into(), "credential missing".into()],
    }]);
    let raw_reports = String::from_utf8(f_reports.encode().expect("encode reports")).unwrap();
    let decoded = decode_file(raw_reports.as_bytes()).expect("decode reports");
    assert_eq!(decoded.tasks["unit"].test_reports.len(), 1);
    assert_eq!(decoded.tasks["unit"].test_reports[0].min_tests, 5);
    assert_eq!(decoded.tasks["unit"].test_reports[0].min_passed, 4);
    let h_reports = decoded.work_hash("unit").unwrap();
    assert_ne!(h_reports, h_empty);

    // Version 1 refuses testReports.
    let v1_raw = raw_reports.replace("\"version\": 2", "\"version\": 1");
    assert!(decode_file(v1_raw.as_bytes()).is_err());

    // PlanTask carries expanded testReports cleanly.
    let key = "ab".repeat(32);
    let mut plan_tasks = BTreeMap::new();
    plan_tasks.insert(
        "go-test-api".to_string(),
        PlanTask {
            work_hash: h_reports,
            base_work_hash: None,
            key: Some(key),
            pre_key: None,
            awaits: vec![],
            inputs: vec![],
            uses: vec![],
            after: vec![],
            sections: BTreeMap::new(),
            family: "go-test".into(),
            unit: "api".into(),
            unit_dir: "services/api".into(),
            unit_file: String::new(),
            source_task: String::new(),
            platform: String::new(),
            image: String::new(),
            toolchain: String::new(),
            run: Some(vec!["go".into(), "test".into(), "./...".into()]),
            env: None,
            outputs: None,
            test_reports: Some(vec![TestReport {
                format: TEST_REPORT_JUNIT.into(),
                paths: vec!["reports/api/junit.xml".into()],
                min_tests: 1,
                min_passed: 0,
                forbid_skip_patterns: vec![],
            }]),
        },
    );
    let plan = Plan {
        version: PLAN_VERSION,
        key_version: "4:sha256".into(),
        commit: "1".repeat(40),
        base: String::new(),
        order: vec!["go-test-api".into()],
        tasks: plan_tasks,
        sections: BTreeMap::new(),
    };
    let encoded_plan = plan.encode().expect("encode plan");
    let decoded_plan = decode_plan(&encoded_plan).expect("decode plan");
    let reps = decoded_plan.tasks["go-test-api"]
        .test_reports
        .as_ref()
        .expect("plan testReports");
    assert_eq!(reps.len(), 1);
    assert_eq!(reps[0].paths, vec!["reports/api/junit.xml"]);
}

#[test]
fn decode_file_rejects_empty_and_duplicate_platforms() {
    let img = "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918";

    let empty_task = format!(
        r#"{{
  "version": 2,
  "image": "{img}",
  "tasks": {{
    "build": {{
      "run": ["make", "build"],
      "platforms": [],
      "hermetic": true
    }}
  }}
}}"#
    );
    let err = decode_file(empty_task.as_bytes()).expect_err("empty task platforms must fail");
    assert!(
        err.to_string().contains("empty platforms"),
        "unexpected error: {err}"
    );

    let dup_task = format!(
        r#"{{
  "version": 2,
  "image": "{img}",
  "tasks": {{
    "build": {{
      "run": ["make", "build"],
      "platforms": ["linux/amd64", "linux/amd64"],
      "hermetic": true
    }}
  }}
}}"#
    );
    let err = decode_file(dup_task.as_bytes()).expect_err("duplicate task platforms must fail");
    assert!(err.to_string().contains("twice"), "unexpected error: {err}");

    let empty_family = format!(
        r#"{{
  "version": 2,
  "image": "{img}",
  "tasks": {{}},
  "families": {{
    "test": {{
      "over": {{ "kind": "go-module" }},
      "run": ["go", "test", "./..."],
      "platforms": [],
      "hermetic": true
    }}
  }}
}}"#
    );
    let err = decode_file(empty_family.as_bytes()).expect_err("empty family platforms must fail");
    assert!(
        err.to_string().contains("empty platforms"),
        "unexpected error: {err}"
    );

    let dup_family = format!(
        r#"{{
  "version": 2,
  "image": "{img}",
  "tasks": {{}},
  "families": {{
    "test": {{
      "over": {{ "kind": "go-module" }},
      "run": ["go", "test", "./..."],
      "platforms": ["darwin/arm64", "linux/arm64", "darwin/arm64"],
      "hermetic": true
    }}
  }}
}}"#
    );
    let err = decode_file(dup_family.as_bytes()).expect_err("duplicate family platforms must fail");
    assert!(err.to_string().contains("twice"), "unexpected error: {err}");
}
