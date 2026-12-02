package tsgen

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/ormgen"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// TestQueuesWriteWhatTheGoORMWrites: for every queue of fixture-queue-db,
// whose message holds a field of every kind a column takes, and of
// fixture-queue-geo-db, whose message holds locations and durations,
// queues.ts carries the statements the Go ORM runs, byte for byte, the
// prune and a complete that deletes for a queue that keeps no done message
// among them, with the Go ORM's arguments, and writes each field to the
// column the Go ORM writes, as JSON where the Go ORM marshals it, as an
// array where it passes a list, as a POINT where it passes a pgtype.Point
// and as an INTERVAL where it passes a time.Duration, with the enum default
// it writes (D53, D68). A message one language enqueues the other claims
// alike.
func TestQueuesWriteWhatTheGoORMWrites(t *testing.T) {
	for _, fixture := range []string{"fixture-queue-db", "fixture-queue-geo-db"} {
		t.Run(fixture, func(t *testing.T) { testQueuesWriteWhatTheGoORMWrites(t, fixture) })
	}
}

func testQueuesWriteWhatTheGoORMWrites(t *testing.T, fixture string) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture))
	if err != nil {
		t.Fatal(err)
	}
	orm, err := ormgen.Generate(schema, ormgen.Options{
		SchemaName:  fixture,
		ModulePath:  "example.com/schemas/orm/" + fixture,
		TypesModule: "example.com/schemas/types/go/" + fixture,
		SQLite:      true,
		Clock:       codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	})
	if err != nil {
		t.Fatal(err)
	}
	queues, err := TypeScriptQueues(schema, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(queues) != len(orm.Queues) || len(queues) == 0 {
		t.Fatalf("queues.ts holds %d queues and the Go ORM %d", len(queues), len(orm.Queues))
	}
	for i, q := range queues {
		g := orm.Queues[i]
		if q.Name != g.Name || q.Unsupported != "" {
			t.Fatalf("queue %d is %s (%s) in queues.ts and %s in the Go ORM", i, q.Name, q.Unsupported, g.Name)
		}
		if q.Statements != g.Statements {
			t.Errorf("queue %s: queues.ts's statements are not the Go ORM's:\n%+v\n%+v", q.Name, q.Statements, g.Statements)
		}
		ts := fmt.Sprintf("%s %d %d %d %d %d", q.Table, q.Retries, q.BackoffSeconds, q.MaxBackoffSeconds, q.LeaseSeconds, q.RetainSeconds)
		goORM := fmt.Sprintf("%s %d %d %d %d %d", g.QuotedTableName, g.Retries, g.BackoffSeconds, g.MaxBackoffSeconds, g.LeaseSeconds, g.RetainSeconds)
		if ts != goORM {
			t.Errorf("queue %s: queues.ts's table, retries, backoff, maximum backoff, lease and retention %s are not the Go ORM's %s", q.Name, ts, goORM)
		}
		if len(q.Fields) != len(g.Fields) {
			t.Fatalf("queue %s: queues.ts writes %d fields and the Go ORM %d", q.Name, len(q.Fields), len(g.Fields))
		}
		for j, f := range q.Fields {
			gf := g.Fields[j]
			wantPoint := gf.IsGeoPoint || gf.IsGeoPointList
			wantInterval := gf.IsInterval || gf.IsIntervalList
			if f.Name != gf.Name || f.Column != gf.QuotedDBName || f.JSON != gf.IsJSONField || f.List != gf.NativeList() || f.Default != gf.EnumDefault ||
				f.DefaultNow != gf.DefaultsToNow || f.Point != wantPoint || f.Interval != wantInterval {
				t.Errorf("queue %s field %s: queues.ts writes %+v, the Go ORM column %s, JSON %v, list %v, default %q, defaultNow %v, point %v, interval %v",
					q.Name, f.Name, f, gf.QuotedDBName, gf.IsJSONField, gf.NativeList(), gf.EnumDefault, gf.DefaultsToNow, wantPoint, wantInterval)
			}
		}
		// On SQLite (D53, amended): the same statements, or none for the
		// same reason, and each field converted as the Go ORM converts it.
		if (q.SQLiteStatements == nil) != (g.SQLiteStatements == nil) || (q.SQLiteStatements != nil && *q.SQLiteStatements != *g.SQLiteStatements) {
			t.Errorf("queue %s: queues.ts's statements on SQLite are not the Go ORM's:\n%+v\n%+v", q.Name, q.SQLiteStatements, g.SQLiteStatements)
		}
		if q.SQLiteUnsupported != g.SQLiteUnsupported {
			t.Errorf("queue %s: queues.ts says %q of SQLite, the Go ORM %q", q.Name, q.SQLiteUnsupported, g.SQLiteUnsupported)
		}
		for j, gf := range g.SQLiteFields {
			f := q.Fields[j]
			if f.Name != gf.Name || f.UUID != gf.UUID || f.Timestamp != gf.Timestamp || f.Boolean != gf.Boolean || f.Interval != gf.Interval || f.JSON != gf.JSON || f.List != gf.List || f.DefaultNow != gf.DefaultNow {
				t.Errorf("queue %s field %s: queues.ts marks %+v on SQLite, the Go ORM %+v", q.Name, f.Name, f, gf)
			}
		}
	}
}

// TestQueuesLeaveOutWhatTheClientCannotHold: a queue whose message holds a
// value the TypeScript queue client cannot write and read back yet, a list
// of Generic.JSON values, is left out of queues.ts with why, and the other
// queues are written.
func TestQueuesLeaveOutWhatTheClientCannotHold(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-queue-db"))
	if err != nil {
		t.Fatal(err)
	}
	schema.Scalars["Generic.JSON"] = &ir.ScalarDef{Name: "Generic.JSON", LanguagePrimitive: ir.LanguageObject, TypeMappings: map[string]string{"sql": "JSONB"}}
	ping := schema.Types["Ping"]
	ping.Fields = append(ping.Fields, &ir.FieldDef{Name: "items", TypeRef: ir.TypeRef{Name: "Generic.JSON", IsArray: true}})
	output, err := Generate(schema, Options{SchemaName: "fixture-queue-db", Clock: codegen.FixedClock(time.Unix(0, 0).UTC())})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile(filepath.Join(dir, QueuesFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"Queue Ping is left out: field items is a list of JSON values, which a queue's message does not hold yet; hold it in a @jsonField type.",
		"import type { OrderChanged, OrderPlaced, StockChecked, StockMoved, SyncRequested } from './types';",
		"export const orderPlacedQueue: QueueDefinition<OrderPlaced> = {",
	} {
		if !strings.Contains(string(text), want) {
			t.Errorf("queues.ts lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(string(text), "pingQueue") {
		t.Errorf("queues.ts writes the queue it leaves out:\n%s", text)
	}
}

// TestQueueFieldShapes: a JSON field carries the kind of JSON value its
// type holds, which a claim holds the row to as Go's and Rust's types do:
// an object for a @jsonField type, a struct or a map, a list for a list of
// them or a list of lists, and none for a JSON scalar, which holds any
// value, or a column that is not JSON.
func TestQueueFieldShapes(t *testing.T) {
	schema := ir.NewSchema("shapes-db", ir.SchemaKindDB)
	schema.Types["Address"] = &ir.TypeDef{Name: "Address", Role: ir.RoleEmbeddedStruct, JsonField: true}
	sqlTypes := map[string]string{"Generic.JSON": "JSONB", "string": "TEXT"}
	for _, tc := range []struct {
		field *ir.FieldDef
		json  bool
		shape string
	}{
		{&ir.FieldDef{Name: "shipTo", TypeRef: ir.TypeRef{Name: "Address"}}, true, "object"},
		{&ir.FieldDef{Name: "stops", TypeRef: ir.TypeRef{Name: "Address", IsArray: true}}, true, "list"},
		{&ir.FieldDef{Name: "labels", TypeRef: ir.TypeRef{Name: "string", IsMap: true}}, true, "object"},
		{&ir.FieldDef{Name: "grid", TypeRef: ir.TypeRef{Name: "string", IsArray: true, IsArrayOfArrays: true}}, true, "list"},
		{&ir.FieldDef{Name: "detail", TypeRef: ir.TypeRef{Name: "Generic.JSON"}}, true, ""},
		{&ir.FieldDef{Name: "note", TypeRef: ir.TypeRef{Name: "string"}}, false, ""},
	} {
		field, unsupported := queueField(schema, tc.field, sqlTypes)
		if unsupported != "" || field.JSON != tc.json || field.Shape != tc.shape {
			t.Errorf("field %s: JSON %v, shape %q (%s); want JSON %v, shape %q", tc.field.Name, field.JSON, field.Shape, unsupported, tc.json, tc.shape)
		}
	}
}

// TestQueueDefaultNowTypeAndField checks that a @queue message with
// Default<T, "now"> fields marks defaultNow: true on those fields and exports
// an Enqueue helper type where those fields are optional while keeping M
// required on claimed messages (#667).
func TestQueueDefaultNowTypeAndField(t *testing.T) {
	schema := ir.NewSchema("clock-db", ir.SchemaKindDB)
	schema.Scalars["Temporal.DateTime"] = &ir.ScalarDef{Name: "Temporal.DateTime", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "TIMESTAMPTZ"}}
	schema.Scalars["Temporal.Date"] = &ir.ScalarDef{Name: "Temporal.Date", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "DATE"}}
	schema.Scalars["Temporal.Time"] = &ir.ScalarDef{Name: "Temporal.Time", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "TIME"}}
	now := codegen.DefaultNow
	schema.Types["Stamped"] = &ir.TypeDef{
		Name:  "Stamped",
		Role:  ir.RoleEmbeddedStruct,
		Queue: &ir.QueueDef{},
		Fields: []*ir.FieldDef{
			{Name: "label", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "at", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}, Required: true, Default: &now},
			{Name: "on", TypeRef: ir.TypeRef{Name: "Temporal.Date"}, Required: true, Default: &now},
			{Name: "clock", TypeRef: ir.TypeRef{Name: "Temporal.Time"}, Required: true, Default: &now},
		},
	}
	output, err := Generate(schema, Options{SchemaName: "clock-db", SQLite: true, Clock: codegen.FixedClock(time.Unix(0, 0).UTC())})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile(filepath.Join(dir, QueuesFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`export type StampedEnqueue = Omit<Stamped, "at" | "on" | "clock"> & Partial<Pick<Stamped, "at" | "on" | "clock">>;`,
		`export const stampedQueue: QueueDefinition<Stamped, StampedEnqueue> = {`,
		`{ name: "at", column: "at", defaultNow: true, timestamp: true }`,
		`{ name: "on", column: "\"on\"", defaultNow: true }`,
		`{ name: "clock", column: "clock", defaultNow: true }`,
	} {
		if !strings.Contains(string(text), want) {
			t.Errorf("queues.ts lacks %q:\n%s", want, text)
		}
	}
}

// TestQueuesDecimalsAndVectors checks that queues.ts emits numeric, vector and
// dimensions marks, supports decimals on SQLite, and refuses vectors on SQLite.
func TestQueuesDecimalsAndVectors(t *testing.T) {
	dims := 3
	schema := ir.NewSchema("vec-queue-db", ir.SchemaKindDB)
	schema.Scalars["Generic.Decimal"] = &ir.ScalarDef{Name: "Generic.Decimal", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "NUMERIC"}}
	schema.Scalars["Embedding.Vector"] = &ir.ScalarDef{Name: "Embedding.Vector", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"json_schema": "array"}}
	schema.Types["PriceQuoted"] = &ir.TypeDef{
		Name:  "PriceQuoted",
		Role:  ir.RoleEmbeddedStruct,
		Queue: &ir.QueueDef{},
		Fields: []*ir.FieldDef{
			{Name: "rate", TypeRef: ir.TypeRef{Name: "Generic.Decimal"}, Required: true},
			{Name: "tiers", TypeRef: ir.TypeRef{Name: "Generic.Decimal", IsArray: true}},
		},
	}
	schema.Types["EmbedJob"] = &ir.TypeDef{
		Name:  "EmbedJob",
		Role:  ir.RoleEmbeddedStruct,
		Queue: &ir.QueueDef{},
		Fields: []*ir.FieldDef{
			{Name: "embedding", TypeRef: ir.TypeRef{Name: "Embedding.Vector"}, Required: true, ValueRules: ir.ValueRules{ValidateDimensions: &dims}},
			{Name: "chunks", TypeRef: ir.TypeRef{Name: "Embedding.Vector", IsArray: true}, ValueRules: ir.ValueRules{ValidateDimensions: &dims}},
		},
	}

	queues, err := TypeScriptQueues(schema, true)
	if err != nil {
		t.Fatal(err)
	}
	byName := make(map[string]QueueInfo, len(queues))
	for _, q := range queues {
		byName[q.Name] = q
	}
	if q := byName["PriceQuoted"]; q.SQLiteStatements == nil || q.SQLiteUnsupported != "" {
		t.Errorf("PriceQuoted SQLite = (%v, %q), want supported", q.SQLiteStatements, q.SQLiteUnsupported)
	}
	if q := byName["EmbedJob"]; q.SQLiteStatements != nil || !strings.Contains(q.SQLiteUnsupported, "VECTOR") {
		t.Errorf("EmbedJob SQLite = (%v, %q), want VECTOR refusal", q.SQLiteStatements, q.SQLiteUnsupported)
	}

	output, err := Generate(schema, Options{SchemaName: "vec-queue-db", SQLite: true, Clock: codegen.FixedClock(time.Unix(0, 0).UTC())})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatal(err)
	}
	text, err := os.ReadFile(filepath.Join(dir, QueuesFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`{ name: "rate", column: "rate", numeric: true }`,
		`{ name: "tiers", column: "tiers", list: true, numeric: true }`,
		`{ name: "embedding", column: "embedding", vector: true, dimensions: 3 }`,
		`{ name: "chunks", column: "chunks", list: true, vector: true, dimensions: 3 }`,
		`Queue EmbedJob has no statements on SQLite: its field embedding is a VECTOR column`,
	} {
		if !strings.Contains(string(text), want) {
			t.Errorf("queues.ts lacks %q:\n%s", want, text)
		}
	}
}
