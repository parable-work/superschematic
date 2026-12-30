//! Types published beside a build's tables (D117, #1325), as the Go
//! runner's `beside.go` checks them on a SQLite file.
//!
//! A runtime environment may publish a DB service into a compiled service's
//! database, its types with relations to the compiled ones. The published
//! tables then hold foreign keys and triggers on tables that another
//! service's plans change, and neither service's model says so. The
//! published service's record does: its layout's `borrowed` member names the
//! compiled service, the tables the layout reads and, of each, the columns
//! the database itself needs for what the publish made (its pinned
//! columns). So apply checks both ways, before any step: a plan of the
//! compiled service against the records of what is published beside it, and
//! a publish's plan against the model the compiled service is at.
//!
//! The two services share the file's one namespace of tables, views and
//! indexes, and a build knows nothing of what is published. So apply also
//! refuses a plan, on either side, whose model holds a name that the other
//! service's recorded model holds, whether the publish borrows or not: its
//! `CREATE` would fail with "already exists" and leave the plan part way.
//! Two services with no record of either are two builds', which may share a
//! table on purpose, and are not compared.
//!
//! `runtime/migrate/README.md`, "Beside a build's tables", is the contract.

use std::collections::{BTreeMap, BTreeSet};

use rusqlite::{params, Connection};

use crate::error::{refuse, Error};
use crate::json::{self, Value};
use crate::plan::{Members, Plan};
use crate::state::{self, PLAN_PHASE_EXPANDED};

/// Runtime mode's record table, one row per DB service, beside the state
/// tables.
const RECORD_TABLE: &str = "superschematic_runtime";

/// The table of a service's `@searchable` types, which comes from no type
/// that could take another name. Types published beside a compiled service's
/// documents have `published_search_index` instead.
const SEARCH_INDEX: &str = "search_index";

/// The SQL type of each column of each table a model holds.
type Tables = BTreeMap<String, BTreeMap<String, String>>;

/// The publish a plan is, as the layout of its record says.
#[derive(Debug, Clone)]
pub(crate) struct Publish {
    /// None for one that borrows nothing.
    borrows: Option<Borrowed>,
}

impl Publish {
    /// Reads the layout of a publish's record.
    pub(crate) fn read(layout: &[u8]) -> Result<Self, Error> {
        Ok(Publish {
            borrows: Borrowed::read(layout)?,
        })
    }
}

/// What a record's layout reads of a compiled service's tables: the part of
/// its `borrowed` member the runner checks.
#[derive(Debug, Clone)]
pub(crate) struct Borrowed {
    /// The compiled service.
    service: String,
    /// The tables with pinned columns. One the layout reads only through
    /// another borrowed type has none, and may change or go.
    tables: BTreeMap<String, Pinned>,
}

/// One table of the compiled service.
#[derive(Debug, Clone)]
struct Pinned {
    /// Every column, with the SQL type the model the publish was planned
    /// against spells.
    columns: BTreeMap<String, String>,
    /// The columns the published service's foreign keys and triggers name.
    pinned: BTreeSet<String>,
    /// The published members that point at the table, `Type.member`.
    by: Vec<String>,
}

impl Borrowed {
    /// Reads what a record's layout borrows; none when it borrows nothing.
    fn read(layout: &[u8]) -> Result<Option<Self>, Error> {
        const READING: &str = "read what a record borrows";
        let value =
            json::parse(layout).map_err(|err| Error::Document(format!("{READING}: {err}")))?;
        let Value::Object(layout) = &value else {
            return Err(Error::Document(format!(
                "{READING}: a layout is a JSON object"
            )));
        };
        let layout = Members::of(layout, READING);
        let Some(borrowed) = layout.object("borrowed")? else {
            return Ok(None);
        };
        let mut tables = BTreeMap::new();
        for (name, table) in borrowed.objects("tables")? {
            let pinned: BTreeSet<String> = table.strings("pinned")?.into_iter().collect();
            if pinned.is_empty() {
                continue;
            }
            let columns = match table.object("columns")? {
                None => BTreeMap::new(),
                Some(columns) => columns.all_strings()?,
            };
            tables.insert(
                name,
                Pinned {
                    columns,
                    pinned,
                    by: table.strings("by")?,
                },
            );
        }
        Ok(Some(Borrowed {
            service: borrowed.string("service")?,
            tables,
        }))
    }

    /// Adds to `found` what a model that holds `tables`, which the reasons
    /// call `holder`, no longer has of the pinned columns.
    fn against(&self, tables: &Tables, holder: &str, found: &mut Broken) {
        for (name, table) in &self.tables {
            let needed = needed(&table.by);
            let Some(columns) = tables.get(name) else {
                found.add(
                    &table.by,
                    format!("{holder} has no table {name}, which {needed}"),
                );
                continue;
            };
            for column in &table.pinned {
                match (columns.get(column), table.columns.get(column)) {
                    (None, _) => found.add(
                        &table.by,
                        format!("{holder} has no column {name}.{column}, which {needed}"),
                    ),
                    (Some(is), Some(want)) if !is.trim().eq_ignore_ascii_case(want.trim()) => {
                        found.add(
                            &table.by,
                            format!(
                                "{holder} has column {name}.{column} as {is}, which {needed} as {want}"
                            ),
                        );
                    }
                    _ => {}
                }
            }
        }
    }

    /// Adds to `found` each step that has not finished and that drops a
    /// pinned table the model it ends at still holds. SQLite changes most of
    /// a table by building it again under its name, and the published tables
    /// that reference it are no part of the plan: the drop deletes its rows
    /// first, which runs the `ON DELETE` actions of the published rows, and
    /// takes the published triggers on the table with it.
    fn dropped(
        &self,
        plan: &Plan,
        tables: &Tables,
        finished: &BTreeSet<usize>,
        published: &str,
        found: &mut Broken,
    ) {
        for (name, table) in &self.tables {
            if !tables.contains_key(name) {
                continue;
            }
            for step in &plan.steps {
                let drops = |statement: &String| {
                    dropped_table(statement).is_some_and(|drops| drops.eq_ignore_ascii_case(name))
                };
                if finished.contains(&step.index) || !step.statements.iter().any(drops) {
                    continue;
                }
                found.add(
                    &table.by,
                    format!(
                        "its step {} ({}) drops table {name}, which {}, to build it again, and the drop would run the ON DELETE actions of {published}'s rows and remove its triggers",
                        step.index,
                        step.subject,
                        needed(&table.by)
                    ),
                );
            }
        }
    }
}

/// What a model or a plan takes from a publish: each reason, and the
/// published members that need what it takes.
#[derive(Default)]
struct Broken {
    reasons: Vec<String>,
    members: BTreeSet<String>,
}

impl Broken {
    fn add(&mut self, by: &[String], reason: String) {
        self.reasons.push(reason);
        self.members.extend(by.iter().cloned());
    }
}

/// The end of a reason: which members need what is gone.
fn needed(by: &[String]) -> String {
    match by {
        [] => "the publish needs".to_string(),
        [one] => format!("{one} needs"),
        _ => format!("{} need", listed(by)),
    }
}

/// Joins names as a sentence does: a, b and c.
fn listed(names: &[String]) -> String {
    match names {
        [first @ .., last] if !first.is_empty() => format!("{} and {last}", first.join(", ")),
        _ => names.concat(),
    }
}

/// The table a statement drops, its name quoted, as a plan's copy of a table
/// writes it, or bare.
fn dropped_table(statement: &str) -> Option<String> {
    let rest = after_word(statement.trim_start(), "DROP")?;
    let rest = after_word(rest, "TABLE")?;
    let rest = after_word(rest, "IF")
        .and_then(|rest| after_word(rest, "EXISTS"))
        .unwrap_or(rest);
    let Some(quoted) = rest.strip_prefix('"') else {
        let name: String = rest
            .chars()
            .take_while(|c| c.is_ascii_alphanumeric() || *c == '_')
            .collect();
        return Some(name).filter(|name| !name.is_empty());
    };
    let mut name = String::new();
    let mut chars = quoted.chars().peekable();
    while let Some(c) = chars.next() {
        if c == '"' && chars.next_if_eq(&'"').is_none() {
            return Some(name);
        }
        name.push(c);
    }
    None
}

/// What follows `word`, in any case, and the space after it.
fn after_word<'t>(text: &'t str, word: &str) -> Option<&'t str> {
    let (head, rest) = text.split_at_checked(word.len())?;
    let trimmed = rest.trim_start();
    (head.eq_ignore_ascii_case(word) && trimmed.len() < rest.len()).then_some(trimmed)
}

/// The tables of a model's canonical JSON.
fn model_tables(canonical: &str) -> Result<Tables, Error> {
    const READING: &str = "read the model's tables";
    let value = json::parse(canonical.as_bytes())
        .map_err(|err| Error::Document(format!("{READING}: {err}")))?;
    let mut tables = Tables::new();
    let Value::Object(model) = &value else {
        return Ok(tables);
    };
    let model = Members::of(model, READING);
    for table in model.elements("tables")? {
        let mut columns = BTreeMap::new();
        for column in table.elements("columns")? {
            columns.insert(column.string("name")?, column.string("type")?);
        }
        tables.insert(table.string("name")?, columns);
    }
    Ok(tables)
}

/// A name of the namespace SQLite's tables, views and indexes share.
struct Taken {
    /// How a refusal calls what has it.
    is: String,
    index: bool,
}

/// The names a model takes in that namespace, each in lower case: SQLite
/// ignores the case of ASCII letters.
fn names_of(canonical: &str) -> Result<BTreeMap<String, Taken>, Error> {
    const READING: &str = "read the model's names";
    let value = json::parse(canonical.as_bytes())
        .map_err(|err| Error::Document(format!("{READING}: {err}")))?;
    let mut names = BTreeMap::new();
    let Value::Object(model) = &value else {
        return Ok(names);
    };
    let model = Members::of(model, READING);
    let mut take = |kind: &str, name: String| {
        names
            .entry(name.to_ascii_lowercase())
            .or_insert_with(|| Taken {
                is: format!("{kind} {name}"),
                index: kind == "index",
            });
    };
    let tables = model.elements("tables")?;
    for table in &tables {
        take("table", table.string("name")?);
        for partition in table.elements("partitions")? {
            take("table", partition.string("name")?);
        }
    }
    for view in model.elements("views")? {
        let (schema, name) = (view.string("schema")?, view.string("name")?);
        take(
            "view",
            if schema.is_empty() {
                name
            } else {
                format!("{schema}.{name}")
            },
        );
    }
    for table in &tables {
        // A unique constraint is an index of its name.
        for member in ["uniques", "indexes"] {
            for index in table.elements(member)? {
                take("index", index.string("name")?);
            }
        }
    }
    Ok(names)
}

/// Refuses a plan whose model holds a name that another service's recorded
/// model holds. `publish` says that the plan is the publish of the two, else
/// the other service is published.
fn check_names(plan: &Plan, other: &str, model: &str, publish: bool) -> Result<(), Error> {
    let theirs = names_of(model).map_err(|err| err.within(&format!("service {other}")))?;
    // A table that clashes takes its indexes with it, so an index is named
    // only when nothing else is.
    let (mut clashes, mut indexes) = (Vec::new(), Vec::new());
    let (mut rename, mut search) = (false, false);
    for (name, ours) in names_of(&plan.model().canonical)? {
        let Some(their) = theirs.get(&name) else {
            continue;
        };
        let clash = format!("its {} has the name of {other}'s {}", ours.is, their.is);
        if ours.index {
            indexes.push(clash);
            continue;
        }
        clashes.push(clash);
        if name == SEARCH_INDEX {
            search = true;
        } else {
            rename = true;
        }
    }
    if clashes.is_empty() {
        (clashes, rename) = (indexes, true);
    }
    if clashes.is_empty() {
        return Ok(());
    }
    let mut ways = Vec::new();
    if rename {
        ways.push("give one of the two types another name".to_string());
    }
    if search {
        let (published, compiled) = if publish {
            (plan.service.as_str(), other)
        } else {
            (other, plan.service.as_str())
        };
        ways.push(format!(
            "publish {published}'s types without @searchable, then again with {compiled}'s documents beside them, which gives their search index a table of its own"
        ));
    }
    let place = if publish {
        "whose tables are in this database"
    } else {
        "which is published in this database"
    };
    Err(refuse!(
        "plan {} of service {} cannot run beside service {other}, {place}: {}; {}",
        plan.hash,
        plan.service,
        clashes.join("; "),
        ways.join(", and ")
    ))
}

/// Checks a plan both ways, in the caller's transaction: as a compiled
/// service's, and, when `publish` says that it is one, as a publish's.
/// `finished` holds the plan's steps that have run.
pub(crate) fn check(
    conn: &Connection,
    plan: &Plan,
    publish: Option<&Publish>,
    finished: &BTreeSet<usize>,
) -> Result<(), Error> {
    if let Some(publish) = publish {
        if let Some(borrows) = &publish.borrows {
            check_compiled(conn, plan, borrows)?;
        }
        for (other, model) in state::recorded_models(conn, &plan.service)? {
            check_names(plan, &other, &model, true)?;
        }
    }
    check_published(conn, plan, finished, publish.is_none())
}

/// Refuses a plan of a compiled service that would break a service published
/// beside it: one that ends at a model without a pinned column, or with a
/// step left to run that drops a pinned table. It refuses one too whose
/// model holds a name of the published service's (`named`), unless the
/// plan's service has a record of its own: a publish's names are checked
/// against every service's, and a build that took over the database of a
/// runtime environment holds the names itself.
fn check_published(
    conn: &Connection,
    plan: &Plan,
    finished: &BTreeSet<usize>,
    named: bool,
) -> Result<(), Error> {
    let tables: i64 = conn
        .query_row(
            "SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?1",
            params![RECORD_TABLE],
            |row| row.get(0),
        )
        .map_err(Error::database(format!("look for {RECORD_TABLE}")))?;
    if tables == 0 {
        return Ok(());
    }
    let records = || -> rusqlite::Result<Vec<(String, String)>> {
        conn.prepare(&format!(
            "SELECT service, layout FROM {RECORD_TABLE} ORDER BY service"
        ))?
        .query_map([], |row| Ok((row.get(0)?, row.get(1)?)))?
        .collect()
    };
    let mut records = records().map_err(Error::database(format!(
        "read what is published beside service {}",
        plan.service
    )))?;
    let all = records.len();
    records.retain(|(published, _)| *published != plan.service);
    let named = named && records.len() == all;
    for (published, layout) in &records {
        let borrowed = Borrowed::read(layout.as_bytes())
            .map_err(|err| err.within(&format!("service {published}")))?;
        let Some(borrowed) = borrowed.filter(|borrowed| borrowed.service == plan.service) else {
            continue;
        };
        let tables = model_tables(&plan.model().canonical)?;
        let mut found = Broken::default();
        borrowed.against(&tables, "its model", &mut found);
        borrowed.dropped(plan, &tables, finished, published, &mut found);
        if found.reasons.is_empty() {
            continue;
        }
        let members: Vec<String> = found.members.into_iter().collect();
        let without = if members.is_empty() {
            "the relation".to_string()
        } else {
            listed(&members)
        };
        return Err(refuse!(
            "plan {} would break service {published}, which is published beside service {service}: {}; publish {published}'s types without {without}, then deploy {service}",
            plan.hash,
            found.reasons.join("; "),
            service = plan.service
        ));
    }
    if !named || records.is_empty() {
        return Ok(());
    }
    for (other, model) in state::recorded_models(conn, &plan.service)? {
        if records.iter().any(|(published, _)| *published == other) {
            check_names(plan, &other, &model, false)?;
        }
    }
    Ok(())
}

/// Refuses a publish's plan whose record borrows tables of a compiled
/// service when the file is not at a model of that service that holds them
/// as the publish was planned against: the service may have moved between
/// the two.
fn check_compiled(conn: &Connection, plan: &Plan, borrows: &Borrowed) -> Result<(), Error> {
    let service = &borrows.service;
    let st = state::read_state(conn, service)?;
    if !st.plan_hash.is_empty() {
        // Between a plan's phases the file holds the model recorded; while
        // either phase runs it holds none.
        let progress = if st.plan_phase != PLAN_PHASE_EXPANDED {
            Some(state::describe_phase(&st.plan_phase))
        } else if state::contract_started(conn, &st.plan_hash)? {
            Some("its contract has started")
        } else {
            None
        };
        if let Some(progress) = progress {
            return Err(refuse!(
                "service {} points at tables of service {service}, which has plan {} in progress ({progress}); publish once that plan has finished",
                plan.service,
                st.plan_hash
            ));
        }
    }
    if st.model.is_empty() {
        return Err(refuse!(
            "service {} points at tables of service {service}, and the database records no applied model of it; migrate service {service} first, or record the model the database holds with superschematic-migrate adopt",
            plan.service
        ));
    }
    let mut found = Broken::default();
    borrows.against(
        &model_tables(&st.model)?,
        &format!("its model {}", st.model_hash),
        &mut found,
    );
    if found.reasons.is_empty() {
        return Ok(());
    }
    Err(refuse!(
        "service {} points at tables of service {service}, which has changed since plan {} was made: {}; plan the publish again",
        plan.service,
        plan.hash,
        found.reasons.join("; ")
    ))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_statement_names_the_table_it_drops() {
        for (statement, want) in [
            (r#"DROP TABLE "page""#, Some("page")),
            (
                "\n drop\ttable  if exists \"a \"\"b\"\"\";",
                Some("a \"b\""),
            ),
            ("DROP TABLE page;", Some("page")),
            ("DROP TABLE iffy", Some("iffy")),
            (r#"DROP TABLE "page"#, None),
            ("DROP TABLE", None),
            ("DROPTABLE page", None),
            ("DROP TRIGGER page", None),
            (r#"INSERT INTO "page" VALUES ('DROP TABLE "x"')"#, None),
        ] {
            assert_eq!(dropped_table(statement).as_deref(), want, "{statement}");
        }
    }
}
