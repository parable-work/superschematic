//! Live Data Lake HTTP protocol (`/.well-known/superschematic-lake` and
//! `/_lake/query`) for exposing read-only SuperSchematic application tables
//! to an external federated query engine without ETL pipelines.

use std::collections::HashMap;
use std::future::Future;
use std::pin::Pin;
use std::sync::Arc;

use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

pub const LAKE_PROTOCOL_VERSION: &str = "1";
pub const DEFAULT_LAKE_MANIFEST_PATH: &str = "/.well-known/superschematic-lake";
pub const DEFAULT_LAKE_QUERY_PATH: &str = "/_lake/query";
pub const DEFAULT_LAKE_MAX_ROWS: usize = 10_000;

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum LakeDialect {
    Sqlite,
    Postgres,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum LakeColumnType {
    String,
    Int64,
    Float64,
    Boolean,
    Timestamp,
    Date,
    Json,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct LakeColumnSchema {
    pub name: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub sql_column: Option<String>,
    #[serde(rename = "type")]
    pub col_type: LakeColumnType,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub scalar_ref: Option<String>,
    pub nullable: bool,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct LakeTableSchema {
    pub name: String,
    pub sql_table: String,
    #[serde(default)]
    pub primary_key: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub updated_at_column: Option<String>,
    pub columns: Vec<LakeColumnSchema>,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct LakeManifest {
    pub protocol_version: String,
    pub service: String,
    pub revision: String,
    pub query_endpoint: String,
    pub dialect: LakeDialect,
    pub tables: Vec<LakeTableSchema>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum LakeFilterOp {
    Eq,
    Ne,
    Gt,
    Gte,
    Lt,
    Lte,
    In,
    IsNull,
    IsNotNull,
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct LakeQueryFilter {
    pub column: String,
    pub op: LakeFilterOp,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub value: Option<Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub values: Option<Vec<Value>>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct LakeQueryRequest {
    pub table: String,
    #[serde(default)]
    pub columns: Option<Vec<String>>,
    #[serde(default)]
    pub filters: Option<Vec<LakeQueryFilter>>,
    #[serde(default)]
    pub limit: Option<usize>,
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct LakeQueryResponse {
    pub table: String,
    pub columns: Vec<LakeColumnSchema>,
    pub rows: Vec<Vec<Value>>,
}

#[derive(Clone, Debug, PartialEq)]
pub struct CompiledLakeQuery {
    pub sql: String,
    pub params: Vec<Value>,
    pub columns: Vec<LakeColumnSchema>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct LakeError {
    pub status: u16,
    pub code: String,
    pub message: String,
}

impl std::fmt::Display for LakeError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "HTTP {} ({}): {}", self.status, self.code, self.message)
    }
}

impl std::error::Error for LakeError {}

pub type LakeExecFuture<'a> =
    Pin<Box<dyn Future<Output = Result<Vec<HashMap<String, Value>>, String>> + Send + 'a>>;

pub trait LakeQueryExecutor: Send + Sync {
    fn query<'a>(&'a self, sql: &'a str, params: &'a [Value]) -> LakeExecFuture<'a>;
}

fn is_valid_sql_identifier(ident: &str) -> bool {
    let mut chars = ident.chars();
    match chars.next() {
        Some(first) if first.is_ascii_alphabetic() || first == '_' => {
            chars.all(|c| c.is_ascii_alphanumeric() || c == '_')
        }
        _ => false,
    }
}

fn quote_identifier(ident: &str) -> Result<String, LakeError> {
    if !is_valid_sql_identifier(ident) {
        return Err(LakeError {
            status: 400,
            code: "invalid_identifier".to_string(),
            message: format!("invalid SQL identifier \"{ident}\""),
        });
    }
    Ok(format!("\"{ident}\""))
}

fn placeholder(dialect: LakeDialect, index_1_based: usize) -> String {
    match dialect {
        LakeDialect::Postgres => format!("${index_1_based}"),
        LakeDialect::Sqlite => "?".to_string(),
    }
}

/// Compiles a strictly validated, parameterized read-only `SELECT` query for
/// SQLite or PostgreSQL from a [`LakeQueryRequest`].
pub fn compile_lake_select_sql(
    manifest: &LakeManifest,
    request: &LakeQueryRequest,
    max_rows: usize,
) -> Result<CompiledLakeQuery, LakeError> {
    let table = manifest
        .tables
        .iter()
        .find(|t| t.name == request.table)
        .ok_or_else(|| LakeError {
            status: 404,
            code: "unknown_table".to_string(),
            message: format!(
                "table \"{}\" is not exposed in the lake manifest",
                request.table
            ),
        })?;
    if table.columns.is_empty() {
        return Err(LakeError {
            status: 400,
            code: "empty_table".to_string(),
            message: format!("table \"{}\" has no declared columns", table.name),
        });
    }

    let col_map: HashMap<&str, &LakeColumnSchema> =
        table.columns.iter().map(|c| (c.name.as_str(), c)).collect();

    let selected_columns: Vec<LakeColumnSchema> = match request.columns.as_ref() {
        Some(cols) if !cols.is_empty() => {
            let mut out = Vec::with_capacity(cols.len());
            for name in cols {
                let col = col_map.get(name.as_str()).ok_or_else(|| LakeError {
                    status: 400,
                    code: "unknown_column".to_string(),
                    message: format!("unknown column \"{name}\" on table \"{}\"", table.name),
                })?;
                out.push((*col).clone());
            }
            out
        }
        _ => table.columns.clone(),
    };

    let mut select_parts = Vec::with_capacity(selected_columns.len());
    for col in &selected_columns {
        let src = quote_identifier(col.sql_column.as_deref().unwrap_or(&col.name))?;
        let alias = quote_identifier(&col.name)?;
        select_parts.push(format!("{src} AS {alias}"));
    }

    let mut params: Vec<Value> = Vec::new();
    let mut where_clauses: Vec<String> = Vec::new();

    if let Some(filters) = request.filters.as_ref() {
        for flt in filters {
            let col = col_map.get(flt.column.as_str()).ok_or_else(|| LakeError {
                status: 400,
                code: "unknown_filter_column".to_string(),
                message: format!(
                    "unknown filter column \"{}\" on table \"{}\"",
                    flt.column, table.name
                ),
            })?;
            let quoted = quote_identifier(col.sql_column.as_deref().unwrap_or(&col.name))?;
            match flt.op {
                LakeFilterOp::Eq
                | LakeFilterOp::Ne
                | LakeFilterOp::Gt
                | LakeFilterOp::Gte
                | LakeFilterOp::Lt
                | LakeFilterOp::Lte => {
                    let val = flt.value.clone().ok_or_else(|| LakeError {
                        status: 400,
                        code: "missing_filter_value".to_string(),
                        message: format!("filter on \"{}\" requires a value", flt.column),
                    })?;
                    let sql_op = match flt.op {
                        LakeFilterOp::Eq => "=",
                        LakeFilterOp::Ne => "!=",
                        LakeFilterOp::Gt => ">",
                        LakeFilterOp::Gte => ">=",
                        LakeFilterOp::Lt => "<",
                        LakeFilterOp::Lte => "<=",
                        _ => unreachable!(),
                    };
                    params.push(val);
                    where_clauses.push(format!(
                        "{quoted} {sql_op} {}",
                        placeholder(manifest.dialect, params.len())
                    ));
                }
                LakeFilterOp::In => {
                    let vals = flt.values.as_ref().ok_or_else(|| LakeError {
                        status: 400,
                        code: "missing_filter_values".to_string(),
                        message: format!(
                            "filter on \"{}\" with op \"in\" requires non-empty values",
                            flt.column
                        ),
                    })?;
                    if vals.is_empty() {
                        return Err(LakeError {
                            status: 400,
                            code: "missing_filter_values".to_string(),
                            message: format!(
                                "filter on \"{}\" with op \"in\" requires non-empty values",
                                flt.column
                            ),
                        });
                    }
                    if vals.len() > 500 {
                        return Err(LakeError {
                            status: 400,
                            code: "too_many_filter_values".to_string(),
                            message: format!(
                                "filter on \"{}\" exceeds maximum 500 IN values",
                                flt.column
                            ),
                        });
                    }
                    let mut phs = Vec::with_capacity(vals.len());
                    for v in vals {
                        params.push(v.clone());
                        phs.push(placeholder(manifest.dialect, params.len()));
                    }
                    where_clauses.push(format!("{quoted} IN ({})", phs.join(", ")));
                }
                LakeFilterOp::IsNull => where_clauses.push(format!("{quoted} IS NULL")),
                LakeFilterOp::IsNotNull => where_clauses.push(format!("{quoted} IS NOT NULL")),
            }
        }
    }

    let limit = match request.limit {
        Some(0) => {
            return Err(LakeError {
                status: 400,
                code: "invalid_limit".to_string(),
                message: "limit must be at least 1".to_string(),
            })
        }
        Some(n) => n.min(max_rows),
        None => max_rows,
    };

    let mut sql = format!(
        "SELECT {} FROM {}",
        select_parts.join(", "),
        quote_identifier(&table.sql_table)?
    );
    if !where_clauses.is_empty() {
        sql.push_str(" WHERE ");
        sql.push_str(&where_clauses.join(" AND "));
    }
    params.push(json!(limit));
    sql.push_str(" LIMIT ");
    sql.push_str(&placeholder(manifest.dialect, params.len()));

    Ok(CompiledLakeQuery {
        sql,
        params,
        columns: selected_columns,
    })
}

fn constant_time_eq(a: &str, b: &str) -> bool {
    let ab = a.as_bytes();
    let bb = b.as_bytes();
    let max_len = ab.len().max(bb.len());
    let mut diff = ab.len() ^ bb.len();
    for i in 0..max_len {
        let av = ab.get(i).copied().unwrap_or(0);
        let bv = bb.get(i).copied().unwrap_or(0);
        diff |= usize::from(av ^ bv);
    }
    diff == 0
}

/// Server handler backing the Live Data Lake endpoints.
pub struct LakeHandler {
    manifest: LakeManifest,
    executor: Arc<dyn LakeQueryExecutor>,
    bearer_token: String,
    max_rows: usize,
    manifest_path: String,
    query_path: String,
}

impl LakeHandler {
    pub fn new(
        manifest: LakeManifest,
        executor: Arc<dyn LakeQueryExecutor>,
        bearer_token: impl Into<String>,
    ) -> Self {
        let query_path = if manifest.query_endpoint.trim().is_empty() {
            DEFAULT_LAKE_QUERY_PATH.to_string()
        } else {
            manifest.query_endpoint.clone()
        };
        Self {
            manifest,
            executor,
            bearer_token: bearer_token.into(),
            max_rows: DEFAULT_LAKE_MAX_ROWS,
            manifest_path: DEFAULT_LAKE_MANIFEST_PATH.to_string(),
            query_path,
        }
    }

    #[must_use]
    pub fn with_max_rows(mut self, max_rows: usize) -> Self {
        self.max_rows = max_rows.max(1);
        self
    }

    #[must_use]
    pub fn with_paths(
        mut self,
        manifest_path: impl Into<String>,
        query_path: impl Into<String>,
    ) -> Self {
        self.manifest_path = manifest_path.into();
        self.query_path = query_path.into();
        self
    }

    pub fn verify_authorization(&self, auth_header: Option<&str>) -> bool {
        if self.bearer_token.trim().is_empty() {
            return false;
        }
        let Some(raw) = auth_header.map(str::trim) else {
            return false;
        };
        if raw.len() <= 7 || !raw[..7].eq_ignore_ascii_case("bearer ") {
            return false;
        }
        let token = raw[7..].trim();
        !token.is_empty() && constant_time_eq(token, &self.bearer_token)
    }

    pub fn manifest(&self) -> &LakeManifest {
        &self.manifest
    }

    pub fn manifest_path(&self) -> &str {
        &self.manifest_path
    }

    pub fn query_path(&self) -> &str {
        &self.query_path
    }

    pub async fn execute_query(
        &self,
        request: &LakeQueryRequest,
    ) -> Result<LakeQueryResponse, LakeError> {
        let compiled = compile_lake_select_sql(&self.manifest, request, self.max_rows)?;
        let raw_rows = self
            .executor
            .query(&compiled.sql, &compiled.params)
            .await
            .map_err(|e| LakeError {
                status: 500,
                code: "query_failed".to_string(),
                message: e,
            })?;
        let rows = raw_rows
            .into_iter()
            .map(|row| {
                compiled
                    .columns
                    .iter()
                    .map(|col| row.get(&col.name).cloned().unwrap_or(Value::Null))
                    .collect()
            })
            .collect();
        Ok(LakeQueryResponse {
            table: request.table.clone(),
            columns: compiled.columns,
            rows,
        })
    }
}

#[cfg(feature = "server")]
pub fn lake_router(handler: Arc<LakeHandler>) -> axum::Router {
    use axum::extract::State;
    use axum::http::{header, HeaderMap, StatusCode};
    use axum::response::{IntoResponse, Response};
    use axum::routing::{get, post};
    use axum::Json;

    fn unauthorized_response() -> Response {
        (
            StatusCode::UNAUTHORIZED,
            [
                (
                    header::WWW_AUTHENTICATE,
                    r#"Bearer error="invalid_token""#.to_string(),
                ),
                (header::CACHE_CONTROL, "no-store".to_string()),
            ],
            Json(json!({
                "error": "unauthorized",
                "error_description": "a valid lake reader Bearer token is required"
            })),
        )
            .into_response()
    }

    async fn handle_manifest(
        State(handler): State<Arc<LakeHandler>>,
        headers: HeaderMap,
    ) -> Response {
        let auth = headers
            .get(header::AUTHORIZATION)
            .and_then(|v| v.to_str().ok());
        if !handler.verify_authorization(auth) {
            return unauthorized_response();
        }
        (
            StatusCode::OK,
            [(header::CACHE_CONTROL, "no-store")],
            Json(handler.manifest().clone()),
        )
            .into_response()
    }

    async fn handle_query(
        State(handler): State<Arc<LakeHandler>>,
        headers: HeaderMap,
        Json(request): Json<LakeQueryRequest>,
    ) -> Response {
        let auth = headers
            .get(header::AUTHORIZATION)
            .and_then(|v| v.to_str().ok());
        if !handler.verify_authorization(auth) {
            return unauthorized_response();
        }
        match handler.execute_query(&request).await {
            Ok(resp) => (
                StatusCode::OK,
                [(header::CACHE_CONTROL, "no-store")],
                Json(resp),
            )
                .into_response(),
            Err(err) => {
                let status =
                    StatusCode::from_u16(err.status).unwrap_or(StatusCode::INTERNAL_SERVER_ERROR);
                (
                    status,
                    [(header::CACHE_CONTROL, "no-store")],
                    Json(json!({
                        "error": err.code,
                        "error_description": err.message
                    })),
                )
                    .into_response()
            }
        }
    }

    let manifest_path = handler.manifest_path().to_string();
    let query_path = handler.query_path().to_string();
    axum::Router::new()
        .route(&manifest_path, get(handle_manifest))
        .route(&query_path, post(handle_query))
        .with_state(handler)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::Mutex;

    fn sample_manifest(dialect: LakeDialect) -> LakeManifest {
        LakeManifest {
            protocol_version: LAKE_PROTOCOL_VERSION.to_string(),
            service: "prospect-tracker-db".to_string(),
            revision: "rev-1".to_string(),
            query_endpoint: DEFAULT_LAKE_QUERY_PATH.to_string(),
            dialect,
            tables: vec![LakeTableSchema {
                name: "deal_notes".to_string(),
                sql_table: "deal_notes".to_string(),
                primary_key: vec!["id".to_string()],
                updated_at_column: Some("updated_at".to_string()),
                columns: vec![
                    LakeColumnSchema {
                        name: "id".to_string(),
                        sql_column: None,
                        col_type: LakeColumnType::String,
                        scalar_ref: Some("Identity.UUID".to_string()),
                        nullable: false,
                    },
                    LakeColumnSchema {
                        name: "prospect_id".to_string(),
                        sql_column: None,
                        col_type: LakeColumnType::String,
                        scalar_ref: None,
                        nullable: false,
                    },
                    LakeColumnSchema {
                        name: "note".to_string(),
                        sql_column: None,
                        col_type: LakeColumnType::String,
                        scalar_ref: None,
                        nullable: false,
                    },
                ],
            }],
        }
    }

    struct MockExecutor {
        rows: Vec<HashMap<String, Value>>,
        last_sql: Mutex<Option<(String, Vec<Value>)>>,
    }

    impl LakeQueryExecutor for MockExecutor {
        fn query<'a>(&'a self, sql: &'a str, params: &'a [Value]) -> LakeExecFuture<'a> {
            *self.last_sql.lock().unwrap() = Some((sql.to_string(), params.to_vec()));
            let rows = self.rows.clone();
            Box::pin(async move { Ok(rows) })
        }
    }

    #[test]
    fn compiles_sqlite_and_postgres_selects_and_blocks_injection() {
        let req = LakeQueryRequest {
            table: "deal_notes".to_string(),
            columns: Some(vec!["id".to_string(), "note".to_string()]),
            filters: Some(vec![
                LakeQueryFilter {
                    column: "prospect_id".to_string(),
                    op: LakeFilterOp::In,
                    value: None,
                    values: Some(vec![json!("p_1"), json!("p_2")]),
                },
                LakeQueryFilter {
                    column: "note".to_string(),
                    op: LakeFilterOp::IsNotNull,
                    value: None,
                    values: None,
                },
            ]),
            limit: Some(25),
        };
        let sqlite =
            compile_lake_select_sql(&sample_manifest(LakeDialect::Sqlite), &req, 1000).unwrap();
        assert_eq!(
            sqlite.sql,
            r#"SELECT "id" AS "id", "note" AS "note" FROM "deal_notes" WHERE "prospect_id" IN (?, ?) AND "note" IS NOT NULL LIMIT ?"#
        );
        assert_eq!(sqlite.params, vec![json!("p_1"), json!("p_2"), json!(25)]);

        let pg =
            compile_lake_select_sql(&sample_manifest(LakeDialect::Postgres), &req, 1000).unwrap();
        assert_eq!(
            pg.sql,
            r#"SELECT "id" AS "id", "note" AS "note" FROM "deal_notes" WHERE "prospect_id" IN ($1, $2) AND "note" IS NOT NULL LIMIT $3"#
        );

        let bad_table = LakeQueryRequest {
            table: "deal_notes; DROP TABLE users".to_string(),
            ..LakeQueryRequest::default()
        };
        assert_eq!(
            compile_lake_select_sql(&sample_manifest(LakeDialect::Sqlite), &bad_table, 1000)
                .unwrap_err()
                .status,
            404
        );
    }

    #[cfg(feature = "server")]
    #[tokio::test]
    async fn axum_lake_router_enforces_bearer_auth_and_serves_rows() {
        use axum::body::Body;
        use axum::http::{Request, StatusCode};
        use tower::ServiceExt;

        let mut row = HashMap::new();
        row.insert("id".to_string(), json!("n_1"));
        row.insert("note".to_string(), json!("Great call"));
        let exec = Arc::new(MockExecutor {
            rows: vec![row],
            last_sql: Mutex::new(None),
        });
        let handler = Arc::new(LakeHandler::new(
            sample_manifest(LakeDialect::Sqlite),
            exec.clone(),
            "lake-secret-abc",
        ));
        let app = lake_router(handler);

        // Unauthorized request refused.
        let unauth = app
            .clone()
            .oneshot(
                Request::builder()
                    .uri(DEFAULT_LAKE_MANIFEST_PATH)
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(unauth.status(), StatusCode::UNAUTHORIZED);

        // Authorized manifest fetch succeeds.
        let ok_manifest = app
            .clone()
            .oneshot(
                Request::builder()
                    .uri(DEFAULT_LAKE_MANIFEST_PATH)
                    .header("Authorization", "Bearer lake-secret-abc")
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(ok_manifest.status(), StatusCode::OK);

        // Authorized query returns positional rows.
        let ok_query = app
            .oneshot(
                Request::builder()
                    .method("POST")
                    .uri(DEFAULT_LAKE_QUERY_PATH)
                    .header("Authorization", "Bearer lake-secret-abc")
                    .header("Content-Type", "application/json")
                    .body(Body::from(
                        json!({"table": "deal_notes", "columns": ["id", "note"], "limit": 5})
                            .to_string(),
                    ))
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(ok_query.status(), StatusCode::OK);
        let bytes = axum::body::to_bytes(ok_query.into_body(), 1024 * 64)
            .await
            .unwrap();
        let parsed: LakeQueryResponse = serde_json::from_slice(&bytes).unwrap();
        assert_eq!(parsed.rows, vec![vec![json!("n_1"), json!("Great call")]]);
    }
}
