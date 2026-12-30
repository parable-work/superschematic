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
//! that meet its `where` and one of its `or`: folded to one number
//! (`count`, or the `sum`, `min` or `max` of a field) or handed as the
//! fields it names of each, in key order. A `where` is a [`Condition`] over
//! the rows' own fields and the fields of the row one relation of theirs
//! reaches, a bare value an `eq`, which the core judges on the rows the
//! link read. A lookup, declared under `lookups`, is the one row of another
//! table whose unique key holds what fields of this row hold, and `before`
//! names the row next before this one in an Ordered field's order, within
//! its group: each is read by a field of it (`price.unit`,
//! `previous.balance`). Each input is in the field's hash and the basis by
//! the name `from` gives it, as an own field is. A set reads at most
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
//! writer's command. So is a write of a row a lookup reads, by the rows
//! whose fields hold its key now and held it before, and a write of a row
//! some row comes after, by the rows after the place it left and the place
//! it took ([`Behavior::concerns`]), a page of them a command. A write of a
//! row a path reaches flags no row, since the rows that read it are not
//! found from it: `staleFormulas` reads every row of a table whose config
//! has a path, in an input or in a `where`, as Derived's does (#650).
//!
//! A formula may read a formula of the row before, itself among them (a
//! running total). It then waits for that row: its `awaits` names the input
//! while the field there is stale, or was settled by another version of the
//! config's formula, and `staleFormulas` leaves out a row that only waits.
//! The settle of a row is a write of it, which the row after hears, so a
//! running total settles in order, a row at a time along the queue. No
//! other circle of formulas is taken: one that passes a relation, a set or
//! a lookup as well has no order.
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
use std::ops::RangeInclusive;

use serde_json::{json, Map, Value};
use sha2::{Digest, Sha256};
use superschematic_rules::civil;
use superschematic_rules::{
    key_of, Answer, Behavior, Change, Concerned, Condition, ConfigCx, ConfigError, ConfigTarget,
    Cx, Declaration, FieldSpec, GuardRequest, Heard, Hook, KeyedRow, Listen, ReadRequest, Refusal,
    Row, SchemaIssue, Side, SubRow, TypeSpec, ValidationIssue, Veto, View, Written, CONCERNED_PAGE,
};

use crate::declared;
use crate::derived::{
    constants_of, js_keys, list_issues, output_issues, output_of, params_closed, relation_names,
    stringify, strings, unknown_keys, whole,
};
use crate::ordered::{OrderedConfig, NAME as ORDERED, POSITION};
use crate::paging::{base64url_decode, base64url_encode, DEFAULT_PAGE_SIZE};
use crate::rollups::{number_json, number_of, MAX_ROLLUP_READ};
use crate::schema::{self, Issues};
use crate::timers::parse_date_time;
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

/// The instants a row of any store holds, and the wire's date-time text
/// writes: those of the years 1 to 9999, in epoch milliseconds.
const INSTANTS: RangeInclusive<i64> = -62_135_596_800_000..=253_402_300_799_999;

/// The most rows a set reads of the table that points at the row, as a
/// rollup reads them: past it the set has no value, and a field that reads
/// it settles with an error.
pub const MAX_SET_READ: usize = MAX_ROLLUP_READ;
/// The most rows a set with no fold hands a function.
pub const MAX_SET_ROWS: usize = 1000;
const MAX_SETS: usize = 16;
const MAX_WHERE: usize = 8;
const MAX_WHERE_IN: usize = 64;
/// The most conditions a set's `or` gives.
const MAX_OR: usize = 8;
const MAX_LOOKUPS: usize = 16;
/// The most fields a lookup's key names.
const MAX_KEY: usize = 8;
const MAX_BEFORE: usize = 4;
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

const CONFIG_KEYS: [&str; 5] = ["before", "fields", "lookups", "permission", "sets"];
const FIELD_KEYS: [&str; 5] = ["from", "function", "overridable", "revision", "source"];
const LOOKUP_KEYS: [&str; 2] = ["key", "schema"];
const SET_KEYS: [&str; 7] = ["field", "fields", "fold", "link", "or", "schema", "where"];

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
    /// The own fields among `from` whose values are objects or lists
    /// ([`FieldSpec::structured`]).
    pub structured: Vec<String>,
    /// The paths among `from`, in its order.
    pub linked: Vec<LinkedInput>,
    /// The sets among `from`, in its order.
    pub sets: Vec<String>,
    /// The fields of a lookup's row among `from`, in its order.
    pub lookups: Vec<NamedInput>,
    /// The fields of the row before among `from`, in its order.
    pub before: Vec<NamedInput>,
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
    /// Whether its values are instants, which `output` says the form of.
    pub date_time: bool,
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

/// An input read of one row the config names (#1315): `price.unit`, the
/// unit of the row the lookup `price` finds, or `previous.balance`, the
/// balance of the row before.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct NamedInput {
    /// The input as `from` gives it, which names it.
    pub path: String,
    /// The lookup's name, or the name `before` gives the row before.
    pub of: String,
    /// The field read of the row.
    pub field: String,
}

/// A lookup (#1315): the one row of another table whose unique key holds
/// what own fields of this row hold.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct FormulaLookup {
    /// The lookup's name, which `from` reads its fields by.
    pub name: String,
    /// The table the row is of.
    pub schema: String,
    /// The fields of the table's unique key, each with the own field that
    /// holds its value, in the config's order.
    pub key: Vec<(String, String)>,
}

/// The row before this one (#1315), in the order of an Ordered field of the
/// table and within its group.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct FormulaBefore {
    /// The row's name, which `from` reads its fields by.
    pub name: String,
    /// The Ordered field, which is its use's id.
    pub field: String,
    /// The own field the order is within; `None` for one order of the
    /// whole table.
    pub within: Option<String>,
}

impl FormulaBefore {
    // group is what the rows of a row's group hold, as Ordered asks for
    // them: a row whose field holds no value is of the group of none.
    fn group(&self, own: &Map<String, Value>) -> Map<String, Value> {
        self.within
            .iter()
            .map(|field| {
                (
                    field.clone(),
                    own.get(field).cloned().unwrap_or(Value::Null),
                )
            })
            .collect()
    }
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
/// a to-one relation, those that meet `where` and, when it gives `or`, one
/// of its conditions, folded to one number or handed as the fields it names
/// of each.
#[derive(Clone, Debug, PartialEq)]
pub struct FormulaSet {
    /// The set's name, which `from` reads it by.
    pub name: String,
    /// The table whose rows point at the row.
    pub schema: String,
    /// That table's to-one relation to this one, by name.
    pub link: String,
    /// What a row of the set meets, over its own fields and the fields of
    /// the rows its to-one relations reach (`product.category`): `where`'s
    /// tests, a bare value the `eq` it stands for. Empty for a set of every
    /// row that points here.
    pub condition: Condition,
    /// The conditions a row of the set meets one of, each as `where` is;
    /// empty when it gives none.
    pub or: Vec<Condition>,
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
    /// The lookups the fields read, in the config's order.
    pub lookups: Vec<FormulaLookup>,
    /// The rows before the fields read, in the config's order.
    pub before: Vec<FormulaBefore>,
    /// The permission a host needs to read what is pending and to settle.
    pub permission: String,
}

impl FormulaSet {
    // conditions are the set's where and each of its or.
    fn conditions(&self) -> impl Iterator<Item = &Condition> {
        std::iter::once(&self.condition).chain(&self.or)
    }

    // paths are the members of its conditions that read a row a relation
    // of the set's row reaches, each once: the relation and the field.
    fn paths(&self) -> Vec<(&str, &str, &str)> {
        let mut paths = Vec::new();
        for member in self.conditions().flat_map(|condition| condition.0.keys()) {
            if let Some((relation, field)) = member.split_once('.') {
                if !paths.contains(&(member.as_str(), relation, field)) {
                    paths.push((member.as_str(), relation, field));
                }
            }
        }
        paths
    }
}

impl FormulaField {
    // Whether the field reads beyond its row.
    fn far(&self) -> bool {
        !self.linked.is_empty()
            || !self.sets.is_empty()
            || !self.lookups.is_empty()
            || !self.before.is_empty()
    }

    // stamp is the hash of the formula itself, whatever its inputs hold:
    // what a formula of the row after reads to know that the value was
    // computed by this config's function.
    fn stamp(&self) -> String {
        let mut hashed = vec![
            json!(self.function),
            json!(self.revision),
            self.output.clone(),
            json!(self.from),
        ];
        if let Some(source) = &self.source {
            hashed.push(Value::from(source.as_str()));
        }
        sha256(&stringify(&Value::Array(hashed)))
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

    /// Whether any field reads a row a relation reaches, itself or as a
    /// condition of a set it reads: a write of that row flags no row here.
    pub fn has_linked(&self) -> bool {
        self.fields.iter().any(|field| !field.linked.is_empty())
            || self.sets.iter().any(|set| !set.paths().is_empty())
    }

    /// Whether a field of the config reads the formula field of a name on
    /// the row before.
    fn read_after(&self, name: &str) -> bool {
        self.fields
            .iter()
            .flat_map(|field| &field.before)
            .any(|input| input.field == name)
    }

    /// Whether any field reads beyond its row: a linked row, a set, a
    /// lookup or the row before.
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
        let lookups = lookups_of(raw, type_name, own, given)?;
        let befores = before_of(raw, type_name, own, target)?;
        distinct_names(&sets, &lookups, &befores)?;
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
            let mut read_lookups = Vec::new();
            let mut read_before = Vec::new();
            for input in &from {
                let head = input.split('.').next().unwrap_or_default();
                let lookup = lookups.iter().find(|lookup| lookup.name == head);
                if lookup.is_some() || befores.iter().any(|before| before.name == head) {
                    let read = named_input(name, input, head)?;
                    // The row is of this type for the row before, and for a
                    // lookup of the table itself.
                    if lookup.is_none_or(|lookup| lookup.schema == type_name) {
                        if !own.iter().any(|field| field.name == read.field) {
                            return Err(format!(
                                "fields: {name} reads {input}: {type_name} has no field {}",
                                read.field
                            )
                            .into());
                        }
                        if lookup.is_some() && read.field == name {
                            return Err(format!(
                                "fields: {name} reads {input}, which is the field itself on another {type_name}"
                            )
                            .into());
                        }
                        if lookup.is_some() && given.contains_key(&read.field) {
                            across.push((name.to_owned(), read.field.clone()));
                        }
                    }
                    if lookup.is_some() {
                        read_lookups.push(read);
                    } else {
                        read_before.push(read);
                    }
                    continue;
                }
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
            let structured = own
                .iter()
                .filter(|field| field.structured && from.contains(&field.name))
                .map(|field| field.name.clone())
                .collect();
            fields.push(FormulaField {
                name: name.to_owned(),
                from,
                reads,
                structured,
                linked,
                sets: read_sets,
                lookups: read_lookups,
                before: read_before,
                function,
                source,
                revision: named("revision"),
                overridable: entry.get("overridable") == Some(&Value::Bool(true)),
                output,
                type_name: spec.type_name.clone(),
                date_time: spec.date_time,
            });
        }
        if let Some(unread) = sets
            .iter()
            .find(|set| !fields.iter().any(|field| field.sets.contains(&set.name)))
        {
            return Err(format!("sets: {} is read by no formula", unread.name).into());
        }
        let read = |of: &str| {
            fields.iter().any(|field| {
                field
                    .lookups
                    .iter()
                    .chain(&field.before)
                    .any(|input| input.of == of)
            })
        };
        if let Some(unread) = lookups.iter().find(|lookup| !read(&lookup.name)) {
            return Err(format!("lookups: {} is read by no formula", unread.name).into());
        }
        if let Some(unread) = befores.iter().find(|before| !read(&before.name)) {
            return Err(format!("before: {} is read by no formula", unread.name).into());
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
            ordered(with_across.clone())?;
            across_and_before(&with_across, &across)?;
        }
        Ok(FormulasConfig {
            given: fields.iter().map(|field| field.name.clone()).collect(),
            fields: ordered(fields)?,
            sets,
            lookups,
            before: befores,
            permission: text(raw, "permission"),
        })
    }
}

// named_input reads one input of a lookup's row or of the row before: the
// name the config gives the row, then one of its fields.
fn named_input(name: &str, input: &str, of: &str) -> Result<NamedInput, ConfigError> {
    match input.split_once('.') {
        Some((_, field)) if !field.is_empty() && !field.contains('.') => Ok(NamedInput {
            path: input.to_owned(),
            of: of.to_owned(),
            field: field.to_owned(),
        }),
        _ => Err(format!(
            "fields: {name} reads {input}: {of} is a row, read by one of its fields ({of}.<field>)"
        )
        .into()),
    }
}

// distinct_names refuses a name that two of sets, lookups and before give.
fn distinct_names(
    sets: &[FormulaSet],
    lookups: &[FormulaLookup],
    befores: &[FormulaBefore],
) -> Result<(), ConfigError> {
    let twice = |member: &str, name: &str, other: &str| -> ConfigError {
        format!("{member}: {name} is one of {other} too, and an input's name is one or the other")
            .into()
    };
    for lookup in lookups {
        if sets.iter().any(|set| set.name == lookup.name) {
            return Err(twice("lookups", &lookup.name, "sets"));
        }
    }
    for before in befores {
        if sets.iter().any(|set| set.name == before.name) {
            return Err(twice("before", &before.name, "sets"));
        }
        if lookups.iter().any(|lookup| lookup.name == before.name) {
            return Err(twice("before", &before.name, "lookups"));
        }
    }
    Ok(())
}

// own_name refuses the name of a lookup or of the row before that a field
// or a to-one relation of the type has.
fn own_name(
    member: &str,
    name: &str,
    type_name: &str,
    own: &[FieldSpec],
) -> Result<(), ConfigError> {
    let taken = |what: &str| -> ConfigError {
        format!(
            "{member}: {name} is a {what} of {type_name} too, and an input's name is one or the other"
        )
        .into()
    };
    if own.iter().any(|field| field.name == name) {
        return Err(taken("field"));
    }
    if own.iter().any(|field| {
        field
            .relation
            .as_ref()
            .is_some_and(|relation| relation.name == name)
    }) {
        return Err(taken("relation"));
    }
    Ok(())
}

// lookups_of reads the config's lookups, in its order: each key's own field
// is the type's and no formula, whose value would have to be settled before
// the row is found. What the other table holds is the build's to check.
fn lookups_of(
    raw: &Value,
    type_name: &str,
    own: &[FieldSpec],
    formulas: &Map<String, Value>,
) -> Result<Vec<FormulaLookup>, ConfigError> {
    let empty = Map::new();
    let given = raw
        .get("lookups")
        .and_then(Value::as_object)
        .unwrap_or(&empty);
    let mut lookups = Vec::new();
    for name in js_keys(given) {
        own_name("lookups", name, type_name, own)?;
        let entry = &given[name];
        let key = entry
            .get("key")
            .and_then(Value::as_object)
            .unwrap_or(&empty);
        let mut fields = Vec::new();
        for theirs in js_keys(key) {
            let held = key[theirs].as_str().unwrap_or_default();
            if !own.iter().any(|field| field.name == held) {
                return Err(format!(
                    "lookups: {name} takes its key's {theirs} from {held}, which {type_name} does not have"
                )
                .into());
            }
            if formulas.contains_key(held) {
                return Err(format!(
                    "lookups: {name} takes its key's {theirs} from {held}, a formula: a key is what the row holds, and not what a function gives it"
                )
                .into());
            }
            fields.push((theirs.to_owned(), held.to_owned()));
        }
        lookups.push(FormulaLookup {
            name: name.to_owned(),
            schema: text(entry, "schema"),
            key: fields,
        });
    }
    Ok(lookups)
}

// before_of reads the config's before, in its order: each names an Ordered
// field of the type, whose within is the group the row before is of.
fn before_of(
    raw: &Value,
    type_name: &str,
    own: &[FieldSpec],
    target: &ConfigTarget<'_>,
) -> Result<Vec<FormulaBefore>, ConfigError> {
    let empty = Map::new();
    let given = raw
        .get("before")
        .and_then(Value::as_object)
        .unwrap_or(&empty);
    let mut befores = Vec::new();
    for name in js_keys(given) {
        own_name("before", name, type_name, own)?;
        let field = given[name].as_str().unwrap_or_default();
        let Some(used) = target
            .uses()
            .iter()
            .find(|used| used.behavior == ORDERED && used.field() == Some(field))
        else {
            return Err(format!(
                "before: {name} is the row before in the order of {field}, which is no {ORDERED} field of {type_name}"
            )
            .into());
        };
        // A config Ordered refuses is that use's own refusal.
        let within = OrderedConfig::parse(&used.config_or_empty(), target)
            .ok()
            .and_then(|config| config.within_field);
        befores.push(FormulaBefore {
            name: name.to_owned(),
            field: field.to_owned(),
            within,
        });
    }
    Ok(befores)
}

// across_and_before refuses a circle that passes the row before and a row
// another way leads to. The row before is always nearer the group's first,
// so formulas that read one another along it alone end there; a link or a
// lookup may lead forward again.
fn across_and_before(
    fields: &[FormulaField],
    across: &[(String, String)],
) -> Result<(), ConfigError> {
    let reads = |name: &str| -> Vec<&str> {
        fields
            .iter()
            .filter(|field| field.name == name)
            .flat_map(|field| {
                field
                    .reads
                    .iter()
                    .map(String::as_str)
                    .chain(field.before.iter().map(|input| input.field.as_str()))
            })
            .collect()
    };
    for (name, formula) in across {
        let mut paths = vec![vec![name.as_str(), formula.as_str()]];
        let mut met = vec![formula.as_str()];
        while let Some(path) = paths.pop() {
            for next in reads(path.last().copied().unwrap_or_default()) {
                if next == name {
                    let mut ring = path.clone();
                    ring.push(next);
                    return Err(format!(
                        "fields: {}: formulas that read one another in a circle have no order to compute in, and the row before ends one only when nothing else leads to another row",
                        ring.join(" reads ")
                    )
                    .into());
                }
                if !met.contains(&next) {
                    met.push(next);
                    let mut longer = path.clone();
                    longer.push(next);
                    paths.push(longer);
                }
            }
        }
    }
    Ok(())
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
            or: entry
                .get("or")
                .and_then(Value::as_array)
                .into_iter()
                .flatten()
                .map(|condition| where_of(Some(condition)))
                .collect(),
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
    // or what a set, a lookup or a row before it reads is, in the config's
    // order. Each has a new hash on every row, or had none.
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
        // The sets, lookups and rows before a field reads are what they were.
        let reads_same = |was: &FormulasConfig, now: &FormulaField| {
            let lookup = |config: &FormulasConfig, name: &str| {
                config.lookups.iter().find(|one| one.name == name).cloned()
            };
            let row = |config: &FormulasConfig, name: &str| {
                config.before.iter().find(|one| one.name == name).cloned()
            };
            now.sets.iter().all(|name| was.set(name) == after.set(name))
                && now
                    .lookups
                    .iter()
                    .all(|input| lookup(was, &input.of) == lookup(after, &input.of))
                && now
                    .before
                    .iter()
                    .all(|input| row(was, &input.of) == row(after, &input.of))
        };
        after
            .given
            .iter()
            .filter(|name| {
                let (Some(before), Some(now)) = (before, after.field(name)) else {
                    return true;
                };
                !before
                    .field(name)
                    .is_some_and(|was| same(was, now) && reads_same(before, now))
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

    // A lookup hears the writes of its table, and the row before those of
    // the use's own.
    fn hears(&self, type_name: &str, config: &FormulasConfig) -> Vec<String> {
        let mut heard: Vec<String> = Vec::new();
        if !config.before.is_empty() {
            heard.push(type_name.to_owned());
        }
        for lookup in &config.lookups {
            if !heard.contains(&lookup.schema) {
                heard.push(lookup.schema.clone());
            }
        }
        heard
    }

    fn concerns(
        &self,
        view: &View<'_, FormulasConfig>,
        written: &Written<'_>,
        after: Option<&str>,
    ) -> Hook<Concerned> {
        concerns(view, written, after)
    }

    // A write of a row of a set's table that points here, or pointed here,
    // may have moved what the set holds, and one of a lookup's row or of the
    // row before what the row reads of it: hasStale is judged again.
    fn heard(&self, cx: &Cx<'_, FormulasConfig>, heard: &Heard<'_>) -> Hook<()> {
        let (type_name, link) = match heard {
            Heard::Linked {
                type_name, link, ..
            } => (type_name, link),
            Heard::Matched { .. } => return awake(cx),
            _ => return Ok(()),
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
        let seen = seen_here(view)?;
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
    let seen = seen_here(cx)?;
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

// awake judges a row a write concerns, and writes its hasStale when it holds
// a field that can be settled now, though it held true before: the row may
// have waited for the row before, and a host settles the rows a change
// command wrote.
fn awake(cx: &Cx<'_, FormulasConfig>) -> Hook<()> {
    sync(cx)?;
    let seen = seen_here(cx)?;
    let settled = settled_of(cx.get(SETTLED).as_ref());
    if ready(&plan(cx.config(), &seen, &settled)) {
        cx.set(HAS_STALE, true)?;
    }
    Ok(())
}

// ready says whether any stale field can be settled: one that awaits no
// other.
fn ready(pending: &[Pending<'_>]) -> bool {
    pending.iter().any(|one| one.awaits.is_empty())
}

// concerns are the rows of the table a write of a lookup's row or of a row
// of the table itself concerns. For the row before: the row written, when
// it is there, and the row after each place it holds or held. For a
// lookup: the rows whose fields hold a key the row holds or held, in key
// order. The first page has the rows of the order and each page after the
// next of one key's; the cursor names the key, counted, and the last row.
fn concerns(
    view: &View<'_, FormulasConfig>,
    written: &Written<'_>,
    after: Option<&str>,
) -> Hook<Concerned> {
    let config = view.config();
    let type_name = view.type_name();
    let mut keys: Vec<String> = Vec::new();
    if after.is_none() && written.type_name == type_name && !config.before.is_empty() {
        if written.now.is_some() {
            keys.push(written.key.to_owned());
        }
        let mut places: Vec<ReadRequest> = Vec::new();
        for before in &config.before {
            for image in written.images() {
                let held = image
                    .owned
                    .get(&before.field)
                    .and_then(|owned| owned.get(POSITION))
                    .filter(|value| !value.is_null());
                let Some(position) = held else { continue };
                let place = ReadRequest::neighbor(
                    type_name,
                    &before.field,
                    POSITION,
                    before.group(&image.own),
                    position.clone(),
                    Side::After,
                    [written.key],
                );
                if !places.contains(&place) {
                    places.push(place);
                }
            }
        }
        for answer in view.read_many(&places)? {
            if let Answer::Linked(found) = answer {
                for row in &found.rows {
                    if !keys.contains(&row.key) {
                        keys.push(row.key.clone());
                    }
                }
            }
        }
    }
    let mut probes: Vec<Map<String, Value>> = Vec::new();
    for lookup in &config.lookups {
        if lookup.schema != written.type_name {
            continue;
        }
        for image in written.images() {
            let equal: Option<Map<String, Value>> = lookup
                .key
                .iter()
                .map(|(theirs, own)| {
                    let value = if values::held(&image.own, theirs) {
                        Some(image.own[theirs.as_str()].clone())
                    } else {
                        // The key field is no own field: the row is found by
                        // it, so what holds it is the row's key.
                        keyed_by(view, lookup, theirs, written.key)?
                    };
                    Ok(value.map(|value| (own.clone(), value)))
                })
                .collect::<Hook<_>>()?;
            if let Some(equal) = equal.filter(|equal| !probes.contains(equal)) {
                probes.push(equal);
            }
        }
    }
    let (first, mut last) = match after.and_then(cursor_place) {
        Some((probe, last)) => (probe, last),
        None => (0, None),
    };
    for (at, equal) in probes.iter().enumerate().skip(first) {
        let room = CONCERNED_PAGE.saturating_sub(keys.len());
        let next = |last: Option<&str>| Some(json!([at, last]).to_string());
        if room == 0 {
            return Ok(Concerned {
                next: next(last.as_deref()),
                keys,
            });
        }
        let page = match view.read(&ReadRequest::Rows {
            type_name: type_name.to_owned(),
            equal: equal.clone(),
            tables: Vec::new(),
            after: last.take(),
            limit: room,
        })? {
            Answer::Linked(page) => page,
            _ => return Err(view.defect("the host answered a read of rows with another answer")),
        };
        for row in &page.rows {
            if !keys.contains(&row.key) {
                keys.push(row.key.clone());
            }
        }
        if page.more {
            return Ok(Concerned {
                next: next(page.rows.last().map(|row| row.key.as_str())),
                keys,
            });
        }
    }
    Ok(Concerned { keys, next: None })
}

// keyed_by is the key of a row whose type keeps the field of a lookup's key
// as its key, which is no own field of it; None when the type has the field.
fn keyed_by(
    view: &View<'_, FormulasConfig>,
    lookup: &FormulaLookup,
    theirs: &str,
    key: &str,
) -> Hook<Option<Value>> {
    let is_key = view
        .read_spec(&lookup.schema)?
        .is_some_and(|spec| is_key_of(spec, theirs));
    Ok(is_key.then(|| Value::from(key)))
}

// is_key_of says whether a field a lookup names is its type's key: the one
// field of a type that is no own field.
fn is_key_of(spec: &TypeSpec, field: &str) -> bool {
    !spec.fields.iter().any(|own| own.name == field)
}

fn cursor_place(cursor: &str) -> Option<(usize, Option<String>)> {
    serde_json::from_str(cursor).ok()
}

fn stale_json(pending: &[Pending<'_>]) -> Value {
    pending
        .iter()
        .map(|pending| Value::from(pending.field.name.as_str()))
        .collect()
}

/// What a row's formulas read, by the name `from` gives each: its own
/// fields, the fields its paths reach and its sets' values. It reads as the
/// map of them. The row's own are as the host gave them, since a settle
/// compares and writes them, and [`input_of`] reads one as a function takes
/// it; the others are read so already.
#[derive(Clone, Debug, Default, PartialEq)]
struct Seen {
    values: Map<String, Value>,
    /// The sets past their bound, which hold no value.
    over: Vec<String>,
    /// The inputs of the row before that are formula fields of it which
    /// failed there, which hold no value.
    failed: Vec<String>,
    /// The inputs of the row before that are formula fields of it which are
    /// not settled there yet, which hold no value until they are.
    unsettled: Vec<String>,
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
            failed: Vec::new(),
            unsettled: Vec::new(),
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

// seen_here reads what the formulas of the view's own row read.
fn seen_here(view: &View<'_, FormulasConfig>) -> Hook<Seen> {
    seen(view, view.own(), view.key(), &|use_id| {
        view.get_of(use_id, POSITION)
    })
}

// seen reads what the formulas of a row of the view's type read: its own
// fields, as given, and for a config that reads beyond the row each path's
// field, each lookup's, each of the row before's and each set's value, by
// the row's key and the position it holds in an Ordered field.
fn seen(
    view: &View<'_, FormulasConfig>,
    own: Map<String, Value>,
    key: Option<&str>,
    position: &dyn Fn(&str) -> Option<Value>,
) -> Hook<Seen> {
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
    for lookup in &config.lookups {
        let Some(row) = lookup_row(view, lookup, &seen.values)? else {
            continue;
        };
        for input in inputs_from(config, &lookup.name, |field| &field.lookups) {
            if let Some(value) = field_of(view, &lookup.schema, &row, &input.field)? {
                seen.values.insert(input.path.clone(), value);
            }
        }
    }
    for before in &config.before {
        let Some(request) = before_request(view.type_name(), before, &seen.values, key, position)
        else {
            continue;
        };
        let Answer::Linked(found) = view.read(&request)? else {
            return Err(view.defect("the host answered a read of a neighbor with another answer"));
        };
        let Some(row) = found.rows.first() else {
            continue;
        };
        see_before(view, &mut seen, before, row)?;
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

// inputs_from are the fields the config's formulas read of one named row,
// a lookup's or the row before.
fn inputs_from<'c>(
    config: &'c FormulasConfig,
    of: &'c str,
    named: impl Fn(&'c FormulaField) -> &'c Vec<NamedInput> + 'c,
) -> impl Iterator<Item = &'c NamedInput> + 'c {
    config
        .fields
        .iter()
        .flat_map(named)
        .filter(move |input| input.of == of)
}

// lookup_request is the read of a lookup's row by what a row's own fields
// hold, None while one of them holds no value: the row by its key when the
// lookup names the type's key, which is no own field, and else the row
// whose fields hold the values, of which a unique key has one.
fn lookup_request(
    spec: &TypeSpec,
    lookup: &FormulaLookup,
    own: &Map<String, Value>,
) -> Option<ReadRequest> {
    if let [(theirs, held)] = lookup.key.as_slice() {
        if is_key_of(spec, theirs) {
            let key = own.get(held).and_then(key_of)?;
            return Some(ReadRequest::row(&lookup.schema, &key));
        }
    }
    let equal: Option<Map<String, Value>> = lookup
        .key
        .iter()
        .map(|(theirs, held)| {
            values::held(own, held).then(|| (theirs.clone(), own[held.as_str()].clone()))
        })
        .collect();
    Some(ReadRequest::Rows {
        type_name: lookup.schema.clone(),
        equal: equal?,
        tables: Vec::new(),
        after: None,
        limit: 1,
    })
}

// lookup_row is the own fields of the row a lookup finds; None when no row
// holds the key, a field of the key holds no value here, or the type is not
// there.
fn lookup_row(
    view: &View<'_, FormulasConfig>,
    lookup: &FormulaLookup,
    own: &Map<String, Value>,
) -> Hook<Option<Map<String, Value>>> {
    let Some(spec) = view.read_spec(&lookup.schema)? else {
        return Ok(None);
    };
    let Some(request) = lookup_request(spec, lookup, own) else {
        return Ok(None);
    };
    match view.read(&request)? {
        Answer::Row(row) => Ok(row.as_ref().map(|row| row.own.clone())),
        Answer::Linked(found) => Ok(found.rows.first().map(|keyed| keyed.row.own.clone())),
        _ => Err(view.defect("the host answered a read of a lookup's row with another answer")),
    }
}

// before_request is the read of the row before a row, None for a row that
// holds no position.
fn before_request(
    type_name: &str,
    before: &FormulaBefore,
    own: &Map<String, Value>,
    key: Option<&str>,
    position: &dyn Fn(&str) -> Option<Value>,
) -> Option<ReadRequest> {
    Some(ReadRequest::neighbor(
        type_name,
        &before.field,
        POSITION,
        before.group(own),
        position(&before.field)?,
        Side::Before,
        key,
    ))
}

// see_before adds what the formulas read of the row before. A formula field
// of it gives its value once that row has settled it under this config's
// function and holds nothing stale; until then the input is unsettled, and
// what reads it awaits it. One that failed there gives no value.
fn see_before(
    view: &View<'_, FormulasConfig>,
    seen: &mut Seen,
    before: &FormulaBefore,
    row: &KeyedRow,
) -> Hook<()> {
    let config = view.config();
    let settled = settled_of(row.row.owned(view.use_id(), SETTLED));
    let fresh = row.row.owned(view.use_id(), HAS_STALE) == Some(&Value::Bool(false));
    for input in inputs_from(config, &before.name, |field| &field.before) {
        if let Some(formula) = config.field(&input.field) {
            if override_in(&settled, &formula.name).is_none() {
                if !fresh || stamp_in(&settled, &formula.name) != Some(formula.stamp().as_str()) {
                    if !seen.unsettled.contains(&input.path) {
                        seen.unsettled.push(input.path.clone());
                    }
                    continue;
                }
                if error_in(&settled, &formula.name).is_some() {
                    if !seen.failed.contains(&input.path) {
                        seen.failed.push(input.path.clone());
                    }
                    continue;
                }
            }
        }
        if let Some(value) = field_of(view, view.type_name(), &row.row.own, &input.field)? {
            seen.values.insert(input.path.clone(), value);
        }
    }
    Ok(())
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
    field_of(view, &at, &row.own, &linked.field)
}

// field_of is what a field of a row of another type gives a function; None
// for one that holds no value. The type's spec, which says whether the
// field's values are objects or lists, is asked for only over a text that
// could be the JSON of one, so no other read waits for it.
fn field_of(
    view: &View<'_, FormulasConfig>,
    type_name: &str,
    row: &Map<String, Value>,
    field: &str,
) -> Hook<Option<Value>> {
    if !values::held(row, field) {
        return Ok(None);
    }
    let value = &row[field];
    let Some(structure) = structure_of(value) else {
        return Ok(Some(value.clone()));
    };
    let structured = view
        .read_spec(type_name)?
        .and_then(|spec| spec.field(field))
        .is_some_and(|field| field.structured);
    Ok(Some(if structured { structure } else { value.clone() }))
}

// structure_of is the object or the list a text is the JSON of; None for
// any other value.
fn structure_of(value: &Value) -> Option<Value> {
    let text = value.as_str()?;
    if !text.trim_start().starts_with(['{', '[']) {
        return None;
    }
    serde_json::from_str(text).ok()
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
    let linking = view.read_spec(&set.schema)?;
    let field = linking.and_then(|linking| {
        linking
            .relation(&set.link)
            .filter(|field| {
                field
                    .relation
                    .as_ref()
                    .is_some_and(|relation| relation.type_name == view.type_name())
            })
            .map(|field| field.name.clone())
    });
    let judge = match linking {
        Some(linking) if field.is_some() => Judge::of(view, set, linking)?,
        _ => Judge::default(),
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
            judge.prefetch(view, &page.rows)?;
            for keyed in &page.rows {
                let own = &keyed.row.own;
                if !judge.meets(view, own)? {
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
                        let mut row = Map::new();
                        for field in &set.fields {
                            if let Some(value) = field_of(view, &set.schema, own, field)? {
                                row.insert(field.clone(), value);
                            }
                        }
                        rows.push(Value::Object(row));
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

// Judge says which rows of a set's table meet its conditions, as the types
// of the fields they test have them: a date-time is compared as an instant
// and a date as a day, whatever text or number a host holds them in, and a
// path is the field of the row a to-one relation of the row reaches.
#[derive(Default)]
struct Judge {
    condition: Condition,
    /// The set's or; `None` when it gives none.
    or: Option<Vec<Condition>>,
    paths: Vec<JudgedPath>,
    /// The members among the conditions' that hold an instant or a day.
    moments: Vec<(String, Moment)>,
}

/// A member of a set's condition that reads the row a relation reaches.
struct JudgedPath {
    member: String,
    /// The field of the set's row that holds the key.
    key_field: String,
    type_name: String,
    field: String,
}

/// What a date-time's or a date's value is compared as.
#[derive(Clone, Copy)]
enum Moment {
    /// A date-time: its instant, in epoch milliseconds.
    Instant,
    /// A date: its day, counted from 1970-01-01.
    Day,
}

impl Moment {
    fn of(field: &FieldSpec) -> Option<Moment> {
        match field.type_name.as_str() {
            "Temporal.Date" => Some(Moment::Day),
            _ if field.date_time => Some(Moment::Instant),
            _ => None,
        }
    }

    // read is a value or an operand as it is compared; None for one that
    // is no date-time or no date. A date may be the text of its first
    // instant in UTC, whose first ten characters are the day.
    fn read(self, value: &Value) -> Option<i64> {
        const DAY_MS: i64 = 86_400_000;
        match (self, value) {
            (_, Value::Number(number)) => {
                let ms = number.as_i64()?;
                Some(match self {
                    Moment::Instant => ms,
                    Moment::Day => ms.div_euclid(DAY_MS),
                })
            }
            (Moment::Instant, Value::String(text)) => civil::ms_of(text),
            (Moment::Day, Value::String(text)) => {
                civil::ms_of(&format!("{}T00:00", text.get(..10)?)).map(|ms| ms / DAY_MS)
            }
            _ => None,
        }
    }
}

impl Judge {
    // of reads a set's conditions against its table's fields. A relation or
    // a field that is not there leaves its member with no value.
    fn of(view: &View<'_, FormulasConfig>, set: &FormulaSet, linking: &TypeSpec) -> Hook<Judge> {
        let field_of = |spec: &TypeSpec, name: &str| {
            spec.fields
                .iter()
                .find(|field| field.name == name)
                .and_then(Moment::of)
        };
        let mut judge = Judge::default();
        for member in set.conditions().flat_map(|condition| condition.0.keys()) {
            if member.contains('.') || judge.moments.iter().any(|(held, _)| held == member) {
                continue;
            }
            if let Some(moment) = field_of(linking, member) {
                judge.moments.push((member.clone(), moment));
            }
        }
        for (member, relation, field) in set.paths() {
            let Some(held) = linking.relation(relation) else {
                continue;
            };
            let Some(target) = &held.relation else {
                continue;
            };
            if let Some(moment) = view
                .read_spec(&target.type_name)?
                .and_then(|spec| field_of(spec, field))
            {
                judge.moments.push((member.to_owned(), moment));
            }
            judge.paths.push(JudgedPath {
                member: member.to_owned(),
                key_field: held.name.clone(),
                type_name: target.type_name.clone(),
                field: field.to_owned(),
            });
        }
        judge.condition = judge.typed(&set.condition);
        judge.or =
            (!set.or.is_empty()).then(|| set.or.iter().map(|one| judge.typed(one)).collect());
        Ok(judge)
    }

    // typed is a condition with the operands of its moments as they are
    // compared. An operand that is none, which the build refuses, is a test
    // no row passes.
    fn typed(&self, given: &Condition) -> Condition {
        let mut typed = given.clone();
        for (member, moment) in &self.moments {
            let Some(tests) = typed.0.get_mut(member) else {
                continue;
            };
            let read = |operand: &Value| moment.read(operand).map(Value::from);
            let mut unread = false;
            for (test, operand) in tests.iter_mut() {
                let compared = match test.as_str() {
                    "isNull" => continue,
                    "in" => operand
                        .as_array()
                        .and_then(|items| items.iter().map(read).collect::<Option<Vec<_>>>())
                        .map(Value::Array),
                    _ => read(operand),
                };
                match compared {
                    Some(compared) => *operand = compared,
                    None => unread = true,
                }
            }
            if unread {
                // A field that has no value and has one: no row's does.
                *tests = [("isNull".to_owned(), Value::Null)].into_iter().collect();
            }
        }
        typed
    }

    // prefetch asks at once for the rows the paths of a page's rows reach.
    fn prefetch(&self, view: &View<'_, FormulasConfig>, rows: &[KeyedRow]) -> Hook<()> {
        let mut reads: Vec<ReadRequest> = Vec::new();
        for path in &self.paths {
            for key in rows
                .iter()
                .filter_map(|keyed| keyed.row.own.get(&path.key_field).and_then(key_of))
            {
                let read = ReadRequest::row(&path.type_name, &key);
                if !reads.contains(&read) {
                    reads.push(read);
                }
            }
        }
        if !reads.is_empty() {
            view.read_many(&reads)?;
        }
        Ok(())
    }

    // meets says whether a row of the set's table meets the conditions.
    fn meets(&self, view: &View<'_, FormulasConfig>, own: &Map<String, Value>) -> Hook<bool> {
        if self.paths.is_empty() && self.moments.is_empty() {
            return Ok(self.holds(own));
        }
        let mut held = own.clone();
        for path in &self.paths {
            let Some(key) = own.get(&path.key_field).and_then(key_of) else {
                continue;
            };
            let Some(row) = view.row_of(&path.type_name, &key)? else {
                continue;
            };
            if values::held(&row.own, &path.field) {
                held.insert(path.member.clone(), row.own[path.field.as_str()].clone());
            }
        }
        for (member, moment) in &self.moments {
            if let Some(value) = held.get_mut(member) {
                *value = moment.read(value).map_or(Value::Null, Value::from);
            }
        }
        Ok(self.holds(&held))
    }

    fn holds(&self, held: &Map<String, Value>) -> bool {
        self.condition.holds_own(held)
            && self
                .or
                .as_ref()
                .is_none_or(|or| or.iter().any(|one| one.holds_own(held)))
    }
}

// prefetch asks the host at once for what the formulas of several rows of
// the view's type read first beyond them: each path's first row, the specs
// its later relations, the lookups and the sets are read through, then each
// lookup's row, the row before each and each set's first page. What a later relation reaches is read as it is followed.
fn prefetch(view: &View<'_, FormulasConfig>, rows: &[KeyedRow]) -> Hook<()> {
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
        for keyed in rows {
            if let Some(key) = keyed.row.own.get(&linked.key_field).and_then(key_of) {
                push(ReadRequest::row(&linked.target_type, &key));
            }
        }
    }
    for set in config.sets.iter().filter(|set| set.schema != own_type) {
        push(ReadRequest::spec(&set.schema));
    }
    for lookup in &config.lookups {
        if lookup.schema != own_type {
            push(ReadRequest::spec(&lookup.schema));
        }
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
        for keyed in rows {
            pages.push(ReadRequest::linked(
                &set.schema,
                &field.name,
                &keyed.key,
                None,
            ));
        }
    }
    for lookup in &config.lookups {
        let Some(spec) = view.read_spec(&lookup.schema)? else {
            continue;
        };
        for keyed in rows {
            if let Some(read) = lookup_request(spec, lookup, &keyed.row.own) {
                if !pages.contains(&read) {
                    pages.push(read);
                }
            }
        }
    }
    for before in &config.before {
        for keyed in rows {
            pages.extend(before_request(
                own_type,
                before,
                &keyed.row.own,
                Some(&keyed.key),
                &|use_id| position_in(keyed, use_id),
            ));
        }
    }
    if !pages.is_empty() {
        view.read_many(&pages)?;
    }
    Ok(())
}

// position_in is the position a row holds in an Ordered field.
fn position_in(keyed: &KeyedRow, use_id: &str) -> Option<Value> {
    keyed
        .row
        .owned(use_id, POSITION)
        .filter(|value| !value.is_null())
        .cloned()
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

// stamp_in is the formula a field was last settled by, which a config that
// reads it on the row before records.
fn stamp_in<'s>(settled: &'s Map<String, Value>, name: &str) -> Option<&'s str> {
    settled
        .get(name)
        .and_then(|entry| entry.get("of"))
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

// input_of is an input of a field as its function takes it; None for one
// that holds no value. Its own field's object or list is one here even
// where the host gave the JSON text its store holds, so the value a function
// is handed is the one its field's hash is of, on every store.
fn input_of(field: &FormulaField, seen: &Seen, name: &str) -> Option<Value> {
    let value = seen.get(name).filter(|value| !value.is_null())?;
    if field.structured.iter().any(|one| one == name) {
        if let Some(structure) = structure_of(value) {
            return Some(structure);
        }
    }
    Some(value.clone())
}

// inputs_of is the inputs of a field that hold a value, in its from's
// order, and the inputs that gave none: the formula fields among them whose
// function failed, on this row or the row before, and the sets past their
// bound.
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
        } else if let Some(value) = input_of(field, seen, name) {
            inputs.insert(name.clone(), value);
        }
    }
    (inputs, failed)
}

// gave_none says whether an input of a field gave no value to compute
// with: a formula field whose function failed, on this row or the row
// before, or a set past its bound.
fn gave_none(
    field: &FormulaField,
    name: &String,
    seen: &Seen,
    settled: &Map<String, Value>,
) -> bool {
    (field.reads.contains(name) && error_in(settled, name).is_some())
        || seen.over.contains(name)
        || seen.failed.contains(name)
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
            if config.field(name).is_some() || read.contains_key(name) {
                continue;
            }
            if let Some(value) = input_of(field, seen, name) {
                read.insert(name.clone(), value);
            }
        }
    }
    // A config with no set hashes as it did before a set could be read.
    let mut hashed = vec![Value::Array(formulas), Value::Object(read)];
    if !seen.over.is_empty() {
        hashed.push(json!(seen.over));
    }
    // One that reads nothing of a row before hashes as it did before a
    // row before could be read.
    if !seen.failed.is_empty() || !seen.unsettled.is_empty() {
        hashed.push(json!({ "failed": seen.failed, "awaits": seen.unsettled }));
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
    /// The formula fields it reads that are stale too, and those of the row
    /// before that are not settled there.
    awaits: Vec<&'c str>,
    /// The inputs that gave it no value: the formula fields it reads that
    /// are settled with an error, on this row or the row before, and the
    /// sets past their bound.
    failed: Vec<&'c str>,
}

// plan is the row's stale formula fields in dependency order: one whose
// hash differs from the one it was settled under, one that reads a stale
// field, of this row or the row before, and one the row after reads that
// records no formula it was settled by. While what lies beyond the row was not read, a field that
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
            .chain(unsettled_of(field, seen))
            .collect();
        let judged = seen.far || !field.far();
        let moved = judged
            && (hash_in(settled, &field.name) != Some(hash_of(field, seen, settled).as_str())
                || !stamped(config, field, settled));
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

// unsettled_of are the inputs of a field that the row before has not
// settled.
fn unsettled_of<'c>(field: &'c FormulaField, seen: &Seen) -> impl Iterator<Item = &'c str> {
    field
        .before
        .iter()
        .map(|input| input.path.as_str())
        .filter(|path| seen.unsettled.iter().any(|held| held == path))
        .collect::<Vec<_>>()
        .into_iter()
}

// stamped says whether a field's settled record names the formula it was
// settled by, when the row after reads the field.
fn stamped(config: &FormulasConfig, field: &FormulaField, settled: &Map<String, Value>) -> bool {
    !config.read_after(&field.name)
        || stamp_in(settled, &field.name) == Some(field.stamp().as_str())
}

// item_json is one stale field as pending and staleFormulas list it.
fn item_json(pending: &Pending<'_>, seen: &Seen) -> Value {
    let field = pending.field;
    let inputs: Map<String, Value> = field
        .from
        .iter()
        .filter(|name| !pending.failed.contains(&name.as_str()))
        .filter_map(|name| Some((name.clone(), input_of(field, seen, name)?)))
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
    let seen = seen_here(cx)?;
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
    let mut own = seen_here(cx)?;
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
            .chain(unsettled_of(field, &own))
            .collect();
        if !awaits.is_empty() {
            stale.push(name);
            if offered {
                skipped.push(json!({"field": name, "reason": "awaits", "awaits": awaits}));
            }
            continue;
        }
        let hash = hash_of(field, &own, &settled);
        if hash_in(&settled, name) == Some(hash.as_str()) && stamped(config, field, &settled) {
            if offered {
                skipped.push(json!({"field": name, "reason": "fresh"}));
            }
            continue;
        }
        // The field's function failed, an input gave it no value, or its
        // type refuses the value: it settles with the error and no value.
        let outcome = if let Some(input) = field
            .from
            .iter()
            .find(|input| gave_none(field, input, &own, &settled))
        {
            let message = if own.over.contains(input) {
                format!("{input}, which it reads, has more rows than a formula reads")
            } else {
                format!("{input}, which it reads, failed")
            };
            Err(json!({
                "class": INPUT_CLASS,
                "message": message,
                "input": input,
            }))
        } else if let Some(error) = errors.get(name) {
            Err(error.clone())
        } else if let Some(value) = given.get(name) {
            taken(field, value)
                .map_err(|message| json!({"class": INVALID_CLASS, "message": message}))
        } else {
            stale.push(name);
            continue;
        };
        let (value, error) = match outcome {
            Ok(value) => (value, None),
            Err(error) => (None, Some(error)),
        };
        if !values::equal(own.get(name), value.as_ref()) {
            patch.insert(name.to_owned(), value.clone().unwrap_or(Value::Null));
            match value {
                Some(value) => own.insert(name.to_owned(), value),
                None => own.remove(name),
            };
        }
        let mut entry = Map::new();
        entry.insert("hash".into(), Value::from(hash));
        entry.insert("at".into(), Value::from(now));
        if config.read_after(name) {
            entry.insert("of".into(), Value::from(field.stamp()));
        }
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

// taken is a value a function gave as its field's row will hold it, None
// for null, or why the field's type refuses it.
fn taken(field: &FormulaField, value: &Value) -> Result<Option<Value>, String> {
    let issues = output_issues(&field.name, &field.type_name, &field.output, value);
    if let Some(issue) = issues.into_iter().next() {
        return Err(issue.message);
    }
    if value.is_null() {
        return Ok(None);
    }
    if !field.date_time {
        return Ok(Some(value.clone()));
    }
    match instant_of(value) {
        Some(instant) => Ok(Some(instant)),
        None => Err("expected a date-time of a year from 1 to 9999".to_owned()),
    }
}

// instant_of is a date-time a function gave in the form its host holds
// one: whole epoch milliseconds, a fraction dropped as JavaScript's Date
// and the adapters drop it, or its ISO text. A field settled under any
// other form would read back as another value than the one what reads it
// was settled under. None for one no row holds, whose write would fail.
fn instant_of(value: &Value) -> Option<Value> {
    let held = |ms: &i64| INSTANTS.contains(ms);
    match value {
        Value::Number(ms) => ms
            .as_f64()
            .map(|ms| ms.trunc() as i64)
            .filter(held)
            .map(Value::from),
        Value::String(text) => parse_date_time(text)
            .filter(held)
            .and_then(civil::iso_of)
            .map(Value::from),
        _ => None,
    }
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

// staleFormulas lists the rows that hold a stale field a settle can take,
// in key order, each as pending answers it: the rows whose hasStale flag holds true, or with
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
        prefetch(cx, &page.rows)?;
        for keyed in &page.rows {
            let settled = settled_of(keyed.row.owned(use_id, SETTLED));
            let seen = seen(cx, keyed.row.own.clone(), Some(&keyed.key), &|use_id| {
                position_in(keyed, use_id)
            })?;
            let stale = plan(config, &seen, &settled);
            // A row whose every stale field awaits the row before has
            // nothing to settle yet: that row's settle makes it ready.
            if !ready(&stale) {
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
    if let Some(before) = config.get("before") {
        named_issues(
            "/before",
            before,
            MAX_BEFORE,
            &mut issues,
            schema::text_issues,
        );
    }
    if let Some(lookups) = config.get("lookups") {
        named_issues("/lookups", lookups, MAX_LOOKUPS, &mut issues, lookup_issues);
    }
    if let Some(sets) = config.get("sets") {
        named_issues("/sets", sets, MAX_SETS, &mut issues, set_issues);
    }
    issues
}

// named_issues lists what the rows a config names break: an object of at
// most `max` members, each named as an input can be and held by `entry`.
fn named_issues(
    at: &str,
    given: &Value,
    max: usize,
    issues: &mut Issues,
    entry_issues: fn(&str, &Value, &mut Issues),
) {
    let Some(named) = given.as_object() else {
        issues.push(at, "type", "must be object");
        return;
    };
    if named.len() > max {
        issues.push(
            at,
            "maxProperties",
            format!("must NOT have more than {max} properties"),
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
        entry_issues(&schema::member(at, name), entry, issues);
    }
}

fn lookup_issues(at: &str, entry: &Value, issues: &mut Issues) {
    let Some(members) = entry.as_object() else {
        issues.push(at, "type", "must be object");
        return;
    };
    unknown_keys(at, members, &LOOKUP_KEYS, issues);
    for key in ["schema", "key"] {
        if !members.contains_key(key) {
            issues.push(
                at,
                "required",
                format!("must have required property '{key}'"),
            );
        }
    }
    if let Some(key) = members.get("key") {
        let at = schema::member(at, "key");
        match key.as_object() {
            None => issues.push(at, "type", "must be object"),
            Some(fields) => {
                if fields.is_empty() {
                    issues.push(
                        at.as_str(),
                        "minProperties",
                        "must NOT have fewer than 1 properties",
                    );
                }
                if fields.len() > MAX_KEY {
                    issues.push(
                        at.as_str(),
                        "maxProperties",
                        format!("must NOT have more than {MAX_KEY} properties"),
                    );
                }
                for (field, own) in fields {
                    schema::text_issues(&schema::member(&at, field), own, issues);
                }
            }
        }
    }
    if let Some(table) = members.get("schema") {
        table_issues(schema::member(at, "schema"), table, issues);
    }
}

// table_issues lists what a table's name breaks of its schema.
fn table_issues(at: String, table: &Value, issues: &mut Issues) {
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
    if let Some(or) = members.get("or") {
        let at = schema::member(at, "or");
        match or.as_array() {
            None => issues.push(at, "type", "must be array"),
            Some(conditions) => {
                if conditions.is_empty() {
                    issues.push(at.as_str(), "minItems", "must NOT have fewer than 1 items");
                }
                if conditions.len() > MAX_OR {
                    issues.push(
                        at.as_str(),
                        "maxItems",
                        format!("must NOT have more than {MAX_OR} items"),
                    );
                }
                for (i, held) in conditions.iter().enumerate() {
                    condition_issues(format!("{at}/{i}"), held, issues);
                }
            }
        }
    }
    if let Some(table) = members.get("schema") {
        table_issues(schema::member(at, "schema"), table, issues);
    }
    if let Some(held) = members.get("where") {
        condition_issues(schema::member(at, "where"), held, issues);
    }
}

// condition_issues lists what a set's where, or one of its or, breaks: an
// object of a field or more, each with its tests.
fn condition_issues(at: String, held: &Value, issues: &mut Issues) {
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
            failed: Vec::new(),
            unsettled: Vec::new(),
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
