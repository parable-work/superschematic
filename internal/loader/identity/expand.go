// Package identity expands the core user model's traits (D50) of a
// verified schema into ordinary tables, as the version graph expansion does
// for a version graph. A schema whose User table holds the project's users
// gets the Session, UserCredential and UserApiKey (D114) tables beside it,
// the four tables of an OAuth authorization server (#695), and, when it
// also has a UserRole table, UserRoleGrant. A project whose auth provider
// signs its users in gets UserExternalIdentity too (#1323, Options).
// ir/identity.go names every table and field.
//
// The OAuth tables are added beside every User table, as UserApiKey is,
// whether or not an API turns @userSessions({ oauth }) on: a database
// schema loads apart from the APIs whose authDb it is, and an empty table
// costs nothing.
//
// The sql, orm and types generators emit the result with no identity
// specific code. Every type, field and index the expansion adds carries
// ir.OriginIdentity, so the schema writer can skip it and write the traits
// instead.
package identity

import (
	ir "github.com/parable-work/superschematic/ir"
)

// Options are what the expansion reads beside the schema.
type Options struct {
	// ExternalUsers adds UserExternalIdentity (#1323): the project's auth
	// provider signs its users in with another issuer's tokens
	// (registry.Registry.ExternalUsers). Without it the table is not added
	// and its name is not reserved, so no other project's schema changes.
	ExternalUsers bool
	// DirectoryUsers adds what the directory sync writes (#1323): the
	// issuer's directory creates the project's users
	// (registry.Registry.DirectoryUsers). It is set only with
	// ExternalUsers.
	DirectoryUsers bool
}

// Tables are the tables the expansion can add to every schema with a User
// table, in the order it adds them. TablesFor adds the one an option does.
// A schema with a User table reserves every name, UserRoleGrant and
// UserRoleProposal included.
var Tables = []string{
	ir.IdentitySessionTable, ir.IdentityCredentialTable, ir.IdentityAPIKeyTable,
	ir.IdentityOAuthClientTable, ir.IdentityOAuthGrantTable, ir.IdentityOAuthCodeTable, ir.IdentityOAuthTokenTable,
	ir.IdentityRoleGrantTable, ir.IdentityRoleProposalTable,
}

// TablesFor are the tables the expansion can add under opts.
func TablesFor(opts Options) []string {
	if !opts.ExternalUsers {
		return Tables
	}
	tables := append(append([]string{}, Tables...), ir.IdentityExternalIdentityTable)
	if opts.DirectoryUsers {
		tables = append(tables, ir.IdentityDirectorySyncTable)
	}
	return tables
}

// Scalars the added fields use.
const (
	uuidScalar     = "Identity.UUID"
	dateTimeScalar = "Temporal.DateTime"
	sha256Scalar   = "Crypto.SHA256"
)

// keyField is the key of every added table.
const keyField = "id"

const (
	cascade = "CASCADE"
	setNull = "SET NULL"
)

// roleProposalStatusIndex indexes UserRoleProposal by status so listing
// pending proposals does not scan decided rows (#625).
func roleProposalStatusIndex() ir.IndexDef {
	return ir.IndexDef{
		Keys:   ir.IndexKeys(ir.IdentityRoleProposalStatusField),
		Name:   "status",
		Origin: ir.OriginIdentity,
	}
}

// grantIndex is UserRoleGrant's unique (user, role) index: a user holds a
// role once. Each call returns a fresh key slice, so no schema shares it.
func grantIndex() ir.IndexDef {
	return ir.IndexDef{
		Keys:   ir.IndexKeys(ir.IdentityRoleGrantUserField, ir.IdentityRoleGrantRoleField),
		Unique: true,
		Name:   "user_role",
		Origin: ir.OriginIdentity,
	}
}

// sessionUserIndex indexes Session by its user, so revoking every session
// of a user, and the cascade from a deleted user, find them without a scan.
// The other tables need none: UserCredential's user is unique, and
// UserRoleGrant's (user, role) index leads with the user.
func sessionUserIndex() ir.IndexDef {
	return ir.IndexDef{
		Keys:   ir.IndexKeys(ir.IdentitySessionUserField),
		Name:   "user",
		Origin: ir.OriginIdentity,
	}
}

// apiKeyUserIndex indexes UserApiKey by its user, as Session is: a user's
// keys are listed and revoked by it.
func apiKeyUserIndex() ir.IndexDef {
	return ir.IndexDef{
		Keys:   ir.IndexKeys(ir.IdentityAPIKeyUserField),
		Name:   "user",
		Origin: ir.OriginIdentity,
	}
}

// oauthGrantUserIndex indexes OAuthGrant by its user, whose grants are
// listed and revoked by it (#695).
func oauthGrantUserIndex() ir.IndexDef {
	return ir.IndexDef{
		Keys:   ir.IndexKeys(ir.IdentityOAuthGrantUserField),
		Name:   "user",
		Origin: ir.OriginIdentity,
	}
}

// oauthTokenGrantIndex indexes OAuthToken by its grant, whose tokens a
// revocation ends together (#695).
func oauthTokenGrantIndex() ir.IndexDef {
	return ir.IndexDef{
		Keys:   ir.IndexKeys(ir.IdentityOAuthTokenGrantField),
		Name:   "grant",
		Origin: ir.OriginIdentity,
	}
}

// externalIdentitySubjectIndex is UserExternalIdentity's unique (issuer,
// subject) index (#1323): a request's token finds its user by it, and two
// first sign-ins at once make one user.
func externalIdentitySubjectIndex() ir.IndexDef {
	return ir.IndexDef{
		Keys:   ir.IndexKeys(ir.IdentityExternalIdentityIssuerField, ir.IdentityExternalIdentitySubjectField),
		Unique: true,
		Name:   "issuer_subject",
		Origin: ir.OriginIdentity,
	}
}

// externalIdentityUserIndex indexes UserExternalIdentity by its user, whose
// identities a link reads and a deleted user's cascade removes (#1323).
func externalIdentityUserIndex() ir.IndexDef {
	return ir.IndexDef{
		Keys:   ir.IndexKeys(ir.IdentityExternalIdentityUserField),
		Name:   "user",
		Origin: ir.OriginIdentity,
	}
}

// GeneratedIndex is an index the expansion adds: the type whose table
// holds it, and the index.
type GeneratedIndex struct {
	Type  string
	Index ir.IndexDef
}

// Indexes returns the indexes the expansion of schema under opts adds, so
// verification can refuse an authored index of the same name.
func Indexes(schema *ir.Schema, opts Options) []GeneratedIndex {
	if schema.UserTable() == nil {
		return nil
	}
	indexes := []GeneratedIndex{
		{ir.IdentitySessionTable, sessionUserIndex()},
		{ir.IdentityAPIKeyTable, apiKeyUserIndex()},
		{ir.IdentityOAuthGrantTable, oauthGrantUserIndex()},
		{ir.IdentityOAuthTokenTable, oauthTokenGrantIndex()},
	}
	if opts.ExternalUsers {
		indexes = append(indexes,
			GeneratedIndex{ir.IdentityExternalIdentityTable, externalIdentitySubjectIndex()},
			GeneratedIndex{ir.IdentityExternalIdentityTable, externalIdentityUserIndex()},
		)
	}
	if role := schema.UserRoleTable(); role != nil {
		indexes = append(indexes, GeneratedIndex{ir.IdentityRoleGrantTable, grantIndex()})
		if role.UserRole != nil && role.UserRole.Review != nil {
			indexes = append(indexes, GeneratedIndex{ir.IdentityRoleProposalTable, roleProposalStatusIndex()})
		}
	}
	return indexes
}

// Expand adds the tables of the user model of schema, when it has a User
// table, as opts says. It assumes the traits passed verification. It returns the scalar
// names the added fields use, so the caller can hydrate any the schema did
// not already reference.
func Expand(schema *ir.Schema, opts Options) []string {
	user := schema.UserTable()
	if user == nil {
		return nil
	}
	if schema.HasTenancy() && !user.TenantScoped {
		user.TenantGlobal = true
	}
	m := &model{schema: schema, user: user}
	m.addSession()
	m.addCredential()
	m.addAPIKey()
	m.addOAuth()
	if opts.ExternalUsers {
		m.addExternalIdentity(opts.DirectoryUsers)
	}
	if opts.DirectoryUsers {
		m.addDirectoryTeams()
	}
	if role := schema.UserRoleTable(); role != nil {
		m.addRoleGrant(role)
		if role.UserRole != nil && role.UserRole.Review != nil {
			m.addRoleProposal(role)
		}
	}
	scalars := []string{uuidScalar, dateTimeScalar, sha256Scalar}
	for _, name := range scalars {
		if schema.Scalars[name] == nil {
			schema.Scalars[name] = &ir.ScalarDef{Name: name}
		}
	}
	return scalars
}

// model holds what the expansion reads.
type model struct {
	schema *ir.Schema
	user   *ir.TypeDef
}

// addSession adds Session: one row per signed-in session. The database
// keeps the SHA-256 of the session's token, never the token. A session ends
// at expiresAt or when revokedAt is set, which is not a soft delete, so the
// ORM's soft-delete filter never hides a revoked session (D33).
func (m *model) addSession() {
	td := &ir.TypeDef{
		Name:    ir.IdentitySessionTable,
		Comment: "A signed-in session: the user it signs in, the SHA-256 of its token, and when it ends.",
		Fields: []*ir.FieldDef{
			keyFieldDef(),
			relation(ir.IdentitySessionUserField, m.user.Name, "The user the session signs in."),
			{
				Name:     ir.IdentitySessionTokenHashField,
				Comment:  "The SHA-256 of the session's token, which only the client holds.",
				TypeRef:  ir.TypeRef{Name: sha256Scalar},
				Required: true,
				Unique:   true,
			},
			dateTime(ir.IdentitySessionCreatedAtField, true, ""),
			dateTime(ir.IdentitySessionExpiresAtField, true, "When the session ends."),
			dateTime(ir.IdentitySessionLastSeenAtField, false, "When the session last authenticated a request, written at most once a minute."),
			dateTime(ir.IdentitySessionRevokedAtField, false, "When the session was revoked, by logout or by a change to its user."),
		},
		Indexes: []ir.IndexDef{sessionUserIndex()},
	}
	m.addType(td)
}

// addCredential adds UserCredential: a user's password hash, apart from the
// user row so that no @source view or select of every column exposes it.
func (m *model) addCredential() {
	user := relation(ir.IdentityCredentialUserField, m.user.Name, "The user the credential signs in; a user has one.")
	user.Unique = true
	td := &ir.TypeDef{
		Name:    ir.IdentityCredentialTable,
		Comment: "A user's password hash, kept apart from the user row.",
		Fields: []*ir.FieldDef{
			keyFieldDef(),
			user,
			{
				Name:     ir.IdentityCredentialPasswordHashField,
				Comment:  "The password's argon2id hash, a PHC string.",
				TypeRef:  ir.TypeRef{Name: "string"},
				Required: true,
				Secret:   true,
			},
			dateTime(ir.IdentityCredentialPasswordChangedAtField, true, ""),
			dateTime(ir.IdentityCredentialDisabledAtField, false, "When the user was disabled; a disabled user cannot sign in."),
			dateTime(ir.IdentityCredentialPendingAtField, false, "When the user registered to wait for an administrator's approval; a pending user cannot sign in (D81)."),
		},
	}
	m.addType(td)
}

// addAPIKey adds UserApiKey (D114): one row per API key, a named token a
// user makes for a program that calls as them. The database keeps the
// SHA-256 of the key's token, as a session's. A key ends at expiresAt or
// when revokedAt is set, and has no idle rule. permissions, when it holds a
// list, is the subset of its user's permissions the key was made with.
func (m *model) addAPIKey() {
	maxLength := ir.IdentityAPIKeyNameMaxLength
	minLength := 1
	m.addType(&ir.TypeDef{
		Name:    ir.IdentityAPIKeyTable,
		Comment: "An API key: the user it calls as, its name, the SHA-256 of its token, and when it ends.",
		Fields: []*ir.FieldDef{
			keyFieldDef(),
			relation(ir.IdentityAPIKeyUserField, m.user.Name, "The user the key calls as."),
			{
				Name:              ir.IdentityAPIKeyNameField,
				Comment:           "What its user calls the key.",
				TypeRef:           ir.TypeRef{Name: "string"},
				Required:          true,
				ValidateMinLength: &minLength,
				ValidateMaxLength: &maxLength,
			},
			{
				Name:     ir.IdentityAPIKeyTokenHashField,
				Comment:  "The SHA-256 of the key's token, which only its holder has.",
				TypeRef:  ir.TypeRef{Name: sha256Scalar},
				Required: true,
				Unique:   true,
			},
			text(ir.IdentityAPIKeyTokenHintField, false, "The trailing characters of the key's token, shown so its user can recognize it."),
			{
				Name:    ir.IdentityAPIKeyPermissionsField,
				Comment: "The permissions the key was made with, each held while its user holds it; null for every permission its user holds.",
				TypeRef: ir.TypeRef{Name: "string", IsArray: true},
			},
			{
				Name:    ir.IdentityAPIKeyAllowedOriginsField,
				Comment: "The HTTP origins allowed to use the key; null for any origin.",
				TypeRef: ir.TypeRef{Name: "string", IsArray: true},
			},
			{
				Name:    ir.IdentityAPIKeyAllowedAddressesField,
				Comment: "The client IP addresses or CIDRs allowed to use the key; null for any address.",
				TypeRef: ir.TypeRef{Name: "string", IsArray: true},
			},
			dateTime(ir.IdentityAPIKeyCreatedAtField, true, ""),
			dateTime(ir.IdentityAPIKeyExpiresAtField, true, "When the key ends."),
			dateTime(ir.IdentityAPIKeyLastUsedAtField, false, "When the key last authenticated a request, written at most once a minute."),
			dateTime(ir.IdentityAPIKeyRevokedAtField, false, "When the key was revoked, by its user, by an administrator, or when its user was disabled."),
		},
		Indexes: []ir.IndexDef{apiKeyUserIndex()},
	})
}

// addOAuth adds the tables of the API's OAuth authorization server
// (#695): OAuthClient, OAuthGrant, OAuthCode and OAuthToken. The database
// keeps the SHA-256 of each code and token, never its text. A grant ends
// at expiresAt or when revokedAt is set, and its tokens with it.
func (m *model) addOAuth() {
	minLength := 1
	m.addType(&ir.TypeDef{
		Name:    ir.IdentityOAuthClientTable,
		Comment: "An OAuth client: a metadata document's, cached, or one that registered.",
		Fields: []*ir.FieldDef{
			keyFieldDef(),
			{
				Name:              ir.IdentityOAuthClientIDField,
				Comment:           "The client_id the client is known by: its metadata document's URL, or the id registration made.",
				TypeRef:           ir.TypeRef{Name: "string"},
				Required:          true,
				Unique:            true,
				ValidateMinLength: &minLength,
			},
			text(ir.IdentityOAuthClientKindField, true, "metadataDocument or registered."),
			text(ir.IdentityOAuthClientNameField, true, "What the consent page calls the client."),
			text(ir.IdentityOAuthClientURIField, false, "The client's home page."),
			{
				Name:     ir.IdentityOAuthClientRedirectURIsField,
				Comment:  "The redirects the client may use.",
				TypeRef:  ir.TypeRef{Name: "string", IsArray: true},
				Required: true,
			},
			dateTime(ir.IdentityOAuthClientCreatedAtField, true, ""),
			dateTime(ir.IdentityOAuthClientRefreshedAtField, false, "When the client's metadata document was last fetched."),
			dateTime(ir.IdentityOAuthClientFreshUntilField, false, "Until when the metadata document's cache headers keep it."),
			dateTime(ir.IdentityOAuthClientLastUsedAtField, false, "When an authorization last named the client."),
		},
	})
	m.addType(&ir.TypeDef{
		Name:    ir.IdentityOAuthGrantTable,
		Comment: "An OAuth grant: the user who gave it, the client that holds it, the permissions it narrows them to, and when it ends.",
		Fields: []*ir.FieldDef{
			keyFieldDef(),
			relation(ir.IdentityOAuthGrantUserField, m.user.Name, "The user the grant calls as."),
			relation(ir.IdentityOAuthGrantClientField, ir.IdentityOAuthClientTable, "The client that holds the grant."),
			{
				Name:    ir.IdentityOAuthGrantPermissionsField,
				Comment: "The permissions the grant was given, each held while its user holds it; null for every permission its user holds.",
				TypeRef: ir.TypeRef{Name: "string", IsArray: true},
			},
			text(ir.IdentityOAuthGrantResourceField, true, "The URL of the resource the grant was given for."),
			dateTime(ir.IdentityOAuthGrantCreatedAtField, true, ""),
			dateTime(ir.IdentityOAuthGrantExpiresAtField, true, "When the grant ends, however often its refresh token rotates."),
			dateTime(ir.IdentityOAuthGrantLastUsedAtField, false, "When the grant's token last authenticated a request, written at most once a minute."),
			dateTime(ir.IdentityOAuthGrantRevokedAtField, false, "When the grant was revoked, by its user, by an administrator, by a replayed code or refresh token, or when its user was disabled."),
		},
		Indexes: []ir.IndexDef{oauthGrantUserIndex()},
	})
	user := relation(ir.IdentityOAuthCodeUserField, m.user.Name, "The user who approved the request.")
	user.Required = false
	grant := relation(ir.IdentityOAuthCodeGrantField, ir.IdentityOAuthGrantTable, "The grant approval made.")
	grant.Required = false
	m.addType(&ir.TypeDef{
		Name:    ir.IdentityOAuthCodeTable,
		Comment: "An OAuth authorization request: pending while its user consents, then the code its client redeems once.",
		Fields: []*ir.FieldDef{
			keyFieldDef(),
			relation(ir.IdentityOAuthCodeClientField, ir.IdentityOAuthClientTable, "The client that asked."),
			user,
			grant,
			text(ir.IdentityOAuthCodeRedirectURIField, true, "The redirect the request named, which the code is bound to."),
			text(ir.IdentityOAuthCodeChallengeField, true, "The PKCE challenge, S256, which the code's verifier must answer."),
			text(ir.IdentityOAuthCodeStateField, false, "The state the client sent, which the redirect carries back."),
			text(ir.IdentityOAuthCodeScopeField, false, "The scope the client asked for, as it sent it."),
			text(ir.IdentityOAuthCodeResourceField, true, "The resource the request named, which the code is bound to."),
			text(ir.IdentityOAuthCodeNonceField, true, "The value approve and deny send back, which ties a decision to the request the page read."),
			{
				Name:    ir.IdentityOAuthCodeCodeHashField,
				Comment: "The SHA-256 of the code approval made, which only the client holds.",
				TypeRef: ir.TypeRef{Name: sha256Scalar},
				Unique:  true,
			},
			dateTime(ir.IdentityOAuthCodeCreatedAtField, true, ""),
			dateTime(ir.IdentityOAuthCodeExpiresAtField, true, "When the request, or once approved its code, ends."),
			dateTime(ir.IdentityOAuthCodeUsedAtField, false, "When the code was redeemed; a second redemption revokes its grant."),
		},
	})
	m.addType(&ir.TypeDef{
		Name:    ir.IdentityOAuthTokenTable,
		Comment: "An OAuth access or refresh token: the grant that issued it, the SHA-256 of its text, and when it ends.",
		Fields: []*ir.FieldDef{
			keyFieldDef(),
			relation(ir.IdentityOAuthTokenGrantField, ir.IdentityOAuthGrantTable, "The grant that issued the token."),
			text(ir.IdentityOAuthTokenKindField, true, "access or refresh."),
			{
				Name:     ir.IdentityOAuthTokenTokenHashField,
				Comment:  "The SHA-256 of the token, which only its client holds.",
				TypeRef:  ir.TypeRef{Name: sha256Scalar},
				Required: true,
				Unique:   true,
			},
			dateTime(ir.IdentityOAuthTokenCreatedAtField, true, ""),
			dateTime(ir.IdentityOAuthTokenExpiresAtField, true, "When the token ends."),
			dateTime(ir.IdentityOAuthTokenUsedAtField, false, "When a refresh token rotated; a second use revokes its grant."),
			dateTime(ir.IdentityOAuthTokenRevokedAtField, false, "When the token was revoked."),
		},
		Indexes: []ir.IndexDef{oauthTokenGrantIndex()},
	})
}

// addExternalIdentity adds UserExternalIdentity (#1323): one row per
// identity a user has at an issuer whose tokens sign them in. The pair of
// issuer and subject names one user; the user's login and name are kept as
// the tokens' claims say, on the user's own row. With directory, the rows
// are also what the directory sync knows its users by, and hold what the
// directory last said of each.
func (m *model) addExternalIdentity(directory bool) {
	td := &ir.TypeDef{
		Name:    ir.IdentityExternalIdentityTable,
		Comment: "A user's identity at an external issuer: the issuer and the subject its tokens name the user by.",
		Fields: []*ir.FieldDef{
			keyFieldDef(),
			relation(ir.IdentityExternalIdentityUserField, m.user.Name, "The user the identity signs in."),
			text(ir.IdentityExternalIdentityIssuerField, true, "The issuer of the tokens the user signs in with, their verified iss."),
			text(ir.IdentityExternalIdentitySubjectField, true, "The user's id at the issuer, the tokens' verified sub."),
			dateTime(ir.IdentityExternalIdentityCreatedAtField, true, "When the user first signed in with the identity."),
			dateTime(ir.IdentityExternalIdentityLastSeenAtField, false, "When the identity last authenticated a request, written at most every few minutes."),
		},
		Indexes: []ir.IndexDef{externalIdentitySubjectIndex(), externalIdentityUserIndex()},
	}
	if directory {
		td.Fields = append(td.Fields,
			dateTime(ir.IdentityExternalIdentityDeactivatedAtField, false, "When the issuer's directory said the user is not active; it is the credential's disabledAt while the directory is who disabled the user."),
			dateTime(ir.IdentityExternalIdentityRemovedAtField, false, "When the user left the issuer's directory; the identity signs no one in while it is set."),
		)
	}
	m.addType(td)
}

// addDirectoryTeams adds what the directory sync keeps the @team table's
// teams with (#1323), in a schema that has one: the group's id at the
// issuer and the mark on a team, the mark on a membership, and
// DirectorySync, whose row says a sync is writing.
func (m *model) addDirectoryTeams() {
	team, members := m.schema.TeamTable(), m.schema.TeamMembersTable()
	if team == nil || members == nil {
		return
	}
	externalID := text(ir.TeamDirectoryExternalIDField, false, "The id of the group at the issuer whose directory keeps the team.")
	externalID.Unique = true
	mark := func(comment string) *ir.FieldDef { return dateTime(ir.TeamDirectorySyncedAtField, false, comment) }
	added := map[*ir.TypeDef][]*ir.FieldDef{
		team:    {externalID, mark("When the directory sync last wrote the team; null for a team of the app's own. Only the sync writes a team that has it, or its members.")},
		members: {mark("When the directory sync wrote the membership; null for one of the app's own. Only the sync writes a membership that has it.")},
	}
	for td, fields := range added {
		for _, fd := range fields {
			fd.Origin = ir.OriginIdentity
		}
		td.Fields = append(td.Fields, fields...)
	}
	m.addType(&ir.TypeDef{
		Name:    ir.IdentityDirectorySyncTable,
		Comment: "A row while the directory sync writes teams, inside its transaction alone: the table is empty to every other.",
		Fields: []*ir.FieldDef{
			keyFieldDef(),
			dateTime(ir.IdentityDirectorySyncStartedAtField, true, "When the write began."),
		},
	})
}

// addRoleGrant adds UserRoleGrant: one row per role a user holds, with
// the @enqueueOnChange declarations the role table makes of its grants
// (#625), a role grant's event. When tenancy is enabled (#923), grants are
// tenant-scoped so a global user holds roles per tenant.
func (m *model) addRoleGrant(role *ir.TypeDef) {
	td := RoleGrantType(m.user, role)
	if m.schema.TenantMembersTable() != nil || m.schema.TenantTable() != nil {
		td.TenantScoped = true
	}
	m.addType(td)
}

// addRoleProposal adds UserRoleProposal (#625): pending and decided proposals
// for role edits (updateRole) and role grants (grantRole) when the UserRole
// table requires review.
func (m *model) addRoleProposal(role *ir.TypeDef) {
	targetUser := relation(ir.IdentityRoleProposalUserField, m.user.Name, "The user granted the role, for a grantRole proposal.")
	targetUser.Required = false
	decidedBy := &ir.FieldDef{
		Name:     ir.IdentityRoleProposalDecidedByField,
		Comment:  "The reviewer who approved or denied the proposal.",
		TypeRef:  ir.TypeRef{Name: m.user.Name},
		Required: false,
		Relation: &ir.RelationDef{Type: m.user.Name, OnDelete: setNull},
	}
	td := &ir.TypeDef{
		Name:    ir.IdentityRoleProposalTable,
		Comment: "A proposed role edit or role grant awaiting or holding a reviewer's decision.",
		Fields: []*ir.FieldDef{
			keyFieldDef(),
			text(ir.IdentityRoleProposalKindField, true, "updateRole or grantRole."),
			text(ir.IdentityRoleProposalStatusField, true, "pending, approved or denied."),
			relation(ir.IdentityRoleProposalRoleField, role.Name, "The role to edit or grant."),
			targetUser,
			text(ir.IdentityRoleProposalRoleNameField, false, "The proposed role name, for an updateRole proposal."),
			{
				Name:    ir.IdentityRoleProposalPermissionsField,
				Comment: "The proposed role permissions, for an updateRole proposal.",
				TypeRef: ir.TypeRef{Name: "string", IsArray: true},
			},
			relation(ir.IdentityRoleProposalProposedByField, m.user.Name, "The user who proposed the change."),
			dateTime(ir.IdentityRoleProposalProposedAtField, true, "When the change was proposed."),
			decidedBy,
			dateTime(ir.IdentityRoleProposalDecidedAtField, false, "When a reviewer approved or denied the proposal."),
		},
		Indexes: []ir.IndexDef{roleProposalStatusIndex()},
	}
	if m.schema.TenantMembersTable() != nil || m.schema.TenantTable() != nil {
		td.TenantScoped = true
	}
	applyTableNaming(td, role.UserRole.TableNaming(td.Name))
	m.addType(td)
}

// RoleGrantType is the UserRoleGrant table of the user table user and the
// role table role: its fields, its (user, role) index, and a copy of each
// of role's @enqueueOnChange declarations of its grants (Of
// ir.EnqueueOfGrants), with Of unset, so sqlgen writes the trigger on the
// grants' table. Verification checks those declarations against it before
// the expansion adds it.
func RoleGrantType(user, role *ir.TypeDef) *ir.TypeDef {
	td := &ir.TypeDef{
		Name:    ir.IdentityRoleGrantTable,
		Comment: "A role a user holds.",
		Fields: []*ir.FieldDef{
			keyFieldDef(),
			relation(ir.IdentityRoleGrantUserField, user.Name, ""),
			relation(ir.IdentityRoleGrantRoleField, role.Name, ""),
			dateTime(ir.IdentityRoleGrantGrantedAtField, true, ""),
		},
		Indexes: []ir.IndexDef{grantIndex()},
	}
	for _, def := range role.EnqueueOnChange {
		if def == nil || def.Of != ir.EnqueueOfGrants {
			continue
		}
		copied := *def
		copied.Of = ""
		td.EnqueueOnChange = append(td.EnqueueOnChange, &copied)
	}
	applyTableNaming(td, role.UserRole.TableNaming(td.Name))
	return td
}

// applyTableNaming applies optional SQL table and column overrides from an
// identity trait onto an expanded identity table (#661).
func applyTableNaming(td *ir.TypeDef, naming *ir.IdentityTableNaming) {
	if naming == nil {
		return
	}
	if naming.Table != "" {
		td.SQLName = naming.Table
	}
	if len(naming.Columns) == 0 {
		return
	}
	for _, fd := range td.Fields {
		if col, ok := naming.Columns[fd.Name]; ok && col != "" {
			fd.SQLName = col
		}
	}
}

// addType adds td as a DB table owned by the User table's file, and marks
// it and its fields as the expansion's. A table the User trait adds takes
// the trait's names for it (#661). When tenancy is enabled (#923),
// non-scoped identity tables stay global (TenantGlobal = true).
func (m *model) addType(td *ir.TypeDef) {
	applyTableNaming(td, m.user.User.TableNaming(td.Name))
	td.Owner = m.user.Owner
	td.Role = ir.RoleDBTable
	td.Origin = ir.OriginIdentity
	if m.schema.HasTenancy() && !td.TenantScoped {
		td.TenantGlobal = true
	}
	for _, fd := range td.Fields {
		fd.Origin = ir.OriginIdentity
	}
	m.schema.Types[td.Name] = td
}

func keyFieldDef() *ir.FieldDef {
	return &ir.FieldDef{Name: keyField, TypeRef: ir.TypeRef{Name: uuidScalar}, Required: true, Key: true, AutoGenerated: true}
}

// relation returns a required to-one relation field whose rows go when the
// row it names is deleted.
func relation(name, target, comment string) *ir.FieldDef {
	return &ir.FieldDef{
		Name:     name,
		Comment:  comment,
		TypeRef:  ir.TypeRef{Name: target},
		Required: true,
		Relation: &ir.RelationDef{Type: target, OnDelete: cascade},
	}
}

func dateTime(name string, required bool, comment string) *ir.FieldDef {
	return &ir.FieldDef{Name: name, Comment: comment, TypeRef: ir.TypeRef{Name: dateTimeScalar}, Required: required}
}

func text(name string, required bool, comment string) *ir.FieldDef {
	return &ir.FieldDef{Name: name, Comment: comment, TypeRef: ir.TypeRef{Name: "string"}, Required: required}
}
