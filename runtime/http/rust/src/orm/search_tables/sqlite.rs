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

use std::sync::Arc;

#[cfg(feature = "server")]
use axum::extract::{Request, State};
#[cfg(feature = "server")]
use axum::response::{IntoResponse, Response};
#[cfg(feature = "server")]
use axum::routing::any;
#[cfg(feature = "server")]
use axum::{Json, Router};
#[cfg(feature = "server")]
use http::{Method, StatusCode};
use rusqlite::Connection;
use serde_json::{json, Map, Value};

use super::ranking::{bound, page_of, rank_fts, write_index_row, FtsInput, SearchRows};
#[cfg(feature = "server")]
use super::shared::request_of;
use super::shared::{search_sources_of, source_is_tenant_scoped, text_of};
use super::{
    fts_query, search_plan, search_tool_request, Indexed, SearchIndexing, SearchOptions,
    SearchRequest, SearchResult, SearchableDefinition,
};
#[cfg(feature = "server")]
use crate::auth::Authenticator;
use crate::auth::Principal;
use crate::orm::rowfeatures::sqlite::now;
use crate::orm::rowfeatures::Sql;
use crate::orm::sqlite::{query_rows, Repositories, Tables};
use crate::orm::{AccessCaller, Bound, Definition, Error};
#[cfg(feature = "server")]
use crate::response::error_response;
use crate::uuid62::parse_uuid;
use crate::ApiError;

/// The refusal of embeddings on SQLite.
fn embeddings_refused(what: &str) -> String {
    format!("{what}: embeddings re-rank and are stored on Postgres alone; a search on SQLite and D1 ranks by its words (D186)")
}

/// Appends `value` to `args` and answers its placeholder.
fn param(args: &mut Vec<Bound>, value: Value) -> String {
    args.push(bound(value));
    format!("?{}", args.len())
}

/// A SQLite connection as a search's statements run on it, each traced
/// where the session asks.
struct SqliteRows<'a>(&'a Connection);

impl SearchRows for SqliteRows<'_> {
    async fn rows(&self, sql: &str, args: &[Bound]) -> Result<Vec<Vec<Value>>, Error> {
        query_rows(self.0, sql, args)
    }
}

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
    let (limit, offset) = page_of(request)?;
    let plan = search_plan(&request.q);
    // A query with no term to hold matches nothing; a vector, which
    // would rank it, is refused below.
    if plan.all.is_empty() && request.vector.is_none() {
        return Ok(SearchResult::default());
    }
    let definition = repositories.definition();
    let caller = AccessCaller::of(principal);
    let connection = repositories.connection();
    let db = Repositories::new(connection, definition)?
        .with_session(repositories.session().clone())
        .with_access(caller.clone());
    let all = search_sources_of(definition);
    for table in request.tables.iter().flatten() {
        if !all.iter().any(|(name, _)| name == table) {
            return Err(Error::Invalid(format!(
                "search_tables: {table} is no @searchable table"
            )));
        }
    }
    let sources: Vec<(&str, &SearchableDefinition)> = all
        .iter()
        .copied()
        .filter(|(table, _)| {
            if request
                .tables
                .as_ref()
                .is_some_and(|tables| !tables.iter().any(|t| t == table))
            {
                return false;
            }
            match options.permissions.get(*table) {
                Some(permission) => principal.is_some_and(|p| p.permissions.contains(permission)),
                None => true,
            }
        })
        .collect();
    let Some((_, first)) = sources.first() else {
        return Ok(SearchResult::default());
    };
    if request.vector.is_some() {
        return Err(Error::Invalid(embeddings_refused("search_tables")));
    }
    if options.embeddings.is_some() {
        return Err(Error::Definition(embeddings_refused("search_tables")));
    }
    let Some(phrases) = fts_query(&plan) else {
        return Ok(SearchResult::default());
    };
    let mut args: Vec<Bound> = Vec::new();
    let mut conditions = Vec::new();
    // The tables: for a caller with grants, each through its repository's
    // conditions for that caller, an EXISTS back to its rows.
    if caller.grants.is_none() {
        let names: Vec<String> = sources
            .iter()
            .map(|(t, _)| param(&mut args, Value::from(*t)))
            .collect();
        conditions.push(format!("si.source_table IN ({})", names.join(", ")));
    } else {
        let mut branches = Vec::new();
        for (table, d) in &sources {
            let kept = db.table(table)?.conditions(&mut args)?;
            if kept.len() == 1 && kept[0] == "FALSE" {
                continue;
            }
            let name = param(&mut args, Value::from(*table));
            let mut every = vec![format!("{}.{} = si.source_key", d.table, d.key)];
            every.extend(kept);
            branches.push(format!(
                "(si.source_table = {name} AND EXISTS (SELECT 1 FROM {} WHERE {}))",
                d.table,
                every.join(" AND ")
            ));
        }
        if branches.is_empty() {
            return Ok(SearchResult::default());
        }
        conditions.push(format!("({})", branches.join(" OR ")));
    }
    // The caller's audience, on the index row's copy of each row's.
    conditions.extend(super::index_conditions(
        definition,
        &caller,
        sources.iter().copied(),
        &mut args,
        |tables, args| {
            let names: Vec<String> = tables
                .iter()
                .map(|table| param(args, Value::from(*table)))
                .collect();
            format!("si.source_table IN ({})", names.join(", "))
        },
    )?);
    if let Some(scope) = &request.scope {
        let mut forms: Vec<String> = Vec::new();
        for value in scope {
            let mut add = |form: String| {
                if !forms.contains(&form) {
                    forms.push(form);
                }
            };
            add(value.clone());
            if let Some(uuid) = parse_uuid(value) {
                add(uuid.hyphenated().to_string());
            }
        }
        let placeholders: Vec<String> = forms
            .into_iter()
            .map(|form| param(&mut args, Value::String(form)))
            .collect();
        conditions.push(format!("si.scope IN ({})", placeholders.join(", ")));
    }
    if sources
        .iter()
        .any(|(table, d)| source_is_tenant_scoped(definition, table, d))
    {
        if let Some(tc) = repositories.session().tenant.as_ref() {
            let p = param(&mut args, Value::String(tc.tenant_id().to_owned()));
            conditions.push(format!("si.\"tenant_id\" = {p}"));
        } else if !repositories.session().system_bypass {
            return Err(Error::NoTenant(
                "tenant context is required for search_tables".to_owned(),
            ));
        }
    }
    let ranked = now(rank_fts(
        &SqliteRows(connection),
        FtsInput {
            source: first,
            phrases: &phrases,
            conditions,
            args,
            limit,
            offset,
        },
    ))?;
    Ok(ranked.into_result(offset, |table| {
        all.iter().any(|(name, d)| *name == table && d.uuid)
    }))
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
        &SqliteRows(connection),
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

/// What [`search_routes`] serves from: the Postgres `SearchRoutes` over a
/// SQLite file.
#[cfg(feature = "server")]
#[derive(Clone)]
pub struct SearchRoutes {
    /// The file and the database's definition.
    pub tables: Tables,
    /// Establishes the caller of a search: a session's user, a key's, a
    /// grant's party (`access::sqlite::GrantAuthenticator`).
    pub authenticator: Arc<dyn Authenticator>,
    /// The path the route is at; `/api/search` unless set.
    pub base: Option<String>,
    /// The permissions each table's rows need; no embeddings on SQLite.
    pub options: SearchOptions,
}

#[cfg(feature = "server")]
impl SearchRoutes {
    /// The route over `tables`, as `authenticator` establishes each
    /// caller, at `/api/search`.
    pub fn new(tables: Tables, authenticator: Arc<dyn Authenticator>) -> Self {
        Self {
            tables,
            authenticator,
            base: None,
            options: SearchOptions::default(),
        }
    }
}

/// The search route on a SQLite file (D155, #615), the Postgres
/// `search_routes`' path and answers: `GET {base}?q&tables&scope&limit&offset`,
/// the caller's search as `{ data: SearchResult }`; 401 with no caller,
/// 400 for a request it cannot read, 405 for another method. A tenant's
/// tables are searched in the tenant the request resolved (#923), and 403
/// with none.
#[cfg(feature = "server")]
pub fn search_routes(routes: SearchRoutes) -> Router {
    let base = routes
        .base
        .as_deref()
        .unwrap_or("/api/search")
        .trim_end_matches('/')
        .to_owned();
    Router::new()
        .route(&base, any(serve))
        .with_state(Arc::new(routes))
}

#[cfg(feature = "server")]
async fn serve(State(routes): State<Arc<SearchRoutes>>, request: Request) -> Response {
    match answer(routes, request).await {
        Ok(response) => response,
        Err(err) => error_response(err),
    }
}

#[cfg(feature = "server")]
async fn answer(routes: Arc<SearchRoutes>, request: Request) -> Result<Response, ApiError> {
    let (parts, _) = request.into_parts();
    if parts.method != Method::GET {
        return Err(ApiError::method_not_allowed("search is a GET"));
    }
    let Some(principal) =
        crate::auth::person_of_request(routes.authenticator.as_ref(), &parts).await?
    else {
        return Err(ApiError::unauthorized("Authentication required"));
    };
    let request = request_of(&parts)?;
    let tenant = crate::tenancy::tenant_of(&parts.extensions);
    let database = Arc::clone(routes.tables.database());
    let result = database
        .read_async(move |connection| -> Result<SearchResult, ApiError> {
            let mut repositories = Repositories::new(connection, routes.tables.definition()?)?;
            if let Some(tenant) = tenant {
                repositories = repositories.with_tenant(tenant);
            }
            Ok(search_tables(
                &repositories,
                Some(&principal),
                &request,
                &routes.options,
            )?)
        })
        .await?;
    Ok((StatusCode::OK, Json(json!({ "data": result }))).into_response())
}

/// Search as a tool of a generated router's MCP endpoint on a SQLite file
/// (#617, #725), the Postgres `SearchTool`'s: [`search_mcp_tool`], each
/// call run as the endpoint's caller over the file's repositories on a
/// reading connection ([`call_search_tool`]), in the task's tenant (#923),
/// which the tenant layer sets for the endpoint's request; a tenant's
/// tables are not searched with none.
///
/// [`search_mcp_tool`]: super::search_mcp_tool
#[derive(Clone)]
pub struct SearchTool {
    /// The file and the database's definition.
    pub tables: Tables,
    /// The permissions each table's rows need; no embeddings on SQLite.
    pub options: SearchOptions,
}

#[async_trait::async_trait]
impl crate::mcp::EndpointTool for SearchTool {
    fn tool(&self) -> crate::mcp::Tool {
        serde_json::from_value(super::search_mcp_tool()).expect("the search tool is a tool")
    }

    async fn call(
        &self,
        principal: &Principal,
        arguments: &Map<String, Value>,
    ) -> Result<crate::mcp::CallOutcome, crate::mcp::ToolError> {
        let (tables, options) = (self.tables.clone(), self.options.clone());
        let (principal, arguments) = (principal.clone(), arguments.clone());
        let database = Arc::clone(tables.database());
        let tenant = crate::tenancy::current_tenant();
        let searched = database
            .read_async(move |connection| -> Result<SearchResult, Error> {
                let mut repositories = Repositories::new(connection, tables.definition()?)?;
                if let Some(tenant) = tenant {
                    repositories = repositories.with_tenant(tenant);
                }
                call_search_tool(&repositories, Some(&principal), &arguments, &options)
            })
            .await;
        match searched {
            Ok(result) => Ok(crate::mcp::CallOutcome::Result(json!(result))),
            Err(Error::Invalid(message)) => Ok(crate::mcp::CallOutcome::Problem(
                crate::response::problem_body(&ApiError::bad_request(message), None),
            )),
            Err(err) => Err(crate::mcp::ToolError::Failed(err.to_string().into())),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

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
