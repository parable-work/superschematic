//! A typed call for each tool of this SDK, by the name `tools/schema.json`
//! gives it, for an MCP server written in Rust that serves the SDK's tools
//! (`outputs.sdk.rust.mcpDispatch`). Each argument of a call goes where the
//! tool's method takes it, the path, the query, the input or the call's
//! options, and the answer comes back as JSON.

use std::sync::Arc;

use serde::de::DeserializeOwned;
use serde_json::{Map, Value};

use crate::errors::SDKError;
use crate::runtime;
use crate::sdk::FixturePagedApiSdk;
#[allow(unused_imports)]
use crate::types;

/// The answer of one tool call.
#[derive(Debug)]
pub enum ToolAnswer {
    /// The decoded answer, encoded again as JSON.
    Json(Value),
    /// The answer of an operation that streams its body.
    Binary(runtime::BinaryStream),
}

/// Why a tool call reached no answer.
#[derive(Debug)]
pub enum ToolDispatchError {
    /// No tool of this SDK has the name.
    UnknownTool(String),
    /// The tool exists and the dispatch cannot call it: its operation
    /// uploads a file, seals its body or lives in a scoped namespace.
    Unsupported { tool: String, reason: &'static str },
    /// The tool takes no such argument, or the argument does not decode
    /// into its Rust type. For a filter, `parameter` is the place in it,
    /// such as `filter.name.in`.
    Argument { parameter: String, message: String },
    /// The SDK call failed.
    Sdk(SDKError),
}

impl std::fmt::Display for ToolDispatchError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::UnknownTool(tool) => write!(f, "unknown tool {tool}"),
            Self::Unsupported { tool, reason } => write!(f, "tool {tool} cannot be called here: {reason}"),
            Self::Argument { parameter, message } => write!(f, "{parameter}: {message}"),
            Self::Sdk(err) => write!(f, "{err}"),
        }
    }
}

impl std::error::Error for ToolDispatchError {}

impl From<SDKError> for ToolDispatchError {
    fn from(err: SDKError) -> Self {
        Self::Sdk(err)
    }
}

/// The tools [`dispatch_tool`] calls, by name, sorted.
pub const DISPATCHED_TOOLS: &[&str] = &[
    "catalog.getItem",
    "catalog.listItems",
    "catalog.listParts",
    "catalog.listTags",
    "catalog.placeBasket",
];

/// Refuses an argument the tool does not take.
#[allow(dead_code)]
fn known(args: &Map<String, Value>, keys: &[&str]) -> Result<(), ToolDispatchError> {
    match args.keys().find(|name| !keys.contains(&name.as_str())) {
        Some(name) => Err(ToolDispatchError::Argument {
            parameter: name.clone(),
            message: "the tool takes no such argument".to_string(),
        }),
        None => Ok(()),
    }
}

/// Decodes one argument. A missing argument reads as JSON null, so an
/// `Option` reads it as `None` and any other type refuses it by name.
#[allow(dead_code)]
fn field<T: DeserializeOwned>(args: &Map<String, Value>, name: &str) -> Result<T, ToolDispatchError> {
    let value = args.get(name).cloned().unwrap_or(Value::Null);
    serde_json::from_value(value).map_err(|err| ToolDispatchError::Argument {
        parameter: name.to_string(),
        message: err.to_string(),
    })
}

/// The arguments a method's input holds, as the caller sent them: each of
/// `fields`, an argument and its wire name, that the call carries.
#[allow(dead_code)]
fn sent_input(args: &Map<String, Value>, fields: &[(&str, &str)]) -> Value {
    let sent = fields
        .iter()
        .filter_map(|(key, name)| Some((name.to_string(), args.get(*key)?.clone())))
        .collect();
    Value::Object(sent)
}

/// Decodes a method's input from the arguments it holds.
#[allow(dead_code)]
fn input<T: DeserializeOwned>(sent: &Value) -> Result<T, ToolDispatchError> {
    serde_json::from_value(sent.clone()).map_err(|err| ToolDispatchError::Argument {
        parameter: "input".to_string(),
        message: err.to_string(),
    })
}

/// Leaves out of a request body each field the tool's caller did not send.
/// A Rust type writes a field's default when a call leaves the field out,
/// and the server reads an absent field as its default, so the request
/// holds what the caller sent, as a call through the API's own MCP endpoint
/// does. An object goes field by field and a list item by item, as far as
/// the caller's value has the same shape.
pub fn keep_sent_fields(body: &mut Value, sent: &Value) {
    match (body, sent) {
        (Value::Object(fields), Value::Object(sent)) => {
            fields.retain(|name, _| sent.contains_key(name));
            for (name, value) in fields.iter_mut() {
                if let Some(sent) = sent.get(name) {
                    keep_sent_fields(value, sent);
                }
            }
        }
        (Value::Array(items), Value::Array(sent)) => {
            for (item, sent) in items.iter_mut().zip(sent) {
                keep_sent_fields(item, sent);
            }
        }
        _ => {}
    }
}

#[allow(dead_code)]
fn json<T: serde::Serialize>(answer: T) -> Result<ToolAnswer, ToolDispatchError> {
    Ok(ToolAnswer::Json(serde_json::to_value(answer).map_err(SDKError::from)?))
}

/// What is wrong at `at`, a place in a tool's filter argument such as
/// `filter.name.in`, with a filter no typed filter holds.
fn filter_error(at: &str, message: impl Into<String>) -> ToolDispatchError {
    ToolDispatchError::Argument {
        parameter: at.to_string(),
        message: message.into(),
    }
}

/// A method's typed filter (D106), read from its tool's filter argument:
/// an object with a member per field, as the API's own MCP endpoint takes
/// it. The method writes and checks what is read as it does a caller's own
/// filter, so a filter means one thing by either road (#1009).
trait ToolFilter: Sized {
    /// The filter of `members`, the argument's or a group's, at `at`.
    fn read(members: &Map<String, Value>, at: &str) -> Result<Self, ToolDispatchError>;
}

/// Reads a tool's filter argument into its method's typed filter. A call
/// that leaves it out, or sends null, has no filter.
fn filter_argument<T: ToolFilter>(args: &Map<String, Value>, name: &str) -> Result<Option<T>, ToolDispatchError> {
    match args.get(name) {
        None | Some(Value::Null) => Ok(None),
        Some(value) => filter_at(value, name).map(Some),
    }
}

/// Reads one filter, the argument's or a group's, at `at`.
fn filter_at<T: ToolFilter>(value: &Value, at: &str) -> Result<T, ToolDispatchError> {
    match value {
        Value::Object(members) => T::read(members, at),
        _ => Err(filter_error(at, "is an object with a member per field")),
    }
}

/// Reads a filter's `or` (#816): a list of groups, each a filter of the
/// same fields. How many a request may hold, and that a group holds a
/// member and no groups of its own, is the method's to refuse.
fn filter_groups<T: ToolFilter>(member: &Value, at: &str) -> Result<Vec<T>, ToolDispatchError> {
    let Value::Array(groups) = member else {
        return Err(filter_error(at, "is a list of groups"));
    };
    groups
        .iter()
        .enumerate()
        .map(|(place, group)| filter_at(group, &format!("{at}[{place}]")))
        .collect()
}

/// The shape of a filter's member, which decides the operators it takes
/// beside `eq`, `ne`, `in`, `notIn` and `isNull`.
#[allow(dead_code)]
#[derive(Clone, Copy, PartialEq)]
enum FilterShape {
    Equals,
    Ordered,
    Text,
}

/// One member of a filter argument as it was read: each operator it holds.
#[allow(dead_code)]
struct FilterMember<T> {
    eq: Option<T>,
    ne: Option<T>,
    one_of: Vec<T>,
    not_in: Vec<T>,
    gt: Option<T>,
    gte: Option<T>,
    lt: Option<T>,
    lte: Option<T>,
    contains: Option<String>,
    is_null: Option<bool>,
}

/// Decodes one value of a filter's member.
fn filter_value<T: DeserializeOwned>(value: &Value, at: &str) -> Result<T, ToolDispatchError> {
    serde_json::from_value(value.clone()).map_err(|err| filter_error(at, err.to_string()))
}

/// Decodes the values of an `in` or a `notIn`: a list of at least one, or
/// one value alone, which is a list of it.
fn filter_values<T: DeserializeOwned>(operand: &Value, at: &str) -> Result<Vec<T>, ToolDispatchError> {
    match operand {
        Value::Array(items) if items.is_empty() => Err(filter_error(at, "names no value")),
        Value::Array(items) => items
            .iter()
            .enumerate()
            .map(|(index, item)| filter_value(item, &format!("{at}[{index}]")))
            .collect(),
        Value::Null | Value::Object(_) => Err(filter_error(at, "is a list of values")),
        single => Ok(vec![filter_value(single, at)?]),
    }
}

/// Reads one member of a filter argument: a value, for equality, or an
/// object of operators, each with its operand. An operator `shape` does
/// not have, and a value that does not decode into the field's type, are
/// refused here; what a typed filter holds and its route would refuse is
/// the method's to refuse.
fn filter_member<T: DeserializeOwned>(
    member: &Value,
    at: &str,
    shape: FilterShape,
) -> Result<FilterMember<T>, ToolDispatchError> {
    let mut read = FilterMember {
        eq: None,
        ne: None,
        one_of: Vec::new(),
        not_in: Vec::new(),
        gt: None,
        gte: None,
        lt: None,
        lte: None,
        contains: None,
        is_null: None,
    };
    let operators = match member {
        Value::Object(operators) => operators,
        Value::Null | Value::Array(_) => {
            return Err(filter_error(at, "is a value, for equality, or an object of operators"));
        }
        value => {
            read.eq = Some(filter_value(value, at)?);
            return Ok(read);
        }
    };
    for (operator, operand) in operators {
        let place = format!("{at}.{operator}");
        match operator.as_str() {
            "eq" => read.eq = Some(filter_value(operand, &place)?),
            "ne" => read.ne = Some(filter_value(operand, &place)?),
            "in" => read.one_of = filter_values(operand, &place)?,
            "notIn" => read.not_in = filter_values(operand, &place)?,
            "gt" if shape == FilterShape::Ordered => read.gt = Some(filter_value(operand, &place)?),
            "gte" if shape == FilterShape::Ordered => read.gte = Some(filter_value(operand, &place)?),
            "lt" if shape == FilterShape::Ordered => read.lt = Some(filter_value(operand, &place)?),
            "lte" if shape == FilterShape::Ordered => read.lte = Some(filter_value(operand, &place)?),
            "contains" if shape == FilterShape::Text => read.contains = Some(filter_value(operand, &place)?),
            "isNull" => read.is_null = Some(filter_value(operand, &place)?),
            _ => return Err(filter_error(at, format!("takes no operator {operator}"))),
        }
    }
    Ok(read)
}

/// Reads a member of a field compared for equality alone.
#[allow(dead_code)]
fn filter_equals<T: DeserializeOwned>(member: &Value, at: &str) -> Result<runtime::Equals<T>, ToolDispatchError> {
    let read = filter_member(member, at, FilterShape::Equals)?;
    Ok(runtime::Equals {
        eq: read.eq,
        ne: read.ne,
        one_of: read.one_of,
        not_in: read.not_in,
        is_null: read.is_null,
    })
}

/// Reads a member of a field whose values have an order.
#[allow(dead_code)]
fn filter_ordered<T: DeserializeOwned>(member: &Value, at: &str) -> Result<runtime::Ordered<T>, ToolDispatchError> {
    let read = filter_member(member, at, FilterShape::Ordered)?;
    Ok(runtime::Ordered {
        eq: read.eq,
        ne: read.ne,
        one_of: read.one_of,
        not_in: read.not_in,
        gt: read.gt,
        gte: read.gte,
        lt: read.lt,
        lte: read.lte,
        is_null: read.is_null,
    })
}

/// Reads a member of a field of text.
#[allow(dead_code)]
fn filter_text<T: DeserializeOwned>(member: &Value, at: &str) -> Result<runtime::Text<T>, ToolDispatchError> {
    let read = filter_member(member, at, FilterShape::Text)?;
    Ok(runtime::Text {
        eq: read.eq,
        ne: read.ne,
        one_of: read.one_of,
        not_in: read.not_in,
        contains: read.contains,
        is_null: read.is_null,
    })
}

impl ToolFilter for crate::namespaces::catalog::ListPartsFilter {
    fn read(members: &Map<String, Value>, at: &str) -> Result<Self, ToolDispatchError> {
        let mut filter = Self::default();
        for (name, member) in members {
            let at = format!("{at}.{name}");
            match name.as_str() {
                "id" => filter.id = Some(filter_equals(member, &at)?),
                "name" => filter.name = Some(filter_text(member, &at)?),
                "kind" => filter.kind = Some(filter_equals(member, &at)?),
                "quantity" => filter.quantity = Some(filter_ordered(member, &at)?),
                "weight" => filter.weight = Some(filter_ordered(member, &at)?),
                "price" => filter.price = Some(filter_ordered(member, &at)?),
                "discontinued" => filter.discontinued = Some(filter_equals(member, &at)?),
                "madeAt" => filter.made_at = Some(filter_ordered(member, &at)?),
                "retiredOn" => filter.retired_on = Some(filter_ordered(member, &at)?),
                "supplierId" => filter.supplier_id = Some(filter_equals(member, &at)?),
                "or" => filter.or = filter_groups(member, &at)?,
                _ => return Err(filter_error(&at, "is not a field this operation filters by")),
            }
        }
        Ok(filter)
    }
}

/// Calls one tool by its name in `tools/schema.json`, such as
/// `order.getOrder`, with its arguments as the tool's parameters describe
/// them. `options` are the call's, as its method takes them.
pub async fn dispatch_tool(
    sdk: &FixturePagedApiSdk,
    tool: &str,
    args: &Map<String, Value>,
    options: Option<&runtime::RequestOptions>,
) -> Result<ToolAnswer, ToolDispatchError> {
    // Each arm that calls a method is a boxed future of its own, so this
    // function's future does not hold every operation's state.
    match tool {
        "catalog.getItem" => Box::pin(async move {
            known(args, &["itemId"])?;
            let item_id: types::IdentityUUID = field(args, "itemId")?;
            let answer = sdk.catalog
                .get_item(
                    item_id,
                    options,
                )
                .await?;
            json(answer)
        })
        .await,
        "catalog.listItems" => Box::pin(async move {
            known(args, &["cursor", "ids", "inStock", "limit", "sort"])?;
            let query = crate::namespaces::catalog::ListItemsQueryParams {
                ids: field(args, "ids")?,
                in_stock: field(args, "inStock")?,
                sort: field(args, "sort")?,
                cursor: field(args, "cursor")?,
                limit: field(args, "limit")?,
            };
            let answer = sdk.catalog
                .list_items(
                    Some(&query),
                    options,
                )
                .await?;
            json(answer)
        })
        .await,
        "catalog.listParts" => Box::pin(async move {
            known(args, &["cursor", "filter", "limit", "sort"])?;
            let query = crate::namespaces::catalog::ListPartsQueryParams {
                sort: field(args, "sort")?,
                filter: filter_argument(args, "filter")?,
                cursor: field(args, "cursor")?,
                limit: field(args, "limit")?,
            };
            let answer = sdk.catalog
                .list_parts(
                    Some(&query),
                    options,
                )
                .await?;
            json(answer)
        })
        .await,
        "catalog.listTags" => Box::pin(async move {
            known(args, &["cursor", "limit"])?;
            let query = crate::namespaces::catalog::ListTagsQueryParams {
                cursor: field(args, "cursor")?,
                limit: field(args, "limit")?,
            };
            let answer = sdk.catalog
                .list_tags(
                    Some(&query),
                    options,
                )
                .await?;
            json(answer)
        })
        .await,
        "catalog.placeBasket" => Box::pin(async move {
            known(args, &["lines"])?;
            let sent = sent_input(args, &[("lines", "lines")]);
            let input: types::BasketInput = input(&sent)?;
            let sdk = &sdk.with_request_body_shaper(Arc::new(move |body: &mut Value| keep_sent_fields(body, &sent)));
            let answer = sdk.catalog
                .place_basket(
                    input,
                    options,
                )
                .await?;
            json(answer)
        })
        .await,
        _ => Err(ToolDispatchError::UnknownTool(tool.to_string())),
    }
}
