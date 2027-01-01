package verify

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// subjectTypesSource is the core's list of the IR types of a field that
// holds a subject, which a Workflow transition's by may name (D104).
const subjectTypesSource = "runtime/engine/rust/rules-behaviors/src/subjects.rs"

// TestSubjectTypesAreTheCores (D104): the build's subjectTypes are the
// core's SUBJECT_TYPES, in order, so the build refuses the by fields the
// core refuses at a command, in the same words, and accepts the rest.
func TestSubjectTypesAreTheCores(t *testing.T) {
	// SUBJECT_TYPES names the shared UUID types by index. Resolve those
	// entries in place so a change in either array's order is visible.
	readTypes := func(source, name string, refs map[string]string) []string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(testpaths.RepoRoot(t), filepath.FromSlash(source)))
		if err != nil {
			t.Fatal(err)
		}
		match := regexp.MustCompile(`pub const ` + name + `: \[&str; \d+\] = \[([^;]*)\];`).FindSubmatch(data)
		if match == nil {
			t.Fatalf("%s declares no %s", source, name)
		}
		items := strings.TrimSuffix(strings.TrimSpace(string(match[1])), ",")
		var types []string
		for item := range strings.SplitSeq(items, ",") {
			item = strings.TrimSpace(item)
			value, ok := refs[item]
			if !ok {
				value, err = strconv.Unquote(item)
				if err != nil {
					t.Fatalf("%s: cannot resolve %s entry %q", source, name, item)
				}
			}
			types = append(types, value)
		}
		return types
	}
	refs := make(map[string]string)
	for i, name := range readTypes("runtime/engine/rust/rules/src/ids.rs", "UUID_TYPES", nil) {
		refs["UUID_TYPES["+strconv.Itoa(i)+"]"] = name
	}
	core := readTypes(subjectTypesSource, "SUBJECT_TYPES", refs)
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
