package sqlutil

import (
	"encoding/json"
	"reflect"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestSeatsOf(t *testing.T) {
	if got := SeatsOf(nil, nil); got != nil {
		t.Fatalf("SeatsOf(nil, nil) = %+v, want nil", got)
	}
	var nilSeats *SeatsModel
	if nilSeats.HasSeat("commander") {
		t.Fatal("nil SeatsModel.HasSeat should be false")
	}

	plain := &ir.TypeDef{
		Name: "Note",
		Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "id", Key: true, Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
		},
	}
	schema := &ir.Schema{
		Types: map[string]*ir.TypeDef{
			"Note": plain,
		},
	}
	if got := SeatsOf(schema, plain); got != nil {
		t.Fatalf("SeatsOf on plain table = %+v, want nil", got)
	}

	problem := &ir.TypeDef{
		Name: "Problem",
		Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "id", Key: true, Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
			{Name: "agent", TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
		},
		Behaviors: []ir.BehaviorRef{
			{
				Name:       "Seats",
				Implements: true,
				Config: json.RawMessage(`{
					"seats": {
						"responsible": { "fromField": "agent", "take": "problems.take" },
						"accountable": { "take": "problems.take" },
						"ghost": { "fromField": "missingField" }
					}
				}`),
			},
		},
	}
	occupants := &ir.TypeDef{
		Name: "ProblemSeatsOccupants",
		Role: ir.RoleDBTable,
		BehaviorTable: &ir.BehaviorTable{
			Row:      "Problem",
			Behavior: "Seats",
			Table:    "occupants",
			RowField: "problem",
		},
		Fields: []*ir.FieldDef{
			{Name: "id", Key: true, Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
			{Name: "problem", Required: true, TypeRef: ir.TypeRef{Name: "Problem"}},
			{Name: "seat", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
			{Name: "subject", Required: true, TypeRef: ir.TypeRef{Name: "string"}},
		},
	}
	schema.Types["Problem"] = problem
	// Without occupants sub-table, SeatsOf returns nil.
	if got := SeatsOf(schema, problem); got != nil {
		t.Fatalf("SeatsOf without occupants sub-table = %+v, want nil", got)
	}

	schema.Types["ProblemSeatsOccupants"] = occupants
	got := SeatsOf(schema, problem)
	want := &SeatsModel{
		Table:         "problem_seats_occupants",
		RowColumn:     "problem_seats_occupants.problem_id",
		SeatColumn:    "problem_seats_occupants.seat",
		SubjectColumn: "problem_seats_occupants.subject",
		Seats: []SeatModel{
			{Name: "accountable"},
			{Name: "ghost"},
			{Name: "responsible", FromField: "agent"},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SeatsOf =\n%+v\nwant\n%+v", got, want)
	}
	if !got.HasSeat("responsible") || !got.HasSeat("accountable") || got.HasSeat("missing") {
		t.Errorf("HasSeat mismatch on %+v", got)
	}
}
