//! The issuer's directory as the one writer of an API's users, and of the
//! teams it keeps (#1323). [`UserDirectory`] is what both ways in share: the
//! SCIM routes, which the issuer calls ([`super::ScimServer`]), and
//! [`UserDirectory::sync`], which reads the directory through a function of
//! the project's and writes what differs. The TypeScript runtime's
//! `directory.ts` does the same.

use std::collections::{HashMap, HashSet};
use std::fmt;
use std::future::Future;
use std::sync::Arc;

use serde::{Deserialize, Serialize};

use super::config::ConfigError;
use super::directory_store::{
    DirectoryList, DirectoryMembersChange, DirectoryPage, DirectoryStore, DirectoryTeam,
    DirectoryTeamChange, DirectoryTeamFilter, DirectoryUser, DirectoryUserChange,
    DirectoryUserFilter, DirectoryWrite, NewDirectoryTeam, NewDirectoryUser,
};
use super::external::ExternalSignIn;
use super::password::constant_time_eq;
use super::service::{Clock, PushDeviceRevoker};
use super::store::{ExternalSubject, LoginIdentityTrust, Store, StoreError};

/// The fewest characters a SCIM secret has.
pub const DIRECTORY_SECRET_MIN_LENGTH: usize = 32;

/// The directory an [`ExternalSignIn`]'s issuer keeps, on a service whose
/// users it alone creates.
#[derive(Clone)]
pub struct DirectorySettings {
    issuer: String,
    secret: Option<Digest>,
}

type Digest = [u8; 32];

fn sha256(text: &str) -> Digest {
    let digest = aws_lc_rs::digest::digest(&aws_lc_rs::digest::SHA256, text.as_bytes());
    let mut out = [0; 32];
    out.copy_from_slice(digest.as_ref());
    out
}

impl DirectorySettings {
    /// The directory of `issuer`, the `iss` of its users' tokens. `secret`
    /// is the bearer secret of the SCIM routes, without which they are not
    /// mounted; one of fewer than [`DIRECTORY_SECRET_MIN_LENGTH`] characters
    /// is refused. It opens no other route, and no user's token opens these.
    pub fn new(issuer: impl Into<String>, secret: Option<&str>) -> Result<Self, String> {
        let issuer = issuer.into();
        if issuer.is_empty() {
            return Err("identity: the directory names no issuer".to_owned());
        }
        if secret.is_some_and(|secret| secret.chars().count() < DIRECTORY_SECRET_MIN_LENGTH) {
            return Err(format!(
                "identity: the SCIM secret has fewer than {DIRECTORY_SECRET_MIN_LENGTH} characters"
            ));
        }
        Ok(DirectorySettings {
            issuer,
            secret: secret.map(sha256),
        })
    }

    /// The issuer the directory's users sign in with.
    pub fn issuer(&self) -> &str {
        &self.issuer
    }
}

impl fmt::Debug for DirectorySettings {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("DirectorySettings")
            .field("issuer", &self.issuer)
            .field("secret", &self.secret.map(|_| "[redacted]"))
            .finish()
    }
}

/// A user as a directory lists them.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct DirectoryUserEntry {
    /// Who the issuer says they are: the `sub` their tokens will carry.
    pub subject: String,
    pub login: String,
    /// What they are called; their login when `None`.
    #[serde(default)]
    pub name: Option<String>,
    /// False for a user who may not sign in.
    #[serde(default = "yes")]
    pub active: bool,
}

fn yes() -> bool {
    true
}

impl DirectoryUserEntry {
    /// An active user called by their login.
    pub fn new(subject: impl Into<String>, login: impl Into<String>) -> Self {
        DirectoryUserEntry {
            subject: subject.into(),
            login: login.into(),
            name: None,
            active: true,
        }
    }
}

/// A group as a directory lists it.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct DirectoryGroupEntry {
    /// The group's id at the issuer, by which a later listing finds its
    /// team.
    pub external_id: String,
    pub name: String,
    /// The subjects of its members who are users.
    #[serde(default)]
    pub users: Vec<String>,
    /// The external ids of its members that are groups.
    #[serde(default)]
    pub groups: Vec<String>,
}

/// What a project's function reads of a directory.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct DirectoryListing {
    pub users: Vec<DirectoryUserEntry>,
    /// The groups; `None` when the function reads none, which leaves every
    /// team as it is.
    #[serde(default)]
    pub groups: Option<Vec<DirectoryGroupEntry>>,
    /// Whether `users`, and `groups` when it is there, are all the directory
    /// has. Only a complete listing takes out a user or a team it does not
    /// name.
    pub complete: bool,
}

/// What a [`DirectoryRefusal`] is of.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum DirectoryRefusalKind {
    User,
    Group,
    Member,
}

/// What a sync did not write, and why.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct DirectoryRefusal {
    pub kind: DirectoryRefusalKind,
    /// The user's subject or the group's external id; for a member, the
    /// group's.
    pub id: String,
    pub reason: String,
}

/// What a sync wrote of the users.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct DirectoryUsersWritten {
    pub created: usize,
    pub updated: usize,
    pub removed: usize,
    pub unchanged: usize,
}

/// What a sync wrote of the teams.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct DirectoryTeamsWritten {
    pub created: usize,
    pub updated: usize,
    pub deleted: usize,
    pub unchanged: usize,
}

/// What a sync wrote.
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct DirectorySyncResult {
    pub users: DirectoryUsersWritten,
    pub teams: DirectoryTeamsWritten,
    pub refused: Vec<DirectoryRefusal>,
}

/// Why a sync ended.
#[derive(Debug)]
pub enum DirectorySyncError {
    /// The project's function failed. Nothing was written.
    Read(Box<dyn std::error::Error + Send + Sync>),
    /// The listing is one a sync does not write from, or the service keeps
    /// no directory. Nothing was written.
    Refused(String),
    /// The store failed. What was written before stays, and the next sync
    /// writes the rest.
    Store(StoreError),
}

impl fmt::Display for DirectorySyncError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            DirectorySyncError::Read(err) => {
                write!(f, "identity: sync_directory's function failed: {err}")
            }
            DirectorySyncError::Refused(reason) => write!(f, "identity: {reason}"),
            DirectorySyncError::Store(err) => err.fmt(f),
        }
    }
}

impl std::error::Error for DirectorySyncError {
    fn source(&self) -> Option<&(dyn std::error::Error + 'static)> {
        match self {
            DirectorySyncError::Read(err) => Some(err.as_ref()),
            DirectorySyncError::Refused(_) => None,
            DirectorySyncError::Store(err) => Some(err),
        }
    }
}

impl From<StoreError> for DirectorySyncError {
    fn from(err: StoreError) -> Self {
        DirectorySyncError::Store(err)
    }
}

/// The rows one read of a sync takes.
const PAGE: i64 = 500;

/// Why the store refuses what a directory says, which a sync reports and
/// passes over; any other failure ends it.
fn reason_of(err: StoreError) -> Result<String, StoreError> {
    match err {
        StoreError::LoginTaken
        | StoreError::ExternalIdentityTaken
        | StoreError::InvalidLogin { .. }
        | StoreError::InvalidName { .. }
        | StoreError::TeamTaken(_)
        | StoreError::TeamInUse
        | StoreError::InvalidMember(_) => Ok(detail_of(&err)),
        other => Err(other),
    }
}

/// A store's refusal without the runtime's name before it.
pub(super) fn detail_of(err: &StoreError) -> String {
    let text = err.to_string();
    text.strip_prefix("identity: ").unwrap_or(&text).to_owned()
}

/// The users and teams an issuer's directory keeps:
/// [`super::Service::directory`].
pub struct UserDirectory {
    store: Arc<dyn Store>,
    settings: DirectorySettings,
    link: bool,
    identity_trust: LoginIdentityTrust,
    clock: Clock,
    push_devices: Option<Arc<dyn PushDeviceRevoker>>,
}

impl fmt::Debug for UserDirectory {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("UserDirectory")
            .field("settings", &self.settings)
            .field("link", &self.link)
            .finish_non_exhaustive()
    }
}

enum Outcome {
    Created,
    Updated,
    Unchanged,
}

impl UserDirectory {
    /// The directory of `sign_in`'s issuer over `store`. It is refused when
    /// the sign-in has none, or the store cannot keep one. A login's email
    /// identity is written unverified (#815) and the time is the system's,
    /// unless the methods below say otherwise.
    pub fn new(
        store: Arc<dyn Store>,
        sign_in: &dyn ExternalSignIn,
    ) -> Result<UserDirectory, ConfigError> {
        let Some(settings) = sign_in.directory() else {
            return Err(ConfigError(
                "the sign-in's issuer keeps no directory".to_owned(),
            ));
        };
        if store.directory().is_none() {
            return Err(ConfigError(
                "a directory that creates the users needs the columns the directory sync writes, which the store's identity descriptor does not name"
                    .to_owned(),
            ));
        }
        Ok(UserDirectory {
            store,
            settings: settings.clone(),
            link: sign_in.link_by_email(),
            identity_trust: LoginIdentityTrust::Unverified,
            clock: Arc::new(std::time::SystemTime::now),
            push_devices: None,
        })
    }

    #[must_use]
    pub fn with_identity_trust(mut self, trust: LoginIdentityTrust) -> Self {
        self.identity_trust = trust;
        self
    }

    #[must_use]
    pub fn with_clock(mut self, clock: Clock) -> Self {
        self.clock = clock;
        self
    }

    /// Revokes the push devices of a user who is disabled or leaves the
    /// directory.
    #[must_use]
    pub fn with_push_device_revoker(mut self, revoker: Arc<dyn PushDeviceRevoker>) -> Self {
        self.push_devices = Some(revoker);
        self
    }

    /// Whether the SCIM routes have a secret to be opened with.
    pub fn has_secret(&self) -> bool {
        self.settings.secret.is_some()
    }

    /// Whether `presented` is the SCIM secret, in a time that says nothing
    /// of either.
    pub fn verify_secret(&self, presented: &str) -> bool {
        self.settings
            .secret
            .as_ref()
            .is_some_and(|secret| constant_time_eq(&sha256(presented), secret))
    }

    /// Whether the schema keeps teams.
    pub fn has_teams(&self) -> bool {
        self.store
            .directory()
            .is_some_and(DirectoryStore::has_directory_teams)
    }

    fn store(&self) -> Result<&dyn DirectoryStore, StoreError> {
        self.store
            .directory()
            .ok_or(StoreError::NoExternalIdentities)
    }

    fn write(&self) -> DirectoryWrite {
        DirectoryWrite {
            at: (self.clock)(),
            identity_trust: self.identity_trust,
            link: self.link,
        }
    }

    async fn disabled(&self, user_id: &str) {
        if let Some(revoker) = &self.push_devices {
            let _ = revoker.revoke_principal_push_devices(user_id, None).await;
        }
    }

    pub async fn list_users(
        &self,
        page: DirectoryPage,
        filter: Option<&DirectoryUserFilter>,
    ) -> Result<DirectoryList<DirectoryUser>, StoreError> {
        self.store()?
            .list_directory_users(self.settings.issuer(), page, filter)
            .await
    }

    pub async fn get_user(&self, id: &str) -> Result<DirectoryUser, StoreError> {
        self.store()?
            .get_directory_user(self.settings.issuer(), id)
            .await
    }

    pub async fn create_user(
        &self,
        entry: &DirectoryUserEntry,
    ) -> Result<DirectoryUser, StoreError> {
        let new = NewDirectoryUser {
            external: ExternalSubject {
                issuer: self.settings.issuer.clone(),
                subject: entry.subject.clone(),
            },
            login: entry.login.clone(),
            name: entry.name.clone().unwrap_or_default(),
            active: entry.active,
        };
        let user = self
            .store()?
            .create_directory_user(&new, self.write())
            .await?;
        if !entry.active {
            self.disabled(&user.id).await;
        }
        Ok(user)
    }

    pub async fn update_user(
        &self,
        id: &str,
        change: &DirectoryUserChange,
    ) -> Result<DirectoryUser, StoreError> {
        let user = self
            .store()?
            .update_directory_user(self.settings.issuer(), id, change, self.write())
            .await?;
        if change.active == Some(false) {
            self.disabled(&user.id).await;
        }
        Ok(user)
    }

    /// Takes a user out of the directory, which disables them and keeps
    /// their row.
    pub async fn remove_user(&self, id: &str) -> Result<(), StoreError> {
        self.store()?
            .remove_directory_user(self.settings.issuer(), id, (self.clock)())
            .await?;
        self.disabled(id).await;
        Ok(())
    }

    /// The directory's teams, without their members when `members` is false.
    pub async fn list_teams(
        &self,
        page: DirectoryPage,
        filter: Option<&DirectoryTeamFilter>,
        members: bool,
    ) -> Result<DirectoryList<DirectoryTeam>, StoreError> {
        self.store()?
            .list_directory_teams(page, filter, members)
            .await
    }

    pub async fn get_team(&self, id: &str) -> Result<DirectoryTeam, StoreError> {
        self.store()?.get_directory_team(id).await
    }

    pub async fn create_team(&self, team: &NewDirectoryTeam) -> Result<DirectoryTeam, StoreError> {
        self.store()?
            .create_directory_team(self.settings.issuer(), team, (self.clock)())
            .await
    }

    pub async fn update_team(
        &self,
        id: &str,
        change: &DirectoryTeamChange,
    ) -> Result<DirectoryTeam, StoreError> {
        self.store()?
            .update_directory_team(self.settings.issuer(), id, change, (self.clock)())
            .await
    }

    pub async fn delete_team(&self, id: &str) -> Result<(), StoreError> {
        self.store()?
            .delete_directory_team(id, (self.clock)())
            .await
    }

    /// Reads the directory with `read` and writes what differs from the
    /// tables: users by their subject, and teams by their external id. A
    /// user or a team a complete listing does not name leaves the directory.
    /// What the tables cannot take, an address that is another user's login
    /// for one, is reported and passed over, and its user or team is not
    /// taken out.
    ///
    /// Nothing is written when `read` fails, or when a complete listing
    /// names no user the directory already has here: that is a listing of
    /// nobody, or of another directory, and it would disable everyone. A
    /// complete listing with no groups at all leaves the teams for the same
    /// reason.
    pub async fn sync<F, Fut, E>(&self, read: F) -> Result<DirectorySyncResult, DirectorySyncError>
    where
        F: FnOnce() -> Fut,
        Fut: Future<Output = Result<DirectoryListing, E>>,
        E: Into<Box<dyn std::error::Error + Send + Sync>>,
    {
        let listing = read()
            .await
            .map_err(|err| DirectorySyncError::Read(err.into()))?;
        check_listing(&listing)?;
        // In the order they are read, so one sync writes as the next would.
        let mut held: HashMap<String, DirectoryUser> = HashMap::new();
        let mut order: Vec<String> = Vec::new();
        let mut offset = 0;
        loop {
            let page = DirectoryPage {
                offset,
                limit: PAGE,
            };
            let DirectoryList { total, items } = self.list_users(page, None).await?;
            let last = items.is_empty() || offset + PAGE >= total;
            for user in items {
                order.push(user.subject.clone());
                held.insert(user.subject.clone(), user);
            }
            if last {
                break;
            }
            offset += PAGE;
        }
        if listing.complete
            && !held.is_empty()
            && !listing
                .users
                .iter()
                .any(|user| held.contains_key(&user.subject))
        {
            return Err(DirectorySyncError::Refused(format!(
                "sync_directory read a complete listing of {} users that names none of the {} the directory has here; it wrote nothing, for that would disable every one of them",
                listing.users.len(),
                held.len()
            )));
        }

        let mut result = DirectorySyncResult::default();
        let mut waiting = unique(
            &listing.users,
            |user| &user.subject,
            DirectoryRefusalKind::User,
            &mut result.refused,
        );
        // Two people may trade logins, so a refused user is tried again for
        // as long as another's write went through.
        while !waiting.is_empty() {
            let mut progress = false;
            let mut again = Vec::new();
            for entry in waiting {
                match self.sync_user(entry, &mut held).await {
                    Ok(Outcome::Created) => {
                        result.users.created += 1;
                        progress = true;
                    }
                    Ok(Outcome::Updated) => {
                        result.users.updated += 1;
                        progress = true;
                    }
                    Ok(Outcome::Unchanged) => result.users.unchanged += 1,
                    Err(err) => again.push((entry, reason_of(err)?)),
                }
            }
            if !progress {
                result
                    .refused
                    .extend(again.into_iter().map(|(entry, reason)| DirectoryRefusal {
                        kind: DirectoryRefusalKind::User,
                        id: entry.subject.clone(),
                        reason,
                    }));
                break;
            }
            waiting = again.into_iter().map(|(entry, _)| entry).collect();
        }
        if listing.complete {
            let named: HashSet<&String> = listing.users.iter().map(|user| &user.subject).collect();
            for subject in order.iter().filter(|subject| !named.contains(subject)) {
                if let Some(user) = held.remove(subject) {
                    self.remove_user(&user.id).await?;
                    result.users.removed += 1;
                }
            }
        }
        if let Some(groups) = listing.groups.as_ref().filter(|_| self.has_teams()) {
            self.sync_teams(groups, listing.complete, &held, &mut result)
                .await?;
        }
        Ok(result)
    }

    async fn sync_user(
        &self,
        entry: &DirectoryUserEntry,
        held: &mut HashMap<String, DirectoryUser>,
    ) -> Result<Outcome, StoreError> {
        let Some(user) = held.get(&entry.subject) else {
            let user = self.create_user(entry).await?;
            held.insert(entry.subject.clone(), user);
            return Ok(Outcome::Created);
        };
        let name = entry
            .name
            .as_ref()
            .filter(|name| !name.trim().is_empty())
            .unwrap_or(&entry.login);
        if same_login(&user.login, &entry.login)
            && user.name == *name
            && user.active == entry.active
        {
            return Ok(Outcome::Unchanged);
        }
        let change = DirectoryUserChange {
            subject: None,
            login: Some(entry.login.clone()),
            name: Some(name.clone()),
            active: Some(entry.active),
        };
        let updated = self.update_user(&user.id, &change).await?;
        // A user an administrator disabled stays disabled, and a login the
        // scalar writes another way stays as it writes it.
        let same = updated == *user;
        held.insert(entry.subject.clone(), updated);
        Ok(if same {
            Outcome::Unchanged
        } else {
            Outcome::Updated
        })
    }

    /// Every team of the directory's, with its members.
    async fn every_team(&self) -> Result<Vec<DirectoryTeam>, StoreError> {
        let mut found: Vec<DirectoryTeam> = Vec::new();
        let mut offset = 0;
        loop {
            let page = DirectoryPage {
                offset,
                limit: PAGE,
            };
            let DirectoryList { total, items } = self.list_teams(page, None, true).await?;
            let last = items.is_empty() || offset + PAGE >= total;
            found.extend(items);
            if last {
                break;
            }
            offset += PAGE;
        }
        Ok(found)
    }

    async fn sync_teams(
        &self,
        groups: &[DirectoryGroupEntry],
        complete: bool,
        users: &HashMap<String, DirectoryUser>,
        result: &mut DirectorySyncResult,
    ) -> Result<(), StoreError> {
        let named: HashSet<&String> = groups.iter().map(|group| &group.external_id).collect();
        let mut held: HashMap<String, DirectoryTeam> = HashMap::new();
        // Teams out of the listing go first, whose names a new one may take.
        for team in self.every_team().await? {
            let listed = team
                .external_id
                .as_ref()
                .is_some_and(|external_id| named.contains(external_id));
            if complete && !groups.is_empty() && !listed {
                match self.delete_team(&team.id).await {
                    Ok(()) => {
                        result.teams.deleted += 1;
                        continue;
                    }
                    Err(err) => result.refused.push(DirectoryRefusal {
                        kind: DirectoryRefusalKind::Group,
                        id: team.external_id.clone().unwrap_or_else(|| team.id.clone()),
                        reason: reason_of(err)?,
                    }),
                }
            }
            if let Some(external_id) = team.external_id.clone() {
                held.insert(external_id, team);
            }
        }
        // Every team is there before any member is written, for a group may
        // be a member of one listed before it.
        let entries = unique(
            groups,
            |group| &group.external_id,
            DirectoryRefusalKind::Group,
            &mut result.refused,
        );
        let mut written: HashSet<&String> = HashSet::new();
        let mut created: HashSet<&String> = HashSet::new();
        let mut waiting = entries.clone();
        while !waiting.is_empty() {
            let mut progress = false;
            let mut again = Vec::new();
            for entry in waiting {
                let id = &entry.external_id;
                let answer = match held.get(id) {
                    Some(team) if team.name == entry.name => continue,
                    Some(team) => {
                        let change = DirectoryTeamChange {
                            name: Some(entry.name.clone()),
                            ..DirectoryTeamChange::default()
                        };
                        self.update_team(&team.id, &change).await
                    }
                    None => {
                        self.create_team(&NewDirectoryTeam {
                            external_id: Some(id.clone()),
                            name: entry.name.clone(),
                            members: Vec::new(),
                        })
                        .await
                    }
                };
                let team = match answer {
                    Ok(team) => team,
                    Err(err) => {
                        again.push((entry, reason_of(err)?));
                        continue;
                    }
                };
                let before = held.get(id).map(|team| team.name.clone());
                if before.is_none() {
                    created.insert(id);
                    progress = true;
                } else if before.as_ref() != Some(&team.name) {
                    written.insert(id);
                    progress = true;
                }
                held.insert(id.clone(), team);
            }
            if !progress {
                result
                    .refused
                    .extend(again.into_iter().map(|(entry, reason)| DirectoryRefusal {
                        kind: DirectoryRefusalKind::Group,
                        id: entry.external_id.clone(),
                        reason,
                    }));
                break;
            }
            waiting = again.into_iter().map(|(entry, _)| entry).collect();
        }
        for entry in entries {
            let Some(team) = held.get(&entry.external_id) else {
                continue;
            };
            let members = members_of(entry, team, users, &held, &mut result.refused);
            let seen: HashSet<&String> = members.iter().collect();
            let has: HashSet<&String> = team.members.iter().map(|member| &member.id).collect();
            if seen != has {
                let change = DirectoryTeamChange {
                    members: Some(DirectoryMembersChange {
                        replace: Some(members.clone()),
                        ..DirectoryMembersChange::default()
                    }),
                    ..DirectoryTeamChange::default()
                };
                self.update_team(&team.id, &change).await?;
                written.insert(&entry.external_id);
            }
            if created.contains(&entry.external_id) {
                result.teams.created += 1;
            } else if written.contains(&entry.external_id) {
                result.teams.updated += 1;
            } else {
                result.teams.unchanged += 1;
            }
        }
        Ok(())
    }
}

/// The keys of the users and teams a group's entry names, each once and none
/// its own. A member the directory does not have here is reported.
fn members_of(
    entry: &DirectoryGroupEntry,
    team: &DirectoryTeam,
    users: &HashMap<String, DirectoryUser>,
    teams: &HashMap<String, DirectoryTeam>,
    refused: &mut Vec<DirectoryRefusal>,
) -> Vec<String> {
    let named = entry
        .users
        .iter()
        .map(|subject| ("user", subject, users.get(subject).map(|user| &user.id)))
        .chain(
            entry
                .groups
                .iter()
                .map(|id| ("group", id, teams.get(id).map(|team| &team.id))),
        );
    let mut members: Vec<String> = Vec::new();
    let mut seen: HashSet<&String> = HashSet::new();
    for (what, named, id) in named {
        match id.filter(|id| **id != team.id) {
            Some(id) if seen.insert(id) => members.push(id.clone()),
            Some(_) => {}
            None => refused.push(DirectoryRefusal {
                kind: DirectoryRefusalKind::Member,
                id: entry.external_id.clone(),
                reason: format!(
                    "the {what} {} is not in the directory here",
                    serde_json::Value::from(named.as_str())
                ),
            }),
        }
    }
    members
}

/// Reads the issuer's directory with `read` and writes what differs from the
/// API's users and teams, as [`UserDirectory::sync`] says: what a job runs
/// on a schedule for an issuer that sends no SCIM. The generated package's
/// `sync_directory` gives it the store and the sign-in.
pub async fn sync_directory<F, Fut, E>(
    store: Arc<dyn Store>,
    sign_in: &dyn ExternalSignIn,
    read: F,
) -> Result<DirectorySyncResult, DirectorySyncError>
where
    F: FnOnce() -> Fut,
    Fut: Future<Output = Result<DirectoryListing, E>>,
    E: Into<Box<dyn std::error::Error + Send + Sync>>,
{
    UserDirectory::new(store, sign_in)
        .map_err(|ConfigError(reason)| DirectorySyncError::Refused(reason))?
        .sync(read)
        .await
}

/// Whether two logins are one in the login column's case rule.
fn same_login(a: &str, b: &str) -> bool {
    a.to_lowercase() == b.trim().to_lowercase()
}

/// The entries whose key no earlier one has; each other is refused.
fn unique<'a, T>(
    entries: &'a [T],
    key_of: impl Fn(&'a T) -> &'a String,
    kind: DirectoryRefusalKind,
    refused: &mut Vec<DirectoryRefusal>,
) -> Vec<&'a T> {
    let what = match kind {
        DirectoryRefusalKind::User => "user",
        DirectoryRefusalKind::Group => "group",
        DirectoryRefusalKind::Member => "member",
    };
    let mut seen = HashSet::new();
    entries
        .iter()
        .filter(|entry| {
            let key = key_of(entry);
            let first = seen.insert(key);
            if !first {
                refused.push(DirectoryRefusal {
                    kind,
                    id: key.clone(),
                    reason: format!("the listing names the {what} twice"),
                });
            }
            first
        })
        .collect()
}

/// Refuses a listing with an entry that names nobody.
fn check_listing(listing: &DirectoryListing) -> Result<(), DirectorySyncError> {
    let refuse = |what: &str| {
        Err(DirectorySyncError::Refused(format!(
            "sync_directory's function answered {what}"
        )))
    };
    if listing
        .users
        .iter()
        .any(|user| user.subject.is_empty() || user.login.is_empty())
    {
        return refuse("a user without a subject and a login");
    }
    if listing
        .groups
        .iter()
        .flatten()
        .any(|group| group.external_id.is_empty() || group.name.is_empty())
    {
        return refuse("a group without an external_id and a name");
    }
    Ok(())
}
