package apigen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/loader"
)

// issuedSessionsAPI is the API with @userSessions({ passwords: false }).
const issuedSessionsAPI = "fixture-issued-sessions-api"

// TestIssuedSessionsAPI pins the Go server and the OpenAPI document of an
// API that takes no passwords, and compiles the server: the identity
// service is built without passwords, no route or document member takes
// one, and the rest of the user model's routes stay. Regenerate with
// go test ./internal/generator/apigen -run TestIssuedSessionsAPI -update
func TestIssuedSessionsAPI(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, issuedSessionsAPI))
	if err != nil {
		t.Fatalf("load %s: %v", issuedSessionsAPI, err)
	}
	output, err := apigen.Generate(schema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  issuedSessionsAPI,
		ModulePath:  "example.com/schemas/api/" + issuedSessionsAPI,
		TypesModule: "example.com/schemas/types/go/" + issuedSessionsAPI,
		UpstreamIR:  loadUserModelDB(t),
		Clock:       goModuleClock,
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	outDir := t.TempDir()
	if err := apigen.WriteAPI(output, outDir); err != nil {
		t.Fatalf("apigen.WriteAPI: %v", err)
	}
	if err := os.WriteFile(filepath.Join(outDir, "openapi.json"), []byte(output.OpenAPISpecRaw), 0o644); err != nil {
		t.Fatal(err)
	}
	files := []string{"routes.go", "identity.go", "openapi.json"}
	checkGoldenFiles(t, outDir, filepath.Join("testdata", "golden", issuedSessionsAPI), files)
	for _, name := range files {
		data, err := os.ReadFile(filepath.Join(outDir, name))
		if err != nil {
			t.Fatal(err)
		}
		src := string(data)
		for _, absent := range []string{"/auth/login", "/auth/password", "/auth/register", "users/{id}/password", "Auth.Password", `"password"`, "changePassword", "setUserPassword"} {
			if strings.Contains(src, absent) {
				t.Errorf("%s has %s", name, absent)
			}
		}
		for _, present := range map[string][]string{
			"routes.go":    {"/auth/logout", "/auth/me", "/auth/sessions/{id}", "/auth/keys", "/auth/admin/users/{id}/disable"},
			"identity.go":  {"identity.WithoutPasswords(),"},
			"openapi.json": {"/auth/logout", "/auth/keys", "CreateUserInput"},
		}[name] {
			if !strings.Contains(src, present) {
				t.Errorf("%s lacks %s", name, present)
			}
		}
	}
	if !testing.Short() {
		runGoAPIModule(t, writeGoAPIModuleOver(t, schema, issuedSessionsAPI, loadUserModelDB(t), nil))
	}
}
