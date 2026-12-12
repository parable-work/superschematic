package envgen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/goldentest"
	ir "github.com/parable-work/superschematic/ir"
)

// rustSecretsRangesSchema is rustEnvSchema with the settings the Rust
// loader treats on its own: two secrets, and numbers with a range, from a
// scalar, from Validate<> and from both.
func rustSecretsRangesSchema() *ir.Schema {
	schema := rustEnvSchema()
	portMin, portMax := int64(1), int64(65535)
	ratioMin, ratioMax := int64(0), int64(1)
	schema.Scalars = map[string]*ir.ScalarDef{
		"Test.Port":  {Name: "Test.Port", LanguagePrimitive: ir.LanguageNumber, Primitive: "Int", Minimum: &portMin, Maximum: &portMax},
		"Test.Count": {Name: "Test.Count", LanguagePrimitive: ir.LanguageNumber, Primitive: "Int"},
		"Test.Ratio": {Name: "Test.Ratio", LanguagePrimitive: ir.LanguageNumber, Primitive: "Float", Minimum: &ratioMin, Maximum: &ratioMax},
	}
	port, pool, rate := "8080", "10", "1"
	one, hundred, five, half, upper := 1.0, 100.0, 5.5, 0.5, 9000.0
	config := schema.Types["ShopConfig"]
	config.Fields = append(config.Fields,
		&ir.FieldDef{Name: "SIGNING_KEY", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Secret: true},
		&ir.FieldDef{Name: "PROVIDER_API_KEY", TypeRef: ir.TypeRef{Name: "string"}, Secret: true},
		// The scalar's range alone.
		&ir.FieldDef{Name: "PORT", TypeRef: ir.TypeRef{Name: "Test.Port"}, Default: &port},
		// Validate<> alone, on a scalar with no range, with a default.
		&ir.FieldDef{Name: "POOL_MAX", TypeRef: ir.TypeRef{Name: "Test.Count"}, Default: &pool, ValueRules: ir.ValueRules{ValidateMin: &one, ValidateMax: &hundred}},
		// Optional with no default: 0 when unset, checked when set.
		&ir.FieldDef{Name: "REPLICA_POOL_MAX", TypeRef: ir.TypeRef{Name: "Test.Count"}, ValueRules: ir.ValueRules{ValidateMin: &one}},
		// Required, a plain number, bounded above by a fraction.
		&ir.FieldDef{Name: "RETRIES", TypeRef: ir.TypeRef{Name: "number"}, Required: true, ValueRules: ir.ValueRules{ValidateMax: &five}},
		// Validate<> narrows the scalar's range from one side.
		&ir.FieldDef{Name: "ADMIN_PORT", TypeRef: ir.TypeRef{Name: "Test.Port"}, Required: true, ValueRules: ir.ValueRules{ValidateMax: &upper}},
		// A float, whose default is a whole number.
		&ir.FieldDef{Name: "SAMPLE_RATE", TypeRef: ir.TypeRef{Name: "Test.Ratio"}, Default: &rate},
		&ir.FieldDef{Name: "BACKOFF", TypeRef: ir.TypeRef{Name: "Test.Ratio"}, ValueRules: ir.ValueRules{ValidateMin: &half}},
	)
	return schema
}

func rustSecretsRangesConfig(t *testing.T, opts envgen.Options) string {
	t.Helper()
	output, err := envgen.GenerateWithOptions(rustSecretsRangesSchema(), opts)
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

// TestRustConfigKeepsSecretsOutOfDebug: a config with a Secret<T> field
// derives no Debug. Its Debug is written by hand and prints `[secret]` for
// each such field, in the @envVars struct and in the EnvConfig that holds
// the same settings; the stack's fields print as their own Debug prints
// them. The output is pinned in a golden file. Regenerate with:
//
//	go test ./internal/generator/envgen -run TestRustConfigKeepsSecretsOutOfDebug -update
func TestRustConfigKeepsSecretsOutOfDebug(t *testing.T) {
	got := rustSecretsRangesConfig(t, rustEnvOptions())
	golden := filepath.Join("testdata", "golden", "rust-env-config-secrets", "config.rs")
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

	for _, name := range []string{"ShopConfig", "EnvConfig"} {
		if strings.Contains(got, "#[derive(Debug, Clone)]\npub struct "+name+" {") {
			t.Errorf("%s holds a secret and derives Debug", name)
		}
		impl := "impl fmt::Debug for " + name + " {"
		start := strings.Index(got, impl)
		if start < 0 {
			t.Errorf("config.rs has no %s", impl)
			continue
		}
		body := got[start:]
		body = body[:strings.Index(body, ".finish()")]
		for _, want := range []string{
			`.field("signing_key", &format_args!("[secret]"))`,
			`.field("provider_api_key", &format_args!("[secret]"))`,
			`.field("storefront_region", &self.storefront_region)`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("Debug of %s lacks %s:\n%s", name, want, body)
			}
		}
		for _, secret := range []string{"&self.signing_key", "&self.provider_api_key"} {
			if strings.Contains(body, secret) {
				t.Errorf("Debug of %s prints %s", name, secret)
			}
		}
	}
	if !strings.Contains(got, `.field("shop_db_database", &self.shop_db_database)`) {
		t.Error("Debug of EnvConfig lacks a field a stack sets")
	}

	// Without a secret both structs keep the derived Debug.
	plain, err := os.ReadFile(filepath.Join("testdata", "golden", "rust-env-config", "config.rs"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ShopConfig", "EnvConfig"} {
		if !strings.Contains(string(plain), "#[derive(Debug, Clone)]\npub struct "+name+" {") || strings.Contains(string(plain), "impl fmt::Debug for "+name) {
			t.Errorf("%s holds no secret and does not derive Debug", name)
		}
	}
}

// TestRustConfigChecksNumberRanges: the Rust loader refuses a number
// outside its range, the scalar's own narrowed by the field's Validate<>
// min and max. An integer's bounds are whole numbers, a float's are float
// literals, an optional field with no default is checked only when set,
// and a loader with no bounded field declares no range helper.
func TestRustConfigChecksNumberRanges(t *testing.T) {
	got := rustSecretsRangesConfig(t, envgen.Options{SchemaName: "shop-api"})
	for _, want := range []string{
		"        port: i64_in_range(\n            \"PORT\",\n            i64_or_default(lookup, \"PORT\", 8080)?,\n            Some(1),\n            Some(65535),\n        )?,\n",
		"        pool_max: i64_in_range(\n            \"POOL_MAX\",\n            i64_or_default(lookup, \"POOL_MAX\", 10)?,\n            Some(1),\n            Some(100),\n        )?,\n",
		"        replica_pool_max: optional_i64_in_range(\n            lookup,\n            \"REPLICA_POOL_MAX\",\n            Some(1),\n            None,\n        )?,\n",
		"        retries: i64_in_range(\n            \"RETRIES\",\n            require_i64(lookup, \"RETRIES\")?,\n            None,\n            Some(5),\n        )?,\n",
		"        admin_port: i64_in_range(\n            \"ADMIN_PORT\",\n            require_i64(lookup, \"ADMIN_PORT\")?,\n            Some(1),\n            Some(9000),\n        )?,\n",
		"        sample_rate: f64_in_range(\n            \"SAMPLE_RATE\",\n            f64_or_default(lookup, \"SAMPLE_RATE\", 1.0)?,\n            Some(0.0),\n            Some(1.0),\n        )?,\n",
		"        backoff: optional_f64_in_range(\n            lookup,\n            \"BACKOFF\",\n            Some(0.5),\n            Some(1.0),\n        )?,\n",
		// A number with no range reads as before.
		"        max_cart_items: i64_or_default(lookup, \"MAX_CART_ITEMS\", 0)?,\n",
		"\nfn i64_in_range(\n",
		"\nfn optional_i64_in_range(\n",
		"\nfn f64_in_range(\n",
		"\nfn optional_f64_in_range(\n",
		"        Ok(parsed) if parsed.is_finite() => Ok(parsed),\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("config.rs lacks:\n%s", want)
		}
	}
	if t.Failed() {
		t.Logf("config.rs:\n%s", got)
	}

	plain, err := os.ReadFile(filepath.Join("testdata", "golden", "rust-env-config", "config.rs"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), "_in_range") {
		t.Error("a loader with no bounded field declares a range helper")
	}
}

// TestRustConfigAllowsItsEnvironmentReads: each function of config.rs that
// reads the environment allows clippy's disallowed_methods, which a
// project may set to ban reading it anywhere else.
func TestRustConfigAllowsItsEnvironmentReads(t *testing.T) {
	live := rustSecretsRangesSchema()
	live.Types["ShopConfig"].Fields[0].Runtime = true
	output, err := envgen.GenerateWithOptions(live, rustEnvOptions())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := envgen.WriteRustConfig(output, dir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "src", "config.rs"))
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	for _, fn := range []string{
		"pub fn load_config() -> Result<ShopConfig, ConfigError> {",
		"    pub fn apply(",
		"fn load_identity(field: &str) -> Result<identity::Config, Vec<String>> {",
	} {
		indent := fn[:len(fn)-len(strings.TrimLeft(fn, " "))]
		if !strings.Contains(got, indent+"#[allow(clippy::disallowed_methods)]\n"+fn) {
			t.Errorf("config.rs does not allow disallowed_methods on %s", strings.TrimSpace(fn))
		}
	}
	if reads, allows := strings.Count(got, "env::var("), strings.Count(got, "#[allow(clippy::disallowed_methods)]"); reads != 3 || allows != 3 {
		t.Errorf("config.rs reads the environment in %d places and allows %d: every read needs its allow", reads, allows)
	}
}
