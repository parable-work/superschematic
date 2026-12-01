package apigen_test

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

func generateMCPWithHooks(t *testing.T, hooks ...apigen.ToolHook) (*apigen.APIOutput, error) {
	t.Helper()
	return apigen.Generate(loadMCPFixture(t), apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  "fixture-mcp",
		ModulePath:  "example.com/schemas/api/fixture-mcp",
		TypesModule: "example.com/schemas/types/go/fixture-mcp",
		ToolHooks:   hooks,
	})
}

// TestToolHooksEditKeysAndRecords: without hooks the output carries the
// core keys; hooks run in order, see every operation with the schema's
// FieldDef and edit the resolved records the endpoints keep.
func TestToolHooksEditKeysAndRecords(t *testing.T) {
	plain, err := generateMCPWithHooks(t)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(plain.ToolKeys, apigen.DefaultToolKeys()) {
		t.Fatalf("ToolKeys without hooks = %+v", plain.ToolKeys)
	}

	var order []string
	first := apigen.ToolHook{Name: "first", Edit: func(schema *ir.Schema, tools *apigen.ToolSet) error {
		order = append(order, "first")
		if schema.Name != "fixture-mcp" || len(tools.Tools) != len(plain.Endpoints) {
			return errors.New("unexpected input")
		}
		tools.Keys.Scalar = "x-vendor-scalar"
		for _, tool := range tools.Tools {
			if tool.Operation == nil {
				return errors.New("a tool without its operation")
			}
			if tool.MCP != nil && tool.MCP.Icon != nil {
				tool.MCP.Icon.Family = "line"
			}
		}
		return nil
	}}
	second := apigen.ToolHook{Name: "second", Edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
		order = append(order, "second")
		if tools.Keys.Scalar != "x-vendor-scalar" {
			return errors.New("the first hook's keys are not visible")
		}
		tools.Keys.Parameters = []apigen.ToolKeyValue{{Key: "x-vendor-version", Value: 1}}
		return nil
	}}
	output, err := generateMCPWithHooks(t, first, second)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(order, []string{"first", "second"}) {
		t.Fatalf("hook order = %v", order)
	}
	want := apigen.ToolKeys{
		Scalar: "x-vendor-scalar", Reference: apigen.DefaultToolReferenceKey, Search: apigen.DefaultToolSearchKey,
		Sort: apigen.DefaultToolSortKey, Guidance: apigen.DefaultToolGuidanceKey,
		Parameters: []apigen.ToolKeyValue{{Key: "x-vendor-version", Value: 1}},
	}
	if !reflect.DeepEqual(output.ToolKeys, want) {
		t.Fatalf("ToolKeys = %+v, want %+v", output.ToolKeys, want)
	}
	if icon := endpointNamed(t, output, "getOrder").MCP.Icon; icon.Family != "line" {
		t.Fatalf("getOrder icon = %+v", icon)
	}
	schema := loadMCPFixture(t)
	if operationIn(schema, "getOrder").MCP.Icon != nil {
		t.Fatal("the hook's edit reached a fresh load of the schema")
	}
}

func TestToolHookErrors(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(*ir.Schema, *apigen.ToolSet) error
		want string
	}{
		{name: "hook error", edit: func(*ir.Schema, *apigen.ToolSet) error { return errors.New("no") }, want: "apigen: tool hook vendor: no"},
		{name: "dropped tool", edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
			tools.Tools = tools.Tools[1:]
			return nil
		}, want: "a hook edits tools, it does not add or remove them"},
		{name: "empty key", edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
			tools.Keys.Parameters = []apigen.ToolKeyValue{{Value: 1}}
			return nil
		}, want: "a tool parameter key is empty"},
		{name: "core key", edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
			tools.Keys.Parameters = []apigen.ToolKeyValue{{Key: "properties", Value: 1}}
			return nil
		}, want: `tool parameter key "properties" is written by the core`},
		{name: "reference key", edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
			tools.Keys.Parameters = []apigen.ToolKeyValue{{Key: apigen.DefaultToolReferenceKey, Value: 1}}
			return nil
		}, want: `tool parameter key "x-superschematic-reference" is the reference key`},
		{name: "search key", edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
			tools.Keys.Parameters = []apigen.ToolKeyValue{{Key: apigen.DefaultToolSearchKey, Value: true}}
			return nil
		}, want: `tool parameter key "x-superschematic-search" is the search key`},
		{name: "sort key", edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
			tools.Keys.Parameters = []apigen.ToolKeyValue{{Key: apigen.DefaultToolSortKey, Value: true}}
			return nil
		}, want: `tool parameter key "x-superschematic-sort" is the sort key`},
		{name: "a scalar key that is a keyword", edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
			tools.Keys.Scalar = "type"
			return nil
		}, want: `the scalar key "type" is a JSON Schema keyword a tool argument's property is written with`},
		{name: "a reference key that is a keyword", edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
			tools.Keys.Reference = "$ref"
			return nil
		}, want: `the reference key "$ref" is a JSON Schema keyword a tool argument's property is written with`},
		{name: "a search key that is a keyword", edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
			tools.Keys.Search = "nullable"
			return nil
		}, want: `the search key "nullable" is a JSON Schema keyword a tool argument's property is written with`},
		{name: "a sort key that is a keyword", edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
			tools.Keys.Sort = "enum"
			return nil
		}, want: `the sort key "enum" is a JSON Schema keyword a tool argument's property is written with`},
		{name: "a sort key that is an annotation", edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
			tools.Keys.Sort = "default"
			return nil
		}, want: `the sort key "default" is a JSON Schema keyword a tool argument's property is written with`},
		{name: "a reference key that is a rule", edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
			tools.Keys.Reference = "const"
			return nil
		}, want: `the reference key "const" is a JSON Schema keyword a tool argument's property is written with`},
		{name: "one key for two", edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
			tools.Keys.Reference = tools.Keys.Scalar
			return nil
		}, want: `the scalar key and the reference key are both "x-superschematic-scalar"`},
		{name: "the sort key as the search key", edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
			tools.Keys.Sort = tools.Keys.Search
			return nil
		}, want: `the search key and the sort key are both "x-superschematic-search"`},
		{name: "duplicate key", edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
			tools.Keys.Parameters = []apigen.ToolKeyValue{{Key: "x-v", Value: 1}, {Key: "x-v", Value: 2}}
			return nil
		}, want: `tool parameter key "x-v" is listed twice`},
		{name: "value not JSON", edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
			tools.Keys.Parameters = []apigen.ToolKeyValue{{Key: "x-v", Value: func() {}}}
			return nil
		}, want: `tool parameter key "x-v": value does not encode as JSON`},
		{name: "collision after the hook", edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
			for _, tool := range tools.Tools {
				if tool.MCP != nil && !tool.MCP.Hidden {
					tool.MCP.Handle = "same"
				}
			}
			return nil
		}, want: `apigen: MCP handle collision: "same"`},
		{name: "policy value after the hook", edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
			for _, tool := range tools.Tools {
				if tool.MCP != nil && !tool.MCP.Hidden {
					tool.MCP.Invocation.Value = "always"
				}
			}
			return nil
		}, want: `apigen: visible @mcp tool order.listOrders after the tool hooks ran: invocationPolicy "always" is not one of "auto", "ask"`},
		{name: "policy dropped by the hook", edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
			for _, tool := range tools.Tools {
				if tool.MCP != nil && !tool.MCP.Hidden {
					tool.MCP.Invocation = ir.MCPInvocation{}
				}
			}
			return nil
		}, want: "apigen: visible @mcp tool order.listOrders has no invocationPolicy after the tool hooks ran"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := generateMCPWithHooks(t, apigen.ToolHook{Name: "vendor", Edit: test.edit})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("err = %v, want %q", err, test.want)
			}
		})
	}
}

// TestToolPropertyKeysAreNoJSONSchemaKeyword: a hook may not rename the
// scalar, reference, search or sort key to a keyword JSON Schema reads on
// a property, an annotation, an identity or a rule among them, where a
// vendor value would be read as JSON Schema's own.
func TestToolPropertyKeysAreNoJSONSchemaKeyword(t *testing.T) {
	keys := []struct {
		name string
		set  func(*apigen.ToolKeys, string)
	}{
		{"scalar", func(k *apigen.ToolKeys, key string) { k.Scalar = key }},
		{"reference", func(k *apigen.ToolKeys, key string) { k.Reference = key }},
		{"search", func(k *apigen.ToolKeys, key string) { k.Search = key }},
		{"sort", func(k *apigen.ToolKeys, key string) { k.Sort = key }},
	}
	for i, keyword := range []string{"default", "const", "title", "examples", "deprecated", "readOnly", "writeOnly", "$id", "$schema", "not", "if", "then", "else"} {
		key := keys[i%len(keys)]
		t.Run(key.name+" "+keyword, func(t *testing.T) {
			_, err := generateMCPWithHooks(t, apigen.ToolHook{Name: "vendor", Edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
				key.set(&tools.Keys, keyword)
				return nil
			}})
			want := fmt.Sprintf("the %s key %q is a JSON Schema keyword a tool argument's property is written with", key.name, keyword)
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("err = %v, want %q", err, want)
			}
		})
	}
}

// TestToolTypeFieldsCarryShapeAndBounds: TypeFields holds every type a tool
// schema expands, with each field's map shape and Validate<> bounds, and
// every schema scalar carries its canonical name.
func TestToolTypeFieldsCarryShapeAndBounds(t *testing.T) {
	output, err := generateMCPWithHooks(t)
	if err != nil {
		t.Fatal(err)
	}
	address, ok := output.TypeFields["Address"]
	if !ok || len(address) != 3 || address[2].Name != "postalCode" || address[2].Required {
		t.Fatalf("TypeFields[Address] = %+v", address)
	}
	for _, field := range output.TypeFields["ReturnRequest"] {
		if field.Name == "labels" && !field.IsMap {
			t.Fatalf("ReturnRequest.labels is not a map: %+v", field)
		}
		if field.Name == "reason" && (field.ValidateMinLength == nil || *field.ValidateMinLength != 1) {
			t.Fatalf("ReturnRequest.reason lost its bounds: %+v", field)
		}
	}
	if output.Scalars["Identity.UUID"].CanonicalName != "Identity.UUID" || output.Scalars["string"].CanonicalName != "" {
		t.Fatalf("scalar canonical names = %q, %q", output.Scalars["Identity.UUID"].CanonicalName, output.Scalars["string"].CanonicalName)
	}
}

// TestToolHookMayChangeAPolicyValue: a hook may move a tool to another value
// of the build's policy.
func TestToolHookMayChangeAPolicyValue(t *testing.T) {
	askAll := apigen.ToolHook{Name: "askAll", Edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
		for _, tool := range tools.Tools {
			if tool.MCP != nil && !tool.MCP.Hidden {
				tool.MCP.Invocation.Value = apigen.ToolInvocationAsk
			}
		}
		return nil
	}}
	output, err := generateMCPWithHooks(t, askAll)
	if err != nil {
		t.Fatal(err)
	}
	if got := endpointNamed(t, output, "getOrder").MCP.Invocation.Value; got != "ask" {
		t.Fatalf("getOrder policy = %q, want ask", got)
	}
}

func TestInvalidToolInvocationOption(t *testing.T) {
	_, err := apigen.Generate(loadMCPFixture(t), apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     "fixture-mcp",
		ToolInvocation: apigen.ToolInvocationPolicy{Key: "review", Values: []string{"a"}, Default: "b"},
	})
	if want := `apigen: invocation policy review default "b" is not one of "a"`; err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

// ToolName names a tool by its namespace and the operation's name as the
// TypeScript SDK names its method, root without a namespace.
func TestToolName(t *testing.T) {
	for _, tc := range []struct{ namespace, operation, want string }{
		{"catalog", "listItems", "catalog.listItems"},
		{"catalog", "list_items", "catalog.listItems"},
		{"catalog", "ListItems", "catalog.listItems"},
		{"order-lines", "get_line", "order-lines.getLine"},
		{"", "ping", "root.ping"},
	} {
		if got := apigen.ToolName(tc.namespace, tc.operation); got != tc.want {
			t.Errorf("ToolName(%q, %q) = %q, want %q", tc.namespace, tc.operation, got, tc.want)
		}
	}
}

func TestParamDescriptionsPropagatePurposeCommentAndSourceTable(t *testing.T) {
	db := &ir.Schema{
		Name: "household-db",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"Entry": {
				Name: "Entry",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", Key: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
					{Name: "amountCents", Purpose: "Signed minor units (negative = outflow).", Comment: "Fallback comment.", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true},
					{Name: "memo", Comment: "Short household note.", TypeRef: ir.TypeRef{Name: "string"}},
					{Name: "account", Purpose: "Account that owns the entry.", TypeRef: ir.TypeRef{Name: "Account"}, Relation: &ir.RelationDef{Type: "Account", Field: "accountId"}},
				},
			},
		},
	}
	api := &ir.Schema{
		Name: "household-api",
		Kind: ir.SchemaKindAPI,
		Scalars: map[string]*ir.ScalarDef{
			"Identity.UUID": {Name: "Identity.UUID", TypeMappings: map[string]string{"go": "string", "json_schema": "string"}},
			"Generic.Int64": {Name: "Generic.Int64", TypeMappings: map[string]string{"go": "int64", "json_schema": "integer"}},
		},
		Types: map[string]*ir.TypeDef{
			"CreateEntryInput": {
				Name:   "CreateEntryInput",
				Role:   ir.RoleAPIInput,
				Source: &ir.SourceRef{Target: "household-db.Entry"},
				Fields: []*ir.FieldDef{
					{Name: "amountCents", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true},
					{Name: "memo", TypeRef: ir.TypeRef{Name: "string"}},
					{Name: "accountId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
					{Name: "override", Purpose: "Explicit @purpose wins.", Comment: "Explicit comment.", TypeRef: ir.TypeRef{Name: "string"}},
					{Name: "commentOnly", Comment: "Explicit comment only.", TypeRef: ir.TypeRef{Name: "string"}},
				},
			},
			"EntryView": {
				Name: "EntryView",
				Role: ir.RoleAPIView,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
				},
			},
		},
		OperationSets: []*ir.OperationSet{
			{
				Name: "Entries",
				Operations: []*ir.FieldDef{
					{
						Name:       "createEntry",
						HTTPMethod: "POST",
						RestPath:   "accounts/{accountId}/entries",
						TypeRef:    ir.TypeRef{Name: "EntryView"},
						Required:   true,
						Arguments: []*ir.ArgumentDef{
							{Name: "accountId", Comment: "Target account path key.", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
							{Name: "dryRun", Comment: "Validate without saving.", IsQuery: true, TypeRef: ir.TypeRef{Name: "boolean"}},
							{Name: "input", TypeRef: ir.TypeRef{Name: "CreateEntryInput"}, Required: true},
						},
					},
				},
			},
		},
	}

	output, err := apigen.Generate(api, apigen.Options{
		Provider:     sessionauth.Provider{},
		SchemaName:   "household-api",
		Dependencies: map[string]*ir.Schema{"household-db": db},
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	ep := endpointNamed(t, output, "createEntry")
	if len(ep.PathParams) != 1 || ep.PathParams[0].Description != "Target account path key." {
		t.Errorf("PathParams = %+v", ep.PathParams)
	}
	if len(ep.QueryParams) != 1 || ep.QueryParams[0].Description != "Validate without saving." {
		t.Errorf("QueryParams = %+v", ep.QueryParams)
	}
	got := map[string]string{}
	for _, f := range ep.InputTypeFields {
		got[f.Name] = f.Description
	}
	want := map[string]string{
		"amountCents": "Signed minor units (negative = outflow).",
		"memo":        "Short household note.",
		"accountId":   "Account that owns the entry.",
		"override":    "Explicit @purpose wins.",
		"commentOnly": "Explicit comment only.",
	}
	for name, expected := range want {
		if got[name] != expected {
			t.Errorf("field %s description = %q, want %q", name, got[name], expected)
		}
	}
}

func TestToolKeysForNamingAndHookPrecedence(t *testing.T) {
	if got := apigen.ToolKeysForNaming(naming.Naming{}); !reflect.DeepEqual(got, apigen.DefaultToolKeys()) {
		t.Fatalf("ToolKeysForNaming(zero) = %+v, want DefaultToolKeys %+v", got, apigen.DefaultToolKeys())
	}
	names := naming.Naming{VendorExtensionPrefix: "x-acme"}
	wantAcme := apigen.ToolKeys{
		Scalar:    "x-acme-scalar",
		Reference: "x-acme-reference",
		Search:    "x-acme-search",
		Sort:      "x-acme-sort",
		Guidance:  apigen.DefaultToolGuidanceKey,
	}
	if got := apigen.ToolKeysForNaming(names); !reflect.DeepEqual(got, wantAcme) {
		t.Fatalf("ToolKeysForNaming(x-acme) = %+v, want %+v", got, wantAcme)
	}

	seeded, err := apigen.Generate(loadMCPFixture(t), apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  "fixture-mcp",
		ModulePath:  "example.com/schemas/api/fixture-mcp",
		TypesModule: "example.com/schemas/types/go/fixture-mcp",
		Naming:      names,
	})
	if err != nil {
		t.Fatalf("generate with prefix: %v", err)
	}
	if !reflect.DeepEqual(seeded.ToolKeys, wantAcme) {
		t.Fatalf("ToolKeys with x-acme = %+v, want %+v", seeded.ToolKeys, wantAcme)
	}

	hooked, err := apigen.Generate(loadMCPFixture(t), apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  "fixture-mcp",
		ModulePath:  "example.com/schemas/api/fixture-mcp",
		TypesModule: "example.com/schemas/types/go/fixture-mcp",
		Naming:      names,
		ToolHooks: []apigen.ToolHook{{
			Name: "override",
			Edit: func(_ *ir.Schema, tools *apigen.ToolSet) error {
				if tools.Keys.Scalar != "x-acme-scalar" || tools.Keys.Reference != "x-acme-reference" {
					return fmt.Errorf("hook did not see naming-seeded keys: %+v", tools.Keys)
				}
				tools.Keys.Scalar = "x-custom-scalar"
				tools.Keys.Guidance = "acme/operation-guidance"
				return nil
			},
		}},
	})
	if err != nil {
		t.Fatalf("generate with prefix and hook: %v", err)
	}
	wantHooked := wantAcme
	wantHooked.Scalar = "x-custom-scalar"
	wantHooked.Guidance = "acme/operation-guidance"
	if !reflect.DeepEqual(hooked.ToolKeys, wantHooked) {
		t.Fatalf("ToolKeys after hook = %+v, want %+v", hooked.ToolKeys, wantHooked)
	}
}
