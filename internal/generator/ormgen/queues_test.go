package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestQueuesHoldALocationAndADuration: DeliveryPlanned of
// fixture-queue-geo-db holds locations, durations, and lists of each
// (POINT, INTERVAL, POINT[], INTERVAL[]), each required and optional, while
// IntervalsPlanned holds only duration lists (INTERVAL[]) so it also runs on
// SQLite. The ORM converts locations through pgtype.Point / []pgtype.Point
// and durations through time.Duration / []*time.Duration, refuses POINT and
// POINT[] on SQLite, and still refuses Generic.JSON[] and unions (D53,
// amended).
func TestQueuesHoldALocationAndADuration(t *testing.T) {
	load := func() *ir.Schema {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, queueGeoFixture))
		if err != nil {
			t.Fatal(err)
		}
		return schema
	}
	generate := func(schema *ir.Schema, sqlite bool) (*ORMOutput, error) {
		return Generate(schema, Options{
			SchemaName:  queueGeoFixture,
			ModulePath:  "example.com/schemas/orm/" + queueGeoFixture,
			TypesModule: "example.com/schemas/types/go/" + queueGeoFixture,
			SQLite:      sqlite,
			Clock:       codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		})
	}
	output, err := generate(load(), true)
	if err != nil {
		t.Fatal(err)
	}
	byName := make(map[string]Queue, len(output.Queues))
	for _, q := range output.Queues {
		byName[q.Name] = q
	}
	delivery, ok := byName["DeliveryPlanned"]
	if !ok {
		t.Fatalf("queues = %+v, want DeliveryPlanned", output.Queues)
	}
	intervals, ok := byName["IntervalsPlanned"]
	if !ok {
		t.Fatalf("queues = %+v, want IntervalsPlanned", output.Queues)
	}

	type wantField struct {
		point, pointList, interval, intervalList bool
		scanTemp                                 string
	}
	want := map[string]wantField{
		"dropAt":  {point: true, scanTemp: "pgtype.Point"},
		"wait":    {interval: true, scanTemp: "time.Duration"},
		"meetAt":  {point: true, scanTemp: "pgtype.Point"},
		"grace":   {interval: true, scanTemp: "*time.Duration"},
		"stops":   {pointList: true, scanTemp: "[]pgtype.Point"},
		"splits":  {intervalList: true, scanTemp: "[]*time.Duration"},
		"detours": {pointList: true, scanTemp: "[]pgtype.Point"},
		"pauses":  {intervalList: true, scanTemp: "[]*time.Duration"},
	}
	for _, f := range delivery.Fields {
		if f.Name == "orderId" {
			continue
		}
		w, ok := want[f.Name]
		if !ok {
			t.Errorf("unexpected field %s on DeliveryPlanned", f.Name)
			continue
		}
		if f.IsGeoPoint != w.point || f.IsGeoPointList != w.pointList || f.IsInterval != w.interval || f.IsIntervalList != w.intervalList || f.QueueScanTemp() != w.scanTemp {
			t.Errorf("field %s: point=%t pointList=%t interval=%t intervalList=%t scanTemp=%q; want %+v",
				f.Name, f.IsGeoPoint, f.IsGeoPointList, f.IsInterval, f.IsIntervalList, f.QueueScanTemp(), w)
		}
	}
	if !output.QueuesImportPgtype() {
		t.Error("queues.go converts locations through pgtype, which it does not import")
	}
	if !delivery.HasInterval() || !intervals.HasInterval() {
		t.Errorf("HasInterval: DeliveryPlanned=%t, IntervalsPlanned=%t; want both true", delivery.HasInterval(), intervals.HasInterval())
	}
	if delivery.SQLiteStatements != nil || !strings.Contains(delivery.SQLiteUnsupported, "POINT") {
		t.Errorf("DeliveryPlanned on SQLite: statements=%v unsupported=%q; want nil and POINT refusal", delivery.SQLiteStatements, delivery.SQLiteUnsupported)
	}
	if intervals.SQLiteStatements == nil || intervals.SQLiteUnsupported != "" {
		t.Fatalf("IntervalsPlanned on SQLite: statements=%v unsupported=%q; want statements", intervals.SQLiteStatements, intervals.SQLiteUnsupported)
	}
	for _, sf := range intervals.SQLiteFields {
		if sf.Name == "orderId" {
			continue
		}
		if !sf.List || !sf.Interval {
			t.Errorf("IntervalsPlanned SQLite field %s = %+v; want List=true, Interval=true", sf.Name, sf)
		}
	}

	// Verify generated Go queue and helper code emits list conversions and scans.
	dir := t.TempDir()
	gen := codegen.NewFileGenerator(templatesFS, templateFuncs())
	for tmpl, file := range map[string]string{
		"queues.tmpl":        "queues.go",
		"queues_sqlite.tmpl": "queues_sqlite.go",
		"utils.tmpl":         "utils.go",
	} {
		if err := generateFile(gen, tmpl, filepath.Join(dir, file), output); err != nil {
			t.Fatalf("render %s: %v", file, err)
		}
	}
	queuesGo, err := os.ReadFile(filepath.Join(dir, "queues.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, snippet := range []string{
		"values = append(values, geoLocationPoints(msg.Stops))",
		"values = append(values, intervalList(msg.Splits))",
		"values = append(values, geoLocationPoints(msg.Detours))",
		"values = append(values, intervalList(msg.Pauses))",
		`copyGeoLocationPoints("stops", tempStops, &msg.Stops)`,
		`copyIntervalElements("splits", tempSplits, &msg.Splits)`,
		`copyGeoLocationPoints("detours", tempDetours, &msg.Detours)`,
		`copyIntervalElements("pauses", tempPauses, &msg.Pauses)`,
	} {
		if !strings.Contains(string(queuesGo), snippet) {
			t.Errorf("queues.go lacks %q", snippet)
		}
	}
	utilsGo, err := os.ReadFile(filepath.Join(dir, "utils.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, snippet := range []string{
		"func geoLocationPoints(",
		"func copyGeoLocationPoints(",
		"func intervalList[",
		"func copyIntervalElements[",
	} {
		if !strings.Contains(string(utilsGo), snippet) {
			t.Errorf("utils.go lacks %q", snippet)
		}
	}
	sqliteGo, err := os.ReadFile(filepath.Join(dir, "queues_sqlite.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, snippet := range []string{
		`{Member: "splits", Quoted: ` + "`splits`" + `, List: true, Interval: true}`,
		`{Member: "pauses", Quoted: ` + "`pauses`" + `, List: true, Interval: true}`,
	} {
		if !strings.Contains(string(sqliteGo), snippet) {
			t.Errorf("queues_sqlite.go lacks %q", snippet)
		}
	}

	// A queue with only a POINT[] list (no scalar POINT) still imports pgtype
	// and is still refused on SQLite.
	pointListOnly := load()
	delete(pointListOnly.Types, "DeliveryPlanned")
	delete(pointListOnly.Types, "IntervalsPlanned")
	pointListOnly.Types["RoutePlanned"] = &ir.TypeDef{
		Name:  "RoutePlanned",
		Role:  ir.RoleEmbeddedStruct,
		Queue: &ir.QueueDef{},
		Fields: []*ir.FieldDef{
			{Name: "stops", TypeRef: ir.TypeRef{Name: "Geo.Location", IsArray: true}, Required: true},
		},
	}
	pointListOut, err := generate(pointListOnly, true)
	if err != nil {
		t.Fatal(err)
	}
	if !pointListOut.QueuesImportPgtype() {
		t.Error("queue with only POINT[] must import pgtype")
	}
	if len(pointListOut.Queues) != 1 || pointListOut.Queues[0].SQLiteStatements != nil || !strings.Contains(pointListOut.Queues[0].SQLiteUnsupported, "POINT") {
		t.Errorf("POINT[]-only queue on SQLite = %+v; want POINT refusal", pointListOut.Queues)
	}

	// Unsupported field kinds (Generic.JSON[] and unions) are still refused.
	schemaJSONList := load()
	schemaJSONList.Scalars["Generic.JSON"] = &ir.ScalarDef{
		Name:              "Generic.JSON",
		LanguagePrimitive: ir.LanguageString,
		TypeMappings:      map[string]string{"sql": "JSONB", "json_schema": ir.JSONSchemaAnyType},
	}
	schemaJSONList.Types["DeliveryPlanned"].Fields = append(schemaJSONList.Types["DeliveryPlanned"].Fields, &ir.FieldDef{
		Name: "items", TypeRef: ir.TypeRef{Name: "Generic.JSON", IsArray: true}, Required: true,
	})
	if _, err := generate(schemaJSONList, false); err == nil || !strings.Contains(err.Error(), "queue DeliveryPlanned: field items is a list of Generic.JSON values") {
		t.Errorf("Generate with Generic.JSON[] = %v, want refusal", err)
	}
}

// TestQueuesHoldDecimalsAndVectors checks that @queue messages carry
// Generic.Decimal (both Postgres and SQLite) and Embedding.Vector /
// Embedding.Vector[] (Postgres with vector helpers in nearest.go, and refused
// on SQLite).
func TestQueuesHoldDecimalsAndVectors(t *testing.T) {
	dims := 3
	schema := ir.NewSchema("vec-queue-db", ir.SchemaKindDB)
	schema.Scalars["Identity.UUID"] = &ir.ScalarDef{
		Name:              "Identity.UUID",
		LanguagePrimitive: ir.LanguageString,
		TypeMappings:      map[string]string{"sql": "UUID"},
	}
	schema.Scalars["Generic.Decimal"] = &ir.ScalarDef{
		Name:              "Generic.Decimal",
		LanguagePrimitive: ir.LanguageString,
		TypeMappings:      map[string]string{"sql": "NUMERIC"},
	}
	schema.Scalars["Embedding.Vector"] = &ir.ScalarDef{
		Name:              "Embedding.Vector",
		LanguagePrimitive: ir.LanguageString,
		TypeMappings:      map[string]string{"json_schema": "array"},
	}
	schema.Types["PriceQuoted"] = &ir.TypeDef{
		Name:  "PriceQuoted",
		Role:  ir.RoleEmbeddedStruct,
		Queue: &ir.QueueDef{},
		Fields: []*ir.FieldDef{
			{Name: "rate", TypeRef: ir.TypeRef{Name: "Generic.Decimal"}, Required: true},
			{Name: "limit", TypeRef: ir.TypeRef{Name: "Generic.Decimal"}},
			{Name: "tiers", TypeRef: ir.TypeRef{Name: "Generic.Decimal", IsArray: true}, Required: true},
		},
	}
	schema.Types["EmbedJob"] = &ir.TypeDef{
		Name:  "EmbedJob",
		Role:  ir.RoleEmbeddedStruct,
		Queue: &ir.QueueDef{},
		Fields: []*ir.FieldDef{
			{Name: "rate", TypeRef: ir.TypeRef{Name: "Generic.Decimal"}, Required: true},
			{Name: "embedding", TypeRef: ir.TypeRef{Name: "Embedding.Vector"}, Required: true, ValueRules: ir.ValueRules{ValidateDimensions: &dims}},
			{Name: "alt", TypeRef: ir.TypeRef{Name: "Embedding.Vector"}, ValueRules: ir.ValueRules{ValidateDimensions: &dims}},
			{Name: "chunks", TypeRef: ir.TypeRef{Name: "Embedding.Vector", IsArray: true}, Required: true, ValueRules: ir.ValueRules{ValidateDimensions: &dims}},
		},
	}

	output, err := Generate(schema, Options{
		SchemaName:  "vec-queue-db",
		ModulePath:  "example.com/schemas/orm/vec-queue-db",
		TypesModule: "example.com/schemas/types/go/vec-queue-db",
		SQLite:      true,
		Clock:       codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !output.HasVectors || output.HasNearest || !output.HasVectorLists {
		t.Fatalf("flags: HasVectors=%v HasNearest=%v HasVectorLists=%v; want true, false, true",
			output.HasVectors, output.HasNearest, output.HasVectorLists)
	}
	byName := make(map[string]Queue, len(output.Queues))
	for _, q := range output.Queues {
		byName[q.Name] = q
	}
	price := byName["PriceQuoted"]
	if price.SQLiteStatements == nil || price.SQLiteUnsupported != "" {
		t.Fatalf("PriceQuoted on SQLite: statements=%v unsupported=%q; want supported", price.SQLiteStatements, price.SQLiteUnsupported)
	}
	for _, sf := range price.SQLiteFields {
		if !sf.Numeric {
			t.Errorf("PriceQuoted SQLite field %s = %+v; want Numeric=true", sf.Name, sf)
		}
	}
	embed := byName["EmbedJob"]
	// A vector, or a list of them, is the JSON text of its numbers on
	// SQLite (#662): the queue holds it, as JSON.
	if embed.SQLiteStatements == nil || embed.SQLiteUnsupported != "" {
		t.Fatalf("EmbedJob on SQLite: statements=%v unsupported=%q; want supported", embed.SQLiteStatements, embed.SQLiteUnsupported)
	}
	for _, sf := range embed.SQLiteFields {
		vector := sf.Name == "embedding" || sf.Name == "alt" || sf.Name == "chunks"
		if vector && (!sf.JSON || sf.List) {
			t.Errorf("EmbedJob SQLite field %s = %+v; want JSON=true, List=false", sf.Name, sf)
		}
	}

	dir := t.TempDir()
	gen := codegen.NewFileGenerator(templatesFS, templateFuncs())
	for tmpl, file := range map[string]string{
		"queues.tmpl":        "queues.go",
		"queues_sqlite.tmpl": "queues_sqlite.go",
		"nearest.tmpl":       "nearest.go",
	} {
		if err := generateFile(gen, tmpl, filepath.Join(dir, file), output); err != nil {
			t.Fatalf("render %s: %v", file, err)
		}
	}
	queuesGo, err := os.ReadFile(filepath.Join(dir, "queues.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, snippet := range []string{
		"values = append(values, vectorValue(msg.Embedding))",
		"values = append(values, vectorValue(*msg.Alt))",
		"values = append(values, vectorListValue(msg.Chunks))",
		"vectorScanner{&msg.Embedding}",
		"vectorPtrScanner{&msg.Alt}",
		`vectorListScanner{field: "chunks", dst: &msg.Chunks}`,
	} {
		if !strings.Contains(string(queuesGo), snippet) {
			t.Errorf("queues.go lacks %q", snippet)
		}
	}
	nearestGo, err := os.ReadFile(filepath.Join(dir, "nearest.go"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(nearestGo), `"context"`) || strings.Contains(string(nearestGo), `pgx/v5`) {
		t.Errorf("nearest.go without table vectors should not import context or pgx:\n%s", nearestGo)
	}
	for _, snippet := range []string{"func vectorValue(", "func vectorListValue(", "func parseVectorArrayText("} {
		if !strings.Contains(string(nearestGo), snippet) {
			t.Errorf("nearest.go lacks %q", snippet)
		}
	}
	sqliteGo, err := os.ReadFile(filepath.Join(dir, "queues_sqlite.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(sqliteGo), `{Member: "rate", Quoted: `+"`rate`"+`, Numeric: true}`) {
		t.Errorf("queues_sqlite.go lacks numeric mark:\n%s", sqliteGo)
	}
}
