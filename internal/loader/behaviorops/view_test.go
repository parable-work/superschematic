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
// a view (registry.ComputedAtRead), a per-reader field or not, Revisions'
// pendingProposals and Derived's fields and stale among them, and the
// volatile fields the core computes from the row and its sub-tables at the
// read's time, Lease's active and Budget's meters (#587), and no other.
func TestHasViewIsEveryBehaviorThatComputesAtARead(t *testing.T) {
	reg := registry.New(naming.Naming{})
	for name, want := range map[string]bool{
		"Comments":     true,
		"Rollups":      true,
		"Dependencies": true,
		"Blueprint":    true,
		"Revisions":    true,
		"Derived":      true,
		"Workflow":     false,
		"Lease":        true,
		"Budget":       true,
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

// The views of Revisions and Derived (#587): the core's read gives what
// each computes from its row and its sub-tables, so a set serves
// Revisions' pendingProposals, a count present only with review, and
// Derived's fields, each derived field's settled record, and stale, the
// derived fields to settle again.
func TestExpandServesTheViewsOfRevisionsAndDerived(t *testing.T) {
	reg := registry.New(naming.Naming{})
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	db := ir.NewSchema("policy-db", ir.SchemaKindDB)
	db.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", TypeMappings: map[string]string{"go": "string", "json_schema": "string"}}
	db.Types["Policy"] = &ir.TypeDef{
		Name: "Policy",
		Role: ir.RoleDBTable,
		Behaviors: []ir.BehaviorRef{
			{Name: "Revisions", Implements: true, Config: []byte(`{"review":{"permission":"policies.review"}}`)},
			{Name: "Derived", Implements: true, Config: []byte(`{"fields":{"summary":{"from":["body"],"instruction":"Summarize it.","model":"simple"}},"permission":"policies.derive"}`)},
		},
		Fields: []*ir.FieldDef{
			{Name: "id", Key: true, Required: true, TypeRef: uuid},
			{Name: "body", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
			{Name: "summary", TypeRef: ir.TypeRef{Name: "string"}},
		},
	}
	api := ir.NewSchema("policy-api", ir.SchemaKindAPI)
	api.Dependencies = []ir.ServiceRef{{Name: "policy-db", Kind: ir.SchemaKindDB}}
	api.OperationSets = []*ir.OperationSet{
		{Name: "PolicyActions", Auth: true, BehaviorOperations: &ir.BehaviorOperationsConfig{Type: "Policy"}},
	}
	if _, err := behaviorops.Expand(api, db, reg); err != nil {
		t.Fatal(err)
	}
	views := map[string]*ir.FieldDef{}
	for _, set := range api.OperationSets {
		for _, op := range set.Operations {
			if op.BehaviorOperation != nil && op.BehaviorOperation.View {
				views[op.Name] = op
			}
		}
	}
	for name, path := range map[string]string{
		"revisionsView": "policy/{id}/revisions/view",
		"derivedView":   "policy/{id}/derived/view",
	} {
		op := views[name]
		if op == nil {
			t.Fatalf("the expansion adds no %s: %v", name, views)
		}
		if op.HTTPMethod != "GET" || op.RestPath != path {
			t.Errorf("%s = %s %s, want GET %s", name, op.HTTPMethod, op.RestPath, path)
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
			list := ""
			if fd.TypeRef.IsArray {
				list = "[]"
			}
			out = append(out, fd.Name+required+":"+fd.TypeRef.Name+list)
		}
		return out
	}
	if got, want := members(views["revisionsView"].TypeRef.Name), []string{"pendingProposals:Generic.Int64"}; !slices.Equal(got, want) {
		t.Errorf("the Revisions view = %v, want %v", got, want)
	}
	if got, want := members(views["derivedView"].TypeRef.Name), []string{"fields:PolicyDerivedViewResultFields", "stale:PolicyDerivedViewResultStale[]"}; !slices.Equal(got, want) {
		t.Errorf("the Derived view = %v, want %v", got, want)
	}
}

// The views of the volatile read fields (#587): the core's read gives what
// each computes from its row and its sub-tables at the read's time, which
// no column holds, so a set serves Lease's active, Budget's meters, each
// meter's used, reserved, limit and remaining, and Comments' messages
// beside each reader's unread.
func TestExpandServesTheViewsOfTheVolatileReadFields(t *testing.T) {
	reg := registry.New(naming.Naming{})
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	db := ir.NewSchema("job-db", ir.SchemaKindDB)
	db.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", TypeMappings: map[string]string{"go": "string", "json_schema": "string"}}
	db.Types["Job"] = &ir.TypeDef{
		Name: "Job",
		Role: ir.RoleDBTable,
		Behaviors: []ir.BehaviorRef{
			{Name: "Lease", Implements: true, Config: []byte(`{"defaultTtlMs":60000}`)},
			{Name: "Budget", Implements: true, Config: []byte(`{"meters":{"tokens":{"limit":1000}}}`)},
			{Name: "Comments", Implements: true, Config: []byte(`{}`)},
		},
		Fields: []*ir.FieldDef{
			{Name: "id", Key: true, Required: true, TypeRef: uuid},
		},
	}
	api := ir.NewSchema("job-api", ir.SchemaKindAPI)
	api.Dependencies = []ir.ServiceRef{{Name: "job-db", Kind: ir.SchemaKindDB}}
	api.OperationSets = []*ir.OperationSet{
		{Name: "JobActions", Auth: true, BehaviorOperations: &ir.BehaviorOperationsConfig{Type: "Job"}},
	}
	if _, err := behaviorops.Expand(api, db, reg); err != nil {
		t.Fatal(err)
	}
	views := map[string]*ir.FieldDef{}
	for _, set := range api.OperationSets {
		for _, op := range set.Operations {
			if op.BehaviorOperation != nil && op.BehaviorOperation.View {
				views[op.Name] = op
			}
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
	for name, want := range map[string]struct {
		path    string
		members []string
	}{
		"leaseView":    {"job/{id}/lease/view", []string{"active:boolean"}},
		"budgetView":   {"job/{id}/budget/view", []string{"meters:JobBudgetViewResultMeters"}},
		"commentsView": {"job/{id}/comments/view", []string{"messages:Generic.Int64", "unread:Generic.Int64"}},
	} {
		op := views[name]
		if op == nil {
			t.Fatalf("the expansion adds no %s: %v", name, views)
		}
		if op.HTTPMethod != "GET" || op.RestPath != want.path {
			t.Errorf("%s = %s %s, want GET %s", name, op.HTTPMethod, op.RestPath, want.path)
		}
		if got := members(op.TypeRef.Name); !slices.Equal(got, want.members) {
			t.Errorf("the %s = %v, want %v", name, got, want.members)
		}
	}
}
