//! SCIM 2.0 (RFC 7643, RFC 7644) over the users and teams an issuer's
//! directory keeps (#1323). [`ScimServer`] answers a request that carried
//! the secret; the transport's half, the secret and the bytes, is
//! `scim_axum`'s. The TypeScript runtime's `scim.ts` answers the same, which
//! `runtime/http/testdata/scim_parity.json` holds both to.
//!
//! A User is a user of the directory's: `userName` the login, `externalId`
//! the subject their tokens carry, `displayName` the name, and `active`
//! whether they may sign in. A Group is a team of the directory's:
//! `displayName` its name, `externalId` the issuer's id of it, and `members`
//! users and other groups of the directory's. An attribute of RFC 7643 that
//! has no column here, an email or a title, is passed over wherever a
//! request may write it, so an issuer's default mapping needs no change;
//! Schemas lists the ones that are kept.

use std::collections::HashSet;
use std::sync::{Arc, LazyLock};

use regex::Regex;
use serde_json::{json, Map, Value};

use super::directory::{detail_of, DirectoryUserEntry, UserDirectory};
use super::directory_store::{
    DirectoryMemberKind, DirectoryMembersChange, DirectoryPage, DirectoryTeam, DirectoryTeamChange,
    DirectoryTeamFilter, DirectoryUser, DirectoryUserChange, DirectoryUserFilter, NewDirectoryTeam,
};
use super::store::StoreError;
use super::time::format_sqlite;

/// The path the SCIM routes are under, at the application's root.
pub const SCIM_PATH: &str = "/scim/v2";

pub const SCIM_USER_SCHEMA: &str = "urn:ietf:params:scim:schemas:core:2.0:User";
pub const SCIM_GROUP_SCHEMA: &str = "urn:ietf:params:scim:schemas:core:2.0:Group";
const SCHEMA_SCHEMA: &str = "urn:ietf:params:scim:schemas:core:2.0:Schema";
const RESOURCE_TYPE_SCHEMA: &str = "urn:ietf:params:scim:schemas:core:2.0:ResourceType";
const CONFIG_SCHEMA: &str = "urn:ietf:params:scim:schemas:core:2.0:ServiceProviderConfig";
const LIST_SCHEMA: &str = "urn:ietf:params:scim:api:messages:2.0:ListResponse";
const ERROR_SCHEMA: &str = "urn:ietf:params:scim:api:messages:2.0:Error";

/// The resources of a page when the request names no count, and the most it
/// may.
pub const SCIM_DEFAULT_COUNT: i64 = 100;
pub const SCIM_MAX_COUNT: i64 = 200;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ScimMethod {
    Get,
    Post,
    Put,
    Patch,
    Delete,
}

impl ScimMethod {
    #[cfg(feature = "server")]
    pub(super) const ALL: [ScimMethod; 5] = [
        ScimMethod::Get,
        ScimMethod::Post,
        ScimMethod::Put,
        ScimMethod::Patch,
        ScimMethod::Delete,
    ];

    pub fn as_str(self) -> &'static str {
        match self {
            ScimMethod::Get => "GET",
            ScimMethod::Post => "POST",
            ScimMethod::Put => "PUT",
            ScimMethod::Patch => "PATCH",
            ScimMethod::Delete => "DELETE",
        }
    }
}

/// A request under [`SCIM_PATH`].
#[derive(Clone, Copy, Debug)]
pub struct ScimRequest<'a> {
    pub method: ScimMethod,
    /// The endpoint, such as `Users`, and the id after it, when the path has
    /// one.
    pub endpoint: &'a str,
    pub id: Option<&'a str>,
    /// The query's parameters, decoded.
    pub query: &'a [(String, String)],
    /// The body; empty for a request without one.
    pub body: &'a [u8],
    /// The API's public base, which a resource's location is under.
    pub base: &'a str,
}

/// An answer: a JSON body, or `None` for none.
#[derive(Clone, Debug, PartialEq)]
pub struct ScimAnswer {
    pub status: u16,
    pub body: Option<Value>,
    /// The `Location` of a created resource.
    pub location: Option<String>,
}

fn ok(status: u16, body: Value) -> ScimAnswer {
    ScimAnswer {
        status,
        body: Some(body),
        location: None,
    }
}

const NO_CONTENT: ScimAnswer = ScimAnswer {
    status: 204,
    body: None,
    location: None,
};

/// The answer of a status with its error body (RFC 7644, section 3.12).
pub fn scim_error(status: u16, detail: &str, scim_type: Option<&str>) -> ScimAnswer {
    let mut body = json!({
        "schemas": [ERROR_SCHEMA],
        "status": status.to_string(),
        "detail": detail,
    });
    if let Some(scim_type) = scim_type {
        body["scimType"] = scim_type.into();
    }
    ok(status, body)
}

/// Why a request ends without its answer.
enum Failure {
    Refused(ScimAnswer),
    Store(StoreError),
}

impl From<StoreError> for Failure {
    fn from(err: StoreError) -> Self {
        Failure::Store(err)
    }
}

type Result<T> = std::result::Result<T, Failure>;

/// The 400 of `detail`.
fn bad(detail: impl AsRef<str>, scim_type: &str) -> Failure {
    Failure::Refused(scim_error(400, detail.as_ref(), Some(scim_type)))
}

fn required(attribute: &str) -> Failure {
    bad(format!("{attribute} is required"), "invalidValue")
}

type Json = Map<String, Value>;

/// Whether a value says an attribute has none (RFC 7643, section 2.5).
fn unassigned(value: Option<&Value>) -> bool {
    match value {
        None | Some(Value::Null) => true,
        Some(Value::String(text)) => text.is_empty(),
        Some(Value::Array(list)) => list.is_empty(),
        Some(_) => false,
    }
}

/// What a request says of an attribute: nothing, that it has no value, or
/// the value.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
enum Said<T> {
    #[default]
    Nothing,
    None,
    Value(T),
}

impl<T> Said<T> {
    fn of(value: Option<T>) -> Self {
        value.map_or(Said::None, Said::Value)
    }

    fn value(&self) -> Option<&T> {
        match self {
            Said::Value(value) => Some(value),
            Said::Nothing | Said::None => None,
        }
    }

    fn is_none(&self) -> bool {
        matches!(self, Said::None)
    }
}

/// What a request changes of a user.
#[derive(Default)]
struct UserAttributes {
    user_name: Said<String>,
    external_id: Said<String>,
    active: Said<bool>,
    display_name: Said<String>,
    formatted: Said<String>,
    given_name: Said<String>,
    family_name: Said<String>,
}

/// What a request changes of a group. `members` holds what its operations
/// come to, in order.
#[derive(Default)]
struct GroupAttributes {
    display_name: Said<String>,
    external_id: Said<String>,
    members: Option<DirectoryMembersChange>,
}

/// An attribute a path names: its name and its sub-attribute's in lower
/// case, and the filter between brackets.
#[derive(Clone, Debug, PartialEq, Eq)]
struct AttributePath {
    name: String,
    sub: Option<String>,
    filter: Option<String>,
    /// False for an attribute of a schema extension, which none here is kept
    /// from.
    core: bool,
}

impl AttributePath {
    fn is(&self, name: &str) -> bool {
        self.core && self.name == name
    }
}

fn is_attribute_name(text: &str) -> bool {
    let mut chars = text.chars();
    chars
        .next()
        .is_some_and(|c| c.is_ascii_alphabetic() || c == '$')
        && chars.all(|c| c.is_ascii_alphanumeric() || matches!(c, '_' | '$' | '-'))
}

/// Reads `name`, `name.sub`, `name[filter]` and `name[filter].sub`, each
/// after a schema's URN or not; `None` for text that is none.
fn parse_path(text: &str, schema: &str) -> Option<AttributePath> {
    let trimmed = text.trim();
    let (head, filter, tail) = match trimmed.find('[') {
        None => (trimmed, None, ""),
        Some(open) => {
            let close = trimmed.rfind(']').filter(|close| *close > open)?;
            let tail = &trimmed[close + 1..];
            if !tail.is_empty() && !tail.starts_with('.') {
                return None;
            }
            (
                &trimmed[..open],
                Some(trimmed[open + 1..close].to_owned()),
                tail,
            )
        }
    };
    let (urn, name) = match head.rsplit_once(':') {
        Some((urn, name)) => (Some(urn.to_lowercase()), name),
        None => (None, head),
    };
    if urn.as_ref().is_some_and(|urn| !urn.starts_with("urn:")) {
        return None;
    }
    // A path that is an extension's URN alone names the extension's whole
    // object; it splits at its version, and is no attribute here either way.
    let core = urn.is_none_or(|urn| urn == schema.to_lowercase());
    let whole = format!("{name}{tail}");
    let parts: Vec<&str> = whole.split('.').collect();
    if parts.len() > 2 || !parts.iter().all(|part| is_attribute_name(part)) {
        return None;
    }
    Some(AttributePath {
        name: parts[0].to_lowercase(),
        sub: parts.get(1).map(|sub| sub.to_lowercase()),
        filter,
        core,
    })
}

static EQUALS: LazyLock<Regex> = LazyLock::new(|| {
    Regex::new(r#"(?is)^\s*(\S+)\s+eq\s+(".*")\s*$"#).expect("the pattern is a constant")
});

/// `attribute eq "value"`, the one comparison the filters here take: the
/// attribute, its sub-attribute after a dot, and the value. `None` for any
/// other.
fn parse_equals(text: &str, schema: &str) -> Option<(String, String)> {
    let found = EQUALS.captures(text)?;
    let value: String = serde_json::from_str(&found[2]).ok()?;
    let path = parse_path(&found[1], schema)?;
    if !path.core || path.filter.is_some() {
        return None;
    }
    Some((
        match path.sub {
            None => path.name,
            Some(sub) => format!("{}.{sub}", path.name),
        },
        value,
    ))
}

fn text_of(value: Option<&Value>, attribute: &str) -> Result<Option<String>> {
    if unassigned(value) {
        return Ok(None);
    }
    let Some(Value::String(text)) = value else {
        return Err(bad(format!("{attribute} must be a string"), "invalidValue"));
    };
    if text.contains('\0') {
        return Err(bad(format!("{attribute} holds a NUL"), "invalidValue"));
    }
    Ok((!text.trim().is_empty()).then(|| text.clone()))
}

/// A boolean, or the text of one, which some issuers send.
fn boolean_of(value: Option<&Value>, attribute: &str) -> Result<Option<bool>> {
    if unassigned(value) {
        return Ok(None);
    }
    match value {
        Some(Value::Bool(value)) => Ok(Some(*value)),
        Some(Value::String(text)) if text.eq_ignore_ascii_case("true") => Ok(Some(true)),
        Some(Value::String(text)) if text.eq_ignore_ascii_case("false") => Ok(Some(false)),
        _ => Err(bad(
            format!("{attribute} must be true or false"),
            "invalidValue",
        )),
    }
}

/// The ids of a `members` value: a list of `{value}`, or one.
fn members_of(value: Option<&Value>) -> Result<Vec<String>> {
    let Some(value) = value.filter(|value| !unassigned(Some(value))) else {
        return Ok(Vec::new());
    };
    let list = match value {
        Value::Array(list) => list.as_slice(),
        one => std::slice::from_ref(one),
    };
    list.iter()
        .map(|member| {
            let id = match member {
                Value::Object(member) => text_of(attribute_of(member, "value"), "members.value")?,
                _ => None,
            };
            id.ok_or_else(|| {
                bad(
                    "each of members must have the value of a member, its id",
                    "invalidValue",
                )
            })
        })
        .collect()
}

/// The value of an object's attribute, whose name SCIM reads in any case.
fn attribute_of<'a>(object: &'a Json, name: &str) -> Option<&'a Value> {
    object.get(name).or_else(|| {
        object
            .iter()
            .find(|(key, _)| key.eq_ignore_ascii_case(name))
            .map(|(_, value)| value)
    })
}

/// Whether a client may not write an attribute, which a body may carry back
/// and a path may not name.
fn read_only(name: &str) -> bool {
    matches!(name, "id" | "meta" | "schemas" | "groups")
}

/// Writes one attribute of a user into `changes`. Attributes that are not
/// kept are passed over.
fn set_user_attribute(
    changes: &mut UserAttributes,
    path: &AttributePath,
    value: Option<&Value>,
) -> Result<()> {
    if !path.core || path.filter.is_some() {
        return Ok(());
    }
    match (path.name.as_str(), path.sub.as_deref()) {
        ("name", None) => {
            if let Some(Value::Object(name)) = value {
                for (key, inner) in name {
                    set_name_attribute(changes, &key.to_lowercase(), Some(inner))?;
                }
            }
        }
        ("name", Some(sub)) => set_name_attribute(changes, sub, value)?,
        ("username", None) => changes.user_name = Said::of(text_of(value, "userName")?),
        ("externalid", None) => changes.external_id = Said::of(text_of(value, "externalId")?),
        ("displayname", None) => changes.display_name = Said::of(text_of(value, "displayName")?),
        ("active", None) => changes.active = Said::of(boolean_of(value, "active")?),
        _ => {}
    }
    Ok(())
}

fn set_name_attribute(
    changes: &mut UserAttributes,
    sub: &str,
    value: Option<&Value>,
) -> Result<()> {
    match sub {
        "formatted" => changes.formatted = Said::of(text_of(value, "name.formatted")?),
        "givenname" => changes.given_name = Said::of(text_of(value, "name.givenName")?),
        "familyname" => changes.family_name = Said::of(text_of(value, "name.familyName")?),
        _ => {}
    }
    Ok(())
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum Op {
    Add,
    Replace,
    Remove,
}

impl Op {
    fn as_str(self) -> &'static str {
        match self {
            Op::Add => "add",
            Op::Replace => "replace",
            Op::Remove => "remove",
        }
    }
}

/// Writes one attribute of a group into `changes`, members by `op`.
fn set_group_attribute(
    changes: &mut GroupAttributes,
    path: &AttributePath,
    value: Option<&Value>,
    op: Op,
) -> Result<()> {
    if !path.core || path.filter.is_some() || path.sub.is_some() {
        return Ok(());
    }
    match path.name.as_str() {
        "displayname" => changes.display_name = Said::of(text_of(value, "displayName")?),
        "externalid" => changes.external_id = Said::of(text_of(value, "externalId")?),
        "members" => change_members(changes, op, members_of(value)?),
        _ => {}
    }
    Ok(())
}

/// Applies one operation to a change of members, after the ones it holds.
fn change_members(changes: &mut GroupAttributes, op: Op, ids: Vec<String>) {
    let members = changes.members.get_or_insert_default();
    if op == Op::Replace {
        *members = DirectoryMembersChange {
            replace: Some(ids),
            ..DirectoryMembersChange::default()
        };
        return;
    }
    let named: HashSet<&String> = ids.iter().collect();
    members.add.retain(|id| !named.contains(id));
    members.remove.retain(|id| !named.contains(id));
    if op == Op::Add {
        members.add.extend(ids);
    } else {
        if let Some(replace) = &mut members.replace {
            replace.retain(|id| !named.contains(id));
        }
        members.remove.extend(ids);
    }
}

/// The attributes of a whole resource's body, or of a PATCH operation's with
/// no path.
fn each_attribute<'a>(
    body: &'a Json,
    schema: &'a str,
) -> impl Iterator<Item = (AttributePath, &'a Value)> + 'a {
    body.iter().filter_map(move |(key, value)| {
        let path = parse_path(key, schema).filter(|path| !read_only(&path.name))?;
        Some((path, value))
    })
}

fn user_attributes(body: &Json) -> Result<UserAttributes> {
    let mut changes = UserAttributes::default();
    for (path, value) in each_attribute(body, SCIM_USER_SCHEMA) {
        set_user_attribute(&mut changes, &path, Some(value))?;
    }
    Ok(changes)
}

fn group_attributes(body: &Json) -> Result<GroupAttributes> {
    let mut changes = GroupAttributes::default();
    for (path, value) in each_attribute(body, SCIM_GROUP_SCHEMA) {
        set_group_attribute(&mut changes, &path, Some(value), Op::Replace)?;
    }
    Ok(changes)
}

/// What a request's name attributes come to: `displayName`, else
/// `name.formatted`, else the given and family names; `None` when it has
/// none of them. `whole` is for a body of the whole user.
fn user_name_of(changes: &UserAttributes, whole: bool) -> Option<String> {
    if let Some(name) = changes
        .display_name
        .value()
        .or_else(|| changes.formatted.value())
    {
        return Some(name.clone());
    }
    let parts: Vec<&str> = [&changes.given_name, &changes.family_name]
        .into_iter()
        .filter_map(|name| name.value().map(String::as_str))
        .collect();
    // A PATCH of one of the two leaves the other's value unknown.
    if parts.len() >= if whole { 1 } else { 2 } {
        return Some(parts.join(" "));
    }
    (whole || changes.display_name.is_none()).then(String::new)
}

struct Operation<'a> {
    op: Op,
    path: Option<AttributePath>,
    value: Option<&'a Value>,
}

impl<'a> Operation<'a> {
    /// The value of an operation without a path, its attributes.
    fn attributes(&self) -> Option<&'a Json> {
        self.value.and_then(Value::as_object)
    }
}

/// The operations of a PATCH body (RFC 7644, section 3.5.2).
fn operations_of<'a>(body: &'a Json, schema: &str) -> Result<Vec<Operation<'a>>> {
    let operations = attribute_of(body, "Operations")
        .and_then(Value::as_array)
        .filter(|operations| !operations.is_empty())
        .ok_or_else(|| {
            bad(
                "a PATCH needs Operations, a list of at least one",
                "invalidSyntax",
            )
        })?;
    operations
        .iter()
        .map(|operation| {
            let Value::Object(operation) = operation else {
                return Err(bad("each of Operations must be an object", "invalidSyntax"));
            };
            let named = attribute_of(operation, "op")
                .and_then(Value::as_str)
                .map(str::to_lowercase);
            let op = match named.as_deref() {
                Some("add") => Op::Add,
                Some("replace") => Op::Replace,
                Some("remove") => Op::Remove,
                _ => return Err(bad("op must be add, replace or remove", "invalidSyntax")),
            };
            let value = attribute_of(operation, "value");
            let text = match attribute_of(operation, "path") {
                None | Some(Value::Null) => None,
                Some(Value::String(text)) if text.is_empty() => None,
                Some(text) => Some(text),
            };
            let Some(text) = text else {
                if op == Op::Remove {
                    return Err(bad("a remove needs a path", "noTarget"));
                }
                if !value.is_some_and(Value::is_object) {
                    return Err(bad(
                        format!(
                            "a {} without a path needs a value of attributes",
                            op.as_str()
                        ),
                        "invalidValue",
                    ));
                }
                return Ok(Operation {
                    op,
                    path: None,
                    value,
                });
            };
            let path = text
                .as_str()
                .and_then(|text| parse_path(text, schema))
                .ok_or_else(|| bad(format!("{text} is not an attribute's path"), "invalidPath"))?;
            if path.core && read_only(&path.name) {
                return Err(bad(format!("{} is read-only", path.name), "mutability"));
            }
            Ok(Operation {
                op,
                path: Some(path),
                value,
            })
        })
        .collect()
}

/// Which top-level attributes an answer has (RFC 7644, section 3.9): those
/// asked for, or all but those left out. `id` and `schemas` are always
/// there.
struct Projection {
    attributes: Option<HashSet<String>>,
    excluded: HashSet<String>,
}

impl Projection {
    fn of(query: &[(String, String)], schema: &str) -> Projection {
        let names = |parameter: &str| {
            query_value(query, parameter)
                .filter(|text| !text.trim().is_empty())
                .map(|text| {
                    text.split(',')
                        .filter_map(|name| parse_path(name, schema).map(|path| path.name))
                        .collect::<HashSet<String>>()
                })
        };
        Projection {
            attributes: names("attributes"),
            excluded: names("excludedAttributes").unwrap_or_default(),
        }
    }

    fn named(&self) -> bool {
        self.attributes.is_some()
    }

    fn has(&self, attribute: &str) -> bool {
        if matches!(attribute, "id" | "schemas") {
            return true;
        }
        let name = attribute.to_lowercase();
        match &self.attributes {
            Some(attributes) => attributes.contains(&name),
            None => !self.excluded.contains(&name),
        }
    }

    fn project(&self, resource: Value) -> Value {
        match resource {
            Value::Object(resource) => resource
                .into_iter()
                .filter(|(name, _)| self.has(name))
                .collect::<Json>()
                .into(),
            other => other,
        }
    }
}

fn query_value<'a>(query: &'a [(String, String)], name: &str) -> Option<&'a str> {
    query
        .iter()
        .find(|(key, _)| key.eq_ignore_ascii_case(name))
        .map(|(_, value)| value.as_str())
}

fn integer_of(query: &[(String, String)], name: &str, fallback: i64) -> Result<i64> {
    let Some(text) = query_value(query, name).filter(|text| !text.is_empty()) else {
        return Ok(fallback);
    };
    let digits = text.strip_prefix(['+', '-']).unwrap_or(text);
    if !(1..=9).contains(&digits.len()) || !digits.bytes().all(|b| b.is_ascii_digit()) {
        return Err(bad(format!("{name} must be an integer"), "invalidValue"));
    }
    text.parse()
        .map_err(|_| bad(format!("{name} must be an integer"), "invalidValue"))
}

/// The page a list request asks for. `startIndex` counts from 1, and a lower
/// one is 1.
fn page_of(query: &[(String, String)]) -> Result<DirectoryPage> {
    Ok(DirectoryPage {
        offset: integer_of(query, "startIndex", 1)?.max(1) - 1,
        limit: integer_of(query, "count", SCIM_DEFAULT_COUNT)?.clamp(0, SCIM_MAX_COUNT),
    })
}

fn list_answer(resources: Vec<Value>, total: i64, offset: i64) -> ScimAnswer {
    ok(
        200,
        json!({
            "schemas": [LIST_SCHEMA],
            "totalResults": total,
            "startIndex": offset + 1,
            "itemsPerPage": resources.len(),
            "Resources": resources,
        }),
    )
}

fn body_of(request: &ScimRequest<'_>) -> Result<Json> {
    match serde_json::from_slice(request.body) {
        Ok(Value::Object(body)) => Ok(body),
        Ok(_) => Err(bad("the body is not a JSON object", "invalidSyntax")),
        Err(_) => Err(bad("the body is not JSON", "invalidSyntax")),
    }
}

/// Answers SCIM requests from a directory.
#[derive(Clone, Debug)]
pub struct ScimServer {
    directory: Arc<UserDirectory>,
}

impl ScimServer {
    pub fn new(directory: Arc<UserDirectory>) -> ScimServer {
        ScimServer { directory }
    }

    /// The answer to `request`, which carried the secret. A failure that is
    /// no refusal of the request's is an error.
    pub async fn handle(
        &self,
        request: ScimRequest<'_>,
    ) -> std::result::Result<ScimAnswer, StoreError> {
        let err = match self.route(&request).await {
            Ok(answer) | Err(Failure::Refused(answer)) => return Ok(answer),
            Err(Failure::Store(err)) => err,
        };
        let conflict = |detail: &str| Ok(scim_error(409, detail, Some("uniqueness")));
        match &err {
            StoreError::NotFound => Ok(scim_error(
                404,
                &format!(
                    "{} is not in the directory here",
                    Value::from(request.id.unwrap_or_default())
                ),
                None,
            )),
            StoreError::LoginTaken => conflict("userName is another user's"),
            StoreError::ExternalIdentityTaken => conflict("externalId is another user's"),
            StoreError::TeamTaken(reason) => conflict(reason),
            StoreError::TeamInUse => Ok(scim_error(
                409,
                "a row of the application holds the group, which cannot be deleted",
                None,
            )),
            StoreError::NoTenant => Ok(scim_error(403, "Tenant context required", None)),
            StoreError::InvalidLogin { .. }
            | StoreError::InvalidName { .. }
            | StoreError::InvalidMember(_) => {
                Ok(scim_error(400, &detail_of(&err), Some("invalidValue")))
            }
            _ => Err(err),
        }
    }

    async fn route(&self, request: &ScimRequest<'_>) -> Result<ScimAnswer> {
        let endpoint = request.endpoint;
        if endpoint == "Users" {
            return self.users(request).await;
        }
        let teams = self.directory.has_teams();
        if endpoint == "Groups" && teams {
            return self.groups(request).await;
        }
        // Discovery (RFC 7644, section 4).
        let types: &[Resource] = if teams {
            &[Resource::User, Resource::Group]
        } else {
            &[Resource::User]
        };
        let documents: Option<Vec<Value>> = match endpoint {
            "ServiceProviderConfig" => None,
            "ResourceTypes" => Some(
                types
                    .iter()
                    .map(|t| t.resource_type(request.base))
                    .collect(),
            ),
            "Schemas" => Some(
                types
                    .iter()
                    .map(|t| t.schema_document(request.base))
                    .collect(),
            ),
            _ => {
                return Ok(scim_error(
                    404,
                    &format!("no SCIM endpoint is named {}", Value::from(endpoint)),
                    None,
                ))
            }
        };
        if request.method != ScimMethod::Get {
            return Ok(scim_error(405, &format!("{endpoint} is read-only"), None));
        }
        Ok(match (documents, request.id) {
            (None, None) => ok(200, service_provider_config(request.base)),
            (None, Some(_)) => scim_error(404, &format!("{endpoint} has no resources"), None),
            (Some(documents), None) => {
                let total = i64::try_from(documents.len()).unwrap_or(i64::MAX);
                list_answer(documents, total, 0)
            }
            (Some(documents), Some(id)) => documents
                .into_iter()
                .find(|document| document["id"] == id)
                .map_or_else(
                    || {
                        let detail = format!("{} is not one of {endpoint}", Value::from(id));
                        scim_error(404, &detail, None)
                    },
                    |document| ok(200, document),
                ),
        })
    }

    async fn users(&self, request: &ScimRequest<'_>) -> Result<ScimAnswer> {
        let (query, base) = (request.query, request.base);
        let projection = Projection::of(query, SCIM_USER_SCHEMA);
        let answer = |user: &DirectoryUser| ok(200, user_resource(user, base, &projection));
        let Some(id) = request.id else {
            return match request.method {
                ScimMethod::Get => {
                    let page = page_of(query)?;
                    let filter = user_filter(query)?;
                    let users = self.directory.list_users(page, filter.as_ref()).await?;
                    let resources = users
                        .items
                        .iter()
                        .map(|user| user_resource(user, base, &projection))
                        .collect();
                    Ok(list_answer(resources, users.total, page.offset))
                }
                ScimMethod::Post => {
                    let changes = user_attributes(&body_of(request)?)?;
                    let login = changes
                        .user_name
                        .value()
                        .ok_or_else(|| required("userName"))?;
                    let subject = changes.external_id.value().ok_or_else(|| {
                        bad(
                            "externalId is required: it is the subject the issuer's tokens name the user by",
                            "invalidValue",
                        )
                    })?;
                    let user = self
                        .directory
                        .create_user(&DirectoryUserEntry {
                            subject: subject.clone(),
                            login: login.clone(),
                            name: user_name_of(&changes, true),
                            active: changes.active.value().copied().unwrap_or(true),
                        })
                        .await?;
                    Ok(ScimAnswer {
                        status: 201,
                        location: Some(location_of(base, "Users", Some(&user.id))),
                        ..answer(&user)
                    })
                }
                method => Ok(scim_error(
                    405,
                    &format!("Users takes no {}", method.as_str()),
                    None,
                )),
            };
        };
        match request.method {
            ScimMethod::Get => Ok(answer(&self.directory.get_user(id).await?)),
            ScimMethod::Delete => {
                self.directory.remove_user(id).await?;
                Ok(NO_CONTENT)
            }
            ScimMethod::Put => {
                let changes = user_attributes(&body_of(request)?)?;
                let login = changes
                    .user_name
                    .value()
                    .ok_or_else(|| required("userName"))?;
                // What identifies the user and what lets them in stay as
                // they are when the body leaves them out.
                let change = DirectoryUserChange {
                    login: Some(login.clone()),
                    name: user_name_of(&changes, true),
                    subject: changes.external_id.value().cloned(),
                    active: changes.active.value().copied(),
                };
                Ok(answer(&self.directory.update_user(id, &change).await?))
            }
            ScimMethod::Patch => {
                let body = body_of(request)?;
                let mut changes = UserAttributes::default();
                for operation in operations_of(&body, SCIM_USER_SCHEMA)? {
                    match (&operation.path, operation.attributes()) {
                        (Some(path), _) => {
                            let value = operation.value.filter(|_| operation.op != Op::Remove);
                            set_user_attribute(&mut changes, path, value)?;
                        }
                        (None, Some(attributes)) => {
                            for (path, value) in each_attribute(attributes, SCIM_USER_SCHEMA) {
                                set_user_attribute(&mut changes, &path, Some(value))?;
                            }
                        }
                        (None, None) => {}
                    }
                }
                for (attribute, removed) in [
                    ("userName", changes.user_name.is_none()),
                    ("externalId", changes.external_id.is_none()),
                    ("active", changes.active.is_none()),
                ] {
                    if removed {
                        return Err(bad(format!("{attribute} may not be removed"), "mutability"));
                    }
                }
                let change = DirectoryUserChange {
                    login: changes.user_name.value().cloned(),
                    name: user_name_of(&changes, false),
                    subject: changes.external_id.value().cloned(),
                    active: changes.active.value().copied(),
                };
                Ok(answer(&self.directory.update_user(id, &change).await?))
            }
            ScimMethod::Post => Ok(scim_error(405, "a User takes no POST", None)),
        }
    }

    async fn groups(&self, request: &ScimRequest<'_>) -> Result<ScimAnswer> {
        let (query, base) = (request.query, request.base);
        let projection = Projection::of(query, SCIM_GROUP_SCHEMA);
        let answer = |team: &DirectoryTeam| ok(200, group_resource(team, base, &projection));
        let Some(id) = request.id else {
            return match request.method {
                ScimMethod::Get => {
                    let page = page_of(query)?;
                    let filter = group_filter(query)?;
                    let teams = self
                        .directory
                        .list_teams(page, filter.as_ref(), projection.has("members"))
                        .await?;
                    let resources = teams
                        .items
                        .iter()
                        .map(|team| group_resource(team, base, &projection))
                        .collect();
                    Ok(list_answer(resources, teams.total, page.offset))
                }
                ScimMethod::Post => {
                    let changes = group_attributes(&body_of(request)?)?;
                    let name = changes
                        .display_name
                        .value()
                        .ok_or_else(|| required("displayName"))?;
                    let team = self
                        .directory
                        .create_team(&NewDirectoryTeam {
                            name: name.clone(),
                            external_id: changes.external_id.value().cloned(),
                            members: changes
                                .members
                                .and_then(|members| members.replace)
                                .unwrap_or_default(),
                        })
                        .await?;
                    Ok(ScimAnswer {
                        status: 201,
                        location: Some(location_of(base, "Groups", Some(&team.id))),
                        ..answer(&team)
                    })
                }
                method => Ok(scim_error(
                    405,
                    &format!("Groups takes no {}", method.as_str()),
                    None,
                )),
            };
        };
        match request.method {
            ScimMethod::Get => Ok(answer(&self.directory.get_team(id).await?)),
            ScimMethod::Delete => {
                self.directory.delete_team(id).await?;
                Ok(NO_CONTENT)
            }
            ScimMethod::Put => {
                let changes = group_attributes(&body_of(request)?)?;
                let name = changes
                    .display_name
                    .value()
                    .ok_or_else(|| required("displayName"))?;
                let change = DirectoryTeamChange {
                    name: Some(name.clone()),
                    external_id: external_id_change(&changes),
                    members: Some(DirectoryMembersChange {
                        replace: Some(
                            changes
                                .members
                                .and_then(|members| members.replace)
                                .unwrap_or_default(),
                        ),
                        ..DirectoryMembersChange::default()
                    }),
                };
                Ok(answer(&self.directory.update_team(id, &change).await?))
            }
            ScimMethod::Patch => {
                let body = body_of(request)?;
                let mut changes = GroupAttributes::default();
                for operation in operations_of(&body, SCIM_GROUP_SCHEMA)? {
                    patch_group(&mut changes, &operation)?;
                }
                if changes.display_name.is_none() {
                    return Err(bad("displayName may not be removed", "mutability"));
                }
                let change = DirectoryTeamChange {
                    name: changes.display_name.value().cloned(),
                    external_id: external_id_change(&changes),
                    members: changes.members,
                };
                let team = self.directory.update_team(id, &change).await?;
                // A group may hold thousands, which no issuer reads back
                // from a PATCH unless it asks for the attributes it wants
                // (RFC 7644, section 3.5.2).
                Ok(if projection.named() {
                    answer(&team)
                } else {
                    NO_CONTENT
                })
            }
            ScimMethod::Post => Ok(scim_error(405, "a Group takes no POST", None)),
        }
    }
}

fn external_id_change(changes: &GroupAttributes) -> Option<Option<String>> {
    match &changes.external_id {
        Said::Nothing => None,
        Said::None => Some(None),
        Said::Value(id) => Some(Some(id.clone())),
    }
}

/// Applies one operation of a group's PATCH to `changes`.
fn patch_group(changes: &mut GroupAttributes, operation: &Operation<'_>) -> Result<()> {
    let (op, value) = (operation.op, operation.value);
    let Some(path) = &operation.path else {
        for (path, value) in operation
            .attributes()
            .into_iter()
            .flat_map(|attributes| each_attribute(attributes, SCIM_GROUP_SCHEMA))
        {
            set_group_attribute(changes, &path, Some(value), op)?;
        }
        return Ok(());
    };
    if path.is("members") && (path.filter.is_some() || path.sub.is_some()) {
        // members[value eq "id"], which a remove alone can mean.
        let member = path
            .filter
            .as_ref()
            .filter(|_| path.sub.is_none())
            .and_then(|filter| parse_equals(filter, SCIM_GROUP_SCHEMA))
            .filter(|(attribute, _)| attribute == "value");
        let Some((_, id)) = member else {
            return Err(bad(
                "a member is named as members[value eq \"<id>\"]",
                if path.sub.is_none() {
                    "invalidFilter"
                } else {
                    "invalidPath"
                },
            ));
        };
        if op != Op::Remove {
            return Err(bad(
                "a member is added by the path members, and one named by its value is only removed",
                "invalidPath",
            ));
        }
        change_members(changes, Op::Remove, vec![id]);
        return Ok(());
    }
    if op != Op::Remove {
        return set_group_attribute(changes, path, value, op);
    }
    if path.is("members") {
        // Some issuers name the members a remove takes in its value.
        if unassigned(value) {
            change_members(changes, Op::Replace, Vec::new());
        } else {
            change_members(changes, Op::Remove, members_of(value)?);
        }
        return Ok(());
    }
    set_group_attribute(changes, path, None, Op::Replace)
}

/// The filter of a list request: the attribute and the value, when it has
/// one. `takes` is what the endpoint's refusal says.
fn filter_of(
    query: &[(String, String)],
    schema: &str,
    takes: &str,
) -> Result<Option<(String, String)>> {
    match query_value(query, "filter").filter(|text| !text.is_empty()) {
        None => Ok(None),
        Some(text) => parse_equals(text, schema)
            .map(Some)
            .ok_or_else(|| bad(takes, "invalidFilter")),
    }
}

fn user_filter(query: &[(String, String)]) -> Result<Option<DirectoryUserFilter>> {
    const TAKES: &str =
        "a filter of Users is userName, externalId, displayName or id, eq, and a string";
    let Some((attribute, value)) = filter_of(query, SCIM_USER_SCHEMA, TAKES)? else {
        return Ok(None);
    };
    Ok(Some(match attribute.as_str() {
        "username" => DirectoryUserFilter::Login(value),
        "externalid" => DirectoryUserFilter::Subject(value),
        "displayname" => DirectoryUserFilter::Name(value),
        "id" => DirectoryUserFilter::Id(value),
        _ => return Err(bad(TAKES, "invalidFilter")),
    }))
}

fn group_filter(query: &[(String, String)]) -> Result<Option<DirectoryTeamFilter>> {
    const TAKES: &str = "a filter of Groups is displayName, externalId or id, eq, and a string";
    let Some((attribute, value)) = filter_of(query, SCIM_GROUP_SCHEMA, TAKES)? else {
        return Ok(None);
    };
    Ok(Some(match attribute.as_str() {
        "externalid" => DirectoryTeamFilter::ExternalId(value),
        "displayname" => DirectoryTeamFilter::Name(value),
        "id" => DirectoryTeamFilter::Id(value),
        _ => return Err(bad(TAKES, "invalidFilter")),
    }))
}

fn location_of(base: &str, endpoint: &str, id: Option<&str>) -> String {
    match id {
        Some(id) => format!("{base}{SCIM_PATH}/{endpoint}/{id}"),
        None => format!("{base}{SCIM_PATH}/{endpoint}"),
    }
}

fn user_resource(user: &DirectoryUser, base: &str, projection: &Projection) -> Value {
    projection.project(json!({
        "schemas": [SCIM_USER_SCHEMA],
        "id": user.id,
        "externalId": user.subject,
        "userName": user.login,
        "displayName": user.name,
        "active": user.active,
        "meta": {
            "resourceType": "User",
            "created": format_sqlite(user.created_at),
            "location": location_of(base, "Users", Some(&user.id)),
        },
    }))
}

fn group_resource(team: &DirectoryTeam, base: &str, projection: &Projection) -> Value {
    let members: Vec<Value> = team
        .members
        .iter()
        .map(|member| {
            let (endpoint, kind) = match member.kind {
                DirectoryMemberKind::User => ("Users", "User"),
                DirectoryMemberKind::Team => ("Groups", "Group"),
            };
            json!({
                "value": member.id,
                "$ref": location_of(base, endpoint, Some(&member.id)),
                "type": kind,
            })
        })
        .collect();
    let mut resource = json!({
        "schemas": [SCIM_GROUP_SCHEMA],
        "id": team.id,
        "displayName": team.name,
        "members": members,
        "meta": {
            "resourceType": "Group",
            "location": location_of(base, "Groups", Some(&team.id)),
        },
    });
    if let Some(external_id) = &team.external_id {
        resource["externalId"] = external_id.as_str().into();
    }
    projection.project(resource)
}

fn service_provider_config(base: &str) -> Value {
    json!({
        "schemas": [CONFIG_SCHEMA],
        "patch": { "supported": true },
        "bulk": { "supported": false, "maxOperations": 0, "maxPayloadSize": 0 },
        "filter": { "supported": true, "maxResults": SCIM_MAX_COUNT },
        "changePassword": { "supported": false },
        "sort": { "supported": false },
        "etag": { "supported": false },
        "authenticationSchemes": [{
            "type": "oauthbearertoken",
            "name": "Bearer secret",
            "description": "The secret of the server's configuration, in the Authorization header",
            "primary": true,
        }],
        "meta": {
            "resourceType": "ServiceProviderConfig",
            "location": location_of(base, "ServiceProviderConfig", None),
        },
    })
}

/// The resources a directory serves, as the discovery endpoints name them.
#[derive(Clone, Copy)]
enum Resource {
    User,
    Group,
}

impl Resource {
    fn name(self) -> &'static str {
        match self {
            Resource::User => "User",
            Resource::Group => "Group",
        }
    }

    fn description(self) -> &'static str {
        match self {
            Resource::User => "A person the issuer signs in",
            Resource::Group => "A team of the issuer's directory",
        }
    }

    fn schema(self) -> &'static str {
        match self {
            Resource::User => SCIM_USER_SCHEMA,
            Resource::Group => SCIM_GROUP_SCHEMA,
        }
    }

    fn resource_type(self, base: &str) -> Value {
        json!({
            "schemas": [RESOURCE_TYPE_SCHEMA],
            "id": self.name(),
            "name": self.name(),
            "endpoint": format!("/{}s", self.name()),
            "description": self.description(),
            "schema": self.schema(),
            "meta": {
                "resourceType": "ResourceType",
                "location": location_of(base, "ResourceTypes", Some(self.name())),
            },
        })
    }

    fn schema_document(self, base: &str) -> Value {
        json!({
            "schemas": [SCHEMA_SCHEMA],
            "id": self.schema(),
            "name": self.name(),
            "description": self.description(),
            "attributes": self.attributes(),
            "meta": {
                "resourceType": "Schema",
                "location": location_of(base, "Schemas", Some(self.schema())),
            },
        })
    }

    fn attributes(self) -> Vec<Value> {
        let hidden = |name: &str, description: &str| {
            schema_attribute(
                name,
                description,
                json!({ "returned": "never", "mutability": "writeOnly" }),
            )
        };
        match self {
            Resource::User => vec![
                schema_attribute(
                    "userName",
                    "The login",
                    json!({ "required": true, "uniqueness": "server" }),
                ),
                schema_attribute(
                    "externalId",
                    "The subject the issuer's tokens name the user by",
                    json!({ "required": true, "caseExact": true, "uniqueness": "server" }),
                ),
                schema_attribute("displayName", "What the user is called", json!({})),
                schema_attribute(
                    "name",
                    "The name displayName is taken from when it is left out",
                    json!({
                        "type": "complex",
                        "returned": "never",
                        "mutability": "writeOnly",
                        "subAttributes": [
                            hidden("formatted", "The full name"),
                            hidden("givenName", "The given name"),
                            hidden("familyName", "The family name"),
                        ],
                    }),
                ),
                schema_attribute(
                    "active",
                    "Whether the user may sign in",
                    json!({ "type": "boolean" }),
                ),
            ],
            Resource::Group => vec![
                schema_attribute(
                    "displayName",
                    "The team's name",
                    json!({ "required": true }),
                ),
                schema_attribute(
                    "externalId",
                    "The group's id at the issuer",
                    json!({ "caseExact": true, "uniqueness": "server" }),
                ),
                schema_attribute(
                    "members",
                    "The users and groups in it",
                    json!({
                        "type": "complex",
                        "multiValued": true,
                        "subAttributes": [
                            schema_attribute(
                                "value",
                                "The member's id",
                                json!({ "required": true, "caseExact": true, "mutability": "immutable" }),
                            ),
                            schema_attribute(
                                "$ref",
                                "The member's location",
                                json!({
                                    "type": "reference",
                                    "referenceTypes": ["User", "Group"],
                                    "caseExact": true,
                                    "mutability": "readOnly",
                                }),
                            ),
                            schema_attribute(
                                "type",
                                "What the member is",
                                json!({ "canonicalValues": ["User", "Group"], "mutability": "readOnly" }),
                            ),
                        ],
                    }),
                ),
            ],
        }
    }
}

/// One attribute of a schema document (RFC 7643, section 7), with `options`
/// over what most have.
fn schema_attribute(name: &str, description: &str, options: Value) -> Value {
    let mut attribute = json!({
        "name": name,
        "type": "string",
        "multiValued": false,
        "description": description,
        "required": false,
        "caseExact": false,
        "mutability": "readWrite",
        "returned": "default",
        "uniqueness": "none",
    });
    if let (Some(attribute), Value::Object(options)) = (attribute.as_object_mut(), options) {
        attribute.extend(options);
    }
    attribute
}
