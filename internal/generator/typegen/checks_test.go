package typegen

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/checktest"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/loader"
)

// checksModuleTest runs in the generated module: it judges each value with
// the generated Validate and writes what it reports.
const checksModuleTest = `package types

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
)

type judged interface {
	UnmarshalJSON([]byte) error
	Validate() ValidationErrors
}

func reported(t *testing.T, make func() judged) [][]string {
	var values []json.RawMessage
	if err := json.Unmarshal([]byte(os.Getenv("CHECK_VALUES")), &values); err != nil {
		t.Fatal(err)
	}
	var out [][]string
	for _, raw := range values {
		value := make()
		if err := value.UnmarshalJSON(raw); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		lines := []string{}
		for field, errors := range value.Validate() {
			for _, err := range errors.([]ValidationError) {
				lines = append(lines, field+": "+err.Validator)
			}
		}
		slices.Sort(lines)
		out = append(out, lines)
	}
	return out
}

func TestReport(t *testing.T) {
	raw, err := json.Marshal(map[string][][]string{
		"Row":  reported(t, func() judged { return &Row{} }),
		"Part": reported(t, func() judged { return &Part{} }),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("CHECK_REPORT"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
}
`

// TestGeneratedChecksAnswerAsTheVectors runs the generated Validate on each
// value of testdata/check_vectors.json with every check of it. Under
// go.optional_zero = "keep" a Go type keeps every value a payload states
// but one: an optional text is a string, whose "" is no value.
func TestGeneratedChecksAnswerAsTheVectors(t *testing.T) {
	output, err := Generate(checktest.Schema(t), Options{
		SchemaName: checktest.Service, ModulePath: "example.com/schemas/types/go/check-vectors",
		Naming: naming.Naming{Go: naming.GoConfig{OptionalZero: naming.GoOptionalKeep}},
		Clock:  codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(t.TempDir(), "report.json")
	t.Setenv("CHECK_VALUES", checktest.Values(t))
	t.Setenv("CHECK_REPORT", report)
	runGeneratedModuleTest(t, output, "check_vectors", checksModuleTest)
	got, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	checktest.Compare(t, got, checktest.EmptyTextIsNone)
}

// grantModuleTest judges values of a table's type, whose relations hold the
// related row.
const grantModuleTest = `package types

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestGrant(t *testing.T) {
	at := func(text string) *TemporalDateTime {
		moment, err := time.Parse(time.RFC3339, text)
		if err != nil {
			t.Fatal(err)
		}
		value := TemporalDateTime(moment)
		return &value
	}
	member := func(id, email string) Member {
		key, err := ParseIdentityUUID(id)
		if err != nil {
			t.Fatal(err)
		}
		return Member{Id: &key, Email: ContactEmail(email)}
	}
	ada, ben := member("7d9f2c1a-0b3e-4f55-8c1d-2e3f4a5b6c7d", "ada@example.com"), member("7d9f2c1a-0b3e-4f55-8c1d-2e3f4a5b6c7e", "ben@example.com")
	for _, tc := range []struct {
		say    string
		change func(*Grant)
		want   []string
	}{
		{"as it should be", func(*Grant) {}, nil},
		{"approved by the one who asks", func(g *Grant) { g.Approver = &ada }, []string{"approver: second_person: Nobody approves their own access."}},
		{"nobody approved it", func(g *Grant) { g.Approver = nil }, nil},
		{"it ends first", func(g *Grant) { g.StartsAt, g.EndsAt = at("2026-01-02T00:00:00Z"), at("2026-01-01T00:00:00Z") }, []string{"endsAt: window: It has to end after it starts."}},
		{"one of three", func(g *Grant) { g.ClosedAt = at("2026-01-01T00:00:00Z") }, []string{
			"closeReason: closing: Say why, when and who when you close it.", "closedAt: closing: Say why, when and who when you close it.", "closedByEmail: closing: Say why, when and who when you close it."}},
		{"it is for no one", func(g *Grant) { g.Member = nil }, []string{"member: personal: Choose whose access it is."}},
		{"two of the last three", func(g *Grant) { g.CreatedFor = *at("2026-02-01T00:00:00Z"); g.Token = "x"; g.Tags = []string{} }, []string{
			"extra: proof: Choose one: a token, more to say, or tags.", "tags: proof: Choose one: a token, more to say, or tags.", "token: proof: Choose one: a token, more to say, or tags."}},
		{"tags and a null, which its column stores as no value", func(g *Grant) {
			null := GenericJSON("null")
			g.CreatedFor, g.Tags, g.Extra = *at("2026-02-01T00:00:00Z"), []string{}, &null
		}, nil},
	} {
		grant := NewGrant()
		grant.Requester, grant.Approver, grant.Member, grant.CreatedFor = ada, &ben, &ada, *at("2025-06-01T00:00:00Z")
		tc.change(grant)
		var got []string
		for field, errors := range grant.Validate() {
			for _, err := range errors.([]ValidationError) {
				got = append(got, fmt.Sprintf("%s: %s: %s", field, err.Validator, err.Message))
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s:\n  reports %q\n  want    %q", tc.say, got, tc.want)
		}
	}
	note := NewGrant()
	note.Requester, note.Approver, note.Member, note.CreatedFor, note.Note = ada, &ben, &ada, *at("2025-06-01T00:00:00Z"), &GrantNote{}
	nested, _ := note.Validate()["note"].(ValidationErrors)
	if len(nested) != 2 || nested["text"] == nil || nested["link"] == nil {
		t.Errorf("a note that says nothing reports %v", nested)
	}
}
`

// TestGeneratedChecksOfATable: a relation compares by the id of the row it
// holds, and the checks of a nested object stand under its field.
func TestGeneratedChecksOfATable(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-checks-db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, optionalZero := range []string{naming.GoOptionalOmit, naming.GoOptionalKeep} {
		t.Run(optionalZero, func(t *testing.T) {
			output, err := Generate(schema, Options{
				SchemaName: "fixture-checks-db", ModulePath: "example.com/schemas/types/go/fixture-checks-db",
				Naming: naming.Naming{Go: naming.GoConfig{OptionalZero: optionalZero}},
				Clock:  codegen.FixedClock(time.Unix(0, 0).UTC()),
			})
			if err != nil {
				t.Fatal(err)
			}
			runGeneratedModuleTest(t, output, "grant_"+optionalZero, grantModuleTest)
		})
	}
}
