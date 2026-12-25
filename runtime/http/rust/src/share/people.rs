//! What a person is, who may be another than the caller (#1360): the reader
//! a notice is for, the holder of a calendar's feed, a person a document
//! mentions. A caller's own standing is its authenticator's to say; this one
//! is read from the tables that hold the people, as the system, and never
//! kept past the read it is for.

use std::future::Future;

use serde::{Deserialize, Serialize};
use serde_json::{json, Value};

use crate::auth::Principal;
use crate::orm::store::{Db, PgClient};
use crate::orm::{Definition, Error, FieldCell, FieldKeys, Values, ACCESS_TEAM_MEMBERS};
use crate::tenancy::TenantContext;
use crate::uuid62::parse_uuid;

/// The types that hold a database's people, by name.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct PeopleDefinition {
    /// The `User` table.
    #[serde(rename = "type")]
    pub type_name: String,
    /// Its field that marks a guest.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub guest: Option<String>,
    /// The table that says who is disabled or waits for approval.
    pub credential: String,
    /// The `@tenantMembers` table.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub members: Option<String>,
    /// Its field that marks a guest.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub member_guest: Option<String>,
}

/// What a person is in a tenant, or in a database with none.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct PersonStanding {
    /// Whether they may sign in and are a member: neither disabled nor
    /// waiting for approval, and with an active membership of the tenant
    /// where the database keeps memberships.
    pub active: bool,
    /// Whether they are a member: with an active membership of the tenant
    /// where the database keeps memberships, whatever they may sign in to.
    pub member: bool,
    /// Whether they are a guest, or nothing says that they are none.
    pub guest: bool,
}

/// The keys of a read that only asks whether a row is there, or one of its
/// flags: an `Encrypted<T>` value of it stays shut, and reads as null, so
/// asking who somebody is takes no key of the database's.
pub(super) struct Unopened;

impl FieldKeys for Unopened {
    fn seal(&self, _cell: FieldCell<'_>, _plaintext: &str) -> Result<String, String> {
        Err("a read that opens no field seals none".to_owned())
    }

    fn open(&self, _cell: FieldCell<'_>, _envelope: &str) -> Result<String, String> {
        Ok("null".to_owned())
    }

    fn open_value(
        &self,
        _cell: FieldCell<'_>,
        _expected_type_tag: &str,
        _envelope: &str,
    ) -> Result<String, String> {
        Ok("null".to_owned())
    }
}

/// What a person's standing is read through: a host's repositories, as the
/// system.
pub(crate) trait SystemRows {
    /// The database's definition.
    fn definition(&self) -> &Definition;
    /// The tenant the host is in.
    fn tenant(&self) -> Option<&TenantContext>;
    /// The first row of the table type `table` that `filter` finds, and
    /// none where the host is in no tenant and the table is one's.
    fn find_system(
        &self,
        table: &str,
        filter: &Values,
    ) -> impl Future<Output = Result<Option<Values>, Error>>;
}

/// The member that holds the field `field` of the table type `table`.
fn member<'d>(definition: &'d Definition, table: &str, field: &str) -> Result<&'d str, Error> {
    definition
        .table(table)?
        .columns
        .iter()
        .find(|column| column.field == field || column.name == field)
        .map(|column| column.name.as_str())
        .ok_or_else(|| Error::Definition(format!("the ORM's {table} has no field {field}")))
}

fn is_set(row: &Values, member: &str) -> bool {
    row.get(member).is_some_and(|value| !value.is_null())
}

/// Whether a flag says yes: true, or 1 as SQLite may hold it.
fn is_true(row: &Values, member: &str) -> bool {
    row.get(member)
        .is_some_and(|value| value == &Value::Bool(true) || value.as_i64() == Some(1))
}

/// Whether somebody of the database may be a guest: one of its tables says
/// so, or shares a row with everyone by an id where nothing says who is one.
pub(crate) fn may_have_guests(definition: &Definition) -> bool {
    match &definition.people {
        Some(people) => people.guest.is_some() || people.member_guest.is_some(),
        None => definition
            .tables
            .iter()
            .any(|table| table.audience.as_ref().is_some_and(|a| a.members)),
    }
}

/// What `person`, a user's id, is now. A database whose definition names no
/// people has no guests, unless one of its tables shares a row with everyone
/// by an id: there nothing says who is one, and each of them is taken for a
/// guest, who sees less.
pub(crate) async fn standing_of<H: SystemRows>(
    host: &H,
    person: &str,
) -> Result<PersonStanding, Error> {
    let definition = host.definition();
    let Some(people) = &definition.people else {
        return Ok(PersonStanding {
            active: true,
            member: true,
            guest: may_have_guests(definition),
        });
    };
    let nobody = PersonStanding {
        active: false,
        member: false,
        guest: true,
    };
    if parse_uuid(person).is_none() || super::is_members_principal(person) {
        return Ok(nobody);
    }
    let table = definition.table(&people.type_name)?;
    let by = |member: &str, value: &str| (member.to_owned(), json!({ "eq": value }));
    let Some(user) = host
        .find_system(
            &people.type_name,
            &Values::from_iter([by(&table.key, person)]),
        )
        .await?
    else {
        return Ok(nobody);
    };
    let mut standing = PersonStanding {
        active: true,
        member: true,
        guest: match &people.guest {
            Some(guest) => is_true(&user, member(definition, &people.type_name, guest)?),
            None => false,
        },
    };
    let credential = &people.credential;
    let of_user = member(definition, credential, "user")?;
    if let Some(held) = host
        .find_system(credential, &Values::from_iter([by(of_user, person)]))
        .await?
    {
        for ended in ["disabledAt", "pendingAt"] {
            if is_set(&held, member(definition, credential, ended)?) {
                standing.active = false;
            }
        }
    }
    let Some(members) = &people.members else {
        return Ok(standing);
    };
    // A membership says what somebody is in one tenant alone, so with no
    // tenant they are a member of none.
    let Some(tenant) = host.tenant() else {
        return Ok(nobody);
    };
    let filter = Values::from_iter([
        by(member(definition, members, "tenant")?, tenant.tenant_id()),
        by(member(definition, members, "user")?, person),
        (
            member(definition, members, "revokedAt")?.to_owned(),
            json!({ "isNull": true }),
        ),
    ]);
    let Some(membership) = host.find_system(members, &filter).await? else {
        return Ok(nobody);
    };
    if let Some(guest) = &people.member_guest {
        standing.guest |= is_true(&membership, member(definition, members, guest)?);
    }
    Ok(standing)
}

/// The teams `ids` are members of now, read on `client`: `tenant`'s, a
/// tenant's teams being read in a transaction (#923).
async fn teams_on<C: PgClient>(
    client: Db<'_, C>,
    definition: &Definition,
    tenant: Option<&TenantContext>,
    ids: &[uuid::Uuid],
) -> Result<Vec<String>, Error> {
    #[cfg(feature = "postgres")]
    if let Some(pg) = client.postgres_client() {
        return match tenant {
            Some(tenant) => {
                crate::access::teams::teams_of_tenant(pg, definition, tenant, ids).await
            }
            None => crate::access::teams_of(pg, definition, ids).await,
        };
    }
    #[cfg(feature = "sqlite")]
    if let Some(teams) = client.sqlite_read(|connection| {
        crate::access::teams::sqlite::teams_of_tenant(connection, definition, tenant, ids)
    }) {
        return teams;
    }
    let _ = (client, definition, tenant, ids);
    Ok(Vec::new())
}

/// Whose teams `principal`'s are, and in which tenant; none on a database
/// with no `@teamMembers`, or where they are a tenant's and there is none.
pub(super) fn team_question<'t>(
    definition: &Definition,
    tenant: Option<&'t TenantContext>,
    principal: &Principal,
) -> Option<(Option<&'t TenantContext>, Vec<uuid::Uuid>)> {
    crate::access::teams::teams_statement(definition).ok()?;
    let ids = crate::access::team_subjects(principal);
    let scoped = definition
        .access_table(ACCESS_TEAM_MEMBERS)
        .is_some_and(|table| table.tenant_scoped);
    let tenant = tenant.filter(|_| scoped);
    (!ids.is_empty() && (!scoped || tenant.is_some())).then_some((tenant, ids))
}

/// `principal` with the teams it is a member of now, on a database with
/// `@teamMembers` (#735, #1167): read on `client`, in its transaction when
/// it is one, as [`crate::access::TeamAuthenticator`] reads a caller's on
/// every call, so a row whose audience names a team is read by its members,
/// and no longer by one removed from it.
pub(crate) async fn with_teams_now<C: PgClient>(
    client: Db<'_, C>,
    definition: &Definition,
    tenant: Option<&TenantContext>,
    mut principal: Principal,
) -> Result<Principal, Error> {
    let Some((tenant, ids)) = team_question(definition, tenant, &principal) else {
        return Ok(principal);
    };
    let teams = teams_on(client, definition, tenant, &ids).await?;
    if !teams.is_empty() {
        principal.teams = Some(teams);
    }
    Ok(principal)
}

/// The caller `person` is by their standing, with no team yet; none for one
/// who may do nothing.
pub(super) fn reader_with(standing: PersonStanding, person: &str) -> Option<Principal> {
    standing.active.then(|| {
        let mut reader = Principal::new(person, Vec::<String>::new());
        reader.guest = standing.guest;
        reader
    })
}

/// The caller `person`, a user's id, would be now: a guest where they are
/// one, with their teams and no permission. None for somebody who is
/// disabled, waits for approval or is no member of the tenant.
pub(crate) async fn reader_of<C: PgClient>(
    client: Db<'_, C>,
    definition: &Definition,
    tenant: Option<&TenantContext>,
    person: &str,
) -> Result<Option<Principal>, Error> {
    let system = client
        .repositories(definition)?
        .system_in(tenant)
        .with_keys(&Unopened);
    let standing = standing_of(&system, person).await?;
    let Some(reader) = reader_with(standing, person) else {
        return Ok(None);
    };
    with_teams_now(client, definition, tenant, reader)
        .await
        .map(Some)
}

#[cfg(test)]
mod tests {
    use super::*;

    struct Rows {
        definition: Definition,
        tenant: Option<TenantContext>,
        rows: Vec<(&'static str, Value)>,
    }

    impl SystemRows for Rows {
        fn definition(&self) -> &Definition {
            &self.definition
        }

        fn tenant(&self) -> Option<&TenantContext> {
            self.tenant.as_ref()
        }

        async fn find_system(&self, table: &str, filter: &Values) -> Result<Option<Values>, Error> {
            let holds = |row: &Values| {
                filter.iter().all(|(member, asked)| {
                    let value = row.get(member).unwrap_or(&Value::Null);
                    match asked.get("eq") {
                        Some(eq) => value == eq,
                        None => value.is_null(),
                    }
                })
            };
            Ok(self
                .rows
                .iter()
                .filter(|(of, _)| *of == table)
                .filter_map(|(_, row)| row.as_object())
                .find(|row| holds(row))
                .cloned())
        }
    }

    const ANN: &str = "11111111-1111-4111-8111-111111111111";
    const TENANT: &str = "99999999-9999-4999-8999-999999999999";

    async fn standing(rows: &Rows, person: &str) -> PersonStanding {
        standing_of(rows, person).await.expect("the standing reads")
    }

    async fn asked(rows: Vec<(&'static str, Value)>) -> PersonStanding {
        let rows = Rows {
            definition: crate::share::golden_definition("fixture-share-db"),
            tenant: Some(TenantContext::for_test(TENANT, None)),
            rows,
        };
        standing(&rows, ANN).await
    }

    fn membership(guest: bool, revoked: Option<&str>) -> (&'static str, Value) {
        (
            "Member",
            json!({"tenantId": TENANT, "userId": ANN, "guest": guest, "revokedAt": revoked}),
        )
    }

    const NOBODY: PersonStanding = PersonStanding {
        active: false,
        member: false,
        guest: true,
    };

    // A person is what their membership of the tenant says: a member, a
    // guest, or nobody of it when there is none or it ended.
    #[tokio::test]
    async fn a_person_is_what_their_membership_says() {
        let person = ("Person", json!({ "id": ANN }));
        assert_eq!(
            asked(vec![person.clone(), membership(false, None)]).await,
            PersonStanding {
                active: true,
                member: true,
                guest: false
            }
        );
        assert_eq!(
            asked(vec![person.clone(), membership(true, None)]).await,
            PersonStanding {
                active: true,
                member: true,
                guest: true
            }
        );
        assert_eq!(asked(vec![person.clone()]).await, NOBODY);
        assert_eq!(
            asked(vec![
                person.clone(),
                membership(false, Some("2026-12-01T00:00:00Z"))
            ])
            .await,
            NOBODY
        );
        assert_eq!(asked(vec![membership(false, None)]).await, NOBODY);
        let disabled = (
            "UserCredential",
            json!({"userId": ANN, "disabledAt": "2026-12-01T00:00:00Z"}),
        );
        assert!(
            !asked(vec![person, membership(false, None), disabled])
                .await
                .active
        );
    }

    #[tokio::test]
    async fn a_person_of_no_tenant_is_a_member_of_none() {
        let rows = Rows {
            definition: crate::share::golden_definition("fixture-share-db"),
            tenant: None,
            rows: vec![("Person", json!({ "id": ANN })), membership(false, None)],
        };
        assert_eq!(standing(&rows, ANN).await, NOBODY);
        assert_eq!(
            standing(&rows, crate::share::MEMBERS_PRINCIPAL).await,
            NOBODY
        );
    }

    // With no tenants the user's own field says it.
    #[tokio::test]
    async fn a_user_says_who_is_a_guest_where_there_are_no_tenants() {
        for guest in [false, true] {
            let rows = Rows {
                definition: crate::share::golden_definition("fixture-share-plain-db"),
                tenant: None,
                rows: vec![("Person", json!({ "id": ANN, "guest": guest }))],
            };
            assert_eq!(
                standing(&rows, ANN).await,
                PersonStanding {
                    active: true,
                    member: true,
                    guest
                }
            );
        }
    }

    // Where a definition names no people, only a database that shares rows
    // with everyone by an id has somebody to keep them from.
    #[tokio::test]
    async fn a_person_nothing_tells_of_is_a_guest_only_where_there_may_be_one() {
        let mut definition = crate::share::golden_definition("fixture-share-db");
        definition.people = None;
        let mut rows = Rows {
            definition,
            tenant: None,
            rows: Vec::new(),
        };
        assert!(standing(&rows, ANN).await.guest);
        for table in &mut rows.definition.tables {
            if let Some(audience) = &mut table.audience {
                audience.members = false;
            }
        }
        assert!(!standing(&rows, ANN).await.guest);
    }
}
