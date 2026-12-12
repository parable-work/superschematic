package loader

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNamesAreIdentifiers: a name a schema declares, which the generators
// write as an identifier of every target language, is refused when it is
// no identifier, whatever form the schema is written in (#1223): the
// TypeScript reader takes a quoted field or enum member name, and the JSON
// and YAML forms take any string, so verify holds them all. The names
// @table and @column give are held to the SQL identifier form in the data
// forms too, as the TypeScript reader holds a decorator's argument, and a
// DB schema's enum wire value holds no NUL, which no PostgreSQL text holds.
func TestNamesAreIdentifiers(t *testing.T) {
	t.Run("typescript", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.CopyFS(dir, os.DirFS(filepath.FromSlash("../internal/loader/tsreader/testdata/services/fixture-db"))); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "tsconfig.json"), []byte(viewTSConfig(t)), 0o644); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "src", "tenant.schema.ts")
		source, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		edited := strings.Replace(string(source), "  Suspended = \"suspended\"\n", "  \"Sus\\\"pended\" = \"suspended\"\n", 1)
		edited = strings.Replace(edited, "  deletedBy: Nullable<Identity.UUID>;\n", "  deletedBy: Nullable<Identity.UUID>;\n  \"we\\\"ird\": Nullable<string>;\n  \"two words\": Nullable<string>;\n", 1)
		if edited == string(source) {
			t.Fatal("the fixture's tenant.schema.ts no longer reads as the test expects")
		}
		if err := os.WriteFile(path, []byte(edited), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err = LoadService(dir)
		for _, want := range []string{
			`type TenantUser: field "we\"ird": a name is ASCII letters, digits and underscores`,
			`type TenantUser: field "two words": a name is`,
			`enum TenantStatus: member "Sus\"pended": a name is`,
		} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("LoadService = %v, want it to say %q", err, want)
			}
		}
	})

	base, err := os.ReadFile(filepath.Join("testdata", "services", "fixture-db-json", "src", "tenant.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	config, err := os.ReadFile(filepath.Join("testdata", "services", "fixture-db-json", "schema.config.json"))
	if err != nil {
		t.Fatal(err)
	}
	types := func(doc map[string]any) map[string]any { return doc["types"].(map[string]any) }
	lastField := func(doc map[string]any, typ string) map[string]any {
		fields := types(doc)[typ].(map[string]any)["fields"].([]any)
		return fields[len(fields)-1].(map[string]any)
	}
	for _, tc := range []struct {
		name string
		edit func(doc map[string]any)
		want string
	}{
		{"a type", func(doc map[string]any) {
			types(doc)["We\"ird"] = map[string]any{"name": "We\"ird", "role": "DBTable", "fields": []any{
				map[string]any{"name": "id", "typeRef": map[string]any{"name": "Identity.UUID"}, "required": true, "key": true},
			}}
		}, `type "We\"ird": a name is`},
		{"a field", func(doc map[string]any) { lastField(doc, "TenantUser")["name"] = "deleted By" }, `type TenantUser: field "deleted By": a name is`},
		{"an enum", func(doc map[string]any) {
			doc["enums"].(map[string]any)["Ba-d"] = map[string]any{"name": "Ba-d", "values": []any{map[string]any{"name": "A", "serializedAs": "a"}}}
		}, `enum "Ba-d": a name is`},
		{"an enum member", func(doc map[string]any) {
			doc["enums"].(map[string]any)["TenantStatus"].(map[string]any)["values"].([]any)[1].(map[string]any)["name"] = "1st"
		}, `enum TenantStatus: member "1st": a name is`},
		{"a wire value with a NUL", func(doc map[string]any) {
			doc["enums"].(map[string]any)["TenantStatus"].(map[string]any)["values"].([]any)[1].(map[string]any)["serializedAs"] = "sus\x00pended"
		}, `enum TenantStatus: member Suspended's wire value "sus\x00pended" holds a NUL, which no PostgreSQL text holds`},
		{"a table name", func(doc map[string]any) { types(doc)["TenantUser"].(map[string]any)["sqlName"] = "tenant`users" },
			"TenantUser: @table(\"tenant`users\"): a name is letters, digits and underscores"},
		{"a column name", func(doc map[string]any) { lastField(doc, "TenantUser")["sqlName"] = `deleted"by` },
			`TenantUser.deletedBy: @column("deleted\"by"): a name is letters, digits and underscores`},
	} {
		t.Run("json "+tc.name, func(t *testing.T) {
			var doc map[string]any
			if err := json.Unmarshal(base, &doc); err != nil {
				t.Fatal(err)
			}
			tc.edit(doc)
			out, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			dir := writeService(t, map[string]string{"schema.config.json": string(config), "src/tenant.schema.json": string(out)})
			if _, err := LoadService(dir); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("LoadService = %v, want it to say %q", err, tc.want)
			}
		})
	}
}
