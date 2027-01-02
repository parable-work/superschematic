//! Search across tables on a SQLite file (D155, D186, #615), as the
//! TypeScript runtime's `searchOnSQLite` and `indexOnSQLite` and the Go
//! `crosstable` search there: the index is the same table, its audience a
//! JSON array of ids (D182), and its words an FTS5 table beside it
//! ([`SearchableDefinition::fts`], `search_index_fts`), which the index
//! table's triggers keep in the statement that writes an index row.
//!
//! - The words: the plan's FTS5 expression ([`super::query`], #740), each
//!   term a quoted FTS5 phrase of the words the `unicode61` tokenizer finds
//!   in it (folded to lower case and none stemmed, as Postgres's `simple`
//!   configuration reads them; diacritics removed where the build folds
//!   them), groups `OR` and excluded terms `NOT`, only in the four texts.
//! - The order: bm25 with the weights Postgres gives the title, the body,
//!   the conversation and the files (1, 0.4, 0.2, 0.1), best first, then
//!   the table and the key. A hit's `matched` is the first of the four
//!   texts that holds every word, and its snippet FTS5's of that text.
//! - Access is checked inside the query as on Postgres: the caller's
//!   audience through `json_each` over the index row's copy
//!   ([`audience_conditions`](crate::orm::audience_conditions)), and a
//!   grant's reach by an `EXISTS` back to each table with the conditions
//!   its SQLite repository applies (`Repository::conditions`); a table no
//!   grant reaches is left out.
//! - Embeddings re-rank and are stored on Postgres alone: a search or an
//!   indexing on SQLite that asks for them is refused.
//!
//! Each function runs on the connection it is given, in the caller's
//! transaction, and answers at once, as the SQLite repositories do: an
//! indexing writes, so its caller opens the transaction with
//! `TransactionBehavior::Immediate` (`Database::write`). [`search_routes`]
//! runs a search on a reading connection of the file, off the caller's
//! thread.

use rusqlite::Connection;
use serde_json::{Map, Value};

use super::ranking::{bound, write_index_row};
use super::read::embeddings_refused;
use super::shared::{search_sources_of, source_is_tenant_scoped, text_of};
use super::{
    search_tool_request, Indexed, SearchIndexing, SearchOptions, SearchRequest, SearchResult,
};
use crate::auth::Principal;
use crate::orm::rowfeatures::Sql;
use crate::orm::run::finish as now;
use crate::orm::sqlite::{query_rows, Repositories, SqliteClient, Tables};
use crate::orm::{Definition, Error, Session};

/// Searches every `@searchable` table as `principal` on SQLite (D155,
/// D186), as the Postgres `search_tables` answers: the rows that hold
/// every word of `request.q`, of those `principal` may read, best first,
/// one page of them, and how many there are. A table a caller lacks the
/// permission of (`options.permissions`) is left out, as is every table a
/// caller with grants reaches no row of. `repositories` lend their
/// connection and session; whom they keep to is replaced by the principal.
/// A request's vector is refused as [`Error::Invalid`], and embeddings in
/// the options as [`Error::Definition`].
pub fn search_tables(
    repositories: &Repositories<'_>,
    principal: Option<&Principal>,
    request: &SearchRequest,
    options: &SearchOptions,
) -> Result<SearchResult, Error> {
    now(super::read::search(
        &repositories.sql_host(),
        repositories.definition(),
        principal,
        request,
        options,
    ))
}

/// Builds the index row of the row a `@searchable` declaration's queue
/// names (D155, D186) on `connection`, in the caller's transaction, as the
/// system, which the queue's worker calls for each message: the row read
/// by its key, its conversation's and files' text in their order, and its
/// index row written with the row's access columns, read by the write
/// itself, or deleted for a row that is gone or soft deleted. The index
/// table's triggers write its words into the FTS5 table in the same
/// statement. Embeddings in the options are refused, as
/// [`Error::Definition`].
pub fn index_search(
    connection: &Connection,
    definition: &Definition,
    message: &SearchIndexing,
    options: &SearchOptions,
) -> Result<Indexed, Error> {
    let Some((_, d)) = search_sources_of(definition)
        .into_iter()
        .find(|(name, _)| *name == message.source_table)
    else {
        return Ok(Indexed::Unknown);
    };
    if options.embeddings.is_some() {
        return Err(Error::Definition(embeddings_refused("index_search")));
    }
    let tenant_scoped = source_is_tenant_scoped(definition, &message.source_table, d);
    let written = now(write_index_row(
        &SqliteClient::new(connection, &Session::default(), None),
        Sql::SQLITE,
        d,
        message,
        tenant_scoped,
    ))?;
    Ok(match written {
        Some(_) => Indexed::Indexed,
        None => Indexed::Removed,
    })
}

/// Builds the index row of every row of the database's `@searchable`
/// tables, or of `tables`, as [`index_search`] does one, in key order,
/// `batch` rows a read (500 unless set), on `connection` in the caller's
/// transaction: what a table that became `@searchable` with rows in it
/// needs once. The next page starts after the key as the table holds it.
/// Answers how many rows it indexed.
pub fn reindex_search(
    connection: &Connection,
    definition: &Definition,
    tables: Option<&[String]>,
    batch: Option<u32>,
    options: &SearchOptions,
) -> Result<u64, Error> {
    let batch = batch.unwrap_or(500).max(1);
    let mut count = 0;
    for (table, d) in search_sources_of(definition) {
        if tables.is_some_and(|tables| !tables.iter().any(|t| t == table)) {
            continue;
        }
        let mut after: Option<Value> = None;
        loop {
            let (sql, args) = match &after {
                None => (
                    format!(
                        "SELECT CAST({key} AS TEXT), {key} FROM {table} ORDER BY {key} LIMIT {batch}",
                        key = d.key,
                        table = d.table
                    ),
                    Vec::new(),
                ),
                Some(after) => (
                    format!(
                        "SELECT CAST({key} AS TEXT), {key} FROM {table} WHERE {key} > ?1 ORDER BY {key} LIMIT {batch}",
                        key = d.key,
                        table = d.table
                    ),
                    vec![bound(after.clone())],
                ),
            };
            let rows = query_rows(connection, &sql, &args)?;
            for row in &rows {
                let message = SearchIndexing {
                    source_table: table.to_owned(),
                    source_key: text_of(&row[0]),
                };
                index_search(connection, definition, &message, options)?;
                count += 1;
            }
            if rows.len() < batch as usize {
                break;
            }
            after = rows.last().map(|row| row[1].clone());
        }
    }
    Ok(count)
}

/// Runs a call of the search's MCP tool as `principal` on SQLite: its
/// result, or its refusal, an [`Error::Invalid`] for arguments it cannot
/// read. An agent run calls it as the principal its run token's grant
/// resolves to, so its hits keep to the rows its grants reach and its
/// audience.
pub fn call_search_tool(
    repositories: &Repositories<'_>,
    principal: Option<&Principal>,
    args: &Map<String, Value>,
    options: &SearchOptions,
) -> Result<SearchResult, Error> {
    let request = search_tool_request(args)?;
    search_tables(repositories, principal, &request, options)
}

/// The HTTP search route over these tables.
#[cfg(feature = "server")]
pub type SearchRoutes = super::dispatch::SearchRoutes<Tables>;

/// Serve GET queries under the configured base, defaulting to /api/search.
#[cfg(feature = "server")]
pub fn search_routes(routes: SearchRoutes) -> axum::Router {
    super::dispatch::router(routes)
}

/// Search through the generated MCP endpoint.
pub type SearchTool = super::dispatch::SearchTool<Tables>;

#[cfg(test)]
mod tests {
    use super::super::{fts_query, search_plan};

    #[test]
    fn each_term_with_a_letter_or_a_digit_is_a_quoted_phrase() {
        let fts = |q: &str| fts_query(&search_plan(q));
        assert_eq!(
            fts("walnut 2026 o\"k"),
            Some("\"walnut\" AND \"2026\" AND \"o\" AND \"k\"".to_owned())
        );
        assert_eq!(fts("-- ... walnut"), Some("\"walnut\"".to_owned()));
        assert_eq!(fts("-- ..."), None);
    }
}
