package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/buildcache"
	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/sentinel"
	"github.com/parable-work/superschematic/registry"
)

// runSaving runs a command and calls save once it prints text.
func runSaving(t *testing.T, text string, save func(), args ...string) string {
	t.Helper()
	out := new(bytes.Buffer)
	then := &whenPrinted{Writer: out, text: text, then: save}
	root := New(Config{})
	root.SetOut(then)
	root.SetErr(new(bytes.Buffer))
	root.SetArgs(args)
	require.NoError(t, root.Execute(), out.String())
	require.Nil(t, then.then, "the command did not print %q:\n%s", text, out)
	return out.String()
}

// cacheEntries lists the entries a cache root holds of a service.
func cacheEntries(t *testing.T, cacheRoot, service string) []string {
	t.Helper()
	entries, err := filepath.Glob(filepath.Join(cacheRoot, "schemas", service, "*"))
	require.NoError(t, err)
	return entries
}

// TestBuildAllStampsNoEditSavedBetweenStages: a schema saved once its
// service's base outputs are generated is not in them. Neither the service
// nor one whose key covers it gets a stamp or a cache entry, the others do,
// and the next build generates the two.
func TestBuildAllStampsNoEditSavedBetweenStages(t *testing.T) {
	_, services := prepareDepsServicesRoot(t)
	out, cacheRoot := t.TempDir(), t.TempDir()
	args := []string{"build-all", services, "--out", out, "--cache", "--cache-root", cacheRoot}
	schema := filepath.Join(services, "deps-catalog", "src", "catalog.schema.yaml")
	log := runSaving(t, "Base stage complete", func() {
		require.NoError(t, os.WriteFile(schema, append(mustRead(t, schema), "# saved\n"...), 0o644))
	}, args...)
	for _, service := range []string{"deps-catalog", "deps-orders"} {
		assert.Contains(t, log, "  OK: "+service+" (built, not cached or stamped: "+diagnosticPath(schema)+" changed while it built)\n")
		assert.Empty(t, buildcache.ReadStamp(out, service), service)
		assert.Empty(t, cacheEntries(t, cacheRoot, service), service)
	}
	assert.Contains(t, log, "  OK: deps-db (built, cached)\n")
	assert.NotEmpty(t, buildcache.ReadStamp(out, "deps-db"))

	log = runCLI(t, args...)
	assert.Contains(t, log, "  OK: deps-catalog (built, cached)\n")
	assert.Contains(t, log, "  OK: deps-orders (built, cached)\n")
	assert.Contains(t, log, "  OK: deps-db (up to date)\n")
	assert.NotContains(t, runCLI(t, args...), "(built")
}

// TestBuildTellsItsOwnFilesFromAnEdit: what a build writes beside a
// service's sources, its projections.lock and its sentinel and the line for
// it in its index, leaves its stamp, and a file saved meanwhile leaves
// neither stamp nor cache entry, whichever file it is and whatever the build
// writes.
func TestBuildTellsItsOwnFilesFromAnEdit(t *testing.T) {
	const service = "fixture-queries-db"
	for _, args := range [][]string{
		{"build", "--with-deps"},
		{"build-all", "--cache"},
	} {
		t.Run(args[0], func(t *testing.T) {
			dir := prepareQueriesService(t)
			schemas := filepath.Dir(filepath.Dir(dir))
			cacheRoot := t.TempDir()
			target := filepath.Dir(dir)
			if args[0] == "build" {
				target = dir
			} else {
				args = append(args, "--cache-root", cacheRoot)
			}
			args = append(args, target)
			stamp := func() string { return buildcache.ReadStamp(filepath.Join(schemas, "dist"), service) }

			notes := filepath.Join(dir, "NOTES.md")
			log := runSaving(t, "Loaded schema "+service, func() {
				require.NoError(t, os.WriteFile(notes, []byte("saved\n"), 0o644))
			}, args...)
			assert.Contains(t, log, diagnosticPath(notes)+" changed while it built)\n")
			assert.Empty(t, stamp())
			assert.Empty(t, cacheEntries(t, cacheRoot, service))

			for _, rel := range []string{generator.ProjectionsLockFile, "src/service.generated.ts"} {
				require.NoError(t, os.Remove(filepath.Join(dir, filepath.FromSlash(rel))))
			}
			index := filepath.Join(dir, "src", "index.ts")
			require.NoError(t, os.WriteFile(index, bytes.Replace(mustRead(t, index), []byte("export * from \"./service.generated\";\n"), nil, 1), 0o644))
			assert.Contains(t, runCLI(t, args...), "  OK: "+service+" (built")
			assert.FileExists(t, filepath.Join(dir, generator.ProjectionsLockFile))
			assert.NotEmpty(t, stamp())
			assert.Contains(t, runCLI(t, args...), "  OK: "+service+" (up to date")
		})
	}
}

// writeReader adds a General service named name that depends on dependency,
// with a document that reads what sidecarReader imports.
func writeReader(t *testing.T, servicesRoot, name, dependency string) {
	t.Helper()
	dependencies := ""
	if dependency != "" {
		dependencies = `"dependencies": [{"name": "` + dependency + `", "kind": "DB"}], `
	}
	writeFiles(t, servicesRoot, map[string]string{
		name + "/schema.config.json":       `{"name": "` + name + `", "kind": "General", ` + dependencies + `"outputs": {"types": {"go": {"enabled": true}}}}`,
		name + "/src/widget.schema.json":   `{"name": "Widget", "role": "EmbeddedStruct", "fields": [{"name": "id", "typeRef": {"name": "string"}}]}`,
		name + "/" + sidecarReaderDocument: "replicas: 2\n",
	})
}

const sidecarReaderDocument = "manifest.yaml"

// sidecarReader is an extension whose document imports one file.
type sidecarReader struct{ imports string }

func (sidecarReader) Name() string { return "sidecarreader" }

func (s sidecarReader) Register(r *registry.Registry) error {
	return r.RegisterDocument(registry.DocumentSpec{
		Name: "manifest", Extension: s.Name(), File: sidecarReaderDocument,
		Loader: func(_ context.Context, c registry.LoadContext) (json.RawMessage, []string, error) {
			doc, err := c.DecodeData(sidecarReaderDocument, nil)
			return doc, []string{s.imports}, err
		},
	})
}

// prepareMigrations is prepareQueriesService with the projection's migrations
// written beside a hand-written one, whose path it returns too.
func prepareMigrations(t *testing.T) (dir, handWritten string) {
	t.Helper()
	dir = prepareQueriesService(t)
	config := filepath.Join(dir, "schema.config.ts")
	text := strings.Replace(string(mustRead(t, config)), "outputs: {", "outputs: {\n    sql: { migrationsDir: \"migrations\" },", 1)
	require.Contains(t, text, "migrationsDir")
	require.NoError(t, os.WriteFile(config, []byte(text), 0o644))
	writeFiles(t, dir, map[string]string{"migrations/20260101000000_init.up.sql": "SELECT 1;\n"})
	return dir, filepath.Join(dir, "migrations", "20260101000000_init.up.sql")
}

// TestBuildStampsTheMigrationsItWrites: a build that writes a projection's
// migrations into the service's own directory leaves that service and one
// that depends on it stamped and cached, and the next finds both up to date.
func TestBuildStampsTheMigrationsItWrites(t *testing.T) {
	dir, _ := prepareMigrations(t)
	services := filepath.Dir(dir)
	writeReader(t, services, "reader", filepath.Base(dir))

	args := []string{"build-all", services, "--cache", "--cache-root", t.TempDir()}
	log := runCLI(t, args...)
	for _, service := range []string{"fixture-queries-db", "reader"} {
		assert.Contains(t, log, "  OK: "+service+" (built, cached)\n")
	}
	pair, err := filepath.Glob(filepath.Join(dir, "migrations", "*_projection.*.sql"))
	require.NoError(t, err)
	require.Len(t, pair, 2)
	log = runCLI(t, args...)
	for _, service := range []string{"fixture-queries-db", "reader"} {
		assert.Contains(t, log, "  OK: "+service+" (up to date)\n")
	}

	// A build that writes the pair again, as it is, leaves the files alone.
	old := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, path := range pair {
		require.NoError(t, os.Chtimes(path, old, old))
	}
	args = []string{"build", "--with-deps", filepath.Join(services, "reader"), "--out", t.TempDir()}
	assert.Contains(t, runCLI(t, args...), "  OK: reader (built)\n")
	assert.Contains(t, runCLI(t, args...), "  OK: reader (up to date)\n")
	for _, path := range pair {
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, old, info.ModTime(), path)
	}
}

// TestBuildStampsNoMigrationSavedAsItBuilds: a migration saved in the
// directory the build writes a projection's into is an edit: a hand-written
// one, and one the build wrote before.
func TestBuildStampsNoMigrationSavedAsItBuilds(t *testing.T) {
	for _, written := range []bool{false, true} {
		t.Run(map[bool]string{false: "hand-written", true: "written by the build"}[written], func(t *testing.T) {
			dir, saved := prepareMigrations(t)
			if written {
				saved = filepath.Join(dir, "migrations", "20261027000000_line_list_projection.up.sql")
			}
			cacheRoot := t.TempDir()
			log := runSaving(t, "view migration(s) in ", func() {
				require.NoError(t, os.WriteFile(saved, append(mustRead(t, saved), "-- saved\n"...), 0o644))
			}, "build-all", filepath.Dir(dir), "--cache", "--cache-root", cacheRoot)
			assert.Contains(t, log, "(built, not cached or stamped: "+diagnosticPath(saved)+" changed while it built)\n")
			assert.Empty(t, cacheEntries(t, cacheRoot, filepath.Base(dir)))
		})
	}
}

// TestBuildStampsTheScaffoldsItWrites: the route scaffolds a build creates in
// a service's own directory leave the service, and one that calls it, stamped
// and cached. One an editor saves meanwhile does not.
func TestBuildStampsTheScaffoldsItWrites(t *testing.T) {
	runtime, err := filepath.Abs("../runtime/http/rust")
	require.NoError(t, err)
	prepare := func(t *testing.T) string {
		repoRoot, services := prepareDepsServicesRoot(t)
		config := filepath.Join(services, "deps-orders", "schema.config.yaml")
		text := strings.Replace(string(mustRead(t, config)), "api: { enabled: true }", "api: { enabled: true, scaffoldsOutputDir: impl }", 1)
		require.Contains(t, text, "scaffoldsOutputDir")
		require.NoError(t, os.WriteFile(config, []byte(text), 0o644))
		rel, err := filepath.Rel(repoRoot, runtime)
		require.NoError(t, err)
		outputs := func(language string) string {
			return "outputs:\n  types:\n    " + strings.ToLower(language) + ": { enabled: true }\n  api: { enabled: true, language: " + language + ", scaffoldsOutputDir: impl }\n"
		}
		writeFiles(t, filepath.Dir(services), map[string]string{
			"superschematic.toml":                 "[paths]\nhttp_runtime_rust = \"" + filepath.ToSlash(rel) + "\"\n",
			"services/ts-api/schema.config.yaml":  "name: ts-api\nkind: API\n" + outputs("TYPESCRIPT"),
			"services/ts-api/src/api.schema.yaml": pingAPI("ts-api", "PingView"),
			"services/rs-api/schema.config.yaml":  "name: rs-api\nkind: API\n" + outputs("RUST"),
			"services/rs-api/src/api.schema.yaml": pingAPI("rs-api", "PingView"),
		})
		return services
	}
	t.Run("untouched", func(t *testing.T) {
		services := prepare(t)
		args := []string{"build-all", services, "--out", t.TempDir(), "--cache", "--cache-root", t.TempDir()}
		log := runCLI(t, args...)
		for _, service := range []string{"deps-orders", "ts-api", "rs-api"} {
			assert.FileExists(t, filepath.Join(services, service, "impl", "README.md"))
			assert.Contains(t, log, "  OK: "+service+" (built, cached)\n")
		}
		assert.Contains(t, log, "  OK: deps-catalog (built, cached)\n")
		assert.NotContains(t, runCLI(t, args...), "(built")
	})
	t.Run("edited", func(t *testing.T) {
		services := prepare(t)
		args := []string{"build-all", services, "--out", t.TempDir(), "--cache", "--cache-root", t.TempDir()}
		readme := filepath.Join(services, "deps-orders", "impl", "README.md")
		log := runSaving(t, "api scaffolds: ", func() {
			require.FileExists(t, readme)
			require.NoError(t, os.WriteFile(readme, []byte("mine\n"), 0o644))
		}, args...)
		for _, service := range []string{"deps-orders", "deps-catalog"} {
			assert.Contains(t, log, "  OK: "+service+" (built, not cached or stamped: "+diagnosticPath(readme)+" changed while it built)\n")
		}
		assert.Contains(t, log, "  OK: ts-api (built, cached)\n")
		assert.Contains(t, runCLI(t, args...), "  OK: deps-orders (built, cached)\n")
		assert.NotContains(t, runCLI(t, args...), "(built")
	})
}

// TestBuildStampsTheImplementationsItScaffolds: implementations and a site
// whose [implementation_paths] templates place them in their service's own
// directory leave the service stamped and cached by the build that creates
// them.
func TestBuildStampsTheImplementationsItScaffolds(t *testing.T) {
	repoRoot := t.TempDir()
	services := filepath.Join(repoRoot, "schemas", "services")
	runtime, err := filepath.Abs("../runtime/http/rust")
	require.NoError(t, err)
	rel, err := filepath.Rel(repoRoot, runtime)
	require.NoError(t, err)
	outputs := func(language string) string {
		return "outputs:\n  types:\n    " + strings.ToLower(language) + ": { enabled: true }\n  api: { enabled: true, language: " + language + " }\n"
	}
	writeFiles(t, filepath.Dir(services), map[string]string{
		"superschematic.toml": "[paths]\nhttp_runtime_rust = \"" + filepath.ToSlash(rel) + "\"\n" +
			"[implementation_paths]\ngo = \"schemas/services/{service}/server\"\ntypescript = \"schemas/services/{service}/server\"\n" +
			"rust = \"schemas/services/{service}/server\"\nsite = \"schemas/services/{service}/site\"\n",
		"services/go-api/schema.config.yaml":  "name: go-api\nkind: API\n" + outputs("GO"),
		"services/go-api/src/api.schema.yaml": pingAPI("go-api", "PingView"),
		"services/ts-api/schema.config.yaml":  "name: ts-api\nkind: API\n" + outputs("TYPESCRIPT"),
		"services/ts-api/src/api.schema.yaml": pingAPI("ts-api", "PingView"),
		"services/rs-api/schema.config.yaml":  "name: rs-api\nkind: API\n" + outputs("RUST"),
		"services/rs-api/src/api.schema.yaml": pingAPI("rs-api", "PingView"),
		"services/web/schema.config.yaml":     "name: web\nkind: Site\n",
	})
	args := []string{"build-all", services, "--scaffold", "--cache", "--cache-root", t.TempDir()}
	log := runCLI(t, args...)
	for service, file := range map[string]string{
		"go-api": "server/implementation.go", "ts-api": "server/index.ts", "rs-api": "server/src/lib.rs", "web": "site/src/main.ts",
	} {
		assert.FileExists(t, filepath.Join(services, service, filepath.FromSlash(file)))
		assert.Contains(t, log, "  OK: "+service+" (built, cached)\n")
	}
	assert.NotContains(t, runCLI(t, args...), "(built")

	// The build writes the site's config again and keeps its other files.
	generated := filepath.Join(services, "web", "site", "config.generated.ts")
	require.NoError(t, os.WriteFile(generated, append(mustRead(t, generated), "// older\n"...), 0o644))
	assert.Contains(t, runCLI(t, args...), "  OK: web (built, cached)\n")
	assert.NotContains(t, runCLI(t, args...), "(built")

	page := filepath.Join(services, "web", "site", "index.html")
	config := filepath.Join(services, "web", "schema.config.yaml")
	require.NoError(t, os.WriteFile(config, append(mustRead(t, config), "# again\n"...), 0o644))
	log = runSaving(t, "Loaded schema web ", func() {
		require.NoError(t, os.WriteFile(page, append(mustRead(t, page), "<!-- saved -->\n"...), 0o644))
	}, args...)
	assert.Contains(t, log, "  OK: web (built, not cached or stamped: "+diagnosticPath(page)+" changed while it built)\n")
}

// labeler is an extension whose generator writes labels.txt among a
// service's sources on every build and says nothing of it.
type labeler struct{ content func() string }

func (labeler) Name() string { return "labeler" }

func (l labeler) Register(r *registry.Registry) error {
	return r.RegisterGenerator(registry.GeneratorSpec{
		Name: "labels", Extension: l.Name(), Kinds: []string{"General"},
		Generate: func(ctx registry.GenerateContext) error {
			return os.WriteFile(filepath.Join(ctx.Options.ServicePath, "labels.txt"), []byte(l.content()), 0o644)
		},
	})
}

// TestBuildTakesNoFileWrittenAgainForAnEdit: a file a service's directory
// holds, written again with the same content while it builds, leaves the
// service its stamp and its cache entry; one with other content does not.
func TestBuildTakesNoFileWrittenAgainForAnEdit(t *testing.T) {
	services := filepath.Join(t.TempDir(), "schemas", "services")
	writeReader(t, services, "widgets", "")
	cacheRoot, content := t.TempDir(), "labels\n"
	build := func() string {
		out := new(bytes.Buffer)
		root := New(Config{}, labeler{func() string { return content }})
		root.SetOut(out)
		root.SetErr(new(bytes.Buffer))
		root.SetArgs([]string{"build-all", services, "--cache", "--cache-root", cacheRoot})
		require.NoError(t, root.Execute(), out.String())
		return out.String()
	}
	labels := filepath.Join(services, "widgets", "labels.txt")
	unstamped := "  OK: widgets (built, not cached or stamped: " + diagnosticPath(labels) + " changed while it built)\n"
	assert.Contains(t, build(), unstamped) // the first build creates it
	assert.Contains(t, build(), "  OK: widgets (built, cached)\n")
	assert.Contains(t, build(), "  OK: widgets (up to date)\n")

	schema := filepath.Join(services, "widgets", "src", "widget.schema.json")
	require.NoError(t, os.WriteFile(schema, append(mustRead(t, schema), '\n'), 0o644))
	content = "other\n"
	assert.Contains(t, build(), unstamped)
}

// TestBuildComparesAnImportOfAnotherService: a document's import of another
// service's directory is compared as that service's files are, when the
// document's service depends on that one, and so builds after it. Of a
// service it does not reach, a file the build writes meanwhile may be newer
// than what the document read.
func TestBuildComparesAnImportOfAnotherService(t *testing.T) {
	const other = "fixture-version-graph-db"
	for _, tc := range []struct {
		name, imports string
		reached       bool
	}{
		{"sentinel", sentinel.GeneratedFile, true},
		{"generated tables", sentinel.TablesFile, true},
		{"index", sentinel.IndexFile, true},
		{"sentinel of a service it does not reach", sentinel.GeneratedFile, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			services := prepareTSServicesRoot(t, other)
			dir := filepath.Join(services, other)
			file := func(rel string) string { return filepath.Join(dir, filepath.FromSlash(rel)) }
			dependency := ""
			if tc.reached {
				dependency = other
			}
			writeReader(t, services, "reader", dependency)
			cacheRoot, path := t.TempDir(), file(tc.imports)
			build := func(save func()) string {
				out := new(bytes.Buffer)
				root := New(Config{}, sidecarReader{imports: path})
				root.SetOut(&whenPrinted{Writer: out, text: "Loaded schema " + other + " ", then: save})
				root.SetErr(new(bytes.Buffer))
				root.SetArgs([]string{"build-all", services, "--cache", "--cache-root", cacheRoot})
				require.NoError(t, root.Execute(), out.String())
				return out.String()
			}
			// The build writes each of the three again.
			for _, rel := range []string{sentinel.GeneratedFile, sentinel.TablesFile} {
				require.NoError(t, os.WriteFile(file(rel), append(mustRead(t, file(rel)), "// older\n"...), 0o644))
			}
			require.NoError(t, os.WriteFile(file(sentinel.IndexFile), []byte("export const own = 1;\n"), 0o644))
			before := mustRead(t, path)
			log := build(nil)
			require.Contains(t, log, "  OK: "+other+" (built, cached)\n")
			require.NotEqual(t, before, mustRead(t, path))
			if tc.reached {
				assert.Contains(t, log, "  OK: reader (built, cached)\n")
			} else {
				assert.Contains(t, log, "  OK: reader (built, not cached or stamped: "+diagnosticPath(path)+" changed while it built)\n")
				assert.Contains(t, build(nil), "  OK: reader (built, cached)\n")
			}
			assert.Contains(t, build(nil), "  OK: reader (up to date)\n")

			if tc.imports != sentinel.IndexFile {
				return
			}
			schema := firstSchemaFile(t, dir)
			require.NoError(t, os.WriteFile(schema, append(mustRead(t, schema), "// again\n"...), 0o644))
			log = build(func() {
				require.NoError(t, os.WriteFile(path, append(mustRead(t, path), "export const late = 1;\n"...), 0o644))
			})
			assert.Contains(t, log, "  OK: reader (built, not cached or stamped: "+diagnosticPath(path)+" changed while it built)\n")
		})
	}
}

// TestBuildStampsNoEditOfASharedInput: a file every service's key covers,
// one of [cache] inputs or the schemas root's package.json or bun.lock,
// saved while a build runs leaves the services built since without a stamp
// and a cache entry under what it held before.
func TestBuildStampsNoEditOfASharedInput(t *testing.T) {
	for _, file := range []string{"perms.json", "schemas/package.json", "schemas/bun.lock"} {
		t.Run(file, func(t *testing.T) {
			repoRoot, services := prepareDepsServicesRoot(t)
			require.NoError(t, os.WriteFile(filepath.Join(repoRoot, "schemas", "superschematic.toml"), []byte("[cache]\ninputs = [\"perms.json\"]\n"), 0o644))
			path := filepath.Join(repoRoot, filepath.FromSlash(file))
			save := func(content string) { require.NoError(t, os.WriteFile(path, []byte(content), 0o644)) }
			save(`{"v": 1}`)
			out, cacheRoot := t.TempDir(), t.TempDir()
			args := []string{"build-all", services, "--out", out, "--cache", "--cache-root", cacheRoot}
			log := runSaving(t, "Loaded schema deps-db ", func() { save(`{"v": 2}`) }, args...)
			assert.Contains(t, log, "  OK: deps-cache (built, cached)\n")
			for _, service := range []string{"deps-db", "deps-orders", "deps-catalog"} {
				assert.Contains(t, log, "  OK: "+service+" (built, not cached or stamped: "+diagnosticPath(path)+" changed while it built)\n")
				assert.Empty(t, cacheEntries(t, cacheRoot, service), service)
			}
			save(`{"v": 1}`)
			log = runCLI(t, args...)
			assert.Contains(t, log, "  OK: deps-cache (up to date)\n")
			assert.Contains(t, log, "  OK: deps-db (built, cached)\n")
			assert.NotContains(t, runCLI(t, args...), "(built")
		})
	}
}
