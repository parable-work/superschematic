package permcatalog_test

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/permcatalog"
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

const fixturesDir = "../../loader/tsreader/testdata/services"

// TestCatalogListsAWorkflowsOverridePermission (D104): an API that serves
// a table's behavior operations lists, under its Workflow's transition,
// the permission a transition names and the overridePermission that moves
// a caller past by, both of which the core checks; a Workflow that names
// neither lists none. fixture-workflow-principals-api serves
// fixture-workflow-principals-db's Question, whose status names
// questions.close and questions.moderate, which reassignQuestion's route
// requires too.
func TestCatalogListsAWorkflowsOverridePermission(t *testing.T) {
	const api, db = "fixture-workflow-principals-api", "fixture-workflow-principals-db"
	dbSchema, err := loader.LoadService(filepath.Join(fixturesDir, db))
	if err != nil {
		t.Fatal(err)
	}
	apiSchema, err := loader.LoadService(filepath.Join(fixturesDir, api), loader.WithWarnings(func(*verify.Diagnostic) {}))
	if err != nil {
		t.Fatal(err)
	}
	output, err := apigen.Generate(apiSchema, apigen.Options{
		Provider:           sessionauth.Provider{},
		SchemaName:         api,
		ModulePath:         "example.com/schemas/api/" + api,
		TypesModule:        "example.com/schemas/types/go/" + api,
		Dependencies:       map[string]*ir.Schema{db: dbSchema},
		ModuleDependencies: []string{"example.com/schemas/types/go/" + db},
	})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := permcatalog.Parse([]byte(output.PermissionCatalogJSON))
	if err != nil {
		t.Fatalf("permissions.json: %v\n%s", err, output.PermissionCatalogJSON)
	}
	operations := map[string][]string{}
	for _, p := range catalog.Permissions {
		operations[p.Name] = p.Operations
	}
	want := map[string][]string{
		"questions.close":    {"QuestionStatusTransitionHandler"},
		"questions.moderate": {"QuestionAdminReassignQuestionHandler", "QuestionStatusTransitionHandler"},
	}
	if len(operations) != len(want) {
		t.Errorf("the catalog = %v, want %v", operations, want)
	}
	for name, ops := range want {
		if got := operations[name]; !slices.Equal(got, ops) {
			t.Errorf("%s is required by %v, want %v", name, got, ops)
		}
	}
}

// TestCatalogListsASeatsTakeAndAssign (D104): an API that serves a table's
// Seats lists, under the operations of Seats that check them, the take and
// assign permissions its seats name, which no member's name says is a
// permission, and under Reconcile's observe its observePermission, each of which the
// core checks. fixture-seats-api serves fixture-seats-db's Problem, whose
// seats take problems.own and problems.work and assign problems.assign and
// problems.release, and whose status names problems.override, and its
// Sandbox, whose observed names sandboxes.observe and whose status's stop
// sandboxes.stop.
func TestCatalogListsASeatsTakeAndAssign(t *testing.T) {
	const api, db = "fixture-seats-api", "fixture-seats-db"
	dbSchema, err := loader.LoadService(filepath.Join(fixturesDir, db))
	if err != nil {
		t.Fatal(err)
	}
	apiSchema, err := loader.LoadService(filepath.Join(fixturesDir, api), loader.WithWarnings(func(*verify.Diagnostic) {}))
	if err != nil {
		t.Fatal(err)
	}
	output, err := apigen.Generate(apiSchema, apigen.Options{
		Provider:           sessionauth.Provider{},
		SchemaName:         api,
		ModulePath:         "example.com/schemas/api/" + api,
		TypesModule:        "example.com/schemas/types/go/" + api,
		Dependencies:       map[string]*ir.Schema{db: dbSchema},
		ModuleDependencies: []string{"example.com/schemas/types/go/" + db},
	})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := permcatalog.Parse([]byte(output.PermissionCatalogJSON))
	if err != nil {
		t.Fatalf("permissions.json: %v\n%s", err, output.PermissionCatalogJSON)
	}
	operations := map[string][]string{}
	for _, p := range catalog.Permissions {
		operations[p.Name] = p.Operations
	}
	// Seats' declaration says which operation checks which (D103's step
	// 5): takeSeat a seat's take and assign, leaveSeat its assign, and
	// listSeats none.
	both := []string{"ProblemSeatsLeaveSeatHandler", "ProblemSeatsTakeSeatHandler"}
	take := []string{"ProblemSeatsTakeSeatHandler"}
	want := map[string][]string{
		"problems.assign":   both,
		"problems.own":      take,
		"problems.release":  both,
		"problems.work":     take,
		"problems.override": {"ProblemStatusTransitionHandler"},
		"sandboxes.observe": {"SandboxObservedObserveHandler"},
		"sandboxes.stop":    {"SandboxStatusTransitionHandler"},
	}
	if len(operations) != len(want) {
		t.Errorf("the catalog = %v, want %v", operations, want)
	}
	for name, ops := range want {
		if got := operations[name]; !slices.Equal(got, ops) {
			t.Errorf("%s is required by %v, want %v", name, got, ops)
		}
	}
}

// TestCatalogListsSchedulesPermission (D104): an API that serves a table's
// Schedules lists its config's permission under each of Schedules' six
// operations, each of which the core checks; the behavior worker's
// permissions are its own, which no route requires. fixture-schedules-api
// serves fixture-schedules-db's Problem, whose Schedules names
// problems.schedule and whose status names none.
func TestCatalogListsSchedulesPermission(t *testing.T) {
	const api, db = "fixture-schedules-api", "fixture-schedules-db"
	dbSchema, err := loader.LoadService(filepath.Join(fixturesDir, db))
	if err != nil {
		t.Fatal(err)
	}
	apiSchema, err := loader.LoadService(filepath.Join(fixturesDir, api), loader.WithWarnings(func(*verify.Diagnostic) {}))
	if err != nil {
		t.Fatal(err)
	}
	output, err := apigen.Generate(apiSchema, apigen.Options{
		Provider:           sessionauth.Provider{},
		SchemaName:         api,
		ModulePath:         "example.com/schemas/api/" + api,
		TypesModule:        "example.com/schemas/types/go/" + api,
		Dependencies:       map[string]*ir.Schema{db: dbSchema},
		ModuleDependencies: []string{"example.com/schemas/types/go/" + db},
	})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := permcatalog.Parse([]byte(output.PermissionCatalogJSON))
	if err != nil {
		t.Fatalf("permissions.json: %v\n%s", err, output.PermissionCatalogJSON)
	}
	operations := map[string][]string{}
	for _, p := range catalog.Permissions {
		operations[p.Name] = p.Operations
	}
	want := map[string][]string{
		"problems.schedule": {"ProblemSchedulesCancelScheduleHandler", "ProblemSchedulesListSchedulesHandler", "ProblemSchedulesPauseScheduleHandler",
			"ProblemSchedulesReportRunHandler", "ProblemSchedulesResumeScheduleHandler", "ProblemSchedulesSetScheduleHandler"},
	}
	if len(operations) != len(want) {
		t.Errorf("the catalog = %v, want %v", operations, want)
	}
	for name, ops := range want {
		if got := operations[name]; !slices.Equal(got, ops) {
			t.Errorf("%s is required by %v, want %v", name, got, ops)
		}
	}
}

// catalogOf generates the API api over its database db and reads its
// permission catalog, by permission: the operations that require each.
func catalogOf(t *testing.T, api, db string) map[string][]string {
	t.Helper()
	dbSchema, err := loader.LoadService(filepath.Join(fixturesDir, db))
	if err != nil {
		t.Fatal(err)
	}
	apiSchema, err := loader.LoadService(filepath.Join(fixturesDir, api), loader.WithWarnings(func(*verify.Diagnostic) {}))
	if err != nil {
		t.Fatal(err)
	}
	output, err := apigen.Generate(apiSchema, apigen.Options{
		Provider:           sessionauth.Provider{},
		SchemaName:         api,
		ModulePath:         "example.com/schemas/api/" + api,
		TypesModule:        "example.com/schemas/types/go/" + api,
		Dependencies:       map[string]*ir.Schema{db: dbSchema},
		ModuleDependencies: []string{"example.com/schemas/types/go/" + db},
	})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := permcatalog.Parse([]byte(output.PermissionCatalogJSON))
	if err != nil {
		t.Fatalf("permissions.json: %v\n%s", err, output.PermissionCatalogJSON)
	}
	operations := map[string][]string{}
	for _, p := range catalog.Permissions {
		operations[p.Name] = p.Operations
	}
	return operations
}

// TestCatalogListsPoolsPermission (D104): an API that serves a table's Pool
// lists its config's permission under markOut and reportRoom, the two
// operations Pool's declaration says check it (D103's step 5), and not
// under the table's pick, which checks none; and Budget's
// observePermission under each of Budget's nine, since Budget's
// declaration says none, so a use's config's permissions are listed under
// every operation of the use. fixture-pool-api serves fixture-pool-db's Account, whose
// Pool names accounts.pool and whose Budget names accounts.observe.
func TestCatalogListsPoolsPermission(t *testing.T) {
	operations := catalogOf(t, "fixture-pool-api", "fixture-pool-db")
	want := map[string][]string{
		"accounts.pool":    {"AccountPoolMarkOutHandler", "AccountPoolReportRoomHandler"},
		"accounts.observe": {"AccountBudgetObserveHandler"},
	}
	if len(operations) != len(want) {
		t.Errorf("the catalog = %v, want %v", operations, want)
	}
	for name, ops := range want {
		if got := operations[name]; !slices.Equal(got, ops) {
			t.Errorf("%s is required by %v, want %v", name, got, ops)
		}
	}
}

// TestCatalogListsExpireHoldersOverridePermission (D104): an API that serves
// a table's Lease lists its overridePermission under expireHolder, an
// operation of the table as a whole, which checks it, beside every other
// operation of the use. fixture-agents-api serves fixture-agents-db's Job,
// whose Lease names jobs.override.
func TestCatalogListsExpireHoldersOverridePermission(t *testing.T) {
	operations := catalogOf(t, "fixture-agents-api", "fixture-agents-db")
	if got := operations["jobs.override"]; !slices.Contains(got, "JobLeaseExpireHolderHandler") || !slices.Contains(got, "JobLeaseExpireHandler") {
		t.Errorf("jobs.override is required by %v, want expireHolder and expire among them", got)
	}
}

// TestCatalogListsEachOperationsOwnPermission (D103's step 5): Comments',
// Derived's, Payments' and Recurrence's declarations say which operation
// checks which permission, so an API that serves them lists each
// permission under the operations that check it alone, not under every
// operation of the use.
// fixture-comments-api serves fixture-comments-db's Ticket, whose Comments
// names tickets.moderate as its moderatePermission;
// fixture-payments-api serves fixture-payments-db's Order, whose refunds
// name payments.refund and whose record names payments.record, and its
// Refund, whose record names payments.record; fixture-recurrence-api serves
// fixture-recurrence-db's Filing, whose permission is filings.work and whose
// managePermission is filings.manage; fixture-derived-provenance-api serves
// fixture-derived-provenance-db's Ticket, whose deriver needs tickets.derive
// and whose Provenance's review tickets.review, and its Article, whose
// deriver needs articles.derive.
func TestCatalogListsEachOperationsOwnPermission(t *testing.T) {
	for _, tc := range []struct {
		api, db string
		want    map[string][]string
	}{
		{"fixture-payments-api", "fixture-payments-db", map[string][]string{
			"payments.record": {
				"OrderPaymentsPaymentsListPaymentActionsHandler", "OrderPaymentsPaymentsRecordPaymentEventHandler", "OrderPaymentsPaymentsSettleRefundForHandler",
				"RefundPaymentsPaymentsListPaymentActionsHandler", "RefundPaymentsPaymentsRecordPaymentEventHandler", "RefundPaymentsPaymentsSettleRefundForHandler",
			},
			"payments.refund": {"OrderPaymentsPaymentsRefundPaymentHandler"},
		}},
		// A managePermission is checked in place of permission, not beside it.
		{"fixture-recurrence-api", "fixture-recurrence-db", map[string][]string{
			"filings.manage": {"FilingRecurrenceMoveOneHandler", "FilingRecurrenceSetRecurrenceHandler", "FilingRecurrenceSkipHandler"},
			"filings.work":   {"FilingRecurrenceCompleteHandler", "FilingRecurrenceListOccurrencesHandler"},
		}},
		// Comments' moderatePermission is checked by the operations that
		// act on another's message alone, not by post, react or a read.
		{"fixture-comments-api", "fixture-comments-db", map[string][]string{
			"tickets.moderate": {"TicketCommentsCommentsDeleteMessageHandler", "TicketCommentsCommentsEditHandler", "TicketCommentsCommentsPurgeHandler"},
		}},
		// rederive checks no permission of Derived's.
		{"fixture-derived-provenance-api", "fixture-derived-provenance-db", map[string][]string{
			"articles.derive": {"ArticleSummariesDerivedApplyDerivedHandler", "ArticleSummariesDerivedFailedDerivationsHandler", "ArticleSummariesDerivedSettleDerivationsHandler", "ArticleSummariesDerivedStaleDerivationsHandler"},
			"tickets.derive":  {"TicketTriageDerivedApplyDerivedHandler", "TicketTriageDerivedFailedDerivationsHandler", "TicketTriageDerivedSettleDerivationsHandler", "TicketTriageDerivedStaleDerivationsHandler"},
			"tickets.review":  {"TicketTriageProvenanceAcceptHandler", "TicketTriageProvenanceRejectHandler"},
		}},
	} {
		t.Run(tc.api, func(t *testing.T) {
			operations := catalogOf(t, tc.api, tc.db)
			if len(operations) != len(tc.want) {
				t.Errorf("the catalog = %v, want %v", operations, tc.want)
			}
			for name, ops := range tc.want {
				if got := operations[name]; !slices.Equal(got, ops) {
					t.Errorf("%s is required by %v, want %v", name, got, ops)
				}
			}
		})
	}
}
