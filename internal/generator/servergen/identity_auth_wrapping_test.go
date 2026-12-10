package servergen_test

import (
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	ir "github.com/parable-work/superschematic/ir"
)

// TestTypeScriptIdentityAuthWrappingPlan verifies that a generated TypeScript
// server (both Bun main.ts and Workers fetch.ts) wraps an identity API's
// authenticator with grantAuthenticator (runTokens: 'inner'), teamAuthenticator,
// and callerAuthenticator outermost, passes wrapAuthenticate to buildRouter,
// and authenticates runtime routes through the same wrapped authenticator
// (#605, #702).
func TestTypeScriptIdentityAuthWrappingPlan(t *testing.T) {
	baseConfig := func() *envgen.ConfigOutput {
		return &envgen.ConfigOutput{
			SchemaName:    "acme-api",
			EnvConfig:     true,
			IdentityField: "ACME_API_IDENTITY",
			Derived: []envgen.DerivedField{
				{Key: "ACME_DB_DATABASE", GoName: "AcmeDbDatabase", Kind: ir.EdgeSQL, Service: "acme-db"},
			},
		}
	}

	t.Run("grants_teams_accesslog_callerkeys_and_runtime_routes", func(t *testing.T) {
		dir := t.TempDir()
		in := servergen.TypeScriptInput{
			Stack:   "acme-stack",
			Server:  "acme",
			Dir:     dir,
			Workers: true,
			APIs: []servergen.TypeScriptAPIInput{{
				Output: &tsrestgen.APIOutput{
					SchemaName:   "acme-api",
					PackageName:  "@schemas/acme-api-api",
					HasEnvConfig: true,
					Identity: &tsrestgen.IdentityInfo{
						AuthDB:           "acme-db",
						DescriptorModule: "@schemas/acme-db-types/identity",
						Routes:           4,
					},
					Deps: tsrestgen.DepsInfo{
						Database:             "acme-db",
						Dialect:              "postgres",
						DatabaseTypesPackage: "@schemas/acme-db-types",
						ORM:                  "AcmeDbOrm",
						Providers:            &tsrestgen.DepsProviders{CallerKeys: true},
						Routes: tsrestgen.DepsRoutes{
							Calendar:  true,
							Grants:    true,
							Teams:     true,
							AccessLog: true,
						},
					},
				},
				Routes:         &apigen.APIOutput{SchemaName: "acme-api"},
				Config:         baseConfig(),
				Implementation: servergen.TypeScriptImplementation{Package: "@schemas/acme-api-implementation"},
			}},
		}
		s, err := servergen.PlanTypeScript(in)
		if err != nil {
			t.Fatalf("PlanTypeScript: %v", err)
		}
		if err := servergen.WriteTypeScript(s, dir); err != nil {
			t.Fatalf("WriteTypeScript: %v", err)
		}
		for _, file := range []string{servergen.TypeScriptMainFile, servergen.TypeScriptFetchFile} {
			data, err := os.ReadFile(filepath.Join(dir, file))
			if err != nil {
				t.Fatalf("read %s: %v", file, err)
			}
			src := string(data)
			for _, want := range []string{
				"type Authenticator",
				"accessLogOf, grantAuthenticator, teamAuthenticator",
				"identityAuthenticator, parseIdentityConfigJSON",
				"const acmeApiWrapAuthenticate = (inner: Authenticator): Authenticator => acmeApiApi.callerAuthenticator(acmeApiConfig, teamAuthenticator({ orm: acmeApiDeps.orm, inner: grantAuthenticator({ orm: acmeApiDeps.orm, inner: inner, runTokens: 'inner' }) }));",
				"{ authenticate: requestAuthenticator(acmeApiWrapAuthenticate(identityAuthenticator(acmeApiIdentity))) }",
				"identity: acmeApiIdentity, wrapAuthenticate: acmeApiWrapAuthenticate,",
				"accessLog: accessLogOf(acmeApiDeps.orm)",
			} {
				if !strings.Contains(src, want) {
					t.Errorf("%s missing %q:\n%s", file, want, src)
				}
			}
		}
	})

	t.Run("callerkeys_only", func(t *testing.T) {
		dir := t.TempDir()
		in := servergen.TypeScriptInput{
			Stack:  "acme-stack",
			Server: "acme",
			Dir:    dir,
			APIs: []servergen.TypeScriptAPIInput{{
				Output: &tsrestgen.APIOutput{
					SchemaName:   "acme-api",
					PackageName:  "@schemas/acme-api-api",
					HasEnvConfig: true,
					Identity: &tsrestgen.IdentityInfo{
						AuthDB:           "acme-db",
						DescriptorModule: "@schemas/acme-db-types/identity",
					},
					Deps: tsrestgen.DepsInfo{
						Database:             "acme-db",
						Dialect:              "postgres",
						DatabaseTypesPackage: "@schemas/acme-db-types",
						Providers:            &tsrestgen.DepsProviders{CallerKeys: true},
					},
				},
				Routes:         &apigen.APIOutput{SchemaName: "acme-api"},
				Config:         baseConfig(),
				Implementation: servergen.TypeScriptImplementation{Package: "@schemas/acme-api-implementation"},
			}},
		}
		s, err := servergen.PlanTypeScript(in)
		if err != nil {
			t.Fatalf("PlanTypeScript: %v", err)
		}
		if err := servergen.WriteTypeScript(s, dir); err != nil {
			t.Fatalf("WriteTypeScript: %v", err)
		}
		data, err := os.ReadFile(filepath.Join(dir, servergen.TypeScriptMainFile))
		if err != nil {
			t.Fatal(err)
		}
		src := string(data)
		for _, want := range []string{
			"type Authenticator",
			"const acmeApiWrapAuthenticate = (inner: Authenticator): Authenticator => acmeApiApi.callerAuthenticator(acmeApiConfig, inner);",
			"{ identity: acmeApiIdentity, wrapAuthenticate: acmeApiWrapAuthenticate, ...acmeApiApi.matcherOptionsOf(acmeApiImpl), logger }",
		} {
			if !strings.Contains(src, want) {
				t.Errorf("main.ts missing %q:\n%s", want, src)
			}
		}
		for _, absent := range []string{"grantAuthenticator", "teamAuthenticator"} {
			if strings.Contains(src, absent) {
				t.Errorf("main.ts unexpectedly contains %q:\n%s", absent, src)
			}
		}
	})

	t.Run("plain_identity_emits_no_wrapper", func(t *testing.T) {
		dir := t.TempDir()
		in := servergen.TypeScriptInput{
			Stack:  "acme-stack",
			Server: "acme",
			Dir:    dir,
			APIs: []servergen.TypeScriptAPIInput{{
				Output: &tsrestgen.APIOutput{
					SchemaName:   "acme-api",
					PackageName:  "@schemas/acme-api-api",
					HasEnvConfig: true,
					Identity: &tsrestgen.IdentityInfo{
						AuthDB:           "acme-db",
						DescriptorModule: "@schemas/acme-db-types/identity",
					},
					Deps: tsrestgen.DepsInfo{
						Database:             "acme-db",
						Dialect:              "postgres",
						DatabaseTypesPackage: "@schemas/acme-db-types",
					},
				},
				Routes:         &apigen.APIOutput{SchemaName: "acme-api"},
				Config:         baseConfig(),
				Implementation: servergen.TypeScriptImplementation{Package: "@schemas/acme-api-implementation"},
			}},
		}
		s, err := servergen.PlanTypeScript(in)
		if err != nil {
			t.Fatalf("PlanTypeScript: %v", err)
		}
		if err := servergen.WriteTypeScript(s, dir); err != nil {
			t.Fatalf("WriteTypeScript: %v", err)
		}
		data, err := os.ReadFile(filepath.Join(dir, servergen.TypeScriptMainFile))
		if err != nil {
			t.Fatal(err)
		}
		src := string(data)
		for _, absent := range []string{"wrapAuthenticate", "type Authenticator"} {
			if strings.Contains(src, absent) {
				t.Errorf("plain identity main.ts unexpectedly contains %q:\n%s", absent, src)
			}
		}
	})
}

// TestRustIdentityAuthWrappingPlan verifies that Rust server, app, and
// embedded entrypoints wrap IdentityAuthenticator inside Wired::wrap_authenticator
// and/or providers::caller_authenticator and re-wrap with
// IdentityAuthenticator::wrap (#610, #614), formatting cleanly with rustfmt.
func TestRustIdentityAuthWrappingPlan(t *testing.T) {
	checkRustfmt := func(t *testing.T, path string) {
		t.Helper()
		rustfmt, err := exec.LookPath("rustfmt")
		if err != nil {
			return
		}
		cmd := exec.Command(rustfmt, "--edition", "2021", "--check", path)
		if out, err := cmd.CombinedOutput(); err != nil {
			data, _ := os.ReadFile(path)
			t.Errorf("rustfmt --check %s failed: %v\n%s\nfile:\n%s", path, err, out, data)
		}
	}

	makeAPI := func(out string, sqlite bool, wiring *rustrestgen.DepsWiring, callerKeys bool) servergen.RustAPIInput {
		var providers *rustrestgen.ProvidersInfo
		if callerKeys {
			providers = &rustrestgen.ProvidersInfo{CallerKeys: true}
		}
		return servergen.RustAPIInput{
			Output: &rustrestgen.APIOutput{
				SchemaName:   "acme-api",
				CrateName:    "schemas-acme-api-api",
				HasEnvConfig: true,
				HasAuth:      true,
				Identity:     &rustrestgen.IdentityInfo{AuthDB: "acme-db"},
				Providers:    providers,
				Deps: &rustrestgen.DepsInfo{
					Database:           "acme-db",
					SQLite:             sqlite,
					DatabaseTypesCrate: "schemas-acme-db-types",
					Wiring:             wiring,
				},
			},
			Routes: &apigen.APIOutput{SchemaName: "acme-api"},
			Config: &envgen.ConfigOutput{
				SchemaName:    "acme-api",
				EnvConfig:     true,
				IdentityField: "ACME_API_IDENTITY",
				Derived: []envgen.DerivedField{
					{Key: "ACME_DB_DATABASE", GoName: "AcmeDbDatabase", Kind: ir.EdgeSQL, Service: "acme-db"},
				},
			},
			Dir: filepath.Join(out, "api", "acme-api"),
			Implementation: servergen.RustImplementation{
				Crate: "schemas-acme-api-implementation",
				Lib:   "schemas_acme_api_implementation",
			},
		}
	}

	t.Run("server_wired_and_caller_keys", func(t *testing.T) {
		repoRoot := t.TempDir()
		out := filepath.Join(repoRoot, "schemas", "dist")
		dir := filepath.Join(out, "server", "acme-stack", "acme")
		wiring := &rustrestgen.DepsWiring{Grants: true, Teams: true, AccessLog: true}
		in := servergen.RustInput{
			Stack:      "acme-stack",
			Server:     "acme",
			Dir:        dir,
			OutputRoot: out,
			APIs:       []servergen.RustAPIInput{makeAPI(out, false, wiring, true)},
			Naming:     naming.Default(),
			Paths:      rustFakePaths(repoRoot),
		}
		s, err := servergen.PlanRust(in)
		if err != nil {
			t.Fatalf("PlanRust: %v", err)
		}
		if err := servergen.WriteRust(s, dir); err != nil {
			t.Fatalf("WriteRust: %v", err)
		}
		mainPath := filepath.Join(dir, filepath.FromSlash(servergen.RustMainFile))
		data, err := os.ReadFile(mainPath)
		if err != nil {
			t.Fatal(err)
		}
		src := string(data)
		for _, want := range []string{
			"Authenticator, IdentityAuthenticator",
			"let acme_api_caller_providers = Arc::clone(&acme_api_deps.providers);",
			"let acme_api_identity = Arc::new(acme_api_identity);",
			"Arc::new(IdentityAuthenticator::new(Arc::clone(&acme_api_identity)));",
			".wrap_authenticator(acme_api_authenticator)",
			"acme_api_api::providers::caller_authenticator(\n        &acme_api_caller_providers,\n        acme_api_authenticator,\n    );",
			"Arc::new(IdentityAuthenticator::wrap(\n        acme_api_identity,\n        acme_api_authenticator,\n    ));",
			"acme_api_api::Implementations::new(acme_api_handlers, acme_api_authenticator);",
		} {
			if !strings.Contains(src, want) {
				t.Errorf("main.rs missing %q:\n%s", want, src)
			}
		}
		for _, absent := range []string{
			".handlers(acme_api_handlers)",
			"acme_api_api::Handlers {",
		} {
			if strings.Contains(src, absent) {
				t.Errorf("main.rs unexpectedly contains %q:\n%s", absent, src)
			}
		}
		checkRustfmt(t, mainPath)
	})

	t.Run("app_wired_and_caller_keys", func(t *testing.T) {
		repoRoot := t.TempDir()
		out := filepath.Join(repoRoot, "schemas", "dist")
		dir := filepath.Join(out, "server", "acme-stack", "acme-app")
		wiring := &rustrestgen.DepsWiring{Grants: true, AccessLog: true}
		apiIn := makeAPI(out, false, wiring, true)
		apiIn.Output.Apps = []rustrestgen.AppInfo{{Name: "WebApp", Parts: "WebAppParts"}}
		in := servergen.RustInput{
			Stack:      "acme-stack",
			Server:     "acme-app",
			Dir:        dir,
			OutputRoot: out,
			APIs:       []servergen.RustAPIInput{apiIn},
			App: &servergen.AppInput{
				Name: "WebApp",
				Implementation: servergen.RustImplementation{
					Crate: "acme-web-app",
					Lib:   "acme_web_app",
				},
			},
			Naming: naming.Default(),
			Paths:  rustFakePaths(repoRoot),
		}
		s, err := servergen.PlanRust(in)
		if err != nil {
			t.Fatalf("PlanRust (app): %v", err)
		}
		if err := servergen.WriteRust(s, dir); err != nil {
			t.Fatalf("WriteRust (app): %v", err)
		}
		mainPath := filepath.Join(dir, filepath.FromSlash(servergen.RustMainFile))
		data, err := os.ReadFile(mainPath)
		if err != nil {
			t.Fatal(err)
		}
		src := string(data)
		for _, want := range []string{
			"Authenticator, IdentityAuthenticator",
			".wrap_authenticator(acme_api_authenticator)",
			"acme_api_api::providers::caller_authenticator(\n        &acme_api_caller_providers,\n        acme_api_authenticator,\n    );",
			"IdentityAuthenticator::wrap(\n        acme_api_identity,\n        acme_api_authenticator,\n    )",
		} {
			if !strings.Contains(src, want) {
				t.Errorf("app main.rs missing %q:\n%s", want, src)
			}
		}
		checkRustfmt(t, mainPath)
	})

	t.Run("embedded_caller_keys", func(t *testing.T) {
		repoRoot := t.TempDir()
		out := filepath.Join(repoRoot, "schemas", "dist")
		dir := filepath.Join(out, "embedded", "acme-stack", "Desktop")
		paths := rustFakePaths(repoRoot)
		paths.MigrateRust = filepath.Join(repoRoot, "runtime", "migrate", "rust")
		in := servergen.EmbeddedInput{
			Stack:       "acme-stack",
			Environment: "Desktop",
			Dir:         dir,
			OutputRoot:  out,
			Port:        8080,
			Servers: []servergen.EmbeddedServerInput{{
				Name: "acme",
				APIs: []servergen.RustAPIInput{makeAPI(out, true, nil, true)},
			}},
			Databases: []servergen.EmbeddedDatabaseInput{{Service: "acme-db", File: "acme-db.sqlite"}},
			Bound:     []servergen.EmbeddedVariable{{Name: "ACME_DB_DATABASE_URL", Value: "sqlite:acme-db.sqlite", Server: "acme"}},
			Naming:    naming.Default(),
			Paths:     paths,
		}
		c, err := servergen.PlanEmbedded(in)
		if err != nil {
			t.Fatalf("PlanEmbedded: %v", err)
		}
		if err := servergen.WriteEmbedded(c, dir); err != nil {
			t.Fatalf("WriteEmbedded: %v", err)
		}
		libPath := filepath.Join(dir, filepath.FromSlash(servergen.EmbeddedLibFile))
		data, err := os.ReadFile(libPath)
		if err != nil {
			t.Fatal(err)
		}
		src := string(data)
		for _, want := range []string{
			"Authenticator, IdentityAuthenticator",
			"providers: Arc::new(configure(",
			"let acme_api_caller_providers = Arc::clone(&acme_api_deps.providers);",
			"acme_api_api::providers::caller_authenticator(\n        &acme_api_caller_providers,\n        acme_api_authenticator,\n    );",
			"IdentityAuthenticator::wrap(\n        acme_api_identity,\n        acme_api_authenticator,\n    )",
		} {
			if !strings.Contains(src, want) {
				t.Errorf("embedded lib.rs missing %q:\n%s", want, src)
			}
		}
		checkRustfmt(t, libPath)
	})
}

// TestGoIdentityAuthWrappingPlan verifies that a generated Go server enables
// CallerKeys for identity APIs, wraps Identity.Middleware (or Authenticator
// around Identity.Middleware) with CallerAuthenticator, passes the wrapped
// middleware through Config.AuthMiddleware (and Routes when wired), and never
// applies auth middleware globally to the whole router (which would lock out
// public identity routes such as /api/auth/login).
func TestGoIdentityAuthWrappingPlan(t *testing.T) {
	baseConfig := func() *envgen.ConfigOutput {
		return &envgen.ConfigOutput{
			SchemaName:    "acme-api",
			EnvConfig:     true,
			IdentityField: "ACME_API_IDENTITY",
			Derived: []envgen.DerivedField{
				{Key: "ACME_DB_DATABASE", GoName: "AcmeDbDatabase", Kind: ir.EdgeSQL, Service: "acme-db"},
			},
		}
	}

	buildMain := func(t *testing.T, public bool, wiring *apigen.DepsWiring, callerKeys bool) string {
		t.Helper()
		dir := t.TempDir()
		var providers *apigen.DepsProviders
		if callerKeys {
			providers = &apigen.DepsProviders{CallerKeys: true}
		}
		in := servergen.Input{
			Stack:  "acme-stack",
			Server: "acme",
			Dir:    dir,
			Naming: naming.Default(),
			APIs: []servergen.APIInput{{
				Output: &apigen.APIOutput{
					SchemaName:     "acme-api",
					ModulePath:     "example.com/schemas/api/acme-api",
					IsPublic:       public,
					UpstreamSchema: "acme-db",
					EnvConfig:      baseConfig(),
					Auth:           apigen.AuthModel{Identity: true},
					Deps: apigen.DepsInfo{
						Database:  "acme-db",
						ORMModule: "example.com/schemas/orm/acme-db",
						Providers: providers,
						Wiring:    wiring,
					},
				},
				Implementation: servergen.Implementation{Import: "example.com/schemas/implementation/acme-api"},
			}},
		}
		s, err := servergen.Plan(in)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if err := servergen.Write(s, dir); err != nil {
			t.Fatalf("Write: %v", err)
		}
		mainPath := filepath.Join(dir, servergen.MainFile)
		data, err := os.ReadFile(mainPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parser.ParseFile(token.NewFileSet(), mainPath, data, parser.AllErrors); err != nil {
			t.Fatalf("generated main.go does not parse: %v\n%s", err, data)
		}
		return string(data)
	}

	t.Run("identity_with_caller_keys_only", func(t *testing.T) {
		src := buildMain(t, true, nil, true)
		for _, want := range []string{
			"acmeApiAuth := acmeapi.CallerAuthenticator(*acmeApiConfig, acmeApiIdentity.Middleware)",
			"Identity:        acmeApiIdentity,",
			"AuthMiddleware:  acmeApiAuth,",
		} {
			if !strings.Contains(src, want) {
				t.Errorf("main.go missing %q:\n%s", want, src)
			}
		}
		if strings.Contains(src, "acmeApiRouter.Use(acmeApiAuth)") {
			t.Errorf("main.go unexpectedly mounts auth globally on router:\n%s", src)
		}
	})

	t.Run("identity_with_wiring_and_caller_keys", func(t *testing.T) {
		src := buildMain(t, true, &apigen.DepsWiring{Grants: true, Teams: true, Calendar: true}, true)
		for _, want := range []string{
			"acmeApiAuthenticate := acmeapi.Authenticator(acmeApiDeps, acmeDb, acmeApiWiring, acmeApiIdentity.Middleware)",
			"acmeApiAuthenticate = acmeapi.CallerAuthenticator(*acmeApiConfig, acmeApiAuthenticate)",
			"Identity:        acmeApiIdentity,",
			"AuthMiddleware:  acmeApiAuthenticate,",
			"acmeApiWired := acmeapi.Routes(acmeApiDeps, acmeDb, acmeApiWiring, acmeApiAuthenticate)",
		} {
			if !strings.Contains(src, want) {
				t.Errorf("main.go missing %q:\n%s", want, src)
			}
		}
		if strings.Contains(src, "acmeApiRouter.Use(acmeApiAuthenticate)") {
			t.Errorf("main.go unexpectedly mounts auth globally on router:\n%s", src)
		}
	})

	t.Run("non_public_identity_with_wiring_keeps_public_routes_open", func(t *testing.T) {
		src := buildMain(t, false, &apigen.DepsWiring{Grants: true}, false)
		for _, want := range []string{
			"acmeApiAuthenticate := acmeapi.Authenticator(acmeApiDeps, acmeDb, acmeApiWiring, acmeApiIdentity.Middleware)",
			"Identity:        acmeApiIdentity,",
			"AuthMiddleware:  acmeApiAuthenticate,",
		} {
			if !strings.Contains(src, want) {
				t.Errorf("main.go missing %q:\n%s", want, src)
			}
		}
		if strings.Contains(src, "acmeApiRouter.Use(acmeApiAuthenticate)") {
			t.Errorf("non-public identity main.go must not apply auth middleware globally on router:\n%s", src)
		}
	})
}
