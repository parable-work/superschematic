package sqlgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/loader"
)

// TestAudienceTriggersOfTheFixture: each @audience table of
// fixture-access-db gets the trigger that resolves its rows' audience
// before every insert and update, and a table another inherits from the
// cascade that resolves its children again after an update of its own
// (D156). create.sql and drop.sql hold both.
func TestAudienceTriggersOfTheFixture(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-access-db"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := Generate(schema, Options{SchemaName: "fixture-access-db"})
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for _, a := range out.AudienceTriggers {
		tables = append(tables, a.Table)
		trigger := a.Trigger()
		if trigger.Timing != "BEFORE INSERT OR UPDATE" || trigger.Name != "trg_"+a.Table+"_audience" || trigger.Refuses {
			t.Errorf("%s's trigger is %+v", a.Table, trigger)
		}
	}
	if strings.Join(tables, ",") != "document,folder" {
		t.Fatalf("the audience triggers are on %v, want document and folder", tables)
	}
	document := out.AudienceTriggers[0].FunctionSQL()
	for _, want := range []string{
		`SELECT p.effective_audience, p.effective_agents INTO parent_audience, parent_agents`,
		`FROM folder p WHERE p.id = NEW.folder_id`,
		`own := array_remove(ARRAY[NEW.created_by]::UUID[], NULL);`,
		`WHEN 'named' THEN own || array_remove(COALESCE(NEW.audience_named, '{}'::UUID[]), NULL)`,
		`ELSE CASE WHEN has_parent THEN parent_audience ELSE own END`,
		`NOT IN ('everyone', 'private', 'named', 'inherit')`,
	} {
		if !strings.Contains(document, want) {
			t.Errorf("document's function lacks %s:\n%s", want, document)
		}
	}
	folder := out.AudienceTriggers[1].FunctionSQL()
	if strings.Contains(folder, "'inherit'") || !strings.Contains(folder, `ARRAY[NEW."owner"]`) {
		t.Errorf("folder's function takes inherit, or reads no owner:\n%s", folder)
	}
	if len(out.AudienceCascades) != 1 || out.AudienceCascades[0].Table != "folder" {
		t.Fatalf("the cascades are %+v, want folder's alone", out.AudienceCascades)
	}
	cascade := out.AudienceCascades[0]
	if trigger := cascade.Trigger(); trigger.Timing != "AFTER UPDATE" {
		t.Errorf("the cascade fires %s", trigger.Timing)
	}
	if body := cascade.FunctionSQL(); !strings.Contains(body, `UPDATE document SET audience = audience WHERE folder_id = NEW.id AND audience = 'inherit';`) {
		t.Errorf("the cascade does not resolve folder's children again:\n%s", body)
	}
	dir := t.TempDir()
	if err := WriteDDL(out, dir); err != nil {
		t.Fatal(err)
	}
	create, err := os.ReadFile(filepath.Join(dir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	drop, err := os.ReadFile(filepath.Join(dir, "drop.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"trg_document_audience", "trg_folder_audience", "trg_folder_audience_cascade"} {
		if !strings.Contains(string(create), name) || !strings.Contains(string(drop), name) {
			t.Errorf("create.sql or drop.sql lacks %s", name)
		}
	}
}

// TestAudienceLevelsTriggers: each level of fixture-audience-levels-db has
// its own resolved list, on Postgres and on SQLite: null up to the level
// audienceEveryone gives, else the owner and the lists of the level and the
// later ones, or the parent's of the same level (#1324). The cascade fires
// on a change of any of them.
func TestAudienceLevelsTriggers(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-audience-levels-db"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := Generate(schema, Options{SchemaName: "fixture-audience-levels-db"})
	if err != nil {
		t.Fatal(err)
	}
	triggers := map[string]AudienceTrigger{}
	for _, trigger := range out.AudienceTriggers {
		triggers[trigger.Table] = trigger
	}
	document, sheet := triggers["document"], triggers["sheet"]
	sqlite := func(trigger AudienceTrigger) string {
		var b strings.Builder
		for _, each := range trigger.SQLiteTriggers(sqliteQuote) {
			b.WriteString(each.Definition)
		}
		return b.String()
	}
	var cascades strings.Builder
	for _, cascade := range out.AudienceCascades {
		cascades.WriteString(cascade.FunctionSQL())
	}
	for _, tc := range []struct{ name, body, want string }{
		{"document", document.FunctionSQL(), `NOT IN ('read', 'comment', 'edit')`},
		{"document", document.FunctionSQL(), `SELECT p.effective_audience, p.effective_comment, p.effective_edit, p.effective_agents INTO parent_audience, parent_comment, parent_edit, parent_agents`},
		{"document", document.FunctionSQL(), `WHEN NEW.audience = 'everyone' AND NEW.audience_everyone IN ('comment', 'edit') THEN NULL`},
		{"document", document.FunctionSQL(), `WHEN NEW.audience = 'everyone' AND NEW.audience_everyone IN ('edit') THEN NULL`},
		{"document", document.FunctionSQL(), `WHEN NEW.audience IN ('everyone', 'named') THEN own || array_remove(COALESCE(NEW.audience_edit, '{}'::UUID[]), NULL)` + "\n"},
		{"document", document.FunctionSQL(), `WHEN NEW.audience = 'inherit' AND has_parent THEN parent_edit`},
		{"sheet", sheet.FunctionSQL(), `NOT IN ('read', 'edit')`},
		{"document on SQLite", sqlite(document), `SELECT RAISE(ABORT, 'document.audience_everyone is none of read, comment, edit')`},
		{"document on SQLite", sqlite(document), `"effective_edit" = CASE WHEN "document"."audience" = 'everyone' AND "document"."audience_everyone" IN ('edit') THEN NULL`},
		{"document on SQLite", sqlite(document), `(SELECT audience_parent."effective_edit" FROM "folder" AS audience_parent`},
		{"document on SQLite", sqlite(document), `OR NEW."effective_comment" IS NOT CASE`},
		{"the cascade", cascades.String(), `NEW.effective_edit IS DISTINCT FROM OLD.effective_edit`},
		{"the cascade", cascades.String(), `NEW.effective_comment IS DISTINCT FROM OLD.effective_comment`},
	} {
		if !strings.Contains(tc.body, tc.want) {
			t.Errorf("%s lacks %s:\n%s", tc.name, tc.want, tc.body)
		}
	}
	if strings.Contains(sheet.FunctionSQL(), "effective_comment") {
		t.Errorf("sheet lists no comment, and its function resolves it:\n%s", sheet.FunctionSQL())
	}
}

// TestRuntimeReadsWhatAnAudienceResolves: runtime mode tells from the
// trigger a database has whether a list with no value is still a public
// row's alone, and whether a share link still opens the rows, on the table
// of a service deployed since the types that point at it were published
// (#1325). It looks for these two texts (PUBLIC_IS_NULL and LINKS_ADD in
// runtime/engine/rust/rules-runtime/src/beside.rs), so each trigger holds
// one exactly where its table's @audience says so.
func TestRuntimeReadsWhatAnAudienceResolves(t *testing.T) {
	const publicIsNull, linksAdd = "WHEN 'public' THEN NULL", " = 'inherit' THEN "
	for _, public := range []bool{false, true} {
		for _, links := range []bool{false, true} {
			for _, parent := range []string{"", "folder"} {
				trigger := AudienceTrigger{
					Origin: "Page", Table: "page", QuotedTable: "page", Key: "id",
					FunctionName: "page_audience", TriggerName: "trg_page_audience",
					Audience: "audience", Named: "audience_named", Agents: "agent_access",
					Effective: "effective_audience", EffectiveAgents: "effective_agents", Owner: "owner",
					Everyone: "audience_everyone",
					Levels:   []AudienceLevel{{Name: "edit", Named: "audience_edit", Effective: "effective_edit"}},
					Public:   public, Links: links,
				}
				if parent != "" {
					trigger.Parent, trigger.ParentKey, trigger.ParentColumn = parent, "id", "folder_id"
				}
				texts := map[string]string{"the function": trigger.FunctionSQL()}
				for _, each := range trigger.SQLiteTriggers(sqliteQuote) {
					texts[each.Name] = each.Definition
				}
				if len(texts) != 3 {
					t.Fatalf("the table has %d triggers' texts, not Postgres's and SQLite's two", len(texts))
				}
				for name, text := range texts {
					if got := strings.Contains(text, publicIsNull); got != public {
						t.Errorf("%s of public %v, links %v, parent %q has %s: %v\n%s", name, public, links, parent, publicIsNull, got, text)
					}
					if got := strings.Contains(text, linksAdd); got != links {
						t.Errorf("%s of public %v, links %v, parent %q has %s: %v\n%s", name, public, links, parent, linksAdd, got, text)
					}
				}
			}
		}
	}
}

// TestAudienceIndexOfTheFixture: each @audience table of fixture-access-db
// has a GIN index over its effective audience, which create.sql writes
// (D156).
func TestAudienceIndexOfTheFixture(t *testing.T) {
	dir := audienceFixtureDDL(t)
	create, err := os.ReadFile(filepath.Join(dir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"document", "folder"} {
		want := "CREATE INDEX idx_" + table + "_effective_audience ON " + table + " USING GIN (effective_audience);"
		if !strings.Contains(string(create), want) {
			t.Errorf("create.sql lacks %s", want)
		}
	}
}

// TestAudienceIndexOnPostgresCreateSQL applies fixture-access-db's
// create.sql to a real Postgres; testdata/pgcheck's
// TestAudienceIndexOnPostgres holds the checks: the index is a GIN index,
// and a read's overlap of the effective audience with the caller's ids
// reads it. Set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL as for
// TestProjectionMigrationsOnPostgres.
func TestAudienceIndexOnPostgresCreateSQL(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL to apply an @audience table's index against Postgres")
	}
	runPGCheck(t, "TestAudienceIndexOnPostgres",
		"PGCHECK_DATABASE_URL="+dsn,
		"PGCHECK_SQL_DIR="+audienceFixtureDDL(t),
	)
}

// audienceFixtureDDL writes fixture-access-db's create.sql and drop.sql
// to a temporary directory and returns it.
func audienceFixtureDDL(t *testing.T) string {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-access-db"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := Generate(schema, Options{SchemaName: "fixture-access-db"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := WriteDDL(out, dir); err != nil {
		t.Fatal(err)
	}
	return dir
}
