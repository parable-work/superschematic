package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/imports"
)

// pingAPI is the schema file of an API with one operation.
func pingAPI(name, view string) string {
	return "name: " + name + `
kind: API
types:
  ` + view + `:
    name: ` + view + `
    role: APIView
    fields:
      - name: ok
        typeRef: { name: boolean }
        required: true
operationSets:
  - name: PingAPI
    operations:
      - name: ping
        typeRef: { name: ` + view + ` }
        required: true
        httpMethod: GET
        restPath: "` + name + `/ping"
        public: true
`
}

const goAPIOutputs = `outputs:
  types:
    go: { enabled: true }
  api:
    enabled: true
    language: GO
`

// importingRepo writes two repositories side by side and returns the
// services root of each. upstream holds up-db and up-api. consumer imports
// its schemas as [imports.upstream]: consumer-api calls up-api,
// report-api depends on up-db, other-api reads neither, and consumer-stack
// deploys consumer-api on the local target, where up-api runs elsewhere.
func importingRepo(t *testing.T) (consumer, upstream string) {
	t.Helper()
	root := t.TempDir()
	writeFiles(t, filepath.Join(root, "upstream", "schemas"), map[string]string{
		"superschematic.toml": "go_module_root = \"example.com/upstream/schemas\"\nnpm_scope = \"@upstream\"\n",
		"services/up-db/schema.config.yaml": `name: up-db
kind: DB
outputs:
  types:
    go: { enabled: true }
`,
		"services/up-db/src/items.schema.yaml": `name: up-db
kind: DB
scalars:
  Identity.UUID:
    name: Identity.UUID
    languagePrimitive: string
types:
  Item:
    name: Item
    role: DBTable
    fields:
      - name: id
        typeRef: { name: Identity.UUID }
        required: true
        key: true
`,
		"services/up-api/schema.config.yaml": `name: up-api
kind: API
outputs:
  types:
    go: { enabled: true }
  api:
    enabled: true
    language: GO
  sdk:
    go: { enabled: true }
`,
		"services/up-api/src/api.schema.yaml": pingAPI("up-api", "UpView"),
	})
	writeFiles(t, filepath.Join(root, "consumer", "schemas"), map[string]string{
		"superschematic.toml": `go_module_root = "example.com/consumer/schemas"
npm_scope = "@consumer"

[imports.upstream]
path = "../../upstream/schemas"
`,
		"services/consumer-api/schema.config.yaml": `name: consumer-api
kind: API
calls:
  - { name: up-api, kind: API, import: upstream }
` + goAPIOutputs,
		"services/consumer-api/src/api.schema.yaml": pingAPI("consumer-api", "PingView"),
		"services/report-api/schema.config.yaml": `name: report-api
kind: API
dependencies:
  - { name: up-db, kind: DB, import: upstream }
` + goAPIOutputs,
		"services/report-api/src/api.schema.yaml": pingAPI("report-api", "ReportView"),
		"services/other-api/schema.config.yaml":   "name: other-api\nkind: API\n" + goAPIOutputs,
		"services/other-api/src/api.schema.yaml":  pingAPI("other-api", "OtherView"),
		"services/consumer-stack/schema.config.yaml": `name: consumer-stack
kind: Stack
outputs: {}
`,
		"services/consumer-stack/src/stack.schema.yaml": `name: consumer-stack
kind: Stack
types:
  App:
    name: App
    role: EmbeddedStruct
    stack:
      deploy:
        - { name: consumer-api, kind: API }
  Dev:
    name: Dev
    role: EmbeddedStruct
    environment:
      target: local
      uses:
        upstream:
          url: "http://127.0.0.1:9000"
          services:
            - { name: up-api, kind: API, import: upstream }
`,
	})
	return filepath.Join(root, "consumer", "schemas", "services"), filepath.Join(root, "upstream", "schemas", "services")
}

// TestCheckReadsImportedServices: a service that calls an imported API, one
// that depends on an imported DB and a stack that binds the API check as
// they build, and the check writes what a build of the import writes and
// nothing under the output root.
func TestCheckReadsImportedServices(t *testing.T) {
	services, _ := importingRepo(t)
	report, err := checkJSON(t, services)
	require.NoError(t, err, "%+v", report.Diagnostics)
	assert.Equal(t, map[string]string{"consumer-api": "ok", "report-api": "ok", "other-api": "ok", "consumer-stack": "ok"}, serviceStatuses(report))
	schemasRoot := filepath.Dir(services)
	assert.NoDirExists(t, filepath.Join(schemasRoot, "dist"))
	assert.NoFileExists(t, filepath.Join(schemasRoot, imports.LockFileName))
	written := func() []map[string]string {
		return []map[string]string{treeOf(t, filepath.Join(schemasRoot, ".superschematic")), treeOf(t, services)}
	}
	checked := written()
	runCLI(t, "build-all", services, "--out", t.TempDir())
	assert.Equal(t, written(), checked, "a check writes the files of an import a build writes")

	report, err = checkJSON(t, filepath.Join(services, "consumer-api"))
	require.NoError(t, err, "%+v", report.Diagnostics)

	// What the consumer names and the import does not hold is an error of
	// the consumer's, as it is a build's.
	config := filepath.Join(services, "consumer-api", "schema.config.yaml")
	require.NoError(t, os.WriteFile(config, bytes.Replace(mustRead(t, config), []byte("up-api"), []byte("no-api"), 1), 0o644))
	report, err = checkJSON(t, services)
	require.Error(t, err)
	require.NotEmpty(t, report.Diagnostics)
	assert.Equal(t, `imported service upstream:no-api not found in import "upstream"`, report.Diagnostics[0].Message)
	assert.Equal(t, "ok", serviceStatuses(report)["report-api"])
	_, _, err = runCommand(t, "build-all", services, "--out", t.TempDir())
	assert.ErrorContains(t, err, report.Diagnostics[0].Message)
}

// edited replaces the first old in the file at path, which holds it.
func edited(t *testing.T, path, old, text string) {
	t.Helper()
	content := mustRead(t, path)
	require.Contains(t, string(content), old)
	require.NoError(t, os.WriteFile(path, bytes.Replace(content, []byte(old), []byte(text), 1), 0o644))
}

// secondImport adds the import second to the consumer of importingRepo, a
// copy of its upstream.
func secondImport(t *testing.T, services, upstream string) {
	t.Helper()
	schemas := filepath.Dir(upstream)
	copyDir(t, schemas, filepath.Join(filepath.Dir(filepath.Dir(schemas)), "second", "schemas"))
	edited(t, filepath.Join(filepath.Dir(services), "superschematic.toml"), "[imports.upstream]", "[imports.second]\npath = \"../../second/schemas\"\n\n[imports.upstream]")
}

// dependOnDB has the up-api of importingRepo depend on the up-db beside it,
// and the consumer depend on neither but through it.
func dependOnDB(t *testing.T, services, upstream string) {
	t.Helper()
	edited(t, filepath.Join(upstream, "up-api", "schema.config.yaml"), "kind: API\n", "kind: API\ndependencies:\n  - { name: up-db, kind: DB }\n")
	require.NoError(t, os.RemoveAll(filepath.Join(services, "report-api")))
}

// TestCheckRefusesTheImportedClientsABuildRefuses: what ends build-all
// before or while it generates for a service that names one of an import is
// an error on that service's config, and the other services are checked. What
// a build takes, a check does.
func TestCheckRefusesTheImportedClientsABuildRefuses(t *testing.T) {
	config := func(services, service string) string { return filepath.Join(services, service, "schema.config.yaml") }
	store := func(key, language string) func(*testing.T, string, string) {
		return func(t *testing.T, services, _ string) {
			path := config(services, "other-api")
			edited(t, path, "kind: API\n", "kind: API\n"+key+"\n")
			if language != "" {
				edited(t, path, "go: { enabled: true }", strings.ToLower(language)+": { enabled: true }")
				edited(t, path, "language: GO", "language: "+language)
			}
		}
	}
	for _, tc := range []struct {
		name string
		edit func(t *testing.T, services, upstream string)
		// refused are the messages by service, none for a tree build-all takes.
		refused map[string]string
		// builds is the service whose message build-all ends with.
		builds string
	}{
		{"two imports export it", func(t *testing.T, services, upstream string) {
			secondImport(t, services, upstream)
			edited(t, config(services, "report-api"), "dependencies:\n  - { name: up-db, kind: DB, import: upstream }", "calls:\n  - { name: up-api, kind: API, import: second }")
		}, map[string]string{
			"report-api":   `imported service "up-api" is referenced from both "upstream" and "second"`,
			"consumer-api": `generator: load up-api, which consumer-api calls: service "up-api" is exported by multiple imports ([second upstream]); qualify the reference with its import alias`,
		}, "report-api"},
		{"a dependency of it has the name of a service", func(t *testing.T, services, upstream string) {
			dependOnDB(t, services, upstream)
			copyDir(t, filepath.Join(upstream, "up-db"), filepath.Join(services, "up-db"))
			edited(t, config(services, "other-api"), "kind: API\n", "kind: API\ncalls:\n  - { name: up-api, kind: API, import: upstream }\n")
		}, map[string]string{
			"consumer-api": `imported service upstream:up-db collides with local service "up-db"`,
			"other-api":    `imported service upstream:up-db collides with local service "up-db"`,
		}, "consumer-api"},
		{"memory store", store("memoryStores:\n  - { name: up-none, kind: MemoryStore, import: upstream }", ""),
			map[string]string{"other-api": "generator: load up-none, a memory store other-api lists: schema service up-none not found"}, "other-api"},
		{"rate limit store", store("rateLimitStore: { name: up-none, kind: MemoryStore, import: upstream }", ""),
			map[string]string{"other-api": "generator: load up-none, a memory store other-api lists: schema service up-none not found"}, "other-api"},
		{"memory store of a TypeScript server", store("memoryStores:\n  - { name: up-none, kind: MemoryStore, import: upstream }", "TYPESCRIPT"), nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			services, upstream := importingRepo(t)
			require.NoError(t, os.RemoveAll(filepath.Join(services, "consumer-stack")))
			tc.edit(t, services, upstream)
			report, err := checkJSON(t, services)
			found := map[string]string{}
			for _, d := range report.Diagnostics {
				assert.Equal(t, config(services, d.Service), d.File)
				found[d.Service] = d.Message
			}
			_, _, buildErr := runCommand(t, "build-all", services, "--out", t.TempDir())
			if tc.refused == nil {
				require.NoError(t, buildErr)
				require.NoError(t, err, "%+v", report.Diagnostics)
				return
			}
			require.Error(t, err)
			assert.Equal(t, tc.refused, found)
			assert.ErrorContains(t, buildErr, tc.refused[tc.builds])
			for service, status := range serviceStatuses(report) {
				want := "ok"
				if tc.refused[service] != "" {
					want = "error"
				}
				assert.Equal(t, want, status, service)
			}

			// A check of one service refuses what its build --with-deps does.
			for service := range tc.refused {
				_, err := checkJSON(t, filepath.Join(services, service))
				_, _, buildErr := runCommand(t, "build", "--with-deps", filepath.Join(services, service), "--out", t.TempDir())
				assert.Equal(t, buildErr == nil, err == nil, "%s: check %v, build %v", service, err, buildErr)
			}
		})
	}
}

// TestCheckReportsAnImportThatDoesNotResolve: an import that does not
// resolve is one finding, on the naming file; the services that read it are
// blocked by it and the others are checked. One no service reads is not
// resolved, as no build resolves it.
func TestCheckReportsAnImportThatDoesNotResolve(t *testing.T) {
	services, upstream := importingRepo(t)
	require.NoError(t, os.RemoveAll(filepath.Dir(filepath.Dir(upstream))))
	other := filepath.Join(services, "other-api", "src", "api.schema.yaml")
	require.NoError(t, os.WriteFile(other, bytes.Replace(mustRead(t, other), []byte("name: boolean"), []byte("name: NoSuchType"), 1), 0o644))

	report, err := checkJSON(t, services)
	require.Error(t, err)
	assert.Equal(t, map[string]string{"consumer-api": "blocked", "report-api": "blocked", "other-api": "error", "consumer-stack": "blocked"}, serviceStatuses(report))
	require.Len(t, report.Diagnostics, 2, "%+v", report.Diagnostics)
	assert.Equal(t, filepath.Join(filepath.Dir(services), "superschematic.toml"), report.Diagnostics[0].File)
	assert.Contains(t, report.Diagnostics[0].Message, `import "upstream": path ../../upstream/schemas: `)
	assert.Equal(t, "other-api", report.Diagnostics[1].Service)
	for _, service := range report.Services {
		if service.Name == "consumer-api" {
			assert.Equal(t, []string{"imports.upstream"}, service.BlockedBy)
		}
	}

	// A check of one service says nothing of an import that neither it nor
	// what it depends on reads.
	report, err = checkJSON(t, filepath.Join(services, "consumer-stack"))
	require.Error(t, err)
	assert.Equal(t, map[string]string{"consumer-stack": "blocked"}, serviceStatuses(report))
	assert.Len(t, report.Diagnostics, 1, "%+v", report.Diagnostics)
	report, err = checkJSON(t, filepath.Join(services, "other-api"))
	require.Error(t, err)
	require.Len(t, report.Diagnostics, 1, "%+v", report.Diagnostics)
	assert.Equal(t, "other-api", report.Diagnostics[0].Service)

	// A build-all refuses this tree too, and takes the one whose services
	// do not read the import.
	_, _, err = runCommand(t, "build-all", services, "--out", t.TempDir())
	assert.ErrorContains(t, err, `import "upstream"`)
	for _, name := range []string{"consumer-api", "report-api", "consumer-stack"} {
		require.NoError(t, os.RemoveAll(filepath.Join(services, name)))
	}
	require.NoError(t, os.WriteFile(other, []byte(pingAPI("other-api", "OtherView")), 0o644))
	report, err = checkJSON(t, services)
	require.NoError(t, err, "%+v", report.Diagnostics)
	assert.Empty(t, report.Diagnostics)
}

// TestCheckStandsInForAConfigThatReadsAnUnresolvedImport: a TypeScript
// config that names a service of an import does not read before the import
// resolves. Its service is blocked by the import, one that calls it by it, and
// the others are checked; what an earlier resolution wrote of the import
// stays.
func TestCheckStandsInForAConfigThatReadsAnUnresolvedImport(t *testing.T) {
	services, upstream := importingRepo(t)
	schemasRoot := filepath.Dir(services)
	repoRoot, err := filepath.Abs("..")
	require.NoError(t, err)
	base := strings.ReplaceAll(string(mustRead(t, filepath.Join(stackFixtures, "tsconfig.base.json"))), "../../../../", filepath.ToSlash(repoRoot)+"/")
	base = strings.Replace(base, `"@schemas/*"`, `"@upstream/*": ["./.superschematic/imports/upstream/services/*/src/index.ts"],
      "@schemas/*"`, 1)
	writeFiles(t, schemasRoot, map[string]string{
		"tsconfig.base.json":            base,
		"services/ts-api/tsconfig.json": `{"extends": "../../tsconfig.base.json", "include": ["schema.config.ts", "src/**/*.ts"]}`,
		"services/ts-api/src/view.schema.ts": `import { HttpMethod, rest } from "@superschematic/api";

export abstract class TsView {
  id: string;
}

export class TsQueries {
  @rest(HttpMethod.GET, "ts/{id}")
  getTs(id: string): TsView {
    throw new Error("schema declaration only");
  }
}
`,
		"services/ts-api/schema.config.ts": `import { defineConfig, SchemaKind, TargetLanguage } from "@superschematic/schema-config";
import { UpApi } from "@upstream/up-api";

export default defineConfig({
  name: "ts-api",
  kind: SchemaKind.API,
  calls: [UpApi],
  outputs: { types: { [TargetLanguage.Go]: { enabled: true } }, api: { enabled: true, language: "GO" }, sdk: { [TargetLanguage.Go]: { enabled: true } } }
});
`,
		"services/caller-api/schema.config.yaml":  "name: caller-api\nkind: API\ncalls:\n  - { name: ts-api, kind: API }\n" + goAPIOutputs,
		"services/caller-api/src/api.schema.yaml": pingAPI("caller-api", "CallerView"),
	})
	away := filepath.Join(t.TempDir(), "upstream")
	require.NoError(t, os.Rename(filepath.Dir(upstream), away))
	blocked := map[string]string{
		"consumer-api": "blocked", "report-api": "blocked", "consumer-stack": "blocked", "ts-api": "blocked", "caller-api": "blocked", "other-api": "ok",
	}
	report, err := checkJSON(t, services)
	require.Error(t, err)
	assert.Equal(t, blocked, serviceStatuses(report))
	assert.Len(t, report.Diagnostics, 1, "%+v", report.Diagnostics)
	assert.NoFileExists(t, imports.ImportsTSConfigPath(schemasRoot))
	for _, service := range report.Services {
		if service.Name == "caller-api" {
			assert.Equal(t, []string{"ts-api"}, service.BlockedBy, "whose outputs are not known")
		}
	}

	// Its handle alone has a build and a check resolve the import.
	require.NoError(t, os.Rename(away, filepath.Dir(upstream)))
	aside := t.TempDir()
	for _, name := range []string{"consumer-api", "report-api", "consumer-stack"} {
		require.NoError(t, os.Rename(filepath.Join(services, name), filepath.Join(aside, name)))
	}
	runCLI(t, "build-all", services, "--out", t.TempDir())
	require.NoError(t, os.RemoveAll(filepath.Join(schemasRoot, ".superschematic")))
	report, err = checkJSON(t, services)
	require.NoError(t, err, "%+v", report.Diagnostics)
	for _, name := range []string{"consumer-api", "report-api", "consumer-stack"} {
		require.NoError(t, os.Rename(filepath.Join(aside, name), filepath.Join(services, name)))
	}
	written := treeOf(t, filepath.Join(schemasRoot, ".superschematic"))
	require.NoError(t, os.Rename(filepath.Dir(upstream), away))
	report, err = checkJSON(t, services)
	require.Error(t, err)
	blocked["caller-api"] = "ok" // ts-api's config reads what is there of the import
	assert.Equal(t, blocked, serviceStatuses(report))
	assert.Equal(t, written, treeOf(t, filepath.Join(schemasRoot, ".superschematic")))
}

// TestCheckWatchResolvesAnImportWhenItChanges: check --watch reads an
// import once, and again when a file of it, the naming file or the lock
// changes; an edit to a schema, or to a config, resolves nothing.
func TestCheckWatchResolvesAnImportWhenItChanges(t *testing.T) {
	services, upstream := importingRepo(t)
	schemasRoot := filepath.Dir(services)
	ctx, cancel := context.WithCancel(context.Background())
	out := &lockedBuffer{}
	root := New(Config{})
	root.SetOut(out)
	root.SetErr(new(bytes.Buffer))
	root.SetArgs([]string{"check", "--watch", "--json", "--interval", "20ms", services})
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	next := watchReports(t, out)
	first := next()
	require.True(t, first.OK, "%+v", first.Diagnostics)

	// Every resolution writes the file that maps the import's scope.
	var last time.Time
	resolved := func() bool {
		t.Helper()
		info, err := os.Stat(imports.ImportsTSConfigPath(schemasRoot))
		require.NoError(t, err)
		before := last
		last = info.ModTime()
		return !last.Equal(before)
	}
	require.True(t, resolved())
	edit := func(path, old, text string) checkReport {
		t.Helper()
		writeByRename(t, path, bytes.Replace(mustRead(t, path), []byte(old), []byte(text), 1))
		report := next()
		assert.Equal(t, []string{path}, report.Changed)
		return report
	}

	assert.True(t, edit(filepath.Join(services, "consumer-api", "src", "api.schema.yaml"), "PingAPI", "PongAPI").OK)
	assert.False(t, resolved(), "an edit to a schema")
	assert.True(t, edit(filepath.Join(services, "other-api", "schema.config.yaml"), "kind: API", "kind: API # edited").OK)
	assert.False(t, resolved(), "an edit to a config")

	upAPI, away := filepath.Join(upstream, "up-api"), filepath.Join(t.TempDir(), "up-api")
	files := []string{filepath.Join(upAPI, "schema.config.yaml"), filepath.Join(upAPI, "src", "api.schema.yaml")}
	require.NoError(t, os.Rename(upAPI, away))
	gone := next()
	assert.Equal(t, files, gone.Changed)
	assert.True(t, resolved(), "an edit to the import")
	assert.Equal(t, "error", serviceStatuses(gone)["consumer-api"])
	assert.Equal(t, "ok", serviceStatuses(gone)["report-api"])
	require.NoError(t, os.Rename(away, upAPI))
	back := next()
	assert.Equal(t, files, back.Changed)
	assert.True(t, back.OK, "%+v", back.Diagnostics)

	// An import that does not resolve is one finding, until it does.
	broken := edit(files[1], "typeRef: { name: boolean }", "typeRef: { name: NoSuchType }")
	assert.Equal(t, map[string]string{"consumer-api": "blocked", "report-api": "blocked", "other-api": "ok", "consumer-stack": "blocked"}, serviceStatuses(broken))
	assert.Len(t, broken.Diagnostics, 1)
	assert.Len(t, edit(filepath.Join(services, "other-api", "src", "api.schema.yaml"), "PingAPI", "PongAPI").Diagnostics, 1)
	assert.True(t, edit(files[1], "NoSuchType", "boolean").OK)

	_ = resolved()
	assert.True(t, edit(filepath.Join(schemasRoot, "superschematic.toml"), "@consumer", "@customer").OK)
	assert.True(t, resolved(), "an edit to the naming file")
	runCLI(t, "import", "sync", schemasRoot)
	locked := next()
	assert.True(t, locked.OK)
	assert.Equal(t, []string{filepath.Join(schemasRoot, imports.LockFileName)}, locked.Changed)
	lock := filepath.Join(schemasRoot, imports.LockFileName)
	assert.False(t, edit(lock, `"contentSha256": "sha256:`, `"contentSha256": "sha256:0`).OK, "a lock that holds another digest")
}
