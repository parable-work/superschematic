//! The probe's database, on Postgres.

use std::collections::BTreeMap;

use superschematic_http_runtime::postgres::{connect, tokio_postgres::SimpleQueryMessage};
use superschematic_http_runtime::stackconfig::Database;

pub async fn run(url: &str, statements: &str) {
    query(url, statements).await;
}

pub async fn query(url: &str, sql: &str) -> Vec<BTreeMap<String, Option<String>>> {
    let pool = connect(&Database::Url(url.to_owned())).expect("the pool");
    let client = pool.get().await.expect("a connection");
    let messages = client.simple_query(sql).await.expect("the statements");
    let rows = messages.iter().filter_map(|message| match message {
        SimpleQueryMessage::Row(row) => Some(row),
        _ => None,
    });
    rows.map(|row| {
        let columns = row.columns().iter().enumerate();
        columns
            .map(|(i, column)| (column.name().to_owned(), row.get(i).map(str::to_owned)))
            .collect()
    })
    .collect()
}
