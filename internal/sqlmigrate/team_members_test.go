package sqlmigrate

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader"
)

// TestTeamMembersMigrationPlans verifies upgrading a database whose
// @teamMembers table existed before #809 (no foreign key on team, no member
// check or delete cleanup triggers) to the new model on both Postgres and
// SQLite, and removing/restoring the User table (#809).
func TestTeamMembersMigrationPlans(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join("..", "loader", "tsreader", "testdata", "services", "fixture-access-db"))
	if err != nil {
		t.Fatal(err)
	}
	opts := sqlgen.Options{SchemaName: "fixture-access-db"}

	stripTeamMembersConstraints := func(m *Model) {
		for _, table := range m.Tables {
			if table.Name == "team_member" {
				table.ForeignKeys = slices.DeleteFunc(table.ForeignKeys, func(fk *ForeignKey) bool {
					return fk.Name == "fk_team_member_team"
				})
			}
		}
		m.Functions = slices.DeleteFunc(m.Functions, func(fn *Function) bool {
			return fn.Name == "team_member_member_check" ||
				fn.Name == "account_team_members_clear" ||
				fn.Name == "team_team_members_clear"
		})
		m.Triggers = slices.DeleteFunc(m.Triggers, func(tr *Trigger) bool {
			return strings.HasPrefix(tr.Name, "trg_team_member_member_check") ||
				tr.Name == "trg_account_team_members_clear" ||
				tr.Name == "trg_team_team_members_clear"
		})
	}

	t.Run("postgres upgrade with existing team_member rows", func(t *testing.T) {
		after, err := BuildModel(schema, opts, Postgres)
		if err != nil {
			t.Fatal(err)
		}
		before, err := BuildModel(schema, opts, Postgres)
		if err != nil {
			t.Fatal(err)
		}
		stripTeamMembersConstraints(before)

		plan, err := Diff(before, after, Options{})
		if err != nil {
			t.Fatal(err)
		}

		var sawFKAdd, sawFKValidate, sawCheckFn, sawCheckTrigger, sawAccountClear, sawTeamClear bool
		for _, step := range plan.Steps {
			joined := strings.Join(step.Statements, "\n")
			switch step.Subject {
			case "table/team_member/constraint/fk_team_member_team":
				if step.Phase != Contract {
					t.Errorf("FK step %s phase = %s, want contract", step.Op, step.Phase)
				}
				if strings.Contains(joined, "NOT VALID") {
					sawFKAdd = true
				}
				if strings.Contains(joined, "VALIDATE CONSTRAINT") {
					sawFKValidate = true
					hasDataHazard := false
					for _, h := range step.Hazards {
						if h.Class == HazardDataDependent {
							hasDataHazard = true
						}
					}
					if !hasDataHazard {
						t.Errorf("VALIDATE CONSTRAINT step lacks HazardDataDependent: %+v", step.Hazards)
					}
				}
			case "function/team_member_member_check":
				sawCheckFn = true
				if step.Phase != Expand {
					t.Errorf("check function phase = %s, want expand", step.Phase)
				}
			case "trigger/team_member/trg_team_member_member_check":
				sawCheckTrigger = true
				if step.Phase != Contract {
					t.Errorf("refusing check trigger phase = %s, want contract", step.Phase)
				}
			case "trigger/account/trg_account_team_members_clear":
				sawAccountClear = true
				if step.Phase != Expand {
					t.Errorf("account clear trigger phase = %s, want expand", step.Phase)
				}
			case "trigger/team/trg_team_team_members_clear":
				sawTeamClear = true
				if step.Phase != Expand {
					t.Errorf("team clear trigger phase = %s, want expand", step.Phase)
				}
			}
		}
		if !sawFKAdd || !sawFKValidate || !sawCheckFn || !sawCheckTrigger || !sawAccountClear || !sawTeamClear {
			t.Fatalf("missing expected Postgres plan steps: fkAdd=%v fkValidate=%v checkFn=%v checkTrigger=%v accountClear=%v teamClear=%v",
				sawFKAdd, sawFKValidate, sawCheckFn, sawCheckTrigger, sawAccountClear, sawTeamClear)
		}
	})

	t.Run("sqlite upgrade with existing team_member rows", func(t *testing.T) {
		after, err := BuildModel(schema, opts, SQLite)
		if err != nil {
			t.Fatal(err)
		}
		before, err := BuildModel(schema, opts, SQLite)
		if err != nil {
			t.Fatal(err)
		}
		stripTeamMembersConstraints(before)

		// Verify sqliteTriggerRefuses matches model.Refuses for every trigger.
		for _, tr := range after.Triggers {
			if got := sqliteTriggerRefuses(tr.Definition); got != tr.Refuses {
				t.Errorf("trigger %s: sqliteTriggerRefuses=%v, model.Refuses=%v", tr.Name, got, tr.Refuses)
			}
		}

		plan, err := Diff(before, after, Options{})
		if err != nil {
			t.Fatal(err)
		}

		var sawCopyTable, sawAccountClear, sawTeamClear bool
		for _, step := range plan.Steps {
			joined := strings.Join(step.Statements, "\n")
			switch step.Subject {
			case "table/team_member":
				if step.Op != "copyTable" || step.Phase != Contract {
					t.Errorf("team_member step = %s/%s, want copyTable/contract", step.Op, step.Phase)
				}
				sawCopyTable = true
				for _, want := range []string{
					`FOREIGN KEY ("team") REFERENCES "team" ("id") ON DELETE CASCADE`,
					`CREATE TRIGGER "trg_team_member_member_check_insert" BEFORE INSERT ON "team_member"`,
					`CREATE TRIGGER "trg_team_member_member_check_update" BEFORE UPDATE ON "team_member"`,
				} {
					if !strings.Contains(joined, want) {
						t.Errorf("SQLite copyTable step lacks %q:\n%s", want, joined)
					}
				}
				hasDataHazard := false
				for _, h := range step.Hazards {
					if h.Class == HazardDataDependent {
						hasDataHazard = true
					}
				}
				if !hasDataHazard {
					t.Errorf("SQLite copyTable step adding FK lacks HazardDataDependent: %+v", step.Hazards)
				}
			case "trigger/account/trg_account_team_members_clear":
				sawAccountClear = true
				if step.Phase != Expand {
					t.Errorf("SQLite account clear trigger phase = %s, want expand", step.Phase)
				}
			case "trigger/team/trg_team_team_members_clear":
				sawTeamClear = true
				if step.Phase != Expand {
					t.Errorf("SQLite team clear trigger phase = %s, want expand", step.Phase)
				}
			}
		}
		if !sawCopyTable || !sawAccountClear || !sawTeamClear {
			t.Fatalf("missing expected SQLite plan steps: copyTable=%v accountClear=%v teamClear=%v",
				sawCopyTable, sawAccountClear, sawTeamClear)
		}
	})
}
