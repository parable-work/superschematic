//! One set of signatures for the PostgreSQL, SQLite and store facades.
//! This module has no connection state. Each expansion uses the concrete
//! repository's runner and keeps its driver's sync or async contract.

// The store routes reads and writes to different SQLite connections.
// Direct methods are only on the concrete repositories. An optional
// [method] names the runner method when it differs from the public name.
macro_rules! repository_method {
    (store direct $($rest:tt)*) => {};
    (store $mode:ident [$($decl:tt)*] $name:ident [$runner:ident] ($($arg:ident: $ty:ty),*) -> $ret:ty) => {
        $($decl)* async fn $name(&self, $($arg: $ty),*) -> $ret {
            on_table!(self, repository_method!(@write $mode), |r| r.$name($($arg),*))
        }
    };
    (@write read) => {false};
    (@write write) => {true};
    (postgres $mode:ident [$($decl:tt)*] $name:ident [$runner:ident] ($($arg:ident: $ty:ty),*) -> $ret:ty) => {
        $($decl)* async fn $name(&self, $($arg: $ty),*) -> $ret {
            self.runner().$runner($($arg),*).await
        }
    };
    (sqlite $mode:ident [$($decl:tt)*] $name:ident [$runner:ident] ($($arg:ident: $ty:ty),*) -> $ret:ty) => {
        $($decl)* fn $name(&self, $($arg: $ty),*) -> $ret {
            finish(self.runner().$runner($($arg),*))
        }
    };
    ($driver:ident $mode:ident $decl:tt $name:ident [] $args:tt -> $ret:ty) => {
        repository_method!($driver $mode $decl $name [$name] $args -> $ret);
    };
}

macro_rules! define_repository {
    ($driver:ident; $(
        $(#[$attr:meta])*
        $mode:ident $vis:vis fn $name:ident $([$runner:ident])? ($($arg:ident: $ty:ty),* $(,)?) -> $ret:ty;
    )*) => {
        $(
            repository_method!($driver $mode [$(#[$attr])* $vis] $name [$($runner)?] ($($arg: $ty),*) -> $ret);
        )*
    };
}

macro_rules! repository_methods {
    ($driver:ident) => {
        define_repository! {
            $driver;

            /// The live row whose key is `key`; [`Error::NotFound`] when there is
            /// none.
            read pub fn get_one(key: &Value) -> Result<Values, Error>;

            direct pub(super) fn find_one_excluding(
                filter: Option<&Values>,
                options: &FindOptions,
                excluded: &str,
                lock: bool,
            ) -> Result<Option<Values>, Error>;

            read pub(crate) fn find_many_excluding(
                filter: Option<&Values>,
                options: &FindOptions,
                excluded: &str,
            ) -> Result<Found<Values>, Error>;

            /// The first row `filter` finds, in the options' order, or none.
            read pub fn find_one(
                filter: Option<&Values>,
                options: &FindOptions,
            ) -> Result<Option<Values>, Error>;

            /// The rows `filter` finds, in the options' order, a limit of them at
            /// a time, and how many it finds in all, unless the options skip the
            /// count.
            read pub fn find_many(
                filter: Option<&Values>,
                options: &FindOptions,
            ) -> Result<Found<Values>, Error>;

            /// A page of the rows `filter` finds, in the sort's order, after the
            /// key of the page before (D60, amended).
            read pub fn find_page(
                filter: Option<&Values>,
                options: &PageOptions,
            ) -> Result<RowPage<Values>, Error>;

            /// How many live rows `filter` finds, read with no row's value, so no
            /// encrypted field is opened (D156).
            read pub fn count[count_of](filter: Option<&Values>) -> Result<u64, Error>;

            /// Reads the live target rows of a one-to-many or `@manyToMany` relation
            /// for each key in `keys`, grouped by canonical owner key text (D107).
            direct pub fn read_many(
                relation: &str,
                keys: &[Value],
            ) -> Result<std::collections::BTreeMap<String, Vec<Values>>, Error>;

            /// Inserts a row; a member left unset takes its column's default, or
            /// the schema's.
            write pub fn create_one(input: &Values) -> Result<Values, Error>;

            /// Inserts a row as `create_one` does, with each use's create
            /// parameters, by its member (#729): the behaviors' core checks them
            /// and each use's initializer runs in the create's command.
            direct pub fn create_one_with(input: &Values, options: &CreateOptions) -> Result<Values, Error>;

            /// Inserts the rows in one statement, DEFAULT for each column a row
            /// leaves unset that another sets.
            direct pub fn create_many(inputs: &[Values]) -> Result<Vec<Values>, Error>;

            /// Sets the members `update` sets, null setting a column NULL, on the
            /// live row whose key is `key`; [`Error::NotFound`] when there is none,
            /// and [`Error::VersionConflict`] when the options fence the write on
            /// a version the row has moved from.
            write pub fn update_one(
                key: &Value,
                update: &Values,
                options: &WriteOptions,
            ) -> Result<Values, Error>;

            /// Sets the members `update` sets on the live rows `filter` finds, and
            /// answers how many. On a table that composes behaviors it reads the
            /// rows and runs the core's update of each, in the key's order, so each
            /// behavior's guards hold every row (D103); a refusal of any is the
            /// call's, and the caller's transaction rolls back the rows before it.
            write pub fn update_many(filter: Option<&Values>, update: &Values) -> Result<u64, Error>;

            /// Inserts `input`, or, when a row already holds its value of the
            /// unique key `on`, applies `update` to that row instead (D79, D89).
            /// On a soft-deletable table a deleted row that holds the key is left
            /// as it is, and the upsert is [`Error::NotFound`]. On a table that
            /// composes behaviors it reads whether a row holds the key, then runs
            /// the core's create of `input` or the core's update of that row
            /// (D103), and an update that sets no field writes nothing (D105).
            direct pub fn upsert_one(
                input: &Values,
                on: &[&str],
                update: &Values,
                options: UpsertOptions,
            ) -> Result<Upserted<Values>, Error>;

            /// Inserts each of `inputs`, or, when a row already holds its value of
            /// the unique key `on`, sets on that row each field `fields` names to
            /// the value the input would have inserted (D89), a statement a batch,
            /// and answers each input's row and what the upsert did with it, in
            /// order. More rows than a batch take a statement each, which the
            /// caller's transaction holds together. Two inputs of one batch that
            /// hold one key are refused before it runs, and a table that composes
            /// behaviors upserts a row at a time with [`Repository::upsert_one`].
            direct pub fn upsert_many(
                inputs: &[Values],
                on: &[&str],
                fields: &[&str],
                options: UpsertManyOptions,
            ) -> Result<Vec<Upserted<Values>>, Error>;

            /// Deletes the live row whose key is `key`, stamping it on a
            /// soft-deletable table; [`Error::NotFound`] when there is none.
            write pub fn delete_one(key: &Value, options: &WriteOptions) -> Result<(), Error>;

            /// Restores the deleted row whose key is `key`, setting `patch`'s
            /// members in the same statement, and answers it (#1042, #1360): held to
            /// what `delete_one` is, and the patch to what `update_one` holds it to.
            /// [`Error::NotFound`] when the key holds no deleted row, a live row's
            /// among them.
            write pub fn restore(
                key: &Value,
                patch: &Values,
                options: &WriteOptions,
            ) -> Result<Values, Error>;

            /// Removes the row whose key is `key`, deleted or not, whatever the
            /// table; [`Error::NotFound`] when there is none. On a table that
            /// composes behaviors a live row is removed by the core's delete, with
            /// its sub-table rows and its queues' messages (D103).
            write pub fn hard_delete_one(key: &Value) -> Result<(), Error>;

            /// Folds the row `from` into the row `into`, in a savepoint of the
            /// caller's transaction (D147): for each relation of the schema that
            /// references the table it deletes the rows a unique index of their
            /// table would refuse once repointed, stamping one deleted where the
            /// index holds live rows alone, repoints the rest, moves an Aliased
            /// field's aliases and names, and then deletes `from` as `delete_one`
            /// does. It answers the rows repointed and deleted by table.
            /// [`Error::NotFound`] when either is no live row, or opened for a
            /// caller (D156) one the caller may not write; [`Error::Merge`] when
            /// they are one row, when `into` references `from` through a relation
            /// of the table to itself, and opened for a caller when a row it would
            /// repoint or delete is one the caller may not write (`out_of_reach`);
            /// [`Error::NoUser`] when it stamps a row deleted and no user acts;
            /// [`Error::Invalid`] for a table that does not implement Mergeable,
            /// and for a client outside a transaction.
            direct pub fn merge_into(from: &Value, into: &Value) -> Result<super::MergeResult, Error>;

            /// Runs `operation` of the behavior under `member`, the use's field
            /// or the behavior's own member, on the live row whose key is `key`,
            /// through the behaviors' core (D103), in the caller's transaction: a
            /// Workflow's `transition` of `status`, say, with its parameters in
            /// their wire form. It answers the operation's result; the core's
            /// refusal is [`Error::Refused`], and a key no live row holds
            /// [`Error::NotFound`], as is, opened for a caller (D156), a row the
            /// caller may not write, or for an operation that writes nothing does
            /// not see.
            write pub fn operation(
                member: &str,
                operation: &str,
                key: &Value,
                params: &Value,
                options: &WriteOptions,
            ) -> Result<Value, Error>;

            /// Refuses, as [`Error::NotFound`], the row whose key is `key` when the
            /// caller the repositories keep to (D156) does not see it, or with
            /// `write` may not write it, as an update, a delete and a behavior's
            /// operation are refused before they run: the check of a caller that
            /// runs the behaviors' core itself, a Rust server's behavior route
            /// (D181). On a table whose `@audience` lists levels (#1324) `write` may
            /// be one ([`AudienceNeed`]), and a row the caller sees and may not
            /// write so is [`Error::AccessRefused`] with what it needs. Opened for no caller, and as the system, every row passes.
            direct pub fn reach[require_reach](
                key: &Value,
                write: impl Into<AudienceNeed>,
            ) -> Result<(), Error>;

            /// Refuses the rows an operation made beside its own (Tree's copy,
            /// #1360), whose keys `created` takes, unless the grants the caller calls
            /// through reach each (D156), as a create of one is refused:
            /// [`Self::operation`] asks it itself, and a caller that runs the
            /// behaviors' core, a Rust server's behavior route, asks it here before
            /// it commits.
            direct pub fn reach_created(created: &CreatedKeys) -> Result<(), Error>;

            /// Refuses `change`, members of the row whose key is `key` by name, when
            /// the row's audience asks more of an update of them than writing the
            /// row (#1324): a parent the caller may not write, or whom the row is
            /// shared with, which its owner changes. An update asks it itself; a
            /// caller that runs the behaviors' core on a proposal of Revisions, a
            /// Rust server's behavior route, asks it here.
            direct pub fn require_change(key: &Value, change: &Values) -> Result<(), Error>;

            /// Refuses a caller who may not change whom the row whose key is `key`
            /// is shared with, before a link or an invitation is made (#1360);
            /// `include_deleted` asks it of a row in the trash too.
            read pub(crate) fn require_share(key: &Value, include_deleted: bool) -> Result<(), Error>;

            /// What the caller may do with the live row whose key is `key` (#1400).
            read pub(crate) fn access(key: &Value) -> Result<crate::orm::RowAccess, Error>;

            /// Reads the live row whose key is `key` if the caller has what `need`
            /// asks of it, and refuses otherwise as a write of it does.
            read pub(crate) fn require_reach[require_tenant_reach](
                key: &Value,
                need: crate::orm::AudienceNeed,
            ) -> Result<(), Error>;

            /// Runs `operation` of the behavior under `member` on the table as a
            /// whole, a command without a row, through the behaviors' core (D104),
            /// in the caller's transaction: a Pool's `pick`, say. It answers the
            /// operation's result; the core's refusal is [`Error::Refused`].
            write pub fn table_operation(
                member: &str,
                operation: &str,
                params: &Value,
            ) -> Result<Value, Error>;

            /// Reads the row whose key is `key` through the behaviors' core as the
            /// repositories' caller (the core's read, #713), in the caller's
            /// transaction, and answers the fields of the use under `member` each
            /// reader reads its own of (Comments' `unread`). A key no live row
            /// holds is [`Error::NotFound`].
            direct pub fn view(member: &str, key: &Value) -> Result<Values, Error>;

            /// Runs a due deadline of a row of the table through the behaviors' core
            /// (D103, #622), in the caller's transaction, spending `claim` in the same
            /// unit when given.
            write pub fn run_deadline(
                deadline: &Value,
                claim: Option<DeadlineClaim>,
            ) -> Result<DeadlineRun, Error>;

            /// Holds `answer`, what the behaviors' core answered `operation` of the
            /// behavior under `member` on the table as a whole, to the caller the
            /// repositories keep to (D156), as [`Repository::table_operation`]
            /// holds its own: the row an answer names (Aliased's `resolve`, Pool's
            /// `pick`) is null for a caller who does not see it. The check of a
            /// caller that runs the core itself, a Rust server's behavior route
            /// (D181). Opened for no caller, and as the system, every row is seen.
            direct pub fn keep_answer(member: &str, operation: &str, answer: &mut Value) -> Result<(), Error>;

            /// Reseals under the current field key every envelope of the table's
            /// `Encrypted<T>` columns another key of the keyring sealed, `batch`
            /// rows at a time (the definition's default limit unless set), deleted
            /// rows among them, and answers how many rows it resealed (D85). Run it
            /// after a rotation puts a new key first, before the old one leaves the
            /// secret. A row a write changes between the read and the reseal keeps
            /// the write's envelope.
            direct pub fn reencrypt(batch: Option<u32>) -> Result<u64, Error>;
        }
    };
}

// The two typed facades make the same conversions on both sides of
// each call. SQLite completes synchronously on the borrowed connection.
macro_rules! typed_methods {
    ([$($async_kw:tt)*] [$($wait:tt)*]) => {
        fn filter(filter: Option<&Filter>) -> Result<Option<Values>, Error> {
            filter.map(values).transpose()
        }

        /// The live row whose key is `key`; [`Error::NotFound`] when there is
        /// none.
        pub $($async_kw)* fn get_one(&self, key: &Key) -> Result<Row, Error> {
            row(self.repository.get_one(&wire(key)?)$($wait)*?)
        }

        /// The first row `filter` finds, in the options' order, or none.
        pub $($async_kw)* fn find_one(
            &self,
            filter: Option<&Filter>,
            options: &FindOptions,
        ) -> Result<Option<Row>, Error> {
            let filter = Self::filter(filter)?;
            self.repository
                .find_one(filter.as_ref(), options)
                $($wait)*?
                .map(row)
                .transpose()
        }

        /// The rows `filter` finds, in the options' order, a limit of them at
        /// a time, and how many it finds in all, unless the options skip the
        /// count.
        pub $($async_kw)* fn find_many(
            &self,
            filter: Option<&Filter>,
            options: &FindOptions,
        ) -> Result<Found<Row>, Error> {
            let filter = Self::filter(filter)?;
            let found = self.repository.find_many(filter.as_ref(), options)$($wait)*?;
            Ok(Found {
                rows: found.rows.into_iter().map(row).collect::<Result<_, _>>()?,
                total: found.total,
            })
        }

        /// A page of the rows `filter` finds, in the sort's order, after the
        /// key of the page before (D60, amended).
        pub $($async_kw)* fn find_page(
            &self,
            filter: Option<&Filter>,
            options: &PageOptions,
        ) -> Result<RowPage<Row>, Error> {
            let filter = Self::filter(filter)?;
            let page = self.repository.find_page(filter.as_ref(), options)$($wait)*?;
            Ok(RowPage {
                rows: page.rows.into_iter().map(row).collect::<Result<_, _>>()?,
                next: page.next,
            })
        }

        /// Reads the live target rows of a one-to-many or `@manyToMany` relation
        /// for each key in `keys`, grouped by canonical owner key text (D107).
        pub $($async_kw)* fn read_many<Target: DeserializeOwned>(
            &self,
            relation: &str,
            keys: &[Key],
        ) -> Result<std::collections::BTreeMap<String, Vec<Target>>, Error> {
            let wire_keys: Vec<Value> = keys.iter().map(wire).collect::<Result<_, _>>()?;
            let grouped = self.repository.read_many(relation, &wire_keys)$($wait)*?;
            let mut out = std::collections::BTreeMap::new();
            for (k, rows) in grouped {
                out.insert(k, rows.into_iter().map(row).collect::<Result<Vec<_>, _>>()?);
            }
            Ok(out)
        }

        /// Reads the live target rows of a one-to-many or `@manyToMany` relation
        /// for a single owner `key` (D107).
        pub $($async_kw)* fn read_many_of<Target: DeserializeOwned>(
            &self,
            relation: &str,
            key: &Key,
        ) -> Result<Vec<Target>, Error> {
            let wire_key = wire(key)?;
            let grouped = self
                .repository
                .read_many(relation, std::slice::from_ref(&wire_key))
                $($wait)*?;
            let rows = grouped.into_values().next().unwrap_or_default();
            rows.into_iter().map(row).collect()
        }

        /// Inserts a row; a member left unset takes its column's default, or
        /// the schema's.
        pub $($async_kw)* fn create_one(&self, input: &Create) -> Result<Row, Error> {
            row(self.repository.create_one(&values(input)?)$($wait)*?)
        }

        /// Inserts a row as `create_one` does, with each use's create
        /// parameters, by its member (#729).
        pub $($async_kw)* fn create_one_with(
            &self,
            input: &Create,
            options: &CreateOptions,
        ) -> Result<Row, Error> {
            row(self
                .repository
                .create_one_with(&values(input)?, options)
                $($wait)*?)
        }

        /// Inserts the rows in one statement.
        pub $($async_kw)* fn create_many(&self, inputs: &[Create]) -> Result<Vec<Row>, Error> {
            let inputs = inputs.iter().map(values).collect::<Result<Vec<_>, _>>()?;
            self.repository
                .create_many(&inputs)
                $($wait)*?
                .into_iter()
                .map(row)
                .collect()
        }

        /// Sets the members `update` sets on the live row whose key is `key`.
        pub $($async_kw)* fn update_one(
            &self,
            key: &Key,
            update: &Update,
            options: &WriteOptions,
        ) -> Result<Row, Error> {
            row(self
                .repository
                .update_one(&wire(key)?, &values(update)?, options)
                $($wait)*?)
        }

        /// Sets the members `update` sets on the live rows `filter` finds, and
        /// answers how many.
        pub $($async_kw)* fn update_many(
            &self,
            filter: Option<&Filter>,
            update: &Update,
        ) -> Result<u64, Error> {
            let filter = Self::filter(filter)?;
            self.repository
                .update_many(filter.as_ref(), &values(update)?)
                $($wait)*
        }

        /// Inserts `input`, or, when a row already holds its value of the
        /// unique key `on`, applies `update` to that row instead.
        pub $($async_kw)* fn upsert_one(
            &self,
            input: &Create,
            on: &[&str],
            update: &Update,
            options: UpsertOptions,
        ) -> Result<Upserted<Row>, Error> {
            let upserted = self
                .repository
                .upsert_one(&values(input)?, on, &values(update)?, options)
                $($wait)*?;
            Ok(Upserted {
                row: row(upserted.row)?,
                status: upserted.status,
            })
        }

        /// Inserts each of `inputs`, or, when a row already holds its value of
        /// the unique key `on`, sets on that row each field `fields` names, by
        /// its member or its field, to the value the input would have inserted
        /// (D89); each input's row and what the upsert did with it, in order.
        pub $($async_kw)* fn upsert_many(
            &self,
            inputs: &[Create],
            on: &[&str],
            fields: &[&str],
            options: UpsertManyOptions,
        ) -> Result<Vec<Upserted<Row>>, Error> {
            let inputs = inputs.iter().map(values).collect::<Result<Vec<_>, _>>()?;
            self.repository
                .upsert_many(&inputs, on, fields, options)
                $($wait)*?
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
        pub $($async_kw)* fn delete_one(&self, key: &Key, options: &WriteOptions) -> Result<(), Error> {
            self.repository.delete_one(&wire(key)?, options)$($wait)*
        }

        /// Restores the deleted row whose key is `key`, setting `patch`'s
        /// members in the same statement, and answers it (#1042, #1360): held to
        /// what `delete_one` is, and the patch to what `update_one` holds it to.
        /// [`Error::NotFound`] when the key holds no deleted row, a live row's
        /// among them.
        pub $($async_kw)* fn restore(
            &self,
            key: &Key,
            patch: &Update,
            options: &WriteOptions,
        ) -> Result<Row, Error> {
            row(self
                .repository
                .restore(&wire(key)?, &values(patch)?, options)
                $($wait)*?)
        }

        /// Removes the row whose key is `key`, deleted or not.
        pub $($async_kw)* fn hard_delete_one(&self, key: &Key) -> Result<(), Error> {
            self.repository.hard_delete_one(&wire(key)?)$($wait)*
        }

        /// Folds the row `from` into the row `into` (D147), as the untyped
        /// repository's `merge_into` does.
        pub $($async_kw)* fn merge_into(&self, from: &Key, into: &Key) -> Result<super::MergeResult, Error> {
            self.repository.merge_into(&wire(from)?, &wire(into)?)$($wait)*
        }

        /// Runs `operation` of the behavior under `member` on the live row
        /// whose key is `key`, through the behaviors' core (D103), with
        /// `params`, and answers its result as `R`.
        pub $($async_kw)* fn operation<P, R>(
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
            let result = self
                .repository
                .operation(member, operation, &wire(key)?, &wire(params)?, options)
                $($wait)*?;
            serde_json::from_value(result)
                .map_err(|err| Error::Definition(format!("the result of {member}.{operation}: {err}")))
        }

        /// Runs `operation` of the behavior under `member` on the table as a
        /// whole, through the behaviors' core (D104), with `params`, and
        /// answers its result as `R`.
        pub $($async_kw)* fn table_operation<P, R>(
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
                .table_operation(member, operation, &wire(params)?)
                $($wait)*?;
            serde_json::from_value(result)
                .map_err(|err| Error::Definition(format!("the result of {member}.{operation}: {err}")))
        }

        /// Reads the live row whose key is `key` through the behaviors' core
        /// as the repositories' caller (#713), and answers the fields of the
        /// use under `member` each reader reads its own of.
        pub $($async_kw)* fn view(&self, member: &str, key: &Key) -> Result<Values, Error> {
            self.repository.view(member, &wire(key)?)$($wait)*
        }

        /// Runs a due deadline of a row of the table through the behaviors' core
        /// (D103, #622), in the caller's transaction, spending `claim` in the same
        /// unit when given.
        pub $($async_kw)* fn run_deadline<D: Serialize + ?Sized>(
            &self,
            deadline: &D,
            claim: Option<DeadlineClaim>,
        ) -> Result<DeadlineRun, Error> {
            self.repository.run_deadline(&wire(deadline)?, claim)$($wait)*
        }

        /// Reseals under the current field key every envelope another key
        /// sealed, `batch` rows at a time, deleted rows among them, and answers
        /// how many rows it resealed (D85).
        pub $($async_kw)* fn reencrypt(&self, batch: Option<u32>) -> Result<u64, Error> {
            self.repository.reencrypt(batch)$($wait)*
        }
    };
}

// All three facades modify the same session fields. Only locating the
// session, and the concrete rules object, depend on the connection.
macro_rules! session_builders {
    ($lifetime:lifetime) => {
        /// The repositories acting as `user`, whose id a create, an update and
        /// a delete stamp (D87); `None` acts as no one.
        #[must_use]
        pub fn acting(mut self, user: Option<String>) -> Self {
            self.session_mut().user = user;
            self
        }

        /// The repositories acting as the database's system actor (D87),
        /// which reads every row (D156) and enables `app.tenant_bypass` (#923).
        #[must_use]
        pub fn as_system(mut self) -> Self {
            let actor = self.definition().system_actor_id().to_owned();
            let session = self.session_mut();
            session.user = Some(actor);
            session.access = None;
            session.system_bypass = true;
            self
        }

        /// The repositories acting as the system actor in `tenant`'s rows alone
        /// (#923), as what runs for a request reads. With no tenant they refuse
        /// a tenant's table ([`Error::NoTenant`]), where
        /// [`Self::as_system`] bypasses row-level security, which would
        /// answer one tenant's rows to another.
        #[must_use]
        pub(crate) fn system_in(self, tenant: Option<&TenantContext>) -> Self {
            let mut system = self.as_system();
            system.session_mut().system_bypass = false;
            system.session_mut().tenant = tenant.cloned();
            system
        }

        /// Scopes the repositories to `tenant` for `@tenantScoped` tables and
        /// Postgres `SET LOCAL app.tenant_id` (#923).
        #[must_use]
        pub fn with_tenant(mut self, tenant: TenantContext) -> Self {
            self.session_mut().tenant = Some(tenant);
            self
        }

        /// The repositories keeping every read and write to what `caller` sees
        /// (D156): an `@audience` table's rows whose audience holds it, and for
        /// a party or an agent run the rows its grants reach. A table
        /// operation's repositories keep to the route's caller; a hand-written
        /// implementation opens its own with `AccessCaller::of(ctx.principal)`.
        #[must_use]
        pub fn with_access(mut self, caller: AccessCaller) -> Self {
            self.session_mut().access = Some(caller);
            self
        }

        /// The repositories with the keys of the database's `Encrypted<T>`
        /// fields (D85).
        #[must_use]
        pub fn with_keys(mut self, keys: &$lifetime dyn FieldKeys) -> Self {
            self.session_mut().keys = Some(keys);
            self
        }

        /// The repositories running each behavior's command as `caller`, whose
        /// permissions the core's guards read (D103); the acting user, holding
        /// none, unless set.
        #[must_use]
        pub fn with_caller(mut self, caller: Caller) -> Self {
            self.session_mut().caller = Some(caller);
            self
        }
    };
}

macro_rules! repository_settings {
    ($rules:ty) => {
        session_builders!('a);

        pub(super) fn session_mut(&mut self) -> &mut Session<'a> {
            &mut self.session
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

        /// The repositories with what runs the behaviors of the tables that
        /// compose them (D103).
        #[must_use]
        pub fn with_rules(mut self, rules: &'a $rules) -> Self {
            self.rules = Some(rules);
            self
        }

        /// The definition of the database the repositories serve.
        pub fn definition(&self) -> &'a Definition {
            self.definition
        }

        /// The session the repositories act in.
        pub fn session(&self) -> &Session<'a> {
            &self.session
        }
    };
}

macro_rules! table_settings {
    ($rules:ty) => {
        /// Returns a clone of these tables scoped to `tenant` (#923).
        #[must_use]
        pub fn in_tenant(&self, tenant: TenantContext) -> Self {
            let mut cloned = self.clone();
            cloned.tenant = Some(tenant);
            cloned
        }

        /// The tenant the tables are scoped to ([`Tables::in_tenant`]), if any.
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
        pub fn with_rules(mut self, rules: Arc<$rules>) -> Self {
            self.rules = Some(rules);
            self
        }

        /// The keys of the database's `Encrypted<T>` fields, when given.
        pub fn keys(&self) -> Option<&Arc<dyn FieldKeys>> {
            self.keys.as_ref()
        }

        /// What runs the behaviors of the tables that compose them, when
        /// given: what a write across tables of its own (a reply's action,
        /// D191) opens its repositories with.
        pub fn rules(&self) -> Option<&Arc<$rules>> {
            self.rules.as_ref()
        }

        /// The definition of the database's tables.
        pub fn definition(&self) -> Result<&'static Definition, Error> {
            (self.definition)()
        }
    };
}
