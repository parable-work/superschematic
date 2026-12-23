package loader

import (
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/batchops"
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// batchOpLoad loads fixture-batch-op-api and its database.
func batchOpLoad(t *testing.T) (api, db *ir.Schema) {
	t.Helper()
	services := filepath.Join("..", "internal", "loader", "tsreader", "testdata", "services")
	api, err := LoadService(filepath.Join(services, "fixture-batch-op-api"))
	if err != nil {
		t.Fatalf("LoadService(fixture-batch-op-api): %v", err)
	}
	db, err = LoadService(filepath.Join(services, "fixture-batch-op-db"))
	if err != nil {
		t.Fatalf("LoadService(fixture-batch-op-db): %v", err)
	}
	return api, db
}

// batchOpFields is a type as "name: type" lines, a "?" after the name of an
// optional field.
func batchOpFields(t *testing.T, schema *ir.Schema, name string) []string {
	t.Helper()
	td := schema.Types[name]
	if td == nil {
		t.Fatalf("no type %s", name)
	}
	var out []string
	for _, field := range td.Fields {
		line := field.Name
		if !field.Required {
			line += "?"
		}
		line += ": " + field.TypeRef.Name
		if field.TypeRef.IsArray {
			line += "[]"
		}
		out = append(out, line)
	}
	return out
}

// TestBatchOpOperationsAreAdded: a batch option adds an operation beside
// the one it repeats, on the collection's route, with that operation's
// clauses, idempotency and tool (#819), and an export option one beside the
// list, with its filter and its order (#820).
func TestBatchOpOperationsAreAdded(t *testing.T) {
	api, _ := batchOpLoad(t)
	op := func(name string) *ir.FieldDef { return trackerOperation(t, api, name) }

	type route struct {
		method, path, result string
		args, permissions    []string
		handle               string
	}
	for name, want := range map[string]route{
		"batchUpdateTask":       {"POST", "tasks/batch-update-task", "UpdateTaskBatchResult", []string{"input"}, []string{"tasks.write"}, "batch_update_task"},
		"batchUpdateOwnTask":    {"POST", "mine/tasks/batch-update-own-task", "UpdateOwnTaskBatchResult", []string{"input"}, nil, "batch_update_own_task"},
		"batchDeleteTask":       {"POST", "boards/{boardId}/tasks/batch-delete-task", "DeleteTaskBatchResult", []string{"boardId", "input"}, []string{"tasks.write"}, "batch_delete_task"},
		"batchStatusTransition": {"POST", "task/status/batch-transition", "TaskStatusTransitionBatchResult", []string{"input"}, nil, "batch_task_status_transition"},
		"exportTasks":           {"GET", "boards/{boardId}/tasks/export-tasks", "TaskView", []string{"boardId", "sort"}, []string{"tasks.read"}, ""},
	} {
		added := op(name)
		got := route{method: added.HTTPMethod, path: added.RestPath, result: added.TypeRef.Name, permissions: added.Permissions}
		for _, arg := range added.Arguments {
			got.args = append(got.args, arg.Name)
		}
		if added.MCP != nil {
			got.handle = added.MCP.Handle
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %+v, want %+v", name, got, want)
		}
		if !added.Auth || added.TableOperation != nil || added.BehaviorOperation != nil {
			t.Errorf("%s: auth %v, table %v, behavior %v", name, added.Auth, added.TableOperation, added.BehaviorOperation)
		}
		if row := api.RepeatedOperation(added); row == added || row == nil {
			t.Errorf("%s repeats %v", name, row)
		}
	}

	if got, want := op("batchUpdateTask").BatchOperation, (&ir.BatchOperation{Operation: "updateTask", Key: "id", Max: 4, Input: true}); !reflect.DeepEqual(got, want) {
		t.Errorf("batchUpdateTask = %+v, want %+v", got, want)
	}
	ids := api.Types["UpdateTaskBatchInput"].Fields[0]
	if ids.ValidateListMin == nil || *ids.ValidateListMin != 1 || ids.ValidateListMax == nil || *ids.ValidateListMax != 4 {
		t.Errorf("batchUpdateTask takes from %v to %v ids, want 1 to 4", ids.ValidateListMin, ids.ValidateListMax)
	}
	if got := op("batchUpdateOwnTask").BatchOperation.Max; got != ir.DefaultBatchRows {
		t.Errorf("batch: true takes %d rows, want %d", got, ir.DefaultBatchRows)
	}
	if op("batchUpdateTask").Idempotent == nil || op("batchDeleteTask").Idempotent != nil {
		t.Error("a batch takes an Idempotency-Key as the operation it repeats does")
	}
	// A batch that takes a key ends when the key is no longer held (#819).
	if mw := op("batchUpdateTask").Middleware; mw == nil || mw.Timeout == nil || *mw.Timeout != ir.DefaultIdempotencyInFlightSeconds {
		t.Errorf("batchUpdateTask's middleware = %+v, want a timeout of %d seconds", mw, ir.DefaultIdempotencyInFlightSeconds)
	}
	for _, name := range []string{"updateTask", "batchDeleteTask"} {
		if mw := op(name).Middleware; mw != nil {
			t.Errorf("%s's middleware = %+v, want none", name, mw)
		}
	}
	export := op("exportTasks")
	if export.Filter == nil || export.Page != nil || export.HTTPBinaryStream == nil || export.HTTPBinaryStream.ContentType != batchops.ExportContentType || export.ExportOperation.Operation != "listTasks" {
		t.Errorf("exportTasks: filter %v, page %v, stream %+v, export %+v", export.Filter, export.Page, export.HTTPBinaryStream, export.ExportOperation)
	}
	if !export.MCP.Hidden || !strings.Contains(export.MCP.HiddenReason, "listTasks") {
		t.Errorf("exportTasks' tool: %+v", export.MCP)
	}

	for name, want := range map[string][]string{
		"UpdateTaskBatchInput":           {"ids: Identity.UUID[]", "input: UpdateTaskInput", "onError?: BatchOnError"},
		"DeleteTaskBatchInput":           {"ids: Identity.UUID[]", "onError?: BatchOnError"},
		"TaskStatusTransitionBatchInput": {"ids: Identity.UUID[]", "input: TaskStatusTransitionInput", "onError?: BatchOnError"},
		"UpdateTaskBatchResult":          {"results: UpdateTaskBatchRow[]"},
		"UpdateTaskBatchRow":             {"id: Identity.UUID", "ok: boolean", "value?: TaskView", "problem?: BatchProblem"},
		"BatchProblem":                   {"status: number", "title: string", "detail: string", "code?: string", "details?: Generic.JSON", "errors?: Generic.JSON"},
	} {
		if got := batchOpFields(t, api, name); !slices.Equal(got, want) {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}

	// The operation's own @timeout, and its set's, is its batch's.
	for _, own := range []bool{true, false} {
		api, db := batchOpLoad(t)
		ten, seconds := 10, 30
		row := trackerOperation(t, api, "updateTask")
		row.Middleware = &ir.MiddlewareConfig{RateLimit: &ten}
		if own {
			row.Middleware.Timeout = &seconds
		} else {
			for _, set := range api.OperationSets {
				set.Middleware = &ir.MiddlewareConfig{Timeout: &seconds}
			}
		}
		batchops.Expand(api, db)
		if got := trackerOperation(t, api, "batchUpdateTask").Middleware; got != row.Middleware {
			t.Errorf("batchUpdateTask's middleware = %+v, want its operation's", got)
		}
	}

	// A second expansion of the result is the result.
	names := func() []string {
		var out []string
		for _, set := range api.OperationSets {
			for _, op := range set.Operations {
				out = append(out, op.Name)
			}
		}
		return out
	}
	_, db := batchOpLoad(t)
	before := names()
	batchops.Expand(api, db)
	if after := names(); !slices.Equal(before, after) {
		t.Errorf("expanded twice: %q, want %q", after, before)
	}
}

// TestBatchOpPaths: a batch is routed on the row's collection, whatever
// follows the key, and keeps every parameter but the key.
func TestBatchOpPaths(t *testing.T) {
	for _, test := range []struct{ path, op, want string }{
		{"issues/{id}", "updateIssue", "issues/batch-update-issue"},
		{"issues/{id}/closed", "closeIssue", "issues/batch-close-issue"},
		{"teams/{teamId}/issues/{id}", "deleteIssue", "teams/{teamId}/issues/batch-delete-issue"},
		{"issues/{id}/teams/{teamId}", "moveIssue", "issues/{teamId}/batch-move-issue"},
	} {
		if got := batchops.BatchPath(test.path, "id", test.op); got != test.want {
			t.Errorf("BatchPath(%s) = %s, want %s", test.path, got, test.want)
		}
	}
	for op, want := range map[string]string{"listIssues": "exportIssues", "overdue": "exportOverdue", "listing": "exportListing", "list": "exportList"} {
		if got := batchops.ExportName(op); got != want {
			t.Errorf("ExportName(%s) = %s, want %s", op, got, want)
		}
	}
}

// TestBatchOpRefusals: a batch and an export are refused on what they
// cannot repeat, one case per message, each naming the operation.
func TestBatchOpRefusals(t *testing.T) {
	loaded, db := batchOpLoad(t)
	actions := func(schema *ir.Schema, batch map[string]*ir.BatchConfig) {
		for _, set := range schema.OperationSets {
			if set.IsBehaviorOperations() && set.Name == "TaskActions" {
				set.BehaviorOperations.Batch = batch
			}
		}
	}
	const range1000 = "; a batch takes from 1 to 1000 rows, and 100 when it names none"
	for _, test := range []struct {
		name string
		edit func(schema *ir.Schema, op func(string) *ir.FieldDef)
		want []string
	}{
		{"as declared", func(*ir.Schema, func(string) *ir.FieldDef) {}, nil},
		{"a batch of a create", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("createTask").TableOperation.Batch = &ir.BatchConfig{}
		}, []string{"Tasks.createTask: batch repeats an update (PATCH), a delete (DELETE) or a restore (a POST whose path ends in /restore) for each id, and this is a POST; leave batch out"}},
		{"a batch of a list", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("listTasks").TableOperation.Batch = &ir.BatchConfig{}
		}, []string{"Tasks.listTasks: batch repeats an update (PATCH), a delete (DELETE) or a restore (a POST whose path ends in /restore) for each id, and this is a GET; leave batch out"}},
		{"a batch of a member list", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("updateTask").TableOperation.Member = "audienceEdit"
		}, []string{"Tasks.updateTask: batch repeats an update, a delete or a restore for each id, and this one adds or removes a member of audienceEdit; leave batch out"}},
		{"too many rows", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("updateTask").TableOperation.Batch.Max = 1001
		}, []string{"Tasks.updateTask: its batch names max 1001" + range1000}},
		{"fewer rows than one", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("updateTask").TableOperation.Batch.Max = -1
		}, []string{"Tasks.updateTask: its batch names max -1" + range1000}},
		{"an encrypted update", func(_ *ir.Schema, op func(string) *ir.FieldDef) { op("updateTask").Encrypted = true },
			[]string{"Tasks.updateTask: batch on an encrypted operation, whose payload is one row's; leave batch out"}},
		{"an export of a read", func(_ *ir.Schema, op func(string) *ir.FieldDef) { op("getTask").TableOperation.Export = true },
			[]string{"Tasks.getTask: export streams the rows of a list, a GET whose result is a list of views, and this is none; leave export out"}},
		{"a name the set holds", func(_ *ir.Schema, op func(string) *ir.FieldDef) { op("getTask").Name = "exportTasks" },
			[]string{"Tasks.listTasks: its export adds the operation exportTasks, and Tasks holds one of that name; rename it"}},
		{"a type the API holds", func(schema *ir.Schema, _ func(string) *ir.FieldDef) {
			schema.Types["BatchProblem"].Origin = ""
			schema.Types["DeleteTaskBatchRow"].Origin = ""
		}, []string{
			"a batch: its batch adds the type BatchProblem, and fixture-batch-op-api declares or imports one of that name; rename it",
			"Tasks.deleteTask: its batch adds the type DeleteTaskBatchRow, and fixture-batch-op-api declares or imports one of that name; rename it",
		}},
		{"a behavior operation the table does not serve", func(schema *ir.Schema, _ func(string) *ir.FieldDef) {
			actions(schema, map[string]*ir.BatchConfig{"status.approve": {}})
		}, []string{`TaskActions: @behaviorOperations(Task) batch names "status.approve", which is not a served operation of Task (a batch takes: statusTransition)`}},
		{"a behavior operation named twice", func(schema *ir.Schema, _ func(string) *ir.FieldDef) {
			actions(schema, map[string]*ir.BatchConfig{"status.transition": {}, "statusTransition": {}})
		}, []string{`TaskActions: @behaviorOperations(Task) batch names "statusTransition" and "status.transition", which are one operation`}},
		{"a behavior operation's batch of too many rows", func(schema *ir.Schema, _ func(string) *ir.FieldDef) {
			actions(schema, map[string]*ir.BatchConfig{"status.transition": {Max: 2000}})
		}, []string{`TaskActions: @behaviorOperations(Task) batch names "status.transition" with max 2000` + range1000}},
		{"a behavior operation that reads", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("statusTransition").BehaviorOperation.Writes = false
		}, []string{`TaskActions: @behaviorOperations(Task) batch names "status.transition", which reads, and a batch repeats a write; leave it out`}},
		{"a behavior operation of the table as a whole", func(_ *ir.Schema, op func(string) *ir.FieldDef) {
			op("statusTransition").BehaviorOperation.Table = true
		}, []string{`TaskActions: @behaviorOperations(Task) batch names "status.transition", an operation of the table as a whole, which names no row to repeat it for; leave it out`}},
	} {
		schema := copyOf(t, loaded)
		test.edit(schema, func(name string) *ir.FieldDef { return trackerOperation(t, schema, name) })
		var got []string
		for _, d := range verify.CheckBatchOperations(schema, verify.Input{Database: db}).Errors {
			got = append(got, d.Error())
		}
		slices.Sort(got)
		slices.Sort(test.want)
		if !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s:\n got %q\nwant %q", test.name, got, test.want)
		}
	}
}

// TestBatchOpOptions: @tableOperation reads batch as true or a max from 1
// to 1000 (#819), and export as true (#820).
func TestBatchOpOptions(t *testing.T) {
	dec, ok := registry.New(naming.Default()).Decorator("tableOperation", registry.TargetOperation)
	if !ok {
		t.Fatal("no @tableOperation")
	}
	const refused = "batch is true, for at most 100 rows a request, or { max }, a whole number of rows from 1 to 1000"
	for _, test := range []struct {
		arg  map[string]any
		want *ir.TableOperation
		err  string
	}{
		{arg: map[string]any{"batch": true}, want: &ir.TableOperation{Batch: &ir.BatchConfig{}}},
		{arg: map[string]any{"batch": map[string]any{"max": float64(1000)}}, want: &ir.TableOperation{Batch: &ir.BatchConfig{Max: 1000}}},
		{arg: map[string]any{"by": []any{"owner"}, "batch": true}, want: &ir.TableOperation{By: []string{"owner"}, Batch: &ir.BatchConfig{}}},
		{arg: map[string]any{"export": true}, want: &ir.TableOperation{Export: true}},
		{arg: map[string]any{"batch": false}, err: refused},
		{arg: map[string]any{"batch": float64(5)}, err: refused},
		{arg: map[string]any{"batch": map[string]any{"max": float64(0)}}, err: refused},
		{arg: map[string]any{"batch": map[string]any{"max": float64(1001)}}, err: refused},
		{arg: map[string]any{"batch": map[string]any{"max": 2.5}}, err: refused},
		{arg: map[string]any{"batch": map[string]any{"limit": float64(5)}}, err: refused},
		{arg: map[string]any{"export": false}, err: "export is true, or left out"},
	} {
		op := &ir.FieldDef{Name: "op"}
		err := dec.Apply(registry.Node{Field: op}, []any{test.arg}, registry.Site{})
		switch {
		case test.err != "" && (err == nil || !strings.Contains(err.Error(), test.err)):
			t.Errorf("%v: %v, want %q", test.arg, err, test.err)
		case test.err == "" && (err != nil || !reflect.DeepEqual(op.TableOperation, test.want)):
			t.Errorf("%v = %+v, %v, want %+v", test.arg, op.TableOperation, err, test.want)
		}
	}
}
