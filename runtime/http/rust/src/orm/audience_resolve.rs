//! An audience resolved through a queue (D156, #734). The TypeScript
//! runtime's `audience-resolve.ts`.
//!
//! A table whose `@audience` names a queue resolves its rows that inherit
//! from a parent after the parent's write commits: the parent's trigger
//! enqueues the table and the parent's key on the queue, and the queue's
//! worker hands each message to [`resolve_audience`]. It resolves the
//! parent's rows of the table a batch at a time, each batch one statement
//! of its own, in key order, as the system: each row is updated with no
//! change, so its own trigger reads its audience from the parent again.
//! Until the worker has run, a read of such a row keeps to the audience it
//! had. A retry resolves the rows again from the first, which changes
//! nothing of a row already resolved.
//!
//! A message names no tenant, so on Postgres each batch runs past the row
//! policies of a database with tenants (#1360): held to them its worker
//! would resolve no row, and a parent made private would leave its rows
//! open.
//!
//! On Postgres over a client of the pool, and on a SQLite file through
//! [`sqlite::resolve_audience`], each batch a write of the file of its own,
//! so the file's other writes run between two batches. A table's
//! definition carries the statement in its dialect's words; on SQLite its
//! `RETURNING` answers a row for each row the batch resolved, every one the
//! same as Postgres's one row, so the first is read.

use serde::{Deserialize, Serialize};

#[cfg(feature = "postgres")]
use super::postgres::{apply_tenant_local, commit, failure};
#[cfg(feature = "postgres")]
use super::Session;
use super::{Definition, Error};

/// How many rows one statement of [`resolve_audience`] resolves.
pub const AUDIENCE_RESOLVE_BATCH: i64 = 500;

/// A message of an `@audience` queue: the table whose rows inherit, by its
/// type's name, and the parent row's key as text.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct AudienceResolving {
    pub child_table: String,
    pub parent_key: String,
}

/// The statement of `definition` that resolves a batch of `message`'s
/// table, refusing a batch of no rows and a table whose `@audience` names
/// no queue.
fn statement_of<'d>(
    definition: &'d Definition,
    message: &AudienceResolving,
    batch: i64,
) -> Result<&'d str, Error> {
    if batch < 1 {
        return Err(Error::Invalid(format!(
            "resolve_audience: the batch is {batch}, and it is a whole number of rows, one or more"
        )));
    }
    definition
        .tables
        .iter()
        .find(|table| table.name == message.child_table)
        .and_then(|table| table.audience.as_ref())
        .and_then(|audience| audience.resolve.as_deref())
        .ok_or_else(|| {
            Error::Definition(format!(
                "resolve_audience: {} is no table of the definition whose @audience names a queue",
                message.child_table
            ))
        })
}

/// Resolves again the rows of `message`'s table that inherit from its
/// parent, [`AUDIENCE_RESOLVE_BATCH`] at a time in key order, and answers
/// how many it resolved: what a worker of an `@audience` queue runs for
/// each message. A table of `definition` whose `@audience` names no queue,
/// or none of its tables, is [`Error::Definition`].
///
/// It takes the client itself, whose transactions are its own: what lets a
/// batch past the tenants' policies ends with the batch, and never reaches
/// a caller's statements.
#[cfg(feature = "postgres")]
pub async fn resolve_audience(
    client: &mut deadpool_postgres::Client,
    definition: &Definition,
    message: &AudienceResolving,
) -> Result<u64, Error> {
    resolve_audience_in(client, definition, message, AUDIENCE_RESOLVE_BATCH).await
}

/// [`resolve_audience`] with `batch` rows to a statement.
#[cfg(feature = "postgres")]
pub async fn resolve_audience_in(
    client: &mut deadpool_postgres::Client,
    definition: &Definition,
    message: &AudienceResolving,
    batch: i64,
) -> Result<u64, Error> {
    let statement = statement_of(definition, message, batch)?;
    let mut after: Option<String> = None;
    let mut resolved: u64 = 0;
    let system = Session::default().with_system_bypass(true);
    loop {
        let tx = client
            .transaction()
            .await
            .map_err(|err| failure("BEGIN", &err))?;
        apply_tenant_local(&tx, &system).await?;
        let row = tx
            .query_one(statement, &[&message.parent_key, &after, &batch])
            .await
            .map_err(|err| {
                failure(
                    &format!("resolve the audience of {}", message.child_table),
                    &err,
                )
            })?;
        commit(tx).await?;
        let n: i64 = row.get("resolved");
        let last: Option<String> = row.get("last");
        resolved += u64::try_from(n).unwrap_or(0);
        match last {
            Some(last) if n > 0 => after = Some(last),
            _ => return Ok(resolved),
        }
    }
}

/// The audience's resolving on a SQLite file (#734).
#[cfg(feature = "sqlite")]
pub mod sqlite {
    use std::sync::Arc;

    use rusqlite::{Connection, OptionalExtension};

    use super::{statement_of, AudienceResolving, AUDIENCE_RESOLVE_BATCH};
    use crate::orm::sqlite::{failure, Database};
    use crate::orm::{Definition, Error};

    /// Resolves one batch of `message`'s rows on `connection`, in the
    /// caller's transaction: the `batch` rows after `after` in key order,
    /// or the first when it is `None`. It answers how many it resolved and
    /// the batch's last key as text, `None` once no row is left.
    pub fn resolve_audience_batch(
        connection: &Connection,
        definition: &Definition,
        message: &AudienceResolving,
        after: Option<&str>,
        batch: i64,
    ) -> Result<(u64, Option<String>), Error> {
        let statement = statement_of(definition, message, batch)?;
        let row = connection
            .query_row(
                statement,
                rusqlite::params![message.parent_key, after, batch],
                |row| Ok((row.get::<_, i64>(0)?, row.get::<_, Option<String>>(1)?)),
            )
            .optional()
            .map_err(|err| {
                failure(
                    &format!("resolve the audience of {}", message.child_table),
                    &err,
                )
            })?;
        Ok(match row {
            Some((n, last)) if n > 0 => (u64::try_from(n).unwrap_or(0), last),
            _ => (0, None),
        })
    }

    /// Resolves again the rows of `message`'s table that inherit from its
    /// parent on the file, [`AUDIENCE_RESOLVE_BATCH`] at a time in key
    /// order, each batch a write of its own, and answers how many it
    /// resolved: what a worker of an `@audience` queue runs for each
    /// message on SQLite.
    pub async fn resolve_audience(
        database: &Arc<Database>,
        definition: &'static Definition,
        message: &AudienceResolving,
    ) -> Result<u64, Error> {
        resolve_audience_in(database, definition, message, AUDIENCE_RESOLVE_BATCH).await
    }

    /// [`resolve_audience`] with `batch` rows to a statement.
    pub async fn resolve_audience_in(
        database: &Arc<Database>,
        definition: &'static Definition,
        message: &AudienceResolving,
        batch: i64,
    ) -> Result<u64, Error> {
        statement_of(definition, message, batch)?;
        let mut after: Option<String> = None;
        let mut resolved: u64 = 0;
        loop {
            let (message, from) = (message.clone(), after.clone());
            let (n, last) = database
                .write_async(move |connection| {
                    resolve_audience_batch(connection, definition, &message, from.as_deref(), batch)
                })
                .await?;
            resolved += n;
            match last {
                Some(last) if n > 0 => after = Some(last),
                _ => return Ok(resolved),
            }
        }
    }

    #[cfg(test)]
    mod tests {
        use std::sync::Arc;

        use super::*;

        /// The statement sqlutil.AudienceResolveSQLiteSQL writes for a page
        /// in a folder.
        const RESOLVE: &str = "WITH next AS (SELECT id AS k FROM page WHERE folder_id = ?1 AND audience = 'inherit' AND (?2 IS NULL OR id > ?2) ORDER BY 1 LIMIT ?3) \
            UPDATE page SET audience = audience WHERE id IN (SELECT k FROM next) \
            RETURNING (SELECT count(*) FROM next) AS resolved, (SELECT CAST(k AS TEXT) FROM next ORDER BY k DESC LIMIT 1) AS last";

        fn definition() -> &'static Definition {
            let clauses = serde_json::json!({
                "eq": "%s = ?%d", "ne": "%s IS DISTINCT FROM ?%d", "gt": "%s > ?%d", "gte": "%s >= ?%d",
                "lt": "%s < ?%d", "lte": "%s <= ?%d", "ilike": "%s LIKE ?%d ESCAPE '\\'", "in": "%s IN (%s)",
                "noneOf": "(%s IN (%s)) IS NOT TRUE", "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
                "search": "%s LIKE ?%d ESCAPE '\\'", "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
                "set": "%s = ?%d", "setNull": "%s = NULL", "pageKey": "page_key.%s", "placeholder": "?%d",
                "default": "", "or": " OR ", "group": "(%s)", "where": " WHERE ", "and": " AND ",
                "orderBy": " ORDER BY ", "orderTerm": "%s %s", "limit": " LIMIT %d", "offset": " OFFSET %d",
                "changed": "(%s) IS DISTINCT FROM (%s)", "never": "FALSE", "null": "NULL"
            });
            let table = |name: &str, table: &str, audience: serde_json::Value| {
                serde_json::json!({
                    "name": name, "table": table, "key": "id",
                    "columns": [{"name": "id", "column": "id", "field": "id", "qualified": format!("{table}.id"), "key": true, "required": true}],
                    "statements": {},
                    "audience": audience
                })
            };
            let json = serde_json::json!({
                "dialect": "sqlite",
                "clauses": clauses,
                "defaultLimit": 100,
                "tables": [
                    table("Folder", "folder", serde_json::json!({"effective": "folder.effective_audience", "agents": "folder.effective_agents"})),
                    table("Page", "page", serde_json::json!({"effective": "page.effective_audience", "agents": "page.effective_agents", "resolve": RESOLVE})),
                ]
            });
            Box::leak(Box::new(
                Definition::parse(&json.to_string()).expect("the definition"),
            ))
        }

        /// A file whose pages count the updates each takes, seven of them
        /// inheriting from f1, one private, and one in another folder.
        fn file() -> (std::path::PathBuf, Arc<Database>) {
            let path = std::env::temp_dir().join(format!(
                "superschematic-audience-resolve-{}-{}.sqlite",
                std::process::id(),
                uuid::Uuid::new_v4().simple()
            ));
            let setup = Connection::open(&path).expect("create the file");
            setup
                .execute_batch(
                    "CREATE TABLE page (id TEXT PRIMARY KEY, folder_id TEXT, audience TEXT NOT NULL, updates INTEGER NOT NULL DEFAULT 0);
                     CREATE TRIGGER page_updates AFTER UPDATE OF audience ON page FOR EACH ROW
                     BEGIN UPDATE page SET updates = updates + 1 WHERE id = NEW.id; END;
                     INSERT INTO page (id, folder_id, audience) VALUES
                       ('p1', 'f1', 'inherit'), ('p2', 'f1', 'inherit'), ('p3', 'f1', 'private'),
                       ('p4', 'f1', 'inherit'), ('p5', 'f1', 'inherit'), ('p6', 'f1', 'inherit'),
                       ('p7', 'f1', 'inherit'), ('p8', 'f1', 'inherit'), ('p9', 'f2', 'inherit');",
                )
                .expect("the pages");
            drop(setup);
            let database = Arc::new(Database::open(&path).expect("open the file"));
            (path, database)
        }

        fn message(child_table: &str, parent_key: &str) -> AudienceResolving {
            AudienceResolving {
                child_table: child_table.to_owned(),
                parent_key: parent_key.to_owned(),
            }
        }

        #[tokio::test]
        async fn resolves_a_parents_rows_a_batch_a_write_until_none_is_left() {
            let (path, database) = file();
            let definition = definition();
            let resolved = resolve_audience_in(&database, definition, &message("Page", "f1"), 3)
                .await
                .expect("resolve");
            assert_eq!(resolved, 7);
            let updates: Vec<(String, i64)> = database
                .read(|connection| {
                    let mut statement = connection
                        .prepare("SELECT id, updates FROM page ORDER BY id")
                        .map_err(|err| failure("read", &err))?;
                    let rows = statement
                        .query_map([], |row| Ok((row.get(0)?, row.get(1)?)))
                        .map_err(|err| failure("read", &err))?;
                    rows.collect::<Result<Vec<_>, _>>()
                        .map_err(|err| failure("read", &err))
                })
                .expect("the pages");
            let want: Vec<(String, i64)> = [1, 1, 0, 1, 1, 1, 1, 1, 0]
                .iter()
                .enumerate()
                .map(|(i, n)| (format!("p{}", i + 1), *n))
                .collect();
            assert_eq!(updates, want);
            // A batch past the last row resolves none, and answers no key.
            let none = database
                .write(|connection| {
                    resolve_audience_batch(
                        connection,
                        definition,
                        &message("Page", "f1"),
                        Some("p8"),
                        3,
                    )
                })
                .expect("the batch past the last");
            assert_eq!(none, (0, None));
            let first = database
                .write(|connection| {
                    resolve_audience_batch(connection, definition, &message("Page", "f1"), None, 3)
                })
                .expect("the first batch");
            assert_eq!(first, (3, Some("p4".to_owned())));
            drop(database);
            let _ = std::fs::remove_file(path);
        }

        #[tokio::test]
        async fn refuses_a_table_that_names_no_queue_and_a_batch_of_no_rows() {
            let (path, database) = file();
            let definition = definition();
            for (child, batch, want) in [
                (
                    "Folder",
                    3,
                    "Folder is no table of the definition whose @audience names a queue",
                ),
                ("Note", 3, "Note is no table"),
                ("Page", 0, "the batch is 0"),
            ] {
                let err = resolve_audience_in(&database, definition, &message(child, "f1"), batch)
                    .await
                    .expect_err("a refusal");
                assert!(err.to_string().contains(want), "{err}");
            }
            drop(database);
            let _ = std::fs::remove_file(path);
        }
    }
}
