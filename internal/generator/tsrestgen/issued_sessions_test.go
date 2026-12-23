package tsrestgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestIssuedSessionsAPI pins the package of an API with
// @userSessions({ passwords: false }), and type-checks it, with an OAuth
// authorization server too: identityService builds the service without
// passwords, which its options cannot turn on, and no operation takes one.
// Regenerate with
// go test ./internal/generator/tsrestgen -run TestIssuedSessionsAPI -update
func TestIssuedSessionsAPI(t *testing.T) {
	const name = "fixture-issued-sessions-api"
	schema, err := loader.LoadService(filepath.Join(fixturesDir, name))
	if err != nil {
		t.Fatalf("load %s: %v", name, err)
	}
	authDB, err := loader.LoadService(filepath.Join(fixturesDir, userModelDB))
	if err != nil {
		t.Fatalf("load %s: %v", userModelDB, err)
	}
	endpoints, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: name, Clock: fixedClock})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	fixture := apiFixture{name: name, schema: schema, authDB: authDB, endpoints: endpoints}
	output := generateFixture(t, fixture)
	if output.Identity == nil || !output.Identity.NoPasswords {
		t.Fatalf("identity = %+v", output.Identity)
	}
	byName := endpointsByName(output)
	for _, op := range []string{ir.IdentityOpLogin, ir.IdentityOpRegister, ir.IdentityOpChangePassword, ir.IdentityOpSetUserPassword} {
		if _, ok := byName[op]; ok {
			t.Errorf("the package serves %s", op)
		}
	}
	checkGolden(t, output, name)
	materializeAPI(t, fixture).typeCheck(t)
	materializeAPI(t, userRoutesFixture(t, withoutPasswords)).typeCheck(t)

	outDir := t.TempDir()
	if err := WriteAPI(generateFixture(t, userRoutesFixture(t, withoutPasswords)), outDir); err != nil {
		t.Fatal(err)
	}
	router, err := os.ReadFile(filepath.Join(outDir, "router.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"    passwords: false,\n", "signInPath: '/auth/start'", "Omit<IdentityServiceOptions, 'routes' | 'passwords'>"} {
		if !strings.Contains(string(router), want) {
			t.Errorf("router.ts lacks %s", want)
		}
	}
}
