//! The repositories on a SQLite file (D116): synchronous, over a
//! `rusqlite::Connection` the caller holds, in the caller's transaction.
//!
//! A write that takes more than one statement, an upsert and a write of a
//! table that composes behaviors, reads and then writes, so its caller
//! opens the transaction with `TransactionBehavior::Immediate`: SQLite has
//! one writer, and a transaction that reads first and writes after meets
//! `SQLITE_BUSY` where one that took the write lock at its start waits its
//! turn. A write that waits past the connection's busy timeout is
//! [`Error::Busy`], which its caller may try again (D58). A server on
//! tokio calls a repository on its blocking pool.
//!
//! A value crosses as the SQLite DDL stores it: a UUID as its lowercase
//! hyphenated text, a timestamp in RFC 3339 in UTC to the millisecond, the
//! form a column's default writes, so the two order as text; a boolean as
//! 1 or 0; a list and a JSON value as JSON text; a decimal through the
//! column's NUMERIC affinity, and back as its text.

use std::borrow::Cow;
use std::collections::HashMap;
use std::future::Future;
use std::marker::PhantomData;
use std::pin::pin;
use std::sync::Arc;
use std::task::{Context, Poll, Waker};

use rusqlite::types::{Value as SqlValue, ValueRef};
use rusqlite::{params_from_iter, Connection, ErrorCode};
use serde::de::DeserializeOwned;
use serde::Serialize;
use serde_json::Value;

pub(crate) use super::sqlite_file::in_batch_savepoint as in_savepoint;
pub use super::sqlite_file::{connect, Database, DatabaseOptions, HeldWrite};

// The SQLite client the repositories run on, for a types crate's `orm`
// module and its callers to name without a version of their own.
pub use rusqlite;

use super::plan::{Plan, Statement};
use super::routes::{self, Routes, TableOperation, TableOutcome, TableRequest};
use super::run::{finish, Client, Runner};
use super::{
    row, values, wire, AccessCaller, AudienceNeed, Bound, Caller, Column, Constraint,
    ConstraintKind, CoreCreate, CoreDeadline, CoreDelete, CoreOperation, CoreRead, CoreReadMany,
    CoreRestore, CoreTableOperation, CoreUpdate, CreateOptions, CreatedKeys, DeadlineClaim,
    DeadlineRun, Definition, Dialect, Error, FieldKeys, FindOptions, Found, Marks, PageOptions,
    RowPage, Session, Table, UpsertManyOptions, UpsertOptions, Upserted, Values, WriteOptions,
};
use crate::auth::Principal;
use crate::batch::{run_on_file, Batch, BatchResult};
use crate::error::{chain, ApiError};
use crate::queue::sqlite::{column_value, member_value, utc_timestamp};
use crate::queue::QueueField;
use crate::search::{fts_trigram_query, search_text_fts_table, unescape_like_pattern};
use crate::tenancy::TenantContext;
use crate::uuid62::{parse_uuid, uuid_to_base62};

/// What runs a table's behaviors on a SQLite connection (D103): the
/// behaviors' core, through its adapter's `sqlite` module, which a
/// generated types crate binds (its `orm::sqlite::Rules`). Each runs in
/// the caller's transaction, writes the row with the columns the command
/// carries ([`core_columns`]), and answers the core's refusal as
/// [`Error::Refused`].
pub trait Rules: Send + Sync {
    /// Creates a row, and answers its key in its wire form.
    fn create(&self, connection: &Connection, create: CoreCreate<'_>) -> Result<String, Error>;
    /// Updates the live row a command names.
    fn update(&self, connection: &Connection, update: CoreUpdate<'_>) -> Result<(), Error>;
    /// Deletes the live row a command names, or stamps it deleted.
    fn delete(&self, connection: &Connection, delete: CoreDelete<'_>) -> Result<(), Error>;
    /// Restores the soft-deleted row a command names (#1360). Rules written
    /// before they could restore one refuse it.
    fn restore(&self, connection: &Connection, restore: CoreRestore<'_>) -> Result<(), Error> {
        let _ = connection;
        Err(super::no_restores(&restore))
    }
    /// Runs an operation of one of the table's behaviors on the live row
    /// a command names, and answers its result.
    fn operation(
        &self,
        connection: &Connection,
        operation: CoreOperation<'_>,
    ) -> Result<Value, Error>;
    /// Runs an operation of one of the table's behaviors on the table as a
    /// whole (D104), and answers its result. Rules written before they
    /// could run one refuse it.
    fn table_operation(
        &self,
        connection: &Connection,
        operation: CoreTableOperation<'_>,
    ) -> Result<Value, Error> {
        let _ = connection;
        Err(super::no_table_operations(&operation))
    }
    /// Reads the live row a read names through the core as its caller
    /// (#713), and answers the use's fields it computes through its reads.
    /// Rules written before they could read one refuse it.
    fn read(&self, connection: &Connection, read: CoreRead<'_>) -> Result<Value, Error> {
        let _ = connection;
        Err(super::no_reads(&read))
    }
    /// Read a page of behavior views. Older bindings fall back to read.
    fn read_many(
        &self,
        connection: &Connection,
        read: CoreReadMany<'_>,
    ) -> Result<Vec<Values>, Error> {
        let mut rows = Vec::with_capacity(read.keys.len());
        for key in &read.keys {
            let mut fields = Values::new();
            for &member in read.members {
                let value = self.read(connection, read.single(key, member))?;
                fields.insert(member.to_owned(), value);
            }
            rows.push(fields);
        }
        Ok(rows)
    }
    /// Runs a due deadline of a row through the core (D103, #622). Rules
    /// written before they could run one refuse it.
    fn deadline(
        &self,
        connection: &Connection,
        deadline: CoreDeadline<'_>,
    ) -> Result<DeadlineRun, Error> {
        let _ = connection;
        Err(super::no_deadlines(&deadline))
    }
}

/// The repositories of a database on a SQLite connection, acting as a
/// user or as no one.
pub struct Repositories<'a> {
    connection: &'a Connection,
    definition: &'a Definition,
    session: Session<'a>,
    rules: Option<&'a dyn Rules>,
}

impl<'a> Repositories<'a> {
    /// The repositories of `definition`'s tables over `connection`, the
    /// caller's: a `rusqlite::Transaction` it opened, for a write. They
    /// act as no one until [`Repositories::acting`] names a user.
    pub fn new(connection: &'a Connection, definition: &'a Definition) -> Result<Self, Error> {
        if definition.dialect != Dialect::Sqlite {
            return Err(Error::Definition(format!(
                "the ORM's definition is {}'s, and the connection is SQLite's: build the types crate with its sqlite feature, from a DB service that lists the sqlite dialect",
                definition.dialect
            )));
        }
        Ok(Self {
            connection,
            definition,
            session: Session::default(),
            rules: None,
        })
    }

    /// The repositories acting as `user`, whose id a create, an update and
    /// a delete stamp (D87); `None` acts as no one.
    #[must_use]
    pub fn acting(mut self, user: Option<String>) -> Self {
        self.session.user = user;
        self
    }

    /// The repositories acting as the database's system actor (D87),
    /// which reads every row (D156) and enables `system_bypass` (#923).
    #[must_use]
    pub fn as_system(mut self) -> Self {
        self.session.user = Some(self.definition.system_actor_id().to_owned());
        self.session.access = None;
        self.session.system_bypass = true;
        self
    }

    /// The repositories acting as the system actor in `tenant`'s rows alone
    /// (#923), as what runs for a request reads. With no tenant they refuse
    /// a tenant's table ([`Error::NoTenant`]), where
    /// [`Repositories::as_system`] reads every tenant's rows.
    #[must_use]
    pub(crate) fn system_in(self, tenant: Option<&TenantContext>) -> Self {
        let mut system = self.as_system();
        system.session.system_bypass = false;
        system.session.tenant = tenant.cloned();
        system
    }

    /// Scopes the repositories to `tenant` for `@tenantScoped` tables (#923).
    #[must_use]
    pub fn with_tenant(mut self, tenant: TenantContext) -> Self {
        self.session.tenant = Some(tenant);
        self
    }

    /// The repositories keeping every read and write to what `caller` sees
    /// (D156): an `@audience` table's rows whose audience, a JSON array a
    /// trigger keeps, holds the caller (D182, #611), and for a party or an
    /// agent run the rows its grants reach.
    #[must_use]
    pub fn with_access(mut self, caller: AccessCaller) -> Self {
        self.session.access = Some(caller);
        self
    }

    /// The repositories with the session's settings: who a behavior's
    /// command runs as, the keys of the encrypted fields and a clock.
    #[must_use]
    pub fn with_session(mut self, session: Session<'a>) -> Self {
        self.session = session;
        self
    }

    /// The repositories telling `trace` each statement's text as it runs.
    #[must_use]
    pub fn with_trace(mut self, trace: &'a (dyn Fn(&str) + Sync)) -> Self {
        self.session.trace = Some(trace);
        self
    }

    /// The repositories with the keys of the database's `Encrypted<T>`
    /// fields (D85).
    #[must_use]
    pub fn with_keys(mut self, keys: &'a dyn FieldKeys) -> Self {
        self.session.keys = Some(keys);
        self
    }

    /// The repositories with what runs the behaviors of the tables that
    /// compose them (D103).
    #[must_use]
    pub fn with_rules(mut self, rules: &'a dyn Rules) -> Self {
        self.rules = Some(rules);
        self
    }

    /// The repositories running each behavior's command as `caller`, whose
    /// permissions the core's guards read (D103); the acting user, holding
    /// none, unless set.
    #[must_use]
    pub fn with_caller(mut self, caller: Caller) -> Self {
        self.session.caller = Some(caller);
        self
    }

    /// The connection the repositories run on.
    pub fn connection(&self) -> &'a Connection {
        self.connection
    }

    /// The session the repositories act in.
    pub fn session(&self) -> &Session<'a> {
        &self.session
    }

    /// The definition of the database the repositories serve.
    pub fn definition(&self) -> &'a Definition {
        self.definition
    }

    /// The references of the database's rows (D154, #611), as the
    /// repositories read: an [`Error::Invalid`] for a database that keeps
    /// none.
    pub fn references(&self) -> Result<super::rowfeatures::sqlite::References<'_, 'a>, Error> {
        super::rowfeatures::sqlite::References::new(self)
    }

    /// The files of the database's rows (D154, #611), as the repositories
    /// read: an [`Error::Invalid`] for a database that holds none.
    pub fn attachments(&self) -> Result<super::rowfeatures::sqlite::Attachments<'_, 'a>, Error> {
        super::rowfeatures::sqlite::Attachments::new(self)
    }

    /// The repository of the table type `name`.
    pub fn table(&self, name: &str) -> Result<Repository<'_>, Error> {
        let table = self.definition.table(name)?;
        Ok(Repository {
            client: SqliteClient {
                connection: self.connection,
                rules: self.rules,
            },
            plan: Plan::new(self.definition, table, &self.session)?,
            table,
        })
    }
}

impl<'a> Repositories<'a> {
    /// The repository of the table type `name`, its rows, inputs, filters
    /// and keys as their Rust types: what a types crate's `orm` module
    /// names each table's repository as.
    pub fn typed<Row, Create, Update, Filter, Key>(
        &self,
        name: &str,
    ) -> Result<Typed<'_, Row, Create, Update, Filter, Key>, Error> {
        Ok(Typed {
            repository: self.table(name)?,
            types: PhantomData,
        })
    }
}

impl Repositories<'_> {
    /// Runs a table operation (D106) on its table's repository, for the
    /// route's caller, and answers the row's view or a page of views. The
    /// repositories act as whom the caller of this names: a route's
    /// caller, by [`routes::acting`].
    pub fn table_operation(
        &self,
        operation: &TableOperation,
        principal: Option<&Principal>,
        request: &TableRequest,
    ) -> Result<TableOutcome, ApiError> {
        let repository = self.table(&operation.table)?;
        // A membership is the request's tenant's (#1123).
        let held = super::routes::held_to_tenant(operation, request)?;
        let (operation, request) = match &held {
            Some((operation, request)) => (operation, request),
            None => (operation, request),
        };
        let routes = Routes {
            runner: repository.runner(),
            operation,
            principal,
        };
        let mut work = pin!(routes.serve(request));
        match work.as_mut().poll(&mut Context::from_waker(Waker::noop())) {
            Poll::Ready(out) => out,
            Poll::Pending => Err(ApiError::internal(
                "the SQLite repository waited, which it never does",
            )),
        }
    }
}

/// What a generated router serves its table operations from on a SQLite
/// file (D106, D116): the file, the database's definition, and what its
/// repositories seal with and run behaviors through.
#[derive(Clone)]
pub struct Tables {
    database: Arc<Database>,
    definition: fn() -> Result<&'static Definition, Error>,
    keys: Option<Arc<dyn FieldKeys>>,
    rules: Option<Arc<dyn Rules>>,
    tenant: Option<TenantContext>,
}

impl Tables {
    /// The tables in the file `database` holds, of the definition
    /// `definition` answers: a types crate's `orm::sqlite_definition`.
    pub fn new(
        database: Arc<Database>,
        definition: fn() -> Result<&'static Definition, Error>,
    ) -> Self {
        Self {
            database,
            definition,
            keys: None,
            rules: None,
            tenant: None,
        }
    }

    /// Returns a clone of these tables scoped to `tenant` (#923).
    #[must_use]
    pub fn in_tenant(&self, tenant: TenantContext) -> Self {
        let mut cloned = self.clone();
        cloned.tenant = Some(tenant);
        cloned
    }

    /// The tenant these tables are scoped to, if any ([`Tables::in_tenant`]).
    pub(crate) fn tenant(&self) -> Option<&TenantContext> {
        self.tenant.as_ref()
    }

    /// The tables with the keys of the database's `Encrypted<T>` fields.
    #[must_use]
    pub fn with_keys(mut self, keys: Arc<dyn FieldKeys>) -> Self {
        self.keys = Some(keys);
        self
    }

    /// The tables with what runs the behaviors of the tables that compose
    /// them.
    #[must_use]
    pub fn with_rules(mut self, rules: Arc<dyn Rules>) -> Self {
        self.rules = Some(rules);
        self
    }

    /// The file the tables are in.
    pub fn database(&self) -> &Arc<Database> {
        &self.database
    }

    /// The keys of the database's `Encrypted<T>` fields, when given.
    pub fn keys(&self) -> Option<&Arc<dyn FieldKeys>> {
        self.keys.as_ref()
    }

    /// What runs the behaviors of the tables that compose them, when
    /// given.
    pub fn rules(&self) -> Option<&Arc<dyn Rules>> {
        self.rules.as_ref()
    }

    /// The definition of the database's tables.
    pub fn definition(&self) -> Result<&'static Definition, Error> {
        (self.definition)()
    }

    /// Runs `operation` for `principal` scoped to `tenant` (#923).
    pub async fn serve_in_tenant(
        &self,
        operation: &'static TableOperation,
        principal: Option<Principal>,
        tenant: TenantContext,
        mut request: TableRequest,
    ) -> Result<TableOutcome, ApiError> {
        request.tenant = Some(tenant);
        self.serve(operation, principal, request).await
    }

    /// Runs `operation` for `principal` in one transaction of the file: a
    /// write's on the writing connection, which commits when the operation
    /// answers and rolls back when it refuses, and a read's on a reading
    /// one, but a read that may reveal an `Encrypted<T>` value, whose
    /// access-log row it writes (D156). On tokio the work runs on its
    /// blocking pool.
    pub async fn serve(
        &self,
        operation: &'static TableOperation,
        principal: Option<Principal>,
        request: TableRequest,
    ) -> Result<TableOutcome, ApiError> {
        let tables = self.clone();
        let work = move |connection: &Connection| {
            tables.serve_on(connection, operation, principal.as_ref(), &request)
        };
        // A read that may reveal a value writes its access-log row (D156),
        // which a reading connection, opened read-only, cannot.
        if operation.writes() || !operation.reveal.is_empty() {
            self.database.write_async(work).await
        } else {
            self.database.read_async(work).await
        }
    }

    /// Runs `operation` once for each id of `batch`, each the `key` of the
    /// request's path, in one transaction of the file (#819).
    pub async fn serve_batch(
        &self,
        operation: &'static TableOperation,
        principal: Option<Principal>,
        mut request: TableRequest,
        key: &'static str,
        batch: Batch,
    ) -> Result<BatchResult, ApiError> {
        let tables = self.clone();
        run_on_file(&self.database, batch, move |connection, id| {
            request.path.insert(key.to_owned(), id.clone());
            tables
                .serve_on(connection, operation, principal.as_ref(), &request)?
                .row()
        })
        .await
    }

    /// Whether `principal` may see the live row of `table` whose key is
    /// `id` (D156), in `tenant` or the tables' own: not when there is none.
    pub async fn sees(
        &self,
        principal: &Principal,
        tenant: Option<TenantContext>,
        table: &str,
        id: Value,
    ) -> Result<bool, Error> {
        let (tables, principal, table) = (self.clone(), principal.clone(), table.to_owned());
        self.database
            .read_async(move |connection| {
                let seen = tables
                    .repositories(connection, Some(&principal), tenant)?
                    .table(&table)?
                    .get_one(&id)
                    .map(|_| true);
                match seen {
                    Err(Error::NotFound(_)) => Ok(false),
                    seen => seen,
                }
            })
            .await
    }

    /// The repositories on `connection`, which act as `principal` and see
    /// what it sees (D156), in `tenant` or the tables' own.
    fn repositories<'a>(
        &'a self,
        connection: &'a Connection,
        principal: Option<&Principal>,
        tenant: Option<TenantContext>,
    ) -> Result<Repositories<'a>, Error> {
        let mut repositories = Repositories::new(connection, (self.definition)()?)?
            .acting(routes::acting(principal))
            .with_access(AccessCaller::of(principal));
        if let Some(tenant) = tenant.or_else(|| self.tenant.clone()) {
            repositories = repositories.with_tenant(tenant);
        }
        if let Some(keys) = self.keys.as_deref() {
            repositories = repositories.with_keys(keys);
        }
        if let Some(rules) = self.rules.as_deref() {
            repositories = repositories.with_rules(rules);
        }
        Ok(repositories)
    }

    /// Runs `operation` for `principal` on `connection`.
    pub(crate) fn serve_on(
        &self,
        connection: &Connection,
        operation: &TableOperation,
        principal: Option<&Principal>,
        request: &TableRequest,
    ) -> Result<TableOutcome, ApiError> {
        // The route's caller acts, and runs a behavior's command with the
        // permissions it holds, as the TypeScript server's table routes
        // bind it. Every read and write keeps to what the caller sees
        // (D156).
        let repositories = self
            .repositories(connection, principal, request.tenant.clone())?
            .with_caller(routes::caller(principal, request.service_caller.as_ref()));
        repositories.table_operation(operation, principal, request)
    }
}

/// The Rust types a typed repository reads and writes, which it holds
/// none of.
type Types<Row, Create, Update, Filter, Key> =
    PhantomData<fn() -> (Row, Create, Update, Filter, Key)>;

/// The repository of one table on a SQLite connection, over its Rust
/// types: `Row` a row, `Create` what a create sets, `Update` what an
/// update sets, `Filter` the rows a read or a write finds, and `Key` the
/// primary key.
pub struct Typed<'a, Row, Create, Update, Filter, Key> {
    repository: Repository<'a>,
    types: Types<Row, Create, Update, Filter, Key>,
}

impl<'a, Row, Create, Update, Filter, Key> Typed<'a, Row, Create, Update, Filter, Key>
where
    Row: DeserializeOwned,
    Create: Serialize,
    Update: Serialize,
    Filter: Serialize,
    Key: Serialize,
{
    /// The repository over JSON objects, which this one reads and writes
    /// through.
    pub fn untyped(&self) -> &Repository<'a> {
        &self.repository
    }

    fn filter(filter: Option<&Filter>) -> Result<Option<Values>, Error> {
        filter.map(values).transpose()
    }

    /// The live row whose key is `key`; [`Error::NotFound`] when there is
    /// none.
    pub fn get_one(&self, key: &Key) -> Result<Row, Error> {
        row(self.repository.get_one(&wire(key)?)?)
    }

    /// The first row `filter` finds, in the options' order, or none.
    pub fn find_one(
        &self,
        filter: Option<&Filter>,
        options: &FindOptions,
    ) -> Result<Option<Row>, Error> {
        let filter = Self::filter(filter)?;
        self.repository
            .find_one(filter.as_ref(), options)?
            .map(row)
            .transpose()
    }

    /// The rows `filter` finds, in the options' order, a limit of them at
    /// a time, and how many it finds in all, unless the options skip the
    /// count.
    pub fn find_many(
        &self,
        filter: Option<&Filter>,
        options: &FindOptions,
    ) -> Result<Found<Row>, Error> {
        let filter = Self::filter(filter)?;
        let found = self.repository.find_many(filter.as_ref(), options)?;
        Ok(Found {
            rows: found.rows.into_iter().map(row).collect::<Result<_, _>>()?,
            total: found.total,
        })
    }

    /// A page of the rows `filter` finds, in the sort's order, after the
    /// key of the page before (D60, amended).
    pub fn find_page(
        &self,
        filter: Option<&Filter>,
        options: &PageOptions,
    ) -> Result<RowPage<Row>, Error> {
        let filter = Self::filter(filter)?;
        let page = self.repository.find_page(filter.as_ref(), options)?;
        Ok(RowPage {
            rows: page.rows.into_iter().map(row).collect::<Result<_, _>>()?,
            next: page.next,
        })
    }

    /// Reads the live target rows of a one-to-many or `@manyToMany` relation
    /// for each key in `keys`, grouped by canonical owner key text (D107).
    pub fn read_many<Target: DeserializeOwned>(
        &self,
        relation: &str,
        keys: &[Key],
    ) -> Result<std::collections::BTreeMap<String, Vec<Target>>, Error> {
        let wire_keys: Vec<Value> = keys.iter().map(wire).collect::<Result<_, _>>()?;
        let grouped = self.repository.read_many(relation, &wire_keys)?;
        let mut out = std::collections::BTreeMap::new();
        for (k, rows) in grouped {
            out.insert(k, rows.into_iter().map(row).collect::<Result<Vec<_>, _>>()?);
        }
        Ok(out)
    }

    /// Reads the live target rows of a one-to-many or `@manyToMany` relation
    /// for a single owner `key` (D107).
    pub fn read_many_of<Target: DeserializeOwned>(
        &self,
        relation: &str,
        key: &Key,
    ) -> Result<Vec<Target>, Error> {
        let wire_key = wire(key)?;
        let grouped = self
            .repository
            .read_many(relation, std::slice::from_ref(&wire_key))?;
        let rows = grouped.into_values().next().unwrap_or_default();
        rows.into_iter().map(row).collect()
    }

    /// Inserts a row; a member left unset takes its column's default, or
    /// the schema's.
    pub fn create_one(&self, input: &Create) -> Result<Row, Error> {
        row(self.repository.create_one(&values(input)?)?)
    }

    /// Inserts a row as `create_one` does, with each use's create
    /// parameters, by its member (#729).
    pub fn create_one_with(&self, input: &Create, options: &CreateOptions) -> Result<Row, Error> {
        row(self.repository.create_one_with(&values(input)?, options)?)
    }

    /// Inserts the rows, in order.
    pub fn create_many(&self, inputs: &[Create]) -> Result<Vec<Row>, Error> {
        let inputs = inputs.iter().map(values).collect::<Result<Vec<_>, _>>()?;
        self.repository
            .create_many(&inputs)?
            .into_iter()
            .map(row)
            .collect()
    }

    /// Sets the members `update` sets on the live row whose key is `key`.
    pub fn update_one(
        &self,
        key: &Key,
        update: &Update,
        options: &WriteOptions,
    ) -> Result<Row, Error> {
        row(self
            .repository
            .update_one(&wire(key)?, &values(update)?, options)?)
    }

    /// Sets the members `update` sets on the live rows `filter` finds, and
    /// answers how many.
    pub fn update_many(&self, filter: Option<&Filter>, update: &Update) -> Result<u64, Error> {
        let filter = Self::filter(filter)?;
        self.repository
            .update_many(filter.as_ref(), &values(update)?)
    }

    /// Inserts `input`, or, when a row already holds its value of the
    /// unique key `on`, applies `update` to that row instead.
    pub fn upsert_one(
        &self,
        input: &Create,
        on: &[&str],
        update: &Update,
        options: UpsertOptions,
    ) -> Result<Upserted<Row>, Error> {
        let upserted =
            self.repository
                .upsert_one(&values(input)?, on, &values(update)?, options)?;
        Ok(Upserted {
            row: row(upserted.row)?,
            status: upserted.status,
        })
    }

    /// Inserts each of `inputs`, or, when a row already holds its value of
    /// the unique key `on`, sets on that row each field `fields` names, by
    /// its member or its field, to the value the input would have inserted
    /// (D89); each input's row and what the upsert did with it, in order.
    pub fn upsert_many(
        &self,
        inputs: &[Create],
        on: &[&str],
        fields: &[&str],
        options: UpsertManyOptions,
    ) -> Result<Vec<Upserted<Row>>, Error> {
        let inputs = inputs.iter().map(values).collect::<Result<Vec<_>, _>>()?;
        self.repository
            .upsert_many(&inputs, on, fields, options)?
            .into_iter()
            .map(|upserted| {
                Ok(Upserted {
                    row: row(upserted.row)?,
                    status: upserted.status,
                })
            })
            .collect()
    }

    /// Deletes the live row whose key is `key`, stamping it on a
    /// soft-deletable table.
    pub fn delete_one(&self, key: &Key, options: &WriteOptions) -> Result<(), Error> {
        self.repository.delete_one(&wire(key)?, options)
    }

    /// Restores the deleted row whose key is `key`, setting `patch`'s
    /// members in the same statement, and answers it (#1042, #1360): held to
    /// what `delete_one` is, and the patch to what `update_one` holds it to.
    /// [`Error::NotFound`] when the key holds no deleted row, a live row's
    /// among them.
    pub fn restore(&self, key: &Key, patch: &Update, options: &WriteOptions) -> Result<Row, Error> {
        row(self
            .repository
            .restore(&wire(key)?, &values(patch)?, options)?)
    }

    /// Removes the row whose key is `key`, deleted or not.
    pub fn hard_delete_one(&self, key: &Key) -> Result<(), Error> {
        self.repository.hard_delete_one(&wire(key)?)
    }

    /// Folds the row `from` into the row `into` (D147), as the untyped
    /// repository's `merge_into` does.
    pub fn merge_into(&self, from: &Key, into: &Key) -> Result<super::MergeResult, Error> {
        self.repository.merge_into(&wire(from)?, &wire(into)?)
    }

    /// Runs `operation` of the behavior under `member` on the live row
    /// whose key is `key`, through the behaviors' core (D103), with
    /// `params`, and answers its result as `R`.
    pub fn operation<P, R>(
        &self,
        member: &str,
        operation: &str,
        key: &Key,
        params: &P,
        options: &WriteOptions,
    ) -> Result<R, Error>
    where
        P: Serialize + ?Sized,
        R: DeserializeOwned,
    {
        let result =
            self.repository
                .operation(member, operation, &wire(key)?, &wire(params)?, options)?;
        serde_json::from_value(result)
            .map_err(|err| Error::Definition(format!("the result of {member}.{operation}: {err}")))
    }

    /// Runs `operation` of the behavior under `member` on the table as a
    /// whole, through the behaviors' core (D104), with `params`, and
    /// answers its result as `R`.
    pub fn table_operation<P, R>(
        &self,
        member: &str,
        operation: &str,
        params: &P,
    ) -> Result<R, Error>
    where
        P: Serialize + ?Sized,
        R: DeserializeOwned,
    {
        let result = self
            .repository
            .table_operation(member, operation, &wire(params)?)?;
        serde_json::from_value(result)
            .map_err(|err| Error::Definition(format!("the result of {member}.{operation}: {err}")))
    }

    /// Reads the live row whose key is `key` through the behaviors' core as
    /// the repositories' caller (#713), and answers the fields of the use
    /// under `member` each reader reads its own of.
    pub fn view(&self, member: &str, key: &Key) -> Result<Values, Error> {
        self.repository.view(member, &wire(key)?)
    }

    /// Runs a due deadline of a row of the table through the behaviors' core
    /// (D103, #622), spending `claim` in the same unit when given.
    pub fn run_deadline<D: Serialize + ?Sized>(
        &self,
        deadline: &D,
        claim: Option<DeadlineClaim>,
    ) -> Result<DeadlineRun, Error> {
        self.repository.run_deadline(&wire(deadline)?, claim)
    }

    /// Reseals under the current field key every envelope another key
    /// sealed, `batch` rows at a time, deleted rows among them, and answers
    /// how many rows it resealed (D85).
    pub fn reencrypt(&self, batch: Option<u32>) -> Result<u64, Error> {
        self.repository.reencrypt(batch)
    }
}

/// The repository of one table on a SQLite connection.
pub struct Repository<'a> {
    client: SqliteClient<'a>,
    plan: Plan<'a>,
    table: &'a Table,
}

impl Repository<'_> {
    fn runner(&self) -> Runner<'_, SqliteClient<'_>> {
        Runner {
            plan: self.plan.clone(),
            table: self.table,
            client: &self.client,
        }
    }

    /// The live row whose key is `key`; [`Error::NotFound`] when there is
    /// none.
    pub fn get_one(&self, key: &Value) -> Result<Values, Error> {
        finish(self.runner().get_one(key))
    }

    /// The first row `filter` finds, in the options' order, or none.
    pub fn find_one(
        &self,
        filter: Option<&Values>,
        options: &FindOptions,
    ) -> Result<Option<Values>, Error> {
        finish(self.runner().find_one(filter, options))
    }

    /// The rows `filter` finds, in the options' order, a limit of them at
    /// a time, and how many it finds in all, unless the options skip the
    /// count.
    pub fn find_many(
        &self,
        filter: Option<&Values>,
        options: &FindOptions,
    ) -> Result<Found<Values>, Error> {
        finish(self.runner().find_many(filter, options))
    }

    /// A page of the rows `filter` finds, in the sort's order, after the
    /// key of the page before (D60, amended).
    pub fn find_page(
        &self,
        filter: Option<&Values>,
        options: &PageOptions,
    ) -> Result<RowPage<Values>, Error> {
        finish(self.runner().find_page(filter, options))
    }

    /// How many live rows `filter` finds, read with no row's value, so no
    /// encrypted field is opened (D156).
    pub fn count(&self, filter: Option<&Values>) -> Result<u64, Error> {
        finish(self.runner().count_of(filter))
    }

    /// Reads the live target rows of a one-to-many or `@manyToMany` relation
    /// for each key in `keys`, grouped by canonical owner key text (D107).
    pub fn read_many(
        &self,
        relation: &str,
        keys: &[Value],
    ) -> Result<std::collections::BTreeMap<String, Vec<Values>>, Error> {
        finish(self.runner().read_many(relation, keys))
    }

    /// Inserts a row; a member left unset takes its column's default, or
    /// the schema's.
    pub fn create_one(&self, input: &Values) -> Result<Values, Error> {
        finish(self.runner().create_one(input))
    }

    /// Inserts a row as `create_one` does, with each use's create
    /// parameters, by its member (#729): the behaviors' core checks them
    /// and each use's initializer runs in the create's command.
    pub fn create_one_with(
        &self,
        input: &Values,
        options: &CreateOptions,
    ) -> Result<Values, Error> {
        finish(self.runner().create_one_with(input, options))
    }

    /// Inserts the rows, in order, a statement a row: a VALUES list on
    /// SQLite takes no DEFAULT for a column one row sets and another
    /// leaves.
    pub fn create_many(&self, inputs: &[Values]) -> Result<Vec<Values>, Error> {
        finish(self.runner().create_many(inputs))
    }

    /// Sets the members `update` sets, null setting a column NULL, on the
    /// live row whose key is `key`; [`Error::NotFound`] when there is none,
    /// and [`Error::VersionConflict`] when the options fence the write on
    /// a version the row has moved from.
    pub fn update_one(
        &self,
        key: &Value,
        update: &Values,
        options: &WriteOptions,
    ) -> Result<Values, Error> {
        finish(self.runner().update_one(key, update, options))
    }

    /// Sets the members `update` sets on the live rows `filter` finds, and
    /// answers how many. On a table that composes behaviors it reads the
    /// rows and runs the core's update of each, in the key's order, so each
    /// behavior's guards hold every row (D103); a refusal of any is the
    /// call's, and the caller's transaction rolls back the rows before it.
    pub fn update_many(&self, filter: Option<&Values>, update: &Values) -> Result<u64, Error> {
        finish(self.runner().update_many(filter, update))
    }

    /// Inserts `input`, or, when a row already holds its value of the
    /// unique key `on`, applies `update` to that row instead (D79, D89).
    /// On a soft-deletable table a deleted row that holds the key is left
    /// as it is, and the upsert is [`Error::NotFound`]. On a table that
    /// composes behaviors it reads whether a row holds the key, then runs
    /// the core's create of `input` or the core's update of that row
    /// (D103), and an update that sets no field writes nothing (D105).
    pub fn upsert_one(
        &self,
        input: &Values,
        on: &[&str],
        update: &Values,
        options: UpsertOptions,
    ) -> Result<Upserted<Values>, Error> {
        finish(self.runner().upsert_one(input, on, update, options))
    }

    /// Inserts each of `inputs`, or, when a row already holds its value of
    /// the unique key `on`, sets on that row each field `fields` names to
    /// the value the input would have inserted (D89), and answers each
    /// input's row and what the upsert did with it, in order. A batch's
    /// rows are as many statements as the sets of columns they set, since
    /// SQLite's VALUES take no DEFAULT, after one read of the rows that
    /// hold their keys, which says which rows each inserted; the caller's
    /// transaction, `TransactionBehavior::Immediate`, holds them together.
    /// Two inputs of one batch that hold one key are refused, as Postgres
    /// refuses them, and a table that composes behaviors upserts a row at
    /// a time with [`Repository::upsert_one`].
    pub fn upsert_many(
        &self,
        inputs: &[Values],
        on: &[&str],
        fields: &[&str],
        options: UpsertManyOptions,
    ) -> Result<Vec<Upserted<Values>>, Error> {
        finish(self.runner().upsert_many(inputs, on, fields, options))
    }

    /// Deletes the live row whose key is `key`, stamping it on a
    /// soft-deletable table; [`Error::NotFound`] when there is none.
    pub fn delete_one(&self, key: &Value, options: &WriteOptions) -> Result<(), Error> {
        finish(self.runner().delete_one(key, options))
    }

    /// Restores the deleted row whose key is `key`, setting `patch`'s
    /// members in the same statement, and answers it (#1042, #1360): held to
    /// what `delete_one` is, and the patch to what `update_one` holds it to.
    /// [`Error::NotFound`] when the key holds no deleted row, a live row's
    /// among them.
    pub fn restore(
        &self,
        key: &Value,
        patch: &Values,
        options: &WriteOptions,
    ) -> Result<Values, Error> {
        finish(self.runner().restore(key, patch, options))
    }

    /// Removes the row whose key is `key`, deleted or not, whatever the
    /// table; [`Error::NotFound`] when there is none. On a table that
    /// composes behaviors a live row is removed by the core's delete, with
    /// its sub-table rows and its queues' messages (D103).
    pub fn hard_delete_one(&self, key: &Value) -> Result<(), Error> {
        finish(self.runner().hard_delete_one(key))
    }

    /// Folds the row `from` into the row `into` (D147), in a savepoint: of
    /// the caller's transaction, or the merge's own when it opened none,
    /// for SQLite's one writer holds the database once the merge writes.
    /// What it does and refuses is the Postgres repository's `merge_into`'s.
    pub fn merge_into(&self, from: &Value, into: &Value) -> Result<super::MergeResult, Error> {
        finish(self.runner().merge_into(from, into))
    }

    /// Runs `operation` of the behavior under `member`, the use's field
    /// or the behavior's own member, on the live row whose key is `key`,
    /// through the behaviors' core (D103): a Workflow's `transition` of
    /// `status`, say, with its parameters in their wire form. It answers
    /// the operation's result; the core's refusal is [`Error::Refused`],
    /// and a key no live row holds [`Error::NotFound`], as is, opened for a
    /// caller (D156), a row the caller may not write, or for an operation
    /// that writes nothing does not see.
    pub fn operation(
        &self,
        member: &str,
        operation: &str,
        key: &Value,
        params: &Value,
        options: &WriteOptions,
    ) -> Result<Value, Error> {
        finish(
            self.runner()
                .operation(member, operation, key, params, options),
        )
    }

    /// Refuses, as [`Error::NotFound`], the row whose key is `key` when the
    /// caller the repositories keep to (D156) does not see it, or with
    /// `write` may not write it, as an update, a delete and a behavior's
    /// operation are refused before they run: the check of a caller that
    /// runs the behaviors' core itself, a Rust server's behavior route
    /// (D181). On a table whose `@audience` lists levels (#1324) `write` may
    /// be one ([`AudienceNeed`]), and a row the caller sees and may not
    /// write so is [`Error::AccessRefused`] with what it needs. Opened for no caller, and as the system, every row passes.
    pub fn reach(&self, key: &Value, write: impl Into<AudienceNeed>) -> Result<(), Error> {
        finish(self.runner().require_reach(key, write))
    }

    /// Refuses the rows an operation made beside its own (Tree's copy,
    /// #1360), whose keys `created` takes, unless the grants the caller calls
    /// through reach each (D156), as a create of one is refused:
    /// [`Self::operation`] asks it itself, and a caller that runs the
    /// behaviors' core, a Rust server's behavior route, asks it here before
    /// it commits.
    pub fn reach_created(&self, created: &CreatedKeys) -> Result<(), Error> {
        finish(self.runner().reach_created(created))
    }

    /// Refuses `change`, members of the row whose key is `key` by name, when
    /// the row's audience asks more of an update of them than writing the
    /// row (#1324): a parent the caller may not write, or whom the row is
    /// shared with, which its owner changes. An update asks it itself; a
    /// caller that runs the behaviors' core on a proposal of Revisions, a
    /// Rust server's behavior route, asks it here.
    pub fn require_change(&self, key: &Value, change: &Values) -> Result<(), Error> {
        finish(self.runner().require_change(key, change))
    }

    /// Refuses a caller who may not change whom the row whose key is `key`
    /// is shared with, before a link or an invitation is made (#1360);
    /// `include_deleted` asks it of a row in the trash too.
    pub(crate) fn require_share(&self, key: &Value, include_deleted: bool) -> Result<(), Error> {
        finish(self.runner().require_share(key, include_deleted))
    }

    /// What the caller may do with the live row whose key is `key` (#1400).
    pub(crate) fn access(&self, key: &Value) -> Result<crate::orm::RowAccess, Error> {
        finish(self.runner().access(key))
    }

    /// Reads the live row whose key is `key` if the caller has what `need`
    /// asks of it, and refuses otherwise as a write of it does.
    pub(crate) fn require_reach(
        &self,
        key: &Value,
        need: crate::orm::AudienceNeed,
    ) -> Result<(), Error> {
        finish(self.runner().require_tenant_reach(key, need))
    }

    /// Reads the row whose key is `key` through the behaviors' core as the
    /// repositories' caller (#713), and answers the fields of the use under
    /// `member` each reader reads its own of. A key no live row holds is
    /// [`Error::NotFound`].
    pub fn view(&self, member: &str, key: &Value) -> Result<Values, Error> {
        finish(self.runner().view(member, key))
    }

    /// Runs a due deadline of a row of the table through the behaviors' core
    /// (D103, #622), spending `claim` in the same unit when given.
    pub fn run_deadline(
        &self,
        deadline: &Value,
        claim: Option<DeadlineClaim>,
    ) -> Result<DeadlineRun, Error> {
        finish(self.runner().run_deadline(deadline, claim))
    }

    /// Runs `operation` of the behavior under `member` on the table as a
    /// whole, a command without a row, through the behaviors' core (D104):
    /// a Pool's `pick`, say. It answers the operation's result; the core's
    /// refusal is [`Error::Refused`].
    pub fn table_operation(
        &self,
        member: &str,
        operation: &str,
        params: &Value,
    ) -> Result<Value, Error> {
        finish(self.runner().table_operation(member, operation, params))
    }

    /// Holds `answer`, what the behaviors' core answered `operation` of the
    /// behavior under `member` on the table as a whole, to the caller the
    /// repositories keep to (D156), as [`Repository::table_operation`]
    /// holds its own: the row an answer names (Aliased's `resolve`, Pool's
    /// `pick`) is null for a caller who does not see it. The check of a
    /// caller that runs the core itself, a Rust server's behavior route
    /// (D181). Opened for no caller, and as the system, every row is seen.
    pub fn keep_answer(
        &self,
        member: &str,
        operation: &str,
        answer: &mut Value,
    ) -> Result<(), Error> {
        finish(self.runner().keep_answer(member, operation, answer))
    }

    /// Reseals under the current field key every envelope of the table's
    /// `Encrypted<T>` columns another key of the keyring sealed, `batch`
    /// rows at a time (the definition's default limit unless set), deleted
    /// rows among them, and answers how many rows it resealed (D85). Run it
    /// after a rotation puts a new key first, before the old one leaves the
    /// secret. A row a write changes between the read and the reseal keeps
    /// the write's envelope.
    pub fn reencrypt(&self, batch: Option<u32>) -> Result<u64, Error> {
        finish(self.runner().reencrypt(batch))
    }

    /// The conditions that keep a read of the table's rows to what the
    /// repositories' caller sees (D156), each value appended to `args` and
    /// written `?n` by its place there, each column qualified by the
    /// table: the Postgres `Repository::conditions` on SQLite, what a
    /// search across tables holds a table's rows to with an `EXISTS` back
    /// to the table (D155, D186, #615).
    pub fn conditions(&self, args: &mut Vec<Bound>) -> Result<Vec<String>, Error> {
        self.plan.read_conditions(self.table, args)
    }
}

/// Runs `sql` on `connection` with `args` bound as SQLite holds each
/// ([`param`]), and answers each row's cells in order: text a string, an
/// integer or a real a number, NULL null. What a read across tables runs
/// beside the repositories (D152, D155, #615): a calendar's occurrences
/// and a search's ranking.
pub fn query_rows(
    connection: &Connection,
    sql: &str,
    args: &[Bound],
) -> Result<Vec<Vec<Value>>, Error> {
    let params = args
        .iter()
        .map(|bound| param(bound).map_err(|err| Error::Invalid(format!("{sql}: {err}"))))
        .collect::<Result<Vec<_>, _>>()?;
    let mut prepared = connection
        .prepare_cached(sql)
        .map_err(|err| failure(sql, &err))?;
    let columns = prepared.column_count();
    let mut rows = prepared
        .query(params_from_iter(params))
        .map_err(|err| failure(sql, &err))?;
    let mut out = Vec::new();
    while let Some(row) = rows.next().map_err(|err| failure(sql, &err))? {
        let mut cells = Vec::with_capacity(columns);
        for i in 0..columns {
            let cell = row.get_ref(i).map_err(|err| failure(sql, &err))?;
            cells.push(
                member(cell, &Column::default())
                    .map_err(|err| Error::Definition(format!("{sql}: {err}")))?,
            );
        }
        out.push(cells);
    }
    Ok(out)
}

/// Runs `sql`, a statement that changes rows, on `connection` with `args`
/// bound as [`query_rows`] binds them, and answers how many it changed.
pub fn execute_rows(connection: &Connection, sql: &str, args: &[Bound]) -> Result<u64, Error> {
    let params = args
        .iter()
        .map(|bound| param(bound).map_err(|err| Error::Invalid(format!("{sql}: {err}"))))
        .collect::<Result<Vec<_>, _>>()?;
    let changed = connection
        .prepare_cached(sql)
        .and_then(|mut prepared| prepared.execute(params_from_iter(params)))
        .map_err(|err| failure(sql, &err))?;
    Ok(changed as u64)
}

/// A SQLite connection as a repository's runner drives it: each statement
/// runs as it is called, so each future is ready when first polled.
struct SqliteClient<'a> {
    connection: &'a Connection,
    rules: Option<&'a dyn Rules>,
}

impl SqliteClient<'_> {
    fn rules(&self, table: &str) -> Result<&dyn Rules, Error> {
        self.rules.ok_or_else(|| {
            Error::Definition(format!(
                "{table} composes behaviors (D103), and the repositories were opened with nothing to run them: open them through the types crate's orm::sqlite::Repositories, which binds the behaviors' core, or pass with_rules a core of your own"
            ))
        })
    }

    fn params(table: &Table, statement: &Statement) -> Result<Vec<SqlValue>, Error> {
        statement
            .args
            .iter()
            .map(|bound| {
                param(bound).map_err(|err| Error::Invalid(format!("{}: {err}", table.name)))
            })
            .collect()
    }

    fn prepare_statement<'s>(
        &self,
        table: &Table,
        statement: &'s Statement,
    ) -> Result<(Cow<'s, str>, Vec<SqlValue>), Error> {
        let args = Self::params(table, statement)?;
        Ok(rewrite_search_fts(self.connection, &statement.sql, args))
    }
}

impl Client for SqliteClient<'_> {
    async fn rows(
        &self,
        table: &Table,
        statement: &Statement,
        extra: usize,
    ) -> Result<Vec<(Values, Vec<Value>)>, Error> {
        let (sql, args) = self.prepare_statement(table, statement)?;
        let context = || format!("{}: {sql}", table.name);
        let mut prepared = self
            .connection
            .prepare_cached(&sql)
            .map_err(|err| failure(&context(), &err).on(table))?;
        let mut rows = prepared
            .query(params_from_iter(args))
            .map_err(|err| failure(&context(), &err).on(table))?;
        let mut out = Vec::new();
        loop {
            let row = match rows.next() {
                Ok(Some(row)) => row,
                Ok(None) => break,
                Err(err) => return Err(failure(&context(), &err).on(table)),
            };
            let mut members = Values::new();
            for (i, column) in table.columns.iter().enumerate() {
                let cell = row
                    .get_ref(i)
                    .map_err(|err| failure(&context(), &err).on(table))?;
                let value = member(cell, column).map_err(|err| {
                    Error::Definition(format!("{}.{}: {err}", table.name, column.name))
                })?;
                members.insert(column.name.clone(), value);
            }
            let mut extras = Vec::with_capacity(extra);
            for i in table.columns.len()..table.columns.len() + extra {
                let cell = row
                    .get_ref(i)
                    .map_err(|err| failure(&context(), &err).on(table))?;
                extras.push(member(cell, &Column::default()).map_err(Error::Definition)?);
            }
            out.push((members, extras));
        }
        Ok(out)
    }

    async fn cells(
        &self,
        table: &Table,
        statement: &Statement,
        columns: &[&Column],
    ) -> Result<Vec<Vec<Value>>, Error> {
        let (sql, args) = self.prepare_statement(table, statement)?;
        let context = || format!("{}: {sql}", table.name);
        let mut prepared = self
            .connection
            .prepare_cached(&sql)
            .map_err(|err| failure(&context(), &err).on(table))?;
        let mut rows = prepared
            .query(params_from_iter(args))
            .map_err(|err| failure(&context(), &err).on(table))?;
        let mut out = Vec::new();
        loop {
            let row = match rows.next() {
                Ok(Some(row)) => row,
                Ok(None) => break,
                Err(err) => return Err(failure(&context(), &err).on(table)),
            };
            let mut cells = Vec::with_capacity(columns.len());
            for (i, column) in columns.iter().enumerate() {
                let cell = row
                    .get_ref(i)
                    .map_err(|err| failure(&context(), &err).on(table))?;
                cells.push(member(cell, column).map_err(|err| {
                    Error::Definition(format!("{}.{}: {err}", table.name, column.name))
                })?);
            }
            out.push(cells);
        }
        Ok(out)
    }

    async fn execute(&self, table: &Table, statement: &Statement) -> Result<u64, Error> {
        let (sql, args) = self.prepare_statement(table, statement)?;
        let context = || format!("{}: {sql}", table.name);
        let changed = self
            .connection
            .prepare_cached(&sql)
            .and_then(|mut prepared| prepared.execute(params_from_iter(args)))
            .map_err(|err| failure(&context(), &err).on(table))?;
        Ok(changed as u64)
    }

    async fn scalar(&self, table: &Table, statement: &Statement) -> Result<Option<i64>, Error> {
        let (sql, args) = self.prepare_statement(table, statement)?;
        let context = || format!("{}: {sql}", table.name);
        let mut prepared = self
            .connection
            .prepare_cached(&sql)
            .map_err(|err| failure(&context(), &err).on(table))?;
        let mut rows = prepared
            .query(params_from_iter(args))
            .map_err(|err| failure(&context(), &err).on(table))?;
        match rows.next() {
            Ok(Some(row)) => row
                .get(0)
                .map(Some)
                .map_err(|err| failure(&context(), &err).on(table)),
            Ok(None) => Ok(None),
            Err(err) => Err(failure(&context(), &err).on(table)),
        }
    }

    async fn core_create(&self, create: CoreCreate<'_>) -> Result<String, Error> {
        self.rules(&create.table.name)?
            .create(self.connection, create)
    }

    async fn core_update(&self, update: CoreUpdate<'_>) -> Result<(), Error> {
        self.rules(&update.table.name)?
            .update(self.connection, update)
    }

    async fn core_delete(&self, delete: CoreDelete<'_>) -> Result<(), Error> {
        self.rules(&delete.table.name)?
            .delete(self.connection, delete)
    }

    async fn core_restore(&self, restore: CoreRestore<'_>) -> Result<(), Error> {
        self.rules(&restore.table.name)?
            .restore(self.connection, restore)
    }

    async fn core_operation(&self, operation: CoreOperation<'_>) -> Result<Value, Error> {
        self.rules(&operation.table.name)?
            .operation(self.connection, operation)
    }

    async fn core_table_operation(
        &self,
        operation: CoreTableOperation<'_>,
    ) -> Result<Value, Error> {
        self.rules(&operation.table.name)?
            .table_operation(self.connection, operation)
    }

    async fn core_read(&self, read: CoreRead<'_>) -> Result<Value, Error> {
        self.rules(&read.table.name)?.read(self.connection, read)
    }

    async fn core_read_many(&self, read: CoreReadMany<'_>) -> Result<Vec<Values>, Error> {
        self.rules(&read.table.name)?
            .read_many(self.connection, read)
    }

    async fn core_deadline(&self, deadline: CoreDeadline<'_>) -> Result<DeadlineRun, Error> {
        self.rules(&deadline.table.name)?
            .deadline(self.connection, deadline)
    }
}

/// The marks of a value as the queue client's conversion reads them: a
/// column's, without a name.
fn field(marks: Marks) -> QueueField {
    QueueField {
        name: String::new(),
        column: String::new(),
        json: marks.json,
        shape: None,
        list: marks.list,
        default: None,
        point: false,
        interval: marks.interval,
        uuid: marks.uuid,
        timestamp: marks.timestamp,
        boolean: marks.boolean,
    }
}

/// A value a statement binds, as SQLite holds it.
pub fn param(bound: &Bound) -> Result<SqlValue, String> {
    let marks = bound.marks;
    if marks.timestamp && !marks.json && !marks.list {
        return match &bound.value {
            Value::Null => Ok(SqlValue::Null),
            Value::String(text) => Ok(SqlValue::Text(millis(&utc_timestamp(text)?))),
            other => Err(format!("{other} is no timestamp")),
        };
    }
    if marks.numeric && !marks.json && !marks.list {
        // A decimal's text, which the column's NUMERIC affinity reads as
        // the number it writes.
        return match &bound.value {
            Value::Null => Ok(SqlValue::Null),
            Value::String(text) => Ok(SqlValue::Text(text.clone())),
            Value::Number(number) => Ok(SqlValue::Text(number.to_string())),
            other => Err(format!("{other} is no decimal")),
        };
    }
    if marks.binary && !marks.json && !marks.list {
        return match &bound.value {
            Value::Null => Ok(SqlValue::Null),
            Value::String(text) => {
                use base64::Engine as _;
                let bytes = base64::engine::general_purpose::STANDARD
                    .decode(text)
                    .map_err(|err| format!("{text:?} is no base64 bytes: {err}"))?;
                Ok(SqlValue::Blob(bytes))
            }
            other => Err(format!("{other} is no base64 bytes")),
        };
    }
    column_value(&bound.value, &field(marks))
}

/// The columns a command through the behaviors' core writes of its own
/// row (D103), as the core's adapter binds them on SQLite: each value the
/// JSON scalar of what the repository's own statement would bind, a UUID
/// its hyphenated text, a timestamp its text to the millisecond, a boolean
/// 1 or 0, a list and a JSON value their JSON text, and NULL null.
pub fn core_columns(table: &Table, columns: &[(String, Option<Bound>)]) -> Result<Values, Error> {
    let mut out = Values::new();
    for (column, bound) in columns {
        let refused = |err: String| Error::Invalid(format!("{}: {column}: {err}", table.name));
        let value = match bound {
            None => Value::Null,
            Some(bound) => match param(bound).map_err(refused)? {
                SqlValue::Null => Value::Null,
                SqlValue::Integer(n) => Value::from(n),
                SqlValue::Real(x) => serde_json::Number::from_f64(x)
                    .map(Value::Number)
                    .ok_or_else(|| refused(format!("{x} is no number a column holds")))?,
                SqlValue::Text(text) => Value::String(text),
                SqlValue::Blob(bytes) => {
                    use base64::Engine as _;
                    Value::String(base64::engine::general_purpose::STANDARD.encode(bytes))
                }
            },
        };
        out.insert(column.clone(), value);
    }
    Ok(out)
}

/// A timestamp in UTC with exactly three digits of fraction, the form a
/// SQLite column's default writes: a longer fraction is truncated, as the
/// column would hold the default's.
fn millis(utc: &str) -> String {
    let body = utc.strip_suffix('Z').unwrap_or(utc);
    let (whole, fraction) = body.split_once('.').unwrap_or((body, ""));
    let mut digits: String = fraction.chars().take(3).collect();
    while digits.len() < 3 {
        digits.push('0');
    }
    format!("{whole}.{digits}Z")
}

/// A column's value as its row's member: a UUID in base62, a decimal as
/// its text, and the rest as a queue's message reads a column.
fn member(cell: ValueRef<'_>, column: &Column) -> Result<Value, String> {
    if matches!(cell, ValueRef::Null) {
        return Ok(Value::Null);
    }
    let scalar = !column.json && !column.list;
    if column.numeric && scalar {
        return match cell {
            ValueRef::Integer(i) => Ok(Value::String(i.to_string())),
            ValueRef::Real(f) => Ok(Value::String(f.to_string())),
            ValueRef::Text(bytes) => std::str::from_utf8(bytes)
                .map(|text| Value::String(text.to_owned()))
                .map_err(|err| err.to_string()),
            ValueRef::Blob(_) | ValueRef::Null => Err("the column holds no decimal".to_owned()),
        };
    }
    if column.binary && scalar {
        return match cell {
            ValueRef::Blob(bytes) => {
                use base64::Engine as _;
                Ok(Value::String(
                    base64::engine::general_purpose::STANDARD.encode(bytes),
                ))
            }
            ValueRef::Text(bytes) => std::str::from_utf8(bytes)
                .map(|text| Value::String(text.to_owned()))
                .map_err(|err| err.to_string()),
            _ => Err("the column holds no bytes".to_owned()),
        };
    }
    let value = member_value(cell, &field(Marks::of(column)))?.unwrap_or(Value::Null);
    match value {
        Value::String(text) if column.uuid && scalar => parse_uuid(&text)
            .map(|uuid| Value::String(uuid_to_base62(uuid)))
            .ok_or_else(|| format!("the column holds {text:?}, no UUID")),
        Value::Array(elements) if column.uuid && column.list && !column.json => elements
            .into_iter()
            .map(|element| match element {
                Value::String(text) => parse_uuid(&text)
                    .map(|uuid| Value::String(uuid_to_base62(uuid)))
                    .ok_or_else(|| format!("the column holds {text:?}, no UUID")),
                other => Ok(other),
            })
            .collect::<Result<Vec<_>, _>>()
            .map(Value::Array),
        other => Ok(other),
    }
}

/// A rusqlite error as a repository's: the constraint that refused a row,
/// the busy writer, or the database's failure.
pub fn failure(context: &str, err: &rusqlite::Error) -> Error {
    if let rusqlite::Error::SqliteFailure(code, message) = err {
        let message = message.clone().unwrap_or_else(|| code.to_string());
        match code.code {
            ErrorCode::DatabaseBusy | ErrorCode::DatabaseLocked => {
                return Error::Busy(format!("{context}: {message}"));
            }
            ErrorCode::ConstraintViolation => {
                if code.extended_code == rusqlite::ffi::SQLITE_CONSTRAINT_TRIGGER {
                    if let Some((table, column)) = fenced_target(&message) {
                        return Error::Constraint(Constraint {
                            kind: ConstraintKind::Check,
                            columns: vec![column.to_owned()],
                            constraint: Some(format!("{table}_{column}_fence")),
                            message,
                        });
                    }
                    if let Some((table, column, clean)) = state_guard_target(&message) {
                        return Error::Constraint(Constraint {
                            kind: ConstraintKind::Check,
                            columns: vec![column.to_owned()],
                            constraint: Some(format!("{table}_{column}_transition_guard")),
                            message: clean,
                        });
                    }
                    if let Some(table) = directory_guard_target(&message) {
                        return Error::Constraint(Constraint {
                            kind: ConstraintKind::Check,
                            columns: Vec::new(),
                            constraint: Some(format!("{table}_directory_guard")),
                            message,
                        });
                    }
                }
                let kind = match code.extended_code {
                    rusqlite::ffi::SQLITE_CONSTRAINT_UNIQUE
                    | rusqlite::ffi::SQLITE_CONSTRAINT_PRIMARYKEY => Some(ConstraintKind::Unique),
                    rusqlite::ffi::SQLITE_CONSTRAINT_FOREIGNKEY => Some(ConstraintKind::ForeignKey),
                    rusqlite::ffi::SQLITE_CONSTRAINT_TRIGGER
                        if message.starts_with("FOREIGN KEY constraint failed") =>
                    {
                        Some(ConstraintKind::ForeignKey)
                    }
                    rusqlite::ffi::SQLITE_CONSTRAINT_NOTNULL => Some(ConstraintKind::NotNull),
                    rusqlite::ffi::SQLITE_CONSTRAINT_CHECK => Some(ConstraintKind::Check),
                    _ => None,
                };
                if let Some(kind) = kind {
                    return Error::Constraint(Constraint {
                        kind,
                        columns: constraint_columns(&message),
                        constraint: message
                            .strip_prefix("CHECK constraint failed: ")
                            .map(str::to_owned),
                        message,
                    });
                }
            }
            _ => {}
        }
    }
    Error::Database(format!("{context}: {}", chain(err)))
}

/// Extracts `(table, column)` from a SQLite `@fenced` trigger abort message
/// (`<table>.<column> is fenced: ...`, D119).
fn fenced_target(message: &str) -> Option<(&str, &str)> {
    let before = message.split_once(" is fenced:")?.0;
    let target = match before.rfind([' ', ':', '\t', '\n']) {
        Some(i) => &before[i + 1..],
        None => before,
    };
    let (table, column) = target.split_once('.')?;
    if table.is_empty() || column.is_empty() {
        return None;
    }
    Some((table, column))
}

/// Extracts the table from the abort message of a guard on the rows an
/// issuer's directory keeps (`<table> is the directory's: ...`, #1323).
fn directory_guard_target(message: &str) -> Option<&str> {
    let before = message
        .split_once(" is the directory's: only the directory sync writes the row")?
        .0;
    before
        .rsplit([' ', '\t', '\n'])
        .next()
        .filter(|table| !table.is_empty())
}

const SQLITE_STATE_GUARD_SUFFIX: &str =
    " cannot make this move: its state machine does not list it";

/// Extracts `(table, column, clean_message)` from a SQLite `@stateMachine`
/// trigger abort message
/// (`<table>.<column> cannot make this move: its state machine does not list it`,
/// D118).
fn state_guard_target(message: &str) -> Option<(&str, &str, String)> {
    let before = message.split_once(SQLITE_STATE_GUARD_SUFFIX)?.0;
    let target = match before.rfind([' ', ':', '\t', '\n']) {
        Some(i) => &before[i + 1..],
        None => before,
    };
    let (table, column) = target.split_once('.')?;
    if table.is_empty() || column.is_empty() {
        return None;
    }
    Some((
        table,
        column,
        format!("{target}{SQLITE_STATE_GUARD_SUFFIX}"),
    ))
}

/// The columns SQLite's message of a constraint names, `UNIQUE constraint
/// failed: entry.account_id, entry.external_id`, without their table;
/// none for a message that names none, a foreign key's or a check's.
fn constraint_columns(message: &str) -> Vec<String> {
    let Some((head, list)) = message.split_once(": ") else {
        return Vec::new();
    };
    if !head.starts_with("UNIQUE")
        && !head.starts_with("NOT NULL")
        && !head.starts_with("FOREIGN KEY")
    {
        return Vec::new();
    }
    let list = list.split(" (").next().unwrap_or(list);
    list.split(", ")
        .map(|name| name.rsplit('.').next().unwrap_or(name).to_owned())
        .collect()
}

pub(crate) fn cell_value(cell: ValueRef<'_>, column: &Column) -> Result<Value, String> {
    member(cell, column)
}

impl Repositories<'_> {
    /// Runs the declared query `name` on SQLite and returns all decoded rows (D86).
    pub fn query_many<P, R>(&self, name: &str, params: &P) -> Result<Vec<R>, Error>
    where
        P: Serialize + ?Sized,
        R: DeserializeOwned,
    {
        super::queries::sqlite::run_many(self, name, params)
    }

    /// Runs the declared query `name` on SQLite expecting exactly one row
    /// (`Error::NotFound` on zero, `Error::TooManyRows` on more than one, D95).
    pub fn query_one<P, R>(&self, name: &str, params: &P) -> Result<R, Error>
    where
        P: Serialize + ?Sized,
        R: DeserializeOwned,
    {
        super::queries::sqlite::run_one(self, name, params)
    }

    /// Runs the declared query `name` on SQLite expecting zero or one row
    /// (`Error::TooManyRows` on more than one, D95).
    pub fn query_optional<P, R>(&self, name: &str, params: &P) -> Result<Option<R>, Error>
    where
        P: Serialize + ?Sized,
        R: DeserializeOwned,
    {
        super::queries::sqlite::run_optional(self, name, params)
    }

    /// Runs the paged declared query `name` on SQLite and returns one page of
    /// rows and its next cursor key when more rows follow (D86).
    pub fn query_page<P, R, K>(
        &self,
        name: &str,
        params: &P,
        page: Option<&super::queries::QueryPageOptions<K>>,
    ) -> Result<super::queries::QueryPage<R, K>, Error>
    where
        P: Serialize + ?Sized,
        R: DeserializeOwned,
        K: Serialize + DeserializeOwned,
    {
        super::queries::sqlite::run_page(self, name, params, page)
    }
}

/// Rewrites `<tbl>.search_text LIKE ?n ESCAPE '\'` conditions to use the
/// table's FTS5 trigram virtual table (`"<tbl>_search_fts"`) whenever the
/// unescaped search term has at least 3 Unicode scalar values (and no NUL
/// byte) and the virtual table exists in `sqlite_schema` (D62, #642).
/// Shorter terms, synthetic projection aliases (`_search`), and tables
/// without an FTS5 index stay on `LIKE ... ESCAPE '\'`.
fn rewrite_search_fts<'s>(
    connection: &Connection,
    sql: &'s str,
    mut args: Vec<SqlValue>,
) -> (Cow<'s, str>, Vec<SqlValue>) {
    if !sql.contains("search_text") || !sql.contains(" LIKE ?") {
        return (Cow::Borrowed(sql), args);
    }
    let bytes = sql.as_bytes();
    let mut checked = HashMap::<String, bool>::new();
    let mut out = String::new();
    let mut last = 0usize;
    let mut i = 0usize;
    while i < bytes.len() {
        if bytes[i] == b'\'' {
            i = skip_single_quoted(bytes, i);
            continue;
        }
        let Some((raw_table, table_name, after_table)) = read_table_ident(sql, i) else {
            i += 1;
            continue;
        };
        let Some((param_num, after_clause)) = read_search_like_clause(sql, after_table) else {
            i = after_table;
            continue;
        };
        if let Some(replacement) = try_fts_replacement(
            connection,
            sql,
            raw_table,
            &table_name,
            param_num,
            &mut args,
            &mut checked,
        ) {
            if out.is_empty() {
                out.reserve(sql.len() + 64);
            }
            out.push_str(&sql[last..i]);
            out.push_str(&replacement);
            last = after_clause;
        }
        i = after_clause;
    }
    if out.is_empty() {
        return (Cow::Borrowed(sql), args);
    }
    out.push_str(&sql[last..]);
    (Cow::Owned(out), args)
}

fn try_fts_replacement(
    connection: &Connection,
    sql: &str,
    raw_table: &str,
    table_name: &str,
    param_num: usize,
    args: &mut Vec<SqlValue>,
    checked: &mut HashMap<String, bool>,
) -> Option<String> {
    if table_name.is_empty() || table_name == "_search" || param_num == 0 || param_num > args.len()
    {
        return None;
    }
    let SqlValue::Text(pattern) = &args[param_num - 1] else {
        return None;
    };
    let term = unescape_like_pattern(pattern)?;
    let fts_query = fts_trigram_query(&term)?;
    let fts_name = search_text_fts_table(table_name);
    let exists = *checked
        .entry(fts_name.clone())
        .or_insert_with(|| has_fts_table(connection, &fts_name));
    if !exists {
        return None;
    }
    let bind_num = if count_param_refs(sql, param_num) == 1 {
        args[param_num - 1] = SqlValue::Text(fts_query);
        param_num
    } else {
        args.push(SqlValue::Text(fts_query));
        args.len()
    };
    let quoted_fts = format!("\"{}\"", fts_name.replace('"', "\"\""));
    Some(format!(
        "{raw_table}.rowid IN (SELECT rowid FROM {quoted_fts} WHERE {quoted_fts} MATCH ?{bind_num})"
    ))
}

fn has_fts_table(connection: &Connection, fts_name: &str) -> bool {
    let Ok(mut stmt) =
        connection.prepare_cached("SELECT 1 FROM sqlite_schema WHERE type = 'table' AND name = ?1")
    else {
        return false;
    };
    stmt.exists([fts_name]).unwrap_or(false)
}

fn skip_single_quoted(bytes: &[u8], mut i: usize) -> usize {
    i += 1;
    while i < bytes.len() {
        if bytes[i] == b'\'' {
            i += 1;
            if i < bytes.len() && bytes[i] == b'\'' {
                i += 1;
                continue;
            }
            break;
        }
        i += 1;
    }
    i
}

fn is_ident_byte(b: u8) -> bool {
    b == b'_' || b == b'$' || b.is_ascii_alphanumeric()
}

fn read_quoted_ident(sql: &str, i: usize) -> Option<(&str, String, usize)> {
    let bytes = sql.as_bytes();
    let mut name = String::new();
    let mut j = i + 1;
    while j < bytes.len() {
        if bytes[j] == b'"' {
            if j + 1 < bytes.len() && bytes[j + 1] == b'"' {
                name.push('"');
                j += 2;
                continue;
            }
            return (!name.is_empty()).then_some((&sql[i..=j], name, j + 1));
        }
        let ch = sql[j..].chars().next()?;
        name.push(ch);
        j += ch.len_utf8();
    }
    None
}

fn read_table_ident(sql: &str, i: usize) -> Option<(&str, String, usize)> {
    let bytes = sql.as_bytes();
    let blocked =
        i > 0 && (bytes[i - 1] == b'.' || bytes[i - 1] == b'"' || is_ident_byte(bytes[i - 1]));
    if bytes[i] == b'"' {
        let (raw, name, end) = read_quoted_ident(sql, i)?;
        if blocked {
            return Some((raw, String::new(), end));
        }
        return Some((raw, name, end));
    }
    if blocked || !(bytes[i] == b'_' || bytes[i].is_ascii_alphabetic()) {
        return None;
    }
    let mut j = i + 1;
    while j < bytes.len() && is_ident_byte(bytes[j]) {
        j += 1;
    }
    let ident = &sql[i..j];
    Some((ident, ident.to_owned(), j))
}

fn read_search_like_clause(sql: &str, pos: usize) -> Option<(usize, usize)> {
    let rest = &sql[pos..];
    let after_prefix = if let Some(r) = rest.strip_prefix(".search_text LIKE ?") {
        pos + (rest.len() - r.len())
    } else {
        let r = rest.strip_prefix(".\"search_text\" LIKE ?")?;
        pos + (rest.len() - r.len())
    };
    let bytes = sql.as_bytes();
    let mut p = after_prefix;
    while p < bytes.len() && bytes[p].is_ascii_digit() {
        p += 1;
    }
    if p == after_prefix {
        return None;
    }
    let param_num: usize = sql[after_prefix..p].parse().ok()?;
    let suffix = " ESCAPE '\\'";
    if !sql[p..].starts_with(suffix) {
        return None;
    }
    Some((param_num, p + suffix.len()))
}

fn count_param_refs(sql: &str, param_num: usize) -> usize {
    let needle = format!("?{param_num}");
    let bytes = sql.as_bytes();
    let mut count = 0usize;
    let mut i = 0usize;
    while i < bytes.len() {
        if bytes[i] == b'\'' {
            i = skip_single_quoted(bytes, i);
            continue;
        }
        if bytes[i] == b'"' {
            if let Some((_, _, end)) = read_quoted_ident(sql, i) {
                i = end;
                continue;
            }
        }
        if bytes[i..].starts_with(needle.as_bytes()) {
            let after = i + needle.len();
            if after == bytes.len() || !bytes[after].is_ascii_digit() {
                count += 1;
                i = after;
                continue;
            }
        }
        i += 1;
    }
    count
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_directory_guards_abort_names_its_table() {
        let message =
            "team_member is the directory's: only the directory sync writes the row (code 1811)";
        assert_eq!(directory_guard_target(message), Some("team_member"));
        assert_eq!(directory_guard_target("team is kept"), None);
    }

    #[test]
    fn a_timestamp_is_bound_to_the_millisecond() {
        let bound = |text: &str| Bound {
            value: Value::String(text.to_owned()),
            marks: Marks::TIMESTAMP,
        };
        assert_eq!(
            param(&bound("2026-10-11T09:15:00+02:00")).unwrap(),
            SqlValue::Text("2026-10-11T07:15:00.000Z".into())
        );
        assert_eq!(
            param(&bound("2026-10-11T09:15:00.5Z")).unwrap(),
            SqlValue::Text("2026-10-11T09:15:00.500Z".into())
        );
        assert_eq!(
            param(&bound("2026-10-11T09:15:00.123456Z")).unwrap(),
            SqlValue::Text("2026-10-11T09:15:00.123Z".into())
        );
        assert!(param(&bound("yesterday")).is_err());
    }

    /// A table with createdAt and updatedAt, its statements as sqlutil
    /// writes them on SQLite.
    const NOTE: &str = r#"{
  "dialect": "sqlite",
  "clauses": {
    "eq": "%s = ?%d", "ne": "%s IS DISTINCT FROM ?%d", "gt": "%s > ?%d", "gte": "%s >= ?%d",
    "lt": "%s < ?%d", "lte": "%s <= ?%d", "ilike": "%s LIKE ?%d ESCAPE '\\'", "in": "%s IN (%s)",
    "noneOf": "(%s IN (%s)) IS NOT TRUE", "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
    "search": "%s LIKE ?%d ESCAPE '\\'", "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
    "set": "%s = ?%d", "setNull": "%s = NULL", "pageKey": "page_key.%s", "placeholder": "?%d",
    "default": "", "or": " OR ", "group": "(%s)", "where": " WHERE ", "and": " AND ",
    "orderBy": " ORDER BY ", "orderTerm": "%s %s", "limit": " LIMIT %d", "offset": " OFFSET %d",
    "changed": "(%s) IS DISTINCT FROM (%s)", "never": "FALSE", "null": "NULL"
  },
  "defaultLimit": 100,
  "tables": [{
    "name": "Note",
    "table": "note",
    "key": "id",
    "columns": [
      {"name": "id", "column": "id", "field": "id", "qualified": "note.id", "key": true, "auto": true, "required": true},
      {"name": "title", "column": "title", "field": "title", "qualified": "note.title", "required": true, "filter": ["eq"]},
      {"name": "createdAt", "column": "created_at", "field": "createdAt", "qualified": "note.created_at", "timestamp": true, "audit": "createdAt", "required": true},
      {"name": "updatedAt", "column": "updated_at", "field": "updatedAt", "qualified": "note.updated_at", "timestamp": true, "audit": "updatedAt", "required": true}
    ],
    "statements": {
      "columns": "\"id\", \"title\", \"created_at\", \"updated_at\"",
      "getOne": "SELECT \"id\", \"title\", \"created_at\", \"updated_at\" FROM note WHERE id = ?1",
      "findMany": "SELECT %s FROM note%s%s%s",
      "count": "SELECT COUNT(*) FROM note%s",
      "insert": "INSERT INTO note (%s) VALUES (%s) RETURNING %s",
      "update": "UPDATE note SET %s WHERE id = ?%d",
      "returning": " RETURNING \"id\", \"title\", \"created_at\", \"updated_at\"",
      "updateMany": "UPDATE note SET %s%s",
      "updatedAt": "updated_at = strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now')",
      "updatedBy": "updated_by = ?%d",
      "delete": "DELETE FROM note WHERE id = ?1"
    }
  }]
}"#;

    /// A row's times are the database's clock's alone: an update stamps
    /// updated_at from SQLite's clock, as the insert's default stamps
    /// created_at, so a server whose clock (the session's) runs an hour
    /// behind the database's stamps no row earlier than its insert.
    #[test]
    fn an_update_stamps_updated_at_from_the_database_clock() {
        let definition = Definition::parse(NOTE).expect("the definition");
        let connection = Connection::open_in_memory().expect("open");
        connection
            .execute_batch(
                "CREATE TABLE note (id INTEGER PRIMARY KEY, title TEXT NOT NULL, \
                 created_at TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL, \
                 updated_at TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL)",
            )
            .expect("create the table");
        let behind = std::time::SystemTime::now() - std::time::Duration::from_secs(60 * 60);
        let orm = Repositories::new(&connection, &definition)
            .expect("the repositories")
            .with_session(Session {
                now: Some(behind),
                ..Session::default()
            });
        let notes = orm.table("Note").expect("the table");
        let input = |title: &str| {
            let mut values = Values::new();
            values.insert("title".to_owned(), Value::from(title));
            values
        };
        let at = |row: &Values, member: &str| row[member].as_str().expect("a time").to_owned();
        let created = notes.create_one(&input("Draft")).expect("create the note");
        assert_eq!(at(&created, "updatedAt"), at(&created, "createdAt"));
        let updated = notes
            .update_one(&created["id"], &input("Final"), &WriteOptions::default())
            .expect("update the note");
        assert!(
            at(&updated, "updatedAt") >= at(&created, "createdAt"),
            "updated at {}, before its insert at {}",
            at(&updated, "updatedAt"),
            at(&created, "createdAt")
        );
        assert_eq!(
            notes
                .update_many(None, &input("Filed"))
                .expect("update the notes"),
            1
        );
        let filed = notes.get_one(&created["id"]).expect("read the note");
        assert!(at(&filed, "updatedAt") >= at(&updated, "updatedAt"));
        assert_eq!(at(&filed, "createdAt"), at(&created, "createdAt"));
    }

    /// A table keyed by text, with the statements a reach reads.
    const MEMO: &str = r#"{
  "dialect": "sqlite",
  "clauses": {
    "eq": "%s = ?%d", "ne": "%s IS DISTINCT FROM ?%d", "gt": "%s > ?%d", "gte": "%s >= ?%d",
    "lt": "%s < ?%d", "lte": "%s <= ?%d", "ilike": "%s LIKE ?%d ESCAPE '\\'", "in": "%s IN (%s)",
    "noneOf": "(%s IN (%s)) IS NOT TRUE", "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
    "search": "%s LIKE ?%d ESCAPE '\\'", "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
    "set": "%s = ?%d", "setNull": "%s = NULL", "pageKey": "page_key.%s", "placeholder": "?%d",
    "default": "", "or": " OR ", "group": "(%s)", "where": " WHERE ", "and": " AND ",
    "orderBy": " ORDER BY ", "orderTerm": "%s %s", "limit": " LIMIT %d", "offset": " OFFSET %d",
    "changed": "(%s) IS DISTINCT FROM (%s)", "never": "FALSE", "null": "NULL"
  },
  "defaultLimit": 100,
  "tables": [{
    "name": "Memo",
    "table": "memo",
    "key": "id",
    "columns": [
      {"name": "id", "column": "id", "field": "id", "qualified": "memo.id", "key": true, "required": true, "filter": ["eq", "in"]},
      {"name": "title", "column": "title", "field": "title", "qualified": "memo.title", "required": true}
    ],
    "statements": {
      "columns": "\"id\", \"title\"",
      "getOne": "SELECT \"id\", \"title\" FROM memo WHERE id = ?1",
      "findOne": "SELECT %s FROM memo%s%s LIMIT 1",
      "findMany": "SELECT %s FROM memo%s%s%s",
      "count": "SELECT COUNT(*) FROM memo%s",
      "insert": "INSERT INTO memo (%s) VALUES (%s) RETURNING %s",
      "update": "UPDATE memo SET %s WHERE id = ?%d",
      "returning": " RETURNING \"id\", \"title\"",
      "updateMany": "UPDATE memo SET %s%s",
      "delete": "DELETE FROM memo WHERE id = ?1"
    }
  }]
}"#;

    /// A batch create by a caller with grants checks the rows it made in
    /// one read of their keys (D156), and is refused as a row at a time
    /// was when one of them is a row no grant reaches.
    #[test]
    fn a_batch_create_reads_the_reach_of_its_rows_at_once_and_refuses_one_unreached() {
        let definition = Definition::parse(MEMO).expect("the definition");
        let connection = Connection::open_in_memory().expect("open");
        connection
            .execute_batch("CREATE TABLE memo (id TEXT PRIMARY KEY, title TEXT NOT NULL)")
            .expect("create the table");
        let grant = |target: &str| crate::auth::GrantReach {
            id: format!("g-{target}"),
            target_type: "Memo".to_owned(),
            target_id: target.to_owned(),
            reaches: Default::default(),
        };
        let statements = std::sync::Mutex::new(Vec::<String>::new());
        let trace = |sql: &str| statements.lock().unwrap().push(sql.to_owned());
        let orm = Repositories::new(&connection, &definition)
            .expect("the repositories")
            .with_session(Session {
                trace: Some(&trace),
                access: Some(AccessCaller {
                    subject: Some("party".to_owned()),
                    grants: Some(vec![grant("m1"), grant("m2"), grant("m3")]),
                    ..AccessCaller::default()
                }),
                ..Session::default()
            });
        let memos = orm.table("Memo").expect("the table");
        let input = |id: &str| {
            let mut values = Values::new();
            values.insert("id".to_owned(), Value::from(id));
            values.insert("title".to_owned(), Value::from(id));
            values
        };
        let reads = |statements: &std::sync::Mutex<Vec<String>>| {
            statements
                .lock()
                .unwrap()
                .drain(..)
                .filter(|sql| sql.starts_with("SELECT"))
                .collect::<Vec<_>>()
        };
        let created = memos
            .create_many(&[input("m1"), input("m2")])
            .expect("the grants reach both");
        assert_eq!(created.len(), 2);
        assert_eq!(
            reads(&statements),
            ["SELECT \"id\", \"title\" FROM memo WHERE memo.id IN (?1, ?2) AND (memo.id = ?3 OR memo.id = ?4 OR memo.id = ?5)"]
        );
        let refused = memos.create_many(&[input("m3"), input("m4")]);
        assert!(
            matches!(&refused, Err(Error::AccessRefused { message, needs: None }) if message == "Memo: the row is not one the caller's grants reach"),
            "{refused:?}"
        );
        assert_eq!(reads(&statements).len(), 1);
    }

    /// The rows an operation makes (Tree's copy, #1360) are held to the
    /// caller's grants as a create's are, and its row is asked as the
    /// definition's reads say.
    #[test]
    fn an_operation_that_makes_a_row_no_grant_reaches_is_refused() {
        struct Copies;
        impl Rules for Copies {
            fn create(&self, _: &Connection, _: CoreCreate<'_>) -> Result<String, Error> {
                unreachable!()
            }
            fn update(&self, _: &Connection, _: CoreUpdate<'_>) -> Result<(), Error> {
                unreachable!()
            }
            fn delete(&self, _: &Connection, _: CoreDelete<'_>) -> Result<(), Error> {
                unreachable!()
            }
            fn operation(&self, on: &Connection, made: CoreOperation<'_>) -> Result<Value, Error> {
                let id = made.params["id"].as_str().expect("the id").to_owned();
                on.execute(
                    "INSERT INTO memo (id, title) VALUES (?1, 'copy')",
                    [id.as_str()],
                )
                .map_err(|err| failure("insert", &err))?;
                made.created.lock().unwrap().push(id);
                Ok(Value::Null)
            }
        }
        let mut memo: Value = serde_json::from_str(MEMO).expect("the definition");
        memo["tables"][0]["behaviors"] = serde_json::json!({"reads": {"tree": ["copy"]}});
        let definition = Definition::parse(&memo.to_string()).expect("the definition");
        let connection = Connection::open_in_memory().expect("open");
        connection
            .execute_batch(
                "CREATE TABLE memo (id TEXT PRIMARY KEY, title TEXT NOT NULL);
                 INSERT INTO memo VALUES ('m1', 'one'), ('m9', 'nine')",
            )
            .expect("create the table");
        let grant = |target: &str| crate::auth::GrantReach {
            id: format!("g-{target}"),
            target_type: "Memo".to_owned(),
            target_id: target.to_owned(),
            reaches: Default::default(),
        };
        let rules = Copies;
        let orm = Repositories::new(&connection, &definition)
            .expect("the repositories")
            .with_rules(&rules)
            .with_session(Session {
                access: Some(AccessCaller {
                    subject: Some("party".to_owned()),
                    grants: Some(vec![grant("m1"), grant("m2")]),
                    ..AccessCaller::default()
                }),
                ..Session::default()
            });
        let memos = orm.table("Memo").expect("the table");
        let copy = |of: &str, to: &str| {
            memos.operation(
                "tree",
                "copy",
                &Value::from(of),
                &serde_json::json!({"id": to}),
                &WriteOptions::default(),
            )
        };
        copy("m1", "m2").expect("a grant reaches the copy");
        let refused = copy("m1", "m3");
        assert!(
            matches!(&refused, Err(Error::AccessRefused { message, needs: None }) if message == "Memo: the row is not one the caller's grants reach"),
            "{refused:?}"
        );
        let hidden = copy("m9", "m2");
        assert!(matches!(&hidden, Err(Error::NotFound(_))), "{hidden:?}");
    }

    #[test]
    fn a_constraint_names_its_columns() {
        assert_eq!(
            constraint_columns("UNIQUE constraint failed: entry.account_id, entry.external_id"),
            vec!["account_id", "external_id"]
        );
        assert_eq!(
            constraint_columns("NOT NULL constraint failed: entry.memo"),
            vec!["memo"]
        );
        assert!(constraint_columns("FOREIGN KEY constraint failed").is_empty());
        assert_eq!(
            constraint_columns(
                "FOREIGN KEY constraint failed: team_member.member (names no user or team)"
            ),
            vec!["member"]
        );
        assert_eq!(
            constraint_columns(
                "FOREIGN KEY constraint failed: team_member.member (team cannot be a member of itself)"
            ),
            vec!["member"]
        );
        let trigger_err = rusqlite::Error::SqliteFailure(
            rusqlite::ffi::Error {
                code: ErrorCode::ConstraintViolation,
                extended_code: rusqlite::ffi::SQLITE_CONSTRAINT_TRIGGER,
            },
            Some(
                "FOREIGN KEY constraint failed: team_member.member (names no user or team)".into(),
            ),
        );
        match failure("insert", &trigger_err) {
            Error::Constraint(constraint) => {
                assert_eq!(constraint.kind, ConstraintKind::ForeignKey);
                assert_eq!(constraint.columns, vec!["member"]);
            }
            other => panic!("expected foreign key constraint, got {other:?}"),
        }
    }

    #[test]
    fn list_filters_query_json_arrays_on_sqlite() {
        use crate::orm::List;
        let json = r#"{
          "dialect": "sqlite",
          "clauses": {
            "eq": "%s = ?%d", "ne": "%s IS DISTINCT FROM ?%d", "gt": "%s > ?%d", "gte": "%s >= ?%d",
            "lt": "%s < ?%d", "lte": "%s <= ?%d", "ilike": "%s LIKE ?%d ESCAPE '\\'", "in": "%s IN (%s)",
            "noneOf": "(%s IN (%s)) IS NOT TRUE",
            "listContains": "EXISTS (SELECT 1 FROM json_tree(%s) AS _r WHERE CASE WHEN _r.parent IS NULL THEN NOT EXISTS (SELECT 1 FROM json_each(?%d) AS _w WHERE NOT EXISTS (SELECT 1 FROM json_each(_r.value) AS _c WHERE _c.value = _w.value)) ELSE 0 END)",
            "listOverlaps": "EXISTS (SELECT 1 FROM json_each(%s) AS _a JOIN json_each(?%d) AS _b ON _a.value = _b.value)",
            "listEq": "EXISTS (SELECT 1 FROM json_tree(%s) AS _r JOIN json_tree(?%d) AS _w ON _r.parent IS NULL AND _w.parent IS NULL WHERE CASE WHEN _r.parent IS NULL AND _w.parent IS NULL THEN json_array_length(_r.value) = json_array_length(_w.value) AND NOT EXISTS (SELECT 1 FROM json_each(_r.value) AS _a JOIN json_each(_w.value) AS _b ON _a.key = _b.key WHERE _a.value IS NOT _b.value) ELSE 0 END)",
            "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
            "search": "%s LIKE ?%d ESCAPE '\\'", "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
            "set": "%s = ?%d", "setNull": "%s = NULL", "pageKey": "page_key.%s", "placeholder": "?%d",
            "default": "", "or": " OR ", "group": "(%s)", "where": " WHERE ", "and": " AND ",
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
              {"name": "name", "column": "name", "field": "name", "qualified": "item.name", "required": true},
              {"name": "tags", "column": "tags", "field": "tags", "qualified": "item.tags", "list": true, "filter": ["contains", "overlaps", "eq", "isNull"]},
              {"name": "watchers", "column": "watchers", "field": "watchers", "qualified": "item.watchers", "list": true, "uuid": true, "filter": ["contains", "overlaps", "eq", "isNull"]},
              {"name": "counts", "column": "counts", "field": "counts", "qualified": "item.counts", "list": true, "int64": true, "filter": ["contains", "overlaps", "eq", "isNull"]},
              {"name": "flags", "column": "flags", "field": "flags", "qualified": "item.flags", "list": true, "boolean": true, "filter": ["contains", "overlaps", "eq", "isNull"]},
              {"name": "durations", "column": "durations", "field": "durations", "qualified": "item.durations", "list": true, "interval": true, "filter": ["contains", "overlaps", "eq", "isNull"]}
            ],
            "statements": {
              "columns": "\"id\", \"name\", \"tags\", \"watchers\", \"counts\", \"flags\", \"durations\"",
              "qualifiedColumns": "item.id, item.name, item.tags, item.watchers, item.counts, item.flags, item.durations",
              "findMany": "SELECT %s FROM item%s%s%s",
              "count": "SELECT COUNT(*) FROM item%s",
              "insert": "INSERT INTO item (%s) VALUES (%s) RETURNING %s"
            }
          }]
        }"#;
        let definition = Definition::parse(json).expect("definition");
        let connection = Connection::open_in_memory().expect("open");
        connection
            .execute_batch(
                "CREATE TABLE item (id TEXT PRIMARY KEY, name TEXT NOT NULL, tags TEXT, watchers TEXT, counts TEXT, flags TEXT, durations TEXT)",
            )
            .expect("create table");
        let orm = Repositories::new(&connection, &definition).expect("repositories");
        let items = orm.table("Item").expect("table");
        let u1 = "00000000-0000-4000-8000-000000000011";
        let u2 = "00000000-0000-4000-8000-000000000022";
        for row in [
            serde_json::json!({"id": "1", "name": "ab", "tags": ["a", "b"], "watchers": [u1, u2], "counts": [10, 20], "flags": [true, false], "durations": ["1h", "30m"]}),
            serde_json::json!({"id": "2", "name": "ba", "tags": ["b", "a"], "watchers": [u2, u1], "counts": [20, 10], "flags": [false, true], "durations": ["30m"]}),
            serde_json::json!({"id": "3", "name": "empty", "tags": [], "watchers": [], "counts": [], "flags": [], "durations": []}),
            serde_json::json!({"id": "4", "name": "nulls"}),
        ] {
            let map = row.as_object().unwrap().clone();
            items.create_one(&map).expect("create");
        }

        let names = |filter: Value| -> Vec<String> {
            let found = items
                .find_many(filter.as_object(), &FindOptions::default())
                .expect("find_many");
            let mut out: Vec<String> = found
                .rows
                .into_iter()
                .map(|r| r["name"].as_str().unwrap().to_owned())
                .collect();
            out.sort();
            out
        };

        assert_eq!(
            names(serde_json::json!({"tags": List::contains(vec!["a", "b"])})),
            vec!["ab", "ba"]
        );
        assert_eq!(
            names(serde_json::json!({"tags": List::eq(vec!["a", "b"])})),
            vec!["ab"]
        );
        assert_eq!(
            names(serde_json::json!({"tags": List::overlaps(vec!["b", "z"])})),
            vec!["ab", "ba"]
        );
        assert_eq!(
            names(serde_json::json!({"tags": List::<&str>::contains(vec![])})),
            vec!["ab", "ba", "empty"]
        );
        assert!(names(serde_json::json!({"tags": List::<&str>::overlaps(vec![])})).is_empty());
        assert_eq!(
            names(serde_json::json!({"tags": List::<&str>::eq(vec![])})),
            vec!["empty"]
        );
        assert_eq!(
            names(
                serde_json::json!({"tags": List::<&str> { is_null: Some(true), ..Default::default() }})
            ),
            vec!["nulls"]
        );
        assert_eq!(
            names(
                serde_json::json!({"tags": List::<&str> { is_null: Some(false), ..Default::default() }})
            ),
            vec!["ab", "ba", "empty"]
        );
        assert_eq!(
            names(serde_json::json!({"watchers": List::contains(vec![u1, u2])})),
            vec!["ab", "ba"]
        );
        assert_eq!(
            names(serde_json::json!({"watchers": List::eq(vec![u1, u2])})),
            vec!["ab"]
        );
        assert_eq!(
            names(serde_json::json!({"counts": List::eq(vec![20, 10])})),
            vec!["ba"]
        );
        assert_eq!(
            names(serde_json::json!({"flags": List::eq(vec![true, false])})),
            vec!["ab"]
        );
        assert_eq!(
            names(serde_json::json!({"durations": List::contains(vec!["1h0m0s"])})),
            vec!["ab"]
        );
        assert_eq!(
            names(serde_json::json!({"durations": List::overlaps(vec!["30m0s"])})),
            vec!["ab", "ba"]
        );
    }

    #[tokio::test]
    async fn tables_serve_passes_standing_in_service_caller_to_rules() {
        use std::sync::{Mutex, OnceLock};

        struct RecordingRules {
            seen: Mutex<Vec<Caller>>,
        }

        impl Rules for RecordingRules {
            fn create(
                &self,
                connection: &Connection,
                create: CoreCreate<'_>,
            ) -> Result<String, Error> {
                self.seen.lock().unwrap().push(create.caller);
                let title = create
                    .fields
                    .get("title")
                    .and_then(Value::as_str)
                    .unwrap_or("");
                connection
                    .execute(
                        r#"INSERT INTO "note" ("title") VALUES (?1)"#,
                        rusqlite::params![title],
                    )
                    .map_err(|err| failure("insert", &err))?;
                Ok(connection.last_insert_rowid().to_string())
            }

            fn update(&self, _: &Connection, _: CoreUpdate<'_>) -> Result<(), Error> {
                unreachable!()
            }

            fn delete(&self, _: &Connection, _: CoreDelete<'_>) -> Result<(), Error> {
                unreachable!()
            }

            fn operation(&self, _: &Connection, _: CoreOperation<'_>) -> Result<Value, Error> {
                unreachable!()
            }
        }

        static DEF: OnceLock<Definition> = OnceLock::new();
        let def = || -> Result<&'static Definition, Error> {
            Ok(DEF.get_or_init(|| {
                let mut value: Value = serde_json::from_str(NOTE).unwrap();
                value["tables"][0]["behaviors"] = serde_json::json!({});
                Definition::parse(&value.to_string()).unwrap()
            }))
        };
        static OP: OnceLock<TableOperation> = OnceLock::new();
        let op = OP.get_or_init(|| {
            TableOperation::parse(
                r#"{"kind":"create","type":"Note","key":"id","view":["id","title"],"body":["title"]}"#,
            )
            .unwrap()
        });

        let path = std::env::temp_dir().join(format!(
            "superschematic-orm-standing-in-{}-{}.sqlite",
            std::process::id(),
            uuid::Uuid::new_v4().simple()
        ));
        let setup = Connection::open(&path).unwrap();
        setup
            .execute_batch(
                r#"CREATE TABLE "note" ("id" INTEGER PRIMARY KEY, "title" TEXT NOT NULL, "created_at" TEXT NOT NULL DEFAULT '2026-10-11T00:00:00.000Z', "updated_at" TEXT NOT NULL DEFAULT '2026-10-11T00:00:00.000Z');"#,
            )
            .unwrap();
        drop(setup);

        let db = Arc::new(Database::open(&path).unwrap());
        let rules = Arc::new(RecordingRules {
            seen: Mutex::new(Vec::new()),
        });
        let tables = Tables::new(Arc::clone(&db), def).with_rules(rules.clone());

        // 1. Calling service standing in (no principal): Caller::standing_in(deployable).
        let service = crate::ServiceCaller::new("billing-worker", ["billing-api"], "svc-sub");
        let req = TableRequest {
            input: Some(serde_json::json!({"title": "from service"})),
            service_caller: Some(service.clone()),
            ..Default::default()
        };
        tables.serve(op, None, req).await.unwrap();

        // 2. Calling service forwarding an end-user principal: principal wins (stands_in = false).
        let principal = Principal::new("user-42", ["notes.write"]);
        let req = TableRequest {
            input: Some(serde_json::json!({"title": "from user"})),
            service_caller: Some(service),
            ..Default::default()
        };
        tables.serve(op, Some(principal), req).await.unwrap();

        let seen = rules.seen.lock().unwrap().clone();
        assert_eq!(seen.len(), 2);
        assert_eq!(seen[0], Caller::standing_in("billing-worker"));
        assert!(seen[0].stands_in);
        assert!(seen[0].permissions.is_empty());
        assert_eq!(seen[1].subject, "user-42");
        assert!(!seen[1].stands_in);
        assert_eq!(seen[1].permissions, vec!["notes.write"]);

        let _ = std::fs::remove_file(&path);
        let _ = std::fs::remove_file(format!("{}-wal", path.display()));
        let _ = std::fs::remove_file(format!("{}-shm", path.display()));
    }

    #[test]
    fn projection_search_probe_filters_view_through_source_table() {
        let mut value: Value = serde_json::from_str(NOTE).unwrap();
        value["tables"][0]["name"] = Value::from("NoteView");
        value["tables"][0]["table"] = Value::from("note_view");
        value["tables"][0]["search"] = Value::from("note.search_text");
        value["tables"][0]["searchProbe"] =
            Value::from("note_view.id IN (SELECT note.id FROM note%s)");
        value["tables"][0]["statements"]["qualifiedColumns"] = Value::from(
            r#"note_view."id", note_view."title", note_view."created_at", note_view."updated_at""#,
        );
        value["tables"][0]["statements"]["findMany"] =
            Value::from("SELECT %s FROM note_view%s%s%s");
        value["tables"][0]["statements"]["count"] = Value::from("SELECT COUNT(*) FROM note_view%s");
        value["tables"][0]["columns"][0]["qualified"] = Value::from("note_view.id");
        value["tables"][0]["columns"][1]["qualified"] = Value::from("note_view.title");
        value["tables"][0]["columns"][2]["qualified"] = Value::from("note_view.created_at");
        value["tables"][0]["columns"][3]["qualified"] = Value::from("note_view.updated_at");
        let definition = Definition::parse(&value.to_string()).unwrap();

        let connection = Connection::open_in_memory().unwrap();
        connection
            .execute_batch(
                "CREATE TABLE note (id INTEGER PRIMARY KEY, title TEXT NOT NULL, \
                 search_text TEXT NOT NULL, \
                 created_at TEXT DEFAULT '2026-10-11T00:00:00.000Z' NOT NULL, \
                 updated_at TEXT DEFAULT '2026-10-11T00:00:00.000Z' NOT NULL); \
                 CREATE VIEW note_view AS SELECT id, title, created_at, updated_at FROM note; \
                 INSERT INTO note (id, title, search_text) VALUES \
                 (1, 'Alpha', 'alpha invoice'), \
                 (2, 'Beta', 'beta receipt');",
            )
            .unwrap();

        let orm = Repositories::new(&connection, &definition).unwrap();
        let view = orm.table("NoteView").unwrap();
        let filter = serde_json::json!({"searchText": "invoice"});
        let found = view
            .find_many(filter.as_object(), &FindOptions::default())
            .unwrap();
        assert_eq!(found.rows.len(), 1);
        assert_eq!(found.rows[0]["title"], "Alpha");
    }

    #[test]
    fn find_page_sorts_by_multiple_fields_with_mixed_directions_and_nulls_last() {
        let mut value: Value = serde_json::from_str(NOTE).unwrap();
        value["tables"][0]["columns"] = serde_json::json!([
            {"name": "id", "column": "id", "field": "id", "qualified": "note.id", "key": true, "required": true, "sortable": true},
            {"name": "rank", "column": "rank", "field": "rank", "qualified": "note.rank", "required": true, "sortable": true},
            {"name": "due", "column": "due", "field": "due", "qualified": "note.due", "required": false, "sortable": true},
            {"name": "title", "column": "title", "field": "title", "qualified": "note.title", "required": true, "sortable": true}
        ]);
        value["tables"][0]["statements"]["columns"] =
            Value::from(r#""id", "rank", "due", "title""#);
        value["tables"][0]["statements"]["qualifiedColumns"] =
            Value::from(r#"note."id", note."rank", note."due", note."title""#);
        value["tables"][0]["statements"]["page"] = Value::from("SELECT %s FROM note%s%s LIMIT %d");
        value["tables"][0]["statements"]["pageAfterKey"] = Value::from("note.id %s %s");
        value["tables"][0]["statements"]["pageAfter"] = Value::from(
            "(%s, note.id) %s ((SELECT %s FROM note AS page_key WHERE page_key.id = %s), %s)",
        );
        value["tables"][0]["statements"]["pageAfterNulls"] = Value::from(
            "WITH _pk AS (SELECT %s AS _v FROM note AS page_key WHERE page_key.id = %s%s) \
             SELECT %s FROM (\
             SELECT * FROM (SELECT %s, %s AS _page_sort, note.id AS _page_key FROM note WHERE %s IS NOT NULL AND (SELECT _v IS NOT NULL FROM _pk) AND (%s, note.id) %s ((SELECT _v FROM _pk), %s)%s%s LIMIT %d) AS _v \
             UNION ALL \
             SELECT * FROM (SELECT %s, %s AS _page_sort, note.id AS _page_key FROM note WHERE %s IS NULL AND (SELECT _v IS NOT NULL FROM _pk)%s%s LIMIT %d) AS _n1 \
             UNION ALL \
             SELECT * FROM (SELECT %s, %s AS _page_sort, note.id AS _page_key FROM note WHERE %s IS NULL AND (SELECT _v IS NULL FROM _pk) AND %s%s%s LIMIT %d) AS _n2 \
             ORDER BY _page_sort %s NULLS LAST, _page_key %s LIMIT %d) AS note",
        );
        value["tables"][0]["statements"]["pageOrder"] = Value::from(" ORDER BY %s %s");
        value["tables"][0]["statements"]["pageOrderNulls"] =
            Value::from(" ORDER BY %s %s NULLS LAST");
        value["tables"][0]["statements"]["pageTiebreak"] = Value::from(", note.id %s");
        value["tables"][0]["statements"]["pageKeyExists"] =
            Value::from("SELECT EXISTS (SELECT 1 FROM note WHERE note.id = ?1)");
        let definition = Definition::parse(&value.to_string()).unwrap();

        let connection = Connection::open_in_memory().unwrap();
        connection
            .execute_batch(
                "CREATE TABLE note (id TEXT PRIMARY KEY, rank INTEGER NOT NULL, due TEXT, title TEXT NOT NULL); \
                 INSERT INTO note (id, rank, due, title) VALUES \
                 ('t1', 2, '2026-05-02', 'Beta'), \
                 ('t2', 2, '2026-05-01', 'Alpha'), \
                 ('t3', 2, NULL, 'Gamma'), \
                 ('t4', 2, NULL, 'Delta'), \
                 ('t5', 1, '2026-05-03', 'Epsilon'), \
                 ('t6', 1, NULL, 'Zeta');",
            )
            .unwrap();

        let orm = Repositories::new(&connection, &definition).unwrap();
        let repo = orm.table("Note").unwrap();

        let walk = |sorts: Vec<super::super::OrderBy>, limit: u32| -> Vec<Vec<String>> {
            let mut pages = Vec::new();
            let mut after = None;
            while pages.len() < 10 {
                let page = repo
                    .find_page(
                        None,
                        &PageOptions {
                            sorts: sorts.clone(),
                            after,
                            limit: Some(limit),
                            ..Default::default()
                        },
                    )
                    .unwrap();
                pages.push(
                    page.rows
                        .iter()
                        .map(|r| r["title"].as_str().unwrap().to_owned())
                        .collect(),
                );
                match page.next {
                    Some(next) => after = Some(next),
                    None => break,
                }
            }
            pages
        };

        let pages = walk(
            vec![
                super::super::OrderBy {
                    field: "rank".to_owned(),
                    desc: true,
                },
                super::super::OrderBy {
                    field: "due".to_owned(),
                    desc: false,
                },
                super::super::OrderBy {
                    field: "title".to_owned(),
                    desc: true,
                },
            ],
            2,
        );
        assert_eq!(
            pages,
            vec![
                vec!["Alpha", "Beta"],
                vec!["Gamma", "Delta"],
                vec!["Epsilon", "Zeta"],
            ]
        );
        // Single-column nullable sort uses the UNION ALL keyset (ASC & DESC, nulls last)
        // and rejects missing cursors.
        assert_eq!(
            walk(
                vec![super::super::OrderBy {
                    field: "due".to_owned(),
                    desc: false,
                }],
                1,
            ),
            vec![
                vec!["Alpha"],
                vec!["Beta"],
                vec!["Epsilon"],
                vec!["Gamma"],
                vec!["Delta"],
                vec!["Zeta"],
            ]
        );
        assert_eq!(
            walk(
                vec![super::super::OrderBy {
                    field: "due".to_owned(),
                    desc: true,
                }],
                1,
            ),
            vec![
                vec!["Epsilon"],
                vec!["Beta"],
                vec!["Alpha"],
                vec!["Zeta"],
                vec!["Delta"],
                vec!["Gamma"],
            ]
        );
        let missing_null_err = repo
            .find_page(
                None,
                &PageOptions {
                    sort: Some("due".to_owned()),
                    after: Some(Value::String("missing".to_owned())),
                    limit: Some(2),
                    ..Default::default()
                },
            )
            .unwrap_err();
        assert!(matches!(missing_null_err, super::super::Error::PageKey(_)));

        let single_pages = walk(
            vec![
                super::super::OrderBy {
                    field: "due".to_owned(),
                    desc: true,
                },
                super::super::OrderBy {
                    field: "title".to_owned(),
                    desc: false,
                },
            ],
            1,
        );
        assert_eq!(
            single_pages,
            vec![
                vec!["Epsilon"],
                vec!["Beta"],
                vec!["Alpha"],
                vec!["Delta"],
                vec!["Gamma"],
                vec!["Zeta"],
            ]
        );

        // Missing cursor row returns Error::PageKey under multi-field sort.
        let missing = repo
            .find_page(
                None,
                &PageOptions {
                    sorts: vec![
                        super::super::OrderBy {
                            field: "rank".to_owned(),
                            desc: true,
                        },
                        super::super::OrderBy {
                            field: "title".to_owned(),
                            desc: false,
                        },
                    ],
                    after: Some(Value::from("missing")),
                    limit: Some(2),
                    ..Default::default()
                },
            )
            .unwrap_err();
        assert!(matches!(missing, Error::PageKey(_)), "{missing:?}");

        // Duplicate field is refused as Error::Invalid.
        let dup = repo
            .find_page(
                None,
                &PageOptions {
                    sorts: vec![
                        super::super::OrderBy {
                            field: "rank".to_owned(),
                            desc: true,
                        },
                        super::super::OrderBy {
                            field: "rank".to_owned(),
                            desc: false,
                        },
                    ],
                    limit: Some(2),
                    ..Default::default()
                },
            )
            .unwrap_err();
        assert!(matches!(dup, Error::Invalid(_)), "{dup:?}");
    }

    fn fts5_search_fixture() -> (Connection, Definition) {
        let mut value: Value = serde_json::from_str(NOTE).unwrap();
        value["tables"][0]["search"] = Value::from("note.search_text");
        value["tables"][0]["columns"] = serde_json::json!([
            {"name": "id", "column": "id", "field": "id", "qualified": "note.id", "key": true, "required": true},
            {"name": "title", "column": "title", "field": "title", "qualified": "note.title", "required": true},
            {"name": "tag", "column": "tag", "field": "tag", "qualified": "note.tag", "required": true}
        ]);
        value["tables"][0]["statements"]["columns"] = Value::from(r#""id", "title", "tag""#);
        value["tables"][0]["statements"]["qualifiedColumns"] =
            Value::from(r#""note"."id", "note"."title", "note"."tag""#);
        value["tables"][0]["statements"]["getOne"] =
            Value::from(r#"SELECT "id", "title", "tag" FROM note WHERE id = ?1"#);
        value["tables"][0]["statements"]["returning"] =
            Value::from(r#" RETURNING "id", "title", "tag""#);
        value["tables"][0]["statements"]["deleteMany"] = Value::from("DELETE FROM note%s");
        value["tables"].as_array_mut().unwrap().push(serde_json::json!({
            "name": "NoteView",
            "table": "note_view",
            "key": "id",
            "search": "note.search_text",
            "searchProbe": "note_view.id IN (SELECT note.id FROM note%s)",
            "columns": [
                {"name": "id", "column": "id", "field": "id", "qualified": "note_view.id", "key": true, "required": true},
                {"name": "title", "column": "title", "field": "title", "qualified": "note_view.title", "required": true},
                {"name": "tag", "column": "tag", "field": "tag", "qualified": "note_view.tag", "required": true}
            ],
            "statements": {
                "columns": "\"id\", \"title\", \"tag\"",
                "qualifiedColumns": "\"note_view\".\"id\", \"note_view\".\"title\", \"note_view\".\"tag\"",
                "findMany": "SELECT %s FROM note_view%s%s%s",
                "count": "SELECT COUNT(*) FROM note_view%s"
            }
        }));
        value["tables"].as_array_mut().unwrap().push(serde_json::json!({
            "name": "CollapsedView",
            "table": "note_view",
            "key": "id",
            "search": "_search.search_text",
            "searchProbe": "note_view.id IN (SELECT _search._key FROM (SELECT base.id AS _key, COALESCE(base.search_text, '') AS search_text FROM note AS base) AS _search%s)",
            "columns": [
                {"name": "id", "column": "id", "field": "id", "qualified": "note_view.id", "key": true, "required": true},
                {"name": "title", "column": "title", "field": "title", "qualified": "note_view.title", "required": true},
                {"name": "tag", "column": "tag", "field": "tag", "qualified": "note_view.tag", "required": true}
            ],
            "statements": {
                "columns": "\"id\", \"title\", \"tag\"",
                "qualifiedColumns": "\"note_view\".\"id\", \"note_view\".\"title\", \"note_view\".\"tag\"",
                "findMany": "SELECT %s FROM note_view%s%s%s",
                "count": "SELECT COUNT(*) FROM note_view%s"
            }
        }));
        let definition = Definition::parse(&value.to_string()).unwrap();

        let connection = Connection::open_in_memory().unwrap();
        connection
            .execute_batch(
                "CREATE TABLE \"note\" (\
                    \"id\" TEXT PRIMARY KEY, \
                    \"title\" TEXT NOT NULL, \
                    \"tag\" TEXT NOT NULL, \
                    \"search_text\" TEXT GENERATED ALWAYS AS (COALESCE(\"title\", '')) VIRTUAL\
                 ); \
                 CREATE VIRTUAL TABLE \"note_search_fts\" USING fts5(search_text, content='note', content_rowid='rowid', tokenize='trigram'); \
                 CREATE TRIGGER \"note_search_fts_insert\" AFTER INSERT ON \"note\" FOR EACH ROW BEGIN \
                    INSERT INTO \"note_search_fts\" (rowid, search_text) VALUES (NEW.rowid, NEW.\"search_text\"); \
                 END; \
                 CREATE TRIGGER \"note_search_fts_update\" AFTER UPDATE ON \"note\" FOR EACH ROW \
                 WHEN OLD.\"search_text\" IS NOT NEW.\"search_text\" OR OLD.rowid IS NOT NEW.rowid BEGIN \
                    INSERT INTO \"note_search_fts\" (\"note_search_fts\", rowid, search_text) VALUES ('delete', OLD.rowid, OLD.\"search_text\"); \
                    INSERT INTO \"note_search_fts\" (rowid, search_text) VALUES (NEW.rowid, NEW.\"search_text\"); \
                 END; \
                 CREATE TRIGGER \"note_search_fts_delete\" AFTER DELETE ON \"note\" FOR EACH ROW BEGIN \
                    INSERT INTO \"note_search_fts\" (\"note_search_fts\", rowid, search_text) VALUES ('delete', OLD.rowid, OLD.\"search_text\"); \
                 END; \
                 CREATE VIEW \"note_view\" AS SELECT \"id\", \"title\", \"tag\" FROM \"note\";",
            )
            .unwrap();
        (connection, definition)
    }

    fn assert_fts5_query_plan(connection: &Connection) {
        let base_sql = r#"SELECT "note"."id" FROM note WHERE note.search_text LIKE ?1 ESCAPE '\'"#;
        let (rewritten, r_args) =
            rewrite_search_fts(connection, base_sql, vec![SqlValue::Text("%anvil%".into())]);
        assert!(rewritten.contains("note_search_fts"), "{rewritten}");
        assert!(rewritten.contains("MATCH ?1"), "{rewritten}");
        let mut plan_stmt = connection
            .prepare(&format!("EXPLAIN QUERY PLAN {rewritten}"))
            .unwrap();
        let plan_lines: Vec<String> = plan_stmt
            .query_map(params_from_iter(r_args), |row| row.get::<_, String>(3))
            .unwrap()
            .map(Result::unwrap)
            .collect();
        let plan_text = plan_lines.join("\n");
        assert!(
            plan_text.contains("note_search_fts VIRTUAL TABLE INDEX"),
            "expected FTS5 index in EXPLAIN QUERY PLAN:\n{plan_text}"
        );
        assert!(
            plan_text.contains("SEARCH note USING INTEGER PRIMARY KEY"),
            "expected rowid lookup in EXPLAIN QUERY PLAN:\n{plan_text}"
        );

        let (short_sql, _) =
            rewrite_search_fts(connection, base_sql, vec![SqlValue::Text("%go%".into())]);
        assert_eq!(short_sql.as_ref(), base_sql);
    }

    #[test]
    fn search_text_uses_fts5_trigram_with_short_term_fallback_and_trigger_sync() {
        let (connection, definition) = fts5_search_fixture();
        let orm = Repositories::new(&connection, &definition).unwrap();
        let notes = orm.table("Note").unwrap();
        let seed = [
            ("n1", "Red Anvil", "tool"),
            ("n2", "Blue Hammer", "tool"),
            (
                "n3",
                r#"50%_off\ "quote" AND OR -dash foo*bar a:b"#,
                "promo",
            ),
            ("n4", "500 off axb go", "misc"),
            (
                "n5",
                "\u{1f528}\u{1f528}\u{1f528} \u{1f44d}\u{1f3fd} \u{8d64}\u{3044}\u{5e8a}",
                "uni",
            ),
        ];
        for (id, title, tag) in seed {
            let mut input = Values::new();
            input.insert("id".to_owned(), Value::from(id));
            input.insert("title".to_owned(), Value::from(title));
            input.insert("tag".to_owned(), Value::from(tag));
            notes.create_one(&input).unwrap();
        }

        assert_fts5_query_plan(&connection);

        let ids = |q: &str| -> Vec<String> {
            let filter = serde_json::json!({"searchText": q});
            let found = notes
                .find_many(filter.as_object(), &FindOptions::default())
                .unwrap();
            assert_eq!(found.total, Some(found.rows.len() as u64));
            let mut out: Vec<String> = found
                .rows
                .into_iter()
                .map(|r| r["id"].as_str().unwrap().to_owned())
                .collect();
            out.sort();
            out
        };

        let cases: &[(&str, &[&str])] = &[
            ("anvil", &["n1"]),
            ("ANVIL red", &["n1"]),
            ("go", &["n4"]),
            ("a", &["n1", "n2", "n3", "n4"]),
            ("OR", &["n3"]),
            ("AND", &["n3"]),
            ("50%", &["n3"]),
            ("a_b", &[]),
            (r"50%_off\", &["n3"]),
            ("\"quote\"", &["n3"]),
            ("-dash", &["n3"]),
            ("foo*bar", &["n3"]),
            ("a:b", &["n3"]),
            ("go 500", &["n4"]),
            ("\u{1f528}\u{1f528}", &["n5"]),
            ("\u{1f528}\u{1f528}\u{1f528}", &["n5"]),
            ("\u{1f44d}\u{1f3fd}", &["n5"]),
            ("\u{8d64}\u{3044}\u{5e8a}", &["n5"]),
        ];
        for (query, want) in cases {
            let expected: Vec<String> = want.iter().map(|s| (*s).to_owned()).collect();
            assert_eq!(ids(query), expected, "query={query:?}");
        }

        // Projection searchProbe works with FTS5 on source table and collapsed _search LIKE.
        let note_view = orm.table("NoteView").unwrap();
        let collapsed_view = orm.table("CollapsedView").unwrap();
        let f_anvil = serde_json::json!({"searchText": "anvil"});
        let f_go = serde_json::json!({"searchText": "go"});
        assert_eq!(
            note_view
                .find_many(f_anvil.as_object(), &FindOptions::default())
                .unwrap()
                .rows
                .len(),
            1
        );
        assert_eq!(
            note_view
                .find_many(f_go.as_object(), &FindOptions::default())
                .unwrap()
                .rows
                .len(),
            1
        );
        assert_eq!(
            collapsed_view
                .find_many(f_anvil.as_object(), &FindOptions::default())
                .unwrap()
                .rows
                .len(),
            1
        );

        // Trigger sync on update (search field & non-search field) and delete + integrity-check.
        let mut upd = Values::new();
        upd.insert("title".to_owned(), Value::from("Green Wrench"));
        notes
            .update_one(&Value::from("n1"), &upd, &WriteOptions::default())
            .unwrap();
        assert!(ids("anvil").is_empty());
        assert_eq!(ids("wrench"), vec!["n1"]);

        let mut tag_upd = Values::new();
        tag_upd.insert("tag".to_owned(), Value::from("updated"));
        notes
            .update_one(&Value::from("n1"), &tag_upd, &WriteOptions::default())
            .unwrap();
        assert_eq!(ids("wrench"), vec!["n1"]);

        notes
            .delete_one(&Value::from("n2"), &WriteOptions::default())
            .unwrap();
        assert!(ids("hammer").is_empty());

        connection
            .execute_batch(
                r#"INSERT INTO "note_search_fts" ("note_search_fts") VALUES ('integrity-check');"#,
            )
            .unwrap();
    }

    #[test]
    fn bytea_column_round_trips_base64_through_sqlite_blob() {
        let connection = Connection::open_in_memory().unwrap();
        connection
            .execute_batch("CREATE TABLE blob_item (id TEXT PRIMARY KEY, payload BLOB);")
            .unwrap();
        let def: Definition = serde_json::from_str(
            r#"{
            "dialect": "sqlite",
            "clauses": {
                "eq": "%s = ?%d", "ne": "%s IS NOT ?%d", "gt": "%s > ?%d", "gte": "%s >= ?%d",
                "lt": "%s < ?%d", "lte": "%s <= ?%d", "ilike": "%s LIKE ?%d ESCAPE '\\'",
                "in": "%s IN (%s)", "noneOf": "(%s IS NULL OR %s NOT IN (%s))",
                "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
                "search": "%s LIKE ?%d ESCAPE '\\'", "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
                "set": "%s = ?%d", "setNull": "%s = NULL", "pageKey": "%s = ?%d",
                "placeholder": "?%d", "default": "DEFAULT", "where": " WHERE ", "and": " AND ",
                "or": " OR ", "group": "(%s)", "orderBy": " ORDER BY ", "orderTerm": "%s %s",
                "limit": " LIMIT %d", "offset": " OFFSET %d",
                "setExcluded": "%s = excluded.%s", "excluded": "excluded.%s",
                "changed": "(%s) IS NOT (%s)", "never": "0", "null": "NULL", "notIn": "%s NOT IN (%s)"
            },
            "defaultLimit": 100,
            "manyLimit": 100,
            "tables": [
                {
                    "name": "BlobItem",
                    "table": "blob_item",
                    "key": "id",
                    "columns": [
                        {"name": "id", "column": "\"id\"", "field": "id", "qualified": "blob_item.id", "key": true, "required": true},
                        {"name": "payload", "column": "\"payload\"", "field": "payload", "qualified": "blob_item.payload", "binary": true}
                    ],
                    "statements": {
                        "columns": "\"id\", \"payload\"",
                        "qualifiedColumns": "blob_item.id, blob_item.payload",
                        "selectColumn": "%s",
                        "getOne": "SELECT \"id\", \"payload\" FROM blob_item WHERE \"id\" = ?1",
                        "getOneFields": "SELECT %s FROM blob_item WHERE \"id\" = ?1",
                        "getMany": "SELECT \"id\", \"payload\" FROM blob_item WHERE \"id\" IN (%s)",
                        "live": "", "liveWhere": "", "liveCondition": "",
                        "findOne": "SELECT %s FROM blob_item%s%s LIMIT 1",
                        "findMany": "SELECT %s FROM blob_item%s%s%s",
                        "count": "SELECT COUNT(*) FROM blob_item%s",
                        "page": "SELECT %s FROM blob_item%s ORDER BY %s LIMIT %d",
                        "pageAfterKey": "blob_item.id > ?%d",
                        "pageAfter": "blob_item.id > ?%d",
                        "pageAfterNulls": "blob_item.id > ?%d",
                        "pageOrder": "blob_item.id ASC",
                        "pageOrderNulls": "blob_item.id ASC",
                        "pageTiebreak": "blob_item.id ASC",
                        "pageKeyExists": "SELECT 1 FROM blob_item WHERE \"id\" = ?1",
                        "insert": "INSERT INTO blob_item (%s) VALUES (%s) RETURNING \"id\", \"payload\"",
                        "insertMany": "INSERT INTO blob_item (%s) VALUES %s RETURNING \"id\", \"payload\"",
                        "update": "UPDATE blob_item SET %s WHERE \"id\" = ?%d",
                        "returning": " RETURNING \"id\", \"payload\"",
                        "updateMany": "UPDATE blob_item SET %s%s",
                        "updatedAt": "", "updatedBy": "",
                        "upsert": "INSERT INTO blob_item (%s) VALUES %s ON CONFLICT %s DO UPDATE SET %s%s RETURNING \"id\", \"payload\"",
                        "softDelete": "", "softDeleteMany": "",
                        "delete": "DELETE FROM blob_item WHERE \"id\" = ?1",
                        "deleteMany": "DELETE FROM blob_item%s"
                    },
                    "uniqueKeys": {"id": {"conflict": "(\"id\")", "keep": "\"id\" = blob_item.\"id\""}}
                }
            ]
        }"#,
        )
        .unwrap();
        let orm = Repositories::new(&connection, &def).unwrap();
        let repo = orm.table("BlobItem").unwrap();
        let b64 = "AAH+/0I=";
        let mut input = Values::new();
        input.insert("id".to_owned(), Value::from("b1"));
        input.insert("payload".to_owned(), Value::from(b64));
        let created = repo.create_one(&input).unwrap();
        assert_eq!(created.get("payload").and_then(Value::as_str), Some(b64));
        let kind: String = connection
            .query_row(
                "SELECT typeof(payload) FROM blob_item WHERE id = 'b1'",
                [],
                |r| r.get(0),
            )
            .unwrap();
        assert_eq!(kind, "blob");
        let got = repo.get_one(&Value::from("b1")).unwrap();
        assert_eq!(got.get("payload").and_then(Value::as_str), Some(b64));
    }
}
