package identitydesc_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/identitydesc"
	"github.com/parable-work/superschematic/internal/generator/identitydesc/identitytest"
	"github.com/parable-work/superschematic/internal/generator/patterndialect"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader/access"
	"github.com/parable-work/superschematic/internal/loader/identity"
	"github.com/parable-work/superschematic/internal/loader/tenancy"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// withRoles is the descriptor of the schema with a Role table whose User
// trait names displayName: every member, in the order the runtimes read.
const withRoles = `{
  "version": 1,
  "user": {
    "type": "Account",
    "table": "account",
    "columns": {
      "key": "id",
      "login": "email",
      "name": "display_name"
    },
    "keyScalar": "Identity.UUID",
    "loginScalar": "Contact.Email",
    "nameScalar": "string"
  },
  "session": {
    "table": "session",
    "columns": {
      "id": "id",
      "user": "user_id",
      "tokenHash": "token_hash",
      "createdAt": "created_at",
      "expiresAt": "expires_at",
      "lastSeenAt": "last_seen_at",
      "revokedAt": "revoked_at"
    }
  },
  "credential": {
    "table": "user_credential",
    "columns": {
      "id": "id",
      "user": "user_id",
      "passwordHash": "password_hash",
      "passwordChangedAt": "password_changed_at",
      "disabledAt": "disabled_at",
      "pendingAt": "pending_at"
    }
  },
  "apiKey": {
    "table": "user_api_key",
    "columns": {
      "id": "id",
      "user": "user_id",
      "name": "name",
      "tokenHash": "token_hash",
      "tokenHint": "token_hint",
      "permissions": "permissions",
      "allowedOrigins": "allowed_origins",
      "allowedAddresses": "allowed_addresses",
      "createdAt": "created_at",
      "expiresAt": "expires_at",
      "lastUsedAt": "last_used_at",
      "revokedAt": "revoked_at"
    }
  },
  "oauth": {
    "client": {
      "table": "oauth_client",
      "columns": {
        "id": "id",
        "clientId": "client_id",
        "kind": "kind",
        "name": "name",
        "uri": "uri",
        "redirectUris": "redirect_uris",
        "createdAt": "created_at",
        "refreshedAt": "refreshed_at",
        "freshUntil": "fresh_until",
        "lastUsedAt": "last_used_at"
      }
    },
    "grant": {
      "table": "oauth_grant",
      "columns": {
        "id": "id",
        "user": "user_id",
        "client": "client_id",
        "permissions": "permissions",
        "resource": "resource",
        "createdAt": "created_at",
        "expiresAt": "expires_at",
        "lastUsedAt": "last_used_at",
        "revokedAt": "revoked_at"
      }
    },
    "code": {
      "table": "oauth_code",
      "columns": {
        "id": "id",
        "client": "client_id",
        "user": "user_id",
        "grant": "grant_id",
        "redirectUri": "redirect_uri",
        "codeChallenge": "code_challenge",
        "state": "state",
        "scope": "scope",
        "resource": "resource",
        "nonce": "nonce",
        "codeHash": "code_hash",
        "createdAt": "created_at",
        "expiresAt": "expires_at",
        "usedAt": "used_at"
      }
    },
    "token": {
      "table": "oauth_token",
      "columns": {
        "id": "id",
        "grant": "grant_id",
        "kind": "kind",
        "tokenHash": "token_hash",
        "createdAt": "created_at",
        "expiresAt": "expires_at",
        "usedAt": "used_at",
        "revokedAt": "revoked_at"
      }
    }
  },
  "role": {
    "type": "Role",
    "table": "role",
    "columns": {
      "key": "id",
      "name": "name",
      "permissions": "permissions"
    },
    "keyScalar": "Identity.UUID"
  },
  "roleGrant": {
    "table": "user_role_grant",
    "columns": {
      "id": "id",
      "user": "user_id",
      "role": "role_id",
      "grantedAt": "granted_at"
    }
  }
}
`

func describe(t *testing.T, schema *ir.Schema) identitydesc.Descriptor {
	t.Helper()
	d, ok, err := identitydesc.Describe(schema)
	if err != nil || !ok {
		t.Fatalf("Describe = %v, %v; want a descriptor", ok, err)
	}
	return d
}

func encode(t *testing.T, d identitydesc.Descriptor) string {
	t.Helper()
	b, err := d.JSON()
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestDescribeWithRoles checks the whole document for the schema with a
// Role table, and that two encodings of it are the same bytes.
func TestDescribeWithRoles(t *testing.T) {
	schema := identitytest.Schema(t, identitytest.Options{Roles: true, Name: "displayName"})
	got := encode(t, describe(t, schema))
	if got != withRoles {
		t.Fatalf("descriptor:\n%s\nwant:\n%s", got, withRoles)
	}
	if again := encode(t, describe(t, schema)); again != got {
		t.Fatalf("a second encoding differs:\n%s", again)
	}
}

// TestDescribeVariants covers a schema without roles, whose descriptor has
// no role members; a user key that is not a UUID; and a login whose field
// name and column differ, which is also the name when the trait names
// none.
func TestDescribeVariants(t *testing.T) {
	t.Run("no roles", func(t *testing.T) {
		d := describe(t, identitytest.Schema(t, identitytest.Options{Name: "displayName"}))
		if d.Role != nil || d.RoleGrant != nil {
			t.Fatalf("role %+v, roleGrant %+v; want neither", d.Role, d.RoleGrant)
		}
		text := encode(t, d)
		if strings.Contains(text, `"role`) {
			t.Fatalf("the descriptor names a role member:\n%s", text)
		}
		want, _, _ := strings.Cut(withRoles, `,
  "role": {`)
		if text != want+"\n}\n" {
			t.Fatalf("descriptor:\n%s\nwant the roles' descriptor without its role members", text)
		}
	})
	t.Run("integer key", func(t *testing.T) {
		d := describe(t, identitytest.Schema(t, identitytest.Options{Roles: true, Key: identitytest.Int64}))
		if d.User.KeyScalar != identitytest.Int64 || d.User.Columns.Key != "id" {
			t.Fatalf("user key %q of %s, want id of %s", d.User.Columns.Key, d.User.KeyScalar, identitytest.Int64)
		}
		if d.Session.Columns.User != "user_id" || d.RoleGrant.Columns.User != "user_id" {
			t.Fatalf("session user %q, grant user %q; want user_id", d.Session.Columns.User, d.RoleGrant.Columns.User)
		}
	})
	t.Run("named tables", func(t *testing.T) {
		// @table and @column name the user model's own tables and their
		// columns (D85), and the identity stores, which quote every name
		// the descriptor gives, read them there.
		schema := identitytest.Schema(t, identitytest.Options{Roles: true, Name: "displayName"})
		user, role := schema.UserTable(), schema.UserRoleTable()
		user.SQLName, role.SQLName = "appAccount", "appRole"
		for _, fd := range user.Fields {
			switch fd.Name {
			case "id":
				fd.SQLName = "accountId"
			case "displayName":
				fd.SQLName = "displayName"
			}
		}
		d := describe(t, schema)
		if d.User.Table != "appAccount" || d.User.Columns.Key != "accountId" || d.User.Columns.Name != "displayName" || d.Role.Table != "appRole" {
			t.Fatalf("user %+v, role %+v", d.User, d.Role)
		}
		// The credential table the user model adds takes no override, and
		// its columns, D81's pendingAt among them, keep their names through
		// the same seam beside the renamed user table.
		if c := d.Credential; c.Table != "user_credential" || c.Columns.User != "user_id" || c.Columns.PendingAt != "pending_at" {
			t.Fatalf("credential %+v", c)
		}
	})
	t.Run("login column", func(t *testing.T) {
		d := describe(t, identitytest.Schema(t, identitytest.Options{Login: "emailAddress"}))
		if d.User.Columns.Login != "email_address" || d.User.Columns.Name != "email_address" {
			t.Fatalf("login %q, name %q; want email_address for both", d.User.Columns.Login, d.User.Columns.Name)
		}
		if d.User.LoginScalar != identitytest.Email {
			t.Fatalf("login scalar %q, want %s", d.User.LoginScalar, identitytest.Email)
		}
	})
}

// TestDescribeWithoutAUserTable: a schema with no User table has no
// descriptor and no error.
func TestDescribeWithoutAUserTable(t *testing.T) {
	schema, err := loader.LoadService(filepath.FromSlash("../../loader/tsreader/testdata/services/fixture-db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := identitydesc.Describe(schema); ok || err != nil {
		t.Fatalf("Describe = %v, %v; want no descriptor and no error", ok, err)
	}
}

// TestDescribeRoleProposal: RoleProposal is omitted when review is off, and
// populated with every UserRoleProposal column when UserRole.Review is set (#625).
func TestDescribeRoleProposal(t *testing.T) {
	plain := identitytest.Schema(t, identitytest.Options{Roles: true})
	d, ok, err := identitydesc.Describe(plain)
	if err != nil || !ok {
		t.Fatalf("Describe plain = %v, %v", ok, err)
	}
	if d.RoleProposal != nil {
		t.Fatalf("expected nil RoleProposal without review, got %+v", d.RoleProposal)
	}

	reviewed := identitytest.Schema(t, identitytest.Options{Roles: true})
	reviewed.Types["Role"].UserRole = &ir.UserRoleTrait{Review: &ir.RoleReviewConfig{Permission: "identity.roles.review"}}
	// Re-run identity expansion to add UserRoleProposal.
	delete(reviewed.Types, ir.IdentitySessionTable)
	delete(reviewed.Types, ir.IdentityCredentialTable)
	delete(reviewed.Types, ir.IdentityAPIKeyTable)
	delete(reviewed.Types, ir.IdentityOAuthClientTable)
	delete(reviewed.Types, ir.IdentityOAuthGrantTable)
	delete(reviewed.Types, ir.IdentityOAuthCodeTable)
	delete(reviewed.Types, ir.IdentityOAuthTokenTable)
	delete(reviewed.Types, ir.IdentityRoleGrantTable)
	identity.Expand(reviewed, identity.Options{})

	d, ok, err = identitydesc.Describe(reviewed)
	if err != nil || !ok {
		t.Fatalf("Describe reviewed = %v, %v", ok, err)
	}
	if d.RoleProposal == nil {
		t.Fatal("expected RoleProposal when UserRole.Review is set")
	}
	if d.RoleProposal.Table != "user_role_proposal" {
		t.Errorf("RoleProposal.Table = %q, want user_role_proposal", d.RoleProposal.Table)
	}
	if d.RoleProposal.Columns.ProposedBy != "proposed_by_id" || d.RoleProposal.Columns.DecidedBy != "decided_by_id" || d.RoleProposal.Columns.Role != "role_id" || d.RoleProposal.Columns.User != "user_id" {
		t.Errorf("RoleProposal.Columns = %+v", d.RoleProposal.Columns)
	}
}

// TestDescribeChannelIdentity (#815): a schema with a @channelIdentities
// table, an email login and a UUID key names the table, where a login is
// written as its user's email identity; one whose login is not an email,
// or whose key is not a UUID, names none.
func TestDescribeChannelIdentity(t *testing.T) {
	d := describe(t, identitytest.Schema(t, identitytest.Options{ChannelIdentities: true}))
	want := identitydesc.ChannelIdentity{
		Table: "channel_identity",
		Columns: identitydesc.ChannelIdentityColumns{
			ID: "id", Kind: "kind", Address: "address", PrincipalKind: "principal_kind", Principal: "principal",
			Trust: "trust", VerifiedAt: "verified_at", CreatedAt: "created_at", RevokedAt: "revoked_at",
			LoginOwned: "login_owned",
		},
	}
	if d.ChannelIdentity == nil || *d.ChannelIdentity != want {
		t.Fatalf("channelIdentity = %+v, want %+v", d.ChannelIdentity, want)
	}
	const last = `  "channelIdentity": {
    "table": "channel_identity",
    "columns": {
      "id": "id",
      "kind": "kind",
      "address": "address",
      "principalKind": "principal_kind",
      "principal": "principal",
      "trust": "trust",
      "verifiedAt": "verified_at",
      "createdAt": "created_at",
      "revokedAt": "revoked_at",
      "loginOwned": "login_owned"
    }
  }
}
`
	if text := encode(t, d); !strings.HasSuffix(text, last) {
		t.Fatalf("channelIdentity is not the descriptor's last member:\n%s", text)
	}
	// A tenant's table names its tenant column (#923).
	scoped := identitytest.Schema(t, identitytest.Options{ChannelIdentities: true})
	scoped.ChannelIdentitiesTable().TenantScoped = true
	want.Columns.Tenant = "tenant_id"
	if d := describe(t, scoped); d.ChannelIdentity == nil || *d.ChannelIdentity != want {
		t.Fatalf("a tenant's channelIdentity = %+v, want %+v", d.ChannelIdentity, want)
	}
	if d := describe(t, identitytest.Schema(t, identitytest.Options{ChannelIdentities: true, Key: identitytest.Int64})); d.ChannelIdentity != nil {
		t.Fatalf("an integer key: channelIdentity = %+v, want none", d.ChannelIdentity)
	}
	notEmail := identitytest.Schema(t, identitytest.Options{ChannelIdentities: true})
	for _, fd := range notEmail.UserTable().Fields {
		if fd.Name == "email" {
			fd.TypeRef.Name = "string"
		}
	}
	if d := describe(t, notEmail); d.ChannelIdentity != nil {
		t.Fatalf("a login that is no email: channelIdentity = %+v, want none", d.ChannelIdentity)
	}
	if d := describe(t, identitytest.Schema(t, identitytest.Options{})); d.ChannelIdentity != nil {
		t.Fatalf("no @channelIdentities table: channelIdentity = %+v, want none", d.ChannelIdentity)
	}
}

// TestDescribeRefuses checks each schema the descriptor cannot name: an
// added table missing, or authored rather than added, a field missing, and
// a relation to another table.
func TestDescribeRefuses(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*ir.Schema)
		want string
	}{
		{"no Session table", func(s *ir.Schema) { delete(s.Types, ir.IdentitySessionTable) },
			"identitydesc: the schema has a User table but no Session table, which the loader adds beside it"},
		{"no UserCredential table", func(s *ir.Schema) { delete(s.Types, ir.IdentityCredentialTable) },
			"identitydesc: the schema has a User table but no UserCredential table, which the loader adds beside it"},
		{"no UserRoleGrant table", func(s *ir.Schema) { delete(s.Types, ir.IdentityRoleGrantTable) },
			"identitydesc: the schema has a User table but no UserRoleGrant table, which the loader adds beside it"},
		{"an authored Session table", func(s *ir.Schema) { s.Types[ir.IdentitySessionTable].Origin = "" },
			`identitydesc: the schema's Session table is not the one the loader adds beside its User table: its origin is "", not "identity"`},
		{"no login field", func(s *ir.Schema) { s.Types["Account"].User.Login = "handle" },
			"identitydesc: table Account has no field handle"},
		{"no role permissions", func(s *ir.Schema) { dropField(s.Types["Role"], ir.IdentityRolePermissionsField) },
			"identitydesc: table Role has no field permissions"},
		{"no session key", func(s *ir.Schema) { dropField(s.Types[ir.IdentitySessionTable], "id") },
			"identitydesc: table Session has no key field"},
		{"no revokedAt", func(s *ir.Schema) { dropField(s.Types[ir.IdentitySessionTable], ir.IdentitySessionRevokedAtField) },
			"identitydesc: table Session has no field revokedAt"},
		{"a grant's role names the user table", func(s *ir.Schema) {
			for _, fd := range s.Types[ir.IdentityRoleGrantTable].Fields {
				if fd.Name == ir.IdentityRoleGrantRoleField {
					fd.TypeRef.Name, fd.Relation.Type = "Account", "Account"
				}
			}
		}, "identitydesc: UserRoleGrant.role is not a relation to Role"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema := identitytest.Schema(t, identitytest.Options{Roles: true})
			tc.edit(schema)
			_, ok, err := identitydesc.Describe(schema)
			if ok || err == nil || err.Error() != tc.want {
				t.Fatalf("Describe = %v, %v; want the error %q", ok, err, tc.want)
			}
		})
	}
}

func dropField(td *ir.TypeDef, name string) {
	kept := td.Fields[:0]
	for _, fd := range td.Fields {
		if fd.Name != name {
			kept = append(kept, fd)
		}
	}
	td.Fields = kept
}

// TestDescriptorNamesTheGeneratedTables checks each variant's descriptor
// against the DDL the sql generator writes for the same schema: every
// table and column it names exists, the column a store writes quoted is
// the one the DDL created, and each relation column is a foreign key to
// the user or role table's key.
func TestDescriptorNamesTheGeneratedTables(t *testing.T) {
	for name, opts := range map[string]identitytest.Options{
		"roles":         {Roles: true, Name: "displayName"},
		"no roles":      {},
		"integer key":   {Roles: true, Key: identitytest.Int64},
		"login column":  {Roles: true, Login: "emailAddress"},
		"name is login": {Roles: true},
	} {
		t.Run(name, func(t *testing.T) {
			schema := identitytest.Schema(t, opts)
			d := describe(t, schema)
			ddl, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: identitytest.Service})
			if err != nil {
				t.Fatal(err)
			}
			tables := map[string]sqlgen.Table{}
			for _, table := range ddl.Tables {
				tables[table.Name] = table
			}
			check := func(table string, columns map[string]string, refs map[string]string) {
				t.Helper()
				created, ok := tables[table]
				if !ok {
					t.Errorf("the descriptor names table %s, which the DDL does not create", table)
					return
				}
				if created.QuotedName != table && created.QuotedName != `"`+table+`"` {
					t.Errorf("the DDL creates table %s as %s, which quoting %s does not name", table, created.QuotedName, table)
				}
				for role, column := range columns {
					var found bool
					for _, col := range created.Columns {
						if col.Name != column {
							continue
						}
						found = true
						if col.QuotedName != column && col.QuotedName != `"`+column+`"` {
							t.Errorf("%s.%s (%s) is created as %s, which quoting it does not name", table, column, role, col.QuotedName)
						}
					}
					if !found {
						t.Errorf("the descriptor names %s.%s as %s, which the DDL does not create", table, column, role)
					}
				}
				for column, target := range refs {
					var found bool
					for _, fk := range created.ForeignKeys {
						if fk.Column == column && fk.RefTable == target && fk.OnDelete == "CASCADE" {
							found = true
						}
					}
					if !found {
						t.Errorf("%s.%s is no cascading foreign key to %s", table, column, target)
					}
				}
			}
			u := d.User.Columns
			check(d.User.Table, map[string]string{"key": u.Key, "login": u.Login, "name": u.Name}, nil)
			if pk := tables[d.User.Table].PrimaryKey; pk != u.Key && pk != `"`+u.Key+`"` {
				t.Errorf("the user table's primary key is %s, the descriptor's key %s", tables[d.User.Table].PrimaryKey, u.Key)
			}
			s := d.Session.Columns
			check(d.Session.Table, map[string]string{
				"id": s.ID, "user": s.User, "tokenHash": s.TokenHash, "createdAt": s.CreatedAt,
				"expiresAt": s.ExpiresAt, "lastSeenAt": s.LastSeenAt, "revokedAt": s.RevokedAt,
			}, map[string]string{s.User: d.User.Table})
			c := d.Credential.Columns
			check(d.Credential.Table, map[string]string{
				"id": c.ID, "user": c.User, "passwordHash": c.PasswordHash,
				"passwordChangedAt": c.PasswordChangedAt, "disabledAt": c.DisabledAt, "pendingAt": c.PendingAt,
			}, map[string]string{c.User: d.User.Table})
			if (d.Role != nil) != opts.Roles || (d.RoleGrant != nil) != opts.Roles {
				t.Fatalf("role %v, roleGrant %v; want both only with roles", d.Role != nil, d.RoleGrant != nil)
			}
			if !opts.Roles {
				return
			}
			r := d.Role.Columns
			check(d.Role.Table, map[string]string{"key": r.Key, "name": r.Name, "permissions": r.Permissions}, nil)
			g := d.RoleGrant.Columns
			check(d.RoleGrant.Table, map[string]string{"id": g.ID, "user": g.User, "role": g.Role, "grantedAt": g.GrantedAt},
				map[string]string{g.User: d.User.Table, g.Role: d.Role.Table})
		})
	}
}

// TestDescribeWithTenancy checks Descriptor.Tenancy and tenant-scoped
// RoleGrant / RoleProposal columns (#923), while confirming non-tenant
// schemas omit every tenancy field.
func TestDescribeWithTenancy(t *testing.T) {
	t.Run("non-tenant omits tenancy fields", func(t *testing.T) {
		schema := identitytest.Schema(t, identitytest.Options{Roles: true, Name: "displayName"})
		got := encode(t, describe(t, schema))
		if got != withRoles {
			t.Fatalf("non-tenant descriptor drifted:\n%s", got)
		}
		if strings.Contains(got, `"tenancy"`) || strings.Contains(got, `"tenant"`) {
			t.Fatalf("non-tenant descriptor contains tenancy keys:\n%s", got)
		}
	})

	t.Run("full tenancy with hostField, members, roles, and review", func(t *testing.T) {
		schema := ir.NewSchema("tenant-app-db", ir.SchemaKindDB)
		schema.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID"}}
		schema.Scalars["Contact.Email"] = &ir.ScalarDef{Name: "Contact.Email", LanguagePrimitive: ir.LanguageString, CaseInsensitive: true, TypeMappings: map[string]string{"sql": "CITEXT"}}
		schema.Scalars["Temporal.DateTime"] = &ir.ScalarDef{Name: "Temporal.DateTime", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "TIMESTAMPTZ"}}
		schema.Types["Account"] = &ir.TypeDef{
			Name: "Account",
			Role: ir.RoleDBTable,
			User: &ir.UserTrait{Login: "email", Name: "displayName"},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "email", TypeRef: ir.TypeRef{Name: "Contact.Email"}, Required: true, Unique: true},
				{Name: "displayName", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			},
		}
		schema.Types["Role"] = &ir.TypeDef{
			Name:     "Role",
			Role:     ir.RoleDBTable,
			UserRole: &ir.UserRoleTrait{Review: &ir.RoleReviewConfig{Permission: "identity.roles.review"}},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Unique: true},
				{Name: "permissions", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true},
			},
		}
		schema.Types["Workspace"] = &ir.TypeDef{
			Name:   "Workspace",
			Role:   ir.RoleDBTable,
			Tenant: &ir.TenantDef{HostField: "hostDomain"},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "hostDomain", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Unique: true},
			},
		}
		schema.Types["WorkspaceMember"] = &ir.TypeDef{
			Name:          "WorkspaceMember",
			Role:          ir.RoleDBTable,
			TenantMembers: &ir.TenantMembersDef{},
		}
		tenancy.Expand(schema)
		identity.Expand(schema, identity.Options{})

		d := describe(t, schema)
		if d.Version != 1 {
			t.Fatalf("Version = %d, want 1", d.Version)
		}
		if d.Tenancy == nil {
			t.Fatal("Descriptor.Tenancy = nil")
		}
		if d.Tenancy.TenantTable != "workspace" || d.Tenancy.TenantKey != "id" || d.Tenancy.HostColumn != "host_domain" {
			t.Fatalf("Descriptor.Tenancy = %+v", d.Tenancy)
		}
		if d.Tenancy.Members == nil || d.Tenancy.Members.Table != "workspace_member" {
			t.Fatalf("Descriptor.Tenancy.Members = %+v", d.Tenancy.Members)
		}
		wantCols := identitydesc.TenantMembersColumns{
			ID:        "id",
			Tenant:    "tenant_id",
			User:      "user_id",
			CreatedAt: "created_at",
			RevokedAt: "revoked_at",
		}
		if d.Tenancy.Members.Columns != wantCols {
			t.Fatalf("Members.Columns = %+v, want %+v", d.Tenancy.Members.Columns, wantCols)
		}
		if d.RoleGrant == nil || d.RoleGrant.Columns.Tenant != "tenant_id" {
			t.Fatalf("RoleGrant = %+v, want tenant_id", d.RoleGrant)
		}
		if d.RoleProposal == nil || d.RoleProposal.Columns.Tenant != "tenant_id" {
			t.Fatalf("RoleProposal = %+v, want tenant_id", d.RoleProposal)
		}
	})

	t.Run("tenant without hostField, members, or roles", func(t *testing.T) {
		schema := ir.NewSchema("minimal-tenant-db", ir.SchemaKindDB)
		schema.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID"}}
		schema.Scalars["Contact.Email"] = &ir.ScalarDef{Name: "Contact.Email", LanguagePrimitive: ir.LanguageString, CaseInsensitive: true, TypeMappings: map[string]string{"sql": "CITEXT"}}
		schema.Types["Account"] = &ir.TypeDef{
			Name: "Account",
			Role: ir.RoleDBTable,
			User: &ir.UserTrait{Login: "email"},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "email", TypeRef: ir.TypeRef{Name: "Contact.Email"}, Required: true, Unique: true},
			},
		}
		schema.Types["Tenant"] = &ir.TypeDef{
			Name:   "Tenant",
			Role:   ir.RoleDBTable,
			Tenant: &ir.TenantDef{},
			Fields: []*ir.FieldDef{
				{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			},
		}
		tenancy.Expand(schema)
		identity.Expand(schema, identity.Options{})

		d := describe(t, schema)
		if d.Tenancy == nil || d.Tenancy.TenantTable != "tenant" || d.Tenancy.TenantKey != "id" || d.Tenancy.HostColumn != "" || d.Tenancy.Members != nil {
			t.Fatalf("minimal Descriptor.Tenancy = %+v", d.Tenancy)
		}
		text := encode(t, d)
		if strings.Contains(text, `"hostColumn"`) || strings.Contains(text, `"members"`) {
			t.Fatalf("optional tenancy fields should be omitted:\n%s", text)
		}
	})
}

func TestIdentityExpandedTableNamingOverrides(t *testing.T) {
	schema := ir.NewSchema("custom-auth-db", ir.SchemaKindDB)
	schema.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID"}}
	schema.Scalars["Contact.Email"] = &ir.ScalarDef{Name: "Contact.Email", LanguagePrimitive: ir.LanguageString, CaseInsensitive: true, TypeMappings: map[string]string{"sql": "CITEXT"}}
	schema.Types["Account"] = &ir.TypeDef{
		Name: "Account",
		Role: ir.RoleDBTable,
		User: &ir.UserTrait{
			Login: "email",
			Session: &ir.IdentityTableNaming{
				Table: "auth_sessions",
				Columns: map[string]string{
					"user":      "account_id",
					"tokenHash": "session_token_hash",
					"revokedAt": "invalidated_at",
				},
			},
			Credential: &ir.IdentityTableNaming{
				Table: "auth_credentials",
				Columns: map[string]string{
					"user":         "account_id",
					"passwordHash": "pw_hash",
				},
			},
		},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			{Name: "email", TypeRef: ir.TypeRef{Name: "Contact.Email"}, Required: true, Unique: true},
		},
	}
	schema.Types["Role"] = &ir.TypeDef{
		Name: "Role",
		Role: ir.RoleDBTable,
		UserRole: &ir.UserRoleTrait{
			Grant: &ir.IdentityTableNaming{
				Table: "auth_role_grants",
				Columns: map[string]string{
					"user":      "account_id",
					"role":      "role_ref",
					"grantedAt": "assigned_at",
				},
			},
		},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Unique: true},
			{Name: "permissions", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true},
		},
	}
	identity.Expand(schema, identity.Options{})

	d := describe(t, schema)
	if d.Session.Table != "auth_sessions" || d.Session.Columns.User != "account_id" || d.Session.Columns.TokenHash != "session_token_hash" || d.Session.Columns.RevokedAt != "invalidated_at" {
		t.Fatalf("Session descriptor = %+v", d.Session)
	}
	if d.Credential.Table != "auth_credentials" || d.Credential.Columns.User != "account_id" || d.Credential.Columns.PasswordHash != "pw_hash" {
		t.Fatalf("Credential descriptor = %+v", d.Credential)
	}
	if d.RoleGrant == nil || d.RoleGrant.Table != "auth_role_grants" || d.RoleGrant.Columns.User != "account_id" || d.RoleGrant.Columns.Role != "role_ref" || d.RoleGrant.Columns.GrantedAt != "assigned_at" {
		t.Fatalf("RoleGrant descriptor = %+v", d.RoleGrant)
	}

	ddl, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: "custom-auth-db"})
	if err != nil {
		t.Fatalf("sqlgen: %v", err)
	}
	dir := t.TempDir()
	if err := sqlgen.WriteDDL(ddl, dir); err != nil {
		t.Fatalf("WriteDDL: %v", err)
	}
	createBytes, err := os.ReadFile(filepath.Join(dir, "create.sql"))
	if err != nil {
		t.Fatalf("read create.sql: %v", err)
	}
	createSQL := string(createBytes)
	for _, want := range []string{
		"auth_sessions", "session_token_hash", "invalidated_at",
		"auth_credentials", "pw_hash",
		"auth_role_grants", "role_ref", "assigned_at",
	} {
		if !strings.Contains(createSQL, want) {
			t.Errorf("DDL missing %q:\n%s", want, createSQL)
		}
	}
}

// TestIdentityAPIKeyOAuthAndProposalNamingOverrides: the descriptor and the
// DDL take the names the User trait's apiKey and OAuth options and the
// UserRole trait's proposal give the tables the expansion adds (#661).
func TestIdentityAPIKeyOAuthAndProposalNamingOverrides(t *testing.T) {
	schema := ir.NewSchema("custom-auth-db", ir.SchemaKindDB)
	schema.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID"}}
	schema.Scalars["Contact.Email"] = &ir.ScalarDef{Name: "Contact.Email", LanguagePrimitive: ir.LanguageString, CaseInsensitive: true, TypeMappings: map[string]string{"sql": "CITEXT"}}
	schema.Types["Account"] = &ir.TypeDef{
		Name: "Account",
		Role: ir.RoleDBTable,
		User: &ir.UserTrait{
			Login:       "email",
			APIKey:      &ir.IdentityTableNaming{Table: "auth_api_keys", Columns: map[string]string{"user": "account_id", "tokenHash": "key_hash"}},
			OAuthClient: &ir.IdentityTableNaming{Table: "auth_oauth_clients", Columns: map[string]string{"clientId": "client_key"}},
			OAuthGrant:  &ir.IdentityTableNaming{Table: "auth_oauth_grants", Columns: map[string]string{"client": "client_ref"}},
			OAuthCode:   &ir.IdentityTableNaming{Table: "auth_oauth_codes", Columns: map[string]string{"codeHash": "code_digest"}},
			OAuthToken:  &ir.IdentityTableNaming{Table: "auth_oauth_tokens", Columns: map[string]string{"grant": "grant_ref"}},
		},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			{Name: "email", TypeRef: ir.TypeRef{Name: "Contact.Email"}, Required: true, Unique: true},
		},
	}
	schema.Types["Role"] = &ir.TypeDef{
		Name: "Role",
		Role: ir.RoleDBTable,
		UserRole: &ir.UserRoleTrait{
			Review:   &ir.RoleReviewConfig{Permission: "identity.roles.review"},
			Proposal: &ir.IdentityTableNaming{Table: "auth_role_proposals", Columns: map[string]string{"proposedBy": "proposer_id"}},
		},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Unique: true},
			{Name: "permissions", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true},
		},
	}
	identity.Expand(schema, identity.Options{})

	d := describe(t, schema)
	if d.APIKey == nil || d.APIKey.Table != "auth_api_keys" || d.APIKey.Columns.User != "account_id" || d.APIKey.Columns.TokenHash != "key_hash" {
		t.Fatalf("APIKey descriptor = %+v", d.APIKey)
	}
	if d.OAuth == nil {
		t.Fatal("OAuth descriptor is nil")
	}
	if c := d.OAuth.Client; c.Table != "auth_oauth_clients" || c.Columns.ClientID != "client_key" {
		t.Errorf("OAuth client descriptor = %+v", c)
	}
	if g := d.OAuth.Grant; g.Table != "auth_oauth_grants" || g.Columns.Client != "client_ref" || g.Columns.User != "user_id" {
		t.Errorf("OAuth grant descriptor = %+v", g)
	}
	if c := d.OAuth.Code; c.Table != "auth_oauth_codes" || c.Columns.CodeHash != "code_digest" {
		t.Errorf("OAuth code descriptor = %+v", c)
	}
	if tok := d.OAuth.Token; tok.Table != "auth_oauth_tokens" || tok.Columns.Grant != "grant_ref" {
		t.Errorf("OAuth token descriptor = %+v", tok)
	}
	if p := d.RoleProposal; p == nil || p.Table != "auth_role_proposals" || p.Columns.ProposedBy != "proposer_id" || p.Columns.DecidedBy != "decided_by_id" {
		t.Fatalf("RoleProposal descriptor = %+v", d.RoleProposal)
	}

	ddl, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: "custom-auth-db"})
	if err != nil {
		t.Fatalf("sqlgen: %v", err)
	}
	dir := t.TempDir()
	if err := sqlgen.WriteDDL(ddl, dir); err != nil {
		t.Fatalf("WriteDDL: %v", err)
	}
	createBytes, err := os.ReadFile(filepath.Join(dir, "create.sql"))
	if err != nil {
		t.Fatalf("read create.sql: %v", err)
	}
	createSQL := string(createBytes)
	for _, want := range []string{
		"auth_api_keys", "key_hash", "auth_oauth_clients", "client_key",
		"auth_oauth_grants", "client_ref", "auth_oauth_codes", "code_digest",
		"auth_oauth_tokens", "grant_ref", "auth_role_proposals", "proposer_id",
	} {
		if !strings.Contains(createSQL, want) {
			t.Errorf("DDL missing %s:\n%s", want, createSQL)
			break
		}
	}
}

// loginField is the field the schema's User trait names as its login.
func loginField(t *testing.T, schema *ir.Schema) *ir.FieldDef {
	t.Helper()
	user := schema.UserTable()
	for _, fd := range user.Fields {
		if fd.Name == user.User.Login {
			return fd
		}
	}
	t.Fatalf("%s has no login field %s", user.Name, user.User.Login)
	return nil
}

// TestLoginRulesAndTheLoginColumnsCheck: a Validate on the login field is
// the descriptor's user.loginRules, which the stores hold a login to, and
// the login column's CHECK, as any validated column's (#1035): one rule in
// both places. A login without one has neither member nor pattern.
func TestLoginRulesAndTheLoginColumnsCheck(t *testing.T) {
	const pattern = `^[^@]+@example\.com$`
	schema := identitytest.Schema(t, identitytest.Options{Roles: true, Name: "displayName"})
	if d := describe(t, schema); d.User.LoginRules != nil || strings.Contains(encode(t, d), "loginRules") {
		t.Fatalf("a login with no Validate has loginRules %+v", d.User.LoginRules)
	}

	login := loginField(t, schema)
	minLength, maxLength := 12, 64
	login.ValidatePattern, login.ValidateMinLength, login.ValidateMaxLength = pattern, &minLength, &maxLength
	rules := describe(t, schema).User.LoginRules
	if rules == nil || rules.Pattern != pattern || rules.MinLength == nil || *rules.MinLength != 12 || rules.MaxLength == nil || *rules.MaxLength != 64 {
		t.Fatalf("loginRules = %+v, want the field's pattern and lengths", rules)
	}
	if js := rules.PatternJavaScript; js == nil || js.Source != pattern || js.Flags != "u" {
		t.Fatalf("patternJavaScript = %+v, want the pattern as a RegExp with the u flag", js)
	}
	if text := encode(t, describe(t, schema)); !strings.Contains(text, `"nameScalar": "string",
    "loginRules": {
      "minLength": 12,
      "maxLength": 64,
      "pattern": "^[^@]+@example\\.com$",
      "patternJavaScript": {
        "source": "^[^@]+@example\\.com$",
        "flags": "u"
      }
    }
  },`) {
		t.Fatalf("the descriptor's user:\n%s", text)
	}

	ddl, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: identitytest.Service})
	if err != nil {
		t.Fatal(err)
	}
	column := describe(t, schema).User.Columns.Login
	var found bool
	for _, table := range ddl.Tables {
		if table.Name != describe(t, schema).User.Table {
			continue
		}
		for _, check := range table.Checks {
			if check.Column != column {
				continue
			}
			found = true
			spec := check.Spec
			if spec.Pattern != pattern || spec.MinLength == nil || *spec.MinLength != 12 || spec.MaxLength == nil || *spec.MaxLength != 64 {
				t.Errorf("the login column's CHECK is %s, want the field's pattern and lengths", check.Expression)
			}
			if !strings.Contains(check.Expression, column+` ~ '`+pattern+`'`) {
				t.Errorf("the login column's CHECK %s does not hold the pattern", check.Expression)
			}
		}
	}
	if !found {
		t.Fatalf("the login column %s has no CHECK", column)
	}
}

// TestLoginRulesPatterns: the JavaScript form is the build's translation of
// the pattern, flags and all, and a backtick in a pattern is written as its
// escape, so the descriptor sits in the Go types' raw string.
func TestLoginRulesPatterns(t *testing.T) {
	schema := identitytest.Schema(t, identitytest.Options{})
	login := loginField(t, schema)

	login.ValidatePattern = `(?i)^a.b@example\.com$`
	rules := describe(t, schema).User.LoginRules
	if js := rules.PatternJavaScript; js == nil || js.Source != `^a[^\n]b@example\.com$` || js.Flags != "iu" {
		t.Fatalf("patternJavaScript = %+v, want RE2's reading written for a RegExp", js)
	}

	login.ValidatePattern = "^[a-z`]+$"
	d := describe(t, schema)
	text := encode(t, d)
	if strings.Contains(text, "`") || !strings.Contains(text, `"pattern": "^[a-z\u0060]+$"`) {
		t.Fatalf("the descriptor holds a backtick, or not its escape:\n%s", text)
	}
	var read struct {
		User struct {
			LoginRules identitydesc.LoginRules `json:"loginRules"`
		} `json:"user"`
	}
	if err := json.Unmarshal([]byte(text), &read); err != nil || read.User.LoginRules.Pattern != login.ValidatePattern {
		t.Fatalf("the descriptor reads back as %q, %v; want the pattern", read.User.LoginRules.Pattern, err)
	}
}

// TestLoginRulesVectorsHoldTheBuildsJavaScript: each loginRules case of
// the identity parity vectors, which the Go runtime writes with the
// JavaScript form of each pattern written out, holds the form the build
// writes for that pattern, so the three stores are compared on what a
// build gives them.
func TestLoginRulesVectorsHoldTheBuildsJavaScript(t *testing.T) {
	data, err := os.ReadFile(filepath.FromSlash("../../../runtime/http/testdata/identity_parity.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		LoginRules []struct {
			Name  string                   `json:"name"`
			Rules *identitydesc.LoginRules `json:"rules"`
		} `json:"loginRules"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, c := range file.LoginRules {
		if c.Rules == nil || c.Rules.Pattern == "" || c.Rules.PatternJavaScript == nil {
			continue
		}
		checked++
		source, flags := patterndialect.JavaScript(c.Rules.Pattern)
		if js := c.Rules.PatternJavaScript; js.Source != source || js.Flags != flags {
			t.Errorf("%s: patternJavaScript is %q with flags %q; the build writes %q with %q for %s", c.Name, js.Source, js.Flags, source, flags, c.Rules.Pattern)
		}
	}
	if checked == 0 {
		t.Fatal("the vectors hold no loginRules case with a pattern")
	}
}

// TestDescribeExternalIdentity: the descriptor and the DDL name the
// UserExternalIdentity table (#1323) where the expansion adds it, by the
// User trait's externalIdentity where it renames it, and a table a project
// wrote of the same name is not one.
func TestDescribeExternalIdentity(t *testing.T) {
	schema := func() *ir.Schema {
		schema := ir.NewSchema("auth-db", ir.SchemaKindDB)
		schema.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID"}}
		schema.Scalars["Contact.Email"] = &ir.ScalarDef{Name: "Contact.Email", LanguagePrimitive: ir.LanguageString, CaseInsensitive: true, TypeMappings: map[string]string{"sql": "CITEXT"}}
		schema.Types["Account"] = &ir.TypeDef{
			Name: "Account", Role: ir.RoleDBTable, User: &ir.UserTrait{Login: "email"},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "email", TypeRef: ir.TypeRef{Name: "Contact.Email"}, Required: true, Unique: true},
			},
		}
		return schema
	}

	plain := schema()
	identity.Expand(plain, identity.Options{})
	if d := describe(t, plain); d.ExternalIdentity != nil {
		t.Errorf("externalIdentity = %+v without the table", d.ExternalIdentity)
	}

	added := schema()
	identity.Expand(added, identity.Options{ExternalUsers: true})
	d := describe(t, added)
	if d.ExternalIdentity == nil {
		t.Fatal("the descriptor names no externalIdentity")
	}
	for _, want := range []string{`"table": "user_external_identity"`, `"issuer": "issuer"`, `"lastSeenAt": "last_seen_at"`} {
		if text := encode(t, d); !strings.Contains(text, want) {
			t.Errorf("the descriptor misses %s:\n%s", want, text)
		}
	}

	named := schema()
	named.Types["Account"].User.ExternalIdentity = &ir.IdentityTableNaming{
		Table:   "auth_identities",
		Columns: map[string]string{"user": "account_id", "subject": "sub"},
	}
	identity.Expand(named, identity.Options{ExternalUsers: true})
	d = describe(t, named)
	if x := d.ExternalIdentity; x == nil || x.Table != "auth_identities" || x.Columns.User != "account_id" || x.Columns.Subject != "sub" || x.Columns.Issuer != "issuer" {
		t.Errorf("externalIdentity = %+v, want the trait's names", x)
	}
	ddl, err := sqlgen.Generate(named, sqlgen.Options{SchemaName: "auth-db"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := sqlgen.WriteDDL(ddl, dir); err != nil {
		t.Fatal(err)
	}
	create, err := os.ReadFile(filepath.Join(dir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"auth_identities", "account_id", "(issuer, sub)", "ON DELETE CASCADE"} {
		if !strings.Contains(string(create), want) {
			t.Errorf("create.sql misses %q:\n%s", want, create)
		}
	}
}

// TestDescribeDirectory: the descriptor names the times and the tables the
// directory sync writes (#1323) where the loader adds them, and none of them
// where the project's sign-ins create its users.
func TestDescribeDirectory(t *testing.T) {
	schema := func() *ir.Schema {
		schema := ir.NewSchema("auth-db", ir.SchemaKindDB)
		schema.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID"}}
		schema.Scalars["Contact.Email"] = &ir.ScalarDef{Name: "Contact.Email", LanguagePrimitive: ir.LanguageString, CaseInsensitive: true, TypeMappings: map[string]string{"sql": "CITEXT"}}
		key := func() *ir.FieldDef {
			return &ir.FieldDef{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true}
		}
		schema.Types["Account"] = &ir.TypeDef{
			Name: "Account", Role: ir.RoleDBTable, User: &ir.UserTrait{Login: "email"},
			Fields: []*ir.FieldDef{key(), {Name: "email", TypeRef: ir.TypeRef{Name: "Contact.Email"}, Required: true, Unique: true}},
		}
		schema.Types["Team"] = &ir.TypeDef{Name: "Team", Role: ir.RoleDBTable, Team: &ir.TeamDef{}, Fields: []*ir.FieldDef{key(), {Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true}}}
		schema.Types["TeamMember"] = &ir.TypeDef{Name: "TeamMember", Role: ir.RoleDBTable, TeamMembers: &ir.TeamMembersDef{}}
		access.Expand(schema)
		return schema
	}

	login := schema()
	identity.Expand(login, identity.Options{ExternalUsers: true})
	if d := describe(t, login); d.Directory != nil || d.ExternalIdentity == nil || d.ExternalIdentity.Columns.RemovedAt != "" {
		t.Errorf("a project with no directory sync has directory = %+v, externalIdentity = %+v", d.Directory, d.ExternalIdentity)
	}

	synced := schema()
	identity.Expand(synced, identity.Options{ExternalUsers: true, DirectoryUsers: true})
	d := describe(t, synced)
	if x := d.ExternalIdentity; x == nil || x.Columns.DeactivatedAt != "deactivated_at" || x.Columns.RemovedAt != "removed_at" {
		t.Errorf("externalIdentity = %+v", x)
	}
	want := identitydesc.Directory{
		Team:       identitydesc.DirectoryTeam{Table: "team", NameScalar: "string", Columns: identitydesc.DirectoryTeamColumns{Key: "id", Name: "name", ExternalID: "directory_external_id", SyncedAt: "directory_synced_at"}},
		TeamMember: identitydesc.DirectoryTeamMember{Table: "team_member", Columns: identitydesc.DirectoryTeamMemberColumns{ID: "id", Team: "team", Member: "member", CreatedAt: "created_at", SyncedAt: "directory_synced_at"}},
		Sync:       identitydesc.DirectorySync{Table: "directory_sync", Columns: identitydesc.DirectorySyncColumns{ID: "id", StartedAt: "started_at"}},
	}
	if d.Directory == nil || *d.Directory != want {
		t.Errorf("directory = %+v, want %+v", d.Directory, want)
	}
}
