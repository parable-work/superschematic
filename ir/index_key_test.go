package ir

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// Every form of a key reads back from JSON and YAML as it was written.
func TestIndexKeyForms(t *testing.T) {
	for written, want := range map[string]IndexKey{
		`"title"`:  {Field: "title"},
		`"-title"`: {Field: "title", Desc: true},
		`{"fields":["title"],"expression":"lower(title)"}`:                               {Fields: []string{"title"}, Expression: "lower(title)"},
		`{"fields":[],"expression":"TRUE"}`:                                              {Fields: []string{}, Expression: "TRUE"},
		`{"fields":["a","b"],"expression":"a || '<' || b","ops":"text_ops","desc":true}`: {Fields: []string{"a", "b"}, Expression: "a || '<' || b", Ops: "text_ops", Desc: true},
	} {
		var key IndexKey
		if err := json.Unmarshal([]byte(written), &key); err != nil || !reflect.DeepEqual(key, want) {
			t.Errorf("%s read as %+v, %v", written, key, err)
		}
		if again, err := json.Marshal(key); err != nil || string(again) != strings.ReplaceAll(written, "<", `\u003c`) {
			t.Errorf("%s written again as %s, %v", written, again, err)
		}
		text, err := yaml.Marshal(key)
		if err != nil {
			t.Fatal(err)
		}
		var fromYAML IndexKey
		if err := yaml.Unmarshal(text, &fromYAML); err != nil || !reflect.DeepEqual(fromYAML, want) {
			t.Errorf("%s read as %+v from YAML, %v:\n%s", written, fromYAML, err, text)
		}
	}
}

func TestIndexKeyRefusals(t *testing.T) {
	for written, want := range map[string]string{
		`3`:                                                  "is the name of a field",
		`{"expression": "lower(title)"}`:                     "names the fields that it reads",
		`{"fields": ["title"]}`:                              "names its expression",
		`{"fields": "title", "expression": "x"}`:             "fields is a list",
		`{"fields": [1], "expression": "x"}`:                 "fields is a list",
		`{"fields": [], "expression": " "}`:                  "not empty",
		`{"fields": [], "expression": "x", "ops": ""}`:       "ops is the name of an operator class",
		`{"fields": [], "expression": "x", "desc": "yes"}`:   "desc is true or false",
		`{"fields": [], "expression": "x", "nulls": "last"}`: `no member "nulls"`,
	} {
		var key IndexKey
		if err := json.Unmarshal([]byte(written), &key); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", written, err, want)
		}
	}
}

// What an index reads, and whether its keys are fields.
func TestIndexKeysOfAnIndex(t *testing.T) {
	plain := IndexDef{Keys: IndexKeys("space", "-editedAt")}
	if fields, all := plain.FieldKeys(); !all || !reflect.DeepEqual(fields, []string{"space", "editedAt"}) || !plain.OverFields("space", "editedAt") || plain.OverFields("editedAt", "space") {
		t.Errorf("the fields of %s are %v, %t", plain.KeyLabel(), fields, all)
	}
	mixed := IndexDef{Keys: []IndexKey{{Field: "space"}, {Fields: []string{"title", "space"}, Expression: "lower(title) || space", Desc: true}}}
	if fields, all := mixed.FieldKeys(); all || fields != nil || mixed.OverFields("space") {
		t.Errorf("%s has an expression, and its fields are %v, %t", mixed.KeyLabel(), fields, all)
	}
	if got := mixed.Reads(); !reflect.DeepEqual(got, []string{"space", "title"}) {
		t.Errorf("%s reads %v", mixed.KeyLabel(), got)
	}
	if got, want := mixed.KeyLabel(), `["space", { fields: ["title", "space"], expression: "lower(title) || space", desc: true }]`; got != want {
		t.Errorf("the keys are written %s, want %s", got, want)
	}
}
