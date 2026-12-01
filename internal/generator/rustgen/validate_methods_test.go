package rustgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

const (
	limitsCommon = "limits-common"
	limitsOrders = "limits-orders"
)

func intRule(v int) *int           { return &v }
func floatRule(v float64) *float64 { return &v }

// limitScalars are the scalars both schemas below use: an integer with a
// range and a text with lengths.
func limitScalars(schema *ir.Schema) {
	minCount, maxCount := int64(0), int64(10)
	schema.Scalars["Test.Count"] = &ir.ScalarDef{
		Name: "Test.Count", LanguagePrimitive: ir.LanguageNumber, Primitive: "Int",
		Minimum: &minCount, Maximum: &maxCount,
	}
	schema.Scalars["Test.Label"] = &ir.ScalarDef{
		Name: "Test.Label", LanguagePrimitive: ir.LanguageString, Primitive: "String",
		MinLength: 2, MaxLength: 8,
	}
}

// limitsCommonSchema is the dependency: Money, whose fields declare limits
// on a number and on a text.
func limitsCommonSchema() *ir.Schema {
	schema := ir.NewSchema(limitsCommon, ir.SchemaKindGeneral)
	limitScalars(schema)
	schema.Types["Money"] = &ir.TypeDef{Name: "Money", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "amount", TypeRef: ir.TypeRef{Name: "number"}, Required: true,
			ValueRules: ir.ValueRules{ValidateMin: floatRule(0), ValidateMax: floatRule(1000.5)}},
		{Name: "currency", TypeRef: ir.TypeRef{Name: "string"}, Required: true,
			ValueRules: ir.ValueRules{ValidateMinLength: intRule(3), ValidateMaxLength: intRule(3), ValidatePattern: "^[A-Z]+$"}},
	}}
	return schema
}

// limitsOrdersSchema imports Money and holds it as a field, an optional
// field, a list and a map. Its own fields declare every kind of limit: on a
// text, on a list and its items, on a map and its entries, on a list of
// lists, on a scalar whose own bound is the tighter one, and a fractional
// bound on an integer. An Order holds another Order and a union, and
// listOrders declares limits on its arguments.
func limitsOrdersSchema() *ir.Schema {
	schema := ir.NewSchema(limitsOrders, ir.SchemaKindGeneral)
	limitScalars(schema)
	schema.Imports = []ir.Import{{Package: "@schemas/" + limitsCommon, Types: []string{"Money"}}}
	schema.Types["Line"] = &ir.TypeDef{Name: "Line", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "sku", TypeRef: ir.TypeRef{Name: "string"}, Required: true, ValueRules: ir.ValueRules{ValidateMaxLength: intRule(4)}},
		// The scalar's maximum, 10, is tighter than the field's.
		{Name: "quantity", TypeRef: ir.TypeRef{Name: "Test.Count"}, Required: true,
			ValueRules: ir.ValueRules{ValidateMin: floatRule(1), ValidateMax: floatRule(20)}},
	}}
	schema.Types["CardPayment"] = &ir.TypeDef{Name: "CardPayment", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "kind", TypeRef: ir.TypeRef{Name: "string"}, Required: true, InternalMetadata: true, Default: textDefault("card")},
		{Name: "last4", TypeRef: ir.TypeRef{Name: "string"}, Required: true,
			ValueRules: ir.ValueRules{ValidateMinLength: intRule(4), ValidateMaxLength: intRule(4)}},
	}}
	schema.Types["WirePayment"] = &ir.TypeDef{Name: "WirePayment", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "kind", TypeRef: ir.TypeRef{Name: "string"}, Required: true, InternalMetadata: true, Default: textDefault("wire")},
		{Name: "iban", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	schema.Unions["Payment"] = &ir.UnionDef{Name: "Payment", Types: []string{"CardPayment", "WirePayment"}}
	schema.Types["Order"] = &ir.TypeDef{Name: "Order", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "total", TypeRef: ir.TypeRef{Name: "Money"}, Required: true},
		{Name: "refund", TypeRef: ir.TypeRef{Name: "Money"}},
		{Name: "extras", TypeRef: ir.TypeRef{Name: "Money", IsArray: true}, Required: true,
			ValueRules: ir.ValueRules{ValidateListMin: intRule(1), ValidateListMax: intRule(2)}},
		{Name: "byCurrency", TypeRef: ir.TypeRef{Name: "Money", IsMap: true}, Required: true,
			ValueRules: ir.ValueRules{ValidateListMax: intRule(2)}},
		{Name: "lines", TypeRef: ir.TypeRef{Name: "Line", IsArray: true}},
		{Name: "tags", TypeRef: ir.TypeRef{Name: "string", IsArray: true},
			ValueRules: ir.ValueRules{ValidateMaxLength: intRule(3), ValidateListMax: intRule(2)}},
		{Name: "labels", TypeRef: ir.TypeRef{Name: "string", IsMap: true}, ValueRules: ir.ValueRules{ValidatePattern: `^\w+$`}},
		{Name: "grid", TypeRef: ir.TypeRef{Name: "number", IsArray: true, IsArrayOfArrays: true},
			ValueRules: ir.ValueRules{ValidateMax: floatRule(9), ValidateListMax: intRule(2)}},
		// The scalar's lengths, 2 to 8, are tighter than the field's.
		{Name: "note", TypeRef: ir.TypeRef{Name: "Test.Label"},
			ValueRules: ir.ValueRules{ValidateMinLength: intRule(1), ValidateMaxLength: intRule(100)}},
		{Name: "ratio", TypeRef: ir.TypeRef{Name: "number"}, Required: true,
			ValueRules: ir.ValueRules{ValidateMin: floatRule(0), ValidateMax: floatRule(2.5)}},
		{Name: "count", TypeRef: ir.TypeRef{Name: "Test.Count"}, ValueRules: ir.ValueRules{ValidateMax: floatRule(5.5)}},
		{Name: "parent", TypeRef: ir.TypeRef{Name: "Order"}},
		{Name: "payment", TypeRef: ir.TypeRef{Name: "Payment"}},
	}}
	schema.OperationSets = []*ir.OperationSet{{Name: "OrderQueries", Operations: []*ir.FieldDef{{
		Name:    "listOrders",
		TypeRef: ir.TypeRef{Name: "Order", IsArray: true},
		Arguments: []*ir.ArgumentDef{
			{Name: "limit", TypeRef: ir.TypeRef{Name: "number"}, IsQuery: true, ValueRules: ir.ValueRules{ValidateMin: floatRule(1), ValidateMax: floatRule(100)}},
			{Name: "page", TypeRef: ir.TypeRef{Name: "Test.Count"}, IsQuery: true, ValueRules: ir.ValueRules{ValidateMin: floatRule(1)}},
			{Name: "search", TypeRef: ir.TypeRef{Name: "string"}, IsQuery: true, ValueRules: ir.ValueRules{ValidateMaxLength: intRule(64)}},
			{Name: "ids", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, IsQuery: true, ValueRules: ir.ValueRules{ValidateListMin: intRule(1), ValidateListMax: intRule(50)}},
			{Name: "cursor", TypeRef: ir.TypeRef{Name: "string"}, IsQuery: true},
		},
	}}}}
	return schema
}

// rustTable is a naming with the [rust] keys set.
func rustTable(limitConstants, validateMethods string) naming.Naming {
	return naming.Naming{Rust: naming.RustConfig{LimitConstants: limitConstants, ValidateMethods: validateMethods}}
}

// generateLimits generates the two crates under one naming.
func generateLimits(t *testing.T, n naming.Naming) (common, orders *ModuleOutput) {
	t.Helper()
	clock := codegen.FixedClock(time.Unix(0, 0).UTC())
	commonSchema := limitsCommonSchema()
	common, err := Generate(commonSchema, Options{SchemaName: limitsCommon, Naming: n, Clock: clock})
	if err != nil {
		t.Fatalf("generate %s: %v", limitsCommon, err)
	}
	orders, err = Generate(limitsOrdersSchema(), Options{
		SchemaName:   limitsOrders,
		Dependencies: map[string]*ir.Schema{limitsCommon: commonSchema},
		Naming:       n,
		Clock:        clock,
	})
	if err != nil {
		t.Fatalf("generate %s: %v", limitsOrders, err)
	}
	return common, orders
}

// writtenCrate writes output and returns each file under src/ by name,
// with the crate's Cargo.toml and README.md.
func writtenCrate(t *testing.T, output *ModuleOutput) map[string]string {
	t.Helper()
	dir := t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatalf("write %s: %v", output.CrateName, err)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "src"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, entry := range entries {
		text, err := os.ReadFile(filepath.Join(dir, "src", entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[entry.Name()] = string(text)
	}
	for _, name := range []string{"Cargo.toml", "README.md"} {
		text, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		files[name] = string(text)
	}
	return files
}

func typeNamed(t *testing.T, output *ModuleOutput, name string) TypeInfo {
	t.Helper()
	for _, typ := range output.Types {
		if typ.Name == name {
			return typ
		}
	}
	t.Fatalf("%s has no type %s", output.CrateName, name)
	return TypeInfo{}
}

// constLines renders constants as `NAME: type = literal`, one a line.
func constLines(consts []LimitConst) string {
	lines := make([]string, len(consts))
	for i, c := range consts {
		lines[i] = c.Name + ": " + c.Type + " = " + c.Literal
	}
	return strings.Join(lines, "\n")
}

// TestTheRustTableIsOffByDefault: without the [rust] keys a crate has no
// limit constant, no validate() and neither of their modules, and the
// files it writes are the ones it writes with both keys "off".
func TestTheRustTableIsOffByDefault(t *testing.T) {
	_, orders := generateLimits(t, naming.Naming{})
	if orders.HasValidation || len(orders.ArgumentLimits) > 0 {
		t.Errorf("HasValidation %t, ArgumentLimits %+v; want neither", orders.HasValidation, orders.ArgumentLimits)
	}
	for _, typ := range orders.Types {
		if len(typ.LimitConsts) > 0 || typ.ValidateBody != "" {
			t.Errorf("%s has limit constants or a validate() body with both keys off", typ.Name)
		}
	}
	files := writtenCrate(t, orders)
	for _, name := range []string{"validation.rs", "argument_limits.rs"} {
		if _, written := files[name]; written {
			t.Errorf("src/%s is written with both keys off", name)
		}
	}
	for name, text := range files {
		for _, unwanted := range []string{"impl Order", "fn validate(", "validation::", "argument_limits", "pub const TAGS"} {
			if strings.Contains(text, unwanted) {
				t.Errorf("%s holds %q with both keys off", name, unwanted)
			}
		}
	}
	_, off := generateLimits(t, rustTable(naming.RustOff, naming.RustOff))
	offFiles := writtenCrate(t, off)
	if len(offFiles) != len(files) {
		t.Errorf("both keys \"off\" writes %d files, the default %d", len(offFiles), len(files))
	}
	for name, text := range files {
		if offFiles[name] != text {
			t.Errorf("%s differs between the default and both keys \"off\"", name)
		}
	}
}

// TestRustLimitConstantsHoldTheEffectiveBounds: with rust.limit_constants =
// "on" each declared limit is an associated constant at its effective
// bound, typed by its kind and the field's Rust type, and
// src/argument_limits.rs holds the arguments'. validate_methods stays off:
// no validate() and no src/validation.rs.
func TestRustLimitConstantsHoldTheEffectiveBounds(t *testing.T) {
	common, orders := generateLimits(t, rustTable(naming.RustOn, naming.RustOff))
	for _, tc := range []struct {
		output *ModuleOutput
		typ    string
		want   []string
	}{
		{common, "Money", []string{
			"AMOUNT_MIN: f64 = 0.0",
			"AMOUNT_MAX: f64 = 1000.5",
			"CURRENCY_MIN_LENGTH: usize = 3",
			"CURRENCY_MAX_LENGTH: usize = 3",
		}},
		// The scalar's maximum is the tighter one, and a whole bound on an
		// integer keeps the integer's type.
		{orders, "Line", []string{
			"SKU_MAX_LENGTH: usize = 4",
			"QUANTITY_MIN: i64 = 1",
			"QUANTITY_MAX: i64 = 10",
		}},
		{orders, "Order", []string{
			"EXTRAS_LIST_MIN: usize = 1",
			"EXTRAS_LIST_MAX: usize = 2",
			"BY_CURRENCY_LIST_MAX: usize = 2",
			"TAGS_MAX_LENGTH: usize = 3",
			"TAGS_LIST_MAX: usize = 2",
			"GRID_MAX: f64 = 9.0",
			"GRID_LIST_MAX: usize = 2",
			"NOTE_MIN_LENGTH: usize = 2",
			"NOTE_MAX_LENGTH: usize = 8",
			"RATIO_MIN: f64 = 0.0",
			"RATIO_MAX: f64 = 2.5",
			// A fractional bound on an integer is an f64.
			"COUNT_MAX: f64 = 5.5",
		}},
	} {
		if got, want := constLines(typeNamed(t, tc.output, tc.typ).LimitConsts), strings.Join(tc.want, "\n"); got != want {
			t.Errorf("%s limit constants:\n%s\nwant:\n%s", tc.typ, got, want)
		}
	}

	var arguments []string
	for _, argument := range orders.ArgumentLimits {
		for _, c := range argument.Consts {
			arguments = append(arguments, argument.Operation+"("+argument.Argument+") "+c.Name+": "+c.Type+" = "+c.Literal)
		}
	}
	wantArguments := []string{
		"listOrders(limit) ORDER_LIST_ORDERS_LIMIT_MIN: f64 = 1.0",
		"listOrders(limit) ORDER_LIST_ORDERS_LIMIT_MAX: f64 = 100.0",
		// The argument's own bound, not merged with the scalar's.
		"listOrders(page) ORDER_LIST_ORDERS_PAGE_MIN: i64 = 1",
		"listOrders(search) ORDER_LIST_ORDERS_SEARCH_MAX_LENGTH: usize = 64",
		"listOrders(ids) ORDER_LIST_ORDERS_IDS_LIST_MIN: usize = 1",
		"listOrders(ids) ORDER_LIST_ORDERS_IDS_LIST_MAX: usize = 50",
	}
	if strings.Join(arguments, "\n") != strings.Join(wantArguments, "\n") {
		t.Errorf("argument limits:\n%s\nwant:\n%s", strings.Join(arguments, "\n"), strings.Join(wantArguments, "\n"))
	}
	if len(common.ArgumentLimits) > 0 {
		t.Errorf("%s declares no operation, yet has argument limits %+v", limitsCommon, common.ArgumentLimits)
	}

	files := writtenCrate(t, orders)
	for name, wants := range map[string][]string{
		"types.rs": {
			"impl Line {\n    // The limits the fields declare with `Validate<>`, each merged with its\n    // scalar's (D160).\n    /// The most code points of `sku`.\n    pub const SKU_MAX_LENGTH: usize = 4;\n    /// The smallest value of `quantity`.\n    pub const QUANTITY_MIN: i64 = 1;\n    /// The largest value of `quantity`.\n    pub const QUANTITY_MAX: i64 = 10;\n}\n",
			"    /// The most items of `tags`.\n    pub const TAGS_LIST_MAX: usize = 2;\n",
		},
		"argument_limits.rs": {
			"// listOrders(limit)\n/// The smallest value of `limit`. An argument of `listOrders`.\npub const ORDER_LIST_ORDERS_LIMIT_MIN: f64 = 1.0;\n",
			"/// The most items of `ids`. An argument of `listOrders`.\npub const ORDER_LIST_ORDERS_IDS_LIST_MAX: usize = 50;\n",
		},
		"lib.rs": {"pub mod argument_limits;\n", "pub use argument_limits::*;\n"},
	} {
		for _, want := range wants {
			if !strings.Contains(files[name], want) {
				t.Errorf("src/%s misses:\n%s\ngot:\n%s", name, want, files[name])
			}
		}
	}
	// A type without a declared limit gets no impl block.
	for _, unwanted := range []string{"impl WirePayment", "impl Payment {", "fn validate("} {
		if strings.Contains(files["types.rs"]+files["unions.rs"], unwanted) {
			t.Errorf("the crate holds %q with validate_methods off", unwanted)
		}
	}
	if _, written := files["validation.rs"]; written || strings.Contains(files["lib.rs"], "validation") {
		t.Error("src/validation.rs is written with validate_methods off")
	}
	if commonFiles := writtenCrate(t, common); commonFiles["argument_limits.rs"] != "" {
		t.Errorf("%s writes src/argument_limits.rs with no operation", limitsCommon)
	}
}

// TestRustValidateMethodsCompareWithLiterals: with rust.validate_methods =
// "on" and limit_constants off, every struct and union has validate(), its
// body compares with each effective bound as a literal, and the crate has
// no constant.
func TestRustValidateMethodsCompareWithLiterals(t *testing.T) {
	_, orders := generateLimits(t, rustTable(naming.RustOff, naming.RustOn))
	if !orders.HasValidation || len(orders.ArgumentLimits) > 0 {
		t.Errorf("HasValidation %t, ArgumentLimits %+v; want validation alone", orders.HasValidation, orders.ArgumentLimits)
	}
	files := writtenCrate(t, orders)
	const line = `impl Line {
    /// Checks the rules the fields declare with ` + "`Validate<>`" + `, also on nested
    /// values, and returns the broken ones by field path. Empty when every
    /// rule holds.
    #[must_use]
    pub fn validate(&self) -> crate::validation::ValidationErrors {
        let mut errors = crate::validation::ValidationErrors::new();
        {
            let field = &self.sku;
            if field.chars().count() > 4 {
                crate::validation::add(&mut errors, "sku", "maxLength", "must be at most 4 characters");
            }
        }
        {
            let field = &self.quantity;
            if *field < 1 {
                crate::validation::add(&mut errors, "quantity", "min", "must be at least 1");
            }
            if *field > 10 {
                crate::validation::add(&mut errors, "quantity", "max", "must be at most 10");
            }
        }
        errors
    }
}
`
	for name, wants := range map[string][]string{
		"types.rs": {
			line,
			// A type with no rule still has validate(), which a holder calls.
			"impl WirePayment {\n    /// Checks",
			"        crate::validation::ValidationErrors::new()\n    }\n}\n",
			"                if (*value0 as f64) > 5.5 {\n",
			"            if field.len() > 2 {\n                crate::validation::add(&mut errors, \"byCurrency\", \"listMax\", \"must contain at most 2 items\");\n",
		},
		"unions.rs": {
			"impl Payment {\n    /// Checks the member the union holds, as the member's `validate()` does.\n    #[must_use]\n    pub fn validate(&self) -> crate::validation::ValidationErrors {\n        match self {\n            Self::CardPayment(member) => member.validate(),\n            Self::WirePayment(member) => member.validate(),\n        }\n    }\n}\n",
		},
		"lib.rs":        {"pub mod validation;\n", "pub use validation::{ValidationError, ValidationErrors};\n"},
		"validation.rs": {"pub use superschematic_schema_runtime::ValidationError;\n", "pub type ValidationErrors = BTreeMap<String, Vec<ValidationError>>;\n"},
	} {
		for _, want := range wants {
			if !strings.Contains(files[name], want) {
				t.Errorf("src/%s misses:\n%s\ngot:\n%s", name, want, files[name])
			}
		}
	}
	for name, text := range files {
		if strings.Contains(text, "pub const ") && name != "validators.rs" {
			t.Errorf("src/%s holds a constant with limit_constants off", name)
		}
	}
	if _, written := files["argument_limits.rs"]; written {
		t.Error("src/argument_limits.rs is written with limit_constants off")
	}

	// The error and the pattern are the schema runtime crate's, by the
	// name the naming file gives it, and the crate depends on it.
	renamed := rustTable(naming.RustOff, naming.RustOn)
	renamed.SchemaRuntimeRustCrate = "acme-schema-runtime"
	_, orders = generateLimits(t, renamed)
	files = writtenCrate(t, orders)
	for name, want := range map[string]string{
		"validation.rs": "pub use acme_schema_runtime::ValidationError;\n",
		"Cargo.toml":    "acme-schema-runtime = ",
		"README.md":     "- `src/validation.rs` - `ValidationErrors`",
	} {
		if !strings.Contains(files[name], want) {
			t.Errorf("%s misses %q:\n%s", name, want, files[name])
		}
	}
	if strings.Contains(files["validation.rs"], "superschematic_schema_runtime") {
		t.Errorf("src/validation.rs names the default schema runtime crate:\n%s", files["validation.rs"])
	}
}

// TestRustValidateMethodsCompareWithTheLimitConstants: with both keys on,
// validate() compares with the type's constants, at a path the JSON
// validators spell the same way.
func TestRustValidateMethodsCompareWithTheLimitConstants(t *testing.T) {
	_, orders := generateLimits(t, rustTable(naming.RustOn, naming.RustOn))
	types := writtenCrate(t, orders)["types.rs"]
	for _, want := range []string{
		// A dependency's value is checked by its own validate().
		`        {
            let field = &self.total;
            crate::validation::nest(&mut errors, "total", field.validate());
        }
`,
		`        {
            let field = &self.refund;
            if let Some(value0) = field {
                crate::validation::nest(&mut errors, "refund", value0.validate());
            }
        }
`,
		// A minimum of one item is is_empty(); the list's items follow.
		`        {
            let field = &self.extras;
            if field.len() > Self::EXTRAS_LIST_MAX {
                crate::validation::add(&mut errors, "extras", "listMax", "must contain at most 2 items");
            }
            if field.is_empty() {
                crate::validation::add(&mut errors, "extras", "listMin", "must contain at least 1 items");
            }
            for (index0, item0) in field.iter().enumerate() {
                let path0 = format!("extras[{index0}]");
                crate::validation::nest(&mut errors, &path0, item0.validate());
            }
        }
`,
		// A map's entries are counted, and each is at field.key.
		`        {
            let field = &self.by_currency;
            if field.len() > Self::BY_CURRENCY_LIST_MAX {
                crate::validation::add(&mut errors, "byCurrency", "listMax", "must contain at most 2 items");
            }
            for (key0, item0) in field {
                let path0 = format!("byCurrency.{key0}");
                crate::validation::nest(&mut errors, &path0, item0.validate());
            }
        }
`,
		// An optional list: its size, then each item's rules.
		`        {
            let field = &self.tags;
            if let Some(sized) = field {
                if sized.len() > Self::TAGS_LIST_MAX {
                    crate::validation::add(&mut errors, "tags", "listMax", "must contain at most 2 items");
                }
            }
            if let Some(value0) = field {
                for (index1, item1) in value0.iter().enumerate() {
                    let path1 = format!("tags[{index1}]");
                    if item1.chars().count() > Self::TAGS_MAX_LENGTH {
                        crate::validation::add(&mut errors, &path1, "maxLength", "must be at most 3 characters");
                    }
                }
            }
        }
`,
		// A pattern is compiled once, by the schema runtime's rules.
		// An optional map holds nullable values; a null entry has no rule.
		`                for (key1, item1) in value0 {
                    let path1 = format!("labels.{key1}");
                    if let Some(value2) = item1 {
                        {
                            static PATTERN: crate::validation::Pattern = crate::validation::Pattern::new("^\\w+$");
                            if !PATTERN.is_match(value2) {
                                crate::validation::add(&mut errors, &path1, "pattern", "invalid format");
                            }
                        }
                    }
                }
`,
		// A list of lists: the outer list's size, the inner items' rule.
		`                for (index1, item1) in value0.iter().enumerate() {
                    let path1 = format!("grid[{index1}]");
                    for (index2, item2) in item1.iter().enumerate() {
                        let path2 = format!("{path1}[{index2}]");
                        if *item2 > Self::GRID_MAX {
                            crate::validation::add(&mut errors, &path2, "max", "must be at most 9");
                        }
                    }
                }
`,
		// The scalar's bounds are the tighter ones, with its messages.
		`                if value0.chars().count() > Self::NOTE_MAX_LENGTH {
                    crate::validation::add(&mut errors, "note", "maxLength", "must be at most 8 characters");
                }
                if value0.chars().count() < Self::NOTE_MIN_LENGTH {
                    crate::validation::add(&mut errors, "note", "minLength", "must be at least 2 characters");
                }
`,
		// A fractional bound on an integer compares as f64.
		`                if (*value0 as f64) > Self::COUNT_MAX {
`,
		// A type that holds itself, and a union.
		`                crate::validation::nest(&mut errors, "parent", value0.validate());
`,
		`                crate::validation::nest(&mut errors, "payment", value0.validate());
`,
	} {
		if !strings.Contains(types, want) {
			t.Errorf("src/types.rs misses:\n%s", want)
		}
	}
	if t.Failed() {
		t.Logf("src/types.rs:\n%s", types)
	}
}

// TestRustLimitConstantsRefuseANameTwice: two fields of a type whose
// constants would share a name fail the build, as two arguments' do.
func TestRustLimitConstantsRefuseANameTwice(t *testing.T) {
	schema := ir.NewSchema("limits-twice", ir.SchemaKindGeneral)
	schema.Types["Shelf"] = &ir.TypeDef{Name: "Shelf", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "a", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, ValueRules: ir.ValueRules{ValidateListMax: intRule(2)}},
		{Name: "aList", TypeRef: ir.TypeRef{Name: "number"}, ValueRules: ir.ValueRules{ValidateMax: floatRule(2)}},
	}}
	_, err := Generate(schema, Options{SchemaName: "limits-twice", Naming: rustTable(naming.RustOn, naming.RustOff)})
	if err == nil || !strings.Contains(err.Error(), "Shelf has two limit constants named A_LIST_MAX, of the fields a and aList") {
		t.Errorf("err = %v, want it to name A_LIST_MAX and both fields", err)
	}
	if _, err := Generate(schema, Options{SchemaName: "limits-twice"}); err != nil {
		t.Errorf("with the key off the schema builds: %v", err)
	}

	orders := limitsOrdersSchema()
	arguments := orders.OperationSets[0].Operations[0]
	arguments.Arguments = append(arguments.Arguments,
		&ir.ArgumentDef{Name: "ids_list", TypeRef: ir.TypeRef{Name: "number"}, IsQuery: true, ValueRules: ir.ValueRules{ValidateMax: floatRule(3)}})
	_, err = Generate(orders, Options{
		SchemaName:   limitsOrders,
		Dependencies: map[string]*ir.Schema{limitsCommon: limitsCommonSchema()},
		Naming:       rustTable(naming.RustOn, naming.RustOff),
	})
	if err == nil || !strings.Contains(err.Error(), "argument limit constant ORDER_LIST_ORDERS_IDS_LIST_MAX of listOrders(ids_list) collides with listOrders(ids)") {
		t.Errorf("err = %v, want it to name ORDER_LIST_ORDERS_IDS_LIST_MAX and both arguments", err)
	}
}

// TestRustValidateMethodsRefuseATypeNamedAsTheirMap: src/validation.rs
// exports ValidationError and ValidationErrors from the crate's root, so a
// schema type of either name fails the build under the key, and builds
// without it.
func TestRustValidateMethodsRefuseATypeNamedAsTheirMap(t *testing.T) {
	schema := ir.NewSchema("limits-named", ir.SchemaKindGeneral)
	schema.Types["ValidationErrors"] = &ir.TypeDef{Name: "ValidationErrors", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "count", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
	}}
	_, err := Generate(schema, Options{SchemaName: "limits-named", Naming: rustTable(naming.RustOff, naming.RustOn)})
	if err == nil || !strings.Contains(err.Error(), `the schema's type is named ValidationErrors, which src/validation.rs exports from the crate under rust.validate_methods = "on"`) {
		t.Errorf("err = %v, want it to name ValidationErrors and the key", err)
	}
	if _, err := Generate(schema, Options{SchemaName: "limits-named"}); err != nil {
		t.Errorf("with the key off the schema builds: %v", err)
	}
}

// cargoTestLimitCrates writes the two crates side by side, as a build
// writes a schema beside its dependency, adds source as the orders crate's
// tests/<name>.rs and runs cargo test there. The runtime crates resolve
// from this checkout.
func cargoTestLimitCrates(t *testing.T, common, orders *ModuleOutput, name, source string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping cargo test in -short mode")
	}
	cargoPath, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the compiled check")
	}
	paths := testpaths.Local(t)
	root := testpaths.TempDir(t)
	for dir, output := range map[string]*ModuleOutput{limitsCommon: common, limitsOrders: orders} {
		outDir := filepath.Join(root, dir)
		if err := SetLocalPaths(output, paths, outDir); err != nil {
			t.Fatal(err)
		}
		if err := WriteTypes(output, outDir); err != nil {
			t.Fatalf("write %s: %v", dir, err)
		}
	}
	ordersDir := filepath.Join(root, limitsOrders)
	cargoTomlPath := filepath.Join(ordersDir, "Cargo.toml")
	cargoToml, err := os.ReadFile(cargoTomlPath)
	if err != nil {
		t.Fatal(err)
	}
	cargoToml = append(cargoToml, []byte("\n[dev-dependencies]\nserde_json = \"1.0\"\n")...)
	if err := os.WriteFile(cargoTomlPath, cargoToml, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(ordersDir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	source = strings.NewReplacer(
		"ORDERS_CRATE", strings.ReplaceAll(orders.CrateName, "-", "_"),
		"COMMON_CRATE", strings.ReplaceAll(common.CrateName, "-", "_"),
	).Replace(source)
	if err := os.WriteFile(filepath.Join(ordersDir, "tests", name+".rs"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(cargoPath, "test", "--quiet")
	cmd.Dir = ordersDir
	cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+filepath.Join(root, "target"))
	if combined, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cargo test failed: %v\n%s", err, combined)
	}
}

// TestGeneratedValidateMethodsAndLimitConstantsRun builds the crates with
// both [rust] keys on and runs validate() and the constants: a valid Order
// breaks no rule, each constant is the bound validate() turns at, and a
// broken rule is reported at its path, also inside a dependency's value
// held as a field, in a list and in a map.
func TestGeneratedValidateMethodsAndLimitConstantsRun(t *testing.T) {
	common, orders := generateLimits(t, rustTable(naming.RustOn, naming.RustOn))
	cargoTestLimitCrates(t, common, orders, "validate", validateMethodsTest)
}

const validateMethodsTest = `use std::collections::{BTreeMap, HashMap};

use ORDERS_CRATE::validation::ValidationErrors;
use ORDERS_CRATE::{CardPayment, Line, Money, Order, Payment, ValidationError, WirePayment};

fn money(amount: f64, currency: &str) -> Money {
    Money { amount, currency: currency.to_string() }
}

fn order() -> Order {
    Order {
        total: money(10.0, "USD"),
        refund: None,
        extras: vec![money(1.0, "EUR")],
        by_currency: HashMap::new(),
        lines: None,
        tags: None,
        labels: None,
        grid: None,
        note: None,
        ratio: 1.0,
        count: None,
        parent: None,
        payment: None,
    }
}

fn verdicts(errors: &ValidationErrors) -> BTreeMap<String, Vec<String>> {
    errors
        .iter()
        .map(|(path, broken)| (path.clone(), broken.iter().map(|error| error.validator.clone()).collect()))
        .collect()
}

fn expect(errors: &ValidationErrors, want: &[(&str, &[&str])]) {
    let want: BTreeMap<String, Vec<String>> = want
        .iter()
        .map(|(path, validators)| (path.to_string(), validators.iter().map(|v| v.to_string()).collect()))
        .collect();
    assert_eq!(verdicts(errors), want);
}

#[test]
fn a_valid_value_breaks_no_rule() {
    let errors = order().validate();
    assert!(errors.is_empty(), "{errors:?}");
    assert_eq!(errors.len(), 0);
    assert!(WirePayment { kind: "wire".to_string(), iban: String::new() }.validate().is_empty());
}

#[test]
fn the_constants_are_typed_and_hold_the_bounds() {
    let amount_max: f64 = Money::AMOUNT_MAX;
    let currency_max: usize = Money::CURRENCY_MAX_LENGTH;
    let quantity: std::ops::RangeInclusive<i64> = Line::QUANTITY_MIN..=Line::QUANTITY_MAX;
    let tags_max: usize = Order::TAGS_LIST_MAX;
    assert_eq!((amount_max, currency_max, quantity, tags_max), (1000.5, 3, 1..=10, 2));
    // The dependency's crate holds the constant the alias reads.
    assert_eq!(COMMON_CRATE::Money::AMOUNT_MIN, Money::AMOUNT_MIN);
    assert_eq!((Order::NOTE_MIN_LENGTH, Order::NOTE_MAX_LENGTH, Order::COUNT_MAX), (2, 8, 5.5));
    assert_eq!(ORDERS_CRATE::ORDER_LIST_ORDERS_LIMIT_MAX, 100.0);
    assert_eq!(ORDERS_CRATE::argument_limits::ORDER_LIST_ORDERS_PAGE_MIN, 1_i64);
    assert_eq!(ORDERS_CRATE::ORDER_LIST_ORDERS_IDS_LIST_MAX, 50_usize);
}

#[test]
fn a_value_at_a_bound_passes_and_one_past_it_fails() {
    let mut value = Line { sku: "abcd".to_string(), quantity: Line::QUANTITY_MAX };
    assert!(value.validate().is_empty());
    value.quantity = Line::QUANTITY_MAX + 1;
    value.sku = "é".repeat(Line::SKU_MAX_LENGTH + 1);
    let errors = value.validate();
    expect(&errors, &[("quantity", &["max"]), ("sku", &["maxLength"])]);
    assert!(errors.contains_key("quantity"));
    // The scalar's bound is the tighter one, and the message names it.
    assert_eq!(errors["quantity"], vec![ValidationError::new("max", "must be at most 10")]);
    // A length counts code points: four of two bytes each pass.
    value.sku = "é".repeat(Line::SKU_MAX_LENGTH);
    value.quantity = Line::QUANTITY_MIN - 1;
    expect(&value.validate(), &[("quantity", &["min"])]);
}

#[test]
fn a_dependency_value_is_checked_as_a_field_in_a_list_and_in_a_map() {
    let mut value = order();
    value.total = money(-1.0, "usd4");
    value.refund = Some(money(Money::AMOUNT_MAX + 0.5, "USD"));
    value.extras = vec![money(1.0, "EUR"), money(1.0, "EUR"), money(2000.0, "E")];
    value.by_currency = HashMap::from([
        ("eu".to_string(), money(1.0, "e")),
        ("us".to_string(), money(1.0, "USD")),
        ("uk".to_string(), money(1.0, "GBP")),
    ]);
    expect(
        &value.validate(),
        &[
            ("byCurrency", &["listMax"]),
            ("byCurrency.eu.currency", &["minLength", "pattern"]),
            ("extras", &["listMax"]),
            ("extras[2].amount", &["max"]),
            ("extras[2].currency", &["minLength"]),
            ("refund.amount", &["max"]),
            ("total.amount", &["min"]),
            ("total.currency", &["maxLength", "pattern"]),
        ],
    );
    value = order();
    value.extras = Vec::new();
    let errors = value.validate();
    expect(&errors, &[("extras", &["listMin"])]);
    assert_eq!(errors["extras"][0].message, "must contain at least 1 items");
}

#[test]
fn lists_maps_scalars_nested_types_and_unions() {
    let mut inner = order();
    inner.ratio = 3.0;
    let mut value = order();
    value.lines = Some(vec![
        Line { sku: "ok".to_string(), quantity: 1 },
        Line { sku: "toolong".to_string(), quantity: 0 },
    ]);
    value.tags = Some(vec!["a".to_string(), "abcd".to_string(), "c".to_string()]);
    value.labels = Some(HashMap::from([
        ("color".to_string(), Some("not a word".to_string())),
        ("size".to_string(), Some("xl".to_string())),
        ("shape".to_string(), None),
    ]));
    value.grid = Some(vec![vec![1.0, 10.0], vec![], vec![9.0]]);
    value.note = Some("a".to_string());
    value.count = Some(6);
    value.parent = Some(Box::new(inner));
    value.payment = Some(Payment::CardPayment(CardPayment { kind: "card".to_string(), last4: "42".to_string() }));
    let errors = value.validate();
    expect(
        &errors,
        &[
            ("count", &["max"]),
            ("grid", &["listMax"]),
            ("grid[0][1]", &["max"]),
            ("labels.color", &["pattern"]),
            ("lines[1].quantity", &["min"]),
            ("lines[1].sku", &["maxLength"]),
            ("note", &["minLength"]),
            ("parent.ratio", &["max"]),
            ("payment.last4", &["minLength"]),
            ("tags", &["listMax"]),
            ("tags[1]", &["maxLength"]),
        ],
    );
    assert_eq!(errors["note"][0].message, "must be at least 2 characters");
    value.note = Some("123456789".to_string());
    assert_eq!(value.validate()["note"], vec![ValidationError::new("maxLength", "must be at most 8 characters")]);
    value.count = Some(5);
    assert!(!value.validate().contains_key("count"));
    assert!(Payment::WirePayment(WirePayment { kind: "wire".to_string(), iban: "x".to_string() }).validate().is_empty());
}
`
