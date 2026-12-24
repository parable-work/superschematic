package identity

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/runtime/schema/go/share"
)

// DescriptorVersion is the identity descriptor format the store reads.
const DescriptorVersion = 1

// Descriptor is a schema's identity descriptor: the tables that hold its
// users, sessions, credentials, API keys, roles and role grants, and which
// column of each plays which part. The DB build writes it as
// identity/<schema>.json and as the Go types' IdentityDescriptor constant;
// internal/generator/identitydesc/README.md is its contract.
type Descriptor struct {
	Version    int                  `json:"version"`
	User       DescriptorUser       `json:"user"`
	Session    DescriptorSession    `json:"session"`
	Credential DescriptorCredential `json:"credential"`
	// APIKey is nil in a descriptor written before the UserApiKey table
	// (D114): its store has no API keys.
	APIKey *DescriptorAPIKey `json:"apiKey,omitempty"`
	// OAuth is nil in a descriptor written before the OAuth tables (#695).
	// The Go server serves no OAuth yet; it reads the member so a
	// descriptor that has it parses.
	OAuth *DescriptorOAuth `json:"oauth,omitempty"`
	// Role and RoleGrant are nil when the schema has no UserRole table.
	Role      *DescriptorRole      `json:"role,omitempty"`
	RoleGrant *DescriptorRoleGrant `json:"roleGrant,omitempty"`
	// RoleProposal is nil unless the UserRole table declares review (#625).
	RoleProposal *DescriptorRoleProposal `json:"roleProposal,omitempty"`
	// ChannelIdentity is the schema's @channelIdentities table (#815),
	// present when its login is an email address and its user key an
	// Identity.UUID: the store writes a login there as its user's email
	// identity. A descriptor written before #815 has none.
	ChannelIdentity *DescriptorChannelIdentity `json:"channelIdentity,omitempty"`
	// Tenancy describes the schema's @tenant table and optional @tenantMembers
	// membership table (#923). Nil when the schema declares no @tenant table.
	Tenancy *TenancyDescriptor `json:"tenancy,omitempty"`
	// ExternalIdentity is the UserExternalIdentity table (#1323), which a
	// schema has when the project's auth provider signs its users in. This
	// runtime reads no external token, so its store holds the table's names
	// to the descriptor's rules and writes no row of it.
	ExternalIdentity *ExternalIdentityDescriptor `json:"externalIdentity,omitempty"`
	// Directory is the tables an issuer's directory keeps teams in (#1323),
	// which this runtime holds to the descriptor's rules and does not write.
	Directory *DirectoryDescriptor `json:"directory,omitempty"`
	// Invitation is the @invitations table and the tables it invites an
	// address to a row of (#1360); nil for a schema without one.
	Invitation *share.Invitation `json:"invitation,omitempty"`
}

// DirectoryDescriptor is the @team, @teamMembers and DirectorySync tables of
// a schema whose teams an issuer's directory keeps some of (#1323).
type DirectoryDescriptor struct {
	Team struct {
		Table      string `json:"table"`
		NameScalar string `json:"nameScalar"`
		Columns    struct {
			Key        string `json:"key"`
			Name       string `json:"name"`
			ExternalID string `json:"externalId"`
			SyncedAt   string `json:"syncedAt"`
		} `json:"columns"`
	} `json:"team"`
	TeamMember struct {
		Table   string `json:"table"`
		Columns struct {
			ID        string `json:"id"`
			Team      string `json:"team"`
			Member    string `json:"member"`
			CreatedAt string `json:"createdAt"`
			SyncedAt  string `json:"syncedAt"`
		} `json:"columns"`
	} `json:"teamMember"`
	Sync struct {
		Table   string `json:"table"`
		Columns struct {
			ID        string `json:"id"`
			StartedAt string `json:"startedAt"`
		} `json:"columns"`
	} `json:"sync"`
}

// ExternalIdentityDescriptor is the UserExternalIdentity table (#1323).
type ExternalIdentityDescriptor struct {
	Table   string `json:"table"`
	Columns struct {
		ID         string `json:"id"`
		User       string `json:"user"`
		Issuer     string `json:"issuer"`
		Subject    string `json:"subject"`
		CreatedAt  string `json:"createdAt"`
		LastSeenAt string `json:"lastSeenAt"`
		// DeactivatedAt and RemovedAt are the directory sync's, and go
		// together: a project without one has neither.
		DeactivatedAt string `json:"deactivatedAt,omitempty"`
		RemovedAt     string `json:"removedAt,omitempty"`
	} `json:"columns"`
}

// TenancyDescriptor describes a DB schema's @tenant table and optional
// @tenantMembers membership table (#923).
type TenancyDescriptor struct {
	TenantTable string                   `json:"tenantTable"`
	TenantKey   string                   `json:"tenantKey"`
	HostColumn  string                   `json:"hostColumn,omitempty"`
	Members     *TenantMembersDescriptor `json:"members,omitempty"`
}

// TenantMembersDescriptor describes the @tenantMembers membership table (#923).
type TenantMembersDescriptor struct {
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
	// Guest is "" unless the table marks its guests (#1360).
	Guest string `json:"guest,omitempty"`
}

// DescriptorUser is the table with the User trait.
type DescriptorUser struct {
	Type    string `json:"type"`
	Table   string `json:"table"`
	Columns struct {
		Key   string `json:"key"`
		Login string `json:"login"`
		Name  string `json:"name"`
		// Guest is "" unless the User trait names the field that says a
		// user is a guest (#1360).
		Guest string `json:"guest,omitempty"`
	} `json:"columns"`
	KeyScalar   string `json:"keyScalar"`
	LoginScalar string `json:"loginScalar"`
	NameScalar  string `json:"nameScalar"`
	// LoginRules are the login field's own Validate rules (#1035). Nil
	// when the field declares none, and in a descriptor written before
	// them.
	LoginRules *LoginRules `json:"loginRules,omitempty"`
}

// DescriptorSession is the Session table the loader adds.
type DescriptorSession struct {
	Table   string `json:"table"`
	Columns struct {
		ID         string `json:"id"`
		User       string `json:"user"`
		TokenHash  string `json:"tokenHash"`
		CreatedAt  string `json:"createdAt"`
		ExpiresAt  string `json:"expiresAt"`
		LastSeenAt string `json:"lastSeenAt"`
		RevokedAt  string `json:"revokedAt"`
	} `json:"columns"`
}

// DescriptorCredential is the UserCredential table the loader adds.
type DescriptorCredential struct {
	Table   string `json:"table"`
	Columns struct {
		ID                string `json:"id"`
		User              string `json:"user"`
		PasswordHash      string `json:"passwordHash"`
		PasswordChangedAt string `json:"passwordChangedAt"`
		DisabledAt        string `json:"disabledAt"`
		PendingAt         string `json:"pendingAt"`
	} `json:"columns"`
}

// DescriptorAPIKey is the UserApiKey table the loader adds (D114).
type DescriptorAPIKey struct {
	Table   string `json:"table"`
	Columns struct {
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
	} `json:"columns"`
}

// DescriptorOAuth is the four tables of an OAuth authorization server
// (#695).
type DescriptorOAuth struct {
	Client struct {
		Table   string `json:"table"`
		Columns struct {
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
		} `json:"columns"`
	} `json:"client"`
	Grant struct {
		Table   string `json:"table"`
		Columns struct {
			ID          string `json:"id"`
			User        string `json:"user"`
			Client      string `json:"client"`
			Permissions string `json:"permissions"`
			Resource    string `json:"resource"`
			CreatedAt   string `json:"createdAt"`
			ExpiresAt   string `json:"expiresAt"`
			LastUsedAt  string `json:"lastUsedAt"`
			RevokedAt   string `json:"revokedAt"`
		} `json:"columns"`
	} `json:"grant"`
	Code struct {
		Table   string `json:"table"`
		Columns struct {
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
		} `json:"columns"`
	} `json:"code"`
	Token struct {
		Table   string `json:"table"`
		Columns struct {
			ID        string `json:"id"`
			Grant     string `json:"grant"`
			Kind      string `json:"kind"`
			TokenHash string `json:"tokenHash"`
			CreatedAt string `json:"createdAt"`
			ExpiresAt string `json:"expiresAt"`
			UsedAt    string `json:"usedAt"`
			RevokedAt string `json:"revokedAt"`
		} `json:"columns"`
	} `json:"token"`
}

// names adds the member path of each of o's names to names.
func (o *DescriptorOAuth) names(names map[string]string) {
	add := func(prefix string, table string, columns any) {
		names[prefix+".table"] = table
		v := reflect.ValueOf(columns)
		for i := 0; i < v.NumField(); i++ {
			tag := strings.Split(v.Type().Field(i).Tag.Get("json"), ",")[0]
			names[prefix+".columns."+tag] = v.Field(i).String()
		}
	}
	add("oauth.client", o.Client.Table, o.Client.Columns)
	add("oauth.grant", o.Grant.Table, o.Grant.Columns)
	add("oauth.code", o.Code.Table, o.Code.Columns)
	add("oauth.token", o.Token.Table, o.Token.Columns)
}

// DescriptorRole is the table with the UserRole trait.
type DescriptorRole struct {
	Type    string `json:"type"`
	Table   string `json:"table"`
	Columns struct {
		Key         string `json:"key"`
		Name        string `json:"name"`
		Permissions string `json:"permissions"`
	} `json:"columns"`
	KeyScalar string `json:"keyScalar"`
}

// DescriptorRoleGrant is the UserRoleGrant table the loader adds beside a
// UserRole table.
type DescriptorRoleGrant struct {
	Table   string `json:"table"`
	Columns struct {
		ID        string `json:"id"`
		User      string `json:"user"`
		Role      string `json:"role"`
		GrantedAt string `json:"grantedAt"`
		Tenant    string `json:"tenant,omitempty"`
	} `json:"columns"`
}

// DescriptorRoleProposal is the UserRoleProposal table the loader adds
// beside a UserRole table that requires review (#625).
type DescriptorRoleProposal struct {
	Table   string `json:"table"`
	Columns struct {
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
	} `json:"columns"`
}

// DescriptorChannelIdentity is the @channelIdentities table (D153, #815):
// the columns the store writes and reads a login's email identity by.
type DescriptorChannelIdentity struct {
	Table   string `json:"table"`
	Columns struct {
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
	} `json:"columns"`
}

// ParseDescriptor reads an identity descriptor. It refuses any version but
// DescriptorVersion, unknown members, an empty name, a role table without
// its grant table or the other way round, and a name holding a NUL, which
// no quoting can carry. A descriptor without apiKey is one written before
// D114, one without oauth one written before #695, and one without
// channelIdentity one written before #815; each is read as it was.
func ParseDescriptor(data []byte) (Descriptor, error) {
	var d Descriptor
	if err := checkMemberNames(data, reflect.TypeOf(d)); err != nil {
		return Descriptor{}, fmt.Errorf("identity: descriptor: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&d); err != nil {
		return Descriptor{}, fmt.Errorf("identity: descriptor: %w", err)
	}
	if d.Version != DescriptorVersion {
		return Descriptor{}, fmt.Errorf("identity: descriptor: version %d, want %d", d.Version, DescriptorVersion)
	}
	if (d.Role == nil) != (d.RoleGrant == nil) {
		return Descriptor{}, errors.New("identity: descriptor: role and roleGrant are present together or not at all")
	}
	if d.RoleProposal != nil && d.Role == nil {
		return Descriptor{}, errors.New("identity: descriptor: roleProposal requires role and roleGrant")
	}
	if _, err := CompileLoginRules(d.User.LoginRules); err != nil {
		return Descriptor{}, fmt.Errorf("identity: descriptor: %w", err)
	}
	names := map[string]string{
		"user.type": d.User.Type, "user.table": d.User.Table,
		"user.columns.key": d.User.Columns.Key, "user.columns.login": d.User.Columns.Login, "user.columns.name": d.User.Columns.Name,
		"user.keyScalar": d.User.KeyScalar, "user.loginScalar": d.User.LoginScalar, "user.nameScalar": d.User.NameScalar,
		"session.table": d.Session.Table, "session.columns.id": d.Session.Columns.ID, "session.columns.user": d.Session.Columns.User,
		"session.columns.tokenHash": d.Session.Columns.TokenHash, "session.columns.createdAt": d.Session.Columns.CreatedAt,
		"session.columns.expiresAt": d.Session.Columns.ExpiresAt, "session.columns.lastSeenAt": d.Session.Columns.LastSeenAt,
		"session.columns.revokedAt": d.Session.Columns.RevokedAt,
		"credential.table":          d.Credential.Table, "credential.columns.id": d.Credential.Columns.ID,
		"credential.columns.user": d.Credential.Columns.User, "credential.columns.passwordHash": d.Credential.Columns.PasswordHash,
		"credential.columns.passwordChangedAt": d.Credential.Columns.PasswordChangedAt, "credential.columns.disabledAt": d.Credential.Columns.DisabledAt,
		"credential.columns.pendingAt": d.Credential.Columns.PendingAt,
	}
	if k := d.APIKey; k != nil {
		names["apiKey.table"], names["apiKey.columns.id"], names["apiKey.columns.user"] = k.Table, k.Columns.ID, k.Columns.User
		names["apiKey.columns.name"], names["apiKey.columns.tokenHash"], names["apiKey.columns.permissions"] = k.Columns.Name, k.Columns.TokenHash, k.Columns.Permissions
		names["apiKey.columns.createdAt"], names["apiKey.columns.expiresAt"] = k.Columns.CreatedAt, k.Columns.ExpiresAt
		names["apiKey.columns.lastUsedAt"], names["apiKey.columns.revokedAt"] = k.Columns.LastUsedAt, k.Columns.RevokedAt
		present := rawAPIKeyColumnKeys(data)
		if present["tokenHint"] || k.Columns.TokenHint != "" {
			names["apiKey.columns.tokenHint"] = k.Columns.TokenHint
		}
		if present["allowedOrigins"] || k.Columns.AllowedOrigins != "" {
			names["apiKey.columns.allowedOrigins"] = k.Columns.AllowedOrigins
		}
		if present["allowedAddresses"] || k.Columns.AllowedAddresses != "" {
			names["apiKey.columns.allowedAddresses"] = k.Columns.AllowedAddresses
		}
	}
	if o := d.OAuth; o != nil {
		o.names(names)
	}
	if r := d.Role; r != nil {
		names["role.type"], names["role.table"], names["role.keyScalar"] = r.Type, r.Table, r.KeyScalar
		names["role.columns.key"], names["role.columns.name"], names["role.columns.permissions"] = r.Columns.Key, r.Columns.Name, r.Columns.Permissions
		g := d.RoleGrant
		names["roleGrant.table"], names["roleGrant.columns.id"] = g.Table, g.Columns.ID
		names["roleGrant.columns.user"], names["roleGrant.columns.role"], names["roleGrant.columns.grantedAt"] = g.Columns.User, g.Columns.Role, g.Columns.GrantedAt
		if rawRoleGrantColumnKeys(data)["tenant"] || g.Columns.Tenant != "" {
			names["roleGrant.columns.tenant"] = g.Columns.Tenant
		}
	}
	if p := d.RoleProposal; p != nil {
		names["roleProposal.table"], names["roleProposal.columns.id"] = p.Table, p.Columns.ID
		names["roleProposal.columns.kind"], names["roleProposal.columns.status"] = p.Columns.Kind, p.Columns.Status
		names["roleProposal.columns.role"], names["roleProposal.columns.user"] = p.Columns.Role, p.Columns.User
		names["roleProposal.columns.roleName"], names["roleProposal.columns.permissions"] = p.Columns.RoleName, p.Columns.Permissions
		names["roleProposal.columns.proposedBy"], names["roleProposal.columns.proposedAt"] = p.Columns.ProposedBy, p.Columns.ProposedAt
		names["roleProposal.columns.decidedBy"], names["roleProposal.columns.decidedAt"] = p.Columns.DecidedBy, p.Columns.DecidedAt
		if rawRoleProposalColumnKeys(data)["tenant"] || p.Columns.Tenant != "" {
			names["roleProposal.columns.tenant"] = p.Columns.Tenant
		}
	}
	if c := d.ChannelIdentity; c != nil {
		names["channelIdentity.table"], names["channelIdentity.columns.id"] = c.Table, c.Columns.ID
		names["channelIdentity.columns.kind"], names["channelIdentity.columns.address"] = c.Columns.Kind, c.Columns.Address
		names["channelIdentity.columns.principalKind"], names["channelIdentity.columns.principal"] = c.Columns.PrincipalKind, c.Columns.Principal
		names["channelIdentity.columns.trust"], names["channelIdentity.columns.verifiedAt"] = c.Columns.Trust, c.Columns.VerifiedAt
		names["channelIdentity.columns.createdAt"], names["channelIdentity.columns.revokedAt"] = c.Columns.CreatedAt, c.Columns.RevokedAt
		present := rawChannelIdentityColumnKeys(data)
		if present["loginOwned"] || c.Columns.LoginOwned != "" {
			names["channelIdentity.columns.loginOwned"] = c.Columns.LoginOwned
		}
		if present["tenant"] || c.Columns.Tenant != "" {
			names["channelIdentity.columns.tenant"] = c.Columns.Tenant
		}
	}
	if x := d.ExternalIdentity; x != nil {
		names["externalIdentity.table"], names["externalIdentity.columns.id"], names["externalIdentity.columns.user"] = x.Table, x.Columns.ID, x.Columns.User
		names["externalIdentity.columns.issuer"], names["externalIdentity.columns.subject"] = x.Columns.Issuer, x.Columns.Subject
		names["externalIdentity.columns.createdAt"], names["externalIdentity.columns.lastSeenAt"] = x.Columns.CreatedAt, x.Columns.LastSeenAt
		if x.Columns.DeactivatedAt != "" || x.Columns.RemovedAt != "" {
			names["externalIdentity.columns.deactivatedAt"], names["externalIdentity.columns.removedAt"] = x.Columns.DeactivatedAt, x.Columns.RemovedAt
		}
	}
	if x := d.Directory; x != nil {
		team, member, sync := x.Team, x.TeamMember, x.Sync
		names["directory.team.nameScalar"] = team.NameScalar
		names["directory.team.table"], names["directory.team.columns.key"], names["directory.team.columns.name"] = team.Table, team.Columns.Key, team.Columns.Name
		names["directory.team.columns.externalId"], names["directory.team.columns.syncedAt"] = team.Columns.ExternalID, team.Columns.SyncedAt
		names["directory.teamMember.table"], names["directory.teamMember.columns.id"] = member.Table, member.Columns.ID
		names["directory.teamMember.columns.team"], names["directory.teamMember.columns.member"] = member.Columns.Team, member.Columns.Member
		names["directory.teamMember.columns.createdAt"], names["directory.teamMember.columns.syncedAt"] = member.Columns.CreatedAt, member.Columns.SyncedAt
		names["directory.sync.table"], names["directory.sync.columns.id"], names["directory.sync.columns.startedAt"] = sync.Table, sync.Columns.ID, sync.Columns.StartedAt
	}
	if g := d.User.Columns.Guest; g != "" {
		names["user.columns.guest"] = g
	}
	if i := d.Invitation; i != nil {
		if err := i.Check(); err != nil {
			return Descriptor{}, fmt.Errorf("identity: descriptor: invitation%w", err)
		}
	}
	if td := d.Tenancy; td != nil {
		names["tenancy.tenantTable"], names["tenancy.tenantKey"] = td.TenantTable, td.TenantKey
		if rawTenancyKeys(data)["hostColumn"] || td.HostColumn != "" {
			names["tenancy.hostColumn"] = td.HostColumn
		}
		if m := td.Members; m != nil {
			names["tenancy.members.table"] = m.Table
			names["tenancy.members.columns.id"] = m.Columns.ID
			names["tenancy.members.columns.tenant"] = m.Columns.Tenant
			names["tenancy.members.columns.user"] = m.Columns.User
			names["tenancy.members.columns.createdAt"] = m.Columns.CreatedAt
			names["tenancy.members.columns.revokedAt"] = m.Columns.RevokedAt
			if m.Columns.Guest != "" {
				names["tenancy.members.columns.guest"] = m.Columns.Guest
			}
		}
	}
	for _, member := range slices.Sorted(maps.Keys(names)) {
		name := names[member]
		if name == "" {
			return Descriptor{}, fmt.Errorf("identity: descriptor: %s is empty", member)
		}
		if strings.ContainsRune(name, 0) {
			return Descriptor{}, fmt.Errorf("identity: descriptor: %s holds a NUL", member)
		}
	}
	return d, nil
}

// rawAPIKeyColumnKeys reports which keys appear explicitly in apiKey.columns,
// so optional v1 columns (tokenHint, allowedOrigins, allowedAddresses) can be
// omitted by older descriptors while still rejecting an explicit empty string.
func rawAPIKeyColumnKeys(data []byte) map[string]bool {
	var raw struct {
		APIKey *struct {
			Columns map[string]json.RawMessage `json:"columns"`
		} `json:"apiKey"`
	}
	if err := json.Unmarshal(data, &raw); err != nil || raw.APIKey == nil {
		return nil
	}
	present := make(map[string]bool, len(raw.APIKey.Columns))
	for k := range raw.APIKey.Columns {
		present[k] = true
	}
	return present
}

// rawChannelIdentityColumnKeys reports which keys appear explicitly in
// channelIdentity.columns, so optional v1 columns (loginOwned) can be omitted
// by older descriptors while still rejecting an explicit empty string.
func rawChannelIdentityColumnKeys(data []byte) map[string]bool {
	var raw struct {
		ChannelIdentity *struct {
			Columns map[string]json.RawMessage `json:"columns"`
		} `json:"channelIdentity"`
	}
	if err := json.Unmarshal(data, &raw); err != nil || raw.ChannelIdentity == nil {
		return nil
	}
	present := make(map[string]bool, len(raw.ChannelIdentity.Columns))
	for k := range raw.ChannelIdentity.Columns {
		present[k] = true
	}
	return present
}

func rawRoleGrantColumnKeys(data []byte) map[string]bool {
	var raw struct {
		RoleGrant *struct {
			Columns map[string]json.RawMessage `json:"columns"`
		} `json:"roleGrant"`
	}
	if err := json.Unmarshal(data, &raw); err != nil || raw.RoleGrant == nil {
		return nil
	}
	present := make(map[string]bool, len(raw.RoleGrant.Columns))
	for k := range raw.RoleGrant.Columns {
		present[k] = true
	}
	return present
}

func rawRoleProposalColumnKeys(data []byte) map[string]bool {
	var raw struct {
		RoleProposal *struct {
			Columns map[string]json.RawMessage `json:"columns"`
		} `json:"roleProposal"`
	}
	if err := json.Unmarshal(data, &raw); err != nil || raw.RoleProposal == nil {
		return nil
	}
	present := make(map[string]bool, len(raw.RoleProposal.Columns))
	for k := range raw.RoleProposal.Columns {
		present[k] = true
	}
	return present
}

func rawTenancyKeys(data []byte) map[string]bool {
	var raw struct {
		Tenancy map[string]json.RawMessage `json:"tenancy"`
	}
	if err := json.Unmarshal(data, &raw); err != nil || raw.Tenancy == nil {
		return nil
	}
	present := make(map[string]bool, len(raw.Tenancy))
	for k := range raw.Tenancy {
		present[k] = true
	}
	return present
}
