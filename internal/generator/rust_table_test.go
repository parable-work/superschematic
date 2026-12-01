package generator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// TestRunWritesTheRustTablesShapes: a build's naming reaches its Rust
// types. Under the [rust] keys shop-common's crate holds Money's limit
// constant, its validate() and src/validation.rs; without them it holds
// none of the three.
func TestRunWritesTheRustTablesShapes(t *testing.T) {
	build := func(names naming.Naming) (types string, files map[string]bool) {
		t.Helper()
		_, _, opts := loadDependencyTypesFixture(t, true)
		opts.Naming = names
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(dependencyTypesFixtures, "shop-common"))
		if err != nil {
			t.Fatalf("load shop-common: %v", err)
		}
		widened, _ := opts.DependencyConfig("shop-common")
		cfg.Outputs = widened.Outputs
		floor := 0.0
		for _, field := range schema.Types["Money"].Fields {
			if field.Name == "amount" {
				field.ValueRules = ir.ValueRules{ValidateMin: &floor}
			}
		}
		if _, err := Run(schema, cfg, opts); err != nil {
			t.Fatalf("run shop-common: %v", err)
		}
		src := filepath.Join(TypesDir(opts.OutputRoot, "rust", "shop-common"), "src")
		entries, err := os.ReadDir(src)
		if err != nil {
			t.Fatal(err)
		}
		files = map[string]bool{}
		for _, entry := range entries {
			files[entry.Name()] = true
		}
		text, err := os.ReadFile(filepath.Join(src, "types.rs"))
		if err != nil {
			t.Fatal(err)
		}
		return string(text), files
	}

	shapes := []string{"pub const AMOUNT_MIN: f64 = 0.0;", "pub fn validate(&self) -> crate::validation::ValidationErrors {", "if *field < Self::AMOUNT_MIN {"}
	types, files := build(naming.Default())
	for _, shape := range shapes {
		if strings.Contains(types, shape) {
			t.Errorf("the default naming writes %q", shape)
		}
	}
	if files["validation.rs"] {
		t.Error("the default naming writes src/validation.rs")
	}

	names := naming.Default()
	names.Rust = naming.RustConfig{LimitConstants: naming.RustOn, ValidateMethods: naming.RustOn}
	types, files = build(names)
	for _, shape := range shapes {
		if !strings.Contains(types, shape) {
			t.Errorf("the [rust] keys write no %q:\n%s", shape, types)
		}
	}
	if !files["validation.rs"] {
		t.Error("the [rust] keys write no src/validation.rs")
	}
}
