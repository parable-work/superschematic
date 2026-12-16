package resolvers_test

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/extensions/resolvers"
	"github.com/parable-work/superschematic/registry"
)

func TestCargoSchemaReadsFollowCompiledCrates(t *testing.T) {
	files := map[string]string{
		"schemas/superschematic.toml": "",
		"Cargo.toml": `[workspace]
members = ["app","other","helper","nested"]`,
		"app/Cargo.toml": `[package]
name = "app"
[dependencies]
helper = {path = "../helper"}`,
		"app/src/main.rs": `#[path="../../schemas/dist/api/shop/src/config.rs"] mod config;
const ROW: &str = include_str!(
    "../../schemas/dist/sql/store/project.json"
);`,
		"app/src/test.rs": `const ROW: &str = include_str!("../../schemas/dist/sql/store/project.json");`,
		"helper/Cargo.toml": `[package]
name = "helper"
[dependencies]
nested = {path = "../nested"}`,
		"nested/Cargo.toml": `[package]
name = "nested"`,
		"nested/src/lib.rs": `
include! { r#"../../schemas/dist/api/code.rs"# }
const DATA: &[u8] = include_bytes![ "../../schemas/dist/types/rust/items/index.bin", ];
const TRACKED: &str = include_str!("../../schemas/dist/tracked.txt");`,
		"schemas/dist/tracked.txt": "data",
		"other/Cargo.toml": `[package]
name = "other"
[dependencies]
items = {path = "../schemas/dist/types/rust/items"}`,
		"other/src/lib.rs": `include!("../../schemas/dist/not-compiled.rs");`,
	}
	// Cargo needs the sibling manifest, but the file the compiled
	// dependency reads inside that package needs only its bytes.
	result := mustResolve(t, files, resolvers.RustCrate, `{"dir":"app"}`)
	wantGenerated(t, result,
		registry.TaskGeneratedPath{Path: "schemas/dist/api/code.rs", From: "nested/src/lib.rs"},
		registry.TaskGeneratedPath{Path: "schemas/dist/api/shop/src/config.rs", From: "app/src/main.rs"},
		registry.TaskGeneratedPath{Path: "schemas/dist/sql/store/project.json", From: "app/src/main.rs", Access: registry.TaskLiteralFile},
		registry.TaskGeneratedPath{Path: "schemas/dist/types/rust/items", From: "other/Cargo.toml", Access: registry.TaskCargoManifest},
		registry.TaskGeneratedPath{Path: "schemas/dist/types/rust/items/index.bin", From: "nested/src/lib.rs", Access: registry.TaskLiteralFile},
	)
	wantPaths(t, result, "Cargo.toml", "app/Cargo.toml", "app/src/main.rs", "app/src/test.rs", "helper/Cargo.toml", "nested/Cargo.toml", "nested/src/lib.rs", "other/Cargo.toml", "schemas/dist/tracked.txt")
}

func TestCargoSchemaReadsRejectLookalikes(t *testing.T) {
	files := map[string]string{
		"superschematic.toml": "",
		"crate/Cargo.toml": `[package]
name = "example"`,
		"crate/src/lib.rs": `
// include!("../../dist/line-comment.rs")
/* /* nested */ #[path = "../../dist/block-comment.rs"] */
let a = r###"include_str!("../../dist/raw.json")"###;
let b = br##"#[path = "../../dist/byte-raw.rs"]"##;
let c = "include!(\"../../dist/quoted.rs\")";
let quote = '"';
fn borrowed<'a>(s: &'a str) -> &'a str {s}
include!("/dist/absolute.rs");
include!("../../../dist/escaped.rs");
include!("../../dist/../../escaped.rs");
include!("../../other/dist/not-schema.rs");
include!("../../dist-other/ignored.rs");
include!("../../dist/*.rs");
include!("../../dist/escaped\\file.rs");
include!(concat!(env!("OUT_DIR"), "/dist/generated.rs"));
my_include_str!("../../dist/not-a-macro.json");
#[path /* comment */ = "../../dist/real.rs"] mod real;`,
	}
	wantGenerated(t, mustResolve(t, files, resolvers.RustCrate, `{"dir":"crate"}`),
		registry.TaskGeneratedPath{Path: "dist/real.rs", From: "crate/src/lib.rs"})
	delete(files, "superschematic.toml")
	wantGenerated(t, mustResolve(t, files, resolvers.RustCrate, `{"dir":"crate"}`))
}

func TestCargoSchemaReadsHandleMalformedSource(t *testing.T) {
	for _, src := range []string{`r#"include!("../../dist/bad.rs")`, `include!("../../dist/unterminated`, strings.Repeat("/*", 20000) + `include!("../../dist/comment.rs")`} {
		wantGenerated(t, mustResolve(t, map[string]string{
			"superschematic.toml": "",
			"example/Cargo.toml": `[package]
name = "example"`,
			"example/src/lib.rs": src,
		}, resolvers.RustCrate, `{"dir":"example"}`))
	}
}

// A file's suffix does not decide how Rust uses it. Include macros can
// read the same file both as bytes and as code.
func TestCargoSchemaMixedReadsNeedFullOutput(t *testing.T) {
	files := map[string]string{
		"schemas/superschematic.toml": "",
		"app/Cargo.toml": `[package]
name = "app"`,
		"app/src/a.rs": `
const A: &str = include_str!("../../schemas/dist/a.rs");
include!("../../schemas/dist/b.rs");
const C: &[u8] = include_bytes!("../../schemas/dist/c.rs");`,
		"app/src/z.rs": `
#[path="../../schemas/dist/a.rs"] mod a;
const B: &[u8] = include_bytes!("../../schemas/dist/b.rs");
const C: &str = include_str!("../../schemas/dist/c.rs");`,
	}
	wantGenerated(t, mustResolve(t, files, resolvers.RustCrate, `{"dir":"app"}`),
		registry.TaskGeneratedPath{Path: "schemas/dist/a.rs", From: "app/src/z.rs"},
		registry.TaskGeneratedPath{Path: "schemas/dist/b.rs", From: "app/src/a.rs"},
		registry.TaskGeneratedPath{Path: "schemas/dist/c.rs", From: "app/src/a.rs", Access: registry.TaskLiteralFile})
}

// Conflicting assumptions about a generated path cannot narrow its output.
func TestCargoConflictingNarrowReadsNeedFullOutput(t *testing.T) {
	files := map[string]string{
		"superschematic.toml": "",
		"Cargo.toml": `[workspace]
members = ["app","peer"]`,
		"app/Cargo.toml": `[package]
name = "app"`,
		"app/src/lib.rs": `const A: &[u8] = include_bytes!("../../dist/unknown");`,
		"peer/Cargo.toml": `[package]
name = "peer"
[dependencies]
unknown = {path = "../dist/unknown"}`,
	}
	wantGenerated(t, mustResolve(t, files, resolvers.RustCrate, `{"dir":"app"}`),
		registry.TaskGeneratedPath{Path: "dist/unknown", From: "app/src/lib.rs"})
}
