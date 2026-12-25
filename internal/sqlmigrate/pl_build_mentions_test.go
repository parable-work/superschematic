package sqlmigrate

import (
	"fmt"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

const (
	plBuildAda   = "20000000-0000-4000-8000-000000000001"
	plBuildBob   = "20000000-0000-4000-8000-000000000002"
	plBuildCyd   = "20000000-0000-4000-8000-000000000003"
	plBuildSpace = "30000000-0000-4000-8000-000000000001"
	plBuildPage  = "10000000-0000-4000-8000-000000000001"
)

func plBuildShareModel(t *testing.T, name string, dialect Dialect, change func(*ir.Schema)) *Model {
	t.Helper()
	schema, err := loader.LoadService("../loader/tsreader/testdata/services/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if change != nil {
		change(schema)
	}
	model, err := BuildModel(schema, sqlgen.Options{SchemaName: name}, dialect)
	if err != nil {
		t.Fatal(err)
	}
	return model
}

// plBuildDoc is a document that mentions each of people in a paragraph of
// its own, and links to a person beside, which mentions nobody.
func plBuildDoc(people ...string) string {
	var b strings.Builder
	b.WriteString(`{"type":"doc","content":[{"type":"paragraph","content":[{"type":"text","text":"a link","marks":[{"type":"rowLink","attrs":{"table":"Person","key":"` + plBuildCyd + `"}}]}]}`)
	for _, id := range people {
		b.WriteString(`,{"type":"paragraph","content":[{"type":"mention","attrs":{"table":"Person","key":"` + id + `","label":"x"}}]}`)
	}
	b.WriteString("]}")
	return b.String()
}

// plBuildPeople seeds a tenant and three people.
func plBuildPeople() string {
	sql := fmt.Sprintf("INSERT INTO workspace (id, host) VALUES ('%s', 'a.example');\n", plBuildSpace)
	for i, id := range []string{plBuildAda, plBuildBob, plBuildCyd} {
		sql += fmt.Sprintf("INSERT INTO person (id, email, name) VALUES ('%s', 'p%d@example.com', 'P');\n", id, i)
	}
	return sql
}

func plBuildPageInsert(body, aside string) string {
	return fmt.Sprintf("INSERT INTO page (tenant_id, id, title, rank, created_by, audience, body, aside) VALUES ('%s', '%s', 'T', 'a', '%s', 'private', '%s', '%s');\n",
		plBuildSpace, plBuildPage, plBuildAda, body, aside)
}

// TestPlBuildMentionsTrigger: a write tells, in one message, the people it
// adds to those a row's documents mention, and nobody else (#1348).
func TestPlBuildMentionsTrigger(t *testing.T) {
	for _, dialect := range []Dialect{SQLite, Postgres} {
		t.Run(string(dialect), func(t *testing.T) {
			create, err := CreateSQL(plBuildShareModel(t, "fixture-share-db", dialect, nil))
			if err != nil {
				t.Fatal(err)
			}
			people, ago := "array_to_string(people, ',')", "CURRENT_TIMESTAMP - INTERVAL '%d hours'"
			if dialect == SQLite {
				people, ago = "(SELECT group_concat(value, ',') FROM json_each(people))", "strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now', '-%d hours')"
			}
			// Each write answers the messages it left, and takes them away.
			messages := fmt.Sprintf("SELECT tenant_id, row_table, row_key, %s, writer FROM page_mentions_queue;", people)
			next := "DELETE FROM page_mentions_queue;\n"
			update := func(by, body, aside string) string {
				return next + fmt.Sprintf("UPDATE page SET updated_by = '%s', body = '%s', aside = '%s';\n", by, body, aside) + messages
			}
			age := func(hours int) string {
				return fmt.Sprintf("UPDATE page_mentioned_people SET removed_at = "+ago+" WHERE removed_at IS NOT NULL;\n", hours)
			}
			told := func(writer string, ids ...string) string {
				return strings.Join([]string{plBuildSpace, "Page", plBuildPage, strings.Join(ids, ","), writer}, "|")
			}
			none, ada, bob, both := plBuildDoc(), plBuildDoc(plBuildAda), plBuildDoc(plBuildBob), plBuildDoc(plBuildBob, plBuildCyd)
			steps := []struct{ name, sql, want string }{
				{"an insert tells whom it mentions, not its writer",
					plBuildPeople() + plBuildPageInsert(plBuildDoc(plBuildAda, plBuildBob), none) + messages, told(plBuildAda, plBuildBob)},
				{"the same documents tell nobody", update(plBuildAda, plBuildDoc(plBuildAda, plBuildBob), none), ""},
				{"a mention that moves to the other document tells nobody", update(plBuildAda, ada, bob), ""},
				{"one more person is told alone", update(plBuildAda, ada, both), told(plBuildAda, plBuildCyd)},
				{"the first writer's own mention tells nobody when another writes", update(plBuildBob, plBuildDoc(plBuildAda, plBuildAda), both), ""},
				{"nobody is told of a mention taken out", update(plBuildAda, none, none), ""},
				{"put back within the day tells nobody", update(plBuildAda, both, none), ""},
				{"taken out again", update(plBuildAda, bob, none), ""},
				{"put back 23 hours after tells nobody", age(23) + update(plBuildAda, both, none), ""},
				{"taken out a third time", update(plBuildAda, bob, none), ""},
				{"put back 25 hours after tells them", age(25) + update(plBuildAda, both, none), told(plBuildAda, plBuildCyd)},
				{"taken out a fourth time", update(plBuildAda, none, none), ""},
				{"a write a day later forgets whom it no longer mentions", age(25) + update(plBuildAda, none, none) + "\nSELECT count(*) FROM page_mentioned_people;", "0"},
				{"two people in one message", update(plBuildAda, both, both), told(plBuildAda, plBuildBob, plBuildCyd)},
				{"a write of another column reads no document",
					next + "UPDATE page SET title = 'U';\n" + messages, ""},
				{"a mention of nobody, and of a row of another table",
					update(plBuildAda, plBuildDoc("not-a-key", "90000000-0000-4000-8000-000000000001"), strings.ReplaceAll(plBuildDoc(plBuildPage), `"table":"Person"`, `"table":"Page"`)), ""},
				{"the people go with the row", "DELETE FROM page;\nSELECT count(*) FROM page_mentioned_people;", "0"},
			}
			var scripts []string
			for _, step := range steps {
				scripts = append(scripts, step.sql)
			}
			for i, answer := range plBuildScripts(t, dialect, create, scripts) {
				if answer != steps[i].want {
					t.Errorf("%s: %q, want %q", steps[i].name, answer, steps[i].want)
				}
			}
		})
	}
}

// TestPlBuildMentionsAdoption: a plan that adds @mentions to a table with
// documents keeps whom they mention and tells nobody, and a write after it
// tells the people it adds.
func TestPlBuildMentionsAdoption(t *testing.T) {
	for _, dialect := range []Dialect{SQLite, Postgres} {
		t.Run(string(dialect), func(t *testing.T) {
			from := plBuildShareModel(t, "fixture-share-db", dialect, func(schema *ir.Schema) {
				schema.Types["Page"].Mentions = nil
				delete(schema.Types, ir.MentionsTypeName("Page"))
			})
			create, err := CreateSQL(from)
			if err != nil {
				t.Fatal(err)
			}
			plan, err := Diff(from, plBuildShareModel(t, "fixture-share-db", dialect, nil), Options{})
			if err != nil {
				t.Fatal(err)
			}
			var statements []string
			for _, step := range plan.Steps {
				for _, statement := range step.Statements {
					// No reader waits, and one string is one transaction.
					statements = append(statements, strings.Replace(statement, " CONCURRENTLY", "", 1))
				}
			}
			count := "SELECT (SELECT count(*) FROM page_mentioned_people), (SELECT count(*) FROM page_mentions_queue);"
			answers := plBuildScripts(t, dialect, create, []string{
				plBuildPeople() + plBuildPageInsert(plBuildDoc(plBuildBob), plBuildDoc()) + "SELECT count(*) FROM page;",
				strings.Join(statements, ";\n") + ";\n" + count,
				fmt.Sprintf("UPDATE page SET body = '%s';\n", plBuildDoc(plBuildBob, plBuildCyd)) + count,
			})
			for i, want := range []string{"1", "1|0", "2|1"} {
				if answers[i] != want {
					t.Errorf("script %d: %q, want %q", i+1, answers[i], want)
				}
			}
		})
	}
}
