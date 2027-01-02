//! Pure, zero-I/O information-flow control (IFC) confidentiality lattice,
//! egress checker, and sandbox boundary validator for `@agents` runs (#924).
//!
//! The engine and HTTP runtime share the IFC lattice and egress checks.
//! HTTP adds agent configuration, declassification and sandbox boundaries.

use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};
use serde_json::Value;

#[doc(inline)]
pub use superschematic_schema_runtime::ifc::*;

/// Enforcement mode for IFC egress checks on an agent definition.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub enum IfcMode {
    #[serde(rename = "enforce")]
    Enforce,
    #[serde(rename = "ask-declassify")]
    AskDeclassify,
    #[serde(rename = "audit-only")]
    AuditOnly,
}

impl IfcMode {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Enforce => "enforce",
            Self::AskDeclassify => "ask-declassify",
            Self::AuditOnly => "audit-only",
        }
    }

    pub fn parse(text: &str) -> Option<Self> {
        match text {
            "enforce" => Some(Self::Enforce),
            "ask-declassify" => Some(Self::AskDeclassify),
            "audit-only" => Some(Self::AuditOnly),
            _ => None,
        }
    }
}

/// Table-level `@classification` binding configuration.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TableClassification {
    pub policy: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub field: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub level: Option<String>,
    #[serde(default)]
    pub monotonic: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub override_permission: Option<String>,
}

/// Metadata persisted on `AgentApproval.ifcDeclassification`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct DeclassificationMetadata {
    pub reason: String,
    pub observed_sources: Vec<SourceRef>,
    pub required_readers: ReaderSetSnapshot,
    pub required_clearances: BTreeMap<String, usize>,
    pub destination: LabelSnapshot,
    pub eligible_approvers: Vec<String>,
    pub empty_reader_set: bool,
}

/// Input to [`check_sandbox_boundary`]: checks whether a sandbox with
/// `enable_internet: true` is allowed for an agent definition.
#[derive(Debug, Clone, Default)]
pub struct SandboxBoundaryInput<'a> {
    pub enable_internet: bool,
    pub ifc_max_clearance: Option<&'a Value>,
    pub permits_confidential_reads: bool,
    pub allow_untrusted_internet_with_confidential_reads: bool,
    pub policies: Option<&'a PolicyRegistry>,
}

/// Result of [`check_sandbox_boundary`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum SandboxBoundaryDecision {
    Allowed { audited_opt_in: bool },
    Refused { reason: String },
}

/// Checks whether a sandbox run may enable raw internet access alongside
/// confidential reads or non-zero `ifcMaxClearance`.
pub fn check_sandbox_boundary(input: &SandboxBoundaryInput<'_>) -> SandboxBoundaryDecision {
    if !input.enable_internet {
        return SandboxBoundaryDecision::Allowed {
            audited_opt_in: false,
        };
    }
    let has_elevated_clearance = has_nonzero_max_clearance(input.ifc_max_clearance, input.policies);
    if !has_elevated_clearance && !input.permits_confidential_reads {
        return SandboxBoundaryDecision::Allowed {
            audited_opt_in: false,
        };
    }
    if input.allow_untrusted_internet_with_confidential_reads {
        return SandboxBoundaryDecision::Allowed {
            audited_opt_in: true,
        };
    }
    SandboxBoundaryDecision::Refused {
        reason: "sandbox enableInternet=true is refused when the agent definition permits confidential reads or maxClearance > none; set allowUntrustedInternetWithConfidentialReads=true to explicitly opt in (audited)".to_owned(),
    }
}

fn has_nonzero_max_clearance(raw: Option<&Value>, policies: Option<&PolicyRegistry>) -> bool {
    let Some(val) = raw else {
        return false;
    };
    let parsed: Option<Value> = match val {
        Value::Null => return false,
        Value::String(s) => {
            let trimmed = s.trim();
            if trimmed.is_empty() || trimmed == "null" {
                return false;
            }
            serde_json::from_str(trimmed).ok()
        }
        other => Some(other.clone()),
    };
    let Some(Value::Object(map)) = parsed else {
        return false;
    };
    for (policy, entry) in map {
        match entry {
            Value::Number(n) => {
                if n.as_f64().unwrap_or(0.0) > 0.0 {
                    return true;
                }
            }
            Value::String(level) => {
                let trimmed = level.trim();
                if trimmed.is_empty() || trimmed.eq_ignore_ascii_case("none") {
                    continue;
                }
                if let Some(reg) = policies {
                    if let Ok(idx) = reg.resolve_level(&policy, trimmed) {
                        if idx > 0 {
                            return true;
                        }
                        continue;
                    }
                }
                // Fail-closed: unknown level name is treated as potentially elevated.
                return true;
            }
            _ => {}
        }
    }
    false
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;
    use std::path::PathBuf;

    #[test]
    fn parity_vectors_match_canonical_file() {
        let path = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
            .join("..")
            .join("testdata")
            .join("ifc_parity.json");
        let raw = std::fs::read_to_string(&path).expect("read ifc_parity.json");
        let doc: Value = serde_json::from_str(&raw).expect("parse ifc_parity.json");
        let cases = doc["cases"].as_array().expect("cases array");
        let top_policies = doc["policies"].clone();
        assert!(!cases.is_empty(), "parity vector file must not be empty");
        for case in cases {
            let name = case["name"].as_str().unwrap_or("<unnamed>");
            let mut command = case["command"].clone();
            if let Some(obj) = command.as_object_mut() {
                if !obj.contains_key("policies")
                    && obj.get("op").and_then(Value::as_str) != Some("eligible_approvers")
                {
                    obj.insert("policies".to_owned(), top_policies.clone());
                }
            }
            let input = serde_json::to_vec(&command).expect("encode command");
            let actual = evaluate_command_json(&input)
                .unwrap_or_else(|(c, m)| panic!("case {name} failed: {c}: {m}"));
            let expected = &case["expect"];
            assert_eq!(&actual, expected, "parity mismatch for case {name}");
        }
    }

    #[test]
    fn persisted_flow_accepts_json_and_text_columns() {
        let state = FlowState::new(Some("team".into()));
        let snapshot = serde_json::to_value(state.to_snapshot()).unwrap();
        for column in [json!(snapshot.to_string()), snapshot] {
            assert_eq!(FlowState::parse_value(Some(&column)).unwrap(), state);
        }
        assert_eq!(FlowState::parse_value(None).unwrap(), FlowState::default());
        assert!(matches!(
            FlowState::parse_value(Some(&json!("invalid"))),
            Err(PolicyError::InvalidSnapshot(_))
        ));
    }

    #[test]
    fn sandbox_boundary_checks() {
        let reg = PolicyRegistry::from_policies(vec![ClassificationPolicy {
            name: "personnel".to_owned(),
            levels: vec![
                "public".to_owned(),
                "internal".to_owned(),
                "confidential".to_owned(),
            ],
        }])
        .unwrap();

        let max_conf = json!({ "personnel": "confidential" });
        let max_pub = json!({ "personnel": "public" });

        // Internet disabled -> allowed
        assert_eq!(
            check_sandbox_boundary(&SandboxBoundaryInput {
                enable_internet: false,
                ifc_max_clearance: Some(&max_conf),
                permits_confidential_reads: true,
                allow_untrusted_internet_with_confidential_reads: false,
                policies: Some(&reg),
            }),
            SandboxBoundaryDecision::Allowed {
                audited_opt_in: false
            }
        );

        // Internet enabled + public clearance only -> allowed
        assert_eq!(
            check_sandbox_boundary(&SandboxBoundaryInput {
                enable_internet: true,
                ifc_max_clearance: Some(&max_pub),
                permits_confidential_reads: false,
                allow_untrusted_internet_with_confidential_reads: false,
                policies: Some(&reg),
            }),
            SandboxBoundaryDecision::Allowed {
                audited_opt_in: false
            }
        );

        // Internet enabled + confidential clearance without opt-in -> refused
        assert!(matches!(
            check_sandbox_boundary(&SandboxBoundaryInput {
                enable_internet: true,
                ifc_max_clearance: Some(&max_conf),
                permits_confidential_reads: false,
                allow_untrusted_internet_with_confidential_reads: false,
                policies: Some(&reg),
            }),
            SandboxBoundaryDecision::Refused { .. }
        ));

        // Internet enabled + confidential reads with opt-in -> allowed & audited
        assert_eq!(
            check_sandbox_boundary(&SandboxBoundaryInput {
                enable_internet: true,
                ifc_max_clearance: Some(&max_conf),
                permits_confidential_reads: true,
                allow_untrusted_internet_with_confidential_reads: true,
                policies: Some(&reg),
            }),
            SandboxBoundaryDecision::Allowed {
                audited_opt_in: true
            }
        );
    }
}
