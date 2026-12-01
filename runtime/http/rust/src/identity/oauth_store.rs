//! Storage interface for the OAuth 2.1 authorization server (#695): the four
//! tables the loader adds beside `User` (`OAuthClient`, `OAuthGrant`,
//! `OAuthCode`, `OAuthToken`), mirroring the TypeScript `OAuthStore`.

use std::time::SystemTime;

use async_trait::async_trait;
use serde::{Deserialize, Serialize};

use super::store::{StoreError, User};

/// How an OAuth client is known: by its Client ID Metadata Document URL, or by
/// Dynamic Client Registration.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "camelCase")]
pub enum OAuthClientKind {
    MetadataDocument,
    Registered,
}

impl OAuthClientKind {
    pub fn as_str(self) -> &'static str {
        match self {
            OAuthClientKind::MetadataDocument => "metadataDocument",
            OAuthClientKind::Registered => "registered",
        }
    }
}

/// An `OAuthClient` row.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct StoredOAuthClient {
    pub id: String,
    pub client_id: String,
    pub kind: OAuthClientKind,
    pub name: String,
    pub uri: Option<String>,
    pub redirect_uris: Vec<String>,
    pub created_at: SystemTime,
    pub refreshed_at: Option<SystemTime>,
    pub fresh_until: Option<SystemTime>,
    pub last_used_at: Option<SystemTime>,
}

/// A client row the store writes.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct OAuthClientRow {
    pub client_id: String,
    pub kind: OAuthClientKind,
    pub name: String,
    pub uri: Option<String>,
    pub redirect_uris: Vec<String>,
    pub at: SystemTime,
    pub fresh_until: Option<SystemTime>,
}

/// An `OAuthGrant` row.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct StoredOAuthGrant {
    pub id: String,
    pub user_id: String,
    pub client_id: String,
    /// `None` means every permission its user holds.
    pub permissions: Option<Vec<String>>,
    pub resource: String,
    pub created_at: SystemTime,
    pub expires_at: SystemTime,
    pub last_used_at: Option<SystemTime>,
    pub revoked_at: Option<SystemTime>,
}

/// An `OAuthCode` row: a pending authorization request, or once approved, its
/// authorization code.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct StoredOAuthRequest {
    pub id: String,
    pub client_id: String,
    pub user_id: Option<String>,
    pub grant_id: Option<String>,
    pub redirect_uri: String,
    pub code_challenge: String,
    pub state: Option<String>,
    pub scope: Option<String>,
    pub resource: String,
    pub nonce: String,
    pub approved: bool,
    pub created_at: SystemTime,
    pub expires_at: SystemTime,
    pub used_at: Option<SystemTime>,
}

/// A pending authorization request to insert.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct NewOAuthRequest {
    pub client_id: String,
    pub redirect_uri: String,
    pub code_challenge: String,
    pub state: Option<String>,
    pub scope: Option<String>,
    pub resource: String,
    pub nonce: String,
    pub created_at: SystemTime,
    pub expires_at: SystemTime,
}

/// What approving a pending authorization request writes.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct OAuthApproval {
    pub user_id: String,
    pub permissions: Option<Vec<String>>,
    pub created_at: SystemTime,
    pub grant_expires_at: SystemTime,
    pub code_hash: String,
    pub code_expires_at: SystemTime,
}

/// Whether an `OAuthToken` row is an access token or a refresh token.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum OAuthTokenKind {
    Access,
    Refresh,
}

impl OAuthTokenKind {
    pub fn as_str(self) -> &'static str {
        match self {
            OAuthTokenKind::Access => "access",
            OAuthTokenKind::Refresh => "refresh",
        }
    }
}

/// An `OAuthToken` row.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct StoredOAuthToken {
    pub id: String,
    pub grant_id: String,
    pub kind: OAuthTokenKind,
    pub created_at: SystemTime,
    pub expires_at: SystemTime,
    pub used_at: Option<SystemTime>,
    pub revoked_at: Option<SystemTime>,
}

/// A token to create for a grant.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct NewOAuthToken {
    pub kind: OAuthTokenKind,
    pub token_hash: String,
    pub created_at: SystemTime,
    pub expires_at: SystemTime,
}

/// A token, its grant, and the grant's user.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct OAuthTokenRecord {
    pub token: StoredOAuthToken,
    pub grant: StoredOAuthGrant,
    pub user: User,
}

/// A grant and the client that holds it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct OAuthGrantRecord {
    pub grant: StoredOAuthGrant,
    pub client: StoredOAuthClient,
}

/// The outcome of redeeming an authorization code.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct RedeemedCode {
    pub request: StoredOAuthRequest,
    pub replay: bool,
}

/// The OAuth 2.1 authorization server's storage operations.
#[async_trait]
pub trait OAuthStore: Send + Sync + 'static {
    async fn find_client(&self, client_id: &str) -> Result<StoredOAuthClient, StoreError>;
    async fn get_client(&self, id: &str) -> Result<StoredOAuthClient, StoreError>;
    async fn save_metadata_client(
        &self,
        client: &OAuthClientRow,
    ) -> Result<StoredOAuthClient, StoreError>;
    async fn register_client(
        &self,
        client: &OAuthClientRow,
    ) -> Result<StoredOAuthClient, StoreError>;
    async fn touch_client(&self, id: &str, at: SystemTime) -> Result<(), StoreError>;
    async fn prune_registered_clients(
        &self,
        unused_before: SystemTime,
        now: SystemTime,
    ) -> Result<u64, StoreError>;
    async fn prune_ended(&self, ended_before: SystemTime) -> Result<(), StoreError>;

    async fn create_request(
        &self,
        request: &NewOAuthRequest,
    ) -> Result<StoredOAuthRequest, StoreError>;
    async fn get_request(&self, id: &str) -> Result<StoredOAuthRequest, StoreError>;
    async fn approve_request(
        &self,
        id: &str,
        approval: &OAuthApproval,
        now: SystemTime,
    ) -> Result<StoredOAuthGrant, StoreError>;
    async fn delete_request(&self, id: &str) -> Result<(), StoreError>;
    async fn find_code(&self, code_hash: &str) -> Result<StoredOAuthRequest, StoreError>;
    async fn redeem_code(
        &self,
        code_hash: &str,
        at: SystemTime,
    ) -> Result<RedeemedCode, StoreError>;

    async fn create_tokens(
        &self,
        grant_id: &str,
        tokens: &[NewOAuthToken],
    ) -> Result<(), StoreError>;
    async fn find_token(&self, token_hash: &str) -> Result<OAuthTokenRecord, StoreError>;
    async fn use_refresh_token(&self, token_id: &str, at: SystemTime) -> Result<bool, StoreError>;
    async fn revoke_token(&self, token_id: &str, at: SystemTime) -> Result<(), StoreError>;

    async fn get_grant(&self, id: &str) -> Result<StoredOAuthGrant, StoreError>;
    async fn list_grants(
        &self,
        user_id: &str,
        now: SystemTime,
    ) -> Result<Vec<OAuthGrantRecord>, StoreError>;
    async fn revoke_grant(
        &self,
        grant_id: &str,
        at: SystemTime,
        user_id: Option<&str>,
    ) -> Result<(), StoreError>;
    async fn touch_grant(
        &self,
        grant_id: &str,
        at: SystemTime,
        stale_before: SystemTime,
    ) -> Result<(), StoreError>;
}
