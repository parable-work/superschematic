//! What a runtime database records beside the runner's state (D117): the
//! schema documents its last publish took it to, the layout document the
//! compiler wrote for them beside the plan, each type's version, and the
//! hash of the model the plan ended at. The handler serves the types from
//! it, read once per model: a request reads the model the database is at,
//! and the record again when that hash has moved.

use std::collections::BTreeMap;
use std::sync::Arc;

use serde_json::{Map, Value};
use superschematic_rules::formulas::FormulaRunner;
use superschematic_rules::{
    Action, Answer, Caller, Code, Command, Core, Outcome, ReadRequest, Refusal, Source, StaleUse,
};
use superschematic_rules_adapter::{Column, Layout, Table};
use superschematic_rules_handler::document::{self, Field, Model};
use superschematic_rules_handler::{
    not_published, Context, Declarations, Handler, HandlerStep, LiveCache, Reading, Request,
    Version,
};

use crate::beside::Beside;
use crate::features::Features;

/// The table a runtime database keeps its record in, one row per DB
/// service, beside the runner's `superschematic_schema_state` and
/// `superschematic_migrations`.
pub const RECORD_TABLE: &str = "superschematic_runtime";

/// A runtime database's record of its last publish.
#[derive(Clone, Debug)]
pub struct Record {
    /// The DB service the documents are of, which keys the runner's state.
    pub service: String,
    /// The hash of the model the publish's plan took the database to.
    pub model_hash: String,
    /// The schema documents published, each as `format --to=json` writes
    /// it.
    pub documents: Vec<Value>,
    /// The layout document the compiler wrote for them
    /// (`behaviorlayout.RuntimeOf`).
    pub layout: Layout,
    /// Each type's version: 1 at its first publish, one more at each
    /// publish that changes its document.
    pub versions: BTreeMap<String, i64>,
}

impl Record {
    /// The record as its document, which the runner that applies the
    /// publish's plan writes in the transaction that finishes it
    /// (`superschematic-migrate apply --record`, version 1).
    pub fn document(&self) -> Result<Vec<u8>, Refusal> {
        serde_json::to_vec(&serde_json::json!({
            "version": 1,
            "service": self.service,
            "modelHash": self.model_hash,
            "documents": self.documents,
            "layout": self.layout,
            "versions": self.versions,
        }))
        .map_err(|error| crate::values::internal(format!("the record is no JSON: {error}")))
    }

    /// Whether another record holds the same publish: its model, documents
    /// and versions.
    pub(crate) fn same(&self, other: &Record) -> bool {
        self.service == other.service
            && self.model_hash == other.model_hash
            && self.documents == other.documents
            && self.versions == other.versions
    }
}

/// One type as the store serves it: the handler's model of its document,
/// its table's layout, and the column of each own field the model holds.
#[derive(Clone, Debug)]
pub(crate) struct Served {
    pub model: Model,
    pub table: Table,
    /// Each own field of the model with its column, in the model's order.
    pub own: Vec<(Field, Column)>,
    pub version: i64,
    /// The compiled service the type is of, for one the published types
    /// point at ([`crate::beside`]).
    pub borrowed: Option<String>,
}

/// The types of a record, by name, as the store serves them, and their
/// models, which a list's filter compiles against.
#[derive(Clone, Debug, Default)]
pub(crate) struct Types {
    pub model_hash: String,
    /// The record's versions exactly as stored. A behavior-only publish
    /// moves them without changing the model. Compare without reparsing.
    pub versions_text: String,
    /// When the record was written, as its column holds it: what tells a
    /// server that a publish recorded another layout of the same types.
    pub published: String,
    pub types: BTreeMap<String, Served>,
    pub models: BTreeMap<String, Model>,
    /// The complete live read, including borrowed types and audience
    /// changes, and its resolution. Both follow the lifetime of this
    /// snapshot, replaced together whenever the store follows a publish.
    pub live: Arc<[Version]>,
    pub live_cache: Arc<LiveCache>,
    /// The features of the tables that are no behavior's.
    pub features: Features,
    /// What the record borrows of a compiled service, whose types are among
    /// `types`, and where that service was when they were read.
    pub beside: Option<Beside>,
}

impl Types {
    pub fn get(&self, type_name: &str) -> Result<&Served, Refusal> {
        self.types.get(type_name).ok_or_else(|| {
            Refusal::not_found(format!(
                "type {type_name} is no table of the published schemas"
            ))
        })
    }

    /// Refuses a request of a type of the compiled service's: none is
    /// served but, of a table a published type's references point at, the
    /// rows that do (`backlinks`).
    pub fn asked(&self, type_name: &str, backlinks: bool) -> Result<(), Refusal> {
        let service = self
            .types
            .get(type_name)
            .and_then(|served| served.borrowed.as_ref());
        let referenced = || {
            let references = self.features.references.as_ref();
            references.is_some_and(|references| references.targets.contains_key(type_name))
        };
        match service {
            Some(service) if !(backlinks && referenced()) => Err(not_published(type_name, service)),
            _ => Ok(()),
        }
    }
}

/// The document the handler reads for a type of the published documents:
/// the documents' scalars, enums and types merged, as one service's are,
/// and named after the type, so the handler's reader takes it as the
/// document's instance type.
pub fn type_document(documents: &[Value], type_name: &str) -> Option<Value> {
    let mut merged = Map::new();
    let mut found = false;
    for document in documents {
        let Some(object) = document.as_object() else {
            continue;
        };
        for (member, value) in object {
            match (member.as_str(), value) {
                ("scalars" | "enums" | "types", Value::Object(entries)) => {
                    let slot = merged
                        .entry(member.clone())
                        .or_insert_with(|| Value::Object(Map::new()));
                    if let Value::Object(slot) = slot {
                        for (name, entry) in entries {
                            slot.insert(name.clone(), entry.clone());
                        }
                    }
                    if member == "types" && entries.contains_key(type_name) {
                        found = true;
                    }
                }
                ("kind" | "description", _) => {
                    merged
                        .entry(member.clone())
                        .or_insert_with(|| value.clone());
                }
                _ => {}
            }
        }
    }
    if !found {
        return None;
    }
    merged.insert("name".into(), Value::String(type_name.to_owned()));
    Some(Value::Object(merged))
}

fn invalid(type_name: &str, text: impl std::fmt::Display) -> Refusal {
    Refusal {
        class: "RuntimeLayoutError".to_owned(),
        ..Refusal::new(Code::InvalidSchema, format!("type {type_name}: {text}"))
    }
}

/// What [`serve`] does with a Formulas field's source (#1314).
#[derive(Clone, Copy)]
pub(crate) enum Sources<'a> {
    /// The host has no evaluator, and serves no type that gives one.
    Refused,
    /// The record is a publish's, which checked its sources.
    Published,
    /// A publish asks the evaluator of each.
    Checked(&'a dyn FormulaRunner),
}

/// The types a record serves: each table of its layout read through the
/// handler's reader from its document, checked by the core's define check,
/// and each own field of the model matched to its column. A field the
/// layout has no column of, a key that is not the layout's, or a use the
/// layout does not lay out refuses the record: the handler could not serve
/// the type over the tables the plan wrote.
///
/// A type whose Formulas gives a source (#1314) is refused by a host with no
/// evaluator, and by one whose evaluator refuses the source, as `sources`
/// says.
///
/// Beside them are the types the record borrows of a compiled service
/// (#1325), as its database stands (`beside`).
pub(crate) fn serve(
    record: &Record,
    core: &superschematic_rules::Core,
    declarations: &Declarations,
    sources: Sources<'_>,
    beside: Option<Beside>,
) -> Result<Types, Refusal> {
    let mut types = match &beside {
        Some(beside) => crate::beside::lent(beside, declarations)?,
        None => BTreeMap::new(),
    };
    for (type_name, table) in &record.layout.types {
        let document = type_document(&record.documents, type_name).ok_or_else(|| {
            invalid(
                type_name,
                "the layout names a table no published document defines",
            )
        })?;
        define(document.clone(), core, declarations, sources)?;
        let mut model = document::read(&document, declarations)?;
        resolve(&mut model, &record.documents, declarations);
        if let Some(borrowed) = &record.layout.borrowed {
            for field in &mut model.fields {
                crate::beside::keyed(field, borrowed);
            }
        }
        if model.key.name != table.key.field {
            return Err(invalid(
                type_name,
                format!(
                    "its key is {}, and the table's is {}",
                    model.key.name, table.key.field
                ),
            ));
        }
        let mut own = Vec::with_capacity(model.fields.len());
        for field in &model.fields {
            let column = table
                .own
                .iter()
                .find(|column| column.field == field.name)
                .ok_or_else(|| {
                    invalid(
                        type_name,
                        format!(
                            "the field {} has no column of {} in the layout",
                            field.name, table.table
                        ),
                    )
                })?;
            own.push((field.clone(), column.clone()));
        }
        for used in &model.uses {
            if !table.uses.iter().any(|laid| laid.id == used.id()) {
                return Err(invalid(
                    type_name,
                    format!(
                        "its use {} ({}) is not in the layout of {}",
                        used.id(),
                        used.spec.behavior,
                        table.table
                    ),
                ));
            }
        }
        let served = types.insert(
            type_name.clone(),
            Served {
                model,
                table: table.clone(),
                own,
                version: record.versions.get(type_name).copied().unwrap_or(1),
                borrowed: None,
            },
        );
        if served.is_some() {
            return Err(invalid(
                type_name,
                "the layout names it both a published type and a borrowed one",
            ));
        }
    }
    if let Some(beside) = &beside {
        crate::beside::pass_down(beside, &mut types);
    }
    let models = types
        .iter()
        .map(|(name, served)| (name.clone(), served.model.clone()))
        .collect();
    let live = types
        .iter()
        .map(|(type_name, served)| Version {
            type_name: type_name.clone(),
            version: served.version,
            document: served.model.document.clone(),
            borrowed: served.borrowed.clone(),
            audience: served
                .model
                .audience
                .as_ref()
                .and_then(|audience| audience.moved()),
        })
        .collect();
    Ok(Types {
        live,
        live_cache: Arc::default(),
        model_hash: record.model_hash.clone(),
        versions_text: String::new(),
        published: String::new(),
        types,
        models,
        features: Features::of(&record.layout)?,
        beside,
    })
}

/// The core's define check of a type's uses and configs, and the handler's
/// reading of its document, with its Formulas' sources held to `sources`.
pub(crate) fn define(
    document: Value,
    core: &superschematic_rules::Core,
    declarations: &Declarations,
    sources: Sources<'_>,
) -> Result<(), Refusal> {
    // The tables the publish leaves hold their rows to an audience, so a
    // type may declare one.
    let publisher = Caller::new("runtime-publish", Vec::<String>::new());
    let handler = Handler::new(core, declarations).with_reading(Reading::Queries);
    let none_refused = BTreeMap::new();
    let handler = match sources {
        Sources::Refused => handler,
        Sources::Published => handler.with_formula_sources(&none_refused),
        Sources::Checked(formulas) => handler.with_formulas(formulas, &publisher),
    };
    let context = Context::new(publisher.clone(), 0, String::new(), 0);
    match handler.run(&Request::Define { document }, &context, &Default::default()) {
        HandlerStep::Done(done) => done.response.map(|_| ()),
        HandlerStep::Read(_) => Ok(()),
    }
}

/// Gives each relation's member its target's key type, as the handler's
/// live models have it: the member's column holds the target's key.
fn resolve(model: &mut Model, documents: &[Value], declarations: &Declarations) {
    for field in &mut model.fields {
        let Some(relation) = &field.relation else {
            continue;
        };
        let target = type_document(documents, &relation.target)
            .and_then(|document| document::read(&document, declarations).ok());
        if let Some(target) = target {
            field.type_name.clone_from(&target.key.type_name);
            field.kind = target.key.kind.clone();
        }
    }
}

/// What a type's version follows: its own definition and the scalars and
/// enums of the documents, which its fields may name, and not the other
/// tables'.
fn definition(documents: &[Value], type_name: &str) -> Option<Value> {
    let document = type_document(documents, type_name)?;
    Some(serde_json::json!([
        document.get("types").and_then(|types| types.get(type_name)),
        document.get("scalars"),
        document.get("enums"),
    ]))
}

/// Each type's version after a publish of `documents` with `layout`: a
/// type's version stays while its definition does, moves on by one when it
/// changes, and starts at 1; a type the layout no longer holds has none.
pub(crate) fn versions_after(
    previous: Option<&Record>,
    documents: &[Value],
    layout: &Layout,
) -> BTreeMap<String, i64> {
    let mut out = BTreeMap::new();
    for type_name in layout.types.keys() {
        let now = definition(documents, type_name);
        let version = match previous {
            Some(previous) => match previous.versions.get(type_name) {
                Some(version) if definition(&previous.documents, type_name) == now => *version,
                Some(version) => version + 1,
                None => 1,
            },
            None => 1,
        };
        out.insert(type_name.clone(), version);
    }
    out
}

/// The types a publish moves on: those whose version is not the recorded
/// one's, a new type among them, in name order.
pub(crate) fn changed(previous: Option<&Record>, versions: &BTreeMap<String, i64>) -> Vec<String> {
    versions
        .iter()
        .filter(|(type_name, version)| {
            previous.and_then(|previous| previous.versions.get(*type_name)) != Some(*version)
        })
        .map(|(type_name, _)| type_name.clone())
        .collect()
}

/// The class of a publish a behavior's config-change rule refuses.
const CONFIG_CHANGE_CLASS: &str = "PlanConfigChangeError";

/// What answers the publish check's reads: whether the type's recorded
/// table holds a row, which is all a config-change rule reads.
struct HeldRows<'a> {
    type_name: &'a str,
    table: &'a Table,
    has_rows: &'a mut dyn FnMut(&Table) -> Result<bool, Refusal>,
}

impl Source for HeldRows<'_> {
    fn answer(&mut self, request: &ReadRequest) -> Result<Answer, Refusal> {
        match request {
            ReadRequest::HasRows { type_name } if type_name == self.type_name => {
                Ok(Answer::HasRows((self.has_rows)(self.table)?))
            }
            other => Err(crate::values::internal(format!(
                "the publish check of {} asked for a read a publish does not answer: {other:?}",
                self.type_name
            ))),
        }
    }
}

/// The type of a publish's layout that holds a recorded type's rows once
/// its plan is applied (#1320), so a type the publish renames is asked
/// about as the type it was. Rows are a table's, so the table decides, as
/// the planner's renames do (`resolveRenames`, internal/sqlmigrate): the
/// table a rename the plan was given takes the recorded one to (`old=new`,
/// the database's names, as the plan records them); else the table of the
/// same name, whatever its type is now called (a type renamed over a table
/// name it keeps); else the type of the same name in a table that is no
/// other's, which the plan renames itself (`@table` given, changed or taken
/// away). `None` for a recorded type the publish drops: a table the
/// documents lose and gain under another name with no rename said is a
/// drop and a create, and the new table holds no row of the old.
fn successor(
    previous: &Layout,
    type_name: &str,
    layout: &Layout,
    renames: &[String],
) -> Option<String> {
    // A rename of a column names its table on both sides
    // (`table.old=table.new`); a table's has no dot.
    let renames = || {
        renames
            .iter()
            .filter_map(|rename| rename.split_once('='))
            .filter(|(_, new)| !new.contains('.'))
    };
    let table = previous.types.get(type_name)?.table.as_str();
    let holds = |name: &str| {
        layout
            .types
            .iter()
            .find(|(_, now)| now.table == name)
            .map(|(type_name, _)| type_name.clone())
    };
    if let Some((_, new)) = renames().find(|(old, _)| *old == table) {
        return holds(new);
    }
    holds(table).or_else(|| {
        let now = layout.types.get(type_name)?.table.as_str();
        let of_another = previous.types.values().any(|held| held.table == now)
            || renames().any(|(_, new)| new == now);
        (!of_another).then(|| type_name.to_owned())
    })
}

/// What a behavior says a publish makes stale on a recorded table's rows:
/// the type as the publish names it, the table that holds its rows until
/// the plan is applied, and the use with its fields.
#[derive(Clone, Debug, PartialEq)]
pub(crate) struct StaleRows {
    pub type_name: String,
    pub table: String,
    pub used: StaleUse,
}

/// What the behaviors say of a publish of `documents` over a record
/// (#1320), for each recorded type the publish keeps whose definition
/// differs, in the recorded names' order. A type the publish renames is
/// matched to its recorded type ([`successor`], by `layout`, the publish's
/// own, and the `renames` its plan was given), so a rename with a config
/// edit is asked as the same edit with no rename is. First the core's
/// publish check (`Action::Publish` from the recorded type), which asks
/// each use's `config_change` rule about a config that changed, and about
/// a use added to or removed from a table with rows; `has_rows` answers
/// whether a recorded table holds one. Then what each use's change makes
/// stale on the rows the table holds (`Core::config_stale`), by the type's
/// name in the documents.
///
/// The rules' refusals are gathered into one (`incompatible_change`, class
/// `PlanConfigChangeError`): each change with its path
/// (`Type.behaviors.<use>`) and the core's message, which names the type,
/// the use and the rule's reason. Any other refusal of the check, the
/// define check's of the new type say, is returned as it is.
pub(crate) fn config_changes(
    previous: &Record,
    documents: &[Value],
    layout: &Layout,
    renames: &[String],
    core: &Core,
    declarations: &Declarations,
    has_rows: &mut dyn FnMut(&Table) -> Result<bool, Refusal>,
) -> Result<Vec<StaleRows>, Refusal> {
    let entry = |document: &Value, type_name: &str| {
        document
            .get("types")
            .and_then(|types| types.get(type_name))
            .cloned()
    };
    let mut refused: Vec<Value> = Vec::new();
    let mut stale = Vec::new();
    for (recorded_name, table) in &previous.layout.types {
        let Some(type_name) = successor(&previous.layout, recorded_name, layout, renames) else {
            continue;
        };
        let type_name = &type_name;
        let (Some(before), Some(after)) = (
            type_document(&previous.documents, recorded_name),
            type_document(documents, type_name),
        ) else {
            continue;
        };
        // A type whose own definition stays changes no use's config. A
        // renamed type's differs by its name at least, and the check below
        // asks nothing of a use whose config stays.
        if entry(&before, recorded_name) == entry(&after, type_name) {
            continue;
        }
        let from = document::read(&before, declarations)?.spec();
        let spec = document::read(&after, declarations)?.spec();
        let command = Command::new(
            Caller::new("runtime-publish", Vec::<String>::new()),
            0,
            Action::Publish {
                from: Some(from.clone()),
            },
        );
        let mut rows = HeldRows {
            type_name,
            table,
            has_rows: &mut *has_rows,
        };
        match core.drive(&spec, &command, &mut rows) {
            Outcome::Changed(_) => {}
            Outcome::Refused(refusal) if refusal.code == Code::IncompatibleChange => {
                let changes = refusal
                    .details
                    .as_deref()
                    .and_then(|details| details.get("changes"))
                    .and_then(Value::as_array)
                    .cloned()
                    .unwrap_or_default();
                if changes.is_empty() {
                    return Err(refusal);
                }
                refused.extend(changes);
                continue;
            }
            Outcome::Refused(refusal) => return Err(refusal),
        }
        for used in core.config_stale(&spec, &from)? {
            stale.push(StaleRows {
                type_name: type_name.clone(),
                table: table.table.clone(),
                used,
            });
        }
    }
    if refused.is_empty() {
        return Ok(stale);
    }
    let listed: Vec<&str> = refused
        .iter()
        .filter_map(|change| change.get("message").and_then(Value::as_str))
        .collect();
    let message = format!(
        "the publish makes config changes a behavior's rule refuses: {}",
        listed.join("; ")
    );
    let mut details = Map::new();
    details.insert("changes".into(), Value::Array(refused));
    Err(Refusal {
        class: CONFIG_CHANGE_CLASS.to_owned(),
        details: Some(Box::new(details)),
        ..Refusal::new(Code::IncompatibleChange, message)
    })
}

/// The DB service the documents are of: each one's `name`, the same in
/// every one, as a plan from documents requires. Documents that are all
/// General are development mode's, each named after its type, and publish
/// as the tables of the service named, or of the name they share (D117);
/// a DB service's documents must name the service named, when one is.
pub(crate) fn service_of(documents: &[Value], named: Option<&str>) -> Result<String, Refusal> {
    let general = !documents.is_empty()
        && documents
            .iter()
            .all(|document| document.get("kind").and_then(Value::as_str) == Some("General"));
    if let Some(named) = named.filter(|named| !named.is_empty()) {
        if !general {
            for document in documents {
                let name = document
                    .get("name")
                    .and_then(Value::as_str)
                    .unwrap_or_default();
                if name != named {
                    return Err(Refusal::invalid_argument(format!(
                        "a document is of {name}, and the publish is of {named}: a publish takes one DB service's documents"
                    )));
                }
            }
        }
        return Ok(named.to_owned());
    }
    if general {
        let mut names: Vec<&str> = documents
            .iter()
            .filter_map(|document| document.get("name").and_then(Value::as_str))
            .collect();
        names.sort_unstable();
        names.dedup();
        if names.len() > 1 {
            let (last, rest) = names.split_last().unwrap_or((&"", &[]));
            return Err(Refusal::invalid_argument(format!(
                "the documents are development mode's General schemas {} and {last}, which publish as the tables of one DB service (D117): name the service (service)",
                rest.join(", ")
            )));
        }
    }
    let mut service: Option<&str> = None;
    for document in documents {
        let name = document
            .get("name")
            .and_then(Value::as_str)
            .filter(|name| !name.is_empty())
            .ok_or_else(|| {
                Refusal::invalid_argument(
                    "a published document names no service (name), as format --to=json writes it",
                )
            })?;
        match service {
            Some(known) if known != name => {
                return Err(Refusal::invalid_argument(format!(
                    "the documents are of {known} and of {name}: a publish takes one DB service's documents"
                )))
            }
            _ => service = Some(name),
        }
    }
    service
        .map(str::to_owned)
        .ok_or_else(|| Refusal::invalid_argument("a publish names no schema document"))
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn a_type_document_merges_the_services_documents() {
        let documents = [
            json!({"name": "shop-db", "kind": "DB", "enums": {"Size": {"name": "Size"}},
                   "types": {"Order": {"name": "Order", "fields": []}}}),
            json!({"name": "shop-db", "kind": "DB", "types": {"Customer": {"name": "Customer", "fields": []}}}),
        ];
        let order = type_document(&documents, "Order").unwrap();
        assert_eq!(order["name"], "Order");
        assert_eq!(order["kind"], "DB");
        assert!(order["enums"].get("Size").is_some());
        assert!(order["types"].get("Customer").is_some());
        assert!(type_document(&documents, "Invoice").is_none());
    }

    fn key() -> Value {
        json!({"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": true, "key": true, "autoGenerated": true})
    }

    /// A service's documents: a Line with a Workflow and the formulas
    /// given, a Row ordered as given (or not at all), a Provision whose
    /// ExternalAction has the lease given, and an Order.
    fn sheets(formulas: Value, ordered: Option<Value>, lease_ms: i64) -> Vec<Value> {
        let mut row = json!({"name": "Row", "role": "DBTable", "fields": [
            key(),
            {"name": "title", "typeRef": {"name": "string"}},
            {"name": "sheet", "typeRef": {"name": "string"}}
        ]});
        if let Some(config) = ordered {
            row["behaviors"] = json!([{"name": "Ordered", "field": "rank", "config": config}]);
        }
        vec![json!({"name": "shop-db", "kind": "DB",
        "scalars": {"Identity.UUID": {"name": "Identity.UUID", "languagePrimitive": "string", "typeMappings": {"sql": "UUID"}}},
        "types": {
            "Line": {"name": "Line", "role": "DBTable",
                "fields": [
                    key(),
                    {"name": "quantity", "typeRef": {"name": "number"}, "required": true},
                    {"name": "unitPrice", "typeRef": {"name": "number"}},
                    {"name": "subtotal", "typeRef": {"name": "number"}},
                    {"name": "total", "typeRef": {"name": "number"}}
                ],
                "behaviors": [
                    {"name": "Workflow", "field": "status", "config": {
                        "states": ["open", "done"], "transitions": [{"from": "open", "to": "done"}]}},
                    {"name": "Formulas", "implements": true, "config": {"permission": "p", "fields": formulas}}
                ]},
            "Row": row,
            "Provision": {"name": "Provision", "role": "DBTable", "fields": [key()],
                "behaviors": [{"name": "ExternalAction", "implements": true, "config": {
                    "recovery": "manual", "leaseMs": lease_ms, "requestPermission": "jobs.request",
                    "workerPermission": "jobs.send", "reviewPermission": "jobs.review"}}]},
            "Order": {"name": "Order", "role": "DBTable", "fields": [key()]}
        }})]
    }

    fn lines(formulas: Value) -> Vec<Value> {
        sheets(formulas, Some(json!({"within": "sheet"})), 1000)
    }

    /// A layout of the types named, each with its table.
    fn tables(of: &[(&str, &str)]) -> Layout {
        let types: Map<String, Value> = of
            .iter()
            .map(|(name, table)| {
                let laid = json!({"type": name, "table": table,
                    "key": {"field": "id", "column": "id", "type": "Identity.UUID"},
                    "version": "_version", "own": [], "uses": [],
                    "spec": {"name": name, "fields": [], "uses": []}});
                ((*name).to_owned(), laid)
            })
            .collect();
        serde_json::from_value(json!({"types": types})).expect("a layout")
    }

    fn recorded(documents: Vec<Value>, versions: &[(&str, i64)]) -> Record {
        Record {
            service: "shop-db".to_owned(),
            model_hash: "m1".to_owned(),
            versions: versions
                .iter()
                .map(|(name, version)| ((*name).to_owned(), *version))
                .collect(),
            documents,
            layout: tables(&[
                ("Line", "line"),
                ("Order", "order"),
                ("Provision", "provision"),
                ("Row", "row"),
            ]),
        }
    }

    /// What the behaviors say of a publish over a record whose tables
    /// named hold rows: the fields each use makes stale, by type and use,
    /// or the refusal.
    fn asked(
        before: &Record,
        documents: &[Value],
        with_rows: &[&str],
    ) -> Result<Vec<(String, String, Vec<String>)>, Refusal> {
        asked_over(before, documents, &before.layout, &[], with_rows)
    }

    /// The same of a publish whose layout and renames are given: one that
    /// renames a type or a table.
    fn asked_over(
        before: &Record,
        documents: &[Value],
        layout: &Layout,
        renames: &[&str],
        with_rows: &[&str],
    ) -> Result<Vec<(String, String, Vec<String>)>, Refusal> {
        let core = superschematic_rules_behaviors::core();
        let declarations = Declarations::ported();
        let renames: Vec<String> = renames.iter().map(|rename| (*rename).to_owned()).collect();
        let mut has_rows = |table: &Table| Ok(with_rows.contains(&table.table.as_str()));
        config_changes(
            before,
            documents,
            layout,
            &renames,
            &core,
            &declarations,
            &mut has_rows,
        )
        .map(|stale| {
            stale
                .into_iter()
                .map(|rows| (rows.type_name, rows.used.use_id, rows.used.fields))
                .collect()
        })
    }

    fn stale(type_name: &str, fields: &[&str]) -> (String, String, Vec<String>) {
        (
            type_name.to_owned(),
            "Formulas".to_owned(),
            fields.iter().map(|field| (*field).to_owned()).collect(),
        )
    }

    const EVERY_TABLE: [&str; 4] = ["line", "order", "provision", "row"];

    #[test]
    fn a_publish_names_the_types_it_moves_and_the_formulas_it_makes_stale() {
        let subtotal = json!({"from": ["quantity"], "function": "lines.subtotal"});
        let before = recorded(
            lines(json!({"subtotal": subtotal.clone()})),
            &[("Line", 3), ("Order", 1), ("Provision", 1), ("Row", 1)],
        );

        // The same documents move nothing.
        let same = lines(json!({"subtotal": subtotal.clone()}));
        let versions = versions_after(Some(&before), &same, &before.layout);
        assert_eq!(changed(Some(&before), &versions), Vec::<String>::new());
        assert_eq!(asked(&before, &same, &EVERY_TABLE), Ok(vec![]));

        // A revision moves the type on, and makes the field stale; a field
        // the config adds is stale too, and one it keeps is not.
        let moved = lines(json!({
            "subtotal": {"from": ["quantity"], "function": "lines.subtotal", "revision": "2"},
            "total": {"from": ["subtotal"], "function": "lines.total"}
        }));
        let versions = versions_after(Some(&before), &moved, &before.layout);
        assert_eq!(
            versions,
            BTreeMap::from([
                ("Line".to_owned(), 4),
                ("Order".to_owned(), 1),
                ("Provision".to_owned(), 1),
                ("Row".to_owned(), 1)
            ])
        );
        assert_eq!(changed(Some(&before), &versions), vec!["Line".to_owned()]);
        assert_eq!(
            asked(&before, &moved, &EVERY_TABLE),
            Ok(vec![stale("Line", &["subtotal", "total"])])
        );
        let kept = lines(
            json!({"subtotal": subtotal, "total": {"from": ["subtotal"], "function": "lines.total"}}),
        );
        assert_eq!(
            asked(&before, &kept, &EVERY_TABLE),
            Ok(vec![stale("Line", &["total"])])
        );

        // A first publish moves every type, and has no row to make stale.
        assert_eq!(
            changed(None, &versions_after(None, &moved, &before.layout)),
            vec![
                "Line".to_owned(),
                "Order".to_owned(),
                "Provision".to_owned(),
                "Row".to_owned()
            ]
        );
    }

    /// Formulas says what its config's change makes stale (#1320): a field
    /// whose function, source, revision, inputs or overridable mark moved,
    /// in the config's order, whatever order the fields compute in.
    #[test]
    fn formulas_names_each_field_whose_formula_moved_in_the_configs_order() {
        let named = |function: &str| json!({"from": ["quantity"], "function": function});
        let before = recorded(
            lines(json!({
                "total": {"from": ["subtotal"], "function": "lines.total"},
                "subtotal": named("lines.subtotal")
            })),
            &[("Line", 1)],
        );
        let moved = |subtotal: Value, total: Value| {
            asked(
                &before,
                &lines(json!({"total": total, "subtotal": subtotal})),
                &EVERY_TABLE,
            )
        };
        let total = json!({"from": ["subtotal"], "function": "lines.total"});
        // A function, a source in its place, a revision, another input, and
        // a field a caller may now write.
        for subtotal in [
            named("lines.net"),
            json!({"from": ["quantity"], "source": "(row) => row.quantity * 2"}),
            json!({"from": ["quantity"], "function": "lines.subtotal", "revision": "2"}),
            json!({"from": ["quantity", "unitPrice"], "function": "lines.subtotal"}),
            json!({"from": ["quantity"], "function": "lines.subtotal", "overridable": true}),
        ] {
            assert_eq!(
                moved(subtotal.clone(), total.clone()),
                Ok(vec![stale("Line", &["subtotal"])]),
                "{subtotal}"
            );
        }
        // Both moved: the config lists total first, and subtotal computes
        // first.
        assert_eq!(
            moved(
                named("lines.net"),
                json!({"from": ["subtotal"], "function": "lines.gross"})
            ),
            Ok(vec![stale("Line", &["total", "subtotal"])])
        );
        // An entry that says the same in other words moves nothing, and a
        // permission is no field's formula.
        assert_eq!(
            moved(
                json!({"function": "lines.subtotal", "from": ["quantity"], "overridable": false}),
                total
            ),
            Ok(vec![])
        );
    }

    /// A publish asks each use's config-change rule through the core
    /// (#1320): Formulas allows any change over rows, Ordered keeps
    /// `within` while the table has rows and joins and leaves one freely,
    /// and a behavior with no rule of its own allows no change.
    #[test]
    fn a_publish_asks_each_uses_config_change_rule() {
        let formulas = json!({"subtotal": {"from": ["quantity"], "function": "lines.subtotal"}});
        let within_sheet = || Some(json!({"within": "sheet"}));
        let before = recorded(
            sheets(formulas.clone(), within_sheet(), 1000),
            &[("Line", 1), ("Order", 1), ("Provision", 1), ("Row", 1)],
        );

        // Ordered: within stays while the table has rows.
        let whole_table = sheets(formulas.clone(), Some(json!({})), 1000);
        assert_eq!(asked(&before, &whole_table, &["line"]), Ok(vec![]));
        let refused = asked(&before, &whole_table, &["row"]).expect_err("within over rows");
        assert_eq!(refused.code, Code::IncompatibleChange);
        assert_eq!(refused.status, 409);
        assert_eq!(refused.class, "PlanConfigChangeError");
        assert_eq!(
            refused.message,
            "the publish makes config changes a behavior's rule refuses: behavior Ordered on field rank of type Row cannot change its config from {\"within\":\"sheet\"} to {}: the instances hold positions within sheet, which stays while there are instances: within the whole table two of them may hold one position"
        );
        assert_eq!(
            refused
                .details
                .as_deref()
                .map(|details| details["changes"][0]["path"].clone()),
            Some(json!("Row.behaviors.rank"))
        );

        // Ordered leaves a table with rows, and joins one.
        let unordered = sheets(formulas.clone(), None, 1000);
        assert_eq!(asked(&before, &unordered, &EVERY_TABLE), Ok(vec![]));
        let bare = recorded(unordered, &[("Row", 1)]);
        assert_eq!(
            asked(
                &bare,
                &sheets(formulas.clone(), within_sheet(), 1000),
                &EVERY_TABLE
            ),
            Ok(vec![])
        );

        // ExternalAction has no rule of its own, so the default answers:
        // no change of its config, rows or none.
        let leased = sheets(formulas.clone(), within_sheet(), 2000);
        for with_rows in [&EVERY_TABLE[..], &[]] {
            let refused = asked(&before, &leased, with_rows).expect_err("a lease moved");
            assert_eq!(refused.class, "PlanConfigChangeError");
            assert!(
                refused.message.contains(
                    "behavior ExternalAction on type Provision cannot change its config from"
                ) && refused.message.ends_with(": it allows no config change"),
                "{}",
                refused.message
            );
        }

        // Every refused change of a publish is listed, by type.
        let both = sheets(
            json!({"subtotal": {"from": ["quantity"], "function": "lines.net"}}),
            Some(json!({})),
            2000,
        );
        let refused = asked(&before, &both, &EVERY_TABLE).expect_err("two rules refuse");
        let paths: Vec<Value> = refused
            .details
            .as_deref()
            .and_then(|details| details["changes"].as_array())
            .into_iter()
            .flatten()
            .map(|change| change["path"].clone())
            .collect();
        assert_eq!(
            paths,
            vec![
                json!("Provision.behaviors.ExternalAction"),
                json!("Row.behaviors.rank")
            ]
        );
    }

    /// The documents with a type under another name, as a rename of it
    /// writes them.
    fn retyped(mut documents: Vec<Value>, from: &str, to: &str) -> Vec<Value> {
        for document in &mut documents {
            let Some(types) = document.get_mut("types").and_then(Value::as_object_mut) else {
                continue;
            };
            if let Some(mut entry) = types.remove(from) {
                entry["name"] = json!(to);
                types.insert(to.to_owned(), entry);
            }
        }
        documents
    }

    /// The documents with every member and value of one name under
    /// another: a field renamed, wherever the documents name it.
    fn renamed(documents: &[Value], from: &str, to: &str) -> Vec<Value> {
        let text = serde_json::to_string(documents).expect("JSON");
        serde_json::from_str(&text.replace(&format!("\"{from}\""), &format!("\"{to}\"")))
            .expect("JSON")
    }

    /// A type the publish renames is asked about as its recorded type
    /// (#1320): a config edit beside the rename is refused or allowed as
    /// the same edit with no rename is, on the rows the recorded table
    /// holds, and the answers name the type as the documents do. The table
    /// decides which type is which: the rename the plan was given, a table
    /// name the type keeps, or a type whose table the plan renames itself.
    #[test]
    fn a_renamed_type_is_asked_as_its_recorded_type() {
        let subtotal =
            |function: &str| json!({"subtotal": {"from": ["quantity"], "function": function}});
        let within = |field: &str| Some(json!({"within": field}));
        let before = recorded(
            sheets(subtotal("lines.subtotal"), within("sheet"), 1000),
            &[("Line", 1), ("Order", 1), ("Provision", 1), ("Row", 1)],
        );
        // Row is renamed Entry, and its table row is renamed entry.
        let entries = tables(&[
            ("Entry", "entry"),
            ("Line", "line"),
            ("Order", "order"),
            ("Provision", "provision"),
        ]);
        let entry = |ordered: Option<Value>| {
            retyped(
                sheets(subtotal("lines.subtotal"), ordered, 1000),
                "Row",
                "Entry",
            )
        };

        // The rename alone changes no config.
        assert_eq!(
            asked_over(
                &before,
                &entry(within("sheet")),
                &entries,
                &["row=entry"],
                &EVERY_TABLE
            ),
            Ok(vec![])
        );
        // An edit of within beside it is refused over the rows the recorded
        // table holds, as it is with no rename, and names the new type.
        let refused = asked_over(
            &before,
            &entry(Some(json!({}))),
            &entries,
            &["row=entry"],
            &["row"],
        )
        .expect_err("within over the renamed table's rows");
        assert_eq!(refused.class, "PlanConfigChangeError");
        assert_eq!(
            refused.message,
            "the publish makes config changes a behavior's rule refuses: behavior Ordered on field rank of type Entry cannot change its config from {\"within\":\"sheet\"} to {}: the instances hold positions within sheet, which stays while there are instances: within the whole table two of them may hold one position"
        );
        assert_eq!(
            refused
                .details
                .as_deref()
                .map(|details| details["changes"][0]["path"].clone()),
            Some(json!("Entry.behaviors.rank"))
        );
        // The rows asked after are the recorded table's: the new name holds
        // none before the plan is applied.
        assert_eq!(
            asked_over(
                &before,
                &entry(Some(json!({}))),
                &entries,
                &["row=entry"],
                &["entry", "line"]
            ),
            Ok(vec![])
        );
        // A column's rename is no rename of its table.
        assert_eq!(
            asked_over(
                &before,
                &entry(Some(json!({}))),
                &entries,
                &["row.title=entry.title"],
                &EVERY_TABLE
            ),
            Ok(vec![])
        );
        // With no rename said the table is dropped and another created:
        // the hazard of the drop is what a publish refuses, and no rule is
        // asked of a table with no row of the old one.
        assert_eq!(
            asked_over(
                &before,
                &entry(Some(json!({}))),
                &entries,
                &[],
                &EVERY_TABLE
            ),
            Ok(vec![])
        );

        // A type renamed over the table name it keeps is the same table,
        // with no rename said.
        let kept = tables(&[
            ("Entry", "row"),
            ("Line", "line"),
            ("Order", "order"),
            ("Provision", "provision"),
        ]);
        let refused = asked_over(&before, &entry(Some(json!({}))), &kept, &[], &["row"])
            .expect_err("within over the kept table's rows");
        assert_eq!(
            refused
                .details
                .as_deref()
                .map(|details| details["changes"][0]["path"].clone()),
            Some(json!("Entry.behaviors.rank"))
        );
        // A table the plan renames itself, under the type's name, is the
        // same type.
        let moved = tables(&[
            ("Line", "line"),
            ("Order", "order"),
            ("Provision", "provision"),
            ("Row", "rows"),
        ]);
        let refused = asked_over(
            &before,
            &sheets(subtotal("lines.subtotal"), Some(json!({})), 1000),
            &moved,
            &[],
            &["row"],
        )
        .expect_err("within over the rows of the table as it was named");
        assert_eq!(
            refused
                .details
                .as_deref()
                .map(|details| details["changes"][0]["path"].clone()),
            Some(json!("Row.behaviors.rank"))
        );

        // A type of the same name over another recorded type's table holds
        // that type's rows, whether the plan renames the table or not, and
        // the recorded type of its name is dropped.
        for (table, renames) in [("line", vec![]), ("item", vec!["line=item"])] {
            let taken = tables(&[("Row", table)]);
            assert_eq!(
                asked_over(
                    &before,
                    &sheets(subtotal("lines.subtotal"), Some(json!({})), 1000),
                    &taken,
                    &renames,
                    &["row"],
                ),
                Ok(vec![]),
                "{table}"
            );
        }

        // What a renamed type's config change makes stale is named by the
        // new type, for the rows of the recorded table.
        let items = tables(&[
            ("Item", "item"),
            ("Order", "order"),
            ("Provision", "provision"),
            ("Row", "row"),
        ]);
        let core = superschematic_rules_behaviors::core();
        let declarations = Declarations::ported();
        let stale = config_changes(
            &before,
            &retyped(
                sheets(subtotal("lines.net"), within("sheet"), 1000),
                "Line",
                "Item",
            ),
            &items,
            &["line=item".to_owned()],
            &core,
            &declarations,
            &mut |_| Ok(true),
        )
        .expect("Formulas allows the change");
        assert_eq!(stale.len(), 1, "{stale:?}");
        assert_eq!(
            (
                stale[0].type_name.as_str(),
                stale[0].table.as_str(),
                stale[0].used.use_id.as_str(),
                &stale[0].used.fields
            ),
            ("Item", "line", "Formulas", &vec!["subtotal".to_owned()])
        );
    }

    /// A column's rename is not followed into a config (#1320): a config
    /// that names the field changes with it, and a use anchored on it is
    /// one use taken off and another added, each asked of its rule as any
    /// such change is. Formulas allows it, and what it names stale is what
    /// is: a row keeps what it settled by field name, and a formula's hash
    /// names its inputs.
    #[test]
    fn a_renamed_column_is_the_config_change_it_reads_as() {
        let formulas = json!({
            "subtotal": {"from": ["quantity"], "function": "lines.subtotal"},
            "total": {"from": ["subtotal"], "function": "lines.total"}
        });
        let before = recorded(
            sheets(formulas, Some(json!({"within": "sheet"})), 1000),
            &[("Line", 1), ("Order", 1), ("Provision", 1), ("Row", 1)],
        );
        let after = |from: &str, to: &str| {
            asked(&before, &renamed(&before.documents, from, to), &EVERY_TABLE)
        };
        // A formula field: it is stale under its new name, and so is the
        // field that reads it.
        assert_eq!(
            after("subtotal", "net"),
            Ok(vec![stale("Line", &["net", "total"])])
        );
        // An input: each field that reads it is stale.
        assert_eq!(
            after("quantity", "units"),
            Ok(vec![stale("Line", &["subtotal"])])
        );
        // The field Ordered's within names: a change of within, which stays
        // while the table has rows.
        let refused = after("sheet", "page").expect_err("within over rows");
        assert!(
            refused.message.contains(
                "cannot change its config from {\"within\":\"sheet\"} to {\"within\":\"page\"}"
            ),
            "{}",
            refused.message
        );
        // The field a use is anchored on: Ordered leaves and joins a table
        // with rows, and Workflow does neither.
        assert_eq!(after("rank", "position"), Ok(vec![]));
        let refused = after("status", "state").expect_err("a Workflow off and on");
        let paths: Vec<Value> = refused
            .details
            .as_deref()
            .and_then(|details| details["changes"].as_array())
            .into_iter()
            .flatten()
            .map(|change| change["path"].clone())
            .collect();
        assert_eq!(
            paths,
            vec![
                json!("Line.behaviors.state"),
                json!("Line.behaviors.status")
            ]
        );
    }
}
