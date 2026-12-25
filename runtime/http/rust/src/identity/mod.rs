//! The Rust runtime of the core user model (D50): it signs users in and
//! out, resolves a request's session or API key to a principal, and
//! manages users, roles, grants and API keys over the tables the core
//! owns. A generated Rust server
//! wires it in and adds no logic. The Go and TypeScript runtimes do what it
//! does, held to the same vectors (`runtime/http/testdata/identity_parity.json`,
//! whose harness `runtime/http/testdata/README.md` states).
//!
//! The pieces:
//!
//! - [`Config`], the JSON every runtime reads alike: the session's
//!   lifetime, idle timeout and touch interval, an API key's longest
//!   lifetime, the cookie, the trusted origins and the password hash's
//!   cost.
//! - Passwords: argon2id as PHC strings ([`hash_password`],
//!   [`verify_password`], which also says when a hash should be written
//!   again at the config's cost), and `Auth.Password`'s rule
//!   ([`check_password`]).
//! - Tokens: 32 random bytes in base64url ([`new_token`]), kept as their
//!   SHA-256 ([`hash_token`]). An API key (D114) is as many after its
//!   prefix ([`new_api_key`]), kept the same way.
//! - The credential on a request ([`extract_credential`]): `Authorization:
//!   Bearer` first, a session token or an API key, the session cookie only
//!   without an `Authorization` header, and no fallback to the cookie when
//!   `Authorization` is neither.
//! - The session cookie ([`Config::session_cookie`], [`Config::clear_cookie`]).
//! - The cross-origin check on a cookie request and a cookie login
//!   ([`check_cross_origin`], Go's `net/http.CrossOriginProtection`), and
//!   the credentialed CORS of the trusted origins ([`CorsLayer`]).
//! - Roles: the permission form ([`valid_permission`]), a principal's
//!   permissions ([`effective_permissions`]), the rule that no one grants
//!   what they do not hold ([`uncovered`]), nor sets the password of,
//!   disables or enables a user who holds it ([`uncovered_user`]), the
//!   permissions an API key made with some holds of its user's roles
//!   ([`narrow_permissions`], [`narrow_roles`]), and capabilities over the
//!   router's operation table ([`Route`], [`capabilities_of`]).
//! - [`Store`], and [`SqlStore`], its implementation for Postgres and
//!   SQLite built from the schema's identity descriptor, over a SQL
//!   [`Client`]: [`TokioPostgres`] with the `identity-postgres` feature,
//!   `PostgresPool`, over the server's pool, with `postgres` too, and
//!   [`Rusqlite`] with `identity-sqlite`. The store parses logins with the
//!   scalar catalog the service passes ([`Scalars`]).
//! - [`ExternalSignIn`] and [`ExternalUsers`] (#1323), for a project whose
//!   users an OIDC issuer signs in ([`Service::with_external_sign_in`]):
//!   the service reads the issuer's tokens instead of its own, and each
//!   caller is the row of the `User` table the token's subject signs in as.
//! - [`Service`], every session and administration operation, its axum
//!   handlers ([`Service::handler`], [`Service::routes`]) and the router's
//!   [`IdentityAuthenticator`], which hands `admit` and the router a
//!   [`crate::Principal`]. The API key operations (D114) are among them: a
//!   user makes, lists and revokes their own keys with a session, and an
//!   administrator lists and revokes any user's. [`Service::routes`] lists
//!   a set's key routes only when the service turns them on
//!   ([`Service::with_api_keys`], [`Service::with_api_key_administration`]).

mod binding;
mod cimd;
mod config;
mod cookie;
mod cross_origin;
mod descriptor;
mod directory;
mod directory_store;
mod errors;
mod external;
mod handlers;
mod invitations;
mod json;
mod login_rules;
mod oauth;
mod oauth_axum;
mod oauth_protocol;
mod oauth_store;
mod password;
mod permissions;
mod scalars;
mod scim;
mod scim_axum;
mod service;
mod sql;
mod store;
mod time;
mod token;

pub use binding::{API_KEY_MAX_ALLOWED_ADDRESSES, API_KEY_MAX_ALLOWED_ORIGINS};
#[cfg(feature = "http-client")]
pub use cimd::HttpClientMetadataFetcher;
pub use cimd::{
    cache_seconds_of, check_host_addresses, default_metadata_fetcher, is_metadata_document_url,
    is_private_address, metadata_document_url_problem, read_client_metadata, ClientMetadata,
    ClientMetadataError, ClientMetadataFetcher, UnavailableClientMetadataFetcher,
    METADATA_DOCUMENT_DEFAULT_TTL_SECONDS, METADATA_DOCUMENT_MAX_BYTES,
    METADATA_DOCUMENT_MAX_TTL_SECONDS, METADATA_DOCUMENT_TIMEOUT_MS,
};
pub use config::{
    Config, ConfigError, CookieConfig, OAuthConfig, PasswordConfig,
    DEFAULT_API_KEY_MAX_TTL_SECONDS, DEFAULT_SAME_SITE, DEFAULT_SESSION_TTL_SECONDS,
    DEFAULT_TOUCH_INTERVAL_SECONDS, HOST_COOKIE_NAME, PLAIN_COOKIE_NAME, SECURE_COOKIE_NAME,
};
pub use config::{RateLimitsConfig, MAX_RATE_LIMIT_PER_MINUTE};
pub use cross_origin::{check_cross_origin, request_host, CrossOriginRefusal};
pub use descriptor::{
    ApiKeyColumns, ChannelIdentityColumns, CredentialColumns, Descriptor, DescriptorApiKey,
    DescriptorChannelIdentity, DescriptorCredential, DescriptorDirectory, DescriptorDirectorySync,
    DescriptorDirectoryTeam, DescriptorDirectoryTeamMember, DescriptorExternalIdentity,
    DescriptorOAuth, DescriptorRole, DescriptorRoleGrant, DescriptorRoleProposal,
    DescriptorSession, DescriptorTenantMembers, DescriptorUser, DirectorySyncColumns,
    DirectoryTeamColumns, DirectoryTeamMemberColumns, ExternalIdentityColumns, JavaScriptPattern,
    LoginRules, OAuthClientColumns, OAuthCodeColumns, OAuthGrantColumns, OAuthTable,
    OAuthTokenColumns, RoleColumns, RoleGrantColumns, RoleProposalColumns, SessionColumns,
    TenancyDescriptor, TenantMembersColumns, UserColumns, DESCRIPTOR_VERSION,
};
pub use directory::{
    sync_directory, DirectoryGroupEntry, DirectoryListing, DirectoryRefusal, DirectoryRefusalKind,
    DirectorySettings, DirectorySyncError, DirectorySyncResult, DirectoryTeamsWritten,
    DirectoryUserEntry, DirectoryUsersWritten, UserDirectory, DIRECTORY_SECRET_MIN_LENGTH,
};
pub use directory_store::{
    DirectoryList, DirectoryMember, DirectoryMemberKind, DirectoryMembersChange, DirectoryPage,
    DirectoryStore, DirectoryTeam, DirectoryTeamChange, DirectoryTeamFilter, DirectoryUser,
    DirectoryUserChange, DirectoryUserFilter, DirectoryWrite, NewDirectoryTeam, NewDirectoryUser,
};
pub use errors::{
    CODE_CONFLICT, CODE_CROSS_ORIGIN, CODE_FORBIDDEN, CODE_INVALID_CREDENTIALS,
    CODE_INVALID_PERMISSION, CODE_NOT_FOUND, CODE_NOT_PENDING, CODE_PENDING_APPROVAL,
    CODE_UNAUTHORIZED,
};
pub use external::{
    ExternalCaller, ExternalSignIn, ExternalUser, ExternalUsers, EXTERNAL_TOUCH_INTERVAL_SECONDS,
};
#[cfg(feature = "server")]
pub use handlers::{Cors, CorsLayer};
pub use handlers::{
    IdentityAuthenticator, Operation, UserAdministration, UserSessions,
    DEFAULT_USER_ADMINISTRATION_PATH, DEFAULT_USER_SESSIONS_PATH, OPERATIONS,
    OP_APPROVE_OAUTH_REQUEST, OP_APPROVE_ROLE_PROPOSAL, OP_APPROVE_USER, OP_CAPABILITIES,
    OP_CHANGE_PASSWORD, OP_CONFIRM_EMAIL, OP_CREATE_API_KEY, OP_CREATE_ROLE, OP_CREATE_USER,
    OP_DELETE_ROLE, OP_DENY_OAUTH_REQUEST, OP_DENY_ROLE_PROPOSAL, OP_DISABLE_USER, OP_ENABLE_USER,
    OP_GET_OAUTH_REQUEST, OP_GET_USER, OP_GRANT_ROLE, OP_LIST_API_KEYS, OP_LIST_OAUTH_GRANTS,
    OP_LIST_ROLES, OP_LIST_ROLE_PROPOSALS, OP_LIST_SESSIONS, OP_LIST_USERS, OP_LIST_USER_API_KEYS,
    OP_LIST_USER_OAUTH_GRANTS, OP_LOGIN, OP_LOGOUT, OP_ME, OP_REGISTER, OP_REVOKE_API_KEY,
    OP_REVOKE_OAUTH_GRANT, OP_REVOKE_ROLE, OP_REVOKE_SESSION, OP_REVOKE_USER_API_KEY,
    OP_REVOKE_USER_OAUTH_GRANT, OP_ROTATE_API_KEY, OP_SEND_EMAIL_CONFIRMATION,
    OP_SET_USER_PASSWORD, OP_UPDATE_ROLE,
};
pub use invitations::claim_invitations;
pub use login_rules::CompiledLoginRules;
pub use oauth::{
    ApproveOAuthRequestInput, AuthorizeOutcome, ConnectedApp, ConsentSignIn, DenyOAuthRequestInput,
    OAuthAnswer, OAuthClientInfo, OAuthClientsOptions, OAuthDecision, OAuthError, OAuthOptions,
    OAuthRequestView, OAuthServer, DEFAULT_OAUTH_ACCESS_TOKEN_TTL_SECONDS,
    DEFAULT_OAUTH_GRANT_MAX_TTL_SECONDS, DEFAULT_OAUTH_REFRESH_TOKEN_TTL_SECONDS,
    OAUTH_CLIENT_UNUSED_SECONDS, OAUTH_CODE_TTL_SECONDS, OAUTH_REQUEST_TTL_SECONDS,
};
#[cfg(feature = "server")]
pub use oauth_axum::mount_oauth_routes;
pub use oauth_axum::{
    consent_page, consent_page_without_passwords, oauth_base_of, oauth_challenge,
    OAUTH_AUTHORIZE_RATE_LIMIT, OAUTH_DISCOVERY_RATE_LIMIT, OAUTH_REGISTER_RATE_LIMIT,
    OAUTH_REVOKE_RATE_LIMIT, OAUTH_TOKEN_RATE_LIMIT,
};
pub use oauth_protocol::{
    audience_holds, authorization_server_metadata, bearer_challenge, code_challenge_of,
    discovery_paths, is_allowed_redirect, is_code_challenge, is_code_verifier,
    is_loopback_redirect, origin_of, parse_form_urlencoded, path_of, protected_resource_metadata,
    public_base_of, redirect_host, redirect_matches, redirect_with, resource_of, scope_names,
    scopes_of, verify_code_challenge, DiscoveryPaths, OAuthAudience, OAuthMetadataOptions,
    AUTHORIZATION_SERVER_METADATA_PATH, OAUTH_AUTHORIZE_PATH, OAUTH_CONSENT_PATH,
    OAUTH_REGISTER_PATH, OAUTH_RESOURCE_PATH, OAUTH_REVOKE_PATH, OAUTH_TOKEN_PATH,
    OFFLINE_ACCESS_SCOPE, OPENID_CONFIGURATION_PATH, PROTECTED_RESOURCE_METADATA_PATH,
};
pub use oauth_store::{
    NewOAuthRequest, NewOAuthToken, OAuthApproval, OAuthClientKind, OAuthClientRow,
    OAuthGrantRecord, OAuthStore, OAuthTokenKind, OAuthTokenRecord, RedeemedCode,
    StoredOAuthClient, StoredOAuthGrant, StoredOAuthRequest, StoredOAuthToken,
};
pub use password::{
    check_password, hash_password, hash_password_with_salt, verify_password, Argon2Params,
    HashError, MalformedHash, Verified, KEY_BYTES, PASSWORD_SCALAR, SALT_BYTES,
};
pub use permissions::{
    capabilities_of, effective_permissions, narrow_permissions, narrow_roles, uncovered,
    uncovered_user, valid_permission, Route,
};
pub use scalars::{parse_uuid, uuid_to_base62, Scalars};
pub use scim::{
    scim_error, ScimAnswer, ScimMethod, ScimRequest, ScimServer, SCIM_DEFAULT_COUNT,
    SCIM_GROUP_SCHEMA, SCIM_MAX_COUNT, SCIM_PATH, SCIM_USER_SCHEMA,
};
#[cfg(feature = "server")]
pub use scim_axum::mount_scim_routes;
pub use service::{
    Capabilities, ChangePasswordInput, Clock, ConfirmEmailInput, CreateApiKeyInput,
    CreateUserInput, CreatedApiKey, CurrentUser, EmailConfirmation, EmailVerifier, ExternalToken,
    IdentityApiKey, IdentityPrincipal, IdentityRole, IdentityRoleProposal, IdentitySession,
    IdentityUser, Input, IssuedSession, LoginInput, LoginResult, Permits, PushDeviceRevoker,
    RegisterInput, RegisterResult, Registered, Registration, RoleInput, RoleRef, RoleReview,
    Service, SessionUser, SetPasswordInput, API_KEY_MAX_PERMISSIONS, API_KEY_NAME_MAX_LENGTH,
    DEFAULT_PERMISSION_PREFIX, PERMISSION_ROLES_READ, PERMISSION_ROLES_WRITE,
    PERMISSION_USERS_READ, PERMISSION_USERS_WRITE,
};
#[cfg(all(feature = "identity-postgres", feature = "postgres"))]
pub use sql::PostgresPool;
#[cfg(feature = "identity-sqlite")]
pub use sql::Rusqlite;
#[cfg(feature = "identity-postgres")]
pub use sql::TokioPostgres;
pub use sql::{Client, ClientError, Conn, Dialect, SqlStore, SqlValue};
pub use store::{
    login_address, ApiKey, ApiKeyRecord, ExternalSubject, ExternalUserRecord, FirstUser,
    LoginIdentity, LoginIdentityTrust, LoginRecord, NewApiKey, NewRoleProposal, NewSession,
    NewUser, NewUserGrants, OpenInvitation, Role, RoleProposal, Session, SessionRecord, Store,
    StoreError, StoreTenantHostLookup, StoreTenantKeyLookup, TenantStanding, User, CLAIM_LIMIT,
    ROLE_PROPOSAL_KIND_GRANT_ROLE, ROLE_PROPOSAL_KIND_UPDATE_ROLE, ROLE_PROPOSAL_STATUS_APPROVED,
    ROLE_PROPOSAL_STATUS_DENIED, ROLE_PROPOSAL_STATUS_PENDING,
};
pub use time::{format_rfc3339, format_sqlite, parse_timestamp};
pub use token::{
    api_key_from_bytes, api_key_hint, extract_credential, hash_token, is_api_key,
    is_oauth_access_token, is_oauth_refresh_token, is_token, new_api_key, new_oauth_access_token,
    new_oauth_refresh_token, new_token, oauth_access_token_from_bytes,
    oauth_refresh_token_from_bytes, token_from_bytes, Credential, CredentialOutcome, NoRandomness,
    Transport, API_KEY_HINT_LENGTH, API_KEY_LENGTH, API_KEY_PREFIX, OAUTH_ACCESS_TOKEN_PREFIX,
    OAUTH_REFRESH_TOKEN_PREFIX, OAUTH_TOKEN_LENGTH, TOKEN_BYTES, TOKEN_LENGTH,
};
