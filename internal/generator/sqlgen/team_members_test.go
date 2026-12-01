package sqlgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/loader/access"
	ir "github.com/parable-work/superschematic/ir"
)

// TestTeamMemberTriggersOfTheFixture: fixture-access-db gives team_member a
// foreign key on team (ON DELETE CASCADE), a BEFORE INSERT OR UPDATE member
// check trigger (Refuses: true) that refuses self-membership and unknown
// members with foreign_key_violation naming member, and AFTER DELETE cleanup
// triggers on account and team (#809).
func TestTeamMemberTriggersOfTheFixture(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-access-db"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := Generate(schema, Options{SchemaName: "fixture-access-db"})
	if err != nil {
		t.Fatal(err)
	}
	var membersTable *Table
	for i := range out.Tables {
		if out.Tables[i].Name == "team_member" {
			membersTable = &out.Tables[i]
			break
		}
	}
	if membersTable == nil {
		t.Fatal("fixture-access-db has no team_member table")
	}
	if len(membersTable.ForeignKeys) != 1 {
		t.Fatalf("team_member foreign keys = %+v, want 1", membersTable.ForeignKeys)
	}
	fk := membersTable.ForeignKeys[0]
	if fk.ConstraintName != "fk_team_member_team" || fk.Column != "team" || fk.RefTable != "team" || fk.RefColumn != "id" || fk.OnDelete != "CASCADE" {
		t.Errorf("team_member FK = %+v, want fk_team_member_team (team -> team.id ON DELETE CASCADE)", fk)
	}
	if len(out.TeamMemberChecks) != 1 {
		t.Fatalf("TeamMemberChecks = %+v, want 1", out.TeamMemberChecks)
	}
	check := out.TeamMemberChecks[0]
	trigger := check.Trigger()
	if trigger.Name != "trg_team_member_member_check" || trigger.Timing != "BEFORE INSERT OR UPDATE" || !trigger.Refuses {
		t.Errorf("TeamMemberCheck trigger = %+v", trigger)
	}
	fn := check.FunctionSQL()
	for _, want := range []string{
		"IF NEW.member = NEW.team THEN",
		"ERRCODE = 'foreign_key_violation'",
		"COLUMN = 'member'",
		"CONSTRAINT = 'fk_team_member_member'",
		"Key (member)=(%s) cannot reference its own team.",
		"NOT EXISTS (SELECT 1 FROM account WHERE id = NEW.member)",
		"NOT EXISTS (SELECT 1 FROM team WHERE id = NEW.member)",
		`Key (member)=(%s) is not present in table "account" or "team".`,
	} {
		if !strings.Contains(fn, want) {
			t.Errorf("team_member_member_check lacks %q:\n%s", want, fn)
		}
	}
	if len(out.TeamMemberClears) != 2 {
		t.Fatalf("TeamMemberClears = %+v, want 2 (account and team)", out.TeamMemberClears)
	}
	if out.TeamMemberClears[0].Table != "account" || out.TeamMemberClears[1].Table != "team" {
		t.Fatalf("TeamMemberClears tables = [%s, %s], want [account, team]", out.TeamMemberClears[0].Table, out.TeamMemberClears[1].Table)
	}
	for _, clear := range out.TeamMemberClears {
		ct := clear.Trigger()
		if ct.Timing != "AFTER DELETE" || ct.Transition != transitionOld || ct.Refuses {
			t.Errorf("%s clear trigger = %+v", clear.Table, ct)
		}
		cfn := clear.FunctionSQL()
		if !strings.Contains(cfn, "DELETE FROM team_member AS m USING old_rows AS o WHERE m.member = o.id;") {
			t.Errorf("%s clear function unexpected:\n%s", clear.Table, cfn)
		}
	}

	// SQLite forms: two refusing BEFORE triggers and two AFTER DELETE clears.
	sqliteChecks := check.SQLiteTriggers(sqliteQuote)
	if len(sqliteChecks) != 2 || sqliteChecks[0].Name != "trg_team_member_member_check_insert" || sqliteChecks[1].Name != "trg_team_member_member_check_update" {
		t.Fatalf("SQLite check triggers = %+v", sqliteChecks)
	}
	for _, st := range sqliteChecks {
		if !st.Refuses {
			t.Errorf("%s has Refuses=false", st.Name)
		}
		for _, want := range []string{
			`FOREIGN KEY constraint failed: team_member.member (team cannot be a member of itself)`,
			`WHERE NEW."member" = NEW."team";`,
			`FOREIGN KEY constraint failed: team_member.member (names no user or team)`,
			`NOT EXISTS (SELECT 1 FROM "account" WHERE "id" = NEW."member")`,
			`NOT EXISTS (SELECT 1 FROM "team" WHERE "id" = NEW."member")`,
		} {
			if !strings.Contains(st.Definition, want) {
				t.Errorf("%s lacks %q:\n%s", st.Name, want, st.Definition)
			}
		}
	}
	for _, clear := range out.TeamMemberClears {
		st := clear.SQLiteTrigger(sqliteQuote)
		if st.Refuses {
			t.Errorf("%s clear trigger should not refuse writes", st.Name)
		}
		if !strings.Contains(st.Definition, `DELETE FROM "team_member" WHERE "member" = OLD."id";`) {
			t.Errorf("%s SQLite clear trigger unexpected:\n%s", st.Name, st.Definition)
		}
	}

	// create.sql and drop.sql hold all functions and triggers.
	dir := t.TempDir()
	if err := WriteDDL(out, dir); err != nil {
		t.Fatal(err)
	}
	createBytes, err := os.ReadFile(filepath.Join(dir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	dropBytes, err := os.ReadFile(filepath.Join(dir, "drop.sql"))
	if err != nil {
		t.Fatal(err)
	}
	createSQL, dropSQL := string(createBytes), string(dropBytes)
	if !strings.Contains(createSQL, "ADD CONSTRAINT fk_team_member_team\n  FOREIGN KEY (team)\n  REFERENCES team(id)\n  ON DELETE CASCADE;") {
		t.Errorf("create.sql lacks team_member FK:\n%s", createSQL)
	}
	for _, name := range []string{
		"trg_team_member_member_check",
		"team_member_member_check",
		"trg_account_team_members_clear",
		"account_team_members_clear",
		"trg_team_team_members_clear",
		"team_team_members_clear",
	} {
		if !strings.Contains(createSQL, name) {
			t.Errorf("create.sql lacks %s", name)
		}
		if !strings.Contains(dropSQL, name) {
			t.Errorf("drop.sql lacks %s", name)
		}
	}
}

// TestTeamMemberTriggersWithoutUserTable: a database with @team and
// @teamMembers and no User table validates members against the @team table
// alone and emits only the @team delete cleanup trigger (#809).
func TestTeamMemberTriggersWithoutUserTable(t *testing.T) {
	schema := ir.NewSchema("teams-only-db", ir.SchemaKindDB)
	schema.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", TypeMappings: map[string]string{"sql": "UUID"}}
	schema.Scalars["Temporal.DateTime"] = &ir.ScalarDef{Name: "Temporal.DateTime", TypeMappings: map[string]string{"sql": "TIMESTAMPTZ"}}
	schema.Scalars["Crypto.SHA256"] = &ir.ScalarDef{Name: "Crypto.SHA256", TypeMappings: map[string]string{"sql": "TEXT"}}
	schema.Types["Team"] = &ir.TypeDef{
		Name: "Team",
		Role: ir.RoleDBTable,
		Team: &ir.TeamDef{},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true, AutoGenerated: true},
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.Types["TeamMember"] = &ir.TypeDef{
		Name:        "TeamMember",
		Role:        ir.RoleDBTable,
		TeamMembers: &ir.TeamMembersDef{},
	}
	access.Expand(schema)
	out, err := Generate(schema, Options{SchemaName: "teams-only-db"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.TeamMemberChecks) != 1 || len(out.TeamMemberClears) != 1 {
		t.Fatalf("checks=%d clears=%d, want 1 and 1", len(out.TeamMemberChecks), len(out.TeamMemberClears))
	}
	if out.TeamMemberClears[0].Table != "team" {
		t.Errorf("clear table = %q, want team", out.TeamMemberClears[0].Table)
	}
	fn := out.TeamMemberChecks[0].FunctionSQL()
	if strings.Contains(fn, "user or team") || !strings.Contains(fn, "names no team") {
		t.Errorf("without User table, check function = \n%s", fn)
	}
	st := out.TeamMemberChecks[0].SQLiteTriggers(sqliteQuote)[0].Definition
	if strings.Contains(st, "user or team") || !strings.Contains(st, "names no team") {
		t.Errorf("without User table, SQLite check trigger = \n%s", st)
	}
}

// TestTeamMembersOnPostgresCreateSQL applies fixture-access-db's create.sql
// and drop.sql against a real Postgres and exercises the team foreign key,
// member validation trigger, delete cleanup triggers, and team cycles (#809).
func TestTeamMembersOnPostgresCreateSQL(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_SQLGEN_TEST_DATABASE_URL to test team member FK and triggers against Postgres")
	}
	runPGCheck(t, "TestTeamMembersOnPostgres",
		"PGCHECK_DATABASE_URL="+dsn,
		"PGCHECK_SQL_DIR="+audienceFixtureDDL(t),
	)
}
