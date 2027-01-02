package sqlmigrate

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// stepModel is a model of a graph Recipe with one member, the table of type
// RecipePart, whose content is its columns but id.
func stepModel(epoch int, steps []ir.GraphEpochStep, columns ...*Column) *Model {
	table := &Table{Name: "recipe_part", Kind: TableEntity, Origin: "RecipePart",
		Columns:    append([]*Column{{Name: "id", Type: "TEXT"}}, columns...),
		PrimaryKey: &Constraint{Name: "recipe_part_pkey", Columns: []string{"id"}}}
	content := []string{}
	for _, c := range columns {
		content = append(content, c.Name)
	}
	slices.Sort(content)
	return &Model{
		Version: ModelVersion, Dialect: Postgres, Service: "s", Tables: []*Table{table},
		Graphs: []*Graph{{Name: "Recipe", SchemaEpoch: epoch, Members: []*GraphMember{{Table: "recipe_part", Content: content}}, EpochSteps: steps}},
	}
}

func partStep(epoch int64, transforms ...ir.GraphEpochTransform) ir.GraphEpochStep {
	return ir.GraphEpochStep{Epoch: epoch, Kinds: map[string][]ir.GraphEpochTransform{"recipe_part": transforms}}
}

func renameStep(from, to string) ir.GraphEpochTransform {
	return ir.GraphEpochTransform{Rename: &ir.GraphEpochRename{From: from, To: to}}
}

func dropStep(column string) ir.GraphEpochTransform {
	return ir.GraphEpochTransform{Drop: &ir.GraphEpochDrop{Column: column}}
}

func fillStep(column string, value any) ir.GraphEpochTransform {
	return ir.GraphEpochTransform{Fill: &ir.GraphEpochFill{Column: column, Value: value}}
}

// historyReasons lists each step of a plan that has a history hazard, with
// its reason.
func historyReasons(plan *Plan) []string {
	var out []string
	for _, step := range plan.Steps {
		for _, h := range step.Hazards {
			if h.Class == HazardHistory {
				out = append(out, fmt.Sprintf("%s %s %s: %s", step.Phase, step.Op, step.Subject, h.Reason))
			}
		}
	}
	return out
}

// TestHistoryHazardNamesTheEpochStep: the history hazard of a graph's
// content column that a plan renames, drops or adds as required says which
// epoch step reads the older commits, or which one to declare and the epoch
// to raise to (#1254).
func TestHistoryHazardNamesTheEpochStep(t *testing.T) {
	text := func(name string) *Column {
		return &Column{Name: name, Origin: "RecipePart." + name, Type: "TEXT"}
	}
	nullable := text("note")
	nullable.Nullable = true
	authored := stepModel(1, nil, text("title"))
	authored.Tables[0].Columns = append(authored.Tables[0].Columns, &Column{Name: "updated_by", Origin: "RecipePart.updatedBy", Type: "TEXT"})
	const shape = " is content of version graph Recipe: commits made before this change hash and merge rows of the old shape."
	rename := []Rename{{From: "recipe_part.title", To: "recipe_part.heading"}}
	for _, tc := range []struct {
		name     string
		from, to *Model
		renames  []Rename
		want     string
	}{
		{
			name: "a rename no step covers, and an epoch that stays",
			from: stepModel(1, nil, text("title")), to: stepModel(1, nil, text("heading")), renames: rename,
			want: "expand renameColumn table/recipe_part/column/heading: RecipePart.title" + shape + ` The graph's schemaEpoch stays 1. No epoch step renames title to heading, and without one they may not read: raise schemaEpoch to 2 and declare { epoch: 2, kinds: { recipe_part: [{ rename: { from: "title", to: "heading" } }] } } in the graph's @versionGraph epochs.`,
		},
		{
			name: "a rename no step covers, and an epoch that rose",
			from: stepModel(1, nil, text("title")), to: stepModel(3, nil, text("heading")), renames: rename,
			want: "expand renameColumn table/recipe_part/column/heading: RecipePart.title" + shape + ` The graph's schemaEpoch rose from 1 to 3. No epoch step renames title to heading, and without one they may not read: declare { epoch: 3, kinds: { recipe_part: [{ rename: { from: "title", to: "heading" } }] } } in the graph's @versionGraph epochs.`,
		},
		{
			name: "a rename beside a step that does something else",
			from: stepModel(1, nil, text("title")), to: stepModel(2, []ir.GraphEpochStep{partStep(2, dropStep("draft"))}, text("heading")), renames: rename,
			want: "expand renameColumn table/recipe_part/column/heading: RecipePart.title" + shape + ` The graph's schemaEpoch rose from 1 to 2. No epoch step renames title to heading, and without one they may not read: add { rename: { from: "title", to: "heading" } } to the transforms of recipe_part in the graph's epoch step at 2.`,
		},
		{
			name: "a rename a deployed step once made says nothing of this one",
			from: stepModel(2, []ir.GraphEpochStep{partStep(1, renameStep("title", "heading"))}, text("title")), to: stepModel(2, []ir.GraphEpochStep{partStep(1, renameStep("title", "heading"))}, text("heading")), renames: rename,
			want: "expand renameColumn table/recipe_part/column/heading: RecipePart.title" + shape + ` The graph's schemaEpoch stays 2. No epoch step renames title to heading, and without one they may not read: raise schemaEpoch to 3 and declare { epoch: 3, kinds: { recipe_part: [{ rename: { from: "title", to: "heading" } }] } } in the graph's @versionGraph epochs.`,
		},
		{
			name: "a rename two steps make",
			from: stepModel(1, nil, text("title")), to: stepModel(3, []ir.GraphEpochStep{partStep(2, renameStep("title", "name")), partStep(3, renameStep("name", "heading"))}, text("heading")), renames: rename,
			want: "expand renameColumn table/recipe_part/column/heading: RecipePart.title" + shape + ` The graph's schemaEpoch rose from 1 to 3. The graph's epoch step at 3 renames title to heading in their rows.`,
		},
		{
			name: "a renamed column a step drops",
			from: stepModel(1, nil, text("title")), to: stepModel(2, []ir.GraphEpochStep{partStep(2, dropStep("title"), fillStep("heading", ""))}, text("heading")), renames: rename,
			want: "expand renameColumn table/recipe_part/column/heading: RecipePart.title" + shape + ` The graph's schemaEpoch rose from 1 to 2. The graph's epoch step at 2 drops title from their rows, so they read without it.`,
		},
		{
			name: "a dropped column",
			from: stepModel(1, nil, text("title"), text("old")), to: stepModel(1, nil, text("title")),
			want: "contract dropColumn table/recipe_part/column/old: RecipePart.old" + shape + ` The graph's schemaEpoch stays 1. No epoch step drops old, and without one they may not read: raise schemaEpoch to 2 and declare { epoch: 2, kinds: { recipe_part: [{ drop: { column: "old" } }] } } in the graph's @versionGraph epochs.`,
		},
		{
			name: "a dropped column a step drops",
			from: stepModel(1, nil, text("title"), text("old")), to: stepModel(2, []ir.GraphEpochStep{partStep(2, renameStep("old", "older"), dropStep("older"))}, text("title")),
			want: "contract dropColumn table/recipe_part/column/old: RecipePart.old" + shape + ` The graph's schemaEpoch rose from 1 to 2. The graph's epoch step at 2 drops old from their rows.`,
		},
		{
			name: "a column renamed to the author's, which no step may name",
			from: stepModel(1, nil, text("title"), text("editor")), to: authored, renames: []Rename{{From: "recipe_part.editor", To: "recipe_part.updated_by"}},
			want: "expand renameColumn table/recipe_part/column/updated_by: RecipePart.editor" + shape + ` The graph's schemaEpoch stays 1. No epoch step drops editor, and without one they may not read: raise schemaEpoch to 2 and declare { epoch: 2, kinds: { recipe_part: [{ drop: { column: "editor" } }] } } in the graph's @versionGraph epochs.
expand changeGraphContent table/recipe_part: RecipePart.updatedBy leaves the content of recipe_part in version graph Recipe: commits made before this change hash and merge rows of the old shape. The graph's schemaEpoch stays 1.`,
		},
		{
			name: "a required column",
			from: stepModel(1, nil, text("title")), to: stepModel(1, nil, text("title"), text("body")),
			want: "expand addColumn table/recipe_part/column/body: RecipePart.body" + shape + ` The graph's schemaEpoch stays 1. No epoch step gives them body, and without one they may not read: raise schemaEpoch to 2 and declare { epoch: 2, kinds: { recipe_part: [{ fill: { column: "body", value: ... } }] } } in the graph's @versionGraph epochs.`,
		},
		{
			name: "a required column a step fills",
			from: stepModel(1, nil, text("title")), to: stepModel(2, []ir.GraphEpochStep{partStep(2, fillStep("body", ""))}, text("title"), text("body")),
			want: "expand addColumn table/recipe_part/column/body: RecipePart.body" + shape + ` The graph's schemaEpoch rose from 1 to 2. The graph's epoch step at 2 gives their rows body.`,
		},
		{
			name: "a nullable column",
			from: stepModel(1, nil, text("title")), to: stepModel(1, nil, text("title"), nullable),
			want: "expand addColumn table/recipe_part/column/note: RecipePart.note" + shape + ` The graph's schemaEpoch stays 1.`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := Diff(tc.from, tc.to, Options{Renames: tc.renames})
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(historyReasons(plan), "\n"); got != tc.want {
				t.Errorf("history hazards:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}

// TestHistoryHazardOfAColumnThatIsNotContent: an audit field, an excluded
// conflict unit, the tenant column or a role column that a plan renames or
// drops has a history hazard too, with the epoch step that reads the images
// that hold it, or the one to declare (#1254). No step may name a role column
// of the new version, so one drops what such a column held under another
// name, and none helps with the rows' key. A column @versioned leaves out of
// history and one a plan adds have no hazard.
func TestHistoryHazardOfAColumnThatIsNotContent(t *testing.T) {
	// model is a stepModel whose member holds columns beside its content,
	// title, as the compiler writes them.
	model := func(epoch int, steps []ir.GraphEpochStep, exclude []string, columns ...string) *Model {
		m := stepModel(epoch, steps, &Column{Name: "title", Origin: "RecipePart.title", Type: "TEXT"})
		part := m.Tables[0]
		part.History, part.HistoryExclude = "recipe_part_history", exclude
		for _, name := range append([]string{"ref_id"}, columns...) {
			part.Columns = append(part.Columns, &Column{Name: name, Origin: "RecipePart." + codegen.ToCamelCase(name), Type: "TEXT", Nullable: true})
		}
		part.ForeignKeys = []*ForeignKey{{Name: "fk_recipe_part_ref_id", Columns: []string{"ref_id"}, RefTable: "recipe_ref", RefColumns: []string{"id"}}}
		for _, name := range []string{"recipe_id", "dish_id"} {
			if slices.Contains(columns, name) {
				part.ForeignKeys = append(part.ForeignKeys, &ForeignKey{Name: "fk_recipe_part_" + name, Columns: []string{name}, RefTable: "recipe", RefColumns: []string{"id"}})
			}
		}
		id := &Column{Name: "id", Type: "TEXT"}
		m.Tables = append(m.Tables,
			&Table{Name: "recipe", Kind: TableEntity, Origin: "Recipe", Columns: []*Column{id}, PrimaryKey: &Constraint{Name: "recipe_pkey", Columns: []string{"id"}}},
			&Table{Name: "recipe_ref", Kind: TableEntity, Origin: "RecipeRef", Columns: []*Column{id, {Name: "root_id", Type: "TEXT"}},
				PrimaryKey:  &Constraint{Name: "recipe_ref_pkey", Columns: []string{"id"}},
				ForeignKeys: []*ForeignKey{{Name: "fk_recipe_ref_root_id", Columns: []string{"root_id"}, RefTable: "recipe", RefColumns: []string{"id"}}}})
		return m
	}
	rekeyed := func(m *Model) *Model {
		part := m.Tables[0]
		part.Columns[0].Name, part.PrimaryKey.Columns = "uid", []string{"uid"}
		return m
	}
	const shape = " is not content of version graph Recipe, but the history images of commits made before this change hold it."
	undropped := func(column string) string {
		return fmt.Sprintf(` The graph's schemaEpoch stays 1. No epoch step drops %[1]s, and without one they may not read: raise schemaEpoch to 2 and declare { epoch: 2, kinds: { recipe_part: [{ drop: { column: %[1]q } }] } } in the graph's @versionGraph epochs.`, column)
	}
	for _, tc := range []struct {
		name     string
		from, to *Model
		renames  []Rename
		want     string
	}{
		{
			name: "a dropped column", from: model(1, nil, nil, "color"), to: model(1, nil, nil),
			want: "contract dropColumn table/recipe_part/column/color: RecipePart.color" + shape + undropped("color"),
		},
		{
			name: "a dropped audit field a step drops", from: model(1, nil, nil, "updated_at"), to: model(2, []ir.GraphEpochStep{partStep(2, dropStep("updated_at"))}, nil),
			want: "contract dropColumn table/recipe_part/column/updated_at: RecipePart.updatedAt" + shape + ` The graph's schemaEpoch rose from 1 to 2. The graph's epoch step at 2 drops updated_at from their rows.`,
		},
		{
			name: "a renamed column", from: model(1, nil, nil, "color"), to: model(2, nil, nil, "shade"), renames: []Rename{{From: "recipe_part.color", To: "recipe_part.shade"}},
			want: "expand renameColumn table/recipe_part/column/shade: recipe_part is versioned: images recorded before this change keep the value under color, which the history readers no longer read. RecipePart.color" + shape + ` The graph's schemaEpoch rose from 1 to 2. No epoch step renames color to shade, and without one they may not read: declare { epoch: 2, kinds: { recipe_part: [{ rename: { from: "color", to: "shade" } }] } } in the graph's @versionGraph epochs.`,
		},
		{
			name: "a dropped author", from: model(1, nil, nil, "updated_by"), to: model(1, nil, nil),
			want: "contract dropColumn table/recipe_part/column/updated_by: RecipePart.updatedBy" + shape + undropped("updated_by"),
		},
		{
			name: "a dropped author a step drops", from: model(1, nil, nil, "updated_by"), to: model(2, []ir.GraphEpochStep{partStep(2, dropStep("updated_by"))}, nil),
			want: "contract dropColumn table/recipe_part/column/updated_by: RecipePart.updatedBy" + shape + ` The graph's schemaEpoch rose from 1 to 2. The graph's epoch step at 2 drops updated_by from their rows.`,
		},
		{
			name: "a dropped tenant column", from: model(1, nil, nil, "tenant_id"), to: model(1, nil, nil),
			want: "contract dropColumn table/recipe_part/column/tenant_id: RecipePart.tenantId" + shape + undropped("tenant_id"),
		},
		{
			name: "a renamed root", from: model(1, nil, nil, "recipe_id"), to: model(1, nil, nil, "dish_id"), renames: []Rename{{From: "recipe_part.recipe_id", To: "recipe_part.dish_id"}},
			want: "expand renameColumn table/recipe_part/column/dish_id: recipe_part is versioned: images recorded before this change keep the value under recipe_id, which the history readers no longer read. RecipePart.recipeId" + shape + undropped("recipe_id"),
		},
		{
			name: "an excluded column renamed to the author's", from: model(1, nil, nil, "editor"), to: model(1, nil, nil, "updated_by"), renames: []Rename{{From: "recipe_part.editor", To: "recipe_part.updated_by"}},
			want: "expand renameColumn table/recipe_part/column/updated_by: recipe_part is versioned: images recorded before this change keep the value under editor, which the history readers no longer read. RecipePart.editor" + shape + undropped("editor"),
		},
		{
			name: "the author's column renamed to an excluded one", from: model(1, nil, nil, "updated_by"), to: model(2, []ir.GraphEpochStep{partStep(2, renameStep("updated_by", "editor"))}, nil, "editor"), renames: []Rename{{From: "recipe_part.updated_by", To: "recipe_part.editor"}},
			want: "expand renameColumn table/recipe_part/column/editor: recipe_part is versioned: images recorded before this change keep the value under updated_by, which the history readers no longer read. RecipePart.updatedBy" + shape + ` The graph's schemaEpoch rose from 1 to 2. The graph's epoch step at 2 renames updated_by to editor in their rows.`,
		},
		{
			name: "a renamed key", from: model(1, nil, nil), to: rekeyed(model(1, nil, nil)), renames: []Rename{{From: "recipe_part.id", To: "recipe_part.uid"}},
			want: "expand renameColumn table/recipe_part/column/uid: recipe_part is versioned: images recorded before this change keep the value under id, which the history readers no longer read. recipe_part.id" + shape + ` The graph's schemaEpoch stays 1. It is the key of their rows, which no epoch step gives a new name, so they do not read.`,
		},
		{name: "a dropped column history leaves out", from: model(1, nil, []string{"color"}, "color"), to: model(1, nil, nil)},
		{name: "an added column", from: model(1, nil, nil), to: model(1, nil, nil, "color")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The previous model is read from its record, which names no role.
			recorded, err := json.Marshal(tc.from)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := Diff(decodeModel(t, recorded), tc.to, Options{Renames: tc.renames})
			if err != nil {
				t.Fatal(err)
			}
			got := slices.DeleteFunc(historyReasons(plan), func(reason string) bool { return !strings.Contains(reason, "version graph") })
			if strings.Join(got, "\n") != tc.want {
				t.Errorf("history hazards:\n%s\nwant:\n%s", strings.Join(got, "\n"), tc.want)
			}
		})
	}
}

// TestALateEpochStepIsAHistoryHazard: a step the plan adds, changes or
// removes at an epoch the previous version has reached is a history hazard
// on each member it transforms, with no SQL; one above that epoch is none
// (#1254).
func TestALateEpochStepIsAHistoryHazard(t *testing.T) {
	title := &Column{Name: "title", Origin: "RecipePart.title", Type: "TEXT"}
	older, newer := partStep(1, dropStep("old")), partStep(2, dropStep("new"))
	const at = "expand changeGraphContent table/recipe_part: "
	const added = "The epoch step at 1 of version graph Recipe gains transforms of recipe_part after the graph has reached schemaEpoch 1: a commit of epoch 1 or later was made without them, and is refused (schema_epoch) when it holds a row an older commit pinned. Declare them at an epoch above 1 instead."
	for _, tc := range []struct {
		name     string
		from, to *Model
		want     string
	}{
		{name: "no step", from: stepModel(1, nil, title), to: stepModel(2, nil, title)},
		{name: "a step at the new epoch", from: stepModel(1, []ir.GraphEpochStep{older}, title), to: stepModel(2, []ir.GraphEpochStep{older, newer}, title)},
		{name: "a step of no member", from: stepModel(1, nil, title), to: stepModel(1, []ir.GraphEpochStep{{Epoch: 1, Kinds: map[string][]ir.GraphEpochTransform{"note": {dropStep("old")}}}}, title)},
		{name: "added", from: stepModel(1, nil, title), to: stepModel(1, []ir.GraphEpochStep{older}, title), want: at + added},
		{name: "added as the epoch rises", from: stepModel(1, nil, title), to: stepModel(2, []ir.GraphEpochStep{older, newer}, title), want: at + added},
		{
			name: "changed", from: stepModel(2, []ir.GraphEpochStep{older, newer}, title), to: stepModel(2, []ir.GraphEpochStep{partStep(1, dropStep("old"), dropStep("older")), newer}, title),
			want: at + "The epoch step at 1 of version graph Recipe changes its transforms of recipe_part after the graph has reached schemaEpoch 2: commits from before epoch 1 no longer read as they did. Declare the change as transforms at an epoch above 2 instead.",
		},
		{
			name: "removed", from: stepModel(2, []ir.GraphEpochStep{older, newer}, title), to: stepModel(2, []ir.GraphEpochStep{newer}, title),
			want: at + "The epoch step at 1 of version graph Recipe loses its transforms of recipe_part: commits from before epoch 1 read those rows without them, and may not read. Keep a step for as long as a commit from before it is read.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := Diff(tc.from, tc.to, Options{})
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(historyReasons(plan), "\n"); got != tc.want {
				t.Errorf("history hazards:\n%s\nwant:\n%s", got, tc.want)
			}
			for _, step := range plan.Steps {
				if len(step.Statements) > 0 {
					t.Errorf("step %s has statements %v", step.Op, step.Statements)
				}
			}
		})
	}
}

// TestAStepReadFromARecordIsTheSchemas: a model read back from its record
// holds its steps as the schema's do, so a plan between them reports none
// changed.
func TestAStepReadFromARecordIsTheSchemas(t *testing.T) {
	title := &Column{Name: "title", Origin: "RecipePart.title", Type: "TEXT"}
	steps := []ir.GraphEpochStep{partStep(1, fillStep("title", map[string]any{"b": 1.0, "a": []any{nil, "x"}}), ir.GraphEpochTransform{Map: &ir.GraphEpochMap{Column: "title", Values: [][]any{{nil, 2.0}}}})}
	to := stepModel(1, steps, title)
	recorded, err := json.Marshal(to)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := Diff(decodeModel(t, recorded), to, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Steps) != 0 {
		t.Errorf("the plan from a model to its own record has steps: %v", historyReasons(plan))
	}
}

// TestAGraphWithoutStepsKeepsItsHash: a graph's model names its epoch steps
// only when it declares some, so the model recorded for a graph without
// them, and the hash a database is checked by, are what they were before
// steps could be declared.
func TestAGraphWithoutStepsKeepsItsHash(t *testing.T) {
	hashOf := func(steps []ir.GraphEpochStep) (string, map[string]any) {
		t.Helper()
		c := planCase{name: "steps", base: filepath.Join(sqlgenFixtures, "fixture-version-graph-db"), after: func(s *ir.Schema) {
			typeNamed(s, "Recipe").VersionGraph.Epochs = steps
		}}
		_, to := c.models(t)
		hash, err := to.Hash()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := to.CanonicalJSON()
		if err != nil {
			t.Fatal(err)
		}
		var model struct {
			Graphs []map[string]any `json:"graphs"`
		}
		if err := json.Unmarshal(raw, &model); err != nil || len(model.Graphs) != 1 {
			t.Fatalf("the model's graphs: %v, %v", model.Graphs, err)
		}
		return hash, model.Graphs[0]
	}
	none, graph := hashOf(nil)
	if got, want := slices.Sorted(maps.Keys(graph)), []string{"members", "name", "schemaEpoch"}; !slices.Equal(got, want) {
		t.Errorf("the model of a graph without steps has the members %v, want %v", got, want)
	}
	if empty, _ := hashOf([]ir.GraphEpochStep{}); empty != none {
		t.Error("an empty list of steps changes the model's hash")
	}
	some, graph := hashOf([]ir.GraphEpochStep{{Epoch: 1, Kinds: map[string][]ir.GraphEpochTransform{"part": {renameStep("title", "heading")}}}})
	if some == none || graph["epochSteps"] == nil {
		t.Errorf("a declared step is not in the model: %v", graph)
	}
}
