//! Holds the crate to the task-file and task-plan JSON Schemas Go publishes
//! (`tasks/task-file.schema.json`, `tasks/task-plan.schema.json`): the
//! patterns it validates with, and the members a Go-written file or plan
//! carries, which `deny_unknown_fields` would otherwise refuse.

use serde_json::{json, Value};
use superschematic_tasks::{
    decode_file, decode_plan, platform_slug, split_platform, IMAGE_PATTERN, NAME_PATTERN,
    PLATFORM_PATTERN,
};

const FILE_SCHEMA: &str = include_str!("../../../../tasks/task-file.schema.json");
const PLAN_SCHEMA: &str = include_str!("../../../../tasks/task-plan.schema.json");
const TASKS_GOLDEN: &[u8] = include_bytes!("../../../../internal/tasks/testdata/tasks.golden.json");
const PLAN_GOLDEN: &[u8] =
    include_bytes!("../../../../internal/tasks/testdata/plan.sha256.golden.json");

#[test]
fn file_and_plan_validation_matches_go() {
    // The same inputs run through the published schemas in tasks/tasks_test.go.
    #[derive(serde::Deserialize)]
    struct Case {
        name: String,
        kind: String,
        accept: bool,
        document: Value,
    }

    let cases: Vec<Case> =
        serde_json::from_str(include_str!("../../../../tasks/testdata/validation.json")).unwrap();
    assert!(!cases.is_empty());
    for case in cases {
        let input = serde_json::to_vec(&case.document).unwrap();
        let result = match case.kind.as_str() {
            "file" => decode_file(&input).map(|_| ()),
            "plan" => decode_plan(&input).map(|_| ()),
            kind => panic!("unknown document kind {kind}"),
        };
        assert_eq!(
            result.is_ok(),
            case.accept,
            "{}/{}: {result:?}",
            case.kind,
            case.name
        );
    }
}

fn def_pattern(schema: &str, def: &str) -> String {
    let schema: Value = serde_json::from_str(schema).expect("parse schema");
    schema["$defs"][def]["pattern"]
        .as_str()
        .unwrap_or_else(|| panic!("schema has no $defs.{def}.pattern"))
        .to_owned()
}

#[test]
fn patterns_are_the_schemas() {
    for schema in [FILE_SCHEMA, PLAN_SCHEMA] {
        assert_eq!(NAME_PATTERN, def_pattern(schema, "name"));
        assert_eq!(IMAGE_PATTERN, def_pattern(schema, "image"));
        assert_eq!(PLATFORM_PATTERN, def_pattern(schema, "platform"));
    }
}

#[test]
fn platforms_with_an_underscore_or_a_variant_decode() {
    for platform in ["linux/x86_64", "linux/arm64/v8", "darwin/arm64"] {
        let mut file: Value = serde_json::from_slice(TASKS_GOLDEN).unwrap();
        file["platform"] = json!(platform);
        decode_file(&serde_json::to_vec(&file).unwrap())
            .unwrap_or_else(|e| panic!("decode_file refused platform {platform:?}: {e}"));

        let mut plan: Value = serde_json::from_slice(PLAN_GOLDEN).unwrap();
        plan["tasks"]["lint"]["platform"] = json!(platform);
        decode_plan(&serde_json::to_vec(&plan).unwrap())
            .unwrap_or_else(|e| panic!("decode_plan refused platform {platform:?}: {e}"));
    }
    for platform in [
        "linux",
        "linux/",
        "Linux/amd64",
        "linux/arm64/v8/x",
        "linux_x/amd64",
    ] {
        let mut file: Value = serde_json::from_slice(TASKS_GOLDEN).unwrap();
        file["platform"] = json!(platform);
        assert!(
            decode_file(&serde_json::to_vec(&file).unwrap()).is_err(),
            "decode_file took platform {platform:?}"
        );
    }
}

#[test]
fn platform_slug_and_split_match_go() {
    // Go's tasks.PlatformSlug and tasks.SplitPlatform.
    assert_eq!(platform_slug("darwin/arm64"), "darwin-arm64");
    assert_eq!(platform_slug("linux/x86_64"), "linux-x86-64");
    assert_eq!(platform_slug("linux/arm64/v8"), "linux-arm64-v8");
    assert_eq!(split_platform("linux/arm64/v8"), ("linux", "arm64/v8"));
}

#[test]
fn a_plan_with_a_base_work_hash_decodes_and_reencodes_it() {
    let base = "ab".repeat(32);
    let mut plan: Value = serde_json::from_slice(PLAN_GOLDEN).unwrap();
    plan["tasks"]["lint"]["baseWorkHash"] = json!(base);
    let decoded = decode_plan(&serde_json::to_vec(&plan).unwrap()).expect("decode baseWorkHash");
    assert_eq!(
        decoded.tasks["lint"].base_work_hash.as_deref(),
        Some(base.as_str())
    );

    let reencoded: Value = serde_json::from_slice(&decoded.encode().unwrap()).unwrap();
    assert_eq!(reencoded["tasks"]["lint"]["baseWorkHash"], json!(base));

    plan["tasks"]["lint"]["baseWorkHash"] = json!("not-a-digest");
    assert!(decode_plan(&serde_json::to_vec(&plan).unwrap()).is_err());
}

#[test]
fn a_task_name_starts_with_a_letter() {
    let mut file: Value = serde_json::from_slice(TASKS_GOLDEN).unwrap();
    let lint = file["tasks"]["lint"].clone();
    file["tasks"]["2fa"] = lint;
    assert!(
        decode_file(&serde_json::to_vec(&file).unwrap()).is_err(),
        "decode_file took a task named \"2fa\", which NamePattern refuses"
    );
}
