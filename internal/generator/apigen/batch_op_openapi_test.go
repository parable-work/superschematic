package apigen_test

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestBatchOpInTheOpenAPIDocument: a batch (#819) is a route of its own with
// its ids, its input and a result a row, and an export (#820) states the
// lines of its stream: a row, and the two that end it.
func TestBatchOpInTheOpenAPIDocument(t *testing.T) {
	services := filepath.Join("..", "..", "loader", "tsreader", "testdata", "services")
	db, err := loader.LoadService(filepath.Join(services, "fixture-batch-op-db"))
	if err != nil {
		t.Fatal(err)
	}
	schema, err := loader.LoadService(filepath.Join(services, "fixture-batch-op-api"))
	if err != nil {
		t.Fatal(err)
	}
	table, err := sqlutil.IdempotencyTableOf(db)
	if err != nil {
		t.Fatal(err)
	}
	output, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: schema.Name, IdempotencyTable: table, Dependencies: map[string]*ir.Schema{db.Name: db}})
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal([]byte(output.OpenAPISpecRaw), &document); err != nil {
		t.Fatal(err)
	}
	at := func(path ...any) any {
		t.Helper()
		var value any = document
		for _, step := range path {
			switch step := step.(type) {
			case string:
				value = value.(map[string]any)[step]
			case int:
				value = value.([]any)[step]
			}
			if value == nil {
				t.Fatalf("the document has nothing at %v", path)
			}
		}
		return value
	}

	ids := at("components", "schemas", "UpdateTaskBatchInput", "properties", "ids").(map[string]any)
	if ids["type"] != "array" || ids["minItems"] != 1.0 || ids["maxItems"] != 4.0 {
		t.Errorf("a batch's ids are %v, want an array of 1 to 4", ids)
	}
	at("paths", "/api/tasks/batch-update-task", "post", "requestBody", "content", "application/json", "schema")
	at("paths", "/api/task/status/batch-transition", "post", "requestBody")

	export := []any{"paths", "/api/boards/{boardId}/tasks/export-tasks", "get"}
	line := append(export[:3:3], "responses", "200", "content", "application/x-ndjson", "schema", "anyOf")
	if got := at(append(line[:len(line):len(line)], 0)...); !reflect.DeepEqual(got, map[string]any{"$ref": "#/components/schemas/TaskView"}) {
		t.Errorf("an export's line is %v, want a TaskView", got)
	}
	at(append(line[:len(line):len(line)], 1, "properties", "$end", "properties", "rows")...)
	if got := at(append(line[:len(line):len(line)], 2, "properties", "$error", "$ref")...); got != "#/components/schemas/ProblemDetails" {
		t.Errorf("an export's error line holds %v, want a problem", got)
	}
	for _, parameter := range at(append(export[:3:3], "parameters")...).([]any) {
		if name := parameter.(map[string]any)["name"]; name == "cursor" || name == "limit" {
			t.Errorf("an export takes the page parameter %v", name)
		}
	}
}
