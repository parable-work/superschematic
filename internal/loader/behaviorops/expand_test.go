package behaviorops

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/behaviorfields"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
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
