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
use crate::sdk::FixtureMcpSdk;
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
    "order.deleteOrder",
    "order.exportOrders",
    "order.getOrder",
    "order.listOrders",
    "order.openReturn",
    "order.updateOrder",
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

/// Calls one tool by its name in `tools/schema.json`, such as
/// `order.getOrder`, with its arguments as the tool's parameters describe
/// them. `options` are the call's, as its method takes them.
pub async fn dispatch_tool(
    sdk: &FixtureMcpSdk,
    tool: &str,
    args: &Map<String, Value>,
    options: Option<&runtime::RequestOptions>,
) -> Result<ToolAnswer, ToolDispatchError> {
    // Each arm that calls a method is a boxed future of its own, so this
    // function's future does not hold every operation's state.
    match tool {
        "order.deleteOrder" => Box::pin(async move {
            known(args, &["id"])?;
            let id: types::IdentityUUID = field(args, "id")?;
            let answer = sdk.order
                .delete_order(
                    id,
                    options,
                )
                .await?;
            json(answer)
        })
        .await,
        "order.exportOrders" => Box::pin(async move {
            known(args, &[])?;
            let answer = sdk.order
                .export_orders(
                    options,
                )
                .await?;
            json(answer)
        })
        .await,
        "order.getOrder" => Box::pin(async move {
            known(args, &["id"])?;
            let id: types::IdentityUUID = field(args, "id")?;
            let answer = sdk.order
                .get_order(
                    id,
                    options,
                )
                .await?;
            json(answer)
        })
        .await,
        "order.listOrders" => Box::pin(async move {
            known(args, &["limit", "statuses"])?;
            let query = crate::namespaces::order::ListOrdersQueryParams {
                statuses: field(args, "statuses")?,
                limit: field(args, "limit")?,
            };
            let answer = sdk.order
                .list_orders(
                    Some(&query),
                    options,
                )
                .await?;
            json(answer)
        })
        .await,
        "order.openReturn" => Box::pin(async move {
            known(args, &["labels", "orderId", "pickup", "reason", "requestId"])?;
            let sent = sent_input(args, &[("requestId", "requestId"), ("orderId", "orderId"), ("reason", "reason"), ("pickup", "pickup"), ("labels", "labels")]);
            let input: types::ReturnRequest = input(&sent)?;
            let sdk = &sdk.with_request_body_shaper(Arc::new(move |body: &mut Value| keep_sent_fields(body, &sent)));
            let answer = sdk.order
                .open_return(
                    input,
                    options,
                )
                .await?;
            json(answer)
        })
        .await,
        "order.updateOrder" => Box::pin(async move {
            known(args, &["id", "note", "revision"])?;
            let id: types::IdentityUUID = field(args, "id")?;
            let sent = sent_input(args, &[("revision", "revision"), ("note", "note")]);
            let input: types::OrderUpdate = input(&sent)?;
            let sdk = &sdk.with_request_body_shaper(Arc::new(move |body: &mut Value| keep_sent_fields(body, &sent)));
            let answer = sdk.order
                .update_order(
                    id,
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
