package sqlutil_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	. "github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// mergePlan loads fixture and writes the merge of its table of type name,
// which mark first marks Mergeable when the fixture does not.
func mergePlan(t *testing.T, fixture, name string, mark bool) *MergePlan {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture), loader.WithRegistry(registry.New(naming.Default())))
	if err != nil {
		t.Fatal(err)
	}
	if mark {
		schema.Types[name].Mergeable = true
	}
	tables, err := TablesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := MergePlanOf(schema, tables, name)
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

// TestMergePlanOfEnumeratesRelationsAndKeys holds what a merge is written
// from (D147): every to-one relation of the schema that references the
// table, by source and field, the table's own to itself with the read
// that refuses a row turned on itself; one collision per unique key that
// holds the relation's column, a key over columns matching its other
// columns, a @unique relation every row, and an index over an expression
// the expression with the relation's column as the row that stays; a
// stamp where the source deletes softly and the index holds live rows
// alone, and a delete anywhere else; a repoint of every row, deleted ones
// among them, with the source's updatedAt and updatedBy; and a lock of
// the two rows, live ones on a soft-deletable table, in key order.
func TestMergePlanOfEnumeratesRelationsAndKeys(t *testing.T) {
	plan := mergePlan(t, "fixture-merge-db", "Label", false)
	if want := "SELECT (id = $1) FROM label WHERE id IN ($1, $2) AND deleted_at IS NULL ORDER BY id FOR UPDATE"; plan.Lock != want {
		t.Errorf("lock = %s\nwant   %s", plan.Lock, want)
	}
	if plan.HistoryActor {
		t.Error("the plan sets a history actor, and no table of the fixture is versioned")
	}
	var steps []string
	byStep := map[string]MergeStep{}
	for _, step := range plan.Steps {
		steps = append(steps, step.Source+"."+step.Field)
		byStep[step.Source+"."+step.Field] = step
	}
	if want := []string{"Board.labels.label_id", "DocumentLabel.label", "Label.parent", "LabelCode.label", "LabelNote.label", "LabelPair.first", "LabelPair.second", "LabelSlot.label", "Subscription.label"}; !slices.Equal(steps, want) {
		t.Fatalf("steps = %v, want %v", steps, want)
	}

	tagged := byStep["DocumentLabel.label"]
	if len(tagged.Collisions) != 1 || tagged.Collisions[0].Actor != "" || tagged.SelfReference != "" {
		t.Fatalf("DocumentLabel.label = %+v, want one collision, of its unique index", tagged)
	}
	if want := "WITH moved AS (SELECT document_label.id AS merge_key, document_label.document_id AS k1 FROM document_label WHERE document_label.label_id = $1), " +
		"held AS (SELECT document_label.document_id AS k1 FROM document_label WHERE document_label.label_id = $2) " +
		"DELETE FROM document_label WHERE document_label.id IN (SELECT moved.merge_key FROM moved WHERE EXISTS (SELECT 1 FROM held WHERE moved.k1 = held.k1))"; tagged.Collisions[0].SQL != want {
		t.Errorf("DocumentLabel's collision =\n%s\nwant\n%s", tagged.Collisions[0].SQL, want)
	}
	if want := "UPDATE document_label SET label_id = $2 WHERE document_label.label_id = $1"; tagged.Repoint.SQL != want || tagged.Repoint.Actor != "" {
		t.Errorf("DocumentLabel's repoint = %+v, want %s", tagged.Repoint, want)
	}

	// A relation of the table to itself: no key holds it, and the row that
	// stays must not sit under the row merged away, at any depth.
	parent := byStep["Label.parent"]
	if want := "WITH RECURSIVE merge_above(id) AS (SELECT label.parent_id FROM label WHERE label.id = $2 UNION SELECT label.parent_id FROM label JOIN merge_above ON label.id = merge_above.id) SELECT 1 FROM merge_above WHERE merge_above.id = $1 LIMIT 1"; parent.SelfReference != want || len(parent.Collisions) != 0 {
		t.Errorf("Label.parent = %+v, want the read %s and no collision", parent, want)
	}

	// A soft-deletable source whose index holds live rows alone: the row
	// is stamped, by the acting user, and both sides are live rows.
	followed := byStep["Subscription.label"]
	if len(followed.Collisions) != 1 || followed.Collisions[0].Actor != AuditDeletedBy {
		t.Fatalf("Subscription.label = %+v, want one collision that stamps deletedBy", followed)
	}
	for _, want := range []string{
		"WHERE subscription.label_id = $1 AND (deleted_at IS NULL)",
		"WHERE subscription.label_id = $2 AND (deleted_at IS NULL)",
		" UPDATE subscription SET deleted_at = now(), deleted_by = $3, label_id = $2 WHERE subscription.id IN (",
		"WHERE moved.k1 = held.k1",
	} {
		if !strings.Contains(followed.Collisions[0].SQL, want) {
			t.Errorf("Subscription's collision has no %q:\n%s", want, followed.Collisions[0].SQL)
		}
	}
	if strings.Contains(followed.Repoint.SQL, "deleted_at") {
		t.Errorf("Subscription's repoint leaves deleted rows out, which still reference the row: %s", followed.Repoint.SQL)
	}

	// An index over an expression that reads the relation's column: the
	// moved row's key is the expression over its values with the column
	// as the row that stays.
	coded := byStep["LabelCode.label"]
	if len(coded.Collisions) != 1 {
		t.Fatalf("LabelCode.label = %+v, want one collision", coded)
	}
	for _, want := range []string{
		"(SELECT ((CAST(label_id AS text) || ':' || lower(code))) FROM (VALUES (CAST($2 AS UUID), label_code.code)) AS label_code (label_id, code)) AS k1",
		"held AS (SELECT ((CAST(label_id AS text) || ':' || lower(code))) AS k1 FROM label_code WHERE label_code.label_id = $2)",
		" DELETE FROM label_code WHERE label_code.id IN (",
	} {
		if !strings.Contains(coded.Collisions[0].SQL, want) {
			t.Errorf("LabelCode's collision has no %q:\n%s", want, coded.Collisions[0].SQL)
		}
	}

	// The audit fields a source keeps are stamped: updatedBy only when a
	// user acts.
	noted := byStep["LabelNote.label"]
	if want := "UPDATE label_note SET label_id = $2, updated_at = now(), updated_by = COALESCE($3, updated_by), revision = label_note.revision + 1 WHERE label_note.label_id = $1"; noted.Repoint.SQL != want || noted.Repoint.Actor != AuditUpdatedBy {
		t.Errorf("LabelNote's repoint = %+v, want %s", noted.Repoint, want)
	}

	// A @manyToMany's join table: a pair that would repeat is deleted,
	// and the rest repointed, under the declaring type and its field.
	boards := byStep["Board.labels.label_id"]
	if boards.Source != "Board.labels" || len(boards.Collisions) != 1 ||
		boards.Collisions[0].SQL != "DELETE FROM board_label AS moved WHERE moved.label_id = $1 AND EXISTS (SELECT 1 FROM board_label AS held WHERE held.label_id = $2 AND held.board_id = moved.board_id)" ||
		boards.Repoint.SQL != "UPDATE board_label SET label_id = $2 WHERE label_id = $1" {
		t.Errorf("Board.labels' step = %+v", boards)
	}
	// A partial index that holds nulls alike: both sides meet its where,
	// and a null matches a null.
	slotted := byStep["LabelSlot.label"]
	if len(slotted.Collisions) != 1 || !strings.Contains(slotted.Collisions[0].SQL, "WHERE label_slot.label_id = $1 AND (open)") || !strings.Contains(slotted.Collisions[0].SQL, "moved.k1 IS NOT DISTINCT FROM held.k1") {
		t.Errorf("LabelSlot.label = %+v, want its where on both sides and nulls held alike", slotted)
	}
	// Two relations of one table: a step each, and the key that holds
	// both is a collision of each.
	if first, second := byStep["LabelPair.first"], byStep["LabelPair.second"]; len(first.Collisions) != 1 || len(second.Collisions) != 1 {
		t.Errorf("LabelPair's steps = %+v and %+v, want one collision each", first, second)
	}

	// A @unique relation: every row that references the row merged away
	// collides when one references the row that stays.
	customers := mergePlan(t, "fixture-merge-db", "Customer", false)
	if want := "SELECT (id = $1) FROM customer WHERE id IN ($1, $2) ORDER BY id FOR UPDATE"; customers.Lock != want {
		t.Errorf("Customer's lock = %s, want %s", customers.Lock, want)
	}
	if customers.RequiresUser || !plan.RequiresUser {
		t.Errorf("RequiresUser = %t for Customer and %t for Label; a merge needs a user when it stamps a row deleted, which only Label's does", customers.RequiresUser, plan.RequiresUser)
	}
	// A @hasMany whose target declares no relation back: the column the
	// build adds to the target is repointed, and no key holds it.
	if address := customers.Steps[0]; address.Source != "Address" || address.Field != "customer_id" || len(address.Collisions) != 0 || address.Repoint.SQL != "UPDATE address SET customer_id = $2 WHERE address.customer_id = $1" {
		t.Errorf("Customer.addresses' step = %+v, want the repoint of address.customer_id", address)
	}
	profile := customers.Steps[1]
	if profile.Source != "CustomerProfile" || len(profile.Collisions) != 1 || !strings.Contains(profile.Collisions[0].SQL, "WHERE EXISTS (SELECT 1 FROM held))") {
		t.Errorf("CustomerProfile.customer = %+v, want one collision of every row", profile)
	}
}

// TestMergePlanOfReach holds the rows each step of a merge writes as
// per-record access holds them (D156), which an ORM reads with the
// conditions of its caller's write added before a statement writes: the
// referencing rows of a relation's table, of a relation of the table to
// itself, and of the table a @hasMany adds its column to, by the column
// that references `from`; for a @manyToMany's join table, the rows of the
// declaring type whose pairs name `from`, since a pair is its declaring
// row's; and none for the pairs the merged table declares, which are
// `from`'s own, nor for an Aliased use's aliases and names. On SQLite the
// read takes ?1.
func TestMergePlanOfReach(t *testing.T) {
	reach := func(plan *MergePlan) map[string]*MergeReach {
		out := map[string]*MergeReach{}
		for _, step := range plan.Steps {
			out[step.Source+"."+step.Field] = step.Reach
		}
		return out
	}
	labels := reach(mergePlan(t, "fixture-merge-db", "Label", false))
	for step, want := range map[string]MergeReach{
		"DocumentLabel.label":   {Type: "DocumentLabel", Rows: "SELECT 1 FROM document_label WHERE document_label.label_id = $1"},
		"Label.parent":          {Type: "Label", Rows: "SELECT 1 FROM label WHERE label.parent_id = $1"},
		"LabelPair.second":      {Type: "LabelPair", Rows: "SELECT 1 FROM label_pair WHERE label_pair.second_id = $1"},
		"Board.labels.label_id": {Type: "Board", Rows: "SELECT 1 FROM board WHERE board.id IN (SELECT board_id FROM board_label WHERE label_id = $1)"},
	} {
		if got := labels[step]; got == nil || *got != want {
			t.Errorf("%s's reach = %+v, want %+v", step, got, want)
		}
	}
	customers := reach(mergePlan(t, "fixture-merge-db", "Customer", false))
	if got, want := customers["Address.customer_id"], (MergeReach{Type: "Address", Rows: "SELECT 1 FROM address WHERE address.customer_id = $1"}); got == nil || *got != want {
		t.Errorf("Customer.addresses' reach = %+v, want %+v", got, want)
	}
	boards := reach(mergePlan(t, "fixture-merge-db", "Board", true))
	if got, ok := boards["Board.labels.board_id"]; !ok || got != nil {
		t.Errorf("Board.labels' reach from the board merged away = %+v (%t), want none: the pairs are its own", got, ok)
	}
	companies := mergePlan(t, "fixture-aliased-db", "Company", false)
	for _, step := range companies.Steps {
		if step.Source == "CompanyNameAliases" || step.Source == "CompanyNameNames" {
			if step.Reach != nil {
				t.Errorf("%s.%s's reach = %+v, want none: an Aliased use's rows are the merged rows' own", step.Source, step.Field, step.Reach)
			}
		} else if step.Reach == nil {
			t.Errorf("%s.%s has no reach", step.Source, step.Field)
		}
	}

	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-merge-sqlite-db"), loader.WithRegistry(registry.New(naming.Default())))
	if err != nil {
		t.Fatal(err)
	}
	tables, err := TablesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	sqlite, err := SQLiteMergePlanOf(schema, tables, "Label")
	if err != nil {
		t.Fatal(err)
	}
	if got := reach(sqlite)["DocumentLabel.label"]; got == nil || got.Rows != "SELECT 1 FROM document_label WHERE document_label.label_id = ?1" {
		t.Errorf("DocumentLabel.label's reach on SQLite = %+v, want its read taking ?1", got)
	}
}

// TestMergePlanOfLeavesBehaviorSubTablesOut: a behavior's sub-table
// references its row, and a merge does not repoint it: its rows are the
// behavior's state of the row merged away (D147). fixture-comments-db's
// Ticket keeps Comments' sub-tables, and its merge names none of them.
func TestMergePlanOfLeavesBehaviorSubTablesOut(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-comments-db"), loader.WithRegistry(registry.New(naming.Default())))
	if err != nil {
		t.Fatal(err)
	}
	subTables := 0
	for _, td := range schema.Types {
		if td.BehaviorTable != nil && td.BehaviorTable.Row == "Ticket" {
			subTables++
		}
	}
	if subTables == 0 {
		t.Fatal("fixture-comments-db's Ticket keeps no sub-table, so the test holds nothing")
	}
	plan := mergePlan(t, "fixture-comments-db", "Ticket", true)
	for _, step := range plan.Steps {
		if td := schema.Types[step.Source]; td == nil || td.BehaviorTable != nil {
			t.Errorf("the merge repoints %s.%s, a behavior's sub-table", step.Source, step.Field)
		}
	}
	if _, err := MergePlanOf(schema, nil, "Ticket"); err == nil || !strings.Contains(err.Error(), "the Mergeable type Ticket is no table of") {
		t.Errorf("MergePlanOf without the table = %v, want it refused", err)
	}
}

// TestMergePlanOfUniqueIndexes: a version graph's table that references a
// Mergeable one is refused at the build; two unique indexes over the same fields,
// apart in their where, are a collision each, since each holds rows of its
// own; and a unique index that lists no keys on a table that references a
// Mergeable one is refused at the build, since a merge could not tell
// whether it holds the relation's column and would fail on the database's
// unique violation (D147).
func TestMergePlanOfUniqueIndexes(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-merge-db"), loader.WithRegistry(registry.New(naming.Default())))
	if err != nil {
		t.Fatal(err)
	}
	tagged := schema.Types["DocumentLabel"]
	tagged.Indexes = append(tagged.Indexes, ir.IndexDef{Keys: ir.IndexKeys("document", "label"), Unique: true, Name: "pinned", Where: "document_id IS NOT NULL"})
	tables, err := TablesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := MergePlanOf(schema, tables, "Label")
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range plan.Steps {
		if step.Source != "DocumentLabel" {
			continue
		}
		if len(step.Collisions) != 2 || !strings.Contains(step.Collisions[1].SQL, "AND (document_id IS NOT NULL)") {
			t.Errorf("DocumentLabel.label has the collisions %+v, want one per unique index over its fields", step.Collisions)
		}
	}

	// A version graph's table that references the merged table is refused:
	// a commit made before a merge would still reference the row merged
	// away.
	tagged.GraphMember = &ir.GraphMemberConfig{}
	if _, err := MergePlanOf(schema, tables, "Label"); err == nil || !strings.Contains(err.Error(), "DocumentLabel.label references Label, which implements Mergeable, and DocumentLabel is a version graph's table") {
		t.Errorf("MergePlanOf with a graph member that references the table = %v, want it refused", err)
	}
	tagged.GraphMember = nil

	coded := schema.Types["LabelCode"]
	coded.Indexes = append(coded.Indexes, ir.IndexDef{Unique: true, Name: "code_only"})
	if _, err := MergePlanOf(schema, tables, "Label"); err == nil || !strings.Contains(err.Error(), "LabelCode has a unique @index with no keys, and LabelCode.label references Label, which implements Mergeable") {
		t.Errorf("MergePlanOf with a unique index with no keys = %v, want it refused", err)
	}
}

// TestMergePlanOfStampsLast: a collision that stamps a row deleted moves the row
// as well. A unique index that holds deleted rows too would refuse that, so the
// collisions that remove a row come first, whatever the order of the indexes.
func TestMergePlanOfStampsLast(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-merge-db"), loader.WithRegistry(registry.New(naming.Default())))
	if err != nil {
		t.Fatal(err)
	}
	followed := schema.Types["Subscription"]
	followed.Fields = append(followed.Fields, &ir.FieldDef{Name: "token", TypeRef: ir.TypeRef{Name: "string"}, Required: true})
	followed.Indexes = append(followed.Indexes, ir.IndexDef{Keys: ir.IndexKeys("label", "token"), Unique: true, IncludeDeleted: true})
	tables, err := TablesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := MergePlanOf(schema, tables, "Label")
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range plan.Steps {
		if step.Source != "Subscription" {
			continue
		}
		var ways []string
		for _, collision := range step.Collisions {
			if strings.Contains(collision.SQL, " UPDATE subscription SET deleted_at = now()") {
				ways = append(ways, "stamps")
			} else if strings.Contains(collision.SQL, " DELETE FROM subscription ") {
				ways = append(ways, "deletes")
			}
		}
		// The rows of a token that a live row has, the deleted rows of the one
		// that stays, the rows that one of those still has, and the live rows of
		// the subscriber.
		if want := []string{"deletes", "deletes", "deletes", "stamps"}; !slices.Equal(ways, want) {
			t.Errorf("the collisions of Subscription.label go %v, want %v", ways, want)
		}
		return
	}
	t.Error("the merge has no step for Subscription")
}

// TestMergePlanOfRowReferences verifies that merging a Mergeable table repoints
// incoming @references from allowed holder tables (removing unique collisions
// and self-references), clears outgoing @references held by `from` when the
// merged table itself declares @references, populates MergeReach on incoming
// holders, respects RowReferences.Tables filtering, and lowers cleanly to SQLite.
func TestMergePlanOfRowReferences(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-references-db"), loader.WithRegistry(registry.New(naming.Default())))
	if err != nil {
		t.Fatal(err)
	}
	schema.Types["Ticket"].Mergeable = true
	schema.Types["Note"].Mergeable = true
	// Restrict Note's @references to Note only so we also verify Tables filtering
	// when merging Ticket (Ticket must include TicketReferences, NOT NoteReferences).
	schema.Types["Note"].RowReferences.Tables = []string{"Note"}

	tables, err := TablesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Merging Ticket: Ticket has unrestricted @references (self-referencing + outgoing),
	// Note restricts @references to Note (so NoteReferences is excluded).
	ticketPlan, err := MergePlanOf(schema, tables, "Ticket")
	if err != nil {
		t.Fatalf("MergePlanOf(Ticket): %v", err)
	}
	byStep := map[string]MergeStep{}
	for _, s := range ticketPlan.Steps {
		byStep[s.Source+"."+s.Field] = s
	}
	if _, ok := byStep["NoteReferences.targetKey"]; ok {
		t.Fatalf("NoteReferences should be excluded when Note.RowReferences.Tables = [Note], got steps %+v", ticketPlan.Steps)
	}

	incoming, ok := byStep["TicketReferences.targetKey"]
	if !ok {
		t.Fatalf("missing incoming TicketReferences.targetKey step; steps = %+v", ticketPlan.Steps)
	}
	if len(incoming.Collisions) != 1 {
		t.Fatalf("TicketReferences.targetKey collisions = %+v, want 1", incoming.Collisions)
	}
	wantSelfCollision := "DELETE FROM ticket_references AS moved WHERE moved.target_table = 'Ticket' AND moved.target_key = CAST(CAST($1 AS UUID) AS TEXT) AND moved.ticket_id <> $1 AND (moved.ticket_id = $2 OR EXISTS (SELECT 1 FROM ticket_references AS held WHERE held.ticket_id = moved.ticket_id AND held.target_table = 'Ticket' AND held.target_key = CAST(CAST($2 AS UUID) AS TEXT) AND held.role = moved.role))"
	if incoming.Collisions[0].SQL != wantSelfCollision {
		t.Errorf("self-holder incoming collision =\n%s\nwant\n%s", incoming.Collisions[0].SQL, wantSelfCollision)
	}
	wantSelfRepoint := "UPDATE ticket_references SET target_key = CAST(CAST($2 AS UUID) AS TEXT) WHERE target_table = 'Ticket' AND target_key = CAST(CAST($1 AS UUID) AS TEXT) AND ticket_id <> $1"
	if incoming.Repoint.SQL != wantSelfRepoint {
		t.Errorf("self-holder incoming repoint =\n%s\nwant\n%s", incoming.Repoint.SQL, wantSelfRepoint)
	}
	wantTicketReach := MergeReach{
		Type: "Ticket",
		Rows: "SELECT 1 FROM ticket WHERE ticket.id IN (SELECT ticket_id FROM ticket_references WHERE target_table = 'Ticket' AND target_key = CAST(CAST($1 AS UUID) AS TEXT))",
	}
	if incoming.Reach == nil || *incoming.Reach != wantTicketReach {
		t.Errorf("TicketReferences.targetKey reach = %+v, want %+v", incoming.Reach, wantTicketReach)
	}

	outgoing, ok := byStep["TicketReferences.ticket"]
	if !ok {
		t.Fatalf("missing outgoing TicketReferences.ticket step; steps = %+v", ticketPlan.Steps)
	}
	wantOutgoing := "DELETE FROM ticket_references WHERE ticket_id = $1 AND ticket_id <> $2"
	if len(outgoing.Collisions) != 1 || outgoing.Collisions[0].SQL != wantOutgoing {
		t.Errorf("outgoing collisions = %+v, want [%s]", outgoing.Collisions, wantOutgoing)
	}
	if outgoing.Repoint.SQL != "" {
		t.Errorf("outgoing repoint = %q, want empty", outgoing.Repoint.SQL)
	}
	if outgoing.Reach != nil {
		t.Errorf("outgoing reach = %+v, want nil", outgoing.Reach)
	}

	// 2. Merging Note: both TicketReferences (different holder, unrestricted) and
	// NoteReferences (same holder, Tables=[Note]) point at Note.
	notePlan, err := MergePlanOf(schema, tables, "Note")
	if err != nil {
		t.Fatalf("MergePlanOf(Note): %v", err)
	}
	noteSteps := map[string]MergeStep{}
	for _, s := range notePlan.Steps {
		noteSteps[s.Source+"."+s.Field] = s
	}
	fromTicket, ok := noteSteps["TicketReferences.targetKey"]
	if !ok {
		t.Fatalf("missing TicketReferences.targetKey on Note merge; steps = %+v", notePlan.Steps)
	}
	wantOtherCollision := "DELETE FROM ticket_references AS moved WHERE moved.target_table = 'Note' AND moved.target_key = CAST(CAST($1 AS UUID) AS TEXT) AND EXISTS (SELECT 1 FROM ticket_references AS held WHERE held.ticket_id = moved.ticket_id AND held.target_table = 'Note' AND held.target_key = CAST(CAST($2 AS UUID) AS TEXT) AND held.role = moved.role)"
	if len(fromTicket.Collisions) != 1 || fromTicket.Collisions[0].SQL != wantOtherCollision {
		t.Errorf("other-holder incoming collision =\n%s\nwant\n%s", fromTicket.Collisions[0].SQL, wantOtherCollision)
	}
	wantOtherRepoint := "UPDATE ticket_references SET target_key = CAST(CAST($2 AS UUID) AS TEXT) WHERE target_table = 'Note' AND target_key = CAST(CAST($1 AS UUID) AS TEXT)"
	if fromTicket.Repoint.SQL != wantOtherRepoint {
		t.Errorf("other-holder incoming repoint =\n%s\nwant\n%s", fromTicket.Repoint.SQL, wantOtherRepoint)
	}
	wantFromTicketReach := MergeReach{
		Type: "Ticket",
		Rows: "SELECT 1 FROM ticket WHERE ticket.id IN (SELECT ticket_id FROM ticket_references WHERE target_table = 'Note' AND target_key = CAST(CAST($1 AS UUID) AS TEXT))",
	}
	if fromTicket.Reach == nil || *fromTicket.Reach != wantFromTicketReach {
		t.Errorf("TicketReferences.targetKey reach on Note = %+v, want %+v", fromTicket.Reach, wantFromTicketReach)
	}
	if _, ok := noteSteps["NoteReferences.targetKey"]; !ok {
		t.Errorf("missing NoteReferences.targetKey on Note merge")
	}
	if _, ok := noteSteps["NoteReferences.note"]; !ok {
		t.Errorf("missing outgoing NoteReferences.note on Note merge")
	}

	// 3. SQLite lowering replaces $1/$2 and CAST($n AS TEXT) cleanly with ?1/?2.
	sqlitePlan, err := SQLiteMergePlanOf(schema, tables, "Note")
	if err != nil {
		t.Fatalf("SQLiteMergePlanOf(Note): %v", err)
	}
	sqliteSteps := map[string]MergeStep{}
	for _, s := range sqlitePlan.Steps {
		sqliteSteps[s.Source+"."+s.Field] = s
	}
	sTicket := sqliteSteps["TicketReferences.targetKey"]
	if want := "UPDATE ticket_references SET target_key = ?2 WHERE target_table = 'Note' AND target_key = ?1"; sTicket.Repoint.SQL != want {
		t.Errorf("SQLite incoming repoint =\n%s\nwant\n%s", sTicket.Repoint.SQL, want)
	}
	if strings.Contains(sTicket.Collisions[0].SQL, "$") || strings.Contains(sTicket.Collisions[0].SQL, "CAST(") {
		t.Errorf("SQLite incoming collision still contains Postgres syntax: %s", sTicket.Collisions[0].SQL)
	}
	if sTicket.Reach == nil || !strings.Contains(sTicket.Reach.Rows, "target_key = ?1") || strings.Contains(sTicket.Reach.Rows, "$") {
		t.Errorf("SQLite incoming reach = %+v, want ?1", sTicket.Reach)
	}
	sOutgoing := sqliteSteps["NoteReferences.note"]
	if want := "DELETE FROM note_references WHERE note_id = ?1 AND note_id <> ?2"; len(sOutgoing.Collisions) != 1 || sOutgoing.Collisions[0].SQL != want {
		t.Errorf("SQLite outgoing delete = %+v, want [%s]", sOutgoing.Collisions, want)
	}
	if sOutgoing.Repoint.SQL != "" {
		t.Errorf("SQLite outgoing repoint = %q, want empty", sOutgoing.Repoint.SQL)
	}
}

// TestMergePlanOfDocuments holds which documents a merge writes, and how
// (#1348): those of a table that keeps references to the merged one, in one
// statement for the columns a repository writes, and by the behavior's
// operation for those a Collaborative use drafts.
func TestMergePlanOfDocuments(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-rich-derive-db"), loader.WithRegistry(registry.New(naming.Default())))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Page", "Invoice", "Vault"} {
		schema.Types[name].Mergeable = true
	}
	tables, err := TablesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	stepsOf := func(name string, planOf func(*ir.Schema, []TableModel, string) (*MergePlan, error)) map[string]MergeStep {
		t.Helper()
		plan, err := planOf(schema, tables, name)
		if err != nil {
			t.Fatal(err)
		}
		out, last := map[string]MergeStep{}, ""
		for _, step := range plan.Steps {
			out[step.Source+"."+step.Field] = step
			if step.Field == ir.RefTargetKeyField {
				last = step.Source
			}
			if step.Field == ir.RefDocumentRole && last == ir.RowReferencesTypeName(step.Source) {
				t.Errorf("%s: the references of %s move before its documents", name, step.Source)
			}
		}
		return out
	}

	for dialect, planOf := range map[string]func(*ir.Schema, []TableModel, string) (*MergePlan, error){"postgres": MergePlanOf, "sqlite": SQLiteMergePlanOf} {
		// A table no declaration lists is named by no document that is kept.
		for name := range stepsOf("Vault", planOf) {
			if strings.HasSuffix(name, ir.RefDocumentRole) {
				t.Errorf("%s: a merge of Vault writes documents, %s", dialect, name)
			}
		}

		// Board's references are to Page alone.
		invoice := stepsOf("Invoice", planOf)
		if _, ok := invoice["Board.@document"]; ok {
			t.Errorf("%s: a merge of Invoice writes Board, which keeps no reference to one", dialect)
		}
		page := invoice["Page.@document"]
		if page.Documents != nil || page.Reach != nil || len(page.Before)+len(page.Collisions) > 0 || page.Repoint.Actor != "" {
			t.Errorf("%s: the step of Page's documents = %+v", dialect, page)
		}
		for _, part := range []string{"body = COALESCE(", "aside = COALESCE(", "page_references", "'@document'", "'InvoiceCard'"} {
			if !strings.Contains(page.Repoint.SQL, part) {
				t.Errorf("%s: the statement of Page's documents lacks %s:\n%s", dialect, part, page.Repoint.SQL)
			}
		}
		if strings.Contains(page.Repoint.SQL, "vault") {
			t.Errorf("%s: the statement of Page's documents reads the attribute of another table:\n%s", dialect, page.Repoint.SQL)
		}

		// The documents of the merged table itself, but the row merged away.
		from, text := "$1", "CAST(CAST($1 AS UUID) AS TEXT)"
		if dialect == "sqlite" {
			from, text = "?1", "?1"
		}
		pages := stepsOf("Page", planOf)
		if own := pages["Page.@document"].Repoint.SQL; !strings.Contains(own, "AND page.id <> "+from) || strings.Contains(own, "InvoiceCard") {
			t.Errorf("%s: the statement of Page's own documents:\n%s", dialect, own)
		}
		want := MergeDocuments{Type: "Board", Use: "Collaborative", Operation: "repointLinks", Table: "Page",
			Rows: "SELECT CAST(board.id AS TEXT) FROM board WHERE board.id IN (SELECT board_id FROM board_references WHERE target_table = 'Page' AND target_key = " + text + " AND role = '@document') ORDER BY board.id"}
		board := pages["Board.@document"]
		if board.Documents == nil || *board.Documents != want || board.Repoint.SQL != "" {
			t.Errorf("%s: the step of Board's documents = %+v, want %+v and no statement", dialect, board, want)
		}
	}
}

// TestMergePlanOfAppendOnlyDocuments holds that a merge writes no document
// of an append-only table (#1348), whose every update the database refuses,
// and moves its references as before.
func TestMergePlanOfAppendOnlyDocuments(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-rich-derive-db"), loader.WithRegistry(registry.New(naming.Default())))
	if err != nil {
		t.Fatal(err)
	}
	schema.Types["Invoice"].Mergeable = true
	schema.Types["Page"].AuditChain = &ir.AuditChainDef{}
	tables, err := TablesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	for dialect, planOf := range map[string]func(*ir.Schema, []TableModel, string) (*MergePlan, error){"postgres": MergePlanOf, "sqlite": SQLiteMergePlanOf} {
		plan, err := planOf(schema, tables, "Invoice")
		if err != nil {
			t.Fatal(err)
		}
		var sources []string
		for _, step := range plan.Steps {
			sources = append(sources, step.Source)
		}
		if slices.Contains(sources, "Page") || !slices.Contains(sources, "PageReferences") {
			t.Errorf("%s: the steps of a merge of Invoice write %v, want the references of Page and not Page", dialect, sources)
		}
	}
}

// TestMergePlanOfPairs: a merge refuses first where it would leave a row
// naming one with another value in a field that both hold equal (within), and
// where the row that stays has no value for a link by one. Where both sides of
// a pair move, the constraints wait for the last statement.
func TestMergePlanOfPairs(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-links-db"), loader.WithRegistry(registry.New(naming.Default())))
	if err != nil {
		t.Fatal(err)
	}
	why := func(plan *MergePlan) (out []string) {
		for _, part := range plan.Parts {
			out = append(out, part.Source+"."+part.Field+": "+part.Why)
		}
		return out
	}
	plans := func(name string) (postgres, sqlite *MergePlan) {
		t.Helper()
		tables, err := TablesOf(schema, nil)
		if err != nil {
			t.Fatal(err)
		}
		if postgres, err = MergePlanOf(schema, tables, name); err != nil {
			t.Fatal(err)
		}
		if sqlite, err = SQLiteMergePlanOf(schema, tables, name); err != nil {
			t.Fatal(err)
		}
		return postgres, sqlite
	}
	const constraints = "SET CONSTRAINTS fk_comment_photo_id, fk_comment_reply_to, fk_photo_original_id"
	for _, tc := range []struct {
		name          string
		parts         []string
		defer_, after string
	}{
		{name: "Member", parts: []string{"Comment.reviewer: Comment.reviewer names it by its email, and the row that stays has none"}},
		{name: "Photo", parts: []string{
			"Comment.photo: Comment.photo names it within album, where the row that stays holds another value",
			"Photo.original: Photo.original names it within album, where the row that stays holds another value",
		}},
		{name: "Album", defer_: constraints + " DEFERRED", after: constraints + " IMMEDIATE"},
	} {
		postgres, sqlite := plans(tc.name)
		if got := why(postgres); !slices.Equal(got, tc.parts) || !slices.Equal(got, why(sqlite)) {
			t.Errorf("a merge of %s parts\n%q\n%q on SQLite\nwant\n%q", tc.name, got, why(sqlite), tc.parts)
		}
		if postgres.Defer != tc.defer_ || postgres.Settle != tc.after {
			t.Errorf("a merge of %s has the constraints wait by %q and %q, want %q and %q", tc.name, postgres.Defer, postgres.Settle, tc.defer_, tc.after)
		}
		if waits := tc.defer_ != ""; (sqlite.Defer == "PRAGMA defer_foreign_keys = ON") != waits || sqlite.Settle != "" {
			t.Errorf("a merge of %s on SQLite has the constraints wait by %q and %q", tc.name, sqlite.Defer, sqlite.Settle)
		}
	}

	// A comment holds its album as a value that no foreign key names: a merge
	// moves the photo's side alone.
	album := FieldNamed(schema.Types["Comment"], "album")
	album.TypeRef.Name, album.Relation = "Identity.UUID", nil
	postgres, _ := plans("Album")
	want := []string{"Comment.photo: Comment.photo holds album and Photo.album to one value, and one of them alone names it by a foreign key"}
	if got := why(postgres); !slices.Equal(got, want) {
		t.Errorf("a merge of Album parts %q, want %q", got, want)
	}
}
