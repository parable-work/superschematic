package writer

import (
	"testing"

	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// TestDDLRoundTrips: fixture-ddl-db's @index options, its @rawSql pieces,
// multi-line SQL among them, and its SET NULL relations are written to
// TypeScript, JSON and YAML and read back to the same IR (D83).
func TestDDLRoundTrips(t *testing.T) {
	schema, err := loader.LoadService(tsFixtures + "/fixture-ddl-db")
	if err != nil {
		t.Fatalf("loading fixture: %v", err)
	}
	want := normalizeIR(t, schema)
	for _, target := range []Format{FormatTS, FormatJSON, FormatYAML} {
		t.Run(string(target), func(t *testing.T) {
			written := schema
			if target == FormatTS {
				written = writableAsTS(t, schema)
			}
			if got := normalizeIR(t, writeAndReload(t, written, target)); got != want {
				t.Errorf("IR mismatch after TS -> %s round trip\nwant:\n%s\ngot:\n%s", target, want, got)
			}
		})
	}
}

// TestVectorsRoundTrip: fixture-vectors-db's digit and dimension rules,
// vector indexes and @halfvec vectors (#662) are written to TypeScript,
// JSON and YAML and read back to the same IR.
func TestVectorsRoundTrip(t *testing.T) {
	schema, err := loader.LoadService(tsFixtures + "/fixture-vectors-db")
	if err != nil {
		t.Fatalf("loading fixture: %v", err)
	}
	halfvecs := 0
	for _, fd := range schema.Types["Summary"].Fields {
		if fd.Halfvec {
			halfvecs++
		}
	}
	if halfvecs != 2 {
		t.Fatalf("Summary has %d @halfvec fields, want 2", halfvecs)
	}
	want := normalizeIR(t, schema)
	for _, target := range []Format{FormatTS, FormatJSON, FormatYAML} {
		t.Run(string(target), func(t *testing.T) {
			written := schema
			if target == FormatTS {
				written = writableAsTS(t, schema)
			}
			if got := normalizeIR(t, writeAndReload(t, written, target)); got != want {
				t.Errorf("IR mismatch after TS -> %s round trip\nwant:\n%s\ngot:\n%s", target, want, got)
			}
		})
	}
}

// TestRawSQLReadsAndSetDefaultRoundTrip: @rawSql reads and
// Default<Relation<T, { onDelete: "SET DEFAULT" }>, V> round-trip through
// TS, JSON and YAML to the same IR (D83).
func TestRawSQLReadsAndSetDefaultRoundTrip(t *testing.T) {
	schema, err := loader.LoadService(tsFixtures + "/fixture-ddl-db")
	if err != nil {
		t.Fatalf("loading fixture: %v", err)
	}
	defID := "00000000-0000-4000-8000-000000000001"
	li := schema.Types["LineItem"]
	li.Fields = append(li.Fields, &ir.FieldDef{
		Name:     "fallbackCategory",
		TypeRef:  ir.TypeRef{Name: "Category"},
		Required: true,
		Default:  &defID,
		Relation: &ir.RelationDef{Type: "Category", OnDelete: "SET DEFAULT"},
	})
	li.RawSQL[0].Reads = []string{"line_item.amount_cents", "line_item.category_id"}
	want := normalizeIR(t, schema)
	for _, target := range []Format{FormatTS, FormatJSON, FormatYAML} {
		t.Run(string(target), func(t *testing.T) {
			written := schema
			if target == FormatTS {
				written = writableAsTS(t, schema)
			}
			if got := normalizeIR(t, writeAndReload(t, written, target)); got != want {
				t.Errorf("IR mismatch after -> %s round trip\nwant:\n%s\ngot:\n%s", target, want, got)
			}
		})
	}
}
