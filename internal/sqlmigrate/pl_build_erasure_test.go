package sqlmigrate

import (
	"fmt"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/erasure"
	ir "github.com/parable-work/superschematic/ir"
)

// plBuildErasable marks Person an @erasureRoot, with exempt kept, and gives
// the schema the pipeline's tables, as a project's own declarations would.
func plBuildErasable(t *testing.T, plan *sqlutil.ErasureRoot, exempt ...ir.ErasureRetention) func(*ir.Schema) {
	return func(schema *ir.Schema) {
		t.Helper()
		schema.Types["Person"].ErasureRoot = &ir.ErasureRootDef{RetentionExempt: exempt}
		for name, part := range map[string]string{"ErasureRequest": ir.ErasurePartRequests, "ErasureManifest": ir.ErasurePartManifests, "ErasureLease": ir.ErasurePartServingLeases} {
			schema.Types[name] = &ir.TypeDef{Name: name, Role: ir.RoleDBTable, Erasure: &ir.ErasureDef{Part: part}}
		}
		schema.Types["ErasureWork"] = &ir.TypeDef{Name: "ErasureWork", Role: ir.RoleEmbeddedStruct, Queue: &ir.QueueDef{}, Erasure: &ir.ErasureDef{Part: ir.ErasurePartWork}}
		for _, scalar := range erasure.Expand(schema) {
			if schema.Scalars[scalar] == nil {
				t.Fatalf("the schema has no scalar %s", scalar)
			}
		}
		if err := erasure.BuildGraphs(schema); err != nil {
			t.Fatal(err)
		}
		erased, err := sqlutil.ErasureOf(schema, []*ir.ErasureOperation{{Op: ir.ErasureOpSubmit, Database: schema.Name, Root: "Person"}})
		if err != nil {
			t.Fatal(err)
		}
		*plan = erased.Roots[0]
	}
}

// plBuildErased is the condition that finds the rows of table that belong to
// the root row id, joined as each of the three runtimes' stores joins a
// path: each hop's column with the next table's, and the last with the key.
func plBuildErased(table sqlutil.ErasureTable, id string) string {
	q := sqlutil.QuoteIdentifier
	if len(table.Path) == 0 {
		return fmt.Sprintf("%s = '%s'", q(table.KeyColumn), id)
	}
	joins, last := "", len(table.Path)-1
	for i, hop := range table.Path[:last] {
		joins += fmt.Sprintf(" JOIN %s t%d ON t%d.%s = t%d.%s", q(hop.ParentTable), i+1, i, q(hop.Column), i+1, q(hop.ParentKeyColumn))
	}
	return fmt.Sprintf("%s IN (SELECT t0.%s FROM %s t0%s WHERE t%d.%s = '%s')", q(table.KeyColumn), q(table.KeyColumn), q(table.SQLTable), joins, last, q(table.Path[last].Column), id)
}

// TestPlBuildErasure: erasing a person deletes the invitations they accepted
// and those addressed to the address they sign in with, and the mentions of
// them, and leaves everybody else's, the ones they sent among them (#1360,
// #1348). It takes no more of the three runtimes than the plan they read.
func TestPlBuildErasure(t *testing.T) {
	for _, dialect := range []Dialect{SQLite, Postgres} {
		t.Run(string(dialect), func(t *testing.T) {
			var plan sqlutil.ErasureRoot
			create, err := CreateSQL(plBuildShareModel(t, "fixture-share-db", dialect, plBuildErasable(t, &plan)))
			if err != nil {
				t.Fatal(err)
			}
			invitation := func(n int, email, by, accepted string) string {
				return fmt.Sprintf("INSERT INTO invitation (tenant_id, id, email, target_type, target_id, level, invited_by, accepted_by) VALUES ('%s', '%s', '%s', 'Page', '%s', 'read', '%s', %s);\n",
					plBuildSpace, plBuildID("7", n), email, plBuildID("6", n), by, plBuildText(accepted))
			}
			seed := plBuildPeople() + plBuildPageInsert(plBuildDoc(plBuildBob, plBuildCyd), plBuildDoc()) +
				invitation(1, "p1@example.com", plBuildAda, "") + // Bob's address
				invitation(2, "P1@Example.com", plBuildAda, "") + // the same, in capitals
				invitation(3, "old@example.com", plBuildAda, plBuildBob) + // the address it was when Bob accepted
				invitation(4, "p2@example.com", plBuildAda, plBuildCyd) +
				invitation(5, "p9@example.com", plBuildBob, "") // one Bob sent
			fence := func(stage string) string {
				return fmt.Sprintf("INSERT INTO erasure_request (id, root_type, root_id, stage) VALUES ('%s', 'Person', '%s', '%s');\n", plBuildID("8", 1), plBuildBob, stage)
			}
			left := "SELECT 'i' || substr(CAST(id AS TEXT), 36) FROM invitation UNION ALL SELECT 'm' || substr(CAST(person AS TEXT), 36) FROM page_mentioned_people UNION ALL SELECT 'p' || substr(CAST(id AS TEXT), 36) FROM person ORDER BY 1;"
			var purge strings.Builder
			fmt.Fprintf(&purge, "UPDATE erasure_request SET stage = 'aborted';\n") // the purge itself passes the fence
			reached := map[string]int{}
			for _, table := range plan.Tables {
				reached[table.Type]++
				if table.Retain {
					t.Errorf("%s is retained", table.Type)
				}
				fmt.Fprintf(&purge, "DELETE FROM %s WHERE %s;\n", sqlutil.QuoteIdentifier(table.SQLTable), plBuildErased(table, plBuildBob))
			}
			if reached["Invitation"] != 2 || reached[ir.MentionsTypeName("Page")] != 1 {
				t.Errorf("the plan reaches %v", reached)
			}
			answers := plBuildScripts(t, dialect, create, []string{
				seed + left,
				fence("fenced") + "SELECT 1;",
				// A page of another's that mentions the person is still written.
				fmt.Sprintf("UPDATE page SET updated_by = '%s', body = '%s' WHERE id = '%s';\nSELECT count(*) FROM page_mentioned_people WHERE removed_at IS NULL;", plBuildAda, plBuildDoc(plBuildBob), plBuildPage),
				// An invitation the person would claim now is not.
				fmt.Sprintf("UPDATE invitation SET accepted_by = '%s' WHERE id = '%s';", plBuildBob, plBuildID("7", 1)),
				purge.String() + left,
			})
			for i, want := range []string{"i1\ni2\ni3\ni4\ni5\nm2\nm3\np1\np2\np3", "1", "1", "ERROR", "i4\ni5\nm3\np1\np3"} {
				if want == "ERROR" && strings.HasPrefix(answers[i], want) && strings.Contains(answers[i], "root_fenced") {
					continue
				}
				if answers[i] != want {
					t.Errorf("script %d answered\n%s\nwant\n%s", i+1, answers[i], want)
				}
			}
		})
	}
}

// TestPlBuildErasureExempt: a schema that keeps its invitations keeps them
// all, by either way the person is named.
func TestPlBuildErasureExempt(t *testing.T) {
	var plan sqlutil.ErasureRoot
	plBuildShareModel(t, "fixture-share-plain-db", SQLite, plBuildErasable(t, &plan, ir.ErasureRetention{Table: "Invitation"}))
	reached := 0
	for _, table := range plan.Tables {
		if table.Type == "Invitation" {
			reached++
			if !table.Retain || table.Path[0].Column != "accepted_by" {
				t.Errorf("the invitations are %+v", table)
			}
		}
	}
	if reached != 1 {
		t.Errorf("the plan reaches the invitations %d times", reached)
	}
}
