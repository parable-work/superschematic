//! Moderation, composable content moderation on a table's rows (#931).
//!
//! A table implements it (`implements Moderation<Post, { reasons, moderatorPermission,
//! escalatePermission?, ownerPermission?, tombstoneField, authorField }>`).
//!
//! Its owned fields on the row (`moderation_removed_at`, `moderation_tombstone_reason`,
//! and internal `moderation_removed_by`) track removal state and public tombstone metadata.
//! Its private sub-table `openReports` (keyed by reporter subject) deduplicates open
//! reports per caller on each row without exposing reporter identities on ordinary reads.
//!
//! Operations:
//! - `report({ reason, note? })`: authenticated caller files an open report; validates
//!   `reason` against `config.reasons` (`invalid_reason`) and refuses duplicate open
//!   reports from the same caller (`duplicate_report`). Never returns other reports.
//! - `remove({ reason, reportIds? })`: requires `config.moderatorPermission`
//!   (`permission_denied`); sets `removedAt`, `tombstoneReason`, and `removedBy`, and
//!   clears open reports on the row.
//! - `restore({ reason })`: requires `config.moderatorPermission` (`permission_denied`);
//!   refuses if the row is not currently removed (`not_removed`), otherwise clears
//!   `removedAt`, `tombstoneReason`, and `removedBy`.
//!
//! `read_view` computes per-reader `tombstone` metadata: `null` while live,
//! `{ removed: true, reason }` for non-moderators once removed (omitting `removedBy`
//! and open reports), and `{ removed: true, reason, removedAt, removedBy }` for callers
//! holding `moderatorPermission`.

use std::collections::{BTreeMap, BTreeSet};

use serde_json::{json, Map, Value};
use superschematic_rules::{
    Behavior, ConfigError, ConfigTarget, Cx, Declaration, Hook, Row, SchemaIssue, SubRow, Veto,
    View,
};

use crate::declared;
use crate::schema::{self, Issues};
use crate::subjects::canonical_subject;

/// The behavior's name, as its declaration has it.
pub const NAME: &str = "Moderation";

/// Moderation's declaration, read in place: the copy `make behaviors` writes of
/// the one the compiler registers.
pub const DECLARATION: &str = include_str!("../declarations/Moderation.behavior.json");

/// Owned field holding when the row was removed, in epoch milliseconds.
pub const REMOVED_AT: &str = "removedAt";
/// Owned field holding the sanitized public removal reason.
pub const TOMBSTONE_REASON: &str = "tombstoneReason";
/// Owned field holding the internal moderator subject who removed the row.
pub const REMOVED_BY: &str = "removedBy";
/// Per-reader computed field returning tombstone metadata.
pub const TOMBSTONE: &str = "tombstone";

/// Private sub-table of open reports on a row, keyed by reporter subject.
pub const OPEN_REPORTS: &str = "openReports";
pub const REPORT_REPORTER: &str = "reporter";
pub const REPORT_REASON: &str = "reason";
pub const REPORT_NOTE: &str = "note";
pub const REPORT_REPORTED_AT: &str = "reportedAt";

/// Operations.
pub const REPORT: &str = "report";
pub const REMOVE: &str = "remove";
pub const RESTORE: &str = "restore";

/// Events.
pub const EVENT_REPORTED: &str = "reported";
pub const EVENT_REMOVED: &str = "removed";
pub const EVENT_RESTORED: &str = "restored";

/// Veto codes.
pub const INVALID_REASON: &str = "invalid_reason";
pub const DUPLICATE_REPORT: &str = "duplicate_report";
pub const PERMISSION_DENIED: &str = "permission_denied";
pub const NOT_REMOVED: &str = "not_removed";

const CONFIG_KEYS: [&str; 6] = [
    "authorField",
    "escalatePermission",
    "moderatorPermission",
    "ownerPermission",
    "reasons",
    "tombstoneField",
];

const REPORT_PARAM_KEYS: [&str; 2] = ["note", "reason"];
const REMOVE_PARAM_KEYS: [&str; 2] = ["reason", "reportIds"];
const RESTORE_PARAM_KEYS: [&str; 1] = ["reason"];

const MAX_NOTE_LENGTH: usize = 2000;
const MAX_REASON_LENGTH: usize = 500;

/// Moderation's parsed config.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ModerationConfig {
    pub reasons: Vec<String>,
    pub moderator_permission: String,
    pub escalate_permission: String,
    pub owner_permission: Option<String>,
    pub tombstone_field: String,
    pub author_field: String,
}

impl ModerationConfig {
    pub fn parse(raw: &Value) -> Result<Self, ConfigError> {
        let mut issues = Issues::default();
        let Some(obj) = raw.as_object() else {
            issues.push("", "type", "must be object");
            return Err(ConfigError::Schema(issues.into_issues()));
        };
        for key in obj.keys() {
            if !CONFIG_KEYS.contains(&key.as_str()) {
                issues.push(
                    "",
                    "additionalProperties",
                    format!("unknown key {}", schema::quoted(key)),
                );
            }
        }

        let mut reasons = Vec::new();
        match obj.get("reasons") {
            None => issues.push("", "required", "must have required property 'reasons'"),
            Some(Value::Array(items)) => {
                if items.is_empty() {
                    issues.push("/reasons", "minItems", "must NOT have fewer than 1 items");
                }
                let mut seen = BTreeSet::new();
                for (i, item) in items.iter().enumerate() {
                    let path = format!("/reasons/{i}");
                    match item.as_str() {
                        Some(s) if !s.is_empty() => {
                            if !seen.insert(s.to_owned()) {
                                issues.push(
                                    "/reasons",
                                    "uniqueItems",
                                    "must NOT have duplicate items",
                                );
                            } else {
                                reasons.push(s.to_owned());
                            }
                        }
                        Some(_) => {
                            issues.push(&path, "minLength", "must NOT have fewer than 1 characters")
                        }
                        None => issues.push(&path, "type", "must be string"),
                    }
                }
            }
            Some(_) => issues.push("/reasons", "type", "must be array"),
        }

        let moderator_permission = required_non_empty(obj, "moderatorPermission", &mut issues);
        let escalate_permission = optional_non_empty(obj, "escalatePermission", &mut issues);
        let owner_permission = optional_non_empty(obj, "ownerPermission", &mut issues);
        let tombstone_field = required_non_empty(obj, "tombstoneField", &mut issues);
        let author_field = required_non_empty(obj, "authorField", &mut issues);

        if !issues.is_empty() {
            return Err(ConfigError::Schema(issues.into_issues()));
        }

        let moderator_permission = moderator_permission.unwrap_or_default();
        let escalate_permission =
            escalate_permission.unwrap_or_else(|| moderator_permission.clone());
        Ok(Self {
            reasons,
            moderator_permission,
            escalate_permission,
            owner_permission,
            tombstone_field: tombstone_field.unwrap_or_default(),
            author_field: author_field.unwrap_or_default(),
        })
    }
}

fn required_non_empty(obj: &Map<String, Value>, key: &str, issues: &mut Issues) -> Option<String> {
    let path = format!("/{key}");
    match obj.get(key) {
        None => {
            issues.push(
                "",
                "required",
                format!("must have required property '{key}'"),
            );
            None
        }
        Some(Value::String(s)) if !s.is_empty() => Some(s.clone()),
        Some(Value::String(_)) => {
            issues.push(&path, "minLength", "must NOT have fewer than 1 characters");
            None
        }
        Some(_) => {
            issues.push(&path, "type", "must be string");
            None
        }
    }
}

fn optional_non_empty(obj: &Map<String, Value>, key: &str, issues: &mut Issues) -> Option<String> {
    let path = format!("/{key}");
    match obj.get(key) {
        None => None,
        Some(Value::String(s)) if !s.is_empty() => Some(s.clone()),
        Some(Value::String(_)) => {
            issues.push(&path, "minLength", "must NOT have fewer than 1 characters");
            None
        }
        Some(_) => {
            issues.push(&path, "type", "must be string");
            None
        }
    }
}

fn details_map(value: Value) -> Map<String, Value> {
    match value {
        Value::Object(map) => map,
        _ => Map::new(),
    }
}

fn check_params_issues(operation: &str, params: &Value) -> Issues {
    let mut issues = Issues::default();
    let Some(obj) = params.as_object() else {
        issues.push("", "type", "must be object");
        return issues;
    };
    let allowed: &[&str] = match operation {
        REPORT => &REPORT_PARAM_KEYS,
        REMOVE => &REMOVE_PARAM_KEYS,
        RESTORE => &RESTORE_PARAM_KEYS,
        _ => return issues,
    };
    for key in obj.keys() {
        if !allowed.contains(&key.as_str()) {
            issues.push(
                "",
                "additionalProperties",
                format!("must NOT have additional properties: {key}"),
            );
        }
    }
    match operation {
        REPORT => {
            required_non_empty(obj, "reason", &mut issues);
            if let Some(note) = obj.get("note") {
                match note.as_str() {
                    Some(s) if s.chars().count() > MAX_NOTE_LENGTH => issues.push(
                        "/note",
                        "maxLength",
                        format!("must NOT have more than {MAX_NOTE_LENGTH} characters"),
                    ),
                    Some(_) => {}
                    None => issues.push("/note", "type", "must be string"),
                }
            }
        }
        REMOVE => {
            if let Some(r) = required_non_empty(obj, "reason", &mut issues) {
                if r.chars().count() > MAX_REASON_LENGTH {
                    issues.push(
                        "/reason",
                        "maxLength",
                        format!("must NOT have more than {MAX_REASON_LENGTH} characters"),
                    );
                }
            }
            if let Some(ids) = obj.get("reportIds") {
                match ids.as_array() {
                    Some(list) => {
                        for (i, item) in list.iter().enumerate() {
                            let path = format!("/reportIds/{i}");
                            match item.as_str() {
                                Some(s) if !s.is_empty() => {}
                                Some(_) => issues.push(
                                    &path,
                                    "minLength",
                                    "must NOT have fewer than 1 characters",
                                ),
                                None => issues.push(&path, "type", "must be string"),
                            }
                        }
                    }
                    None => issues.push("/reportIds", "type", "must be array"),
                }
            }
        }
        RESTORE => {
            if let Some(r) = required_non_empty(obj, "reason", &mut issues) {
                if r.chars().count() > MAX_REASON_LENGTH {
                    issues.push(
                        "/reason",
                        "maxLength",
                        format!("must NOT have more than {MAX_REASON_LENGTH} characters"),
                    );
                }
            }
        }
        _ => {}
    }
    issues
}

/// Returns the sanitized tombstone reason when a row is moderated-removed and the
/// caller does not hold the Moderation use's `moderatorPermission`. Used by
/// sibling behaviors (such as `Comments` reads) to mask removed content cleanly.
pub(crate) fn active_tombstone_for_non_moderator<C>(view: &View<'_, C>) -> Hook<Option<String>> {
    let removed_at = view.get_of(NAME, REMOVED_AT);
    let is_removed = removed_at.as_ref().is_some_and(|v| !v.is_null());
    if !is_removed {
        return Ok(None);
    }
    let Some(raw_cfg) = view.config_of(view.type_name(), NAME)? else {
        return Ok(None);
    };
    let moderator_permission = raw_cfg
        .get("moderatorPermission")
        .and_then(Value::as_str)
        .unwrap_or("");
    if !moderator_permission.is_empty() && view.can(moderator_permission)? {
        return Ok(None);
    }
    let reason = view
        .get_of(NAME, TOMBSTONE_REASON)
        .and_then(|v| v.as_str().map(str::to_owned))
        .unwrap_or_else(|| "removed by moderator".to_owned());
    Ok(Some(reason))
}

/// The Moderation behavior implementation.
#[derive(Clone, Copy, Debug, Default)]
pub struct Moderation;

impl Behavior for Moderation {
    type Config = ModerationConfig;

    fn declaration(&self) -> Declaration {
        declared::declaration(DECLARATION)
    }

    fn parse_config(
        &self,
        raw: &Value,
        target: &ConfigTarget<'_>,
    ) -> Result<Self::Config, ConfigError> {
        let cfg = ModerationConfig::parse(raw)?;
        let fields = target.fields();
        if !fields.is_empty() {
            if !fields.iter().any(|f| f.name == cfg.tombstone_field) {
                return Err(ConfigError::Rule(format!(
                    "tombstoneField '{}' is not a field of {}",
                    cfg.tombstone_field,
                    target.type_name()
                )));
            }
            if cfg.author_field != "createdBy" && !fields.iter().any(|f| f.name == cfg.author_field)
            {
                return Err(ConfigError::Rule(format!(
                    "authorField '{}' is not a field of {}",
                    cfg.author_field,
                    target.type_name()
                )));
            }
        }
        Ok(cfg)
    }

    fn check_params(
        &self,
        _config: &Self::Config,
        operation: &str,
        params: &Value,
    ) -> Vec<SchemaIssue> {
        check_params_issues(operation, params).into_issues()
    }

    fn operation(&self, cx: &Cx<'_, Self::Config>, name: &str, params: &Value) -> Hook<Value> {
        match name {
            REPORT => report_op(cx, params),
            REMOVE => remove_op(cx, params),
            RESTORE => restore_op(cx, params),
            _ => Err(cx.defect(format!("Moderation has no operation '{name}'"))),
        }
    }

    fn read_view(&self, view: &View<'_, Self::Config>) -> Hook<Map<String, Value>> {
        let mut out = Map::new();
        let removed_at = view.get(REMOVED_AT);
        let is_removed = removed_at.as_ref().is_some_and(|v| !v.is_null());
        if !is_removed {
            out.insert(TOMBSTONE.into(), Value::Null);
            return Ok(out);
        }
        let reason = view
            .get(TOMBSTONE_REASON)
            .and_then(|v| v.as_str().map(str::to_owned))
            .unwrap_or_default();
        let is_moderator = view.can(&view.config().moderator_permission)?;
        let tombstone = if is_moderator {
            json!({
                "removed": true,
                "reason": reason,
                "removedAt": removed_at.unwrap_or(Value::Null),
                "removedBy": view.get(REMOVED_BY).unwrap_or(Value::Null),
            })
        } else {
            json!({
                "removed": true,
                "reason": reason,
            })
        };
        out.insert(TOMBSTONE.into(), tombstone);
        Ok(out)
    }

    fn read_fields(
        &self,
        _config: &Self::Config,
        row: &Row,
        _tables: &BTreeMap<String, Vec<SubRow>>,
    ) -> Map<String, Value> {
        // Never expose openReports or removedBy on generic read_fields.
        let mut out = Map::new();
        if let Some(owned) = row.owned.get(NAME) {
            if let Some(removed_at) = owned.get(REMOVED_AT) {
                if !removed_at.is_null() {
                    out.insert(REMOVED_AT.into(), removed_at.clone());
                }
            }
            if let Some(reason) = owned.get(TOMBSTONE_REASON) {
                if !reason.is_null() {
                    out.insert(TOMBSTONE_REASON.into(), reason.clone());
                }
            }
        }
        out
    }
}

fn report_op(cx: &Cx<'_, ModerationConfig>, params: &Value) -> Hook<Value> {
    let reason = params
        .get("reason")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_owned();
    let note = params
        .get("note")
        .and_then(Value::as_str)
        .map(str::to_owned);

    let caller_subject = cx.caller().subject.trim();
    if caller_subject.is_empty() {
        return Err(cx.veto(
            Veto::new("an authenticated caller is required to submit a report")
                .with_code(PERMISSION_DENIED),
        ));
    }
    let reporter = canonical_subject(caller_subject);

    if !cx.config().reasons.iter().any(|r| r == &reason) {
        return Err(cx.veto(
            Veto::new(format!(
                "reason '{reason}' is not an allowed moderation reason"
            ))
            .with_code(INVALID_REASON)
            .with_details(details_map(json!({
                "reason": reason,
                "allowed": cx.config().reasons,
            }))),
        ));
    }

    let existing = cx.sub_rows(OPEN_REPORTS)?;
    if existing.iter().any(|row| row.key == reporter) {
        return Err(cx.veto(
            Veto::new("caller already has an open report on this item")
                .with_code(DUPLICATE_REPORT)
                .with_details(details_map(json!({ "reason": reason }))),
        ));
    }

    let now = cx.now();
    let mut values = Map::new();
    values.insert(REPORT_REASON.into(), Value::String(reason.clone()));
    if let Some(note_text) = note {
        values.insert(REPORT_NOTE.into(), Value::String(note_text));
    }
    values.insert(REPORT_REPORTED_AT.into(), Value::from(now));
    cx.insert_row(OPEN_REPORTS, &reporter, values)?;

    cx.emit(
        EVENT_REPORTED,
        json!({
            "reason": reason,
            "reportedAt": now,
        }),
    )?;

    Ok(json!({
        "reported": true,
        "reason": reason,
    }))
}

fn remove_op(cx: &Cx<'_, ModerationConfig>, params: &Value) -> Hook<Value> {
    let reason = params
        .get("reason")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_owned();

    if !cx.can(&cx.config().moderator_permission)? {
        return Err(cx.veto(
            Veto::new(format!(
                "removing content requires permission '{}'",
                cx.config().moderator_permission
            ))
            .with_code(PERMISSION_DENIED)
            .with_details(details_map(
                json!({ "permission": cx.config().moderator_permission }),
            )),
        ));
    }

    let now = cx.now();
    let actor = canonical_subject(cx.caller().subject.trim());
    cx.set(REMOVED_AT, Value::from(now))?;
    cx.set(TOMBSTONE_REASON, Value::String(reason.clone()))?;
    cx.set(REMOVED_BY, Value::String(actor))?;

    let existing = cx.sub_rows(OPEN_REPORTS)?;
    let mut cleared: i64 = 0;
    for row in existing {
        cx.delete_row(OPEN_REPORTS, &row.key)?;
        cleared += 1;
    }

    cx.emit(
        EVENT_REMOVED,
        json!({
            "reason": reason,
            "removedAt": now,
        }),
    )?;

    Ok(json!({
        "removed": true,
        "removedAt": now,
        "reason": reason,
        "clearedReports": cleared,
    }))
}

fn restore_op(cx: &Cx<'_, ModerationConfig>, params: &Value) -> Hook<Value> {
    let reason = params
        .get("reason")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_owned();

    if !cx.can(&cx.config().moderator_permission)? {
        return Err(cx.veto(
            Veto::new(format!(
                "restoring content requires permission '{}'",
                cx.config().moderator_permission
            ))
            .with_code(PERMISSION_DENIED)
            .with_details(details_map(
                json!({ "permission": cx.config().moderator_permission }),
            )),
        ));
    }

    let removed_at = cx.get(REMOVED_AT);
    if !removed_at.as_ref().is_some_and(|v| !v.is_null()) {
        return Err(cx.veto(Veto::new("row is not currently removed").with_code(NOT_REMOVED)));
    }

    let now = cx.now();
    cx.set(REMOVED_AT, Value::Null)?;
    cx.set(TOMBSTONE_REASON, Value::Null)?;
    cx.set(REMOVED_BY, Value::Null)?;

    cx.emit(
        EVENT_RESTORED,
        json!({
            "reason": reason,
            "restoredAt": now,
        }),
    )?;

    Ok(json!({
        "restored": true,
        "reason": reason,
    }))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_valid_config_and_defaults_escalate_permission() {
        let cfg = ModerationConfig::parse(&json!({
            "reasons": ["spam", "harassment"],
            "moderatorPermission": "moderation.act",
            "tombstoneField": "body",
            "authorField": "createdBy"
        }))
        .expect("valid config");
        assert_eq!(cfg.reasons, vec!["spam", "harassment"]);
        assert_eq!(cfg.moderator_permission, "moderation.act");
        assert_eq!(cfg.escalate_permission, "moderation.act");
        assert_eq!(cfg.owner_permission, None);
        assert_eq!(cfg.tombstone_field, "body");
        assert_eq!(cfg.author_field, "createdBy");
    }

    #[test]
    fn rejects_empty_or_duplicate_reasons() {
        assert!(ModerationConfig::parse(&json!({
            "reasons": [],
            "moderatorPermission": "moderation.act",
            "tombstoneField": "body",
            "authorField": "createdBy"
        }))
        .is_err());

        assert!(ModerationConfig::parse(&json!({
            "reasons": ["spam", "spam"],
            "moderatorPermission": "moderation.act",
            "tombstoneField": "body",
            "authorField": "createdBy"
        }))
        .is_err());
    }
}
