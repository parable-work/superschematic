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
//! A deploy may also change what a stored value means and leave its column
//! as it was. A type's audience resolves into lists the runtime reads by
//! what the type declared at the publish, and the published rows that
//! inherit hold copies of them, so both are read by what the database
//! resolves them to now, and closed where the two differ ([`Moved`]):
//!
//! - A type whose rows may no longer be public resolves everyone, signed in,
//!   to a list with no value, which was anybody's. Such a list admits
//!   members only.
//! - A type that takes no share link any more is opened by none, whatever
//!   ids its lists still hold.
//! - A type that comes to take either resolves everyone to the members'
//!   principal, which a member then reads by. Nobody else reads more: a row
//!   that is public since is there for a guest from the next publish on.
//! - A type that comes to list levels says who reads a row, and no more that
//!   they may change it: no request writes a row that inherits from it.
//! - A type that comes to keep its deleted rows has those there no more.
//!
//! An owner that moves to another field, and an audience inherited through
//! another relation, change what the database writes in the lists and not
//! what they say.
//!
//! A publish that points at a compiled type is planned with that service's
//! documents, which the host has and passes ([`Runtime::with_beside`]), and
//! with the model the database records of it. A publisher gives neither.
//! Documents of another deploy than the database's are refused, by the
//! planner where a column tells and by [`hold_layout`] where a meaning does.

use std::collections::{BTreeMap, BTreeSet};
use std::sync::Arc;

use serde::Deserialize;
use serde_json::{json, Map, Value};
use superschematic_rules::{Code, Refusal};
use superschematic_rules_adapter::{Borrowed, Layout, Live, Table};
use superschematic_rules_handler::audience::{self, Unwritten};
use superschematic_rules_handler::document::{self, Field, Kind};
use superschematic_rules_handler::{Declarations, StoreWrite, Unit, MAX_ATTEMPTS};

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
///
/// The documents must say what the database does, too. The planner holds
/// them to the columns the model records, and a host that still has the
/// documents of an earlier deploy may have every column right and the
/// meaning of one wrong. The record would then name the model the database
/// is at, so no request would look for what moved since, and a list with no
/// value would be anybody's again.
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
    let mut store = store;
    let at = match store.as_deref_mut() {
        Some(store) => Runtime::recorded_model_on(store, &borrowed.service)?,
        None => None,
    };
    let at = at.map(|(_, hash)| hash).unwrap_or_default();
    if at == borrowed.model {
        let otherwise = match store {
            Some(store) => store.moved_now(borrowed, true)?.otherwise(borrowed),
            None => Vec::new(),
        };
        if otherwise.is_empty() {
            return Ok(());
        }
        return Err(Refusal {
            class: "PlanBaselineError".to_owned(),
            ..Refusal::new(
                Code::Conflict,
                format!(
                    "the plan was made with documents of {} that say otherwise than this database does whom a row of {} lets in, or whether a deleted one is kept: these are not the documents of the deployed version; deploy them first, or pass the deployed ones",
                    borrowed.service,
                    otherwise.join(", ")
                ),
            )
        });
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

/// The column that says whose a row is, in a `@tenantScoped` table. A
/// caller of runtime mode names no tenant, so none of its rows are one's to
/// read: the planner lets no type point at such a table.
const TENANT_COLUMN: &str = "tenant_id";

/// The column that says when a row was deleted, in a table that keeps its
/// deleted rows.
const DELETED_COLUMN: &str = "deleted_at";

/// The column of the level everyone holds, which a table has where its
/// type's audience lists levels.
const EVERYONE_COLUMN: &str = "audience_everyone";

/// What the audience trigger of a table says where its type's rows may be
/// public, on both databases (`internal/generator/sqlgen`'s audience.go and
/// audience_sqlite.go): a list with no value is a public row's alone.
const PUBLIC_IS_NULL: &str = "WHEN 'public' THEN NULL";

/// What it says where a share link may open them: a row that inherits adds
/// its own lists to its parent's, and has them alone where it has none.
const LINKS_ADD: &str = " = 'inherit' THEN ";

/// What the database no longer holds as a publish recorded it, or no longer
/// means by it. Empty for one that is as it was.
#[derive(Clone, Debug, Default, PartialEq)]
pub(crate) struct Moved {
    /// The columns of each borrowed table that are gone, or of another type.
    columns: BTreeMap<String, BTreeSet<String>>,
    /// The tables whose rows are some callers' now and were everyone's:
    /// those that hold an audience, or a tenant, and did not.
    guarded: BTreeSet<String>,
    /// The tables whose audience resolves otherwise than their types
    /// declared, and whether a row may be public and be opened by a link
    /// now.
    resolves: BTreeMap<String, Outside>,
    /// The tables whose audience lists levels and listed none.
    levelled: BTreeSet<String>,
    /// The tables that keep their deleted rows and kept none.
    keeping: BTreeSet<String>,
}

/// Whom an audience lets in who is no member (#1360).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
struct Outside {
    public: bool,
    links: bool,
}

impl Outside {
    /// What a type of a borrowed document declares; `None` for one with no
    /// audience.
    fn declared(type_def: &Value) -> Option<Outside> {
        let audience = type_def.get("audience")?.as_object()?;
        Some(Outside {
            public: audience.get("public").and_then(Value::as_bool) == Some(true),
            links: audience
                .get("links")
                .and_then(Value::as_str)
                .is_some_and(|links| !links.is_empty()),
        })
    }

    /// What the triggers that resolve a table's audience do. SQLite has one
    /// for an insert and one for an update, which a deploy replaces in turn,
    /// so each must say it. A table with none resolves nothing, and nobody
    /// is let in by what it holds.
    fn resolved(triggers: &[&str]) -> Outside {
        let each = |says: &str| {
            !triggers.is_empty() && triggers.iter().all(|trigger| trigger.contains(says))
        };
        Outside {
            public: each(PUBLIC_IS_NULL),
            links: each(LINKS_ADD),
        }
    }
}

/// The definition of a borrowed type, as the compiled service's documents
/// give it.
fn defined<'a>(borrowed: &'a Borrowed, type_name: &str) -> Option<&'a Value> {
    borrowed
        .documents
        .iter()
        .find_map(|document| document.get("types")?.get(type_name))
}

impl Moved {
    /// The types whose rows mean something else in the database than their
    /// documents say, whatever columns they have.
    fn otherwise(&self, borrowed: &Borrowed) -> Vec<String> {
        let tables: BTreeSet<&String> = self
            .resolves
            .keys()
            .chain(&self.guarded)
            .chain(&self.levelled)
            .chain(&self.keeping)
            .collect();
        let of = |name: &String| Some(borrowed.tables.get(name)?.type_name.clone());
        tables.into_iter().filter_map(of).collect()
    }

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
        let came = |column: &str| holds.contains_key(column) && !table.columns.contains_key(column);
        if came(TENANT_COLUMN) {
            moved.guarded.insert(name.clone());
        }
        if !open && came(EVERYONE_COLUMN) {
            moved.levelled.insert(name.clone());
        }
        let kept = borrowed.types.get(&table.type_name);
        if kept.is_some_and(|table| table.live.is_none()) && came(DELETED_COLUMN) {
            moved.keeping.insert(name.clone());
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
        let state = format!(
            "SELECT model_hash, plan_hash FROM superschematic_schema_state WHERE service = {}",
            placeholder(dialect, 1)
        );
        let row = self
            .db
            .query(&state, &[Value::from(borrowed.service.as_str())])?
            .into_iter()
            .next()
            .unwrap_or_default();
        let text = |name: &str| row.get(name).and_then(Value::as_str).unwrap_or_default();
        let mut at = At {
            model: text("model_hash").to_owned(),
            migrating: !text("plan_hash").is_empty(),
            moved: Moved::default(),
        };
        let by_tables = at.migrating || at.model.is_empty();
        if !by_tables {
            if at.model == borrowed.model {
                return Ok(at);
            }
            if let Some(known) = known.filter(|known| known.model == at.model && !known.migrating) {
                return Ok(known.clone());
            }
        }
        at.moved = self.moved_now(borrowed, by_tables)?;
        Ok(at)
    }

    /// What the database does not hold of a borrowed layout, or means
    /// something else by, by the tables themselves or by the model recorded
    /// of them.
    fn moved_now(&mut self, borrowed: &Borrowed, by_tables: bool) -> Result<Moved, Refusal> {
        let mut now = if by_tables {
            moved(borrowed, |table| self.columns_held(borrowed, table))?
        } else {
            let state = format!(
                "SELECT model FROM superschematic_schema_state WHERE service = {}",
                placeholder(self.dialect(), 1)
            );
            let service = [Value::from(borrowed.service.as_str())];
            let rows = self.db.query(&state, &service)?;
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
            moved(borrowed, |table| Ok(of_model(&model, borrowed, table)))?
        };
        now.resolves = self.audiences_held(borrowed)?;
        Ok(now)
    }

    /// The borrowed tables whose audience the database resolves otherwise
    /// than their types declare, by the trigger each has now: no column
    /// says so, and a model names none of it before its plan is done.
    fn audiences_held(
        &mut self,
        borrowed: &Borrowed,
    ) -> Result<BTreeMap<String, Outside>, Refusal> {
        let mut resolves = BTreeMap::new();
        for (name, table) in &borrowed.tables {
            let declared = defined(borrowed, &table.type_name).and_then(Outside::declared);
            let Some(declared) = declared else {
                continue;
            };
            let trigger = format!("trg_{name}_audience");
            let rows = match self.dialect() {
                Dialect::Sqlite => self.db.query(
                    "SELECT sql AS source FROM sqlite_master WHERE type = 'trigger' AND tbl_name = ?1 AND name IN (?2 || '_insert', ?2 || '_update')",
                    &[Value::from(name.as_str()), Value::from(trigger)],
                )?,
                Dialect::Postgres => self.db.query(
                    "SELECT p.prosrc AS source FROM pg_trigger AS t JOIN pg_proc AS p ON p.oid = t.tgfoid WHERE t.tgrelid = to_regclass($1::text) AND t.tgname = $2::text AND t.tgenabled <> 'D'",
                    &[Value::from(quote(name)), Value::from(trigger)],
                )?,
            };
            let triggers: Vec<&str> = rows
                .iter()
                .filter_map(|row| row.get("source").and_then(Value::as_str))
                .collect();
            let now = Outside::resolved(&triggers);
            if now != declared {
                resolves.insert(name.clone(), now);
            }
        }
        Ok(resolves)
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

    /// Whether the compiled service's tables still hold and mean what the
    /// types served say, once a request has read them. A deploy on Postgres
    /// takes no lock the requests take, so one may commit a step between the
    /// request's reading of its types and that of its rows, and the rows
    /// would be read by what their lists meant before it.
    pub(crate) fn beside_holds(&mut self) -> Result<bool, Refusal> {
        let types = self.types();
        let Some(beside) = &types.beside else {
            return Ok(true);
        };
        let now = self.at(&beside.borrowed, Some(&beside.at))?;
        Ok(now.moved == beside.at.moved)
    }

    /// Runs a request that is not the handler's, again each time a deploy
    /// overtook it, as the handler's own run again
    /// ([`superschematic_rules_handler::Store::stands`]). `run` reads the
    /// types, answers by them, and answers `None` where they no longer hold.
    pub(crate) fn overtaking<T>(
        &mut self,
        mut run: impl FnMut(&mut Self) -> Result<Option<T>, Refusal>,
    ) -> Result<T, Refusal> {
        for _ in 0..MAX_ATTEMPTS {
            match run(self) {
                Ok(Some(done)) => return Ok(done),
                Ok(None) => {}
                Err(refusal) if self.beside_holds().unwrap_or(true) => return Err(refusal),
                Err(_) => {}
            }
        }
        Err(Refusal::new(
            Code::Busy,
            format!(
                "a deploy changed the tables the published types point at while the request read them; it ran {MAX_ATTEMPTS} times and nothing was written, so it may be tried again"
            ),
        ))
    }
}

/// What the lists of each borrowed type mean now, of those that mean
/// something else than the type declared: what changed of its own audience
/// and of each it inherits from, since a list with no value is handed down
/// as it is.
fn audiences(borrowed: &Borrowed, moved: &Moved) -> BTreeMap<String, audience::Moved> {
    let tables: BTreeMap<&str, &str> = borrowed
        .tables
        .iter()
        .map(|(name, table)| (table.type_name.as_str(), name.as_str()))
        .collect();
    let mut audiences = BTreeMap::new();
    for name in borrowed.types.keys() {
        let mut found: Option<audience::Moved> = None;
        let mut seen = BTreeSet::new();
        let mut next = Some(name.as_str());
        while let Some(type_name) = next.filter(|name| seen.insert(*name)) {
            let Some(type_def) = defined(borrowed, type_name) else {
                break;
            };
            next = parent_of(type_def);
            let (Some(declared), Some(table)) =
                (Outside::declared(type_def), tables.get(type_name))
            else {
                continue;
            };
            let now = moved.resolves.get(*table);
            let levelled = moved.levelled.contains(*table);
            if now.is_none() && !levelled {
                continue;
            }
            let now = now.copied().unwrap_or(declared);
            let of_table = audience::Moved {
                public: now.public,
                links: now.links,
                members: [declared, now].iter().any(|of| of.public || of.links),
                unwritten: if levelled {
                    Unwritten::Every
                } else {
                    Unwritten::None
                },
            };
            found = Some(match found {
                None => of_table,
                Some(own) => audience::Moved {
                    public: own.public && of_table.public,
                    links: own.links && of_table.links,
                    members: own.members || of_table.members,
                    unwritten: if own.unwritten == Unwritten::None {
                        of_table.unwritten
                    } else {
                        own.unwritten
                    },
                },
            });
        }
        if let Some(found) = found {
            audiences.insert(name.clone(), found);
        }
    }
    audiences
}

/// The type a type's rows inherit their audience from.
fn parent_of(type_def: &Value) -> Option<&str> {
    let from = type_def.get("audience")?.get("inheritFrom")?.as_str()?;
    type_def
        .get("fields")?
        .as_array()?
        .iter()
        .find(|field| field.get("name").and_then(Value::as_str) == Some(from))?
        .get("relation")?
        .get("type")?
        .as_str()
}

/// Reads the audiences of the published types that inherit from a borrowed
/// one as those now are, through the published types between them too: a
/// row that inherits holds the lists of its parent.
pub(crate) fn pass_down(beside: &Beside, types: &mut BTreeMap<String, Served>) {
    let mut moved = audiences(&beside.borrowed, &beside.at.moved);
    while !moved.is_empty() {
        let mut below = BTreeMap::new();
        for (name, served) in types.iter_mut() {
            let Some(audience) = &mut served.model.audience else {
                continue;
            };
            let from = audience
                .parent
                .as_ref()
                .and_then(|parent| moved.get(&parent.target));
            let Some(from) =
                from.filter(|_| served.borrowed.is_none() && audience.moved().is_none())
            else {
                continue;
            };
            let mut of_type = *from;
            if of_type.unwritten != Unwritten::None {
                of_type.unwritten = Unwritten::Inheriting;
            }
            audience.follow(of_type);
            below.insert(name.clone(), of_type);
        }
        moved = below;
    }
}

/// A borrowed type without what the database no longer holds of it; `None`
/// for one whose rows cannot be read, or not be held to its audience. A
/// relation to a type not among `lent` is left out with its column.
fn lend(
    borrowed: &Borrowed,
    (type_name, table): (&str, &Table),
    lent: &BTreeSet<&str>,
    moved: (&Moved, &BTreeMap<String, audience::Moved>),
    declarations: &Declarations,
) -> Result<Option<Served>, Refusal> {
    let (moved, audiences) = moved;
    let holds = |column: &str| moved.holds(&table.table, column);
    if !holds(&table.key.column) || moved.guarded.contains(&table.table) {
        return Ok(None);
    }
    let mut table = table.clone();
    table.own.retain(|column| holds(&column.column));
    if table.live.as_ref().is_some_and(|live| !holds(&live.column)) {
        table.live = None;
    }
    if moved.keeping.contains(&table.table) {
        table.live = Some(Live {
            column: DELETED_COLUMN.to_owned(),
        });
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
    if let (Some(audience), Some(now)) = (&mut model.audience, audiences.get(type_name)) {
        audience.follow(*now);
    }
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
    let audiences = audiences(borrowed, &at.moved);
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
                (&at.moved, &audiences),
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
