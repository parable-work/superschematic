//! A repository's methods over a dialect's client (D116): the statements
//! `plan` writes, run in the order the Go ORM runs them, whatever runs
//! them. The SQLite client answers at once, and its repository polls each
//! method once; the Postgres one awaits its server.

use std::collections::{BTreeMap, HashMap, HashSet, VecDeque};
use std::future::Future;
#[cfg(feature = "sqlite")]
use std::pin::pin;
use std::sync::Arc;
#[cfg(feature = "sqlite")]
use std::task::{Context, Poll, Waker};

use serde_json::Value;

use super::plan::{key_text, row_key_text, DeletePlan, Plan, PlannedListOp, Statement, UpdatePlan};
use super::{
    AccessCaller, AudienceLevel, AudienceNeed, AudienceParent, AudienceSharing, Column, CoreCreate,
    CoreDeadline, CoreDelete, CoreOperation, CoreRead, CoreRestore, CoreTableOperation, CoreUpdate,
    CreateOptions, CreatedKeys, DeadlineClaim, DeadlineRun, Dialect, Error, Fence, FindOptions,
    Found, MergeResult, PageOptions, RowAccess, RowPage, Table, UpsertManyOptions, UpsertOptions,
    UpsertStatus, Upserted, Values, WriteOptions, VERSION,
};
use crate::uuid62::{parse_uuid, uuid_to_base62};

/// The alias a Postgres upsert returns whether it inserted a row as,
/// `sqlutil.UpsertInserted` (D89): the column after the table's.
const UPSERT_INSERTED: usize = 1;

/// What runs a repository's statements, and its table's behaviors: a
/// connection of one dialect.
pub(crate) trait Client {
    /// Runs a statement that returns rows of `table`, its columns in the
    /// table's order and then `extra` more, and reads each row as the
    /// database holds it, with the values of the extra columns.
    fn rows(
        &self,
        table: &Table,
        statement: &Statement,
        extra: usize,
    ) -> impl Future<Output = Result<Vec<(Values, Vec<Value>)>, Error>>;

    /// Runs a statement that returns some columns of `table`'s rows, each
    /// read as `columns` names it, in order, and answers each row's.
    fn cells(
        &self,
        table: &Table,
        statement: &Statement,
        columns: &[&Column],
    ) -> impl Future<Output = Result<Vec<Vec<Value>>, Error>>;

    /// Runs a statement that changes rows, and answers how many.
    fn execute(
        &self,
        table: &Table,
        statement: &Statement,
    ) -> impl Future<Output = Result<u64, Error>>;

    /// Runs a statement that reads one integer or one boolean of one row,
    /// or none: a count, a version, whether a row exists.
    fn scalar(
        &self,
        table: &Table,
        statement: &Statement,
    ) -> impl Future<Output = Result<Option<i64>, Error>>;

    /// Creates a row of a table that composes behaviors, through the core
    /// (D103), and answers its key in its wire form.
    fn core_create(&self, create: CoreCreate<'_>) -> impl Future<Output = Result<String, Error>>;

    /// Updates a row through the core.
    fn core_update(&self, update: CoreUpdate<'_>) -> impl Future<Output = Result<(), Error>>;

    /// Deletes a row through the core, or stamps it deleted.
    fn core_delete(&self, delete: CoreDelete<'_>) -> impl Future<Output = Result<(), Error>>;

    /// Restores a soft-deleted row through the core (#1360).
    fn core_restore(&self, restore: CoreRestore<'_>) -> impl Future<Output = Result<(), Error>>;

    /// Runs an operation of one of the table's behaviors on a row through
    /// the core, and answers its result.
    fn core_operation(
        &self,
        operation: CoreOperation<'_>,
    ) -> impl Future<Output = Result<Value, Error>>;

    /// Runs an operation of one of the table's behaviors on the table as a
    /// whole through the core (D104), and answers its result.
    fn core_table_operation(
        &self,
        operation: CoreTableOperation<'_>,
    ) -> impl Future<Output = Result<Value, Error>>;

    /// Reads a row through the core as the caller (#713), and answers the
    /// use's fields it computes through its reads.
    fn core_read(&self, read: CoreRead<'_>) -> impl Future<Output = Result<Value, Error>>;

    /// Runs a due deadline of a row through the core (#622).
    fn core_deadline(
        &self,
        deadline: CoreDeadline<'_>,
    ) -> impl Future<Output = Result<DeadlineRun, Error>>;
}

/// The refusal of a write of the row of `table` whose key is `key`, which
/// the caller reads and does not hold `level` on (#1324).
fn lacks_level(table: &str, key: &Value, level: AudienceLevel) -> Error {
    Error::AccessRefused {
        message: format!(
            "{table} {}: the caller needs the level {} on the row",
            text_of(key),
            level.as_str()
        ),
        needs: Some(level.as_str()),
    }
}

/// The members of `change` that say whom a row is shared with.
fn shared_members<'s>(sharing: &'s AudienceSharing, change: &Values) -> Vec<&'s str> {
    sharing
        .members
        .iter()
        .map(String::as_str)
        .filter(|member| change.contains_key(*member))
        .collect()
}

#[cfg(any(feature = "postgres", feature = "sqlite"))]
enum Projection {
    One { lock: bool },
    Many,
}

/// The repository of one table over a client.
pub(crate) struct Runner<'a, C> {
    pub(crate) plan: Plan<'a>,
    pub(crate) table: &'a Table,
    pub(crate) client: &'a C,
}

impl<C: Client> Runner<'_, C> {
    /// Refuses a write by a share link with nobody signed in (#1360),
    /// whatever the row's lists say: everyone who holds the link is one
    /// caller, so nobody could answer for the write. It holds alone, for a
    /// hand-written operation runs behind `@linkAccess()`.
    fn refuse_link(&self, does: &str) -> Result<(), Error> {
        if !self.plan.for_link() {
            return Ok(());
        }
        Err(Error::AccessRefused {
            message: format!(
                "{}: a share link does not {does}; sign in to",
                self.table.name
            ),
            needs: None,
        })
    }

    /// [`Self::refuse_link`], and the 400 of a write that names the id of
    /// every member ([`Plan::refuse_members`]).
    fn refuse_write(&self, does: &str, writes: &[Values]) -> Result<(), Error> {
        self.refuse_link(does)?;
        writes
            .iter()
            .try_for_each(|write| self.plan.refuse_members(write))
    }

    /// The live row whose key is `key`, if the caller sees it (D156): a
    /// row the caller does not see is not there.
    pub(crate) async fn get_one(&self, key: &Value) -> Result<Values, Error> {
        if self.plan.kept(self.table) {
            let mut eq = serde_json::Map::new();
            eq.insert("eq".to_owned(), key.clone());
            let mut filter = Values::new();
            filter.insert(self.table.key.clone(), Value::Object(eq));
            return self
                .find_one(Some(&filter), &FindOptions::default())
                .await?
                .ok_or_else(|| self.not_found(key));
        }
        self.read_back(key).await
    }

    /// The live row whose key is `key`, whoever the caller: the row a write
    /// just made or changed, read back.
    async fn read_back(&self, key: &Value) -> Result<Values, Error> {
        let rows = self.query(&self.plan.get_one(key)?).await?;
        rows.into_iter().next().ok_or_else(|| self.not_found(key))
    }

    /// Refuses, as not found, a write of the row whose key is `key` that
    /// the caller may not write (D156): a row the caller may not write is
    /// not there. On a table with levels (#1324) `write` may be one, and a
    /// row the caller sees and may not write so is the refusal of access
    /// that names the level it lacks.
    pub(crate) async fn require_reach(
        &self,
        key: &Value,
        write: impl Into<AudienceNeed>,
    ) -> Result<(), Error> {
        if !self.plan.kept(self.table) {
            return Ok(());
        }
        self.reached(key, write.into(), false).await
    }

    /// [`Self::require_reach`] before a write whose statements name the
    /// row by its key alone: a command the behaviors' core runs on it
    /// (D103), and a merge (D147). A statement of the repository's own
    /// names the tenant too, and these do not, so a `@tenantScoped`
    /// table's row is read here in the active tenant, whoever the caller
    /// is (#923): another tenant's row is not there, as for a read of it,
    /// and with no tenant and no system bypass the read is
    /// [`Error::NoTenant`], as any read is.
    pub(crate) async fn require_tenant_reach(
        &self,
        key: &Value,
        write: impl Into<AudienceNeed>,
    ) -> Result<(), Error> {
        if !self.plan.kept(self.table) && !self.table.tenant_scoped {
            return Ok(());
        }
        self.reached(key, write.into(), false).await
    }

    /// Reads the live row whose key is `key` as [`Plan::reach`] finds it,
    /// in the active tenant and within the caller's reach, and is not
    /// found when there is none, or on a table with levels the refusal of
    /// the level the caller lacks on a row it reads. `include_deleted`
    /// reads a deleted row too, which a restore writes (#1360).
    async fn reached(
        &self,
        key: &Value,
        need: AudienceNeed,
        include_deleted: bool,
    ) -> Result<(), Error> {
        let read = self.plan.reach(key, need, include_deleted)?;
        if self.finds(self.table, &read).await? {
            return Ok(());
        }
        let level = self
            .table
            .audience
            .as_ref()
            .filter(|_| self.plan.session.access.is_some())
            .and_then(|audience| audience.needed_level(need))
            .map(|level| level.level);
        match level {
            Some(level)
                if level != AudienceLevel::Read
                    && self
                        .finds(self.table, &self.plan.reach(key, false, include_deleted)?)
                        .await? =>
            {
                Err(lacks_level(&self.table.name, key, level))
            }
            _ => Err(self.not_found(key)),
        }
    }

    /// Whether `statement` reads a row of `table`.
    async fn finds(&self, table: &Table, statement: &Statement) -> Result<bool, Error> {
        self.plan.session.traced(&statement.sql);
        Ok(!self.client.rows(table, statement, 0).await?.is_empty())
    }

    /// Holds a write of rows that name a row to inherit an audience from to
    /// the callers who may write that row: a create, and an update that
    /// moves a row. A parent the caller does not see is the
    /// [`Error::ParentNotFound`] of one that is not there; one it sees and
    /// may not write, on a table with levels, the refusal of the level.
    async fn require_parents(&self, rows: &[Values]) -> Result<(), Error> {
        let Some(parent) = self
            .table
            .audience
            .as_ref()
            .and_then(|audience| audience.parent.as_ref())
            .filter(|_| self.plan.session.access.is_some())
        else {
            return Ok(());
        };
        let mut keys: Vec<&Value> = Vec::new();
        for key in rows.iter().filter_map(|row| row.get(&parent.member)) {
            if !key.is_null() && key.as_str() != Some("") && !keys.contains(&key) {
                keys.push(key);
            }
        }
        if keys.is_empty() {
            return Ok(());
        }
        let target = self.plan.definition.table(&parent.table)?;
        for key in keys {
            if self
                .parent_admits(target, parent, key, AudienceNeed::Write)
                .await?
            {
                continue;
            }
            let level = target
                .audience
                .as_ref()
                .and_then(|audience| audience.needed_level(AudienceNeed::Write))
                .map(|level| level.level);
            if let Some(level) = level {
                if self
                    .parent_admits(target, parent, key, AudienceNeed::Read)
                    .await?
                {
                    return Err(lacks_level(&target.name, key, level));
                }
            }
            return Err(Error::ParentNotFound {
                member: parent.member.clone(),
                table: target.name.clone(),
                message: format!("{} {} not found", target.name, text_of(key)),
            });
        }
        Ok(())
    }

    /// Whether the audience of the row of `target` whose key is `key` admits
    /// the caller to `need`; every row of a table without one does.
    async fn parent_admits(
        &self,
        target: &Table,
        parent: &AudienceParent,
        key: &Value,
        need: AudienceNeed,
    ) -> Result<bool, Error> {
        match self.plan.parent_reach(target, &parent.member, key, need)? {
            Some(read) => self.finds(target, &read).await,
            None => Ok(true),
        }
    }

    /// Holds an update of the row whose key is `key`, `change` its members
    /// by name, to what its audience asks beside writing the row: a move
    /// under another row to inherit from needs that row
    /// ([`Self::require_parents`]), and on a table with levels (#1324) a
    /// change of whom the row is shared with needs its owner, or a caller
    /// who holds the permission the `@audience` names. A member given the
    /// value it holds changes nothing, so a client that writes back a row
    /// it read is held to neither.
    pub(crate) async fn require_change(&self, key: &Value, change: &Values) -> Result<(), Error> {
        self.require_change_of(key, change, false).await
    }

    /// [`Self::require_change`], with `include_deleted` of a deleted row
    /// too, which a restore changes (#1360).
    async fn require_change_of(
        &self,
        key: &Value,
        change: &Values,
        include_deleted: bool,
    ) -> Result<(), Error> {
        let Some(audience) = self
            .table
            .audience
            .as_ref()
            .filter(|_| self.plan.session.access.is_some())
        else {
            return Ok(());
        };
        if let Some(parent) = &audience.parent {
            let moved = change
                .get(&parent.member)
                .is_some_and(|value| !value.is_null());
            if moved {
                let read = self.plan.holds_values(
                    key,
                    change,
                    &[&parent.member],
                    None,
                    include_deleted,
                )?;
                if !self.finds(self.table, &read).await? {
                    self.require_parents(std::slice::from_ref(change)).await?;
                }
            }
        }
        let Some(sharing) = &audience.sharing else {
            return Ok(());
        };
        let shared = shared_members(sharing, change);
        if shared.is_empty() || self.shares_any(sharing) {
            return Ok(());
        }
        let read =
            self.plan
                .holds_values(key, change, &shared, Some(&sharing.owner), include_deleted)?;
        if self.finds(self.table, &read).await? {
            return Ok(());
        }
        Err(Error::AccessRefused {
            message: format!("{} {}: {}", self.table.name, text_of(key), sharing.rule()),
            needs: Some("share"),
        })
    }

    /// Holds the caller to who may change whom the row whose key is `key` is
    /// shared with, where nothing is changed yet (#1360): a link and an
    /// invitation share a row as a change of its audience does. A row the
    /// caller does not see is not found, one it sees and may not write is
    /// refused at the level it lacks, and on a table with levels the rest is
    /// what [`Self::require_change`] asks. `include_deleted` asks it of a row
    /// in the trash too, whose links and invitations are listed and revoked.
    pub(crate) async fn require_share(
        &self,
        key: &Value,
        include_deleted: bool,
    ) -> Result<(), Error> {
        if self.plan.kept(self.table) || self.table.tenant_scoped {
            self.reached(key, true.into(), include_deleted).await?;
        }
        let Some(sharing) = self
            .table
            .audience
            .as_ref()
            .and_then(|audience| audience.sharing.as_ref())
            .filter(|_| self.plan.session.access.is_some())
        else {
            return Ok(());
        };
        if self.shares_any(sharing) {
            return Ok(());
        }
        let read = self.plan.holds_values(
            key,
            &Values::new(),
            &[],
            Some(&sharing.owner),
            include_deleted,
        )?;
        if self.finds(self.table, &read).await? {
            return Ok(());
        }
        Err(Error::AccessRefused {
            message: format!("{} {}: {}", self.table.name, text_of(key), sharing.rule()),
            needs: Some("share"),
        })
    }

    /// What the caller may do with the live row whose key is `key` (#1400):
    /// the last of the table's levels it holds on it, and whether it may
    /// change whom the row is shared with. A row it does not see is not
    /// found, and a share link alone writes no row, whatever level its lists
    /// give it.
    pub(crate) async fn access(&self, key: &Value) -> Result<RowAccess, Error> {
        let levels = self
            .table
            .audience
            .as_ref()
            .map_or(&[][..], |audience| &audience.levels[..]);
        let last = levels.last().map(|last| last.level).ok_or_else(|| {
            Error::Definition(format!(
                "{}'s @audience lists no levels (#1400): generate the database's types again",
                self.table.name
            ))
        })?;
        let alone = self
            .plan
            .session
            .access
            .as_ref()
            .is_some_and(AccessCaller::is_link);
        for listed in levels.iter().rev() {
            let level = listed.level;
            if alone && level == AudienceLevel::Edit {
                continue;
            }
            match self.require_tenant_reach(key, level).await {
                Err(Error::AccessRefused { .. }) => continue,
                held => held?,
            }
            let shares = level == last
                && !alone
                && match self.require_share(key, false).await {
                    Err(Error::AccessRefused { .. }) => false,
                    may => may.map(|()| true)?,
                };
            return Ok(RowAccess { level, shares });
        }
        Err(self.not_found(key))
    }

    /// Whether the caller holds the permission that lets it change whom any
    /// row is shared with.
    fn shares_any(&self, sharing: &AudienceSharing) -> bool {
        sharing
            .permission
            .as_ref()
            .is_some_and(|permission| self.plan.session.caller().holds(permission))
    }

    /// Holds an update of many rows to what the table's audience asks of
    /// one ([`Self::require_change`]): the row it moves them under is one
    /// the caller may write, and a change of whom they are shared with
    /// needs the permission to share any, since they may have many owners.
    async fn require_change_of_many(&self, update: &Values) -> Result<(), Error> {
        self.require_parents(std::slice::from_ref(update)).await?;
        let Some(sharing) = self
            .table
            .audience
            .as_ref()
            .and_then(|audience| audience.sharing.as_ref())
            .filter(|_| self.plan.session.access.is_some())
        else {
            return Ok(());
        };
        if shared_members(sharing, update).is_empty() || self.shares_any(sharing) {
            return Ok(());
        }
        Err(Error::AccessRefused {
            message: format!(
                "{}: {}; an update_many that does needs the permission, or update each row by its key",
                self.table.name,
                sharing.rule()
            ),
            needs: Some("share"),
        })
    }

    /// Holds a proposal of Revisions to what an update of its fields asks of
    /// the row's audience ([`Self::require_change`]): its approval writes
    /// them, whoever settles it, so who may propose them is asked here.
    async fn require_proposal(
        &self,
        member: &str,
        operation: &str,
        key: &Value,
        params: &Value,
    ) -> Result<(), Error> {
        let proposes = operation == "propose"
            && self
                .table
                .behaviors
                .as_ref()
                .is_some_and(|behaviors| behaviors.proposals.as_deref() == Some(member));
        match params.get("patch") {
            Some(Value::Object(patch)) if proposes => self.require_change(key, patch).await,
            _ => Ok(()),
        }
    }

    /// Refuses a row a party or an agent run created that its grants do
    /// not reach (D156), which the caller's transaction then rolls back.
    async fn require_created_reach(&self, row: &Values) -> Result<(), Error> {
        let grants = self
            .plan
            .session
            .access
            .as_ref()
            .is_some_and(|sees| sees.grants.is_some());
        if !grants {
            return Ok(());
        }
        let key = row.get(&self.table.key).cloned().unwrap_or(Value::Null);
        match self.require_reach(&key, true).await {
            Err(Error::NotFound(_) | Error::AccessRefused { .. }) => Err(self.unreached()),
            other => other,
        }
    }

    /// [`Self::require_created_reach`] of a batch create's rows: one read
    /// per REACH_BATCH of their keys (`key IN (...)` and the caller's
    /// access), not one per row, and the same refusal when any row is
    /// not reached.
    async fn require_created_reach_many(&self, rows: &[Values]) -> Result<(), Error> {
        const REACH_BATCH: usize = 500;
        let grants = self
            .plan
            .session
            .access
            .as_ref()
            .is_some_and(|sees| sees.grants.is_some());
        if !grants {
            return Ok(());
        }
        let keys: Vec<Value> = rows
            .iter()
            .map(|row| row.get(&self.table.key).cloned().unwrap_or(Value::Null))
            .collect();
        for chunk in keys.chunks(REACH_BATCH) {
            let reached: std::collections::HashSet<String> = self
                .rows(&self.plan.reach_many(chunk, true)?, 0)
                .await?
                .iter()
                .map(|(row, _)| row.get(&self.table.key).unwrap_or(&Value::Null).to_string())
                .collect();
            if chunk.iter().any(|key| !reached.contains(&key.to_string())) {
                return Err(self.unreached());
            }
        }
        Ok(())
    }

    fn unreached(&self) -> Error {
        Error::AccessRefused {
            message: format!(
                "{}: the row is not one the caller's grants reach",
                self.table.name
            ),
            needs: None,
        }
    }

    /// Refuses an upsert, `upsert_one` or `upsert_many`, of a table whose
    /// reads keep to a caller (D156): its update could reach a row the
    /// caller does not see.
    fn refuse_held_upsert(&self, method: &str) -> Result<(), Error> {
        if self.plan.kept(self.table) {
            return Err(Error::Definition(format!(
                "{method} of {}: the table's rows keep to the operation's caller (D156), and an upsert's update could reach a row the caller does not see; create and update the row by its key",
                self.table.name
            )));
        }
        Ok(())
    }

    fn conformance_tenant_label(&self) -> Option<String> {
        self.plan
            .session
            .tenant
            .as_ref()
            .map(|t| t.tenant_id().to_owned())
            .or_else(|| {
                crate::conformance::current_state().and_then(|st| st.snapshot().resolved_tenant)
            })
    }

    fn record_conformance_read(&self, rows: &[Values]) {
        if crate::conformance::current_state().is_none() {
            return;
        }
        if !self.table.tenant_scoped && self.table.audience.is_none() {
            return;
        }
        let tenant_label = if self.table.tenant_scoped {
            self.conformance_tenant_label()
        } else {
            None
        };
        let row_labels: Vec<crate::conformance::RowLabel> = rows
            .iter()
            .map(|row| crate::conformance::RowLabel {
                row_id: row.get(&self.table.key).map(text_of).unwrap_or_default(),
                tenant_label: tenant_label.clone(),
                effective_audience_ok: true,
            })
            .collect();
        let count = row_labels.len();
        crate::conformance::record_action(crate::conformance::TraceAction::AudienceRead {
            table: self.table.name.clone(),
            row_labels,
            count,
        });
    }

    fn record_conformance_write(&self, row_id: String, kind: &str) {
        if crate::conformance::current_state().is_none() {
            return;
        }
        if !self.table.tenant_scoped
            && self.table.audience.is_none()
            && self.table.fences.is_empty()
            && self.table.state_machines.is_empty()
        {
            return;
        }
        let tenant_label = if self.table.tenant_scoped {
            self.conformance_tenant_label()
        } else {
            None
        };
        crate::conformance::record_action(crate::conformance::TraceAction::WriteRow {
            table: self.table.name.clone(),
            row_id,
            tenant_label,
            claimed_tenant: None,
            created_or_updated: kind.to_owned(),
        });
    }

    fn record_conformance_update(
        &self,
        row_id: &str,
        prev_row: Option<&Values>,
        next_row: Option<&Values>,
        update: &Values,
        options: &WriteOptions,
        accepted: bool,
    ) {
        if crate::conformance::current_state().is_none() {
            return;
        }
        for field in &self.table.state_machines {
            if let Some(to_val) = update.get(field) {
                let from_state = prev_row
                    .and_then(|r| r.get(field))
                    .filter(|v| !v.is_null())
                    .map(text_of)
                    .unwrap_or_default();
                let to_state = next_row.and_then(|r| r.get(field)).unwrap_or(to_val);
                let to_str = if to_state.is_null() {
                    String::new()
                } else {
                    text_of(to_state)
                };
                crate::conformance::record_action(
                    crate::conformance::TraceAction::StateMachineTransition {
                        table: self.table.name.clone(),
                        row_id: row_id.to_owned(),
                        field: field.clone(),
                        from_state,
                        to_state: to_str,
                        accepted,
                    },
                );
            }
        }
        let mut recorded_fences = std::collections::HashSet::new();
        for (field, expected) in &options.expected_fences {
            recorded_fences.insert(field.clone());
            let next_val = if accepted {
                next_row
                    .and_then(|r| r.get(field))
                    .and_then(Value::as_i64)
                    .unwrap_or(*expected + 1)
            } else {
                *expected
            };
            crate::conformance::record_action(crate::conformance::TraceAction::FenceAdvance {
                table: self.table.name.clone(),
                row_id: row_id.to_owned(),
                field: field.clone(),
                prev_value: *expected,
                next_value: next_val,
                accepted,
            });
        }
        if accepted {
            if let (Some(prev), Some(next)) = (prev_row, next_row) {
                for fence in &self.table.fences {
                    let field = if fence.field.is_empty() {
                        fence.column.trim_matches('"')
                    } else {
                        fence.field.as_str()
                    };
                    if recorded_fences.contains(field) {
                        continue;
                    }
                    let prev_val = prev.get(field).and_then(Value::as_i64).unwrap_or(0);
                    let next_val = next.get(field).and_then(Value::as_i64).unwrap_or(prev_val);
                    if next_val != prev_val {
                        crate::conformance::record_action(
                            crate::conformance::TraceAction::FenceAdvance {
                                table: self.table.name.clone(),
                                row_id: row_id.to_owned(),
                                field: field.to_owned(),
                                prev_value: prev_val,
                                next_value: next_val,
                                accepted: true,
                            },
                        );
                    }
                }
            }
        }
    }

    pub(crate) async fn find_one(
        &self,
        filter: Option<&Values>,
        options: &FindOptions,
    ) -> Result<Option<Values>, Error> {
        self.read_one(&self.plan.find_one(filter, options)?).await
    }

    // Keep a large member (notably a run transcript) out of the query,
    // the wire response and the decoded row. Use only schema identifiers.
    #[cfg(any(feature = "postgres", feature = "sqlite"))]
    async fn projected(
        &self,
        filter: Option<&Values>,
        options: &FindOptions,
        excluded: &str,
        read: Projection,
    ) -> Result<Found<Values>, Error> {
        let columns: Vec<_> = self
            .table
            .columns
            .iter()
            .filter(|col| col.name != excluded)
            .collect();
        if columns.is_empty() || excluded == self.table.key {
            return Err(Error::Definition(format!(
                "a projection of {} must include its key",
                self.table.name
            )));
        }
        let projection = columns
            .iter()
            .map(|c| {
                if c.qualified.is_empty() {
                    format!("{}.{}", self.table.table, c.column)
                } else {
                    c.qualified.clone()
                }
            })
            .collect::<Vec<_>>()
            .join(", ");
        let (total, read) = if let Projection::One { lock } = read {
            let mut read = self
                .plan
                .find_one_columns(filter, options, Some(&projection))?;
            if lock && self.plan.definition.dialect == Dialect::Postgres {
                read.sql.push_str(" FOR UPDATE");
            }
            (None, read)
        } else {
            let (count, read) = self.plan.find_many_columns(filter, options, &projection)?;
            let total = match count {
                Some(count) => Some(self.count(&count).await?),
                None => None,
            };
            (total, read)
        };
        self.plan.session.traced(&read.sql);
        let cells = self.client.cells(self.table, &read, &columns).await?;
        let rows = cells
            .into_iter()
            .map(|row| {
                let values = columns.iter().map(|c| c.name.clone()).zip(row).collect();
                self.plan.open(values)
            })
            .collect::<Result<Vec<_>, Error>>()?;
        self.record_conformance_read(&rows);
        Ok(Found { rows, total })
    }

    #[cfg(any(feature = "postgres", feature = "sqlite"))]
    pub(crate) async fn find_one_excluding(
        &self,
        filter: Option<&Values>,
        options: &FindOptions,
        excluded: &str,
        lock: bool,
    ) -> Result<Option<Values>, Error> {
        Ok(self
            .projected(filter, options, excluded, Projection::One { lock })
            .await?
            .rows
            .into_iter()
            .next())
    }

    #[cfg(any(feature = "postgres", feature = "sqlite"))]
    pub(crate) async fn find_many_excluding(
        &self,
        filter: Option<&Values>,
        options: &FindOptions,
        excluded: &str,
    ) -> Result<Found<Values>, Error> {
        self.projected(filter, options, excluded, Projection::Many)
            .await
    }

    pub(crate) async fn read_one(&self, statement: &Statement) -> Result<Option<Values>, Error> {
        let rows = self.query(statement).await?;
        self.record_conformance_read(&rows);
        Ok(rows.into_iter().next())
    }

    pub(crate) async fn find_many(
        &self,
        filter: Option<&Values>,
        options: &FindOptions,
    ) -> Result<Found<Values>, Error> {
        // The count first, as the Go ORM runs it, unless the options skip
        // it (D89).
        let (count, read) = self.plan.find_many(filter, options)?;
        let total = match count {
            Some(count) => Some(self.count(&count).await?),
            None => None,
        };
        let rows = self.query(&read).await?;
        self.record_conformance_read(&rows);
        Ok(Found { rows, total })
    }

    /// Reads the live target rows of a one-to-many or `@manyToMany` relation
    /// for each key in `keys`, grouped by canonical owner key text (D107).
    /// Soft-deleted targets, tenant scoping, access control, and decryption
    /// are enforced through the target table's repository; join-table reads
    /// are bounded by `definition.many_limit` (`sqlutil.ManyLimit`).
    pub(crate) async fn read_many(
        &self,
        relation: &str,
        keys: &[Value],
    ) -> Result<BTreeMap<String, Vec<Values>>, Error> {
        let many = self
            .table
            .many
            .iter()
            .find(|entry| entry.name == relation)
            .ok_or_else(|| {
                Error::Invalid(format!(
                    "{} has no one-to-many or many-to-many relation {relation}",
                    self.table.name
                ))
            })?;
        let target = self.plan.definition.table(&many.target)?;
        let owner_key_col = self.table.key_column();
        let target_key_col = target.key_column();

        let mut grouped: BTreeMap<String, Vec<Values>> = BTreeMap::new();
        let mut unique_keys: Vec<Value> = Vec::new();
        for key in keys {
            let Some(text) = key_text(owner_key_col, key) else {
                continue;
            };
            if grouped.contains_key(&text) {
                continue;
            }
            grouped.insert(text, Vec::new());
            unique_keys.push(key.clone());
        }
        if unique_keys.is_empty() {
            return Ok(grouped);
        }

        let target_runner = Runner {
            plan: Plan {
                definition: self.plan.definition,
                table: target,
                session: self.plan.session,
            },
            table: target,
            client: self.client,
        };

        if let Some(join) = &many.join {
            let stmt = self.plan.join_pairs(join, target, &unique_keys)?;
            let raw_pairs = self
                .client
                .cells(self.table, &stmt, &[owner_key_col, target_key_col])
                .await?;
            let mut pairs: Vec<(String, String)> = Vec::with_capacity(raw_pairs.len());
            let mut seen_targets: HashSet<String> = HashSet::new();
            let mut target_keys: Vec<Value> = Vec::new();
            for pair in raw_pairs {
                if pair.len() < 2 {
                    continue;
                }
                let Some(owner_text) = key_text(owner_key_col, &pair[0]) else {
                    continue;
                };
                let Some(target_text) = key_text(target_key_col, &pair[1]) else {
                    continue;
                };
                if seen_targets.insert(target_text.clone()) {
                    target_keys.push(pair[1].clone());
                }
                pairs.push((owner_text, target_text));
            }
            if target_keys.is_empty() {
                return Ok(grouped);
            }
            let mut in_op = serde_json::Map::new();
            in_op.insert("in".to_owned(), Value::Array(target_keys.clone()));
            let mut filter = Values::new();
            filter.insert(target.key.clone(), Value::Object(in_op));
            let limit = u32::try_from(target_keys.len()).unwrap_or(u32::MAX);
            let found = target_runner
                .find_many(
                    Some(&filter),
                    &FindOptions {
                        limit: Some(limit),
                        skip_count: true,
                        ..FindOptions::default()
                    },
                )
                .await?;
            let mut by_id: HashMap<String, Values> = HashMap::with_capacity(found.rows.len());
            for row in found.rows {
                if let Some(id_text) = row_key_text(&[target_key_col], &row) {
                    by_id.insert(id_text, row);
                }
            }
            for (owner_text, target_text) in pairs {
                if let Some(row) = by_id.get(&target_text) {
                    grouped.entry(owner_text).or_default().push(row.clone());
                }
            }
            return Ok(grouped);
        }

        let fk_col = target.column(&many.column).ok_or_else(|| {
            Error::Definition(format!(
                "{}'s relation {} reads {}, which {} has no column of",
                self.table.name, many.name, many.column, target.name
            ))
        })?;
        let mut in_op = serde_json::Map::new();
        in_op.insert("in".to_owned(), Value::Array(unique_keys));
        let mut filter = Values::new();
        filter.insert(many.column.clone(), Value::Object(in_op));
        let limit =
            u32::try_from(self.plan.definition.many_limit.unwrap_or(1_000_000)).unwrap_or(u32::MAX);
        let found = target_runner
            .find_many(
                Some(&filter),
                &FindOptions {
                    limit: Some(limit),
                    skip_count: true,
                    ..FindOptions::default()
                },
            )
            .await?;
        for row in found.rows {
            if let Some(owner_text) = row_key_text(&[fk_col], &row) {
                grouped.entry(owner_text).or_default().push(row);
            }
        }
        Ok(grouped)
    }

    /// How many live rows `filter` finds, read with no row's value: what a
    /// check of a row's state reads without its encrypted fields' keys.
    pub(crate) async fn count_of(&self, filter: Option<&Values>) -> Result<u64, Error> {
        match self.plan.find_many(filter, &FindOptions::default())? {
            (Some(count), _) => self.count(&count).await,
            (None, _) => Err(Error::Definition(format!(
                "{}: find_many wrote no count",
                self.table.name
            ))),
        }
    }

    pub(crate) async fn find_page(
        &self,
        filter: Option<&Values>,
        options: &PageOptions,
    ) -> Result<RowPage<Values>, Error> {
        let page = self.plan.find_page(filter, options)?;
        let mut rows = self.query(&page.statement).await?;
        if rows.is_empty() {
            if let Some(exists) = &page.key_exists {
                if self.count(exists).await? == 0 {
                    return Err(Error::PageKey(format!(
                        "no {} row has the key's {}",
                        self.table.name, self.table.key
                    )));
                }
            }
        }
        let more = rows.len() > page.limit;
        rows.truncate(page.limit);
        let next = match rows.last() {
            Some(last) if more => last.get(&self.table.key).cloned(),
            _ => None,
        };
        Ok(RowPage { rows, next })
    }

    pub(crate) async fn create_one(&self, input: &Values) -> Result<Values, Error> {
        self.create_one_with(input, &CreateOptions::default()).await
    }

    // create_one_with is create_one with each use's create parameters, by
    // its member, which the core's command takes by use id (#729).
    pub(crate) async fn create_one_with(
        &self,
        input: &Values,
        options: &CreateOptions,
    ) -> Result<Values, Error> {
        self.refuse_write("create a row", std::slice::from_ref(input))?;
        self.require_parents(std::slice::from_ref(input)).await?;
        self.create_checked(input, options).await
    }

    /// [`Self::create_one_with`] of a row under a parent the caller may
    /// write ([`Self::require_parents`]).
    async fn create_checked(
        &self,
        input: &Values,
        options: &CreateOptions,
    ) -> Result<Values, Error> {
        let created = if let Some(behaviors) = &self.table.behaviors {
            let mut create = self.plan.core_create(input)?;
            for (member, entry) in &options.behaviors {
                let Some(id) = behaviors.creates.get(member) else {
                    return Err(Error::Invalid(format!(
                        "create {}: behaviors.{member}: no behavior of {} takes create parameters under {member} (its members: {})",
                        self.table.name,
                        self.table.name,
                        behaviors.creates.keys().cloned().collect::<Vec<_>>().join(", ")
                    )));
                };
                create.params.insert(id.clone(), entry.clone());
            }
            let key = self.client.core_create(create).await?;
            self.read_back(&Value::String(key)).await?
        } else {
            if !options.behaviors.is_empty() {
                return Err(Error::Invalid(format!(
                    "create {}: behaviors are a behavior table's create parameters (#729), and {} composes none",
                    self.table.name, self.table.name
                )));
            }
            let statement = self.plan.create_one(input)?;
            self.query(&statement)
                .await?
                .into_iter()
                .next()
                .ok_or_else(|| {
                    Error::Database(format!("{}: the insert returned no row", self.table.name))
                })?
        };
        self.require_created_reach(&created).await?;
        if self.table.behaviors.is_none() {
            self.wake_search();
        }
        let created_id = created
            .get(&self.table.key)
            .map(text_of)
            .unwrap_or_default();
        self.record_conformance_write(created_id, "created");
        Ok(created)
    }

    /// Runs `work` atomically: inside a savepoint when already in a
    /// transaction (or on SQLite, where `SAVEPOINT` starts an implicit
    /// transaction), or inside `BEGIN` / `COMMIT` on Postgres outside one.
    async fn run_atomically<T>(
        &self,
        name: &str,
        work: impl Future<Output = Result<T, Error>>,
    ) -> Result<T, Error> {
        let stmt = |sql: String| Statement {
            sql,
            args: Vec::new(),
        };
        let savepoint = stmt(format!("SAVEPOINT {name}"));
        match self.client.execute(self.table, &savepoint).await {
            Ok(_) => match work.await {
                Ok(value) => {
                    self.client
                        .execute(self.table, &stmt(format!("RELEASE SAVEPOINT {name}")))
                        .await?;
                    Ok(value)
                }
                Err(err) => {
                    let _ = self
                        .client
                        .execute(self.table, &stmt(format!("ROLLBACK TO SAVEPOINT {name}")))
                        .await;
                    let _ = self
                        .client
                        .execute(self.table, &stmt(format!("RELEASE SAVEPOINT {name}")))
                        .await;
                    Err(err)
                }
            },
            Err(err)
                if self.plan.definition.dialect == Dialect::Postgres
                    && matches!(
                        &err,
                        Error::Database(message)
                            if message.contains("in transaction")
                                || message.contains("25P01")
                                || message.contains("SAVEPOINT")
                    ) =>
            {
                self.client
                    .execute(self.table, &stmt("BEGIN".to_owned()))
                    .await?;
                match work.await {
                    Ok(value) => {
                        self.client
                            .execute(self.table, &stmt("COMMIT".to_owned()))
                            .await?;
                        Ok(value)
                    }
                    Err(err) => {
                        let _ = self
                            .client
                            .execute(self.table, &stmt("ROLLBACK".to_owned()))
                            .await;
                        Err(err)
                    }
                }
            }
            Err(err) => Err(err),
        }
    }

    pub(crate) async fn create_many(&self, inputs: &[Values]) -> Result<Vec<Values>, Error> {
        self.refuse_write("create a row", inputs)?;
        self.require_parents(inputs).await?;
        if self.table.behaviors.is_some() {
            // Each row a create of the core's, in order.
            let mut rows = Vec::with_capacity(inputs.len());
            for input in inputs {
                rows.push(
                    self.create_checked(input, &CreateOptions::default())
                        .await?,
                );
            }
            return Ok(rows);
        }
        if inputs.is_empty() {
            return Ok(Vec::new());
        }
        let statements = self.plan.create_many(inputs)?;
        let rows = if statements.len() > 1 {
            self.run_atomically("create_many", async {
                let mut rows = Vec::with_capacity(inputs.len());
                for statement in &statements {
                    rows.extend(self.query(statement).await?);
                }
                self.require_created_reach_many(&rows).await?;
                Ok(rows)
            })
            .await?
        } else {
            let mut rows = Vec::with_capacity(inputs.len());
            for statement in &statements {
                rows.extend(self.query(statement).await?);
            }
            self.require_created_reach_many(&rows).await?;
            rows
        };
        if !rows.is_empty() {
            self.wake_search();
        }
        Ok(rows)
    }

    pub(crate) async fn update_one(
        &self,
        key: &Value,
        update: &Values,
        options: &WriteOptions,
    ) -> Result<Values, Error> {
        self.refuse_write("update a row", std::slice::from_ref(update))?;
        if self.table.behaviors.is_some() {
            // A row the caller may not write is not there (D156), and
            // neither is another tenant's, which the core's update reads by
            // its key (#923).
            self.require_tenant_reach(key, true).await?;
            self.require_change(key, update).await?;
            let core = self.plan.core_update(key, update, options)?;
            if !options.expected_fences.is_empty() {
                let expected_fences = self.plan.resolve_expected_fences(options, update)?;
                let cols: Vec<&Column> = expected_fences.iter().map(|(_, col, _)| *col).collect();
                let read = self.plan.fence_read(key, &cols)?;
                self.plan.session.traced(&read.sql);
                let rows = self.client.cells(self.table, &read, &cols).await?;
                let Some(cells) = rows.into_iter().next() else {
                    return Err(self.not_found(key));
                };
                for ((fence, col, expected), cell) in expected_fences.iter().zip(cells.iter()) {
                    let stored = cell.as_i64().ok_or_else(|| {
                        Error::Definition(format!(
                            "{}.{}: expected integer fence value, got {cell}",
                            self.table.name, col.name
                        ))
                    })?;
                    if stored != *expected {
                        let label = if fence.field.is_empty() {
                            col.name.as_str()
                        } else {
                            fence.field.as_str()
                        };
                        return Err(Error::VersionConflict(format!(
                            "{} {} {label} is {stored}, not {expected}",
                            self.table.name,
                            text_of(key)
                        )));
                    }
                }
            }
            self.client
                .core_update(core)
                .await
                .map_err(|err| self.core_miss(err, key))?;
            return self.read_back(key).await;
        }
        // A row the caller may not write is not there (D156).
        self.require_reach(key, true).await?;
        self.require_change(key, update).await?;
        self.plan.refuse_preconditions(options)?;
        match self.plan.update_one(key, update, options)? {
            UpdatePlan::ReadOnly {
                read,
                expected_fences,
            } => {
                let Some(row) = self.query(&read).await?.into_iter().next() else {
                    return Err(self.not_found(key));
                };
                check_row_fences(
                    self.table,
                    key,
                    &row,
                    options.expected_version,
                    &expected_fences,
                )?;
                Ok(row)
            }
            UpdatePlan::Execute {
                statement,
                list_ops,
                only_list_ops,
                expected_fences,
            } if list_ops.is_empty() => {
                let _ = (only_list_ops, expected_fences);
                let tracing_active = crate::conformance::current_state().is_some();
                let prev_row = if tracing_active
                    && (!self.table.state_machines.is_empty() || !self.table.fences.is_empty())
                {
                    let mut filter = Values::new();
                    let mut eq = Values::new();
                    eq.insert("eq".to_owned(), key.clone());
                    filter.insert(self.table.key.clone(), Value::Object(eq));
                    if let Ok(read_stmt) =
                        self.plan.find_one(Some(&filter), &FindOptions::default())
                    {
                        self.query(&read_stmt)
                            .await
                            .ok()
                            .and_then(|r| r.into_iter().next())
                    } else {
                        None
                    }
                } else {
                    None
                };
                let row_id = text_of(key);
                let rows = match self.query(&statement).await {
                    Ok(r) => r,
                    Err(err) => {
                        if tracing_active {
                            self.record_conformance_update(
                                &row_id,
                                prev_row.as_ref(),
                                None,
                                update,
                                options,
                                false,
                            );
                        }
                        return Err(err);
                    }
                };
                match rows.into_iter().next() {
                    Some(row) => {
                        self.wake_search();
                        if tracing_active {
                            let id_out = row
                                .get(&self.table.key)
                                .map(text_of)
                                .unwrap_or_else(|| row_id.clone());
                            self.record_conformance_update(
                                &id_out,
                                prev_row.as_ref(),
                                Some(&row),
                                update,
                                options,
                                true,
                            );
                            self.record_conformance_write(id_out, "updated");
                        }
                        Ok(row)
                    }
                    None => {
                        let miss_err = self.miss(key, options).await?;
                        if tracing_active && matches!(miss_err, Error::VersionConflict(_)) {
                            self.record_conformance_update(
                                &row_id,
                                prev_row.as_ref(),
                                None,
                                update,
                                options,
                                false,
                            );
                        }
                        Err(miss_err)
                    }
                }
            }
            UpdatePlan::Execute {
                statement,
                list_ops,
                only_list_ops,
                expected_fences,
            } => {
                self.run_list_update(
                    key,
                    options,
                    &statement,
                    &list_ops,
                    only_list_ops,
                    &expected_fences,
                )
                .await
            }
        }
    }

    /// Executes a plain-table `UPDATE ... RETURNING` that carries one or more
    /// concurrent-safe ID-list deltas (#814), disambiguating 0-row outcomes
    /// between missing rows, version/fence conflicts, `max` limit violations,
    /// and idempotent no-ops.
    async fn run_list_update(
        &self,
        key: &Value,
        options: &WriteOptions,
        statement: &Statement,
        list_ops: &[PlannedListOp],
        only_list_ops: bool,
        expected_fences: &[(&Fence, &Column, i64)],
    ) -> Result<Values, Error> {
        for _ in 0..3 {
            let rows = self.query(statement).await?;
            if let Some(row) = rows.into_iter().next() {
                self.wake_search();
                return Ok(row);
            }
            let Some(row) = self
                .query(&self.plan.get_one(key)?)
                .await?
                .into_iter()
                .next()
            else {
                return Err(self.not_found(key));
            };
            check_row_fences(
                self.table,
                key,
                &row,
                options.expected_version,
                expected_fences,
            )?;
            let mut any_changed = false;
            let mut mixed_limit: Option<String> = None;
            for op in list_ops {
                let current = row_uuids(&row, &op.name);
                let next = apply_list_delta(&current, &op.add, &op.remove);
                let changed = next != current;
                if changed {
                    any_changed = true;
                }
                if !op.add.is_empty() {
                    if let Some(max) = op.max {
                        if next.len() > max {
                            let message = format!("{} holds at most {max} entries", op.field);
                            if changed {
                                return Err(Error::ListLimit(message));
                            }
                            if mixed_limit.is_none() {
                                mixed_limit = Some(message);
                            }
                        }
                    }
                }
            }
            if only_list_ops && !any_changed {
                return Ok(row);
            }
            if let Some(message) = mixed_limit {
                return Err(Error::ListLimit(message));
            }
        }
        Err(Error::Busy(format!(
            "{} {} changed concurrently during list update",
            self.table.name,
            text_of(key)
        )))
    }

    pub(crate) async fn update_many(
        &self,
        filter: Option<&Values>,
        update: &Values,
    ) -> Result<u64, Error> {
        self.refuse_write("update a row", std::slice::from_ref(update))?;
        // The statement first, which checks the update and the filter
        // whatever the table.
        let statement = self.plan.update_many(filter, update)?;
        self.require_change_of_many(update).await?;
        if self.table.behaviors.is_none() {
            let updated = self.execute(&statement).await?;
            if updated > 0 {
                self.wake_search();
            }
            return Ok(updated);
        }
        // A table that composes behaviors: the core's update of each live
        // row the filter finds, in the key's order, so each use's guards
        // hold every row (D103, D116). A refusal of any row is the
        // repository's, and the caller's transaction rolls back the rows
        // before it.
        let rows = self.rows(&self.plan.rows_of(filter)?, 0).await?;
        let mut updated = 0;
        for (row, _) in rows {
            let key = row.get(&self.table.key).cloned().unwrap_or(Value::Null);
            self.client
                .core_update(
                    self.plan
                        .core_update(&key, update, &WriteOptions::default())?,
                )
                .await
                .map_err(|err| self.core_miss(err, &key))?;
            updated += 1;
        }
        Ok(updated)
    }

    pub(crate) async fn upsert_one(
        &self,
        input: &Values,
        on: &[&str],
        update: &Values,
        options: UpsertOptions,
    ) -> Result<Upserted<Values>, Error> {
        self.refuse_write("write a row", &[input.clone(), update.clone()])?;
        self.refuse_held_upsert("upsert_one")?;
        if self.table.behaviors.is_some() {
            return self.core_upsert(input, on, update, options).await;
        }
        let plan = self
            .plan
            .upsert_one(input, on, update, options.only_if_changed)?;
        // Postgres's upsert says whether it inserted each row. SQLite's
        // does not: a row held the key before it, or none did, in the one
        // writer's transaction.
        let sqlite = self.plan.definition.dialect == Dialect::Sqlite;
        let existed = match &plan.before {
            Some(before) => !self.rows(before, 0).await?.is_empty(),
            None => false,
        };
        let extra = if sqlite { 0 } else { UPSERT_INSERTED };
        let rows = self.rows(&plan.statement, extra).await?;
        let upserted = match rows.into_iter().next() {
            Some((row, extras)) => {
                let inserted = if sqlite {
                    !existed
                } else {
                    extras.first().and_then(Value::as_bool) == Some(true)
                };
                Upserted {
                    row: self.plan.open(row)?,
                    status: if inserted {
                        UpsertStatus::Inserted
                    } else {
                        UpsertStatus::Updated
                    },
                }
            }
            None if !options.only_if_changed && plan.sets => return Err(self.deleted(on)),
            None => {
                // The row the key holds, which the statement left as it
                // was.
                let held = plan.held.as_ref().ok_or_else(|| self.deleted(on))?;
                let row = self
                    .rows(held, 0)
                    .await?
                    .into_iter()
                    .map(|(row, _)| row)
                    .find(|row| self.live(row))
                    .ok_or_else(|| self.deleted(on))?;
                Upserted {
                    row: self.plan.open(row)?,
                    status: UpsertStatus::Unchanged,
                }
            }
        };
        let result = self.resealed(upserted, update, &plan.sealing).await?;
        if result.status != UpsertStatus::Unchanged {
            self.wake_search();
        }
        Ok(result)
    }

    /// An upsert of many rows (D89, `Plan::upsert_many`), batch by batch in
    /// the caller's transaction, which rolls back the batches before one
    /// that fails: each input's row and what the upsert did with it, in
    /// the inputs' order. A returned row is its input's by the key's
    /// values, and one whose key no input holds, as a key the database
    /// writes, the next input's that sets none. Postgres's upsert says
    /// whether it inserted each row; on SQLite a row whose key no row held
    /// before the batch was inserted. A row the statement did not return
    /// is one it left as it was, only if changed or when the update sets
    /// no field, which is read back by its key, or a deleted one, which is
    /// not found. An encrypted field the update sets is sealed under the
    /// key of each row it updates by a second statement, as `upsert_one`
    /// seals it.
    async fn core_upsert_many(
        &self,
        inputs: &[Values],
        on: &[&str],
        fields: &[&str],
        options: UpsertManyOptions,
    ) -> Result<Vec<Upserted<Values>>, Error> {
        let chosen = self.plan.core_upsert_many(on, fields, options)?;
        if inputs.is_empty() {
            return Ok(Vec::new());
        }
        self.run_atomically("upsert_many", async {
            let mut out = Vec::with_capacity(inputs.len());
            for input in inputs {
                let mut update = Values::new();
                for column in &chosen {
                    let value = match input.get(&column.name) {
                        Some(Value::Null) if column.json_null() => Value::Null,
                        Some(value)
                            if !value.is_null()
                                && !(column.default.is_some() && value.as_str() == Some("")) =>
                        {
                            value.clone()
                        }
                        _ => column.default.clone().unwrap_or(Value::Null),
                    };
                    update.insert(column.name.clone(), value);
                }
                out.push(
                    self.core_upsert(
                        input,
                        on,
                        &update,
                        UpsertOptions {
                            only_if_changed: options.only_if_changed,
                        },
                    )
                    .await?,
                );
            }
            Ok(out)
        })
        .await
    }

    async fn eval_batch_expr_keys<'b>(
        &self,
        expr: &super::plan::ParsedExpressionKey,
        batch: &'b super::plan::UpsertBatch,
    ) -> Result<(Vec<Option<String>>, Vec<usize>, Vec<&'b Vec<super::Bound>>), Error> {
        let mut expr_keys: Vec<Option<String>> = vec![None; batch.inputs.len()];
        let mut keyed_idx = Vec::new();
        let mut keyed_cells = Vec::new();
        for (i, cell) in batch.key_cells.iter().enumerate() {
            if let Some(bounds) = cell {
                keyed_idx.push(i);
                keyed_cells.push(bounds);
            }
        }
        if let Some(eval_stmt) = self
            .plan
            .eval_expr_keys(expr, keyed_cells.iter().copied())?
        {
            let ord_col = Column {
                name: "_ss_ord".to_owned(),
                ..Column::default()
            };
            let key_col = Column {
                name: "_upsert_key".to_owned(),
                ..Column::default()
            };
            self.plan.session.traced(&eval_stmt.sql);
            for row in self
                .client
                .cells(self.table, &eval_stmt, &[&ord_col, &key_col])
                .await?
            {
                if let Some(ord) = row.first().and_then(Value::as_u64) {
                    if let Some(&idx) = keyed_idx.get(ord as usize) {
                        expr_keys[idx] = extra_key_text(row.get(1));
                    }
                }
            }
        }
        Ok((expr_keys, keyed_idx, keyed_cells))
    }

    async fn sqlite_before_expr_keys(
        &self,
        expr: &super::plan::ParsedExpressionKey,
        batch: &super::plan::UpsertBatch,
        on: &[&str],
        expr_keys: &[Option<String>],
        keyed_idx: &[usize],
        keyed_cells: &[&Vec<super::Bound>],
    ) -> Result<HashSet<usize>, Error> {
        let mut seen: HashMap<&str, usize> = HashMap::new();
        let mut active_idx = Vec::new();
        let mut active_cells = Vec::new();
        for (&i, &cells) in keyed_idx.iter().zip(keyed_cells) {
            let Some(text) = expr_keys[i].as_deref() else {
                continue;
            };
            if let Some(&first) = seen.get(text) {
                return Err(super::invalid(format!(
                    "upsert_many of {}: inputs {} and {} of one statement hold one {}, and an upsert changes a row once",
                    self.table.name,
                    batch.inputs[first],
                    batch.inputs[i],
                    on.join(",")
                )));
            }
            seen.insert(text, i);
            active_idx.push(i);
            active_cells.push(cells);
        }
        let mut existed_idx = HashSet::new();
        if let Some(before) = self
            .plan
            .expr_rows_of_keys(expr, active_cells.into_iter())?
        {
            for (_, extras) in self.rows(&before, 1).await? {
                if let Some(ord) = extras.first().and_then(Value::as_u64) {
                    if let Some(&idx) = active_idx.get(ord as usize) {
                        existed_idx.insert(idx);
                    }
                }
            }
        }
        Ok(existed_idx)
    }

    async fn resolve_unreturned_batch(
        &self,
        plan: &super::plan::UpsertManyPlan<'_>,
        batch: &super::plan::UpsertBatch,
        on: &[&str],
        only_if_changed: bool,
        matched: &mut [Option<Upserted<Values>>],
    ) -> Result<(), Error> {
        let left: Vec<usize> = (0..matched.len())
            .filter(|&i| matched[i].is_none())
            .collect();
        if left.is_empty() {
            return Ok(());
        }
        if !only_if_changed && plan.sets {
            return Err(self.deleted(on));
        }
        let mut cells = Vec::with_capacity(left.len());
        for &i in &left {
            cells.push(batch.key_cells[i].as_ref().ok_or_else(|| {
                Error::NotFound(format!(
                    "no {} row holds an unset {}",
                    self.table.name,
                    on.join(",")
                ))
            })?);
        }
        if let Some(expr) = &plan.expr {
            let read = self
                .plan
                .expr_rows_of_keys(expr, cells.into_iter())?
                .ok_or_else(|| self.deleted(on))?;
            let mut held: HashMap<usize, Values> = HashMap::new();
            for (row, extras) in self.rows(&read, 1).await? {
                if let Some(ord) = extras.first().and_then(Value::as_u64) {
                    held.insert(ord as usize, row);
                }
            }
            for (ord, &i) in left.iter().enumerate() {
                let row = held
                    .remove(&ord)
                    .filter(|row| self.live(row))
                    .ok_or_else(|| self.deleted(on))?;
                matched[i] = Some(Upserted {
                    row: self.plan.open(row)?,
                    status: UpsertStatus::Unchanged,
                });
            }
            return Ok(());
        }
        let read = self
            .plan
            .rows_of_keys(plan.key, cells.into_iter())?
            .ok_or_else(|| self.deleted(on))?;
        let mut held: HashMap<String, Values> = HashMap::new();
        for (row, _) in self.rows(&read, 0).await? {
            if let Some(text) = row_key_text(&plan.key_columns, &row) {
                held.insert(text, row);
            }
        }
        for i in left {
            let row = batch.keys[i]
                .as_ref()
                .and_then(|key| held.get(key))
                .filter(|row| self.live(row))
                .cloned()
                .ok_or_else(|| self.deleted(on))?;
            matched[i] = Some(Upserted {
                row: self.plan.open(row)?,
                status: UpsertStatus::Unchanged,
            });
        }
        Ok(())
    }

    async fn apply_reseal_chunks(
        &self,
        matched: &mut [Option<Upserted<Values>>],
        inputs: &[Values],
        batch_inputs: &[usize],
        sealing: &[&Column],
    ) -> Result<(), Error> {
        if sealing.is_empty() {
            return Ok(());
        }
        for chunk in self
            .plan
            .reseal_many(matched, inputs, batch_inputs, sealing)?
        {
            let mut by_key: HashMap<String, Values> = HashMap::new();
            for row in self.query(&chunk.statement).await? {
                let key_str = text_of(row.get(&self.table.key).unwrap_or(&Value::Null));
                by_key.insert(key_str, row);
            }
            for (idx, key_str) in chunk.expected {
                let row = by_key
                    .remove(&key_str)
                    .ok_or_else(|| self.not_found(&Value::String(key_str)))?;
                matched[idx] = Some(Upserted {
                    row,
                    status: UpsertStatus::Updated,
                });
            }
        }
        Ok(())
    }

    #[allow(clippy::too_many_arguments)]
    fn match_returned_rows(
        &self,
        plan: &super::plan::UpsertManyPlan<'_>,
        batch: &super::plan::UpsertBatch,
        on: &[&str],
        sqlite: bool,
        members: &[usize],
        batch_keys: &[Option<String>],
        existed: &HashSet<String>,
        existed_idx: &HashSet<usize>,
        returned: Vec<(Values, Vec<Value>)>,
        matched: &mut [Option<Upserted<Values>>],
    ) -> Result<(), Error> {
        let (mut waiting, mut unkeyed) = build_waiting_queues(members, batch_keys);
        for (row, extras) in returned {
            let text = if plan.expr.is_some() {
                extra_key_text(if sqlite {
                    extras.first()
                } else {
                    extras.get(UPSERT_INSERTED)
                })
            } else {
                row_key_text(&plan.key_columns, &row)
            };
            let i = text
                .as_deref()
                .and_then(|text| waiting.get_mut(text).and_then(VecDeque::pop_front))
                .or_else(|| unkeyed.pop_front())
                .ok_or_else(|| {
                    Error::Database(format!(
                        "upsert_many of {} wrote a row whose {} no input holds",
                        self.table.name,
                        on.join(",")
                    ))
                })?;
            let inserted = if sqlite {
                if plan.expr.is_some() {
                    !existed_idx.contains(&i)
                } else {
                    batch.keys[i]
                        .as_ref()
                        .is_none_or(|key| !existed.contains(key))
                }
            } else {
                extras.first().and_then(Value::as_bool) == Some(true)
            };
            matched[i] = Some(Upserted {
                row: self.plan.open(row)?,
                status: if inserted {
                    UpsertStatus::Inserted
                } else if plan.sets {
                    UpsertStatus::Updated
                } else {
                    UpsertStatus::Unchanged
                },
            });
        }
        Ok(())
    }

    pub(crate) async fn upsert_many(
        &self,
        inputs: &[Values],
        on: &[&str],
        fields: &[&str],
        options: UpsertManyOptions,
    ) -> Result<Vec<Upserted<Values>>, Error> {
        self.refuse_write("write a row", inputs)?;
        self.refuse_held_upsert("upsert_many")?;
        if self.table.behaviors.is_some() {
            return self.core_upsert_many(inputs, on, fields, options).await;
        }
        let plan = self.plan.upsert_many(inputs, on, fields, options)?;
        let sqlite = self.plan.definition.dialect == Dialect::Sqlite;
        let mut results: Vec<Option<Upserted<Values>>> = vec![None; inputs.len()];
        let extra = match (sqlite, plan.expr.is_some()) {
            (true, false) => 0,
            (true, true) => 1,
            (false, false) => UPSERT_INSERTED,
            (false, true) => UPSERT_INSERTED + 1,
        };
        for batch in &plan.batches {
            let mut expr_keys: Vec<Option<String>> = vec![None; batch.inputs.len()];
            let mut expr_evaluated = false;
            let mut existed_idx: HashSet<usize> = HashSet::new();
            let mut existed: HashSet<String> = HashSet::new();
            if let Some(expr) = &plan.expr {
                if sqlite {
                    let (evals, keyed_idx, keyed_cells) =
                        self.eval_batch_expr_keys(expr, batch).await?;
                    expr_keys = evals;
                    expr_evaluated = true;
                    existed_idx = self
                        .sqlite_before_expr_keys(
                            expr,
                            batch,
                            on,
                            &expr_keys,
                            &keyed_idx,
                            &keyed_cells,
                        )
                        .await?;
                }
            } else if let Some(before) = &batch.before {
                existed = self
                    .rows(before, 0)
                    .await?
                    .iter()
                    .filter_map(|(row, _)| row_key_text(&plan.key_columns, row))
                    .collect();
            }
            let mut matched: Vec<Option<Upserted<Values>>> = vec![None; batch.inputs.len()];
            for (statement, members) in &batch.statements {
                let returned = self.rows(statement, extra).await?;
                if let Some(expr) = &plan.expr {
                    if !returned.is_empty() && !expr_evaluated {
                        expr_keys = self.eval_batch_expr_keys(expr, batch).await?.0;
                        expr_evaluated = true;
                    }
                }
                let batch_keys = if plan.expr.is_some() {
                    &expr_keys
                } else {
                    &batch.keys
                };
                self.match_returned_rows(
                    &plan,
                    batch,
                    on,
                    sqlite,
                    members,
                    batch_keys,
                    &existed,
                    &existed_idx,
                    returned,
                    &mut matched,
                )?;
            }
            self.resolve_unreturned_batch(&plan, batch, on, options.only_if_changed, &mut matched)
                .await?;
            self.apply_reseal_chunks(&mut matched, inputs, &batch.inputs, &plan.sealing)
                .await?;
            for (i, upserted) in matched.into_iter().enumerate() {
                results[batch.inputs[i]] = Some(upserted.ok_or_else(|| self.deleted(on))?);
            }
        }
        let out: Vec<Upserted<Values>> = results.into_iter().flatten().collect();
        if out.iter().any(|u| u.status != UpsertStatus::Unchanged) {
            self.wake_search();
        }
        Ok(out)
    }

    pub(crate) async fn delete_one(
        &self,
        key: &Value,
        options: &WriteOptions,
    ) -> Result<(), Error> {
        self.refuse_link("delete a row")?;
        if self.table.behaviors.is_some() {
            self.require_tenant_reach(key, true).await?;
            return self.core_delete(key, options, false).await;
        }
        self.require_reach(key, true).await?;
        self.plan.refuse_preconditions(options)?;
        let delete = self.plan.delete_one(key, options)?;
        let removed = self.execute(&delete.statement).await?;
        self.clear(&delete).await?;
        match removed {
            0 => Err(self.miss(key, options).await?),
            _ => {
                self.wake_search();
                Ok(())
            }
        }
    }

    /// Restores the deleted row whose key is `key` (#1042, #1360) and
    /// answers it: held to what [`Self::delete_one`] is, the row read among
    /// the deleted ones, and `patch`, the own fields it sets in the same
    /// statement, to what [`Self::update_one`] holds it to, a new parent
    /// and a change of whom the row is shared with among it. A key that
    /// holds no deleted row, a live row's among them, is not found.
    pub(crate) async fn restore(
        &self,
        key: &Value,
        patch: &Values,
        options: &WriteOptions,
    ) -> Result<Values, Error> {
        self.refuse_write("restore a row", std::slice::from_ref(patch))?;
        self.plan.deleted_condition("restore")?;
        if self.plan.kept(self.table)
            || (self.table.behaviors.is_some() && self.table.tenant_scoped)
        {
            self.reached(key, AudienceNeed::Write, true).await?;
        }
        self.plan.require_user()?;
        self.require_change_of(key, patch, true).await?;
        if self.table.behaviors.is_some() {
            return self.restore_through_core(key, patch, options).await;
        }
        self.plan.refuse_preconditions(options)?;
        let restore = self.plan.restore_one(key, patch, options)?;
        if let Some(row) = self.query(&restore).await?.into_iter().next() {
            self.wake_search();
            return Ok(row);
        }
        if options.expected_version.is_some() {
            let read = self.plan.deleted_version_of(key)?;
            if self.scalar(&read).await?.is_some() {
                return Err(Error::VersionConflict(format!(
                    "{} {} conflicts with a concurrent write",
                    self.table.name,
                    text_of(key)
                )));
            }
        }
        Err(self.not_deleted(key))
    }

    /// [`Self::restore`] through the core, its caller held to the row, to
    /// an acting user and to `patch`'s audience already (#1360): its uses'
    /// guards run, and the rows its delete took come back as they say. The
    /// core's host wakes the queues of every row that came back, as it does
    /// of every row a delete took.
    async fn restore_through_core(
        &self,
        key: &Value,
        patch: &Values,
        options: &WriteOptions,
    ) -> Result<Values, Error> {
        let restore = self.plan.core_restore(key, patch, options)?;
        self.client
            .core_restore(restore)
            .await
            .map_err(|err| match err {
                Error::Refused(refusal)
                    if refusal.code == "not_found" && self.plan.names(&refusal.message, key) =>
                {
                    self.not_deleted(key)
                }
                other => self.core_miss(other, key),
            })?;
        if let Some(parent) = self.table.audience.as_ref().and_then(|a| a.parent.as_ref()) {
            // The row inherited its audience from a parent it did not come
            // back under, so its caller would lose it: the restore writes
            // nothing.
            self.require_reach(key, false).await.map_err(|err| match err {
                Error::NotFound(_) => Error::AccessRefused {
                    message: format!(
                        "{} {}: restored without a live {}, the caller could not read the row; name one",
                        self.table.name,
                        text_of(key),
                        parent.member
                    ),
                    needs: None,
                },
                other => other,
            })?;
        }
        self.read_back(key).await
    }

    /// The error of a restore of a key that holds no deleted row.
    fn not_deleted(&self, key: &Value) -> Error {
        Error::NotFound(format!(
            "{} {} not found among its deleted rows",
            self.table.name,
            text_of(key)
        ))
    }

    /// Runs `operation` of the behavior under `member` on the row whose
    /// key is `key`, through the core (D103), and answers its result.
    /// Opened for a caller (D156), it runs only on a row the caller may
    /// write, or for an operation that writes nothing, a row the caller
    /// sees, as an update and a read are held: any other row is not found
    /// before the core runs. On a table with levels (#1324) it asks the
    /// level the build gives it, and a proposal of Revisions what an update
    /// of its fields would. A `@tenantScoped` table's row is its tenant's
    /// (#923): another tenant's is not found in the same words.
    pub(crate) async fn operation(
        &self,
        member: &str,
        operation: &str,
        key: &Value,
        params: &Value,
        options: &WriteOptions,
    ) -> Result<Value, Error> {
        let needs = self
            .table
            .behaviors
            .as_ref()
            .map_or(AudienceNeed::Write, |behaviors| {
                behaviors.needs(member, operation)
            });
        if needs.edits() {
            self.refuse_link("change a row")?;
        }
        if let Some(Value::Object(patch)) = params.get("patch") {
            self.plan.refuse_members(patch)?;
        }
        self.require_tenant_reach(key, needs).await?;
        self.require_proposal(member, operation, key, params)
            .await?;
        let command = self
            .plan
            .core_operation(member, operation, key, params, options)?;
        let created = Arc::clone(&command.created);
        let result = self
            .client
            .core_operation(command)
            .await
            .map_err(|err| self.core_miss(err, key))?;
        self.reach_created(&created).await?;
        Ok(result)
    }

    /// Refuses the rows an operation made (Tree's copy, #1360), whose keys
    /// `created` takes in their wire form, unless the caller's grants reach
    /// each, as [`Self::require_created_reach`] holds a row a create makes.
    pub(crate) async fn reach_created(&self, created: &CreatedKeys) -> Result<(), Error> {
        let created = std::mem::take(&mut *created.lock().unwrap_or_else(|held| held.into_inner()));
        for key in created {
            let row = Values::from_iter([(self.table.key.clone(), Value::String(key))]);
            self.require_created_reach(&row).await?;
        }
        Ok(())
    }

    /// Reseals under the current field key every envelope another key
    /// sealed, `batch` rows at a time, deleted rows among them, and answers
    /// how many rows it resealed (D85): a read of the rows another key
    /// sealed, then a reseal of each, until the read finds none.
    pub(crate) async fn reencrypt(&self, batch: Option<u32>) -> Result<u64, Error> {
        self.refuse_link("reseal a row")?;
        let (stale, columns) = self.plan.stale(batch)?;
        let mut resealed = 0;
        loop {
            self.plan.session.traced(&stale.sql);
            let rows = self.client.cells(self.table, &stale, &columns).await?;
            if rows.is_empty() {
                return Ok(resealed);
            }
            for cells in rows {
                resealed += self.execute(&self.plan.reseal(&cells)?).await?;
            }
        }
    }

    /// Runs `operation` of the behavior under `member` on the table as a
    /// whole, through the core (D104), and answers its result. The core
    /// reads every row, so an answer that names one of the table's rows
    /// (Aliased's `resolve`) keeps to the caller (D156): a row the caller
    /// does not see is null, as for an answer of no row.
    pub(crate) async fn table_operation(
        &self,
        member: &str,
        operation: &str,
        params: &Value,
    ) -> Result<Value, Error> {
        // No row says whether the link may (#1360).
        self.refuse_link("run an operation of the whole table")?;
        let command = self.plan.core_table_operation(member, operation, params)?;
        let mut answer = self.client.core_table_operation(command).await?;
        self.keep_answer(member, operation, &mut answer).await?;
        Ok(answer)
    }

    /// Holds `answer`, the core's answer of `operation` of the behavior
    /// under `member` on the table as a whole, to the caller (D156): the row
    /// it names, when the definition says its answer names one (Aliased's
    /// `resolve`, Pool's `pick`), is null for a caller who does not see it.
    /// Any other answer is left as it is.
    pub(crate) async fn keep_answer(
        &self,
        member: &str,
        operation: &str,
        answer: &mut Value,
    ) -> Result<(), Error> {
        let answered = self.table.behaviors.as_ref().and_then(|behaviors| {
            behaviors
                .answers
                .iter()
                .find(|answers| answers.member == member && answers.operation == operation)
        });
        match answered {
            Some(answered) => self.keep_answered_row(answer, &answered.row).await,
            None => Ok(()),
        }
    }

    // keep_answered_row sets the row an answer names under `row` null when
    // the caller does not see it (D156).
    async fn keep_answered_row(&self, answer: &mut Value, row: &str) -> Result<(), Error> {
        if !self.plan.kept(self.table) {
            return Ok(());
        }
        let Some(named) = answer.get_mut(row) else {
            return Ok(());
        };
        if named.is_null() {
            return Ok(());
        }
        let key = named.get("key").cloned().unwrap_or(Value::Null);
        match self.require_reach(&key, false).await {
            Ok(()) => Ok(()),
            Err(Error::NotFound(_)) => {
                *named = Value::Null;
                Ok(())
            }
            Err(err) => Err(err),
        }
    }

    /// Reads the row of `key` through the core as the caller (#713), and
    /// answers the fields of the use under `member` each reader reads its
    /// own of. A row the caller may not read (D156) is not found, and
    /// neither is a `@tenantScoped` table's row of another tenant (#923).
    pub(crate) async fn view(&self, member: &str, key: &Value) -> Result<Values, Error> {
        self.require_tenant_reach(key, false).await?;
        let read = self.plan.core_read(member, key)?;
        match self
            .client
            .core_read(read)
            .await
            .map_err(|err| self.core_miss(err, key))?
        {
            Value::Object(fields) => Ok(fields),
            _ => Ok(Values::new()),
        }
    }

    /// Runs a due deadline of a row of the table through the behaviors' core
    /// (D103, #622), spending `claim` in the same transaction unit when given.
    pub(crate) async fn run_deadline(
        &self,
        deadline: &Value,
        claim: Option<DeadlineClaim>,
    ) -> Result<DeadlineRun, Error> {
        let due = self.plan.core_deadline(deadline, claim)?;
        // The deadline that purges a deleted row deletes it for good, whose
        // tombstone records who ran it (#1360).
        let actor = self.plan.core_delete_actor(true);
        if let Some((set, _)) = &actor {
            self.execute(set).await?;
        }
        let run = self.client.core_deadline(due).await?;
        if let Some((_, clear)) = &actor {
            self.execute(clear).await?;
        }
        Ok(run)
    }

    /// Folds the row `from` into the row `into` (D147), as the Go ORM's and
    /// the TypeScript repositories' merges do, in a savepoint of the
    /// caller's transaction, so a merge that is refused or fails writes
    /// nothing: it locks both rows (on Postgres; SQLite's one writer holds
    /// the database once the merge writes), runs each step's statements, a
    /// relation of the table to itself refusing a row that would reference
    /// itself, and then deletes `from` as `delete_one` does. On Postgres a
    /// client outside a transaction is refused; on SQLite the savepoint is
    /// the merge's own transaction when the caller opened none. Opened for
    /// a caller (D156), it finds only the rows the caller may write: either
    /// of the two beyond the caller's audience or grants is not found, and
    /// a row of another table a step would repoint or delete that the
    /// caller may not write refuses the merge, `out_of_reach`, naming the
    /// table, before a statement writes.
    pub(crate) async fn merge_into(
        &self,
        from: &Value,
        into: &Value,
    ) -> Result<MergeResult, Error> {
        self.refuse_link("merge rows")?;
        let Some(merge) = &self.table.merge else {
            return Err(Error::Invalid(format!(
                "{} does not implement Mergeable, so its repository has no merge_into (D147)",
                self.table.name
            )));
        };
        let (from_key, into_key) = (self.plan.key(from)?, self.plan.key(into)?);
        if from_key.value == into_key.value {
            return Err(Error::Merge {
                code: "self",
                message: format!("{} {from} cannot be merged into itself", self.table.name),
            });
        }
        // A row the caller may not write is not there (D156, D181), and
        // neither is another tenant's (#923): each of the two, as an update
        // of `into` and a delete of `from` would ask, before a statement
        // repoints a row of another table.
        self.require_tenant_reach(from, true).await?;
        self.require_tenant_reach(into, true).await?;
        // The merge stamps a row deleted, which records who deleted it.
        if merge.requires_user {
            self.plan.merge_user()?;
        }
        let savepoint = |sql: &str| super::plan::Statement {
            sql: sql.to_owned(),
            args: Vec::new(),
        };
        self.execute(&savepoint("SAVEPOINT merge_into"))
            .await
            .map_err(|err| match err {
                Error::Database(message) => Error::Invalid(format!(
                    "merge_into of {} runs in a transaction the caller opens: {message}",
                    self.table.name
                )),
                other => other,
            })?;
        match self.merge_steps(merge, from, into).await {
            Ok(result) => {
                self.execute(&savepoint("RELEASE SAVEPOINT merge_into"))
                    .await?;
                let mut woken: Vec<&str> = Vec::new();
                for step in &merge.steps {
                    let changed = result.repointed.get(&step.source).copied().unwrap_or(0) > 0
                        || result.deleted.get(&step.source).copied().unwrap_or(0) > 0;
                    if !changed {
                        continue;
                    }
                    if let Ok(source) = self.plan.definition.table(&step.source) {
                        if let Some(queue) = source.search_queue() {
                            if !woken.contains(&queue) {
                                woken.push(queue);
                                super::wake_search_queue(self.plan.definition, Some(queue));
                            }
                        }
                    }
                }
                Ok(result)
            }
            Err(err) => {
                self.execute(&savepoint("ROLLBACK TO SAVEPOINT merge_into"))
                    .await?;
                self.execute(&savepoint("RELEASE SAVEPOINT merge_into"))
                    .await?;
                Err(err)
            }
        }
    }

    // refuse_parted refuses a merge that moves a link to a row with another
    // value in a field that the link holds equal on both rows. It reads with
    // both rows locked, before a statement writes.
    async fn refuse_parted(
        &self,
        merge: &super::Merge,
        from: &Value,
        into: &Value,
    ) -> Result<(), Error> {
        for part in &merge.parts {
            let read = self.plan.merge_statement(
                &super::MergeStatement {
                    sql: part.parted.clone(),
                    actor: None,
                },
                from,
                into,
            )?;
            if self.client.scalar(self.table, &read).await?.is_some() {
                return Err(Error::Merge {
                    code: super::MERGE_PARTED,
                    message: format!(
                        "{} {from} cannot be merged into {into}: {}",
                        self.table.name, part.why
                    ),
                });
            }
        }
        Ok(())
    }

    // merge_steps runs a merge's statements in its savepoint.
    async fn merge_steps(
        &self,
        merge: &super::Merge,
        from: &Value,
        into: &Value,
    ) -> Result<MergeResult, Error> {
        let merged = Column {
            name: "merged".to_owned(),
            boolean: true,
            ..Column::default()
        };
        let lock = self.plan.merge_statement(
            &super::MergeStatement {
                sql: merge.lock.clone(),
                actor: None,
            },
            from,
            into,
        )?;
        self.plan.session.traced(&lock.sql);
        let found: Vec<bool> = self
            .client
            .cells(self.table, &lock, &[&merged])
            .await?
            .into_iter()
            .map(|cells| {
                matches!(cells.first(), Some(Value::Bool(true)))
                    || cells.first().and_then(Value::as_i64) == Some(1)
            })
            .collect();
        if !found.contains(&true) {
            return Err(self.not_found(from));
        }
        if !found.contains(&false) {
            return Err(self.not_found(into));
        }
        // Every row a step would repoint or delete is one the caller may
        // write (D156, D181), read with both rows locked: one the caller may
        // not write refuses the merge, naming its table, before a statement
        // writes.
        for step in &merge.steps {
            let Some(reach) = &step.reach else {
                continue;
            };
            let Some(read) = self.plan.merge_reach(reach, from, into)? else {
                continue;
            };
            if self.scalar(&read).await?.is_some() {
                return Err(Error::Merge {
                    code: super::MERGE_OUT_OF_REACH,
                    message: format!(
                        "{} {from} cannot be merged away: {} holds a row that references it, which the caller may not write",
                        self.table.name, reach.table
                    ),
                });
            }
        }
        self.refuse_parted(merge, from, into).await?;
        let bare = |sql: &String| super::plan::Statement {
            sql: sql.clone(),
            args: Vec::new(),
        };
        if let Some(defer) = &merge.defer {
            self.execute(&bare(defer)).await?;
        }
        if merge.history_actor {
            self.execute(&self.plan.merge_history_actor()).await?;
        }
        let mut result = MergeResult::default();
        for step in &merge.steps {
            self.merge_step(step, from, into, &mut result).await?;
        }
        if merge.history_actor {
            self.execute(&super::plan::Statement {
                sql: self.plan.definition.clear_history_actor.clone(),
                args: Vec::new(),
            })
            .await?;
        }
        if let Some(settle) = &merge.settle {
            self.execute(&bare(settle)).await?;
        }
        self.delete_one(from, &WriteOptions::default()).await?;
        Ok(result)
    }

    // merge_step runs one relation's statements, and counts in result the
    // rows they write.
    async fn merge_step(
        &self,
        step: &super::MergeStep,
        from: &Value,
        into: &Value,
        result: &mut MergeResult,
    ) -> Result<(), Error> {
        if let Some(read) = &step.self_reference {
            let statement = self.plan.merge_statement(
                &super::MergeStatement {
                    sql: read.clone(),
                    actor: None,
                },
                from,
                into,
            )?;
            if self.client.scalar(self.table, &statement).await?.is_some() {
                return Err(Error::Merge {
                    code: "self_reference",
                    message: format!(
                        "{} {into} sits under {from} through {}, and would sit under itself: point it elsewhere first",
                        self.table.name, step.field
                    ),
                });
            }
        }
        for before in &step.before {
            self.execute(&self.plan.merge_statement(before, from, into)?)
                .await?;
        }
        if let Some(documents) = &step.documents {
            let n = self.repoint_documents(documents, from, into).await?;
            if n > 0 {
                *result.repointed.entry(step.source.clone()).or_default() += n;
            }
        }
        for collision in &step.collisions {
            let n = self
                .execute(&self.plan.merge_statement(collision, from, into)?)
                .await?;
            if n > 0 {
                *result.deleted.entry(step.source.clone()).or_default() += n;
            }
        }
        if !step.repoint.sql.is_empty() {
            let n = self
                .execute(&self.plan.merge_statement(&step.repoint, from, into)?)
                .await?;
            if n > 0 {
                *result.repointed.entry(step.source.clone()).or_default() += n;
            }
        }
        Ok(())
    }

    /// Runs a merge's operation on each row whose documents name the row
    /// merged away (#1348), as the merge's caller, and answers how many it
    /// wrote. A row whose rules refuse the operation keeps its documents,
    /// and refuses no merge.
    async fn repoint_documents(
        &self,
        documents: &super::MergeDocuments,
        from: &Value,
        into: &Value,
    ) -> Result<u64, Error> {
        let table = self.plan.definition.table(&documents.type_name)?;
        let plan = Plan {
            definition: self.plan.definition,
            table,
            session: self.plan.session,
        };
        let rows = super::plan::Statement {
            sql: documents.rows.clone(),
            args: vec![self.plan.key(from)?],
        };
        self.plan.session.traced(&rows.sql);
        let key = Column {
            name: table.key.clone(),
            ..Column::default()
        };
        let found = self.client.cells(table, &rows, &[&key]).await?;
        let params = serde_json::json!({
            "table": documents.table,
            "from": text_of(from),
            "into": text_of(into),
        });
        let options = WriteOptions::default();
        let mut written = 0;
        for key in found
            .into_iter()
            .filter_map(|cells| cells.into_iter().next())
        {
            let command = plan.core_operation(
                &documents.member,
                &documents.operation,
                &key,
                &params,
                &options,
            )?;
            match self.client.core_operation(command).await {
                Ok(answer) => written += u64::from(answer["changed"] == Value::Bool(true)),
                Err(Error::Refused(refusal)) if refusal.code != "busy" => {}
                Err(err) => return Err(err),
            }
        }
        Ok(written)
    }

    /// Clears the history actor a versioned table's hard delete set, so a
    /// later statement of the transaction does not record it.
    async fn clear(&self, delete: &DeletePlan) -> Result<(), Error> {
        if let Some(clear) = &delete.clear {
            self.execute(clear).await?;
        }
        Ok(())
    }

    pub(crate) async fn hard_delete_one(&self, key: &Value) -> Result<(), Error> {
        self.refuse_link("delete a row")?;
        self.require_reach(key, true).await?;
        if self.table.behaviors.is_some() {
            // A live row is removed by the core's delete, which removes its
            // sub-table rows and its queues' messages with it (D103). A row
            // the repository holds deleted is none the core sees: its
            // delete ran when the row was stamped, and the repository's own
            // statement removes it. The core's delete names the row by its
            // key alone, so a `@tenantScoped` table's live row is read in
            // the active tenant first (#923), and one that is not there is
            // none the core is asked to delete.
            let removed = match self.require_tenant_reach(key, true).await {
                Ok(()) => self.core_delete(key, &WriteOptions::default(), true).await,
                missed => missed,
            };
            match removed {
                Err(Error::NotFound(_)) if self.table.soft_delete => {}
                done => return done,
            }
        }
        let delete = self.plan.hard_delete_one(key, &WriteOptions::default())?;
        let removed = self.execute(&delete.statement).await?;
        self.clear(&delete).await?;
        match removed {
            0 => Err(self.not_found(key)),
            _ => {
                self.wake_search();
                Ok(())
            }
        }
    }

    /// A delete of a row through the core (D103): a soft-deletable table's
    /// live row stamped deleted unless `hard`, any other removed, with a
    /// versioned table's history actor set around a removal, as the
    /// repository's own deletes set it.
    async fn core_delete(
        &self,
        key: &Value,
        options: &WriteOptions,
        hard: bool,
    ) -> Result<(), Error> {
        let delete = self.plan.core_delete(key, options, hard)?;
        let actor = self.plan.core_delete_actor(hard);
        if let Some((set, _)) = &actor {
            self.execute(set).await?;
        }
        self.client
            .core_delete(delete)
            .await
            .map_err(|err| self.core_miss(err, key))?;
        if let Some((_, clear)) = &actor {
            self.execute(clear).await?;
        }
        Ok(())
    }

    /// An upsert of a table that composes behaviors (D103, D116): it reads
    /// the rows that hold the input's value of the key, then runs the
    /// core's create of the input when none does, or the core's update of
    /// the live row that does, so each use's initializer, validation and
    /// guards run as a create's and an update's do. An update that sets no
    /// field writes nothing of a row that holds the key (D105), and only if
    /// changed, nor does one whose fields the row holds already (D89). A
    /// deleted row that holds the key is left as it is, and the upsert is
    /// not found.
    async fn core_upsert(
        &self,
        input: &Values,
        on: &[&str],
        update: &Values,
        options: UpsertOptions,
    ) -> Result<Upserted<Values>, Error> {
        let plan = self.plan.core_upsert(input, on, update)?;
        let holders = match &plan.held {
            Some(read) => self.rows(read, 0).await?,
            None => Vec::new(),
        };
        if holders.is_empty() {
            return Ok(Upserted {
                row: self.create_one(input).await?,
                status: UpsertStatus::Inserted,
            });
        }
        let held = holders
            .into_iter()
            .map(|(row, _)| row)
            .find(|row| self.live(row))
            .ok_or_else(|| self.deleted(on))?;
        let held = self.plan.open(held)?;
        let key = held.get(&self.table.key).cloned().unwrap_or(Value::Null);
        if !plan.sets || (options.only_if_changed && !self.differs(&key, &held, update).await?) {
            return Ok(Upserted {
                row: held,
                status: UpsertStatus::Unchanged,
            });
        }
        Ok(Upserted {
            row: self
                .update_one(&key, update, &WriteOptions::default())
                .await?,
            status: UpsertStatus::Updated,
        })
    }

    /// Whether a field `update` sets holds another value in `held`, the
    /// live row whose key is `key`: an encrypted one's plaintext compared
    /// as the row opened it, and the rest as the database compares them.
    async fn differs(&self, key: &Value, held: &Values, update: &Values) -> Result<bool, Error> {
        for column in self.table.encrypted() {
            let Some(wanted) = update.get(&column.name) else {
                continue;
            };
            let same = match held.get(&column.name).filter(|value| !value.is_null()) {
                None => wanted.is_null(),
                Some(value) => value == wanted,
            };
            if !same {
                return Ok(true);
            }
        }
        match self.plan.changed(key, update)? {
            Some(read) => Ok(!self.rows(&read, 0).await?.is_empty()),
            None => Ok(false),
        }
    }

    fn not_found(&self, key: &Value) -> Error {
        Error::NotFound(format!("{} {} not found", self.table.name, text_of(key)))
    }

    fn deleted(&self, on: &[&str]) -> Error {
        Error::NotFound(format!(
            "the {} row that holds the key {} is deleted",
            self.table.name,
            on.join(",")
        ))
    }

    /// The core's not_found as the repository's own: of the row, or, where
    /// the core names another, a new parent among them, of that one.
    fn core_miss(&self, err: Error, key: &Value) -> Error {
        match err {
            Error::Refused(refusal) if refusal.code == "not_found" => {
                if self.plan.names(&refusal.message, key) {
                    self.not_found(key)
                } else {
                    Error::NotFound(refusal.message)
                }
            }
            other => other,
        }
    }

    /// Why a write of one row changed none: the row is not there, or, for
    /// a fenced write, it has moved from the expected version or fence counter.
    async fn miss(&self, key: &Value, options: &WriteOptions) -> Result<Error, Error> {
        if let Some(expected) = options.expected_version {
            let statement = self.plan.version_of(key)?;
            return Ok(match self.scalar(&statement).await? {
                None => self.not_found(key),
                Some(version) if version != expected => Error::VersionConflict(format!(
                    "{} {} is at version {version}, not {expected}",
                    self.table.name,
                    text_of(key)
                )),
                Some(_) => Error::VersionConflict(format!(
                    "{} {} conflicts with a concurrent write",
                    self.table.name,
                    text_of(key)
                )),
            });
        }
        if !options.expected_fences.is_empty() {
            let statement = self.plan.fence_exists(key)?;
            return Ok(match self.scalar(&statement).await? {
                None => self.not_found(key),
                Some(_) => Error::VersionConflict(format!(
                    "{} {} conflicts with a concurrent write",
                    self.table.name,
                    text_of(key)
                )),
            });
        }
        Ok(self.not_found(key))
    }

    /// Whether a row a read by key returned is live.
    fn live(&self, row: &Values) -> bool {
        match self.table.audit("deletedAt") {
            Some(deleted_at) => row.get(&deleted_at.name).is_none_or(Value::is_null),
            None => true,
        }
    }

    /// `upserted`, with each encrypted field of the update the row it
    /// updated holds another value of set by a second statement, sealed
    /// under the row's key (D89). A row the upsert inserted holds the
    /// input's already.
    async fn resealed(
        &self,
        upserted: Upserted<Values>,
        update: &Values,
        sealing: &Values,
    ) -> Result<Upserted<Values>, Error> {
        if upserted.status == UpsertStatus::Inserted || sealing.is_empty() {
            return Ok(upserted);
        }
        let mut change = Values::new();
        for (member, wanted) in sealing {
            let held = upserted.row.get(member).filter(|held| !held.is_null());
            let same = match held {
                None => wanted.is_null(),
                Some(held) => held == wanted,
            };
            if !same {
                change.insert(member.clone(), wanted.clone());
            }
        }
        if change.is_empty() {
            return Ok(upserted);
        }
        if let Some(updated_by) = self.table.audit("updatedBy") {
            if let Some(by) = update.get(&updated_by.name) {
                change.insert(updated_by.name.clone(), by.clone());
            }
        }
        let key = upserted
            .row
            .get(&self.table.key)
            .cloned()
            .unwrap_or(Value::Null);
        let UpdatePlan::Execute { statement, .. } =
            self.plan
                .update_one(&key, &change, &WriteOptions::default())?
        else {
            return Ok(upserted);
        };
        let row = self
            .query(&statement)
            .await?
            .into_iter()
            .next()
            .ok_or_else(|| self.not_found(&key))?;
        Ok(Upserted {
            row,
            status: UpsertStatus::Updated,
        })
    }

    /// Runs a statement that returns rows of the table, and reads them
    /// with their encrypted members opened.
    async fn query(&self, statement: &Statement) -> Result<Vec<Values>, Error> {
        self.rows(statement, 0)
            .await?
            .into_iter()
            .map(|(row, _)| self.plan.open(row))
            .collect()
    }

    async fn rows(
        &self,
        statement: &Statement,
        extra: usize,
    ) -> Result<Vec<(Values, Vec<Value>)>, Error> {
        self.plan.session.traced(&statement.sql);
        self.client.rows(self.table, statement, extra).await
    }

    async fn execute(&self, statement: &Statement) -> Result<u64, Error> {
        self.plan.session.traced(&statement.sql);
        self.client.execute(self.table, statement).await
    }

    async fn scalar(&self, statement: &Statement) -> Result<Option<i64>, Error> {
        self.plan.session.traced(&statement.sql);
        self.client.scalar(self.table, statement).await
    }

    /// Runs a statement that counts, or reads whether a row exists.
    async fn count(&self, statement: &Statement) -> Result<u64, Error> {
        let n = self.scalar(statement).await?.unwrap_or(0);
        Ok(u64::try_from(n).unwrap_or(0))
    }

    /// Best-effort post-write wake for a `@searchable` indexing queue
    /// (D155, #604).
    fn wake_search(&self) {
        super::wake_search_queue(self.plan.definition, self.table.search_queue());
    }
}

/// Checks `expected_version` and `expected_fences` against a fetched live row.
fn check_row_fences(
    table: &Table,
    key: &Value,
    row: &Values,
    expected_version: Option<i64>,
    expected_fences: &[(&Fence, &Column, i64)],
) -> Result<(), Error> {
    if let Some(expected) = expected_version {
        let stored = row.get(VERSION).and_then(Value::as_i64);
        if stored != Some(expected) {
            return Err(match stored {
                Some(version) => Error::VersionConflict(format!(
                    "{} {} is at version {version}, not {expected}",
                    table.name,
                    text_of(key)
                )),
                None => Error::VersionConflict(format!(
                    "{} {} conflicts with a concurrent write",
                    table.name,
                    text_of(key)
                )),
            });
        }
    }
    for (fence, col, expected) in expected_fences {
        let stored = row.get(&col.name).and_then(Value::as_i64);
        if stored != Some(*expected) {
            let label = if fence.field.is_empty() {
                col.name.as_str()
            } else {
                fence.field.as_str()
            };
            return Err(match stored {
                Some(actual) => Error::VersionConflict(format!(
                    "{} {} {label} is {actual}, not {expected}",
                    table.name,
                    text_of(key)
                )),
                None => Error::VersionConflict(format!(
                    "{} {} conflicts with a concurrent write",
                    table.name,
                    text_of(key)
                )),
            });
        }
    }
    Ok(())
}

/// Reads an ID-list column's current entries from a wire-form row as base62 strings.
fn row_uuids(row: &Values, name: &str) -> Vec<String> {
    let Some(Value::Array(items)) = row.get(name) else {
        return Vec::new();
    };
    items
        .iter()
        .filter_map(Value::as_str)
        .map(|s| parse_uuid(s).map_or_else(|| s.to_owned(), uuid_to_base62))
        .collect()
}

/// Applies a normalized disjoint `(add, remove)` delta to `current`, preserving order.
fn apply_list_delta(current: &[String], add: &[String], remove: &[String]) -> Vec<String> {
    let mut next: Vec<String> = current
        .iter()
        .filter(|id| !remove.contains(id))
        .cloned()
        .collect();
    for id in add {
        if !next.contains(id) {
            next.push(id.clone());
        }
    }
    next
}

/// A key as an error names it.
fn text_of(key: &Value) -> String {
    match key {
        Value::String(text) => text.clone(),
        other => other.to_string(),
    }
}

fn extra_key_text(value: Option<&Value>) -> Option<String> {
    match value {
        None | Some(Value::Null) => None,
        Some(Value::String(text)) => Some(text.clone()),
        Some(other) => Some(other.to_string()),
    }
}

fn build_waiting_queues<'a>(
    members: &[usize],
    keys: &'a [Option<String>],
) -> (HashMap<&'a str, VecDeque<usize>>, VecDeque<usize>) {
    let mut waiting: HashMap<&'a str, VecDeque<usize>> = HashMap::new();
    let mut unkeyed: VecDeque<usize> = VecDeque::new();
    for &i in members {
        match &keys[i] {
            Some(text) => waiting.entry(text.as_str()).or_default().push_back(i),
            None => unkeyed.push_back(i),
        }
    }
    (waiting, unkeyed)
}

/// The output of `work`, which a client that answers at once finishes on
/// its first poll: a repository on SQLite, whose statements run as they
/// are called. Work that waits is the runtime's fault.
#[cfg(feature = "sqlite")]
pub(crate) fn finish<T>(work: impl Future<Output = Result<T, Error>>) -> Result<T, Error> {
    let mut work = pin!(work);
    match work.as_mut().poll(&mut Context::from_waker(Waker::noop())) {
        Poll::Ready(out) => out,
        Poll::Pending => Err(Error::Database(
            "the SQLite repository waited, which it never does".to_owned(),
        )),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::Mutex;

    /// Mock Postgres client verifying `run_atomically` wraps multi-chunk
    /// `create_many` in `BEGIN`/`COMMIT` outside a transaction, rolls back on
    /// chunk failure, and uses `SAVEPOINT`/`RELEASE` inside a transaction.
    struct MockPgClient {
        in_tx: bool,
        fail_on_insert: Option<usize>,
        log: Mutex<Vec<String>>,
        inserts: Mutex<usize>,
    }

    impl Client for MockPgClient {
        async fn rows(
            &self,
            _table: &Table,
            statement: &Statement,
            _extra: usize,
        ) -> Result<Vec<(Values, Vec<Value>)>, Error> {
            self.log.lock().unwrap().push(statement.sql.clone());
            let mut count = self.inserts.lock().unwrap();
            *count += 1;
            if self.fail_on_insert == Some(*count) {
                return Err(Error::Database("chunk failed".to_owned()));
            }
            // Return one minimal row per 2 bound args (id, label).
            let mut out = Vec::new();
            for pair in statement.args.chunks(2) {
                let mut row = Values::new();
                row.insert("id".to_owned(), pair[0].value.clone());
                row.insert("label".to_owned(), pair[1].value.clone());
                out.push((row, Vec::new()));
            }
            Ok(out)
        }

        async fn cells(
            &self,
            _table: &Table,
            statement: &Statement,
            _columns: &[&Column],
        ) -> Result<Vec<Vec<Value>>, Error> {
            self.log.lock().unwrap().push(statement.sql.clone());
            Ok(Vec::new())
        }

        async fn execute(&self, _table: &Table, statement: &Statement) -> Result<u64, Error> {
            self.log.lock().unwrap().push(statement.sql.clone());
            if !self.in_tx && statement.sql.starts_with("SAVEPOINT ") {
                return Err(Error::Database(
                    "ERROR: SAVEPOINT can only be used in transaction blocks (25P01)".to_owned(),
                ));
            }
            Ok(0)
        }

        async fn scalar(
            &self,
            _table: &Table,
            _statement: &Statement,
        ) -> Result<Option<i64>, Error> {
            Ok(None)
        }

        async fn core_create(&self, _create: CoreCreate<'_>) -> Result<String, Error> {
            unreachable!()
        }
        async fn core_update(&self, _update: CoreUpdate<'_>) -> Result<(), Error> {
            unreachable!()
        }
        async fn core_delete(&self, _delete: CoreDelete<'_>) -> Result<(), Error> {
            unreachable!()
        }
        async fn core_restore(&self, _restore: CoreRestore<'_>) -> Result<(), Error> {
            unreachable!()
        }
        async fn core_operation(&self, _operation: CoreOperation<'_>) -> Result<Value, Error> {
            unreachable!()
        }
        async fn core_table_operation(
            &self,
            _operation: CoreTableOperation<'_>,
        ) -> Result<Value, Error> {
            unreachable!()
        }
        async fn core_read(&self, _read: CoreRead<'_>) -> Result<Value, Error> {
            unreachable!()
        }
        async fn core_deadline(&self, _deadline: CoreDeadline<'_>) -> Result<DeadlineRun, Error> {
            unreachable!()
        }
    }

    fn mock_pg_def() -> super::super::Definition {
        super::super::Definition::parse(
            r#"{
              "dialect": "postgres",
              "maxParameters": 4,
              "clauses": {
                "eq": "%s = $%d", "ne": "%s IS DISTINCT FROM $%d", "gt": "%s > $%d", "gte": "%s >= $%d",
                "lt": "%s < $%d", "lte": "%s <= $%d", "ilike": "%s ILIKE $%d", "in": "%s IN (%s)",
                "noneOf": "(%s IN (%s)) IS NOT TRUE",
                "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
                "search": "%s ILIKE $%d ESCAPE '\\'", "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
                "set": "%s = $%d", "setNull": "%s = NULL", "pageKey": "page_key.%s", "placeholder": "$%d",
                "default": "DEFAULT", "or": " OR ", "group": "(%s)", "where": " WHERE ", "and": " AND ",
                "orderBy": " ORDER BY ", "orderTerm": "%s %s", "limit": " LIMIT %d", "offset": " OFFSET %d",
                "changed": "(%s) IS DISTINCT FROM (%s)", "never": "FALSE", "null": "NULL"
              },
              "defaultLimit": 100,
              "tables": [{
                "name": "Item",
                "table": "item",
                "key": "id",
                "columns": [
                  {"name": "id", "column": "id", "field": "id", "qualified": "item.id", "key": true, "required": true},
                  {"name": "label", "column": "label", "field": "label", "qualified": "item.label", "required": true}
                ],
                "statements": {
                  "columns": "\"id\", \"label\"",
                  "insertMany": "INSERT INTO item (%s) VALUES %s RETURNING %s"
                }
              }]
            }"#,
        )
        .expect("def")
    }

    #[cfg(any(feature = "postgres", feature = "sqlite"))]
    fn projection_definition() -> super::super::Definition {
        let mut def = mock_pg_def();
        let t = &mut def.tables[0];
        t.tenant_scoped = true;
        t.columns[1].name = "transcript".into();
        t.columns[1].column = "transcript".into();
        t.columns[1].qualified = "item.transcript".into();
        t.columns[0].qualified.clear(); // Older hand-built definitions.
        t.statements.columns = "id, transcript".into();
        t.statements.qualified_columns = "item.id, item.transcript".into();
        t.statements.find_one = "SELECT %s FROM item%s%s LIMIT 1".into();
        t.statements.find_many = "SELECT %s FROM item%s%s%s".into();
        t.statements.count = "SELECT COUNT(*) FROM item%s".into();
        def
    }

    #[cfg(feature = "sqlite")]
    #[test]
    fn projected_reads_keep_tenants_and_do_not_evaluate_excluded_columns() {
        use crate::orm::sqlite::{rusqlite::Connection, Repositories};
        use crate::tenancy::TenantContext;
        let mut def = projection_definition();
        def.dialect = Dialect::Sqlite;
        def.clauses.placeholder = "?%d".into();
        let conn = Connection::open_in_memory().unwrap();
        conn.execute_batch(
            "CREATE TABLE runs(id TEXT, tenant_id TEXT);
             INSERT INTO runs VALUES ('other', 'b'), ('mine', 'a');
             CREATE VIEW item AS SELECT id, tenant_id, json('not json') AS transcript FROM runs;",
        )
        .unwrap();
        let repos = Repositories::new(&conn, &def).unwrap();
        let options = FindOptions::default();
        assert!(matches!(
            repos
                .table("Item")
                .unwrap()
                .find_one_excluding(None, &options, "transcript", false),
            Err(Error::NoTenant(_))
        ));
        let scoped = repos.with_tenant(TenantContext::for_test("a", None));
        let table = scoped.table("Item").unwrap();
        assert!(table.find_one(None, &options).is_err());
        let one = table
            .find_one_excluding(None, &options, "transcript", true)
            .unwrap()
            .unwrap();
        assert_eq!(one["id"], "mine");
        assert!(!one.contains_key("transcript"));
        let page = table
            .find_many_excluding(None, &options, "transcript")
            .unwrap();
        assert_eq!(page.total, Some(1));
        assert_eq!(page.rows, [one]);
        assert!(table
            .find_one_excluding(None, &options, "id", false)
            .is_err());
    }

    #[cfg(feature = "postgres")]
    #[tokio::test]
    async fn locked_projection_keeps_the_tenant_predicate_and_lock() {
        let def = projection_definition();
        let table = def.table("Item").unwrap();
        let session = super::super::Session {
            tenant: Some(crate::tenancy::TenantContext::for_test("a", None)),
            ..Default::default()
        };
        let client = MockPgClient {
            in_tx: true,
            fail_on_insert: None,
            log: Mutex::new(Vec::new()),
            inserts: Mutex::new(0),
        };
        let runner = Runner {
            plan: Plan::new(&def, table, &session).unwrap(),
            table,
            client: &client,
        };
        runner
            .find_one_excluding(None, &FindOptions::default(), "transcript", true)
            .await
            .unwrap();
        let log = client.log.lock().unwrap();
        assert_eq!(log.len(), 1);
        let sql = &log[0];
        assert!(sql.starts_with("SELECT item.id FROM item WHERE "), "{sql}");
        assert!(sql.contains("tenant_id") && sql.contains("$1"), "{sql}");
        assert!(sql.ends_with("LIMIT 1 FOR UPDATE"), "{sql}");
    }

    fn item_input(id: &str, label: &str) -> Values {
        serde_json::json!({ "id": id, "label": label })
            .as_object()
            .unwrap()
            .clone()
    }

    #[tokio::test]
    async fn create_many_multi_chunk_uses_transaction_or_savepoint_on_postgres() {
        let def = mock_pg_def();
        let table = def.table("Item").unwrap();
        let session = super::super::Session::default();
        let inputs = vec![
            item_input("1", "a"),
            item_input("2", "b"),
            item_input("3", "c"),
        ];

        // Single chunk (2 rows = 4 params <= 4): no BEGIN/SAVEPOINT.
        let single_client = MockPgClient {
            in_tx: false,
            fail_on_insert: None,
            log: Mutex::new(Vec::new()),
            inserts: Mutex::new(0),
        };
        let single_runner = Runner {
            plan: Plan::new(&def, table, &session).unwrap(),
            table,
            client: &single_client,
        };
        let created = single_runner.create_many(&inputs[..2]).await.unwrap();
        assert_eq!(created.len(), 2);
        assert_eq!(single_client.log.lock().unwrap().len(), 1);

        // Multi-chunk outside a transaction: SAVEPOINT fails -> BEGIN -> 2 INSERTs -> COMMIT.
        let outside_client = MockPgClient {
            in_tx: false,
            fail_on_insert: None,
            log: Mutex::new(Vec::new()),
            inserts: Mutex::new(0),
        };
        let outside_runner = Runner {
            plan: Plan::new(&def, table, &session).unwrap(),
            table,
            client: &outside_client,
        };
        let created = outside_runner.create_many(&inputs).await.unwrap();
        assert_eq!(created.len(), 3);
        {
            let log = outside_client.log.lock().unwrap();
            assert_eq!(log[0], "SAVEPOINT create_many");
            assert_eq!(log[1], "BEGIN");
            assert!(log[2].starts_with("INSERT INTO item"));
            assert!(log[3].starts_with("INSERT INTO item"));
            assert_eq!(log[4], "COMMIT");
        }

        // Multi-chunk outside a transaction that fails on chunk 2 rolls back.
        let fail_client = MockPgClient {
            in_tx: false,
            fail_on_insert: Some(2),
            log: Mutex::new(Vec::new()),
            inserts: Mutex::new(0),
        };
        let fail_runner = Runner {
            plan: Plan::new(&def, table, &session).unwrap(),
            table,
            client: &fail_client,
        };
        assert!(fail_runner.create_many(&inputs).await.is_err());
        assert_eq!(
            fail_client.log.lock().unwrap().last().map(String::as_str),
            Some("ROLLBACK")
        );

        // Multi-chunk inside a transaction uses SAVEPOINT / RELEASE SAVEPOINT.
        let inside_client = MockPgClient {
            in_tx: true,
            fail_on_insert: None,
            log: Mutex::new(Vec::new()),
            inserts: Mutex::new(0),
        };
        let inside_runner = Runner {
            plan: Plan::new(&def, table, &session).unwrap(),
            table,
            client: &inside_client,
        };
        let created = inside_runner.create_many(&inputs).await.unwrap();
        assert_eq!(created.len(), 3);
        let log = inside_client.log.lock().unwrap();
        assert_eq!(log[0], "SAVEPOINT create_many");
        assert_eq!(
            log.last().map(String::as_str),
            Some("RELEASE SAVEPOINT create_many")
        );
    }

    #[cfg(feature = "sqlite")]
    mod sqlite_tests {
        use super::super::super::sqlite::{rusqlite, Repositories, Rules};
        use super::super::super::{
            CoreCreate, CoreDelete, CoreOperation, CoreUpdate, Definition, Error, FieldKeyring,
            Refusal, UpsertManyOptions, UpsertOptions, UpsertStatus, Values,
        };
        use serde_json::{json, Value};
        use std::sync::Mutex;

        fn sqlite_definition() -> Definition {
            Definition::parse(
                r#"{
                  "dialect": "sqlite",
                  "maxParameters": 999,
                  "clauses": {
                    "eq": "%s = ?%d", "ne": "%s IS NOT ?%d", "gt": "%s > ?%d", "gte": "%s >= ?%d",
                    "lt": "%s < ?%d", "lte": "%s <= ?%d", "ilike": "%s LIKE ?%d", "in": "%s IN (%s)",
                    "noneOf": "NOT COALESCE(%s IN (%s), 0)",
                    "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
                    "search": "%s LIKE ?%d ESCAPE '\\'", "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
                    "set": "%s = ?%d", "setNull": "%s = NULL", "pageKey": "page_key.%s", "placeholder": "?%d",
                    "default": "", "or": " OR ", "group": "(%s)", "where": " WHERE ", "and": " AND ",
                    "orderBy": " ORDER BY ", "orderTerm": "%s %s", "limit": " LIMIT %d", "offset": " OFFSET %d",
                    "changed": "(%s) IS NOT (%s)", "never": "0", "null": "NULL",
                    "setExcluded": "%s = EXCLUDED.%s", "excluded": "EXCLUDED.%s"
                  },
                  "defaultLimit": 100,
                  "tables": [
                    {
                      "name": "Category",
                      "table": "category",
                      "key": "id",
                      "columns": [
                        {"name": "id", "column": "id", "field": "id", "qualified": "category.id", "key": true, "required": true},
                        {"name": "label", "column": "label", "field": "label", "qualified": "category.label", "required": true},
                        {"name": "kind", "column": "kind", "field": "kind", "qualified": "category.kind", "required": true}
                      ],
                      "uniqueKeys": {
                        "id": {
                          "conflict": "(id)",
                          "keep": "id = category.id",
                          "rows": "SELECT \"id\", \"label\", \"kind\" FROM category WHERE (id) IN (VALUES %s)"
                        },
                        "label": {
                          "conflict": "((lower(label)))",
                          "keep": "label = category.label",
                          "held": "SELECT \"id\", \"label\", \"kind\" FROM category WHERE (lower(label)) = (SELECT (lower(label)) FROM (SELECT ?1 AS label) AS category)"
                        }
                      },
                      "statements": {
                        "columns": "\"id\", \"label\", \"kind\"",
                        "qualifiedColumns": "category.id, category.label, category.kind",
                        "getOne": "SELECT \"id\", \"label\", \"kind\" FROM category WHERE id = ?1",
                        "insert": "INSERT INTO category (%s) VALUES (%s) RETURNING %s",
                        "upsert": "INSERT INTO category (%s) VALUES %s ON CONFLICT %s DO UPDATE SET %s%s RETURNING \"id\", \"label\", \"kind\""
                      }
                    },
                    {
                      "name": "Vault",
                      "table": "vault",
                      "key": "id",
                      "fences": [{
                        "field": "rotation",
                        "column": "rotation",
                        "covers": ["secret_a", "secret_b"],
                        "bump": "rotation = vault.rotation + 1",
                        "constraint": "vault_rotation_fence"
                      }],
                      "columns": [
                        {"name": "id", "column": "id", "field": "id", "qualified": "vault.id", "key": true, "required": true},
                        {"name": "code", "column": "code", "field": "code", "qualified": "vault.code", "required": true},
                        {"name": "label", "column": "label", "field": "label", "qualified": "vault.label", "required": true},
                        {"name": "secretA", "column": "secret_a", "field": "secretA", "qualified": "vault.secret_a", "encrypted": true, "required": true},
                        {"name": "secretB", "column": "secret_b", "field": "secret_b", "qualified": "vault.secret_b", "encrypted": true},
                        {"name": "rotation", "column": "rotation", "field": "rotation", "qualified": "vault.rotation", "required": true}
                      ],
                      "uniqueKeys": {
                        "code": {
                          "conflict": "(code)",
                          "keep": "code = vault.code",
                          "rows": "SELECT \"id\", \"code\", \"label\", \"secret_a\", \"secret_b\", \"rotation\" FROM vault WHERE (code) IN (VALUES %s)"
                        }
                      },
                      "statements": {
                        "columns": "\"id\", \"code\", \"label\", \"secret_a\", \"secret_b\", \"rotation\"",
                        "qualifiedColumns": "vault.id, vault.code, vault.label, vault.secret_a, vault.secret_b, vault.rotation",
                        "getOne": "SELECT \"id\", \"code\", \"label\", \"secret_a\", \"secret_b\", \"rotation\" FROM vault WHERE id = ?1",
                        "insert": "INSERT INTO vault (%s) VALUES (%s) RETURNING %s",
                        "upsert": "INSERT INTO vault (%s) VALUES %s ON CONFLICT %s DO UPDATE SET %s%s RETURNING \"id\", \"code\", \"label\", \"secret_a\", \"secret_b\", \"rotation\""
                      }
                    },
                    {
                      "name": "Note",
                      "table": "note",
                      "key": "id",
                      "behaviors": {
                        "owned": ["status"],
                        "noUpsert": false
                      },
                      "columns": [
                        {"name": "id", "column": "id", "field": "id", "qualified": "note.id", "key": true, "required": true},
                        {"name": "slug", "column": "slug", "field": "slug", "qualified": "note.slug", "required": true},
                        {"name": "title", "column": "title", "field": "title", "qualified": "note.title", "required": true},
                        {"name": "author", "column": "author", "field": "author", "qualified": "note.author", "required": true},
                        {"name": "status", "column": "status", "field": "status", "qualified": "note.status", "required": true}
                      ],
                      "uniqueKeys": {
                        "slug": {
                          "conflict": "(slug)",
                          "keep": "slug = note.slug",
                          "rows": "SELECT \"id\", \"slug\", \"title\", \"author\", \"status\" FROM note WHERE (slug) IN (VALUES %s)"
                        }
                      },
                      "statements": {
                        "columns": "\"id\", \"slug\", \"title\", \"author\", \"status\"",
                        "qualifiedColumns": "note.id, note.slug, note.title, note.author, note.status",
                        "getOne": "SELECT \"id\", \"slug\", \"title\", \"author\", \"status\" FROM note WHERE id = ?1",
                        "findOne": "SELECT %s FROM note%s%s LIMIT 1",
                        "insert": "INSERT INTO note (%s) VALUES (%s) RETURNING %s"
                      }
                    }
                  ]
                }"#,
            )
            .expect("sqlite def")
        }

        fn obj(value: Value) -> Values {
            value.as_object().unwrap().clone()
        }

        #[test]
        fn sqlite_create_many_rolls_back_atomically_on_constraint_error() {
            let conn = rusqlite::Connection::open_in_memory().unwrap();
            conn.execute_batch(
                "CREATE TABLE category (id TEXT PRIMARY KEY, label TEXT NOT NULL, kind TEXT NOT NULL);
                 CREATE UNIQUE INDEX idx_category_label ON category (lower(label));",
            )
            .unwrap();
            let def = sqlite_definition();
            let orm = Repositories::new(&conn, &def).unwrap();
            let repo = orm.table("Category").unwrap();
            let err = repo.create_many(&[
                obj(json!({ "id": "c-1", "label": "Alpha", "kind": "k" })),
                obj(json!({ "id": "c-2", "label": "ALPHA", "kind": "k" })),
            ]);
            assert!(err.is_err());
            let count: i64 = conn
                .query_row("SELECT COUNT(*) FROM category", [], |r| r.get(0))
                .unwrap();
            assert_eq!(count, 0, "c-1 must be rolled back when c-2 fails");
        }

        #[test]
        fn sqlite_expression_key_upsert_one_and_upsert_many() {
            let conn = rusqlite::Connection::open_in_memory().unwrap();
            conn.execute_batch(
                "CREATE TABLE category (id TEXT PRIMARY KEY, label TEXT NOT NULL, kind TEXT NOT NULL);
                 CREATE UNIQUE INDEX idx_category_label ON category (lower(label));",
            )
            .unwrap();
            let def = sqlite_definition();
            let orm = Repositories::new(&conn, &def).unwrap();
            let repo = orm.table("Category").unwrap();

            let first = repo
                .upsert_one(
                    &obj(json!({ "id": "c-1", "label": "Groceries", "kind": "personal" })),
                    &["label"],
                    &obj(json!({ "kind": "personal" })),
                    UpsertOptions {
                        only_if_changed: true,
                    },
                )
                .unwrap();
            assert_eq!(first.status, UpsertStatus::Inserted);

            // Expression-key upsert_one with only_if_changed=true returns Unchanged when kind matches.
            let unchanged = repo
                .upsert_one(
                    &obj(json!({ "id": "c-x", "label": "GROCERIES", "kind": "personal" })),
                    &["label"],
                    &obj(json!({ "kind": "personal" })),
                    UpsertOptions {
                        only_if_changed: true,
                    },
                )
                .unwrap();
            assert_eq!(unchanged.status, UpsertStatus::Unchanged);
            assert_eq!(unchanged.row["id"], "c-1");
            assert_eq!(unchanged.row["label"], "Groceries");

            // Expression-key upsert_many: one unchanged, one updated, one inserted.
            let batch = repo
                .upsert_many(
                    &[
                        obj(json!({ "id": "c-u1", "label": "groceries", "kind": "personal" })),
                        obj(json!({ "id": "c-2", "label": "Rent", "kind": "home" })),
                    ],
                    &["label"],
                    &["kind"],
                    UpsertManyOptions {
                        only_if_changed: true,
                        batch: None,
                    },
                )
                .unwrap();
            assert_eq!(batch[0].status, UpsertStatus::Unchanged);
            assert_eq!(batch[0].row["id"], "c-1");
            assert_eq!(batch[1].status, UpsertStatus::Inserted);
            assert_eq!(batch[1].row["id"], "c-2");

            let batch2 = repo
                .upsert_many(
                    &[
                        obj(json!({ "id": "c-u2", "label": "GROCERIES", "kind": "business" })),
                        obj(json!({ "id": "c-u3", "label": "RENT", "kind": "home" })),
                        obj(json!({ "id": "c-3", "label": "Travel", "kind": "work" })),
                    ],
                    &["label"],
                    &["kind"],
                    UpsertManyOptions {
                        only_if_changed: true,
                        batch: None,
                    },
                )
                .unwrap();
            assert_eq!(batch2[0].status, UpsertStatus::Updated);
            assert_eq!(batch2[0].row["id"], "c-1");
            assert_eq!(batch2[0].row["kind"], "business");
            assert_eq!(batch2[1].status, UpsertStatus::Unchanged);
            assert_eq!(batch2[1].row["id"], "c-2");
            assert_eq!(batch2[2].status, UpsertStatus::Inserted);
            assert_eq!(batch2[2].row["id"], "c-3");

            // Duplicate colliding expression keys in one batch are refused before writing.
            let dup = repo.upsert_many(
                &[
                    obj(json!({ "id": "c-4", "label": "Dup", "kind": "a" })),
                    obj(json!({ "id": "c-5", "label": "DUP", "kind": "b" })),
                ],
                &["label"],
                &["kind"],
                UpsertManyOptions::default(),
            );
            assert!(
                matches!(dup, Err(Error::Invalid(ref msg)) if msg.contains("inputs 0 and 1")),
                "{dup:?}"
            );
        }

        #[test]
        fn sqlite_upsert_many_batches_encrypted_reseal_with_fence() {
            let conn = rusqlite::Connection::open_in_memory().unwrap();
            conn.execute_batch(
                "CREATE TABLE vault (id TEXT PRIMARY KEY, code TEXT NOT NULL UNIQUE, label TEXT NOT NULL, secret_a TEXT NOT NULL, secret_b TEXT, rotation INTEGER NOT NULL DEFAULT 0);",
            )
            .unwrap();
            let def = sqlite_definition();
            let keys = FieldKeyring::parse("AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=").unwrap();
            let traced = Mutex::new(Vec::<String>::new());
            let trace = |sql: &str| traced.lock().unwrap().push(sql.to_owned());
            let orm = Repositories::new(&conn, &def)
                .unwrap()
                .with_keys(&keys)
                .with_trace(&trace);
            let repo = orm.table("Vault").unwrap();

            let first = repo
                .upsert_many(
                    &[
                        obj(json!({ "id": "v-1", "code": "a", "label": "A", "secretA": "sa-1", "secretB": "sb-1", "rotation": 0 })),
                        obj(json!({ "id": "v-2", "code": "b", "label": "B", "secretA": "sa-2", "secretB": "sb-2", "rotation": 0 })),
                        obj(json!({ "id": "v-3", "code": "c", "label": "C", "secretA": "sa-3", "secretB": "sb-3", "rotation": 0 })),
                    ],
                    &["code"],
                    &["label", "secretA", "secretB"],
                    UpsertManyOptions {
                        only_if_changed: true,
                        batch: None,
                    },
                )
                .unwrap();
            assert_eq!(
                first.iter().map(|u| u.status).collect::<Vec<_>>(),
                vec![UpsertStatus::Inserted; 3]
            );

            // Second upsert: v-1 changes secretA only, v-2 clears secretB to null,
            // v-3 is unchanged, v-4 is newly inserted. Must execute ONE batched UPDATE!
            traced.lock().unwrap().clear();
            let second = repo
                .upsert_many(
                    &[
                        obj(json!({ "id": "v-x1", "code": "a", "label": "A", "secretA": "sa-1b", "secretB": "sb-1", "rotation": 0 })),
                        obj(json!({ "id": "v-x2", "code": "b", "label": "B", "secretA": "sa-2", "secretB": null, "rotation": 0 })),
                        obj(json!({ "id": "v-x3", "code": "c", "label": "C", "secretA": "sa-3", "secretB": "sb-3", "rotation": 0 })),
                        obj(json!({ "id": "v-4", "code": "d", "label": "D", "secretA": "sa-4", "secretB": "sb-4", "rotation": 0 })),
                    ],
                    &["code"],
                    &["label", "secretA", "secretB"],
                    UpsertManyOptions {
                        only_if_changed: true,
                        batch: None,
                    },
                )
                .unwrap();
            assert_eq!(second[0].status, UpsertStatus::Updated);
            assert_eq!(second[0].row["secretA"], "sa-1b");
            assert_eq!(second[0].row["secretB"], "sb-1");
            assert_eq!(second[0].row["rotation"], 1);
            assert_eq!(second[1].status, UpsertStatus::Updated);
            assert_eq!(second[1].row["secretA"], "sa-2");
            assert_eq!(second[1].row["secretB"], Value::Null);
            assert_eq!(second[1].row["rotation"], 1);
            assert_eq!(second[2].status, UpsertStatus::Unchanged);
            assert_eq!(second[2].row["rotation"], 0);
            assert_eq!(second[3].status, UpsertStatus::Inserted);
            assert_eq!(second[3].row["secretA"], "sa-4");

            let reseal_updates: Vec<String> = traced
                .lock()
                .unwrap()
                .iter()
                .filter(|sql| sql.contains("UPDATE vault SET"))
                .cloned()
                .collect();
            assert_eq!(reseal_updates.len(), 1, "{reseal_updates:#?}");
            assert!(
                reseal_updates[0].starts_with("WITH _v("),
                "{}",
                reseal_updates[0]
            );
        }

        struct MockNoteRules;

        impl Rules for MockNoteRules {
            fn create(
                &self,
                connection: &rusqlite::Connection,
                create: CoreCreate<'_>,
            ) -> Result<String, Error> {
                let id = create.fields["id"].as_str().unwrap().to_owned();
                connection
                    .execute(
                        "INSERT INTO note (id, slug, title, author, status) VALUES (?1, ?2, ?3, ?4, 'draft')",
                        rusqlite::params![
                            &id,
                            create.fields["slug"].as_str().unwrap(),
                            create.fields["title"].as_str().unwrap(),
                            create.fields["author"].as_str().unwrap(),
                        ],
                    )
                    .map_err(|e| Error::Database(e.to_string()))?;
                Ok(id)
            }

            fn update(
                &self,
                connection: &rusqlite::Connection,
                update: CoreUpdate<'_>,
            ) -> Result<(), Error> {
                let current_author: String = connection
                    .query_row(
                        "SELECT author FROM note WHERE id = ?1",
                        [&update.key],
                        |r| r.get(0),
                    )
                    .map_err(|e| Error::Database(e.to_string()))?;
                if let Some(next_author) = update.fields.get("author").and_then(Value::as_str) {
                    if next_author != current_author {
                        return Err(Error::Refused(Box::new(Refusal {
                            status: 422,
                            code: "invalid_instance".to_owned(),
                            message: "author is constant".to_owned(),
                            details: Value::Null,
                        })));
                    }
                }
                if let Some(title) = update.fields.get("title").and_then(Value::as_str) {
                    connection
                        .execute(
                            "UPDATE note SET title = ?1 WHERE id = ?2",
                            rusqlite::params![title, &update.key],
                        )
                        .map_err(|e| Error::Database(e.to_string()))?;
                }
                Ok(())
            }

            fn delete(
                &self,
                _connection: &rusqlite::Connection,
                _delete: CoreDelete<'_>,
            ) -> Result<(), Error> {
                unreachable!()
            }

            fn operation(
                &self,
                _connection: &rusqlite::Connection,
                _operation: CoreOperation<'_>,
            ) -> Result<Value, Error> {
                unreachable!()
            }
        }

        #[test]
        fn sqlite_behavior_upsert_many_runs_through_core_and_rolls_back_atomically() {
            let conn = rusqlite::Connection::open_in_memory().unwrap();
            conn.execute_batch(
                "CREATE TABLE note (id TEXT PRIMARY KEY, slug TEXT NOT NULL UNIQUE, title TEXT NOT NULL, author TEXT NOT NULL, status TEXT NOT NULL);",
            )
            .unwrap();
            let def = sqlite_definition();
            let rules = MockNoteRules;
            let orm = Repositories::new(&conn, &def).unwrap().with_rules(&rules);
            let repo = orm.table("Note").unwrap();

            // First batch inserts two notes through the core.
            let created = repo
                .upsert_many(
                    &[
                        obj(json!({ "id": "n-1", "slug": "s-1", "title": "One", "author": "alice" })),
                        obj(json!({ "id": "n-2", "slug": "s-2", "title": "Two", "author": "alice" })),
                    ],
                    &["slug"],
                    &["title"],
                    UpsertManyOptions {
                        only_if_changed: true,
                        batch: None,
                    },
                )
                .unwrap();
            assert_eq!(created[0].status, UpsertStatus::Inserted);
            assert_eq!(created[0].row["status"], "draft");
            assert_eq!(created[1].status, UpsertStatus::Inserted);

            // Second batch updates s-1, leaves s-2 unchanged, and inserts s-3.
            let updated = repo
                .upsert_many(
                    &[
                        obj(json!({ "id": "n-x1", "slug": "s-1", "title": "One Revised", "author": "alice" })),
                        obj(json!({ "id": "n-x2", "slug": "s-2", "title": "Two", "author": "alice" })),
                        obj(json!({ "id": "n-3", "slug": "s-3", "title": "Three", "author": "alice" })),
                    ],
                    &["slug"],
                    &["title"],
                    UpsertManyOptions {
                        only_if_changed: true,
                        batch: None,
                    },
                )
                .unwrap();
            assert_eq!(updated[0].status, UpsertStatus::Updated);
            assert_eq!(updated[0].row["title"], "One Revised");
            assert_eq!(updated[1].status, UpsertStatus::Unchanged);
            assert_eq!(updated[2].status, UpsertStatus::Inserted);

            // Third batch: input 0 inserts s-4, input 1 tries to change s-1's constant author -> refused,
            // and SAVEPOINT rollback ensures s-4 was NOT persisted!
            let refused = repo.upsert_many(
                &[
                    obj(json!({ "id": "n-4", "slug": "s-4", "title": "Four", "author": "alice" })),
                    obj(json!({ "id": "n-x3", "slug": "s-1", "title": "One Again", "author": "bob" })),
                ],
                &["slug"],
                &["title", "author"],
                UpsertManyOptions::default(),
            );
            assert!(
                matches!(refused, Err(Error::Refused(ref r)) if r.code == "invalid_instance"),
                "{refused:?}"
            );
            let count: i64 = conn
                .query_row("SELECT COUNT(*) FROM note WHERE slug = 's-4'", [], |r| {
                    r.get(0)
                })
                .unwrap();
            assert_eq!(
                count, 0,
                "s-4 must roll back when s-1's core update refuses"
            );
        }

        fn typed_vault_definition() -> Definition {
            serde_json::from_str(
                r#"{
                "dialect": "sqlite",
                "defaultLimit": 100,
                "maxParameters": 999,
                "clauses": {
                    "eq": "%s = ?%d",
                    "ne": "%s IS NOT ?%d",
                    "gt": "%s > ?%d",
                    "gte": "%s >= ?%d",
                    "lt": "%s < ?%d",
                    "lte": "%s <= ?%d",
                    "ilike": "%s LIKE ?%d",
                    "in": "%s IN (%s)",
                    "noneOf": "(%s IN (%s)) IS NOT 1",
                    "isNull": "%s IS NULL",
                    "isNotNull": "%s IS NOT NULL",
                    "search": "",
                    "exists": "EXISTS (%s)",
                    "notExists": "NOT EXISTS (%s)",
                    "set": "%s = ?%d",
                    "setNull": "%s = NULL",
                    "pageKey": "page_key.%s",
                    "placeholder": "?%d",
                    "default": "NULL",
                    "or": " OR ",
                    "group": "(%s)",
                    "where": " WHERE ",
                    "and": " AND ",
                    "orderBy": " ORDER BY ",
                    "orderTerm": "%s %s",
                    "limit": " LIMIT %d",
                    "offset": " OFFSET %d",
                    "setExcluded": "%s = EXCLUDED.%s",
                    "excluded": "EXCLUDED.%s",
                    "changed": "(%s) IS NOT (%s)",
                    "never": "0",
                    "null": "NULL",
                    "notIn": "%s NOT IN (%s)"
                },
                "tx": {
                    "begin": "BEGIN",
                    "isolation": "",
                    "readOnly": "",
                    "savepoint": "SAVEPOINT %s",
                    "release": "RELEASE SAVEPOINT %s",
                    "rollbackTo": "ROLLBACK TO SAVEPOINT %s",
                    "savepointPrefix": "sp_",
                    "isolationLevels": {}
                },
                "tables": [
                    {
                        "name": "VaultTyped",
                        "table": "vault_typed",
                        "key": "id",
                        "columns": [
                            { "name": "id", "column": "\"id\"", "field": "id", "qualified": "vault_typed.\"id\"", "key": true, "required": true, "sortable": true },
                            { "name": "code", "column": "\"code\"", "field": "code", "qualified": "vault_typed.\"code\"", "required": true, "sortable": true, "filter": ["eq"] },
                            { "name": "ssn", "column": "\"ssn\"", "field": "ssn", "qualified": "vault_typed.\"ssn\"", "required": true, "encrypted": true, "blindIndexColumn": "\"ssn_bidx\"", "blindIndexQualified": "vault_typed.\"ssn_bidx\"", "filter": ["eq", "in", "isNull"] },
                            { "name": "salary", "column": "\"salary\"", "field": "salary", "qualified": "vault_typed.\"salary\"", "required": true, "encrypted": true, "encryptedTag": "number", "blindIndexColumn": "\"salary_bidx\"", "blindIndexQualified": "vault_typed.\"salary_bidx\"", "filter": ["eq", "in", "isNull"] },
                            { "name": "verified", "column": "\"verified\"", "field": "verified", "qualified": "vault_typed.\"verified\"", "required": true, "encrypted": true, "encryptedTag": "boolean" },
                            { "name": "tags", "column": "\"tags\"", "field": "tags", "qualified": "vault_typed.\"tags\"", "required": true, "encrypted": true, "encryptedTag": "list.string" },
                            { "name": "profile", "column": "\"profile\"", "field": "profile", "qualified": "vault_typed.\"profile\"", "encrypted": true, "encryptedTag": "Profile" },
                            { "name": "altCode", "column": "\"alt_code\"", "field": "altCode", "qualified": "vault_typed.\"alt_code\"", "encrypted": true, "blindIndexColumn": "\"alt_code_bidx\"", "blindIndexQualified": "vault_typed.\"alt_code_bidx\"", "filter": ["eq", "in", "isNull"] }
                        ],
                        "statements": {
                            "columns": "\"id\", \"code\", \"ssn\", \"salary\", \"verified\", \"tags\", \"profile\", \"alt_code\"",
                            "qualifiedColumns": "\"id\", \"code\", \"ssn\", \"salary\", \"verified\", \"tags\", \"profile\", \"alt_code\"",
                            "selectColumn": "%s",
                            "getOne": "SELECT \"id\", \"code\", \"ssn\", \"salary\", \"verified\", \"tags\", \"profile\", \"alt_code\" FROM vault_typed WHERE \"id\" = ?1",
                            "getOneFields": "SELECT %s FROM vault_typed WHERE \"id\" = ?1",
                            "getMany": "SELECT \"id\", \"code\", \"ssn\", \"salary\", \"verified\", \"tags\", \"profile\", \"alt_code\" FROM vault_typed WHERE \"id\" IN (%s)",
                            "live": "",
                            "liveWhere": "",
                            "liveCondition": "",
                            "findOne": "SELECT %s FROM vault_typed%s%s LIMIT 1",
                            "findMany": "SELECT %s FROM vault_typed%s%s%s",
                            "count": "SELECT count(*) AS n FROM vault_typed%s",
                            "page": "SELECT %s FROM vault_typed%s%s LIMIT %d",
                            "pageAfterKey": "vault_typed.\"id\" %s %s",
                            "pageAfter": "%s %s (SELECT %s FROM vault_typed AS page_key WHERE page_key.\"id\" = %s)",
                            "pageOrder": " ORDER BY %s %s",
                            "pageTiebreak": ", vault_typed.\"id\" %s",
                            "pageKeyExists": "SELECT 1 FROM vault_typed WHERE \"id\" = ?1",
                            "insert": "INSERT INTO vault_typed (%s) VALUES (%s) RETURNING %s",
                            "insertMany": "INSERT INTO vault_typed (%s) VALUES %s RETURNING %s",
                            "update": "UPDATE vault_typed SET %s WHERE \"id\" = ?%d",
                            "returning": " RETURNING \"id\", \"code\", \"ssn\", \"salary\", \"verified\", \"tags\", \"profile\", \"alt_code\"",
                            "updateMany": "UPDATE vault_typed SET %s%s",
                            "updatedAt": "",
                            "updatedBy": "",
                            "upsert": "INSERT INTO vault_typed (%s) VALUES %s ON CONFLICT (%s) DO UPDATE SET %s%s RETURNING \"id\", \"code\", \"ssn\", \"salary\", \"verified\", \"tags\", \"profile\", \"alt_code\"",
                            "upsertMany": "INSERT INTO vault_typed (%s) VALUES %s ON CONFLICT (%s) DO UPDATE SET %s%s RETURNING \"id\", \"code\", \"ssn\", \"salary\", \"verified\", \"tags\", \"profile\", \"alt_code\"",
                            "softDelete": "",
                            "softDeleteMany": "",
                            "delete": "DELETE FROM vault_typed WHERE \"id\" = ?1",
                            "deleteMany": "DELETE FROM vault_typed%s",
                            "stale": "SELECT \"id\", \"ssn\", \"salary\", \"verified\", \"tags\", \"profile\", \"alt_code\", \"ssn_bidx\", \"salary_bidx\", \"alt_code_bidx\" FROM vault_typed WHERE (\"ssn\" NOT LIKE ?1 OR (\"ssn\" IS NOT NULL AND (\"ssn_bidx\" IS NULL OR \"ssn_bidx\" NOT LIKE 'b1:' || SUBSTR(?1, 4)))) OR (\"salary\" NOT LIKE 'v2:' || SUBSTR(?1, 4) OR (\"salary\" IS NOT NULL AND (\"salary_bidx\" IS NULL OR \"salary_bidx\" NOT LIKE 'b1:' || SUBSTR(?1, 4)))) OR \"verified\" NOT LIKE 'v2:' || SUBSTR(?1, 4) OR \"tags\" NOT LIKE 'v2:' || SUBSTR(?1, 4) OR (\"profile\" IS NOT NULL AND \"profile\" NOT LIKE 'v2:' || SUBSTR(?1, 4)) OR (\"alt_code\" IS NOT NULL AND (\"alt_code\" NOT LIKE ?1 OR (\"alt_code_bidx\" IS NULL OR \"alt_code_bidx\" NOT LIKE 'b1:' || SUBSTR(?1, 4)))) ORDER BY \"id\" LIMIT ?2",
                            "reseal": "UPDATE vault_typed SET \"ssn\" = ?1, \"salary\" = ?2, \"verified\" = ?3, \"tags\" = ?4, \"profile\" = ?5, \"alt_code\" = ?6, \"ssn_bidx\" = ?7, \"salary_bidx\" = ?8, \"alt_code_bidx\" = ?9 WHERE \"id\" = ?10 AND \"ssn\" IS ?11 AND \"salary\" IS ?12 AND \"verified\" IS ?13 AND \"tags\" IS ?14 AND \"profile\" IS ?15 AND \"alt_code\" IS ?16"
                        },
                        "uniqueKeys": {
                            "code": {
                                "name": "code",
                                "fields": ["code"],
                                "columns": ["code"],
                                "conflict": "\"code\"",
                                "keep": "\"code\" = vault_typed.\"code\"",
                                "rows": "SELECT \"id\", \"code\", \"ssn\", \"salary\", \"verified\", \"tags\", \"profile\", \"alt_code\" FROM vault_typed WHERE (\"code\") IN (%s)"
                            }
                        }
                    }
                ]
            }"#,
            )
            .unwrap()
        }

        fn open_typed_vault_conn() -> rusqlite::Connection {
            let conn = rusqlite::Connection::open_in_memory().unwrap();
            conn.execute_batch(
                r#"
                CREATE TABLE vault_typed (
                  "id" TEXT NOT NULL PRIMARY KEY,
                  "code" TEXT NOT NULL UNIQUE,
                  "ssn" TEXT NOT NULL,
                  "ssn_bidx" TEXT,
                  "salary" TEXT NOT NULL,
                  "salary_bidx" TEXT,
                  "verified" TEXT NOT NULL,
                  "tags" TEXT NOT NULL,
                  "profile" TEXT,
                  "alt_code" TEXT,
                  "alt_code_bidx" TEXT
                );
                CREATE INDEX idx_vault_typed_ssn_bidx ON vault_typed ("ssn_bidx");
                CREATE INDEX idx_vault_typed_salary_bidx ON vault_typed ("salary_bidx");
                CREATE INDEX idx_vault_typed_alt_code_bidx ON vault_typed ("alt_code_bidx");
                "#,
            )
            .unwrap();
            conn
        }

        fn assert_vault_rotation_and_errors(
            conn: &rusqlite::Connection,
            def: &Definition,
            key1: &str,
            key2: &str,
            key_wrong: &str,
        ) {
            use crate::orm::FindOptions;
            let ring_rot = FieldKeyring::parse(&format!("{key2},{key1}")).unwrap();
            let ring2 = FieldKeyring::parse(key2).unwrap();
            let ring_wrong = FieldKeyring::parse(key_wrong).unwrap();

            // Key rotation: [key2, key1] finds key1 rows BEFORE reencrypt!
            let orm_rot = Repositories::new(conn, def).unwrap().with_keys(&ring_rot);
            let repo_rot = orm_rot.table("VaultTyped").unwrap();
            assert_eq!(
                repo_rot
                    .find_many(
                        Some(&obj(json!({ "ssn": { "eq": "111-11-1111" } }))),
                        &FindOptions::default(),
                    )
                    .unwrap()
                    .rows
                    .len(),
                1
            );
            assert_eq!(repo_rot.reencrypt(Some(100)).unwrap(), 2);
            assert_eq!(repo_rot.reencrypt(Some(100)).unwrap(), 0);

            // After dropping key1, [key2] alone reads and matches via blind index!
            let orm2 = Repositories::new(conn, def).unwrap().with_keys(&ring2);
            let repo2 = orm2.table("VaultTyped").unwrap();
            assert_eq!(
                repo2
                    .find_many(
                        Some(&obj(json!({ "salary": { "eq": 225000 } }))),
                        &FindOptions::default(),
                    )
                    .unwrap()
                    .rows
                    .len(),
                1
            );
            let loaded = repo2.get_one(&json!("v-1")).unwrap();
            assert_eq!(loaded["profile"], json!({ "city": "SF", "rank": 1 }));

            // Wrong key returns Error::Encryption naming unknown key.
            let orm_wrong = Repositories::new(conn, def).unwrap().with_keys(&ring_wrong);
            let err = orm_wrong
                .table("VaultTyped")
                .unwrap()
                .get_one(&json!("v-1"))
                .unwrap_err();
            assert!(
                matches!(err, Error::Encryption(ref msg) if msg.contains("unknown") || msg.contains("key")),
                "expected unknown-key Error::Encryption, got {err:?}"
            );

            // Tampered type tag returns Error::Encryption naming type mismatch.
            let cur_sal: String = conn
                .query_row("SELECT salary FROM vault_typed WHERE id = 'v-1'", [], |r| {
                    r.get(0)
                })
                .unwrap();
            conn.execute(
                "UPDATE vault_typed SET salary = ?1 WHERE id = 'v-1'",
                [cur_sal.replacen(":number:", ":boolean:", 1)],
            )
            .unwrap();
            let err = repo2.get_one(&json!("v-1")).unwrap_err();
            assert!(
                matches!(err, Error::Encryption(ref msg) if msg.contains("type")),
                "expected type-mismatch Error::Encryption, got {err:?}"
            );
        }

        fn assert_vault_updates_and_upserts(
            conn: &rusqlite::Connection,
            def: &Definition,
            ring1: &FieldKeyring,
        ) {
            use crate::orm::{FindOptions, UpsertOptions, WriteOptions};
            let orm1 = Repositories::new(conn, def).unwrap().with_keys(ring1);
            let repo1 = orm1.table("VaultTyped").unwrap();

            // UpdateOne updates blind index and clears it on null.
            repo1
                .update_one(
                    &json!("v-1"),
                    &obj(json!({ "salary": 195000, "altCode": null })),
                    &WriteOptions::default(),
                )
                .unwrap();
            assert_eq!(
                repo1
                    .find_many(
                        Some(&obj(json!({ "salary": { "eq": 195000 } }))),
                        &FindOptions::default(),
                    )
                    .unwrap()
                    .rows
                    .len(),
                1
            );
            assert_eq!(
                repo1
                    .find_many(
                        Some(&obj(json!({ "altCode": { "isNull": true } }))),
                        &FindOptions::default(),
                    )
                    .unwrap()
                    .rows
                    .len(),
                2
            );

            // UpsertOne and UpsertMany keep typed ciphertexts & blind indexes in sync.
            let up = repo1
                .upsert_one(
                    &obj(json!({
                        "id": "v-x1",
                        "code": "u-alice",
                        "ssn": "111-11-1111",
                        "salary": 195000,
                        "verified": true,
                        "tags": ["vip"],
                        "altCode": "ALT-2"
                    })),
                    &["code"],
                    &obj(json!({ "salary": 199000, "altCode": "ALT-2" })),
                    UpsertOptions::default(),
                )
                .unwrap();
            assert_eq!(up.status, UpsertStatus::Updated);
            assert_eq!(up.row["salary"], 199000);
            assert_eq!(
                repo1
                    .find_many(
                        Some(&obj(json!({ "altCode": { "eq": "ALT-2" } }))),
                        &FindOptions::default(),
                    )
                    .unwrap()
                    .rows
                    .len(),
                1
            );

            let up_many = repo1
                .upsert_many(
                    &[obj(json!({
                        "id": "v-x2",
                        "code": "u-bob",
                        "ssn": "222-22-2222",
                        "salary": 225000,
                        "verified": true,
                        "tags": ["staff"],
                        "altCode": "ALT-B"
                    }))],
                    &["code"],
                    &["salary", "verified", "tags", "altCode"],
                    UpsertManyOptions::default(),
                )
                .unwrap();
            assert_eq!(up_many[0].status, UpsertStatus::Updated);
            assert_eq!(up_many[0].row["tags"], json!(["staff"]));
            assert_eq!(
                repo1
                    .find_many(
                        Some(&obj(json!({ "salary": { "eq": 225000 } }))),
                        &FindOptions::default(),
                    )
                    .unwrap()
                    .rows
                    .len(),
                1
            );
        }

        #[test]
        fn sqlite_typed_encrypted_and_blind_index_rotation() {
            use crate::orm::FindOptions;

            let key1 = "AQIDBAUGBwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyA=";
            let key2 = "ZWZnaGlqa2xtbm9wcXJzdHV2d3h5ent8fX5/gIGCg4Q=";
            let key_wrong = "//////////////////////////////////////////8=";

            let conn = open_typed_vault_conn();
            let def = typed_vault_definition();
            let ring1 = FieldKeyring::parse(key1).unwrap();
            let orm1 = Repositories::new(&conn, &def).unwrap().with_keys(&ring1);
            let repo1 = orm1.table("VaultTyped").unwrap();

            let alice = repo1
                .create_one(&obj(json!({
                    "id": "v-1",
                    "code": "u-alice",
                    "ssn": "111-11-1111",
                    "salary": 185000.5,
                    "verified": true,
                    "tags": ["vip", "founder"],
                    "profile": { "city": "SF", "rank": 1 },
                    "altCode": "ALT-A"
                })))
                .unwrap();
            assert_eq!(alice["ssn"], "111-11-1111");
            assert_eq!(alice["salary"], 185000.5);
            assert_eq!(alice["verified"], true);
            assert_eq!(alice["tags"], json!(["vip", "founder"]));
            assert_eq!(alice["profile"], json!({ "city": "SF", "rank": 1 }));
            assert_eq!(alice["altCode"], "ALT-A");

            let created = repo1
                .create_many(&[obj(json!({
                    "id": "v-2",
                    "code": "u-bob",
                    "ssn": "222-22-2222",
                    "salary": 210000,
                    "verified": false,
                    "tags": ["eng"],
                    "profile": null,
                    "altCode": null
                }))])
                .unwrap();
            assert_eq!(created[0]["salary"], 210000);
            assert_eq!(created[0]["verified"], false);
            assert!(created[0]["altCode"].is_null());

            // Check raw ciphertext & blind index format in SQLite.
            let (raw_ssn, raw_ssn_bidx, raw_sal, raw_sal_bidx): (String, String, String, String) =
                conn.query_row(
                    "SELECT ssn, ssn_bidx, salary, salary_bidx FROM vault_typed WHERE id = 'v-1'",
                    [],
                    |r| Ok((r.get(0)?, r.get(1)?, r.get(2)?, r.get(3)?)),
                )
                .unwrap();
            assert!(raw_ssn.starts_with("v1:"));
            assert!(raw_ssn_bidx.starts_with("b1:"));
            assert!(raw_sal.starts_with("v2:") && raw_sal.contains(":number:"));
            assert!(raw_sal_bidx.starts_with("b1:"));

            // Blind index eq, in, isNull filters.
            let eq_res = repo1
                .find_many(
                    Some(&obj(json!({ "ssn": { "eq": "111-11-1111" } }))),
                    &FindOptions::default(),
                )
                .unwrap();
            assert_eq!(eq_res.rows.len(), 1);
            assert_eq!(eq_res.rows[0]["code"], "u-alice");

            let in_res = repo1
                .find_many(
                    Some(&obj(json!({ "salary": { "in": [185000.5, 210000] } }))),
                    &FindOptions::default(),
                )
                .unwrap();
            assert_eq!(in_res.rows.len(), 2);

            let null_res = repo1
                .find_many(
                    Some(&obj(json!({ "altCode": { "isNull": true } }))),
                    &FindOptions::default(),
                )
                .unwrap();
            assert_eq!(null_res.rows.len(), 1);
            assert_eq!(null_res.rows[0]["code"], "u-bob");

            // Range and non-blind-indexed filters must be refused.
            assert!(repo1
                .find_many(
                    Some(&obj(json!({ "salary": { "gt": 100000 } }))),
                    &FindOptions::default(),
                )
                .is_err());
            assert!(repo1
                .find_many(
                    Some(&obj(json!({ "verified": { "eq": true } }))),
                    &FindOptions::default(),
                )
                .is_err());

            assert_vault_updates_and_upserts(&conn, &def, &ring1);
            assert_vault_rotation_and_errors(&conn, &def, key1, key2, key_wrong);
        }
    }
}
