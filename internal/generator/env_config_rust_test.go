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
