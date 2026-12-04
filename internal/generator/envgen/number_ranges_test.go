package envgen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// numberRangesSchema is fixture-general with number settings that declare
// Validate<> bounds: plain numbers, required, with a default and optional
// with no default, an integer scalar and, with float, a float scalar. The
// types package has no Parse function for a float scalar, so only a loader
// under go.env_number_scalars = "strconv" reads one.
func numberRangesSchema(t *testing.T, float bool) *ir.Schema {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-general"))
	if err != nil {
		t.Fatalf("load fixture-general: %v", err)
	}
	schema.Scalars["Generic.Float64"] = &ir.ScalarDef{Name: "Generic.Float64"}
	if err := loader.HydrateScalars(schema, registry.CoreScalars()); err != nil {
		t.Fatal(err)
	}
	one, hundred, ten, half, two, upper := 1.0, 100.0, 10.0, 0.5, 2.0, 9000.0
	five := "5"
	config := schema.Types["FixtureConfig"]
	config.Fields = append(config.Fields,
		&ir.FieldDef{Name: "POOL_MAX", TypeRef: ir.TypeRef{Name: "number"}, Required: true, ValueRules: ir.ValueRules{ValidateMin: &one, ValidateMax: &hundred}},
		&ir.FieldDef{Name: "POOL_MIN", TypeRef: ir.TypeRef{Name: "number"}, Default: &five, ValueRules: ir.ValueRules{ValidateMin: &one}},
		&ir.FieldDef{Name: "REPLICAS", TypeRef: ir.TypeRef{Name: "number"}, ValueRules: ir.ValueRules{ValidateMin: &one, ValidateMax: &ten}},
		&ir.FieldDef{Name: "WORKERS", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true, ValueRules: ir.ValueRules{ValidateMax: &upper}},
	)
	if float {
		config.Fields = append(config.Fields,
			&ir.FieldDef{Name: "BACKOFF", TypeRef: ir.TypeRef{Name: "Generic.Float64"}, ValueRules: ir.ValueRules{ValidateMin: &half, ValidateMax: &two}})
	}
	return schema
}

// TestEnvLoaderWithoutBoundsDeclaresNoCheckRange: a loader
// whose fields declare no Validate<> bound declares no checkRange.
func TestEnvLoaderWithoutBoundsDeclaresNoCheckRange(t *testing.T) {
	for _, golden := range []string{"fixture-general", "go-env-config-client-versions"} {
		data, err := os.ReadFile(filepath.Join("testdata", "golden", golden, "config.go"))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "checkRange") {
			t.Errorf("%s/config.go declares checkRange with no bounded field", golden)
		}
	}
}

// numberRangesLoaderTest is the test the generated loader runs: each
// bounded setting below its minimum, above its maximum, at both bounds and
// past the ends of the Go integer it parses into. A refused value fails
// the load with an error that names the variable and the bound.
// replicas is the condition that REPLICAS is unset, and float marks a
// schema with BACKOFF.
func numberRangesLoaderTest(output *envgen.ConfigOutput, replicas string, float bool) string {
	backoff := map[bool]string{false: "false", true: "true"}[float]
	return `package ` + output.PackageName + `

import (
	"strings"
	"testing"
)

const float = ` + backoff + `

var keys = []string{"POOL_MAX", "POOL_MIN", "REPLICAS", "WORKERS", "BACKOFF"}

func load(t *testing.T, env map[string]string) (*` + output.TypeName + `, error) {
	t.Helper()
	t.Setenv("DATABASE_URL", "https://db.example.com")
	t.Setenv("JWT_SECRET", "secret")
	base := map[string]string{"POOL_MAX": "10", "WORKERS": "4"}
	for _, key := range keys {
		value, ok := env[key]
		if !ok {
			value = base[key]
		}
		t.Setenv(key, value)
	}
	return LoadConfig()
}

func TestNumberRanges(t *testing.T) {
	unset, err := load(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	if unset.PoolMax != 10 || unset.PoolMin != 5 || ` + replicas + ` {
		t.Fatalf("unset = %+v", unset)
	}
	bounds, err := load(t, map[string]string{"POOL_MAX": "1", "POOL_MIN": "1", "REPLICAS": "10", "WORKERS": "9000", "BACKOFF": "0.5"})
	if err != nil {
		t.Fatalf("values at the bounds: %v", err)
	}
	if bounds.PoolMax != 1 || bounds.PoolMin != 1 || bounds.Workers != 9000 {
		t.Fatalf("values at the bounds loaded as %+v", bounds)
	}
	if upper, err := load(t, map[string]string{"POOL_MAX": "100", "BACKOFF": "2"}); err != nil || upper.PoolMax != 100 {
		t.Fatalf("POOL_MAX=100 BACKOFF=2: %v %v", upper, err)
	}
	refused := map[string]string{
		"POOL_MAX=0":                    "environment variable POOL_MAX must be at least 1",
		"POOL_MAX=-1":                   "environment variable POOL_MAX must be at least 1",
		"POOL_MAX=101":                  "environment variable POOL_MAX must be at most 100",
		"POOL_MAX=2147483648":           "environment variable POOL_MAX must be at most 100",
		"POOL_MAX=9223372036854775808":  "environment variable POOL_MAX is not a valid integer",
		"POOL_MAX=-9223372036854775809": "environment variable POOL_MAX is not a valid integer",
		"POOL_MIN=0":                    "environment variable POOL_MIN must be at least 1",
		"POOL_MIN=9223372036854775808":  "environment variable POOL_MIN is not a valid integer",
		"POOL_MIN=abc":                  "environment variable POOL_MIN is not a valid integer",
		"REPLICAS=0":                    "environment variable REPLICAS must be at least 1",
		"REPLICAS=11":                   "environment variable REPLICAS must be at most 10",
		"REPLICAS=9223372036854775808":  "environment variable REPLICAS is not a valid integer",
		"WORKERS=9001":                  "environment variable WORKERS must be at most 9000",
		"WORKERS=2147483648":            "environment variable WORKERS must be at most 9000",
		"WORKERS=9223372036854775808":   "environment variable WORKERS",
	}
	if float {
		refused["BACKOFF=0.25"] = "environment variable BACKOFF must be at least 0.5"
		refused["BACKOFF=2.5"] = "environment variable BACKOFF must be at most 2"
	}
	for env, want := range refused {
		key, value, _ := strings.Cut(env, "=")
		cfg, err := load(t, map[string]string{key: value})
		if err == nil {
			t.Errorf("%s loaded as %+v, want an error", env, cfg)
		} else if !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want it to hold %q", env, err, want)
		}
	}
}
`
}

// TestEnvLoaderChecksNumberRanges builds the Go env loader next to its
// types module and runs it: a number setting that declares Validate<> min
// or max is refused below the minimum and above the maximum, as the Rust
// and TypeScript loaders refuse it, and a value past the ends of the Go
// integer is an error, not a wrap or the default. An optional setting with
// no default is checked only when it is set.
func TestEnvLoaderChecksNumberRanges(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated-module run in -short mode")
	}
	runGeneratedLoaderTest(t, numberRangesSchema(t, false), "number_ranges_test.go", func(output *envgen.ConfigOutput) string {
		return numberRangesLoaderTest(output, "unset.Replicas != 0", false)
	})
}

// TestEnvLoaderChecksNumberRangesOfPointersAndFloats is
// TestEnvLoaderChecksNumberRanges under go.optional_zero = "keep", where an
// optional number with no default is a *float64 the loader sets only when
// its variable is, and go.env_number_scalars = "strconv", with a float
// scalar.
func TestEnvLoaderChecksNumberRangesOfPointersAndFloats(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated-module run in -short mode")
	}
	n := naming.Naming{Go: naming.GoConfig{OptionalZero: naming.GoOptionalKeep, EnvNumberScalars: naming.GoEnvStrconv}}
	runGeneratedLoaderTestWith(t, numberRangesSchema(t, true), n, "number_ranges_test.go", func(output *envgen.ConfigOutput) string {
		return numberRangesLoaderTest(output, "unset.Replicas != nil || unset.Backoff != nil", true)
	})
}
