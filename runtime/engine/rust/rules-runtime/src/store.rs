//! The runtime store (D117): the handler's reads and writes of its rows,
//! sub-table rows, shared rows, deadlines, events and changes, each mapped
//! onto the type's own table and the tables the loader adds beside it, as
//! the layout document the compiler wrote at the last publish names them.
//!
//! Each request holds the database's one writer from its start, so no row
//! moves under it: a write is not fenced on the version it read, since a
//! table's own foreign keys may have written the row first in the same unit
//! (a delete's `CASCADE`, a `SET NULL`), and the handler's own cascade then
//! finds it written. A table with a version column has it moved on by one
//! at each update, as its trigger would.
//!
//! A list's page, a unique key's holders and the rows a delete reaches are
//! queries of their own ([`crate::query`]), which the handler asks for by
//! `Reading::Queries`. A soft-deletable table (one with `deletedAt`, the
//! layout's `live`) serves its live rows alone, as the compiled adapter
//! does: a delete stamps the row's `deletedAt` with the database's clock
//! and moves its version, keeping its sub-table rows, and reaches no row
//! through a foreign key, which an update does not fire. A restore clears the
//! stamp and a purge removes the row for good (#1360); only these two and the
//! reads that ask for deleted rows reach one.

use std::collections::{BTreeMap, BTreeSet};
use std::sync::Arc;

use serde_json::{Map, Value};
use superschematic_http_runtime::bucket::Bucket;
use superschematic_rules::{
    Code, Condition, Refusal, RowChange, RowImage, SharedRow, SharedRowChange, SubRow,
    SubRowChange, WriteKind,
};
use superschematic_rules_adapter::{SharedTable, SubTable};
use superschematic_rules_handler::document::{Field, Kind};
use superschematic_rules_handler::values::uuid_of;
use superschematic_rules_handler::{
    Armed, Declarations, DueDeadline, HeldSubRow, QueuedChange, QueuedEvent, Store, StoreAnswer,
    StoreRead, StoreWrite, StoredRow, Unit, Version, WalkedRow,
};

use crate::conn::Conn;
use crate::db::{
    delete_rows, insert_row, json_param, placeholder, quote, select_live, select_rows, timestamp,
    update_live, update_rows, Db,
};
use crate::orm::Asking;
use crate::query;
use crate::record::{self, Record, Served, Types, RECORD_TABLE};
use crate::values::{
    core_from_column, core_to_column, internal, key_column, key_of, own_from_column, own_to_column,
    Dialect,
};

/// Why a unit stopped: a fence that did not hold, or a refusal.
enum Stop {
    Moved,
    Refused(Refusal),
}

impl From<Refusal> for Stop {
    fn from(refusal: Refusal) -> Self {
        Stop::Refused(refusal)
    }
}

/// The runtime store over a database connection: its own, or a host's
/// transaction ([`crate::HostTransaction`]), which a request inside one
/// reads and writes through.
pub struct RuntimeStore<C = Conn> {
    pub(crate) db: C,
    pub(crate) core: Arc<superschematic_rules::Core>,
    pub(crate) declarations: Arc<Declarations>,
    pub(crate) namespace: String,
    /// The types of the model the database was last read at.
    types: Arc<Types>,
    /// The change queue's messages the last read of it numbered: each
    /// number's queue table and message id.
    queued: BTreeMap<i64, (String, Value)>,
    next_seq: i64,
    /// The time the unit being applied stamps its deletes with, once one has
    /// asked: one time for every row a command deletes (#1360).
    stamp: Option<Value>,
    rests: Rests,
    /// The record whose searchable tables were read for rows with no index
    /// row, by when it was written, and those of them that hold none left.
    pub(crate) indexed: (String, BTreeSet<String>),
    /// The bucket the host keeps its rows' files in, if it passed one.
    pub(crate) bucket: Option<Arc<dyn Bucket>>,
    /// Whether the record's table is known to exist: a server role that
    /// may not create it reads no record until the runner writes one.
    recorded: bool,
    /// Whether the host has an evaluator, and so serves a type whose
    /// Formulas gives a source (#1314).
    pub(crate) evaluates: bool,
    /// Shared Cranelift JIT cache pre-warmed whenever published schemas are
    /// loaded or refreshed from the database.
    #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
    jit: Option<Arc<superschematic_rules_handler::JitCache>>,
}

/// Where the change commands of the messages this store has begun left off
/// (#1315), by the queue's table and the message: a change that concerns
/// more rows than one command judges keeps its message until the last
/// command, and goes on from here. A process that stops forgets it, and the
/// message then runs from its start, which writes nothing twice.
#[derive(Default)]
struct Rests {
    left: BTreeMap<(String, String), Value>,
    /// What the open transaction leaves, kept once it commits.
    open: Option<Value>,
    kept: Option<((String, String), Value)>,
}

impl Rests {
    fn message(table: &str, id: &Value) -> (String, String) {
        (table.to_owned(), id.to_string())
    }

    fn commit(&mut self) {
        if let Some((message, resume)) = self.kept.take() {
            self.left.insert(message, resume);
        }
        self.open = None;
    }

    fn rollback(&mut self) {
        self.kept = None;
        self.open = None;
    }
}

/// The record's table, as a runtime store and the runners create it
/// (`superschematic-migrate apply --record`).
pub(crate) fn record_table(dialect: Dialect) -> String {
    match dialect {
        Dialect::Sqlite => format!(
            "CREATE TABLE IF NOT EXISTS {RECORD_TABLE} (
               service TEXT PRIMARY KEY, model_hash TEXT NOT NULL, documents TEXT NOT NULL,
               layout TEXT NOT NULL, versions TEXT NOT NULL,
               published_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')))"
        ),
        Dialect::Postgres => format!(
            "CREATE TABLE IF NOT EXISTS {RECORD_TABLE} (
               service TEXT PRIMARY KEY, model_hash TEXT NOT NULL, documents TEXT NOT NULL,
               layout TEXT NOT NULL, versions TEXT NOT NULL,
               published_at TIMESTAMPTZ NOT NULL DEFAULT now())"
        ),
    }
}

/// The record's row and the runner's state of its service, as a request's
/// transaction reads them.
struct State {
    service: String,
    recorded: String,
    /// The record's versions, as its column holds them.
    versions: String,
    /// When the record was written, as its column holds it.
    published: String,
    model_hash: Option<String>,
    plan_hash: Option<String>,
}

impl<C: Db> RuntimeStore<C> {
    pub(crate) fn new(
        mut db: C,
        core: Arc<superschematic_rules::Core>,
        declarations: Arc<Declarations>,
    ) -> Result<Self, Refusal> {
        // A server whose role may not create tables (D46's grants) leaves
        // the table to the runner that writes its first record.
        let mut recorded = db.has_table(RECORD_TABLE)?;
        if !recorded {
            recorded = db.batch(&record_table(db.dialect())).is_ok();
        }
        Ok(RuntimeStore {
            db,
            core,
            declarations,
            namespace: superschematic_rules_handler::access::DEFAULT_NAMESPACE.to_owned(),
            types: Arc::new(Types::default()),
            queued: BTreeMap::new(),
            next_seq: 0,
            stamp: None,
            rests: Rests::default(),
            indexed: (String::new(), BTreeSet::new()),
            bucket: None,
            recorded,
            evaluates: false,
            #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
            jit: None,
        })
    }

    // What serving a recorded type does with a formula's source.
    fn sources(&self) -> record::Sources<'static> {
        if self.evaluates {
            record::Sources::Published
        } else {
            record::Sources::Refused
        }
    }

    /// Whether the record's table exists, once it does.
    fn has_record_table(&mut self) -> Result<bool, Refusal> {
        if !self.recorded {
            self.recorded = self.db.has_table(RECORD_TABLE)?;
        }
        Ok(self.recorded)
    }

    pub(crate) fn dialect(&self) -> Dialect {
        self.db.dialect()
    }

    pub(crate) fn live_types(&self) -> Vec<String> {
        let types = self.types.types.iter();
        types
            .filter(|(_, served)| served.borrowed.is_none())
            .map(|(name, _)| name.clone())
            .collect()
    }

    /// The record of the database's last publish, read in the caller's
    /// transaction; `None` before its first.
    pub(crate) fn read_record(&mut self) -> Result<Option<Record>, Refusal> {
        if !self.has_record_table()? {
            return Ok(None);
        }
        let rows = self.db.query(
            &format!(
                "SELECT service, model_hash, documents, layout, versions FROM {RECORD_TABLE} ORDER BY service"
            ),
            &[],
        )?;
        if rows.len() > 1 {
            return Err(internal(format!(
                "the database records {} services in {RECORD_TABLE}; a runtime database holds one",
                rows.len()
            )));
        }
        let Some(row) = rows.into_iter().next() else {
            return Ok(None);
        };
        let text = |name: &str| -> Result<String, Refusal> {
            row.get(name)
                .and_then(Value::as_str)
                .map(str::to_owned)
                .ok_or_else(|| internal(format!("{RECORD_TABLE}.{name} holds no text")))
        };
        let parse = |name: &str| -> Result<Value, Refusal> {
            serde_json::from_str(&text(name)?)
                .map_err(|error| internal(format!("{RECORD_TABLE}.{name} holds no JSON: {error}")))
        };
        let documents = match parse("documents")? {
            Value::Array(documents) => documents,
            _ => return Err(internal(format!("{RECORD_TABLE}.documents is no list"))),
        };
        Ok(Some(Record {
            service: text("service")?,
            model_hash: text("model_hash")?,
            documents,
            layout: serde_json::from_value(parse("layout")?).map_err(|error| {
                internal(format!("{RECORD_TABLE}.layout is no layout: {error}"))
            })?,
            versions: serde_json::from_value(parse("versions")?)
                .map_err(|error| internal(format!("{RECORD_TABLE}.versions is no map: {error}")))?,
        }))
    }

    /// Whether a publish a job applies has landed: the runner's state is at
    /// the record's model with no plan in progress, and the database holds
    /// the record. A table the runner has not made yet, or not given this
    /// server's role the reads of, is a publish still to land.
    pub(crate) fn published(&mut self, record: &Record) -> Result<bool, Refusal> {
        let read: Result<bool, Refusal> = (|| {
            if !self.db.has_table("superschematic_schema_state")? {
                return Ok(false);
            }
            let rows = self.db.query(
                &format!(
                    "SELECT model_hash, plan_hash FROM superschematic_schema_state WHERE service = {}",
                    placeholder(self.dialect(), 1)
                ),
                &[Value::String(record.service.clone())],
            )?;
            let at = rows.first().is_some_and(|row| {
                row.get("model_hash").and_then(Value::as_str) == Some(record.model_hash.as_str())
                    && row
                        .get("plan_hash")
                        .and_then(Value::as_str)
                        .is_none_or(str::is_empty)
            });
            if !at {
                return Ok(false);
            }
            Ok(self
                .read_record()?
                .is_some_and(|recorded| recorded.same(record)))
        })();
        match read {
            Err(refusal) if refusal.class == crate::conn::PRIVILEGE_CLASS => Ok(false),
            other => other,
        }
    }

    /// Attaches a shared Cranelift JIT cache and immediately pre-warms any
    /// live models already recorded in the database.
    #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
    pub(crate) fn attach_jit(&mut self, cache: Arc<superschematic_rules_handler::JitCache>) {
        self.jit = Some(cache);
        let _ = self.follow();
        self.warm_jit();
    }

    /// Pre-compiles every live model currently served into the attached JIT cache.
    #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
    pub(crate) fn warm_jit(&self) {
        if let Some(jit) = &self.jit {
            for model in self.types.models.values() {
                let _ = jit.compile_model(model);
            }
        }
    }

    /// The record's service, its model, and the runner's state of it.
    fn state(&mut self) -> Result<Option<State>, Refusal> {
        if !self.has_record_table()? {
            return Ok(None);
        }
        let rows = self.db.query(
            &format!("SELECT service, model_hash, versions, published_at FROM {RECORD_TABLE} ORDER BY service"),
            &[],
        )?;
        let Some(row) = rows.into_iter().next() else {
            return Ok(None);
        };
        let text = |row: &Map<String, Value>, name: &str| {
            row.get(name).and_then(Value::as_str).map(str::to_owned)
        };
        let service = text(&row, "service").unwrap_or_default();
        let recorded = text(&row, "model_hash").unwrap_or_default();
        let versions = text(&row, "versions").unwrap_or_default();
        let published = text(&row, "published_at").unwrap_or_default();
        let mut state = State {
            service,
            recorded,
            versions,
            published,
            model_hash: None,
            plan_hash: None,
        };
        if self.db.has_table("superschematic_schema_state")? {
            let rows = self.db.query(
                &format!(
                    "SELECT model_hash, plan_hash FROM superschematic_schema_state WHERE service = {}",
                    placeholder(self.dialect(), 1)
                ),
                &[Value::String(state.service.clone())],
            )?;
            if let Some(row) = rows.into_iter().next() {
                state.model_hash = text(&row, "model_hash");
                state.plan_hash = text(&row, "plan_hash").filter(|hash| !hash.is_empty());
            }
        }
        Ok(Some(state))
    }

    /// Reads the types again when the model the database is at has moved
    /// since they were read: what makes every request follow a publish,
    /// whoever made it, with no restart. A plan in progress, or a model the
    /// record does not hold, serves no request.
    fn follow(&mut self) -> Result<(), Refusal> {
        let Some(state) = self.state()? else {
            if !self.types.model_hash.is_empty() || !self.types.types.is_empty() {
                self.types = Arc::new(Types::default());
            }
            return Ok(());
        };
        if let Some(plan) = &state.plan_hash {
            return Err(Refusal::new(
                Code::Busy,
                format!(
                    "{} is being migrated: plan {plan} is in progress, and a request waits until a publish finishes it",
                    state.service
                ),
            ));
        }
        let at = state.model_hash.clone().unwrap_or_default();
        if at != state.recorded {
            return Err(Refusal::new(
                Code::Busy,
                format!(
                    "{} is at model {at}, and its runtime record holds the layout of model {}: a publish is recording its layout, or the database was migrated outside runtime mode; publish its schemas again",
                    state.service, state.recorded
                ),
            ));
        }
        // A publish that changes only what a behavior is configured with
        // moves no model (#1320): the record's versions say it happened. One
        // that records another layout of the same types, as a publish by a
        // newer compiler does, says so by when it was written.
        let versions = serde_json::from_str::<BTreeMap<String, i64>>(&state.versions).ok();
        if self.types.model_hash == at
            && !at.is_empty()
            && versions.is_none_or(|versions| versions == self.types.versions)
            && state.published == self.types.published
            && self.beside_stands()?
        {
            return Ok(());
        }
        let record = self
            .read_record()?
            .ok_or_else(|| internal("the runtime record went while it was read"))?;
        let beside = self.beside(record.layout.borrowed.as_ref())?;
        let mut types = record::serve(
            &record,
            &self.core,
            &self.declarations,
            self.sources(),
            beside,
        )?;
        types.published = state.published;
        self.types = Arc::new(types);
        #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
        self.warm_jit();
        Ok(())
    }

    /// The types the store serves, as it last read them.
    pub(crate) fn types(&self) -> Arc<Types> {
        Arc::clone(&self.types)
    }

    /// Answers one read over the types of a draft, whose tables are the ones
    /// the database holds (#1320), in place of the ones the store serves.
    pub(crate) fn read_as(
        &mut self,
        types: &Arc<Types>,
        read: &StoreRead,
    ) -> Result<StoreAnswer, Refusal> {
        let served = std::mem::replace(&mut self.types, Arc::clone(types));
        let answer = self.read(read);
        self.types = served;
        answer
    }

    /// Refreshes the cached types from the database's published record when
    /// the recorded model has moved since last read.
    pub(crate) fn refresh(&mut self) -> Result<(), Refusal> {
        self.follow()
    }

    /// Records a publish whose plan has no step, with no runner (#1320):
    /// the documents, the layout and the versions replace the record's in
    /// one transaction of the serving connection, where the record is at
    /// the publish's model. `false` when the database is not there to take
    /// it this way, and the runner applies the plan as it does any other:
    /// a plan is in progress, the runner's state or the record is at
    /// another model, or this server's role may not write the record.
    ///
    /// `checked` is the record the publish was checked against. A host
    /// whose runner is a job holds no lock from there to here, so the
    /// transaction reads it again, and refuses the publish where another
    /// landed between them (`conflict`, class `PlanBaselineError`, as a
    /// plan from a model the database has left is): its versions and what
    /// it says is stale are of a record that is gone.
    pub(crate) fn record_alone(
        &mut self,
        record: &Record,
        checked: &Record,
    ) -> Result<bool, Refusal> {
        self.db.begin()?;
        match self.replace_record(record, checked) {
            Ok(true) => {
                self.db.commit()?;
                Ok(true)
            }
            Ok(false) => {
                self.db.rollback()?;
                Ok(false)
            }
            Err(refusal) => {
                let _ = self.db.rollback();
                if refusal.class == crate::conn::PRIVILEGE_CLASS {
                    Ok(false)
                } else {
                    Err(refusal)
                }
            }
        }
    }

    /// Replaces the record in the caller's transaction, as
    /// [`Self::record_alone`] says.
    fn replace_record(&mut self, record: &Record, checked: &Record) -> Result<bool, Refusal> {
        let Some(state) = self.state()? else {
            return Ok(false);
        };
        if state.plan_hash.is_some()
            || state.recorded != record.model_hash
            || state.model_hash.as_deref() != Some(record.model_hash.as_str())
        {
            return Ok(false);
        }
        if !self.read_record()?.is_some_and(|held| held.same(checked)) {
            return Err(Refusal {
                class: "PlanBaselineError".to_owned(),
                ..Refusal::new(
                    Code::Conflict,
                    format!(
                        "another publish of {} was recorded while this one was checked: publish again",
                        record.service
                    ),
                )
            });
        }
        let dialect = self.dialect();
        let now = match dialect {
            Dialect::Sqlite => "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')",
            Dialect::Postgres => "now()",
        };
        let sql = format!(
            "UPDATE {RECORD_TABLE} SET documents = {}, layout = {}, versions = {}, published_at = {now} WHERE service = {} AND model_hash = {}",
            placeholder(dialect, 1),
            placeholder(dialect, 2),
            placeholder(dialect, 3),
            placeholder(dialect, 4),
            placeholder(dialect, 5),
        );
        let params = [
            Value::String(json_text(&record.documents)?),
            Value::String(json_text(&record.layout)?),
            Value::String(json_text(&record.versions)?),
            Value::String(record.service.clone()),
            Value::String(record.model_hash.clone()),
        ];
        Ok(self.db.execute(&sql, &params)? == 1)
    }

    /// How many rows a recorded type's table holds, for a plan's account
    /// of the rows a config change makes stale.
    pub(crate) fn count_rows(&mut self, table: &str) -> Result<i64, Refusal> {
        let rows = self
            .db
            .query(&format!("SELECT COUNT(*) AS n FROM {}", quote(table)), &[])?;
        Ok(rows
            .first()
            .and_then(|row| row.get("n"))
            .and_then(|n| n.as_i64().or_else(|| n.as_str()?.parse().ok()))
            .unwrap_or_default())
    }

    /// Serves the types of a record from now, as a publish that recorded it
    /// does in its own process.
    pub(crate) fn serve_record(&mut self, record: &Record) -> Result<(), Refusal> {
        let beside = self.beside(record.layout.borrowed.as_ref())?;
        self.types = Arc::new(record::serve(
            record,
            &self.core,
            &self.declarations,
            self.sources(),
            beside,
        )?);
        #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
        self.warm_jit();
        Ok(())
    }

    // A row's id as its key column binds it.
    fn key(served: &Served, id: &str) -> Result<Value, Refusal> {
        key_column(&served.model.key.kind, id, &served.table.type_name)
    }

    fn stored_row(&self, served: &Served, row: &Map<String, Value>) -> Result<StoredRow, Refusal> {
        let dialect = self.dialect();
        let table = &served.table;
        let what = |column: &str| format!("{}.{column}", table.type_name);
        let key = row
            .get(&table.key.column)
            .ok_or_else(|| internal(format!("{} read no key column", table.table)))?;
        let id = key_of(&served.model.key.kind, key, &what(&table.key.column))?;
        let version = if table.version.is_empty() {
            1
        } else {
            row.get(&table.version).and_then(Value::as_i64).unwrap_or(1)
        };
        let mut data = Map::new();
        for (field, column) in &served.own {
            let held = row.get(&column.column).unwrap_or(&Value::Null);
            if let Some(value) = own_from_column(field, held, dialect, &what(&column.column))? {
                data.insert(field.name.clone(), value);
            }
        }
        let mut owned: BTreeMap<String, Map<String, Value>> = BTreeMap::new();
        for used in &table.uses {
            let mut values = Map::new();
            for field in &used.fields {
                let held = row.get(&field.column.column).unwrap_or(&Value::Null);
                if let Some(value) =
                    core_from_column(&field.column, held, dialect, &what(&field.column.column))?
                {
                    values.insert(field.name.clone(), value);
                }
            }
            if !values.is_empty() {
                owned.insert(used.id.clone(), values);
            }
        }
        Ok(StoredRow {
            id,
            version,
            data,
            owned,
        })
    }

    /// A soft-deletable table's `deletedAt` column, which a live row holds
    /// NULL in.
    fn live_column(served: &Served) -> Option<&str> {
        served.table.live.as_ref().map(|live| live.column.as_str())
    }

    /// A live row of a type by its id.
    pub(crate) fn row_of(
        &mut self,
        served: &Served,
        id: &str,
    ) -> Result<Option<StoredRow>, Refusal> {
        let key = Self::key(served, id)?;
        let rows = select_live(
            &mut self.db,
            &served.table.table,
            &[(&served.table.key.column, key)],
            Self::live_column(served),
        )?;
        rows.first()
            .map(|row| self.stored_row(served, row))
            .transpose()
    }

    /// A row a delete kept, by its id (#1360).
    fn kept(&mut self, served: &Served, id: &str) -> Result<Option<StoredRow>, Refusal> {
        let Some(live) = Self::live_column(served).map(str::to_owned) else {
            return Ok(None);
        };
        let key = Self::key(served, id)?;
        let rows = select_rows(
            &mut self.db,
            &served.table.table,
            &[(&served.table.key.column, key)],
        )?;
        rows.iter()
            .find(|row| row.get(&live).is_some_and(|at| !at.is_null()))
            .map(|row| self.stored_row(served, row))
            .transpose()
    }

    /// The rows a walk reaches, nearest first (#1360).
    fn walked(
        &mut self,
        served: &Served,
        walk: &query::Walk<'_>,
    ) -> Result<Vec<WalkedRow>, Refusal> {
        let Some((sql, params)) = query::walk(served, walk, self.dialect())? else {
            return Ok(Vec::new());
        };
        let rows = self.db.query(&sql, &params)?;
        rows.iter()
            .map(|row| {
                let depth = row
                    .get(query::WALK_DEPTH)
                    .and_then(Value::as_i64)
                    .and_then(|depth| u32::try_from(depth).ok())
                    .ok_or_else(|| {
                        internal(format!("a walk of {} read no distance", served.table.table))
                    })?;
                Ok(WalkedRow {
                    depth,
                    row: self.stored_row(served, row)?,
                })
            })
            .collect()
    }

    /// The time a unit's deletes are stamped with: the database's clock, read
    /// once, since SQLite's is each statement's own and a delete of many rows
    /// would stamp them apart.
    fn stamped(&mut self) -> Result<Value, Refusal> {
        if let Some(stamp) = &self.stamp {
            return Ok(stamp.clone());
        }
        let rows = self.db.query(
            match self.dialect() {
                Dialect::Sqlite => "SELECT strftime('%Y-%m-%dT%H:%M:%fZ', 'now') AS at",
                Dialect::Postgres => "SELECT to_json(now()) #>> '{}' AS at",
            },
            &[],
        )?;
        let stamp = rows
            .first()
            .and_then(|row| row.get("at"))
            .cloned()
            .ok_or_else(|| internal("the database read no time".to_owned()))?;
        self.stamp = Some(stamp.clone());
        Ok(stamp)
    }

    /// Whether the table holds a row of the id, live or not.
    fn holds(&mut self, served: &Served, id: &str) -> Result<bool, Refusal> {
        let key = Self::key(served, id)?;
        Ok(!select_rows(
            &mut self.db,
            &served.table.table,
            &[(&served.table.key.column, key)],
        )?
        .is_empty())
    }

    /// Every live row of a type, in id order by code point.
    fn rows(&mut self, served: &Served) -> Result<Vec<StoredRow>, Refusal> {
        let rows = select_live(
            &mut self.db,
            &served.table.table,
            &[],
            Self::live_column(served),
        )?;
        let mut out = rows
            .iter()
            .map(|row| self.stored_row(served, row))
            .collect::<Result<Vec<_>, _>>()?;
        out.sort_by(|a, b| a.id.cmp(&b.id));
        Ok(out)
    }

    /// The rows of one of the handler's queries ([`crate::query`]), as
    /// the table's columns read them; none for a query that holds none.
    fn queried(
        &mut self,
        served: &Served,
        query: Option<(String, Vec<Value>)>,
    ) -> Result<Vec<StoredRow>, Refusal> {
        let mut out = self.queried_in_order(served, query)?;
        // In id order, as every row of a type reads, so a delete reaches
        // its rows in the order development mode's does.
        out.sort_by(|a, b| a.id.cmp(&b.id));
        Ok(out)
    }

    /// The rows of a targeted query preserving SQL `ORDER BY` order, so
    /// cursor-paged queries (`Linked`, `Holding`, `Matching`) match the SQL
    /// cursor predicate on the next page.
    fn queried_in_order(
        &mut self,
        served: &Served,
        query: Option<(String, Vec<Value>)>,
    ) -> Result<Vec<StoredRow>, Refusal> {
        let Some((sql, params)) = query else {
            return Ok(Vec::new());
        };
        let rows = self.db.query(&sql, &params)?;
        rows.iter()
            .map(|row| self.stored_row(served, row))
            .collect()
    }

    /// The columns a whole row's write sets: each own field the model holds
    /// and each owned field the layout lays out, a field with no value
    /// NULL.
    fn row_columns(
        &self,
        served: &Served,
        data: &Map<String, Value>,
        owned: &BTreeMap<String, Map<String, Value>>,
        whole: bool,
    ) -> Result<Map<String, Value>, Refusal> {
        let dialect = self.dialect();
        let table = &served.table;
        let mut columns = Map::new();
        for (field, column) in &served.own {
            let value = data.get(&field.name).unwrap_or(&Value::Null);
            if value.is_null() && !whole {
                continue;
            }
            let what = format!("{}.{}", table.type_name, field.name);
            columns.insert(
                column.column.clone(),
                own_to_column(field, value, dialect, &what)?,
            );
        }
        for used in &table.uses {
            for field in &used.fields {
                let value = owned
                    .get(&used.id)
                    .and_then(|fields| fields.get(&field.name))
                    .unwrap_or(&Value::Null);
                if value.is_null() && !whole {
                    continue;
                }
                let what = format!("{}.{}", table.type_name, field.column.field);
                columns.insert(
                    field.column.column.clone(),
                    core_to_column(&field.column, value, dialect, &what)?,
                );
            }
        }
        // An owned field the layout gives no column is one the core
        // computes at a read (Lease's active), which no row holds.
        Ok(columns)
    }

    fn sub_table<'s>(
        served: &'s Served,
        use_id: &str,
        name: &str,
    ) -> Result<&'s SubTable, Refusal> {
        served
            .table
            .uses
            .iter()
            .find(|used| used.id == use_id)
            .and_then(|used| used.table(name))
            .ok_or_else(|| {
                internal(format!(
                    "{}'s use {use_id} has no sub-table {name} in its layout",
                    served.table.type_name
                ))
            })
    }

    fn shared_table<'s>(
        served: &'s Served,
        use_id: &str,
        name: &str,
    ) -> Result<&'s SharedTable, Refusal> {
        served
            .table
            .uses
            .iter()
            .find(|used| used.id == use_id)
            .and_then(|used| used.shared.iter().find(|shared| shared.name == name))
            .ok_or_else(|| {
                internal(format!(
                    "{}'s use {use_id} has no shared table {name} in its layout",
                    served.table.type_name
                ))
            })
    }

    fn sub_row(&self, sub: &SubTable, row: &Map<String, Value>) -> Result<SubRow, Refusal> {
        let dialect = self.dialect();
        let what = |column: &str| format!("{}.{column}", sub.table);
        let key = core_from_column(
            &sub.key.column,
            row.get(&sub.key.column.column).unwrap_or(&Value::Null),
            dialect,
            &what(&sub.key.column.column),
        )?
        .map(|key| match key {
            Value::String(text) => text,
            other => other.to_string(),
        })
        .unwrap_or_default();
        let mut values = Map::new();
        for field in &sub.fields {
            let held = row.get(&field.column.column).unwrap_or(&Value::Null);
            if let Some(value) =
                core_from_column(&field.column, held, dialect, &what(&field.column.column))?
            {
                values.insert(field.name.clone(), value);
            }
        }
        Ok(SubRow::new(key, values))
    }

    // sub_rows_page answers a read of a row's sub-table rows, a page of them
    // among them (#1360): in the key's order by code point, past a key, cut
    // at a limit, with no column it leaves out. Of a condition's tests it
    // selects by the ones it knows, a field with a value or none and the
    // key itself; one it does not leaves the limit out with it, since the
    // core tests the rows it is answered.
    fn sub_rows_page(
        &mut self,
        served: &Served,
        id: &str,
        (use_id, name): (&str, &str),
        condition: Option<&Condition>,
        read: &StoreRead,
    ) -> Result<Vec<SubRow>, Refusal> {
        let sub = Self::sub_table(served, use_id, name)?.clone();
        let dialect = self.dialect();
        let mut page = read.sub_rows_page();
        let key = quote(&sub.key.column.column);
        let ordered = match dialect {
            Dialect::Postgres => format!("{key} COLLATE \"C\""),
            Dialect::Sqlite => key.clone(),
        };
        let mut params = vec![Self::key(served, id)?];
        let mut text = format!(
            "SELECT {} FROM {} WHERE {} = {}",
            std::iter::once(&sub.key)
                .chain(&sub.fields)
                .filter(|field| !page.without.contains(&field.name))
                .map(|field| quote(&field.column.column))
                .collect::<Vec<_>>()
                .join(", "),
            quote(&sub.table),
            quote(&sub.row),
            placeholder(dialect, 1),
        );
        let mut whole = true;
        for (field, tests) in condition.iter().flat_map(|condition| &condition.0) {
            for (test, operand) in tests {
                let column = std::iter::once(&sub.key)
                    .chain(&sub.fields)
                    .find(|known| known.name == *field)
                    .map(|known| quote(&known.column.column));
                match (column, test.as_str(), operand) {
                    (Some(column), "isNull", Value::Bool(null)) => {
                        let not = if *null { "" } else { "NOT " };
                        text.push_str(&format!(" AND {column} IS {not}NULL"));
                    }
                    (Some(column), "eq", Value::String(_)) if sub.key.name == *field => {
                        params.push(operand.clone());
                        text.push_str(&format!(
                            " AND {column} = {}",
                            placeholder(dialect, params.len())
                        ));
                    }
                    _ => whole = false,
                }
            }
        }
        if let (StoreRead::SubRows { limit, .. }, true) = (read, whole) {
            page.limit = *limit;
        }
        let (past, order) = if page.descending {
            ("<", " DESC")
        } else {
            (">", "")
        };
        if let Some(after) = &page.after {
            params.push(Value::String(after.clone()));
            text.push_str(&format!(
                " AND {ordered} {past} {}",
                placeholder(dialect, params.len())
            ));
        }
        text.push_str(&format!(" ORDER BY {ordered}{order}"));
        if let Some(limit) = page.limit {
            text.push_str(&format!(" LIMIT {limit}"));
        }
        self.db
            .query(&text, &params)?
            .iter()
            .map(|row| self.sub_row(&sub, row))
            .collect()
    }

    // table_sub_rows is the rows of a use's sub-table on every row of the
    // type, in id and then key order.
    fn table_sub_rows(
        &mut self,
        served: &Served,
        use_id: &str,
        name: &str,
    ) -> Result<Vec<HeldSubRow>, Refusal> {
        let sub = Self::sub_table(served, use_id, name)?.clone();
        let rows = select_rows(&mut self.db, &sub.table, &[])?;
        let mut out = Vec::with_capacity(rows.len());
        for row in &rows {
            let held = row.get(&sub.row).unwrap_or(&Value::Null);
            let id = key_of(
                &served.model.key.kind,
                held,
                &format!("{}.{}", sub.table, sub.row),
            )?;
            out.push(HeldSubRow {
                id,
                row: self.sub_row(&sub, row)?,
            });
        }
        out.sort_by(|a, b| (&a.id, &a.row.key).cmp(&(&b.id, &b.row.key)));
        Ok(out)
    }

    fn shared_row(
        &mut self,
        served: &Served,
        use_id: &str,
        name: &str,
        key: &str,
    ) -> Result<Option<SharedRow>, Refusal> {
        let shared = Self::shared_table(served, use_id, name)?.clone();
        let rows = select_rows(
            &mut self.db,
            &shared.table,
            &[(&shared.key.column.column, Value::String(key.to_owned()))],
        )?;
        let Some(row) = rows.first() else {
            return Ok(None);
        };
        let dialect = self.dialect();
        let mut values = Map::new();
        for field in &shared.fields {
            let held = row.get(&field.column.column).unwrap_or(&Value::Null);
            let what = format!("{}.{}", shared.table, field.column.column);
            if let Some(value) = core_from_column(&field.column, held, dialect, &what)? {
                values.insert(field.name.clone(), value);
            }
        }
        let version = row
            .get(&shared.version)
            .and_then(Value::as_i64)
            .unwrap_or(1);
        Ok(Some(SharedRow::new(key, values, version)))
    }

    fn armed(
        &mut self,
        served: &Served,
        id: &str,
        use_id: &str,
        name: &str,
    ) -> Result<Option<Armed>, Refusal> {
        let Some(queue) = &served.table.deadlines else {
            return Ok(None);
        };
        let dialect = self.dialect();
        let p = |n| placeholder(dialect, n);
        let rows = self.db.query(
            &format!(
                "SELECT {at} AS at, {payload} AS payload FROM {table} WHERE {row} = {} AND {use_} = {} AND {name_} = {} AND state IN ('ready', 'claimed')",
                p(1),
                p(2),
                p(3),
                at = quote(&queue.at),
                payload = quote(&queue.payload),
                table = quote(&queue.table),
                row = quote(&queue.row_key),
                use_ = quote(&queue.use_id),
                name_ = quote(&queue.name),
            ),
            &[
                Self::key(served, id)?,
                Value::String(use_id.to_owned()),
                Value::String(name.to_owned()),
            ],
        )?;
        let Some(row) = rows.first() else {
            return Ok(None);
        };
        Ok(Some(Armed {
            at: row.get("at").and_then(Value::as_i64).unwrap_or_default(),
            payload: json_value(dialect, row.get("payload")),
        }))
    }

    fn live(&self, types: &Types) -> Vec<Version> {
        types
            .types
            .iter()
            .map(|(type_name, served)| Version {
                type_name: type_name.clone(),
                version: served.version,
                document: served.document.clone(),
                borrowed: served.borrowed.clone(),
                audience: served
                    .model
                    .audience
                    .as_ref()
                    .and_then(|audience| audience.moved()),
            })
            .collect()
    }

    // drop_row clears a row's deadlines and its sub-table rows.
    fn drop_row(&mut self, served: &Served, id: &str) -> Result<(), Refusal> {
        let key = Self::key(served, id)?;
        for used in &served.table.uses {
            for sub in &used.tables {
                delete_rows(&mut self.db, &sub.table, &[(&sub.row, key.clone())])?;
            }
        }
        if let Some(queue) = &served.table.deadlines {
            delete_rows(&mut self.db, &queue.table, &[(&queue.row_key, key)])?;
        }
        Ok(())
    }

    // hold_kept holds a write of a deleted row to the row being one at the
    // version its command read (#1360).
    fn hold_kept(&mut self, served: &Served, id: &str, expected: i64) -> Result<(), Stop> {
        match self.kept(served, id)? {
            Some(row) if row.version == expected => Ok(()),
            _ => Err(Stop::Moved),
        }
    }

    // owned_columns is the columns of the owned fields a write names, each
    // with its value, a null clearing it.
    fn owned_columns(
        served: &Served,
        owned: &BTreeMap<String, Map<String, Value>>,
        dialect: Dialect,
    ) -> Result<Map<String, Value>, Refusal> {
        let mut columns = Map::new();
        for (use_id, fields) in owned {
            for (name, value) in fields {
                let field = served
                    .table
                    .uses
                    .iter()
                    .find(|used| used.id == *use_id)
                    .and_then(|used| used.fields.iter().find(|field| field.name == *name))
                    .ok_or_else(|| {
                        internal(format!(
                            "{}'s use {use_id} has no owned field {name} in its layout",
                            served.table.type_name
                        ))
                    })?;
                let what = format!("{}.{}", served.table.type_name, field.column.field);
                columns.insert(
                    field.column.column.clone(),
                    core_to_column(&field.column, value, dialect, &what)?,
                );
            }
        }
        Ok(columns)
    }

    fn one(changed: u64) -> Result<(), Stop> {
        if changed == 1 {
            Ok(())
        } else {
            Err(Stop::Moved)
        }
    }

    #[allow(clippy::too_many_lines)]
    fn apply_one(&mut self, types: &Types, write: &StoreWrite) -> Result<(), Stop> {
        let dialect = self.dialect();
        match write {
            StoreWrite::PutDraft { type_name, .. } | StoreWrite::PutVersion { type_name, .. } => {
                return Err(Stop::Refused(Refusal::invalid_argument(format!(
                    "type {type_name}: runtime mode defines no type on its own; a publish takes the database's schema documents whole and migrates its tables (D117)"
                ))))
            }
            StoreWrite::Rewrite { type_name, .. } => {
                return Err(Stop::Refused(internal(format!(
                    "type {type_name}: runtime mode rewrites no row; a publish is a migration"
                ))))
            }
            StoreWrite::DropUse { type_name, .. } | StoreWrite::ClearUse { type_name, .. } => {
                return Err(Stop::Refused(internal(format!(
                    "type {type_name}: runtime mode drops no use's rows; a publish's plan drops its tables"
                ))))
            }
            StoreWrite::Insert {
                type_name,
                id,
                data,
                owned,
                by,
            } => {
                let served = types.get(type_name)?;
                // A soft-deleted row keeps its key.
                if self.holds(served, id)? {
                    return Err(Stop::Refused(Refusal::new(
                        Code::Conflict,
                        format!("{type_name} {id} already exists"),
                    )));
                }
                let mut columns = Map::new();
                columns.insert(served.table.key.column.clone(), Self::key(served, id)?);
                columns.extend(self.row_columns(served, data, owned, false)?);
                if let Some(actor) = by.as_deref() {
                    if let Some((field, col)) =
                        served.own.iter().find(|(f, _)| f.name == "createdBy")
                    {
                        if !columns.contains_key(&col.column) {
                            let what = format!("{}.createdBy", served.table.type_name);
                            if let Some(val) = stamp_actor(field, actor, dialect, &what)? {
                                columns.insert(col.column.clone(), val);
                            }
                        }
                    }
                }
                insert_row(&mut self.db, &served.table.table, &columns)?;
            }
            StoreWrite::Update {
                type_name,
                id,
                data,
                owned,
                ..
            } => {
                let served = types.get(type_name)?;
                let set = self.row_columns(served, data, owned, true)?;
                let bump = (!served.table.version.is_empty()).then_some(served.table.version.as_str());
                let changed = update_live(
                    &mut self.db,
                    &served.table.table,
                    &set,
                    bump,
                    &[(&served.table.key.column, Self::key(served, id)?)],
                    Self::live_column(served),
                )?;
                if changed != 1 && self.row_of(served, id)?.is_none() {
                    return Err(Stop::Moved);
                }
            }
            StoreWrite::Delete {
                type_name,
                id,
                by,
                owned,
                ..
            } => {
                let served = types.get(type_name)?;
                let key = Self::key(served, id)?;
                match Self::live_column(served) {
                    // A soft delete stamps the live row (and deletedBy when the
                    // table declares it) and keeps its sub-table rows, its
                    // state for a restore, as the compiled adapter's does; its
                    // deadlines go.
                    Some(live) => {
                        if let Some(queue) = &served.table.deadlines {
                            delete_rows(&mut self.db, &queue.table, &[(&queue.row_key, key.clone())])?;
                        }
                        // The stamp and what the delete's behaviors note on
                        // the row (#1360) are one write, so the table's
                        // change trigger hears one delete.
                        let mut set = Self::owned_columns(served, owned, dialect)?;
                        set.insert(live.to_owned(), self.stamped()?);
                        if let Some(actor) = by.as_deref() {
                            if let Some((field, col)) =
                                served.own.iter().find(|(f, _)| f.name == "deletedBy")
                            {
                                let what = format!("{}.deletedBy", served.table.type_name);
                                if let Some(value) = stamp_actor(field, actor, dialect, &what)? {
                                    set.insert(col.column.clone(), value);
                                }
                            }
                        }
                        let bump = (!served.table.version.is_empty())
                            .then_some(served.table.version.as_str());
                        update_live(
                            &mut self.db,
                            &served.table.table,
                            &set,
                            bump,
                            &[(&served.table.key.column, key)],
                            Some(live),
                        )?;
                    }
                    None => {
                        self.drop_row(served, id)?;
                        delete_rows(
                            &mut self.db,
                            &served.table.table,
                            &[(&served.table.key.column, key)],
                        )?;
                    }
                }
            }
            // A delete reaches no row twice, so the row is at the version the
            // command read unless another writer moved it: a restore and a
            // purge are held to it, and to the row being deleted (#1360).
            StoreWrite::Restore {
                type_name,
                id,
                expected,
                data,
                owned,
            } => {
                let served = types.get(type_name)?;
                self.hold_kept(served, id, *expected)?;
                let set = self.row_columns(served, data, owned, true)?;
                let bump = (!served.table.version.is_empty()).then_some(served.table.version.as_str());
                Self::one(update_rows(
                    &mut self.db,
                    &served.table.table,
                    &set,
                    bump,
                    &[(&served.table.key.column, Self::key(served, id)?)],
                )?)?;
            }
            StoreWrite::Purge {
                type_name,
                id,
                expected,
            } => {
                let served = types.get(type_name)?;
                self.hold_kept(served, id, *expected)?;
                self.drop_row(served, id)?;
                Self::one(delete_rows(
                    &mut self.db,
                    &served.table.table,
                    &[(&served.table.key.column, Self::key(served, id)?)],
                )?)?;
            }
            StoreWrite::Gone {
                type_name,
                id,
                keeps,
            } => {
                // Its deadlines go unless a live row of the id is there, and
                // its sub-table rows unless any row is, as the adapter's. The
                // deadlines that purge a row a delete kept stay (#1360).
                if let Ok(served) = types.get(type_name) {
                    if !self.holds(served, id)? {
                        self.drop_row(served, id)?;
                    } else if self.row_of(served, id)?.is_none() {
                        if let Some(queue) = &served.table.deadlines {
                            let mut params = vec![Self::key(served, id)?];
                            let mut clear = format!(
                                "DELETE FROM {} WHERE {} = {}",
                                quote(&queue.table),
                                quote(&queue.row_key),
                                placeholder(dialect, 1)
                            );
                            for kept in keeps {
                                params.push(Value::String(kept.use_id.clone()));
                                params.push(Value::String(kept.name.clone()));
                                clear.push_str(&format!(
                                    " AND NOT ({} = {} AND {} = {})",
                                    quote(&queue.use_id),
                                    placeholder(dialect, params.len() - 1),
                                    quote(&queue.name),
                                    placeholder(dialect, params.len())
                                ));
                            }
                            self.db.execute(&clear, &params)?;
                        }
                    }
                }
            }
            StoreWrite::SubRow {
                type_name,
                id,
                use_id,
                table,
                key,
                change,
                ..
            } => {
                let served = types.get(type_name)?;
                let sub = Self::sub_table(served, use_id, table)?.clone();
                let row_key = Self::key(served, id)?;
                let key_value = Value::String(key.clone());
                let at = [
                    (sub.row.as_str(), row_key.clone()),
                    (sub.key.column.column.as_str(), key_value.clone()),
                ];
                let values_of = |values: &Map<String, Value>, whole: bool| {
                    let mut columns = Map::new();
                    for (name, value) in values {
                        let Some(field) = sub.field(name) else {
                            if value.is_null() {
                                continue;
                            }
                            return Err(internal(format!(
                                "{}'s sub-table {} has no field {name} in its layout",
                                type_name, sub.name
                            )));
                        };
                        if value.is_null() && !whole {
                            continue;
                        }
                        let what = format!("{}.{}", sub.table, field.column.column);
                        columns.insert(
                            field.column.column.clone(),
                            core_to_column(&field.column, value, dialect, &what)?,
                        );
                    }
                    Ok::<_, Refusal>(columns)
                };
                match change {
                    SubRowChange::Insert { values } => {
                        if !select_rows(&mut self.db, &sub.table, &at)?.is_empty() {
                            return Err(Stop::Moved);
                        }
                        let mut columns = Map::new();
                        columns.insert(sub.row.clone(), row_key);
                        columns.insert(sub.key.column.column.clone(), key_value);
                        columns.extend(values_of(values, false)?);
                        insert_row(&mut self.db, &sub.table, &columns)?;
                    }
                    SubRowChange::Update { values } => {
                        let set = values_of(values, true)?;
                        if set.is_empty() {
                            if select_rows(&mut self.db, &sub.table, &at)?.is_empty() {
                                return Err(Stop::Moved);
                            }
                        } else {
                            Self::one(update_rows(&mut self.db, &sub.table, &set, None, &at)?)?;
                        }
                    }
                    SubRowChange::Delete => {
                        delete_rows(&mut self.db, &sub.table, &at)?;
                    }
                    other => {
                        return Err(Stop::Refused(internal(format!(
                            "the runtime store takes no sub-table change of this kind: {other:?}"
                        ))))
                    }
                }
            }
            StoreWrite::SharedRow {
                type_name,
                use_id,
                table,
                key,
                change,
            } => {
                let served = types.get(type_name)?;
                let shared = Self::shared_table(served, use_id, table)?.clone();
                let at = [(shared.key.column.column.as_str(), Value::String(key.clone()))];
                let values_of = |values: &Map<String, Value>, whole: bool| {
                    let mut columns = Map::new();
                    for (name, value) in values {
                        let Some(field) = shared.fields.iter().find(|field| field.name == *name)
                        else {
                            if value.is_null() {
                                continue;
                            }
                            return Err(internal(format!(
                                "{}'s shared table {} has no field {name} in its layout",
                                type_name, shared.name
                            )));
                        };
                        if value.is_null() && !whole {
                            continue;
                        }
                        let what = format!("{}.{}", shared.table, field.column.column);
                        columns.insert(
                            field.column.column.clone(),
                            core_to_column(&field.column, value, dialect, &what)?,
                        );
                    }
                    Ok::<_, Refusal>(columns)
                };
                match change {
                    SharedRowChange::Insert { values } => {
                        if !select_rows(&mut self.db, &shared.table, &at)?.is_empty() {
                            return Err(Stop::Moved);
                        }
                        let mut columns = Map::new();
                        columns.insert(shared.key.column.column.clone(), Value::String(key.clone()));
                        columns.extend(values_of(values, false)?);
                        columns.insert(shared.version.clone(), Value::from(1));
                        insert_row(&mut self.db, &shared.table, &columns)?;
                    }
                    SharedRowChange::Update {
                        expected_version,
                        values,
                    } => {
                        let set = values_of(values, true)?;
                        let mut held = at.to_vec();
                        held.push((shared.version.as_str(), Value::from(*expected_version)));
                        Self::one(update_rows(
                            &mut self.db,
                            &shared.table,
                            &set,
                            Some(&shared.version),
                            &held,
                        )?)?;
                    }
                    // A delete held to its version (D147): one a writer moved
                    // or deleted first deletes nothing, and the command runs
                    // again.
                    SharedRowChange::Delete { expected_version } => {
                        let mut held = at.to_vec();
                        held.push((shared.version.as_str(), Value::from(*expected_version)));
                        Self::one(delete_rows(&mut self.db, &shared.table, &held)?)?;
                    }
                    other => {
                        return Err(Stop::Refused(internal(format!(
                            "the runtime store takes no shared-table change of this kind: {other:?}"
                        ))))
                    }
                }
            }
            StoreWrite::Arm {
                type_name,
                id,
                use_id,
                name,
                at,
                payload,
            } => {
                let served = types.get(type_name)?;
                let queue = served.table.deadlines.clone().ok_or_else(|| {
                    internal(format!(
                        "{type_name}'s use {use_id} arms the deadline {name}, and its layout gives it no deadline queue"
                    ))
                })?;
                let key = Self::key(served, id)?;
                delete_rows(
                    &mut self.db,
                    &queue.table,
                    &[
                        (&queue.row_key, key.clone()),
                        (&queue.use_id, Value::String(use_id.clone())),
                        (&queue.name, Value::String(name.clone())),
                    ],
                )?;
                let payload = match payload {
                    Value::Null => Value::Null,
                    payload => Value::String(payload.to_string()),
                };
                let p = |n| placeholder(dialect, n);
                self.db.execute(
                    &format!(
                        "INSERT INTO {} ({}, {}, {}, {}, {}, \"due_at\") VALUES ({}, {}, {}, {}, {}, {})",
                        quote(&queue.table),
                        quote(&queue.row_key),
                        quote(&queue.use_id),
                        quote(&queue.name),
                        quote(&queue.at),
                        quote(&queue.payload),
                        p(1),
                        p(2),
                        p(3),
                        p(4),
                        json_param(dialect, 5),
                        timestamp(dialect, 6),
                    ),
                    &[
                        key,
                        Value::String(use_id.clone()),
                        Value::String(name.clone()),
                        Value::from(*at),
                        payload,
                        Value::from(*at),
                    ],
                )?;
            }
            StoreWrite::Clear {
                type_name,
                id,
                use_id,
                name,
            } => {
                let served = types.get(type_name)?;
                if let Some(queue) = served.table.deadlines.clone() {
                    delete_rows(
                        &mut self.db,
                        &queue.table,
                        &[
                            (&queue.row_key, Self::key(served, id)?),
                            (&queue.use_id, Value::String(use_id.clone())),
                            (&queue.name, Value::String(name.clone())),
                        ],
                    )?;
                }
            }
            StoreWrite::Spend {
                type_name,
                id,
                use_id,
                name,
                at,
            } => {
                let served = types.get(type_name)?;
                let Some(queue) = served.table.deadlines.clone() else {
                    return Err(Stop::Moved);
                };
                let p = |n| placeholder(dialect, n);
                Self::one(self.db.execute(
                    &format!(
                        "DELETE FROM {} WHERE {} = {} AND {} = {} AND {} = {} AND {} = {} AND state IN ('ready', 'claimed')",
                        quote(&queue.table),
                        quote(&queue.row_key),
                        p(1),
                        quote(&queue.use_id),
                        p(2),
                        quote(&queue.name),
                        p(3),
                        quote(&queue.at),
                        p(4)
                    ),
                    &[
                        Self::key(served, id)?,
                        Value::String(use_id.clone()),
                        Value::String(name.clone()),
                        Value::from(*at),
                    ],
                )?)?;
            }
            StoreWrite::Release {
                type_name,
                id,
                use_id,
                name,
                due,
            } => {
                let served = types.get(type_name)?;
                let Some(queue) = served.table.deadlines.clone() else {
                    return Err(Stop::Moved);
                };
                let p = |n| placeholder(dialect, n);
                Self::one(self.db.execute(
                    &format!(
                        "UPDATE {} SET \"due_at\" = {} WHERE {} = {} AND {} = {} AND {} = {} AND state IN ('ready', 'claimed')",
                        quote(&queue.table),
                        timestamp(dialect, 1),
                        quote(&queue.row_key),
                        p(2),
                        quote(&queue.use_id),
                        p(3),
                        quote(&queue.name),
                        p(4)
                    ),
                    &[
                        Value::from(*due),
                        Self::key(served, id)?,
                        Value::String(use_id.clone()),
                        Value::String(name.clone()),
                    ],
                )?)?;
            }
            StoreWrite::Event {
                type_name,
                id,
                use_id,
                kind,
                at,
                payload,
            } => {
                let served = types.get(type_name)?;
                let queue = served.table.events.clone().ok_or_else(|| {
                    internal(format!(
                        "{type_name}'s use {use_id} emits the event {kind}, and its layout gives it no event queue"
                    ))
                })?;
                let p = |n| placeholder(dialect, n);
                let payload = match payload {
                    Value::Null => Value::Null,
                    payload => Value::String(payload.to_string()),
                };
                self.db.execute(
                    &format!(
                        "INSERT INTO {} ({}, {}, {}, {}, {}) VALUES ({}, {}, {}, {}, {})",
                        quote(&queue.table),
                        quote(&queue.row_key),
                        quote(&queue.use_id),
                        quote(&queue.kind),
                        quote(&queue.at),
                        quote(&queue.payload),
                        p(1),
                        p(2),
                        p(3),
                        p(4),
                        json_param(dialect, 5)
                    ),
                    &[
                        Self::key(served, id)?,
                        Value::String(use_id.clone()),
                        Value::String(kind.clone()),
                        Value::from(*at),
                        payload,
                    ],
                )?;
            }
            StoreWrite::Change { change, .. } if change.resume.is_some() => {
                // The message stays in its queue: the Dequeue after it.
                self.rests.open.clone_from(&change.resume);
            }
            StoreWrite::Change { type_name, .. } => {
                // The table's change trigger, which the plan wrote, has
                // written the change to its queue with the write itself.
                let served = types.get(type_name)?;
                if served.table.changes.is_none() {
                    return Err(Stop::Refused(internal(format!(
                        "the behaviors hear {type_name}'s writes, and its layout gives it no change queue"
                    ))));
                }
            }
            StoreWrite::Dequeue { seq } if self.rests.open.is_some() => {
                let Some((table, id)) = self.queued.get(seq) else {
                    return Err(Stop::Moved);
                };
                self.rests.kept = self
                    .rests
                    .open
                    .take()
                    .map(|resume| (Rests::message(table, id), resume));
            }
            StoreWrite::Dequeue { seq } => {
                let Some((table, id)) = self.queued.remove(seq) else {
                    return Err(Stop::Moved);
                };
                Self::one(delete_rows(&mut self.db, &table, &[("id", id)])?)?;
            }
        }
        Ok(())
    }
}

/// Converts a caller subject into the column form of an audit actor field
/// (`createdBy` or `deletedBy`); `Ok(None)` when the field does not accept
/// the subject (e.g. a non-UUID subject for a UUID column).
fn stamp_actor(
    field: &Field,
    actor: &str,
    dialect: Dialect,
    what: &str,
) -> Result<Option<Value>, Refusal> {
    if actor.is_empty() || field.list || field.relation.is_some() {
        return Ok(None);
    }
    match field.kind {
        Kind::Text => {
            own_to_column(field, &Value::String(actor.to_owned()), dialect, what).map(Some)
        }
        Kind::Uuid if uuid_of(actor).is_some() => {
            own_to_column(field, &Value::String(actor.to_owned()), dialect, what).map(Some)
        }
        _ => Ok(None),
    }
}

/// A JSON column's value as the dialect read it: SQLite's text parsed, a
/// NULL null.
fn json_value(dialect: Dialect, value: Option<&Value>) -> Value {
    match (dialect, value) {
        (_, None | Some(Value::Null)) => Value::Null,
        (Dialect::Sqlite, Some(Value::String(text))) => {
            serde_json::from_str(text).unwrap_or_else(|_| Value::String(text.clone()))
        }
        (_, Some(value)) => value.clone(),
    }
}

/// A change queue's image of a row, by column, as the handler's own and
/// owned fields; `None` for none.
fn image_of(
    served: &Served,
    dialect: Dialect,
    value: Option<&Value>,
) -> Result<Option<RowImage>, Refusal> {
    let columns = match json_value(dialect, value) {
        Value::Null => return Ok(None),
        Value::Object(columns) => columns,
        other => {
            return Err(internal(format!(
                "{}'s change holds an image that is no object: {other}",
                served.table.type_name
            )))
        }
    };
    let mut image = RowImage::default();
    for (field, column) in &served.own {
        let held = columns.get(&column.column).unwrap_or(&Value::Null);
        let what = format!("{}.{}", served.table.type_name, field.name);
        if let Some(value) = own_from_column(field, held, dialect, &what)? {
            image.own.insert(field.name.clone(), value);
        }
    }
    for used in &served.table.uses {
        let mut values = Map::new();
        for field in &used.fields {
            let held = columns.get(&field.column.column).unwrap_or(&Value::Null);
            let what = format!("{}.{}", served.table.type_name, field.column.column);
            if let Some(value) = core_from_column(&field.column, held, dialect, &what)? {
                values.insert(field.name.clone(), value);
            }
        }
        if !values.is_empty() {
            image.owned.insert(used.id.clone(), values);
        }
    }
    Ok(Some(image))
}

/// A queue's time column, epoch milliseconds.
pub(crate) fn millis(value: Option<&Value>) -> i64 {
    value
        .and_then(superschematic_rules_handler::values::instant_of)
        .unwrap_or_default()
}

impl RuntimeStore {
    /// A store of the same database and types over a host's transaction on
    /// it (#1325). It is made for one request and dropped with it, so
    /// nothing a request inside a transaction leaves in memory is this
    /// store's when the host rolls back.
    pub(crate) fn over_host<C: Db>(&self, db: C) -> RuntimeStore<C> {
        RuntimeStore {
            db,
            core: Arc::clone(&self.core),
            declarations: Arc::clone(&self.declarations),
            namespace: self.namespace.clone(),
            types: Arc::clone(&self.types),
            queued: BTreeMap::new(),
            next_seq: 0,
            stamp: None,
            rests: Rests::default(),
            indexed: (String::new(), BTreeSet::new()),
            bucket: self.bucket.clone(),
            recorded: self.recorded,
            evaluates: self.evaluates,
            #[cfg(all(feature = "jit", not(target_arch = "wasm32")))]
            jit: self.jit.clone(),
        }
    }
}

impl<C: Db> RuntimeStore<C> {
    /// Whether a type it serves declares an audience (D156).
    pub(crate) fn holds_audiences(&self) -> bool {
        self.types
            .models
            .values()
            .any(|model| model.audience.is_some())
    }

    /// The events after a cursor, about the rows a reader's audience admits
    /// it to: every one for `None`. Each event's cursor is its place among
    /// all of them, so a reader's cursor stays its own as audiences change.
    /// An event of a row that is gone is no reader's, for no audience is
    /// left to say whose it was. The references a target's delete cleared
    /// are events of the rows that held them ([`RuntimeStore::cleared`]).
    pub(crate) fn events_for(
        &mut self,
        after: i64,
        asking: Option<&Asking<'_>>,
    ) -> Result<Vec<QueuedEvent>, Refusal> {
        let reader = asking.and_then(|asking| asking.reader.as_ref());
        let types = self.types.clone();
        let dialect = self.dialect();
        let mut found: Vec<(i64, i64, bool, QueuedEvent)> = Vec::new();
        for (type_name, served) in &types.types {
            let Some(queue) = &served.table.events else {
                continue;
            };
            let row_key = format!("q.{}", quote(&queue.row_key));
            let (readable, params) = match reader {
                Some(reader) => query::readable(served, dialect, &row_key, reader)?,
                None => None,
            }
            .unwrap_or_else(|| ("(1 = 1)".to_owned(), Vec::new()));
            let rows = self.db.query(
                &format!(
                    "SELECT {} AS row_key, {} AS use_id, {} AS kind, {} AS at, {} AS payload, \"created_at\" AS created_at, CASE WHEN {readable} THEN 1 ELSE 0 END AS readable FROM {} AS q",
                    quote(&queue.row_key),
                    quote(&queue.use_id),
                    quote(&queue.kind),
                    quote(&queue.at),
                    quote(&queue.payload),
                    quote(&queue.table)
                ),
                &params,
            )?;
            for row in rows {
                let key = row.get("row_key").unwrap_or(&Value::Null);
                let text = |name: &str| {
                    row.get(name)
                        .and_then(Value::as_str)
                        .unwrap_or_default()
                        .to_owned()
                };
                let at = row.get("at").and_then(Value::as_i64).unwrap_or_default();
                found.push((
                    at,
                    millis(row.get("created_at")),
                    row.get("readable").and_then(Value::as_i64) == Some(1),
                    QueuedEvent {
                        seq: 0,
                        type_name: type_name.clone(),
                        id: key_of(&served.model.key.kind, key, &queue.table)?,
                        use_id: text("use_id"),
                        kind: text("kind"),
                        at,
                        payload: json_value(dialect, row.get("payload")),
                    },
                ));
            }
        }
        // The queues hold no number of their own across tables: each
        // event's is its place in the order written.
        found.sort_by_key(|a| (a.0, a.1));
        let mut events: Vec<(i64, bool, QueuedEvent)> = found
            .into_iter()
            .map(|(_, written, readable, event)| (written, readable, event))
            .collect();
        // A cleared reference's message holds the database's time alone, so
        // it comes after the events the database had taken by then.
        for cleared in self.cleared(asking)? {
            let place = events
                .iter()
                .rposition(|(written, _, _)| *written <= cleared.written)
                .map_or(0, |last| last + 1);
            events.insert(place, (cleared.written, cleared.readable, cleared.event));
        }
        Ok(events
            .into_iter()
            .enumerate()
            .map(|(i, (_, readable, mut event))| {
                event.seq = i as i64 + 1;
                (readable, event)
            })
            .filter(|(readable, event)| *readable && event.seq > after)
            .map(|(_, event)| event)
            .collect())
    }
}

impl<C: Db> Store for RuntimeStore<C> {
    fn namespace(&self) -> &str {
        &self.namespace
    }

    fn set_namespace(&mut self, namespace: &str) {
        self.namespace = if namespace.is_empty() {
            superschematic_rules_handler::access::DEFAULT_NAMESPACE.to_owned()
        } else {
            namespace.to_owned()
        };
    }

    fn due(&mut self, now: i64) -> Result<Vec<DueDeadline>, Refusal> {
        let types = self.types.clone();
        let dialect = self.dialect();
        let mut out: Vec<(i64, DueDeadline)> = Vec::new();
        for (type_name, served) in &types.types {
            let Some(queue) = &served.table.deadlines else {
                continue;
            };
            let rows = self.db.query(
                &format!(
                    "SELECT {} AS row_key, {} AS use_id, {} AS name, {} AS at, {} AS payload, \"due_at\" AS due_at FROM {} WHERE state = 'ready' AND \"due_at\" <= {}",
                    quote(&queue.row_key),
                    quote(&queue.use_id),
                    quote(&queue.name),
                    quote(&queue.at),
                    quote(&queue.payload),
                    quote(&queue.table),
                    timestamp(dialect, 1)
                ),
                &[Value::from(now)],
            )?;
            for row in rows {
                let key = row.get("row_key").unwrap_or(&Value::Null);
                let id = key_of(&served.model.key.kind, key, &queue.table)?;
                let text = |name: &str| {
                    row.get(name)
                        .and_then(Value::as_str)
                        .unwrap_or_default()
                        .to_owned()
                };
                out.push((
                    millis(row.get("due_at")),
                    DueDeadline {
                        type_name: type_name.clone(),
                        id,
                        use_id: text("use_id"),
                        name: text("name"),
                        at: row.get("at").and_then(Value::as_i64).unwrap_or_default(),
                        payload: json_value(dialect, row.get("payload")),
                    },
                ));
            }
        }
        out.sort_by(|(a, x), (b, y)| {
            (a, &x.type_name, &x.id, &x.use_id, &x.name).cmp(&(
                b,
                &y.type_name,
                &y.id,
                &y.use_id,
                &y.name,
            ))
        });
        Ok(out.into_iter().map(|(_, due)| due).collect())
    }

    fn queued(&mut self) -> Result<Vec<QueuedChange>, Refusal> {
        let types = self.types.clone();
        let dialect = self.dialect();
        let mut found: Vec<(i64, i64, String, Value, QueuedChange)> = Vec::new();
        for (type_name, served) in &types.types {
            let Some(queue) = &served.table.changes else {
                continue;
            };
            let rows = self.db.query(
                &format!(
                    "SELECT \"id\" AS id, {} AS row_key, {} AS write, {} AS at, {} AS before, {} AS after, \"created_at\" AS created_at FROM {} WHERE state = 'ready'",
                    quote(&queue.row_key),
                    quote(&queue.write),
                    quote(&queue.at),
                    quote(&queue.before),
                    quote(&queue.after),
                    quote(&queue.table)
                ),
                &[],
            )?;
            for row in rows {
                let key = row.get("row_key").unwrap_or(&Value::Null);
                let id = key_of(&served.model.key.kind, key, &queue.table)?;
                let write = match row.get("write").and_then(Value::as_str) {
                    Some("insert") => WriteKind::Insert,
                    Some("update") => WriteKind::Update,
                    Some("delete") => WriteKind::Delete,
                    other => {
                        return Err(internal(format!(
                            "{}'s change of {id} is a write of {other:?}, which is no insert, update or delete",
                            queue.table
                        )))
                    }
                };
                let at = row.get("at").and_then(Value::as_i64).unwrap_or_default();
                let change = RowChange {
                    write,
                    at,
                    before: image_of(served, dialect, row.get("before"))?,
                    after: image_of(served, dialect, row.get("after"))?,
                    resume: None,
                };
                found.push((
                    at,
                    millis(row.get("created_at")),
                    queue.table.clone(),
                    row.get("id").cloned().unwrap_or(Value::Null),
                    QueuedChange {
                        seq: 0,
                        type_name: type_name.clone(),
                        id,
                        change,
                    },
                ));
            }
        }
        // A message whose commands have begun goes on behind those that wait.
        let mut begun = BTreeMap::new();
        for (_, _, table, message, change) in &mut found {
            let message = Rests::message(table, message);
            if let Some(resume) = self.rests.left.remove(&message) {
                change.change.resume = Some(resume.clone());
                begun.insert(message, resume);
            }
        }
        self.rests.left = begun;
        found.sort_by(|a, b| {
            (a.4.change.resume.is_some(), a.0, a.1, &a.2).cmp(&(
                b.4.change.resume.is_some(),
                b.0,
                b.1,
                &b.2,
            ))
        });
        self.queued.clear();
        let mut out = Vec::with_capacity(found.len());
        for (_, _, table, message, mut change) in found {
            self.next_seq += 1;
            change.seq = self.next_seq;
            self.queued.insert(self.next_seq, (table, message));
            out.push(change);
        }
        Ok(out)
    }

    fn events(&mut self, after: i64) -> Result<Vec<QueuedEvent>, Refusal> {
        self.events_for(after, None)
    }

    fn begin(&mut self) -> Result<(), Refusal> {
        self.db.begin()?;
        if let Err(refusal) = self.follow() {
            self.db.rollback()?;
            return Err(refusal);
        }
        Ok(())
    }

    fn commit(&mut self) -> Result<(), Refusal> {
        if let Err(refusal) = self.db.commit() {
            self.rests.rollback();
            return Err(refusal);
        }
        self.rests.commit();
        Ok(())
    }

    fn rollback(&mut self) -> Result<(), Refusal> {
        self.rests.rollback();
        self.db.rollback()
    }

    fn read(&mut self, read: &StoreRead) -> Result<StoreAnswer, Refusal> {
        let types = self.types.clone();
        Ok(match read {
            StoreRead::Live => StoreAnswer::Live(self.live(&types)),
            StoreRead::Draft { .. } => StoreAnswer::Draft(None),
            StoreRead::Row { type_name, id } => match types.types.get(type_name) {
                Some(served) => StoreAnswer::Row(self.row_of(served, id)?),
                None => StoreAnswer::Row(None),
            },
            StoreRead::Deleted { type_name, id } => match types.types.get(type_name) {
                Some(served) => StoreAnswer::Row(self.kept(served, id)?),
                None => StoreAnswer::Row(None),
            },
            StoreRead::Above {
                type_name,
                field,
                key,
                depth,
                reader,
            } => match types.types.get(type_name) {
                Some(served) => StoreAnswer::Walked(self.walked(
                    served,
                    &query::Walk {
                        field,
                        key,
                        depth: *depth,
                        reader: reader.as_ref(),
                        below: None,
                    },
                )?),
                None => StoreAnswer::Walked(Vec::new()),
            },
            StoreRead::Below {
                type_name,
                field,
                key,
                depth,
                after,
                limit,
                reader,
                write,
                deleted,
            } => match types.types.get(type_name) {
                Some(served) => StoreAnswer::Walked(self.walked(
                    served,
                    &query::Walk {
                        field,
                        key,
                        depth: *depth,
                        reader: reader.as_ref(),
                        below: Some(query::Below {
                            after: after.as_ref(),
                            limit: *limit,
                            write: *write,
                            deleted: *deleted,
                        }),
                    },
                )?),
                None => StoreAnswer::Walked(Vec::new()),
            },
            StoreRead::Rows { type_name } => match types.types.get(type_name) {
                Some(served) => StoreAnswer::Rows(self.rows(served)?),
                None => StoreAnswer::Rows(Vec::new()),
            },
            StoreRead::SubRows {
                type_name,
                id,
                use_id,
                table,
                condition,
                ..
            } => {
                let served = types.get(type_name)?;
                StoreAnswer::SubRows(self.sub_rows_page(
                    served,
                    id,
                    (use_id, table),
                    condition.as_ref(),
                    read,
                )?)
            }
            StoreRead::TableSubRows {
                type_name,
                use_id,
                table,
            } => {
                let served = types.get(type_name)?;
                StoreAnswer::TableSubRows(self.table_sub_rows(served, use_id, table)?)
            }
            StoreRead::SharedRow {
                type_name,
                use_id,
                table,
                key,
            } => {
                let served = types.get(type_name)?;
                StoreAnswer::SharedRow(self.shared_row(served, use_id, table, key)?)
            }
            StoreRead::Armed {
                type_name,
                id,
                use_id,
                name,
            } => {
                let served = types.get(type_name)?;
                StoreAnswer::Armed(self.armed(served, id, use_id, name)?)
            }
            StoreRead::Page {
                type_name,
                filter,
                sort,
                cursor,
                limit,
                reader,
                deleted,
            } => {
                let served = types.get(type_name)?;
                let page = query::page(
                    &types,
                    served,
                    self.dialect(),
                    (filter, sort, cursor.as_deref(), *limit),
                    reader.as_ref(),
                    *deleted,
                )?;
                let rows = self.queried(served, Some(page))?;
                StoreAnswer::Rows(query::sorted(&served.model, sort, rows)?)
            }
            StoreRead::Holders {
                type_name,
                values,
                predicate,
                row,
                reader,
            } => {
                let served = types.get(type_name)?;
                if let Some(predicate) = predicate.as_deref() {
                    if !row.is_empty() {
                        if let Some((sql, params)) =
                            query::candidate_matches(served, self.dialect(), predicate, row)?
                        {
                            if self.db.query(&sql, &params)?.is_empty() {
                                return Ok(StoreAnswer::Rows(Vec::new()));
                            }
                        }
                    }
                }
                let holders = query::holders(
                    served,
                    self.dialect(),
                    values,
                    predicate.as_deref(),
                    reader.as_ref(),
                )?;
                StoreAnswer::Rows(self.queried(served, holders)?)
            }
            StoreRead::Reached {
                type_name,
                member,
                target,
                id,
            } => {
                let served = types.get(type_name)?;
                let reached = query::reached(&types, served, member, target, id, self.dialect())?;
                StoreAnswer::Rows(self.queried(served, reached)?)
            }
            StoreRead::Linked {
                type_name,
                field,
                key,
                after,
                limit,
                reader,
            } => match types.types.get(type_name) {
                Some(served) => {
                    let linked = query::linked(
                        served,
                        field,
                        key,
                        after.as_deref(),
                        *limit,
                        self.dialect(),
                        reader.as_ref(),
                    )?;
                    StoreAnswer::Rows(self.queried_in_order(served, linked)?)
                }
                None => StoreAnswer::Rows(Vec::new()),
            },
            StoreRead::Holding {
                type_name,
                use_id,
                field,
                value,
                after,
                limit,
                reader,
            } => match types.types.get(type_name) {
                Some(served) => {
                    let holding = query::holding(
                        served,
                        use_id,
                        field,
                        value,
                        after.as_deref(),
                        *limit,
                        self.dialect(),
                        reader.as_ref(),
                    )?;
                    StoreAnswer::Rows(self.queried_in_order(served, holding)?)
                }
                None => StoreAnswer::Rows(Vec::new()),
            },
            StoreRead::Matching {
                type_name,
                equal,
                after,
                limit,
                reader,
            } => match types.types.get(type_name) {
                Some(served) => {
                    let matching = query::matching(
                        served,
                        equal,
                        after.as_deref(),
                        *limit,
                        self.dialect(),
                        reader.as_ref(),
                    )?;
                    StoreAnswer::Rows(self.queried_in_order(served, matching)?)
                }
                None => StoreAnswer::Rows(Vec::new()),
            },
            StoreRead::Neighbor {
                type_name,
                use_id,
                field,
                equal,
                value,
                side,
                except,
                reader,
            } => match types.types.get(type_name) {
                Some(served) => {
                    let neighbor = query::neighbor(
                        served,
                        use_id,
                        field,
                        equal,
                        value,
                        *side,
                        except,
                        self.dialect(),
                        reader.as_ref(),
                    )?;
                    StoreAnswer::Rows(self.queried_in_order(served, neighbor)?)
                }
                None => StoreAnswer::Rows(Vec::new()),
            },
            StoreRead::Groups {
                type_name,
                filter,
                group_by,
                measures,
                time_zone,
                cursor,
                limit,
                reader,
            } => {
                let served = types.get(type_name)?;
                let plan = superschematic_rules_handler::aggregate::compile(
                    &served.model,
                    group_by,
                    measures,
                    time_zone.as_deref(),
                )?;
                let (sql, params) = query::groups(
                    &types,
                    served,
                    self.dialect(),
                    &plan,
                    (filter, cursor.as_deref(), *limit),
                    reader.as_ref(),
                )?;
                let rows = self.db.query(&sql, &params)?;
                StoreAnswer::Groups(query::grouped(&plan, self.dialect(), &rows)?)
            }
        })
    }

    fn apply(&mut self, unit: &Unit) -> Result<bool, Refusal> {
        let types = self.types.clone();
        crate::beside::hold_writes(&types, unit)?;
        self.stamp = None;
        self.db.batch("SAVEPOINT runtime_unit")?;
        for write in &unit.writes {
            if let Err(stop) = self.apply_one(&types, write) {
                self.db
                    .batch("ROLLBACK TO SAVEPOINT runtime_unit; RELEASE SAVEPOINT runtime_unit")?;
                return match stop {
                    Stop::Moved => Ok(false),
                    Stop::Refused(refusal) => Err(refusal),
                };
            }
        }
        self.db.batch("RELEASE SAVEPOINT runtime_unit")?;
        Ok(true)
    }

    fn stands(&mut self) -> Result<bool, Refusal> {
        self.beside_holds()
    }
}

/// Writes a record into a SQLite file's record table, replacing the one
/// before it, on the runner's connection in the transaction that finishes
/// the plan, and creates the table when it is missing: what
/// `superschematic-migrate apply --record` does on Postgres.
pub(crate) fn write_sqlite_record(
    conn: &rusqlite::Connection,
    record: &Record,
) -> Result<(), Refusal> {
    let failed = |error: rusqlite::Error| internal(format!("the record was not written: {error}"));
    conn.execute_batch(&record_table(Dialect::Sqlite))
        .map_err(failed)?;
    conn.execute(&format!("DELETE FROM {RECORD_TABLE}"), [])
        .map_err(failed)?;
    conn.execute(
        &format!(
            "INSERT INTO {RECORD_TABLE} (service, model_hash, documents, layout, versions) VALUES (?1, ?2, ?3, ?4, ?5)"
        ),
        [
            record.service.clone(),
            record.model_hash.clone(),
            json_text(&record.documents)?,
            json_text(&record.layout)?,
            json_text(&record.versions)?,
        ],
    )
    .map_err(failed)?;
    Ok(())
}

/// A value's JSON text, for the record's columns.
pub(crate) fn json_text(value: &impl serde::Serialize) -> Result<String, Refusal> {
    serde_json::to_string(value).map_err(|error| internal(format!("a value is no JSON: {error}")))
}
