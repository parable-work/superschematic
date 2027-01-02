package topcoat_test

import (
	"bytes"
	"flag"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/topcoat"
	"github.com/parable-work/superschematic/generator"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

var update = flag.Bool("update", false, "rewrite golden files")

const fixtures = "../../internal/loader/tsreader/testdata/services"

// formsService is the extension's own fixture, whose input types hold a
// field of every kind a form renders: values of each scalar, enums, nested
// objects, rows of objects and of values, groups and JSON text.
const formsService = "fixture-forms-api"

// controlsService is the extension's own fixture whose routes do more than
// admit an end user: a signed webhook, @requireService, @allowService, and
// @rateLimit, @bodyLimit and @timeout.
const controlsService = "fixture-controls-api"

// viewsService is the extension's own fixture whose result type has a
// field of every kind a display component renders, and a @display.
const viewsService = "fixture-views-api"

// serviceDir is a fixture's directory: the extension's own, or the
// loader's.
func serviceDir(name string) string {
	if own := filepath.Join("testdata", "services", name); isDir(own) {
		return own
	}
	return filepath.Join(fixtures, name)
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// rustOutputs are a fixture's outputs with the server in Rust and the
// Topcoat crate on.
func rustOutputs() map[string]any {
	return map[string]any{
		"types":   map[string]any{"rust": map[string]any{"enabled": true}},
		"api":     map[string]any{"enabled": true, "language": "RUST"},
		"topcoat": map[string]any{"enabled": true},
	}
}

// build runs fixture-api's pipeline with the extension linked, into
// outputRoot, with outputs as its config's outputs block.
func build(t *testing.T, outputRoot string, outputs map[string]any) (*registry.Result, error) {
	t.Helper()
	return buildService(t, "fixture-api", outputRoot, outputs)
}

// buildService runs a fixture's pipeline with the extension linked. Its
// encrypted operations are made plain: the Rust router has no decryption
// step.
func buildService(t *testing.T, name, outputRoot string, outputs map[string]any) (*registry.Result, error) {
	t.Helper()
	return buildWithNaming(t, registry.DefaultNaming(), name, outputRoot, outputs, nil)
}

// buildWithNaming is buildService under names, a superschematic.toml,
// writing the build's log to log when it is not nil.
func buildWithNaming(t *testing.T, names registry.Naming, name, outputRoot string, outputs map[string]any, log io.Writer) (*registry.Result, error) {
	t.Helper()
	return buildDir(t, names, serviceDir(name), outputRoot, outputs, log)
}

// buildDir is buildWithNaming of the service in dir, a fixture's or a
// test's own copy of one.
func buildDir(t *testing.T, names registry.Naming, service, outputRoot string, outputs map[string]any, log io.Writer) (*registry.Result, error) {
	t.Helper()
	return buildIn(t, buildSpec{names: names, dir: service, root: outputRoot, outputs: outputs, log: log})
}

// buildSpec is a build of the service in dir under names, into root, with
// outputs as its config's outputs block, writing the build's log to log
// when it is not nil. depOutputs are the outputs block of each
// dependency's config as the build reads it (LoadDependencyConfig), the
// ones a test built the dependency with; a dependency it leaves out reads
// its own config's.
type buildSpec struct {
	names      registry.Naming
	dir        string
	root       string
	outputs    map[string]any
	log        io.Writer
	depOutputs map[string]map[string]any
}

// buildIn runs the build spec describes, with the extension linked. Its
// encrypted operations are made plain: the Rust router has no decryption
// step.
func buildIn(t *testing.T, spec buildSpec) (*registry.Result, error) {
	t.Helper()
	service := spec.dir
	reg, err := generator.Assemble(spec.names, topcoat.Extension{})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	load := func(name string) (*ir.Schema, error) {
		return loader.LoadService(dependencyDir(service, name), loader.WithRegistry(reg))
	}
	loadConfig := func(name string) (*registry.SchemaConfig, error) {
		_, cfg, err := loader.LoadServiceWithConfig(dependencyDir(service, name), loader.WithRegistry(reg), loader.WithDependencyLoader(load))
		if err != nil {
			return nil, err
		}
		if outputs, ok := spec.depOutputs[name]; ok {
			cfg.Outputs = outputs
		}
		return cfg, nil
	}
	schema, cfg, err := loader.LoadServiceWithConfig(service, loader.WithRegistry(reg), loader.WithDependencyLoader(load))
	if err != nil {
		t.Fatalf("LoadServiceWithConfig: %v", err)
	}
	for _, set := range schema.OperationSets {
		set.Encrypted = false
		for _, op := range set.Operations {
			op.Encrypted = false
			for _, arg := range op.Arguments {
				arg.Encrypted = false
			}
		}
	}
	cfg.Outputs = spec.outputs
	return generator.Run(schema, cfg, registry.Options{
		OutputRoot:           spec.root,
		ServicePath:          service,
		Paths:                testpaths.Local(t),
		Naming:               spec.names,
		Registry:             reg,
		Log:                  spec.log,
		LoadDependency:       load,
		LoadDependencyConfig: loadConfig,
	})
}

// dependencyDir is the directory of a dependency of the service in dir:
// beside it, where a test writes its own, else a fixture's, the
// extension's own or the loader's, so the extension's fixtures may depend
// on one another.
func dependencyDir(service, name string) string {
	if beside := filepath.Join(filepath.Dir(service), name); isDir(beside) {
		return beside
	}
	return serviceDir(name)
}

// TestTheCrateIsWrittenOnlyBesideARustServer builds fixture-api with
// outputs.topcoat on: beside a Rust server the crate is written; beside a
// Go server, or with the section off, the output is skipped with its
// reason; a key the section does not declare is refused.
func TestTheCrateIsWrittenOnlyBesideARustServer(t *testing.T) {
	root := testpaths.TempDir(t)
	result, err := build(t, root, rustOutputs())
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if got, want := result.Outputs[topcoat.OutputKey], topcoat.Dir(root, "fixture-api"); got != want {
		t.Errorf("topcoat output in %q, want %q", got, want)
	}

	goServer := rustOutputs()
	goServer["types"] = map[string]any{"go": map[string]any{"enabled": true}}
	goServer["api"] = map[string]any{"enabled": true}
	result, err = build(t, testpaths.TempDir(t), goServer)
	if err != nil {
		t.Fatalf("build with a Go server: %v", err)
	}
	if _, written := result.Outputs[topcoat.OutputKey]; written {
		t.Error("a Go server got a Topcoat crate")
	}
	if !skipped(result, "the API server is not Rust") {
		t.Errorf("a Go server's build did not say why it skipped the crate: %v", result.Skipped)
	}

	off := rustOutputs()
	off["topcoat"] = map[string]any{"enabled": false}
	if result, err = build(t, testpaths.TempDir(t), off); err != nil || !skipped(result, "outputs.topcoat.enabled is false") {
		t.Errorf("outputs.topcoat off: %v, skipped %v", err, result.Skipped)
	}

	unknown := rustOutputs()
	unknown["topcoat"] = map[string]any{"enabled": true, "layouts": true}
	if _, err := build(t, testpaths.TempDir(t), unknown); err == nil || !strings.Contains(err.Error(), "layouts") {
		t.Errorf("an undeclared key in outputs.topcoat: %v", err)
	}
}

// TestTheNamingFileListsServices builds fixture-api, whose config has no
// outputs.topcoat, under a superschematic.toml whose [extension.topcoat]
// lists it: the crate is written, as the section would write it. The core
// binary never reads the table, so the same configs build there. A key the
// table does not declare fails assembly.
func TestTheNamingFileListsServices(t *testing.T) {
	names, err := registry.ParseNaming([]byte("[extension.topcoat]\nservices = [\"fixture-api\"]\n"), "superschematic.toml")
	if err != nil {
		t.Fatalf("ParseNaming: %v", err)
	}
	outputs := rustOutputs()
	delete(outputs, "topcoat")
	root := testpaths.TempDir(t)
	result, err := buildWithNaming(t, names, "fixture-api", root, outputs, nil)
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	if got := result.Outputs[topcoat.OutputKey]; got != topcoat.Dir(root, "fixture-api") {
		t.Errorf("a listed service wrote no crate: outputs %v, skipped %v", result.Outputs, result.Skipped)
	}

	unlisted, err := registry.ParseNaming([]byte("[extension.topcoat]\nservices = [\"other-api\"]\n"), "superschematic.toml")
	if err != nil {
		t.Fatalf("ParseNaming: %v", err)
	}
	if result, err = buildWithNaming(t, unlisted, "fixture-api", testpaths.TempDir(t), outputs, nil); err != nil || result.Outputs[topcoat.OutputKey] != "" {
		t.Errorf("an unlisted service wrote a crate: %v, %v", err, result.Outputs)
	}

	for _, table := range []string{"services = \"fixture-api\"", "pages = true"} {
		names, err := registry.ParseNaming([]byte("[extension.topcoat]\n"+table+"\n"), "superschematic.toml")
		if err != nil {
			t.Fatalf("ParseNaming: %v", err)
		}
		if _, err := generator.Assemble(names, topcoat.Extension{}); err == nil {
			t.Errorf("[extension.topcoat] %s: assembled, want it refused", table)
		}
	}
}

// TestAPIPrefixConfiguresDefaultMount checks outputs.topcoat.apiPrefix and
// [extension.topcoat] api_prefix: a valid custom prefix changes the default
// mount path passed by <service>(...) while leaving /api when unset, and
// invalid or overlapping prefixes are refused.
func TestAPIPrefixConfiguresDefaultMount(t *testing.T) {
	outputs := rustOutputs()
	outputs["topcoat"] = map[string]any{"enabled": true, "apiPrefix": "/api/shop"}
	root := testpaths.TempDir(t)
	if _, err := buildService(t, "fixture-api", root, outputs); err != nil {
		t.Fatalf("build with apiPrefix: %v", err)
	}
	lib, err := os.ReadFile(filepath.Join(topcoat.Dir(root, "fixture-api"), "src", "lib.rs"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(lib), `set_up(self, implementations, Arc::new(page_authenticator), Some("/api/shop"))`) {
		t.Errorf("lib.rs does not mount at configured apiPrefix /api/shop:\n%s", lib)
	}

	for _, bad := range []map[string]any{
		{"enabled": true, "apiPrefix": "api/shop"},
		{"enabled": true, "apiPrefix": "/api/shop/"},
		{"enabled": true, "apiPrefix": "/_superschematic/shop"},
		{"enabled": true, "apiPrefix": "/console", "pages": map[string]any{"enabled": true}},
	} {
		out := rustOutputs()
		out["topcoat"] = bad
		if _, err := buildService(t, "fixture-api", testpaths.TempDir(t), out); err == nil {
			t.Errorf("outputs.topcoat %v: built, want it refused", bad)
		}
	}

	names, err := registry.ParseNaming([]byte("[extension.topcoat]\nservices = [\"fixture-api\"]\napi_prefix = \"/api/from-table\"\n"), "superschematic.toml")
	if err != nil {
		t.Fatalf("ParseNaming: %v", err)
	}
	noSection := rustOutputs()
	delete(noSection, "topcoat")
	root2 := testpaths.TempDir(t)
	if _, err := buildWithNaming(t, names, "fixture-api", root2, noSection, nil); err != nil {
		t.Fatalf("build with table api_prefix: %v", err)
	}
	lib2, err := os.ReadFile(filepath.Join(topcoat.Dir(root2, "fixture-api"), "src", "lib.rs"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(lib2), `set_up(self, implementations, Arc::new(page_authenticator), Some("/api/from-table"))`) {
		t.Errorf("lib.rs does not mount at table api_prefix /api/from-table:\n%s", lib2)
	}

	for table, want := range map[string]string{
		"services = [\"a\", \"b\"]\napi_prefix = \"/api/shared\"":                    "give each service its own",
		"services = [\"a\", \"b\"]\napi_prefix = { a = \"/api/x\", b = \"/api/x\" }": "share",
		"services = [\"a\"]\napi_prefix = \"/_superschematic/a\"":                    "/_superschematic",
		"services = [\"a\"]\napi_prefix = \"/admin\"\npages_prefix = \"/admin\"":     "overlaps",
	} {
		n, err := registry.ParseNaming([]byte("[extension.topcoat]\n"+table+"\n"), "superschematic.toml")
		if err != nil {
			t.Fatalf("ParseNaming %s: %v", table, err)
		}
		if _, err := generator.Assemble(n, topcoat.Extension{}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("[extension.topcoat] %s: %v, want %q", table, err, want)
		}
	}
}

func skipped(result *registry.Result, reason string) bool {
	for _, skip := range result.Skipped {
		if strings.Contains(skip, reason) {
			return true
		}
	}
	return false
}

// TestGolden compares the crates written for fixture-api, whose
// operations need a caller, fixture-nested-arrays-api, whose operations
// need none and whose result nests records in lists of lists,
// fixture-forms-api, whose input types make forms, fixture-controls-api,
// whose routes have a webhook's signature check, service clauses and
// traffic controls, fixture-views-api, whose result's fields are of every
// kind a display component renders, fixture-user-routes-api, whose users
// are the core user model's (D50), fixture-args-api, whose arguments make
// argument forms, fixture-pages-api, whose resources make pages, and
// fixture-console-api, whose lists page, whose ids refer to products and
// whose lists search, fixture-identity-pages-api, whose users are the core
// user model's, with its pages on, and fixture-paged-api, whose parts'
// list filters by a field of every kind (D106), with its pages on, with
// testdata/golden/<service>; -update rewrites them. A path to the
// repository, as the scalar crate's path is, is written <repo>.
func TestGolden(t *testing.T) {
	for _, service := range []string{"fixture-api", "fixture-nested-arrays-api", formsService, controlsService, viewsService, userRoutesService, argsService, pagesService, consoleService, identityPagesService, pagedService, panelsService} {
		root := testpaths.TempDir(t)
		if _, err := buildService(t, service, root, outputsOf(service)); err != nil {
			t.Fatalf("build %s: %v", service, err)
		}
		got := repoPathsOf(t, treeOf(t, topcoat.Dir(root, service)), topcoat.Dir(root, service))
		golden := filepath.Join("testdata", "golden", service)
		if *update {
			if err := os.RemoveAll(golden); err != nil {
				t.Fatal(err)
			}
			for file, data := range got {
				path := filepath.Join(golden, file)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, data, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			continue
		}
		want := treeOf(t, golden)
		for file, data := range got {
			if !bytes.Equal(data, want[file]) {
				t.Errorf("%s/%s differs from golden (run with -update to accept)", service, file)
			}
		}
		for file := range want {
			if _, ok := got[file]; !ok {
				t.Errorf("%s/%s is in the golden but was not written", service, file)
			}
		}
	}
}

// TestTheConsoleFixturesBuild builds the crate of the console's own pages'
// fixture, fixture-identity-pages-api over the core user model, with its
// pages on, and runs cargo clippy with warnings denied, then cargo test.
func TestTheConsoleFixturesBuild(t *testing.T) {
	t.Run("identity", func(t *testing.T) {
		cargoTestCrateWith(t, identityPagesService, "#[test]\nfn builds() {}\n", crateOptions{
			features: []string{"identity-sqlite"},
		})
	})
}

// TestTheConsolePagesConfig: outputs.topcoat.pages.identity and
// [extension.topcoat]'s pages_identity take what they declare and refuse
// anything else, the engine's pages' engine and pages_engine among it; a
// crate whose pages are on writes src/identity_pages.rs when the key turns
// them on, and does not, nor asks for them in its build log, when the key
// turns them off. TestTheIdentityPagesAreWrittenAsDeclared holds its build
// log.
func TestTheConsolePagesConfig(t *testing.T) {
	// logOf builds service with pages as its outputs.topcoat.pages, or
	// with no outputs.topcoat for nil, under names, and gives its build log;
	// wrote then says whether the crate has the file src/<file>.
	var crateDir string
	logOf := func(service string, pages map[string]any, names registry.Naming) string {
		t.Helper()
		outputs := rustOutputs()
		outputs["topcoat"] = map[string]any{"enabled": true, "pages": pages}
		if pages == nil {
			delete(outputs, "topcoat")
		}
		var log strings.Builder
		root := testpaths.TempDir(t)
		if _, err := buildWithNaming(t, names, service, root, outputs, &log); err != nil {
			t.Fatalf("build %s with pages %v: %v", service, pages, err)
		}
		crateDir = topcoat.Dir(root, service)
		return log.String()
	}
	wrote := func(file string) bool {
		_, err := os.Stat(filepath.Join(crateDir, "src", file))
		return err == nil
	}
	names := registry.DefaultNaming()
	if logOf(identityPagesService, map[string]any{"enabled": true, "identity": map[string]any{"signUp": true}}, names); !wrote("identity_pages.rs") {
		t.Errorf("pages.identity { signUp } did not write the identity pages")
	}
	for _, off := range []any{false, map[string]any{"enabled": false, "signUp": true}} {
		if log := logOf(identityPagesService, map[string]any{"enabled": true, "identity": off}, names); strings.Contains(log, "no sign-in") || wrote("identity_pages.rs") {
			t.Errorf("pages.identity %v still asks for the identity pages, written %v:\n%s", off, wrote("identity_pages.rs"), log)
		}
	}
	for _, pages := range []map[string]any{
		{"enabled": true, "engine": false},
		{"enabled": true, "identity": "yes"},
		{"enabled": true, "identity": map[string]any{"signup": true}},
	} {
		outputs := rustOutputs()
		outputs["topcoat"] = map[string]any{"enabled": true, "pages": pages}
		if _, err := buildService(t, identityPagesService, testpaths.TempDir(t), outputs); err == nil {
			t.Errorf("outputs.topcoat.pages %v built, want it refused", pages)
		}
	}

	table, err := registry.ParseNaming([]byte("[extension.topcoat]\nservices = [\"fixture-identity-pages-api\"]\npages_prefix = \"/console\"\npages_identity = false\n"), "superschematic.toml")
	if err != nil {
		t.Fatalf("ParseNaming: %v", err)
	}
	if log := logOf(identityPagesService, nil, table); !wrote("pages.rs") || wrote("identity_pages.rs") || strings.Contains(log, "no sign-in") {
		t.Errorf("pages_identity = false in the table: pages written %v, identity pages written %v, and asked for:\n%s", wrote("pages.rs"), wrote("identity_pages.rs"), log)
	}
	for table, want := range map[string]string{
		"services = [\"a\"]\npages_identity = true\npages_live = true":                        "pages_identity sets the pages pages_prefix turns on",
		"services = [\"a\"]\npages_prefix = \"/console\"\npages_engine = false":               `unknown key "pages_engine"`,
		"services = [\"a\"]\npages_prefix = \"/console\"\npages_identity = 1":                 "pages_identity must be true or false, or a table",
		"services = [\"a\"]\npages_prefix = \"/console\"\npages_identity = { signUp = true }": `pages_identity: unknown key "signUp"`,
		"services = [\"a\"]\npages_prefix = \"/console\"\npages_identity = { sign_up = 1 }":   "pages_identity.sign_up must be true or false",
	} {
		names, err := registry.ParseNaming([]byte("[extension.topcoat]\n"+table+"\n"), "superschematic.toml")
		if err != nil {
			t.Fatalf("ParseNaming: %v", err)
		}
		if _, err := generator.Assemble(names, topcoat.Extension{}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("[extension.topcoat] %s: %v, want %q", table, err, want)
		}
	}
}

// identityPagesService is the extension's fixture for the identity pages:
// its users are the core user model's (D50), read from the loader's
// fixture-user-model-db, and its notes are a resource the pages list.
const identityPagesService = "fixture-identity-pages-api"

// repoPathsOf is files, a crate written in dir, with each path from dir to
// the repository, as a Cargo.toml names the scalar crate, written <repo>:
// the golden then holds no path of the machine.
func repoPathsOf(t *testing.T, files map[string][]byte, dir string) map[string][]byte {
	t.Helper()
	rel, err := filepath.Rel(dir, testpaths.RepoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	from := []byte(`"` + filepath.ToSlash(rel) + "/")
	for file, data := range files {
		files[file] = bytes.ReplaceAll(data, from, []byte(`"<repo>/`))
	}
	return files
}

// treeOf reads every file under dir, by its slash path relative to dir.
func treeOf(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		files[filepath.ToSlash(rel)] = data
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// TestRecordsOff builds with outputs.topcoat.records false: the crate has
// no records module.
func TestRecordsOff(t *testing.T) {
	root := testpaths.TempDir(t)
	outputs := rustOutputs()
	outputs["topcoat"] = map[string]any{"enabled": true, "records": false}
	if _, err := build(t, root, outputs); err != nil {
		t.Fatalf("build: %v", err)
	}
	lib, err := os.ReadFile(filepath.Join(topcoat.Dir(root, "fixture-api"), "src", "lib.rs"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(lib), "mod records") {
		t.Error("lib.rs declares records with outputs.topcoat.records false")
	}
	if _, err := os.Stat(filepath.Join(topcoat.Dir(root, "fixture-api"), "src", "records.rs")); !os.IsNotExist(err) {
		t.Errorf("records.rs written with records false: %v", err)
	}
}

// TestTheCrateServesATopcoatApp builds fixture-api's types, API and
// Topcoat crates and runs cargo clippy, then cargo test, on the Topcoat
// crate with topcoatAppTest: a Topcoat app mounts the JSON API, its pages
// call operations in-process by their routes' rules (401, 403, the
// router's 400, success), a guard admits a caller, and a record mirrors a
// result type without its @uiHidden field.
func TestTheCrateServesATopcoatApp(t *testing.T) {
	cargoTestCrate(t, "fixture-api", topcoatAppTest)
}

// TestACrateWithoutCallersBuilds does the same for
// fixture-nested-arrays-api with nestedRecordsTest: its operations need no
// caller, so the app's setup takes no PageAuthenticator, and its result's
// record holds lists of lists of nested records, an enum's strings and an
// optional list read from the API's JSON.
func TestACrateWithoutCallersBuilds(t *testing.T) {
	cargoTestCrate(t, "fixture-nested-arrays-api", nestedRecordsTest)
}

// TestFormsServeATopcoatApp does the same for fixture-forms-api with
// formsAppTest: a page renders the signup form's fields with the
// attributes its input type's rules give them; a post that breaks a rule,
// or that the operation refuses, re-renders as sent with 422 and each
// field's errors; a valid post signs up and redirects. The booking form
// renders its nested objects, rows and typed controls at their names; a
// valid post books with the input's JSON; a refused field, nested or in a
// row, renders at its control with the values as sent and the secret
// blank; row buttons add and remove rows within the list's bounds without
// calling the operation, a room's notes rows within its row; and the
// app's choices render a select. A note's unbounded text is a textarea by
// its multiline hint. Enter in each form presses its default button, the
// hidden one ahead of every row button (enterHelper). An amount in a
// literal currency is a decimal control, read as minor units, refusing a
// third decimal for GBP and any for JPY, and whatever else its pattern
// refuses, and it takes none of the app's choices; one in a currency
// field is a whole number with a hint, read as digits alone (D44,
// amended). Its AccountKey,
// whose fields are a secret one and a @uiHidden one, is an empty record
// that clippy passes with warnings denied.
func TestFormsServeATopcoatApp(t *testing.T) {
	cargoTestCrate(t, formsService, formsAppTest)
}

// TestEveryInputHasAForm builds fixture-forms-api: every input type its
// calls take has a form, NoteInput's list of strings and BookingInput's
// nested objects, rows, map and JSON value included, and each nested type
// a struct; NoteInput, which annotate requires and draftNote takes
// optionally, has one form and one component; with forms off the crate has
// no forms module.
func TestEveryInputHasAForm(t *testing.T) {
	root := testpaths.TempDir(t)
	var log strings.Builder
	if _, err := buildWithNaming(t, registry.DefaultNaming(), formsService, root, rustOutputs(), &log); err != nil {
		t.Fatalf("build: %v", err)
	}
	forms, err := os.ReadFile(filepath.Join(topcoat.Dir(root, formsService), "src", "forms.rs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"pub struct SignupInputForm",
		"pub struct NoteInputForm",
		"pub struct BookingInputForm",
		"pub struct GuestForm",
		"pub struct RoomRequestForm",
		"pub async fn booking_input_fields(",
	} {
		if !strings.Contains(string(forms), want) {
			t.Errorf("forms.rs: want %s", want)
		}
	}
	for _, once := range []string{"pub struct NoteInputForm ", "pub async fn note_input_fields(", "impl NoteInputForm {"} {
		if n := strings.Count(string(forms), once); n != 1 {
			t.Errorf("forms.rs: %s %d times, want once", once, n)
		}
	}
	if strings.Contains(log.String(), "no form") {
		t.Errorf("build log: an input has no form:\n%s", log.String())
	}

	outputs := rustOutputs()
	outputs["topcoat"] = map[string]any{"enabled": true, "forms": false}
	root = testpaths.TempDir(t)
	if _, err := buildService(t, formsService, root, outputs); err != nil {
		t.Fatalf("build: %v", err)
	}
	if _, err := os.Stat(filepath.Join(topcoat.Dir(root, formsService), "src", "forms.rs")); !os.IsNotExist(err) {
		t.Errorf("forms.rs written with forms false: %v", err)
	}
}

// TestViewsRenderRecords does the same for fixture-views-api with
// viewsAppTest: pages render an order's detail and a table of orders, each
// kind of field as its rules say, values escaped, an enum's member by its
// title, the type's @display naming the detail, captioning the table and
// choosing its columns, and a comment thread that nests itself. An
// invoice's amounts show in their currency (D44, amended): GBP, JPY, BHD,
// XAU, a negative amount, grouping, and a currency field read per row;
// money_text formats each currency's minor units.
func TestViewsRenderRecords(t *testing.T) {
	cargoTestCrate(t, viewsService, viewsAppTest)
}

// TestDisplayShapesTheComponents builds fixture-views-api: OrderView's
// @display gives its table the caption Orders and its summary fields as
// columns, in order, its title field heading each row, a row's link
// (hrefs) on it, its noun and id the link's text when the title is blank,
// and naming the detail with the noun as fallback; a nested
// Address shows its title in a
// cell, and Money, which declares no title, its detail; a status is
// labeled by its member's title, else by its name in words; Comment,
// which nests itself, boxes its views.
func TestDisplayShapesTheComponents(t *testing.T) {
	root := testpaths.TempDir(t)
	if _, err := buildService(t, viewsService, root, rustOutputs()); err != nil {
		t.Fatalf("build: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(topcoat.Dir(root, viewsService), "src", "views.rs"))
	if err != nil {
		t.Fatal(err)
	}
	views := string(data)
	_, table, ok := strings.Cut(views, "pub async fn order_view_table(")
	if !ok {
		t.Fatal("views.rs has no order_view_table")
	}
	var columns []string
	for _, line := range strings.Split(table, "\n") {
		if _, rest, ok := strings.Cut(line, `<th scope="col" data-field="`); ok {
			column, _, _ := strings.Cut(rest, `"`)
			columns = append(columns, column)
		}
	}
	if got, want := strings.Join(columns, ","), "reference,status,placedAt,shipTo"; got != want {
		t.Errorf("order_view_table's columns are %s, want the summary fields %s", got, want)
	}
	for _, want := range []string{
		`<caption>"Orders"</caption>`,
		"<th scope=\"row\" data-field=\"reference\">\n                            if let Some(href) = &href {\n                                <a href=(href)>\n                                    if let Some(untitled) = untitled {\n                                        (untitled)\n                                    } else {\n                                        (text_of(&choices, \"reference\", &row.reference))\n                                    }\n                                </a>\n                            } else {\n                                (text_of(&choices, \"reference\", &row.reference))\n                            }\n                        </th>",
		`let untitled = (href.is_some() && row.reference.trim().is_empty()).then(|| format!("Order {}", row.id));`,
		`let label = label_of(Some(record.reference.as_str()), Some("Order"));`,
		`<td data-field="shipTo">(text_of(&choices, "shipTo.recipient", &row.ship_to.recipient))</td>`,
		`<td data-field="price">money_detail(record: row.price, choices: choices.under("price"))</td>`,
		`<dt>"Ship to"</dt>`,
		// A member is labeled by its title, else by its name in words.
		`"on_hold" => "Held for a stock check",`,
		`"pending" => "Pending",`,
	} {
		if !strings.Contains(views, want) {
			t.Errorf("views.rs lacks %s", want)
		}
	}
	if strings.Contains(views, "internalNote") {
		t.Error("views.rs renders the @uiHidden field internalNote")
	}
	_, comment, _ := strings.Cut(views, "pub async fn comment_detail(")
	comment, _, _ = strings.Cut(comment, "#[component]")
	if !strings.Contains(comment, ".boxed()") {
		t.Error("comment_detail, whose record nests itself, does not box its view")
	}
}

// TestMoneyShapesTheComponents builds fixture-views-api: an amount whose
// field names its currency (D44, amended) is money_text's in each
// component, a literal code as a string and a currency field read from the
// same record, bound before the view moves a field; a line's amount takes
// its type's one Finance.Currency field; the crate depends on the scalar
// crate for the minor units; and the build log says why the invoice's
// refund, between two currency fields, shows as a number. A crate whose
// components show no money writes no money_text, and says nothing.
func TestMoneyShapesTheComponents(t *testing.T) {
	root := testpaths.TempDir(t)
	var log strings.Builder
	if _, err := buildWithNaming(t, registry.DefaultNaming(), viewsService, root, rustOutputs(), &log); err != nil {
		t.Fatalf("build: %v", err)
	}
	dir := topcoat.Dir(root, viewsService)
	data, err := os.ReadFile(filepath.Join(dir, "src", "views.rs"))
	if err != nil {
		t.Fatal(err)
	}
	views := string(data)
	for _, want := range []string{
		"pub fn money_text(amount: i64, currency: &str) -> String {",
		`<dd><data value=(record.total.to_string())>(money_text(record.total, "GBP"))</data></dd>`,
		"    let billed_in_code = record.billed_in.clone();\n",
		"                    let billed_in_code = row.billed_in.clone();\n",
		"(money_text(item, billed_in_code.as_deref().unwrap_or_default()))",
		"    let currency_code = record.currency.clone();\n",
		"(money_text(row.amount, &currency_code))",
		"(number_of(&choices, \"refund\", value))",
	} {
		if !strings.Contains(views, want) {
			t.Errorf("views.rs lacks %s", want)
		}
	}
	manifest, err := os.ReadFile(filepath.Join(dir, "Cargo.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(manifest), "\nsuperscalar = { path = ") {
		t.Errorf("Cargo.toml has no scalar crate:\n%s", manifest)
	}
	const refund = "  - topcoat: Invoice.refund shows as a number: it is Finance.Money, and its type has 2 Finance.Currency fields (billedIn, settledIn): @display({ currency: { field } }) names one\n"
	if got := log.String(); !strings.Contains(got, refund) || strings.Contains(got, "InvoiceLine.amount") || strings.Count(got, "shows as a number") != 1 {
		t.Errorf("build log:\n%s\nwant once:\n%s", got, refund)
	}

	root = testpaths.TempDir(t)
	log.Reset()
	if _, err := buildWithNaming(t, registry.DefaultNaming(), "fixture-api", root, rustOutputs(), &log); err != nil {
		t.Fatalf("build: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(topcoat.Dir(root, "fixture-api"), "src", "views.rs")); err != nil || strings.Contains(string(data), "money_text") {
		t.Errorf("fixture-api's views.rs writes money_text (%v)", err)
	}
	if strings.Contains(log.String(), "money") || strings.Contains(log.String(), "shows as a number") {
		t.Errorf("build log of a crate without money:\n%s", log.String())
	}
}

// TestViewsOff builds fixture-views-api with outputs.topcoat.views false,
// then records false: neither crate has the views module.
func TestViewsOff(t *testing.T) {
	for _, off := range []string{"views", "records"} {
		root := testpaths.TempDir(t)
		outputs := rustOutputs()
		outputs["topcoat"] = map[string]any{"enabled": true, off: false}
		if _, err := buildService(t, viewsService, root, outputs); err != nil {
			t.Fatalf("build with %s false: %v", off, err)
		}
		dir := topcoat.Dir(root, viewsService)
		lib, err := os.ReadFile(filepath.Join(dir, "src", "lib.rs"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(lib), "mod views") {
			t.Errorf("lib.rs declares views with %s false", off)
		}
		if _, err := os.Stat(filepath.Join(dir, "src", "views.rs")); !os.IsNotExist(err) {
			t.Errorf("views.rs written with %s false: %v", off, err)
		}
	}
}

// TestWhatHasNoProcedure builds fixture-controls-api. Its signed webhook
// has a guard and neither an in-process call nor a procedure, its input
// no form, and its result, which no other
// operation returns, no record and so no display components. Its
// @requireService operations have no end-user call and no procedure: each
// is called as a service, whose call's doc says why it has no procedure,
// and its guard's doc says it refuses an end user; their results keep
// their records and components. Its @allowService one has both. A
// procedure whose route has traffic controls gets a layer with them, its
// rate limit the operation's limiter in the app's registry, and the build
// log says why each item is left out.
func TestWhatHasNoProcedure(t *testing.T) {
	root := testpaths.TempDir(t)
	var log bytes.Buffer
	if _, err := buildWithNaming(t, registry.DefaultNaming(), controlsService, root, rustOutputs(), &log); err != nil {
		t.Fatalf("build: %v", err)
	}
	read := func(file string) string {
		data, err := os.ReadFile(filepath.Join(topcoat.Dir(root, controlsService), "src", file))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	operations, procedures, records, views := read("operations.rs"), read("procedures.rs"), read("records.rs"), read("views.rs")
	for _, want := range []string{
		"pub async fn can_hook_receive_payment(",
		"/// It has no in-process call: a third party calls it (@webhook), and its route\n/// checks the third party's signature first (@hmacVerified).",
		"    pub async fn stock_reindex_stock(&self, cx: &Cx)",
		"    /// It has no procedure: a browser holds no service credential\n    /// (@requireService).\n    pub async fn stock_reindex_stock(",
		"/// (@requireService), so an end user is refused 401 `service_unauthorized`,\n/// signed in or not. `as_service(caller).can_stock_reindex_stock(cx)` admits a\n/// service caller (D37, amended).\npub async fn can_stock_reindex_stock(",
		"pub async fn stock_release_reservation(cx: &Cx",
	} {
		if !strings.Contains(operations, want) {
			t.Errorf("operations.rs lacks %q", want)
		}
	}
	if strings.Contains(operations, "pub async fn hook_receive_payment(") {
		t.Error("operations.rs has an in-process call for the webhook")
	}
	for _, path := range []string{"hook/receive-payment", "stock/reindex-stock", "stock/reserve-stock"} {
		if strings.Contains(procedures, path) {
			t.Errorf("procedures.rs has a procedure on %s", path)
		}
	}
	for _, want := range []string{
		`#[procedure("/_superschematic/fixture-controls-api/stock/release-reservation")]`,
		`pub(crate) fn route_controls(router: RouterBuilder, limits: &RateLimits) -> RouterBuilder {`,
		`Controls::default()
                .rate_limiter(limits.of(&crate::api::operations::ORDER_PLACE_ORDER))
                .body_limit_megabytes(3)
                .timeout_seconds(1)
                .on("/_superschematic/fixture-controls-api/order/place-order", refusal::<OrderViewRecord>),`,
	} {
		if !strings.Contains(procedures, want) {
			t.Errorf("procedures.rs lacks %q", want)
		}
	}
	if strings.Contains(records, "ReceiptRecord") {
		t.Error("records.rs mirrors the webhook's result, which no page receives")
	}
	if strings.Contains(read("forms.rs"), "PaymentEventForm") {
		t.Error("forms.rs has a form for the webhook's input, which no page submits")
	}
	if strings.Contains(views, "pub async fn receipt_") {
		t.Error("views.rs renders the webhook's result, which has no record")
	}
	if !strings.Contains(views, "pub async fn stock_run_detail(") {
		t.Error("views.rs lacks stock_run_detail, the @requireService operation's result, which a page calls as a service")
	}
	for _, want := range []string{
		"no in-process call for hook.receivePayment: a third party calls it (@webhook)",
		"no end-user call for stock.reindexStock: its route admits only a service caller (@requireService); operations::as_service calls it",
		"no procedure for stock.reindexStock: a browser holds no service credential (@requireService)",
		"no procedure for stock.reserveStock: a browser holds no service credential (@requireService)",
	} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("the build log lacks %q:\n%s", want, log.String())
		}
	}
}

// TestAServiceOnlyOperationIsCalledAsAService builds fixture-controls-api.
// A @requireService operation, with or without a user clause, has no
// end-user call in operations.rs, so a page cannot call it for an end user
// (D37, amended); its guard stays. AsService has a call and a guard for
// each operation with a service clause, the @allowService one among them,
// which keeps its end-user call too. The reservation's argument form
// submits as a service (submit_as) and has no submit; every other form
// keeps its submit.
func TestAServiceOnlyOperationIsCalledAsAService(t *testing.T) {
	root := testpaths.TempDir(t)
	if _, err := buildService(t, controlsService, root, rustOutputs()); err != nil {
		t.Fatalf("build: %v", err)
	}
	read := func(file string) string {
		data, err := os.ReadFile(filepath.Join(topcoat.Dir(root, controlsService), "src", file))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	operations, forms := read("operations.rs"), read("forms.rs")
	for _, absent := range []string{"pub async fn stock_reindex_stock(cx", "pub async fn stock_reserve_stock(cx"} {
		if strings.Contains(operations, absent) {
			t.Errorf("operations.rs has an end user's call of a @requireService operation, %q", absent)
		}
	}
	at := strings.Index(operations, "impl AsService<'_> {")
	if at < 0 {
		t.Fatalf("operations.rs lacks impl AsService:\n%s", operations)
	}
	asService := operations[at:]
	for _, want := range []string{
		"pub async fn stock_reindex_stock(&self, cx: &Cx) -> Result<types::StockRun, ApiError> {",
		"pub async fn can_stock_reindex_stock(&self, cx: &Cx) -> Result<Option<Principal>, ApiError> {",
		"pub async fn stock_reserve_stock(&self, cx: &Cx, args: crate::api::StockReserveStockArgs) -> Result<types::Reservation, ApiError> {",
		"pub async fn can_stock_reserve_stock(&self, cx: &Cx) -> Result<Option<Principal>, ApiError> {",
		"pub async fn stock_release_reservation(&self, cx: &Cx, args: crate::api::StockReleaseReservationArgs) -> Result<types::Reservation, ApiError> {",
		"pub async fn can_stock_release_reservation(&self, cx: &Cx) -> Result<Option<Principal>, ApiError> {",
		".reserve_stock(operations::STOCK_RESERVE_STOCK.service_context(self.caller.clone(), caller), args)",
		"crate::admit_as(cx, &operations::STOCK_RESERVE_STOCK, self.caller).await",
	} {
		if !strings.Contains(asService, want) {
			t.Errorf("impl AsService lacks %q", want)
		}
	}
	for _, guard := range []string{"pub async fn can_stock_reindex_stock(cx: &Cx)", "pub async fn can_stock_reserve_stock(cx: &Cx)", "pub async fn stock_release_reservation(cx: &Cx"} {
		if !strings.Contains(operations[:at], guard) {
			t.Errorf("operations.rs lacks %q, which an end user's page calls", guard)
		}
	}
	if strings.Contains(asService, "list_orders") {
		t.Error("impl AsService calls an operation without a service clause")
	}
	block := func(form string) string {
		start := strings.Index(forms, "impl "+form+" {")
		if start < 0 {
			t.Fatalf("forms.rs lacks impl %s", form)
		}
		end := strings.Index(forms[start:], "\n}\n")
		return forms[start : start+end]
	}
	reserve := block("StockReserveStockArgsForm")
	if !strings.Contains(reserve, "pub async fn submit_as(&self, cx: &Cx, service: &crate::api::runtime::ServiceCaller) -> Result<types::Reservation, Refusal> {") ||
		!strings.Contains(reserve, "operations::as_service(service).stock_reserve_stock(cx, args)") {
		t.Errorf("StockReserveStockArgsForm lacks submit_as:\n%s", reserve)
	}
	if strings.Contains(reserve, "pub async fn submit(") {
		t.Errorf("StockReserveStockArgsForm has a submit, which would call the operation for the end user:\n%s", reserve)
	}
	if release := block("StockReleaseReservationArgsForm"); !strings.Contains(release, "pub async fn submit(&self, cx: &Cx)") || strings.Contains(release, "submit_as") {
		t.Errorf("StockReleaseReservationArgsForm, an @allowService operation's, does not keep its submit alone:\n%s", release)
	}
}

// TestTheSetupSharesOneRegistry reads every golden crate: its setup makes
// one registry of the operations' rate limiters, which the JSON API's
// routes, the procedures and the pages take from, so none of them makes a
// limiter of its own (D44, amended), whether it mounts the JSON API or not
// (D61, amended).
func TestTheSetupSharesOneRegistry(t *testing.T) {
	dirs, err := filepath.Glob(filepath.Join("testdata", "golden", "*", "src"))
	if err != nil || len(dirs) == 0 {
		t.Fatalf("no goldens: %v", err)
	}
	for _, dir := range dirs {
		lib, err := os.ReadFile(filepath.Join(dir, "lib.rs"))
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(string(lib), "RateLimits::new()"); n != 1 {
			t.Errorf("%s/lib.rs makes %d registries, not 1", dir, n)
		}
		if !strings.Contains(string(lib), "RouterOptions { rate_limits: rate_limits.clone(), ..RouterOptions::default() }") {
			t.Errorf("%s/lib.rs does not mount the JSON API with the registry", dir)
		}
		for _, file := range []string{"procedures.rs", "pages.rs", "references.rs", "support.rs"} {
			data, err := os.ReadFile(filepath.Join(dir, file))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), "RateLimiter::per_minute") {
				t.Errorf("%s/%s makes a limiter of its own", dir, file)
			}
		}
	}
}

// TestProceduresKeepTheirRoutesRules does what TestTheCrateServesATopcoatApp
// does for fixture-controls-api with controlsAppTest: the webhook and the
// @requireService operation have no procedure path, the @allowService one
// has, a procedure answers its route's rate limit, body limit and timeout
// as a ProblemRecord, and the procedure's rate limit and the mounted JSON
// API's each count each client by the address Topcoat records for it. A
// page calls the @requireService operations as a service (D37, amended):
// their guards refuse an end user 401 service_unauthorized; a caller the
// reservation's from lists reserves for the signed-in reader, whom the
// implementation sees beside it, one it does not list is refused 403, and
// a signed-out page 401; a service the @allowService release's from lists
// stands in for the reader, and one it does not list goes on to the
// end-user step; and the reservation's form submits as a service.
func TestProceduresKeepTheirRoutesRules(t *testing.T) {
	cargoTestCrate(t, controlsService, controlsAppTest, `axum = "0.8.9"`)
}

// serviceCallsService is the extension's own fixture of an API whose
// operations ask for no end user: three only a service may call
// (@requireService), one of them on a route the service mounts itself.
const serviceCallsService = "fixture-service-calls-api"

// TestServiceCallsWithoutAnEndUser builds fixture-service-calls-api, whose
// crate has no PageAuthenticator: a @requireService operation's guard
// refuses an end user on the service step alone, and admit_as admits a
// service caller on it. The manual operation keeps its guard, whose doc
// names no service caller's guard, since AsService has no call or guard of
// an operation without an in-process call (D37, amended). cargo clippy and
// cargo test then run on the crate with serviceCallsAppTest: an end user's
// guards are refused 401, the listed caller reserves with no end user and
// an unlisted one is refused 403, any caller reindexes, and the JSON API
// refuses a request without a service credential.
func TestServiceCallsWithoutAnEndUser(t *testing.T) {
	files, _ := readCrate(t, registry.DefaultNaming(), serviceCallsService, rustOutputs())
	lib, operations := files["lib.rs"], files["operations.rs"]
	if strings.Contains(lib, "PageAuthenticator") {
		t.Error("lib.rs has a PageAuthenticator, though no operation asks for an end user")
	}
	for _, want := range []string{
		"async fn admit_as(cx: &Cx, operation: &OperationInfo, service: &ServiceCaller) -> Result<Option<Principal>, ApiError> {\n    let _ = cx;\n    operation.admit_service(Some(service)).map(|_| None)\n}",
		"pub fn client_key(cx: &Cx) -> String {",
	} {
		if !strings.Contains(lib, want) {
			t.Errorf("lib.rs lacks %q", want)
		}
	}
	for _, want := range []string{
		"pub async fn can_stock_reindex_stock(cx: &Cx) -> Result<Option<Principal>, ApiError> {\n    let _ = cx;\n    operations::STOCK_REINDEX_STOCK.admit_service(None).map(|_| None)\n}",
		"pub async fn can_stock_recount_stock(cx: &Cx) -> Result<Option<Principal>, ApiError> {\n    let _ = cx;\n    operations::STOCK_RECOUNT_STOCK.admit_service(None).map(|_| None)\n}",
		"signed in or not (D37, amended).\n/// It has no in-process call: the service mounts it (@manualRouteRegistration).\npub async fn can_stock_recount_stock(",
		"`as_service(caller).can_stock_reindex_stock(cx)` admits",
		"    pub async fn can_stock_reserve_stock(&self, cx: &Cx) -> Result<Option<Principal>, ApiError> {\n        crate::admit_as(cx, &operations::STOCK_RESERVE_STOCK, self.caller).await\n    }",
	} {
		if !strings.Contains(operations, want) {
			t.Errorf("operations.rs lacks %q", want)
		}
	}
	for _, absent := range []string{"as_service(caller).can_stock_recount_stock", "stock_recount_stock(&self", "pub async fn stock_recount_stock("} {
		if strings.Contains(operations, absent) {
			t.Errorf("operations.rs has %q, though the manual operation has no in-process call", absent)
		}
	}
	cargoTestCrate(t, serviceCallsService, serviceCallsAppTest)
}

// controlsCopy is a copy of fixture-controls-api whose schema edit changes.
func controlsCopy(t *testing.T, edit func(schema string) string) string {
	t.Helper()
	dir := filepath.Join(testpaths.TempDir(t), controlsService)
	for _, file := range []string{"schema.config.yaml", filepath.Join("src", "stock.schema.yaml")} {
		data, err := os.ReadFile(filepath.Join(serviceDir(controlsService), file))
		if err != nil {
			t.Fatal(err)
		}
		text := string(data)
		if strings.HasSuffix(file, "stock.schema.yaml") {
			edited := edit(text)
			if edited == text {
				t.Fatal("the edit changed nothing")
			}
			text = edited
		}
		path := filepath.Join(dir, file)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// TestControlsWithoutARateLimitBuild builds fixture-controls-api with its
// rate limits taken out, so its routes' controls are body limits and
// timeouts alone: once with the procedures, once with the pages and no
// procedures. Their layers take no limiter and lib.rs still writes
// client_key, which each layer names; cargo clippy and cargo test run on
// each crate.
func TestControlsWithoutARateLimitBuild(t *testing.T) {
	dir := controlsCopy(t, func(schema string) string {
		schema = strings.ReplaceAll(schema, "        middleware: { rateLimit: 2 }\n", "")
		return strings.ReplaceAll(schema, "rateLimit: 2, ", "")
	})
	data, err := os.ReadFile(filepath.Join(dir, "src", "stock.schema.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "rateLimit") {
		t.Fatalf("the copy keeps a rate limit:\n%s", data)
	}
	pages := livePagesOutputs()
	pages["topcoat"].(map[string]any)["procedures"] = false
	for _, c := range []struct {
		name, file string
		outputs    map[string]any
	}{
		{"procedures", "procedures.rs", rustOutputs()},
		{"pages", "pages.rs", pages},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := testpaths.TempDir(t)
			if _, err := buildDir(t, registry.DefaultNaming(), dir, root, c.outputs, nil); err != nil {
				t.Fatalf("build: %v", err)
			}
			read := func(file string) string {
				data, err := os.ReadFile(filepath.Join(topcoat.Dir(root, controlsService), "src", file))
				if err != nil {
					t.Fatal(err)
				}
				return string(data)
			}
			layer := read(c.file)
			for _, want := range []string{".body_limit_megabytes(", ".timeout_seconds("} {
				if !strings.Contains(layer, want) {
					t.Errorf("%s lacks %q", c.file, want)
				}
			}
			support := read("support.rs")
			for _, check := range []string{"limiter.take(&crate::client_key(cx))", "to_bytes(body, limit)", "tokio::time::timeout("} {
				if strings.Contains(layer, check) || strings.Count(support, check) != 1 {
					t.Errorf("%s must share the single %s check in support.rs", c.file, check)
				}
			}
			for _, absent := range []string{"rate_limiter(", "RateLimits"} {
				if strings.Contains(layer, absent) {
					t.Errorf("%s has %q, though no route has a rate limit", c.file, absent)
				}
			}
			if lib := read("lib.rs"); !strings.Contains(lib, "pub fn client_key(cx: &Cx) -> String {") {
				t.Errorf("lib.rs lacks client_key:\n%s", lib)
			}
			cargoTestCrateWith(t, controlsService, "#[test]\nfn builds() {}\n", crateOptions{outputs: c.outputs, dir: dir})
		})
	}
}

// cargoTestCrate builds service's crates with the Topcoat crate on, adds
// test as tests/app.rs of the Topcoat crate, beside tests/support/enter.rs
// (enterHelper), with devDeps beside the dev-dependencies every test has,
// and runs cargo clippy with warnings denied, then cargo test, on it.
func cargoTestCrate(t *testing.T, service, test string, devDeps ...string) {
	t.Helper()
	var options crateOptions
	for _, dep := range devDeps {
		options.devDependencies += dep + "\n"
	}
	cargoTestCrateWith(t, service, test, options)
}

// crateOptions are what a test of the Topcoat crate adds to its build: the
// crate's features, which clippy and cargo test turn on, lines of the
// manifest's [dev-dependencies], files of tests/ beside app.rs and
// support/enter.rs, by slash path, the config's outputs when they are not
// outputsOf the service's, the service's directory when it is a test's
// own copy of the fixture, and the dependencies whose Rust types crates
// its crates build against, each built into the same output root first,
// as build --with-deps builds them, with depOutputs as its outputs when
// the test gives them (its API and Topcoat crates, say), else its types
// alone. table is the body of superschematic.toml's [extension.topcoat],
// under which every crate is built. appends are text added to the end of
// the crate's own files, by slash path from the crate's directory, such as
// a unit test module that reaches a module's private items.
type crateOptions struct {
	features        []string
	devDependencies string
	files           map[string]string
	appends         map[string]string
	outputs         map[string]any
	dir             string
	dependencies    []string
	depOutputs      map[string]map[string]any
	table           string
	// before are services built into the root first, each with its
	// outputs: a database whose Rust types the crate depends on.
	before map[string]map[string]any
}

// outputsOf are a fixture's outputs in the tests that build every fixture
// alike: rustOutputs, with the pages on, their lists live, for
// fixture-pages-api and fixture-console-api, and the pages on for
// fixture-identity-pages-api and fixture-paged-api, the fixtures whose
// crates have them.
func outputsOf(service string) map[string]any {
	switch service {
	case pagesService, consoleService:
		return livePagesOutputs()
	case identityPagesService, pagedService, panelsService:
		return pagesOutputs()
	}
	return rustOutputs()
}

// enterHelper is where every test of a Topcoat crate finds
// testdata/enter.rs, the HTML implicit-submission rule (D44, amended),
// under tests/: its app.rs declares `#[path = "support/enter.rs"] mod
// enter;` and holds every HTML page it reads to the rule.
const enterHelper = "support/enter.rs"

// cargoTestCrateWith is cargoTestCrate with options.
func cargoTestCrateWith(t *testing.T, service, test string, options crateOptions) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available")
	}
	root := testpaths.TempDir(t)
	outputs := options.outputs
	if outputs == nil {
		outputs = outputsOf(service)
	}
	for dep, depOutputs := range options.before {
		if _, err := buildService(t, dep, root, depOutputs); err != nil {
			t.Fatalf("build %s: %v", dep, err)
		}
	}
	source := options.dir
	if source == "" {
		source = serviceDir(service)
	}
	names := registry.DefaultNaming()
	if options.table != "" {
		var err error
		if names, err = registry.ParseNaming([]byte("[extension.topcoat]\n"+options.table), "superschematic.toml"); err != nil {
			t.Fatalf("ParseNaming: %v", err)
		}
	}
	depOutputs := map[string]map[string]any{}
	for _, dep := range options.dependencies {
		built, ok := options.depOutputs[dep]
		if !ok {
			built = map[string]any{"types": map[string]any{"rust": map[string]any{"enabled": true}}}
		}
		depOutputs[dep] = built
		if _, err := buildIn(t, buildSpec{names: names, dir: dependencyDir(source, dep), root: root, outputs: built}); err != nil {
			t.Fatalf("build %s, a dependency of %s: %v", dep, service, err)
		}
	}
	if _, err := buildIn(t, buildSpec{names: names, dir: source, root: root, outputs: outputs, depOutputs: depOutputs}); err != nil {
		t.Fatalf("build %s: %v", service, err)
	}
	dir := topcoat.Dir(root, service)
	manifest, err := os.ReadFile(filepath.Join(dir, "Cargo.toml"))
	if err != nil {
		t.Fatal(err)
	}
	manifest = append(manifest, []byte(`
[dev-dependencies]
async-trait = "0.1.89"
http = "1"
tokio = { version = "1.52.2", features = ["macros", "rt-multi-thread"] }
`+options.devDependencies)...)
	if err := os.WriteFile(filepath.Join(dir, "Cargo.toml"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tests", "app.rs"), []byte(test), 0o644); err != nil {
		t.Fatal(err)
	}
	enter, err := os.ReadFile(filepath.Join("testdata", "enter.rs"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{enterHelper: string(enter)}
	for name, content := range options.files {
		files[name] = content
	}
	for name, content := range files {
		path := filepath.Join(dir, "tests", filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range options.appends {
		path := filepath.Join(dir, filepath.FromSlash(name))
		source, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(source, content...), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(t.TempDir(), "target")
	}
	var features []string
	if len(options.features) > 0 {
		features = []string{"--features", strings.Join(options.features, ",")}
	}
	for _, args := range [][]string{
		append(append([]string{"clippy", "--quiet", "--all-targets"}, features...), "--", "-D", "warnings"),
		append([]string{"test", "--quiet"}, features...),
	} {
		cmd := exec.Command(cargo, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("cargo %s on the Topcoat crate of %s: %v\n%s", args[0], service, err, out)
		}
	}
}

// userRoutesService is the loader's fixture whose users are the core user
// model's (D50): its authDb, fixture-user-model-db, has the User and
// UserRole tables, and it serves the session and administration routes.
const userRoutesService = "fixture-user-routes-api"

// TestIdentityPagesShareTheAPISession builds fixture-user-routes-api's
// crates over the authDb's SQLite DDL and runs identityAppTest: a user
// signs in through the mounted JSON API, with the session cookie or a
// bearer token, and an IdentityPageAuthenticator page then admits them as
// the API does; a page refuses another site's cookie request, and a page
// whose cookie the API's logout ended clears it.
func TestIdentityPagesShareTheAPISession(t *testing.T) {
	ddl, err := os.ReadFile("../../runtime/http/testdata/identity/sqlite/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	cargoTestCrateWith(t, userRoutesService, identityAppTest, crateOptions{
		features:        []string{"identity-sqlite"},
		devDependencies: `rusqlite = { version = "0.40.2", features = ["bundled"] }` + "\n",
		files:           map[string]string{"identity.sql": string(ddl)},
	})
}

// TestPublicImportsOnly holds the extension to the D10 promise: it imports
// the public packages and the IR, never an internal package of the core.
func TestPublicImportsOnly(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			path, _ := strconv.Unquote(imp.Path.Value)
			if strings.HasPrefix(path, "github.com/parable-work/superschematic/internal") {
				t.Errorf("%s imports %s; an extension uses the public packages only", file, path)
			}
		}
	}
}

// topcoatAppTest is tests/app.rs of fixture-api's Topcoat crate.
const topcoatAppTest = `use std::sync::Arc;

use async_trait::async_trait;
use http::request::Parts;
use schemas_fixture_api_topcoat::api::runtime::{ApiError, Authenticator, Principal, RequestContext};
use schemas_fixture_api_topcoat::api::{
    types, Implementations, SessionImplementation, TenantCreateTenantArgs, TenantGetTenantArgs, TenantImplementation,
    TenantListTenantsArgs, TenantUpdateSecretArgs,
};
use schemas_fixture_api_topcoat::forms::TenantGetTenantArgsForm;
use schemas_fixture_api_topcoat::procedures::{self, TenantCreateTenantArgsRecord, TenantGetTenantArgsRecord};
use schemas_fixture_api_topcoat::records::{CreateTenantInputRecord, TenantViewRecord};
use schemas_fixture_api_topcoat::{operations, PageAuthenticator, RouterBuilderFixtureApiExt};
use topcoat::context::Cx;
use topcoat::router::{page, to_bytes, Body, Router, RouterBuilderDiscoverExt, StatusCode};
use topcoat::view::{view, View};

#[path = "support/enter.rs"]
mod enter;

// The API's own authenticator, for requests to the mounted JSON API.
struct NoRequests;

#[async_trait]
impl Authenticator for NoRequests {
    async fn authenticate(&self, _request: &Parts) -> Result<Option<Principal>, ApiError> {
        Ok(None)
    }
}

// The page's caller: the same one for every page of the app.
struct Caller(Option<Principal>);

#[async_trait]
impl PageAuthenticator for Caller {
    async fn principal(&self, _cx: &Cx) -> Result<Option<Principal>, ApiError> {
        Ok(self.0.clone())
    }
}

struct Tenants;

fn uuid(text: &str) -> types::IdentityUUID {
    serde_json::from_value(serde_json::json!(text)).unwrap()
}

fn tenant(name: &str, label: &str) -> types::TenantView {
    types::TenantView { id: uuid("1"), name: name.to_string(), user_count: 3.0, internal_debug_label: label.to_string() }
}

#[async_trait]
impl SessionImplementation for Tenants {
    async fn current_tenant(&self, _ctx: RequestContext) -> Result<types::TenantView, ApiError> {
        Ok(tenant("me", ""))
    }
}

#[async_trait]
impl TenantImplementation for Tenants {
    async fn list_tenants(&self, _ctx: RequestContext, _args: TenantListTenantsArgs) -> Result<Vec<types::TenantView>, ApiError> {
        Ok(vec![])
    }
    async fn create_tenant(&self, ctx: RequestContext, args: TenantCreateTenantArgs) -> Result<types::TenantView, ApiError> {
        let caller = ctx.principal.map(|principal| principal.subject).unwrap_or_default();
        Ok(tenant(&args.input.name, &caller))
    }
    async fn get_tenant(&self, _ctx: RequestContext, _args: TenantGetTenantArgs) -> Result<types::TenantView, ApiError> {
        Ok(tenant("got", ""))
    }
    async fn update_secret(&self, _ctx: RequestContext, _args: TenantUpdateSecretArgs) -> Result<types::TenantView, ApiError> {
        Ok(tenant("updated", ""))
    }
}

fn outcome(result: Result<types::TenantView, ApiError>) -> String {
    match result {
        Ok(view) => format!("created {} by {}", view.name, view.internal_debug_label),
        Err(err) => err.to_string(),
    }
}

async fn create(cx: &Cx, name: &str) -> String {
    let args = TenantCreateTenantArgs { input: types::CreateTenantInput { name: name.to_string(), slug: "acme".to_string() } };
    outcome(operations::tenant_create_tenant(cx, args).await)
}

#[page(POST "/tenants")]
async fn create_tenant(cx: &Cx) -> topcoat::Result<impl View> {
    let said = create(cx, "Acme").await;
    Ok(view! { <p>(said)</p> })
}

#[page(POST "/tenants/short")]
async fn create_short_tenant(cx: &Cx) -> topcoat::Result<impl View> {
    let said = create(cx, "a").await;
    Ok(view! { <p>(said)</p> })
}

#[page("/tenants/readable")]
async fn readable(cx: &Cx) -> topcoat::Result<impl View> {
    let said = match operations::can_tenant_list_tenants(cx).await {
        Ok(caller) => format!("readable by {}", caller.map(|caller| caller.subject).unwrap_or_default()),
        Err(err) => err.to_string(),
    };
    Ok(view! { <p>(said)</p> })
}

// A procedure's body, from a page: the problem as status, code and each
// field error's path and rule, or the result.
fn problem(result: Result<TenantViewRecord, procedures::ProblemRecord>) -> String {
    match result {
        Ok(tenant) => format!("created {}", tenant.name),
        Err(problem) => {
            let fields: Vec<String> = problem.errors.iter().map(|error| format!("{}:{}", error.path, error.validator)).collect();
            format!("{} {} [{}]", problem.status, problem.code, fields.join(","))
        }
    }
}

async fn create_through_procedure(cx: &Cx, name: &str) -> String {
    let args = TenantCreateTenantArgsRecord { input: CreateTenantInputRecord { name: name.to_string(), slug: "acme".to_string() } };
    problem(procedures::call_tenant_create_tenant(cx, args).await)
}

#[page(POST "/procedures/create")]
async fn procedure_create(cx: &Cx) -> topcoat::Result<impl View> {
    let said = create_through_procedure(cx, "Acme").await;
    Ok(view! { <p>(said)</p> })
}

#[page(POST "/procedures/create-short")]
async fn procedure_create_short(cx: &Cx) -> topcoat::Result<impl View> {
    let said = create_through_procedure(cx, "a").await;
    Ok(view! { <p>(said)</p> })
}

// Gets a tenant through its argument form, a filter read from the query:
// the result, or the refusal's status, the form's messages and the
// controls that have one.
#[page("/tenants/by-form")]
async fn get_by_form(cx: &Cx) -> topcoat::Result<impl View> {
    let (status, said) = match TenantGetTenantArgsForm::from_query(cx)?.submit(cx).await {
        Ok(tenant) => (StatusCode::OK, format!("got {}", tenant.name)),
        Err(refused) => {
            let fields: Vec<&String> = refused.errors.fields.keys().collect();
            (refused.status, format!("{} {fields:?}", refused.errors.form.join("; ")))
        }
    };
    Ok(view! {
        (status)
        <p>(said)</p>
    })
}

#[page(POST "/procedures/get-unparsed")]
async fn procedure_get_unparsed(cx: &Cx) -> topcoat::Result<impl View> {
    let args = TenantGetTenantArgsRecord { id: "not a uuid!".to_string(), include_archived: false };
    let said = problem(procedures::call_tenant_get_tenant(cx, args).await);
    Ok(view! { <p>(said)</p> })
}

// The app registers its pages and the crate's procedures by discovery.
fn app(caller: Option<Principal>) -> Router {
    let implementations =
        Implementations { session: Arc::new(Tenants), tenant: Arc::new(Tenants), authenticator: Arc::new(NoRequests) };
    Router::builder().discover().fixture_api(implementations, Caller(caller)).build()
}

async fn send(router: &Router, method: &str, uri: &str) -> (StatusCode, String) {
    let request = http::Request::builder().method(method).uri(uri).body(Body::empty()).unwrap();
    let response = router.handle(request).await;
    let (status, headers) = (response.status(), response.headers().clone());
    let bytes = to_bytes(response.into_body(), usize::MAX).await.unwrap();
    let body = String::from_utf8(bytes.to_vec()).unwrap();
    enter::check_page(uri, &headers, &body);
    (status, body)
}

#[tokio::test]
async fn a_page_calls_an_operation_by_its_route_rules() {
    let (status, body) = send(&app(None), "POST", "/tenants").await;
    assert_eq!(status, StatusCode::OK);
    assert!(body.contains("401 unauthorized: Authentication required"), "{body}");

    let reader = Some(Principal::new("ada", ["tenants.read"]));
    let (_, body) = send(&app(reader.clone()), "POST", "/tenants").await;
    assert!(body.contains("403 forbidden: Insufficient permissions"), "{body}");

    let writer = Some(Principal::new("ada", ["tenants"]));
    let (_, body) = send(&app(writer.clone()), "POST", "/tenants/short").await;
    assert!(body.contains("400 bad_request: Request body does not match the declared input"), "{body}");

    let (_, body) = send(&app(writer), "POST", "/tenants").await;
    assert!(body.contains("created Acme by ada"), "{body}");

    let (_, body) = send(&app(reader), "GET", "/tenants/readable").await;
    assert!(body.contains("readable by ada"), "{body}");
    let (_, body) = send(&app(None), "GET", "/tenants/readable").await;
    assert!(body.contains("401 unauthorized"), "{body}");
}

#[tokio::test]
async fn a_forms_submit_keeps_the_routes_status() {
    let query = "/tenants/by-form?id=1&includeArchived=false";
    let (status, body) = send(&app(None), "GET", query).await;
    assert_eq!(status, StatusCode::UNAUTHORIZED, "{body}");
    assert!(body.contains("Authentication required []"), "{body}");
    let (status, body) = send(&app(Some(Principal::new("ada", ["tenants.write"]))), "GET", query).await;
    assert_eq!(status, StatusCode::FORBIDDEN, "{body}");
    assert!(body.contains("Insufficient permissions []"), "{body}");
    let reader = Some(Principal::new("ada", ["tenants.read"]));
    let (status, body) = send(&app(reader.clone()), "GET", query).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert!(body.contains("got got"), "{body}");
    // A form parse refuses is 422, whoever sends it.
    let (status, body) = send(&app(reader), "GET", "/tenants/by-form?id=1&includeArchived=maybe").await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{body}");
    assert!(body.contains(r#"[&quot;includeArchived&quot;]"#) || body.contains(r#"["includeArchived"]"#), "{body}");
    let (status, _) = send(&app(None), "GET", "/tenants/by-form?id=1").await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY);
}

#[tokio::test]
async fn a_procedure_answers_a_refusal_as_a_record() {
    let writer = Some(Principal::new("ada", ["tenants"]));
    let (_, body) = send(&app(writer.clone()), "POST", "/procedures/create").await;
    assert!(body.contains("created Acme"), "{body}");
    let (_, body) = send(&app(writer.clone()), "POST", "/procedures/create-short").await;
    assert!(body.contains("400 bad_request [name:minLength]"), "{body}");
    let (_, body) = send(&app(None), "POST", "/procedures/create").await;
    assert!(body.contains("401 unauthorized []"), "{body}");
    let (_, body) = send(&app(writer), "POST", "/procedures/get-unparsed").await;
    assert!(body.contains("400 bad_request [id:type]"), "{body}");
}

#[tokio::test]
async fn the_procedures_are_discovered_on_their_paths() {
    // Registered: the procedure refuses a body that is not its JSON,
    // rather than the router answering 404.
    let (status, _) = send(&app(None), "POST", "/_superschematic/fixture-api/tenant/create-tenant").await;
    assert_eq!(status, StatusCode::BAD_REQUEST);
    let (status, _) = send(&app(None), "GET", "/_superschematic/fixture-api/tenant/create-tenant").await;
    assert_eq!(status, StatusCode::METHOD_NOT_ALLOWED);
    let (status, _) = send(&app(None), "POST", "/_superschematic/fixture-api/tenant/no-such-operation").await;
    assert_eq!(status, StatusCode::NOT_FOUND);
}

#[tokio::test]
async fn the_json_api_is_mounted() {
    let (status, body) = send(&app(None), "GET", "/api/openapi.json").await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert!(body.contains("\"openapi\""), "{body}");
    let (status, body) = send(&app(None), "GET", "/api/tenants?ids=1").await;
    assert_eq!(status, StatusCode::UNAUTHORIZED, "{body}");
}

#[test]
fn a_record_mirrors_a_result_without_its_hidden_field() {
    let record = TenantViewRecord::from(tenant("Acme", "internal"));
    assert_eq!(
        record,
        TenantViewRecord { id: uuid("1").to_string(), name: "Acme".to_string(), user_count: 3.0 }
    );
}
`

// nestedRecordsTest is tests/app.rs of fixture-nested-arrays-api's Topcoat
// crate.
const nestedRecordsTest = `use std::sync::Arc;

use async_trait::async_trait;
use schemas_fixture_nested_arrays_api_topcoat::api::runtime::{ApiError, RequestContext};
use schemas_fixture_nested_arrays_api_topcoat::api::{
    types, GridGetGridArgs, GridGridLabelsArgs, GridImplementation, GridReplaceLabelsArgs, GridSaveGridArgs, Implementations,
};
use schemas_fixture_nested_arrays_api_topcoat::records::{GridViewRecord, PointRecord};
use schemas_fixture_nested_arrays_api_topcoat::{operations, RouterBuilderFixtureNestedArraysApiExt};
use topcoat::context::Cx;
use topcoat::router::{page, to_bytes, Body, Router, StatusCode};
use topcoat::view::{view, View};

#[path = "support/enter.rs"]
mod enter;

struct Grids;

fn grid() -> types::GridView {
    serde_json::from_value(serde_json::json!({
        "id": "1",
        "labels": [["a", "b"], []],
        "shades": [["dark"]],
        "polygons": [[{"x": 1.0, "y": 2.0}], []],
        "weights": null,
    }))
    .unwrap()
}

#[async_trait]
impl GridImplementation for Grids {
    async fn save_grid(&self, _ctx: RequestContext, _args: GridSaveGridArgs) -> Result<types::GridView, ApiError> {
        Ok(grid())
    }
    async fn replace_labels(&self, _ctx: RequestContext, _args: GridReplaceLabelsArgs) -> Result<types::GridView, ApiError> {
        Ok(grid())
    }
    async fn get_grid(&self, ctx: RequestContext, _args: GridGetGridArgs) -> Result<types::GridView, ApiError> {
        assert!(ctx.principal.is_none());
        Ok(grid())
    }
    async fn grid_labels(&self, _ctx: RequestContext, _args: GridGridLabelsArgs) -> Result<Vec<Vec<String>>, ApiError> {
        Ok(vec![])
    }
}

#[page("/grid")]
async fn show_grid(cx: &Cx) -> topcoat::Result<impl View> {
    let args = GridGetGridArgs { id: grid().id };
    let record = GridViewRecord::from(operations::grid_get_grid(cx, args).await?);
    let first = record.labels.first().cloned().unwrap_or_default().join(",");
    Ok(view! { <p>(first)</p> })
}

#[tokio::test]
async fn a_page_calls_an_operation_that_needs_no_caller() {
    let router = Router::builder().page(show_grid).fixture_nested_arrays_api(Implementations { grid: Arc::new(Grids) }).build();
    let request = http::Request::builder().uri("/grid").body(Body::empty()).unwrap();
    let response = router.handle(request).await;
    assert_eq!(response.status(), StatusCode::OK);
    let headers = response.headers().clone();
    let body = String::from_utf8(to_bytes(response.into_body(), usize::MAX).await.unwrap().to_vec()).unwrap();
    enter::check_page("/grid", &headers, &body);
    assert!(body.contains("<p>a,b</p>"));
}

#[test]
fn a_record_holds_nested_lists_of_records() {
    let record = GridViewRecord::from(grid());
    assert_eq!(record.labels, vec![vec!["a".to_string(), "b".to_string()], vec![]]);
    assert_eq!(record.shades, vec![vec!["dark".to_string()]]);
    assert_eq!(record.polygons, vec![vec![PointRecord { x: 1.0, y: 2.0 }], vec![]]);
    assert_eq!(record.weights, None);
}
`

// formsAppTest is tests/app.rs of fixture-forms-api's Topcoat crate.
const formsAppTest = `use std::sync::{Arc, Mutex};

use async_trait::async_trait;
use schemas_fixture_forms_api_topcoat::api::runtime::{ApiError, RequestContext};
use schemas_fixture_forms_api_topcoat::api::{
    types, AccountAnnotateArgs, AccountDraftNoteArgs, AccountImplementation, AccountRotateKeyArgs, AccountSignUpArgs, BookingBookArgs, BookingImplementation,
    Implementations,
};
use schemas_fixture_forms_api_topcoat::forms::{
    account_annotate_args_fields, account_draft_note_args_fields, booking_input_fields, signup_input_fields, AccountAnnotateArgsForm,
    AccountDraftNoteArgsForm, BookingInputForm, Choices, FormErrors, NoteInputForm, RoomRequestForm, SignupInputForm,
};
use schemas_fixture_forms_api_topcoat::records::AccountKeyRecord;
use schemas_fixture_forms_api_topcoat::{operations, RouterBuilderFixtureFormsApiExt};
use serde_json::json;
use topcoat::context::Cx;
use topcoat::router::content::Form;
use topcoat::router::error::see_other;
use topcoat::router::{header, page, to_bytes, Body, Router, StatusCode};
use topcoat::view::{view, View};

#[path = "support/enter.rs"]
mod enter;

const GARDEN: &str = "8d1f6c9e-0000-4000-8000-000000000001";
const ATTIC: &str = "8d1f6c9e-0000-4000-8000-000000000002";
const BOOKED: &str = "8d1f6c9e-0000-4000-8000-000000000003";
const ACCOUNT: &str = "8d1f6c9e-0000-4000-8000-000000000004";

struct Accounts;

#[async_trait]
impl AccountImplementation for Accounts {
    async fn sign_up(&self, _ctx: RequestContext, args: AccountSignUpArgs) -> Result<types::AccountView, ApiError> {
        let input = args.input;
        if input.email == "taken@example.com" {
            return Err(ApiError::conflict("That email is taken")
                .with_errors(json!({"email": [{"validator": "unique", "message": "is taken"}]})));
        }
        Ok(types::AccountView {
            id: serde_json::from_value(json!("1")).unwrap(),
            email: input.email,
            display_name: input.display_name,
            plan: input.plan,
            seats: input.seats,
            newsletter: input.newsletter.unwrap_or_default(),
        })
    }
    async fn annotate(&self, _ctx: RequestContext, _args: AccountAnnotateArgs) -> Result<types::AccountView, ApiError> {
        Err(ApiError::not_implemented("annotate"))
    }
    async fn draft_note(&self, _ctx: RequestContext, _args: AccountDraftNoteArgs) -> Result<types::AccountView, ApiError> {
        Err(ApiError::not_implemented("draft_note"))
    }
    async fn rotate_key(&self, _ctx: RequestContext, _args: AccountRotateKeyArgs) -> Result<types::AccountKey, ApiError> {
        Err(ApiError::not_implemented("rotateKey"))
    }
}

/// Bookings keeps each input the operation is called with, and refuses a
/// booked room at its row.
#[derive(Clone, Default)]
struct Bookings {
    calls: Arc<Mutex<Vec<types::BookingInput>>>,
}

#[async_trait]
impl BookingImplementation for Bookings {
    async fn book(&self, _ctx: RequestContext, args: BookingBookArgs) -> Result<types::BookingView, ApiError> {
        let input = args.input;
        self.calls.lock().unwrap().push(input.clone());
        if let Some(index) = input.rooms.iter().position(|room| room.room_id == uuid(BOOKED)) {
            let mut errors = serde_json::Map::new();
            errors.insert(format!("rooms[{index}]"), json!({"roomId": [{"validator": "available", "message": "is booked"}]}));
            return Err(ApiError::conflict("That room is booked").with_errors(serde_json::Value::Object(errors)));
        }
        Ok(types::BookingView { id: uuid(GARDEN), rooms: input.rooms.len() as f64 })
    }
}

fn uuid(text: &str) -> types::IdentityUUID {
    serde_json::from_value(json!(text)).unwrap()
}

#[page("/signup")]
async fn signup_form(cx: &Cx) -> topcoat::Result<impl View> {
    Ok(view! { <form method="post">signup_input_fields()<button type="submit">"Sign up"</button></form> })
}

#[page(POST "/signup")]
async fn sign_up(cx: &Cx, Form(form): Form<SignupInputForm>) -> topcoat::Result<impl View> {
    let errors = match form.parse() {
        Ok(input) => match operations::account_sign_up(cx, AccountSignUpArgs { input }).await {
            Ok(_) => return Err(see_other("/welcome").into()),
            Err(err) => FormErrors::from_api(&err),
        },
        Err(errors) => errors,
    };
    Ok(view! {
        (StatusCode::UNPROCESSABLE_ENTITY)
        <form method="post">signup_input_fields(form: form, errors: errors)<button type="submit">"Sign up"</button></form>
    })
}

#[page("/book")]
async fn booking_form(cx: &Cx) -> topcoat::Result<impl View> {
    Ok(view! { <form method="post">booking_input_fields()<button type="submit">"Book"</button></form> })
}

/// The booking form with the rooms a page offers: every row's, and the
/// second row's own, and a row holding a room no choice is.
#[page("/book/choices")]
async fn booking_form_with_choices(cx: &Cx) -> topcoat::Result<impl View> {
    let mut form = BookingInputForm::new();
    form.rooms.push(RoomRequestForm::new());
    form.rooms.push(RoomRequestForm { room_id: Some(BOOKED.to_owned()), ..RoomRequestForm::new() });
    let choices = Choices::new()
        .with("rooms.roomId", [(GARDEN, "Garden room"), (ATTIC, "Attic")])
        .with("rooms[1].roomId", [(ATTIC, "Attic, the last one")])
        .with("deposit", [("2500", "GBP 25.00"), ("5000", "GBP 50.00")])
        .with("extraCharge", [("450", "Late checkout")]);
    Ok(view! { <form method="post">booking_input_fields(form: form, choices: choices)</form> })
}

/// A row button renders the form again with its rows; any other post
/// books, and a refusal renders the form again, 422, as sent.
#[page(POST "/book")]
async fn book(cx: &Cx, Form(form): Form<BookingInputForm>) -> topcoat::Result<impl View> {
    let mut form = form;
    let (status, errors) = if form.apply_action() {
        (StatusCode::OK, FormErrors::default())
    } else {
        match form.parse() {
            Ok(input) => match operations::booking_book(cx, BookingBookArgs { input }).await {
                Ok(_) => return Err(see_other("/booked").into()),
                Err(err) => (StatusCode::UNPROCESSABLE_ENTITY, FormErrors::from_api(&err)),
            },
            Err(errors) => (StatusCode::UNPROCESSABLE_ENTITY, errors),
        }
    };
    Ok(view! {
        (status)
        <form method="post">booking_input_fields(form: form, errors: errors)</form>
    })
}

/// The annotate form, its input's fields beside the account's id: the
/// note's text, a textarea by its multiline hint, and its tags, rows.
#[page("/annotate")]
async fn annotate_form(cx: &Cx) -> topcoat::Result<impl View> {
    let form = AccountAnnotateArgsForm::new(ACCOUNT);
    Ok(view! { <form method="post">account_annotate_args_fields(form: form)<button type="submit">"Save the note"</button></form> })
}

/// A row button renders the annotate form again with its rows; any other
/// post annotates, which the account refuses, and renders it again with the
/// refusal's status.
#[page(POST "/annotate")]
async fn annotate(cx: &Cx, Form(form): Form<AccountAnnotateArgsForm>) -> topcoat::Result<impl View> {
    let mut form = form;
    let (status, errors) = if form.apply_action() {
        (StatusCode::OK, FormErrors::default())
    } else {
        match form.submit(cx).await {
            Ok(_) => return Err(see_other("/annotated").into()),
            Err(refused) => (refused.status, refused.errors),
        }
    };
    Ok(view! {
        (status)
        <form method="post">account_annotate_args_fields(form: form, errors: errors)<button type="submit">"Save the note"</button></form>
    })
}

/// The draft form, whose input is optional, with its tag rows; a row
/// button renders it again.
#[page("/draft")]
async fn draft_form(cx: &Cx) -> topcoat::Result<impl View> {
    let form = AccountDraftNoteArgsForm::new(ACCOUNT);
    Ok(view! { <form method="post">account_draft_note_args_fields(form: form)<button type="submit">"Save the draft"</button></form> })
}

#[page(POST "/draft")]
async fn draft(cx: &Cx, Form(form): Form<AccountDraftNoteArgsForm>) -> topcoat::Result<impl View> {
    let mut form = form;
    form.apply_action();
    Ok(view! { <form method="post">account_draft_note_args_fields(form: form)<button type="submit">"Save the draft"</button></form> })
}

fn app(bookings: Bookings) -> Router {
    Router::builder()
        .page(signup_form)
        .page(sign_up)
        .page(booking_form)
        .page(booking_form_with_choices)
        .page(book)
        .page(annotate_form)
        .page(annotate)
        .page(draft_form)
        .page(draft)
        .fixture_forms_api(Implementations { account: Arc::new(Accounts), booking: Arc::new(bookings) })
        .build()
}

async fn send_to(router: &Router, request: http::Request<Body>) -> (StatusCode, http::HeaderMap, String) {
    let uri = request.uri().to_string();
    let response = router.handle(request).await;
    let (status, headers) = (response.status(), response.headers().clone());
    let bytes = to_bytes(response.into_body(), usize::MAX).await.unwrap();
    let html = String::from_utf8(bytes.to_vec()).unwrap();
    enter::check_page(&uri, &headers, &html);
    (status, headers, html)
}

async fn send(request: http::Request<Body>) -> (StatusCode, http::HeaderMap, String) {
    send_to(&app(Bookings::default()), request).await
}

async fn get(uri: &str) -> (StatusCode, http::HeaderMap, String) {
    send(http::Request::builder().uri(uri).body(Body::empty()).unwrap()).await
}

fn post_request(path: &str, body: &str) -> http::Request<Body> {
    http::Request::builder()
        .method("POST")
        .uri(path)
        .header(header::CONTENT_TYPE, "application/x-www-form-urlencoded")
        .body(Body::from(body.to_owned()))
        .unwrap()
}

async fn post(body: &str) -> (StatusCode, http::HeaderMap, String) {
    send(post_request("/signup", body)).await
}

/// Pairs as a browser encodes them, brackets included.
fn encode(pairs: &[(&str, &str)]) -> String {
    let escape = |text: &str| {
        text.bytes()
            .map(|byte| match byte {
                b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'_' | b'.' | b'~' => (byte as char).to_string(),
                b' ' => "+".to_string(),
                _ => format!("%{byte:02X}"),
            })
            .collect::<String>()
    };
    pairs.iter().map(|(name, value)| format!("{}={}", escape(name), escape(value))).collect::<Vec<_>>().join("&")
}

/// Posts a booking form to a fresh app, and the inputs the operation was
/// called with.
async fn book_with(pairs: &[(&str, &str)]) -> (StatusCode, http::HeaderMap, String, Vec<types::BookingInput>) {
    let bookings = Bookings::default();
    let (status, headers, html) = send_to(&app(bookings.clone()), post_request("/book", &encode(pairs))).await;
    let calls = bookings.calls.lock().unwrap().clone();
    (status, headers, html, calls)
}

/// The markup of the control called name, from its label to its last
/// error: the field's div.
fn control<'a>(html: &'a str, name: &str) -> &'a str {
    let at = html.find(&format!(r#"name="{name}""#)).unwrap_or_else(|| panic!("no control {name} in {html}"));
    let start = html[..at].rfind(r#"<div class="field"#).unwrap();
    let end = at + html[at..].find("</div>").unwrap();
    &html[start..end]
}

/// A valid booking: a guest, two rooms, the amenities, a date, a time, a
/// date-time, a secret, JSON values, and a blank optional billing address.
fn booking() -> Vec<(&'static str, &'static str)> {
    vec![
        ("guest.name", "Ada Lovelace"),
        ("guest.email", "ada@example.com"),
        ("guest.phone", ""),
        ("billing.line1", ""),
        ("billing.city", ""),
        ("billing.postcode", ""),
        ("rooms[0]", ""),
        ("rooms[0].roomId", GARDEN),
        ("rooms[0].adults", "2"),
        ("rooms[0].extras", "wifi"),
        ("rooms[1]", ""),
        ("rooms[1].roomId", ATTIC),
        ("rooms[1].adults", "1"),
        ("amenities", "wifi"),
        ("amenities", "late_checkout"),
        ("arrival", "2026-10-12"),
        ("checkIn", "15:30"),
        ("holdUntil", "2026-10-09T14:30"),
        ("doorCode", "4321"),
        ("currency", "GBP"),
        ("preferences", r#"{"quiet": true}"#),
        ("labels", r#"{"vip": "yes"}"#),
    ]
}

/// booking() with changes: each name's value replaced, or added.
fn booking_with(changes: &[(&'static str, &'static str)]) -> Vec<(&'static str, &'static str)> {
    let mut pairs = booking();
    for (name, value) in changes {
        match pairs.iter_mut().find(|(sent, _)| sent == name) {
            Some(pair) => pair.1 = value,
            None => pairs.push((name, value)),
        }
    }
    pairs
}

#[tokio::test]
async fn the_form_renders_its_rules_as_attributes() {
    let (status, _, html) = send(http::Request::builder().uri("/signup").body(Body::empty()).unwrap()).await;
    assert_eq!(status, StatusCode::OK);
    for want in [
        r#"name="email" type="email" required="" maxlength="255""#,
        r#"<label for="signup-input-display-name">Display name</label>"#,
        r#"type="text" required="" minlength="2" maxlength="40" placeholder="Ada Lovelace""#,
        r#"pattern="^[a-z0-9]+$""#,
        r#"name="website" type="url""#,
        r#"type="number" step="1" min="1" max="50""#,
        r#"type="number" step="any""#,
        r#"<option value="pro">Pro</option>"#,
        r#"name="newsletter" type="checkbox""#,
    ] {
        assert!(html.contains(want), "missing {want} in {html}");
    }
    assert!(!html.contains("pattern=\"^[a-zA-Z0-9._%+-]"), "an email input carries the scalar's pattern: {html}");
    assert!(!html.contains("_action"), "a form without rows has row buttons: {html}");
}

#[tokio::test]
async fn a_post_that_breaks_a_rule_renders_again_with_its_errors() {
    let (status, _, html) = post("email=ada%40example.com&displayName=Ada&plan=pro&seats=many&newsletter=on").await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{html}");
    assert!(html.contains("must be a whole number"), "{html}");
    assert!(html.contains(r#"value="many""#), "{html}");
    assert!(html.contains(r#"<option value="pro" selected="">"#), "{html}");
    assert!(html.contains(r#"type="checkbox" checked="""#), "{html}");

    let (status, _, html) = post("email=ada%40example.com&displayName=A&plan=pro&seats=3").await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{html}");
    assert!(html.contains("at least 2"), "{html}");
    assert!(html.contains(r#"value="A" aria-invalid="true""#), "{html}");

    let (status, _, html) = post("email=taken%40example.com&displayName=Ada&plan=free").await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{html}");
    assert!(html.contains("is taken"), "{html}");
}

#[tokio::test]
async fn a_valid_post_signs_up() {
    let (status, headers, _) = post("email=ada%40example.com&displayName=Ada&plan=free&seats=3&budget=12.5").await;
    assert_eq!(status, StatusCode::SEE_OTHER);
    assert_eq!(headers[header::LOCATION], "/welcome");
}

#[test]
fn a_form_parses_into_its_input() {
    let form = SignupInputForm {
        email: Some("ada@example.com".to_string()),
        display_name: Some("Ada".to_string()),
        handle: Some("ada".to_string()),
        plan: Some("pro".to_string()),
        seats: Some(" 4 ".to_string()),
        budget: Some("2.5".to_string()),
        newsletter: Some("on".to_string()),
        ..SignupInputForm::default()
    };
    let input = form.parse().unwrap();
    assert_eq!((input.plan, input.seats, input.budget, input.newsletter), (types::Plan::Pro, Some(4), Some(2.5), Some(true)));
    assert_eq!(input.website, None);

    // A number input sends what a reader typed: a whole number written
    // with an exponent or a zero fraction is one.
    for (sent, want) in [("1e1", 10), ("2.0", 2), ("3e0", 3), ("+7", 7)] {
        let input = SignupInputForm { seats: Some(sent.to_string()), ..form.clone() }.parse().unwrap_or_else(|errors| panic!("{sent}: {errors:?}"));
        assert_eq!(input.seats, Some(want), "{sent}");
    }
    for sent in ["2.5", "1e19", "-1e19", "NaN", "inf", "0x10", "1,5"] {
        let errors = SignupInputForm { seats: Some(sent.to_string()), ..form.clone() }.parse().unwrap_err();
        assert_eq!(errors.of("seats"), ["must be a whole number"], "{sent}");
    }

    let errors = SignupInputForm { handle: Some("Not A Handle".to_string()), ..form }.parse().unwrap_err();
    assert!(!errors.of("handle").is_empty(), "{errors:?}");
    assert!(errors.of("email").is_empty(), "{errors:?}");
}

#[tokio::test]
async fn the_booking_form_renders_nested_objects_rows_and_typed_controls() {
    let (status, _, html) = send(http::Request::builder().uri("/book").body(Body::empty()).unwrap()).await;
    assert_eq!(status, StatusCode::OK, "{html}");
    for want in [
        // Enter submits the form without a row action.
        r#"<form method="post"><button type="submit" class="ss-submit" hidden=""></button>"#,
        // A nested object, named by path; an optional one requires nothing.
        r#"<fieldset class="ss-object" data-field="guest"><legend>Guest</legend>"#,
        r#"<input id="booking-input-guest-name" name="guest.name" type="text" required="" minlength="2""#,
        r#"<legend>Billing address</legend>"#,
        r#"<label for="booking-input-billing-line1">Address line 1</label><input id="booking-input-billing-line1" name="billing.line1" type="text">"#,
        // A new form's one room, which listMin keeps, and the button that
        // adds a second.
        r#"<fieldset class="ss-row"><legend>Room 1</legend><input type="hidden" name="rooms[0]" value="">"#,
        r#"<label for="booking-input-rooms-0-room-id">Room</label><input id="booking-input-rooms-0-room-id" name="rooms[0].roomId" type="text" required="""#,
        r#"name="rooms[0].adults" type="number" required="" step="1" min="1" max="4""#,
        r#"<input type="checkbox" name="rooms[0].extras" value="late_checkout">Late checkout</label>"#,
        r#"<button type="submit" class="ss-add" name="_action" value="add:rooms" formnovalidate="">Add a room</button>"#,
        // A list of enums is a group of checkboxes.
        r#"<fieldset class="ss-choices" data-field="amenities"><legend>Amenities</legend>"#,
        r#"<input type="checkbox" name="amenities" value="wifi">Wifi</label>"#,
        // A date, a time, a date-time read as UTC, a secret, a default and
        // JSON values.
        r#"name="arrival" type="date" required="""#,
        r#"name="checkIn" type="time""#,
        r#"<label for="booking-input-hold-until">Hold until (UTC)</label><input id="booking-input-hold-until" name="holdUntil" type="datetime-local" step="any""#,
        // A list of secrets, without a listMax: a password per row, none yet.
        r#"<fieldset class="ss-list" data-field="backupCodes"><legend>Backup codes</legend>"#,
        r#"value="add:backupCodes" formnovalidate="">Add</button>"#,
        r#"name="doorCode" type="password" minlength="4" autocomplete="off""#,
        r#"name="currency" type="text" pattern="^[A-Z]{3}$" value="GBP""#,
        r#"<label for="booking-input-preferences">Preferences (JSON)</label><textarea id="booking-input-preferences" name="preferences" rows="4" spellcheck="false"></textarea>"#,
        r#"name="labels" rows="4""#,
    ] {
        assert!(html.contains(want), "missing {want} in {html}");
    }
    assert!(!html.contains("billing.line1\" type=\"text\" required"), "an optional object's field is required: {html}");
    assert!(!html.contains("remove:"), "a row past listMin can be removed: {html}");
    assert!(!html.contains("rooms[1]"), "{html}");
}

#[tokio::test]
async fn a_valid_nested_post_books_with_the_inputs_json() {
    let (status, headers, html, calls) = book_with(&booking()).await;
    assert_eq!(status, StatusCode::SEE_OTHER, "{html}");
    assert_eq!(headers[header::LOCATION], "/booked");
    let [input] = &calls[..] else { panic!("{calls:?}") };
    assert_eq!(input.rooms[0].room_id, uuid(GARDEN));
    assert_eq!(input.rooms[1].room_id, uuid(ATTIC));
    let mut json = serde_json::to_value(input).unwrap();
    for room in json["rooms"].as_array_mut().unwrap() {
        room.as_object_mut().unwrap().remove("roomId");
    }
    assert_eq!(
        json,
        json!({
            "guest": {"name": "Ada Lovelace", "email": "ada@example.com"},
            "rooms": [{"adults": 2, "extras": ["wifi"]}, {"adults": 1}],
            "amenities": ["wifi", "late_checkout"],
            "arrival": "2026-10-12",
            "checkIn": "15:30",
            "holdUntil": "2026-10-09T14:30:00Z",
            "doorCode": "4321",
            "currency": "GBP",
            "preferences": {"quiet": true},
            "labels": {"vip": "yes"},
            "deposit": 2500,
        })
    );

    // The currency's default fills in when the form sends none, and an
    // optional object with a field sent is sent.
    let (status, _, html, calls) = book_with(&booking_with(&[
        ("currency", ""),
        ("billing.line1", "1 Analytical Row"),
        ("billing.city", "London"),
    ]))
    .await;
    assert_eq!(status, StatusCode::SEE_OTHER, "{html}");
    assert_eq!(calls[0].currency.as_deref(), Some("GBP"));
    let billing = serde_json::to_value(&calls[0].billing).unwrap();
    assert_eq!(billing, json!({"line1": "1 Analytical Row", "city": "London"}));
}

#[tokio::test]
async fn a_refused_nested_field_renders_at_its_control_as_sent() {
    let (status, _, html, calls) = book_with(&booking_with(&[
        ("guest.name", "A"),
        ("rooms[1].adults", "9"),
        ("billing.line1", "1 Analytical Row"),
    ]))
    .await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{html}");
    assert!(calls.is_empty(), "{calls:?}");
    let name = control(&html, "guest.name");
    assert!(name.contains(r#"value="A" aria-invalid="true""#) && name.contains("must be at least 2 characters"), "{name}");
    let adults = control(&html, "rooms[1].adults");
    assert!(adults.contains(r#"value="9" aria-invalid="true""#) && adults.contains("must be at most 4"), "{adults}");
    // The rows below the refused one, and their values, are as sent.
    assert!(control(&html, "rooms[0].adults").contains(r#"value="2""#), "{html}");
    assert!(!control(&html, "rooms[0].adults").contains("aria-invalid"), "{html}");
    assert!(control(&html, "rooms[1].roomId").contains(&format!(r#"value="{ATTIC}""#)), "{html}");
    // A billing address with a field sent needs its others.
    let city = control(&html, "billing.city");
    assert!(city.contains(r#"aria-invalid="true""#) && city.contains("required field"), "{city}");
    assert!(html.contains(r#"<input type="checkbox" name="amenities" value="late_checkout" checked="">"#), "{html}");
    assert!(html.contains(r#"<input type="checkbox" name="rooms[0].extras" value="wifi" checked="">"#), "{html}");
    assert!(html.contains(r#"value="2026-10-09T14:30""#), "{html}");
    assert!(html.contains("{&quot;quiet&quot;: true}") || html.contains(r#"{"quiet": true}"#), "{html}");
    // A secret is never rendered back.
    assert!(!html.contains("4321"), "{html}");

    // A value a control cannot hold is refused at the control, before the
    // input's rules.
    let (status, _, html, _) = book_with(&booking_with(&[
        ("holdUntil", "2026-02-30T10:00"),
        ("preferences", "{quiet"),
        ("rooms[0].adults", "two"),
    ]))
    .await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{html}");
    assert!(control(&html, "holdUntil").contains("must be a date and time"), "{html}");
    assert!(control(&html, "preferences").contains("must be JSON"), "{html}");
    assert!(control(&html, "rooms[0].adults").contains("must be a whole number"), "{html}");

    // The operation's refusal of a row's field renders at the field.
    let (status, _, html, calls) = book_with(&booking_with(&[("rooms[1].roomId", BOOKED)])).await;
    assert_eq!((status, calls.len()), (StatusCode::UNPROCESSABLE_ENTITY, 1), "{html}");
    let room = control(&html, "rooms[1].roomId");
    assert!(room.contains(r#"aria-invalid="true""#) && room.contains("is booked"), "{room}");
    assert!(!control(&html, "rooms[0].roomId").contains("is booked"), "{html}");
}

#[tokio::test]
async fn row_buttons_add_and_remove_rows_within_the_lists_bounds() {
    // Adding a room keeps the rooms as sent and calls nothing.
    let (status, _, html, calls) = book_with(&booking_with(&[("_action", "add:rooms")])).await;
    assert_eq!(status, StatusCode::OK, "{html}");
    assert!(calls.is_empty(), "{calls:?}");
    assert!(html.contains("<legend>Room 3</legend>"), "{html}");
    assert!(control(&html, "rooms[0].roomId").contains(&format!(r#"value="{GARDEN}""#)), "{html}");
    assert!(control(&html, "rooms[1].roomId").contains(&format!(r#"value="{ATTIC}""#)), "{html}");
    assert!(html.contains(r#"name="rooms[2].roomId""#), "{html}");
    assert!(html.contains(r#"value="remove:rooms[2]" formnovalidate="" aria-label="Remove Room 3""#), "{html}");
    assert!(!html.contains("aria-invalid"), "a row button renders no errors: {html}");
    assert!(!html.contains("4321"), "{html}");
    // At listMax there is no add button, and adding adds nothing.
    assert!(!html.contains(r#"value="add:rooms""#), "{html}");
    let three = booking_with(&[("rooms[2]", ""), ("rooms[2].roomId", BOOKED), ("rooms[2].adults", "3"), ("_action", "add:rooms")]);
    let (status, _, html, calls) = book_with(&three).await;
    assert_eq!((status, calls.len()), (StatusCode::OK, 0), "{html}");
    assert!(html.contains(r#"name="rooms[2].roomId""#) && !html.contains("rooms[3]"), "{html}");

    // Removing the first room numbers the second as the first.
    let (status, _, html, calls) = book_with(&booking_with(&[("_action", "remove:rooms[0]")])).await;
    assert_eq!((status, calls.len()), (StatusCode::OK, 0), "{html}");
    assert!(control(&html, "rooms[0].roomId").contains(&format!(r#"value="{ATTIC}""#)), "{html}");
    assert!(control(&html, "rooms[0].adults").contains(r#"value="1""#), "{html}");
    assert!(!html.contains("rooms[1]"), "{html}");
    // At listMin there is no remove button, and removing removes nothing.
    assert!(!html.contains("remove:"), "{html}");
    let one: Vec<_> = booking().into_iter().filter(|(name, _)| !name.starts_with("rooms[1]")).chain([("_action", "remove:rooms[0]")]).collect();
    let (status, _, html, calls) = book_with(&one).await;
    assert_eq!((status, calls.len()), (StatusCode::OK, 0), "{html}");
    assert!(control(&html, "rooms[0].roomId").contains(&format!(r#"value="{GARDEN}""#)), "{html}");
}

/// An amount in a literal currency is a decimal control labeled with its
/// code, patterned by its decimals and filled with its default as a
/// decimal; one in a currency field stays a whole number of minor units,
/// its hint naming the field. A post reads the decimal as minor units, and
/// refuses one with more decimals than its currency has at its control,
/// as sent.
#[tokio::test]
async fn an_amount_in_a_literal_currency_is_a_decimal() {
    let (status, _, html) = get("/book").await;
    assert_eq!(status, StatusCode::OK, "{html}");
    for want in [
        r#"<label for="booking-input-deposit">Deposit (GBP)</label><input id="booking-input-deposit" name="deposit" type="text" inputmode="decimal" pattern="(\d+(\.\d{0,2})?|\.\d{1,2})" value="25.00""#,
        // JPY has no decimals, and a Generic.Int64 may be negative.
        r#"<label for="booking-input-tip">Tip (JPY)</label><input id="booking-input-tip" name="tip" type="text" inputmode="decimal" pattern="-?\d+""#,
        r#"<label for="booking-input-extra-charge">Extra charge</label><p class="field-hint" id="booking-input-extra-charge-hint">In minor units of Currency</p><input id="booking-input-extra-charge" name="extraCharge" type="number" step="1" min="0""#,
    ] {
        assert!(html.contains(want), "missing {want} in {html}");
    }

    let (status, _, html, calls) = book_with(&booking_with(&[("deposit", "12.5"), ("tip", "300"), ("extraCharge", "450")])).await;
    assert_eq!(status, StatusCode::SEE_OTHER, "{html}");
    let json = serde_json::to_value(&calls[0]).unwrap();
    assert_eq!((&json["deposit"], &json["tip"], &json["extraCharge"]), (&json!(1250), &json!(300), &json!(450)), "{json}");
    let (status, _, html, calls) = book_with(&booking_with(&[("deposit", ".05"), ("tip", "-20")])).await;
    assert_eq!(status, StatusCode::SEE_OTHER, "{html}");
    let json = serde_json::to_value(&calls[0]).unwrap();
    assert_eq!((&json["deposit"], &json["tip"]), (&json!(5), &json!(-20)), "{json}");

    for (deposit, tip, deposit_error, tip_error) in [
        ("4.505", "1.5", "must have at most 2 decimal places", "must be a whole amount"),
        ("four", "99999999999999999999", "must be an amount", "is too large an amount"),
    ] {
        let (status, _, html, calls) = book_with(&booking_with(&[("deposit", deposit), ("tip", tip)])).await;
        assert_eq!((status, calls.len()), (StatusCode::UNPROCESSABLE_ENTITY, 0), "{html}");
        let control_of = |name| control(&html, name).to_owned();
        let (deposit_control, tip_control) = (control_of("deposit"), control_of("tip"));
        assert!(deposit_control.contains(deposit_error) && deposit_control.contains(&format!(r#"value="{deposit}""#)), "{deposit_control}");
        assert!(tip_control.contains(tip_error), "{tip_control}");
    }
    // A sign the deposit's bounds refuse, Finance.Money's at least 0, is
    // refused, as its pattern refuses it, -0 too.
    for deposit in ["-1.00", "-0"] {
        let (status, _, html, calls) = book_with(&booking_with(&[("deposit", deposit)])).await;
        assert_eq!((status, calls.len()), (StatusCode::UNPROCESSABLE_ENTITY, 0), "{deposit}: {html}");
        assert!(control(&html, "deposit").contains(r#"aria-invalid="true""#), "{deposit}: {html}");
    }
    // The parse refuses what the pattern refuses: a point after a JPY
    // amount, and space around an amount.
    for (deposit, tip, deposit_error, tip_error) in [("4.50", "4.", "", "must be a whole amount"), (" 4.50", "4", "must be an amount", "")] {
        let (status, _, html, calls) = book_with(&booking_with(&[("deposit", deposit), ("tip", tip)])).await;
        assert_eq!((status, calls.len()), (StatusCode::UNPROCESSABLE_ENTITY, 0), "{deposit} {tip}: {html}");
        let (deposit_control, tip_control) = (control(&html, "deposit"), control(&html, "tip"));
        assert_eq!(deposit_control.contains("aria-invalid"), !deposit_error.is_empty(), "{deposit_control}");
        assert!(deposit_control.contains(deposit_error) && tip_control.contains(tip_error), "{deposit_control} {tip_control}");
    }
    // An amount in a currency field's minor units is digits alone: 12.00,
    // which a number input takes for twelve, is refused, as is 1.2e1.
    for extra in ["12.00", "1.2e1", "12.5"] {
        let (status, _, html, calls) = book_with(&booking_with(&[("extraCharge", extra)])).await;
        assert_eq!((status, calls.len()), (StatusCode::UNPROCESSABLE_ENTITY, 0), "{extra}: {html}");
        assert!(control(&html, "extraCharge").contains("must be a whole number of minor units"), "{extra}: {html}");
    }
}

/// An amount as its decimal control holds it, and an item's amount as a
/// page's form is filled with it.
#[test]
fn decimal_text_writes_an_amount_as_a_control_holds_it() {
    use schemas_fixture_forms_api_topcoat::forms::{decimal_pattern, decimal_text, held_decimal};
    assert_eq!(decimal_text(2500, "GBP"), "25.00");
    assert_eq!(decimal_text(-450, "GBP"), "-4.50");
    assert_eq!(decimal_text(5, "BHD"), "0.005");
    assert_eq!(decimal_text(1234, "JPY"), "1234");
    assert_eq!(decimal_text(12, "XAU"), "12");
    assert_eq!(held_decimal(&json!(450), "GBP").as_deref(), Some("4.50"));
    assert_eq!(held_decimal(&json!("450"), "GBP"), None);
    assert_eq!(decimal_pattern("BHD", true), r"-?(\d+(\.\d{0,3})?|\.\d{1,3})");
    assert_eq!(decimal_pattern("XAU", false), r"\d+");
}

#[tokio::test]
async fn the_apps_choices_render_a_select() {
    let (status, _, html) = send(http::Request::builder().uri("/book/choices").body(Body::empty()).unwrap()).await;
    assert_eq!(status, StatusCode::OK, "{html}");
    let first = control(&html, "rooms[0].roomId");
    assert!(first.contains(r#"<select id="booking-input-rooms-0-room-id" name="rooms[0].roomId" required="">"#), "{first}");
    assert!(first.contains(&format!(r#"<option value="{GARDEN}">Garden room</option><option value="{ATTIC}">Attic</option>"#)), "{first}");
    // A row's own choices win over the list's.
    let second = control(&html, "rooms[1].roomId");
    assert!(second.contains(&format!(r#"<option value="{ATTIC}">Attic, the last one</option>"#)) && !second.contains("Garden"), "{second}");
    // A value no choice is stays, selected, as sent.
    let third = control(&html, "rooms[2].roomId");
    assert!(third.contains(&format!(r#"<option value="{BOOKED}" selected="">{BOOKED}</option>"#)), "{third}");
    // A field the app names no choices for is the input.
    assert!(control(&html, "guest.name").contains(r#"<input id="booking-input-guest-name""#), "{html}");
    // An amount in a literal currency takes no choices: a choice's value is
    // minor units, as the API sends it, which its decimal control would
    // read as a decimal. One in a currency field's minor units takes them.
    let deposit = control(&html, "deposit");
    assert!(deposit.contains(r#"<input id="booking-input-deposit" name="deposit" type="text" inputmode="decimal""#) && !deposit.contains("GBP 25.00"), "{deposit}");
    assert!(control(&html, "extraCharge").contains(r#"<option value="450">Late checkout</option>"#), "{html}");
}

#[test]
fn a_form_decodes_rows_by_their_indexes() {
    let pairs = [
        ("rooms[7].adults", "1"),
        ("rooms[2].adults", "2"),
        ("rooms[x].adults", "9"),
        ("[0]", "9"),
        ("guest..name", "9"),
        ("guest.name", "Ada"),
        ("amenities", "wifi"),
        ("amenities", ""),
        ("_action", "add:rooms"),
    ]
    .map(|(name, value)| (name.to_owned(), value.to_owned()));
    let form = BookingInputForm::from_pairs(pairs);
    let adults: Vec<_> = form.rooms.iter().map(|room| room.adults.as_deref()).collect();
    assert_eq!(adults, [Some("2"), Some("1")]);
    assert_eq!(form.guest.name.as_deref(), Some("Ada"));
    assert_eq!(form.amenities, ["wifi"]);
    assert_eq!(form.row_action.as_deref(), Some("add:rooms"));
    assert_eq!(form.currency, None, "a post is what it sent, not a new form");
    assert_eq!(BookingInputForm::new().currency.as_deref(), Some("GBP"));

    // A list of values: a blank row is refused at the row, and a row
    // button adds none past listMax.
    let mut note = NoteInputForm::from_pairs([("text", "Hi"), ("tags[0]", "a"), ("tags[1]", "")].map(|(n, v)| (n.to_owned(), v.to_owned())));
    assert_eq!(note.tags, [Some("a".to_owned()), None]);
    let errors = note.parse().unwrap_err();
    assert!(!errors.of("tags[1]").is_empty(), "{errors:?}");
    for _ in 0..3 {
        note.row_action = Some("add:tags".to_owned());
        assert!(note.apply_action());
    }
    assert_eq!(note.tags.len(), 3);
    note.row_action = Some("remove:tags[0]".to_owned());
    assert!(note.apply_action());
    assert_eq!(note.tags, [None, None]);
    assert!(!note.apply_action(), "an action applies once");
}

#[test]
fn a_date_time_is_read_as_utc() {
    let form = |value: &str| BookingInputForm { hold_until: Some(value.to_owned()), ..BookingInputForm::default() };
    let hold = |value: &str| form(value).parse().map(|input| input.hold_until.map(|at| at.to_string())).map_err(|errors| errors.of("holdUntil"));
    // parse refuses the rest of the empty form, so only holdUntil's errors
    // count here.
    for (sent, want) in [
        ("2026-10-09T14:30", "2026-10-09T14:30:00Z"),
        ("2026-10-09T14:30:15.5", "2026-10-09T14:30:15.5Z"),
        ("2026-10-09T14:30:00+01:00", "2026-10-09T13:30:00Z"),
        ("2024-02-29T00:00Z", "2024-02-29T00:00:00Z"),
    ] {
        let mut booking = BookingInputForm::from_pairs(booking().into_iter().map(|(n, v)| (n.to_owned(), v.to_owned())));
        booking.hold_until = Some(sent.to_owned());
        let input = booking.parse().unwrap_or_else(|errors| panic!("{sent}: {errors:?}"));
        assert_eq!(input.hold_until.map(|at| at.to_string()).as_deref(), Some(want), "{sent}");
    }
    for sent in ["2026-02-29T10:00", "2026-10-09 14:30", "2026-10-09T24:00", "2026-10-09T14:30+1", "0999-01-01T00:00", "2026-1０-09T14:30"] {
        assert_eq!(hold(sent).unwrap_err(), ["must be a date and time"], "{sent}");
    }
}

#[tokio::test]
async fn a_held_date_time_renders_in_utc_as_a_control_holds_it() {
    // A datetime-local control holds no offset and no more than three
    // digits of a second's fraction, and its step allows seconds.
    for (sent, shown) in [
        ("2026-10-09T14:30", "2026-10-09T14:30"),
        ("2026-10-09T14:30+01:00", "2026-10-09T13:30"),
        ("2026-01-01T00:30+01:00", "2025-12-31T23:30"),
        ("2024-02-28T23:00-01:30", "2024-02-29T00:30"),
        ("2026-10-09T14:30:15.250Z", "2026-10-09T14:30:15.250"),
        ("2026-10-09T14:30:15.123456", "2026-10-09T14:30:15.123"),
        // Not a date and time: shown as sent, with its error.
        ("2026-02-30T10:00", "2026-02-30T10:00"),
    ] {
        let (status, _, html, calls) = book_with(&booking_with(&[("guest.name", "A"), ("holdUntil", sent)])).await;
        assert_eq!((status, calls.len()), (StatusCode::UNPROCESSABLE_ENTITY, 0), "{sent}: {html}");
        let control = control(&html, "holdUntil");
        assert!(control.contains(&format!(r#"type="datetime-local" step="any" value="{shown}""#)), "{sent}: {control}");
    }
}

/// Pairs that name rows from 0 to count, each with value.
fn indexed(name: &str, count: usize, value: &str) -> Vec<(String, String)> {
    (0..count).map(|index| (format!("{name}[{index}]"), value.to_owned())).collect()
}

fn encode_owned(pairs: &[(String, String)]) -> String {
    encode(&pairs.iter().map(|(name, value)| (name.as_str(), value.as_str())).collect::<Vec<_>>())
}

/// The start of a page, for a failure's message.
fn head(html: &str) -> &str {
    &html[..html.char_indices().nth(4000).map_or(html.len(), |(at, _)| at)]
}

#[test]
fn a_form_reads_a_bounded_number_of_rows_and_pairs() {
    // Rows past a list's listMax: the form holds one more, which parse
    // refuses at the list.
    let form = BookingInputForm::from_pairs(indexed("rooms", 4000, ""));
    assert_eq!((form.rooms.len(), form.overflow), (4, false));
    let errors = form.parse().unwrap_err();
    assert_eq!(errors.of("rooms"), ["must contain at most 3 items"], "{errors:?}");

    // A list without a listMax holds at most MAX_ROWS, 1000, and one more.
    let form = BookingInputForm::from_pairs(indexed("backupCodes", 4000, "1234"));
    assert_eq!((form.backup_codes.len(), form.overflow), (1001, false));
    assert_eq!(form.parse().unwrap_err().of("backupCodes"), ["must contain at most 1000 items"]);
    let mut form = BookingInputForm::from_pairs(indexed("backupCodes", 1000, "1234"));
    form.row_action = Some("add:backupCodes".to_owned());
    assert!(form.apply_action());
    assert_eq!(form.backup_codes.len(), 1000, "a row button adds no row past MAX_ROWS");

    // More than MAX_PAIRS, 5000, pairs: the form reads the first of them
    // and parse refuses it.
    let form = BookingInputForm::from_pairs(indexed("rooms", 50_000, ""));
    assert_eq!((form.rooms.len(), form.overflow), (4, true));
    let errors = form.parse().unwrap_err();
    assert_eq!(errors.form, ["The form sent more than 5000 fields, more than it reads"], "{errors:?}");
    assert!(errors.fields.is_empty(), "{errors:?}");
    let exactly: Vec<_> = indexed("tags", 4999, "a").into_iter().chain([("text".to_owned(), "Hi".to_owned())]).collect();
    assert!(!NoteInputForm::from_pairs(exactly).overflow, "5000 pairs are read");
}

#[tokio::test]
async fn a_post_of_too_many_rows_renders_a_form_of_bounded_size() {
    // 50,000 rows sent to a list of at most three: refused with the form's
    // error, its four rows rendered, and nothing called.
    let body = encode_owned(&indexed("rooms", 50_000, ""));
    assert!(body.len() > 500_000);
    let bookings = Bookings::default();
    let (status, _, html) = send_to(&app(bookings.clone()), post_request("/book", &body)).await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY);
    assert!(bookings.calls.lock().unwrap().is_empty());
    assert!(html.contains(r#"<p class="form-error">The form sent more than 5000 fields, more than it reads</p>"#), "{}", head(&html));
    assert_eq!(html.matches(r#"<fieldset class="ss-row">"#).count(), 4);
    assert!(html.len() < 64 * 1024, "a response of {} bytes", html.len());

    // 4,000 rooms, under the pairs a form reads: the list's error at the
    // list, and its first four rows.
    let mut pairs: Vec<(String, String)> = booking().into_iter().map(|(name, value)| (name.to_owned(), value.to_owned())).collect();
    pairs.extend((2..4000).map(|index| (format!("rooms[{index}]"), String::new())));
    let bookings = Bookings::default();
    let (status, _, html) = send_to(&app(bookings.clone()), post_request("/book", &encode_owned(&pairs))).await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY);
    assert!(bookings.calls.lock().unwrap().is_empty());
    assert!(html.contains(r#"<legend>Rooms</legend><p class="field-error">must contain at most 3 items</p>"#), "{html}");
    assert_eq!(html.matches(r#"<fieldset class="ss-row">"#).count(), 4);

    // A list of secrets without a listMax: 1001 rows, none of them echoed.
    let mut pairs: Vec<(String, String)> = booking().into_iter().map(|(name, value)| (name.to_owned(), value.to_owned())).collect();
    pairs.extend(indexed("backupCodes", 2000, "s3cret-code"));
    let (status, _, html) = send_to(&app(Bookings::default()), post_request("/book", &encode_owned(&pairs))).await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY);
    assert!(html.contains(r#"<p class="field-error">must contain at most 1000 items</p>"#), "{}", head(&html));
    assert_eq!(html.matches(r#"id="booking-input-backup-codes-"#).count(), 1001);
    assert!(!html.contains("s3cret-code"), "a secret is rendered back");
    assert!(!html.contains("add:backupCodes"), "a list at MAX_ROWS has an add button");
}

#[tokio::test]
async fn long_text_is_a_textarea_that_renders_as_sent() {
    let (_, _, html) = send(http::Request::builder().uri("/book").body(Body::empty()).unwrap()).await;
    // A maxLength of 500 makes text long: a textarea with the lengths, but
    // no pattern, which parse checks. A newline follows its start tag,
    // which a browser drops.
    let requests = control(&html, "requests");
    assert!(
        requests.contains("<label for=\"booking-input-requests\">Requests</label><p class=\"field-hint\" id=\"booking-input-requests-hint\">Anything the hotel should know.</p><textarea id=\"booking-input-requests\" name=\"requests\" rows=\"6\" minlength=\"3\" maxlength=\"500\" aria-describedby=\"booking-input-requests-hint\">\n</textarea>"),
        "{requests}"
    );
    assert!(!requests.contains("pattern"), "{requests}");
    // A number that ends a name is a word of its label.
    assert!(html.contains(r#"<label for="booking-input-billing-line2">Line 2</label>"#), "{html}");

    // Its lines, and a newline it starts with, are the input's.
    let text = "\nA quiet room.\nWe arrive late & tired.";
    let (status, _, html, calls) = book_with(&booking_with(&[("requests", text), ("billing.line1", "1 Row"), ("billing.line2", "Flat 2"), ("billing.city", "Leeds")])).await;
    assert_eq!(status, StatusCode::SEE_OTHER, "{html}");
    assert_eq!(calls[0].requests.as_deref(), Some(text));
    assert_eq!(serde_json::to_value(&calls[0].billing).unwrap()["line2"], "Flat 2");

    // Refused by its pattern, it renders again as sent, escaped, after the
    // newline the browser drops.
    let (status, _, html, calls) = book_with(&booking_with(&[("requests", "\n<b>Quiet</b> & calm")])).await;
    assert_eq!((status, calls.len()), (StatusCode::UNPROCESSABLE_ENTITY, 0), "{html}");
    let requests = control(&html, "requests");
    assert!(requests.contains("aria-invalid=\"true\">\n\n&lt;b&gt;Quiet&lt;/b&gt; &amp; calm</textarea><p class=\"field-error\">"), "{requests}");
    // And past its maxLength, or short of its minLength, at the textarea.
    let long: &'static str = "x".repeat(501).leak();
    let (status, _, html, _) = book_with(&booking_with(&[("requests", long)])).await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY);
    assert!(control(&html, "requests").contains("must be at most 500 characters"), "{html}");
    let (_, _, html, _) = book_with(&booking_with(&[("requests", "Hi")])).await;
    assert!(control(&html, "requests").contains("must be at least 3 characters"), "{html}");
}

#[tokio::test]
async fn a_list_of_secrets_books_and_is_never_rendered_back() {
    let (status, _, html, calls) = book_with(&booking_with(&[("backupCodes[0]", "1111-2222"), ("backupCodes[1]", "3333-4444")])).await;
    assert_eq!(status, StatusCode::SEE_OTHER, "{html}");
    assert_eq!(serde_json::to_value(&calls[0]).unwrap()["backupCodes"], json!(["1111-2222", "3333-4444"]));

    // Refused, the rows render again, blank.
    let (status, _, html, _) = book_with(&booking_with(&[("guest.name", "A"), ("backupCodes[0]", "1111-2222")])).await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY);
    assert!(html.contains(r#"<input id="booking-input-backup-codes-0" name="backupCodes[0]" type="password" required="" autocomplete="off">"#), "{html}");
    assert!(!html.contains("1111-2222"), "{html}");
}

#[tokio::test]
async fn multiline_text_is_a_textarea_whatever_its_bound() {
    // A note's text has no maxLength; its multiline hint makes it a
    // textarea, in the input's form and in each argument form that embeds
    // it.
    let (status, _, html) = get("/annotate").await;
    assert_eq!(status, StatusCode::OK, "{html}");
    let text = control(&html, "text");
    assert!(text.contains("<textarea id=\"account-annotate-text\" name=\"text\" rows=\"6\" required=\"\">\n</textarea>"), "{text}");
    let (_, _, html) = get("/draft").await;
    assert!(control(&html, "text").contains(r#"<textarea id="account-draft-note-text" name="text" rows="6" required="">"#), "{html}");
    // Its lines render again as sent.
    let (status, _, html) = send(post_request("/annotate", &encode(&[("id", ACCOUNT), ("text", "Two\nlines"), ("_action", "add:tags")]))).await;
    assert_eq!(status, StatusCode::OK, "{html}");
    assert!(control(&html, "text").contains("required=\"\">\nTwo\nlines</textarea>"), "{html}");
    assert!(html.contains(r#"name="tags[0]""#), "{html}");
}

#[tokio::test]
async fn rows_within_rows_add_and_remove_at_their_names() {
    // A room's notes are rows within the room's row: adding one keeps the
    // rooms as sent, calls nothing, and names the note under its room.
    let (status, _, html, calls) = book_with(&booking_with(&[("_action", "add:rooms[0].notes")])).await;
    assert_eq!((status, calls.len()), (StatusCode::OK, 0), "{html}");
    assert!(html.contains(r#"<label for="booking-input-rooms-0-notes-0">Notes 1</label><input id="booking-input-rooms-0-notes-0" name="rooms[0].notes[0]" type="text" required="">"#), "{html}");
    assert!(html.contains(r#"value="remove:rooms[0].notes[0]" formnovalidate="" aria-label="Remove Notes 1""#), "{html}");
    assert!(html.contains(r#"value="add:rooms[0].notes" formnovalidate="">Add</button>"#), "{html}");
    assert!(!html.contains("rooms[1].notes[0]"), "{html}");
    // The room's own remove button, after its notes, keeps the room's label.
    assert!(html.contains(r#"value="remove:rooms[0]" formnovalidate="" aria-label="Remove Room 1""#), "{html}");
    assert!(control(&html, "rooms[1].roomId").contains(&format!(r#"value="{ATTIC}""#)), "{html}");

    // At its listMax of two a room's notes take no more, and its add button
    // goes; the other room's notes are its own.
    let two = booking_with(&[("rooms[0].notes[0]", "Quiet"), ("rooms[0].notes[1]", "Late"), ("_action", "add:rooms[0].notes")]);
    let (status, _, html, _) = book_with(&two).await;
    assert_eq!(status, StatusCode::OK, "{html}");
    assert!(!html.contains("rooms[0].notes[2]") && !html.contains("add:rooms[0].notes"), "{html}");
    assert!(html.contains(r#"value="add:rooms[1].notes""#), "{html}");

    // Removing the first note numbers the second as the first.
    let removed = booking_with(&[("rooms[0].notes[0]", "Quiet"), ("rooms[0].notes[1]", "Late"), ("_action", "remove:rooms[0].notes[0]")]);
    let (status, _, html, calls) = book_with(&removed).await;
    assert_eq!((status, calls.len()), (StatusCode::OK, 0), "{html}");
    assert!(html.contains(r#"name="rooms[0].notes[0]" type="text" required="" value="Late""#), "{html}");
    assert!(!html.contains("rooms[0].notes[1]") && !html.contains("Quiet"), "{html}");

    // A booking books with each room's notes, and a blank note is refused at
    // its row.
    let (status, _, html, calls) = book_with(&booking_with(&[("rooms[1].notes[0]", "Quiet please")])).await;
    assert_eq!(status, StatusCode::SEE_OTHER, "{html}");
    assert_eq!(serde_json::to_value(&calls[0].rooms).unwrap()[1]["notes"], json!(["Quiet please"]));
    assert!(serde_json::to_value(&calls[0].rooms).unwrap()[0].get("notes").is_none());
    let (status, _, html, calls) = book_with(&booking_with(&[("rooms[1].notes[0]", "")])).await;
    assert_eq!((status, calls.len()), (StatusCode::UNPROCESSABLE_ENTITY, 0), "{html}");
    let note = control(&html, "rooms[1].notes[0]");
    assert!(note.contains(r#"aria-invalid="true""#) && note.contains(r#"<p class="field-error">"#), "{note}");
}

/// Enter in a text field presses a form's first submit control, which must
/// submit the form without an _action: the hidden default ahead of every
/// row button, on a new booking, after a room and a room's note are
/// added, on a refused booking with rows, and on the argument forms that
/// embed a note's tag rows.
#[tokio::test]
async fn enter_presses_the_default_button() {
    const DEFAULT: &str = r#"<button type="submit" class="ss-submit" hidden=""></button>"#;
    let mut pages = Vec::new();
    pages.push(("/book", get("/book").await.2));
    pages.push(("/book add:rooms", book_with(&booking_with(&[("_action", "add:rooms")])).await.2));
    let notes = booking_with(&[("rooms[0].notes[0]", "Quiet"), ("_action", "add:rooms[1].notes")]);
    pages.push(("/book add:rooms[1].notes", book_with(&notes).await.2));
    let (status, _, refused, _) = book_with(&booking_with(&[("guest.name", "A"), ("rooms[0].notes[0]", "")])).await;
    assert_eq!(status, StatusCode::UNPROCESSABLE_ENTITY, "{refused}");
    pages.push(("/book refused", refused));
    pages.push(("/annotate", get("/annotate").await.2));
    let tags = encode(&[("id", ACCOUNT), ("text", "Hi"), ("tags[0]", "a"), ("_action", "add:tags")]);
    pages.push(("/annotate add:tags", send(post_request("/annotate", &tags)).await.2));
    pages.push(("/draft add:tags", send(post_request("/draft", &tags)).await.2));
    for (page, html) in &pages {
        enter::assert_enter_submits(page, html);
        let default = html.find(DEFAULT).unwrap_or_else(|| panic!("{page}: no default button in {html}"));
        let row = html.find(r#"name="_action""#).unwrap_or_else(|| panic!("{page}: no row button in {html}"));
        assert!(default < row, "{page}: a row button is ahead of the default: {html}");
    }
}

#[test]
fn a_record_whose_fields_are_all_left_out_is_empty() {
    let key = types::AccountKey { key: "sk_123".to_string(), hint: Some("sk_".to_string()) };
    let record = AccountKeyRecord::from(&key);
    assert_eq!(record, AccountKeyRecord {});
    assert_eq!(record.to_wire(), json!({}));
}
`

// viewsAppTest is tests/app.rs of fixture-views-api's Topcoat crate.
const viewsAppTest = `use schemas_fixture_views_api_topcoat::choices::Choices;
use schemas_fixture_views_api_topcoat::records::{CommentRecord, InvoiceRecord, OrderViewRecord};
use schemas_fixture_views_api_topcoat::views::{
    comment_detail, date_text, date_time_text, invoice_detail, invoice_table, money_text, order_status_label, order_view_detail, order_view_table,
    time_text,
};
use serde_json::json;
use topcoat::context::Cx;
use topcoat::router::{page, to_bytes, Body, Router, StatusCode};
use topcoat::view::{view, View};

#[path = "support/enter.rs"]
mod enter;

// An order as the API sends it, its hidden field included.
fn order(reference: &str, status: &str, bill_to: bool) -> OrderViewRecord {
    let bill_to = bill_to.then(|| json!({"recipient": "Accounts", "city": "Leeds"}));
    OrderViewRecord::from_wire(&json!({
        "id": "8d1f6c9e-0000-4000-8000-000000000001",
        "reference": reference,
        "status": status,
        "placedAt": "2026-10-09T08:30:00Z",
        "deliverBy": "2026-10-12",
        "collectAt": "14:30:15",
        "note": "<script>alert(1)</script>",
        "gift": false,
        "shipTo": {"recipient": "Ada Lovelace", "city": "London & Co"},
        "billTo": bill_to,
        "lines": [{"sku": "anvil", "quantity": 2, "price": {"cents": 1999, "currency": "GBP"}}],
        "tags": ["fragile", "heavy"],
        "attributes": {"gate": "B"},
        "metadata": {"source": "<b>web</b>"},
        "internalNote": "do not show"
    }))
}

// An order whose optional fields are absent.
fn bare_order() -> OrderViewRecord {
    OrderViewRecord { deliver_by: None, collect_at: None, note: None, metadata: None, ..order("A-1003", "pending", false) }
}

fn thread() -> CommentRecord {
    let reply = |text: &str, replies| CommentRecord { text: text.to_string(), replies };
    reply("First", vec![reply("Second", vec![reply("Third", vec![])])])
}

// An invoice as the API sends it: amounts in GBP, JPY, BHD and XAU, a
// list in the invoice's own currency field, lines each in its own, one in
// a code that is none, and a refund that names no currency.
fn invoice(billed_in: Option<&str>) -> InvoiceRecord {
    InvoiceRecord::from_wire(&json!({
        "number": "INV-1",
        "total": 1234567890,
        "deposit": 4500,
        "fee": -5,
        "gold": 12,
        "adjustments": [-1250, 99],
        "billedIn": billed_in,
        "settledIn": "GBP",
        "refund": 300,
        "lines": [
            {"item": "anvil", "amount": 199999, "currency": "GBP"},
            {"item": "rope", "amount": 1500, "currency": "JPY"},
            {"item": "oil", "amount": 5, "currency": "XYZ"}
        ]
    }))
}

#[page("/invoice")]
async fn show_invoice(cx: &Cx) -> topcoat::Result<impl View> {
    Ok(view! { invoice_detail(record: invoice(Some("EUR"))) })
}

#[page("/invoices")]
async fn show_invoices(cx: &Cx) -> topcoat::Result<impl View> {
    Ok(view! { invoice_table(rows: vec![invoice(Some("EUR")), invoice(None)]) })
}

#[page("/order")]
async fn show_order(cx: &Cx) -> topcoat::Result<impl View> {
    Ok(view! { order_view_detail(record: order("A-1001", "on_hold", true)) })
}

#[page("/bare-order")]
async fn show_bare_order(cx: &Cx) -> topcoat::Result<impl View> {
    Ok(view! { order_view_detail(record: bare_order()) })
}

#[page("/orders")]
async fn show_orders(cx: &Cx) -> topcoat::Result<impl View> {
    let mut forged = order("A-1002", "shipped", false);
    forged.status = "x\" onclick=\"steal()".to_string();
    Ok(view! { order_view_table(rows: vec![order("A-1001", "on_hold", true), forged]) })
}

#[page("/thread")]
async fn show_thread(cx: &Cx) -> topcoat::Result<impl View> {
    Ok(view! { comment_detail(record: thread()) })
}

/// An order whose values the app's choices name: a line's sku and
/// quantity, a line's price's currency two records down, a tag, and the
/// city of the address shipped to; a label is text, escaped.
#[page("/order/choices")]
async fn show_order_with_choices(cx: &Cx) -> topcoat::Result<impl View> {
    let choices = Choices::new()
        .with("lines.sku", [("anvil", "Anvil <heavy>")])
        .with("lines.quantity", [("2", "Two")])
        .with("lines.price.currency", [("GBP", "Pounds sterling")])
        .with("tags", [("fragile", "Handle with care")])
        .with("shipTo.city", [("London & Co", "London")])
        // A form's control name, which a display component does not read.
        .with("lines[0].sku", [("anvil", "First anvil")]);
    Ok(view! { order_view_detail(record: order("A-1001", "on_hold", true), choices: choices) })
}

/// Orders whose references and recipients the app's choices name, one of
/// each: the other row shows its own values.
#[page("/orders/choices")]
async fn show_orders_with_choices(cx: &Cx) -> topcoat::Result<impl View> {
    let choices = Choices::new()
        .with("reference", [("A-1001", "First order")])
        .with("shipTo.recipient", [("Ada Lovelace", "Ada")]);
    // Shipped to its billing address, Accounts.
    let mut other = order("A-1002", "shipped", true);
    other.ship_to = other.bill_to.take().unwrap();
    Ok(view! { order_view_table(rows: vec![order("A-1001", "on_hold", true), other], choices: choices) })
}

/// An order placed at a time with an offset, which shows in UTC.
#[page("/order/offset")]
async fn show_order_at_an_offset(cx: &Cx) -> topcoat::Result<impl View> {
    let record = OrderViewRecord { placed_at: "2026-01-01T00:15:00+01:00".to_string(), ..order("A-1004", "pending", false) };
    Ok(view! { order_view_detail(record: record) })
}

async fn render(uri: &str) -> String {
    let router = Router::builder()
        .page(show_order)
        .page(show_bare_order)
        .page(show_orders)
        .page(show_thread)
        .page(show_order_with_choices)
        .page(show_orders_with_choices)
        .page(show_order_at_an_offset)
        .page(show_invoice)
        .page(show_invoices)
        .build();
    let response = router.handle(http::Request::builder().uri(uri).body(Body::empty()).unwrap()).await;
    assert_eq!(response.status(), StatusCode::OK);
    let headers = response.headers().clone();
    let body = to_bytes(response.into_body(), usize::MAX).await.unwrap();
    let html = String::from_utf8(body.to_vec()).unwrap();
    enter::check_page(uri, &headers, &html);
    html
}

fn assert_has(html: &str, wants: &[&str]) {
    for want in wants {
        assert!(html.contains(want), "missing {want} in {html}");
    }
}

/// An amount is its code and its value over its currency's minor units,
/// grouped in threes; a code ISO 4217 gives none shows the whole number,
/// and a currency that is no code the amount as a number.
#[test]
fn money_text_writes_an_amount_in_its_currency() {
    assert_eq!(money_text(123456, "GBP"), "GBP 1,234.56");
    assert_eq!(money_text(5, "GBP"), "GBP 0.05");
    assert_eq!(money_text(0, "GBP"), "GBP 0.00");
    assert_eq!(money_text(-450, "GBP"), "GBP -4.50");
    assert_eq!(money_text(1234567, "JPY"), "JPY 1,234,567");
    assert_eq!(money_text(-5, "BHD"), "BHD -0.005");
    assert_eq!(money_text(12, "CLF"), "CLF 0.0012");
    assert_eq!(money_text(1234, "XAU"), "XAU 1,234");
    assert_eq!(money_text(i64::MIN, "GBP"), "GBP -92,233,720,368,547,758.08");
    assert_eq!(money_text(450, "gbp"), "450");
    assert_eq!(money_text(450, ""), "450");
}

#[tokio::test]
async fn an_amount_shows_in_its_currency() {
    let html = render("/invoice").await;
    assert_has(&html, &[
        r#"<div data-field="total"><dt>Total</dt><dd><data value="1234567890">GBP 12,345,678.90</data></dd></div>"#,
        r#"<div data-field="deposit"><dt>Deposit</dt><dd><data value="4500">JPY 4,500</data></dd></div>"#,
        r#"<div data-field="fee"><dt>Fee</dt><dd><data value="-5">BHD -0.005</data></dd></div>"#,
        r#"<div data-field="gold"><dt>Gold</dt><dd><data value="12">XAU 12</data></dd></div>"#,
        // A list in the invoice's currency field.
        r#"<ul class="ss-list"><li><data value="-1250">EUR -12.50</data></li><li><data value="99">EUR 0.99</data></li></ul>"#,
        // Each line in its own currency, its type's one Finance.Currency
        // field; a code that is none shows the number.
        r#"<td data-field="amount"><data value="199999">GBP 1,999.99</data></td>"#,
        r#"<td data-field="amount"><data value="1500">JPY 1,500</data></td>"#,
        r#"<td data-field="amount"><data value="5">5</data></td>"#,
        // Between two currency fields, the refund names none.
        r#"<div data-field="refund"><dt>Refund</dt><dd>300</dd></div>"#,
    ]);
    // Each row reads its own currency field: an absent one shows the
    // amounts as numbers.
    let html = render("/invoices").await;
    assert_has(&html, &[
        r#"<td data-field="total"><data value="1234567890">GBP 12,345,678.90</data></td>"#,
        r#"<td data-field="adjustments"><ul class="ss-list"><li><data value="-1250">EUR -12.50</data></li><li><data value="99">EUR 0.99</data></li></ul></td>"#,
        r#"<td data-field="adjustments"><ul class="ss-list"><li><data value="-1250">-1250</data></li><li><data value="99">99</data></li></ul></td>"#,
    ]);
}

#[tokio::test]
async fn a_detail_renders_each_kind_of_field() {
    let html = render("/order").await;
    assert_has(&html, &[
        r#"<div class="ss-detail" data-type="OrderView" role="group" aria-label="A-1001"><dl>"#,
        r#"<div data-field="id"><dt>Id</dt><dd>8d1f6c9e-0000-4000-8000-000000000001</dd></div>"#,
        // A member is labeled by its title.
        r#"<div data-field="status"><dt>Status</dt><dd><data value="on_hold">Held for a stock check</data></dd></div>"#,
        // A date, a date-time and a time read as text a reader reads, the
        // value as sent in datetime.
        r#"<div data-field="placedAt"><dt>Placed at</dt><dd><time datetime="2026-10-09T08:30:00Z">9 Oct 2026, 08:30 UTC</time></dd></div>"#,
        r#"<dd><time datetime="2026-10-12">12 Oct 2026</time></dd>"#,
        r#"<div data-field="collectAt"><dt>Collect at</dt><dd><time datetime="14:30:15">14:30</time></dd></div>"#,
        r#"<div data-field="gift"><dt>Gift</dt><dd>No</dd></div>"#,
        r#"<div data-field="shipTo"><dt>Ship to</dt><dd><div class="ss-detail" data-type="Address" role="group" aria-label="Ada Lovelace"><dl><div data-field="recipient"><dt>Recipient</dt><dd>Ada Lovelace</dd></div><div data-field="city"><dt>City</dt><dd>London &amp; Co</dd></div></dl></div></dd></div>"#,
        r#"<div data-field="billTo"><dt>Bill to</dt><dd><div class="ss-detail" data-type="Address" role="group" aria-label="Accounts">"#,
        r#"<div data-field="lines"><dt>Lines</dt><dd><table class="ss-table" data-type="OrderLine"><thead><tr><th scope="col" data-field="sku">Sku</th><th scope="col" data-field="quantity">Quantity</th><th scope="col" data-field="price">Price</th></tr></thead><tbody><tr><td data-field="sku">anvil</td><td data-field="quantity">2</td><td data-field="price"><div class="ss-detail" data-type="Money" role="group"><dl><div data-field="cents"><dt>Cents</dt><dd>1999</dd></div><div data-field="currency"><dt>Currency</dt><dd>GBP</dd></div></dl></div></td></tr></tbody></table></dd></div>"#,
        r#"<div data-field="tags"><dt>Tags</dt><dd><ul class="ss-list"><li>fragile</li><li>heavy</li></ul></dd></div>"#,
        r#"<div data-field="attributes"><dt>Attributes</dt><dd><dl class="ss-map"><div><dt>gate</dt><dd>B</dd></div></dl></dd></div>"#,
        r#"<div data-field="metadata"><dt>Metadata</dt><dd><pre class="ss-json">{"source":"&lt;b&gt;web&lt;/b&gt;"}</pre></dd></div>"#,
        // A value is text: the note's script is escaped.
        r#"<div data-field="note"><dt>Note</dt><dd>&lt;script&gt;alert(1)&lt;/script&gt;</dd></div>"#,
    ]);
    assert!(!html.contains("<script>") && !html.contains("<b>"), "unescaped markup in {html}");
    assert!(!html.contains("internalNote") && !html.contains("do not show"), "the hidden field is shown: {html}");
}

#[tokio::test]
async fn an_absent_value_leaves_its_entry_empty() {
    let html = render("/bare-order").await;
    assert_has(&html, &[
        r#"<div data-field="deliverBy"><dt>Deliver by</dt><dd></dd></div>"#,
        r#"<div data-field="collectAt"><dt>Collect at</dt><dd></dd></div>"#,
        r#"<div data-field="note"><dt>Note</dt><dd></dd></div>"#,
        r#"<div data-field="billTo"><dt>Bill to</dt><dd></dd></div>"#,
        r#"<div data-field="metadata"><dt>Metadata</dt><dd></dd></div>"#,
    ]);
}

#[tokio::test]
async fn a_table_shows_the_summary_fields_under_its_caption() {
    let html = render("/orders").await;
    assert_has(&html, &[
        r#"<table class="ss-table" data-type="OrderView"><caption>Orders</caption><thead><tr><th scope="col" data-field="reference">Reference</th><th scope="col" data-field="status">Status</th><th scope="col" data-field="placedAt">Placed at</th><th scope="col" data-field="shipTo">Ship to</th></tr></thead><tbody>"#,
        r#"<tr><th scope="row" data-field="reference">A-1001</th><td data-field="status"><data value="on_hold">Held for a stock check</data></td><td data-field="placedAt"><time datetime="2026-10-09T08:30:00Z">9 Oct 2026, 08:30 UTC</time></td><td data-field="shipTo">Ada Lovelace</td></tr>"#,
        // A value the enum does not declare is its own label, escaped in
        // the attribute and the text.
        r#"<td data-field="status"><data value="x&quot; onclick=&quot;steal()">x" onclick="steal()</data></td>"#,
    ]);
    assert!(!html.contains(r#"data-field="note""#), "a column the summary fields leave out: {html}");
}

#[tokio::test]
async fn a_record_that_nests_itself_renders_each_level() {
    let html = render("/thread").await;
    assert_has(&html, &[
        r#"<div data-field="text"><dt>Text</dt><dd>First</dd></div><div data-field="replies"><dt>Replies</dt><dd><table class="ss-table" data-type="Comment">"#,
        r#"<tr><td data-field="text">Second</td><td data-field="replies"><table class="ss-table" data-type="Comment">"#,
        r#"<tr><td data-field="text">Third</td><td data-field="replies"><table class="ss-table" data-type="Comment"><thead>"#,
    ]);
}

#[test]
fn an_enum_value_is_labeled_by_its_members_title_else_its_name() {
    assert_eq!(order_status_label("on_hold"), "Held for a stock check");
    assert_eq!(order_status_label("pending"), "Pending");
    assert_eq!(order_status_label("lost"), "lost");
}

#[tokio::test]
async fn a_detail_shows_the_label_the_apps_choices_give_a_value() {
    let html = render("/order/choices").await;
    assert_has(&html, &[
        // Two records down, each component handing the next the choices
        // under its field.
        r#"<td data-field="sku">Anvil &lt;heavy&gt;</td><td data-field="quantity">Two</td>"#,
        r#"<div data-field="currency"><dt>Currency</dt><dd>Pounds sterling</dd></div>"#,
        // A list's items: one labeled, one as it is.
        r#"<ul class="ss-list"><li>Handle with care</li><li>heavy</li></ul>"#,
        // The address shipped to has its city's label, the billing one,
        // which the choices do not name, its own.
        r#"<div data-field="city"><dt>City</dt><dd>London</dd></div>"#,
        r#"<div data-field="city"><dt>City</dt><dd>Leeds</dd></div>"#,
        // A value no choice names shows as it is.
        r#"<div data-field="id"><dt>Id</dt><dd>8d1f6c9e-0000-4000-8000-000000000001</dd></div>"#,
    ]);
    assert!(!html.contains("Anvil <heavy>") && !html.contains("First anvil"), "{html}");
}

#[tokio::test]
async fn a_table_shows_the_label_the_apps_choices_give_a_value() {
    let html = render("/orders/choices").await;
    assert_has(&html, &[
        r#"<th scope="row" data-field="reference">First order</th>"#,
        r#"<td data-field="shipTo">Ada</td>"#,
        r#"<th scope="row" data-field="reference">A-1002</th>"#,
        r#"<td data-field="shipTo">Accounts</td>"#,
    ]);
}

#[tokio::test]
async fn a_date_time_shows_in_utc() {
    let html = render("/order/offset").await;
    assert_has(&html, &[r#"<time datetime="2026-01-01T00:15:00+01:00">31 Dec 2025, 23:15 UTC</time>"#]);
}

#[test]
fn a_time_value_reads_as_text_a_reader_reads() {
    for (sent, shown) in [
        ("2026-10-09T14:30:00Z", "9 Oct 2026, 14:30 UTC"),
        ("2026-10-09T14:30:59.999999Z", "9 Oct 2026, 14:30 UTC"),
        ("2026-10-09T00:15:00+01:00", "8 Oct 2026, 23:15 UTC"),
        ("2026-12-31T23:59:00-00:30", "1 Jan 2027, 00:29 UTC"),
        ("2028-03-01T00:15:00+01:00", "29 Feb 2028, 23:15 UTC"),
        ("2026-06-15 14:30:45", "15 Jun 2026, 14:30 UTC"),
        ("2026-06-15t14:30z", "15 Jun 2026, 14:30 UTC"),
        // Not a date and time: as it is.
        ("2026-02-30T10:00:00Z", "2026-02-30T10:00:00Z"),
        ("2026-10-09T25:00:00Z", "2026-10-09T25:00:00Z"),
        ("2026-10-09T14:30:00+1", "2026-10-09T14:30:00+1"),
        ("1786550463000", "1786550463000"),
        ("", ""),
    ] {
        assert_eq!(date_time_text(sent), shown, "{sent}");
    }
    assert_eq!(date_text("2026-10-09"), "9 Oct 2026");
    assert_eq!(date_text("2024-02-29"), "29 Feb 2024");
    assert_eq!(date_text("2026-02-29"), "2026-02-29");
    assert_eq!(date_text("9 Oct 2026"), "9 Oct 2026");
    assert_eq!(time_text("09:05"), "09:05");
    assert_eq!(time_text("23:59:60"), "23:59");
    assert_eq!(time_text("9:30 AM"), "9:30 AM");
    assert_eq!(time_text("24:00"), "24:00");
}
`

// controlsAppTest is tests/app.rs of fixture-controls-api's Topcoat crate.
const controlsAppTest = `use std::collections::HashMap;
use std::net::SocketAddr;
use std::sync::Arc;
use std::time::Duration;

use async_trait::async_trait;
use axum::extract::Request;
use axum::middleware::Next;
use axum::response::{IntoResponse, Response};
use http::request::Parts;
use schemas_fixture_controls_api_topcoat::api::runtime::{
    ApiError, Authenticator, Principal, RequestContext, ServiceAuthenticator, ServiceCaller,
};
use schemas_fixture_controls_api_topcoat::api::{
    types, HookImplementation, HookReceivePaymentArgs, Implementations, OrderGetOrderArgs, OrderHoldOrderArgs,
    OrderImplementation, OrderListOrdersArgs, StockImplementation, StockReleaseReservationArgs, StockReserveStockArgs,
    WebhookVerifier,
};
use schemas_fixture_controls_api_topcoat::forms::StockReserveStockArgsForm;
use schemas_fixture_controls_api_topcoat::{operations, PageAuthenticator, RouterBuilderFixtureControlsApiExt};
use topcoat::context::Cx;
use topcoat::router::content::Form;
use topcoat::router::request::headers;
use topcoat::router::{header, page, to_bytes, Body, RemoteAddr, Router, RouterBuilderDiscoverExt, StatusCode};
use topcoat::view::{view, View};

#[path = "support/enter.rs"]
mod enter;

struct NoRequests;

#[async_trait]
impl Authenticator for NoRequests {
    async fn authenticate(&self, _request: &Parts) -> Result<Option<Principal>, ApiError> {
        Ok(None)
    }
}

struct NoServices;

#[async_trait]
impl ServiceAuthenticator for NoServices {
    async fn authenticate(&self, _request: &Parts) -> Result<Option<ServiceCaller>, ApiError> {
        Ok(None)
    }
}

// The provider's signature check, which no request here passes.
struct Unsigned;

#[async_trait]
impl WebhookVerifier for Unsigned {
    async fn verify(&self, _request: Request, _next: Next) -> Response {
        (StatusCode::UNAUTHORIZED, "unsigned").into_response()
    }
}

// Ada, who may write stock, signs in to every page but one whose request
// says it is signed out.
struct Caller;

#[async_trait]
impl PageAuthenticator for Caller {
    async fn principal(&self, cx: &Cx) -> Result<Option<Principal>, ApiError> {
        if headers(cx).contains_key("x-signed-out") {
            return Ok(None);
        }
        Ok(Some(Principal::new("ada", ["stock"])))
    }
}

// A shop whose orders take longer than their route allows when slow.
struct Shop {
    slow: bool,
}

#[async_trait]
impl HookImplementation for Shop {
    async fn receive_payment(&self, _ctx: RequestContext, args: HookReceivePaymentArgs) -> Result<types::Receipt, ApiError> {
        Ok(types::Receipt { event_id: args.input.event_id })
    }
}

// Who a call came from, as the implementation reads it: the end user and
// the service, each "-" when the context names none.
fn who(ctx: &RequestContext) -> String {
    let user = ctx.principal.as_ref().map_or("-", |principal| principal.subject.as_str());
    let service = ctx.service_caller.as_ref().map_or("-", |caller| caller.deployable.as_str());
    format!("for {user} by {service}")
}

#[async_trait]
impl StockImplementation for Shop {
    async fn reindex_stock(&self, ctx: RequestContext) -> Result<types::StockRun, ApiError> {
        assert!(ctx.service_caller.is_some(), "an end user reindexed the stock");
        Ok(types::StockRun { done: true })
    }
    async fn reserve_stock(&self, ctx: RequestContext, args: StockReserveStockArgs) -> Result<types::Reservation, ApiError> {
        Ok(types::Reservation { id: format!("{} x{} {}", args.id, args.quantity, who(&ctx)), held: true })
    }
    async fn release_reservation(&self, ctx: RequestContext, args: StockReleaseReservationArgs) -> Result<types::Reservation, ApiError> {
        Ok(types::Reservation { id: format!("{} {}", args.id, who(&ctx)), held: false })
    }
    async fn list_warehouses(&self, _ctx: RequestContext) -> Result<Vec<types::Warehouse>, ApiError> {
        Ok(vec![types::Warehouse { id: "n".to_string(), name: "North".to_string() }])
    }
    async fn list_shipments(&self, _ctx: RequestContext) -> Result<Vec<types::Shipment>, ApiError> {
        Ok(vec![types::Shipment { id: "1".to_string(), warehouse_id: "n".to_string() }])
    }
}

#[async_trait]
impl OrderImplementation for Shop {
    async fn list_orders(&self, _ctx: RequestContext, _args: OrderListOrdersArgs) -> Result<Vec<types::OrderView>, ApiError> {
        Ok(vec![types::OrderView { id: "1".to_string() }])
    }
    async fn get_order(&self, _ctx: RequestContext, args: OrderGetOrderArgs) -> Result<types::OrderView, ApiError> {
        Ok(types::OrderView { id: args.id })
    }
    async fn hold_order(&self, _ctx: RequestContext, args: OrderHoldOrderArgs) -> Result<types::OrderView, ApiError> {
        Ok(types::OrderView { id: args.id })
    }
    async fn place_order(&self, _ctx: RequestContext) -> Result<types::OrderView, ApiError> {
        if self.slow {
            tokio::time::sleep(Duration::from_secs(5)).await;
        }
        Ok(types::OrderView { id: "1".to_string() })
    }
}

fn app(slow: bool) -> Router {
    let shop = Arc::new(Shop { slow });
    let verifier: Arc<dyn WebhookVerifier> = Arc::new(Unsigned);
    let implementations = Implementations {
        hook: shop.clone(),
        order: shop.clone(),
        stock: shop,
        authenticator: Arc::new(NoRequests),
        service_authenticator: Arc::new(NoServices),
        webhook_verifiers: HashMap::from([("stripe".to_string(), verifier)]),
    };
    Router::builder().discover().fixture_controls_api(implementations, Caller).build()
}

async fn post(router: &Router, uri: &str, body: String, length: Option<usize>) -> (StatusCode, http::HeaderMap, String) {
    post_as(router, uri, body, length, None).await
}

// A post from a client at ip, as Topcoat's server records the connection's
// address; none when ip is.
async fn post_as(
    router: &Router,
    uri: &str,
    body: String,
    length: Option<usize>,
    ip: Option<[u8; 4]>,
) -> (StatusCode, http::HeaderMap, String) {
    let mut request = http::Request::builder().method("POST").uri(uri).header(header::CONTENT_TYPE, "application/json");
    if let Some(length) = length {
        request = request.header(header::CONTENT_LENGTH, length);
    }
    if let Some(ip) = ip {
        request = request.extension(RemoteAddr(SocketAddr::from((ip, 40000))));
    }
    let response = router.handle(request.body(Body::from(body)).unwrap()).await;
    let (status, headers) = (response.status(), response.headers().clone());
    let bytes = to_bytes(response.into_body(), usize::MAX).await.unwrap();
    let body = String::from_utf8(bytes.to_vec()).unwrap();
    enter::check_page(uri, &headers, &body);
    (status, headers, body)
}

// The service the app acts for, which fixture-api's server is, and one the
// reservation's from does not list.
fn listed() -> ServiceCaller {
    ServiceCaller::in_process("app", ["fixture-api"])
}

fn unlisted() -> ServiceCaller {
    ServiceCaller::in_process("app", ["fixture-views-api"])
}

// What a call answered: what its implementation saw, or the refusal's
// status and code.
fn answered<T>(result: Result<T, ApiError>, seen: impl FnOnce(T) -> String) -> String {
    match result {
        Ok(value) => seen(value),
        Err(err) => format!("{} {}", err.status.as_u16(), err.code),
    }
}

fn reservation() -> StockReserveStockArgs {
    StockReserveStockArgs { id: "sku-1".to_owned(), quantity: 2.0 }
}

// The webhook keeps its guard, and the @requireService operation, which has
// no end-user call, is called as a service (D37, amended).
#[page("/guards")]
async fn guards(cx: &Cx) -> topcoat::Result<impl View> {
    let hook = operations::can_hook_receive_payment(cx).await.is_ok();
    let run = operations::as_service(&listed()).stock_reindex_stock(cx).await?;
    let said = format!("webhook guard {hook}, reindexed {}", run.done);
    Ok(view! { <p>(said)</p> })
}

// The guards of the @requireService operations, which refuse an end user
// whether or not the route also asks for one.
#[page("/stock/end-user")]
async fn end_user_page(cx: &Cx) -> topcoat::Result<impl View> {
    let reindex = answered(operations::can_stock_reindex_stock(cx).await, |_| "admitted".to_owned());
    let reserve = answered(operations::can_stock_reserve_stock(cx).await, |_| "admitted".to_owned());
    let said = format!("reindex {reindex}, reserve {reserve}");
    Ok(view! { <p>(said)</p> })
}

// A reservation as the listed service, then as the unlisted one.
#[page("/stock/reserve")]
async fn reserve_page(cx: &Cx) -> topcoat::Result<impl View> {
    let listed = answered(operations::as_service(&listed()).stock_reserve_stock(cx, reservation()).await, |r| r.id);
    let unlisted = answered(operations::as_service(&unlisted()).stock_reserve_stock(cx, reservation()).await, |r| r.id);
    let said = format!("listed {listed}, unlisted {unlisted}");
    Ok(view! { <p>(said)</p> })
}

// A release as the service the route's from lists, then as one it does
// not list, then as the end user.
#[page("/stock/release")]
async fn release_page(cx: &Cx) -> topcoat::Result<impl View> {
    let args = || StockReleaseReservationArgs { id: "r-1".to_owned() };
    let listed = answered(operations::as_service(&listed()).stock_release_reservation(cx, args()).await, |r| r.id);
    let other = answered(operations::as_service(&unlisted()).stock_release_reservation(cx, args()).await, |r| r.id);
    let user = answered(operations::stock_release_reservation(cx, args()).await, |r| r.id);
    let said = format!("service {listed}, another {other}, end user {user}");
    Ok(view! { <p>(said)</p> })
}

// The reservation's argument form, which submits as the listed service.
#[page(POST "/stock/reserve")]
async fn reserve_form_page(cx: &Cx, Form(form): Form<StockReserveStockArgsForm>) -> topcoat::Result<impl View> {
    let said = match form.submit_as(cx, &listed()).await {
        Ok(reservation) => reservation.id,
        Err(refused) => format!("refused {}", refused.status.as_u16()),
    };
    Ok(view! { <p>(said)</p> })
}

// A page's status and body, signed in as ada unless signed_out, with form
// as its urlencoded body.
async fn page_answer(router: &Router, method: &str, uri: &str, form: &str, signed_out: bool) -> (StatusCode, String) {
    let mut request = http::Request::builder()
        .method(method)
        .uri(uri)
        .header(header::CONTENT_TYPE, "application/x-www-form-urlencoded");
    if signed_out {
        request = request.header("x-signed-out", "1");
    }
    let response = router.handle(request.body(Body::from(form.to_owned())).unwrap()).await;
    let (status, headers) = (response.status(), response.headers().clone());
    let bytes = to_bytes(response.into_body(), usize::MAX).await.unwrap();
    let html = String::from_utf8(bytes.to_vec()).unwrap();
    enter::check_page(uri, &headers, &html);
    (status, html)
}

const PLACE_ORDER: &str = "/_superschematic/fixture-controls-api/order/place-order";

// A procedure's arguments, none, with as much space between them as given.
fn no_arguments(spaces: usize) -> String {
    format!("[{}]", " ".repeat(spaces))
}

#[tokio::test]
async fn a_webhook_has_no_procedure_and_its_route_checks_the_signature() {
    let router = app(false);
    let (status, _, _) = post(&router, "/_superschematic/fixture-controls-api/hook/receive-payment", no_arguments(0), None).await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    let (status, _, body) = post(&router, "/api/hooks/payment", r#"{"eventId":"1"}"#.to_string(), None).await;
    assert_eq!(status, StatusCode::UNAUTHORIZED, "{body}");
    assert_eq!(body, "unsigned");
    let request = http::Request::builder().uri("/guards").body(Body::empty()).unwrap();
    let response = router.handle(request).await;
    let headers = response.headers().clone();
    let bytes = to_bytes(response.into_body(), usize::MAX).await.unwrap();
    let body = String::from_utf8(bytes.to_vec()).unwrap();
    enter::check_page("/guards", &headers, &body);
    assert!(body.contains("webhook guard true, reindexed true"), "{body}");
}

#[tokio::test]
async fn an_operation_only_services_call_has_no_procedure() {
    let router = app(false);
    let (status, _, _) = post(&router, "/_superschematic/fixture-controls-api/stock/reindex-stock", no_arguments(0), None).await;
    assert_eq!(status, StatusCode::NOT_FOUND);
    // @allowService admits an end user, so its procedure is registered: it
    // refuses a body that is not its JSON rather than answering 404.
    let (status, _, _) = post(&router, "/_superschematic/fixture-controls-api/stock/release-reservation", "{".to_string(), None).await;
    assert_eq!(status, StatusCode::BAD_REQUEST);
}

#[tokio::test]
async fn an_end_user_is_refused_an_operation_only_services_call() {
    let router = app(false);
    let (status, body) = page_answer(&router, "GET", "/stock/end-user", "", false).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert!(body.contains("reindex 401 service_unauthorized, reserve 401 service_unauthorized"), "{body}");
    let (_, body) = page_answer(&router, "GET", "/stock/end-user", "", true).await;
    assert!(body.contains("reindex 401 service_unauthorized, reserve 401 service_unauthorized"), "{body}");
}

#[tokio::test]
async fn a_listed_caller_reserves_for_the_signed_in_reader() {
    let (status, body) = page_answer(&app(false), "GET", "/stock/reserve", "", false).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert!(body.contains("listed sku-1 x2 for ada by app,"), "{body}");
}

#[tokio::test]
async fn a_caller_from_does_not_list_is_forbidden() {
    let (_, body) = page_answer(&app(false), "GET", "/stock/reserve", "", false).await;
    assert!(body.contains("unlisted 403 service_forbidden"), "{body}");
}

#[tokio::test]
async fn a_reservation_needs_an_end_user_to_forward() {
    let (_, body) = page_answer(&app(false), "GET", "/stock/reserve", "", true).await;
    assert!(body.contains("listed 401 unauthorized, unlisted 403 service_forbidden"), "{body}");
}

#[tokio::test]
async fn an_allow_service_caller_stands_in_for_the_reader() {
    // Signed out or in, the service the route's from lists is admitted
    // alone, the implementation seeing no end user, while the end user's
    // call meets the end-user step.
    let (_, body) = page_answer(&app(false), "GET", "/stock/release", "", true).await;
    assert!(body.contains("service r-1 for - by app,"), "{body}");
    assert!(body.contains("end user 401 unauthorized"), "{body}");
    let (_, body) = page_answer(&app(false), "GET", "/stock/release", "", false).await;
    assert!(body.contains("service r-1 for - by app,"), "{body}");
    assert!(body.contains("end user r-1 for ada by -"), "{body}");
}

#[tokio::test]
async fn an_allow_service_caller_from_does_not_list_needs_an_end_user() {
    // A service the route's from does not list is not refused: it goes on
    // to the end-user step, as the route sends it on (D37), so a signed-out
    // page is refused 401 and a signed-in one runs for the reader, the
    // implementation seeing the reader and the service.
    let (_, body) = page_answer(&app(false), "GET", "/stock/release", "", true).await;
    assert!(body.contains("another 401 unauthorized,"), "{body}");
    let (_, body) = page_answer(&app(false), "GET", "/stock/release", "", false).await;
    assert!(body.contains("another r-1 for ada by app,"), "{body}");
}

#[tokio::test]
async fn a_service_only_form_submits_as_a_service() {
    let router = app(false);
    let (status, body) = page_answer(&router, "POST", "/stock/reserve", "id=sku-1&quantity=3", false).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert!(body.contains("sku-1 x3 for ada by app"), "{body}");
    let (_, body) = page_answer(&router, "POST", "/stock/reserve", "id=sku-1&quantity=lots", false).await;
    assert!(body.contains("refused 422"), "{body}");
    let (_, body) = page_answer(&router, "POST", "/stock/reserve", "id=sku-1&quantity=3", true).await;
    assert!(body.contains("refused 401"), "{body}");
}

#[tokio::test]
async fn a_procedure_answers_its_routes_rate_limit_as_a_problem() {
    let router = app(false);
    for _ in 0..2 {
        let (status, _, body) = post(&router, PLACE_ORDER, no_arguments(0), None).await;
        assert_eq!(status, StatusCode::OK, "{body}");
        assert!(body.contains(r#""ok""#), "{body}");
    }
    let (status, headers, body) = post(&router, PLACE_ORDER, no_arguments(0), None).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert!(body.contains(r#""err""#) && body.contains(r#""code":"too_many_requests""#) && body.contains(r#""v":"429""#), "{body}");
    assert!(headers.contains_key(header::RETRY_AFTER), "{headers:?}");
}

#[tokio::test]
async fn each_client_of_a_procedure_has_its_own_budget() {
    let router = app(false);
    let (ada, bob) = (Some([10, 0, 0, 1]), Some([10, 0, 0, 2]));
    for _ in 0..2 {
        let (_, _, body) = post_as(&router, PLACE_ORDER, no_arguments(0), None, ada).await;
        assert!(body.contains(r#""ok""#), "{body}");
    }
    let (status, headers, body) = post_as(&router, PLACE_ORDER, no_arguments(0), None, ada).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert!(body.contains(r#""err""#) && body.contains(r#""code":"too_many_requests""#) && body.contains(r#""v":"429""#), "{body}");
    assert!(headers.contains_key(header::RETRY_AFTER), "{headers:?}");
    // Another client's budget is its own.
    let (_, _, body) = post_as(&router, PLACE_ORDER, no_arguments(0), None, bob).await;
    assert!(body.contains(r#""ok""#), "{body}");
}

#[tokio::test]
async fn a_procedure_answers_its_routes_body_limit_as_a_problem() {
    const MEBIBYTE: usize = 1024 * 1024;
    // Past Topcoat's own 2 MiB and within the route's 3: the arguments are
    // read and the order placed.
    let (_, _, body) = post(&app(false), PLACE_ORDER, no_arguments(5 * MEBIBYTE / 2), None).await;
    assert!(body.contains(r#""ok""#), "{body}");
    // Past the route's 3, sent or declared.
    let (status, _, body) = post(&app(false), PLACE_ORDER, no_arguments(3 * MEBIBYTE), None).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert!(body.contains(r#""err""#) && body.contains(r#""code":"payload_too_large""#) && body.contains(r#""v":"413""#), "{body}");
    let (_, _, body) = post(&app(false), PLACE_ORDER, no_arguments(0), Some(4 * MEBIBYTE)).await;
    assert!(body.contains(r#""code":"payload_too_large""#), "{body}");
}

// A post to the JSON API from a client at ip, as Topcoat's server records
// the connection's address; none when ip is.
async fn post_from(router: &Router, uri: &str, ip: Option<[u8; 4]>) -> StatusCode {
    let mut request = http::Request::builder().method("POST").uri(uri);
    if let Some(ip) = ip {
        request = request.extension(RemoteAddr(SocketAddr::from((ip, 40000))));
    }
    router.handle(request.body(Body::empty()).unwrap()).await.status()
}

#[tokio::test]
async fn each_client_of_a_json_api_route_has_its_own_budget() {
    let router = app(false);
    let (ada, bob) = (Some([10, 0, 0, 1]), Some([10, 0, 0, 2]));
    for _ in 0..2 {
        assert_eq!(post_from(&router, "/api/orders", ada).await, StatusCode::OK);
    }
    assert_eq!(post_from(&router, "/api/orders", ada).await, StatusCode::TOO_MANY_REQUESTS);
    assert_eq!(post_from(&router, "/api/orders", bob).await, StatusCode::OK);
    // Clients Topcoat has no address for share the runtime's fallback
    // bucket, apart from the clients it knows.
    for _ in 0..2 {
        assert_eq!(post_from(&router, "/api/orders", None).await, StatusCode::OK);
    }
    assert_eq!(post_from(&router, "/api/orders", None).await, StatusCode::TOO_MANY_REQUESTS);
    assert_eq!(post_from(&router, "/api/orders", bob).await, StatusCode::OK);
}

#[tokio::test]
async fn a_procedure_answers_its_routes_timeout_as_a_problem() {
    let (status, _, body) = post(&app(true), PLACE_ORDER, no_arguments(0), None).await;
    assert_eq!(status, StatusCode::OK, "{body}");
    assert!(body.contains(r#""err""#) && body.contains(r#""code":"gateway_timeout""#) && body.contains(r#""v":"504""#), "{body}");
}
`

// serviceCallsAppTest is tests/app.rs of fixture-service-calls-api's
// Topcoat crate.
const serviceCallsAppTest = `use std::sync::Arc;

use async_trait::async_trait;
use http::request::Parts;
use schemas_fixture_service_calls_api_topcoat::api::runtime::{ApiError, RequestContext, ServiceAuthenticator, ServiceCaller};
use schemas_fixture_service_calls_api_topcoat::api::{
    types, Implementations, StockGetLevelArgs, StockImplementation, StockReserveStockArgs,
};
use schemas_fixture_service_calls_api_topcoat::{operations, RouterBuilderFixtureServiceCallsApiExt};
use topcoat::context::Cx;
use topcoat::router::{page, to_bytes, Body, Router, RouterBuilderDiscoverExt, StatusCode};
use topcoat::view::{view, View};

#[path = "support/enter.rs"]
mod enter;

struct NoServices;

#[async_trait]
impl ServiceAuthenticator for NoServices {
    async fn authenticate(&self, _request: &Parts) -> Result<Option<ServiceCaller>, ApiError> {
        Ok(None)
    }
}

struct Stock;

#[async_trait]
impl StockImplementation for Stock {
    async fn get_level(&self, _ctx: RequestContext, args: StockGetLevelArgs) -> Result<types::StockLevel, ApiError> {
        Ok(types::StockLevel { sku: args.sku, on_hand: 3.0 })
    }
    async fn reindex_stock(&self, ctx: RequestContext) -> Result<types::StockRun, ApiError> {
        assert!(ctx.service_caller.is_some(), "an end user reindexed the stock");
        Ok(types::StockRun { done: true })
    }
    async fn reserve_stock(&self, ctx: RequestContext, args: StockReserveStockArgs) -> Result<types::Reservation, ApiError> {
        assert!(ctx.principal.is_none(), "a reservation forwarded an end user");
        let by = ctx.service_caller.map_or_else(|| "-".to_owned(), |caller| caller.deployable);
        Ok(types::Reservation { id: format!("{} x{} by {by}", args.sku, args.quantity) })
    }
}

fn app() -> Router {
    let implementations = Implementations { stock: Arc::new(Stock), service_authenticator: Arc::new(NoServices) };
    Router::builder().discover().fixture_service_calls_api(implementations).build()
}

// The service the app acts for, which fixture-api's server is, and one the
// reservation's from does not list.
fn listed() -> ServiceCaller {
    ServiceCaller::in_process("app", ["fixture-api"])
}

fn unlisted() -> ServiceCaller {
    ServiceCaller::in_process("app", ["fixture-views-api"])
}

// What a call answered: what its implementation saw, or the refusal's
// status and code.
fn answered<T>(result: Result<T, ApiError>, seen: impl FnOnce(T) -> String) -> String {
    match result {
        Ok(value) => seen(value),
        Err(err) => format!("{} {}", err.status.as_u16(), err.code),
    }
}

fn reservation() -> StockReserveStockArgs {
    StockReserveStockArgs { sku: "sku-1".to_owned(), quantity: 2.0 }
}

// The guards and calls of the operations, from a page with no end user:
// the end user's guards of the @requireService operations refuse it, and
// a service caller is admitted on its service step alone.
#[page("/stock")]
async fn stock_page(cx: &Cx) -> topcoat::Result<impl View> {
    let reindex = answered(operations::can_stock_reindex_stock(cx).await, |_| "admitted".to_owned());
    let recount = answered(operations::can_stock_recount_stock(cx).await, |_| "admitted".to_owned());
    let level = answered(operations::stock_get_level(cx, StockGetLevelArgs { sku: "sku-1".to_owned() }).await, |level| level.on_hand.to_string());
    let (fixture_api, views_api) = (listed(), unlisted());
    let (as_listed, as_unlisted) = (operations::as_service(&fixture_api), operations::as_service(&views_api));
    let reindexed = answered(as_unlisted.stock_reindex_stock(cx).await, |run| run.done.to_string());
    let guard = answered(as_listed.can_stock_reserve_stock(cx).await, |caller| format!("{caller:?}"));
    let reserved = answered(as_listed.stock_reserve_stock(cx, reservation()).await, |reservation| reservation.id);
    let refused = answered(as_unlisted.stock_reserve_stock(cx, reservation()).await, |reservation| reservation.id);
    let said = format!(
        "end user: reindex {reindex}, recount {recount}, level {level}; service: reindexed {reindexed}, guard {guard}, reserved {reserved}, unlisted {refused}"
    );
    Ok(view! { <p>(said)</p> })
}

#[tokio::test]
async fn a_service_caller_is_admitted_on_its_service_step_alone() {
    let request = http::Request::builder().uri("/stock").body(Body::empty()).unwrap();
    let response = app().handle(request).await;
    let (status, headers) = (response.status(), response.headers().clone());
    let bytes = to_bytes(response.into_body(), usize::MAX).await.unwrap();
    let body = String::from_utf8(bytes.to_vec()).unwrap();
    enter::check_page("/stock", &headers, &body);
    assert_eq!(status, StatusCode::OK, "{body}");
    assert!(body.contains("end user: reindex 401 service_unauthorized, recount 401 service_unauthorized, level 3;"), "{body}");
    assert!(body.contains("service: reindexed true, guard None, reserved sku-1 x2 by app, unlisted 403 service_forbidden"), "{body}");
}

#[tokio::test]
async fn the_json_api_refuses_a_request_without_a_service_credential() {
    let request = http::Request::builder().method("POST").uri("/api/stock/reindex").body(Body::empty()).unwrap();
    assert_eq!(app().handle(request).await.status(), StatusCode::UNAUTHORIZED);
}
`

// identityAppTest is tests/app.rs of fixture-user-routes-api's Topcoat
// crate, beside tests/identity.sql, the DDL of fixture-user-model-db that
// the identity runtimes' stores run against (runtime/http/testdata).
const identityAppTest = `use std::sync::Arc;
use std::time::SystemTime;

use async_trait::async_trait;
use schemas_fixture_user_routes_api_topcoat::api::runtime::identity::{
    hash_password, Config, IdentityAuthenticator, NewUser, Rusqlite, SqlStore, Store, HOST_COOKIE_NAME,
};
use schemas_fixture_user_routes_api_topcoat::api::runtime::{ApiError, Principal, RequestContext};
use schemas_fixture_user_routes_api_topcoat::api::{identity, types, GreetingImplementation, Implementations};
use schemas_fixture_user_routes_api_topcoat::{operations, IdentityPageAuthenticator, RouterBuilderFixtureUserRoutesApiExt};
use serde_json::{json, Value};
use topcoat::context::Cx;
use topcoat::router::{page, to_bytes, Body, OriginPolicy, Router, RouterBuilderDiscoverExt, StatusCode};
use topcoat::view::{view, View};

#[path = "support/enter.rs"]
mod enter;

const CONFIG: &str = r#"{"password": {"argon2": {"memoryKiB": 64, "iterations": 1, "parallelism": 1}}}"#;
const PASSWORD: &str = "correct horse";

struct Greetings;

fn name_of(principal: &Principal) -> String {
    principal.claims.get("name").and_then(Value::as_str).unwrap_or_default().to_string()
}

#[async_trait]
impl GreetingImplementation for Greetings {
    async fn greet(&self, ctx: RequestContext) -> Result<types::Greeting, ApiError> {
        Ok(types::Greeting { message: format!("Hello, {}", ctx.principal.as_ref().map(name_of).unwrap_or_default()) })
    }
}

// The API over a SQLite database of the authDb's tables: an administrator
// holding the identity permissions, and a member holding none.
async fn implementations() -> Implementations {
    let connection = rusqlite::Connection::open_in_memory().unwrap();
    connection.execute_batch(include_str!("identity.sql")).unwrap();
    let store: Arc<SqlStore> = Arc::new(identity::store(Rusqlite::new(connection).unwrap()).unwrap());
    let config = Config::parse(CONFIG.as_bytes()).unwrap();
    let hash = hash_password(PASSWORD, config.argon2_params()).unwrap();
    let user = |login: &str, name: &str| NewUser {
        login: login.to_string(),
        name: name.to_string(),
        password_hash: hash.clone(),
        at: SystemTime::now(),
    };
    let admin = store.create_user(user("admin@example.com", "Admin")).await.unwrap();
    store.create_user(user("member@example.com", "Member")).await.unwrap();
    let role = store.create_role("admin", &["identity".to_string()]).await.unwrap();
    store.grant_role(&admin.id, &role.id, SystemTime::now()).await.unwrap();
    let service = Arc::new(identity::service(store, config).unwrap());
    Implementations { greeting: Arc::new(Greetings), authenticator: Arc::new(IdentityAuthenticator::new(service)) }
}

async fn greet(cx: &Cx) -> String {
    match operations::greeting_greet(cx).await {
        Ok(greeting) => greeting.message,
        Err(err) => err.to_string(),
    }
}

#[page("/greeting")]
async fn greeting_page(cx: &Cx) -> topcoat::Result<impl View> {
    let said = greet(cx).await;
    Ok(view! { <p>(said)</p> })
}

#[page(POST "/greet")]
async fn greet_page(cx: &Cx) -> topcoat::Result<impl View> {
    let said = greet(cx).await;
    Ok(view! { <p>(said)</p> })
}

#[page("/users")]
async fn users_page(cx: &Cx) -> topcoat::Result<impl View> {
    let said = match operations::can_account_admin_list_users(cx).await {
        Ok(caller) => format!("users readable by {}", caller.as_ref().map(name_of).unwrap_or_default()),
        Err(err) => err.to_string(),
    };
    Ok(view! { <p>(said)</p> })
}

// The app's pages read a caller from the identity service the JSON API
// authenticates with. Topcoat's origin policy trusts the origins given.
async fn app(trusted: &[&str]) -> Router {
    let implementations = implementations().await;
    let pages = IdentityPageAuthenticator::of(&implementations);
    Router::builder()
        .with(OriginPolicy::trust_origins(trusted.iter().copied()))
        .discover()
        .fixture_user_routes_api(implementations, pages)
        .build()
}

struct Reply {
    status: StatusCode,
    cookies: Vec<String>,
    body: String,
}

async fn send(router: &Router, method: &str, uri: &str, headers: &[(&str, &str)], body: Option<Value>) -> Reply {
    let mut request = http::Request::builder().method(method).uri(uri).header("host", "app.example.com");
    for (name, value) in headers {
        request = request.header(*name, *value);
    }
    let body = body.map_or_else(Body::empty, |body| Body::from(body.to_string()));
    let response = router.handle(request.body(body).unwrap()).await;
    let (status, response_headers) = (response.status(), response.headers().clone());
    let cookies = response_headers.get_all("set-cookie").iter().map(|value| value.to_str().unwrap().to_string()).collect();
    let bytes = to_bytes(response.into_body(), usize::MAX).await.unwrap();
    let body = String::from_utf8(bytes.to_vec()).unwrap();
    enter::check_page(uri, &response_headers, &body);
    Reply { status, cookies, body }
}

// Signs in through the mounted JSON API with a cookie session, and answers
// the Cookie header that carries it.
async fn sign_in(router: &Router, login: &str) -> String {
    let credentials = json!({"login": login, "password": PASSWORD, "session": "cookie"});
    let reply = send(router, "POST", "/api/auth/login", &[("sec-fetch-site", "same-origin")], Some(credentials)).await;
    assert_eq!(reply.status, StatusCode::OK, "{}", reply.body);
    let cookie = reply.cookies.first().expect("the session cookie").split(';').next().unwrap().to_string();
    assert!(cookie.starts_with(&format!("{HOST_COOKIE_NAME}=")), "{cookie}");
    cookie
}

#[tokio::test]
async fn a_page_admits_the_user_the_api_signed_in() {
    let router = app(&[]).await;
    let body = send(&router, "GET", "/greeting", &[], None).await.body;
    assert!(body.contains("401 unauthorized: Authentication required"), "{body}");

    let admin = sign_in(&router, "admin@example.com").await;
    let reply = send(&router, "GET", "/greeting", &[("cookie", &admin)], None).await;
    assert_eq!(reply.status, StatusCode::OK);
    assert!(reply.body.contains("Hello, Admin"), "{}", reply.body);
    assert!(send(&router, "GET", "/users", &[("cookie", &admin)], None).await.body.contains("users readable by Admin"));

    let member = sign_in(&router, "member@example.com").await;
    let body = send(&router, "GET", "/users", &[("cookie", &member)], None).await.body;
    assert!(body.contains("403 forbidden: Insufficient permissions"), "{body}");

    // A bearer session the API's login answered signs a page in too.
    let credentials = json!({"login": "member@example.com", "password": PASSWORD});
    let reply = send(&router, "POST", "/api/auth/login", &[], Some(credentials)).await;
    let token: Value = serde_json::from_str(&reply.body).unwrap();
    let bearer = format!("Bearer {}", token["data"]["token"].as_str().unwrap());
    let body = send(&router, "GET", "/greeting", &[("authorization", &bearer)], None).await.body;
    assert!(body.contains("Hello, Member"), "{body}");
}

#[tokio::test]
async fn a_page_refuses_another_sites_cookie_request() {
    // Topcoat's origin policy refuses another site's POST before a page
    // runs.
    let router = app(&[]).await;
    let admin = sign_in(&router, "admin@example.com").await;
    let cross_site = [("cookie", admin.as_str()), ("origin", "https://evil.example.com"), ("sec-fetch-site", "cross-site")];
    assert_eq!(send(&router, "POST", "/greet", &cross_site, None).await.status, StatusCode::FORBIDDEN);

    // An origin the app's policy trusts and the identity config does not:
    // the page's cookie is refused as the JSON API refuses it.
    let router = app(&["https://partner.example.com"]).await;
    let admin = sign_in(&router, "admin@example.com").await;
    let partner = [("cookie", admin.as_str()), ("origin", "https://partner.example.com"), ("sec-fetch-site", "cross-site")];
    let body = send(&router, "POST", "/greet", &partner, None).await.body;
    assert!(body.contains("403 cross_origin: Cross-origin request refused"), "{body}");
    let reply = send(&router, "POST", "/api/auth/logout", &partner, None).await;
    assert_eq!(reply.status, StatusCode::FORBIDDEN, "{}", reply.body);
    assert!(reply.body.contains(r#""code":"cross_origin""#), "{}", reply.body);

    let same_site = [("cookie", admin.as_str()), ("sec-fetch-site", "same-origin")];
    let body = send(&router, "POST", "/greet", &same_site, None).await.body;
    assert!(body.contains("Hello, Admin"), "{body}");
}

#[tokio::test]
async fn a_page_clears_the_cookie_of_an_ended_session() {
    let router = app(&[]).await;
    let admin = sign_in(&router, "admin@example.com").await;
    let reply = send(&router, "POST", "/api/auth/logout", &[("cookie", &admin), ("sec-fetch-site", "same-origin")], None).await;
    assert_eq!(reply.status, StatusCode::OK, "{}", reply.body);

    let reply = send(&router, "GET", "/greeting", &[("cookie", &admin)], None).await;
    assert!(reply.body.contains("401 unauthorized: Authentication required"), "{}", reply.body);
    let cleared = format!("{HOST_COOKIE_NAME}=; Path=/; Max-Age=0");
    assert!(reply.cookies.iter().any(|cookie| cookie.starts_with(&cleared)), "{:?}", reply.cookies);
}
`
