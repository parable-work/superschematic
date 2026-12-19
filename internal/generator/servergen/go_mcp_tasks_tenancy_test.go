package servergen_test

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/testpaths"
)

// TestGoServerWatchesAnMCPTaskInItsTenant (#1269): when tenancy scopes the
// @mcpTasks tables, the worker of the work queue restores the tenant its
// claim carries before it hands the message to the task set, and the task
// set asks the identity store whether a task's caller is still a member
// of the task's tenant; with tables of the deployment the entrypoint does
// neither.
func TestGoServerWatchesAnMCPTaskInItsTenant(t *testing.T) {
	render := func(t *testing.T, taskTenant, workTenant string) string {
		t.Helper()
		in := goTenancyInput(testpaths.TempDir(t), true, false, true)
		o := in.APIs[0].Output
		o.MCP = &apigen.GoMCP{Tasks: &apigen.GoMCPTasks{
			Database: o.Deps.Database, Tasks: "mcp_task", WorkQueue: "McpTaskWork", Work: "mcp_task_work_queue",
			TaskTenant: taskTenant, WorkTenant: workTenant,
		}}
		s, err := servergen.Plan(in)
		if err != nil {
			t.Fatal(err)
		}
		if s.APIs[0].MCPTasks == nil {
			t.Fatalf("the server's API has no MCP task set: %+v", s.APIs[0])
		}
		if err := servergen.Write(s, in.Dir); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(in.Dir, servergen.MainFile)
		main, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := parser.ParseFile(token.NewFileSet(), path, main, 0); err != nil {
			t.Fatalf("main.go does not parse: %v\n%s", err, main)
		}
		return strings.Join(strings.Fields(string(main)), " ")
	}
	restore := "tc, err := tenancy.RestoreForWorker(claim.TenantID) if err != nil { return err } ctx = tenancy.WithContext(ctx, tc) return fixtureWorkflowApiMCPTasks.HandleWork(ctx, claim.Message.TaskId.String(), claim.Message.Action)"
	member := "TenantMember: runtimemcp.IdentityTenantMember(fixtureWorkflowDbIdentityStore),"
	scoped := render(t, "tenant_id", "tenant_id")
	for _, want := range []string{restore, member, `runtime/http/go/tenancy"`} {
		if !strings.Contains(scoped, want) {
			t.Errorf("main.go lacks %s:\n%s", want, scoped)
		}
	}
	global := render(t, "", "")
	for _, not := range []string{"tenancy.RestoreForWorker(claim.TenantID)", "TenantMember:"} {
		if strings.Contains(global, not) {
			t.Errorf("main.go of a server whose task tables are the deployment's holds %s", not)
		}
	}
	if !strings.Contains(global, "return fixtureWorkflowApiMCPTasks.HandleWork(ctx, claim.Message.TaskId.String(), claim.Message.Action)") {
		t.Errorf("main.go lacks the work queue's handler:\n%s", global)
	}
}
