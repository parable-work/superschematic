package registry

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

func TestEventKindsUnifiesEventsAndBehaviors(t *testing.T) {
	reg := New(naming.Default())
	db := ir.NewSchema("work-db", ir.SchemaKindDB)
	db.Types["Ticket"] = &ir.TypeDef{
		Name: "Ticket",
		Role: ir.RoleDBTable,
		Events: []*ir.EventDef{
			{Kind: "ticket.assigned", Title: "title"},
		},
		RowReferences: &ir.RowReferencesDef{},
		Behaviors: []ir.BehaviorRef{
			{Name: "Comments", Implements: true, Config: json.RawMessage(`{"events":true}`)},
		},
	}
	db.Types["Duty"] = &ir.TypeDef{
		Name: "Duty",
		Role: ir.RoleDBTable,
		Behaviors: []ir.BehaviorRef{
			{Name: "Recurrence", Implements: true},
		},
	}
	db.Types["Note"] = &ir.TypeDef{
		Name: "Note",
		Role: ir.RoleDBTable,
		Behaviors: []ir.BehaviorRef{
			// Comments without events: true emits no events.
			{Name: "Comments", Implements: true, Config: json.RawMessage(`{}`)},
		},
	}
	db.Types["NoticeRoute"] = &ir.TypeDef{
		Name:     "NoticeRoute",
		Role:     ir.RoleDBTable,
		Notifier: &ir.NotifierDef{Part: ir.NotifierRoutes},
	}

	got := reg.EventKinds(db)
	want := []DeclaredEventKind{
		{Kind: "channel.down", Table: ""},
		{Kind: "comments.mentioned", Table: "Ticket"},
		{Kind: "comments.replied", Table: "Ticket"},
		{Kind: "recurrence.due", Table: "Duty"},
		{Kind: "recurrence.missed", Table: "Duty"},
		{Kind: "recurrence.opened", Table: "Duty"},
		{Kind: "recurrence.reminded", Table: "Duty"},
		{Kind: "reference.cleared", Table: "Ticket"},
		{Kind: "ticket.assigned", Table: "Ticket"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("EventKinds =\n%#v\nwant\n%#v", got, want)
	}
}
