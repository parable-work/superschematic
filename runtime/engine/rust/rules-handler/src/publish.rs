//! A publish in development mode (D117): the type's draft becomes its next
//! version, with no compatibility rule. A version may rename, retype,
//! remove and tighten. The stored rows are held to it as a table's DDL
//! would hold its rows: a removed field's values go with it, as a dropped
//! column's do, and a removed use's owned fields, sub-table rows and
//! deadlines go with the use; a value no longer of its field's type, a
//! required field with no value, a value past a field's bounds, a relation
//! to a row that does not exist, a unique key two rows hold, a key of
//! another kind, and a use's value field a row holds no value of (a use
//! added to a type with rows) fail the version. A publish that leaves any
//! row failing changes nothing and lists each such row with what it fails,
//! unless it says to discard them; then they are deleted in the publish's
//! transaction, with the rows of every type their delete reaches through a
//! relation, as a table's foreign keys answer it.
//!
//! A row a rename leaves holds the old field's values under no field, so
//! they go: a rename is a removal and an addition, and the new field's
//! required check holds the row to it, unless the publish names the rename
//! as runtime mode's does (`Type.old=Type.new`, `--rename`'s form, D117).
//! Then the row's value moves to the new name and is held to the new
//! field as any value is. A behavior's config may change in
//! any way the core's define check takes, as no behavior's config-change
//! rule is asked; a row's owned state stays as it was, and its behaviors
//! answer from it at its next command.

use std::collections::{BTreeMap, BTreeSet};

use serde_json::{json, Map, Value};
use superschematic_rules::{Code, ConfigIssue, ConfigIssueKind, Refusal, ValidationIssue};

use crate::bridge;
use crate::document::{self, Kind, Model, Use};
use crate::handler::{names_row, unpublished_target, Context, Done, Handler, HandlerStep, Reads};
use crate::store::{StoreWrite, StoredRow, Unit};
use crate::validate;
use crate::values::{same, uuid_of};

/// A stored row that fails a version, and what it fails.
struct Failing {
    type_name: String,
    id: String,
    issues: Vec<ValidationIssue>,
}

pub(crate) fn publish(
    handler: &Handler<'_>,
    context: &Context,
    type_name: &str,
    discard: bool,
    renames: &[String],
    reads: &mut Reads<'_>,
) -> Result<HandlerStep, Refusal> {
    let live = handler.live(reads)?;
    let draft = reads.draft(type_name);
    let (Some(mut live), Some(draft)) = (live, draft) else {
        return Ok(waiting(reads));
    };
    let draft = draft.ok_or_else(|| {
        Refusal::not_found(format!(
            "type {type_name} has no version defined to publish"
        ))
    })?;
    let model = document::read(&draft.document, handler.declarations())?;
    handler.define_check(&model, context)?;
    for field in &model.fields {
        if let Some(relation) = &field.relation {
            if relation.target != model.name && !live.models.contains_key(&relation.target) {
                return Err(unpublished_target(&model, &relation.name, &relation.target));
            }
        }
    }
    derived_linked_check(&model, &live.models)?;
    let old = live.models.get(type_name).cloned();
    let renamed = field_renames(type_name, renames, old.as_ref(), &model)?;
    let version = live.versions.get(type_name).copied().unwrap_or(0) + 1;
    live.install(handler.core(), model);
    let model = live.model(type_name)?.clone();

    // The rows the version is held to, and the rows its relations and the
    // relations into it reach.
    let rows = reads.rows(type_name);
    for field in &model.fields {
        if let Some(relation) = &field.relation {
            reads.rows(&relation.target);
        }
    }
    for (referrer, _, _) in live.referrers(type_name) {
        reads.rows(&referrer);
    }
    let Some(rows) = rows.filter(|_| !reads.waiting()) else {
        return Ok(waiting(reads));
    };

    // A use the version removes, or gives another behavior, goes with its
    // owned fields, sub-table rows and deadlines.
    let kept_uses: BTreeMap<&str, &str> = model
        .uses
        .iter()
        .map(|used| (used.id(), used.spec.behavior.as_str()))
        .collect();
    let removed_uses: Vec<(String, String)> = old
        .as_ref()
        .map(|old| {
            old.uses
                .iter()
                .filter(|used| kept_uses.get(used.id()) != Some(&used.spec.behavior.as_str()))
                .map(|used| (used.id().to_owned(), used.spec.behavior.clone()))
                .collect()
        })
        .unwrap_or_default();
    let owned_names: BTreeMap<&str, BTreeSet<&str>> =
        model
            .owned
            .iter()
            .fold(BTreeMap::new(), |mut names, owned| {
                names
                    .entry(owned.use_id.as_str())
                    .or_default()
                    .insert(owned.name.as_str());
                names
            });

    let mut migrated: Vec<StoredRow> = Vec::with_capacity(rows.len());
    let mut failing: Vec<Failing> = Vec::new();
    for row in rows {
        let data: Map<String, Value> = row
            .data
            .iter()
            .map(|(name, value)| {
                let name = renamed.get(name).unwrap_or(name);
                (name, value)
            })
            .filter(|(name, _)| model.field(name).is_some())
            .map(|(name, value)| (name.clone(), value.clone()))
            .collect();
        let owned: BTreeMap<String, Map<String, Value>> = row
            .owned
            .iter()
            .filter_map(|(use_id, fields)| {
                let names = owned_names.get(use_id.as_str())?;
                // A use the version gives another behavior keeps none of
                // the old behavior's state.
                if removed_uses.iter().any(|(removed, _)| removed == use_id) {
                    return None;
                }
                let fields: Map<String, Value> = fields
                    .iter()
                    .filter(|(name, _)| names.contains(name.as_str()))
                    .map(|(name, value)| (name.clone(), value.clone()))
                    .collect();
                (!fields.is_empty()).then(|| (use_id.clone(), fields))
            })
            .collect();
        let mut issues = validate::stored_fields(&model, &data);
        if model.key.kind == Kind::Uuid && uuid_of(&row.id).is_none() {
            issues.push(ValidationIssue::new(
                format!("/{}", model.key.name),
                "key",
                format!(
                    "the row's key {} is no UUID, which {}'s key now is",
                    row.id, model.key.name
                ),
            ));
        }
        for owned_field in model.owned.iter().filter(|owned| !owned.optional) {
            let held = owned
                .get(&owned_field.use_id)
                .and_then(|fields| fields.get(&owned_field.name))
                .is_some_and(|value| !value.is_null());
            if !held {
                let behavior = model
                    .use_of(&owned_field.use_id)
                    .map_or("", |used| used.spec.behavior.as_str());
                issues.push(ValidationIssue::new(
                    format!("/{}", owned_field.field),
                    "required",
                    format!(
                        "{} is {behavior}'s value, which a create sets, and the row holds none",
                        owned_field.field
                    ),
                ));
            }
        }
        for field in &model.fields {
            let (Some(relation), Some(held)) = (&field.relation, data.get(&field.name)) else {
                continue;
            };
            let targets = if relation.target == model.name {
                rows
            } else {
                crate::bridge::rows_of(reads.answers, &relation.target).unwrap_or_default()
            };
            if !targets.iter().any(|target| names_row(held, &target.id)) {
                issues.push(ValidationIssue::new(
                    format!("/{}", field.name),
                    "relation",
                    format!(
                        "{} points at {} {}, which does not exist",
                        relation.name,
                        relation.target,
                        held.as_str().unwrap_or_default()
                    ),
                ));
            }
        }
        if !issues.is_empty() {
            failing.push(Failing {
                type_name: type_name.to_owned(),
                id: row.id.clone(),
                issues,
            });
        }
        migrated.push(StoredRow {
            id: row.id.clone(),
            version: row.version,
            data,
            owned,
        });
    }
    // A unique key two rows hold fails each holder after the first, in id
    // order, as a unique index the version adds would refuse it.
    for unique in &model.uniques {
        if unique.predicate.is_some() {
            continue;
        }
        let mut holders: Vec<(Vec<&Value>, &str)> = Vec::new();
        for row in &migrated {
            let values: Option<Vec<&Value>> = unique
                .fields
                .iter()
                .map(|name| row.data.get(name).filter(|value| !value.is_null()))
                .collect();
            let Some(values) = values else {
                continue;
            };
            let first = holders
                .iter()
                .find(|(held, _)| held.iter().zip(&values).all(|(a, b)| same(a, b)));
            match first {
                Some((_, first)) => {
                    let issue = ValidationIssue::new(
                        format!("/{}", unique.fields.join(",")),
                        "unique",
                        format!(
                            "{} {first} holds the same {}, which is unique",
                            model.name,
                            unique.fields.join(" and ")
                        ),
                    );
                    match failing.iter_mut().find(|failing| failing.id == row.id) {
                        Some(failing) => failing.issues.push(issue),
                        None => failing.push(Failing {
                            type_name: type_name.to_owned(),
                            id: row.id.clone(),
                            issues: vec![issue],
                        }),
                    }
                }
                None => holders.push((values, row.id.as_str())),
            }
        }
    }

    if !failing.is_empty() && !discard {
        return Err(failing_refusal(type_name, version, &failing));
    }

    // The rows a discard deletes, and those their delete reaches.
    let start: Vec<(String, String)> = failing
        .iter()
        .map(|failing| (failing.type_name.clone(), failing.id.clone()))
        .collect();
    let cascade = if start.is_empty() {
        crate::handler::Cascade::default()
    } else {
        // A publish is development mode's alone, whose store reads rows.
        let rows = crate::store::Reading::Rows;
        let Some(cascade) = Handler::cascade(&live, &start, &BTreeSet::new(), rows, reads)? else {
            return Ok(waiting(reads));
        };
        cascade
    };
    let discarded: BTreeSet<(String, String)> = start
        .iter()
        .cloned()
        .chain(
            cascade
                .deleted
                .iter()
                .map(|(type_name, row)| (type_name.clone(), row.id.clone())),
        )
        .collect();

    let mut writes = vec![StoreWrite::PutVersion {
        type_name: type_name.to_owned(),
        version,
        document: draft.document.clone(),
    }];
    for (use_id, behavior) in &removed_uses {
        writes.push(StoreWrite::DropUse {
            type_name: type_name.to_owned(),
            behavior: behavior.clone(),
            use_id: use_id.clone(),
        });
        writes.push(StoreWrite::ClearUse {
            type_name: type_name.to_owned(),
            use_id: use_id.clone(),
        });
    }
    let mut rewritten = 0;
    let mut heard = Vec::new();
    // A row of the type a SET NULL self relation clears is cleared on its
    // migrated fields, an update that moves its version.
    let nulled_here: BTreeMap<&str, &StoredRow> = cascade
        .nulled
        .iter()
        .filter(|(other, _, _)| other == type_name)
        .map(|(_, before, after)| (before.id.as_str(), after))
        .collect();
    for (row, before) in migrated.iter().zip(rows) {
        if let Some(after) = nulled_here.get(row.id.as_str()) {
            // after is the stored row, under the old version's names.
            let was: BTreeMap<&str, &str> = renamed
                .iter()
                .map(|(from, to)| (to.as_str(), from.as_str()))
                .collect();
            let data: Map<String, Value> = row
                .data
                .iter()
                .filter(|(name, _)| {
                    after
                        .data
                        .contains_key(was.get(name.as_str()).copied().unwrap_or(name))
                })
                .map(|(name, value)| (name.clone(), value.clone()))
                .collect();
            writes.push(StoreWrite::Update {
                type_name: type_name.to_owned(),
                id: row.id.clone(),
                expected: before.version,
                data,
                owned: row.owned.clone(),
            });
            rewritten += 1;
            continue;
        }
        if discarded.contains(&(type_name.to_owned(), row.id.clone())) {
            writes.push(StoreWrite::Delete {
                type_name: type_name.to_owned(),
                id: row.id.clone(),
                expected: None,
                by: (!context.caller.subject.is_empty()).then(|| context.caller.subject.clone()),
            });
            if live.hearing.contains(type_name) {
                heard.push(bridge::change_of(
                    type_name,
                    &row.id,
                    context.now,
                    Some(before),
                    None,
                ));
            }
            continue;
        }
        if row.data != before.data || row.owned != before.owned {
            rewritten += 1;
            writes.push(StoreWrite::Rewrite {
                type_name: type_name.to_owned(),
                id: row.id.clone(),
                data: row.data.clone(),
                owned: row.owned.clone(),
            });
        }
    }
    let others = crate::handler::Cascade {
        deleted: cascade
            .deleted
            .iter()
            .filter(|(other, _)| other != type_name)
            .cloned()
            .collect(),
        nulled: cascade
            .nulled
            .iter()
            .filter(|(other, _, _)| other != type_name)
            .cloned()
            .collect(),
    };
    // A row of the type a self relation cascades to is deleted above, as a
    // failing one is.
    let by = (!context.caller.subject.is_empty()).then_some(context.caller.subject.as_str());
    writes.extend(Handler::cascade_writes(&live, &others, context.now, by));
    writes.extend(heard);
    let discarded: Vec<Value> = discarded
        .iter()
        .map(|(type_name, id)| json!({"type": type_name, "id": id}))
        .collect();
    Ok(HandlerStep::Done(Done {
        response: Ok(json!({
            "type": type_name,
            "version": version,
            "rewritten": rewritten,
            "discarded": discarded,
        })),
        unit: Unit::of(writes),
    }))
}

/// The field renames a publish of `type_name` means, old name to new, from
/// runtime mode's form (`--rename`'s, D117): `Type.old=Type.new`, both
/// sides the type published. A type's publish keeps its name, so a rename
/// of the type (`Old=New`) is refused: a type of another name is another
/// type. Each is checked as the planner checks a column's
/// (`sqlmigrate.resolveRenames`): the live version has the old field and
/// not the new, and the draft the new and not the old.
fn field_renames(
    type_name: &str,
    renames: &[String],
    old: Option<&Model>,
    model: &Model,
) -> Result<BTreeMap<String, String>, Refusal> {
    let mut renamed = BTreeMap::new();
    for rename in renames {
        let refuse = |reason: String| {
            Refusal::invalid_argument(format!("type {type_name}: rename {rename:?}: {reason}"))
        };
        let forms = || {
            refuse(format!(
                "want {type_name}.old={type_name}.new for a field of the type published"
            ))
        };
        let (from, to) = rename.split_once('=').ok_or_else(forms)?;
        fn side<'a>(side: &'a str, type_name: &str) -> Option<&'a str> {
            side.rsplit_once('.')
                .filter(|(of, name)| {
                    *of == type_name && !name.is_empty() && !name.contains(char::is_whitespace)
                })
                .map(|(_, name)| name)
        }
        let (Some(from), Some(to)) = (side(from, type_name), side(to, type_name)) else {
            return Err(forms());
        };
        let Some(old) = old else {
            return Err(refuse(format!(
                "{type_name} has no published version whose field it renames"
            )));
        };
        if from == to {
            return Err(refuse(format!("renames {from} to itself")));
        }
        if old.field(from).is_none() {
            return Err(refuse(format!(
                "the previous version has no field {type_name}.{from}"
            )));
        }
        if model.field(to).is_none() {
            return Err(refuse(format!(
                "the new version has no field {type_name}.{to}"
            )));
        }
        if model.field(from).is_some() {
            return Err(refuse(format!(
                "the new version still has a field {type_name}.{from}"
            )));
        }
        if old.field(to).is_some() {
            return Err(refuse(format!(
                "the previous version already has a field {type_name}.{to}"
            )));
        }
        if renamed.contains_key(from) {
            return Err(refuse(format!("field {type_name}.{from} is renamed twice")));
        }
        if renamed.values().any(|named| named == to) {
            return Err(refuse(format!(
                "two fields are renamed to {type_name}.{to}"
            )));
        }
        renamed.insert(from.to_owned(), to.to_owned());
    }
    Ok(renamed)
}

fn waiting(reads: &mut Reads<'_>) -> HandlerStep {
    HandlerStep::Read(std::mem::take(&mut reads.need))
}

/// formulas_source_check refuses a Formulas field that gives its source
/// (#1314) on a host with no evaluator to run one (`sources` is `None`),
/// and a source the host's evaluator refused, with its reason. The core
/// only compares a source; what runs it is the host's.
pub(crate) fn formulas_source_check(
    model: &Model,
    sources: Option<&BTreeMap<String, String>>,
) -> Result<(), Refusal> {
    for used in &model.uses {
        if used.spec.behavior != "Formulas" {
            continue;
        }
        let Some(fields) = used
            .spec
            .config
            .as_ref()
            .and_then(|config| config.get("fields"))
            .and_then(Value::as_object)
        else {
            continue;
        };
        for (name, entry) in fields {
            let Some(source) = entry.get("source").and_then(Value::as_str) else {
                continue;
            };
            let reason = match sources {
                None => format!(
                    "fields: {name} gives its source, and this host has no evaluator to run one"
                ),
                Some(refused) => match refused.get(source) {
                    Some(why) => format!("fields: {name}'s source is refused: {why}"),
                    None => continue,
                },
            };
            return Err(rule_refusal(model, used, "Formulas", reason));
        }
    }
    Ok(())
}

fn derived_rule_refusal(model: &Model, used: &Use, reason: String) -> Refusal {
    rule_refusal(model, used, "Derived", reason)
}

fn rule_refusal(model: &Model, used: &Use, behavior: &str, reason: String) -> Refusal {
    Refusal::invalid_config(
        &model.name,
        vec![ConfigIssue {
            use_id: used.id().to_owned(),
            index: used.index,
            behavior: behavior.to_owned(),
            kind: ConfigIssueKind::Rule,
            path: "/config".to_owned(),
            message: format!("type {}: behavior {behavior} config: {reason}", model.name),
        }],
    )
}

fn relation_names(model: &Model) -> String {
    let names: Vec<&str> = model
        .fields
        .iter()
        .filter_map(|field| field.relation.as_ref().map(|rel| rel.name.as_str()))
        .collect();
    if names.is_empty() {
        "none".to_owned()
    } else {
        names.join(", ")
    }
}

/// Checks that no own `from` input of a Derived use is marked `secret`
/// (D74: a secret never goes to a model).
pub(crate) fn derived_own_secret_check(model: &Model) -> Result<(), Refusal> {
    for used in &model.uses {
        if used.spec.behavior != "Derived" {
            continue;
        }
        let Some(fields) = used
            .spec
            .config
            .as_ref()
            .and_then(|config| config.get("fields"))
            .and_then(Value::as_object)
        else {
            continue;
        };
        for (name, entry) in fields {
            let Some(from) = entry.get("from").and_then(Value::as_array) else {
                continue;
            };
            for input in from.iter().filter_map(Value::as_str) {
                if input.contains('.') {
                    continue;
                }
                if model.field(input).is_some_and(|field| field.secret) {
                    return Err(derived_rule_refusal(
                        model,
                        used,
                        format!(
                            "fields: {name} is derived from {input}, which is secret: a secret never goes to a model"
                        ),
                    ));
                }
            }
        }
    }
    Ok(())
}

/// Checks that no input of a Formulas use is marked `secret` (#1312):
/// `pending` answers a formula's inputs, and a secret is in no operation's
/// result.
pub(crate) fn formulas_secret_check(model: &Model) -> Result<(), Refusal> {
    for used in &model.uses {
        if used.spec.behavior != "Formulas" {
            continue;
        }
        let Some(fields) = used
            .spec
            .config
            .as_ref()
            .and_then(|config| config.get("fields"))
            .and_then(Value::as_object)
        else {
            continue;
        };
        for (name, entry) in fields {
            let Some(from) = entry.get("from").and_then(Value::as_array) else {
                continue;
            };
            for input in from.iter().filter_map(Value::as_str) {
                if model.field(input).is_some_and(|field| field.secret) {
                    return Err(rule_refusal(
                        model,
                        used,
                        "Formulas",
                        format!(
                            "fields: {name} reads {input}, which is secret: a secret is in no operation's result"
                        ),
                    ));
                }
            }
        }
    }
    Ok(())
}

/// Checks that the within of an Ordered use (#1316) names a field one group
/// can be told by: no list, map or JSON, and no field
/// marked `secret`, whose value would name a row of the use's ends.
pub(crate) fn ordered_within_check(model: &Model) -> Result<(), Refusal> {
    for used in &model.uses {
        if used.spec.behavior != "Ordered" {
            continue;
        }
        let Some(within) = used
            .spec
            .config
            .as_ref()
            .and_then(|config| config.get("within"))
            .and_then(Value::as_str)
        else {
            continue;
        };
        let Some(field) = model.fields.iter().find(|field| {
            field.name == within
                || field
                    .relation
                    .as_ref()
                    .is_some_and(|relation| relation.name == within)
        }) else {
            continue;
        };
        let reason = if field.list || !field.kind.sorts() {
            format!("within {within} holds a list, a map or JSON, which no one group is told by")
        } else if field.secret {
            format!(
                "within {within} is secret: a group is named by what it holds, and a secret is in no table but its own"
            )
        } else {
            continue;
        };
        return Err(rule_refusal(model, used, "Ordered", reason));
    }
    Ok(())
}

/// Checks cross-type linked `from` paths of any Derived use on `model`
/// against the live published models: every intermediate hop is a to-one
/// relation onto a published type, the leaf field exists on the target
/// type, cycles back to the owning type's derived fields are refused, and
/// no secret field is read.
fn derived_linked_check(
    model: &Model,
    live_models: &BTreeMap<String, Model>,
) -> Result<(), Refusal> {
    for used in &model.uses {
        if used.spec.behavior != "Derived" {
            continue;
        }
        let Some(fields) = used
            .spec
            .config
            .as_ref()
            .and_then(|config| config.get("fields"))
            .and_then(Value::as_object)
        else {
            continue;
        };
        for (name, entry) in fields {
            let Some(from) = entry.get("from").and_then(Value::as_array) else {
                continue;
            };
            for input in from.iter().filter_map(Value::as_str) {
                if !input.contains('.') {
                    continue;
                }
                let segments: Vec<&str> = input.split('.').collect();
                let mut cur = model;
                for seg in &segments[..segments.len() - 1] {
                    let Some(rel) = cur.relation(seg).and_then(|field| field.relation.as_ref())
                    else {
                        return Err(derived_rule_refusal(
                            model,
                            used,
                            format!(
                                "fields: {name} is derived from {input}: {seg} is not a to-one relation of {} (its relations: {})",
                                cur.name,
                                relation_names(cur)
                            ),
                        ));
                    };
                    cur = if rel.target == model.name {
                        model
                    } else if let Some(target) = live_models.get(&rel.target) {
                        target
                    } else {
                        return Err(derived_rule_refusal(
                            model,
                            used,
                            format!(
                                "fields: {name} is derived from {input}: {} has no published version",
                                rel.target
                            ),
                        ));
                    };
                }
                let leaf = segments[segments.len() - 1];
                if cur.name == model.name {
                    if leaf == name {
                        return Err(derived_rule_refusal(
                            model,
                            used,
                            format!(
                                "fields: {name} is derived from {input}, which cycles back to itself"
                            ),
                        ));
                    }
                    if fields.contains_key(leaf) {
                        return Err(derived_rule_refusal(
                            model,
                            used,
                            format!("fields: {name} is derived from {input}, which is derived too"),
                        ));
                    }
                }
                let Some(leaf_field) = cur.field(leaf) else {
                    return Err(derived_rule_refusal(
                        model,
                        used,
                        format!(
                            "fields: {name} is derived from {input}: {} has no field {leaf}",
                            cur.name
                        ),
                    ));
                };
                if leaf_field.secret {
                    return Err(derived_rule_refusal(
                        model,
                        used,
                        format!(
                            "fields: {name} is derived from {input}, which is secret: a secret never goes to a model"
                        ),
                    ));
                }
            }
        }
    }
    Ok(())
}

/// The refusal of a publish that stored rows no longer satisfy:
/// `conflict`, of the class `StoredRowsError`, each row with what it fails.
fn failing_refusal(type_name: &str, version: i64, failing: &[Failing]) -> Refusal {
    let listed: Vec<String> = failing
        .iter()
        .map(|failing| {
            let issues: Vec<String> = failing
                .issues
                .iter()
                .map(|issue| format!("{}: {}", issue.path, issue.message))
                .collect();
            format!("{} ({})", failing.id, issues.join("; "))
        })
        .collect();
    let rows: Vec<Value> = failing
        .iter()
        .map(|failing| json!({"type": failing.type_name, "id": failing.id, "issues": failing.issues}))
        .collect();
    let mut details = Map::new();
    details.insert("version".into(), Value::from(version));
    details.insert("rows".into(), Value::Array(rows));
    Refusal {
        class: "StoredRowsError".to_owned(),
        details: Some(Box::new(details)),
        ..Refusal::new(
            Code::Conflict,
            format!(
                "type {type_name}: version {version} does not describe {} stored row{}: {}; publish it with discard to delete them",
                failing.len(),
                if failing.len() == 1 { "" } else { "s" },
                listed.join(", ")
            ),
        )
    }
}
