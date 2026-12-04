package rustgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/graphdesc"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// versionFieldSchema is recipesSchema with Card, a versioned table whose
// struct refuses a key it does not declare.
func versionFieldSchema() *ir.Schema {
	schema := recipesSchema()
	schema.Types["Card"] = &ir.TypeDef{Name: "Card", Role: ir.RoleDBTable, Versioned: true, DenyUnknownFields: true, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	return schema
}

// generateVersionField generates schema's types crate under
// rust.version_field = value ("" for a zero RustConfig) into a new
// directory, and returns the output and the directory.
func generateVersionField(t *testing.T, schema *ir.Schema, value string, opts Options) (*ModuleOutput, string) {
	t.Helper()
	opts.Naming.Rust.VersionField = value
	output, err := Generate(schema, opts)
	if err != nil {
		t.Fatalf("generate under version_field = %q: %v", value, err)
	}
	dir := filepath.Join(testpaths.TempDir(t), output.CrateName)
	if err := SetLocalPaths(output, testpaths.Local(t), dir); err != nil {
		t.Fatal(err)
	}
	if err := WriteTypes(output, dir); err != nil {
		t.Fatal(err)
	}
	return output, dir
}

func readCrateFile(t *testing.T, dir, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "src", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestVersionFieldOffLeavesTheFieldOut: rust.version_field at its default,
// written out or not, gives a versioned table's struct `version` under the
// key `_version`; "off" leaves it out of the structs, their serde and their
// validators, while HistoryRecord and the repositories' row types keep
// their own `version`.
func TestVersionFieldOffLeavesTheFieldOut(t *testing.T) {
	opts := Options{SchemaName: "recipes"}
	_, zeroDir := generateVersionField(t, versionFieldSchema(), "", opts)
	_, onDir := generateVersionField(t, versionFieldSchema(), naming.RustOn, opts)
	output, offDir := generateVersionField(t, versionFieldSchema(), naming.RustOff, opts)

	for _, file := range []string{"types.rs", "validators.rs", "orm.rs"} {
		if zero, on := readCrateFile(t, zeroDir, file), readCrateFile(t, onDir, file); zero != on {
			t.Errorf("%s differs between a zero [rust] and version_field = \"on\"", file)
		}
	}
	onTypes := readCrateFile(t, onDir, "types.rs")
	for _, want := range []string{"pub version: i64,", `state.serialize_field("_version", &self.version)?;`} {
		if !strings.Contains(onTypes, want) {
			t.Errorf("types.rs under \"on\" lacks %q", want)
		}
	}

	offTypes := readCrateFile(t, offDir, "types.rs")
	if strings.Contains(offTypes, "_version") {
		t.Errorf("types.rs under \"off\" names _version:\n%s", offTypes)
	}
	for _, name := range []string{"Recipe", "Card"} {
		_, body, _ := strings.Cut(offTypes, "pub struct "+name+" {\n")
		body, _, _ = strings.Cut(body, "\n}")
		if strings.Contains(body, "version") {
			t.Errorf("struct %s under \"off\" has a version field:\n%s", name, body)
		}
	}
	if !strings.Contains(offTypes, "pub struct HistoryRecord<T> {\n    pub version: i64,") {
		t.Errorf("types.rs under \"off\" lacks HistoryRecord's own version:\n%s", offTypes)
	}
	if offValidators := readCrateFile(t, offDir, "validators.rs"); strings.Contains(offValidators, "_version") {
		t.Errorf("validators.rs under \"off\" names _version")
	}
	_, row, found := strings.Cut(readCrateFile(t, offDir, "orm.rs"), "pub struct RecipeRow {\n")
	row, _, _ = strings.Cut(row, "\n}")
	if !found || !strings.Contains(row, "pub version: i64,") {
		t.Errorf("RecipeRow in orm.rs under \"off\" lacks version:\n%s", row)
	}
	for _, typ := range output.Types {
		for _, f := range typ.Fields {
			if f.IsVersion || f.Name == "_version" {
				t.Errorf("%s.%s under \"off\" is the version field", typ.Name, f.Name)
			}
		}
	}
	if !output.HasVersionedTypes {
		t.Error("HasVersionedTypes is false under \"off\": HistoryRecord is declared for a versioned table either way")
	}
}

// TestVersionFieldOffLeavesTheVersionOutOfAGraphsReads: a version graph
// reads _version into each kind's typed value under "on", and reads no
// column into a field the struct does not have under "off".
func TestVersionFieldOffLeavesTheVersionOutOfAGraphsReads(t *testing.T) {
	const service = "fixture-version-graph-db"
	schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
	if err != nil {
		t.Fatalf("load %s: %v", service, err)
	}
	for _, tc := range []struct {
		value string
		reads bool
	}{{naming.RustOn, true}, {naming.RustOff, false}} {
		output, err := Generate(schema, Options{SchemaName: service, Naming: naming.Naming{Rust: naming.RustConfig{VersionField: tc.value}}})
		if err != nil {
			t.Fatalf("generate under %q: %v", tc.value, err)
		}
		if len(output.VersionGraphs) == 0 {
			t.Fatalf("%s has no version graph", service)
		}
		for _, g := range output.VersionGraphs {
			for _, kind := range g.Kinds {
				reads := false
				for _, c := range kind.Reads {
					if c.Column == graphdesc.VersionColumn {
						reads = true
					}
				}
				if reads != tc.reads {
					t.Errorf("version_field = %q: graph %s kind %s reads %s: %t, want %t", tc.value, g.Name, kind.Kind, graphdesc.VersionColumn, reads, tc.reads)
				}
			}
		}
	}
}

// TestVersionFieldOffCompiles builds, with rustc's warnings denied, the
// crate of fixture-optimistic-db under rust.version_field = "off" with its
// repositories on SQLite, and runs: the repositories' fenced writes, which
// read the row type's version; a struct that writes no _version and
// ignores one it reads; the validators' parse, which refuses _version as
// an undeclared key when told to refuse them. The same crate checks with
// its postgres feature. A versioned table under @denyUnknownFields refuses
// a payload with _version, and HistoryRecord of a table that ignores it
// reads one. It needs cargo and runs outside -short.
func TestVersionFieldOffCompiles(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the compiled version_field check in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the compiled version_field check")
	}
	paths := testpaths.Local(t)
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(testpaths.TempDir(t), "target")
	}
	run := func(t *testing.T, dir string, args ...string) {
		t.Helper()
		cmd := exec.Command(cargo, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target, "RUSTFLAGS=-D warnings")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("cargo %s in %s: %v\n%s", strings.Join(args, " "), dir, err, out)
		}
	}
	lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("the HTTP runtime's lockfile: %v", err)
	}

	t.Run("fixture-optimistic-db", func(t *testing.T) {
		const fixture = "fixture-optimistic-db"
		schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture))
		if err != nil {
			t.Fatalf("load %s: %v", fixture, err)
		}
		output, dir := generateVersionField(t, schema, naming.RustOff, Options{SchemaName: fixture, SQLite: true})
		model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: fixture}, sqlmigrate.SQLite)
		if err != nil {
			t.Fatalf("the SQLite model of %s: %v", fixture, err)
		}
		ddl, err := sqlmigrate.CreateSQL(model)
		if err != nil {
			t.Fatal(err)
		}
		crate := strings.ReplaceAll(output.CrateName, "-", "_")
		pantry := strings.ReplaceAll(pantrySQLiteTest, "db::", crate+"::")
		for file, content := range map[string]string{
			"Cargo.lock":                 string(lock),
			"create.sql":                 ddl,
			"tests/pantry.rs":            pantry,
			"tests/version_field_off.rs": strings.ReplaceAll(versionFieldOffRustTest, "TYPES_CRATE", crate),
		} {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		run(t, dir, "test", "--quiet", "--features", "sqlite")
		run(t, dir, "check", "--quiet", "--features", "postgres")
	})

	t.Run("strict", func(t *testing.T) {
		output, dir := generateVersionField(t, versionFieldSchema(), naming.RustOff, Options{SchemaName: "recipes"})
		crate := strings.ReplaceAll(output.CrateName, "-", "_")
		for file, content := range map[string]string{
			"Cargo.lock":          string(lock),
			"tests/strict_off.rs": strings.ReplaceAll(versionFieldOffStrictRustTest, "TYPES_CRATE", crate),
		} {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, file)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		run(t, dir, "test", "--quiet")
	})
}

// versionFieldOffRustTest is the integration test of fixture-optimistic-db's
// crate under rust.version_field = "off".
const versionFieldOffRustTest = `//! fixture-optimistic-db's structs under rust.version_field = "off".

use superschematic_schema_runtime as rt;
use TYPES_CRATE::validators::parse_stock_bytes;
use TYPES_CRATE::*;

const STOCK: &str = r#"{"id":"22222222-2222-4222-8222-222222222222","shelf":{"label":"Top","createdAt":"2026-01-02T03:04:05Z","createdBy":"11111111-1111-4111-8111-111111111111","updatedAt":"2026-01-02T03:04:05Z","updatedBy":"11111111-1111-4111-8111-111111111111"},"ingredient":"flour","quantity":3}"#;

fn with_version(text: &str) -> String {
    let mut value: serde_json::Value = serde_json::from_str(text).unwrap();
    value
        .as_object_mut()
        .unwrap()
        .insert("_version".to_owned(), serde_json::json!(7));
    value.to_string()
}

#[test]
fn a_struct_writes_no_version() {
    let stock: Stock = serde_json::from_str(STOCK).expect("decode");
    let written = serde_json::to_value(&stock).expect("encode");
    assert!(written.get("_version").is_none(), "{written}");
    assert!(written.get("version").is_none(), "{written}");
    assert_eq!(serde_json::from_value::<Stock>(written).unwrap(), stock);
}

#[test]
fn a_struct_ignores_a_version_it_reads() {
    let plain: Stock = serde_json::from_str(STOCK).expect("decode");
    let read: Stock = serde_json::from_str(&with_version(STOCK)).expect("decode with _version");
    assert_eq!(read, plain);
    let written = serde_json::to_value(&read).expect("encode");
    assert!(written.get("_version").is_none(), "{written}");
}

#[test]
fn the_validators_take_version_as_an_undeclared_key() {
    let bytes = with_version(STOCK);
    let ignored = parse_stock_bytes(bytes.as_bytes(), rt::UnknownFields::Allow).expect("parse, allowing _version");
    assert_eq!(ignored, serde_json::from_str::<Stock>(STOCK).unwrap());
    match parse_stock_bytes(bytes.as_bytes(), rt::UnknownFields::Refuse) {
        Err(rt::ParseError::UnknownFields(keys)) => assert_eq!(keys, vec!["_version".to_owned()]),
        other => panic!("parse refusing undeclared keys: {other:?}"),
    }
}
`

// versionFieldOffStrictRustTest is the integration test of
// versionFieldSchema's crate under rust.version_field = "off".
const versionFieldOffStrictRustTest = `//! A strict versioned table and HistoryRecord under rust.version_field = "off".

use TYPES_CRATE::{Card, HistoryRecord, Recipe};

#[test]
fn a_strict_struct_refuses_version() {
    let card: Card = serde_json::from_str(r#"{"id":"c1","title":"Soup"}"#).expect("decode");
    assert_eq!(serde_json::to_string(&card).unwrap(), r#"{"id":"c1","title":"Soup"}"#);
    let err = serde_json::from_str::<Card>(r#"{"id":"c1","title":"Soup","_version":2}"#).unwrap_err();
    assert!(err.to_string().contains("_version"), "{err}");
}

#[test]
fn a_history_record_reads_a_value_with_version() {
    let record: HistoryRecord<Recipe> = serde_json::from_str(
        r#"{"version":3,"operation":"UPDATE","recordedAt":"2026-01-02T03:04:05.123456789Z","value":{"id":"r1","name":"Soup","vegetarian":true,"_version":3}}"#,
    )
    .expect("decode");
    assert_eq!(record.version, 3);
    assert_eq!(record.value.name, "Soup");
    assert_eq!(
        serde_json::to_string(&record).unwrap(),
        r#"{"version":3,"operation":"UPDATE","recordedAt":"2026-01-02T03:04:05.123456789Z","value":{"id":"r1","name":"Soup","vegetarian":true}}"#
    );
}
`
