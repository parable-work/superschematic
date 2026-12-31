package apigen_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/checktest"
	"github.com/parable-work/superschematic/loader"
)

// TestOpenAPIListsAPartOfAnEnum: a value that may hold a part of its enum
// lists that part, wherever it stands, and one that may hold any member
// refers to the enum.
func TestOpenAPIListsAPartOfAnEnum(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, checktest.PartFixture))
	if err != nil {
		t.Fatal(err)
	}
	output, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: checktest.PartFixture})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := apigen.WriteAPI(output, dir); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "openapi.json"))
	if err != nil {
		t.Fatal(err)
	}
	type property struct {
		Ref      string `json:"$ref"`
		Enum     []any  `json:"enum"`
		Nullable bool   `json:"nullable"`
	}
	type object struct {
		Properties map[string]property `json:"properties"`
	}
	var document struct {
		Paths map[string]map[string]struct {
			Parameters []struct {
				Name, In string
				Schema   property
			}
			RequestBody struct {
				Content map[string]struct{ Schema object }
			}
		}
		Components struct{ Schemas map[string]object }
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	add := func(at string, p property) {
		if p.Ref != "" || p.Enum != nil {
			got[at] = fmt.Sprintf("%s%v %t", p.Ref, p.Enum, p.Nullable)
		}
	}
	for path, methods := range document.Paths {
		for method, operation := range methods {
			for _, parameter := range operation.Parameters {
				add(method+" "+path+" "+parameter.In+" "+parameter.Name, parameter.Schema)
			}
			for name, p := range operation.RequestBody.Content["application/json"].Schema.Properties {
				add(method+" "+path+" body "+name, p)
			}
		}
	}
	for _, name := range []string{"NoticeInput", "NoticeView"} {
		for field, p := range document.Components.Schemas[name].Properties {
			add(name+" "+field, p)
		}
	}
	want := map[string]string{
		"post /api/notices/tell body channel":        "[email push] false",
		"post /api/notices/tell body again":          "[push <nil>] true",
		"get /api/notices/by/{channel} path channel": "[email push] false",
		"get /api/notices/by/{channel} query must":   "[push email] false",
		"get /api/notices/by/{channel} query again":  "[push] false",
		"get /api/notices/last query channel":        "[email push] false",
		"get /api/notices/last query again":          "[push] false",
		"NoticeInput channel":                        "[email push] false",
		"NoticeInput again":                          "[push <nil>] true",
		"NoticeView again":                           "[push <nil>] true",
		"NoticeView channel":                         "#/components/schemas/Channel[] false",
	}
	for at, says := range want {
		if got[at] != says {
			t.Errorf("%s says %q, want %q", at, got[at], says)
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d values of the enum, want %d: %v", len(got), len(want), got)
	}
}
