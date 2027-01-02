//! The handlers of a `@tableOperation` (D106, D116): a read, a list, a
//! create, an update and a delete of a table's rows through its
//! repository, as the TypeScript runtime's table routes serve them, with
//! the path's parents, the row rule (D108), a create's start state (D109)
//! and a list's filter (D110, D112) held beside each. A table that
//! composes behaviors is written through the behaviors' core (D103), as
//! the route's caller with the permissions it holds, and the core's
//! refusal is the problem of its status, code, message and details.
//!
//! A generated router carries each operation as data
//! ([`TableOperation::parse`]) and hands its handler what the route
//! decoded ([`TableRequest`]). The handler runs in one transaction of the
//! repositories, as the route's caller, and answers the row's view, or a
//! page of views.
//!
//! A member of the row rule may be a path through the table's relations
//! (D156): `unit.contract.parties.party` keeps the rows whose unit's
//! contract has a party row that names the caller, one condition of the
//! row's WHERE, each step a subquery over the next table's rows. The
//! repositories hold every read and write of the transaction to what its
//! caller sees (D156), and a `@decrypted` member that names a permission
//! is opened only for a caller who holds it, answered masked to any other,
//! and each value it opens is recorded in the database's access log, in
//! the transaction.

use std::collections::BTreeMap;

use serde::Deserialize;
use serde_json::{Map, Value};

use super::plan::{Plan, ROW_RULE_HOLDS, ROW_RULE_SEAT};
use super::run::{Client, Runner};
use super::{
    Column, Constraint, ConstraintKind, CreateOptions, Definition, Error, FindOptions, OrderBy,
    PageOptions, Refusal, Table, UpsertOptions, Values, WriteOptions, ACCESS_LOG,
    MERGE_OUT_OF_REACH,
};
use crate::auth::{covers, Principal};
use crate::error::ApiError;
use crate::page::{refused_cursor, Cursor, Page, PageRequest};
use crate::uuid62::parse_uuid;

/// What a table operation does, which its HTTP method and shape decide.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum Kind {
    /// The view of one row.
    Read,
    /// A page of rows' views.
    List,
    /// A new row.
    Create,
    /// The members a body sets, on one row.
    Update,
    /// Creates or replaces one row by its key (`PUT`, #679).
    Upsert,
    /// One row deleted, or stamped deleted.
    Delete,
    /// Adds one member id to an ID-list column (#814).
    Add,
    /// Removes one member id from an ID-list column (#814).
    Remove,
    /// One row folded into another through the repository's `merge_into`
    /// (D147): the row of the path's key into the row of `{into}`.
    Merge,
    /// One deleted row brought back, with the members a body sets when the
    /// operation takes one (#1360).
    Restore,
}

/// The path parameter of a merge that names the row that stays (D147),
/// the loader's `ir.TableOperationInto`.
pub const MERGE_INTO_PARAM: &str = "into";

/// The moves one state of a `@stateMachine` allows (D118).
#[derive(Clone, Debug, Default, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct StateMoves {
    /// The states this state may move to.
    #[serde(default)]
    pub to: Vec<String>,
    /// Whether this state may return to null (only on a nullable field).
    #[serde(default)]
    pub to_null: bool,
}

/// One `@stateMachine` guard as a generated router's `TableOperation` carries
/// it (D118), checked before an update writes so both Postgres and SQLite
/// refuse an unlisted move with 409 naming both states.
#[derive(Clone, Debug, Default, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct StateMachineRule {
    /// Terminal states that no move leaves.
    #[serde(default)]
    pub terminal: Vec<String>,
    /// States a null field may move to (only on a nullable field).
    #[serde(default)]
    pub from_null: Vec<String>,
    /// Allowed moves keyed by the source state's wire value.
    #[serde(default)]
    pub moves: BTreeMap<String, StateMoves>,
}

impl StateMachineRule {
    /// Reports whether the machine allows moving from `from` to `to`, where
    /// `None` is null. An unchanged value is no move and passes.
    #[must_use]
    pub fn allows(&self, from: Option<&str>, to: Option<&str>) -> bool {
        if from == to {
            return true;
        }
        let Some(source) = from else {
            return to.is_some_and(|target| self.from_null.iter().any(|state| state == target));
        };
        if self.terminal.iter().any(|state| state == source) {
            return false;
        }
        let Some(allowed) = self.moves.get(source) else {
            return false;
        };
        match to {
            None => allowed.to_null,
            Some(target) => allowed.to.iter().any(|state| state == target),
        }
    }
}

/// One nested `@source` view included in a table operation's result (D90, #679).
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TableInclude {
    /// The related table's type name.
    #[serde(rename = "type")]
    pub table: String,
    /// The related table's key field name (for reveal access logs).
    #[serde(default)]
    pub key: Option<String>,
    /// True for a one-to-many (`@hasMany`) relation; false for to-one.
    #[serde(default)]
    pub many: bool,
    /// The members projected onto each nested row's view.
    pub view: Vec<String>,
    /// `@decrypted` members on the nested view.
    #[serde(default)]
    pub decrypted: Vec<String>,
    /// Reveal permissions for `@decrypted` members on the nested view.
    #[serde(default)]
    pub reveal: BTreeMap<String, String>,
    /// Further nested includes on the related table.
    #[serde(default)]
    pub include: BTreeMap<String, TableInclude>,
}

/// A table operation as a generated router carries it (D106): what the
/// loader filled of the operation's `@tableOperation`, and the members of
/// its views, with the members of the TypeScript `TableOperation`.
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct TableOperation {
    /// What the operation does.
    pub kind: Kind,
    /// The table, by its type: what a refusal names.
    #[serde(rename = "type")]
    pub table: String,
    /// The operation's name, which the access log records a reveal under
    /// (D156).
    #[serde(default)]
    pub name: Option<String>,
    /// The table's key: the path parameter of a read, an update, an upsert
    /// and a delete, and the row's member.
    #[serde(default)]
    pub key: Option<String>,
    /// The path parameters beside the key, each the key of one of the
    /// table's to-one relations and the row's member that holds it.
    #[serde(default)]
    pub parents: Vec<String>,
    /// The row's member that holds a membership's tenant, for an operation
    /// over the `@tenantMembers` table (#1123): the request's tenant holds
    /// it as a parent the path never names. A create writes it, and every
    /// other kind keeps only the rows of the request's tenant.
    #[serde(default)]
    pub tenant: Option<String>,
    /// Members of the row and what each must hold (#820), for a read, an
    /// update and a list of a table several uses share: a row that holds
    /// something else is not there.
    #[serde(default)]
    pub fixed: BTreeMap<String, Value>,
    /// The members of the view only the caller `by` names sees (#820): one
    /// whom `override_permission` lets read the row gets null. `by` then
    /// names one member, which holds text.
    #[serde(default)]
    pub own: Vec<String>,
    /// The members of the result's view, each the row's member of the
    /// same name.
    pub view: Vec<String>,
    /// Nested `@source` views included on the result view, keyed by relation
    /// field name (D90, #679).
    #[serde(default)]
    pub include: BTreeMap<String, TableInclude>,
    /// The members of the view marked `@decrypted` (D85), each the opened
    /// value of its `Encrypted<T>` column.
    #[serde(default)]
    pub decrypted: Vec<String>,
    /// The `@decrypted` members only a holder of a permission sees (D156),
    /// by member: any other caller gets the member masked, and each value
    /// opened is recorded in the access log.
    #[serde(default)]
    pub reveal: BTreeMap<String, String>,
    /// The view's `@computed` members (#812), by member: each the use and
    /// field a behavior of the table computes at a read (`rollups.values`),
    /// which the handler fills from the use's view, read through the
    /// behaviors' core as the caller, once per row, so a count leaves out
    /// the rows the caller may not read. A value the read leaves out is
    /// null.
    #[serde(default)]
    pub computed: BTreeMap<String, String>,
    /// The members of a create's, an update's and a restore's body, each
    /// the row's member it sets; none for a restore that takes no body.
    #[serde(default)]
    pub body: Vec<String>,
    /// Whether a list is of the table's deleted rows alone, the last
    /// deleted first unless it names a sort (#1360).
    #[serde(default)]
    pub deleted: bool,
    /// A list's search argument (D62), by its query parameter.
    #[serde(default)]
    pub search: Option<String>,
    /// A list's filter's paths (#811), by the name the request filters
    /// by: each a related row's field, dotted, through the table's to-one
    /// and one-to-many relations (`teamKey`: `team.key`). An item matches
    /// when some related row the caller sees matches.
    #[serde(default)]
    pub paths: BTreeMap<String, String>,
    /// The row rule (D108): the row's members that name who may reach it,
    /// a list of ids among them (#735), or a path to one through the
    /// table's relations (D156), dotted.
    #[serde(default)]
    pub by: Vec<String>,
    /// The permission whose holder the row rule does not hold back.
    #[serde(default)]
    pub override_permission: Option<String>,
    /// The members of a create's body that name the state the row starts
    /// in (D109).
    #[serde(default)]
    pub starts: Vec<String>,
    /// Whether a create's body carries the expanded `behaviors` member
    /// (#729): each behavior use's create parameters, passed to
    /// `create_one_with` instead of row columns.
    #[serde(default)]
    pub behaviors: bool,
    /// The `@stateMachine` transition rules for members of an update's body
    /// (D118), by member: checked against the row's current value before
    /// the update writes.
    #[serde(default)]
    pub transitions: BTreeMap<String, StateMachineRule>,
    /// The ID-list field modified by an `add` or `remove` operation (#814).
    #[serde(default)]
    pub member: Option<String>,
    /// Whose id an `add` or `remove` operation modifies: `"caller"` for the
    /// authenticated principal's subject, or `None` for the `{member}` path
    /// parameter (#814).
    #[serde(default)]
    pub of: Option<String>,
    /// The maximum number of entries allowed by an `add` operation (#814);
    /// defaults to 500 when absent or zero.
    #[serde(default)]
    pub max: Option<usize>,
    /// Tombstone masking configuration when reading a `@source` table that
    /// implements `Moderation` (#931).
    #[serde(default)]
    pub tombstone: Option<crate::moderation::ModerationTombstone>,
}

impl TableOperation {
    /// Reads an operation from the JSON a generated router holds.
    pub fn parse(json: &str) -> Result<Self, Error> {
        serde_json::from_str(json)
            .map_err(|err| Error::Definition(format!("a table operation's definition: {err}")))
    }

    /// Whether the operation writes, and so runs on the writing side of
    /// its database.
    pub fn writes(&self) -> bool {
        !matches!(self.kind, Kind::Read | Kind::List)
    }
}

/// What a table operation's route decoded of its request.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct TableRequest {
    /// The path's parameters by name, each in its wire form.
    pub path: Values,
    /// The body, as the operation's input type's parser read it: a member
    /// the request left out is absent, and one it sent as null is null.
    pub input: Option<Value>,
    /// A list's search text, when the request holds one.
    pub search: Option<String>,
    /// A list's filter, as the repository reads it: each field's member
    /// the row's member of the same name.
    pub filter: Values,
    /// A list's filter's groups (#816), each one as `filter` is: a row is
    /// kept when every member of one of them holds, beside `filter`.
    pub or: Vec<Values>,
    /// A list's page.
    pub page: Option<PageRequest>,
    /// The calling service, when the route verified one (D37). When no end-user
    /// principal is present, it stands in for the caller in behavior commands.
    pub service_caller: Option<crate::ServiceCaller>,
    /// The resolved tenant context for `@tenantScoped` tables (#923).
    pub tenant: Option<crate::tenancy::TenantContext>,
}

impl TableRequest {
    /// Holds the path parameter `name` at `value`, in its wire form.
    pub fn path_arg<T: serde::Serialize + ?Sized>(
        &mut self,
        name: &str,
        value: &T,
    ) -> Result<(), ApiError> {
        self.path.insert(name.to_owned(), super::wire(value)?);
        Ok(())
    }

    /// Filters the rows by `filter` of the member `name`, when the request
    /// holds one.
    pub fn filter_by<F: serde::Serialize>(
        &mut self,
        name: &str,
        filter: Option<F>,
    ) -> Result<(), ApiError> {
        if let Some(filter) = filter {
            self.filter.insert(name.to_owned(), super::wire(&filter)?);
        }
        Ok(())
    }

    /// Adds a group of the filter (#816): `group`'s filter, which its
    /// `filter_by` filled, as one of the groups a row must match.
    pub fn or_group(&mut self, group: TableRequest) {
        self.or.push(group.filter);
    }
}

/// What a table operation answers: a row's view, or a page of them.
#[derive(Clone, Debug, PartialEq)]
pub enum TableOutcome {
    /// The view of the row a read, a create, an update or a delete names.
    Row(Value),
    /// A list's page, its next cursor the repository's page key.
    Page(Page<Value>),
}

impl TableOutcome {
    /// The row's view, of an operation that answers one.
    pub fn row(self) -> Result<Value, ApiError> {
        match self {
            TableOutcome::Row(row) => Ok(row),
            TableOutcome::Page(_) => Err(ApiError::internal(
                "table operation: the route answers a row, and its handler listed rows",
            )),
        }
    }

    /// The page of views, of a list.
    pub fn page(self) -> Result<Page<Value>, ApiError> {
        match self {
            TableOutcome::Page(page) => Ok(page),
            TableOutcome::Row(_) => Err(ApiError::internal(
                "table operation: the route lists rows, and its handler read one",
            )),
        }
    }
}

/// The user a table operation's repositories act as: the route's caller
/// when its subject is a user's id, a UUID in either form, and no one
/// otherwise, so a write that stamps its caller is the 401 and a read is
/// served, as the Go server's and the TypeScript server's bind it.
pub fn acting(principal: Option<&Principal>) -> Option<String> {
    principal
        .map(|principal| principal.subject.as_str())
        .filter(|subject| parse_uuid(subject).is_some())
        .map(str::to_owned)
}

/// The behavior caller a table operation runs as: the route's principal when
/// present, else a calling service standing in for an end user (D37), else no
/// one.
pub fn caller(
    principal: Option<&Principal>,
    service_caller: Option<&crate::ServiceCaller>,
) -> super::Caller {
    super::Caller::of_request(principal, service_caller)
}

/// A create's or an update's body as its handler reads it: each member
/// as the route's input type read it, checked and normalized, with a
/// member the request left out absent and one it sent as null null, which
/// the input type reads alike. `parsed` is the input the route decoded,
/// and `raw` the body it was decoded from.
pub fn input_of<T: serde::Serialize>(parsed: &T, raw: Option<&Value>) -> Result<Value, ApiError> {
    let mut input = match serde_json::to_value(parsed) {
        Ok(Value::Object(members)) => members,
        Ok(other) => {
            return Err(ApiError::internal(format!(
                "table operation: the route decoded {other} as its input, no object"
            )))
        }
        Err(err) => return Err(ApiError::internal(format!("table operation: {err}"))),
    };
    let sent = raw.and_then(Value::as_object);
    input.retain(|member, _| sent.is_some_and(|sent| sent.contains_key(member)));
    for (member, value) in sent.into_iter().flatten() {
        if value.is_null() {
            input.insert(member.clone(), Value::Null);
        }
    }
    Ok(Value::Object(input))
}

/// The 400 of one member of a body that breaks a rule, in the shape of an
/// input the route's own validation refuses.
pub(crate) fn member_refusal(member: &str, validator: &str, message: &str) -> ApiError {
    members_refusal(&[member.to_owned()], validator, message)
}

/// [`member_refusal`] for a rule over several members, whose error stands
/// under each.
fn members_refusal(members: &[String], validator: &str, message: &str) -> ApiError {
    let mut details = Map::new();
    details.insert("location".to_owned(), Value::from("body"));
    details.insert("reason".to_owned(), Value::from("validation failed"));
    let mut failure = Map::new();
    failure.insert("validator".to_owned(), Value::from(validator));
    failure.insert("message".to_owned(), Value::from(message));
    let failure = Value::Array(vec![Value::Object(failure)]);
    let errors: Map<String, Value> = members
        .iter()
        .map(|member| (member.clone(), failure.clone()))
        .collect();
    ApiError::bad_request("Request body does not match the declared input")
        .with_details(Value::Object(details))
        .with_errors(Value::Object(errors))
}

/// `names` as a sentence lists them: `a`, `a and b`, `a, b and c`.
fn listed(names: &[&str]) -> String {
    match names {
        [] => String::new(),
        [one] => (*one).to_owned(),
        [rest @ .., last] => format!("{} and {last}", rest.join(", ")),
    }
}

/// A repository's error as a table operation's route answers it (D106,
/// D42): 404 for a key that holds no live row, 401 for a write that
/// records its caller and has none, the refused cursor's 400, 409 for a
/// unique key another row holds and for a row others still point at; for
/// a foreign key that names no row, 404 when the column is one of the
/// path's parents and the body's 400 at the member that sets it
/// otherwise; and the body's 400 at a member whose column takes no null.
fn sanitized_constraint_error(constraint: &Constraint) -> ApiError {
    tracing::warn!(
        kind = ?constraint.kind,
        constraint = ?constraint.constraint,
        error = %constraint.message,
        "Unhandled database constraint violation"
    );
    match constraint.kind {
        ConstraintKind::Unique => ApiError::conflict("A conflicting record already exists"),
        ConstraintKind::ForeignKey => {
            ApiError::conflict("Referenced record does not exist or is in use")
        }
        ConstraintKind::NotNull => ApiError::bad_request("Required field is missing"),
        ConstraintKind::Check => {
            ApiError::unprocessable_entity("Input violates a validation constraint")
        }
    }
}

fn check_constraint_refusal(
    operation: &TableOperation,
    table: &Table,
    constraint: Option<&str>,
    message: String,
) -> ApiError {
    if let Some(name) = constraint {
        // A @stateMachine guard refuses a transition not listed on the
        // field's machine (D118), naming <table>_<column>_transition_guard.
        if name.ends_with("_transition_guard") {
            let detail = if message.is_empty() {
                format!("{} cannot make that state transition", operation.table)
            } else {
                message
            };
            return ApiError::conflict(detail);
        }
        // The guard of a team or a membership the issuer's directory keeps
        // (#1323), which its sync alone writes.
        if name.ends_with("_directory_guard") {
            return ApiError::conflict(format!(
                "the issuer's directory keeps the {}: only the directory sync writes it",
                operation.table
            ));
        }
        // A @fenced trigger refuses a write that did not advance its
        // counter by one (D119), naming <table>_<column>_fence.
        let table_name = table.table.trim_matches('"');
        if let Some(fence) = table.fences.iter().find(|fence| {
            let expected = if fence.constraint.is_empty() {
                format!("{table_name}_{}_fence", fence.column.trim_matches('"'))
            } else {
                fence.constraint.clone()
            };
            expected == name
        }) {
            let field = if !fence.field.is_empty() {
                Some(fence.field.as_str())
            } else {
                table
                    .columns
                    .iter()
                    .find(|col| col.column == fence.column)
                    .map(|col| col.name.as_str())
            };
            return match field {
                Some(field) => ApiError::conflict(format!(
                    "{} {field} conflicts with a concurrent write",
                    operation.table
                )),
                None => ApiError::conflict(format!(
                    "{} conflicts with a concurrent write",
                    operation.table
                )),
            };
        }
    }
    tracing::warn!(
        table = %operation.table,
        constraint = ?constraint,
        error = %message,
        "Unhandled check constraint violation"
    );
    ApiError::unprocessable_entity("Input violates a validation constraint")
}

fn foreign_key_refusal(
    operation: &TableOperation,
    table: &Table,
    held: Option<Vec<&Column>>,
    constraint: Option<&str>,
    message: &str,
) -> ApiError {
    if operation.kind == Kind::Delete {
        return ApiError::conflict(format!("{} is still referenced", operation.table));
    }
    let held = held.unwrap_or_default();
    // A link of another row holds the value of a column that the write changed:
    // one of several that it holds equal on both rows, or the one it refers to.
    let linked = |column: &&Column| table.linked.contains(&column.name);
    if held.len() > 1 || held.iter().any(linked) {
        return ApiError::conflict(format!("{} is still referenced", operation.table));
    }
    for column in held {
        let related = column.names().unwrap_or("row");
        if operation.parents.contains(&column.name) {
            return ApiError::not_found(format!("{related} not found"));
        }
        if operation.body.contains(&column.name) {
            return member_refusal(&column.name, "reference", &format!("names no {related}"));
        }
    }
    tracing::warn!(
        table = %operation.table,
        constraint = ?constraint,
        error = %message,
        "Unhandled foreign key constraint violation"
    );
    ApiError::conflict("Referenced record does not exist or is in use")
}

/// The answer to a write whose column names no row: 404 for a parent of the
/// path, and the 400 at the member for any other.
fn names_none(operation: &TableOperation, column: &Column) -> ApiError {
    let related = column.names().unwrap_or("row");
    if operation.parents.contains(&column.name) {
        return ApiError::not_found(format!("{related} not found"));
    }
    member_refusal(&column.name, "reference", &format!("names no {related}"))
}

fn refused_to_api_error(refusal: Refusal) -> ApiError {
    let status = http::StatusCode::from_u16(refusal.status)
        .ok()
        .filter(|status| status.is_client_error());
    let Some(status) = status else {
        tracing::error!(
            status = refusal.status,
            code = %refusal.code,
            error = %refusal.message,
            "Core operation refused with server error"
        );
        return ApiError::internal("An unexpected error occurred");
    };
    let refused = ApiError::new(status, refusal.code, refusal.message);
    if refusal.details.is_null() {
        refused
    } else {
        refused.with_details(refusal.details)
    }
}

fn log_internal_orm_error(message: &str) -> ApiError {
    tracing::error!(error = %message, "ORM operation failed");
    ApiError::internal("An unexpected error occurred")
}

fn log_no_tenant_error(message: &str) -> ApiError {
    tracing::warn!(error = %message, "Tenant context required");
    ApiError::forbidden("Tenant context is required")
}

/// An operation over the `@tenantMembers` table held to the request's
/// tenant (#1123): the operation with the membership's tenant among its
/// parents, and the request with the tenant as that parent's value, so a
/// create writes it and every other kind keeps only its rows; `None` for
/// any other operation. A request with no tenant is refused, 403, as a
/// tenant-scoped table's operations are.
pub(crate) fn held_to_tenant(
    operation: &TableOperation,
    request: &TableRequest,
) -> Result<Option<(TableOperation, TableRequest)>, ApiError> {
    let Some(member) = &operation.tenant else {
        return Ok(None);
    };
    let Some(tenant) = &request.tenant else {
        return Err(log_no_tenant_error(&format!(
            "{}: a membership is the request's tenant's, and the request resolved none",
            operation.table
        )));
    };
    let mut held = operation.clone();
    held.tenant = None;
    held.parents.push(member.clone());
    let mut request = request.clone();
    request
        .path
        .insert(member.clone(), Value::String(tenant.tenant_id().to_owned()));
    Ok(Some((held, request)))
}

pub fn refusal_of(operation: &TableOperation, table: &Table, err: Error) -> ApiError {
    let member_of = |column: &String| {
        table
            .columns
            .iter()
            .find(|candidate| candidate.unquoted() == column)
    };
    // A create or a move under a row the caller does not see, or none
    // holds: answered as the foreign key's violation is.
    if let Error::ParentNotFound {
        member,
        table: related,
        ..
    } = &err
    {
        if !operation.parents.contains(member) && operation.body.contains(member) {
            return member_refusal(member, "reference", &format!("names no {related}"));
        }
    }
    // A row that breaks a @check of its table is the body's own refusal. An
    // operation that takes no body, as a delete that keeps the row, has no
    // member to put it at.
    if let Error::CheckViolation(broken) = &err {
        if operation.body.is_empty() {
            return ApiError::conflict(broken.check.message.clone());
        }
    }
    let Error::Constraint(Constraint {
        kind,
        columns,
        constraint,
        message,
    }) = err
    else {
        return err.into();
    };
    let held: Option<Vec<&Column>> = columns.iter().map(member_of).collect();
    let held = held.filter(|held| !held.is_empty());
    match kind {
        ConstraintKind::Unique => match held {
            Some(held) => {
                let names: Vec<&str> = held.iter().map(|c| c.name.as_str()).collect();
                ApiError::conflict(format!(
                    "{} with that {} already exists",
                    operation.table,
                    listed(&names)
                ))
            }
            None => ApiError::conflict(format!(
                "{} conflicts with an existing row",
                operation.table
            )),
        },
        ConstraintKind::ForeignKey => {
            // The constraint tells a link whose columns do not: one that lists
            // the members it holds equal on both rows beside its own column,
            // and one whose column another row's link holds the value of.
            let own =
                table.columns.iter().find(|column| {
                    column.link.as_ref().is_some_and(|link| {
                        link.constraint.is_some() && link.constraint == constraint
                    }) && columns.iter().any(|name| name == column.unquoted())
                });
            match own {
                Some(column) if operation.kind != Kind::Delete => names_none(operation, column),
                _ => foreign_key_refusal(operation, table, held, constraint.as_deref(), &message),
            }
        }
        ConstraintKind::NotNull => match held.as_deref() {
            Some([column]) if operation.body.contains(&column.name) => {
                member_refusal(&column.name, "required", "required field")
            }
            _ => {
                tracing::warn!(
                    table = %operation.table,
                    constraint = ?constraint,
                    error = %message,
                    "Unhandled not-null constraint violation"
                );
                ApiError::bad_request("Required field is missing")
            }
        },
        ConstraintKind::Check => {
            check_constraint_refusal(operation, table, constraint.as_deref(), message)
        }
    }
}

impl From<Error> for ApiError {
    /// A repository's error as a route answers it when nothing more is
    /// known of the operation: 404, 401, the refused cursor's 400, 403 with
    /// what the caller lacks on a row it reads (#1324), 409 for a version
    /// another write moved and for a constraint, the 400 of the body's own
    /// check for a row that breaks a `@check` of its table, 503 for a busy
    /// writer, which the caller may try again, and the server's own 500.
    fn from(err: Error) -> Self {
        match err {
            Error::NotFound(message) => ApiError::not_found(message),
            Error::NoUser => ApiError::unauthorized("Authentication required"),
            Error::NoTenant(message) => log_no_tenant_error(&message),
            Error::PageKey(_) => refused_cursor(),
            Error::VersionConflict(message) => ApiError::conflict(message),
            Error::ListLimit(message) => ApiError::unprocessable_entity(message),
            Error::Invalid(message) => ApiError::bad_request(message),
            Error::Constraint(constraint) => sanitized_constraint_error(&constraint),
            Error::CheckViolation(broken) => members_refusal(
                &broken.check.under,
                &broken.check.name,
                &broken.check.message,
            ),
            Error::Busy(_) => crate::batch::database_busy(),
            Error::Merge {
                code: MERGE_OUT_OF_REACH,
                message,
            } => ApiError::forbidden(message),
            Error::Merge { message, .. } => ApiError::conflict(message),
            Error::AccessRefused { message, needs } => {
                let refused = ApiError::forbidden(message);
                match needs {
                    Some(needs) => refused.with_details(serde_json::json!({ "needs": needs })),
                    None => refused,
                }
            }
            Error::ParentNotFound { table, .. } => {
                ApiError::not_found(format!("{table} not found"))
            }
            Error::Refused(refusal) => refused_to_api_error(*refusal),
            Error::TooManyRows(message)
            | Error::Encryption(message)
            | Error::Definition(message)
            | Error::Database(message) => log_internal_orm_error(&message),
        }
    }
}

/// The rows an operation's row rule reaches for the request's caller
/// (D108).
enum Reach {
    /// Every row: an operation with no rule, and a caller who holds its
    /// override permission.
    Every,
    /// The rows this filter keeps: one of the rule's members holds the
    /// caller's subject.
    Rows(Values),
    /// No row: a request with no caller, and a subject that is no UUID
    /// against members that hold only UUIDs.
    None,
}

/// A member of a row rule (D108), or a path to one (D156): the relations
/// it steps through, each a to-one or a one-to-many relation of the table
/// the step before reached, and the column at its end, which holds the
/// subject. A step or a member the repositories do not know is the
/// generator's error, refused before anything is read: a filter drops no
/// member it does not know, and a rule that dropped one would reach every
/// row.
fn path_of<'d>(
    operation: &TableOperation,
    definition: &'d Definition,
    table: &'d Table,
    member: &str,
) -> Result<(Vec<String>, &'d Column), ApiError> {
    let mut steps: Vec<String> = member.split('.').map(str::to_owned).collect();
    let last = steps.pop().unwrap_or_default();
    let mut at = table;
    for step in &steps {
        at = at
            .relation_target(step)
            .and_then(|target| definition.table(target).ok())
            .ok_or_else(|| {
                ApiError::internal(format!(
                    "table operation: the row rule of {} names {member}, whose step {step} is no relation its repositories reach; rebuild the database's types",
                    operation.table
                ))
            })?;
    }
    let column = at
        .column(&last)
        .filter(|column| column.filter.iter().any(|op| op == "eq") || (column.list && column.uuid))
        .ok_or_else(|| {
            ApiError::internal(format!(
                "table operation: the row rule of {} names {member}, which its repository keeps no equality filter for; rebuild the database's types",
                operation.table
            ))
        })?;
    Ok((steps, column))
}

/// The repository's filters of a request's filter's paths (#811), each
/// one condition an `allOf` holds: the rows some related row matches, a
/// row of the ones the repository lets the caller see, as a filter through
/// a relation finds them. `eq`, `in`, `gt`, `gte`, `lt`, `lte` and `ilike`
/// hold on one related row together. `ne` and `notIn` keep the rows no
/// related row matches `eq` and `in` on, through the repository's `not`,
/// so a row with no related row is among them. `isNull` false keeps the
/// rows some related row holds a value on, and true the others. A step or
/// a field the repositories do not know is the generator's error, refused
/// before anything is read.
fn path_filters(
    operation: &TableOperation,
    definition: &Definition,
    table: &Table,
    filter: &Values,
) -> Result<Vec<Value>, ApiError> {
    let mut out = Vec::new();
    for (name, path) in &operation.paths {
        let Some(Value::Object(member)) = filter.get(name) else {
            continue;
        };
        let (steps, column) = path_to(operation, definition, table, name, path)?;
        let through = |last: Values| -> Value {
            let mut nested = last;
            for step in steps.iter().rev() {
                let mut outer = Values::new();
                outer.insert(step.clone(), Value::Object(nested));
                nested = outer;
            }
            Value::Object(nested)
        };
        let not = |inner: Value| -> Value {
            let mut negated = Values::new();
            negated.insert("not".to_owned(), inner);
            Value::Object(negated)
        };
        let held = || {
            if column.required {
                through(Values::new())
            } else {
                through(condition(&column.name, "isNull", Value::Bool(false)))
            }
        };
        let mut some = Map::new();
        for op in ["eq", "gt", "gte", "lt", "lte", "ilike"] {
            if let Some(value) = member.get(op).filter(|value| !value.is_null()) {
                some.insert(op.to_owned(), value.clone());
            }
        }
        if let Some(Value::Array(values)) = member.get("in") {
            if !values.is_empty() {
                some.insert("in".to_owned(), Value::Array(values.clone()));
            }
        }
        if !some.is_empty() {
            let mut last = Values::new();
            last.insert(column.name.clone(), Value::Object(some));
            out.push(through(last));
        }
        if let Some(value) = member.get("ne").filter(|value| !value.is_null()) {
            out.push(not(through(condition(&column.name, "eq", value.clone()))));
        }
        if let Some(Value::Array(values)) = member.get("notIn") {
            if !values.is_empty() {
                out.push(not(through(condition(
                    &column.name,
                    "in",
                    Value::Array(values.clone()),
                ))));
            }
        }
        match member.get("isNull").and_then(Value::as_bool) {
            Some(false) => out.push(held()),
            Some(true) => out.push(not(held())),
            None => {}
        }
    }
    Ok(out)
}

/// A filter's path (#811): the relations it steps through, each a to-one
/// or a one-to-many relation of the table the step before reached, and
/// the column at its end. A step or a column the repositories do not
/// know, or one its repository keeps no filter on, is the generator's
/// error.
fn path_to<'d>(
    operation: &TableOperation,
    definition: &'d Definition,
    table: &'d Table,
    name: &str,
    path: &str,
) -> Result<(Vec<String>, &'d Column), ApiError> {
    let mut steps: Vec<String> = path.split('.').map(str::to_owned).collect();
    let last = steps.pop().unwrap_or_default();
    let mut at = table;
    for step in &steps {
        at = at
            .relation_target(step)
            .and_then(|target| definition.table(target).ok())
            .ok_or_else(|| {
                ApiError::internal(format!(
                    "table operation: the filter {name} of {} names {path}, whose step {step} is no relation its repositories reach; rebuild the database's types",
                    operation.table
                ))
            })?;
    }
    let column = at
        .column(&last)
        .filter(|column| column.filter.iter().any(|op| op == "eq"))
        .ok_or_else(|| {
            ApiError::internal(format!(
                "table operation: the filter {name} of {} names {path}, which its repository keeps no filter on; rebuild the database's types",
                operation.table
            ))
        })?;
    Ok((steps, column))
}

const SEAT_PREFIX: &str = "seat:";

enum RowRuleMember<'d> {
    Column(Vec<String>, &'d Column),
    Seat(String),
}

fn reach_of(
    operation: &TableOperation,
    definition: &Definition,
    table: &Table,
    principal: Option<&Principal>,
) -> Result<Reach, ApiError> {
    if operation.by.is_empty() {
        return Ok(Reach::Every);
    }
    let mut members = Vec::with_capacity(operation.by.len());
    for member in &operation.by {
        if let Some(seat) = member.strip_prefix(SEAT_PREFIX) {
            let has_seat = table
                .seats
                .as_ref()
                .is_some_and(|seats| seats.seats.contains_key(seat));
            if !has_seat {
                return Err(ApiError::internal(format!(
                    "table operation: the row rule of {} names {member}, which its repository keeps no Seats definition for; rebuild the database's types",
                    operation.table
                )));
            }
            members.push(RowRuleMember::Seat(seat.to_owned()));
        } else {
            let (steps, column) = path_of(operation, definition, table, member)?;
            members.push(RowRuleMember::Column(steps, column));
        }
    }
    if let (Some(permission), Some(principal)) = (&operation.override_permission, principal) {
        if principal
            .permissions
            .iter()
            .any(|granted| covers(granted, permission))
        {
            return Ok(Reach::Every);
        }
    }
    let Some(subject) = principal
        .map(|principal| principal.subject.as_str())
        .filter(|subject| !subject.is_empty())
    else {
        return Ok(Reach::None);
    };
    let mut named = Vec::new();
    for member in members {
        match member {
            RowRuleMember::Seat(seat) => {
                let mut entry = Map::new();
                entry.insert("seat".to_owned(), Value::String(seat));
                entry.insert("subject".to_owned(), Value::from(subject));
                let mut filter = Values::new();
                filter.insert(ROW_RULE_SEAT.to_owned(), Value::Object(entry));
                named.push(filter);
            }
            RowRuleMember::Column(steps, column) => {
                if column.uuid && parse_uuid(subject).is_none() {
                    continue;
                }
                // A list of ids holds the caller where it holds its id (#735).
                let op = if column.list { ROW_RULE_HOLDS } else { "eq" };
                let mut filter = condition(&column.name, op, Value::from(subject));
                for step in steps.iter().rev() {
                    let mut outer = Values::new();
                    outer.insert(step.clone(), Value::Object(filter));
                    filter = outer;
                }
                named.push(filter);
            }
        }
    }
    if named.is_empty() {
        return Ok(Reach::None);
    }
    let mut reach = Values::new();
    reach.insert(
        "anyOf".to_owned(),
        Value::Array(named.into_iter().map(Value::Object).collect()),
    );
    Ok(Reach::Rows(reach))
}

/// The filter of one member's one condition.
fn condition(member: &str, op: &str, value: Value) -> Values {
    let mut held = Map::new();
    held.insert(op.to_owned(), value);
    let mut filter = Values::new();
    filter.insert(member.to_owned(), Value::Object(held));
    filter
}

/// What a masked `@decrypted` member answers (D156), the TypeScript
/// runtime's `SECRET_MASK`.
pub const SECRET_MASK: &str = "[secret]";

/// One revealed field opened during view projection, carrying the target
/// table and key so nested `@source` views record reveals against their own
/// table and row id (D156, #679).
struct OpenedReveal {
    target_type: String,
    target_id: Option<String>,
    field: String,
}

fn value_as_key(value: &Value) -> Option<String> {
    match value {
        Value::Null => None,
        Value::String(text) => Some(text.clone()),
        other => Some(other.to_string()),
    }
}

/// Projects `row` to the view's declared fields, recursively projecting nested
/// included `@source` views and masking/collecting `@decrypted` reveals.
#[allow(clippy::too_many_arguments)]
fn project_view_fields(
    table: &str,
    key_field: Option<&str>,
    view_fields: &[String],
    decrypted: &[String],
    reveal: &BTreeMap<String, String>,
    include: &BTreeMap<String, TableInclude>,
    row: &Values,
    principal: Option<&Principal>,
    opened: &mut Vec<OpenedReveal>,
) -> Value {
    let mut view = Map::new();
    for member in view_fields {
        if let Some(inc) = include.get(member) {
            let projected = if inc.many {
                match row.get(member) {
                    Some(Value::Array(items)) => Value::Array(
                        items
                            .iter()
                            .filter_map(Value::as_object)
                            .map(|child| {
                                project_view_fields(
                                    &inc.table,
                                    inc.key.as_deref(),
                                    &inc.view,
                                    &inc.decrypted,
                                    &inc.reveal,
                                    &inc.include,
                                    child,
                                    principal,
                                    opened,
                                )
                            })
                            .collect(),
                    ),
                    _ => Value::Array(Vec::new()),
                }
            } else {
                match row.get(member) {
                    Some(Value::Object(child)) => project_view_fields(
                        &inc.table,
                        inc.key.as_deref(),
                        &inc.view,
                        &inc.decrypted,
                        &inc.reveal,
                        &inc.include,
                        child,
                        principal,
                        opened,
                    ),
                    _ => Value::Null,
                }
            };
            view.insert(member.clone(), projected);
            continue;
        }
        let value = row.get(member).cloned().unwrap_or(Value::Null);
        let permission = decrypted
            .contains(member)
            .then(|| reveal.get(member))
            .flatten();
        let value = match permission {
            None => value,
            Some(permission) => {
                let holds = principal.is_some_and(|principal| {
                    principal
                        .permissions
                        .iter()
                        .any(|granted| covers(granted, permission))
                });
                if value.is_null() {
                    value
                } else if holds {
                    opened.push(OpenedReveal {
                        target_type: table.to_owned(),
                        target_id: key_field
                            .and_then(|key| row.get(key))
                            .and_then(value_as_key),
                        field: member.clone(),
                    });
                    value
                } else {
                    Value::from(SECRET_MASK)
                }
            }
        };
        view.insert(member.clone(), value);
    }
    Value::Object(view)
}

/// The row's view: the members the operation's result lists, recursively
/// projecting any nested includes and masking `@decrypted` members whose
/// reveal permission the caller does not hold (D156, #679).
fn view_of(
    operation: &TableOperation,
    row: &Values,
    principal: Option<&Principal>,
    opened: &mut Vec<OpenedReveal>,
) -> Value {
    let mut projected = project_view_fields(
        &operation.table,
        operation.key.as_deref(),
        &operation.view,
        &operation.decrypted,
        &operation.reveal,
        &operation.include,
        row,
        principal,
        opened,
    );
    // A row a moderator removed (#931) masks the tombstone's field for a
    // caller without the moderator permission; nested views keep theirs.
    if let (Some(tombstone), Value::Object(view)) = (&operation.tombstone, &mut projected) {
        let removed_at = row
            .get("moderationRemovedAt")
            .or_else(|| row.get("moderation_removed_at"))
            .and_then(Value::as_str);
        let tombstone_reason = row
            .get("moderationTombstoneReason")
            .or_else(|| row.get("moderation_tombstone_reason"))
            .and_then(Value::as_str);
        crate::moderation::apply_tombstone(
            view,
            removed_at,
            tombstone_reason,
            principal,
            tombstone,
        );
    }
    projected
}

/// The conditions the operation's parents are: the row's member holds the
/// path's; and those its fixed members are.
fn parents_of(operation: &TableOperation, request: &TableRequest) -> Values {
    let mut parents = Values::new();
    for parent in &operation.parents {
        let value = request.path.get(parent).cloned().unwrap_or(Value::Null);
        parents.extend(condition(parent, "eq", value));
    }
    for (member, value) in &operation.fixed {
        parents.extend(condition(member, "eq", value.clone()));
    }
    parents
}

/// The body's members, as its input type's parser read them.
fn body_of<'r>(
    operation: &TableOperation,
    request: &'r TableRequest,
) -> Result<&'r Values, ApiError> {
    request
        .input
        .as_ref()
        .and_then(Value::as_object)
        .ok_or_else(|| {
            ApiError::internal(format!(
            "table operation: a {:?} of {} takes its body's members, and the route decoded none",
            operation.kind, operation.table
        ))
        })
}

/// The handlers of one operation, over its table's repository.
pub(crate) struct Routes<'a, C> {
    pub(crate) runner: Runner<'a, C>,
    pub(crate) operation: &'a TableOperation,
    pub(crate) principal: Option<&'a Principal>,
}

impl<C: Client> Routes<'_, C> {
    /// Runs the operation, and answers the repository's error as the
    /// route answers it.
    pub(crate) async fn serve(&self, request: &TableRequest) -> Result<TableOutcome, ApiError> {
        self.live_parents(request).await?;
        match self.operation.kind {
            Kind::Read => self.read(request).await.map(TableOutcome::Row),
            Kind::List => self.list(request).await.map(TableOutcome::Page),
            Kind::Create => self.create(request).await.map(TableOutcome::Row),
            Kind::Update => self.update(request).await.map(TableOutcome::Row),
            Kind::Upsert => self.upsert(request).await.map(TableOutcome::Row),
            Kind::Delete => self.delete(request).await.map(TableOutcome::Row),
            Kind::Add => self
                .mutate_member(request, true)
                .await
                .map(TableOutcome::Row),
            Kind::Remove => self
                .mutate_member(request, false)
                .await
                .map(TableOutcome::Row),
            Kind::Merge => self.merge(request).await.map(TableOutcome::Row),
            Kind::Restore => self.restore(request).await.map(TableOutcome::Row),
        }
    }

    fn refused(&self, err: Error) -> ApiError {
        refusal_of(self.operation, self.runner.table, err)
    }

    /// Stops an operation under a soft-deleted parent (#1046): each parent
    /// the path names whose table keeps deleted rows must hold a live row
    /// of the path's key, or the operation is the 404 of a parent that is
    /// not there, `<Parent> not found`, whatever its kind, before it reads
    /// or writes a row, as the TypeScript runtime's table routes answer.
    /// The parent is read as the system reads a row, in the caller's
    /// tenant: the check is that the parent is live, and the operation's
    /// own rows stay held to its row rule and to what the repositories
    /// show its caller (D156). A parent whose table keeps no deleted rows
    /// is not read.
    async fn live_parents(&self, request: &TableRequest) -> Result<(), ApiError> {
        let plan = &self.runner.plan;
        for parent in &self.operation.parents {
            let Some(related) = self
                .runner
                .table
                .column(parent)
                .and_then(|column| column.relation.as_deref())
            else {
                continue;
            };
            let Ok(table) = plan.definition.table(related) else {
                continue;
            };
            if !table.soft_delete {
                continue;
            }
            let mut system = plan.session.clone();
            system.access = None;
            system.system_bypass = true;
            let target = Runner {
                plan: Plan::new(plan.definition, table, &system)
                    .map_err(|err| self.refused(err))?,
                table,
                client: self.runner.client,
            };
            let value = request.path.get(parent).cloned().unwrap_or(Value::Null);
            let filter = condition(&table.key, "eq", value);
            // A count reads no value of the row, an encrypted field's
            // among them.
            let live = target
                .count_of(Some(&filter))
                .await
                .map_err(|err| self.refused(err))?;
            if live == 0 {
                return Err(ApiError::not_found(format!("{related} not found")));
            }
        }
        Ok(())
    }

    /// The row's view, each member opened under a reveal permission
    /// recorded in the access log (D156).
    async fn view(&self, row: &Values) -> Result<Value, ApiError> {
        let mut views = self.views(std::slice::from_ref(row)).await?;
        Ok(views.pop().unwrap_or(Value::Null))
    }

    /// Request all uses for the page together. A behavior computes its
    /// fields as this caller, so a count still excludes unreadable rows.
    async fn computed(&self, rows: &[Values], views: &mut [Value]) -> Result<(), ApiError> {
        if rows.is_empty() || self.operation.computed.is_empty() {
            return Ok(());
        }
        let mut uses = BTreeMap::<_, Vec<_>>::new();
        for (member, path) in &self.operation.computed {
            let (use_member, field) = path.split_once('.').ok_or_else(|| {
                ApiError::internal(format!(
                    "table operation: {}'s view computes {member} from {path}, which names no use and field",
                    self.operation.table
                ))
            })?;
            uses.entry(use_member).or_default().push((member, field));
        }
        let keys: Vec<_> = rows
            .iter()
            .map(|row| {
                row.get(&self.runner.table.key)
                    .cloned()
                    .unwrap_or(Value::Null)
            })
            .collect();
        let members: Vec<_> = uses.keys().copied().collect();
        let page = self.runner.view_many(&members, &keys).await?;
        for (view, fields) in views.iter_mut().zip(page) {
            if let Value::Object(view) = view {
                for (&name, paths) in &uses {
                    let values = fields.get(name);
                    for &(member, field) in paths {
                        let value = values
                            .and_then(|v| v.get(field))
                            .cloned()
                            .unwrap_or(Value::Null);
                        view.insert(member.clone(), value);
                    }
                }
            }
        }
        Ok(())
    }

    /// Batch-hydrates every nested `@source` relation in `operation.include`
    /// iteratively (BFS fetch, bottom-up attach) through child `Runner`s on
    /// the same transaction/session so soft-delete, tenancy, and per-record
    /// access hold at every level (D90, #679).
    async fn hydrate_includes(&self, rows: &[Values]) -> Result<Vec<Values>, ApiError> {
        struct BatchLink {
            field: String,
            many: bool,
            parent_key_field: String,
            child_key_field: String,
            child_batch_idx: usize,
        }
        struct HydrateBatch<'a> {
            table: &'a Table,
            include: &'a BTreeMap<String, TableInclude>,
            rows: Vec<Values>,
            links: Vec<BatchLink>,
        }

        let plan = &self.runner.plan;
        let mut batches = vec![HydrateBatch {
            table: self.runner.table,
            include: &self.operation.include,
            rows: rows.to_vec(),
            links: Vec::new(),
        }];

        let mut i = 0;
        while i < batches.len() {
            let table = batches[i].table;
            let include = batches[i].include;
            let mut new_links = Vec::with_capacity(include.len());
            for (field, inc) in include {
                let target_table = plan.definition.table(&inc.table).map_err(|err| {
                    ApiError::internal(format!(
                        "table operation: included relation {field} targets unknown table {}: {err}",
                        inc.table
                    ))
                })?;
                let (parent_key_field, child_key_field) = if inc.many {
                    let many = table
                        .many
                        .iter()
                        .find(|m| m.name == *field)
                        .ok_or_else(|| {
                            ApiError::internal(format!(
                                "table operation: {} has no one-to-many relation {field}",
                                table.name
                            ))
                        })?;
                    (table.key.clone(), many.column.clone())
                } else {
                    (format!("{field}Id"), target_table.key.clone())
                };
                let mut seen = std::collections::BTreeSet::new();
                let mut keys = Vec::new();
                for row in &batches[i].rows {
                    if let Some(val) = row.get(&parent_key_field) {
                        if let Some(k) = value_as_key(val) {
                            if seen.insert(k) {
                                keys.push(val.clone());
                            }
                        }
                    }
                }
                let child_rows = if keys.is_empty() {
                    Vec::new()
                } else {
                    let child_runner = Runner {
                        plan: Plan::new(plan.definition, target_table, plan.session)?,
                        table: target_table,
                        client: self.runner.client,
                    };
                    let filter = condition(&child_key_field, "in", Value::Array(keys));
                    let options = FindOptions {
                        skip_count: true,
                        limit: Some(child_runner.relation_limit()),
                        ..Default::default()
                    };
                    child_runner
                        .find_many(Some(&filter), &options)
                        .await
                        .map_err(|err| self.refused(err))?
                        .rows
                };
                let child_idx = batches.len();
                batches.push(HydrateBatch {
                    table: target_table,
                    include: &inc.include,
                    rows: child_rows,
                    links: Vec::new(),
                });
                new_links.push(BatchLink {
                    field: field.clone(),
                    many: inc.many,
                    parent_key_field,
                    child_key_field,
                    child_batch_idx: child_idx,
                });
            }
            batches[i].links = new_links;
            i += 1;
        }

        for idx in (0..batches.len()).rev() {
            let links = std::mem::take(&mut batches[idx].links);
            for link in links {
                let child_rows = std::mem::take(&mut batches[link.child_batch_idx].rows);
                if link.many {
                    let mut grouped: BTreeMap<String, Vec<Value>> = BTreeMap::new();
                    for child in child_rows {
                        if let Some(k) = child.get(&link.child_key_field).and_then(value_as_key) {
                            grouped.entry(k).or_default().push(Value::Object(child));
                        }
                    }
                    for parent in &mut batches[idx].rows {
                        let list = parent
                            .get(&link.parent_key_field)
                            .and_then(value_as_key)
                            .and_then(|k| grouped.get(&k).cloned())
                            .unwrap_or_default();
                        parent.insert(link.field.clone(), Value::Array(list));
                    }
                } else {
                    let mut by_key: BTreeMap<String, Values> = BTreeMap::new();
                    for child in child_rows {
                        if let Some(k) = child.get(&link.child_key_field).and_then(value_as_key) {
                            by_key.insert(k, child);
                        }
                    }
                    for parent in &mut batches[idx].rows {
                        let nested = parent
                            .get(&link.parent_key_field)
                            .and_then(value_as_key)
                            .and_then(|k| by_key.get(&k).cloned())
                            .map_or(Value::Null, Value::Object);
                        parent.insert(link.field.clone(), nested);
                    }
                }
            }
        }

        Ok(batches.swap_remove(0).rows)
    }

    /// The views of rows, each member opened under a reveal permission
    /// recorded in the database's access log (D156), in the operation's
    /// transaction, as the system actor, so the caller's own access never
    /// hides the record. A reveal with no access log to record it in is
    /// refused: a value is never opened unrecorded. A `@computed` member
    /// (#812) is its use's view of the row, read through the behaviors'
    /// core as the caller.
    async fn views(&self, rows: &[Values]) -> Result<Vec<Value>, ApiError> {
        let operation = self.operation;
        let hydrated = if operation.include.is_empty() {
            None
        } else {
            Some(self.hydrate_includes(rows).await?)
        };
        let source_rows = hydrated.as_deref().unwrap_or(rows);
        let mut views = Vec::with_capacity(source_rows.len());
        let mut records = Vec::new();
        for row in source_rows {
            let mut opened = Vec::new();
            views.push(view_of(operation, row, self.principal, &mut opened));
            for reveal in opened {
                records.push(self.reveal_entry(reveal));
            }
        }
        self.computed(source_rows, &mut views).await?;
        for (row, view) in source_rows.iter().zip(&mut views) {
            self.others(row, view);
        }
        if records.is_empty() {
            return Ok(views);
        }
        let plan = &self.runner.plan;
        let Some(log) = plan.definition.access_table(ACCESS_LOG) else {
            return Err(ApiError::internal(format!(
                "table operation: {} reveals {}, and the database has no @accessLog table to record it in (D156)",
                operation.table,
                records[0].get("field").and_then(Value::as_str).unwrap_or_default()
            )));
        };
        let mut session = plan.session.clone();
        session.user = Some(plan.definition.system_actor_id().to_owned());
        session.access = None;
        let runner = Runner {
            plan: Plan::new(plan.definition, log, &session)?,
            table: log,
            client: self.runner.client,
        };
        runner.create_many(&records).await?;
        Ok(views)
    }

    /// Empties the members the operation keeps to the caller its row rule
    /// names (#820), for any other.
    fn others(&self, row: &Values, view: &mut Value) {
        let operation = self.operation;
        if operation.own.is_empty() {
            return;
        }
        let named = operation
            .by
            .first()
            .and_then(|member| row.get(member))
            .and_then(Value::as_str);
        if named.is_some() && named == self.principal.map(|principal| principal.subject.as_str()) {
            return;
        }
        if let Value::Object(members) = view {
            for member in &operation.own {
                members.insert(member.clone(), Value::Null);
            }
        }
    }

    /// The access log's row of a reveal (D156, #679).
    fn reveal_entry(&self, reveal: OpenedReveal) -> Values {
        let principal = self.principal;
        let text = |value: Option<String>| value.map_or(Value::Null, Value::String);
        let mut entry = Values::new();
        entry.insert(
            "at".to_owned(),
            Value::String(self.runner.plan.session.now()),
        );
        entry.insert("kind".to_owned(), Value::from("reveal"));
        entry.insert(
            "principal".to_owned(),
            text(principal.map(|p| p.subject.clone())),
        );
        entry.insert(
            "principalKind".to_owned(),
            text(principal.map(|p| p.kind.as_str().to_owned())),
        );
        entry.insert(
            "actingFor".to_owned(),
            text(principal.and_then(|p| p.acting_for.as_ref().map(|a| a.subject.clone()))),
        );
        entry.insert(
            "credential".to_owned(),
            text(principal.and_then(|p| p.credential.as_ref().map(|c| c.id.clone()))),
        );
        entry.insert("operation".to_owned(), text(self.operation.name.clone()));
        entry.insert("targetType".to_owned(), Value::String(reveal.target_type));
        entry.insert("targetId".to_owned(), text(reveal.target_id));
        entry.insert("field".to_owned(), Value::String(reveal.field));
        entry
    }

    /// A write's error as the route answers it. A foreign key SQLite
    /// refused names no column, where Postgres's names its own, so the
    /// reference that names no row is found by reading each one the write
    /// set: a parent of the path is the 404, and a member of the body the
    /// 400 at that member, as `refusal_of` answers a named one.
    ///
    /// A link that holds members equal on both rows (within) is read with
    /// them, each as the write set it or as `row`, the row that an update
    /// changes, keeps it. When every column of the write names its row, a link
    /// of another row holds the value of a member that the write changed: the
    /// 409 of a row still referenced.
    async fn refused_write(&self, err: Error, written: &Values, row: Option<&Values>) -> ApiError {
        let unnamed = matches!(
            &err,
            Error::Constraint(constraint)
                if constraint.kind == ConstraintKind::ForeignKey && constraint.columns.is_empty()
        );
        if unnamed {
            let operation = self.operation;
            let table = self.runner.table;
            let members = operation.parents.iter().chain(&operation.body);
            for column in members.filter_map(|member| table.column(member)) {
                if column.paired().is_none() && self.holds(column, written).await == Some(false) {
                    return names_none(operation, column);
                }
            }
            let mut held = row.cloned().unwrap_or_default();
            held.extend(written.clone());
            for column in &table.columns {
                let Some(link) = column.paired() else {
                    continue;
                };
                let touched = written.contains_key(&column.name)
                    || link.within.keys().any(|mine| written.contains_key(mine));
                if touched && self.holds(column, &held).await == Some(false) {
                    return names_none(operation, column);
                }
            }
            let changed = |member: &String| written.contains_key(member);
            if operation.kind != Kind::Create && table.linked.iter().any(changed) {
                return ApiError::conflict(format!("{} is still referenced", operation.table));
            }
        }
        self.refused(err)
    }

    /// Whether a row, deleted or not, is the one `column` names among the
    /// values of its row, with the members its link holds equal on both; none
    /// when the column names none, and when it cannot be told: a member with a
    /// default that the database fills in.
    async fn holds(&self, column: &Column, values: &Values) -> Option<bool> {
        let there = |member: &str| values.get(member).filter(|value| !value.is_null()).cloned();
        let value = there(&column.name)?;
        let plan = &self.runner.plan;
        let table = plan.definition.table(column.names()?).ok()?;
        let target = Runner {
            plan: super::plan::Plan::new(plan.definition, table, plan.session).ok()?,
            table,
            client: self.runner.client,
        };
        let options = super::FindOptions {
            include_deleted: true,
            ..Default::default()
        };
        let link = column.link.as_ref();
        let key = link.and_then(|link| link.value.as_ref());
        let mut filter = condition(key.unwrap_or(&table.key), "eq", value);
        for (mine, theirs) in link.into_iter().flat_map(|link| &link.within) {
            filter.extend(condition(theirs, "eq", there(mine)?));
        }
        let found = target.find_one(Some(&filter), &options).await.ok()?;
        Some(found.is_some())
    }

    fn not_found(&self) -> ApiError {
        ApiError::not_found(format!("{} not found", self.operation.table))
    }

    /// The live row whose key is the path's, whose parents are the path's
    /// and which the operation's row rule reaches for the caller (D108),
    /// or the 404: a row that names another caller is not told apart from
    /// one that is not there.
    async fn live_row(&self, request: &TableRequest) -> Result<Values, ApiError> {
        self.keyed_row(request, false).await
    }

    /// [`Self::live_row`] of the live rows, or, with `deleted`, of the
    /// deleted ones (#1360), whatever deleted the row: a list of deleted
    /// rows leaves out one that went with the row above it, and a caller
    /// who knows its key may still restore it.
    async fn keyed_row(&self, request: &TableRequest, deleted: bool) -> Result<Values, ApiError> {
        let key = self.operation.key.as_deref().ok_or_else(|| {
            ApiError::internal(format!(
                "table operation: a {:?} of {} names no key",
                self.operation.kind, self.operation.table
            ))
        })?;
        let mut filter = parents_of(self.operation, request);
        let value = request.path.get(key).cloned().unwrap_or(Value::Null);
        filter.extend(condition(key, "eq", value));
        if deleted {
            filter.extend(condition("deletedAt", "isNull", Value::Bool(false)));
        }
        match reach_of(
            self.operation,
            self.runner.plan.definition,
            self.runner.table,
            self.principal,
        )? {
            Reach::Every => {}
            Reach::None => return Err(self.not_found()),
            Reach::Rows(reach) => {
                filter.insert("allOf".to_owned(), Value::Array(vec![Value::Object(reach)]));
            }
        }
        let options = FindOptions {
            include_deleted: deleted,
            ..Default::default()
        };
        self.runner
            .find_one(Some(&filter), &options)
            .await
            .map_err(|err| self.refused(err))?
            .ok_or_else(|| self.not_found())
    }

    /// A read (D106): the view of the live row whose key is the path's,
    /// under the path's parents.
    async fn read(&self, request: &TableRequest) -> Result<Value, ApiError> {
        let row = self.live_row(request).await?;
        self.view(&row).await
    }

    /// A list (D106): a page of the live rows' views, or of the deleted
    /// rows' (#1360), through the repository's `find_page`. The rows are the ones under the path's
    /// parents that the request's filter keeps and, with a search argument
    /// that holds text, whose search fields hold each of its words (D62).
    /// A cursor is the repository's page key; one that names no row of the
    /// order is the refused-cursor 400.
    async fn list(&self, request: &TableRequest) -> Result<Page<Value>, ApiError> {
        let operation = self.operation;
        let table = self.runner.table;
        // The parents and the row rule hold beside the filter, whatever it
        // says of them, and so does each of its paths (#811).
        let mut held = path_filters(
            operation,
            self.runner.plan.definition,
            table,
            &request.filter,
        )?;
        // The groups (#816): an anyOf of each one's fields and paths.
        if !request.or.is_empty() {
            let mut groups = Vec::with_capacity(request.or.len());
            for group in &request.or {
                let paths = path_filters(operation, self.runner.plan.definition, table, group)?;
                let mut each = group.clone();
                each.retain(|name, _| !operation.paths.contains_key(name));
                if !paths.is_empty() {
                    each.insert("allOf".to_owned(), Value::Array(paths));
                }
                groups.push(Value::Object(each));
            }
            let mut any = Values::new();
            any.insert("anyOf".to_owned(), Value::Array(groups));
            held.push(Value::Object(any));
        }
        let parents = parents_of(operation, request);
        if !parents.is_empty() {
            held.push(Value::Object(parents));
        }
        match reach_of(
            operation,
            self.runner.plan.definition,
            table,
            self.principal,
        )? {
            Reach::Every => {}
            // A caller the row rule names in no row lists none.
            Reach::None => return Ok(Page::last(Vec::new())),
            Reach::Rows(reach) => held.push(Value::Object(reach)),
        }
        let mut rows = request.filter.clone();
        rows.retain(|name, _| !operation.paths.contains_key(name));
        if let Some(search) = request.search.as_deref().filter(|text| !text.is_empty()) {
            rows.insert("searchText".to_owned(), Value::from(search));
        }
        if !held.is_empty() {
            rows.insert("allOf".to_owned(), Value::Array(held));
        }
        let page = request.page.as_ref().ok_or_else(|| {
            ApiError::internal(format!(
                "table operation: a list of {} takes a page, and the route decoded none",
                operation.table
            ))
        })?;
        let after = match &page.cursor {
            None => None,
            // A cursor is the repository's page key, an object that holds
            // the table's key; any other names no position.
            Some(cursor) => match cursor.decode::<Value>()? {
                Value::Object(key) => match key.get(&table.key) {
                    Some(held) if !held.is_null() => Some(held.clone()),
                    _ => return Err(refused_cursor()),
                },
                _ => return Err(refused_cursor()),
            },
        };
        let options = PageOptions {
            sort: page.sort.as_ref().map(|sort| sort.field().to_owned()),
            desc: page.sort.as_ref().is_some_and(crate::page::Sort::desc),
            sorts: page
                .sort
                .as_ref()
                .map(|sort| {
                    sort.terms()
                        .iter()
                        .map(|term| OrderBy {
                            field: term.field().to_owned(),
                            desc: term.desc(),
                        })
                        .collect()
                })
                .unwrap_or_default(),
            after,
            limit: u32::try_from(page.limit).ok().filter(|limit| *limit > 0),
            include_deleted: false,
            deleted_only: operation.deleted,
        };
        let found = self
            .runner
            .find_page(Some(&rows), &options)
            .await
            .map_err(|err| self.refused(err))?;
        let items = self.views(&found.rows).await?;
        let next = match found.next {
            None => None,
            Some(key) => {
                let mut position = Map::new();
                position.insert(table.key.clone(), key);
                Some(Cursor::encode(&Value::Object(position))?)
            }
        };
        Ok(Page { items, next })
    }

    /// A create (D106): a row of the body's members, one that is absent or
    /// null left unset, so its column takes its default, and of each
    /// parent the path names; the view of the row as the write left it.
    async fn create(&self, request: &TableRequest) -> Result<Value, ApiError> {
        let operation = self.operation;
        let table = self.runner.table;
        let body = body_of(operation, request)?;
        let mut input = Values::new();
        for member in &operation.body {
            // The state a row starts in is its Workflow's to set, below.
            if operation.starts.contains(member) {
                continue;
            }
            if let Some(value) = body.get(member).filter(|value| !value.is_null()) {
                input.insert(member.clone(), value.clone());
            }
        }
        for parent in &operation.parents {
            let value = request.path.get(parent).cloned().unwrap_or(Value::Null);
            input.insert(parent.clone(), value);
        }
        // The row rule's members name the caller in the new row (D108):
        // createdBy as the repository stamps it, each other one set here. A
        // path names rows of other tables, which a create does not set
        // (D156).
        for member in &operation.by {
            if member.contains('.') || member.starts_with(SEAT_PREFIX) {
                continue;
            }
            let column = table.column(member);
            if column.is_some_and(|column| column.audit.is_some()) {
                continue;
            }
            let subject = self
                .principal
                .map(|principal| principal.subject.as_str())
                .filter(|subject| !subject.is_empty())
                .ok_or_else(|| ApiError::unauthorized("Authentication required"))?;
            if column.is_some_and(|column| column.uuid) && parse_uuid(subject).is_none() {
                // The row names who it is for by id, and the caller has
                // none.
                return Err(ApiError::forbidden("Access denied"));
            }
            // A list of ids the rule names holds the caller alone (#735).
            let value = if column.is_some_and(|column| column.list) {
                Value::Array(vec![Value::from(subject)])
            } else {
                Value::from(subject)
            };
            input.insert(member.clone(), value);
        }
        let mut options = CreateOptions::default();
        if operation.behaviors {
            if let Some(behaviors) = body.get("behaviors").and_then(Value::as_object) {
                for (member, entry) in behaviors {
                    if !entry.is_null() {
                        options
                            .behaviors
                            .insert(member.clone(), strip_null_behavior_members(entry));
                    }
                }
            }
        }
        let created = if options.behaviors.is_empty() {
            self.runner.create_one(&input).await
        } else {
            self.runner.create_one_with(&input, &options).await
        };
        let created = match created {
            Ok(created) => created,
            Err(err) => return Err(self.refused_write(err, &input, None).await),
        };
        // The state the body names for the row to start in (D109): the row
        // is created in its Workflow's initial state, and moved by the
        // Workflow's own transition, in this transaction and as the
        // route's caller, so the transition's permission, its by and every
        // behavior that hears the move hold as they do for a caller who
        // makes it. A refusal of the move rolls the create back.
        let key = created.get(&table.key).cloned().unwrap_or(Value::Null);
        let mut moved = false;
        for member in &operation.starts {
            let Some(to) = body.get(member).filter(|to| !to.is_null()) else {
                continue;
            };
            if created.get(member) == Some(to) {
                continue;
            }
            let mut params = Map::new();
            params.insert("to".to_owned(), to.clone());
            self.runner
                .operation(
                    member,
                    "transition",
                    &key,
                    &Value::Object(params),
                    &WriteOptions::default(),
                )
                .await
                .map_err(|err| self.refused(err))?;
            moved = true;
        }
        if !moved {
            return self.view(&created).await;
        }
        let row = self
            .runner
            .get_one(&key)
            .await
            .map_err(|err| self.refused(err))?;
        self.view(&row).await
    }

    /// An update (D106): of the live row under the path's key and parents,
    /// 404 without one, the members the body sets. A member the request
    /// left out leaves its column as it is; one that is null sets a column
    /// that may be null to NULL, and is the 400 at that member for a
    /// column that may not; a body that sets no member writes nothing
    /// (D105).
    async fn update(&self, request: &TableRequest) -> Result<Value, ApiError> {
        let row = self.live_row(request).await?;
        let update = self.patch_of(request, &row)?;
        if update.is_empty() {
            return self.view(&row).await;
        }
        let key = row
            .get(&self.runner.table.key)
            .cloned()
            .unwrap_or(Value::Null);
        let updated = match self
            .runner
            .update_one(&key, &update, &WriteOptions::default())
            .await
        {
            Ok(updated) => updated,
            Err(err) => return Err(self.refused_write(err, &update, Some(&row)).await),
        };
        self.view(&updated).await
    }

    /// The members the request's body sets on `row`, a null for a column
    /// that may not be null refused at its member and a move no
    /// `@stateMachine` allows with 409.
    fn patch_of(&self, request: &TableRequest, row: &Values) -> Result<Values, ApiError> {
        let operation = self.operation;
        let table = self.runner.table;
        let body = body_of(operation, request)?;
        let mut patch = Values::new();
        for member in &operation.body {
            let Some(value) = body.get(member) else {
                continue;
            };
            if value.is_null() && table.column(member).is_some_and(|column| column.required) {
                return Err(member_refusal(member, "required", "required field"));
            }
            patch.insert(member.clone(), value.clone());
        }
        for (member, rule) in &operation.transitions {
            let Some(target) = patch.get(member) else {
                continue;
            };
            let current = row.get(member).and_then(Value::as_str);
            let next = target.as_str();
            if !rule.allows(current, next) {
                return Err(ApiError::conflict(format!(
                    "{}.{member} cannot move from {} to {}",
                    operation.table,
                    current.unwrap_or("null"),
                    next.unwrap_or("null")
                )));
            }
        }
        Ok(patch)
    }

    /// A restore (#1360): the deleted row under the path's key and parents
    /// brought back through the repository's `restore`, with the members a
    /// body sets, held as an update's are and written in the same
    /// statement. A key that holds no deleted row, a live row's among
    /// them, is 404. It answers the view of the row as it is live.
    async fn restore(&self, request: &TableRequest) -> Result<Value, ApiError> {
        let row = self.keyed_row(request, true).await?;
        let patch = if self.operation.body.is_empty() {
            Values::new()
        } else {
            self.patch_of(request, &row)?
        };
        let key = row
            .get(&self.runner.table.key)
            .cloned()
            .unwrap_or(Value::Null);
        let restored = match self
            .runner
            .restore(&key, &patch, &WriteOptions::default())
            .await
        {
            Ok(restored) => restored,
            Err(err) => return Err(self.refused_write(err, &patch, Some(&row)).await),
        };
        self.view(&restored).await
    }

    /// An upsert (`PUT`, #679): creates or replaces the row named by the
    /// path's key under any path parents and row rules. When a live row with
    /// that key already exists, verifies parent/row-rule reachability and
    /// `@stateMachine` transitions before replacing it via `upsert_one`.
    async fn upsert(&self, request: &TableRequest) -> Result<Value, ApiError> {
        let operation = self.operation;
        let table = self.runner.table;
        let key = operation.key.as_deref().ok_or_else(|| {
            ApiError::internal(format!(
                "table operation: an upsert of {} names no key",
                operation.table
            ))
        })?;
        let key_value = request.path.get(key).cloned().unwrap_or(Value::Null);
        let body = body_of(operation, request)?;

        let mut input = Values::new();
        let mut update = Values::new();
        input.insert(key.to_owned(), key_value.clone());
        for parent in &operation.parents {
            let value = request.path.get(parent).cloned().unwrap_or(Value::Null);
            input.insert(parent.clone(), value.clone());
            update.insert(parent.clone(), value);
        }
        for member in &operation.body {
            let required = table.column(member).is_some_and(|column| column.required);
            match body.get(member) {
                Some(value) if value.is_null() => {
                    if required {
                        return Err(member_refusal(member, "required", "required field"));
                    }
                    update.insert(member.clone(), Value::Null);
                }
                Some(value) => {
                    input.insert(member.clone(), value.clone());
                    update.insert(member.clone(), value.clone());
                }
                None => {
                    if !required {
                        update.insert(member.clone(), Value::Null);
                    }
                }
            }
        }

        let needs_existing_check = !operation.parents.is_empty()
            || !operation.by.is_empty()
            || !operation.transitions.is_empty();
        let existing = if needs_existing_check {
            self.runner
                .find_one(
                    Some(&condition(key, "eq", key_value.clone())),
                    &FindOptions::default(),
                )
                .await
                .map_err(|err| self.refused(err))?
        } else {
            None
        };
        if let Some(existing_row) = existing {
            if !operation.parents.is_empty() || !operation.by.is_empty() {
                let _ = self.live_row(request).await?;
            }
            for (member, rule) in &operation.transitions {
                let Some(target) = update.get(member) else {
                    continue;
                };
                let current = existing_row.get(member).and_then(Value::as_str);
                let next = target.as_str();
                if !rule.allows(current, next) {
                    return Err(ApiError::conflict(format!(
                        "{}.{member} cannot move from {} to {}",
                        operation.table,
                        current.unwrap_or("null"),
                        next.unwrap_or("null")
                    )));
                }
            }
        } else {
            for member in &operation.by {
                if member.contains('.') || member.starts_with(SEAT_PREFIX) {
                    continue;
                }
                let column = table.column(member);
                if column.is_some_and(|column| column.audit.is_some()) {
                    continue;
                }
                let subject = self
                    .principal
                    .map(|principal| principal.subject.as_str())
                    .filter(|subject| !subject.is_empty())
                    .ok_or_else(|| ApiError::unauthorized("Authentication required"))?;
                if column.is_some_and(|column| column.uuid) && parse_uuid(subject).is_none() {
                    return Err(ApiError::forbidden("Access denied"));
                }
                let value = if column.is_some_and(|column| column.list) {
                    Value::Array(vec![Value::from(subject)])
                } else {
                    Value::from(subject)
                };
                input.insert(member.clone(), value);
            }
        }

        let upserted = match self
            .runner
            .upsert_one(&input, &[key], &update, UpsertOptions::default())
            .await
        {
            Ok(upserted) => upserted,
            Err(err) => return Err(self.refused_write(err, &input, None).await),
        };
        self.view(&upserted.row).await
    }

    /// A delete (D106): of the live row under the path's key and parents,
    /// 404 without one, through the repository's `delete_one`. It answers
    /// the view of the row as it was before.
    async fn delete(&self, request: &TableRequest) -> Result<Value, ApiError> {
        let row = self.live_row(request).await?;
        let key = row
            .get(&self.runner.table.key)
            .cloned()
            .unwrap_or(Value::Null);
        // The view is the row's as it was: a `@computed` member is read
        // before the delete, while the row is there to read (#812).
        let view = self.view(&row).await?;
        self.runner
            .delete_one(&key, &WriteOptions::default())
            .await
            .map_err(|err| self.refused(err))?;
        Ok(view)
    }

    /// A merge (D147): the live row under the path's key folded into the
    /// live row of `{into}`, 404 for either that holds none, through the
    /// repository's `merge_into`, in the route's transaction, as the
    /// TypeScript server's `tableMerge` serves it. A merge of a row into
    /// itself, or into a row that sits under it through a relation of the
    /// table to itself, is 409, and one that would repoint or delete a row
    /// of another table the caller may not write is 403 (D156). It answers
    /// the view of the row that stays, as the merge left it.
    async fn merge(&self, request: &TableRequest) -> Result<Value, ApiError> {
        let key = self.operation.key.as_deref().ok_or_else(|| {
            ApiError::internal(format!(
                "table operation: a merge of {} names no key",
                self.operation.table
            ))
        })?;
        let from = self.live_row(request).await?;
        let mut stays = request.clone();
        let into = request
            .path
            .get(MERGE_INTO_PARAM)
            .cloned()
            .unwrap_or(Value::Null);
        stays.path.insert(key.to_owned(), into);
        let into = self.live_row(&stays).await?;
        let table_key = &self.runner.table.key;
        let from = from.get(table_key).cloned().unwrap_or(Value::Null);
        let into = into.get(table_key).cloned().unwrap_or(Value::Null);
        self.runner
            .merge_into(&from, &into)
            .await
            .map_err(|err| self.refused(err))?;
        let row = self.live_row(&stays).await?;
        self.view(&row).await
    }

    /// An `add` or `remove` member-list mutation (#814): reads the live row
    /// under the path's key, parents, row rule (`by`/`overridePermission`), and
    /// `@audience` (404 without one), resolves the target UUID (either the
    /// caller's subject when `of == "caller"` or the `{member}` path
    /// parameter), runs a concurrent-safe list delta via `update_one`, and
    /// returns the updated row's view.
    async fn mutate_member(&self, request: &TableRequest, add: bool) -> Result<Value, ApiError> {
        const DEFAULT_LIST_OP_MAX: usize = 500;
        const MEMBER_PARAM: &str = "member";

        let operation = self.operation;
        let member = operation
            .member
            .as_deref()
            .filter(|m| !m.is_empty())
            .ok_or_else(|| {
                ApiError::internal(format!(
                    "table operation: a {:?} of {} names no member",
                    operation.kind, operation.table
                ))
            })?;
        let row = self.live_row(request).await?;
        let target = match operation.of.as_deref() {
            Some("caller") => {
                let subject = self
                    .principal
                    .map(|principal| principal.subject.as_str())
                    .filter(|subject| !subject.is_empty())
                    .ok_or_else(|| ApiError::unauthorized("Authentication required"))?;
                if parse_uuid(subject).is_none() {
                    return Err(ApiError::forbidden("Access denied"));
                }
                Value::String(subject.to_owned())
            }
            None | Some("") => {
                let value = request.path.get(MEMBER_PARAM).ok_or_else(|| {
                    ApiError::internal(format!(
                        "table operation: a {:?} of {} takes path parameter {MEMBER_PARAM}, and the route decoded none",
                        operation.kind, operation.table
                    ))
                })?;
                if !value.as_str().is_some_and(|s| parse_uuid(s).is_some()) {
                    return Err(ApiError::bad_request(format!(
                        "{MEMBER_PARAM} must be a valid UUID"
                    )));
                }
                value.clone()
            }
            Some(other) => {
                return Err(ApiError::internal(format!(
                    "table operation: a {:?} of {} has unknown `of` {other:?}",
                    operation.kind, operation.table
                )));
            }
        };
        let mut op_obj = Map::new();
        if add {
            op_obj.insert("add".to_owned(), Value::Array(vec![target]));
            let max = operation
                .max
                .filter(|&m| m > 0)
                .unwrap_or(DEFAULT_LIST_OP_MAX);
            op_obj.insert("max".to_owned(), Value::from(max));
        } else {
            op_obj.insert("remove".to_owned(), Value::Array(vec![target]));
        }
        let mut update = Values::new();
        update.insert(member.to_owned(), Value::Object(op_obj));
        let key = row
            .get(&self.runner.table.key)
            .cloned()
            .unwrap_or(Value::Null);
        let updated = self
            .runner
            .update_one(&key, &update, &WriteOptions::default())
            .await
            .map_err(|err| self.refused(err))?;
        self.view(&updated).await
    }
}

/// Removes null members from objects inside create behavior parameters (#729):
/// API wire types accept null for optional properties as absence, while a
/// behavior's `createParamsSchema` types optional parameters without null.
fn strip_null_behavior_members(value: &Value) -> Value {
    match value {
        Value::Object(map) => Value::Object(
            map.iter()
                .filter(|(_, v)| !v.is_null())
                .map(|(k, v)| (k.clone(), strip_null_behavior_members(v)))
                .collect(),
        ),
        Value::Array(items) => {
            Value::Array(items.iter().map(strip_null_behavior_members).collect())
        }
        other => other.clone(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_body_keeps_an_absent_member_apart_from_a_null_one() {
        #[derive(serde::Serialize)]
        struct Input {
            title: Option<String>,
            #[serde(skip_serializing_if = "Option::is_none")]
            memo: Option<String>,
            #[serde(skip_serializing_if = "Option::is_none")]
            due: Option<String>,
        }
        // The input type read the title normalized, the memo's null as
        // none, and no due date.
        let parsed = Input {
            title: Some("Ship it".to_owned()),
            memo: None,
            due: None,
        };
        let raw = serde_json::json!({"title": "  Ship it ", "memo": null});
        assert_eq!(
            input_of(&parsed, Some(&raw)).unwrap(),
            serde_json::json!({"title": "Ship it", "memo": null})
        );
        assert_eq!(input_of(&parsed, None).unwrap(), serde_json::json!({}));
    }

    #[test]
    fn names_are_listed_as_a_sentence_lists_them() {
        assert_eq!(listed(&["code"]), "code");
        assert_eq!(listed(&["a", "b"]), "a and b");
        assert_eq!(listed(&["a", "b", "c"]), "a, b and c");
    }

    #[test]
    fn a_caller_acts_as_a_user_only_by_an_id() {
        let principal = |subject: &str| Principal::new(subject, Vec::<String>::new());
        assert_eq!(
            acting(Some(&principal("11111111-1111-4111-8111-111111111111"))).as_deref(),
            Some("11111111-1111-4111-8111-111111111111")
        );
        assert_eq!(acting(Some(&principal("service:billing"))), None);
        assert_eq!(acting(None), None);
    }

    #[test]
    fn a_merge_past_a_row_the_caller_may_not_write_is_forbidden() {
        let refused = |code: &'static str| {
            ApiError::from(Error::Merge {
                code,
                message: "Label a cannot be merged".to_owned(),
            })
            .status
        };
        assert_eq!(refused(MERGE_OUT_OF_REACH), http::StatusCode::FORBIDDEN);
        assert_eq!(refused("self"), http::StatusCode::CONFLICT);
        assert_eq!(refused("self_reference"), http::StatusCode::CONFLICT);
        assert_eq!(refused("parted"), http::StatusCode::CONFLICT);
    }

    #[test]
    fn a_write_of_a_row_the_directory_keeps_is_a_conflict() {
        let operation = TableOperation::parse(
            r#"{"kind":"update","type":"Team","table":"Team","view":["id"],"body":["name"]}"#,
        )
        .unwrap();
        let table: Table = serde_json::from_value(serde_json::json!({
            "name": "Team",
            "table": "team",
            "key": "id",
            "columns": [],
            "statements": {
                "columns": "", "qualifiedColumns": "", "getOne": "", "findOne": "",
                "findMany": "", "count": ""
            }
        }))
        .unwrap();
        let refused = check_constraint_refusal(
            &operation,
            &table,
            Some("team_directory_guard"),
            "team is the directory's: only the directory sync writes the row".to_owned(),
        );
        assert_eq!(refused.status, http::StatusCode::CONFLICT);
        assert_eq!(
            refused.message,
            "the issuer's directory keeps the Team: only the directory sync writes it"
        );
    }

    /// A foreign key's refusal is the row's own link, or one of another row
    /// that holds a value of this one: its constraint and its columns tell.
    #[test]
    fn a_link_that_names_no_row_is_told_from_one_of_another_row() {
        let operation = TableOperation::parse(
            r#"{"kind":"update","type":"Photo","table":"Photo","view":["id"],"body":["albumId","slot","originalId","author"]}"#,
        )
        .unwrap();
        let column = |name: &str, column: &str, more: Value| {
            let mut out = serde_json::json!({"name": name, "column": column});
            if let (Value::Object(out), Value::Object(more)) = (&mut out, more) {
                out.extend(more);
            }
            out
        };
        let table: Table = serde_json::from_value(serde_json::json!({
            "name": "Photo",
            "table": "photo",
            "key": "id",
            "linked": ["albumId", "slot"],
            "columns": [
                column("id", "id", serde_json::json!({"key": true})),
                column("albumId", "album_id", serde_json::json!({"relation": "Album", "link": {"type": "Album", "constraint": "fk_photo_album_id"}})),
                column("slot", "slot", serde_json::json!({})),
                column("originalId", "original_id", serde_json::json!({"relation": "Photo", "link": {"type": "Photo", "within": {"albumId": "albumId"}, "constraint": "fk_photo_original_id"}})),
                column("author", "author", serde_json::json!({"link": {"type": "Member"}})),
            ],
            "statements": {
                "columns": "", "qualifiedColumns": "", "getOne": "", "findOne": "",
                "findMany": "", "count": ""
            }
        }))
        .unwrap();
        let answer = |constraint: &str, columns: &[&str]| {
            let refused = Error::Constraint(super::super::Constraint {
                kind: ConstraintKind::ForeignKey,
                columns: columns.iter().map(|&name| name.to_owned()).collect(),
                constraint: Some(constraint.to_owned()),
                message: "driver text".to_owned(),
            });
            let answered = refusal_of(&operation, &table, refused);
            let body = serde_json::to_value(&answered.errors).unwrap();
            (answered.status.as_u16(), answered.message, body)
        };
        for (constraint, columns, member, related) in [
            (
                "fk_photo_original_id",
                &["album_id", "original_id"][..],
                "originalId",
                "Photo",
            ),
            ("fk_photo_album_id", &["album_id"][..], "albumId", "Album"),
            ("fk_photo_author", &["author"][..], "author", "Member"),
        ] {
            let (status, _, errors) = answer(constraint, columns);
            assert_eq!(status, 400, "{constraint}");
            assert_eq!(
                errors[member],
                serde_json::json!([{"validator": "reference", "message": format!("names no {related}")}])
            );
        }
        for (constraint, columns) in [
            ("fk_photo_original_id", &["album_id", "id"][..]),
            ("fk_comment_photo_id", &["album_id", "id"][..]),
            ("fk_frame_slot", &["slot"][..]),
        ] {
            let (status, message, _) = answer(constraint, columns);
            assert_eq!(
                (status, message.as_str()),
                (409, "Photo is still referenced"),
                "{constraint}"
            );
        }
    }

    #[test]
    fn table_operation_parses_behaviors_flag() {
        let with_behaviors = TableOperation::parse(
            r#"{"kind":"create","type":"Filing","view":["id","title"],"body":["title"],"behaviors":true}"#,
        )
        .unwrap();
        assert!(with_behaviors.behaviors);

        let without_behaviors = TableOperation::parse(
            r#"{"kind":"create","type":"Filing","view":["id","title"],"body":["title"]}"#,
        )
        .unwrap();
        assert!(!without_behaviors.behaviors);
    }

    #[tokio::test]
    async fn create_passes_non_null_behaviors_to_create_one_with_and_maps_refusal() {
        use std::sync::Mutex;

        use super::super::plan::Statement;
        use super::super::{
            CoreCreate, CoreDeadline, CoreDelete, CoreOperation, CoreRead, CoreRestore,
            CoreTableOperation, CoreUpdate, DeadlineRun, Session,
        };

        struct FakeClient {
            captured: Mutex<Vec<(Values, Values)>>,
            refusal: Option<Refusal>,
        }

        impl Client for FakeClient {
            async fn rows(
                &self,
                _table: &Table,
                _statement: &Statement,
                _extra: usize,
            ) -> Result<Vec<(Values, Vec<Value>)>, Error> {
                let mut row = Values::new();
                row.insert("id".to_owned(), Value::from("f1"));
                row.insert("title".to_owned(), Value::from("VAT Return"));
                Ok(vec![(row, Vec::new())])
            }

            async fn cells(
                &self,
                _table: &Table,
                _statement: &Statement,
                _columns: &[&Column],
            ) -> Result<Vec<Vec<Value>>, Error> {
                Ok(Vec::new())
            }

            async fn execute(&self, _table: &Table, _statement: &Statement) -> Result<u64, Error> {
                Ok(0)
            }

            async fn scalar(
                &self,
                _table: &Table,
                _statement: &Statement,
            ) -> Result<Option<i64>, Error> {
                Ok(None)
            }

            async fn core_create(&self, create: CoreCreate<'_>) -> Result<String, Error> {
                self.captured
                    .lock()
                    .unwrap()
                    .push((create.fields.clone(), create.params.clone()));
                if let Some(refusal) = &self.refusal {
                    return Err(Error::Refused(Box::new(refusal.clone())));
                }
                Ok("f1".to_owned())
            }

            async fn core_update(&self, _update: CoreUpdate<'_>) -> Result<(), Error> {
                Ok(())
            }

            async fn core_delete(&self, _delete: CoreDelete<'_>) -> Result<(), Error> {
                Ok(())
            }
            async fn core_restore(&self, _restore: CoreRestore<'_>) -> Result<(), Error> {
                Ok(())
            }

            async fn core_operation(&self, _operation: CoreOperation<'_>) -> Result<Value, Error> {
                Ok(Value::Null)
            }

            async fn core_table_operation(
                &self,
                _operation: CoreTableOperation<'_>,
            ) -> Result<Value, Error> {
                Ok(Value::Null)
            }

            async fn core_read(&self, _read: CoreRead<'_>) -> Result<Value, Error> {
                Ok(Value::Null)
            }

            async fn core_read_many(
                &self,
                _read: super::super::CoreReadMany<'_>,
            ) -> Result<Vec<Values>, Error> {
                unreachable!()
            }

            async fn core_deadline(
                &self,
                _deadline: CoreDeadline<'_>,
            ) -> Result<DeadlineRun, Error> {
                Ok(DeadlineRun::Ran)
            }
        }

        let definition = Definition::parse(
            r#"{
                "dialect": "sqlite",
                "clauses": {
                    "eq": "%s = ?%d", "ne": "%s IS NOT ?%d", "gt": "%s > ?%d", "gte": "%s >= ?%d",
                    "lt": "%s < ?%d", "lte": "%s <= ?%d", "ilike": "%s LIKE ?%d", "in": "%s IN (%s)",
                    "noneOf": "(%s IN (%s)) IS NOT 1",
                    "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
                    "search": "%s LIKE ?%d ESCAPE '\\'", "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
                    "set": "%s = ?%d", "setNull": "%s = NULL", "pageKey": "page_key.%s", "placeholder": "?%d",
                    "default": "DEFAULT", "or": " OR ", "group": "(%s)", "where": " WHERE ", "and": " AND ",
                    "orderBy": " ORDER BY ", "orderTerm": "%s %s", "limit": " LIMIT %d", "offset": " OFFSET %d",
                    "changed": "(%s) IS NOT (%s)", "never": "0", "null": "NULL"
                },
                "defaultLimit": 100,
                "tables": [{
                    "name": "Filing",
                    "table": "filing",
                    "key": "id",
                    "columns": [
                        {"name": "id", "column": "id", "field": "id", "qualified": "filing.id", "key": true, "required": true},
                        {"name": "title", "column": "title", "field": "title", "qualified": "filing.title", "required": true}
                    ],
                    "statements": {
                        "columns": "\"id\", \"title\"",
                        "qualifiedColumns": "filing.id, filing.title",
                        "getOne": "SELECT %s FROM filing WHERE id = ?1",
                        "findOne": "SELECT %s FROM filing%s LIMIT 1",
                        "findMany": "SELECT %s FROM filing%s%s%s",
                        "count": "SELECT COUNT(*) FROM filing%s"
                    },
                    "behaviors": {
                        "owned": [],
                        "creates": {"recurrence": "Recurrence"}
                    }
                }]
            }"#,
        )
        .unwrap();
        let table = definition.table("Filing").unwrap();
        let operation = TableOperation::parse(
            r#"{"kind":"create","type":"Filing","view":["id","title"],"body":["title"],"behaviors":true}"#,
        )
        .unwrap();
        let session = Session::default();

        // Non-null behaviors entry is mapped to the use id and excluded from own columns.
        let client = FakeClient {
            captured: Mutex::new(Vec::new()),
            refusal: None,
        };
        let routes = Routes {
            runner: Runner {
                plan: Plan::new(&definition, table, &session).unwrap(),
                table,
                client: &client,
            },
            operation: &operation,
            principal: None,
        };
        let req = TableRequest {
            input: Some(serde_json::json!({
                "title": "VAT Return",
                "behaviors": {
                    "recurrence": {"recurrence": {"anchor": "calendar", "rule": "FREQ=YEARLY", "every": null}},
                    "ignored": null
                }
            })),
            ..TableRequest::default()
        };
        let view = routes.serve(&req).await.unwrap().row().unwrap();
        assert_eq!(view, serde_json::json!({"id": "f1", "title": "VAT Return"}));
        {
            let calls = client.captured.lock().unwrap();
            assert_eq!(calls.len(), 1);
            assert_eq!(calls[0].0.get("title"), Some(&Value::from("VAT Return")));
            assert!(!calls[0].0.contains_key("behaviors"));
            assert_eq!(
                calls[0].1.get("Recurrence"),
                Some(
                    &serde_json::json!({"recurrence": {"anchor": "calendar", "rule": "FREQ=YEARLY"}})
                )
            );
            assert_eq!(calls[0].1.len(), 1);
        }

        // Absent, null, empty, or all-null behaviors passes empty params.
        for input in [
            serde_json::json!({"title": "VAT Return"}),
            serde_json::json!({"title": "VAT Return", "behaviors": null}),
            serde_json::json!({"title": "VAT Return", "behaviors": {}}),
            serde_json::json!({"title": "VAT Return", "behaviors": {"recurrence": null}}),
        ] {
            let client = FakeClient {
                captured: Mutex::new(Vec::new()),
                refusal: None,
            };
            let routes = Routes {
                runner: Runner {
                    plan: Plan::new(&definition, table, &session).unwrap(),
                    table,
                    client: &client,
                },
                operation: &operation,
                principal: None,
            };
            let req = TableRequest {
                input: Some(input),
                ..TableRequest::default()
            };
            routes.serve(&req).await.unwrap();
            let calls = client.captured.lock().unwrap();
            assert_eq!(calls.len(), 1);
            assert!(calls[0].1.is_empty());
        }

        // Core refusal on create_one_with translates to matching ApiError status/code.
        let client = FakeClient {
            captured: Mutex::new(Vec::new()),
            refusal: Some(Refusal {
                status: 403,
                code: "forbidden".to_owned(),
                message: "requires filings.manage".to_owned(),
                details: Value::Null,
            }),
        };
        let routes = Routes {
            runner: Runner {
                plan: Plan::new(&definition, table, &session).unwrap(),
                table,
                client: &client,
            },
            operation: &operation,
            principal: None,
        };
        let req = TableRequest {
            input: Some(serde_json::json!({
                "title": "VAT Return",
                "behaviors": {"recurrence": {"recurrence": {"anchor": "calendar"}}}
            })),
            ..TableRequest::default()
        };
        let err = routes.serve(&req).await.unwrap_err();
        assert_eq!(err.status, http::StatusCode::FORBIDDEN);
        assert_eq!(err.code, "forbidden");
    }

    #[test]
    fn state_machine_rule_checks_transitions_and_parses() {
        let op = TableOperation::parse(
            r#"{
                "kind":"update",
                "type":"Ticket",
                "key":"id",
                "view":["id","state","review"],
                "body":["state","review"],
                "transitions":{
                    "state":{"terminal":["closed"],"moves":{"open":{"to":["in_progress","closed"]},"in_progress":{"to":["closed"]}}},
                    "review":{"terminal":["approved"],"fromNull":["retry"],"moves":{"retry":{"to":["approved"],"toNull":true}}}
                }
            }"#,
        )
        .unwrap();
        let state = &op.transitions["state"];
        assert!(state.allows(Some("open"), Some("open")));
        assert!(state.allows(Some("open"), Some("in_progress")));
        assert!(!state.allows(Some("in_progress"), Some("open")));
        assert!(!state.allows(Some("closed"), Some("open")));
        assert!(state.allows(Some("closed"), Some("closed")));

        let review = &op.transitions["review"];
        assert!(review.allows(None, None));
        assert!(review.allows(None, Some("retry")));
        assert!(!review.allows(None, Some("approved")));
        assert!(review.allows(Some("retry"), None));
        assert!(review.allows(Some("retry"), Some("approved")));
        assert!(!review.allows(Some("approved"), None));
    }

    #[test]
    fn nested_view_projection_and_reveal_metadata() {
        let op = TableOperation::parse(
            r#"{
                "kind":"read",
                "type":"Issue",
                "key":"id",
                "view":["id","title","assignee","comments"],
                "include":{
                    "assignee":{
                        "type":"User",
                        "key":"id",
                        "view":["id","name","ssn"],
                        "decrypted":["ssn"],
                        "reveal":{"ssn":"users:reveal"}
                    },
                    "comments":{
                        "type":"Comment",
                        "key":"id",
                        "many":true,
                        "view":["id","body"]
                    }
                }
            }"#,
        )
        .unwrap();
        assert_eq!(op.kind, Kind::Read);
        assert_eq!(op.include.len(), 2);

        let row: Values = serde_json::from_value(serde_json::json!({
            "id": "issue-1",
            "title": "Fix bug",
            "extra": "dropped",
            "assignee": {"id": "user-1", "name": "Ada", "ssn": "123-45-6789", "secret": "dropped"},
            "comments": [
                {"id": "c-1", "body": "First", "internal": true},
                {"id": "c-2", "body": "Second"}
            ]
        }))
        .unwrap();

        // Caller without reveal permission sees nested ssn masked and no opened reveals.
        let unprivileged = Principal::new("caller-1", Vec::<String>::new());
        let mut opened = Vec::new();
        let masked = view_of(&op, &row, Some(&unprivileged), &mut opened);
        assert!(opened.is_empty());
        assert_eq!(
            masked,
            serde_json::json!({
                "id": "issue-1",
                "title": "Fix bug",
                "assignee": {"id": "user-1", "name": "Ada", "ssn": "[secret]"},
                "comments": [
                    {"id": "c-1", "body": "First"},
                    {"id": "c-2", "body": "Second"}
                ]
            })
        );

        // Caller with reveal permission opens nested ssn and records targetType/targetId on User.
        let privileged = Principal::new("caller-2", vec!["users:reveal".to_owned()]);
        let mut opened = Vec::new();
        let revealed = view_of(&op, &row, Some(&privileged), &mut opened);
        assert_eq!(revealed["assignee"]["ssn"], "123-45-6789");
        assert_eq!(opened.len(), 1);
        assert_eq!(opened[0].target_type, "User");
        assert_eq!(opened[0].target_id.as_deref(), Some("user-1"));
        assert_eq!(opened[0].field, "ssn");
    }

    #[test]
    fn upsert_operation_parses_and_writes() {
        let op = TableOperation::parse(
            r#"{"kind":"upsert","type":"Team","key":"id","view":["id","name"],"body":["name"]}"#,
        )
        .unwrap();
        assert_eq!(op.kind, Kind::Upsert);
        assert!(op.writes());
    }
}
