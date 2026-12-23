//! What the handler reads of each behavior's declaration file: the owned
//! fields a use adds to its type, each with its type and whether it may
//! hold no value, the field a field anchor's value is, the sub-tables, the
//! operations and whether it arms deadlines, hears its row's writes or
//! emits events. The core's own [`superschematic_rules::Declaration`]
//! holds no field types, which a row's response, a filter and a publish's
//! check of the rows read.

use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};
use serde_json::Value;

/// One owned field a behavior declares.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct DeclaredField {
    pub name: String,
    /// Its IR type (`string`, `Temporal.DateTime`).
    pub type_name: String,
    /// Whether a row may hold no value of it, as Reconcile's `observed`
    /// may (D104). Only a value field is held to one: every other owned
    /// field is a column that takes NULL.
    pub optional: bool,
    /// Whether a create gives its value (`"fromCreate": true`, D147: Aliased's
    /// `name`), which the core sets on the new row; only a value field is.
    pub from_create: bool,
    pub description: String,
}

/// One sub-table a behavior declares: its name, its key field, its other
/// fields, and whether it is kept for the type's table as a whole rather
/// than per row (`"scope": "schema"`, D103's step 4: Numbering's
/// `counts`), its rows in the layout's shared table.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct DeclaredTable {
    pub name: String,
    pub key: String,
    pub fields: Vec<DeclaredField>,
    pub shared: bool,
}

/// One operation a behavior declares.
#[derive(Clone, Debug, PartialEq)]
pub struct DeclaredOperation {
    pub name: String,
    pub writes: bool,
    /// An operation of the table as a whole (`"scope": "schema"`, D104).
    pub table: bool,
    /// A writing operation that writes only the caller's own state and is
    /// asked of the policy as a read (`"asks": "read"`, D77: Comments'
    /// markRead and follow).
    pub asks_read: bool,
    /// The level of a row's audience its caller needs, as the file gives it
    /// (`"level"`, #1324: Comments' `post` is `comment`); empty for none,
    /// which is `read` for one that reads or asks read and `edit` for one
    /// that writes ([`crate::audience::Audience::operation_needs`]).
    pub level: String,
    pub description: String,
    /// Its parameters' JSON Schema, as the file gives it.
    pub params: Value,
    /// Its tool's MCP invocation policy, as the file gives it
    /// (`"invocationPolicy"`: `ask`, or a value of an extension's policy
    /// such as acme's `always`); empty for none, which is the policy's
    /// default (D93). [`Declarations::invocation_policy`] reads it.
    pub invocation: String,
}

/// A behavior's declaration, as much of it as the handler reads.
#[derive(Clone, Debug, PartialEq)]
pub struct Declared {
    pub name: String,
    pub description: String,
    /// The field a field anchor's value is (Workflow's `status`).
    pub value: Option<String>,
    /// The owned fields with a type: the columns a use adds. A field the
    /// file gives no type is one the behavior computes at a read (Timers'
    /// `deadlines`), which no row holds.
    pub fields: Vec<DeclaredField>,
    pub tables: Vec<DeclaredTable>,
    pub operations: Vec<DeclaredOperation>,
    pub arms_deadlines: bool,
    pub hears_changes: bool,
    pub events: Vec<String>,
    /// The fields the file gives no type: the ones the behavior computes
    /// at a read (Timers' `deadlines`, Rollups' `values`), which no row
    /// holds and a get and a list show.
    pub computed: Vec<String>,
}

impl Declared {
    /// Whether the behavior declares a sub-table kept per row, whose rows
    /// sit in its shared sub-table.
    pub fn has_row_tables(&self) -> bool {
        self.tables.iter().any(|table| !table.shared)
    }
}

/// The MCP invocation policy a build's tools carry (D81, D93): the key a
/// tool's `_meta` writes it under, the values it allows, the value a tool
/// that names none gets, and the values whose tools an MCP endpoint runs
/// only once the person confirms the call. It is the registry's
/// `ToolInvocationPolicy`, as `apigen` reads it: the core's
/// ([`InvocationPolicy::core`]) unless an extension registered its own
/// (`Registry.RegisterToolInvocationPolicy`, acme's `confirm`: `never` or
/// `always`), which a host hands its declarations with
/// [`Declarations::with_invocation_policy`].
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct InvocationPolicy {
    /// The registering extension's name; empty for the core's.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub extension: String,
    /// The key a tool's `_meta` names its policy by.
    pub key: String,
    /// The values the policy allows, in order.
    pub values: Vec<String>,
    /// The value a tool gets when its declaration names none.
    pub default: String,
    /// The values whose tools confirm; empty confirms every value but
    /// [`InvocationPolicy::default`].
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub confirm: Vec<String>,
}

impl Default for InvocationPolicy {
    fn default() -> Self {
        Self::core()
    }
}

/// The keys an `@mcp` record already uses, which a policy's key may not be
/// (`ir.ValidateMCPInvocationKey`).
const RESERVED_KEYS: &[&str] = &[
    "handle",
    "hidden",
    "hiddenReason",
    "hiddenBy",
    "reason",
    "additive",
    "task",
    "_meta",
    "name",
    "description",
    "icon",
    "annotations",
];

impl InvocationPolicy {
    /// The core's policy: `invocationPolicy`, `auto` or `ask`, `auto` by
    /// default, `ask` confirmed (`apigen.DefaultToolInvocationPolicy`).
    pub fn core() -> Self {
        InvocationPolicy {
            extension: String::new(),
            key: "invocationPolicy".to_owned(),
            values: vec!["auto".to_owned(), "ask".to_owned()],
            default: "auto".to_owned(),
            confirm: vec!["ask".to_owned()],
        }
    }

    /// Checks the policy's own shape as the registry does
    /// (`ToolInvocationPolicy.Validate`): a key that is a letter then
    /// letters, digits or underscores, and no key `@mcp` uses; at least
    /// one value, each lowercase letters, digits, `_` or `-` from a letter,
    /// and each once; a default among them; and confirmed values among
    /// them, each once.
    pub fn validate(&self) -> Result<(), String> {
        let key = &self.key;
        let mut chars = key.chars();
        let well_formed = chars.next().is_some_and(|c| c.is_ascii_alphabetic())
            && chars.all(|c| c.is_ascii_alphanumeric() || c == '_');
        if !well_formed {
            return Err(format!(
                "invocation policy key {key:?} must be a letter followed by letters, digits or underscores"
            ));
        }
        if RESERVED_KEYS.contains(&key.as_str()) {
            return Err(format!(
                "invocation policy key {key:?} is a key @mcp already uses"
            ));
        }
        if self.values.is_empty() {
            return Err(format!("invocation policy {key} lists no values"));
        }
        for (index, value) in self.values.iter().enumerate() {
            let mut chars = value.chars();
            let well_formed = chars.next().is_some_and(|c| c.is_ascii_lowercase())
                && chars
                    .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == '_' || c == '-');
            if !well_formed {
                return Err(format!(
                    "invocation policy {key} value {value:?} must be lowercase letters, digits, underscores or hyphens, starting with a letter"
                ));
            }
            if self.values[..index].contains(value) {
                return Err(format!("invocation policy {key} lists {value:?} twice"));
            }
        }
        if !self.values.contains(&self.default) {
            return Err(format!(
                "invocation policy {key} default {:?} is not one of its values",
                self.default
            ));
        }
        for (index, value) in self.confirm.iter().enumerate() {
            if !self.values.contains(value) {
                return Err(format!(
                    "invocation policy {key} confirms {value:?}, which is not one of its values"
                ));
            }
            if self.confirm[..index].contains(value) {
                return Err(format!("invocation policy {key} confirms {value:?} twice"));
            }
        }
        Ok(())
    }

    /// A tool's value: the one its declaration gives, or the default for
    /// none.
    pub fn value_of<'a>(&'a self, declared: &'a str) -> &'a str {
        if declared.is_empty() {
            &self.default
        } else {
            declared
        }
    }

    /// Whether an MCP endpoint runs a tool whose policy is `value` only
    /// once the person confirms the call (D93): `value` is one of
    /// [`InvocationPolicy::confirm`], or, with none listed, a value other
    /// than the default (`ToolInvocationPolicy.Confirms`). Empty is the
    /// default. A value the policy does not hold, which a compiler would
    /// have refused (acme's `always` read under the core's policy),
    /// confirms: ask before more calls rather than fewer.
    pub fn confirms(&self, value: &str) -> bool {
        let value = self.value_of(value);
        if !self.values.iter().any(|known| known == value) {
            return true;
        }
        if self.confirm.is_empty() {
            value != self.default
        } else {
            self.confirm.iter().any(|confirmed| confirmed == value)
        }
    }
}

/// The declarations of the behaviors a core runs, by name, and the
/// invocation policy their operations' tools are read by.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Declarations {
    by_name: BTreeMap<String, Declared>,
    invocation: InvocationPolicy,
}

impl Declarations {
    /// The declarations of the behaviors ported onto the core
    /// (`superschematic_rules_behaviors::DECLARATIONS`).
    pub fn ported() -> Self {
        Self::from_files(superschematic_rules_behaviors::DECLARATIONS)
            .expect("the core's declaration files read")
    }

    /// The declarations of the behaviors ported onto the core and of the
    /// declarative behaviors (D103's step 5) a host hands its core
    /// (`superschematic_rules_behaviors::core_declaring`), each file whole.
    pub fn ported_with(declared: &[Value]) -> Result<Self, String> {
        let texts: Vec<String> = declared.iter().map(Value::to_string).collect();
        Self::from_files(
            superschematic_rules_behaviors::DECLARATIONS
                .iter()
                .copied()
                .chain(texts.iter().map(String::as_str)),
        )
    }

    /// The declarations read from declaration files' text, a project's own
    /// behaviors' among them.
    pub fn from_files<'a>(files: impl IntoIterator<Item = &'a str>) -> Result<Self, String> {
        let mut by_name = BTreeMap::new();
        for text in files {
            let file: Value = serde_json::from_str(text)
                .map_err(|error| format!("a declaration file is no JSON: {error}"))?;
            let declared = read(&file)?;
            by_name.insert(declared.name.clone(), declared);
        }
        Ok(Declarations {
            by_name,
            invocation: InvocationPolicy::core(),
        })
    }

    /// The declarations with an extension's invocation policy in place of
    /// the core's, as the registry the host's compiler assembles holds it
    /// (D93): each operation's tool carries its declared value, or the
    /// policy's default, under the policy's key, and confirms as the policy
    /// says. A policy whose shape the registry would refuse is refused.
    pub fn with_invocation_policy(mut self, policy: InvocationPolicy) -> Result<Self, String> {
        policy.validate()?;
        self.invocation = policy;
        Ok(self)
    }

    /// The invocation policy the tools are read by: the core's unless the
    /// host gave an extension's.
    pub fn invocation_policy(&self) -> &InvocationPolicy {
        &self.invocation
    }

    /// A behavior's declaration.
    pub fn get(&self, name: &str) -> Option<&Declared> {
        self.by_name.get(name)
    }

    /// Every declaration, by name.
    pub fn iter(&self) -> impl Iterator<Item = &Declared> {
        self.by_name.values()
    }
}

fn text(value: Option<&Value>) -> String {
    value.and_then(Value::as_str).unwrap_or_default().to_owned()
}

fn list<'a>(file: &'a Value, name: &str) -> &'a [Value] {
    file.get(name)
        .and_then(Value::as_array)
        .map_or(&[], Vec::as_slice)
}

fn fields(entries: &[Value]) -> Vec<DeclaredField> {
    entries
        .iter()
        .filter_map(|field| {
            Some(DeclaredField {
                name: field.get("name")?.as_str()?.to_owned(),
                type_name: field.get("type")?.as_str()?.to_owned(),
                optional: field.get("optional") == Some(&Value::Bool(true)),
                from_create: field.get("fromCreate") == Some(&Value::Bool(true)),
                description: text(field.get("description")),
            })
        })
        .collect()
}

fn read(file: &Value) -> Result<Declared, String> {
    let name = file
        .get("name")
        .and_then(Value::as_str)
        .ok_or("a declaration file names no behavior")?
        .to_owned();
    let tables = list(file, "tables")
        .iter()
        .map(|table| {
            let key = text(table.get("key"));
            DeclaredTable {
                name: text(table.get("name")),
                fields: fields(list(table, "fields"))
                    .into_iter()
                    .filter(|field| field.name != key)
                    .collect(),
                key,
                shared: table.get("scope").and_then(Value::as_str) == Some("schema"),
            }
        })
        .collect();
    let operations = list(file, "operations")
        .iter()
        .filter_map(|operation| {
            let scope = operation.get("scope").and_then(Value::as_str);
            // An operation of a namespace has no table to run on.
            if scope == Some("namespace") {
                return None;
            }
            Some(DeclaredOperation {
                name: text(operation.get("name")),
                writes: operation.get("writes") == Some(&Value::Bool(true)),
                table: scope == Some("schema"),
                asks_read: operation.get("asks").and_then(Value::as_str) == Some("read"),
                level: text(operation.get("level")),
                description: text(operation.get("description")),
                params: operation
                    .get("paramsSchema")
                    .cloned()
                    .unwrap_or(Value::Null),
                invocation: text(operation.get("invocationPolicy")),
            })
        })
        .collect();
    Ok(Declared {
        description: text(file.get("description")),
        value: file.get("value").and_then(Value::as_str).map(str::to_owned),
        fields: fields(list(file, "fields")),
        tables,
        operations,
        arms_deadlines: file.get("armsDeadlines") == Some(&Value::Bool(true)),
        hears_changes: file.get("hearsChanges") == Some(&Value::Bool(true)),
        events: list(file, "events")
            .iter()
            .filter_map(|event| {
                event
                    .get("kind")
                    .or_else(|| event.get("name"))
                    .and_then(Value::as_str)
                    .map(str::to_owned)
            })
            .collect(),
        computed: list(file, "fields")
            .iter()
            .filter(|field| field.get("type").is_none())
            .filter_map(|field| field.get("name").and_then(Value::as_str))
            .map(str::to_owned)
            .collect(),
        name,
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_ported_behaviors_declare_their_fields_with_types() {
        let declarations = Declarations::ported();
        let workflow = declarations.get("Workflow").expect("Workflow");
        assert_eq!(workflow.value.as_deref(), Some("status"));
        let names: Vec<(&str, &str)> = workflow
            .fields
            .iter()
            .map(|field| (field.name.as_str(), field.type_name.as_str()))
            .collect();
        assert_eq!(
            names,
            [("status", "string"), ("enteredAt", "Temporal.DateTime")]
        );
        let timers = declarations.get("Timers").expect("Timers");
        assert!(timers.fields.is_empty(), "deadlines is computed");
        assert_eq!(timers.computed, ["deadlines"]);
        assert!(timers.arms_deadlines && timers.hears_changes);
        assert_eq!(timers.tables[0].name, "deadlines");
        assert_eq!(timers.tables[0].key, "name");
        let reconcile = declarations.get("Reconcile").expect("Reconcile");
        assert!(reconcile.fields[0].optional);
        let pool = declarations.get("Pool").expect("Pool");
        assert!(pool.operations.iter().any(|operation| operation.table));
        let schedules = declarations.get("Schedules").expect("Schedules");
        assert_eq!(schedules.events, ["run"]);
        let numbering = declarations.get("Numbering").expect("Numbering");
        assert_eq!(numbering.tables[0].name, "counts");
        assert!(numbering.tables[0].shared && !numbering.has_row_tables());
        let revisions = declarations.get("Revisions").expect("Revisions");
        assert!(revisions.has_row_tables());
        assert_eq!(
            declarations.iter().count(),
            superschematic_rules_behaviors::NAMES.len()
        );
    }
}
