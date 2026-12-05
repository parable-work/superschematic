package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/generator/naming"
)

type initCheckJSON struct {
	OK          bool     `json:"ok"`
	Errors      int      `json:"errors"`
	Warnings    int      `json:"warnings"`
	Checked     []string `json:"checked"`
	Diagnostics []struct {
		Service  string `json:"service"`
		Severity string `json:"severity"`
		Message  string `json:"message"`
	} `json:"diagnostics"`
}

func runCheckJSON(t *testing.T, target ...string) initCheckJSON {
	t.Helper()
	args := append([]string{"check", "--json"}, target...)
	out, err := runCoreCmd(t, args...)
	require.NoError(t, err, "check failed: %s", out)
	var report initCheckJSON
	require.NoError(t, json.Unmarshal([]byte(out), &report), "check --json output: %s", out)
	return report
}

// TestInitScenarioTemplates verifies every scenario template writes its
// services, passes `superschematic check` with zero errors and warnings, and
// builds cleanly with `superschematic build-all`.
func TestInitScenarioTemplates(t *testing.T) {
	checkout := repoCheckout(t)

	for _, tc := range []struct {
		template       string
		services       []string
		dbContains     []string
		apiContains    []string
		apiCfgContains []string
		hasSite        bool
	}{
		{
			template:       "api-db",
			services:       []string{"notes-db", "notes-api"},
			dbContains:     []string{"export abstract class Item", "@key", "AutoGenerate<Identity.UUID>"},
			apiContains:    []string{"@source(Item)", "@tableOperation()", "listItems", "getItem", "createItem", "updateItem", "deleteItem"},
			apiCfgContains: []string{"dependencies: [NotesDb]"},
		},
		{
			template:       "api-auth",
			services:       []string{"notes-db", "notes-api"},
			dbContains:     []string{"UserTrait<{ login: \"email\"; name: \"name\" }>", "implements UserRole", "@seedRoles", "export abstract class Item"},
			apiContains:    []string{"@userSessions(", "@userAdministration()", "@auth", `@requirePermission(["items.write"])`, "@tableOperation()"},
			apiCfgContains: []string{"public: true", "authDb: NotesDb", "dependencies: [NotesDb]"},
		},
		{
			template:       "api-worker",
			services:       []string{"notes-db", "notes-api"},
			dbContains:     []string{"@queue()", "export abstract class ItemQueued", "export abstract class Item"},
			apiContains:    []string{"@worker({ queue: ItemQueued", "export abstract class ProcessItems", "enqueueItem", "@tableOperation()"},
			apiCfgContains: []string{"dependencies: [NotesDb]"},
		},
		{
			template:       "full-stack",
			services:       []string{"notes-db", "notes-api", "notes-web"},
			dbContains:     []string{"UserTrait<{ login: \"email\"; name: \"name\" }>", "implements UserRole", "@seedRoles"},
			apiContains:    []string{"@userSessions(", "@userAdministration()", "@auth", `@requirePermission(["items.write"])`},
			apiCfgContains: []string{"public: true", "authDb: NotesDb", "dependencies: [NotesDb]"},
			hasSite:        true,
		},
	} {
		t.Run(tc.template, func(t *testing.T) {
			project := filepath.Join(t.TempDir(), "notes")
			require.NoError(t, os.MkdirAll(project, 0o755))
			t.Chdir(project)

			out, err := runCoreCmd(t, "init", "--template", tc.template, "--superschematic", checkout)
			require.NoError(t, err, out)
			assert.Contains(t, out, "Wrote the schemas root ./schemas (template "+tc.template+"):")
			assert.Contains(t, out, "superschematic check ./schemas/services")
			assert.Contains(t, out, "superschematic build-all ./schemas/services")

			servicesRoot := filepath.Join(project, "schemas", "services")
			for _, svc := range tc.services {
				dir := filepath.Join(servicesRoot, svc)
				assert.FileExists(t, filepath.Join(dir, "schema.config.ts"))
				assert.FileExists(t, filepath.Join(dir, "package.json"))
				assert.FileExists(t, filepath.Join(dir, "tsconfig.json"))
				assert.FileExists(t, filepath.Join(dir, "src", "index.ts"))
				assert.FileExists(t, filepath.Join(dir, "src", "service.generated.ts"))
				assert.JSONEq(t, `{"name": "@notes/`+svc+`", "private": true}`, readFile(t, filepath.Join(dir, "package.json")))
			}

			dbSchema := readFile(t, filepath.Join(servicesRoot, "notes-db", "src", "notes-db.schema.ts"))
			for _, want := range tc.dbContains {
				assert.Contains(t, dbSchema, want)
			}
			apiSchema := readFile(t, filepath.Join(servicesRoot, "notes-api", "src", "notes-api.schema.ts"))
			for _, want := range tc.apiContains {
				assert.Contains(t, apiSchema, want)
			}
			apiCfg := readFile(t, filepath.Join(servicesRoot, "notes-api", "schema.config.ts"))
			for _, want := range tc.apiCfgContains {
				assert.Contains(t, apiCfg, want)
			}

			if tc.hasSite {
				siteDir := filepath.Join(servicesRoot, "notes-web")
				matches, err := filepath.Glob(filepath.Join(siteDir, "src", "*.schema.ts"))
				require.NoError(t, err)
				assert.Empty(t, matches, "Site service has no schema file")
				siteCfg := readFile(t, filepath.Join(siteDir, "schema.config.ts"))
				assert.Contains(t, siteCfg, `import { NotesApi } from "@notes/notes-api";`)
				assert.Contains(t, siteCfg, "kind: SchemaKind.Site,")
				assert.Contains(t, siteCfg, "calls: [NotesApi],")
				assert.Equal(t, "export * from \"./service.generated\";\n", readFile(t, filepath.Join(siteDir, "src", "index.ts")))
			}

			// Snapshot generated sentinels before running check so we can assert
			// check leaves them byte-identical.
			sentinelsBefore := map[string]string{}
			for _, svc := range tc.services {
				sentinelsBefore[svc] = readFile(t, filepath.Join(servicesRoot, svc, "src", "service.generated.ts"))
			}

			// Verify with the real `superschematic check` command.
			report := runCheckJSON(t)
			assert.True(t, report.OK)
			assert.Zero(t, report.Errors, "diagnostics: %+v", report.Diagnostics)
			assert.Zero(t, report.Warnings, "diagnostics: %+v", report.Diagnostics)
			assert.ElementsMatch(t, tc.services, report.Checked)
			for _, svc := range tc.services {
				assert.Equal(t, sentinelsBefore[svc], readFile(t, filepath.Join(servicesRoot, svc, "src", "service.generated.ts")),
					"sentinel for %s should match what check produces", svc)
			}

			// Verify the whole initialized tree builds cleanly into the default
			// output root (which also scaffolds web/<prefix>-web for full-stack),
			// and remains clean under check afterwards.
			buildOut, err := runCoreCmd(t, "build-all", servicesRoot, "--skip-format")
			require.NoError(t, err, buildOut)
			assert.Contains(t, buildOut, "built successfully")
			if tc.hasSite {
				assert.FileExists(t, filepath.Join(project, "web", "notes-web", "config.generated.ts"))
				postBuild := runCheckJSON(t)
				assert.True(t, postBuild.OK)
				assert.Zero(t, postBuild.Errors, "post-build diagnostics: %+v", postBuild.Diagnostics)
				assert.Zero(t, postBuild.Warnings, "post-build diagnostics: %+v", postBuild.Diagnostics)
			}
		})
	}
}

// TestInitTemplateLanguages verifies --language go, typescript and rust across
// every scenario template, including full-stack (where a Rust API still emits a
// TypeScript SDK for the Site).
func TestInitTemplateLanguages(t *testing.T) {
	checkout := repoCheckout(t)

	templates := []string{"api-db", "api-auth", "api-worker", "full-stack"}
	languages := []string{"go", "typescript", "rust"}

	for _, tmpl := range templates {
		for _, lang := range languages {
			t.Run(tmpl+"/"+lang, func(t *testing.T) {
				project := filepath.Join(t.TempDir(), "notes")
				require.NoError(t, os.MkdirAll(project, 0o755))
				t.Chdir(project)

				out, err := runCoreCmd(t, "init", "--template", tmpl, "--language", lang, "--superschematic", checkout)
				require.NoError(t, err, out)

				report := runCheckJSON(t)
				assert.True(t, report.OK)
				assert.Zero(t, report.Errors, "diagnostics: %+v", report.Diagnostics)
				assert.Zero(t, report.Warnings, "diagnostics: %+v", report.Diagnostics)

				dist := t.TempDir()
				servicesRoot := filepath.Join(project, "schemas", "services")
				buildOut, err := runCoreCmd(t, "build-all", servicesRoot, "--out", dist, "--skip-format")
				require.NoError(t, err, buildOut)

				switch lang {
				case "go":
					assert.FileExists(t, filepath.Join(dist, "api", "notes-api", "go.mod"))
					assert.FileExists(t, filepath.Join(dist, "sdk", "go", "notes-api", "go.mod"))
					assert.FileExists(t, filepath.Join(dist, "sdk", "typescript", "notes-api", "package.json"))
				case "typescript":
					assert.FileExists(t, filepath.Join(dist, "api", "notes-api", "router.ts"))
					assert.FileExists(t, filepath.Join(dist, "sdk", "typescript", "notes-api", "package.json"))
					assert.FileExists(t, filepath.Join(dist, "types", "typescript", "notes-db", "package.json"))
				case "rust":
					assert.FileExists(t, filepath.Join(dist, "api", "notes-api", "Cargo.toml"))
					assert.FileExists(t, filepath.Join(dist, "sdk", "rust", "notes-api", "Cargo.toml"))
					assert.FileExists(t, filepath.Join(dist, "types", "rust", "notes-db", "Cargo.toml"))
					if tmpl == "full-stack" {
						assert.FileExists(t, filepath.Join(dist, "sdk", "typescript", "notes-api", "package.json"))
						assert.FileExists(t, filepath.Join(dist, "types", "typescript", "notes-db", "package.json"))
					}
				}
			})
		}
	}
}

// TestInitTemplateEmptyMatchesDefault verifies --template empty produces the
// exact same files and stdout as default `init`.
func TestInitTemplateEmptyMatchesDefault(t *testing.T) {
	checkout := repoCheckout(t)

	dirA := filepath.Join(t.TempDir(), "notes")
	require.NoError(t, os.MkdirAll(dirA, 0o755))
	t.Chdir(dirA)
	outDefault, err := runCoreCmd(t, "init", "--superschematic", checkout, "--go-module-root", "example.com/notes", "--npm-scope", "@notes")
	require.NoError(t, err, outDefault)

	dirB := filepath.Join(t.TempDir(), "notes")
	require.NoError(t, os.MkdirAll(dirB, 0o755))
	t.Chdir(dirB)
	outEmpty, err := runCoreCmd(t, "init", "--template", "empty", "--superschematic", checkout, "--go-module-root", "example.com/notes", "--npm-scope", "@notes")
	require.NoError(t, err, outEmpty)

	assert.Equal(t, outDefault, outEmpty)
	for _, rel := range []string{"superschematic.toml", "tsconfig.base.json", ".gitignore"} {
		assert.Equal(t,
			readFile(t, filepath.Join(dirA, "schemas", rel)),
			readFile(t, filepath.Join(dirB, "schemas", rel)),
		)
	}
	entries, err := os.ReadDir(filepath.Join(dirB, "schemas", "services"))
	require.NoError(t, err)
	assert.Empty(t, entries)
}

// TestInitTemplateRefusals verifies unknown templates, invalid languages,
// --language on empty, and pre-existing template files are refused without
// writing anything.
func TestInitTemplateRefusals(t *testing.T) {
	checkout := repoCheckout(t)

	t.Run("unknown template", func(t *testing.T) {
		t.Chdir(t.TempDir())
		_, err := runCoreCmd(t, "init", "--template", "bogus", "--superschematic", checkout)
		require.EqualError(t, err, `--template "bogus": want one of api-auth, api-db, api-worker, empty, full-stack`)
		assert.NoDirExists(t, "schemas")
	})

	t.Run("language on empty template", func(t *testing.T) {
		t.Chdir(t.TempDir())
		_, err := runCoreCmd(t, "init", "--language", "typescript", "--superschematic", checkout)
		require.EqualError(t, err, "--language applies only to a template with an API service, not empty")
		assert.NoDirExists(t, "schemas")

		_, err = runCoreCmd(t, "init", "--template", "empty", "--language", "go", "--superschematic", checkout)
		require.EqualError(t, err, "--language applies only to a template with an API service, not empty")
		assert.NoDirExists(t, "schemas")
	})

	t.Run("invalid language", func(t *testing.T) {
		t.Chdir(t.TempDir())
		_, err := runCoreCmd(t, "init", "--template", "api-db", "--language", "python", "--superschematic", checkout)
		require.EqualError(t, err, `--language "python": want go, typescript or rust`)
		assert.NoDirExists(t, "schemas")
	})

	t.Run("existing template service file", func(t *testing.T) {
		project := filepath.Join(t.TempDir(), "notes")
		require.NoError(t, os.MkdirAll(filepath.Join(project, "schemas", "services", "notes-db"), 0o755))
		existing := filepath.Join(project, "schemas", "services", "notes-db", "schema.config.ts")
		require.NoError(t, os.WriteFile(existing, []byte("// existing\n"), 0o644))
		t.Chdir(project)

		_, err := runCoreCmd(t, "init", "--template", "api-db", "--superschematic", checkout)
		require.EqualError(t, err, "init writes no file that exists, and ./schemas/services/notes-db/schema.config.ts exists; move it aside or write the schemas root elsewhere")
		assert.NoFileExists(t, filepath.Join(project, "schemas", "superschematic.toml"))
		assert.Equal(t, "// existing\n", readFile(t, existing))
	})
}

// TestInitTemplateCustomCoordinates verifies non-default --go-module-root,
// --npm-scope, project directory names and custom schemas-root paths propagate
// through every generated template file and build output.
func TestInitTemplateCustomCoordinates(t *testing.T) {
	checkout := repoCheckout(t)

	t.Run("custom scope, module root and schemas dir", func(t *testing.T) {
		project := filepath.Join(t.TempDir(), "Acme Portal")
		require.NoError(t, os.MkdirAll(project, 0o755))
		t.Chdir(project)

		out, err := runCoreCmd(t,
			"init", "./my-schemas",
			"--template", "full-stack",
			"--go-module-root", "git.corp.internal/platform/portal",
			"--npm-scope", "@corp-portal",
			"--superschematic", checkout,
		)
		require.NoError(t, err, out)

		schemasRoot := filepath.Join(project, "my-schemas")
		servicesRoot := filepath.Join(schemasRoot, "services")

		names, err := naming.Load(schemasRoot)
		require.NoError(t, err)
		assert.Equal(t, "git.corp.internal/platform/portal", names.GoModuleRoot)
		assert.Equal(t, "@corp-portal", names.NpmScope)

		assert.Contains(t, readFile(t, filepath.Join(schemasRoot, "tsconfig.base.json")), `"@corp-portal/*": ["./services/*/src/index.ts"]`)
		assert.JSONEq(t, `{"name": "@corp-portal/acme-portal-db", "private": true}`, readFile(t, filepath.Join(servicesRoot, "acme-portal-db", "package.json")))
		assert.JSONEq(t, `{"name": "@corp-portal/acme-portal-api", "private": true}`, readFile(t, filepath.Join(servicesRoot, "acme-portal-api", "package.json")))
		assert.JSONEq(t, `{"name": "@corp-portal/acme-portal-web", "private": true}`, readFile(t, filepath.Join(servicesRoot, "acme-portal-web", "package.json")))

		apiCfg := readFile(t, filepath.Join(servicesRoot, "acme-portal-api", "schema.config.ts"))
		assert.Contains(t, apiCfg, `import { AcmePortalDb } from "@corp-portal/acme-portal-db";`)
		assert.NotContains(t, apiCfg, "@schemas/")
		assert.NotContains(t, apiCfg, "example.com/")

		apiSchema := readFile(t, filepath.Join(servicesRoot, "acme-portal-api", "src", "acme-portal-api.schema.ts"))
		assert.Contains(t, apiSchema, `import { Item } from "@corp-portal/acme-portal-db";`)

		siteCfg := readFile(t, filepath.Join(servicesRoot, "acme-portal-web", "schema.config.ts"))
		assert.Contains(t, siteCfg, `import { AcmePortalApi } from "@corp-portal/acme-portal-api";`)

		report := runCheckJSON(t, servicesRoot)
		assert.True(t, report.OK)
		assert.Zero(t, report.Errors, "diagnostics: %+v", report.Diagnostics)
		assert.Zero(t, report.Warnings, "diagnostics: %+v", report.Diagnostics)

		dist := t.TempDir()
		buildOut, err := runCoreCmd(t, "build-all", servicesRoot, "--out", dist, "--skip-format")
		require.NoError(t, err, buildOut)
		assert.Contains(t, readFile(t, filepath.Join(dist, "types", "go", "acme-portal-db", "go.mod")), "module git.corp.internal/platform/portal/types/go/acme-portal-db")
		assert.Contains(t, readFile(t, filepath.Join(dist, "sdk", "typescript", "acme-portal-api", "package.json")), `"name": "@corp-portal/acme-portal-api-sdk"`)
	})

	t.Run("case-insensitive template name", func(t *testing.T) {
		project := filepath.Join(t.TempDir(), "notes")
		require.NoError(t, os.MkdirAll(project, 0o755))
		t.Chdir(project)

		out, err := runCoreCmd(t, "init", "--template", "API-AUTH", "--superschematic", checkout)
		require.NoError(t, err, out)
		assert.Contains(t, out, "(template api-auth):")
		report := runCheckJSON(t)
		assert.True(t, report.OK)
		assert.Zero(t, report.Errors)
		assert.Zero(t, report.Warnings)
	})

	t.Run("rust_crate_prefix in superschematic.toml propagates", func(t *testing.T) {
		project := filepath.Join(t.TempDir(), "portal")
		require.NoError(t, os.MkdirAll(project, 0o755))
		t.Chdir(project)

		out, err := runCoreCmd(t,
			"init",
			"--template", "api-db",
			"--language", "rust",
			"--go-module-root", "git.corp.internal/portal",
			"--npm-scope", "@corp",
			"--superschematic", checkout,
		)
		require.NoError(t, err, out)

		tomlPath := filepath.Join(project, "schemas", "superschematic.toml")
		tomlContent := readFile(t, tomlPath)
		require.NoError(t, os.WriteFile(tomlPath, []byte(`rust_crate_prefix = "corp-"`+"\n"+tomlContent), 0o644))

		dist := t.TempDir()
		servicesRoot := filepath.Join(project, "schemas", "services")
		buildOut, err := runCoreCmd(t, "build-all", servicesRoot, "--out", dist, "--skip-format")
		require.NoError(t, err, buildOut)
		assert.Contains(t, readFile(t, filepath.Join(dist, "api", "portal-api", "Cargo.toml")), `name = "corp-portal-api-api"`)
		assert.Contains(t, readFile(t, filepath.Join(dist, "types", "rust", "portal-db", "Cargo.toml")), `name = "corp-portal-db-types"`)
	})

	t.Run("numeric directory falls back to scope then app", func(t *testing.T) {
		// t.TempDir() ends in "001", which cannot start a service name.
		t.Chdir(t.TempDir())
		out, err := runCoreCmd(t, "init", "--template", "api-db", "--npm-scope", "@widget", "--go-module-root", "example.com/widget", "--superschematic", checkout)
		require.NoError(t, err, out)
		assert.DirExists(t, filepath.Join("schemas", "services", "widget-db"))
		assert.DirExists(t, filepath.Join("schemas", "services", "widget-api"))

		report := runCheckJSON(t)
		assert.True(t, report.OK)
		assert.Zero(t, report.Errors)
		assert.Zero(t, report.Warnings)

		// When both directory and scope start with digits, fall back to "app".
		t.Chdir(t.TempDir())
		out, err = runCoreCmd(t, "init", "--template", "api-db", "--npm-scope", "@42", "--go-module-root", "example.com/42", "--superschematic", checkout)
		require.NoError(t, err, out)
		assert.DirExists(t, filepath.Join("schemas", "services", "app-db"))
		assert.DirExists(t, filepath.Join("schemas", "services", "app-api"))

		report = runCheckJSON(t)
		assert.True(t, report.OK)
		assert.Zero(t, report.Errors)
		assert.Zero(t, report.Warnings)
	})
}
