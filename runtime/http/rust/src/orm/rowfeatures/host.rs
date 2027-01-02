//! Row features keep their access checks on the original repositories.
//! The statements themselves use the driver's session and bound values.

use std::collections::HashSet;
use std::future::Future;

use serde_json::{json, Value};

use super::shared::{
    key_batches, key_field, keys_of, scoped_by_tenant, wake_files_search, RowHost, Sql,
};
use super::RowReferencesDefinition;
use crate::orm::sql_host::{All, Input, SqlHost};
use crate::orm::{AccessCaller, Bound, Definition, Dialect, Error, FindOptions, Marks, Values};

pub(super) trait Reads {
    fn definition(&self) -> &Definition;
    fn in_transaction(&self) -> bool;
    fn find(
        &self,
        table: &str,
        filter: &Values,
        options: &FindOptions,
    ) -> impl Future<Output = Result<Vec<Values>, Error>>;
    fn count(&self, table: &str, filter: &Values) -> impl Future<Output = Result<u64, Error>>;
    fn require_write(&self, table: &str, key: &str) -> impl Future<Output = Result<(), Error>>;
}

pub(super) struct Features<'r, R, H> {
    repositories: &'r R,
    host: H,
    scoped: bool,
}

impl<'r, R: Reads, H: SqlHost> Features<'r, R, H> {
    pub fn new(repositories: &'r R, host: H) -> Self {
        let scoped = host.dialect() == Dialect::Postgres
            && repositories
                .definition()
                .tables
                .iter()
                .any(|t| t.tenant_scoped);
        Self {
            repositories,
            host,
            scoped,
        }
    }

    /// Row features use canonical database keys and literal text,
    /// including filenames that happen to look like a UUID or timestamp.
    /// Only explicitly marked bounds request either normalization.
    async fn bind(&self, sql: &str, args: &[Value]) -> Result<Vec<Bound>, Error> {
        self.host.ensure_tenant_local(self.scoped).await?;
        self.host.session().traced(sql);
        Ok(args
            .iter()
            .map(|value| Bound {
                value: value.clone(),
                marks: Marks::TEXT,
            })
            .collect())
    }
}

impl<R: Reads, H: SqlHost> RowHost for Features<'_, R, H> {
    fn sql(&self) -> Sql {
        match self.host.dialect() {
            Dialect::Postgres => Sql::POSTGRES,
            Dialect::Sqlite => Sql::SQLITE,
        }
    }

    fn tenant_scoped(&self, table: &str) -> bool {
        scoped_by_tenant(self.repositories.definition(), table)
    }

    fn references(&self) -> Option<&RowReferencesDefinition> {
        self.repositories.definition().references.as_ref()
    }

    async fn query(&self, sql: &str, args: &[Value]) -> Result<Vec<Vec<Value>>, Error> {
        let params = self.bind(sql, args).await?;
        self.host.query(Input::feature(sql, &params), All).await
    }

    async fn execute(&self, sql: &str, args: &[Value]) -> Result<u64, Error> {
        let params = self.bind(sql, args).await?;
        self.host.execute_sql(Input::feature(sql, &params)).await
    }

    fn in_transaction(&self) -> bool {
        self.repositories.in_transaction()
    }

    async fn visible_keys(&self, table: &str, keys: &[String]) -> Result<HashSet<String>, Error> {
        let key = key_field(self.repositories.definition(), table)?;
        let mut seen = HashSet::new();
        for (filter, limit) in key_batches(key, keys) {
            let options = FindOptions {
                limit: Some(limit),
                skip_count: true,
                ..FindOptions::default()
            };
            let rows = self.repositories.find(table, &filter, &options).await?;
            seen.extend(keys_of(key, &rows));
        }
        Ok(seen)
    }

    async fn sees(&self, table: &str, key: &str) -> Result<bool, Error> {
        let column = key_field(self.repositories.definition(), table)?;
        let filter = Values::from_iter([(column.to_owned(), json!({ "eq": key }))]);
        Ok(self.repositories.count(table, &filter).await? > 0)
    }

    async fn require_write(&self, table: &str, key: &str) -> Result<(), Error> {
        self.repositories.require_write(table, key).await
    }

    fn files_changed(&self, table: &str) {
        wake_files_search(self.repositories.definition(), table);
    }

    fn user(&self) -> Option<&str> {
        self.host.session().user.as_deref()
    }

    fn subject(&self) -> Option<&str> {
        self.host
            .session()
            .access
            .as_ref()
            .and_then(|a| a.subject.as_deref())
    }

    fn caller(&self) -> Option<&AccessCaller> {
        self.host.session().access.as_ref()
    }

    fn tenant(&self) -> Option<&str> {
        self.host
            .session()
            .tenant
            .as_ref()
            .map(crate::tenancy::TenantContext::tenant_id)
    }

    fn system_bypass(&self) -> bool {
        self.host.session().system_bypass
    }
}
