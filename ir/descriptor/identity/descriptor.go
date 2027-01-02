// Package identity defines the identity descriptor shared by schema
// generators and the Go identity runtime. Its wire contract is documented
// in internal/generator/identitydesc/README.md.
//
// Aliases to unnamed structs retain the Go runtime's original field types
// for callers that assign their own matching structs to columns or tables.
package identity

import "github.com/parable-work/superschematic/ir/descriptor/share"

// Version identifies the identity descriptor format.
const Version = 1

// Descriptor is an identity descriptor as the identity runtimes read it.
// Every table and column is named as the sql generator names it.
type Descriptor struct {
	Version    int        `json:"version"`
	User       User       `json:"user"`
	Session    Session    `json:"session"`
	Credential Credential `json:"credential"`
	// APIKey is the UserApiKey table (D114). A descriptor written before it
	// has none, and a store built from one has no API keys.
	APIKey *APIKey `json:"apiKey,omitempty"`
	// OAuth is the tables of the API's OAuth authorization server (#695).
	// A descriptor written before them has none, and a store built from
	// one serves no OAuth.
	OAuth *OAuth `json:"oauth,omitempty"`
	// Role and RoleGrant are nil when the schema has no UserRole table.
	Role      *Role      `json:"role,omitempty"`
	RoleGrant *RoleGrant `json:"roleGrant,omitempty"`
	// RoleProposal is the UserRoleProposal table (#625). Nil when the
	// schema's UserRole table does not turn review on.
	RoleProposal *RoleProposal `json:"roleProposal,omitempty"`
	// ChannelIdentity is the schema's @channelIdentities table (#815),
	// where a login that is an email address is written as the user's
	// email identity. Nil unless the schema declares one, the login is an
	// email scalar and the user key an Identity.UUID, which the table's
	// principal column holds.
	ChannelIdentity *ChannelIdentity `json:"channelIdentity,omitempty"`
	// Tenancy describes the schema's @tenant table and optional @tenantMembers
	// membership table (#923). Nil when the schema declares no @tenant table.
	Tenancy *Tenancy `json:"tenancy,omitempty"`
	// ExternalIdentity is the UserExternalIdentity table (#1323). Nil
	// unless the project's auth provider signs its users in, which is what
	// adds the table.
	ExternalIdentity *ExternalIdentity `json:"externalIdentity,omitempty"`
	// Directory is the tables the directory sync keeps teams in (#1323).
	// Nil unless the issuer's directory creates the project's users and the
	// schema has a @team table.
	Directory *Directory `json:"directory,omitempty"`
	// Invitation is the @invitations table, and the tables whose rows it
	// invites an address to, which a store writes when it claims a user's
	// invitations (#1360). Nil unless the schema declares one.
	Invitation *Invitation `json:"invitation,omitempty"`
}

// Invitation holds the @invitations table and its targets by type.
type Invitation = share.Invitation

// Directory is the @team and @teamMembers tables of a schema whose teams an
// issuer's directory keeps some of (#1323), and the DirectorySync table,
// which holds a row while the sync writes them.
type Directory struct {
	Team       DirectoryTeam       `json:"team"`
	TeamMember DirectoryTeamMember `json:"teamMember"`
	Sync       DirectorySync       `json:"sync"`
}

// DirectoryTeam is the @team table: its key, the name a group's display
// name is kept in and that field's scalar, and the two columns the sync
// marks a team of the directory's with.
type DirectoryTeam = struct {
	Table      string               `json:"table"`
	NameScalar string               `json:"nameScalar"`
	Columns    DirectoryTeamColumns `json:"columns"`
}

// DirectoryTeamColumns are the @team table's columns the sync reads and
// writes.
type DirectoryTeamColumns = struct {
	Key        string `json:"key"`
	Name       string `json:"name"`
	ExternalID string `json:"externalId"`
	SyncedAt   string `json:"syncedAt"`
}

// DirectoryTeamMember is the @teamMembers table.
type DirectoryTeamMember = struct {
	Table   string                     `json:"table"`
	Columns DirectoryTeamMemberColumns `json:"columns"`
}

// DirectoryTeamMemberColumns are every column of the @teamMembers table.
type DirectoryTeamMemberColumns = struct {
	ID        string `json:"id"`
	Team      string `json:"team"`
	Member    string `json:"member"`
	CreatedAt string `json:"createdAt"`
	SyncedAt  string `json:"syncedAt"`
}

// DirectorySync is the DirectorySync table.
type DirectorySync = struct {
	Table   string               `json:"table"`
	Columns DirectorySyncColumns `json:"columns"`
}

// DirectorySyncColumns are every column of the DirectorySync table.
type DirectorySyncColumns = struct {
	ID        string `json:"id"`
	StartedAt string `json:"startedAt"`
}

// ExternalIdentity is the UserExternalIdentity table the loader adds when
// the project's auth provider signs its users in (#1323).
type ExternalIdentity struct {
	Table   string                  `json:"table"`
	Columns ExternalIdentityColumns `json:"columns"`
}

// ExternalIdentityColumns are every column of the UserExternalIdentity
// table.
type ExternalIdentityColumns = struct {
	ID         string `json:"id"`
	User       string `json:"user"`
	Issuer     string `json:"issuer"`
	Subject    string `json:"subject"`
	CreatedAt  string `json:"createdAt"`
	LastSeenAt string `json:"lastSeenAt"`
	// DeactivatedAt and RemovedAt are present when the issuer's directory
	// creates the project's users, and only then.
	DeactivatedAt string `json:"deactivatedAt,omitempty"`
	RemovedAt     string `json:"removedAt,omitempty"`
}

// Tenancy describes a DB schema's @tenant table and optional @tenantMembers
// membership table (#923) for the identity runtimes.
type Tenancy struct {
	TenantTable string         `json:"tenantTable"`
	TenantKey   string         `json:"tenantKey"`
	HostColumn  string         `json:"hostColumn,omitempty"`
	Members     *TenantMembers `json:"members,omitempty"`
}

// TenantMembers describes the @tenantMembers membership table (#923).
type TenantMembers struct {
	Table   string               `json:"table"`
	Columns TenantMembersColumns `json:"columns"`
}

// TenantMembersColumns are the columns of the @tenantMembers table (#923).
type TenantMembersColumns struct {
	ID        string `json:"id"`
	Tenant    string `json:"tenant"`
	User      string `json:"user"`
	CreatedAt string `json:"createdAt"`
	RevokedAt string `json:"revokedAt"`
	// Guest is the column that says a member is a guest (#1360), present
	// for @tenantMembers({ guests: true }).
	Guest string `json:"guest,omitempty"`
}

// ChannelIdentity is the @channelIdentities table (D153, #815).
type ChannelIdentity struct {
	Table   string                 `json:"table"`
	Columns ChannelIdentityColumns `json:"columns"`
}

// ChannelIdentityColumns are the columns of the @channelIdentities table
// the identity runtime writes and reads a login's identity by.
type ChannelIdentityColumns = struct {
	ID            string `json:"id"`
	Kind          string `json:"kind"`
	Address       string `json:"address"`
	PrincipalKind string `json:"principalKind"`
	Principal     string `json:"principal"`
	Trust         string `json:"trust"`
	VerifiedAt    string `json:"verifiedAt"`
	CreatedAt     string `json:"createdAt"`
	RevokedAt     string `json:"revokedAt"`
	LoginOwned    string `json:"loginOwned,omitempty"`
	// Tenant is the column of the row's tenant, when the table is
	// @tenantScoped (#923).
	Tenant string `json:"tenant,omitempty"`
}

// User is the table with the User trait.
type User struct {
	// Type is the table's type name, the one the generated types carry.
	Type    string      `json:"type"`
	Table   string      `json:"table"`
	Columns UserColumns `json:"columns"`
	// KeyScalar and LoginScalar are the types of the key and login fields
	// as the schema names them ("Identity.UUID", "Contact.Email"), which
	// the runtime parses a key and a login with.
	KeyScalar   string `json:"keyScalar"`
	LoginScalar string `json:"loginScalar"`
	// NameScalar is the type of the name field ("Identity.Name", or a
	// builtin such as "string"), which the runtime checks a display name
	// with before it writes one. It is the login's when the name is the
	// login.
	NameScalar string `json:"nameScalar"`
	// LoginRules are the login field's own Validate rules (#1035), which a
	// store holds a login to before it writes one. Nil when the field
	// declares none.
	LoginRules *LoginRules `json:"loginRules,omitempty"`
}

// LoginRules are the login field's Validate rules that a text value takes:
// its length in characters and its pattern. Each is absent when the field
// does not set it. They hold the scalar's parse of a login, the value the
// column stores.
type LoginRules struct {
	MinLength *int `json:"minLength,omitempty"`
	MaxLength *int `json:"maxLength,omitempty"`
	// Pattern is the pattern as the schema writes it, RE2 syntax, which
	// the Go and Rust stores compile.
	Pattern string `json:"pattern,omitempty"`
	// PatternJavaScript is Pattern as a RegExp that matches what RE2
	// matches (patterndialect), which the TypeScript store compiles: that
	// runtime holds no translator of its own.
	PatternJavaScript *JavaScriptPattern `json:"patternJavaScript,omitempty"`
}

// JavaScriptPattern is the source and the flags of a RegExp.
type JavaScriptPattern struct {
	Source string `json:"source"`
	Flags  string `json:"flags"`
}

// UserColumns are the user table's columns the runtime reads. Name is the
// login's column when the trait names no display name.
type UserColumns = struct {
	Key   string `json:"key"`
	Login string `json:"login"`
	Name  string `json:"name"`
	// Guest is the column that says a user is a guest (#1360), present when
	// the trait names one.
	Guest string `json:"guest,omitempty"`
}

// Session is the Session table the loader adds.
type Session struct {
	Table   string         `json:"table"`
	Columns SessionColumns `json:"columns"`
}

// SessionColumns are every column of the Session table.
type SessionColumns = struct {
	ID         string `json:"id"`
	User       string `json:"user"`
	TokenHash  string `json:"tokenHash"`
	CreatedAt  string `json:"createdAt"`
	ExpiresAt  string `json:"expiresAt"`
	LastSeenAt string `json:"lastSeenAt"`
	RevokedAt  string `json:"revokedAt"`
}

// Credential is the UserCredential table the loader adds.
type Credential struct {
	Table   string            `json:"table"`
	Columns CredentialColumns `json:"columns"`
}

// CredentialColumns are every column of the UserCredential table.
type CredentialColumns = struct {
	ID                string `json:"id"`
	User              string `json:"user"`
	PasswordHash      string `json:"passwordHash"`
	PasswordChangedAt string `json:"passwordChangedAt"`
	DisabledAt        string `json:"disabledAt"`
	PendingAt         string `json:"pendingAt"`
}

// Role is the table with the UserRole trait.
type Role struct {
	Type    string      `json:"type"`
	Table   string      `json:"table"`
	Columns RoleColumns `json:"columns"`
	// KeyScalar is the type of the role table's key field, which the
	// runtime parses a role id with.
	KeyScalar string `json:"keyScalar"`
}

// RoleColumns are the role table's columns the runtime reads and writes.
type RoleColumns = struct {
	Key         string `json:"key"`
	Name        string `json:"name"`
	Permissions string `json:"permissions"`
}

// RoleGrant is the UserRoleGrant table the loader adds beside a UserRole
// table.
type RoleGrant struct {
	Table   string           `json:"table"`
	Columns RoleGrantColumns `json:"columns"`
}

// RoleGrantColumns are every column of the UserRoleGrant table.
type RoleGrantColumns = struct {
	ID        string `json:"id"`
	User      string `json:"user"`
	Role      string `json:"role"`
	GrantedAt string `json:"grantedAt"`
	Tenant    string `json:"tenant,omitempty"`
}

// RoleProposal is the UserRoleProposal table the loader adds beside a
// UserRole table that turns review on (#625).
type RoleProposal struct {
	Table   string              `json:"table"`
	Columns RoleProposalColumns `json:"columns"`
}

// RoleProposalColumns are every column of the UserRoleProposal table.
type RoleProposalColumns = struct {
	ID          string `json:"id"`
	Kind        string `json:"kind"`
	Status      string `json:"status"`
	Role        string `json:"role"`
	User        string `json:"user"`
	RoleName    string `json:"roleName"`
	Permissions string `json:"permissions"`
	ProposedBy  string `json:"proposedBy"`
	ProposedAt  string `json:"proposedAt"`
	DecidedBy   string `json:"decidedBy"`
	DecidedAt   string `json:"decidedAt"`
	Tenant      string `json:"tenant,omitempty"`
}

// APIKey is the UserApiKey table the loader adds (D114).
type APIKey struct {
	Table   string        `json:"table"`
	Columns APIKeyColumns `json:"columns"`
}

// APIKeyColumns are every column of the UserApiKey table.
type APIKeyColumns = struct {
	ID               string `json:"id"`
	User             string `json:"user"`
	Name             string `json:"name"`
	TokenHash        string `json:"tokenHash"`
	TokenHint        string `json:"tokenHint,omitempty"`
	Permissions      string `json:"permissions"`
	AllowedOrigins   string `json:"allowedOrigins,omitempty"`
	AllowedAddresses string `json:"allowedAddresses,omitempty"`
	CreatedAt        string `json:"createdAt"`
	ExpiresAt        string `json:"expiresAt"`
	LastUsedAt       string `json:"lastUsedAt"`
	RevokedAt        string `json:"revokedAt"`
}

// OAuth is the four tables the loader adds for an OAuth authorization
// server (#695).
type OAuth struct {
	Client OAuthClient `json:"client"`
	Grant  OAuthGrant  `json:"grant"`
	Code   OAuthCode   `json:"code"`
	Token  OAuthToken  `json:"token"`
}

// OAuthClient is the OAuthClient table.
type OAuthClient = struct {
	Table   string             `json:"table"`
	Columns OAuthClientColumns `json:"columns"`
}

// OAuthClientColumns are every column of the OAuthClient table.
type OAuthClientColumns = struct {
	ID           string `json:"id"`
	ClientID     string `json:"clientId"`
	Kind         string `json:"kind"`
	Name         string `json:"name"`
	URI          string `json:"uri"`
	RedirectURIs string `json:"redirectUris"`
	CreatedAt    string `json:"createdAt"`
	RefreshedAt  string `json:"refreshedAt"`
	FreshUntil   string `json:"freshUntil"`
	LastUsedAt   string `json:"lastUsedAt"`
}

// OAuthGrant is the OAuthGrant table.
type OAuthGrant = struct {
	Table   string            `json:"table"`
	Columns OAuthGrantColumns `json:"columns"`
}

// OAuthGrantColumns are every column of the OAuthGrant table.
type OAuthGrantColumns = struct {
	ID          string `json:"id"`
	User        string `json:"user"`
	Client      string `json:"client"`
	Permissions string `json:"permissions"`
	Resource    string `json:"resource"`
	CreatedAt   string `json:"createdAt"`
	ExpiresAt   string `json:"expiresAt"`
	LastUsedAt  string `json:"lastUsedAt"`
	RevokedAt   string `json:"revokedAt"`
}

// OAuthCode is the OAuthCode table.
type OAuthCode = struct {
	Table   string           `json:"table"`
	Columns OAuthCodeColumns `json:"columns"`
}

// OAuthCodeColumns are every column of the OAuthCode table.
type OAuthCodeColumns = struct {
	ID            string `json:"id"`
	Client        string `json:"client"`
	User          string `json:"user"`
	Grant         string `json:"grant"`
	RedirectURI   string `json:"redirectUri"`
	CodeChallenge string `json:"codeChallenge"`
	State         string `json:"state"`
	Scope         string `json:"scope"`
	Resource      string `json:"resource"`
	Nonce         string `json:"nonce"`
	CodeHash      string `json:"codeHash"`
	CreatedAt     string `json:"createdAt"`
	ExpiresAt     string `json:"expiresAt"`
	UsedAt        string `json:"usedAt"`
}

// OAuthToken is the OAuthToken table.
type OAuthToken = struct {
	Table   string            `json:"table"`
	Columns OAuthTokenColumns `json:"columns"`
}

// OAuthTokenColumns are every column of the OAuthToken table.
type OAuthTokenColumns = struct {
	ID        string `json:"id"`
	Grant     string `json:"grant"`
	Kind      string `json:"kind"`
	TokenHash string `json:"tokenHash"`
	CreatedAt string `json:"createdAt"`
	ExpiresAt string `json:"expiresAt"`
	UsedAt    string `json:"usedAt"`
	RevokedAt string `json:"revokedAt"`
}
