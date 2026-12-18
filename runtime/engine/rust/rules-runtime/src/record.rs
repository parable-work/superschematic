//! What a runtime database records beside the runner's state (D117): the
//! schema documents its last publish took it to, the layout document the
//! compiler wrote for them beside the plan, each type's version, and the
//! hash of the model the plan ended at. The handler serves the types from
//! it, read once per model: a request reads the model the database is at,
//! and the record again when that hash has moved.

use std::collections::BTreeMap;

use serde_json::{Map, Value};
use superschematic_rules::{Caller, Code, Refusal};
use superschematic_rules_adapter::{Column, Layout, Table};
use superschematic_rules_handler::document::{self, Field, Model};
use superschematic_rules_handler::{Context, Declarations, Handler, HandlerStep, Request};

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
    /// The type's document as the handler reads it.
    pub document: Value,
    pub version: i64,
}

/// The types of a record, by name, as the store serves them, and their
/// models, which a list's filter compiles against.
#[derive(Clone, Debug, Default)]
pub(crate) struct Types {
    pub model_hash: String,
    /// Each type's version in the record the types were read from: what a
    /// publish that moves no model still moves (#1320).
    pub versions: BTreeMap<String, i64>,
    pub types: BTreeMap<String, Served>,
    pub models: BTreeMap<String, Model>,
}

impl Types {
    pub fn get(&self, type_name: &str) -> Result<&Served, Refusal> {
        self.types.get(type_name).ok_or_else(|| {
            Refusal::not_found(format!(
                "type {type_name} is no table of the published schemas"
            ))
        })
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

/// The types a record serves: each table of its layout read through the
/// handler's reader from its document, checked by the core's define check,
/// and each own field of the model matched to its column. A field the
/// layout has no column of, a key that is not the layout's, or a use the
/// layout does not lay out refuses the record: the handler could not serve
/// the type over the tables the plan wrote.
pub(crate) fn serve(
    record: &Record,
    core: &superschematic_rules::Core,
    declarations: &Declarations,
) -> Result<Types, Refusal> {
    let handler = Handler::new(core, declarations);
    let context = Context::new(
        Caller::new("runtime-publish", Vec::<String>::new()),
        0,
        String::new(),
        0,
    );
    let mut types = BTreeMap::new();
    for (type_name, table) in &record.layout.types {
        let document = type_document(&record.documents, type_name).ok_or_else(|| {
            invalid(
                type_name,
                "the layout names a table no published document defines",
            )
        })?;
        // The core's define check of its uses and configs, and the
        // handler's reading of its document.
        if let HandlerStep::Done(done) = handler.run(
            &Request::Define {
                document: document.clone(),
            },
            &context,
            &Default::default(),
        ) {
            done.response?;
        }
        let mut model = document::read(&document, declarations)?;
        resolve(&mut model, &record.documents, declarations);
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
        types.insert(
            type_name.clone(),
            Served {
                model,
                table: table.clone(),
                own,
                document,
                version: record.versions.get(type_name).copied().unwrap_or(1),
            },
        );
    }
    let models = types
        .iter()
        .map(|(name, served)| (name.clone(), served.model.clone()))
        .collect();
    Ok(Types {
        model_hash: record.model_hash.clone(),
        versions: record.versions.clone(),
        types,
        models,
    })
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

/// A type's Formulas config in documents: the `fields` of its first
/// Formulas use, by field.
fn formulas(documents: &[Value], type_name: &str) -> Option<serde_json::Map<String, Value>> {
    type_document(documents, type_name)?
        .get("types")?
        .get(type_name)?
        .get("behaviors")?
        .as_array()?
        .iter()
        .find(|used| used.get("name").and_then(Value::as_str) == Some("Formulas"))?
        .get("config")?
        .get("fields")?
        .as_object()
        .cloned()
}

/// The formula fields a publish of `documents` makes stale on every row of
/// a recorded type (#1320): each field of a type's Formulas config that the
/// recorded documents lack or give another formula, by type, in name
/// order. A type the record does not hold has no row to make stale.
pub(crate) fn stale_formulas(previous: &Record, documents: &[Value]) -> Vec<(String, Vec<String>)> {
    let mut out = Vec::new();
    for type_name in previous.layout.types.keys() {
        let Some(now) = formulas(documents, type_name) else {
            continue;
        };
        let before = formulas(&previous.documents, type_name).unwrap_or_default();
        let fields: Vec<String> = now
            .iter()
            .filter(|(field, formula)| before.get(*field) != Some(*formula))
            .map(|(field, _)| field.clone())
            .collect();
        if !fields.is_empty() {
            out.push((type_name.clone(), fields));
        }
    }
    out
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

    fn lines(formulas: Value) -> Vec<Value> {
        vec![json!({"name": "shop-db", "kind": "DB", "types": {
            "Line": {"name": "Line", "fields": [], "behaviors": [
                {"name": "Workflow", "field": "status", "config": {}},
                {"name": "Formulas", "implements": true, "config": {"permission": "p", "fields": formulas}}
            ]},
            "Order": {"name": "Order", "fields": []}
        }})]
    }

    fn recorded(documents: Vec<Value>, versions: &[(&str, i64)]) -> Record {
        let table = |name: &str| {
            json!({"type": name, "table": name.to_lowercase(),
                   "key": {"field": "id", "column": "id", "type": "Identity.UUID"},
                   "version": "_version", "own": [], "uses": [],
                   "spec": {"name": name, "fields": [], "uses": []}})
        };
        Record {
            service: "shop-db".to_owned(),
            model_hash: "m1".to_owned(),
            versions: versions
                .iter()
                .map(|(name, version)| ((*name).to_owned(), *version))
                .collect(),
            documents,
            layout: serde_json::from_value(
                json!({"types": {"Line": table("Line"), "Order": table("Order")}}),
            )
            .expect("a layout"),
        }
    }

    #[test]
    fn a_publish_names_the_types_it_moves_and_the_formulas_it_makes_stale() {
        let subtotal = json!({"from": ["quantity"], "function": "lines.subtotal"});
        let before = recorded(
            lines(json!({"subtotal": subtotal.clone()})),
            &[("Line", 3), ("Order", 1)],
        );

        // The same documents move nothing.
        let same = lines(json!({"subtotal": subtotal.clone()}));
        let versions = versions_after(Some(&before), &same, &before.layout);
        assert_eq!(changed(Some(&before), &versions), Vec::<String>::new());
        assert_eq!(stale_formulas(&before, &same), vec![]);

        // A revision moves the type on, and makes the field stale; a field
        // the config adds is stale too, and one it keeps is not.
        let moved = lines(json!({
            "subtotal": {"from": ["quantity"], "function": "lines.subtotal", "revision": "2"},
            "total": {"from": ["subtotal"], "function": "lines.total"}
        }));
        let versions = versions_after(Some(&before), &moved, &before.layout);
        assert_eq!(
            versions,
            BTreeMap::from([("Line".to_owned(), 4), ("Order".to_owned(), 1)])
        );
        assert_eq!(changed(Some(&before), &versions), vec!["Line".to_owned()]);
        assert_eq!(
            stale_formulas(&before, &moved),
            vec![(
                "Line".to_owned(),
                vec!["subtotal".to_owned(), "total".to_owned()]
            )]
        );
        let kept = lines(
            json!({"subtotal": subtotal, "total": {"from": ["subtotal"], "function": "lines.total"}}),
        );
        assert_eq!(
            stale_formulas(&before, &kept),
            vec![("Line".to_owned(), vec!["total".to_owned()])]
        );

        // A first publish moves every type, and has no row to make stale.
        assert_eq!(
            changed(None, &versions_after(None, &moved, &before.layout)),
            vec!["Line".to_owned(), "Order".to_owned()]
        );
    }
}
