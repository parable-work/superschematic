//! The probe's database, on a SQLite file.

use std::collections::BTreeMap;

use superschematic_http_runtime::orm::sqlite::rusqlite::{types::Value, Connection};

fn open(url: &str) -> Connection {
    let connection = Connection::open(url.trim_start_matches("sqlite:")).expect("the file");
    let patience = std::time::Duration::from_secs(10);
    connection.busy_timeout(patience).expect("the timeout");
    connection
}

pub async fn run(url: &str, statements: &str) {
    open(url).execute_batch(statements).expect("the statements");
}

pub async fn query(url: &str, sql: &str) -> Vec<BTreeMap<String, Option<String>>> {
    let connection = open(url);
    let mut statement = connection.prepare(sql).expect("the query");
    let columns: Vec<String> = statement
        .column_names()
        .iter()
        .map(|name| (*name).to_owned())
        .collect();
    let rows = statement
        .query_map([], |row| {
            let mut out = BTreeMap::new();
            for (i, column) in columns.iter().enumerate() {
                let value = match row.get::<_, Value>(i)? {
                    Value::Null | Value::Blob(_) => None,
                    Value::Integer(value) => Some(value.to_string()),
                    Value::Real(value) => Some(value.to_string()),
                    Value::Text(value) => Some(value),
                };
                out.insert(column.clone(), value);
            }
            Ok(out)
        })
        .expect("the rows");
    rows.collect::<Result<_, _>>().expect("a row")
}
