package codegen

import (
	"reflect"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestTypeDependencies(t *testing.T) {
	db := &ir.Schema{
		Name:    "shop-db",
		Kind:    ir.SchemaKindDB,
		Scalars: map[string]*ir.ScalarDef{"Identity.UUID": {Name: "Identity.UUID"}},
		Enums:   map[string]*ir.EnumDef{"OrderStatus": {Name: "OrderStatus"}},
		Types: map[string]*ir.TypeDef{
			"Order":     {Name: "Order", Role: ir.RoleDBTable},
			"Auditable": {Name: "Auditable", Role: ir.RoleTrait, IsTrait: true},
		},
	}
	common := &ir.Schema{
		Name:    "shop-common",
		Kind:    ir.SchemaKindGeneral,
		Scalars: map[string]*ir.ScalarDef{"Money.Cents": {Name: "Money.Cents"}},
		Enums:   map[string]*ir.EnumDef{"Currency": {Name: "Currency"}},
	}
	scalarsOnly := &ir.Schema{
		Name:    "shop-scalars",
		Kind:    ir.SchemaKindGeneral,
		Scalars: map[string]*ir.ScalarDef{"Geo.Point": {Name: "Geo.Point"}},
	}
	deps := map[string]*ir.Schema{"shop-db": db, "shop-common": common, "shop-scalars": scalarsOnly}

	cases := []struct {
		name    string
		schema  *ir.Schema
		want    []string
		comment string
	}{
		{
			name: "a DB enum and a General type",
			schema: &ir.Schema{Imports: []ir.Import{
				{Package: "@schemas/shop-db", Types: []string{"OrderStatus"}},
				{Package: "@schemas/shop-common", Types: []string{"Currency"}},
			}},
			want: []string{"shop-common", "shop-db"},
		},
		{
			name:   "a DB table",
			schema: &ir.Schema{Imports: []ir.Import{{Package: "@schemas/shop-db", Types: []string{"Order"}}}},
			want:   []string{"shop-db"},
		},
		{
			name:    "a DB scalar and a DB trait import nothing",
			schema:  &ir.Schema{Imports: []ir.Import{{Package: "@schemas/shop-db", Types: []string{"Identity.UUID", "Auditable"}}}},
			comment: "a DB dependency contributes only the named symbols",
		},
		{
			name:    "a General scalar brings the dependency's catalog",
			schema:  &ir.Schema{Imports: []ir.Import{{Package: "@schemas/shop-common", Types: []string{"Money.Cents"}}}},
			want:    []string{"shop-common"},
			comment: "the Currency enum is re-exported",
		},
		{
			name:   "a dependency with only scalars",
			schema: &ir.Schema{Imports: []ir.Import{{Package: "@schemas/shop-scalars", Types: []string{"Geo.Point"}}}},
		},
		{
			name: "a local definition shadows the imported one",
			schema: &ir.Schema{
				Enums:   map[string]*ir.EnumDef{"OrderStatus": {Name: "OrderStatus"}},
				Imports: []ir.Import{{Package: "@schemas/shop-db", Types: []string{"OrderStatus"}}},
			},
		},
		{
			name:    "an import of a service that is not loaded",
			schema:  &ir.Schema{Imports: []ir.Import{{Package: "@schemas/shop-missing", Types: []string{"Thing"}}}},
			comment: "left to the generators, which fail on it",
		},
		{
			name:   "no imports",
			schema: &ir.Schema{},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := TypeDependencies(tc.schema, deps)
			if len(got) == 0 && len(tc.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("TypeDependencies = %v, want %v (%s)", got, tc.want, tc.comment)
			}
		})
	}
}

// TestClassifyImports: every import is kept, sorted by package, with the
// symbols a type generator aliases: a DB dependency's named ones, another
// kind's whole catalog, without scalars, traits, a type skipType reports,
// a symbol a local definition shadows, or one an earlier import brought in.
func TestClassifyImports(t *testing.T) {
	db := &ir.Schema{
		Name:    "shop-db",
		Kind:    ir.SchemaKindDB,
		Scalars: map[string]*ir.ScalarDef{"Identity.UUID": {Name: "Identity.UUID"}},
		Enums:   map[string]*ir.EnumDef{"OrderStatus": {Name: "OrderStatus"}, "Unnamed": {Name: "Unnamed"}},
		Types: map[string]*ir.TypeDef{
			"Order":     {Name: "Order", Role: ir.RoleDBTable},
			"OrderRow":  {Name: "OrderRow", Role: ir.RoleProjection},
			"Auditable": {Name: "Auditable", Role: ir.RoleTrait, IsTrait: true},
			"Cart":      {Name: "Cart", Role: ir.RoleDBTable},
		},
	}
	common := &ir.Schema{
		Name:    "shop-common",
		Kind:    ir.SchemaKindGeneral,
		Scalars: map[string]*ir.ScalarDef{"Money.Cents": {Name: "Money.Cents"}},
		Enums:   map[string]*ir.EnumDef{"Currency": {Name: "Currency"}, "OrderStatus": {Name: "OrderStatus"}},
		Unions:  map[string]*ir.UnionDef{"Payment": {Name: "Payment"}},
	}
	empty := &ir.Schema{Name: "shop-empty", Kind: ir.SchemaKindGeneral}
	deps := map[string]*ir.Schema{"shop-db": db, "shop-common": common, "shop-empty": empty}
	schema := &ir.Schema{
		Name:  "shop-api",
		Kind:  ir.SchemaKindAPI,
		Types: map[string]*ir.TypeDef{"Cart": {Name: "Cart", Role: ir.RoleEmbeddedStruct}},
		Imports: []ir.Import{
			{Package: "@schemas/shop-empty"},
			{Package: "@schemas/shop-db", Types: []string{"Order", "OrderStatus", "OrderRow", "Auditable", "Cart", "Identity.UUID"}},
			{Package: "@schemas/shop-common"},
		},
	}
	got, err := ClassifyImports("gen", schema, deps, func(td *ir.TypeDef) bool { return td.Role == ir.RoleProjection })
	if err != nil {
		t.Fatal(err)
	}
	summary := map[string][]string{}
	var order []string
	for _, dep := range got {
		order = append(order, dep.Name)
		names := []string{}
		for _, s := range dep.Symbols {
			kinds := 0
			for _, set := range []bool{s.Enum != nil, s.Union != nil, s.Type != nil} {
				if set {
					kinds++
				}
			}
			if kinds != 1 {
				t.Errorf("%s.%s: %d kinds set", dep.Name, s.Name, kinds)
			}
			names = append(names, s.Name)
		}
		summary[dep.Name] = names
	}
	if want := []string{"shop-common", "shop-db", "shop-empty"}; !reflect.DeepEqual(order, want) {
		t.Errorf("imports in order %v, want %v", order, want)
	}
	want := map[string][]string{
		"shop-common": {"Currency", "OrderStatus", "Payment"},
		"shop-db":     {"Order"},
		"shop-empty":  {},
	}
	if !reflect.DeepEqual(summary, want) {
		t.Errorf("symbols %v, want %v", summary, want)
	}

	if _, err := ClassifyImports("gen", schema, map[string]*ir.Schema{"shop-db": db}, nil); err == nil || err.Error() != `gen: dependency schema "shop-common" (package "@schemas/shop-common") not loaded` {
		t.Errorf("missing dependency: %v", err)
	}
	missing := &ir.Schema{Name: "shop-api", Imports: []ir.Import{{Package: "@schemas/shop-db", Types: []string{"Nope"}}}}
	if _, err := ClassifyImports("gen", missing, deps, nil); err == nil || err.Error() != `gen: imported symbol "Nope" not found in dependency schema "shop-db"` {
		t.Errorf("missing symbol: %v", err)
	}
}
