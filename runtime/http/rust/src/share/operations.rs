//! The operations of an API's `@shareLinkOperations` and
//! `@invitationOperations` sets, and `mentions` of its
//! `@rowFeatureOperations` (#1360, #1348): what a generated router's
//! handlers run, with no method of an implementation, over either dialect.
//!
//! Whoever may change whom a row is shared with runs them all but `accept`,
//! `opened`, `mentions` and `access`. A row the caller does not see is the 404
//! of one that is not there, one it sees and may not share is 403, and only
//! then is what was asked looked at, so an answer says no more than a read of
//! the row.
//!
//! An operation that writes runs in one transaction, which holds the row
//! from its first statement: a refused write of the row's list leaves no
//! link, and two calls on one row run one after the other.

use std::time::SystemTime;

use serde::Serialize;
use serde_json::{json, Value};

use super::links::{find_open_link_on, link_ended, new_token, sign_in_required, OpenLink};
use super::mentions::{mentioned, person_reads};
use super::ShareTarget;
use crate::access::grant_token_hash;
use crate::auth::{Principal, PrincipalKind};
use crate::civil::parse_rfc3339;
use crate::error::ApiError;
use crate::orm::store::{
    in_tenant, Db, PgClient, PoolTransaction, SqlValue, Store, StoreRepositories, StoreTx,
};
use crate::orm::{
    rfc3339_millis, routes::member_refusal, AccessCaller, AudienceNeed, Caller, Column, Definition,
    Error, FindOptions, OrderBy, Table, Values, WriteOptions,
};
use crate::tenancy::TenantContext;
use crate::uuid62::parse_uuid;

/// The most links or invitations of one row a list answers.
const LISTED: u32 = 1000;

/// An operation on a row's share links or its invitations.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum ShareOp {
    /// Makes a link to the row, and answers its token.
    CreateLink,
    /// The row's links.
    ListLinks,
    /// Ends one of the row's links.
    RevokeLink,
    /// Takes the caller into the list of the row an `edit` link opens.
    AcceptLink,
    /// What the link a request carries opens (#1401).
    OpenedLink,
    /// Invites an address to the row.
    Invite,
    /// The row's invitations.
    ListInvitations,
    /// Ends one of the row's open invitations.
    RevokeInvitation,
}

/// A share operation as a generated router carries it: the table, by its
/// type's name, and the operation.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct ShareOperation {
    /// The table.
    pub table: &'static str,
    /// The operation.
    pub operation: ShareOp,
}

impl ShareOperation {
    /// The operation `operation` of `table`'s rows.
    pub const fn new(table: &'static str, operation: ShareOp) -> Self {
        Self { table, operation }
    }
}

/// What a share route decoded: the row's key and the link or the invitation
/// its path names, each in its wire form, and its body.
#[derive(Clone, Default, PartialEq)]
pub struct ShareRequest {
    key: Option<String>,
    named: Option<String>,
    link: Option<String>,
    body: Value,
}

// The body of an accept and the link of a request are a link's token, which
// no log holds.
impl std::fmt::Debug for ShareRequest {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("ShareRequest")
            .field("key", &self.key)
            .field("named", &self.named)
            .finish_non_exhaustive()
    }
}

fn wire(value: &impl Serialize) -> Result<Value, ApiError> {
    serde_json::to_value(value)
        .map_err(|err| ApiError::internal(format!("share operation: an argument: {err}")))
}

fn text_of(value: &impl Serialize) -> Result<String, ApiError> {
    Ok(match wire(value)? {
        Value::String(text) => text,
        other => other.to_string(),
    })
}

impl ShareRequest {
    /// The request with the row's key, as the API's types hold it.
    pub fn with_key(mut self, key: &impl Serialize) -> Result<Self, ApiError> {
        self.key = Some(text_of(key)?);
        Ok(self)
    }

    /// The request naming one link or one invitation of the row.
    pub fn with_named(mut self, id: &impl Serialize) -> Result<Self, ApiError> {
        self.named = Some(text_of(id)?);
        Ok(self)
    }

    /// The request with the token its `Share-Link` header holds, if any.
    #[must_use]
    pub fn with_link(mut self, token: Option<&str>) -> Self {
        self.link = token.map(|token| token.trim().to_owned());
        self
    }

    /// The request with its body, the operation's input.
    pub fn with_body(mut self, input: &impl Serialize) -> Result<Self, ApiError> {
        self.body = wire(input)?;
        Ok(self)
    }

    /// The text of the body's member `member`, and none for one that is
    /// absent or null.
    fn text(&self, member: &str) -> Option<&str> {
        self.body.get(member).and_then(Value::as_str)
    }
}

/// The share operations of a database (#1360), which a generated router
/// holds.
#[derive(Clone, Debug)]
pub struct Sharing {
    store: Store,
}

impl Sharing {
    /// The operations over the database `tables` reaches.
    pub fn new(tables: impl Into<Store>) -> Self {
        Self {
            store: tables.into(),
        }
    }

    /// Runs `operation` for `principal` in the request's `tenant`, and
    /// answers what it answers as the API's type of it.
    pub async fn serve<T: serde::de::DeserializeOwned>(
        &self,
        operation: ShareOperation,
        principal: Option<Principal>,
        tenant: Option<TenantContext>,
        request: ShareRequest,
    ) -> Result<T, ApiError> {
        let answered = self
            .answer(operation, principal.as_ref(), tenant.as_ref(), &request)
            .await?;
        serde_json::from_value(answered).map_err(|err| {
            ApiError::internal(format!(
                "share operation: a value of the API's types: {err}"
            ))
        })
    }

    async fn answer(
        &self,
        operation: ShareOperation,
        principal: Option<&Principal>,
        tenant: Option<&TenantContext>,
        request: &ShareRequest,
    ) -> Result<Value, ApiError> {
        let store = &self.store;
        if operation.operation == ShareOp::OpenedLink {
            return opened(store, operation, principal, tenant, request.link.as_deref()).await;
        }
        // Asked before the token is looked at, and before a subject that is
        // no user's id is refused as nobody's: a list names people, and whom
        // an agent's run acts for did not choose it (#1360).
        let person = |caller: &Principal| caller.kind == PrincipalKind::User || caller.is_link();
        if operation.operation == ShareOp::AcceptLink && !principal.is_none_or(person) {
            return Err(ApiError::forbidden("Only a person accepts a share link"));
        }
        let caller = SignedIn::of(principal)?;
        let of = OfTable::new(store.definition()?, operation)?;
        let tenant = store.tenant_to_set(tenant)?;
        if let Some(kind) = of.lists() {
            let key = key_of(request)?;
            return Ok(in_tenant!(store, tenant, |db, tenant| {
                list(db, store, &of, caller, tenant, &key, kind).await?
            }));
        }
        let mut client = store.client().await?;
        let tx = match tenant {
            Some(tenant) => client.transaction_in_tenant(tenant).await?,
            None => client.transaction().await?,
        };
        let answered = Work {
            tx: &tx,
            store,
            of: &of,
            caller,
            tenant,
        }
        .run(request)
        .await?;
        tx.commit().await?;
        Ok(answered)
    }
}

/// The caller of a share operation: somebody signed in, whom a row can
/// name.
#[derive(Clone, Copy)]
struct SignedIn<'a> {
    principal: &'a Principal,
    id: uuid::Uuid,
}

impl<'a> SignedIn<'a> {
    /// The caller, and 401 for nobody, for a share link alone and for one
    /// whose subject no row can hold.
    fn of(principal: Option<&'a Principal>) -> Result<Self, ApiError> {
        principal
            .filter(|principal| !principal.is_link())
            .and_then(|principal| {
                let id = parse_uuid(&principal.subject)?;
                (!super::is_members_principal(&principal.subject)).then_some(Self { principal, id })
            })
            .ok_or_else(|| ApiError::unauthorized("Authentication required"))
    }

    fn subject(self) -> String {
        self.id.hyphenated().to_string()
    }
}

/// Which of a row's two lists an operation answers.
#[derive(Clone, Copy, PartialEq, Eq)]
enum Kept {
    Links,
    Invitations,
}

/// The table an operation is of: its definition, and the one of the links
/// or the invitations.
struct OfTable<'d> {
    definition: &'d Definition,
    operation: ShareOperation,
    target: &'d ShareTarget,
    table: &'d Table,
    kept: Kept,
    kept_type: &'d str,
}

impl<'d> OfTable<'d> {
    fn new(definition: &'d Definition, operation: ShareOperation) -> Result<Self, Error> {
        let kept = match operation.operation {
            ShareOp::CreateLink
            | ShareOp::ListLinks
            | ShareOp::RevokeLink
            | ShareOp::AcceptLink
            | ShareOp::OpenedLink => Kept::Links,
            ShareOp::Invite | ShareOp::ListInvitations | ShareOp::RevokeInvitation => {
                Kept::Invitations
            }
        };
        let missing = || {
            Error::Definition(format!(
                "the ORM says nothing of {}'s {:?} (#1360): generate the database's types again",
                operation.table, operation.operation
            ))
        };
        let share = definition.share.as_ref().ok_or_else(missing)?;
        let (kept_type, targets) = match kept {
            Kept::Links => {
                let links = share.links.as_ref().ok_or_else(missing)?;
                (&links.type_name, &links.targets)
            }
            Kept::Invitations => {
                let invitations = share.invitations.as_ref().ok_or_else(missing)?;
                (&invitations.type_name, &invitations.targets)
            }
        };
        if !targets.iter().any(|target| target == operation.table) {
            return Err(missing());
        }
        Ok(Self {
            definition,
            operation,
            target: share.targets.get(operation.table).ok_or_else(missing)?,
            table: definition.table(operation.table)?,
            kept,
            kept_type,
        })
    }

    fn lists(&self) -> Option<Kept> {
        matches!(
            self.operation.operation,
            ShareOp::ListLinks | ShareOp::ListInvitations
        )
        .then_some(self.kept)
    }

    /// The member of the row that `column` holds.
    fn member(&self, column: &str) -> Result<&'d str, Error> {
        self.table
            .columns
            .iter()
            .find(|held| held.unquoted() == column)
            .map(|held: &Column| held.name.as_str())
            .ok_or_else(|| {
                Error::Definition(format!(
                    "the ORM's {} has no column {column}",
                    self.table.name
                ))
            })
    }

    /// The field of the row's own list at `level`, and none for a level the
    /// table does not have.
    fn list_of(&self, level: &str) -> Option<&'d str> {
        self.target
            .levels
            .iter()
            .find(|held| held.level == level)
            .map(|held| held.field.as_str())
    }

    fn not_found(&self, key: &str) -> Error {
        Error::NotFound(format!("{} {key} not found", self.table.name))
    }
}

fn key_of(request: &ShareRequest) -> Result<Value, ApiError> {
    request.key.clone().map(Value::String).ok_or_else(|| {
        ApiError::internal("share operation: the route passed no key of its row".to_owned())
    })
}

/// The repositories as `caller`: it acts, and keeps to what it sees.
fn as_caller<'c, C: PgClient>(
    db: Db<'c, C>,
    store: &'c Store,
    definition: &'c Definition,
    caller: SignedIn<'_>,
    tenant: Option<&TenantContext>,
) -> Result<StoreRepositories<'c, C>, Error> {
    Ok(
        as_principal(db, store, definition, Some(caller.principal), tenant)?
            .acting(Some(caller.subject())),
    )
}

/// The repositories keeping to what `principal` sees, whoever it is: a share
/// link alone and nobody too.
fn as_principal<'c, C: PgClient>(
    db: Db<'c, C>,
    store: &'c Store,
    definition: &'c Definition,
    principal: Option<&Principal>,
    tenant: Option<&TenantContext>,
) -> Result<StoreRepositories<'c, C>, Error> {
    let mut repositories = db
        .repositories(definition)?
        .with_caller(Caller::of(principal))
        .with_access(AccessCaller::of(principal));
    if let Some(tenant) = tenant {
        repositories = repositories.with_tenant(tenant.clone());
    }
    if let Some(keys) = store.keys() {
        repositories = repositories.with_keys(keys.as_ref());
    }
    Ok(repositories)
}

fn eq(value: impl Into<Value>) -> Value {
    json!({ "eq": value.into() })
}

/// The members of a link that an answer holds: never its token's hash.
const LINK_VIEW: [&str; 8] = [
    "id",
    "targetType",
    "targetId",
    "level",
    "endsAt",
    "revokedAt",
    "createdBy",
    "createdAt",
];

/// The members of an invitation that an answer holds.
const INVITATION_VIEW: [&str; 11] = [
    "id",
    "email",
    "targetType",
    "targetId",
    "level",
    "invitedBy",
    "createdAt",
    "endsAt",
    "acceptedAt",
    "acceptedBy",
    "revokedAt",
];

fn view(kept: Kept, row: &Values) -> Value {
    let members: &[&str] = match kept {
        Kept::Links => &LINK_VIEW,
        Kept::Invitations => &INVITATION_VIEW,
    };
    members
        .iter()
        .filter_map(|member| Some(((*member).to_owned(), row.get(*member)?.clone())))
        .collect()
}

/// The filter of the links or the invitations of the row `key`.
fn of_row(of: &OfTable<'_>, key: &Value) -> Values {
    Values::from_iter([
        ("targetType".to_owned(), eq(of.table.name.as_str())),
        ("targetId".to_owned(), eq(key.clone())),
    ])
}

async fn list<C: PgClient>(
    db: Db<'_, C>,
    store: &Store,
    of: &OfTable<'_>,
    caller: SignedIn<'_>,
    tenant: Option<&TenantContext>,
    key: &Value,
    kept: Kept,
) -> Result<Value, Error> {
    as_caller(db, store, of.definition, caller, tenant)?
        .table(&of.table.name)?
        .require_share(key, true)
        .await?;
    let found = db
        .repositories(of.definition)?
        .system_in(tenant)
        .table(of.kept_type)?
        .find_many(
            Some(&of_row(of, key)),
            &FindOptions {
                order_by: vec![OrderBy::desc("createdAt"), OrderBy::desc("id")],
                limit: Some(LISTED),
                skip_count: true,
                ..FindOptions::default()
            },
        )
        .await?;
    Ok(found.rows.iter().map(|row| view(kept, row)).collect())
}

/// A share operation that writes, in its transaction.
struct Work<'w, 't> {
    tx: &'w StoreTx<'t>,
    store: &'w Store,
    of: &'w OfTable<'w>,
    caller: SignedIn<'w>,
    tenant: Option<&'w TenantContext>,
}

impl<'w, 't> Work<'w, 't> {
    async fn run(&self, request: &ShareRequest) -> Result<Value, ApiError> {
        if self.of.operation.operation == ShareOp::AcceptLink {
            return self.accept(request).await;
        }
        let key = key_of(request)?;
        match self.of.operation.operation {
            ShareOp::CreateLink => {
                let audience = self.shared_row(&key).await?;
                self.create(&key, &audience, request).await
            }
            ShareOp::Invite => {
                let audience = self.shared_row(&key).await?;
                self.invite(&key, &audience, request).await
            }
            // What a row in the trash was given opens nothing while it is
            // there, and would again once it is restored: it is taken back
            // from either.
            ShareOp::RevokeLink => {
                let live = self.held_row(&key, true).await?.is_some();
                self.revoke_link(&key, live, request).await
            }
            ShareOp::RevokeInvitation => {
                self.held_row(&key, true).await?;
                self.revoke_invitation(&key, request).await
            }
            ShareOp::AcceptLink
            | ShareOp::OpenedLink
            | ShareOp::ListLinks
            | ShareOp::ListInvitations => Err(ApiError::internal(
                "share operation: a read runs in no transaction of its own",
            )),
        }
    }

    /// The repositories as the caller, whose writes run the row's behaviors.
    fn as_caller(&self) -> Result<StoreRepositories<'w, PoolTransaction<'t>>, Error> {
        Ok(as_caller(
            self.tx.db(),
            self.store,
            self.of.definition,
            self.caller,
            self.tenant,
        )?
        .with_rules_of(self.store))
    }

    /// The repositories as the system in the request's tenant, whose rows
    /// say the caller wrote them.
    fn as_system(&self) -> Result<StoreRepositories<'w, PoolTransaction<'t>>, Error> {
        let repositories = self
            .tx
            .db()
            .repositories(self.of.definition)?
            .system_in(self.tenant)
            .acting(Some(self.caller.subject()));
        Ok(repositories)
    }

    /// Holds the live row whose key is `key` until the transaction ends, and
    /// answers its own audience; none for a row that is not there.
    async fn hold(&self, key: &str) -> Result<Option<String>, Error> {
        let target = self.of.target;
        let (sql, values) = held_row_sql(
            self.store.is_sqlite(),
            target,
            key,
            self.tenant.map(TenantContext::tenant_id),
            true,
        );
        if target.uuid && parse_uuid(key).is_none() {
            return Ok(None);
        }
        Ok(self.tx.db().texts(&sql, &values).await?.into_iter().next())
    }

    /// The live row the operation is on, held, for a caller who may share it:
    /// its own audience.
    async fn shared_row(&self, key: &Value) -> Result<String, Error> {
        self.held_row(key, false)
            .await?
            .ok_or_else(|| self.of.not_found(key.as_str().unwrap_or_default()))
    }

    /// [`Self::shared_row`], and with `include_deleted` of a row in the trash
    /// too, which has no audience to answer.
    async fn held_row(&self, key: &Value, include_deleted: bool) -> Result<Option<String>, Error> {
        let held = self.hold(key.as_str().unwrap_or_default()).await?;
        // Asked after the row is held, so nobody took the right away since.
        self.as_caller()?
            .table(&self.of.table.name)?
            .require_share(key, include_deleted)
            .await?;
        Ok(held)
    }

    /// The level a body asks for, one the table has.
    fn level<'r>(&self, request: &'r ShareRequest) -> Result<&'r str, ApiError> {
        request
            .text("level")
            .filter(|level| self.of.list_of(level).is_some())
            .ok_or_else(|| {
                let levels: Vec<&str> = self
                    .of
                    .target
                    .levels
                    .iter()
                    .map(|held| held.level.as_str())
                    .collect();
                member_refusal(
                    "level",
                    "enum",
                    &format!(
                        "is none of {}'s levels: {}",
                        self.of.table.name,
                        levels.join(", ")
                    ),
                )
            })
    }

    /// Writes the row's list: `change` of the list `field`.
    async fn write_list(
        &self,
        repositories: StoreRepositories<'w, PoolTransaction<'t>>,
        key: &Value,
        field: &str,
        change: Value,
    ) -> Result<(), Error> {
        repositories
            .table(&self.of.table.name)?
            .update_one(
                key,
                &Values::from_iter([(field.to_owned(), change)]),
                &WriteOptions::default(),
            )
            .await?;
        Ok(())
    }

    /// Opens the row to whom the caller shares it with by `given`, the id of
    /// a new link or of the invitation, which goes in the list `added` where
    /// it goes in one. A private row becomes `named` with every list emptied
    /// in the same update (#1360), and what was given of it before is
    /// revoked: none of it had an effect, and nobody is let back in because
    /// the row is shared with somebody else.
    async fn open_to(
        &self,
        key: &Value,
        audience: &str,
        given: &Value,
        added: Option<&str>,
    ) -> Result<(), Error> {
        if audience != "private" {
            return match added {
                Some(field) => {
                    self.write_list(self.as_caller()?, key, field, json!({ "add": [given] }))
                        .await
                }
                None => Ok(()),
            };
        }
        let mut update = Values::from_iter([(
            self.of.member(&self.of.target.audience)?.to_owned(),
            json!("named"),
        )]);
        for level in &self.of.target.levels {
            update.insert(level.field.clone(), json!([]));
        }
        if let Some(field) = added {
            update.insert(field.to_owned(), json!([given]));
        }
        self.as_caller()?
            .table(&self.of.table.name)?
            .update_one(key, &update, &WriteOptions::default())
            .await?;
        self.revoke_all_but(key, given).await
    }

    /// Revokes the row's links and its open invitations, but `given`.
    async fn revoke_all_but(&self, key: &Value, given: &Value) -> Result<(), Error> {
        let Some(share) = &self.of.definition.share else {
            return Ok(());
        };
        let links = share.links.as_ref().map(|links| (&links.type_name, false));
        let invitations = share
            .invitations
            .as_ref()
            .map(|invitations| (&invitations.type_name, true));
        let revoked = Values::from_iter([(
            "revokedAt".to_owned(),
            json!(rfc3339_millis(SystemTime::now())),
        )]);
        for (kept, accepts) in links.into_iter().chain(invitations) {
            let mut open = of_row(self.of, key);
            open.insert("id".to_owned(), json!({ "ne": given }));
            open.insert("revokedAt".to_owned(), json!({ "isNull": true }));
            if accepts {
                open.insert("acceptedAt".to_owned(), json!({ "isNull": true }));
            }
            self.as_system()?
                .table(kept)?
                .update_many(Some(&open), &revoked)
                .await?;
        }
        Ok(())
    }

    async fn create(
        &self,
        key: &Value,
        audience: &str,
        request: &ShareRequest,
    ) -> Result<Value, ApiError> {
        let level = self.level(request)?;
        let ends_at = ends_at(request)?;
        let token = new_token()?;
        let link = self
            .as_system()?
            .table(self.of.kept_type)?
            .create_one(&Values::from_iter([
                ("targetType".to_owned(), json!(self.of.table.name)),
                ("targetId".to_owned(), key.clone()),
                ("level".to_owned(), json!(level)),
                ("endsAt".to_owned(), ends_at),
                ("tokenHash".to_owned(), json!(grant_token_hash(&token))),
            ]))
            .await?;
        // An `edit` link opens nothing by itself: whoever accepts it is
        // named in its place.
        let added = self.of.list_of(level).filter(|_| level != "edit");
        let id = link.get("id").unwrap_or(&Value::Null);
        self.open_to(key, audience, id, added).await?;
        Ok(json!({ "link": view(Kept::Links, &link), "token": token }))
    }

    /// The link or the invitation of the row that the path names, and not
    /// found for one of another row or another table.
    async fn named(&self, key: &Value, request: &ShareRequest) -> Result<Values, Error> {
        let id = request.named.as_deref().unwrap_or_default();
        let missing = || Error::NotFound(format!("{} {id} not found", self.of.kept_type));
        if parse_uuid(id).is_none() {
            return Err(missing());
        }
        let mut filter = of_row(self.of, key);
        filter.insert("id".to_owned(), eq(id));
        self.as_system()?
            .table(self.of.kept_type)?
            .find_one(Some(&filter), &FindOptions::default())
            .await?
            .ok_or_else(missing)
    }

    async fn end(&self, row: &Values) -> Result<Values, Error> {
        self.as_system()?
            .table(self.of.kept_type)?
            .update_one(
                row.get("id").unwrap_or(&Value::Null),
                &Values::from_iter([(
                    "revokedAt".to_owned(),
                    json!(rfc3339_millis(SystemTime::now())),
                )]),
                &WriteOptions::default(),
            )
            .await
    }

    /// Ends the link the path names, and takes it out of the row's list when
    /// the row is `live`: the id a row in the trash keeps there names a link
    /// that opens nothing.
    async fn revoke_link(
        &self,
        key: &Value,
        live: bool,
        request: &ShareRequest,
    ) -> Result<Value, ApiError> {
        let link = self.named(key, request).await?;
        if is_set(&link, "revokedAt") {
            return Ok(view(Kept::Links, &link));
        }
        let revoked = self.end(&link).await?;
        let level = link
            .get("level")
            .and_then(Value::as_str)
            .unwrap_or_default();
        if let (Some(field), true) = (self.of.list_of(level), live && level != "edit") {
            let id = link.get("id").cloned().unwrap_or(Value::Null);
            self.write_list(self.as_caller()?, key, field, json!({ "remove": [id] }))
                .await?;
        }
        Ok(view(Kept::Links, &revoked))
    }

    /// Takes the caller into the list of the row its token's link opens. The
    /// link gives the right to this one write, so nothing asks whether the
    /// caller may share the row, and nothing else is left out. It never
    /// changes an audience: a row its owner made private is closed to its
    /// links until the owner shares it again (#1360). The owner has every
    /// right to it already, so theirs changes nothing.
    async fn accept(&self, request: &ShareRequest) -> Result<Value, ApiError> {
        let token = request.text("token").unwrap_or_default();
        let find = || async {
            Ok::<_, Error>(
                find_open_link_on(
                    self.tx.db(),
                    self.of.definition,
                    self.tenant,
                    token,
                    SystemTime::now(),
                )
                .await?
                .filter(|link| link.target_type == self.of.table.name),
            )
        };
        let link = find().await?.ok_or_else(link_ended)?;
        // Held, the row's links are not revoked meanwhile, and one that was
        // since it was read opens nothing.
        let audience = self.hold(&link.target_id).await?.ok_or_else(link_ended)?;
        let link = find().await?.ok_or_else(link_ended)?;
        let closed = audience == "private";
        if closed || link.level == "edit" {
            let key = Value::String(link.target_id.clone());
            let repositories = || -> Result<_, Error> {
                let mut repositories = self
                    .as_system()?
                    .with_caller(Caller::of(Some(self.caller.principal)))
                    .with_rules_of(self.store);
                if let Some(keys) = self.store.keys() {
                    repositories = repositories.with_keys(keys.as_ref());
                }
                Ok(repositories)
            };
            let row = repositories()?
                .table(&self.of.table.name)?
                .get_one(&key)
                .await?;
            let owner = self.of.member(&self.of.target.owner)?;
            let owns = row.get(owner).is_some_and(|id| self.is_caller(id));
            if closed && !owns {
                return Err(link_ended());
            }
            if !owns {
                let field = self.of.list_of("edit").ok_or_else(link_ended)?;
                let named = row
                    .get(field)
                    .and_then(Value::as_array)
                    .is_some_and(|ids| ids.iter().any(|id| self.is_caller(id)));
                if !named {
                    self.write_list(
                        repositories()?,
                        &key,
                        field,
                        json!({ "add": [self.caller.subject()] }),
                    )
                    .await?;
                }
            }
        }
        Ok(json!({
            "targetType": link.target_type,
            "targetId": link.target_id,
            "level": link.level,
        }))
    }

    fn is_caller(&self, id: &Value) -> bool {
        id.as_str().and_then(parse_uuid) == Some(self.caller.id)
    }

    /// Invites an address, or changes its open invitation to the row. The
    /// answer is the same whether the address is anybody's: nothing here
    /// looks.
    async fn invite(
        &self,
        key: &Value,
        audience: &str,
        request: &ShareRequest,
    ) -> Result<Value, ApiError> {
        let level = self.level(request)?;
        let ends_at = ends_at(request)?;
        let email = request
            .text("email")
            .filter(|email| !email.is_empty())
            .ok_or_else(|| member_refusal("email", "required", "required field"))?;
        let system = self.as_system()?;
        let invitations = system.table(self.of.kept_type)?;
        let mut open = of_row(self.of, key);
        open.insert("email".to_owned(), eq(email));
        open.insert("acceptedAt".to_owned(), json!({ "isNull": true }));
        open.insert("revokedAt".to_owned(), json!({ "isNull": true }));
        let mut written = Values::from_iter([
            ("level".to_owned(), json!(level)),
            ("endsAt".to_owned(), ends_at),
            ("invitedBy".to_owned(), json!(self.caller.subject())),
        ]);
        let invitation = match invitations
            .find_one(Some(&open), &FindOptions::default())
            .await?
        {
            Some(open) => {
                let id = open.get("id").unwrap_or(&Value::Null);
                invitations
                    .update_one(id, &written, &WriteOptions::default())
                    .await?
            }
            None => {
                written.extend([
                    ("email".to_owned(), json!(email)),
                    ("targetType".to_owned(), json!(self.of.table.name)),
                    ("targetId".to_owned(), key.clone()),
                ]);
                invitations.create_one(&written).await?
            }
        };
        let id = invitation.get("id").unwrap_or(&Value::Null);
        self.open_to(key, audience, id, None).await?;
        Ok(view(Kept::Invitations, &invitation))
    }

    async fn revoke_invitation(
        &self,
        key: &Value,
        request: &ShareRequest,
    ) -> Result<Value, ApiError> {
        let invitation = self.named(key, request).await?;
        if is_set(&invitation, "acceptedAt") {
            return Err(ApiError::conflict(
                "The invitation was accepted: take the person out of the row's list",
            ));
        }
        let invitation = if is_set(&invitation, "revokedAt") {
            invitation
        } else {
            self.end(&invitation).await?
        };
        Ok(view(Kept::Invitations, &invitation))
    }
}

fn is_set(row: &Values, member: &str) -> bool {
    row.get(member).is_some_and(|value| !value.is_null())
}

/// The end a body asks for, null for none, and 400 for one that has passed.
fn ends_at(request: &ShareRequest) -> Result<Value, ApiError> {
    let Some(ends_at) = request.body.get("endsAt").filter(|at| !at.is_null()) else {
        return Ok(Value::Null);
    };
    ends_at
        .as_str()
        .and_then(parse_rfc3339)
        .filter(|at| *at > SystemTime::now())
        .map(|_| ends_at.clone())
        .ok_or_else(|| member_refusal("endsAt", "future", "must be a time to come"))
}

fn quote(name: &str) -> String {
    format!("\"{}\"", name.replace('"', "\"\""))
}

/// The read of the live row `key` of `target`, its own audience, which with
/// `hold` holds the row on Postgres; a SQLite transaction holds the file.
fn held_row_sql(
    sqlite: bool,
    target: &ShareTarget,
    key: &str,
    tenant: Option<&str>,
    hold: bool,
) -> (String, Vec<SqlValue>) {
    let bound = |n: usize, uuid: bool| match (sqlite, uuid) {
        (true, _) => format!("?{n}"),
        (false, true) => format!("${n}::text::uuid"),
        (false, false) => format!("${n}::text"),
    };
    let hyphenated = |id: &str| match parse_uuid(id) {
        Some(uuid) => uuid.hyphenated().to_string(),
        None => id.to_owned(),
    };
    let mut sql = format!(
        "SELECT {} FROM {} WHERE {} = {}",
        quote(&target.audience),
        quote(&target.table),
        quote(&target.key),
        bound(1, target.uuid)
    );
    let mut values = vec![SqlValue::Text(Some(if target.uuid {
        hyphenated(key)
    } else {
        key.to_owned()
    }))];
    if let (Some(column), Some(tenant)) = (&target.tenant, tenant) {
        sql.push_str(&format!(" AND {} = {}", quote(column), bound(2, true)));
        values.push(SqlValue::Text(Some(hyphenated(tenant))));
    }
    if let Some(deleted) = &target.deleted_at {
        sql.push_str(&format!(" AND {} IS NULL", quote(deleted)));
    }
    if hold && !sqlite {
        sql.push_str(" FOR UPDATE");
    }
    (sql, values)
}

/// Which row the link whose token a request carries opens, and what the link
/// lets its bearer do with it now (#1401). The answer is about the link, so it
/// is one for everyone who sends it, whoever is signed in beside it: what the
/// caller may do is the row's [`access`]. A link of the level `read` or
/// `comment` is asked as itself, so one whose row is gone, private, or no
/// longer names it is 403 `link_ended`, as one that was revoked. A link of the
/// level `edit` opens the row to whoever accepts it, which a private or
/// deleted row lets nobody do. A link of another table's row is `link_ended`
/// too, as it is to accept.
async fn opened(
    store: &Store,
    operation: ShareOperation,
    principal: Option<&Principal>,
    tenant: Option<&TenantContext>,
    token: Option<&str>,
) -> Result<Value, ApiError> {
    let token = token.ok_or_else(|| ApiError::not_found("This request carries no link"))?;
    let definition = store.definition()?;
    let of = OfTable::new(definition, operation)?;
    let signed_in = principal.is_some_and(|principal| !principal.is_link());
    in_tenant!(store, tenant, |db, tenant| {
        opened_on(db, store, &of, signed_in, tenant, token).await
    })
}

async fn opened_on<C: PgClient>(
    db: Db<'_, C>,
    store: &Store,
    of: &OfTable<'_>,
    signed_in: bool,
    tenant: Option<&TenantContext>,
    token: &str,
) -> Result<Value, ApiError> {
    let OpenLink {
        id,
        target_type,
        target_id,
        mut level,
    } = find_open_link_on(db, of.definition, tenant, token, SystemTime::now())
        .await?
        .filter(|link| link.target_type == of.table.name)
        .ok_or_else(link_ended)?;
    if level == "edit" {
        if !signed_in {
            return Err(sign_in_required());
        }
        let (sql, values) = held_row_sql(
            store.is_sqlite(),
            of.target,
            &target_id,
            tenant.map(TenantContext::tenant_id),
            false,
        );
        let audience = db.texts(&sql, &values).await?.into_iter().next();
        if audience.is_none_or(|audience| audience == "private") {
            return Err(link_ended());
        }
    } else {
        let alone = Principal::share_link(id);
        let held = as_principal(db, store, of.definition, Some(&alone), tenant)?
            .table(&of.table.name)?
            .access(&Value::String(target_id.clone()))
            .await;
        level = match held {
            Err(Error::NotFound(_)) => return Err(link_ended()),
            held => held?.level.as_str().to_owned(),
        };
    }
    Ok(json!({ "targetType": target_type, "targetId": target_id, "level": level }))
}

/// The answer of a row's `access` (#1400): what `principal`, whoever it is,
/// may do with it. A row it does not see is not found.
pub(crate) async fn access(
    store: &Store,
    table: &str,
    principal: Option<&Principal>,
    tenant: Option<&TenantContext>,
    key: &str,
) -> Result<Value, ApiError> {
    let definition = store.definition()?;
    let row = Value::String(key.to_owned());
    Ok(in_tenant!(store, tenant, |db, tenant| {
        let held = as_principal(db, store, definition, principal, tenant)?
            .table(table)?
            .access(&row)
            .await?;
        json!({ "level": held.level.as_str(), "shares": held.shares })
    }))
}

/// The answer of a row's `mentions` (#1348): each person its documents
/// mention now, with whether they may read the row. Whoever may edit the
/// row is told.
pub(crate) async fn mentions(
    store: &Store,
    table: &str,
    principal: Option<&Principal>,
    tenant: Option<&TenantContext>,
    key: &str,
) -> Result<Value, ApiError> {
    let caller = SignedIn::of(principal)?;
    let definition = store.definition()?;
    let tenant = store.tenant_to_set(tenant)?;
    let row = Value::String(key.to_owned());
    Ok(in_tenant!(store, tenant, |db, tenant| {
        as_caller(db, store, definition, caller, tenant)?
            .table(table)?
            .require_reach(&row, AudienceNeed::Write)
            .await?;
        let mut answered = Vec::new();
        for person in mentioned(db, definition, tenant, table, key).await? {
            let reads = person_reads(db, definition, tenant, &person, table, &row).await?;
            answered.push(json!({ "id": crate::orm::notify::same_id(&person), "reads": reads }));
        }
        Value::Array(answered)
    }))
}
