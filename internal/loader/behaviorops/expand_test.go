package behaviorops

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/behaviorfields"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// A use's config permissions are every string under a key named
// permission or ending in Permission, at any depth, sorted and each once:
// a Workflow's transitions' and its overridePermission (D104), which moves a
// caller past a transition's by and so is checked by transition too.
func TestConfigPermissionsNameOverridePermission(t *testing.T) {
	config := []byte(`{
	  "states": ["open", "answered", "closed"],
	  "transitions": [
	    {"from": "open", "to": "answered", "by": ["askedOf"]},
	    {"from": "answered", "to": "closed", "by": ["askedOf"], "permission": "questions.close"},
	    {"from": "closed", "to": "open", "permission": "questions.close"}
	  ],
	  "overridePermission": "questions.moderate",
	  "repeat": "unchanged"
	}`)
	if got, want := ConfigPermissions(config), []string{"questions.close", "questions.moderate"}; !slices.Equal(got, want) {
		t.Errorf("ConfigPermissions = %v, want %v", got, want)
	}
	for _, none := range []string{``, `{}`, `{"states": ["open"], "transitions": [], "overridePermission": ""}`, `{"permissions": "not.one"}`} {
		if got := ConfigPermissions([]byte(none)); len(got) != 0 {
			t.Errorf("ConfigPermissions(%s) = %v, want none", none, got)
		}
	}
}

func TestRecurrenceDueUsesLocalDateTimeScalar(t *testing.T) {
	reg := registry.New(naming.Default())
	db := ir.NewSchema("filings-db", ir.SchemaKindDB)
	db.Types["Filing"] = &ir.TypeDef{
		Name: "Filing",
		Role: ir.RoleDBTable,
		Behaviors: []ir.BehaviorRef{{
			Name:       "Recurrence",
			Implements: true,
			Config:     json.RawMessage(`{"anchors":["calendar"]}`),
		}},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	if _, err := behaviorfields.Expand(db, reg); err != nil {
		t.Fatal(err)
	}
	api := ir.NewSchema("filings-api", ir.SchemaKindAPI)
	api.OperationSets = []*ir.OperationSet{{
		Name:               "FilingRecurrence",
		BehaviorOperations: &ir.BehaviorOperationsConfig{Type: "Filing"},
	}}
	api.Workers = []*ir.Worker{{
		Name:           "FilingDeadlines",
		BehaviorWorker: &ir.BehaviorWorkerConfig{Type: "Filing"},
	}}

	opScalars, err := Expand(api, db, reg)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(opScalars, "Temporal.LocalDateTime") {
		t.Fatalf("Expand scalars = %v, want Temporal.LocalDateTime", opScalars)
	}
	workerScalars, err := ExpandWorkers(api, db, reg)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(workerScalars, "Temporal.LocalDateTime") {
		t.Fatalf("ExpandWorkers scalars = %v, want Temporal.LocalDateTime", workerScalars)
	}

	for _, typeName := range []string{
		"FilingRecurrenceCompleteResult",
		"FilingRecurrenceSkipResult",
		"FilingRecurrenceMoveOneResult",
		"FilingRecurrenceListOccurrencesResultItems",
		"FilingRecurrenceOpenedPayload",
		"FilingRecurrenceRemindedPayload",
		"FilingRecurrenceDuePayload",
		"FilingRecurrenceMissedPayload",
	} {
		td := api.Types[typeName]
		if td == nil {
			t.Fatalf("missing expanded type %s", typeName)
		}
		var due *ir.FieldDef
		for _, fd := range td.Fields {
			if fd.Name == "due" {
				due = fd
				break
			}
		}
		if due == nil {
			t.Fatalf("%s has no due field", typeName)
		}
		if due.TypeRef.Name != "Temporal.LocalDateTime" {
			t.Errorf("%s.due type = %q, want Temporal.LocalDateTime", typeName, due.TypeRef.Name)
		}
		if due.ValidateMinLength != nil || due.ValidateMaxLength != nil || due.ValidatePattern != "" {
			t.Errorf("%s.due copied redundant string validations: min=%v max=%v pattern=%q", typeName, due.ValidateMinLength, due.ValidateMaxLength, due.ValidatePattern)
		}
	}
}

func TestPerOperationPermissionsOnBudgetLeaseRetriesAndSchedules(t *testing.T) {
	reg := registry.New(naming.Default())
	db := ir.NewSchema("ops-db", ir.SchemaKindDB)
	db.Types["Job"] = &ir.TypeDef{
		Name: "Job",
		Role: ir.RoleDBTable,
		Behaviors: []ir.BehaviorRef{
			{
				Name:       "Budget",
				Implements: true,
				Config:     json.RawMessage(`{"meters":{"tokens":{"limit":1000}},"limitPermission":"jobs.limit","observePermission":"jobs.observe"}`),
			},
			{
				Name:       "Lease",
				Implements: true,
				Config:     json.RawMessage(`{"ttlMs":60000,"acquirePermission":"jobs.acquire","overridePermission":"jobs.override","directPermission":"jobs.direct"}`),
			},
			{
				Name:       "Retries",
				Implements: true,
				Config:     json.RawMessage(`{"classes":{"timeout":{"attempts":3}},"totalAttempts":3,"exhaustedState":"failed","limitsPermission":"jobs.caps","permission":"jobs.attempt"}`),
			},
			{
				Name:       "Schedules",
				Implements: true,
				Config:     json.RawMessage(`{"max":4,"kinds":["after"],"outcomes":["ok"],"permission":"jobs.schedule"}`),
			},
			{
				Name:       "Workflow",
				Implements: true,
				Config:     json.RawMessage(`{"states":["queued","failed"],"transitions":[{"from":"queued","to":"failed"}]}`),
			},
		},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
		},
	}
	if _, err := behaviorfields.Expand(db, reg); err != nil {
		t.Fatal(err)
	}
	api := ir.NewSchema("ops-api", ir.SchemaKindAPI)
	api.OperationSets = []*ir.OperationSet{{
		Name:               "JobOps",
		BehaviorOperations: &ir.BehaviorOperationsConfig{Type: "Job"},
	}}
	if _, err := Expand(api, db, reg); err != nil {
		t.Fatal(err)
	}

	got := map[string][]string{}
	for _, op := range api.OperationSets[0].Operations {
		if op.BehaviorOperation != nil {
			got[op.Name] = op.BehaviorOperation.Permissions
		}
	}
	want := map[string][]string{
		"budgetReserve":           nil,
		"budgetCheckReserve":      nil,
		"budgetRecordUsage":       nil,
		"budgetSettle":            nil,
		"budgetSetLimit":          {"jobs.limit"},
		"budgetReserveFor":        nil,
		"budgetSettleFor":         nil,
		"budgetRecordUsageFor":    nil,
		"budgetObserve":           {"jobs.observe"},
		"leaseAcquire":            {"jobs.acquire"},
		"leaseHeartbeat":          nil,
		"leaseRelease":            {"jobs.override"},
		"leaseExpire":             {"jobs.override"},
		"leaseDirect":             {"jobs.direct"},
		"leaseAcknowledge":        nil,
		"leaseExpireHolder":       {"jobs.override"},
		"leaseResetExpiries":      {"jobs.override"},
		"retriesRecordAttempt":    {"jobs.attempt"},
		"schedulesSetSchedule":    {"jobs.schedule"},
		"schedulesPauseSchedule":  {"jobs.schedule"},
		"schedulesResumeSchedule": {"jobs.schedule"},
		"schedulesCancelSchedule": {"jobs.schedule"},
		"schedulesReportRun":      {"jobs.schedule"},
		"schedulesListSchedules":  {"jobs.schedule"},
	}
	for name, wantPerms := range want {
		if !slices.Equal(got[name], wantPerms) {
			t.Errorf("%s permissions = %v, want %v", name, got[name], wantPerms)
		}
	}
}

// Revisions' approve and reject check its review permission and the rest
// of its operations none (D103's step 5).
func TestPerOperationPermissionsOnRevisions(t *testing.T) {
	reg := registry.New(naming.Default())
	db := ir.NewSchema("ops-db", ir.SchemaKindDB)
	db.Types["Policy"] = &ir.TypeDef{
		Name: "Policy",
		Role: ir.RoleDBTable,
		Behaviors: []ir.BehaviorRef{{
			Name:       "Revisions",
			Implements: true,
			Config:     json.RawMessage(`{"review":{"permission":"policies.review"}}`),
		}},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			{Name: "title", TypeRef: ir.TypeRef{Name: "string"}},
		},
	}
	if _, err := behaviorfields.Expand(db, reg); err != nil {
		t.Fatal(err)
	}
	api := ir.NewSchema("ops-api", ir.SchemaKindAPI)
	api.OperationSets = []*ir.OperationSet{{
		Name:               "PolicyOps",
		BehaviorOperations: &ir.BehaviorOperationsConfig{Type: "Policy"},
	}}
	if _, err := Expand(api, db, reg); err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, op := range api.OperationSets[0].Operations {
		if op.BehaviorOperation != nil {
			got[op.Name] = op.BehaviorOperation.Permissions
		}
	}
	want := map[string][]string{
		"revisionsListRevisions":   nil,
		"revisionsGetRevision":     nil,
		"revisionsNameRevision":    nil,
		"revisionsRestoreRevision": nil,
		"revisionsPropose":         nil,
		"revisionsApprove":         {"policies.review"},
		"revisionsReject":          {"policies.review"},
		"revisionsListProposals":   nil,
	}
	for name, wantPerms := range want {
		if _, ok := got[name]; !ok {
			t.Errorf("no operation %s among %v", name, got)
		}
		if !slices.Equal(got[name], wantPerms) {
			t.Errorf("%s permissions = %v, want %v", name, got[name], wantPerms)
		}
	}
}

// A parameter whose null is a value of its own is named on its operation
// (#1360): Tree's parent, whose null is the top. Its input's type makes it
// optional, as one that takes no null, which a server leaves out when null,
// and marks it, so the generated types hold its null apart from absent.
func TestAParameterThatTakesNullIsNamedOnItsOperation(t *testing.T) {
	reg := registry.New(naming.Default())
	db := ir.NewSchema("pages-db", ir.SchemaKindDB)
	db.Types["Page"] = &ir.TypeDef{
		Name:      "Page",
		Role:      ir.RoleDBTable,
		Behaviors: []ir.BehaviorRef{{Name: "Tree", Implements: true, Config: json.RawMessage(`{"parent":"parent"}`)}},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			{Name: "parent", TypeRef: ir.TypeRef{Name: "Page"}},
		},
	}
	if _, err := behaviorfields.Expand(db, reg); err != nil {
		t.Fatal(err)
	}
	api := ir.NewSchema("pages-api", ir.SchemaKindAPI)
	api.OperationSets = []*ir.OperationSet{{Name: "PageActions", BehaviorOperations: &ir.BehaviorOperationsConfig{Type: "Page"}}}
	if _, err := Expand(api, db, reg); err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"moveTo": {"parent"}, "copy": {"parent"}, "ancestors": nil, "subtree": nil}
	for _, op := range api.OperationSets[0].Operations {
		wanted, ok := want[op.BehaviorOperation.Operation]
		if !ok {
			t.Errorf("unexpected operation %s", op.Name)
		} else if !slices.Equal(op.BehaviorOperation.Nulls, wanted) {
			t.Errorf("%s's nulls = %v, want %v", op.Name, op.BehaviorOperation.Nulls, wanted)
		}
		for _, arg := range op.Arguments {
			if arg.Name != ir.BehaviorInputArgument {
				continue
			}
			var marked []string
			for _, field := range api.Types[arg.TypeRef.Name].Fields {
				if field.TakesNull {
					marked = append(marked, field.Name)
				}
			}
			if !slices.Equal(marked, wanted) {
				t.Errorf("%s takes null at %v, want %v", arg.TypeRef.Name, marked, wanted)
			}
		}
		delete(want, op.BehaviorOperation.Operation)
	}
	if len(want) != 0 {
		t.Errorf("no operation of %v", want)
	}
}
