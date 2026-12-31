package toolsutil_test

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/toolsutil"
	"github.com/parable-work/superschematic/loader"
)

// TestRichTypeSchemasSayWhatADocumentIs: a RichText field (#1348) is an
// object in the OpenAPI document and in a tool's arguments, whose
// description says how a document is written, whose top blocks are listed,
// and whose nesting stops after them.
func TestRichTypeSchemasSayWhatADocumentIs(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join("..", "apigen", "testdata", "services", "rich-type-api"))
	if err != nil {
		t.Fatal(err)
	}
	output, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: "rich-type-api"})
	if err != nil {
		t.Fatal(err)
	}
	type property struct {
		Type        any    `json:"type"`
		Nullable    bool   `json:"nullable"`
		Description string `json:"description"`
		Keyword     any    `json:"x-rich-text"`
		Properties  struct {
			Content struct {
				Items struct {
					Properties struct {
						Type struct{ Enum []string }
					}
				}
			}
		}
	}
	check := func(where string, body property) {
		t.Helper()
		if !strings.HasPrefix(body.Description, "What the memo says. A rich text document") {
			t.Errorf("%s: the description is %q", where, body.Description)
		}
		blocks := body.Properties.Content.Items.Properties.Type.Enum
		if !strings.HasPrefix(strings.Join(blocks, ","), "paragraph,heading,") || !slices.Contains(blocks, "table") || !slices.Contains(blocks, "columns") {
			t.Errorf("%s: the top blocks are %s", where, blocks)
		}
		for _, part := range []string{"listItem", "taskItem", "column", "tableColumn", "tableRow", "tableCell"} {
			if slices.Contains(blocks, part) {
				t.Errorf("%s: %s is among the top blocks, and stands only in its own parent", where, part)
			}
			if !strings.Contains(body.Description, part) {
				t.Errorf("%s: the description does not name %s: %s", where, part, body.Description)
			}
		}
	}

	var openapi struct {
		Components struct {
			Schemas map[string]struct{ Properties map[string]property }
		}
	}
	if err := json.Unmarshal([]byte(output.OpenAPISpecRaw), &openapi); err != nil {
		t.Fatal(err)
	}
	memo := openapi.Components.Schemas["Memo"].Properties
	check("OpenAPI", memo["body"])
	if memo["body"].Type != "object" || memo["body"].Nullable || memo["body"].Keyword == nil || !memo["summary"].Nullable {
		t.Errorf("OpenAPI: body %+v, summary nullable %t", memo["body"], memo["summary"].Nullable)
	}

	fields := map[string]property{}
	for _, field := range output.TypeFields["Memo"] {
		text, err := json.Marshal(toolsutil.FieldToJSONSchemaProperty(field, nil, output.TypeFields, nil, nil, nil))
		if err != nil {
			t.Fatal(err)
		}
		var p property
		if err := json.Unmarshal(text, &p); err != nil {
			t.Fatal(err)
		}
		fields[field.Name] = p
	}
	check("tool", fields["body"])
	if fields["body"].Type != "object" {
		t.Errorf("tool: body's type is %v", fields["body"].Type)
	}
	if types, ok := fields["summary"].Type.([]any); !ok || len(types) != 2 {
		t.Errorf("tool: summary's type is %v, want object or null", fields["summary"].Type)
	}
}
