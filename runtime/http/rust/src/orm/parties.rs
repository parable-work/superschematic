//! Parties (D157, D193): the principal a `@party` row is, and whether a
//! party's channel identity still stands. The TypeScript runtime's
//! `parties.ts`.
//!
//! A party is a row of a `@party` table, a principal of kind party (D156)
//! that acts only through the grants it holds: the rows of the
//! `@accessGrants` table whose holder is its key. [`party_principal`]
//! resolves it the way the grant authenticator resolves a grant's token,
//! with every active grant's reach (or one grant's), and the permissions of
//! those grants' roles.
//!
//! An identity whose party's grants have all ended since it was verified
//! has lapsed ([`identity_lapsed`]): a phone number is reassigned, an
//! address changes hands, and a message from it is no longer the party's
//! until it is verified again. It is decided from the rows, with no stamp
//! to keep: the party holds no active grant, and some grant of it did not
//! end, by its date or its revocation, before the identity was verified. A
//! grant that ended by its target's state counts as ended after, since the
//! row does not say when.

use std::collections::{BTreeMap, BTreeSet};
use std::time::SystemTime;

use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

use super::store::{Db, PgClient, StoreRepositories};
use super::{Definition, Error, FindOptions, Table, Values, ACCESS_GRANTS, ACCESS_ROLES};
use crate::access::{reaches_of, ActiveGrantsFilter};
use crate::auth::{GrantReach, Principal, PrincipalKind};
use crate::civil::parse_rfc3339;
use crate::uuid62::parse_uuid;

/// A party: its table, by its type's name, and its row's key.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub struct PartyRef {
    pub table: String,
    pub key: String,
}

impl PartyRef {
    /// The party whose row of `table` has the key `key`.
    pub fn new(table: impl Into<String>, key: impl Into<String>) -> Self {
        Self {
            table: table.into(),
            key: key.into(),
        }
    }
}

/// The `@party` tables of `definition`, by their types' names.
pub fn party_tables_of(definition: &Definition) -> Vec<&str> {
    definition
        .tables
        .iter()
        .filter(|table| table.party.is_some())
        .map(|table| table.name.as_str())
        .collect()
}

/// Whether `a` and `b` are the same id, whatever form each UUID came in:
/// hyphenated or base62.
pub fn same_uuid(a: &str, b: &str) -> bool {
    match parse_uuid(a) {
        Some(x) => parse_uuid(b) == Some(x),
        None => a == b,
    }
}

fn text(row: &Values, member: &str) -> String {
    match row.get(member) {
        Some(Value::String(text)) => text.clone(),
        Some(Value::Null) | None => String::new(),
        Some(other) => other.to_string(),
    }
}

fn string_items(value: Option<&Value>) -> Option<impl Iterator<Item = &str>> {
    Some(value?.as_array()?.iter().filter_map(Value::as_str))
}

/// The generated `UserRoleGrant.role` relation names the UserRole table
/// even on databases without per-record access. Older definitions may
/// only mark it as `ACCESS_ROLES`. Where both say, they must agree.
pub(crate) fn user_roles_table(definition: &Definition) -> Option<&Table> {
    let grants = definition.table("UserRoleGrant").ok()?;
    let access = definition.access_table(ACCESS_ROLES);
    let mut roles = grants.relations.iter().filter(|r| r.field == "role");
    if grants.many.iter().any(|r| r.name == "role") {
        return None;
    }
    let Some(relation) = roles.next() else {
        return access;
    };
    if roles.next().is_some() || access.is_some_and(|t| t.name != relation.target) {
        return None;
    }
    definition.table(&relation.target).ok()
}

/// One role read for the distinct keys in a set of grants. Both sides of
/// a UUID relation come from the same repositories in their wire form.
/// Iterating grants in their original order preserves permission order.
async fn roles_by<C: PgClient>(
    system: &StoreRepositories<'_, C>,
    roles: &Table,
    key: &str,
    grants: &[Values],
    member: &str,
) -> Result<BTreeMap<String, Values>, Error> {
    let keys: BTreeSet<_> = grants
        .iter()
        .filter_map(|grant| grant.get(member)?.as_str())
        .filter(|key| !key.is_empty())
        .collect();
    if keys.is_empty() {
        return Ok(BTreeMap::new());
    }
    let filter = Values::from_iter([(key.to_owned(), json!({ "in": keys }))]);
    let options = FindOptions {
        limit: u32::try_from(keys.len()).ok(),
        skip_count: true,
        ..FindOptions::default()
    };
    let found = system
        .table(&roles.name)?
        .find_many(Some(&filter), &options)
        .await?;
    Ok(found
        .rows
        .into_iter()
        .filter_map(|row| Some((row.get(key)?.as_str()?.to_owned(), row)))
        .collect())
}

fn permissions<'a>(roles: impl Iterator<Item = &'a Values>) -> Vec<String> {
    let mut seen = BTreeSet::new();
    roles
        .flat_map(|role| string_items(role.get("permissions")).into_iter().flatten())
        .filter(|permission| seen.insert(*permission))
        .map(str::to_owned)
        .collect()
}

/// A user's permissions through their role grants, for both agent runs
/// and notifications. With no tenant a tenant's rows confer nothing.
pub(crate) async fn user_permissions<C: PgClient>(
    system: &StoreRepositories<'_, C>,
    user: &str,
) -> Result<Vec<String>, Error> {
    let Some(roles) = user_roles_table(system.definition()) else {
        return Ok(Vec::new());
    };
    let filter = Values::from_iter([("userId".to_owned(), json!({ "eq": user }))]);
    let options = FindOptions {
        limit: Some(1000),
        skip_count: true,
        ..FindOptions::default()
    };
    let grants = match system
        .table("UserRoleGrant")?
        .find_many(Some(&filter), &options)
        .await
    {
        Err(Error::NoTenant(_)) => return Ok(Vec::new()),
        found => found?.rows,
    };
    let by_id = match roles_by(system, roles, "id", &grants, "roleId").await {
        Err(Error::NoTenant(_)) => return Ok(Vec::new()),
        found => found?,
    };
    Ok(permissions(grants.iter().filter_map(|grant| {
        by_id.get(grant.get("roleId")?.as_str()?)
    })))
}

/// What a party or an agent holds through active per-record grants.
/// Access grants reference the role by name.
pub(crate) struct GrantAccess {
    pub(crate) permissions: Vec<String>,
    pub(crate) grants: Vec<GrantReach>,
}

pub(crate) async fn grant_access<C: PgClient>(
    system: &StoreRepositories<'_, C>,
    holder: &str,
    grant: Option<&str>,
    now: SystemTime,
) -> Result<GrantAccess, Error> {
    let mut active = system
        .active_grants(&ActiveGrantsFilter {
            holder: Some(holder.to_owned()),
            now: Some(now),
            ..ActiveGrantsFilter::default()
        })
        .await?;
    if let Some(grant) = grant {
        active.retain(|row| same_uuid(&text(row, "id"), grant));
    }
    let by_name = match system.definition().access_table(ACCESS_ROLES) {
        Some(roles) => roles_by(system, roles, "name", &active, "role").await?,
        None => BTreeMap::new(),
    };
    let role = |row: &Values| by_name.get(row.get("role")?.as_str()?);
    let permissions = permissions(active.iter().filter_map(role));
    let grants = active
        .iter()
        .map(|row| GrantReach {
            id: text(row, "id"),
            target_type: text(row, "targetType"),
            target_id: text(row, "targetId"),
            reaches: reaches_of(
                string_items(role(row).and_then(|r| r.get("reaches")))
                    .into_iter()
                    .flatten(),
            ),
        })
        .collect();
    Ok(GrantAccess {
        permissions,
        grants,
    })
}

/// The principal `party` is (D157): kind party, its subject the row's key,
/// the reach of each of its active grants at `now` (or of the one grant
/// `grant` names, when it is active), and the permissions of those grants'
/// roles, each once in the order the grants give them. A party with no
/// active grant is a principal that reaches nothing.
pub async fn party_principal<C: PgClient>(
    client: Db<'_, C>,
    definition: &Definition,
    party: &PartyRef,
    grant: Option<&str>,
    now: SystemTime,
) -> Result<Principal, Error> {
    let system = client.repositories(definition)?.as_system();
    party_principal_as(&system, party, grant, now).await
}

/// [`party_principal`] read through `system`, the system's repositories, in
/// the tenant they are kept to (#923).
pub(crate) async fn party_principal_as<C: PgClient>(
    system: &StoreRepositories<'_, C>,
    party: &PartyRef,
    grant: Option<&str>,
    now: SystemTime,
) -> Result<Principal, Error> {
    let access = grant_access(system, &party.key, grant, now).await?;
    Ok(Principal::new(party.key.clone(), access.permissions)
        .of_kind(PrincipalKind::Party)
        .with_grants(access.grants))
}

fn time(row: &Values, member: &str) -> Option<SystemTime> {
    row.get(member)
        .and_then(Value::as_str)
        .and_then(parse_rfc3339)
}

/// Whether `identity`, a row of the channel identities, has lapsed at `now`
/// (D157): it is a party's, the party holds no active grant, and some grant
/// of the party did not end before the identity was verified (its
/// `verifiedAt`, else its `createdAt`). A user's identity never lapses, and
/// neither does a party's that has held no grant since it was verified.
pub async fn identity_lapsed<C: PgClient>(
    client: Db<'_, C>,
    definition: &Definition,
    identity: &Values,
    now: SystemTime,
) -> Result<bool, Error> {
    let system = client.repositories(definition)?.as_system();
    identity_lapsed_as(&system, identity, now).await
}

/// [`identity_lapsed`] read through `system`, the system's repositories, in
/// the tenant they are kept to (#923).
pub(crate) async fn identity_lapsed_as<C: PgClient>(
    system: &StoreRepositories<'_, C>,
    identity: &Values,
    now: SystemTime,
) -> Result<bool, Error> {
    if identity.get("principalKind").and_then(Value::as_str) != Some("party") {
        return Ok(false);
    }
    let Some(grants) = system.definition().access_table(ACCESS_GRANTS) else {
        return Ok(false);
    };
    let mut filter = Values::new();
    filter.insert(
        "holder".to_owned(),
        json!({ "eq": identity.get("principal").cloned().unwrap_or(Value::Null) }),
    );
    let rows = system
        .table(&grants.name)?
        .find_many(
            Some(&filter),
            &FindOptions {
                limit: Some(1000),
                skip_count: true,
                ..FindOptions::default()
            },
        )
        .await?
        .rows;
    if rows.is_empty() {
        return Ok(false);
    }
    let verified = time(identity, "verifiedAt")
        .or_else(|| time(identity, "createdAt"))
        .unwrap_or(SystemTime::UNIX_EPOCH);
    let mut ended_since = false;
    for grant in &rows {
        if system.grant_ended(grant, now).await?.is_none() {
            // An active grant: the identity stands.
            return Ok(false);
        }
        // A grant not started yet is no active one, and it lapses nothing.
        if time(grant, "startsAt").is_some_and(|starts| starts > now) {
            continue;
        }
        let end = [time(grant, "endsAt"), time(grant, "revokedAt")]
            .into_iter()
            .flatten()
            .filter(|at| *at <= now)
            .min();
        // A grant that ended by its target's state has no end the row
        // records: it counts as ended after the identity was verified.
        if end.is_none_or(|end| end > verified) {
            ended_since = true;
        }
    }
    Ok(ended_since)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn same_uuid_reads_either_form() {
        let hyphenated = "6a1f4d6e-58a2-4c47-9d11-2f8b1c3d4e5f";
        let base62 = crate::uuid62::uuid_to_base62(parse_uuid(hyphenated).unwrap());
        assert!(same_uuid(hyphenated, &base62));
        assert!(same_uuid(&base62, hyphenated));
        assert!(!same_uuid(
            hyphenated,
            "6a1f4d6e-58a2-4c47-9d11-2f8b1c3d4e50"
        ));
        assert!(same_uuid("not-a-uuid", "not-a-uuid"));
        assert!(!same_uuid("not-a-uuid", "other"));
    }
}
