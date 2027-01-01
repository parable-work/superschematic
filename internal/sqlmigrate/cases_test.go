package sqlmigrate

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/access"
	"github.com/parable-work/superschematic/internal/loader/behaviorfields"
	"github.com/parable-work/superschematic/internal/loader/mcpevents"
	"github.com/parable-work/superschematic/internal/loader/notifications"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// The plan cases: pairs of a previous and a new version of a schema, one
// change each. The previous version is a service directory as it loads,
// optionally changed by before; the new version is the same directory
// changed by after. plan_golden_test.go plans each pair and compares the
// plan with its golden copy, hazards_test.go checks their hazard classes,
// and converge_test.go applies them to Postgres.

const (
	// shopDir is the base most cases change.
	shopDir = "testdata/services/shop"
	// sqlgenFixtures holds the services sqlgen's goldens are built from.
	sqlgenFixtures = "../loader/tsreader/testdata/services"
)

// implementTimers has Product implement Timers with a deadline that starts
// at its create (D103), and adds what the loader adds for it: its
// sub-table, its deadline queue, its change queue, Timers hearing its
// writes, and _version, with their scalars.
func implementTimers(s *ir.Schema) {
	reg := registry.New(naming.Default())
	product := typeNamed(s, "Product")
	product.Behaviors = append(product.Behaviors, ir.BehaviorRef{Name: "Timers", Implements: true,
		Config: []byte(`{"deadlines":{"restock":{"afterMs":86400000,"start":{"create":true}}}}`)})
	if _, err := behaviorfields.Expand(s, reg); err != nil {
		panic(err)
	}
	if err := loader.HydrateScalars(s, reg.Scalars()); err != nil {
		panic(err)
	}
}

// implementSchedules has Product implement Schedules (D104), and adds what
// the loader adds for it: its sub-table, its deadline queue, its change
// queue and trigger, its event queue, and _version, with their scalars.
func implementSchedules(s *ir.Schema) {
	reg := registry.New(naming.Default())
	product := typeNamed(s, "Product")
	product.Behaviors = append(product.Behaviors, ir.BehaviorRef{Name: "Schedules", Implements: true,
		Config: []byte(`{"max":2,"kinds":["every"],"outcomes":["done"]}`)})
	if _, err := behaviorfields.Expand(s, reg); err != nil {
		panic(err)
	}
	if err := loader.HydrateScalars(s, reg.Scalars()); err != nil {
		panic(err)
	}
}

// productPhase gives Product a Workflow on its field phase and, with
// reactions, has it implement Reactions too, which hears its writes
// (D103), and adds what the loader adds for them: the owned columns,
// _version and, with reactions, the change queue the change trigger
// writes.
func productPhase(reactions bool) func(*ir.Schema) {
	return func(s *ir.Schema) {
		reg := registry.New(naming.Default())
		product := typeNamed(s, "Product")
		if reactions {
			product.Behaviors = append(product.Behaviors, ir.BehaviorRef{Name: "Reactions", Implements: true,
				Config: []byte(`{"rules":[{"then":{"transition":"retired"},"when":{"changes":{"field":"price","to":0}}}]}`)})
		}
		product.Behaviors = append(product.Behaviors, ir.BehaviorRef{Name: "Workflow", Field: "phase",
			Config: []byte(`{"states":["draft","listed","retired"],"transitions":[{"from":"draft","to":"listed"},{"from":"listed","to":"retired"}]}`)})
		if _, err := behaviorfields.Expand(s, reg); err != nil {
			panic(err)
		}
		if err := loader.HydrateScalars(s, reg.Scalars()); err != nil {
			panic(err)
		}
	}
}

// withoutWebhookEndpoints is fixture-webhook-endpoints-db as it loads with
// no endpoints on @mcpEvents("subscriptions") (#821): the events' tables as
// the loader fills them without.
func withoutWebhookEndpoints(s *ir.Schema) {
	for _, td := range s.Types {
		if td.MCPEvents == nil {
			continue
		}
		td.MCPEvents.Endpoints = false
		td.Fields = slices.DeleteFunc(td.Fields, func(fd *ir.FieldDef) bool { return fd.Origin == ir.OriginMCPEvents })
		td.Indexes = slices.DeleteFunc(td.Indexes, func(idx ir.IndexDef) bool { return idx.Origin == ir.OriginMCPEvents })
	}
	mcpevents.Expand(s)
	if err := loader.HydrateScalars(s, registry.New(naming.Default()).Scalars()); err != nil {
		panic(err)
	}
}

// webhookEndpointsRows checks that the subscription seedRows seeds is still
// one, no endpoint and nobody's, once the table keeps endpoints (#821).
var webhookEndpointsRows = extraRows{
	checks: []seedCheck{
		{Name: "the subscription is no endpoint",
			SQL: `SELECT count(*) = 1 FROM "mcp_event_subscription" WHERE NOT "endpoint" AND "owner" IS NULL AND "disabled_at" IS NULL AND "previous_secret" IS NULL`},
	},
}

type planCase struct {
	name string
	// base is the service directory both versions load: shopDir when empty.
	base string
	// fromEmpty plans from an empty database: Diff's nil model.
	fromEmpty bool
	// before changes the previous version; after the new one.
	before, after func(s *ir.Schema)
	renames       []Rename
	readersBefore []Read
	readersAfter  []Read
	// viewOwner is the new version's outputs.sql.viewOwner.
	viewOwner string
	// optsBefore and optsAfter change each version's sqlgen options, as
	// its outputs.sql would: a wake table's schema (#1095), a table's
	// row-rule view (#1097).
	optsBefore, optsAfter func(o *sqlgen.Options)
	// noConverge leaves the case out of the convergence tests, and
	// noSeed applies it to tables with no rows, each with the reason.
	noConverge string
	noSeed     string
	// dialect is the dialect the case plans for: Postgres when empty.
	// noSQLite leaves a Postgres case out of the SQLite cases
	// (sqlitePlanCases), with the reason.
	dialect  Dialect
	noSQLite string
	// sqliteNoSeed is noSeed for the case on SQLite alone, and
	// sqliteNoExpanded leaves its expanded check out of
	// TestConvergenceOnSQLite, each with the reason (forSQLite).
	sqliteNoSeed, sqliteNoExpanded string
	// lists are rows of product a SQLite case seeds with lists in its
	// items column, each with the JSON text it holds after the plan.
	lists listRows
	// rows are more rows a case seeds, such as rows that reference one
	// another or messages that share a key, with the checks they pass
	// after the plan, in each dialect.
	rows extraRows
}

func (pc planCase) dialectOrDefault() Dialect {
	if pc.dialect == "" {
		return Postgres
	}
	return pc.dialect
}

// golden names the case's golden file, without .json: the case's name, and
// <name>.sqlite for SQLite.
func (pc planCase) golden() string {
	if pc.dialectOrDefault() == SQLite {
		return pc.name + ".sqlite"
	}
	return pc.name
}

func (pc planCase) load(t *testing.T, change func(*ir.Schema)) *ir.Schema {
	t.Helper()
	dir := pc.base
	if dir == "" {
		dir = shopDir
	}
	schema, err := loader.LoadService(dir)
	if err != nil {
		t.Fatalf("load %s: %v", dir, err)
	}
	if change != nil {
		change(schema)
	}
	return schema
}

func (pc planCase) service() string {
	if pc.base == "" {
		return "shop-db"
	}
	return filepath.Base(pc.base)
}

// versions loads both versions' schemas and their sqlgen options.
func (pc planCase) versions(t *testing.T) (from, to *ir.Schema, fromOpts, toOpts sqlgen.Options) {
	t.Helper()
	from, to = pc.load(t, pc.before), pc.load(t, pc.after)
	fromOpts = sqlgen.Options{SchemaName: pc.service()}
	toOpts = sqlgen.Options{SchemaName: pc.service(), ViewOwner: pc.viewOwner}
	if pc.optsBefore != nil {
		pc.optsBefore(&fromOpts)
	}
	if pc.optsAfter != nil {
		pc.optsAfter(&toOpts)
	}
	return from, to, fromOpts, toOpts
}

// models builds both versions' models.
func (pc planCase) models(t *testing.T) (from, to *Model) {
	t.Helper()
	fromSchema, toSchema, fromOpts, toOpts := pc.versions(t)
	var err error
	if from, err = BuildModel(fromSchema, fromOpts, pc.dialectOrDefault()); err != nil {
		t.Fatalf("model of the previous version: %v", err)
	}
	if to, err = BuildModel(toSchema, toOpts, pc.dialectOrDefault()); err != nil {
		t.Fatalf("model of the new version: %v", err)
	}
	return from, to
}

func (pc planCase) plan(t *testing.T) *Plan {
	t.Helper()
	from, to := pc.models(t)
	if pc.fromEmpty {
		from = nil
	}
	plan, err := Diff(from, to, Options{Renames: pc.renames, ReadersBefore: pc.readersBefore, ReadersAfter: pc.readersAfter})
	if err != nil {
		t.Fatalf("diff: %v", err)
	}
	return plan
}

// Schema changes the cases make.

// noPgvector is why a vector case is not applied to the convergence
// Postgres, which has no pgvector (D84).
const noPgvector = "the convergence Postgres has no pgvector; TestVectorPlansOnPostgres applies the case"

// addProductEmbedding gives Product an optional vector of dimensions
// numbers and an HNSW index over it by cosine distance (D84).
func addProductEmbedding(s *ir.Schema, dimensions int) {
	s.Scalars[ir.VectorScalarName] = &ir.ScalarDef{Name: ir.VectorScalarName, LanguagePrimitive: ir.LanguageString}
	addField(s, "Product", &ir.FieldDef{Name: "embedding", TypeRef: ir.TypeRef{Name: ir.VectorScalarName}, ValueRules: ir.ValueRules{ValidateDimensions: &dimensions}})
	m, ef := 16, 64
	typeNamed(s, "Product").Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("embedding"), Method: ir.IndexMethodHNSW, Ops: "vector_cosine_ops", M: &m, EFConstruction: &ef}}
}

// addProductHalfvecEmbedding is addProductEmbedding stored as
// halfvec(n) (@halfvec, #662), its HNSW index by the halfvec operator
// class.
func addProductHalfvecEmbedding(s *ir.Schema, dimensions int) {
	addProductEmbedding(s, dimensions)
	fieldNamed(s, "Product", "embedding").Halfvec = true
	typeNamed(s, "Product").Indexes[0].Ops = "halfvec_cosine_ops"
}

// addProductRate gives Product an optional Generic.Decimal of the
// precision and scale, NUMERIC(p,s), or NUMERIC without them (D84).
func addProductRate(s *ir.Schema, precision, scale *int) {
	s.Scalars[ir.DecimalScalarName] = &ir.ScalarDef{Name: ir.DecimalScalarName, LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "NUMERIC"}}
	addField(s, "Product", &ir.FieldDef{Name: "rate", TypeRef: ir.TypeRef{Name: ir.DecimalScalarName}, ValueRules: ir.ValueRules{ValidatePrecision: precision, ValidateScale: scale}})
}

// addProductAttributes gives Product a required Generic.JSON, a scalar
// that holds any JSON value, with the default def, or none when def is
// empty (#1055).
func addProductAttributes(def string) func(*ir.Schema) {
	return func(s *ir.Schema) {
		s.Scalars["Generic.JSON"] = &ir.ScalarDef{Name: "Generic.JSON", LanguagePrimitive: ir.LanguageString,
			TypeMappings: map[string]string{"sql": "JSONB", "json_schema": ir.JSONSchemaAnyType}}
		field := &ir.FieldDef{Name: "attributes", TypeRef: ir.TypeRef{Name: "Generic.JSON"}, Required: true}
		if def != "" {
			field.Default = &def
		}
		addField(s, "Product", field)
	}
}

func typeNamed(s *ir.Schema, name string) *ir.TypeDef {
	td := s.Types[name]
	if td == nil {
		panic("no type " + name)
	}
	return td
}

func fieldNamed(s *ir.Schema, typeName, name string) *ir.FieldDef {
	for _, f := range typeNamed(s, typeName).Fields {
		if f.Name == name {
			return f
		}
	}
	panic("no field " + typeName + "." + name)
}

func addField(s *ir.Schema, typeName string, f *ir.FieldDef) {
	td := typeNamed(s, typeName)
	td.Fields = append(td.Fields, f)
}

func dropField(s *ir.Schema, typeName, name string) {
	td := typeNamed(s, typeName)
	for i, f := range td.Fields {
		if f.Name == name {
			td.Fields = append(td.Fields[:i], td.Fields[i+1:]...)
			return
		}
	}
	panic("no field " + typeName + "." + name)
}

// renameType renames a type and every reference to it.
func renameType(s *ir.Schema, from, to string) {
	td := typeNamed(s, from)
	delete(s.Types, from)
	td.Name = to
	s.Types[to] = td
	for _, other := range s.Types {
		for _, f := range other.Fields {
			if f.TypeRef.Name == from {
				f.TypeRef.Name = to
			}
			if f.Relation != nil && f.Relation.Type == from {
				f.Relation.Type = to
			}
		}
		if p := other.Projection; p != nil {
			if p.Source == from {
				p.Source = to
			}
			for _, j := range p.Joins {
				if j.Type == from {
					j.Type = to
				}
			}
		}
	}
}

func versioned(s *ir.Schema, typeName string, cfg *ir.VersionedConfig) {
	td := typeNamed(s, typeName)
	td.Versioned = true
	td.VersionedConfig = cfg
}

func intPtr(n int) *int { return &n }

var (
	stringRef = ir.TypeRef{Name: "string"}
	int64Ref  = ir.TypeRef{Name: "Generic.Int64"}
	uuidRef   = ir.TypeRef{Name: "Identity.UUID"}
	nameRef   = ir.TypeRef{Name: "Identity.Name"}
)

// planCases are the plan goldens, in the order D27's Testing section lists
// the changes.
var planCases = []planCase{
	{name: "from-empty", fromEmpty: true},

	// Columns.
	{name: "add-column", after: func(s *ir.Schema) {
		addField(s, "Order", &ir.FieldDef{Name: "discount", TypeRef: int64Ref})
	}},
	{name: "add-required-column", after: func(s *ir.Schema) {
		addField(s, "Order", &ir.FieldDef{Name: "channel", TypeRef: stringRef, Required: true})
	}, noSeed: "a required column without a default fails on a table with rows"},
	{name: "add-required-column-with-default", after: func(s *ir.Schema) {
		addField(s, "Order", &ir.FieldDef{Name: "tags", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true})
	}},
	{name: "drop-column", after: func(s *ir.Schema) {
		dropField(s, "Order", "note")
	}, readersAfter: []Read{{Reader: "lagging-api", Via: "OrderView.note", Table: "order", Column: "note"}}},
	{name: "drop-required-column", after: func(s *ir.Schema) {
		dropField(s, "OrderLine", "sku")
	}},
	{name: "rename-column-as-drop-add", after: renameCustomerToBuyer,
		noSeed: "the added buyer_id is required and has no default"},
	{name: "rename-column", after: renameCustomerToBuyer,
		renames:       []Rename{{From: "order.customer_id", To: "order.buyer_id"}},
		readersBefore: []Read{{Reader: "shop-api", Via: "OrderView.customer", Table: "order", Column: "customer_id"}}},
	{name: "rename-unique-column", after: func(s *ir.Schema) {
		fieldNamed(s, "Customer", "email").Name = "contactEmail"
	}, renames: []Rename{{From: "customer.email", To: "customer.contact_email"}}},
	{name: "retype-column", after: func(s *ir.Schema) {
		// The projection reads the column, so it is dropped and created
		// again around the change, and publishes the new type.
		fieldNamed(s, "Order", "code").TypeRef = stringRef
		fieldNamed(s, "OrderSummary", "code").TypeRef = stringRef
	}, readersBefore: []Read{{Reader: "shop-api", Via: "OrderView.code", Table: "order", Column: "code"}}},
	{name: "retype-column-cast", after: func(s *ir.Schema) {
		fieldNamed(s, "Order", "reference").TypeRef = uuidRef
	}},
	{name: "retype-column-narrow", after: func(s *ir.Schema) {
		fieldNamed(s, "OrderLine", "sku").TypeRef = ir.TypeRef{Name: "Contact.PhoneNumber"}
	}},
	// A field whose type is a @jsonField class was a TEXT column before
	// D83 and is JSONB now: the plan casts the text, which fails on text
	// that is not JSON.
	{name: "retype-text-to-jsonb",
		before: func(s *ir.Schema) { addShippingAddress(s, stringRef) },
		after:  func(s *ir.Schema) { addShippingAddress(s, ir.TypeRef{Name: "Address"}) },
		noSeed: "the seeded text is not JSON"},
	{name: "make-column-required", after: func(s *ir.Schema) {
		fieldNamed(s, "Order", "note").Required = true
	}},
	{name: "make-column-optional", after: func(s *ir.Schema) {
		fieldNamed(s, "Order", "total").Required = false
	}},

	// Tables.
	{name: "add-table", after: func(s *ir.Schema) {
		s.Types["Coupon"] = &ir.TypeDef{Name: "Coupon", Role: ir.RoleDBTable, Comment: "A discount code.", Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true, AutoGenerated: true},
			{Name: "code", TypeRef: stringRef, Required: true, Unique: true},
			{Name: "percent", TypeRef: int64Ref, Required: true},
		}}
	}},
	{name: "drop-table", after: func(s *ir.Schema) { delete(s.Types, "Product") }},
	// Two tables that reference each other: Postgres drops the foreign key
	// that closes the cycle first, SQLite drops both in one step.
	{name: "drop-tables-in-cycle", before: addSupplierAndWarehouse},
	{name: "rename-table-as-drop-add", after: func(s *ir.Schema) { renameType(s, "Label", "Tag") }},
	{name: "rename-table", after: func(s *ir.Schema) { renameType(s, "Label", "Tag") },
		renames: []Rename{{From: "label", To: "tag"}}},
	{name: "rename-table-with-dependents", after: func(s *ir.Schema) { renameType(s, "Order", "Purchase") },
		renames:       []Rename{{From: "order", To: "purchase"}},
		readersBefore: []Read{{Reader: "shop-api", Via: "OrderView.total", Table: "order", Column: "total"}}},
	// A changed @table or @column renames the table or the column, with
	// what is named after them, as a --rename would (D85).
	{name: "rename-table-by-override", after: func(s *ir.Schema) { typeNamed(s, "Order").SQLName = "purchaseOrder" },
		readersBefore: []Read{{Reader: "shop-api", Via: "OrderView.total", Table: "order", Column: "total"}}},
	{name: "rename-column-by-override", after: func(s *ir.Schema) {
		fieldNamed(s, "Customer", "email").SQLName = "emailAddress"
		fieldNamed(s, "Order", "customer").SQLName = "customerId"
	}},
	{name: "rename-versioned-table-by-override", noSQLite: "sqlite does not support @versioned",
		before: func(s *ir.Schema) { versioned(s, "Order", nil) },
		after: func(s *ir.Schema) {
			versioned(s, "Order", nil)
			typeNamed(s, "Order").SQLName = "purchaseOrder"
			fieldNamed(s, "Order", "note").SQLName = "orderNote"
		}},
	{name: "rename-versioned-table", noSQLite: "sqlite does not support @versioned",
		before: func(s *ir.Schema) { versioned(s, "Order", &ir.VersionedConfig{RetentionDays: intPtr(30)}) },
		after: func(s *ir.Schema) {
			versioned(s, "Order", &ir.VersionedConfig{RetentionDays: intPtr(30)})
			renameType(s, "Order", "Purchase")
		},
		renames: []Rename{{From: "order", To: "purchase"}}},

	// Indexes and unique fields.
	{name: "add-index", after: func(s *ir.Schema) {
		typeNamed(s, "OrderLine").Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("sku")}}
	}},
	{name: "add-unique-index", after: func(s *ir.Schema) {
		typeNamed(s, "OrderLine").Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("sku"), Unique: true, Name: "sku"}}
	}},
	{name: "drop-index", after: func(s *ir.Schema) { typeNamed(s, "Order").Indexes = nil }},
	{name: "add-unique", after: func(s *ir.Schema) { fieldNamed(s, "Order", "code").Unique = true }},
	{name: "drop-unique", after: func(s *ir.Schema) { fieldNamed(s, "Customer", "email").Unique = false }},

	// Relations and join tables.
	{name: "add-relation", after: func(s *ir.Schema) {
		addField(s, "OrderLine", &ir.FieldDef{Name: "product", TypeRef: ir.TypeRef{Name: "Product"}})
	}},
	{name: "relation-on-existing-column", after: func(s *ir.Schema) {
		fieldNamed(s, "Customer", "referrerId").Relation = &ir.RelationDef{Type: "Customer", OnDelete: "SET NULL"}
	}},
	{name: "change-on-delete", after: func(s *ir.Schema) {
		fieldNamed(s, "Order", "customer").Relation.OnDelete = "CASCADE"
	}},
	// A nullable relation's rows lose the reference, not the row, when the
	// referenced row goes (D83).
	{name: "change-on-delete-to-set-null",
		before: func(s *ir.Schema) { addLineProduct(s, "CASCADE") },
		after:  func(s *ir.Schema) { addLineProduct(s, "SET NULL") }},
	// SET DEFAULT restores the foreign key column's DEFAULT on delete (D83).
	{name: "change-on-delete-to-set-default",
		before: func(s *ir.Schema) { addLineProduct(s, "CASCADE") },
		after: func(s *ir.Schema) {
			addLineProduct(s, "SET DEFAULT")
			def := "00000000-0000-4000-8000-000000000001"
			fieldNamed(s, "OrderLine", "product").Default = &def
		}},
	// Links beyond a relation and its onDelete: a plain ID that a foreign key
	// holds, by the target's key or by one of its values, and a pair of fields
	// that hold the same value on both rows (within).
	{name: "hold-plain-id-within",
		before: linkLine(nil),
		after:  linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: inRegion}),
		rows:   lineMovedFromOrder},
	{name: "let-go-of-plain-id-within",
		before: linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: inRegion}),
		after:  linkLine(nil),
		rows:   lineMovedFromOrder},
	{name: "hold-plain-id-without-its-pair",
		before: linkLine(&ir.RelationDef{Type: "Order", OnDelete: "CASCADE", Within: inRegion}),
		after:  linkLine(&ir.RelationDef{Type: "Order", OnDelete: "CASCADE"}),
		rows:   lineMovedFromOrder},
	{name: "change-on-delete-within",
		before: linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: inRegion}),
		after:  linkLine(&ir.RelationDef{Type: "Order", OnDelete: "NO ACTION", Within: inRegion}),
		rows:   lineMovedFromOrder},
	{name: "change-on-delete-within-to-set-null",
		before: linkLine(&ir.RelationDef{Type: "Order", OnDelete: "NO ACTION", Within: inRegion}),
		after:  linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: inRegion}),
		rows:   lineMovedFromOrder},
	{name: "change-the-pair-of-a-link",
		before: linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: inRegion}),
		after:  linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: map[string]string{"sku": "region"}}),
		rows:   lineMovedFromOrder},
	{name: "add-plain-id-within",
		before: linkRegions,
		after:  linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: inRegion})},
	{name: "hold-value-of-a-unique-field",
		before: func(s *ir.Schema) { linkLineToCode(s, nil) },
		after: func(s *ir.Schema) {
			linkLineToCode(s, &ir.RelationDef{Type: "Order", OnDelete: "RESTRICT", Value: "code"})
		}},
	{name: "rename-column-of-a-pair",
		before: linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: inRegion}),
		after: func(s *ir.Schema) {
			linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: map[string]string{"region": "area"}})(s)
			fieldNamed(s, "Order", "region").Name = "area"
		},
		renames: []Rename{{From: "order.region", To: "order.area"}},
		rows:    lineMovedFromOrder},
	// SQLite copies a table to give a column a check, and gives the copy no
	// name that another table's trigger uses: the one that empties a link is
	// the target's, and names the table that holds the link.
	{name: "check-on-a-table-with-a-link-within",
		before: linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: inRegion}),
		after: func(s *ir.Schema) {
			linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: inRegion})(s)
			fieldNamed(s, "OrderLine", "sku").ValidateMaxLength = intPtr(100)
		},
		rows: lineMovedFromOrder},
	{name: "check-on-the-target-of-a-link-within",
		before: linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: inRegion}),
		after: func(s *ir.Schema) {
			linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: inRegion})(s)
			fieldNamed(s, "Order", "note").ValidateMaxLength = intPtr(100)
		},
		rows: lineMovedFromOrder},
	// SQLite follows a rename in the trigger that empties a link, which stays
	// until contract under the name it had. When expand copies one of its
	// tables too, the step creates that trigger again, over the new names.
	{name: "rename-the-table-of-a-link-within",
		before: linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: inRegion}),
		after: func(s *ir.Schema) {
			linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: inRegion})(s)
			fieldNamed(s, "OrderLine", "sku").Required = false
			renameType(s, "OrderLine", "Item")
		},
		renames: []Rename{{From: "order_line", To: "item"}},
		rows:    movedFrom("item", "moved_from", "order")},
	{name: "rename-the-column-of-a-link-within",
		before: linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: inRegion}),
		after: func(s *ir.Schema) {
			linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: inRegion})(s)
			fieldNamed(s, "Order", "placedAt").Required = false
			fieldNamed(s, "OrderLine", "movedFrom").Name = "takenFrom"
		},
		renames: []Rename{{From: "order_line.moved_from", To: "order_line.taken_from"}},
		rows:    movedFrom("order_line", "taken_from", "order")},
	{name: "rename-the-target-of-a-link-and-change-its-pair",
		before: linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: inRegion}),
		after: func(s *ir.Schema) {
			linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: map[string]string{"sku": "region"}})(s)
			fieldNamed(s, "Order", "placedAt").Required = false
			renameType(s, "Order", "Purchase")
		},
		renames: []Rename{{From: "order", To: "purchase"}},
		rows:    movedFrom("order_line", "moved_from", "purchase")},
	{name: "rename-a-table-that-links-to-itself-and-change-its-pair",
		before: linkReferrer("region"),
		after: func(s *ir.Schema) {
			linkReferrer("country")(s)
			fieldNamed(s, "Customer", "name").Required = false
			renameType(s, "Customer", "Client")
		},
		renames: []Rename{{From: "customer", To: "client"}}},
	// Contract drops a link's column in the copy of its table, and copies
	// another table after it: the trigger that emptied the link is gone by then.
	{name: "drop-the-column-of-a-link-within",
		before: func(s *ir.Schema) {
			linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: inRegion})(s)
			addField(s, "Label", &ir.FieldDef{Name: "color", TypeRef: stringRef})
		},
		after: func(s *ir.Schema) {
			linkRegions(s)
			fieldNamed(s, "OrderLine", "sku").ValidateMaxLength = intPtr(100)
			addField(s, "Label", &ir.FieldDef{Name: "color", TypeRef: stringRef, Required: true})
		}},
	// Contract drops the link of a table that goes before the unique constraint
	// or index of the table it names, and the table after it.
	{name: "drop-the-table-of-a-link-within",
		before: linkLine(&ir.RelationDef{Type: "Order", OnDelete: "SET NULL", Within: inRegion}),
		after: func(s *ir.Schema) {
			linkRegions(s)
			dropLines(s)
		}},
	{name: "drop-the-table-of-a-link-by-an-index",
		before: linkLineToIndex(&ir.RelationDef{Type: "Order", OnDelete: "RESTRICT", Value: "code"}),
		after:  dropLines},
	// Expand renames the foreign key with its column, so contract replaces
	// it under its new name.
	{name: "rename-column-and-change-on-delete", after: func(s *ir.Schema) {
		renameCustomerToBuyer(s)
		fieldNamed(s, "Order", "buyer").Relation.OnDelete = "CASCADE"
	}, renames: []Rename{{From: "order.customer_id", To: "order.buyer_id"}}},
	{name: "drop-relation", after: func(s *ir.Schema) {
		dropField(s, "Order", "customer")
		typeNamed(s, "Order").Indexes = nil
		fixSummaryWithoutCustomer(s)
	}},
	{name: "add-join-table", after: func(s *ir.Schema) {
		addField(s, "Product", &ir.FieldDef{Name: "labels", TypeRef: ir.TypeRef{Name: "Label", IsArray: true}, ManyToMany: true})
	}},
	{name: "drop-join-table", after: func(s *ir.Schema) { dropField(s, "Order", "labels") }},

	// @searchField.
	{name: "add-search-field", after: func(s *ir.Schema) { fieldNamed(s, "Customer", "name").SearchField = true }},
	{name: "change-search-fields", after: func(s *ir.Schema) {
		addField(s, "Product", &ir.FieldDef{Name: "blurb", TypeRef: stringRef, SearchField: true})
	}},
	{name: "drop-search-field", after: func(s *ir.Schema) { fieldNamed(s, "Product", "title").SearchField = false }},
	{name: "retype-search-field", after: func(s *ir.Schema) { fieldNamed(s, "Product", "title").TypeRef = stringRef }},
	// A table's first search field is a column the plan adds, whose name
	// sorts after search_text: the column is added first, since
	// search_text reads it.
	{name: "add-search-field-column", after: func(s *ir.Schema) {
		addField(s, "Customer", &ir.FieldDef{Name: "tagline", TypeRef: stringRef, SearchField: true})
	}},
	// A table's only search field is dropped, and its name sorts before
	// search_text: search_text, which reads it, is dropped first.
	{name: "drop-search-field-column", before: func(s *ir.Schema) {
		addField(s, "Customer", &ir.FieldDef{Name: "bio", TypeRef: stringRef, SearchField: true})
	}},

	// @versioned and @optimistic.
	{name: "versioned-on", after: func(s *ir.Schema) { versioned(s, "Order", nil) }},
	{name: "versioned-on-with-exclude", noSQLite: "sqlite does not support @versioned", after: func(s *ir.Schema) {
		versioned(s, "Order", &ir.VersionedConfig{Exclude: []string{"note"}})
	}},
	{name: "versioned-off", noSQLite: "sqlite does not support @versioned", before: func(s *ir.Schema) { versioned(s, "Order", nil) }},
	{name: "versioned-retention", noSQLite: "sqlite does not support @versioned",
		before: func(s *ir.Schema) { versioned(s, "Order", nil) },
		after:  func(s *ir.Schema) { versioned(s, "Order", &ir.VersionedConfig{RetentionDays: intPtr(30)}) }},
	{name: "versioned-retention-change", noSQLite: "sqlite does not support @versioned",
		before: func(s *ir.Schema) { versioned(s, "Order", &ir.VersionedConfig{RetentionDays: intPtr(30)}) },
		after:  func(s *ir.Schema) { versioned(s, "Order", &ir.VersionedConfig{RetentionDays: intPtr(90)}) }},
	{name: "versioned-prune-keep", noSQLite: "sqlite does not support @versioned",
		before: func(s *ir.Schema) { versioned(s, "Order", &ir.VersionedConfig{RetentionDays: intPtr(30)}) },
		after: func(s *ir.Schema) {
			versioned(s, "Order", &ir.VersionedConfig{RetentionDays: intPtr(30), PruneKeepReferencedBy: []*ir.PruneReference{
				{Table: "order_line", KeyColumn: "order_id", VersionColumn: "quantity"},
			}})
		}},
	{name: "versioned-exclude", noSQLite: "sqlite does not support @versioned",
		before: func(s *ir.Schema) { versioned(s, "Order", nil) },
		after:  func(s *ir.Schema) { versioned(s, "Order", &ir.VersionedConfig{Exclude: []string{"note"}}) }},
	{name: "versioned-partitioned-on", noSQLite: "sqlite does not support @versioned", after: func(s *ir.Schema) {
		versioned(s, "Order", &ir.VersionedConfig{PartitionBy: "month"})
	}},
	{name: "versioned-partitioned-retention", noSQLite: "sqlite does not support @versioned",
		before: func(s *ir.Schema) { versioned(s, "Order", &ir.VersionedConfig{PartitionBy: "month"}) },
		after: func(s *ir.Schema) {
			versioned(s, "Order", &ir.VersionedConfig{PartitionBy: "month", RetentionDays: intPtr(30)})
		}},
	{name: "versioned-retype", noSQLite: "sqlite does not support @versioned",
		before: func(s *ir.Schema) { versioned(s, "Order", nil) },
		after: func(s *ir.Schema) {
			versioned(s, "Order", nil)
			fieldNamed(s, "Order", "total").TypeRef = ir.TypeRef{Name: "number"}
			fieldNamed(s, "OrderSummary", "total").TypeRef = ir.TypeRef{Name: "number"}
		}},
	// A table gains a behavior that keeps a sub-table and arms deadlines
	// (D103): the sub-table, the deadline queue and _version.
	{name: "add-behavior-tables", after: implementTimers},
	// A table gains a behavior that hears its writes (D103): its change
	// queue, the queue's D80 indexes, and its change trigger, after the
	// queue's table. An own field it gains replaces the trigger's function
	// in place on Postgres and its triggers on SQLite, whose image holds
	// the field; and the behavior going drops the trigger, its function and
	// the queue.
	{name: "add-change-trigger", before: productPhase(false), after: productPhase(true)},
	{name: "change-change-trigger", before: productPhase(true), after: func(s *ir.Schema) {
		addField(s, "Product", &ir.FieldDef{Name: "note", TypeRef: ir.TypeRef{Name: "string"}})
		productPhase(true)(s)
	}, rows: heardProductWrites},
	{name: "drop-change-trigger", before: productPhase(true), after: productPhase(false)},
	// A table gains a behavior that emits events (D104): its event queue, a
	// keyed queue its D80 indexes come with, beside the sub-table, the
	// deadline queue, the change queue and its trigger; the behavior going
	// drops them.
	{name: "add-event-queue", after: implementSchedules},
	{name: "drop-event-queue", before: implementSchedules},
	{name: "optimistic-on", after: func(s *ir.Schema) { typeNamed(s, "Product").Optimistic = true }},
	{name: "optimistic-off", before: func(s *ir.Schema) { typeNamed(s, "Product").Optimistic = true }},
	{name: "optimistic-to-versioned",
		before: func(s *ir.Schema) { typeNamed(s, "Product").Optimistic = true },
		after:  func(s *ir.Schema) { versioned(s, "Product", nil) }},
	// A table with rows becomes @versioned and gains a trigger with a
	// backfill in one plan: the backfill runs, and each row's history starts
	// with one image of it, at version 1 (seedRows).
	{name: "versioned-on-with-audience",
		before: productLines,
		after: func(s *ir.Schema) {
			audienceLines(nil)(s)
			versioned(s, "Product", nil)
			versioned(s, "OrderLine", nil)
		},
		rows: audienceRows("each line sees what its product does", "effective_audience"), noSQLite: "versioned-on-with-audience-sqlite"},
	{name: "versioned-on-with-enqueue-backfill",
		before: func(s *ir.Schema) { shipQueue(s, shipKey) },
		after: func(s *ir.Schema) {
			shipQueue(s, shipKey)
			enqueueShip(s, []string{"insert", "update"}, "note")
			def := typeNamed(s, "Order").EnqueueOnChange[0]
			def.Backfill, def.When = true, []*ir.EnqueueCondition{{Field: "note", NotNull: true}}
			versioned(s, "Order", nil)
		}, rows: backfilledOrders},
	// The same of a trigger the plan replaces: when changes, and on with it,
	// which replaces the trigger on Postgres too.
	{name: "versioned-on-with-enqueue-when-backfill",
		before: func(s *ir.Schema) {
			shipQueue(s, shipKey)
			enqueueShip(s, []string{"insert"}, "note")
			def := typeNamed(s, "Order").EnqueueOnChange[0]
			def.BackfillOnWhenChange, def.When = true, []*ir.EnqueueCondition{{Field: "note", Equals: "rush"}}
		},
		after: func(s *ir.Schema) {
			shipQueue(s, shipKey)
			enqueueShip(s, []string{"insert", "update"}, "note")
			def := typeNamed(s, "Order").EnqueueOnChange[0]
			def.BackfillOnWhenChange, def.When = true, []*ir.EnqueueCondition{{Field: "note", NotNull: true}}
			versioned(s, "Order", nil)
		}, rows: whenBackfilledOrders},
	{name: "versioned-to-optimistic", noSQLite: "sqlite does not support @versioned",
		before: func(s *ir.Schema) { versioned(s, "Product", nil) },
		after:  func(s *ir.Schema) { typeNamed(s, "Product").Optimistic = true }},

	// Defaults and checks (D83).
	{name: "add-default", after: func(s *ir.Schema) {
		zero := "0"
		fieldNamed(s, "Order", "total").Default = &zero
	}},
	{name: "drop-default", before: func(s *ir.Schema) {
		zero := "0"
		fieldNamed(s, "Order", "total").Default = &zero
	}},
	// A column of any JSON value gains its Default<T, V>, the value V's
	// text parses to (#1055): a database built before the DDL carried it
	// has the column without one.
	{name: "add-json-default", before: addProductAttributes(""), after: addProductAttributes(`{ "tags": [] }`)},
	// A deployment built before D83 held the enum as text with no check.
	{name: "add-enum-check",
		before: func(s *ir.Schema) { addOrderStatus(s, stringRef) },
		after:  func(s *ir.Schema) { addOrderStatus(s, statusRef, "placed", "shipped") }},
	{name: "add-column-with-check", after: func(s *ir.Schema) { addOrderStatus(s, statusRef, "placed", "shipped") }},
	{name: "widen-enum-check",
		before: func(s *ir.Schema) { addOrderStatus(s, statusRef, "placed", "shipped") },
		after:  func(s *ir.Schema) { addOrderStatus(s, statusRef, "placed", "shipped", "cancelled") }},
	{name: "narrow-enum-check",
		before: func(s *ir.Schema) { addOrderStatus(s, statusRef, "placed", "shipped", "cancelled") },
		after:  func(s *ir.Schema) { addOrderStatus(s, statusRef, "placed", "shipped") }},
	{name: "widen-enum-part-check",
		before: func(s *ir.Schema) { addOrderStatusPart(s, "placed") },
		after:  func(s *ir.Schema) { addOrderStatusPart(s, "placed", "shipped") }},
	{name: "narrow-enum-part-check",
		before: func(s *ir.Schema) { addOrderStatusPart(s, "shipped", "placed") },
		after:  func(s *ir.Schema) { addOrderStatusPart(s, "placed") }},
	{name: "change-validate-check",
		before: func(s *ir.Schema) { fieldNamed(s, "Order", "note").ValidateMaxLength = intPtr(100) },
		after:  func(s *ir.Schema) { fieldNamed(s, "Order", "note").ValidateMaxLength = intPtr(50) }},
	{name: "drop-validate-check",
		before: func(s *ir.Schema) { fieldNamed(s, "Order", "note").ValidateMaxLength = intPtr(100) }},
	// A column contract drops takes its check with it.
	{name: "drop-checked-column", before: func(s *ir.Schema) { fieldNamed(s, "Order", "note").ValidateMaxLength = intPtr(100) },
		after: func(s *ir.Schema) { dropField(s, "Order", "note") }},
	// The check of a @check declaration, which reads several columns. SQLite
	// names no other check, and renames none, so it copies a renamed table that
	// has one.
	{name: "declare-check", before: countReturned(""), after: countReturned("quantity")},
	// Between the phases the check takes what either version's takes.
	{name: "change-declared-check", before: countReturned("quantity"), after: func(s *ir.Schema) {
		countReturned("quantity")(s)
		returned := typeNamed(s, "OrderLine").Checks[0].Require.Fields["returned"]
		returned.Lte, returned.Between = nil, []*ir.CheckOperand{{Literal: json.Number("0")}, {Literal: json.Number("8")}}
	}},
	{name: "change-declared-check-to-a-new-column", before: countReturned("quantity"), after: func(s *ir.Schema) {
		dropField(s, "OrderLine", "quantity")
		addField(s, "OrderLine", &ir.FieldDef{Name: "sent", TypeRef: int64Ref})
		countReturned("sent")(s)
	}, noSeed: "a line has no sent until someone fills it, and the new check wants one"},
	{name: "change-declared-check-to-one-of-two-ways", before: countReturned("quantity"), after: func(s *ir.Schema) {
		countReturnedOrSample(s)
		few := []*ir.CheckOperand{{Literal: json.Number("0")}, {Literal: json.Number("8")}}
		typeNamed(s, "OrderLine").Checks[0].Require.AnyOf[1] = &ir.CheckCondition{Fields: map[string]*ir.CheckTest{"returned": {Between: few}}}
	}},
	// One check that takes all that the other one takes stands in both phases.
	{name: "widen-declared-check", before: countReturned("quantity"), after: countReturnedOrSample},
	{name: "narrow-declared-check", before: countReturnedOrSample, after: countReturned("quantity")},
	// A column that either version leaves out may be null in both phases.
	{name: "narrow-declared-check-of-an-optional-column", before: countReturnedOrSample, after: func(s *ir.Schema) {
		countReturned("quantity")(s)
		fieldNamed(s, "OrderLine", "quantity").Required = false
	}},
	// SQLite names no check anew, so its table is copied in both phases.
	{name: "rename-a-table-whose-declared-check-narrows", before: countReturnedOrSample, after: func(s *ir.Schema) {
		countReturned("quantity")(s)
		renameType(s, "OrderLine", "Item")
	}, renames: []Rename{{From: "order_line", To: "item"}}},
	// The old check says nothing of a column's new type, so it goes first.
	{name: "change-declared-check-and-the-type-it-read", before: countReturned("quantity"), after: func(s *ir.Schema) {
		nine := "9"
		fieldNamed(s, "OrderLine", "quantity").TypeRef = stringRef
		addField(s, "OrderLine", &ir.FieldDef{Name: "sent", TypeRef: int64Ref, Required: true, Default: &nine})
		countReturned("sent")(s)
	}},
	{name: "change-the-types-of-a-declared-check", before: allReturned(int64Ref, ir.CheckWhole), after: allReturned(stringRef, ir.CheckText)},
	{name: "require-a-column-of-a-declared-check", before: func(s *ir.Schema) {
		countReturned("quantity")(s)
		fieldNamed(s, "OrderLine", "quantity").Required = false
	}, after: countReturned("quantity")},
	{name: "rename-a-table-with-a-declared-check", before: countReturned("quantity"),
		after: func(s *ir.Schema) {
			countReturned("quantity")(s)
			renameType(s, "OrderLine", "Item")
		},
		renames: []Rename{{From: "order_line", To: "item"}}},
	{name: "rename-a-column-of-a-declared-check", before: countReturned("quantity"),
		after: func(s *ir.Schema) {
			fieldNamed(s, "OrderLine", "quantity").Name = "sent"
			countReturned("sent")(s)
		},
		renames: []Rename{{From: "order_line.quantity", To: "order_line.sent"}}},
	{name: "drop-a-column-with-its-declared-check", before: countReturned("quantity")},
	// Pattern CHECKs render on Postgres (~) and are omitted on SQLite (D83).
	{name: "add-pattern-check",
		after: func(s *ir.Schema) { fieldNamed(s, "Order", "code").ValidatePattern = `^[a-z]+$` }},
	// 1D list length CHECKs render as cardinality() on Postgres and
	// json_array_length() on SQLite (D83).
	{name: "add-list-check",
		before: func(s *ir.Schema) { addOrderTags(s, ir.TypeRef{Name: "string", IsArray: true}, nil, nil) },
		after:  func(s *ir.Schema) { addOrderTags(s, ir.TypeRef{Name: "string", IsArray: true}, intPtr(1), intPtr(5)) }},
	// 1D enum list CHECKs add <@ ARRAY[...]::text[] on Postgres only;
	// widening runs in expand and narrowing in contract (D83).
	{name: "add-enum-list-check",
		before: func(s *ir.Schema) { addOrderTags(s, ir.TypeRef{Name: "string", IsArray: true}, nil, nil) },
		after:  func(s *ir.Schema) { addOrderTagEnum(s, intPtr(1), nil, "placed", "shipped") }},
	{name: "widen-enum-list-check",
		before: func(s *ir.Schema) { addOrderTagEnum(s, intPtr(1), nil, "placed", "shipped") },
		after:  func(s *ir.Schema) { addOrderTagEnum(s, intPtr(1), nil, "placed", "shipped", "cancelled") }},
	{name: "narrow-enum-list-check",
		before: func(s *ir.Schema) { addOrderTagEnum(s, intPtr(1), nil, "placed", "shipped", "cancelled") },
		after:  func(s *ir.Schema) { addOrderTagEnum(s, intPtr(1), nil, "placed", "shipped") }},

	// Richer indexes (D83).
	{name: "add-expression-index", after: func(s *ir.Schema) {
		typeNamed(s, "Customer").Indexes = []ir.IndexDef{{Keys: []ir.IndexKey{{Fields: []string{"email"}, Expression: "lower(email)"}}, Name: "email_lower"}}
	}},
	{name: "add-index-in-transaction", after: func(s *ir.Schema) {
		no := false
		typeNamed(s, "OrderLine").Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("sku"), Concurrently: &no}}
	}},
	{name: "add-partial-brin-index", noSQLite: "sqlite has no BRIN index", after: func(s *ir.Schema) {
		typeNamed(s, "Order").Indexes = append(typeNamed(s, "Order").Indexes,
			ir.IndexDef{Keys: ir.IndexKeys("placedAt"), Method: ir.IndexMethodBRIN, Where: "total > 0"})
	}},
	{name: "add-opclass-index", noSQLite: "sqlite has no operator classes", after: func(s *ir.Schema) {
		typeNamed(s, "Product").Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("title"), Name: "title_trgm", Method: ir.IndexMethodGIN, Ops: "gin_trgm_ops"}}
	}},

	// Keys that say more than a column: one in descending order, an
	// expression beside others, columns kept beside them, and a unique index
	// that holds the deleted rows too.
	{name: "add-descending-index", after: func(s *ir.Schema) {
		addOrderIndex(s, ir.IndexDef{Keys: ir.IndexKeys("customer", "-reference", "-id")})
	}},
	{name: "change-index-direction",
		before: func(s *ir.Schema) {
			typeNamed(s, "Order").Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("customer", "placedAt"), Name: "recent"}}
		},
		after: func(s *ir.Schema) {
			typeNamed(s, "Order").Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("customer", "-placedAt"), Name: "recent"}}
		}},
	{name: "add-expression-key-index", after: func(s *ir.Schema) {
		addOrderIndex(s, ir.IndexDef{Unique: true, Name: "customer_code", Keys: []ir.IndexKey{
			{Field: "customer"}, {Fields: []string{"code"}, Expression: "lower(code)"}, {Fields: []string{"note"}, Expression: "length(note)", Desc: true},
		}})
	}},
	{name: "add-key-operator-class", noSQLite: "sqlite has no operator classes", after: func(s *ir.Schema) {
		addOrderIndex(s, ir.IndexDef{Name: "code_start", Keys: []ir.IndexKey{
			{Field: "customer"}, {Fields: []string{"code"}, Expression: "lower(code)", Ops: "text_pattern_ops"},
		}})
	}},
	{name: "add-include-index", noSQLite: "sqlite keeps no columns beside an index's keys", after: func(s *ir.Schema) {
		addOrderIndex(s, ir.IndexDef{Keys: ir.IndexKeys("customer", "-placedAt"), Include: []string{"code", "total"}})
	}},
	{name: "change-include-index", noSQLite: "sqlite keeps no columns beside an index's keys",
		before: func(s *ir.Schema) {
			addOrderIndex(s, ir.IndexDef{Keys: ir.IndexKeys("placedAt"), Include: []string{"code"}})
		},
		after: func(s *ir.Schema) {
			addOrderIndex(s, ir.IndexDef{Keys: ir.IndexKeys("placedAt"), Include: []string{"code", "total"}})
		}},
	// A column of any JSON value whose type now says a kind, as every column
	// of a list or a map was before its table held it to one. The generated
	// code wrote JSON's null for a list without a value, which the plan's
	// hazard says how to repair, and the case repairs before the plan.
	{name: "json-list-gets-its-kind",
		before: func(s *ir.Schema) { addExtras(s, ir.FieldDef{TypeRef: anyJSON, Required: true}) },
		after:  func(s *ir.Schema) { addExtras(s, ir.FieldDef{TypeRef: jsonList, JsonField: true, Required: true}) },
		rows: extraRows{
			seed:   []string{"UPDATE order_line SET extras = 'null'", jsonNullRepairStatement},
			checks: []seedCheck{{Name: "the JSON null is an empty list", SQL: "SELECT count(*) = 1 FROM order_line WHERE extras = '[]'"}},
		}},
	{name: "json-map-gets-its-kind",
		before: func(s *ir.Schema) { addExtras(s, ir.FieldDef{TypeRef: anyJSON}) },
		after:  func(s *ir.Schema) { addExtras(s, ir.FieldDef{TypeRef: ir.TypeRef{Name: "string", IsMap: true}}) }},
	{name: "json-list-gets-bounds",
		before: func(s *ir.Schema) { addExtras(s, ir.FieldDef{TypeRef: jsonList, JsonField: true, Required: true}) },
		after: func(s *ir.Schema) {
			rules := ir.ValueRules{ValidateListMin: intPtr(1), ValidateListMax: intPtr(5)}
			addExtras(s, ir.FieldDef{TypeRef: jsonList, JsonField: true, Required: true, ValueRules: rules})
		}},
	// Postgres's type JSON keeps the text of a value and compares no two.
	{name: "json-text-gets-its-kind", noSQLite: "sqlite has one type for both",
		before: func(s *ir.Schema) { keepExtrasAsText(s, anyJSON.Name, ir.JSONSchemaAnyType) },
		after:  func(s *ir.Schema) { keepExtrasAsText(s, "Shop.Extras", ir.JSONSchemaObjectType) },
		rows: extraRows{
			seed:   []string{"UPDATE order_line SET extras = 'null'", "UPDATE order_line SET extras = '{}' WHERE extras::text = 'null'"},
			checks: []seedCheck{{Name: "the JSON null is an empty object", SQL: "SELECT count(*) = 1 FROM order_line WHERE extras::text = '{}'"}},
		}},
	{name: "json-list-loses-its-kind",
		before: func(s *ir.Schema) { addExtras(s, ir.FieldDef{TypeRef: jsonList, JsonField: true, Required: true}) },
		after:  func(s *ir.Schema) { addExtras(s, ir.FieldDef{TypeRef: anyJSON, Required: true}) }},
	{name: "add-json-list-with-a-default", after: func(s *ir.Schema) {
		def := `["wrap", "note"]`
		addExtras(s, ir.FieldDef{TypeRef: jsonList, JsonField: true, Required: true, Default: &def})
	}},
	{name: "count-deleted-rows",
		before: func(s *ir.Schema) { uniqueSKU(s, false) },
		after:  func(s *ir.Schema) { uniqueSKU(s, true) }},
	{name: "stop-counting-deleted-rows",
		before: func(s *ir.Schema) { uniqueSKU(s, true) },
		after:  func(s *ir.Schema) { uniqueSKU(s, false) }},
	// The database renames the columns inside an index with the table's, so
	// the plan builds none of these again.
	{name: "rename-indexed-column",
		before: func(s *ir.Schema) { emailIndexes(s, "email", "email") },
		after: func(s *ir.Schema) {
			fieldNamed(s, "Customer", "email").Name = "contactEmail"
			emailIndexes(s, "contactEmail", "contact_email")
		},
		renames: []Rename{{From: "customer.email", To: "customer.contact_email"}}},
	{name: "rename-included-column", noSQLite: "sqlite keeps no columns beside an index's keys",
		before: func(s *ir.Schema) {
			addOrderIndex(s, ir.IndexDef{Keys: ir.IndexKeys("placedAt"), Include: []string{"note"}})
		},
		after: func(s *ir.Schema) {
			fieldNamed(s, "Order", "note").Name = "remark"
			addOrderIndex(s, ir.IndexDef{Keys: ir.IndexKeys("placedAt"), Include: []string{"remark"}})
		},
		renames: []Rename{{From: "order.note", To: "order.remark"}}},

	// Vectors and decimals (D84). The convergence Postgres has no pgvector,
	// so the vector cases are not applied to it; TestVectorPlansOnPostgres
	// applies them to the one pgtest.VectorDatabaseURL names. On SQLite a
	// vector is TEXT that holds its JSON array (#662), held to its
	// dimensions by a CHECK, so a change of dimensions rebuilds the table
	// with the new CHECK, and halfvec, pgvector's storage, changes nothing;
	// those cases converge on SQLite (forSQLite).
	{name: "add-vector-column", noConverge: noPgvector,
		after: func(s *ir.Schema) { addProductEmbedding(s, 3) }},
	{name: "change-vector-dimensions", noConverge: noPgvector, sqliteNoSeed: "a seeded row holds a vector of the new dimensions, which the old CHECK refuses; one of the old dimensions fails the new CHECK, as vector(4) refuses a vector of 3 on Postgres",
		before: func(s *ir.Schema) { addProductEmbedding(s, 3) }, after: func(s *ir.Schema) { addProductEmbedding(s, 4) }},
	// @halfvec (#662): a vector stored at half precision is retyped in
	// place, its HNSW index dropped first and built again with the
	// halfvec operator class; back to vector(n) loses nothing.
	{name: "vector-to-halfvec", noConverge: noPgvector,
		before: func(s *ir.Schema) { addProductEmbedding(s, 3) }, after: func(s *ir.Schema) { addProductHalfvecEmbedding(s, 3) }},
	{name: "halfvec-to-vector", noConverge: noPgvector,
		before: func(s *ir.Schema) { addProductHalfvecEmbedding(s, 3) }, after: func(s *ir.Schema) { addProductEmbedding(s, 3) }},
	// A changed @table and @column on a table's vector rename the table and
	// the column, with the index named after them, and keep every vector: a
	// rename, never the dimension change a vector(3) of another name would
	// look like (D84, D85).
	{name: "rename-vector-column-by-override", noConverge: noPgvector, sqliteNoExpanded: "the expanded model keeps product's FTS5 triggers until contract, which from an empty database name a table the expand renamed; on the database SQLite's RENAME moved them with it",
		before: func(s *ir.Schema) { addProductEmbedding(s, 3) },
		after: func(s *ir.Schema) {
			addProductEmbedding(s, 3)
			typeNamed(s, "Product").SQLName = "catalogItem"
			fieldNamed(s, "Product", "embedding").SQLName = "embeddingVector"
		}},
	{name: "narrow-decimal", noSQLite: "sqlite stores every decimal as NUMERIC",
		before: func(s *ir.Schema) { addProductRate(s, nil, nil) },
		after: func(s *ir.Schema) {
			precision, scale := 6, 2
			addProductRate(s, &precision, &scale)
		}},

	// Raw SQL (D83).
	{name: "add-raw-sql", after: addOrderRawSQL},
	{name: "change-raw-sql", before: addOrderRawSQL, after: func(s *ir.Schema) {
		addOrderRawSQL(s)
		// An index whose definition changes is dropped first: CREATE INDEX
		// IF NOT EXISTS keeps the one it finds.
		typeNamed(s, "Order").RawSQL[1].Up = "DROP INDEX IF EXISTS order_code_lower;\n" +
			"CREATE INDEX IF NOT EXISTS order_code_lower ON \"order\" (lower(code), placed_at)"
	}},
	{name: "drop-raw-sql", before: addOrderRawSQL},
	// With no down, nothing undoes the piece: a step with no SQL says so.
	{name: "drop-raw-sql-without-down", before: func(s *ir.Schema) {
		addOrderRawSQL(s)
		typeNamed(s, "Order").RawSQL[1].Down = ""
	}, noConverge: "a piece with no down leaves what it made, which create.sql of the new version does not make"},
	// SQLite rebuilds order, which drops the index the raw SQL made on it,
	// so the phase ends by running the raw SQL again.
	{name: "raw-sql-after-rebuild", before: addOrderRawSQL, after: func(s *ir.Schema) {
		addOrderRawSQL(s)
		zero := "0"
		fieldNamed(s, "Order", "total").Default = &zero
	}},
	// Retyping a column read by raw SQL takes the dependent pieces (and
	// their After descendants) down before the alteration and recreates them
	// afterward (D83).
	{name: "retype-with-raw-sql", before: addOrderRawSQLChained, after: func(s *ir.Schema) {
		addOrderRawSQLChained(s)
		retypeOrderTotalToNumber(s)
	}},
	// Removing a dependent raw SQL piece while retyping the column it reads
	// takes it down in expand with the alteration and leaves no contract undo.
	{name: "retype-with-raw-sql-removed", before: addOrderRawSQLChained, after: retypeOrderTotalToNumber},

	// A queue's key, and the triggers that enqueue its messages (D80).
	{name: "add-queue-key",
		before: func(s *ir.Schema) { shipQueue(s, &ir.QueueDef{}) },
		after: func(s *ir.Schema) {
			shipQueue(s, &ir.QueueDef{Key: "orderId", OnDuplicate: ir.QueueOnDuplicateReplace, Serialize: true})
		}, rows: waitingTwice},
	{name: "change-queue-key",
		before: func(s *ir.Schema) {
			shipQueue(s, &ir.QueueDef{Key: "orderId", OnDuplicate: ir.QueueOnDuplicateReplace, Serialize: true})
		},
		after: func(s *ir.Schema) { shipQueue(s, &ir.QueueDef{Key: "orderId", Serialize: true}) }},
	{name: "add-enqueue-on-change",
		before: func(s *ir.Schema) { shipQueue(s, shipKey) },
		after:  func(s *ir.Schema) { shipQueue(s, shipKey); enqueueShip(s, []string{"insert", "update"}, "note") }},
	// SQLite copies the queue's table, which the trigger of another table names.
	{name: "change-field-of-a-queue-that-a-trigger-writes",
		before: func(s *ir.Schema) { shipQueue(s, shipKey); enqueueShip(s, []string{"insert", "update"}, "note") },
		after: func(s *ir.Schema) {
			shipQueue(s, shipKey)
			enqueueShip(s, []string{"insert", "update"}, "note")
			fieldNamed(s, "OrderShipped", "orderId").Required = false
		}},
	{name: "change-enqueue-on-change",
		before: func(s *ir.Schema) { shipQueue(s, shipKey); enqueueShip(s, []string{"insert", "update"}, "note") },
		after: func(s *ir.Schema) {
			shipQueue(s, shipKey)
			enqueueShip(s, []string{"insert", "update", "delete"}, "note", "total")
		}},
	{name: "drop-enqueue-on-change",
		before: func(s *ir.Schema) { shipQueue(s, shipKey); enqueueShip(s, []string{"insert", "update"}, "note") },
		after:  func(s *ir.Schema) { shipQueue(s, shipKey) }},
	// An @event's raise (#824): the trigger that puts a raise step on the
	// notifier's dispatch queue, added, replaced and dropped as an
	// @enqueueOnChange's is.
	{name: "add-event-raise",
		before: noticeWork,
		after:  func(s *ir.Schema) { noticeWork(s); raiseOrder(s, "note") }},
	{name: "change-event-raise",
		before: func(s *ir.Schema) { noticeWork(s); raiseOrder(s, "note") },
		after:  func(s *ir.Schema) { noticeWork(s); raiseOrder(s, "note", "total") }},
	{name: "drop-event-raise",
		before: func(s *ir.Schema) { noticeWork(s); raiseOrder(s, "note") },
		after:  noticeWork},
	// backfill: true (D88): the step that creates the trigger enqueues one
	// message for each order that meets when, so the orders with a note
	// wait once each and the one with none does not.
	{name: "add-enqueue-on-change-backfill",
		before: func(s *ir.Schema) { shipQueue(s, shipKey) },
		after: func(s *ir.Schema) {
			shipQueue(s, shipKey)
			enqueueShip(s, []string{"insert", "update"}, "note")
			def := typeNamed(s, "Order").EnqueueOnChange[0]
			def.Backfill, def.When = true, []*ir.EnqueueCondition{{Field: "note", NotNull: true}}
		}, rows: backfilledOrders},
	// A queue keyed by customer that replaces: the backfill leaves one
	// waiting message per customer, however many orders each has.
	{name: "add-enqueue-on-change-backfill-per-key",
		before: customerQueue,
		after: func(s *ir.Schema) {
			customerQueue(s)
			typeNamed(s, "Order").EnqueueOnChange = []*ir.EnqueueOnChange{{
				Queue: "CustomerOrdered", On: []string{"insert"}, Backfill: true,
				Message: map[string]string{"customerId": "customer", "note": "note"},
			}}
		}, rows: backfilledCustomers},
	// Changing when with backfill: true alone does not re-backfill (#667).
	{name: "change-enqueue-on-change-when-no-backfill",
		before: func(s *ir.Schema) {
			shipQueue(s, shipKey)
			enqueueShip(s, []string{"insert", "update"}, "note")
			def := typeNamed(s, "Order").EnqueueOnChange[0]
			def.Backfill, def.When = true, []*ir.EnqueueCondition{{Field: "note", Equals: "rush"}}
		},
		after: func(s *ir.Schema) {
			shipQueue(s, shipKey)
			enqueueShip(s, []string{"insert", "update"}, "note")
			def := typeNamed(s, "Order").EnqueueOnChange[0]
			def.Backfill, def.When = true, []*ir.EnqueueCondition{{Field: "note", NotNull: true}}
		}, rows: unbackfilledOrders},
	// Changing when with backfillOnWhenChange: true backfills atomically with
	// the updated trigger function / trigger (#667).
	{name: "change-enqueue-on-change-when-backfill",
		before: func(s *ir.Schema) {
			shipQueue(s, shipKey)
			enqueueShip(s, []string{"insert", "update"}, "note")
			def := typeNamed(s, "Order").EnqueueOnChange[0]
			def.Backfill, def.BackfillOnWhenChange = true, true
			def.When = []*ir.EnqueueCondition{{Field: "note", Equals: "rush"}}
		},
		after: func(s *ir.Schema) {
			shipQueue(s, shipKey)
			enqueueShip(s, []string{"insert", "update"}, "note")
			def := typeNamed(s, "Order").EnqueueOnChange[0]
			def.Backfill, def.BackfillOnWhenChange = true, true
			def.When = []*ir.EnqueueCondition{{Field: "note", NotNull: true}}
		}, rows: whenBackfilledOrders},
	// An @audience on a table and on one that inherits from it, which the
	// plan resolves before its parent: the cascade's step resolves it again
	// (D156).
	{name: "add-inherited-audience",
		before: productLines,
		after:  audienceLines(nil),
		rows:   audienceRows("each line sees what its product does", "effective_audience"), noSQLite: "add-inherited-audience-sqlite"},
	// The references a page's documents hold (#1348): kept from a plan on,
	// which reads the documents there are; of one more table; and no longer,
	// when the documents go and the references stay.
	{name: "add-document-references", base: richDeriveDir, before: withoutPageReferences},
	{name: "widen-document-references", base: richDeriveDir, before: withoutTopicReferences},
	{name: "drop-document-references", base: richDeriveDir, after: withoutPageDocuments},
	// Levels added to an @audience both tables have: the plan resolves
	// every row's lists, each line's after its product's (#1324).
	{name: "add-audience-levels",
		before: audienceLines(nil),
		after:  audienceLines(ir.AudienceLevels),
		rows:   audienceRows("each line is edited by whom its product is", "effective_edit"), noSQLite: "add-audience-levels-sqlite"},
	// A level added between two resolves them again (#1324).
	{name: "change-audience-levels",
		before: audienceLines([]string{ir.LevelRead, ir.LevelEdit}),
		after:  audienceLines(ir.AudienceLevels),
		rows:   audienceRows("each line is commented on by whom its product is", "effective_comment"), noSQLite: "change-audience-levels-sqlite"},
	// Public rows and links turned on for both (#1360): each row is
	// resolved again, and the plan says whose access changes.
	{name: "open-audience",
		before: audienceLines(ir.AudienceLevels),
		after:  plBuildOpenLines,
		rows:   audienceRows("each line is edited by whom its product is", "effective_edit"), noSQLite: "open-audience-sqlite"},
	// The owner of an @audience changes: the plan resolves the table's rows
	// again, and the cascade the rows that inherit from them (D156).
	{name: "change-audience-owner",
		before: ownedLines("id", "product"),
		after:  ownedLines("buyer", "product"),
		rows:   ownedLineRows("each line sees what its product's buyer does", "p.buyer", "p.buyer"), noSQLite: "change-audience-owner-sqlite"},
	// Its inheritFrom changes to a table that passes its audience on
	// already: the cascade names the lines before the lines are resolved.
	{name: "change-audience-parent",
		before: ownedLines("id", "product"),
		after:  ownedLines("id", "customer"),
		rows:   ownedLineRows("each line sees what its customer does", "p.id", "c.id"), noSQLite: "change-audience-parent-sqlite"},
	// Its inheritFrom goes: a row that inherited is its owner's alone.
	{name: "remove-audience-parent",
		before: ownedLines("id", "product"),
		after:  ownedLines("id", ""),
		rows:   ownedLineRows("each line is its own alone", "p.id", "l.id"), noSQLite: "remove-audience-parent-sqlite"},
	// The columns and the table an @audience reads are renamed alone: no
	// row is resolved again.
	{name: "rename-audience-source",
		before: ownedLines("buyer", "product"),
		after: func(s *ir.Schema) {
			ownedLines("buyer", "product")(s)
			fieldNamed(s, "Product", "buyer").Name = "purchaser"
			typeNamed(s, "Product").Audience.Owner = "purchaser"
			fieldNamed(s, "OrderLine", "product").Name = "article"
			typeNamed(s, "OrderLine").Audience.InheritFrom = "article"
		},
		renames: []Rename{{From: "product.buyer", To: "product.purchaser"}, {From: "order_line.product_id", To: "order_line.article_id"}}},
	// Changing fields without changing when does not re-backfill even when
	// backfillOnWhenChange is true (#667).
	{name: "change-enqueue-on-change-same-when-no-backfill",
		before: func(s *ir.Schema) {
			shipQueue(s, shipKey)
			enqueueShip(s, []string{"insert", "update"}, "note")
			def := typeNamed(s, "Order").EnqueueOnChange[0]
			def.Backfill, def.BackfillOnWhenChange = true, true
			def.When = []*ir.EnqueueCondition{{Field: "note", NotNull: true}}
		},
		after: func(s *ir.Schema) {
			shipQueue(s, shipKey)
			enqueueShip(s, []string{"insert", "update"}, "note", "total")
			def := typeNamed(s, "Order").EnqueueOnChange[0]
			def.Backfill, def.BackfillOnWhenChange = true, true
			def.When = []*ir.EnqueueCondition{{Field: "note", NotNull: true}}
		}, rows: unchangedWhenOrders},

	// Required timestamps default to now only when declared (D88): a plan
	// from a database a compiler before D88 built drops the default it
	// gave every required timestamp, with no hazard.
	{name: "drop-implied-now-default",
		before: func(s *ir.Schema) { fieldNamed(s, "Order", "placedAt").Default = nowDefault() }},
	{name: "add-now-default",
		after: func(s *ir.Schema) { fieldNamed(s, "Order", "placedAt").Default = nowDefault() }},

	// The roles a UserRole table seeds (D88): a new seed is inserted, and
	// fills a role of its name with no permissions, as the first
	// registration makes one before a seed exists; one that gains a
	// permission is updated in expand, and one that loses one in contract.
	// The fixture seeds member with identity.roles.read: gain adds
	// identity.users.write to it, and lose takes that away.
	{name: "add-seed-roles", base: userModelDir, before: func(s *ir.Schema) { s.UserRoleTable().SeedRoles = nil }, rows: unseededMember},
	{name: "seed-roles-gain", base: userModelDir, after: memberSeed("identity.roles.read", "identity.users.write")},
	{name: "seed-roles-lose", base: userModelDir, before: memberSeed("identity.roles.read", "identity.users.write")},
	// The rows a table seeds (#625): a new one is inserted, and one the
	// previous model held is not touched, though its seed's values change,
	// so an app's edit to it stays; the insert run again changes nothing.
	{name: "seed-rows-added",
		before: labelSeeds(map[string]any{"name": "urgent", "color": "red"}),
		after:  labelSeeds(map[string]any{"name": "urgent", "color": "crimson"}, map[string]any{"name": "gift", "color": "green"}),
		rows:   editedLabelSeed},
	// A seeded row that the schema no longer seeds stays: no step.
	{name: "seed-rows-removed",
		before: labelSeeds(map[string]any{"name": "urgent", "color": "red"}, map[string]any{"name": "gift", "color": "green"}),
		after:  labelSeeds(map[string]any{"name": "gift", "color": "green"}),
		rows: extraRows{checks: []seedCheck{{Name: "the row the seed no longer names stays",
			SQL: `SELECT count(*) = 1 FROM "label" WHERE "name" = 'urgent' AND "color" = 'red'`}}}},
	// @table names the queue's table and @column its key's column (D85):
	// the plan renames both, with the key's indexes, and replaces the
	// trigger, which is named after the queue's table.
	{name: "rename-queue-by-override",
		before: func(s *ir.Schema) { shipQueue(s, shipKey); enqueueShip(s, []string{"insert", "update"}, "note") },
		after: func(s *ir.Schema) {
			shipQueue(s, shipKey)
			enqueueShip(s, []string{"insert", "update"}, "note")
			typeNamed(s, "OrderShipped").SQLName = "orderShipments"
			fieldNamed(s, "OrderShipped", "orderId").SQLName = "orderId"
		}},
	// SQLite drops a table's triggers with it, so its rebuild creates them
	// again.
	{name: "enqueue-on-change-rebuilt",
		before: func(s *ir.Schema) { shipQueue(s, shipKey); enqueueShip(s, []string{"insert", "update"}, "note") },
		after: func(s *ir.Schema) {
			shipQueue(s, shipKey)
			enqueueShip(s, []string{"insert", "update"}, "note")
			fieldNamed(s, "Order", "note").Required = true
		}},
	// SQLite rebuilds order for the check its note gains (D83), which
	// drops the triggers its @enqueueOnChange made (D80) and the index raw
	// SQL made on it: the copy creates the table with the check, the
	// triggers after its indexes, and the phase ends by running the raw SQL
	// again.
	{name: "enqueue-on-change-rebuilt-with-check",
		before: func(s *ir.Schema) {
			shipQueue(s, shipKey)
			enqueueShip(s, []string{"insert", "update"}, "note")
			addOrderRawSQL(s)
		},
		after: func(s *ir.Schema) {
			shipQueue(s, shipKey)
			enqueueShip(s, []string{"insert", "update"}, "note")
			addOrderRawSQL(s)
			fieldNamed(s, "Order", "note").ValidateMaxLength = intPtr(100)
		}},

	// A table's @stateMachine (D118). Its guard refuses a write, so a plan
	// creates it in contract, drops a changed one in expand, before its
	// function is replaced, and creates it in contract, and drops a
	// removed one in contract.
	{name: "add-state-machine",
		before: func(s *ir.Schema) { addOrderStatus(s, statusRef, "placed", "shipped") },
		after:  func(s *ir.Schema) { addOrderStatus(s, statusRef, "placed", "shipped"); orderMachine(s, "shipped") }},
	{name: "change-state-machine",
		before: func(s *ir.Schema) {
			addOrderStatus(s, statusRef, "placed", "shipped", "cancelled")
			orderMachine(s, "shipped")
		},
		after: func(s *ir.Schema) {
			addOrderStatus(s, statusRef, "placed", "shipped", "cancelled")
			orderMachine(s, "shipped", "cancelled")
		}},
	{name: "drop-state-machine",
		before: func(s *ir.Schema) { addOrderStatus(s, statusRef, "placed", "shipped"); orderMachine(s, "shipped") },
		after:  func(s *ir.Schema) { addOrderStatus(s, statusRef, "placed", "shipped") }},
	// The enum gains a state and the machine the move to it: expand widens
	// the check, for which SQLite rebuilds order without the guard, and
	// contract creates the new guard.
	{name: "widen-state-machine",
		before: func(s *ir.Schema) { addOrderStatus(s, statusRef, "placed", "shipped"); orderMachine(s, "shipped") },
		after: func(s *ir.Schema) {
			addOrderStatus(s, statusRef, "placed", "shipped", "cancelled")
			orderMachine(s, "shipped", "cancelled")
		}},
	// The enum loses a state and the machine the move to it: contract
	// narrows the check, for which SQLite rebuilds order with the new
	// guard.
	{name: "narrow-state-machine",
		before: func(s *ir.Schema) {
			addOrderStatus(s, statusRef, "placed", "shipped", "cancelled")
			orderMachine(s, "shipped", "cancelled")
		},
		after: func(s *ir.Schema) { addOrderStatus(s, statusRef, "placed", "shipped"); orderMachine(s, "shipped") }},
	// A guard is named after its column and its table, and its rule names
	// the column, so a rename of either changes it: the plan drops the
	// guard under its old name once the rename has run and creates the new
	// one in contract.
	{name: "rename-state-machine-column",
		before: func(s *ir.Schema) { addOrderStatus(s, statusRef, "placed", "shipped"); orderMachine(s, "shipped") },
		after: func(s *ir.Schema) {
			addOrderStatus(s, statusRef, "placed", "shipped")
			orderMachine(s, "shipped")
			fieldNamed(s, "Order", "status").SQLName = "stage"
		}},
	{name: "rename-state-machine-table",
		before: func(s *ir.Schema) { addOrderStatus(s, statusRef, "placed", "shipped"); orderMachine(s, "shipped") },
		after: func(s *ir.Schema) {
			addOrderStatus(s, statusRef, "placed", "shipped")
			orderMachine(s, "shipped")
			typeNamed(s, "Order").SQLName = "purchaseOrder"
		}},

	// A table's @fenced counter (D119). Its trigger refuses a write, so a
	// plan places it as it places a guard: created in contract, a changed
	// one dropped in expand, before its function is replaced, and created
	// in contract, and a removed one dropped in contract. A fence with
	// covers counts the columns of a field and of a relation, and one
	// without counts the row.
	{name: "add-fence",
		before: func(s *ir.Schema) { addOrderRevision(s) },
		after:  func(s *ir.Schema) { addOrderRevision(s); orderFence(s, "note", "customer") }},
	{name: "change-fence-covers",
		before: func(s *ir.Schema) { addOrderRevision(s); orderFence(s, "note") },
		after:  func(s *ir.Schema) { addOrderRevision(s); orderFence(s, "note", "reference") }},
	{name: "drop-fence",
		before: func(s *ir.Schema) { addOrderRevision(s); orderFence(s) },
		after:  func(s *ir.Schema) { addOrderRevision(s) }},
	// A fence's rule names the columns it covers, so a rename of one
	// changes it under the names it keeps: the plan drops the trigger once
	// the rename has run and creates the new one in contract.
	{name: "rename-fence-covered-column",
		before: func(s *ir.Schema) { addOrderRevision(s); orderFence(s, "note", "customer") },
		after: func(s *ir.Schema) {
			addOrderRevision(s)
			orderFence(s, "note", "customer")
			fieldNamed(s, "Order", "note").SQLName = "remark"
		}},
	// A fence is named after its column and its table, so a rename of
	// either changes it: the plan drops the trigger under its old name and
	// creates the new one in contract.
	{name: "rename-fence-column",
		before: func(s *ir.Schema) { addOrderRevision(s); orderFence(s, "note", "customer") },
		after: func(s *ir.Schema) {
			addOrderRevision(s)
			orderFence(s, "note", "customer")
			fieldNamed(s, "Order", "revision").SQLName = "rev"
		}},
	{name: "rename-fence-table",
		before: func(s *ir.Schema) { addOrderRevision(s); orderFence(s, "note", "customer") },
		after: func(s *ir.Schema) {
			addOrderRevision(s)
			orderFence(s, "note", "customer")
			typeNamed(s, "Order").SQLName = "purchaseOrder"
		}},

	// Projections.
	{name: "add-projection", noSQLite: "sqlite does not support projections", after: func(s *ir.Schema) {
		s.Types["CustomerDirectory"] = &ir.TypeDef{
			Name: "CustomerDirectory", Role: ir.RoleProjection, Comment: "Customers by name.",
			Projection: &ir.ProjectionDef{Pool: "report", Name: "customer_directory", Migration: "20260102000000", Source: "Customer"},
			Fields: []*ir.FieldDef{
				{Name: "name", TypeRef: nameRef, Required: true},
				{Name: "email", TypeRef: ir.TypeRef{Name: "Contact.Email"}, Required: true},
			},
		}
	}},
	{name: "drop-projection", noSQLite: "sqlite does not support projections", after: func(s *ir.Schema) { delete(s.Types, "OrderSummary") }},
	{name: "change-projection", noSQLite: "sqlite does not support projections", after: func(s *ir.Schema) {
		addField(s, "OrderSummary", &ir.FieldDef{
			Name: "placedAt", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}, Required: true,
		})
	}},
	{name: "projection-owner", noSQLite: "sqlite does not support projections", viewOwner: "report_owner", noConverge: "the role report_owner does not exist"},

	// Version graphs.
	{name: "graph-content-retype", noSQLite: "the version graph fixture is @versioned", base: filepath.Join(sqlgenFixtures, "fixture-version-graph-db"), after: func(s *ir.Schema) {
		fieldNamed(s, "Note", "body").TypeRef = ir.TypeRef{Name: "Generic.JSON"}
		typeNamed(s, "Recipe").VersionGraph.SchemaEpoch = 2
	}, noSeed: "the seeded text is not JSON"},
	{name: "graph-content-add", noSQLite: "the version graph fixture is @versioned", base: filepath.Join(sqlgenFixtures, "fixture-version-graph-db"), after: func(s *ir.Schema) {
		addField(s, "Cover", &ir.FieldDef{Name: "caption", TypeRef: stringRef})
	}},
	// The order key moves to another string field: its column, and its
	// copy in recipe_part_released, take COLLATE "C" in place, and the former
	// key's lose it (D137).
	{name: "graph-order-key-collation", noSQLite: "the version graph fixture is @versioned", base: filepath.Join(sqlgenFixtures, "fixture-version-graph-db"), after: func(s *ir.Schema) {
		typeNamed(s, "Part").GraphMember.Order = "heading"
		typeNamed(s, "Recipe").VersionGraph.SchemaEpoch = 2
	}},
	// A changed @table on a graph member renames its table, its history
	// table and, for a member with released: true, its released table, with
	// what is named after them (D85).
	{name: "graph-member-rename-table-by-override", noSQLite: "the version graph fixture is @versioned", base: filepath.Join(sqlgenFixtures, "fixture-version-graph-db"), after: func(s *ir.Schema) {
		typeNamed(s, "Cover").SQLName = "recipe_cover"
		typeNamed(s, "Part").SQLName = "recipe_section"
		typeNamed(s, "PartReleased").SQLName = sqlutil.ReleasedTableName(typeNamed(s, "Part"))
	}},
	// A changed @column on a graph member's content field and on its
	// relation to the root renames the member's columns and the released
	// table's copies of them, with what is named after them (#661); the
	// content column's rename is a history hazard of the graph.
	{name: "graph-member-rename-column-by-override", noSQLite: "the version graph fixture is @versioned", base: filepath.Join(sqlgenFixtures, "fixture-version-graph-db"), after: func(s *ir.Schema) {
		for _, name := range []string{"Part", "PartReleased"} {
			fieldNamed(s, name, "heading").SQLName = "part_heading"
			fieldNamed(s, name, "recipe").SQLName = "part_recipe_id"
		}
	}},
	// The same rename with the epoch step that reads the older commits
	// (#1254), beside one declared at an epoch the graph has reached: a step
	// with no SQL on its member, whose hazard says so.
	{name: "graph-epoch-steps", noSQLite: "the version graph fixture is @versioned", base: filepath.Join(sqlgenFixtures, "fixture-version-graph-db"), after: func(s *ir.Schema) {
		for _, name := range []string{"Part", "PartReleased"} {
			fieldNamed(s, name, "heading").SQLName = "part_heading"
		}
		graph := typeNamed(s, "Recipe").VersionGraph
		graph.SchemaEpoch = 2
		graph.Epochs = []ir.GraphEpochStep{
			{Epoch: 1, Kinds: map[string][]ir.GraphEpochTransform{"note": {{Map: &ir.GraphEpochMap{Column: "body", Values: [][]any{{"", "No note"}}}}}}},
			{Epoch: 2, Kinds: map[string][]ir.GraphEpochTransform{"part": {{Rename: &ir.GraphEpochRename{From: "heading", To: "part_heading"}}}}},
		}
	}},
	// A field leaves the content and no column changes: a step with no SQL.
	{name: "graph-content-exclude", noSQLite: "the version graph fixture is @versioned", base: filepath.Join(sqlgenFixtures, "fixture-version-graph-db"), after: func(s *ir.Schema) {
		fieldNamed(s, "Note", "body").ConflictUnit = ir.ConflictUnitExcluded
		typeNamed(s, "Recipe").VersionGraph.SchemaEpoch = 2
	}},
	// The database's behavior wake table (#1095): a service that names its
	// schema gains the functions and each behavior queue's trigger in
	// expand, and one that names none loses them in contract. The table is
	// the database's: the statement that creates the settle function
	// creates it when it is missing, and no plan drops it.
	{name: "add-behavior-wake", noSQLite: "SQLite has no wake table", base: filepath.Join(sqlgenFixtures, "fixture-reactions-db"),
		noSeed:    "the fixture's tables are the behaviors' core's to write",
		optsAfter: behaviorWake("coordination")},
	{name: "drop-behavior-wake", noSQLite: "SQLite has no wake table", base: filepath.Join(sqlgenFixtures, "fixture-reactions-db"),
		noSeed:     "the fixture's tables are the behaviors' core's to write",
		noConverge: "the wake table is the database's and stays, so the database holds a schema and a table the new version's create.sql does not create",
		optsBefore: behaviorWake("coordination")},
	// A subscriptions table that starts to keep webhook endpoints (#821):
	// its columns and the two indexes the endpoints and their logs are read
	// by, with every subscription kept as one.
	{name: "add-webhook-endpoints", base: filepath.Join(sqlgenFixtures, "fixture-webhook-endpoints-db"),
		before: withoutWebhookEndpoints, rows: webhookEndpointsRows},
	// A table's row-rule view (#1097): created in expand with the
	// functions it calls, replaced when its rule changes or its table
	// gains a column, and dropped in contract, which breaks its readers.
	{name: "add-row-rule-view", noSQLite: "SQLite has no row-rule view",
		optsAfter: rowRuleView(orderRule)},
	{name: "change-row-rule-view", noSQLite: "SQLite has no row-rule view",
		optsBefore: rowRuleView(orderRule),
		optsAfter:  rowRuleView(sqlgen.RowRule{By: []string{"customerId"}})},
	{name: "row-rule-view-gains-a-column", noSQLite: "SQLite has no row-rule view",
		after: func(s *ir.Schema) {
			addField(s, "Order", &ir.FieldDef{Name: "channel", TypeRef: ir.TypeRef{Name: "string"}})
		},
		optsBefore: rowRuleView(orderRule),
		optsAfter:  rowRuleView(orderRule)},
	{name: "row-rule-view-loses-a-column", noSQLite: "SQLite has no row-rule view",
		after:      func(s *ir.Schema) { dropField(s, "Order", "note") },
		optsBefore: rowRuleView(orderRule),
		optsAfter:  rowRuleView(orderRule)},
	{name: "row-rule-view-column-retyped", noSQLite: "SQLite has no row-rule view",
		after: func(s *ir.Schema) {
			fieldNamed(s, "Order", "total").TypeRef = ir.TypeRef{Name: "number"}
			fieldNamed(s, "OrderSummary", "total").TypeRef = ir.TypeRef{Name: "number"}
		},
		optsBefore: rowRuleView(orderRule),
		optsAfter:  rowRuleView(orderRule)},
	{name: "drop-row-rule-view", noSQLite: "SQLite has no row-rule view",
		optsBefore: rowRuleView(orderRule)},
}

// behaviorWake names the coordination schema of a version's wake table.
func behaviorWake(schema string) func(*sqlgen.Options) {
	return func(o *sqlgen.Options) { o.BehaviorWakeSchema = schema }
}

// orderRule holds Order to its customer's orders, the ones that name the
// caller as their reference, and those of the customers the caller
// referred, and lets an orders admin read every one.
var orderRule = sqlgen.RowRule{By: []string{"customerId", "reference", "customer.referrerId"}, OverridePermission: "orders.admin"}

// rowRuleView gives Order a row-rule view of rule.
func rowRuleView(rule sqlgen.RowRule) func(*sqlgen.Options) {
	return func(o *sqlgen.Options) { o.RowRuleViews = map[string]sqlgen.RowRule{"Order": rule} }
}

// waitingTwice are two ready messages of one order, which the plan that
// keys OrderShipped by order with replace leaves one: the latest waits,
// and the other is done.
var waitingTwice = extraRows{
	seed: []string{
		`INSERT INTO "order_shipped_queue" ("order_id", "note", "state", "created_at") VALUES ('a0000000-0000-4000-8000-00000000000a', 'first', 'ready', '2026-01-01T00:00:00.000Z')`,
		`INSERT INTO "order_shipped_queue" ("order_id", "note", "state", "created_at") VALUES ('a0000000-0000-4000-8000-00000000000a', 'second', 'ready', '2026-01-02T00:00:00.000Z')`,
	},
	checks: []seedCheck{
		{Name: "the latest message of the order waits",
			SQL: `SELECT count(*) = 1 FROM "order_shipped_queue" WHERE "order_id" = 'a0000000-0000-4000-8000-00000000000a' AND "state" = 'ready' AND "note" = 'second'`},
		{Name: "the earlier message of the order is done",
			SQL: `SELECT count(*) = 1 FROM "order_shipped_queue" WHERE "order_id" = 'a0000000-0000-4000-8000-00000000000a' AND "state" = 'done' AND "note" = 'first' AND "last_error" LIKE 'another ready message of its key%'`},
	},
}

// backfilledOrders are two more orders, one with a note and one without,
// besides the seeded one, whose note is set: the backfill (D88) enqueues
// a message for each order with a note, and none for the other.
var backfilledOrders = extraRows{
	seed: []string{
		`INSERT INTO "order" ("code", "customer_id", "total", "note", "placed_at") SELECT 'gift', "id", 1, 'gift wrap', '2026-01-01T00:00:00.000Z' FROM "customer"`,
		`INSERT INTO "order" ("code", "customer_id", "total", "placed_at") SELECT 'plain', "id", 2, '2026-01-01T00:00:00.000Z' FROM "customer"`,
	},
	checks: []seedCheck{
		{Name: "each order with a note waits once",
			SQL: `SELECT count(*) = 2 AND count(DISTINCT q."order_id") = 2 FROM "order_shipped_queue" q JOIN "order" o ON q."order_id" = o."id" WHERE q."state" = 'ready' AND q."note" = o."note"`},
		{Name: "the order with no note waits not at all",
			SQL: `SELECT count(*) = 0 FROM "order_shipped_queue" q JOIN "order" o ON q."order_id" = o."id" WHERE o."code" = 'plain'`},
	},
}

// unbackfilledOrders seeds two orders that do not match note = 'rush' and
// checks that changing when without backfillOnWhenChange enqueues nothing.
var unbackfilledOrders = extraRows{
	seed: []string{
		`INSERT INTO "order" ("code", "customer_id", "total", "note", "placed_at") SELECT 'gift', "id", 1, 'gift wrap', '2026-01-01T00:00:00.000Z' FROM "customer"`,
		`INSERT INTO "order" ("code", "customer_id", "total", "placed_at") SELECT 'plain', "id", 2, '2026-01-01T00:00:00.000Z' FROM "customer"`,
	},
	checks: []seedCheck{
		{Name: "no order is backfilled when backfillOnWhenChange is unset",
			SQL: `SELECT count(*) = 0 FROM "order_shipped_queue" q JOIN "order" o ON q."order_id" = o."id"`},
	},
}

// whenBackfilledOrders seeds a rush order (matched the old when), a gift order
// (newly matches note IS NOT NULL), and a plain order (matches neither), and
// checks that backfillOnWhenChange leaves every order with a note waiting once
// and the plain order unqueued.
var whenBackfilledOrders = extraRows{
	seed: []string{
		`INSERT INTO "order" ("code", "customer_id", "total", "note", "placed_at") SELECT 'rush', "id", 1, 'rush', '2026-01-01T00:00:00.000Z' FROM "customer"`,
		`INSERT INTO "order" ("code", "customer_id", "total", "note", "placed_at") SELECT 'gift', "id", 1, 'gift wrap', '2026-01-01T00:00:00.000Z' FROM "customer"`,
		`INSERT INTO "order" ("code", "customer_id", "total", "placed_at") SELECT 'plain', "id", 2, '2026-01-01T00:00:00.000Z' FROM "customer"`,
	},
	checks: []seedCheck{
		{Name: "each order with a note waits once after when change backfill",
			SQL: `SELECT count(*) = 3 AND count(DISTINCT q."order_id") = 3 FROM "order_shipped_queue" q JOIN "order" o ON q."order_id" = o."id" WHERE q."state" = 'ready' AND q."note" = o."note"`},
		{Name: "the order with no note waits not at all after when change backfill",
			SQL: `SELECT count(*) = 0 FROM "order_shipped_queue" q JOIN "order" o ON q."order_id" = o."id" WHERE o."code" = 'plain'`},
	},
}

// unchangedWhenOrders seeds orders and clears any messages enqueued during
// seeding so the post-migration check proves an unchanged when does not
// re-backfill.
var unchangedWhenOrders = extraRows{
	seed: []string{
		`INSERT INTO "order" ("code", "customer_id", "total", "note", "placed_at") SELECT 'gift', "id", 1, 'gift wrap', '2026-01-01T00:00:00.000Z' FROM "customer"`,
		`INSERT INTO "order" ("code", "customer_id", "total", "placed_at") SELECT 'plain', "id", 2, '2026-01-01T00:00:00.000Z' FROM "customer"`,
		`DELETE FROM "order_shipped_queue" WHERE "order_id" IN (SELECT "id" FROM "order")`,
	},
	checks: []seedCheck{
		{Name: "unchanged when does not re-backfill",
			SQL: `SELECT count(*) = 0 FROM "order_shipped_queue" q JOIN "order" o ON q."order_id" = o."id"`},
	},
}

// heardProductWrites are writes of a product that its change trigger hears
// (D103), beside the seeded product's insert: an insert, an update of a
// column of the image, an update of _version alone, which writes no
// message (as SQLite's bump of the version after the first update writes
// none), and a delete.
var heardProductWrites = extraRows{
	seed: []string{
		`INSERT INTO "product" ("title", "price", "phase") VALUES ('Lamp', 3, 'draft')`,
		`UPDATE "product" SET "price" = 4 WHERE "title" = 'Lamp'`,
		`UPDATE "product" SET "_version" = "_version" + 5 WHERE "title" = 'Lamp'`,
		`DELETE FROM "product" WHERE "title" = 'Lamp'`,
	},
	checks: []seedCheck{
		{Name: "each insert is heard", SQL: `SELECT count(*) = 2 FROM "product_change_queue" WHERE "write" = 'insert' AND "before" IS NULL AND "after" IS NOT NULL`},
		{Name: "the update of a column of the image is heard, and the update of _version alone is not", SQL: `SELECT count(*) = 1 FROM "product_change_queue" WHERE "write" = 'update' AND "before" IS NOT NULL AND "after" IS NOT NULL`},
		{Name: "the delete is heard", SQL: `SELECT count(*) = 1 FROM "product_change_queue" WHERE "write" = 'delete' AND "before" IS NOT NULL AND "after" IS NULL AND "at" > 0`},
	},
}

// customerQueue adds the queue CustomerOrdered, a message of a customer
// and a note, keyed by customer, whose newer message replaces the one that
// waits.
func customerQueue(s *ir.Schema) {
	s.Types["CustomerOrdered"] = &ir.TypeDef{Name: "CustomerOrdered", Role: ir.RoleEmbeddedStruct,
		Queue: &ir.QueueDef{Key: "customerId", OnDuplicate: ir.QueueOnDuplicateReplace},
		Fields: []*ir.FieldDef{
			{Name: "customerId", TypeRef: uuidRef, Required: true},
			{Name: "note", TypeRef: stringRef},
		}}
}

// backfilledCustomers are two more orders of the seeded customer, which
// already has one: the backfill leaves the customer one waiting message.
var backfilledCustomers = extraRows{
	seed: []string{
		`INSERT INTO "order" ("code", "customer_id", "total", "note", "placed_at") SELECT 'second', "id", 1, 'second', '2026-01-01T00:00:00.000Z' FROM "customer"`,
		`INSERT INTO "order" ("code", "customer_id", "total", "note", "placed_at") SELECT 'third', "id", 2, 'third', '2026-01-01T00:00:00.000Z' FROM "customer"`,
	},
	checks: []seedCheck{
		{Name: "the customer of three orders waits once",
			SQL: `SELECT count(*) = 1 FROM "customer_ordered_queue" q JOIN "customer" c ON q."customer_id" = c."id" WHERE q."state" = 'ready'`},
	},
}

// nowDefault is Default<T, "now"> (D88).
func nowDefault() *string {
	now := codegen.DefaultNow
	return &now
}

// userModelDir is the user model's fixture, whose Role table seeds member
// (D88).
var userModelDir = filepath.Join(sqlgenFixtures, "fixture-user-model-db")

// memberSeed seeds member with the permissions given.
func memberSeed(permissions ...string) func(*ir.Schema) {
	return func(s *ir.Schema) {
		s.UserRoleTable().SeedRoles = []*ir.RoleSeed{{Name: "member", Permissions: permissions}}
	}
}

// unseededMember is a member role with no permissions, as the first
// registration creates a default role before a seed exists (D81), copied
// from the seeded role, which has none: the plan that seeds member gives
// it the seed's.
var unseededMember = extraRows{
	seed: []string{`INSERT INTO "role" ("name", "permissions") SELECT 'member', "permissions" FROM "role"`},
	checks: []seedCheck{
		{Name: "member holds the seed's permissions",
			SQL: `SELECT count(*) = 1 FROM "role" m WHERE m."name" = 'member' AND m."permissions" <> (SELECT r."permissions" FROM "role" r WHERE r."name" <> 'member')`},
	},
}

// labelSeeds gives Label an optional color and seeds it with rows, keyed by
// its unique name (#625).
func labelSeeds(rows ...map[string]any) func(*ir.Schema) {
	return func(s *ir.Schema) {
		addField(s, "Label", &ir.FieldDef{Name: "color", TypeRef: stringRef})
		typeNamed(s, "Label").SeedRows = &ir.SeedRows{Rows: rows}
	}
}

// editedLabelSeed is an app's edit to the seeded urgent label, then that
// seed's insert run again, as a re-run of create.sql runs it: the edit
// survives both and the plan, and the plan seeds gift.
var editedLabelSeed = extraRows{
	seed: []string{
		`UPDATE "label" SET "color" = 'orange' WHERE "name" = 'urgent'`,
		`INSERT INTO "label" ("name", "color")
SELECT 'urgent', 'red'
WHERE NOT EXISTS (SELECT 1 FROM "label" WHERE "name" = 'urgent')
ON CONFLICT DO NOTHING`,
	},
	checks: []seedCheck{
		{Name: "an app's edit to a seeded row survives its insert run again and the plan",
			SQL: `SELECT count(*) = 1 FROM "label" WHERE "name" = 'urgent' AND "color" = 'orange'`},
		{Name: "the plan seeds the new row",
			SQL: `SELECT count(*) = 1 FROM "label" WHERE "name" = 'gift' AND "color" = 'green'`},
	},
}

// shipKey keys OrderShipped by order, one waiting message per order.
var shipKey = &ir.QueueDef{Key: "orderId", OnDuplicate: ir.QueueOnDuplicateReplace}

// shipQueue adds the queue OrderShipped, a message of an order and a note,
// declared with def.
func shipQueue(s *ir.Schema, def *ir.QueueDef) {
	s.Types["OrderShipped"] = &ir.TypeDef{Name: "OrderShipped", Role: ir.RoleEmbeddedStruct, Queue: def, Fields: []*ir.FieldDef{
		{Name: "orderId", TypeRef: uuidRef, Required: true},
		{Name: "note", TypeRef: stringRef},
	}}
}

// enqueueShip has a change of Order's fields, on the writes on, enqueue
// the order's OrderShipped.
func enqueueShip(s *ir.Schema, on []string, fields ...string) {
	typeNamed(s, "Order").EnqueueOnChange = []*ir.EnqueueOnChange{{
		Queue: "OrderShipped", On: on, Fields: fields,
		Message: map[string]string{"orderId": "id", "note": "note"},
	}}
}

// noticeWork adds the notifier's dispatch queue (D153), whose fields the
// notifications expansion fills.
func noticeWork(s *ir.Schema) {
	s.Types["NoticeWork"] = &ir.TypeDef{Name: "NoticeWork", Role: ir.RoleEmbeddedStruct, Queue: &ir.QueueDef{}, Notifier: &ir.NotifierDef{Part: ir.NotifierDispatch}}
	notifications.Expand(s)
}

// raiseOrder has a change of Order's fields, on an insert or an update,
// raise order.changed (#824).
func raiseOrder(s *ir.Schema, fields ...string) {
	typeNamed(s, "Order").Events = []*ir.EventDef{{Kind: "order.changed", Raise: &ir.EventRaise{
		On: []string{ir.EnqueueOnInsert, ir.EnqueueOnUpdate}, Fields: fields,
	}}}
}

// orderMachine declares the @stateMachine of Order.status (D118), over the
// states addOrderStatus gives OrderStatus: a null status may become placed,
// placed moves to each state of to, and each of those is terminal.
func orderMachine(s *ir.Schema, to ...string) {
	typeNamed(s, "Order").StateMachines = []*ir.StateMachine{{
		Field:       "status",
		FromNull:    []string{"placed"},
		Transitions: []*ir.StateTransition{{From: "placed", To: to}},
		Terminal:    to,
	}}
}

// addOrderRevision adds Order.revision, a required integer that starts at
// zero: the field orderFence declares a fence on.
func addOrderRevision(s *ir.Schema) {
	zero := "0"
	addField(s, "Order", &ir.FieldDef{Name: "revision", TypeRef: int64Ref, Required: true, Default: &zero})
}

// orderFence declares the @fenced counter Order.revision (D119) over the
// fields of covers, or over every update of a row when there are none.
func orderFence(s *ir.Schema, covers ...string) {
	typeNamed(s, "Order").Fences = []*ir.Fence{{Field: "revision", Covers: covers}}
}

// addSupplierAndWarehouse adds two tables that reference each other: a
// supplier's main warehouse, and the supplier that runs a warehouse.
func addSupplierAndWarehouse(s *ir.Schema) {
	s.Types["Supplier"] = &ir.TypeDef{Name: "Supplier", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: uuidRef, Required: true, Key: true, AutoGenerated: true},
		{Name: "name", TypeRef: nameRef, Required: true},
		{Name: "mainWarehouse", TypeRef: ir.TypeRef{Name: "Warehouse"}, Relation: &ir.RelationDef{Type: "Warehouse", OnDelete: "SET NULL"}},
	}}
	s.Types["Warehouse"] = &ir.TypeDef{Name: "Warehouse", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: uuidRef, Required: true, Key: true, AutoGenerated: true},
		{Name: "city", TypeRef: stringRef, Required: true},
		{Name: "supplier", TypeRef: ir.TypeRef{Name: "Supplier"}, Relation: &ir.RelationDef{Type: "Supplier", OnDelete: "CASCADE"}},
	}}
}

// addOrderStatusPart is addOrderStatus with three members, of which the
// order's status may hold the ones given.
func addOrderStatusPart(s *ir.Schema, members ...string) {
	addOrderStatus(s, statusRef, "placed", "shipped", "cancelled")
	fieldNamed(s, "Order", "status").ValidateIn = members
}

// statusRef is the OrderStatus enum addOrderStatus declares.
var statusRef = ir.TypeRef{Name: "OrderStatus"}

// addOrderStatus adds the OrderStatus enum with the values given and
// Order.status, a nullable field typed ref.
func addOrderStatus(s *ir.Schema, ref ir.TypeRef, values ...string) {
	enum := &ir.EnumDef{Name: "OrderStatus"}
	for _, v := range values {
		enum.Values = append(enum.Values, ir.EnumValueDef{Name: strings.ToUpper(v[:1]) + v[1:], SerializedAs: v})
	}
	if len(values) == 0 {
		enum.Values = []ir.EnumValueDef{{Name: "Placed", SerializedAs: "placed"}}
	}
	s.Enums["OrderStatus"] = enum
	addField(s, "Order", &ir.FieldDef{Name: "status", TypeRef: ref})
}

func addOrderTags(s *ir.Schema, ref ir.TypeRef, listMin, listMax *int) {
	addField(s, "Order", &ir.FieldDef{
		Name: "tags", TypeRef: ref, Required: true,
		ValueRules: ir.ValueRules{ValidateListMin: listMin, ValidateListMax: listMax},
	})
}

func addOrderTagEnum(s *ir.Schema, listMin, listMax *int, values ...string) {
	enum := &ir.EnumDef{Name: "OrderTag"}
	for _, v := range values {
		enum.Values = append(enum.Values, ir.EnumValueDef{Name: strings.ToUpper(v[:1]) + v[1:], SerializedAs: v})
	}
	s.Enums["OrderTag"] = enum
	addOrderTags(s, ir.TypeRef{Name: "OrderTag", IsArray: true}, listMin, listMax)
}

func retypeOrderTotalToNumber(s *ir.Schema) {
	fieldNamed(s, "Order", "total").TypeRef = ir.TypeRef{Name: "number"}
	if s.Types["OrderSummary"] != nil {
		fieldNamed(s, "OrderSummary", "total").TypeRef = ir.TypeRef{Name: "number"}
	}
}

// addOrderRawSQLChained declares a materialized view reading order.total and
// a unique index on it via after (Postgres), plus a view reading order.total
// on SQLite, so retyping Order.total exercises takedown and recreation on
// both dialects.
func addOrderRawSQLChained(s *ir.Schema) {
	typeNamed(s, "Order").RawSQL = []ir.RawSQLDef{
		{
			ID:       "customer_totals",
			Dialects: []string{"postgres"},
			Up: "DROP MATERIALIZED VIEW IF EXISTS customer_totals;\n" +
				"CREATE MATERIALIZED VIEW IF NOT EXISTS customer_totals AS SELECT customer_id, sum(total) AS total FROM \"order\" GROUP BY customer_id",
			Down: "DROP MATERIALIZED VIEW IF EXISTS customer_totals",
		},
		{
			ID:       "customer_totals_idx",
			After:    "customer_totals",
			Dialects: []string{"postgres"},
			Up:       "CREATE UNIQUE INDEX IF NOT EXISTS uq_customer_totals_customer ON customer_totals (customer_id)",
		},
		{
			ID:       "order_totals",
			Dialects: []string{"sqlite"},
			Up:       "CREATE VIEW IF NOT EXISTS order_totals AS SELECT customer_id, sum(total) AS total FROM \"order\" GROUP BY customer_id",
			Down:     "DROP VIEW IF EXISTS order_totals",
		},
	}
}

// addOrderRawSQL declares two pieces of raw SQL on Order: a materialized
// view of each customer's total, on Postgres alone, and an index over an
// expression, which runs after the tables on both dialects.
func addOrderRawSQL(s *ir.Schema) {
	typeNamed(s, "Order").RawSQL = []ir.RawSQLDef{
		{
			ID:       "customer_totals",
			Dialects: []string{"postgres"},
			Up: "DROP MATERIALIZED VIEW IF EXISTS customer_totals;\n" +
				"CREATE MATERIALIZED VIEW IF NOT EXISTS customer_totals AS SELECT customer_id, sum(total) AS total FROM \"order\" GROUP BY customer_id",
			Down: "DROP MATERIALIZED VIEW IF EXISTS customer_totals",
		},
		{
			ID:    "order_code_lower",
			After: ir.RawSQLAfterTables,
			Up:    "CREATE INDEX IF NOT EXISTS order_code_lower ON \"order\" (lower(code))",
			Down:  "DROP INDEX IF EXISTS order_code_lower",
		},
	}
}

// inRegion pairs the regions of a line and of the order that it names.
var inRegion = map[string]string{"region": "region"}

// linkRegions gives an order and its lines a region.
func linkRegions(s *ir.Schema) {
	addField(s, "Order", &ir.FieldDef{Name: "region", TypeRef: stringRef, Required: true})
	addField(s, "OrderLine", &ir.FieldDef{Name: "region", TypeRef: stringRef, Required: true})
}

// linkLine gives an order and its lines a region, and a line the order it was
// moved from, a plain ID that link holds, nil for one that nothing holds.
func linkLine(link *ir.RelationDef) func(*ir.Schema) {
	return func(s *ir.Schema) {
		linkRegions(s)
		addField(s, "OrderLine", &ir.FieldDef{Name: "movedFrom", TypeRef: uuidRef, Relation: link})
	}
}

// lineMovedFromOrder checks that the seeded line still is moved from the
// seeded order after the plan.
var lineMovedFromOrder = movedFrom("order_line", "moved_from", "order")

// movedFrom is lineMovedFromOrder for a line and an order that a plan renames:
// the line's table, the column of its link, and the order's table.
func movedFrom(line, column, order string) extraRows {
	return extraRows{checks: []seedCheck{{
		Name: "the line keeps the order it was moved from",
		SQL:  fmt.Sprintf(`SELECT count(*) = 1 FROM "%s" l JOIN "%s" o ON l."%s" = o."id"`, line, order, column),
	}}}
}

// linkReferrer gives a customer a region and a country, and holds the customer
// who referred it to be of the same one of the two, named by pair.
func linkReferrer(pair string) func(*ir.Schema) {
	return func(s *ir.Schema) {
		addField(s, "Customer", &ir.FieldDef{Name: "region", TypeRef: stringRef, Required: true})
		addField(s, "Customer", &ir.FieldDef{Name: "country", TypeRef: stringRef, Required: true})
		fieldNamed(s, "Customer", "referrerId").Relation = &ir.RelationDef{Type: "Customer", OnDelete: "SET NULL", Within: map[string]string{pair: pair}}
	}
}

// linkLineToCode gives a line the code of an order, which only one order has,
// as link holds it.
func linkLineToCode(s *ir.Schema, link *ir.RelationDef) {
	code := fieldNamed(s, "Order", "code")
	code.Unique = true
	addField(s, "OrderLine", &ir.FieldDef{Name: "orderCode", TypeRef: code.TypeRef, Relation: link})
}

// linkLineToIndex is linkLineToCode with an index that holds the code unique,
// with include beside it.
func linkLineToIndex(link *ir.RelationDef, include ...string) func(*ir.Schema) {
	return func(s *ir.Schema) {
		addOrderIndex(s, ir.IndexDef{Keys: ir.IndexKeys("code"), Unique: true, Include: include, Name: "code"})
		addField(s, "OrderLine", &ir.FieldDef{Name: "orderCode", TypeRef: fieldNamed(s, "Order", "code").TypeRef, Relation: link})
	}
}

// dropLines drops the lines of an order.
func dropLines(s *ir.Schema) {
	dropField(s, "Order", "lines")
	delete(s.Types, "OrderLine")
}

// addLineProduct adds OrderLine.product, a nullable relation to Product
// with the onDelete action given.
func addLineProduct(s *ir.Schema, onDelete string) {
	addField(s, "OrderLine", &ir.FieldDef{Name: "product", TypeRef: ir.TypeRef{Name: "Product"}, Relation: &ir.RelationDef{Type: "Product", OnDelete: onDelete}})
}

// countReturned gives OrderLine the number that came back, and the @check that
// it is at most the one the field sent holds, "" for no check.
func countReturned(sent string) func(*ir.Schema) {
	return func(s *ir.Schema) {
		addField(s, "OrderLine", &ir.FieldDef{Name: "returned", TypeRef: int64Ref, Required: true})
		if sent == "" {
			return
		}
		typeNamed(s, "OrderLine").Checks = []*ir.CheckDef{{
			Name:    "no_more_than_sent",
			Message: "No more comes back than was sent.",
			Kinds:   map[string]ir.CheckKind{"returned": ir.CheckWhole, sent: ir.CheckWhole},
			Require: &ir.CheckCondition{Fields: map[string]*ir.CheckTest{"returned": {Lte: &ir.CheckOperand{Field: sent}}}},
		}}
	}
}

// allReturned is countReturned with a check that as many came back as were sent,
// both fields of the type ref, which compares as kind.
func allReturned(ref ir.TypeRef, kind ir.CheckKind) func(*ir.Schema) {
	return func(s *ir.Schema) {
		countReturned("quantity")(s)
		check := typeNamed(s, "OrderLine").Checks[0]
		for _, name := range []string{"quantity", "returned"} {
			fieldNamed(s, "OrderLine", name).TypeRef = ref
			check.Kinds[name] = kind
		}
		check.Require.Fields["returned"] = &ir.CheckTest{Eq: &ir.CheckOperand{Field: "quantity"}}
	}
}

// countReturnedOrSample is countReturned over quantity, with a check that also
// takes every line of a sample.
func countReturnedOrSample(s *ir.Schema) {
	countReturned("quantity")(s)
	check := typeNamed(s, "OrderLine").Checks[0]
	check.Kinds["sku"] = ir.CheckText
	check.Require = &ir.CheckCondition{AnyOf: []*ir.CheckCondition{
		{Fields: map[string]*ir.CheckTest{"sku": {Eq: &ir.CheckOperand{Literal: "sample"}}}},
		check.Require,
	}}
}

// addShippingAddress adds the @jsonField class Address and Order.shipTo,
// typed ref: Address, or what the field was stored as before D83.
func addShippingAddress(s *ir.Schema, ref ir.TypeRef) {
	s.Types["Address"] = &ir.TypeDef{Name: "Address", Role: ir.RoleDBTable, JsonField: true, Fields: []*ir.FieldDef{
		{Name: "line1", TypeRef: stringRef, Required: true},
		{Name: "city", TypeRef: stringRef, Required: true},
	}}
	addField(s, "Order", &ir.FieldDef{Name: "shipTo", TypeRef: ref})
}

// addOrderIndex adds an index to Order beside its own.
func addOrderIndex(s *ir.Schema, idx ir.IndexDef) {
	typeNamed(s, "Order").Indexes = append(typeNamed(s, "Order").Indexes, idx)
}

var (
	anyJSON  = ir.TypeRef{Name: "Generic.JSON"}
	jsonList = ir.TypeRef{Name: "string", IsArray: true}
)

// jsonNullRepairStatement is what the hazard of json-list-gets-its-kind says
// to run first, which TestAJSONNullIsNamedWithItsRepair holds it to.
const jsonNullRepairStatement = "UPDATE order_line SET extras = '[]' WHERE extras = 'null'"

// addExtras gives OrderLine the JSON column extras, a field as f says.
func addExtras(s *ir.Schema, f ir.FieldDef) {
	if s.Scalars == nil {
		s.Scalars = map[string]*ir.ScalarDef{}
	}
	s.Scalars[anyJSON.Name] = &ir.ScalarDef{Name: anyJSON.Name, LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "JSONB", "json_schema": ir.JSONSchemaAnyType}}
	f.Name = "extras"
	addField(s, "OrderLine", &f)
}

// keepExtrasAsText gives OrderLine the column extras of Postgres's type JSON,
// of the scalar name, whose value is a holds.
func keepExtrasAsText(s *ir.Schema, name, holds string) {
	addExtras(s, ir.FieldDef{TypeRef: ir.TypeRef{Name: name}, Required: true})
	s.Scalars[name] = &ir.ScalarDef{Name: name, LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "JSON", "json_schema": holds}}
}

// uniqueSKU gives OrderLine a deletedAt and a unique index over its sku, which
// holds the deleted rows too when deleted is set.
func uniqueSKU(s *ir.Schema, deleted bool) {
	addField(s, "OrderLine", &ir.FieldDef{Name: "deletedAt", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}})
	typeNamed(s, "OrderLine").Indexes = []ir.IndexDef{{Keys: ir.IndexKeys("sku"), Unique: true, IncludeDeleted: deleted}}
}

// emailIndexes gives Customer three indexes that read its email, the field
// named field and its column named column: one over an expression alone, one
// with it beside another key, and one in descending order.
func emailIndexes(s *ir.Schema, field, column string) {
	lower := ir.IndexKey{Fields: []string{field}, Expression: "lower(" + column + ")"}
	longest := ir.IndexKey{Fields: []string{field, "name"}, Expression: "length(" + column + " || ' email ' || name)", Desc: true}
	typeNamed(s, "Customer").Indexes = []ir.IndexDef{
		{Keys: []ir.IndexKey{lower}, Name: "lower"},
		{Keys: []ir.IndexKey{{Field: "name"}, lower, longest}, Name: "name_lower"},
		{Keys: ir.IndexKeys("-"+field, "name"), Name: "from_z"},
	}
}

// renameCustomerToBuyer renames Order.customer, which a foreign key, an
// index and the projection's join read.
func renameCustomerToBuyer(s *ir.Schema) {
	fieldNamed(s, "Order", "customer").Name = "buyer"
	typeNamed(s, "Order").Indexes[0].Keys = ir.IndexKeys("buyer", "placedAt")
	typeNamed(s, "OrderSummary").Projection.Joins[0].On[0].Right = "base.buyer"
}

// fixSummaryWithoutCustomer reads the projection's customer name without
// the relation the case drops.
func fixSummaryWithoutCustomer(s *ir.Schema) {
	p := typeNamed(s, "OrderSummary")
	p.Projection.Joins = nil
	dropField(s, "OrderSummary", "customerName")
}

// namesSchema has the tables whose unnamed constraints Postgres names in
// the less common ways: a primary key name cut to 63 bytes, unique names
// cut so two collide (the second takes key1), and a unique name another
// table's constraint already holds.
func namesSchema() *ir.Schema {
	s := ir.NewSchema("names", ir.SchemaKindDB)
	text := ir.TypeRef{Name: "string"}
	s.Types["Order"] = &ir.TypeDef{Name: "Order", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
		{Name: "itemCode", TypeRef: text, Required: true, Unique: true},
	}}
	s.Types["OrderItem"] = &ir.TypeDef{Name: "OrderItem", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
		{Name: "code", TypeRef: text, Required: true, Unique: true},
	}}
	s.Types["ThisTypeNameIsLongEnoughToMakePostgresCutItsKeyName"] = &ir.TypeDef{
		Name: "ThisTypeNameIsLongEnoughToMakePostgresCutItsKeyName", Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "aColumnNameLongEnoughThatItIsCutAtTheEndOne", TypeRef: text, Unique: true},
			{Name: "aColumnNameLongEnoughThatItIsCutAtTheEndTwo", TypeRef: text, Unique: true},
		},
	}
	return s
}

// productLines gives each order line the product it is of.
func productLines(s *ir.Schema) {
	addField(s, "OrderLine", &ir.FieldDef{Name: "product", TypeRef: ir.TypeRef{Name: "Product"}, Relation: &ir.RelationDef{Type: "Product", OnDelete: "SET NULL"}})
}

// audienceLines is productLines with an @audience on both tables, of
// levels when there are some: a product is its own alone, its owner its id,
// and a line inherits its product's.
func audienceLines(levels []string) func(*ir.Schema) {
	return func(s *ir.Schema) {
		productLines(s)
		typeNamed(s, "Product").Audience = &ir.AudienceDef{Owner: "id", Default: ir.AudiencePrivate, Levels: levels}
		typeNamed(s, "OrderLine").Audience = &ir.AudienceDef{Owner: "id", InheritFrom: "product", Levels: levels}
		access.Expand(s)
	}
}

// ownedLines gives each order line a product and a customer, one of which,
// parent, its @audience inherits from, or none when it is empty. A product is
// its owner's, the field owner; a customer is its own alone, and its orders
// inherit that.
func ownedLines(owner, parent string) func(*ir.Schema) {
	return func(s *ir.Schema) {
		productLines(s)
		addField(s, "Product", &ir.FieldDef{Name: "buyer", TypeRef: ir.TypeRef{Name: "Identity.UUID"}})
		addField(s, "OrderLine", &ir.FieldDef{Name: "customer", TypeRef: ir.TypeRef{Name: "Customer"}, Relation: &ir.RelationDef{Type: "Customer", OnDelete: "SET NULL"}})
		typeNamed(s, "Product").Audience = &ir.AudienceDef{Owner: owner, Default: ir.AudiencePrivate}
		typeNamed(s, "Customer").Audience = &ir.AudienceDef{Owner: "id", Default: ir.AudiencePrivate}
		typeNamed(s, "Order").Audience = &ir.AudienceDef{Owner: "id", InheritFrom: "customer"}
		typeNamed(s, "OrderLine").Audience = &ir.AudienceDef{Owner: "id", InheritFrom: parent, Default: ir.AudiencePrivate}
		if parent != "" {
			typeNamed(s, "OrderLine").Audience.Default = ir.AudienceInherit
		}
		access.Expand(s)
	}
}

// ownedLineSeed adds a product of a buyer's to ownedLines, and a line of it
// for the customer there is, which inherits its audience.
var ownedLineSeed = []string{
	`INSERT INTO "product" ("id", "title", "price", "buyer") VALUES ('7a1c2f3e-0b4d-4e5f-8a6b-9c0d1e2f3a4b', 'Second', 1, '8b2d3a4f-1c5e-4f6a-9b7c-0d1e2f3a4b5c')`,
	`INSERT INTO "order_line" ("id", "sku", "quantity", "product_id", "customer_id", "order_id") VALUES ('9c3e4b5a-2d6f-4a7b-8c8d-1e2f3a4b5c6d', 'second', 1, '7a1c2f3e-0b4d-4e5f-8a6b-9c0d1e2f3a4b', (SELECT "id" FROM "customer"), (SELECT "id" FROM "order"))`,
}

// ownedLineRows checks on Postgres that the plan resolved each product, p, to
// the column product, and each line, l, to the column line, of itself, p or
// its customer, c.
func ownedLineRows(name, product, line string) extraRows {
	return extraRows{
		seed: ownedLineSeed,
		checks: []seedCheck{{Name: name,
			SQL: `SELECT count(*) > 0 AND bool_and(p."effective_audience" = ARRAY[` + product + `] AND l."effective_audience" = ARRAY[` + line + `]) FROM "order_line" l JOIN "product" p ON l."product_id" = p."id" JOIN "customer" c ON l."customer_id" = c."id"`}},
	}
}

// plBuildOpenLines is audienceLines with levels, public rows and links.
func plBuildOpenLines(s *ir.Schema) {
	audienceLines(ir.AudienceLevels)(s)
	for _, name := range []string{"Product", "OrderLine"} {
		audience := typeNamed(s, name).Audience
		audience.Public, audience.Links = true, "ShareLink"
	}
}

// audienceRows gives the line a product, and checks on Postgres that the
// plan resolved column to the product's id in both rows.
func audienceRows(name, column string) extraRows {
	return extraRows{
		seed: []string{`UPDATE "order_line" SET "product_id" = (SELECT "id" FROM "product")`},
		checks: []seedCheck{{Name: name,
			SQL: `SELECT count(*) > 0 AND bool_and(p."` + column + `" = ARRAY[p."id"] AND l."` + column + `" = ARRAY[p."id"]) FROM "order_line" l JOIN "product" p ON l."product_id" = p."id"`}},
	}
}
