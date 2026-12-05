//! Declared queries (`@query`, D86) in Rust, on Postgres and SQLite.
//!
//! A types crate's `orm` module embeds each declared query in its
//! [`Definition::queries`] JSON, produced from `sqlutil.QueriesOf` so Rust runs
//! the exact same positional SQL, `:audience` marks (`%A{n}`), dynamic
//! `orderBy` fragments, `returns` (`one`, `optional`, `many`), and keyset
//! `page` (including paged `orderBy`) statements as Go and TypeScript.

use std::collections::BTreeMap;

use serde::Deserialize;
use serde_json::Value;

use super::plan;
use super::{
    audience_conditions, AccessCaller, Audience, Bound, Column, Definition, Dialect, Error, Marks,
    Session, Values,
};

/// One `:tenant(alias)` mark of a declared query (#923), matching
/// `sqlutil.QueryTenantMark`.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct QueryTenantMark {
    /// Table alias named inside `:tenant(alias)`.
    pub alias: String,
    /// Schema type name of the `@tenantScoped` table or view.
    pub table: String,
    /// Qualified tenant column expression (e.g. `"o"."tenant_id"`).
    pub column: String,
    /// Optional projection view probe with `%s` for the `WHERE` clause.
    #[serde(default)]
    pub probe: String,
}

/// One declared query (`@query`, D86) as carried in [`Definition::queries`].
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Query {
    /// The query's name (`categoryTotals`).
    pub name: String,
    /// The statement, a format string: `%s` for an unpaged `orderBy`, `%%` for
    /// a literal `%`, `%A{n}` for `:audience` mark `n`, and `%T{n}` for
    /// `:tenant` mark `n`.
    pub text: String,
    /// Parameters in positional order (`$1` / `?1` first).
    #[serde(default)]
    pub params: Vec<QueryField>,
    /// Result row fields, each reading from its column.
    #[serde(default)]
    pub row: Vec<QueryField>,
    /// Dynamic sort specification, if declared.
    #[serde(default)]
    pub order_by: Option<QueryOrder>,
    /// Keyset paging specification, if declared.
    #[serde(default)]
    pub page: Option<QueryPageDef>,
    /// What a call answers (`many` when omitted, `one`, or `optional`, D95).
    #[serde(default)]
    pub returns: Option<QueryReturns>,
    /// `:audience` marks, indexed by the `n` of `%A{n}` (#735).
    #[serde(default)]
    pub audience: Vec<Audience>,
    /// `:tenant` marks, indexed by the `n` of `%T{n}` (#923).
    #[serde(default)]
    pub tenant: Vec<QueryTenantMark>,
}

/// One parameter or row field of a declared query.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(rename_all = "camelCase")]
#[allow(clippy::struct_excessive_bools)]
pub struct QueryField {
    /// The JSON member name on the params or row struct.
    pub name: String,
    /// The SQL column name (quoted or unquoted) for a row field, or parameter name.
    pub column: String,
    /// JSON or JSONB value (maps, `T[][]`, unions, `Generic.JSON`, `@jsonField`).
    #[serde(default)]
    pub json: bool,
    /// Native list (Postgres array, SQLite JSON array).
    #[serde(default)]
    pub list: bool,
    /// UUID scalar (base62 in Rust types, hyphenated in DB).
    #[serde(default)]
    pub uuid: bool,
    /// `TIMESTAMPTZ` timestamp.
    #[serde(default)]
    pub timestamp: bool,
    /// `DATE` calendar date.
    #[serde(default)]
    pub date: bool,
    /// `TIMESTAMP` wall date-time.
    #[serde(default)]
    pub local_date_time: bool,
    /// 64-bit integer.
    #[serde(default)]
    pub int64: bool,
    /// `NUMERIC` decimal string.
    #[serde(default)]
    pub numeric: bool,
    /// `vector(n)` embedding.
    #[serde(default)]
    pub vector: bool,
    /// `POINT` `{lat, lon}` location.
    #[serde(default)]
    pub point: bool,
    /// `INTERVAL` duration string.
    #[serde(default)]
    pub interval: bool,
    /// Boolean value.
    #[serde(default)]
    pub boolean: bool,
    /// Non-nullable field (`NOT NULL`): a required JSON field binds `null` as JSON `"null"`.
    #[serde(default)]
    pub required: bool,
}

impl QueryField {
    /// Unquoted SQL result column name as returned by the database driver.
    #[must_use]
    pub fn column_key(&self) -> String {
        if let Some(inner) = self
            .column
            .strip_prefix('"')
            .and_then(|s| s.strip_suffix('"'))
        {
            inner.replace("\"\"", "\"")
        } else {
            self.column.clone()
        }
    }

    fn marks(&self, dialect: Dialect) -> Marks {
        match dialect {
            Dialect::Postgres => Marks {
                json: self.json,
                list: self.list,
                uuid: self.uuid,
                timestamp: self.timestamp,
                boolean: self.boolean,
                interval: self.interval,
                numeric: self.numeric,
                binary: false,
            },
            Dialect::Sqlite => Marks {
                // On SQLite, POINT, POINT[] and vector values are stored as JSON text.
                json: self.json || self.point || self.vector,
                list: self.list && !self.point,
                uuid: self.uuid,
                timestamp: self.timestamp,
                boolean: self.boolean,
                interval: self.interval,
                numeric: self.numeric,
                binary: false,
            },
        }
    }

    fn as_column(&self, dialect: Dialect) -> Column {
        let marks = self.marks(dialect);
        Column {
            name: self.name.clone(),
            column: self.column.clone(),
            field: self.name.clone(),
            qualified: self.column.clone(),
            json: marks.json,
            list: marks.list,
            uuid: marks.uuid,
            timestamp: marks.timestamp,
            boolean: marks.boolean,
            interval: marks.interval,
            numeric: marks.numeric,
            ..Column::default()
        }
    }
}

/// Dynamic sort specification of a declared query.
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct QueryOrder {
    /// The params member name that selects the sort order.
    pub param: String,
    /// Fixed `ORDER BY` fragments by enum value (empty for paged queries, whose
    /// options live on [`QueryPageDef::options`]).
    #[serde(default)]
    pub options: BTreeMap<String, String>,
    /// Default enum value when the parameter is optional and unset.
    #[serde(default)]
    pub default: Option<String>,
}

/// One sort option of a paged declared query.
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct QueryPageOrder {
    /// First-page statement (`%d` is `limit + 1`).
    pub first: String,
    /// Page-after-key statement (`%d` is `limit + 1`).
    pub after: String,
    /// Row member names making up the keyset key for this order.
    pub key: Vec<String>,
}

/// Paging specification of a declared query.
#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct QueryPageDef {
    /// First-page statement when no `orderBy` is declared.
    #[serde(default)]
    pub first: String,
    /// Page-after-key statement when no `orderBy` is declared.
    #[serde(default)]
    pub after: String,
    /// Row member names making up the keyset key (or tiebreaker when `options` is set).
    #[serde(default)]
    pub key: Vec<String>,
    /// Per-order `(first, after, key)` options when the paged query also declares `orderBy`.
    #[serde(default)]
    pub options: BTreeMap<String, QueryPageOrder>,
}

/// Cardinality contract of an unpaged declared query (D95).
#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum QueryReturns {
    /// Zero or more rows.
    Many,
    /// Exactly one row (`Error::NotFound` on 0, `Error::TooManyRows` on >1).
    One,
    /// Zero or one row (`None` on 0, `Error::TooManyRows` on >1).
    Optional,
}

/// Options for a paged declared query.
#[derive(Clone, Debug, PartialEq)]
pub struct QueryPageOptions<K> {
    /// The key of the last row of the previous page; `None` reads the first page.
    pub after: Option<K>,
    /// Maximum rows to return; `None` or `Some(0)` uses the ORM's default limit.
    pub limit: Option<u32>,
}

impl<K> Default for QueryPageOptions<K> {
    fn default() -> Self {
        Self {
            after: None,
            limit: None,
        }
    }
}

/// One page of rows returned by a paged declared query, with the cursor key of
/// its last row when more rows follow.
#[derive(Clone, Debug, PartialEq)]
pub struct QueryPage<R, K> {
    /// Rows in this page.
    pub rows: Vec<R>,
    /// Cursor key for the next page, or `None` when no more rows follow.
    pub next: Option<K>,
}

/// Parameter metadata kept alongside a [`Bound`] value for dialect encoding.
#[derive(Clone, Copy, Debug, Default)]
#[allow(dead_code)]
pub(crate) struct ParamMeta {
    pub(crate) vector: bool,
    pub(crate) required: bool,
}

/// A prepared query statement ready to execute on Postgres or SQLite.
#[allow(dead_code)]
pub(crate) struct PreparedQuery {
    pub(crate) sql: String,
    pub(crate) args: Vec<Bound>,
    pub(crate) meta: Vec<ParamMeta>,
}

/// A prepared paged query statement with its resolved limit and active key members.
#[allow(dead_code)]
pub(crate) struct PreparedPageQuery {
    pub(crate) prepared: PreparedQuery,
    pub(crate) limit: usize,
    pub(crate) key: Vec<String>,
}

#[allow(dead_code)]
pub(crate) fn prepare_unpaged(
    definition: &Definition,
    query: &Query,
    params: &Values,
    session: &Session<'_>,
) -> Result<PreparedQuery, Error> {
    let (mut args, mut meta) = bind_params(definition.dialect, query, params);
    let access = session.access.as_ref();
    let sql = if let Some(order) = &query.order_by {
        let value = resolve_order(query, order, params)?;
        let Some(fragment) = order.options.get(value) else {
            let valid: Vec<&str> = order.options.keys().map(String::as_str).collect();
            return Err(Error::Invalid(format!(
                "query {} orders by {}, not {:?}",
                query.name,
                valid.join(", "),
                value
            )));
        };
        let marked =
            fill_audience_marks(definition, query, &query.text, access, &mut args, &mut meta)?;
        let marked = fill_tenant_marks(definition, query, &marked, session, &mut args, &mut meta)?;
        plan::fill(&marked, &[&fragment.as_str()])?
    } else {
        let marked =
            fill_audience_marks(definition, query, &query.text, access, &mut args, &mut meta)?;
        let marked = fill_tenant_marks(definition, query, &marked, session, &mut args, &mut meta)?;
        plan::fill(&marked, &[])?
    };
    Ok(PreparedQuery { sql, args, meta })
}

#[allow(dead_code)]
pub(crate) fn prepare_paged(
    definition: &Definition,
    query: &Query,
    params: &Values,
    after: Option<&Values>,
    limit: Option<u32>,
    session: &Session<'_>,
) -> Result<PreparedPageQuery, Error> {
    let page = query.page.as_ref().ok_or_else(|| {
        Error::Definition(format!("query {} does not declare paging", query.name))
    })?;
    let limit = match limit {
        Some(0) | None => definition.default_limit as usize,
        Some(n) => n as usize,
    };
    let (mut args, mut meta) = bind_params(definition.dialect, query, params);

    let (first, after_sql, key): (&str, &str, Vec<String>) = if let Some(order) = &query.order_by {
        if page.options.is_empty() {
            (page.first.as_str(), page.after.as_str(), page.key.clone())
        } else {
            let value = resolve_order(query, order, params)?;
            let Some(opt) = page.options.get(value) else {
                let valid: Vec<&str> = page.options.keys().map(String::as_str).collect();
                return Err(Error::Invalid(format!(
                    "query {} orders by {}, not {:?}",
                    query.name,
                    valid.join(", "),
                    value
                )));
            };
            (opt.first.as_str(), opt.after.as_str(), opt.key.clone())
        }
    } else {
        (page.first.as_str(), page.after.as_str(), page.key.clone())
    };

    let template = if let Some(after_values) = after {
        for member in &key {
            let field = query
                .row
                .iter()
                .find(|f| f.name == *member)
                .ok_or_else(|| {
                    Error::Definition(format!(
                        "query {} pages by {member}, which is no field of its row",
                        query.name
                    ))
                })?;
            let value = if field.required {
                after_values
                    .get(member)
                    .filter(|v| !v.is_null())
                    .ok_or_else(|| {
                        Error::PageKey(format!("the key of query {} holds no {member}", query.name))
                    })?
                    .clone()
            } else {
                after_values.get(member).cloned().unwrap_or(Value::Null)
            };
            args.push(Bound {
                value,
                marks: field.marks(definition.dialect),
            });
            meta.push(ParamMeta {
                vector: field.vector,
                required: field.required,
            });
        }
        after_sql
    } else {
        first
    };

    let marked = fill_audience_marks(
        definition,
        query,
        template,
        session.access.as_ref(),
        &mut args,
        &mut meta,
    )?;
    let marked = fill_tenant_marks(definition, query, &marked, session, &mut args, &mut meta)?;
    let fetch = limit + 1;
    let sql = plan::fill(&marked, &[&fetch])?;
    Ok(PreparedPageQuery {
        prepared: PreparedQuery { sql, args, meta },
        limit,
        key,
    })
}

fn bind_params(dialect: Dialect, query: &Query, params: &Values) -> (Vec<Bound>, Vec<ParamMeta>) {
    let mut args = Vec::with_capacity(query.params.len());
    let mut meta = Vec::with_capacity(query.params.len());
    for field in &query.params {
        let value = params.get(&field.name).cloned().unwrap_or(Value::Null);
        args.push(Bound {
            value,
            marks: field.marks(dialect),
        });
        meta.push(ParamMeta {
            vector: field.vector,
            required: field.required,
        });
    }
    (args, meta)
}

fn resolve_order<'a>(
    query: &Query,
    order: &'a QueryOrder,
    params: &'a Values,
) -> Result<&'a str, Error> {
    let provided = match params.get(&order.param) {
        Some(Value::String(s)) => Some(s.as_str()),
        Some(Value::Null) | None => None,
        Some(other) => {
            return Err(Error::Invalid(format!(
                "query {} order parameter {} must be a string, not {other}",
                query.name, order.param
            )));
        }
    };
    provided.or(order.default.as_deref()).ok_or_else(|| {
        Error::Invalid(format!(
            "query {} requires order parameter {}",
            query.name, order.param
        ))
    })
}

fn fill_audience_marks(
    definition: &Definition,
    query: &Query,
    text: &str,
    access: Option<&AccessCaller>,
    args: &mut Vec<Bound>,
    meta: &mut Vec<ParamMeta>,
) -> Result<String, Error> {
    if query.audience.is_empty() {
        return Ok(text.to_owned());
    }
    let bytes = text.as_bytes();
    let mut out = String::with_capacity(text.len());
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'%' && i + 1 < bytes.len() {
            if bytes[i + 1] == b'%' {
                out.push_str("%%");
                i += 2;
                continue;
            }
            if bytes[i + 1] == b'A' && i + 2 < bytes.len() && bytes[i + 2] == b'{' {
                if let Some(rel_end) = text[i + 3..].find('}') {
                    let num_str = &text[i + 3..i + 3 + rel_end];
                    if let Ok(idx) = num_str.parse::<usize>() {
                        let mark = query.audience.get(idx).ok_or_else(|| {
                            Error::Definition(format!(
                                "query {}: statement names audience mark {idx}, which the query does not declare",
                                query.name
                            ))
                        })?;
                        if let Some(caller) = access {
                            let before = args.len();
                            let conds = audience_conditions(definition, mark, caller, args, false)?;
                            for _ in before..args.len() {
                                meta.push(ParamMeta::default());
                            }
                            let joined = conds.join(" AND ").replace('%', "%%");
                            out.push_str(&joined);
                        } else {
                            out.push_str("TRUE");
                        }
                        i += 3 + rel_end + 1;
                        continue;
                    }
                }
            }
        }
        let ch = text[i..].chars().next().unwrap_or_default();
        out.push(ch);
        i += ch.len_utf8();
    }
    Ok(out)
}

fn fill_tenant_marks(
    definition: &Definition,
    query: &Query,
    text: &str,
    session: &Session<'_>,
    args: &mut Vec<Bound>,
    meta: &mut Vec<ParamMeta>,
) -> Result<String, Error> {
    if query.tenant.is_empty() {
        return Ok(text.to_owned());
    }
    let bytes = text.as_bytes();
    let mut out = String::with_capacity(text.len());
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'%' && i + 1 < bytes.len() {
            if bytes[i + 1] == b'%' {
                out.push_str("%%");
                i += 2;
                continue;
            }
            if bytes[i + 1] == b'T' && i + 2 < bytes.len() && bytes[i + 2] == b'{' {
                if let Some(rel_end) = text[i + 3..].find('}') {
                    let num_str = &text[i + 3..i + 3 + rel_end];
                    if let Ok(idx) = num_str.parse::<usize>() {
                        let mark = query.tenant.get(idx).ok_or_else(|| {
                            Error::Definition(format!(
                                "query {}: statement names tenant mark {idx}, which the query does not declare",
                                query.name
                            ))
                        })?;
                        if let Some(tc) = session.tenant.as_ref() {
                            args.push(Bound {
                                value: Value::String(tc.tenant_id().to_owned()),
                                marks: Marks::TEXT,
                            });
                            meta.push(ParamMeta::default());
                            let ph = plan::fill(&definition.clauses.placeholder, &[&args.len()])?;
                            let cond = format!("{} = {ph}", mark.column);
                            let rendered = if !mark.probe.is_empty() {
                                plan::fill(&mark.probe, &[&format!(" WHERE {cond}")])?
                            } else {
                                format!("({cond})")
                            };
                            out.push_str(&rendered.replace('%', "%%"));
                        } else if session.system_bypass {
                            out.push_str("TRUE");
                        } else {
                            return Err(Error::NoTenant(format!(
                                "query {}: tenant context is required",
                                query.name
                            )));
                        }
                        i += 3 + rel_end + 1;
                        continue;
                    }
                }
            }
        }
        let ch = text[i..].chars().next().unwrap_or_default();
        out.push(ch);
        i += ch.len_utf8();
    }
    Ok(out)
}

#[allow(dead_code)]
pub(crate) fn answer_one<T>(name: &str, mut rows: Vec<T>) -> Result<T, Error> {
    match rows.len() {
        0 => Err(Error::NotFound(format!(
            "query {name} returns one row, and its statement read none"
        ))),
        1 => Ok(rows.remove(0)),
        n => Err(Error::TooManyRows(format!(
            "query {name} returns one row, and its statement read {n}"
        ))),
    }
}

#[allow(dead_code)]
pub(crate) fn answer_optional<T>(name: &str, mut rows: Vec<T>) -> Result<Option<T>, Error> {
    match rows.len() {
        0 => Ok(None),
        1 => Ok(Some(rows.remove(0))),
        n => Err(Error::TooManyRows(format!(
            "query {name} returns one row or none, and its statement read {n}"
        ))),
    }
}

#[allow(dead_code)]
pub(crate) fn finish_page<R, K>(
    mut raw_rows: Vec<Values>,
    limit: usize,
    key: &[String],
) -> Result<QueryPage<R, K>, Error>
where
    R: serde::de::DeserializeOwned,
    K: serde::de::DeserializeOwned,
{
    let has_more = raw_rows.len() > limit;
    if has_more {
        raw_rows.truncate(limit);
    }
    let next = if has_more {
        let last = raw_rows.last().ok_or_else(|| {
            Error::Definition(
                "paged query reported more rows than limit with empty result".to_owned(),
            )
        })?;
        let mut cursor = Values::new();
        for member in key {
            if let Some(val) = last.get(member) {
                cursor.insert(member.clone(), val.clone());
            }
        }
        Some(super::row::<K>(cursor)?)
    } else {
        None
    };
    let rows = raw_rows
        .into_iter()
        .map(super::row::<R>)
        .collect::<Result<Vec<_>, _>>()?;
    Ok(QueryPage { rows, next })
}

#[cfg(feature = "postgres")]
pub(crate) mod postgres {
    use std::collections::BTreeMap;

    use deadpool_postgres::GenericClient;
    use serde::de::DeserializeOwned;
    use serde::Serialize;
    use serde_json::Value;
    use tokio_postgres::types::{FromSql, ToSql, Type};
    use tokio_postgres::Row;

    use super::{
        answer_one, answer_optional, finish_page, prepare_paged, prepare_unpaged, ParamMeta,
        PreparedQuery, Query, QueryField, QueryPage, QueryPageOptions,
    };
    use crate::error::chain;
    use crate::orm::postgres::{cell_value, failure, Repositories};
    use crate::orm::{row, values, Bound, Dialect, Error, Values};
    use crate::queue::codec::{numeric, param_text, Text};

    struct NumericCell(String);

    impl<'a> FromSql<'a> for NumericCell {
        fn from_sql(
            _ty: &Type,
            raw: &'a [u8],
        ) -> Result<Self, Box<dyn std::error::Error + Sync + Send>> {
            numeric(raw).map(NumericCell)
        }

        fn accepts(ty: &Type) -> bool {
            *ty == Type::NUMERIC
        }
    }

    struct VectorCell(Vec<f64>);

    impl<'a> FromSql<'a> for VectorCell {
        fn from_sql(
            _ty: &Type,
            raw: &'a [u8],
        ) -> Result<Self, Box<dyn std::error::Error + Sync + Send>> {
            if let Ok(text) = std::str::from_utf8(raw) {
                let trimmed = text.trim();
                if let Some(inner) = trimmed.strip_prefix('[').and_then(|s| s.strip_suffix(']')) {
                    let inner = inner.trim();
                    if inner.is_empty() {
                        return Ok(VectorCell(Vec::new()));
                    }
                    let mut out = Vec::new();
                    for part in inner.split(',') {
                        let n: f64 = part.trim().parse()?;
                        if !n.is_finite() {
                            return Err(format!("{text:?} is no vector").into());
                        }
                        out.push(n);
                    }
                    return Ok(VectorCell(out));
                }
            }
            if raw.len() >= 4 {
                let dim = usize::from(u16::from_be_bytes([raw[0], raw[1]]));
                if raw.len() == 4 + dim * 4 {
                    let mut out = Vec::with_capacity(dim);
                    for chunk in raw[4..].as_chunks::<4>().0 {
                        let n = f64::from(f32::from_be_bytes(*chunk));
                        if !n.is_finite() {
                            return Err("vector element is not finite".into());
                        }
                        out.push(n);
                    }
                    return Ok(VectorCell(out));
                }
            }
            Err("column is no pgvector value".into())
        }

        fn accepts(ty: &Type) -> bool {
            ty.name() == "vector"
        }
    }

    fn vector_text(value: &Value) -> Result<String, String> {
        let Value::Array(elements) = value else {
            return Err(format!("{value} is no vector, a list of numbers"));
        };
        let mut parts = Vec::with_capacity(elements.len());
        for elem in elements {
            let Some(n) = elem.as_f64().filter(|n| n.is_finite()) else {
                return Err(format!("{value} is no vector, a list of finite numbers"));
            };
            parts.push(n.to_string());
        }
        Ok(format!("[{}]", parts.join(",")))
    }

    fn encode_pg_param(
        bound: &Bound,
        meta: ParamMeta,
        ty: &Type,
    ) -> Result<Option<String>, String> {
        if bound.value.is_null() {
            if bound.marks.json && meta.required {
                return Ok(Some("null".to_owned()));
            }
            return Ok(None);
        }
        if meta.vector || ty.name() == "vector" {
            return vector_text(&bound.value).map(Some);
        }
        param_text(&bound.value, ty, bound.marks.json)
    }

    fn decode_pg_cell(row: &Row, i: usize, field: &QueryField) -> Result<Value, String> {
        let ty = row
            .columns()
            .get(i)
            .map(tokio_postgres::Column::type_)
            .ok_or_else(|| format!("the statement returned no column {i}"))?;
        if ty.name() == "vector" || field.vector {
            let cell = row
                .try_get::<_, Option<VectorCell>>(i)
                .map_err(|err| chain(&err))?;
            return match cell {
                None => Ok(Value::Null),
                Some(VectorCell(values)) => {
                    let mut out = Vec::with_capacity(values.len());
                    for n in values {
                        let num = serde_json::Number::from_f64(n)
                            .ok_or_else(|| format!("{n} is no JSON number"))?;
                        out.push(Value::Number(num));
                    }
                    Ok(Value::Array(out))
                }
            };
        }
        if *ty == Type::NUMERIC_ARRAY && !field.json {
            let cell = row
                .try_get::<_, Option<Vec<Option<NumericCell>>>>(i)
                .map_err(|err| chain(&err))?;
            return match cell {
                None => Ok(Value::Null),
                Some(items) => Ok(Value::Array(
                    items
                        .into_iter()
                        .map(|item| match item {
                            None => Value::Null,
                            Some(NumericCell(text)) => Value::String(text),
                        })
                        .collect(),
                )),
            };
        }
        cell_value(row, i, &field.as_column(Dialect::Postgres))
    }

    async fn execute<C: GenericClient + Sync>(
        repos: &Repositories<'_, C>,
        query: &Query,
        prepared_query: &PreparedQuery,
    ) -> Result<Vec<Values>, Error> {
        if let Some(trace) = repos.session().trace {
            trace(&prepared_query.sql);
        }
        let context = || format!("query {}: {}", query.name, prepared_query.sql);
        let stmt = repos
            .client()
            .prepare_cached(&prepared_query.sql)
            .await
            .map_err(|err| failure(&context(), &err))?;
        let param_types = stmt.params();
        if param_types.len() != prepared_query.args.len() {
            return Err(Error::Definition(format!(
                "query {}: the statement takes {} values, and {} were bound",
                query.name,
                param_types.len(),
                prepared_query.args.len()
            )));
        }
        let mut bound_texts = Vec::with_capacity(prepared_query.args.len());
        for ((arg, meta), ty) in prepared_query
            .args
            .iter()
            .zip(prepared_query.meta.iter().copied())
            .zip(param_types)
        {
            let text = encode_pg_param(arg, meta, ty)
                .map_err(|err| Error::Invalid(format!("query {}: {err}", query.name)))?;
            bound_texts.push(Text(text));
        }
        let refs: Vec<&(dyn ToSql + Sync)> = bound_texts
            .iter()
            .map(|p| p as &(dyn ToSql + Sync))
            .collect();
        let rows = repos
            .client()
            .query(&stmt, &refs)
            .await
            .map_err(|err| failure(&context(), &err))?;

        let by_col: BTreeMap<String, &QueryField> =
            query.row.iter().map(|f| (f.column_key(), f)).collect();
        let mut out = Vec::with_capacity(rows.len());
        for pg_row in &rows {
            let mut map = Values::new();
            for (i, col) in pg_row.columns().iter().enumerate() {
                let field = by_col.get(col.name()).ok_or_else(|| {
                    Error::Definition(format!(
                        "query {}: column {:?} is no field of its row",
                        query.name,
                        col.name()
                    ))
                })?;
                let val = decode_pg_cell(pg_row, i, field).map_err(|err| {
                    Error::Definition(format!("query {}.{}: {err}", query.name, field.name))
                })?;
                if !val.is_null() || field.required {
                    map.insert(field.name.clone(), val);
                }
            }
            out.push(map);
        }
        Ok(out)
    }

    pub(crate) async fn run_many<C, P, R>(
        repos: &Repositories<'_, C>,
        name: &str,
        params: &P,
    ) -> Result<Vec<R>, Error>
    where
        C: GenericClient + Sync,
        P: Serialize + ?Sized,
        R: DeserializeOwned,
    {
        let query = repos.definition().query(name)?;
        let param_values = values(params)?;
        let prepared = prepare_unpaged(repos.definition(), query, &param_values, repos.session())?;
        if !query.tenant.is_empty() {
            crate::orm::postgres::apply_tenant_local(repos.client(), repos.session()).await?;
        }
        let rows = execute(repos, query, &prepared).await?;
        rows.into_iter().map(row::<R>).collect()
    }

    pub(crate) async fn run_one<C, P, R>(
        repos: &Repositories<'_, C>,
        name: &str,
        params: &P,
    ) -> Result<R, Error>
    where
        C: GenericClient + Sync,
        P: Serialize + ?Sized,
        R: DeserializeOwned,
    {
        let rows = run_many::<C, P, R>(repos, name, params).await?;
        answer_one(name, rows)
    }

    pub(crate) async fn run_optional<C, P, R>(
        repos: &Repositories<'_, C>,
        name: &str,
        params: &P,
    ) -> Result<Option<R>, Error>
    where
        C: GenericClient + Sync,
        P: Serialize + ?Sized,
        R: DeserializeOwned,
    {
        let rows = run_many::<C, P, R>(repos, name, params).await?;
        answer_optional(name, rows)
    }

    pub(crate) async fn run_page<C, P, R, K>(
        repos: &Repositories<'_, C>,
        name: &str,
        params: &P,
        page: Option<&QueryPageOptions<K>>,
    ) -> Result<QueryPage<R, K>, Error>
    where
        C: GenericClient + Sync,
        P: Serialize + ?Sized,
        R: DeserializeOwned,
        K: Serialize + DeserializeOwned,
    {
        let query = repos.definition().query(name)?;
        let param_values = values(params)?;
        let after = page
            .and_then(|p| p.after.as_ref())
            .map(values)
            .transpose()?;
        let limit = page.and_then(|p| p.limit);
        let prepared = prepare_paged(
            repos.definition(),
            query,
            &param_values,
            after.as_ref(),
            limit,
            repos.session(),
        )?;
        if !query.tenant.is_empty() {
            crate::orm::postgres::apply_tenant_local(repos.client(), repos.session()).await?;
        }
        let raw_rows = execute(repos, query, &prepared.prepared).await?;
        finish_page(raw_rows, prepared.limit, &prepared.key)
    }
}

#[cfg(feature = "sqlite")]
pub(crate) mod sqlite {
    use std::collections::BTreeMap;

    use rusqlite::types::Value as SqlValue;
    use serde::de::DeserializeOwned;
    use serde::Serialize;

    use super::{
        answer_one, answer_optional, finish_page, prepare_paged, prepare_unpaged, PreparedQuery,
        Query, QueryField, QueryPage, QueryPageOptions,
    };
    use crate::orm::sqlite::{cell_value, failure, param, Repositories};
    use crate::orm::{row, values, Dialect, Error, Values};

    fn execute(
        repos: &Repositories<'_>,
        query: &Query,
        prepared_query: &PreparedQuery,
    ) -> Result<Vec<Values>, Error> {
        if let Some(trace) = repos.session().trace {
            trace(&prepared_query.sql);
        }
        let context = || format!("query {}: {}", query.name, prepared_query.sql);
        let mut stmt = repos
            .connection()
            .prepare_cached(&prepared_query.sql)
            .map_err(|err| failure(&context(), &err))?;

        let mut sql_params = Vec::with_capacity(prepared_query.args.len());
        for (arg, meta) in prepared_query
            .args
            .iter()
            .zip(prepared_query.meta.iter().copied())
        {
            if arg.value.is_null() && arg.marks.json && meta.required {
                sql_params.push(SqlValue::Text("null".to_owned()));
            } else {
                let bound = param(arg)
                    .map_err(|err| Error::Invalid(format!("query {}: {err}", query.name)))?;
                sql_params.push(bound);
            }
        }

        let by_col: BTreeMap<String, &QueryField> =
            query.row.iter().map(|f| (f.column_key(), f)).collect();
        let col_names: Vec<String> = stmt.column_names().into_iter().map(str::to_owned).collect();
        let mut fields = Vec::with_capacity(col_names.len());
        for col_name in &col_names {
            let field = by_col.get(col_name).ok_or_else(|| {
                Error::Definition(format!(
                    "query {}: column {:?} is no field of its row",
                    query.name, col_name
                ))
            })?;
            fields.push((*field, field.as_column(Dialect::Sqlite)));
        }

        let mut rows = stmt
            .query(rusqlite::params_from_iter(sql_params))
            .map_err(|err| failure(&context(), &err))?;
        let mut out = Vec::new();
        while let Some(sql_row) = rows.next().map_err(|err| failure(&context(), &err))? {
            let mut map = Values::new();
            for (i, (field, col)) in fields.iter().enumerate() {
                let cell_ref = sql_row
                    .get_ref(i)
                    .map_err(|err| failure(&context(), &err))?;
                let val = cell_value(cell_ref, col).map_err(|err| {
                    Error::Definition(format!("query {}.{}: {err}", query.name, field.name))
                })?;
                if !val.is_null() || field.required {
                    map.insert(field.name.clone(), val);
                }
            }
            out.push(map);
        }
        Ok(out)
    }

    pub(crate) fn run_many<P, R>(
        repos: &Repositories<'_>,
        name: &str,
        params: &P,
    ) -> Result<Vec<R>, Error>
    where
        P: Serialize + ?Sized,
        R: DeserializeOwned,
    {
        let query = repos.definition().query(name)?;
        let param_values = values(params)?;
        let prepared = prepare_unpaged(repos.definition(), query, &param_values, repos.session())?;
        let rows = execute(repos, query, &prepared)?;
        rows.into_iter().map(row::<R>).collect()
    }

    pub(crate) fn run_one<P, R>(
        repos: &Repositories<'_>,
        name: &str,
        params: &P,
    ) -> Result<R, Error>
    where
        P: Serialize + ?Sized,
        R: DeserializeOwned,
    {
        let rows = run_many::<P, R>(repos, name, params)?;
        answer_one(name, rows)
    }

    pub(crate) fn run_optional<P, R>(
        repos: &Repositories<'_>,
        name: &str,
        params: &P,
    ) -> Result<Option<R>, Error>
    where
        P: Serialize + ?Sized,
        R: DeserializeOwned,
    {
        let rows = run_many::<P, R>(repos, name, params)?;
        answer_optional(name, rows)
    }

    pub(crate) fn run_page<P, R, K>(
        repos: &Repositories<'_>,
        name: &str,
        params: &P,
        page: Option<&QueryPageOptions<K>>,
    ) -> Result<QueryPage<R, K>, Error>
    where
        P: Serialize + ?Sized,
        R: DeserializeOwned,
        K: Serialize + DeserializeOwned,
    {
        let query = repos.definition().query(name)?;
        let param_values = values(params)?;
        let after = page
            .and_then(|p| p.after.as_ref())
            .map(values)
            .transpose()?;
        let limit = page.and_then(|p| p.limit);
        let prepared = prepare_paged(
            repos.definition(),
            query,
            &param_values,
            after.as_ref(),
            limit,
            repos.session(),
        )?;
        let raw_rows = execute(repos, query, &prepared.prepared)?;
        finish_page(raw_rows, prepared.limit, &prepared.key)
    }
}

#[cfg(all(test, feature = "sqlite"))]
mod tests {
    use std::collections::BTreeMap;

    use rusqlite::Connection;
    use serde::{Deserialize, Serialize};
    use serde_json::json;

    use super::QueryPageOptions;
    use crate::auth::{Principal, PrincipalKind};
    use crate::orm::{AccessCaller, Definition, Error};

    fn test_definition() -> Definition {
        let raw = json!({
            "dialect": "sqlite",
            "clauses": {
                "eq": "%s = ?%d",
                "ne": "%s <> ?%d",
                "gt": "%s > ?%d",
                "gte": "%s >= ?%d",
                "lt": "%s < ?%d",
                "lte": "%s <= ?%d",
                "ilike": "LOWER(%s) LIKE LOWER(?%d)",
                "in": "%s IN (%s)",
                "noneOf": "%s NOT IN (%s)",
                "isNull": "%s IS NULL",
                "isNotNull": "%s IS NOT NULL",
                "search": "1 = 1",
                "exists": "EXISTS (%s)",
                "notExists": "NOT EXISTS (%s)",
                "set": "%s = ?%d",
                "setNull": "%s = NULL",
                "pageKey": "%s %s ?%d",
                "placeholder": "?%d",
                "or": "(%s)",
                "group": "(%s)",
                "where": " WHERE %s",
                "and": " AND ",
                "orderBy": " ORDER BY %s",
                "orderTerm": "%s %s",
                "limit": " LIMIT %d",
                "offset": " OFFSET %d",
                "changed": "%s IS NOT ?%d",
                "never": "1 = 0",
                "null": "NULL"
            },
            "defaultLimit": 2,
            "tables": [],
            "queries": [
                {
                    "name": "listItems",
                    "text": "SELECT id, title, amount, tags, meta, grid, point, span FROM item WHERE amount >= ?1 ORDER BY %s, id ASC",
                    "params": [
                        { "name": "minAmount", "column": "minAmount", "int64": true, "required": true }
                    ],
                    "row": [
                        { "name": "id", "column": "id", "int64": true, "required": true },
                        { "name": "title", "column": "title", "required": true },
                        { "name": "amount", "column": "amount", "int64": true, "required": true },
                        { "name": "tags", "column": "tags", "list": true, "required": true },
                        { "name": "meta", "column": "meta", "json": true, "required": true },
                        { "name": "grid", "column": "grid", "json": true, "required": true },
                        { "name": "point", "column": "point", "point": true, "required": true },
                        { "name": "span", "column": "span", "interval": true, "required": true }
                    ],
                    "orderBy": {
                        "param": "order",
                        "default": "largest",
                        "options": {
                            "largest": "amount DESC",
                            "title": "title ASC"
                        }
                    }
                },
                {
                    "name": "oneItem",
                    "text": "SELECT id, title FROM item WHERE id = ?1",
                    "params": [
                        { "name": "id", "column": "id", "int64": true, "required": true }
                    ],
                    "row": [
                        { "name": "id", "column": "id", "int64": true, "required": true },
                        { "name": "title", "column": "title", "required": true }
                    ],
                    "returns": "one"
                },
                {
                    "name": "maybeItem",
                    "text": "SELECT id, title FROM item WHERE amount >= ?1",
                    "params": [
                        { "name": "minAmount", "column": "minAmount", "int64": true, "required": true }
                    ],
                    "row": [
                        { "name": "id", "column": "id", "int64": true, "required": true },
                        { "name": "title", "column": "title", "required": true }
                    ],
                    "returns": "optional"
                },
                {
                    "name": "pagedSorted",
                    "text": "SELECT id, title, amount FROM item WHERE amount >= ?1",
                    "params": [
                        { "name": "minAmount", "column": "minAmount", "int64": true, "required": true }
                    ],
                    "row": [
                        { "name": "id", "column": "id", "int64": true, "required": true },
                        { "name": "title", "column": "title", "required": true },
                        { "name": "amount", "column": "amount", "int64": true, "required": true }
                    ],
                    "orderBy": {
                        "param": "order",
                        "default": "largest"
                    },
                    "page": {
                        "key": ["id"],
                        "options": {
                            "largest": {
                                "first": "SELECT * FROM (SELECT id, title, amount FROM item WHERE amount >= ?1\n) AS q ORDER BY q.amount DESC, q.id DESC LIMIT %d",
                                "after": "SELECT * FROM (SELECT id, title, amount FROM item WHERE amount >= ?1\n) AS q WHERE (q.amount, q.id) < (?2, ?3) ORDER BY q.amount DESC, q.id DESC LIMIT %d",
                                "key": ["amount", "id"]
                            },
                            "title": {
                                "first": "SELECT * FROM (SELECT id, title, amount FROM item WHERE amount >= ?1\n) AS q ORDER BY q.title ASC, q.id ASC LIMIT %d",
                                "after": "SELECT * FROM (SELECT id, title, amount FROM item WHERE amount >= ?1\n) AS q WHERE (q.title, q.id) > (?2, ?3) ORDER BY q.title ASC, q.id ASC LIMIT %d",
                                "key": ["title", "id"]
                            }
                        }
                    }
                },
                {
                    "name": "visibleDocs",
                    "text": "SELECT d.id, d.title FROM doc d WHERE %A{0} ORDER BY d.id ASC",
                    "params": [],
                    "row": [
                        { "name": "id", "column": "id", "int64": true, "required": true },
                        { "name": "title", "column": "title", "required": true }
                    ],
                    "audience": [
                        { "effective": "d.effective_audience", "agents": "d.effective_agents" }
                    ]
                }
            ]
        });
        Definition::parse(&raw.to_string()).unwrap()
    }

    fn seed_db() -> Connection {
        let conn = Connection::open_in_memory().unwrap();
        conn.execute_batch(
            r#"
            CREATE TABLE item (
                id INTEGER PRIMARY KEY,
                title TEXT NOT NULL,
                amount INTEGER NOT NULL,
                tags TEXT NOT NULL,
                meta TEXT NOT NULL,
                grid TEXT NOT NULL,
                point TEXT NOT NULL,
                span TEXT NOT NULL
            );
            INSERT INTO item VALUES
                (1, 'Bravo', 300, '["a","b"]', '{"k":"v1"}', '[[1,2],[3]]', '{"lat":37.7,"lon":-122.4}', '30m'),
                (2, 'Alpha', 100, '["c"]', '{"k":"v2"}', '[[4]]', '{"lat":40.7,"lon":-74.0}', '1h15m'),
                (3, 'Charlie', 200, '[]', '{}', '[]', '{"lat":0.0,"lon":0.0}', '45s');
            CREATE TABLE doc (
                id INTEGER PRIMARY KEY,
                title TEXT NOT NULL,
                effective_audience TEXT,
                effective_agents TEXT NOT NULL
            );
            INSERT INTO doc VALUES
                (1, 'Public', NULL, 'followRole'),
                (2, 'AliceOnly', '["11111111-1111-4111-8111-111111111111"]', 'followRole'),
                (3, 'BobOnly', '["22222222-2222-4222-8222-222222222222"]', 'none');
            "#,
        )
        .unwrap();
        conn
    }

    #[derive(Debug, PartialEq, Serialize, Deserialize)]
    struct Point {
        lat: f64,
        lon: f64,
    }

    #[derive(Debug, PartialEq, Deserialize)]
    struct ItemRow {
        id: i64,
        title: String,
        amount: i64,
        tags: Vec<String>,
        meta: BTreeMap<String, String>,
        grid: Vec<Vec<i64>>,
        point: Point,
        span: String,
    }

    #[derive(Debug, PartialEq, Deserialize)]
    struct SimpleRow {
        id: i64,
        title: String,
    }

    #[derive(Debug, PartialEq, Deserialize)]
    struct PagedRow {
        id: i64,
        title: String,
        amount: i64,
    }

    #[derive(Debug, PartialEq, Serialize, Deserialize)]
    struct PagedKey {
        id: i64,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        amount: Option<i64>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        title: Option<String>,
    }

    #[test]
    fn sqlite_queries_cover_order_and_codecs() {
        let def = test_definition();
        let conn = seed_db();
        let repos = crate::orm::sqlite::Repositories::new(&conn, &def).unwrap();

        let largest: Vec<ItemRow> = repos
            .query_many("listItems", &json!({ "minAmount": 100 }))
            .unwrap();
        assert_eq!(largest.len(), 3);
        assert_eq!(largest[0].title, "Bravo");
        assert_eq!(largest[0].meta.get("k").map(String::as_str), Some("v1"));
        assert_eq!(largest[0].grid, vec![vec![1, 2], vec![3]]);
        assert_eq!(
            largest[0].point,
            Point {
                lat: 37.7,
                lon: -122.4
            }
        );
        assert_eq!(largest[0].span, "30m0s");

        let by_title: Vec<ItemRow> = repos
            .query_many("listItems", &json!({ "minAmount": 100, "order": "title" }))
            .unwrap();
        assert_eq!(by_title[0].title, "Alpha");
        assert_eq!(by_title[1].title, "Bravo");
        assert_eq!(by_title[2].title, "Charlie");
    }

    #[test]
    fn sqlite_queries_cover_returns_one_and_optional() {
        let def = test_definition();
        let conn = seed_db();
        let repos = crate::orm::sqlite::Repositories::new(&conn, &def).unwrap();

        let one: SimpleRow = repos.query_one("oneItem", &json!({ "id": 2 })).unwrap();
        assert_eq!(one.title, "Alpha");
        let missing: Result<SimpleRow, Error> = repos.query_one("oneItem", &json!({ "id": 999 }));
        assert!(matches!(missing, Err(Error::NotFound(_))));

        let opt_none: Option<SimpleRow> = repos
            .query_optional("maybeItem", &json!({ "minAmount": 999 }))
            .unwrap();
        assert_eq!(opt_none, None);
        let opt_one: Option<SimpleRow> = repos
            .query_optional("maybeItem", &json!({ "minAmount": 250 }))
            .unwrap();
        assert_eq!(opt_one.unwrap().title, "Bravo");
        let opt_many: Result<Option<SimpleRow>, Error> =
            repos.query_optional("maybeItem", &json!({ "minAmount": 100 }));
        assert!(matches!(opt_many, Err(Error::TooManyRows(_))));
    }

    #[test]
    fn sqlite_queries_cover_paged_sorts() {
        let def = test_definition();
        let conn = seed_db();
        let repos = crate::orm::sqlite::Repositories::new(&conn, &def).unwrap();

        let p1 = repos
            .query_page::<_, PagedRow, PagedKey>(
                "pagedSorted",
                &json!({ "minAmount": 100, "order": "largest" }),
                Some(&QueryPageOptions {
                    after: None,
                    limit: Some(2),
                }),
            )
            .unwrap();
        assert_eq!(p1.rows.iter().map(|r| r.id).collect::<Vec<_>>(), vec![1, 3]);
        let next1 = p1.next.expect("expected next cursor");
        assert_eq!(
            next1,
            PagedKey {
                id: 3,
                amount: Some(200),
                title: None
            }
        );

        let p2 = repos
            .query_page::<_, PagedRow, PagedKey>(
                "pagedSorted",
                &json!({ "minAmount": 100, "order": "largest" }),
                Some(&QueryPageOptions {
                    after: Some(next1),
                    limit: Some(2),
                }),
            )
            .unwrap();
        assert_eq!(p2.rows.iter().map(|r| r.id).collect::<Vec<_>>(), vec![2]);
        assert_eq!(p2.next, None);

        let bad_cursor = repos.query_page::<_, PagedRow, PagedKey>(
            "pagedSorted",
            &json!({ "minAmount": 100, "order": "title" }),
            Some(&QueryPageOptions {
                after: Some(PagedKey {
                    id: 3,
                    amount: Some(200),
                    title: None,
                }),
                limit: Some(2),
            }),
        );
        assert!(matches!(bad_cursor, Err(Error::PageKey(_))));

        let t1 = repos
            .query_page::<_, PagedRow, PagedKey>(
                "pagedSorted",
                &json!({ "minAmount": 100, "order": "title" }),
                Some(&QueryPageOptions {
                    after: None,
                    limit: Some(2),
                }),
            )
            .unwrap();
        assert_eq!(
            t1.rows.iter().map(|r| r.title.as_str()).collect::<Vec<_>>(),
            vec!["Alpha", "Bravo"]
        );
        let t2 = repos
            .query_page::<_, PagedRow, PagedKey>(
                "pagedSorted",
                &json!({ "minAmount": 100, "order": "title" }),
                Some(&QueryPageOptions {
                    after: t1.next,
                    limit: Some(2),
                }),
            )
            .unwrap();
        assert_eq!(
            t2.rows.iter().map(|r| r.title.as_str()).collect::<Vec<_>>(),
            vec!["Charlie"]
        );
        assert_eq!(t2.next, None);
    }

    #[test]
    fn sqlite_queries_cover_audience_filtering() {
        let def = test_definition();
        let conn = seed_db();
        let repos = crate::orm::sqlite::Repositories::new(&conn, &def).unwrap();

        let all_docs: Vec<SimpleRow> = repos.query_many("visibleDocs", &json!({})).unwrap();
        assert_eq!(all_docs.len(), 3);

        let alice = Principal {
            subject: "11111111-1111-4111-8111-111111111111".to_owned(),
            kind: PrincipalKind::User,
            acting_for: None,
            credential: None,
            permissions: Vec::new(),
            grants: None,
            teams: None,
            assurance: None,
            claims: serde_json::Map::new(),
        };
        let alice_repos = crate::orm::sqlite::Repositories::new(&conn, &def)
            .unwrap()
            .with_access(AccessCaller::of(Some(&alice)));
        let alice_docs: Vec<SimpleRow> = alice_repos.query_many("visibleDocs", &json!({})).unwrap();
        assert_eq!(
            alice_docs
                .iter()
                .map(|d| d.title.as_str())
                .collect::<Vec<_>>(),
            vec!["Public", "AliceOnly"]
        );
    }

    #[test]
    fn sqlite_queries_cover_nullable_page_keys_nulls_last() {
        #[derive(Debug, Deserialize, PartialEq)]
        struct DueRow {
            id: i64,
            due: Option<String>,
            title: String,
        }
        #[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
        struct DueKey {
            due: Option<String>,
            id: i64,
        }

        let def_json = serde_json::json!({
            "dialect": "sqlite",
            "defaultLimit": 100,
            "clauses": {
                "eq": "%s = ?%d", "ne": "%s IS DISTINCT FROM ?%d", "gt": "%s > ?%d", "gte": "%s >= ?%d",
                "lt": "%s < ?%d", "lte": "%s <= ?%d", "ilike": "%s LIKE ?%d ESCAPE '\\'",
                "in": "%s IN (%s)", "noneOf": "(%s IN (%s)) IS NOT TRUE",
                "isNull": "%s IS NULL", "isNotNull": "%s IS NOT NULL",
                "search": "%s LIKE ?%d ESCAPE '\\'",
                "exists": "EXISTS (%s)", "notExists": "NOT EXISTS (%s)",
                "set": "%s = ?%d", "setNull": "%s = NULL", "pageKey": "page_key.%s",
                "placeholder": "?%d", "default": "", "or": " OR ", "group": "(%s)",
                "where": " WHERE ", "and": " AND ", "orderBy": " ORDER BY ",
                "orderTerm": "%s %s", "limit": " LIMIT %d", "offset": " OFFSET %d",
                "setExcluded": "%s = EXCLUDED.%s", "excluded": "EXCLUDED.%s",
                "changed": "(%s) IS DISTINCT FROM (%s)", "never": "FALSE",
                "null": "NULL", "notIn": "%s NOT IN (%s)"
            },
            "tables": [],
            "queries": [
                {
                    "name": "tasksByDueAsc",
                    "text": "SELECT id, due, title FROM task",
                    "params": [],
                    "row": [
                        { "name": "id", "column": "id", "int64": true, "required": true },
                        { "name": "due", "column": "due" },
                        { "name": "title", "column": "title", "required": true }
                    ],
                    "page": {
                        "first": "SELECT * FROM (SELECT id, due, title FROM task\n) AS q ORDER BY q.due ASC NULLS LAST, q.id ASC LIMIT %d",
                        "after": "SELECT * FROM (SELECT id, due, title FROM task\n) AS q WHERE (((q.due > ?1) OR (q.due IS NULL AND ?1 IS NOT NULL)) OR (((q.due = ?1) OR (q.due IS NULL AND ?1 IS NULL)) AND q.id > ?2)) ORDER BY q.due ASC NULLS LAST, q.id ASC LIMIT %d",
                        "key": ["due", "id"]
                    }
                },
                {
                    "name": "tasksByDueDesc",
                    "text": "SELECT id, due, title FROM task",
                    "params": [],
                    "row": [
                        { "name": "id", "column": "id", "int64": true, "required": true },
                        { "name": "due", "column": "due" },
                        { "name": "title", "column": "title", "required": true }
                    ],
                    "page": {
                        "first": "SELECT * FROM (SELECT id, due, title FROM task\n) AS q ORDER BY q.due DESC NULLS LAST, q.id DESC LIMIT %d",
                        "after": "SELECT * FROM (SELECT id, due, title FROM task\n) AS q WHERE (((q.due < ?1) OR (q.due IS NULL AND ?1 IS NOT NULL)) OR (((q.due = ?1) OR (q.due IS NULL AND ?1 IS NULL)) AND q.id < ?2)) ORDER BY q.due DESC NULLS LAST, q.id DESC LIMIT %d",
                        "key": ["due", "id"]
                    }
                }
            ]
        });
        let def = Definition::parse(&def_json.to_string()).unwrap();
        let conn = rusqlite::Connection::open_in_memory().unwrap();
        conn.execute_batch(
            "CREATE TABLE task (id INTEGER PRIMARY KEY, due TEXT, title TEXT NOT NULL);
             INSERT INTO task (id, due, title) VALUES
             (1, '2026-05-01', 'Alpha'),
             (2, '2026-05-01', 'Beta'),
             (3, '2026-05-02', 'Gamma'),
             (4, NULL, 'Delta'),
             (5, NULL, 'Epsilon');",
        )
        .unwrap();
        let repos = crate::orm::sqlite::Repositories::new(&conn, &def).unwrap();

        let walk = |name: &str| -> Vec<String> {
            let mut out = Vec::new();
            let mut after: Option<DueKey> = None;
            for _ in 0..10 {
                let page = repos
                    .query_page::<_, DueRow, DueKey>(
                        name,
                        &json!({}),
                        Some(&QueryPageOptions {
                            after,
                            limit: Some(1),
                        }),
                    )
                    .unwrap();
                for r in page.rows {
                    out.push(r.title);
                }
                match page.next {
                    Some(next) => after = Some(next),
                    None => break,
                }
            }
            out
        };

        assert_eq!(
            walk("tasksByDueAsc"),
            vec!["Alpha", "Beta", "Gamma", "Delta", "Epsilon"]
        );
        assert_eq!(
            walk("tasksByDueDesc"),
            vec!["Gamma", "Beta", "Alpha", "Epsilon", "Delta"]
        );
    }
}
