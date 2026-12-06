package verify

import (
	"slices"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// typedComputedSchema is an API, board, over board-db, whose Project
// implements Rollups (a count, a countBy and a min of its tasks) and
// Blueprint and keeps its discussion in a Comments field, and whose Task
// implements Dependencies. ProjectView's progress, unread and children and
// TaskView's blocked are @computed, each of the type the caller gives it.
func typedComputedSchema(progress, unread, children, blocked *ir.FieldDef) (*ir.Schema, Input) {
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	schema := ir.NewSchema("board", ir.SchemaKindAPI)
	schema.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString}
	computed := func(f *ir.FieldDef, name, path string) *ir.FieldDef {
		f.Name, f.Computed = name, path
		return f
	}
	schema.Types["ProjectView"] = &ir.TypeDef{Name: "ProjectView", Owner: "src/board.schema.ts", Role: ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "board-db.Project"}, Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuid, Required: true},
			computed(progress, "progress", "rollups.values"),
			computed(unread, "unread", "discussion.unread"),
			computed(children, "children", "blueprint.children"),
		}}
	schema.Types["TaskView"] = &ir.TypeDef{Name: "TaskView", Owner: "src/board.schema.ts", Role: ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "board-db.Task"}, Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuid, Required: true},
			computed(blocked, "blocked", "dependencies.blocked"),
		}}
	// The types a view may name for a value of named members.
	json := ir.TypeRef{Name: "Generic.JSON"}
	schema.Types["Progress"] = &ir.TypeDef{Name: "Progress", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "tasks", TypeRef: json, Required: true},
		{Name: "byStatus", TypeRef: json, Required: true},
		{Name: "oldest", TypeRef: json},
	}}
	schema.Types["Counts"] = &ir.TypeDef{Name: "Counts", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "tasks", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true},
		{Name: "byStatus", TypeRef: json, Required: true},
		{Name: "oldest", TypeRef: json},
	}}
	schema.Types["Partial"] = &ir.TypeDef{Name: "Partial", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "tasks", TypeRef: json, Required: true},
	}}
	schema.Types["Child"] = &ir.TypeDef{Name: "Child", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "key", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	project := &ir.TypeDef{Name: "Project", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: uuid, Required: true, Key: true},
	}, Behaviors: []ir.BehaviorRef{
		{Name: "Rollups", Implements: true, Config: []byte(`{"rollups":{"tasks":{"schema":"Task","link":"project","function":"count"},"byStatus":{"schema":"Task","link":"project","function":"countBy","field":"status"},"oldest":{"schema":"Task","link":"project","function":"min","field":"rank"}}}`)},
		{Name: "Blueprint", Implements: true},
		{Name: "Comments", Field: "discussion"},
	}}
	task := &ir.TypeDef{Name: "Task", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: uuid, Required: true, Key: true},
	}, Behaviors: []ir.BehaviorRef{{Name: "Dependencies", Implements: true}}}
	db := ir.NewSchema("board-db", ir.SchemaKindDB)
	db.Types["Project"], db.Types["Task"] = project, task
	in := Input{
		ExternalTypes:     map[string]*ir.TypeDef{"board-db.Project": project, "board-db.Task": task},
		DependencySchemas: map[string]*ir.Schema{"board-db": db},
	}
	return schema, in
}

// A @computed field's type holds what its behavior's field narrows to
// under the use's config (#1008): Generic.JSON holds any of them; a
// boolean is boolean, a count Generic.Int64 or number; Rollups' values is
// a type of the API's own with a field per rollup, each Generic.JSON since
// a rollup past its bound is { over: true }; and Blueprint's children,
// absent until the row is stamped, is optional or Generic.JSON.
func TestAComputedFieldsTypeHoldsWhatItsBehaviorNarrowsTo(t *testing.T) {
	ref := func(name string) ir.TypeRef { return ir.TypeRef{Name: name} }
	list := func(name string) ir.TypeRef { return ir.TypeRef{Name: name, IsArray: true} }
	required := func(typeRef ir.TypeRef) *ir.FieldDef { return &ir.FieldDef{TypeRef: typeRef, Required: true} }
	optional := func(typeRef ir.TypeRef) *ir.FieldDef { return &ir.FieldDef{TypeRef: typeRef} }
	json := ref("Generic.JSON")

	for _, fits := range []struct {
		name                                string
		progress, unread, children, blocked *ir.FieldDef
	}{
		{"Generic.JSON holds each", required(json), required(json), required(json), required(json)},
		{"the type each narrows to", required(ref("Progress")), required(ref("Generic.Int64")), optional(list("Child")), required(ref("boolean"))},
		{"a count as a number, and each optional", optional(ref("Progress")), optional(ref("number")), optional(json), optional(ref("boolean"))},
	} {
		schema, in := typedComputedSchema(fits.progress, fits.unread, fits.children, fits.blocked)
		if errs, warnings := sourceDiagnostics(schema, in); len(errs) != 0 || len(warnings) != 0 {
			t.Errorf("%s: errors = %q, warnings = %q, want none", fits.name, errs, warnings)
		}
	}

	const values = "a type of the members { byStatus: Generic.JSON; oldest?: Generic.JSON; tasks: Generic.JSON }"
	const child = "a list of a type of the members { id: string; key: string }"
	for _, refused := range []struct {
		name                                string
		progress, unread, children, blocked *ir.FieldDef
		want                                string
	}{
		{"a boolean declared as text", required(json), required(json), required(json), required(ref("string")),
			`src/board.schema.ts: TaskView.blocked is @computed("dependencies.blocked") and declares string, and board-db.Task's dependencies, Dependencies, computes blocked as boolean: declare it boolean, or Generic.JSON, which holds any value (#1008)`},
		{"a boolean declared as a list", required(json), required(json), required(json), required(list("boolean")),
			`src/board.schema.ts: TaskView.blocked is @computed("dependencies.blocked") and declares boolean[], and board-db.Task's dependencies, Dependencies, computes blocked as boolean: declare it boolean, or Generic.JSON, which holds any value (#1008)`},
		{"a count declared as text", required(json), required(ref("string")), required(json), required(json),
			`src/board.schema.ts: ProjectView.unread is @computed("discussion.unread") and declares string, and board-db.Project's discussion, Comments, computes unread as Generic.Int64: declare it Generic.Int64, or Generic.JSON, which holds any value (#1008)`},
		{"an object declared as a number", required(ref("number")), required(json), required(json), required(json),
			`src/board.schema.ts: ProjectView.progress is @computed("rollups.values") and declares number, and board-db.Project's rollups, Rollups, computes values as ` + values + `: declare it ` + values + `, or Generic.JSON, which holds any value (#1008)`},
		{"a member a rollup past its bound does not fit", required(ref("Counts")), required(json), required(json), required(json),
			`src/board.schema.ts: ProjectView.progress is @computed("rollups.values") and declares Counts, and board-db.Project's rollups, Rollups, computes values as ` + values + `: declare it ` + values + `, or Generic.JSON, which holds any value (#1008)`},
		{"a type without a member", required(ref("Partial")), required(json), required(json), required(json),
			`src/board.schema.ts: ProjectView.progress is @computed("rollups.values") and declares Partial, and board-db.Project's rollups, Rollups, computes values as ` + values + `: declare it ` + values + `, or Generic.JSON, which holds any value (#1008)`},
		{"a list of JSON for an object", required(list("Generic.JSON")), required(json), required(json), required(json),
			`src/board.schema.ts: ProjectView.progress is @computed("rollups.values") and declares Generic.JSON[], and board-db.Project's rollups, Rollups, computes values as ` + values + `: declare it ` + values + `, or Generic.JSON, which holds any value (#1008)`},
		{"a list of another type", required(json), required(json), optional(list("string")), required(json),
			`src/board.schema.ts: ProjectView.children is @computed("blueprint.children") and declares string[], and board-db.Project's blueprint, Blueprint, computes children as ` + child + `: declare it ` + child + `, or Generic.JSON, which holds any value (#1008)`},
		{"a field a read may leave out, required", required(json), required(json), required(list("Child")), required(json),
			`src/board.schema.ts: ProjectView.children is @computed("blueprint.children") and is required, and board-db.Project's blueprint, Blueprint, computes children on some reads alone: a read that leaves it out answers null, so declare the field optional (Nullable<Child[]>), or Generic.JSON (#1008)`},
	} {
		schema, in := typedComputedSchema(refused.progress, refused.unread, refused.children, refused.blocked)
		errs, _ := sourceDiagnostics(schema, in)
		if !slices.Equal(errs, []string{refused.want}) {
			t.Errorf("%s: errors =\n%q\nwant\n%q", refused.name, errs, refused.want)
		}
	}
}

// The rules a narrowed schema's nodes are held to, node by node (#1008):
// a scalar's keyword names its scalar, a string enum is text, a list is a
// list of its items and a map a Map of its values, a reference is the alias
// it names, a node of more than one shape is Generic.JSON alone, a node of
// no type takes any, and a field of a member a read may leave out or
// answer null is optional unless it is Generic.JSON, which holds null.
func TestComputedTyperHoldsATypeToASchemaNode(t *testing.T) {
	schema := ir.NewSchema("board", ir.SchemaKindAPI)
	text, number, json := ir.TypeRef{Name: "string"}, ir.TypeRef{Name: "number"}, ir.TypeRef{Name: "Generic.JSON"}
	schema.Types["Entry"] = &ir.TypeDef{Name: "Entry", Fields: []*ir.FieldDef{
		{Name: "at", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}, Required: true},
		{Name: "note", TypeRef: text},
	}}
	schema.Types["Strict"] = &ir.TypeDef{Name: "Strict", Fields: []*ir.FieldDef{
		{Name: "at", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}, Required: true},
		{Name: "note", TypeRef: text, Required: true},
	}}
	schema.Types["Loose"] = &ir.TypeDef{Name: "Loose", Fields: []*ir.FieldDef{
		{Name: "at", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}, Required: true},
		{Name: "note", TypeRef: json, Required: true},
	}}
	entry := map[string]any{
		"type": "object", "required": []any{"at"},
		"properties": map[string]any{
			"at":   map[string]any{"type": "integer", "x-superschematic-scalar": "Temporal.DateTime"},
			"note": map[string]any{"type": []any{"string", "null"}},
		},
	}
	typer := &computedTyper{schema: schema, aliases: map[string]any{
		"BoardState": map[string]any{"enum": []any{"open", "done"}},
		"BoardEntry": entry,
	}}
	list := func(ref ir.TypeRef) ir.TypeRef { ref.IsArray = true; return ref }
	lists := func(ref ir.TypeRef) ir.TypeRef { ref.IsArray, ref.IsArrayOfArrays = true, true; return ref }
	mapOf := func(ref ir.TypeRef) ir.TypeRef { ref.IsMap = true; return ref }
	for _, test := range []struct {
		name  string
		node  any
		ref   ir.TypeRef
		fits  bool
		label string
	}{
		{"a scalar's keyword", entry["properties"].(map[string]any)["at"], ir.TypeRef{Name: "Temporal.DateTime"}, true, "Temporal.DateTime"},
		{"a scalar's kind", entry["properties"].(map[string]any)["at"], number, true, "Temporal.DateTime"},
		{"another scalar", entry["properties"].(map[string]any)["at"], ir.TypeRef{Name: "Temporal.Date"}, false, "Temporal.DateTime"},
		{"a string enum", map[string]any{"enum": []any{"a", "b"}}, text, true, "string"},
		{"an enum of numbers", map[string]any{"enum": []any{1.0, 2.0}}, number, false, "Generic.JSON"},
		{"a number", map[string]any{"type": "number"}, ir.TypeRef{Name: "Generic.Float64"}, true, "number"},
		{"an integer as a number's type", map[string]any{"type": "integer"}, ir.TypeRef{Name: "Generic.Float64"}, true, "Generic.Int64"},
		{"an integer as text", map[string]any{"type": "integer"}, text, false, "Generic.Int64"},
		{"a number as an integer", map[string]any{"type": "number"}, ir.TypeRef{Name: "Generic.Int64"}, false, "number"},
		{"a list of lists", map[string]any{"type": "array", "items": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}, lists(text), true, "string[][]"},
		{"a list for a list of lists", map[string]any{"type": "array", "items": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}, list(text), false, "string[][]"},
		{"a map", map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "integer"}}, mapOf(number), true, "Map<string, Generic.Int64>"},
		{"a map of lists", map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "array", "items": map[string]any{"type": "string"}}}, mapOf(list(text)), true, "Map<string, string[]>"},
		{"a map declared a list", map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "integer"}}, list(number), false, "Map<string, Generic.Int64>"},
		{"an object of no member", map[string]any{"type": "object", "additionalProperties": false}, ir.TypeRef{Name: "Entry"}, false, "Generic.JSON"},
		{"an alias of a string enum", map[string]any{"$ts": "BoardState"}, text, true, "string"},
		{"an alias of an object", map[string]any{"$ts": "BoardEntry"}, ir.TypeRef{Name: "Entry"}, true, "a type of the members { at: Temporal.DateTime; note?: string }"},
		{"a required field of a member that may be null", entry, ir.TypeRef{Name: "Strict"}, false, "a type of the members { at: Temporal.DateTime; note?: string }"},
		{"a required Generic.JSON field of a member that may be null", entry, ir.TypeRef{Name: "Loose"}, true, "a type of the members { at: Temporal.DateTime; note?: string }"},
		{"an alias the narrowing lacks", map[string]any{"$ts": "BoardFields"}, ir.TypeRef{Name: "Entry"}, false, "Generic.JSON"},
		{"a type the API lacks", entry, ir.TypeRef{Name: "Missing"}, false, "a type of the members { at: Temporal.DateTime; note?: string }"},
		{"more than one type", map[string]any{"type": []any{"string", "number"}}, text, false, "Generic.JSON"},
		{"one of several", map[string]any{"oneOf": []any{map[string]any{"type": "string"}}}, text, false, "Generic.JSON"},
		{"any value as Generic.JSON", map[string]any{"oneOf": []any{map[string]any{"type": "string"}}}, json, true, "Generic.JSON"},
		{"no type", map[string]any{"description": "Anything."}, text, true, "any type"},
	} {
		if got := typer.fits(test.node, test.ref, map[string]bool{}); got != test.fits {
			t.Errorf("%s: %s fits = %v, want %v", test.name, typeRefString(test.ref), got, test.fits)
		}
		if got := typer.label(test.node); got != test.label {
			t.Errorf("%s: label = %q, want %q", test.name, got, test.label)
		}
	}
	if !typer.nullable(entry["properties"].(map[string]any)["note"]) || typer.nullable(entry) {
		t.Error("a node admits null when its type lists it, and no other does")
	}
}

// A view of a type of another service whose database is not at hand reads
// the type as the reader flattened it: its uses narrow as they do with the
// database, so the type check holds there too (#1008).
func TestAComputedFieldsTypeIsHeldWithoutTheDatabase(t *testing.T) {
	json := ir.TypeRef{Name: "Generic.JSON"}
	schema, in := typedComputedSchema(
		&ir.FieldDef{TypeRef: json, Required: true}, &ir.FieldDef{TypeRef: json, Required: true},
		&ir.FieldDef{TypeRef: json, Required: true}, &ir.FieldDef{TypeRef: ir.TypeRef{Name: "number"}, Required: true})
	in.DependencySchemas = map[string]*ir.Schema{}
	want := `src/board.schema.ts: TaskView.blocked is @computed("dependencies.blocked") and declares number, and board-db.Task's dependencies, Dependencies, computes blocked as boolean: declare it boolean, or Generic.JSON, which holds any value (#1008)`
	if errs, _ := sourceDiagnostics(schema, in); !slices.Equal(errs, []string{want}) {
		t.Errorf("errors = %q, want %q", errs, want)
	}
}
