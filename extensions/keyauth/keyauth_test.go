package keyauth_test

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/keyauth"
	"github.com/parable-work/superschematic/generator"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

func TestAuthSnippetsComplete(t *testing.T) {
	if _, err := registry.AuthSnippetFunc(keyauth.Provider{Config: keyauth.DefaultConfig()}); err != nil {
		t.Fatalf("AuthSnippetFunc(keyauth.Provider): %v", err)
	}
}

func TestConfigStrictDecoding(t *testing.T) {
	validTOML := `
auth_provider = "keyauth"

[extension.keyauth]
algorithms = ["ed25519", "secp256k1-schnorr"]
max_clock_skew_seconds = 45
nonce_replay_store = "cache"
replay_fail_closed = true
require_owner_attestation_for_agents = true

[extension.keyauth.federated_issuer]
enabled = true
jwks_url = "https://idp.example.org/.well-known/jwks.json"
issuer = "https://idp.example.org"
audience = "https://api.example.org"
max_voucher_ttl_seconds = 1800
`
	naming, err := registry.ParseNaming([]byte(validTOML), "superschematic.toml")
	if err != nil {
		t.Fatalf("ParseNaming: %v", err)
	}
	reg, err := generator.Assemble(naming, keyauth.Extension{})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	provider, err := reg.SelectedAuthProvider()
	if err != nil || provider == nil || provider.Name() != keyauth.Name {
		t.Fatalf("SelectedAuthProvider = (%v, %v), want keyauth", provider, err)
	}
	kp, ok := provider.(keyauth.Provider)
	if !ok {
		t.Fatalf("provider is %T, want keyauth.Provider", provider)
	}
	if kp.Config.MaxClockSkewSeconds != 45 || kp.Config.NonceReplayStore != "cache" || !kp.Config.ReplayFailClosed || !kp.Config.RequireOwnerAttestationForAgents {
		t.Fatalf("unexpected decoded config: %+v", kp.Config)
	}
	if !kp.Config.FederatedIssuer.Enabled || kp.Config.FederatedIssuer.MaxVoucherTTLSeconds != 1800 {
		t.Fatalf("unexpected federated issuer config: %+v", kp.Config.FederatedIssuer)
	}

	// Reject unknown keys and invalid values.
	badCases := []struct {
		name string
		toml string
	}{
		{
			name: "unknown-key",
			toml: "auth_provider = \"keyauth\"\n[extension.keyauth]\ntypo_key = true\n",
		},
		{
			name: "unknown-alg",
			toml: "auth_provider = \"keyauth\"\n[extension.keyauth]\nalgorithms = [\"rsa\"]\n",
		},
		{
			name: "zero-skew",
			toml: "auth_provider = \"keyauth\"\n[extension.keyauth]\nmax_clock_skew_seconds = 0\n",
		},
		{
			name: "unknown-federated-key",
			toml: "auth_provider = \"keyauth\"\n[extension.keyauth.federated_issuer]\nunknown = 1\n",
		},
		{
			name: "enabled-missing-jwks",
			toml: "auth_provider = \"keyauth\"\n[extension.keyauth.federated_issuer]\nenabled = true\nissuer = \"https://idp.example.org\"\naudience = \"https://api.example.org\"\n",
		},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			n, err := registry.ParseNaming([]byte(tc.toml), "superschematic.toml")
			if err != nil {
				t.Fatalf("ParseNaming: %v", err)
			}
			if _, err := generator.Assemble(n, keyauth.Extension{}); err == nil {
				t.Fatalf("expected Assemble to reject %s", tc.name)
			}
		})
	}
}

func TestProviderQuotesConfig(t *testing.T) {
	const value = "https://example.test/a\"\\\a\v\u00a0\u202eend"
	cfg, err := keyauth.DecodeConfig(map[string]any{
		"nonce_replay_store": value,
		"federated_issuer": map[string]any{
			"enabled": true, "jwks_url": value, "issuer": value, "audience": value,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	p := keyauth.Provider{Config: cfg}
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
	if src := string(ts[0].Content); strings.Count(src, string(literal)) != 4 || !strings.Contains(src, "from 'pkg\\'\\n/keysig';") {
		t.Errorf("TypeScript config or import escaped incorrectly:\n%s", src)
	}
	rs, _, err := p.RustFiles(out)
	if err != nil {
		t.Fatal(err)
	}
	const rust = `"https://example.test/a\"\\\u{7}\u{b}` + "\u00a0" + `\u{202e}end"`
	if src := string(rs[0].Content); strings.Count(src, rust) != 4 {
		t.Errorf("Rust config escaped incorrectly:\n%s", src)
	}
}

func TestPublicKeyBindingsDecoratorAndThreeLanguageAPIGeneration(t *testing.T) {
	tomlData := `
auth_provider = "keyauth"

[paths]
http_runtime_rust = "runtime/http/rust"
schema_runtime_rust = "runtime/schema/rust"

[extension.keyauth]
algorithms = ["ed25519", "secp256k1-schnorr"]
max_clock_skew_seconds = 60
nonce_replay_store = "cache"
replay_fail_closed = true
require_owner_attestation_for_agents = true

[extension.keyauth.federated_issuer]
enabled = true
jwks_url = "https://idp.example.org/.well-known/jwks.json"
issuer = "https://idp.example.org"
audience = "https://api.example.org"
max_voucher_ttl_seconds = 3600
`
	tmp := t.TempDir()
	schemasRoot := filepath.Join(tmp, "schemas")
	if err := os.MkdirAll(schemasRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(schemasRoot, "superschematic.toml"), []byte(tomlData), 0o644); err != nil {
		t.Fatal(err)
	}
	naming, err := registry.LoadNaming(schemasRoot)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := generator.Assemble(naming, keyauth.Extension{})
	if err != nil {
		t.Fatal(err)
	}

	dbDir := filepath.Join(schemasRoot, "auth-db")
	if err := os.MkdirAll(filepath.Join(dbDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "schema.config.json"), []byte(`{
  "name": "auth-db",
  "kind": "DB",
  "outputs": { "sql": {}, "types": { "go": { "enabled": true } } }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "src", "keys.schema.json"), []byte(`{
  "name": "auth-db",
  "kind": "DB",
  "types": {
    "PublicKeyBinding": {
      "name": "PublicKeyBinding",
      "role": "DBTable",
      "extensions": {
        "keyauth": { "publicKeyBindings": true }
      }
    }
  }
}`), 0o644); err != nil {
		t.Fatal(err)
	}

	dbSchema, _, err := loader.LoadServiceWithConfig(dbDir, loader.WithRegistry(reg), loader.WithNaming(naming))
	if err != nil {
		t.Fatalf("LoadServiceWithConfig(auth-db): %v", err)
	}
	tbl := keyauth.PublicKeyBindingsTable(dbSchema)
	if tbl == nil {
		t.Fatal("PublicKeyBindingsTable returned nil")
	}
	wantFields := []string{"id", "pubkey", "algorithm", "principal_id", "principal_kind", "pinned_owner_pubkey", "revoked_at", "created_at"}
	if len(tbl.Fields) != len(wantFields) {
		t.Fatalf("PublicKeyBinding field count = %d, want %d", len(tbl.Fields), len(wantFields))
	}
	for i, want := range wantFields {
		if tbl.Fields[i].Name != want {
			t.Fatalf("field[%d] = %q, want %q", i, tbl.Fields[i].Name, want)
		}
	}

	// Generate Go, TypeScript, and Rust APIs over auth-db with auth_provider = "keyauth".
	for _, lang := range []string{"GO", "TYPESCRIPT", "RUST"} {
		t.Run("api-"+lang, func(t *testing.T) {
			apiDir := filepath.Join(tmp, "vault-api-"+strings.ToLower(lang))
			if err := os.MkdirAll(filepath.Join(apiDir, "src"), 0o755); err != nil {
				t.Fatal(err)
			}
			typeKey := strings.ToLower(lang)
			cfgJSON := `{
  "name": "vault-api",
  "kind": "API",
  "public": true,
  "authDb": "auth-db",
  "dependencies": [{ "name": "auth-db", "kind": "DB" }],
  "outputs": {
    "types": { "` + typeKey + `": { "enabled": true } },
    "api": { "enabled": true, "language": "` + lang + `" }
  }
}`
			if err := os.WriteFile(filepath.Join(apiDir, "schema.config.json"), []byte(cfgJSON), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(apiDir, "src", "items.schema.json"), []byte(`{
  "name": "vault-api",
  "kind": "API",
  "types": {
    "ItemSummary": {
      "name": "ItemSummary",
      "role": "APIView",
      "fields": [
        { "name": "message", "typeRef": { "name": "string" }, "required": true }
      ]
    }
  },
  "operationSets": [
    {
      "name": "Items",
      "operations": [
        {
          "name": "list",
          "httpMethod": "GET",
          "restPath": "items",
          "auth": true,
          "typeRef": { "name": "ItemSummary" },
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
			_, err = generator.Run(apiSchema, apiCfg, registry.Options{
				ServicePath: apiDir,
				OutputRoot:  outRoot,
				Paths:       naming.LocalPaths(tmp),
				Naming:      naming,
				Registry:    reg,
				LoadDependency: func(name string) (*ir.Schema, error) {
					if name == "auth-db" {
						return dbSchema, nil
					}
					return nil, os.ErrNotExist
				},
			})
			if err != nil {
				t.Fatalf("Generate(%s): %v", lang, err)
			}

			genDir := filepath.Join(outRoot, "api", "vault-api")
			// Check OpenAPI document carries KeySig security scheme and voucher/attestation headers.
			openapiBytes, err := os.ReadFile(filepath.Join(genDir, "openapi.json"))
			if err != nil {
				t.Fatalf("read openapi.json: %v", err)
			}
			var doc map[string]any
			if err := json.Unmarshal(openapiBytes, &doc); err != nil {
				t.Fatalf("parse openapi.json: %v", err)
			}
			schemes := doc["components"].(map[string]any)["securitySchemes"].(map[string]any)
			if _, ok := schemes["KeySig"]; !ok {
				t.Fatalf("openapi.json missing KeySig security scheme: %v", schemes)
			}
			if !strings.Contains(string(openapiBytes), "X-Identity-Voucher") || !strings.Contains(string(openapiBytes), "X-Agent-Owner-Attestation") {
				t.Fatalf("openapi.json missing expected keyauth headers")
			}

			switch lang {
			case "GO":
				mw, err := os.ReadFile(filepath.Join(genDir, "middleware.go"))
				if err != nil {
					t.Fatal(err)
				}
				routes, err := os.ReadFile(filepath.Join(genDir, "routes.go"))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(mw), "NewPublicKeyBindingStore") || !strings.Contains(string(mw), "KeyAuthConfig()") {
					t.Fatalf("middleware.go missing keyauth helpers:\n%s", mw)
				}
				if !strings.Contains(string(routes), "cfg.KeyAuthVerifier.RequireMiddleware()") {
					t.Fatalf("routes.go missing KeyAuthVerifier.RequireMiddleware():\n%s", routes)
				}
			case "TYPESCRIPT":
				ap, err := os.ReadFile(filepath.Join(genDir, "auth-provider.ts"))
				if err != nil {
					t.Fatal(err)
				}
				idx, err := os.ReadFile(filepath.Join(genDir, "index.ts"))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(ap), "createKeyAuthAuthenticator") || !strings.Contains(string(ap), "KEYAUTH_CONFIG") {
					t.Fatalf("auth-provider.ts missing keyauth helpers:\n%s", ap)
				}
				if !strings.Contains(string(idx), "export * from './auth-provider';") {
					t.Fatalf("index.ts missing auth-provider export:\n%s", idx)
				}
			case "RUST":
				ap, err := os.ReadFile(filepath.Join(genDir, "src", "auth_provider.rs"))
				if err != nil {
					t.Fatal(err)
				}
				lib, err := os.ReadFile(filepath.Join(genDir, "src", "lib.rs"))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(ap), "pub fn keyauth_config()") || !strings.Contains(string(ap), "pub fn keyauth_layer(") {
					t.Fatalf("src/auth_provider.rs missing keyauth helpers:\n%s", ap)
				}
				if !strings.Contains(string(lib), "pub mod auth_provider;") {
					t.Fatalf("src/lib.rs missing pub mod auth_provider:\n%s", lib)
				}
			}
		})
	}
}

func TestOpenAPIHookInertUnderSessionProvider(t *testing.T) {
	naming := registry.DefaultNaming() // auth_provider = "session"
	reg, err := generator.Assemble(naming, keyauth.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	apiDir := filepath.Join(tmp, "session-api")
	if err := os.MkdirAll(filepath.Join(apiDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "schema.config.json"), []byte(`{
  "name": "session-api",
  "kind": "API",
  "outputs": { "types": { "go": { "enabled": true } }, "api": { "enabled": true, "language": "GO" } }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "src", "ping.schema.json"), []byte(`{
  "name": "session-api",
  "kind": "API",
  "operationSets": [
    {
      "name": "Ping",
      "operations": [
        {
          "name": "get",
          "httpMethod": "GET",
          "restPath": "ping",
          "typeRef": { "name": "string" },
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
		t.Fatal(err)
	}
	outRoot := filepath.Join(tmp, "dist")
	if _, err := generator.Run(apiSchema, apiCfg, registry.Options{
		ServicePath: apiDir,
		OutputRoot:  outRoot,
		Naming:      naming,
		Registry:    reg,
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(outRoot, "api", "session-api", "openapi.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "KeySig") {
		t.Fatalf("session provider OpenAPI must not include KeySig scheme:\n%s", raw)
	}
}

func TestTypeScriptSchemaWithPublicKeyBindingsDecorator(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	tmp := t.TempDir()
	tomlPath := filepath.Join(tmp, "superschematic.toml")
	if err := os.WriteFile(tomlPath, []byte(`auth_provider = "keyauth"`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	naming, err := registry.LoadNaming(tmp)
	if err != nil {
		t.Fatalf("LoadNaming: %v", err)
	}
	reg, err := generator.Assemble(naming, keyauth.Extension{})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}

	dbDir := filepath.Join(tmp, "auth-ts-db")
	if err := os.MkdirAll(filepath.Join(dbDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "schema.config.json"), []byte(`{
  "name": "auth-ts-db",
  "kind": "DB",
  "outputs": { "types": { "go": { "enabled": true } } }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	dbPkg := filepath.ToSlash(filepath.Join(repoRoot, "packages", "db", "src", "index.ts"))
	keyauthPkg := filepath.ToSlash(filepath.Join(repoRoot, "extensions", "keyauth", "packages", "keyauth", "src", "index.ts"))
	tsconfig := `{
  "compilerOptions": {
    "target": "ES2022",
    "module": "ESNext",
    "moduleResolution": "bundler",
    "experimentalDecorators": true,
    "paths": {
      "@superschematic/db": ["` + dbPkg + `"],
      "@superschematic/keyauth": ["` + keyauthPkg + `"]
    }
  },
  "include": ["src/**/*.ts"]
}`
	if err := os.WriteFile(filepath.Join(dbDir, "tsconfig.json"), []byte(tsconfig), 0o644); err != nil {
		t.Fatal(err)
	}
	tsSchema := `import { table } from '@superschematic/db';
import { publicKeyBindings } from '@superschematic/keyauth';

@table('agent_key')
@publicKeyBindings()
export abstract class AgentKey {}
`
	if err := os.WriteFile(filepath.Join(dbDir, "src", "keys.schema.ts"), []byte(tsSchema), 0o644); err != nil {
		t.Fatal(err)
	}

	dbSchema, _, err := loader.LoadServiceWithConfig(dbDir, loader.WithRegistry(reg), loader.WithNaming(naming))
	if err != nil {
		t.Fatalf("LoadServiceWithConfig(auth-ts-db): %v", err)
	}
	tbl := keyauth.PublicKeyBindingsTable(dbSchema)
	if tbl == nil || tbl.Name != "AgentKey" {
		t.Fatalf("PublicKeyBindingsTable = %v, want AgentKey", tbl)
	}
	wantFields := []string{"id", "pubkey", "algorithm", "principal_id", "principal_kind", "pinned_owner_pubkey", "revoked_at", "created_at"}
	if len(tbl.Fields) != len(wantFields) {
		t.Fatalf("AgentKey field count = %d, want %d", len(tbl.Fields), len(wantFields))
	}
	for i, want := range wantFields {
		if tbl.Fields[i].Name != want {
			t.Fatalf("field[%d] = %q, want %q", i, tbl.Fields[i].Name, want)
		}
		if tbl.Fields[i].Origin != "keyauth" {
			t.Fatalf("field[%d].Origin = %q, want keyauth", i, tbl.Fields[i].Origin)
		}
	}
}

// TestGeneratedGoAPIAndSDKWithKeyAuthEndToEnd compiles a generated Go API
// configured with auth_provider = "keyauth" together with its generated Go ORM
// and Go SDK, runs real KeySig Ed25519 + BIP-340 Schnorr requests across an
// httptest.Server, verifies public /health stays accessible while protected
// routes enforce KeySig, and verifies through the native runtime/rules/go
// Approvals core that a workload federated voucher (kind="extension") is
// rejected by callers: ["person"] while a person voucher (kind="") is accepted.
func TestGeneratedGoAPIAndSDKWithKeyAuthEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping end-to-end compile test in -short mode")
	}

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	tmp := t.TempDir()

	tomlPath := filepath.Join(tmp, "superschematic.toml")
	tomlContent := `
auth_provider = "keyauth"

[extension.keyauth]
algorithms = ["ed25519", "secp256k1-schnorr"]
max_clock_skew_seconds = 60
replay_fail_closed = false
require_owner_attestation_for_agents = true

[extension.keyauth.federated_issuer]
enabled = true
jwks_url = "https://idp.example.com/.well-known/jwks.json"
issuer = "https://idp.example.com"
audience = "vault-api"
max_voucher_ttl_seconds = 300
`
	if err := os.WriteFile(tomlPath, []byte(tomlContent), 0o644); err != nil {
		t.Fatal(err)
	}
	naming, err := registry.LoadNaming(tmp)
	if err != nil {
		t.Fatalf("LoadNaming: %v", err)
	}
	reg, err := generator.Assemble(naming, keyauth.Extension{})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}

	// 1. Auth DB with @publicKeyBindings()
	dbDir := filepath.Join(tmp, "services", "auth-db")
	if err := os.MkdirAll(filepath.Join(dbDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "schema.config.json"), []byte(`{
  "name": "auth-db",
  "kind": "DB",
  "outputs": {
    "types": { "go": { "enabled": true } },
    "sql": { "dialects": ["postgres"] }
  }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dbDir, "src", "keys.schema.json"), []byte(`{
  "name": "auth-db",
  "kind": "DB",
  "types": {
    "PublicKeyBinding": {
      "name": "PublicKeyBinding",
      "role": "DBTable",
      "extensions": { "keyauth": { "publicKeyBindings": true } }
    }
  }
}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 2. Public API using auth-db with Go API + Go SDK
	apiDir := filepath.Join(tmp, "services", "vault-api")
	if err := os.MkdirAll(filepath.Join(apiDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "schema.config.json"), []byte(`{
  "name": "vault-api",
  "kind": "API",
  "public": true,
  "authDb": "auth-db",
  "dependencies": [{ "name": "auth-db", "kind": "DB" }],
  "outputs": {
    "types": { "go": { "enabled": true } },
    "api": { "enabled": true, "language": "GO" },
    "sdk": { "go": { "enabled": true } }
  }
}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "src", "items.schema.json"), []byte(`{
  "name": "vault-api",
  "kind": "API",
  "types": {
    "ItemSummary": {
      "name": "ItemSummary",
      "role": "APIView",
      "fields": [
        { "name": "message", "typeRef": { "name": "string" }, "required": true }
      ]
    }
  },
  "operationSets": [
    {
      "name": "Items",
      "operations": [
        {
          "name": "list",
          "httpMethod": "GET",
          "restPath": "items",
          "auth": true,
          "typeRef": { "name": "ItemSummary" },
          "required": true
        }
      ]
    }
  ]
}`), 0o644); err != nil {
		t.Fatal(err)
	}

	outRoot := filepath.Join(tmp, "generated")
	superscalarGo := filepath.Join(repoRoot, "third_party", "superscalar", "go")
	if _, err := os.Stat(filepath.Join(superscalarGo, "go.mod")); err != nil {
		t.Skipf("superscalar checkout not available: %v", err)
	}
	localPaths := naming.LocalPaths(repoRoot)
	localPaths.ScalarGo = superscalarGo
	localPaths.SchemaIR = filepath.Join(repoRoot, "ir")
	localPaths.SchemaRuntimeGo = filepath.Join(repoRoot, "runtime", "schema", "go")
	localPaths.HTTPRuntimeGo = filepath.Join(repoRoot, "runtime", "http", "go")
	localPaths.RulesGo = filepath.Join(repoRoot, "runtime", "rules", "go")

	dbSchema, dbCfg, err := loader.LoadServiceWithConfig(dbDir, loader.WithRegistry(reg), loader.WithNaming(naming))
	if err != nil {
		t.Fatalf("load auth-db: %v", err)
	}
	if _, err := generator.Run(dbSchema, dbCfg, registry.Options{
		ServicePath: dbDir,
		OutputRoot:  outRoot,
		Paths:       localPaths,
		Naming:      naming,
		Registry:    reg,
	}); err != nil {
		t.Fatalf("generate auth-db: %v", err)
	}

	apiSchema, apiCfg, err := loader.LoadServiceWithConfig(apiDir, loader.WithRegistry(reg), loader.WithNaming(naming))
	if err != nil {
		t.Fatalf("load vault-api: %v", err)
	}
	if _, err := generator.Run(apiSchema, apiCfg, registry.Options{
		ServicePath: apiDir,
		OutputRoot:  outRoot,
		Paths:       localPaths,
		Naming:      naming,
		Registry:    reg,
		LoadDependency: func(name string) (*ir.Schema, error) {
			if name == "auth-db" {
				return dbSchema, nil
			}
			return nil, os.ErrNotExist
		},
	}); err != nil {
		t.Fatalf("generate vault-api: %v", err)
	}

	genAPIDir := filepath.Join(outRoot, "api", "vault-api")
	genSDKDir := filepath.Join(outRoot, "sdk", "go", "vault-api")
	rulesGoDir := filepath.Join(repoRoot, "runtime", "rules", "go")

	// Append local replace directives for SDK and rules so e2e_test.go can import both offline.
	goModPath := filepath.Join(genAPIDir, "go.mod")
	goModBytes, err := os.ReadFile(goModPath)
	if err != nil {
		t.Fatal(err)
	}
	extraGoMod := "\nreplace example.com/schemas/sdk/go/vault-api => " + genSDKDir +
		"\nreplace github.com/parable-work/superschematic/runtime/rules/go => " + rulesGoDir + "\n"
	if err := os.WriteFile(goModPath, append(goModBytes, []byte(extraGoMod)...), 0o644); err != nil {
		t.Fatal(err)
	}

	e2eTestSrc := `package vaultapi_test

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"go.uber.org/zap"

	vaultapi "example.com/schemas/api/vault-api"
	orm "example.com/schemas/orm/auth-db"
	sdk "example.com/schemas/sdk/go/vault-api"
	vaulttypes "example.com/schemas/types/go/vault-api"
	"github.com/parable-work/superschematic/runtime/http/go/keysig"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	rules "github.com/parable-work/superschematic/runtime/rules/go"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

type itemsImpl struct{}

func (itemsImpl) List(ctx context.Context) (*vaulttypes.ItemSummary, error) {
	return &vaulttypes.ItemSummary{
		Message: "caller:" + vaultapi.GetPrincipalID(ctx) + ":kind=" + string(session.GetCaller(ctx).Kind),
	}, nil
}

func TestKeyAuthEndToEndAndD200WorkloadApprovalVeto(t *testing.T) {
	// 1. Issuer JWKS server for federated vouchers.
	issuerPub, issuerPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	jwksServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []any{keysig.Ed25519PublicJWK("idp-k1", issuerPub)},
		})
	}))
	defer jwksServer.Close()

	// 2. Client keypairs: Ed25519 user + BIP-340 Schnorr user + workload/person ephemeral keys.
	edKey, err := keysig.GenerateKey(keysig.AlgEd25519)
	if err != nil {
		t.Fatal(err)
	}
	schnorrSec := make([]byte, 32)
	for i := range schnorrSec {
		schnorrSec[i] = byte(i + 7)
	}
	schnorrKey, err := keysig.NewPrivateKey(keysig.AlgSchnorr, schnorrSec)
	if err != nil {
		t.Fatal(err)
	}

	bindings := keysig.NewMemoryBindingStore(
		keysig.Binding{
			ID:            "b-ed",
			Pubkey:        edKey.PublicHex(),
			Algorithm:     keysig.AlgEd25519,
			PrincipalID:   "user-ed",
			PrincipalKind: "user",
		},
		keysig.Binding{
			ID:            "b-schnorr",
			Pubkey:        schnorrKey.PublicHex(),
			Algorithm:     keysig.AlgSchnorr,
			PrincipalID:   "user-schnorr",
			PrincipalKind: "user",
		},
	)

	cfg := vaultapi.KeyAuthConfig()
	cfg.Bindings = bindings
	cfg.FederatedIssuer.Enabled = false
	verifier, err := keysig.NewVerifier(cfg)
	if err != nil {
		t.Fatalf("NewVerifier: %v", err)
	}

	fedCfg := vaultapi.KeyAuthConfig()
	fedCfg.FederatedIssuer.Enabled = true
	fedCfg.FederatedIssuer.JWKSURL = jwksServer.URL
	fedVerifier, err := keysig.NewVerifier(fedCfg)
	if err != nil {
		t.Fatalf("NewVerifier(federated): %v", err)
	}

	r := chi.NewRouter()
	if err := vaultapi.RegisterRoutes(r, vaultapi.Config{
		DB:              orm.NewNoOpDatabase(),
		Logger:          zap.NewNop(),
		KeyAuthVerifier: verifier,
		Implementations: vaultapi.Implementations{
			Items: itemsImpl{},
		},
	}); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}
	apiServer := httptest.NewServer(r)
	defer apiServer.Close()

	// Public /api/openapi.json works without KeySig.
	openapiResp, err := http.Get(apiServer.URL + "/api/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	openapiResp.Body.Close()
	if openapiResp.StatusCode != http.StatusOK {
		t.Fatalf("/api/openapi.json status = %d, want 200", openapiResp.StatusCode)
	}

	// Unauthenticated /api/items is rejected with 401.
	unauthResp, err := http.Get(apiServer.URL + "/api/items")
	if err != nil {
		t.Fatal(err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /api/items status = %d, want 401", unauthResp.StatusCode)
	}

	// Generated Go SDK + keysig.WithKeypairSigner authenticates with both Ed25519 and BIP-340 Schnorr.
	for _, tc := range []struct {
		name   string
		signer sdk.RequestSigner
		want   string
	}{
		{"ed25519", keysig.WithKeypairSigner(edKey, keysig.SignerOptions{}), "caller:user-ed:kind=user"},
		{"schnorr", keysig.WithKeypairSigner(schnorrKey, keysig.SignerOptions{}), "caller:user-schnorr:kind=user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := sdk.New(sdk.SDKConfig{
				BaseURL: apiServer.URL,
				Auth: &sdk.AuthConfig{
					SignRequest: tc.signer,
				},
			})
			if err != nil {
				t.Fatalf("sdk.New: %v", err)
			}
			got, err := client.ItemsNamespace.List(context.Background())
			if err != nil {
				t.Fatalf("Items.List(%s): %v", tc.name, err)
			}
			if got.Message != tc.want {
				t.Fatalf("Items.List(%s) = %q, want %q", tc.name, got.Message, tc.want)
			}
		})
	}

	// 3. Federated voucher actor_kind -> native D200 Approvals callers: ["person"] check.
	checkApproval := func(actorKind, sub string) *rules.Outcome {
		epKey, err := keysig.GenerateKey(keysig.AlgEd25519)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		voucher, err := keysig.SignEd25519Voucher(issuerPriv, "idp-k1", map[string]any{
			"iss":        fedCfg.FederatedIssuer.Issuer,
			"aud":        fedCfg.FederatedIssuer.Audience,
			"sub":        sub,
			"actor_kind": actorKind,
			"pubkey":     epKey.PublicHex(),
			"iat":        now.Unix(),
			"exp":        now.Add(2 * time.Minute).Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		signer := keysig.WithKeypairSigner(epKey, keysig.SignerOptions{
			VoucherProvider: func(context.Context) (string, error) { return voucher, nil },
		})

		var verifiedPrincipal access.Principal
		var verifiedID string
		probe := httptest.NewServer(fedVerifier.RequireMiddleware()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			verifiedPrincipal = session.GetCaller(r.Context())
			verifiedID = session.GetPrincipalID(r.Context())
			w.WriteHeader(http.StatusOK)
		})))
		defer probe.Close()

		req, _ := http.NewRequest(http.MethodPost, probe.URL+"/approve", nil)
		hdrs, err := signer(context.Background(), req.Method, req.URL.String(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for k, vals := range hdrs {
			for _, v := range vals {
				req.Header.Add(k, v)
			}
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("voucher request (%s) status = %d, want 200", actorKind, resp.StatusCode)
		}

		// Map access.Principal -> rules.Caller using the exact same mapping as generated principalCaller.
		caller := rules.Caller{
			Subject:     verifiedID,
			Permissions: []string{"tasks.review"},
		}
		if kind := string(verifiedPrincipal.Kind); kind != "" && kind != "user" {
			caller.Kind = kind
		}

		// Evaluate real native runtime/rules/go Approvals core with callers: ["person"].
		spec := rules.TypeSpec{
			Name: "Release",
			Uses: []rules.UseSpec{
				{
					Behavior: "Approvals",
					Config:   json.RawMessage(` + "`" + `{"gates":{"shipped":{"count":1,"permission":"tasks.review","excludeCreator":false,"callers":["person"]}}}` + "`" + `),
				},
				{
					Behavior: "Workflow",
					Anchor:   rules.Anchor{Field: "status"},
					Config:   json.RawMessage(` + "`" + `{"states":["draft","shipped"],"transitions":[{"from":"draft","to":"shipped"}]}` + "`" + `),
				},
			},
			Fields: []rules.FieldSpec{{Name: "title", Type: "string"}},
		}
		row := &rules.Row{
			Own: map[string]json.RawMessage{"title": json.RawMessage(` + "`" + `"v1"` + "`" + `)},
			Owned: map[string]map[string]json.RawMessage{
				"status": {"status": json.RawMessage(` + "`" + `"draft"` + "`" + `)},
			},
		}
		cmd := rules.Command{
			Caller:  caller,
			Now:     now.UnixMilli(),
			Request: "req-" + actorKind,
			Action: rules.Action{
				Kind:      rules.ActionOperation,
				Key:       "rel-1",
				UseID:     "Approvals",
				Operation: "signOff",
				Params:    json.RawMessage(` + "`" + `{"state":"shipped"}` + "`" + `),
			},
		}
		answers := rules.Answers{}
		for stepNum := 0; stepNum < 8; stepNum++ {
			step, err := rules.Native().Run(spec, cmd, answers)
			if err != nil {
				t.Fatalf("rules.Native().Run(%s): %v", actorKind, err)
			}
			if step.Done != nil {
				return step.Done
			}
			if len(step.Lock) > 0 {
				answers.Locks = append(answers.Locks, step.Lock...)
				continue
			}
			for _, readReq := range step.Read {
				var ans rules.Answer
				switch readReq.Kind {
				case rules.ReadKindRow:
					ans = rules.Answer{Kind: rules.ReadKindRow, Row: row}
				case rules.ReadKindSubRows:
					ans = rules.Answer{Kind: rules.ReadKindSubRows, SubRows: []rules.SubRow{}}
				default:
					t.Fatalf("unexpected read kind %q", readReq.Kind)
				}
				answers.Reads = append(answers.Reads, rules.Answered{
					Request: readReq,
					Answer:  ans,
					Held:    len(answers.Locks),
				})
			}
		}
		t.Fatalf("rules.Native().Run(%s) did not finish within 8 steps", actorKind)
		return nil
	}

	// Workload voucher MUST be rejected by callers: ["person"].
	workloadOutcome := checkApproval("workload", "ci-bot-1")
	if workloadOutcome.Refused == nil || workloadOutcome.Refused.Code != "vetoed" || !strings.Contains(workloadOutcome.Refused.Error(), "does not count this kind of caller") {
		t.Fatalf("workload voucher signOff: outcome=%+v, want vetoed (does not count this kind of caller)", workloadOutcome)
	}
	// Person voucher MUST be accepted by callers: ["person"].
	personOutcome := checkApproval("person", "alice-1")
	if personOutcome.Changed == nil {
		t.Fatalf("person voucher signOff: outcome=%+v, want changed", personOutcome)
	}
}
`
	if err := os.WriteFile(filepath.Join(genAPIDir, "e2e_test.go"), []byte(e2eTestSrc), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{
		{"mod", "tidy"},
		{"test", "-v", "-count=1", "./..."},
	} {
		cmd := exec.Command("go", args...)
		cmd.Dir = genAPIDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %s in generated keyauth API failed: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}

func TestNestedConfigErrors(t *testing.T) {
	for _, tc := range []struct {
		fields map[string]any
		want   string
	}{
		{map[string]any{"zzz": false, "issuer": false, "enabled": "yes"}, "[extension.keyauth.federated_issuer] enabled must be a boolean, got string"},
		{map[string]any{"max_voucher_ttl_seconds": 0}, "[extension.keyauth] federated_issuer.max_voucher_ttl_seconds must be positive, got 0"},
	} {
		_, err := keyauth.DecodeConfig(map[string]any{"federated_issuer": tc.fields, "replay_fail_closed": "yes"})
		if err == nil || err.Error() != tc.want {
			t.Errorf("nested fields %v yielded %v, want %s", tc.fields, err, tc.want)
		}
	}
}
