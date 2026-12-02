package verify

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/registry"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// subjectTypesSource is the core's list of the IR types of a field that
// holds a subject, which a Workflow transition's by may name (D104).
const subjectTypesSource = "runtime/engine/rust/rules-behaviors/src/subjects.rs"

// TestSubjectTypesAreTheCores (D104): the build's subjectTypes are the
// core's SUBJECT_TYPES, in order, so the build refuses the by fields the
// core refuses at a command, in the same words, and accepts the rest.
func TestSubjectTypesAreTheCores(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(testpaths.RepoRoot(t), filepath.FromSlash(subjectTypesSource)))
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`pub const SUBJECT_TYPES: \[&str; \d+\] = \[([^\]]*)\];`).FindSubmatch(data)
	if match == nil {
		t.Fatalf("%s declares no SUBJECT_TYPES", subjectTypesSource)
	}
	var core []string
	for _, quoted := range regexp.MustCompile(`"([^"]*)"`).FindAllSubmatch(match[1], -1) {
		core = append(core, string(quoted[1]))
	}
	if !slices.Equal(subjectTypes, core) {
		t.Errorf("subjectTypes = %v, the core's SUBJECT_TYPES = %v (%s)", subjectTypes, core, subjectTypesSource)
	}
}

func TestWorkflowByAcceptsRelationsUpdatedByAndDeletedBy(t *testing.T) {
	reg := registry.New(naming.Default())
	schemaFor := func(by []string) *ir.Schema {
		s := ir.NewSchema("tickets-db", ir.SchemaKindDB)
		s.Types["User"] = &ir.TypeDef{
			Name: "User",
			Role: ir.RoleDBTable,
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			},
		}
		s.Types["Bucket"] = &ir.TypeDef{
			Name: "Bucket",
			Role: ir.RoleDBTable,
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true, Key: true},
			},
		}
		rawBy, err := json.Marshal(by)
		if err != nil {
			t.Fatal(err)
		}
		s.Types["Ticket"] = &ir.TypeDef{
			Name: "Ticket",
			Role: ir.RoleDBTable,
			Behaviors: []ir.BehaviorRef{{
				Name:   "Workflow",
				Field:  "status",
				Config: json.RawMessage(`{"states":["open","done"],"transitions":[{"from":"open","to":"done","by":` + string(rawBy) + `}]}`),
			}},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
				{Name: "reviewer", TypeRef: ir.TypeRef{Name: "User"}},
				{Name: "bucket", TypeRef: ir.TypeRef{Name: "Bucket"}},
				{Name: "createdBy", TypeRef: ir.TypeRef{Name: "Identity.UserID"}},
				{Name: "updatedBy", TypeRef: ir.TypeRef{Name: "Identity.UserID"}},
				{Name: "deletedBy", TypeRef: ir.TypeRef{Name: "Identity.UserID"}},
				{Name: "updatedAt", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}},
			},
		}
		return s
	}

	// Valid: to-one relation whose key holds a subject, updatedBy, deletedBy, createdBy.
	for _, valid := range [][]string{
		{"reviewer"},
		{"reviewerId"},
		{"createdBy"},
		{"updatedBy"},
		{"deletedBy"},
		{"reviewer", "updatedBy", "deletedBy"},
	} {
		r := Run(schemaFor(valid), Input{Registry: reg})
		if got := errorStrings(r); len(got) != 0 {
			t.Errorf("by=%v: unexpected errors: %v", valid, got)
		}
	}

	// Invalid: relation whose target key is Int64 (not a subject), and audit timestamps.
	r := Run(schemaFor([]string{"bucket"}), Input{Registry: reg})
	if got := errorStrings(r); len(got) == 0 || !strings.Contains(got[0], "Generic.Int64 field of Ticket") {
		t.Errorf("by=[bucket]: errors = %v, want Generic.Int64 refusal", got)
	}
	r = Run(schemaFor([]string{"updatedAt"}), Input{Registry: reg})
	if got := errorStrings(r); len(got) == 0 || !strings.Contains(got[0], "an audit field the writes stamp") {
		t.Errorf("by=[updatedAt]: errors = %v, want audit timestamp refusal", got)
	}
}
