package tswriter

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/schemafile"
	ir "github.com/parable-work/superschematic/ir"
)

func TestWriteOperationSetMCPAndExtendedEnqueueOnChange(t *testing.T) {
	// #683: class-level @mcp on an operation set.
	apiDoc := &schemafile.Document{
		Name: "tasks-api",
		Kind: ir.SchemaKindAPI,
		OperationSets: []*ir.OperationSet{{
			Name: "TaskOps",
			MCP: &ir.OperationSetMCP{
				Key:    "invocationPolicy",
				Reads:  "auto",
				Writes: "ask",
				Delete: "ask",
			},
			Operations: []*ir.FieldDef{
				{
					Name:           "listTasks",
					HTTPMethod:     "GET",
					RestPath:       "tasks",
					TypeRef:        ir.TypeRef{Name: "string"},
					TableOperation: &ir.TableOperation{Kind: ir.TableOperationList},
				},
			},
		}},
	}
	opsBytes, err := Write(apiDoc)
	if err != nil {
		t.Fatal(err)
	}
	opsSrc := string(opsBytes)
	if !strings.Contains(opsSrc, `@mcp({ reads: "auto", writes: "ask", delete: "ask" })`) {
		t.Errorf("TaskOps output missing class-level @mcp:\n%s", opsSrc)
	}

	// #659: extended @enqueueOnChange when + delaySeconds.
	dbDoc := &schemafile.Document{
		Name: "orders-db",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"OrderQueued": {
				Name:   "OrderQueued",
				Role:   ir.RoleEmbeddedStruct,
				Queue:  &ir.QueueDef{Key: "orderId", OnDuplicate: "replace"},
				Fields: []*ir.FieldDef{{Name: "orderId", TypeRef: ir.TypeRef{Name: "string"}, Required: true}},
			},
			"Order": {
				Name: "Order",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Key: true},
					{Name: "status", TypeRef: ir.TypeRef{Name: "string"}},
					{Name: "amount", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
				},
				EnqueueOnChange: []*ir.EnqueueOnChange{{
					Queue:        "OrderQueued",
					On:           []string{"insert", "update"},
					DelaySeconds: 30,
					When: []*ir.EnqueueCondition{
						{Field: "status", NotEquals: "closed"},
						{Field: "status", NotIn: []any{"draft", "archived"}},
						{Field: "amount", Gt: 10.0},
					},
					Message: map[string]string{"orderId": "id"},
				}},
			},
		},
	}
	dbBytes, err := Write(dbDoc)
	if err != nil {
		t.Fatal(err)
	}
	orderSrc := string(dbBytes)
	for _, want := range []string{
		`notEquals: "closed"`,
		`notIn: ["draft","archived"]`,
		`gt: 10`,
		`delaySeconds: 30`,
	} {
		if !strings.Contains(orderSrc, want) {
			t.Errorf("Order output missing %q:\n%s", want, orderSrc)
		}
	}
}
