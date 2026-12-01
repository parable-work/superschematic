//! SQL implementation of [`OAuthStore`] on [`SqlStore`] for Postgres and
//! SQLite (#695), matching the TypeScript `SqlOAuthStore` statement for
//! statement.

use std::time::SystemTime;

use async_trait::async_trait;

use super::{
    finish, optional_text, optional_time, permission_list, text, time, Run, SqlStore, SqlValue,
};
use crate::identity::descriptor::{quote, DescriptorOAuth};
use crate::identity::oauth_store::{
    NewOAuthRequest, NewOAuthToken, OAuthApproval, OAuthClientKind, OAuthClientRow,
    OAuthGrantRecord, OAuthStore, OAuthTokenKind, OAuthTokenRecord, RedeemedCode,
    StoredOAuthClient, StoredOAuthGrant, StoredOAuthRequest, StoredOAuthToken,
};
use crate::identity::store::{StoreError, User};

pub(super) struct OAuthNames {
    client: String,
    c_id: String,
    c_client_id: String,
    c_kind: String,
    c_name: String,
    c_uri: String,
    c_redirect_uris: String,
    c_created_at: String,
    c_refreshed_at: String,
    c_fresh_until: String,
    c_last_used_at: String,

    grant: String,
    g_id: String,
    g_user: String,
    g_client: String,
    g_permissions: String,
    g_resource: String,
    g_created_at: String,
    g_expires_at: String,
    g_last_used_at: String,
    g_revoked_at: String,

    code: String,
    k_id: String,
    k_client: String,
    k_user: String,
    k_grant: String,
    k_redirect_uri: String,
    k_code_challenge: String,
    k_state: String,
    k_scope: String,
    k_resource: String,
    k_nonce: String,
    k_code_hash: String,
    k_created_at: String,
    k_expires_at: String,
    k_used_at: String,

    token: String,
    t_id: String,
    t_grant: String,
    t_kind: String,
    t_token_hash: String,
    t_created_at: String,
    t_expires_at: String,
    t_used_at: String,
    t_revoked_at: String,
}

impl OAuthNames {
    pub(super) fn from_descriptor(o: &DescriptorOAuth) -> Self {
        let (c, g, k, t) = (
            &o.client.columns,
            &o.grant.columns,
            &o.code.columns,
            &o.token.columns,
        );
        Self {
            client: quote(&o.client.table),
            c_id: quote(&c.id),
            c_client_id: quote(&c.client_id),
            c_kind: quote(&c.kind),
            c_name: quote(&c.name),
            c_uri: quote(&c.uri),
            c_redirect_uris: quote(&c.redirect_uris),
            c_created_at: quote(&c.created_at),
            c_refreshed_at: quote(&c.refreshed_at),
            c_fresh_until: quote(&c.fresh_until),
            c_last_used_at: quote(&c.last_used_at),

            grant: quote(&o.grant.table),
            g_id: quote(&g.id),
            g_user: quote(&g.user),
            g_client: quote(&g.client),
            g_permissions: quote(&g.permissions),
            g_resource: quote(&g.resource),
            g_created_at: quote(&g.created_at),
            g_expires_at: quote(&g.expires_at),
            g_last_used_at: quote(&g.last_used_at),
            g_revoked_at: quote(&g.revoked_at),

            code: quote(&o.code.table),
            k_id: quote(&k.id),
            k_client: quote(&k.client),
            k_user: quote(&k.user),
            k_grant: quote(&k.grant),
            k_redirect_uri: quote(&k.redirect_uri),
            k_code_challenge: quote(&k.code_challenge),
            k_state: quote(&k.state),
            k_scope: quote(&k.scope),
            k_resource: quote(&k.resource),
            k_nonce: quote(&k.nonce),
            k_code_hash: quote(&k.code_hash),
            k_created_at: quote(&k.created_at),
            k_expires_at: quote(&k.expires_at),
            k_used_at: quote(&k.used_at),

            token: quote(&o.token.table),
            t_id: quote(&t.id),
            t_grant: quote(&t.grant),
            t_kind: quote(&t.kind),
            t_token_hash: quote(&t.token_hash),
            t_created_at: quote(&t.created_at),
            t_expires_at: quote(&t.expires_at),
            t_used_at: quote(&t.used_at),
            t_revoked_at: quote(&t.revoked_at),
        }
    }
}

impl SqlStore {
    fn oauth_names(&self) -> Result<&OAuthNames, StoreError> {
        self.oauth.as_ref().ok_or(StoreError::NoOAuth)
    }

    fn optional_time_arg(&self, t: Option<SystemTime>) -> SqlValue {
        match t {
            Some(at) => self.time_arg(at),
            None => SqlValue::Null,
        }
    }

    fn optional_text_arg(s: Option<&str>) -> SqlValue {
        match s {
            Some(v) => SqlValue::Text(v.to_owned()),
            None => SqlValue::Null,
        }
    }

    /// Revokes every live OAuth grant and its live tokens for the user with
    /// database key `key` inside an existing transaction (`set_disabled_in`).
    pub(super) async fn revoke_user_oauth_grants_in(
        &self,
        q: &mut dyn Run,
        key: &str,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let Some(o) = &self.oauth else {
            return Ok(());
        };
        let revoke_tokens = format!(
            "UPDATE {} SET {} = ? WHERE {} IS NULL AND {} IN (SELECT {} FROM {} WHERE {} = ? AND {} IS NULL)",
            o.token,
            o.t_revoked_at,
            o.t_revoked_at,
            o.t_grant,
            o.g_id,
            o.grant,
            o.g_user,
            o.g_revoked_at
        );
        q.run(&self.sql(&revoke_tokens), &[self.time_arg(at), key.into()])
            .await?;
        let revoke_grants = format!(
            "UPDATE {} SET {} = ? WHERE {} = ? AND {} IS NULL",
            o.grant, o.g_revoked_at, o.g_user, o.g_revoked_at
        );
        q.run(&self.sql(&revoke_grants), &[self.time_arg(at), key.into()])
            .await
            .map(drop)
    }

    fn client_columns(o: &OAuthNames, alias: &str) -> String {
        format!(
            "{a}.{id}, {a}.{cid}, {a}.{kind}, {a}.{name}, {a}.{uri}, {a}.{redirects}, {a}.{created}, {a}.{refreshed}, {a}.{fresh}, {a}.{used}",
            a = alias,
            id = o.c_id,
            cid = o.c_client_id,
            kind = o.c_kind,
            name = o.c_name,
            uri = o.c_uri,
            redirects = o.c_redirect_uris,
            created = o.c_created_at,
            refreshed = o.c_refreshed_at,
            fresh = o.c_fresh_until,
            used = o.c_last_used_at,
        )
    }

    fn scan_client(
        &self,
        row: &[SqlValue],
        offset: usize,
    ) -> Result<StoredOAuthClient, StoreError> {
        let id = self.session_key.to_wire(&text(row, offset)?);
        let client_id = text(row, offset + 1)?;
        let kind = match text(row, offset + 2)?.as_str() {
            "registered" => OAuthClientKind::Registered,
            _ => OAuthClientKind::MetadataDocument,
        };
        let name = text(row, offset + 3)?;
        let uri = optional_text(row, offset + 4)?;
        let redirect_uris = permission_list(row.get(offset + 5))
            .map_err(|err| StoreError::database(format!("read OAuth client redirects: {err}")))?
            .unwrap_or_default();
        Ok(StoredOAuthClient {
            id,
            client_id,
            kind,
            name,
            uri,
            redirect_uris,
            created_at: time(row, offset + 6)?,
            refreshed_at: optional_time(row, offset + 7)?,
            fresh_until: optional_time(row, offset + 8)?,
            last_used_at: optional_time(row, offset + 9)?,
        })
    }

    async fn client_where_in(
        &self,
        q: &mut dyn Run,
        o: &OAuthNames,
        column: &str,
        value: &str,
    ) -> Result<StoredOAuthClient, StoreError> {
        let query = format!(
            "SELECT {} FROM {} c WHERE c.{} = ?",
            Self::client_columns(o, "c"),
            o.client,
            column
        );
        let rows = q.rows(&self.sql(&query), &[value.into()]).await?;
        let row = rows.first().ok_or(StoreError::NotFound)?;
        self.scan_client(row, 0)
    }

    fn request_columns(o: &OAuthNames) -> String {
        format!(
            "r.{}, r.{}, r.{}, r.{}, r.{}, r.{}, r.{}, r.{}, r.{}, r.{}, r.{}, r.{}, r.{}, r.{}",
            o.k_id,
            o.k_client,
            o.k_user,
            o.k_grant,
            o.k_redirect_uri,
            o.k_code_challenge,
            o.k_state,
            o.k_scope,
            o.k_resource,
            o.k_nonce,
            o.k_code_hash,
            o.k_created_at,
            o.k_expires_at,
            o.k_used_at,
        )
    }

    fn scan_request(&self, row: &[SqlValue]) -> Result<StoredOAuthRequest, StoreError> {
        let user_id = optional_text(row, 2)?.map(|k| self.user_key.to_wire(&k));
        let grant_id = optional_text(row, 3)?.map(|k| self.session_key.to_wire(&k));
        let code_hash = optional_text(row, 10)?;
        Ok(StoredOAuthRequest {
            id: self.session_key.to_wire(&text(row, 0)?),
            client_id: self.session_key.to_wire(&text(row, 1)?),
            user_id,
            grant_id,
            redirect_uri: text(row, 4)?,
            code_challenge: text(row, 5)?,
            state: optional_text(row, 6)?,
            scope: optional_text(row, 7)?,
            resource: text(row, 8)?,
            nonce: text(row, 9)?,
            approved: code_hash.is_some(),
            created_at: time(row, 11)?,
            expires_at: time(row, 12)?,
            used_at: optional_time(row, 13)?,
        })
    }

    async fn request_where_in(
        &self,
        q: &mut dyn Run,
        o: &OAuthNames,
        column: &str,
        value: &str,
    ) -> Result<StoredOAuthRequest, StoreError> {
        let query = format!(
            "SELECT {} FROM {} r WHERE r.{} = ?",
            Self::request_columns(o),
            o.code,
            column
        );
        let rows = q.rows(&self.sql(&query), &[value.into()]).await?;
        let row = rows.first().ok_or(StoreError::NotFound)?;
        self.scan_request(row)
    }

    fn grant_columns(o: &OAuthNames, alias: &str) -> String {
        format!(
            "{a}.{id}, {a}.{user}, {a}.{client}, {a}.{perms}, {a}.{res}, {a}.{created}, {a}.{expires}, {a}.{used}, {a}.{revoked}",
            a = alias,
            id = o.g_id,
            user = o.g_user,
            client = o.g_client,
            perms = o.g_permissions,
            res = o.g_resource,
            created = o.g_created_at,
            expires = o.g_expires_at,
            used = o.g_last_used_at,
            revoked = o.g_revoked_at,
        )
    }

    fn scan_grant(&self, row: &[SqlValue], offset: usize) -> Result<StoredOAuthGrant, StoreError> {
        let id = self.session_key.to_wire(&text(row, offset)?);
        let permissions = permission_list(row.get(offset + 3)).map_err(|err| {
            StoreError::database(format!("read OAuth grant {id}'s permissions: {err}"))
        })?;
        Ok(StoredOAuthGrant {
            user_id: self.user_key.to_wire(&text(row, offset + 1)?),
            client_id: self.session_key.to_wire(&text(row, offset + 2)?),
            permissions,
            resource: text(row, offset + 4)?,
            created_at: time(row, offset + 5)?,
            expires_at: time(row, offset + 6)?,
            last_used_at: optional_time(row, offset + 7)?,
            revoked_at: optional_time(row, offset + 8)?,
            id,
        })
    }

    async fn grant_where_in(
        &self,
        q: &mut dyn Run,
        o: &OAuthNames,
        key: &str,
    ) -> Result<StoredOAuthGrant, StoreError> {
        let query = format!(
            "SELECT {} FROM {} g WHERE g.{} = ?",
            Self::grant_columns(o, "g"),
            o.grant,
            o.g_id
        );
        let rows = q.rows(&self.sql(&query), &[key.into()]).await?;
        let row = rows.first().ok_or(StoreError::NotFound)?;
        self.scan_grant(row, 0)
    }

    async fn approve_request_in(
        &self,
        q: &mut dyn Run,
        o: &OAuthNames,
        key: &str,
        user: &str,
        approval: &OAuthApproval,
        now: SystemTime,
    ) -> Result<StoredOAuthGrant, StoreError> {
        let request = self.request_where_in(q, o, &o.k_id, key).await?;
        if request.approved || now >= request.expires_at {
            return Err(StoreError::NotFound);
        }
        let client_db = self.session_key(&request.client_id)?;
        let perms_arg = match &approval.permissions {
            Some(list) => self.permissions_arg(list),
            None => SqlValue::Null,
        };
        let insert_grant = format!(
            "INSERT INTO {} ({}, {}, {}, {}, {}, {}) VALUES (?, ?, ?, ?, ?, ?) RETURNING {}",
            o.grant,
            o.g_user,
            o.g_client,
            o.g_permissions,
            o.g_resource,
            o.g_created_at,
            o.g_expires_at,
            o.g_id
        );
        let inserted = q
            .rows(
                &self.sql(&insert_grant),
                &[
                    user.into(),
                    client_db.into(),
                    perms_arg,
                    request.resource.into(),
                    self.time_arg(approval.created_at),
                    self.time_arg(approval.grant_expires_at),
                ],
            )
            .await?;
        let grant_key = text(inserted.first().ok_or(StoreError::NotFound)?, 0)?;
        let update_code = format!(
            "UPDATE {} SET {} = ?, {} = ?, {} = ?, {} = ? WHERE {} = ? AND {} IS NULL AND {} > ?",
            o.code,
            o.k_user,
            o.k_grant,
            o.k_code_hash,
            o.k_expires_at,
            o.k_id,
            o.k_code_hash,
            o.k_expires_at
        );
        let changed = q
            .run(
                &self.sql(&update_code),
                &[
                    user.into(),
                    grant_key.as_str().into(),
                    approval.code_hash.as_str().into(),
                    self.time_arg(approval.code_expires_at),
                    key.into(),
                    self.time_arg(now),
                ],
            )
            .await?;
        if changed == 0 {
            return Err(StoreError::NotFound);
        }
        self.grant_where_in(q, o, &grant_key).await
    }

    async fn revoke_grant_in(
        &self,
        q: &mut dyn Run,
        o: &OAuthNames,
        grant_key: &str,
        at: SystemTime,
        user_key: Option<&str>,
    ) -> Result<(), StoreError> {
        let mut query = format!(
            "UPDATE {} SET {} = ? WHERE {} = ? AND {} IS NULL",
            o.grant, o.g_revoked_at, o.g_id, o.g_revoked_at
        );
        let mut args = vec![self.time_arg(at), grant_key.into()];
        if let Some(u) = user_key {
            query.push_str(&format!(" AND {} = ?", o.g_user));
            args.push(u.into());
        }
        let changed = q.run(&self.sql(&query), &args).await?;
        if changed == 0 && user_key.is_some() {
            return Err(StoreError::NotFound);
        }
        let revoke_tokens = format!(
            "UPDATE {} SET {} = ? WHERE {} = ? AND {} IS NULL",
            o.token, o.t_revoked_at, o.t_grant, o.t_revoked_at
        );
        q.run(
            &self.sql(&revoke_tokens),
            &[self.time_arg(at), grant_key.into()],
        )
        .await
        .map(drop)
    }
}

#[async_trait]
impl OAuthStore for SqlStore {
    async fn find_client(&self, client_id: &str) -> Result<StoredOAuthClient, StoreError> {
        let o = self.oauth_names()?;
        self.client_where_in(&mut self.direct(), o, &o.c_client_id, client_id)
            .await
    }

    async fn get_client(&self, id: &str) -> Result<StoredOAuthClient, StoreError> {
        let o = self.oauth_names()?;
        let key = self.session_key(id)?;
        self.client_where_in(&mut self.direct(), o, &o.c_id, &key)
            .await
    }

    async fn save_metadata_client(
        &self,
        client: &OAuthClientRow,
    ) -> Result<StoredOAuthClient, StoreError> {
        let o = self.oauth_names()?;
        let mut tx = self.begin().await?;
        let query = format!(
            "INSERT INTO {} ({}, {}, {}, {}, {}, {}, {}, {}) VALUES (?, ?, ?, ?, ?, ?, ?, ?) \
             ON CONFLICT ({}) DO UPDATE SET {} = excluded.{}, {} = excluded.{}, {} = excluded.{}, {} = excluded.{}, {} = excluded.{}",
            o.client,
            o.c_client_id,
            o.c_kind,
            o.c_name,
            o.c_uri,
            o.c_redirect_uris,
            o.c_created_at,
            o.c_refreshed_at,
            o.c_fresh_until,
            o.c_client_id,
            o.c_name,
            o.c_name,
            o.c_uri,
            o.c_uri,
            o.c_redirect_uris,
            o.c_redirect_uris,
            o.c_refreshed_at,
            o.c_refreshed_at,
            o.c_fresh_until,
            o.c_fresh_until,
        );
        let result = async {
            tx.run(
                &self.sql(&query),
                &[
                    client.client_id.as_str().into(),
                    OAuthClientKind::MetadataDocument.as_str().into(),
                    client.name.as_str().into(),
                    Self::optional_text_arg(client.uri.as_deref()),
                    self.permissions_arg(&client.redirect_uris),
                    self.time_arg(client.at),
                    self.time_arg(client.at),
                    self.optional_time_arg(client.fresh_until),
                ],
            )
            .await?;
            self.client_where_in(&mut tx, o, &o.c_client_id, &client.client_id)
                .await
        }
        .await;
        finish(tx, result).await
    }

    async fn register_client(
        &self,
        client: &OAuthClientRow,
    ) -> Result<StoredOAuthClient, StoreError> {
        let o = self.oauth_names()?;
        let mut tx = self.begin().await?;
        let query = format!(
            "INSERT INTO {} ({}, {}, {}, {}, {}, {}) VALUES (?, ?, ?, ?, ?, ?)",
            o.client, o.c_client_id, o.c_kind, o.c_name, o.c_uri, o.c_redirect_uris, o.c_created_at,
        );
        let result = async {
            tx.run(
                &self.sql(&query),
                &[
                    client.client_id.as_str().into(),
                    OAuthClientKind::Registered.as_str().into(),
                    client.name.as_str().into(),
                    Self::optional_text_arg(client.uri.as_deref()),
                    self.permissions_arg(&client.redirect_uris),
                    self.time_arg(client.at),
                ],
            )
            .await?;
            self.client_where_in(&mut tx, o, &o.c_client_id, &client.client_id)
                .await
        }
        .await;
        finish(tx, result).await
    }

    async fn touch_client(&self, id: &str, at: SystemTime) -> Result<(), StoreError> {
        let o = self.oauth_names()?;
        let key = self.session_key(id)?;
        let query = format!(
            "UPDATE {} SET {} = ? WHERE {} = ?",
            o.client, o.c_last_used_at, o.c_id
        );
        self.direct()
            .run(&self.sql(&query), &[self.time_arg(at), key.into()])
            .await
            .map(drop)
    }

    async fn prune_registered_clients(
        &self,
        unused_before: SystemTime,
        now: SystemTime,
    ) -> Result<u64, StoreError> {
        let o = self.oauth_names()?;
        let query = format!(
            "DELETE FROM {} WHERE {} = 'registered' AND COALESCE({}, {}) < ? \
             AND NOT EXISTS (SELECT 1 FROM {} WHERE {}.{} = {}.{} AND {}.{} IS NULL AND {}.{} > ?)",
            o.client,
            o.c_kind,
            o.c_last_used_at,
            o.c_created_at,
            o.grant,
            o.grant,
            o.g_client,
            o.client,
            o.c_id,
            o.grant,
            o.g_revoked_at,
            o.grant,
            o.g_expires_at
        );
        self.direct()
            .run(
                &self.sql(&query),
                &[self.time_arg(unused_before), self.time_arg(now)],
            )
            .await
    }

    async fn prune_ended(&self, ended_before: SystemTime) -> Result<(), StoreError> {
        let o = self.oauth_names()?;
        let mut tx = self.begin().await?;
        let del_codes = format!("DELETE FROM {} WHERE {} < ?", o.code, o.k_expires_at);
        let del_tokens = format!("DELETE FROM {} WHERE {} < ?", o.token, o.t_expires_at);
        let result = async {
            tx.run(&self.sql(&del_codes), &[self.time_arg(ended_before)])
                .await?;
            tx.run(&self.sql(&del_tokens), &[self.time_arg(ended_before)])
                .await?;
            Ok(())
        }
        .await;
        finish(tx, result).await
    }

    async fn create_request(
        &self,
        request: &NewOAuthRequest,
    ) -> Result<StoredOAuthRequest, StoreError> {
        let o = self.oauth_names()?;
        let client = self.session_key(&request.client_id)?;
        let query = format!(
            "INSERT INTO {} ({}, {}, {}, {}, {}, {}, {}, {}, {}) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING {}",
            o.code,
            o.k_client,
            o.k_redirect_uri,
            o.k_code_challenge,
            o.k_state,
            o.k_scope,
            o.k_resource,
            o.k_nonce,
            o.k_created_at,
            o.k_expires_at,
            o.k_id,
        );
        let inserted = self
            .direct()
            .rows(
                &self.sql(&query),
                &[
                    client.into(),
                    request.redirect_uri.as_str().into(),
                    request.code_challenge.as_str().into(),
                    Self::optional_text_arg(request.state.as_deref()),
                    Self::optional_text_arg(request.scope.as_deref()),
                    request.resource.as_str().into(),
                    request.nonce.as_str().into(),
                    self.time_arg(request.created_at),
                    self.time_arg(request.expires_at),
                ],
            )
            .await?;
        let id = text(inserted.first().ok_or(StoreError::NotFound)?, 0)?;
        self.request_where_in(&mut self.direct(), o, &o.k_id, &id)
            .await
    }

    async fn get_request(&self, id: &str) -> Result<StoredOAuthRequest, StoreError> {
        let o = self.oauth_names()?;
        let key = self.session_key(id)?;
        self.request_where_in(&mut self.direct(), o, &o.k_id, &key)
            .await
    }

    async fn approve_request(
        &self,
        id: &str,
        approval: &OAuthApproval,
        now: SystemTime,
    ) -> Result<StoredOAuthGrant, StoreError> {
        let o = self.oauth_names()?;
        let key = self.session_key(id)?;
        let user = self.user_key(&approval.user_id)?;
        let mut tx = self.begin().await?;
        let result = self
            .approve_request_in(&mut tx, o, &key, &user, approval, now)
            .await;
        finish(tx, result).await
    }

    async fn delete_request(&self, id: &str) -> Result<(), StoreError> {
        let o = self.oauth_names()?;
        let key = self.session_key(id)?;
        let query = format!(
            "DELETE FROM {} WHERE {} = ? AND {} IS NULL",
            o.code, o.k_id, o.k_code_hash
        );
        let changed = self.direct().run(&self.sql(&query), &[key.into()]).await?;
        if changed == 0 {
            return Err(StoreError::NotFound);
        }
        Ok(())
    }

    async fn find_code(&self, code_hash: &str) -> Result<StoredOAuthRequest, StoreError> {
        let o = self.oauth_names()?;
        self.request_where_in(&mut self.direct(), o, &o.k_code_hash, code_hash)
            .await
    }

    async fn redeem_code(
        &self,
        code_hash: &str,
        at: SystemTime,
    ) -> Result<RedeemedCode, StoreError> {
        let o = self.oauth_names()?;
        let mut tx = self.begin().await?;
        let update = format!(
            "UPDATE {} SET {} = ? WHERE {} = ? AND {} IS NULL",
            o.code, o.k_used_at, o.k_code_hash, o.k_used_at
        );
        let result = async {
            let changed = tx
                .run(&self.sql(&update), &[self.time_arg(at), code_hash.into()])
                .await?;
            let request = self
                .request_where_in(&mut tx, o, &o.k_code_hash, code_hash)
                .await?;
            Ok(RedeemedCode {
                request,
                replay: changed == 0,
            })
        }
        .await;
        finish(tx, result).await
    }

    async fn create_tokens(
        &self,
        grant_id: &str,
        tokens: &[NewOAuthToken],
    ) -> Result<(), StoreError> {
        let o = self.oauth_names()?;
        let key = self.session_key(grant_id)?;
        let mut tx = self.begin().await?;
        let insert = format!(
            "INSERT INTO {} ({}, {}, {}, {}, {}) VALUES (?, ?, ?, ?, ?)",
            o.token, o.t_grant, o.t_kind, o.t_token_hash, o.t_created_at, o.t_expires_at
        );
        let sql = self.sql(&insert);
        let result = async {
            for tok in tokens {
                tx.run(
                    &sql,
                    &[
                        key.as_str().into(),
                        tok.kind.as_str().into(),
                        tok.token_hash.as_str().into(),
                        self.time_arg(tok.created_at),
                        self.time_arg(tok.expires_at),
                    ],
                )
                .await?;
            }
            Ok(())
        }
        .await;
        finish(tx, result).await
    }

    async fn find_token(&self, token_hash: &str) -> Result<OAuthTokenRecord, StoreError> {
        let o = self.oauth_names()?;
        let n = &self.t;
        let query = format!(
            "SELECT tok.{}, tok.{}, tok.{}, tok.{}, tok.{}, tok.{}, {}, \
             u.{}, u.{}, c.{}, c.{} \
             FROM {} tok JOIN {} g ON g.{} = tok.{} JOIN {} u ON u.{} = g.{} \
             LEFT JOIN {} c ON c.{} = g.{} WHERE tok.{} = ?",
            o.t_id,
            o.t_kind,
            o.t_created_at,
            o.t_expires_at,
            o.t_used_at,
            o.t_revoked_at,
            Self::grant_columns(o, "g"),
            n.user_login,
            n.user_name,
            n.disabled,
            n.pending,
            o.token,
            o.grant,
            o.g_id,
            o.t_grant,
            n.user,
            n.user_key,
            o.g_user,
            n.credential,
            n.credential_user,
            o.g_user,
            o.t_token_hash,
        );
        let rows = self
            .direct()
            .rows(&self.sql(&query), &[token_hash.into()])
            .await?;
        let row = rows.first().ok_or(StoreError::NotFound)?;
        let grant = self.scan_grant(row, 6)?;
        let kind = match text(row, 1)?.as_str() {
            "refresh" => OAuthTokenKind::Refresh,
            _ => OAuthTokenKind::Access,
        };
        let token = StoredOAuthToken {
            id: self.session_key.to_wire(&text(row, 0)?),
            grant_id: grant.id.clone(),
            kind,
            created_at: time(row, 2)?,
            expires_at: time(row, 3)?,
            used_at: optional_time(row, 4)?,
            revoked_at: optional_time(row, 5)?,
        };
        let user = User {
            id: grant.user_id.clone(),
            login: text(row, 15)?,
            name: text(row, 16)?,
            disabled: !matches!(row.get(17), None | Some(SqlValue::Null)),
            pending: !matches!(row.get(18), None | Some(SqlValue::Null)),
            roles: Vec::new(),
        };
        Ok(OAuthTokenRecord { token, grant, user })
    }

    async fn use_refresh_token(&self, token_id: &str, at: SystemTime) -> Result<bool, StoreError> {
        let o = self.oauth_names()?;
        let key = self.session_key(token_id)?;
        let query = format!(
            "UPDATE {} SET {} = ? WHERE {} = ? AND {} = 'refresh' AND {} IS NULL AND {} IS NULL",
            o.token, o.t_used_at, o.t_id, o.t_kind, o.t_used_at, o.t_revoked_at
        );
        let changed = self
            .direct()
            .run(&self.sql(&query), &[self.time_arg(at), key.into()])
            .await?;
        Ok(changed == 1)
    }

    async fn revoke_token(&self, token_id: &str, at: SystemTime) -> Result<(), StoreError> {
        let o = self.oauth_names()?;
        let key = self.session_key(token_id)?;
        let query = format!(
            "UPDATE {} SET {} = ? WHERE {} = ? AND {} IS NULL",
            o.token, o.t_revoked_at, o.t_id, o.t_revoked_at
        );
        self.direct()
            .run(&self.sql(&query), &[self.time_arg(at), key.into()])
            .await
            .map(drop)
    }

    async fn get_grant(&self, id: &str) -> Result<StoredOAuthGrant, StoreError> {
        let o = self.oauth_names()?;
        let key = self.session_key(id)?;
        self.grant_where_in(&mut self.direct(), o, &key).await
    }

    async fn list_grants(
        &self,
        user_id: &str,
        now: SystemTime,
    ) -> Result<Vec<OAuthGrantRecord>, StoreError> {
        let o = self.oauth_names()?;
        let user = self.user_key(user_id)?;
        let query = format!(
            "SELECT {}, {} FROM {} g JOIN {} c ON c.{} = g.{} \
             WHERE g.{} = ? AND g.{} IS NULL AND g.{} > ? ORDER BY g.{} DESC, g.{} DESC",
            Self::grant_columns(o, "g"),
            Self::client_columns(o, "c"),
            o.grant,
            o.client,
            o.c_id,
            o.g_client,
            o.g_user,
            o.g_revoked_at,
            o.g_expires_at,
            o.g_created_at,
            o.g_id,
        );
        let rows = self
            .direct()
            .rows(&self.sql(&query), &[user.into(), self.time_arg(now)])
            .await?;
        let mut out = Vec::with_capacity(rows.len());
        for row in &rows {
            out.push(OAuthGrantRecord {
                grant: self.scan_grant(row, 0)?,
                client: self.scan_client(row, 9)?,
            });
        }
        Ok(out)
    }

    async fn revoke_grant(
        &self,
        grant_id: &str,
        at: SystemTime,
        user_id: Option<&str>,
    ) -> Result<(), StoreError> {
        let o = self.oauth_names()?;
        let key = self.session_key(grant_id)?;
        let user = match user_id {
            Some(uid) => Some(self.user_key(uid)?),
            None => None,
        };
        let mut tx = self.begin().await?;
        let result = self
            .revoke_grant_in(&mut tx, o, &key, at, user.as_deref())
            .await;
        finish(tx, result).await
    }

    async fn touch_grant(
        &self,
        grant_id: &str,
        at: SystemTime,
        stale_before: SystemTime,
    ) -> Result<(), StoreError> {
        let o = self.oauth_names()?;
        let key = self.session_key(grant_id)?;
        let query = format!(
            "UPDATE {} SET {} = ? WHERE {} = ? AND ({} IS NULL OR {} < ?)",
            o.grant, o.g_last_used_at, o.g_id, o.g_last_used_at, o.g_last_used_at
        );
        self.direct()
            .run(
                &self.sql(&query),
                &[self.time_arg(at), key.into(), self.time_arg(stale_before)],
            )
            .await
            .map(drop)
    }
}
