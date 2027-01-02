//! The two connections a runtime database is served through: a SQLite
//! file, whose publish runs the Rust runner in this process on a
//! connection of its own (D116), and a Postgres database, whose publish
//! runs the Go runner, `superschematic-migrate`, beside it.

use std::io::Write;
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};

use rusqlite::types::{Value as SqlValue, ValueRef};
use rusqlite::{Connection, ToSql};
use serde_json::{Map, Value};
use superschematic_rules::{Code, Refusal};

use crate::db::Db;
use crate::record::Record;
use crate::values::{internal, real, Dialect};
use crate::Binaries;

/// The class of the refusal of a statement the connection's role holds no
/// privilege for (Postgres's `42501`): a server whose job has not given its
/// role the reads of a publish's tables yet.
pub(crate) const PRIVILEGE_CLASS: &str = "DatabasePrivilegeError";

/// The refusal of a plan the runner refused or a step it failed:
/// `conflict`, of the class `PlanApplyError`.
pub(crate) fn apply_refusal(text: impl std::fmt::Display) -> Refusal {
    Refusal {
        class: "PlanApplyError".to_owned(),
        ..Refusal::new(
            Code::Conflict,
            format!("the runner did not apply the plan: {text}"),
        )
    }
}

/// A runtime database's own connection. Public in this private module, as
/// [`crate::RuntimeStore`] names it as the connection it has by default.
pub enum Conn {
    Sqlite(SqliteConn),
    #[cfg(feature = "postgres")]
    Postgres(PgConn),
}

impl Conn {
    fn db(&mut self) -> &mut dyn Db {
        match self {
            Conn::Sqlite(conn) => conn,
            #[cfg(feature = "postgres")]
            Conn::Postgres(conn) => conn,
        }
    }

    fn db_ref(&self) -> &dyn Db {
        match self {
            Conn::Sqlite(conn) => conn,
            #[cfg(feature = "postgres")]
            Conn::Postgres(conn) => conn,
        }
    }

    /// Holds every request of the database's servers off while a publish
    /// runs: on Postgres the session's advisory lock that a request's
    /// transaction takes too; on SQLite nothing, since each request checks
    /// for the plan in progress inside its `BEGIN IMMEDIATE`.
    pub(crate) fn lock_publish(&mut self) -> Result<(), Refusal> {
        match self {
            Conn::Sqlite(_) => Ok(()),
            #[cfg(feature = "postgres")]
            Conn::Postgres(conn) => {
                conn.batch(&format!("SELECT pg_advisory_lock({})", pg::LOCK_KEY))?;
                conn.publishing = true;
                Ok(())
            }
        }
    }

    pub(crate) fn unlock_publish(&mut self) -> Result<(), Refusal> {
        match self {
            Conn::Sqlite(_) => Ok(()),
            #[cfg(feature = "postgres")]
            Conn::Postgres(conn) => {
                let result = conn.batch(&format!("SELECT pg_advisory_unlock({})", pg::LOCK_KEY));
                conn.publishing = false;
                result
            }
        }
    }

    /// Applies a plan in process, expand and contract back to back, with
    /// its record written in the transaction that finishes it: never over
    /// the serving connection.
    pub(crate) fn apply_plan(
        &mut self,
        document: &[u8],
        plan: &superschematic_migrate::Plan,
        record: &Record,
        binaries: &Binaries,
    ) -> Result<(), Refusal> {
        // The runner uses another session and may make partial progress.
        self.invalidate_statements();
        match self {
            Conn::Sqlite(conn) => {
                let _ = (document, binaries);
                conn.apply_plan(plan, record)
            }
            #[cfg(feature = "postgres")]
            Conn::Postgres(conn) => {
                let _ = plan;
                conn.apply_plan(document, &record.document()?, binaries)
            }
        }
    }
}

#[cfg(test)]
thread_local! {
    static QUERIES: std::cell::RefCell<Option<Vec<String>>> = const { std::cell::RefCell::new(None) };
}

#[cfg(test)]
pub(crate) fn capture_queries(f: impl FnOnce()) -> Vec<String> {
    QUERIES.set(Some(Vec::new()));
    f();
    QUERIES.take().unwrap()
}

#[cfg(test)]
fn trace(sql: &str) {
    QUERIES.with_borrow_mut(|queries| {
        if let Some(queries) = queries {
            queries.push(sql.to_owned());
        }
    });
}

impl Db for Conn {
    fn invalidate_statements(&mut self) {
        self.db().invalidate_statements();
    }

    fn dialect(&self) -> Dialect {
        self.db_ref().dialect()
    }

    fn batch(&mut self, sql: &str) -> Result<(), Refusal> {
        self.db().batch(sql)
    }

    fn query(&mut self, sql: &str, params: &[Value]) -> Result<Vec<Map<String, Value>>, Refusal> {
        #[cfg(test)]
        trace(sql);
        self.db().query(sql, params)
    }

    fn cells(&mut self, sql: &str, params: &[Value]) -> Result<Vec<Vec<Value>>, Refusal> {
        self.db().cells(sql, params)
    }

    fn execute(&mut self, sql: &str, params: &[Value]) -> Result<u64, Refusal> {
        self.db().execute(sql, params)
    }

    fn begin(&mut self) -> Result<(), Refusal> {
        self.db().begin()
    }

    fn commit(&mut self) -> Result<(), Refusal> {
        self.db().commit()
    }

    fn rollback(&mut self) -> Result<(), Refusal> {
        self.db().rollback()
    }

    fn has_table(&mut self, table: &str) -> Result<bool, Refusal> {
        #[cfg(test)]
        trace(table);
        self.db().has_table(table)
    }
}

/// A SQLite file's serving connection, and the file's path, which the
/// runner opens a connection of its own to.
pub struct SqliteConn {
    conn: Connection,
    path: PathBuf,
}

pub(crate) fn sqlite_failed(error: rusqlite::Error) -> Refusal {
    if let rusqlite::Error::SqliteFailure(failure, _) = &error {
        match failure.code {
            rusqlite::ErrorCode::DatabaseBusy | rusqlite::ErrorCode::DatabaseLocked => {
                return Refusal::new(
                    Code::Busy,
                    format!("the runtime database is busy with another writer: {error}"),
                )
            }
            rusqlite::ErrorCode::ConstraintViolation => {
                return Refusal::new(
                    Code::Conflict,
                    format!("the runtime database refused the write: {error}"),
                )
            }
            _ => {}
        }
    }
    internal(format!("the database failed: {error}"))
}

fn sqlite_param(value: &Value) -> SqlValue {
    match value {
        Value::Null => SqlValue::Null,
        Value::Bool(flag) => SqlValue::Integer(i64::from(*flag)),
        Value::Number(n) => match n.as_i64() {
            Some(i) => SqlValue::Integer(i),
            None => SqlValue::Real(n.as_f64().unwrap_or_default()),
        },
        Value::String(text) => SqlValue::Text(text.clone()),
        other => SqlValue::Text(other.to_string()),
    }
}

fn sqlite_value(value: ValueRef<'_>) -> Value {
    match value {
        ValueRef::Null => Value::Null,
        ValueRef::Integer(i) => Value::from(i),
        ValueRef::Real(x) => real(x),
        ValueRef::Text(bytes) => Value::String(String::from_utf8_lossy(bytes).into_owned()),
        ValueRef::Blob(bytes) => {
            Value::String(bytes.iter().map(|byte| format!("{byte:02x}")).collect())
        }
    }
}

/// The functions a list's filter and an aggregate's keys call on SQLite
/// ([`crate::query`]): the handler's own `ilike` of a text anywhere, its
/// equality of two JSON values and its bucket of a date, each
/// deterministic, so the planner may use them in an index's expression
/// too.
pub(crate) fn register_functions(conn: &Connection) -> rusqlite::Result<()> {
    use rusqlite::functions::FunctionFlags;
    let flags = FunctionFlags::SQLITE_UTF8 | FunctionFlags::SQLITE_DETERMINISTIC;
    conn.create_scalar_function(crate::query::ILIKE, 2, flags, |cx| {
        let text: Option<String> = cx.get(0)?;
        let pattern: Option<String> = cx.get(1)?;
        Ok(match (text, pattern) {
            (Some(text), Some(pattern)) => i64::from(superschematic_rules_handler::values::ilike(
                &text,
                &format!("%{pattern}%"),
            )),
            _ => 0,
        })
    })?;
    conn.create_scalar_function(crate::query::JSON_SAME, 2, flags, |cx| {
        let held: Option<String> = cx.get(0)?;
        let given: Option<String> = cx.get(1)?;
        let read = |text: Option<String>| -> Option<Value> {
            text.and_then(|text| serde_json::from_str(&text).ok())
        };
        Ok(match (read(held), read(given)) {
            (Some(held), Some(given)) => {
                i64::from(superschematic_rules_handler::values::same(&held, &given))
            }
            _ => 0,
        })
    })?;
    // The bucket an aggregate keys a date-time or a date by (#1318): the
    // handler's own, a date-time's read in the zone its third argument
    // names and a date's, with no zone named, as it is.
    conn.create_scalar_function(crate::query::BUCKET, 3, flags, |cx| {
        use superschematic_rules_handler::aggregate::{bucket_of, Bucket, Zone};
        use superschematic_rules_handler::document::Kind;
        let held: Option<String> = cx.get(0)?;
        let bucket: Option<String> = cx.get(1)?;
        let zone: Option<String> = cx.get(2)?;
        let (Some(held), Some(bucket)) = (held, bucket.as_deref().and_then(Bucket::named)) else {
            return Ok(None::<String>);
        };
        let held = Value::String(held);
        Ok(match zone.as_deref() {
            None | Some("") => bucket_of(&Kind::Date, bucket, &held, &Zone::utc()),
            Some(name) => Zone::named(name)
                .ok()
                .and_then(|zone| bucket_of(&Kind::DateTime, bucket, &held, &zone)),
        })
    })
}

/// Whether a SQLite connection has the functions [`register_functions`]
/// gives one.
pub(crate) fn has_functions(conn: &Connection) -> bool {
    use crate::query::{BUCKET, ILIKE, JSON_SAME};
    conn.prepare(&format!(
        "SELECT {ILIKE}(NULL, NULL), {JSON_SAME}(NULL, NULL), {BUCKET}(NULL, NULL, NULL)"
    ))
    .is_ok()
}

/// Runs a query on a SQLite connection, each row an object by column.
pub(crate) fn sqlite_query(
    conn: &Connection,
    sql: &str,
    params: &[Value],
) -> Result<Vec<Map<String, Value>>, Refusal> {
    let mut statement = conn.prepare_cached(sql).map_err(sqlite_failed)?;
    let mut names = None;
    let bound: Vec<SqlValue> = params.iter().map(sqlite_param).collect();
    let refs: Vec<&dyn ToSql> = bound.iter().map(|value| value as &dyn ToSql).collect();
    let mut rows = statement.query(refs.as_slice()).map_err(sqlite_failed)?;
    let mut out = Vec::new();
    while let Some(row) = rows.next().map_err(sqlite_failed)? {
        // SQLite may recompile a cached SELECT * on the first step after
        // DDL (including DDL on a host connection). Read metadata only then.
        let names = names.get_or_insert_with(|| {
            row.as_ref()
                .column_names()
                .into_iter()
                .map(str::to_owned)
                .collect::<Vec<_>>()
        });
        let mut columns = Map::new();
        for (i, name) in names.iter().enumerate() {
            columns.insert(
                name.clone(),
                sqlite_value(row.get_ref(i).map_err(sqlite_failed)?),
            );
        }
        out.push(columns);
    }
    Ok(out)
}

/// Runs a statement of a build's on a SQLite connection, each row its
/// values in the statement's column order.
pub(crate) fn sqlite_cells(
    conn: &Connection,
    sql: &str,
    params: &[Value],
) -> Result<Vec<Vec<Value>>, Refusal> {
    let mut statement = conn.prepare_cached(sql).map_err(sqlite_failed)?;
    let bound: Vec<SqlValue> = params.iter().map(sqlite_param).collect();
    let refs: Vec<&dyn ToSql> = bound.iter().map(|value| value as &dyn ToSql).collect();
    let mut rows = statement.query(refs.as_slice()).map_err(sqlite_failed)?;
    let mut out = Vec::new();
    while let Some(row) = rows.next().map_err(sqlite_failed)? {
        let width = row.as_ref().column_count();
        let mut cells = Vec::with_capacity(width);
        for i in 0..width {
            cells.push(sqlite_value(row.get_ref(i).map_err(sqlite_failed)?));
        }
        out.push(cells);
    }
    Ok(out)
}

/// Runs a write on a SQLite connection: the rows it changed.
pub(crate) fn sqlite_execute(
    conn: &Connection,
    sql: &str,
    params: &[Value],
) -> Result<u64, Refusal> {
    let bound: Vec<SqlValue> = params.iter().map(sqlite_param).collect();
    let refs: Vec<&dyn ToSql> = bound.iter().map(|value| value as &dyn ToSql).collect();
    let mut statement = conn.prepare_cached(sql).map_err(sqlite_failed)?;
    statement
        .execute(refs.as_slice())
        .map(|changed| changed as u64)
        .map_err(sqlite_failed)
}

/// Whether a SQLite connection's database has a table.
pub(crate) fn sqlite_has_table(conn: &Connection, table: &str) -> Result<bool, Refusal> {
    let rows = sqlite_query(
        conn,
        "SELECT count(*) AS n FROM sqlite_master WHERE type = 'table' AND name = ?1",
        &[Value::String(table.to_owned())],
    )?;
    Ok(rows
        .first()
        .and_then(|row| row.get("n"))
        .and_then(Value::as_i64)
        .unwrap_or(0)
        > 0)
}

impl SqliteConn {
    /// The serving connection to a SQLite file, with foreign keys on, as
    /// the plan's tables expect them, and the functions a list's filter
    /// calls.
    pub(crate) fn open(path: &Path) -> Result<Self, Refusal> {
        let conn = Connection::open(path).map_err(sqlite_failed)?;
        conn.busy_timeout(std::time::Duration::from_secs(5))
            .map_err(sqlite_failed)?;
        conn.execute_batch("PRAGMA foreign_keys = ON")
            .map_err(sqlite_failed)?;
        register_functions(&conn).map_err(sqlite_failed)?;
        Ok(SqliteConn {
            conn,
            path: path.to_owned(),
        })
    }

    /// The serving connection, for a test's or an operator's own SQL.
    pub(crate) fn connection(&self) -> &Connection {
        &self.conn
    }

    /// The path this SQLite connection opened (`:memory:` for in-memory).
    pub(crate) fn path(&self) -> &Path {
        &self.path
    }

    fn apply_plan(
        &mut self,
        plan: &superschematic_migrate::Plan,
        record: &Record,
    ) -> Result<(), Refusal> {
        let conn = Connection::open(&self.path).map_err(sqlite_failed)?;
        // What the layout borrows of a compiled service (#1325) the runner
        // checks against the model the file is at.
        let layout = crate::store::json_text(&record.layout)?;
        let mut runner = superschematic_migrate::Runner::new(&conn)
            .and_then(|runner| runner.layout(layout.as_bytes()))
            .map_err(apply_refusal)?
            .finish(|conn| {
                crate::store::write_sqlite_record(conn, record)
                    .map_err(|refusal| refusal.message.into())
            });
        runner
            .apply(plan, superschematic_migrate::Phase::All)
            .map_err(apply_refusal)?;
        Ok(())
    }
}

impl Db for SqliteConn {
    fn invalidate_statements(&mut self) {
        self.conn.flush_prepared_statement_cache();
    }

    fn dialect(&self) -> Dialect {
        Dialect::Sqlite
    }

    fn batch(&mut self, sql: &str) -> Result<(), Refusal> {
        self.conn.execute_batch(sql).map_err(sqlite_failed)
    }

    fn query(&mut self, sql: &str, params: &[Value]) -> Result<Vec<Map<String, Value>>, Refusal> {
        sqlite_query(&self.conn, sql, params)
    }

    fn cells(&mut self, sql: &str, params: &[Value]) -> Result<Vec<Vec<Value>>, Refusal> {
        sqlite_cells(&self.conn, sql, params)
    }

    fn execute(&mut self, sql: &str, params: &[Value]) -> Result<u64, Refusal> {
        sqlite_execute(&self.conn, sql, params)
    }

    fn begin(&mut self) -> Result<(), Refusal> {
        self.batch("BEGIN IMMEDIATE")
    }

    fn commit(&mut self) -> Result<(), Refusal> {
        // SQLITE_BUSY leaves the transaction open. Return the commit
        // failure, but release its write lock and pending changes first.
        self.batch("COMMIT").inspect_err(|_| {
            let _ = self.rollback();
        })
    }

    fn rollback(&mut self) -> Result<(), Refusal> {
        if self.conn.is_autocommit() {
            return Ok(());
        }
        self.batch("ROLLBACK")
    }

    fn has_table(&mut self, table: &str) -> Result<bool, Refusal> {
        sqlite_has_table(&self.conn, table)
    }
}

/// Runs a binary with a document on its stdin and returns its exit status,
/// stdout and stderr.
pub(crate) fn run_binary(
    binary: &Path,
    args: &[&str],
    stdin: &[u8],
) -> Result<(bool, Vec<u8>, String), Refusal> {
    let mut child = Command::new(binary)
        .args(args)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .spawn()
        .map_err(|error| {
            internal(format!(
                "cannot run {} (set it with Binaries, or put it on PATH): {error}",
                binary.display()
            ))
        })?;
    if let Some(mut input) = child.stdin.take() {
        input
            .write_all(stdin)
            .map_err(|error| internal(format!("cannot write to {}: {error}", binary.display())))?;
    }
    let output = child
        .wait_with_output()
        .map_err(|error| internal(format!("{} did not finish: {error}", binary.display())))?;
    Ok((
        output.status.success(),
        output.stdout,
        String::from_utf8_lossy(&output.stderr).trim().to_owned(),
    ))
}

#[cfg(feature = "postgres")]
pub use pg::PgConn;

#[cfg(feature = "postgres")]
pub(crate) mod pg {
    use postgres::types::Type;
    use postgres::{Client, Row};
    use serde_json::{Map, Value};
    use superschematic_engine_pg::{bound, classify, tls_for, Cached, Cell, Class, Text};
    use superschematic_rules::{Code, Refusal};

    use crate::db::Db;
    use crate::values::{internal, Dialect};
    use crate::Binaries;

    /// The advisory lock a request's transaction and a publish take: one
    /// per schema of a database, whose requests and publishes it
    /// serializes.
    pub(crate) const LOCK_KEY: &str = "hashtext('superschematic_runtime:' || current_schema())";

    /// A Postgres database's serving connection, and its URL, which the Go
    /// runner connects to.
    pub struct PgConn {
        /// Boxed, as it is many times a SQLite connection's size.
        client: Box<Cached<Client>>,
        url: String,
        // Never resume a transaction or a session advisory lock on a
        // different connection. Either can be held during a publish.
        in_transaction: bool,
        pub(super) publishing: bool,
        /// The database and the schema it works in, once a request inside a
        /// host's transaction has asked.
        place: Option<(String, String)>,
    }

    /// A client error as a refusal, by its SQLSTATE's class
    /// ([`superschematic_engine_pg::Class`]): a refused write is
    /// `conflict`, another transaction in the way `busy`, the role's want
    /// of a privilege [`super::PRIVILEGE_CLASS`], and anything else, a
    /// lost session among them, internal.
    pub(crate) fn failed(error: postgres::Error) -> Refusal {
        let Some(db) = error.as_db_error() else {
            return internal(format!("the database failed: {error}"));
        };
        match classify(db) {
            Class::Conflict => Refusal::new(
                Code::Conflict,
                format!("the runtime database refused the write: {}", db.message()),
            ),
            Class::Busy => Refusal::new(
                Code::Busy,
                format!("the runtime database is busy: {}", db.message()),
            ),
            Class::Privilege => Refusal {
                class: super::PRIVILEGE_CLASS.to_owned(),
                ..internal(format!(
                    "the database refused the server's role: {}",
                    db.message()
                ))
            },
            Class::Connection | Class::Other => {
                internal(format!("the database failed: {}", db.message()))
            }
        }
    }

    fn text(value: &Value) -> Text {
        Text(match value {
            Value::Null => None,
            Value::String(text) => Some(text.clone()),
            other => Some(other.to_string()),
        })
    }

    fn value(row: &Row, index: usize) -> Result<Value, Refusal> {
        Ok(match row.try_get(index).map_err(failed)? {
            Cell::Null => Value::Null,
            Cell::Int(n) => Value::from(n),
            Cell::Bool(b) => Value::Bool(b),
            Cell::Float(n) => Value::from(n),
            Cell::Double(n) => Value::from(n),
            Cell::Text(s) => Value::String(s.to_owned()),
            Cell::Json(s) => serde_json::from_str(s)
                .map_err(|error| internal(format!("the database failed: {error}")))?,
            Cell::Uuid(id) => Value::String(crate::values::hyphenate(id)),
            Cell::Timestamp(ms) => {
                superschematic_rules_handler::values::iso_of(ms).map_or(Value::Null, Value::String)
            }
        })
    }

    // For these binary forms decoding a column is exactly what to_jsonb
    // does, including for integers beyond f64 precision. Let the server
    // convert other types, e.g. local timestamps, NUMERIC and arrays.
    fn reads_directly(column: &postgres::Column) -> bool {
        matches!(
            *column.type_(),
            Type::BOOL
                | Type::INT2
                | Type::INT4
                | Type::INT8
                | Type::UUID
                | Type::JSONB
                | Type::TEXT
                | Type::VARCHAR
                | Type::NAME
        )
    }

    fn direct_objects(rows: &[Row]) -> Result<Vec<Map<String, Value>>, Refusal> {
        let Some(first) = rows.first() else {
            return Ok(Vec::new());
        };
        // jsonb orders object keys by byte length, then by their bytes.
        // Stable ordering also preserves its last-wins duplicate keys.
        let mut columns: Vec<_> = first.columns().iter().enumerate().collect();
        columns.sort_by_key(|(_, column)| (column.name().len(), column.name()));
        rows.iter()
            .map(|row| {
                columns
                    .iter()
                    .map(|(i, column)| Ok((column.name().to_owned(), value(row, *i)?)))
                    .collect()
            })
            .collect()
    }

    /// The parameters of a statement, each bound as text.
    pub(crate) fn texts(params: &[Value]) -> Vec<Text> {
        params.iter().map(text).collect()
    }

    /// A query whose rows [`objects_of`] reads: each the text of its JSON
    /// object by column.
    pub(crate) fn as_objects(sql: &str) -> String {
        format!("SELECT to_jsonb(q)::text FROM ({sql}) AS q")
    }

    /// The rows of an [`as_objects`] query.
    pub(crate) fn objects_of(rows: &[Row]) -> Result<Vec<Map<String, Value>>, Refusal> {
        rows.iter()
            .map(|row| {
                let text: &str = row.try_get(0).map_err(failed)?;
                match serde_json::from_str::<Value>(text) {
                    Ok(Value::Object(columns)) => Ok(columns),
                    _ => Err(internal(format!("a row read as no object: {text}"))),
                }
            })
            .collect()
    }

    /// The values of a statement's rows, in its column order.
    pub(crate) fn cells_of(rows: &[Row]) -> Result<Vec<Vec<Value>>, Refusal> {
        rows.iter()
            .map(|row| (0..row.len()).map(|i| value(row, i)).collect())
            .collect()
    }

    /// Whether the schema a connection works in holds a table.
    pub(crate) fn has_table(db: &mut dyn Db, table: &str) -> Result<bool, Refusal> {
        let rows = db.query(
            "SELECT to_regclass($1::text) IS NOT NULL AS found",
            &[Value::String(table.to_owned())],
        )?;
        Ok(rows
            .first()
            .and_then(|row| row.get("found"))
            .and_then(Value::as_bool)
            .unwrap_or(false))
    }

    impl PgConn {
        /// Connects with the TLS the URL's `sslmode` asks for
        /// ([`superschematic_engine_pg::read_ssl_mode`]); the Go runner
        /// reads the URL as it was given.
        pub(crate) fn open(url: &str) -> Result<Self, Refusal> {
            let (text, tls) = tls_for(url).map_err(|error| internal(error.to_string()))?;
            let mut client = Client::connect(&text, tls).map_err(failed)?;
            // Match SQLite's default wait for another writer. Preserve a
            // finite timeout supplied by the operator or the URL.
            client.batch_execute(
                "SELECT set_config('lock_timeout', '5s', false) WHERE current_setting('lock_timeout') = '0'"
            ).map_err(failed)?;
            Ok(PgConn {
                client: Box::new(Cached::new(client)),
                in_transaction: false,
                publishing: false,
                url: url.to_owned(),
                place: None,
            })
        }

        /// Reopen a lost idle connection before new work. Never retry a
        /// statement that may already have run on the previous session.
        fn ready(&mut self) -> Result<&mut Cached<Client>, Refusal> {
            if self.client.is_closed() && !self.in_transaction && !self.publishing {
                *self = Self::open(&self.url)?;
            }
            Ok(&mut self.client)
        }

        pub(crate) fn client(&mut self) -> &mut Client {
            self.place = None;
            self.client.client_mut()
        }

        /// The names of the database and of the schema the connection works
        /// in, `none` for a search path that finds no schema.
        pub(crate) fn place(&mut self) -> Result<(&str, &str), Refusal> {
            self.ready()?;
            if self.place.is_none() {
                let row = self
                    .client
                    .query(
                        "SELECT current_database()::text, coalesce(current_schema()::text, 'none')",
                        &[],
                    )
                    .map_err(failed)?
                    .pop()
                    .ok_or_else(|| internal("the database named no schema"))?;
                self.place = Some((
                    row.try_get(0).map_err(failed)?,
                    row.try_get(1).map_err(failed)?,
                ));
            }
            match &self.place {
                Some((database, schema)) => Ok((database, schema)),
                None => Err(internal("the database named no schema")),
            }
        }

        /// The Go runner beside the database, the record in a file it
        /// writes in the transaction that finishes the plan.
        pub(crate) fn apply_plan(
            &mut self,
            document: &[u8],
            record: &[u8],
            binaries: &Binaries,
        ) -> Result<(), Refusal> {
            crate::runner::apply_postgres(&binaries.migrate, &self.url, document, record)
        }
    }

    impl Db for PgConn {
        fn invalidate_statements(&mut self) {
            self.client.invalidate();
        }

        fn dialect(&self) -> Dialect {
            Dialect::Postgres
        }

        fn batch(&mut self, sql: &str) -> Result<(), Refusal> {
            self.ready()?.batch_execute(sql).map_err(failed)
        }

        fn query(
            &mut self,
            sql: &str,
            params: &[Value],
        ) -> Result<Vec<Map<String, Value>>, Refusal> {
            let texts = texts(params);
            let client = self.ready()?;
            let args = bound(&texts);
            if let Some(rows) = client
                .query_if(sql, &args, reads_directly)
                .map_err(failed)?
            {
                direct_objects(&rows)
            } else {
                let rows = client.query(&as_objects(sql), &args).map_err(failed)?;
                objects_of(&rows)
            }
        }

        fn cells(&mut self, sql: &str, params: &[Value]) -> Result<Vec<Vec<Value>>, Refusal> {
            let texts = texts(params);
            let rows = self.ready()?.query(sql, &bound(&texts)).map_err(failed)?;
            cells_of(&rows)
        }

        fn execute(&mut self, sql: &str, params: &[Value]) -> Result<u64, Refusal> {
            let texts = texts(params);
            self.ready()?.execute(sql, &bound(&texts)).map_err(failed)
        }

        fn begin(&mut self) -> Result<(), Refusal> {
            let client = self.ready()?;
            if let Err(error) =
                client.batch_execute(&format!("BEGIN; SELECT pg_advisory_xact_lock({LOCK_KEY})"))
            {
                // A timeout on the second statement leaves BEGIN in effect.
                let _ = client.batch_execute("ROLLBACK");
                return Err(failed(error));
            }
            self.in_transaction = true;
            Ok(())
        }

        fn commit(&mut self) -> Result<(), Refusal> {
            let result = self.client.batch_execute("COMMIT").map_err(failed);
            self.in_transaction = false;
            result
        }

        fn rollback(&mut self) -> Result<(), Refusal> {
            let result = self.client.batch_execute("ROLLBACK").map_err(failed);
            self.in_transaction = false;
            result
        }

        fn has_table(&mut self, table: &str) -> Result<bool, Refusal> {
            has_table(self, table)
        }
    }

    #[cfg(test)]
    mod tests {
        use super::*;

        #[test]
        fn binary_objects_and_fallback_preserve_postgres_json_and_column_order() {
            let Ok(url) = std::env::var("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL") else {
                return;
            };
            if url.is_empty() {
                return;
            }
            let mut db = PgConn::open(&url).unwrap();
            let direct = r#"SELECT 9007199254740993::bigint n, 'text'::text ab,
                '{"a":[1,2]}'::jsonb doc, true ok, NULL::integer a, 1::int dup, 2::int dup,
                '12345678-1234-5678-9abc-000000000001'::uuid id"#;
            let fallback = "SELECT 1.23::numeric n, ARRAY[1,2] a, '2026-05-22'::date d,
                '2026-05-22T01:02:03.123456Z'::timestamptz t";
            for (sql, fast) in [(direct, true), (fallback, false)] {
                assert_eq!(
                    db.client
                        .query_if(sql, &[], reads_directly)
                        .unwrap()
                        .is_some(),
                    fast
                );
                let expected =
                    objects_of(&db.client.query(&as_objects(sql), &[]).unwrap()).unwrap();
                let actual = db.query(sql, &[]).unwrap();
                assert_eq!(
                    serde_json::to_string(&actual).unwrap(),
                    serde_json::to_string(&expected).unwrap()
                );
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn cached_sqlite_reads_see_changed_column_names_and_width_after_ddl() {
        let db = Connection::open_in_memory().unwrap();
        db.execute_batch("CREATE TABLE cached (old TEXT); INSERT INTO cached VALUES ('first')")
            .unwrap();
        let query = "SELECT * FROM cached";
        assert_eq!(sqlite_query(&db, query, &[]).unwrap()[0]["old"], "first");
        assert_eq!(sqlite_cells(&db, query, &[]).unwrap()[0].len(), 1);
        // Simulate a host changing its own schema outside a publish.
        db.execute_batch(
            "ALTER TABLE cached RENAME COLUMN old TO fresh;
            ALTER TABLE cached ADD COLUMN added INTEGER DEFAULT 42",
        )
        .unwrap();
        let rows = sqlite_query(&db, query, &[]).unwrap();
        assert_eq!(rows[0]["fresh"], "first");
        assert_eq!(rows[0]["added"], 42);
        assert!(!rows[0].contains_key("old"));
        db.execute_batch("ALTER TABLE cached DROP COLUMN fresh")
            .unwrap();
        assert_eq!(
            sqlite_cells(&db, query, &[]).unwrap(),
            [vec![Value::from(42)]]
        );
    }
}
