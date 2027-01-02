//! Read-only Perceptions API client for standalone applications authenticated
//! with a delegated OIDC Bearer access token (`perceptions:read` scope).
//!
//! Uses a pluggable [`PerceptionsTransport`] trait for deterministic offline
//! testing and ships [`ReqwestPerceptionsTransport`] under the `http-client`
//! feature (supporting optional custom CA PEM files for local/Premises clusters).

use std::collections::{HashMap, HashSet};
use std::future::Future;
use std::pin::Pin;
use std::sync::Arc;

use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

pub const DEFAULT_PERCEPTIONS_PATH_PREFIX: &str = "/api/v1/perceptions";
const MAX_IDS_BATCH: usize = 200;

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum PerceptionFilterOp {
    Eq,
    In,
    Contains,
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PerceptionFilter {
    pub column: String,
    pub op: PerceptionFilterOp,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub value: Option<Value>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub values: Option<Vec<Value>>,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "UPPERCASE")]
pub enum PerceptionSortDirection {
    Asc,
    Desc,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PerceptionSortTerm {
    pub column: String,
    pub dir: PerceptionSortDirection,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PerceptionColumn {
    pub name: String,
    #[serde(default)]
    pub scalar_ref: Option<String>,
    pub primitive: String,
    pub sortable: bool,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PerceptionSummary {
    pub concept: String,
    pub handle: String,
    pub entity_key: String,
    pub source_slug: String,
    pub source_id: String,
    pub root_ref_id: String,
    #[serde(default)]
    pub id_column: Option<String>,
    #[serde(default)]
    pub label_column: Option<String>,
    #[serde(default)]
    pub columns: Vec<PerceptionColumn>,
    #[serde(default)]
    pub updated_at: Option<String>,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PerceptionListResult {
    pub source_slug: String,
    pub source_id: String,
    pub root_ref_id: String,
    #[serde(default)]
    pub default_level_path: Vec<String>,
    #[serde(default)]
    pub perceptions: Vec<PerceptionSummary>,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PerceptionLevelSummary {
    pub key: String,
    pub name: String,
    #[serde(default)]
    pub path: Vec<String>,
}

#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PerceptionSchemaResult {
    pub concept: String,
    pub handle: String,
    pub entity_key: String,
    pub source_slug: String,
    pub source_id: String,
    pub root_ref_id: String,
    #[serde(default)]
    pub id_column: Option<String>,
    #[serde(default)]
    pub label_column: Option<String>,
    #[serde(default)]
    pub columns: Vec<PerceptionColumn>,
    #[serde(default)]
    pub levels: Vec<PerceptionLevelSummary>,
    #[serde(default)]
    pub default_level_path: Vec<String>,
    #[serde(default)]
    pub updated_at: Option<String>,
}

#[derive(Clone, Debug, Default, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PerceptionQueryInput {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub q: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ids: Option<Vec<String>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub filters: Option<Vec<PerceptionFilter>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub columns: Option<Vec<String>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub sort: Option<Vec<PerceptionSortTerm>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub level: Option<Vec<String>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub source: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub limit: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub cursor: Option<String>,
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PerceptionQueryResult {
    pub concept: String,
    pub source_slug: String,
    #[serde(default)]
    pub id_column: Option<String>,
    #[serde(default)]
    pub label_column: Option<String>,
    #[serde(default)]
    pub columns: Vec<PerceptionColumn>,
    #[serde(default)]
    pub rows: Vec<Value>,
    pub total_returned: i64,
    #[serde(default)]
    pub next_cursor: Option<String>,
    pub materialized: bool,
    #[serde(default)]
    pub refreshed_at: Option<String>,
}

#[derive(Clone, Debug, PartialEq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PerceptionOption {
    pub value: String,
    pub label: String,
    pub row: Value,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct PerceptionsError {
    pub status: u16,
    pub code: String,
    pub message: String,
}

impl std::fmt::Display for PerceptionsError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "HTTP {} ({}): {}", self.status, self.code, self.message)
    }
}

impl std::error::Error for PerceptionsError {}

#[derive(Clone, Debug)]
pub struct PerceptionsRawResponse {
    pub status: u16,
    pub body: String,
}

pub type PerceptionsFuture<'a> =
    Pin<Box<dyn Future<Output = Result<PerceptionsRawResponse, PerceptionsError>> + Send + 'a>>;

pub trait PerceptionsTransport: Send + Sync {
    fn send<'a>(
        &'a self,
        method: &'a str,
        url: &'a str,
        bearer_token: &'a str,
        json_body: Option<String>,
    ) -> PerceptionsFuture<'a>;
}

// A query may hydrate a page of 200 IDs. Allow a minute for its work
// while keeping the ordinary response bound and connection deadline.
#[cfg(feature = "http-client")]
const PERCEPTIONS: crate::http_client::Policy = crate::http_client::Policy {
    timeout: Some(std::time::Duration::from_secs(60)),
    ..crate::http_client::DEFAULT
};

/// A read-only client with a 60 second deadline and a 1 MiB response
/// limit. An optional CA bundle replaces the system roots.
#[cfg(feature = "http-client")]
#[derive(Clone, Debug)]
pub struct ReqwestPerceptionsTransport {
    client: reqwest::Client,
}

#[cfg(feature = "http-client")]
impl ReqwestPerceptionsTransport {
    pub fn new(ca_file: Option<&str>) -> Result<Self, String> {
        use crate::http_client::{builder, builder_trusting, DEFAULT_TIMEOUT};
        let builder = if let Some(path) = ca_file.map(str::trim).filter(|s| !s.is_empty()) {
            let pem = std::fs::read(path)
                .map_err(|e| format!("failed to read perceptions CA file {path}: {e}"))?;
            builder_trusting(PERCEPTIONS, &pem)
                .map_err(|e| format!("invalid perceptions CA PEM {path}: {e}"))?
        } else {
            builder(PERCEPTIONS)
        };
        let client = builder
            .connect_timeout(DEFAULT_TIMEOUT)
            .build()
            .map_err(|e| format!("failed to build perceptions HTTP client: {e}"))?;
        Ok(Self { client })
    }
}

#[cfg(feature = "http-client")]
impl PerceptionsTransport for ReqwestPerceptionsTransport {
    fn send<'a>(
        &'a self,
        method: &'a str,
        url: &'a str,
        bearer_token: &'a str,
        json_body: Option<String>,
    ) -> PerceptionsFuture<'a> {
        let client = self.client.clone();
        let method = method.to_string();
        let url = url.to_string();
        let bearer = bearer_token.to_string();
        Box::pin(async move {
            let parsed_method =
                reqwest::Method::from_bytes(method.as_bytes()).map_err(|e| PerceptionsError {
                    status: 0,
                    code: "invalid_method".to_string(),
                    message: e.to_string(),
                })?;
            let mut req = client
                .request(parsed_method, &url)
                .bearer_auth(&bearer)
                .header(reqwest::header::ACCEPT, "application/json");
            if let Some(body) = json_body {
                req = req
                    .header(reqwest::header::CONTENT_TYPE, "application/json")
                    .body(body);
            }
            let res = req.send().await.map_err(|e| PerceptionsError {
                status: 0,
                code: "transport_error".to_string(),
                message: e.to_string(),
            })?;
            let status = res.status().as_u16();
            let body = PERCEPTIONS.text(res).await.map_err(|e| PerceptionsError {
                status,
                code: "read_error".to_string(),
                message: e.to_string(),
            })?;
            Ok(PerceptionsRawResponse { status, body })
        })
    }
}

/// Derives the API base URL from an OIDC issuer URL by stripping a trailing
/// `/api/oauth` or `/oauth` mount segment.
#[must_use]
pub fn derive_api_base_url_from_issuer(issuer_url: &str) -> String {
    let trimmed = issuer_url.trim().trim_end_matches('/');
    if let Some(prefix) = trimmed.strip_suffix("/api/oauth") {
        return prefix.to_string();
    }
    if let Some(prefix) = trimmed.strip_suffix("/oauth") {
        return prefix.to_string();
    }
    trimmed.to_string()
}

/// Async client for the read-only Perceptions API.
#[derive(Clone)]
pub struct PerceptionsClient {
    base_url: String,
    path_prefix: String,
    transport: Arc<dyn PerceptionsTransport>,
}

impl PerceptionsClient {
    pub fn with_transport(
        api_base_url: impl Into<String>,
        transport: Arc<dyn PerceptionsTransport>,
    ) -> Result<Self, String> {
        let base_url = api_base_url.into().trim().trim_end_matches('/').to_string();
        if base_url.is_empty() {
            return Err("PerceptionsClient requires a non-empty api_base_url".to_string());
        }
        Ok(Self {
            base_url,
            path_prefix: DEFAULT_PERCEPTIONS_PATH_PREFIX.to_string(),
            transport,
        })
    }

    #[cfg(feature = "http-client")]
    pub fn new(api_base_url: impl Into<String>, ca_file: Option<&str>) -> Result<Self, String> {
        let transport = Arc::new(ReqwestPerceptionsTransport::new(ca_file)?);
        Self::with_transport(api_base_url, transport)
    }

    #[must_use]
    pub fn with_path_prefix(mut self, path_prefix: impl Into<String>) -> Self {
        self.path_prefix = path_prefix.into().trim_end_matches('/').to_string();
        self
    }

    pub async fn list(
        &self,
        access_token: &str,
        source: Option<&str>,
    ) -> Result<PerceptionListResult, PerceptionsError> {
        let mut path = self.path_prefix.clone();
        if let Some(src) = source.map(str::trim).filter(|s| !s.is_empty()) {
            path.push_str("?source=");
            path.push_str(&percent_encode_segment(src));
        }
        self.request_json("GET", &path, access_token, None).await
    }

    pub async fn schema(
        &self,
        access_token: &str,
        concept: &str,
        source: Option<&str>,
    ) -> Result<PerceptionSchemaResult, PerceptionsError> {
        let mut path = format!(
            "{}/{}/schema",
            self.path_prefix,
            percent_encode_segment(concept)
        );
        if let Some(src) = source.map(str::trim).filter(|s| !s.is_empty()) {
            path.push_str("?source=");
            path.push_str(&percent_encode_segment(src));
        }
        self.request_json("GET", &path, access_token, None).await
    }

    pub async fn query(
        &self,
        access_token: &str,
        concept: &str,
        input: &PerceptionQueryInput,
    ) -> Result<PerceptionQueryResult, PerceptionsError> {
        let body = serde_json::to_string(input).map_err(|e| PerceptionsError {
            status: 0,
            code: "encode_error".to_string(),
            message: e.to_string(),
        })?;
        let path = format!(
            "{}/{}/query",
            self.path_prefix,
            percent_encode_segment(concept)
        );
        self.request_json("POST", &path, access_token, Some(body))
            .await
    }

    /// Queries a Concept and maps returned rows to `{ value, label, row }`
    /// options for dropdowns and typeahead selectors.
    pub async fn search_options(
        &self,
        access_token: &str,
        concept: &str,
        q: Option<&str>,
        limit: Option<i64>,
    ) -> Result<Vec<PerceptionOption>, PerceptionsError> {
        let input = PerceptionQueryInput {
            q: q.map(str::trim)
                .filter(|s| !s.is_empty())
                .map(ToString::to_string),
            limit,
            ..PerceptionQueryInput::default()
        };
        let res = self.query(access_token, concept, &input).await?;
        let id_col = res
            .id_column
            .as_deref()
            .filter(|s| !s.is_empty())
            .or_else(|| res.columns.first().map(|c| c.name.as_str()));
        let label_col = res
            .label_column
            .as_deref()
            .filter(|s| !s.is_empty())
            .or(id_col);

        let mut options = Vec::with_capacity(res.rows.len());
        for row in res.rows {
            let Some(id_key) = id_col else { continue };
            let Some(raw_id) = row.get(id_key).and_then(value_as_string) else {
                continue;
            };
            let label = label_col
                .and_then(|k| row.get(k))
                .and_then(value_as_string)
                .filter(|s| !s.is_empty())
                .unwrap_or_else(|| raw_id.clone());
            options.push(PerceptionOption {
                value: raw_id,
                label,
                row,
            });
        }
        Ok(options)
    }

    /// Batch-hydrates Concept rows by ID in chunks of 200, indexed by `idColumn`.
    pub async fn hydrate_by_ids(
        &self,
        access_token: &str,
        concept: &str,
        ids: &[String],
        columns: Option<Vec<String>>,
    ) -> Result<HashMap<String, Value>, PerceptionsError> {
        let mut seen = HashSet::new();
        let mut unique = Vec::new();
        for id in ids {
            let trimmed = id.trim();
            if !trimmed.is_empty() && seen.insert(trimmed.to_string()) {
                unique.push(trimmed.to_string());
            }
        }
        let mut out = HashMap::new();
        if unique.is_empty() {
            return Ok(out);
        }
        for chunk in unique.chunks(MAX_IDS_BATCH) {
            let input = PerceptionQueryInput {
                ids: Some(chunk.to_vec()),
                columns: columns.clone(),
                limit: Some(chunk.len() as i64),
                ..PerceptionQueryInput::default()
            };
            let res = self.query(access_token, concept, &input).await?;
            let Some(id_col) = res
                .id_column
                .as_deref()
                .filter(|s| !s.is_empty())
                .or_else(|| res.columns.first().map(|c| c.name.as_str()))
            else {
                continue;
            };
            for row in res.rows {
                if let Some(id_str) = row.get(id_col).and_then(value_as_string) {
                    out.insert(id_str, row);
                }
            }
        }
        Ok(out)
    }

    async fn request_json<T: serde::de::DeserializeOwned>(
        &self,
        method: &str,
        path: &str,
        access_token: &str,
        json_body: Option<String>,
    ) -> Result<T, PerceptionsError> {
        let token = access_token.trim();
        if token.is_empty() {
            return Err(PerceptionsError {
                status: 401,
                code: "invalid_token".to_string(),
                message: "an access token is required".to_string(),
            });
        }
        let url = format!("{}{}", self.base_url, path);
        let raw = self.transport.send(method, &url, token, json_body).await?;
        if !(200..300).contains(&raw.status) {
            let mut code = "request_failed".to_string();
            let mut message = format!("perceptions API returned HTTP {}", raw.status);
            if let Ok(err_val) = serde_json::from_str::<Value>(&raw.body) {
                if let Some(c) = err_val.get("error").and_then(Value::as_str) {
                    if !c.is_empty() {
                        code = c.to_string();
                    }
                }
                if let Some(d) = err_val
                    .get("error_description")
                    .or_else(|| err_val.get("message"))
                    .and_then(Value::as_str)
                {
                    if !d.is_empty() {
                        message = d.to_string();
                    }
                }
            }
            return Err(PerceptionsError {
                status: raw.status,
                code,
                message,
            });
        }
        serde_json::from_str::<T>(&raw.body).map_err(|e| PerceptionsError {
            status: raw.status,
            code: "decode_error".to_string(),
            message: format!("invalid JSON from perceptions API: {e}"),
        })
    }
}

fn value_as_string(v: &Value) -> Option<String> {
    match v {
        Value::Null => None,
        Value::String(s) => Some(s.clone()),
        Value::Number(n) => Some(n.to_string()),
        Value::Bool(b) => Some(b.to_string()),
        other => Some(json!(other).to_string()),
    }
}

fn percent_encode_segment(input: &str) -> String {
    let mut out = String::with_capacity(input.len());
    for byte in input.as_bytes() {
        let is_unreserved =
            byte.is_ascii_alphanumeric() || matches!(*byte, b'-' | b'_' | b'.' | b'~');
        if is_unreserved {
            out.push(*byte as char);
        } else {
            out.push_str(&format!("%{:02X}", byte));
        }
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::Mutex;

    type HandlerFn =
        Box<dyn Fn(&str, &str, &str, Option<&str>) -> PerceptionsRawResponse + Send + Sync>;

    struct MockTransport {
        handler: HandlerFn,
        calls: Mutex<Vec<(String, String, Option<String>)>>,
    }

    impl MockTransport {
        fn new<F>(f: F) -> Arc<Self>
        where
            F: Fn(&str, &str, &str, Option<&str>) -> PerceptionsRawResponse + Send + Sync + 'static,
        {
            Arc::new(Self {
                handler: Box::new(f),
                calls: Mutex::new(Vec::new()),
            })
        }
    }

    impl PerceptionsTransport for MockTransport {
        fn send<'a>(
            &'a self,
            method: &'a str,
            url: &'a str,
            bearer_token: &'a str,
            json_body: Option<String>,
        ) -> PerceptionsFuture<'a> {
            self.calls.lock().unwrap().push((
                method.to_string(),
                url.to_string(),
                json_body.clone(),
            ));
            let resp = (self.handler)(method, url, bearer_token, json_body.as_deref());
            Box::pin(async move { Ok(resp) })
        }
    }

    #[test]
    fn derives_api_base_url_from_issuer() {
        assert_eq!(
            derive_api_base_url_from_issuer("https://api.example.com/api/oauth"),
            "https://api.example.com"
        );
        assert_eq!(
            derive_api_base_url_from_issuer("https://auth.example.com/oauth/"),
            "https://auth.example.com"
        );
    }

    #[tokio::test]
    async fn search_options_and_hydrate_by_ids_work_end_to_end() {
        let transport = MockTransport::new(|_method, url, bearer, body| {
            assert_eq!(bearer, "tok-abc");
            if url.ends_with("/api/v1/perceptions/prospects/query") {
                let parsed: Value = serde_json::from_str(body.unwrap_or("{}")).unwrap();
                if let Some(ids) = parsed.get("ids").and_then(Value::as_array) {
                    let rows: Vec<Value> = ids
                        .iter()
                        .map(|id| json!({"entity_id": id, "name": format!("Org {}", id.as_str().unwrap())}))
                        .collect();
                    return PerceptionsRawResponse {
                        status: 200,
                        body: json!({
                            "concept": "prospects",
                            "sourceSlug": "perceptions",
                            "idColumn": "entity_id",
                            "labelColumn": "name",
                            "columns": [{"name": "entity_id", "primitive": "String", "sortable": true}],
                            "rows": rows,
                            "totalReturned": rows.len(),
                            "materialized": true
                        })
                        .to_string(),
                    };
                }
                return PerceptionsRawResponse {
                    status: 200,
                    body: json!({
                        "concept": "prospects",
                        "sourceSlug": "perceptions",
                        "idColumn": "entity_id",
                        "labelColumn": "name",
                        "columns": [
                            {"name": "entity_id", "primitive": "String", "sortable": true},
                            {"name": "name", "primitive": "String", "sortable": true}
                        ],
                        "rows": [
                            {"entity_id": "p_1", "name": "Acme Robotics"}
                        ],
                        "totalReturned": 1,
                        "materialized": true
                    })
                    .to_string(),
                };
            }
            PerceptionsRawResponse {
                status: 404,
                body: json!({"error": "not_found", "error_description": "missing"}).to_string(),
            }
        });

        let client =
            PerceptionsClient::with_transport("https://api.example.com/", transport.clone())
                .unwrap();

        let opts = client
            .search_options("tok-abc", "prospects", Some("acme"), Some(10))
            .await
            .unwrap();
        assert_eq!(opts.len(), 1);
        assert_eq!(opts[0].value, "p_1");
        assert_eq!(opts[0].label, "Acme Robotics");

        let ids: Vec<String> = (0..205).map(|i| format!("id_{i}")).collect();
        let hydrated = client
            .hydrate_by_ids("tok-abc", "prospects", &ids, None)
            .await
            .unwrap();
        assert_eq!(hydrated.len(), 205);
        assert_eq!(hydrated["id_204"]["name"], "Org id_204");
        // 1 search_options call + 2 batched hydrate_by_ids calls (200 + 5)
        assert_eq!(transport.calls.lock().unwrap().len(), 3);
    }

    #[tokio::test]
    async fn propagates_oauth_scope_errors() {
        let transport = MockTransport::new(|_, _, _, _| PerceptionsRawResponse {
            status: 403,
            body: json!({
                "error": "insufficient_scope",
                "error_description": "missing perceptions:read"
            })
            .to_string(),
        });
        let client =
            PerceptionsClient::with_transport("https://api.example.com", transport).unwrap();
        let err = client.list("tok-no-scope", None).await.unwrap_err();
        assert_eq!(err.status, 403);
        assert_eq!(err.code, "insufficient_scope");
        assert_eq!(err.message, "missing perceptions:read");
    }
}
