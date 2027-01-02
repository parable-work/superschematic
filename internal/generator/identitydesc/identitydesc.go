// Package identitydesc builds the identity descriptor of a schema with the
// core user model (D50): the JSON that tells each server runtime's identity
// store which tables hold the users, their sessions, credentials, roles and
// role grants, and which column of each plays which part. README.md in this
// directory is its contract.
//
// The Go types generator writes the descriptor as identity/<schema>.json
// beside the types and as the constant IdentityDescriptor, the TypeScript
// types export it as identityDescriptor, and the Rust types hold it as
// IDENTITY_DESCRIPTOR. All three read it from here.
package identitydesc

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/generator/graphdesc"
	"github.com/parable-work/superschematic/internal/generator/patterndialect"
	"github.com/parable-work/superschematic/internal/generator/sharedesc"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/ir/descriptor/identity"
)

// Version is the descriptor format this package writes.
const Version = identity.Version

// Keep the generator's type names for the shared wire format.
type (
	Descriptor                 = identity.Descriptor
	Invitation                 = identity.Invitation
	Directory                  = identity.Directory
	DirectoryTeam              = identity.DirectoryTeam
	DirectoryTeamColumns       = identity.DirectoryTeamColumns
	DirectoryTeamMember        = identity.DirectoryTeamMember
	DirectoryTeamMemberColumns = identity.DirectoryTeamMemberColumns
	DirectorySync              = identity.DirectorySync
	DirectorySyncColumns       = identity.DirectorySyncColumns
	ExternalIdentity           = identity.ExternalIdentity
	ExternalIdentityColumns    = identity.ExternalIdentityColumns
	Tenancy                    = identity.Tenancy
	TenantMembers              = identity.TenantMembers
	TenantMembersColumns       = identity.TenantMembersColumns
	ChannelIdentity            = identity.ChannelIdentity
	ChannelIdentityColumns     = identity.ChannelIdentityColumns
	User                       = identity.User
	LoginRules                 = identity.LoginRules
	JavaScriptPattern          = identity.JavaScriptPattern
	UserColumns                = identity.UserColumns
	Session                    = identity.Session
	SessionColumns             = identity.SessionColumns
	Credential                 = identity.Credential
	CredentialColumns          = identity.CredentialColumns
	Role                       = identity.Role
	RoleColumns                = identity.RoleColumns
	RoleGrant                  = identity.RoleGrant
	RoleGrantColumns           = identity.RoleGrantColumns
	RoleProposal               = identity.RoleProposal
	RoleProposalColumns        = identity.RoleProposalColumns
	APIKey                     = identity.APIKey
	APIKeyColumns              = identity.APIKeyColumns
	OAuth                      = identity.OAuth
	OAuthClient                = identity.OAuthClient
	OAuthClientColumns         = identity.OAuthClientColumns
	OAuthGrant                 = identity.OAuthGrant
	OAuthGrantColumns          = identity.OAuthGrantColumns
	OAuthCode                  = identity.OAuthCode
	OAuthCodeColumns           = identity.OAuthCodeColumns
	OAuthToken                 = identity.OAuthToken
	OAuthTokenColumns          = identity.OAuthTokenColumns
)

// describeExternalIdentity describes the UserExternalIdentity table, or
// nothing when the loader added none (#1323): a type of that name the
// schema declares itself, which it may when no auth provider signs its
// users in, is not it.
func describeExternalIdentity(schema *ir.Schema, userTable *ir.TypeDef) (*ExternalIdentity, error) {
	if td := schema.Types[ir.IdentityExternalIdentityTable]; td == nil || td.Origin != ir.OriginIdentity {
		return nil, nil
	}
	table, err := added(schema, ir.IdentityExternalIdentityTable)
	if err != nil {
		return nil, err
	}
	external := columnsOf(schema, table)
	out := &ExternalIdentity{
		Table: sqlutil.TableName(table),
		Columns: ExternalIdentityColumns{
			ID:         external.column(external.key()),
			User:       external.relation(ir.IdentityExternalIdentityUserField, userTable),
			Issuer:     external.column(external.field(ir.IdentityExternalIdentityIssuerField)),
			Subject:    external.column(external.field(ir.IdentityExternalIdentitySubjectField)),
			CreatedAt:  external.column(external.field(ir.IdentityExternalIdentityCreatedAtField)),
			LastSeenAt: external.column(external.field(ir.IdentityExternalIdentityLastSeenAtField)),
		},
	}
	if external.optionalField(ir.IdentityExternalIdentityRemovedAtField) != nil {
		out.Columns.DeactivatedAt = external.column(external.field(ir.IdentityExternalIdentityDeactivatedAtField))
		out.Columns.RemovedAt = external.column(external.field(ir.IdentityExternalIdentityRemovedAtField))
	}
	if external.err != nil {
		return nil, external.err
	}
	return out, nil
}

// describeDirectory describes the tables the directory sync keeps teams in,
// or nothing when the loader added no DirectorySync (#1323).
func describeDirectory(schema *ir.Schema) (*Directory, error) {
	if td := schema.Types[ir.IdentityDirectorySyncTable]; td == nil || td.Origin != ir.OriginIdentity {
		return nil, nil
	}
	syncTable, err := added(schema, ir.IdentityDirectorySyncTable)
	if err != nil {
		return nil, err
	}
	teamTable, memberTable := schema.TeamTable(), schema.TeamMembersTable()
	team, member, sync := columnsOf(schema, teamTable), columnsOf(schema, memberTable), columnsOf(schema, syncTable)
	name := team.field(ir.TeamNameField)
	out := &Directory{
		Team: DirectoryTeam{
			Table: sqlutil.TableName(teamTable),
			Columns: DirectoryTeamColumns{
				Key:        team.column(team.key()),
				Name:       team.column(name),
				ExternalID: team.column(team.field(ir.TeamDirectoryExternalIDField)),
				SyncedAt:   team.column(team.field(ir.TeamDirectorySyncedAtField)),
			},
		},
		TeamMember: DirectoryTeamMember{
			Table: sqlutil.TableName(memberTable),
			Columns: DirectoryTeamMemberColumns{
				ID:        member.column(member.key()),
				Team:      member.relation(ir.TeamMemberTeamField, teamTable),
				Member:    member.column(member.field(ir.TeamMemberMemberField)),
				CreatedAt: member.column(member.field(ir.TeamMemberCreatedAtField)),
				SyncedAt:  member.column(member.field(ir.TeamDirectorySyncedAtField)),
			},
		},
		Sync: DirectorySync{
			Table: sqlutil.TableName(syncTable),
			Columns: DirectorySyncColumns{
				ID:        sync.column(sync.key()),
				StartedAt: sync.column(sync.field(ir.IdentityDirectorySyncStartedAtField)),
			},
		},
	}
	for _, c := range []*columns{team, member, sync} {
		if c.err != nil {
			return nil, c.err
		}
	}
	out.Team.NameScalar = name.TypeRef.Name
	return out, nil
}

// Describe returns schema's identity descriptor, and false when the schema
// has no User table. It reads the expanded schema, in which the loader has
// added the Session, UserCredential and, beside a UserRole table,
// UserRoleGrant tables (ir/identity.go). It fails when one of them is
// missing or is not the loader's, or when a table lacks a field the
// descriptor names.
func Describe(schema *ir.Schema) (Descriptor, bool, error) {
	userTable := schema.UserTable()
	if userTable == nil {
		return Descriptor{}, false, nil
	}
	d, err := describe(schema, userTable, schema.UserRoleTable())
	if err != nil {
		return Descriptor{}, false, fmt.Errorf("identitydesc: %w", err)
	}
	return d, true, nil
}

// loginRules are the login field's text rules, or nil when it sets none.
func loginRules(login *ir.FieldDef) *LoginRules {
	if login.ValidateMinLength == nil && login.ValidateMaxLength == nil && login.ValidatePattern == "" {
		return nil
	}
	rules := &LoginRules{Pattern: login.ValidatePattern}
	if n := login.ValidateMinLength; n != nil {
		v := *n
		rules.MinLength = &v
	}
	if n := login.ValidateMaxLength; n != nil {
		v := *n
		rules.MaxLength = &v
	}
	if rules.Pattern != "" {
		source, flags := patterndialect.JavaScript(rules.Pattern)
		rules.PatternJavaScript = &JavaScriptPattern{Source: source, Flags: flags}
	}
	return rules
}

func describe(schema *ir.Schema, userTable, roleTable *ir.TypeDef) (Descriptor, error) {
	user := columnsOf(schema, userTable)
	key := user.key()
	login := user.field(userTable.User.Login)
	name := user.field(userTable.User.NameField())
	d := Descriptor{
		Version: Version,
		User: User{
			Type:  userTable.Name,
			Table: sqlutil.TableName(userTable),
			Columns: UserColumns{
				Key:   user.column(key),
				Login: user.column(login),
				Name:  user.column(name),
			},
		},
	}
	if guest := userTable.User.Guest; guest != "" {
		d.User.Columns.Guest = user.column(user.field(guest))
	}
	if user.err != nil {
		return Descriptor{}, user.err
	}
	d.User.KeyScalar, d.User.LoginScalar, d.User.NameScalar = key.TypeRef.Name, login.TypeRef.Name, name.TypeRef.Name
	d.User.LoginRules = loginRules(login)

	sessionTable, err := added(schema, ir.IdentitySessionTable)
	if err != nil {
		return Descriptor{}, err
	}
	session := columnsOf(schema, sessionTable)
	d.Session = Session{
		Table: sqlutil.TableName(sessionTable),
		Columns: SessionColumns{
			ID:         session.column(session.key()),
			User:       session.relation(ir.IdentitySessionUserField, userTable),
			TokenHash:  session.column(session.field(ir.IdentitySessionTokenHashField)),
			CreatedAt:  session.column(session.field(ir.IdentitySessionCreatedAtField)),
			ExpiresAt:  session.column(session.field(ir.IdentitySessionExpiresAtField)),
			LastSeenAt: session.column(session.field(ir.IdentitySessionLastSeenAtField)),
			RevokedAt:  session.column(session.field(ir.IdentitySessionRevokedAtField)),
		},
	}
	if session.err != nil {
		return Descriptor{}, session.err
	}

	credentialTable, err := added(schema, ir.IdentityCredentialTable)
	if err != nil {
		return Descriptor{}, err
	}
	credential := columnsOf(schema, credentialTable)
	d.Credential = Credential{
		Table: sqlutil.TableName(credentialTable),
		Columns: CredentialColumns{
			ID:                credential.column(credential.key()),
			User:              credential.relation(ir.IdentityCredentialUserField, userTable),
			PasswordHash:      credential.column(credential.field(ir.IdentityCredentialPasswordHashField)),
			PasswordChangedAt: credential.column(credential.field(ir.IdentityCredentialPasswordChangedAtField)),
			DisabledAt:        credential.column(credential.field(ir.IdentityCredentialDisabledAtField)),
			PendingAt:         credential.column(credential.field(ir.IdentityCredentialPendingAtField)),
		},
	}
	if credential.err != nil {
		return Descriptor{}, credential.err
	}

	keyTable, err := added(schema, ir.IdentityAPIKeyTable)
	if err != nil {
		return Descriptor{}, err
	}
	apiKey := columnsOf(schema, keyTable)
	d.APIKey = &APIKey{
		Table: sqlutil.TableName(keyTable),
		Columns: APIKeyColumns{
			ID:               apiKey.column(apiKey.key()),
			User:             apiKey.relation(ir.IdentityAPIKeyUserField, userTable),
			Name:             apiKey.column(apiKey.field(ir.IdentityAPIKeyNameField)),
			TokenHash:        apiKey.column(apiKey.field(ir.IdentityAPIKeyTokenHashField)),
			TokenHint:        apiKey.column(apiKey.optionalField(ir.IdentityAPIKeyTokenHintField)),
			Permissions:      apiKey.column(apiKey.field(ir.IdentityAPIKeyPermissionsField)),
			AllowedOrigins:   apiKey.column(apiKey.optionalField(ir.IdentityAPIKeyAllowedOriginsField)),
			AllowedAddresses: apiKey.column(apiKey.optionalField(ir.IdentityAPIKeyAllowedAddressesField)),
			CreatedAt:        apiKey.column(apiKey.field(ir.IdentityAPIKeyCreatedAtField)),
			ExpiresAt:        apiKey.column(apiKey.field(ir.IdentityAPIKeyExpiresAtField)),
			LastUsedAt:       apiKey.column(apiKey.field(ir.IdentityAPIKeyLastUsedAtField)),
			RevokedAt:        apiKey.column(apiKey.field(ir.IdentityAPIKeyRevokedAtField)),
		},
	}
	if apiKey.err != nil {
		return Descriptor{}, apiKey.err
	}

	if d.OAuth, err = describeOAuth(schema, userTable); err != nil {
		return Descriptor{}, err
	}
	if d.ChannelIdentity, err = describeChannelIdentity(schema, key, login); err != nil {
		return Descriptor{}, err
	}
	if d.Tenancy, err = describeTenancy(schema, userTable); err != nil {
		return Descriptor{}, err
	}
	if d.ExternalIdentity, err = describeExternalIdentity(schema, userTable); err != nil {
		return Descriptor{}, err
	}
	if d.Directory, err = describeDirectory(schema); err != nil {
		return Descriptor{}, err
	}
	if d.Invitation, err = describeInvitation(schema); err != nil {
		return Descriptor{}, err
	}

	if roleTable == nil {
		return d, nil
	}
	role := columnsOf(schema, roleTable)
	roleKey := role.key()
	d.Role = &Role{
		Type:  roleTable.Name,
		Table: sqlutil.TableName(roleTable),
		Columns: RoleColumns{
			Key:         role.column(roleKey),
			Name:        role.column(role.field(ir.IdentityRoleNameField)),
			Permissions: role.column(role.field(ir.IdentityRolePermissionsField)),
		},
	}
	if role.err != nil {
		return Descriptor{}, role.err
	}
	d.Role.KeyScalar = roleKey.TypeRef.Name

	grantTable, err := added(schema, ir.IdentityRoleGrantTable)
	if err != nil {
		return Descriptor{}, err
	}
	grant := columnsOf(schema, grantTable)
	d.RoleGrant = &RoleGrant{
		Table: sqlutil.TableName(grantTable),
		Columns: RoleGrantColumns{
			ID:        grant.column(grant.key()),
			User:      grant.relation(ir.IdentityRoleGrantUserField, userTable),
			Role:      grant.relation(ir.IdentityRoleGrantRoleField, roleTable),
			GrantedAt: grant.column(grant.field(ir.IdentityRoleGrantGrantedAtField)),
		},
	}
	if grantTable.TenantScoped {
		d.RoleGrant.Columns.Tenant = ir.TenantIDColumn
	}
	if grant.err != nil {
		return Descriptor{}, grant.err
	}

	if roleTable.UserRole != nil && roleTable.UserRole.Review != nil {
		proposalTable, err := added(schema, ir.IdentityRoleProposalTable)
		if err != nil {
			return Descriptor{}, err
		}
		proposal := columnsOf(schema, proposalTable)
		d.RoleProposal = &RoleProposal{
			Table: sqlutil.TableName(proposalTable),
			Columns: RoleProposalColumns{
				ID:          proposal.column(proposal.key()),
				Kind:        proposal.column(proposal.field(ir.IdentityRoleProposalKindField)),
				Status:      proposal.column(proposal.field(ir.IdentityRoleProposalStatusField)),
				Role:        proposal.relation(ir.IdentityRoleProposalRoleField, roleTable),
				User:        proposal.relation(ir.IdentityRoleProposalUserField, userTable),
				RoleName:    proposal.column(proposal.field(ir.IdentityRoleProposalRoleNameField)),
				Permissions: proposal.column(proposal.field(ir.IdentityRoleProposalPermissionsField)),
				ProposedBy:  proposal.relation(ir.IdentityRoleProposalProposedByField, userTable),
				ProposedAt:  proposal.column(proposal.field(ir.IdentityRoleProposalProposedAtField)),
				DecidedBy:   proposal.relation(ir.IdentityRoleProposalDecidedByField, userTable),
				DecidedAt:   proposal.column(proposal.field(ir.IdentityRoleProposalDecidedAtField)),
			},
		}
		if proposalTable.TenantScoped {
			d.RoleProposal.Columns.Tenant = ir.TenantIDColumn
		}
		if proposal.err != nil {
			return Descriptor{}, proposal.err
		}
	}
	return d, nil
}

// describeOAuth describes the four tables of the OAuth authorization
// server (#695).
func describeOAuth(schema *ir.Schema, userTable *ir.TypeDef) (*OAuth, error) {
	tables := map[string]*ir.TypeDef{}
	for _, name := range []string{ir.IdentityOAuthClientTable, ir.IdentityOAuthGrantTable, ir.IdentityOAuthCodeTable, ir.IdentityOAuthTokenTable} {
		td, err := added(schema, name)
		if err != nil {
			return nil, err
		}
		tables[name] = td
	}
	clientTable, grantTable := tables[ir.IdentityOAuthClientTable], tables[ir.IdentityOAuthGrantTable]
	client := columnsOf(schema, clientTable)
	grant := columnsOf(schema, grantTable)
	code := columnsOf(schema, tables[ir.IdentityOAuthCodeTable])
	token := columnsOf(schema, tables[ir.IdentityOAuthTokenTable])
	d := &OAuth{
		Client: OAuthClient{
			Table: sqlutil.TableName(clientTable),
			Columns: OAuthClientColumns{
				ID:           client.column(client.key()),
				ClientID:     client.column(client.field(ir.IdentityOAuthClientIDField)),
				Kind:         client.column(client.field(ir.IdentityOAuthClientKindField)),
				Name:         client.column(client.field(ir.IdentityOAuthClientNameField)),
				URI:          client.column(client.field(ir.IdentityOAuthClientURIField)),
				RedirectURIs: client.column(client.field(ir.IdentityOAuthClientRedirectURIsField)),
				CreatedAt:    client.column(client.field(ir.IdentityOAuthClientCreatedAtField)),
				RefreshedAt:  client.column(client.field(ir.IdentityOAuthClientRefreshedAtField)),
				FreshUntil:   client.column(client.field(ir.IdentityOAuthClientFreshUntilField)),
				LastUsedAt:   client.column(client.field(ir.IdentityOAuthClientLastUsedAtField)),
			},
		},
		Grant: OAuthGrant{
			Table: sqlutil.TableName(grantTable),
			Columns: OAuthGrantColumns{
				ID:          grant.column(grant.key()),
				User:        grant.relation(ir.IdentityOAuthGrantUserField, userTable),
				Client:      grant.relation(ir.IdentityOAuthGrantClientField, clientTable),
				Permissions: grant.column(grant.field(ir.IdentityOAuthGrantPermissionsField)),
				Resource:    grant.column(grant.field(ir.IdentityOAuthGrantResourceField)),
				CreatedAt:   grant.column(grant.field(ir.IdentityOAuthGrantCreatedAtField)),
				ExpiresAt:   grant.column(grant.field(ir.IdentityOAuthGrantExpiresAtField)),
				LastUsedAt:  grant.column(grant.field(ir.IdentityOAuthGrantLastUsedAtField)),
				RevokedAt:   grant.column(grant.field(ir.IdentityOAuthGrantRevokedAtField)),
			},
		},
		Code: OAuthCode{
			Table: sqlutil.TableName(tables[ir.IdentityOAuthCodeTable]),
			Columns: OAuthCodeColumns{
				ID:            code.column(code.key()),
				Client:        code.relation(ir.IdentityOAuthCodeClientField, clientTable),
				User:          code.relation(ir.IdentityOAuthCodeUserField, userTable),
				Grant:         code.relation(ir.IdentityOAuthCodeGrantField, grantTable),
				RedirectURI:   code.column(code.field(ir.IdentityOAuthCodeRedirectURIField)),
				CodeChallenge: code.column(code.field(ir.IdentityOAuthCodeChallengeField)),
				State:         code.column(code.field(ir.IdentityOAuthCodeStateField)),
				Scope:         code.column(code.field(ir.IdentityOAuthCodeScopeField)),
				Resource:      code.column(code.field(ir.IdentityOAuthCodeResourceField)),
				Nonce:         code.column(code.field(ir.IdentityOAuthCodeNonceField)),
				CodeHash:      code.column(code.field(ir.IdentityOAuthCodeCodeHashField)),
				CreatedAt:     code.column(code.field(ir.IdentityOAuthCodeCreatedAtField)),
				ExpiresAt:     code.column(code.field(ir.IdentityOAuthCodeExpiresAtField)),
				UsedAt:        code.column(code.field(ir.IdentityOAuthCodeUsedAtField)),
			},
		},
		Token: OAuthToken{
			Table: sqlutil.TableName(tables[ir.IdentityOAuthTokenTable]),
			Columns: OAuthTokenColumns{
				ID:        token.column(token.key()),
				Grant:     token.relation(ir.IdentityOAuthTokenGrantField, grantTable),
				Kind:      token.column(token.field(ir.IdentityOAuthTokenKindField)),
				TokenHash: token.column(token.field(ir.IdentityOAuthTokenTokenHashField)),
				CreatedAt: token.column(token.field(ir.IdentityOAuthTokenCreatedAtField)),
				ExpiresAt: token.column(token.field(ir.IdentityOAuthTokenExpiresAtField)),
				UsedAt:    token.column(token.field(ir.IdentityOAuthTokenUsedAtField)),
				RevokedAt: token.column(token.field(ir.IdentityOAuthTokenRevokedAtField)),
			},
		},
	}
	for _, c := range []*columns{client, grant, code, token} {
		if c.err != nil {
			return nil, c.err
		}
	}
	return d, nil
}

// describeChannelIdentity describes the schema's @channelIdentities table
// (#815) when a login is written to it: the login is an email address and
// the user key an Identity.UUID, the principal column's type.
func describeChannelIdentity(schema *ir.Schema, key, login *ir.FieldDef) (*ChannelIdentity, error) {
	table := schema.ChannelIdentitiesTable()
	if table == nil || key == nil || login == nil || !ir.IsEmailScalar(login.TypeRef.Name) || key.TypeRef.Name != ir.IdentityAPIKeyKeyScalar {
		return nil, nil
	}
	c := columnsOf(schema, table)
	d := &ChannelIdentity{
		Table: sqlutil.TableName(table),
		Columns: ChannelIdentityColumns{
			ID:            c.column(c.key()),
			Kind:          c.column(c.field(ir.ChannelIdentityKindField)),
			Address:       c.column(c.field(ir.ChannelIdentityAddressField)),
			PrincipalKind: c.column(c.field(ir.ChannelIdentityPrincipalKindField)),
			Principal:     c.column(c.field(ir.ChannelIdentityPrincipalField)),
			Trust:         c.column(c.field(ir.ChannelIdentityTrustField)),
			VerifiedAt:    c.column(c.field(ir.ChannelIdentityVerifiedAtField)),
			CreatedAt:     c.column(c.field(ir.ChannelIdentityCreatedAtField)),
			RevokedAt:     c.column(c.field(ir.ChannelIdentityRevokedAtField)),
			LoginOwned:    c.column(c.optionalField(ir.ChannelIdentityLoginOwnedField)),
		},
	}
	if table.TenantScoped {
		d.Columns.Tenant = ir.TenantIDColumn
	}
	if c.err != nil {
		return nil, c.err
	}
	return d, nil
}

// describeTenancy describes the schema's @tenant table and optional
// @tenantMembers membership table (#923).
func describeTenancy(schema *ir.Schema, userTable *ir.TypeDef) (*Tenancy, error) {
	tenantTable := schema.TenantTable()
	if tenantTable == nil {
		return nil, nil
	}
	t := &Tenancy{
		TenantTable: sqlutil.TableName(tenantTable),
		TenantKey:   sqlutil.KeyColumnOf(tenantTable),
	}
	if tenantTable.Tenant != nil && tenantTable.Tenant.HostField != "" {
		tc := columnsOf(schema, tenantTable)
		t.HostColumn = tc.column(tc.field(tenantTable.Tenant.HostField))
		if tc.err != nil {
			return nil, tc.err
		}
	}
	if membersTable := schema.TenantMembersTable(); membersTable != nil {
		mc := columnsOf(schema, membersTable)
		userCol := ""
		if uf := mc.field(ir.TenantMemberUserField); uf != nil {
			if uf.Relation != nil {
				userCol = mc.relation(ir.TenantMemberUserField, userTable)
			} else {
				userCol = mc.column(uf)
			}
		}
		t.Members = &TenantMembers{
			Table: sqlutil.TableName(membersTable),
			Columns: TenantMembersColumns{
				ID:        mc.column(mc.key()),
				Tenant:    mc.relation(ir.TenantMemberTenantField, tenantTable),
				User:      userCol,
				CreatedAt: mc.column(mc.field(ir.TenantMemberCreatedAtField)),
				RevokedAt: mc.column(mc.field(ir.TenantMemberRevokedAtField)),
			},
		}
		if membersTable.TenantMembers.Guests {
			t.Members.Columns.Guest = mc.column(mc.field(ir.TenantMemberGuestField))
		}
		if mc.err != nil {
			return nil, mc.err
		}
	}
	return t, nil
}

// describeInvitation describes the schema's @invitations table and the
// tables its rows name, as the share descriptor has them (#1360).
func describeInvitation(schema *ir.Schema) (*Invitation, error) {
	if schema.InvitationsTable() == nil {
		return nil, nil
	}
	shared, err := sharedesc.Of(schema)
	if err != nil {
		return nil, err
	}
	d := &Invitation{Table: shared.Invitations.Table, Columns: shared.Invitations.Columns, Targets: map[string]sharedesc.Target{}}
	for _, name := range shared.Invitations.Targets {
		d.Targets[name] = shared.Targets[name]
	}
	return d, nil
}

// added returns the table the loader adds under name beside a User table.
func added(schema *ir.Schema, name string) (*ir.TypeDef, error) {
	td := schema.Types[name]
	if td == nil {
		return nil, fmt.Errorf("the schema has a User table but no %s table, which the loader adds beside it", name)
	}
	if td.Origin != ir.OriginIdentity {
		return nil, fmt.Errorf("the schema's %s table is not the one the loader adds beside its User table: its origin is %q, not %q", name, td.Origin, ir.OriginIdentity)
	}
	return td, nil
}

// columns finds the fields of one table and names their columns, keeping
// the first field it fails to find.
type columns struct {
	schema *ir.Schema
	table  *ir.TypeDef
	err    error
}

func columnsOf(schema *ir.Schema, table *ir.TypeDef) *columns {
	return &columns{schema: schema, table: table}
}

// key is the table's @key field, else its field named id.
func (c *columns) key() *ir.FieldDef {
	for _, fd := range c.table.Fields {
		if fd.Key {
			return fd
		}
	}
	for _, fd := range c.table.Fields {
		if fd.Name == "id" {
			return fd
		}
	}
	c.fail(fmt.Errorf("table %s has no key field", c.table.Name))
	return nil
}

// field is the table's field named name.
func (c *columns) field(name string) *ir.FieldDef {
	for _, fd := range c.table.Fields {
		if fd.Name == name {
			return fd
		}
	}
	c.fail(fmt.Errorf("table %s has no field %s", c.table.Name, name))
	return nil
}

// optionalField is the table's field named name, or nil if absent.
func (c *columns) optionalField(name string) *ir.FieldDef {
	for _, fd := range c.table.Fields {
		if fd.Name == name {
			return fd
		}
	}
	return nil
}

// relation is the column of the table's field named name, which must be a
// to-one relation to target.
func (c *columns) relation(name string, target *ir.TypeDef) string {
	fd := c.field(name)
	if fd == nil {
		return ""
	}
	relates := fd.TypeRef.Name == target.Name || (fd.Relation != nil && fd.Relation.Type == target.Name)
	if !relates || fd.TypeRef.IsArray || fd.TypeRef.IsMap || fd.JsonField {
		c.fail(fmt.Errorf("%s.%s is not a relation to %s", c.table.Name, name, target.Name))
		return ""
	}
	return c.column(fd)
}

// column is the column that holds fd, as the sql generator names it
// (graphdesc.Column), or "" for a field that was not found.
func (c *columns) column(fd *ir.FieldDef) string {
	if fd == nil {
		return ""
	}
	return graphdesc.Column(c.schema, fd)
}

func (c *columns) fail(err error) {
	if c.err == nil {
		c.err = err
	}
}
