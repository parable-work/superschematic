package envgen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/envgen"
	ir "github.com/parable-work/superschematic/ir"
)

// TestRustLoaderLeavesAnUnsetOptionalEnumEmpty: the Rust loader reads an
// optional enum with no default through enum_or_default with an empty
// default, which is none of the enum's values. Unset, the field is empty,
// as the Go loader leaves it nil; the loader checks a set value, and a
// default, against the values.
func TestRustLoaderLeavesAnUnsetOptionalEnumEmpty(t *testing.T) {
	schema := rustEnvSchema()
	schema.Enums = map[string]*ir.EnumDef{"Tier": {Name: "Tier", Values: []ir.EnumValueDef{
		{Name: "FREE", SerializedAs: "free"},
		{Name: "PRO", SerializedAs: "pro"},
	}}}
	config := schema.Types["ShopConfig"]
	config.Fields = append(config.Fields, &ir.FieldDef{Name: "TIER", TypeRef: ir.TypeRef{Name: "Tier"}})

	output, err := envgen.GenerateWithOptions(schema, envgen.Options{SchemaName: "shop-api"})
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
	for _, want := range []string{
		"        tier: enum_or_default(lookup, \"TIER\", &[\"free\", \"pro\"], \"\")?,\n",
		"        Ok(value) => validate_enum(key, value, allowed),\n",
		"        Err(env::VarError::NotPresent) if default.is_empty() => Ok(String::new()),\n" +
			"        Err(env::VarError::NotPresent) => validate_enum(key, default.to_string(), allowed),\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("config.rs lacks:\n%s\ngot:\n%s", want, got)
		}
	}
}
