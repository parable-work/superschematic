//! The rows of fixture-payments-db's Order and Refund, whose Payments state
//! (D104) is an enum its narrowing writes in place, typed as TypeScript's
//! repositories type it: paymentsState is one of Payments' states, named
//! for the use's base and the field (OrderPaymentsState,
//! RefundPaymentsState), on the row and on its filter, on a SQLite file
//! and, with SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL set, on Postgres,
//! through `$run`.

use db::orm::postgres::{deadpool_postgres, tokio_postgres};
use db::orm::sqlite::rusqlite;
use db::orm::*;

const SHOPPER: &str = "5f0c3a52-8a5e-4c1b-9d1e-2f6f1b7c8d91";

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

/// The cases every dialect's repositories are held to, over `$orm`.
macro_rules! cases {
    ($orm:expr, $run:ident) => {{
        let orm = $orm.acting(Some(SHOPPER.to_owned())).with_caller(Caller {
            subject: SHOPPER.to_owned(),
            permissions: vec!["payments.record".to_owned()],
            stands_in: false,
            ..Default::default()
        });
        let orders = orm.order().unwrap();

        // A new order owes its total and has paid nothing.
        let created = $run!(orders.create_one(&OrderCreate {
            id: None,
            title: "tea".to_owned(),
            total_cents: 1200,
        }))
        .expect("create the order");
        let state: Option<OrderPaymentsState> = created.payments_state;
        assert_eq!(state, Some(OrderPaymentsState::Unpaid));

        // Opening a payment leaves it pending, on the row the repository
        // reads.
        $run!(orm.order_payments().unwrap().open_payment(
            &created.id,
            &OrderPaymentsOpenPaymentParams {
                idempotency_key: "attempt-1".to_owned(),
                provider: "acmepay".to_owned(),
                return_url: None,
            },
            &WriteOptions::default(),
        ))
        .expect("open a payment");

        // The filter of paymentsState takes its states.
        let pending = $run!(orders.find_many(
            Some(&OrderFilter {
                payments_state: Some(Text::eq(OrderPaymentsState::Pending)),
                ..Default::default()
            }),
            &FindOptions::default(),
        ))
        .expect("filter orders by their payments state");
        assert_eq!(pending.rows.len(), 1);
        assert_eq!(pending.rows[0].payments_state, Some(OrderPaymentsState::Pending));
        let paid = $run!(orders.find_many(
            Some(&OrderFilter {
                payments_state: Some(Text::eq(OrderPaymentsState::Paid)),
                ..Default::default()
            }),
            &FindOptions::default(),
        ))
        .expect("filter orders by another payments state");
        assert!(paid.rows.is_empty(), "{:?}", paid.rows);

        // A Refund's Payments has its own enum of the same states.
        let refunds = $run!(orm.refund().unwrap().find_many(
            Some(&RefundFilter {
                payments_state: Some(Text::eq(RefundPaymentsState::Refunded)),
                ..Default::default()
            }),
            &FindOptions::default(),
        ))
        .expect("filter refunds by their payments state");
        assert!(refunds.rows.is_empty(), "{:?}", refunds.rows);
    }};
}

#[test]
fn payments_state_is_typed_on_sqlite() {
    let mut connection = rusqlite::Connection::open_in_memory().expect("open");
    connection
        .execute_batch(include_str!("../create.sql"))
        .expect("create the tables");
    let transaction = connection
        .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
        .expect("begin");
    cases!(sqlite::Repositories::new(&transaction).unwrap(), at_once);
    transaction.commit().expect("commit");
}

#[tokio::test]
async fn payments_state_is_typed_on_postgres() {
    let Ok(dsn) = std::env::var("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") else {
        return;
    };
    let schema = format!("orm_payments_rules_rust_{}", std::process::id());
    let mut config: tokio_postgres::Config = dsn.parse().expect("the database's URL");
    let (admin, connection) = config
        .connect(tokio_postgres::NoTls)
        .await
        .expect("connect");
    tokio::spawn(connection);
    admin
        .batch_execute(&format!("CREATE SCHEMA {schema}"))
        .await
        .expect("create the schema");
    config.options(format!("-c search_path={schema},public"));
    let manager = deadpool_postgres::Manager::new(config, tokio_postgres::NoTls);
    let pool = deadpool_postgres::Pool::builder(manager)
        .max_size(2)
        .build()
        .expect("the pool");
    let ran = on_postgres(&pool).await;
    drop(pool);
    admin
        .batch_execute(&format!("DROP SCHEMA {schema} CASCADE"))
        .await
        .expect("drop the schema");
    ran.expect("the cases on Postgres");
    println!("the repositories ran on Postgres");
}

async fn on_postgres(pool: &deadpool_postgres::Pool) -> Result<(), Box<dyn std::error::Error>> {
    let mut client = pool.get().await?;
    client
        .batch_execute(include_str!("../postgres/create.sql"))
        .await?;
    let transaction = client.transaction().await?;
    cases!(postgres::Repositories::new(&transaction).unwrap(), awaited);
    transaction.commit().await?;
    Ok(())
}
