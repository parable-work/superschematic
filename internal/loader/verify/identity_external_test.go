package verify

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// externalUsersProvider is an auth provider that signs users in as rows of
// the User table, as the oidc one does with users = "login" (#1323).
type externalUsersProvider struct{ sessionauth.Provider }

func (externalUsersProvider) Name() string        { return "issuer" }
func (externalUsersProvider) ExternalUsers() bool { return true }

// externalInput is the Input of a project that selects it.
func externalInput(t *testing.T) Input {
	t.Helper()
	names := naming.Default()
	names.AuthProvider = "issuer"
	reg := registry.New(names)
	if err := reg.RegisterAuthProvider(externalUsersProvider{}); err != nil {
		t.Fatal(err)
	}
	return Input{Registry: reg, Naming: names}
}

// TestExternalUsers: a project whose auth provider signs users in (#1323)
// holds its User table to what a first sign-in can fill, so a table it
// could not write fails the build, and a project whose provider does not
// has no UserExternalIdentity to name.
func TestExternalUsers(t *testing.T) {
	account := func(s *ir.Schema) *ir.TypeDef { return s.Types["Account"] }
	addField := func(s *ir.Schema, fd *ir.FieldDef) { account(s).Fields = append(account(s).Fields, fd) }
	one := "1"
	cases := []struct {
		name   string
		mutate func(s *ir.Schema)
		off    bool
		want   string
	}{
		{name: "the valid model", mutate: func(*ir.Schema) {}},
		{
			name: "a required field with a default",
			mutate: func(s *ir.Schema) {
				addField(s, &ir.FieldDef{Name: "seats", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true, Default: &one})
			},
		},
		{
			name: "a required field a sign-in cannot fill",
			mutate: func(s *ir.Schema) {
				addField(s, &ir.FieldDef{Name: "seats", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true})
			},
			want: "First sign-ins through the auth provider issuer",
		},
		{
			name: "the same field without the provider",
			mutate: func(s *ir.Schema) {
				addField(s, &ir.FieldDef{Name: "seats", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true})
			},
			off: true,
		},
		{
			name: "a login that is no email address",
			mutate: func(s *ir.Schema) {
				account(s).User.Login = "handle"
				addField(s, &ir.FieldDef{Name: "handle", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Unique: true})
			},
			want: "Account.handle: the auth provider issuer signs users in with their token's email claim as their login, so the User trait's login must be a Contact.Email, and it is string",
		},
		{
			name: "names for the table",
			mutate: func(s *ir.Schema) {
				account(s).User.ExternalIdentity = &ir.IdentityTableNaming{Table: "auth_identities", Columns: map[string]string{"subject": "sub"}}
			},
		},
		{
			name: "a name for a column the table does not have",
			mutate: func(s *ir.Schema) {
				account(s).User.ExternalIdentity = &ir.IdentityTableNaming{Columns: map[string]string{"email": "email"}}
			},
			want: "externalIdentity",
		},
		{
			name: "names for the table without the provider",
			mutate: func(s *ir.Schema) {
				account(s).User.ExternalIdentity = &ir.IdentityTableNaming{Table: "auth_identities"}
			},
			off:  true,
			want: "Account: the User trait's externalIdentity names the table of UserExternalIdentity, which only an auth provider that signs users in adds",
		},
		{
			name: "an authored table of the name",
			mutate: func(s *ir.Schema) {
				s.Types[ir.IdentityExternalIdentityTable] = &ir.TypeDef{Name: ir.IdentityExternalIdentityTable, Role: ir.RoleDBTable}
			},
			want: ir.IdentityExternalIdentityTable,
		},
		{
			name: "an authored table of the name without the provider",
			mutate: func(s *ir.Schema) {
				s.Types[ir.IdentityExternalIdentityTable] = &ir.TypeDef{Name: ir.IdentityExternalIdentityTable, Role: ir.RoleDBTable}
			},
			off: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			schema := userModel()
			tc.mutate(schema)
			in := externalInput(t)
			if tc.off {
				in = Input{}
			}
			expectVerified(t, Run(schema, in), tc.want)
		})
	}
}

// TestExternalUsersRoutes: under such a provider a session set has no
// password login and makes no API key, and the administration set stands.
func TestExternalUsersRoutes(t *testing.T) {
	cases := []struct {
		name     string
		sessions ir.UserSessionsConfig
		want     string
	}{
		{name: "sessions without the login", sessions: ir.UserSessionsConfig{NoLogin: true}},
		{
			name:     "sessions with the login",
			sessions: ir.UserSessionsConfig{Register: true},
			want:     "Account: @userSessions has a password login, and the auth provider issuer signs the API's users in; set login: false",
		},
		{
			name:     "sessions without passwords",
			sessions: ir.UserSessionsConfig{NoPasswords: true},
			want:     "Account: @userSessions({ passwords: false }) serves the API's own sessions, and the auth provider issuer signs the API's users in; set login: false in place of passwords: false",
		},
		{
			name:     "API keys",
			sessions: ir.UserSessionsConfig{APIKeys: true},
			want:     "Account: @userSessions makes API keys, and the auth provider issuer authenticates every caller",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			api := routesAPI()
			api.OperationSets[0].UserSessions = &tc.sessions
			in := externalInput(t)
			in.AuthDB = userModel()
			expectVerified(t, Run(api, in), tc.want)
		})
	}
}

// expectVerified fails unless r holds an error containing want, or none
// when want is empty.
func expectVerified(t *testing.T, r *Result, want string) {
	t.Helper()
	errs := errorStrings(r)
	if want == "" && len(errs) > 0 {
		t.Fatalf("want a clean verification, got %v", errs)
	}
	if want != "" && !strings.Contains(strings.Join(errs, "\n"), want) {
		t.Fatalf("want an error containing %q, got %v", want, errs)
	}
}

// directoryUsersProvider is externalUsersProvider with the issuer's
// directory creating the users, as the oidc one is with users = "directory".
type directoryUsersProvider struct{ externalUsersProvider }

func (directoryUsersProvider) DirectoryUsers() bool { return true }

// directoryInput is the Input of a project that selects it.
func directoryInput(t *testing.T) Input {
	t.Helper()
	names := naming.Default()
	names.AuthProvider = "issuer"
	reg := registry.New(names)
	if err := reg.RegisterAuthProvider(directoryUsersProvider{}); err != nil {
		t.Fatal(err)
	}
	return Input{Registry: reg, Naming: names}
}

// TestDirectoryUsers: a schema whose users and teams an issuer's directory
// keeps (#1323) is held to what the sync can write, and one whose sign-ins
// create its users is not.
func TestDirectoryUsers(t *testing.T) {
	account := func(s *ir.Schema) *ir.TypeDef { return s.Types["Account"] }
	team := func(s *ir.Schema) *ir.TypeDef { return s.Types["Team"] }
	cases := []struct {
		name   string
		mutate func(s *ir.Schema)
		want   string
		// login is what a project whose sign-ins create its users is told.
		login string
	}{
		{name: "the valid model", mutate: func(*ir.Schema) {}},
		{
			name: "no teams",
			mutate: func(s *ir.Schema) {
				delete(s.Types, "Team")
				delete(s.Types, "TeamMember")
			},
		},
		{
			name: "a key that is no UUID",
			mutate: func(s *ir.Schema) {
				account(s).Fields[0].TypeRef.Name = "Generic.Int64"
			},
			want: "Account: the directory sync of the auth provider issuer names a user by a UUID, so the table's key must be an Identity.UUID, and it is Generic.Int64",
		},
		{
			name: "a tenant",
			mutate: func(s *ir.Schema) {
				s.Types["Workspace"] = &ir.TypeDef{
					Name: "Workspace", Role: ir.RoleDBTable, Owner: "src/users.schema.ts", Tenant: &ir.TenantDef{},
					Fields: []*ir.FieldDef{{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true, AutoGenerated: true}},
				}
			},
			want: "it does not support a schema with tenancy (@tenant)",
		},
		{
			name:   "a team with no name",
			mutate: func(s *ir.Schema) { team(s).Fields[1].Name = "title" },
			want:   "Team: the directory sync of the auth provider issuer writes a group's display name to the @team table's name field, and the table has none",
		},
		{
			name:   "a name that is no text",
			mutate: func(s *ir.Schema) { team(s).Fields[1].TypeRef.Name = "Generic.Int64" },
			want:   "Team.name: the directory sync of the auth provider issuer writes a group's display name to the field, so it must be text",
		},
		{
			name: "a field a sync cannot fill",
			mutate: func(s *ir.Schema) {
				team(s).Fields = append(team(s).Fields, &ir.FieldDef{Name: "seats", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true})
			},
			want: "Team.seats: the directory sync of the auth provider issuer creates a team with its name alone",
		},
		{
			name: "a field of the mark's name",
			mutate: func(s *ir.Schema) {
				team(s).Fields = append(team(s).Fields, &ir.FieldDef{Name: "directorySyncedAt", TypeRef: ir.TypeRef{Name: "string"}})
			},
			want: "Team.directorySyncedAt: the directory sync of the auth provider issuer adds a field named directorySyncedAt to the table; rename this one",
		},
		{
			name: "an authored table of the sync's name",
			mutate: func(s *ir.Schema) {
				s.Types[ir.IdentityDirectorySyncTable] = &ir.TypeDef{Name: ir.IdentityDirectorySyncTable, Role: ir.RoleDBTable}
			},
			want: ir.IdentityDirectorySyncTable,
		},
		{
			name: "names for the sync's columns",
			mutate: func(s *ir.Schema) {
				account(s).User.ExternalIdentity = &ir.IdentityTableNaming{Columns: map[string]string{"removedAt": "left_at"}}
			},
			login: "Account: the User trait's externalIdentity.columns names removedAt",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, mode := range []struct {
				in   Input
				want string
			}{{directoryInput(t), tc.want}, {externalInput(t), tc.login}} {
				schema := userModel()
				schema.Types["Team"] = &ir.TypeDef{
					Name: "Team", Role: ir.RoleDBTable, Owner: "src/users.schema.ts", Team: &ir.TeamDef{},
					Fields: []*ir.FieldDef{
						{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true, AutoGenerated: true},
						{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Unique: true},
					},
				}
				schema.Types["TeamMember"] = &ir.TypeDef{Name: "TeamMember", Role: ir.RoleDBTable, Owner: "src/users.schema.ts", TeamMembers: &ir.TeamMembersDef{}}
				tc.mutate(schema)
				expectVerified(t, Run(schema, mode.in), mode.want)
			}
		})
	}
}
