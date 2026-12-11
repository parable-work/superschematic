package envgen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/envgen"
	ir "github.com/parable-work/superschematic/ir"
)

func rustStringValidationSchema() *ir.Schema {
	schema := rustEnvSchema()
	schema.Scalars = map[string]*ir.ScalarDef{
		"Test.Uri": {
			Name:              "Test.Uri",
			LanguagePrimitive: ir.LanguageString,
			Primitive:         "String",
			MaxLength:         4096,
			Pattern:           "^[a-zA-Z][a-zA-Z0-9+.-]*://[^\\s]+$",
		},
		"Test.Slug": {
			Name:              "Test.Slug",
			LanguagePrimitive: ir.LanguageString,
			Primitive:         "String",
			MinLength:         1,
			MaxLength:         255,
			Pattern:           "^[a-z0-9]+(?:[-_][a-z0-9]+)*$",
		},
	}
	defaultSection := `"runner"`
	minFour, maxSixtyFour, maxTwoFiftySix := 4, 64, 256
	config := schema.Types["ShopConfig"]
	config.Fields = append(config.Fields,
		// Optional scalar narrowed by Validate pattern and maxLength.
		&ir.FieldDef{
			Name:       "ENDPOINT_URL",
			TypeRef:    ir.TypeRef{Name: "Test.Uri"},
			ValueRules: ir.ValueRules{ValidateMaxLength: &maxTwoFiftySix, ValidatePattern: "^https?://"},
		},
		// Required scalar narrowed by Validate maxLength.
		&ir.FieldDef{
			Name:       "RUNNER_SECTION",
			TypeRef:    ir.TypeRef{Name: "Test.Slug"},
			Required:   true,
			Default:    &defaultSection,
			ValueRules: ir.ValueRules{ValidateMaxLength: &maxSixtyFour},
		},
		// Required secret string with minLength and pattern.
		&ir.FieldDef{
			Name:       "API_TOKEN",
			TypeRef:    ir.TypeRef{Name: "string"},
			Required:   true,
			Secret:     true,
			ValueRules: ir.ValueRules{ValidateMinLength: &minFour, ValidatePattern: "^tok_[A-Za-z0-9]+$"},
		},
	)
	return schema
}

// TestRustConfigChecksStringBoundsAndPatterns: inside a generated API crate
// (Derived/InCrate), the Rust loader checks scalar and Validate<> string
// lengths and compiled patterns; in standalone mode it checks lengths without
// referencing crate::runtime.
func TestRustConfigChecksStringBoundsAndPatterns(t *testing.T) {
	inCrateOut, err := envgen.GenerateWithOptions(rustStringValidationSchema(), rustEnvOptions())
	if err != nil {
		t.Fatal(err)
	}
	inCrateDir := t.TempDir()
	if err := envgen.WriteRustConfig(inCrateOut, inCrateDir); err != nil {
		t.Fatal(err)
	}
	inCrateBytes, err := os.ReadFile(filepath.Join(inCrateDir, "src", "config.rs"))
	if err != nil {
		t.Fatal(err)
	}
	inCrate := string(inCrateBytes)

	for _, want := range []string{
		"static ENDPOINT_URL_PATTERN: crate::runtime::schema::Pattern =",
		"static ENDPOINT_URL_PATTERN_2: crate::runtime::schema::Pattern =",
		"static RUNNER_SECTION_PATTERN: crate::runtime::schema::Pattern =",
		"static API_TOKEN_PATTERN: crate::runtime::schema::Pattern =",
		"endpoint_url: optional_string_checked(\n            lookup,\n            \"ENDPOINT_URL\",\n            None,\n            Some(256),\n            &[&ENDPOINT_URL_PATTERN, &ENDPOINT_URL_PATTERN_2],\n        )?,",
		"runner_section: string_checked(\n            \"RUNNER_SECTION\",\n            string_or_default(lookup, \"RUNNER_SECTION\", \"runner\"),\n            Some(1),\n            Some(64),\n            &[&RUNNER_SECTION_PATTERN],\n        )?,",
		"api_token: string_checked(\n            \"API_TOKEN\",\n            require_string(lookup, \"API_TOKEN\")?,\n            Some(4),\n            None,\n            &[&API_TOKEN_PATTERN],\n        )?,",
		"fn string_checked(",
		"fn optional_string_checked(",
	} {
		if !strings.Contains(inCrate, want) {
			t.Errorf("in-crate config.rs lacks:\n%s\n\ngot:\n%s", want, inCrate)
		}
	}

	// Standalone mode (no EnvConfig): length bounds are enforced without
	// referencing crate::runtime.
	standaloneOut, err := envgen.GenerateWithOptions(rustStringValidationSchema(), envgen.Options{SchemaName: "shop-api"})
	if err != nil {
		t.Fatal(err)
	}
	standaloneDir := t.TempDir()
	if err := envgen.WriteRustConfig(standaloneOut, standaloneDir); err != nil {
		t.Fatal(err)
	}
	standaloneBytes, err := os.ReadFile(filepath.Join(standaloneDir, "src", "config.rs"))
	if err != nil {
		t.Fatal(err)
	}
	standalone := string(standaloneBytes)
	if strings.Contains(standalone, "crate::runtime") {
		t.Errorf("standalone config.rs references crate::runtime:\n%s", standalone)
	}
	for _, want := range []string{
		"fn string_checked(",
		"fn optional_string_checked(",
		"Some(256)",
		"Some(64)",
		"Some(4)",
	} {
		if !strings.Contains(standalone, want) {
			t.Errorf("standalone config.rs lacks %q:\n%s", want, standalone)
		}
	}
}
