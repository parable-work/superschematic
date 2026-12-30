//! The tables of a compiled service that a published one points at (#1325):
//! what a publish recorded of them (the layout's `borrowed`), and where the
//! service that migrates them has taken them since.
//!
//! The published types' relations, references and audiences reach a
//! borrowed table's rows, each held to that type's own `@audience`. No
//! request is of a borrowed type, and nothing here writes one.
//!
//! The compiled service's deploy moves its tables with the runtime serving.
//! A request reads the model that service records beside its own, and when
//! it is not the one the publish was planned over, a borrowed type is served
//! without the columns that are gone, or are of another type: a filter on
//! one is of an unknown field. What the deploy adds is read from the next
//! publish on. A borrowed type whose rows can no longer be held to its
//! audience, because the audience's columns went or came, is served no more
//! until then: no row of it is there to point at. The runner refuses a
//! deploy that takes a column the database needs for what the published
//! service made, and a database migrated past that refusal serves nothing.
//!
//! A publish that points at a compiled type is planned with that service's
//! documents, which the host has and passes ([`Runtime::with_beside`]), and
//! with the model the database records of it. A publisher gives neither.

use std::collections::{BTreeMap, BTreeSet};
use std::sync::Arc;

use serde::Deserialize;
use serde_json::{json, Map, Value};
use superschematic_rules::{Code, Refusal};
use superschematic_rules_adapter::{Borrowed, Layout, Table};
use superschematic_rules_handler::audience;
use superschematic_rules_handler::document::{self, Field, Kind};
use superschematic_rules_handler::{Declarations, StoreWrite, Unit};

use crate::db::{placeholder, quote, Db};
use crate::record::{type_document, Record, Served, Types};
use crate::store::RuntimeStore;
use crate::values::{internal, Dialect};
use crate::Runtime;

/// The documents of the compiled service a host's published types may point
/// at.
#[derive(Clone, Debug)]
pub(crate) struct Compiled {
    pub service: String,
    documents: Vec<Value>,
}

impl Runtime {
    /// The host whose published types may point at a compiled service's
    /// (#1325): every schema document of the DB service a build deploys to
    /// the same database, as `format --to=json` writes them. A published
    /// document names one of its types as it names its own:
    /// `{"name": "page", "typeRef": {"name": "Page"}, "relation": {"type":
    /// "Page"}}`.
    ///
    /// They are what a plan and a publish ask the planner with, beside the
    /// model that service's deploy recorded in the namespace's database. A
    /// server that only serves needs none: the record holds what a request
    /// reads. A publish over a record that points at a compiled type is
    /// refused by a host that passes none.
    ///
    /// Documents of two services, of none and of a kind with no database
    /// are refused as `invalid_argument`.
    pub fn with_beside(mut self, documents: Vec<Value>) -> Result<Self, Refusal> {
        let refused = |text: String| Refusal::invalid_argument(format!("with_beside: {text}"));
        let mut service: Option<String> = None;
        for document in &documents {
            let text = |name: &str| document.get(name).and_then(Value::as_str);
            let name = text("name")
                .filter(|name| !name.is_empty())
                .ok_or_else(|| {
                    refused(
                        "a document names no service (name), as format --to=json writes it"
                            .to_owned(),
                    )
                })?;
            if text("kind").is_none_or(|kind| kind.is_empty() || kind == "General") {
                return Err(refused(format!(
                    "{name} is of no kind with a database: pass the documents of a DB service a build deploys"
                )));
            }
            match &service {
                Some(known) if known != name => {
                    return Err(refused(format!(
                        "the documents are of {known} and of {name}: types are published beside one compiled service"
                    )))
                }
                _ => service = Some(name.to_owned()),
            }
        }
        let service = service.ok_or_else(|| refused("no document is given".to_owned()))?;
        self.beside = Some(Arc::new(Compiled { service, documents }));
        Ok(self)
    }
}

/// The plan request's `beside`: the compiled service's documents and the
/// model the publish's database records of it, null for one its deploy has
/// not reached. `None` for a host that passed no documents, which publishes
/// over no record that borrows.
pub(crate) fn asked(
    compiled: Option<&Compiled>,
    recorded: Option<&Record>,
    store: Option<&mut RuntimeStore>,
) -> Result<Option<Value>, Refusal> {
    let borrowed = recorded.and_then(|recorded| {
        let borrowed = recorded.layout.borrowed.as_ref()?;
        Some((recorded.service.as_str(), borrowed))
    });
    let Some(compiled) = compiled else {
        return match borrowed {
            Some((service, borrowed)) => Err(unpassed(service, borrowed)),
            None => Ok(None),
        };
    };
    if let Some((service, borrowed)) = borrowed.filter(|(_, held)| held.service != compiled.service)
    {
        return Err(Refusal::invalid_argument(format!(
            "{service} points at types of {}, and the host's documents (Runtime::with_beside) are of {}: types are published beside one compiled service",
            borrowed.service, compiled.service
        )));
    }
    let model = match store {
        Some(store) => Runtime::recorded_model_on(store, &compiled.service)?,
        None => None,
    };
    let model: Value = match model {
        Some((model, _)) => serde_json::from_str(&model).map_err(|error| {
            internal(format!(
                "the model recorded of {} is no JSON: {error}",
                compiled.service
            ))
        })?,
        None => Value::Null,
    };
    Ok(Some(
        json!({"documents": compiled.documents, "model": model}),
    ))
}

/// Holds a planned layout that borrows to the host and to the database: the
/// host's compiled service, at the model the database records of it. A plan
/// made elsewhere ([`crate::Planned`]) was made over what its maker knew.
pub(crate) fn hold_layout(
    compiled: Option<&Compiled>,
    service: &str,
    layout: &Layout,
    store: Option<&mut RuntimeStore>,
) -> Result<(), Refusal> {
    let Some(borrowed) = &layout.borrowed else {
        return Ok(());
    };
    if compiled.is_none_or(|compiled| compiled.service != borrowed.service) {
        return Err(unpassed(service, borrowed));
    }
    let at = match store {
        Some(store) => Runtime::recorded_model_on(store, &borrowed.service)?,
        None => None,
    };
    let at = at.map(|(_, hash)| hash).unwrap_or_default();
    if at == borrowed.model {
        return Ok(());
    }
    Err(Refusal {
        class: "PlanBaselineError".to_owned(),
        ..Refusal::new(
            Code::Conflict,
            format!(
                "the plan was made beside {} at model {}, and the database records it at model {}: plan again",
                borrowed.service,
                crate::shown(&borrowed.model),
                crate::shown(&at)
            ),
        )
    })
}

/// The refusal of a publish of types that point at a compiled service's, on
/// a host that did not pass its documents.
fn unpassed(service: &str, borrowed: &Borrowed) -> Refusal {
    let members: BTreeSet<&str> = borrowed
        .tables
        .values()
        .flat_map(|table| table.by.iter().map(String::as_str))
        .collect();
    let members: Vec<&str> = members.into_iter().collect();
    Refusal::invalid_argument(format!(
        "{service} points at types of {} ({}), and the host passed none of its documents: open the runtime with them (Runtime::with_beside), or publish where they are",
        borrowed.service,
        members.join(", ")
    ))
}

/// The column that says whom a row is visible to, which a table has where
/// its type declares an audience.
const AUDIENCE_COLUMN: &str = "effective_audience";

/// What the database no longer holds as a publish recorded it: the columns
/// of each borrowed table that are gone, or of another type.
#[derive(Clone, Debug, Default, PartialEq)]
pub(crate) struct Moved {
    columns: BTreeMap<String, BTreeSet<String>>,
    /// The tables that hold a type's audience and did not.
    guarded: BTreeSet<String>,
}

impl Moved {
    fn holds(&self, table: &str, column: &str) -> bool {
        !self
            .columns
            .get(table)
            .is_some_and(|gone| gone.contains(column))
    }
}

/// Where the compiled service is, as a request's transaction read it.
#[derive(Clone, Debug, Default, PartialEq)]
pub(crate) struct At {
    /// The hash of the model it records; empty for none.
    model: String,
    /// Whether a plan of its is in progress.
    migrating: bool,
    moved: Moved,
}

/// What a record borrows, and where the compiled service was when its types
/// were read.
#[derive(Clone, Debug)]
pub(crate) struct Beside {
    borrowed: Borrowed,
    at: At,
}

/// A model as the runner records it (`internal/sqlmigrate.Model`), as far
/// as a borrowed table needs it.
#[derive(Deserialize)]
struct Recorded {
    #[serde(default)]
    tables: Vec<RecordedTable>,
}

#[derive(Deserialize)]
struct RecordedTable {
    name: String,
    #[serde(default)]
    columns: Vec<RecordedColumn>,
}

#[derive(Deserialize)]
struct RecordedColumn {
    name: String,
    #[serde(rename = "type")]
    sql_type: String,
}

/// What of the borrowed tables a database no longer holds, given each
/// column it does hold of one, and whether that is of the recorded type.
fn moved(
    borrowed: &Borrowed,
    mut held: impl FnMut(&str) -> Result<BTreeMap<String, bool>, Refusal>,
) -> Result<Moved, Refusal> {
    let mut moved = Moved::default();
    for (name, table) in &borrowed.tables {
        let holds = held(name)?;
        let stands = |column: &String| holds.get(column) == Some(&true);
        let gone: BTreeSet<String> = table
            .columns
            .keys()
            .filter(|column| !stands(column))
            .cloned()
            .collect();
        if let Some(column) = table.pinned.iter().find(|column| !stands(column)) {
            return Err(Refusal {
                class: "BorrowedTableError".to_owned(),
                ..Refusal::new(
                    Code::Conflict,
                    format!(
                        "{name}.{column} is not as it was when {} was published over it: {} was migrated past what the runner refuses; publish the types again",
                        table.by.join(", "),
                        borrowed.service
                    ),
                )
            });
        }
        let open = borrowed.types.get(&table.type_name).is_some_and(|table| {
            table
                .own
                .iter()
                .all(|column| column.column != AUDIENCE_COLUMN)
        });
        if open && holds.contains_key(AUDIENCE_COLUMN) {
            moved.guarded.insert(name.clone());
        }
        if !gone.is_empty() {
            moved.columns.insert(name.clone(), gone);
        }
    }
    Ok(moved)
}

/// What a recorded model holds of a table: each column, and whether it is
/// of the type a publish recorded.
fn of_model(model: &Recorded, borrowed: &Borrowed, table: &str) -> BTreeMap<String, bool> {
    let wanted = borrowed.tables.get(table).map(|table| &table.columns);
    model
        .tables
        .iter()
        .find(|held| held.name == table)
        .into_iter()
        .flat_map(|held| &held.columns)
        .map(|column| {
            let as_recorded = wanted
                .and_then(|wanted| wanted.get(&column.name))
                .is_none_or(|sql_type| *sql_type == column.sql_type);
            (column.name.clone(), as_recorded)
        })
        .collect()
}

impl<C: Db> RuntimeStore<C> {
    /// Where the compiled service a record borrows from is: its recorded
    /// model, and what of the borrowed tables is not as the record says.
    /// `known` is where it was when the types were read, which saves the
    /// read of the model that has not moved since.
    ///
    /// A plan in progress stops no request. Its steps move the tables before
    /// it records its model, so the tables themselves say what they hold.
    fn at(&mut self, borrowed: &Borrowed, known: Option<&At>) -> Result<At, Refusal> {
        let dialect = self.dialect();
        let state = |column: &str| {
            format!(
                "SELECT {column} FROM superschematic_schema_state WHERE service = {}",
                placeholder(dialect, 1)
            )
        };
        let service = [Value::from(borrowed.service.as_str())];
        let row = self
            .db
            .query(&state("model_hash, plan_hash"), &service)?
            .into_iter()
            .next()
            .unwrap_or_default();
        let text = |name: &str| row.get(name).and_then(Value::as_str).unwrap_or_default();
        let mut at = At {
            model: text("model_hash").to_owned(),
            migrating: !text("plan_hash").is_empty(),
            moved: Moved::default(),
        };
        if at.migrating || at.model.is_empty() {
            at.moved = moved(borrowed, |table| self.columns_held(borrowed, table))?;
        } else if at.model != borrowed.model {
            if let Some(known) = known.filter(|known| known.model == at.model && !known.migrating) {
                return Ok(known.clone());
            }
            let rows = self.db.query(&state("model"), &service)?;
            let model = rows
                .first()
                .and_then(|row| row.get("model"))
                .and_then(Value::as_str)
                .unwrap_or_default();
            let model: Recorded = serde_json::from_str(model).map_err(|error| {
                internal(format!(
                    "the model recorded of {} does not read: {error}",
                    borrowed.service
                ))
            })?;
            at.moved = moved(borrowed, |table| Ok(of_model(&model, borrowed, table)))?;
        }
        Ok(at)
    }

    /// What the database itself says it holds of a borrowed table: each
    /// column, and whether it is of the type a publish recorded.
    fn columns_held(
        &mut self,
        borrowed: &Borrowed,
        table: &str,
    ) -> Result<BTreeMap<String, bool>, Refusal> {
        let wanted = borrowed
            .tables
            .get(table)
            .map(|table| table.columns.clone())
            .unwrap_or_default();
        let rows = match self.dialect() {
            Dialect::Sqlite => self.db.query(
                "SELECT name, type FROM pragma_table_xinfo(?1)",
                &[Value::from(table)],
            )?,
            // A type the catalog does not find by the model's spelling
            // (a serial's) says nothing of the column's.
            Dialect::Postgres => self.db.query(
                "SELECT a.attname AS name, coalesce(a.atttypid = to_regtype($2::jsonb ->> a.attname), true) AS held FROM pg_attribute AS a WHERE a.attrelid = to_regclass($1::text) AND a.attnum > 0 AND NOT a.attisdropped",
                &[
                    Value::from(quote(table)),
                    Value::from_iter(wanted.iter().map(|(name, sql_type)| (name.clone(), Value::from(sql_type.as_str())))),
                ],
            )?,
        };
        Ok(rows
            .iter()
            .filter_map(|row| {
                let name = row.get("name").and_then(Value::as_str)?;
                let held = match row.get("held") {
                    Some(held) => held.as_bool() == Some(true),
                    None => row.get("type").and_then(Value::as_str).is_some_and(|held| {
                        wanted
                            .get(name)
                            .is_none_or(|sql_type| sql_type.eq_ignore_ascii_case(held))
                    }),
                };
                Some((name.to_owned(), held))
            })
            .collect())
    }

    /// What a record borrows and where its service is; `None` for a record
    /// that borrows nothing.
    pub(crate) fn beside(
        &mut self,
        borrowed: Option<&Borrowed>,
    ) -> Result<Option<Beside>, Refusal> {
        borrowed
            .map(|borrowed| {
                Ok(Beside {
                    at: self.at(borrowed, None)?,
                    borrowed: borrowed.clone(),
                })
            })
            .transpose()
    }

    /// Whether the types served are as the compiled service's tables stand,
    /// read again when it moved.
    pub(crate) fn beside_stands(&mut self) -> Result<bool, Refusal> {
        let types = self.types();
        let Some(beside) = &types.beside else {
            return Ok(true);
        };
        Ok(self.at(&beside.borrowed, Some(&beside.at))? == beside.at)
    }
}

/// A borrowed type without what the database no longer holds of it; `None`
/// for one whose rows cannot be read, or not be held to its audience. A
/// relation to a type not among `lent` is left out with its column.
fn lend(
    borrowed: &Borrowed,
    (type_name, table): (&str, &Table),
    lent: &BTreeSet<&str>,
    moved: &Moved,
    declarations: &Declarations,
) -> Result<Option<Served>, Refusal> {
    let holds = |column: &str| moved.holds(&table.table, column);
    if !holds(&table.key.column) || moved.guarded.contains(&table.table) {
        return Ok(None);
    }
    let mut table = table.clone();
    table.own.retain(|column| holds(&column.column));
    if table.live.as_ref().is_some_and(|live| !holds(&live.column)) {
        table.live = None;
    }
    if !holds(&table.version) {
        table.version = String::new();
    }
    let has = |member: &str| table.own.iter().any(|column| column.field == member);
    let mut document = type_document(&borrowed.documents, type_name).ok_or_else(|| {
        internal(format!(
            "the layout borrows {}'s {type_name}, and holds no document of it",
            borrowed.service
        ))
    })?;
    let type_def = document
        .get_mut("types")
        .and_then(|types| types.get_mut(type_name))
        .and_then(Value::as_object_mut);
    if let Some(type_def) = type_def {
        if let Some(Value::Array(fields)) = type_def.get_mut("fields") {
            fields.retain(|field| {
                let key = field.get("name").and_then(Value::as_str) == Some(&table.key.field);
                let reaches = field
                    .get("relation")
                    .and_then(|relation| relation.get("type"))
                    .and_then(Value::as_str)
                    .is_none_or(|target| lent.contains(target));
                key || (reaches && document::member_of(field).is_some_and(|member| has(&member)))
            });
        }
        if let Some(Value::Object(audience)) = type_def.get_mut("audience") {
            trim(audience, &has);
        }
    }
    let mut model = document::read_borrowed(&document, declarations)?;
    for field in &mut model.fields {
        keyed(field, borrowed);
    }
    if model.key.name != table.key.field {
        return Err(internal(format!(
            "{}'s {type_name} has the key {}, and its table the key {}",
            borrowed.service, model.key.name, table.key.field
        )));
    }
    let mut own = Vec::with_capacity(model.fields.len());
    for field in &model.fields {
        match table.own.iter().find(|column| column.field == field.name) {
            Some(column) => own.push((field.clone(), column.clone())),
            // Every field left of the document has a column, so this is one
            // of its audience's.
            None => return Ok(None),
        }
    }
    Ok(Some(Served {
        model,
        table,
        own,
        document,
        version: 0,
        borrowed: Some(borrowed.service.clone()),
    }))
}

/// Gives a relation's member the type of the key it holds, when its target
/// is a borrowed type.
pub(crate) fn keyed(field: &mut Field, borrowed: &Borrowed) {
    let target = field
        .relation
        .as_ref()
        .and_then(|relation| borrowed.types.get(&relation.target));
    if let Some(target) = target {
        field.type_name.clone_from(&target.key.type_name);
        field.kind = document::kind_of_ir(&target.key.type_name).unwrap_or(Kind::Uuid);
    }
}

/// An audience without the levels whose columns are gone, and with no level
/// at all, nor what needs one, when the column that says everyone's is.
fn trim(given: &mut Map<String, Value>, has: &impl Fn(&str) -> bool) {
    if !has(audience::EVERYONE) {
        for member in ["levels", "public", "links"] {
            given.shift_remove(member);
        }
        return;
    }
    if let Some(Value::Array(levels)) = given.get_mut("levels") {
        levels.retain(|level| {
            level.as_str().is_none_or(|level| {
                has(&audience::named_field(level)) && has(&audience::effective_field(level))
            })
        });
    }
}

/// Refuses a unit that writes a row of a borrowed type, which is the
/// compiled service's to write: no request asks for one, so a unit that
/// holds one is a defect.
pub(crate) fn hold_writes(types: &Types, unit: &Unit) -> Result<(), Refusal> {
    let written = unit.writes.iter().filter_map(StoreWrite::type_name);
    for type_name in written {
        let served = types.types.get(type_name);
        if let Some(service) = served.and_then(|served| served.borrowed.as_ref()) {
            return Err(internal(format!(
                "a write of {type_name}, whose rows are {service}'s to write"
            )));
        }
    }
    Ok(())
}

/// The types a record borrows, as the store reads them: each table of the
/// layout's `borrowed` that can be read as `beside` found it.
pub(crate) fn lent(
    beside: &Beside,
    declarations: &Declarations,
) -> Result<BTreeMap<String, Served>, Refusal> {
    let Beside { borrowed, at } = beside;
    let mut names: BTreeSet<&str> = borrowed.types.keys().map(String::as_str).collect();
    // A type that cannot be read takes the relations to it out of the
    // others, which may leave another with no audience to hold its rows to.
    loop {
        let mut types = BTreeMap::new();
        for (type_name, table) in &borrowed.types {
            if !names.contains(type_name.as_str()) {
                continue;
            }
            let read = lend(
                borrowed,
                (type_name, table),
                &names,
                &at.moved,
                declarations,
            )?;
            if let Some(served) = read {
                types.insert(type_name.clone(), served);
            }
        }
        if types.len() == names.len() {
            return Ok(types);
        }
        names.retain(|name| types.contains_key(*name));
    }
}
