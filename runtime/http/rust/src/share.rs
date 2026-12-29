//! What a database's definition says of its share links, its invitations and
//! the people its documents mention (#1360, #1348): which tables hold them,
//! which column plays which part, and which tables' rows they open. Every
//! name is a table's or a column's, not quoted.

use std::collections::BTreeMap;

use serde::{Deserialize, Serialize};
use serde_json::Value;

#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod links;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod mentions;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod operations;
#[cfg(any(feature = "postgres", feature = "sqlite"))]
mod people;

#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub use links::{ShareLinkAuthenticator, LINK_ENDED, SIGN_IN_REQUIRED};
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub(crate) use mentions::{mentioned, person_reads};
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub use mentions::{Mentioning, MentionsMessage};
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub(crate) use operations::{access as access_of, mentions as mentions_of};
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub use operations::{ShareOp, ShareOperation, ShareRequest, Sharing};

#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub(crate) use people::{may_have_guests, standing_of, with_teams_now, SystemRows};
#[cfg(any(feature = "postgres", feature = "sqlite"))]
pub use people::{PeopleDefinition, PersonStanding};

/// The reserved principal id that stands, in a resolved audience of a table
/// whose rows may be public or be opened by a link, for every signed-in
/// caller who is no guest. Such a caller has it among its ids where it reads
/// a table whose definition says `members`, and nowhere else.
pub const MEMBERS_PRINCIPAL: &str = "00000000-0000-8000-8000-000000000e01";

/// Whether `id` is [`MEMBERS_PRINCIPAL`], in either form of a UUID.
pub fn is_members_principal(id: &str) -> bool {
    crate::uuid62::parse_uuid(id)
        .is_some_and(|uuid| uuid.hyphenated().to_string() == MEMBERS_PRINCIPAL)
}

/// Whether a request's headers carry a share link's token, well formed or
/// not.
pub fn carries_share_link(headers: &http::HeaderMap) -> bool {
    headers.contains_key(SHARE_LINK_HEADER)
}

/// The request header a share link's token travels in.
pub const SHARE_LINK_HEADER: &str = "share-link";

/// What a share link's token begins with.
pub const SHARE_LINK_TOKEN_PREFIX: &str = "link_";

/// A database's share descriptor.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ShareDefinition {
    /// The descriptor's format.
    pub version: u32,
    /// The `@shareLinks` table.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub links: Option<ShareLinksDefinition>,
    /// The `@invitations` table.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub invitations: Option<InvitationsDefinition>,
    /// The tables whose rows a link or an invitation opens, by type.
    #[serde(default)]
    pub targets: BTreeMap<String, ShareTarget>,
    /// The `@mentions` tables, by type.
    #[serde(default)]
    pub mentions: BTreeMap<String, MentionsDefinition>,
}

/// The `@shareLinks` table. A link whose target's type is not in `targets`
/// opens nothing.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct ShareLinksDefinition {
    /// The table's type.
    #[serde(rename = "type")]
    pub type_name: String,
    /// The table.
    pub table: String,
    /// Its columns.
    pub columns: ShareLinkColumns,
    /// The types a link may open a row of.
    pub targets: Vec<String>,
}

/// The columns of the `@shareLinks` table, each named as its field.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
#[allow(missing_docs)]
pub struct ShareLinkColumns {
    pub id: String,
    pub target_type: String,
    pub target_id: String,
    pub level: String,
    pub ends_at: String,
    pub revoked_at: String,
    pub token_hash: String,
    pub created_by: String,
    pub created_at: String,
    /// None for a table of no tenant.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tenant: Option<String>,
}

/// The `@invitations` table.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct InvitationsDefinition {
    /// The table's type.
    #[serde(rename = "type")]
    pub type_name: String,
    /// The table.
    pub table: String,
    /// Its columns.
    pub columns: InvitationColumns,
    /// The types an address may be invited to a row of.
    pub targets: Vec<String>,
}

/// The columns of the `@invitations` table, each named as its field.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
#[allow(missing_docs)]
pub struct InvitationColumns {
    pub id: String,
    pub email: String,
    pub target_type: String,
    pub target_id: String,
    pub level: String,
    pub invited_by: String,
    pub created_at: String,
    pub ends_at: String,
    pub accepted_at: String,
    pub accepted_by: String,
    pub revoked_at: String,
    /// None for a table of no tenant.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tenant: Option<String>,
}

/// The `@invitations` table with its targets by type, as an identity
/// descriptor holds it for the store that claims them.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ShareInvitation {
    /// The table.
    pub table: String,
    /// Its columns.
    pub columns: InvitationColumns,
    /// The tables it invites an address to a row of, by type.
    pub targets: BTreeMap<String, ShareTarget>,
}

impl ShareInvitation {
    /// Refuses an empty name of a table or a column that must have one, and
    /// a name that holds a NUL, which no quoting carries.
    pub fn check(&self) -> Result<(), String> {
        let value = serde_json::to_value(self).map_err(|err| err.to_string())?;
        check_names("invitation", &value)
    }
}

fn check_names(path: &str, value: &Value) -> Result<(), String> {
    match value {
        Value::String(name) if name.is_empty() => Err(format!("{path} is empty")),
        Value::String(name) if name.contains('\0') => Err(format!("{path} holds a NUL")),
        Value::Array(items) => items
            .iter()
            .enumerate()
            .try_for_each(|(i, item)| check_names(&format!("{path}.{i}"), item)),
        Value::Object(members) => members
            .iter()
            .try_for_each(|(member, item)| check_names(&format!("{path}.{member}"), item)),
        _ => Ok(()),
    }
}

/// A table whose rows a link or an invitation opens.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct ShareTarget {
    /// The table.
    pub table: String,
    /// Its key's column.
    pub key: String,
    /// Whether the key is a UUID.
    #[serde(default)]
    pub uuid: bool,
    /// The tenant's column, if the table has one.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tenant: Option<String>,
    /// The row version's column, if the table has one.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub version: Option<String>,
    /// The soft delete's column, if the table has one.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub deleted_at: Option<String>,
    /// The last update's column, if the table has one.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub updated_at: Option<String>,
    /// The column of the row's own audience.
    pub audience: String,
    /// The column of the level everyone has.
    pub everyone: String,
    /// The column of who owns the row.
    pub owner: String,
    /// Whether [`MEMBERS_PRINCIPAL`] in a resolved column is everyone, as on
    /// a table with `public` or `links`.
    #[serde(default)]
    pub members: bool,
    /// Whether a row may be public.
    #[serde(default)]
    pub public: bool,
    /// Whether a share link may open a row.
    #[serde(default)]
    pub links: bool,
    /// Whether a row may take the audience of the row it is under.
    #[serde(default)]
    pub inherits: bool,
    /// The `@audience`'s `sharePermission`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub permission: Option<String>,
    /// The table's levels, in order.
    pub levels: Vec<ShareLevel>,
}

/// One level of a target.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct ShareLevel {
    /// The level: `read`, `comment` or `edit`.
    pub level: String,
    /// The field a write names the row's own list by.
    pub field: String,
    /// That field's column.
    pub column: String,
    /// The column of whom the level resolves to.
    pub resolved: String,
}

/// The sub-table of the people the documents of a table's rows mention:
/// those they mention now have no `removed_at`.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct MentionsDefinition {
    /// The sub-table.
    pub table: String,
    /// Its columns.
    pub columns: MentionColumns,
    /// The type of the people.
    pub people: String,
    /// The queue class whose messages name whom a write added.
    pub queue: String,
}

/// The columns of a `@mentions` sub-table.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
#[allow(missing_docs)]
pub struct MentionColumns {
    pub row: String,
    pub person: String,
    pub mentioned_at: String,
    pub removed_at: String,
    /// None for a table of no tenant.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tenant: Option<String>,
}

/// The SQLite definition the compiler writes for the share fixture
/// `service`, from its golden.
#[cfg(all(test, any(feature = "postgres", feature = "sqlite")))]
pub(crate) fn golden_definition(service: &str) -> crate::orm::Definition {
    let path = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join(format!(
        "../../../internal/generator/rustgen/testdata/golden/{service}/src/orm.rs"
    ));
    let source = std::fs::read_to_string(&path).expect("the golden reads");
    let (_, json) = source
        .split_once("pub const SQLITE: &str = r#\"")
        .expect("the golden holds the definition");
    let (json, _) = json.split_once("\"#;").expect("the definition ends");
    crate::orm::Definition::parse(json).expect("the definition reads")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn pl_build_reads_a_descriptor() {
        let read: ShareDefinition = serde_json::from_str(
            r#"{"version":1,"links":{"type":"ShareLink","table":"share_link","columns":{"id":"id","targetType":"target_type","targetId":"target_id","level":"level","endsAt":"ends_at","revokedAt":"revoked_at","tokenHash":"token_hash","createdBy":"created_by","createdAt":"created_at"},"targets":["Page"]},"targets":{"Page":{"table":"page","key":"id","uuid":true,"audience":"audience","everyone":"audience_everyone","owner":"created_by","public":true,"levels":[{"level":"read","field":"audienceNamed","column":"audience_named","resolved":"effective_audience"}]}}}"#,
        )
        .expect("the descriptor reads");
        let page = &read.targets["Page"];
        assert!(page.public && !page.links && page.tenant.is_none());
        assert_eq!(page.levels[0].resolved, "effective_audience");
        assert_eq!(read.links.expect("links").columns.token_hash, "token_hash");
        assert!(read.invitations.is_none() && read.mentions.is_empty());
    }
}
