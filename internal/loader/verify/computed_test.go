package verify

import (
	"slices"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// computedSchema is an API, tracker, whose ProjectView is
// @source(tracker-db.Project): a project implements Rollups and keeps its
// discussion in a Comments field, as the TypeScript reader flattens it. Its
// progress is @computed("rollups.values") and its unread
// @computed("discussion.unread").
func computedSchema() (*ir.Schema, Input) {
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	schema := ir.NewSchema("tracker", ir.SchemaKindAPI)
	schema.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString}
	schema.Types["ProjectView"] = &ir.TypeDef{Name: "ProjectView", Owner: "src/projects.schema.ts", Role: ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "tracker-db.Project"}, Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuid, Required: true},
			{Name: "progress", TypeRef: ir.TypeRef{Name: "Generic.JSON"}, Required: true, Computed: "rollups.values"},
			{Name: "unread", TypeRef: ir.TypeRef{Name: "number"}, Required: true, Computed: "discussion.unread"},
		}}
	project := &ir.TypeDef{Name: "Project", Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: uuid, Required: true, Key: true},
		{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}, Behaviors: []ir.BehaviorRef{
		{Name: "Rollups", Implements: true},
		{Name: "Comments", Field: "discussion"},
	}}
	in := Input{ExternalTypes: map[string]*ir.TypeDef{"tracker-db.Project": project}, DependencySchemas: map[string]*ir.Schema{}}
	return schema, in
}

// A @computed field names a use of its source's behaviors by its member
// and a field the core's read computes (#812): it is no field of the
// source, needs no @virtual, and is not recorded as virtual.
func TestAComputedFieldNamesAUsesFieldTheCoreComputesAtARead(t *testing.T) {
	schema, in := computedSchema()
	errs, warnings := sourceDiagnostics(schema, in)
	if len(errs) != 0 || len(warnings) != 0 {
		t.Fatalf("errors = %q, warnings = %q", errs, warnings)
	}
	view := schema.Types["ProjectView"]
	if len(view.Source.Virtual) != 0 || !slices.Equal(view.Source.OmittedFromSource, []string{"title"}) {
		t.Fatalf("source = %+v, want no virtual field and title omitted", view.Source)
	}

	field := func(name string) *ir.FieldDef {
		for _, f := range view.Fields {
			if f.Name == name {
				return f
			}
		}
		t.Fatalf("no field %s", name)
		return nil
	}
	for _, test := range []struct {
		name string
		edit func()
		want string
	}{
		{"no such use", func() { field("progress").Computed = "rollup.values" },
			"src/projects.schema.ts: ProjectView.progress is @computed(\"rollup.values\"), and tracker-db.Project has no behavior use rollup; its uses are rollups, discussion"},
		{"a field no view serves", func() { field("unread").Computed = "discussion.lastMessageAt" },
			"src/projects.schema.ts: ProjectView.unread is @computed(\"discussion.lastMessageAt\"), and tracker-db.Project's discussion, Comments, computes no field lastMessageAt at a read; it computes messages, unread"},
		{"a field the behavior does not declare", func() { field("progress").Computed = "rollups.total" },
			"src/projects.schema.ts: ProjectView.progress is @computed(\"rollups.total\"), and tracker-db.Project's rollups, Rollups, computes no field total at a read; it computes values"},
		{"a field of the source", func() {
			field("progress").Name = "title"
		}, "src/projects.schema.ts: ProjectView.title is @computed(\"rollups.values\"), and tracker-db.Project has a field title: a computed field holds a value no column holds; name it otherwise"},
		{"computed and virtual", func() { field("progress").Virtual = true },
			"src/projects.schema.ts: ProjectView.progress is @computed and @virtual: a behavior of tracker-db.Project fills a computed field, and the implementation a virtual one; mark it one of them"},
		{"a source with no behavior", func() { in.ExternalTypes["tracker-db.Project"].Behaviors = nil },
			"src/projects.schema.ts: ProjectView.progress is @computed(\"rollups.values\"), and tracker-db.Project composes no behavior: a computed field holds a value a behavior of its table computes at a read"},
	} {
		schema, in = computedSchema()
		view = schema.Types["ProjectView"]
		test.edit()
		errs, _ := sourceDiagnostics(schema, in)
		if !slices.Contains(errs, test.want) {
			t.Errorf("%s: errors = %q, want %q", test.name, errs, test.want)
		}
	}
}

// A @computed field takes no filter and no sort (#812): a behavior
// computes it at each row's read, and one page in memory would answer
// wrong across pages.
func TestAComputedFieldTakesNoFilterAndNoSort(t *testing.T) {
	schema, in := computedSchema()
	view := schema.Types["ProjectView"]
	progress := view.Fields[1]
	if kind, problem := FilterFieldKind(schema, schema, in, view, progress); kind != "" || problem != "which is @computed: a behavior computes it at each row's read, and no column holds it, so the table cannot filter by it; a filter of one page in memory would answer wrong across pages" {
		t.Errorf("FilterFieldKind = %q, %q", kind, problem)
	}
	r := &Result{}
	checkSortFields(schema, "Projects.listProjects", &ir.ArgumentDef{Name: "sort", Sort: []string{"unread"}}, view, schema, false, r)
	if want := []string{"Projects.listProjects: sort argument sort names ProjectView.unread, which is @computed: a behavior computes it at each row's read, and no column holds it, so the table cannot order by it, and an order of one page in memory would answer wrong across pages"}; !slices.Equal(errorStrings(r), want) {
		t.Errorf("sort errors = %q, want %q", errorStrings(r), want)
	}
}
