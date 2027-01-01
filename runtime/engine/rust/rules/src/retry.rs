//! The retry policy and refusal messages shared by the rules hosts.

use crate::{Code, Command, Refusal};

/// Runs allowed when a row moves before a host can apply a change set.
pub const MAX_ATTEMPTS: usize = 8;

/// Host-only parameter for retrying a merge after a database constraint
/// refused its commit. See [`crate::OperationDecl::defers_commit`].
pub const DEFER_COMMIT_REASON: &str = "_deferCommitReason";

/// The busy refusal of a command, naming the key when it has one (D58).
pub fn busy_refusal(type_name: &str, command: &Command, attempts: usize) -> Refusal {
    let key = command
        .action
        .key()
        .filter(|key| !key.is_empty())
        .map(|key| format!(" {key}"))
        .unwrap_or_default();
    busy(
        format!(
            "{} of {type_name}{key}: the row kept moving while the command ran",
            command.action.name()
        ),
        attempts,
    )
}

/// A request can span several rows and identifies itself by its kind.
pub fn busy_request(kind: &str, attempts: usize) -> Refusal {
    busy(
        format!("{kind}: the rows kept moving while the request ran"),
        attempts,
    )
}

fn busy(reason: String, attempts: usize) -> Refusal {
    Refusal::new(
        Code::Busy,
        format!(
            "{reason}; it ran {attempts} times and nothing was written, so it may be tried again"
        ),
    )
}
