package generator

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// TestRustAPIWithEnvVarsCompilesItsConfigModule builds a Rust API whose
// schema declares an @envVars class (fixture-env's, added to
// fixture-nested-arrays-api) through Run, as a build does, and runs cargo
// test on the crate: lib.rs declares the src/config.rs envgen writes beside
// it, the crate depends on dotenvy, and load_config reports the first
// required variable it lacks. The build also writes the crate's
// openapi.json. The class has secrets, which the Debug of the config and
// of the API's EnvConfig mask.
func TestRustAPIWithEnvVarsCompilesItsConfigModule(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargoPath, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust API build")
	}
	paths := testpaths.Local(t)

	schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, "fixture-nested-arrays-api"))
	if err != nil {
		t.Fatal(err)
	}
	envSchema, err := loader.LoadService(filepath.Join(tsFixtures, "fixture-env"))
	if err != nil {
		t.Fatal(err)
	}
	for name, def := range envSchema.Types {
		if def.EnvVars {
			schema.Types[name] = def
		}
	}
	for name, def := range envSchema.Enums {
		schema.Enums[name] = def
	}
	for name, def := range envSchema.Scalars {
		if _, ok := schema.Scalars[name]; !ok {
			schema.Scalars[name] = def
		}
	}
	cfg.Outputs = map[string]any{
		"types": map[string]any{"rust": map[string]any{"enabled": true}},
		"api":   map[string]any{"enabled": true, "language": "RUST"},
	}

	outputRoot := testpaths.TempDir(t)
	if _, err := Run(schema, cfg, Options{
		OutputRoot: outputRoot,
		Naming:     naming.Default(),
		Paths:      paths,
		LoadDependency: func(name string) (*ir.Schema, error) {
			return loader.LoadService(filepath.Join(tsFixtures, name))
		},
	}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	apiDir := APIDir(outputRoot, cfg.Name)
	for _, file := range []string{"openapi.json", filepath.Join("src", "config.rs")} {
		if _, err := os.Stat(filepath.Join(apiDir, file)); err != nil {
			t.Fatalf("the build wrote no %s: %v", file, err)
		}
	}
	lib, err := os.ReadFile(filepath.Join(apiDir, "src", "lib.rs"))
	if err != nil || !strings.Contains(string(lib), "pub mod config;") {
		t.Fatalf("lib.rs = %q, %v; want it to declare config", lib, err)
	}

	crate := strings.ReplaceAll(naming.Default().RustAPICrate(cfg.Name), "-", "_")
	test := `#[test]
fn load_config_names_the_first_required_variable_it_lacks() {
    let err = ` + crate + `::config::load_config().unwrap_err();
    assert!(err.to_string().contains("SERVICE_NAME"), "{err}");
}
`
	if err := os.MkdirAll(filepath.Join(apiDir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "tests", "config.rs"), []byte(test), 0o644); err != nil {
		t.Fatal(err)
	}
	// LiveConfig (D129), in a test binary of its own, since it sets the
	// environment: apply changes a Runtime<T> field, ignores a key that is
	// not one, keeps the config in effect when it refuses a value, and
	// reports no change when nothing changed.
	live := `#[test]
fn live_config_applies_runtime_fields() {
    use ` + crate + `::config::{load_config, LiveConfig, LIVE_FIELDS};
    use std::collections::HashMap;
    std::env::set_var("SERVICE_NAME", "fixture");
    std::env::set_var("SIGNING_KEY", "fake-key");
    std::env::set_var("UPSTREAM_URL", "http://upstream.internal:9000");
    assert_eq!(LIVE_FIELDS, &["LOG_LEVEL", "BATCH_SIZE"]);
    let live = LiveConfig::new(load_config().unwrap());
    assert_eq!(live.current().log_level, "info");
    let mut receiver = live.subscribe();
    let values = |pairs: &[(&str, &str)]| -> HashMap<String, String> {
        pairs.iter().map(|(k, v)| (k.to_string(), v.to_string())).collect()
    };
    assert!(live.apply(&values(&[("LOG_LEVEL", "debug"), ("SERVICE_NAME", "other")])).unwrap());
    assert_eq!(live.current().log_level, "debug");
    assert_eq!(live.current().service_name, "fixture");
    assert!(receiver.has_changed().unwrap());
    receiver.mark_unchanged();
    assert!(live.apply(&values(&[("BATCH_SIZE", "many")])).is_err());
    assert_eq!(live.current().batch_size, 50);
    assert!(!live.apply(&values(&[("LOG_LEVEL", "debug")])).unwrap());
    assert!(!receiver.has_changed().unwrap());
}
`
	if err := os.WriteFile(filepath.Join(apiDir, "tests", "live.rs"), []byte(live), 0o644); err != nil {
		t.Fatal(err)
	}
	// The class has Secret<T> fields, so neither it nor the EnvConfig that
	// holds its settings derives Debug: a `{:?}` of either prints
	// `[secret]` for a secret and the value of every other field. This too
	// sets the environment, in a test binary of its own.
	debug := `#[test]
fn debug_of_the_config_masks_its_secrets() {
    use ` + crate + `::config::{load_config, load_env_config};
    std::env::set_var("SERVICE_NAME", "fixture");
    std::env::set_var("SIGNING_KEY", "fake-key");
    std::env::set_var("PROVIDER_API_KEY", "fake-provider-key");
    std::env::set_var("UPSTREAM_URL", "http://upstream.internal:9000");
    let settings = format!("{:?}", load_config().unwrap());
    let config = format!("{:?}", load_env_config().unwrap());
    assert!(settings.starts_with("FixtureEnvConfig {"), "{settings}");
    assert!(config.starts_with("EnvConfig {"), "{config}");
    for debug in [settings, config] {
        assert!(!debug.contains("fake-key") && !debug.contains("fake-provider-key"), "{debug}");
        assert!(debug.contains("signing_key: [secret]"), "{debug}");
        assert!(debug.contains("provider_api_key: [secret]"), "{debug}");
        assert!(debug.contains("service_name: \"fixture\""), "{debug}");
    }
}
`
	if err := os.WriteFile(filepath.Join(apiDir, "tests", "debug.rs"), []byte(debug), 0o644); err != nil {
		t.Fatal(err)
	}
	targetDir := os.Getenv("CARGO_TARGET_DIR")
	if targetDir == "" {
		targetDir = filepath.Join(t.TempDir(), "target")
	}
	cmd := exec.Command(cargoPath, "test", "--quiet", "--test", "config", "--test", "live", "--test", "debug")
	cmd.Dir = apiDir
	cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+targetDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cargo test: %v\n%s", err, out)
	}
}
