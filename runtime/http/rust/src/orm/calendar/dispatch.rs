//! HTTP and MCP entry points shared by the two calendar drivers.

#[cfg(feature = "server")]
use std::sync::Arc;
#[cfg(feature = "server")]
use std::time::SystemTime;

#[cfg(feature = "server")]
use axum::extract::{Request, State};
#[cfg(feature = "server")]
use axum::response::Response;
use serde_json::{Map, Value};

#[cfg(feature = "server")]
use super::shared::{self, Settings};
use super::{calendar_mcp_tool, Calendar, CalendarOptions};
#[cfg(feature = "server")]
use crate::auth::Authenticator;
use crate::auth::Principal;
use crate::orm::sql_request::{run, tool_result, Work};
use crate::orm::store::Store;
use crate::orm::Error;
#[cfg(feature = "server")]
use crate::ApiError;

/// The calendar's HTTP routes.
#[cfg(feature = "server")]
#[derive(Clone)]
pub struct CalendarRoutes<T> {
    /// The database, its definition and its fields' keys.
    pub tables: T,
    /// Establishes the caller of a read and of a feed's issue,
    /// rotation and revocation: the server's authenticator.
    pub authenticator: Arc<dyn Authenticator>,
    /// The path the routes are under; `/api/calendar` unless set.
    pub base: Option<String>,
    /// The permission each source needs, by its name.
    pub options: CalendarOptions,
    /// The window a feed serves, in days before and after now; 31 and
    /// 400 unless set.
    pub feed_days_before: Option<u32>,
    pub feed_days_after: Option<u32>,
    /// The clock; the system's unless set.
    pub now: Option<Arc<dyn Fn() -> SystemTime + Send + Sync>>,
}

#[cfg(feature = "server")]
impl<T> CalendarRoutes<T> {
    /// The routes over `tables`, as `authenticator` establishes each
    /// caller, under `/api/calendar`.
    pub fn new(tables: T, authenticator: Arc<dyn Authenticator>) -> Self {
        Self {
            tables,
            authenticator,
            base: None,
            options: CalendarOptions::default(),
            feed_days_before: None,
            feed_days_after: None,
            now: None,
        }
    }

    fn settings(&self) -> Settings<'_> {
        Settings {
            authenticator: &self.authenticator,
            base: self.base.as_deref(),
            options: &self.options,
            feed_days_before: self.feed_days_before,
            feed_days_after: self.feed_days_after,
            now: self.now.as_ref(),
        }
    }
}

#[cfg(feature = "server")]
pub(super) fn router<T: Into<Store>>(routes: CalendarRoutes<T>) -> axum::Router {
    let base = routes.settings().base();
    let routes = CalendarRoutes {
        tables: routes.tables.into(),
        authenticator: routes.authenticator,
        base: routes.base,
        options: routes.options,
        feed_days_before: routes.feed_days_before,
        feed_days_after: routes.feed_days_after,
        now: routes.now,
    };
    shared::router(&base, Arc::new(routes), axum::routing::any(serve))
}

#[cfg(feature = "server")]
async fn serve(State(routes): State<Arc<CalendarRoutes<Store>>>, request: Request) -> Response {
    match answer(routes, request).await {
        Ok(response) => response,
        Err(err) => crate::response::error_response(err),
    }
}

#[cfg(feature = "server")]
async fn answer(
    routes: Arc<CalendarRoutes<Store>>,
    request: Request,
) -> Result<Response, ApiError> {
    let tenant = crate::tenancy::tenant_of(request.extensions());
    let call = shared::call_of(&routes.settings(), request).await?;
    if let shared::Call::Answer(response) = call {
        return Ok(response);
    }
    run(routes.tables.clone(), tenant, Answer { routes, call }).await
}

#[cfg(feature = "server")]
struct Answer {
    routes: Arc<CalendarRoutes<Store>>,
    call: shared::Call,
}

#[cfg(feature = "server")]
impl Work for Answer {
    type Output = Response;
    type Failure = ApiError;

    fn keys(&self, _: bool) -> bool {
        true
    }

    #[cfg(feature = "sqlite")]
    fn writes(&self) -> bool {
        self.call.writes()
    }

    #[cfg(feature = "postgres")]
    async fn postgres<C: deadpool_postgres::GenericClient + Sync>(
        self,
        repositories: crate::orm::postgres::Repositories<'_, C>,
    ) -> Result<Response, ApiError> {
        shared::answer(
            &self.routes.settings(),
            super::pg::PgHost { repositories },
            self.call,
        )
        .await
    }

    #[cfg(feature = "sqlite")]
    fn sqlite(
        self,
        repositories: crate::orm::sqlite::Repositories<'_>,
    ) -> Result<Response, ApiError> {
        super::sqlite::now(shared::answer(
            &self.routes.settings(),
            super::sqlite::SqliteHost { repositories },
            self.call,
        ))
    }
}

/// The calendar as a tool of a generated MCP endpoint.
#[derive(Clone)]
pub struct CalendarTool<T> {
    /// The database and its definition.
    pub tables: T,
    /// The permission each source needs.
    pub options: CalendarOptions,
}

#[async_trait::async_trait]
impl<T: Clone + Send + Sync + Into<Store>> crate::mcp::EndpointTool for CalendarTool<T> {
    fn tool(&self) -> crate::mcp::Tool {
        serde_json::from_value(calendar_mcp_tool()).expect("the calendar tool is a tool")
    }

    async fn call(
        &self,
        principal: &Principal,
        arguments: &Map<String, Value>,
    ) -> Result<crate::mcp::CallOutcome, crate::mcp::ToolError> {
        let call = Call {
            principal: principal.clone(),
            arguments: arguments.clone(),
            options: self.options.clone(),
        };
        tool_result(
            run(
                self.tables.clone().into(),
                crate::tenancy::current_tenant(),
                call,
            )
            .await,
        )
    }
}

struct Call {
    principal: Principal,
    arguments: Map<String, Value>,
    options: CalendarOptions,
}

impl Work for Call {
    type Output = Calendar;
    type Failure = Error;

    // The SQLite tool uses the file's field keys; the Postgres tool
    // keeps its existing session without field keys.
    fn keys(&self, sqlite: bool) -> bool {
        sqlite
    }

    #[cfg(feature = "postgres")]
    async fn postgres<C: deadpool_postgres::GenericClient + Sync>(
        self,
        db: crate::orm::postgres::Repositories<'_, C>,
    ) -> Result<Calendar, Error> {
        super::call_calendar_tool(&db, Some(&self.principal), &self.arguments, &self.options).await
    }

    #[cfg(feature = "sqlite")]
    fn sqlite(self, db: crate::orm::sqlite::Repositories<'_>) -> Result<Calendar, Error> {
        super::sqlite::call_calendar_tool(
            &db,
            Some(&self.principal),
            &self.arguments,
            &self.options,
        )
    }
}
