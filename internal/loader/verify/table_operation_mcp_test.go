package verify

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// TestOperationSetMCPPolicyAppliesPerKind verifies #683: class-level @mcp on an
// operation set configures default invocation policies per @tableOperation kind
// (specific kind > reads/writes group > default > registry default), while
// preserving explicit per-operation @mcp overrides and keeping service-only or
// encrypted-output operations hidden.
func TestOperationSetMCPPolicyAppliesPerKind(t *testing.T) {
	schema := ir.NewSchema("tasks-api", ir.SchemaKindAPI)
	schema.Types["SecretView"] = &ir.TypeDef{
		Name: "SecretView",
		Role: ir.RoleAPIView,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "secret", TypeRef: ir.TypeRef{Name: "string"}, Encrypted: true},
		},
	}
	schema.OperationSets = []*ir.OperationSet{{
		Name: "TaskOps",
		MCP: &ir.OperationSetMCP{
			Key:     "invocationPolicy",
			Default: "auto",
			Writes:  "ask",
			Create:  "auto",
		},
		Operations: []*ir.FieldDef{
			{
				Name:           "listTasks",
				HTTPMethod:     "GET",
				RestPath:       "tasks",
				TypeRef:        ir.TypeRef{Name: "string"},
				TableOperation: &ir.TableOperation{Kind: ir.TableOperationList, Type: "Task"},
			},
			{
				Name:           "getTask",
				HTTPMethod:     "GET",
				RestPath:       "tasks/{id}",
				TypeRef:        ir.TypeRef{Name: "string"},
				TableOperation: &ir.TableOperation{Kind: ir.TableOperationRead, Type: "Task"},
			},
			{
				Name:           "createTask",
				HTTPMethod:     "POST",
				RestPath:       "tasks",
				TypeRef:        ir.TypeRef{Name: "string"},
				TableOperation: &ir.TableOperation{Kind: ir.TableOperationCreate, Type: "Task"},
			},
			{
				Name:           "updateTask",
				HTTPMethod:     "PATCH",
				RestPath:       "tasks/{id}",
				TypeRef:        ir.TypeRef{Name: "string"},
				TableOperation: &ir.TableOperation{Kind: ir.TableOperationUpdate, Type: "Task"},
			},
			{
				Name:           "deleteTask",
				HTTPMethod:     "DELETE",
				RestPath:       "tasks/{id}",
				TypeRef:        ir.TypeRef{Name: "string"},
				TableOperation: &ir.TableOperation{Kind: ir.TableOperationDelete, Type: "Task"},
				// Explicit per-operation @mcp wins over set policy.
				MCP: &ir.OperationMCP{
					Handle:     "delete_task_now",
					Invocation: ir.MCPInvocation{Key: "invocationPolicy", Value: "auto"},
				},
			},
			{
				Name:           "serviceUpdateTask",
				HTTPMethod:     "PATCH",
				RestPath:       "internal/tasks/{id}",
				TypeRef:        ir.TypeRef{Name: "string"},
				ServiceCallers: &ir.ServiceCallers{Mode: ir.ServiceCallersRequire},
				TableOperation: &ir.TableOperation{Kind: ir.TableOperationUpdate, Type: "Task"},
			},
			{
				Name:           "getSecretTask",
				HTTPMethod:     "GET",
				RestPath:       "secret-tasks/{id}",
				TypeRef:        ir.TypeRef{Name: "SecretView"},
				Encrypted:      true,
				TableOperation: &ir.TableOperation{Kind: ir.TableOperationRead, Type: "Task"},
			},
		},
	}}

	policy := registry.New(naming.Naming{}).ToolInvocationPolicy()
	documentTableOperations(schema, policy)

	ops := map[string]*ir.FieldDef{}
	for _, op := range schema.OperationSets[0].Operations {
		ops[op.Name] = op
	}
	checkVisible := func(name, wantPolicy string) {
		t.Helper()
		op := ops[name]
		if op.MCP == nil {
			t.Fatalf("%s: MCP is nil", name)
		}
		if op.MCP.Hidden {
			t.Fatalf("%s: unexpectedly hidden (%q)", name, op.MCP.HiddenReason)
		}
		if op.MCP.Invocation.Value != wantPolicy {
			t.Errorf("%s: invocationPolicy = %q, want %q", name, op.MCP.Invocation.Value, wantPolicy)
		}
	}
	checkVisible("listTasks", "auto")  // default -> auto
	checkVisible("getTask", "auto")    // default -> auto
	checkVisible("createTask", "auto") // create override beats writes: ask
	checkVisible("updateTask", "ask")  // writes: ask
	checkVisible("deleteTask", "auto") // explicit per-op @mcp wins
	if ops["deleteTask"].MCP.Handle != "delete_task_now" {
		t.Errorf("deleteTask handle = %q, want delete_task_now", ops["deleteTask"].MCP.Handle)
	}
	for _, hidden := range []string{"serviceUpdateTask", "getSecretTask"} {
		if ops[hidden].MCP == nil || !ops[hidden].MCP.Hidden {
			t.Errorf("%s: expected hidden MCP record, got %+v", hidden, ops[hidden].MCP)
		}
	}
}

func TestOperationSetMCPPolicyValidationRefusals(t *testing.T) {
	policy := registry.New(naming.Naming{}).ToolInvocationPolicy()
	plainSet := &ir.OperationSet{
		Name: "PlainOps",
		MCP:  &ir.OperationSetMCP{Key: "invocationPolicy", Writes: "ask"},
		Operations: []*ir.FieldDef{
			{Name: "ping", HTTPMethod: "GET", RestPath: "ping", TypeRef: ir.TypeRef{Name: "string"}},
		},
	}
	generatedSet := &ir.OperationSet{
		Name:               "GeneratedOps",
		BehaviorOperations: &ir.BehaviorOperationsConfig{},
		MCP:                &ir.OperationSetMCP{Key: "invocationPolicy", Writes: "ask"},
		Operations: []*ir.FieldDef{
			{Name: "updateTask", TableOperation: &ir.TableOperation{Kind: ir.TableOperationUpdate}},
		},
	}
	r := &Result{}
	checkOperationSetMCP(plainSet, false, policy, r)
	checkOperationSetMCP(generatedSet, true, policy, r)
	var msgs []string
	for _, d := range r.Errors {
		msgs = append(msgs, d.Msg)
	}
	joined := strings.Join(msgs, "\n")
	for _, want := range []string{
		"PlainOps: set-level @mcp applies only to an operation set with @tableOperation methods, and PlainOps declares none",
		"GeneratedOps: set-level @mcp applies only to an operation set of @tableOperation methods; generated operation sets configure MCP through their own decorator options",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing expected error %q in:\n%s", want, joined)
		}
	}
}
