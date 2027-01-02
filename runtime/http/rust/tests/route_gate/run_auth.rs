//! The run token, row, roles and guest standing are read together, once per request.
use super::*;
use superschematic_http_runtime::access::grant_token_hash;
use superschematic_http_runtime::tenancy::{scope_tenant, TenantContext};
use tower::ServiceExt;

const TOKEN: &str = "grant_test_run";
const USER: &str = "798232ba-8160-4a92-b277-8fc718cdd0ba";

fn definition(pg: bool) -> &'static Definition {
    let mut schema = definition_json();
    schema["people"] = json!({"type":"Account","guest":"guest","credential":"Credential"});
    let tables = schema["tables"].as_array_mut().unwrap();
    tables.retain(|t| t["name"] != "AgentRun");
    tables.extend([
        table_json(
            "AgentRun",
            "agent_run",
            &[
                key_col("id", "id", false),
                col("agent", "agent"),
                col("status", "status"),
                col("actingFor", "acting_for"),
                col("actingForKind", "acting_for_kind"),
                json_col("transcript", "transcript"),
            ],
            json!({"agents":"runs"}),
        ),
        table_json(
            "Account",
            "account",
            &[key_col("id", "id", false), bool_col("guest", "guest")],
            json!({}),
        ),
        table_json(
            "Credential",
            "credential",
            &[key_col("id", "id", false), col("user", "user_id")],
            json!({}),
        ),
        table_json(
            "UserRoleGrant",
            "user_role_grant",
            &[
                key_col("id", "id", false),
                col("userId", "user_id"),
                col("roleId", "role_id"),
            ],
            json!({}),
        ),
    ]);
    for table in tables {
        table["tenantScoped"] = json!(true);
    }
    if pg {
        schema["dialect"] = json!("postgres");
        for clause in schema["clauses"].as_object_mut().unwrap().values_mut() {
            *clause = json!(clause.as_str().unwrap().replace("?%d", "$%d"));
        }
    }
    Box::leak(Box::new(Definition::parse(&schema.to_string()).unwrap()))
}

fn setup(pg: bool) -> String {
    // An invalid transcript must never be decoded by authentication or
    // steering. PostgreSQL also counts scans, independently of row count.
    let views = if pg {
        r#"
        CREATE TEMP SEQUENCE run_reads;
        CREATE TEMP SEQUENCE role_reads;
        CREATE TEMP VIEW agent_run AS
            SELECT 'alpha' AS tenant_id, 'run' AS id, nextval('run_reads')::text AS agent,
                   'running' AS status, '{user}' AS acting_for, 'user' AS acting_for_kind,
                   '[]'::jsonb AS transcript
            WHERE current_setting('app.tenant_id', true) = 'alpha';
        CREATE TEMP VIEW user_role AS WITH tick AS MATERIALIZED (SELECT nextval('role_reads'))
            SELECT roles.* FROM roles, tick;
        "#
    } else {
        r#"
        CREATE VIEW agent_run AS
            SELECT 'alpha' AS tenant_id, 'run' AS id, 'agent' AS agent, 'running' AS status,
                   '{user}' AS acting_for, 'user' AS acting_for_kind, 'invalid' AS transcript;
        CREATE VIEW user_role AS SELECT * FROM roles;
        "#
    };
    let sql = r#"
        CREATE TABLE account (tenant_id TEXT, id TEXT, guest BOOLEAN);
        CREATE TABLE credential (tenant_id TEXT, id TEXT, user_id TEXT);
        CREATE TABLE roles (tenant_id TEXT, id TEXT, name TEXT, permissions JSONB, reaches JSONB);
        CREATE TABLE user_role_grant (tenant_id TEXT, id TEXT, user_id TEXT, role_id TEXT);
        CREATE TABLE access_grant (
            tenant_id TEXT, id TEXT, holder TEXT, holder_kind TEXT, role TEXT,
            target_type TEXT, target_id TEXT, token_hash TEXT,
            starts_at TIMESTAMPTZ, ends_at TIMESTAMPTZ, revoked_at TIMESTAMPTZ,
            ends_when_field TEXT, ends_when_state TEXT, created_at TIMESTAMPTZ
        );
        INSERT INTO account VALUES ('alpha','{user}',FALSE);
        INSERT INTO roles VALUES
          ('alpha','r1','worker','["read","write","admin"]','["Note:task"]'),
          ('alpha','r2','reader','["read"]','[]'),
          ('alpha','r3','editor','["write"]','[]');
        INSERT INTO user_role_grant VALUES
          ('alpha','one','{user}','r2'), ('alpha','two','{user}','r3'),
          ('alpha','three','{user}','r2'), ('beta','four','{user}','r1');
        INSERT INTO access_grant
          (tenant_id,id,holder,holder_kind,role,target_type,target_id,token_hash,starts_at)
        VALUES
          ('alpha','own','run','agent','worker','Task','a','{hash}','2020-01-01T00:00:00.000Z'),
          ('alpha','other','run','agent','worker','Task','b','x','2020-01-01T00:00:00.000Z'),
          ('alpha','third','run','agent','worker','Task','c','y','2020-01-01T00:00:00.000Z');
    "#;
    let ddl = if pg {
        sql.replace("CREATE TABLE", "CREATE TEMP TABLE")
    } else {
        sql.replace("JSONB", "TEXT").replace("TIMESTAMPTZ", "TEXT")
    };
    (ddl + views)
        .replace("{user}", USER)
        .replace("{hash}", &grant_token_hash(TOKEN))
}

async fn steer(agents: &Agents) {
    let request = http::Request::get("/api/agents/steer")
        .header("authorization", format!("Bearer {TOKEN}"))
        .body(axum::body::Body::empty())
        .unwrap();
    let response = scope_tenant(
        TenantContext::for_test("alpha", None),
        agents.routes(None).oneshot(request),
    )
    .await
    .unwrap();
    let status = response.status();
    let answer = axum::body::to_bytes(response.into_body(), 4096)
        .await
        .unwrap();
    assert_eq!(
        status,
        StatusCode::OK,
        "{}",
        String::from_utf8_lossy(&answer)
    );
}

async fn fresh(agents: &Agents, store: &Store) {
    let principal = async || {
        scope_tenant(
            TenantContext::for_test("alpha", None),
            agents.principal_of(TOKEN),
        )
        .await
        .unwrap()
    };
    assert!(agents.principal_of(TOKEN).await.unwrap().is_none());
    assert!(scope_tenant(
        TenantContext::for_test("beta", None),
        agents.principal_of(TOKEN)
    )
    .await
    .unwrap()
    .is_none());
    let first = principal().await.unwrap();
    assert!(!first.guest);
    assert_eq!(first.permissions, ["read", "write"]);
    let grants = first.grants.unwrap();
    assert_eq!(grants.len(), 3);
    assert!(grants.iter().all(|grant| grant.reaches["Note"] == ["task"]));
    assert!(!first.claims.contains_key("transcript"));
    let execute = async |sql: &str| {
        store
            .client()
            .await
            .unwrap()
            .db()
            .batch_execute(sql)
            .await
            .unwrap()
    };
    execute(
        "UPDATE account SET guest = TRUE;
             DELETE FROM user_role_grant WHERE role_id = 'r3';
             UPDATE roles SET reaches = '[]' WHERE id = 'r1';",
    )
    .await;
    let next = principal().await.unwrap();
    assert!(next.guest);
    assert_eq!(next.permissions, ["read"]);
    assert!(next
        .grants
        .unwrap()
        .iter()
        .all(|grant| grant.reaches.is_empty()));
    execute("UPDATE access_grant SET revoked_at = '2024-01-01T00:00:00.000Z' WHERE id = 'own'")
        .await;
    assert!(principal().await.is_none());
}

#[tokio::test]
async fn token_auth_refreshes_guest_grants_and_reaches_without_reading_the_transcript() {
    let dir = TempDir::new();
    let path = dir.path().join("auth.sqlite");
    rusqlite::Connection::open(&path)
        .unwrap()
        .execute_batch(&setup(false))
        .unwrap();
    let db = Arc::new(Database::open(&path).unwrap());
    let tables = Tables::new(db, || Ok(definition(false)));
    let store = Store::from(tables);
    let agents = Agents::new(
        store.clone(),
        requests_queue_def(),
        "http://localhost/api/agents",
    )
    .unwrap();
    steer(&agents).await;
    fresh(&agents, &store).await;
}

#[cfg(feature = "postgres")]
#[tokio::test]
async fn one_tenant_checkout_and_run_read_per_request() {
    use superschematic_http_runtime::orm::postgres::Tables;
    use superschematic_http_runtime::postgres::{deadpool_postgres, tokio_postgres, Pool};
    let Ok(url) = std::env::var("SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL") else {
        eprintln!("skipped: SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL is unset");
        return;
    };
    let config = url.parse::<tokio_postgres::Config>().unwrap();
    let manager = deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
    let checkouts = Arc::new(AtomicUsize::new(0));
    let count = Arc::clone(&checkouts);
    // A single connection also isolates all fixtures in this session's
    // temporary schema. A nested checkout would hit the short timeout.
    let pool = Pool::builder(manager)
        .max_size(1)
        .runtime(deadpool_postgres::Runtime::Tokio1)
        .wait_timeout(Some(std::time::Duration::from_secs(3)))
        .post_recycle(deadpool_postgres::Hook::sync_fn(move |_, _| {
            count.fetch_add(1, Ordering::SeqCst);
            Ok(())
        }))
        .build()
        .unwrap();
    pool.get()
        .await
        .unwrap()
        .batch_execute(&setup(true))
        .await
        .unwrap();
    let store = Store::from(Tables::new(pool.clone(), || Ok(definition(true))));
    let agents = Agents::new(
        store.clone(),
        requests_queue_def(),
        "http://localhost/api/agents",
    )
    .unwrap();
    steer(&agents).await;
    assert_eq!(checkouts.load(Ordering::SeqCst), 1);
    let row = pool
        .get()
        .await
        .unwrap()
        .query_one("SELECT currval('run_reads'), currval('role_reads')", &[])
        .await
        .unwrap();
    assert_eq!(row.get::<_, i64>(0), 1);
    // The authenticating grant, one batch by name, one batch by user role ID.
    assert_eq!(row.get::<_, i64>(1), 3);
    fresh(&agents, &store).await;
}
