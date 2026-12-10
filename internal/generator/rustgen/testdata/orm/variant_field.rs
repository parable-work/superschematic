//! The repositories of fixture-variant-field-db on SQLite and Postgres
//! (D149): StepRow decodes its variant column through StepRowWire + TryFrom
//! using StepResult::from_variant (so an overlapping review payload still
//! decodes as ReviewResult instead of VerifyResult), verify/review/note steps
//! round-trip through create_one, get_one, find_many, and update_one, and a
//! note with a result is refused by the column's CHECK constraint
//! (ck_step_result).

use db::orm::postgres::{deadpool_postgres, tokio_postgres};
use db::orm::sqlite::rusqlite;
use db::orm::*;
use db::*;

/// A call of a SQLite repository, which answers at once.
macro_rules! at_once {
    ($call:expr) => {
        $call
    };
}

/// A call of a Postgres repository, which is awaited.
macro_rules! awaited {
    ($call:expr) => {
        $call.await
    };
}

#[test]
fn step_row_wire_decodes_the_member_its_kind_names() {
    // By shape alone, {"verdict":"approved","passed":true} would match
    // VerifyResult first; StepRowWire must dispatch on kind = "review".
    let review: StepRow = serde_json::from_str(
        r#"{"id":"00000000-0000-4000-8000-000000000001","title":"read","kind":"review","result":{"verdict":"approved","passed":true}}"#,
    )
    .expect("decode overlapping review row");
    assert!(
        matches!(
            review.result,
            Some(StepResult::ReviewResult(ref r)) if r.verdict == Verdict::Approved
        ),
        "expected ReviewResult, got {:?}",
        review.result
    );

    // Wrong arm shape for kind = "verify" must fail deserialization.
    let err = serde_json::from_str::<StepRow>(
        r#"{"id":"00000000-0000-4000-8000-000000000002","title":"lint","kind":"verify","result":{"verdict":"approved"}}"#,
    )
    .unwrap_err();
    assert!(err.to_string().contains("passed"), "{err}");

    // Note with null or absent result decodes as None.
    let note_null: StepRow = serde_json::from_str(
        r#"{"id":"00000000-0000-4000-8000-000000000003","title":"aside","kind":"note","result":null}"#,
    )
    .expect("decode note row with null");
    assert!(note_null.result.is_none());

    let note_absent: StepRow = serde_json::from_str(
        r#"{"id":"00000000-0000-4000-8000-000000000004","title":"aside","kind":"note"}"#,
    )
    .expect("decode note row without result");
    assert!(note_absent.result.is_none());
}

/// The round-trip cases run against both SQLite and Postgres repositories.
macro_rules! cases {
    ($open:expr, $run:ident, $insert_overlap:expr) => {{
        let orm = $open;
        let steps = orm.step().unwrap();

        let verify = $run!(steps.create_one(&StepCreate {
            id: None,
            title: "lint".to_owned(),
            kind: StepKind::Verify,
            result: Some(StepResult::VerifyResult(VerifyResult {
                passed: true,
                checks: Some(vec![Check {
                    name: "fmt".to_owned(),
                    ok: true,
                }]),
            })),
        }))
        .expect("create verify step");

        let review = $run!(steps.create_one(&StepCreate {
            id: None,
            title: "read".to_owned(),
            kind: StepKind::Review,
            result: Some(StepResult::ReviewResult(ReviewResult {
                verdict: Verdict::Approved,
                notes: Some("fine".to_owned()),
            })),
        }))
        .expect("create review step");

        let note = $run!(steps.create_one(&StepCreate {
            id: None,
            title: "aside".to_owned(),
            kind: StepKind::Note,
            result: None,
        }))
        .expect("create note step");

        let check = |label: &str, row: &StepRow| match row.kind {
            StepKind::Verify => match &row.result {
                Some(StepResult::VerifyResult(r)) => {
                    assert!(r.passed, "{label}: expected passed = true");
                    assert_eq!(
                        r.checks.as_deref(),
                        Some([Check {
                            name: "fmt".to_owned(),
                            ok: true
                        }]
                        .as_slice()),
                        "{label}: checks mismatch"
                    );
                }
                other => panic!("{label}: expected VerifyResult, got {other:?}"),
            },
            StepKind::Review => match &row.result {
                Some(StepResult::ReviewResult(r)) => {
                    assert_eq!(r.verdict, Verdict::Approved, "{label}: verdict mismatch");
                }
                other => panic!("{label}: expected ReviewResult, got {other:?}"),
            },
            StepKind::Note => {
                assert!(row.result.is_none(), "{label}: expected None, got {:?}", row.result);
            }
        };

        for created in [&verify, &review, &note] {
            let fetched = $run!(steps.get_one(&created.id)).expect("get_one");
            assert_eq!(&fetched, created);
            check(&format!("get_one {}", created.title), &fetched);
        }

        let listed = $run!(steps.find_many(
            None,
            &FindOptions {
                order_by: vec![OrderBy::asc("title")],
                ..Default::default()
            },
        ))
        .expect("find_many");
        assert_eq!(listed.rows.len(), 3);
        for row in &listed.rows {
            check(&format!("find_many {}", row.title), row);
        }

        // Insert a review row whose JSON payload also carries "passed": true
        // (matching VerifyResult) directly in SQL, and verify get_one decodes
        // it as ReviewResult via StepRowWire.
        let overlap_id: IdentityUUID = "00000000-0000-4000-8000-000000000099"
            .parse()
            .expect("uuid");
        $insert_overlap;
        let overlap = $run!(steps.get_one(&overlap_id)).expect("get_one overlap");
        assert_eq!(overlap.kind, StepKind::Review);
        assert!(
            matches!(
                overlap.result,
                Some(StepResult::ReviewResult(ref r)) if r.verdict == Verdict::Approved
            ),
            "overlap row must decode as ReviewResult, got {:?}",
            overlap.result
        );

        // Update a verify step into a note with NULL result.
        let cleared = $run!(steps.update_one(
            &verify.id,
            &StepUpdate {
                kind: Some(StepKind::Note),
                result: Some(None),
                ..Default::default()
            },
            &WriteOptions::default(),
        ))
        .expect("update_one");
        assert_eq!(cleared.kind, StepKind::Note);
        assert!(cleared.result.is_none());

        // A note with a result is refused by ck_step_result.
        let refused = $run!(steps.create_one(&StepCreate {
            id: None,
            title: "stray".to_owned(),
            kind: StepKind::Note,
            result: Some(StepResult::VerifyResult(VerifyResult {
                passed: true,
                checks: None,
            })),
        }));
        match refused {
            Err(Error::Constraint(c)) if c.kind == ConstraintKind::Check => {}
            other => panic!("expected Check constraint refusal on ck_step_result, got {other:?}"),
        }
    }};
}

#[test]
fn variant_field_round_trips_on_sqlite() {
    let connection = rusqlite::Connection::open_in_memory().expect("open");
    connection
        .execute_batch(include_str!("../create.sql"))
        .expect("create tables");
    cases!(
        db::orm::sqlite::Repositories::new(&connection).unwrap(),
        at_once,
        connection
            .execute(
                "INSERT INTO step (id, title, kind, result) VALUES (?1, ?2, ?3, ?4)",
                rusqlite::params![
                    "00000000-0000-4000-8000-000000000099",
                    "overlap",
                    "review",
                    r#"{"verdict":"approved","passed":true}"#
                ],
            )
            .expect("insert overlap row on sqlite")
    );
}

#[tokio::test]
async fn variant_field_round_trips_on_postgres() {
    let Ok(dsn) = std::env::var("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") else {
        return;
    };
    let schema = format!("orm_variant_field_rust_{}", std::process::id());
    let mut config: tokio_postgres::Config = dsn.parse().expect("database URL");
    let (admin, connection) = config
        .connect(tokio_postgres::NoTls)
        .await
        .expect("connect");
    tokio::spawn(connection);
    admin
        .batch_execute(&format!("CREATE SCHEMA {schema}"))
        .await
        .expect("create schema");
    config.options(format!("-c search_path={schema},public"));
    let manager = deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
    let pool = deadpool_postgres::Pool::builder(manager)
        .max_size(2)
        .build()
        .expect("pool");
    let ran = on_postgres(&pool).await;
    drop(pool);
    admin
        .batch_execute(&format!("DROP SCHEMA {schema} CASCADE"))
        .await
        .expect("drop schema");
    ran.expect("variant field cases on Postgres");
    println!("the repositories ran on Postgres");
}

async fn on_postgres(pool: &deadpool_postgres::Pool) -> Result<(), Box<dyn std::error::Error>> {
    let client = pool.get().await?;
    client
        .batch_execute(include_str!("../postgres/create.sql"))
        .await?;
    cases!(
        db::orm::postgres::Repositories::new(&client).unwrap(),
        awaited,
        client
            .execute(
                "INSERT INTO step (id, title, kind, result) VALUES ($1::text::uuid, $2, $3, $4::text::jsonb)",
                &[
                    &"00000000-0000-4000-8000-000000000099",
                    &"overlap",
                    &"review",
                    &r#"{"verdict":"approved","passed":true}"#,
                ],
            )
            .await
            .expect("insert overlap row on postgres")
    );
    Ok(())
}
