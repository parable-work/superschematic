//! Checks and diagnostics common to Derived and Formulas fields.

use superschematic_rules::{Cx, Hook};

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
