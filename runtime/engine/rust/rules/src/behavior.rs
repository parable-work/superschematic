//! What a behavior is to the core (D103): a Rust type that implements
//! [`Behavior`]. It declares its owned fields, its sub-tables, its
//! operations and the veto codes it refuses with ([`Declaration`]); it
//! parses the config a type gives it into a typed value; and it implements
//! the hooks it needs, each optional with a default that means something of
//! its own (no `config_change` allows only an identical config).
//!
//! A hook does no I/O. It reads through its context, which answers from
//! the state the host gave the run or interrupts the run with the read it
//! needs ([`Stop::Read`]); it writes through its context into the run's
//! change set; and it returns a [`Hook`] result, whose error is a
//! [`Stop`]: a read or a lock the run needs, or a refusal. A hook passes on
//! every `Stop` it does not make itself, with `?`.
//!
//! A behavior changes another behavior's state only through that
//! behavior's operations ([`crate::Cx::call`] on the same row,
//! [`crate::Cx::call_on`] on another), which run the guards and the handler
//! of the operation and merge its effects into the same change set (D16,
//! D103).
//!
//! The enums a hook is handed ([`GuardRequest`], [`Change`],
//! [`ValidationRequest`]) are open: a hook matches the cases it handles and
//! lets the rest through with a fallback arm.
//!
//! A behavior may declare contracts it implements or asks of other uses
//! ([`Declaration::contracts`], [`Declaration::asks`], D104): a question one
//! behavior answers about a row for another, which the core resolves by the
//! declarations of a type's uses, never by a behavior's name, and asks
//! through [`Behavior::answer`] ([`crate::View::ask`]).

use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};

use crate::changes::{RowChange, RowImage};
use crate::context::{ConfigCx, Cx, View};
use crate::core::Core;
use crate::reads::{LockKey, ReadRequest, Row, SubRow};
use crate::refusal::{Refusal, SchemaIssue, ValidationIssue, Veto};
use crate::spec::{Anchor, FieldSpec, RelationSpec, TypeSpec, UseSpec};

/// What a hook returns: its value, or why the run stops here.
pub type Hook<T> = Result<T, Stop>;

/// Why a run stops before its outcome: a read or a lock the host has not
/// answered, which the core returns as the run's step and resumes from by
/// running again, or a refusal, which is the run's outcome.
#[derive(Clone, Debug, PartialEq)]
pub enum Stop {
    /// Reads the answers lack.
    Read(Vec<ReadRequest>),
    /// Locks the host does not hold yet.
    Lock(Vec<LockKey>),
    /// The command is refused.
    Refuse(Box<Refusal>),
}

impl Stop {
    /// The refusal, when the run is refused.
    pub fn refusal(&self) -> Option<&Refusal> {
        match self {
            Stop::Refuse(refusal) => Some(refusal),
            _ => None,
        }
    }

    /// Whether the run is refused, rather than waiting on the host. A
    /// behavior that goes on past a call's error does so for a refusal, or
    /// for a wait ([`Stop::is_waiting`]) when it calls on many rows.
    pub fn is_refusal(&self) -> bool {
        matches!(self, Stop::Refuse(_))
    }

    /// Whether the run waits on the host: a read or a lock it has not
    /// answered. A call that stopped so is undone, and the run asks the host
    /// for every read and lock its hooks asked for, whatever they return, so
    /// a behavior that calls on many rows (Lease's `expireHolder`, Presence's
    /// `releaseLeases`) goes on to the next row past one that waits and
    /// returns the wait at the end: one round of the host loop then answers
    /// every row's next read, not one row's, and the rows a command reaches
    /// cost rounds by how deep each one's reads go, not by how many there are
    /// (D104). A refusal after a wait may come of what the run has not read
    /// yet, so such a behavior returns the wait over it.
    pub fn is_waiting(&self) -> bool {
        matches!(self, Stop::Read(_) | Stop::Lock(_))
    }
}

impl From<Refusal> for Stop {
    fn from(refusal: Refusal) -> Self {
        Stop::Refuse(Box::new(refusal))
    }
}

/// What a behavior declares: its name, the fields it owns on a row and the
/// one that holds a field anchor's value, the ones it computes at a read,
/// its sub-tables, whether it arms deadlines and whether it hears its row's
/// writes, its operations (of a row, and of the table as a whole), the
/// contracts it implements and asks, the veto codes it refuses with, whether
/// a create gives it parameters, and whether a caller presents it a
/// precondition. The core holds a behavior's writes to it: a
/// field or a sub-table it does not declare is a defect, and so are a value
/// a sub-table it declares with fields does not hold, a deadline armed or
/// cleared by a behavior that declares none, and a veto code it does not
/// list. Names are logical; the host's layout maps them to columns and
/// tables. It may gain members, so a behavior builds it with
/// [`Declaration::new`] and the builder methods.
///
/// The layout every host and generator derives from it, with no code of a
/// behavior's own (D103): on a field anchor `f`, the value field maps to
/// `f` in snake case and every other owned field to `<f in snake
/// case>_<field in snake case>` (Workflow on `status`: `status`,
/// `status_entered_at`; on `paymentStatus`: `payment_status`,
/// `payment_status_entered_at`), snake case as the README defines it; on
/// a type anchor, every owned field maps to `<storage key>_<field in snake
/// case>`, the storage key being the behavior's name lowercased with each
/// run of other characters one `_` (Workflow: `workflow_status`,
/// `workflow_entered_at`), so an own field of the same name sits beside it.
/// A sub-table maps to a table of its own with a foreign key to the row,
/// its key and each declared field a column, a behavior that arms
/// deadlines gives the row's table a deadline queue, and one that hears
/// changes gives it a change queue its trigger writes (the README's
/// layout).
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
#[non_exhaustive]
pub struct Declaration {
    pub name: String,
    #[serde(default)]
    pub fields: Vec<String>,
    /// The owned field that holds the value a field anchor's field is
    /// (Workflow's `status`): one of `fields`. A behavior that declares
    /// none cannot be anchored on a field.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub value: Option<String>,
    /// Whether a create gives the value field (D147's first primitive): on
    /// a field anchor, a create's own member of the anchor's name is no
    /// own field but the value the core hands the use, setting its value
    /// field before validation, so its hooks read it as their own
    /// ([`crate::View::get`]), as Aliased's name is. An update still names
    /// it as no own field: only the behavior's operations change it. A
    /// declaration file says so on its value field (`"fromCreate": true`).
    #[serde(default, skip_serializing_if = "is_false")]
    pub value_from_create: bool,
    /// The sub-tables it keeps per row, each a child table of the row its
    /// uses run on, deleted with it, which only its operations write.
    #[serde(default)]
    pub tables: Vec<TableDecl>,
    /// Whether it arms deadlines ([`crate::Cx::arm`]): a table that
    /// composes it gets a deadline queue, which a worker of the API runs
    /// (D103). One that declares none arms and clears none.
    #[serde(default)]
    pub arms_deadlines: bool,
    /// Whether it hears its row's writes, whoever makes them
    /// ([`Behavior::heard`]): a table that composes it gets a change queue
    /// its trigger writes, which a worker of the API runs (D103).
    #[serde(default, skip_serializing_if = "is_false")]
    pub hears_changes: bool,
    /// The names of the deadlines it arms that purge a deleted row (#1360).
    /// Only these may be armed on a row a command deletes, and a host keeps
    /// their arming on the row a soft delete stamps. When one falls due the
    /// core runs no handler of its own ([`Behavior::deadline`]): it reads the
    /// soft-deleted row, asks the row's uses what a purge takes along
    /// ([`Behavior::along`]) and deletes them all for good, or writes nothing
    /// when the row is no longer soft-deleted. A restore clears them.
    /// Absent in JSON when none.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub purges: Vec<String>,
    /// The fields among `fields` it computes at a read and no column holds
    /// (Timers' `deadlines`), which a write of the row does not carry.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub computed: Vec<String>,
    #[serde(default)]
    pub operations: Vec<OperationDecl>,
    /// The kinds of the events it emits about a row ([`crate::Cx::emit`],
    /// D104), as a declaration file's `events` lists them: a table that
    /// composes it gets an event queue, which a worker of the API hands to
    /// the project's handler. One that declares none emits none.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub events: Vec<String>,
    /// The contracts it implements (D103's interfaces, D104): what
    /// [`crate::View::ask`] resolves a type's implementers by, and what
    /// [`Behavior::answer`] answers.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub contracts: Vec<String>,
    /// The contracts it asks of other uses ([`crate::View::ask`]); asking
    /// one it does not list is a defect, as an undeclared event kind is.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub asks: Vec<String>,
    #[serde(default)]
    pub vetoes: Vec<String>,
    /// Whether a create gives the behavior parameters, as a declaration
    /// with a createParamsSchema does. A create that gives an entry to a
    /// use whose behavior takes none is refused, `{}` included.
    #[serde(default)]
    pub create_params: bool,
    /// Whether a caller presents the behavior a precondition (D16, D104), as
    /// a declaration with a preconditionSchema says: an update's, a delete's
    /// or an operation's entry of the command's preconditions by the use's
    /// id, which [`Behavior::check_precondition`] holds to its shape and the
    /// use's guard reads ([`crate::View::precondition`]). An entry for a use
    /// whose behavior takes none is refused.
    #[serde(default, skip_serializing_if = "is_false")]
    pub preconditions: bool,
    /// The signals it declares (D77's primitive 2): messages about one row
    /// that the host delivers to the event streams open on it once the
    /// command commits and keeps nowhere. A caller sends one whose access
    /// is `read` or `write` ([`crate::Action::Signal`]); its operations send
    /// any ([`crate::Cx::signal`]). Sending one it does not declare is a
    /// defect, as an undeclared event kind is.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub signals: Vec<SignalDecl>,
    /// Companion behaviors a type composing this behavior must also compose
    /// (D103). Enforced when the core binds a type's uses.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub requires: Vec<String>,
}

/// One declared signal (D77's primitive 2): its name and who sends it.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SignalDecl {
    pub name: String,
    pub access: SignalAccess,
}

/// Who sends a signal: a caller who may read the row (`read`), one who may
/// write it (`write`), or only the behavior's own operations (`operation`),
/// as a streamed reply's `draft` is, whose offsets only its append knows.
/// The access policy is the host's: the core holds a caller's send of an
/// `operation` signal refused, and the host asks the policy `read` or
/// `write` with the operation `signal:<name>`.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum SignalAccess {
    Read,
    Write,
    Operation,
}

impl SignalAccess {
    /// The access as a declaration file names it: `read`, `write` or
    /// `operation`; `None` for any other.
    pub fn parse(text: &str) -> Option<SignalAccess> {
        match text {
            "read" => Some(SignalAccess::Read),
            "write" => Some(SignalAccess::Write),
            "operation" => Some(SignalAccess::Operation),
            _ => None,
        }
    }

    /// The access as a declaration file names it.
    pub fn as_str(self) -> &'static str {
        match self {
            SignalAccess::Read => "read",
            SignalAccess::Write => "write",
            SignalAccess::Operation => "operation",
        }
    }
}

fn is_false(flag: &bool) -> bool {
    !*flag
}

/// One declared sub-table: its name, the field whose value keys a row
/// within its row (the key a sub-row write names), and its fields, the key
/// among them. A table declared with no fields is not checked: the core
/// takes any value of a row of it.
///
/// A table may be shared (a declaration file's `"scope": "schema"`, D103's
/// step 4): kept for the table as a whole rather than per row, one row per
/// key across every row of the type, each with a version its writes are
/// held to, as a row's are. What a rule across rows keeps that outlives any
/// one row reads it (Numbering's counts, which a delete leaves where they
/// were). A shared table's rows are read by key ([`crate::View::shared_row`])
/// and written by [`crate::Cx::insert_shared`] and
/// [`crate::Cx::update_shared`], never by a sub-row write.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TableDecl {
    pub name: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub key: Option<String>,
    #[serde(default)]
    pub fields: Vec<String>,
    /// Whether the table is kept for the table as a whole, its rows shared
    /// by every row of the type, rather than per row.
    #[serde(default, skip_serializing_if = "is_false")]
    pub shared: bool,
}

impl TableDecl {
    /// A table with its key field and its fields, the key among them (a
    /// key the fields leave out is added first).
    pub fn new<F: Into<String>>(
        name: impl Into<String>,
        key: impl Into<String>,
        fields: impl IntoIterator<Item = F>,
    ) -> Self {
        let key = key.into();
        let mut fields: Vec<String> = fields.into_iter().map(Into::into).collect();
        if !fields.contains(&key) {
            fields.insert(0, key.clone());
        }
        TableDecl {
            name: name.into(),
            key: Some(key),
            fields,
            shared: false,
        }
    }

    /// The table kept for the table as a whole, its rows shared by every row
    /// of the type.
    pub fn shared(mut self) -> Self {
        self.shared = true;
        self
    }

    /// Whether the core checks the values a write of a row of it names:
    /// it declares fields.
    pub fn is_checked(&self) -> bool {
        !self.fields.is_empty()
    }

    /// The fields a write of a row of it may set: every field but the key.
    pub fn values(&self) -> Vec<String> {
        self.fields
            .iter()
            .filter(|field| Some(field.as_str()) != self.key.as_deref())
            .cloned()
            .collect()
    }
}

/// One declared operation: its name, whether it writes, whether it runs on
/// the table as a whole (D104), a declaration's scope `schema`, and whether
/// it writes beside its row (D77's primitive 1, D103's step 4). A writing
/// operation of a row moves the row's version; one that does not writes
/// nothing. One of the table writes rows only through the operations of
/// their uses and the creates it makes.
///
/// A writing operation beside its row (a declaration's `"beside": true`)
/// writes only its use's sub-tables and shared tables, and may emit its
/// use's events about its row (#713): the row's version,
/// its own fields and its owned fields stay as they are, no other use's
/// guard is asked, no after-change hook runs, and no precondition but its
/// own use's is taken, since only its use's guard reads one. What it keeps
/// beside the row is not the row: a conversation's messages are no edit of
/// the ticket they are on, so a busy thread moves no ETag of it and a lease
/// another principal holds on it stops no reply (Comments). A behavior
/// whose writes beside a row must hold to each other fences them itself,
/// as Comments does through a shared row of its own.
///
/// One whose declaration also says `"creates": true` ([`OperationDecl::creates`],
/// #1360) makes rows through [`crate::Cx::create_row`] and may go on to call
/// the operations of the rows it made. Each is created as a caller's create
/// is: every guard of its type is asked, and its hooks write what they write
/// for any create. Every other row the operation itself only reads.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct OperationDecl {
    pub name: String,
    pub writes: bool,
    /// True for an operation of the table as a whole, which
    /// [`crate::Action::TableOperation`] runs; false for one of a row.
    #[serde(default, skip_serializing_if = "is_false")]
    pub table: bool,
    /// True for a writing operation of a row that writes beside it: its
    /// use's sub-tables and shared tables alone.
    #[serde(default, skip_serializing_if = "is_false")]
    pub beside: bool,
    /// True for a writing operation beside its row that makes new rows
    /// (#1360), as Tree's copy does: it only reads its own row, and writes
    /// that row's state no more than any other operation beside it.
    #[serde(default, skip_serializing_if = "is_false")]
    pub creates: bool,
    /// True for an operation of the namespace as a whole (a declaration's
    /// scope `namespace`, D77's primitive 3), which
    /// [`crate::Action::NamespaceOperation`] runs: on no type, over every
    /// type that composes its behavior and that the caller may read, which
    /// the host answers ([`crate::ReadRequest::Composing`]), keyed by the
    /// caller. One that writes writes its behavior's sub-tables and shared
    /// tables of those types' rows alone.
    #[serde(default, skip_serializing_if = "is_false")]
    pub namespace: bool,
    /// A merge that can keep its edit in a draft when the database refuses
    /// the commit. The behavior supplies this capability at registration.
    /// Hosts retry with [`crate::DEFER_COMMIT_REASON`] once. The public
    /// operation schema does not expose the host-only parameter.
    #[serde(skip)]
    pub defers_commit: bool,
}

impl Declaration {
    /// A declaration with a name and nothing else yet.
    pub fn new(name: impl Into<String>) -> Self {
        Declaration {
            name: name.into(),
            ..Declaration::default()
        }
    }

    /// The declaration with an owned field.
    pub fn field(mut self, name: impl Into<String>) -> Self {
        self.fields.push(name.into());
        self
    }

    /// The declaration with the owned field that holds a field anchor's
    /// value, which it declares as a field too.
    pub fn value(mut self, name: impl Into<String>) -> Self {
        let name = name.into();
        if !self.has_field(&name) {
            self.fields.push(name.clone());
        }
        self.value = Some(name);
        self
    }

    /// The declaration whose value field a create gives (D147): a field
    /// anchor's own member of a create is the use's value, which the core
    /// sets before the create's hooks run.
    pub fn value_from_create(mut self) -> Self {
        self.value_from_create = true;
        self
    }

    /// The declaration with a sub-table that declares no key and no
    /// fields, whose writes the core does not check.
    pub fn table(mut self, name: impl Into<String>) -> Self {
        self.tables.push(TableDecl {
            name: name.into(),
            ..TableDecl::default()
        });
        self
    }

    /// The declaration with a sub-table of its key and fields.
    pub fn sub_table(mut self, table: TableDecl) -> Self {
        self.tables.push(table);
        self
    }

    /// The declaration of a behavior that arms deadlines.
    pub fn arms_deadlines(mut self) -> Self {
        self.arms_deadlines = true;
        self
    }

    /// The declaration with a deadline that purges a deleted row (#1360),
    /// which makes it one that arms deadlines.
    pub fn purges(mut self, name: impl Into<String>) -> Self {
        self.arms_deadlines = true;
        self.purges.push(name.into());
        self
    }

    /// Whether a deadline of its name purges a deleted row (#1360).
    pub fn is_purge(&self, name: &str) -> bool {
        self.purges.iter().any(|purge| purge == name)
    }

    /// The declaration of a behavior that hears its row's writes.
    pub fn hears_changes(mut self) -> Self {
        self.hears_changes = true;
        self
    }

    /// The declaration with a field it computes at a read, which it
    /// declares as a field too.
    pub fn computed(mut self, name: impl Into<String>) -> Self {
        let name = name.into();
        if !self.has_field(&name) {
            self.fields.push(name.clone());
        }
        if !self.computed.contains(&name) {
            self.computed.push(name);
        }
        self
    }

    /// Whether it computes a field at a read.
    pub fn is_computed(&self, name: &str) -> bool {
        self.computed.iter().any(|field| field == name)
    }

    /// The declaration with an operation of a row.
    pub fn operation(mut self, name: impl Into<String>, writes: bool) -> Self {
        self.operations.push(OperationDecl {
            name: name.into(),
            writes,
            table: false,
            beside: false,
            creates: false,
            namespace: false,
            defers_commit: false,
        });
        self
    }

    /// The declaration with a writing operation of a row that writes beside
    /// it ([`OperationDecl::beside`]).
    pub fn beside_operation(mut self, name: impl Into<String>) -> Self {
        self.operations.push(OperationDecl {
            name: name.into(),
            writes: true,
            table: false,
            beside: true,
            creates: false,
            namespace: false,
            defers_commit: false,
        });
        self
    }

    /// The declaration with an operation beside its row that makes new rows
    /// ([`OperationDecl::creates`], #1360).
    pub fn creating_operation(mut self, name: impl Into<String>) -> Self {
        self.operations.push(OperationDecl {
            name: name.into(),
            writes: true,
            table: false,
            beside: true,
            creates: true,
            namespace: false,
            defers_commit: false,
        });
        self
    }

    /// The declaration with an operation of the namespace as a whole
    /// ([`OperationDecl::namespace`], D77's primitive 3).
    pub fn namespace_operation(mut self, name: impl Into<String>, writes: bool) -> Self {
        self.operations.push(OperationDecl {
            name: name.into(),
            writes,
            table: false,
            beside: false,
            creates: false,
            namespace: true,
            defers_commit: false,
        });
        self
    }

    /// The declaration with a signal (D77's primitive 2), kept once by its
    /// name.
    pub fn signal(mut self, name: impl Into<String>, access: SignalAccess) -> Self {
        let name = name.into();
        if self.find_signal(&name).is_none() {
            self.signals.push(SignalDecl { name, access });
        }
        self
    }

    /// The signal of a name.
    pub fn find_signal(&self, name: &str) -> Option<&SignalDecl> {
        self.signals.iter().find(|signal| signal.name == name)
    }

    /// Whether every write it makes of a row is beside the row (D77's
    /// primitive 1): it owns no field a column of the row holds (each it
    /// declares it computes at a read), and it declares a writing operation
    /// of a row, each beside it. A deadline of its use then fires beside the
    /// row too, as Comments' idle drafts are interrupted: it moves no
    /// version of the row and runs no after-change hook, and its writes are
    /// held as a beside operation's are.
    pub fn writes_beside_only(&self) -> bool {
        let mut writing = self
            .operations
            .iter()
            .filter(|operation| operation.writes && !operation.table && !operation.namespace)
            .peekable();
        writing.peek().is_some()
            && writing.all(|operation| operation.beside)
            && self.fields.iter().all(|field| self.is_computed(field))
    }

    /// The declaration with an operation of the table as a whole (D104).
    pub fn table_operation(mut self, name: impl Into<String>, writes: bool) -> Self {
        self.operations.push(OperationDecl {
            name: name.into(),
            writes,
            table: true,
            beside: false,
            creates: false,
            namespace: false,
            defers_commit: false,
        });
        self
    }

    /// The declaration with a contract it implements, kept once (D104).
    pub fn contract(mut self, name: impl Into<String>) -> Self {
        let name = name.into();
        if !self.implements(&name) {
            self.contracts.push(name);
        }
        self
    }

    /// The declaration with a contract it asks of other uses, kept once.
    pub fn asking(mut self, name: impl Into<String>) -> Self {
        let name = name.into();
        if !self.asks_contract(&name) {
            self.asks.push(name);
        }
        self
    }

    /// Whether it implements a contract.
    pub fn implements(&self, contract: &str) -> bool {
        self.contracts.iter().any(|known| known == contract)
    }

    /// Whether it asks a contract of other uses.
    pub fn asks_contract(&self, contract: &str) -> bool {
        self.asks.iter().any(|known| known == contract)
    }

    /// The declaration with the kind of an event it emits, kept once.
    pub fn event(mut self, kind: impl Into<String>) -> Self {
        let kind = kind.into();
        if !self.has_event(&kind) {
            self.events.push(kind);
        }
        self
    }

    /// Whether it declares an event of a kind.
    pub fn has_event(&self, kind: &str) -> bool {
        self.events.iter().any(|known| known == kind)
    }

    /// The declaration with a veto code.
    pub fn veto(mut self, code: impl Into<String>) -> Self {
        self.vetoes.push(code.into());
        self
    }

    /// The declaration of a behavior a create gives parameters.
    pub fn create_params(mut self) -> Self {
        self.create_params = true;
        self
    }

    /// The declaration of a behavior a caller presents a precondition.
    pub fn preconditions(mut self) -> Self {
        self.preconditions = true;
        self
    }

    /// The declaration with a required companion behavior, kept once (D103).
    pub fn require(mut self, behavior: impl Into<String>) -> Self {
        let behavior = behavior.into();
        if !self.requires.contains(&behavior) {
            self.requires.push(behavior);
        }
        self
    }

    /// The operation of a row with a name; an operation of the table as a
    /// whole is not one.
    pub fn find_operation(&self, name: &str) -> Option<&OperationDecl> {
        self.operations
            .iter()
            .find(|operation| !operation.table && !operation.namespace && operation.name == name)
    }

    /// The operation of the namespace as a whole with a name (D77's
    /// primitive 3).
    pub fn find_namespace_operation(&self, name: &str) -> Option<&OperationDecl> {
        self.operations
            .iter()
            .find(|operation| operation.namespace && operation.name == name)
    }

    /// The operation of the table as a whole with a name (D104).
    pub fn find_table_operation(&self, name: &str) -> Option<&OperationDecl> {
        self.operations
            .iter()
            .find(|operation| operation.table && operation.name == name)
    }

    /// The names of its operations of a row, or of the table as a whole, in
    /// order; an operation of the namespace is neither.
    pub fn operation_names(&self, table: bool) -> Vec<String> {
        self.operations
            .iter()
            .filter(|operation| operation.table == table && !operation.namespace)
            .map(|operation| operation.name.clone())
            .collect()
    }

    pub fn has_field(&self, name: &str) -> bool {
        self.fields.iter().any(|field| field == name)
    }

    pub fn has_table(&self, name: &str) -> bool {
        self.find_table(name).is_some()
    }

    /// The sub-table with a name.
    pub fn find_table(&self, name: &str) -> Option<&TableDecl> {
        self.tables.iter().find(|table| table.name == name)
    }

    /// The names of its sub-tables, in order.
    pub fn table_names(&self) -> Vec<String> {
        self.tables.iter().map(|table| table.name.clone()).collect()
    }
}

/// Why a behavior refuses a use's config: its shape, or a rule of its own.
/// The core runs no JSON Schema, so a behavior holds a config to its
/// config schema in its own code and reports what breaks it as
/// [`ConfigError::Schema`], in the schema validator's words; a config of
/// the right shape that breaks a rule of the behavior's is a
/// [`ConfigError::Rule`].
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum ConfigError {
    /// What the config breaks of its schema, each issue at a JSON pointer
    /// into the config (`/states`, `""` the config itself) in the
    /// validator's words (`must NOT have fewer than 1 items`). A use that
    /// gives no config is checked as `{}`, and a shape refused there means
    /// the behavior needs a config: the core refuses the use for the
    /// config it lacks.
    Schema(Vec<SchemaIssue>),
    /// The rule the config breaks, which the core prefixes with the type
    /// (and field) and the behavior (`the initial state "lost" is not one
    /// of its states`).
    Rule(String),
}

impl From<String> for ConfigError {
    fn from(reason: String) -> Self {
        ConfigError::Rule(reason)
    }
}

impl From<&str> for ConfigError {
    fn from(reason: &str) -> Self {
        ConfigError::Rule(reason.to_owned())
    }
}

impl std::fmt::Display for ConfigError {
    /// A rule's reason, or the schema issues as `<pointer>: <message>`, a
    /// pointer left out where it is empty, joined with `; `.
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            ConfigError::Rule(reason) => f.write_str(reason),
            ConfigError::Schema(issues) => {
                let listed: Vec<String> = issues
                    .iter()
                    .map(|issue| {
                        if issue.path.is_empty() {
                            issue.message.clone()
                        } else {
                            format!("{}: {}", issue.path, issue.message)
                        }
                    })
                    .collect();
                f.write_str(&listed.join("; "))
            }
        }
    }
}

impl std::error::Error for ConfigError {}

/// The type a config is parsed on: the use's own entry and the type's other
/// uses, so a config that names another use (`status: 'fulfilment'`) can be
/// checked against the list, and the declarations of the behaviors the core
/// runs, so one that names another use's field can be checked against what
/// that behavior declares.
#[derive(Clone, Copy, Debug)]
pub struct ConfigTarget<'a> {
    pub(crate) spec: &'a TypeSpec,
    pub(crate) index: usize,
    pub(crate) core: Option<&'a Core>,
}

impl<'a> ConfigTarget<'a> {
    /// The target of the use at a position of a type's list, with no
    /// declarations: a host's, which runs no core.
    pub fn new(spec: &'a TypeSpec, index: usize) -> Self {
        ConfigTarget {
            spec,
            index,
            core: None,
        }
    }

    // of_core is the target the core parses a use on, which knows the
    // behaviors it runs.
    pub(crate) fn of_core(core: &'a Core, spec: &'a TypeSpec, index: usize) -> Self {
        ConfigTarget {
            spec,
            index,
            core: Some(core),
        }
    }

    /// A behavior's declaration, by its name, when the core runs it: what a
    /// config that names another use's field reads. `None` for a target a
    /// host made ([`ConfigTarget::new`]).
    pub fn declaration(&self, behavior: &str) -> Option<&'a Declaration> {
        self.core.and_then(|core| core.declaration(behavior))
    }

    pub fn type_name(&self) -> &'a str {
        &self.spec.name
    }

    /// The use the config is parsed for.
    pub fn entry(&self) -> Option<&'a UseSpec> {
        self.spec.uses.get(self.index)
    }

    pub fn use_id(&self) -> &'a str {
        self.entry().map_or("", UseSpec::id)
    }

    pub fn anchor(&self) -> Option<&'a Anchor> {
        self.entry().map(|entry| &entry.anchor)
    }

    /// The field a field anchor names.
    pub fn field(&self) -> Option<&'a str> {
        self.entry().and_then(UseSpec::field)
    }

    /// The use's position in the type's list.
    pub fn index(&self) -> usize {
        self.index
    }

    /// Every use of the type, in list order.
    pub fn uses(&self) -> &'a [UseSpec] {
        &self.spec.uses
    }

    /// The type's own fields, as its spec gives them: what a config that
    /// names a field is held to. Empty for a host that gives none.
    pub fn fields(&self) -> &'a [FieldSpec] {
        &self.spec.fields
    }

    /// The names of the type's to-one relations in declaration order,
    /// or `none` for a type without any.
    pub fn relation_names(&self) -> String {
        let names: Vec<_> = self
            .fields()
            .iter()
            .filter_map(|field| {
                field
                    .relation
                    .as_ref()
                    .map(|relation| relation.name.as_str())
            })
            .collect();
        if names.is_empty() {
            "none".to_owned()
        } else {
            names.join(", ")
        }
    }

    /// Resolves a path segment by relation name and lists the available
    /// relations on a miss. The caller supplies the config path or rule.
    pub fn to_one(&self, name: &str) -> Result<(&'a FieldSpec, &'a RelationSpec), String> {
        self.spec.to_one(name).ok_or_else(|| {
            format!(
                "{name} is not a to-one relation of {} (its relations: {})",
                self.type_name(),
                self.relation_names(),
            )
        })
    }

    /// As [Self::to_one], with the wording used by a config's link.
    pub fn to_one_link(&self, name: &str) -> Result<(&'a FieldSpec, &'a RelationSpec), String> {
        self.spec.to_one(name).ok_or_else(|| {
            let listed = if self.fields().iter().any(|field| field.relation.is_some()) {
                format!("its to-one relations: {}", self.relation_names())
            } else {
                "it has none".to_owned()
            };
            format!(
                "{name} is not a to-one relation of {} ({listed})",
                self.type_name()
            )
        })
    }
}

/// A call of an operation on a row, as [`GuardRequest::call`] gives it: the
/// operation and who called it, as its own guards are told them.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[non_exhaustive]
pub struct OperationCall<'a> {
    /// The use whose operation it is.
    pub use_id: &'a str,
    /// That use's behavior.
    pub behavior: &'a str,
    pub operation: &'a str,
    /// The use whose code made the call; `None` for a caller's.
    pub caller: Option<&'a str>,
    /// The type of the calling use's row, for a `call_on()` from another
    /// row.
    pub caller_type: Option<&'a str>,
    /// Whether a deadline's handler made the call itself.
    pub fired: bool,
    /// Whether the calling use made it as the command's caller's own
    /// request.
    pub as_caller: bool,
}

/// What a guard is asked to allow. The row before the change is the
/// view's state; for a create, the new row's own fields.
#[derive(Clone, Debug, PartialEq)]
#[non_exhaustive]
pub enum GuardRequest<'a> {
    Create {
        /// The new row's own fields.
        own: &'a Map<String, Value>,
        /// The create's parameters, by use id, as the command gives them.
        params: &'a Map<String, Value>,
    },
    Update {
        patch: &'a Map<String, Value>,
        /// The own fields after the patch.
        after: &'a Map<String, Value>,
        /// The use whose operation's handler wrote the patch through
        /// [`crate::Cx::update`]; `None` for a caller's update. What a guard
        /// that lets its own handler write a field it refuses a caller
        /// reads (Workflow's named state, #817).
        writer: Option<&'a str>,
        /// The call of the operation whose handler wrote the patch, set
        /// where `writer` is: what [`GuardRequest::call`] answers.
        call: Option<OperationCall<'a>>,
    },
    /// The delete of the command's row, or of a row it takes along
    /// ([`Behavior::along`]).
    Delete,
    /// The restore of a soft-deleted row (#1360), the command's or one it
    /// brings back with it, whose patch is empty. A purge asks no guard: the
    /// row's delete was the one to refuse.
    Restore {
        patch: &'a Map<String, Value>,
        /// The own fields after the patch.
        after: &'a Map<String, Value>,
    },
    Operation {
        /// The use whose operation it is.
        use_id: &'a str,
        /// That use's behavior.
        behavior: &'a str,
        operation: &'a str,
        params: &'a Value,
        /// Whether the operation writes, as its declaration says.
        writes: bool,
        /// The use whose code made the call, for a `call()` or a
        /// `call_on()`; `None` for a caller's.
        caller: Option<&'a str>,
        /// The type of the calling use's row, for a `call_on()` from
        /// another row; `None` for a call on the same row and for a
        /// caller's.
        caller_type: Option<&'a str>,
        /// Whether a deadline's handler made the call itself (D103, D104):
        /// the request of the worker that runs the deadline, the command's
        /// caller, as the engine's runner made one; false for a caller's
        /// request and for a call another operation's handler makes.
        fired: bool,
        /// Whether the calling use made the call as the command's caller's
        /// own request ([`crate::Cx::call_as_caller`], D104): Reconcile's
        /// moves toward an observed state, each the observer's; false for
        /// a caller's request and every other call.
        as_caller: bool,
    },
    /// An operation of the table as a whole (D104): no row, the view's own
    /// and owned fields empty. Every use's guard is asked, in list order,
    /// as for any action of the type, and none is handed a precondition.
    Table {
        /// The use whose operation it is.
        use_id: &'a str,
        /// That use's behavior.
        behavior: &'a str,
        operation: &'a str,
        params: &'a Value,
        /// Whether the operation writes, as its declaration says.
        writes: bool,
    },
}

impl<'a> GuardRequest<'a> {
    /// `create`, `update`, `delete`, `restore`, or the operation's name:
    /// what a veto refuses.
    pub fn action(&self) -> &'a str {
        match self {
            GuardRequest::Create { .. } => "create",
            GuardRequest::Update { .. } => "update",
            GuardRequest::Delete => "delete",
            GuardRequest::Restore { .. } => "restore",
            GuardRequest::Operation { operation, .. } | GuardRequest::Table { operation, .. } => {
                operation
            }
        }
    }

    /// The parameters, when this is the named operation of the named use on
    /// a row (an operation of the table as a whole is none):
    /// what a guard that checks its own operation matches on.
    pub fn operation_of(&self, use_id: &str, operation: &str) -> Option<&'a Value> {
        match self {
            GuardRequest::Operation {
                use_id: asked,
                operation: name,
                params,
                ..
            } if *asked == use_id && *name == operation => Some(params),
            _ => None,
        }
    }

    /// The call of an operation the request comes from: an operation's own,
    /// and for an update its handler makes of the row's own fields
    /// ([`crate::Cx::update`]) the call that handler runs for, so a guard
    /// that lets an operation through holds what the operation writes by
    /// the same rule (Lease's exemptions, #1260). It is that one call and
    /// none around it: what a call the handler makes in turn writes comes
    /// from that call. `None` for a caller's update, one of
    /// [`crate::Cx::update_on`], which runs as a caller's, and any other
    /// request.
    pub fn call(&self) -> Option<OperationCall<'a>> {
        match *self {
            GuardRequest::Operation {
                use_id,
                behavior,
                operation,
                caller,
                caller_type,
                fired,
                as_caller,
                ..
            } => Some(OperationCall {
                use_id,
                behavior,
                operation,
                caller,
                caller_type,
                fired,
                as_caller,
            }),
            GuardRequest::Update { call, .. } => call,
            _ => None,
        }
    }

    /// The use whose code made the request; `None` for a caller's.
    pub fn caller(&self) -> Option<&'a str> {
        match self {
            GuardRequest::Operation { caller, .. } => *caller,
            _ => None,
        }
    }
}

/// A question one behavior asks another through a contract (D103, D104):
/// the contract, its query, and the query's parameters.
#[derive(Clone, Copy, Debug, PartialEq)]
#[non_exhaustive]
pub struct ContractQuery<'a> {
    pub contract: &'a str,
    pub query: &'a str,
    pub params: &'a Value,
}

impl<'a> ContractQuery<'a> {
    pub fn new(contract: &'a str, query: &'a str, params: &'a Value) -> Self {
        ContractQuery {
            contract,
            query,
            params,
        }
    }
}

/// What changed, for an after-change hook.
#[derive(Clone, Debug, PartialEq)]
#[non_exhaustive]
pub enum Change<'a> {
    Create,
    Update {
        patch: &'a Map<String, Value>,
        /// The own fields before the update.
        before: &'a Map<String, Value>,
    },
    Delete,
    /// The restore of a soft-deleted row (#1360).
    Restore {
        /// The own fields before the restore's patch.
        before: &'a Map<String, Value>,
    },
    /// The delete for good of a soft-deleted row (#1360), whose delete was
    /// heard when it was made.
    Purge,
    /// A writing operation a caller called, or another row's use called
    /// with `call_on()`.
    Operation {
        use_id: &'a str,
        operation: &'a str,
        params: &'a Value,
        /// The own fields before the operation, when its handler or a call
        /// it made wrote them ([`crate::Cx::update`]); `None` when nothing
        /// in it did.
        before: Option<&'a Map<String, Value>>,
        /// Where each own field the operation changed came from (D73), by
        /// field: `{ behavior, confidence? }`, the behavior whose handler
        /// wrote it last and the confidence its update gave
        /// ([`crate::Cx::update_attributed`]); `None` when it changed none.
        attribution: Option<&'a Map<String, Value>>,
    },
    /// A deadline of a use that fell due.
    Deadline {
        use_id: &'a str,
        name: &'a str,
    },
    /// The run wrote the row while it heard a change ([`Behavior::heard`]).
    Heard,
}

impl Change<'_> {
    /// `create`, `update`, `delete`, `restore`, `purge`, `operation`,
    /// `deadline` or `heard`.
    pub fn kind(&self) -> &'static str {
        match self {
            Change::Create => "create",
            Change::Update { .. } => "update",
            Change::Delete => "delete",
            Change::Restore { .. } => "restore",
            Change::Purge => "purge",
            Change::Operation { .. } => "operation",
            Change::Deadline { .. } => "deadline",
            Change::Heard => "heard",
        }
    }

    /// Whether it took the row away, a delete or a purge (#1360): its hook
    /// reads the row as it was and writes nothing on it.
    pub fn removes(&self) -> bool {
        matches!(self, Change::Delete | Change::Purge)
    }
}

/// What takes rows along ([`Behavior::along`], #1360).
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
#[non_exhaustive]
pub enum AlongOf {
    /// The delete of the command's row.
    Delete,
    /// Its restore, its own fields as the caller's patch leaves them.
    Restore,
    /// Its delete for good, by a deadline that purges
    /// ([`Declaration::purges`]).
    Purge,
}

impl AlongOf {
    /// `delete`, `restore` or `purge`.
    pub fn as_str(self) -> &'static str {
        match self {
            AlongOf::Delete => "delete",
            AlongOf::Restore => "restore",
            AlongOf::Purge => "purge",
        }
    }
}

/// The rows a use has a delete, a restore or a purge of the command's row
/// take along, and what it writes with them ([`Behavior::along`], #1360).
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Along {
    /// Rows of the command's row's type, nearest first. The core writes a
    /// delete's and a purge's in the opposite order, before the command's
    /// row, so a row goes before the row it points at.
    pub rows: Vec<AlongRow>,
    /// The asking use's owned fields to write on the command's row; null
    /// clears one. A purge writes none.
    pub set: Map<String, Value>,
    /// A merge patch of the command's row's own fields, applied after the
    /// caller's and held to an update's validation. A restore's alone.
    pub patch: Map<String, Value>,
    /// Whether the command's row stays, soft-deleted as it is. A purge's
    /// alone: one that finds more rows than it takes at once purges the
    /// farthest and arms its deadline again ([`Cx::arm`]) for the rest.
    pub stays: bool,
}

/// One row a use has a delete, a restore or a purge take along ([`Along`]).
#[derive(Clone, Debug, Default, PartialEq)]
pub struct AlongRow {
    pub key: String,
    /// The row as the walk read it ([`crate::ReadRequest::Below`]), whose
    /// version its write is held to: the core reads it no second time.
    pub row: Row,
    /// The asking use's owned fields to write on it; null clears one. A
    /// purge writes none.
    pub set: Map<String, Value>,
}

impl AlongRow {
    /// A row a walk read, with nothing to write on it.
    pub fn new(key: impl Into<String>, row: Row) -> Self {
        AlongRow {
            key: key.into(),
            row,
            set: Map::new(),
        }
    }

    /// The row with an owned field of the asking use's to write.
    pub fn with(mut self, field: impl Into<String>, value: impl Into<Value>) -> Self {
        self.set.insert(field.into(), value.into());
        self
    }
}

/// A type whose rows' writes a use hears beside its own row's (D103), by a
/// to-one relation of that type to the use's type: Reactions' allTerminal
/// over Task's `project` listens to `{ type: Task, link: project }`.
#[derive(Clone, Debug, PartialEq, Eq, Hash, PartialOrd, Ord, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Listen {
    /// The type whose writes it hears (`Task`).
    #[serde(rename = "type")]
    pub type_name: String,
    /// The name of that type's relation to the use's type (`project`).
    pub link: String,
}

impl Listen {
    pub fn new(type_name: impl Into<String>, link: impl Into<String>) -> Self {
        Listen {
            type_name: type_name.into(),
            link: link.into(),
        }
    }
}

/// A write a use hears ([`Behavior::heard`]).
#[derive(Clone, Debug, PartialEq)]
#[non_exhaustive]
pub enum Heard<'a> {
    /// A write of the row the hook runs on.
    Own { change: &'a RowChange },
    /// A write of a row of `type_name` by its key, whose relation `link`
    /// holds, or held, the key of the row the hook runs on.
    Linked {
        type_name: &'a str,
        key: &'a str,
        link: &'a str,
        change: &'a RowChange,
    },
    /// A write of a row of `type_name` by its key, which concerns the row
    /// the hook runs on, as the use said ([`Behavior::concerns`]).
    Matched {
        type_name: &'a str,
        key: &'a str,
        change: &'a RowChange,
    },
}

/// A write a use is asked which of its type's rows it concerns
/// ([`Behavior::concerns`]).
#[derive(Clone, Debug, PartialEq)]
pub struct Written<'a> {
    /// The type of the row written.
    pub type_name: &'a str,
    /// The row's key.
    pub key: &'a str,
    /// What the write did, with the row before and after it.
    pub change: &'a RowChange,
    /// The row as it is now, which may be past the write; `None` for a row
    /// that is gone.
    pub now: Option<&'a RowImage>,
}

impl<'a> Written<'a> {
    /// The row before the write, after it and as it is now, each that is
    /// there.
    pub fn images(&self) -> impl Iterator<Item = &'a RowImage> {
        [
            self.change.before.as_ref(),
            self.change.after.as_ref(),
            self.now,
        ]
        .into_iter()
        .flatten()
    }
}

/// The rows of a use's type a write concerns, a page of them: at most
/// [`CONCERNED_PAGE`] keys, and the cursor the next page is asked with,
/// `None` on the last.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Concerned {
    pub keys: Vec<String>,
    pub next: Option<String>,
}

/// The most rows one change command judges among those a write concerns:
/// the rest are a next command's ([`crate::RowChange::resume`]).
pub const CONCERNED_PAGE: usize = 100;

impl<'a> Heard<'a> {
    /// The write heard.
    pub fn change(&self) -> &'a RowChange {
        match self {
            Heard::Own { change }
            | Heard::Linked { change, .. }
            | Heard::Matched { change, .. } => change,
        }
    }
}

/// What a behavior's validation is asked to judge: the own fields a write
/// would store.
#[derive(Clone, Debug, PartialEq)]
#[non_exhaustive]
pub enum ValidationRequest<'a> {
    Create {
        own: &'a Map<String, Value>,
    },
    Update {
        before: &'a Map<String, Value>,
        after: &'a Map<String, Value>,
    },
}

/// A behavior: a declaration, a config typed in Rust parsed from the JSON
/// a type gives it, and its hooks. Every hook has a default, so a behavior
/// implements the ones it needs.
pub trait Behavior: Send + Sync + 'static {
    /// What the hooks get as config: what [`Behavior::parse_config`] makes
    /// of the JSON a use gives.
    type Config: Send + Sync + 'static;

    /// The behavior's declaration. The core reads it once, when the
    /// behavior is added to it.
    fn declaration(&self) -> Declaration;

    /// Parses and checks a use's config at define and whenever the core
    /// binds its type. The parsed value can serve every round of a command
    /// and every row of a read page. It must depend only on the config and
    /// target and must hold no row or caller state.
    /// `raw` is the config the use gives, or `{}` when it gives none.
    /// A config it refuses is refused for its shape
    /// ([`ConfigError::Schema`]) or for a rule ([`ConfigError::Rule`], a
    /// reason the core prefixes with the type and the behavior); a
    /// `String` or a `&str` converts to a rule's reason.
    fn parse_config(
        &self,
        raw: &Value,
        target: &ConfigTarget<'_>,
    ) -> Result<Self::Config, ConfigError>;

    /// Whether a new version may change a use's config: a reason to refuse,
    /// or `None` to allow. `before` is `None` for a use the new version
    /// adds, `after` for one it removes; the core asks about an added or a
    /// removed use only when the type has rows, and about a changed config
    /// whenever it changed, and the hook may read (whether the type has
    /// rows, through `cx`). Absent, only an identical config is allowed,
    /// and the behavior can be neither added to nor removed from a type
    /// that has rows.
    fn config_change(
        &self,
        cx: &ConfigCx<'_>,
        before: Option<&Self::Config>,
        after: Option<&Self::Config>,
    ) -> Hook<Option<String>> {
        let _ = cx;
        Ok(Some(
            match (before, after) {
                (Some(_), Some(_)) => "it allows no config change",
                (None, _) => "it cannot be added to a schema that has instances",
                (_, None) => "it cannot be removed from a schema that has instances",
            }
            .to_owned(),
        ))
    }

    /// The own fields a change of a use's config makes stale on every row
    /// the type holds (#1320): the fields whose values the old config
    /// stood behind and the new one does not, until the behavior's own
    /// rules settle them again, as a formula's function that moved leaves
    /// each row's value. `before` is `None` for a use the new version adds.
    /// The core asks it of a use whose config changed and of one added
    /// ([`crate::Core::config_stale`]), and writes no row for the answer: a
    /// host reports it beside a publish's plan. None by default.
    fn config_stale(&self, before: Option<&Self::Config>, after: &Self::Config) -> Vec<String> {
        let _ = (before, after);
        Vec::new()
    }

    /// Checks a use's create parameters (its entry of the create's
    /// `params`, `{}` when the create gives none) before any guard, as a
    /// createParamsSchema would: issues, by JSON pointer into the entry,
    /// refuse the create as `invalid_argument`. The core asks it only of a
    /// behavior whose declaration takes create parameters
    /// ([`Declaration::create_params`]); an entry for any other is refused
    /// without it.
    fn check_create_params(&self, config: &Self::Config, params: &Value) -> Vec<SchemaIssue> {
        let _ = (config, params);
        Vec::new()
    }

    /// Checks the use's entry of a command's preconditions before the row
    /// is read, as a preconditionSchema would: issues, by JSON pointer into
    /// the entry, refuse the command as `invalid_argument`
    /// (`PreconditionsError`). The core asks it only of a behavior whose
    /// declaration takes preconditions ([`Declaration::preconditions`]); an
    /// entry for any other is refused without it.
    fn check_precondition(&self, config: &Self::Config, entry: &Value) -> Vec<SchemaIssue> {
        let _ = (config, entry);
        Vec::new()
    }

    /// Checks an operation's parameters before any guard sees them, as a
    /// paramsSchema would: issues, by JSON pointer into the parameters,
    /// refuse the call as `invalid_argument`. It runs for a caller's
    /// operation, a `call()` and a `call_on()` alike.
    fn check_params(
        &self,
        config: &Self::Config,
        operation: &str,
        params: &Value,
    ) -> Vec<SchemaIssue> {
        let _ = (config, operation, params);
        Vec::new()
    }

    /// Checks a signal's data a caller sends ([`crate::Action::Signal`],
    /// D77's primitive 2) after the core has held it to the signal's
    /// declaration and its size, as a signal's paramsSchema would: issues,
    /// by JSON pointer into the data, refuse the send as `invalid_argument`.
    /// None by default.
    fn check_signal(&self, config: &Self::Config, name: &str, data: &Value) -> Vec<SchemaIssue> {
        let _ = (config, name, data);
        Vec::new()
    }

    /// Checks the parameters of an operation of the namespace as a whole
    /// before it runs, as a paramsSchema would: issues, by JSON pointer into
    /// the parameters, refuse the call as `invalid_argument`. It has no
    /// config to read. None by default.
    fn check_namespace_params(&self, operation: &str, params: &Value) -> Vec<SchemaIssue> {
        let _ = (operation, params);
        Vec::new()
    }

    /// Runs one of its declared operations of the namespace as a whole
    /// ([`crate::Action::NamespaceOperation`], D77's primitive 3) and
    /// returns its result. It has no config of its own: it reads the types
    /// that compose the behavior and that the caller may read
    /// ([`crate::NamespaceCx::composing`]), each use's config among them, and
    /// their rows through the reads across a table. A behavior that
    /// declares one implements it here; the default is a defect.
    fn namespace(&self, cx: &crate::NamespaceCx<'_>, name: &str, params: &Value) -> Hook<Value> {
        let _ = params;
        Err(cx.defect(format!(
            "it declares operation {name} of the namespace and has no handler for it"
        )))
    }

    /// Answers an operation of the use's own before any use's guard is asked
    /// (D104): `Some(result)` ends the call with that result, writing nothing
    /// and running no handler and no after-change hook, as an operation that
    /// says [`Cx::unchanged`] does, so no guard refuses a call that changes
    /// nothing; `None` goes on to the guards and the handler. It may refuse
    /// the call before any guard, a veto ([`View::veto`]) among them: a check
    /// of the caller's own read of the row, which no other use's gate should
    /// answer first. It runs after the parameter check, for a caller's
    /// operation, a `call()` and a `call_on()` alike, and reads through a
    /// view. None by default.
    fn settle(
        &self,
        view: &View<'_, Self::Config>,
        operation: &str,
        params: &Value,
    ) -> Hook<Option<Value>> {
        let _ = (view, operation, params);
        Ok(None)
    }

    /// Sets up the use's state on a new row, once every guard allowed the
    /// create: its owned fields from the config and its entry of the
    /// create's parameters (`{}` when the create gives none).
    fn initialize(&self, cx: &Cx<'_, Self::Config>, params: &Value) -> Hook<()> {
        let _ = (cx, params);
        Ok(())
    }

    /// May veto a create, an update, a delete or any use's operation on the
    /// type, a caller's, a `call()` or another row's `call_on()`: a
    /// [`Veto`] to refuse, `None` to allow. Guards run in list order and the first veto wins. A guard
    /// refuses otherwise with a refusal of its own (`forbidden`, invalid
    /// parameters) through its error.
    fn guard(
        &self,
        view: &View<'_, Self::Config>,
        request: &GuardRequest<'_>,
    ) -> Hook<Option<Veto>> {
        let _ = (view, request);
        Ok(None)
    }

    /// Judges the own fields a create or an update would store, before any
    /// guard: every use's issues together refuse the write as
    /// `invalid_instance`.
    fn validate(
        &self,
        view: &View<'_, Self::Config>,
        request: &ValidationRequest<'_>,
    ) -> Hook<Vec<ValidationIssue>> {
        let _ = (view, request);
        Ok(Vec::new())
    }

    /// Judges the own fields a create or an update on another type
    /// (`referenced_type`) would store when that type names this use's type
    /// (`owner_type`) in [`TypeSpec::validated_by`] (#625). Each returned
    /// issue joins the write's `invalid_instance` refusal. None by default.
    fn validate_referenced(
        &self,
        config: &Self::Config,
        owner_type: &str,
        referenced_type: &str,
        request: &ValidationRequest<'_>,
    ) -> Vec<ValidationIssue> {
        let _ = (config, owner_type, referenced_type, request);
        Vec::new()
    }

    /// Runs one of its declared operations, once every guard allowed it,
    /// and returns its result. A behavior that declares an operation
    /// implements it here; the default is a defect.
    fn operation(&self, cx: &Cx<'_, Self::Config>, name: &str, params: &Value) -> Hook<Value> {
        let _ = params;
        Err(cx.defect(format!(
            "it declares operation {name} and has no handler for it"
        )))
    }

    /// Runs when a deadline the use armed falls due, with the payload it
    /// was armed with. The default is a defect: a behavior that arms a
    /// deadline handles it.
    fn deadline(&self, cx: &Cx<'_, Self::Config>, name: &str, payload: &Value) -> Hook<()> {
        let _ = payload;
        Err(cx.defect(format!(
            "deadline {name} fell due, and it has no handler for deadlines"
        )))
    }

    /// The rows of the row's type that a delete, a restore or a purge of
    /// the command's row takes along (#1360): a page's subpages. Asked of
    /// each use once, about the command's row alone, after its guards, and
    /// never about a row taken along, so nothing recurses. Each row taken
    /// along is then written as the command's is, under its own guards and
    /// after-change hooks as if the caller had asked for it by itself: a
    /// veto refuses the whole command, without naming the row unless the
    /// vetoing behavior does. Two uses that name one row take it once, with
    /// what each sets. The default takes none.
    ///
    /// It decides on rows across the table, so it takes the locks that
    /// serialize them ([`crate::View::lock`]) and reads after them. A write
    /// it makes itself through the context is held as an after-change
    /// hook's is: none on a row the command deletes, but a deadline that
    /// purges it.
    fn along(&self, cx: &Cx<'_, Self::Config>, what: AlongOf) -> Hook<Along> {
        let _ = (cx, what);
        Ok(Along::default())
    }

    /// Runs after a create (after every initializer), an update, a delete, a
    /// restore, a purge,
    /// a writing operation a caller called, a deadline, or a write heard
    /// from the outbox whose hearing hooks wrote the row ([`Change::Heard`]),
    /// in list order; and on another row, after a create of it
    /// (`create_row`) or a writing operation of it a use called
    /// (`call_on`).
    fn after_change(&self, cx: &Cx<'_, Self::Config>, change: &Change<'_>) -> Hook<()> {
        let _ = (cx, change);
        Ok(())
    }

    /// The types whose rows' writes the use hears beside its own row's
    /// (D103), each by a to-one relation of that type to the use's type:
    /// what the core matches a change of a row of that type against. None
    /// by default.
    fn listens(&self, config: &Self::Config) -> Vec<Listen> {
        let _ = config;
        Vec::new()
    }

    /// The types whose rows' writes the use hears on the rows of its own
    /// type they concern ([`Behavior::concerns`]), which no relation leads
    /// to: a Formulas lookup's type, and the use's own for the row before
    /// (#1315). None by default.
    fn hears(&self, type_name: &str, config: &Self::Config) -> Vec<String> {
        let _ = (type_name, config);
        Vec::new()
    }

    /// The rows of the use's type a write of a type it hears
    /// ([`Behavior::hears`]) concerns, a page of them after a cursor an
    /// earlier page gave. The view is of the table as a whole. The hook
    /// [`Behavior::heard`] then runs on each row there is. The same write
    /// and answers give the same pages. None by default.
    fn concerns(
        &self,
        view: &View<'_, Self::Config>,
        written: &Written<'_>,
        after: Option<&str>,
    ) -> Hook<Concerned> {
        let _ = (view, written, after);
        Ok(Concerned::default())
    }

    /// Runs when the outbox hands the core a write the use hears: of its
    /// own row, for a behavior whose declaration hears changes, on the row
    /// as it is now; of a row of a type it listens to
    /// ([`Behavior::listens`]), on the row the relation holds the key of;
    /// or of a row of a type it hears ([`Behavior::hears`]), on each row it
    /// said the write concerns.
    /// When it writes that row, the core holds the write to the version it
    /// read and runs the row's after-change hooks ([`Change::Heard`]).
    /// Nothing by default.
    fn heard(&self, cx: &Cx<'_, Self::Config>, heard: &Heard<'_>) -> Hook<()> {
        let _ = (cx, heard);
        Ok(())
    }

    /// The fields a read of a row shows for the use beyond its owned
    /// columns, computed from its owned fields and its sub-table rows, by
    /// the table's name, each table's rows in key order (the engine's
    /// computed fields: Timers' `deadlines`). None by default. A read
    /// ([`crate::Action::Read`]) gives them, at its time, for a use whose
    /// declaration computes a field at a read, its sub-tables read through
    /// the exchange (#587); a host that read the row and its sub-tables
    /// itself asks [`crate::Core::read_fields`], as the replayer does.
    fn read_fields(
        &self,
        config: &Self::Config,
        row: &Row,
        tables: &BTreeMap<String, Vec<SubRow>>,
    ) -> Map<String, Value> {
        let _ = (config, row, tables);
        Map::new()
    }

    /// The fields a read of the row shows for the use that it computes
    /// through reads of other rows (D104's step 4): Rollups' values over the
    /// rows that point at the row, Dependencies' blocked over its blockers'
    /// statuses. A read ([`crate::Action::Read`]) asks it of every use, in
    /// list order, on the row as the host has it; it reads through the view,
    /// as a guard does, and writes nothing. A field it gives replaces the
    /// one [`Behavior::read_fields_at`] gives (Derived's `stale` over linked
    /// rows). None by default.
    fn read_view(&self, view: &View<'_, Self::Config>) -> Hook<Map<String, Value>> {
        let _ = view;
        Ok(Map::new())
    }

    /// The fields a read shows for the use at a time, beyond its owned
    /// columns: [`Behavior::read_fields`] with the time the read is made
    /// at, for a field that turns on the clock (Lease's `active`, D104).
    /// The default is `read_fields`'.
    fn read_fields_at(
        &self,
        config: &Self::Config,
        row: &Row,
        tables: &BTreeMap<String, Vec<SubRow>>,
        now: i64,
    ) -> Map<String, Value> {
        let _ = now;
        self.read_fields(config, row, tables)
    }

    /// Answers a query of a contract its declaration says it implements
    /// ([`Declaration::contracts`], D104) about one row, as the host read it
    /// with the use's sub-tables by name, each table's rows in key order, at
    /// a time: `None` for a query it does not answer, which the core refuses
    /// as the implementer's defect. Pure: it reads nothing but its
    /// arguments, as [`Behavior::read_fields_at`] does. None by default.
    fn answer(
        &self,
        config: &Self::Config,
        query: &ContractQuery<'_>,
        row: &Row,
        tables: &BTreeMap<String, Vec<SubRow>>,
        now: i64,
    ) -> Option<Value> {
        let _ = (config, query, row, tables, now);
        None
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn config_relations_resolve_only_the_declared_name_and_list_in_field_order() {
        let mut spec = TypeSpec::new("Line");
        let target = ConfigTarget::new(&spec, 0);
        assert_eq!(
            target.to_one("order").unwrap_err(),
            "order is not a to-one relation of Line (its relations: none)"
        );
        assert_eq!(
            target.to_one_link("order").unwrap_err(),
            "order is not a to-one relation of Line (it has none)"
        );
        spec.fields = vec![
            FieldSpec::relation("projectId", "string", "project", "Project"),
            FieldSpec::new("title", "string"),
            FieldSpec::relation("accountId", "string", "account", "Account"),
        ];
        let target = ConfigTarget::new(&spec, 0);
        let (key, relation) = target.to_one("account").unwrap();
        assert_eq!(key.name, "accountId");
        assert_eq!(relation.type_name, "Account");
        assert_eq!(spec.relation("account"), Some(key));
        assert_eq!(
            target.to_one("accountId").unwrap_err(),
            "accountId is not a to-one relation of Line (its relations: project, account)"
        );
        assert_eq!(
            target.to_one_link("title").unwrap_err(),
            "title is not a to-one relation of Line (its to-one relations: project, account)"
        );
    }

    #[test]
    fn a_declaration_finds_what_it_declares() {
        let declaration = Declaration::new("Workflow")
            .value("status")
            .field("enteredAt")
            .operation("transition", true)
            .veto("terminal_state");
        assert_eq!(declaration.fields, ["status", "enteredAt"]);
        assert_eq!(declaration.value.as_deref(), Some("status"));
        assert!(declaration.has_field("status"));
        assert!(!declaration.has_field("title"));
        assert!(!declaration.has_table("rows"));
        assert!(!declaration.arms_deadlines);
        assert!(!declaration.hears_changes);
        assert!(!declaration.preconditions);
        assert!(serde_json::to_value(&declaration)
            .unwrap()
            .get("preconditions")
            .is_none());
        let fenced = Declaration::new("Lease").preconditions();
        assert!(fenced.preconditions);
        assert_eq!(
            serde_json::to_value(&fenced).unwrap()["preconditions"],
            json!(true)
        );
        assert_eq!(
            declaration.find_operation("transition").map(|op| op.writes),
            Some(true)
        );
        assert!(declaration.find_operation("ship").is_none());
    }

    #[test]
    fn a_declaration_holds_its_sub_tables_and_whether_it_arms_deadlines() {
        let declaration = Declaration::new("Timers")
            .sub_table(TableDecl::new("deadlines", "name", ["dueAt", "fired"]))
            .table("notes")
            .arms_deadlines();
        assert!(declaration.arms_deadlines);
        assert_eq!(declaration.table_names(), ["deadlines", "notes"]);
        let deadlines = declaration.find_table("deadlines").expect("a table");
        assert_eq!(deadlines.fields, ["name", "dueAt", "fired"]);
        assert_eq!(deadlines.values(), ["dueAt", "fired"]);
        assert!(deadlines.is_checked());
        assert!(!declaration
            .find_table("notes")
            .expect("a table")
            .is_checked());
        assert_eq!(
            serde_json::to_value(&declaration.tables).unwrap(),
            json!([
                {"name": "deadlines", "key": "name", "fields": ["name", "dueAt", "fired"]},
                {"name": "notes", "fields": []}
            ])
        );
    }

    #[test]
    fn a_declaration_holds_whether_it_hears_changes_and_what_it_computes() {
        let declaration = Declaration::new("Timers")
            .computed("deadlines")
            .computed("deadlines")
            .hears_changes();
        assert!(declaration.hears_changes);
        assert_eq!(declaration.fields, ["deadlines"]);
        assert!(declaration.is_computed("deadlines"));
        assert!(!declaration.is_computed("status"));
        let written = serde_json::to_value(&declaration).unwrap();
        assert_eq!(written["hearsChanges"], json!(true));
        assert_eq!(written["computed"], json!(["deadlines"]));
        // A declaration that hears nothing, computes nothing and emits
        // nothing writes none of the three members.
        let plain = serde_json::to_value(Declaration::new("Workflow")).unwrap();
        assert!(plain.get("hearsChanges").is_none());
        assert!(plain.get("computed").is_none());
        assert!(plain.get("events").is_none());
        // One that emits lists each kind once (D104).
        let emitting = Declaration::new("Schedules").event("run").event("run");
        assert_eq!(emitting.events, ["run"]);
        assert!(emitting.has_event("run"));
        assert!(!emitting.has_event("ran"));
        assert_eq!(
            serde_json::to_value(&emitting).unwrap()["events"],
            json!(["run"])
        );
        assert_eq!(
            serde_json::to_value(Listen::new("Task", "project")).unwrap(),
            json!({"type": "Task", "link": "project"})
        );
    }

    #[test]
    fn a_guard_request_names_its_action_and_its_operation() {
        let params = json!({"to": "open"});
        let request = GuardRequest::Operation {
            use_id: "status",
            behavior: "Workflow",
            operation: "transition",
            params: &params,
            writes: true,
            caller: Some("Dispatch"),
            caller_type: None,
            fired: false,
            as_caller: false,
        };
        assert_eq!(request.action(), "transition");
        assert_eq!(request.operation_of("status", "transition"), Some(&params));
        assert_eq!(request.operation_of("fulfilment", "transition"), None);
        assert_eq!(request.caller(), Some("Dispatch"));
        assert_eq!(GuardRequest::Delete.action(), "delete");
        // An operation of the table names no row's operation and no caller.
        let table = GuardRequest::Table {
            use_id: "Pool",
            behavior: "Pool",
            operation: "pick",
            params: &params,
            writes: false,
        };
        assert_eq!(table.action(), "pick");
        assert_eq!(table.operation_of("Pool", "pick"), None);
        assert_eq!(table.caller(), None);
    }

    /// A declaration's operations of the table are found apart from its
    /// row's, and its contracts are kept once (D104).
    #[test]
    fn a_declaration_holds_its_table_operations_and_its_contracts() {
        let declaration = Declaration::new("Pool")
            .operation("markOut", true)
            .table_operation("pick", false)
            .asking("Capacity")
            .asking("Capacity");
        assert!(declaration.find_operation("pick").is_none());
        assert_eq!(
            declaration.find_table_operation("pick"),
            Some(&OperationDecl {
                name: "pick".into(),
                writes: false,
                table: true,
                beside: false,
                creates: false,
                namespace: false,
                defers_commit: false,
            })
        );
        assert!(declaration.find_table_operation("markOut").is_none());
        assert_eq!(declaration.operation_names(false), ["markOut"]);
        assert_eq!(declaration.operation_names(true), ["pick"]);
        assert!(declaration.asks_contract("Capacity"));
        assert!(!declaration.implements("Capacity"));
        assert_eq!(declaration.asks, ["Capacity"]);
        let written = serde_json::to_value(&declaration).unwrap();
        assert_eq!(
            written["operations"],
            json!([{"name": "markOut", "writes": true}, {"name": "pick", "writes": false, "table": true}])
        );
        assert_eq!(written["asks"], json!(["Capacity"]));
        assert!(written.get("contracts").is_none());
        let budget = Declaration::new("Budget")
            .contract("Capacity")
            .contract("Capacity");
        assert_eq!(budget.contracts, ["Capacity"]);
        assert!(budget.implements("Capacity"));
        assert!(serde_json::to_value(&budget).unwrap().get("asks").is_none());
    }
}
