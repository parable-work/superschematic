package registry

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

func validatedUse(t *testing.T, reg *Registry, name, config string) ir.BehaviorRef {
	t.Helper()
	behavior, ok := reg.Behavior(name)
	if !ok {
		t.Fatalf("missing behavior %s", name)
	}
	ref := ir.BehaviorRef{Name: name, Config: json.RawMessage(config)}
	if err := behavior.ValidateUse(&ref); err != nil {
		t.Fatal(err)
	}
	return ref
}

func TestFormulasReadersFor(t *testing.T) {
	reg := New(naming.Default())
	ref := validatedUse(t, reg, "Formulas", `{
		"fields": {"total": {"from": ["price"], "function": "compute"}},
		"permission":"settle",
		"before": {"first":"rank","next":"position","also":"rank"},
		"lookups": {
			"zebra": {"schema":"Vendor","key":{"code":"vendor","region":"area"}},
			"alpha": {"schema":"Currency","key":{"id":"currency"}},
			"again": {"schema":"Vendor","key":{"region":"area","code":"vendor"}},
			"own": {"schema":"Invoice","key":{"id":"currency"}}
		}
	}`)
	wantHears := []string{"Invoice", "Vendor", "Currency"}
	if got := reg.BehaviorHearsFor("Invoice", ref); !slices.Equal(got, wantHears) {
		t.Errorf("prepared lookup order = %v, want %v", got, wantHears)
	}
	if got := reg.BehaviorHears("Invoice", ref.Name, ref.Config); !slices.Equal(got, wantHears) {
		t.Errorf("raw lookup order = %v, want %v", got, wantHears)
	}
	wantOrder := []string{"position", "rank"}
	if got := RowOrdersFor(ref); !slices.Equal(got, wantOrder) || !slices.Equal(got, RowOrders(ref.Name, ref.Config)) {
		t.Errorf("row orders = %v, want %v", got, wantOrder)
	}
	wantKeys := [][]string{{"area", "vendor"}, {"currency"}}
	if got := LookupKeysFor(ref); !reflect.DeepEqual(got, wantKeys) || !reflect.DeepEqual(got, LookupKeys(ref.Name, ref.Config)) {
		t.Errorf("lookup keys = %v, want %v", got, wantKeys)
	}

	// Keep the independent row-before read if lookups is malformed. The
	// other members of a use can be consulted even after validation fails.
	ref.Config = json.RawMessage(`{"before":{"previous":"rank"},"lookups":[]}`)
	if got := reg.BehaviorHearsFor("Invoice", ref); !slices.Equal(got, []string{"Invoice"}) {
		t.Errorf("malformed lookups lost the row-before read: %v", got)
	}
	if got := RowOrdersFor(ref); !slices.Equal(got, []string{"rank"}) || LookupKeysFor(ref) != nil {
		t.Errorf("malformed lookups gave orders %v and keys %v", got, LookupKeysFor(ref))
	}
}

func TestBehaviorReadsAndPermissionsFor(t *testing.T) {
	reg := New(naming.Default())
	pins := validatedUse(t, reg, "Evidence", `{"schemas":["Document","Note"]}`)
	reads := BehaviorReadsFor(pins)
	if !slices.Equal(reads, []string{"Document", "Note"}) {
		t.Fatalf("evidence reads = %v", reads)
	}
	reads[0] = "Edited"
	if got := BehaviorReadsFor(pins); !slices.Equal(got, []string{"Document", "Note"}) {
		t.Errorf("caller changed cached evidence reads: %v", got)
	}
	ref := validatedUse(t, reg, "Recurrence", `{
		"anchors":["relative"],
		"holidays":{"table":"Holiday","calendarField":"calendar","dateField":"day","field":"calendar"},
		"relative":{"type":"Project","via":"project","field":"due"},
		"permission":"read", "managePermission":"manage"
	}`)
	if got := BehaviorReadsFor(ref); !slices.Equal(got, []string{"Holiday", "Project"}) || !slices.Equal(got, BehaviorReads(ref.Name, ref.Config)) {
		t.Errorf("recurrence reads = %v", got)
	}
	op := BehaviorOperation{Permissions: []string{"managePermission|permission"}}
	if got := OperationPermissionsFor(op, ref); !slices.Equal(got, []string{"manage"}) || !slices.Equal(got, OperationPermissions(op, ref.Config)) {
		t.Errorf("permissions = %v", got)
	}
	ref.Config = json.RawMessage(`{"anchors":["calendar"],"permission":"read"}`)
	if got := OperationPermissionsFor(op, ref); !slices.Equal(got, []string{"read"}) || BehaviorReadsFor(ref) != nil {
		t.Errorf("edited use gave permissions %v and reads %v", got, BehaviorReadsFor(ref))
	}
}

func TestBehaviorListensDeadlinesAndEventsFor(t *testing.T) {
	reg := New(naming.Default())
	ref := validatedUse(t, reg, "Reactions", `{"rules":[{
		"when":{"allTerminal":{"schema":"Task","link":"project","outcomes":["success"]}},
		"then":{"each":{"schema":"Task","link":"project"},"set":{"complete":true}}
	}]}`)
	want := []BehaviorListen{{Type: "Task", Link: "project"}}
	if got := reg.BehaviorListensFor(ref); !slices.Equal(got, want) || !slices.Equal(got, reg.BehaviorListens(ref.Name, ref.Config)) {
		t.Errorf("listens = %v", got)
	}
	if !TableArmsDeadlinesFor(ref, true) || TableArmsDeadlinesFor(ref, false) || !TableArmsDeadlines(ref.Name, true, ref.Config) {
		t.Error("expected each to arm deadlines only when declared")
	}
	ref.Config = json.RawMessage(`{"rules":[{"then":{"each":null}}]}`)
	if TableArmsDeadlinesFor(ref, true) || reg.BehaviorListensFor(ref) != nil {
		t.Error("null each with no when should not arm deadlines or listen")
	}
	comments := validatedUse(t, reg, "Comments", `{"events":true}`)
	behavior, _ := reg.Behavior(comments.Name)
	got := UseEventsFor(behavior, comments)
	if len(got) != len(behavior.Events)+2 || !reflect.DeepEqual(got, UseEvents(behavior, comments.Config)) {
		t.Errorf("unexpected comment events: %v", got)
	}
	for _, bad := range []string{`{"events":"true"}`, `{"events":null}`, `{"events":true`, `{}`, ""} {
		comments.Config = json.RawMessage(bad)
		if got := UseEventsFor(behavior, comments); !reflect.DeepEqual(got, behavior.Events) {
			t.Errorf("config %q added events: %v", bad, got)
		}
	}
}
