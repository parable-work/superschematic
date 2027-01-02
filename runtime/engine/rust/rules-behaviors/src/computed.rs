//! Checks and diagnostics common to Derived and Formulas fields.

use serde_json::Value;
use superschematic_rules::{Cx, Hook, View};

use crate::schema::{self, Issues};

const MAX_NAME: usize = 64;

// require refuses a caller without the config's permission, in the
// engine's words but for the namespace, which a table has none of.
pub(crate) fn require<C>(cx: &Cx<'_, C>, what: &str, fields: &str, permission: &str) -> Hook<()> {
    if cx.can(permission)? {
        return Ok(());
    }
    Err(cx.forbidden(format!(
        "{} may not {what} the {fields} of {}: it needs {permission}",
        cx.caller().subject,
        cx.type_name()
    )))
}

// row_of names the row a message is about: its type and its key.
pub(crate) fn row_of<C>(view: &View<'_, C>) -> String {
    match view.key() {
        Some(key) => format!("{} {key}", view.type_name()),
        None => view.type_name().to_owned(),
    }
}

pub(crate) fn fields_issues(
    fields: &Value,
    max_fields: usize,
    field_issues: fn(&str, &Value, &mut Issues),
    issues: &mut Issues,
) {
    let at = "/fields";
    let Some(named) = fields.as_object() else {
        issues.push(at, "type", "must be object");
        return;
    };
    if named.is_empty() {
        issues.push(at, "minProperties", "must NOT have fewer than 1 properties");
    }
    if named.len() > max_fields {
        issues.push(
            at,
            "maxProperties",
            format!("must NOT have more than {max_fields} properties"),
        );
    }
    for (name, entry) in named {
        // A name its propertyNames refuses fails at the object, after the
        // name's own failures.
        let length = schema::length(name);
        if !(1..=MAX_NAME).contains(&length) {
            if length < 1 {
                issues.push(at, "minLength", "must NOT have fewer than 1 characters");
            } else {
                issues.push(
                    at,
                    "maxLength",
                    format!("must NOT have more than {MAX_NAME} characters"),
                );
            }
            issues.push(at, "propertyNames", "property name must be valid");
        }
        field_issues(&schema::member(at, name), entry, issues);
    }
}

// bounded_text lists what a value breaks of `{ type: string, minLength,
// maxLength }`.
pub(crate) fn bounded_text(at: &str, value: &Value, min: usize, max: usize, issues: &mut Issues) {
    let Some(text) = value.as_str() else {
        issues.push(at, "type", "must be string");
        return;
    };
    let length = schema::length(text);
    if length < min {
        issues.push(
            at,
            "minLength",
            format!("must NOT have fewer than {min} characters"),
        );
    }
    if length > max {
        issues.push(
            at,
            "maxLength",
            format!("must NOT have more than {max} characters"),
        );
    }
}
