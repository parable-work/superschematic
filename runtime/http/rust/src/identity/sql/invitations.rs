//! The invitations of an address (#1360), as a sign-in claims them.
//!
//! An invitation names an address and a row, and is of no use to anybody
//! until the person who holds the address signs in. Then their id goes into
//! the list of the row's audience that the invitation names, and a tenant
//! that did not know them gets them as a guest. The store does it by the
//! descriptor's `invitation`, with no ORM: the database resolves the row's
//! audience by its triggers, whoever writes its lists.

use super::*;
use crate::identity::store::{OpenInvitation, CLAIM_LIMIT};
use crate::share::{ShareInvitation, ShareTarget};

/// An invitation the claim holds: the row it is of, and the list it names
/// the user in.
struct Held<'d> {
    target: &'d ShareTarget,
    target_id: String,
    list: &'d str,
}

impl SqlStore {
    /// The address of the user's login while a live email identity of
    /// theirs, of the task's tenant when the table is a tenant's, holds it
    /// as `verified`. `entered` confirms nothing.
    pub(super) async fn confirmed_login(
        &self,
        user_id: &str,
    ) -> Result<Option<String>, StoreError> {
        if !self.has_login_identities() {
            return Ok(None);
        }
        let key = self.user_key(user_id)?;
        let tenant = match task_tenant(self.t.identity_tenant.as_deref()) {
            Ok(tenant) => tenant,
            // A tenant's identity confirms in that tenant alone.
            Err(StoreError::NoTenant) => return Ok(None),
            Err(err) => return Err(err),
        };
        let t = &self.t;
        let login = match self.find_user(&t.user_key, key.clone()).await {
            Ok(record) => record.user.login,
            Err(StoreError::NotFound) => return Ok(None),
            Err(err) => return Err(err),
        };
        let Some(address) = login_address(&login) else {
            return Ok(None);
        };
        let query = format!(
            "SELECT 1 FROM {} WHERE {} = ? AND {} = 'user' AND {} = 'email' AND {} = ? AND {} = 'verified' AND {} IS NULL{} LIMIT 1",
            t.identity,
            t.identity_principal,
            t.identity_principal_kind,
            t.identity_kind,
            t.identity_address,
            t.identity_trust,
            t.identity_revoked_at,
            self.in_identity_tenant()
        );
        let mut args: Vec<SqlValue> = vec![key.into(), address.as_str().into()];
        args.extend(tenant.as_deref().map(SqlValue::from));
        let rows = self
            .rows_in_tenant(tenant.as_deref(), &self.sql(&query), &args)
            .await?;
        Ok((!rows.is_empty()).then_some(address))
    }

    /// The open invitations of `address`, oldest first: of `tenant`'s alone,
    /// or with none of every tenant, where nothing but which each is and
    /// whose is read.
    pub(super) async fn open_invitations_of(
        &self,
        address: &str,
        tenant: Option<&str>,
        at: SystemTime,
    ) -> Result<Vec<OpenInvitation>, StoreError> {
        let Some(invitation) = &self.descriptor.invitation else {
            return Ok(Vec::new());
        };
        let Some(email) = login_address(address).filter(|_| !invitation.targets.is_empty()) else {
            return Ok(Vec::new());
        };
        let c = &invitation.columns;
        let column = c.tenant.as_deref().map(quote);
        let types = vec!["?"; invitation.targets.len()].join(", ");
        let mut args: Vec<SqlValue> = vec![email.into(), self.time_arg(at)];
        // A type that takes no more invitations would fill the limit for
        // good.
        args.extend(
            invitation
                .targets
                .keys()
                .map(|t| SqlValue::from(t.as_str())),
        );
        let mut query = format!(
            "SELECT {}, {} FROM {} WHERE {} = ? AND {} AND {} IN ({types})",
            quote(&c.id),
            column.as_deref().unwrap_or("NULL"),
            quote(&invitation.table),
            quote(&c.email),
            self.is_open(invitation),
            quote(&c.target_type)
        );
        let tenant = tenant.filter(|_| column.is_some());
        if let (Some(tenant), Some(column)) = (tenant, &column) {
            query.push_str(&format!(" AND {column} = ?"));
            args.push(tenant.into());
        }
        query.push_str(&format!(
            " ORDER BY {}, {} LIMIT {CLAIM_LIMIT}",
            quote(&c.created_at),
            quote(&c.id)
        ));
        let mut tx = self.begin().await?;
        let found = async {
            self.set_tenant_local(&mut tx, tenant).await?;
            if tenant.is_none() && column.is_some() && self.dialect == Dialect::Postgres {
                tx.rows("SELECT set_config('app.tenant_bypass', 'on', true)", &[])
                    .await?;
            }
            tx.rows(&self.sql(&query), &args).await
        }
        .await;
        finish(tx, found)
            .await?
            .iter()
            .map(|row| {
                Ok(OpenInvitation {
                    id: text(row, 0)?,
                    tenant: optional_text(row, 1)?,
                })
            })
            .collect()
    }

    /// Whether an invitation is open at the time `?` binds.
    fn is_open(&self, invitation: &ShareInvitation) -> String {
        let c = &invitation.columns;
        let ends = quote(&c.ends_at);
        // SQLite keeps a time as text, to the millisecond or finer.
        let later = match self.dialect {
            Dialect::Postgres => format!("{ends} > ?"),
            Dialect::Sqlite => format!("julianday({ends}) > julianday(?)"),
        };
        format!(
            "{} IS NULL AND {} IS NULL AND ({ends} IS NULL OR {later})",
            quote(&c.accepted_at),
            quote(&c.revoked_at)
        )
    }

    /// Claims one invitation for the user, in one transaction of the
    /// invitation's own tenant, and whether it did.
    pub(super) async fn claim(
        &self,
        open: &OpenInvitation,
        user_id: &str,
        address: &str,
        at: SystemTime,
    ) -> Result<bool, StoreError> {
        let Some(invitation) = &self.descriptor.invitation else {
            return Ok(false);
        };
        let (Some(email), Ok(user)) = (login_address(address), self.user_key(user_id)) else {
            return Ok(false);
        };
        // A list of an audience holds UUIDs, so it can name no other user.
        let named =
            uuid::Uuid::parse_str(&user).is_ok() && !crate::share::is_members_principal(&user);
        if !named || invitation.columns.tenant.is_some() != open.tenant.is_some() {
            return Ok(false);
        }
        let mut tx = self.begin().await?;
        let claimed = async {
            self.set_tenant_local(&mut tx, open.tenant.as_deref())
                .await?;
            if !self.may_claim_in(&mut tx, &user).await? {
                return Ok(false);
            }
            let Some(held) = self
                .held_invitation_in(&mut tx, invitation, open, &email, at)
                .await?
            else {
                return Ok(false);
            };
            if let Some(tenant) = &open.tenant {
                if !self.join_as_guest_in(&mut tx, tenant, &user, at).await? {
                    return Ok(false);
                }
            }
            self.name_in_list_in(&mut tx, &held, open, &user).await?;
            let c = &invitation.columns;
            let accept = format!(
                "UPDATE {} SET {} = ?, {} = ? WHERE {} = ?",
                quote(&invitation.table),
                quote(&c.accepted_at),
                quote(&c.accepted_by),
                quote(&c.id)
            );
            let args = [
                self.time_arg(at),
                user.as_str().into(),
                open.id.as_str().into(),
            ];
            Ok(tx.run(&self.sql(&accept), &args).await? > 0)
        }
        .await;
        finish(tx, claimed).await
    }

    /// Whether the user may sign in: there, and neither disabled, nor
    /// waiting for approval, nor out of the issuer's directory.
    async fn may_claim_in(&self, q: &mut dyn Run, user: &str) -> Result<bool, StoreError> {
        let t = &self.t;
        let mut query = format!(
            "SELECT 1 FROM {} u WHERE u.{} = ? AND NOT EXISTS (SELECT 1 FROM {} c WHERE c.{} = u.{} AND (c.{} IS NOT NULL OR c.{} IS NOT NULL))",
            t.user,
            t.user_key,
            t.credential,
            t.credential_user,
            t.user_key,
            t.disabled,
            t.pending
        );
        if let Some(d) = &self.directory {
            query.push_str(&format!(
                " AND NOT EXISTS (SELECT 1 FROM {} x WHERE x.{} = u.{} AND x.{} IS NOT NULL)",
                t.external, t.external_user, t.user_key, d.removed_at
            ));
        }
        let rows = q.rows(&self.sql(&query), &[user.into()]).await?;
        Ok(!rows.is_empty())
    }

    /// Reads the invitation again and its row, and holds both: none when it
    /// is no longer open or of the address, names a table or a level that
    /// takes none, or its row is gone, in the trash or private. A private row
    /// is closed until its owner shares it again (#1360), and the invitation
    /// stays open.
    ///
    /// The row is held first, as an operation that revokes its invitations
    /// holds it, so neither waits for the other; the invitation is read
    /// again once it is.
    async fn held_invitation_in<'d>(
        &self,
        q: &mut dyn Run,
        invitation: &'d ShareInvitation,
        open: &OpenInvitation,
        email: &str,
        at: SystemTime,
    ) -> Result<Option<Held<'d>>, StoreError> {
        let c = &invitation.columns;
        let lock = match self.dialect {
            Dialect::Postgres => " FOR UPDATE",
            // The transaction holds the file's one write lock.
            Dialect::Sqlite => "",
        };
        let mut query = format!(
            "SELECT {}, {}, {} FROM {} WHERE {} = ? AND {} = ? AND {}",
            quote(&c.target_type),
            quote(&c.target_id),
            quote(&c.level),
            quote(&invitation.table),
            quote(&c.id),
            quote(&c.email),
            self.is_open(invitation)
        );
        let mut args: Vec<SqlValue> =
            vec![open.id.as_str().into(), email.into(), self.time_arg(at)];
        if let (Some(column), Some(tenant)) = (&c.tenant, &open.tenant) {
            query.push_str(&format!(" AND {} = ?", quote(column)));
            args.push(tenant.as_str().into());
        }
        let of = args;
        let rows = q.rows(&self.sql(&query), &of).await?;
        let Some(row) = rows.first() else {
            return Ok(None);
        };
        let (target_type, target_id) = (text(row, 0)?, text(row, 1)?);
        let Some(target) = invitation.targets.get(&target_type) else {
            return Ok(None);
        };
        // A tenant's row under an invitation of none could be any tenant's.
        if target.tenant.is_some() && open.tenant.is_none()
            || target.uuid && uuid::Uuid::parse_str(&target_id).is_err()
        {
            return Ok(None);
        }
        let (condition, args) = of_target(target, &target_id, open);
        let alive = match &target.deleted_at {
            Some(column) => format!(" AND {} IS NULL", quote(column)),
            None => String::new(),
        };
        let row_held = format!(
            "SELECT 1 FROM {} WHERE {condition}{alive} AND {} <> 'private'{lock}",
            quote(&target.table),
            quote(&target.audience)
        );
        if q.rows(&self.sql(&row_held), &args).await?.is_empty() {
            return Ok(None);
        }
        let rows = q.rows(&self.sql(&format!("{query}{lock}")), &of).await?;
        let Some(row) = rows.first() else {
            return Ok(None);
        };
        if text(row, 0)? != target_type || text(row, 1)? != target_id {
            return Ok(None);
        }
        let level = text(row, 2)?;
        Ok(target
            .levels
            .iter()
            .find(|held| held.level == level)
            .map(|list| Held {
                target,
                target_id,
                list: &list.column,
            }))
    }

    /// Whether the user is an active member of `tenant` once somebody with
    /// no membership has become a guest of it. One that ended stays ended.
    async fn join_as_guest_in(
        &self,
        q: &mut dyn Run,
        tenant: &str,
        user: &str,
        at: SystemTime,
    ) -> Result<bool, StoreError> {
        let Some(members) = self
            .descriptor
            .tenancy
            .as_ref()
            .and_then(|t| t.members.as_ref())
        else {
            // A database that keeps no memberships has nobody to add one
            // for.
            return Ok(true);
        };
        let c = &members.columns;
        let table = quote(&members.table);
        if let Some(guest) = &c.guest {
            let insert = format!(
                "INSERT INTO {table} ({}, {}, {}, {}) VALUES (?, ?, ?, {}) ON CONFLICT DO NOTHING",
                quote(&c.tenant),
                quote(&c.user),
                quote(&c.created_at),
                quote(guest),
                self.bool_true()
            );
            q.run(
                &self.sql(&insert),
                &[tenant.into(), user.into(), self.time_arg(at)],
            )
            .await?;
        }
        let query = format!(
            "SELECT 1 FROM {table} WHERE {} = ? AND {} = ? AND {} IS NULL{}",
            quote(&c.tenant),
            quote(&c.user),
            quote(&c.revoked_at),
            match self.dialect {
                Dialect::Postgres => " FOR UPDATE",
                Dialect::Sqlite => "",
            }
        );
        let rows = q
            .rows(&self.sql(&query), &[tenant.into(), user.into()])
            .await?;
        Ok(!rows.is_empty())
    }

    /// Adds the user to the row's list, once, and leaves its audience. A row
    /// that names them already stays as it is.
    async fn name_in_list_in(
        &self,
        q: &mut dyn Run,
        held: &Held<'_>,
        open: &OpenInvitation,
        user: &str,
    ) -> Result<(), StoreError> {
        let target = held.target;
        let list = quote(held.list);
        let (names, added, now) = match self.dialect {
            Dialect::Postgres => (
                format!("COALESCE(CAST(? AS UUID) = ANY({list}), FALSE)"),
                format!("array_append(COALESCE({list}, '{{}}'), CAST(? AS UUID))"),
                "statement_timestamp()",
            ),
            Dialect::Sqlite => (
                format!("EXISTS (SELECT 1 FROM json_each(COALESCE({list}, '[]')) WHERE value = ?)"),
                format!("json_insert(COALESCE({list}, '[]'), '$[#]', ?)"),
                "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')",
            ),
        };
        let mut sets = vec![format!("{list} = {added}")];
        if let Some(version) = target.version.as_deref().map(quote) {
            sets.push(format!("{version} = {version} + 1"));
        }
        if let Some(updated_at) = target.updated_at.as_deref().map(quote) {
            sets.push(format!("{updated_at} = {now}"));
        }
        let (condition, of) = of_target(target, &held.target_id, open);
        let query = format!(
            "UPDATE {} SET {} WHERE {condition} AND NOT {names}",
            quote(&target.table),
            sets.join(", ")
        );
        let mut args: Vec<SqlValue> = vec![user.into()];
        args.extend(of);
        args.push(user.into());
        q.run(&self.sql(&query), &args).await.map(drop)
    }
}

/// The condition of the invitation's row, and what it binds: the row by its
/// key, in the invitation's own tenant.
fn of_target(
    target: &ShareTarget,
    target_id: &str,
    open: &OpenInvitation,
) -> (String, Vec<SqlValue>) {
    let mut condition = format!("{} = ?", quote(&target.key));
    let mut args = vec![SqlValue::from(target_id)];
    if let Some(column) = &target.tenant {
        condition.push_str(&format!(" AND {} = ?", quote(column)));
        args.push(open.tenant.as_deref().unwrap_or_default().into());
    }
    (condition, args)
}
