//! The MCP tasks of notes-api's Rust crate over notes-db, whose tables are
//! all tenant-scoped (#1269): the `@mcpTasks("tasks")` table and its
//! `@mcpTasks("work")` queue have a `tenant_id` and forced row-level
//! security, as every table of a `tenancy.defaultScoped` database has.
//!
//! A member of each of two tenants calls the task tool at its tenant's
//! host. Each task is kept with the tenant of its call, as its work
//! message is. `Wired::run_mcp_tasks`, which the server runs in process,
//! runs each message in its tenant: the caller's roles are those it holds
//! in that tenant, and the tool's route answers that tenant's notes alone.
//! `tasks/get` and `tasks/cancel` of a task at the other tenant's host
//! answer `Unknown task`, to a person who is a member of both tenants too.
//! The task of a caller who is no longer its tenant's member fails with the
//! reason, and its route never runs.
//!
//! It runs twice in one schema of the Postgres database MT_PG_ADMIN_DSN
//! names: over a superuser's pool, and over the pool of a NOSUPERUSER
//! NOBYPASSRLS role, which row-level security holds to its statements'
//! tenant.

use std::sync::Arc;
use std::time::{Duration, Instant, UNIX_EPOCH};

use api::identity as api_identity;
use api::runtime::identity::{
    hash_password, parse_uuid, Argon2Params, Config as IdentityConfig, IdentityAuthenticator, LoginInput, NewUser,
    PostgresPool, Store, StoreTenantHostLookup,
};
use api::runtime::mcp::{EndpointOptions, IdentityTaskPermissions, MCP_TASKS_EXTENSION};
use api::runtime::worker::Options as WorkerOptions;
use api::runtime::{RouterOptions, Shutdown};
use api::{tenancy_config, Handlers, Implementations, Wire, Wired, WiringDeps};
use axum::body::Body;
use deadpool_postgres::{Manager, Pool};
use serde_json::{json, Map, Value};
use tokio_postgres::NoTls;
use tower::ServiceExt;

/// The implementation's Wire: nothing of its own, so the generated runner
/// runs each task through its tool's route.
struct Wiring;

impl Wire for Wiring {}

fn scoped(dsn: &str, schema: &str) -> String {
    let sep = if dsn.contains('?') { '&' } else { '?' };
    format!("{dsn}{sep}options=-c%20search_path%3D{schema}%2Cpublic")
}

fn pool_for(dsn: &str, schema: &str) -> Pool {
    let cfg: tokio_postgres::Config = scoped(dsn, schema).parse().expect("parse DSN");
    Pool::builder(Manager::new(cfg, NoTls)).max_size(8).build().expect("build pool")
}

async fn connect(dsn: &str) -> tokio_postgres::Client {
    let (client, conn) = tokio_postgres::connect(dsn, NoTls).await.expect("admin connect");
    tokio::spawn(async move {
        let _ = conn.await;
    });
    client
}

async fn setup_schema(admin_dsn: &str, schema: &str, role: &str, pass: &str) {
    let ddl = include_str!("../create.sql");
    connect(admin_dsn)
        .await
        .batch_execute(&format!(
            "CREATE SCHEMA {schema};\n\
             CREATE ROLE {role} LOGIN PASSWORD '{pass}' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE;\n\
             SET search_path TO {schema}, public;\n\
             {ddl}\n\
             GRANT USAGE ON SCHEMA {schema} TO {role};\n\
             GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA {schema} TO {role};\n\
             GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA {schema} TO {role};\n\
             GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA {schema} TO {role};\n\
             ALTER ROLE {role} SET search_path TO {schema}, public;"
        ))
        .await
        .expect("setup schema and NOBYPASSRLS role");
}

async fn teardown_schema(admin_dsn: &str, schema: &str, role: &str) {
    let client = connect(admin_dsn).await;
    let _ = client
        .execute("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1", &[&role])
        .await;
    let _ = client
        .batch_execute(&format!("DROP SCHEMA IF EXISTS {schema} CASCADE;\nDROP OWNED BY {role};\nDROP ROLE IF EXISTS {role};"))
        .await;
}

/// One caller of the endpoint: a bearer token at a tenant's host.
#[derive(Clone)]
struct Caller {
    host: String,
    token: String,
}

/// One MCP request of `caller`, from a client that takes the tasks
/// extension if `tasks`, and its answer.
async fn call(router: &axum::Router, caller: &Caller, method: &str, params: Value, tasks: bool) -> Value {
    let extensions = if tasks { json!({MCP_TASKS_EXTENSION: {}}) } else { json!({}) };
    let mut params: Map<String, Value> = params.as_object().cloned().unwrap_or_default();
    params.insert(
        "_meta".to_owned(),
        json!({
            "io.modelcontextprotocol/protocolVersion": "2026-07-28",
            "io.modelcontextprotocol/clientInfo": {"name": "e2e", "version": "1.0.0"},
            "io.modelcontextprotocol/clientCapabilities": {"extensions": extensions},
        }),
    );
    let body = json!({"jsonrpc": "2.0", "id": 1, "method": method, "params": params});
    let request = http::Request::builder()
        .method("POST")
        .uri("/api/mcp")
        .header("host", &caller.host)
        .header("content-type", "application/json")
        .header("accept", "application/json, text/event-stream")
        .header("mcp-protocol-version", "2026-07-28")
        .header("mcp-method", method)
        .header("authorization", format!("Bearer {}", caller.token))
        .body(Body::from(body.to_string()))
        .expect("a request");
    let response = router.clone().oneshot(request).await.expect("an answer");
    let status = response.status();
    let bytes = axum::body::to_bytes(response.into_body(), usize::MAX).await.expect("the body");
    serde_json::from_slice(&bytes).unwrap_or_else(|err| panic!("{status}: {err}: {}", String::from_utf8_lossy(&bytes)))
}

/// The id of the task `caller`'s call of the tool makes.
async fn task_of(router: &axum::Router, caller: &Caller) -> String {
    let created = call(router, caller, "tools/call", json!({"name": "list_notes", "arguments": {}}), true).await;
    assert_eq!(created["result"]["status"], json!("working"), "{created}");
    created["result"]["taskId"].as_str().unwrap_or_else(|| panic!("a task: {created}")).to_owned()
}

/// The task as `caller` reads it once it is no longer working.
async fn settled(router: &axum::Router, caller: &Caller, task_id: &str) -> Value {
    let deadline = Instant::now() + Duration::from_secs(30);
    loop {
        let got = call(router, caller, "tasks/get", json!({"taskId": task_id}), true).await;
        if got["result"]["status"] != json!("working") {
            return got;
        }
        assert!(Instant::now() < deadline, "the task did not settle: {got}");
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
}

/// Whether `answer` is the endpoint's `Unknown task`.
fn unknown_task(answer: &Value) -> bool {
    answer["error"]["message"].as_str().is_some_and(|message| message.contains("Unknown task"))
}

async fn run_scenario(label: &str, admin_dsn: &str, dsn: &str, schema: &str, tenant_a: &str, tenant_b: &str) {
    let host_a = format!("alpha-{label}.notes.test");
    let host_b = format!("beta-{label}.notes.test");
    let admin = connect(&scoped(admin_dsn, schema)).await;
    for (tenant, host, note) in [(tenant_a, &host_a, "alpha"), (tenant_b, &host_b, "beta")] {
        admin
            .execute("INSERT INTO workspace (id, hostname, name) VALUES ($1::text::uuid, $2, $2)", &[&tenant, &host])
            .await
            .expect("insert workspace");
        admin
            .execute("INSERT INTO note (tenant_id, title) VALUES ($1::text::uuid, $2)", &[&tenant, &format!("{note} note")])
            .await
            .expect("insert note");
    }
    let pool = pool_for(dsn, schema);
    let bypasses: bool = pool
        .get()
        .await
        .expect("pool conn")
        .query_one("SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user", &[])
        .await
        .expect("inspect role")
        .get(0);
    assert_eq!(bypasses, label != "nobypassrls", "{label}: the role's RLS bypass");

    // The users: ada is alpha's member, bo beta's, cy alpha's until his
    // membership is revoked, and dee a member of both. Each holds the
    // role that reads notes in the tenants it is a member of.
    let now = UNIX_EPOCH + Duration::from_secs(1_791_460_800);
    let identity_store: Arc<dyn Store> =
        Arc::new(api_identity::store(PostgresPool::new(pool.clone())).expect("identity store"));
    let id_cfg = IdentityConfig::parse(
        br#"{"password": {"argon2": {"memoryKiB": 64, "iterations": 1, "parallelism": 1}}, "cookie": {"secure": false}}"#,
    )
    .expect("identity config");
    let identity_service = Arc::new(
        api_identity::service(Arc::clone(&identity_store), id_cfg)
            .expect("identity service")
            .with_clock(Arc::new(move || now)),
    );
    let role = identity_store
        .create_role(&format!("reader_{label}"), &["notes.read".to_owned()])
        .await
        .expect("create role");
    let password = "correct-horse-battery-staple";
    let pw_hash = hash_password(password, Argon2Params { memory_kib: 64, iterations: 1, parallelism: 1 })
        .expect("hash password");
    let mut tokens = std::collections::HashMap::new();
    let mut ids = std::collections::HashMap::new();
    for (name, tenants) in [
        ("ada", vec![tenant_a]),
        ("bo", vec![tenant_b]),
        ("cy", vec![tenant_a]),
        ("dee", vec![tenant_a, tenant_b]),
    ] {
        let email = format!("{name}-{label}@notes.test");
        let user = identity_store
            .create_user(NewUser { login: email.clone(), name: name.to_owned(), password_hash: pw_hash.clone(), at: now })
            .await
            .expect("create user");
        let user_uuid = parse_uuid(&user.id).expect("parse user uuid").hyphenated().to_string();
        for tenant in tenants {
            admin
                .execute(
                    "INSERT INTO workspace_member (tenant_id, user_id, created_at) VALUES ($1::text::uuid, $2::text::uuid, now())",
                    &[&tenant, &user_uuid],
                )
                .await
                .expect("add workspace member");
            identity_store.grant_role_in_tenant(tenant, &user.id, &role.id, now).await.expect("grant role");
        }
        let token = identity_service
            .login(&LoginInput { login: email, password: password.to_owned(), session: "bearer".to_owned() })
            .await
            .expect("login")
            .token;
        tokens.insert(name, token);
        ids.insert(name, user_uuid);
    }
    let at = |name: &str, host: &String| Caller { host: host.clone(), token: tokens[name].clone() };
    let (ada, bo, cy) = (at("ada", &host_a), at("bo", &host_b), at("cy", &host_a));
    let (dee_a, dee_b) = (at("dee", &host_a), at("dee", &host_b));

    // The parts and the router as a generated server builds them: the task
    // set over the tenant's table, the generated runner on the endpoint,
    // and each task narrowed to its user's roles in the identity store.
    let deps = WiringDeps { db: pool.clone(), config: api::config::load_env_config().expect("the config") };
    let wired = Wired::new(&deps, Arc::new(Wiring))
        .expect("the wiring")
        .with_mcp_task_permissions(Arc::new(IdentityTaskPermissions::new(Arc::clone(&identity_store))));
    let authenticator = Arc::new(IdentityAuthenticator::new(Arc::clone(&identity_service)));
    let tenancy = tenancy_config().with_host_lookup(Arc::new(StoreTenantHostLookup::new(Arc::clone(&identity_store))));
    let router = api::build_router_with(
        Implementations::new(Handlers {}, authenticator, pool.clone(), tenancy),
        RouterOptions {
            mcp: EndpointOptions::default()
                .with_tasks(wired.mcp_tasks())
                .with_task_runner(wired.mcp_route_runner()),
            ..RouterOptions::default()
        },
    );

    // A synchronous call is the route's answer: the tenant's notes.
    let sync = call(&router, &ada, "tools/call", json!({"name": "list_notes", "arguments": {}}), false).await.to_string();
    assert!(sync.contains("alpha note") && !sync.contains("beta note"), "{sync}");

    // A task in each tenant, by its own member, and dee's and cy's in alpha.
    let task_a = task_of(&router, &ada).await;
    let task_b = task_of(&router, &bo).await;
    let task_d = task_of(&router, &dee_a).await;
    let task_c = task_of(&router, &cy).await;

    // Each task's row holds the tenant of its call, and its work message's.
    for table in ["agent_task", "agent_task_work_queue"] {
        let id = if table == "agent_task" { "id" } else { "task_id" };
        let mut rows: Vec<(String, String)> = admin
            .query(
                &format!("SELECT {id}::text, tenant_id::text FROM {table} WHERE tenant_id::text = ANY($1)"),
                &[&vec![tenant_a, tenant_b]],
            )
            .await
            .expect("read the tasks")
            .iter()
            .map(|row| (row.get(0), row.get(1)))
            .collect();
        rows.sort();
        let mut want: Vec<(String, String)> =
            [(&task_a, tenant_a), (&task_b, tenant_b), (&task_c, tenant_a), (&task_d, tenant_a)]
                .into_iter()
                .map(|(task, tenant)| (task.clone(), tenant.to_owned()))
                .collect();
        want.sort();
        assert_eq!(rows, want, "{label}: {table}");
    }

    // A task is read in its tenant alone: at the other tenant's host it is
    // unknown, to another tenant's member and to a member of both.
    let mine = call(&router, &ada, "tasks/get", json!({"taskId": task_a}), true).await;
    assert_eq!(mine["result"]["status"], json!("working"), "{mine}");
    for (caller, task) in [(&bo, &task_a), (&ada, &task_b), (&dee_b, &task_d), (&dee_b, &task_a)] {
        for method in ["tasks/get", "tasks/cancel"] {
            let other = call(&router, caller, method, json!({"taskId": task}), true).await;
            assert!(unknown_task(&other), "{label}: {method} at {}: {other}", caller.host);
        }
    }
    let still = call(&router, &dee_a, "tasks/get", json!({"taskId": task_d}), true).await;
    assert_eq!(still["result"]["status"], json!("working"), "another tenant's cancel left it: {still}");

    // Cy's membership is revoked once he made his task.
    admin
        .execute(
            "UPDATE workspace_member SET revoked_at = now() WHERE tenant_id = $1::text::uuid AND user_id = $2::text::uuid",
            &[&tenant_a, &ids["cy"]],
        )
        .await
        .expect("revoke the membership");

    // The worker the server runs in process: it takes each message in its
    // tenant, whichever the tenant.
    let shutdown = Shutdown::new();
    let worker = {
        let (wired, shutdown) = (wired.clone(), shutdown.clone());
        tokio::spawn(async move { wired.run_mcp_tasks(WorkerOptions::default(), shutdown).await })
    };
    for (caller, task, own, others) in [
        (&ada, &task_a, "alpha note", "beta note"),
        (&bo, &task_b, "beta note", "alpha note"),
        (&dee_a, &task_d, "alpha note", "beta note"),
    ] {
        let done = settled(&router, caller, task).await;
        assert_eq!(done["result"]["status"], json!("completed"), "{label}: {done}");
        let result = done["result"]["result"].to_string();
        assert!(
            done["result"]["result"]["isError"] != json!(true) && result.contains(own) && !result.contains(others),
            "{label}: the task at {} answers its own tenant's notes: {done}",
            caller.host
        );
    }
    // A completed task is still its tenant's alone.
    let other = call(&router, &dee_b, "tasks/get", json!({"taskId": task_d}), true).await;
    assert!(unknown_task(&other), "{label}: {other}");

    // Cy's task failed with the reason, and its route never ran: his
    // membership is gone, so the row is read as the database's owner.
    let deadline = Instant::now() + Duration::from_secs(30);
    let failed = loop {
        let row = admin
            .query_one(
                "SELECT status, coalesce(error_json::text, ''), coalesce(result_json::text, '') FROM agent_task WHERE id::text = $1",
                &[&task_c],
            )
            .await
            .expect("read cy's task");
        let row: (String, String, String) = (row.get(0), row.get(1), row.get(2));
        if row.0 != "working" {
            break row;
        }
        assert!(Instant::now() < deadline, "cy's task did not settle");
        tokio::time::sleep(Duration::from_millis(50)).await;
    };
    assert_eq!(failed.0, "failed", "{label}: {failed:?}");
    assert!(
        failed.1.contains("is no longer a member of the task's tenant") && failed.2.is_empty(),
        "{label}: a task whose caller is no longer its tenant's member fails with the reason: {failed:?}"
    );

    shutdown.cancel();
    let _ = tokio::time::timeout(Duration::from_secs(10), worker).await;
    println!("each tenant's MCP tasks ran in it: {label}");
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn each_tenants_mcp_tasks_run_in_it() {
    let admin_dsn = std::env::var("MT_PG_ADMIN_DSN").expect("MT_PG_ADMIN_DSN");
    let role_dsn = std::env::var("MT_PG_ROLE_DSN").expect("MT_PG_ROLE_DSN");
    let schema = std::env::var("MT_PG_SCHEMA").expect("MT_PG_SCHEMA");
    let role = std::env::var("MT_PG_ROLE").expect("MT_PG_ROLE");
    let pass = std::env::var("MT_PG_PASS").expect("MT_PG_PASS");
    setup_schema(&admin_dsn, &schema, &role, &pass).await;
    let res = tokio::spawn({
        let admin_dsn = admin_dsn.clone();
        let schema = schema.clone();
        async move {
            run_scenario(
                "superuser",
                &admin_dsn,
                &admin_dsn,
                &schema,
                "11111111-1111-4111-8111-111111111111",
                "22222222-2222-4222-8222-222222222222",
            )
            .await;
            run_scenario(
                "nobypassrls",
                &admin_dsn,
                &role_dsn,
                &schema,
                "33333333-3333-4333-8333-333333333333",
                "44444444-4444-4444-8444-444444444444",
            )
            .await;
        }
    })
    .await;
    teardown_schema(&admin_dsn, &schema, &role).await;
    res.expect("the tenants' MCP tasks");
}
