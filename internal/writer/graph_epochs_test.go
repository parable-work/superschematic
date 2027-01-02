package writer

import (
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// graphEpochsSource is a version graph whose declaration sets epoch steps
// of every transform, with values of every JSON kind, and receipts.
const graphEpochsSource = `import { Identity } from "superscalar";
import type { Nullable } from "@superschematic/schema";
import { graphMember, key, Relation, versioned, versionGraph } from "@superschematic/db";

@versionGraph({
  schemaEpoch: 3,
  epochs: [
    {
      epoch: 1,
      kinds: {
        cook_step: [
          { rename: { from: "text", to: "instruction" } },
          { drop: { column: "draft" } },
          { fill: { column: "servings", value: 4 } },
        ],
      },
    },
    {
      epoch: 3,
      kinds: {
        cook_step: [
          { map: { column: "instruction", values: [["mix", "stir \"well\""], [null, "rest"]] } },
          { fill: { column: "timing", value: { "rest-time": [1.5, true, null], bake: -2 } } },
        ],
      },
    },
  ],
  receipts: { table: "ReleaseReceipt", recordRefusals: true, signingKeyEnv: "RECEIPT_KEY" },
})
export abstract class Recipe {
  @key
  id: Identity.UUID;
}

@versionGraph({ receipts: { table: "ReleaseReceipt" } })
export abstract class Menu {
  @key
  id: Identity.UUID;
}

@versioned
@graphMember({ graph: Recipe })
export abstract class CookStep {
  @key
  id: Identity.UUID;
  recipe: Relation<Recipe>;
  instruction: string;
  servings: Nullable<number>;
  timing: Nullable<string>;
}

@versioned
@graphMember({ graph: Menu })
export abstract class Course {
  @key
  id: Identity.UUID;
  menu: Relation<Menu>;
}

export abstract class ReleaseReceipt {
  @key
  id: Identity.UUID;
}
`

// TestTSWriterRoundTripsGraphEpochsAndReceipts: the TypeScript writer
// writes a @versionGraph's epoch steps and receipts, and they read back as
// they were.
func TestTSWriterRoundTripsGraphEpochsAndReceipts(t *testing.T) {
	schema := loadSources(t, "fixture-epochs-db", ir.SchemaKindDB, map[string]string{"recipe.schema.ts": graphEpochsSource})
	if graph := schema.Types["Recipe"].VersionGraph; len(graph.Epochs) != 2 || graph.Receipts == nil {
		t.Fatalf("precondition: the loaded graph has epochs %v and receipts %v", graph.Epochs, graph.Receipts)
	}
	source := writtenSource(t, schema, FormatTS)
	for _, want := range []string{
		`schemaEpoch: 3, epochs: [{ epoch: 1, kinds: { cook_step: [{ rename: { from: "text", to: "instruction" } }, { drop: { column: "draft" } }, { fill: { column: "servings", value: 4 } }] } }, ` +
			`{ epoch: 3, kinds: { cook_step: [{ map: { column: "instruction", values: [["mix", "stir \"well\""], [null, "rest"]] } }, { fill: { column: "timing", value: { bake: -2, "rest-time": [1.5, true, null] } } }] } }], ` +
			`receipts: { table: "ReleaseReceipt", recordRefusals: true, signingKeyEnv: "RECEIPT_KEY" } })`,
		`@versionGraph({ receipts: { table: "ReleaseReceipt" } })`,
	} {
		if !strings.Contains(source, want) {
			t.Errorf("written TypeScript lacks %s:\n%s", want, source)
		}
	}
	want := normalizeIR(t, schema)
	if got := normalizeIR(t, writeAndReload(t, schema, FormatTS)); got != want {
		t.Errorf("IR mismatch after a TypeScript round trip\nwant:\n%s\ngot:\n%s", want, got)
	}
}

// TestDataWritersRoundTripGraphEpochs: the JSON and YAML forms hold a
// graph's epoch steps, each value as it was written.
func TestDataWritersRoundTripGraphEpochs(t *testing.T) {
	source, _, _ := strings.Cut(graphEpochsSource, "export abstract class ReleaseReceipt")
	for _, receipts := range []string{
		`  receipts: { table: "ReleaseReceipt", recordRefusals: true, signingKeyEnv: "RECEIPT_KEY" },`,
		`{ receipts: { table: "ReleaseReceipt" } }`,
	} {
		source = strings.Replace(source, receipts, "", 1)
	}
	schema := loadSources(t, "fixture-epochs-db", ir.SchemaKindDB, map[string]string{"recipe.schema.ts": source})
	want := normalizeIR(t, schema)
	for _, format := range []Format{FormatJSON, FormatYAML} {
		if got := normalizeIR(t, writeAndReload(t, schema, format)); got != want {
			t.Errorf("IR mismatch after a %s round trip\nwant:\n%s\ngot:\n%s", format, want, got)
		}
	}
}
