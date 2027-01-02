//! Search access, table selection and paging are independent of the
//! ranker. PostgreSQL uses tsvector (optionally a vector), SQLite FTS5.

use serde_json::Value;

use super::ranking::{
    bound, page_of, rank_fts, rank_index, scope_forms, FtsInput, RankInput, RankedIndex, SearchRows,
};
use super::shared::{search_sources_of, source_is_tenant_scoped};
use super::{
    fts_query, index_conditions, postgres_query, search_plan, SearchOptions, SearchRequest,
    SearchResult, SearchableDefinition,
};
use crate::auth::Principal;
use crate::orm::plan::Plan;
use crate::orm::sql_host::SqlHost;
use crate::orm::{AccessCaller, Bound, Definition, Dialect, Error};

impl<H: SqlHost> SearchRows for H {
    async fn rows(&self, sql: &str, args: &[Bound]) -> Result<Vec<Vec<Value>>, Error> {
        self.raw(sql, args).await
    }
}

pub(super) fn embeddings_refused(what: &str) -> String {
    format!("{what}: embeddings re-rank and are stored on Postgres alone; a search on SQLite and D1 ranks by its words (D186)")
}

fn param(dialect: Dialect, args: &mut Vec<Bound>, value: Value) -> String {
    args.push(bound(value));
    let prefix = if dialect == Dialect::Sqlite { '?' } else { '$' };
    format!("{prefix}{}", args.len())
}

fn any_of(dialect: Dialect, column: &str, args: &mut Vec<Bound>, values: Vec<Value>) -> String {
    match dialect {
        Dialect::Postgres => {
            let p = param(dialect, args, Value::Array(values));
            format!("{column} = ANY({p}::text[])")
        }
        Dialect::Sqlite => {
            let names: Vec<_> = values
                .into_iter()
                .map(|v| param(dialect, args, v))
                .collect();
            format!("{column} IN ({})", names.join(", "))
        }
    }
}

pub(super) async fn search(
    db: &impl SqlHost,
    definition: &Definition,
    principal: Option<&Principal>,
    request: &SearchRequest,
    options: &SearchOptions,
) -> Result<SearchResult, Error> {
    let (limit, offset) = page_of(request)?;
    let plan = search_plan(&request.q);
    let by_vector = plan.all.is_empty();
    if by_vector && request.vector.is_none() {
        return Ok(SearchResult::default());
    }
    let caller = AccessCaller::of(principal);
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
                Some(permission) => principal.is_some_and(|p| p.permissions.contains(permission)),
                None => true,
            }
        })
        .collect();
    let Some((_, first)) = sources.first() else {
        return Ok(SearchResult::default());
    };
    let dialect = db.dialect();
    let mut args = Vec::new();
    let mut conditions = Vec::new();
    let mut regconfig = String::new();
    let query = match dialect {
        Dialect::Sqlite => {
            if request.vector.is_some() {
                return Err(Error::Invalid(embeddings_refused("search_tables")));
            }
            if options.embeddings.is_some() {
                return Err(Error::Definition(embeddings_refused("search_tables")));
            }
            let Some(phrases) = fts_query(&plan) else {
                return Ok(SearchResult::default());
            };
            phrases
        }
        Dialect::Postgres => {
            regconfig = format!(
                "'{}'::regconfig",
                first.config.as_deref().unwrap_or("simple")
            );
            let query = postgres_query(&plan, &regconfig, &mut |value| {
                param(dialect, &mut args, Value::String(value))
            });
            if !by_vector {
                conditions.push(format!("{} @@ q.q", first.document));
            } else if !plan.none.is_empty() {
                conditions.push(format!("NOT ({} @@ ({query}))", first.document));
            }
            query
        }
    };

    // With grants, require a matching row kept by the same plan that a
    // read of that table uses. The index alone cannot grant access.
    let tables_in = |names: &[&str], args: &mut Vec<Bound>| {
        any_of(
            dialect,
            "si.source_table",
            args,
            names.iter().copied().map(Value::from).collect(),
        )
    };
    if caller.grants.is_none() {
        let tables: Vec<_> = sources.iter().map(|(table, _)| *table).collect();
        conditions.push(tables_in(&tables, &mut args));
    } else {
        let mut session = db.session().clone();
        session.access = Some(caller.clone());
        let mut branches = Vec::new();
        for (table, d) in &sources {
            let target = definition.table(table)?;
            let kept =
                Plan::new(definition, target, &session)?.read_conditions(target, &mut args)?;
            if kept.len() == 1 && kept[0] == "FALSE" {
                continue;
            }
            let name = param(dialect, &mut args, Value::from(*table));
            let mut key = format!("{}.{} = si.source_key", d.table, d.key);
            if dialect == Dialect::Postgres {
                key.push_str("::");
                key.push_str(&d.key_type);
            }
            let mut every = vec![key];
            every.extend(kept);
            branches.push(format!(
                "(si.source_table = {name} AND EXISTS (SELECT 1 FROM {} WHERE {}))",
                d.table,
                every.join(" AND ")
            ));
        }
        if branches.is_empty() {
            return Ok(SearchResult::default());
        }
        conditions.push(format!("({})", branches.join(" OR ")));
    }
    conditions.extend(index_conditions(
        definition,
        &caller,
        sources.iter().copied(),
        &mut args,
        tables_in,
    )?);
    if let Some(scope) = &request.scope {
        conditions.push(any_of(dialect, "si.scope", &mut args, scope_forms(scope)));
    }
    if sources
        .iter()
        .any(|(table, d)| source_is_tenant_scoped(definition, table, d))
    {
        if let Some(tenant) = &db.session().tenant {
            let p = param(dialect, &mut args, Value::from(tenant.tenant_id()));
            conditions.push(format!(r#"si."tenant_id" = {p}"#));
        } else if !db.session().system_bypass {
            return Err(Error::NoTenant(
                "tenant context is required for search_tables".into(),
            ));
        }
        db.ensure_tenant_local(true).await?;
    }

    let ranked = match dialect {
        Dialect::Sqlite => {
            rank_fts(
                db,
                FtsInput {
                    source: first,
                    phrases: &query,
                    conditions,
                    args,
                    limit,
                    offset,
                },
            )
            .await?
        }
        Dialect::Postgres => {
            rank_index(
                db,
                &RankedIndex {
                    index: &first.index,
                    document: &first.document,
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
            .await?
        }
    };
    Ok(ranked.into_result(offset, |table| {
        all.iter().any(|(name, d)| *name == table && d.uuid)
    }))
}
