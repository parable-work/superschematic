//! What a host with a formula evaluator does for Formulas (#1314), through
//! the adapter's public functions on a real database of each dialect: the
//! cases of the HTTP runtime's `src/rules-formulas.test.ts`. Line's
//! subtotal, total and halved give their sources, total after subtotal and
//! halved overridable, and its discount names its function. The evaluator
//! here is the test's own, which knows the sources by their text: the
//! sandbox is superschematic-formulas' to test. The Postgres cases are
//! skipped, saying so, without `SUPERSCHEMATIC_RULES_TEST_DATABASE_URL`.

#![cfg(any(feature = "sqlite", feature = "postgres"))]

mod common;

use std::sync::atomic::{AtomicI64, AtomicUsize, Ordering};

use serde_json::{json, Map, Value};
use superschematic_rules_adapter::{
    Caller, CreateOptions, Error, ExecuteOptions, FormulaError, FormulaRunner, Host, Layout,
};

const SUBTOTAL: &str = "({ quantity, unitPrice }) => quantity * unitPrice";
const TOTAL: &str = "({ subtotal, taxRate }) => subtotal * (1 + (taxRate ?? 0))";
const HALVED: &str = "({ quantity }) => quantity / 2, up to 100";

/// The sources above, computed natively, and how many calls there were.
/// `lost` fails each as a host does.
#[derive(Default)]
struct Runs {
    calls: AtomicUsize,
    lost: bool,
}

impl FormulaRunner for Runs {
    fn check(&self, _source: &str) -> Result<(), FormulaError> {
        Ok(())
    }

    fn evaluate(&self, source: &str, inputs: &Map<String, Value>) -> Result<Value, FormulaError> {
        self.calls.fetch_add(1, Ordering::SeqCst);
        if self.lost {
            return Err(FormulaError::Host("no engine".to_owned()));
        }
        let number = |name: &str| inputs.get(name).and_then(Value::as_f64);
        let quantity = number("quantity").unwrap_or_default();
        Ok(json!(match source {
            SUBTOTAL => quantity * number("unitPrice").unwrap_or_default(),
            TOTAL => {
                number("subtotal").unwrap_or_default() * (1.0 + number("taxRate").unwrap_or(0.0))
            }
            HALVED if quantity > 100.0 => {
                return Err(FormulaError::Failed {
                    class: "threw".to_owned(),
                    message: "too many".to_owned(),
                });
            }
            HALVED => quantity / 2.0,
            other => panic!("an unknown source: {other}"),
        }))
    }
}

fn layout() -> Layout {
    let number =
        |field: &str, column: &str| json!({"field": field, "column": column, "type": "number"});
    let owned = |name: &str, field: &str, column: &str, kind: &str| json!({"name": name, "field": field, "column": column, "type": kind});
    let fields: Vec<Value> = [
        "quantity",
        "unitPrice",
        "taxRate",
        "subtotal",
        "total",
        "halved",
        "discount",
    ]
    .iter()
    .map(|name| json!({"name": name, "type": "number"}))
    .collect();
    let config = json!({"permission": "lines.compute", "fields": {
        "total": {"from": ["subtotal", "taxRate"], "source": TOTAL},
        "subtotal": {"from": ["quantity", "unitPrice"], "source": SUBTOTAL},
        "halved": {"from": ["quantity"], "source": HALVED, "overridable": true},
        "discount": {"from": ["subtotal"], "function": "lines.discount"},
    }});
    let line = json!({"types": {"Line": {
        "type": "Line",
        "table": "line",
        "key": {"field": "id", "column": "id", "type": "string"},
        "version": "_version",
        "live": {"column": "deleted_at"},
        "own": [
            {"field": "label", "column": "label", "type": "string"},
            number("quantity", "quantity"), number("unitPrice", "unit_price"),
            number("taxRate", "tax_rate"), number("subtotal", "subtotal"),
            number("total", "total"), number("halved", "halved"), number("discount", "discount"),
        ],
        "uses": [{
            "id": "Formulas", "behavior": "Formulas", "member": "formulas",
            "fields": [
                owned("settled", "formulasSettled", "formulas_settled", "Generic.JSON"),
                owned("hasStale", "formulasHasStale", "formulas_has_stale", "boolean"),
                owned("hasError", "formulasHasError", "formulas_has_error", "boolean"),
            ],
            "operations": [
                {"name": "pending", "writes": false},
                {"name": "settle", "writes": true},
                {"name": "recompute", "writes": true},
            ],
        }],
        "spec": {"name": "Line", "fields": fields,
            "uses": [{"behavior": "Formulas", "config": config, "anchor": "type"}]},
    }}});
    Layout::from_json(&line.to_string()).expect("the layout reads")
}

fn ddl(postgres: bool) -> Vec<String> {
    let t = common::column_types(postgres);
    let mut statements = vec![format!(
        "CREATE TABLE line (id {}, label {}, quantity {n}, unit_price {n}, tax_rate {n}, subtotal {n}, total {n}, halved {n}, discount {n}, formulas_settled {}, formulas_has_stale {b}, formulas_has_error {b}, deleted_at {}, _version {})",
        t.key, t.text, t.json, t.timestamp, t.version, n = t.number, b = t.boolean
    )];
    if postgres {
        statements.extend(common::postgres_bump("line"));
    } else {
        statements.push(common::sqlite_bump("line"));
    }
    statements
}

enum Db {
    #[cfg(feature = "sqlite")]
    Sqlite(rusqlite::Connection),
    #[cfg(feature = "postgres")]
    Postgres(tokio_postgres::Client),
}

/// What a case runs on the row of an id.
enum Run {
    Create(Value),
    Update(Value),
    /// A soft delete, then a restore with a patch.
    Back(Value),
    Operation(&'static str, Value),
}

fn object(value: Value) -> Map<String, Value> {
    match value {
        Value::Object(map) => map,
        other => panic!("no object: {other}"),
    }
}

fn alice() -> Caller {
    Caller::new("alice", Vec::<String>::new())
}

fn computing() -> Caller {
    Caller::new("alice", ["lines.compute"])
}

impl Db {
    /// Runs one command on a row in a transaction of its own, then reads
    /// the row before the transaction ends: what the write's unit holds.
    /// The answer is an operation's result, null for a create and an
    /// update.
    async fn run(&mut self, host: &Host<'_>, id: &str, run: Run) -> Result<(Value, Value), Error> {
        macro_rules! both {
            ($module:ident, $tx:expr $(, $wait:tt)?) => {{
                let done = match run {
                    Run::Create(own) => {
                        let options = CreateOptions { id: Some(id.to_owned()), ..CreateOptions::default() };
                        superschematic_rules_adapter::$module::run_create(host, $tx, "Line", object(own), alice(), &options)$(.$wait)?
                            .map(|_| Value::Null)
                    }
                    Run::Update(patch) => {
                        superschematic_rules_adapter::$module::run_update(host, $tx, "Line", id, object(patch), alice(), &ExecuteOptions::default())$(.$wait)?
                            .map(|()| Value::Null)
                    }
                    Run::Back(patch) => {
                        let stamp = object(json!({"deleted_at": "2026-06-01T00:00:00.000Z"}));
                        let gone = ExecuteOptions { soft_delete: Some(stamp), ..ExecuteOptions::default() };
                        superschematic_rules_adapter::$module::run_delete(host, $tx, "Line", id, alice(), &gone)$(.$wait)??;
                        superschematic_rules_adapter::$module::run_restore(host, $tx, "Line", id, object(patch), alice(), &ExecuteOptions::default())$(.$wait)?
                            .map(|()| Value::Null)
                    }
                    Run::Operation(name, params) => {
                        superschematic_rules_adapter::$module::run_operation(host, $tx, "Line", id, "Formulas", name, params, computing())$(.$wait)?
                    }
                }?;
                let row = superschematic_rules_adapter::$module::read_row(host, $tx, "Line", id)$(.$wait)?
                    ?.expect("the row");
                (done, json!({"own": row.own, "formulas": row.owned.get("Formulas")}))
            }};
        }
        match self {
            #[cfg(feature = "sqlite")]
            Db::Sqlite(conn) => {
                let tx = conn.transaction().expect("a transaction");
                let ran = both!(sqlite, &tx);
                tx.commit().expect("the transaction commits");
                Ok(ran)
            }
            #[cfg(feature = "postgres")]
            Db::Postgres(client) => {
                let tx = client.transaction().await.expect("a transaction");
                let ran = both!(postgres, &tx, await);
                tx.commit().await.expect("the transaction commits");
                Ok(ran)
            }
        }
    }
}

/// A row's fields of the names, a number as a float.
fn values(row: &Value, names: &[&str]) -> Vec<Option<f64>> {
    names
        .iter()
        .map(|name| row["own"].get(*name).and_then(Value::as_f64))
        .collect()
}

fn flag(row: &Value, name: &str) -> bool {
    row["formulas"][name] == json!(true)
}

const COMPUTED: [&str; 4] = ["subtotal", "total", "halved", "discount"];

async fn a_command_settles_the_sources_it_leaves_stale(db: &mut Db) {
    let core = common::core();
    let layout = layout();
    let clock = AtomicI64::new(1_780_000_000_000);
    let runs = Runs::default();
    let bare = Host::new(&core, &layout).with_clock(|| clock.fetch_add(1000, Ordering::SeqCst));
    let settles = Host::new(&core, &layout)
        .with_clock(|| clock.fetch_add(1000, Ordering::SeqCst))
        .with_formulas(
            &runs,
            Caller::new("lines-api/Formulas", Vec::<String>::new()),
        );
    let calls = || runs.calls.swap(0, Ordering::SeqCst);

    // A create settles its sources in its transaction, for a writer who
    // holds no permission; the named function is left stale, alone.
    let own = json!({"label": "a", "quantity": 2, "unitPrice": 10, "taxRate": 0.5});
    let (_, row) = db.run(&settles, "l1", Run::Create(own)).await.unwrap();
    assert_eq!(
        values(&row, &COMPUTED),
        [Some(20.0), Some(30.0), Some(1.0), None]
    );
    assert!(flag(&row, "hasStale") && !flag(&row, "hasError"), "{row}");
    assert_eq!(calls(), 3);
    let (pending, _) = db
        .run(&bare, "l1", Run::Operation("pending", json!({})))
        .await
        .unwrap();
    let fields: Vec<&Value> = pending["items"]
        .as_array()
        .expect("the items")
        .iter()
        .map(|item| &item["field"])
        .collect();
    assert_eq!(fields, [&json!("discount")]);

    // An update that moves an input settles what reads it; one that moves
    // none calls no source.
    let patch = Run::Update(json!({"quantity": 3}));
    let (_, row) = db.run(&settles, "l1", patch).await.unwrap();
    assert_eq!(
        values(&row, &COMPUTED),
        [Some(30.0), Some(45.0), Some(1.5), None]
    );
    calls();
    let patch = Run::Update(json!({"label": "b"}));
    let (_, row) = db.run(&settles, "l1", patch).await.unwrap();
    assert_eq!((calls(), row["own"]["label"].as_str()), (0, Some("b")));

    // A caller's value of an overridable field stands until recompute gives
    // the field back, which the operation's own unit computes.
    let patch = Run::Update(json!({"halved": 9}));
    let (_, row) = db.run(&settles, "l1", patch).await.unwrap();
    assert_eq!(values(&row, &["halved"]), [Some(9.0)]);
    let given = Run::Operation("recompute", json!({"fields": ["halved"]}));
    let (_, row) = db.run(&settles, "l1", given).await.unwrap();
    assert_eq!(values(&row, &["halved"]), [Some(1.5)]);

    // A host with no evaluator leaves the row stale, and the next write on
    // one that has it settles the row, though the write moves no input.
    let own = json!({"label": "c", "quantity": 4, "unitPrice": 5});
    let (_, row) = db.run(&bare, "l2", Run::Create(own)).await.unwrap();
    assert_eq!(values(&row, &COMPUTED), [None; 4]);
    assert!(flag(&row, "hasStale"), "{row}");
    let patch = Run::Update(json!({"label": "d"}));
    let (_, row) = db.run(&settles, "l2", patch).await.unwrap();
    assert_eq!(
        values(&row, &COMPUTED),
        [Some(20.0), Some(20.0), Some(2.0), None]
    );

    // A restore settles as an update does (#1360): the fields whose input
    // its patch moves, and those of a row that was deleted stale.
    let (_, row) = db
        .run(&settles, "l2", Run::Back(json!({"quantity": 6})))
        .await
        .unwrap();
    assert_eq!(
        values(&row, &COMPUTED),
        [Some(30.0), Some(30.0), Some(3.0), None]
    );
    let own = json!({"label": "g", "quantity": 8, "unitPrice": 2});
    db.run(&bare, "l5", Run::Create(own)).await.unwrap();
    let (_, row) = db.run(&settles, "l5", Run::Back(json!({}))).await.unwrap();
    assert_eq!(
        values(&row, &COMPUTED),
        [Some(16.0), Some(16.0), Some(4.0), None]
    );
}

async fn a_failed_source_is_its_fields_error_and_a_lost_host_none(db: &mut Db) {
    let core = common::core();
    let layout = layout();
    let clock = AtomicI64::new(1_790_000_000_000);
    let runs = Runs::default();
    let settles = Host::new(&core, &layout)
        .with_clock(|| clock.fetch_add(1000, Ordering::SeqCst))
        .with_formulas(&runs, alice());

    // A source that fails settles its field with the error: the write and
    // the other fields stand, and the field has its value once its input is
    // back.
    let own = json!({"label": "e", "quantity": 200, "unitPrice": 1});
    let (_, row) = db.run(&settles, "l3", Run::Create(own)).await.unwrap();
    assert_eq!(
        values(&row, &COMPUTED),
        [Some(200.0), Some(200.0), None, None]
    );
    assert!(flag(&row, "hasError"), "{row}");
    let error = &row["formulas"]["settled"]["halved"]["error"];
    assert_eq!(
        (error["class"].as_str(), error["message"].as_str()),
        (Some("threw"), Some("too many"))
    );
    let patch = Run::Update(json!({"quantity": 50}));
    let (_, row) = db.run(&settles, "l3", patch).await.unwrap();
    assert_eq!(values(&row, &["halved"]), [Some(25.0)]);
    assert!(!flag(&row, "hasError"), "{row}");

    // A host whose evaluator cannot run says nothing of the source: the
    // write stands and the row stays stale, with no error.
    let lost = Runs {
        lost: true,
        ..Runs::default()
    };
    let faulty = Host::new(&core, &layout)
        .with_clock(|| clock.fetch_add(1000, Ordering::SeqCst))
        .with_formulas(&lost, alice());
    let own = json!({"label": "f", "quantity": 1, "unitPrice": 1});
    let (_, row) = db.run(&faulty, "l4", Run::Create(own)).await.unwrap();
    assert_eq!(values(&row, &COMPUTED), [None; 4]);
    assert!(flag(&row, "hasStale") && !flag(&row, "hasError"), "{row}");
}

#[cfg(feature = "sqlite")]
#[tokio::test]
async fn a_command_settles_on_sqlite() {
    let conn = rusqlite::Connection::open_in_memory().expect("SQLite opens");
    for statement in ddl(false) {
        conn.execute_batch(&statement).expect("the table is made");
    }
    let mut db = Db::Sqlite(conn);
    a_command_settles_the_sources_it_leaves_stale(&mut db).await;
    a_failed_source_is_its_fields_error_and_a_lost_host_none(&mut db).await;
}

#[cfg(feature = "postgres")]
#[tokio::test]
async fn a_command_settles_on_postgres() {
    let Some(url) = common::pg::dsn(
        "set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to settle formulas through the adapter on Postgres",
    ) else {
        return;
    };
    common::pg::on_schema(url, |schema| async move {
        let client = schema.client().await;
        for statement in ddl(true) {
            client
                .batch_execute(&statement)
                .await
                .expect("the table is made");
        }
        let mut db = Db::Postgres(client);
        a_command_settles_the_sources_it_leaves_stale(&mut db).await;
        a_failed_source_is_its_fields_error_and_a_lost_host_none(&mut db).await;
    })
    .await;
}
