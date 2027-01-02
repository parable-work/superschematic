//! The statements of a search across tables and of an index row's write
//! (D155, D186), over whatever runs them: the repositories of each
//! database, and runtime mode, which reads the same tables over a
//! connection of its own (#1325). Each caller says which rows are in reach,
//! as conditions of an index row `si`, and the ranking, the total, the
//! pages and the snippets hold those rows alone.

use std::collections::BTreeMap;
use std::future::Future;

use serde_json::Value;

use super::shared::{quoted_of, text_of};
use super::{
    clean, snippet_parts, whole, SearchEmbeddings, SearchHit, SearchIndexing, SearchRequest,
    SearchResult, SearchableDefinition, SnippetPart, CLOSE, MAX_LIMIT, MAX_OFFSET, OPEN, RRF_K,
    RRF_WINDOW,
};
use crate::orm::rowfeatures::Sql;
use crate::orm::{Bound, Error, Marks};
use crate::uuid62::{parse_uuid, uuid_to_base62};

/// What runs a search's statements: each row's cells in order as JSON.
pub trait SearchRows {
    /// Runs a statement, a read or a write, and answers its rows.
    fn rows(
        &self,
        sql: &str,
        args: &[Bound],
    ) -> impl Future<Output = Result<Vec<Vec<Value>>, Error>>;
}

/// `ts_rank_cd`'s weights of the classes D, C, B and A.
const WEIGHTS: &str = "'{0.1, 0.2, 0.4, 1}'::real[]";

/// bm25's weights of the FTS5 table's columns: the title, the body, the
/// conversation and the files as Postgres weighs A to D, and none for the
/// row's ref, table and key (D186).
const FTS_WEIGHTS: &str = "1.0, 0.4, 0.2, 0.1, 0.0, 0.0, 0.0";

/// The texts a search matches, the FTS5 table's first four columns, in the
/// order a hit's `matched` names them.
const FTS_TEXTS: [&str; 4] = ["title", "body", "comments", "files"];

/// The FTS5 table a definition with none names.
const FTS: &str = "\"search_index_fts\"";

/// A vector of unit length, the zero vector as itself; a vector that
/// holds a number that is not finite is refused.
pub(super) fn unit(vector: &[f64]) -> Result<Vec<f64>, Error> {
    let mut sum = 0.0;
    for x in vector {
        if !x.is_finite() {
            return Err(Error::Invalid(
                "an embedding holds finite numbers".to_owned(),
            ));
        }
        sum += x * x;
    }
    let norm = sum.sqrt();
    Ok(if norm == 0.0 {
        vec![0.0; vector.len()]
    } else {
        vector.iter().map(|x| x / norm).collect()
    })
}

/// A value bound as it is.
pub fn bound(value: Value) -> Bound {
    Bound {
        value,
        marks: Marks::TEXT,
    }
}

/// Appends `value` to `args` and answers its placeholder on Postgres.
pub fn param(args: &mut Vec<Bound>, value: Value) -> String {
    args.push(bound(value));
    format!("${}", args.len())
}

/// The scope values a search keeps to, each as text and, for a UUID, in its
/// hyphenated database form too.
pub fn scope_forms(scope: &[String]) -> Vec<Value> {
    let mut forms: Vec<Value> = Vec::new();
    for value in scope {
        let mut add = |form: String| {
            let form = Value::String(form);
            if !forms.contains(&form) {
                forms.push(form);
            }
        };
        add(value.clone());
        if let Some(uuid) = parse_uuid(value) {
            add(uuid.hyphenated().to_string());
        }
    }
    forms
}

/// The index a search on Postgres ranks: its table, its weighed document
/// over a row `si`, the text search configuration as SQL, and whether a
/// row names its database too, as the environment's index does.
#[derive(Clone, Copy, Debug)]
pub struct RankedIndex<'a> {
    /// The index's table, quoted.
    pub index: &'a str,
    /// The weighed document.
    pub document: &'a str,
    /// The configuration, as SQL.
    pub regconfig: &'a str,
    /// Whether an index row names its database.
    pub databases: bool,
}

/// What a search on Postgres ranks the rows of its index by.
#[derive(Clone, Debug)]
pub struct RankInput<'a> {
    /// The conditions an index row `si` meets, the words among them, and
    /// what they bind.
    pub conditions: Vec<String>,
    /// The values the conditions and the query bind, in order.
    pub args: Vec<Bound>,
    /// The query as a `tsquery` expression ([`super::postgres_query`]).
    pub query: &'a str,
    /// Whether the vector alone ranks, for a query with no term to hold.
    pub by_vector: bool,
    /// The query's text.
    pub q: &'a str,
    /// The query's embedding, when the request brings one.
    pub vector: Option<&'a [f64]>,
    /// The embeddings to re-rank by.
    pub embeddings: Option<&'a SearchEmbeddings>,
    /// The page.
    pub limit: i64,
    /// Where the page starts.
    pub offset: i64,
}

/// A ranked index row, its key as the index holds it.
#[derive(Clone, Debug, PartialEq, Eq)]
#[allow(missing_docs)]
pub struct RankedRow {
    pub database: Option<String>,
    pub table: String,
    pub key: String,
    pub title: String,
    pub matched: String,
    pub snippet: Vec<SnippetPart>,
    pub place: u64,
}

/// The page a search asks for, its limit and its offset, or the refusal of
/// one a search does not answer.
pub fn page_of(request: &SearchRequest) -> Result<(i64, i64), Error> {
    Ok((
        whole(request.limit, 20, 1, MAX_LIMIT, "limit")?,
        whole(request.offset, 0, 0, MAX_OFFSET, "offset")?,
    ))
}

/// A page of the ranking, how many rows match, and whether embeddings
/// re-ranked the first of them.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
#[allow(missing_docs)]
pub struct RankOutput {
    pub rows: Vec<RankedRow>,
    pub total: u64,
    pub reranked: bool,
}

impl RankOutput {
    /// The page as a search across tables answers it, each key in its wire
    /// form: `uuid` says whether a table's key is a UUID.
    pub fn into_result(self, offset: i64, uuid: impl Fn(&str) -> bool) -> SearchResult {
        let offset = u64::try_from(offset).unwrap_or(0);
        let items: Vec<SearchHit> = self
            .rows
            .into_iter()
            .map(|row| {
                let key = if uuid(&row.table) {
                    parse_uuid(&row.key).map_or(row.key, uuid_to_base62)
                } else {
                    row.key
                };
                SearchHit {
                    table: row.table,
                    key,
                    title: row.title,
                    matched: row.matched,
                    snippet: row.snippet,
                    place: row.place,
                }
            })
            .collect();
        SearchResult {
            more: offset + (items.len() as u64) < self.total,
            items,
            total: self.total,
            reranked: self.reranked,
        }
    }
}

/// Ranks an index's rows on Postgres (D155, #740): the shared query
/// [`search_tables`] and `search_environment` run, so both give
/// the same answers.
pub async fn rank_index<R: SearchRows>(
    rows: &R,
    at: &RankedIndex<'_>,
    mut input: RankInput<'_>,
    what: &str,
) -> Result<RankOutput, Error> {
    let (names, ties, picked, lateral_prefix) = if at.databases {
        (
            "si.database, si.source_table, si.source_key",
            "h.database, h.source_table, h.source_key",
            "p.database, p.source_table, p.source_key",
            "r.database, ",
        )
    } else {
        (
            "si.source_table, si.source_key",
            "h.source_table, h.source_key",
            "p.source_table, p.source_key",
            "",
        )
    };
    let col_offset = usize::from(at.databases);
    let parse_total = |rows: &[Vec<Value>]| -> u64 {
        rows.first()
            .and_then(|row| row.first())
            .map_or(0, |value| match value {
                Value::Number(n) => n.as_u64().unwrap_or(0),
                Value::String(s) => s.parse().unwrap_or(0),
                _ => 0,
            })
    };
    let offset_u64 = u64::try_from(input.offset).unwrap_or(0);

    if input.by_vector {
        let Some(embeddings) = input.embeddings else {
            return Err(Error::Invalid(format!(
                "{what}: a vector needs embeddings, which say its model"
            )));
        };
        let vector = unit(input.vector.unwrap_or_default())?;
        let v = param(
            &mut input.args,
            Value::Array(vector.into_iter().map(Value::from).collect()),
        );
        let m = param(&mut input.args, Value::String(embeddings.model.clone()));
        input.conditions.push("si.embedding IS NOT NULL".to_owned());
        input.conditions.push(format!("si.embedding_model = {m}"));
        input.conditions.push(format!(
            "cardinality(si.embedding) = cardinality({v}::float8[])"
        ));
        let sql = format!(
            "WITH hits AS (
  SELECT {names}, si.title,
    (SELECT sum(a * b) FROM unnest(si.embedding, {v}::float8[]) AS t(a, b)) AS similarity
  FROM {index} AS si
  WHERE {where_}
),
ranked AS (
  SELECT h.*, row_number() OVER (ORDER BY h.similarity DESC, {ties}) AS place FROM hits AS h
)
SELECT c.total, {picked}, p.title, p.place
FROM (SELECT count(*) AS total FROM hits) AS c
LEFT JOIN (SELECT * FROM ranked ORDER BY place LIMIT {limit} OFFSET {offset}) AS p ON TRUE
ORDER BY p.place",
            index = at.index,
            where_ = input.conditions.join(" AND "),
            limit = input.limit,
            offset = input.offset,
        );
        let rows = rows.rows(&sql, &input.args).await?;
        let total = parse_total(&rows);
        let mut out = Vec::new();
        for row in &rows {
            let Some(Value::String(table)) = row.get(1 + col_offset) else {
                continue;
            };
            let database = at
                .databases
                .then(|| text_of(row.get(1).unwrap_or(&Value::Null)));
            let title = text_of(row.get(3 + col_offset).unwrap_or(&Value::Null));
            let snippet = if title.is_empty() {
                Vec::new()
            } else {
                vec![SnippetPart {
                    text: title.clone(),
                    matched: false,
                }]
            };
            out.push(RankedRow {
                database,
                table: table.clone(),
                key: text_of(row.get(2 + col_offset).unwrap_or(&Value::Null)),
                title,
                matched: "title".to_owned(),
                snippet,
                place: offset_u64 + out.len() as u64 + 1,
            });
        }
        return Ok(RankOutput {
            rows: out,
            total,
            reranked: true,
        });
    }

    // The query's embedding, when embeddings are on or the request
    // brings one.
    let mut vector: Option<Vec<f64>> = None;
    let mut model: Option<String> = None;
    if let Some(given) = input.vector {
        let Some(embeddings) = input.embeddings else {
            return Err(Error::Invalid(format!(
                "{what}: a vector needs embeddings, which say its model"
            )));
        };
        vector = Some(unit(given)?);
        model = Some(embeddings.model.clone());
    } else if let Some(embeddings) = input.embeddings {
        // A model that fails leaves the text ranking as it is.
        if let Ok(embedded) = embeddings.embedder.embed(&[input.q.to_owned()]).await {
            if let Some(first) = embedded.into_iter().next().filter(|v| !v.is_empty()) {
                if let Ok(first) = unit(&first) {
                    vector = Some(first);
                    model = Some(embeddings.model.clone());
                }
            }
        }
    }

    let ranked = format!(
        "ranked AS (
  SELECT h.*, row_number() OVER (ORDER BY h.rank DESC, {ties}) AS text_place
  FROM hits AS h
)"
    );
    let mut order = "r.text_place".to_owned();
    let mut fused = String::new();
    let reranked = vector.is_some();
    if let (Some(vector), Some(model)) = (vector, model) {
        let v = param(
            &mut input.args,
            Value::Array(vector.into_iter().map(Value::from).collect()),
        );
        let m = param(&mut input.args, Value::String(model));
        fused = format!(
            ",
scored AS (
  SELECT r.*, CASE WHEN r.text_place <= {RRF_WINDOW} AND r.embedding IS NOT NULL AND r.embedding_model = {m}
    AND cardinality(r.embedding) = cardinality({v}::float8[])
    THEN (SELECT sum(a * b) FROM unnest(r.embedding, {v}::float8[]) AS t(a, b)) END AS similarity
  FROM ranked AS r
),
placed AS (
  SELECT s.*, CASE WHEN s.similarity IS NOT NULL
    THEN row_number() OVER (PARTITION BY s.similarity IS NOT NULL ORDER BY s.similarity DESC, s.text_place) END AS vector_place
  FROM scored AS s
)"
        );
        order = format!(
            "(r.text_place > {RRF_WINDOW}), CASE WHEN r.text_place <= {RRF_WINDOW} THEN 1.0 / ({RRF_K} + r.text_place) + COALESCE(1.0 / ({RRF_K} + r.vector_place), 0) END DESC, r.text_place"
        );
    }
    let headline = format!(
        "'StartSel={OPEN}, StopSel={CLOSE}, MaxWords=24, MinWords=12, ShortWord=0, HighlightAll=false, MaxFragments=0'"
    );
    let matches = |column: &str| {
        format!(
            "to_tsvector({}, COALESCE(p.{column}, '')) @@ q.q",
            at.regconfig
        )
    };
    let (mt, mb, mc, mf) = (
        matches("title"),
        matches("body"),
        matches("comments"),
        matches("files"),
    );
    let from = if fused.is_empty() { "ranked" } else { "placed" };
    let sql = format!(
        "WITH q AS (SELECT {query} AS q),
hits AS (
  SELECT {names}, si.title, si.body, si.comments, si.files, si.embedding, si.embedding_model,
    ts_rank_cd({WEIGHTS}, {document}, q.q) AS rank
  FROM {index} AS si CROSS JOIN q
  WHERE {where_}
),
{ranked}{fused}
SELECT c.total, {picked}, p.title, p.matched,
  ts_headline({regconfig}, p.shown, q.q, {headline}) AS snippet
FROM (SELECT count(*) AS total FROM hits) AS c
CROSS JOIN q
LEFT JOIN LATERAL (
  SELECT {lateral_prefix}r.source_table, r.source_key, r.title, r.ord,
    CASE WHEN {mt} THEN 'title' WHEN {mb} THEN 'body' WHEN {mc} THEN 'comments' WHEN {mf} THEN 'files' ELSE 'title' END AS matched,
    CASE WHEN {mt} THEN p.title WHEN {mb} THEN p.body WHEN {mc} THEN p.comments WHEN {mf} THEN p.files ELSE p.title END AS shown
  FROM (
    SELECT r.*, row_number() OVER (ORDER BY {order}) AS ord
    FROM {from} AS r
    ORDER BY {order}
    LIMIT {limit} OFFSET {offset}
  ) AS r
  CROSS JOIN LATERAL (SELECT r.title, r.body, r.comments, r.files) AS p
) AS p ON TRUE
ORDER BY p.ord",
        query = input.query,
        document = at.document,
        index = at.index,
        regconfig = at.regconfig,
        where_ = input.conditions.join(" AND "),
        limit = input.limit,
        offset = input.offset,
    );
    let rows = rows.rows(&sql, &input.args).await?;
    let total = parse_total(&rows);
    let mut out = Vec::new();
    for row in &rows {
        let Some(Value::String(table)) = row.get(1 + col_offset) else {
            continue;
        };
        let database = at
            .databases
            .then(|| text_of(row.get(1).unwrap_or(&Value::Null)));
        out.push(RankedRow {
            database,
            table: table.clone(),
            key: text_of(row.get(2 + col_offset).unwrap_or(&Value::Null)),
            title: text_of(row.get(3 + col_offset).unwrap_or(&Value::Null)),
            matched: text_of(row.get(4 + col_offset).unwrap_or(&Value::Null)),
            snippet: snippet_parts(&text_of(row.get(5 + col_offset).unwrap_or(&Value::Null))),
            place: offset_u64 + out.len() as u64 + 1,
        });
    }
    Ok(RankOutput {
        rows: out,
        total,
        reranked,
    })
}

fn integer(value: Option<&Value>) -> i64 {
    match value {
        Some(Value::Number(n)) => n.as_i64().unwrap_or(0),
        Some(Value::String(s)) => s.parse().unwrap_or(0),
        _ => 0,
    }
}

/// What a search on SQLite ranks the rows of its index by: the index of
/// `source`, the plan's FTS5 expression ([`super::fts_query`]), and the
/// conditions an index row `si` meets, each value they bind numbered from
/// `?1`.
#[derive(Clone, Debug)]
#[allow(missing_docs)]
pub struct FtsInput<'a> {
    pub source: &'a SearchableDefinition,
    pub phrases: &'a str,
    pub conditions: Vec<String>,
    pub args: Vec<Bound>,
    pub limit: i64,
    pub offset: i64,
}

/// Ranks an index's rows on SQLite (D186) by bm25 over its FTS5 table, and
/// reads the page's matches and snippets.
pub async fn rank_fts<R: SearchRows>(rows: &R, input: FtsInput<'_>) -> Result<RankOutput, Error> {
    let FtsInput {
        source,
        phrases,
        mut conditions,
        mut args,
        limit,
        offset,
    } = input;
    let fts = source.fts.as_deref().unwrap_or(FTS);
    let index = source.index.as_str();
    let all_texts = format!("{{{}}} : ({phrases})", FTS_TEXTS.join(" "));
    args.push(bound(Value::String(all_texts.clone())));
    conditions.push(format!("{fts} MATCH ?{}", args.len()));
    let sql = format!(
        "WITH hits AS (
      SELECT si.source_table, si.source_key, si.title, {fts}.rowid AS fts, bm25({fts}, {FTS_WEIGHTS}) AS rank
      FROM {fts} JOIN {index} AS si ON si.source_table = {fts}.source_table AND si.source_key = {fts}.source_key
      WHERE {where_}
    ),
    ranked AS (
      SELECT h.*, row_number() OVER (ORDER BY h.rank, h.source_table, h.source_key) AS place FROM hits AS h
    )
    SELECT c.total, p.source_table, p.source_key, p.title, p.fts, p.place
    FROM (SELECT count(*) AS total FROM hits) AS c
    LEFT JOIN (SELECT * FROM ranked ORDER BY place LIMIT {limit} OFFSET {offset}) AS p ON 1
    ORDER BY p.place",
        where_ = conditions.join(" AND "),
    );
    let ranked = rows.rows(&sql, &args).await?;
    let total = u64::try_from(integer(ranked.first().and_then(|row| row.first()))).unwrap_or(0);
    let page: Vec<&Vec<Value>> = ranked
        .iter()
        .filter(|row| matches!(row.get(1), Some(Value::String(_))))
        .collect();

    // Where the words matched first, and a snippet of each text, for the
    // page.
    let ids: Vec<i64> = page.iter().map(|row| integer(row.get(4))).collect();
    let mut matched: BTreeMap<i64, usize> = BTreeMap::new();
    let mut snippets: BTreeMap<i64, Vec<Value>> = BTreeMap::new();
    if !ids.is_empty() {
        let among = |from: usize| {
            (0..ids.len())
                .map(|i| format!("?{}", from + i))
                .collect::<Vec<_>>()
                .join(", ")
        };
        let mut texts: Vec<Bound> = Vec::new();
        let mut branches = Vec::new();
        for column in FTS_TEXTS {
            texts.push(bound(Value::String(format!("{column} : ({phrases})"))));
            let at = texts.len();
            texts.extend(ids.iter().map(|id| bound(Value::from(*id))));
            branches.push(format!(
                "SELECT '{column}' AS text, rowid AS fts FROM {fts} WHERE {fts} MATCH ?{at} AND rowid IN ({})",
                among(at + 1)
            ));
        }
        for row in rows.rows(&branches.join(" UNION ALL "), &texts).await? {
            let id = integer(row.get(1));
            let text = text_of(row.first().unwrap_or(&Value::Null));
            let Some(place) = FTS_TEXTS.iter().position(|t| *t == text) else {
                continue;
            };
            let current = matched.entry(id).or_insert(place);
            *current = (*current).min(place);
        }
        let parts: Vec<String> = (0..FTS_TEXTS.len())
            .map(|i| format!("snippet({fts}, {i}, ?2, ?3, '', 24) AS s{i}"))
            .collect();
        let mut read = vec![
            bound(Value::String(all_texts)),
            bound(Value::String(OPEN.to_string())),
            bound(Value::String(CLOSE.to_string())),
        ];
        read.extend(ids.iter().map(|id| bound(Value::from(*id))));
        let sql = format!(
            "SELECT rowid AS fts, {} FROM {fts} WHERE {fts} MATCH ?1 AND rowid IN ({})",
            parts.join(", "),
            among(4)
        );
        for row in rows.rows(&sql, &read).await? {
            snippets.insert(integer(row.first()), row);
        }
    }
    let offset = u64::try_from(offset).unwrap_or(0);
    let out = page
        .iter()
        .zip(&ids)
        .enumerate()
        .map(|(n, (row, id))| {
            let place = matched.get(id).copied().unwrap_or(0);
            let snippet = snippets
                .get(id)
                .and_then(|row| row.get(place + 1))
                .map(text_of)
                .unwrap_or_default();
            RankedRow {
                database: None,
                table: text_of(&row[1]),
                key: text_of(&row[2]),
                title: text_of(&row[3]),
                matched: FTS_TEXTS[place].to_owned(),
                snippet: snippet_parts(&snippet),
                place: offset + n as u64 + 1,
            }
        })
        .collect();
    Ok(RankOutput {
        rows: out,
        total,
        reranked: false,
    })
}

/// An index row as [`write_index_row`] wrote it: its row's key as text, the
/// text that was indexed and its hash, and the model of the embedding it
/// kept, whose text did not change.
#[derive(Clone, Debug, PartialEq, Eq)]
#[allow(missing_docs)]
pub struct IndexRow {
    pub key: String,
    pub text: String,
    pub hash: String,
    pub model: Option<String>,
}

/// Writes the index row of the row `message` names, of the table `d`
/// defines, in the caller's transaction, as the system: the row's title,
/// body, scope, conversation and files' text, and its access columns, read
/// by the write itself. On Postgres the row is read under a share lock, so
/// a change of its audience waits and copies into the row written here; on
/// SQLite the transaction holds the database's one writer. `None` for a row
/// that is gone or soft deleted, whose index row it deletes.
pub async fn write_index_row<R: SearchRows>(
    rows: &R,
    sql: Sql,
    d: &SearchableDefinition,
    message: &SearchIndexing,
    tenant_scoped: bool,
) -> Result<Option<IndexRow>, Error> {
    // A key compares as its column's type, which SQLite reads from the
    // column.
    let sqlite = !sql.locks();
    let key_of = |n: usize| {
        if sqlite {
            format!("${n}")
        } else {
            format!("${n}::{}", d.key_type)
        }
    };
    let text_param = |n: usize| {
        if sqlite {
            format!("${n}")
        } else {
            format!("${n}::text")
        }
    };
    let source_key = if d.uuid {
        parse_uuid(&message.source_key).map_or_else(
            || message.source_key.clone(),
            |uuid| uuid.hyphenated().to_string(),
        )
    } else {
        message.source_key.clone()
    };
    let key_arg = [bound(Value::String(source_key.clone()))];

    let mut columns = vec![d.title.clone()];
    columns.extend(d.body.iter().cloned());
    columns.push(sql.text(&d.key));
    columns.push(match &d.scope {
        Some(scope) => sql.text(scope),
        None => sql.text("NULL"),
    });
    columns.push(match &d.deleted_at {
        Some(at) => format!("{at} IS NOT NULL"),
        None if sqlite => "0".to_owned(),
        None => "FALSE".to_owned(),
    });
    let read = format!(
        "SELECT {} FROM {} WHERE {} = {}{}",
        columns.join(", "),
        d.table,
        d.key,
        key_of(1),
        sql.for_share(),
    );
    let row = rows
        .rows(&sql.statement(&read), &key_arg)
        .await?
        .into_iter()
        .next();
    let body_count = d.body.len();
    let deleted = |row: &Vec<Value>| {
        row.get(body_count + 3)
            .is_some_and(|at| at == &Value::Bool(true) || at.as_i64() == Some(1))
    };
    let Some(row) = row.filter(|row| !deleted(row)) else {
        let delete = format!(
            "DELETE FROM {} WHERE source_table = $1 AND source_key = $2",
            d.index
        );
        let source = [
            bound(Value::String(message.source_table.clone())),
            bound(Value::String(source_key)),
        ];
        rows.rows(&sql.statement(&delete), &source).await?;
        return Ok(None);
    };
    let title = clean(row.first().map(text_of).as_deref()).unwrap_or_default();
    let parts: Vec<String> = row[1..=body_count]
        .iter()
        .filter(|v| !v.is_null())
        .map(text_of)
        .collect();
    let body = clean(Some(&parts.join("\n")));
    let key = text_of(&row[body_count + 1]);
    let scope = row[body_count + 2].clone();

    // The texts of a sub-table's rows joined in an order.
    let joined = |text: &str, table: &str, where_: &str, order: &str| {
        if sqlite {
            format!("SELECT group_concat(text, char(10)) AS text FROM (SELECT {text} AS text FROM {table} WHERE {where_} ORDER BY {order})")
        } else {
            format!("SELECT string_agg({text}, E'\\n' ORDER BY {order}) AS text FROM {table} WHERE {where_}")
        }
    };
    let mut comments = None;
    if let Some(c) = &d.comments {
        let where_ = format!(
            "{} = {} AND {} IN ('posted', 'interrupted') AND {} <> ''",
            c.row,
            key_of(1),
            c.state,
            c.body
        );
        let read = joined(&c.body, &c.table, &where_, &c.order);
        let read = rows.rows(&sql.statement(&read), &key_arg).await?;
        comments = clean(
            read.first()
                .and_then(|row| row.first())
                .and_then(Value::as_str),
        );
    }
    let mut files = None;
    if let Some(f) = &d.files {
        let where_ = format!(
            "{} = {} AND {} = 'ready' AND {} IS NOT NULL",
            f.row,
            key_of(1),
            f.state,
            f.text
        );
        let read = joined(&f.text, &f.table, &where_, &f.text);
        let read = rows.rows(&sql.statement(&read), &key_arg).await?;
        files = clean(
            read.first()
                .and_then(|row| row.first())
                .and_then(Value::as_str),
        );
    }
    let text = [
        Some(title.clone()),
        body.clone(),
        comments.clone(),
        files.clone(),
    ]
    .into_iter()
    .flatten()
    .collect::<Vec<_>>()
    .join("\n");
    let hash = crate::encoding::sha256_hex(&text);
    // The access columns come from the row itself, read by the write.
    let (audience, agents) = match &d.audience {
        Some(a) => (
            format!("s.{}", quoted_of(&a.effective)),
            format!("s.{}", quoted_of(&a.agents)),
        ),
        None if sqlite => ("NULL".to_owned(), "'followRole'".to_owned()),
        None => ("NULL::uuid[]".to_owned(), "'followRole'".to_owned()),
    };
    let (tenant_column, tenant_value) = if tenant_scoped {
        ("\"tenant_id\", ", "s.\"tenant_id\", ")
    } else {
        ("", "")
    };
    let texts: Vec<String> = (1..=7).map(text_param).collect();
    let write = format!(
        "INSERT INTO {index} AS i ({tenant_column}source_table, source_key, title, body, comments, files, scope, audience, agents, text_hash, indexed_at)
       SELECT {tenant_value}{texts}, {audience}, {agents}, {hash}, {now} FROM {table} AS s WHERE s.{key} = {key_value}
       ON CONFLICT ({tenant_column}source_table, source_key) DO UPDATE SET
         title = EXCLUDED.title, body = EXCLUDED.body, comments = EXCLUDED.comments, files = EXCLUDED.files, scope = EXCLUDED.scope,
         audience = EXCLUDED.audience, agents = EXCLUDED.agents, indexed_at = EXCLUDED.indexed_at,
         embedding = CASE WHEN i.text_hash = EXCLUDED.text_hash THEN i.embedding END,
         embedding_model = CASE WHEN i.text_hash = EXCLUDED.text_hash THEN i.embedding_model END,
         text_hash = EXCLUDED.text_hash
       RETURNING embedding_model",
        index = d.index,
        texts = texts.join(", "),
        hash = text_param(8),
        now = sql.now(),
        table = d.table,
        key = d.key,
        key_value = key_of(9),
    );
    let optional = |text: Option<String>| text.map_or(Value::Null, Value::String);
    let args = [
        bound(Value::String(message.source_table.clone())),
        bound(Value::String(key.clone())),
        bound(Value::String(title)),
        bound(optional(body)),
        bound(optional(comments)),
        bound(optional(files)),
        bound(if scope.is_null() {
            Value::Null
        } else {
            Value::String(text_of(&scope))
        }),
        bound(Value::String(hash.clone())),
        bound(Value::String(source_key)),
    ];
    let stored = rows.rows(&sql.statement(&write), &args).await?;
    let model = stored
        .first()
        .and_then(|row| row.first())
        .and_then(Value::as_str)
        .map(str::to_owned);
    Ok(Some(IndexRow {
        key,
        text,
        hash,
        model,
    }))
}
