package servergen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// The Rust row feature operations fixture (#723): fixture-references-api
// built as a Rust API over fixture-references-db, its files in
// fixture-references-files, and references-rust-stack, which serves it
// from its default server on the local target.
const (
	rustRowFeaturesStackRoot  = "testdata/rowfeatures/rust/services"
	rustRowFeaturesStack      = "references-rust-stack"
	rustRowFeaturesServer     = "fixture-references-api"
	rustRowFeaturesDB         = "fixture-references-db"
	rustRowFeaturesBucket     = "fixture-references-files"
	rustRowFeaturesGoldenRoot = "testdata/golden/rowfeatures/rust"
)

// rustRowFeaturesOrder is the order a build-all builds the fixture in.
var rustRowFeaturesOrder = []string{rustRowFeaturesDB, rustRowFeaturesBucket, rustRowFeaturesServer, rustRowFeaturesStack}

// loadRustRowFeaturesFixture loads the fixture with the core registry and
// stacktest's fake target, the database on Postgres with its Rust types.
func loadRustRowFeaturesFixture(t *testing.T) fixture {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), &stacktest.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	for _, name := range rustRowFeaturesOrder {
		root := tsBehaviorsServicesRoot
		if name == rustRowFeaturesStack {
			root = rustRowFeaturesStackRoot
		}
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(root, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		f.schemas[name], f.configs[name] = schema, cfg
	}
	enabled := map[string]any{"enabled": true}
	f.configs[rustRowFeaturesDB].Outputs = map[string]any{
		"types": map[string]any{"go": enabled, "rust": enabled},
		"sql":   map[string]any{"dialects": []any{"postgres"}},
	}
	f.configs[rustRowFeaturesServer].Outputs = map[string]any{
		"types": map[string]any{"rust": enabled},
		"api":   map[string]any{"enabled": true, "language": "RUST"},
	}
	return f
}

// TestRustRowFeaturesServerGolden: the Rust server of
// fixture-references-api builds its Implementations with the pool of its
// database, through whose repositories the router runs the row feature
// operations, and the bucket that holds their files, which it opens for
// Deps too (#723). Its main.rs is laid out as rustfmt lays it out.
// Regenerate with:
//
//	go test ./internal/generator/servergen -run TestRustRowFeaturesServerGolden -update
func TestRustRowFeaturesServerGolden(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadRustRowFeaturesFixture(t)
	f.build(t, repoRoot, rustFakePaths(repoRoot), rustRowFeaturesOrder...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	dir := servergen.ServerDir(out, rustRowFeaturesStack, rustRowFeaturesServer)
	files := map[string]string{}
	for _, file := range []string{servergen.RustManifestFile, servergen.RustMainFile} {
		files[filepath.Join("server", rustRowFeaturesStack, rustRowFeaturesServer, filepath.FromSlash(file))] = filepath.Join(dir, filepath.FromSlash(file))
	}
	compareGoldens(t, rustRowFeaturesGoldenRoot, files)

	source := filepath.Join(dir, filepath.FromSlash(servergen.RustMainFile))
	main, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Implementations::new(", "fixture_references_db_pool.clone()", "Arc::clone(&fixture_references_files_bucket)"} {
		if !strings.Contains(string(main), want) {
			t.Errorf("the server's main.rs lacks %s", want)
		}
	}
	if rustfmt, err := exec.LookPath("rustfmt"); err == nil {
		if diff, err := exec.Command(rustfmt, "--edition", "2021", "--check", source).CombinedOutput(); err != nil {
			t.Errorf("rustfmt lays out %s otherwise: %v\n%s", source, err, diff)
		}
	}
}

// TestRustRowFeaturesServerContentBucketAndFieldKeys verifies that a Rust
// server with @rowFeatureOperations (and no @tableOperation) wires a
// content-addressed bucket (D142) and Encrypted<T> field keys (#723) cleanly
// across rowfeatures.rs, deps.rs, and main.rs.
func TestRustRowFeaturesServerContentBucketAndFieldKeys(t *testing.T) {
	const keyType, keyField = "RefKeys", "REF_FIELD_KEYS"
	repoRoot := t.TempDir()
	f := loadRustRowFeaturesFixture(t)
	f.configs[rustRowFeaturesBucket].ContentAddressed = true
	f.configs[rustRowFeaturesBucket].MaxBytes = 1 << 20

	var title *ir.FieldDef
	if td := f.schemas[rustRowFeaturesDB].Types["Ticket"]; td != nil {
		for _, fd := range td.Fields {
			if fd != nil && fd.Name == "title" {
				title = fd
			}
		}
	}
	if title == nil {
		t.Fatal("fixture-references-db has no Ticket.title")
	}
	title.EncryptedAtRest, title.Secret = true, true
	sql, _ := f.configs[rustRowFeaturesDB].Outputs["sql"].(map[string]any)
	sql["encryption"] = map[string]any{"key": keyType + "." + keyField}
	api := f.schemas[rustRowFeaturesServer]
	api.Types[keyType] = &ir.TypeDef{
		Name:    keyType,
		Role:    ir.RoleEmbeddedStruct,
		EnvVars: true,
		Fields: []*ir.FieldDef{{
			Name:     keyField,
			TypeRef:  ir.TypeRef{Name: "string"},
			Required: true,
			Secret:   true,
		}},
	}

	f.build(t, repoRoot, rustFakePaths(repoRoot), rustRowFeaturesOrder...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	mainPath := filepath.Join(servergen.ServerDir(out, rustRowFeaturesStack, rustRowFeaturesServer), filepath.FromSlash(servergen.RustMainFile))
	mainBytes, err := os.ReadFile(mainPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"::rowfeatures::field_keys(&",
		"ContentBucket::new(Arc::clone(&fixture_references_files_bucket), 1048576)",
	} {
		if !strings.Contains(string(mainBytes), want) {
			t.Errorf("main.rs missing %q:\n%s", want, mainBytes)
		}
	}
	rfPath := filepath.Join(out, "api", rustRowFeaturesServer, "src", "rowfeatures.rs")
	rfBytes, err := os.ReadFile(rfPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"pub fn field_keys(",
		"AttachmentBucket::Content(attachments)",
		".with_keys(field_keys)",
	} {
		if !strings.Contains(string(rfBytes), want) {
			t.Errorf("rowfeatures.rs missing %q:\n%s", want, rfBytes)
		}
	}
	if rustfmt, err := exec.LookPath("rustfmt"); err == nil {
		for _, file := range []string{mainPath, filepath.Join(filepath.Dir(rfPath), "lib.rs")} {
			if diff, err := exec.Command(rustfmt, "--edition", "2021", "--check", file).CombinedOutput(); err != nil {
				t.Errorf("rustfmt lays out %s otherwise: %v\n%s", file, err, diff)
			}
		}
	}
}
