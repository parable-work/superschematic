package tswriter

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemafile"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

func testExtensionRegistry(t *testing.T) *registry.Registry {
	t.Helper()
	reg := registry.New(naming.Default())
	noop := func(registry.Node, []any, registry.Site) error { return nil }
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(reg.RegisterKind(registry.KindSpec{
		Name:       "Catalog",
		Extension:  "acme",
		StructRole: ir.RoleEmbeddedStruct,
	}))
	for _, spec := range []registry.DecoratorSpec{
		{Name: "tagged", Extension: "acme", Packages: []string{"@acme/schematic"}, Target: registry.TargetType, Apply: noop},
		{Name: "meta", Extension: "acme", Packages: []string{"@acme/schematic"}, Target: registry.TargetType, Args: json.RawMessage(`{"type":"object"}`), Apply: noop},
		{Name: "pairsWith", Extension: "acme", Packages: []string{"@acme/schematic"}, Target: registry.TargetType, Args: registry.ClassRefSchema, Apply: noop},
		{Name: "shelf", Extension: "acme", Packages: []string{"@acme/schematic"}, Target: registry.TargetField, Kinds: []string{"Catalog"}, Args: json.RawMessage(`{"type":"object"}`), Apply: noop},
		{Name: "feedKey", Extension: "acme", Packages: []string{"@acme/schematic"}, Target: registry.TargetField, Apply: noop},
		{Name: "linkedTo", Extension: "acme", Packages: []string{"@acme/schematic"}, Target: registry.TargetField, Args: registry.ClassRefSchema, Apply: noop},
		{Name: "audited", Extension: "acme", Packages: []string{"@acme/schematic"}, Target: registry.TargetOperationSet, Apply: noop},
		{Name: "audited", Extension: "acme", Packages: []string{"@acme/schematic"}, Target: registry.TargetOperation, Apply: noop},
		{Name: "quota", Extension: "acme", Packages: []string{"@acme/schematic"}, Target: registry.TargetOperationSet, Args: json.RawMessage(`{"type":"object"}`), Apply: noop},
		{Name: "trace", Extension: "acme", Packages: []string{"@acme/schematic"}, Target: registry.TargetOperation, Args: json.RawMessage(`{"type":"object"}`), Apply: noop},
		// Collision test decorators:
		// 1. "unique" collides with core @unique from @superschematic/db (TargetField).
		{Name: "unique", Extension: "acme", Packages: []string{"@acme/schematic"}, Target: registry.TargetType, Apply: noop},
		// 2. "Product" collides with a local class named Product.
		{Name: "Product", Extension: "acme", Packages: []string{"@acme/schematic"}, Target: registry.TargetType, Apply: noop},
		// 3. "badge" registered by two different extensions/packages on different targets.
		{Name: "badge", Extension: "alpha", Packages: []string{"@alpha/schematic"}, Target: registry.TargetType, Apply: noop},
		{Name: "badge", Extension: "beta", Packages: []string{"@beta/schematic"}, Target: registry.TargetField, Apply: noop},
	} {
		must(reg.RegisterDecorator(spec))
	}
	return reg
}

func TestExtensionDecoratorsAllFourTargets(t *testing.T) {
	reg := testExtensionRegistry(t)
	doc := &schemafile.Document{
		Name: "shop-api",
		Kind: ir.SchemaKindAPI,
		Types: map[string]*ir.TypeDef{
			"Item": {
				Name: "Item",
				Role: ir.RoleEmbeddedStruct,
				Extensions: map[string]json.RawMessage{
					"acme": json.RawMessage(`{"tagged":true,"meta":{"region":"eu","tiers":[1,2],"ratio":-3.5,"big":12345678901234567890,"emptyList":[],"emptyObj":{},"note":null,"kebab-key":true}}`),
				},
				Fields: []*ir.FieldDef{
					{
						Name:       "sku",
						TypeRef:    ir.TypeRef{Name: "string"},
						Required:   true,
						Extensions: map[string]json.RawMessage{"acme": json.RawMessage(`{"feedKey":true}`)},
					},
				},
			},
		},
		OperationSets: []*ir.OperationSet{
			{
				Name:       "Items",
				Extensions: map[string]json.RawMessage{"acme": json.RawMessage(`{"audited":true,"quota":{"rpm":60}}`)},
				Operations: []*ir.FieldDef{
					{
						Name:       "getItem",
						TypeRef:    ir.TypeRef{Name: "Item"},
						Required:   true,
						HTTPMethod: "GET",
						RestPath:   "/items",
						Extensions: map[string]json.RawMessage{"acme": json.RawMessage(`{"audited":true,"trace":{"sample":0.25}}`)},
					},
				},
			},
			{
				Name:         "Sessions",
				UserSessions: &ir.UserSessionsConfig{},
				Extensions:   map[string]json.RawMessage{"acme": json.RawMessage(`{"audited":true}`)},
			},
		},
	}

	gotBytes, err := WriteContext(doc, &Context{Registry: reg})
	if err != nil {
		t.Fatalf("WriteContext: %v", err)
	}
	got := string(gotBytes)
	want := `import { audited, feedKey, meta, quota, tagged, trace } from "@acme/schematic";
import { HttpMethod, rest, userSessions } from "@superschematic/api";

@meta({ big: 12345678901234567890, emptyList: [], emptyObj: {}, "kebab-key": true, note: null, ratio: -3.5, region: "eu", tiers: [1, 2] })
@tagged
export abstract class Item {
  @feedKey
  sku: string;
}

@audited
@quota({ rpm: 60 })
export class Items {
  @rest(HttpMethod.GET, "/items")
  @audited
  @trace({ sample: 0.25 })
  getItem(): Item {
    throw new Error("schema declaration only");
  }
}

@userSessions()
@audited
export class Sessions {}
`
	if got != want {
		t.Errorf("generated TS mismatch\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestExtensionDecoratorsOnProjectionAndQuery(t *testing.T) {
	reg := testExtensionRegistry(t)
	doc := &schemafile.Document{
		Name: "shop-db",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"Product": {
				Name:   "Product",
				Role:   ir.RoleDBTable,
				Fields: []*ir.FieldDef{{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Key: true}},
			},
			"ProductParams": {
				Name:   "ProductParams",
				Role:   ir.RoleEmbeddedStruct,
				Fields: []*ir.FieldDef{{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true}},
			},
			"ProductRow": {
				Name:   "ProductRow",
				Role:   ir.RoleEmbeddedStruct,
				Fields: []*ir.FieldDef{{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true}},
			},
			"ProductSummary": {
				Name: "ProductSummary",
				Role: ir.RoleProjection,
				Projection: &ir.ProjectionDef{
					Source:    "Product",
					Name:      "product_summary",
					Migration: "0001_summary",
				},
				Extensions: map[string]json.RawMessage{"acme": json.RawMessage(`{"tagged":true}`)},
				Fields: []*ir.FieldDef{
					{
						Name:          "id",
						TypeRef:       ir.TypeRef{Name: "string"},
						Required:      true,
						ProjectedFrom: "id",
						Extensions:    map[string]json.RawMessage{"acme": json.RawMessage(`{"feedKey":true}`)},
					},
				},
			},
			"FindProduct": {
				Name: "FindProduct",
				Role: ir.RoleQuery,
				Query: &ir.QueryDef{
					Name:   "findProduct",
					Params: "ProductParams",
					Row:    "ProductRow",
					SQL:    "SELECT id FROM products WHERE id = $1",
				},
				Extensions: map[string]json.RawMessage{"acme": json.RawMessage(`{"tagged":true}`)},
			},
		},
	}

	gotBytes, err := WriteContext(doc, &Context{Registry: reg})
	if err != nil {
		t.Fatalf("WriteContext: %v", err)
	}
	got := string(gotBytes)
	for _, want := range []string{
		`import { feedKey, tagged } from "@acme/schematic";`,
		"@projection<Product>({\n  name: \"product_summary\",\n  migration: \"0001_summary\",\n})\n@tagged\nexport abstract class ProductSummary {\n  @column(\"id\")\n  @feedKey\n  id: string;\n}",
		"@query<ProductParams, ProductRow>({\n  sql: \"SELECT id FROM products WHERE id = $1\",\n})\n@tagged\nexport abstract class FindProduct {}",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q\ngot:\n%s", want, got)
		}
	}
}

func TestExtensionDecoratorsClassRefOrderingAndImports(t *testing.T) {
	reg := testExtensionRegistry(t)
	doc := &schemafile.Document{
		Name: "shop",
		Kind: ir.SchemaKindGeneral,
		Imports: []ir.Import{
			{Package: "@schemas/depot", Types: []string{"Warehouse"}},
		},
		Types: map[string]*ir.TypeDef{
			// Alphabetically before ZAccessory and ZFieldTarget to exercise topological sorting.
			"AProduct": {
				Name: "AProduct",
				Role: ir.RoleEmbeddedStruct,
				Extensions: map[string]json.RawMessage{
					"acme": json.RawMessage(`{"pairsWith":{"class":"ZAccessory"},"meta":{"storedIn":[{"class":"Warehouse"}],"sibling":{"class":"SiblingItem"},"self":{"class":"AProduct"},"literal":{"class":"NotARef","extra":1}}}`),
				},
				Fields: []*ir.FieldDef{
					{
						Name:       "ref",
						TypeRef:    ir.TypeRef{Name: "string"},
						Required:   true,
						Extensions: map[string]json.RawMessage{"acme": json.RawMessage(`{"linkedTo":{"class":"ZFieldTarget"}}`)},
					},
				},
			},
			"ZAccessory": {
				Name:   "ZAccessory",
				Role:   ir.RoleEmbeddedStruct,
				Fields: []*ir.FieldDef{{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true}},
			},
			"ZFieldTarget": {
				Name:   "ZFieldTarget",
				Role:   ir.RoleEmbeddedStruct,
				Fields: []*ir.FieldDef{{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true}},
			},
		},
	}

	gotBytes, err := WriteContext(doc, &Context{
		Registry:     reg,
		Base:         "src/product.schema",
		DefLocations: map[string]string{"SiblingItem": "src/sibling.schema"},
	})
	if err != nil {
		t.Fatalf("WriteContext: %v", err)
	}
	got := string(gotBytes)

	for _, want := range []string{
		`import { linkedTo, meta, pairsWith } from "@acme/schematic";`,
		`import { Warehouse } from "@schemas/depot";`,
		`import { SiblingItem } from "./sibling.schema";`,
		`@meta({ literal: { class: "NotARef", extra: 1 }, self: AProduct, sibling: SiblingItem, storedIn: [Warehouse] })`,
		`@pairsWith(ZAccessory)`,
		`@linkedTo(ZFieldTarget)`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q\ngot:\n%s", want, got)
		}
	}
	if strings.Contains(got, `{ class: "ZAccessory" }`) || strings.Contains(got, `{ class: "Warehouse" }`) || strings.Contains(got, `{ class: "SiblingItem" }`) {
		t.Errorf("ClassRef rendered as object literal instead of bare identifier:\n%s", got)
	}

	accPos := strings.Index(got, "export abstract class ZAccessory")
	targetPos := strings.Index(got, "export abstract class ZFieldTarget")
	prodPos := strings.Index(got, "export abstract class AProduct")
	if accPos < 0 || targetPos < 0 || prodPos < 0 || accPos > prodPos || targetPos > prodPos {
		t.Errorf("referenced classes must precede AProduct (ZAccessory=%d, ZFieldTarget=%d, AProduct=%d)\n%s", accPos, targetPos, prodPos, got)
	}
}

func TestExtensionDecoratorsIdentifierCollisions(t *testing.T) {
	reg := testExtensionRegistry(t)
	doc := &schemafile.Document{
		Name: "shop-db",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"Product": {
				Name: "Product",
				Role: ir.RoleDBTable,
				Extensions: map[string]json.RawMessage{
					"acme":  json.RawMessage(`{"unique":true,"Product":true}`),
					"alpha": json.RawMessage(`{"badge":true}`),
				},
				Fields: []*ir.FieldDef{
					{
						Name:       "id",
						TypeRef:    ir.TypeRef{Name: "string"},
						Required:   true,
						Unique:     true,
						Extensions: map[string]json.RawMessage{"beta": json.RawMessage(`{"badge":true}`)},
					},
				},
			},
			"Second": {
				Name: "Second",
				Role: ir.RoleDBTable,
				Extensions: map[string]json.RawMessage{
					"acme": json.RawMessage(`{"unique":true}`),
				},
				Fields: []*ir.FieldDef{
					{
						Name:       "id",
						TypeRef:    ir.TypeRef{Name: "string"},
						Required:   true,
						Unique:     true,
						Extensions: map[string]json.RawMessage{"beta": json.RawMessage(`{"badge":true}`)},
					},
				},
			},
		},
	}

	gotBytes, err := WriteContext(doc, &Context{Registry: reg})
	if err != nil {
		t.Fatalf("WriteContext: %v", err)
	}
	got := string(gotBytes)
	for _, want := range []string{
		`import { Product as acmeProduct, unique as acmeUnique } from "@acme/schematic";`,
		`import { badge } from "@alpha/schematic";`,
		`import { badge as betaBadge } from "@beta/schematic";`,
		`import { unique } from "@superschematic/db";`,
		"@acmeProduct\n@acmeUnique\n@badge\nexport abstract class Product {",
		"  @unique\n  @betaBadge\n  id: string;",
		"@acmeUnique\nexport abstract class Second {",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q\ngot:\n%s", want, got)
		}
	}
	if strings.Contains(got, "acmeUnique2") || strings.Contains(got, "betaBadge2") {
		t.Errorf("repeated aliased decorator should reuse its alias:\n%s", got)
	}
}

func TestExtensionDecoratorsFailClosed(t *testing.T) {
	reg := testExtensionRegistry(t)
	cases := []struct {
		name string
		doc  *schemafile.Document
		ctx  *Context
		want string
	}{
		{
			name: "nil registry on type",
			doc: &schemafile.Document{
				Name: "shop", Kind: ir.SchemaKindGeneral,
				Types: map[string]*ir.TypeDef{
					"Item": {Name: "Item", Role: ir.RoleEmbeddedStruct, Extensions: map[string]json.RawMessage{"acme": json.RawMessage(`{"tagged":true}`)}},
				},
			},
			ctx:  nil,
			want: "type Item: extension data (acme)",
		},
		{
			name: "nil registry on field",
			doc: &schemafile.Document{
				Name: "shop", Kind: ir.SchemaKindGeneral,
				Types: map[string]*ir.TypeDef{
					"Item": {
						Name: "Item", Role: ir.RoleEmbeddedStruct,
						Fields: []*ir.FieldDef{{Name: "sku", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Extensions: map[string]json.RawMessage{"acme": json.RawMessage(`{"feedKey":true}`)}}},
					},
				},
			},
			ctx:  nil,
			want: "Item.sku: extension data (acme)",
		},
		{
			name: "nil registry on operation set",
			doc: &schemafile.Document{
				Name: "shop-api", Kind: ir.SchemaKindAPI,
				OperationSets: []*ir.OperationSet{{Name: "Items", Extensions: map[string]json.RawMessage{"acme": json.RawMessage(`{"audited":true}`)}}},
			},
			ctx:  nil,
			want: "operation set Items: extension data (acme)",
		},
		{
			name: "nil registry on operation",
			doc: &schemafile.Document{
				Name: "shop-api", Kind: ir.SchemaKindAPI,
				OperationSets: []*ir.OperationSet{{
					Name: "Items",
					Operations: []*ir.FieldDef{{
						Name: "list", TypeRef: ir.TypeRef{Name: "string"}, Required: true, HTTPMethod: "GET",
						Extensions: map[string]json.RawMessage{"acme": json.RawMessage(`{"audited":true}`)},
					}},
				}},
			},
			ctx:  nil,
			want: "Items.list: extension data (acme)",
		},
		{
			name: "unknown extension",
			doc: &schemafile.Document{
				Name: "shop", Kind: ir.SchemaKindGeneral,
				Types: map[string]*ir.TypeDef{
					"Item": {Name: "Item", Role: ir.RoleEmbeddedStruct, Extensions: map[string]json.RawMessage{"unknown": json.RawMessage(`{"x":true}`)}},
				},
			},
			ctx:  &Context{Registry: reg},
			want: `extension "unknown" is not registered`,
		},
		{
			name: "unknown decorator on target",
			doc: &schemafile.Document{
				Name: "shop", Kind: "Catalog",
				Types: map[string]*ir.TypeDef{
					"Item": {Name: "Item", Role: ir.RoleEmbeddedStruct, Extensions: map[string]json.RawMessage{"acme": json.RawMessage(`{"shelf":{"aisle":1}}`)}},
				},
			},
			ctx:  &Context{Registry: reg},
			want: `extension "acme" has no decorator "shelf" for a type declaration`,
		},
		{
			name: "decorator disallowed on kind",
			doc: &schemafile.Document{
				Name: "shop-db", Kind: ir.SchemaKindDB,
				Types: map[string]*ir.TypeDef{
					"Item": {
						Name: "Item", Role: ir.RoleDBTable,
						Fields: []*ir.FieldDef{{Name: "sku", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Extensions: map[string]json.RawMessage{"acme": json.RawMessage(`{"shelf":{"aisle":1}}`)}}},
					},
				},
			},
			ctx:  &Context{Registry: reg},
			want: "@shelf is only allowed in Catalog schemas (this service is kind DB)",
		},
		{
			name: "marker decorator not true",
			doc: &schemafile.Document{
				Name: "shop", Kind: ir.SchemaKindGeneral,
				Types: map[string]*ir.TypeDef{
					"Item": {Name: "Item", Role: ir.RoleEmbeddedStruct, Extensions: map[string]json.RawMessage{"acme": json.RawMessage(`{"tagged":false}`)}},
				},
			},
			ctx:  &Context{Registry: reg},
			want: "takes no argument and requires value true",
		},
		{
			name: "marker decorator null",
			doc: &schemafile.Document{
				Name: "shop", Kind: ir.SchemaKindGeneral,
				Types: map[string]*ir.TypeDef{
					"Item": {Name: "Item", Role: ir.RoleEmbeddedStruct, Extensions: map[string]json.RawMessage{"acme": json.RawMessage(`{"tagged":null}`)}},
				},
			},
			ctx:  &Context{Registry: reg},
			want: "takes no argument and requires value true",
		},
		{
			name: "non-object extension slot",
			doc: &schemafile.Document{
				Name: "shop", Kind: ir.SchemaKindGeneral,
				Types: map[string]*ir.TypeDef{
					"Item": {Name: "Item", Role: ir.RoleEmbeddedStruct, Extensions: map[string]json.RawMessage{"acme": json.RawMessage(`null`)}},
				},
			},
			ctx:  &Context{Registry: reg},
			want: "expected a JSON object",
		},
		{
			name: "undeclared ClassRef",
			doc: &schemafile.Document{
				Name: "shop", Kind: ir.SchemaKindGeneral,
				Types: map[string]*ir.TypeDef{
					"Item": {Name: "Item", Role: ir.RoleEmbeddedStruct, Extensions: map[string]json.RawMessage{"acme": json.RawMessage(`{"pairsWith":{"class":"Missing"}}`)}},
				},
			},
			ctx:  &Context{Registry: reg},
			want: `class reference "Missing" is neither declared in this service nor covered by the document's imports`,
		},
		{
			name: "alias type extension refused",
			doc: &schemafile.Document{
				Name: "shop-db", Kind: ir.SchemaKindDB,
				Types: map[string]*ir.TypeDef{
					"Address": {Name: "Address", Role: ir.RoleEmbeddedStruct, Extensions: map[string]json.RawMessage{"acme": json.RawMessage(`{"tagged":true}`)}},
				},
			},
			ctx:  &Context{Registry: reg},
			want: "embedded structs in a DB schema render as type aliases and cannot carry heritage or decorators",
		},
		{
			name: "alias field extension refused",
			doc: &schemafile.Document{
				Name: "shop-db", Kind: ir.SchemaKindDB,
				Types: map[string]*ir.TypeDef{
					"Address": {
						Name: "Address", Role: ir.RoleEmbeddedStruct,
						Fields: []*ir.FieldDef{{Name: "city", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Extensions: map[string]json.RawMessage{"acme": json.RawMessage(`{"feedKey":true}`)}}},
					},
				},
			},
			ctx:  &Context{Registry: reg},
			want: "only a name, type, optionality, and comment are expressible on this field surface",
		},
		{
			name: "schema-level extensions refused",
			doc: &schemafile.Document{
				Name: "shop", Kind: ir.SchemaKindGeneral,
				Extensions: map[string]json.RawMessage{"acme": json.RawMessage(`{"catalog":true}`)},
			},
			ctx:  &Context{Registry: reg},
			want: "schema-level extension data and documents have no TypeScript form",
		},
		{
			name: "schema-level documents refused",
			doc: &schemafile.Document{
				Name: "shop", Kind: ir.SchemaKindGeneral,
				Documents: map[string]json.RawMessage{"catalogConfig": json.RawMessage(`{"shelves":3}`)},
			},
			ctx:  &Context{Registry: reg},
			want: "schema-level extension data and documents have no TypeScript form",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := WriteContext(tc.doc, tc.ctx)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want it to contain %q", err.Error(), tc.want)
			}
		})
	}
}
