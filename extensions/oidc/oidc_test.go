package oidc_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/oidc"
	"github.com/parable-work/superschematic/generator"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

func TestAuthSnippetsComplete(t *testing.T) {
	if _, err := registry.AuthSnippetFunc(oidc.Provider{Config: oidc.DefaultConfig()}); err != nil {
		t.Fatalf("AuthSnippetFunc(oidc.Provider): %v", err)
	}
}

func TestConfigStrictDecoding(t *testing.T) {
	validTOML := `
auth_provider = "oidc"

[extension.oidc]
issuer_url = "https://auth.premises.acme.internal/oauth/"
jwks_url = "https://auth.premises.acme.internal/oauth/jwks"
client_id = "app_prospects"
scopes = ["openid", "profile", "email", "catalog:read"]
leeway_seconds = 30
allowed_workspaces = ["acme"]
include_roles_in_permissions = true
role_permission_prefix = "role:"
session_cookie_name = "acme_session"
auth_route_prefix = "/oidc/"
`
	naming, err := registry.ParseNaming([]byte(validTOML), "superschematic.toml")
	if err != nil {
		t.Fatalf("ParseNaming: %v", err)
	}
	reg, err := generator.Assemble(naming, oidc.Extension{})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	provider, err := reg.SelectedAuthProvider()
	if err != nil || provider == nil || provider.Name() != oidc.Name {
		t.Fatalf("SelectedAuthProvider = (%v, %v), want %q", provider, err, oidc.Name)
	}
	pp, ok := provider.(oidc.Provider)
	if !ok {
		t.Fatalf("provider is %T, want oidc.Provider", provider)
	}
	if pp.Config.IssuerURL != "https://auth.premises.acme.internal/oauth" {
		t.Fatalf("expected trailing slash trimmed, got %q", pp.Config.IssuerURL)
	}
	if pp.Config.AuthRoutePrefix != "/oidc" {
		t.Fatalf("expected /oidc, got %q", pp.Config.AuthRoutePrefix)
	}
	if pp.Config.RolePermissionPrefix != "role:" {
		t.Fatalf("expected role:, got %q", pp.Config.RolePermissionPrefix)
	}
	if pp.Config.LeewaySeconds != 30 || pp.Config.SessionCookieName != "acme_session" {
		t.Fatalf("unexpected decoded config: %+v", pp.Config)
	}

	badCases := []struct {
		name string
		toml string
	}{
		{"unknown-key", "auth_provider = \"oidc\"\n[extension.oidc]\nbogus = true\n"},
		{"non-http-issuer", "auth_provider = \"oidc\"\n[extension.oidc]\nissuer_url = \"ftp://example.com\"\n"},
		{"empty-scopes", "auth_provider = \"oidc\"\n[extension.oidc]\nscopes = []\n"},
		{"duplicate-scope", "auth_provider = \"oidc\"\n[extension.oidc]\nscopes = [\"openid\", \"openid\"]\n"},
		{"negative-leeway", "auth_provider = \"oidc\"\n[extension.oidc]\nleeway_seconds = -5\n"},
		{"bad-route-prefix", "auth_provider = \"oidc\"\n[extension.oidc]\nauth_route_prefix = \"auth\"\n"},
		{"empty-cookie-name", "auth_provider = \"oidc\"\n[extension.oidc]\nsession_cookie_name = \"   \"\n"},
		{"algorithms-not-a-list", "auth_provider = \"oidc\"\n[extension.oidc]\nalgorithms = \"RS256\"\n"},
		{"empty-algorithms", "auth_provider = \"oidc\"\n[extension.oidc]\nalgorithms = []\n"},
		{"unknown-algorithm", "auth_provider = \"oidc\"\n[extension.oidc]\nalgorithms = [\"ES256\", \"HS256\"]\n"},
		{"algorithm-none", "auth_provider = \"oidc\"\n[extension.oidc]\nalgorithms = [\"none\"]\n"},
		{"duplicate-algorithm", "auth_provider = \"oidc\"\n[extension.oidc]\nalgorithms = [\"RS256\", \"RS256\"]\n"},
		{"discovery-not-a-boolean", "auth_provider = \"oidc\"\n[extension.oidc]\ndiscovery = \"yes\"\n"},
		{"discovery-over-http", "auth_provider = \"oidc\"\n[extension.oidc]\ndiscovery = true\nissuer_url = \"http://localhost.example.com\"\n"},
		{"unknown-users", "auth_provider = \"oidc\"\n[extension.oidc]\nusers = \"all\"\n"},
		{"users-not-a-string", "auth_provider = \"oidc\"\n[extension.oidc]\nusers = true\n"},
		{"link-by-email-not-a-boolean", "auth_provider = \"oidc\"\n[extension.oidc]\nusers = \"login\"\nlink_by_email = \"yes\"\n"},
	}
	for _, tc := range badCases {
		naming, err := registry.ParseNaming([]byte(tc.toml), "superschematic.toml")
		if err != nil {
			t.Fatalf("%s: ParseNaming: %v", tc.name, err)
		}
		if _, err := generator.Assemble(naming, oidc.Extension{}); err == nil {
			t.Errorf("%s: expected Assemble error, got nil", tc.name)
		}
	}
}

func TestProviderQuotesConfig(t *testing.T) {
	// A trailing non-breaking space in role_permission_prefix must survive.
	const value = "role:\"\\\a\v\u202e\u00a0"
	cfg, err := oidc.DecodeConfig(map[string]any{
		"role_permission_prefix": value,
		"scopes":                 []string{value},
		"allowed_workspaces":     []string{value},
	})
	if err != nil {
		t.Fatal(err)
	}
	p := oidc.Provider{Config: cfg}
	out := &registry.APIOutput{Naming: registry.DefaultNaming()}
	out.Naming.HTTPRuntimeNpmPackage = "pkg'\n"
	ts, _, err := p.TypeScriptFiles(out)
	if err != nil {
		t.Fatal(err)
	}
	literal, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if src := string(ts[0].Content); strings.Count(src, string(literal)) != 3 || !strings.Contains(src, "from 'pkg\\'\\n/oidc';") {
		t.Errorf("TypeScript config or import escaped incorrectly:\n%s", src)
	}
	rs, _, err := p.RustFiles(out)
	if err != nil {
		t.Fatal(err)
	}
	const rust = `"role:\"\\\u{7}\u{b}\u{202e}` + "\u00a0\""
	if src := string(rs[0].Content); strings.Count(src, rust) != 3 {
		t.Errorf("Rust config escaped incorrectly:\n%s", src)
	}
}

func TestTypeScriptAndRustCodegenAndOpenAPIHook(t *testing.T) {
	toml := `
auth_provider = "oidc"

[extension.oidc]
issuer_url = "https://auth.example.com/oauth"
client_id = "app_sales"
scopes = ["openid", "profile", "email", "catalog:read"]
allowed_workspaces = ["acme"]
role_permission_prefix = "role:"
`
	naming, err := registry.ParseNaming([]byte(toml), "superschematic.toml")
	if err != nil {
		t.Fatalf("ParseNaming: %v", err)
	}
	reg, err := generator.Assemble(naming, oidc.Extension{})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	ap, err := reg.SelectedAuthProvider()
	if err != nil || ap == nil {
		t.Fatalf("SelectedAuthProvider = (%v, %v)", ap, err)
	}

	tsProvider, ok := ap.(registry.TypeScriptAuthProvider)
	if !ok {
		t.Fatalf("expected TypeScriptAuthProvider")
	}
	tsFiles, tsExports, err := tsProvider.TypeScriptFiles(&registry.APIOutput{Naming: naming})
	if err != nil {
		t.Fatalf("TypeScriptFiles failed: %v", err)
	}
	if len(tsFiles) != 1 || tsFiles[0].Path != "auth-provider.ts" {
		t.Fatalf("unexpected ts files: %+v", tsFiles)
	}
	if len(tsExports) != 1 || tsExports[0] != "./auth-provider" {
		t.Fatalf("unexpected ts exports: %+v", tsExports)
	}
	tsCode := string(tsFiles[0].Content)
	for _, needle := range []string{
		"@superschematic/http-runtime/oidc",
		"OIDC_CONFIG",
		"oidcConfigFromEnv",
		"createConfiguredOidcAuthenticator",
		"createConfiguredOidcAuthRoutes",
		"createOidcPerceptionsClient",
		"extractOidcAccessToken",
		"catalog:read",
		`"role:"`,
	} {
		if !strings.Contains(tsCode, needle) {
			t.Errorf("generated auth-provider.ts missing %q:\n%s", needle, tsCode)
		}
	}

	rsProvider, ok := ap.(registry.RustAuthProvider)
	if !ok {
		t.Fatalf("expected RustAuthProvider")
	}
	rsFiles, rsMods, err := rsProvider.RustFiles(&registry.APIOutput{Naming: naming})
	if err != nil {
		t.Fatalf("RustFiles failed: %v", err)
	}
	if len(rsFiles) != 1 || rsFiles[0].Path != "src/auth_provider.rs" {
		t.Fatalf("unexpected rust files: %+v", rsFiles)
	}
	if len(rsMods) != 1 || rsMods[0] != "auth_provider" {
		t.Fatalf("unexpected rust modules: %+v", rsMods)
	}
	rsCode := string(rsFiles[0].Content)
	for _, needle := range []string{
		"crate::runtime::oidc",
		"oidc_config",
		"oidc_config_from_env",
		"oidc_verifier",
		"oidc_authenticator",
		"oidc_bff",
		"configured_oidc_router",
		"oidc_perceptions_client",
		"catalog:read",
	} {
		if !strings.Contains(rsCode, needle) {
			t.Errorf("generated src/auth_provider.rs missing %q:\n%s", needle, rsCode)
		}
	}

	doc := map[string]any{}
	for _, hook := range reg.OpenAPIHooks() {
		if err := hook.Edit(nil, doc); err != nil {
			t.Fatalf("OpenAPI hook %s failed: %v", hook.Name, err)
		}
	}
	components, _ := doc["components"].(map[string]any)
	schemes, _ := components["securitySchemes"].(map[string]any)
	if _, ok := schemes["OidcBearer"]; !ok {
		t.Fatalf("expected OidcBearer security scheme, got %+v", schemes)
	}
	oidcScheme, ok := schemes["OpenIDConnect"].(map[string]any)
	if !ok {
		t.Fatalf("expected OpenIDConnect security scheme, got %+v", schemes)
	}
	if oidcScheme["openIdConnectUrl"] != "https://auth.example.com/oauth/.well-known/openid-configuration" {
		t.Fatalf("unexpected openIdConnectUrl: %v", oidcScheme["openIdConnectUrl"])
	}
}

// TestAlgorithmsAndDiscovery holds what the two keys put in the generated
// files and the OpenAPI document, and that their defaults put nothing there.
func TestAlgorithmsAndDiscovery(t *testing.T) {
	generate := func(t *testing.T, keys string) (ts, rs, description string) {
		t.Helper()
		naming, err := registry.ParseNaming([]byte("auth_provider = \"oidc\"\n[extension.oidc]\n"+keys), "superschematic.toml")
		if err != nil {
			t.Fatalf("ParseNaming: %v", err)
		}
		reg, err := generator.Assemble(naming, oidc.Extension{})
		if err != nil {
			t.Fatalf("Assemble: %v", err)
		}
		ap, err := reg.SelectedAuthProvider()
		if err != nil {
			t.Fatal(err)
		}
		tsFiles, _, err := ap.(registry.TypeScriptAuthProvider).TypeScriptFiles(&registry.APIOutput{Naming: naming})
		if err != nil {
			t.Fatal(err)
		}
		rsFiles, _, err := ap.(registry.RustAuthProvider).RustFiles(&registry.APIOutput{Naming: naming})
		if err != nil {
			t.Fatal(err)
		}
		doc := map[string]any{}
		for _, hook := range reg.OpenAPIHooks() {
			if err := hook.Edit(nil, doc); err != nil {
				t.Fatal(err)
			}
		}
		scheme := doc["components"].(map[string]any)["securitySchemes"].(map[string]any)["OidcBearer"].(map[string]any)
		return string(tsFiles[0].Content), string(rsFiles[0].Content), scheme["description"].(string)
	}

	const issuer = "issuer_url = \"https://login.example.com\"\n"
	plainTS, plainRust, plainDescription := generate(t, issuer)
	ts, rs, _ := generate(t, issuer+"algorithms = [\"ES256\"]\ndiscovery = false\n")
	if ts != plainTS || rs != plainRust {
		t.Error("the defaults written out change the generated files")
	}
	if strings.Contains(plainRust, "algorithms") || strings.Contains(plainRust, "discovery") {
		t.Errorf("the defaults are in auth_provider.rs:\n%s", plainRust)
	}
	if strings.Contains(plainTS, "OIDC_CONFIG.algorithms") || strings.Contains(plainTS, "OIDC_CONFIG.discovery") {
		t.Errorf("the defaults are in OIDC_CONFIG:\n%s", plainTS)
	}
	if want := "ES256 access token (typ: at+jwt) issued by https://login.example.com and verified locally via https://login.example.com/jwks."; plainDescription != want {
		t.Errorf("description = %q, want %q", plainDescription, want)
	}
	for _, needle := range []string{"env.OIDC_ALGORITHMS", "env.OIDC_DISCOVERY"} {
		if !strings.Contains(plainTS, needle) {
			t.Errorf("auth-provider.ts does not read %s", needle)
		}
	}

	ts, rs, description := generate(t, issuer+"algorithms = [\"RS256\", \"ES256\"]\ndiscovery = true\n")
	for _, needle := range []string{
		`algorithms: ["RS256","ES256"] as readonly string[],`,
		"discovery: true,",
		"algorithms: envAlgorithms && envAlgorithms.length > 0 ? envAlgorithms : OIDC_CONFIG.algorithms,",
		"discovery: envDiscovery ? envDiscovery === 'true' : OIDC_CONFIG.discovery,",
	} {
		if !strings.Contains(ts, needle) {
			t.Errorf("auth-provider.ts missing %q:\n%s", needle, ts)
		}
	}
	for _, needle := range []string{`algorithms: vec!["RS256".to_string(), "ES256".to_string()],`, "discovery: true,"} {
		if !strings.Contains(rs, needle) {
			t.Errorf("auth_provider.rs missing %q:\n%s", needle, rs)
		}
	}
	if want := "RS256 or ES256 access token (typ: at+jwt) issued by https://login.example.com and verified locally via the JWKS its discovery document names."; description != want {
		t.Errorf("description = %q, want %q", description, want)
	}
	if _, _, description = generate(t, issuer+"discovery = true\njwks_url = \"https://keys.example.net/jwks\"\n"); !strings.HasSuffix(description, "via https://keys.example.net/jwks.") {
		t.Errorf("description = %q, want the configured JWKS", description)
	}
	// A loopback issuer may be http.
	generate(t, "issuer_url = \"http://localhost:8080/realms/dev\"\ndiscovery = true\n")
}

func TestEndToEndGenerateTypeScriptAndRust(t *testing.T) {
	toml := `
auth_provider = "oidc"

[extension.oidc]
issuer_url = "https://auth.example.com/oauth"
client_id = "app_prospect_tracker"
scopes = ["openid", "profile", "email", "catalog:read"]
allowed_workspaces = ["acme"]
`
	naming, err := registry.ParseNaming([]byte(toml), "superschematic.toml")
	if err != nil {
		t.Fatalf("ParseNaming: %v", err)
	}
	reg, err := generator.Assemble(naming, oidc.Extension{})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	tmp := t.TempDir()
	dbSchema := &ir.Schema{Name: "app-db", Kind: ir.SchemaKindDB}
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	paths := naming.LocalPaths(tmp)
	paths.HTTPRuntimeRust = filepath.Join(repoRoot, "runtime", "http", "rust")
	paths.SchemaRuntimeRust = filepath.Join(repoRoot, "runtime", "schema", "rust")

	for _, lang := range []string{"TYPESCRIPT", "RUST"} {
		t.Run(lang, func(t *testing.T) {
			apiDir := filepath.Join(tmp, "prospects-api-"+strings.ToLower(lang))
			if err := os.MkdirAll(filepath.Join(apiDir, "src"), 0o755); err != nil {
				t.Fatal(err)
			}
			typeKey := strings.ToLower(lang)
			cfgJSON := `{
  "name": "prospects-api",
  "kind": "API",
  "public": true,
  "authDb": "app-db",
  "dependencies": [{ "name": "app-db", "kind": "DB" }],
  "outputs": {
    "types": { "` + typeKey + `": { "enabled": true } },
    "api": { "enabled": true, "language": "` + lang + `" }
  }
}`
			if err := os.WriteFile(filepath.Join(apiDir, "schema.config.json"), []byte(cfgJSON), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(apiDir, "src", "prospects.schema.json"), []byte(`{
  "name": "prospects-api",
  "kind": "API",
  "types": {
    "ProspectView": {
      "name": "ProspectView",
      "role": "APIView",
      "fields": [
        { "name": "name", "typeRef": { "name": "string" }, "required": true }
      ]
    }
  },
  "operationSets": [
    {
      "name": "Prospects",
      "operations": [
        {
          "name": "list",
          "httpMethod": "GET",
          "restPath": "prospects",
          "auth": true,
          "permissions": ["Sales"],
          "typeRef": { "name": "ProspectView" },
          "required": true
        }
      ]
    }
  ]
}`), 0o644); err != nil {
				t.Fatal(err)
			}

			apiSchema, apiCfg, err := loader.LoadServiceWithConfig(apiDir, loader.WithRegistry(reg), loader.WithNaming(naming))
			if err != nil {
				t.Fatalf("load api (%s): %v", lang, err)
			}
			outRoot := filepath.Join(tmp, "dist-"+strings.ToLower(lang))
			if _, err := generator.Run(apiSchema, apiCfg, registry.Options{
				ServicePath: apiDir,
				OutputRoot:  outRoot,
				Paths:       paths,
				Naming:      naming,
				Registry:    reg,
				LoadDependency: func(name string) (*ir.Schema, error) {
					if name == "app-db" {
						return dbSchema, nil
					}
					return nil, os.ErrNotExist
				},
			}); err != nil {
				t.Fatalf("generator.Run(%s): %v", lang, err)
			}

			genDir := filepath.Join(outRoot, "api", "prospects-api")
			openapiBytes, err := os.ReadFile(filepath.Join(genDir, "openapi.json"))
			if err != nil {
				t.Fatalf("read openapi.json: %v", err)
			}
			var doc map[string]any
			if err := json.Unmarshal(openapiBytes, &doc); err != nil {
				t.Fatalf("parse openapi.json: %v", err)
			}
			schemes := doc["components"].(map[string]any)["securitySchemes"].(map[string]any)
			if _, ok := schemes["OidcBearer"]; !ok {
				t.Fatalf("openapi.json missing OidcBearer: %v", schemes)
			}
			if _, ok := schemes["OpenIDConnect"]; !ok {
				t.Fatalf("openapi.json missing OpenIDConnect: %v", schemes)
			}

			if lang == "TYPESCRIPT" {
				apBytes, err := os.ReadFile(filepath.Join(genDir, "auth-provider.ts"))
				if err != nil {
					t.Fatalf("read auth-provider.ts: %v", err)
				}
				if !strings.Contains(string(apBytes), "createConfiguredOidcAuthenticator") {
					t.Fatalf("auth-provider.ts missing createConfiguredOidcAuthenticator")
				}
				idxBytes, err := os.ReadFile(filepath.Join(genDir, "index.ts"))
				if err != nil {
					t.Fatalf("read index.ts: %v", err)
				}
				if !strings.Contains(string(idxBytes), "./auth-provider") {
					t.Fatalf("index.ts missing ./auth-provider re-export")
				}
			} else {
				apBytes, err := os.ReadFile(filepath.Join(genDir, "src", "auth_provider.rs"))
				if err != nil {
					t.Fatalf("read src/auth_provider.rs: %v", err)
				}
				if !strings.Contains(string(apBytes), "pub fn configured_oidc_router") {
					t.Fatalf("src/auth_provider.rs missing configured_oidc_router")
				}
				libBytes, err := os.ReadFile(filepath.Join(genDir, "src", "lib.rs"))
				if err != nil {
					t.Fatalf("read src/lib.rs: %v", err)
				}
				if !strings.Contains(string(libBytes), "pub mod auth_provider;") {
					t.Fatalf("src/lib.rs missing pub mod auth_provider;")
				}
			}
		})
	}
}
