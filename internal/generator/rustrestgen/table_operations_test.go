package rustrestgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// TestTableOperationKindsCompleteness walks every kind in
// ir.TableOperationKinds and verifies rustrestgen handles every one: either
// serving it in src/tables.rs or explicitly leaving it to the implementation
// by name in UnservedTables. Adding a new TableOperationKind without wiring
// it into rustrestgen fails this test. A merge (D147) is served by the path's
// key and {into}.
func TestTableOperationKindsCompleteness(t *testing.T) {
	reg := registry.New(naming.Default())
	db, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-tracker-db"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load fixture-tracker-db: %v", err)
	}
	api, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-tracker-api"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load fixture-tracker-api: %v", err)
	}
	// Add a PUT upsert (#679) and a restore (#1360) on Teams, the kinds the
	// fixture has none of.
	for _, set := range api.OperationSets {
		if set.Name == "Teams" {
			set.Operations = append(set.Operations, &ir.FieldDef{
				Name:       "putTeam",
				HTTPMethod: "PUT",
				RestPath:   "teams/{id}",
				Auth:       true,
				Required:   true,
				Arguments: []*ir.ArgumentDef{
					{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
					{Name: "input", Required: true, TypeRef: ir.TypeRef{Name: "CreateTeamInput"}},
				},
				TypeRef: ir.TypeRef{Name: "TeamView"},
				TableOperation: &ir.TableOperation{
					Kind:     ir.TableOperationUpsert,
					Database: "fixture-tracker-db",
					Type:     "Team",
					Key:      "id",
					Input:    "CreateTeamInput",
				},
			}, &ir.FieldDef{
				Name:           "restoreTeam",
				HTTPMethod:     "POST",
				RestPath:       "teams/{id}/restore",
				Auth:           true,
				Required:       true,
				Arguments:      []*ir.ArgumentDef{{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}}},
				TypeRef:        ir.TypeRef{Name: "TeamView"},
				TableOperation: &ir.TableOperation{Kind: ir.TableOperationRestore, Database: "fixture-tracker-db", Type: "Team", Key: "id"},
			})
		}
	}
	opts := Options{
		SchemaName:   "fixture-tracker-api",
		Dependencies: map[string]*ir.Schema{"fixture-tracker-db": db},
		Naming:       naming.Default(),
		Clock:        codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	}
	apiOut, err := apiOutputOf(api, apiSource{}, opts)
	if err != nil {
		t.Fatalf("apiOutputOf: %v", err)
	}
	output, err := Generate(api, apiOut, opts)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	served := map[string]bool{}
	rustByOp := map[string]EndpointInfo{}
	for _, ep := range output.Endpoints {
		rustByOp[ep.Namespace+"."+ep.Name] = ep
		if ep.Table != nil {
			served[ep.Table.Kind] = true
		}
	}
	unservedReasons := map[string]string{}
	for _, u := range output.UnservedTables {
		unservedReasons[u.Operation] = u.Reason
	}
	unservedKinds := map[string]string{}
	for _, ep := range apiOut.Endpoints {
		to := ep.TableOperation()
		if to == nil {
			continue
		}
		key := ep.Namespace + "." + ep.Name
		rustEp, ok := rustByOp[key]
		if !ok || rustEp.Table != nil {
			continue
		}
		if reason, ok := unservedReasons[key]; ok {
			unservedKinds[to.Kind] = reason
		}
	}

	// Kinds rustrestgen intentionally leaves to the implementation by name,
	// with a substring its unserved reason names.
	// None today: a merge (D147) is served over merge_into.
	expectedUnserved := map[string]string{}
	if merge := rustByOp["labels.mergeLabel"].Table; merge == nil {
		t.Errorf("rustrestgen: labels.mergeLabel has no handler in tables.rs")
	} else if len(merge.Path) != 2 || merge.Path[0].Name != "id" || merge.Path[1].Name != ir.TableOperationInto || !strings.Contains(merge.Literal, `"kind":"merge"`) {
		t.Errorf("rustrestgen: labels.mergeLabel's table operation is %+v, want a merge by {id} and {into}", merge)
	}

	for _, kind := range ir.TableOperationKinds {
		isServed := served[kind]
		wantReason, isExpectedUnserved := expectedUnserved[kind]
		switch {
		case isServed && isExpectedUnserved:
			t.Errorf("rustrestgen: kind %q is served in tables.rs and also listed in expectedUnserved", kind)
		case isServed:
			// Served by tables.rs.
		case isExpectedUnserved:
			reason, ok := unservedKinds[kind]
			if !ok {
				t.Errorf("rustrestgen: kind %q is expected unserved, but UnservedTables did not report an operation of that kind: %+v", kind, output.UnservedTables)
			} else if !strings.Contains(reason, wantReason) {
				t.Errorf("rustrestgen: kind %q unserved reason = %q, want substring %q", kind, reason, wantReason)
			}
		default:
			t.Errorf("rustrestgen: table operation kind %q (from ir.TableOperationKinds) is neither served nor explicitly left to the implementation", kind)
		}
	}
}

// TestProjectionTableOperationsAreServed verifies that @tableOperation read and
// list operations over a projection are served in src/tables.rs (with no
// UnservedTables entry) rather than left to hand-written implementations (D116).
func TestProjectionTableOperationsAreServed(t *testing.T) {
	db, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-finances-db"))
	if err != nil {
		t.Fatalf("load fixture-finances-db: %v", err)
	}
	api, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-finances-api"))
	if err != nil {
		t.Fatalf("load fixture-finances-api: %v", err)
	}
	// Mark listTransactions as a paginated @tableOperation over the projection
	// TransactionListRow, and add a read @tableOperation getTransaction.
	if len(api.OperationSets) == 0 || len(api.OperationSets[0].Operations) == 0 {
		t.Fatalf("fixture-finances-api missing Transactions operation set")
	}
	set := api.OperationSets[0]
	listOp := set.Operations[0]
	listOp.Page = &ir.OperationPage{DefaultLimit: 25, MaxLimit: 100}
	listOp.TableOperation = &ir.TableOperation{
		Kind:       ir.TableOperationList,
		Database:   "fixture-finances-db",
		Type:       "TransactionListRow",
		Projection: true,
	}
	set.Operations = append(set.Operations, &ir.FieldDef{
		Name:       "getTransaction",
		HTTPMethod: "GET",
		RestPath:   "transactions/{id}",
		Arguments: []*ir.ArgumentDef{
			{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
		},
		TypeRef:  ir.TypeRef{Name: "TransactionView"},
		Required: true,
		TableOperation: &ir.TableOperation{
			Kind:       ir.TableOperationRead,
			Database:   "fixture-finances-db",
			Type:       "TransactionListRow",
			Key:        "id",
			Projection: true,
		},
	})

	opts := Options{
		SchemaName:   "fixture-finances-api",
		Dependencies: map[string]*ir.Schema{"fixture-finances-db": db},
		Naming:       naming.Default(),
		Clock:        codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	}
	apiOut, err := apiOutputOf(api, apiSource{}, opts)
	if err != nil {
		t.Fatalf("apiOutputOf: %v", err)
	}
	output, err := Generate(api, apiOut, opts)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(output.UnservedTables) != 0 {
		t.Fatalf("UnservedTables = %+v, want empty for projection read/list operations", output.UnservedTables)
	}
	served := map[string]string{}
	for _, ep := range output.Endpoints {
		if ep.Table != nil {
			served[ep.Name] = ep.Table.Type
		}
	}
	if served["listTransactions"] != "TransactionListRow" || served["getTransaction"] != "TransactionListRow" {
		t.Fatalf("served table operations = %+v, want listTransactions and getTransaction over TransactionListRow", served)
	}
	dir := t.TempDir()
	if err := WriteAPI(output, dir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "src", TablesFile))
	if err != nil {
		t.Fatal(err)
	}
	tablesRS := string(data)
	for _, want := range []string{
		`pub(crate) async fn transactions_list_transactions(`,
		`pub(crate) async fn transactions_get_transaction(`,
		`"type":"TransactionListRow"`,
		`service_caller: Option<ServiceCaller>`,
	} {
		if !strings.Contains(tablesRS, want) {
			t.Errorf("src/tables.rs missing %q:\n%s", want, tablesRS)
		}
	}
}

// TestProjectionRowRulesAreServed verifies that rustrestgen accepts read and
// list @tableOperations over a projection carrying row rules (#681).
func TestProjectionRowRulesAreServed(t *testing.T) {
	db, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-finances-db"))
	if err != nil {
		t.Fatalf("load fixture-finances-db: %v", err)
	}
	api, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-finances-api"))
	if err != nil {
		t.Fatalf("load fixture-finances-api: %v", err)
	}
	set := api.OperationSets[0]
	listOp := set.Operations[0]
	listOp.Auth = true
	listOp.Page = &ir.OperationPage{DefaultLimit: 25, MaxLimit: 100}
	listOp.TableOperation = &ir.TableOperation{
		Kind:               ir.TableOperationList,
		Database:           "fixture-finances-db",
		Type:               "TransactionListRow",
		Projection:         true,
		By:                 []string{"id"},
		OverridePermission: "transactions.admin",
	}
	set.Operations = append(set.Operations, &ir.FieldDef{
		Name:       "getTransaction",
		HTTPMethod: "GET",
		RestPath:   "transactions/{id}",
		Auth:       true,
		Arguments:  []*ir.ArgumentDef{{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}}},
		TypeRef:    ir.TypeRef{Name: "TransactionView"},
		Required:   true,
		TableOperation: &ir.TableOperation{
			Kind:       ir.TableOperationRead,
			Database:   "fixture-finances-db",
			Type:       "TransactionListRow",
			Key:        "id",
			Projection: true,
			By:         []string{"id"},
		},
	})

	opts := Options{
		SchemaName:   "fixture-finances-api",
		Dependencies: map[string]*ir.Schema{"fixture-finances-db": db},
		Naming:       naming.Default(),
		Clock:        codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	}
	apiOut, err := apiOutputOf(api, apiSource{}, opts)
	if err != nil {
		t.Fatalf("apiOutputOf: %v", err)
	}
	output, err := Generate(api, apiOut, opts)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(output.UnservedTables) != 0 {
		t.Fatalf("UnservedTables = %+v, want empty", output.UnservedTables)
	}
	dir := t.TempDir()
	if err := WriteAPI(output, dir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "src", TablesFile))
	if err != nil {
		t.Fatal(err)
	}
	tablesRS := string(data)
	for _, want := range []string{
		`"type":"TransactionListRow"`,
		`"by":["id"]`,
		`"overridePermission":"transactions.admin"`,
	} {
		if !strings.Contains(tablesRS, want) {
			t.Errorf("src/tables.rs missing %q:\n%s", want, tablesRS)
		}
	}
}

// TestTableOperationsStateMachineTransitions verifies that rustrestgen embeds
// structured @stateMachine transition rules into update TableOperation JSON
// literals in src/tables.rs (and omits them on non-update operations) (D118, #686).
func TestTableOperationsStateMachineTransitions(t *testing.T) {
	reg := registry.New(naming.Default())
	db, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-tracker-db"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load fixture-tracker-db: %v", err)
	}
	api, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-tracker-api"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load fixture-tracker-api: %v", err)
	}
	issue := db.Types["Issue"]
	vals := db.Enums["IssueStatus"].Values
	s0, s1 := vals[0].Serialized(), vals[1].Serialized()
	issue.StateMachines = []*ir.StateMachine{{
		Field:       "status",
		Terminal:    []string{s1},
		Transitions: []*ir.StateTransition{{From: s0, To: []string{s1}}},
	}}

	opts := Options{
		SchemaName:   "fixture-tracker-api",
		Dependencies: map[string]*ir.Schema{"fixture-tracker-db": db},
		Naming:       naming.Default(),
		Clock:        codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	}
	apiOut, err := apiOutputOf(api, apiSource{}, opts)
	if err != nil {
		t.Fatalf("apiOutputOf: %v", err)
	}
	output, err := Generate(api, apiOut, opts)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	var updateLit, createLit string
	for _, ep := range output.Endpoints {
		if ep.Table == nil {
			continue
		}
		if ep.Name == "updateIssue" {
			updateLit = ep.Table.Literal
		}
		if ep.Name == "createIssue" {
			createLit = ep.Table.Literal
		}
	}
	wantRule := `"transitions":{"status":{"terminal":["` + s1 + `"],"moves":{"` + s0 + `":{"to":["` + s1 + `"]}}}}`
	if !strings.Contains(updateLit, wantRule) {
		t.Errorf("updateIssue literal missing %s:\n%s", wantRule, updateLit)
	}
	if strings.Contains(createLit, `"transitions"`) {
		t.Errorf("createIssue literal should not carry transitions:\n%s", createLit)
	}
}

// TestTableOperationsUpsertAndInclude verifies that rustrestgen emits upsert
// operations and nested @source include metadata in src/tables.rs (#679).
func TestTableOperationsUpsertAndInclude(t *testing.T) {
	reg := registry.New(naming.Default())
	db, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-tracker-db"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load fixture-tracker-db: %v", err)
	}
	api, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-tracker-api"), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load fixture-tracker-api: %v", err)
	}
	api.Types["IssueDetailView"] = &ir.TypeDef{
		Name:   "IssueDetailView",
		Role:   ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "fixture-tracker-db.Issue"},
		Fields: []*ir.FieldDef{
			{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
			{Name: "title", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
			{Name: "team", Required: true, TypeRef: ir.TypeRef{Name: "TeamView"}},
			{Name: "comments", Required: true, TypeRef: ir.TypeRef{Name: "CommentView", IsArray: true}},
		},
	}
	for _, set := range api.OperationSets {
		if set.Name == "Issues" {
			set.Operations = append(set.Operations, &ir.FieldDef{
				Name:       "getIssueDetail",
				HTTPMethod: "GET",
				RestPath:   "issues/{id}/detail",
				Auth:       true,
				Required:   true,
				Arguments:  []*ir.ArgumentDef{{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}}},
				TypeRef:    ir.TypeRef{Name: "IssueDetailView"},
				TableOperation: &ir.TableOperation{
					Kind:     ir.TableOperationRead,
					Database: "fixture-tracker-db",
					Type:     "Issue",
					Key:      "id",
					Include: []ir.TableOperationInclude{
						{Field: "team", Type: "Team", View: "TeamView"},
						{Field: "comments", Type: "Comment", View: "CommentView", Many: true},
					},
				},
			})
		}
	}
	opts := Options{
		SchemaName:   "fixture-tracker-api",
		Dependencies: map[string]*ir.Schema{"fixture-tracker-db": db},
		Naming:       naming.Default(),
		Clock:        codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	}
	apiOut, err := apiOutputOf(api, apiSource{}, opts)
	if err != nil {
		t.Fatalf("apiOutputOf: %v", err)
	}
	output, err := Generate(api, apiOut, opts)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	var detailLit string
	for _, ep := range output.Endpoints {
		if ep.Name == "getIssueDetail" && ep.Table != nil {
			detailLit = ep.Table.Literal
		}
	}
	for _, want := range []string{
		`"include":{`,
		`"team":{"type":"Team","key":"id","view":[`,
		`"comments":{"type":"Comment","key":"id","many":true,"view":[`,
	} {
		if !strings.Contains(detailLit, want) {
			t.Errorf("getIssueDetail literal missing %q:\n%s", want, detailLit)
		}
	}
}
