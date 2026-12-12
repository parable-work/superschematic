package envgen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/goldentest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// fragmentMacros is the naming with rust.env_fragment_macros on.
func fragmentMacros() naming.Naming {
	names := naming.Default()
	names.Rust.EnvFragmentMacros = naming.RustOn
	return names
}

// rustConfigOf writes the Rust loader of schema under opts and returns its
// src/config.rs.
func rustConfigOf(t *testing.T, schema *ir.Schema, opts envgen.Options) string {
	t.Helper()
	output, err := envgen.GenerateWithOptions(schema, opts)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := envgen.WriteRustConfig(output, dir); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "src", "config.rs"))
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

// TestRustEnvFragmentMacros: with rust.env_fragment_macros on, the Rust
// loader of fixture-env-fragments, whose @envVars class extends a class
// that extends another and composes a third, writes one accessor macro per
// class, in the order the config holds their fields. Each macro covers the
// fields its class declares: the queue's field is the queue's macro's, not
// the worker's, though the config reaches it through the worker. A method
// borrows a String and copies any other value. The standalone loader keeps
// each macro to the crate that includes the file. With the key off, the
// default, the loader writes no macro. The output is pinned in a golden
// file. Regenerate with:
//
//	go test ./internal/generator/envgen -run TestRustEnvFragmentMacros -update
func TestRustEnvFragmentMacros(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-env-fragments"))
	if err != nil {
		t.Fatalf("load fixture-env-fragments: %v", err)
	}
	const name = "fixture-env-fragments"

	off := rustConfigOf(t, schema, envgen.Options{SchemaName: name})
	for _, absent := range []string{"macro_rules!", "impl_fixture", "$trait"} {
		if strings.Contains(off, absent) {
			t.Errorf("config.rs holds %s with rust.env_fragment_macros off", absent)
		}
	}

	got := rustConfigOf(t, schema, envgen.Options{SchemaName: name, Naming: fragmentMacros()})
	golden := filepath.Join("testdata", "golden", "rust-env-config-fragments", "config.rs")
	if goldentest.Updating() {
		if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	} else if want, err := os.ReadFile(golden); err != nil {
		t.Fatalf("%v (run with -update to write it)", err)
	} else if got != string(want) {
		t.Errorf("config.rs differs from golden (run with -update to accept):\n%s", got)
	}

	for _, want := range []string{
		`#[allow(unused_macros)]
macro_rules! impl_fixture_queue_env {
    ($ty:ty : $trait:path) => {
        impl $trait for $ty {
            fn queue_name(&self) -> &str {
                &self.queue_name
            }
        }
    };
}
`,
		`#[allow(unused_macros)]
macro_rules! impl_fixture_worker_env {
    ($ty:ty : $trait:path) => {
        impl $trait for $ty {
            fn worker_mode(&self) -> &str {
                &self.worker_mode
            }
            fn worker_label(&self) -> &str {
                &self.worker_label
            }
            fn worker_concurrency(&self) -> i64 {
                self.worker_concurrency
            }
            fn worker_enabled(&self) -> bool {
                self.worker_enabled
            }
        }
    };
}
`,
		`#[allow(unused_macros)]
macro_rules! impl_fixture_layout_env {
    ($ty:ty : $trait:path) => {
        impl $trait for $ty {
            fn shared_layouts(&self) -> bool {
                self.shared_layouts
            }
        }
    };
}
`,
		"#[allow(unused_imports)]\npub(crate) use impl_fixture_queue_env;\n",
		"#[allow(unused_imports)]\npub(crate) use impl_fixture_worker_env;\n",
		"#[allow(unused_imports)]\npub(crate) use impl_fixture_layout_env;\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("config.rs lacks:\n%s", want)
		}
	}
	if queue, worker, layout := strings.Index(got, "macro_rules! impl_fixture_queue_env"), strings.Index(got, "macro_rules! impl_fixture_worker_env"), strings.Index(got, "macro_rules! impl_fixture_layout_env"); queue >= worker || worker >= layout {
		t.Errorf("the macros are at %d, %d and %d, want the order the config holds their fields", queue, worker, layout)
	}
	if n := strings.Count(got, "macro_rules!"); n != 3 {
		t.Errorf("config.rs holds %d macros, want 3: the config's own fields get none", n)
	}
	for _, own := range []string{"fn service_name(", "fn port(", "#[macro_export]"} {
		if strings.Contains(got, own) {
			t.Errorf("the standalone loader's macros hold %s", own)
		}
	}
	if t.Failed() {
		t.Logf("config.rs:\n%s", got)
	}
}

// TestRustEnvFragmentMacrosOfAnAPICrate: in the config module of a
// generated API crate the macro is exported, and the module names it again
// in public, so a crate that depends on the API crate invokes it as
// <crate>::config::impl_<base>!. A float setting's method returns an f64.
func TestRustEnvFragmentMacrosOfAnAPICrate(t *testing.T) {
	schema := rustEnvSchema()
	half := "0.5"
	schema.Scalars = map[string]*ir.ScalarDef{
		"Test.Ratio": {Name: "Test.Ratio", LanguagePrimitive: ir.LanguageNumber, Primitive: "Float"},
	}
	config := schema.Types["ShopConfig"]
	config.Fields = append(config.Fields,
		&ir.FieldDef{Name: "CART_TTL_SECONDS", TypeRef: ir.TypeRef{Name: "number"}, InheritedFrom: "CartEnv"},
		&ir.FieldDef{Name: "CART_DISCOUNT", TypeRef: ir.TypeRef{Name: "Test.Ratio"}, Default: &half, InheritedFrom: "CartEnv"},
	)
	opts := rustEnvOptions()

	if off := rustConfigOf(t, schema, opts); strings.Contains(off, "macro_rules!") {
		t.Error("config.rs holds a macro with rust.env_fragment_macros off")
	}

	opts.Naming = fragmentMacros()
	got := rustConfigOf(t, schema, opts)
	want := `#[macro_export]
macro_rules! impl_cart_env {
    ($ty:ty : $trait:path) => {
        impl $trait for $ty {
            fn cart_ttl_seconds(&self) -> i64 {
                self.cart_ttl_seconds
            }
            fn cart_discount(&self) -> f64 {
                self.cart_discount
            }
        }
    };
}

// The crate exports the macro, so a crate that depends on this one invokes
// it by this module's path.
pub use impl_cart_env;
`
	if !strings.Contains(got, want) {
		t.Errorf("config.rs lacks:\n%s\ngot:\n%s", want, got)
	}
	for _, absent := range []string{"pub(crate) use impl_cart_env", "#[allow(unused_macros)]"} {
		if strings.Contains(got, absent) {
			t.Errorf("the API crate's config.rs holds %s", absent)
		}
	}
}

// TestRustEnvFragmentMacrosRefuseOneNameForTwoBases: two bases whose names
// are one in snake case would declare one macro twice, so the build names
// both and the macro.
func TestRustEnvFragmentMacrosRefuseOneNameForTwoBases(t *testing.T) {
	schema := rustEnvSchema()
	config := schema.Types["ShopConfig"]
	config.Fields = append(config.Fields,
		&ir.FieldDef{Name: "CART_TTL_SECONDS", TypeRef: ir.TypeRef{Name: "number"}, InheritedFrom: "CartEnv"},
		&ir.FieldDef{Name: "CART_LIMIT", TypeRef: ir.TypeRef{Name: "number"}, InheritedFrom: "Cart_Env"},
	)
	output, err := envgen.GenerateWithOptions(schema, envgen.Options{SchemaName: "shop-api", Naming: fragmentMacros()})
	if err != nil {
		t.Fatal(err)
	}
	err = envgen.WriteRustConfig(output, t.TempDir())
	if want := "rust.env_fragment_macros: CartEnv and Cart_Env both give the macro impl_cart_env; rename one"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want it to hold %q", err, want)
	}

	output.Naming = naming.Default()
	if err := envgen.WriteRustConfig(output, t.TempDir()); err != nil {
		t.Errorf("with the key off the two bases are refused: %v", err)
	}
}
