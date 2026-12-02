package verify

import (
	"slices"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestDeriversRefusedInIR: an API schema authored as IR is held to what
// @deriver takes (D74): schemas each named once, a
// concurrency of one or more, a batch size from 1 to 100, a name no other
// deriver, worker, job, type or operation set takes, and a member of the
// generated Derivers no other deriver takes; and only an API declares a
// deriver.
func TestDeriversRefusedInIR(t *testing.T) {
	schema := ir.NewSchema("tickets", ir.SchemaKindAPI)
	schema.AuthDB = "tickets-db"
	schema.Types["TicketView"] = &ir.TypeDef{Name: "TicketView", Role: ir.RoleAPIView}
	schema.OperationSets = []*ir.OperationSet{{Name: "TicketQueries"}}
	schema.Jobs = []*ir.Job{{Name: "CloseTickets"}}
	schema.Workers = []*ir.Worker{{Name: "AnswerPings", Queue: "Ticket"}}
	schema.Derivers = []*ir.Deriver{
		{Name: "TriageTickets", Schemas: []string{"Ticket"}},
		{Name: "TriageTickets"},
		{Name: "Twice", Schemas: []string{"Ticket", "Ticket"}},
		{Name: "Negative", Concurrency: -1},
		{Name: "TooLarge", BatchSize: 101},
		{Name: "TicketView"},
		{Name: "TicketQueries"},
		{Name: "CloseTickets"},
		{Name: "AnswerPings"},
		{Name: "triageTickets"},
	}
	r := &Result{}
	checkDerivers(schema, Input{}, r)
	var got []string
	for _, d := range r.Errors {
		got = append(got, d.Msg)
	}
	want := []string{
		"deriver TriageTickets is declared twice",
		"deriver Twice: names schema Ticket twice",
		"deriver Negative: concurrency is -1; it is one or more",
		"deriver TooLarge: batchSize is 101; it is from 1 to 100",
		"deriver TicketView takes the name of a type of the schema; a deriver's class is no type, so give one of them another name",
		"deriver TicketQueries takes the name of an operation set of the schema; give one of them another name",
		"deriver CloseTickets takes the name of a job of the schema, and both would be the deployable tickets-close-tickets; give one of them another name",
		"deriver AnswerPings takes the name of a worker of the schema, and both would be the deployable tickets-answer-pings; give one of them another name",
		"derivers TriageTickets and triageTickets are both the member triageTickets of the API's Derivers; give one of them another name",
	}
	if !slices.Equal(got, want) {
		t.Errorf("errors =\n%q\nwant\n%q", got, want)
	}

	db := ir.NewSchema("tickets-db", ir.SchemaKindDB)
	db.Derivers = []*ir.Deriver{{Name: "TriageTickets"}}
	r = &Result{}
	checkDerivers(db, Input{}, r)
	if len(r.Errors) != 1 || r.Errors[0].Msg != "schema tickets-db is a DB service and declares derivers; only an API service declares one" {
		t.Errorf("errors = %v, want the DB schema's deriver refused", r.Errors)
	}
}

// TestDeriversDatabaseChecks: an API with derivers must connect to one
// database, and when in.Database is supplied, every deriver must reference
// tables implementing Derived (or, with no schemas list, the DB must have at
// least one Derived table).
func TestDeriversDatabaseChecks(t *testing.T) {
	dbWithDerived := ir.NewSchema("tickets-db", ir.SchemaKindDB)
	dbWithDerived.Types["Ticket"] = &ir.TypeDef{
		Name:      "Ticket",
		Role:      ir.RoleDBTable,
		Behaviors: []ir.BehaviorRef{{Name: ir.DerivedBehavior}},
		Fields:    []*ir.FieldDef{{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Key: true}},
	}
	dbWithDerived.Types["Note"] = &ir.TypeDef{
		Name:   "Note",
		Role:   ir.RoleDBTable,
		Fields: []*ir.FieldDef{{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Key: true}},
	}
	dbWithoutDerived := ir.NewSchema("plain-db", ir.SchemaKindDB)
	dbWithoutDerived.Types["Note"] = dbWithDerived.Types["Note"]

	// No database configured.
	noDB := ir.NewSchema("tickets-api", ir.SchemaKindAPI)
	noDB.Derivers = []*ir.Deriver{{Name: "TriageTickets", Schemas: []string{"Ticket"}}}
	r := &Result{}
	checkDerivers(noDB, Input{}, r)
	wantNoDB := []string{"deriver TriageTickets of tickets-api fills the Derived fields of tables of its database, and tickets-api connects to no database: set its authDb, or give it one DB dependency, the DB service whose tables implement Derived (D146)"}
	var got []string
	for _, d := range r.Errors {
		got = append(got, d.Msg)
	}
	if !slices.Equal(got, wantNoDB) {
		t.Errorf("no-db errors = %q, want %q", got, wantNoDB)
	}

	// Multiple DB dependencies without authDb.
	twoDBs := ir.NewSchema("tickets-api", ir.SchemaKindAPI)
	twoDBs.Dependencies = []ir.ServiceRef{{Name: "tickets-db", Kind: ir.SchemaKindDB}, {Name: "other-db", Kind: ir.SchemaKindDB}}
	twoDBs.Derivers = []*ir.Deriver{{Name: "TriageTickets", Schemas: []string{"Ticket"}}}
	r = &Result{}
	checkDerivers(twoDBs, Input{}, r)
	wantTwoDBs := []string{"deriver TriageTickets of tickets-api fills the Derived fields of tables of its database, and tickets-api names 2 DB dependencies and no authDb: set its authDb to the DB service whose tables implement Derived (D146)"}
	got = nil
	for _, d := range r.Errors {
		got = append(got, d.Msg)
	}
	if !slices.Equal(got, wantTwoDBs) {
		t.Errorf("two-db errors = %q, want %q", got, wantTwoDBs)
	}

	// Deriver naming a non-Derived table.
	nonDerived := ir.NewSchema("tickets-api", ir.SchemaKindAPI)
	nonDerived.Dependencies = []ir.ServiceRef{{Name: "tickets-db", Kind: ir.SchemaKindDB}}
	nonDerived.Derivers = []*ir.Deriver{{Name: "TriageTickets", Schemas: []string{"Note"}}}
	r = &Result{}
	checkDerivers(nonDerived, Input{Database: dbWithDerived}, r)
	wantNonDerived := []string{"deriver TriageTickets of tickets-api fills the derived fields of Note, which is no table of tickets-db that implements Derived (its tables that do: Ticket) (D146)"}
	got = nil
	for _, d := range r.Errors {
		got = append(got, d.Msg)
	}
	if !slices.Equal(got, wantNonDerived) {
		t.Errorf("non-derived errors = %q, want %q", got, wantNonDerived)
	}

	// Wildcard deriver on a DB with no Derived tables.
	wildcard := ir.NewSchema("tickets-api", ir.SchemaKindAPI)
	wildcard.Dependencies = []ir.ServiceRef{{Name: "plain-db", Kind: ir.SchemaKindDB}}
	wildcard.Derivers = []*ir.Deriver{{Name: "FillAll"}}
	r = &Result{}
	checkDerivers(wildcard, Input{Database: dbWithoutDerived}, r)
	wantWildcard := []string{"deriver FillAll of tickets-api fills the derived fields of plain-db, and no table of plain-db implements Derived; implement Derived on a table, or remove the deriver (D146)"}
	got = nil
	for _, d := range r.Errors {
		got = append(got, d.Msg)
	}
	if !slices.Equal(got, wantWildcard) {
		t.Errorf("wildcard errors = %q, want %q", got, wantWildcard)
	}

	// Valid explicit and wildcard derivers pass cleanly through Run.
	valid := ir.NewSchema("tickets-api", ir.SchemaKindAPI)
	valid.Dependencies = []ir.ServiceRef{{Name: "tickets-db", Kind: ir.SchemaKindDB}}
	valid.Derivers = []*ir.Deriver{
		{Name: "TriageTickets", Schemas: []string{"Ticket"}},
		{Name: "FillAll"},
	}
	res := Run(valid, Input{
		Dependencies: map[string]ir.SchemaKind{"tickets-db": ir.SchemaKindDB},
		Database:     dbWithDerived,
	})
	if len(res.Errors) != 0 {
		t.Errorf("valid derivers Run errors = %+v, want none", res.Errors)
	}
}
