//! The database of the importers' server on the SQLite file SQLITE_FILE.

use std::sync::Arc;

use api::runtime::orm::sqlite::{rusqlite, Database as Tables};
use api::runtime::orm::Error;
use api::runtime::BoxError;
use rusqlite::types::ValueRef;
use serde_json::{Map, Value};

#[derive(Clone)]
pub struct Database(Arc<Tables>);

fn rows(connection: &rusqlite::Connection, text: &str) -> rusqlite::Result<Vec<Value>> {
    if !text.trim_start().starts_with("SELECT") {
        connection.execute_batch(text)?;
        return Ok(Vec::new());
    }
    let mut statement = connection.prepare(text)?;
    let names: Vec<String> = statement.column_names().into_iter().map(str::to_owned).collect();
    let rows = statement.query_map([], |row| {
        let mut object = Map::new();
        for (at, name) in names.iter().enumerate() {
            let value = match row.get_ref(at)? {
                ValueRef::Null => Value::Null,
                ValueRef::Integer(value) => value.into(),
                ValueRef::Real(value) => value.into(),
                ValueRef::Text(value) | ValueRef::Blob(value) => {
                    String::from_utf8_lossy(value).into()
                }
            };
            object.insert(name.clone(), value);
        }
        Ok(Value::Object(object))
    })?;
    rows.collect()
}

impl Database {
    pub async fn open(create: &str) -> Result<Self, BoxError> {
        let path = std::env::var("SQLITE_FILE")?;
        rusqlite::Connection::open(&path)?.execute_batch(create)?;
        Ok(Self(Arc::new(Tables::open(&path)?)))
    }

    pub fn db(&self) -> Arc<Tables> {
        Arc::clone(&self.0)
    }

    /// Leaves the file to the test.
    pub async fn close(self) -> Result<(), BoxError> {
        Ok(())
    }

    /// The rows of a statement, each an object.
    pub async fn sql(&self, text: &str) -> Result<Value, BoxError> {
        let rows = self.0.write(|connection| Ok::<_, Error>(rows(connection, text)))?;
        Ok(Value::Array(rows?))
    }
}
