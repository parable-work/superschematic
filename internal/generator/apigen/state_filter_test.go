package apigen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// TestStateFilterOfARelatedRow filters fixture-workflow-view-api's
// listOrders by its item's state and by a related row's, orders that name
// the order they follow: tables.go and ToORMFilter write both as the ORM's
// StateFilter of the state's enum, and the module builds.
func TestStateFilterOfARelatedRow(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	viewFixtures := behaviorFixtures{"fixture-workflow-view-api", behaviorDB}
	api, db := loadFixturePair(t, viewFixtures)
	db.Types["Order"].Fields = append(db.Types["Order"].Fields, &ir.FieldDef{
		Name: "follows", TypeRef: ir.TypeRef{Name: "Order"}, Relation: &ir.RelationDef{Type: "Order", OnDelete: "SET NULL"},
	})
	list := tableOperation(t, api, "listOrders")
	list.Filter.Fields = append(list.Filter.Fields, &ir.FilterField{
		Name: "followsStatus", Path: "follows.status", Kind: ir.FilterKindString,
		Operators: []string{ir.FilterOpEq, ir.FilterOpNe, ir.FilterOpIn, ir.FilterOpNotIn, ir.FilterOpContains, ir.FilterOpIsNull},
		TypeRef:   &ir.TypeRef{Name: "string"},
	})
	apiDir, _ := writeFixtureModulesWith(t, viewFixtures, api, db, func(out *apigen.APIOutput) {
		deps := out.Deps
		deps.Database, deps.ORMModule = viewFixtures.db, naming.Default().GoORMModule(viewFixtures.db)
		if err := out.SetDeps(deps); err != nil {
			t.Fatalf("SetDeps: %v", err)
		}
	})
	const source = `package fixtureworkflowviewapi

import (
	"testing"

	orm "example.com/schemas/orm/fixture-workflow-db"
	"github.com/parable-work/superschematic/runtime/http/go/filterparse"
)

func TestStateFilter(t *testing.T) {
	draft, paid, part := "draft", "paid", "ra"
	got := OrderViewsListOrdersFilter{
		Status:        &filterparse.Text[string]{Eq: &draft, NotIn: []string{"paid", "shipped"}},
		FollowsStatus: &filterparse.Text[string]{Ne: &paid, In: []string{"draft"}, Contains: &part},
	}.ToORMFilter()
	if got.Status == nil || *got.Status.Eq != orm.OrderStatusStateDraft || len(got.Status.NotIn) != 2 || got.Status.NotIn[1] != orm.OrderStatusStateShipped || got.Status.In != nil {
		t.Errorf("status = %+v, want eq draft and notIn paid, shipped", got.Status)
	}
	if len(got.AllOf) != 2 {
		t.Fatalf("the related row's filter = %+v, want two conditions", got.AllOf)
	}
	some := got.AllOf[0].Follows.Status
	if len(some.In) != 1 || some.In[0] != orm.OrderStatusStateDraft || *some.ILike != "ra" {
		t.Errorf("the related row's state = %+v, want in draft and ILIKE ra", some)
	}
	if not := got.AllOf[1].Not.Follows.Status; *not.Eq != orm.OrderStatusStatePaid {
		t.Errorf("the related row's refused state = %+v, want paid", not)
	}
}
`
	if err := os.WriteFile(filepath.Join(apiDir, "state_filter_test.go"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	buildGoModule(t, apiDir)
	cmd := exec.Command("go", "test", "-count=1", "-run", "TestStateFilter", ".")
	cmd.Dir = apiDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go test in the generated API module: %v\n%s", err, out)
	}
}
