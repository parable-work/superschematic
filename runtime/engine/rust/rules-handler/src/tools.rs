//! What development mode serves about its types besides their rows (D58's
//! tools, D117): the list of live types, and the tools an MCP endpoint
//! offers a caller, made as the engine makes its own. A tool is one
//! request: create, get, list, update and delete of each live type, each
//! operation its uses declare (of a row, or of the table as a whole), and
//! the types' own: `list_schemas`, `describe_schema`, `define_schema` and
//! `publish_schema`. Development mode is where a schema is worked out, so
//! unlike the engine it offers the publish.
//!
//! A tool's handle follows the SDK generators: the type's name in snake
//! case, then the method's (`order_create`, `task_add_blocker`); an
//! operation two uses of a type declare is qualified with the use
//! (`task_review_approve`). A tool the access policy refuses the caller is
//! left out of the caller's list; called by its handle, it is refused as
//! its request is.
//!
//! Each tool comes with its call (`{"kind", "type", "use", "operation"}`),
//! which [`request_of`] turns into the request a call with arguments makes.
//!
//! Each tool's `_meta` carries its MCP invocation policy (D81, D93) under
//! the key of the policy the declarations are read by
//! ([`Declarations::invocation_policy`](crate::Declarations::invocation_policy)):
//! the core's, `invocationPolicy`, unless the host gave an extension's,
//! as acme's `confirm`. An operation's value is what its behavior's
//! declaration says, and every other tool's the policy's default (the
//! core's `auto`), as a compiled API's table operations and behavior
//! operations get it. A tool whose value the policy confirms is marked
//! `"confirm": true` beside its call, and its input schema takes the
//! optional [`CONFIRMATION_ARGUMENT`]: the host's MCP endpoint runs a call
//! of it only once the person confirms the call, as a generated server's
//! does.

use serde_json::{json, Map, Value};
use superschematic_rules::{Action as CoreAction, Refusal};

use crate::access::{Action, Question};
use crate::declarations::InvocationPolicy;
use crate::document::{Kind, Model};
use crate::handler::{done, take, Context, Handler, HandlerStep, Live, Reads, Request};
use crate::row_request::{Kind as RowKind, Source};

/// The JSON Schema dialect a tool's input schema names.
const TOOL_SCHEMA: &str = "https://json-schema.org/draft/2020-12/schema";

/// The key a tool's `_meta` names its invocation policy by: the core's
/// (apigen's `DefaultToolInvocationKey`, D81).
pub const INVOCATION_KEY: &str = "invocationPolicy";

/// The core policy's default: a client runs the tool when a model calls it.
pub const INVOCATION_AUTO: &str = "auto";

/// The core policy's value that confirms (D93): the endpoint runs a call
/// only once the person confirms it.
pub const INVOCATION_ASK: &str = "ask";

/// The `tools/call` argument a confirmation token comes back in, from a
/// client that does not elicit (D93): the HTTP runtimes'
/// `CONFIRMATION_ARGUMENT`.
pub const CONFIRMATION_ARGUMENT: &str = "confirmationToken";

/// Whether an MCP endpoint runs a tool whose value under the core's
/// invocation policy is `value` only once the person confirms the call
/// (D93): `ask` confirms, and `auto` and none do not. A value the core's
/// policy does not hold, such as acme's `always` when the host gave no
/// extension's policy, confirms as well: ask before more calls rather
/// than fewer. [`InvocationPolicy::confirms`] reads a value under an
/// extension's.
pub fn confirms(value: &str) -> bool {
    InvocationPolicy::core().confirms(value)
}

/// The input schema of a tool that confirms, with the optional argument a
/// confirmation token comes back in, described as the HTTP runtimes'
/// `with_confirmation_argument` describes it.
fn with_confirmation_argument(mut schema: Value) -> Value {
    if let Some(properties) = schema.get_mut("properties").and_then(Value::as_object_mut) {
        properties.insert(
            CONFIRMATION_ARGUMENT.to_owned(),
            json!({
                "type": "string",
                "description": "The confirmation token a call of this tool answered with confirmation_required, sent once the person confirms the call; leave it out to ask for one.",
            }),
        );
    }
    schema
}

/// A name in snake case: `TaskList` is `task_list`, `addBlocker`
/// `add_blocker`, each run of other characters one `_`.
pub fn snake_case(name: &str) -> String {
    let mut out = String::new();
    let mut previous_lower = false;
    for c in name.chars() {
        if c.is_ascii_alphanumeric() {
            if c.is_ascii_uppercase() && previous_lower && !out.ends_with('_') {
                out.push('_');
            }
            previous_lower = c.is_ascii_lowercase() || c.is_ascii_digit();
            out.push(c.to_ascii_lowercase());
        } else {
            if !out.is_empty() && !out.ends_with('_') {
                out.push('_');
            }
            previous_lower = false;
        }
    }
    out.trim_end_matches('_').to_owned()
}

fn json_type(kind: &Kind) -> Value {
    match kind {
        Kind::Text | Kind::Uuid | Kind::Date => json!({"type": "string"}),
        Kind::DateTime => json!({"type": "string", "format": "date-time"}),
        Kind::Number => json!({"type": "number"}),
        Kind::Integer => json!({"type": "integer"}),
        Kind::Bool => json!({"type": "boolean"}),
        Kind::Enum(values) => json!({"type": "string", "enum": values}),
        Kind::Object(_) => json!({"type": "object"}),
        Kind::Json => json!({}),
    }
}

/// The JSON Schema of a type's own fields as a write gives them: each
/// field's type, a list's items, and, for a create, the required ones. A
/// field whose value the store keeps is no write's to give.
fn fields_schema(model: &Model, create: bool) -> Value {
    let mut properties = Map::new();
    let mut required = Vec::new();
    let mut key = json_type(&model.key.kind);
    if let Some(entry) = key.as_object_mut() {
        entry.insert(
            "description".into(),
            Value::from(format!("The row's key, {}", model.key.name)),
        );
    }
    if create {
        properties.insert(model.key.name.clone(), key);
        if !model.key.auto {
            required.push(Value::from(model.key.name.as_str()));
        }
    }
    for field in model.fields.iter().filter(|field| !field.kept) {
        let mut schema = json_type(&field.kind);
        if field.allowed.is_some() {
            schema["enum"] = json!(field.members());
        }
        if field.list {
            schema = json!({"type": "array", "items": schema});
        }
        if !field.description.is_empty() {
            if let Some(entry) = schema.as_object_mut() {
                entry.insert(
                    "description".into(),
                    Value::from(field.description.as_str()),
                );
            }
        }
        // A write takes a secret, and no answer holds one.
        if field.secret {
            schema["writeOnly"] = json!(true);
        }
        if create && field.required && field.default.is_none() {
            required.push(Value::from(field.name.as_str()));
        }
        properties.insert(field.name.clone(), schema);
    }
    let mut schema = json!({"type": "object", "properties": properties});
    if !required.is_empty() {
        schema["required"] = Value::Array(required);
    }
    schema
}

pub fn input(properties: Value, required: &[&str]) -> Value {
    let mut schema = json!({
        "$schema": TOOL_SCHEMA,
        "type": "object",
        "properties": properties,
        "additionalProperties": false,
    });
    if !required.is_empty() {
        schema["required"] = json!(required);
    }
    schema
}

// The batch has no fixed model. Its fields and operation parameters
// are specialized below for a tool bound to a live model.
fn row_member(name: &str) -> Value {
    match name {
        "id" => json!({"type": "string", "description": "The row's key"}),
        "data" => {
            json!({"type": "object", "description": "A create's own fields, or an upsert's beside its key"})
        }
        "key" => {
            json!({"type": "object", "description": "The values of one unique key's fields. An upsert updates the row that holds them, and creates one when none does"})
        }
        "behaviors" => {
            json!({"type": "object", "description": "Create parameters for each use, by its id"})
        }
        "patch" => {
            json!({"type": "object", "description": "A merge patch of the row's own fields"})
        }
        "use" => {
            json!({"type": "string", "description": "The use id for an unqualified operation name"})
        }
        "operation" => {
            json!({"type": "string", "description": "An operation's name, or <use>.<operation>"})
        }
        "params" => json!({"type": "object", "description": "An operation's parameters"}),
        "expectedVersion" => {
            json!({"type": "integer", "description": "Apply only if the row is at this version"})
        }
        "preconditions" => {
            json!({"type": "object", "description": "Each use's preconditions by its id"})
        }
        _ => unreachable!("unknown row member {name}"),
    }
}

fn row_input(kind: RowKind, model: &Model, params: Option<&Value>) -> Value {
    let mut properties = Map::new();
    let mut required = Vec::new();
    for (name, needed) in kind.members(true) {
        if needed {
            required.push(name);
        }
        let schema = match (name, params) {
            ("data", _) => fields_schema(model, true),
            ("patch", _) => fields_schema(model, false),
            ("params", Some(params)) => params.clone(),
            _ => row_member(name),
        };
        properties.insert(name.into(), schema);
    }
    input(Value::Object(properties), &required)
}

// Keep a flat properties map for clients that display it. Each branch
// restricts the names and required members to the selected kind.
fn batch_item_schema() -> Value {
    let kinds = RowKind::ALL.map(|kind| kind.spec().name);
    let mut properties = json!({
        "kind": {"type": "string", "enum": kinds},
        "type": {"type": "string", "description": "The row's type"},
    });
    let mut choices = Vec::new();
    for kind in RowKind::ALL {
        let mut allowed = json!({"kind": {"const": kind.spec().name}, "type": {}});
        let mut required = Vec::new();
        for (name, needed) in kind.members(false) {
            if properties.get(name).is_none() {
                properties[name] = row_member(name);
            }
            allowed[name] = json!({});
            if needed {
                required.push(name);
            }
        }
        choices.push(
            json!({"properties": allowed, "required": required, "additionalProperties": false}),
        );
    }
    json!({
        "type": "object",
        "properties": properties,
        "required": ["kind", "type"],
        "oneOf": choices,
    })
}

/// MCP tool behavior hints derived by D123 (`ir.ResolveMCPToolAnnotations`):
/// a read-only tool is never destructive, and a writing tool is destructive
/// unless it declares itself additive. Safety is never inferred from a tool's
/// name or kind.
pub fn annotations(read_only: bool, additive: bool, idempotent: bool) -> Value {
    json!({
        "readOnlyHint": read_only,
        "destructiveHint": !read_only && !additive,
        "idempotentHint": idempotent,
    })
}

/// The `_meta` of a tool whose value under `policy` is `value`, or the
/// policy's default for none: the value under the policy's key.
pub fn invocation_meta(policy: &InvocationPolicy, value: &str) -> Value {
    let mut meta = Map::new();
    meta.insert(
        policy.key.clone(),
        Value::from(policy.value_of(value).to_owned()),
    );
    Value::Object(meta)
}

/// A tool whose invocation policy is `policy`'s default.
pub fn tool(
    policy: &InvocationPolicy,
    name: String,
    title: String,
    description: String,
    input_schema: Value,
    read_only: bool,
    call: Value,
) -> Value {
    tool_asking(
        policy,
        name,
        title,
        description,
        input_schema,
        read_only,
        "",
        call,
    )
}

/// A tool whose invocation policy is `invocation` under `policy`, the
/// policy's default for none; one the policy confirms is marked and takes
/// the confirmation argument.
#[allow(clippy::too_many_arguments)]
fn tool_asking(
    policy: &InvocationPolicy,
    name: String,
    title: String,
    description: String,
    input_schema: Value,
    read_only: bool,
    invocation: &str,
    call: Value,
) -> Value {
    let confirm = policy.confirms(invocation);
    let input_schema = if confirm {
        with_confirmation_argument(input_schema)
    } else {
        input_schema
    };
    let mut entry = json!({
        "tool": {
            "name": name,
            "title": title,
            "description": description,
            "inputSchema": input_schema,
            "annotations": annotations(read_only, false, false),
            "_meta": invocation_meta(policy, invocation),
        },
        "call": call,
    });
    if confirm {
        entry["confirm"] = Value::Bool(true);
    }
    entry
}

/// Only schema metadata lives in the index. Both listing and dispatch
/// evaluate the current policy for the current caller and namespace.
#[derive(Clone, Debug, Default)]
pub(crate) struct Catalog {
    entries: Vec<(Visibility, Value)>,
    by_name: std::collections::BTreeMap<String, Vec<usize>>,
}

#[derive(Clone, Debug)]
enum Visibility {
    Public,
    AnyWrite,
    Row(Action, String),
    Operation(Action, String, String, String),
}

impl Visibility {
    fn allows(&self, handler: &Handler<'_>, live: &Live, context: &Context) -> bool {
        match self {
            Self::Public => true,
            Self::AnyWrite => live
                .served()
                .any(|(name, _)| handler.may(context, Action::Write, name, None)),
            Self::Row(action, name) => handler.may(context, *action, name, None),
            Self::Operation(action, name, behavior, operation) => handler
                .allows_behavior_operation_in(
                    context.namespace(),
                    &context.caller,
                    *action,
                    name,
                    Some(behavior),
                    Some(operation),
                ),
        }
    }
}

impl Catalog {
    fn push(&mut self, visibility: Visibility, entry: Value) {
        let name = entry["tool"]["name"]
            .as_str()
            .expect("tool handles are strings");
        self.by_name
            .entry(name.to_owned())
            .or_default()
            .push(self.entries.len());
        self.entries.push((visibility, entry));
    }
}

impl Handler<'_> {
    /// A use for an operation named without one: the one use of the type
    /// whose declaration declares the operation, of a row or of the table
    /// as the action is.
    pub(crate) fn resolve_use(
        &self,
        model: &Model,
        action: CoreAction,
    ) -> Result<CoreAction, Refusal> {
        let (table, operation) = match &action {
            CoreAction::Operation {
                use_id, operation, ..
            } if use_id.is_empty() => (false, operation.clone()),
            CoreAction::TableOperation {
                use_id, operation, ..
            } if use_id.is_empty() => (true, operation.clone()),
            _ => return Ok(action),
        };
        let declaring: Vec<&str> = model
            .uses
            .iter()
            .filter(|used| {
                self.declarations()
                    .get(&used.spec.behavior)
                    .is_some_and(|declared| {
                        declared
                            .operations
                            .iter()
                            .any(|op| op.name == operation && op.table == table)
                    })
            })
            .map(crate::document::Use::id)
            .collect();
        let found = match declaring.as_slice() {
            [one] => (*one).to_owned(),
            [] => {
                return Err(Refusal::not_found(format!(
                    "{} has no operation {operation}{}",
                    model.name,
                    if table { " of its table" } else { "" }
                )))
            }
            many => {
                return Err(Refusal::invalid_argument(format!(
                    "{} has {operation} on uses {}; name the use as <use>.{operation}",
                    model.name,
                    many.join(", ")
                )))
            }
        };
        Ok(match action {
            CoreAction::Operation {
                key,
                operation,
                params,
                ..
            } => CoreAction::Operation {
                key,
                use_id: found,
                operation,
                params,
            },
            CoreAction::TableOperation {
                operation, params, ..
            } => CoreAction::TableOperation {
                use_id: found,
                operation,
                params,
            },
            other => other,
        })
    }

    fn may(
        &self,
        context: &Context,
        action: Action,
        schema: &str,
        operation: Option<&str>,
    ) -> bool {
        self.policy().allows(
            &Question {
                caller: &context.caller,
                action,
                namespace: context.namespace().to_owned(),
                schema,
                operation,
                behavior: None,
            },
            self.core().matcher(),
        )
    }

    pub(crate) fn types(
        &self,
        context: &Context,
        reads: &mut Reads<'_>,
    ) -> Result<HandlerStep, Refusal> {
        let Some(live) = self.live(reads)? else {
            return Ok(take(reads).wait());
        };
        let namespace = context.namespace();
        let types: Vec<Value> = live
            .served()
            .map(|(name, _)| name)
            .filter(|name| self.may(context, Action::Read, name, None))
            .map(|name| {
                json!({
                    "namespace": namespace,
                    "name": name,
                    "liveVersion": live.versions.get(name).copied().unwrap_or_default(),
                })
            })
            .collect();
        Ok(done(Value::Array(types), Vec::new()))
    }

    pub(crate) fn tools(
        &self,
        context: &Context,
        reads: &mut Reads<'_>,
    ) -> Result<HandlerStep, Refusal> {
        let Some(live) = self.live(reads)? else {
            return Ok(take(reads).wait());
        };
        let catalog = live.catalog.get_or_init(|| self.catalog(&live));
        let visible = catalog
            .entries
            .iter()
            .filter(|(gate, _)| gate.allows(self, &live, context))
            .map(|(_, entry)| entry.clone())
            .collect();
        Ok(done(Value::Array(visible), Vec::new()))
    }

    /// Resolves one tool against a store's current snapshot. The host
    /// selects the namespace and refreshes the snapshot or begins a read
    /// transaction first. Apply the host's own listing filter to each
    /// candidate before taking the first match. A lookup never runs queues.
    pub fn tool_named<S: crate::Store>(
        &self,
        store: &mut S,
        context: &Context,
        name: &str,
        listed: impl Fn(&Value) -> bool,
    ) -> Result<Option<Value>, Refusal> {
        self.admit(&Request::Tools, context)?;
        let prepared = match store.prepared_live(self) {
            Some(live) => live,
            None => {
                let crate::StoreAnswer::Live(versions) = store.read(&crate::StoreRead::Live)?
                else {
                    return Err(Refusal::internal("the store did not answer the live read"));
                };
                self.prepare_versions(context.namespace(), versions)
            }
        };
        let live = prepared.0?;
        let catalog = live.catalog.get_or_init(|| self.catalog(&live));
        let Some(indices) = catalog.by_name.get(name) else {
            return Ok(None);
        };
        // Preserve the first visible declaration when two handles coincide.
        Ok(indices
            .iter()
            .map(|i| &catalog.entries[*i])
            .find(|(gate, entry)| gate.allows(self, &live, context) && listed(entry))
            .map(|(_, entry)| entry.clone()))
    }

    fn catalog(&self, live: &Live) -> Catalog {
        let policy = self.declarations().invocation_policy();
        let mut tools = Catalog::default();
        for entry in [
            tool(
                policy,
                "list_schemas".into(),
                "List schemas".into(),
                "The types with a live version, each with its version.".into(),
                input(json!({}), &[]),
                true,
                json!({"kind": "types"}),
            ),
            tool(
                policy,
                "describe_schema".into(),
                "Describe schema".into(),
                "A type's live version: its key, fields with their filters, owned and computed fields, and each use with its operations.".into(),
                input(json!({"type": {"type": "string"}}), &["type"]),
                true,
                json!({"kind": "describe"}),
            ),
            tool(
                policy,
                "define_schema".into(),
                "Define schema".into(),
                "Keeps a schema document as its type's draft; publish_schema makes it live.".into(),
                input(json!({"document": {"type": "object"}}), &["document"]),
                false,
                json!({"kind": "define"}),
            ),
            tool(
                policy,
                "publish_schema".into(),
                "Publish schema".into(),
                "Makes a type's draft its next version. With no compatibility rule: stored rows the version no longer describes are refused unless discard deletes them, and a renamed field's values carry over when renames names it.".into(),
                input(
                    json!({
                        "type": {"type": "string"},
                        "discard": {"type": "boolean"},
                        "renames": {
                            "type": "array",
                            "description": "The field renames the publish means, as Type.old=Type.new.",
                            "items": {"type": "string"}
                        }
                    }),
                    &["type"],
                ),
                false,
                json!({"kind": "publish"}),
            ),
        ] {
            tools.push(Visibility::Public, entry);
        }
        tools.push(Visibility::AnyWrite, tool(
                policy,
                "batch".into(),
                "Batch".into(),
                format!("Several writes as one: creates, updates, upserts, deletes, restores and operations of rows, of one type or several, applied in order in one transaction, all of them or none. Each item is checked as the request it would be alone, and the first one refused refuses the batch and names the item. At most {} items.", crate::batch::MAX_BATCH_ITEMS),
                input(
                    json!({"items": {
                        "type": "array",
                        "maxItems": crate::batch::MAX_BATCH_ITEMS,
                        "items": batch_item_schema(),
                    }}),
                    &["items"],
                ),
                false,
                json!({"kind": "batch"}),
            ));
        let id = json!({"type": "string", "description": "The row's key"});
        for (name, model) in live.served() {
            let snake = snake_case(name);
            let call = |kind: &str| json!({"kind": kind, "type": name});
            tools.push(Visibility::Row(Action::Write, name.to_owned()), tool(
                    policy,
                    format!("{snake}_create"),
                    format!("Create {name}"),
                    format!("Creates a {name}: its own fields, and each use's create parameters by its id."),
                    row_input(RowKind::Create, model, None),
                    false,
                    call("create"),
                ));
            tools.push(
                Visibility::Row(Action::Read, name.to_owned()),
                tool(
                    policy,
                    format!("{snake}_get"),
                    format!("Get {name}"),
                    format!("Reads one {name} by its key, with its owned and computed fields."),
                    input(json!({"id": id}), &["id"]),
                    true,
                    call("get"),
                ),
            );
            // A lookup is listed where the type has a unique key
            // beside its own (#1315), which a get reads by.
            let keys = crate::handler::lookup_keys(model);
            if keys.len() > 1 {
                let choices: Vec<String> = keys.iter().map(|fields| fields.join(" and ")).collect();
                tools.push(Visibility::Row(Action::Read, name.to_owned()), tool(
                        policy,
                        format!("{snake}_lookup"),
                        format!("Look up {name}"),
                        format!("Reads the one {name} whose unique fields hold a key's values, as a get answers it, or not_found. The key names exactly the fields of one unique key ({}), each with one value of its type.", choices.join("; ")),
                        input(
                            json!({"key": {
                                "type": "object",
                                "description": "The values of one unique key, by field",
                                "minProperties": 1,
                            }}),
                            &["key"],
                        ),
                        true,
                        call("lookup"),
                    ));
            }
            let mut page = json!({
                "filter": {"type": "object"},
                "sort": {"type": "array", "items": {"type": "object"}},
                "limit": {"type": "integer", "minimum": 1, "maximum": crate::handler::MAX_LIMIT},
                "cursor": {"type": "string"},
            });
            if live.keeps.contains(name) {
                page["deleted"] = json!({"type": "boolean", "description": "The deleted rows in place of the live ones, the last deleted first"});
            }
            tools.push(Visibility::Row(Action::Read, name.to_owned()), tool(
                    policy,
                    format!("{snake}_list"),
                    format!("List {name}"),
                    format!("A page of {name} rows a filter keeps, in a sort's order: describe_schema gives each field's filters."),
                    input(page, &[]),
                    true,
                    call("list"),
                ));
            tools.push(Visibility::Row(Action::Read, name.to_owned()), tool(
                    policy,
                    format!("{snake}_aggregate"),
                    format!("Aggregate {name}"),
                    format!("Totals and groups of the {name} rows a filter keeps: a count, or the sum, min, max or avg of a field, for the rows as a whole or for each value of up to {} fields, a date's by day, week or month.", crate::aggregate::MAX_GROUP_BY),
                    input(
                        json!({
                            "filter": {"type": "object"},
                            "groupBy": {
                                "type": "array",
                                "maxItems": crate::aggregate::MAX_GROUP_BY,
                                "items": {
                                    "type": "object",
                                    "properties": {
                                        "field": {"type": "string"},
                                        "bucket": {"type": "string", "enum": ["day", "week", "month"]},
                                    },
                                    "required": ["field"],
                                },
                            },
                            "measures": {
                                "type": "array",
                                "maxItems": crate::aggregate::MAX_MEASURES,
                                "items": {
                                    "type": "object",
                                    "properties": {
                                        "name": {"type": "string"},
                                        "op": {"type": "string", "enum": ["count", "sum", "min", "max", "avg"]},
                                        "field": {"type": "string"},
                                    },
                                    "required": ["name", "op"],
                                },
                            },
                            "timeZone": {"type": "string"},
                            "limit": {"type": "integer", "minimum": 1, "maximum": crate::handler::MAX_LIMIT},
                            "cursor": {"type": "string"},
                        }),
                        &[],
                    ),
                    true,
                    call("aggregate"),
                ));
            tools.push(
                Visibility::Row(Action::Write, name.to_owned()),
                tool(
                    policy,
                    format!("{snake}_update"),
                    format!("Update {name}"),
                    format!("A merge patch of a {name}'s own fields."),
                    row_input(RowKind::Update, model, None),
                    false,
                    call("update"),
                ),
            );
            tools.push(
                Visibility::Row(Action::Write, name.to_owned()),
                tool(
                    policy,
                    format!("{snake}_delete"),
                    format!("Delete {name}"),
                    format!("Deletes a {name}, and what its relations' deletes reach."),
                    row_input(RowKind::Delete, model, None),
                    false,
                    call("delete"),
                ),
            );
            // Not `_restore`, which a behavior's operation of that name
            // takes (Moderation's).
            if live.keeps.contains(name) {
                let mut restore = tool(
                        policy,
                        format!("{snake}_restore_deleted"),
                        format!("Restore a deleted {name}"),
                        format!("Brings back a deleted {name}, with the rows its delete took along. The patch, a merge patch of its own fields, is optional: for a value another row took since, or a parent that is gone."),
                        row_input(RowKind::Restore, model, None),
                    false,
                        call("restore"),
                    );
                restore["tool"]["annotations"] = annotations(false, true, false);
                tools.push(Visibility::Row(Action::Write, name.to_owned()), restore);
            }
            let mut declared_ops: Vec<(&str, &str, &crate::declarations::DeclaredOperation)> =
                Vec::new();
            for used in &model.uses {
                let Some(declared) = self.declarations().get(&used.spec.behavior) else {
                    continue;
                };
                for operation in &declared.operations {
                    declared_ops.push((used.id(), &used.spec.behavior, operation));
                }
            }
            for (use_id, behavior, operation) in &declared_ops {
                // One that writes the caller's own state alone asks read (D77).
                let action = if operation.writes && !operation.asks_read {
                    Action::Write
                } else {
                    Action::Read
                };
                let shared = declared_ops
                    .iter()
                    .filter(|(_, _, other)| other.name == operation.name)
                    .count()
                    > 1;
                let handle = if shared {
                    format!(
                        "{snake}_{}_{}",
                        snake_case(use_id),
                        snake_case(&operation.name)
                    )
                } else {
                    format!("{snake}_{}", snake_case(&operation.name))
                };
                let fallback;
                let params = if operation.params.is_object() {
                    &operation.params
                } else {
                    fallback = json!({"type": "object"});
                    &fallback
                };
                let schema = if operation.table {
                    input(json!({"params": params}), &[])
                } else {
                    row_input(RowKind::Operation, model, Some(params))
                };
                let description = if operation.description.is_empty() {
                    format!("{behavior}'s {} on {name}.", operation.name)
                } else {
                    operation.description.clone()
                };
                tools.push(
                    Visibility::Operation(
                        action,
                        name.to_owned(),
                        (*behavior).to_owned(),
                        operation.name.clone(),
                    ),
                    tool_asking(
                        policy,
                        handle,
                        format!("{name}: {}", operation.name),
                        description,
                        schema,
                        !operation.writes,
                        &operation.invocation,
                        json!({
                            "kind": if operation.table { "tableOperation" } else { "operation" },
                            "type": name,
                            "use": use_id,
                            "operation": operation.name,
                        }),
                    ),
                );
            }
        }
        tools
    }
}

fn argument<'a>(arguments: &'a Map<String, Value>, name: &str) -> Option<&'a Value> {
    arguments.get(name).filter(|value| !value.is_null())
}

fn text_argument(arguments: &Map<String, Value>, name: &str) -> Result<String, Refusal> {
    match argument(arguments, name) {
        Some(Value::String(text)) => Ok(text.clone()),
        Some(_) => Err(Refusal::invalid_argument(format!("{name} is a string"))),
        None => Err(Refusal::invalid_argument(format!("{name} is required"))),
    }
}

/// The entry a caller was offered under this handle, including its call
/// and invocation policy. A tool omitted by policy has no such entry.
pub fn offered<'a>(entries: &'a [Value], name: &str) -> Option<&'a Value> {
    entries.iter().find(|entry| entry["tool"]["name"] == name)
}

/// The request a call of a tool makes with its arguments, from the call
/// [`Request::Tools`] gave the tool.
pub fn request_of(call: &Value, arguments: &Map<String, Value>) -> Result<Request, Refusal> {
    let kind = call.get("kind").and_then(Value::as_str).unwrap_or_default();
    if let Some(row) = RowKind::named(kind).filter(|kind| *kind != RowKind::Upsert) {
        return row
            .decode(Source::Tool(call), arguments.clone())
            .map_err(Refusal::invalid_argument);
    }
    let type_of = || {
        call.get("type")
            .and_then(Value::as_str)
            .map(str::to_owned)
            .map_or_else(|| text_argument(arguments, "type"), Ok)
    };
    let member = |name: &str| {
        call.get(name)
            .and_then(Value::as_str)
            .unwrap_or_default()
            .to_owned()
    };
    Ok(match kind {
        "types" => Request::Types,
        "describe" => Request::Describe {
            type_name: type_of()?,
        },
        "define" => Request::Define {
            document: argument(arguments, "document")
                .cloned()
                .ok_or_else(|| Refusal::invalid_argument("document is required"))?,
        },
        "publish" => Request::Publish {
            type_name: type_of()?,
            discard: argument(arguments, "discard").and_then(Value::as_bool) == Some(true),
            renames: match argument(arguments, "renames") {
                None => Vec::new(),
                Some(renames) => serde_json::from_value(renames.clone()).map_err(|_| {
                    Refusal::invalid_argument("renames is an array of Type.old=Type.new")
                })?,
            },
        },
        "get" => Request::Get {
            type_name: type_of()?,
            id: text_argument(arguments, "id")?,
        },
        "lookup" => Request::Lookup {
            type_name: type_of()?,
            key: match argument(arguments, "key") {
                Some(Value::Object(key)) => key.clone(),
                _ => {
                    return Err(Refusal::invalid_argument(
                        "key is an object of one unique key's values",
                    ))
                }
            },
        },
        "list" => Request::List {
            type_name: type_of()?,
            filter: argument(arguments, "filter")
                .cloned()
                .unwrap_or(Value::Null),
            sort: match argument(arguments, "sort") {
                Some(sort) => serde_json::from_value(sort.clone()).map_err(|error| {
                    Refusal::invalid_argument(format!("sort is a list of fields: {error}"))
                })?,
                None => Vec::new(),
            },
            limit: match argument(arguments, "limit") {
                Some(limit) => Some(
                    limit
                        .as_u64()
                        .and_then(|limit| usize::try_from(limit).ok())
                        .ok_or_else(|| Refusal::invalid_argument("limit is a whole number"))?,
                ),
                None => None,
            },
            cursor: match argument(arguments, "cursor") {
                Some(_) => Some(text_argument(arguments, "cursor")?),
                None => None,
            },
            deleted: match argument(arguments, "deleted") {
                Some(deleted) => deleted
                    .as_bool()
                    .ok_or_else(|| Refusal::invalid_argument("deleted is true or false"))?,
                None => false,
            },
        },
        "aggregate" => Request::Aggregate {
            type_name: type_of()?,
            filter: argument(arguments, "filter")
                .cloned()
                .unwrap_or(Value::Null),
            group_by: match argument(arguments, "groupBy") {
                Some(group_by) => serde_json::from_value(group_by.clone()).map_err(|error| {
                    Refusal::invalid_argument(format!(
                        "groupBy is a list of fields, each with its bucket: {error}"
                    ))
                })?,
                None => Vec::new(),
            },
            measures: match argument(arguments, "measures") {
                Some(measures) => serde_json::from_value(measures.clone()).map_err(|error| {
                    Refusal::invalid_argument(format!(
                        "measures is a list, each a name, an op and its field: {error}"
                    ))
                })?,
                None => Vec::new(),
            },
            time_zone: match argument(arguments, "timeZone") {
                Some(_) => Some(text_argument(arguments, "timeZone")?),
                None => None,
            },
            limit: match argument(arguments, "limit") {
                Some(limit) => Some(
                    limit
                        .as_u64()
                        .and_then(|limit| usize::try_from(limit).ok())
                        .ok_or_else(|| Refusal::invalid_argument("limit is a whole number"))?,
                ),
                None => None,
            },
            cursor: match argument(arguments, "cursor") {
                Some(_) => Some(text_argument(arguments, "cursor")?),
                None => None,
            },
        },
        "tableOperation" => Request::TableOperation {
            type_name: type_of()?,
            use_id: member("use"),
            operation: member("operation"),
            params: argument(arguments, "params")
                .cloned()
                .unwrap_or(Value::Null),
        },
        "batch" => crate::batch::request_of(
            argument(arguments, "items")
                .ok_or_else(|| Refusal::invalid_argument("items is required"))?,
        )?,
        other => {
            return Err(Refusal::internal(format!(
                "a tool's call names no request of kind {other}"
            )))
        }
    })
}

#[cfg(test)]
mod tests {
    use std::collections::BTreeMap;

    use superschematic_rules::Caller;

    use super::*;
    use crate::{serve, Declarations, MemoryStore};

    #[test]
    fn a_handle_is_snake_case() {
        assert_eq!(snake_case("Order"), "order");
        assert_eq!(snake_case("TaskList"), "task_list");
        assert_eq!(snake_case("addBlocker"), "add_blocker");
        assert_eq!(snake_case("test.Gate"), "test_gate");
        assert_eq!(snake_case("v2Items"), "v2_items");
    }

    #[test]
    fn annotations_follow_d123() {
        assert_eq!(
            annotations(true, false, false),
            json!({
                "readOnlyHint": true,
                "destructiveHint": false,
                "idempotentHint": false,
            })
        );
        assert_eq!(
            annotations(true, true, false),
            json!({
                "readOnlyHint": true,
                "destructiveHint": false,
                "idempotentHint": false,
            })
        );
        assert_eq!(
            annotations(false, false, false),
            json!({
                "readOnlyHint": false,
                "destructiveHint": true,
                "idempotentHint": false,
            })
        );
        assert_eq!(
            annotations(false, true, false),
            json!({
                "readOnlyHint": false,
                "destructiveHint": false,
                "idempotentHint": false,
            })
        );
        assert_eq!(
            annotations(false, false, true),
            json!({
                "readOnlyHint": false,
                "destructiveHint": true,
                "idempotentHint": true,
            })
        );
        assert_eq!(
            annotations(false, true, true),
            json!({
                "readOnlyHint": false,
                "destructiveHint": false,
                "idempotentHint": true,
            })
        );
    }

    #[test]
    fn a_tool_lists_the_members_that_a_field_may_hold() {
        let document = json!({
            "name": "Notice",
            "kind": "General",
            "enums": {"Channel": {"name": "Channel", "values": [
                {"name": "Email", "serializedAs": "email"}, {"name": "Push", "serializedAs": "push"}]}},
            "types": {"Notice": {"name": "Notice", "fields": [
                {"name": "any", "typeRef": {"name": "Channel"}},
                {"name": "part", "typeRef": {"name": "Channel"}, "validateIn": ["push"]}]}}
        });
        let model = crate::document::read(&document, &Declarations::ported()).expect("reads");
        let listed = fields_schema(&model, true)["properties"].clone();
        assert_eq!(
            listed["any"],
            json!({"type": "string", "enum": ["email", "push"]})
        );
        assert_eq!(listed["part"], json!({"type": "string", "enum": ["push"]}));
    }

    #[test]
    fn handler_tools_emit_d123_annotations() {
        let core = superschematic_rules_behaviors::core();
        let declarations = Declarations::ported();
        let handler = Handler::new(&core, &declarations);
        let mut store = MemoryStore::new();
        let context = Context::new(Caller::new("alice", Vec::<String>::new()), 1_000, "r1", 1);
        let task = json!({
            "name": "Task",
            "fields": [
                {"name": "title", "typeRef": {"name": "string"}, "required": true},
                {"name": "rank", "typeRef": {"name": "number"}}
            ],
            "behaviors": [
                {
                    "name": "Workflow",
                    "field": "status",
                    "config": {
                        "states": ["todo", "done"],
                        "transitions": [{"from": "todo", "to": "done"}]
                    }
                },
                {"name": "Comments"},
                {"name": "Pool", "config": {"order": "rank"}},
                {"name": "Lease"}
            ]
        });
        serve(
            &handler,
            &mut store,
            &Request::Define { document: task },
            &context,
        )
        .expect("defined");
        serve(
            &handler,
            &mut store,
            &Request::Publish {
                type_name: "Task".into(),
                discard: false,
                renames: Vec::new(),
            },
            &context,
        )
        .expect("published");

        let listed = serve(&handler, &mut store, &Request::Tools, &context).expect("tools");
        let by_name: BTreeMap<String, Value> = listed
            .as_array()
            .expect("tool array")
            .iter()
            .map(|entry| {
                let name = entry["tool"]["name"]
                    .as_str()
                    .expect("tool name")
                    .to_owned();
                (name, entry["tool"]["annotations"].clone())
            })
            .collect();

        let read_only = json!({
            "readOnlyHint": true,
            "destructiveHint": false,
            "idempotentHint": false,
        });
        let write = json!({
            "readOnlyHint": false,
            "destructiveHint": true,
            "idempotentHint": false,
        });

        for name in [
            "list_schemas",
            "describe_schema",
            "task_get",
            "task_list",
            "task_list_messages",
            "task_pick",
        ] {
            assert_eq!(by_name.get(name), Some(&read_only), "{name}");
        }
        for name in [
            "define_schema",
            "publish_schema",
            "task_create",
            "task_update",
            "task_delete",
            "task_transition",
            "task_post",
            "task_mark_read",
            "task_expire_holder",
        ] {
            assert_eq!(by_name.get(name), Some(&write), "{name}");
        }

        // Every tool emits all three D123 annotation keys in canonical order.
        for (name, ann) in &by_name {
            let keys: Vec<&str> = ann
                .as_object()
                .expect("annotations object")
                .keys()
                .map(String::as_str)
                .collect();
            assert_eq!(
                keys,
                ["readOnlyHint", "destructiveHint", "idempotentHint"],
                "{name}"
            );
        }
    }

    /// acme.Rating's declaration (its `rate` asks under acme's policy,
    /// `always`), with `rate`'s policy set to `invocation` when given.
    fn rating(invocation: Option<&str>) -> Value {
        let transcript: Value = serde_json::from_str(include_str!(
            "../../../testdata/rules/acme-rating.transcript.json"
        ))
        .expect("the transcript is JSON");
        let mut declared = transcript["declarations"][0].clone();
        if let Some(invocation) = invocation {
            declared["operations"][0]["invocationPolicy"] = Value::from(invocation);
        }
        declared
    }

    fn product_tools(declared: Value) -> BTreeMap<String, Value> {
        product_tools_under(declared, None)
    }

    /// acme's invocation policy, as its extension registers it: `confirm`,
    /// `never` by default, `always` confirmed.
    fn acme_policy() -> InvocationPolicy {
        InvocationPolicy {
            extension: "acme".into(),
            key: "confirm".into(),
            values: vec!["never".into(), "always".into()],
            default: "never".into(),
            confirm: vec!["always".into()],
        }
    }

    fn product_tools_under(
        declared: Value,
        policy: Option<InvocationPolicy>,
    ) -> BTreeMap<String, Value> {
        let core = superschematic_rules_behaviors::core_declaring(std::slice::from_ref(&declared))
            .expect("the core runs acme.Rating");
        let mut declarations = Declarations::ported_with(&[declared]).expect("the files read");
        if let Some(policy) = policy {
            declarations = declarations
                .with_invocation_policy(policy)
                .expect("the policy is well formed");
        }
        let handler = Handler::new(&core, &declarations);
        let mut store = MemoryStore::new();
        let context = Context::new(Caller::new("alice", Vec::<String>::new()), 1_000, "r1", 1);
        let product = json!({
            "name": "Product",
            "fields": [{"name": "title", "typeRef": {"name": "string"}}],
            "behaviors": [{"name": "acme.Rating", "config": {"maxStars": 5}}]
        });
        for request in [
            Request::Define { document: product },
            Request::Publish {
                type_name: "Product".into(),
                discard: false,
                renames: Vec::new(),
            },
        ] {
            serve(&handler, &mut store, &request, &context).expect("served");
        }
        let listed = serve(&handler, &mut store, &Request::Tools, &context).expect("tools");
        listed
            .as_array()
            .expect("tool array")
            .iter()
            .map(|entry| {
                (
                    entry["tool"]["name"].as_str().expect("a name").to_owned(),
                    entry.clone(),
                )
            })
            .collect()
    }

    #[test]
    fn a_tool_whose_policy_asks_is_marked_and_takes_the_confirmation_argument() {
        assert!(confirms("ask") && confirms("always"));
        assert!(!confirms("auto") && !confirms(""));
        for (given, invocation) in [(Some("ask"), "ask"), (None, "always")] {
            let tools = product_tools(rating(given));
            let rate = &tools["product_rate"];
            assert_eq!(rate["confirm"], true, "{rate}");
            assert_eq!(rate["tool"]["_meta"]["invocationPolicy"], invocation);
            assert_eq!(
                rate["tool"]["inputSchema"]["properties"][CONFIRMATION_ARGUMENT]["type"], "string",
                "{rate}"
            );
            assert_eq!(rate["tool"]["inputSchema"]["required"], json!(["id"]));
        }
        let tools = product_tools(rating(Some("auto")));
        assert!(tools["product_rate"].get("confirm").is_none());
        // Every other tool runs as called, its policy the default.
        for (name, entry) in &tools {
            assert!(entry.get("confirm").is_none(), "{name}");
            assert_eq!(entry["tool"]["_meta"]["invocationPolicy"], "auto", "{name}");
            assert!(
                entry["tool"]["inputSchema"]["properties"]
                    .get(CONFIRMATION_ARGUMENT)
                    .is_none(),
                "{name}"
            );
        }
        assert!(tools.contains_key("product_delete") && tools.contains_key("publish_schema"));
    }

    #[test]
    fn an_extensions_policy_is_read_under_its_key_with_its_default() {
        // acme.Rating's rate says always, which acme's policy confirms.
        let tools = product_tools_under(rating(None), Some(acme_policy()));
        let rate = &tools["product_rate"];
        assert_eq!(rate["confirm"], true, "{rate}");
        assert_eq!(rate["tool"]["_meta"], json!({"confirm": "always"}));
        assert_eq!(
            rate["tool"]["inputSchema"]["properties"][CONFIRMATION_ARGUMENT]["type"],
            "string"
        );
        let args = json!({"id": "p1", "params": {}, "confirmationToken": "confirmed", "expectedVersion": 1});
        let request =
            request_of(&rate["call"], args.as_object().unwrap()).expect("confirmed operation");
        assert!(matches!(
            request,
            Request::Operation {
                expected_version: Some(1),
                ..
            }
        ));
        // Every other tool takes the policy's default under its key.
        for (name, entry) in tools.iter().filter(|(name, _)| *name != "product_rate") {
            assert!(entry.get("confirm").is_none(), "{name}");
            assert_eq!(
                entry["tool"]["_meta"],
                json!({"confirm": "never"}),
                "{name}"
            );
        }
        // never is acme's default, which runs as called; read under the
        // core's policy, which does not hold it, it would ask.
        let tools = product_tools_under(rating(Some("never")), Some(acme_policy()));
        assert!(tools["product_rate"].get("confirm").is_none());
        assert_eq!(
            tools["product_rate"]["tool"]["_meta"],
            json!({"confirm": "never"})
        );
        let tools = product_tools(rating(Some("never")));
        assert_eq!(tools["product_rate"]["confirm"], true);
        // A policy that lists no confirmed values confirms every value but
        // its default.
        let mut policy = acme_policy();
        policy.values.push("review".into());
        policy.confirm.clear();
        assert!(policy.confirms("always") && policy.confirms("review"));
        assert!(!policy.confirms("never") && !policy.confirms(""));
        let tools = product_tools_under(rating(Some("review")), Some(policy));
        assert_eq!(tools["product_rate"]["confirm"], true);
    }

    #[test]
    fn a_policy_the_registry_would_refuse_is_refused() {
        let declarations = Declarations::ported();
        for (change, message) in [
            (
                (|policy: &mut InvocationPolicy| policy.key = "handle".into())
                    as fn(&mut InvocationPolicy),
                "a key @mcp already uses",
            ),
            (|policy| policy.key = "1st".into(), "must be a letter"),
            (|policy| policy.values.clear(), "lists no values"),
            (|policy| policy.values.push("Never".into()), "lowercase"),
            (|policy| policy.values.push("never".into()), "twice"),
            (|policy| policy.default = "sometimes".into(), "default"),
            (|policy| policy.confirm = vec!["ask".into()], "confirms"),
        ] {
            let mut policy = acme_policy();
            change(&mut policy);
            let refused = declarations
                .clone()
                .with_invocation_policy(policy)
                .expect_err(message);
            assert!(refused.contains(message), "{refused}");
        }
        assert_eq!(declarations.invocation_policy(), &InvocationPolicy::core());
    }
}
