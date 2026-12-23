//! The storage of the users and teams an issuer's directory keeps (#1323),
//! which the SCIM routes ([`super::ScimServer`]) and
//! [`super::sync_directory`] write through: the Rust port of the TypeScript
//! runtime's `DirectoryStore`. [`super::SqlStore`] is one.

use std::time::SystemTime;

use async_trait::async_trait;

use super::store::{ExternalSubject, LoginIdentityTrust, StoreError};

/// A user of the directory's: one with a `UserExternalIdentity` row of its
/// issuer whose `removedAt` is null.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct DirectoryUser {
    pub id: String,
    /// Who the issuer says they are: the `sub` of their tokens.
    pub subject: String,
    pub login: String,
    pub name: String,
    /// Whether they may sign in: false when the directory or an
    /// administrator disabled them.
    pub active: bool,
    pub created_at: SystemTime,
}

/// A user the directory creates.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct NewDirectoryUser {
    pub external: ExternalSubject,
    pub login: String,
    /// Empty for a user the directory gives no name, who is called by their
    /// login.
    pub name: String,
    pub active: bool,
}

/// What the directory changes of a user; an absent member stays as it is.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct DirectoryUserChange {
    pub subject: Option<String>,
    pub login: Option<String>,
    /// Empty is the login.
    pub name: Option<String>,
    pub active: Option<bool>,
}

/// How the sync writes: when, how far a login that is an address is trusted
/// (#815), and whether a create links a user who has the login.
#[derive(Clone, Copy, Debug)]
pub struct DirectoryWrite {
    pub at: SystemTime,
    pub identity_trust: LoginIdentityTrust,
    pub link: bool,
}

/// What a member of a directory's team is.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum DirectoryMemberKind {
    User,
    /// Another team of the directory's.
    Team,
}

/// A member of a directory's team.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct DirectoryMember {
    pub id: String,
    pub kind: DirectoryMemberKind,
}

/// A team of the directory's: a row of the `@team` table whose
/// `directorySyncedAt` is set.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct DirectoryTeam {
    pub id: String,
    /// The group's id at the issuer, `None` when it gave none.
    pub external_id: Option<String>,
    pub name: String,
    pub members: Vec<DirectoryMember>,
}

/// A team the directory creates.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct NewDirectoryTeam {
    pub external_id: Option<String>,
    pub name: String,
    pub members: Vec<String>,
}

/// What the directory changes of a team; an absent member stays as it is.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct DirectoryTeamChange {
    /// `Some(None)` takes the id away.
    pub external_id: Option<Option<String>>,
    pub name: Option<String>,
    pub members: Option<DirectoryMembersChange>,
}

/// A change of a team's members: `replace` is every member it has, before
/// `add` and `remove`; an id in both is removed.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct DirectoryMembersChange {
    pub replace: Option<Vec<String>>,
    pub add: Vec<String>,
    pub remove: Vec<String>,
}

/// One filter, by equality. A login and a name are compared without regard
/// to case.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum DirectoryUserFilter {
    Login(String),
    Subject(String),
    Name(String),
    Id(String),
}

/// One filter of teams, by equality, a name without regard to case.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum DirectoryTeamFilter {
    ExternalId(String),
    Name(String),
    Id(String),
}

/// A page of a list: how many rows to pass over, and the most to answer.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct DirectoryPage {
    pub offset: i64,
    pub limit: i64,
}

/// A page's rows, and how many match in all.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct DirectoryList<T> {
    pub total: i64,
    pub items: Vec<T>,
}

/// The storage of the directory's users and teams.
#[async_trait]
pub trait DirectoryStore: Send + Sync {
    async fn list_directory_users(
        &self,
        issuer: &str,
        page: DirectoryPage,
        filter: Option<&DirectoryUserFilter>,
    ) -> Result<DirectoryList<DirectoryUser>, StoreError>;
    /// A user of the directory's; [`StoreError::NotFound`] for any other.
    async fn get_directory_user(&self, issuer: &str, id: &str)
        -> Result<DirectoryUser, StoreError>;
    /// Creates the user of a subject. A subject that left the directory
    /// comes back as the user it was. A login another user has is
    /// [`StoreError::LoginTaken`], unless `write.link` is set and that user
    /// is nobody at the issuer: they become the subject's. A subject a user
    /// of the directory's has is [`StoreError::ExternalIdentityTaken`].
    async fn create_directory_user(
        &self,
        user: &NewDirectoryUser,
        write: DirectoryWrite,
    ) -> Result<DirectoryUser, StoreError>;
    /// Changes a user of the directory's. Setting `active` to false revokes
    /// their sessions, API keys and OAuth grants.
    async fn update_directory_user(
        &self,
        issuer: &str,
        id: &str,
        change: &DirectoryUserChange,
        write: DirectoryWrite,
    ) -> Result<DirectoryUser, StoreError>;
    /// Takes a user out of the directory: they are disabled, their
    /// credentials revoked and their memberships of its teams deleted. Their
    /// row stays.
    async fn remove_directory_user(
        &self,
        issuer: &str,
        id: &str,
        at: SystemTime,
    ) -> Result<(), StoreError>;
    /// Whether the schema has a `@team` table to keep groups in. Without one
    /// the methods below answer [`StoreError::NoDirectoryTeams`].
    fn has_directory_teams(&self) -> bool;
    /// The directory's teams, without their members when `members` is false.
    async fn list_directory_teams(
        &self,
        page: DirectoryPage,
        filter: Option<&DirectoryTeamFilter>,
        members: bool,
    ) -> Result<DirectoryList<DirectoryTeam>, StoreError>;
    /// A team of the directory's; [`StoreError::NotFound`] for any other.
    async fn get_directory_team(&self, id: &str) -> Result<DirectoryTeam, StoreError>;
    /// Creates a team. Every member is a user of the directory's or a team
    /// of its own; another id is [`StoreError::InvalidMember`].
    async fn create_directory_team(
        &self,
        issuer: &str,
        team: &NewDirectoryTeam,
        at: SystemTime,
    ) -> Result<DirectoryTeam, StoreError>;
    async fn update_directory_team(
        &self,
        issuer: &str,
        id: &str,
        change: &DirectoryTeamChange,
        at: SystemTime,
    ) -> Result<DirectoryTeam, StoreError>;
    /// Deletes a team of the directory's; [`StoreError::TeamInUse`] when a
    /// row the app keeps holds it.
    async fn delete_directory_team(&self, id: &str, at: SystemTime) -> Result<(), StoreError>;
}
