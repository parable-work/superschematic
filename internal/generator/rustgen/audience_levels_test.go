package rustgen

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// TestAnAudiencesParentAndLevelsAreItsTables: the definition of a table
// whose @audience lists levels (#1324) carries each level's column, who may
// share a row, and the parent it inherits from; one with no levels that
// inherits carries the parent alone, and one with neither its columns alone.
func TestAnAudiencesParentAndLevelsAreItsTables(t *testing.T) {
	models := map[string]*ormAudience{}
	for _, service := range []string{"fixture-audience-levels-db", "fixture-access-db"} {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, service), loader.WithRegistry(registry.New(naming.Default())))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		tables, err := sqlutil.TablesOf(schema, nil)
		if err != nil {
			t.Fatalf("model %s: %v", service, err)
		}
		for _, table := range tables {
			if table.Audience != nil {
				models[service+"."+table.Type] = ormAudienceOf(table.Audience)
			}
		}
	}
	for name, want := range map[string]string{
		"fixture-audience-levels-db.Document": `{
			"effective": "document.effective_audience",
			"agents": "document.effective_agents",
			"parent": {"member": "folderId", "type": "Folder"},
			"levels": [
				{"level": "read", "effective": "document.effective_audience"},
				{"level": "comment", "effective": "document.effective_comment"},
				{"level": "edit", "effective": "document.effective_edit"}
			],
			"sharing": {
				"owner": "document.created_by",
				"permission": "library.share",
				"members": ["audience", "audienceEveryone", "audienceNamed", "audienceComment", "audienceEdit"]
			}
		}`,
		"fixture-audience-levels-db.Sheet": `{
			"effective": "sheet.effective_audience",
			"agents": "sheet.effective_agents",
			"levels": [
				{"level": "read", "effective": "sheet.effective_audience"},
				{"level": "edit", "effective": "sheet.effective_edit"}
			],
			"sharing": {
				"owner": "sheet.\"owner\"",
				"members": ["audience", "audienceEveryone", "audienceNamed", "audienceEdit", "owner"]
			}
		}`,
		"fixture-access-db.Document": `{
			"effective": "document.effective_audience",
			"agents": "document.effective_agents",
			"parent": {"member": "folderId", "type": "Folder"}
		}`,
		"fixture-access-db.Folder": `{
			"effective": "folder.effective_audience",
			"agents": "folder.effective_agents"
		}`,
	} {
		if models[name] == nil {
			t.Errorf("%s has no audience", name)
			continue
		}
		text, err := json.Marshal(models[name])
		if err != nil {
			t.Fatal(err)
		}
		var got, expected any
		if err := json.Unmarshal(text, &got); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(want), &expected); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, expected) {
			t.Errorf("%s's audience is %s, want %s", name, text, want)
		}
	}
	if ormAudienceOf(nil) != nil {
		t.Error("a table with no @audience has one")
	}
}
