//! Direct lookups for a generated API without an identity store.

use std::collections::{BTreeSet, HashMap};
use std::sync::{Arc, Mutex, PoisonError};
use std::time::Duration;

use async_trait::async_trait;
use tokio::time::Instant;

use super::{check_tenant_id, normalize_host, TenantError, TenantHostLookup, TenantKeyLookup};
use crate::sql_text::quote_identifier;

const HIT_TTL: Duration = Duration::from_secs(2);
const MISS_TTL: Duration = Duration::from_millis(500);
const CAPACITY: usize = 512;
// A DNS host is at most 253 bytes. Never retain oversized request data.
const MAX_CACHE_KEY: usize = 253;

/// A generated API's direct tenant lookup, bound to one database and
/// one table. Share it via `Arc` between requests. Host and key lookups
/// each cache up to 512 results for two seconds (hits) or 500 ms (misses).
/// Times run from the start of the lookup. Errors are never cached.
pub struct DatabaseLookup {
    backend: Backend,
    host: Option<Query>,
    key: Query,
}

enum Backend {
    #[cfg(feature = "postgres")]
    Postgres(crate::postgres::Pool),
    #[cfg(feature = "sqlite")]
    Sqlite(Arc<crate::orm::sqlite::Database>),
}

impl DatabaseLookup {
    /// Resolve tenants in a Postgres table, using a transaction-local
    /// bypass of tenant row security for this statement only.
    #[cfg(feature = "postgres")]
    pub fn postgres(
        pool: crate::postgres::Pool,
        table: &str,
        key: &str,
        host: Option<&str>,
    ) -> Self {
        Self::new(Backend::Postgres(pool), table, key, host)
    }

    /// Resolve tenants in a SQLite file, including in an embedded server.
    #[cfg(feature = "sqlite")]
    pub fn sqlite(
        db: Arc<crate::orm::sqlite::Database>,
        table: &str,
        key: &str,
        host: Option<&str>,
    ) -> Self {
        Self::new(Backend::Sqlite(db), table, key, host)
    }

    fn new(backend: Backend, table: &str, key: &str, host: Option<&str>) -> Self {
        let table = quote_identifier(table);
        let id = format!("CAST(t.{} AS TEXT)", quote_identifier(key));
        let prepare = |column: &str| {
            let sql = match &backend {
                #[cfg(feature = "postgres")]
                Backend::Postgres(_) => format!(
                    "SELECT found.id FROM \
                     (SELECT pg_catalog.set_config('app.tenant_bypass', 'on', true) AS bypass OFFSET 0) AS scope \
                     CROSS JOIN LATERAL (SELECT {id} AS id FROM {table} AS t \
                     WHERE scope.bypass = 'on' AND {column} = $1 LIMIT 1) AS found"
                ),
                #[cfg(feature = "sqlite")]
                Backend::Sqlite(_) => format!("SELECT {id} FROM {table} AS t WHERE {column} = ?1 LIMIT 1"),
            };
            Query {
                sql: sql.into(),
                cache: Mutex::default(),
            }
        };
        // Stored hosts are already normalized. Keep the indexed column bare.
        let host = host.map(|name| prepare(&format!("t.{}", quote_identifier(name))));
        let key = prepare(&id);
        Self { backend, host, key }
    }
}

#[async_trait]
impl TenantHostLookup for DatabaseLookup {
    async fn resolve_host(&self, host: &str) -> Result<Option<String>, TenantError> {
        let Some(query) = &self.host else {
            return Ok(None);
        };
        let Ok(host) = normalize_host(host) else {
            return Ok(None);
        };
        query.resolve(&self.backend, &host).await
    }
}

#[async_trait]
impl TenantKeyLookup for DatabaseLookup {
    async fn resolve_key(&self, key: &str) -> Result<Option<String>, TenantError> {
        self.key.resolve(&self.backend, key).await
    }
}

struct Query {
    sql: Arc<str>,
    cache: Mutex<Cache>,
}

impl Query {
    async fn resolve(&self, backend: &Backend, key: &str) -> Result<Option<String>, TenantError> {
        let started = Instant::now();
        let cache = || self.cache.lock().unwrap_or_else(PoisonError::into_inner);
        if let Some(value) = cache().get(key, started) {
            return Ok(value);
        }
        // No cache lock is held while waiting for a connection or executing SQL.
        let value = match backend {
            #[cfg(feature = "postgres")]
            Backend::Postgres(pool) => {
                use tokio_postgres::types::Type;
                // The lateral subquery depends on the fenced set_config result.
                // The bypass is local to this single implicit transaction and
                // ends on success or failure before the connection is reused.
                let client = pool.get().await.map_err(failed)?;
                let row = client
                    .query_typed_opt(&self.sql, &[(&key, Type::TEXT)])
                    .await
                    .map_err(failed)?;
                row.map(|row| row.try_get::<_, String>(0))
                    .transpose()
                    .map_err(failed)?
            }
            #[cfg(feature = "sqlite")]
            Backend::Sqlite(db) => {
                use rusqlite::OptionalExtension;
                let sql = Arc::clone(&self.sql);
                let key = key.to_owned();
                db.read_async(move |conn| {
                    conn.query_row(&sql, [key], |row| row.get::<_, String>(0))
                        .optional()
                        .map_err(|err| crate::orm::sqlite::failure("tenant lookup", &err))
                })
                .await
                .map_err(failed)?
            }
        };
        if let Some(id) = &value {
            check_tenant_id(id)?;
        }
        if key.len() <= MAX_CACHE_KEY {
            cache().insert(key, value.clone(), started, Instant::now());
        }
        Ok(value)
    }
}

fn failed(error: impl std::fmt::Display) -> TenantError {
    TenantError::LookupFailed(error.to_string())
}

struct Entry {
    value: Option<String>,
    started: Instant,
    expires: Instant,
}

// The deadline index evicts expired entries on access and the earliest
// deadline at capacity, without scanning every host on an unknown request.
#[derive(Default)]
struct Cache {
    entries: HashMap<Arc<str>, Entry>,
    deadlines: BTreeSet<(Instant, Arc<str>)>,
}

impl Cache {
    fn get(&mut self, key: &str, now: Instant) -> Option<Option<String>> {
        self.expire(now);
        self.entries.get(key).map(|entry| entry.value.clone())
    }

    fn insert(&mut self, key: &str, value: Option<String>, started: Instant, now: Instant) {
        self.expire(now);
        let expires = started + if value.is_some() { HIT_TTL } else { MISS_TTL };
        if expires <= now {
            return;
        }
        let key: Arc<str> = key.into();
        if let Some(entry) = self.entries.get(&key) {
            // A slower concurrent request cannot replace a newer result.
            if entry.started >= started {
                return;
            }
            self.deadlines.remove(&(entry.expires, Arc::clone(&key)));
        }
        self.deadlines.insert((expires, Arc::clone(&key)));
        self.entries.insert(
            key,
            Entry {
                value,
                started,
                expires,
            },
        );
        if self.entries.len() > CAPACITY {
            self.evict_first();
        }
    }

    fn expire(&mut self, now: Instant) {
        while self.deadlines.first().is_some_and(|(end, _)| *end <= now) {
            self.evict_first();
        }
    }

    fn evict_first(&mut self) {
        if let Some((_, key)) = self.deadlines.pop_first() {
            self.entries.remove(&key);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn deadlines_bound_the_cache_and_do_not_extend_on_hits() {
        let now = Instant::now();
        let later = now + Duration::from_millis(1);
        let hit = Some("tenant".to_owned());
        let mut cache = Cache::default();
        cache.insert("host", hit.clone(), now, now);
        cache.insert("missing", None, now, now);
        assert_eq!(cache.get("host", later), Some(hit.clone()));
        assert_eq!(cache.get("missing", later), Some(None));
        assert_eq!(cache.get("host", now + MISS_TTL), Some(hit.clone()));
        assert_eq!(cache.entries.len(), 1);
        assert_eq!(cache.get("host", now + HIT_TTL), None);
        assert!(cache.deadlines.is_empty());

        // A late response should neither refresh stale data nor overwrite
        // a newer answer returned by another concurrent request.
        cache.insert("stale", hit.clone(), now, now + HIT_TTL);
        assert!(cache.entries.is_empty());
        cache.insert("host", Some("first".to_owned()), now, now);
        cache.insert("host", hit.clone(), later, later);
        cache.insert("host", None, now, later);
        assert_eq!(cache.get("host", later), Some(hit.clone()));
        assert_eq!(cache.deadlines.len(), 1);
        for i in 0..CAPACITY * 2 {
            cache.insert(&format!("missing{i}"), None, later, later);
        }
        assert_eq!(cache.entries.len(), CAPACITY);
        assert_eq!(cache.deadlines.len(), CAPACITY);
        assert_eq!(cache.get("host", later), Some(hit));
        assert!(cache.get("host", later + HIT_TTL).is_none());
        assert!(cache.entries.is_empty());
        assert!(cache.deadlines.is_empty());
    }

    #[cfg(feature = "sqlite")]
    #[tokio::test(start_paused = true)]
    async fn sqlite_resolves_exact_hosts_and_caches_only_valid_results() {
        use crate::orm::sqlite::Database;

        let file = std::env::temp_dir().join(format!("lookup_{}.db", uuid::Uuid::new_v4()));
        let conn = rusqlite::Connection::open(&file).unwrap();
        let db = Arc::new(Database::open(&file).unwrap());
        let lookup = DatabaseLookup::sqlite(Arc::clone(&db), "user", "Key\"x", Some("host"));
        // A SQL failure must not turn into a cached miss.
        assert!(matches!(
            lookup.resolve_host("a.example").await,
            Err(TenantError::LookupFailed(_))
        ));
        conn.execute_batch(
            r#"
            CREATE TABLE "user" ("Key""x" TEXT PRIMARY KEY, host TEXT UNIQUE);
            INSERT INTO "user" VALUES ('alpha', 'a.example'), ('a.example', 'Other.Example'),
                                       ('invalid id', 'bad.example');
        "#,
        )
        .unwrap();
        let alpha = Some("alpha".to_owned());
        assert_eq!(lookup.resolve_host("A.Example.:443").await.unwrap(), alpha);
        assert_eq!(lookup.resolve_host("OTHER.EXAMPLE").await.unwrap(), None);
        assert_eq!(
            lookup.resolve_key("a.example").await.unwrap().as_deref(),
            Some("a.example")
        );
        assert!(matches!(
            lookup.resolve_host("bad.example").await,
            Err(TenantError::InvalidChar { .. })
        ));

        conn.execute_batch(
            r#"
            UPDATE "user" SET "Key""x" = 'beta' WHERE host = 'a.example';
            UPDATE "user" SET "Key""x" = 'ok' WHERE host = 'bad.example';
            UPDATE "user" SET host = 'other.example' WHERE host = 'Other.Example';
        "#,
        )
        .unwrap();
        assert_eq!(
            lookup.resolve_host("bad.example").await.unwrap().as_deref(),
            Some("ok")
        );
        assert_eq!(lookup.resolve_host("a.example").await.unwrap(), alpha);
        assert_eq!(lookup.resolve_host("other.example").await.unwrap(), None);
        // Another API's lookup has its own cache, even over the same file.
        let fresh = DatabaseLookup::sqlite(db, "user", "Key\"x", Some("host"));
        assert_eq!(
            fresh.resolve_host("a.example").await.unwrap().as_deref(),
            Some("beta")
        );
        tokio::time::advance(MISS_TTL).await;
        assert_eq!(
            lookup
                .resolve_host("other.example")
                .await
                .unwrap()
                .as_deref(),
            Some("a.example")
        );
        assert_eq!(lookup.resolve_host("a.example").await.unwrap(), alpha);
        tokio::time::advance(HIT_TTL - MISS_TTL).await;
        assert_eq!(
            lookup.resolve_host("a.example").await.unwrap().as_deref(),
            Some("beta")
        );
        drop((lookup, fresh, conn));
        std::fs::remove_file(file).unwrap();
    }

    #[cfg(feature = "postgres")]
    #[tokio::test]
    async fn postgres_lookup_bypasses_rls_only_during_the_statement() {
        use crate::postgres::{connect_with, ConnectOptions};
        use crate::stackconfig::Database;

        let Ok(url) = std::env::var("SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL") else {
            return;
        };
        if url.is_empty() {
            return;
        }
        // A single physical connection ensures every check observes the
        // session used by the prior query. This role can only see a row
        // while the generated RLS policy sees a transaction-local bypass.
        let pool =
            connect_with(&Database::Url(url), ConnectOptions::new().with_max_size(1)).unwrap();
        let name = format!("lookup_{}", uuid::Uuid::new_v4().simple());
        let id = uuid::Uuid::new_v4().to_string();
        pool.get()
            .await
            .unwrap()
            .batch_execute(&format!(
                r#"
            CREATE ROLE {name} NOLOGIN NOSUPERUSER NOBYPASSRLS;
            CREATE SCHEMA {name};
            SET search_path = {name};
            CREATE TABLE "user" ("Key""x" UUID PRIMARY KEY, host TEXT UNIQUE);
            INSERT INTO "user" VALUES ('{id}', 'a.example'), (gen_random_uuid(), 'Other.Example');
            ALTER TABLE "user" ENABLE ROW LEVEL SECURITY;
            ALTER TABLE "user" FORCE ROW LEVEL SECURITY;
            CREATE POLICY isolation ON "user" USING (
                current_setting('app.tenant_bypass', true) = 'on'
                OR "Key""x" = NULLIF(current_setting('app.tenant_id', true), '')::uuid
            );
            GRANT USAGE ON SCHEMA {name} TO {name};
            GRANT SELECT ON "user" TO {name};
            SET ROLE {name};
        "#
            ))
            .await
            .unwrap();
        let isolated = || async {
            pool.get()
                .await
                .unwrap()
                .query_one(
                    r#"SELECT current_user::text = $1
                   AND current_setting('app.tenant_bypass', true) IS DISTINCT FROM 'on'
                   AND NOT EXISTS (SELECT FROM "user")"#,
                    &[&name],
                )
                .await
                .unwrap()
                .get::<_, bool>(0)
        };
        let lookup = DatabaseLookup::postgres(pool.clone(), "user", "Key\"x", Some("host"));
        let before = isolated().await;
        let host = lookup.resolve_host("A.EXAMPLE:8080").await;
        let after_hit = isolated().await;
        let key = lookup.resolve_key(&id).await;
        let miss = lookup.resolve_host("other.example").await;
        let after_miss = isolated().await;
        pool.get()
            .await
            .unwrap()
            .batch_execute(&format!(
                "RESET ROLE; RESET search_path; DROP SCHEMA {name} CASCADE; DROP ROLE {name};"
            ))
            .await
            .unwrap();
        assert!(before && after_hit && after_miss);
        assert_eq!(host.unwrap().as_deref(), Some(id.as_str()));
        assert_eq!(key.unwrap().as_deref(), Some(id.as_str()));
        assert_eq!(miss.unwrap(), None);
    }
}
