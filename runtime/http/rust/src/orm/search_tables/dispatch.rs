//! The HTTP and MCP interfaces to the same search on either database.

#[cfg(feature = "server")]
use std::sync::Arc;

#[cfg(feature = "server")]
use axum::extract::{Request, State};
#[cfg(feature = "server")]
use axum::response::{IntoResponse, Response};
#[cfg(feature = "server")]
use axum::{Json, Router};
#[cfg(feature = "server")]
use http::{Method, StatusCode};
use serde_json::{Map, Value};

use super::{search_mcp_tool, search_tool_request, SearchOptions, SearchRequest, SearchResult};
#[cfg(feature = "server")]
use crate::auth::Authenticator;
use crate::auth::Principal;
use crate::orm::sql_request::{run, tool_result, Failure, Work};
use crate::orm::store::Store;
#[cfg(feature = "server")]
use crate::ApiError;

/// The HTTP search route.
#[cfg(feature = "server")]
#[derive(Clone)]
pub struct SearchRoutes<T> {
    /// The database and its definition.
    pub tables: T,
    /// Establishes the caller of a search: a session's user, a key's,
    /// a grant's party or agent run (`access::GrantAuthenticator`).
    pub authenticator: Arc<dyn Authenticator>,
    /// The path the route is at; `/api/search` unless set.
    pub base: Option<String>,
    /// The permissions each table's rows need, and embeddings.
    pub options: SearchOptions,
}

#[cfg(feature = "server")]
impl<T> SearchRoutes<T> {
    /// The route over `tables`, as `authenticator` establishes each
    /// caller, at `/api/search`.
    pub fn new(tables: T, authenticator: Arc<dyn Authenticator>) -> Self {
        Self {
            tables,
            authenticator,
            base: None,
            options: SearchOptions::default(),
        }
    }
}

#[cfg(feature = "server")]
pub(super) fn router<T: Into<Store>>(routes: SearchRoutes<T>) -> Router {
    let base = routes
        .base
        .as_deref()
        .unwrap_or("/api/search")
        .trim_end_matches('/');
    let routes = SearchRoutes {
        tables: routes.tables.into(),
        options: routes.options,
        base: None,
        authenticator: routes.authenticator,
    };
    Router::new()
        .route(base, axum::routing::any(serve))
        .with_state(Arc::new(routes))
}

#[cfg(feature = "server")]
async fn serve(State(routes): State<Arc<SearchRoutes<Store>>>, request: Request) -> Response {
    match answer(&routes, request).await {
        Ok(response) => response,
        Err(err) => crate::response::error_response(err),
    }
}

#[cfg(feature = "server")]
async fn answer(routes: &SearchRoutes<Store>, request: Request) -> Result<Response, ApiError> {
    let (parts, _) = request.into_parts();
    if parts.method != Method::GET {
        return Err(ApiError::method_not_allowed("search is a GET"));
    }
    let Some(principal) =
        crate::auth::person_of_request(routes.authenticator.as_ref(), &parts).await?
    else {
        return Err(ApiError::unauthorized("Authentication required"));
    };
    let request = super::shared::request_of(&parts)?;
    let tenant = crate::tenancy::tenant_of(&parts.extensions);
    let result = run(
        routes.tables.clone(),
        tenant,
        Search {
            principal,
            request: Ok::<_, ApiError>(request),
            options: routes.options.clone(),
        },
    )
    .await?;
    Ok((StatusCode::OK, Json(serde_json::json!({"data": result}))).into_response())
}

/// Search as a tool of a generated MCP endpoint.
#[derive(Clone)]
pub struct SearchTool<T> {
    /// The database and its definition.
    pub tables: T,
    /// The permissions each table's rows need, and optional embeddings.
    pub options: SearchOptions,
}

#[async_trait::async_trait]
impl<T: Clone + Send + Sync + Into<Store>> crate::mcp::EndpointTool for SearchTool<T> {
    fn tool(&self) -> crate::mcp::Tool {
        serde_json::from_value(search_mcp_tool()).expect("the search tool is a tool")
    }

    async fn call(
        &self,
        principal: &Principal,
        arguments: &Map<String, Value>,
    ) -> Result<crate::mcp::CallOutcome, crate::mcp::ToolError> {
        let search = Search {
            principal: principal.clone(),
            request: search_tool_request(arguments),
            options: self.options.clone(),
        };
        tool_result(
            run(
                self.tables.clone().into(),
                crate::tenancy::current_tenant(),
                search,
            )
            .await,
        )
    }
}

struct Search<F> {
    principal: Principal,
    // Tool arguments are refused when the store is reached. HTTP parses
    // the query string before acquiring a connection.
    request: Result<SearchRequest, F>,
    options: SearchOptions,
}

impl<F: Failure> Work for Search<F> {
    type Output = SearchResult;
    type Failure = F;

    #[cfg(feature = "postgres")]
    async fn postgres<C: deadpool_postgres::GenericClient + Sync>(
        self,
        db: crate::orm::postgres::Repositories<'_, C>,
    ) -> Result<SearchResult, F> {
        let request = self.request?;
        Ok(super::search_tables(&db, Some(&self.principal), &request, &self.options).await?)
    }

    #[cfg(feature = "sqlite")]
    fn sqlite(self, db: crate::orm::sqlite::Repositories<'_>) -> Result<SearchResult, F> {
        Ok(super::sqlite::search_tables(
            &db,
            Some(&self.principal),
            &self.request?,
            &self.options,
        )?)
    }
}
