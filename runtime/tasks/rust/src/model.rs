use std::collections::{BTreeMap, BTreeSet};

use serde::ser::SerializeMap;
use serde::{Deserialize, Serialize, Serializer};
use serde_json::Value;

use crate::canonical::{canonical_json, encode_indented, sha256_hex};
use crate::error::Error;
use crate::pattern::{check_path, check_pattern};

/// Current task file format version.
pub const FILE_VERSION: u32 = 2;

/// Current task plan format version.
pub const PLAN_VERSION: u32 = 2;

/// Built-in path input resolver kind.
pub const INPUT_PATH: &str = "path";

/// Output kinds.
pub const OUTPUT_PATHS: &str = "paths";
pub const OUTPUT_IMAGE: &str = "image";
pub const OUTPUT_VALUE: &str = "value";

/// Output keying modes.
pub const OUTPUT_KEY_BY_KEY: &str = "key";
pub const OUTPUT_KEY_BY_CONTENT: &str = "content";

/// Await kinds in a pending plan task.
pub const AWAIT_BY_CONTENT: &str = "content";
pub const AWAIT_BY_KEY: &str = "key";

/// Task family edge matching strategies.
pub const EDGE_BY_UNIT: &str = "unit";
pub const EDGE_BY_COVERING: &str = "covering";
pub const EDGE_BY_PACKAGE: &str = "package";

/// Task family unit naming modes.
pub const FAMILY_NAME_DIR: &str = "dir";
pub const FAMILY_NAME_MANIFEST: &str = "manifest";

/// Supported test report formats.
pub const TEST_REPORT_JUNIT: &str = "junit";

/// Canonical JSON Schema regex patterns: the `pattern`s of the
/// `tasks/task-file.schema.json` and `tasks/task-plan.schema.json` `$defs`
/// (Go's `tasks.NamePattern`, ...), which `tests/schema_parity.rs` holds
/// these to.
pub const NAME_PATTERN: &str = "^[a-z][a-z0-9]*(-[a-z0-9]+)*$";
pub const IMAGE_PATTERN: &str = "^sha256:[0-9a-f]{64}$";
pub const PLATFORM_PATTERN: &str = "^[a-z0-9]+/[a-z0-9_]+(/[a-z0-9]+)?$";
pub const ENV_PATTERN: &str = "^[A-Za-z_][A-Za-z0-9_]*$";

/// Returns the task-name-safe slug of a platform (`"darwin/arm64"` ->
/// `"darwin-arm64"`, `"linux/x86_64"` -> `"linux-x86-64"`), as Go's
/// `tasks.PlatformSlug` writes it.
pub fn platform_slug(platform: &str) -> String {
    platform.replace(['/', '_'], "-")
}

/// Splits a platform (`"darwin/arm64"`, or `"linux/arm64/v8"` with a
/// variant) into `(os, arch)`; a variant stays with the architecture.
pub fn split_platform(platform: &str) -> (&str, &str) {
    platform.split_once('/').unwrap_or((platform, ""))
}

/// Per-platform execution environment and default forge sections declared on `@tasks.platforms`.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct PlatformProfile {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub image: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub toolchain: String,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub sections: BTreeMap<String, Value>,
}

/// Committed task file written by `superschematic build` for a Tasks service.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct File {
    pub version: u32,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub image: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub toolchain: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub platform: String,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub platforms: BTreeMap<String, PlatformProfile>,
    pub tasks: BTreeMap<String, Task>,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub families: BTreeMap<String, Family>,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub sections: BTreeMap<String, Value>,
}

/// One task in a task file.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Task {
    pub run: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub inputs: Vec<Input>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub uses: Vec<Use>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub after: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub outputs: Vec<Output>,
    #[serde(default, rename = "testReports", skip_serializing_if = "Vec::is_empty")]
    pub test_reports: Vec<TestReport>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub services: Vec<Service>,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub env: BTreeMap<String, String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub image: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub toolchain: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub platform: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub platforms: Vec<String>,
    pub hermetic: bool,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub sections: BTreeMap<String, Value>,
}

/// One declared input of a task or task family.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Input {
    pub kind: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub spec: Option<Value>,
}

/// One output of another task or task family that a task uses.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Use {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub task: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub family: String,
    pub output: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub by: String,
    #[serde(default, skip_serializing_if = "is_false")]
    pub optional: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub platform: String,
}

/// One ordering edge on a task family.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct FamilyAfter {
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub task: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub family: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub by: String,
    #[serde(default, skip_serializing_if = "is_false")]
    pub optional: bool,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub platform: String,
}

/// Resolver and unit filter specification for a task family.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct FamilyOver {
    pub kind: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub spec: Option<Value>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub include: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub exclude: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub holds: Vec<String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub name: String,
    #[serde(default, rename = "allowEmpty", skip_serializing_if = "is_false")]
    pub allow_empty: bool,
}

/// Per-unit overrides for one discovered unit of a task family.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct FamilyUnitOverride {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub run: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub inputs: Vec<Input>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub uses: Vec<Use>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub after: Vec<FamilyAfter>,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub env: BTreeMap<String, String>,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub sections: BTreeMap<String, Value>,
}

/// Task template expanded per unit when `tasks plan` runs.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Family {
    pub over: FamilyOver,
    pub run: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub inputs: Vec<Input>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub uses: Vec<Use>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub after: Vec<FamilyAfter>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub outputs: Vec<Output>,
    #[serde(default, rename = "testReports", skip_serializing_if = "Vec::is_empty")]
    pub test_reports: Vec<TestReport>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub services: Vec<Service>,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub env: BTreeMap<String, String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub image: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub toolchain: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub platform: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub platforms: Vec<String>,
    pub hermetic: bool,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub sections: BTreeMap<String, Value>,
    #[serde(
        default,
        rename = "unitSections",
        skip_serializing_if = "BTreeMap::is_empty"
    )]
    pub unit_sections: BTreeMap<String, BTreeMap<String, Value>>,
    #[serde(
        default,
        rename = "unitOverrides",
        skip_serializing_if = "BTreeMap::is_empty"
    )]
    pub unit_overrides: BTreeMap<String, FamilyUnitOverride>,
}

/// One declared output of a task or task family.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Output {
    pub name: String,
    pub kind: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub paths: Vec<String>,
    #[serde(default, rename = "keyBy", skip_serializing_if = "String::is_empty")]
    pub key_by: String,
}

impl Output {
    /// Returns the effective keying mode (`"key"` when `key_by` is empty).
    pub fn effective_key_by(&self) -> &str {
        if self.key_by.is_empty() {
            OUTPUT_KEY_BY_KEY
        } else {
            &self.key_by
        }
    }
}

/// One service container referenced by image digest.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Service {
    pub name: String,
    pub image: String,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub command: Vec<String>,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub privileged: bool,
}

/// One declared test report to ingest and validate after a task runs.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct TestReport {
    pub format: String,
    pub paths: Vec<String>,
    #[serde(default, rename = "minTests", skip_serializing_if = "is_zero_u64")]
    pub min_tests: u64,
    #[serde(default, rename = "minPassed", skip_serializing_if = "is_zero_u64")]
    pub min_passed: u64,
    #[serde(
        default,
        rename = "forbidSkipPatterns",
        skip_serializing_if = "Vec::is_empty"
    )]
    pub forbid_skip_patterns: Vec<String>,
}

/// Work fields of a task with the effective environment and platform resolved:
/// what the work hash covers.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Work {
    pub run: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub inputs: Vec<Input>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub uses: Vec<Use>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub outputs: Vec<Output>,
    #[serde(default, rename = "testReports", skip_serializing_if = "Vec::is_empty")]
    pub test_reports: Vec<TestReport>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub services: Vec<Service>,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub env: BTreeMap<String, String>,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub image: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub toolchain: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub platform: String,
    pub hermetic: bool,
}

impl File {
    /// Returns the effective `(image, toolchain)` digests for a task or family
    /// on `platform`: own overrides win, then `self.platforms[platform]`, then
    /// top-level `self.image` / `self.toolchain`.
    pub fn resolve_env<'a>(
        &'a self,
        platform: &str,
        own_image: &'a str,
        own_toolchain: &'a str,
    ) -> (&'a str, &'a str) {
        if !own_image.is_empty() {
            return (own_image, "");
        }
        if !own_toolchain.is_empty() {
            return ("", own_toolchain);
        }
        if !platform.is_empty() {
            if let Some(prof) = self.platforms.get(platform) {
                if !prof.image.is_empty() || !prof.toolchain.is_empty() {
                    return (&prof.image, &prof.toolchain);
                }
            }
        }
        (&self.image, &self.toolchain)
    }

    /// Returns the effective container image digest for task `name`.
    pub fn image_of(&self, name: &str) -> &str {
        match self.tasks.get(name) {
            Some(t) => {
                self.resolve_env(self.platform_of(name), &t.image, &t.toolchain)
                    .0
            }
            None => self.resolve_env(&self.platform, "", "").0,
        }
    }

    /// Returns the effective toolchain digest for task `name`.
    pub fn toolchain_of(&self, name: &str) -> &str {
        match self.tasks.get(name) {
            Some(t) => {
                self.resolve_env(self.platform_of(name), &t.image, &t.toolchain)
                    .1
            }
            None => self.resolve_env(&self.platform, "", "").1,
        }
    }

    /// Returns the effective platform for task `name`.
    pub fn platform_of(&self, name: &str) -> &str {
        if let Some(t) = self.tasks.get(name) {
            if !t.platform.is_empty() {
                return &t.platform;
            }
        }
        &self.platform
    }

    /// Returns the effective container image digest for family `name`.
    pub fn image_of_family(&self, name: &str) -> &str {
        match self.families.get(name) {
            Some(f) => {
                self.resolve_env(self.platform_of_family(name), &f.image, &f.toolchain)
                    .0
            }
            None => self.resolve_env(&self.platform, "", "").0,
        }
    }

    /// Returns the effective toolchain digest for family `name`.
    pub fn toolchain_of_family(&self, name: &str) -> &str {
        match self.families.get(name) {
            Some(f) => {
                self.resolve_env(self.platform_of_family(name), &f.image, &f.toolchain)
                    .1
            }
            None => self.resolve_env(&self.platform, "", "").1,
        }
    }

    /// Returns the effective platform for family `name`.
    pub fn platform_of_family(&self, name: &str) -> &str {
        if let Some(f) = self.families.get(name) {
            if !f.platform.is_empty() {
                return &f.platform;
            }
        }
        &self.platform
    }

    /// Returns the resolved [`Work`] fields of task `name`.
    pub fn work(&self, name: &str) -> Option<Work> {
        let task = self.tasks.get(name)?;
        Some(Work {
            run: task.run.clone(),
            inputs: task.inputs.clone(),
            uses: task.uses.clone(),
            outputs: task.outputs.clone(),
            test_reports: task.test_reports.clone(),
            services: task.services.clone(),
            env: task.env.clone(),
            image: self.image_of(name).to_string(),
            toolchain: self.toolchain_of(name).to_string(),
            platform: self.platform_of(name).to_string(),
            hermetic: task.hermetic,
        })
    }

    /// Returns the lowercase hex SHA-256 of task `name`'s canonical [`Work`]
    /// JSON. Matches Go's `File.WorkHash`.
    pub fn work_hash(&self, name: &str) -> Result<String, Error> {
        let work = self
            .work(name)
            .ok_or_else(|| Error::invalid(format!("task file has no task {name:?}")))?;
        let data = canonical_json(&work)?;
        Ok(sha256_hex(&data))
    }

    /// Returns sorted task names.
    pub fn names(&self) -> Vec<&str> {
        self.tasks.keys().map(String::as_str).collect()
    }

    /// Returns sorted family names.
    pub fn family_names(&self) -> Vec<&str> {
        self.families.keys().map(String::as_str).collect()
    }

    /// Encodes the task file with sorted keys, 2-space indent, and trailing newline.
    pub fn encode(&self) -> Result<Vec<u8>, Error> {
        encode_indented(self)
    }
}

/// Output of `tasks plan`: each concrete task with its work hash, key state,
/// inputs, and edges in topological order.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Plan {
    pub version: u32,
    #[serde(rename = "keyVersion")]
    pub key_version: String,
    pub commit: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub base: String,
    pub order: Vec<String>,
    pub tasks: BTreeMap<String, PlanTask>,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub sections: BTreeMap<String, Value>,
}

impl Plan {
    /// Encodes the plan with sorted keys, 2-space indent, and trailing newline.
    pub fn encode(&self) -> Result<Vec<u8>, Error> {
        encode_indented(self)
    }
}

/// One upstream output awaited by a pending task before calling [`crate::complete_key`].
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Await {
    pub task: String,
    pub output: String,
    pub by: String,
}

/// Typed key state of a planned task.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum TaskKeyState<'a> {
    Ready(&'a str),
    Pending {
        pre_key: &'a str,
        awaits: &'a [Await],
    },
    NonHermetic,
}

/// One concrete task inside a [`Plan`].
#[derive(Debug, Clone, PartialEq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct PlanTask {
    #[serde(rename = "workHash")]
    pub work_hash: String,
    /// The hash of the task's work fields at the base, when the plan has a
    /// base and the two differ; the key then covers both.
    #[serde(default, rename = "baseWorkHash")]
    pub base_work_hash: Option<String>,
    #[serde(default)]
    pub key: Option<String>,
    #[serde(default, rename = "preKey")]
    pub pre_key: Option<String>,
    #[serde(default)]
    pub awaits: Vec<Await>,
    #[serde(default)]
    pub inputs: Vec<PlanInput>,
    #[serde(default)]
    pub uses: Vec<Use>,
    #[serde(default)]
    pub after: Vec<String>,
    #[serde(default)]
    pub sections: BTreeMap<String, Value>,
    #[serde(default)]
    pub family: String,
    #[serde(default)]
    pub unit: String,
    #[serde(default, rename = "unitDir")]
    pub unit_dir: String,
    #[serde(default, rename = "unitFile")]
    pub unit_file: String,
    #[serde(default, rename = "sourceTask")]
    pub source_task: String,
    #[serde(default)]
    pub platform: String,
    #[serde(default)]
    pub image: String,
    #[serde(default)]
    pub toolchain: String,
    #[serde(default)]
    pub run: Option<Vec<String>>,
    #[serde(default)]
    pub env: Option<BTreeMap<String, String>>,
    #[serde(default)]
    pub outputs: Option<Vec<Output>>,
    #[serde(default, rename = "testReports")]
    pub test_reports: Option<Vec<TestReport>>,
}

impl PlanTask {
    /// Classifies the task into its mutually exclusive key state: ready,
    /// pending (two-phase), or non-hermetic.
    pub fn key_state(&self) -> Result<TaskKeyState<'_>, Error> {
        match (&self.key, &self.pre_key, self.awaits.is_empty()) {
            (Some(k), None, true) => Ok(TaskKeyState::Ready(k)),
            (None, Some(pk), false) => Ok(TaskKeyState::Pending {
                pre_key: pk,
                awaits: &self.awaits,
            }),
            (None, None, true) => Ok(TaskKeyState::NonHermetic),
            _ => Err(Error::invalid(
                "plan task has an inconsistent combination of key, preKey, and awaits",
            )),
        }
    }
}

impl PlanTask {
    fn serialize_expanded_fields<S: SerializeMap>(&self, map: &mut S) -> Result<(), S::Error> {
        if !self.family.is_empty() {
            map.serialize_entry("family", &self.family)?;
        }
        if !self.unit.is_empty() {
            map.serialize_entry("unit", &self.unit)?;
        }
        if !self.unit_dir.is_empty() {
            map.serialize_entry("unitDir", &self.unit_dir)?;
        }
        if !self.unit_file.is_empty() {
            map.serialize_entry("unitFile", &self.unit_file)?;
        }
        if !self.source_task.is_empty() {
            map.serialize_entry("sourceTask", &self.source_task)?;
        }
        if !self.platform.is_empty() {
            map.serialize_entry("platform", &self.platform)?;
        }
        if !self.image.is_empty() {
            map.serialize_entry("image", &self.image)?;
        }
        if !self.toolchain.is_empty() {
            map.serialize_entry("toolchain", &self.toolchain)?;
        }
        if let Some(ref run) = self.run {
            if !run.is_empty() {
                map.serialize_entry("run", run)?;
            }
        }
        if let Some(ref env) = self.env {
            if !env.is_empty() {
                map.serialize_entry("env", env)?;
            }
        }
        if let Some(ref outputs) = self.outputs {
            if !outputs.is_empty() {
                map.serialize_entry("outputs", outputs)?;
            }
        }
        if let Some(ref test_reports) = self.test_reports {
            if !test_reports.is_empty() {
                map.serialize_entry("testReports", test_reports)?;
            }
        }
        Ok(())
    }
}

impl Serialize for PlanTask {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        let mut map = serializer.serialize_map(None)?;
        map.serialize_entry("workHash", &self.work_hash)?;
        if let Some(ref base) = self.base_work_hash {
            map.serialize_entry("baseWorkHash", base)?;
        }
        if let Some(ref k) = self.key {
            map.serialize_entry("key", k)?;
        } else if self.pre_key.is_some() || !self.awaits.is_empty() {
            if let Some(ref pk) = self.pre_key {
                map.serialize_entry("preKey", pk)?;
            }
            if !self.awaits.is_empty() {
                map.serialize_entry("awaits", &self.awaits)?;
            }
        } else {
            map.serialize_entry("key", &Option::<String>::None)?;
        }
        if !self.inputs.is_empty() {
            map.serialize_entry("inputs", &self.inputs)?;
        }
        if !self.uses.is_empty() {
            map.serialize_entry("uses", &self.uses)?;
        }
        if !self.after.is_empty() {
            map.serialize_entry("after", &self.after)?;
        }
        if !self.sections.is_empty() {
            map.serialize_entry("sections", &self.sections)?;
        }
        self.serialize_expanded_fields(&mut map)?;
        map.end()
    }
}

/// One resolved input digest in a [`PlanTask`].
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct PlanInput {
    pub kind: String,
    pub digest: String,
    pub files: u64,
}

/// Strictly decodes and validates a task file JSON document, matching Go's
/// `tasks.Decode`.
pub fn decode_file(data: &[u8]) -> Result<File, Error> {
    let raw = parse_single_json(data, "task file")?;
    check_version(&raw, "task file", FILE_VERSION)?;

    let f: File = serde_json::from_value(raw.clone())
        .map_err(|err| Error::invalid(format!("task file: {err}")))?;

    validate_file(&f, &raw)?;
    Ok(f)
}

/// Strictly decodes and validates a task plan JSON document, matching Go's
/// `tasks.DecodePlan`.
pub fn decode_plan(data: &[u8]) -> Result<Plan, Error> {
    let raw = parse_single_json(data, "plan")?;
    check_version(&raw, "plan", PLAN_VERSION)?;

    let p: Plan = serde_json::from_value(raw.clone())
        .map_err(|err| Error::invalid(format!("plan: {err}")))?;

    validate_plan(&p, &raw)?;
    Ok(p)
}

fn parse_single_json(data: &[u8], what: &str) -> Result<Value, Error> {
    let mut de = serde_json::Deserializer::from_slice(data);
    let val =
        Value::deserialize(&mut de).map_err(|err| Error::invalid(format!("{what}: {err}")))?;
    de.end()
        .map_err(|_| Error::invalid(format!("{what}: more than one JSON value")))?;
    Ok(val)
}

fn check_version(raw: &Value, what: &str, newest: u32) -> Result<u32, Error> {
    let obj = raw
        .as_object()
        .ok_or_else(|| Error::invalid(format!("{what}: expected a JSON object")))?;
    let v_val = obj
        .get("version")
        .ok_or_else(|| Error::invalid(format!("{what} has no version")))?;
    let v_i64 = v_val
        .as_i64()
        .ok_or_else(|| Error::invalid(format!("{what}: version must be an integer")))?;
    if v_i64 < 1 {
        return Err(Error::invalid(format!(
            "{what} has version {v_i64}; versions start at 1"
        )));
    }
    if v_i64 > i64::from(newest) {
        return Err(Error::invalid(format!(
            "{what} has version {v_i64}, and this reader reads up to version {newest}: update the reader before the file"
        )));
    }
    Ok(v_i64 as u32)
}

fn validate_file(f: &File, raw: &Value) -> Result<(), Error> {
    let raw_obj = raw.as_object().expect("checked object");
    if f.version == 1 {
        if !f.toolchain.is_empty() {
            return Err(Error::invalid(format!(
                "task file: version 1 does not support toolchain; use version {FILE_VERSION}"
            )));
        }
        if !f.platforms.is_empty() {
            return Err(Error::invalid(format!(
                "task file: version 1 does not support platforms; use version {FILE_VERSION}"
            )));
        }
        if raw_obj.contains_key("families") {
            return Err(Error::invalid(format!(
                "task file: version 1 does not support families; use version {FILE_VERSION}"
            )));
        }
        for (name, t) in &f.tasks {
            if !t.toolchain.is_empty() {
                return Err(Error::invalid(format!(
                    "task file: version 1 does not support toolchain on task {name:?}; use version {FILE_VERSION}"
                )));
            }
            if !t.platforms.is_empty() {
                return Err(Error::invalid(format!(
                    "task file: version 1 does not support platforms on task {name:?}; use version {FILE_VERSION}"
                )));
            }
            if !t.test_reports.is_empty() {
                return Err(Error::invalid(format!(
                    "task file: version 1 does not support testReports on task {name:?}; use version {FILE_VERSION}"
                )));
            }
            for out in &t.outputs {
                if !out.key_by.is_empty() {
                    return Err(Error::invalid(format!(
                        "task file: version 1 does not support keyBy on task {name:?} output {:?}; use version {FILE_VERSION}",
                        out.name
                    )));
                }
            }
            for u in &t.uses {
                if !u.family.is_empty() || !u.by.is_empty() || u.optional || !u.platform.is_empty()
                {
                    return Err(Error::invalid(format!(
                        "task file: version 1 does not support family or platform uses on task {name:?}; use version {FILE_VERSION}"
                    )));
                }
            }
        }
    }

    if !f.image.is_empty() && !f.toolchain.is_empty() {
        return Err(Error::invalid(
            "task file: sets both image and toolchain; name one",
        ));
    }
    if !f.image.is_empty() && !is_valid_image_digest(&f.image) {
        return Err(Error::invalid(format!(
            "task file: invalid image digest {:?}",
            f.image
        )));
    }
    if !f.toolchain.is_empty() && !is_valid_image_digest(&f.toolchain) {
        return Err(Error::invalid(format!(
            "task file: invalid toolchain digest {:?}",
            f.toolchain
        )));
    }
    if !f.platform.is_empty() && !is_valid_platform(&f.platform) {
        return Err(Error::invalid(format!(
            "task file: invalid platform {:?}",
            f.platform
        )));
    }
    validate_sections(&f.sections, "task file")?;

    for (plat, prof) in &f.platforms {
        if !is_valid_platform(plat) {
            return Err(Error::invalid(format!(
                "task file: invalid platform profile key {plat:?}"
            )));
        }
        if !prof.image.is_empty() && !prof.toolchain.is_empty() {
            return Err(Error::invalid(format!(
                "task file: platforms[{plat:?}] sets both image and toolchain; name one"
            )));
        }
        if !prof.image.is_empty() && !is_valid_image_digest(&prof.image) {
            return Err(Error::invalid(format!(
                "task file: platforms[{plat:?}] invalid image {:?}",
                prof.image
            )));
        }
        if !prof.toolchain.is_empty() && !is_valid_image_digest(&prof.toolchain) {
            return Err(Error::invalid(format!(
                "task file: platforms[{plat:?}] invalid toolchain {:?}",
                prof.toolchain
            )));
        }
        validate_sections(&prof.sections, &format!("task file: platforms[{plat:?}]"))?;
    }

    let raw_tasks = raw_obj.get("tasks").and_then(Value::as_object);
    for (name, t) in &f.tasks {
        let raw_task = raw_tasks
            .and_then(|m| m.get(name))
            .and_then(Value::as_object);
        validate_file_task(name, t, raw_task)?;
    }

    let raw_families = raw_obj.get("families").and_then(Value::as_object);
    for (name, fam) in &f.families {
        let raw_fam = raw_families
            .and_then(|m| m.get(name))
            .and_then(Value::as_object);
        validate_file_family(name, fam, raw_fam)?;
    }

    Ok(())
}

// Only argv[0] is the executable. Empty strings are valid argument values.
fn has_executable(run: &[String]) -> bool {
    run.first().is_some_and(|name| !name.is_empty())
}

fn validate_file_task(
    name: &str,
    t: &Task,
    raw_task: Option<&serde_json::Map<String, Value>>,
) -> Result<(), Error> {
    if !is_valid_name(name) {
        return Err(Error::invalid(format!(
            "task file: invalid task name {name:?}"
        )));
    }
    if !has_executable(&t.run) {
        return Err(Error::invalid(format!(
            "task file: task {name:?} has empty run command"
        )));
    }
    if !t.image.is_empty() && !t.toolchain.is_empty() {
        return Err(Error::invalid(format!(
            "task file: task {name:?} sets both image and toolchain; name one"
        )));
    }
    if !t.image.is_empty() && !is_valid_image_digest(&t.image) {
        return Err(Error::invalid(format!(
            "task file: task {name:?} invalid image {:?}",
            t.image
        )));
    }
    if !t.toolchain.is_empty() && !is_valid_image_digest(&t.toolchain) {
        return Err(Error::invalid(format!(
            "task file: task {name:?} invalid toolchain {:?}",
            t.toolchain
        )));
    }
    if raw_task.is_some_and(|m| m.contains_key("platforms")) && t.platforms.is_empty() {
        return Err(Error::invalid(format!(
            "task file: task {name:?} has empty platforms; omit platforms or name at least one"
        )));
    }
    if !t.platform.is_empty() && !t.platforms.is_empty() {
        return Err(Error::invalid(format!(
            "task file: task {name:?} sets both platform and platforms; name one"
        )));
    }
    if !t.platform.is_empty() && !is_valid_platform(&t.platform) {
        return Err(Error::invalid(format!(
            "task file: task {name:?} invalid platform {:?}",
            t.platform
        )));
    }
    let mut seen_platforms = BTreeSet::new();
    for p in &t.platforms {
        if !is_valid_platform(p) {
            return Err(Error::invalid(format!(
                "task file: task {name:?} invalid platform {p:?}"
            )));
        }
        if !seen_platforms.insert(p.as_str()) {
            return Err(Error::invalid(format!(
                "task file: task {name:?} names platform {p:?} twice"
            )));
        }
    }
    let ctx = format!("task file: task {name:?}");
    for inp in &t.inputs {
        validate_input(inp, &ctx)?;
    }
    for u in &t.uses {
        validate_use(u, true, &ctx)?;
    }
    for a in &t.after {
        if !is_valid_name(a) {
            return Err(Error::invalid(format!(
                "task file: task {name:?} invalid after target {a:?}"
            )));
        }
    }
    for o in &t.outputs {
        validate_output(o, &ctx)?;
    }
    for rep in &t.test_reports {
        validate_test_report(rep, &ctx)?;
    }
    for svc in &t.services {
        validate_service(svc, &ctx)?;
    }
    validate_env(&t.env, &ctx)?;
    validate_sections(&t.sections, &ctx)
}

fn validate_file_family(
    name: &str,
    fam: &Family,
    raw_fam: Option<&serde_json::Map<String, Value>>,
) -> Result<(), Error> {
    if !is_valid_name(name) {
        return Err(Error::invalid(format!(
            "task file: invalid family name {name:?}"
        )));
    }
    if !is_valid_name(&fam.over.kind) {
        return Err(Error::invalid(format!(
            "task file: family {name:?} invalid over.kind {:?}",
            fam.over.kind
        )));
    }
    if !fam.over.name.is_empty()
        && fam.over.name != FAMILY_NAME_DIR
        && fam.over.name != FAMILY_NAME_MANIFEST
    {
        return Err(Error::invalid(format!(
            "task file: family {name:?} invalid over.name {:?}",
            fam.over.name
        )));
    }
    if !has_executable(&fam.run) {
        return Err(Error::invalid(format!(
            "task file: family {name:?} has empty run command"
        )));
    }
    if !fam.image.is_empty() && !fam.toolchain.is_empty() {
        return Err(Error::invalid(format!(
            "task file: family {name:?} sets both image and toolchain; name one"
        )));
    }
    if !fam.image.is_empty() && !is_valid_image_digest(&fam.image) {
        return Err(Error::invalid(format!(
            "task file: family {name:?} invalid image {:?}",
            fam.image
        )));
    }
    if !fam.toolchain.is_empty() && !is_valid_image_digest(&fam.toolchain) {
        return Err(Error::invalid(format!(
            "task file: family {name:?} invalid toolchain {:?}",
            fam.toolchain
        )));
    }
    if raw_fam.is_some_and(|m| m.contains_key("platforms")) && fam.platforms.is_empty() {
        return Err(Error::invalid(format!(
            "task file: family {name:?} has empty platforms; omit platforms or name at least one"
        )));
    }
    if !fam.platform.is_empty() && !fam.platforms.is_empty() {
        return Err(Error::invalid(format!(
            "task file: family {name:?} sets both platform and platforms; name one"
        )));
    }
    if !fam.platform.is_empty() && !is_valid_platform(&fam.platform) {
        return Err(Error::invalid(format!(
            "task file: family {name:?} invalid platform {:?}",
            fam.platform
        )));
    }
    let mut seen_platforms = BTreeSet::new();
    for p in &fam.platforms {
        if !is_valid_platform(p) {
            return Err(Error::invalid(format!(
                "task file: family {name:?} invalid platform {p:?}"
            )));
        }
        if !seen_platforms.insert(p.as_str()) {
            return Err(Error::invalid(format!(
                "task file: family {name:?} names platform {p:?} twice"
            )));
        }
    }
    let ctx = format!("task file: family {name:?}");
    for inp in &fam.inputs {
        validate_input(inp, &ctx)?;
    }
    for u in &fam.uses {
        validate_use(u, true, &ctx)?;
    }
    for a in &fam.after {
        validate_family_after(a, &ctx)?;
    }
    for o in &fam.outputs {
        validate_output(o, &ctx)?;
    }
    for rep in &fam.test_reports {
        validate_test_report(rep, &ctx)?;
    }
    for svc in &fam.services {
        validate_service(svc, &ctx)?;
    }
    validate_env(&fam.env, &ctx)?;
    validate_sections(&fam.sections, &ctx)?;
    for (unit, secs) in &fam.unit_sections {
        if !is_valid_name(unit) {
            return Err(Error::invalid(format!(
                "task file: family {name:?} invalid unitSections key {unit:?}"
            )));
        }
        validate_sections(
            secs,
            &format!("task file: family {name:?} unitSections[{unit:?}]"),
        )?;
    }
    for (unit, ov) in &fam.unit_overrides {
        if !is_valid_name(unit) {
            return Err(Error::invalid(format!(
                "task file: family {name:?} invalid unitOverrides key {unit:?}"
            )));
        }
        // An omitted override inherits the family's command. An explicit
        // empty array must not be mistaken for that serde default.
        let has_run = raw_fam
            .and_then(|family| family.get("unitOverrides")?.get(unit)?.get("run"))
            .is_some();
        if has_run && !has_executable(&ov.run) {
            return Err(Error::invalid(format!(
                "task file: family {name:?} unitOverrides[{unit:?}] has empty run arg"
            )));
        }
        let ov_ctx = format!("task file: family {name:?} unitOverrides[{unit:?}]");
        for inp in &ov.inputs {
            validate_input(inp, &ov_ctx)?;
        }
        for u in &ov.uses {
            validate_use(u, true, &ov_ctx)?;
        }
        for a in &ov.after {
            validate_family_after(a, &ov_ctx)?;
        }
        validate_env(&ov.env, &ov_ctx)?;
        validate_sections(&ov.sections, &ov_ctx)?;
    }
    Ok(())
}

fn validate_plan(p: &Plan, raw: &Value) -> Result<(), Error> {
    if !is_valid_key_version(&p.key_version) {
        return Err(Error::invalid(format!(
            "plan: invalid keyVersion {:?}",
            p.key_version
        )));
    }
    if !is_valid_commit(&p.commit) {
        return Err(Error::invalid(format!(
            "plan: invalid commit {:?}",
            p.commit
        )));
    }
    if !p.base.is_empty() && !is_valid_commit(&p.base) {
        return Err(Error::invalid(format!("plan: invalid base {:?}", p.base)));
    }
    for name in &p.order {
        if !is_valid_name(name) {
            return Err(Error::invalid(format!(
                "plan: invalid task name in order: {name:?}"
            )));
        }
    }
    validate_sections(&p.sections, "plan")?;

    let raw_tasks = raw
        .as_object()
        .and_then(|o| o.get("tasks"))
        .and_then(Value::as_object)
        .ok_or_else(|| Error::invalid("plan: missing tasks object"))?;

    for (name, task) in &p.tasks {
        if !is_valid_name(name) {
            return Err(Error::invalid(format!("plan: invalid task name {name:?}")));
        }
        if !is_valid_hex_digest(&task.work_hash) {
            return Err(Error::invalid(format!(
                "plan: task {name:?} has invalid workHash {:?}",
                task.work_hash
            )));
        }
        if let Some(base) = &task.base_work_hash {
            if !is_valid_hex_digest(base) {
                return Err(Error::invalid(format!(
                    "plan: task {name:?} has invalid baseWorkHash {base:?}"
                )));
            }
        }
        if !task.image.is_empty() && !task.toolchain.is_empty() {
            return Err(Error::invalid(format!(
                "plan: task {name:?} sets both image and toolchain; name one"
            )));
        }
        if !task.image.is_empty() && !is_valid_image_digest(&task.image) {
            return Err(Error::invalid(format!(
                "plan: task {name:?} has invalid image {:?}",
                task.image
            )));
        }
        if !task.toolchain.is_empty() && !is_valid_image_digest(&task.toolchain) {
            return Err(Error::invalid(format!(
                "plan: task {name:?} has invalid toolchain {:?}",
                task.toolchain
            )));
        }
        if !task.platform.is_empty() && !is_valid_platform(&task.platform) {
            return Err(Error::invalid(format!(
                "plan: task {name:?} has invalid platform {:?}",
                task.platform
            )));
        }
        if !task.source_task.is_empty() && !is_valid_name(&task.source_task) {
            return Err(Error::invalid(format!(
                "plan: task {name:?} has invalid sourceTask {:?}",
                task.source_task
            )));
        }

        if p.version == 1 {
            if task.pre_key.is_some() || !task.awaits.is_empty() {
                return Err(Error::invalid(format!(
                    "plan: version 1 does not support preKey or awaits on task {name:?}; use version {PLAN_VERSION}"
                )));
            }
            if !task.family.is_empty()
                || !task.unit.is_empty()
                || !task.unit_dir.is_empty()
                || !task.unit_file.is_empty()
                || !task.source_task.is_empty()
                || !task.platform.is_empty()
                || !task.image.is_empty()
                || !task.toolchain.is_empty()
                || task.run.is_some()
                || task.env.is_some()
                || task.outputs.is_some()
                || task.test_reports.is_some()
            {
                return Err(Error::invalid(format!(
                    "plan: version 1 does not support expanded task fields on task {name:?}; use version {PLAN_VERSION}"
                )));
            }
        }

        // Verify the mutually exclusive key states against the raw JSON object
        // so that missing "key" on a non-hermetic task and "key": null on a
        // pending task are both caught.
        let raw_task = raw_tasks
            .get(name)
            .and_then(Value::as_object)
            .ok_or_else(|| Error::invalid(format!("plan: task {name:?} must be an object")))?;
        if raw_task.contains_key("baseWorkHash") && task.base_work_hash.is_none() {
            return Err(Error::invalid(format!(
                "plan: task {name:?} has invalid baseWorkHash null"
            )));
        }
        let has_key_prop = raw_task.contains_key("key");
        let has_pre_key_prop = raw_task.contains_key("preKey");
        let has_awaits_prop = raw_task.contains_key("awaits");

        match (
            has_key_prop,
            &task.key,
            has_pre_key_prop,
            &task.pre_key,
            has_awaits_prop,
        ) {
            (true, Some(k), false, None, false) => {
                if !is_valid_hex_digest(k) {
                    return Err(Error::invalid(format!(
                        "plan: task {name:?} has invalid key {k:?}"
                    )));
                }
            }
            (false, None, true, Some(pk), true) => {
                if !is_valid_hex_digest(pk) {
                    return Err(Error::invalid(format!(
                        "plan: task {name:?} has invalid preKey {pk:?}"
                    )));
                }
                if task.awaits.is_empty() {
                    return Err(Error::invalid(format!(
                        "plan: pending task {name:?} has empty awaits"
                    )));
                }
                for aw in &task.awaits {
                    if !is_valid_name(&aw.task) || !is_valid_name(&aw.output) {
                        return Err(Error::invalid(format!(
                            "plan: task {name:?} has invalid await ({:?}, {:?})",
                            aw.task, aw.output
                        )));
                    }
                    if aw.by != AWAIT_BY_CONTENT && aw.by != AWAIT_BY_KEY {
                        return Err(Error::invalid(format!(
                            "plan: task {name:?} await has invalid by {:?}",
                            aw.by
                        )));
                    }
                }
            }
            (true, None, false, None, false) => {
                // Non-hermetic task with explicit `"key": null`.
            }
            _ => {
                return Err(Error::invalid(format!(
                    "plan: task {name:?} must have exactly one of: key (64 hex), preKey+awaits, or key: null"
                )));
            }
        }

        // Expanded family member invariants matching task-plan.schema.json.
        let has_family = !task.family.is_empty();
        let has_unit_prop = raw_task.contains_key("unit");
        let has_unit_dir_prop = raw_task.contains_key("unitDir");
        let has_unit_file_prop = raw_task.contains_key("unitFile");
        if has_family {
            if !is_valid_name(&task.family) {
                return Err(Error::invalid(format!(
                    "plan: task {name:?} invalid family {:?}",
                    task.family
                )));
            }
            if !is_valid_name(&task.unit) {
                return Err(Error::invalid(format!(
                    "plan: task {name:?} family member requires valid unit"
                )));
            }
            if task.unit_dir.is_empty() {
                return Err(Error::invalid(format!(
                    "plan: task {name:?} family member requires non-empty unitDir"
                )));
            }
            if task.run.as_ref().is_none_or(Vec::is_empty) {
                return Err(Error::invalid(format!(
                    "plan: task {name:?} family member requires non-empty run"
                )));
            }
        } else if has_unit_prop || has_unit_dir_prop || has_unit_file_prop {
            return Err(Error::invalid(format!(
                "plan: task {name:?} sets unit/unitDir/unitFile without family"
            )));
        }
        if has_unit_file_prop && task.unit_file.is_empty() {
            return Err(Error::invalid(format!(
                "plan: task {name:?} has empty unitFile"
            )));
        }
        if raw_task.contains_key("run") && !task.run.as_deref().is_some_and(has_executable) {
            return Err(Error::invalid(format!("plan: task {name:?} has empty run")));
        }
        if let Some(ref env) = task.env {
            validate_env(env, &format!("plan: task {name:?}"))?;
        }
        if let Some(ref outs) = task.outputs {
            for o in outs {
                validate_output(o, &format!("plan: task {name:?}"))?;
            }
        }
        if let Some(ref reps) = task.test_reports {
            for rep in reps {
                validate_test_report(rep, &format!("plan: task {name:?}"))?;
            }
        }

        for inp in &task.inputs {
            if !is_valid_name(&inp.kind) {
                return Err(Error::invalid(format!(
                    "plan: task {name:?} invalid input kind {:?}",
                    inp.kind
                )));
            }
            if !is_valid_hex_digest(&inp.digest) {
                return Err(Error::invalid(format!(
                    "plan: task {name:?} invalid input digest {:?}",
                    inp.digest
                )));
            }
        }
        for u in &task.uses {
            validate_use(u, false, &format!("plan: task {name:?}"))?;
        }
        for a in &task.after {
            if !is_valid_name(a) {
                return Err(Error::invalid(format!(
                    "plan: task {name:?} invalid after {a:?}"
                )));
            }
        }
        validate_sections(&task.sections, &format!("plan: task {name:?}"))?;
    }

    Ok(())
}

fn validate_input(inp: &Input, ctx: &str) -> Result<(), Error> {
    if !is_valid_name(&inp.kind) {
        return Err(Error::invalid(format!(
            "{ctx}: invalid input kind {:?}",
            inp.kind
        )));
    }
    if let Some(ref spec) = inp.spec {
        if !spec.is_object() {
            return Err(Error::invalid(format!(
                "{ctx}: input spec must be an object"
            )));
        }
    }
    Ok(())
}

fn validate_use(u: &Use, allow_family_and_platform: bool, ctx: &str) -> Result<(), Error> {
    if !is_valid_name(&u.output) {
        return Err(Error::invalid(format!(
            "{ctx}: uses has invalid output name {:?}",
            u.output
        )));
    }
    if !allow_family_and_platform {
        if !u.family.is_empty() || !u.by.is_empty() || u.optional || !u.platform.is_empty() {
            return Err(Error::invalid(format!(
                "{ctx}: concrete uses must name only task and output"
            )));
        }
        if !is_valid_name(&u.task) {
            return Err(Error::invalid(format!(
                "{ctx}: uses has invalid task name {:?}",
                u.task
            )));
        }
        return Ok(());
    }
    if !u.platform.is_empty() && !is_valid_platform(&u.platform) {
        return Err(Error::invalid(format!(
            "{ctx}: uses has invalid platform {:?}",
            u.platform
        )));
    }
    match (!u.task.is_empty(), !u.family.is_empty()) {
        (true, false) => {
            if !is_valid_name(&u.task) {
                return Err(Error::invalid(format!(
                    "{ctx}: uses has invalid task name {:?}",
                    u.task
                )));
            }
            if !u.by.is_empty() && u.by != EDGE_BY_COVERING {
                return Err(Error::invalid(format!(
                    "{ctx}: task use has invalid by {:?}; only \"covering\" is supported",
                    u.by
                )));
            }
            if u.optional {
                return Err(Error::invalid(format!(
                    "{ctx}: task use cannot set optional"
                )));
            }
            Ok(())
        }
        (false, true) => {
            if !is_valid_name(&u.family) {
                return Err(Error::invalid(format!(
                    "{ctx}: uses has invalid family name {:?}",
                    u.family
                )));
            }
            if !u.by.is_empty()
                && u.by != EDGE_BY_UNIT
                && u.by != EDGE_BY_COVERING
                && u.by != EDGE_BY_PACKAGE
            {
                return Err(Error::invalid(format!(
                    "{ctx}: family use has invalid by {:?}",
                    u.by
                )));
            }
            if u.optional && u.by != EDGE_BY_UNIT {
                return Err(Error::invalid(format!(
                    "{ctx}: family use optional requires by: \"unit\""
                )));
            }
            Ok(())
        }
        _ => Err(Error::invalid(format!(
            "{ctx}: uses must name exactly one of task or family"
        ))),
    }
}

fn validate_family_after(a: &FamilyAfter, ctx: &str) -> Result<(), Error> {
    if !a.platform.is_empty() && !is_valid_platform(&a.platform) {
        return Err(Error::invalid(format!(
            "{ctx}: after has invalid platform {:?}",
            a.platform
        )));
    }
    match (!a.task.is_empty(), !a.family.is_empty()) {
        (true, false) => {
            if !is_valid_name(&a.task) {
                return Err(Error::invalid(format!(
                    "{ctx}: after has invalid task name {:?}",
                    a.task
                )));
            }
            if !a.by.is_empty() || a.optional {
                return Err(Error::invalid(format!(
                    "{ctx}: task after cannot set by or optional"
                )));
            }
            Ok(())
        }
        (false, true) => {
            if !is_valid_name(&a.family) {
                return Err(Error::invalid(format!(
                    "{ctx}: after has invalid family name {:?}",
                    a.family
                )));
            }
            if !a.by.is_empty() && a.by != EDGE_BY_UNIT {
                return Err(Error::invalid(format!(
                    "{ctx}: family after has invalid by {:?}",
                    a.by
                )));
            }
            if a.optional && a.by != EDGE_BY_UNIT {
                return Err(Error::invalid(format!(
                    "{ctx}: family after optional requires by: \"unit\""
                )));
            }
            Ok(())
        }
        _ => Err(Error::invalid(format!(
            "{ctx}: after must name exactly one of task or family"
        ))),
    }
}

fn validate_output(o: &Output, ctx: &str) -> Result<(), Error> {
    if !is_valid_name(&o.name) {
        return Err(Error::invalid(format!(
            "{ctx}: invalid output name {:?}",
            o.name
        )));
    }
    if !o.key_by.is_empty() && o.key_by != OUTPUT_KEY_BY_KEY && o.key_by != OUTPUT_KEY_BY_CONTENT {
        return Err(Error::invalid(format!(
            "{ctx}: output {:?} has invalid keyBy {:?}",
            o.name, o.key_by
        )));
    }
    match o.kind.as_str() {
        OUTPUT_PATHS => {
            if o.paths.is_empty() {
                return Err(Error::invalid(format!(
                    "{ctx}: paths output {:?} requires at least one path",
                    o.name
                )));
            }
            for p in &o.paths {
                if !p.contains('{') {
                    // Validate non-template paths strictly; template paths with
                    // placeholders are expanded during `tasks plan`.
                    if p.contains('*') || p.contains('?') || p.contains('[') {
                        check_pattern(p).map_err(|err| {
                            Error::invalid(format!("{ctx}: output {:?} path {p:?}: {err}", o.name))
                        })?;
                    } else {
                        check_path(p).map_err(|err| {
                            Error::invalid(format!("{ctx}: output {:?} path {p:?}: {err}", o.name))
                        })?;
                    }
                }
            }
            Ok(())
        }
        OUTPUT_IMAGE | OUTPUT_VALUE => {
            if !o.paths.is_empty() {
                return Err(Error::invalid(format!(
                    "{ctx}: {} output {:?} must not set paths",
                    o.kind, o.name
                )));
            }
            Ok(())
        }
        other => Err(Error::invalid(format!(
            "{ctx}: output {:?} has unknown kind {other:?}",
            o.name
        ))),
    }
}

fn validate_service(svc: &Service, ctx: &str) -> Result<(), Error> {
    if !is_valid_name(&svc.name) {
        return Err(Error::invalid(format!(
            "{ctx}: invalid service name {:?}",
            svc.name
        )));
    }
    if !is_valid_service_image(&svc.image) {
        return Err(Error::invalid(format!(
            "{ctx}: service {:?} has invalid image {:?}",
            svc.name, svc.image
        )));
    }
    Ok(())
}

fn validate_env(env: &BTreeMap<String, String>, ctx: &str) -> Result<(), Error> {
    for key in env.keys() {
        if !is_valid_env_name(key) {
            return Err(Error::invalid(format!(
                "{ctx}: invalid env variable name {key:?}"
            )));
        }
    }
    Ok(())
}

fn validate_sections(sections: &BTreeMap<String, Value>, ctx: &str) -> Result<(), Error> {
    for (name, val) in sections {
        if !is_valid_name(name) {
            return Err(Error::invalid(format!(
                "{ctx}: invalid section name {name:?}"
            )));
        }
        if !val.is_object() {
            return Err(Error::invalid(format!(
                "{ctx}: section {name:?} must be a JSON object"
            )));
        }
    }
    Ok(())
}

fn validate_test_report(rep: &TestReport, ctx: &str) -> Result<(), Error> {
    if rep.format != TEST_REPORT_JUNIT {
        return Err(Error::invalid(format!(
            "{ctx}: testReport has unknown format {:?}",
            rep.format
        )));
    }
    if rep.paths.is_empty() {
        return Err(Error::invalid(format!(
            "{ctx}: testReport requires at least one path"
        )));
    }
    for p in &rep.paths {
        if p.is_empty() {
            return Err(Error::invalid(format!("{ctx}: testReport has empty path")));
        }
        if !p.contains('{') {
            if crate::pattern::has_wildcard(p) {
                check_pattern(p).map_err(|err| {
                    Error::invalid(format!("{ctx}: testReport path {p:?}: {err}"))
                })?;
            } else {
                check_path(p).map_err(|err| {
                    Error::invalid(format!("{ctx}: testReport path {p:?}: {err}"))
                })?;
            }
        }
    }
    for pat in &rep.forbid_skip_patterns {
        if pat.is_empty() {
            return Err(Error::invalid(format!(
                "{ctx}: testReport has empty forbidSkipPatterns entry"
            )));
        }
    }
    Ok(())
}

fn is_false(b: &bool) -> bool {
    !*b
}

fn is_zero_u64(n: &u64) -> bool {
    *n == 0
}

pub(crate) fn is_valid_name(s: &str) -> bool {
    if !s.bytes().next().is_some_and(|b| b.is_ascii_lowercase()) {
        return false;
    }
    s.split('-').all(|seg| {
        !seg.is_empty()
            && seg
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit())
    })
}

pub(crate) fn is_valid_hex_digest(s: &str) -> bool {
    s.len() == 64 && s.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
}

pub(crate) fn is_valid_image_digest(s: &str) -> bool {
    match s.strip_prefix("sha256:") {
        Some(hex) => is_valid_hex_digest(hex),
        None => false,
    }
}

pub(crate) fn is_valid_platform(s: &str) -> bool {
    fn word(part: &str, underscore: bool) -> bool {
        !part.is_empty()
            && part
                .bytes()
                .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || (underscore && b == b'_'))
    }
    let mut parts = s.split('/');
    let (Some(os), Some(arch)) = (parts.next(), parts.next()) else {
        return false;
    };
    let variant = parts.next();
    parts.next().is_none()
        && word(os, false)
        && word(arch, true)
        && variant.is_none_or(|v| word(v, false))
}

fn is_valid_env_name(s: &str) -> bool {
    let mut bytes = s.bytes();
    let Some(first) = bytes.next() else {
        return false;
    };
    if !(first.is_ascii_alphabetic() || first == b'_') {
        return false;
    }
    bytes.all(|b| b.is_ascii_alphanumeric() || b == b'_')
}

fn is_valid_service_image(s: &str) -> bool {
    let Some((repo, digest)) = s.split_once('@') else {
        return false;
    };
    !repo.is_empty()
        && !repo.bytes().any(|b| b.is_ascii_whitespace())
        && is_valid_image_digest(digest)
}

fn is_valid_commit(s: &str) -> bool {
    (s.len() == 40 || s.len() == 64) && s.bytes().all(|b| matches!(b, b'0'..=b'9' | b'a'..=b'f'))
}

fn is_valid_key_version(s: &str) -> bool {
    let Some((num, fmt)) = s.split_once(':') else {
        return false;
    };
    !num.is_empty() && num.bytes().all(|b| b.is_ascii_digit()) && (fmt == "sha1" || fmt == "sha256")
}
