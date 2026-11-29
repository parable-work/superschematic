//! Strict two-plane separation between Plane 1 (Product Instance / Data Plane)
//! and Plane 2 (Platform Evolution / Builder Control Plane).

use std::collections::BTreeMap;
use std::fmt;

use serde::{Deserialize, Serialize};

use crate::auth::{Principal, PrincipalKind};

/// Execution plane for an agent dispatcher or principal.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum AgentPlane {
    /// Plane 1: Product Instance / Data Plane.
    #[default]
    Product,
    /// Plane 2: Platform Evolution / Builder Control Plane.
    Platform,
}

impl AgentPlane {
    /// Wire identifier for this execution plane (`"product"` or `"platform"`).
    pub fn as_str(self) -> &'static str {
        match self {
            AgentPlane::Product => "product",
            AgentPlane::Platform => "platform",
        }
    }
}

/// Explicit Plane 2 platform-evolution permissions. Never satisfied by bare `*`
/// and always stripped from Plane 1 agent principals.
pub mod platform_permissions {
    pub const DEVELOP: &str = "platform.develop";
    pub const DEPLOY: &str = "platform.deploy";
    pub const ROLLBACK: &str = "platform.rollback";
}

/// Refusal returned when a caller attempts to cross or bypass the Plane 1 / Plane 2 wall.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct PlaneEscalationError {
    pub status: u16,
    pub code: &'static str,
    pub message: String,
}

impl fmt::Display for PlaneEscalationError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(&self.message)
    }
}

impl std::error::Error for PlaneEscalationError {}

/// Returns true when `permission` belongs to the Plane 2 `platform.*` namespace.
pub fn is_platform_permission(permission: &str) -> bool {
    let trimmed = permission.trim().to_ascii_lowercase();
    trimmed == "platform" || trimmed == "platform.*" || trimmed.starts_with("platform.")
}

/// Removes all Plane 2 `platform.*` permissions from a Plane 1 permission list.
pub fn strip_platform_permissions(permissions: &[String]) -> Vec<String> {
    permissions
        .iter()
        .filter(|p| !is_platform_permission(p))
        .cloned()
        .collect()
}

/// Returns true when `name` belongs to the Plane 2 builder/platform tool namespace.
pub fn is_platform_tool_name(name: &str) -> bool {
    let trimmed = name.trim();
    let lower = trimmed
        .strip_prefix('!')
        .unwrap_or(trimmed)
        .to_ascii_lowercase();
    lower.starts_with("builder.")
        || lower.starts_with("platform.")
        || lower.starts_with("builder_")
        || lower.starts_with("platform_")
}

const EXACT_BLOCKED_PROD_SECRETS: &[&str] = &[
    "CLOUDFLARE_API_TOKEN",
    "CLOUDFLARE_ACCOUNT_API_TOKEN",
    "CF_API_TOKEN",
    "NEON_API_KEY",
    "PROD_DATABASE_URL",
    "PULUMI_ACCESS_TOKEN",
    "VERCEL_TOKEN",
    "FLY_API_TOKEN",
    "AWS_SECRET_ACCESS_KEY",
    "OP_SERVICE_ACCOUNT_TOKEN",
];

const PREFIX_BLOCKED_PROD_SECRETS: &[&str] = &["PRODUCTION_", "GITHUB_DEPLOY_", "STRIPE_LIVE_"];

const PROD_SENSITIVE_MARKERS: &[&str] = &["SECRET", "TOKEN", "KEY", "PASSWORD", "DSN", "URL"];

/// Returns true when an env/secret key is a Production deploy credential that
/// must never enter a Plane 2 Builder sandbox.
pub fn is_blocked_builder_secret_name(key: &str, extra: &[String]) -> bool {
    let upper = key.trim().to_ascii_uppercase();
    if EXACT_BLOCKED_PROD_SECRETS.contains(&upper.as_str()) {
        return true;
    }
    if PREFIX_BLOCKED_PROD_SECRETS
        .iter()
        .any(|prefix| upper.starts_with(prefix))
    {
        return true;
    }
    if upper.starts_with("PROD_")
        && PROD_SENSITIVE_MARKERS
            .iter()
            .any(|marker| upper.contains(marker))
    {
        return true;
    }
    extra
        .iter()
        .any(|x| !x.is_empty() && x.eq_ignore_ascii_case(key))
}

/// Strips Production deploy secret keys from `map` and returns the sorted list
/// of stripped key names.
pub fn strip_builder_prod_secrets<T>(
    map: &mut BTreeMap<String, T>,
    extra: &[String],
) -> Vec<String> {
    let stripped: Vec<String> = map
        .keys()
        .filter(|k| is_blocked_builder_secret_name(k, extra))
        .cloned()
        .collect();
    for key in &stripped {
        map.remove(key);
    }
    stripped
}

/// Returns true when `permissions` explicitly grants `required` (exact match or
/// `platform.*`). Deliberately ignores bare wildcard `*`.
pub fn has_explicit_platform_permission(permissions: &[String], required: &str) -> bool {
    let target = required.trim().to_ascii_lowercase();
    permissions.iter().any(|raw| {
        let p = raw.trim().to_ascii_lowercase();
        p == target || p == "platform.*"
    })
}

/// Enforces the Plane 1 -> Plane 2 boundary:
/// - Rejects external `party` principals and any caller stamped `claims.plane == "product"`.
/// - Rejects `agent` principals lacking `claims.plane == "platform"`.
/// - Requires a human admin (`PrincipalKind::User`) for `platform.deploy` and `platform.rollback`.
/// - Requires an explicit `platform.*` permission (never satisfied by bare `*`).
pub fn require_plane2_caller(
    principal: &Principal,
    required: &str,
) -> Result<(), PlaneEscalationError> {
    if principal.subject.trim().is_empty() {
        return Err(PlaneEscalationError {
            status: 401,
            code: "unauthenticated",
            message: "Plane 2 operation requires an authenticated principal".to_owned(),
        });
    }
    if principal.kind == PrincipalKind::Party {
        return Err(PlaneEscalationError {
            status: 403,
            code: "plane_escalation_forbidden",
            message: "external party principals cannot access Plane 2".to_owned(),
        });
    }
    let claimed_plane = principal
        .claims
        .get("plane")
        .and_then(|v| v.as_str())
        .map(str::trim);
    if claimed_plane.is_some_and(|p| p.eq_ignore_ascii_case("product")) {
        return Err(PlaneEscalationError {
            status: 403,
            code: "plane_escalation_forbidden",
            message: "Plane 1 product principals cannot escalate to Plane 2".to_owned(),
        });
    }
    let human_only =
        required == platform_permissions::DEPLOY || required == platform_permissions::ROLLBACK;
    if principal.kind == PrincipalKind::Agent {
        if human_only {
            return Err(PlaneEscalationError {
                status: 403,
                code: "human_admin_required",
                message: format!(
                    "{required} requires an explicit human admin principal; agents cannot deploy or roll back"
                ),
            });
        }
        if !claimed_plane.is_some_and(|p| p.eq_ignore_ascii_case("platform")) {
            return Err(PlaneEscalationError {
                status: 403,
                code: "plane_escalation_forbidden",
                message: "agent principal without Plane 2 platform claim cannot access Plane 2"
                    .to_owned(),
            });
        }
    }
    if !has_explicit_platform_permission(&principal.permissions, required) {
        return Err(PlaneEscalationError {
            status: 403,
            code: "forbidden",
            message: format!("Plane 2 operation requires explicit {required} permission"),
        });
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    #[test]
    fn strips_platform_permissions_and_detects_tools() {
        let perms = vec![
            "tasks.read".to_owned(),
            "platform.develop".to_owned(),
            "platform.deploy".to_owned(),
            "platform.*".to_owned(),
            "calendar.write".to_owned(),
        ];
        assert_eq!(
            strip_platform_permissions(&perms),
            vec!["tasks.read".to_owned(), "calendar.write".to_owned()]
        );
        assert!(is_platform_tool_name("builder.check"));
        assert!(is_platform_tool_name("platform.deploy"));
        assert!(is_platform_tool_name("!builder.build_all"));
        assert!(!is_platform_tool_name("tasks.list"));
        assert!(!has_explicit_platform_permission(
            &["*".to_owned()],
            platform_permissions::DEVELOP
        ));
        assert!(has_explicit_platform_permission(
            &[platform_permissions::DEVELOP.to_owned()],
            platform_permissions::DEVELOP
        ));
    }

    #[test]
    fn strips_production_deploy_secrets_from_builder_sandbox() {
        let mut env = BTreeMap::new();
        env.insert("AGENT_RUN_ID".to_owned(), "run-1".to_owned());
        env.insert("CLOUDFLARE_API_TOKEN".to_owned(), "cf-secret".to_owned());
        env.insert("NEON_API_KEY".to_owned(), "neon-secret".to_owned());
        env.insert("PROD_DATABASE_URL".to_owned(), "postgres://prod".to_owned());
        env.insert("PRODUCTION_KEY".to_owned(), "prod-key".to_owned());
        env.insert("CUSTOM_SECRET".to_owned(), "custom".to_owned());

        let stripped = strip_builder_prod_secrets(&mut env, &["CUSTOM_SECRET".to_owned()]);
        assert_eq!(env.len(), 1);
        assert_eq!(env.get("AGENT_RUN_ID").map(String::as_str), Some("run-1"));
        assert_eq!(stripped.len(), 5);
    }

    #[test]
    fn enforces_zero_plane1_escalation_and_human_only_deploy() {
        let mut product_agent = Principal::new(
            "run-p1",
            vec![
                "*".to_owned(),
                platform_permissions::DEVELOP.to_owned(),
                platform_permissions::DEPLOY.to_owned(),
            ],
        )
        .of_kind(PrincipalKind::Agent);
        product_agent
            .claims
            .insert("plane".to_owned(), json!("product"));
        assert_eq!(
            require_plane2_caller(&product_agent, platform_permissions::DEVELOP)
                .unwrap_err()
                .code,
            "plane_escalation_forbidden"
        );

        let unstamped_agent =
            Principal::new("run-legacy", vec![platform_permissions::DEVELOP.to_owned()])
                .of_kind(PrincipalKind::Agent);
        assert_eq!(
            require_plane2_caller(&unstamped_agent, platform_permissions::DEVELOP)
                .unwrap_err()
                .code,
            "plane_escalation_forbidden"
        );

        let wildcard_user = Principal::new("user-1", vec!["*".to_owned()]);
        assert_eq!(
            require_plane2_caller(&wildcard_user, platform_permissions::DEVELOP)
                .unwrap_err()
                .code,
            "forbidden"
        );

        let mut builder_agent = Principal::new(
            "run-p2",
            vec![
                platform_permissions::DEVELOP.to_owned(),
                platform_permissions::DEPLOY.to_owned(),
                platform_permissions::ROLLBACK.to_owned(),
            ],
        )
        .of_kind(PrincipalKind::Agent);
        builder_agent
            .claims
            .insert("plane".to_owned(), json!("platform"));
        assert!(require_plane2_caller(&builder_agent, platform_permissions::DEVELOP).is_ok());
        assert_eq!(
            require_plane2_caller(&builder_agent, platform_permissions::DEPLOY)
                .unwrap_err()
                .code,
            "human_admin_required"
        );
        assert_eq!(
            require_plane2_caller(&builder_agent, platform_permissions::ROLLBACK)
                .unwrap_err()
                .code,
            "human_admin_required"
        );

        let human_admin = Principal::new(
            "admin-1",
            vec![
                platform_permissions::DEPLOY.to_owned(),
                platform_permissions::ROLLBACK.to_owned(),
            ],
        );
        assert!(require_plane2_caller(&human_admin, platform_permissions::DEPLOY).is_ok());
        assert!(require_plane2_caller(&human_admin, platform_permissions::ROLLBACK).is_ok());
    }
}
