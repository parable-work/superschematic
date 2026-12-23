//! Formulas, own fields a function computes from other own fields of the
//! row (#1312), other formula fields among them (#1313), and from what lies
//! beyond the row (#1315). The config names own fields, each with what its
//! function reads, the function's name and optionally a revision. The core
//! runs no function: a host holding the
//! config's permission reads what is stale (`pending`, an operation of a
//! row, or `staleFormulas`, one of the table as a whole), computes, and
//! settles the values (`settle`) with the basis it read.
//!
//! A formula's value is an own field, typed by the table, so a list filters
//! and sorts on its column. Only `settle` writes it, through
//! [`Cx::update`], so every use's validation and guard judges the value: a
//! caller's create or update that would change a formula field, and another
//! behavior's write of one, is refused at the field (`invalid_instance`,
//! rule `formula`).
//!
//! A field the config marks `overridable` (#1319) takes such a write: a
//! value typed over a formula, as a cell of a spreadsheet takes one. The
//! write holds. The field's `settled` record is then who wrote it and
//! when (`{ overridden: { by, at } }`) and no hash: the field is not
//! stale, `pending` leaves it out, a settle skips it, and a field that
//! reads it reads the value written, as it reads any input. The value and
//! the fact that it is a person's are in the basis, so a value computed
//! before the write is not settled after it. `recompute` gives the field
//! back to its function: the record is dropped, the field is stale, and it
//! holds the value written until a settle computes it anew. The computed
//! `overridden` reads who wrote each such field, by field. An override
//! outlasts a config that no longer marks its field: only `recompute`
//! ends one.
//!
//! The state is three owned fields. `settled` holds, by formula field, the
//! hash it was last settled under and when, and the error when its function
//! failed. A field's hash is over its function's name, its revision, its
//! output (the field's JSON Schema, which the host gives in the type's
//! spec) and the inputs that hold a value; a formula input whose function
//! failed is named in the hash and holds no value. A field is stale while
//! its hash differs from the one it was settled under, or while a formula
//! field it reads is stale: it awaits that field. `hasStale` and `hasError`
//! say whether any field is stale and whether any holds an error; every
//! write of the row keeps them in line, in the write's own command, so a
//! list filters on them and `staleFormulas` reads `hasStale` by index
//! ([`superschematic_rules::ReadRequest::Holding`]). `stale` and `errors`
//! are computed at a read, from the row alone when every input is the
//! row's.
//!
//! The fields are kept in dependency order, each after the fields it reads,
//! ties in the config's order, and a config whose fields read one another in
//! a circle is refused at define with the circle named. `settle` takes one
//! row's values in that order: each value is written, then the hash of
//! every field that reads it is taken again, so a field whose input settled
//! to the value it already held is not stale and the recalculation stops
//! there. A value for a field that still awaits another is skipped. A
//! function that fails settles its field too, with no value and the error,
//! since the same inputs fail the same way; a value the field's type
//! refuses settles so, and so does every field that reads a failed one,
//! which the core settles itself, whatever the host gave for it.
//!
//! A settle presents the basis `pending` gave: the hash of the config's
//! formulas and of every own field they read that is no formula. One that
//! moved since is vetoed `moved`, so a value computed from old inputs is
//! never written. Two hosts that settle one basis write the same values,
//! functions being deterministic, and the second's are skipped as fresh.
//!
//! Beyond the row (#1315), an input is declared, never discovered, so the
//! core knows what a write makes stale before any function runs. A path
//! (`customer.tier`) reads a field of the row a chain of to-one relations
//! reaches. A set, declared under `sets` and read by its name, is the rows
//! of another table that point at the row through a to-one relation, those
//! that meet its `where`: folded to one number (`count`, or the `sum`,
//! `min` or `max` of a field) or handed as the fields it names of each, in
//! key order. A `where` is a [`Condition`] over the rows' own fields, a
//! bare value an `eq`, which the core judges on the rows the link read. Each is in the field's hash and the basis by the
//! name `from` gives it, as an own field is. A set reads at most
//! [`MAX_SET_READ`] rows and hands at most [`MAX_SET_ROWS`]: past that it
//! holds no value, and a field that reads it settles with an error, as one
//! that reads a failed field does.
//!
//! What lies beyond the row is read when the row is: at its write, at
//! `pending`, `settle` and `staleFormulas`, and at a read of the row, where
//! `stale` is judged against the linked rows and the sets as they are
//! ([`Behavior::read_view`]). A write of a row of a set is heard
//! ([`Behavior::listens`], [`Behavior::heard`]) by the row it points at,
//! and pointed at before, whose `hasStale` is judged again, off the
//! writer's command. A write of a row a path reaches flags no row, since
//! the rows that read it are not found from it: `staleFormulas` reads every
//! row of a table whose config has a path, as Derived's does (#650).
//!
//! A path whose relations stay on the type is held to it at define: its
//! field is the type's, is not the field that reads it, and joins the
//! circle check when it is a formula, though the row read is another. What
//! another type holds (a path's later relations and its field, a set's
//! table, link and fields) is the build's to check and the run's: a row, a
//! type or a relation that is not there gives no value and no rows.
//!
//! Held to D103's test, Formulas passes: its state is its own (what each
//! field was settled under), its rules say how that state changes (a moved
//! input makes a field and what reads it stale, a settle in order makes
//! them fresh), and a column computed from other columns recurs across
//! applications (a line's subtotal, a deal's weighted value).
//!
//! configChange: any config may change, since a field whose function,
//! revision or inputs moved has a new hash and is stale at its row's next
//! read. Formulas may be added to a table that has rows and removed from
//! one: it keeps no sub-table, and the formula fields stay the table's own.
//! `hasStale` is written at a row's write, so the rows a config change made
//! stale, and the rows of a table Formulas joined, are found by
//! `staleFormulas` with `all`, which reads every row.

use std::collections::BTreeMap;

use serde_json::{json, Map, Value};
use sha2::{Digest, Sha256};
use superschematic_rules::{
    key_of, Behavior, Change, Condition, ConfigCx, ConfigError, ConfigTarget, Cx, Declaration,
    FieldSpec, GuardRequest, Heard, Hook, Listen, ReadRequest, Refusal, Row, SchemaIssue, SubRow,
    ValidationIssue, Veto, View,
};

use crate::declared;
use crate::derived::{
    constants_of, js_keys, list_issues, output_issues, output_of, params_closed, relation_names,
    stringify, strings, unknown_keys, whole,
};
use crate::paging::{base64url_decode, base64url_encode, DEFAULT_PAGE_SIZE};
use crate::rollups::{number_json, number_of, MAX_ROLLUP_READ};
use crate::schema::{self, Issues};
use crate::values;

/// The behavior's name, as its declaration has it.
pub const NAME: &str = "Formulas";

/// Formulas' declaration, read in place: the copy `make behaviors` writes of
/// the one the compiler registers.
pub const DECLARATION: &str = include_str!("../declarations/Formulas.behavior.json");

/// The owned field of what each formula field was last settled under.
pub const SETTLED: &str = "settled";
/// The computed field of the formula fields that are stale.
pub const STALE: &str = "stale";
/// The computed field of each failed formula field's error.
pub const ERRORS: &str = "errors";
/// The indexed owned field recording whether any formula field is stale.
pub const HAS_STALE: &str = "hasStale";
/// The owned field recording whether any formula field holds an error.
pub const HAS_ERROR: &str = "hasError";

/// The computed field of who wrote each overridden formula field.
pub const OVERRIDDEN: &str = "overridden";

const PENDING: &str = "pending";
const SETTLE: &str = "settle";
const RECOMPUTE: &str = "recompute";
const STALE_FORMULAS: &str = "staleFormulas";

/// The class of the error the core settles a field with when a formula
/// field it reads failed.
const INPUT_CLASS: &str = "input";
/// The class of the error the core settles a field with when its type
/// refuses the value a host computed.
const INVALID_CLASS: &str = "invalid";

// The configSchema's and the paramsSchemas' bounds.
const MAX_FIELDS: usize = 64;
const MAX_FROM: usize = 16;
const MAX_NAME: usize = 64;
const MAX_FUNCTION: usize = 200;
const MAX_SOURCE: usize = 8192;
const MAX_REVISION: usize = 64;
const MAX_LIMIT: i64 = 100;
const MAX_CLASS: usize = 64;
const MAX_MESSAGE: usize = 2000;

/// The most rows a set reads of the table that points at the row, as a
/// rollup reads them: past it the set has no value, and a field that reads
/// it settles with an error.
pub const MAX_SET_READ: usize = MAX_ROLLUP_READ;
/// The most rows a set with no fold hands a function.
pub const MAX_SET_ROWS: usize = 1000;
const MAX_SETS: usize = 16;
const MAX_WHERE: usize = 8;
const MAX_WHERE_IN: usize = 64;
/// The tests a set's `where` takes of a field, which are a [`Condition`]'s
/// (`superschematic_rules::CONDITION_TESTS`), in the order the
/// configSchema's keys sort.
const WHERE_TESTS: [&str; 8] = ["eq", "gt", "gte", "in", "isNull", "lt", "lte", "ne"];
/// The tests among them that order a value against their operand, which
/// is a number or a string: a boolean has no order.
const WHERE_ORDERS: [&str; 4] = ["gt", "gte", "lt", "lte"];
const MAX_SET_FIELDS: usize = 16;
const SET_NAME_PATTERN: &str = "^[A-Za-z_][A-Za-z0-9_]{0,63}$";
const SET_SCHEMA_PATTERN: &str = "^[A-Za-z][A-Za-z0-9_-]{0,127}$";
const FOLDS: [&str; 4] = ["count", "sum", "min", "max"];

const CONFIG_KEYS: [&str; 3] = ["fields", "permission", "sets"];
const FIELD_KEYS: [&str; 5] = ["from", "function", "overridable", "revision", "source"];
const SET_KEYS: [&str; 6] = ["field", "fields", "fold", "link", "schema", "where"];

/// One formula field of a Formulas config.
#[derive(Clone, Debug, PartialEq)]
pub struct FormulaField {
    /// The own field the value is written to.
    pub name: String,
    /// What the function reads, in the config's order: an own field by its
    /// name, a field of a row a to-one relation reaches by its path, a set
    /// by its name.
    pub from: Vec<String>,
    /// The formula fields among `from`, in its order.
    pub reads: Vec<String>,
    /// The paths among `from`, in its order.
    pub linked: Vec<LinkedInput>,
    /// The sets among `from`, in its order.
    pub sets: Vec<String>,
    /// The function's name, which the core only compares; `None` for a
    /// field that gives its source.
    pub function: Option<String>,
    /// The function itself, as JavaScript or TypeScript a host runs (#1314),
    /// which the core only compares; `None` for a field that names one.
    pub source: Option<String>,
    /// The text the author moves when a named function's body changes.
    pub revision: Option<String>,
    /// Whether a caller may write the field over its function (#1319).
    pub overridable: bool,
    /// The field's JSON Schema, as the host gives it: what a value is held
    /// to; `{}` when the host gives none.
    pub output: Value,
    /// The field's IR type's name, which a refusal of its value names.
    pub type_name: String,
}

/// An input a path of to-one relations reaches (#1315): `customer.tier`,
/// the tier of the row the customer relation holds the key of.
#[derive(Clone, Debug, PartialEq)]
pub struct LinkedInput {
    /// The path as `from` gives it, which names the input.
    pub path: String,
    /// The own field that holds the first relation's key.
    pub key_field: String,
    /// The type the first relation points at.
    pub target_type: String,
    /// The relations after the first, each of the type the one before
    /// reaches, by name.
    pub hops: Vec<String>,
    /// The field read of the last row reached.
    pub field: String,
}

/// What a set's rows are folded to.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Fold {
    Count,
    Sum,
    Min,
    Max,
}

impl Fold {
    fn parse(text: &str) -> Option<Fold> {
        match text {
            "count" => Some(Fold::Count),
            "sum" => Some(Fold::Sum),
            "min" => Some(Fold::Min),
            "max" => Some(Fold::Max),
            _ => None,
        }
    }

    fn name(self) -> &'static str {
        match self {
            Fold::Count => "count",
            Fold::Sum => "sum",
            Fold::Min => "min",
            Fold::Max => "max",
        }
    }
}

/// A set (#1315): the rows of another table that point at the row through
/// a to-one relation, those that meet `where`, folded to one number or
/// handed as the fields it names of each.
#[derive(Clone, Debug, PartialEq)]
pub struct FormulaSet {
    /// The set's name, which `from` reads it by.
    pub name: String,
    /// The table whose rows point at the row.
    pub schema: String,
    /// That table's to-one relation to this one, by name.
    pub link: String,
    /// What a row of the set meets, over its own fields: `where`'s tests,
    /// a bare value the `eq` it stands for. Empty for a set of every row
    /// that points here.
    pub condition: Condition,
    /// What the rows are folded to; `None` for a set handed as rows.
    pub fold: Option<Fold>,
    /// The field a sum, a min or a max is taken of.
    pub field: Option<String>,
    /// The fields a set handed as rows gives of each.
    pub fields: Vec<String>,
}

/// Formulas' config.
#[derive(Clone, Debug, PartialEq)]
pub struct FormulasConfig {
    /// The formula fields in dependency order: each after the fields it
    /// reads, ties in the config's order.
    pub fields: Vec<FormulaField>,
    /// The formula fields' names in the config's order, which a publish
    /// lists the fields a config change makes stale in (#1320).
    pub given: Vec<String>,
    /// The sets the fields read, in the config's order.
    pub sets: Vec<FormulaSet>,
    /// The permission a host needs to read what is pending and to settle.
    pub permission: String,
}

impl FormulaField {
    // Whether the field reads beyond its row.
    fn far(&self) -> bool {
        !self.linked.is_empty() || !self.sets.is_empty()
    }

    // computed_by is what a refusal of a caller's write says computes the
    // field.
    fn computed_by(&self) -> String {
        match &self.function {
            Some(function) => format!("the function {function}"),
            None => "its formula's source".to_owned(),
        }
    }
}

impl FormulasConfig {
    /// The formula field of a name; `None` when the config has none.
    pub fn field(&self, name: &str) -> Option<&FormulaField> {
        self.fields.iter().find(|field| field.name == name)
    }

    /// The set of a name; `None` when the config has none.
    pub fn set(&self, name: &str) -> Option<&FormulaSet> {
        self.sets.iter().find(|set| set.name == name)
    }

    /// Whether any field reads a row a relation reaches.
    pub fn has_linked(&self) -> bool {
        self.fields.iter().any(|field| !field.linked.is_empty())
    }

    /// Whether any field reads beyond its row: a linked row or a set.
    pub fn has_far(&self) -> bool {
        self.fields.iter().any(FormulaField::far)
    }

    /// Reads a config held to the declaration's configSchema, in the schema
    /// loader's words, and to the type: every formula field an own field of
    /// the type that no behavior anchors, Constants does not keep and the
    /// type does not require, each input an own field other than the field
    /// itself, a path of to-one relations from the type, or a set the
    /// config declares, each set folded or handed as fields and read by
    /// some field, and no fields that read one another in a circle. What
    /// another type holds (a path's later relations and its field, a set's
    /// table, link and fields) is the build's to check and the run's: a
    /// type's define check sees its own spec alone.
    pub fn parse(raw: &Value, target: &ConfigTarget<'_>) -> Result<FormulasConfig, ConfigError> {
        let issues = config_issues(raw);
        if !issues.is_empty() {
            return Err(ConfigError::Schema(issues.into_issues()));
        }
        let empty = Map::new();
        let given = raw
            .get("fields")
            .and_then(Value::as_object)
            .unwrap_or(&empty);
        let own = target.fields();
        let kept = constants_of(target);
        let type_name = target.type_name();
        let sets = sets_of(raw, type_name, own)?;
        let mut fields = Vec::new();
        // The formula fields of the type a path reads on another of its
        // rows, by the field that reads them: an edge of the circle check
        // and of no order, since the row read is not the row computed.
        let mut across: Vec<(String, String)> = Vec::new();
        for name in js_keys(given) {
            let entry = &given[name];
            let Some(spec) = own.iter().find(|field| field.name == name) else {
                return Err(format!("fields: {type_name} has no field {name}").into());
            };
            if let Some(anchored) = target.uses().iter().find(|used| used.field() == Some(name)) {
                return Err(format!(
                    "fields: {name} is {}'s field, which only its operations change",
                    anchored.behavior
                )
                .into());
            }
            if kept.iter().any(|kept| kept == name) {
                return Err(format!(
                    "fields: {name} is a field Constants keeps, which no function may write after the create"
                )
                .into());
            }
            let output = output_of(spec);
            if !admits_null(&output) {
                return Err(format!(
                    "fields: {name} is required, and a formula's field holds no value until its function is settled"
                )
                .into());
            }
            let named = |member: &str| entry.get(member).and_then(Value::as_str).map(str::to_owned);
            let (function, source) = (named("function"), named("source"));
            match (&function, &source) {
                (None, None) => {
                    return Err(
                        format!("fields: {name} names no function and gives no source").into(),
                    );
                }
                (Some(_), Some(_)) => {
                    return Err(format!(
                        "fields: {name} names a function and gives a source: a formula has one or the other"
                    )
                    .into());
                }
                _ => {}
            }
            let from = strings(entry.get("from"));
            let mut linked = Vec::new();
            let mut read_sets = Vec::new();
            for input in &from {
                if input.contains('.') {
                    let (path, formula) = linked_input(type_name, own, given, name, input)?;
                    if let Some(formula) = formula {
                        across.push((name.to_owned(), formula));
                    }
                    linked.push(path);
                    continue;
                }
                if input == name {
                    return Err(format!("fields: {name} reads itself").into());
                }
                if sets.iter().any(|set| &set.name == input) {
                    read_sets.push(input.clone());
                    continue;
                }
                if !own.iter().any(|field| &field.name == input) {
                    return Err(format!(
                        "fields: {name} reads {input}, which {type_name} does not have"
                    )
                    .into());
                }
            }
            let reads = from
                .iter()
                .filter(|input| given.contains_key(input.as_str()))
                .cloned()
                .collect();
            fields.push(FormulaField {
                name: name.to_owned(),
                from,
                reads,
                linked,
                sets: read_sets,
                function,
                source,
                revision: named("revision"),
                overridable: entry.get("overridable") == Some(&Value::Bool(true)),
                output,
                type_name: spec.type_name.clone(),
            });
        }
        if let Some(unread) = sets
            .iter()
            .find(|set| !fields.iter().any(|field| field.sets.contains(&set.name)))
        {
            return Err(format!("sets: {} is read by no formula", unread.name).into());
        }
        if !across.is_empty() {
            // The circle check alone reads the fields with what they read
            // on other rows of the type.
            let mut with_across = fields.clone();
            for (name, formula) in &across {
                if let Some(field) = with_across.iter_mut().find(|field| &field.name == name) {
                    if !field.reads.contains(formula) {
                        field.reads.push(formula.clone());
                    }
                }
            }
            ordered(with_across)?;
        }
        Ok(FormulasConfig {
            given: fields.iter().map(|field| field.name.clone()).collect(),
            fields: ordered(fields)?,
            sets,
            permission: text(raw, "permission"),
        })
    }
}

// linked_input reads one path of a field's from: relations of to-one rows,
// then a field. The first relation is the type's own. While the relations
// stay on the type, each is held to it, and so is the field: one that is
// the reading field itself is refused, and one that is a formula of the
// type is given back, for the circle check. What another type holds is not
// seen here.
fn linked_input(
    type_name: &str,
    own: &[FieldSpec],
    given: &Map<String, Value>,
    name: &str,
    input: &str,
) -> Result<(LinkedInput, Option<String>), ConfigError> {
    let segments: Vec<&str> = input.split('.').collect();
    if segments.iter().any(|segment| segment.is_empty()) {
        return Err(format!(
            "fields: {name} reads {input}, which is no path of to-one relations to a field"
        )
        .into());
    }
    let (leaf, relations) = segments.split_last().unwrap_or((&"", &[]));
    let related = |hop: &str| {
        own.iter().find(|field| {
            field
                .relation
                .as_ref()
                .is_some_and(|relation| relation.name == hop)
        })
    };
    let no_relation = |hop: &str| -> ConfigError {
        format!(
            "fields: {name} reads {input}: {hop} is not a to-one relation of {type_name} (its relations: {})",
            relation_names(own)
        )
        .into()
    };
    let first = related(relations[0]).ok_or_else(|| no_relation(relations[0]))?;
    let target_of = |field: &FieldSpec| {
        field
            .relation
            .as_ref()
            .map(|relation| relation.type_name.clone())
            .unwrap_or_default()
    };
    let target_type = target_of(first);
    let mut at = target_type.clone();
    for hop in &relations[1..] {
        if at != type_name {
            break;
        }
        at = target_of(related(hop).ok_or_else(|| no_relation(hop))?);
    }
    let mut formula = None;
    if at == type_name {
        if *leaf == name {
            return Err(format!(
                "fields: {name} reads {input}, which is the field itself on another {type_name}"
            )
            .into());
        }
        if !own.iter().any(|field| field.name == *leaf) {
            return Err(
                format!("fields: {name} reads {input}: {type_name} has no field {leaf}").into(),
            );
        }
        if given.contains_key(*leaf) {
            formula = Some((*leaf).to_owned());
        }
    }
    Ok((
        LinkedInput {
            path: input.to_owned(),
            key_field: first.name.clone(),
            target_type,
            hops: relations[1..].iter().map(|hop| (*hop).to_owned()).collect(),
            field: (*leaf).to_owned(),
        },
        formula,
    ))
}

// sets_of reads the config's sets, in its order, each held to what the
// schema cannot say: a name no own field has, and a fold of a field or the
// fields of its rows, never both and never neither.
fn sets_of(
    raw: &Value,
    type_name: &str,
    own: &[FieldSpec],
) -> Result<Vec<FormulaSet>, ConfigError> {
    let empty = Map::new();
    let given = raw.get("sets").and_then(Value::as_object).unwrap_or(&empty);
    let mut sets = Vec::new();
    for name in js_keys(given) {
        let entry = &given[name];
        if own.iter().any(|field| field.name == name) {
            return Err(format!(
                "sets: {name} is a field of {type_name} too, and an input's name is one or the other"
            )
            .into());
        }
        let fold = entry
            .get("fold")
            .and_then(Value::as_str)
            .and_then(Fold::parse);
        let field = entry
            .get("field")
            .and_then(Value::as_str)
            .map(str::to_owned);
        let fields = strings(entry.get("fields"));
        match (fold, &field, fields.is_empty()) {
            (None, None, true) => {
                return Err(format!(
                    "sets: {name} gives no fold and no fields: a set is folded to one number or handed as the fields it names of each row"
                )
                .into());
            }
            (None, Some(field), _) => {
                return Err(format!(
                    "sets: {name} names the field {field} and no fold to take of it"
                )
                .into());
            }
            (Some(_), _, false) => {
                return Err(format!(
                    "sets: {name} gives a fold and fields: a set is folded to one number or handed as the fields it names of each row"
                )
                .into());
            }
            (Some(Fold::Count), Some(field), _) => {
                return Err(format!(
                    "sets: {name} counts its rows, and names the field {field}, which a count does not read"
                )
                .into());
            }
            (Some(fold), None, _) if fold != Fold::Count => {
                return Err(format!("sets: {name} takes the {} of no field", fold.name()).into());
            }
            _ => {}
        }
        let condition = where_of(entry.get("where"));
        sets.push(FormulaSet {
            name: name.to_owned(),
            schema: text(entry, "schema"),
            link: text(entry, "link"),
            condition,
            fold,
            field,
            fields,
        });
    }
    Ok(sets)
}

// where_of reads a set's where as the condition its rows meet: each member
// a field with its tests, a bare value the eq it stands for.
fn where_of(given: Option<&Value>) -> Condition {
    let mut condition = Condition::new();
    for (field, held) in given.and_then(Value::as_object).into_iter().flatten() {
        match held.as_object() {
            Some(tests) => {
                for (test, operand) in tests {
                    condition = condition.test(field, test, operand.clone());
                }
            }
            None => condition = condition.test(field, "eq", held.clone()),
        }
    }
    condition
}

// admits_null says whether a field's JSON Schema lets it hold no value: one
// that gives no type, or lists null among its types. A host that gives no
// schema says nothing of it.
fn admits_null(output: &Value) -> bool {
    match output.get("type") {
        None => true,
        Some(Value::String(one)) => one == "null",
        Some(Value::Array(many)) => many.iter().any(|kind| kind == "null"),
        Some(_) => true,
    }
}

// ordered puts the fields in dependency order: at each step the first
// field, in the config's order, whose formula inputs are all placed. When
// none is, the fields left read one another in a circle, which it names.
fn ordered(mut left: Vec<FormulaField>) -> Result<Vec<FormulaField>, ConfigError> {
    let mut placed: Vec<FormulaField> = Vec::with_capacity(left.len());
    while !left.is_empty() {
        let next = left.iter().position(|field| {
            field
                .reads
                .iter()
                .all(|input| placed.iter().any(|placed| &placed.name == input))
        });
        match next {
            Some(index) => placed.push(left.remove(index)),
            None => return Err(circle(&left).into()),
        }
    }
    Ok(placed)
}

// circle names a circle among fields none of which can be placed: from the
// first, it follows each field's first unplaced input until one repeats.
fn circle(left: &[FormulaField]) -> String {
    let unplaced = |name: &str| left.iter().find(|field| field.name == name);
    let mut path: Vec<&str> = Vec::new();
    let mut at = &left[0];
    loop {
        if let Some(start) = path.iter().position(|name| *name == at.name) {
            let mut ring: Vec<&str> = path[start..].to_vec();
            ring.push(&at.name);
            return format!(
                "fields: {}: formulas that read one another in a circle have no order to compute in",
                ring.join(" reads ")
            );
        }
        path.push(&at.name);
        // Every field left has an input left: one with none would be placed.
        let Some(next) = at.reads.iter().find_map(|input| unplaced(input)) else {
            return format!("fields: {} cannot be ordered", at.name);
        };
        at = next;
    }
}

/// Formulas: own fields a host's function computes.
#[derive(Clone, Copy, Debug, Default)]
pub struct Formulas;

impl Behavior for Formulas {
    type Config = FormulasConfig;

    // The declaration file names the owned fields, the computed stale and
    // errors, and the operations.
    fn declaration(&self) -> Declaration {
        declared::declaration(DECLARATION)
    }

    fn parse_config(
        &self,
        raw: &Value,
        target: &ConfigTarget<'_>,
    ) -> Result<FormulasConfig, ConfigError> {
        FormulasConfig::parse(raw, target)
    }

    // See the module's header: any config may change, and the behavior may
    // join and leave a table with rows.
    fn config_change(
        &self,
        _cx: &ConfigCx<'_>,
        _before: Option<&FormulasConfig>,
        _after: Option<&FormulasConfig>,
    ) -> Hook<Option<String>> {
        Ok(None)
    }

    // The fields the new config adds or gives another formula (#1320): one
    // the old config lacks, and one whose entry differs in what it reads,
    // its function, its source, its revision or whether it is overridable,
    // in the config's order. Each has a new hash on every row, or had none.
    // A field that reads one of them awaits it at its row's next read, and
    // is not listed: the list is what the author changed.
    fn config_stale(&self, before: Option<&FormulasConfig>, after: &FormulasConfig) -> Vec<String> {
        let same = |was: &FormulaField, now: &FormulaField| {
            was.from == now.from
                && was.function == now.function
                && was.source == now.source
                && was.revision == now.revision
                && was.overridable == now.overridable
        };
        after
            .given
            .iter()
            .filter(|name| {
                let was = before.and_then(|config| config.field(name));
                let now = after.field(name);
                !matches!((was, now), (Some(was), Some(now)) if same(was, now))
            })
            .cloned()
            .collect()
    }

    fn check_params(
        &self,
        _config: &FormulasConfig,
        operation: &str,
        params: &Value,
    ) -> Vec<SchemaIssue> {
        params_issues(operation, params).into_issues()
    }

    fn initialize(&self, cx: &Cx<'_, FormulasConfig>, _params: &Value) -> Hook<()> {
        cx.set(SETTLED, Value::Object(Map::new()))?;
        cx.set(HAS_STALE, false)?;
        cx.set(HAS_ERROR, false)
    }

    // A formula field is its function's: a create that gives one a value,
    // and an update that would change one, is refused at the field unless
    // the use's own settle wrote it or the config marks the field
    // overridable, whose write after_change records.
    fn guard(
        &self,
        view: &View<'_, FormulasConfig>,
        request: &GuardRequest<'_>,
    ) -> Hook<Option<Veto>> {
        let config = view.config();
        let written: Vec<&FormulaField> = match request {
            GuardRequest::Create { own, .. } => config
                .fields
                .iter()
                .filter(|field| !field.overridable && values::held(own, &field.name))
                .collect(),
            GuardRequest::Update { patch, writer, .. } if *writer != Some(view.use_id()) => {
                changed(view, patch)
            }
            // A restore's patch is a caller's update (#1360).
            GuardRequest::Restore { patch, .. } => changed(view, patch),
            _ => return Ok(None),
        };
        if written.is_empty() {
            return Ok(None);
        }
        let issues = written
            .into_iter()
            .map(|field| {
                ValidationIssue::new(
                    &field.name,
                    "formula",
                    format!(
                        "{} is computed by {}: only {NAME}' {SETTLE} writes it",
                        field.name,
                        field.computed_by()
                    ),
                )
            })
            .collect();
        Err(Refusal::invalid_instance(view.type_name(), issues).into())
    }

    // Each set hears the writes of the rows that point here through its
    // link, each table and link once, in the config's order.
    fn listens(&self, config: &FormulasConfig) -> Vec<Listen> {
        let mut listens: Vec<Listen> = Vec::new();
        for set in &config.sets {
            let listen = Listen::new(&set.schema, &set.link);
            if !listens.contains(&listen) {
                listens.push(listen);
            }
        }
        listens
    }

    // A write of a row of a set's table that points here, or pointed here,
    // may have moved what the set holds: hasStale is judged again.
    fn heard(&self, cx: &Cx<'_, FormulasConfig>, heard: &Heard<'_>) -> Hook<()> {
        let Heard::Linked {
            type_name, link, ..
        } = heard
        else {
            return Ok(());
        };
        let reads = cx
            .config()
            .sets
            .iter()
            .any(|set| set.schema == *type_name && set.link == *link);
        if reads {
            sync(cx)?;
        }
        Ok(())
    }

    fn operation(&self, cx: &Cx<'_, FormulasConfig>, name: &str, params: &Value) -> Hook<Value> {
        match name {
            PENDING => pending(cx),
            SETTLE => settle(cx, params),
            RECOMPUTE => recompute(cx, params),
            STALE_FORMULAS => stale_formulas(cx, params),
            _ => Err(cx.defect(format!("{name} is not an operation of {NAME}"))),
        }
    }

    // Every write of the row keeps hasStale and hasError in line with what
    // its formulas read and what they were settled under, and records the
    // override of an overridable field a caller or another behavior wrote.
    fn after_change(&self, cx: &Cx<'_, FormulasConfig>, change: &Change<'_>) -> Hook<()> {
        if change.removes() {
            return Ok(());
        }
        record_overrides(cx, change)?;
        sync(cx)
    }

    // stale and errors, from the row alone: a field that reads beyond its
    // row is judged by read_view, which reads there. Formulas has no value
    // field, so a use of it is on its type and its id is its name.
    fn read_fields(
        &self,
        config: &FormulasConfig,
        row: &Row,
        _tables: &BTreeMap<String, Vec<SubRow>>,
    ) -> Map<String, Value> {
        let settled = settled_of(row.owned(NAME, SETTLED));
        let seen = Seen::near(config, row.own.clone());
        let mut fields = Map::new();
        fields.insert(STALE.into(), stale_json(&plan(config, &seen, &settled)));
        fields.insert(ERRORS.into(), Value::Object(errors_of(config, &settled)));
        fields.insert(
            OVERRIDDEN.into(),
            Value::Object(overridden_of(config, &settled)),
        );
        fields
    }

    // stale again, for a config that reads beyond the row, against what the
    // linked rows and the sets hold at the read.
    fn read_view(&self, view: &View<'_, FormulasConfig>) -> Hook<Map<String, Value>> {
        let config = view.config();
        let mut fields = Map::new();
        if !config.has_far() {
            return Ok(fields);
        }
        let seen = seen(view, view.own(), view.key())?;
        let settled = settled_of(view.get(SETTLED).as_ref());
        fields.insert(STALE.into(), stale_json(&plan(config, &seen, &settled)));
        Ok(fields)
    }
}

// changed are the formula fields no caller may write that a patch of the
// row's own fields would change.
fn changed<'c>(
    view: &View<'c, FormulasConfig>,
    patch: &Map<String, Value>,
) -> Vec<&'c FormulaField> {
    let before = view.own();
    view.config()
        .fields
        .iter()
        .filter(|field| {
            !field.overridable
                && patch
                    .get(&field.name)
                    .is_some_and(|value| !values::equal(before.get(&field.name), Some(value)))
        })
        .collect()
}

// record_overrides records, for each overridable field a write changed
// that was not the use's own, who wrote it and when: the field's settled
// record is then the override alone. A create that gives a field no value
// overrides nothing.
fn record_overrides(cx: &Cx<'_, FormulasConfig>, change: &Change<'_>) -> Hook<()> {
    let config = cx.config();
    if !config.fields.iter().any(|field| field.overridable) {
        return Ok(());
    }
    let empty = Map::new();
    let (before, create): (&Map<String, Value>, bool) = match change {
        Change::Create => (&empty, true),
        Change::Update { before, .. } | Change::Restore { before } => (before, false),
        Change::Operation {
            before: Some(before),
            ..
        } => (before, false),
        _ => return Ok(()),
    };
    let subject = cx.caller().subject.clone();
    // Who wrote a field: the caller, or for an operation the behavior
    // whose handler wrote it last, the operation's use when none is named.
    let writer = |field: &str| -> String {
        match change {
            Change::Operation {
                use_id,
                attribution,
                ..
            } => attribution
                .and_then(|attribution| attribution.get(field))
                .and_then(|entry| entry.get("behavior"))
                .and_then(Value::as_str)
                .map_or_else(|| (*use_id).to_owned(), str::to_owned),
            _ => subject.clone(),
        }
    };
    let own = cx.own();
    let mut settled = settled_of(cx.get(SETTLED).as_ref());
    let mut moved = false;
    for field in config.fields.iter().filter(|field| field.overridable) {
        let name = field.name.as_str();
        let written = !values::equal(before.get(name), own.get(name))
            && !(create && !values::held(&own, name));
        if !written {
            continue;
        }
        let by = writer(name);
        if by == NAME || by == cx.use_id() {
            continue;
        }
        settled.insert(
            name.to_owned(),
            json!({"overridden": {"by": by, "at": cx.now()}}),
        );
        moved = true;
    }
    if moved {
        cx.set(SETTLED, Value::Object(settled))?;
    }
    Ok(())
}

// sync keeps a row's hasStale and hasError in line with what its formulas
// read now and what they were settled under.
fn sync(cx: &Cx<'_, FormulasConfig>) -> Hook<()> {
    let config = cx.config();
    let seen = seen(cx, cx.own(), cx.key())?;
    let settled = settled_of(cx.get(SETTLED).as_ref());
    let has_stale = !plan(config, &seen, &settled).is_empty();
    let has_error = config
        .fields
        .iter()
        .any(|field| error_in(&settled, &field.name).is_some());
    if cx.get(HAS_STALE) != Some(Value::Bool(has_stale)) {
        cx.set(HAS_STALE, has_stale)?;
    }
    if cx.get(HAS_ERROR) != Some(Value::Bool(has_error)) {
        cx.set(HAS_ERROR, has_error)?;
    }
    Ok(())
}

fn stale_json(pending: &[Pending<'_>]) -> Value {
    pending
        .iter()
        .map(|pending| Value::from(pending.field.name.as_str()))
        .collect()
}

/// What a row's formulas read, by the name `from` gives each: its own
/// fields, the fields its paths reach and its sets' values. It reads as the
/// map of them.
#[derive(Clone, Debug, Default, PartialEq)]
struct Seen {
    values: Map<String, Value>,
    /// The sets past their bound, which hold no value.
    over: Vec<String>,
    /// Whether what lies beyond the row was read. While it was not, a field
    /// that reads there is not judged.
    far: bool,
}

impl Seen {
    // near is a row's own fields alone, with nothing beyond the row read.
    fn near(config: &FormulasConfig, own: Map<String, Value>) -> Seen {
        Seen {
            values: own,
            over: Vec::new(),
            far: !config.has_far(),
        }
    }
}

impl std::ops::Deref for Seen {
    type Target = Map<String, Value>;

    fn deref(&self) -> &Map<String, Value> {
        &self.values
    }
}

impl std::ops::DerefMut for Seen {
    fn deref_mut(&mut self) -> &mut Map<String, Value> {
        &mut self.values
    }
}

// seen reads what the formulas of a row of the view's type read: its own
// fields, as given, and for a config that reads beyond the row each path's
// field and each set's value, by the row's key.
fn seen(view: &View<'_, FormulasConfig>, own: Map<String, Value>, key: Option<&str>) -> Hook<Seen> {
    let config = view.config();
    let mut seen = Seen::near(config, own);
    if seen.far {
        return Ok(seen);
    }
    seen.far = true;
    for linked in config.fields.iter().flat_map(|field| &field.linked) {
        if seen.values.contains_key(&linked.path) {
            continue;
        }
        if let Some(value) = linked_value(view, &seen.values, linked)? {
            seen.values.insert(linked.path.clone(), value);
        }
    }
    for set in &config.sets {
        match set_value(view, set, key)? {
            None => seen.over.push(set.name.clone()),
            Some(Some(value)) => {
                seen.values.insert(set.name.clone(), value);
            }
            Some(None) => {}
        }
    }
    Ok(seen)
}

// linked_value follows a path from a row's own fields to the field of the
// last row it reaches; None when a key along it is not held, a row or a
// type is not there, or the field holds no value.
fn linked_value(
    view: &View<'_, FormulasConfig>,
    own: &Map<String, Value>,
    linked: &LinkedInput,
) -> Hook<Option<Value>> {
    let Some(mut key) = own.get(&linked.key_field).and_then(key_of) else {
        return Ok(None);
    };
    let mut at = linked.target_type.clone();
    let Some(mut row) = view.row_of(&at, &key)? else {
        return Ok(None);
    };
    for hop in &linked.hops {
        let Some(spec) = view.read_spec(&at)? else {
            return Ok(None);
        };
        let Some(field) = spec.relation(hop) else {
            return Ok(None);
        };
        let Some(relation) = &field.relation else {
            return Ok(None);
        };
        let Some(next) = row.own.get(&field.name).and_then(key_of) else {
            return Ok(None);
        };
        at = relation.type_name.clone();
        key = next;
        let Some(reached) = view.row_of(&at, &key)? else {
            return Ok(None);
        };
        row = reached;
    }
    Ok(values::held(&row.own, &linked.field).then(|| row.own[linked.field.as_str()].clone()))
}

// set_value reads a set of the row of a key: the rows of its table that
// point at the row through its link, a page at a time, those that meet its
// where, folded or as the fields it names of each, in key order.
// None past the bound: more than MAX_SET_READ rows read, or more than
// MAX_SET_ROWS handed as rows. Some(None) for a min or a max of no number.
// A table no spec names, and a link that does not point at this type, hold
// no row.
fn set_value(
    view: &View<'_, FormulasConfig>,
    set: &FormulaSet,
    key: Option<&str>,
) -> Hook<Option<Option<Value>>> {
    let mut numbers: Vec<f64> = Vec::new();
    let mut rows: Vec<Value> = Vec::new();
    let mut count = 0_usize;
    let field = match view.read_spec(&set.schema)? {
        Some(linking) => linking
            .relation(&set.link)
            .filter(|field| {
                field
                    .relation
                    .as_ref()
                    .is_some_and(|relation| relation.type_name == view.type_name())
            })
            .map(|field| field.name.clone()),
        None => None,
    };
    if let (Some(field), Some(key)) = (field, key) {
        let mut read = 0_usize;
        let mut after: Option<String> = None;
        loop {
            let page = view.read_linked(&set.schema, &field, key, after.as_deref())?;
            read += page.rows.len();
            if read > MAX_SET_READ {
                return Ok(None);
            }
            for keyed in &page.rows {
                let own = &keyed.row.own;
                if !set.condition.holds_own(own) {
                    continue;
                }
                count += 1;
                match (&set.fold, &set.field) {
                    (Some(_), Some(field)) => numbers.extend(own.get(field).and_then(number_of)),
                    (Some(_), None) => {}
                    (None, _) => {
                        if count > MAX_SET_ROWS {
                            return Ok(None);
                        }
                        rows.push(Value::Object(
                            set.fields
                                .iter()
                                .filter(|field| values::held(own, field))
                                .map(|field| (field.clone(), own[field.as_str()].clone()))
                                .collect(),
                        ));
                    }
                }
            }
            match (page.more, page.rows.last()) {
                (true, Some(last)) => after = Some(last.key.clone()),
                _ => break,
            }
        }
    }
    Ok(Some(match set.fold {
        None => Some(Value::Array(rows)),
        Some(Fold::Count) => Some(Value::from(count)),
        Some(Fold::Sum) => Some(number_json(numbers.iter().sum())),
        Some(Fold::Min) => numbers.iter().copied().reduce(f64::min).map(number_json),
        Some(Fold::Max) => numbers.iter().copied().reduce(f64::max).map(number_json),
    }))
}

// prefetch asks the host at once for what the formulas of several rows of
// the view's type read first beyond them: each path's first row, the specs
// its later relations and the sets are read through, then each set's first
// page. What a later relation reaches is read as it is followed.
fn prefetch(view: &View<'_, FormulasConfig>, rows: &[(&str, &Map<String, Value>)]) -> Hook<()> {
    let config = view.config();
    if !config.has_far() || rows.is_empty() {
        return Ok(());
    }
    let own_type = view.type_name();
    let mut reads: Vec<ReadRequest> = Vec::new();
    let mut push = |read: ReadRequest| {
        if !reads.contains(&read) {
            reads.push(read);
        }
    };
    for linked in config.fields.iter().flat_map(|field| &field.linked) {
        if !linked.hops.is_empty() && linked.target_type != own_type {
            push(ReadRequest::spec(&linked.target_type));
        }
        for (_, own) in rows {
            if let Some(key) = own.get(&linked.key_field).and_then(key_of) {
                push(ReadRequest::row(&linked.target_type, &key));
            }
        }
    }
    for set in config.sets.iter().filter(|set| set.schema != own_type) {
        push(ReadRequest::spec(&set.schema));
    }
    if !reads.is_empty() {
        view.read_many(&reads)?;
    }
    let mut pages: Vec<ReadRequest> = Vec::new();
    for set in &config.sets {
        let Some(linking) = view.read_spec(&set.schema)? else {
            continue;
        };
        let Some(field) = linking.relation(&set.link) else {
            continue;
        };
        for (key, _) in rows {
            pages.push(ReadRequest::linked(&set.schema, &field.name, *key, None));
        }
    }
    if !pages.is_empty() {
        view.read_many(&pages)?;
    }
    Ok(())
}

// settled_of is a row's settled field as an object by formula field; a row
// written before the table composed Formulas has none.
fn settled_of(value: Option<&Value>) -> Map<String, Value> {
    value
        .and_then(Value::as_object)
        .cloned()
        .unwrap_or_default()
}

// hash_in is the hash a field was last settled under; None before the
// first.
fn hash_in<'s>(settled: &'s Map<String, Value>, name: &str) -> Option<&'s str> {
    settled
        .get(name)
        .and_then(|entry| entry.get("hash"))
        .and_then(Value::as_str)
}

// error_in is the error a field was last settled with; None for a field
// that holds a value, and before the first settle.
fn error_in<'s>(settled: &'s Map<String, Value>, name: &str) -> Option<&'s Value> {
    settled
        .get(name)
        .and_then(|entry| entry.get("error"))
        .filter(|error| !error.is_null())
}

// override_in is who wrote a field over its function, and when; None for a
// field its function computes.
fn override_in<'s>(settled: &'s Map<String, Value>, name: &str) -> Option<&'s Value> {
    settled
        .get(name)
        .and_then(|entry| entry.get("overridden"))
        .filter(|overridden| overridden.is_object())
}

// overridden_of is each overridden formula field's override, in dependency
// order.
fn overridden_of(config: &FormulasConfig, settled: &Map<String, Value>) -> Map<String, Value> {
    config
        .fields
        .iter()
        .filter_map(|field| {
            override_in(settled, &field.name).map(|by| (field.name.clone(), by.clone()))
        })
        .collect()
}

// errors_of is each failed formula field's error, in dependency order.
fn errors_of(config: &FormulasConfig, settled: &Map<String, Value>) -> Map<String, Value> {
    config
        .fields
        .iter()
        .filter_map(|field| {
            error_in(settled, &field.name).map(|error| (field.name.clone(), error.clone()))
        })
        .collect()
}

// inputs_of is the inputs of a field that hold a value, in its from's
// order, and the inputs that gave none: the formula fields among them whose
// function failed, and the sets past their bound.
fn inputs_of<'c>(
    field: &'c FormulaField,
    seen: &Seen,
    settled: &Map<String, Value>,
) -> (Map<String, Value>, Vec<&'c str>) {
    let mut inputs = Map::new();
    let mut failed = Vec::new();
    for name in &field.from {
        if gave_none(field, name, seen, settled) {
            failed.push(name.as_str());
        } else if values::held(seen, name) {
            inputs.insert(name.clone(), seen[name.as_str()].clone());
        }
    }
    (inputs, failed)
}

// gave_none says whether an input of a field gave no value to compute
// with: a formula field whose function failed, or a set past its bound.
fn gave_none(
    field: &FormulaField,
    name: &String,
    seen: &Seen,
    settled: &Map<String, Value>,
) -> bool {
    (field.reads.contains(name) && error_in(settled, name).is_some()) || seen.over.contains(name)
}

// hash_of is the hash a field is settled under: the SHA-256 of its
// function, its revision, its output, the inputs that hold a value, the
// inputs that gave none and its source when it gives one, as
// JSON.stringify writes them.
fn hash_of(field: &FormulaField, seen: &Seen, settled: &Map<String, Value>) -> String {
    let (inputs, failed) = inputs_of(field, seen, settled);
    let mut hashed = vec![
        json!(field.function),
        json!(field.revision),
        field.output.clone(),
        Value::Object(inputs),
        json!(failed),
    ];
    // A source is the hash's last member, so a field that names a function
    // hashes as it did before a source could be given.
    if let Some(source) = &field.source {
        hashed.push(Value::from(source.as_str()));
    }
    sha256(&stringify(&Value::Array(hashed)))
}

fn sha256(text: &str) -> String {
    let digest = Sha256::digest(text.as_bytes());
    digest.iter().map(|byte| format!("{byte:02x}")).collect()
}

// basis is what a settle presents: the hash of every formula of the config
// and of every input one reads that is no formula, with the sets past their
// bound when there are any, and with the overridden fields and the values
// written to them when there are any, which are inputs a person gave. It
// moves when the config or any such input moves, which is when a value
// computed before is no longer the function's.
fn basis(config: &FormulasConfig, seen: &Seen, settled: &Map<String, Value>) -> String {
    let formulas: Vec<Value> = config
        .fields
        .iter()
        .map(|field| {
            let mut formula = vec![
                json!(field.name),
                json!(field.function),
                json!(field.revision),
                field.output.clone(),
                json!(field.from),
            ];
            if let Some(source) = &field.source {
                formula.push(Value::from(source.as_str()));
            }
            Value::Array(formula)
        })
        .collect();
    let mut read = Map::new();
    for field in &config.fields {
        for name in &field.from {
            if config.field(name).is_none() && values::held(seen, name) && !read.contains_key(name)
            {
                read.insert(name.clone(), seen[name.as_str()].clone());
            }
        }
    }
    // A config with no set hashes as it did before a set could be read.
    let mut hashed = vec![Value::Array(formulas), Value::Object(read)];
    if !seen.over.is_empty() {
        hashed.push(json!(seen.over));
    }
    // A row with no override hashes as it did before a field could be
    // overridden.
    let written: Map<String, Value> = config
        .fields
        .iter()
        .filter(|field| override_in(settled, &field.name).is_some())
        .map(|field| {
            let value = seen.get(&field.name).cloned().unwrap_or(Value::Null);
            (field.name.clone(), value)
        })
        .collect();
    if !written.is_empty() {
        hashed.push(json!({ "overridden": written }));
    }
    sha256(&stringify(&Value::Array(hashed)))
}

/// One stale formula field of a row.
struct Pending<'c> {
    field: &'c FormulaField,
    /// The formula fields it reads that are stale too.
    awaits: Vec<&'c str>,
    /// The inputs that gave it no value: the formula fields it reads that
    /// are settled with an error, and the sets past their bound.
    failed: Vec<&'c str>,
}

// plan is the row's stale formula fields in dependency order: one whose
// hash differs from the one it was settled under, and one that reads a
// stale field. While what lies beyond the row was not read, a field that
// reads there is stale only by a field it awaits.
fn plan<'c>(
    config: &'c FormulasConfig,
    seen: &Seen,
    settled: &Map<String, Value>,
) -> Vec<Pending<'c>> {
    let mut out: Vec<Pending<'c>> = Vec::new();
    for field in &config.fields {
        // A field a caller wrote over its function is that caller's: it is
        // never stale, and what reads it awaits nothing of it.
        if override_in(settled, &field.name).is_some() {
            continue;
        }
        let awaits: Vec<&str> = field
            .reads
            .iter()
            .map(String::as_str)
            .filter(|input| out.iter().any(|pending| pending.field.name == *input))
            .collect();
        let judged = seen.far || !field.far();
        let moved =
            judged && hash_in(settled, &field.name) != Some(hash_of(field, seen, settled).as_str());
        if !moved && awaits.is_empty() {
            continue;
        }
        let failed = field
            .from
            .iter()
            .filter(|input| {
                !awaits.contains(&input.as_str()) && gave_none(field, input, seen, settled)
            })
            .map(String::as_str)
            .collect();
        out.push(Pending {
            field,
            awaits,
            failed,
        });
    }
    out
}

// item_json is one stale field as pending and staleFormulas list it.
fn item_json(pending: &Pending<'_>, seen: &Seen) -> Value {
    let field = pending.field;
    let inputs: Map<String, Value> = field
        .from
        .iter()
        .filter(|name| !pending.failed.contains(&name.as_str()) && values::held(seen, name))
        .map(|name| (name.clone(), seen[name.as_str()].clone()))
        .collect();
    let mut item = Map::new();
    item.insert("field".into(), Value::from(field.name.as_str()));
    if let Some(function) = &field.function {
        item.insert("function".into(), Value::from(function.as_str()));
    }
    if let Some(source) = &field.source {
        item.insert("source".into(), Value::from(source.as_str()));
    }
    if let Some(revision) = &field.revision {
        item.insert("revision".into(), Value::from(revision.as_str()));
    }
    item.insert("inputs".into(), Value::Object(inputs));
    item.insert("awaits".into(), json!(pending.awaits));
    item.insert("failed".into(), json!(pending.failed));
    item.insert("output".into(), field.output.clone());
    Value::Object(item)
}

fn items_json(pending: &[Pending<'_>], seen: &Seen) -> Value {
    Value::Array(pending.iter().map(|one| item_json(one, seen)).collect())
}

// require refuses a caller without the config's permission.
fn require(cx: &Cx<'_, FormulasConfig>, what: &str) -> Hook<()> {
    let permission = &cx.config().permission;
    if cx.can(permission)? {
        return Ok(());
    }
    Err(cx.forbidden(format!(
        "{} may not {what} the formulas of {}: it needs {permission}",
        cx.caller().subject,
        cx.type_name()
    )))
}

fn row_of<C>(view: &View<'_, C>) -> String {
    match view.key() {
        Some(key) => format!("{} {key}", view.type_name()),
        None => view.type_name().to_owned(),
    }
}

// pending lists the row's stale fields, each after the fields it reads,
// with the basis a settle presents.
fn pending(cx: &Cx<'_, FormulasConfig>) -> Hook<Value> {
    require(cx, "read")?;
    let config = cx.config();
    let seen = seen(cx, cx.own(), cx.key())?;
    let settled = settled_of(cx.get(SETTLED).as_ref());
    let stale = plan(config, &seen, &settled);
    Ok(json!({
        "basis": basis(config, &seen, &settled),
        "items": items_json(&stale, &seen),
    }))
}

// settle takes one row's values and errors in dependency order: see the
// module's header.
fn settle(cx: &Cx<'_, FormulasConfig>, params: &Value) -> Hook<Value> {
    require(cx, "settle")?;
    let config = cx.config();
    let empty = Map::new();
    let given = params
        .get("values")
        .and_then(Value::as_object)
        .unwrap_or(&empty);
    let errors = params
        .get("errors")
        .and_then(Value::as_object)
        .unwrap_or(&empty);
    let mut issues = Issues::default();
    for (member, named) in [("/values", given), ("/errors", errors)] {
        for name in named.keys().filter(|name| config.field(name).is_none()) {
            issues.push(
                schema::member(member, name),
                "formula",
                format!("is no formula field of {}", cx.type_name()),
            );
        }
    }
    for name in given.keys().filter(|name| errors.contains_key(*name)) {
        issues.push(
            schema::member("/values", name),
            "oneOf",
            "holds a value or an error, and not both",
        );
    }
    if !issues.is_empty() {
        return Err(Refusal::operation_params(
            cx.behavior(),
            cx.use_id(),
            SETTLE,
            issues.into_issues(),
        )
        .into());
    }
    let mut own = seen(cx, cx.own(), cx.key())?;
    let before = settled_of(cx.get(SETTLED).as_ref());
    let presented = params
        .get("basis")
        .and_then(Value::as_str)
        .unwrap_or_default();
    if presented != basis(config, &own, &before) {
        return Err(cx.veto(
            Veto::new(format!(
                "what the formulas of {} read moved since the basis was read: read what is pending again",
                row_of(cx)
            ))
            .with_code("moved"),
        ));
    }
    let mut settled = before.clone();
    let now = cx.now();
    let mut patch = Map::new();
    let mut done: Vec<&str> = Vec::new();
    let mut failed: Vec<&str> = Vec::new();
    let mut stale: Vec<&str> = Vec::new();
    let mut skipped: Vec<Value> = Vec::new();
    for field in &config.fields {
        let name = field.name.as_str();
        let offered = given.contains_key(name) || errors.contains_key(name);
        // A caller wrote the field over its function: no settle writes it.
        if override_in(&settled, name).is_some() {
            if offered {
                skipped.push(json!({"field": name, "reason": "overridden"}));
            }
            continue;
        }
        let awaits: Vec<&str> = field
            .reads
            .iter()
            .map(String::as_str)
            .filter(|input| stale.contains(input))
            .collect();
        if !awaits.is_empty() {
            stale.push(name);
            if offered {
                skipped.push(json!({"field": name, "reason": "awaits", "awaits": awaits}));
            }
            continue;
        }
        let hash = hash_of(field, &own, &settled);
        if hash_in(&settled, name) == Some(hash.as_str()) {
            if offered {
                skipped.push(json!({"field": name, "reason": "fresh"}));
            }
            continue;
        }
        // The field's function failed, an input gave it no value, or its
        // type refuses the value: it settles with the error and no value.
        let error = if let Some(input) = field
            .from
            .iter()
            .find(|input| gave_none(field, input, &own, &settled))
        {
            let message = if own.over.contains(input) {
                format!("{input}, which it reads, has more rows than a formula reads")
            } else {
                format!("{input}, which it reads, failed")
            };
            Some(json!({
                "class": INPUT_CLASS,
                "message": message,
                "input": input,
            }))
        } else if let Some(error) = errors.get(name) {
            Some(error.clone())
        } else if let Some(value) = given.get(name) {
            output_issues(name, &field.type_name, &field.output, value)
                .first()
                .map(|issue| json!({"class": INVALID_CLASS, "message": issue.message}))
        } else {
            stale.push(name);
            continue;
        };
        let value = match &error {
            Some(_) => None,
            None => given.get(name).filter(|value| !value.is_null()),
        };
        if !values::equal(own.get(name), value) {
            patch.insert(name.to_owned(), value.cloned().unwrap_or(Value::Null));
            match value {
                Some(value) => own.insert(name.to_owned(), value.clone()),
                None => own.remove(name),
            };
        }
        let mut entry = Map::new();
        entry.insert("hash".into(), Value::from(hash));
        entry.insert("at".into(), Value::from(now));
        match error {
            Some(error) => {
                entry.insert("error".into(), error);
                failed.push(name);
            }
            None => done.push(name),
        }
        settled.insert(name.to_owned(), Value::Object(entry));
    }
    let result = json!({
        "settled": done,
        "failed": failed,
        "skipped": skipped,
        "stale": stale,
    });
    if patch.is_empty() && settled == before {
        cx.unchanged()?;
        return Ok(result);
    }
    if !patch.is_empty() {
        cx.update(&Value::Object(patch))?;
    }
    // A field the config no longer computes leaves the settled record.
    settled.retain(|name, _| config.field(name).is_some());
    cx.set(SETTLED, Value::Object(settled))?;
    Ok(result)
}

// recompute gives overridden fields back to their functions: each one's
// settled record is dropped, so the field is stale and a settle computes
// it anew. The value written stays until then. A field named that is not
// overridden is left as it is.
fn recompute(cx: &Cx<'_, FormulasConfig>, params: &Value) -> Hook<Value> {
    let config = cx.config();
    let named: Option<Vec<&str>> = params
        .get("fields")
        .and_then(Value::as_array)
        .map(|names| names.iter().filter_map(Value::as_str).collect());
    let mut issues = Issues::default();
    for (index, name) in named.iter().flatten().enumerate() {
        if config.field(name).is_none() {
            issues.push(
                format!("/fields/{index}"),
                "formula",
                format!("{name} is no formula field of {}", cx.type_name()),
            );
        }
    }
    if !issues.is_empty() {
        return Err(Refusal::operation_params(
            cx.behavior(),
            cx.use_id(),
            RECOMPUTE,
            issues.into_issues(),
        )
        .into());
    }
    let mut settled = settled_of(cx.get(SETTLED).as_ref());
    let mut given_back: Vec<&str> = Vec::new();
    for field in &config.fields {
        let name = field.name.as_str();
        let asked = named.as_ref().is_none_or(|names| names.contains(&name));
        if asked && override_in(&settled, name).is_some() {
            settled.remove(name);
            given_back.push(name);
        }
    }
    let result = json!({ "recomputed": given_back });
    if given_back.is_empty() {
        cx.unchanged()?;
        return Ok(result);
    }
    cx.set(SETTLED, Value::Object(settled))?;
    Ok(result)
}

fn cursor_of(key: &str) -> String {
    base64url_encode(format!("after:{}", json!(key)).as_bytes())
}

// cursor_key reads the key a cursor names; None for a text that is no
// cursor staleFormulas returned.
fn cursor_key(cursor: &str) -> Option<String> {
    let decoded = String::from_utf8_lossy(&base64url_decode(cursor)).into_owned();
    let rest = decoded.strip_prefix("after:")?;
    match serde_json::from_str::<Value>(rest).ok()? {
        Value::String(key) => Some(key),
        _ => None,
    }
}

// staleFormulas lists the rows that hold a stale field, in key order, each
// as pending answers it: the rows whose hasStale flag holds true, or with
// all every row of the table, a page of the host's at a time. A page lists
// at most `limit` rows, and its cursor names the last row listed.
fn stale_formulas(cx: &Cx<'_, FormulasConfig>, params: &Value) -> Hook<Value> {
    require(cx, "read")?;
    let config = cx.config();
    let (type_name, use_id) = (cx.type_name(), cx.use_id());
    let limit = params
        .get("limit")
        .and_then(whole)
        .unwrap_or(DEFAULT_PAGE_SIZE);
    let limit = usize::try_from(limit).unwrap_or(0);
    // A write of a row a path reaches flags no row that reads it, so a
    // config with a path reads every row, as Derived's does.
    let every = params.get("all") == Some(&Value::Bool(true)) || config.has_linked();
    let mut after = match params.get("cursor").and_then(Value::as_str) {
        None => None,
        Some(cursor) => match cursor_key(cursor) {
            Some(key) => Some(key),
            None => {
                return Err(Refusal::operation_params(
                    cx.behavior(),
                    use_id,
                    STALE_FORMULAS,
                    vec![SchemaIssue::new(
                        "/cursor",
                        "is not a cursor this operation returned",
                    )],
                )
                .into())
            }
        },
    };
    let truth = Value::Bool(true);
    let none = Map::new();
    let mut found: Vec<(String, Value)> = Vec::new();
    while found.len() <= limit {
        let page = if every {
            cx.read_rows(type_name, &none, &[], after.as_deref())?
        } else {
            cx.read_holding(type_name, use_id, HAS_STALE, &truth, after.as_deref())?
        };
        let rows: Vec<(&str, &Map<String, Value>)> = page
            .rows
            .iter()
            .map(|keyed| (keyed.key.as_str(), &keyed.row.own))
            .collect();
        prefetch(cx, &rows)?;
        for keyed in &page.rows {
            let settled = settled_of(keyed.row.owned(use_id, SETTLED));
            let seen = seen(cx, keyed.row.own.clone(), Some(&keyed.key))?;
            let stale = plan(config, &seen, &settled);
            if stale.is_empty() {
                continue;
            }
            found.push((
                keyed.key.clone(),
                json!({
                    "id": keyed.key,
                    "basis": basis(config, &seen, &settled),
                    "items": items_json(&stale, &seen),
                }),
            ));
        }
        match (page.more, page.rows.last()) {
            (true, Some(last)) => after = Some(last.key.clone()),
            _ => break,
        }
    }
    let more = found.len() > limit;
    found.truncate(limit);
    let next = more
        .then(|| found.last().map(|(key, _)| cursor_of(key)))
        .flatten();
    Ok(json!({
        "items": found.into_iter().map(|(_, item)| item).collect::<Vec<_>>(),
        "next": next.map_or(Value::Null, Value::String),
    }))
}

fn text(value: &Value, member: &str) -> String {
    value
        .get(member)
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_owned()
}

// The configSchema, in the schema loader's words.
fn config_issues(raw: &Value) -> Issues {
    let mut issues = Issues::default();
    let Some(config) = raw.as_object() else {
        issues.push("", "type", "must be object");
        return issues;
    };
    unknown_keys("", config, &CONFIG_KEYS, &mut issues);
    for key in ["fields", "permission"] {
        if !config.contains_key(key) {
            issues.push(
                "",
                "required",
                format!("must have required property '{key}'"),
            );
        }
    }
    if let Some(permission) = config.get("permission") {
        schema::text_issues("/permission", permission, &mut issues);
    }
    if let Some(fields) = config.get("fields") {
        fields_issues(fields, &mut issues);
    }
    if let Some(sets) = config.get("sets") {
        sets_issues(sets, &mut issues);
    }
    issues
}

fn sets_issues(sets: &Value, issues: &mut Issues) {
    let at = "/sets";
    let Some(named) = sets.as_object() else {
        issues.push(at, "type", "must be object");
        return;
    };
    if named.len() > MAX_SETS {
        issues.push(
            at,
            "maxProperties",
            format!("must NOT have more than {MAX_SETS} properties"),
        );
    }
    for (name, entry) in named {
        if !is_set_name(name) {
            issues.push(
                at,
                "pattern",
                format!("must match pattern \"{SET_NAME_PATTERN}\""),
            );
            issues.push(at, "propertyNames", "property name must be valid");
        }
        set_issues(&schema::member(at, name), entry, issues);
    }
}

// A set's name: a letter or an underscore, then letters, digits and
// underscores, 64 characters at most, so it is no path.
fn is_set_name(name: &str) -> bool {
    let mut chars = name.chars();
    chars
        .next()
        .is_some_and(|first| first.is_ascii_alphabetic() || first == '_')
        && chars.all(|c| c.is_ascii_alphanumeric() || c == '_')
        && name.len() <= 64
}

// A table's name, as Reactions' and Rollups' schema is.
fn is_schema_name(name: &str) -> bool {
    let mut chars = name.chars();
    chars
        .next()
        .is_some_and(|first| first.is_ascii_alphabetic())
        && chars.all(|c| c.is_ascii_alphanumeric() || c == '_' || c == '-')
        && name.len() <= 128
}

fn set_issues(at: &str, entry: &Value, issues: &mut Issues) {
    let Some(members) = entry.as_object() else {
        issues.push(at, "type", "must be object");
        return;
    };
    unknown_keys(at, members, &SET_KEYS, issues);
    for key in ["schema", "link"] {
        if !members.contains_key(key) {
            issues.push(
                at,
                "required",
                format!("must have required property '{key}'"),
            );
        }
    }
    if let Some(field) = members.get("field") {
        schema::text_issues(&schema::member(at, "field"), field, issues);
    }
    if let Some(fields) = members.get("fields") {
        list_issues(
            &schema::member(at, "fields"),
            fields,
            Some(MAX_SET_FIELDS),
            issues,
        );
    }
    if let Some(fold) = members.get("fold") {
        if !fold.as_str().is_some_and(|fold| FOLDS.contains(&fold)) {
            issues.push(
                schema::member(at, "fold"),
                "enum",
                "must be equal to one of the allowed values",
            );
        }
    }
    if let Some(link) = members.get("link") {
        schema::text_issues(&schema::member(at, "link"), link, issues);
    }
    if let Some(table) = members.get("schema") {
        let at = schema::member(at, "schema");
        match table.as_str() {
            None => issues.push(at, "type", "must be string"),
            Some(table) if !is_schema_name(table) => issues.push(
                at,
                "pattern",
                format!("must match pattern \"{SET_SCHEMA_PATTERN}\""),
            ),
            Some(_) => {}
        }
    }
    if let Some(held) = members.get("where") {
        let at = schema::member(at, "where");
        let Some(held) = held.as_object() else {
            issues.push(at, "type", "must be object");
            return;
        };
        if held.is_empty() {
            issues.push(
                at.as_str(),
                "minProperties",
                "must NOT have fewer than 1 properties",
            );
        }
        if held.len() > MAX_WHERE {
            issues.push(
                at.as_str(),
                "maxProperties",
                format!("must NOT have more than {MAX_WHERE} properties"),
            );
        }
        for (field, value) in held {
            where_issues(&schema::member(&at, field), value, issues);
        }
    }
}

// scalar_issues lists what a value breaks of a oneOf of the kinds named,
// as ajv reports it: nothing when it is one of them; else each branch's
// type, then the oneOf's own.
fn scalar_issues(at: &str, value: &Value, kinds: &[&str], issues: &mut Issues) {
    let is = |kind: &str| match kind {
        "string" => value.is_string(),
        "number" => value.is_number(),
        _ => value.is_boolean(),
    };
    if kinds.iter().any(|kind| is(kind)) {
        return;
    }
    for kind in kinds {
        issues.push(at, "type", format!("must be {kind}"));
    }
    issues.push(at, "oneOf", "must match exactly one schema in oneOf");
}

// where_issues lists what one member of a set's where breaks of its oneOf:
// a string, a number or a boolean the field equals, or the tests of the
// field. A value that is none fails each branch, the tests' with what it
// breaks of them, then the oneOf.
fn where_issues(at: &str, value: &Value, issues: &mut Issues) {
    if value.is_string() || value.is_number() || value.is_boolean() {
        return;
    }
    let mut tests = Issues::default();
    tests_issues(at, value, &mut tests);
    if tests.is_empty() {
        return;
    }
    for kind in ["string", "number", "boolean"] {
        issues.push(at, "type", format!("must be {kind}"));
    }
    issues.extend(tests);
    issues.push(at, "oneOf", "must match exactly one schema in oneOf");
}

// tests_issues lists what a value breaks of the tests of a field: an
// object of one test or more, each of [`WHERE_TESTS`] with the operand a
// Condition takes for it.
fn tests_issues(at: &str, value: &Value, issues: &mut Issues) {
    let Some(tests) = value.as_object() else {
        issues.push(at, "type", "must be object");
        return;
    };
    unknown_keys(at, tests, &WHERE_TESTS, issues);
    if tests.is_empty() {
        issues.push(at, "minProperties", "must NOT have fewer than 1 properties");
    }
    for (test, operand) in tests {
        let at = schema::member(at, test);
        match test.as_str() {
            "eq" | "ne" => scalar_issues(&at, operand, &["string", "number", "boolean"], issues),
            "in" => match operand.as_array() {
                None => issues.push(at, "type", "must be array"),
                Some(items) => {
                    if items.len() > MAX_WHERE_IN {
                        issues.push(
                            at.as_str(),
                            "maxItems",
                            format!("must NOT have more than {MAX_WHERE_IN} items"),
                        );
                    }
                    for (index, item) in items.iter().enumerate() {
                        scalar_issues(
                            &format!("{at}/{index}"),
                            item,
                            &["string", "number", "boolean"],
                            issues,
                        );
                    }
                }
            },
            "isNull" => schema::boolean_issues(&at, operand, issues),
            order if WHERE_ORDERS.contains(&order) => {
                scalar_issues(&at, operand, &["string", "number"], issues);
            }
            _ => {}
        }
    }
}

fn fields_issues(fields: &Value, issues: &mut Issues) {
    let at = "/fields";
    let Some(named) = fields.as_object() else {
        issues.push(at, "type", "must be object");
        return;
    };
    if named.is_empty() {
        issues.push(at, "minProperties", "must NOT have fewer than 1 properties");
    }
    if named.len() > MAX_FIELDS {
        issues.push(
            at,
            "maxProperties",
            format!("must NOT have more than {MAX_FIELDS} properties"),
        );
    }
    for (name, entry) in named {
        // A name its propertyNames refuses fails at the object, after the
        // name's own failures.
        let length = schema::length(name);
        if !(1..=MAX_NAME).contains(&length) {
            if length < 1 {
                issues.push(at, "minLength", "must NOT have fewer than 1 characters");
            } else {
                issues.push(
                    at,
                    "maxLength",
                    format!("must NOT have more than {MAX_NAME} characters"),
                );
            }
            issues.push(at, "propertyNames", "property name must be valid");
        }
        field_issues(&schema::member(at, name), entry, issues);
    }
}

fn field_issues(at: &str, entry: &Value, issues: &mut Issues) {
    let Some(members) = entry.as_object() else {
        issues.push(at, "type", "must be object");
        return;
    };
    unknown_keys(at, members, &FIELD_KEYS, issues);
    if !members.contains_key("from") {
        issues.push(at, "required", "must have required property 'from'");
    }
    if let Some(from) = members.get("from") {
        list_issues(&schema::member(at, "from"), from, Some(MAX_FROM), issues);
    }
    for (key, max) in [
        ("function", MAX_FUNCTION),
        ("source", MAX_SOURCE),
        ("revision", MAX_REVISION),
    ] {
        if let Some(value) = members.get(key) {
            bounded_text(&schema::member(at, key), value, 1, max, issues);
        }
    }
    if let Some(overridable) = members.get("overridable") {
        schema::boolean_issues(&schema::member(at, "overridable"), overridable, issues);
    }
}

// bounded_text lists what a value breaks of `{ type: string, minLength,
// maxLength }`.
fn bounded_text(at: &str, value: &Value, min: usize, max: usize, issues: &mut Issues) {
    let Some(text) = value.as_str() else {
        issues.push(at, "type", "must be string");
        return;
    };
    let length = schema::length(text);
    if length < min {
        issues.push(
            at,
            "minLength",
            format!("must NOT have fewer than {min} characters"),
        );
    }
    if length > max {
        issues.push(
            at,
            "maxLength",
            format!("must NOT have more than {max} characters"),
        );
    }
}

// The operations' paramsSchemas, in the behavior registry's words.
fn params_issues(operation: &str, params: &Value) -> Issues {
    let mut issues = Issues::default();
    let Some(given) = params.as_object() else {
        issues.push("", "type", "must be object");
        return issues;
    };
    match operation {
        PENDING => params_closed("", given, &[], &mut issues),
        RECOMPUTE => {
            params_closed("", given, &["fields"], &mut issues);
            if let Some(fields) = given.get("fields") {
                list_issues("/fields", fields, Some(MAX_FIELDS), &mut issues);
            }
        }
        STALE_FORMULAS => {
            params_closed("", given, &["all", "cursor", "limit"], &mut issues);
            if let Some(limit) = given.get("limit") {
                schema::integer_issues("/limit", limit, Some(1), Some(MAX_LIMIT), &mut issues);
            }
            if given
                .get("cursor")
                .is_some_and(|cursor| !cursor.is_string())
            {
                issues.push("/cursor", "type", "must be string");
            }
            if let Some(all) = given.get("all") {
                schema::boolean_issues("/all", all, &mut issues);
            }
        }
        SETTLE => {
            params_closed("", given, &["basis", "errors", "values"], &mut issues);
            match given.get("basis") {
                None => issues.push("", "required", "must have required property 'basis'"),
                Some(basis) => schema::text_issues("/basis", basis, &mut issues),
            }
            for member in ["values", "errors"] {
                let at = format!("/{member}");
                match given.get(member) {
                    None => {}
                    Some(Value::Object(named)) => {
                        if named.len() > MAX_FIELDS {
                            issues.push(
                                at.as_str(),
                                "maxProperties",
                                format!("must NOT have more than {MAX_FIELDS} properties"),
                            );
                        }
                        if member == "errors" {
                            for (name, entry) in named {
                                error_issues(&schema::member(&at, name), entry, &mut issues);
                            }
                        }
                    }
                    Some(_) => issues.push(at, "type", "must be object"),
                }
            }
        }
        _ => {}
    }
    issues
}

fn error_issues(at: &str, entry: &Value, issues: &mut Issues) {
    let Some(members) = entry.as_object() else {
        issues.push(at, "type", "must be object");
        return;
    };
    params_closed(at, members, &["class", "message"], issues);
    match members.get("message") {
        None => issues.push(at, "required", "must have required property 'message'"),
        Some(message) => bounded_text(
            &schema::member(at, "message"),
            message,
            1,
            MAX_MESSAGE,
            issues,
        ),
    }
    if let Some(class) = members.get("class") {
        bounded_text(&schema::member(at, "class"), class, 0, MAX_CLASS, issues);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use superschematic_rules::{FieldSpec, TypeSpec, UseSpec};

    fn line_spec(config: &Value) -> TypeSpec {
        let mut spec = TypeSpec::new("Line").with(UseSpec::on_type(NAME, config.clone()));
        spec.fields = ["quantity", "unitPrice", "taxRate", "cost"]
            .into_iter()
            .map(|name| FieldSpec::new(name, "number"))
            .chain(["subtotal", "total", "margin"].into_iter().map(|name| {
                FieldSpec::new(name, "number").with_schema(json!({"type": ["number", "null"]}))
            }))
            .collect();
        spec
    }

    fn parse(config: &Value) -> Result<FormulasConfig, ConfigError> {
        let spec = line_spec(config);
        FormulasConfig::parse(config, &ConfigTarget::new(&spec, 0))
    }

    fn chain() -> Value {
        json!({
            "permission": "lines.compute",
            "fields": {
                "margin": { "from": ["total", "cost"], "function": "margin" },
                "total": { "from": ["subtotal", "taxRate"], "function": "total" },
                "subtotal": { "from": ["quantity", "unitPrice"], "function": "subtotal" },
            },
        })
    }

    fn own(value: Value) -> Seen {
        Seen {
            values: value.as_object().cloned().unwrap_or_default(),
            over: Vec::new(),
            far: true,
        }
    }

    fn names(pending: &[Pending<'_>]) -> Vec<String> {
        pending.iter().map(|one| one.field.name.clone()).collect()
    }

    fn reason(error: ConfigError) -> String {
        match error {
            ConfigError::Rule(reason) => reason,
            other => other.to_string(),
        }
    }

    #[test]
    fn the_fields_are_kept_each_after_the_fields_it_reads() {
        let config = parse(&chain()).expect("the config parses");
        let order: Vec<&str> = config
            .fields
            .iter()
            .map(|field| field.name.as_str())
            .collect();
        assert_eq!(order, ["subtotal", "total", "margin"]);
        assert_eq!(
            config.field("total").map(|f| f.reads.clone()),
            Some(vec!["subtotal".to_owned()])
        );
    }

    #[test]
    fn ties_keep_the_configs_order() {
        let config = parse(&json!({
            "permission": "p",
            "fields": {
                "total": { "from": ["quantity"], "function": "a" },
                "subtotal": { "from": ["quantity"], "function": "b" },
            },
        }))
        .expect("the config parses");
        let order: Vec<&str> = config
            .fields
            .iter()
            .map(|field| field.name.as_str())
            .collect();
        assert_eq!(order, ["total", "subtotal"]);
    }

    #[test]
    fn a_circle_of_formulas_is_refused_with_its_path() {
        let two = parse(&json!({
            "permission": "p",
            "fields": {
                "subtotal": { "from": ["quantity"], "function": "a" },
                "total": { "from": ["margin"], "function": "b" },
                "margin": { "from": ["total"], "function": "c" },
            },
        }))
        .expect_err("a circle is refused");
        assert_eq!(
            reason(two),
            "fields: total reads margin reads total: formulas that read one another in a circle have no order to compute in"
        );
        let three = parse(&json!({
            "permission": "p",
            "fields": {
                "subtotal": { "from": ["margin"], "function": "a" },
                "total": { "from": ["subtotal"], "function": "b" },
                "margin": { "from": ["total"], "function": "c" },
            },
        }))
        .expect_err("a circle is refused");
        assert_eq!(
            reason(three),
            "fields: subtotal reads margin reads total reads subtotal: formulas that read one another in a circle have no order to compute in"
        );
    }

    #[test]
    fn a_config_is_held_to_the_types_fields() {
        let with = |field: Value| json!({ "permission": "p", "fields": { "subtotal": field } });
        assert_eq!(
            reason(parse(&with(json!({ "from": ["subtotal"], "function": "a" }))).unwrap_err()),
            "fields: subtotal reads itself"
        );
        assert_eq!(
            reason(parse(&with(json!({ "from": ["weight"], "function": "a" }))).unwrap_err()),
            "fields: subtotal reads weight, which Line does not have"
        );
        assert_eq!(
            reason(parse(&with(json!({ "from": ["order.rate"], "function": "a" }))).unwrap_err()),
            "fields: subtotal reads order.rate: order is not a to-one relation of Line (its relations: none)"
        );
        assert_eq!(
            reason(
                parse(&json!({ "permission": "p", "fields": { "weight": { "from": ["quantity"], "function": "a" } } }))
                    .unwrap_err()
            ),
            "fields: Line has no field weight"
        );
        let config = with(json!({ "from": ["quantity"], "function": "a" }));
        let mut spec = line_spec(&config);
        spec.fields[4] =
            FieldSpec::new("subtotal", "number").with_schema(json!({"type": "number"}));
        assert_eq!(
            reason(FormulasConfig::parse(&config, &ConfigTarget::new(&spec, 0)).unwrap_err()),
            "fields: subtotal is required, and a formula's field holds no value until its function is settled"
        );
    }

    #[test]
    fn a_config_is_held_to_its_schema() {
        let issues = match parse(&json!({ "fields": { "subtotal": { "from": [], "mode": 1 } } })) {
            Err(ConfigError::Schema(issues)) => issues,
            other => panic!("expected schema issues, got {other:?}"),
        };
        let found: Vec<(String, String)> = issues
            .into_iter()
            .map(|issue| (issue.path, issue.message))
            .collect();
        assert_eq!(
            found,
            [
                (
                    "".to_owned(),
                    "must have required property 'permission'".to_owned()
                ),
                (
                    "/fields/subtotal".to_owned(),
                    "unknown key \"mode\"".to_owned()
                ),
                (
                    "/fields/subtotal/from".to_owned(),
                    "must NOT have fewer than 1 items".to_owned()
                ),
            ]
        );
    }

    // A task with a parent task, whose fields read up the tree.
    fn task(config: &Value) -> Result<FormulasConfig, ConfigError> {
        let mut spec = TypeSpec::new("Task").with(UseSpec::on_type(NAME, config.clone()));
        spec.fields = vec![
            FieldSpec::relation("parentId", "string", "parent", "Task"),
            FieldSpec::new("weight", "number"),
            FieldSpec::new("depth", "number").with_schema(json!({"type": ["number", "null"]})),
            FieldSpec::new("load", "number").with_schema(json!({"type": ["number", "null"]})),
        ];
        FormulasConfig::parse(config, &ConfigTarget::new(&spec, 0))
    }

    #[test]
    fn a_path_on_the_type_itself_is_held_to_it_and_joins_the_circle_check() {
        let with = |fields: Value| json!({ "permission": "p", "fields": fields });
        let read = task(&with(json!({
            "load": { "from": ["weight", "parent.parent.depth"], "function": "a" },
            "depth": { "from": ["parent.weight"], "function": "b" },
        })))
        .expect("the config parses");
        // The row a path reads is another row: its formula is awaited by
        // no field of this one, and the config's order stands.
        let load = read.field("load").expect("declared");
        assert!(load.reads.is_empty());
        assert_eq!(
            load.linked,
            [LinkedInput {
                path: "parent.parent.depth".into(),
                key_field: "parentId".into(),
                target_type: "Task".into(),
                hops: vec!["parent".into()],
                field: "depth".into(),
            }]
        );
        assert_eq!(read.fields[0].name, "load");
        assert!(read.has_linked() && read.has_far() && read.sets.is_empty());
        assert_eq!(
            reason(
                task(&with(
                    json!({ "depth": { "from": ["parent.depth"], "function": "a" } })
                ))
                .unwrap_err()
            ),
            "fields: depth reads parent.depth, which is the field itself on another Task"
        );
        assert_eq!(
            reason(
                task(&with(
                    json!({ "depth": { "from": ["parent.height"], "function": "a" } })
                ))
                .unwrap_err()
            ),
            "fields: depth reads parent.height: Task has no field height"
        );
        assert_eq!(
            reason(task(&with(json!({ "depth": { "from": ["parent.owner.weight"], "function": "a" } }))).unwrap_err()),
            "fields: depth reads parent.owner.weight: owner is not a to-one relation of Task (its relations: parent)"
        );
        assert_eq!(
            reason(
                task(&with(json!({
                    "depth": { "from": ["parent.load"], "function": "a" },
                    "load": { "from": ["depth"], "function": "b" },
                })))
                .unwrap_err()
            ),
            "fields: depth reads load reads depth: formulas that read one another in a circle have no order to compute in"
        );
    }

    #[test]
    fn a_set_is_held_to_its_schema() {
        let issues = match parse(&json!({
            "permission": "p",
            "fields": { "subtotal": { "from": ["quantity"], "function": "a" } },
            "sets": {
                "a.b": { "schema": "Line", "link": "order", "fold": "count" },
                "lines": { "schema": "1x", "fold": "mean", "where": { "kind": ["goods"] }, "fields": [], "rows": 1 },
            },
        })) {
            Err(ConfigError::Schema(issues)) => issues,
            other => panic!("expected schema issues, got {other:?}"),
        };
        let found: Vec<(String, String)> = issues
            .into_iter()
            .map(|issue| (issue.path, issue.message))
            .collect();
        assert_eq!(
            found,
            [
                (
                    "/sets".to_owned(),
                    format!("must match pattern \"{SET_NAME_PATTERN}\"")
                ),
                ("/sets".to_owned(), "property name must be valid".to_owned()),
                ("/sets/lines".to_owned(), "unknown key \"rows\"".to_owned()),
                (
                    "/sets/lines".to_owned(),
                    "must have required property 'link'".to_owned()
                ),
                (
                    "/sets/lines/fields".to_owned(),
                    "must NOT have fewer than 1 items".to_owned()
                ),
                (
                    "/sets/lines/fold".to_owned(),
                    "must be equal to one of the allowed values".to_owned()
                ),
                (
                    "/sets/lines/schema".to_owned(),
                    format!("must match pattern \"{SET_SCHEMA_PATTERN}\"")
                ),
                (
                    "/sets/lines/where/kind".to_owned(),
                    "must match exactly one schema in oneOf".to_owned()
                ),
                (
                    "/sets/lines/where/kind".to_owned(),
                    "must be boolean".to_owned()
                ),
                (
                    "/sets/lines/where/kind".to_owned(),
                    "must be number".to_owned()
                ),
                (
                    "/sets/lines/where/kind".to_owned(),
                    "must be object".to_owned()
                ),
                (
                    "/sets/lines/where/kind".to_owned(),
                    "must be string".to_owned()
                ),
            ]
        );
    }

    // A where's member is a value the field equals or the tests of the
    // field (#1315): a Condition's, each with the operand it takes. One
    // that is neither fails each branch of its oneOf, the tests' with what
    // it breaks of them.
    #[test]
    fn a_wheres_tests_are_held_to_their_schema() {
        let shape = |held: Value| -> Vec<String> {
            let parsed = parse(&json!({
                "permission": "p",
                "fields": { "subtotal": { "from": ["lines"], "function": "a" } },
                "sets": { "lines": { "schema": "Part", "link": "line", "fold": "count", "where": held } },
            }));
            match parsed {
                Err(ConfigError::Schema(issues)) => issues
                    .into_iter()
                    .map(|issue| {
                        let at = issue
                            .path
                            .strip_prefix("/sets/lines/where")
                            .unwrap_or(&issue.path)
                            .to_owned();
                        format!("{at}: {}", issue.message)
                    })
                    .collect(),
                Ok(_) => Vec::new(),
                Err(other) => panic!("expected schema issues, got {other:?}"),
            }
        };
        let none: [&str; 0] = [];
        assert_eq!(
            shape(json!({
                "a": 1, "b": { "eq": "x", "ne": true }, "c": { "gt": 1, "lte": "m" },
                "d": { "in": [] }, "e": { "in": ["x", 2, false] }, "f": { "isNull": false },
                "g": { "gte": 0, "lt": 10 },
            })),
            none
        );
        // What a value that is no string, number or boolean fails of its
        // oneOf's first three branches, with the oneOf's own, in the
        // order the issues sort: by path, keyword, then message.
        let one_of = |at: &str, kinds: &[&str]| -> Vec<String> {
            let mut out = vec![format!("{at}: must match exactly one schema in oneOf")];
            out.extend(kinds.iter().map(|kind| format!("{at}: must be {kind}")));
            out
        };
        let scalar = ["boolean", "number", "string"];
        let refused = |before: &[&str], after: Vec<String>| -> Vec<String> {
            let mut out: Vec<String> = before.iter().map(|issue| (*issue).to_owned()).collect();
            out.extend(one_of("/a", &scalar));
            out.extend(after);
            out
        };
        assert_eq!(
            shape(json!({ "a": { "between": [1, 2] } })),
            refused(&["/a: unknown key \"between\""], Vec::new())
        );
        assert_eq!(
            shape(json!({ "a": {} })),
            refused(&["/a: must NOT have fewer than 1 properties"], Vec::new())
        );
        assert_eq!(
            shape(json!({ "a": null })),
            one_of("/a", &["boolean", "number", "object", "string"])
        );
        // An order is of a number or a string: a boolean has none.
        assert_eq!(
            shape(json!({ "a": { "gt": true } })),
            refused(&[], one_of("/a/gt", &["number", "string"]))
        );
        assert_eq!(
            shape(json!({ "a": { "isNull": "yes" } })),
            refused(&[], vec!["/a/isNull: must be boolean".to_owned()])
        );
        assert_eq!(
            shape(json!({ "a": { "in": "x" } })),
            refused(&[], vec!["/a/in: must be array".to_owned()])
        );
        assert_eq!(
            shape(json!({ "a": { "in": [1, null] } })),
            refused(&[], one_of("/a/in/1", &scalar))
        );
        let long: Vec<usize> = (0..=MAX_WHERE_IN).collect();
        assert_eq!(
            shape(json!({ "a": { "in": long } })),
            refused(
                &[],
                vec!["/a/in: must NOT have more than 64 items".to_owned()]
            )
        );
        assert_eq!(
            shape(json!({ "a": { "eq": [1] } })),
            refused(&[], one_of("/a/eq", &scalar))
        );
    }

    // A bare value is the eq it stands for, and a member's tests are the
    // Condition's by the same names.
    #[test]
    fn a_where_reads_as_a_condition_over_the_rows_own_fields() {
        let held = where_of(Some(&json!({
            "kind": "goods",
            "amount": { "gte": 10, "lt": 100 },
            "note": { "isNull": true },
        })));
        assert_eq!(
            held,
            Condition::new()
                .test("kind", "eq", json!("goods"))
                .test("amount", "gte", json!(10))
                .test("amount", "lt", json!(100))
                .test("note", "isNull", json!(true))
        );
        assert_eq!(held.problem(None, None), None);
        assert!(held.holds_own(&own(json!({ "kind": "goods", "amount": 10 }))));
        assert!(!held.holds_own(&own(json!({ "kind": "goods", "amount": 100 }))));
        assert!(!held.holds_own(&own(json!({ "kind": "goods", "amount": 10, "note": "x" }))));
        assert!(held.holds_own(&own(json!({ "kind": "goods", "amount": 10, "note": null }))));
        assert!(where_of(None).is_empty());
    }

    #[test]
    fn a_set_past_its_bound_is_named_in_the_hash_the_basis_and_what_failed() {
        let config = parse(&json!({
            "permission": "p",
            "fields": { "subtotal": { "from": ["quantity", "lines"], "function": "a" } },
            "sets": { "lines": { "schema": "Part", "link": "line", "fold": "count" } },
        }))
        .expect("the config parses");
        let field = config.field("subtotal").expect("declared");
        assert_eq!(field.sets, ["lines"]);
        let none = Map::new();
        let held = own(json!({ "quantity": 2, "lines": 3 }));
        let mut over = own(json!({ "quantity": 2 }));
        over.over.push("lines".into());
        assert_ne!(hash_of(field, &held, &none), hash_of(field, &over, &none));
        assert_ne!(
            basis(&config, &held, &Map::new()),
            basis(&config, &over, &Map::new())
        );
        let stale = plan(&config, &over, &none);
        assert_eq!(stale[0].failed, ["lines"]);
        assert_eq!(
            item_json(&stale[0], &over)["inputs"],
            json!({ "quantity": 2 })
        );
        // While what lies beyond the row was not read, the field is not
        // judged.
        let near = Seen::near(&config, held.values.clone());
        assert!(!near.far && plan(&config, &near, &none).is_empty());
    }

    #[test]
    fn a_new_row_is_stale_down_its_chain_and_each_field_names_what_it_awaits() {
        let config = parse(&chain()).expect("the config parses");
        let own = own(json!({ "quantity": 2, "unitPrice": 5, "taxRate": 0.1, "cost": 4 }));
        let stale = plan(&config, &own, &Map::new());
        assert_eq!(names(&stale), ["subtotal", "total", "margin"]);
        assert!(stale[0].awaits.is_empty());
        assert_eq!(stale[1].awaits, ["subtotal"]);
        assert_eq!(stale[2].awaits, ["total"]);
        assert_eq!(
            item_json(&stale[1], &own),
            json!({
                "field": "total",
                "function": "total",
                "inputs": { "taxRate": 0.1 },
                "awaits": ["subtotal"],
                "failed": [],
                "output": { "type": ["number", "null"] },
            })
        );
    }

    // settles a row as the operation does, with no context: every stale
    // field takes the value `compute` gives, in order.
    fn settle_all(
        config: &FormulasConfig,
        own: &mut Seen,
        settled: &mut Map<String, Value>,
        compute: impl Fn(&str, &Map<String, Value>) -> Value,
    ) {
        for field in &config.fields {
            let hash = hash_of(field, own, settled);
            if hash_in(settled, &field.name) == Some(hash.as_str()) {
                continue;
            }
            let value = compute(&field.name, own);
            own.insert(field.name.clone(), value);
            settled.insert(field.name.clone(), json!({ "hash": hash, "at": 1 }));
        }
    }

    fn compute(name: &str, own: &Map<String, Value>) -> Value {
        let number = |field: &str| own.get(field).and_then(Value::as_f64).unwrap_or(0.0);
        match name {
            "subtotal" => json!(number("quantity") * number("unitPrice")),
            "total" => json!(number("subtotal") + number("taxRate")),
            _ => json!(number("total") - number("cost")),
        }
    }

    #[test]
    fn a_moved_input_makes_its_field_and_what_reads_it_stale() {
        let config = parse(&chain()).expect("the config parses");
        let mut own = own(json!({ "quantity": 2, "unitPrice": 5, "taxRate": 1, "cost": 4 }));
        let mut settled = Map::new();
        settle_all(&config, &mut own, &mut settled, compute);
        assert!(plan(&config, &own, &settled).is_empty());

        own.insert("cost".into(), json!(6));
        assert_eq!(names(&plan(&config, &own, &settled)), ["margin"]);

        own.insert("quantity".into(), json!(3));
        assert_eq!(
            names(&plan(&config, &own, &settled)),
            ["subtotal", "total", "margin"]
        );
    }

    #[test]
    fn a_field_whose_input_settles_to_the_value_it_held_is_not_stale() {
        let config = parse(&chain()).expect("the config parses");
        let mut own = own(json!({ "quantity": 2, "unitPrice": 5, "taxRate": 1, "cost": 4 }));
        let mut settled = Map::new();
        settle_all(&config, &mut own, &mut settled, compute);

        // 2 x 5 and 5 x 2 are one subtotal: total and margin await it, and
        // once it settles to the value it held their hashes have not moved.
        own.insert("quantity".into(), json!(5));
        own.insert("unitPrice".into(), json!(2));
        assert_eq!(
            names(&plan(&config, &own, &settled)),
            ["subtotal", "total", "margin"]
        );
        let subtotal = config.field("subtotal").expect("declared");
        let hash = hash_of(subtotal, &own, &settled);
        settled.insert("subtotal".into(), json!({ "hash": hash, "at": 2 }));
        assert!(plan(&config, &own, &settled).is_empty());
    }

    #[test]
    fn a_field_names_a_function_or_gives_its_source_and_never_both() {
        let config = |subtotal: Value| json!({ "permission": "lines.compute", "fields": { "subtotal": subtotal } });
        assert_eq!(
            reason(parse(&config(json!({ "from": ["quantity"] }))).unwrap_err()),
            "fields: subtotal names no function and gives no source"
        );
        assert_eq!(
            reason(
                parse(&config(
                    json!({ "from": ["quantity"], "function": "a", "source": "() => 1" })
                ))
                .unwrap_err()
            ),
            "fields: subtotal names a function and gives a source: a formula has one or the other"
        );
        let given = parse(&config(
            json!({ "from": ["quantity"], "source": "({ quantity }) => quantity * 2" }),
        ))
        .expect("the config parses");
        let field = given.field("subtotal").expect("declared");
        assert_eq!(field.function, None);
        assert_eq!(
            field.source.as_deref(),
            Some("({ quantity }) => quantity * 2")
        );
    }

    #[test]
    fn an_edit_of_a_source_moves_the_hash_and_the_basis_and_pending_gives_it() {
        let config = |source: &str| {
            parse(&json!({
                "permission": "lines.compute",
                "fields": { "subtotal": { "from": ["quantity", "unitPrice"], "source": source } },
            }))
            .expect("the config parses")
        };
        let (first, edited) = (
            config("({ quantity, unitPrice }) => quantity * unitPrice"),
            config("({ quantity, unitPrice }) => unitPrice * quantity"),
        );
        let own = own(json!({ "quantity": 2, "unitPrice": 5 }));
        let none = Map::new();
        let (before, after) = (
            first.field("subtotal").expect("declared"),
            edited.field("subtotal").expect("declared"),
        );
        assert_ne!(hash_of(before, &own, &none), hash_of(after, &own, &none));
        assert_ne!(
            basis(&first, &own, &Map::new()),
            basis(&edited, &own, &Map::new())
        );
        let pending = plan(&first, &own, &none);
        let items = items_json(&pending, &own);
        assert_eq!(
            items[0]["source"],
            json!("({ quantity, unitPrice }) => quantity * unitPrice")
        );
        assert_eq!(items[0].get("function"), None);
    }

    #[test]
    fn a_revision_moves_the_hash_and_the_basis() {
        let config = parse(&chain()).expect("the config parses");
        let mut revised = chain();
        revised["fields"]["subtotal"]["revision"] = json!("2");
        let revised = parse(&revised).expect("the config parses");
        let own = own(json!({ "quantity": 2, "unitPrice": 5 }));
        let none = Map::new();
        let (before, after) = (
            config.field("subtotal").expect("declared"),
            revised.field("subtotal").expect("declared"),
        );
        assert_ne!(hash_of(before, &own, &none), hash_of(after, &own, &none));
        assert_ne!(
            basis(&config, &own, &Map::new()),
            basis(&revised, &own, &Map::new())
        );
    }

    #[test]
    fn the_basis_moves_with_an_input_no_formula_computes_and_not_with_a_formulas_value() {
        let config = parse(&chain()).expect("the config parses");
        let mut own = own(json!({ "quantity": 2, "unitPrice": 5 }));
        let first = basis(&config, &own, &Map::new());
        own.insert("subtotal".into(), json!(10));
        assert_eq!(basis(&config, &own, &Map::new()), first);
        own.insert("quantity".into(), json!(3));
        assert_ne!(basis(&config, &own, &Map::new()), first);
    }

    #[test]
    fn a_failed_input_is_named_in_the_hash_and_holds_no_value() {
        let config = parse(&chain()).expect("the config parses");
        let own = own(json!({ "quantity": 2, "unitPrice": 5, "taxRate": 1 }));
        let total = config.field("total").expect("declared");
        let fine = json!({ "subtotal": { "hash": "h", "at": 1 } });
        let failed = json!({ "subtotal": { "hash": "h", "at": 1, "error": { "message": "no" } } });
        let (fine, failed) = (
            fine.as_object().cloned().unwrap_or_default(),
            failed.as_object().cloned().unwrap_or_default(),
        );
        assert_ne!(hash_of(total, &own, &fine), hash_of(total, &own, &failed));
        let (inputs, names) = inputs_of(total, &own, &failed);
        assert_eq!(Value::Object(inputs), json!({ "taxRate": 1 }));
        assert_eq!(names, ["subtotal"]);
        assert_eq!(
            Value::Object(errors_of(&config, &failed)),
            json!({ "subtotal": { "message": "no" } })
        );
    }

    #[test]
    fn a_cursor_names_the_last_row_listed() {
        assert_eq!(
            cursor_key(&cursor_of("line \"7\"")).as_deref(),
            Some("line \"7\"")
        );
        assert_eq!(cursor_key("bm90IGEgY3Vyc29y"), None);
    }

    #[test]
    fn the_params_are_held_to_their_schemas() {
        let found = |operation: &str, params: Value| -> Vec<(String, String)> {
            params_issues(operation, &params)
                .into_issues()
                .into_iter()
                .map(|issue| (issue.path, issue.message))
                .collect()
        };
        assert_eq!(
            found(
                SETTLE,
                json!({ "values": [], "errors": { "total": { "class": 1 } }, "at": 1 })
            ),
            [
                (
                    "".to_owned(),
                    "must NOT have additional properties: at".to_owned()
                ),
                (
                    "".to_owned(),
                    "must have required property 'basis'".to_owned()
                ),
                (
                    "/errors/total".to_owned(),
                    "must have required property 'message'".to_owned()
                ),
                (
                    "/errors/total/class".to_owned(),
                    "must be string".to_owned()
                ),
                ("/values".to_owned(), "must be object".to_owned()),
            ]
        );
        assert_eq!(
            found(STALE_FORMULAS, json!({ "limit": 0, "all": "yes" })),
            [
                ("/all".to_owned(), "must be boolean".to_owned()),
                ("/limit".to_owned(), "must be >= 1".to_owned()),
            ]
        );
        assert!(found(PENDING, json!({})).is_empty());
    }
}
