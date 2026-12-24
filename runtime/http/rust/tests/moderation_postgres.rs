//! The moderation service and its readers on Postgres, each case in a
//! schema of its own of the database
//! `SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL` names (the tests skip
//! without it). A tenant's cases run as a role that bypasses row-level
//! security, which each statement's own condition holds, and as one the
//! policies hold.

mod moderation_cases;

use std::collections::BTreeMap;
use std::future::Future;
use std::sync::Arc;
use std::time::Duration;

use http::StatusCode;
use serde_json::{json, Map, Value};
use superschematic_http_runtime::moderation::postgres::{
    PostgresModerationService, PostgresRestrictions, PostgresServiceOptions,
};
use superschematic_http_runtime::moderation::{
    ActInput, ModerationHandler, PermissionsOfFn, ReadTargetFn, RestrictionReader,
};
use superschematic_http_runtime::orm::postgres::Tables;
use superschematic_http_runtime::postgres::{deadpool_postgres, tokio_postgres, Pool};
use superschematic_http_runtime::Principal;
use tokio_postgres::SimpleQueryMessage;

use moderation_cases::{act_input, report_input, target, tenancy, Options, SCHEMA};

const URL_ENV: &str = "SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL";

#[derive(Clone)]
pub struct Store {
    schema: String,
    /// The database's own role, whom no policy holds.
    owner: Pool,
    /// The service's pool, of one connection: a service that held it while
    /// it called its host would never get a second.
    served: Pool,
}

fn pool(config: &tokio_postgres::Config, size: usize) -> Pool {
    let manager = deadpool_postgres::Manager::new(config.clone(), tokio_postgres::NoTls);
    Pool::builder(manager)
        .max_size(size)
        .runtime(deadpool_postgres::Runtime::Tokio1)
        .wait_timeout(Some(Duration::from_secs(20)))
        .build()
        .unwrap()
}

impl Store {
    /// A schema with the tables of `schema`, none with no database. Where
    /// `held`, its tables' policies hold the service's role.
    async fn open(schema: &str, held: bool) -> Option<Self> {
        let Some(url) = std::env::var(URL_ENV).ok().filter(|url| !url.is_empty()) else {
            eprintln!("skipped: {URL_ENV} is unset");
            return None;
        };
        let mut config: tokio_postgres::Config = url.parse().unwrap();
        let name = format!("moderation_{}", uuid::Uuid::new_v4().simple());
        config.options(format!("-c search_path={name}"));
        let owner = pool(&config, 2);
        if held {
            config.user(&name).password("moderation");
        }
        let store = Self {
            schema: name.clone(),
            owner,
            served: pool(&config, 1),
        };
        let tables = schema
            .replace("{uuid}", "UUID")
            .replace("{time}", "TIMESTAMPTZ")
            .replace("{json}", "JSONB");
        store
            .execute(&format!("CREATE SCHEMA {name}; {tables}"))
            .await;
        if held {
            store.hold().await;
        }
        Some(store)
    }

    /// Puts the generated policy on each table, and grants them to a role
    /// the policies hold.
    async fn hold(&self) {
        let name = &self.schema;
        for table in self
            .rows(&format!(
                "SELECT tablename FROM pg_tables WHERE schemaname = '{name}'"
            ))
            .await
        {
            let table = table[0].as_deref().unwrap();
            let own = "current_setting('app.tenant_bypass', true) = 'on' \
                       OR tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid";
            self.execute(&format!(
                "ALTER TABLE {table} ENABLE ROW LEVEL SECURITY;
                 ALTER TABLE {table} FORCE ROW LEVEL SECURITY;
                 CREATE POLICY {table}_tenant_isolation ON {table} USING ({own}) WITH CHECK ({own});"
            ))
            .await;
        }
        self.execute(&format!(
            "CREATE ROLE {name} LOGIN PASSWORD 'moderation' NOSUPERUSER NOBYPASSRLS;
             GRANT USAGE ON SCHEMA {name} TO {name};
             GRANT ALL ON ALL TABLES IN SCHEMA {name} TO {name};"
        ))
        .await;
    }

    async fn close(self, held: bool) {
        self.served.close();
        let name = &self.schema;
        self.execute(&format!("DROP SCHEMA {name} CASCADE")).await;
        if held {
            self.execute(&format!("DROP OWNED BY {name}; DROP ROLE {name}"))
                .await;
        }
    }

    pub async fn execute(&self, sql: &str) {
        let client = self.owner.get().await.unwrap();
        client.batch_execute(sql).await.unwrap();
    }

    /// The rows `sql` reads, each column as its text.
    pub async fn rows(&self, sql: &str) -> Vec<Vec<Option<String>>> {
        rows(&self.owner, sql).await
    }

    /// The service `options` asks for, and each reader of its restrictions:
    /// its own, and the generated servers'.
    pub fn service(
        &self,
        options: Options,
    ) -> (Arc<dyn ModerationHandler>, [Arc<dyn RestrictionReader>; 2]) {
        let service = PostgresModerationService::new(PostgresServiceOptions {
            pool: self.served.clone(),
            reports_table: "moderation_report".to_owned(),
            restrictions_table: "moderation_restriction".to_owned(),
            audit_table: "moderation_decision".to_owned(),
            escalations_table: options.escalations_table,
            targets: options.targets,
            read_target: options.read_target,
            permissions_of: options.permissions_of,
            memory_store: options.memory_store,
            notifier: options.notifier,
            clock: options.clock,
            on_best_effort_err: None,
        });
        let tables = Tables::new(self.served.clone(), || {
            unreachable!("the reader names no table of the definition")
        });
        let generated = PostgresRestrictions::from_tables(&tables, "moderation_restriction");
        let reader = service.reader();
        (Arc::new(service), [reader, Arc::new(generated)])
    }
}

async fn rows(pool: &Pool, sql: &str) -> Vec<Vec<Option<String>>> {
    let answer = pool.get().await.unwrap().simple_query(sql).await.unwrap();
    let rows = answer.iter().filter_map(|message| match message {
        SimpleQueryMessage::Row(row) => Some(row),
        _ => None,
    });
    rows.map(|row| {
        (0..row.len())
            .map(|i| row.get(i).map(str::to_owned))
            .collect()
    })
    .collect()
}

async fn on<F: Future<Output = ()>>(schema: &str, held: bool, case: impl FnOnce(Store) -> F) {
    let Some(store) = Store::open(schema, held).await else {
        return;
    };
    case(store.clone()).await;
    store.close(held).await;
}

#[tokio::test]
async fn auth_seam_guardrails_mcp_and_tombstones() {
    let case = moderation_cases::auth_seam_guardrails_mcp_and_tombstones;
    on(SCHEMA, false, case).await;
}

#[tokio::test]
async fn restrictions_hold_an_author_whose_field_is_a_uuid() {
    let case = moderation_cases::restrictions_hold_an_author_whose_field_is_a_uuid;
    on(SCHEMA, false, case).await;
}

#[tokio::test]
async fn a_report_reads_as_its_caller_and_a_decision_does_not() {
    let case = moderation_cases::a_report_reads_as_its_caller_and_a_decision_does_not;
    on(SCHEMA, false, case).await;
}

#[tokio::test]
async fn a_target_is_found_by_either_form_of_its_key() {
    let case = moderation_cases::a_target_is_found_by_either_form_of_its_key;
    on(SCHEMA, false, case).await;
}

#[tokio::test]
async fn the_queue_is_paged() {
    on(SCHEMA, false, moderation_cases::the_queue_is_paged).await;
}

#[tokio::test]
async fn a_timeout_past_the_last_date_is_refused() {
    let case = moderation_cases::a_timeout_past_the_last_date_is_refused;
    on(SCHEMA, false, case).await;
}

#[tokio::test]
async fn the_queue_is_the_tenants() {
    for held in [false, true] {
        on(tenancy::SCHEMA, held, tenancy::the_queue_is_the_tenants).await;
    }
}

#[tokio::test]
async fn a_report_and_a_decision_are_the_tenants() {
    for held in [false, true] {
        let case = tenancy::a_report_and_a_decision_are_the_tenants;
        on(tenancy::SCHEMA, held, case).await;
    }
}

#[tokio::test]
async fn with_no_tenant_the_service_refuses() {
    for held in [false, true] {
        let case = tenancy::with_no_tenant_the_service_refuses;
        on(tenancy::SCHEMA, held, case).await;
    }
}

#[tokio::test]
async fn a_target_and_its_authors_history_are_the_tenants() {
    for held in [false, true] {
        let case = tenancy::a_target_and_its_authors_history_are_the_tenants;
        on(tenancy::SCHEMA, held, case).await;
    }
}

/// A key's column says whether it is a UUID, so a text key that is only
/// shaped as base62 is no other row's, though that row's text is the UUID
/// it would be.
#[tokio::test]
async fn a_text_key_is_matched_as_it_is() {
    on(SCHEMA, false, |store| async move {
        let seven = "00000000-0000-0000-0000-000000000007";
        store
            .execute(&format!(
                "INSERT INTO topic (slug, created_by) VALUES ('{seven}', 'cy');"
            ))
            .await;
        let (service, _) = store.service(Options {
            targets: BTreeMap::from([("Topic".to_owned(), target("topic", "slug"))]),
            ..Options::default()
        });
        let reporter = Principal::new("ben", ["posts.read"]);
        let mut reports = Vec::new();
        for slug in ["7", seven] {
            let input = report_input("Topic", slug);
            reports.push(service.report(&reporter, input).await.unwrap().report_id);
        }
        let moderator = Principal::new("mod-1", ["moderation.act"]);
        let input = act_input("Topic", "7", "remove");
        let done = service.act(&moderator, input).await.unwrap();
        assert_eq!(done.resolved_report_ids, [reports[0].clone()]);
        let removed = "SELECT slug FROM topic WHERE moderation_removed_at IS NOT NULL";
        assert_eq!(store.rows(removed).await, [[Some("7".to_owned())]]);
    })
    .await;
}

/// A decision reads the target from its table, whatever its moderator sees
/// through `read_target`, and takes the author of a row that is gone from
/// its reports. The host's callbacks read through the service's own pool,
/// whose one connection the service must not hold.
#[tokio::test]
async fn a_decision_reads_the_row_or_else_its_reports() {
    on(SCHEMA, false, |store| async move {
        let pool = store.served.clone();
        let read_target: ReadTargetFn = Arc::new(move |actor, _, id| {
            let pool = pool.clone();
            let hidden = actor.subject == "mod-1";
            let sql = format!("SELECT created_by FROM post WHERE id = '{id}'");
            Box::pin(async move {
                let found = rows(&pool, &sql).await.into_iter().next();
                Ok(found
                    .filter(|_| !hidden)
                    .map(|row| Map::from_iter([("createdBy".to_owned(), json!(row[0]))])))
            })
        });
        let pool = store.served.clone();
        let permissions_of: PermissionsOfFn = Arc::new(move |_, _| {
            let pool = pool.clone();
            Box::pin(async move {
                rows(&pool, "SELECT 1").await;
                Ok(Vec::new())
            })
        });
        let (service, _) = store.service(Options {
            targets: BTreeMap::from([("Post".to_owned(), target("post", "id"))]),
            escalations_table: Some("platform_escalation_queue".to_owned()),
            read_target: Some(read_target),
            permissions_of: Some(permissions_of),
            ..Options::default()
        });
        let reporter = Principal::new("ben", ["posts.read"]);
        let moderator = Principal::new("mod-1", ["moderation.act"]);

        let input = report_input("Post", "post-1");
        let report = service.report(&reporter, input).await.unwrap().report_id;
        let input = act_input("Post", "post-1", "escalate");
        let done = service.act(&moderator, input).await.unwrap();
        assert_eq!(done.resolved_report_ids, [report]);
        let snapshots = store
            .rows("SELECT target_snapshot FROM platform_escalation_queue")
            .await;
        let snapshot: Value = serde_json::from_str(snapshots[0][0].as_deref().unwrap()).unwrap();
        assert_eq!(snapshot["body"], json!("bad text"));

        let input = report_input("Post", "post-1");
        let report = service.report(&reporter, input).await.unwrap().report_id;
        store.execute("DELETE FROM post WHERE id = 'post-1'").await;
        // No report it names has an author.
        let mut input = act_input("Post", "post-1", "ban");
        input.report_ids = vec![uuid::Uuid::new_v4().to_string()];
        let err = service.act(&moderator, input).await.unwrap_err();
        assert_eq!(err.status, StatusCode::BAD_REQUEST);
        let input = act_input("Post", "post-1", "ban");
        let done = service.act(&moderator, input).await.unwrap();
        assert_eq!(done.resolved_report_ids, [report]);
        let banned = "SELECT principal_id FROM moderation_restriction";
        assert_eq!(store.rows(banned).await, [[Some("user-bad".to_owned())]]);
    })
    .await;
}

/// As the Go and TypeScript services: an escalation takes the moderator's
/// permission beside its own, and a queue.
#[tokio::test]
async fn an_escalation_takes_both_permissions_and_a_queue() {
    on(SCHEMA, false, |store| async move {
        let mut post = target("post", "id");
        post.escalate_permission = Some("moderation.escalate".to_owned());
        let (service, _) = store.service(Options {
            targets: BTreeMap::from([("Post".to_owned(), post)]),
            ..Options::default()
        });
        let input = || -> ActInput { act_input("Post", "post-1", "escalate") };
        for permission in ["moderation.act", "moderation.escalate"] {
            let one = Principal::new("mod-1", [permission]);
            let err = service.act(&one, input()).await.unwrap_err();
            assert_eq!(err.status, StatusCode::FORBIDDEN, "{permission}");
        }
        let both = Principal::new("mod-1", ["moderation.act", "moderation.escalate"]);
        let err = service.act(&both, input()).await.unwrap_err();
        assert_eq!(err.status, StatusCode::INTERNAL_SERVER_ERROR);
        let decisions = "SELECT id FROM moderation_decision";
        assert!(store.rows(decisions).await.is_empty());
    })
    .await;
}
