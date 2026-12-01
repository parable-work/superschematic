package writer

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// TestTableCreateBehaviorsRoundTrip verifies that a create @tableOperation's
// expanded behaviors member, input types, and narrowed enums (#729) are
// stripped when writing TS, JSON, and YAML and re-expand to the exact same IR
// when loaded back over the database.
func TestTableCreateBehaviorsRoundTrip(t *testing.T) {
	root := t.TempDir()
	apiDir := filepath.Join(root, "filings-api")
	writeJSON := func(path string, v any) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		data, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	db, err := loader.LoadService(tsFixtures + "/fixture-recurrence-db")
	if err != nil {
		t.Fatalf("load fixture-recurrence-db: %v", err)
	}
	writeJSON(filepath.Join(apiDir, "schema.config.json"), map[string]any{
		"name":         "filings-api",
		"kind":         "API",
		"dependencies": []any{map[string]any{"name": "fixture-recurrence-db", "kind": "DB"}},
		"outputs":      map[string]any{},
	})
	tsSrc := `import { Filing } from "@schemas/fixture-recurrence-db";
import { Authenticated, HttpMethod, rest, source, tableOperation } from "@superschematic/api";
import { Identity } from "superscalar";

@source(Filing)
export abstract class FilingView {
  id: Identity.UUID;
  title: string;
}

@source(Filing)
export abstract class CreateFilingInput {
  title: string;
}

export class Filings extends Authenticated {
  @rest(HttpMethod.POST, "filings")
  @tableOperation()
  createFiling(input: CreateFilingInput): FilingView {
    throw new Error("schema declaration only");
  }
}
`
	if err := os.MkdirAll(filepath.Join(apiDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "src", "filings.schema.ts"), []byte(tsSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	writeTSProject(t, apiDir, &ir.Schema{
		Name:    "filings-api",
		Kind:    ir.SchemaKindAPI,
		Imports: []ir.Import{{Package: "@schemas/fixture-recurrence-db", Types: []string{"Filing"}}},
		Dependencies: []ir.ServiceRef{
			{Name: "fixture-recurrence-db", Kind: ir.SchemaKindDB},
		},
	})

	schema, err := loader.LoadService(apiDir, loader.WithDependencyLoader(func(name string) (*ir.Schema, error) {
		if name != db.Name {
			return nil, fmt.Errorf("no service %s", name)
		}
		return db, nil
	}))
	if err != nil {
		t.Fatalf("load api: %v", err)
	}
	withLineage := withSourceLineageImports(schema)

	for _, format := range []Format{FormatTS, FormatJSON, FormatYAML} {
		t.Run(string(format), func(t *testing.T) {
			dir := t.TempDir()
			if _, err := WriteService(withLineage, format, dir); err != nil {
				t.Fatalf("WriteService: %v", err)
			}
			cfg := fmt.Sprintf(`{"name": %q, "kind": "API", "dependencies": [{"name": "fixture-recurrence-db", "kind": "DB"}], "outputs": {}}`+"\n", schema.Name)
			if err := os.WriteFile(filepath.Join(dir, "schema.config.json"), []byte(cfg), 0o644); err != nil {
				t.Fatal(err)
			}
			if format == FormatTS {
				writeTSProject(t, dir, withLineage)
			}
			source := writtenSource(t, withLineage, format)
			for _, expanded := range []string{
				"FilingCreateBehaviors",
				"FilingRecurrenceCreateParams",
				"FilingRecurrenceAnchor",
			} {
				if strings.Contains(source, expanded) {
					t.Errorf("written %s carries expanded %s:\n%s", format, expanded, source)
				}
			}
			reloaded, err := loader.LoadService(dir, loader.WithDependencyLoader(func(name string) (*ir.Schema, error) {
				if name != db.Name {
					return nil, fmt.Errorf("no service %s", name)
				}
				return db, nil
			}))
			if err != nil {
				dumpService(t, dir)
				t.Fatalf("reloading %s output: %v", format, err)
			}
			wantSchema := withLineage
			if format == FormatTS {
				wantSchema = schema
			}
			if got, want := normalizeIR(t, reloaded), normalizeIR(t, wantSchema); got != want {
				t.Errorf("IR mismatch after writing %s\nwant:\n%s\ngot:\n%s", format, want, got)
			}
		})
	}
}
