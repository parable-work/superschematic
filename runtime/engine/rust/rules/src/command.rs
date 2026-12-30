//! What the core is asked to run (D103): a create, an update, a delete, a
//! restore of a soft-deleted row (#1360), an
//! operation of one use on a row, an operation of one use on the table as a
//! whole (D104), a deadline that fell due, a write of a row the outbox hands
//! it, a read of the fields its uses compute through reads, or the define
//! and publish checks of a type's configs. Every command carries its caller,
//! the time it runs at, in epoch milliseconds, since the core reads no
//! clock, and the host's id for the request, which the keys a behavior
//! makes are derived from, since the core makes no id; a create carries
//! the id the host will write. An update, a delete, a restore and an operation may
//! carry the caller's preconditions too, which the uses' guards hold the
//! command to (D16, D104).
//!
//! The list of actions is open (a behavior's own outbox events may join it),
//! so a host matches it with a fallback arm.

use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};

use crate::changes::RowChange;
use crate::permissions::PermissionMatcher;
use crate::spec::TypeSpec;

/// Who makes the call: a subject and the permissions it holds. A service
/// standing in for an end user (D37) holds none, so a behavior that asks
/// whether it holds a permission is told no.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Caller {
    pub subject: String,
    #[serde(default)]
    pub permissions: Vec<String>,
    /// True when no end user came with the call: the principal is a
    /// service's own.
    #[serde(default, skip_serializing_if = "is_false")]
    pub stands_in: bool,
    /// The subject the caller acts for (D77): an agent's principal acting
    /// for a person, which Provenance records beside who wrote a field
    /// (D73). `None` for a caller that acts for no one.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub acting_for: Option<String>,
    /// What the caller is (D156): `user`, `party`, `agent` or `extension`,
    /// or of a host whose rows an audience may open to people outside it
    /// (#1360), `guest`, or `link`, a share link with nobody signed in.
    /// `None` reads as a user, as every host's caller did before D200.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub kind: Option<String>,
    /// What the subject it acts for is, in the words of `kind`. `None`
    /// reads as a user: the engine's caller names the subject alone (D77).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub acting_for_kind: Option<String>,
    /// The Agent whose run the caller is (D158, D200). Each run is a
    /// principal of its own, so a rule that asks "the same Agent" reads
    /// this. `None` for a caller that is no agent run, or whose host does
    /// not say.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub agent: Option<String>,
    /// The ids of the teams the caller belongs to, directly or through
    /// another team (#735), as the host's authentication resolved them: an
    /// audience that names a team admits its members (D156). Empty for a
    /// host that resolves none.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub teams: Vec<String>,
    /// How the host authenticated the caller for this call (D200), which an
    /// Approvals requirement's proof reads. `None` when the host reports
    /// nothing, which proves nothing.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub assurance: Option<Assurance>,
    /// The channel kind the call came over (D157, #606): `sms`, `email` or
    /// another a channel adapter names, for a reply or an inbound message
    /// the host runs as its sender, which Comments records as a message's
    /// `via`. `None` for a call over the host's own API, which names none.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub channel: Option<String>,
    /// True when `permissions` are the answers of a matcher of the host's
    /// own (D103): each permission the host asked its matcher about and
    /// was granted, and no other. The core then holds the caller to those
    /// names alone, by equality, and asks its own matcher nothing
    /// ([`Caller::holds`]): a permission the host did not ask about is one
    /// the caller does not hold, so the core never admits what the host's
    /// matcher would refuse.
    #[serde(default, skip_serializing_if = "is_false")]
    pub exact_permissions: bool,
}

/// How the host authenticated a caller for one call (D200). The core
/// trusts the host's report as it trusts the subject.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Assurance {
    /// When the caller's session last signed in, in epoch milliseconds.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub signed_in_at: Option<i64>,
    /// Whether the caller proved user verification for this call: a
    /// passkey assertion with the UV flag, over a challenge bound to the
    /// request. It counts as a sign-in at the call's time.
    #[serde(default, skip_serializing_if = "is_false")]
    pub user_verified: bool,
}

fn is_false(flag: &bool) -> bool {
    !*flag
}

impl Caller {
    /// A caller with a subject and its permissions.
    pub fn new<P: Into<String>>(
        subject: impl Into<String>,
        permissions: impl IntoIterator<Item = P>,
    ) -> Self {
        Caller {
            subject: subject.into(),
            permissions: permissions.into_iter().map(Into::into).collect(),
            stands_in: false,
            ..Caller::default()
        }
    }

    /// A service standing in for an end user: a subject and no
    /// permissions.
    pub fn standing_in(subject: impl Into<String>) -> Self {
        Caller {
            subject: subject.into(),
            permissions: Vec::new(),
            stands_in: true,
            ..Caller::default()
        }
    }

    /// The caller whose permissions are the ones a matcher of the host's
    /// own granted, each held by its name alone
    /// ([`Caller::exact_permissions`]).
    pub fn with_exact_permissions(mut self) -> Self {
        self.exact_permissions = true;
        self
    }

    /// Whether the caller holds `permission`. A service standing in for an
    /// end user holds none (D37). A caller whose permissions are its
    /// host's matcher's answers holds the ones named, by equality; any
    /// other is asked of `matcher`, the core's.
    pub fn holds(&self, matcher: &dyn PermissionMatcher, permission: &str) -> bool {
        if self.stands_in {
            return false;
        }
        if self.exact_permissions {
            return self.permissions.iter().any(|held| held == permission);
        }
        matcher.matches(&self.permissions, &[permission.to_owned()])
    }

    /// The caller acting for a subject (D77).
    pub fn acting_for(mut self, subject: impl Into<String>) -> Self {
        self.acting_for = Some(subject.into());
        self
    }

    /// The caller as a principal of a kind (D156): `user`, `party`,
    /// `agent` or `extension`.
    pub fn of_kind(mut self, kind: impl Into<String>) -> Self {
        self.kind = Some(kind.into());
        self
    }

    /// The kind of the subject the caller acts for (D156).
    pub fn acting_for_kind(mut self, kind: impl Into<String>) -> Self {
        self.acting_for_kind = Some(kind.into());
        self
    }

    /// The caller as a run of an Agent (D158, D200): a principal of kind
    /// agent whose Agent the rules that ask for one read.
    pub fn run_of(mut self, agent: impl Into<String>) -> Self {
        self.kind = Some("agent".to_owned());
        self.agent = Some(agent.into());
        self
    }

    /// The caller as a member of teams, by their ids (#735).
    pub fn in_teams<T: Into<String>>(mut self, teams: impl IntoIterator<Item = T>) -> Self {
        self.teams = teams.into_iter().map(Into::into).collect();
        self
    }

    /// The caller with the assurance its host reports for the call (D200).
    pub fn with_assurance(mut self, assurance: Assurance) -> Self {
        self.assurance = Some(assurance);
        self
    }

    /// The caller as it came over a channel kind (D157, #606): a reply's or
    /// an inbound message's sender.
    pub fn over(mut self, channel: impl Into<String>) -> Self {
        self.channel = Some(channel.into());
        self
    }
}

/// One command: who calls, when, what, and the host's id for the request.
/// It may gain members, so a host builds it with [`Command::new`].
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
#[non_exhaustive]
pub struct Command {
    pub caller: Caller,
    /// The time the command runs at, in epoch milliseconds: what a
    /// behavior's context answers for now.
    pub now: i64,
    pub action: Action,
    /// The host's id for the request: unique per command, and the same
    /// each time the host runs the command again, after a read, a lock or
    /// a row that moved. The keys a behavior makes (`Cx::new_key`) are
    /// derived from it, so a run again makes the same keys. Empty when the
    /// host gives none, and then a behavior that makes a key is refused.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub request: String,
    /// The caller's preconditions (D16, D104): each use's entry by its use
    /// id (an implements use's id is its behavior's name: `{ "Lease": {
    /// "token": 3 } }`), checked against the use's behavior before the row
    /// is read, and handed to that use's guard as the request's
    /// precondition ([`crate::View::precondition`]). Only an update, a
    /// delete, a restore and an operation present them; empty for none.
    #[serde(default, skip_serializing_if = "Map::is_empty")]
    pub preconditions: Map<String, Value>,
    /// The namespace the command runs in; absent or empty reads as `default`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub namespace: Option<String>,
}

impl Command {
    /// A command with no request id yet.
    pub fn new(caller: Caller, now: i64, action: Action) -> Self {
        Command {
            caller,
            now,
            action,
            request: String::new(),
            preconditions: Map::new(),
            namespace: None,
        }
    }

    /// The command with the host's id for the request.
    pub fn with_request(mut self, request: impl Into<String>) -> Self {
        self.request = request.into();
        self
    }

    /// The command with the caller's preconditions, by use id.
    pub fn with_preconditions(mut self, preconditions: Map<String, Value>) -> Self {
        self.preconditions = preconditions;
        self
    }

    /// The command scoped to a namespace.
    pub fn with_namespace(mut self, namespace: impl Into<String>) -> Self {
        let namespace = namespace.into();
        self.namespace = (!namespace.is_empty()).then_some(namespace);
        self
    }
}

/// A concurrent-safe list delta for one own list field on [`Action::Update`]
/// (#814): ids to add, ids to remove, and an optional ceiling on the
/// resulting length.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ListOp {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub add: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub remove: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max: Option<usize>,
}

/// What a command does.
#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(
    tag = "kind",
    rename_all = "camelCase",
    rename_all_fields = "camelCase"
)]
#[non_exhaustive]
pub enum Action {
    /// The define check: every use names a behavior the core runs, the
    /// uses' ids are distinct, and each behavior parses its config.
    Define,
    /// The publish check: the define check, then each behavior's rule for
    /// the change of its config from the published version (`from`) to the
    /// one the command runs on. `from` is `None` for a first version.
    Publish {
        #[serde(default)]
        from: Option<TypeSpec>,
    },
    /// A new row: its own fields (the author's, not a behavior's), each
    /// use's create parameters by use id, and the key the host will write:
    /// the caller's or one the host made. `None` leaves the key to the
    /// host's layout, and the change set's create has none.
    Create {
        #[serde(default)]
        id: Option<String>,
        #[serde(default)]
        own: Map<String, Value>,
        #[serde(default)]
        params: Map<String, Value>,
    },
    /// A merge patch (RFC 7396) of a row's own fields, optionally with
    /// concurrent-safe list deltas (`list_ops`) applied against the live row
    /// inside the optimistic-concurrency retry loop (#814).
    Update {
        key: String,
        #[serde(default)]
        patch: Map<String, Value>,
        #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
        list_ops: BTreeMap<String, ListOp>,
    },
    /// A row's delete, with the rows its uses take along
    /// ([`crate::Behavior::along`], #1360). The core does not say whether a
    /// table keeps deleted rows: the host's layout does.
    Delete { key: String },
    /// A soft-deleted row made live again (#1360), with the rows its uses
    /// bring back ([`crate::Behavior::along`]), and a merge patch of its own
    /// fields, held to an update's validation; absent in JSON when empty. A
    /// row that is not soft-deleted, a live one among them, is not found.
    Restore {
        key: String,
        #[serde(default, skip_serializing_if = "Map::is_empty")]
        patch: Map<String, Value>,
    },
    /// An operation of one use, by the use's id and the operation's
    /// declared name.
    Operation {
        key: String,
        use_id: String,
        operation: String,
        #[serde(default = "empty_object")]
        params: Value,
    },
    /// An operation of one use on the table as a whole (D104), by the use's
    /// id and the operation's declared name: one its declaration's scope
    /// `schema` gives ([`crate::Declaration::find_table_operation`]). It runs
    /// on no row: it reads rows through the reads across a table, writes them
    /// only through `Cx::call_on` and `Cx::create_row`, and presents no
    /// preconditions.
    TableOperation {
        use_id: String,
        operation: String,
        #[serde(default = "empty_object")]
        params: Value,
    },
    /// A deadline a use armed that fell due: the time it was armed to fall
    /// due at and the payload it was armed with. The host runs it only
    /// while the deadline is still armed at that time, so a deadline
    /// cleared or moved since cannot fall due on its old arming: a worker's
    /// claim of the deadline's message, which the unit that applies the
    /// change set completes, or the host's read of the arming before each
    /// run and its spend in that unit. The core does not check it (D103):
    /// the host's record of an arming is the only one. A host runs it at
    /// its clock's time, and never before `at`.
    Deadline {
        key: String,
        use_id: String,
        name: String,
        at: i64,
        #[serde(default)]
        payload: Value,
    },
    /// A write of a row that the outbox hands the core (D103): the row's
    /// key and the change. The core runs the uses that hear the row's
    /// writes on the row as it is now, and the listeners of other types the
    /// row's relations reach.
    Change { key: String, change: RowChange },
    /// A read of a row (D103, D104's step 4): the fields each use computes
    /// at a read, beyond its owned columns, by use id, as the change set's
    /// result: the ones it computes from the row and its own sub-tables at
    /// the command's time ([`crate::Behavior::read_fields_at`]: Revisions'
    /// pendingProposals, Derived's fields and stale, #587) and the ones it
    /// computes through the reads it asks for
    /// ([`crate::Behavior::read_view`]: Rollups' values over the rows that
    /// point at the row, Dependencies' blocked over its blockers). It runs no
    /// guard and writes nothing; a host reads the row's own and owned fields
    /// itself.
    Read { key: String },
    /// A caller's signal about a row (D77's primitive 2): the use whose
    /// behavior declares it, its name and its data. The core holds it to the
    /// declaration (a signal its operations alone send is `forbidden`), to
    /// [`crate::MAX_SIGNAL_DATA_BYTES`] and to the behavior's check of the
    /// data ([`crate::Behavior::check_signal`]), on a row the host has; it
    /// writes nothing, and the change set's signals hold the one sent. The
    /// access policy is the host's to ask, `read` or `write` as the
    /// signal's access says, with the operation `signal:<name>`.
    Signal {
        key: String,
        use_id: String,
        name: String,
        #[serde(default = "empty_object")]
        data: Value,
    },
    /// An operation of the namespace as a whole (D77's primitive 3), by its
    /// behavior and its declared name
    /// ([`crate::Declaration::find_namespace_operation`]): it runs on no type
    /// and no row, over the types that compose the behavior and that the
    /// caller may read ([`crate::ReadRequest::Composing`]), keyed by the
    /// caller. The spec a host runs it on is not read. It presents no
    /// preconditions.
    NamespaceOperation {
        behavior: String,
        operation: String,
        #[serde(default = "empty_object")]
        params: Value,
    },
}

fn empty_object() -> Value {
    Value::Object(Map::new())
}

impl Action {
    /// What a refusal names as refused: `define`, `publish`, `create`,
    /// `update`, `delete`, `restore`, the operation's name (of a row, of the table or of
    /// the namespace), the deadline's, the signal's, `change` or `read`.
    pub fn name(&self) -> &str {
        match self {
            Action::Define => "define",
            Action::Publish { .. } => "publish",
            Action::Create { .. } => "create",
            Action::Update { .. } => "update",
            Action::Delete { .. } => "delete",
            Action::Restore { .. } => "restore",
            Action::Operation { operation, .. }
            | Action::TableOperation { operation, .. }
            | Action::NamespaceOperation { operation, .. } => operation,
            Action::Deadline { name, .. } | Action::Signal { name, .. } => name,
            Action::Change { .. } => "change",
            Action::Read { .. } => "read",
        }
    }

    /// The action's kind, as its JSON tag writes it: `define`, `publish`,
    /// `create`, `update`, `delete`, `restore`, `operation`, `tableOperation`,
    /// `deadline`, `change`, `read`, `signal` or `namespaceOperation`.
    pub fn kind(&self) -> &'static str {
        match self {
            Action::Define => "define",
            Action::Publish { .. } => "publish",
            Action::Create { .. } => "create",
            Action::Update { .. } => "update",
            Action::Delete { .. } => "delete",
            Action::Restore { .. } => "restore",
            Action::Operation { .. } => "operation",
            Action::TableOperation { .. } => "tableOperation",
            Action::Deadline { .. } => "deadline",
            Action::Change { .. } => "change",
            Action::Read { .. } => "read",
            Action::Signal { .. } => "signal",
            Action::NamespaceOperation { .. } => "namespaceOperation",
        }
    }

    /// The row the command runs on: a create's id, or the key the others
    /// name; `None` for a create without one, for an operation of the table
    /// or of the namespace as a whole and for the define and publish checks.
    pub fn key(&self) -> Option<&str> {
        match self {
            Action::Define
            | Action::Publish { .. }
            | Action::TableOperation { .. }
            | Action::NamespaceOperation { .. } => None,
            Action::Create { id, .. } => id.as_deref(),
            Action::Update { key, .. }
            | Action::Delete { key }
            | Action::Restore { key, .. }
            | Action::Operation { key, .. }
            | Action::Deadline { key, .. }
            | Action::Change { key, .. }
            | Action::Signal { key, .. }
            | Action::Read { key } => Some(key),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn a_command_reads_from_json() {
        let command: Command = serde_json::from_value(json!({
            "caller": {"subject": "alice", "permissions": ["orders.ship"]},
            "now": 1000,
            "action": {"kind": "operation", "key": "o1", "useId": "Workflow", "operation": "transition", "params": {"to": "open"}}
        }))
        .unwrap();
        assert_eq!(command.caller, Caller::new("alice", ["orders.ship"]));
        assert_eq!(command.action.name(), "transition");
        assert_eq!(command.action.key(), Some("o1"));
        assert_eq!(command.request, "");
        assert!(command.preconditions.is_empty());
        let written = serde_json::to_value(command.clone().with_request("r1")).unwrap();
        assert_eq!(written["request"], json!("r1"));
        // A command with no preconditions writes none.
        assert!(written.get("preconditions").is_none());
        let fenced = command.with_preconditions(
            json!({"Lease": {"token": 3}})
                .as_object()
                .cloned()
                .unwrap_or_default(),
        );
        let written = serde_json::to_value(&fenced).unwrap();
        assert_eq!(written["preconditions"], json!({"Lease": {"token": 3}}));
        let read: Command = serde_json::from_value(written).unwrap();
        assert_eq!(read, fenced);
        assert_eq!(fenced.action.kind(), "operation");
        let due: Action = serde_json::from_value(json!({"kind": "deadline", "key": "o1", "useId": "Timers", "name": "expire", "at": 5000})).unwrap();
        assert_eq!(due.name(), "expire");

        let change: Action = serde_json::from_value(json!({"kind": "change", "key": "t1", "change": {
            "write": "update", "at": 1001000,
            "before": {"own": {"title": "t1", "projectId": "p1"}, "owned": {"Workflow": {"status": "todo", "enteredAt": 1000000}}},
            "after":  {"own": {"title": "t1", "projectId": "p1"}, "owned": {"Workflow": {"status": "doing", "enteredAt": 1001000}}}}}))
        .unwrap();
        assert_eq!(change.name(), "change");
        assert_eq!(change.key(), Some("t1"));
        let Action::Change {
            change: written, ..
        } = &change
        else {
            panic!("a change");
        };
        assert_eq!(written.write, crate::changes::WriteKind::Update);
        assert_eq!(
            serde_json::to_value(&change).unwrap()["change"]["after"]["owned"],
            json!({"Workflow": {"status": "doing", "enteredAt": 1001000}})
        );

        let create: Action =
            serde_json::from_value(json!({"kind": "create", "own": {"title": "Desk"}})).unwrap();
        assert_eq!(create.key(), None);
        assert_eq!(create.name(), "create");
        assert_eq!(
            serde_json::to_value(Action::Publish { from: None }).unwrap(),
            json!({"kind": "publish", "from": null})
        );
    }

    /// A read names its row and writes as its kind (D104's step 4).
    #[test]
    fn a_read_reads_from_json_and_names_its_row() {
        let written = json!({"kind": "read", "key": "p1"});
        let action: Action = serde_json::from_value(written.clone()).unwrap();
        assert_eq!(action, Action::Read { key: "p1".into() });
        assert_eq!(action.key(), Some("p1"));
        assert_eq!(action.kind(), "read");
        assert_eq!(action.name(), "read");
        assert_eq!(serde_json::to_value(&action).unwrap(), written);
    }

    /// An operation of the table as a whole names no row (D104).
    #[test]
    fn a_table_operation_reads_from_json_and_names_no_row() {
        let written =
            json!({"kind": "tableOperation", "useId": "Pool", "operation": "pick", "params": {}});
        let action: Action = serde_json::from_value(written.clone()).unwrap();
        assert_eq!(
            action,
            Action::TableOperation {
                use_id: "Pool".into(),
                operation: "pick".into(),
                params: json!({}),
            }
        );
        assert_eq!(action.key(), None);
        assert_eq!(action.kind(), "tableOperation");
        assert_eq!(action.name(), "pick");
        assert_eq!(serde_json::to_value(&action).unwrap(), written);
        // Its parameters are {} when it gives none.
        let bare: Action = serde_json::from_value(
            json!({"kind": "tableOperation", "useId": "Lease", "operation": "expireHolder"}),
        )
        .unwrap();
        assert_eq!(serde_json::to_value(&bare).unwrap()["params"], json!({}));
    }

    #[test]
    fn an_update_serializes_and_deserializes_list_ops() {
        let plain: Action = serde_json::from_value(json!({
            "kind": "update",
            "key": "o1",
            "patch": {"title": "Desk"}
        }))
        .unwrap();
        let written = serde_json::to_value(&plain).unwrap();
        assert_eq!(
            written,
            json!({"kind": "update", "key": "o1", "patch": {"title": "Desk"}})
        );
        assert!(written.get("listOps").is_none());

        let with_ops: Action = serde_json::from_value(json!({
            "kind": "update",
            "key": "o1",
            "patch": {},
            "listOps": {
                "tags": {"add": ["a", "b"], "remove": ["c"], "max": 5},
                "watchers": {"remove": ["u1"], "max": 0}
            }
        }))
        .unwrap();
        assert_eq!(
            with_ops,
            Action::Update {
                key: "o1".into(),
                patch: Map::new(),
                list_ops: BTreeMap::from([
                    (
                        "tags".into(),
                        ListOp {
                            add: vec!["a".into(), "b".into()],
                            remove: vec!["c".into()],
                            max: Some(5),
                        }
                    ),
                    (
                        "watchers".into(),
                        ListOp {
                            add: Vec::new(),
                            remove: vec!["u1".into()],
                            max: Some(0),
                        }
                    ),
                ]),
            }
        );
        let written = serde_json::to_value(&with_ops).unwrap();
        assert_eq!(
            written,
            json!({
                "kind": "update",
                "key": "o1",
                "patch": {},
                "listOps": {
                    "tags": {"add": ["a", "b"], "remove": ["c"], "max": 5},
                    "watchers": {"remove": ["u1"], "max": 0}
                }
            })
        );
    }
}
