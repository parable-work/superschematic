//! The identity descriptor a store is built from: the tables that hold a
//! schema's users, sessions, credentials, API keys, roles and grants, and
//! which column plays which part. `internal/generator/identitydesc/README.md` is
//! its contract; the generated Rust types hold it as `IDENTITY_DESCRIPTOR`.

use serde::Deserialize;

use super::login_rules::CompiledLoginRules;
use super::store::StoreError;
use crate::share::ShareInvitation;

/// The descriptor format a store reads.
pub const DESCRIPTOR_VERSION: u32 = 1;

/// A schema's identity descriptor.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Descriptor {
    pub version: u32,
    pub user: DescriptorUser,
    pub session: DescriptorSession,
    pub credential: DescriptorCredential,
    /// Absent in a descriptor written before the `UserApiKey` table
    /// (D114): its store has no API keys.
    #[serde(default, rename = "apiKey")]
    pub api_key: Option<DescriptorApiKey>,
    /// Absent in a descriptor written before the OAuth tables (#695).
    #[serde(default)]
    pub oauth: Option<DescriptorOAuth>,
    /// Absent when the schema has no `UserRole` table, and `role_grant`
    /// with it.
    #[serde(default)]
    pub role: Option<DescriptorRole>,
    #[serde(default, rename = "roleGrant")]
    pub role_grant: Option<DescriptorRoleGrant>,
    /// Absent when the `UserRole` table does not turn review on (#625).
    #[serde(default, rename = "roleProposal")]
    pub role_proposal: Option<DescriptorRoleProposal>,
    /// The schema's `@channelIdentities` table (#815), present when its
    /// login is an email address and its user key an `Identity.UUID`: a
    /// store writes a login there as its user's email identity. Absent in
    /// a descriptor written before #815.
    #[serde(default, rename = "channelIdentity")]
    pub channel_identity: Option<DescriptorChannelIdentity>,
    /// The `UserExternalIdentity` table (#1323), which a schema has when
    /// the project's auth provider signs its users in.
    #[serde(default, rename = "externalIdentity")]
    pub external_identity: Option<DescriptorExternalIdentity>,
    /// The tables the directory sync keeps teams in (#1323). Absent unless
    /// the issuer's directory creates the project's users and the schema has
    /// a `@team` table.
    #[serde(default)]
    pub directory: Option<DescriptorDirectory>,
    /// The schema's `@tenant` table and optional `@tenantMembers` table.
    #[serde(default)]
    pub tenancy: Option<TenancyDescriptor>,
    /// The `@invitations` table, and the tables it invites an address to a
    /// row of (#1360). Absent for a schema without one.
    #[serde(default)]
    pub invitation: Option<ShareInvitation>,
}

/// The schema's `@tenant` table and optional `@tenantMembers` membership table.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct TenancyDescriptor {
    pub tenant_table: String,
    pub tenant_key: String,
    #[serde(default)]
    pub host_column: Option<String>,
    #[serde(default)]
    pub members: Option<DescriptorTenantMembers>,
}

/// The `@tenantMembers` membership table.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DescriptorTenantMembers {
    pub table: String,
    pub columns: TenantMembersColumns,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct TenantMembersColumns {
    pub id: String,
    pub tenant: String,
    pub user: String,
    pub created_at: String,
    pub revoked_at: String,
    /// Whether the member is a guest (#1360). Absent unless the table
    /// marks its guests.
    #[serde(default)]
    pub guest: Option<String>,
}

/// The table with the `User` trait.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct DescriptorUser {
    #[serde(rename = "type")]
    pub type_name: String,
    pub table: String,
    pub columns: UserColumns,
    /// The key field's type: a scalar's canonical name, such as
    /// `Identity.UUID`, or a builtin type.
    pub key_scalar: String,
    /// The login field's scalar, such as `Contact.Email`.
    pub login_scalar: String,
    /// The name field's type, such as `Identity.Name` or `string`.
    pub name_scalar: String,
    /// The login field's own `Validate` rules (#1035). Absent when the
    /// field declares none, and in a descriptor written before them.
    #[serde(default)]
    pub login_rules: Option<LoginRules>,
}

/// The `Validate` rules the schema's login field declares (#1035): the
/// length of a login in characters and the pattern it matches. A store
/// holds the scalar's parse of a login to them before it writes one.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct LoginRules {
    #[serde(default)]
    pub min_length: Option<u32>,
    #[serde(default)]
    pub max_length: Option<u32>,
    /// The schema's pattern, RE2 syntax.
    #[serde(default)]
    pub pattern: Option<String>,
    /// `pattern` as the TypeScript store compiles it. This store reads
    /// `pattern`.
    #[serde(default)]
    pub pattern_java_script: Option<JavaScriptPattern>,
}

/// The source and the flags of a RegExp.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct JavaScriptPattern {
    pub source: String,
    pub flags: String,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct UserColumns {
    pub key: String,
    pub login: String,
    pub name: String,
    /// Whether the user is a guest (#1360). Absent unless the `User` trait
    /// names the field.
    #[serde(default)]
    pub guest: Option<String>,
}

/// The `Session` table the loader adds.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DescriptorSession {
    pub table: String,
    pub columns: SessionColumns,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct SessionColumns {
    pub id: String,
    pub user: String,
    pub token_hash: String,
    pub created_at: String,
    pub expires_at: String,
    pub last_seen_at: String,
    pub revoked_at: String,
}

/// The `UserCredential` table the loader adds.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DescriptorCredential {
    pub table: String,
    pub columns: CredentialColumns,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct CredentialColumns {
    pub id: String,
    pub user: String,
    pub password_hash: String,
    pub password_changed_at: String,
    pub disabled_at: String,
    /// Set while a user waits for an administrator's approval (D81).
    pub pending_at: String,
}

/// The `UserApiKey` table the loader adds (D114).
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DescriptorApiKey {
    pub table: String,
    pub columns: ApiKeyColumns,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct ApiKeyColumns {
    pub id: String,
    pub user: String,
    pub name: String,
    pub token_hash: String,
    /// Optional trailing token hint column (absent in older v1 descriptors).
    #[serde(default)]
    pub token_hint: Option<String>,
    /// Null for a key that holds every permission of its user, and the
    /// list a key names otherwise, stored as a role's are.
    pub permissions: String,
    /// Optional allowed origins column (absent in older v1 descriptors).
    #[serde(default)]
    pub allowed_origins: Option<String>,
    /// Optional allowed addresses column (absent in older v1 descriptors).
    #[serde(default)]
    pub allowed_addresses: Option<String>,
    pub created_at: String,
    pub expires_at: String,
    pub last_used_at: String,
    pub revoked_at: String,
}

/// The four tables of an OAuth authorization server (#695).
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DescriptorOAuth {
    pub client: OAuthTable<OAuthClientColumns>,
    pub grant: OAuthTable<OAuthGrantColumns>,
    pub code: OAuthTable<OAuthCodeColumns>,
    pub token: OAuthTable<OAuthTokenColumns>,
}

/// One OAuth table and its columns.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct OAuthTable<C> {
    pub table: String,
    pub columns: C,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct OAuthClientColumns {
    pub id: String,
    pub client_id: String,
    pub kind: String,
    pub name: String,
    pub uri: String,
    pub redirect_uris: String,
    pub created_at: String,
    pub refreshed_at: String,
    pub fresh_until: String,
    pub last_used_at: String,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct OAuthGrantColumns {
    pub id: String,
    pub user: String,
    pub client: String,
    pub permissions: String,
    pub resource: String,
    pub created_at: String,
    pub expires_at: String,
    pub last_used_at: String,
    pub revoked_at: String,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct OAuthCodeColumns {
    pub id: String,
    pub client: String,
    pub user: String,
    pub grant: String,
    pub redirect_uri: String,
    pub code_challenge: String,
    pub state: String,
    pub scope: String,
    pub resource: String,
    pub nonce: String,
    pub code_hash: String,
    pub created_at: String,
    pub expires_at: String,
    pub used_at: String,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct OAuthTokenColumns {
    pub id: String,
    pub grant: String,
    pub kind: String,
    pub token_hash: String,
    pub created_at: String,
    pub expires_at: String,
    pub used_at: String,
    pub revoked_at: String,
}

/// The table with the `UserRole` trait.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct DescriptorRole {
    #[serde(rename = "type")]
    pub type_name: String,
    pub table: String,
    pub columns: RoleColumns,
    /// The role table's key field's type, as `user.keyScalar` is the user
    /// table's.
    pub key_scalar: String,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct RoleColumns {
    pub key: String,
    pub name: String,
    pub permissions: String,
}

/// The `UserRoleGrant` table the loader adds beside a `UserRole` table.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct DescriptorRoleGrant {
    pub table: String,
    pub columns: RoleGrantColumns,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct RoleGrantColumns {
    pub id: String,
    pub user: String,
    pub role: String,
    pub granted_at: String,
    /// Optional tenant foreign-key column when role grants are tenant-scoped.
    #[serde(default)]
    pub tenant: Option<String>,
}

/// The `UserRoleProposal` table the loader adds beside a `UserRole` table
/// that turns review on (#625).
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct DescriptorRoleProposal {
    pub table: String,
    pub columns: RoleProposalColumns,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct RoleProposalColumns {
    pub id: String,
    pub kind: String,
    pub status: String,
    pub role: String,
    pub user: String,
    pub role_name: String,
    pub permissions: String,
    pub proposed_by: String,
    pub proposed_at: String,
    pub decided_by: String,
    pub decided_at: String,
    /// Optional tenant foreign-key column when role proposals are tenant-scoped.
    #[serde(default)]
    pub tenant: Option<String>,
}

/// The `@channelIdentities` table (D153, #815).
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct DescriptorChannelIdentity {
    pub table: String,
    pub columns: ChannelIdentityColumns,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct ChannelIdentityColumns {
    pub id: String,
    pub kind: String,
    pub address: String,
    pub principal_kind: String,
    pub principal: String,
    pub trust: String,
    pub verified_at: String,
    pub created_at: String,
    pub revoked_at: String,
    /// Optional login-owned marker column (absent in older v1 descriptors).
    #[serde(default)]
    pub login_owned: Option<String>,
    /// The column of the row's tenant, when the table is `@tenantScoped`
    /// (#923); absent when it is not, and in older v1 descriptors.
    #[serde(default)]
    pub tenant: Option<String>,
}

/// The `UserExternalIdentity` table (#1323): the subjects of external
/// issuers and the users they sign in as.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct DescriptorExternalIdentity {
    pub table: String,
    pub columns: ExternalIdentityColumns,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct ExternalIdentityColumns {
    pub id: String,
    pub user: String,
    pub issuer: String,
    pub subject: String,
    pub created_at: String,
    pub last_seen_at: String,
    /// Both present when the issuer's directory creates the project's
    /// users, and both absent otherwise.
    #[serde(default)]
    pub deactivated_at: Option<String>,
    #[serde(default)]
    pub removed_at: Option<String>,
}

/// The tables the directory sync keeps teams in (#1323).
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct DescriptorDirectory {
    pub team: DescriptorDirectoryTeam,
    pub team_member: DescriptorDirectoryTeamMember,
    pub sync: DescriptorDirectorySync,
}

/// The `@team` table, with the columns that mark a row the directory's.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct DescriptorDirectoryTeam {
    pub table: String,
    pub name_scalar: String,
    pub columns: DirectoryTeamColumns,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct DirectoryTeamColumns {
    pub key: String,
    pub name: String,
    pub external_id: String,
    pub synced_at: String,
}

/// The `@teamMembers` table.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DescriptorDirectoryTeamMember {
    pub table: String,
    pub columns: DirectoryTeamMemberColumns,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct DirectoryTeamMemberColumns {
    pub id: String,
    pub team: String,
    pub member: String,
    pub created_at: String,
    pub synced_at: String,
}

/// The table that holds a row while the sync writes.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DescriptorDirectorySync {
    pub table: String,
    pub columns: DirectorySyncColumns,
}

#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "camelCase", deny_unknown_fields)]
pub struct DirectorySyncColumns {
    pub id: String,
    pub started_at: String,
}

impl Descriptor {
    /// Reads an identity descriptor. It refuses any version but 1, unknown
    /// members, an empty name, a role table without its grant table or the
    /// other way round, a role proposal table without roles, and a name
    /// holding a NUL, which no quoting carries. A descriptor without
    /// `apiKey` is one written before D114, one without `oauth` one
    /// written before #695, and one without `channelIdentity` one written
    /// before #815; each is read as it was.
    pub fn parse(json: &str) -> Result<Descriptor, StoreError> {
        let descriptor: Descriptor =
            serde_json::from_str(json).map_err(|err| StoreError::Descriptor(err.to_string()))?;
        if descriptor.version != DESCRIPTOR_VERSION {
            return Err(StoreError::Descriptor(format!(
                "version {}, want {DESCRIPTOR_VERSION}",
                descriptor.version
            )));
        }
        if descriptor.role.is_some() != descriptor.role_grant.is_some() {
            return Err(StoreError::Descriptor(
                "role and roleGrant are present together or not at all".to_owned(),
            ));
        }
        if descriptor
            .external_identity
            .as_ref()
            .is_some_and(|x| x.columns.deactivated_at.is_some() != x.columns.removed_at.is_some())
        {
            return Err(StoreError::Descriptor(
                "externalIdentity.columns names one of deactivatedAt and removedAt, which the directory sync writes together"
                    .to_owned(),
            ));
        }
        if descriptor.role_proposal.is_some() && descriptor.role.is_none() {
            return Err(StoreError::Descriptor(
                "roleProposal requires role and roleGrant".to_owned(),
            ));
        }
        CompiledLoginRules::compile(descriptor.user.login_rules.as_ref())
            .map_err(StoreError::Descriptor)?;
        if let Some(invitation) = &descriptor.invitation {
            invitation.check().map_err(StoreError::Descriptor)?;
        }
        let mut names = descriptor.names();
        names.sort_by_key(|(member, _)| *member);
        for (member, name) in names {
            if name.is_empty() {
                return Err(StoreError::Descriptor(format!("{member} is empty")));
            }
            if name.contains('\0') {
                return Err(StoreError::Descriptor(format!("{member} holds a NUL")));
            }
        }
        Ok(descriptor)
    }

    fn names(&self) -> Vec<(&'static str, &str)> {
        let (u, s, c) = (&self.user, &self.session, &self.credential);
        let mut names = vec![
            ("user.type", u.type_name.as_str()),
            ("user.table", &u.table),
            ("user.columns.key", &u.columns.key),
            ("user.columns.login", &u.columns.login),
            ("user.columns.name", &u.columns.name),
            ("user.keyScalar", &u.key_scalar),
            ("user.loginScalar", &u.login_scalar),
            ("user.nameScalar", &u.name_scalar),
            ("session.table", &s.table),
            ("session.columns.id", &s.columns.id),
            ("session.columns.user", &s.columns.user),
            ("session.columns.tokenHash", &s.columns.token_hash),
            ("session.columns.createdAt", &s.columns.created_at),
            ("session.columns.expiresAt", &s.columns.expires_at),
            ("session.columns.lastSeenAt", &s.columns.last_seen_at),
            ("session.columns.revokedAt", &s.columns.revoked_at),
            ("credential.table", &c.table),
            ("credential.columns.id", &c.columns.id),
            ("credential.columns.user", &c.columns.user),
            ("credential.columns.passwordHash", &c.columns.password_hash),
            (
                "credential.columns.passwordChangedAt",
                &c.columns.password_changed_at,
            ),
            ("credential.columns.disabledAt", &c.columns.disabled_at),
            ("credential.columns.pendingAt", &c.columns.pending_at),
        ];
        if let Some(col) = &u.columns.guest {
            names.push(("user.columns.guest", col));
        }
        if let Some(k) = &self.api_key {
            names.extend([
                ("apiKey.table", k.table.as_str()),
                ("apiKey.columns.id", &k.columns.id),
                ("apiKey.columns.user", &k.columns.user),
                ("apiKey.columns.name", &k.columns.name),
                ("apiKey.columns.tokenHash", &k.columns.token_hash),
                ("apiKey.columns.permissions", &k.columns.permissions),
                ("apiKey.columns.createdAt", &k.columns.created_at),
                ("apiKey.columns.expiresAt", &k.columns.expires_at),
                ("apiKey.columns.lastUsedAt", &k.columns.last_used_at),
                ("apiKey.columns.revokedAt", &k.columns.revoked_at),
            ]);
            if let Some(col) = &k.columns.token_hint {
                names.push(("apiKey.columns.tokenHint", col));
            }
            if let Some(col) = &k.columns.allowed_origins {
                names.push(("apiKey.columns.allowedOrigins", col));
            }
            if let Some(col) = &k.columns.allowed_addresses {
                names.push(("apiKey.columns.allowedAddresses", col));
            }
        }
        if let Some(o) = &self.oauth {
            let (c, g, k, t) = (&o.client, &o.grant, &o.code, &o.token);
            names.extend([
                ("oauth.client.table", c.table.as_str()),
                ("oauth.client.columns.id", &c.columns.id),
                ("oauth.client.columns.clientId", &c.columns.client_id),
                ("oauth.client.columns.kind", &c.columns.kind),
                ("oauth.client.columns.name", &c.columns.name),
                ("oauth.client.columns.uri", &c.columns.uri),
                (
                    "oauth.client.columns.redirectUris",
                    &c.columns.redirect_uris,
                ),
                ("oauth.client.columns.createdAt", &c.columns.created_at),
                ("oauth.client.columns.refreshedAt", &c.columns.refreshed_at),
                ("oauth.client.columns.freshUntil", &c.columns.fresh_until),
                ("oauth.client.columns.lastUsedAt", &c.columns.last_used_at),
                ("oauth.grant.table", &g.table),
                ("oauth.grant.columns.id", &g.columns.id),
                ("oauth.grant.columns.user", &g.columns.user),
                ("oauth.grant.columns.client", &g.columns.client),
                ("oauth.grant.columns.permissions", &g.columns.permissions),
                ("oauth.grant.columns.resource", &g.columns.resource),
                ("oauth.grant.columns.createdAt", &g.columns.created_at),
                ("oauth.grant.columns.expiresAt", &g.columns.expires_at),
                ("oauth.grant.columns.lastUsedAt", &g.columns.last_used_at),
                ("oauth.grant.columns.revokedAt", &g.columns.revoked_at),
                ("oauth.code.table", &k.table),
                ("oauth.code.columns.id", &k.columns.id),
                ("oauth.code.columns.client", &k.columns.client),
                ("oauth.code.columns.user", &k.columns.user),
                ("oauth.code.columns.grant", &k.columns.grant),
                ("oauth.code.columns.redirectUri", &k.columns.redirect_uri),
                (
                    "oauth.code.columns.codeChallenge",
                    &k.columns.code_challenge,
                ),
                ("oauth.code.columns.state", &k.columns.state),
                ("oauth.code.columns.scope", &k.columns.scope),
                ("oauth.code.columns.resource", &k.columns.resource),
                ("oauth.code.columns.nonce", &k.columns.nonce),
                ("oauth.code.columns.codeHash", &k.columns.code_hash),
                ("oauth.code.columns.createdAt", &k.columns.created_at),
                ("oauth.code.columns.expiresAt", &k.columns.expires_at),
                ("oauth.code.columns.usedAt", &k.columns.used_at),
                ("oauth.token.table", &t.table),
                ("oauth.token.columns.id", &t.columns.id),
                ("oauth.token.columns.grant", &t.columns.grant),
                ("oauth.token.columns.kind", &t.columns.kind),
                ("oauth.token.columns.tokenHash", &t.columns.token_hash),
                ("oauth.token.columns.createdAt", &t.columns.created_at),
                ("oauth.token.columns.expiresAt", &t.columns.expires_at),
                ("oauth.token.columns.usedAt", &t.columns.used_at),
                ("oauth.token.columns.revokedAt", &t.columns.revoked_at),
            ]);
        }
        if let (Some(r), Some(g)) = (&self.role, &self.role_grant) {
            names.extend([
                ("role.type", r.type_name.as_str()),
                ("role.table", &r.table),
                ("role.columns.key", &r.columns.key),
                ("role.columns.name", &r.columns.name),
                ("role.columns.permissions", &r.columns.permissions),
                ("role.keyScalar", &r.key_scalar),
                ("roleGrant.table", &g.table),
                ("roleGrant.columns.id", &g.columns.id),
                ("roleGrant.columns.user", &g.columns.user),
                ("roleGrant.columns.role", &g.columns.role),
                ("roleGrant.columns.grantedAt", &g.columns.granted_at),
            ]);
            if let Some(col) = &g.columns.tenant {
                names.push(("roleGrant.columns.tenant", col));
            }
        }
        if let Some(p) = &self.role_proposal {
            names.extend([
                ("roleProposal.table", p.table.as_str()),
                ("roleProposal.columns.id", &p.columns.id),
                ("roleProposal.columns.kind", &p.columns.kind),
                ("roleProposal.columns.status", &p.columns.status),
                ("roleProposal.columns.role", &p.columns.role),
                ("roleProposal.columns.user", &p.columns.user),
                ("roleProposal.columns.roleName", &p.columns.role_name),
                ("roleProposal.columns.permissions", &p.columns.permissions),
                ("roleProposal.columns.proposedBy", &p.columns.proposed_by),
                ("roleProposal.columns.proposedAt", &p.columns.proposed_at),
                ("roleProposal.columns.decidedBy", &p.columns.decided_by),
                ("roleProposal.columns.decidedAt", &p.columns.decided_at),
            ]);
            if let Some(col) = &p.columns.tenant {
                names.push(("roleProposal.columns.tenant", col));
            }
        }
        if let Some(ci) = &self.channel_identity {
            names.extend([
                ("channelIdentity.table", ci.table.as_str()),
                ("channelIdentity.columns.id", &ci.columns.id),
                ("channelIdentity.columns.kind", &ci.columns.kind),
                ("channelIdentity.columns.address", &ci.columns.address),
                (
                    "channelIdentity.columns.principalKind",
                    &ci.columns.principal_kind,
                ),
                ("channelIdentity.columns.principal", &ci.columns.principal),
                ("channelIdentity.columns.trust", &ci.columns.trust),
                (
                    "channelIdentity.columns.verifiedAt",
                    &ci.columns.verified_at,
                ),
                ("channelIdentity.columns.createdAt", &ci.columns.created_at),
                ("channelIdentity.columns.revokedAt", &ci.columns.revoked_at),
            ]);
            if let Some(col) = &ci.columns.login_owned {
                names.push(("channelIdentity.columns.loginOwned", col));
            }
            if let Some(col) = &ci.columns.tenant {
                names.push(("channelIdentity.columns.tenant", col));
            }
        }
        if let Some(x) = &self.external_identity {
            names.extend([
                ("externalIdentity.table", x.table.as_str()),
                ("externalIdentity.columns.id", &x.columns.id),
                ("externalIdentity.columns.user", &x.columns.user),
                ("externalIdentity.columns.issuer", &x.columns.issuer),
                ("externalIdentity.columns.subject", &x.columns.subject),
                ("externalIdentity.columns.createdAt", &x.columns.created_at),
                (
                    "externalIdentity.columns.lastSeenAt",
                    &x.columns.last_seen_at,
                ),
            ]);
            if let Some(col) = &x.columns.deactivated_at {
                names.push(("externalIdentity.columns.deactivatedAt", col));
            }
            if let Some(col) = &x.columns.removed_at {
                names.push(("externalIdentity.columns.removedAt", col));
            }
        }
        if let Some(d) = &self.directory {
            let (t, m, s) = (&d.team, &d.team_member, &d.sync);
            names.extend([
                ("directory.team.table", t.table.as_str()),
                ("directory.team.nameScalar", &t.name_scalar),
                ("directory.team.columns.key", &t.columns.key),
                ("directory.team.columns.name", &t.columns.name),
                ("directory.team.columns.externalId", &t.columns.external_id),
                ("directory.team.columns.syncedAt", &t.columns.synced_at),
                ("directory.teamMember.table", &m.table),
                ("directory.teamMember.columns.id", &m.columns.id),
                ("directory.teamMember.columns.team", &m.columns.team),
                ("directory.teamMember.columns.member", &m.columns.member),
                (
                    "directory.teamMember.columns.createdAt",
                    &m.columns.created_at,
                ),
                (
                    "directory.teamMember.columns.syncedAt",
                    &m.columns.synced_at,
                ),
                ("directory.sync.table", &s.table),
                ("directory.sync.columns.id", &s.columns.id),
                ("directory.sync.columns.startedAt", &s.columns.started_at),
            ]);
        }
        if let Some(t) = &self.tenancy {
            names.extend([
                ("tenancy.tenantTable", t.tenant_table.as_str()),
                ("tenancy.tenantKey", t.tenant_key.as_str()),
            ]);
            if let Some(col) = &t.host_column {
                names.push(("tenancy.hostColumn", col));
            }
            if let Some(m) = &t.members {
                names.extend([
                    ("tenancy.members.table", m.table.as_str()),
                    ("tenancy.members.columns.id", &m.columns.id),
                    ("tenancy.members.columns.tenant", &m.columns.tenant),
                    ("tenancy.members.columns.user", &m.columns.user),
                    ("tenancy.members.columns.createdAt", &m.columns.created_at),
                    ("tenancy.members.columns.revokedAt", &m.columns.revoked_at),
                ]);
                if let Some(col) = &m.columns.guest {
                    names.push(("tenancy.members.columns.guest", col));
                }
            }
        }
        names
    }
}

/// A name quoted as every dialect the store speaks reads it: a double
/// quote, the name with each double quote doubled, and a double quote.
pub(crate) fn quote(name: &str) -> String {
    format!("\"{}\"", name.replace('"', "\"\""))
}
