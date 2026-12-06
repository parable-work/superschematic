package behaviorops_test

import (
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/behaviorops"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// A @behaviorOperations set serves view for every use whose behavior
// computes a field at a read (#1008): the behaviors whose repositories hold
// a view (registry.ComputedAtRead), a per-reader field or not, and no
// other, a behavior whose volatile fields the core computes from the row
// and its sub-tables among them (Lease's active, Budget's meters).
func TestHasViewIsEveryBehaviorThatComputesAtARead(t *testing.T) {
	reg := registry.New(naming.Naming{})
	for name, want := range map[string]bool{
		"Comments":     true,
		"Rollups":      true,
		"Dependencies": true,
		"Blueprint":    true,
		"Workflow":     false,
		"Lease":        false,
		"Budget":       false,
		"Calendar":     false,
	} {
		declaration, ok := reg.Behavior(name)
		if !ok {
			t.Fatalf("the registry declares no %s", name)
		}
		if got := behaviorops.HasView(declaration); got != want {
			t.Errorf("HasView(%s) = %v, want %v", name, got, want)
		}
	}
}

// viewSchemas are a database whose Project implements Rollups over the
// tasks that point at it and whose Task implements Dependencies, and an
// API with a @behaviorOperations set of each.
func viewSchemas() (api, db *ir.Schema, reg *registry.Registry) {
	reg = registry.New(naming.Naming{})
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	db = ir.NewSchema("board-db", ir.SchemaKindDB)
	db.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", TypeMappings: map[string]string{"go": "string", "json_schema": "string"}}
	db.Types["Project"] = &ir.TypeDef{
		Name: "Project",
		Role: ir.RoleDBTable,
		Behaviors: []ir.BehaviorRef{{
			Name:       "Rollups",
			Implements: true,
			Config:     []byte(`{"rollups":{"tasks":{"schema":"Task","link":"project","function":"count"},"oldest":{"schema":"Task","link":"project","function":"min","field":"rank"}}}`),
		}},
		Fields: []*ir.FieldDef{{Name: "id", Key: true, Required: true, TypeRef: uuid}},
	}
	db.Types["Task"] = &ir.TypeDef{
		Name:      "Task",
		Role:      ir.RoleDBTable,
		Behaviors: []ir.BehaviorRef{{Name: "Dependencies", Implements: true, Config: []byte(`{}`)}},
		Fields:    []*ir.FieldDef{{Name: "id", Key: true, Required: true, TypeRef: uuid}},
	}
	api = ir.NewSchema("board-api", ir.SchemaKindAPI)
	api.Dependencies = []ir.ServiceRef{{Name: "board-db", Kind: ir.SchemaKindDB}}
	api.OperationSets = []*ir.OperationSet{
		{Name: "ProjectActions", Auth: true, BehaviorOperations: &ir.BehaviorOperationsConfig{Type: "Project"}},
		{Name: "TaskActions", Auth: true, BehaviorOperations: &ir.BehaviorOperationsConfig{Type: "Task"}},
	}
	return api, db, reg
}

// The view of a use with no per-reader field (#1008): a read-only GET at
// <type>/{key}/<use>/view that takes the row's key alone and answers each
// field the behavior computes at a read, typed as its narrowing types it,
// as Comments' view answers unread. Rollups' values is an object of the
// config's rollups, each any JSON since one may be { over: true }, a min
// optional since no row gives it none; Dependencies' blocked a boolean.
func TestExpandServesTheViewOfAUseThatComputesAtARead(t *testing.T) {
	api, db, reg := viewSchemas()
	if _, err := behaviorops.Expand(api, db, reg); err != nil {
		t.Fatal(err)
	}
	views := map[string]*ir.FieldDef{}
	for _, set := range api.OperationSets {
		for _, op := range set.Operations {
			if op.BehaviorOperation != nil && op.BehaviorOperation.View {
				views[set.Name+"."+op.Name] = op
			}
		}
	}
	for name, want := range map[string]struct{ path, use, result, comment string }{
		"ProjectActions.rollupsView":   {"project/{id}/rollups/view", "Rollups", "ProjectRollupsViewResult", "Reads what rollups computes at a read of the Project row, as the caller."},
		"TaskActions.dependenciesView": {"task/{id}/dependencies/view", "Dependencies", "TaskDependenciesViewResult", "Reads what dependencies computes at a read of the Task row, as the caller."},
	} {
		op := views[name]
		if op == nil {
			t.Fatalf("the expansion adds no %s: %v", name, views)
		}
		marker := op.BehaviorOperation
		if op.HTTPMethod != "GET" || op.RestPath != want.path || marker.Use != want.use || marker.Operation != behaviorops.ViewOperation || marker.Writes || op.TypeRef.Name != want.result || op.Comment != want.comment {
			t.Errorf("%s = %s %s, use %s, operation %s, result %s, %q", name, op.HTTPMethod, op.RestPath, marker.Use, marker.Operation, op.TypeRef.Name, op.Comment)
		}
		if len(op.Arguments) != 1 || op.Arguments[0].Name != "id" {
			t.Errorf("%s takes %d arguments, want the row's key alone", name, len(op.Arguments))
		}
		if op.Docs == nil || op.Docs.ReplayMode != ir.DocsReplayModeReadOnly {
			t.Errorf("%s's docs = %+v, want a read-only operation", name, op.Docs)
		}
	}
	members := func(typeName string) []string {
		td := api.Types[typeName]
		if td == nil {
			t.Fatalf("the expansion adds no type %s", typeName)
		}
		var out []string
		for _, fd := range td.Fields {
			required := "?"
			if fd.Required {
				required = ""
			}
			out = append(out, fd.Name+required+":"+fd.TypeRef.Name)
		}
		return out
	}
	if got, want := members("ProjectRollupsViewResult"), []string{"values:ProjectRollupsViewResultValues"}; !slices.Equal(got, want) {
		t.Errorf("ProjectRollupsViewResult = %v, want %v", got, want)
	}
	if got, want := members("ProjectRollupsViewResultValues"), []string{"oldest?:Generic.JSON", "tasks:Generic.JSON"}; !slices.Equal(got, want) {
		t.Errorf("ProjectRollupsViewResultValues = %v, want %v", got, want)
	}
	if got, want := members("TaskDependenciesViewResult"), []string{"blocked:boolean"}; !slices.Equal(got, want) {
		t.Errorf("TaskDependenciesViewResult = %v, want %v", got, want)
	}
}
