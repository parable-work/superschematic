//! Role grants and role proposals that are a tenant's rows (#923): the
//! identity store writes and reads them in the task's tenant, and refuses
//! them in none, on SQLite, which has no row-level security, and on the
//! Postgres `SUPERSCHEMATIC_IDENTITY_TEST_DATABASE_URL` names as a role its
//! policies hold.

mod support;

use std::future::Future;
use std::sync::Arc;
use std::time::Duration;

use serde_json::json;
use superschematic_http_runtime::identity::{
    Config, Dialect, FirstUser, NewRoleProposal, NewUser, RegisterInput, Registration, Role,
    RoleProposal, RoleReview, Service, SqlStore, SqlValue, Store, StoreError, Transport,
    CODE_FORBIDDEN, ROLE_PROPOSAL_KIND_GRANT_ROLE, ROLE_PROPOSAL_KIND_UPDATE_ROLE,
};
use superschematic_http_runtime::tenancy::{scope_tenant, TenantContext};
use support::{at, databases, TestDb};

const TEST_CONFIG: &str = r#"{"password": {"argon2": {"memoryKiB": 64, "iterations": 1, "parallelism": 1}}, "trustedOrigins": ["https://app.example.com"]}"#;
const PASSWORD: &str = "correct horse battery staple";
const ALPHA: &str = "11111111-1111-4111-8111-111111111111";
const BETA: &str = "22222222-2222-4222-8222-222222222222";

/// The grants and proposals of the fixture as a schema with a `@tenant`
/// table has them.
const SQLITE_DDL: &str = r#"
DROP INDEX "uq_user_role_grant_user_role";
ALTER TABLE "user_role_grant" ADD COLUMN "tenant_id" TEXT NOT NULL CHECK ("tenant_id" <> '') DEFAULT '';
CREATE UNIQUE INDEX "uq_user_role_grant_tenant" ON "user_role_grant" ("tenant_id", "user_id", "role_id");
CREATE TABLE "user_role_proposal" (
  "id" TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(4)) || '-' || hex(randomblob(2)) || '-4' || substr(hex(randomblob(2)), 2) || '-8' || substr(hex(randomblob(2)), 2) || '-' || hex(randomblob(6)))),
  "tenant_id" TEXT NOT NULL,
  "kind" TEXT NOT NULL,
  "status" TEXT NOT NULL,
  "role_id" TEXT NOT NULL,
  "user_id" TEXT,
  "role_name" TEXT,
  "permissions" TEXT,
  "proposed_by" TEXT NOT NULL,
  "proposed_at" TEXT NOT NULL,
  "decided_by" TEXT,
  "decided_at" TEXT
);"#;

const POSTGRES_DDL: &str = r#"
DROP INDEX uq_user_role_grant_user_role;
ALTER TABLE user_role_grant ADD COLUMN tenant_id UUID NOT NULL;
CREATE UNIQUE INDEX uq_user_role_grant_tenant ON user_role_grant (tenant_id, user_id, role_id);
CREATE TABLE user_role_proposal (
  id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id UUID NOT NULL,
  kind TEXT NOT NULL,
  status TEXT NOT NULL,
  role_id UUID NOT NULL,
  user_id UUID,
  role_name TEXT,
  permissions TEXT[],
  proposed_by UUID NOT NULL,
  proposed_at TIMESTAMPTZ NOT NULL,
  decided_by UUID,
  decided_at TIMESTAMPTZ
);"#;

/// A `@tenant` table and its `@tenantMembers`, which marks guests.
const SQLITE_MEMBERS_DDL: &str = r#"
CREATE TABLE "workspace" ("id" TEXT PRIMARY KEY);
CREATE TABLE "workspace_member" (
  "id" TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))),
  "tenant_id" TEXT NOT NULL,
  "user_id" TEXT NOT NULL REFERENCES "user" ("id"),
  "created_at" TEXT NOT NULL,
  "revoked_at" TEXT,
  "guest" INTEGER NOT NULL DEFAULT 0,
  UNIQUE ("tenant_id", "user_id")
);"#;

const POSTGRES_MEMBERS_DDL: &str = r#"
CREATE TABLE workspace (id UUID PRIMARY KEY);
CREATE TABLE workspace_member (
  id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
  tenant_id UUID NOT NULL,
  user_id UUID NOT NULL REFERENCES "user"(id),
  created_at TIMESTAMPTZ NOT NULL,
  revoked_at TIMESTAMPTZ,
  guest BOOLEAN NOT NULL DEFAULT FALSE,
  UNIQUE (tenant_id, user_id)
);"#;

struct Harness {
    db: TestDb,
    store: Arc<SqlStore>,
    role: Option<String>,
}

/// The databases the cases run on, each with a tenant's grants and
/// proposals. The Postgres one runs as a role that neither owns the tables
/// nor bypasses their policies, on the store's one connection, so a tenant
/// that outlived its transaction would show.
async fn harnesses() -> Vec<Harness> {
    harnesses_of(false).await
}

/// [`harnesses`], with a `@tenantMembers` table when `members` is set.
async fn harnesses_of(members: bool) -> Vec<Harness> {
    let mut out = Vec::new();
    for db in databases().await {
        let role = match db.client.dialect() {
            Dialect::Sqlite => {
                execute_all(&db, SQLITE_DDL).await;
                if members {
                    execute_all(&db, SQLITE_MEMBERS_DDL).await;
                }
                None
            }
            // The role is set on a connection, which a pool has many of.
            Dialect::Postgres if db.name != "postgres" => {
                db.close().await;
                continue;
            }
            Dialect::Postgres => {
                if members {
                    execute_all(&db, POSTGRES_MEMBERS_DDL).await;
                }
                Some(enter_role(&db).await)
            }
        };
        let store = Arc::new(db.store(&support::descriptor(|d| {
            d["roleGrant"]["columns"]["tenant"] = json!("tenant_id");
            if members {
                d["tenancy"] = json!({
                    "tenantTable": "workspace",
                    "tenantKey": "id",
                    "members": {
                        "table": "workspace_member",
                        "columns": {
                            "id": "id", "tenant": "tenant_id", "user": "user_id",
                            "createdAt": "created_at", "revokedAt": "revoked_at",
                            "guest": "guest"
                        }
                    }
                });
            }
            d["roleProposal"] = json!({
                "table": "user_role_proposal",
                "columns": {
                    "id": "id", "kind": "kind", "status": "status",
                    "role": "role_id", "user": "user_id",
                    "roleName": "role_name", "permissions": "permissions",
                    "proposedBy": "proposed_by", "proposedAt": "proposed_at",
                    "decidedBy": "decided_by", "decidedAt": "decided_at",
                    "tenant": "tenant_id"
                }
            });
        })));
        eprintln!("on {}", db.name);
        out.push(Harness { db, store, role });
    }
    out
}

async fn execute_all(db: &TestDb, ddl: &str) {
    for statement in ddl.split(";\n").map(str::trim).filter(|s| !s.is_empty()) {
        db.client
            .execute(statement, &[])
            .await
            .unwrap_or_else(|err| panic!("{statement}: {err}"));
    }
}

/// Puts the two tables under the policies the SQL generator writes, and the
/// connection in a role they hold.
async fn enter_role(db: &TestDb) -> String {
    execute_all(db, POSTGRES_DDL).await;
    let rows = db
        .client
        .query("SELECT CAST(current_schema() AS TEXT)", &[])
        .await
        .unwrap();
    let SqlValue::Text(schema) = &rows[0][0] else {
        panic!("the schema is {:?}", rows[0][0]);
    };
    let role = format!("{schema}_app");
    let policy = "current_setting('app.tenant_bypass', true) = 'on' OR tenant_id = NULLIF(current_setting('app.tenant_id', true), '')::uuid";
    let mut ddl = String::new();
    for table in ["user_role_grant", "user_role_proposal"] {
        ddl.push_str(&format!(
            "ALTER TABLE {table} ENABLE ROW LEVEL SECURITY;\n\
             ALTER TABLE {table} FORCE ROW LEVEL SECURITY;\n\
             CREATE POLICY tenant_isolation ON {table} USING ({policy}) WITH CHECK ({policy});\n"
        ));
    }
    ddl.push_str(&format!(
        "CREATE ROLE {role} NOSUPERUSER NOBYPASSRLS;\n\
         GRANT USAGE ON SCHEMA {schema} TO {role};\n\
         GRANT ALL ON ALL TABLES IN SCHEMA {schema} TO {role};\n\
         SET ROLE {role};\n"
    ));
    execute_all(db, &ddl).await;
    role
}

async fn in_tenant<F: Future>(tenant: &str, fut: F) -> F::Output {
    scope_tenant(TenantContext::for_test(tenant, None), fut).await
}

fn names(roles: &[Role]) -> Vec<&str> {
    roles.iter().map(|role| role.name.as_str()).collect()
}

#[track_caller]
fn no_tenant<T: std::fmt::Debug>(result: Result<T, StoreError>) {
    assert!(matches!(result, Err(StoreError::NoTenant)), "{result:?}");
}

#[track_caller]
fn not_found<T: std::fmt::Debug>(result: Result<T, StoreError>) {
    assert!(matches!(result, Err(StoreError::NotFound)), "{result:?}");
}

impl Harness {
    fn service(&self, registration: Registration) -> Service {
        Service::new(
            self.store.clone(),
            Config::parse(TEST_CONFIG.as_bytes()).unwrap(),
        )
        .unwrap()
        .with_clock(Arc::new(|| at(Duration::ZERO)))
        .with_registration(registration)
        .unwrap()
    }

    async fn user(&self, login: &str) -> String {
        let new = NewUser {
            login: login.to_owned(),
            name: "A User".to_owned(),
            password_hash: "hash".to_owned(),
            at: at(Duration::ZERO),
        };
        // It grants no role, so it needs no tenant.
        self.store.create_user(new).await.unwrap().id
    }

    async fn role(&self, name: &str, permissions: &[&str]) -> String {
        let permissions: Vec<String> = permissions.iter().map(ToString::to_string).collect();
        self.store.create_role(name, &permissions).await.unwrap().id
    }

    /// The names of the roles the user holds in `tenant`.
    async fn held(&self, tenant: &str, user: &str) -> Vec<String> {
        let roles = in_tenant(tenant, self.store.user_roles(user))
            .await
            .unwrap();
        names(&roles).iter().map(ToString::to_string).collect()
    }

    async fn users(&self) -> i64 {
        let rows = self
            .db
            .client
            .query(r#"SELECT COUNT(*) FROM "user""#, &[])
            .await
            .unwrap();
        match rows[0][0] {
            SqlValue::Int(n) => n,
            ref other => panic!("a count is {other:?}"),
        }
    }

    async fn close(self) {
        if let Some(role) = &self.role {
            let ddl = format!("RESET ROLE;\nDROP OWNED BY {role};\nDROP ROLE {role};\n");
            execute_all(&self.db, &ddl).await;
        }
        self.db.close().await;
    }
}

fn registering(login: &str) -> RegisterInput {
    RegisterInput {
        login: login.to_owned(),
        password: PASSWORD.to_owned(),
        ..RegisterInput::default()
    }
}

/// A registration grants the default roles in the request's tenant, and in
/// no tenant is 403 and creates no user.
#[tokio::test]
async fn a_registrations_default_roles_are_the_requests_tenants() {
    for h in harnesses().await {
        let service = h.service(Registration {
            default_roles: vec!["member".to_owned()],
            ..Registration::default()
        });
        let refused = service
            .register(&registering("ada@example.com"))
            .await
            .unwrap_err();
        assert_eq!(refused.code, CODE_FORBIDDEN, "{refused:?}");
        assert_eq!(h.users().await, 0);

        let ada = in_tenant(ALPHA, service.register(&registering("ada@example.com")))
            .await
            .unwrap()
            .register_result()
            .user
            .id;
        assert_eq!(h.held(ALPHA, &ada).await, ["member"]);
        assert!(h.held(BETA, &ada).await.is_empty());
        h.close().await;
    }
}

/// The first administrator is the first of the request's tenant: another
/// tenant's grants neither make nor rule one out.
#[tokio::test]
async fn each_tenant_has_its_own_first_administrator() {
    for h in harnesses().await {
        let service = h.service(Registration {
            first_user: Some(FirstUser {
                role: "admin".to_owned(),
                permissions: vec!["identity".to_owned()],
            }),
            ..Registration::default()
        });
        let refused = service
            .register(&registering("ada@example.com"))
            .await
            .unwrap_err();
        assert_eq!(refused.code, CODE_FORBIDDEN, "{refused:?}");
        assert_eq!(h.users().await, 0);

        let mut ids = Vec::new();
        for (tenant, login) in [
            (ALPHA, "ada@example.com"),
            (ALPHA, "bob@example.com"),
            (BETA, "cy@example.com"),
            (BETA, "di@example.com"),
        ] {
            let registered = in_tenant(tenant, service.register(&registering(login)))
                .await
                .unwrap();
            ids.push(registered.register_result().user.id);
        }
        assert_eq!(h.held(ALPHA, &ids[0]).await, ["admin"]);
        assert!(h.held(BETA, &ids[0]).await.is_empty());
        assert!(h.held(ALPHA, &ids[1]).await.is_empty());
        assert_eq!(h.held(BETA, &ids[2]).await, ["admin"]);
        assert!(h.held(ALPHA, &ids[2]).await.is_empty());
        assert!(h.held(BETA, &ids[3]).await.is_empty());
        h.close().await;
    }
}

/// With a `@tenantMembers` table the first administrator of a tenant is a
/// member of it, no guest, so their requests there are served, and nobody
/// else who registers is one.
#[tokio::test]
async fn a_tenants_first_administrator_is_a_member_of_it() {
    for h in harnesses_of(true).await {
        let service = h.service(Registration {
            first_user: Some(FirstUser {
                role: "admin".to_owned(),
                permissions: vec!["identity".to_owned()],
            }),
            ..Registration::default()
        });
        let mut ids = Vec::new();
        let mut tokens = Vec::new();
        for (tenant, login) in [
            (ALPHA, "ada@example.com"),
            (ALPHA, "bob@example.com"),
            (BETA, "cy@example.com"),
        ] {
            let input = RegisterInput {
                session: "bearer".to_owned(),
                ..registering(login)
            };
            let registered = in_tenant(tenant, service.register(&input)).await.unwrap();
            let result = registered.register_result();
            ids.push(result.user.id);
            tokens.push(result.token.unwrap());
        }
        for (user, alpha, beta) in [(0, true, false), (1, false, false), (2, false, true)] {
            for (tenant, member) in [(ALPHA, alpha), (BETA, beta)] {
                let found = h.store.is_tenant_member(tenant, &ids[user]).await.unwrap();
                assert_eq!(found, member, "user {user} in {tenant}");
                let tenant = TenantContext::for_test(tenant, None);
                let caller = service
                    .authenticate_token_in_tenant(&tokens[user], Transport::Bearer, Some(&tenant))
                    .await;
                if member {
                    let caller = caller.unwrap();
                    assert_eq!(names(&caller.roles), ["admin"]);
                    assert!(!caller.guest);
                } else {
                    assert_eq!(caller.unwrap_err().code, CODE_FORBIDDEN);
                }
            }
        }
        h.close().await;
    }
}

/// A role is granted, read and revoked in the task's tenant alone, and in
/// none is refused.
#[tokio::test]
async fn a_grant_is_written_and_read_in_the_tasks_tenant() {
    for h in harnesses().await {
        let ada = h.user("ada@example.com").await;
        let admin = h.role("admin", &["identity"]).await;
        let viewer = h.role("viewer", &["items.read"]).await;
        let store = &h.store;
        let now = at(Duration::ZERO);

        no_tenant(store.grant_role(&ada, &admin, now).await);
        in_tenant(ALPHA, store.grant_role(&ada, &admin, now))
            .await
            .unwrap();
        in_tenant(ALPHA, store.grant_role(&ada, &admin, now))
            .await
            .unwrap();
        in_tenant(BETA, store.grant_role(&ada, &viewer, now))
            .await
            .unwrap();

        for (tenant, role) in [(ALPHA, "admin"), (BETA, "viewer")] {
            assert_eq!(h.held(tenant, &ada).await, [role]);
            let got = in_tenant(tenant, store.get_user(&ada)).await.unwrap();
            assert_eq!(names(&got.roles), [role]);
            let listed = in_tenant(tenant, store.list_users()).await.unwrap();
            assert_eq!(names(&listed[0].roles), [role]);
            let named = store.user_roles_in_tenant(tenant, &ada).await.unwrap();
            assert_eq!(names(&named), [role]);
        }
        no_tenant(store.user_roles(&ada).await);
        no_tenant(store.get_user(&ada).await);
        no_tenant(store.list_users().await);

        // Another tenant's revocation leaves the grant.
        no_tenant(store.revoke_role(&ada, &admin).await);
        in_tenant(BETA, store.revoke_role(&ada, &admin))
            .await
            .unwrap();
        assert_eq!(h.held(ALPHA, &ada).await, ["admin"]);
        in_tenant(ALPHA, store.revoke_role(&ada, &admin))
            .await
            .unwrap();
        assert!(h.held(ALPHA, &ada).await.is_empty());
        assert_eq!(h.held(BETA, &ada).await, ["viewer"]);

        // A changed login answers the roles the user holds in the tenant.
        let changed = |login: &'static str| {
            let trust = superschematic_http_runtime::identity::LoginIdentityTrust::Unverified;
            store.change_login(&ada, login, trust, now)
        };
        no_tenant(changed("ada2@example.com").await);
        let user = in_tenant(BETA, changed("ada2@example.com")).await.unwrap();
        assert_eq!(user.login, "ada2@example.com");
        assert_eq!(names(&user.roles), ["viewer"]);

        // A deleted role's grants go in every tenant.
        store.delete_role(&viewer).await.unwrap();
        assert!(h.held(BETA, &ada).await.is_empty());
        h.close().await;
    }
}

/// A signed-in caller holds the roles of the request's tenant, and a request
/// in none is 403, as the Go and TypeScript runtimes answer. The operations
/// that name a tenant need no task's.
#[tokio::test]
async fn a_callers_roles_are_the_requests_tenants() {
    for h in harnesses().await {
        let service = h.service(Registration {
            first_user: Some(FirstUser {
                role: "admin".to_owned(),
                permissions: vec!["identity".to_owned(), "items".to_owned()],
            }),
            ..Registration::default()
        });
        let input = RegisterInput {
            session: "bearer".to_owned(),
            ..registering("ada@example.com")
        };
        let registered = in_tenant(ALPHA, service.register(&input)).await.unwrap();
        let token = registered.register_result().token.unwrap();

        let alpha = TenantContext::for_test(ALPHA, None);
        let caller = |tenant| {
            let (service, token) = (&service, token.clone());
            async move {
                service
                    .authenticate_token_in_tenant(&token, Transport::Bearer, tenant)
                    .await
            }
        };
        let ada = caller(Some(&alpha)).await.unwrap();
        assert_eq!(names(&ada.roles), ["admin"]);
        let beta = TenantContext::for_test(BETA, None);
        assert!(caller(Some(&beta)).await.unwrap().roles.is_empty());
        let refused = caller(None).await.unwrap_err();
        assert_eq!(refused.code, CODE_FORBIDDEN, "{refused:?}");

        let bob = h.user("bob@example.com").await;
        let viewer = h.role("viewer", &["items.read"]).await;
        let granted = service
            .grant_role_in_tenant(&ada, &alpha, &bob, &viewer)
            .await
            .unwrap();
        assert_eq!(granted.roles[0].name, "viewer");
        assert!(h.held(BETA, &bob).await.is_empty());
        let revoked = service
            .revoke_role_in_tenant(&ada, &alpha, &bob, &viewer)
            .await
            .unwrap();
        assert!(revoked.roles.is_empty());

        // Under role review no grant is made directly, in a tenant either.
        let reviewed = h
            .service(Registration::default())
            .with_role_review(RoleReview {
                permission: "identity.roles.review".to_owned(),
            })
            .unwrap();
        let refused = reviewed
            .grant_role_in_tenant(&ada, &alpha, &bob, &viewer)
            .await
            .unwrap_err();
        assert_eq!(refused.code, CODE_FORBIDDEN, "{refused:?}");
        assert!(h.held(ALPHA, &bob).await.is_empty());
        h.close().await;
    }
}

/// A proposal is opened, listed and decided in the task's tenant alone, its
/// grant is written there, and in no tenant each is refused.
#[tokio::test]
async fn a_proposal_is_opened_and_decided_in_the_tasks_tenant() {
    for h in harnesses().await {
        let ada = h.user("ada@example.com").await;
        let bob = h.user("bob@example.com").await;
        let viewer = h.role("viewer", &["items.read"]).await;
        let store = &h.store;
        let now = at(Duration::ZERO);
        let grant = || NewRoleProposal {
            kind: ROLE_PROPOSAL_KIND_GRANT_ROLE.to_owned(),
            role_id: viewer.clone(),
            user_id: Some(ada.clone()),
            role_name: None,
            permissions: None,
            proposed_by: ada.clone(),
            proposed_at: now,
        };

        no_tenant(store.create_role_proposal(grant()).await);
        let opened = in_tenant(ALPHA, store.create_role_proposal(grant()))
            .await
            .unwrap();
        let other = in_tenant(BETA, store.create_role_proposal(grant()))
            .await
            .unwrap();

        let ids = |listed: Vec<RoleProposal>| -> Vec<String> {
            listed.into_iter().map(|proposal| proposal.id).collect()
        };
        for status in [None, Some("pending")] {
            no_tenant(store.list_role_proposals(status).await);
            let listed = in_tenant(ALPHA, store.list_role_proposals(status)).await;
            assert_eq!(ids(listed.unwrap()), [opened.id.as_str()]);
            let listed = in_tenant(BETA, store.list_role_proposals(status)).await;
            assert_eq!(ids(listed.unwrap()), [other.id.as_str()]);
        }

        no_tenant(store.approve_role_proposal(&opened.id, &bob, now).await);
        no_tenant(store.deny_role_proposal(&opened.id, &bob, now).await);
        not_found(in_tenant(BETA, store.approve_role_proposal(&opened.id, &bob, now)).await);
        not_found(in_tenant(BETA, store.deny_role_proposal(&opened.id, &bob, now)).await);

        let approved = in_tenant(ALPHA, store.approve_role_proposal(&opened.id, &bob, now))
            .await
            .unwrap();
        assert_eq!(approved.status, "approved");
        assert_eq!(h.held(ALPHA, &ada).await, ["viewer"]);
        assert!(h.held(BETA, &ada).await.is_empty());
        let denied = in_tenant(BETA, store.deny_role_proposal(&other.id, &bob, now))
            .await
            .unwrap();
        assert_eq!(denied.status, "denied");
        assert!(h.held(BETA, &ada).await.is_empty());

        let edit = NewRoleProposal {
            kind: ROLE_PROPOSAL_KIND_UPDATE_ROLE.to_owned(),
            user_id: None,
            role_name: Some("reader".to_owned()),
            permissions: Some(vec!["items.list".to_owned()]),
            ..grant()
        };
        let edit = in_tenant(BETA, store.create_role_proposal(edit))
            .await
            .unwrap();
        in_tenant(BETA, store.approve_role_proposal(&edit.id, &bob, now))
            .await
            .unwrap();
        assert_eq!(store.get_role(&viewer).await.unwrap().name, "reader");
        h.close().await;
    }
}
