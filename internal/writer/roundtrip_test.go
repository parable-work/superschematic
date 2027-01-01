package writer

import (
	"encoding/json"
	"fmt"
	"github.com/parable-work/superschematic/internal/testpaths"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// roundtripFixture is one service of the round-trip corpus.
type roundtripFixture struct {
	name string

	// dir is the fixture service directory relative to this package.
	dir string

	// native is the format the fixture is authored in.
	native Format

	// skipTSReason names the IR content that has no TypeScript authoring
	// form, exempting the fixture from the TS leg. Empty means the fixture
	// is fully TS-expressible.
	skipTSReason string
}

const (
	tsFixtures   = "../loader/tsreader/testdata/services"
	dataFixtures = "../../loader/testdata/services"
)

var corpus = []roundtripFixture{
	{name: "fixture-db", dir: tsFixtures + "/fixture-db", native: FormatTS},
	// Covers the TS writer emitting every onDelete action, including the
	// space-containing "NO ACTION" quoting case, across all format legs.
	{name: "fixture-relation-ondelete", dir: tsFixtures + "/fixture-relation-ondelete", native: FormatTS},
	{name: "fixture-api", dir: tsFixtures + "/fixture-api", native: FormatTS},
	{name: "fixture-general", dir: tsFixtures + "/fixture-general", native: FormatTS},
	// Type-level decode decorators: the TS writer emits both.
	{name: "fixture-deny-unknown-fields", dir: tsFixtures + "/fixture-deny-unknown-fields", native: FormatTS},
	{name: "fixture-strict-json", dir: tsFixtures + "/fixture-strict-json", native: FormatTS},
	// The wire rules on fields: @writeNull, @omitEmpty and @orderedKeys,
	// alone and together.
	{name: "fixture-wire-rules", dir: tsFixtures + "/fixture-wire-rules", native: FormatTS},
	// @allowUnknownFields, and @webhook inputs (D87).
	{name: "fixture-webhooks-api", dir: tsFixtures + "/fixture-webhooks-api", native: FormatTS},
	// Operation @docs records in the data forms.
	{name: "fixture-docs", dir: tsFixtures + "/fixture-docs", native: FormatTS},
	// An API's @job classes (D52), which every form writes as the
	// schema's jobs, not as types.
	{name: "fixture-jobs-api", dir: tsFixtures + "/fixture-jobs-api", native: FormatTS},
	// A DB's @queue classes (D53), types that carry the queue, and an API's
	// @worker classes, which every form writes as the schema's workers,
	// each naming a queue it imports.
	{name: "fixture-queue-db", dir: tsFixtures + "/fixture-queue-db", native: FormatTS},
	{name: "fixture-queue-api", dir: tsFixtures + "/fixture-queue-api", native: FormatTS},
	// An API's @deriver classes (D74), which every form writes as the
	// schema's derivers, each naming the tables it fills.
	{name: "fixture-derived-api", dir: tsFixtures + "/fixture-derived-api", native: FormatTS},
	// An API's @app classes (D78), which every form writes as the schema's
	// apps, each with the extensions it names.
	{name: "fixture-app-api", dir: tsFixtures + "/fixture-app-api", native: FormatTS},
	// Operation @mcp, @icon and @docs replay keys in the data forms.
	{name: "fixture-mcp", dir: tsFixtures + "/fixture-mcp", native: FormatTS},
	// SQL projection views: every row rule form, joins, @column in both
	// forms of the source and the collapse.
	{name: "fixture-projection", dir: tsFixtures + "/fixture-projection", native: FormatTS},
	// A projection without a pool, beside the tables (D90), over joins
	// through a joined table.
	{name: "fixture-finances-db", dir: tsFixtures + "/fixture-finances-db", native: FormatTS},
	// Arrays of arrays (T[][]) in a General type, a DB table and an API's
	// request body, argument and response.
	{name: "fixture-nested-arrays", dir: tsFixtures + "/fixture-nested-arrays", native: FormatTS},
	{name: "fixture-nested-arrays-db", dir: tsFixtures + "/fixture-nested-arrays-db", native: FormatTS},
	{name: "fixture-nested-arrays-api", dir: tsFixtures + "/fixture-nested-arrays-api", native: FormatTS},
	// A version graph: every format writes the declarations, not the types
	// and fields the loader expands them into, and reading them back
	// expands them to the same IR.
	{name: "fixture-version-graph-db", dir: tsFixtures + "/fixture-version-graph-db", native: FormatTS},
	// @optimistic tables and, in the graph above, @versioned({ exclude }).
	{name: "fixture-optimistic-db", dir: tsFixtures + "/fixture-optimistic-db", native: FormatTS},
	// The Mergeable trait (D147): every format writes it, the data forms
	// as the type's mergeable member.
	{name: "fixture-merge-db", dir: tsFixtures + "/fixture-merge-db", native: FormatTS},
	{name: "fixture-index-keys-db", dir: tsFixtures + "/fixture-index-keys-db", native: FormatTS},
	{name: "fixture-json-kinds-db", dir: tsFixtures + "/fixture-json-kinds-db", native: FormatTS},
	{name: "fixture-index-include-db", dir: tsFixtures + "/fixture-index-include-db", native: FormatTS},
	// The user model's traits (D50): every format writes User and
	// UserRole, and the JSON-native schema's tables share the traits'
	// names, so the TypeScript leg imports them under an alias.
	{name: "fixture-users-db", dir: tsFixtures + "/fixture-users-db", native: FormatTS},
	{name: "fixture-user-handles-json", dir: dataFixtures + "/fixture-user-handles-json", native: FormatJSON},
	// Service clauses on operations and sets (D37), in the data forms.
	{
		name: "fixture-service-auth-api", dir: tsFixtures + "/fixture-service-auth-api", native: FormatTS,
		skipTSReason: "@publicRoute has no TypeScript authoring form in the writer",
	},
	// @display on a type, beside its behaviors and its fields' titles and
	// icons (D48), from TypeScript and from JSON.
	{name: "fixture-display", dir: tsFixtures + "/fixture-display", native: FormatTS},
	{name: "fixture-display-json", dir: dataFixtures + "/fixture-display-json", native: FormatJSON},
	// @paginated on operations (D60), from TypeScript, and from JSON and
	// YAML, whose pages leave members unsaid for the loader to fill in.
	{name: "fixture-paged-api", dir: tsFixtures + "/fixture-paged-api", native: FormatTS},
	{name: "fixture-paged-api-json", dir: dataFixtures + "/fixture-paged-api-json", native: FormatJSON},
	{name: "fixture-paged-api-yaml", dir: dataFixtures + "/fixture-paged-api-yaml", native: FormatYAML},
	// RefersTo on fields and arguments, with and without its config, in a
	// list and under Validate and Nullable, and a SearchQuery argument
	// (D61, D62), from TypeScript, JSON and YAML.
	{name: "fixture-refs-api", dir: tsFixtures + "/fixture-refs-api", native: FormatTS},
	{name: "fixture-refs-api-json", dir: dataFixtures + "/fixture-refs-api-json", native: FormatJSON},
	{name: "fixture-refs-api-yaml", dir: dataFixtures + "/fixture-refs-api-yaml", native: FormatYAML},
	// A FileUpload field, bare and with its constraints, and FileDownload
	// results (D81), from TypeScript and from YAML.
	{name: "fixture-files-api", dir: tsFixtures + "/fixture-files-api", native: FormatTS},
	{name: "fixture-files-api-yaml", dir: dataFixtures + "/fixture-files-api-yaml", native: FormatYAML},
	// An @httpBinaryStream operation with its response headers (D167).
	{name: "fixture-stream-api", dir: tsFixtures + "/fixture-stream-api", native: FormatTS},
	// A relation's key on an @source type, with no @virtual, whose
	// reference the loader derives and no form writes (D61, amended).
	{name: "fixture-refs-keys-api", dir: tsFixtures + "/fixture-refs-keys-api", native: FormatTS},
	// RichText fields and @block classes, and an API's views of them
	// (#1348): no form writes the blocks' descriptions the loader fills in.
	{name: "fixture-rich-type-db", dir: tsFixtures + "/fixture-rich-type-db", native: FormatTS},
	{name: "fixture-rich-type-api", dir: tsFixtures + "/fixture-rich-type-api", native: FormatTS},
	// The bodies of updates, a batch of one and a restore, whose members
	// null is a value of (#1260).
	{name: "fixture-nulls-api", dir: tsFixtures + "/fixture-nulls-api", native: FormatTS},
	{name: "fixture-db-json", dir: dataFixtures + "/fixture-db-json", native: FormatJSON},
	{name: "fixture-db-yaml", dir: dataFixtures + "/fixture-db-yaml", native: FormatYAML},
	{name: "fixture-general-json", dir: dataFixtures + "/fixture-general-json", native: FormatJSON},
	{name: "fixture-general-yaml", dir: dataFixtures + "/fixture-general-yaml", native: FormatYAML},
	{
		name: "fixture-comments-yaml", dir: dataFixtures + "/fixture-comments-yaml", native: FormatYAML,
		skipTSReason: "schema-level comments and operation argument comments have no TypeScript authoring form",
	},
}

// TestRoundTrip is the closed-loop guarantee for the three formats: every
// corpus service, loaded in its native format, written to each other format,
// and re-loaded, produces equal IR -- comment metadata included. Re-loading
// runs the full reader pipeline, so every writer output also passes its
// format's validation (JSON Schema for the data forms, the compiler and walk
// for TypeScript).
//
// The TypeScript leg is carved out for fixtures whose IR carries content
// with no TypeScript authoring form (see skipTSReason); TestTSWriterRejects
// pins the loud failure for the pipeline case.
func TestRoundTrip(t *testing.T) {
	for _, fixture := range corpus {
		t.Run(fixture.name, func(t *testing.T) {
			schema, err := loader.LoadService(fixture.dir)
			if err != nil {
				t.Fatalf("loading native fixture: %v", err)
			}

			for _, target := range []Format{FormatTS, FormatJSON, FormatYAML} {
				if target == fixture.native {
					continue
				}
				t.Run(string(fixture.native)+"_to_"+string(target), func(t *testing.T) {
					if target == FormatTS && fixture.skipTSReason != "" {
						t.Skipf("TS leg carve-out: %s", fixture.skipTSReason)
					}
					// Data formats materialize @source lineage into the
					// imports block; expect that on the want side too.
					wantSchema := schema
					if target == FormatJSON || target == FormatYAML {
						wantSchema = withoutTableChecks(withSourceLineageImports(schema))
					}
					want := normalizeIR(t, wantSchema)
					deps := loader.WithDependencyLoader(func(name string) (*ir.Schema, error) {
						return loader.LoadService(filepath.Join(tsFixtures, name))
					})
					reloaded := writeAndReloadWith(t, schema, target, deps)
					got := normalizeIR(t, reloaded)
					if got != want {
						t.Errorf("IR mismatch after %s -> %s round trip\nwant:\n%s\ngot:\n%s",
							fixture.native, target, want, got)
					}
				})
			}
		})
	}
}

// TestTSWriterRoundTripsArraysOfArrays: the corpus skips the TS leg of a
// TS-native fixture, so this writes the nested-array fixtures back to
// TypeScript and reloads them. The writer spells T[][] as T[][]. The TS
// writer has no form for the APIInput role (the reader infers it from
// use), so the API fixture's input type is written as a plain struct and
// the reload is compared with the loaded original.
func TestTSWriterRoundTripsArraysOfArrays(t *testing.T) {
	for _, name := range []string{"fixture-nested-arrays", "fixture-nested-arrays-db", "fixture-nested-arrays-api"} {
		t.Run(name, func(t *testing.T) {
			schema, err := loader.LoadService(tsFixtures + "/" + name)
			if err != nil {
				t.Fatalf("loading fixture: %v", err)
			}
			want := normalizeIR(t, schema)
			written := writableAsTS(t, schema)
			if got := normalizeIR(t, writeAndReload(t, written, FormatTS)); got != want {
				t.Errorf("IR mismatch after TS -> TS round trip\nwant:\n%s\ngot:\n%s", want, got)
			}

			dir := t.TempDir()
			if _, err := WriteService(written, FormatTS, dir); err != nil {
				t.Fatal(err)
			}
			var source strings.Builder
			_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() && strings.HasSuffix(path, ".ts") {
					data, _ := os.ReadFile(path)
					source.Write(data)
				}
				return err
			})
			if !strings.Contains(source.String(), "[][]") || strings.Contains(source.String(), "[][][]") {
				t.Errorf("written TypeScript does not spell T[][]:\n%s", source.String())
			}
		})
	}
}

// TestTSWriterRoundTripsJobs: an API's jobs are written back to
// TypeScript as @job on an abstract class with no members, with each
// argument they set and their comments, and read back to the same jobs
// (D52).
func TestTSWriterRoundTripsJobs(t *testing.T) {
	schema, err := loader.LoadService(tsFixtures + "/fixture-jobs-api")
	if err != nil {
		t.Fatalf("loading fixture: %v", err)
	}
	if len(schema.Jobs) != 2 {
		t.Fatalf("jobs = %+v, want ShipOrders and ReindexOrders", schema.Jobs)
	}
	want := normalizeIR(t, schema)
	if got := normalizeIR(t, writeAndReload(t, schema, FormatTS)); got != want {
		t.Errorf("IR mismatch after TS -> TS round trip\nwant:\n%s\ngot:\n%s", want, got)
	}
	dir := t.TempDir()
	written, err := WriteService(schema, FormatTS, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(written) != 1 {
		t.Fatalf("wrote %v, want the one schema file", written)
	}
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(written[0])))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		`import { HttpMethod, job, rest } from "@superschematic/api";`,
		"// The warehouse's pick run: ships each placed order.\n" +
			`@job({ schedule: "*/15 * * * *", timeZone: "Europe/Paris", timeout: "5m", retries: 1 })` + "\nexport abstract class ShipOrders {}\n",
		"// Runs only on demand.\n@job()\nexport abstract class ReindexOrders {}\n",
	} {
		if !strings.Contains(string(data), line) {
			t.Errorf("written TypeScript lacks %q:\n%s", line, data)
		}
	}
}

// TestTSWriterRoundTripsProjectionOptions: the TS writer writes a view's
// sourceSchema (D126), replica (D121) and a set rule (D127), a join with
// no equality (D122)
// and a unique index whose nulls collide (D125), and the reader reads them
// back.
func TestTSWriterRoundTripsProjectionOptions(t *testing.T) {
	schema, err := loader.LoadService(tsFixtures + "/fixture-projection")
	if err != nil {
		t.Fatalf("loading fixture: %v", err)
	}
	def := schema.Types["AppPreference"].Projection
	def.SourceSchema = "archive"
	replica := false
	def.Replica = &replica
	def.Predicates = append([]*ir.ProjectionPredicate{{Column: "base.id", Setting: "app.preference_id"}}, def.Predicates...)
	def.Predicates = append(def.Predicates, &ir.ProjectionPredicate{Column: "base.id", InFunction: "app.visible_preference_ids", RequiredSettings: []string{"app.user_id"}})
	for _, j := range def.Joins {
		if j.Alias == "channel" {
			j.On = nil
		}
	}
	pref := schema.Types["Preference"]
	pref.Indexes = append(pref.Indexes, ir.IndexDef{Keys: ir.IndexKeys("account", "slotKey"), Name: "one_slot", Unique: true, NullsNotDistinct: true})
	// The TS writer has no form for a default on Generic.Int64; the fixture's
	// revision default is not what this test is about.
	for _, fd := range pref.Fields {
		if fd.TypeRef.Name == "Generic.Int64" {
			fd.Default = nil
		}
	}
	want := normalizeIR(t, schema)
	if got := normalizeIR(t, writeAndReload(t, schema, FormatTS)); got != want {
		t.Errorf("IR mismatch after TS -> TS round trip\nwant:\n%s\ngot:\n%s", want, got)
	}
}

// TestTSWriterRoundTripsKeyedQueuesAndTriggers: the TS writer writes a
// queue's key, onDuplicate and serialize and a table's @enqueueOnChange
// (D80), the queue's class before a table that names it, which TypeScript
// needs, whatever their names' order, and the reader reads them back.
func TestTSWriterRoundTripsKeyedQueuesAndTriggers(t *testing.T) {
	schema, err := loader.LoadService(tsFixtures + "/fixture-queue-db")
	if err != nil {
		t.Fatalf("loading fixture: %v", err)
	}
	// A queue whose name sorts after a table of its file that names it, and
	// a table of another file that names it.
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	schema.Types["ZQueue"] = &ir.TypeDef{Name: "ZQueue", Owner: "src/changes.schema", Role: ir.RoleEmbeddedStruct, Queue: &ir.QueueDef{Key: "orderId", OnDuplicate: "skip"},
		Fields: []*ir.FieldDef{{Name: "orderId", TypeRef: uuid, Required: true}}}
	schema.Types["Aisle"] = &ir.TypeDef{Name: "Aisle", Owner: "src/changes.schema", Role: ir.RoleDBTable,
		Fields:          []*ir.FieldDef{{Name: "id", TypeRef: uuid, Required: true, Key: true}},
		EnqueueOnChange: []*ir.EnqueueOnChange{{Queue: "ZQueue", On: []string{"delete"}, Message: map[string]string{"orderId": "id"}}}}
	schema.Types["Order"].EnqueueOnChange = []*ir.EnqueueOnChange{{Queue: "ZQueue", On: []string{"insert"}, Message: map[string]string{"orderId": "id"}}}
	want := normalizeIR(t, schema)
	if got := normalizeIR(t, writeAndReload(t, schema, FormatTS)); got != want {
		t.Errorf("IR mismatch after TS -> TS round trip\nwant:\n%s\ngot:\n%s", want, got)
	}
	dir := t.TempDir()
	if _, err := WriteService(schema, FormatTS, dir); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(dir, "src", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	changes, orders := read("changes.schema.ts"), read("orders.schema.ts")
	for file, lines := range map[string][]string{
		changes: {
			`@queue({ key: "orderId", onDuplicate: "replace", serialize: true })`,
			`@enqueueOnChange(OrderChanged, { on: ["insert", "update", "delete"], fields: ["product", "quantity"], when: [{ field: "product", notNull: true }], message: { lineId: "id", orderId: "order" } })`,
			`@enqueueOnChange(ZQueue, { on: ["delete"], message: { orderId: "id" } })`,
		},
		orders: {
			`ZQueue } from "./changes.schema";`,
			`@enqueueOnChange(ZQueue, { on: ["insert"], message: { orderId: "id" } })`,
		},
	} {
		for _, line := range lines {
			if !strings.Contains(file, line) {
				t.Errorf("written TypeScript lacks %q:\n%s", line, file)
			}
		}
	}
	if strings.Index(changes, "class ZQueue") > strings.Index(changes, "class Aisle") {
		t.Errorf("the written TypeScript declares Aisle before ZQueue, which its decorator names:\n%s", changes)
	}
}

// writableAsTS returns a copy of schema whose APIInput types are plain
// structs, the form the TS writer emits and the reader re-classifies.
func writableAsTS(t *testing.T, schema *ir.Schema) *ir.Schema {
	t.Helper()
	data, err := json.Marshal(schema)
	if err != nil {
		t.Fatal(err)
	}
	var clone ir.Schema
	if err := json.Unmarshal(data, &clone); err != nil {
		t.Fatal(err)
	}
	for _, td := range clone.Types {
		if td.Role == ir.RoleAPIInput {
			td.Role = ir.RoleEmbeddedStruct
		}
	}
	return &clone
}

// TestWriteJSONSourceLineageImports: a TS-authored @source with no
// schema.Imports still writes a JSON imports entry so reload can stand
// the SourceRef without ExternalTypes.
func TestWriteJSONSourceLineageImports(t *testing.T) {
	schema, err := loader.LoadService(tsFixtures + "/fixture-api")
	if err != nil {
		t.Fatalf("loading fixture-api: %v", err)
	}
	for _, imp := range schema.Imports {
		if strings.Contains(imp.Package, "fixture-db") {
			t.Fatalf("precondition: fixture-db must not be in schema.Imports; got %+v", schema.Imports)
		}
	}
	if schema.Types["TenantView"] == nil || schema.Types["TenantView"].Source == nil {
		t.Fatal("precondition: TenantView.@source missing")
	}

	reloaded := writeAndReload(t, schema, FormatJSON)
	found := false
	for _, imp := range reloaded.Imports {
		if imp.Package != "@schemas/fixture-db" {
			continue
		}
		for _, name := range imp.Types {
			if name == "Tenant" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("reloaded JSON missing fixture-db.Tenant import; got %+v", reloaded.Imports)
	}
	if reloaded.Types["TenantView"] == nil || reloaded.Types["TenantView"].Source == nil {
		t.Fatal("TenantView.@source lost after JSON round trip")
	}
	if got := reloaded.Types["TenantView"].Source.Target; got != "fixture-db.Tenant" {
		t.Fatalf("Source.Target = %q, want fixture-db.Tenant", got)
	}
}

// TestRoundTripYAMLThroughJSON closes the explicit YAML -> JSON -> YAML
// path: native YAML comments survive conversion to JSON (as "comment"
// properties) and back to native YAML comments.
func TestRoundTripYAMLThroughJSON(t *testing.T) {
	schema, err := loader.LoadService(dataFixtures + "/fixture-comments-yaml")
	if err != nil {
		t.Fatalf("loading fixture: %v", err)
	}

	asJSON := writeAndReload(t, schema, FormatJSON)
	backToYAML := writeAndReload(t, asJSON, FormatYAML)

	want := normalizeIR(t, schema)
	got := normalizeIR(t, backToYAML)
	if got != want {
		t.Fatalf("IR mismatch after yaml -> json -> yaml\nwant:\n%s\ngot:\n%s", want, got)
	}

	// Spot-check that the comparison actually covered comment metadata at
	// every position.
	if backToYAML.Comment != "Widget catalog schema, exercising comment metadata on every node position." {
		t.Errorf("schema comment = %q", backToYAML.Comment)
	}
	widget := backToYAML.Types["Widget"]
	if widget.Comment != "A catalog widget." {
		t.Errorf("type comment = %q", widget.Comment)
	}
	if widget.Fields[0].Comment != "Primary identifier." {
		t.Errorf("field comment = %q", widget.Fields[0].Comment)
	}
	if backToYAML.Enums["WidgetStatus"].Values[1].Comment != "Hidden from the catalog." {
		t.Errorf("enum value comment = %q", backToYAML.Enums["WidgetStatus"].Values[1].Comment)
	}
	if backToYAML.Unions["CatalogEntry"].Comment != "Anything a catalog entry can point at." {
		t.Errorf("union comment = %q", backToYAML.Unions["CatalogEntry"].Comment)
	}
	if backToYAML.Scalars["Identity.UUID"].Comment != "Canonical widget identifier scalar." {
		t.Errorf("scalar comment = %q", backToYAML.Scalars["Identity.UUID"].Comment)
	}
	set := backToYAML.OperationSets[0]
	if set.Comment != "Read operations for widgets." {
		t.Errorf("operation set comment = %q", set.Comment)
	}
	if set.Operations[0].Comment != "Fetch one widget by id." {
		t.Errorf("operation comment = %q", set.Operations[0].Comment)
	}
	if set.Operations[0].Arguments[0].Comment != "The widget identifier." {
		t.Errorf("argument comment = %q", set.Operations[0].Arguments[0].Comment)
	}
}

func TestTSWriterEmitsConfiguredVersionedDecorator(t *testing.T) {
	retentionDays := 90
	schema := ir.NewSchema("fixture-db", ir.SchemaKindDB)
	schema.Types["Tenant"] = &ir.TypeDef{
		Name:      "Tenant",
		Owner:     "src/tenant.schema.ts",
		Role:      ir.RoleDBTable,
		Versioned: true,
		VersionedConfig: &ir.VersionedConfig{
			RetentionDays: &retentionDays,
			PartitionBy:   "month",
			PruneKeepReferencedBy: []*ir.PruneReference{{
				Table:         "commit_entry",
				KeyColumn:     "entity_id",
				VersionColumn: "entity_version",
			}},
		},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Key: true},
		},
	}

	dir := t.TempDir()
	if _, err := WriteService(schema, FormatTS, dir); err != nil {
		t.Fatalf("WriteService: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "src", "tenant.schema.ts"))
	if err != nil {
		t.Fatalf("reading TS output: %v", err)
	}
	if !strings.Contains(string(got), `@versioned({ retentionDays: 90, partitionBy: "month", pruneKeepReferencedBy: { table: "commit_entry", keyColumn: "entity_id", versionColumn: "entity_version" } })`) {
		t.Fatalf("TS output missing configured @versioned decorator:\n%s", got)
	}
}

func TestTSWriterEmitsTemporalFormatDecorator(t *testing.T) {
	schema := ir.NewSchema("fixture-general", ir.SchemaKindGeneral)
	schema.Types["Event"] = &ir.TypeDef{
		Name:  "Event",
		Owner: "src/event.schema.ts",
		Role:  ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{{
			Name:           "occurredAt",
			TypeRef:        ir.TypeRef{Name: "Temporal.DateTime"},
			Required:       true,
			TemporalFormat: "unix_millis",
		}},
	}

	dir := t.TempDir()
	if _, err := WriteService(schema, FormatTS, dir); err != nil {
		t.Fatalf("WriteService: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "src", "event.schema.ts"))
	if err != nil {
		t.Fatalf("reading TS output: %v", err)
	}
	for _, want := range []string{
		`import { temporalFormat } from "@superschematic/schema";`,
		`@temporalFormat("unix_millis")`,
	} {
		if !strings.Contains(string(got), want) {
			t.Fatalf("TS output missing %q:\n%s", want, got)
		}
	}
}

// TestTSWriterRoundTripsUIControl: a field's @uiControl hint is written as the
// decorator and read back into the same IR.
func TestTSWriterRoundTripsUIControl(t *testing.T) {
	schema := ir.NewSchema("fixture-general", ir.SchemaKindGeneral)
	schema.Types["Settings"] = &ir.TypeDef{
		Name:  "Settings",
		Owner: "src/settings.schema.ts",
		Role:  ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{{
			Name: "level", TypeRef: ir.TypeRef{Name: "number"}, Required: true,
			UIControl: "slider",
		}},
	}

	dir := t.TempDir()
	if _, err := WriteService(schema, FormatTS, dir); err != nil {
		t.Fatalf("WriteService: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "src", "settings.schema.ts"))
	if err != nil {
		t.Fatalf("reading TS output: %v", err)
	}
	if !strings.Contains(string(got), `@uiControl("slider")`) {
		t.Fatalf("TS output missing @uiControl:\n%s", got)
	}
	if got, want := normalizeIR(t, writeAndReload(t, schema, FormatTS)), normalizeIR(t, schema); got != want {
		t.Fatalf("IR changed after a TS round trip\nwant:\n%s\ngot:\n%s", want, got)
	}
}

// TestTSWriterEmitsMultiPinVersionedDecorator: a table pinned by more than one
// referencing table emits the array form. One pin keeps the object form so
// existing schema files round-trip byte-identical.
func TestTSWriterEmitsMultiPinVersionedDecorator(t *testing.T) {
	retentionDays := 90
	schema := ir.NewSchema("fixture-db", ir.SchemaKindDB)
	schema.Types["Tenant"] = &ir.TypeDef{
		Name:      "Tenant",
		Owner:     "src/tenant.schema.ts",
		Role:      ir.RoleDBTable,
		Versioned: true,
		VersionedConfig: &ir.VersionedConfig{
			RetentionDays: &retentionDays,
			PruneKeepReferencedBy: []*ir.PruneReference{
				{Table: "commit_entry", KeyColumn: "entity_id", VersionColumn: "entity_version"},
				{Table: "proposal_resolution", KeyColumn: "stash_id", VersionColumn: "stash_version"},
			},
		},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Key: true},
		},
	}

	dir := t.TempDir()
	if _, err := WriteService(schema, FormatTS, dir); err != nil {
		t.Fatalf("WriteService: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "src", "tenant.schema.ts"))
	if err != nil {
		t.Fatalf("reading TS output: %v", err)
	}
	want := `@versioned({ retentionDays: 90, pruneKeepReferencedBy: [{ table: "commit_entry", keyColumn: "entity_id", versionColumn: "entity_version" }, { table: "proposal_resolution", keyColumn: "stash_id", versionColumn: "stash_version" }] })`
	if !strings.Contains(string(got), want) {
		t.Fatalf("TS output missing multi-pin @versioned decorator:\n%s", got)
	}
}

// withoutTableChecks is schema without the checks its views and inputs take
// from a table of another service: a data form resolves no such class when
// the loader hands the checks on (verify.InheritChecks).
func withoutTableChecks(schema *ir.Schema) *ir.Schema {
	cp := *schema
	cp.Types = maps.Clone(schema.Types)
	for name, td := range schema.Types {
		own := *td
		own.Checks = slices.DeleteFunc(slices.Clone(td.Checks), func(c *ir.CheckDef) bool { return strings.Contains(c.From, ".") })
		cp.Types[name] = &own
	}
	return &cp
}

// writeAndReload writes a schema out in the target format into a temp
// service directory and loads it back through the full reader pipeline.
func writeAndReload(t *testing.T, schema *ir.Schema, target Format) *ir.Schema {
	t.Helper()
	return writeAndReloadWith(t, schema, target)
}

// writeAndReloadWith is writeAndReload with loader options for the reload.
func writeAndReloadWith(t *testing.T, schema *ir.Schema, target Format, opts ...loader.Option) *ir.Schema {
	t.Helper()
	dir := t.TempDir()
	if _, err := WriteService(schema, target, dir); err != nil {
		t.Fatalf("WriteService(%s): %v", target, err)
	}
	// Config/paths must cover SourceRef lineage imports that data formats
	// materialize into schema.Imports on reload.
	cfgSchema := withSourceLineageImports(schema)
	writeServiceConfig(t, dir, cfgSchema)
	if target == FormatTS {
		writeTSProject(t, dir, cfgSchema)
	}
	reloaded, err := loader.LoadService(dir, opts...)
	if err != nil {
		dumpService(t, dir)
		t.Fatalf("reloading %s output: %v", target, err)
	}
	return reloaded
}

// fixtureDependencyKinds maps the corpus's cross-service dependency names to
// their schema kinds, for the generated service configs (the verification
// pass requires every imported service to be a declared dependency).
var fixtureDependencyKinds = map[string]ir.SchemaKind{
	"fixture-db":           ir.SchemaKindDB,
	"fixture-queue-db":     ir.SchemaKindDB,
	"fixture-rich-type-db": ir.SchemaKindDB,
	"fixture-nulls-db":     ir.SchemaKindDB,
	"fixture-derived-db":   ir.SchemaKindDB,
	"fixture-tracker-db":   ir.SchemaKindDB,
	"web-db":               ir.SchemaKindDB,
	"fixture-cache-common": ir.SchemaKindGeneral,
}

// writeServiceConfig writes the minimal data-form service config, declaring
// a dependency for every cross-service import and service dependency the
// schema carries, and preserving authDb when set.
func writeServiceConfig(t *testing.T, dir string, schema *ir.Schema) {
	t.Helper()
	seen := map[string]bool{}
	var depEntries []string
	addDep := func(service string, kind ir.SchemaKind) {
		if seen[service] {
			return
		}
		seen[service] = true
		depEntries = append(depEntries, fmt.Sprintf("{\"name\": %q, \"kind\": %q}", service, kind))
	}
	for _, dep := range schema.Dependencies {
		addDep(dep.Name, dep.Kind)
	}
	for _, imp := range schema.Imports {
		service := imp.Package[strings.LastIndex(imp.Package, "/")+1:]
		kind, ok := fixtureDependencyKinds[service]
		if !ok {
			t.Fatalf("fixture imports unknown service %q; add it to fixtureDependencyKinds", service)
		}
		addDep(service, kind)
	}
	authDBLine := ""
	if schema.AuthDB != "" {
		authDBLine = fmt.Sprintf("  \"authDb\": %q,\n", schema.AuthDB)
	}
	cfg := fmt.Sprintf("{\n  \"name\": %q,\n  \"kind\": %q,\n%s  \"dependencies\": [%s],\n  \"outputs\": {}\n}\n",
		schema.Name, schema.Kind, authDBLine, strings.Join(depEntries, ", "))
	if err := os.WriteFile(filepath.Join(dir, "schema.config.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeTSProject writes the package.json and tsconfig.json a generated
// TypeScript service needs to compile: @superschematic/* toolchain packages resolve
// to this repo's authoring packages, and cross-service imports resolve to
// the original fixture services.
func writeTSProject(t *testing.T, dir string, schema *ir.Schema) {
	t.Helper()

	pkg := fmt.Sprintf("{\n  \"name\": %q,\n  \"private\": true\n}\n", "@schemas/"+schema.Name)
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(pkg), 0o644); err != nil {
		t.Fatal(err)
	}

	packagesDir, err := filepath.Abs("../../packages")
	if err != nil {
		t.Fatal(err)
	}
	servicesDir, err := filepath.Abs(tsFixtures)
	if err != nil {
		t.Fatal(err)
	}

	paths := make(map[string][]string)
	for _, name := range []string{"api", "db", "memory-store", "schema", "schema-config", "tasks"} {
		paths["@superschematic/"+name] = []string{filepath.ToSlash(filepath.Join(packagesDir, name, "src", "index.ts"))}
	}
	// superscalar is a dependency, not a packages/ member: it resolves to the
	// checkout scripts/superscalar-dep.sh stands up.
	paths["superscalar"] = []string{filepath.ToSlash(filepath.Join(testpaths.Local(t).ScalarTypeScript, "src", "index.ts"))}
	for _, imp := range schema.Imports {
		service := imp.Package[strings.LastIndex(imp.Package, "/")+1:]
		paths[imp.Package] = []string{filepath.ToSlash(filepath.Join(servicesDir, service, "src", "index.ts"))}
	}
	// A service clause's from names API services whose sentinels the
	// written source imports; they resolve to the fixture services too.
	for _, service := range serviceClauseNames(schema) {
		paths["@schemas/"+service] = []string{filepath.ToSlash(filepath.Join(servicesDir, service, "src", "index.ts"))}
	}

	tsconfig := map[string]any{
		"compilerOptions": map[string]any{
			"target":                       "ES2022",
			"module":                       "ESNext",
			"moduleResolution":             "Bundler",
			"lib":                          []string{"ES2022"},
			"strict":                       true,
			"strictPropertyInitialization": false,
			"experimentalDecorators":       true,
			"noEmit":                       true,
			"skipLibCheck":                 true,
			"baseUrl":                      ".",
			"paths":                        paths,
		},
		"include": []string{"src/**/*.ts"},
	}
	data, err := json.MarshalIndent(tsconfig, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tsconfig.json"), append(data, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// serviceClauseNames lists the services the schema's service clauses name
// in from.
func serviceClauseNames(schema *ir.Schema) []string {
	var names []string
	add := func(clause *ir.ServiceCallers) {
		if clause != nil {
			names = append(names, clause.From...)
		}
	}
	for _, set := range schema.OperationSets {
		add(set.ServiceCallers)
		for _, op := range set.Operations {
			add(op.ServiceCallers)
		}
	}
	return names
}

// normalizeIR renders a schema as comparison-stable JSON: Owner paths drop
// their format extension, so "src/tenant.schema.ts" and
// "src/tenant.schema.yaml" compare equal.
func normalizeIR(t *testing.T, schema *ir.Schema) string {
	t.Helper()
	// The IR's references (authDb, dependencies, calls) come from the
	// service config, which the writer does not write: writeServiceConfig
	// writes the config the reload reads, so they are left out.
	cp := *schema
	cp.AuthDB, cp.Dependencies, cp.Calls = "", nil, nil
	out, err := json.MarshalIndent(&cp, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(out)
	for _, ext := range []string{".schema.ts", ".schema.json", ".schema.yaml", ".schema.yml"} {
		s = strings.ReplaceAll(s, ext, ".schema")
	}
	return s
}

// dumpService prints the generated service files to aid debugging a failed
// reload.
func dumpService(t *testing.T, dir string) {
	t.Helper()
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, _ := os.ReadFile(path)
		rel, _ := filepath.Rel(dir, path)
		t.Logf("--- %s ---\n%s", rel, data)
		return nil
	})
}

// TestTSWriterRoundTripsVersionGraph: the corpus skips the TS leg of a
// TS-native fixture, so this writes the version graph fixture back to
// TypeScript and reloads it. The written file carries @versionGraph,
// @graphMember and @conflictUnit and none of the types, fields, indexes or
// prune pins the loader expands them into; reloading expands them again.
func TestTSWriterRoundTripsVersionGraph(t *testing.T) {
	schema, err := loader.LoadService(tsFixtures + "/fixture-version-graph-db")
	if err != nil {
		t.Fatalf("loading fixture: %v", err)
	}
	if schema.Types["RecipeRef"] == nil || schema.Enums["RecipeEntityKind"] == nil {
		t.Fatal("precondition: the loaded fixture has no expanded graph types")
	}
	want := normalizeIR(t, schema)
	if got := normalizeIR(t, writeAndReload(t, schema, FormatTS)); got != want {
		t.Errorf("IR mismatch after TS -> TS round trip\nwant:\n%s\ngot:\n%s", want, got)
	}

	dir := t.TempDir()
	if _, err := WriteService(schema, FormatTS, dir); err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(filepath.Join(dir, "src", "recipe.schema.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"@versionGraph({ schemaEpoch: 1, snapshotEvery: 3, enqueueOnCommit: RecipeCommitted, enqueueOnRelease: RecipePublished })",
		`@graphMember({ graph: Recipe, order: "position" })`,
		`@graphMember({ graph: Recipe, parent: { key: "stepKey", of: Step } })`,
		`@graphMember({ graph: Recipe, parent: { key: "replyTo", of: Note }, conflictUnit: "member" })`,
		`@graphMember({ graph: Recipe, conflictGroups: { rating: ["score", "verdict"] } })`,
		"@graphMember({ graph: Recipe, singleton: true })",
		`@conflictUnit("keyed")`,
		`@versioned({ retentionDays: 365 })`,
	} {
		if !strings.Contains(string(source), want) {
			t.Errorf("written TypeScript lacks %s:\n%s", want, source)
		}
	}
	for _, expanded := range []string{"RecipeRef", "RecipePatchOperation", "RecipeRelease", "RecipeSnapshotEntry", "entityKey", "deletedOnRef", "recipe_patch", "recipe_snapshot_entry", "entity_ref"} {
		if strings.Contains(string(source), expanded) {
			t.Errorf("written TypeScript carries the expanded %s:\n%s", expanded, source)
		}
	}
}

// TestTSWriterRoundTripsTableOperationMember verifies that @tableOperation's
// member, of, max, by and overridePermission options (#814) emit in
// deterministic TypeScript form and survive a full TS -> load round trip.
func TestTSWriterRoundTripsTableOperationMember(t *testing.T) {
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	schema := ir.NewSchema("fixture-member-api", ir.SchemaKindAPI)
	schema.Dependencies = []ir.ServiceRef{{Name: "fixture-tracker-db", Kind: ir.SchemaKindDB}}
	schema.Imports = []ir.Import{{Package: "@schemas/fixture-tracker-db", Types: []string{"Issue"}}}
	schema.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID"}
	schema.Types["WatchedIssueView"] = &ir.TypeDef{
		Name:   "WatchedIssueView",
		Owner:  "src/watching.schema.ts",
		Role:   ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "fixture-tracker-db.Issue"},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuid, Required: true},
			{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "watchers", TypeRef: ir.TypeRef{Name: "Identity.UUID", IsArray: true}},
		},
	}
	schema.OperationSets = []*ir.OperationSet{{
		Name: "Watching",
		Operations: []*ir.FieldDef{
			{
				Name:           "watchIssue",
				HTTPMethod:     "PUT",
				RestPath:       "issues/{id}/watch",
				Auth:           true,
				Required:       true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "watchers", Of: "caller"},
			},
			{
				Name:           "unwatchIssue",
				HTTPMethod:     "DELETE",
				RestPath:       "issues/{id}/watch",
				Auth:           true,
				Required:       true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", TypeRef: uuid, Required: true}},
				TypeRef:        ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{Member: "watchers", Of: "caller"},
			},
			{
				Name:       "addIssueWatcher",
				HTTPMethod: "PUT",
				RestPath:   "issues/{id}/watchers/{member}",
				Auth:       true,
				Required:   true,
				Arguments: []*ir.ArgumentDef{
					{Name: "id", TypeRef: uuid, Required: true},
					{Name: "member", TypeRef: uuid, Required: true},
				},
				TypeRef: ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{
					Member:             "watchers",
					Max:                5,
					By:                 []string{"watchers"},
					OverridePermission: "issues.write",
				},
			},
			{
				Name:       "removeIssueWatcher",
				HTTPMethod: "DELETE",
				RestPath:   "issues/{id}/watchers/{member}",
				Auth:       true,
				Required:   true,
				Arguments: []*ir.ArgumentDef{
					{Name: "id", TypeRef: uuid, Required: true},
					{Name: "member", TypeRef: uuid, Required: true},
				},
				TypeRef: ir.TypeRef{Name: "WatchedIssueView"},
				TableOperation: &ir.TableOperation{
					Member:             "watchers",
					By:                 []string{"watchers"},
					OverridePermission: "issues.write",
				},
			},
		},
	}}

	dir := t.TempDir()
	if _, err := WriteService(schema, FormatTS, dir); err != nil {
		t.Fatalf("WriteService: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "src", "watching.schema.ts"))
	if err != nil {
		t.Fatalf("reading TS output: %v", err)
	}
	for _, want := range []string{
		`@tableOperation({ member: "watchers", of: "caller" })`,
		`@tableOperation({ member: "watchers", max: 5, by: ["watchers"], overridePermission: "issues.write" })`,
		`@tableOperation({ member: "watchers", by: ["watchers"], overridePermission: "issues.write" })`,
	} {
		if !strings.Contains(string(got), want) {
			t.Errorf("written TypeScript lacks %q:\n%s", want, got)
		}
	}

	deps := loader.WithDependencyLoader(func(name string) (*ir.Schema, error) {
		return loader.LoadService(filepath.Join(tsFixtures, name))
	})
	reloaded := writeAndReloadWith(t, schema, FormatTS, deps)
	ops := map[string]*ir.TableOperation{}
	for _, op := range reloaded.OperationSets[0].Operations {
		ops[op.Name] = op.TableOperation
	}
	wantOps := map[string]*ir.TableOperation{
		"watchIssue":         {Kind: ir.TableOperationAdd, Database: "fixture-tracker-db", Type: "Issue", Key: "id", Member: "watchers", Of: "caller"},
		"unwatchIssue":       {Kind: ir.TableOperationRemove, Database: "fixture-tracker-db", Type: "Issue", Key: "id", Member: "watchers", Of: "caller"},
		"addIssueWatcher":    {Kind: ir.TableOperationAdd, Database: "fixture-tracker-db", Type: "Issue", Key: "id", Member: "watchers", Max: 5, By: []string{"watchers"}, OverridePermission: "issues.write"},
		"removeIssueWatcher": {Kind: ir.TableOperationRemove, Database: "fixture-tracker-db", Type: "Issue", Key: "id", Member: "watchers", By: []string{"watchers"}, OverridePermission: "issues.write"},
	}
	for name, want := range wantOps {
		gotOp := ops[name]
		if gotOp == nil || fmt.Sprintf("%+v", *gotOp) != fmt.Sprintf("%+v", *want) {
			t.Errorf("%s: reloaded TableOperation = %+v, want %+v", name, gotOp, want)
		}
	}
}
