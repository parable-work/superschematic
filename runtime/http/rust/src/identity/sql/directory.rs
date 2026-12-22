//! SQL implementation of [`DirectoryStore`] on [`SqlStore`] for Postgres and
//! SQLite (#1323), matching the TypeScript `SqlDirectoryStore` statement for
//! statement.
//!
//! It reads and writes no user but the directory's: one an administrator
//! made is only ever given a row when the caller links them. It writes a
//! user's login, name, `disabledAt` and those rows, and never a password, a
//! pending approval, a role or another issuer's row. A user who leaves the
//! directory is disabled and keeps their row, marked removed, so the same
//! subject coming back is the same user.
//!
//! The directory's disable stands beside an administrator's:
//! `deactivatedAt` equals the credential's `disabledAt` while the directory
//! is who disabled the user, and only then does the directory enable them
//! again.
//!
//! The database's triggers refuse any write of a directory's team, or of its
//! members, outside a transaction in which the `DirectorySync` table holds a
//! row, which each write here puts in first and takes out last.

use std::collections::HashSet;
use std::time::SystemTime;

use async_trait::async_trait;

use super::{
    finish, is_unique_violation, optional_text, optional_time, text, time, ClientError, Dialect,
    Run, SqlStore, SqlValue,
};
use crate::identity::descriptor::{quote, Descriptor};
use crate::identity::directory_store::{
    DirectoryList, DirectoryMember, DirectoryMemberKind, DirectoryPage, DirectoryStore,
    DirectoryTeam, DirectoryTeamChange, DirectoryTeamFilter, DirectoryUser, DirectoryUserChange,
    DirectoryUserFilter, DirectoryWrite, NewDirectoryTeam, NewDirectoryUser,
};
use crate::identity::scalars::{parse_uuid, uuid_to_base62};
use crate::identity::store::StoreError;

/// The quoted names of the directory's columns and tables.
pub(super) struct DirectoryNames {
    external_id: String,
    deactivated_at: String,
    pub(super) removed_at: String,
    teams: Option<TeamNames>,
}

struct TeamNames {
    name_scalar: String,
    team: String,
    key: String,
    name: String,
    external_id: String,
    synced_at: String,
    member: String,
    member_team: String,
    member_member: String,
    member_created_at: String,
    member_synced_at: String,
    sync: String,
    sync_id: String,
    sync_started_at: String,
}

impl DirectoryNames {
    /// The names of a descriptor whose external identities an issuer's
    /// directory keeps, `None` for any other.
    pub(super) fn from_descriptor(descriptor: &Descriptor) -> Option<Self> {
        let x = &descriptor.external_identity.as_ref()?.columns;
        Some(Self {
            external_id: quote(&x.id),
            deactivated_at: quote(x.deactivated_at.as_deref()?),
            removed_at: quote(x.removed_at.as_deref()?),
            teams: descriptor.directory.as_ref().map(|d| {
                let (t, m, s) = (&d.team, &d.team_member, &d.sync);
                TeamNames {
                    name_scalar: t.name_scalar.clone(),
                    team: quote(&t.table),
                    key: quote(&t.columns.key),
                    name: quote(&t.columns.name),
                    external_id: quote(&t.columns.external_id),
                    synced_at: quote(&t.columns.synced_at),
                    member: quote(&m.table),
                    member_team: quote(&m.columns.team),
                    member_member: quote(&m.columns.member),
                    member_created_at: quote(&m.columns.created_at),
                    member_synced_at: quote(&m.columns.synced_at),
                    sync: quote(&s.table),
                    sync_id: quote(&s.columns.id),
                    sync_started_at: quote(&s.columns.started_at),
                }
            }),
        })
    }
}

/// Which constraint of a Postgres or SQLite error refused a row, if one.
#[derive(Clone, Copy, PartialEq, Eq)]
enum Refusal {
    Unique,
    Check,
    Foreign,
}

fn refusal_of(err: &StoreError) -> Option<Refusal> {
    let StoreError::Database(source) = err else {
        return None;
    };
    if is_unique_violation(source.as_ref()) {
        return Some(Refusal::Unique);
    }
    match source.downcast_ref::<ClientError>()?.code.as_deref()? {
        "23514" | "22001" | "275" => Some(Refusal::Check),
        "23503" | "23001" | "787" => Some(Refusal::Foreign),
        _ => None,
    }
}

/// Turns what the database refused of a user's or a team's row into the
/// store's refusal: a taken name, a value its column's rules refuse, a team
/// another row holds.
fn checked<T>(team: bool, answer: Result<T, StoreError>) -> Result<T, StoreError> {
    answer.map_err(|err| match refusal_of(&err) {
        Some(Refusal::Check) => StoreError::InvalidName {
            scalar: String::new(),
            reason: format!(
                "the {}'s name breaks a rule of its column",
                if team { "team" } else { "user" }
            ),
        },
        Some(Refusal::Unique) if team => StoreError::TeamTaken("a team has the name"),
        Some(Refusal::Foreign) if team => StoreError::TeamInUse,
        _ => err,
    })
}

fn json_of(keys: &[String]) -> SqlValue {
    SqlValue::Text(serde_json::Value::from(keys.to_vec()).to_string())
}

fn team_key(id: &str) -> Result<String, StoreError> {
    parse_uuid(id)
        .map(|uuid| uuid.hyphenated().to_string())
        .ok_or(StoreError::NotFound)
}

fn wire(key: &str) -> String {
    parse_uuid(key).map_or_else(|| key.to_owned(), uuid_to_base62)
}

/// Runs `$body`, which may use the transaction `$tx`, in a transaction, and
/// once more when it lost a race to another write, so that its reads name
/// the conflict.
macro_rules! transact {
    ($store:expr, $tx:ident, $body:expr) => {{
        let mut tries = 0;
        loop {
            let mut $tx = $store.begin().await?;
            let result = async { $body }.await;
            let result = finish($tx, result).await;
            tries += 1;
            match result {
                Err(err) if tries == 1 && refusal_of(&err) == Some(Refusal::Unique) => {}
                other => break other,
            }
        }
    }};
}

impl SqlStore {
    fn directory_names(&self) -> Result<&DirectoryNames, StoreError> {
        self.directory
            .as_ref()
            .ok_or(StoreError::NoExternalIdentities)
    }

    fn team_names(&self) -> Result<&TeamNames, StoreError> {
        self.directory_names()?
            .teams
            .as_ref()
            .ok_or(StoreError::NoDirectoryTeams)
    }

    /// The end of a read whose row the writes after it depend on, which on
    /// Postgres holds the row until they commit.
    fn lock_of(&self, of: &str) -> String {
        match self.dialect {
            Dialect::Postgres => format!(" FOR UPDATE OF {of}"),
            Dialect::Sqlite => String::new(),
        }
    }

    /// The rows of a JSON array of ids a parameter holds, as `e(id)`.
    fn ids_of(&self) -> &'static str {
        match self.dialect {
            Dialect::Postgres => {
                "(SELECT CAST(value AS uuid) AS id FROM json_array_elements_text(CAST(CAST(? AS text) AS json)))"
            }
            Dialect::Sqlite => "(SELECT value AS id FROM json_each(?))",
        }
    }

    // Users.

    fn directory_user_from(&self, d: &DirectoryNames) -> String {
        let t = &self.t;
        format!(
            "FROM {external} x JOIN {user} u ON u.{user_key} = x.{external_user} \
             LEFT JOIN {credential} c ON c.{credential_user} = u.{user_key} \
             WHERE x.{issuer} = ? AND x.{removed} IS NULL",
            external = t.external,
            user = t.user,
            user_key = t.user_key,
            external_user = t.external_user,
            credential = t.credential,
            credential_user = t.credential_user,
            issuer = t.external_issuer,
            removed = d.removed_at,
        )
    }

    /// Selects a user of the directory's; its first argument is the issuer.
    fn directory_user_select(&self, d: &DirectoryNames) -> String {
        let t = &self.t;
        format!(
            "SELECT u.{}, x.{}, u.{}, u.{}, c.{}, x.{} {}",
            t.user_key,
            t.external_subject,
            t.user_login,
            t.user_name,
            t.disabled,
            t.external_created_at,
            self.directory_user_from(d)
        )
    }

    fn scan_directory_user(&self, row: &[SqlValue]) -> Result<DirectoryUser, StoreError> {
        Ok(DirectoryUser {
            id: self.user_key.to_wire(&text(row, 0)?),
            subject: text(row, 1)?,
            login: text(row, 2)?,
            name: text(row, 3)?,
            active: optional_time(row, 4)?.is_none(),
            created_at: time(row, 5)?,
        })
    }

    /// Reads a user of the directory's by their database key, their
    /// identity's row held for the writes that follow with `lock`.
    async fn directory_user_in(
        &self,
        q: &mut dyn Run,
        issuer: &str,
        key: &str,
        lock: bool,
    ) -> Result<DirectoryUser, StoreError> {
        let d = self.directory_names()?;
        let query = format!(
            "{} AND x.{} = ?{}",
            self.directory_user_select(d),
            self.t.external_user,
            if lock {
                self.lock_of("x")
            } else {
                String::new()
            }
        );
        let rows = q
            .rows(&self.sql(&query), &[issuer.into(), key.into()])
            .await?;
        self.scan_directory_user(rows.first().ok_or(StoreError::NotFound)?)
    }

    /// Makes a user inactive as the directory says, which leaves an
    /// administrator's disable as it is.
    async fn deactivate_in(
        &self,
        q: &mut dyn Run,
        issuer: &str,
        key: &str,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let (t, d) = (&self.t, self.directory_names()?);
        // First, while the credential still says whether someone else
        // disabled them, whose disable is not the directory's to end.
        let mark = format!(
            "UPDATE {} SET {} = ? WHERE {} = ? AND {} = ? \
             AND NOT EXISTS (SELECT 1 FROM {} c WHERE c.{} = ? AND c.{} IS NOT NULL)",
            t.external,
            d.deactivated_at,
            t.external_user,
            t.external_issuer,
            t.credential,
            t.credential_user,
            t.disabled
        );
        q.run(
            &self.sql(&mark),
            &[self.time_arg(at), key.into(), issuer.into(), key.into()],
        )
        .await?;
        // A user without a credential gets one with no password, which
        // matches none.
        let disable = format!(
            "INSERT INTO {} AS c ({}, {}, {}, {disabled}) VALUES (?, '', ?, ?) \
             ON CONFLICT ({}) DO UPDATE SET {disabled} = COALESCE(c.{disabled}, excluded.{disabled})",
            t.credential,
            t.credential_user,
            t.password_hash,
            t.password_changed_at,
            t.credential_user,
            disabled = t.disabled,
        );
        q.run(
            &self.sql(&disable),
            &[key.into(), self.time_arg(at), self.time_arg(at)],
        )
        .await?;
        self.revoke_user_sessions_in(q, key, None, at).await?;
        self.revoke_user_api_keys_in(q, key, at).await?;
        self.revoke_user_oauth_grants_in(q, key, at).await
    }

    /// Makes a user active, which ends the directory's own disable alone.
    async fn activate_in(
        &self,
        q: &mut dyn Run,
        issuer: &str,
        key: &str,
    ) -> Result<(), StoreError> {
        let (t, d) = (&self.t, self.directory_names()?);
        let enable = format!(
            "UPDATE {} SET {} = NULL WHERE {} = ? AND {} = \
             (SELECT x.{} FROM {} x WHERE x.{} = ? AND x.{} = ?)",
            t.credential,
            t.disabled,
            t.credential_user,
            t.disabled,
            d.deactivated_at,
            t.external,
            t.external_user,
            t.external_issuer
        );
        q.run(&self.sql(&enable), &[key.into(), key.into(), issuer.into()])
            .await?;
        let mark = format!(
            "UPDATE {} SET {} = NULL WHERE {} = ? AND {} = ?",
            t.external, d.deactivated_at, t.external_user, t.external_issuer
        );
        q.run(&self.sql(&mark), &[key.into(), issuer.into()])
            .await
            .map(drop)
    }

    /// What a name the directory gives is written as: the login for none.
    fn directory_name(&self, name: &str, login: &str) -> Result<String, StoreError> {
        if name.trim().is_empty() {
            Ok(login.to_owned())
        } else {
            self.parse_name(name)
        }
    }

    /// Writes what the directory changes of the user with the database key
    /// `key`, who has the login and name `held`.
    async fn rewrite_in(
        &self,
        q: &mut dyn Run,
        issuer: &str,
        key: &str,
        held: (&str, &str),
        change: &DirectoryUserChange,
        how: DirectoryWrite,
    ) -> Result<(), StoreError> {
        let t = &self.t;
        let mut login = held.0.to_owned();
        if let Some(new) = &change.login {
            let parsed = self.parse_new_login(new)?;
            if parsed != login {
                self.change_login_in(q, key, &parsed, how.identity_trust, how.at)
                    .await?;
                login = parsed;
            }
        }
        if let Some(name) = change.name.as_ref().filter(|_| !self.name_is_login) {
            let name = self.directory_name(name, &login)?;
            if name != held.1 {
                let query = format!(
                    "UPDATE {} SET {} = ? WHERE {} = ?",
                    t.user, t.user_name, t.user_key
                );
                q.run(&self.sql(&query), &[name.into(), key.into()]).await?;
            }
        }
        match change.active {
            Some(true) => self.activate_in(q, issuer, key).await,
            Some(false) => self.deactivate_in(q, issuer, key, how.at).await,
            None => Ok(()),
        }
    }

    async fn create_directory_user_in(
        &self,
        q: &mut dyn Run,
        user: &NewDirectoryUser,
        how: DirectoryWrite,
    ) -> Result<DirectoryUser, StoreError> {
        let (t, d) = (&self.t, self.directory_names()?);
        let (issuer, subject) = (&*user.external.issuer, &*user.external.subject);
        let login = self.parse_new_login(&user.login)?;
        let by_subject = format!(
            "SELECT u.{}, u.{}, u.{}, x.{} FROM {} x JOIN {} u ON u.{} = x.{} WHERE x.{} = ? AND x.{} = ?{}",
            t.user_key,
            t.user_login,
            t.user_name,
            d.removed_at,
            t.external,
            t.user,
            t.user_key,
            t.external_user,
            t.external_issuer,
            t.external_subject,
            self.lock_of("x")
        );
        let found = q
            .rows(&self.sql(&by_subject), &[issuer.into(), subject.into()])
            .await?;
        if let Some(row) = found.first() {
            if optional_time(row, 3)?.is_none() {
                return Err(StoreError::ExternalIdentityTaken);
            }
            let (key, old_login, old_name) = (text(row, 0)?, text(row, 1)?, text(row, 2)?);
            let change = DirectoryUserChange {
                subject: None,
                login: Some(user.login.clone()),
                name: Some(user.name.clone()),
                active: Some(user.active),
            };
            self.rewrite_in(q, issuer, &key, (&old_login, &old_name), &change, how)
                .await?;
            let back = format!(
                "UPDATE {} SET {} = NULL WHERE {} = ? AND {} = ?",
                t.external, d.removed_at, t.external_user, t.external_issuer
            );
            q.run(&self.sql(&back), &[key.as_str().into(), issuer.into()])
                .await?;
            return self.directory_user_in(q, issuer, &key, false).await;
        }

        let by_login = format!(
            "SELECT u.{}, u.{}, u.{}, (SELECT count(*) FROM {} x WHERE x.{} = u.{} AND x.{} = ?) FROM {} u WHERE u.{} = ?{}",
            t.user_key,
            t.user_login,
            t.user_name,
            t.external,
            t.external_user,
            t.user_key,
            t.external_issuer,
            t.user,
            t.user_login,
            self.lock_of("u")
        );
        let found = q
            .rows(
                &self.sql(&by_login),
                &[issuer.into(), login.as_str().into()],
            )
            .await?;
        if let Some(row) = found.first() {
            if !how.link || row.get(3) != Some(&SqlValue::Int(0)) {
                return Err(StoreError::LoginTaken);
            }
            let (key, old_login, old_name) = (text(row, 0)?, text(row, 1)?, text(row, 2)?);
            self.insert_directory_identity_in(q, &key, user, how.at)
                .await?;
            let change = DirectoryUserChange {
                name: Some(user.name.clone()),
                active: Some(user.active),
                ..DirectoryUserChange::default()
            };
            self.rewrite_in(q, issuer, &key, (&old_login, &old_name), &change, how)
                .await?;
            return self.directory_user_in(q, issuer, &key, false).await;
        }

        let name = self.directory_name(&user.name, &login)?;
        let key = self
            .create_user_in(q, &login, &name, "", how.at, false)
            .await?;
        self.insert_directory_identity_in(q, &key, user, how.at)
            .await?;
        self.write_login_identity_in(q, &key, &login, how.identity_trust, how.at)
            .await?;
        if !user.active {
            self.deactivate_in(q, issuer, &key, how.at).await?;
        }
        self.directory_user_in(q, issuer, &key, false).await
    }

    async fn insert_directory_identity_in(
        &self,
        q: &mut dyn Run,
        key: &str,
        user: &NewDirectoryUser,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let t = &self.t;
        let query = format!(
            "INSERT INTO {} ({}, {}, {}, {}) VALUES (?, ?, ?, ?)",
            t.external,
            t.external_user,
            t.external_issuer,
            t.external_subject,
            t.external_created_at
        );
        q.run(
            &self.sql(&query),
            &[
                key.into(),
                user.external.issuer.as_str().into(),
                user.external.subject.as_str().into(),
                self.time_arg(at),
            ],
        )
        .await
        .map(drop)
    }

    async fn update_directory_user_in(
        &self,
        q: &mut dyn Run,
        issuer: &str,
        key: &str,
        change: &DirectoryUserChange,
        how: DirectoryWrite,
    ) -> Result<DirectoryUser, StoreError> {
        let t = &self.t;
        let held = self.directory_user_in(q, issuer, key, true).await?;
        if let Some(subject) = change.subject.as_ref().filter(|s| **s != held.subject) {
            let taken = format!(
                "SELECT 1 FROM {} WHERE {} = ? AND {} = ?",
                t.external, t.external_issuer, t.external_subject
            );
            if !q
                .rows(&self.sql(&taken), &[issuer.into(), subject.as_str().into()])
                .await?
                .is_empty()
            {
                return Err(StoreError::ExternalIdentityTaken);
            }
            let query = format!(
                "UPDATE {} SET {} = ? WHERE {} = ? AND {} = ?",
                t.external, t.external_subject, t.external_user, t.external_issuer
            );
            q.run(
                &self.sql(&query),
                &[subject.as_str().into(), key.into(), issuer.into()],
            )
            .await?;
        }
        self.rewrite_in(q, issuer, key, (&held.login, &held.name), change, how)
            .await?;
        self.directory_user_in(q, issuer, key, false).await
    }

    async fn remove_directory_user_in(
        &self,
        q: &mut dyn Run,
        issuer: &str,
        key: &str,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let (t, d) = (&self.t, self.directory_names()?);
        self.directory_user_in(q, issuer, key, true).await?;
        self.deactivate_in(q, issuer, key, at).await?;
        let query = format!(
            "UPDATE {} SET {} = ? WHERE {} = ? AND {} = ?",
            t.external, d.removed_at, t.external_user, t.external_issuer
        );
        q.run(
            &self.sql(&query),
            &[self.time_arg(at), key.into(), issuer.into()],
        )
        .await?;
        let Some(m) = &d.teams else {
            return Ok(());
        };
        let of_theirs = format!(
            "FROM {} WHERE {} = ? AND {} IS NOT NULL",
            m.member, m.member_member, m.member_synced_at
        );
        let held = q
            .rows(
                &self.sql(&format!("SELECT 1 {of_theirs} LIMIT 1")),
                &[key.into()],
            )
            .await?;
        if held.is_empty() {
            return Ok(());
        }
        let sync = self.start_sync_in(q, m, at).await?;
        q.run(&self.sql(&format!("DELETE {of_theirs}")), &[key.into()])
            .await?;
        self.end_sync_in(q, m, &sync).await
    }

    // Teams.

    /// Writes the `DirectorySync` row, which is what lets the statements up
    /// to [`SqlStore::end_sync_in`] write the directory's rows.
    async fn start_sync_in(
        &self,
        q: &mut dyn Run,
        m: &TeamNames,
        at: SystemTime,
    ) -> Result<String, StoreError> {
        let id = uuid::Uuid::new_v4().hyphenated().to_string();
        let query = format!(
            "INSERT INTO {} ({}, {}) VALUES (?, ?)",
            m.sync, m.sync_id, m.sync_started_at
        );
        q.run(&self.sql(&query), &[id.as_str().into(), self.time_arg(at)])
            .await?;
        Ok(id)
    }

    async fn end_sync_in(
        &self,
        q: &mut dyn Run,
        m: &TeamNames,
        id: &str,
    ) -> Result<(), StoreError> {
        let query = format!("DELETE FROM {} WHERE {} = ?", m.sync, m.sync_id);
        q.run(&self.sql(&query), &[id.into()]).await.map(drop)
    }

    fn parse_team_name(&self, m: &TeamNames, name: &str) -> Result<String, StoreError> {
        if name.trim().is_empty() {
            return Err(StoreError::InvalidName {
                scalar: String::new(),
                reason: "the team has no name".to_owned(),
            });
        }
        match self.scalars.parse(&m.name_scalar, name) {
            Some(Err(reason)) => Err(StoreError::InvalidName {
                scalar: m.name_scalar.clone(),
                reason,
            }),
            Some(Ok(parsed)) => Ok(parsed),
            None => Ok(name.to_owned()),
        }
    }

    fn directory_team_select(m: &TeamNames) -> String {
        format!(
            "SELECT t.{}, t.{}, t.{} FROM {} t WHERE t.{} IS NOT NULL",
            m.key, m.name, m.external_id, m.team, m.synced_at
        )
    }

    /// The teams `rows` hold, with their members when `members` is set.
    async fn directory_teams_of(
        &self,
        q: &mut dyn Run,
        rows: &[Vec<SqlValue>],
        members: bool,
    ) -> Result<Vec<DirectoryTeam>, StoreError> {
        let m = self.team_names()?;
        let mut keys = Vec::with_capacity(rows.len());
        let mut teams = Vec::with_capacity(rows.len());
        for row in rows {
            let key = text(row, 0)?;
            teams.push(DirectoryTeam {
                id: wire(&key),
                name: text(row, 1)?,
                external_id: optional_text(row, 2)?,
                members: Vec::new(),
            });
            keys.push(key);
        }
        if !members || keys.is_empty() {
            return Ok(teams);
        }
        let query = format!(
            "SELECT m.{team}, m.{member}, CASE WHEN n.{key} IS NULL THEN 'user' ELSE 'team' END \
             FROM {members} m LEFT JOIN {teams} n ON n.{key} = m.{member} \
             WHERE m.{team} IN (SELECT e.id FROM {ids} e) ORDER BY m.{created}, m.{member}",
            team = m.member_team,
            member = m.member_member,
            key = m.key,
            members = m.member,
            teams = m.team,
            ids = self.ids_of(),
            created = m.member_created_at,
        );
        for row in q.rows(&self.sql(&query), &[json_of(&keys)]).await? {
            let (team, member) = (text(&row, 0)?, text(&row, 1)?);
            let (id, kind) = if text(&row, 2)? == "team" {
                (wire(&member), DirectoryMemberKind::Team)
            } else {
                (self.user_key.to_wire(&member), DirectoryMemberKind::User)
            };
            if let Some(i) = keys.iter().position(|key| *key == team) {
                teams[i].members.push(DirectoryMember { id, kind });
            }
        }
        Ok(teams)
    }

    async fn directory_team_in(
        &self,
        q: &mut dyn Run,
        key: &str,
    ) -> Result<DirectoryTeam, StoreError> {
        let m = self.team_names()?;
        let query = format!("{} AND t.{} = ?", Self::directory_team_select(m), m.key);
        let rows = q.rows(&self.sql(&query), &[key.into()]).await?;
        self.directory_teams_of(q, &rows, true)
            .await?
            .pop()
            .ok_or(StoreError::NotFound)
    }

    /// Reads and holds a team of the directory's: its name and external id.
    async fn hold_directory_team_in(
        &self,
        q: &mut dyn Run,
        m: &TeamNames,
        key: &str,
    ) -> Result<(String, Option<String>), StoreError> {
        let query = format!(
            "{} AND t.{} = ?{}",
            Self::directory_team_select(m),
            m.key,
            self.lock_of("t")
        );
        let rows = q.rows(&self.sql(&query), &[key.into()]).await?;
        let row = rows.first().ok_or(StoreError::NotFound)?;
        Ok((text(row, 1)?, optional_text(row, 2)?))
    }

    /// The database keys of `ids`, each once: every one a user of the
    /// directory's, or a team of its own that is not `team`.
    async fn member_keys_in<'a>(
        &self,
        q: &mut dyn Run,
        m: &TeamNames,
        issuer: &str,
        ids: impl Iterator<Item = &'a String> + Send,
        team: &str,
    ) -> Result<Vec<String>, StoreError> {
        let (t, d) = (&self.t, self.directory_names()?);
        let invalid = |id: &str| StoreError::InvalidMember(id.to_owned());
        let mut keys: Vec<String> = Vec::new();
        let mut given: Vec<&String> = Vec::new();
        let mut seen = HashSet::new();
        for id in ids {
            let key = team_key(id).map_err(|_| invalid(id))?;
            if key == team {
                return Err(invalid(id));
            }
            if seen.insert(key.clone()) {
                keys.push(key);
                given.push(id);
            }
        }
        if keys.is_empty() {
            return Ok(keys);
        }
        let query = format!(
            "SELECT e.id FROM {} e \
             WHERE NOT EXISTS (SELECT 1 FROM {} x WHERE x.{} = e.id AND x.{} = ? AND x.{} IS NULL) \
             AND NOT EXISTS (SELECT 1 FROM {} t WHERE t.{} = e.id AND t.{} IS NOT NULL) LIMIT 1",
            self.ids_of(),
            t.external,
            t.external_user,
            t.external_issuer,
            d.removed_at,
            m.team,
            m.key,
            m.synced_at
        );
        let unknown = q
            .rows(&self.sql(&query), &[json_of(&keys), issuer.into()])
            .await?;
        if let Some(row) = unknown.first() {
            let key = text(row, 0)?;
            let id = keys.iter().position(|k| *k == key).map(|i| given[i]);
            return Err(invalid(id.map_or("", String::as_str)));
        }
        Ok(keys)
    }

    /// Inserts the memberships of `team` that `keys` name and it does not
    /// have.
    async fn add_members_in(
        &self,
        q: &mut dyn Run,
        m: &TeamNames,
        team: &str,
        keys: &[String],
        at: SystemTime,
    ) -> Result<(), StoreError> {
        if keys.is_empty() {
            return Ok(());
        }
        let (uuid, time) = match self.dialect {
            Dialect::Postgres => ("CAST(? AS uuid)", "CAST(? AS timestamptz)"),
            Dialect::Sqlite => ("?", "?"),
        };
        let query = format!(
            "INSERT INTO {member} ({of}, {who}, {created}, {synced}) \
             SELECT {uuid}, e.id, {time}, {time} FROM {ids} e \
             WHERE NOT EXISTS (SELECT 1 FROM {member} m WHERE m.{of} = ? AND m.{who} = e.id)",
            member = m.member,
            of = m.member_team,
            who = m.member_member,
            created = m.member_created_at,
            synced = m.member_synced_at,
            ids = self.ids_of(),
        );
        q.run(
            &self.sql(&query),
            &[
                team.into(),
                self.time_arg(at),
                self.time_arg(at),
                json_of(keys),
                team.into(),
            ],
        )
        .await
        .map(drop)
    }

    async fn external_id_free_in(
        &self,
        q: &mut dyn Run,
        m: &TeamNames,
        external_id: Option<&String>,
        team: &str,
    ) -> Result<(), StoreError> {
        let Some(external_id) = external_id else {
            return Ok(());
        };
        let query = format!(
            "SELECT 1 FROM {} WHERE {} = ? AND {} <> ?",
            m.team, m.external_id, m.key
        );
        let taken = q
            .rows(
                &self.sql(&query),
                &[external_id.as_str().into(), team.into()],
            )
            .await?;
        if taken.is_empty() {
            Ok(())
        } else {
            Err(StoreError::TeamTaken("the external id is another team's"))
        }
    }

    async fn create_directory_team_in(
        &self,
        q: &mut dyn Run,
        issuer: &str,
        team: &NewDirectoryTeam,
        at: SystemTime,
    ) -> Result<DirectoryTeam, StoreError> {
        let m = self.team_names()?;
        let name = self.parse_team_name(m, &team.name)?;
        let key = uuid::Uuid::new_v4().hyphenated().to_string();
        self.external_id_free_in(q, m, team.external_id.as_ref(), &key)
            .await?;
        let members = self
            .member_keys_in(q, m, issuer, team.members.iter(), &key)
            .await?;
        let sync = self.start_sync_in(q, m, at).await?;
        let query = format!(
            "INSERT INTO {} ({}, {}, {}, {}) VALUES (?, ?, ?, ?)",
            m.team, m.key, m.name, m.external_id, m.synced_at
        );
        q.run(
            &self.sql(&query),
            &[
                key.as_str().into(),
                name.into(),
                optional(team.external_id.as_ref()),
                self.time_arg(at),
            ],
        )
        .await?;
        self.add_members_in(q, m, &key, &members, at).await?;
        self.end_sync_in(q, m, &sync).await?;
        self.directory_team_in(q, &key).await
    }

    async fn update_directory_team_in(
        &self,
        q: &mut dyn Run,
        issuer: &str,
        key: &str,
        change: &DirectoryTeamChange,
        at: SystemTime,
    ) -> Result<DirectoryTeam, StoreError> {
        let m = self.team_names()?;
        let (held_name, held_external) = self.hold_directory_team_in(q, m, key).await?;
        let external_id = match &change.external_id {
            Some(external_id) => {
                self.external_id_free_in(q, m, external_id.as_ref(), key)
                    .await?;
                external_id.clone()
            }
            None => held_external,
        };
        let name = match &change.name {
            Some(name) => self.parse_team_name(m, name)?,
            None => held_name,
        };
        let members = change.members.clone().unwrap_or_default();
        let removed: HashSet<&String> = members.remove.iter().collect();
        let wanted = members
            .replace
            .iter()
            .flatten()
            .chain(&members.add)
            .filter(|id| !removed.contains(id));
        let wanted = self.member_keys_in(q, m, issuer, wanted, key).await?;

        let sync = self.start_sync_in(q, m, at).await?;
        let query = format!(
            "UPDATE {} SET {} = ?, {} = ?, {} = ? WHERE {} = ?",
            m.team, m.name, m.external_id, m.synced_at, m.key
        );
        q.run(
            &self.sql(&query),
            &[
                name.into(),
                optional(external_id.as_ref()),
                self.time_arg(at),
                key.into(),
            ],
        )
        .await?;
        let delete = if members.replace.is_some() {
            Some(("NOT IN", json_of(&wanted)))
        } else if members.remove.is_empty() {
            None
        } else {
            // An id that is nobody's is no member already.
            let gone: Vec<String> = members
                .remove
                .iter()
                .filter_map(|id| team_key(id).ok())
                .collect();
            Some(("IN", json_of(&gone)))
        };
        if let Some((within, ids)) = delete {
            let query = format!(
                "DELETE FROM {} WHERE {} = ? AND {} {within} (SELECT e.id FROM {} e)",
                m.member,
                m.member_team,
                m.member_member,
                self.ids_of()
            );
            q.run(&self.sql(&query), &[key.into(), ids]).await?;
        }
        self.add_members_in(q, m, key, &wanted, at).await?;
        self.end_sync_in(q, m, &sync).await?;
        self.directory_team_in(q, key).await
    }

    async fn delete_directory_team_in(
        &self,
        q: &mut dyn Run,
        key: &str,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let m = self.team_names()?;
        self.hold_directory_team_in(q, m, key).await?;
        let sync = self.start_sync_in(q, m, at).await?;
        let query = format!("DELETE FROM {} WHERE {} = ?", m.team, m.key);
        q.run(&self.sql(&query), &[key.into()]).await?;
        self.end_sync_in(q, m, &sync).await
    }

    async fn directory_total(&self, from: &str, args: &[SqlValue]) -> Result<i64, StoreError> {
        let query = self.sql(&format!("SELECT count(*) {from}"));
        let rows = self.direct().rows(&query, args).await?;
        match rows.first().and_then(|row| row.first()) {
            Some(SqlValue::Int(total)) => Ok(*total),
            other => Err(StoreError::database(format!("count is {other:?}"))),
        }
    }
}

fn optional(value: Option<&String>) -> SqlValue {
    value.map_or(SqlValue::Null, |value| value.as_str().into())
}

fn nobody<T>() -> DirectoryList<T> {
    DirectoryList {
        total: 0,
        items: Vec::new(),
    }
}

#[async_trait]
impl DirectoryStore for SqlStore {
    async fn list_directory_users(
        &self,
        issuer: &str,
        page: DirectoryPage,
        filter: Option<&DirectoryUserFilter>,
    ) -> Result<DirectoryList<DirectoryUser>, StoreError> {
        let (t, d) = (&self.t, self.directory_names()?);
        let mut args: Vec<SqlValue> = vec![issuer.into()];
        let (wanted, value) = match filter {
            None => (String::new(), None),
            Some(DirectoryUserFilter::Id(id)) => {
                // A value that is no key and no login is nobody's.
                let Ok(key) = self.user_key(id) else {
                    return Ok(nobody());
                };
                (format!(" AND u.{} = ?", t.user_key), Some(key))
            }
            Some(DirectoryUserFilter::Login(login)) => {
                let Ok(login) = self.parse_login(login) else {
                    return Ok(nobody());
                };
                (format!(" AND u.{} = ?", t.user_login), Some(login))
            }
            Some(DirectoryUserFilter::Subject(subject)) => (
                format!(" AND x.{} = ?", t.external_subject),
                Some(subject.clone()),
            ),
            Some(DirectoryUserFilter::Name(name)) => (
                format!(" AND lower(u.{}) = lower(?)", t.user_name),
                Some(name.clone()),
            ),
        };
        args.extend(value.map(SqlValue::from));
        let total = self
            .directory_total(&format!("{}{wanted}", self.directory_user_from(d)), &args)
            .await?;
        if page.limit <= 0 || page.offset >= total {
            return Ok(DirectoryList {
                total,
                items: Vec::new(),
            });
        }
        let query = format!(
            "{}{wanted} ORDER BY x.{}, x.{} LIMIT ? OFFSET ?",
            self.directory_user_select(d),
            t.external_created_at,
            d.external_id
        );
        args.extend([SqlValue::Int(page.limit), SqlValue::Int(page.offset)]);
        let rows = self.direct().rows(&self.sql(&query), &args).await?;
        Ok(DirectoryList {
            total,
            items: rows
                .iter()
                .map(|row| self.scan_directory_user(row))
                .collect::<Result<_, _>>()?,
        })
    }

    async fn get_directory_user(
        &self,
        issuer: &str,
        id: &str,
    ) -> Result<DirectoryUser, StoreError> {
        let key = self.user_key(id)?;
        self.directory_user_in(&mut self.direct(), issuer, &key, false)
            .await
    }

    async fn create_directory_user(
        &self,
        user: &NewDirectoryUser,
        write: DirectoryWrite,
    ) -> Result<DirectoryUser, StoreError> {
        checked(
            false,
            transact!(
                self,
                tx,
                self.create_directory_user_in(&mut tx, user, write).await
            ),
        )
    }

    async fn update_directory_user(
        &self,
        issuer: &str,
        id: &str,
        change: &DirectoryUserChange,
        write: DirectoryWrite,
    ) -> Result<DirectoryUser, StoreError> {
        let key = self.user_key(id)?;
        checked(
            false,
            transact!(
                self,
                tx,
                self.update_directory_user_in(&mut tx, issuer, &key, change, write)
                    .await
            ),
        )
    }

    async fn remove_directory_user(
        &self,
        issuer: &str,
        id: &str,
        at: SystemTime,
    ) -> Result<(), StoreError> {
        let key = self.user_key(id)?;
        transact!(
            self,
            tx,
            self.remove_directory_user_in(&mut tx, issuer, &key, at)
                .await
        )
    }

    fn has_directory_teams(&self) -> bool {
        self.directory.as_ref().is_some_and(|d| d.teams.is_some())
    }

    async fn list_directory_teams(
        &self,
        page: DirectoryPage,
        filter: Option<&DirectoryTeamFilter>,
        members: bool,
    ) -> Result<DirectoryList<DirectoryTeam>, StoreError> {
        let m = self.team_names()?;
        let (wanted, value) = match filter {
            None => (String::new(), None),
            Some(DirectoryTeamFilter::Id(id)) => {
                let Ok(key) = team_key(id) else {
                    return Ok(nobody());
                };
                (format!(" AND t.{} = ?", m.key), Some(key))
            }
            Some(DirectoryTeamFilter::ExternalId(id)) => {
                (format!(" AND t.{} = ?", m.external_id), Some(id.clone()))
            }
            Some(DirectoryTeamFilter::Name(name)) => (
                format!(" AND lower(t.{}) = lower(?)", m.name),
                Some(name.clone()),
            ),
        };
        let mut args: Vec<SqlValue> = value.map(SqlValue::from).into_iter().collect();
        let from = format!(
            "FROM {} t WHERE t.{} IS NOT NULL{wanted}",
            m.team, m.synced_at
        );
        let total = self.directory_total(&from, &args).await?;
        if page.limit <= 0 || page.offset >= total {
            return Ok(DirectoryList {
                total,
                items: Vec::new(),
            });
        }
        let query = format!(
            "{}{wanted} ORDER BY t.{}, t.{} LIMIT ? OFFSET ?",
            Self::directory_team_select(m),
            m.name,
            m.key
        );
        args.extend([SqlValue::Int(page.limit), SqlValue::Int(page.offset)]);
        let rows = self.direct().rows(&self.sql(&query), &args).await?;
        Ok(DirectoryList {
            total,
            items: self
                .directory_teams_of(&mut self.direct(), &rows, members)
                .await?,
        })
    }

    async fn get_directory_team(&self, id: &str) -> Result<DirectoryTeam, StoreError> {
        self.team_names()?;
        let key = team_key(id)?;
        self.directory_team_in(&mut self.direct(), &key).await
    }

    async fn create_directory_team(
        &self,
        issuer: &str,
        team: &NewDirectoryTeam,
        at: SystemTime,
    ) -> Result<DirectoryTeam, StoreError> {
        checked(
            true,
            transact!(
                self,
                tx,
                self.create_directory_team_in(&mut tx, issuer, team, at)
                    .await
            ),
        )
    }

    async fn update_directory_team(
        &self,
        issuer: &str,
        id: &str,
        change: &DirectoryTeamChange,
        at: SystemTime,
    ) -> Result<DirectoryTeam, StoreError> {
        self.team_names()?;
        let key = team_key(id)?;
        checked(
            true,
            transact!(
                self,
                tx,
                self.update_directory_team_in(&mut tx, issuer, &key, change, at)
                    .await
            ),
        )
    }

    async fn delete_directory_team(&self, id: &str, at: SystemTime) -> Result<(), StoreError> {
        self.team_names()?;
        let key = team_key(id)?;
        checked(
            true,
            transact!(
                self,
                tx,
                self.delete_directory_team_in(&mut tx, &key, at).await
            ),
        )
    }
}
