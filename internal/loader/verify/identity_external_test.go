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
