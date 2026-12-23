//! What the Rust runtime reads of a tenant's rows by statements of its own
//! for the calendar (D152) and an environment's search (#740), under
//! row-level security, run by TestRustTenantScopedStatementsEndToEnd: each
//! table of fixture-recurrence-db and fixture-search-env-db is a
//! Workspace's. Each create.sql is applied in a schema of its own at
//! TENANCY_TEST_DATABASE_URL, whose rows the database's own role seeds, and
//! the runtime's statements run as a role that is no superuser, which the
//! policies hold.

use std::sync::atomic::{AtomicUsize, Ordering};
use std::time::{SystemTime, UNIX_EPOCH};

use runtime::access::{issue_grant, IssueGrant};
use runtime::orm::calendar::{read_calendar, CalendarOptions, CalendarRead};
use runtime::orm::postgres::{deadpool_postgres, tokio_postgres, Repositories};
use runtime::orm::search_tables::{
    index_environment_search, reindex_environment_search, EnvironmentCopy, EnvironmentIndex, Indexed, SearchIndexing, SearchOptions,
};
use runtime::orm::{Definition, Error, Values};
use runtime::tenancy::TenantContext;
use runtime::{Principal, PrincipalKind};
use serde_json::{json, Value};

const ALPHA: &str = "00000000-0000-4000-8000-0000000000a1";
const BETA: &str = "00000000-0000-4000-8000-0000000000b2";
const PARTY: &str = "3cKSm7Pv2EM8Wl4z4XvMh1";

type Repos<'a> = Repositories<'a, deadpool_postgres::Transaction<'a>>;

struct Database {
    definition: &'static Definition,
    /// The database's own role, a superuser no policy holds.
    owner: deadpool_postgres::Pool,
    /// The application's role, which the policies hold.
    app: deadpool_postgres::Pool,
    admin: tokio_postgres::Client,
    schema: String,
}

fn pool(config: &tokio_postgres::Config) -> deadpool_postgres::Pool {
    let manager = deadpool_postgres::Manager::new(config.clone(), tokio_postgres::NoTls);
    deadpool_postgres::Pool::builder(manager).max_size(2).build().unwrap()
}

/// Runs `work` in a transaction of the pool's repositories, kept to
/// `tenant`, and commits it.
async fn tx<T>(
    pool: &deadpool_postgres::Pool,
    definition: &Definition,
    tenant: &str,
    work: impl AsyncFnOnce(&Repos<'_>) -> Result<T, Error>,
) -> Result<T, Error> {
    let mut client = pool.get().await.unwrap();
    let tx = client.transaction().await.unwrap();
    // A grant records who made it.
    let repos = Repositories::new(&tx, definition)?.acting(Some(PARTY.to_owned())).with_tenant(TenantContext::for_test(tenant, None));
    let out = work(&repos).await?;
    drop(repos);
    tx.commit().await.unwrap();
    Ok(out)
}

static SCHEMAS: AtomicUsize = AtomicUsize::new(0);

impl Database {
    /// A schema of its own with `ddl` applied, and `seed` run in it.
    async fn open(name: &str, definition: &'static Definition, ddl: &str, seed: &str) -> Self {
        let url = std::env::var("TENANCY_TEST_DATABASE_URL").expect("TENANCY_TEST_DATABASE_URL names the database");
        let mut config: tokio_postgres::Config = url.parse().unwrap();
        let (admin, connection) = config.connect(tokio_postgres::NoTls).await.unwrap();
        tokio::spawn(connection);
        let nanos = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_nanos();
        let schema = format!("tenancy_{name}_{nanos}_{}", SCHEMAS.fetch_add(1, Ordering::Relaxed));
        admin.batch_execute(&format!("CREATE SCHEMA {schema}")).await.unwrap();
        config.options(format!("-c search_path={schema},public"));
        let owner = pool(&config);
        let client = owner.get().await.unwrap();
        client.batch_execute(ddl).await.unwrap();
        client.batch_execute(seed).await.unwrap();
        client
            .batch_execute(&format!(
                "CREATE ROLE {schema} LOGIN PASSWORD 'tenancy' NOSUPERUSER NOBYPASSRLS;
                 GRANT USAGE ON SCHEMA {schema} TO {schema};
                 GRANT ALL ON ALL TABLES IN SCHEMA {schema} TO {schema};
                 GRANT ALL ON ALL SEQUENCES IN SCHEMA {schema} TO {schema}"
            ))
            .await
            .unwrap();
        drop(client);
        config.user(&schema).password("tenancy");
        Self { definition, owner, app: pool(&config), admin, schema }
    }

    /// Creates a row of the tenant's as the database's own role: its key.
    async fn create(&self, tenant: &str, table: &str, row: Value) -> String {
        tx(&self.owner, self.definition, tenant, async |r| {
            let row: Values = row.as_object().unwrap().clone();
            Ok(r.table(table)?.create_one(&row).await?["id"].as_str().unwrap().to_owned())
        })
        .await
        .unwrap()
    }

    async fn drop(self) {
        let Self { owner, app, admin, schema, .. } = self;
        app.close();
        owner.close();
        admin
            .batch_execute(&format!("DROP OWNED BY {schema}; DROP SCHEMA {schema} CASCADE; DROP ROLE {schema}"))
            .await
            .unwrap();
    }
}

fn workspaces() -> String {
    format!("INSERT INTO workspace (id, name) VALUES ('{ALPHA}', 'Alpha'), ('{BETA}', 'Beta');")
}

/// A base62 UUID's hyphenated text, as the queue's message holds it.
fn hyphen(base62: &str) -> String {
    const DIGITS: &str = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";
    let n = base62.chars().fold(0u128, |n, c| n * 62 + DIGITS.find(c).unwrap() as u128);
    let h = format!("{n:032x}");
    format!("{}-{}-{}-{}-{}", &h[0..8], &h[8..12], &h[12..16], &h[16..20], &h[20..])
}

fn case(name: &str) {
    println!("case: {name}");
}

#[tokio::test]
async fn the_calendar_is_the_tenants() {
    case("the calendar as a transaction's first statement holds the occurrences of the tenant's rows alone");
    // A filing of each tenant, with an occurrence due in ten days.
    let seed = format!(
        "{}
         INSERT INTO filing (tenant_id, title) VALUES ('{ALPHA}', 'Alpha''s return'), ('{BETA}', 'Beta''s return');
         INSERT INTO filing_recurrence_occurrences (tenant_id, filing_id, key, due, due_at, state)
           SELECT tenant_id, id, 'first', now() + interval '10 days', now() + interval '10 days', 'open' FROM filing",
        workspaces()
    );
    let db = Database::open("calendar", calendar_types::orm::postgres_definition().unwrap(), include_str!("../create_calendar.sql"), &seed).await;
    let worker = Principal::new("worker", ["filings.work"]);
    let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_millis() as i64;
    let read = CalendarRead {
        from: now.to_string(),
        to: (now + 45 * 86_400_000).to_string(),
        sources: Some(vec!["filing".to_owned()]),
        ..CalendarRead::default()
    };
    for (tenant, title) in [(ALPHA, "Alpha's return"), (BETA, "Beta's return")] {
        let calendar = tx(&db.app, db.definition, tenant, async |r| read_calendar(r, Some(&worker), &read, &CalendarOptions::default()).await)
            .await
            .unwrap();
        assert_eq!(calendar.entries.iter().map(|entry| entry.title.as_str()).collect::<Vec<_>>(), [title]);
    }
    db.drop().await;
}

/// The source database, each tenant with a note, and the environment's
/// search database; the notes' keys, alpha's and then beta's.
async fn environment() -> (Database, Database, [String; 2]) {
    let source = Database::open("source", source_types::orm::postgres_definition().unwrap(), include_str!("../create_source.sql"), &workspaces()).await;
    let index = Database::open("index", index_types::orm::postgres_definition().unwrap(), include_str!("../create_index.sql"), "").await;
    let note = async |tenant, title: &str| source.create(tenant, "Note", json!({ "project": "p1", "title": title })).await;
    let notes = [note(ALPHA, "Harbour lights").await, note(BETA, "Harbour bridge").await];
    (source, index, notes)
}

/// The rows the environment's index holds, tombstones left out: each
/// title, and how many entries its reach has.
async fn copied(index: &Database) -> Vec<(String, i32)> {
    let client = index.owner.get().await.unwrap();
    let rows = client
        .query("SELECT title, COALESCE(cardinality(reach), 0) FROM environment_search_index WHERE text_hash IS NOT NULL ORDER BY title", &[])
        .await
        .unwrap();
    rows.iter().map(|row| (row.get(0), row.get(1))).collect()
}

/// Indexes a source's row and copies it, as its queue's worker does.
async fn copy_row(source: &Database, index: &Database, table: &str, key: &str) -> Indexed {
    let client = index.app.get().await.unwrap();
    let copy = EnvironmentCopy { database: "app", index: EnvironmentIndex::new(&client, index.definition) };
    let message = SearchIndexing { source_table: table.to_owned(), source_key: hyphen(key) };
    let mut worker = source.app.get().await.unwrap();
    index_environment_search(&mut worker, source.definition, &copy, &message, &SearchOptions::default()).await.unwrap()
}

/// Grants the party alpha's note, through a role that reaches nothing else.
async fn grant(source: &Database, note: &str) -> String {
    source.create(ALPHA, "Role", json!({ "name": "viewer", "permissions": [], "reaches": [] })).await;
    let input = IssueGrant {
        holder: PARTY.to_owned(),
        holder_kind: PrincipalKind::Party,
        role: "viewer".to_owned(),
        target_type: "Note".to_owned(),
        target_id: note.to_owned(),
        starts_at: None,
        ends_at: None,
        ends_when: None,
    };
    let issued = tx(&source.app, source.definition, ALPHA, async |r| issue_grant(r, &input).await).await.unwrap();
    issued.grant["id"].as_str().unwrap().to_owned()
}

#[tokio::test]
async fn a_row_and_its_reach_are_copied() {
    case("a row and the reach of its tenant's grants are copied to the environment's index");
    let (source, index, notes) = environment().await;
    for note in &notes {
        assert_eq!(copy_row(&source, &index, "Note", note).await, Indexed::Indexed);
    }
    assert_eq!(copied(&index).await, [("Harbour bridge".to_owned(), 0), ("Harbour lights".to_owned(), 0)]);
    // A grant's own message, and a row's copy after it, hold its reach.
    let granted = grant(&source, &notes[0]).await;
    let expected = [("Harbour bridge".to_owned(), 0), ("Harbour lights".to_owned(), 1)];
    assert_eq!(copy_row(&source, &index, "Grant", &granted).await, Indexed::Grant);
    assert_eq!(copied(&index).await, expected);
    for note in &notes {
        copy_row(&source, &index, "Note", note).await;
    }
    assert_eq!(copied(&index).await, expected);
    source.drop().await;
    index.drop().await;
}

#[tokio::test]
async fn a_reindex_copies_every_tenants_rows() {
    case("a reindex of the environment's index keeps and copies the rows of every tenant");
    let (source, index, notes) = environment().await;
    grant(&source, &notes[0]).await;
    for note in &notes {
        copy_row(&source, &index, "Note", note).await;
    }
    let client = index.app.get().await.unwrap();
    let copy = EnvironmentCopy { database: "app", index: EnvironmentIndex::new(&client, index.definition) };
    let mut worker = source.app.get().await.unwrap();
    assert_eq!(reindex_environment_search(&mut worker, source.definition, &copy, None, Some(1)).await.unwrap(), 2);
    assert_eq!(copied(&index).await, [("Harbour bridge".to_owned(), 0), ("Harbour lights".to_owned(), 1)]);
    // The setting is each transaction's: the connection keeps none.
    let left: Option<String> = worker.query_one("SELECT current_setting('app.tenant_bypass', true)", &[]).await.unwrap().get(0);
    assert_eq!(left.unwrap_or_default(), "");
    drop(worker);
    drop(client);
    source.drop().await;
    index.drop().await;
}
