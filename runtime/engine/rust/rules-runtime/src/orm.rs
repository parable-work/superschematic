//! The generated ORM's own code over a runtime store's connection (#1325):
//! the statements a build's Rust repositories rank a search with and write
//! an index row with, and those of a row's references and files
//! (`superschematic_http_runtime::orm`), run on this connection, so that
//! both serve one table alike.

use std::cell::RefCell;
use std::collections::HashSet;
use std::future::Future;
use std::pin::pin;
use std::task::{Context, Poll, Waker};

use serde_json::Value;
use superschematic_http_runtime::orm::rowfeatures::{RowHost, RowReferencesDefinition, Sql};
use superschematic_http_runtime::orm::search_tables::ranking::SearchRows;
use superschematic_http_runtime::orm::{AccessCaller, Bound, Error};
use superschematic_http_runtime::PrincipalKind;
use superschematic_rules::{Caller, Code, Refusal};
use superschematic_rules_handler::audience::Reader;
use superschematic_rules_handler::values::uuid_of;

use crate::conn::Conn;
use crate::db::{quote, Db};
use crate::query::{admits, live, Statement};
use crate::record::{Served, Types};
use crate::values::{internal, key_column, key_of, Dialect};

/// How many keys one statement asks for.
const KEYS: usize = 500;

/// The class of a refusal of a declaration's rules.
pub(crate) const ROW_FEATURE_ERROR: &str = "RowFeatureError";

/// The words of a dialect's statements.
pub(crate) fn sql_of(dialect: Dialect) -> Sql {
    match dialect {
        Dialect::Postgres => Sql::POSTGRES,
        Dialect::Sqlite => Sql::SQLITE,
    }
}

/// The connection as the ORM's statements run on it, with the refusal of a
/// statement the database did not take.
pub(crate) struct Rows<'a> {
    db: RefCell<&'a mut Conn>,
    refused: RefCell<Option<Refusal>>,
}

impl SearchRows for Rows<'_> {
    async fn rows(&self, sql: &str, args: &[Bound]) -> Result<Vec<Vec<Value>>, Error> {
        self.asked(|db| {
            let params: Vec<Value> = args
                .iter()
                .map(|bound| param(db.dialect(), bound))
                .collect();
            db.cells(sql, &params)
        })
    }
}

impl<'a> Rows<'a> {
    pub fn over(db: &'a mut Conn) -> Self {
        Rows {
            db: RefCell::new(db),
            refused: RefCell::new(None),
        }
    }

    /// The end of work whose statements run on the connection, which
    /// answers each as it is called, so the work never waits.
    pub fn done<T>(&self, work: impl Future<Output = Result<T, Error>>) -> Result<T, Refusal> {
        let mut work = pin!(work);
        match work.as_mut().poll(&mut Context::from_waker(Waker::noop())) {
            Poll::Ready(done) => done.map_err(|error| self.why(&error)),
            Poll::Pending => Err(internal("a statement of the ORM's waited")),
        }
    }

    /// Why work ended: the refusal of the statement the database did not
    /// take, or the ORM's own.
    fn why(&self, error: &Error) -> Refusal {
        self.refused.take().unwrap_or_else(|| refusal_of(error))
    }

    /// Asks the connection, keeping the refusal of what it did not take.
    fn asked<T>(&self, ask: impl FnOnce(&mut Conn) -> Result<T, Refusal>) -> Result<T, Error> {
        let answer = ask(&mut self.db.borrow_mut());
        self.refusing(answer)
    }

    fn refusing<T>(&self, answer: Result<T, Refusal>) -> Result<T, Error> {
        answer.map_err(|refusal| {
            let said = Error::Database(refusal.message.clone());
            self.refused.replace(Some(refusal));
            said
        })
    }
}

/// A value as the connection binds it: a list on Postgres as its array's
/// text, which the statement casts.
fn param(dialect: Dialect, bound: &Bound) -> Value {
    match &bound.value {
        Value::Array(items) if dialect == Dialect::Postgres && !bound.marks.json => {
            let items: Vec<String> = items
                .iter()
                .map(|item| match item {
                    Value::Null => "NULL".to_owned(),
                    Value::String(text) => {
                        format!("\"{}\"", text.replace('\\', "\\\\").replace('"', "\\\""))
                    }
                    other => other.to_string(),
                })
                .collect();
            Value::String(format!("{{{}}}", items.join(",")))
        }
        value => value.clone(),
    }
}

/// Who asks for a feature of a row: the caller, the reader its audience
/// holds it as (`None` for the system), and the types the policy lets it
/// read.
pub(crate) struct Asking<'a> {
    pub caller: &'a Caller,
    pub reader: Option<Reader>,
    pub may_read: &'a dyn Fn(&str) -> bool,
    /// The caller as the ORM's code reads one: whether it is a member, and
    /// whether it is a share link with nobody signed in (#1360).
    access: Option<AccessCaller>,
}

impl<'a> Asking<'a> {
    pub fn new(caller: &'a Caller, may_read: &'a dyn Fn(&str) -> bool) -> Self {
        let reader = Reader::of(caller);
        let access = reader.as_ref().map(|reader| AccessCaller {
            subject: Some(caller.subject.clone()),
            kind: if reader.link {
                PrincipalKind::Link
            } else if reader.agent {
                PrincipalKind::Agent
            } else {
                PrincipalKind::User
            },
            guest: reader.guest,
            ..AccessCaller::default()
        });
        Asking {
            caller,
            reader,
            may_read,
            access,
        }
    }
}

impl Asking<'_> {
    /// What a reference may point at for the caller: a type the policy
    /// refuses it is none, as one that does not exist is.
    pub fn references(&self, types: &Types) -> Option<RowReferencesDefinition> {
        let mut references = types.features.references.clone()?;
        references.targets.retain(|name, _| (self.may_read)(name));
        Some(references)
    }
}

/// The connection as the ORM's references and files run on it, for one who
/// asks: a row is there for them when it is live, the policy lets them read
/// its type and its audience lets them in.
#[derive(Clone, Copy)]
pub(crate) struct RowsFor<'a, 'c> {
    rows: &'a Rows<'c>,
    types: &'a Types,
    asking: &'a Asking<'a>,
}

impl<'a, 'c> RowsFor<'a, 'c> {
    pub fn new(rows: &'a Rows<'c>, types: &'a Types, asking: &'a Asking<'a>) -> Self {
        RowsFor {
            rows,
            types,
            asking,
        }
    }

    /// The keys of a batch whose rows the caller reads, as the wire holds
    /// them.
    fn read_keys(&self, served: &Served, keys: &[String]) -> Result<Vec<String>, Refusal> {
        let mut db = self.rows.db.borrow_mut();
        let kind = &served.model.key.kind;
        let mut statement = Statement::new(db.dialect());
        let alias = statement.alias();
        let mut held = Vec::with_capacity(keys.len());
        for key in keys {
            // A key of another kind is no row's.
            if let Ok(value) = key_column(kind, key, &served.table.type_name) {
                held.push(statement.key(kind, value));
            }
        }
        if held.is_empty() {
            return Ok(Vec::new());
        }
        let key = format!("{alias}.{}", quote(&served.table.key.column));
        let mut conditions = vec![format!("{key} IN ({})", held.join(", "))];
        conditions.extend(live(served, &alias));
        conditions.extend(admits(
            &mut statement,
            served,
            &alias,
            self.asking.reader.as_ref(),
        )?);
        let found = db.query(
            &format!(
                "SELECT {key} AS key FROM {} AS {alias} WHERE {}",
                quote(&served.table.table),
                conditions.join(" AND ")
            ),
            &statement.params,
        )?;
        found
            .iter()
            .map(|row| {
                key_of(
                    kind,
                    row.get("key").unwrap_or(&Value::Null),
                    &served.table.table,
                )
            })
            .collect()
    }
}

impl RowHost for RowsFor<'_, '_> {
    fn sql(&self) -> Sql {
        sql_of(self.rows.db.borrow().dialect())
    }

    fn tenant_scoped(&self, _table: &str) -> bool {
        false
    }

    fn references(&self) -> Option<&RowReferencesDefinition> {
        self.types.features.references.as_ref()
    }

    async fn query(&self, sql: &str, args: &[Value]) -> Result<Vec<Vec<Value>>, Error> {
        self.rows.asked(|db| db.cells(sql, args))
    }

    async fn execute(&self, sql: &str, args: &[Value]) -> Result<u64, Error> {
        self.rows.asked(|db| db.execute(sql, args))
    }

    fn in_transaction(&self) -> bool {
        // Every feature's request runs in one of the store's.
        true
    }

    async fn visible_keys(&self, table: &str, keys: &[String]) -> Result<HashSet<String>, Error> {
        let mut seen = HashSet::new();
        let Some(served) = self.types.types.get(table) else {
            return Ok(seen);
        };
        if !(self.asking.may_read)(table) {
            return Ok(seen);
        }
        for batch in keys.chunks(KEYS) {
            seen.extend(self.rows.refusing(self.read_keys(served, batch))?);
        }
        Ok(seen)
    }

    async fn sees(&self, table: &str, key: &str) -> Result<bool, Error> {
        let keys = [key.to_owned()];
        Ok(!self.visible_keys(table, &keys).await?.is_empty())
    }

    /// Nothing here: the store holds the row of each change to the caller's
    /// write (`hold_row`) before the change runs through this host.
    async fn require_write(&self, _table: &str, _key: &str) -> Result<(), Error> {
        Ok(())
    }

    fn user(&self) -> Option<&str> {
        let subject = self.asking.caller.subject.as_str();
        uuid_of(subject).map(|_| subject)
    }

    fn subject(&self) -> Option<&str> {
        self.asking
            .reader
            .as_ref()
            .map(|_| self.asking.caller.subject.as_str())
    }

    fn caller(&self) -> Option<&AccessCaller> {
        self.asking.access.as_ref()
    }
}

/// Runs the ORM's work on a connection.
pub(crate) fn run<T>(
    db: &mut Conn,
    work: impl AsyncFnOnce(&Rows<'_>) -> Result<T, Error>,
) -> Result<T, Refusal> {
    let rows = Rows::over(db);
    rows.done(work(&rows))
}

/// What the ORM refuses, as runtime mode refuses it.
pub(crate) fn refusal_of(error: &Error) -> Refusal {
    match error {
        Error::Invalid(message) => Refusal::invalid_argument(message.clone()),
        Error::NotFound(message) => Refusal::not_found(message.clone()),
        // A rule of the declaration's: the code a build's server answers
        // with is the details' `rule`.
        Error::Refused(refused) => {
            let mut details = refused.details.as_object().cloned().unwrap_or_default();
            details.insert("rule".to_owned(), Value::from(refused.code.as_str()));
            Refusal {
                status: refused.status,
                class: ROW_FEATURE_ERROR.to_owned(),
                details: Some(Box::new(details)),
                ..Refusal::new(Code::Vetoed, refused.message.clone())
            }
        }
        other => internal(other.to_string()),
    }
}
