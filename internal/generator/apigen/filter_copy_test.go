package apigen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/naming"
)

// TestHandWrittenListToORMFilter verifies that a hand-written list operation
// (no @tableOperation, so no tables.go) whose item is a @source view of a
// database table in Deps gets filters.go with a ToORMFilter() method covering
// plain fields, contains escaping, relation paths (#811), and OR groups (#816),
// and that the generated Go module compiles and executes cleanly.
func TestHandWrittenListToORMFilter(t *testing.T) {
	api, db := loadFixturePair(t, trackerFixtures)
	// Strip every @tableOperation so all list operations are hand-written and
	// no tables.go is emitted.
	for _, set := range api.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op != nil {
				op.TableOperation = nil
			}
		}
	}

	apiDir, _ := writeFixtureModulesWith(t, trackerFixtures, api, db, func(out *apigen.APIOutput) {
		if err := out.SetDeps(apigen.DepsInfo{
			Database:  trackerFixtures.db,
			ORMModule: naming.Default().GoORMModule(trackerFixtures.db),
		}); err != nil {
			t.Fatalf("SetDeps: %v", err)
		}
	})

	if _, err := os.Stat(filepath.Join(apiDir, "tables.go")); err == nil {
		t.Fatalf("expected no tables.go when all operations are hand-written")
	}
	filtersPath := filepath.Join(apiDir, "filters.go")
	filtersSrc, err := os.ReadFile(filtersPath)
	if err != nil {
		t.Fatalf("expected filters.go to be written: %v", err)
	}
	for _, want := range []string{
		"func (filters IssuesListIssuesFilter) ToORMFilter() *orm.IssueFilter",
		"filterCopyContains",
		"filterCopyText",
		"TeamFilter",
		"CommentFilter",
		"AnyOf: groups",
	} {
		if !strings.Contains(string(filtersSrc), want) {
			t.Errorf("filters.go missing %q:\n%s", want, filtersSrc)
		}
	}

	// Write a runtime test inside the generated API module and execute go test.
	testSrc := `package fixturetrackerapi

import (
	"testing"

	orm "example.com/schemas/orm/fixture-tracker-db"
	types "example.com/schemas/types/go/fixture-tracker-api"
	"github.com/parable-work/superschematic/runtime/http/go/filterparse"
)

func strPtr(s string) *string                      { return &s }
func slugPtr(s string) *types.IdentitySlug         { v := types.IdentitySlug(s); return &v }
func boolPtr(b bool) *bool                         { return &b }
func intPtr(n int64) *int64                        { return &n }

func TestIssuesListIssuesToORMFilter(t *testing.T) {
	status := types.IssueStatus("open")
	req := IssuesListIssuesFilter{
		Title:       &filterparse.Text[string]{Contains: strPtr("50%_done\\now")},
		Status:      &filterparse.Equals[types.IssueStatus]{Eq: &status},
		Priority:    &filterparse.Ordered[int64]{Gte: intPtr(2), Ne: intPtr(5)},
		TeamKey:     &filterparse.Text[types.IdentitySlug]{Eq: slugPtr("ENG"), Ne: slugPtr("OPS"), IsNull: boolPtr(true)},
		CommentBody: &filterparse.Text[string]{Contains: strPtr("urgent_bug"), NotIn: []string{"spam"}, IsNull: boolPtr(false)},
		Or: []IssuesListIssuesFilter{
			{Title: &filterparse.Text[string]{Eq: strPtr("Alpha")}, TeamKey: &filterparse.Text[types.IdentitySlug]{Eq: slugPtr("CORE")}},
			{Priority: &filterparse.Ordered[int64]{Eq: intPtr(1)}},
		},
	}

	got := req.ToORMFilter()
	if got == nil {
		t.Fatal("ToORMFilter returned nil")
	}
	if got.Title == nil || got.Title.ILike == nil || *got.Title.ILike != "50\\%\\_done\\\\now" {
		t.Fatalf("Title.ILike = %+v, want escaped ILIKE", got.Title)
	}
	if got.Status == nil || got.Status.Eq == nil || *got.Status.Eq != "open" {
		t.Fatalf("Status = %+v, want eq=open", got.Status)
	}
	if got.Priority == nil || got.Priority.Gte == nil || *got.Priority.Gte != 2 || got.Priority.Ne == nil || *got.Priority.Ne != 5 {
		t.Fatalf("Priority = %+v, want gte=2, ne=5", got.Priority)
	}
	// Expect 2 TeamKey conditions (positive Eq, Not eq OPS; team is required so
	// TeamKey does not take isNull), 3 CommentBody conditions (positive ILike,
	// Not in spam, held for isNull=false), plus 1 AnyOf group = 6 AllOf entries.
	if len(got.AllOf) != 6 {
		t.Fatalf("len(AllOf) = %d, want 6: %+v", len(got.AllOf), got.AllOf)
	}
	if got.AllOf[0].Team == nil || got.AllOf[0].Team.Key == nil || got.AllOf[0].Team.Key.Eq == nil || *got.AllOf[0].Team.Key.Eq != "ENG" {
		t.Fatalf("AllOf[0] = %+v, want Team.Key.Eq=ENG", got.AllOf[0])
	}
	if got.AllOf[1].Not == nil || got.AllOf[1].Not.Team == nil || got.AllOf[1].Not.Team.Key == nil || *got.AllOf[1].Not.Team.Key.Eq != "OPS" {
		t.Fatalf("AllOf[1] = %+v, want Not(Team.Key.Eq=OPS)", got.AllOf[1])
	}
	if got.AllOf[2].Comments == nil || got.AllOf[2].Comments.Body == nil || got.AllOf[2].Comments.Body.ILike == nil || *got.AllOf[2].Comments.Body.ILike != "urgent\\_bug" {
		t.Fatalf("AllOf[2] = %+v, want Comments.Body.ILike=urgent\\_bug", got.AllOf[2])
	}
	if got.AllOf[3].Not == nil || got.AllOf[3].Not.Comments == nil || got.AllOf[3].Not.Comments.Body == nil || len(got.AllOf[3].Not.Comments.Body.In) != 1 || got.AllOf[3].Not.Comments.Body.In[0] != "spam" {
		t.Fatalf("AllOf[3] = %+v, want Not(Comments.Body.In=[spam])", got.AllOf[3])
	}
	if got.AllOf[4].Comments == nil {
		t.Fatalf("AllOf[4] = %+v, want Comments{} (held)", got.AllOf[4])
	}
	orGroup := got.AllOf[5]
	if len(orGroup.AnyOf) != 2 {
		t.Fatalf("len(AnyOf) = %d, want 2: %+v", len(orGroup.AnyOf), orGroup)
	}
	var _ *orm.IssueFilter = got
	if orGroup.AnyOf[0].Title == nil || *orGroup.AnyOf[0].Title.Eq != "Alpha" || len(orGroup.AnyOf[0].AllOf) != 1 {
		t.Fatalf("AnyOf[0] = %+v, want Title=Alpha + TeamKey path", orGroup.AnyOf[0])
	}
	if orGroup.AnyOf[1].Priority == nil || *orGroup.AnyOf[1].Priority.Eq != 1 {
		t.Fatalf("AnyOf[1] = %+v, want Priority=1", orGroup.AnyOf[1])
	}
}
`
	if err := os.WriteFile(filepath.Join(apiDir, "filter_copy_runtime_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatalf("write test file: %v", err)
	}
	buildGoModule(t, apiDir)

	cmd := exec.Command("go", "test", "-count=1", "-v", "-run", "TestIssuesListIssuesToORMFilter", "./...")
	cmd.Dir = apiDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go test in generated API module failed: %v\n%s", err, out)
	}
}
