use percent_encoding::{utf8_percent_encode, AsciiSet, NON_ALPHANUMERIC};
use regex::Regex;
use serde::Serialize;
use serde_json::Value;
use std::collections::BTreeMap;
use std::sync::OnceLock;
use std::sync::Arc;

use crate::errors::SDKError;

/// The bytes JavaScript's encodeURIComponent writes as they are: ASCII
/// letters and digits and `-_.!~*'()`. Every other byte is percent-encoded.
const PATH_SEGMENT: &AsciiSet = &NON_ALPHANUMERIC
    .remove(b'-')
    .remove(b'_')
    .remove(b'.')
    .remove(b'!')
    .remove(b'~')
    .remove(b'*')
    .remove(b'\'')
    .remove(b'(')
    .remove(b')');

/// Writes a path parameter value as one path segment, percent-encoded once
/// as encodeURIComponent writes it. Every server decodes a path parameter
/// exactly once, so a value holding %, /, ? or # reaches the implementation
/// as it was passed; `Url::set_path` would leave % and / as they are.
pub fn path_segment(value: &impl std::fmt::Display) -> String {
    utf8_percent_encode(&value.to_string(), PATH_SEGMENT).to_string()
}

/// The success body of an `@httpBinaryStream` operation (D167), unread. Read
/// it with `stream.response.chunk().await` until it returns `None`, or with
/// `stream.response.bytes().await`; `stream.response.headers()` holds the
/// response's headers. Dropping it before its end ends the request.
/// `content_type` is the media type the operation declares, which the client
/// checked.
#[derive(Debug)]
pub struct BinaryStream {
    pub content_type: String,
    pub response: reqwest::Response,
}

#[derive(Debug, Clone)]
pub struct UploadFile {
    pub filename: String,
    pub bytes: Vec<u8>,
    pub content_type: Option<String>,
}

impl UploadFile {
    pub fn is_empty(&self) -> bool {
        self.bytes.is_empty()
    }
}

#[derive(Debug, Clone, Default)]
pub struct MultipartBody {
    pub json_data: Option<Value>,
    pub files: BTreeMap<String, UploadFile>,
}

pub type RequestHook =
    Arc<dyn Fn(reqwest::RequestBuilder) -> reqwest::RequestBuilder + Send + Sync>;

/// Config-level request interceptor applied to every outgoing call. Mirrors
/// the Go SDK's `RequestInterceptor` so Rust callers can attach headers
/// (routing scope, tracing context, service identity) without threading
/// `RequestOptions` through every namespace method.
///
/// Runs after the auth header is attached, before any per-call
/// `RequestOptions::request_hook` — caller hooks can therefore override
/// values set here.
pub type RequestInterceptor =
    Arc<dyn Fn(reqwest::RequestBuilder) -> reqwest::RequestBuilder + Send + Sync>;

/// The end user a call forwards, from the request a server is serving
/// (D37). Set by [`RequestOptions::forward`].
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct ForwardedUser {
    /// The bearer token of the request being served; `None` when it has no
    /// end user.
    pub bearer_token: Option<String>,
}

#[derive(Clone, Default)]
pub struct RequestOptions {
    /// How long an attempt of this call may take, in place of
    /// `ClientConfig::timeout_ms`.
    pub timeout_ms: Option<u64>,
    pub request_hook: Option<RequestHook>,
    /// Forward this end user instead of the configured auth.
    pub forward: Option<ForwardedUser>,
    /// The `Idempotency-Key` of a call to an @idempotent operation (D140):
    /// a key the caller keeps, a UUID say, to repeat the call safely after
    /// it lost the answer. `None` lets the method make one for the call.
    /// Every send of the call carries the one key; a method of any other
    /// operation sends none.
    pub idempotency_key: Option<String>,
}

impl RequestOptions {
    /// Options that forward the end user of the request being served, as
    /// `RequestOptions::forward(ctx.bearer_token())`: the call sends
    /// `Authorization: Bearer <token>`, or no `Authorization` when `token`
    /// is `None`, instead of the configured auth, and does not refresh on a
    /// 401. Other options combine by struct update:
    /// `RequestOptions { timeout_ms: Some(5_000), ..RequestOptions::forward(token) }`.
    pub fn forward(token: Option<&str>) -> Self {
        Self {
            forward: Some(ForwardedUser {
                bearer_token: token.map(str::to_string),
            }),
            ..Self::default()
        }
    }

    /// Options that set one routing header (a scope such as an account or
    /// workspace header) and, when `auth_token` is given, a per-request
    /// `Authorization: Bearer` header. Batch services pass their
    /// config-level service token (or `None` when the token already lives
    /// on `ClientConfig`); interactive callers pass the caller's token so
    /// each request carries its own identity.
    pub fn with_header(
        header_name: &'static str,
        header_value: impl Into<String>,
        auth_token: Option<String>,
        timeout_ms: Option<u64>,
    ) -> Self {
        let header_value: String = header_value.into();
        Self {
            timeout_ms,
            request_hook: Some(Arc::new(move |request| {
                let request = request.header(header_name, header_value.clone());
                if let Some(ref token) = auth_token {
                    request.header("Authorization", format!("Bearer {token}"))
                } else {
                    request
                }
            })),
            forward: None,
            idempotency_key: None,
        }
    }
}

pub fn strip_fields_for_multipart<T>(input: &T, field_names: &[&str]) -> Result<Value, SDKError>
where
    T: Serialize,
{
    let mut value = serde_json::to_value(input)?;
    if let Value::Object(ref mut object) = value {
        for field_name in field_names {
            object.remove(*field_name);
        }
    }
    Ok(value)
}

pub fn validate_input(schema_name: &str, value: &Value) -> Result<(), SDKError> {
    let schemas = input_schemas()?;
    if schemas.is_empty() {
        return Ok(());
    }

    let Some(schema) = schemas.get(schema_name) else {
        return Err(SDKError::config(format!(
            "missing input validation schema for {schema_name}"
        )));
    };

    let mut errors: Vec<String> = Vec::new();
    validate_schema_value(value, schema, schemas, "input", &mut errors);
    if errors.is_empty() {
        return Ok(());
    }

    Err(SDKError::config(format!(
        "input validation failed: {}",
        errors.join("; ")
    )))
}
const INPUT_SCHEMAS_JSON: &str = r###"{"TicketCommentsDeleteMessageInput":{"description":"The parameters of Ticket's comments deleteMessage.","properties":{"message":{"description":"The id of the message.","format":"int64","maximum":9007199254740991,"minimum":1,"type":"integer"}},"required":["message"],"type":"object"},"TicketCommentsEditInput":{"description":"The parameters of Ticket's comments edit.","properties":{"blocks":{"description":"The blocks, in place of the message's; it keeps them when absent.","items":{"description":"Any valid JSON value: object, array, primitive, or null"},"nullable":true,"type":"array"},"body":{"description":"The text, Markdown, at most the config's maxBodyLength code points.","maxLength":40000,"minLength":1,"nullable":true,"pattern":"\\S","type":"string"},"mentions":{"description":"The mentions, in place of the message's; it keeps them when absent.","items":{"type":"string"},"nullable":true,"type":"array"},"message":{"description":"The id of the message.","format":"int64","maximum":9007199254740991,"minimum":1,"type":"integer"}},"required":["message"],"type":"object"},"TicketCommentsFollowInput":{"description":"The parameters of Ticket's comments follow.","properties":{"on":{"description":"true to follow, false to stop.","type":"boolean"},"thread":{"description":"The id of the thread's top-level message.","format":"int64","maximum":9007199254740991,"minimum":1,"type":"integer"}},"required":["on","thread"],"type":"object"},"TicketCommentsGetMessageInput":{"description":"The parameters of Ticket's comments getMessage.","properties":{"message":{"description":"The id of the message.","format":"int64","maximum":9007199254740991,"minimum":1,"type":"integer"}},"required":["message"],"type":"object"},"TicketCommentsListEditsInput":{"description":"The parameters of Ticket's comments listEdits.","properties":{"cursor":{"description":"The next of the previous page.","nullable":true,"type":"string"},"limit":{"description":"At most this many edits; 50 when absent.","format":"int64","maximum":500,"minimum":1,"nullable":true,"type":"integer"},"message":{"description":"The id of the message.","format":"int64","maximum":9007199254740991,"minimum":1,"type":"integer"}},"required":["message"],"type":"object"},"TicketCommentsListMessagesInput":{"description":"The parameters of Ticket's comments listMessages.","properties":{"after":{"description":"The page is the earliest messages with a higher id.","format":"int64","maximum":9007199254740991,"minimum":1,"nullable":true,"type":"integer"},"around":{"description":"A message of the listing: the page holds it and the messages either side of it. At most one of around, before and after.","format":"int64","maximum":9007199254740991,"minimum":1,"nullable":true,"type":"integer"},"before":{"description":"The page is the latest messages with a lower id.","format":"int64","maximum":9007199254740991,"minimum":1,"nullable":true,"type":"integer"},"limit":{"description":"At most this many messages; 50 when absent.","format":"int64","maximum":100,"minimum":1,"nullable":true,"type":"integer"},"thread":{"description":"The id of a top-level message: the page is its thread's replies, and the result carries the message as root.","format":"int64","maximum":9007199254740991,"minimum":1,"nullable":true,"type":"integer"}},"type":"object"},"TicketCommentsListPinnedInput":{"description":"The parameters of Ticket's comments listPinned.","properties":{"cursor":{"description":"The next of the previous page.","nullable":true,"type":"string"},"limit":{"description":"At most this many messages; 50 when absent.","format":"int64","maximum":100,"minimum":1,"nullable":true,"type":"integer"}},"type":"object"},"TicketCommentsListReactionsInput":{"description":"The parameters of Ticket's comments listReactions.","properties":{"cursor":{"description":"The next of the previous page.","nullable":true,"type":"string"},"emoji":{"description":"The reaction: an emoji's name or the character itself, at most 32 code points.","maxLength":32,"minLength":1,"pattern":"^\\S+$","type":"string"},"limit":{"description":"At most this many reactions; 50 when absent.","format":"int64","maximum":500,"minimum":1,"nullable":true,"type":"integer"},"message":{"description":"The id of the message.","format":"int64","maximum":9007199254740991,"minimum":1,"type":"integer"}},"required":["emoji","message"],"type":"object"},"TicketCommentsMarkReadInput":{"description":"The parameters of Ticket's comments markRead.","properties":{"thread":{"description":"The id of a top-level message: the marker moved is the caller's on its thread's replies, whether the caller follows it or not. The conversation's when absent.","format":"int64","maximum":9007199254740991,"minimum":1,"nullable":true,"type":"integer"},"upTo":{"description":"The greatest id of the messages read: a bound, which need not name a message.","format":"int64","maximum":9007199254740991,"minimum":1,"type":"integer"}},"required":["upTo"],"type":"object"},"TicketCommentsPinInput":{"description":"The parameters of Ticket's comments pin.","properties":{"message":{"description":"The id of the message.","format":"int64","maximum":9007199254740991,"minimum":1,"type":"integer"}},"required":["message"],"type":"object"},"TicketCommentsPostInput":{"description":"The parameters of Ticket's comments post.","properties":{"blocks":{"description":"Structured parts beside the body, each of a kind the config allows.","items":{"description":"Any valid JSON value: object, array, primitive, or null"},"nullable":true,"type":"array"},"body":{"description":"The text, Markdown, at most the config's maxBodyLength code points.","maxLength":40000,"minLength":1,"pattern":"\\S","type":"string"},"clientId":{"description":"The caller's key for the message, so a retry returns the message it posted.","maxLength":128,"minLength":1,"nullable":true,"type":"string"},"mentions":{"description":"The subjects the message names for someone to hear of it: a person's, an agent's or a group's (role:\u003cname\u003e), as the client resolved them from what was typed.","items":{"type":"string"},"nullable":true,"type":"array"},"postedAt":{"description":"The time the message was posted at, in epoch milliseconds, which becomes its createdAt and its postedAt in place of the call's time: an import's. Only a caller holding the config's importPermission gives it. Not after the call's time, and for a reply not before its thread's top-level message's postedAt.","format":"int64","maximum":9007199254740991,"minimum":0,"nullable":true,"type":"integer"},"quotes":{"description":"The id of the message of the thread the reply quotes, the top-level one or a reply; needs thread.","format":"int64","maximum":9007199254740991,"minimum":1,"nullable":true,"type":"integer"},"thread":{"description":"The id of the top-level message to reply in; a top-level message when absent.","format":"int64","maximum":9007199254740991,"minimum":1,"nullable":true,"type":"integer"}},"required":["body"],"type":"object"},"TicketCommentsPurgeInput":{"description":"The parameters of Ticket's comments purge.","properties":{"message":{"description":"The id of the message.","format":"int64","maximum":9007199254740991,"minimum":1,"type":"integer"}},"required":["message"],"type":"object"},"TicketCommentsReactInput":{"description":"The parameters of Ticket's comments react.","properties":{"emoji":{"description":"The reaction: an emoji's name or the character itself, at most 32 code points.","maxLength":32,"minLength":1,"pattern":"^\\S+$","type":"string"},"message":{"description":"The id of the message.","format":"int64","maximum":9007199254740991,"minimum":1,"type":"integer"}},"required":["emoji","message"],"type":"object"},"TicketCommentsReopenInput":{"description":"The parameters of Ticket's comments reopen.","properties":{"thread":{"description":"The id of the thread's top-level message.","format":"int64","maximum":9007199254740991,"minimum":1,"type":"integer"}},"required":["thread"],"type":"object"},"TicketCommentsResolveInput":{"description":"The parameters of Ticket's comments resolve.","properties":{"resolvedAt":{"description":"The time the thread was resolved at, in epoch milliseconds, in place of the call's time: an import's. Only a caller holding the config's importPermission gives it. Not after the call's time, and not before the top-level message's postedAt.","format":"int64","maximum":9007199254740991,"minimum":0,"nullable":true,"type":"integer"},"thread":{"description":"The id of the thread's top-level message.","format":"int64","maximum":9007199254740991,"minimum":1,"type":"integer"}},"required":["thread"],"type":"object"},"TicketCommentsUnpinInput":{"description":"The parameters of Ticket's comments unpin.","properties":{"message":{"description":"The id of the message.","format":"int64","maximum":9007199254740991,"minimum":1,"type":"integer"}},"required":["message"],"type":"object"},"TicketCommentsUnreactInput":{"description":"The parameters of Ticket's comments unreact.","properties":{"emoji":{"description":"The reaction: an emoji's name or the character itself, at most 32 code points.","maxLength":32,"minLength":1,"pattern":"^\\S+$","type":"string"},"message":{"description":"The id of the message.","format":"int64","maximum":9007199254740991,"minimum":1,"type":"integer"}},"required":["emoji","message"],"type":"object"}}"###;
static INPUT_SCHEMAS: OnceLock<Result<serde_json::Map<String, Value>, String>> = OnceLock::new();

fn input_schemas() -> Result<&'static serde_json::Map<String, Value>, SDKError> {
    let parsed = INPUT_SCHEMAS.get_or_init(|| match serde_json::from_str::<Value>(INPUT_SCHEMAS_JSON) {
        Ok(Value::Object(map)) => Ok(map),
        Ok(_) => Err("input validation schemas must be a JSON object".to_string()),
        Err(err) => Err(format!("failed to parse input validation schemas: {err}")),
    });

    match parsed {
        Ok(map) => Ok(map),
        Err(message) => Err(SDKError::config(message.clone())),
    }
}

fn validate_schema_value(
    value: &Value,
    schema: &Value,
    schemas: &serde_json::Map<String, Value>,
    path: &str,
    errors: &mut Vec<String>,
) {
    if let Some(reference) = schema.get("$ref").and_then(Value::as_str) {
        let Some(schema_name) = schema_name_from_ref(reference) else {
            errors.push(format!("{path}: unsupported schema reference {reference}"));
            return;
        };
        let Some(resolved_schema) = schemas.get(schema_name) else {
            errors.push(format!("{path}: unresolved schema reference {reference}"));
            return;
        };
        validate_schema_value(value, resolved_schema, schemas, path, errors);
        return;
    }

    if let Some(enum_values) = schema.get("enum").and_then(Value::as_array) {
        if !enum_values.iter().any(|candidate| candidate == value) {
            errors.push(format!(
                "{path}: value must match one of the allowed enum values"
            ));
            return;
        }
    }

    let Some(schema_type) = schema.get("type").and_then(Value::as_str) else {
        return;
    };

    match schema_type {
        "object" => validate_object_value(value, schema, schemas, path, errors),
        "array" => validate_array_value(value, schema, schemas, path, errors),
        "string" => validate_string_value(value, schema, path, errors),
        "integer" => validate_integer_value(value, schema, path, errors),
        "number" => validate_number_value(value, schema, path, errors),
        "boolean" if !value.is_boolean() => {
            errors.push(format!("{path}: expected boolean"));
        }
        _ => {}
    }
}

fn validate_object_value(
    value: &Value,
    schema: &Value,
    schemas: &serde_json::Map<String, Value>,
    path: &str,
    errors: &mut Vec<String>,
) {
    let Some(object) = value.as_object() else {
        errors.push(format!("{path}: expected object"));
        return;
    };

    let properties = schema.get("properties").and_then(Value::as_object);
    let mut skip_fields: std::collections::BTreeSet<String> = std::collections::BTreeSet::new();

    if let Some(required_fields) = schema.get("required").and_then(Value::as_array) {
        for required_entry in required_fields {
            let Some(field_name) = required_entry.as_str() else {
                continue;
            };
            let field_path = format!("{path}.{field_name}");
            match object.get(field_name) {
                None | Some(Value::Null) => {
                    errors.push(format!("{field_path}: required field"));
                    skip_fields.insert(field_name.to_string());
                }
                Some(Value::String(text)) if text.is_empty() => {
                    if let Some(field_schema) = properties.and_then(|props| props.get(field_name)) {
                        // A field that declares its own minLength says
                        // what an empty text is: its value at minLength 0,
                        // too short at any other. The check below holds it
                        // to that bound, so it is not missing here.
                        if schema_expects_string(field_schema, schemas)
                            && !schema_declares_min_length(field_schema, schemas)
                        {
                            errors.push(format!("{field_path}: required field"));
                            skip_fields.insert(field_name.to_string());
                        }
                    }
                }
                _ => {}
            }
        }
    }

    if let Some(properties) = properties {
        for (field_name, field_schema) in properties {
            if skip_fields.contains(field_name) {
                continue;
            }
            let Some(field_value) = object.get(field_name) else {
                continue;
            };
            if field_value.is_null() {
                continue;
            }
            let field_path = format!("{path}.{field_name}");
            validate_schema_value(field_value, field_schema, schemas, &field_path, errors);
        }
    }

    if let Some(additional_schema) = schema.get("additionalProperties") {
        validate_additional_properties(object, properties, additional_schema, schemas, path, errors);
    }
}

fn validate_additional_properties(
    object: &serde_json::Map<String, Value>,
    properties: Option<&serde_json::Map<String, Value>>,
    additional_schema: &Value,
    schemas: &serde_json::Map<String, Value>,
    path: &str,
    errors: &mut Vec<String>,
) {
    for (field_name, field_value) in object {
        if let Some(props) = properties {
            if props.contains_key(field_name) {
                continue;
            }
        }
        if field_value.is_null() && schema_allows_null(additional_schema, schemas) {
            continue;
        }
        let field_path = format!("{path}.{field_name}");
        validate_schema_value(field_value, additional_schema, schemas, &field_path, errors);
    }
}

fn validate_array_value(
    value: &Value,
    schema: &Value,
    schemas: &serde_json::Map<String, Value>,
    path: &str,
    errors: &mut Vec<String>,
) {
    let Some(items) = value.as_array() else {
        errors.push(format!("{path}: expected array"));
        return;
    };

    if let Some(min_items) = schema.get("minItems").and_then(Value::as_u64) {
        if (items.len() as u64) < min_items {
            errors.push(format!("{path}: must contain at least {min_items} items"));
        }
    }
    if let Some(max_items) = schema.get("maxItems").and_then(Value::as_u64) {
        if (items.len() as u64) > max_items {
            errors.push(format!("{path}: must contain at most {max_items} items"));
        }
    }

    let Some(item_schema) = schema.get("items") else {
        return;
    };

    for (index, item) in items.iter().enumerate() {
        let item_path = format!("{path}[{index}]");
        validate_schema_value(item, item_schema, schemas, &item_path, errors);
    }
}

fn validate_string_value(value: &Value, schema: &Value, path: &str, errors: &mut Vec<String>) {
    let Some(text) = value.as_str() else {
        errors.push(format!("{path}: expected string"));
        return;
    };

    if let Some(min_length) = schema.get("minLength").and_then(Value::as_u64) {
        if text.chars().count() < min_length as usize {
            errors.push(format!("{path}: must be at least {min_length} characters"));
        }
    }
    if let Some(max_length) = schema.get("maxLength").and_then(Value::as_u64) {
        if text.chars().count() > max_length as usize {
            errors.push(format!("{path}: must be at most {max_length} characters"));
        }
    }
    if let Some(pattern) = schema.get("pattern").and_then(Value::as_str) {
        match Regex::new(pattern) {
            Ok(regex) => {
                if !regex.is_match(text) {
                    errors.push(format!("{path}: invalid format"));
                }
            }
            Err(err) => errors.push(format!("{path}: invalid validation pattern: {err}")),
        }
    }
}

fn validate_integer_value(value: &Value, schema: &Value, path: &str, errors: &mut Vec<String>) {
    let number = if let Some(num) = value.as_i64() {
        num as f64
    } else if let Some(num) = value.as_u64() {
        num as f64
    } else {
        errors.push(format!("{path}: expected integer"));
        return;
    };

    validate_number_bounds(number, schema, path, errors);
}

fn validate_number_value(value: &Value, schema: &Value, path: &str, errors: &mut Vec<String>) {
    let Some(number) = value.as_f64() else {
        errors.push(format!("{path}: expected number"));
        return;
    };

    validate_number_bounds(number, schema, path, errors);
}

fn validate_number_bounds(number: f64, schema: &Value, path: &str, errors: &mut Vec<String>) {
    if let Some(minimum) = schema.get("minimum").and_then(Value::as_f64) {
        if number < minimum {
            errors.push(format!("{path}: must be at least {minimum}"));
        }
    }
    if let Some(maximum) = schema.get("maximum").and_then(Value::as_f64) {
        if number > maximum {
            errors.push(format!("{path}: must be at most {maximum}"));
        }
    }
}

fn schema_expects_string(schema: &Value, schemas: &serde_json::Map<String, Value>) -> bool {
    schema_expects_string_inner(
        schema,
        schemas,
        &mut std::collections::BTreeSet::<String>::new(),
    )
}

fn schema_expects_string_inner(
    schema: &Value,
    schemas: &serde_json::Map<String, Value>,
    visited: &mut std::collections::BTreeSet<String>,
) -> bool {
    if let Some(reference) = schema.get("$ref").and_then(Value::as_str) {
        let Some(schema_name) = schema_name_from_ref(reference) else {
            return false;
        };
        if !visited.insert(schema_name.to_string()) {
            return false;
        }
        let Some(resolved_schema) = schemas.get(schema_name) else {
            return false;
        };
        return schema_expects_string_inner(resolved_schema, schemas, visited);
    }

    matches!(schema.get("type").and_then(Value::as_str), Some("string"))
}

/// Whether the schema, or the schema it refers to, declares a minLength.
fn schema_declares_min_length(schema: &Value, schemas: &serde_json::Map<String, Value>) -> bool {
    schema_declares_min_length_inner(
        schema,
        schemas,
        &mut std::collections::BTreeSet::<String>::new(),
    )
}

fn schema_declares_min_length_inner(
    schema: &Value,
    schemas: &serde_json::Map<String, Value>,
    visited: &mut std::collections::BTreeSet<String>,
) -> bool {
    if schema.get("minLength").is_some() {
        return true;
    }
    let Some(reference) = schema.get("$ref").and_then(Value::as_str) else {
        return false;
    };
    let Some(schema_name) = schema_name_from_ref(reference) else {
        return false;
    };
    if !visited.insert(schema_name.to_string()) {
        return false;
    }
    schemas
        .get(schema_name)
        .is_some_and(|resolved| schema_declares_min_length_inner(resolved, schemas, visited))
}

fn schema_allows_null(schema: &Value, schemas: &serde_json::Map<String, Value>) -> bool {
    schema_allows_null_inner(
        schema,
        schemas,
        &mut std::collections::BTreeSet::<String>::new(),
    )
}

fn schema_allows_null_inner(
    schema: &Value,
    schemas: &serde_json::Map<String, Value>,
    visited: &mut std::collections::BTreeSet<String>,
) -> bool {
    if schema.get("nullable").and_then(Value::as_bool) == Some(true) {
        return true;
    }

    if let Some(enum_values) = schema.get("enum").and_then(Value::as_array) {
        if enum_values.iter().any(Value::is_null) {
            return true;
        }
    }

    if let Some(reference) = schema.get("$ref").and_then(Value::as_str) {
        let Some(schema_name) = schema_name_from_ref(reference) else {
            return false;
        };
        if !visited.insert(schema_name.to_string()) {
            return false;
        }
        let Some(resolved_schema) = schemas.get(schema_name) else {
            return false;
        };
        return schema_allows_null_inner(resolved_schema, schemas, visited);
    }

    false
}

fn schema_name_from_ref(reference: &str) -> Option<&str> {
    reference.strip_prefix("#/components/schemas/")
}
