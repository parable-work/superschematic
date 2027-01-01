//! What a hook reads and writes through (D103). A [`View`] is a guard's and
//! a validation's: the use's config, the row as the run has it, the
//! caller, the time, whether the caller holds a permission, and reads. A
//! [`Cx`] is an initializer's, a handler's, a deadline's and an
//! after-change hook's: a view that also sets the use's owned fields,
//! writes its sub-table rows, emits events about its row, arms and clears its
//! deadlines, makes keys, calls an operation of a use of its row or of
//! another row, and creates rows. A [`ConfigCx`] is a config change's,
//! which reads alone.
//!
//! A read answers from the host's answers or stops the run with the
//! request (`ctx.read(...)?`): the host reads, adds the answer and runs the
//! command again, and the same hooks reach the same read and get the
//! answer. A read returns the state the host read; the hook's own row as
//! the run changes it is the context's own and owned fields, and its own
//! sub-tables as the run changes them are [`View::sub_rows`].
//!
//! A use writes only its own state: its owned fields and sub-tables, by
//! their declared names, and its deadlines, on the row it runs on. It
//! reaches another use's state, on its row or another, through that use's
//! operations ([`Cx::call`], [`Cx::call_on`]). An operation's handler also
//! writes its row's own fields, held to an update's validation and guards
//! ([`Cx::update`], D103's step 4: Revisions' approve), and any writing hook
//! writes the own fields of a row, its own or another, as an update of its
//! own that the row's validation, guards and after-change hooks meet
//! ([`Cx::update_on`], #818: a Reactions rule's set). The command's own
//! operation may write nothing at all ([`Cx::unchanged`]), as an idempotent
//! one does.
//!
//! An operation of the table as a whole (D104) runs on no row
//! ([`View::on_table`]): it reads the rows of a type through
//! [`View::read_rows`], or those its caller may read through
//! [`View::read_rows_as_caller`], asks the uses that implement a contract
//! about each ([`View::ask`]), and reaches a row only through
//! [`Cx::call_on`] and [`Cx::create_row`]; a write of its own state is a
//! defect.

use std::collections::BTreeMap;
use std::ops::Deref;

use serde_json::{Map, Value};

use crate::behavior::{ContractQuery, Hook, OperationCall, Stop};
use crate::changes::{DeadlineChange, OutboxEvent, SharedRowChange, SubRowChange, SubRowWrite};
use crate::command::Caller;
use crate::reads::{
    Answer, Condition, Cursor, KeyedRow, LinkedRows, LockKey, ReadRequest, Row, SharedRow, Side,
    SubRow, SubRowsPage, TableRef, Walk,
};
use crate::refusal::{Refusal, Veto};
use crate::run::{Frame, Run};
use crate::spec::{Anchor, TypeSpec};

/// A read-only context: a guard's and a validation's, and what a [`Cx`]
/// reads through.
pub struct View<'r, C> {
    pub(crate) run: &'r Run<'r>,
    pub(crate) frame: Frame<'r>,
    pub(crate) index: usize,
    pub(crate) config: &'r C,
    pub(crate) action: &'r str,
    pub(crate) precondition: Option<&'r Value>,
}

impl<'r, C> View<'r, C> {
    /// The use's parsed config.
    pub fn config(&self) -> &'r C {
        self.config
    }

    /// The view of the same use, row and request with another config, one
    /// the use's own holds: what a behavior whose declaration states its
    /// rules (D103's step 5) hands the code of a rule it shares with
    /// another behavior, as the declarative vocabulary hands Constants' and
    /// StateRules' rules the part of its config they read.
    pub fn with_config<D>(&self, config: &'r D) -> View<'r, D> {
        View {
            run: self.run,
            frame: self.frame,
            index: self.index,
            config,
            action: self.action,
            precondition: self.precondition,
        }
    }

    /// The name of the type of the row the hook runs on.
    pub fn type_name(&self) -> &'r str {
        &self.frame.spec.name
    }

    /// The use's id: the behavior's name on a type anchor, the field's on a
    /// field anchor.
    pub fn use_id(&self) -> &'r str {
        self.frame.uses[self.index].spec.id()
    }

    /// The use's behavior's name.
    pub fn behavior(&self) -> &'r str {
        &self.frame.uses[self.index].spec.behavior
    }

    pub fn anchor(&self) -> &'r Anchor {
        &self.frame.uses[self.index].spec.anchor
    }

    /// The field a field anchor names; `None` on a type anchor.
    pub fn field(&self) -> Option<&'r str> {
        self.frame.uses[self.index].spec.field()
    }

    /// What a veto refuses: `create`, `update`, `delete`, an operation's
    /// name or a deadline's.
    pub fn action(&self) -> &'r str {
        self.action
    }

    /// The key of the row the hook runs on; `None` for a create the host
    /// keys, and for an operation of the table as a whole.
    pub fn key(&self) -> Option<&'r str> {
        self.frame.key
    }

    /// Whether the hook runs on the table as a whole, for an operation of
    /// a table (D104): no row, so `own`, `get` and `version` read nothing
    /// and a write of the row's state is a defect.
    pub fn on_table(&self) -> bool {
        self.run.on_table(self.frame)
    }

    /// The command's time, in epoch milliseconds.
    pub fn now(&self) -> i64 {
        self.run.command.now
    }

    pub fn caller(&self) -> &'r Caller {
        &self.run.command.caller
    }

    /// The use's own entry of the command's preconditions, in a guard asked
    /// about the command's own update, delete or operation (D16, D104), or
    /// about a call a behavior makes as the caller's own request
    /// ([`Cx::call_as_caller`]), held to its behavior's precondition check
    /// before the row was read; `None` in every other hook, and in a guard
    /// asked about any other `call()`, a `call_on()` or a create, so a
    /// request a behavior's code makes for itself presents nothing.
    pub fn precondition(&self) -> Option<&'r Value> {
        self.precondition
    }

    /// The use's own entry of the command's preconditions, on the command's
    /// row, whatever the hook is asked about; `None` on another row. A guard
    /// asked about an operation's write of the row's own fields
    /// ([`Cx::update`]) is handed no [`View::precondition`], and reads here
    /// whether the command presented one (Lease's token, #1260).
    pub fn command_precondition(&self) -> Option<&'r Value> {
        if self.frame.row != self.run.top.row {
            return None;
        }
        self.run.command.preconditions.get(self.use_id())
    }

    /// Whether the caller holds a permission, as the core's matcher
    /// answers; a caller standing in for an end user holds none. An empty
    /// permission is a defect.
    pub fn can(&self, permission: &str) -> Hook<bool> {
        self.run.can(self.frame, self.index, permission)
    }

    /// The row's own fields as the run has them: before the change for a
    /// guard of an update, the new row's for a create, after the patch for
    /// an update's after-change hooks.
    pub fn own(&self) -> Map<String, Value> {
        self.run.rows.borrow()[self.frame.row].own.clone()
    }

    /// One own field; `None` when it has no value.
    pub fn own_field(&self, name: &str) -> Option<Value> {
        self.run.rows.borrow()[self.frame.row]
            .own
            .get(name)
            .filter(|value| !value.is_null())
            .cloned()
    }

    /// One of the use's owned fields as the run has it, its writes so far
    /// included; `None` when it has no value.
    pub fn get(&self, field: &str) -> Option<Value> {
        self.get_of(self.use_id(), field)
    }

    /// An owned field of another use of the row, by its use id; `None`
    /// when it has no value. A use reads another's state, and changes it
    /// only through its operations.
    pub fn get_of(&self, use_id: &str, field: &str) -> Option<Value> {
        self.run.rows.borrow()[self.frame.row]
            .owned
            .get(use_id)
            .and_then(|fields| fields.get(field))
            .filter(|value| !value.is_null())
            .cloned()
    }

    /// The version the host read the row at; `None` for a create.
    pub fn version(&self) -> Option<i64> {
        self.run.rows.borrow()[self.frame.row].version
    }

    /// Whether the command wrote one of the use's owned fields of the row, by
    /// its declared name, at the value it held too (#1360): what an
    /// after-change hook tells a value an operation of the command gave from
    /// one the row came with.
    pub fn wrote(&self, field: &str) -> bool {
        self.run.wrote(self.frame.row, self.use_id(), field)
    }

    /// Whether a use had the command take the row along (#1360): in the
    /// guards and the after-change hooks of a delete, a restore or a purge,
    /// true of every row but the command's own.
    pub fn taken_along(&self) -> bool {
        self.run.is_taken(self.frame.row)
    }

    /// The host's answer to a request, or a stop that asks for it.
    pub fn read(&self, request: &ReadRequest) -> Hook<&'r Answer> {
        self.held_to_a_caller(request)?;
        self.run.read(request)
    }

    /// The answers to several requests, in order, or a stop that asks for
    /// every one the host has not answered.
    pub fn read_many(&self, requests: &[ReadRequest]) -> Hook<Vec<&'r Answer>> {
        for request in requests {
            self.held_to_a_caller(request)?;
        }
        self.run.read_many(requests)
    }

    /// A row of a type by its key, as the host read it; `None` when the
    /// type has no row with the key.
    pub fn read_row(&self, type_name: &str, key: &str) -> Hook<Option<&'r Row>> {
        self.run.read_row(&ReadRequest::row(type_name, key))
    }

    /// Whether a type has any rows.
    pub fn has_rows(&self, type_name: &str) -> Hook<bool> {
        self.run.has_rows(type_name)
    }

    /// One page of the rows of a type whose own field holds a key, as the
    /// host read them, in key order: [`crate::LINKED_PAGE`] at most, after
    /// the key `after` when given. A rule over the rows that link to a row
    /// pages it to the end (Reactions' allTerminal); the run's own writes
    /// are not in it.
    pub fn read_linked(
        &self,
        type_name: &str,
        field: &str,
        key: &str,
        after: Option<&str>,
    ) -> Hook<&'r LinkedRows> {
        self.run
            .read_linked(&ReadRequest::linked(type_name, field, key, after))
    }

    /// One page of the rows of a type whose own field holds a key that the
    /// command's caller may read (by the linked table's `@audience` and row
    /// access rules), in key order: [`crate::LINKED_PAGE`] at most, after
    /// the key `after` when given. Used by caller-facing views such as
    /// Rollups' `read_view`; core rules (guards, Reactions) use
    /// [`Self::read_linked`] so their outcome never depends on the caller.
    pub fn read_linked_as_caller(
        &self,
        type_name: &str,
        field: &str,
        key: &str,
        after: Option<&str>,
    ) -> Hook<&'r LinkedRows> {
        self.run
            .read_linked(&ReadRequest::linked_as_caller(type_name, field, key, after))
    }

    /// One page of the rows of a type whose use's owned field holds a value,
    /// as the host read them, in key order: [`crate::LINKED_PAGE`] at most,
    /// after the key `after` when given. A rule over the rows a principal
    /// holds pages it to the end (Presence's releaseLeases over Lease's
    /// holder, D104); the run's own writes are not in it.
    pub fn read_holding(
        &self,
        type_name: &str,
        use_id: &str,
        field: &str,
        value: &Value,
        after: Option<&str>,
    ) -> Hook<&'r LinkedRows> {
        self.run.read_linked(&ReadRequest::holding(
            type_name,
            use_id,
            field,
            value.clone(),
            after,
        ))
    }

    /// One page of the live rows of a type, as the host read them
    /// ([`ReadRequest::Rows`], D104): those whose own fields `equal` names
    /// hold its values (null: no value), each with the sub-table rows
    /// `tables` names, in key order, [`crate::LINKED_PAGE`] at most, after
    /// the key `after` when given. A rule over a table's rows pages it to the
    /// end (Ordered's arrange); the run's own writes are not in it.
    pub fn read_rows(
        &self,
        type_name: &str,
        equal: &Map<String, Value>,
        tables: &[TableRef],
        after: Option<&str>,
    ) -> Hook<&'r LinkedRows> {
        self.run.read_linked(&ReadRequest::rows(
            type_name,
            equal.clone(),
            tables.to_vec(),
            after,
        ))
    }

    /// One page of the rows [`Self::read_rows`] reads, those the command's
    /// caller may read alone, by the table's `@audience` and row access
    /// rules ([`ReadRequest::RowsAsCaller`], #1260). An operation of the
    /// table that answers one of its rows reads this (Pool's pick), so it
    /// chooses among the rows its caller sees and says nothing of the
    /// others. The caller is the principal the host's reads keep to, and
    /// with none the one the command runs as ([`Self::caller`]). A rule
    /// whose outcome never depends on the caller reads
    /// [`Self::read_rows`].
    pub fn read_rows_as_caller(
        &self,
        type_name: &str,
        equal: &Map<String, Value>,
        tables: &[TableRef],
        after: Option<&str>,
    ) -> Hook<&'r LinkedRows> {
        self.run.read_linked(&ReadRequest::rows_as_caller(
            type_name,
            equal.clone(),
            tables.to_vec(),
            after,
        ))
    }

    /// The row of a type next before or after a value in the order of a
    /// use's owned field, as the host read it ([`ReadRequest::Neighbor`],
    /// #1316): among the live rows whose own fields hold `equal`'s values
    /// and whose key is none of `except`, the one whose value is nearest on
    /// that side, or none. A rule that places a row beside another reads
    /// this and not the group (Ordered's moveBefore); the run's own writes
    /// are not in it.
    #[allow(clippy::too_many_arguments)]
    pub fn read_neighbor(
        &self,
        type_name: &str,
        use_id: &str,
        field: &str,
        equal: &Map<String, Value>,
        value: &Value,
        side: Side,
        except: &[&str],
    ) -> Hook<Option<&'r KeyedRow>> {
        let rows = self.run.read_linked(&ReadRequest::neighbor(
            type_name,
            use_id,
            field,
            equal.clone(),
            value.clone(),
            side,
            except.iter().copied(),
        ))?;
        Ok(rows.rows.first())
    }

    /// The permissions each subject holds now, as the host answers them
    /// ([`ReadRequest::Permissions`], D200): a subject the host cannot
    /// answer for is absent. A rule that reads a permission again at a
    /// guard, after the caller who held it has gone, reads this.
    pub fn permissions_of(&self, subjects: &[String]) -> Hook<&'r BTreeMap<String, Vec<String>>> {
        self.run
            .read_permissions(&ReadRequest::permissions(subjects.iter().cloned()))
    }

    /// The permissions each subject holds now, and each Agent through its
    /// agent role (#625), in one answer by subject and by Agent: what a
    /// requirement whose Agents count through their roles reads.
    pub fn permissions_with_agents(
        &self,
        subjects: &[String],
        agents: &[String],
    ) -> Hook<&'r BTreeMap<String, Vec<String>>> {
        self.run
            .read_permissions(&ReadRequest::permissions_with_agents(
                subjects.iter().cloned(),
                agents.iter().cloned(),
            ))
    }

    /// The uses of a type whose behaviors' declarations implement a
    /// contract (D104), in the type's list order: each use's id. The
    /// command's own type reads no host; another's spec is read.
    pub fn implementers(&self, type_name: &str, contract: &str) -> Hook<Vec<String>> {
        self.run.implementers(type_name, contract)
    }

    /// The sub-tables a read across a type takes with each row so its uses
    /// that implement a contract can answer about it: every sub-table each
    /// such use's behavior declares, in list order and declaration order.
    pub fn contract_tables(&self, type_name: &str, contract: &str) -> Hook<Vec<TableRef>> {
        self.run.contract_tables(type_name, contract)
    }

    /// Asks every use of a row's type that implements a contract a query
    /// about the row (D104), as a read across the table gave it with the
    /// sub-tables [`View::contract_tables`] names, at the command's time:
    /// each implementer's use id and answer, in list order; none when no
    /// use implements it. Asking a contract the asking use's declaration
    /// does not list in `asks` is a defect; an implementer that answers no
    /// such query is the implementer's defect.
    pub fn ask(
        &self,
        type_name: &str,
        row: &KeyedRow,
        query: &ContractQuery<'_>,
    ) -> Hook<Vec<(String, Value)>> {
        self.run.ask(self.frame, self.index, type_name, row, query)
    }

    /// A row of any type as the run has it: with its writes so far applied
    /// when the run reached it, else the host's; `None` when the type has
    /// none of the key or the run deleted it.
    pub fn row_of(&self, type_name: &str, key: &str) -> Hook<Option<Row>> {
        self.run.row_of(type_name, key)
    }

    /// A row of any type that the command's caller may read (by its
    /// table's `@audience` and row access rules): a row the run reached as
    /// [`Self::row_of`] has it, and any other as the host answers it to the
    /// caller; `None` when the type has none of the key the caller may
    /// read. What a behavior reads of a row its caller names (a Comments
    /// ref block); a rule's own read uses [`Self::row_of`], so its outcome
    /// never depends on the caller.
    pub fn row_of_as_caller(&self, type_name: &str, key: &str) -> Hook<Option<Row>> {
        self.run.row_of_as_caller(type_name, key)
    }

    /// A row of any type that the command's caller may write (by the edit
    /// level of its table's `@audience` and its grants, #1360), as
    /// [`Self::row_of`] has it; `None` when the type has none of the key the
    /// caller may write. The host is asked even about a row the run reached,
    /// since reaching a row says nothing of what its caller may do with it.
    pub fn row_of_to_write(&self, type_name: &str, key: &str) -> Hook<Option<Row>> {
        self.run.row_of_to_write(type_name, key)
    }

    /// A soft-deleted row of a type by its key, as the host holds it
    /// (#1360); `None` when the type has none, a live row of the key and a
    /// table that keeps no deleted rows among them. What the run did to the
    /// row is not in it.
    pub fn row_deleted(&self, type_name: &str, key: &str) -> Hook<Option<&'r Row>> {
        self.run.read_row(&ReadRequest::row_deleted(type_name, key))
    }

    /// The live rows above a row of a type, nearest first, at most `depth`
    /// ([`ReadRequest::Above`], #1360): `field` is an own field that holds
    /// the key of another row of the type. With `as_caller`, those the
    /// command's caller may read alone, whatever hidden rows the walk went
    /// through. A key that comes twice is a cycle. The walk is the host's:
    /// a row the run wrote, its field among them, is where the host still
    /// holds it, so a rule that moves a row reads before it writes.
    pub fn read_above(
        &self,
        type_name: &str,
        field: &str,
        key: &str,
        depth: u32,
        as_caller: bool,
    ) -> Hook<&'r LinkedRows> {
        self.run
            .read_linked(&ReadRequest::above(type_name, field, key, depth, as_caller))
    }

    /// One page of the rows below a row of a type, by distance and then key
    /// ([`ReadRequest::Below`], #1360): at most `depth` levels down and
    /// `limit` rows, after the cursor when given, of the rows `walk` names
    /// (the live ones by default). As in [`Self::read_above`], the walk is
    /// the host's, and the run's own writes are not in it.
    #[allow(clippy::too_many_arguments)]
    pub fn read_below(
        &self,
        type_name: &str,
        field: &str,
        key: &str,
        depth: u32,
        limit: usize,
        after: Option<Cursor>,
        walk: Walk,
    ) -> Hook<&'r LinkedRows> {
        let request = ReadRequest::below(type_name, field, key, depth, limit, after, walk);
        self.held_to_a_caller(&request)?;
        self.run.read_linked(&request)
    }

    // held_to_a_caller refuses a read of the rows a caller may write that
    // does not ask as the caller (#1360): a host would have to guess whose
    // rows it means.
    fn held_to_a_caller(&self, request: &ReadRequest) -> Hook<()> {
        if request.writes_as_no_one() {
            return Err(self.defect("a read of the rows a caller may write asks as the caller"));
        }
        Ok(())
    }

    /// A sub-table's rows of any row, as the host read them, in key order:
    /// by the row's type and key, the use's id and the sub-table's
    /// declared name.
    pub fn read_sub_rows(
        &self,
        type_name: &str,
        key: &str,
        use_id: &str,
        table: &str,
    ) -> Hook<&'r [SubRow]> {
        self.run
            .read_sub_rows(&ReadRequest::sub_rows(type_name, key, use_id, table))
    }

    /// The rows of one of the use's own sub-tables on its row, in key order
    /// (by code point): the host's answer with the run's own writes so far
    /// applied in order (an insert adds, an update merges, a delete
    /// removes; a null value is no value). A row the run creates has none
    /// and reads no host. A table the declaration does not declare is a
    /// defect.
    pub fn sub_rows(&self, table: &str) -> Hook<Vec<SubRow>> {
        self.run.sub_rows(self.frame, self.index, table)
    }

    /// [`View::sub_rows`] that meet a condition (#588): the host is asked
    /// for those alone ([`ReadRequest::sub_rows_where`]), with the run's own
    /// writes applied, so a rule that reads a part of a sub-table (Retries'
    /// attempts in its window) reads no more. A condition on a field the
    /// table does not declare, or with a test a condition does not take, is
    /// a defect.
    pub fn sub_rows_where(&self, table: &str, condition: &Condition) -> Hook<Vec<SubRow>> {
        self.run
            .sub_rows_where(self.frame, self.index, table, Some(condition))
    }

    /// A page of the rows of one of the use's own sub-tables on its row
    /// (#1360): in key order or against it, past a key, at most so many, and
    /// without the values of the fields it leaves out, with the run's own
    /// writes applied as over the whole table. The host is asked for the
    /// page alone, so the last row of a long history, or a page of it, reads
    /// no more. A row the page leaves values out of answers `None` for them.
    /// A condition the table's fields do not fit, and a field to leave out
    /// that the table does not declare (its key among them), is a defect.
    pub fn sub_rows_page(&self, table: &str, page: &SubRowsPage) -> Hook<Vec<SubRow>> {
        self.run.sub_rows_page(self.frame, self.index, table, page)
    }

    /// How many rows one of the use's own sub-tables holds on its row, with
    /// the run's own writes applied (#587): the host's count, so a rule that
    /// needs the number and none of the values (Stock's next sequence)
    /// reads no row of the table. A row the run creates holds the rows the
    /// run wrote of it. A table the declaration does not declare is a
    /// defect, as for [`View::sub_rows`].
    pub fn count_sub_rows(&self, table: &str) -> Hook<u64> {
        self.run
            .count_sub_rows_where(self.frame, self.index, table, None)
    }

    /// [`View::count_sub_rows`] of the rows that meet a condition (#587),
    /// whose checks are [`View::sub_rows_where`]'s.
    pub fn count_sub_rows_where(&self, table: &str, condition: &Condition) -> Hook<u64> {
        self.run
            .count_sub_rows_where(self.frame, self.index, table, Some(condition))
    }

    /// The rows of one sub-table of a use of any row, as the run has them:
    /// the host's ([`ReadRequest::SubRows`]), with the run's own writes of
    /// that row's sub-table applied in order, in key order (by code point);
    /// a row the run creates reads no host, and one the run deleted, or
    /// found gone, has none. What a behavior that checks another row's
    /// state against its own reads (Budget's scope operations read the
    /// inner row's reservation, D104). A use the row's type lacks, and a
    /// table its behavior does not declare, is a defect.
    pub fn sub_rows_of(
        &self,
        type_name: &str,
        key: &str,
        use_id: &str,
        table: &str,
    ) -> Hook<Vec<SubRow>> {
        self.run
            .sub_rows_of(self.frame, self.index, type_name, key, use_id, table)
    }

    /// The row of a key of one of the use's shared tables, kept for the
    /// type's table as a whole ([`crate::TableDecl::shared`]): the host's
    /// ([`ReadRequest::SharedRow`]) with the run's own writes of it applied,
    /// with the version an update of it is held to; `None` when the table
    /// holds none of the key. A table the declaration does not declare
    /// shared is a defect.
    pub fn shared_row(&self, table: &str, key: &str) -> Hook<Option<SharedRow>> {
        self.run.shared_row(self.frame, self.index, table, key)
    }

    /// A type's live version, its uses and their configs; `None` when no
    /// type has the name. The command's own type is the version the command
    /// runs on, read from no host.
    pub fn read_spec(&self, type_name: &str) -> Hook<Option<&'r TypeSpec>> {
        self.run.read_spec(type_name)
    }

    /// The config a use of a type gives, as the type holds it (`{}` when it
    /// gives none): what a behavior that reads another type's Workflow
    /// reads its states' outcomes from. `None` when the type has no use
    /// with the id, or no type has the name.
    pub fn config_of(&self, type_name: &str, use_id: &str) -> Hook<Option<Value>> {
        Ok(self.read_spec(type_name)?.and_then(|spec| {
            spec.use_of(use_id)
                .map(|(_, entry)| entry.config_or_empty())
        }))
    }

    /// Holds the run until the host holds a lock: call it before the reads
    /// a rule across rows decides on.
    pub fn lock(&self, key: impl Into<LockKey>) -> Hook<()> {
        self.run.lock(key.into())
    }

    /// A refusal of the action by this use: `vetoed`, with the veto's
    /// reason, code and details. A code the declaration does not list is a
    /// defect instead.
    pub fn veto(&self, veto: impl Into<Veto>) -> Stop {
        self.run
            .veto_refusal(self.frame, self.index, self.action, veto.into())
    }

    /// A `forbidden` refusal: the caller lacks a permission the config
    /// names.
    pub fn forbidden(&self, message: impl Into<String>) -> Stop {
        Refusal::forbidden(message).into()
    }

    /// A defect in the behavior's code: `behavior_error`.
    pub fn defect(&self, message: impl Into<String>) -> Stop {
        self.run.defect_of(self.frame, self.index, message)
    }
}

/// A context that writes: an initializer's, a handler's, a deadline's and
/// an after-change hook's. It reads as a [`View`]. A read-only operation's
/// context refuses every write as a defect.
pub struct Cx<'r, C> {
    pub(crate) view: View<'r, C>,
    pub(crate) writable: bool,
    /// Whether this is the handler of the command's own operation, the one
    /// whose [`Cx::unchanged`] the core honors.
    pub(crate) own: bool,
    /// The call this is the handler of, when it is an operation's, the one
    /// context that writes its row's own fields ([`Cx::update`]).
    pub(crate) handler: Option<OperationCall<'r>>,
    /// Whether this is a deadline's handler, whose calls on its row a guard
    /// is told are the worker's requests ([`crate::GuardRequest`]'s
    /// `fired`).
    pub(crate) fired: bool,
}

impl<'r, C> Deref for Cx<'r, C> {
    type Target = View<'r, C>;

    fn deref(&self) -> &View<'r, C> {
        &self.view
    }
}

impl<'r, C> Cx<'r, C> {
    /// The context as a view.
    pub fn view(&self) -> &View<'r, C> {
        &self.view
    }

    /// The context of the same use and row with another config, one the
    /// use's own holds ([`View::with_config`]): it writes as this one does.
    pub fn with_config<D>(&self, config: &'r D) -> Cx<'r, D> {
        Cx {
            view: self.view.with_config(config),
            writable: self.writable,
            own: self.own,
            handler: self.handler,
            fired: self.fired,
        }
    }

    /// Whether the context writes: false in a read-only operation.
    pub fn writable(&self) -> bool {
        self.writable
    }

    // off_table refuses a write of the row's own state on the table as a
    // whole, which an operation of the table runs on (D104).
    fn off_table(&self, what: &str) -> Hook<()> {
        self.view
            .run
            .off_table(self.view.frame, self.view.index, what)
    }

    // writing refuses a write from a read-only context, and one after the
    // command's operation said it writes nothing.
    fn writing(&self, what: &str) -> Hook<()> {
        if !self.writable {
            return Err(self.defect(format!("{what}: a read-only operation writes nothing")));
        }
        if self.view.run.unchanged.get() {
            return Err(self.defect(format!("unchanged() and a write in one run: {what}")));
        }
        Ok(())
    }

    /// The command's operation writes nothing: its change set holds no
    /// write, the row's version stays where it is and no after-change hook
    /// runs, as the engine's `unchanged()` left an idempotent operation's
    /// call out of the log. Honored for the command's own operation; in a
    /// call, a deadline, an initializer or an after-change hook it does
    /// nothing, since the command writes what the rest of its run writes.
    /// A write in the same run, before it or after it, is a defect. A
    /// handler says it after every guard allowed the call; a use that
    /// answers its own operation as no change before any guard is asked,
    /// so that no other use's gate refuses it, does so in
    /// [`crate::Behavior::settle`] (D104).
    pub fn unchanged(&self) -> Hook<()> {
        if !self.own {
            return Ok(());
        }
        if let Some(what) = self.view.run.written() {
            return Err(self.defect(format!("unchanged() and a write in one run: {what}")));
        }
        self.view.run.unchanged.set(true);
        Ok(())
    }

    /// Sets one of the use's owned fields, by its declared name; null
    /// clears it.
    pub fn set(&self, field: &str, value: impl Into<Value>) -> Hook<()> {
        self.off_table(&format!("set({field})"))?;
        self.writing(&format!("set({field})"))?;
        let view = &self.view;
        let declaration = view.run.declaration(view.frame, view.index);
        if !declaration.has_field(field) {
            return Err(self.defect(format!(
                "set: {field} is not a field it declares ({})",
                listed(&declaration.fields)
            )));
        }
        view.run
            .set_owned(view.frame.row, view.use_id(), field, value.into());
        Ok(())
    }

    /// Writes the row's own fields with a JSON merge patch, from an
    /// operation's handler (D103's step 4; the engine's `update()`): the
    /// patch is held to an update's validation and to every use's guard,
    /// as a caller's update of the row is, though no guard is handed a
    /// precondition, since the command's are the operation's, and each is
    /// told the call this handler runs for ([`crate::GuardRequest::call`]);
    /// and the operation's after-change hooks hear the own fields as they were
    /// before it ([`crate::Change::Operation`]'s `before`). A field
    /// anchor's field is its behavior's, which no patch writes. A patch
    /// that leaves the fields as they are asks no guard and writes nothing.
    /// Answers whether it changed them. A patch that is not an object, and
    /// a call from any context but an operation's handler, is a defect.
    pub fn update(&self, patch: &Value) -> Hook<bool> {
        self.off_table("update()")?;
        self.writing("update()")?;
        let Some(call) = self.handler else {
            return Err(self.defect(
                "update() is an operation's: an initializer, a deadline and an after-change hook write the use's own state alone",
            ));
        };
        let Some(patch) = patch.as_object() else {
            return Err(self.defect(
                "update() takes a JSON merge patch of the row's own fields: a JSON object",
            ));
        };
        self.view
            .run
            .update_own(self.view.frame, self.view.index, call, patch, &Map::new())
    }

    /// Writes the row's own fields as [`Cx::update`] does, saying where each
    /// value came from (D73, the engine's `update_attributed`):
    /// `attribution` is an object of entries by a field the patch names,
    /// each `{ confidence? }`, a number from 0 to 1. The operation's
    /// after-change hooks hear each field it changed with the writing
    /// behavior's name and its entry ([`crate::Change::Operation`]'s
    /// `attribution`), as they hear a plain update's with the name alone, so
    /// Provenance records the confidence a model gave. An attribution of
    /// another shape, or of a field the patch does not name, is a defect.
    pub fn update_attributed(&self, patch: &Value, attribution: &Value) -> Hook<bool> {
        self.off_table("update_attributed()")?;
        self.writing("update_attributed()")?;
        let Some(call) = self.handler else {
            return Err(self.defect(
                "update_attributed() is an operation's: an initializer, a deadline and an after-change hook write the use's own state alone",
            ));
        };
        let Some(patch) = patch.as_object() else {
            return Err(self.defect(
                "update_attributed() takes a JSON merge patch of the row's own fields: a JSON object",
            ));
        };
        let entries = attributed(patch, attribution).map_err(|reason| self.defect(reason))?;
        self.view
            .run
            .update_own(self.view.frame, self.view.index, call, patch, &entries)
    }

    /// Holds a JSON merge patch of the row's own fields to an update's
    /// validation, as [`Cx::update`] would, and writes nothing: whether a
    /// patch kept for later would leave the row valid now (Revisions'
    /// propose). Asks no guard. A patch that is not an object is a defect.
    pub fn validate_update(&self, patch: &Value) -> Hook<()> {
        self.off_table("validate_update()")?;
        let Some(patch) = patch.as_object() else {
            return Err(self.defect(
                "validate_update() takes a JSON merge patch of the row's own fields: a JSON object",
            ));
        };
        self.view
            .run
            .validate_own(self.view.frame, self.view.index, patch)
            .map(|_| ())
    }

    /// Inserts a row of one of the use's sub-tables, by a key it makes
    /// ([`Cx::new_key`]) or one the row's data gives, with its values by
    /// declared field. A sub-table declared with fields takes none other,
    /// and not its key's field, which the write names.
    pub fn insert_row(&self, table: &str, key: &str, values: Map<String, Value>) -> Hook<()> {
        self.sub_row("insert_row", table, key, SubRowChange::Insert { values })
    }

    /// Sets values of a row of one of the use's sub-tables; null clears
    /// one.
    pub fn update_row(&self, table: &str, key: &str, values: Map<String, Value>) -> Hook<()> {
        self.sub_row("update_row", table, key, SubRowChange::Update { values })
    }

    /// Deletes a row of one of the use's sub-tables.
    pub fn delete_row(&self, table: &str, key: &str) -> Hook<()> {
        self.sub_row("delete_row", table, key, SubRowChange::Delete)
    }

    fn sub_row(&self, call: &str, table: &str, key: &str, change: SubRowChange) -> Hook<()> {
        self.off_table(&format!("{call}({table})"))?;
        self.writing(&format!("a write of sub-table {table}"))?;
        let view = &self.view;
        let declaration = view.run.declaration(view.frame, view.index);
        let Some(declared) = declaration.find_table(table) else {
            return Err(self.defect(format!(
                "{table} is not a sub-table it declares ({})",
                listed(&declaration.table_names())
            )));
        };
        if declared.shared {
            return Err(self.defect(format!(
                "{call}: {table} is a shared table, written by insert_shared and update_shared"
            )));
        }
        if let (true, SubRowChange::Insert { values } | SubRowChange::Update { values }) =
            (declared.is_checked(), &change)
        {
            for name in values.keys() {
                if declared.key.as_deref() == Some(name.as_str()) {
                    return Err(self.defect(format!(
                        "{call}: {name} is the row's key, which the write names"
                    )));
                }
                if !declared.fields.contains(name) {
                    return Err(self.defect(format!(
                        "{call}: {table} has no field {name} (its fields: {})",
                        listed(&declared.values())
                    )));
                }
            }
        }
        view.run.pending.borrow_mut().sub_rows.push(SubRowWrite {
            row: view.frame.row_ref(),
            use_id: view.use_id().to_owned(),
            table: table.to_owned(),
            key: key.to_owned(),
            change,
        });
        Ok(())
    }

    /// Inserts a row of one of the use's shared tables by its key, with its
    /// values by declared field: a key the table holds already inserts
    /// nothing, and the host runs the command again from fresh state, so two
    /// writers that both found none write one row between them. A shared
    /// table is the type's table's as a whole, so an operation of the table
    /// writes it too.
    pub fn insert_shared(&self, table: &str, key: &str, values: Map<String, Value>) -> Hook<()> {
        self.writing(&format!("a write of shared table {table}"))?;
        let view = &self.view;
        view.run.write_shared(
            view.frame,
            view.index,
            "insert_shared",
            table,
            key,
            SharedRowChange::Insert { values },
        )
    }

    /// Sets values of the row of a key of one of the use's shared tables,
    /// held to the version it was read at ([`View::shared_row`]); a null
    /// clears one. A row a concurrent writer moved past that version updates
    /// nothing, and the host runs the command again from fresh state.
    pub fn update_shared(
        &self,
        table: &str,
        key: &str,
        expected_version: i64,
        values: Map<String, Value>,
    ) -> Hook<()> {
        self.writing(&format!("a write of shared table {table}"))?;
        let view = &self.view;
        view.run.write_shared(
            view.frame,
            view.index,
            "update_shared",
            table,
            key,
            SharedRowChange::Update {
                expected_version,
                values,
            },
        )
    }

    /// Deletes the row of a key of one of the use's shared tables, held to
    /// the version it was read at ([`View::shared_row`], D147's second
    /// primitive): a row a concurrent writer moved past that version, or
    /// deleted, deletes nothing, and the host runs the command again from
    /// fresh state. A key a behavior keeps unique across the table's rows
    /// is freed so: Aliased's removed alias, and a deleted row's names.
    pub fn delete_shared(&self, table: &str, key: &str, expected_version: i64) -> Hook<()> {
        self.writing(&format!("a write of shared table {table}"))?;
        let view = &self.view;
        view.run.write_shared(
            view.frame,
            view.index,
            "delete_shared",
            table,
            key,
            SharedRowChange::Delete { expected_version },
        )
    }

    /// Emits an event of the use's about its row (D104), which the host
    /// writes to the event queue of the row's table in the change set's
    /// transaction, with the command's time, and a worker of the API hands
    /// to the project's handler. A kind the behavior's declaration does not
    /// list ([`crate::Declaration::events`]) is a defect, as an undeclared veto
    /// code is; the payload is the behavior's to hold to the kind's
    /// payloadSchema, which the core does not run.
    pub fn emit(&self, kind: &str, payload: Value) -> Hook<()> {
        self.off_table(&format!("emit({kind})"))?;
        self.writing(&format!("emit({kind})"))?;
        if kind.is_empty() {
            return Err(self.defect("emit takes a kind: a non-empty string"));
        }
        let view = &self.view;
        let declaration = view.run.declaration(view.frame, view.index);
        if !declaration.has_event(kind) {
            let events = if declaration.events.is_empty() {
                "none".to_owned()
            } else {
                declaration.events.join(", ")
            };
            return Err(self.defect(format!(
                "emit({kind}): it declares no event {kind} (its events: {events})"
            )));
        }
        view.run.pending.borrow_mut().events.push(OutboxEvent {
            row: view.frame.row_ref(),
            kind: kind.to_owned(),
            use_id: view.use_id().to_owned(),
            payload,
        });
        Ok(())
    }

    /// Sends one of the use's signals about its row (D77's primitive 2),
    /// which the host delivers to the event streams open on the row once the
    /// command commits, and drops when it rolls back or a refused call is
    /// undone: a streamed reply's `draft`. It writes nothing, so an
    /// operation beside its row sends it, and it is no write an
    /// `unchanged()` refuses. A name the declaration does not list
    /// ([`crate::Declaration::signals`]), and data of more than
    /// [`crate::MAX_SIGNAL_DATA_BYTES`] of compact JSON, is a defect; the
    /// data is the behavior's to hold to the signal's paramsSchema. A
    /// read-only operation sends none.
    pub fn signal(&self, name: &str, data: Value) -> Hook<()> {
        self.off_table(&format!("signal({name})"))?;
        if !self.writable {
            return Err(self.defect(format!(
                "signal({name}): a read-only operation sends nothing"
            )));
        }
        let view = &self.view;
        let declaration = view.run.declaration(view.frame, view.index);
        if declaration.find_signal(name).is_none() {
            let names: Vec<String> = declaration
                .signals
                .iter()
                .map(|signal| signal.name.clone())
                .collect();
            return Err(self.defect(format!(
                "signal({name}): it declares no signal {name} (its signals: {})",
                listed(&names)
            )));
        }
        let bytes = serde_json::to_vec(&data).map_or(0, |text| text.len());
        if bytes > crate::changes::MAX_SIGNAL_DATA_BYTES {
            return Err(self.defect(format!(
                "signal({name}): its data is {bytes} bytes of JSON, more than {}",
                crate::changes::MAX_SIGNAL_DATA_BYTES
            )));
        }
        view.run
            .pending
            .borrow_mut()
            .signals
            .push(crate::changes::Signal {
                row: view.frame.row_ref(),
                use_id: view.use_id().to_owned(),
                name: name.to_owned(),
                data,
            });
        Ok(())
    }

    /// Records a structured governance decision receipt on the change set
    /// (#925). The host signs and persists it inside the change set's
    /// transaction.
    pub fn record_receipt(&self, receipt: crate::changes::DecisionReceiptRecord) {
        self.view.run.pending.borrow_mut().receipts.push(receipt);
    }

    /// Arms one of the use's deadlines on the row, at a time in epoch
    /// milliseconds, with a payload the deadline's command carries back.
    /// Arming one that is armed moves it. A behavior whose declaration
    /// arms no deadlines arms none.
    pub fn arm(&self, name: &str, at: i64, payload: Value) -> Hook<()> {
        self.off_table(&format!("arm({name})"))?;
        self.writing(&format!("arm({name})"))?;
        if name.is_empty() {
            return Err(self.defect("arm takes a deadline's name: a non-empty string"));
        }
        self.arming(&format!("arm({name})"))?;
        let view = &self.view;
        view.run
            .pending
            .borrow_mut()
            .deadlines
            .push(DeadlineChange::Arm {
                row: view.frame.row_ref(),
                use_id: view.use_id().to_owned(),
                name: name.to_owned(),
                at,
                payload,
            });
        Ok(())
    }

    /// Clears one of the use's deadlines on the row; one not armed stays
    /// so.
    pub fn clear(&self, name: &str) -> Hook<()> {
        self.off_table(&format!("clear({name})"))?;
        self.writing(&format!("clear({name})"))?;
        self.arming(&format!("clear({name})"))?;
        let view = &self.view;
        view.run
            .pending
            .borrow_mut()
            .deadlines
            .push(DeadlineChange::Clear {
                row: view.frame.row_ref(),
                use_id: view.use_id().to_owned(),
                name: name.to_owned(),
            });
        Ok(())
    }

    // arming refuses a deadline's arm or clear by a behavior whose
    // declaration arms none, whose table has no deadline queue.
    fn arming(&self, what: &str) -> Hook<()> {
        let view = &self.view;
        if view.run.declaration(view.frame, view.index).arms_deadlines {
            Ok(())
        } else {
            Err(self.defect(format!("{what}: it declares no deadlines (armsDeadlines)")))
        }
    }

    /// A new key for a row the use makes (a sub-table row, a row of another
    /// type), by a label of its own (`comment`, `hold`): derived from the
    /// command's request id, the use, the label and a count, so every key a
    /// run makes is new and a run again, after a read or a row that moved,
    /// makes the same ones. A command that carries no request id refuses it
    /// as a defect.
    pub fn new_key(&self, label: &str) -> Hook<String> {
        self.view
            .run
            .new_key(self.view.frame, self.view.index, label)
    }

    /// Calls an operation of a use of the row (its own or another's), by
    /// the use's id: the operation's parameter check, every use's guard in
    /// list order (each told the call is this use's), and its handler. Its
    /// effects join the run's change set; when it is refused, or waits on a
    /// read or a lock the host has not answered, they are undone and the
    /// stop returns, which the caller may pass on or go on past
    /// ([`crate::Stop::is_waiting`]). A read-only operation calls only operations that do not
    /// write. A deadline's handler's call is the request of the worker that
    /// runs the deadline, which each guard is told (`fired`), as the
    /// engine's runner made it as its principal (D103).
    pub fn call(&self, use_id: &str, operation: &str, params: &Value) -> Hook<Value> {
        self.view.run.call(
            self.view.frame,
            self.view.index,
            self.writable,
            self.fired,
            false,
            None,
            use_id,
            operation,
            params,
        )
    }

    /// Calls an operation of a use of the row as [`Cx::call`] does, as the
    /// command's caller's own request (D104): each guard is told so
    /// (`GuardRequest::Operation`'s `as_caller`) and is handed its use's
    /// entry of the command's preconditions, as for the command's own
    /// operation, so a rule that lets a behavior's request through (Lease's,
    /// D16) holds this one as the caller's. What a behavior that makes a
    /// move for its caller calls: Reconcile's steps toward an observed
    /// state. A deadline's handler's call is `fired` as well. A refused call
    /// is undone and returned as a call's is.
    pub fn call_as_caller(&self, use_id: &str, operation: &str, params: &Value) -> Hook<Value> {
        self.view.run.call(
            self.view.frame,
            self.view.index,
            self.writable,
            self.fired,
            true,
            None,
            use_id,
            operation,
            params,
        )
    }

    /// Calls as [`Cx::call_as_caller`] with one fresh precondition, such as
    /// the token a previous call just issued. The named use checks it as
    /// it checks a command's precondition. Only this call's guard for that
    /// use sees it. All other preconditions remain the command's own.
    pub fn call_as_caller_with_precondition(
        &self,
        use_id: &str,
        operation: &str,
        params: &Value,
        for_use: &str,
        precondition: &Value,
    ) -> Hook<Value> {
        self.view.run.call(
            self.view.frame,
            self.view.index,
            self.writable,
            self.fired,
            true,
            Some((for_use, precondition)),
            use_id,
            operation,
            params,
        )
    }

    /// Calls an operation of a use of another row, of this type or another,
    /// by the row's type and key and the use's id, as a caller's operation
    /// runs there: the row's type is bound (read when it is not the
    /// command's), the row read, and the operation's parameter check, every
    /// guard of that type (each told the call is this use's, of this
    /// type), its handler and, for a writing operation, that row's
    /// after-change hooks run. A writing operation writes the row's update,
    /// held to the version the host read it at. The row the hook runs on is
    /// a [`Cx::call`]. A row the type has none of is `not_found`; a refused
    /// call is undone as a [`Cx::call`] is.
    pub fn call_on(
        &self,
        type_name: &str,
        key: &str,
        use_id: &str,
        operation: &str,
        params: &Value,
    ) -> Hook<Value> {
        self.view.run.call_on(
            self.view.frame,
            self.view.index,
            self.writable,
            self.fired,
            type_name,
            key,
            use_id,
            operation,
            params,
        )
    }

    /// Writes the own fields of a row, the one the hook runs on or another
    /// of this type or any, by the row's type and key, with a JSON merge
    /// patch, as a caller's update runs there (#818): the row's type is
    /// bound (read when it is not the command's), the row read, and the
    /// patch held to an update's validation, to every guard of that type,
    /// each asked about a caller's update and handed no precondition, and
    /// to that row's after-change hooks, which hear an update, so
    /// Revisions records it and the row's change queue carries it as any
    /// update's. Another row's update is held to the version the host read
    /// it at. A field anchor's field is its behavior's, which no patch
    /// writes. A patch that leaves the fields as they are asks no guard
    /// and writes nothing. Answers whether it changed them. Any writing
    /// context may, where [`Cx::update`] is an operation's handler's on its
    /// own row. A row the type has none of is `not_found`; a refused
    /// update is undone as a refused [`Cx::call`] is. A patch that is not
    /// an object is a defect.
    pub fn update_on(&self, type_name: &str, key: &str, patch: &Value) -> Hook<bool> {
        let Some(patch) = patch.as_object() else {
            return Err(self.defect(
                "update_on() takes a JSON merge patch of the row's own fields: a JSON object",
            ));
        };
        self.view.run.update_on(
            self.view.frame,
            self.view.index,
            self.writable,
            type_name,
            key,
            patch,
        )
    }

    /// Runs several calls and writes as one (#1253): when `work` stops,
    /// refused or waiting, what all of them did is undone, as a refused
    /// [`Cx::call`] is undone alone, and the stop returns. Writes of this
    /// row's own state in it ([`Cx::set`]) are undone too.
    pub fn together<T>(&self, work: impl FnOnce() -> Hook<T>) -> Hook<T> {
        self.view.run.undoing(work)
    }

    /// Creates a row of a type, this one or another, by its key, its own
    /// fields and its uses' create parameters by use id, as a caller's
    /// create runs: the create parameters, the type's validation, guards,
    /// initializers and after-change hooks. A key the run has reached
    /// already is a `conflict`, and the host refuses one its layout holds.
    /// A refused create is undone as a refused call is.
    pub fn create_row(
        &self,
        type_name: &str,
        key: &str,
        own: &Map<String, Value>,
        params: &Map<String, Value>,
    ) -> Hook<()> {
        self.view.run.create_row(
            self.view.frame,
            self.view.index,
            self.writable,
            type_name,
            key,
            own,
            params,
        )
    }
}

/// A config change's context: what it reads, and the run it reads in.
pub struct ConfigCx<'r> {
    pub(crate) run: &'r Run<'r>,
    pub(crate) use_id: &'r str,
    pub(crate) behavior: &'r str,
}

impl<'r> ConfigCx<'r> {
    pub fn type_name(&self) -> &'r str {
        &self.run.top.spec.name
    }

    /// The id of the use whose config changes.
    pub fn use_id(&self) -> &'r str {
        self.use_id
    }

    pub fn behavior(&self) -> &'r str {
        self.behavior
    }

    pub fn now(&self) -> i64 {
        self.run.command.now
    }

    pub fn caller(&self) -> &'r Caller {
        &self.run.command.caller
    }

    /// Whether the type has any rows: a row may be in any state the old
    /// config allowed.
    pub fn has_rows(&self) -> Hook<bool> {
        self.run.has_rows(&self.run.top.spec.name)
    }

    /// The host's answer to a request, or a stop that asks for it.
    pub fn read(&self, request: &ReadRequest) -> Hook<&'r Answer> {
        self.run.read(request)
    }

    /// A defect in the behavior's code.
    pub fn defect(&self, message: impl Into<String>) -> Stop {
        Refusal::defect(self.behavior, message).into()
    }
}

// attributed holds an update's attribution to its shape (D73): an object of
// entries by a field the patch names, each with only a confidence from 0
// to 1. It returns the entries, or why the attribution is a defect.
fn attributed(
    patch: &Map<String, Value>,
    attribution: &Value,
) -> Result<Map<String, Value>, String> {
    let Some(entries) = attribution.as_object() else {
        return Err(
            "update_attributed()'s attribution is an object of entries by own field".to_owned(),
        );
    };
    for (field, entry) in entries {
        if !patch.contains_key(field) {
            return Err(format!(
                "update_attributed() attributes {field}, which its patch does not write"
            ));
        }
        let Some(entry) = entry.as_object() else {
            return Err(format!(
                "update_attributed()'s attribution of {field} is an object of its confidence"
            ));
        };
        for (member, value) in entry {
            match member.as_str() {
                "confidence" if value.as_f64().is_some_and(|c| (0.0..=1.0).contains(&c)) => {}
                "confidence" => {
                    return Err(format!(
                        "update_attributed()'s confidence for {field} is a number from 0 to 1"
                    ))
                }
                _ => {
                    return Err(format!(
                        "update_attributed()'s attribution of {field} has {member}; it takes confidence"
                    ))
                }
            }
        }
    }
    Ok(entries.clone())
}

// listed names declared names for a defect's message, `none` for none.
pub(crate) fn listed(names: &[String]) -> String {
    if names.is_empty() {
        "none".to_owned()
    } else {
        names.join(", ")
    }
}
