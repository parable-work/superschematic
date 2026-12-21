package apigen_test

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	ir "github.com/parable-work/superschematic/ir"
)

// externalUsersProvider signs the project's users in over the user model
// (#1323), as the oidc provider does with users = "login".
type externalUsersProvider struct{ sessionauth.Provider }

func (externalUsersProvider) Name() string        { return "issuer" }
func (externalUsersProvider) ExternalUsers() bool { return true }

// TestExternalUsersProvider: an API under a provider that signs users in
// keeps the user model, whose routes take no password; a public API needs a
// User table to find them in; and the Go server, whose runtime reads no
// external token, refuses the API.
func TestExternalUsersProvider(t *testing.T) {
	noLogin := func(s *ir.Schema, _ *apigen.Options) {
		for _, set := range s.OperationSets {
			if set.UserSessions != nil {
				set.UserSessions = &ir.UserSessionsConfig{NoLogin: true}
			}
		}
	}
	cases := []struct {
		name  string
		setup func(s *ir.Schema, opts *apigen.Options)
		want  string
	}{
		{name: "sessions without the login", setup: noLogin},
		{
			name:  "sessions with the login",
			setup: func(*ir.Schema, *apigen.Options) {},
			want:  "has a password login, and the auth provider issuer signs users in; set login: false",
		},
		{
			name: "a public API without an authDb",
			setup: func(s *ir.Schema, opts *apigen.Options) {
				noLogin(s, opts)
				opts.IsPublic, opts.UpstreamIR = true, nil
			},
			want: "names no authDb",
		},
		{
			name: "a public API whose authDb has no User table",
			setup: func(s *ir.Schema, opts *apigen.Options) {
				noLogin(s, opts)
				opts.IsPublic, opts.UpstreamIR = true, ir.NewSchema("plain-db", ir.SchemaKindDB)
			},
			want: "plain-db has none: a table that implements User from @superschematic/db",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			schema := loadUserRoutesAPI(t)
			opts := apigen.Options{
				Provider:    externalUsersProvider{},
				SchemaName:  userRoutesAPI,
				ModulePath:  "example.com/schemas/api/" + userRoutesAPI,
				TypesModule: "example.com/schemas/types/go/" + userRoutesAPI,
				UpstreamIR:  loadUserModelDB(t),
				Clock:       goModuleClock,
			}
			tc.setup(schema, &opts)
			output, err := apigen.Generate(schema, opts)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("generate = %v, want an error containing %q", err, tc.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !output.Auth.Identity {
				t.Error("the API lost the user model")
			}
			if err := apigen.WriteAPI(output, t.TempDir()); err == nil || !strings.Contains(err.Error(), "Go") {
				t.Errorf("the Go server took the API: %v", err)
			}
		})
	}
}
