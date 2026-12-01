//! One search index per environment end to end in Rust (#740), run by
//! TestRustEnvironmentSearchEndToEnd: two source schemas of
//! fixture-search-env-db (east and west) and one search database schema of
//! fixture-search-index-db.

use std::collections::{BTreeMap, BTreeSet};
use std::sync::atomic::{AtomicUsize, Ordering};
use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

use async_trait::async_trait;
use axum::body::Body;
use http::Request;
use http_body_util::BodyExt;
use index_types::orm::postgres::tables as index_tables;
use index_types::orm::postgres_definition as index_definition;
use runtime::access::{issue_grant, reaches_of, revoke_grant, GrantAuthenticator, IssueGrant};
use runtime::orm::postgres::{deadpool_postgres, tokio_postgres, Tables};
use runtime::orm::search_tables::{
    call_environment_search_tool, environment_search_routes, index_environment_search,
    reindex_environment_search, search_environment, search_tables, Embedder, EnvironmentCopy,
    EnvironmentIndex, EnvironmentSearchOptions, EnvironmentSearchRequest, EnvironmentSearchResult,
    EnvironmentSearchRoutes, SearchEmbeddings, SearchIndexing, SearchOptions, SearchRequest,
};
use runtime::orm::{AccessCaller, Caller, Error, FindOptions, Values, WriteOptions};
use runtime::{Authenticator, BoxError, GrantReach, Principal, PrincipalKind};
use serde_json::{json, Map, Value};
use source_types::orm::postgres::Repositories;
use source_types::orm::postgres_definition as source_definition;
use tower::ServiceExt;

const BASE62: &[u8; 62] = b"0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz";

fn uuid(n: u128) -> String {
    let mut number = (0x4000u128 << 64) | (0x8000u128 << 48) | n;
    let mut digits = Vec::new();
    while number > 0 {
        digits.push(BASE62[(number % 62) as usize]);
        number /= 62;
    }
    digits.reverse();
    String::from_utf8(digits).unwrap()
}

fn hyphen(base62: &str) -> String {
    let mut n = 0u128;
    for c in base62.bytes() {
        n = n * 62 + BASE62.iter().position(|b| *b == c).unwrap() as u128;
    }
    let h = format!("{n:032x}");
    format!(
        "{}-{}-{}-{}-{}",
        &h[0..8],
        &h[8..12],
        &h[12..16],
        &h[16..20],
        &h[20..]
    )
}

fn values(value: Value) -> Values {
    value.as_object().cloned().unwrap()
}

fn case(name: &str) {
    println!("case: {name}");
}

fn user(subject: &str) -> Principal {
    Principal::new(subject, Vec::<String>::new())
}

const INDEXED: &[(&str, &[&str])] = &[
    ("Folder", &["name"]),
    ("Document", &["title", "text"]),
    ("Contract", &["name", "summary"]),
    ("Unit", &["name", "notes"]),
    ("Note", &["title", "text"]),
];

fn words_of(value: Option<&Value>) -> Vec<String> {
    let text = match value {
        Some(Value::String(text)) => text.to_lowercase(),
        _ => String::new(),
    };
    text.split(|c: char| !c.is_alphanumeric())
        .map(str::to_owned)
        .collect()
}

struct Database {
    pool: deadpool_postgres::Pool,
    admin: tokio_postgres::Client,
    schema: String,
}

static SCHEMA_SEQ: AtomicUsize = AtomicUsize::new(0);

async fn connect(config: &tokio_postgres::Config) -> tokio_postgres::Client {
    let (client, connection) = config.connect(tokio_postgres::NoTls).await.unwrap();
    tokio::spawn(connection);
    client
}

async fn open_schema(prefix: &str, ddl: &str) -> Database {
    let url = std::env::var("SEARCH_TEST_DATABASE_URL")
        .expect("SEARCH_TEST_DATABASE_URL names the database");
    let config: tokio_postgres::Config = url.parse().unwrap();
    let admin = connect(&config).await;
    let nanos = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap()
        .as_nanos();
    let seq = SCHEMA_SEQ.fetch_add(1, Ordering::SeqCst);
    let schema = format!("{prefix}_{nanos}_{seq}");
    admin
        .batch_execute(&format!("CREATE SCHEMA {schema}"))
        .await
        .unwrap();
    let mut scoped = config;
    scoped.options(format!("-c search_path={schema},public"));
    let client = connect(&scoped).await;
    client.batch_execute(ddl).await.unwrap();
    let manager = deadpool_postgres::Manager::new(scoped, tokio_postgres::NoTls);
    let pool = deadpool_postgres::Pool::builder(manager)
        .max_size(8)
        .build()
        .unwrap();
    Database {
        pool,
        admin,
        schema,
    }
}

#[derive(Clone)]
enum Who {
    User(String),
    System,
}

type Repos<'a> = Repositories<'a, deadpool_postgres::Transaction<'a>>;

impl Database {
    async fn tx<T>(&self, who: &Who, work: impl AsyncFnOnce(&Repos<'_>) -> T) -> T {
        let mut client = self.pool.get().await.unwrap();
        let tx = client.transaction().await.unwrap();
        let repos = Repositories::new(&tx).unwrap();
        let repos = match who {
            Who::System => repos.as_system(),
            Who::User(subject) => repos
                .acting(Some(subject.clone()))
                .with_caller(Caller {
                    subject: subject.clone(),
                    permissions: Vec::new(),
                    stands_in: false,
                    ..Default::default()
                })
                .with_access(AccessCaller::of(Some(&Principal::new(
                    subject.clone(),
                    Vec::<String>::new(),
                )))),
        };
        let out = work(&repos).await;
        drop(repos);
        tx.commit().await.unwrap();
        out
    }

    async fn create(&self, who: &Who, table: &str, row: Value) -> String {
        self.tx(who, async |r| {
            let created = r.untyped().table(table)?.create_one(&values(row)).await?;
            Ok::<_, Error>(created["id"].as_str().unwrap().to_owned())
        })
        .await
        .unwrap()
    }

    async fn update(&self, who: &Who, table: &str, key: &str, set: Value) {
        self.tx(who, async |r| {
            r.untyped()
                .table(table)?
                .update_one(&json!(key), &values(set), &WriteOptions::default())
                .await
                .map(|_| ())
        })
        .await
        .unwrap();
    }

    async fn delete(&self, table: &str, key: &str) {
        self.tx(&Who::System, async |r| {
            r.untyped()
                .table(table)?
                .delete_one(&json!(key), &WriteOptions::default())
                .await
        })
        .await
        .unwrap();
    }

    async fn drop_schema(&self) {
        self.pool.close();
        let _ = self
            .admin
            .batch_execute(&format!("DROP SCHEMA {} CASCADE", self.schema))
            .await;
    }
}

struct StubAuth(Principal);

#[async_trait]
impl Authenticator for StubAuth {
    async fn authenticate(
        &self,
        parts: &http::request::Parts,
    ) -> Result<Option<Principal>, runtime::ApiError> {
        if parts
            .headers
            .get("authorization")
            .and_then(|v| v.to_str().ok())
            == Some("Bearer bob")
        {
            Ok(Some(self.0.clone()))
        } else {
            Ok(None)
        }
    }
}

struct Down;

#[async_trait]
impl Embedder for Down {
    async fn embed(&self, _texts: &[String]) -> Result<Vec<Vec<f64>>, BoxError> {
        Err("should not embed".into())
    }
}

#[tokio::test]
async fn environment_search_end_to_end() {
    let east = open_schema("rs_env_east", include_str!("../create_source.sql")).await;
    let west = open_schema("rs_env_west", include_str!("../create_source.sql")).await;
    let search = open_schema("rs_env_index", include_str!("../create_index.sql")).await;

    let src_def = source_definition().unwrap();
    let idx_def = index_definition().unwrap();
    let sources = BTreeMap::from([("east".to_owned(), src_def), ("west".to_owned(), src_def)]);

    let alice = uuid(0xa1);
    let bob = uuid(0xb0);
    let party = "3cKSm7Pv2EM8Wl4z4XvMh1";
    let as_alice = Who::User(alice.clone());
    let system = Who::System;
    let now = "2026-04-01T10:00:00Z";

    let mut ids: BTreeMap<String, String> = BTreeMap::new();
    for (name, db) in [("east", &east), ("west", &west)] {
        let pf = db
            .create(
                &as_alice,
                "Folder",
                json!({ "name": format!("Walnut private {name}"), "owner": alice, "audience": "private", "createdAt": now }),
            )
            .await;
        let sf = db
            .create(
                &as_alice,
                "Folder",
                json!({ "name": format!("Walnut shared {name}"), "owner": alice, "createdAt": now }),
            )
            .await;
        let pd = db
            .create(
                &as_alice,
                "Document",
                json!({ "folderId": pf, "title": "Walnut plan", "text": format!("The {name} plan."), "createdAt": now, "createdBy": alice }),
            )
            .await;
        let sd = db
            .create(
                &as_alice,
                "Document",
                json!({ "folderId": sf, "title": "Memo", "text": format!("A walnut desk in the {name} hall."), "createdAt": now, "createdBy": alice }),
            )
            .await;
        let contract = db
            .create(
                &system,
                "Contract",
                json!({ "name": format!("Walnut supply {name}"), "summary": "Timber for the year." }),
            )
            .await;
        let unit = db
            .create(
                &system,
                "Unit",
                json!({ "name": "Walnut unit", "notes": format!("In {name}."), "contractId": contract }),
            )
            .await;
        let note = db
            .create(
                &system,
                "Note",
                json!({ "project": "p1", "title": "Walnut idea", "text": "Oil it twice." }),
            )
            .await;
        let pine = db
            .create(
                &system,
                "Note",
                json!({ "project": "p2", "title": "Pine idea", "text": "A walnut stain on pine." }),
            )
            .await;
        db.create(
            &system,
            "Role",
            json!({ "name": "contract-party", "permissions": [], "reaches": ["Unit:contract"] }),
        )
        .await;

        ids.insert(format!("{name}PrivateFolder"), pf);
        ids.insert(format!("{name}SharedFolder"), sf);
        ids.insert(format!("{name}PrivateDoc"), pd);
        ids.insert(format!("{name}SharedDoc"), sd);
        ids.insert(format!("{name}Contract"), contract);
        ids.insert(format!("{name}Unit"), unit);
        ids.insert(format!("{name}Note"), note);
        ids.insert(format!("{name}Pine"), pine);
    }

    async fn drain(
        name: &str,
        src_db: &Database,
        idx_db: &Database,
        src_def: &'static runtime::orm::Definition,
        idx_def: &'static runtime::orm::Definition,
    ) -> usize {
        let mut total = 0;
        let idx_client = idx_db.pool.get().await.unwrap();
        let copy = EnvironmentCopy {
            database: name,
            index: EnvironmentIndex::new(&idx_client, idx_def),
        };
        loop {
            let mut src_client = src_db.pool.get().await.unwrap();
            let rows = src_client
                .query(
                    "DELETE FROM search_indexing_queue WHERE id IN (SELECT id FROM search_indexing_queue WHERE state = 'ready' ORDER BY created_at LIMIT 100) RETURNING source_table, source_key",
                    &[],
                )
                .await
                .unwrap();
            if rows.is_empty() {
                return total;
            }
            for row in &rows {
                let msg = SearchIndexing {
                    source_table: row.get(0),
                    source_key: row.get(1),
                };
                index_environment_search(
                    &mut src_client,
                    src_def,
                    &copy,
                    &msg,
                    &SearchOptions::default(),
                )
                .await
                .unwrap();
            }
            total += rows.len();
        }
    }

    async fn listed(
        east: &Database,
        west: &Database,
        principal: &Principal,
        word: &str,
    ) -> Vec<String> {
        let mut out = Vec::new();
        for (name, db) in [("east", east), ("west", west)] {
            let conn = db.pool.get().await.unwrap();
            let repos = Repositories::new(&conn)
                .unwrap()
                .with_access(AccessCaller::of(Some(principal)));
            for (table, fields) in INDEXED {
                let page = repos
                    .untyped()
                    .table(table)
                    .unwrap()
                    .find_many(
                        None,
                        &FindOptions {
                            limit: Some(1000),
                            skip_count: true,
                            ..FindOptions::default()
                        },
                    )
                    .await
                    .unwrap();
                for row in page.rows {
                    if fields
                        .iter()
                        .any(|f| words_of(row.get(*f)).iter().any(|w| w == word))
                    {
                        out.push(format!("{name}:{table}:{}", row["id"].as_str().unwrap()));
                    }
                }
            }
        }
        out.sort();
        out
    }

    async fn found(
        search: &Database,
        idx_def: &'static runtime::orm::Definition,
        sources: &BTreeMap<String, &runtime::orm::Definition>,
        principal: Option<&Principal>,
        mut req: EnvironmentSearchRequest,
        opts: &EnvironmentSearchOptions,
    ) -> (EnvironmentSearchResult, Vec<String>) {
        if req.limit.is_none() {
            req.limit = Some(100);
        }
        let client = search.pool.get().await.unwrap();
        let idx = EnvironmentIndex::new(&client, idx_def);
        let res = search_environment(&idx, sources, principal, &req, opts)
            .await
            .unwrap();
        let keys = res
            .items
            .iter()
            .map(|h| format!("{}:{}:{}", h.database, h.table, h.key))
            .collect();
        (res, keys)
    }

    assert!(drain("east", &east, &search, src_def, idx_def).await > 0);
    assert!(drain("west", &west, &search, src_def, idx_def).await > 0);

    // Case 1: cross-DB ranking, principals, pagination, single-DB parity, filters, permissions, route & MCP tool.
    {
        case("one search ranks the rows of both databases, and two principals each get exactly their rows, with right totals");
        for subject in [&alice, &bob] {
            let p = user(subject);
            let (res, keys) = found(
                &search,
                idx_def,
                &sources,
                Some(&p),
                EnvironmentSearchRequest {
                    q: "walnut".to_owned(),
                    ..EnvironmentSearchRequest::default()
                },
                &EnvironmentSearchOptions::default(),
            )
            .await;
            let mut sorted_keys = keys.clone();
            sorted_keys.sort();
            assert_eq!(sorted_keys, listed(&east, &west, &p, "walnut").await);
            assert_eq!(res.total, keys.len() as u64);
            let dbs: BTreeSet<&str> = res.items.iter().map(|h| h.database.as_str()).collect();
            assert_eq!(dbs, BTreeSet::from(["east", "west"]));

            let mut paged = Vec::new();
            let mut offset = 0i64;
            loop {
                let (page, page_keys) = found(
                    &search,
                    idx_def,
                    &sources,
                    Some(&p),
                    EnvironmentSearchRequest {
                        q: "walnut".to_owned(),
                        limit: Some(3),
                        offset: Some(offset),
                        ..EnvironmentSearchRequest::default()
                    },
                    &EnvironmentSearchOptions::default(),
                )
                .await;
                assert_eq!(page.total, res.total);
                paged.extend(page_keys);
                if !page.more {
                    break;
                }
                offset += 3;
            }
            assert_eq!(paged, keys);
        }

        let (_, alice_keys) = found(
            &search,
            idx_def,
            &sources,
            Some(&user(&alice)),
            EnvironmentSearchRequest {
                q: "walnut".to_owned(),
                ..EnvironmentSearchRequest::default()
            },
            &EnvironmentSearchOptions::default(),
        )
        .await;
        let (_, bob_keys) = found(
            &search,
            idx_def,
            &sources,
            Some(&user(&bob)),
            EnvironmentSearchRequest {
                q: "walnut".to_owned(),
                ..EnvironmentSearchRequest::default()
            },
            &EnvironmentSearchOptions::default(),
        )
        .await;
        assert!(alice_keys.contains(&format!("east:Folder:{}", ids["eastPrivateFolder"])));
        assert!(!bob_keys.contains(&format!("west:Document:{}", ids["westPrivateDoc"])));
        assert_eq!(alice_keys.len() - bob_keys.len(), 4);

        // Single-DB parity with search_tables.
        for (name, db) in [("east", &east), ("west", &west)] {
            let conn = db.pool.get().await.unwrap();
            let repos = Repositories::new(&conn).unwrap();
            for q in [
                "walnut",
                "walnut OR pine",
                "idea -pine",
                "\"walnut desk\"",
                "wal*",
            ] {
                let own = search_tables(
                    repos.untyped(),
                    Some(&user(&bob)),
                    &SearchRequest {
                        q: q.to_owned(),
                        limit: Some(100),
                        ..SearchRequest::default()
                    },
                    &SearchOptions::default(),
                )
                .await
                .unwrap();
                let (env, _) = found(
                    &search,
                    idx_def,
                    &sources,
                    Some(&user(&bob)),
                    EnvironmentSearchRequest {
                        q: q.to_owned(),
                        databases: Some(vec![name.to_owned()]),
                        limit: Some(100),
                        ..EnvironmentSearchRequest::default()
                    },
                    &EnvironmentSearchOptions::default(),
                )
                .await;
                assert_eq!(env.total, own.total);
                let own_tuples: Vec<_> = own
                    .items
                    .iter()
                    .map(|h| (&h.table, &h.key, &h.title, &h.matched, &h.snippet))
                    .collect();
                let env_tuples: Vec<_> = env
                    .items
                    .iter()
                    .map(|h| (&h.table, &h.key, &h.title, &h.matched, &h.snippet))
                    .collect();
                assert_eq!(env_tuples, own_tuples);
            }
        }

        // Scope, tables, unknown database, permissions.
        let (_, mut scope_keys) = found(
            &search,
            idx_def,
            &sources,
            Some(&user(&bob)),
            EnvironmentSearchRequest {
                q: "idea".to_owned(),
                scope: Some(vec!["p1".to_owned()]),
                ..EnvironmentSearchRequest::default()
            },
            &EnvironmentSearchOptions::default(),
        )
        .await;
        scope_keys.sort();
        let mut want_scope = vec![
            format!("east:Note:{}", ids["eastNote"]),
            format!("west:Note:{}", ids["westNote"]),
        ];
        want_scope.sort();
        assert_eq!(scope_keys, want_scope);

        let (_, mut table_keys) = found(
            &search,
            idx_def,
            &sources,
            Some(&user(&bob)),
            EnvironmentSearchRequest {
                q: "walnut".to_owned(),
                tables: Some(vec!["Contract".to_owned()]),
                ..EnvironmentSearchRequest::default()
            },
            &EnvironmentSearchOptions::default(),
        )
        .await;
        table_keys.sort();
        let mut want_tables = vec![
            format!("east:Contract:{}", ids["eastContract"]),
            format!("west:Contract:{}", ids["westContract"]),
        ];
        want_tables.sort();
        assert_eq!(table_keys, want_tables);

        {
            let client = search.pool.get().await.unwrap();
            let idx = EnvironmentIndex::new(&client, idx_def);
            let err = search_environment(
                &idx,
                &sources,
                Some(&user(&bob)),
                &EnvironmentSearchRequest {
                    q: "walnut".to_owned(),
                    databases: Some(vec!["north".to_owned()]),
                    ..EnvironmentSearchRequest::default()
                },
                &EnvironmentSearchOptions::default(),
            )
            .await
            .unwrap_err();
            assert!(matches!(err, Error::Invalid(_)));
        }

        let (held, _) = found(
            &search,
            idx_def,
            &sources,
            Some(&user(&bob)),
            EnvironmentSearchRequest {
                q: "walnut".to_owned(),
                ..EnvironmentSearchRequest::default()
            },
            &EnvironmentSearchOptions {
                permissions: BTreeMap::from([(
                    "west".to_owned(),
                    BTreeMap::from([("Contract".to_owned(), "contracts.read".to_owned())]),
                )]),
                embeddings: None,
            },
        )
        .await;
        let db_tables: Vec<String> = held
            .items
            .iter()
            .map(|h| format!("{}:{}", h.database, h.table))
            .collect();
        assert!(!db_tables.contains(&"west:Contract".to_owned()));
        assert!(db_tables.contains(&"east:Contract".to_owned()));

        // HTTP route + MCP tool.
        let router = environment_search_routes(EnvironmentSearchRoutes::new(
            index_tables(search.pool.clone()),
            sources.clone(),
            Arc::new(StubAuth(user(&bob))),
        ));
        let resp = router
            .oneshot(
                Request::builder()
                    .uri("/api/search?q=walnut&databases=east&tables=Contract")
                    .header("authorization", "Bearer bob")
                    .body(Body::empty())
                    .unwrap(),
            )
            .await
            .unwrap();
        assert_eq!(resp.status(), 200);
        let body_bytes = resp.into_body().collect().await.unwrap().to_bytes();
        let body: Value = serde_json::from_slice(&body_bytes).unwrap();
        assert_eq!(body["data"]["total"], 1);
        assert_eq!(body["data"]["items"][0]["database"], "east");

        let client = search.pool.get().await.unwrap();
        let idx = EnvironmentIndex::new(&client, idx_def);
        let tool_args: Map<String, Value> = serde_json::from_value(json!({
            "q": "walnut",
            "databases": ["west"],
            "tables": ["Contract"]
        }))
        .unwrap();
        let tool_res = call_environment_search_tool(
            &idx,
            &sources,
            Some(&user(&bob)),
            &tool_args,
            &EnvironmentSearchOptions::default(),
        )
        .await
        .unwrap();
        assert_eq!(tool_res.total, 1);
        assert_eq!(tool_res.items[0].database, "west");
    }

    // Case 2: party grant in one database, narrowed agent reach, post-grant unit, revoke + drain.
    {
        case("a party's grant in one database reaches its rows there alone, and once revoked they stop showing after that database's worker drains");
        let issued = east
            .tx(&system, async |r| {
                issue_grant(
                    r.untyped(),
                    &IssueGrant {
                        holder: party.to_owned(),
                        holder_kind: PrincipalKind::Party,
                        role: "contract-party".to_owned(),
                        target_type: "Contract".to_owned(),
                        target_id: ids["eastContract"].clone(),
                        starts_at: None,
                        ends_at: None,
                        ends_when: None,
                    },
                )
                .await
            })
            .await
            .unwrap();
        let tables = Tables::new(east.pool.clone(), source_definition);
        let auth = GrantAuthenticator::new(tables).unwrap();
        let req = Request::builder()
            .header("authorization", format!("Bearer {}", issued.token))
            .body(())
            .unwrap();
        let (parts, _) = req.into_parts();
        let principal = auth.authenticate(&parts).await.unwrap().unwrap();
        assert_eq!(principal.kind, PrincipalKind::Party);

        let (before, _) = found(
            &search,
            idx_def,
            &sources,
            Some(&principal),
            EnvironmentSearchRequest {
                q: "walnut".to_owned(),
                ..EnvironmentSearchRequest::default()
            },
            &EnvironmentSearchOptions::default(),
        )
        .await;
        assert_eq!(before.total, 0);

        assert_eq!(drain("east", &east, &search, src_def, idx_def).await, 1);
        let (reached, mut reached_keys) = found(
            &search,
            idx_def,
            &sources,
            Some(&principal),
            EnvironmentSearchRequest {
                q: "walnut".to_owned(),
                ..EnvironmentSearchRequest::default()
            },
            &EnvironmentSearchOptions::default(),
        )
        .await;
        reached_keys.sort();
        let mut want = vec![
            format!("east:Contract:{}", ids["eastContract"]),
            format!("east:Unit:{}", ids["eastUnit"]),
        ];
        want.sort();
        assert_eq!(reached_keys, want);
        assert_eq!(
            reached_keys,
            listed(&east, &west, &principal, "walnut").await
        );
        assert_eq!(reached.total, 2);

        // Narrowed agent run reach.
        let narrowed = Principal::new(uuid(0xa9), Vec::<String>::new())
            .of_kind(PrincipalKind::Agent)
            .with_grants(vec![GrantReach {
                id: issued.grant["id"].as_str().unwrap().to_owned(),
                target_type: "Contract".to_owned(),
                target_id: ids["eastContract"].clone(),
                reaches: reaches_of(["Unit:contract"]),
            }]);
        let (_, narrowed_keys) = found(
            &search,
            idx_def,
            &sources,
            Some(&narrowed),
            EnvironmentSearchRequest {
                q: "walnut".to_owned(),
                ..EnvironmentSearchRequest::default()
            },
            &EnvironmentSearchOptions::default(),
        )
        .await;
        assert!(narrowed_keys.contains(&format!("east:Unit:{}", ids["eastUnit"])));

        // Post-grant unit.
        let unit2_id = east
            .create(
                &system,
                "Unit",
                json!({ "name": "Walnut annex", "contractId": ids["eastContract"] }),
            )
            .await;
        assert_eq!(drain("east", &east, &search, src_def, idx_def).await, 1);
        let (_, after_u2) = found(
            &search,
            idx_def,
            &sources,
            Some(&principal),
            EnvironmentSearchRequest {
                q: "walnut".to_owned(),
                ..EnvironmentSearchRequest::default()
            },
            &EnvironmentSearchOptions::default(),
        )
        .await;
        assert!(after_u2.contains(&format!("east:Unit:{unit2_id}")));

        // Revoke + drain.
        {
            let client = east.pool.get().await.unwrap();
            revoke_grant(
                &client,
                src_def,
                issued.grant["id"].as_str().unwrap(),
                SystemTime::now(),
            )
            .await
            .unwrap();
        }
        let (before_rev, _) = found(
            &search,
            idx_def,
            &sources,
            Some(&principal),
            EnvironmentSearchRequest {
                q: "walnut".to_owned(),
                ..EnvironmentSearchRequest::default()
            },
            &EnvironmentSearchOptions::default(),
        )
        .await;
        assert_eq!(before_rev.total, 3);
        assert_eq!(drain("east", &east, &search, src_def, idx_def).await, 1);
        let (after_rev, _) = found(
            &search,
            idx_def,
            &sources,
            Some(&principal),
            EnvironmentSearchRequest {
                q: "walnut".to_owned(),
                ..EnvironmentSearchRequest::default()
            },
            &EnvironmentSearchOptions::default(),
        )
        .await;
        assert_eq!(after_rev.total, 0);
        assert!(after_rev.items.is_empty());
    }

    // Case 3: hard delete, soft delete, audience change, version guard, reindex.
    {
        case("a delete, a soft delete and an audience change leave the index once the worker drains, and a late write never overwrites a newer one");
        west.delete("Unit", &ids["westUnit"]).await;
        let (_, before_del) = found(
            &search,
            idx_def,
            &sources,
            Some(&user(&bob)),
            EnvironmentSearchRequest {
                q: "walnut".to_owned(),
                ..EnvironmentSearchRequest::default()
            },
            &EnvironmentSearchOptions::default(),
        )
        .await;
        assert!(before_del.contains(&format!("west:Unit:{}", ids["westUnit"])));
        assert_eq!(drain("west", &west, &search, src_def, idx_def).await, 1);
        let (_, after_del) = found(
            &search,
            idx_def,
            &sources,
            Some(&user(&bob)),
            EnvironmentSearchRequest {
                q: "walnut".to_owned(),
                ..EnvironmentSearchRequest::default()
            },
            &EnvironmentSearchOptions::default(),
        )
        .await;
        assert!(!after_del.contains(&format!("west:Unit:{}", ids["westUnit"])));
        {
            let client = search.pool.get().await.unwrap();
            let row = client
                .query_one(
                    "SELECT title, audience::text, reach, text_hash FROM environment_search_index WHERE database = 'west' AND source_table = 'Unit' AND source_key = $1",
                    &[&hyphen(&ids["westUnit"])],
                )
                .await
                .unwrap();
            let title: String = row.get(0);
            let audience: String = row.get(1);
            let reach: Vec<String> = row.get(2);
            let hash: Option<String> = row.get(3);
            assert_eq!(title, "");
            assert_eq!(audience, "{}");
            assert!(reach.is_empty());
            assert!(hash.is_none());
        }

        // Soft delete.
        west.delete("Note", &ids["westNote"]).await;
        assert_eq!(drain("west", &west, &search, src_def, idx_def).await, 1);
        let (_, after_soft) = found(
            &search,
            idx_def,
            &sources,
            Some(&user(&bob)),
            EnvironmentSearchRequest {
                q: "idea".to_owned(),
                ..EnvironmentSearchRequest::default()
            },
            &EnvironmentSearchOptions::default(),
        )
        .await;
        assert!(!after_soft.contains(&format!("west:Note:{}", ids["westNote"])));

        // Audience change.
        east.update(
            &as_alice,
            "Folder",
            &ids["eastSharedFolder"],
            json!({ "audience": "private" }),
        )
        .await;
        drain("east", &east, &search, src_def, idx_def).await;
        let (_, mut bob_after) = found(
            &search,
            idx_def,
            &sources,
            Some(&user(&bob)),
            EnvironmentSearchRequest {
                q: "walnut".to_owned(),
                ..EnvironmentSearchRequest::default()
            },
            &EnvironmentSearchOptions::default(),
        )
        .await;
        assert!(!bob_after.contains(&format!("east:Folder:{}", ids["eastSharedFolder"])));
        assert!(!bob_after.contains(&format!("east:Document:{}", ids["eastSharedDoc"])));
        bob_after.sort();
        assert_eq!(bob_after, listed(&east, &west, &user(&bob), "walnut").await);

        // Version guard + reindex.
        {
            let client = search.pool.get().await.unwrap();
            client
                .execute(
                    "UPDATE environment_search_index SET version = version + 1000000 WHERE database = 'east' AND source_table = 'Note' AND source_key = $1",
                    &[&hyphen(&ids["eastNote"])],
                )
                .await
                .unwrap();
        }
        east.update(
            &system,
            "Note",
            &ids["eastNote"],
            json!({ "title": "Chestnut idea" }),
        )
        .await;
        assert_eq!(drain("east", &east, &search, src_def, idx_def).await, 1);
        let (guarded, _) = found(
            &search,
            idx_def,
            &sources,
            Some(&user(&bob)),
            EnvironmentSearchRequest {
                q: "chestnut".to_owned(),
                ..EnvironmentSearchRequest::default()
            },
            &EnvironmentSearchOptions::default(),
        )
        .await;
        assert_eq!(guarded.total, 0);

        {
            let client = search.pool.get().await.unwrap();
            client
                .execute(
                    "UPDATE environment_search_index SET version = 0 WHERE database = 'east'",
                    &[],
                )
                .await
                .unwrap();
        }
        {
            let mut east_client = east.pool.get().await.unwrap();
            let idx_client = search.pool.get().await.unwrap();
            let copy = EnvironmentCopy {
                database: "east",
                index: EnvironmentIndex::new(&idx_client, idx_def),
            };
            assert!(
                reindex_environment_search(&mut east_client, src_def, &copy, None, None)
                    .await
                    .unwrap()
                    > 0
            );
        }
        let (_, chestnut_keys) = found(
            &search,
            idx_def,
            &sources,
            Some(&user(&bob)),
            EnvironmentSearchRequest {
                q: "chestnut".to_owned(),
                ..EnvironmentSearchRequest::default()
            },
            &EnvironmentSearchOptions::default(),
        )
        .await;
        assert_eq!(
            chestnut_keys,
            vec![format!("east:Note:{}", ids["eastNote"])]
        );
        {
            let mut west_client = west.pool.get().await.unwrap();
            let idx_client = search.pool.get().await.unwrap();
            let copy = EnvironmentCopy {
                database: "west",
                index: EnvironmentIndex::new(&idx_client, idx_def),
            };
            reindex_environment_search(&mut west_client, src_def, &copy, None, None)
                .await
                .unwrap();
            let pruned = idx_client
                .query_opt(
                    "SELECT 1 FROM environment_search_index WHERE database = 'west' AND source_table = 'Unit' AND source_key = $1",
                    &[&hyphen(&ids["westUnit"])],
                )
                .await
                .unwrap();
            assert!(pruned.is_none());
        }
    }

    // Case 4: search_tables_parity.json corpus & searches.
    {
        case("the parity file's searches answer the same titles over the environment's index as over a database's (#740)");
        let file: Value =
            serde_json::from_str(include_str!("../search_tables_parity.json")).unwrap();
        let text = |row: &Value, key: &str| match row[key].as_str() {
            Some(s) => format!("'{}'", s.replace('\'', "''")),
            None => "NULL".to_owned(),
        };
        let client = search.pool.get().await.unwrap();
        for row in file["corpus"].as_array().unwrap() {
            let (embedding, model) = match row["embedding"].as_array() {
                Some(v) => (
                    format!(
                        "ARRAY[{}]::float8[]",
                        v.iter()
                            .map(Value::to_string)
                            .collect::<Vec<_>>()
                            .join(", ")
                    ),
                    "'parity-model'".to_owned(),
                ),
                None => ("NULL".to_owned(), "NULL".to_owned()),
            };
            client
                .batch_execute(&format!(
                    "INSERT INTO environment_search_index (database, source_table, source_key, title, body, comments, files, scope, embedding, embedding_model, version) VALUES ('east', {}, {}, {}, {}, {}, {}, 'search-parity', {embedding}, {model}, 0)",
                    text(row, "table"),
                    text(row, "key"),
                    text(row, "title"),
                    text(row, "body"),
                    text(row, "comments"),
                    text(row, "files"),
                ))
                .await
                .unwrap();
        }
        let idx = EnvironmentIndex::new(&client, idx_def);
        let reader = user(&alice);
        for s in file["searches"].as_array().unwrap() {
            let name = s["name"].as_str().unwrap();
            let req = EnvironmentSearchRequest {
                q: s["q"].as_str().unwrap().to_owned(),
                databases: Some(vec!["east".to_owned()]),
                tables: s["tables"]
                    .as_array()
                    .map(|t| t.iter().map(|v| v.as_str().unwrap().to_owned()).collect()),
                scope: Some(vec!["search-parity".to_owned()]),
                limit: s["limit"].as_i64(),
                offset: s["offset"].as_i64(),
                vector: s["vector"]
                    .as_array()
                    .map(|v| v.iter().map(|x| x.as_f64().unwrap()).collect()),
            };
            let opts = if req.vector.is_some() {
                EnvironmentSearchOptions {
                    embeddings: Some(SearchEmbeddings {
                        model: "parity-model".to_owned(),
                        embedder: Arc::new(Down),
                        max_chars: None,
                    }),
                    ..EnvironmentSearchOptions::default()
                }
            } else {
                EnvironmentSearchOptions::default()
            };
            let got = match search_environment(&idx, &sources, Some(&reader), &req, &opts).await {
                Ok(res) => json!({
                    "titles": res.items.iter().map(|h| h.title.clone()).collect::<Vec<_>>(),
                    "total": res.total,
                }),
                Err(Error::Invalid(_)) => Value::Null,
                Err(other) => panic!("{name}: {other:?}"),
            };
            assert_eq!(got, s["postgres"], "{name}");
        }
    }

    east.drop_schema().await;
    west.drop_schema().await;
    search.drop_schema().await;
}
