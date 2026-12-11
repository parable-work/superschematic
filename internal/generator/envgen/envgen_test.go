package envgen

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

func TestGenerateWithDependencies_ImportedEnumMetadata(t *testing.T) {
	defaultValue := "bar"
	schema := &ir.Schema{
		Name: "consumer",
		Kind: ir.SchemaKindGeneral,
		Imports: []ir.Import{
			{Package: "@schemas/shared", Types: []string{"ImportedEnvironment"}},
		},
		Scalars: map[string]*ir.ScalarDef{},
		Types: map[string]*ir.TypeDef{
			"ConsumerConfig": {
				Name:    "ConsumerConfig",
				EnvVars: true,
				Fields: []*ir.FieldDef{
					{
						Name:     "IMPORTED_ENV",
						TypeRef:  ir.TypeRef{Name: "ImportedEnvironment"},
						Required: false,
						Default:  &defaultValue,
					},
				},
			},
		},
		Enums: map[string]*ir.EnumDef{},
	}
	dependencies := map[string]*ir.Schema{
		"shared": {
			Name:    "shared",
			Kind:    ir.SchemaKindGeneral,
			Scalars: map[string]*ir.ScalarDef{},
			Types:   map[string]*ir.TypeDef{},
			Enums: map[string]*ir.EnumDef{
				"ImportedEnvironment": {
					Name: "ImportedEnvironment",
					Values: []ir.EnumValueDef{
						{Name: "Foo", SerializedAs: "foo"},
						{Name: "Bar", SerializedAs: "bar"},
					},
				},
			},
		},
	}

	output, err := GenerateWithDependencies(schema, "consumer", dependencies)
	if err != nil {
		t.Fatalf("GenerateWithDependencies: %v", err)
	}
	if output == nil || len(output.Fields) != 1 {
		t.Fatalf("expected one generated env field, got %#v", output)
	}

	field := output.Fields[0]
	if !field.IsEnum {
		t.Fatal("imported enum field should be marked isEnum")
	}
	if !containsString(field.EnumValues, "foo") || !containsString(field.EnumValues, "bar") {
		t.Fatalf("unexpected imported enum values: %v", field.EnumValues)
	}
	if field.DefaultValue != "bar" {
		t.Fatalf("default = %q, want bar", field.DefaultValue)
	}
	if loader := (rustConfig{}).LoaderExpr(field); !strings.Contains(loader, `enum_or_default(lookup, "IMPORTED_ENV", &["foo", "bar"], "bar")?`) {
		t.Fatalf("unexpected Rust loader expression: %s", loader)
	}
}

func TestRustFloatScalarUsesFloatLoader(t *testing.T) {
	field := ConfigField{
		Key:             "MATCH_THRESHOLD",
		Required:        false,
		DefaultValue:    "0.88",
		HasDefault:      true,
		IsScalar:        true,
		ScalarPrimitive: "number",
		ScalarKind:      "Float",
	}

	if got := rustType(field); got != "f64" {
		t.Fatalf("rustType = %q, want f64", got)
	}
	if got := (rustConfig{}).LoaderExpr(field); got != `f64_or_default(lookup, "MATCH_THRESHOLD", 0.88)?` {
		t.Fatalf("rustLoaderExpr = %q", got)
	}
	if !usesRustFloat([]ConfigField{field}) {
		t.Fatal("float scalar should emit Rust float loader helpers")
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// TestDerivedFields: with Derived set, an API gets a config field per
// edge, named by the naming file's [derived_fields], beside its settings;
// a setting that collides with one is refused, and so is an @envVars type
// named EnvConfig.
func TestDerivedFields(t *testing.T) {
	schema := &ir.Schema{
		Name:   "orders",
		Kind:   ir.SchemaKindAPI,
		AuthDB: "shop-db",
		Calls:  []ir.ServiceRef{{Name: "shop-api", Kind: ir.SchemaKindAPI}},
		Types: map[string]*ir.TypeDef{
			"OrdersConfig": {Name: "OrdersConfig", EnvVars: true, Fields: []*ir.FieldDef{
				{Name: "LOG_LEVEL", TypeRef: ir.TypeRef{Name: "string"}},
			}},
		},
	}
	names := naming.Default()
	names.DerivedFields.Service = "{SERVICE}_ENDPOINT"
	output, err := GenerateWithOptions(schema, Options{SchemaName: "orders", Naming: names, Derived: true})
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, f := range output.Derived {
		keys = append(keys, f.Key+":"+f.RuntimeType()+":"+f.From)
	}
	if got, want := strings.Join(keys, ","), "SHOP_DB_DATABASE:Database:authDb,SHOP_API_ENDPOINT:Service:calls"; got != want {
		t.Errorf("derived = %s, want %s", got, want)
	}
	if !output.EnvConfig || output.TypeName != "OrdersConfig" {
		t.Errorf("EnvConfig = %v, TypeName = %s", output.EnvConfig, output.TypeName)
	}

	without, err := GenerateWithOptions(schema, Options{SchemaName: "orders"})
	if err != nil {
		t.Fatal(err)
	}
	if without.EnvConfig || len(without.Derived) != 0 {
		t.Errorf("without Derived: EnvConfig = %v, derived = %v", without.EnvConfig, without.Derived)
	}

	schema.Types["OrdersConfig"].Fields = append(schema.Types["OrdersConfig"].Fields, &ir.FieldDef{Name: "SHOP_DB_DATABASE_URL", TypeRef: ir.TypeRef{Name: "string"}})
	if _, err := GenerateWithOptions(schema, Options{SchemaName: "orders", Derived: true}); err == nil ||
		!strings.Contains(err.Error(), "@envVars field SHOP_DB_DATABASE_URL of OrdersConfig collides with SHOP_DB_DATABASE, the config field its authDb shop-db derives") {
		t.Errorf("a colliding setting: %v", err)
	}

	schema.Types = map[string]*ir.TypeDef{"EnvConfig": {Name: "EnvConfig", EnvVars: true}}
	if _, err := GenerateWithOptions(schema, Options{SchemaName: "orders", Derived: true}); err == nil || !strings.Contains(err.Error(), "is named EnvConfig") {
		t.Errorf("an @envVars type named EnvConfig: %v", err)
	}

	schema.Types = nil
	onlyDerived, err := GenerateWithOptions(schema, Options{SchemaName: "orders", Derived: true})
	if err != nil || onlyDerived == nil || onlyDerived.TypeName != "" || len(onlyDerived.Derived) != 2 {
		t.Errorf("an API without @envVars: %+v, %v", onlyDerived, err)
	}
}

// TestCallersField: with Callers set, an API with a service clause gets
// its callers field, which only the TypeScript EnvConfig holds (D51), even
// without settings or other edges; a setting that collides with it is
// refused; without a service clause or Callers it gets none.
func TestCallersField(t *testing.T) {
	clause := &ir.ServiceCallers{Mode: ir.ServiceCallersRequire}
	schema := &ir.Schema{
		Name: "shop-api",
		Kind: ir.SchemaKindAPI,
		OperationSets: []*ir.OperationSet{{Name: "Stock", ServiceCallers: clause, Operations: []*ir.FieldDef{
			{Name: "reindex", TypeRef: ir.TypeRef{Name: "string"}, HTTPMethod: "POST"},
		}}},
	}
	output, err := GenerateWithOptions(schema, Options{SchemaName: "shop-api", Derived: true, Callers: true})
	if err != nil || output == nil || output.CallersField != "SHOP_API_CALLERS" || output.TypeName != "" || len(output.Derived) != 0 {
		t.Fatalf("an API with a service clause alone: %+v, %v", output, err)
	}
	if output, err := GenerateWithOptions(schema, Options{SchemaName: "shop-api", Derived: true}); err != nil || output != nil {
		t.Errorf("without Callers: %+v, %v", output, err)
	}
	schema.Types = map[string]*ir.TypeDef{"ShopConfig": {Name: "ShopConfig", EnvVars: true, Fields: []*ir.FieldDef{
		{Name: "SHOP_API_CALLERS_ISSUERS", TypeRef: ir.TypeRef{Name: "string"}},
	}}}
	if _, err := GenerateWithOptions(schema, Options{SchemaName: "shop-api", Derived: true, Callers: true}); err == nil ||
		!strings.Contains(err.Error(), "@envVars field SHOP_API_CALLERS_ISSUERS of ShopConfig collides with SHOP_API_CALLERS, the API's callers field") {
		t.Errorf("a setting that collides with the callers field: %v", err)
	}
	schema.Types = nil
	schema.OperationSets[0].ServiceCallers = nil
	if output, err := GenerateWithOptions(schema, Options{SchemaName: "shop-api", Derived: true, Callers: true}); err != nil || output != nil {
		t.Errorf("without a service clause: %+v, %v", output, err)
	}
}

// TestTheConfigIsTheEnvVarsClassNoOtherExtends: with the documented pair,
// @envVars FieldKeys and @envVars FinancesConfig extends FieldKeys, the
// loaders read FinancesConfig and the fields it holds, FieldKeys' among
// them, on every walk of the schema's types; two @envVars classes neither
// of which extends the other are refused, naming both (D94).
func TestTheConfigIsTheEnvVarsClassNoOtherExtends(t *testing.T) {
	keys := &ir.FieldDef{Name: "FINANCES_DB_FIELD_KEYS", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Secret: true}
	inherited := *keys
	inherited.InheritedFrom = "FieldKeys"
	schema := &ir.Schema{Name: "finances-api", Kind: ir.SchemaKindAPI, Types: map[string]*ir.TypeDef{
		"FieldKeys": {Name: "FieldKeys", EnvVars: true, Fields: []*ir.FieldDef{keys}},
		"FinancesConfig": {Name: "FinancesConfig", EnvVars: true, Extends: "FieldKeys", Fields: []*ir.FieldDef{
			&inherited,
			{Name: "EMBEDDING_MODEL", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		}},
	}}
	for range 100 {
		output, err := GenerateWithOptions(schema, Options{SchemaName: "finances-api", Naming: naming.Default(), Derived: true})
		if err != nil {
			t.Fatal(err)
		}
		if output.TypeName != "FinancesConfig" || len(output.Fields) != 2 || output.Fields[0].Key != "FINANCES_DB_FIELD_KEYS" || !output.Fields[0].Secret {
			t.Fatalf("output = %s with %+v, want FinancesConfig with FieldKeys' secret and EMBEDDING_MODEL", output.TypeName, output.Fields)
		}
	}
	schema.Types["FinancesConfig"].Extends = ""
	if _, err := GenerateWithOptions(schema, Options{SchemaName: "finances-api"}); err == nil || !strings.Contains(err.Error(), "envgen: finances-api has two @envVars classes, FieldKeys and FinancesConfig, and neither extends the other") {
		t.Errorf("two configs: %v", err)
	}
}
