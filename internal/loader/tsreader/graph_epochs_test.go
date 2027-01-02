package tsreader

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestGraphEpochsReadAsTheCoresDocument reads the epoch steps of every
// upgrade vector the version-graph core runs as a @versionGraph literal
// evaluates to. What it accepts marshals to the vector's document, which a
// generated facade hands its engine, and what it refuses the core refuses.
func TestGraphEpochsReadAsTheCoresDocument(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "..", "..", "runtime", "versiongraph", "testdata", "vectors", "upgrade_*.json"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no upgrade vectors: %v", err)
	}
	refused := map[string]bool{}
	for _, file := range files {
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var vector struct {
			Input struct {
				Epochs any `json:"epochs"`
			} `json:"input"`
			Expect struct {
				Error json.RawMessage `json:"error"`
			} `json:"expect"`
		}
		if err := json.Unmarshal(text, &vector); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		name := strings.TrimSuffix(filepath.Base(file), ".json")
		steps, err := graphEpochs(vector.Input.Epochs)
		if err != nil {
			refused[name] = true
			if vector.Expect.Error == nil {
				t.Errorf("%s: refused, and the core accepts it: %v", name, err)
			}
			continue
		}
		if steps == nil {
			steps = []ir.GraphEpochStep{}
		}
		data, err := json.Marshal(steps)
		if err != nil {
			t.Fatal(err)
		}
		var again any
		if err := json.Unmarshal(data, &again); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(again, vector.Input.Epochs) {
			t.Errorf("%s: the steps marshal to %s, want %v", name, data, vector.Input.Epochs)
		}
	}
	for _, name := range []string{"upgrade_rejects_an_object_of_two_transforms", "upgrade_rejects_an_unknown_argument", "upgrade_rejects_an_unknown_transform"} {
		if !refused[name] {
			t.Errorf("%s: read, and the IR cannot hold it", name)
		}
	}
}

// TestGraphEpochsNamesWhatItRefuses: each shape the IR cannot hold is
// refused by the path of the member at fault.
func TestGraphEpochsNamesWhatItRefuses(t *testing.T) {
	for _, c := range []struct{ name, epochs, want string }{
		{"not a list", `{}`, `epochs must be a list of steps`},
		{"a step that is no object", `[2]`, `epochs[0] must be an object of epoch and kinds`},
		{"a step with no kinds", `[{"epoch": 1}]`, `epochs[0] has no kinds`},
		{"an unknown member of a step", `[{"epoch": 1, "kinds": {}, "note": "x"}]`, `epochs[0] has unknown key "note"`},
		{"an epoch that is no number", `[{"epoch": "1", "kinds": {}}]`, `epochs[0].epoch must be an integer literal`},
		{"a fractional epoch", `[{"epoch": 1.5, "kinds": {}}]`, `epochs[0].epoch must be an integer literal`},
		{"kinds that are no object", `[{"epoch": 1, "kinds": []}]`, `epochs[0].kinds must be an object of each kind's transforms`},
		{"transforms that are no list", `[{"epoch": 1, "kinds": {"step": {}}}]`, `epochs[0].kinds.step must be a list of transforms`},
		{"a transform that is no object", `[{"epoch": 1, "kinds": {"step": ["drop"]}}]`, `epochs[0].kinds.step[0] must be an object of one member: rename, drop, fill or map`},
		{"an empty transform", `[{"epoch": 1, "kinds": {"step": [{}]}}]`, `epochs[0].kinds.step[0] must be an object of one member: rename, drop, fill or map`},
		{"an unknown transform", `[{"epoch": 1, "kinds": {"step": [{"split": {}}]}}]`, `epochs[0].kinds.step[0] has unknown key "split"; a transform is rename, drop, fill or map`},
		{"arguments that are no object", `[{"epoch": 1, "kinds": {"step": [{"drop": "draft"}]}}]`, `epochs[0].kinds.step[0].drop must be an object of column`},
		{"a missing argument", `[{"epoch": 1, "kinds": {"step": [{"rename": {"from": "text"}}]}}]`, `epochs[0].kinds.step[0].rename has no to`},
		{"an unknown argument", `[{"epoch": 1, "kinds": {"step": [{"drop": {"column": "a", "when": "b"}}]}}]`, `epochs[0].kinds.step[0].drop has unknown key "when"`},
		{"a column that is no string", `[{"epoch": 1, "kinds": {"step": [{"fill": {"column": 2, "value": 1}}]}}]`, `epochs[0].kinds.step[0].fill.column must name a column as a string literal`},
		{"values that are no list", `[{"epoch": 1, "kinds": {"step": [{"drop": {"column": "a"}}, {"map": {"column": "b", "values": {}}}]}}]`, `epochs[0].kinds.step[1].map.values must be a list of [old, new] pairs`},
		{"a pair that is no list", `[{"epoch": 1, "kinds": {"step": [{"map": {"column": "b", "values": ["a"]}}]}}]`, `epochs[0].kinds.step[0].map.values[0] must be an [old, new] pair`},
	} {
		t.Run(c.name, func(t *testing.T) {
			var value any
			if err := json.Unmarshal([]byte(c.epochs), &value); err != nil {
				t.Fatal(err)
			}
			if steps, err := graphEpochs(value); err == nil || err.Error() != c.want {
				t.Fatalf("graphEpochs = %+v, %v; want the error %q", steps, err, c.want)
			}
		})
	}
	if steps, err := graphEpochs([]any{}); err != nil || steps != nil {
		t.Errorf("an empty list reads as %v, %v; want no steps", steps, err)
	}
}
