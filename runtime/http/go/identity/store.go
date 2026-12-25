package identity

import (
	"context"
	"errors"
	"time"
)

// The errors a Store returns, which the service turns into problems.
var (
	// ErrNotFound: no row has the id, token hash or login, or the user has
	// no live API key with the id.
	ErrNotFound = errors.New("identity: not found")
	// ErrLoginTaken: another user has the login, in the login column's
	// case rule.
	ErrLoginTaken = errors.New("identity: the login is taken")
	// ErrRoleNameTaken: another role has the name.
	ErrRoleNameTaken = errors.New("identity: the role name is taken")
	// ErrNoRoles: the schema has no UserRole table.
	ErrNoRoles = errors.New("identity: the schema has no roles")
	// ErrNoAPIKeys: the descriptor names no API key table (D114).
	ErrNoAPIKeys = errors.New("identity: the schema has no API keys")
	// ErrNoAPIKeyBindings: the descriptor's API key table omits allowedOrigins
	// or allowedAddresses columns needed for the requested key bindings.
	ErrNoAPIKeyBindings = errors.New("identity: the API key table has no binding columns")
	// ErrNoRoleProposals: the descriptor names no role proposal table (#625).
	ErrNoRoleProposals = errors.New("identity: the schema has no role proposals")
	// ErrSelfApproval: the proposer attempted to approve their own role proposal (#625).
	ErrSelfApproval = errors.New("identity: the proposer cannot approve their own role proposal")
	// ErrNoOAuth: the descriptor names no OAuth tables (#695).
	ErrNoOAuth = errors.New("identity: the schema has no OAuth tables")
	// ErrGrantExists: Bootstrap found a role grant, so someone holds a
	// role already and the database, or the tenant when grants are a
	// tenant's, is past its first administrator.
	ErrGrantExists = errors.New("identity: a role grant exists")
	// ErrNotPending: ApproveUser found the user not waiting for approval,
	// or ApproveRoleProposal/DenyRoleProposal found the proposal already decided.
	ErrNotPending = errors.New("identity: the user is not pending")
	// ErrTenantAccessDenied: the authenticated user is not an active member
	// of the active tenant (#923).
	ErrTenantAccessDenied = errors.New("identity: tenant access denied")
	// ErrMissingTenant: a tenant-scoped identity operation was called without
	// an active tenant context and without system bypass (#923).
	ErrMissingTenant = errors.New("identity: tenant context required")
)

// The values of RoleProposal.Kind and RoleProposal.Status (#625).
const (
	RoleProposalKindUpdateRole = "updateRole"
	RoleProposalKindGrantRole  = "grantRole"

	RoleProposalStatusPending  = "pending"
	RoleProposalStatusApproved = "approved"
	RoleProposalStatusDenied   = "denied"
)

// InvalidLoginError is a login the login scalar does not parse, or one the
// login field's Validate rules refuse (#1035): Scalar is then empty and Err
// says which rule.
type InvalidLoginError struct {
	Scalar string
	Err    error
}

func (e *InvalidLoginError) Error() string {
	if e.Scalar == "" {
		return "identity: " + e.Err.Error()
	}
	return "identity: the login is not a " + e.Scalar + ": " + e.Err.Error()
}

func (e *InvalidLoginError) Unwrap() error { return e.Err }

// InvalidNameError is a display name the name scalar does not parse.
type InvalidNameError struct {
	Scalar string
	Err    error
}

func (e *InvalidNameError) Error() string {
	return "identity: the name is not a " + e.Scalar + ": " + e.Err.Error()
}

func (e *InvalidNameError) Unwrap() error { return e.Err }

// User is a user as the identity routes show one. Every id is in its key
// scalar's wire form.
type User struct {
	ID    string
	Login string
	Name  string
	// Guest: the column the User trait marks its guests with is set (#1360).
	Guest bool
	// Disabled: the user's credential has disabledAt set.
	Disabled bool
	// Pending: the user's credential has pendingAt set; they wait for an
	// administrator's approval (D81).
	Pending bool
	// Roles are the roles the user holds, by name. GetUser and ListUsers
	// fill them in; other methods leave them nil.
	Roles []Role
}

// LoginRecord is a user and the password hash they sign in with.
type LoginRecord struct {
	User User
	// PasswordHash is the credential's PHC string: empty when the user has
	// no credential, or one with no password.
	PasswordHash string
}

// Session is a session row.
type Session struct {
	ID         string
	UserID     string
	CreatedAt  time.Time
	ExpiresAt  time.Time
	LastSeenAt *time.Time
	RevokedAt  *time.Time
}

// SessionRecord is a session and its user.
type SessionRecord struct {
	Session Session
	User    User
}

// APIKey is an API key row (D114).
type APIKey struct {
	ID        string
	UserID    string
	Name      string
	TokenHint string
	// Permissions are the permissions the key was made with. Nil means
	// every permission its user holds; a list, empty included, means the
	// ones it names.
	Permissions []string
	// AllowedOrigins are the HTTP origins allowed to use the key. Nil means any origin.
	AllowedOrigins []string
	// AllowedAddresses are the client IP addresses or CIDRs allowed to use the key. Nil means any address.
	AllowedAddresses []string
	CreatedAt        time.Time
	ExpiresAt        time.Time
	LastUsedAt       *time.Time
	RevokedAt        *time.Time
}

// APIKeyRecord is an API key and its user.
type APIKeyRecord struct {
	APIKey APIKey
	User   User
}

// OAuthGrant is an OAuth grant row (#695).
type OAuthGrant struct {
	ID       string
	UserID   string
	ClientID string
	// Permissions are the permissions the grant was made with. Nil means
	// every permission its user holds; a list, empty included, means the
	// ones it names.
	Permissions []string
	Resource    string
	CreatedAt   time.Time
	ExpiresAt   time.Time
	LastUsedAt  *time.Time
	RevokedAt   *time.Time
}

// OAuthToken is an OAuth access or refresh token row (#695).
type OAuthToken struct {
	ID        string
	GrantID   string
	Kind      string
	CreatedAt time.Time
	ExpiresAt time.Time
	UsedAt    *time.Time
	RevokedAt *time.Time
}

// OAuthTokenRecord is an OAuth token, its grant, and its user (#695).
type OAuthTokenRecord struct {
	Token OAuthToken
	Grant OAuthGrant
	User  User
}

// Role is a role row.
type Role struct {
	ID          string
	Name        string
	Permissions []string
}

// RoleProposal is a UserRoleProposal row (#625).
type RoleProposal struct {
	ID          string
	Kind        string
	Status      string
	RoleID      string
	UserID      string
	RoleName    string
	Permissions []string
	ProposedBy  string
	ProposedAt  time.Time
	DecidedBy   string
	DecidedAt   *time.Time
}

// NewRoleProposal is a pending role proposal the store creates (#625).
type NewRoleProposal struct {
	Kind        string
	RoleID      string
	UserID      string
	RoleName    string
	Permissions []string
	ProposedBy  string
	ProposedAt  time.Time
}

// NewUser is a user the store creates, with their credential.
type NewUser struct {
	// Login is the login as the caller gave it; the store parses it with
	// the login scalar.
	Login string
	// Name is the display name, written when the name column is not the
	// login's. Empty means the parsed login.
	Name         string
	PasswordHash string
	At           time.Time

	// Pending writes the credential's pendingAt: the user waits for an
	// administrator's approval (ApproveUser) before they sign in (D81).
	Pending bool
	// Roles are the names of the roles the user is granted with their
	// row, each created with no permissions when no role has the name
	// (D81).
	Roles []string
	// First, when no role grant exists yet, makes the user the database's
	// first administrator, as Bootstrap would (D81): never pending, and
	// granted First.Role, created with First.Permissions when no role has
	// the name, beside Roles. Two users created at once make one
	// administrator. When role grants are a tenant's rows (#923) the user is
	// the first of ctx's tenant, and with a @tenantMembers table a member of
	// it, no guest.
	First *FirstUser
	// IdentityTrust is the trust the login's email identity is written
	// with (#815), in the same transaction, when the store keeps login
	// identities and the login is an email address: TrustUnverified when
	// empty, TrustEntered under emailConfirmation: "trusted".
	IdentityTrust string
}

// The trusts a login's email identity is written with (#815), as the
// @channelIdentities table's trust column holds them.
const (
	TrustUnverified = "unverified"
	TrustEntered    = "entered"
	TrustVerified   = "verified"
)

// LoginIdentity is a user's live email channel identity for their login
// (#815), as LoginIdentityStore.LoginIdentity answers it.
type LoginIdentity struct {
	// ID is the channel identity's id in its key's wire form, which the
	// notifier's StartVerification and ConfirmIdentity take.
	ID string
	// Address is the login as LoginAddress normalises it.
	Address string
	// Trust is unverified, verified or entered.
	Trust string
}

// LoginIdentityStore is a Store that writes a login that is an email
// address as its user's email channel identity (#815). SQLStore is one; a
// store that is not keeps no login identities.
type LoginIdentityStore interface {
	// HasLoginIdentities reports whether the descriptor names a channel
	// identity table where a login is written.
	HasLoginIdentities() bool
	// LoginIdentity returns the user's live email identity for their
	// login: the row of kind email whose address is the login and whose
	// principal is the user, not revoked. A user with none has one written
	// with trust, as a sign-in does for a user created before the table
	// was, or whose login changed: a new row, which takes no trust from the
	// old address's. Nil when the store has no such table or the login is
	// no email address; a user that does not exist is ErrNotFound.
	LoginIdentity(ctx context.Context, userID, trust string, at time.Time) (*LoginIdentity, error)
	// ChangeLogin updates a user's login atomically and syncs their
	// login-owned email channel identity (#815): revokes any live
	// login-owned or old-login email identity row, and inserts a new
	// login-owned row for the new address with trust if no live row already
	// exists for it. Changing to the same normalised login is an idempotent
	// no-op. A taken login is ErrLoginTaken, an unparseable login is
	// *InvalidLoginError, and a missing user is ErrNotFound.
	ChangeLogin(ctx context.Context, userID, newLogin, trust string, at time.Time) (User, error)
}

// TenantStore is an optional interface implemented by a Store that supports
// row-level multi-tenancy (#923): active tenant membership checks and tenant
// resolution by host or key. SQLStore implements TenantStore.
type TenantStore interface {
	// HasTenancy reports whether the descriptor declares a @tenant table.
	HasTenancy() bool
	// HasTenantMembers reports whether the descriptor declares a @tenantMembers
	// membership table.
	HasTenantMembers() bool
	// IsTenantMember reports whether userID holds a live (non-revoked)
	// membership row in tenantID.
	IsTenantMember(ctx context.Context, tenantID, userID string) (bool, error)
	// ResolveTenantByHost looks up a tenant ID by its normalized host column.
	ResolveTenantByHost(ctx context.Context, host string) (tenantID string, found bool, err error)
	// ResolveTenantByKey looks up a tenant ID by its primary key column.
	ResolveTenantByKey(ctx context.Context, key string) (tenantID string, found bool, err error)
}

// FirstUser is NewUser.First: the first administrator's role and the
// permissions it is created with.
type FirstUser struct {
	Role        string
	Permissions []string
}

// NewBootstrap is the first administrator Bootstrap creates: a role with
// its permissions, and a user with their credential who holds it.
type NewBootstrap struct {
	Role        string
	Permissions []string
	User        NewUser
}

// NewSession is a session the store creates.
type NewSession struct {
	UserID    string
	TokenHash string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// NewAPIKeyRow is an API key the store creates (D114). NewAPIKey makes the
// key's text, whose HashToken is TokenHash and APIKeyHint is TokenHint.
type NewAPIKeyRow struct {
	UserID    string
	Name      string
	TokenHash string
	TokenHint string
	// Permissions are the permissions the key names, written as a role's
	// are. Nil writes null: every permission its user holds.
	Permissions []string
	// AllowedOrigins are the HTTP origins allowed to use the key. Nil writes null.
	AllowedOrigins []string
	// AllowedAddresses are the client IPs or CIDRs allowed to use the key. Nil writes null.
	AllowedAddresses []string
	CreatedAt        time.Time
	ExpiresAt        time.Time
}

// Store is the identity runtime's storage over the tables the core owns
// and the project's user and role tables. Mutations the user model ties
// together run in one transaction: SetPassword with its revocations,
// SetDisabled with the revocations of a disable, of sessions and API keys
// alike, CreateUser with the credential, DeleteRole with the role's grants,
// and Bootstrap's role, user and grant.
type Store interface {
	// FindLogin finds the user whose login equals login once the login
	// scalar parses it, with their password hash. A login the scalar
	// refuses is an *InvalidLoginError; one no user has is ErrNotFound.
	FindLogin(ctx context.Context, login string) (LoginRecord, error)
	// FindCredential is FindLogin by the user's id.
	FindCredential(ctx context.Context, userID string) (LoginRecord, error)
	// GetUser returns the user with id and their roles.
	GetUser(ctx context.Context, id string) (User, error)
	// ListUsers returns every user with their roles, by login.
	ListUsers(ctx context.Context) ([]User, error)
	// CreateUser creates a user and their credential, and grants them
	// NewUser's roles, in one transaction. The database generates the
	// user's key. A taken login is ErrLoginTaken, and roles without a
	// UserRole table ErrNoRoles. The user it returns holds the roles it
	// granted and is Pending when it wrote pendingAt.
	CreateUser(ctx context.Context, user NewUser) (User, error)
	// ApproveUser clears the credential's pendingAt (D81). A user who is
	// not pending is ErrNotPending.
	ApproveUser(ctx context.Context, userID string) error

	// SetPassword writes the user's password hash and passwordChangedAt,
	// and revokes the user's sessions but keepSession (none when empty).
	SetPassword(ctx context.Context, userID, passwordHash string, at time.Time, keepSession string) error
	// RehashPassword replaces the user's password hash when it is still
	// oldHash, keeping passwordChangedAt: the same password at a new cost.
	RehashPassword(ctx context.Context, userID, oldHash, newHash string) error
	// SetDisabled sets the credential's disabledAt to at, or clears it.
	// Disabling also revokes the user's sessions and their live API keys,
	// which enabling does not bring back.
	SetDisabled(ctx context.Context, userID string, disabled bool, at time.Time) error

	// CreateSession creates a session. The database generates its key.
	CreateSession(ctx context.Context, s NewSession) (Session, error)
	// FindSession returns the session whose token hash is tokenHash, and
	// its user.
	FindSession(ctx context.Context, tokenHash string) (SessionRecord, error)
	// TouchSession sets lastSeenAt to at when it is null or before
	// staleBefore, so concurrent requests write it once.
	TouchSession(ctx context.Context, sessionID string, at, staleBefore time.Time) error
	// RevokeSession sets the session's revokedAt when it is null.
	RevokeSession(ctx context.Context, sessionID string, at time.Time) error
	// ListSessions returns the user's sessions that are not revoked, newest
	// first: by createdAt descending, then by the database's key descending
	// (#656).
	ListSessions(ctx context.Context, userID string) ([]Session, error)
	// RevokeUserSession sets revokedAt on the user's session with sessionID
	// when it is null (#656). A session that does not exist, is another
	// user's or is revoked already is ErrNotFound.
	RevokeUserSession(ctx context.Context, userID, sessionID string, at time.Time) error
	// RevokeUserSessions revokes every live session of the user but
	// exceptSession (none when empty).
	RevokeUserSessions(ctx context.Context, userID, exceptSession string, at time.Time) error

	// HasAPIKeys reports whether the descriptor names an API key table
	// (D114). Without one, FindAPIKey answers ErrNotFound and the other API
	// key methods ErrNoAPIKeys.
	HasAPIKeys() bool
	// CreateAPIKey creates an API key. The database generates its key.
	CreateAPIKey(ctx context.Context, k NewAPIKeyRow) (APIKey, error)
	// FindAPIKey returns the API key whose token hash is tokenHash, and its
	// user.
	FindAPIKey(ctx context.Context, tokenHash string) (APIKeyRecord, error)
	// TouchAPIKey sets lastUsedAt to at when it is null or before
	// staleBefore, so concurrent requests write it once.
	TouchAPIKey(ctx context.Context, keyID string, at, staleBefore time.Time) error
	// ListAPIKeys returns the user's API keys that are not revoked, expired
	// ones included, newest first: by createdAt descending, then by the
	// database's key descending.
	ListAPIKeys(ctx context.Context, userID string) ([]APIKey, error)
	// RevokeAPIKey sets revokedAt on the user's API key with keyID when it
	// is null. A key that does not exist, is another user's or is revoked
	// already is ErrNotFound.
	RevokeAPIKey(ctx context.Context, userID, keyID string, at time.Time) error
	// RotateAPIKey atomically replaces tokenHash and tokenHint on the
	// user's live (non-revoked, non-expired at now) API key with keyID,
	// returning the updated row or ErrNotFound.
	RotateAPIKey(ctx context.Context, userID, keyID, tokenHash, tokenHint string, now time.Time) (APIKey, error)

	// HasOAuth reports whether the descriptor names the OAuth tables (#695).
	// Without them, FindOAuthToken answers ErrNotFound and TouchOAuthGrant
	// ErrNoOAuth.
	HasOAuth() bool
	// FindOAuthToken returns the OAuth token whose token hash is tokenHash,
	// its grant, and its user.
	FindOAuthToken(ctx context.Context, tokenHash string) (OAuthTokenRecord, error)
	// TouchOAuthGrant sets lastUsedAt to at when it is null or before
	// staleBefore, so concurrent requests write it once.
	TouchOAuthGrant(ctx context.Context, grantID string, at, staleBefore time.Time) error

	// HasRoles reports whether the schema has a UserRole table. Without
	// one, UserRoles answers none and the other role methods ErrNoRoles.
	HasRoles() bool
	// UserRoles returns the roles the user holds, by name.
	UserRoles(ctx context.Context, userID string) ([]Role, error)
	// ListRoles returns every role, by name.
	ListRoles(ctx context.Context) ([]Role, error)
	// GetRole returns the role with id.
	GetRole(ctx context.Context, id string) (Role, error)
	// CreateRole creates a role. A taken name is ErrRoleNameTaken.
	CreateRole(ctx context.Context, name string, permissions []string) (Role, error)
	// UpdateRole rewrites a role's name and permissions.
	UpdateRole(ctx context.Context, id, name string, permissions []string) (Role, error)
	// DeleteRole deletes a role and its grants.
	DeleteRole(ctx context.Context, id string) error
	// GrantRole grants the user the role; a role already held stays
	// granted. A user or role that does not exist is ErrNotFound.
	GrantRole(ctx context.Context, userID, roleID string, at time.Time) error
	// RevokeRole revokes the role from the user; one not held stays
	// revoked. A user or role that does not exist is ErrNotFound.
	RevokeRole(ctx context.Context, userID, roleID string) error

	// HasRoleProposals reports whether the descriptor names a role proposal
	// table (#625). Without one, the role proposal methods return
	// ErrNoRoleProposals.
	HasRoleProposals() bool
	// CreateRoleProposal inserts a pending role edit or role grant proposal
	// (#625). A missing role/user is ErrNotFound; a conflicting updateRole
	// name is ErrRoleNameTaken.
	CreateRoleProposal(ctx context.Context, p NewRoleProposal) (RoleProposal, error)
	// ListRoleProposals returns proposals newest first, optionally filtered
	// by status when status is non-empty (#625).
	ListRoleProposals(ctx context.Context, status string) ([]RoleProposal, error)
	// ApproveRoleProposal atomically verifies pending status, refuses
	// self-approval (ErrSelfApproval), applies the role edit or grant, and
	// marks the proposal approved (#625).
	ApproveRoleProposal(ctx context.Context, id, reviewerID string, at time.Time) (RoleProposal, error)
	// DenyRoleProposal atomically verifies pending status and marks the
	// proposal denied (#625).
	DenyRoleProposal(ctx context.Context, id, reviewerID string, at time.Time) (RoleProposal, error)

	// Bootstrap creates a database's first administrator in one
	// transaction: the role with its permissions, the user with their
	// credential, and the grant of the one to the other. It writes nothing
	// when any grant exists (ErrGrantExists), so it runs once per database.
	// When role grants are a tenant's rows (#923) the grant is the one of
	// ctx's tenant and only that tenant's rule it out, so it runs once per
	// tenant; without one it is ErrMissingTenant. With a @tenantMembers
	// table the user becomes a member of that tenant too. It refuses as
	// CreateRole and CreateUser do (ErrRoleNameTaken, ErrLoginTaken,
	// *InvalidLoginError, *InvalidNameError). The user it returns holds the
	// role.
	Bootstrap(ctx context.Context, b NewBootstrap) (Role, User, error)
}
