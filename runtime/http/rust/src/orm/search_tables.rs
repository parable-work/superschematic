//! Search across tables (D155, D188): one search finds a row of any
//! `@searchable` table, for a UI and for an agent alike, as the TypeScript
//! runtime's `search-tables.ts` ranks, indexes and serves it, with its
//! statements, its ranking and its refusals.
//!
//! The database keeps one index table. Each `@searchable` table's rows have
//! a row each in it: the record's table and key, its title, its body, the
//! text of its conversation (Comments) and its files' extracted text
//! (`@attachments`), its scope, an optional embedding, and its effective
//! audience and agent access (D156). A trigger on the table deletes the
//! index row with its row, and copies a change of the row's audience into
//! it, in the writer's transaction; every write that changes the indexed
//! text enqueues the row on the declaration's queue, whose worker calls
//! [`index_search`]. So a search's access check is never behind the row,
//! and its text is behind it by the queue's drain.
//!
//! [`search_tables`] ranks every table's index rows in one query, so its
//! pages and its total are exact and a row the caller may not read never
//! shows, as a gap or otherwise:
//!
//! - The words: the query is read into a plan ([`query`], #740): quoted
//!   phrases, prefixes (`wal*`), excluded terms (`-oak`) and `OR` between
//!   terms, each term a phrase of the words Postgres's parser finds in it.
//!   A row matches when it holds a term of every group and no excluded
//!   term, in the definition's text search configuration (`simple`, or
//!   `search_unaccent`, which folds diacritics).
//! - The order: `ts_rank_cd` over the row's words, weighed by where each
//!   is (title A, body B, conversation C, files D), then the table and the
//!   key. With an embedding, the first [`RRF_WINDOW`] by text are re-ranked
//!   by reciprocal rank fusion of their text place and their place by
//!   cosine similarity, [`RRF_K`] the engine's constant. A query with no
//!   term to hold that brings a vector ranks by the vector alone: every
//!   index row the caller may read whose embedding is of the model, by
//!   cosine similarity (#740).
//! - Access: the caller's audience is checked on the index row's copied
//!   columns ([`audience_conditions`](super::audience_conditions)). A caller
//!   with grants, a party or an agent run, reaches a table's rows only
//!   through its grants' relation paths, which no copy can hold: for it
//!   each table's rows are kept by an `EXISTS` back to the table, with the
//!   conditions the table's own repository applies for that caller
//!   (`Repository::conditions`). A table no grant reaches is left out.
//! - `scope` is the app's filter: the value of the field each declaration
//!   names as its scope, copied into the index row.
//!
//! Embeddings re-rank through a model provider that embeds (D159,
//! `ModelProvider::embed`): `search_embeddings_of`, on Postgres alone.
//!
//! On a SQLite file ([`sqlite`], D186, #615) the index is the same table,
//! its audience a JSON array (D182), and its words an FTS5 table beside it
//! that the index table's triggers keep: a search matches the plan's FTS5
//! expression and ranks by bm25 with the weights Postgres gives
//! the title, the body, the conversation and the files, as the TypeScript
//! `searchOnSQLite` and the Go `crosstable` do. Embeddings are refused
//! there.

use std::collections::BTreeMap;
use std::sync::Arc;

use async_trait::async_trait;
use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};

use super::Error;
use crate::BoxError;

/// An `@audience` table's resolved columns, quoted.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[allow(missing_docs)]
pub struct SearchAudience {
    pub effective: String,
    pub agents: String,
    /// Whether [`crate::share::MEMBERS_PRINCIPAL`] among `effective`'s ids is
    /// everyone (#1360).
    #[serde(default)]
    pub members: bool,
    /// Whether the table's rows may be public, a null `effective` (#1360).
    #[serde(default)]
    pub public: bool,
    /// Whether a share link may open a row of the table (#1360).
    #[serde(default)]
    pub links: bool,
}

/// What a null list and the id of every member mean for `caller` in the
/// index rows of `d`'s table: its `members`, `public` and `links`, and
/// whether its rows are open whatever they hold. A table with no audience
/// holds a null list, which is open to a guest too, as its own rows are.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub(crate) fn index_kind(
    caller: &super::AccessCaller,
    d: &SearchableDefinition,
) -> (bool, bool, bool, bool) {
    match &d.audience {
        Some(a) => (a.members, a.public, a.links, false),
        None => (false, false, false, caller.guest),
    }
}

/// The conditions that keep the index rows of `tables` to those `caller`
/// may read, on the index's copy of each row's audience. One index holds
/// the rows of many tables, and what a null list and the id of every member
/// mean is the table's to say (#1360): tables that say alike share a
/// condition, and where they do not, `table_in` writes which rows are a
/// kind's and the kinds are joined by OR. A share link with nobody signed in
/// has the rows of tables with `links` alone.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub(crate) fn index_conditions<'t>(
    definition: &super::Definition,
    caller: &super::AccessCaller,
    tables: impl IntoIterator<Item = (&'t str, &'t SearchableDefinition)>,
    args: &mut Vec<super::Bound>,
    table_in: impl Fn(&[&'t str], &mut Vec<super::Bound>) -> String,
) -> Result<Vec<String>, super::Error> {
    let mut kinds: std::collections::BTreeMap<_, Vec<&'t str>> = std::collections::BTreeMap::new();
    for (table, d) in tables {
        kinds.entry(index_kind(caller, d)).or_default().push(table);
    }
    if caller.is_link() {
        kinds.retain(|(_, _, links, _), _| *links);
    }
    if kinds.is_empty() {
        return Ok(vec![definition.clauses.never.clone()]);
    }
    // Every table searched is one kind's, which a link's alone need not be.
    let one = kinds.len() == 1 && !caller.is_link();
    let mut branches = Vec::with_capacity(kinds.len());
    for ((members, public, links, open), tables) in kinds {
        let mut conditions = if open {
            Vec::new()
        } else {
            super::audience_conditions(
                definition,
                &super::Audience {
                    effective: "si.audience".to_owned(),
                    agents: "si.agents".to_owned(),
                    members,
                    public,
                    links,
                    ..super::Audience::default()
                },
                caller,
                args,
                false,
            )?
        };
        if one {
            return Ok(conditions);
        }
        conditions.insert(0, table_in(&tables, args));
        branches.push(format!("({})", conditions.join(" AND ")));
    }
    Ok(vec![format!("({})", branches.join(" OR "))])
}

/// A table's Comments messages, whose posted bodies an index row holds.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[allow(missing_docs)]
pub struct SearchComments {
    pub table: String,
    pub row: String,
    pub body: String,
    pub state: String,
    pub order: String,
}

/// A table's files, whose extracted text an index row holds.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[allow(missing_docs)]
pub struct SearchFiles {
    pub table: String,
    pub row: String,
    pub text: String,
    pub state: String,
}

/// A `@searchable` table's index as its definition carries it (D155): the
/// index table, quoted, and the expression of an index row's weighed
/// words over it as `si`; the table, its key column and the key's SQL
/// type, and whether its wire form is base62; the columns an index row's
/// title, body and scope are of, a RichText field's in the body being the
/// expression of its document's plain text (#1348); a soft-deleting
/// table's `deleted_at`; an `@audience` table's resolved columns; and the
/// sub-tables whose text it holds.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase")]
#[allow(missing_docs)]
pub struct SearchableDefinition {
    pub index: String,
    pub document: String,
    /// The indexing queue woken on writes to this table (D155, #604).
    #[serde(default)]
    pub queue: Option<String>,
    pub table: String,
    pub key: String,
    pub key_type: String,
    #[serde(default)]
    pub uuid: bool,
    pub title: String,
    #[serde(default)]
    pub body: Vec<String>,
    #[serde(default)]
    pub scope: Option<String>,
    #[serde(default)]
    pub deleted_at: Option<String>,
    #[serde(default)]
    pub audience: Option<SearchAudience>,
    #[serde(default)]
    pub comments: Option<SearchComments>,
    #[serde(default)]
    pub files: Option<SearchFiles>,
    /// The FTS5 table the index's words are in, on SQLite (D186); none on
    /// Postgres, whose `document` weighs them.
    #[serde(default)]
    pub fts: Option<String>,
    /// The text search configuration the index's words are in on
    /// Postgres, `simple` when none; `search_unaccent` folds diacritics
    /// (#740).
    #[serde(default)]
    pub config: Option<String>,
    /// Whether this table and its search index rows are tenant-scoped (#923).
    #[serde(default)]
    pub tenant_scoped: bool,
}

/// A search.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct SearchRequest {
    /// The query (#740): words and quoted phrases a row holds each of,
    /// prefixes (`wal*`), excluded terms (`-oak`) and `OR` between terms.
    pub q: String,
    /// Only these tables, by type name; every `@searchable` table the
    /// caller may read when absent.
    pub tables: Option<Vec<String>>,
    /// Only rows whose scope is one of these values.
    pub scope: Option<Vec<String>>,
    /// At most this many hits (20 unless set, at most 100) after `offset`
    /// (at most 10000).
    pub limit: Option<i64>,
    pub offset: Option<i64>,
    /// A query embedding, of [`SearchEmbeddings::model`], which re-ranks
    /// the first hits; the options' embeddings compute one when absent.
    pub vector: Option<Vec<f64>>,
}

/// A part of a snippet: text, which a match is marked in.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct SnippetPart {
    /// The text.
    pub text: String,
    /// A match of the words.
    #[serde(default, rename = "match", skip_serializing_if = "std::ops::Not::not")]
    pub matched: bool,
}

/// One hit.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct SearchHit {
    /// The row's table, by type name.
    pub table: String,
    /// The row's key in its wire form.
    pub key: String,
    /// The row's title.
    pub title: String,
    /// Where the words matched first: title, body, comments or files.
    pub matched: String,
    /// A few words around the matches of that text, each match marked.
    pub snippet: Vec<SnippetPart>,
    /// Its place in the whole ranking, from 1.
    pub place: u64,
}

/// A page of hits.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct SearchResult {
    /// The hits.
    pub items: Vec<SearchHit>,
    /// How many rows match, of those the caller may read.
    pub total: u64,
    /// Whether rows follow the page.
    pub more: bool,
    /// Whether embeddings re-ranked the first hits.
    pub reranked: bool,
}

/// What embeds texts: a model provider that embeds (D159), or a test's
/// stand-in.
#[async_trait]
pub trait Embedder: Send + Sync {
    /// One vector per text, in order.
    async fn embed(&self, texts: &[String]) -> Result<Vec<Vec<f64>>, BoxError>;
}

/// The embeddings a search re-ranks by and [`index_search`] computes: a
/// model's name, which an index row records with its embedding, and what
/// embeds texts. Off unless given: no index row is embedded and no search
/// re-ranked.
#[derive(Clone)]
pub struct SearchEmbeddings {
    /// The model's name.
    pub model: String,
    /// What embeds.
    pub embedder: Arc<dyn Embedder>,
    /// The most characters of a row's text it embeds; 8000 unless set.
    pub max_chars: Option<usize>,
}

impl std::fmt::Debug for SearchEmbeddings {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("SearchEmbeddings")
            .field("model", &self.model)
            .field("max_chars", &self.max_chars)
            .finish_non_exhaustive()
    }
}

/// What a search and its indexing take beside the repositories.
#[derive(Clone, Debug, Default)]
pub struct SearchOptions {
    /// The permission each table's rows need, by type name: a caller
    /// without it finds none of them.
    pub permissions: BTreeMap<String, String>,
    /// Embeddings, off unless set.
    pub embeddings: Option<SearchEmbeddings>,
}

/// A message of a `@searchable` declaration's queue: a row to index again.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SearchIndexing {
    /// The row's table type.
    pub source_table: String,
    /// The row's key, as text.
    pub source_key: String,
}

/// What [`index_search`] or `index_environment_search` did.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Indexed {
    /// It wrote the row's index row.
    Indexed,
    /// The row is gone or soft deleted, and its index row with it.
    Removed,
    /// It copied a grant's reach into the environment's search index (#740).
    Grant,
    /// The table is no `@searchable` table of the database.
    Unknown,
}

/// Reciprocal rank fusion's constant and window, the ones the engine's
/// Search used (D16) until the engine went (D103, #587).
pub const RRF_K: u32 = 60;
pub const RRF_WINDOW: u32 = 200;
/// The most words of a query that count.
pub const MAX_SEARCH_WORDS: usize = 16;
const MAX_WORD: usize = 200;
/// The most characters of each of an index row's texts.
pub const MAX_INDEXED_TEXT: usize = 262_144;
const MAX_LIMIT: i64 = 100;
const MAX_OFFSET: i64 = 10_000;
/// The marks a snippet's matches are between, which indexed text never
/// holds.
const OPEN: char = '\u{2}';
const CLOSE: char = '\u{3}';
fn is_mark(c: char) -> bool {
    matches!(c, '\u{0}' | OPEN | CLOSE)
}

/// The words of a query that count: its runs of characters that are not
/// white space, the first [`MAX_SEARCH_WORDS`], each at most 200
/// characters.
pub fn search_words(q: &str) -> Vec<String> {
    q.split(char::is_whitespace)
        .map(|word| word.chars().filter(|c| !is_mark(*c)).collect::<String>())
        .filter(|word| !word.is_empty())
        .take(MAX_SEARCH_WORDS)
        .map(|word| word.chars().take(MAX_WORD).collect())
        .collect()
}

#[cfg(any(feature = "postgres", feature = "sqlite"))]
fn whole_for(
    caller: &str,
    value: Option<i64>,
    fallback: i64,
    min: i64,
    max: i64,
    what: &str,
) -> Result<i64, Error> {
    match value {
        None => Ok(fallback),
        Some(value) if (min..=max).contains(&value) => Ok(value),
        Some(value) => Err(Error::Invalid(format!(
            "{caller}: {what} is a whole number from {min} to {max}, not {value}"
        ))),
    }
}

#[cfg(any(feature = "postgres", feature = "sqlite"))]
fn whole(value: Option<i64>, fallback: i64, min: i64, max: i64, what: &str) -> Result<i64, Error> {
    whole_for("search_tables", value, fallback, min, max, what)
}

/// A snippet's parts, from `ts_headline`'s or FTS5's `snippet` text with
/// the marks around each match.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
fn snippet_parts(text: &str) -> Vec<SnippetPart> {
    let mut parts = Vec::new();
    let mut rest = text;
    while !rest.is_empty() {
        let Some(open) = rest.find(OPEN) else {
            parts.push(SnippetPart {
                text: rest.to_owned(),
                matched: false,
            });
            break;
        };
        if open > 0 {
            parts.push(SnippetPart {
                text: rest[..open].to_owned(),
                matched: false,
            });
        }
        let after = open + OPEN.len_utf8();
        let close = rest[after..].find(CLOSE).map(|i| i + after);
        let end = close.unwrap_or(rest.len());
        if end > after {
            parts.push(SnippetPart {
                text: rest[after..end].to_owned(),
                matched: true,
            });
        }
        rest = match close {
            Some(close) => &rest[close + CLOSE.len_utf8()..],
            None => "",
        };
    }
    parts
}

/// An index row's text: its marks made spaces, at most
/// [`MAX_INDEXED_TEXT`] characters, none when it is blank.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
fn clean(text: Option<&str>) -> Option<String> {
    let text = text?;
    let out: String = text
        .chars()
        .map(|c| if is_mark(c) { ' ' } else { c })
        .take(MAX_INDEXED_TEXT)
        .collect();
    (!out.trim().is_empty()).then_some(out)
}

#[cfg(any(feature = "postgres", feature = "sqlite"))]
fn hex_sha256(text: &str) -> String {
    aws_lc_rs::digest::digest(&aws_lc_rs::digest::SHA256, text.as_bytes())
        .as_ref()
        .iter()
        .map(|byte| format!("{byte:02x}"))
        .collect()
}

/// Search as an MCP tool (D155): what `tools/list` answers of it.
pub fn search_mcp_tool() -> Value {
    json!({
        "name": "search",
        "title": "Search",
        "description": "Finds the rows of every searchable table that hold all the given words, best first, of those the caller may read: each hit names its table and key, with its title and a snippet.",
        "inputSchema": {
            "type": "object",
            "additionalProperties": false,
            "required": ["q"],
            "properties": {
                "q": { "type": "string", "minLength": 1, "description": "The words to find; a row matches when it holds every one." },
                "tables": { "type": "array", "items": { "type": "string" }, "description": "Only these tables, by name." },
                "scope": { "type": "array", "items": { "type": "string" }, "description": "Only rows in this scope, the app's filter: a workspace or a project." },
                "limit": { "type": "integer", "minimum": 1, "maximum": MAX_LIMIT, "description": "At most this many hits; 20 unless set." },
                "offset": { "type": "integer", "minimum": 0, "maximum": MAX_OFFSET, "description": "Hits to skip, for the next page." }
            }
        },
        "annotations": { "readOnlyHint": true, "idempotentHint": true }
    })
}

/// The search a call of [`search_mcp_tool`] asks for, or the refusal of
/// arguments it cannot read.
pub fn search_tool_request(args: &Map<String, Value>) -> Result<SearchRequest, Error> {
    let Some(Value::String(q)) = args.get("q") else {
        return Err(Error::Invalid("q is required".to_owned()));
    };
    let strings = |value: Option<&Value>| -> Option<Vec<String>> {
        match value? {
            Value::Array(items) => Some(
                items
                    .iter()
                    .filter_map(Value::as_str)
                    .map(str::to_owned)
                    .collect(),
            ),
            Value::String(one) => Some(vec![one.clone()]),
            _ => None,
        }
    };
    let number = |name: &str| -> Result<Option<i64>, Error> {
        match args.get(name) {
            Some(Value::Number(n)) => match n.as_i64() {
                Some(n) => Ok(Some(n)),
                None => Err(Error::Invalid(format!(
                    "search_tables: {name} is a whole number, not {n}"
                ))),
            },
            _ => Ok(None),
        }
    };
    Ok(SearchRequest {
        q: q.clone(),
        tables: strings(args.get("tables")),
        scope: strings(args.get("scope")),
        limit: number("limit")?,
        offset: number("offset")?,
        vector: None,
    })
}

#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub use shared::*;

/// Search across tables on a SQLite file (D186, #615).
#[cfg(feature = "sqlite")]
pub mod sqlite;

/// One search index per environment (#740): cross-database search and worker
/// copy helpers on Postgres, plus the definition and MCP tool types.
pub mod environment;
pub use environment::*;

/// The statements of a search and of an index row's write, over whatever
/// runs them.
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub mod ranking;

pub mod query;
pub use query::{fts_query, postgres_query, search_plan, SearchPlan, SearchTerm, MAX_QUERY_TERMS};

#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod shared {
    #[cfg(feature = "server")]
    use http::request::Parts;
    use serde_json::Value;

    #[cfg(feature = "server")]
    use super::SearchRequest;
    use super::SearchableDefinition;
    use crate::orm::Definition;
    #[cfg(feature = "server")]
    use crate::ApiError;

    /// The `@searchable` tables of `definition`, by type name, in the
    /// definition's order.
    pub fn search_sources_of(definition: &Definition) -> Vec<(&str, &SearchableDefinition)> {
        definition
            .tables
            .iter()
            .filter_map(|t| t.searchable.as_ref().map(|s| (t.name.as_str(), s)))
            .collect()
    }

    pub(super) fn source_is_tenant_scoped(
        definition: &Definition,
        table: &str,
        d: &SearchableDefinition,
    ) -> bool {
        d.tenant_scoped || definition.table(table).is_ok_and(|t| t.tenant_scoped)
    }

    pub(super) fn text_of(value: &Value) -> String {
        match value {
            Value::String(text) => text.clone(),
            Value::Null => String::new(),
            other => other.to_string(),
        }
    }

    /// A qualified column's own name.
    pub(super) fn quoted_of(column: &str) -> &str {
        column.rsplit('.').next().unwrap_or(column)
    }

    #[cfg(feature = "server")]
    fn decode(text: &str) -> String {
        let bytes = text.as_bytes();
        let mut out = Vec::with_capacity(bytes.len());
        let mut i = 0;
        while i < bytes.len() {
            match bytes[i] {
                b'+' => out.push(b' '),
                b'%' if i + 2 < bytes.len() => {
                    match text
                        .get(i + 1..i + 3)
                        .and_then(|h| u8::from_str_radix(h, 16).ok())
                    {
                        Some(byte) => {
                            out.push(byte);
                            i += 2;
                        }
                        None => out.push(b'%'),
                    }
                }
                other => out.push(other),
            }
            i += 1;
        }
        String::from_utf8_lossy(&out).into_owned()
    }

    #[cfg(feature = "server")]
    pub(super) fn query_pairs(parts: &Parts) -> Vec<(String, String)> {
        parts
            .uri
            .query()
            .unwrap_or_default()
            .split('&')
            .filter(|pair| !pair.is_empty())
            .map(|pair| {
                let (name, value) = pair.split_once('=').unwrap_or((pair, ""));
                (decode(name), decode(value))
            })
            .collect()
    }

    /// The search a request of the route asks for:
    /// `?q&tables&scope&limit&offset`, a list comma-separated or
    /// repeated; a 400 for a number it cannot read.
    #[cfg(feature = "server")]
    pub(super) fn request_of(parts: &Parts) -> Result<SearchRequest, ApiError> {
        let pairs = query_pairs(parts);
        let list = |name: &str| -> Vec<String> {
            pairs
                .iter()
                .filter(|(n, _)| n == name)
                .flat_map(|(_, v)| v.split(',').map(str::to_owned).collect::<Vec<_>>())
                .filter(|v| !v.is_empty())
                .collect()
        };
        let number = |name: &str| -> Result<Option<i64>, ApiError> {
            let Some((_, value)) = pairs.iter().find(|(n, _)| n == name) else {
                return Ok(None);
            };
            value.parse::<i64>().map(Some).map_err(|_| {
                ApiError::bad_request(format!(
                    "search_tables: {name} is a whole number, not {value}"
                ))
            })
        };
        let tables = list("tables");
        let scope = list("scope");
        Ok(SearchRequest {
            q: pairs
                .iter()
                .find(|(n, _)| n == "q")
                .map(|(_, v)| v.clone())
                .unwrap_or_default(),
            tables: (!tables.is_empty()).then_some(tables),
            scope: (!scope.is_empty()).then_some(scope),
            limit: number("limit")?,
            offset: number("offset")?,
            vector: None,
        })
    }
}

#[cfg(feature = "postgres")]
pub use pg::*;

#[cfg(feature = "postgres")]
mod pg {
    use std::sync::Arc;

    #[cfg(feature = "server")]
    use axum::extract::{Request, State};
    #[cfg(feature = "server")]
    use axum::response::{IntoResponse, Response};
    #[cfg(feature = "server")]
    use axum::routing::any;
    #[cfg(feature = "server")]
    use axum::{Json, Router};
    use deadpool_postgres::GenericClient;
    #[cfg(feature = "server")]
    use http::{Method, StatusCode};
    use serde_json::{json, Map, Value};

    use super::super::postgres::{
        apply_tenant_local, begin_in_tenant, commit, query_rows, tenant_to_set, Repositories,
        Tables,
    };
    use super::super::{rowfeatures::Sql, AccessCaller, Bound, Definition, Error, Session};
    use super::ranking::{
        bound, page_of, param, rank_index, scope_forms, unit, write_index_row, IndexRow, RankInput,
        RankedIndex, SearchRows,
    };
    #[cfg(feature = "server")]
    use super::shared::request_of;
    use super::shared::{source_is_tenant_scoped, text_of};
    use super::*;
    #[cfg(feature = "server")]
    use crate::auth::Authenticator;
    use crate::auth::Principal;
    use crate::providers::{ModelEmbedRequest, ModelProvider};
    #[cfg(feature = "server")]
    use crate::response::error_response;
    use crate::tenancy::TenantContext;
    use crate::ApiError;

    /// A Postgres client as a search's statements run on it.
    pub(super) struct PgRows<'a, C>(pub &'a C);

    impl<C: GenericClient + Sync> SearchRows for PgRows<'_, C> {
        async fn rows(&self, sql: &str, args: &[Bound]) -> Result<Vec<Vec<Value>>, Error> {
            query_rows(self.0, sql, args).await
        }
    }

    /// Searches every `@searchable` table as `principal` (D155): the rows
    /// that hold every word of `request.q`, of those `principal` may read,
    /// best first, one page of them, and how many there are. A table a
    /// caller lacks the permission of (`options.permissions`) is left out,
    /// as is every table a caller with grants reaches no row of.
    /// `repositories` lend their client and session; whom they keep to is
    /// replaced by the principal.
    pub async fn search_tables<C: GenericClient + Sync>(
        repositories: &Repositories<'_, C>,
        principal: Option<&Principal>,
        request: &SearchRequest,
        options: &SearchOptions,
    ) -> Result<SearchResult, Error> {
        let (limit, offset) = page_of(request)?;
        let plan = search_plan(&request.q);
        // A query with no term to hold matches nothing, unless a vector
        // ranks it.
        if plan.all.is_empty() && request.vector.is_none() {
            return Ok(SearchResult::default());
        }
        let definition = repositories.definition();
        let caller = AccessCaller::of(principal);
        let db = Repositories::new(repositories.client(), definition)?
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
                    Some(permission) => {
                        principal.is_some_and(|p| p.permissions.contains(permission))
                    }
                    None => true,
                }
            })
            .collect();
        let Some((_, first)) = sources.first() else {
            return Ok(SearchResult::default());
        };
        let (index, document) = (first.index.clone(), first.document.clone());
        let regconfig = format!(
            "'{}'::regconfig",
            first.config.as_deref().unwrap_or("simple")
        );

        let mut args: Vec<Bound> = Vec::new();
        let by_vector = plan.all.is_empty();
        let query = postgres_query(&plan, &regconfig, &mut |value| {
            param(&mut args, Value::String(value))
        });
        let mut conditions = if !by_vector {
            vec![format!("{document} @@ q.q")]
        } else if plan.none.is_empty() {
            Vec::new()
        } else {
            vec![format!("NOT ({document} @@ ({query}))")]
        };
        // The tables: for a caller with grants, each through its
        // repository's conditions for that caller, an EXISTS back to its
        // rows.
        if caller.grants.is_none() {
            let names = sources.iter().map(|(t, _)| Value::from(*t)).collect();
            let p = param(&mut args, Value::Array(names));
            conditions.push(format!("si.source_table = ANY({p}::text[])"));
        } else {
            let mut branches = Vec::new();
            for (table, d) in &sources {
                let kept = db.table(table)?.conditions(&mut args)?;
                if kept.len() == 1 && kept[0] == "FALSE" {
                    continue;
                }
                let name = param(&mut args, Value::from(*table));
                let mut all = vec![format!(
                    "{}.{} = si.source_key::{}",
                    d.table, d.key, d.key_type
                )];
                all.extend(kept);
                branches.push(format!(
                    "(si.source_table = {name} AND EXISTS (SELECT 1 FROM {} WHERE {}))",
                    d.table,
                    all.join(" AND ")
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
                let names = tables.iter().map(|table| Value::from(*table)).collect();
                let p = param(args, Value::Array(names));
                format!("si.source_table = ANY({p}::text[])")
            },
        )?);
        if let Some(scope) = &request.scope {
            let p = param(&mut args, Value::Array(scope_forms(scope)));
            conditions.push(format!("si.scope = ANY({p}::text[])"));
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
            // Row-level security holds the index rows to the tenant the
            // transaction names, and this read may be its first statement.
            apply_tenant_local(repositories.client(), repositories.session()).await?;
        }
        let ranked = rank_index(
            &PgRows(repositories.client()),
            &RankedIndex {
                index: &index,
                document: &document,
                regconfig: &regconfig,
                databases: false,
            },
            RankInput {
                conditions,
                args,
                query: &query,
                by_vector,
                q: &request.q,
                vector: request.vector.as_deref(),
                embeddings: options.embeddings.as_ref(),
                limit,
                offset,
            },
            "search_tables",
        )
        .await?;
        Ok(ranked.into_result(offset, |table| {
            all.iter().any(|(name, d)| *name == table && d.uuid)
        }))
    }

    /// Has `tx`'s statements read and write every tenant's rows, as the
    /// system does, where row-level security holds the source's. When `tx`
    /// is a savepoint, that lasts until the caller's transaction ends, as
    /// `Repositories::as_system`'s does.
    pub(super) async fn index_as_system<C: GenericClient + Sync>(
        tx: &C,
        tenant_scoped: bool,
    ) -> Result<(), Error> {
        if !tenant_scoped {
            return Ok(());
        }
        let system = Session {
            system_bypass: true,
            ..Session::default()
        };
        apply_tenant_local(tx, &system).await
    }

    /// Builds the index row of the row a `@searchable` declaration's queue
    /// names (D155), as the system, which its worker calls for each
    /// message: the row's title, body, scope, conversation and files'
    /// text, and its access columns, read under a share lock of the row in
    /// a transaction of `client`'s, so a change of its audience waits for
    /// it and copies into the row it writes. A row that is gone, or soft
    /// deleted, has its index row deleted. With embeddings on, a row whose
    /// text changed is embedded after the transaction, and its embedding
    /// stored only while its text is still what was embedded; a model that
    /// fails is the error.
    pub async fn index_search<C: GenericClient + Sync>(
        client: &mut C,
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
        let failed =
            |err: &tokio_postgres::Error| super::super::postgres::failure("index_search", err);
        let tenant_scoped = source_is_tenant_scoped(definition, &message.source_table, d);
        let tx = client.transaction().await.map_err(|err| failed(&err))?;
        index_as_system(&tx, tenant_scoped).await?;
        let written =
            write_index_row(&PgRows(&tx), Sql::POSTGRES, d, message, tenant_scoped).await?;
        tx.commit().await.map_err(|err| failed(&err))?;
        let Some(IndexRow {
            key,
            text,
            hash,
            model,
        }) = written
        else {
            return Ok(Indexed::Removed);
        };
        if let Some(embeddings) = &options.embeddings {
            if model.as_deref() != Some(embeddings.model.as_str()) {
                let shown: String = text
                    .chars()
                    .take(embeddings.max_chars.unwrap_or(8000))
                    .collect();
                let vectors = embeddings.embedder.embed(&[shown]).await.map_err(|err| {
                    Error::Database(format!("index_search: the model failed: {err}"))
                })?;
                if let Some(vector) = vectors.into_iter().next().filter(|v| !v.is_empty()) {
                    let vector = unit(&vector)?;
                    let sql = format!(
                        "UPDATE {} SET embedding = $3::float8[], embedding_model = $4 WHERE source_table = $1 AND source_key = $2 AND text_hash = $5",
                        d.index
                    );
                    let args = [
                        bound(Value::String(message.source_table.clone())),
                        bound(Value::String(key)),
                        bound(Value::Array(vector.into_iter().map(Value::from).collect())),
                        bound(Value::String(embeddings.model.clone())),
                        bound(Value::String(hash)),
                    ];
                    let tx = client.transaction().await.map_err(|err| failed(&err))?;
                    index_as_system(&tx, tenant_scoped).await?;
                    query_rows(&tx, &sql, &args).await?;
                    tx.commit().await.map_err(|err| failed(&err))?;
                }
            }
        }
        Ok(Indexed::Indexed)
    }

    /// Builds the index row of every row of the database's `@searchable`
    /// tables, or of `tables`, as [`index_search`] does one, in key order,
    /// `batch` rows a read (500 unless set): what a table that became
    /// `@searchable` with rows in it needs once, and what a change of
    /// embeddings' model needs. Answers how many rows it indexed.
    pub async fn reindex_search<C: GenericClient + Sync>(
        client: &mut C,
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
            let mut after: Option<String> = None;
            loop {
                let (sql, args) = match &after {
                    None => (
                        format!("SELECT {key}::text FROM {table} ORDER BY {key} LIMIT {batch}", key = d.key, table = d.table),
                        Vec::new(),
                    ),
                    Some(after) => (
                        format!(
                            "SELECT {key}::text FROM {table} WHERE {key} > $1::{key_type} ORDER BY {key} LIMIT {batch}",
                            key = d.key,
                            table = d.table,
                            key_type = d.key_type
                        ),
                        vec![bound(Value::String(after.clone()))],
                    ),
                };
                let failed = |err: &tokio_postgres::Error| {
                    super::super::postgres::failure("reindex_search", err)
                };
                let tx = client.transaction().await.map_err(|err| failed(&err))?;
                index_as_system(&tx, source_is_tenant_scoped(definition, table, d)).await?;
                let rows = query_rows(&tx, &sql, &args).await?;
                tx.commit().await.map_err(|err| failed(&err))?;
                for row in &rows {
                    let message = SearchIndexing {
                        source_table: table.to_owned(),
                        source_key: text_of(&row[0]),
                    };
                    index_search(client, definition, &message, options).await?;
                    count += 1;
                }
                if rows.len() < batch as usize {
                    break;
                }
                after = rows.last().map(|row| text_of(&row[0]));
            }
        }
        Ok(count)
    }

    /// What embeds through a model provider (D159) under a model.
    struct ProviderEmbedder {
        provider: Arc<dyn ModelProvider>,
        model: String,
    }

    #[async_trait]
    impl Embedder for ProviderEmbedder {
        async fn embed(&self, texts: &[String]) -> Result<Vec<Vec<f64>>, BoxError> {
            let request = ModelEmbedRequest {
                model: Some(self.model.clone()),
                texts: texts.to_vec(),
            };
            match self.provider.embed(&request).await? {
                Some(embedding) => Ok(embedding.vectors),
                None => Err("the model provider does not embed".into()),
            }
        }
    }

    /// Search's embeddings over a model provider (D159) that embeds, under
    /// `model`: it asks the provider to embed no text first, and refuses
    /// one that answers it embeds nothing, as the TypeScript
    /// `searchEmbeddingsOf` refuses a provider with no `embed`.
    pub async fn search_embeddings_of(
        provider: Arc<dyn ModelProvider>,
        model: &str,
        max_chars: Option<usize>,
    ) -> Result<SearchEmbeddings, Error> {
        let probe = ModelEmbedRequest {
            model: Some(model.to_owned()),
            texts: Vec::new(),
        };
        match provider.embed(&probe).await {
            Ok(Some(_)) => {}
            Ok(None) => {
                return Err(Error::Invalid(
                    "search_embeddings_of: the model provider does not embed".to_owned(),
                ))
            }
            Err(err) => {
                return Err(Error::Invalid(format!(
                    "search_embeddings_of: the model provider failed: {err}"
                )))
            }
        }
        Ok(SearchEmbeddings {
            model: model.to_owned(),
            embedder: Arc::new(ProviderEmbedder {
                provider,
                model: model.to_owned(),
            }),
            max_chars,
        })
    }

    /// What [`search_routes`] serves from.
    #[cfg(feature = "server")]
    #[derive(Clone)]
    pub struct SearchRoutes {
        /// The database's pool and definition.
        pub tables: Tables,
        /// Establishes the caller of a search: a session's user, a key's,
        /// a grant's party or agent run (`access::GrantAuthenticator`).
        pub authenticator: Arc<dyn Authenticator>,
        /// The path the route is at; `/api/search` unless set.
        pub base: Option<String>,
        /// The permissions each table's rows need, and embeddings.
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

    /// The search route (D155), as a router the app merges into its own:
    /// `GET {base}?q&tables&scope&limit&offset`, the caller's search as
    /// `{ data: SearchResult }`; 401 with no caller, 400 for a request it
    /// cannot read, 405 for another method. A tenant's tables are searched
    /// in the tenant the request resolved (#923), and 403 with none.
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
        match answer(&routes, request).await {
            Ok(response) => response,
            Err(err) => error_response(err),
        }
    }

    #[cfg(feature = "server")]
    async fn answer(routes: &SearchRoutes, request: Request) -> Result<Response, ApiError> {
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
        let definition = routes.tables.definition()?;
        let mut client = routes.tables.pool().get().await.map_err(|err| {
            tracing::error!(error = %err, "database unreachable");
            ApiError::service_unavailable("The database is temporarily unavailable")
        })?;
        let resolved = crate::tenancy::tenant_of(&parts.extensions);
        let result = search_in(
            &mut client,
            definition,
            resolved.as_ref(),
            &principal,
            &request,
            &routes.options,
        )
        .await?;
        Ok((StatusCode::OK, Json(json!({ "data": result }))).into_response())
    }

    /// [`search_tables`] for a request, in `tenant`, the one it resolved: a
    /// tenant's index is read in a transaction that names it (#923), and
    /// not at all with no tenant ([`Error::NoTenant`]).
    async fn search_in(
        client: &mut deadpool_postgres::Client,
        definition: &Definition,
        tenant: Option<&TenantContext>,
        principal: &Principal,
        request: &SearchRequest,
        options: &SearchOptions,
    ) -> Result<SearchResult, Error> {
        let Some(tenant) = tenant_to_set(definition, tenant) else {
            let repositories = Repositories::new(&*client, definition)?;
            return search_tables(&repositories, Some(principal), request, options).await;
        };
        let tx = begin_in_tenant(client, tenant).await?;
        let repositories = Repositories::new(&tx, definition)?.with_tenant(tenant.clone());
        let result = search_tables(&repositories, Some(principal), request, options).await?;
        commit(tx).await?;
        Ok(result)
    }

    /// Runs a call of [`search_mcp_tool`] as `principal`: its result, or
    /// its refusal, an [`Error::Invalid`] for arguments it cannot read. An
    /// agent run calls it as the principal its run token's grant resolves
    /// to, so its hits keep to the rows its grants reach and its audience.
    pub async fn call_search_tool<C: GenericClient + Sync>(
        repositories: &Repositories<'_, C>,
        principal: Option<&Principal>,
        args: &Map<String, Value>,
        options: &SearchOptions,
    ) -> Result<SearchResult, Error> {
        let request = search_tool_request(args)?;
        search_tables(repositories, principal, &request, options).await
    }

    /// Search as a tool of a generated router's MCP endpoint (#617):
    /// [`search_mcp_tool`], each call run as the endpoint's caller over the
    /// database's repositories, in the task's tenant (#923), which the tenant
    /// layer sets for the endpoint's request; a tenant's tables are not
    /// searched with none.
    #[derive(Clone)]
    pub struct SearchTool {
        /// The database's pool and definition.
        pub tables: Tables,
        /// The permissions each table's rows need, and embeddings.
        pub options: SearchOptions,
    }

    #[async_trait::async_trait]
    impl crate::mcp::EndpointTool for SearchTool {
        fn tool(&self) -> crate::mcp::Tool {
            serde_json::from_value(search_mcp_tool()).expect("the search tool is a tool")
        }

        async fn call(
            &self,
            principal: &Principal,
            arguments: &Map<String, Value>,
        ) -> Result<crate::mcp::CallOutcome, crate::mcp::ToolError> {
            let failed =
                |err: &dyn std::fmt::Display| crate::mcp::ToolError::Failed(err.to_string().into());
            let definition = self.tables.definition().map_err(|err| failed(&err))?;
            let mut client = self.tables.pool().get().await.map_err(|err| failed(&err))?;
            let current = crate::tenancy::current_tenant();
            let found = async {
                let request = search_tool_request(arguments)?;
                search_in(
                    &mut client,
                    definition,
                    current.as_ref(),
                    principal,
                    &request,
                    &self.options,
                )
                .await
            };
            match found.await {
                Ok(result) => Ok(crate::mcp::CallOutcome::Result(json!(result))),
                Err(Error::Invalid(message)) => Ok(crate::mcp::CallOutcome::Problem(
                    crate::response::problem_body(&ApiError::bad_request(message), None),
                )),
                Err(err) => Err(failed(&err)),
            }
        }
    }
}

#[cfg(test)]
mod tests {
    #[cfg(feature = "postgres")]
    use super::ranking::unit;
    use super::*;

    #[test]
    fn the_words_are_the_runs_that_are_not_white_space() {
        assert_eq!(search_words("  walnut \t sink\n"), vec!["walnut", "sink"]);
        assert_eq!(search_words("a\u{2}b"), vec!["ab"]);
        assert_eq!(search_words(&"w ".repeat(40)).len(), MAX_SEARCH_WORDS);
        assert!(search_words("   ").is_empty());
    }

    #[cfg(feature = "postgres")]
    #[test]
    fn a_snippet_marks_each_match() {
        let parts = snippet_parts("A \u{2}walnut\u{3} desk");
        assert_eq!(
            parts,
            vec![
                SnippetPart {
                    text: "A ".to_owned(),
                    matched: false
                },
                SnippetPart {
                    text: "walnut".to_owned(),
                    matched: true
                },
                SnippetPart {
                    text: " desk".to_owned(),
                    matched: false
                },
            ]
        );
        assert_eq!(
            serde_json::to_value(&parts[1]).unwrap(),
            json!({ "text": "walnut", "match": true })
        );
    }

    #[cfg(feature = "postgres")]
    #[test]
    fn an_index_row_holds_no_mark_and_no_blank() {
        assert_eq!(clean(Some("a\u{0}b")), Some("a b".to_owned()));
        assert_eq!(clean(Some("  ")), None);
        assert_eq!(clean(None), None);
        assert_eq!(unit(&[3.0, 4.0]).unwrap(), vec![0.6, 0.8]);
        assert_eq!(unit(&[0.0, 0.0]).unwrap(), vec![0.0, 0.0]);
        assert!(unit(&[f64::NAN]).is_err());
    }

    #[test]
    fn a_tool_call_reads_its_arguments() {
        let args = json!({ "q": "walnut", "tables": ["Unit"], "scope": "p1", "limit": 5 });
        let request = search_tool_request(args.as_object().unwrap()).unwrap();
        assert_eq!(request.tables, Some(vec!["Unit".to_owned()]));
        assert_eq!(request.scope, Some(vec!["p1".to_owned()]));
        assert_eq!(request.limit, Some(5));
        assert!(search_tool_request(&Map::new()).is_err());
    }
}
