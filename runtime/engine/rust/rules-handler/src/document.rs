//! A schema document as development mode reads it (D117): a schema-file
//! document in the JSON data form `format --to=json` writes, whose
//! instance type is a table. The instance type is the document's type named
//! like the document, or its only type; a document that is itself a type
//! (`{ "name", "fields", "behaviors" }`) is that type.
//!
//! The type's fields are its own: each one's IR type, whether it is a list,
//! required, unique, the type's key, a to-one relation, and the validate
//! rules a column's CHECK holds (lengths, bounds). Its `behaviors` are its
//! uses, each anchored on a field (`field`, the field form
//! `status: Workflow<{ ... }>`) or on the type (the `implements` form, and a
//! General schema's `@behavior` form, which publishes as the table `format
//! --to=ts` writes it as). A use with no field of a behavior whose
//! declaration names a value field is anchored on a field of that name, as
//! that table has it: a General schema's Workflow is the field `status`
//! (D117). Each use adds the owned fields its behavior declares, named as a
//! table names their columns' fields: a field anchor's value is the field
//! itself (`status`), its other fields the field's name then theirs
//! (`statusEnteredAt`), and a type anchor's fields the behavior's storage
//! key then theirs (`leaseHolder`).
//!
//! A type's `audience` ([`crate::audience`]) adds the columns the loader
//! gives a table that declares `@audience`, whatever the document lists.
//!
//! A type another service defines, whose rows this one's point at (#1325),
//! is read by [`read_borrowed`]: only for what a read of a row needs, and a
//! field with no form here is left out.

use std::sync::Arc;

use serde_json::{json, Map, Value};
use superschematic_rules::{Code, FieldSpec, Refusal, SchemaIssue, TypeSpec, UseSpec};

use crate::audience::Audience;
use crate::declarations::Declarations;

/// What kind of value a field holds, as a column of its IR type does.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Kind {
    Text,
    /// A number of any kind.
    Number,
    /// A whole number (`Generic.Int64`).
    Integer,
    Bool,
    /// A UUID, held in its base62 wire form.
    Uuid,
    /// An instant, held as `toISOString`'s text.
    DateTime,
    /// A calendar date, `YYYY-MM-DD`.
    Date,
    /// Any JSON value.
    Json,
    /// One of an enum's values.
    Enum(Vec<String>),
    /// A JSON object of a type the document declares.
    Object(String),
}

impl Kind {
    /// The ORM's filter operations of a field of this kind, in the order
    /// a filter writes their conditions (`sqlutil.FilterOps`); none for a
    /// list or an object.
    pub fn filter_ops(&self) -> &'static [&'static str] {
        match self {
            Kind::Uuid | Kind::Bool | Kind::Json | Kind::Enum(_) => {
                &["eq", "ne", "in", "notIn", "isNull"]
            }
            Kind::Text => &["eq", "ne", "in", "notIn", "ilike", "isNull"],
            Kind::Number | Kind::Integer | Kind::DateTime | Kind::Date => &[
                "eq", "ne", "gt", "gte", "lt", "lte", "between", "in", "notIn", "isNull",
            ],
            Kind::Object(_) => &[],
        }
    }

    /// Whether a sort may order by a field of this kind.
    pub fn sorts(&self) -> bool {
        !matches!(self, Kind::Json | Kind::Object(_))
    }
}

/// What a field's relation does when its target row is deleted, as the
/// foreign key sqlgen writes: CASCADE unless the relation says otherwise.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum OnDelete {
    Cascade,
    SetNull,
    Restrict,
}

/// A to-one relation an own field holds the key of, or what a plain ID that a
/// foreign key holds (`ForeignKey`) names.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Relation {
    /// The relation's name, the field the document declares (`project`). A
    /// plain ID's is the field's own, and no path goes through it.
    pub name: String,
    /// The type it points at.
    pub target: String,
    pub on_delete: OnDelete,
}

/// One own field of a type.
#[derive(Clone, Debug, PartialEq)]
pub struct Field {
    /// The member a row holds it under: a relation's `<name>Id`, a plain ID's
    /// own name.
    pub name: String,
    /// Its IR type's name; a relation's is its target's key's, which the
    /// handler sets once it reads the target.
    pub type_name: String,
    pub kind: Kind,
    pub list: bool,
    pub required: bool,
    pub unique: bool,
    /// Whether it is a `Secret<T>`: a write takes it, and no answer holds it
    /// ([`crate::filter::render`]) or is asked by it.
    pub secret: bool,
    pub relation: Option<Relation>,
    pub min_length: Option<u64>,
    pub max_length: Option<u64>,
    pub min: Option<f64>,
    pub max: Option<f64>,
    pub list_min: Option<u64>,
    pub list_max: Option<u64>,
    /// The members of its enum that it may hold (`Validate`'s `in`), by their
    /// wire values; `None` for any.
    pub allowed: Option<Vec<String>>,
    pub default: Option<Value>,
    pub description: String,
    /// Whether the store keeps its value: a resolved column of an audience
    /// ([`crate::audience::Audience`]), which a trigger sets at each write
    /// whatever the write gives it.
    pub kept: bool,
}

impl Field {
    /// Whether the field is a plain ID that a foreign key holds (`ForeignKey`):
    /// one with a relation whose member is the field itself.
    pub fn is_foreign_key(&self) -> bool {
        self.relation
            .as_ref()
            .is_some_and(|relation| relation.name == self.name)
    }

    /// The members of its enum that a value of the field may be, by their wire
    /// values; none for a field of another kind.
    pub fn members(&self) -> &[String] {
        match (&self.kind, &self.allowed) {
            (Kind::Enum(_), Some(allowed)) => allowed,
            (Kind::Enum(values), None) => values,
            _ => &[],
        }
    }
}

/// A type's key: the field the document marks `key`, or `id`, a UUID the
/// host makes, when it marks none.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Key {
    pub name: String,
    pub type_name: String,
    pub kind: Kind,
    /// Whether a create may leave it to the host: a UUID the document
    /// marks `autoGenerated`, or the implicit `id`.
    pub auto: bool,
    /// Whether the one the host makes is a version 7 UUID (`uuidVersion`),
    /// which begins with the time, and not all random.
    pub by_time: bool,
}

/// One owned field a use adds to its type.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Owned {
    pub use_id: String,
    /// Its declared name (`enteredAt`).
    pub name: String,
    /// The field a row's response and a filter name it by
    /// (`statusEnteredAt`).
    pub field: String,
    pub type_name: String,
    /// The use's value field, whose column is the anchor's own.
    pub value: bool,
    /// Whether a row may hold no value of it: every owned field but a
    /// value field the declaration does not mark optional.
    pub optional: bool,
    /// Whether a create gives it: the use's value field, which the
    /// declaration takes from a create (`fromCreate`, D147: Aliased's
    /// name). A create's member of it is the value the core sets on the
    /// new row; an update's is refused as any owned field's is.
    pub from_create: bool,
}

impl Owned {
    /// What kind of value it holds; an instant as the core keeps it, epoch
    /// milliseconds.
    pub fn kind(&self) -> Kind {
        kind_of_ir(&self.type_name).unwrap_or(Kind::Json)
    }
}

/// One use of a behavior on a type.
#[derive(Clone, Debug, PartialEq)]
pub struct Use {
    pub spec: UseSpec,
    /// Its index in the document's `behaviors`.
    pub index: usize,
}

impl Use {
    pub fn id(&self) -> &str {
        self.spec.id()
    }
}

/// One unique key of a type: its own field names and, for a partial unique
/// index, the raw SQL `where` predicate over the table's columns.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Unique {
    pub fields: Vec<String>,
    pub predicate: Option<String>,
    /// Whether the index is over an SQL expression of the fields
    /// (`lower(email)`), which two rows of different values may share.
    pub expression: bool,
}

/// A type as development mode runs it: its name, the document it was read
/// from, its key, its own fields, its uses and their owned fields, its
/// unique keys, and the type as the core runs it.
#[derive(Clone, Debug, PartialEq)]
pub struct Model {
    pub name: String,
    pub document: Arc<Value>,
    /// The pointer into the document at which the type sits.
    pub at: String,
    pub key: Key,
    pub fields: Vec<Field>,
    pub uses: Vec<Use>,
    pub owned: Vec<Owned>,
    /// Each unique key, by own field names (and optional partial index
    /// predicate): a field's `unique` and an index's `unique`.
    pub uniques: Vec<Unique>,
    /// The type's `@audience` (D156): who reads, comments on and changes a
    /// row. Its columns are among `fields`.
    pub audience: Option<Audience>,
    /// The members of the document that ask for tables beside the type's
    /// own ([`TABLE_FEATURES`]), which only a store of tables keeps.
    pub table_features: Vec<&'static str>,
}

impl Model {
    /// An own field by the member a row holds it under.
    pub fn field(&self, name: &str) -> Option<&Field> {
        self.fields.iter().find(|field| field.name == name)
    }

    /// An own field by its relation's name: none for a plain ID.
    pub fn relation(&self, name: &str) -> Option<&Field> {
        self.fields.iter().find(|field| {
            field
                .relation
                .as_ref()
                .is_some_and(|relation| relation.name == name && !field.is_foreign_key())
        })
    }

    /// An owned field by the name a row's response gives it.
    pub fn owned_field(&self, field: &str) -> Option<&Owned> {
        self.owned.iter().find(|owned| owned.field == field)
    }

    /// A use by its id.
    pub fn use_of(&self, id: &str) -> Option<&Use> {
        self.uses.iter().find(|used| used.id() == id)
    }

    /// The type as the core runs it: its uses in order and its own fields,
    /// an instant's marked, a relation's naming it, and a field a Derived
    /// use derives or a Formulas use computes carrying its JSON Schema (D73,
    /// #1312, [`derived_output`], `formula_output`). On a type that composes
    /// Revisions each says whether a restore leaves it and whether it takes
    /// no null, as a table's layout does (#1360). A `Secret<T>` field says
    /// that no operation's result holds it.
    pub fn spec(&self) -> TypeSpec {
        let mut spec = TypeSpec::new(&self.name);
        for used in &self.uses {
            spec = spec.with(used.spec.clone());
        }
        let writes = |behavior: &str, field: &Field| {
            self.use_on_type(behavior)
                .and_then(|used| used.spec.config.as_ref()?.get("fields")?.get(&field.name))
                .is_some()
        };
        let unrestored = self.use_on_type("Revisions").map(|_| self.unrestored());
        for field in &self.fields {
            let relation = field.relation.as_ref();
            let mut entry = match relation.filter(|_| !field.is_foreign_key()) {
                Some(relation) => FieldSpec::relation(
                    &field.name,
                    &field.type_name,
                    &relation.name,
                    &relation.target,
                ),
                None => FieldSpec::new(&field.name, &field.type_name),
            };
            entry.date_time = field.kind == Kind::DateTime && !field.list;
            if writes("Derived", field) {
                entry = entry.with_schema(derived_output(field));
            } else if writes("Formulas", field) {
                entry = entry.with_schema(self.formula_output(field));
            }
            entry.secret = field.secret;
            if let Some(unrestored) = &unrestored {
                entry.unrestored = unrestored.contains(&field.name);
                entry.required = field.required && !entry.unrestored;
            }
            spec = spec.with_field(entry);
        }
        spec
    }
}

impl Model {
    // formula_output is the JSON Schema of a field a Formulas use computes:
    // derived_output's, but an integer for a scalar of whole numbers
    // whatever its name (Finance.Money), whose column on Postgres refuses a
    // fraction and with it the write (#1314). A Derived field's stays a
    // number, since its text is in the hash its derivation is kept under.
    fn formula_output(&self, field: &Field) -> Value {
        let mut output = derived_output(field);
        let holds = [
            "scalars",
            field.type_name.as_str(),
            "typeMappings",
            "json_schema",
        ]
        .iter()
        .try_fold(self.document.as_ref(), |at, member| at.get(member));
        if field.kind == Kind::Number && !field.list && holds == Some(&Value::from("integer")) {
            output["type"] = if field.required {
                Value::from("integer")
            } else {
                serde_json::json!(["integer", "null"])
            };
        }
        output
    }

    // use_on_type is the type's use of a behavior on the type itself.
    fn use_on_type(&self, behavior: &str) -> Option<&Use> {
        self.uses
            .iter()
            .find(|used| used.spec.behavior == behavior && used.spec.field().is_none())
    }

    // unrestored are the own fields a restore of an earlier version of a row
    // leaves as they are (#1360), as the compiler's layout names a table's
    // (behaviorlayout's unrestoredFields): the audience's, its owner and the
    // relation it is inherited through, a Tree's parent, the audit fields, a
    // fenced counter, and a field a Formulas use computes.
    fn unrestored(&self) -> Vec<String> {
        let mut out: Vec<String> = AUDIT.iter().map(|name| (*name).to_owned()).collect();
        if let Some(audience) = &self.audience {
            out.extend(audience.fields().into_iter().map(|field| field.name));
            out.push(audience.owner.clone());
            out.extend(audience.parent.as_ref().map(|parent| parent.member.clone()));
        }
        let config = |behavior: &str, member: &str| {
            let config = self.use_on_type(behavior)?.spec.config.as_ref()?;
            config.get(member).cloned()
        };
        if let Some(Value::String(parent)) = config("Tree", "parent") {
            out.extend(self.relation(&parent).map(|field| field.name.clone()));
        }
        if let Some(Value::Object(fields)) = config("Formulas", "fields") {
            out.extend(
                fields
                    .iter()
                    .filter(|(_, field)| field.get("overridable") != Some(&Value::Bool(true)))
                    .map(|(name, _)| name.clone()),
            );
        }
        let declared = self.document.pointer(&format!("{}/fences", self.at));
        out.extend(
            declared
                .or_else(|| self.document.get("fences"))
                .and_then(Value::as_array)
                .into_iter()
                .flatten()
                .filter_map(|fence| fence.get("field")?.as_str().map(str::to_owned)),
        );
        out
    }
}

/// The audit fields, which a write stamps.
const AUDIT: [&str; 6] = [
    "createdAt",
    "createdBy",
    "updatedAt",
    "updatedBy",
    "deletedAt",
    "deletedBy",
];

/// The JSON Schema of a field a Derived use derives (D73): the output a
/// deriver asks for, as the engine's describe and a table's layout write
/// it, so its hash is theirs: a primitive's type and words, an enum's
/// values, any other type a string described by its name, and null
/// admitted where the field is not required; its members in key order.
pub fn derived_output(field: &Field) -> Value {
    let (kind, description) = match field.type_name.as_str() {
        "string" | "String" | "ID" => ("string", "A string value".to_owned()),
        "number" | "Float" => ("number", "A numeric value".to_owned()),
        "boolean" | "Boolean" => ("boolean", "A boolean value (true or false)".to_owned()),
        "Int" => ("integer", "An integer value".to_owned()),
        name => (
            match field.kind {
                Kind::Integer => "integer",
                Kind::Number => "number",
                _ => "string",
            },
            format!("A {name} value"),
        ),
    };
    let mut schema = Map::new();
    schema.insert("description".into(), Value::from(description));
    if matches!(field.kind, Kind::Enum(_)) {
        let mut listed: Vec<Value> = field
            .members()
            .iter()
            .map(|value| Value::from(value.as_str()))
            .collect();
        if !field.required {
            listed.push(Value::Null);
        }
        schema.insert("enum".into(), Value::Array(listed));
    }
    schema.insert(
        "type".into(),
        if field.required {
            Value::from(kind)
        } else {
            serde_json::json!([kind, "null"])
        },
    );
    Value::Object(schema)
}

/// The kind of a builtin IR type or primitive; `None` for any other name.
pub fn kind_of_ir(name: &str) -> Option<Kind> {
    Some(match name {
        "string" | "String" | "ID" => Kind::Text,
        "number" | "Float" | "Generic.Float64" | "Generic.Decimal" => Kind::Number,
        "integer" | "Int" | "Generic.Int64" | "Generic.Int32" => Kind::Integer,
        "boolean" | "Boolean" => Kind::Bool,
        "Identity.UUID" | "Identity.UserID" => Kind::Uuid,
        "Temporal.DateTime" => Kind::DateTime,
        "Temporal.Date" => Kind::Date,
        "Generic.JSON" => Kind::Json,
        _ => return None,
    })
}

/// A behavior's storage key (D103's layout rule): its name lowercased, each
/// run of other characters one `_`.
pub fn storage_key(behavior: &str) -> String {
    let mut out = String::new();
    let mut gap = false;
    for c in behavior.chars() {
        if c.is_ascii_alphanumeric() {
            if gap && !out.is_empty() {
                out.push('_');
            }
            gap = false;
            out.push(c.to_ascii_lowercase());
        } else {
            gap = true;
        }
    }
    out
}

/// A snake-case name in camel case: `workflow_status` is `workflowStatus`.
pub fn camel(snake: &str) -> String {
    let mut out = String::new();
    let mut upper = false;
    for c in snake.chars() {
        if c == '_' {
            upper = !out.is_empty();
        } else if upper {
            out.push(c.to_ascii_uppercase());
            upper = false;
        } else {
            out.push(c);
        }
    }
    out
}

fn capitalized(name: &str) -> String {
    let mut chars = name.chars();
    match chars.next() {
        Some(first) => first.to_uppercase().chain(chars).collect(),
        None => String::new(),
    }
}

/// The field a row's response names an owned field by: a field anchor's
/// value its field, its other fields the field then theirs, and a type
/// anchor's the behavior's storage key in camel case then theirs.
pub fn owned_field_name(anchor: Option<&str>, behavior: &str, name: &str, value: bool) -> String {
    match anchor {
        Some(anchor) if value => anchor.to_owned(),
        Some(anchor) => format!("{anchor}{}", capitalized(name)),
        None => format!("{}{}", camel(&storage_key(behavior)), capitalized(name)),
    }
}

/// Whether a name is one a field may take: a letter or `_`, then letters,
/// digits and `_`.
fn is_name(name: &str) -> bool {
    let mut chars = name.chars();
    chars
        .next()
        .is_some_and(|c| c.is_ascii_alphabetic() || c == '_')
        && chars.all(|c| c.is_ascii_alphanumeric() || c == '_')
}

/// The refusal of a document's issues: `invalid_schema`, as the engine's
/// `SchemaDocumentError`, each issue at a JSON pointer into the document.
pub fn document_refusal(name: &str, issues: Vec<SchemaIssue>) -> Refusal {
    let listed: Vec<String> = issues
        .iter()
        .map(|issue| {
            if issue.path.is_empty() {
                issue.message.clone()
            } else {
                format!("{}: {}", issue.path, issue.message)
            }
        })
        .collect();
    let mut details = Map::new();
    details.insert("issues".into(), json!(issues));
    Refusal {
        class: "SchemaDocumentError".to_owned(),
        details: Some(Box::new(details)),
        ..Refusal::new(
            Code::InvalidSchema,
            format!("schema {name}: {}", listed.join("; ")),
        )
    }
}

fn number(value: Option<&Value>) -> Option<f64> {
    value.and_then(Value::as_f64)
}

fn count(value: Option<&Value>) -> Option<u64> {
    value.and_then(Value::as_u64)
}

/// What one entry of a type's fields reads as: an own field, or the key.
enum Read {
    Field(Box<Field>),
    Key(Key),
}

/// The members of an enum by their wire values: `serializedAs`, or the name
/// of one that has none.
fn wire_values(definition: &Value) -> Vec<String> {
    definition
        .get("values")
        .and_then(Value::as_array)
        .into_iter()
        .flatten()
        .filter_map(|member| {
            ["serializedAs", "value", "name"]
                .iter()
                .filter_map(|key| member.get(key).and_then(Value::as_str))
                .find(|text| !text.is_empty())
                .map(str::to_owned)
        })
        .collect()
}

/// The members of its enum that a field of `kind` may hold (`validateIn`),
/// `None` for any. The build refuses `validateIn` on another field, an empty
/// one, one that names no member or one twice, and one that leaves out the
/// field's default, and the error says which it is.
fn allowed_members(
    entry: &Map<String, Value>,
    kind: &Kind,
    list: bool,
) -> Result<Option<Vec<String>>, String> {
    let Some(named) = entry.get("validateIn").filter(|named| !named.is_null()) else {
        return Ok(None);
    };
    let (Kind::Enum(values), false) = (kind, list) else {
        return Err("names members of an enum, and the field holds no value of one".into());
    };
    let texts: Option<Vec<&str>> = named
        .as_array()
        .and_then(|named| named.iter().map(Value::as_str).collect());
    let Some(named) = texts else {
        return Err("is a list of the members' values, each a text".into());
    };
    if named.is_empty() {
        return Err("names no member, so the field could hold nothing".into());
    }
    if let Some(other) = named
        .iter()
        .find(|name| !values.iter().any(|value| value == *name))
    {
        return Err(format!("\"{other}\" is no member of the field's enum"));
    }
    if let Some((_, twice)) = named
        .iter()
        .enumerate()
        .find(|(index, name)| named[..*index].contains(name))
    {
        return Err(format!("names \"{twice}\" twice"));
    }
    if let Some(default) = entry.get("default").filter(|default| {
        !default.is_null() && !default.as_str().is_some_and(|text| named.contains(&text))
    }) {
        return Err(format!("leaves out {default}, the field's default"));
    }
    Ok(Some(named.into_iter().map(str::to_owned).collect()))
}

/// Whether the UUID that the host makes for a field of `kind` is version 7
/// (`uuidVersion`). The build refuses any other version, and one on a field
/// that nobody makes a UUID for (`given`) and on a secret one, and the error
/// says which it is. The host makes the one of a key alone (`key`).
fn by_time(
    entry: &Map<String, Value>,
    kind: &Kind,
    given: bool,
    secret: bool,
    key: bool,
) -> Result<bool, String> {
    let version = entry
        .get("uuidVersion")
        .filter(|version| !version.is_null());
    match version {
        None => Ok(false),
        Some(version) if version.as_u64() != Some(7) => Err(format!(
            "{version} makes no such UUID: the version is 7, and without it a UUID is random"
        )),
        Some(_) if given || *kind != Kind::Uuid => {
            Err("says how a UUID is made, and nobody makes one for the field".into())
        }
        Some(_) if secret => Err("tells whoever sees the value when the row was made".into()),
        Some(_) if !key => Err("is not served in development and runtime mode yet on a field that is no key: they make the UUID of a key alone".into()),
        Some(_) => Ok(true),
    }
}

/// The scalars, enums and types a document declares, which a field's type
/// may name.
struct Catalog<'d> {
    scalars: Option<&'d Map<String, Value>>,
    enums: Option<&'d Map<String, Value>>,
    types: Option<&'d Map<String, Value>>,
}

/// Whether a field is a plain ID that a foreign key holds: a relation on a
/// field of another type than its target's.
fn is_plain_id(entry: &Value) -> bool {
    let named = |at: &str| {
        entry
            .pointer(at)
            .and_then(Value::as_str)
            .unwrap_or_default()
    };
    let (type_name, target) = (named("/typeRef/name"), named("/relation/type"));
    !type_name.is_empty() && !target.is_empty() && type_name != target
}

/// The member a row holds a field of its document under: a to-one
/// relation's key, else the field's own name, which a plain ID that a foreign
/// key holds keeps.
pub fn member_of(entry: &Value) -> Option<String> {
    let name = entry.get("name").and_then(Value::as_str)?;
    let Some(relation) = entry
        .get("relation")
        .and_then(Value::as_object)
        .filter(|_| !is_plain_id(entry))
    else {
        return Some(name.to_owned());
    };
    Some(
        relation
            .get("field")
            .and_then(Value::as_str)
            .filter(|member| !member.is_empty())
            .map_or_else(|| format!("{name}Id"), str::to_owned),
    )
}

// read_field reads one entry of a type's fields at a path, pushing each
// issue it finds; `None` for an entry that reads as nothing.
fn read_field(
    entry: &Value,
    path: &str,
    catalog: &Catalog<'_>,
    has_key: bool,
    issues: &mut Vec<SchemaIssue>,
) -> Option<Read> {
    let (scalars, enums, types) = (catalog.scalars, catalog.enums, catalog.types);
    let (member, plain) = (member_of(entry), is_plain_id(entry));
    let Some(entry) = entry.as_object() else {
        issues.push(SchemaIssue::new(path, "a field is a JSON object"));
        return None;
    };
    let field_name = entry
        .get("name")
        .and_then(Value::as_str)
        .unwrap_or_default();
    if !is_name(field_name) {
        issues.push(SchemaIssue::new(
            format!("{path}/name"),
            format!("\"{field_name}\" is no field name"),
        ));
        return None;
    }
    let type_ref = entry.get("typeRef").and_then(Value::as_object);
    let type_name = type_ref
        .and_then(|type_ref| type_ref.get("name"))
        .and_then(Value::as_str)
        .unwrap_or_default();
    let list = type_ref
        .and_then(|type_ref| type_ref.get("isArray"))
        .and_then(Value::as_bool)
        .unwrap_or(false);
    let relation = entry.get("relation").and_then(Value::as_object);
    let flag = |name: &str| entry.get(name).and_then(Value::as_bool).unwrap_or(false);
    // A field encrypted at rest is a secret one, as the compiler writes it.
    let secret = flag("secret") || flag("encryptedAtRest");
    if let Some(relation) = relation {
        let target = relation
            .get("type")
            .and_then(Value::as_str)
            .filter(|target| !target.is_empty())
            .unwrap_or(type_name)
            .to_owned();
        if !is_name(&target) {
            issues.push(SchemaIssue::new(
                format!("{path}/relation"),
                format!("the relation names no type it points at (\"{target}\")"),
            ));
            return None;
        }
        // The rules' core finds the row a link names by its key alone, and
        // compares no fields of two rows, so a link that says more is refused:
        // a row that broke it would be saved without a word.
        for (member, what) in [
            (
                "value",
                "a ForeignKey by another field than the key (value)",
            ),
            (
                "within",
                "a link that holds fields equal on both rows (within)",
            ),
        ] {
            let said = match relation.get(member) {
                Some(Value::String(value)) => !value.is_empty(),
                Some(Value::Object(pairs)) => !pairs.is_empty(),
                _ => false,
            };
            if said {
                issues.push(SchemaIssue::new(
                    format!("{path}/relation/{member}"),
                    format!("{what} is not served in development and runtime mode yet: a table with one needs the build's own database and server"),
                ));
            }
        }
        if plain
            && relation
                .get("onDelete")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .is_empty()
        {
            issues.push(SchemaIssue::new(
                format!("{path}/relation/onDelete"),
                format!("a ForeignKey says what a delete of its {target} does: write onDelete"),
            ));
        }
        if list {
            issues.push(SchemaIssue::new(
                format!("{path}/typeRef"),
                "a relation that holds a list of targets is not served in development mode (D103: a Reactions rule reads a to-one relation)",
            ));
            return None;
        }
        // Nobody makes the id that names another row, and it is of no enum.
        if let Err(what) = by_time(entry, &Kind::Uuid, true, secret, false) {
            issues.push(SchemaIssue::new(format!("{path}/uuidVersion"), what));
        }
        if let Err(what) = allowed_members(entry, &Kind::Uuid, false) {
            issues.push(SchemaIssue::new(format!("{path}/validateIn"), what));
        }
        let on_delete = match relation
            .get("onDelete")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_ascii_uppercase()
            .as_str()
        {
            "" | "CASCADE" => OnDelete::Cascade,
            "SET NULL" | "SETNULL" => OnDelete::SetNull,
            "RESTRICT" | "NO ACTION" => OnDelete::Restrict,
            other => {
                issues.push(SchemaIssue::new(
                    format!("{path}/relation/onDelete"),
                    format!("\"{other}\" is no ON DELETE action: CASCADE, SET NULL, RESTRICT or NO ACTION"),
                ));
                OnDelete::Cascade
            }
        };
        return Some(Read::Field(Box::new(Field {
            name: member.unwrap_or_default(),
            type_name: if plain { type_name } else { "Identity.UUID" }.to_owned(),
            kind: Kind::Uuid,
            list: false,
            required: flag("required"),
            unique: flag("unique"),
            secret,
            relation: Some(Relation {
                name: field_name.to_owned(),
                target,
                on_delete,
            }),
            min_length: None,
            max_length: None,
            min: None,
            max: None,
            list_min: None,
            list_max: None,
            allowed: None,
            default: None,
            description: entry
                .get("description")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_owned(),
            kept: false,
        })));
    }
    let kind = kind_of_ir(type_name)
        .or_else(|| {
            let scalar = scalars.and_then(|scalars| scalars.get(type_name))?;
            Some(
                match scalar
                    .get("languagePrimitive")
                    .and_then(Value::as_str)
                    .unwrap_or("string")
                {
                    "number" => Kind::Number,
                    "boolean" => Kind::Bool,
                    "object" => Kind::Json,
                    _ => Kind::Text,
                },
            )
        })
        .or_else(|| {
            let found = enums.and_then(|enums| enums.get(type_name))?;
            Some(Kind::Enum(wire_values(found)))
        })
        .or_else(|| {
            types
                .and_then(|types| types.get(type_name))
                .map(|_| Kind::Object(type_name.to_owned()))
        });
    let Some(kind) = kind else {
        issues.push(SchemaIssue::new(
            format!("{path}/typeRef"),
            format!("\"{type_name}\" is no type development mode holds: a primitive, a builtin scalar it knows, or a scalar, an enum or a type of the document"),
        ));
        return None;
    };
    let given = list || !flag("autoGenerated");
    let by_time = by_time(entry, &kind, given, secret, flag("key"))
        .map_err(|what| issues.push(SchemaIssue::new(format!("{path}/uuidVersion"), what)))
        .ok()?;
    let allowed = allowed_members(entry, &kind, list)
        .map_err(|what| issues.push(SchemaIssue::new(format!("{path}/validateIn"), what)))
        .ok()?;
    if flag("key") {
        if has_key {
            issues.push(SchemaIssue::new(
                format!("{path}/key"),
                "a type has one key field",
            ));
            return None;
        }
        if !matches!(kind, Kind::Text | Kind::Uuid) || list {
            issues.push(SchemaIssue::new(
                format!("{path}/key"),
                "a key is a string or a UUID",
            ));
            return None;
        }
        return Some(Read::Key(Key {
            name: field_name.to_owned(),
            type_name: type_name.to_owned(),
            auto: kind == Kind::Uuid && flag("autoGenerated"),
            by_time,
            kind,
        }));
    }
    Some(Read::Field(Box::new(Field {
        name: field_name.to_owned(),
        type_name: type_name.to_owned(),
        kind,
        list,
        required: flag("required"),
        unique: flag("unique"),
        secret,
        relation: None,
        min_length: count(entry.get("validateMinLength")),
        max_length: count(entry.get("validateMaxLength")),
        min: number(entry.get("validateMin")),
        max: number(entry.get("validateMax")),
        list_min: count(entry.get("validateListMin")),
        list_max: count(entry.get("validateListMax")),
        allowed,
        default: entry
            .get("default")
            .cloned()
            .filter(|value| !value.is_null()),
        description: entry
            .get("description")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_owned(),
        kept: false,
    })))
}

/// The members of a document that ask for tables beside the type's own,
/// each with its decorator: the search index, the references and the files
/// of a row.
pub(crate) const TABLE_FEATURES: [(&str, &str); 3] = [
    ("searchable", "@searchable"),
    ("rowReferences", "@references"),
    ("attachments", "@attachments"),
];

/// A document whose types declare no audience, for a store that holds no
/// row to one ([`crate::Reading::Rows`]); `None` for one that declares none.
pub(crate) fn without_audience(document: &Value) -> Option<Value> {
    if document.get("audience").is_none()
        && !document
            .get("types")
            .and_then(Value::as_object)
            .is_some_and(|types| types.values().any(|entry| entry.get("audience").is_some()))
    {
        return None;
    }
    let mut stripped = document.clone();
    if let Some(type_def) = stripped.as_object_mut() {
        type_def.shift_remove("audience");
    }
    if let Some(types) = stripped.get_mut("types").and_then(Value::as_object_mut) {
        for type_def in types.values_mut().filter_map(Value::as_object_mut) {
            type_def.shift_remove("audience");
        }
    }
    Some(stripped)
}

/// Reads a schema document into its instance type's model, with every
/// issue it finds; the behaviors' configs are the core's to check
/// ([`crate::Handler`]'s define).
pub fn read(document: &Value, declarations: &Declarations) -> Result<Model, Refusal> {
    read_as(document, declarations, false, None)
}

/// Reads the document of a type another service defines
/// ([`crate::Version::borrowed`], #1325), whose rows are read and never
/// written here: a field this reader has no form of is left out of the
/// model, and so is what the audience says of a member the document does
/// not hold. Its behaviors and its indexes are that service's own.
pub fn read_borrowed(document: &Value, declarations: &Declarations) -> Result<Model, Refusal> {
    read_as(document, declarations, true, None)
}

#[cfg(test)]
thread_local! {
    pub(crate) static LIVE_READS: std::cell::Cell<usize> = const { std::cell::Cell::new(0) };
}

pub(crate) fn read_live(
    document: &Arc<Value>,
    declarations: &Declarations,
    borrowed: bool,
) -> Result<Model, Refusal> {
    #[cfg(test)]
    LIVE_READS.set(LIVE_READS.get() + 1);
    read_as(document, declarations, borrowed, Some(document))
}

fn read_as(
    document: &Value,
    declarations: &Declarations,
    borrowed: bool,
    shared: Option<&Arc<Value>>,
) -> Result<Model, Refusal> {
    let mut issues: Vec<SchemaIssue> = Vec::new();
    let doc_name = document
        .get("name")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .to_owned();
    let Some(object) = document.as_object() else {
        return Err(document_refusal(
            &doc_name,
            vec![SchemaIssue::new("", "a schema document is a JSON object")],
        ));
    };
    let (at, type_def) = match object.get("types") {
        Some(Value::Object(types)) => {
            let found = types
                .get(&doc_name)
                .map(|found| (doc_name.clone(), found))
                .or_else(|| {
                    (types.len() == 1)
                        .then(|| types.iter().next())
                        .flatten()
                        .map(|(name, found)| (name.clone(), found))
                });
            match found {
                Some((name, found)) => (format!("/types/{name}"), found),
                None => {
                    return Err(document_refusal(
                        &doc_name,
                        vec![SchemaIssue::new(
                            "/types",
                            "the document has no instance type: a type named like the document, or its only type",
                        )],
                    ))
                }
            }
        }
        Some(_) => {
            return Err(document_refusal(
                &doc_name,
                vec![SchemaIssue::new("/types", "must be an object of types")],
            ))
        }
        None => (String::new(), document),
    };
    let Some(type_def) = type_def.as_object() else {
        return Err(document_refusal(
            &doc_name,
            vec![SchemaIssue::new(&at, "a type is a JSON object")],
        ));
    };
    let name = type_def
        .get("name")
        .and_then(Value::as_str)
        .map(str::to_owned)
        .or_else(|| at.strip_prefix("/types/").map(str::to_owned))
        .unwrap_or_default();
    if !is_name(&name) {
        issues.push(SchemaIssue::new(
            format!("{at}/name"),
            format!(
                "the type's name \"{name}\" is no name: a letter or _, then letters, digits and _"
            ),
        ));
    }
    // The rules' core holds no row to a check yet, so a type with one is
    // refused: a row that broke it would be saved without a word.
    if type_def
        .get("checks")
        .and_then(Value::as_array)
        .is_some_and(|checks| !checks.is_empty())
    {
        issues.push(SchemaIssue::new(
            format!("{at}/checks"),
            "a @check is not served in development and runtime mode yet: a table with one needs the build's own database and server",
        ));
    }
    let scalars = object.get("scalars").and_then(Value::as_object);
    let enums = object.get("enums").and_then(Value::as_object);
    let types = object.get("types").and_then(Value::as_object);

    let mut key: Option<Key> = None;
    let mut fields: Vec<Field> = Vec::new();
    let mut uniques: Vec<Unique> = Vec::new();
    let entries = match type_def.get("fields") {
        None => &[][..],
        Some(Value::Array(entries)) => entries.as_slice(),
        Some(_) => {
            issues.push(SchemaIssue::new(
                format!("{at}/fields"),
                "must be a list of fields",
            ));
            &[][..]
        }
    };
    let catalog = Catalog {
        scalars,
        enums,
        types,
    };
    for (index, entry) in entries.iter().enumerate() {
        let path = format!("{at}/fields/{index}");
        let known = issues.len();
        let read = read_field(entry, &path, &catalog, key.is_some(), &mut issues);
        if borrowed && issues.len() > known {
            issues.truncate(known);
            continue;
        }
        match read {
            Some(Read::Key(found)) => key = Some(found),
            Some(Read::Field(field)) => fields.push(*field),
            None => {}
        }
    }
    let audience = Audience::read(
        type_def.get("audience"),
        &format!("{at}/audience"),
        &fields,
        borrowed,
        &mut issues,
    );
    if let Some(audience) = &audience {
        fields.extend(audience.fields());
    }
    let key = key.unwrap_or_else(|| Key {
        name: "id".to_owned(),
        type_name: "Identity.UUID".to_owned(),
        kind: Kind::Uuid,
        auto: true,
        by_time: false,
    });
    for (index, field) in fields.iter().enumerate() {
        if field.name == key.name || fields[..index].iter().any(|other| other.name == field.name) {
            issues.push(SchemaIssue::new(
                format!("{at}/fields"),
                format!("two fields are named {}", field.name),
            ));
        }
        if field.unique {
            uniques.push(Unique {
                fields: vec![field.name.clone()],
                predicate: None,
                expression: false,
            });
        }
    }

    // The uses, each anchored on a field or on the type, and the owned
    // fields each adds.
    let mut uses: Vec<Use> = Vec::new();
    let mut owned: Vec<Owned> = Vec::new();
    let behaviors = match type_def.get("behaviors").filter(|_| !borrowed) {
        None => &[][..],
        Some(Value::Array(entries)) => entries.as_slice(),
        Some(_) => {
            issues.push(SchemaIssue::new(
                format!("{at}/behaviors"),
                "must be a list of behaviors",
            ));
            &[][..]
        }
    };
    for (index, entry) in behaviors.iter().enumerate() {
        let path = format!("{at}/behaviors/{index}");
        let behavior = entry
            .get("name")
            .and_then(Value::as_str)
            .unwrap_or_default();
        if behavior.is_empty() {
            issues.push(SchemaIssue::new(
                &path,
                "a behavior entry names no behavior",
            ));
            continue;
        }
        let config = entry.get("config").cloned();
        // A use with no field of a behavior that declares a value field is
        // anchored on a field of that name: the table `format --to=ts`
        // writes a General schema as has `status: Workflow<{ ... }>`.
        let anchor = entry
            .get("field")
            .and_then(Value::as_str)
            .filter(|field| !field.is_empty())
            .or_else(|| {
                declarations
                    .get(behavior)
                    .and_then(|declared| declared.value.as_deref())
            });
        let spec = match anchor {
            Some(field) => UseSpec::on_field(field, behavior, config),
            None => UseSpec::on_type(behavior, config),
        };
        if let Some(declared) = declarations.get(behavior) {
            for field in &declared.fields {
                let value = anchor.is_some() && declared.value.as_deref() == Some(&field.name);
                owned.push(Owned {
                    use_id: spec.id().to_owned(),
                    name: field.name.clone(),
                    field: owned_field_name(anchor, behavior, &field.name, value),
                    type_name: field.type_name.clone(),
                    optional: !value || field.optional,
                    from_create: value && field.from_create,
                    value,
                });
            }
        }
        uses.push(Use { spec, index });
    }
    for item in &owned {
        let clash = item.field == key.name || fields.iter().any(|field| field.name == item.field);
        if clash {
            issues.push(SchemaIssue::new(
                format!("{at}/fields"),
                format!(
                    "the field {} is {}'s, which the use {} adds",
                    item.field,
                    uses.iter()
                        .find(|used| used.id() == item.use_id)
                        .map_or("", |used| used.spec.behavior.as_str()),
                    item.use_id
                ),
            ));
        }
    }

    // Each unique index, by own fields.
    let indexes = type_def.get("indexes").filter(|_| !borrowed);
    if let Some(indexes) = indexes.and_then(Value::as_array) {
        for (index, entry) in indexes.iter().enumerate() {
            // The holders of a unique key are read among the live rows alone,
            // and a store of rows keeps no deleted one.
            if entry.get("includeDeleted").and_then(Value::as_bool) == Some(true) {
                issues.push(SchemaIssue::new(
                    format!("{at}/indexes/{index}/includeDeleted"),
                    "an index that holds the deleted rows too is not served in development and runtime mode yet: a table with one needs the build's own database and server",
                ));
                continue;
            }
            if entry.get("unique").and_then(Value::as_bool) != Some(true) {
                continue;
            }
            let (keys, expression) = index_fields(entry);
            let unknown: Vec<&String> = keys
                .iter()
                .filter(|name| {
                    !fields
                        .iter()
                        .any(|field| field.name == **name && !field.list)
                })
                .collect();
            if keys.is_empty() || !unknown.is_empty() {
                issues.push(SchemaIssue::new(
                    format!("{at}/indexes/{index}/keys"),
                    "a unique index names one or more of the type's own fields, none a list",
                ));
                continue;
            }
            let predicate = entry
                .get("where")
                .and_then(Value::as_str)
                .map(str::trim)
                .filter(|where_sql| !where_sql.is_empty())
                .map(str::to_owned);
            let unique = Unique {
                fields: keys,
                predicate,
                expression,
            };
            if !uniques.contains(&unique) {
                uniques.push(unique);
            }
        }
    }

    if !issues.is_empty() {
        return Err(document_refusal(&name, issues));
    }
    Ok(Model {
        name,
        document: shared
            .cloned()
            .unwrap_or_else(|| Arc::new(document.clone())),
        at,
        key,
        fields,
        uses,
        owned,
        uniques,
        audience,
        table_features: TABLE_FEATURES
            .iter()
            .map(|(member, _)| *member)
            .filter(|member| type_def.get(*member).is_some_and(|value| !value.is_null()))
            .collect(),
    })
}

/// The fields an index's keys read, each once in the keys' order, and
/// whether one of the keys is an SQL expression. A key is a field's name,
/// after a minus sign in descending order, or an expression with the fields
/// it reads. A document an earlier version published holds the expression
/// beside the keys, which then name the fields it reads.
fn index_fields(index: &Value) -> (Vec<String>, bool) {
    let mut fields: Vec<String> = Vec::new();
    let mut expression = index.get("expression").is_some();
    for key in index
        .get("keys")
        .and_then(Value::as_array)
        .into_iter()
        .flatten()
    {
        let read: Vec<&str> = match key {
            Value::String(name) => vec![name.strip_prefix('-').unwrap_or(name)],
            _ => {
                expression = true;
                key.get("fields")
                    .and_then(Value::as_array)
                    .into_iter()
                    .flatten()
                    .filter_map(Value::as_str)
                    .collect()
            }
        };
        for name in read {
            if !fields.iter().any(|held| held == name) {
                fields.push(name.to_owned());
            }
        }
    }
    (fields, expression)
}

#[cfg(test)]
mod tests {
    use super::*;

    fn declarations() -> Declarations {
        Declarations::ported()
    }

    #[test]
    fn a_general_schema_reads_as_a_table_with_owned_fields() {
        let document = json!({
            "kind": "General",
            "name": "Order",
            "types": {"Order": {
                "name": "Order",
                "behaviors": [
                    {"name": "Workflow", "field": "status", "config": {"states": ["draft", "paid"], "transitions": [{"from": "draft", "to": "paid"}]}},
                    {"name": "Timers", "config": {"deadlines": []}}
                ],
                "fields": [
                    {"name": "title", "typeRef": {"name": "string"}, "required": true, "validateMaxLength": 20},
                    {"name": "placedAt", "typeRef": {"name": "Temporal.DateTime"}},
                    {"name": "customer", "typeRef": {"name": "Customer"}, "relation": {"type": "Customer"}},
                    {"name": "reference", "typeRef": {"name": "string"}, "unique": true}
                ]
            }}
        });
        let model = read(&document, &declarations()).expect("the document reads");
        assert_eq!(model.name, "Order");
        assert_eq!(model.key.name, "id");
        assert!(model.key.auto);
        let names: Vec<&str> = model
            .fields
            .iter()
            .map(|field| field.name.as_str())
            .collect();
        assert_eq!(names, ["title", "placedAt", "customerId", "reference"]);
        let owned: Vec<&str> = model
            .owned
            .iter()
            .map(|owned| owned.field.as_str())
            .collect();
        assert_eq!(owned, ["status", "statusEnteredAt"]);
        assert!(!model.owned[0].optional, "a value field holds a value");
        assert_eq!(
            model.uniques,
            [Unique {
                fields: vec!["reference".to_owned()],
                predicate: None,
                expression: false,
            }]
        );
        let spec = model.spec();
        assert_eq!(spec.uses.len(), 2);
        assert!(spec.field("placedAt").is_some_and(|field| field.date_time));
        assert!(spec.relation("customer").is_some());
    }

    /// A field a Derived use derives carries its JSON Schema in the core's
    /// spec, as the engine's describe wrote it (D73): an enum's values and
    /// null where the field is not required; no other field carries one.
    #[test]
    fn a_derived_field_carries_its_json_schema() {
        let document = json!({
            "kind": "General",
            "name": "Ticket",
            "enums": {"Category": {"name": "Category", "values": [{"name": "billing"}, {"name": "bug"}]}},
            "types": {"Ticket": {
                "name": "Ticket",
                "behaviors": [{"name": "Derived", "config": {"permission": "p", "fields": {
                    "category": {"from": ["subject"], "instruction": "i", "model": "m"},
                    "summary": {"from": ["subject"], "instruction": "i", "model": "m"}}}}],
                "fields": [
                    {"name": "subject", "typeRef": {"name": "string"}, "required": true},
                    {"name": "category", "typeRef": {"name": "Category"}},
                    {"name": "summary", "typeRef": {"name": "string"}}
                ]
            }}
        });
        let spec = read(&document, &declarations())
            .expect("the document reads")
            .spec();
        assert_eq!(
            spec.field("category")
                .and_then(|field| field.schema.clone()),
            Some(
                json!({"description": "A Category value", "enum": ["billing", "bug", null], "type": ["string", "null"]})
            )
        );
        assert_eq!(
            spec.field("summary").and_then(|field| field.schema.clone()),
            Some(json!({"description": "A string value", "type": ["string", "null"]}))
        );
        assert_eq!(
            spec.field("subject").and_then(|field| field.schema.clone()),
            None
        );
    }

    /// A Formulas use's field of whole numbers is an integer (#1314), and a
    /// Derived use's of the same type is the number it was, since a
    /// derivation is kept under a hash of the text: another would derive
    /// every row again, a call to a model each. A date-time is text for both.
    #[test]
    fn a_computed_field_of_whole_numbers_is_an_integer_and_a_derived_one_is_not() {
        let output = |behavior: &str, name: &str| {
            let entry = |field: &str| {
                let mut entry = json!({"from": ["subject"]});
                if behavior == "Derived" {
                    entry["instruction"] = json!("i");
                    entry["model"] = json!("m");
                } else {
                    entry["function"] = json!(field);
                }
                entry
            };
            let document = json!({
                "kind": "General",
                "name": "Ticket",
                "scalars": {
                    "Finance.Money": {"name": "Finance.Money", "languagePrimitive": "number", "typeMappings": {"json_schema": "integer"}},
                    "Generic.Probability": {"name": "Generic.Probability", "languagePrimitive": "number", "typeMappings": {"json_schema": "number"}}
                },
                "types": {"Ticket": {
                    "name": "Ticket",
                    "behaviors": [{"name": behavior, "config": {"permission": "p", "fields": {
                        "fee": entry("fee"), "risk": entry("risk"), "dueAt": entry("dueAt")}}}],
                    "fields": [
                        {"name": "subject", "typeRef": {"name": "string"}},
                        {"name": "fee", "typeRef": {"name": "Finance.Money"}},
                        {"name": "risk", "typeRef": {"name": "Generic.Probability"}},
                        {"name": "dueAt", "typeRef": {"name": "Temporal.DateTime"}}
                    ]
                }}
            });
            let spec = read(&document, &declarations())
                .expect("the document reads")
                .spec();
            let schema = spec.field(name).and_then(|field| field.schema.clone());
            schema.expect("an output").to_string()
        };
        let nullable = |name: &str, kind: &str| {
            format!(r#"{{"description":"A {name} value","type":["{kind}","null"]}}"#)
        };
        for (behavior, fee) in [("Derived", "number"), ("Formulas", "integer")] {
            assert_eq!(output(behavior, "fee"), nullable("Finance.Money", fee));
            assert_eq!(
                output(behavior, "risk"),
                nullable("Generic.Probability", "number")
            );
            assert_eq!(
                output(behavior, "dueAt"),
                nullable("Temporal.DateTime", "string")
            );
        }
    }

    /// A field that holds a part of its enum (`validateIn`) has those members
    /// alone, by their wire values, and one that names no member of it is
    /// refused.
    #[test]
    fn a_field_holds_a_part_of_its_enum_by_the_wire_values() {
        let document = |field: Value| {
            json!({
                "kind": "General",
                "name": "Notice",
                "enums": {"Channel": {"name": "Channel", "values": [
                    {"name": "Email", "serializedAs": "email"}, {"name": "Push", "serializedAs": "push"}, {"name": "sms"}]}},
                "types": {"Notice": {"name": "Notice", "fields": [field]}}
            })
        };
        let model = read(
            &document(json!({"name": "channel", "typeRef": {"name": "Channel"}, "validateIn": ["push", "email"]})),
            &declarations(),
        )
        .expect("the document reads");
        assert_eq!(
            model.fields[0].kind,
            Kind::Enum(["email", "push", "sms"].map(str::to_owned).to_vec())
        );
        assert_eq!(model.fields[0].members(), ["push", "email"]);
        assert_eq!(
            derived_output(&model.fields[0])["enum"],
            json!(["push", "email", null])
        );
        for (field, says) in [
            (
                json!({"name": "channel", "typeRef": {"name": "Channel"}, "validateIn": ["Email"]}),
                "\"Email\" is no member",
            ),
            (
                json!({"name": "channel", "typeRef": {"name": "Channel"}, "validateIn": []}),
                "names no member",
            ),
            (
                json!({"name": "channel", "typeRef": {"name": "Channel"}, "validateIn": ["email", 1]}),
                "each a text",
            ),
            (
                json!({"name": "channel", "typeRef": {"name": "Channel"}, "validateIn": ["email", "push", "email"]}),
                "names \"email\" twice",
            ),
            (
                json!({"name": "channel", "typeRef": {"name": "Channel"}, "validateIn": ["email"], "default": "push"}),
                "leaves out \"push\"",
            ),
            (
                json!({"name": "channel", "typeRef": {"name": "string"}, "validateIn": ["email"]}),
                "holds no value of one",
            ),
            (
                json!({"name": "channel", "typeRef": {"name": "Channel", "isArray": true}, "validateIn": ["email"]}),
                "holds no value of one",
            ),
            (
                json!({"name": "channel", "typeRef": {"name": "Channel"}, "validateIn": ["email"], "default": 1}),
                "leaves out 1",
            ),
            (
                json!({"name": "id", "typeRef": {"name": "string"}, "key": true, "validateIn": ["email"]}),
                "holds no value of one",
            ),
            (
                json!({"name": "author", "typeRef": {"name": "Entry"}, "relation": {"type": "Entry"}, "validateIn": ["email"]}),
                "holds no value of one",
            ),
        ] {
            let refusal = read(&document(field), &declarations()).expect_err("refused");
            assert_eq!(refusal.code, Code::InvalidSchema);
            assert!(refusal.message.contains(says), "{}", refusal.message);
        }
    }

    #[test]
    fn a_type_anchor_names_its_fields_by_its_storage_key() {
        assert_eq!(
            owned_field_name(None, "Lease", "active", false),
            "leaseActive"
        );
        assert_eq!(
            owned_field_name(Some("status"), "Workflow", "status", true),
            "status"
        );
        assert_eq!(storage_key("test.Gate"), "test_gate");
    }

    /// A General schema's Workflow, a use with no field, reads as the
    /// field `status: Workflow<{ ... }>` the table form has (D117,
    /// decision 3): its use is `status` and its fields `status` and
    /// `statusEnteredAt`, and a type with its own `status` is refused.
    /// A behavior with no value field stays on the type.
    #[test]
    fn a_general_workflow_reads_as_the_field_status() {
        let document = json!({
            "kind": "General",
            "name": "Note",
            "types": {"Note": {
                "name": "Note",
                "behaviors": [
                    {"name": "Workflow", "config": {"states": ["draft", "published"], "transitions": [{"from": "draft", "to": "published"}]}},
                    {"name": "Lease", "config": {"ttlMs": 1000}}
                ],
                "fields": [{"name": "title", "typeRef": {"name": "string"}}]
            }}
        });
        let model = read(&document, &declarations()).expect("the document reads");
        let ids: Vec<&str> = model.uses.iter().map(Use::id).collect();
        assert_eq!(ids, ["status", "Lease"]);
        assert_eq!(model.uses[0].spec.field(), Some("status"));
        let owned: Vec<&str> = model
            .owned
            .iter()
            .filter(|owned| owned.use_id == "status")
            .map(|owned| owned.field.as_str())
            .collect();
        assert_eq!(owned, ["status", "statusEnteredAt"]);
        assert!(model.owned_field("leaseHolder").is_some());
        assert!(model.owned_field("workflowStatus").is_none());

        let mut clashing = document;
        clashing["types"]["Note"]["fields"] =
            json!([{"name": "status", "typeRef": {"name": "string"}}]);
        let refusal = read(&clashing, &declarations()).expect_err("refused");
        assert!(
            refusal.message.contains("the field status is Workflow's"),
            "{}",
            refusal.message
        );
    }

    /// A unique index is held by the fields its keys read, in either order
    /// and in an expression; one that reads no field, or one of no such
    /// name, is refused at its keys.
    #[test]
    fn a_unique_index_is_read_by_the_fields_of_its_keys() {
        let document = |keys: Value| {
            json!({
                "name": "Entry",
                "fields": [
                    {"name": "account", "typeRef": {"name": "string"}},
                    {"name": "title", "typeRef": {"name": "string"}}
                ],
                "indexes": [{"keys": keys, "unique": true}]
            })
        };
        let lower = json!({"fields": ["title"], "expression": "lower(title)", "desc": true});
        let length = json!({"fields": ["title"], "expression": "length(title)"});
        for (keys, fields, expression) in [
            (
                json!(["account", "-title"]),
                vec!["account", "title"],
                false,
            ),
            (
                json!(["account", lower, length]),
                vec!["account", "title"],
                true,
            ),
        ] {
            let model = read(&document(keys), &declarations()).expect("the document reads");
            let want = Unique {
                fields: fields.into_iter().map(str::to_owned).collect(),
                predicate: None,
                expression,
            };
            assert_eq!(model.uniques, [want]);
        }
        // As an earlier version published it.
        let mut stored = document(json!(["title"]));
        stored["indexes"][0]["expression"] = json!("lower(title)");
        let model = read(&stored, &declarations()).expect("the document reads");
        assert!(model.uniques[0].expression, "{:?}", model.uniques);
        stored["indexes"][0]["includeDeleted"] = json!(true);
        for unique in [true, false] {
            stored["indexes"][0]["unique"] = json!(unique);
            let refusal = read(&stored, &declarations()).expect_err("refused");
            assert_eq!(refusal.code, Code::InvalidSchema);
            assert!(
                refusal.message.contains("holds the deleted rows too"),
                "{}",
                refusal.message
            );
        }
        for keys in [
            json!([{"fields": [], "expression": "TRUE"}]),
            json!(["-name"]),
            json!([{"fields": ["name"], "expression": "lower(name)"}]),
        ] {
            let refusal = read(&document(keys), &declarations()).expect_err("refused");
            assert_eq!(refusal.code, Code::InvalidSchema);
            assert!(
                refusal.message.contains("a unique index names one or more"),
                "{}",
                refusal.message
            );
        }
    }

    /// A relation on a field of another type than its target's is a plain ID
    /// that a foreign key holds: the member is the field itself, which no path
    /// goes through. A link that says more than the core can hold is refused.
    #[test]
    fn a_plain_id_that_a_foreign_key_holds_keeps_its_name_and_type() {
        let document = |relation: Value| {
            json!({
                "name": "Order",
                "fields": [
                    {"name": "customer", "typeRef": {"name": "Customer"}, "relation": {"type": "Customer"}},
                    {"name": "createdBy", "typeRef": {"name": "Identity.UserID"}, "required": true, "relation": relation}
                ]
            })
        };
        let link = json!({"type": "User", "onDelete": "NO ACTION"});
        let model = read(&document(link), &declarations()).expect("the document reads");
        let names: Vec<&str> = model
            .fields
            .iter()
            .map(|field| field.name.as_str())
            .collect();
        assert_eq!(names, ["customerId", "createdBy"]);
        let field = model.field("createdBy").expect("the plain ID");
        assert!(field.is_foreign_key() && field.required);
        assert_eq!(field.type_name, "Identity.UserID");
        let relation = field.relation.as_ref().expect("what it names");
        assert_eq!(
            (relation.target.as_str(), relation.on_delete),
            ("User", OnDelete::Restrict)
        );
        assert!(model.relation("createdBy").is_none());
        assert!(model.spec().relation("createdBy").is_none());
        assert!(model
            .relation("customer")
            .is_some_and(|field| !field.is_foreign_key()));

        for (relation, says) in [
            (
                json!({"type": "User"}),
                "a ForeignKey says what a delete of its User does: write onDelete",
            ),
            (
                json!({"type": "User", "onDelete": "CASCADE", "value": "email"}),
                "a ForeignKey by another field than the key (value) is not served",
            ),
            (
                json!({"type": "User", "onDelete": "CASCADE", "within": {"customer": "customer"}}),
                "a link that holds fields equal on both rows (within) is not served",
            ),
        ] {
            let refusal = read(&document(relation), &declarations()).expect_err("refused");
            assert_eq!(refusal.code, Code::InvalidSchema);
            assert!(refusal.message.contains(says), "{}", refusal.message);
        }
        let empty = json!({"type": "User", "onDelete": "CASCADE", "value": "", "within": {}});
        read(&document(empty), &declarations()).expect("says no more than its target");
    }

    #[test]
    fn a_type_with_a_check_is_refused_and_one_without_is_read() {
        let document = |checks: Value| {
            json!({
                "name": "Order",
                "fields": [{"name": "title", "typeRef": {"name": "string"}}],
                "checks": checks
            })
        };
        let check = json!({"name": "titled", "require": {"title": {"isNull": false}}, "message": "Give it a title."});
        let refusal = read(&document(json!([check])), &declarations()).expect_err("refused");
        assert_eq!(refusal.code, Code::InvalidSchema);
        assert!(
            refusal.message.contains("a @check is not served"),
            "{}",
            refusal.message
        );
        read(&document(json!([])), &declarations()).expect("no check, so it reads");
    }

    #[test]
    fn a_document_with_unknown_types_and_clashing_fields_is_refused_with_every_issue() {
        let document = json!({
            "name": "Order",
            "fields": [
                {"name": "status", "typeRef": {"name": "string"}},
                {"name": "weight", "typeRef": {"name": "Physics.Mass"}}
            ],
            "behaviors": [{"name": "Workflow", "field": "status"}]
        });
        let refusal = read(&document, &declarations()).expect_err("refused");
        assert_eq!(refusal.code, Code::InvalidSchema);
        assert!(
            refusal.message.contains("Physics.Mass"),
            "{}",
            refusal.message
        );
        assert!(
            refusal.message.contains("the field status is Workflow's"),
            "{}",
            refusal.message
        );
    }

    /// A key is version 7 when the document says so, and any other version, or
    /// one on a field the host makes no UUID for, is refused.
    #[test]
    fn a_uuid_is_version_seven_or_random() {
        let document = |field: Value| json!({"name": "Entry", "fields": [field]});
        let id = |version: Value| json!({"name": "id", "typeRef": {"name": "Identity.UUID"}, "key": true, "autoGenerated": true, "uuidVersion": version});
        for (version, by_time) in [(json!(7), true), (Value::Null, false)] {
            let model = read(&document(id(version)), &declarations()).expect("the document reads");
            assert_eq!(model.key.by_time, by_time);
        }
        for (field, says) in [
            (id(json!(4)), "4 makes no such UUID"),
            (id(json!("7")), "\"7\" makes no such UUID"),
            (
                json!({"name": "id", "typeRef": {"name": "string"}, "key": true, "autoGenerated": true, "uuidVersion": 7}),
                "nobody makes one",
            ),
            (
                json!({"name": "other", "typeRef": {"name": "Identity.UUID"}, "uuidVersion": 7}),
                "nobody makes one",
            ),
            (
                json!({"name": "other", "typeRef": {"name": "Identity.UUID"}, "autoGenerated": true, "secret": true, "uuidVersion": 7}),
                "when the row was made",
            ),
            (
                json!({"name": "stamp", "typeRef": {"name": "Identity.UUID"}, "autoGenerated": true, "required": true, "uuidVersion": 7}),
                "the UUID of a key alone",
            ),
            (
                json!({"name": "author", "typeRef": {"name": "Entry"}, "relation": {"type": "Entry"}, "uuidVersion": 7}),
                "nobody makes one",
            ),
            (id(json!(0)), "0 makes no such UUID"),
        ] {
            let refusal = read(&document(field), &declarations()).expect_err("refused");
            assert_eq!(refusal.code, Code::InvalidSchema);
            assert!(refusal.message.contains(says), "{}", refusal.message);
        }
    }
}
