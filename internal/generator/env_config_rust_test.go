package generator

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// TestEnvOnlySchemaRustLoaderCompilesAndChecks builds a General service
// with an @envVars class and both Go and Rust types through Run, as a build
// does, and includes the src/config.rs it writes beside config.go in a
// crate of its own by #[path], as a service that shares the schema with a
// Go one does. The crate builds with rustc's warnings denied, and clippy
// passes it under a clippy.toml that bans std::env::var. Its test loads the
// config: a `{:?}` of it prints `[secret]` for the Secret<T> field and
// never its value, and the loader refuses a number outside its scalar's
// range or its Validate<> min and max, and a float that is not finite. An
// optional enum with no default is empty when unset, and one of its values
// when set.
func TestEnvOnlySchemaRustLoaderCompilesAndChecks(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust env loader's build")
	}

	schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, "fixture-general"))
	if err != nil {
		t.Fatal(err)
	}
	schema.Scalars["Generic.Float64"] = &ir.ScalarDef{Name: "Generic.Float64"}
	if err := loader.HydrateScalars(schema, registry.CoreScalars()); err != nil {
		t.Fatal(err)
	}
	ten, whole := "10", "1"
	zero, one, five, hundred := 0.0, 1.0, 5.0, 100.0
	config := schema.Types["FixtureConfig"]
	config.Fields = append(config.Fields,
		&ir.FieldDef{Name: "POOL_MAX", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Default: &ten, ValueRules: ir.ValueRules{ValidateMin: &one, ValidateMax: &hundred}},
		&ir.FieldDef{Name: "REPLICA_POOL_MAX", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, ValueRules: ir.ValueRules{ValidateMin: &one}},
		&ir.FieldDef{Name: "RETRIES", TypeRef: ir.TypeRef{Name: "number"}, ValueRules: ir.ValueRules{ValidateMax: &five}},
		&ir.FieldDef{Name: "SAMPLE_RATE", TypeRef: ir.TypeRef{Name: "Generic.Float64"}, Default: &whole, ValueRules: ir.ValueRules{ValidateMin: &zero, ValidateMax: &one}},
		&ir.FieldDef{Name: "FALLBACK_ENVIRONMENT", TypeRef: ir.TypeRef{Name: "FixtureEnvironment"}},
	)
	cfg.Outputs = map[string]any{"types": map[string]any{
		LangGo:   map[string]any{"enabled": true},
		LangRust: map[string]any{"enabled": true},
	}}

	out, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Run(schema, cfg, Options{OutputRoot: out, Naming: naming.Default()}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	apiDir := APIDir(out, "fixture-general")
	for _, file := range []string{"config.go", "go.mod", "values-schema.json", filepath.Join("src", "config.rs")} {
		if _, err := os.Stat(filepath.Join(apiDir, file)); err != nil {
			t.Fatalf("the build wrote no %s: %v", file, err)
		}
	}

	crate := filepath.Join(out, "loader-check")
	files := map[string]string{
		"Cargo.toml": `[package]
name = "loader-check"
version = "0.0.0"
edition = "2021"

[dependencies]
dotenvy = "0.15"
`,
		"clippy.toml": `disallowed-methods = ["std::env::var"]
`,
		"src/lib.rs": `#[path = "` + filepath.ToSlash(filepath.Join(apiDir, "src", "config.rs")) + `"]
pub mod config;
`,
		"tests/loader.rs": envOnlyRustLoaderTest,
	}
	for name, content := range files {
		path := filepath.Join(crate, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	targetDir := os.Getenv("CARGO_TARGET_DIR")
	if targetDir == "" {
		targetDir = filepath.Join(out, "target")
	}
	run := func(env []string, args ...string) {
		t.Helper()
		cmd := exec.Command(cargo, args...)
		cmd.Dir = crate
		cmd.Env = append(append(os.Environ(), "CARGO_TARGET_DIR="+targetDir), env...)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("cargo %s: %v\n%s", strings.Join(args, " "), err, output)
		}
	}
	run([]string{"RUSTFLAGS=-D warnings"}, "test", "--quiet")
	// Only the lint the loader allows: clippy's others are the including
	// crate's to set.
	if err := exec.Command(cargo, "clippy", "--version").Run(); err != nil {
		t.Log("cargo clippy not available; skipping the disallowed_methods check")
		return
	}
	run(nil, "clippy", "--quiet", "--", "-A", "clippy::all", "-D", "clippy::disallowed_methods")
}

const envOnlyRustLoaderTest = `use loader_check::config::load_config;

// One test: the environment belongs to the whole process.
#[test]
fn the_loader_masks_secrets_and_checks_ranges() {
    std::env::set_var("DATABASE_URL", "https://db.example.com");
    std::env::set_var("JWT_SECRET", "a-secret-never-printed");

    let config = load_config().expect("load");
    assert_eq!(config.jwt_secret, "a-secret-never-printed");
    assert_eq!((config.environment.as_str(), config.fallback_environment.as_str()), ("development", ""));
    assert_eq!(
        (config.pool_max, config.replica_pool_max, config.retries, config.sample_rate),
        (10, 0, 0, 1.0)
    );
    for debug in [format!("{config:?}"), format!("{config:#?}")] {
        assert!(!debug.contains("a-secret-never-printed"), "{debug}");
        assert!(debug.contains("jwt_secret: [secret]"), "{debug}");
        assert!(debug.contains("database_url: \"https://db.example.com\""), "{debug}");
    }

    for (key, value, want) in [
        ("POOL_MAX", "0", "environment variable POOL_MAX must be at least 1"),
        ("POOL_MAX", "101", "environment variable POOL_MAX must be at most 100"),
        ("REPLICA_POOL_MAX", "0", "environment variable REPLICA_POOL_MAX must be at least 1"),
        ("RETRIES", "6", "environment variable RETRIES must be at most 5"),
        ("SAMPLE_RATE", "1.5", "environment variable SAMPLE_RATE must be at most 1"),
        ("SAMPLE_RATE", "-0.5", "environment variable SAMPLE_RATE must be at least 0"),
        ("SAMPLE_RATE", "NaN", "environment variable SAMPLE_RATE must be a finite number"),
        ("SAMPLE_RATE", "inf", "environment variable SAMPLE_RATE must be a finite number"),
        (
            "FALLBACK_ENVIRONMENT",
            "nowhere",
            "environment variable FALLBACK_ENVIRONMENT has invalid value \"nowhere\", expected one of [\"development\", \"production\"]",
        ),
    ] {
        std::env::set_var(key, value);
        let err = load_config().expect_err(key).to_string();
        assert_eq!(err, want, "{key}={value}");
        std::env::remove_var(key);
    }

    for (key, value) in [
        ("POOL_MAX", "100"),
        ("REPLICA_POOL_MAX", "1"),
        ("RETRIES", "5"),
        ("SAMPLE_RATE", "0.25"),
        ("FALLBACK_ENVIRONMENT", "production"),
    ] {
        std::env::set_var(key, value);
    }
    let config = load_config().expect("load values on the bounds");
    assert_eq!(config.fallback_environment, "production");
    assert_eq!(
        (config.pool_max, config.replica_pool_max, config.retries, config.sample_rate),
        (100, 1, 5, 0.25)
    );
}
`

// TestEnvFragmentMacrosImplementTheInvokersTraits builds fixture-env-fragments
// through Run with rust.env_fragment_macros on. Its @envVars class extends
// a class that extends another, and composes a third; the test adds a
// float to the worker's fields. A crate includes src/config.rs by #[path]
// in a private module and invokes each macro as
// module::impl_<base>!(Alias: Trait), with a type alias of the config and
// traits of its own, one of them in a module, and once with a struct of
// its own. The crate builds with rustc's warnings denied, and its test
// reads each base's settings through the traits.
func TestEnvFragmentMacrosImplementTheInvokersTraits(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the env fragment macros' build")
	}

	schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, "fixture-env-fragments"))
	if err != nil {
		t.Fatal(err)
	}
	schema.Scalars["Generic.Float64"] = &ir.ScalarDef{Name: "Generic.Float64"}
	if err := loader.HydrateScalars(schema, registry.CoreScalars()); err != nil {
		t.Fatal(err)
	}
	half := "0.5"
	config := schema.Types["FixtureFragmentsConfig"]
	config.Fields = append(config.Fields,
		&ir.FieldDef{Name: "WORKER_SAMPLE_RATE", TypeRef: ir.TypeRef{Name: "Generic.Float64"}, Default: &half, InheritedFrom: "FixtureWorkerEnv"},
	)
	names := naming.Default()
	names.Rust.EnvFragmentMacros = naming.RustOn

	out, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Run(schema, cfg, Options{OutputRoot: out, Naming: names}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	generated := filepath.Join(APIDir(out, "fixture-env-fragments"), "src", "config.rs")
	if _, err := os.Stat(generated); err != nil {
		t.Fatalf("the build wrote no src/config.rs: %v", err)
	}

	crate := filepath.Join(out, "fragments-check")
	files := map[string]string{
		"Cargo.toml": `[package]
name = "fragments-check"
version = "0.0.0"
edition = "2021"

[dependencies]
dotenvy = "0.15"
`,
		"src/lib.rs":         strings.ReplaceAll(envFragmentMacrosLib, "GENERATED_CONFIG", filepath.ToSlash(generated)),
		"tests/fragments.rs": envFragmentMacrosTest,
	}
	for name, content := range files {
		path := filepath.Join(crate, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	targetDir := os.Getenv("CARGO_TARGET_DIR")
	if targetDir == "" {
		targetDir = filepath.Join(out, "target")
	}
	cmd := exec.Command(cargo, "test", "--quiet")
	cmd.Dir = crate
	cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+targetDir, "RUSTFLAGS=-D warnings")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cargo test: %v\n%s", err, output)
	}
}

// envFragmentMacrosLib is a crate that reads a config's settings through
// traits of its own, as a crate that several services share declares them.
const envFragmentMacrosLib = `#[rustfmt::skip]
#[path = "GENERATED_CONFIG"]
mod generated_config;

pub use generated_config::{load_config, ConfigError};

pub type EnvConfig = generated_config::FixtureFragmentsConfig;

pub trait QueueEnvSource {
    fn queue_name(&self) -> &str;
}

pub trait WorkerEnvSource {
    fn worker_mode(&self) -> &str;
    fn worker_label(&self) -> &str;
    fn worker_concurrency(&self) -> i64;
    fn worker_enabled(&self) -> bool;
    fn worker_sample_rate(&self) -> f64;
}

pub mod layouts {
    pub trait LayoutEnvSource {
        fn shared_layouts(&self) -> bool;
    }
}

generated_config::impl_fixture_queue_env!(EnvConfig: QueueEnvSource);
generated_config::impl_fixture_worker_env!(EnvConfig: WorkerEnvSource);
generated_config::impl_fixture_layout_env!(EnvConfig: layouts::LayoutEnvSource);

/// A struct of the crate's own with the base's field.
pub struct FixedLayout {
    pub shared_layouts: bool,
}

generated_config::impl_fixture_layout_env!(FixedLayout: layouts::LayoutEnvSource);
`

const envFragmentMacrosTest = `use fragments_check::layouts::LayoutEnvSource;
use fragments_check::{load_config, FixedLayout, QueueEnvSource, WorkerEnvSource};

fn queue(source: &impl QueueEnvSource) -> String {
    source.queue_name().to_string()
}

fn worker(source: &impl WorkerEnvSource) -> (String, String, i64, bool, f64) {
    (
        source.worker_mode().to_string(),
        source.worker_label().to_string(),
        source.worker_concurrency(),
        source.worker_enabled(),
        source.worker_sample_rate(),
    )
}

fn layouts(source: &dyn LayoutEnvSource) -> bool {
    source.shared_layouts()
}

// One test: the environment belongs to the whole process.
#[test]
fn each_base_is_read_through_its_trait() {
    std::env::set_var("SERVICE_NAME", "fixture");
    std::env::set_var("QUEUE_NAME", "invoices");
    let config = load_config().expect("load");
    assert_eq!(queue(&config), "invoices");
    assert_eq!(worker(&config), ("steady".to_string(), String::new(), 4, true, 0.5));
    assert!(!layouts(&config));

    for (key, value) in [
        ("WORKER_MODE", "burst"),
        ("WORKER_LABEL", "blue"),
        ("WORKER_CONCURRENCY", "9"),
        ("WORKER_ENABLED", "false"),
        ("WORKER_SAMPLE_RATE", "0.25"),
        ("SHARED_LAYOUTS", "true"),
    ] {
        std::env::set_var(key, value);
    }
    let config = load_config().expect("load the set values");
    assert_eq!(worker(&config), ("burst".to_string(), "blue".to_string(), 9, false, 0.25));
    assert!(layouts(&config));

    assert!(layouts(&FixedLayout { shared_layouts: true }));
}
`
