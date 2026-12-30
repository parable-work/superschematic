//! Types published beside a build's tables (D117, #1325): the vectors the
//! Go runner's tests read too (`runtime/migrate/testdata/beside`), on a
//! SQLite file, and what takes more than one run to show.

mod support;

use std::path::PathBuf;

use rusqlite::Connection;
use serde_json::{json, Map, Value};
use superschematic_migrate::{
    read_model, Error, Model, Phase, Plan, Runner, StepError, PLAN_PHASE_EXPANDED,
};
use support::{
    apply, catalog, count, exec, must_read, open, quiet, read, refused, seal, status, strings,
    vectors_dir, TempDir,
};

const RECORD: &str = "superschematic_runtime";

/// What a refusal says of the plan [`Database::drops_a_pin`] makes.
const PINNED: &str =
    "its model has no column page.effective_agents, which Record.page and Record.references need";

fn vectors() -> Value {
    let path = vectors_dir().join("../beside/sqlite.json");
    serde_json::from_slice(&read(&path)).expect("the vectors are JSON")
}

fn text(value: &Value) -> &str {
    value.as_str().expect("a string")
}

/// A model of `service` whose tables hold the columns `tables` names, each
/// with its SQL type.
fn model(service: &str, tables: &Value) -> Model {
    model_of(service, &json!({"tables": tables}))
}

/// A model of `service` with the `tables`, the `indexes` of each by name and
/// the `views` a vector names.
fn model_of(service: &str, holds: &Value) -> Model {
    let named = |names: &Value| -> Vec<Value> {
        let names = names.as_array().into_iter().flatten();
        names
            .map(|name| json!({"schema": "", "name": name}))
            .collect()
    };
    let tables: Vec<Value> = holds["tables"]
        .as_object()
        .expect("the tables")
        .iter()
        .map(|(name, columns)| {
            let columns: Vec<Value> = columns
                .as_object()
                .expect("the columns")
                .iter()
                .map(|(name, sql_type)| json!({"name": name, "type": sql_type}))
                .collect();
            json!({"name": name, "columns": columns, "indexes": named(&holds["indexes"][name])})
        })
        .collect();
    let doc = json!({"version": 1, "dialect": "sqlite", "service": service, "tables": tables, "views": named(&holds["views"])});
    read_model(doc.to_string().as_bytes()).expect("the model reads")
}

/// Seals a plan between two models; `between` is the one the file holds
/// between the plan's phases.
fn plan(from: &Model, to: &Model, between: Option<&Model>, steps: &Value) -> Plan {
    let value = |model: &Model| -> Value {
        serde_json::from_str(&model.canonical).expect("the model is JSON")
    };
    let steps: Vec<Value> = steps
        .as_array()
        .expect("the steps")
        .iter()
        .zip(1..)
        .map(|(step, index)| {
            let mut step: Map<String, Value> = step.as_object().expect("a step").clone();
            step.insert("index".into(), json!(index));
            step.insert("op".into(), json!("test"));
            step.insert("transactional".into(), json!(true));
            Value::Object(step)
        })
        .collect();
    let mut doc = json!({"version": 1, "dialect": "sqlite", "service": to.service, "from": from.hash, "toModel": value(to), "renames": [], "steps": steps});
    if let Some(between) = between {
        doc["expandedModel"] = value(between);
    }
    must_read(&seal(doc.to_string().as_bytes(), |_| {}, true))
}

/// A file that holds both services of the vectors.
struct Database {
    vectors: Value,
    path: PathBuf,
    compiled: Model,
    published: Model,
    _dir: TempDir,
}

impl Database {
    /// Builds the vectors' file, its two services adopted and, when
    /// `recorded`, the published one's record written.
    fn new(recorded: bool) -> Database {
        let vectors = vectors();
        let dir = TempDir::new();
        let path = dir.file("beside.db");
        let setup: Vec<&str> = vectors["setup"]
            .as_array()
            .expect("the setup")
            .iter()
            .map(text)
            .collect();
        exec(&path, &setup);
        let of = |service: &Value| model_of(text(&service["service"]), service);
        let database = Database {
            compiled: of(&vectors["compiled"]),
            published: of(&vectors["published"]),
            vectors,
            path,
            _dir: dir,
        };
        database.adopt(&database.compiled);
        database.adopt(&database.published);
        if recorded {
            database.write_record(&database.layout(&Value::Null));
        }
        database
    }

    fn adopt(&self, model: &Model) {
        quiet(&open(&self.path))
            .adopt(model)
            .expect("adopt the model");
    }

    /// The layout of the published service's record: `record` is a case's,
    /// "plain" for one of a publish that borrows nothing.
    fn layout(&self, record: &Value) -> String {
        if record == "plain" {
            return r#"{"types":{}}"#.to_owned();
        }
        self.vectors["published"]["layout"].to_string()
    }

    /// Writes the published service's record by hand.
    fn write_record(&self, layout: &str) {
        write_record(&open(&self.path), &self.published, layout).expect("write the record");
    }

    /// What the file holds: its schema, and how many rows of each table.
    fn holds(&self) -> Vec<String> {
        let mut lines = catalog(&self.path);
        for table in ["space", "page", "page_file", "record"] {
            lines.push(format!("{table} rows: {}", count(&self.path, table)));
        }
        lines
    }

    /// Fails the test unless the published row and triggers are there.
    fn stands(&self) {
        assert_eq!(count(&self.path, "record"), "1", "the published rows");
        for trigger in [
            "trg_page_published_audience_cascade",
            "trg_record_audience_insert",
        ] {
            assert!(
                catalog(&self.path)
                    .iter()
                    .any(|line| line.contains(trigger)),
                "the published trigger {trigger} is gone"
            );
        }
    }

    /// A plan of the compiled service that adds a column, then in its
    /// contract drops one the publish pins.
    fn drops_a_pin(&self) -> Plan {
        let mut between = self.vectors["compiled"]["tables"].clone();
        between["page"]["agents"] = json!("TEXT");
        let mut to = between.clone();
        to["page"]
            .as_object_mut()
            .expect("the columns")
            .remove("effective_agents");
        let service = &self.compiled.service;
        plan(
            &self.compiled,
            &model(service, &to),
            Some(&model(service, &between)),
            &json!([
                {"phase": "expand", "subject": "table/page/column/agents", "statements": [r#"ALTER TABLE "page" ADD COLUMN "agents" TEXT"#]},
                {"phase": "contract", "subject": "table/space/column/name", "statements": [r#"ALTER TABLE "space" DROP COLUMN "name""#]},
                {"phase": "contract", "subject": "table/page/column/effective_agents", "statements": [r#"ALTER TABLE "page" DROP COLUMN "effective_agents""#]},
            ]),
        )
    }

    /// A plan of the published service that adds a column to its table, in
    /// a step before one that does nothing.
    fn publish(&self) -> Plan {
        let mut to = self.vectors["published"].clone();
        to["tables"]["record"]["note"] = json!("TEXT");
        plan(
            &self.published,
            &model_of(&self.published.service, &to),
            None,
            &json!([
                {"phase": "expand", "subject": "table/record/column/note", "statements": [r#"ALTER TABLE "record" ADD COLUMN "note" TEXT"#]},
                {"phase": "expand", "subject": "none", "statements": []},
            ]),
        )
    }

    /// A runner of the publish, whose finish writes its record.
    fn publisher<'c>(&'c self, conn: &'c Connection) -> Runner<'c> {
        self.publisher_of(conn, &Value::Null)
    }

    fn publisher_of<'c>(&'c self, conn: &'c Connection, record: &Value) -> Runner<'c> {
        let layout = self.layout(record);
        quiet(conn)
            .layout(layout.as_bytes())
            .expect("the layout reads")
            .finish(move |conn| Ok(write_record(conn, &self.published, &layout)?))
    }

    /// Publishes the types without the relations: the record borrows
    /// nothing, and the table and the triggers that needed the page go.
    fn unpin(&self) {
        self.write_record(r#"{"types":{}}"#);
        exec(
            &self.path,
            &[
                "DROP TRIGGER trg_page_published_audience_cascade",
                "DROP TRIGGER trg_record_audience_insert",
                "DROP TABLE record",
            ],
        );
    }
}

fn write_record(conn: &Connection, model: &Model, layout: &str) -> rusqlite::Result<()> {
    conn.execute_batch(&format!(
        "CREATE TABLE IF NOT EXISTS {RECORD} (service TEXT PRIMARY KEY, model_hash TEXT NOT NULL, documents TEXT NOT NULL, layout TEXT NOT NULL, versions TEXT NOT NULL); DELETE FROM {RECORD}"
    ))?;
    conn.execute(
        &format!("INSERT INTO {RECORD} VALUES (?1, ?2, '[]', ?3, '{{}}')"),
        [&model.service, &model.hash, layout],
    )?;
    Ok(())
}

/// The failure of a step a refusal inside its transaction stopped.
fn refused_step(result: Result<superschematic_migrate::Applied, Error>) -> StepError {
    match result {
        Err(Error::Step(step)) => step,
        other => panic!("apply = {other:?}, want a failed step"),
    }
}

/// A plan of a compiled service with a service published beside it is
/// refused before any step, in the Go runner's words, when it takes a column
/// or a table that the published foreign keys and triggers need, when it
/// takes a name the published service has, or when it builds a table of the
/// first kind again, whatever step's statement does; every row, table and
/// trigger is still there and no plan is in progress. Any other plan runs.
#[test]
fn plans_of_a_compiled_service() {
    for case in vectors()["plans"].as_array().expect("the plans") {
        let name = text(&case["name"]);
        let d = Database::new(false);
        if case["record"] != "none" {
            d.write_record(&d.layout(&case["record"]));
        }
        let before = d.holds();
        let to = model_of(&d.compiled.service, case);
        let plan = plan(&d.compiled, &to, None, &case["steps"]);
        let conn = open(&d.path);
        let mut r = quiet(&conn);
        if case["refusal"].is_null() {
            assert!(apply(&mut r, &plan, Phase::All).finished, "{name}");
            d.stands();
            continue;
        }
        let want = text(&case["refusal"]).replace("{plan}", &plan.hash);
        assert_eq!(refused(&mut r, &plan, Phase::All, &[]), want, "{name}");
        assert_eq!(
            d.holds(),
            before,
            "{name}: the refused plan changed the file"
        );
        let st = status(&mut r, &plan.service);
        assert_eq!(
            (st.plan_hash, st.model_hash),
            (None, d.compiled.hash.clone())
        );
        assert_eq!(count(&d.path, "superschematic_migrations"), "0", "{name}");
    }
}

/// A publish's plan is refused before any step when the compiled service's
/// recorded model no longer holds what the publish was planned against, or
/// holds a name the publish takes, and otherwise runs and writes its record.
#[test]
fn a_publish_against_the_compiled_model() {
    for case in vectors()["publishes"].as_array().expect("the publishes") {
        let name = text(&case["name"]);
        let d = Database::new(false);
        let mut moved = String::new();
        if case["tables"].is_null() {
            exec(
                &d.path,
                &["DELETE FROM superschematic_schema_state WHERE service = 'pages-db'"],
            );
        } else {
            let model = model_of(&d.compiled.service, case);
            d.adopt(&model);
            moved = model.hash;
        }
        let before = d.holds();
        let plan = d.publish();
        let conn = open(&d.path);
        let mut r = d.publisher_of(&conn, &case["record"]);
        if case["refusal"].is_null() {
            assert!(apply(&mut r, &plan, Phase::All).finished, "{name}");
            assert_eq!(count(&d.path, RECORD), "1", "{name}");
            // Applied already, it is not held to a model that moves on.
            d.adopt(&model(&d.compiled.service, &json!({})));
            assert!(apply(&mut r, &plan, Phase::All).already_applied, "{name}");
            continue;
        }
        let want = text(&case["refusal"])
            .replace("{plan}", &plan.hash)
            .replace("{compiled}", &moved);
        assert_eq!(refused(&mut r, &plan, Phase::All, &[]), want, "{name}");
        assert_eq!(
            d.holds(),
            before,
            "{name}: the refused publish changed the file"
        );
        let st = status(&mut r, &plan.service);
        assert_eq!(
            (st.plan_hash, st.model_hash),
            (None, d.published.hash.clone())
        );
    }
}

/// A plan whose contract breaks a publish is refused at its expand. When the
/// publish comes between the phases, as it may, the contract is refused, in
/// this run and the next, until the types are published without the
/// relation; then it resumes.
#[test]
fn a_publish_between_the_phases() {
    let first = Database::new(true);
    refused(
        &mut quiet(&open(&first.path)),
        &first.drops_a_pin(),
        Phase::Expand,
        &[PINNED],
    );

    let d = Database::new(false);
    let plan = d.drops_a_pin();
    let conn = open(&d.path);
    let mut r = quiet(&conn);
    let expand = apply(&mut r, &plan, Phase::Expand);
    assert!(expand.expand_done && !expand.finished, "{expand:?}");
    apply(&mut d.publisher(&open(&d.path)), &d.publish(), Phase::All);
    let before = d.holds();
    for phase in [Phase::Contract, Phase::All] {
        refused(&mut r, &plan, phase, &[PINNED]);
    }
    assert_eq!(d.holds(), before);
    let st = status(&mut r, &plan.service);
    assert_eq!(st.plan_hash.as_deref(), Some(plan.hash.as_str()));
    assert_eq!(st.plan_phase.as_deref(), Some(PLAN_PHASE_EXPANDED));
    d.unpin();
    assert!(apply(&mut r, &plan, Phase::Contract).finished);
}

/// Runners take turns by the step, so each step's transaction makes the
/// check again: a record written after a plan's first step stops it before
/// the step that breaks the publish, which is refused itself while the
/// compiled service's plan is part way.
#[test]
fn each_step_checks_again() {
    let d = Database::new(false);
    let plan = d.drops_a_pin();
    let conn = open(&d.path);
    let mut r = quiet(&conn).after_step(|step| {
        if step.index == 1 {
            d.write_record(&d.layout(&Value::Null));
        }
        Ok(())
    });
    let step = refused_step(r.apply(&plan, Phase::All));
    assert_eq!(step.index, 2);
    assert!(step.to_string().contains(PINNED), "{step}");
    assert_eq!(strings(&d.path, "SELECT name FROM space"), ["Team"]);
    drop(r);
    d.unpin();
    assert!(apply(&mut quiet(&conn), &plan, Phase::All).finished);

    // While a phase runs, no publish does.
    for (stop, says) in [
        (1, "service records-db points at tables of service pages-db, which has plan {plan} in progress (its expand steps are not all done); publish once that plan has finished"),
        (3, "in progress (its contract has started)"),
    ] {
        let d = Database::new(false);
        let mut to = d.vectors["compiled"]["tables"].clone();
        to["space"] = json!({"id": "TEXT"});
        let to = model(&d.compiled.service, &to);
        let step = |phase: &str| json!({"phase": phase, "subject": "none", "statements": []});
        let plan = self::plan(
            &d.compiled,
            &to,
            Some(&d.compiled),
            &json!([step("expand"), step("expand"), step("contract"), step("contract")]),
        );
        let conn = open(&d.path);
        let stopped = quiet(&conn)
            .after_step(|step| if step.index == stop { Err("stopped".into()) } else { Ok(()) })
            .apply(&plan, Phase::All);
        assert!(matches!(stopped, Err(Error::Stopped(_))), "{stopped:?}");
        let publishing = open(&d.path);
        refused(
            &mut d.publisher(&publishing),
            &d.publish(),
            Phase::All,
            &[&says.replace("{plan}", &plan.hash)],
        );
        apply(&mut quiet(&conn), &plan, Phase::All);
        apply(&mut d.publisher(&publishing), &d.publish(), Phase::All);
    }

    // A compiled service that moves during a publish stops it before its
    // record.
    let d = Database::new(false);
    let conn = open(&d.path);
    let mut r = d.publisher(&conn).after_step(|step| {
        if step.index == 1 {
            d.adopt(&model(&d.compiled.service, &json!({})));
        }
        Ok(())
    });
    let step = refused_step(r.apply(&d.publish(), Phase::All));
    assert!(step.to_string().contains("has no table page"), "{step}");
    let records = format!("SELECT count(*) FROM sqlite_master WHERE name = '{RECORD}'");
    assert_eq!(strings(&d.path, &records), ["0"]);
}

/// A copy of a table that ran before anything was published is not held
/// against the plan that resumes.
#[test]
fn a_copy_that_has_run() {
    let d = Database::new(false);
    // The published trigger that reads page would stop its copy.
    exec(&d.path, &["DROP TRIGGER trg_record_audience_insert"]);
    let cases = d.vectors["plans"].as_array().expect("the plans");
    let case = cases
        .iter()
        .find(|case| case["name"] == "the table built again")
        .expect("the case");
    let steps = json!([case["steps"][1], case["steps"][0]]);
    let to = model(&d.compiled.service, &case["tables"]);
    let plan = plan(&d.compiled, &to, None, &steps);
    let conn = open(&d.path);
    let stopped = quiet(&conn)
        .after_step(|_| Err("stopped".into()))
        .apply(&plan, Phase::All);
    assert!(matches!(stopped, Err(Error::Stopped(_))), "{stopped:?}");
    d.write_record(&d.layout(&Value::Null));
    assert!(apply(&mut quiet(&conn), &plan, Phase::All).finished);
}

/// A name published while a build's plan runs stops it at its next step. A
/// build that took over a runtime environment's file has that environment's
/// record, which stays, and the tables it names are the build's own.
#[test]
fn a_name_published_meanwhile() {
    let d = Database::new(false);
    let cases = d.vectors["plans"].as_array().expect("the plans");
    let case = cases
        .iter()
        .find(|case| case["name"] == "a table of a published name")
        .expect("the case");
    let to = model_of(&d.compiled.service, case);
    let clashes = plan(&d.compiled, &to, None, &case["steps"]);
    let conn = open(&d.path);
    let mut r = quiet(&conn).after_step(|_| {
        d.write_record(&d.layout(&json!("plain")));
        Ok(())
    });
    let step = refused_step(r.apply(&clashes, Phase::All));
    assert_eq!(step.index, 2);
    let says = "its table record has the name of records-db's table record";
    assert!(step.to_string().contains(says), "{step}");

    let d = Database::new(true);
    let insert = format!("INSERT INTO {RECORD} VALUES ('pages-db', '', '[]', '{{}}', '{{}}')");
    exec(&d.path, &[&insert]);
    let nothing = json!([{"phase": "expand", "subject": "none", "statements": []}]);
    let own = plan(&d.compiled, &to, None, &nothing);
    assert!(apply(&mut quiet(&open(&d.path)), &own, Phase::All).finished);
}

/// A layout that borrows nothing checks nothing, and one that does not read
/// is an error before anything runs.
#[test]
fn a_layout_that_does_not_read() {
    let conn = Connection::open_in_memory().expect("a database");
    for layout in [r#"{"types":{}}"#, r#"{"borrowed":null}"#] {
        quiet(&conn).layout(layout.as_bytes()).expect("the layout");
    }
    for (layout, says) in [
        ("[]", "a layout is a JSON object"),
        ("{", "read what a record borrows"),
        (r#"{"borrowed":[]}"#, "borrowed is not an object"),
        (
            r#"{"borrowed":{"tables":{"page":{"pinned":"id"}}}}"#,
            "pinned is not an array",
        ),
    ] {
        match quiet(&conn).layout(layout.as_bytes()).err() {
            Some(err @ Error::Document(_)) => assert!(err.to_string().contains(says), "{err}"),
            other => panic!("{layout}: {other:?}"),
        }
    }
}
