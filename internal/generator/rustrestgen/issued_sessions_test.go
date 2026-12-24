package rustrestgen

import (
	"path/filepath"
	"strings"
	"testing"

	loaderidentity "github.com/parable-work/superschematic/internal/loader/identity"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// issuedSessionsAPI is the API with @userSessions({ passwords: false }).
const issuedSessionsAPI = "fixture-issued-sessions-api"

// TestWriteRustAPIGoldenIssuedSessions pins the crate of an API that takes
// no passwords: identity::service builds the service without them, and no
// route takes one. Regenerate with
// go test ./internal/generator/rustrestgen -run TestWriteRustAPIGoldenIssuedSessions -update
func TestWriteRustAPIGoldenIssuedSessions(t *testing.T) {
	generated := writeGoldenAPI(t, issuedSessionsAPI, generateRustAPI(t, issuedSessionsAPI, false, "", nil))
	if !strings.Contains(generated["src/identity.rs"], ".without_passwords()") {
		t.Error("src/identity.rs builds a service that takes passwords")
	}
	for _, file := range []string{"src/router.rs", "src/operations.rs", "openapi.json"} {
		for _, absent := range []string{"/auth/login", "/auth/password", "/auth/register", "users/{id}/password"} {
			if strings.Contains(generated[file], absent) {
				t.Errorf("%s has %s", file, absent)
			}
		}
		if !strings.Contains(generated[file], "/auth/logout") {
			t.Errorf("%s has no logout", file)
		}
	}
}

// TestIssuedSessionsAPICrateBuilds runs clippy and cargo test on the crate,
// alone and with an OAuth authorization server whose consent page sends a
// person to the project's sign-in path.
func TestIssuedSessionsAPICrateBuilds(t *testing.T) {
	const crateTest = `
#[test]
fn no_route_takes_a_password() {
    for operation in API_CRATE::operations::ALL {
        assert!(!["login", "register", "changePassword", "setUserPassword"].contains(&operation.name));
    }
}
`
	for name, build := range map[string]struct {
		oauth *ir.IdentityOAuthConfig
		opts  cargoOptions
	}{
		"alone":      {},
		"with OAuth": {oauth: &ir.IdentityOAuthConfig{SignInPath: "/auth/start"}, opts: cargoOptions{mcp: true}},
	} {
		t.Run(name, func(t *testing.T) {
			schema, err := loader.LoadService(filepath.Join(fixturesDir, issuedSessionsAPI))
			if err != nil {
				t.Fatalf("load %s: %v", issuedSessionsAPI, err)
			}
			for _, set := range schema.OperationSets {
				if set.UserSessions != nil {
					set.UserSessions.OAuth = build.oauth
				}
			}
			loaderidentity.ExpandRoutes(schema, authDBOf(t, schema), ir.DefaultIdentityPermissionPrefix)
			cargoTestAPICrateWith(t, issuedSessionsAPI, schema, "issued_sessions", identityCrateTest+crateTest, build.opts)
		})
	}
}
