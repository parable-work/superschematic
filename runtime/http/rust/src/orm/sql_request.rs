//! Calendar and search requests enter through Store. A tenant-scoped
//! Postgres request borrows one transaction. A SQLite request stays on
//! one connection, off the async executor, with a writer only for edits.

use super::store::Store;
use super::Error;
use crate::tenancy::TenantContext;
use crate::ApiError;

pub(super) trait Failure: From<Error> + Send + 'static {
    #[cfg(feature = "postgres")]
    fn unavailable(err: impl std::fmt::Display) -> Self;
}

impl Failure for Error {
    #[cfg(feature = "postgres")]
    fn unavailable(err: impl std::fmt::Display) -> Self {
        Error::Database(err.to_string())
    }
}

#[cfg(feature = "server")]
impl Failure for ApiError {
    #[cfg(feature = "postgres")]
    fn unavailable(err: impl std::fmt::Display) -> Self {
        tracing::error!(error = %err, "database unreachable");
        ApiError::service_unavailable("The database is temporarily unavailable")
    }
}

pub(super) trait Work: Sized + Send + 'static {
    type Output: Send + 'static;
    type Failure: Failure;

    fn keys(&self, _sqlite: bool) -> bool {
        false
    }

    #[cfg(feature = "sqlite")]
    fn writes(&self) -> bool {
        false
    }

    #[cfg(feature = "postgres")]
    fn postgres<C: deadpool_postgres::GenericClient + Sync>(
        self,
        db: super::postgres::Repositories<'_, C>,
    ) -> impl std::future::Future<Output = Result<Self::Output, Self::Failure>> + Send;

    #[cfg(feature = "sqlite")]
    fn sqlite(self, db: super::sqlite::Repositories<'_>) -> Result<Self::Output, Self::Failure>;
}

pub(super) async fn run<W: Work>(
    store: Store,
    tenant: Option<TenantContext>,
    work: W,
) -> Result<W::Output, W::Failure> {
    match store {
        #[cfg(feature = "postgres")]
        Store::Postgres(tables) => {
            use super::postgres::{begin_in_tenant, commit, tenant_to_set, Repositories};

            let definition = tables.definition()?;
            let mut client = tables.pool().get().await.map_err(W::Failure::unavailable)?;
            let keys = tables.keys().filter(|_| work.keys(false));
            if let Some(tc) = tenant_to_set(definition, tenant.as_ref()) {
                let tx = begin_in_tenant(&mut client, tc).await?;
                let mut db = Repositories::new(&tx, definition)?.with_tenant(tc.clone());
                if let Some(keys) = keys {
                    db = db.with_keys(&**keys);
                }
                let result = work.postgres(db).await?;
                commit(tx).await?;
                Ok(result)
            } else {
                let mut db = Repositories::new(&client, definition)?;
                if let Some(keys) = keys {
                    db = db.with_keys(&**keys);
                }
                work.postgres(db).await
            }
        }
        #[cfg(feature = "sqlite")]
        Store::Sqlite(tables) => {
            let file = std::sync::Arc::clone(tables.database());
            let writes = work.writes();
            let run = move |connection: &rusqlite::Connection| {
                let mut db = super::sqlite::Repositories::new(connection, tables.definition()?)?;
                if let Some(keys) = tables.keys().filter(|_| work.keys(true)) {
                    db = db.with_keys(&**keys);
                }
                if let Some(tc) = tenant {
                    db = db.with_tenant(tc);
                }
                work.sqlite(db)
            };
            if writes {
                file.write_async(run).await
            } else {
                file.read_async(run).await
            }
        }
    }
}

/// The common reply of a calendar or search MCP call. Argument errors
/// stay tool problems. Store failures go back to the endpoint as errors.
pub(super) fn tool_result<T: serde::Serialize>(
    result: Result<T, Error>,
) -> Result<crate::mcp::CallOutcome, crate::mcp::ToolError> {
    match result {
        Ok(answer) => Ok(crate::mcp::CallOutcome::Result(serde_json::json!(answer))),
        Err(Error::Invalid(message)) => Ok(crate::mcp::CallOutcome::Problem(
            crate::response::problem_body(&ApiError::bad_request(message), None),
        )),
        Err(err) => Err(crate::mcp::ToolError::Failed(err.to_string().into())),
    }
}
