package loader

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

// takingNull are the members of schema's types whose null is a value of its
// own, by the type's name.
func takingNull(schema *ir.Schema) map[string][]string {
	out := map[string][]string{}
	for _, types := range []map[string]*ir.TypeDef{schema.Types, schema.Inputs} {
		for name, td := range types {
			for _, field := range td.Fields {
				if field.TakesNull {
					out[name] = append(out[name], field.Name)
				}
			}
		}
	}
	return out
}

func checkTakingNull(t *testing.T, schema *ir.Schema, want map[string][]string) {
	t.Helper()
	got := takingNull(schema)
	for name, fields := range want {
		if !slices.Equal(got[name], fields) {
			t.Errorf("%s takes null at %v, want %v", name, got[name], fields)
		}
		delete(got, name)
	}
	if len(got) != 0 {
		t.Errorf("members that should take no null do: %v", got)
	}
}

// TestTheMembersWhoseNullIsAValueAreMarked: null is kept apart from absent
// exactly where the schema gives null a meaning (#1260): at a member of an
// update's or a restore's body whose column may be null, which null clears;
// at a parameter of a behavior operation whose schema admits null, one of a
// nested object too; and at a webhook endpoint's description. No other
// member of any type is marked: not a column that may not be null, which
// refuses one, and not a create's body, where a null is a member left out.
func TestTheMembersWhoseNullIsAValueAreMarked(t *testing.T) {
	for service, want := range map[string]map[string][]string{
		"fixture-tracker-api": {
			"UpdateIssueInput": {"body", "estimate", "dueOn", "assigneeId"},
			"UpdateNoteInput":  {"sharedWith"},
		},
		"fixture-pt-servers-api": {
			"PlacePageInput":         {"parentId"},
			"PlaceSectionInput":      {"parentId"},
			"PageTreeMoveToInput":    {"parent"},
			"PageTreeCopyInput":      {"parent"},
			"SectionTreeMoveToInput": {"parent"},
			"SectionTreeCopyInput":   {"parent"},
		},
		"fixture-batch-op-api": {"UpdateTaskInput": {"note"}},
		// CardPlace is moveCard's body and its answer.
		"fixture-nulls-api": {
			"UpdateCardInput": {"parentId", "note", "passcode", "body", "stage", "estimate", "points", "pinned",
				"dueOn", "remindAt", "tags", "data"},
			"RestoreCardInput": {"parentId", "note"},
			"StickerInput":     {"label", "color"},
			"MemoInput":        {"code", "body", "link", "data"},
		},
		"fixture-pool-api":              {"AccountPoolMatch": {"kind", "name", "owner", "rank", "vendor"}},
		"fixture-calendar-api":          {"DeskCalendarSetOpeningHoursInput": {"hours", "timeZone"}},
		"fixture-webhook-endpoints-api": {"UpdateWebhookEndpointInput": {"description"}},
	} {
		t.Run(service, func(t *testing.T) {
			api, err := LoadService(filepath.Join("..", "internal", "loader", "tsreader", "testdata", "services", service))
			if err != nil {
				t.Fatal(err)
			}
			checkTakingNull(t, api, want)
		})
	}
}

// TestABodyAnOperationAnswersIsNotMarked: a class that is an update's body
// and a result, at any depth of it, holds its members as a result does. One
// that is a create's body too is marked, and the field a class shares with
// one it extends is marked in the body alone.
func TestABodyAnOperationAnswersIsNotMarked(t *testing.T) {
	again := func(t *testing.T, change func(api *ir.Schema)) *ir.Schema {
		t.Helper()
		api, db := loadTracker(t)
		for _, td := range api.Types {
			for _, field := range td.Fields {
				field.TakesNull = false
			}
		}
		change(api)
		if err := verify.CheckTableOperations(api, verify.Input{Database: db}).Err(); err != nil {
			t.Fatal(err)
		}
		return api
	}
	issue := []string{"body", "estimate", "dueOn", "assigneeId"}
	note := []string{"sharedWith"}
	summarize := func(api *ir.Schema, result string) {
		trackerOperation(t, api, "summarizeTeam").TypeRef = ir.TypeRef{Name: result}
	}

	t.Run("a result", func(t *testing.T) {
		api := again(t, func(api *ir.Schema) { summarize(api, "UpdateIssueInput") })
		checkTakingNull(t, api, map[string][]string{"UpdateNoteInput": note})
	})
	t.Run("a field of a result", func(t *testing.T) {
		api := again(t, func(api *ir.Schema) {
			api.Types["TeamSummary"].Fields = append(api.Types["TeamSummary"].Fields,
				&ir.FieldDef{Name: "changes", TypeRef: ir.TypeRef{Name: "UpdateIssueInput", IsArray: true}})
		})
		checkTakingNull(t, api, map[string][]string{"UpdateNoteInput": note})
	})
	t.Run("a member of a result's union", func(t *testing.T) {
		api := again(t, func(api *ir.Schema) {
			api.Unions["Change"] = &ir.UnionDef{Name: "Change", Types: []string{"UpdateIssueInput", "UpdateNoteInput"}}
			summarize(api, "Change")
		})
		checkTakingNull(t, api, map[string][]string{})
	})
	t.Run("a create's body", func(t *testing.T) {
		api := again(t, func(api *ir.Schema) {
			for _, arg := range trackerOperation(t, api, "updateIssue").Arguments {
				if arg.Name == "input" {
					arg.TypeRef.Name = "CreateIssueInput"
				}
			}
			for _, field := range api.Types["CreateIssueInput"].Fields {
				field.Required = false
			}
		})
		checkTakingNull(t, api, map[string][]string{"CreateIssueInput": issue, "UpdateNoteInput": note})
	})
	t.Run("a field of two classes", func(t *testing.T) {
		api := again(t, func(api *ir.Schema) {
			view := api.Types["IssueView"]
			for i, field := range view.Fields {
				for _, shared := range api.Types["UpdateIssueInput"].Fields {
					if shared.Name == field.Name && !field.Required {
						view.Fields[i] = shared
					}
				}
			}
		})
		checkTakingNull(t, api, map[string][]string{"UpdateIssueInput": issue, "UpdateNoteInput": note})
	})
}
