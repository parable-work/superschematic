// Package checktest makes testdata/check_vectors.json, the answers every
// evaluator of a @check gives, into a service, so each generator's tests
// can run the validators it writes against them.
package checktest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// Service is the name of the service Schema makes.
const Service = "check-vectors"

// typeOf is a type whose values compare as each kind does.
var typeOf = map[ir.CheckKind]string{
	ir.CheckText: "string", ir.CheckWhole: "Generic.Int64", ir.CheckDecimal: "Generic.Decimal",
	ir.CheckFloat: "Generic.Float64", ir.CheckTime: "Temporal.DateTime", ir.CheckDay: "Temporal.Date",
	ir.CheckBool: "boolean", ir.CheckID: "Identity.UUID", ir.CheckJSON: "Generic.JSON", ir.CheckPresence: "string",
}

type vectors struct {
	Kinds map[string]ir.CheckKind `json:"kinds"`
	Cases []struct {
		Say   string          `json:"say"`
		Check *ir.CheckDef    `json:"check"`
		Value json.RawMessage `json:"value"`
	} `json:"cases"`
}

func read(t *testing.T) vectors {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(testpaths.RepoRoot(t), "testdata", "check_vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var of vectors
	if err := json.Unmarshal(raw, &of); err != nil {
		t.Fatal(err)
	}
	return of
}

// Schema is a service of two types, each with every field and every check
// of the vectors, a check named case_00 after its place: Row declares them,
// and Part, an input, takes them from another class (ir.CheckDef.From).
func Schema(t *testing.T) *ir.Schema {
	t.Helper()
	of := read(t)
	type field struct {
		Name    string     `json:"name"`
		TypeRef ir.TypeRef `json:"typeRef"`
	}
	var fields []field
	for name, kind := range of.Kinds {
		fields = append(fields, field{name, ir.TypeRef{Name: typeOf[kind], IsArray: kind == ir.CheckPresence}})
	}
	slices.SortFunc(fields, func(a, b field) int { return strings.Compare(a.Name, b.Name) })
	scalars := map[string]any{}
	for kind, name := range typeOf {
		if strings.Contains(name, ".") {
			primitive := ir.LanguageString
			if kind == ir.CheckWhole || kind == ir.CheckFloat {
				primitive = ir.LanguageNumber
			}
			scalars[name] = map[string]any{"name": name, "languagePrimitive": primitive}
		}
	}
	written := map[string]any{"scalars": scalars, "types": map[string]any{"Row": map[string]any{"name": "Row", "role": ir.RoleEmbeddedStruct, "fields": fields}}}
	config := map[string]any{"name": Service, "kind": "General", "outputs": map[string]any{"types": map[string]any{}}}

	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	for path, value := range map[string]any{"schema.config.json": config, "src/row.schema.json": written} {
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, path), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	schema, err := loader.LoadService(dir)
	if err != nil {
		t.Fatal(err)
	}
	row := schema.Types["Row"]
	part := *row
	part.Name, part.Role = "Part", ir.RoleAPIInput
	schema.Types["Part"] = &part
	// Set by hand: the loader refuses a check that leaves open what an empty
	// field means, and here every evaluator has to give the same answer.
	row.Checks, part.Checks = checks(of, ""), checks(of, Service+".Row")
	return schema
}

func checks(of vectors, from string) []*ir.CheckDef {
	var out []*ir.CheckDef
	for i, c := range of.Cases {
		check := *c.Check
		check.Name, check.Message, check.From = fmt.Sprintf("case_%02d", i), c.Say, from
		check.Kinds = map[string]ir.CheckKind{}
		for _, name := range check.Reads() {
			check.Kinds[name] = of.Kinds[name]
		}
		out = append(out, &check)
	}
	return out
}

// Values are the vectors' values, as one JSON array.
func Values(t *testing.T) string {
	t.Helper()
	var out []json.RawMessage
	for _, c := range read(t).Cases {
		out = append(out, c.Value)
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// Option is how a language's types differ from a JSON object.
type Option int

// EmptyTextIsNone says that Row holds no optional empty text: a Go type
// has it as a string, and "" is the string that was never set.
const EmptyTextIsNone Option = 1

// Want is what a validator of typeName, Row or Part, reports for each of
// Values: "field: case_00" for each error, sorted.
func Want(t *testing.T, typeName string, options ...Option) [][]string {
	t.Helper()
	of := read(t)
	from := ""
	if typeName == "Part" {
		from = Service + ".Row"
	}
	all := checks(of, from)
	var out [][]string
	for _, c := range of.Cases {
		decoder := json.NewDecoder(bytes.NewReader(c.Value))
		decoder.UseNumber()
		var value map[string]any
		if err := decoder.Decode(&value); err != nil {
			t.Fatal(err)
		}
		if typeName == "Row" && slices.Contains(options, EmptyTextIsNone) {
			maps.DeleteFunc(value, func(field string, v any) bool { return of.Kinds[field] == ir.CheckText && v == "" })
		}
		reported := []string{}
		for _, check := range all {
			if check.Holds(func(field string) (any, bool) { v, there := value[field]; return v, there }) {
				continue
			}
			for _, field := range check.Under() {
				reported = append(reported, field+": "+check.Name)
			}
		}
		slices.Sort(reported)
		out = append(out, reported)
	}
	return out
}

// Compare fails t for each value whose errors differ from what Want says.
// got is the JSON of a map of type names to what its validator reported for
// each value, in the form of Want.
func Compare(t *testing.T, got []byte, options ...Option) {
	t.Helper()
	var reported map[string][][]string
	if err := json.Unmarshal(got, &reported); err != nil {
		t.Fatalf("the validators reported no JSON: %v\n%s", err, got)
	}
	cases := read(t).Cases
	for _, typeName := range []string{"Row", "Part"} {
		want := Want(t, typeName, options...)
		if len(reported[typeName]) != len(want) {
			t.Fatalf("%s: the validator judged %d values, want %d", typeName, len(reported[typeName]), len(want))
		}
		for i := range want {
			if !slices.Equal(reported[typeName][i], want[i]) {
				t.Errorf("%s, %s (%s):\n  reports %v\n  want    %v", typeName, cases[i].Say, cases[i].Value, reported[typeName][i], want[i])
			}
		}
	}
}
