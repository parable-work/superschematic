//! One search index per environment (#740): cross-database search and worker
//! indexing over a stack's search database (`@stack({ search })`,
//! `outputs.sql.search.environmentIndex`) on Postgres.
//!
//! Each source database (`outputs.sql.search.environment`) keeps its own search
//! index (D155), and its worker copies each indexed row or grant change into
//! the environment's index after its commit ([`index_environment_search`]).
//! [`search_environment`] ranks the environment's index with the shared
//! Postgres ranking query, checking audience and grant reach inside the query.

use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};
use serde_json::{json, Map, Value};

use super::{SearchEmbeddings, SnippetPart, MAX_LIMIT, MAX_OFFSET};
use crate::orm::Error;

/// The object of an environment index row that indexes a record with its
/// conversation and files.
pub const ENVIRONMENT_OBJECT_ROW: &str = "row";

/// The sequence of a source database whose `nextval` versions each copy into
/// the environment's index.
pub const SEARCH_ENVIRONMENT_SEQUENCE: &str = "search_environment_version";

/// The environment's search index as a search database's generated `orm.rs`
/// carries it (`Definition::environment_search`, #740).
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct EnvironmentSearchDefinition {
    /// The index table, quoted.
    pub index: String,
    /// The expression of an index row's weighed words over it as `si`.
    pub document: String,
    /// The text search configuration its words are in, `simple` when none;
    /// `search_unaccent` folds diacritics.
    #[serde(default)]
    pub config: Option<String>,
    /// Whether the index is a tenant's (#923): each of its rows is one
    /// tenant's, and a search reads the rows of the tenant it runs in.
    #[serde(default)]
    pub tenant_scoped: bool,
}

/// A search of the environment: a search's request, and the databases it keeps
/// to.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct EnvironmentSearchRequest {
    /// The query (#740): words and quoted phrases, prefixes, exclusions and OR.
    pub q: String,
    /// Only these databases, by name; every source when absent.
    pub databases: Option<Vec<String>>,
    /// Only these tables, by type name; every `@searchable` table the caller
    /// may read when absent.
    pub tables: Option<Vec<String>>,
    /// Only rows whose scope is one of these values.
    pub scope: Option<Vec<String>>,
    /// At most this many hits (20 unless set, at most 100).
    pub limit: Option<i64>,
    /// Hits to skip (at most 10000).
    pub offset: Option<i64>,
    /// A query embedding, of [`SearchEmbeddings::model`].
    pub vector: Option<Vec<f64>>,
}

/// One hit of an environment search: a search's hit, and the database its row
/// is of.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct EnvironmentSearchHit {
    /// The database's name in the stack.
    pub database: String,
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

/// A page of environment search hits.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct EnvironmentSearchResult {
    /// The hits.
    pub items: Vec<EnvironmentSearchHit>,
    /// How many rows match, of those the caller may read.
    pub total: u64,
    /// Whether rows follow the page.
    pub more: bool,
    /// Whether embeddings re-ranked the first hits.
    pub reranked: bool,
}

/// What [`search_environment`] takes beside the index and the sources.
#[derive(Clone, Debug, Default)]
pub struct EnvironmentSearchOptions {
    /// The permission each table's rows need, by database name and then by
    /// type name.
    pub permissions: BTreeMap<String, BTreeMap<String, String>>,
    /// Embeddings, off unless set.
    pub embeddings: Option<SearchEmbeddings>,
}

/// Environment-wide search as an MCP tool (#740): what `tools/list` answers of
/// it.
pub fn environment_search_mcp_tool() -> Value {
    json!({
        "name": "search",
        "title": "Search",
        "description": "Finds the rows of every searchable table across the environment's databases that hold all the given words, best first, of those the caller may read: each hit names its database, table and key, with its title and a snippet.",
        "inputSchema": {
            "type": "object",
            "additionalProperties": false,
            "required": ["q"],
            "properties": {
                "q": { "type": "string", "minLength": 1, "description": "The words to find; a row matches when it holds every one." },
                "databases": { "type": "array", "items": { "type": "string" }, "description": "Only these databases, by name." },
                "tables": { "type": "array", "items": { "type": "string" }, "description": "Only these tables, by name." },
                "scope": { "type": "array", "items": { "type": "string" }, "description": "Only rows in this scope, the app's filter: a workspace or a project." },
                "limit": { "type": "integer", "minimum": 1, "maximum": MAX_LIMIT, "description": "At most this many hits; 20 unless set." },
                "offset": { "type": "integer", "minimum": 0, "maximum": MAX_OFFSET, "description": "Hits to skip, for the next page." }
            }
        },
        "annotations": { "readOnlyHint": true, "idempotentHint": true }
    })
}

/// The search a call of [`environment_search_mcp_tool`] asks for, or the
/// refusal of arguments it cannot read.
pub fn environment_search_tool_request(
    args: &Map<String, Value>,
) -> Result<EnvironmentSearchRequest, Error> {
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
                    "search_environment: {name} is a whole number, not {n}"
                ))),
            },
            _ => Ok(None),
        }
    };
    Ok(EnvironmentSearchRequest {
        q: q.clone(),
        databases: strings(args.get("databases")),
        tables: strings(args.get("tables")),
        scope: strings(args.get("scope")),
        limit: number("limit")?,
        offset: number("offset")?,
        vector: None,
    })
}

#[cfg(feature = "postgres")]
pub use pg::*;

#[cfg(feature = "postgres")]
mod pg {
    use std::collections::{BTreeMap, BTreeSet};
    #[cfg(feature = "server")]
    use std::sync::Arc;
    use std::time::SystemTime;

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
    use http::request::Parts;
    #[cfg(feature = "server")]
    use http::{Method, StatusCode};
    use serde_json::{json, Map, Value};

    use super::super::super::plan::Plan;
    use super::super::super::postgres::{
        apply_tenant_local, begin_in_tenant, commit, failure, query_rows, Repositories, Tables,
    };
    use super::super::super::{
        AccessCaller, Bound, Definition, Dialect, Error, FindOptions, OrderBy, Session, Values,
        ACCESS_GRANTS, ACCESS_ROLES,
    };
    use super::super::pg::index_as_system;
    use super::super::ranking::{bound, param, rank_index, scope_forms, RankInput, RankedIndex};
    #[cfg(feature = "server")]
    use super::super::shared::query_pairs;
    use super::super::shared::{source_is_tenant_scoped, text_of};
    use super::super::{
        index_conditions, index_kind, index_search, postgres_query, search_plan, search_sources_of,
        whole_for, Indexed, SearchIndexing, SearchOptions, SearchableDefinition, MAX_LIMIT,
        MAX_OFFSET,
    };
    use super::*;
    use crate::access::reaches_of;
    #[cfg(feature = "server")]
    use crate::auth::Authenticator;
    use crate::auth::{GrantReach, Principal};
    use crate::civil::parse_rfc3339;
    use crate::orm::postgres::PostgresClient;
    #[cfg(feature = "server")]
    use crate::response::error_response;
    #[cfg(feature = "server")]
    use crate::tenancy::tenant_of;
    use crate::tenancy::{current_tenant, TenantContext};
    use crate::uuid62::{parse_uuid, uuid_to_base62};
    use crate::ApiError;

    /// The most rows a grant's copy reads of one path at a time.
    const PAGE: u32 = 1000;

    /// The search database's client and definition (#740): statements run on
    /// `client` as the system against `definition.environment_search`.
    #[derive(Clone, Copy)]
    pub struct EnvironmentIndex<'a, C> {
        /// A Postgres client on the search database.
        pub client: &'a C,
        /// The search database's ORM definition.
        pub definition: &'a Definition,
    }

    impl<'a, C> EnvironmentIndex<'a, C> {
        /// Builds an environment index handle over `client` and `definition`.
        pub fn new(client: &'a C, definition: &'a Definition) -> Self {
            Self { client, definition }
        }

        /// Builds an environment index handle from `repositories`.
        pub fn from_repositories(repositories: &'a Repositories<'_, C>) -> Self
        where
            C: GenericClient + Sync,
        {
            Self {
                client: repositories.client(),
                definition: repositories.definition(),
            }
        }
    }

    /// A source database as its worker copies it (#740): its name in the stack,
    /// and the environment's index.
    #[derive(Clone, Copy)]
    pub struct EnvironmentCopy<'a, C> {
        /// The source database's name in the stack.
        pub database: &'a str,
        /// The search database's index handle.
        pub index: EnvironmentIndex<'a, C>,
    }

    /// A grant as the copy reads it, with its role's reaches.
    #[derive(Clone, Debug)]
    struct CopiedGrant {
        id: String,
        target_type: String,
        target_id: String,
        reaches: BTreeMap<String, Vec<String>>,
    }

    fn id_key(value: &str) -> String {
        parse_uuid(value).map_or_else(|| value.to_owned(), uuid_to_base62)
    }

    fn grants_lock(database: &str) -> String {
        format!("search_environment:{database}:grants")
    }

    fn row_lock(database: &str, table: &str, key: &str) -> String {
        format!("search_environment:{database}:{table}:{key}")
    }

    pub(super) fn resolve_index_definition<'a>(
        definition: &'a Definition,
        what: &str,
    ) -> Result<&'a EnvironmentSearchDefinition, Error> {
        if definition.dialect != Dialect::Postgres {
            return Err(Error::Invalid(format!(
                "{what}: an environment's search index is Postgres's alone (#740); a database on SQLite keeps its own index"
            )));
        }
        definition.environment_search.as_ref().ok_or_else(|| {
            Error::Definition(format!(
                "{what}: the search database holds no environment search index definition"
            ))
        })
    }

    fn copied_grant_row(row: &Values, now: SystemTime) -> bool {
        if row.get("revokedAt").is_some_and(|at| !at.is_null()) {
            return false;
        }
        if row
            .get("endsAt")
            .and_then(Value::as_str)
            .and_then(parse_rfc3339)
            .is_some_and(|ends| ends <= now)
        {
            return false;
        }
        let holder_kind = row.get("holderKind").and_then(Value::as_str).unwrap_or("");
        let target_type = row.get("targetType").and_then(Value::as_str).unwrap_or("");
        holder_kind != "user"
            && target_type != "CalendarFeed"
            && !target_type.starts_with("CalendarFeed;")
    }

    async fn grants_of<C: GenericClient + Sync>(
        system: &Repositories<'_, C>,
        id: Option<&str>,
    ) -> Result<Vec<CopiedGrant>, Error> {
        let Some(grants_table) = system.definition().access_table(ACCESS_GRANTS) else {
            return Ok(Vec::new());
        };
        let mut filter = Values::new();
        filter.insert("revokedAt".to_owned(), json!({ "isNull": true }));
        if let Some(id) = id {
            filter.insert(grants_table.key.clone(), json!({ "eq": id_key(id) }));
        }
        let found = system
            .table(&grants_table.name)?
            .find_many(
                Some(&filter),
                &FindOptions {
                    limit: Some(10_000),
                    skip_count: true,
                    ..Default::default()
                },
            )
            .await?;
        let now = SystemTime::now();
        let kept: Vec<Values> = found
            .rows
            .into_iter()
            .filter(|row| copied_grant_row(row, now))
            .collect();
        if kept.is_empty() {
            return Ok(Vec::new());
        }
        let mut role_names: BTreeSet<String> = BTreeSet::new();
        for row in &kept {
            if let Some(role) = row.get("role").and_then(Value::as_str) {
                role_names.insert(role.to_owned());
            }
        }
        let mut role_reaches: BTreeMap<String, BTreeMap<String, Vec<String>>> = BTreeMap::new();
        if let Some(roles_table) = system.definition().access_table(ACCESS_ROLES) {
            if !role_names.is_empty() {
                let mut role_filter = Values::new();
                role_filter.insert(
                    "name".to_owned(),
                    json!({
                        "in": role_names.iter().cloned().map(Value::String).collect::<Vec<_>>()
                    }),
                );
                let roles = system
                    .table(&roles_table.name)?
                    .find_many(
                        Some(&role_filter),
                        &FindOptions {
                            limit: Some(u32::try_from(role_names.len()).unwrap_or(10_000)),
                            skip_count: true,
                            ..Default::default()
                        },
                    )
                    .await?;
                for role in roles.rows {
                    let Some(name) = role.get("name").and_then(Value::as_str) else {
                        continue;
                    };
                    let entries: Vec<&str> = role
                        .get("reaches")
                        .and_then(Value::as_array)
                        .into_iter()
                        .flatten()
                        .filter_map(Value::as_str)
                        .collect();
                    role_reaches.insert(name.to_owned(), reaches_of(entries));
                }
            }
        }
        let mut out = Vec::with_capacity(kept.len());
        for row in kept {
            let id = row
                .get(&grants_table.key)
                .map(text_of)
                .map(|s| id_key(&s))
                .unwrap_or_default();
            let target_type = row.get("targetType").map(text_of).unwrap_or_default();
            let target_id = row.get("targetId").map(text_of).unwrap_or_default();
            let role = row.get("role").and_then(Value::as_str).unwrap_or_default();
            let reaches = role_reaches.get(role).cloned().unwrap_or_default();
            out.push(CopiedGrant {
                id,
                target_type,
                target_id,
                reaches,
            });
        }
        Ok(out)
    }

    /// The repositories of `tx` as the system: in `tenant`'s rows alone
    /// where the index is a tenant's (#923), else in every tenant's.
    fn system_of<'c, C: GenericClient + Sync>(
        tx: &'c C,
        definition: &'c Definition,
        tenant: Option<&TenantContext>,
    ) -> Result<Repositories<'c, C>, Error> {
        let repositories = Repositories::new(tx, definition)?;
        Ok(match tenant {
            Some(_) => repositories.system_in(tenant),
            None => repositories.as_system(),
        })
    }

    /// The tenant of the environment's index row a copy writes, where the
    /// index is a tenant's (#923): the task's, which a queue's worker sets,
    /// else that of the source's row `sql` reads by `args`, its first
    /// column, as the system. A row that is gone names none
    /// ([`Error::NoTenant`]).
    async fn copied_tenant<S: GenericClient + Sync>(
        client: &mut S,
        source: Option<(String, Vec<Bound>)>,
    ) -> Result<TenantContext, Error> {
        if let Some(tenant) = current_tenant() {
            return Ok(tenant);
        }
        let mut found = None;
        if let Some((sql, args)) = source {
            found = tenants_by(client, &sql, &args).await?.into_iter().next();
        }
        found.ok_or_else(|| {
            Error::NoTenant(
                "tenant context is required for the environment's search index".to_owned(),
            )
        })
    }

    /// The tenants `sql` reads in its first column, as the system in a
    /// transaction of its own.
    async fn tenants_by<S: GenericClient + Sync>(
        client: &mut S,
        sql: &str,
        args: &[Bound],
    ) -> Result<Vec<TenantContext>, Error> {
        let tx = client
            .transaction()
            .await
            .map_err(|err| failure(sql, &err))?;
        index_as_system(&tx, true).await?;
        let rows = query_rows(&tx, sql, args).await?;
        tx.commit().await.map_err(|err| failure(sql, &err))?;
        rows.iter()
            .filter_map(|row| row.first().and_then(Value::as_str))
            .map(|id| {
                TenantContext::restore_for_worker(id)
                    .map_err(|err| Error::Database(format!("{sql}: {err}")))
            })
            .collect()
    }

    fn tenant_bound(tenant: &TenantContext) -> Bound {
        bound(Value::String(tenant.tenant_id().to_owned()))
    }

    /// The condition that names `tenant` in an update or a delete of the
    /// environment's index, its id bound after `args`; nothing where the
    /// index is no tenant's. Row-level security reads the setting it makes
    /// for the statement's transaction, on a client that may hold none: a
    /// condition of no column, it is evaluated before the first row is read.
    fn in_index_tenant(tenant: Option<&TenantContext>, args: &mut Vec<Bound>) -> String {
        let Some(tenant) = tenant else {
            return String::new();
        };
        let id = param(args, Value::String(tenant.tenant_id().to_owned()));
        format!(
            " AND (SELECT set_config('app.tenant_id', {id}::text, true)) = {id}::text AND \"tenant_id\" = {id}::text::uuid"
        )
    }

    /// Every live grant, `tenant`'s where the index is a tenant's, read as
    /// the system in a transaction of its own, which row-level security
    /// needs to show a tenant's.
    async fn live_grants<S: GenericClient + Sync>(
        client: &mut S,
        definition: &Definition,
        tenant: Option<&TenantContext>,
        context: &str,
    ) -> Result<Vec<CopiedGrant>, Error> {
        let tx = client
            .transaction()
            .await
            .map_err(|err| failure(context, &err))?;
        let grants = grants_of(&system_of(&tx, definition, tenant)?, None).await?;
        tx.commit().await.map_err(|err| failure(context, &err))?;
        Ok(grants)
    }

    fn grant_reach_entries(grant: &GrantReach) -> Vec<String> {
        let id = id_key(&grant.id);
        let mut out = vec![id.clone()];
        for (table, paths) in &grant.reaches {
            for path in paths {
                out.push(format!("{id}:{table}:{path}"));
            }
        }
        out
    }

    async fn reach_of_row<C: GenericClient + Sync>(
        system: &Repositories<'_, C>,
        grants: &[CopiedGrant],
        table: &str,
        d: &SearchableDefinition,
        key: &str,
    ) -> Result<Vec<String>, Error> {
        if grants.is_empty() {
            return Ok(Vec::new());
        }
        let Ok(table_def) = system.definition().table(table) else {
            return Ok(Vec::new());
        };
        let repo = system.table(table)?;
        let plan = Plan::new(system.definition(), table_def, system.session())?;
        let wire = if d.uuid { id_key(key) } else { key.to_owned() };
        let wire_id = id_key(&wire);
        let mut out: BTreeSet<String> = BTreeSet::new();
        for grant in grants {
            let gid = id_key(&grant.id);
            if grant.target_type == table && id_key(&grant.target_id) == wire_id {
                out.insert(gid.clone());
            }
            for path in grant.reaches.get(table).into_iter().flatten() {
                if path == "*" {
                    out.insert(format!("{gid}:{table}:*"));
                    continue;
                }
                let Some(mut filter) =
                    plan.reach_filter(table_def, path, &grant.target_type, &grant.target_id)?
                else {
                    continue;
                };
                filter.insert(table_def.key.clone(), json!({ "eq": wire }));
                let found = repo
                    .find_many(
                        Some(&filter),
                        &FindOptions {
                            limit: Some(1),
                            skip_count: true,
                            ..Default::default()
                        },
                    )
                    .await?;
                if !found.rows.is_empty() {
                    out.insert(format!("{gid}:{table}:{path}"));
                }
            }
        }
        Ok(out.into_iter().collect())
    }

    /// Copies the index rows of `keys` into the environment's index: those
    /// of `tenant`, and into its rows, where the index is a tenant's (#923).
    #[allow(clippy::too_many_arguments)]
    async fn copy_rows<S, I>(
        client: &mut S,
        definition: &Definition,
        copy: &EnvironmentCopy<'_, I>,
        tenant: Option<&TenantContext>,
        target: &str,
        table: &str,
        d: &SearchableDefinition,
        keys: &[String],
        grants: Option<&[CopiedGrant]>,
    ) -> Result<BTreeSet<String>, Error>
    where
        S: GenericClient + Sync,
        I: GenericClient + Sync,
    {
        let mut copied_keys: BTreeSet<String> = BTreeSet::new();
        if keys.is_empty() {
            return Ok(copied_keys);
        }
        let owned_grants = match grants {
            Some(live) => live.to_vec(),
            None => live_grants(client, definition, tenant, "index_environment_search").await?,
        };
        let failed = |err: &tokio_postgres::Error| failure("index_environment_search", err);
        let tenant_scoped = source_is_tenant_scoped(definition, table, d);
        let source_tenant = tenant.filter(|_| tenant_scoped);
        let of_tenant = source_tenant.map_or("", |_| " AND si.\"tenant_id\" = $3::text::uuid");
        let read_sql = format!(
            "SELECT v.version, si.title, si.body, si.comments, si.files, si.scope, si.audience::text[] AS audience, si.agents, si.text_hash, si.embedding, si.embedding_model, si.source_key IS NOT NULL AS present
             FROM (SELECT nextval('{SEARCH_ENVIRONMENT_SEQUENCE}') AS version) AS v
             LEFT JOIN {} AS si ON si.source_table = $1 AND si.source_key = $2{of_tenant}",
            d.index
        );
        // The index's client may hold no transaction, so the insert names the
        // tenant row-level security reads itself, as a queue's does.
        let (scope, column, value, conflict) = match tenant {
            Some(_) => (
                "WITH _tenant_scope AS MATERIALIZED (SELECT set_config('app.tenant_id', $17::text, true) AS _tid) ",
                "\"tenant_id\", ",
                "(SELECT _tid::uuid FROM _tenant_scope), ",
                "\"tenant_id\", ",
            ),
            None => ("", "", "", ""),
        };
        let upsert_sql = format!(
            "{scope}INSERT INTO {target} AS e ({column}database, source_table, source_key, object, title, body, comments, files, scope, audience, agents, reach, text_hash, embedding, embedding_model, version, indexed_at)
             VALUES ({value}$1, $2, $3, $4, $5, $6, $7, $8, $9, $10::text[]::uuid[], $11, $12::text[], $13, $14::float8[], $15, $16, now())
             ON CONFLICT ({conflict}database, source_table, source_key, object) DO UPDATE SET
               title = EXCLUDED.title, body = EXCLUDED.body, comments = EXCLUDED.comments, files = EXCLUDED.files, scope = EXCLUDED.scope,
               audience = EXCLUDED.audience, agents = EXCLUDED.agents, reach = EXCLUDED.reach, text_hash = EXCLUDED.text_hash,
               embedding = EXCLUDED.embedding, embedding_model = EXCLUDED.embedding_model, version = EXCLUDED.version, indexed_at = EXCLUDED.indexed_at
             WHERE e.version < EXCLUDED.version"
        );
        let unique: BTreeSet<&str> = keys.iter().map(String::as_str).collect();
        for key in unique {
            let tx = client.transaction().await.map_err(|err| failed(&err))?;
            index_as_system(&tx, tenant_scoped).await?;
            tx.execute(
                "SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 0))",
                &[&grants_lock(copy.database)],
            )
            .await
            .map_err(|err| failed(&err))?;
            tx.execute(
                "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))",
                &[&row_lock(copy.database, table, key)],
            )
            .await
            .map_err(|err| failed(&err))?;
            let mut read_args = vec![
                bound(Value::String(table.to_owned())),
                bound(Value::String(key.to_owned())),
            ];
            read_args.extend(source_tenant.map(tenant_bound));
            let read = query_rows(&tx, &read_sql, &read_args).await?;
            let Some(row) = read.into_iter().next() else {
                return Err(Error::Database(format!(
                    "index_environment_search: sequence read returned no row for {table}:{key}"
                )));
            };
            let present = row.get(11) == Some(&Value::Bool(true));
            let version = row.first().cloned().unwrap_or(Value::Null);
            let mut args = if present {
                let tx_system = system_of(&tx, definition, tenant)?;
                let reach = reach_of_row(&tx_system, &owned_grants, table, d, key).await?;
                copied_keys.insert(key.to_owned());
                vec![
                    bound(Value::String(copy.database.to_owned())),
                    bound(Value::String(table.to_owned())),
                    bound(Value::String(key.to_owned())),
                    bound(Value::String(ENVIRONMENT_OBJECT_ROW.to_owned())),
                    bound(Value::String(row.get(1).map_or_else(String::new, text_of))),
                    bound(row.get(2).cloned().unwrap_or(Value::Null)),
                    bound(row.get(3).cloned().unwrap_or(Value::Null)),
                    bound(row.get(4).cloned().unwrap_or(Value::Null)),
                    bound(row.get(5).cloned().unwrap_or(Value::Null)),
                    bound(row.get(6).cloned().unwrap_or(Value::Null)),
                    bound(Value::String(
                        row.get(7).map_or_else(|| "followRole".to_owned(), text_of),
                    )),
                    bound(Value::Array(reach.into_iter().map(Value::String).collect())),
                    bound(row.get(8).cloned().unwrap_or(Value::Null)),
                    bound(row.get(9).cloned().unwrap_or(Value::Null)),
                    bound(row.get(10).cloned().unwrap_or(Value::Null)),
                    bound(version),
                ]
            } else {
                // A tombstone: found by no search, it holds off a late write of the row.
                vec![
                    bound(Value::String(copy.database.to_owned())),
                    bound(Value::String(table.to_owned())),
                    bound(Value::String(key.to_owned())),
                    bound(Value::String(ENVIRONMENT_OBJECT_ROW.to_owned())),
                    bound(Value::String(String::new())),
                    bound(Value::Null),
                    bound(Value::Null),
                    bound(Value::Null),
                    bound(Value::Null),
                    bound(Value::Array(Vec::new())),
                    bound(Value::String("none".to_owned())),
                    bound(Value::Array(Vec::new())),
                    bound(Value::Null),
                    bound(Value::Null),
                    bound(Value::Null),
                    bound(version),
                ]
            };
            args.extend(tenant.map(tenant_bound));
            query_rows(copy.index.client, &upsert_sql, &args).await?;
            tx.commit().await.map_err(|err| failed(&err))?;
        }
        Ok(copied_keys)
    }

    async fn copy_grant<S, I>(
        client: &mut S,
        definition: &Definition,
        copy: &EnvironmentCopy<'_, I>,
        tenant: Option<&TenantContext>,
        target: &str,
        key: &str,
    ) -> Result<(), Error>
    where
        S: GenericClient + Sync,
        I: GenericClient + Sync,
    {
        let failed = |err: &tokio_postgres::Error| failure("index_environment_search", err);
        let id = id_key(key);
        let tx = client.transaction().await.map_err(|err| failed(&err))?;
        tx.execute(
            "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))",
            &[&grants_lock(copy.database)],
        )
        .await
        .map_err(|err| failed(&err))?;
        let mut remove_args = vec![
            bound(Value::String(copy.database.to_owned())),
            bound(Value::String(id)),
        ];
        let of_tenant = in_index_tenant(tenant, &mut remove_args);
        let remove_sql = format!(
            "UPDATE {target} SET reach = ARRAY(SELECT e FROM unnest(reach) AS e WHERE e <> $2 AND left(e, length($2) + 1) <> $2 || ':' ORDER BY e)
             WHERE database = $1 AND EXISTS (SELECT 1 FROM unnest(reach) AS e WHERE e = $2 OR left(e, length($2) + 1) = $2 || ':'){of_tenant}"
        );
        query_rows(copy.index.client, &remove_sql, &remove_args).await?;
        let tx_system = system_of(&tx, definition, tenant)?;
        let grants = grants_of(&tx_system, Some(key)).await?;
        if let Some(grant) = grants.into_iter().next() {
            let sources: BTreeMap<&str, &SearchableDefinition> =
                search_sources_of(definition).into_iter().collect();
            // Adds the entry to the reach of the table's rows, of `keys` alone
            // when there are some.
            let add = async |table: &str, entry: &str, keys: Option<Vec<Value>>| {
                let mut args = vec![
                    bound(Value::String(copy.database.to_owned())),
                    bound(Value::String(table.to_owned())),
                    bound(Value::String(entry.to_owned())),
                ];
                let of_keys = keys.map_or_else(String::new, |keys| {
                    let keys = param(&mut args, Value::Array(keys));
                    format!(" AND source_key = ANY({keys}::text[])")
                });
                let of_tenant = in_index_tenant(tenant, &mut args);
                let sql = format!(
                    "UPDATE {target} SET reach = ARRAY(SELECT DISTINCT e FROM unnest(array_append(COALESCE(reach, '{{}}'), $3)) AS e ORDER BY e)
                     WHERE database = $1 AND source_table = $2 AND object = '{ENVIRONMENT_OBJECT_ROW}' AND text_hash IS NOT NULL{of_keys}{of_tenant}"
                );
                query_rows(copy.index.client, &sql, &args).await
            };
            let held = |d: &SearchableDefinition, value: &str| -> String {
                if d.uuid {
                    parse_uuid(value)
                        .map_or_else(|| value.to_owned(), |u| u.hyphenated().to_string())
                } else {
                    value.to_owned()
                }
            };
            let gid = id_key(&grant.id);
            if let Some(own) = sources.get(grant.target_type.as_str()) {
                let target_key = held(own, &grant.target_id);
                add(
                    &grant.target_type,
                    &gid,
                    Some(vec![Value::String(target_key)]),
                )
                .await?;
            }
            for (table, paths) in &grant.reaches {
                let Some(d) = sources.get(table.as_str()) else {
                    continue;
                };
                let Ok(table_def) = definition.table(table) else {
                    continue;
                };
                let repo = tx_system.table(table)?;
                let plan = Plan::new(definition, table_def, tx_system.session())?;
                for path in paths {
                    let entry = format!("{gid}:{table}:{path}");
                    if path == "*" {
                        add(table, &entry, None).await?;
                        continue;
                    }
                    let Some(filter) =
                        plan.reach_filter(table_def, path, &grant.target_type, &grant.target_id)?
                    else {
                        continue;
                    };
                    let mut offset: u32 = 0;
                    loop {
                        let found = repo
                            .find_many(
                                Some(&filter),
                                &FindOptions {
                                    order_by: vec![OrderBy::asc(&table_def.key)],
                                    limit: Some(PAGE),
                                    offset: Some(offset),
                                    skip_count: true,
                                    ..Default::default()
                                },
                            )
                            .await?;
                        let count = found.rows.len();
                        if count > 0 {
                            let keys: Vec<Value> = found
                                .rows
                                .iter()
                                .filter_map(|row| row.get(&table_def.key))
                                .map(|val| Value::String(held(d, &text_of(val))))
                                .collect();
                            add(table, &entry, Some(keys)).await?;
                        }
                        if count < PAGE as usize {
                            break;
                        }
                        offset = offset.saturating_add(PAGE);
                    }
                }
            }
        }
        tx.commit().await.map_err(|err| failed(&err))?;
        Ok(())
    }

    /// What the worker of a source database's `@searchable` queue runs for each
    /// message when the database's index rows are copied into the environment's
    /// (#740): [`index_search`], then the copy of that row, or of the grant a
    /// grants table's message names.
    ///
    /// Where the environment's index is a tenant's (#923) the copy is written
    /// in the task's tenant, which the queue's worker sets, else in the
    /// tenant of the source's own row.
    pub async fn index_environment_search<S, I>(
        client: &mut S,
        definition: &Definition,
        copy: &EnvironmentCopy<'_, I>,
        message: &SearchIndexing,
        options: &SearchOptions,
    ) -> Result<Indexed, Error>
    where
        S: GenericClient + Sync,
        I: GenericClient + Sync,
    {
        if definition.dialect != Dialect::Postgres {
            return Err(Error::Invalid(
                "index_environment_search: an environment's search index is Postgres's alone (#740); a database on SQLite keeps its own index".to_owned(),
            ));
        }
        let env_def = resolve_index_definition(copy.index.definition, "index_environment_search")?;
        if let Some(grants_table) = definition.access_table(ACCESS_GRANTS) {
            if message.source_table == grants_table.name {
                let tenant = if env_def.tenant_scoped {
                    let source = grants_table.tenant_scoped.then(|| {
                        let sql = format!(
                            "SELECT \"{}\"::text FROM {} WHERE {}::text = $1",
                            grants_table.tenant_column_name(),
                            grants_table.table,
                            grants_table.key_column().column,
                        );
                        (sql, vec![bound(Value::String(message.source_key.clone()))])
                    });
                    Some(copied_tenant(client, source).await?)
                } else {
                    None
                };
                copy_grant(
                    client,
                    definition,
                    copy,
                    tenant.as_ref(),
                    &env_def.index,
                    &message.source_key,
                )
                .await?;
                return Ok(Indexed::Grant);
            }
        }
        let done = index_search(client, definition, message, options).await?;
        if done == Indexed::Unknown {
            return Ok(done);
        }
        let Some((_, d)) = search_sources_of(definition)
            .into_iter()
            .find(|(name, _)| *name == message.source_table)
        else {
            return Ok(Indexed::Unknown);
        };
        let tenant = if env_def.tenant_scoped {
            let source = source_is_tenant_scoped(definition, &message.source_table, d).then(|| {
                let sql = format!(
                    "SELECT \"tenant_id\"::text FROM {} WHERE source_table = $1 AND source_key = $2",
                    d.index
                );
                let key = [&message.source_table, &message.source_key];
                (sql, key.map(|text| bound(Value::String(text.clone()))).to_vec())
            });
            Some(copied_tenant(client, source).await?)
        } else {
            None
        };
        copy_rows(
            client,
            definition,
            copy,
            tenant.as_ref(),
            &env_def.index,
            &message.source_table,
            d,
            std::slice::from_ref(&message.source_key),
            None,
        )
        .await?;
        Ok(done)
    }

    /// Copies every index row of the source database, or of `tables`, into the
    /// environment's index again (#740), `batch` rows at a time (500 unless
    /// set), with the reach of its grants as they stand; then deletes stale
    /// rows and tombstones. Answers how many rows it copied.
    ///
    /// Where the environment's index is a tenant's (#923) it reindexes the
    /// task's tenant, and with none each tenant the source's index holds a
    /// row of, one at a time. It never bypasses the index's policies, so a
    /// tenant with no row left in the source keeps its stale rows until a
    /// reindex runs in it.
    pub async fn reindex_environment_search<S, I>(
        client: &mut S,
        definition: &Definition,
        copy: &EnvironmentCopy<'_, I>,
        tables: Option<&[String]>,
        batch: Option<u32>,
    ) -> Result<u64, Error>
    where
        S: GenericClient + Sync,
        I: GenericClient + Sync,
    {
        if definition.dialect != Dialect::Postgres {
            return Err(Error::Invalid(
                "reindex_environment_search: an environment's search index is Postgres's alone (#740); a database on SQLite keeps its own index".to_owned(),
            ));
        }
        let env_def =
            resolve_index_definition(copy.index.definition, "reindex_environment_search")?;
        if !env_def.tenant_scoped {
            return reindex_in(client, definition, copy, env_def, None, tables, batch).await;
        }
        let tenants = match current_tenant() {
            Some(tenant) => vec![tenant],
            None => tenants_of_source(client, definition).await?,
        };
        let mut count = 0;
        for tenant in &tenants {
            count += reindex_in(
                client,
                definition,
                copy,
                env_def,
                Some(tenant),
                tables,
                batch,
            )
            .await?;
        }
        Ok(count)
    }

    /// The tenants whose rows the source's search indexes hold.
    async fn tenants_of_source<S: GenericClient + Sync>(
        client: &mut S,
        definition: &Definition,
    ) -> Result<Vec<TenantContext>, Error> {
        let mut indexes: BTreeSet<&str> = BTreeSet::new();
        for (table, d) in search_sources_of(definition) {
            if !source_is_tenant_scoped(definition, table, d) {
                return Err(Error::NoTenant(format!(
                    "tenant context is required to copy {table}, whose rows name none"
                )));
            }
            indexes.insert(&d.index);
        }
        if indexes.is_empty() {
            return Ok(Vec::new());
        }
        let selects: Vec<String> = indexes
            .iter()
            .map(|index| format!("SELECT DISTINCT \"tenant_id\"::text FROM {index}"))
            .collect();
        let sql = format!("{} ORDER BY 1", selects.join(" UNION "));
        tenants_by(client, &sql, &[]).await
    }

    /// Reindexes the rows of `tenant`, or of an index that is no tenant's.
    async fn reindex_in<S, I>(
        client: &mut S,
        definition: &Definition,
        copy: &EnvironmentCopy<'_, I>,
        env_def: &EnvironmentSearchDefinition,
        tenant: Option<&TenantContext>,
        tables: Option<&[String]>,
        batch: Option<u32>,
    ) -> Result<u64, Error>
    where
        S: GenericClient + Sync,
        I: GenericClient + Sync,
    {
        let batch = batch.unwrap_or(500).max(1);
        let failed = |err: &tokio_postgres::Error| failure("reindex_environment_search", err);
        let grants = live_grants(client, definition, tenant, "reindex_environment_search").await?;
        let mut count: u64 = 0;
        for (table, d) in search_sources_of(definition) {
            if tables.is_some_and(|wanted| !wanted.iter().any(|t| t == table)) {
                continue;
            }
            let tenant_scoped = source_is_tenant_scoped(definition, table, d);
            let mut kept: Vec<Value> = Vec::new();
            let mut after: Option<String> = None;
            loop {
                let mut args = vec![bound(Value::String(table.to_owned()))];
                let mut of_rows = String::new();
                if let Some(after) = &after {
                    let after = param(&mut args, Value::String(after.clone()));
                    of_rows += &format!(" AND source_key > {after}");
                }
                if let Some(tenant) = tenant.filter(|_| tenant_scoped) {
                    let id = param(&mut args, Value::String(tenant.tenant_id().to_owned()));
                    of_rows += &format!(" AND \"tenant_id\" = {id}::text::uuid");
                }
                let sql = format!(
                    "SELECT source_key FROM {} WHERE source_table = $1{of_rows} ORDER BY source_key LIMIT {batch}",
                    d.index
                );
                let tx = client.transaction().await.map_err(|err| failed(&err))?;
                index_as_system(&tx, tenant_scoped).await?;
                let rows = query_rows(&tx, &sql, &args).await?;
                tx.commit().await.map_err(|err| failed(&err))?;
                let keys: Vec<String> = rows.iter().map(|row| text_of(&row[0])).collect();
                let copied = copy_rows(
                    client,
                    definition,
                    copy,
                    tenant,
                    &env_def.index,
                    table,
                    d,
                    &keys,
                    Some(&grants),
                )
                .await?;
                count += copied.len() as u64;
                for key in &keys {
                    kept.push(Value::String(key.clone()));
                }
                if rows.len() < batch as usize {
                    break;
                }
                after = keys.last().cloned();
            }
            let mut args = vec![
                bound(Value::String(copy.database.to_owned())),
                bound(Value::String(table.to_owned())),
                bound(Value::Array(kept)),
            ];
            let of_tenant = in_index_tenant(tenant, &mut args);
            let delete_sql = format!(
                "DELETE FROM {} WHERE database = $1 AND source_table = $2 AND (text_hash IS NULL OR NOT (source_key = ANY($3::text[]))){of_tenant}",
                env_def.index
            );
            query_rows(copy.index.client, &delete_sql, &args).await?;
        }
        Ok(count)
    }

    /// Searches the environment's index as `principal` (#740): the rows of
    /// `sources`'s `@searchable` tables that match `request.q`, of those
    /// `principal` may read, best first, one page of them, and how many there
    /// are. Access is checked inside the query on the copied audience and
    /// reach columns.
    ///
    /// Where the index is a tenant's (#923) it searches the rows of the
    /// task's tenant, and none with no tenant ([`Error::NoTenant`]):
    /// row-level security reads the tenant of the transaction the index's
    /// client is, so the client is one there.
    pub async fn search_environment<C: GenericClient + Sync>(
        index: &EnvironmentIndex<'_, C>,
        sources: &BTreeMap<String, &Definition>,
        principal: Option<&Principal>,
        request: &EnvironmentSearchRequest,
        options: &EnvironmentSearchOptions,
    ) -> Result<EnvironmentSearchResult, Error> {
        let tenant = current_tenant();
        search_in_tenant(index, sources, tenant.as_ref(), principal, request, options).await
    }

    /// [`search_environment`] for a request, in `tenant`, the one it
    /// resolved: a tenant's index is read in a transaction that names it.
    async fn search_in(
        client: &mut deadpool_postgres::Client,
        definition: &Definition,
        sources: &BTreeMap<String, &Definition>,
        tenant: Option<&TenantContext>,
        principal: &Principal,
        request: &EnvironmentSearchRequest,
        options: &EnvironmentSearchOptions,
    ) -> Result<EnvironmentSearchResult, Error> {
        let scoped = definition
            .environment_search
            .as_ref()
            .is_some_and(|index| index.tenant_scoped);
        let Some(tenant) = tenant.filter(|_| scoped) else {
            let index = EnvironmentIndex::new(&*client, definition);
            return search_in_tenant(&index, sources, None, Some(principal), request, options)
                .await;
        };
        let tx = begin_in_tenant(client, tenant).await?;
        let index = EnvironmentIndex::new(&tx, definition);
        let result = search_in_tenant(
            &index,
            sources,
            Some(tenant),
            Some(principal),
            request,
            options,
        )
        .await?;
        commit(tx).await?;
        Ok(result)
    }

    async fn search_in_tenant<C: GenericClient + Sync>(
        index: &EnvironmentIndex<'_, C>,
        sources: &BTreeMap<String, &Definition>,
        tenant: Option<&TenantContext>,
        principal: Option<&Principal>,
        request: &EnvironmentSearchRequest,
        options: &EnvironmentSearchOptions,
    ) -> Result<EnvironmentSearchResult, Error> {
        let env_def = resolve_index_definition(index.definition, "search_environment")?;
        let limit = whole_for(
            "search_environment",
            request.limit,
            20,
            1,
            MAX_LIMIT,
            "limit",
        )?;
        let offset = whole_for(
            "search_environment",
            request.offset,
            0,
            0,
            MAX_OFFSET,
            "offset",
        )?;
        let plan = search_plan(&request.q);
        if plan.all.is_empty() && request.vector.is_none() {
            return Ok(EnvironmentSearchResult::default());
        }
        for database in request.databases.iter().flatten() {
            if !sources.contains_key(database) {
                return Err(Error::Invalid(format!(
                    "search_environment: {database} is no database of the environment's search"
                )));
            }
        }
        let mut known: BTreeSet<&str> = BTreeSet::new();
        let mut selected: BTreeMap<&str, BTreeMap<&str, &SearchableDefinition>> = BTreeMap::new();
        for (database, def) in sources {
            let all = search_sources_of(def);
            for (table, _) in &all {
                known.insert(*table);
            }
            if request
                .databases
                .as_ref()
                .is_some_and(|dbs| !dbs.iter().any(|d| d == database))
            {
                continue;
            }
            let mut kept: BTreeMap<&str, &SearchableDefinition> = BTreeMap::new();
            for (table, d) in all {
                if request
                    .tables
                    .as_ref()
                    .is_some_and(|tables| !tables.iter().any(|t| t == table))
                {
                    continue;
                }
                if let Some(permission) = options
                    .permissions
                    .get(database)
                    .and_then(|tables| tables.get(table))
                {
                    if !principal.is_some_and(|p| p.permissions.contains(permission)) {
                        continue;
                    }
                }
                kept.insert(table, d);
            }
            if !kept.is_empty() {
                selected.insert(database.as_str(), kept);
            }
        }
        for table in request.tables.iter().flatten() {
            if !known.contains(table.as_str()) {
                return Err(Error::Invalid(format!(
                    "search_environment: {table} is no @searchable table"
                )));
            }
        }
        if selected.is_empty() {
            return Ok(EnvironmentSearchResult::default());
        }
        let regconfig = format!(
            "'{}'::regconfig",
            env_def.config.as_deref().unwrap_or("simple")
        );
        let caller = AccessCaller::of(principal);
        let mut args: Vec<Bound> = Vec::new();
        let by_vector = plan.all.is_empty();
        let query = postgres_query(&plan, &regconfig, &mut |value| {
            param(&mut args, Value::String(value))
        });
        let mut conditions = if !by_vector {
            vec![format!("{} @@ q.q", env_def.document)]
        } else if plan.none.is_empty() {
            Vec::new()
        } else {
            vec![format!("NOT ({} @@ ({query}))", env_def.document)]
        };
        let obj = param(&mut args, Value::String(ENVIRONMENT_OBJECT_ROW.to_owned()));
        conditions.push(format!("si.object = {obj}"));
        let mut branches = Vec::with_capacity(selected.len());
        for (database, kept) in &selected {
            let db_p = param(&mut args, Value::String((*database).to_owned()));
            let names: Vec<Value> = kept
                .keys()
                .map(|t| Value::String((*t).to_owned()))
                .collect();
            let tables_p = param(&mut args, Value::Array(names));
            branches.push(format!(
                "(si.database = {db_p} AND si.source_table = ANY({tables_p}::text[]))"
            ));
        }
        conditions.push(format!("({})", branches.join(" OR ")));
        // A caller with grants: the rows whose reach holds an entry of one of them.
        if let Some(grants) = &caller.grants {
            let entries: BTreeSet<String> = grants.iter().flat_map(grant_reach_entries).collect();
            if entries.is_empty() {
                return Ok(EnvironmentSearchResult::default());
            }
            let p = param(
                &mut args,
                Value::Array(entries.into_iter().map(Value::String).collect()),
            );
            conditions.push(format!("si.reach && {p}::text[]"));
        }
        // Each database's tables say what everyone is of their rows (#1360),
        // so a condition names the database beside the table.
        let kinds: BTreeSet<_> = selected
            .values()
            .flat_map(|tables| tables.values())
            .map(|d| index_kind(&caller, d))
            .collect();
        // One kind needs one condition, whatever the databases.
        let named = if kinds.len() == 1 && !caller.is_link() {
            selected.iter().take(1).collect::<Vec<_>>()
        } else {
            selected.iter().collect()
        };
        let mut kept = Vec::with_capacity(named.len());
        for (database, tables) in named {
            let audience = index_conditions(
                index.definition,
                &caller,
                tables.iter().map(|(table, d)| (*table, *d)),
                &mut args,
                |tables, args| {
                    let names = tables.iter().map(|table| Value::from(*table)).collect();
                    let p = param(args, Value::Array(names));
                    format!("si.source_table = ANY({p}::text[])")
                },
            )?;
            kept.push((*database, audience));
        }
        if let [(_, audience)] = kept.as_slice() {
            conditions.extend(audience.iter().cloned());
        } else {
            let mut branches = Vec::with_capacity(kept.len());
            for (database, audience) in kept {
                let p = param(&mut args, Value::String(database.to_owned()));
                let mut all = vec![format!("si.database = {p}")];
                all.extend(audience);
                branches.push(format!("({})", all.join(" AND ")));
            }
            conditions.push(format!("({})", branches.join(" OR ")));
        }
        if let Some(scope) = &request.scope {
            let p = param(&mut args, Value::Array(scope_forms(scope)));
            conditions.push(format!("si.scope = ANY({p}::text[])"));
        }
        if env_def.tenant_scoped {
            let Some(tenant) = tenant else {
                return Err(Error::NoTenant(
                    "tenant context is required for search_environment".to_owned(),
                ));
            };
            let p = param(&mut args, Value::String(tenant.tenant_id().to_owned()));
            conditions.push(format!("si.\"tenant_id\" = {p}"));
            // This read may be the transaction's first statement.
            let session = Session::default().with_tenant(tenant.clone());
            apply_tenant_local(index.client, &session).await?;
        }
        let ranked = rank_index(
            &PostgresClient::new(index.client, &Session::default(), None),
            &RankedIndex {
                index: &env_def.index,
                document: &env_def.document,
                regconfig: &regconfig,
                databases: true,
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
            "search_environment",
        )
        .await?;
        let offset = u64::try_from(offset).unwrap_or(0);
        let items: Vec<EnvironmentSearchHit> = ranked
            .rows
            .into_iter()
            .map(|row| {
                let database = row.database.unwrap_or_default();
                let uuid = selected
                    .get(database.as_str())
                    .and_then(|tables| tables.get(row.table.as_str()))
                    .is_some_and(|d| d.uuid);
                let key = if uuid {
                    parse_uuid(&row.key).map_or(row.key, uuid_to_base62)
                } else {
                    row.key
                };
                EnvironmentSearchHit {
                    database,
                    table: row.table,
                    key,
                    title: row.title,
                    matched: row.matched,
                    snippet: row.snippet,
                    place: row.place,
                }
            })
            .collect();
        let more = offset + (items.len() as u64) < ranked.total;
        Ok(EnvironmentSearchResult {
            items,
            total: ranked.total,
            more,
            reranked: ranked.reranked,
        })
    }

    /// Runs a call of [`environment_search_mcp_tool`] as `principal`.
    pub async fn call_environment_search_tool<C: GenericClient + Sync>(
        index: &EnvironmentIndex<'_, C>,
        sources: &BTreeMap<String, &Definition>,
        principal: Option<&Principal>,
        args: &Map<String, Value>,
        options: &EnvironmentSearchOptions,
    ) -> Result<EnvironmentSearchResult, Error> {
        let request = environment_search_tool_request(args)?;
        search_environment(index, sources, principal, &request, options).await
    }

    #[cfg(feature = "server")]
    fn environment_request_of(parts: &Parts) -> Result<EnvironmentSearchRequest, ApiError> {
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
                    "search_environment: {name} is a whole number, not {value}"
                ))
            })
        };
        let databases = list("databases");
        let tables = list("tables");
        let scope = list("scope");
        Ok(EnvironmentSearchRequest {
            q: pairs
                .iter()
                .find(|(n, _)| n == "q")
                .map(|(_, v)| v.clone())
                .unwrap_or_default(),
            databases: (!databases.is_empty()).then_some(databases),
            tables: (!tables.is_empty()).then_some(tables),
            scope: (!scope.is_empty()).then_some(scope),
            limit: number("limit")?,
            offset: number("offset")?,
            vector: None,
        })
    }

    /// What [`environment_search_routes`] serves from.
    #[cfg(feature = "server")]
    #[derive(Clone)]
    pub struct EnvironmentSearchRoutes {
        /// The search database's pool and definition.
        pub index: Tables,
        /// Each source database's definition, by its name in the stack.
        pub sources: BTreeMap<String, &'static Definition>,
        /// Establishes the caller of a search.
        pub authenticator: Arc<dyn Authenticator>,
        /// The path the route is at; `/api/search` unless set.
        pub base: Option<String>,
        /// The permissions each table's rows need, and embeddings.
        pub options: EnvironmentSearchOptions,
    }

    #[cfg(feature = "server")]
    impl EnvironmentSearchRoutes {
        /// The route over `index` and `sources`, as `authenticator` establishes
        /// each caller, at `/api/search`.
        pub fn new(
            index: Tables,
            sources: BTreeMap<String, &'static Definition>,
            authenticator: Arc<dyn Authenticator>,
        ) -> Self {
            Self {
                index,
                sources,
                authenticator,
                base: None,
                options: EnvironmentSearchOptions::default(),
            }
        }
    }

    /// The environment search route (#740), as a router the app merges into its
    /// own: `GET {base}?q&databases&tables&scope&limit&offset`, the caller's
    /// search as `{ data: EnvironmentSearchResult }`; 401 with no caller, 400
    /// for a request it cannot read, 405 for another method. A tenant's index
    /// is searched in the tenant the request resolved (#923), and 403 with
    /// none.
    #[cfg(feature = "server")]
    pub fn environment_search_routes(routes: EnvironmentSearchRoutes) -> Router {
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
    async fn serve(
        State(routes): State<Arc<EnvironmentSearchRoutes>>,
        request: Request,
    ) -> Response {
        match answer(&routes, request).await {
            Ok(response) => response,
            Err(err) => error_response(err),
        }
    }

    #[cfg(feature = "server")]
    async fn answer(
        routes: &EnvironmentSearchRoutes,
        request: Request,
    ) -> Result<Response, ApiError> {
        let (parts, _) = request.into_parts();
        if parts.method != Method::GET {
            return Err(ApiError::method_not_allowed("search is a GET"));
        }
        let Some(principal) =
            crate::auth::person_of_request(routes.authenticator.as_ref(), &parts).await?
        else {
            return Err(ApiError::unauthorized("Authentication required"));
        };
        let request = environment_request_of(&parts)?;
        let definition = routes.index.definition()?;
        let mut client = routes.index.pool().get().await.map_err(|err| {
            tracing::error!(error = %err, "Database unreachable");
            ApiError::service_unavailable("The database is temporarily unavailable")
        })?;
        let resolved = tenant_of(&parts.extensions);
        let result = search_in(
            &mut client,
            definition,
            &routes.sources,
            resolved.as_ref(),
            &principal,
            &request,
            &routes.options,
        )
        .await?;
        Ok((StatusCode::OK, Json(json!({ "data": result }))).into_response())
    }

    /// Environment-wide search as a tool of a generated router's MCP endpoint
    /// (#740): [`environment_search_mcp_tool`], each call run as the endpoint's
    /// caller over the search database, in the task's tenant (#923), which the
    /// tenant layer sets for the endpoint's request; a tenant's index is not
    /// searched with none.
    #[derive(Clone)]
    pub struct EnvironmentSearchTool {
        /// The search database's pool and definition.
        pub index: Tables,
        /// Each source database's definition, by its name in the stack.
        pub sources: BTreeMap<String, &'static Definition>,
        /// The permissions each table's rows need, and embeddings.
        pub options: EnvironmentSearchOptions,
    }

    #[async_trait::async_trait]
    impl crate::mcp::EndpointTool for EnvironmentSearchTool {
        fn tool(&self) -> crate::mcp::Tool {
            serde_json::from_value(environment_search_mcp_tool())
                .expect("the environment search tool is a tool")
        }

        async fn call(
            &self,
            principal: &Principal,
            arguments: &Map<String, Value>,
        ) -> Result<crate::mcp::CallOutcome, crate::mcp::ToolError> {
            let failed =
                |err: &dyn std::fmt::Display| crate::mcp::ToolError::Failed(err.to_string().into());
            let definition = self.index.definition().map_err(|err| failed(&err))?;
            let mut client = self.index.pool().get().await.map_err(|err| failed(&err))?;
            let current = current_tenant();
            let found = async {
                let request = environment_search_tool_request(arguments)?;
                search_in(
                    &mut client,
                    definition,
                    &self.sources,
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
    use super::*;

    #[test]
    fn environment_search_tool_reads_databases_and_arguments() {
        let tool = environment_search_mcp_tool();
        assert_eq!(tool["name"], "search");
        assert!(tool["inputSchema"]["properties"]["databases"].is_object());
        let args = json!({
            "q": "walnut",
            "databases": ["east", "west"],
            "tables": ["Unit"],
            "scope": "p1",
            "limit": 10,
            "offset": 5
        });
        let req = environment_search_tool_request(args.as_object().unwrap()).unwrap();
        assert_eq!(req.q, "walnut");
        assert_eq!(
            req.databases,
            Some(vec!["east".to_owned(), "west".to_owned()])
        );
        assert_eq!(req.tables, Some(vec!["Unit".to_owned()]));
        assert_eq!(req.scope, Some(vec!["p1".to_owned()]));
        assert_eq!(req.limit, Some(10));
        assert_eq!(req.offset, Some(5));
        assert!(environment_search_tool_request(&Map::new()).is_err());
    }

    #[test]
    fn environment_search_definition_deserializes() {
        let raw =
            r#"{"index":"environment_search_index","document":"doc","config":"search_unaccent"}"#;
        let def: EnvironmentSearchDefinition = serde_json::from_str(raw).unwrap();
        assert_eq!(def.index, "environment_search_index");
        assert_eq!(def.document, "doc");
        assert_eq!(def.config.as_deref(), Some("search_unaccent"));
    }

    #[test]
    fn environment_search_tool_rejects_fractional_limit_and_offset() {
        let bad_limit = json!({ "q": "walnut", "limit": 1.5 });
        assert!(environment_search_tool_request(bad_limit.as_object().unwrap()).is_err());
        let bad_offset = json!({ "q": "walnut", "offset": 2.25 });
        assert!(environment_search_tool_request(bad_offset.as_object().unwrap()).is_err());
    }

    #[cfg(feature = "postgres")]
    #[test]
    fn resolve_index_definition_refuses_sqlite_and_missing_definition() {
        let sqlite_json = r#"{"dialect":"sqlite","clauses":{"eq":"%s = ?%d","ne":"%s IS NOT ?%d","gt":"%s > ?%d","gte":"%s >= ?%d","lt":"%s < ?%d","lte":"%s <= ?%d","ilike":"LOWER(%s) LIKE LOWER(?%d)","in":"%s IN (%s)","noneOf":"(%s IN (%s)) IS NOT 1","listContains":"1=0","listOverlaps":"1=0","listEq":"%s = ?%d","isNull":"%s IS NULL","isNotNull":"%s IS NOT NULL","search":"LOWER(%s) LIKE LOWER(?%d) ESCAPE '\\'","exists":"EXISTS (%s)","notExists":"NOT EXISTS (%s)","set":"%s = ?%d","setNull":"%s = NULL","pageKey":"page_key.%s","placeholder":"?%d","default":"DEFAULT","or":" OR ","group":"(%s)","where":" WHERE ","and":" AND ","orderBy":" ORDER BY ","orderTerm":"%s %s","limit":" LIMIT %d","offset":" OFFSET %d","changed":"(%s) IS NOT (%s)","never":"0","null":"NULL","setExcluded":"%s = excluded.%s","excluded":"excluded.%s"},"defaultLimit":100,"maxParameters":999,"tables":[]}"#;
        let sqlite_def = crate::orm::Definition::parse(sqlite_json).unwrap();
        let err = pg::resolve_index_definition(&sqlite_def, "search_environment").unwrap_err();
        assert!(err.to_string().contains("SQLite"));

        let pg_json = sqlite_json.replace("\"sqlite\"", "\"postgres\"");
        let pg_def = crate::orm::Definition::parse(&pg_json).unwrap();
        let err = pg::resolve_index_definition(&pg_def, "search_environment").unwrap_err();
        assert!(err
            .to_string()
            .contains("environment search index definition"));
    }
}
