//! Formulas, own fields a function computes from other own fields of the
//! row (#1312), other formula fields among them (#1313). The config names
//! own fields, each with the fields its function reads, the function's name
//! and optionally a revision. The core runs no function: a host holding the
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
//! are computed at a read from the row alone.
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
    Behavior, Change, ConfigCx, ConfigError, ConfigTarget, Cx, Declaration, GuardRequest, Hook,
    Refusal, Row, SchemaIssue, SubRow, ValidationIssue, Veto, View,
};

use crate::declared;
use crate::derived::{
    constants_of, js_keys, list_issues, output_issues, output_of, params_closed, stringify,
    strings, unknown_keys, whole,
};
use crate::paging::{base64url_decode, base64url_encode, DEFAULT_PAGE_SIZE};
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

const PENDING: &str = "pending";
const SETTLE: &str = "settle";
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

const CONFIG_KEYS: [&str; 2] = ["fields", "permission"];
const FIELD_KEYS: [&str; 4] = ["from", "function", "source", "revision"];

/// One formula field of a Formulas config.
#[derive(Clone, Debug, PartialEq)]
pub struct FormulaField {
    /// The own field the value is written to.
    pub name: String,
    /// The own fields the function reads, in the config's order.
    pub from: Vec<String>,
    /// The formula fields among `from`, in its order.
    pub reads: Vec<String>,
    /// The function's name, which the core only compares; `None` for a
    /// field that gives its source.
    pub function: Option<String>,
    /// The function itself, as JavaScript or TypeScript a host runs (#1314),
    /// which the core only compares; `None` for a field that names one.
    pub source: Option<String>,
    /// The text the author moves when a named function's body changes.
    pub revision: Option<String>,
    /// The field's JSON Schema, as the host gives it: what a value is held
    /// to; `{}` when the host gives none.
    pub output: Value,
    /// The field's IR type's name, which a refusal of its value names.
    pub type_name: String,
}

/// Formulas' config.
#[derive(Clone, Debug, PartialEq)]
pub struct FormulasConfig {
    /// The formula fields in dependency order: each after the fields it
    /// reads, ties in the config's order.
    pub fields: Vec<FormulaField>,
    /// The permission a host needs to read what is pending and to settle.
    pub permission: String,
}

impl FormulaField {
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

    /// Reads a config held to the declaration's configSchema, in the schema
    /// loader's words, and to the type: every formula field an own field of
    /// the type that no behavior anchors, Constants does not keep and the
    /// type does not require, each input an own field other than the field
    /// itself, and no fields that read one another in a circle.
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
        let mut fields = Vec::new();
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
            for input in &from {
                if input.contains('.') {
                    return Err(format!(
                        "fields: {name} reads {input}: a formula reads its row's own fields, and none through a relation"
                    )
                    .into());
                }
                if input == name {
                    return Err(format!("fields: {name} reads itself").into());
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
                function,
                source,
                revision: named("revision"),
                output,
                type_name: spec.type_name.clone(),
            });
        }
        Ok(FormulasConfig {
            fields: ordered(fields)?,
            permission: text(raw, "permission"),
        })
    }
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
    // the use's own settle wrote it.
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
                .filter(|field| values::held(own, &field.name))
                .collect(),
            GuardRequest::Update { patch, writer, .. } if *writer != Some(view.use_id()) => {
                let before = view.own();
                config
                    .fields
                    .iter()
                    .filter(|field| {
                        patch.get(&field.name).is_some_and(|value| {
                            !values::equal(before.get(&field.name), Some(value))
                        })
                    })
                    .collect()
            }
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

    fn operation(&self, cx: &Cx<'_, FormulasConfig>, name: &str, params: &Value) -> Hook<Value> {
        match name {
            PENDING => pending(cx),
            SETTLE => settle(cx, params),
            STALE_FORMULAS => stale_formulas(cx, params),
            _ => Err(cx.defect(format!("{name} is not an operation of {NAME}"))),
        }
    }

    // Every write of the row keeps hasStale and hasError in line with its
    // own fields and what its formulas were settled under.
    fn after_change(&self, cx: &Cx<'_, FormulasConfig>, change: &Change<'_>) -> Hook<()> {
        if matches!(change, Change::Delete) {
            return Ok(());
        }
        let config = cx.config();
        let own = cx.own();
        let settled = settled_of(cx.get(SETTLED).as_ref());
        let has_stale = !plan(config, &own, &settled).is_empty();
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

    // stale and errors, from the row alone. Formulas has no value field, so
    // a use of it is on its type and its id is its name.
    fn read_fields(
        &self,
        config: &FormulasConfig,
        row: &Row,
        _tables: &BTreeMap<String, Vec<SubRow>>,
    ) -> Map<String, Value> {
        let settled = settled_of(row.owned(NAME, SETTLED));
        let stale: Vec<Value> = plan(config, &row.own, &settled)
            .iter()
            .map(|pending| Value::from(pending.field.name.as_str()))
            .collect();
        let mut fields = Map::new();
        fields.insert(STALE.into(), Value::Array(stale));
        fields.insert(ERRORS.into(), Value::Object(errors_of(config, &settled)));
        fields
    }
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
// order, and the formula fields among them whose function failed, which
// hold none.
fn inputs_of<'c>(
    field: &'c FormulaField,
    own: &Map<String, Value>,
    settled: &Map<String, Value>,
) -> (Map<String, Value>, Vec<&'c str>) {
    let mut inputs = Map::new();
    let mut failed = Vec::new();
    for name in &field.from {
        if field.reads.contains(name) && error_in(settled, name).is_some() {
            failed.push(name.as_str());
        } else if values::held(own, name) {
            inputs.insert(name.clone(), own[name.as_str()].clone());
        }
    }
    (inputs, failed)
}

// hash_of is the hash a field is settled under: the SHA-256 of its
// function, its revision, its output, the inputs that hold a value, the
// formula inputs that failed and its source when it gives one, as
// JSON.stringify writes them.
fn hash_of(field: &FormulaField, own: &Map<String, Value>, settled: &Map<String, Value>) -> String {
    let (inputs, failed) = inputs_of(field, own, settled);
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
// and of every own field one reads that is no formula. It moves when the
// config or any such input moves, which is when a value computed before is
// no longer the function's.
fn basis(config: &FormulasConfig, own: &Map<String, Value>) -> String {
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
            if config.field(name).is_none() && values::held(own, name) && !read.contains_key(name) {
                read.insert(name.clone(), own[name.as_str()].clone());
            }
        }
    }
    sha256(&stringify(&json!([formulas, Value::Object(read)])))
}

/// One stale formula field of a row.
struct Pending<'c> {
    field: &'c FormulaField,
    /// The formula fields it reads that are stale too.
    awaits: Vec<&'c str>,
    /// The formula fields it reads that are settled with an error.
    failed: Vec<&'c str>,
}

// plan is the row's stale formula fields in dependency order: one whose
// hash differs from the one it was settled under, and one that reads a
// stale field.
fn plan<'c>(
    config: &'c FormulasConfig,
    own: &Map<String, Value>,
    settled: &Map<String, Value>,
) -> Vec<Pending<'c>> {
    let mut out: Vec<Pending<'c>> = Vec::new();
    for field in &config.fields {
        let awaits: Vec<&str> = field
            .reads
            .iter()
            .map(String::as_str)
            .filter(|input| out.iter().any(|pending| pending.field.name == *input))
            .collect();
        let moved = hash_in(settled, &field.name) != Some(hash_of(field, own, settled).as_str());
        if !moved && awaits.is_empty() {
            continue;
        }
        let failed = field
            .reads
            .iter()
            .map(String::as_str)
            .filter(|input| !awaits.contains(input) && error_in(settled, input).is_some())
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
fn item_json(pending: &Pending<'_>, own: &Map<String, Value>) -> Value {
    let field = pending.field;
    let inputs: Map<String, Value> = field
        .from
        .iter()
        .filter(|name| !pending.failed.contains(&name.as_str()) && values::held(own, name))
        .map(|name| (name.clone(), own[name.as_str()].clone()))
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

fn items_json(pending: &[Pending<'_>], own: &Map<String, Value>) -> Value {
    Value::Array(pending.iter().map(|one| item_json(one, own)).collect())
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
    let own = cx.own();
    let settled = settled_of(cx.get(SETTLED).as_ref());
    let stale = plan(config, &own, &settled);
    Ok(json!({
        "basis": basis(config, &own),
        "items": items_json(&stale, &own),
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
    let mut own = cx.own();
    let presented = params
        .get("basis")
        .and_then(Value::as_str)
        .unwrap_or_default();
    if presented != basis(config, &own) {
        return Err(cx.veto(
            Veto::new(format!(
                "what the formulas of {} read moved since the basis was read: read what is pending again",
                row_of(cx)
            ))
            .with_code("moved"),
        ));
    }
    let before = settled_of(cx.get(SETTLED).as_ref());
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
        // The field's function failed, a field it reads did, or its type
        // refuses the value: it settles with the error and no value.
        let error = if let Some(input) = field
            .reads
            .iter()
            .find(|input| error_in(&settled, input).is_some())
        {
            Some(json!({
                "class": INPUT_CLASS,
                "message": format!("{input}, which it reads, failed"),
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
    let every = params.get("all") == Some(&Value::Bool(true));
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
        for keyed in &page.rows {
            let settled = settled_of(keyed.row.owned(use_id, SETTLED));
            let stale = plan(config, &keyed.row.own, &settled);
            if stale.is_empty() {
                continue;
            }
            found.push((
                keyed.key.clone(),
                json!({
                    "id": keyed.key,
                    "basis": basis(config, &keyed.row.own),
                    "items": items_json(&stale, &keyed.row.own),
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
    for key in CONFIG_KEYS {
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
    issues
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

    fn own(value: Value) -> Map<String, Value> {
        value.as_object().cloned().unwrap_or_default()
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
            "fields: subtotal reads order.rate: a formula reads its row's own fields, and none through a relation"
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
        own: &mut Map<String, Value>,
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
        assert_ne!(basis(&first, &own), basis(&edited, &own));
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
        assert_ne!(basis(&config, &own), basis(&revised, &own));
    }

    #[test]
    fn the_basis_moves_with_an_input_no_formula_computes_and_not_with_a_formulas_value() {
        let config = parse(&chain()).expect("the config parses");
        let mut own = own(json!({ "quantity": 2, "unitPrice": 5 }));
        let first = basis(&config, &own);
        own.insert("subtotal".into(), json!(10));
        assert_eq!(basis(&config, &own), first);
        own.insert("quantity".into(), json!(3));
        assert_ne!(basis(&config, &own), first);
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
