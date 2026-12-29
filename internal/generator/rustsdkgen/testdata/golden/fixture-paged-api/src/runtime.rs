use percent_encoding::{utf8_percent_encode, AsciiSet, NON_ALPHANUMERIC};
use regex::Regex;
use serde::Serialize;
use serde_json::Value;
use std::collections::BTreeMap;
use std::sync::OnceLock;
use std::sync::Arc;

use crate::errors::SDKError;

/// The most values a filter's `one_of` or `not_in` may list, and the most
/// filter parameters a request may hold, as the route reads them (D106).
const FILTER_MAX_IN_VALUES: usize = 100;
const FILTER_MAX_PARAMETERS: usize = 50;

/// The filter of a field compared for equality alone (D106): a UUID, an
/// enum or a boolean. Each member is an operator, `None` or empty when
/// the filter does not use it, and the ones set hold at once. `one_of` is
/// the wire's `in`: the field is one of the values, 1 to 100 of them.
/// `ne` and `not_in`, the wire's `notIn`, negate `eq` and `one_of` (D112):
/// each keeps the items the other leaves out, an item whose field is null
/// among them. `is_null` is for a field that may be null: `true` keeps the
/// items whose field is null, `false` the others.
#[derive(Debug, Clone, PartialEq)]
pub struct Equals<T> {
    pub eq: Option<T>,
    pub ne: Option<T>,
    pub one_of: Vec<T>,
    pub not_in: Vec<T>,
    pub is_null: Option<bool>,
}

/// The filter of a field whose values have an order (D106): a number, a
/// date or a time. It adds `gt`, `gte`, `lt` and `lte` to [`Equals`].
#[derive(Debug, Clone, PartialEq)]
pub struct Ordered<T> {
    pub eq: Option<T>,
    pub ne: Option<T>,
    pub one_of: Vec<T>,
    pub not_in: Vec<T>,
    pub gt: Option<T>,
    pub gte: Option<T>,
    pub lt: Option<T>,
    pub lte: Option<T>,
    pub is_null: Option<bool>,
}

/// The filter of a field of text (D106). It adds `contains` to [`Equals`]:
/// the text a value holds, in any case.
#[derive(Debug, Clone, PartialEq)]
pub struct Text<T> {
    pub eq: Option<T>,
    pub ne: Option<T>,
    pub one_of: Vec<T>,
    pub not_in: Vec<T>,
    pub contains: Option<String>,
    pub is_null: Option<bool>,
}

// Default is written out: a derive would ask it of T, which a filter of
// no operator does not need.
impl<T> Default for Equals<T> {
    fn default() -> Self {
        Self {
            eq: None,
            ne: None,
            one_of: Vec::new(),
            not_in: Vec::new(),
            is_null: None,
        }
    }
}

impl<T> Default for Ordered<T> {
    fn default() -> Self {
        Self {
            eq: None,
            ne: None,
            one_of: Vec::new(),
            not_in: Vec::new(),
            gt: None,
            gte: None,
            lt: None,
            lte: None,
            is_null: None,
        }
    }
}

impl<T> Default for Text<T> {
    fn default() -> Self {
        Self {
            eq: None,
            ne: None,
            one_of: Vec::new(),
            not_in: Vec::new(),
            contains: None,
            is_null: None,
        }
    }
}

/// One field's operators, of any shape, as [`append_filter`] writes them.
struct FilterOperators<'a, T> {
    eq: Option<&'a T>,
    ne: Option<&'a T>,
    one_of: &'a [T],
    not_in: &'a [T],
    gt: Option<&'a T>,
    gte: Option<&'a T>,
    lt: Option<&'a T>,
    lte: Option<&'a T>,
    contains: Option<&'a str>,
    is_null: Option<bool>,
}

/// Appends one field's filter to a request's query in the bracket form
/// (D106), a pair for each operator set, in the operators' order:
/// `filter[field]=value` for `eq` and `filter[field][op]=value` for any
/// other, `one_of` as `in` and `not_in` as `notIn`, each with its values
/// joined by commas. What the route would refuse is refused before the
/// request: more values than an `in` or a `notIn` may list, one of them
/// that the comma-separated value cannot carry as it is, a `contains` of
/// no text, and an `is_null` on a field that is never null.
fn append_filter<T: std::fmt::Display>(
    field: &str,
    nullable: bool,
    operators: FilterOperators<'_, T>,
    query_params: &mut Vec<(String, String)>,
) -> Result<(), SDKError> {
    let name = format!("filter[{}]", field);
    if let Some(value) = operators.eq {
        query_params.push((name.clone(), value.to_string()));
    }
    if let Some(value) = operators.ne {
        query_params.push((format!("{}[ne]", name), value.to_string()));
    }
    for (operator, values) in [("in", operators.one_of), ("notIn", operators.not_in)] {
        if values.is_empty() {
            continue;
        }
        let list_name = format!("{}[{}]", name, operator);
        if values.len() > FILTER_MAX_IN_VALUES {
            return Err(SDKError::config(format!(
                "{} must hold at most {} values",
                list_name, FILTER_MAX_IN_VALUES
            )));
        }
        let mut items = Vec::with_capacity(values.len());
        for (index, value) in values.iter().enumerate() {
            let text = value.to_string();
            check_query_list_item(&list_name, index, &text)?;
            items.push(text);
        }
        query_params.push((list_name, items.join(",")));
    }
    for (operator, value) in [
        ("gt", operators.gt),
        ("gte", operators.gte),
        ("lt", operators.lt),
        ("lte", operators.lte),
    ] {
        if let Some(value) = value {
            query_params.push((format!("{}[{}]", name, operator), value.to_string()));
        }
    }
    if let Some(text) = operators.contains {
        if text.is_empty() {
            return Err(SDKError::config(format!("{}[contains] needs text", name)));
        }
        query_params.push((format!("{}[contains]", name), text.to_string()));
    }
    if let Some(is_null) = operators.is_null {
        if !nullable {
            return Err(SDKError::config(format!("{} takes no operator isNull", name)));
        }
        query_params.push((format!("{}[isNull]", name), is_null.to_string()));
    }
    Ok(())
}

impl<T: std::fmt::Display> Equals<T> {
    /// Appends the filter of `field` to a request's query in the bracket
    /// form (D106), a pair of a name and a value for each operator set.
    /// `nullable` is whether the field may be null: an `is_null` on one
    /// that may not is refused, as the route refuses it.
    pub fn append_query(
        &self,
        field: &str,
        nullable: bool,
        query_params: &mut Vec<(String, String)>,
    ) -> Result<(), SDKError> {
        let operators = FilterOperators {
            eq: self.eq.as_ref(),
            ne: self.ne.as_ref(),
            one_of: &self.one_of,
            not_in: &self.not_in,
            gt: None,
            gte: None,
            lt: None,
            lte: None,
            contains: None,
            is_null: self.is_null,
        };
        append_filter(field, nullable, operators, query_params)
    }
}

impl<T: std::fmt::Display> Ordered<T> {
    /// Appends the filter of `field` to a request's query, as
    /// [`Equals::append_query`] does.
    pub fn append_query(
        &self,
        field: &str,
        nullable: bool,
        query_params: &mut Vec<(String, String)>,
    ) -> Result<(), SDKError> {
        let operators = FilterOperators {
            eq: self.eq.as_ref(),
            ne: self.ne.as_ref(),
            one_of: &self.one_of,
            not_in: &self.not_in,
            gt: self.gt.as_ref(),
            gte: self.gte.as_ref(),
            lt: self.lt.as_ref(),
            lte: self.lte.as_ref(),
            contains: None,
            is_null: self.is_null,
        };
        append_filter(field, nullable, operators, query_params)
    }
}

impl<T: std::fmt::Display> Text<T> {
    /// Appends the filter of `field` to a request's query, as
    /// [`Equals::append_query`] does.
    pub fn append_query(
        &self,
        field: &str,
        nullable: bool,
        query_params: &mut Vec<(String, String)>,
    ) -> Result<(), SDKError> {
        let operators = FilterOperators {
            eq: self.eq.as_ref(),
            ne: self.ne.as_ref(),
            one_of: &self.one_of,
            not_in: &self.not_in,
            gt: None,
            gte: None,
            lt: None,
            lte: None,
            contains: self.contains.as_deref(),
            is_null: self.is_null,
        };
        append_filter(field, nullable, operators, query_params)
    }
}

/// Refuses a filter that wrote more parameters than a request may hold
/// (D106), as the route's reader would.
pub fn check_filter_count(count: usize) -> Result<(), SDKError> {
    if count > FILTER_MAX_PARAMETERS {
        return Err(SDKError::config(format!(
            "filter must hold at most {} filters",
            FILTER_MAX_PARAMETERS
        )));
    }
    Ok(())
}

/// The most groups a filter's `or` may list (#816), as the route reads
/// them.
pub const FILTER_MAX_GROUPS: usize = 5;

/// A group's field as `append_query` names it (#816): its parameters are
/// `filter[or][n][field]` and `filter[or][n][field][op]`.
pub fn filter_group_field(place: usize, field: &str) -> String {
    format!("or][{}][{}", place, field)
}

/// Refuses a filter of more groups than a request may hold (#816), as the
/// route's reader would.
pub fn check_filter_groups(count: usize) -> Result<(), SDKError> {
    if count > FILTER_MAX_GROUPS {
        return Err(SDKError::config(format!(
            "filter[or] must hold at most {} groups",
            FILTER_MAX_GROUPS
        )));
    }
    Ok(())
}

/// Refuses a group (#816) that holds groups of its own, which no request
/// can send, or that wrote no parameter: it would keep every item, and
/// sent as nothing it would not be there at all.
pub fn check_filter_group(place: usize, written: usize, nested: bool) -> Result<(), SDKError> {
    if nested {
        return Err(SDKError::config(format!(
            "filter[or][{}] must hold no groups of its own",
            place
        )));
    }
    if written == 0 {
        return Err(SDKError::config(format!(
            "filter[or][{}] must hold at least one filter",
            place
        )));
    }
    Ok(())
}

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

/// Checks `text`, item `index` of the list query parameter `name`, which is
/// sent as one comma-separated value (?name=a,b). The route splits that
/// value on commas, trims each item and refuses an empty one, so an item
/// that is empty or blank, or holds a comma or surrounding space, cannot be
/// sent as it is. A filter's `in` and `notIn` are read the same (D106).
pub fn check_query_list_item(name: &str, index: usize, text: &str) -> Result<(), SDKError> {
    if text.trim().is_empty() {
        return Err(SDKError::config(format!("{}[{}] is required", name, index)));
    }
    if text.contains(',') || text.trim() != text {
        return Err(SDKError::config(format!(
            "{}[{}] must not contain a comma or surrounding space",
            name, index
        )));
    }
    Ok(())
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
const INPUT_SCHEMAS_JSON: &str = r###"{"BasketInput":{"description":"Request body: the lines of a basket to place.","properties":{"lines":{"items":{"$ref":"#/components/schemas/BasketLine"},"maxItems":5,"minItems":1,"type":"array"}},"required":["lines"],"type":"object"},"BasketLine":{"description":"One line of a basket: an item and how many of it.","properties":{"itemId":{"description":"UUID v4 with automatic base62 encoding for client-facing APIs","pattern":"^([0-9A-Za-z]{1,22}|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})$","type":"string"},"quantity":{"format":"double","maximum":9,"minimum":1,"type":"number"}},"required":["itemId","quantity"],"type":"object"}}"###;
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

/// A page of a paged list (D60): its items, and `next`, the cursor of the
/// next page, `None` after the last. Pass `next` back as the query's
/// `cursor` for the next page, with the same other parameters. A page may
/// hold fewer items than its limit, even none, while `next` is not `None`.
#[derive(Debug, Clone, PartialEq)]
pub struct Page<T> {
    pub items: Vec<T>,
    pub next: Option<String>,
}

impl<T: Serialize> Serialize for Page<T> {
    fn serialize<S: serde::Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        use serde::ser::SerializeStruct;
        let mut state = serializer.serialize_struct("Page", 2)?;
        state.serialize_field("items", &self.items)?;
        state.serialize_field("next", &self.next)?;
        state.end()
    }
}

impl<'de, T: serde::Deserialize<'de>> serde::Deserialize<'de> for Page<T> {
    fn deserialize<D: serde::Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        struct PageVisitor<T>(std::marker::PhantomData<T>);

        impl<'de, T: serde::Deserialize<'de>> serde::de::Visitor<'de> for PageVisitor<T> {
            type Value = Page<T>;

            fn expecting(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
                formatter.write_str("struct Page")
            }

            fn visit_map<A: serde::de::MapAccess<'de>>(
                self,
                mut map: A,
            ) -> Result<Self::Value, A::Error> {
                let mut items: Option<Vec<T>> = None;
                let mut next: Option<Option<String>> = None;
                while let Some(key) = map.next_key::<String>()? {
                    match key.as_str() {
                        "items" => {
                            if items.is_some() {
                                return Err(serde::de::Error::duplicate_field("items"));
                            }
                            items = Some(map.next_value()?);
                        }
                        "next" => {
                            if next.is_some() {
                                return Err(serde::de::Error::duplicate_field("next"));
                            }
                            next = Some(map.next_value()?);
                        }
                        _ => {
                            let _ = map.next_value::<serde::de::IgnoredAny>()?;
                        }
                    }
                }
                let items = items.ok_or_else(|| serde::de::Error::missing_field("items"))?;
                let next = next.unwrap_or(None);
                Ok(Page { items, next })
            }
        }

        deserializer.deserialize_map(PageVisitor(std::marker::PhantomData))
    }
}

/// The request of one page a [`Pager`] asks for.
pub type PageFuture<'a, T> =
    std::pin::Pin<Box<dyn std::future::Future<Output = Result<Page<T>, SDKError>> + Send + 'a>>;

/// Yields every item of a paged list (D60), as a paged operation's
/// `<method>_all` returns it: `while let Some(item) = pager.next().await`.
/// It asks for a page, with the last one's `next`, only when the items
/// before it are taken, and holds one page at a time. An error is yielded
/// once and ends it, and so does a page whose `next` is the cursor it was
/// asked with, after that page's items.
pub struct Pager<'a, T> {
    operation: &'static str,
    fetch: Box<dyn FnMut(Option<String>) -> PageFuture<'a, T> + Send + 'a>,
    cursor: Option<String>,
    items: std::vec::IntoIter<T>,
    state: PagerState,
}

/// What a [`Pager`] does when its page's items run out.
enum PagerState {
    /// Ask for the page its cursor names.
    More,
    /// Nothing: the last page is taken, or an error was yielded.
    Done,
    /// Yield this error, once.
    Failed(SDKError),
}

impl<'a, T> Pager<'a, T> {
    /// A pager of `operation` whose first page is the one `cursor` names,
    /// the first of the list when it is `None`; `fetch` asks for the page a
    /// cursor names.
    pub fn new(
        operation: &'static str,
        cursor: Option<String>,
        fetch: impl FnMut(Option<String>) -> PageFuture<'a, T> + Send + 'a,
    ) -> Self {
        Self {
            operation,
            fetch: Box::new(fetch),
            cursor,
            items: Vec::new().into_iter(),
            state: PagerState::More,
        }
    }

    /// The next item, or the error that ends the iteration; `None` after
    /// the last item and after an error.
    pub async fn next(&mut self) -> Option<Result<T, SDKError>> {
        loop {
            if let Some(item) = self.items.next() {
                return Some(Ok(item));
            }
            match std::mem::replace(&mut self.state, PagerState::Done) {
                PagerState::Done => return None,
                PagerState::Failed(err) => return Some(Err(err)),
                PagerState::More => {}
            }
            let asked = self.cursor.take();
            let page = match (self.fetch)(asked.clone()).await {
                Ok(page) => page,
                Err(err) => return Some(Err(err)),
            };
            self.items = page.items.into_iter();
            self.state = match page.next {
                None => PagerState::Done,
                Some(next) if asked.as_ref() == Some(&next) => PagerState::Failed(SDKError::contract(format!(
                    "{} returned the cursor it was sent",
                    self.operation
                ))),
                Some(next) => {
                    self.cursor = Some(next);
                    PagerState::More
                }
            };
        }
    }
}
