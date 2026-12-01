package tsreader

import (
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestRelationOnDeleteParses: the loader reads the optional onDelete config from
// a Relation<T, { onDelete: ... }> field into RelationDef.OnDelete, and leaves a
// bare Relation<T> empty (the generator defaults empty to CASCADE).
func TestRelationOnDeleteParses(t *testing.T) {
	schema, _, err := LoadService(filepath.Join("testdata", "services", "fixture-relation-ondelete"))
	if err != nil {
		t.Fatalf("LoadService: %v", err)
	}
	child := schema.Types["Child"]
	if child == nil {
		t.Fatal("Child not loaded")
	}
	want := map[string]string{
		"parentBare":               "",
		"parentRestrict":           "RESTRICT",
		"parentNoAction":           "NO ACTION",
		"parentSetNull":            "SET NULL",
		"parentSetDefault":         "SET DEFAULT",
		"parentSetDefaultNullable": "SET DEFAULT",
	}
	seen := map[string]bool{}
	for _, fd := range child.Fields {
		exp, ok := want[fd.Name]
		if !ok {
			continue
		}
		seen[fd.Name] = true
		if fd.Relation == nil {
			t.Fatalf("field %q: expected a Relation, got nil", fd.Name)
		}
		if fd.Relation.OnDelete != exp {
			t.Errorf("field %q: OnDelete = %q, want %q", fd.Name, fd.Relation.OnDelete, exp)
		}
		if fd.Name == "parentSetDefault" {
			if fd.Default == nil || *fd.Default != "00000000-0000-4000-8000-000000000001" {
				t.Errorf("field %q: Default = %v, want UUID literal", fd.Name, fd.Default)
			}
			if !fd.Required {
				t.Errorf("field %q: expected Required = true", fd.Name)
			}
		}
	}
	for name := range want {
		if !seen[name] {
			t.Errorf("field %q not found on Child", name)
		}
	}
}

// TestRelationOnDeleteInvalidValueFails: 'BOGUS' is outside the OnDeleteAction
// union, so TS rejects the constraint before the walk and the error names the
// bad value. Asserting on the value (not just errors.As) means a fixture with an
// unrelated typo cannot pass this test.
func TestRelationOnDeleteInvalidValueFails(t *testing.T) {
	_, _, err := LoadService(filepath.Join("testdata", "services", "broken-relation-ondelete"))
	if err == nil {
		t.Fatal("expected schema error for invalid onDelete value")
	}
	var list SchemaErrorList
	if !errors.As(err, &list) {
		t.Fatalf("expected SchemaErrorList, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "BOGUS") {
		t.Errorf("error must name the bad value BOGUS; got: %s", err.Error())
	}
}

// TestRelationOnDeleteSetNullNeedsNullable: SET NULL writes null into the
// foreign key column, so on a required relation, whose column is NOT NULL,
// the loader refuses it and names the nullable form (D83).
func TestRelationOnDeleteSetNullNeedsNullable(t *testing.T) {
	_, _, err := LoadService(filepath.Join("testdata", "services", "broken-relation-ondelete-set-null"))
	if err == nil {
		t.Fatal("expected schema error for SET NULL on a required relation")
	}
	want := `Child.parent relation onDelete "SET NULL" needs a nullable relation: declare it Nullable<Relation<Parent, { onDelete: "SET NULL" }>>, or pick CASCADE, RESTRICT or NO ACTION`
	if !strings.Contains(err.Error(), want) {
		t.Errorf("error must name the fix %q; got: %s", want, err.Error())
	}
}

// TestRelationOnDeleteUnknownKeyFails: a typo key ('onDlete') is not caught by
// TS excess-property checking in type-argument position, so it reaches the walk;
// the Go relationConfigFromTypeNode default branch is the sole guard. This
// message is Go-generated and fully under our control, so assert both the phrase
// and the key -- proving the Go unknown-key branch actually fired.
func TestRelationOnDeleteUnknownKeyFails(t *testing.T) {
	_, _, err := LoadService(filepath.Join("testdata", "services", "broken-relation-ondelete-unknownkey"))
	if err == nil {
		t.Fatal("expected schema error for unknown onDelete config key")
	}
	var list SchemaErrorList
	if !errors.As(err, &list) {
		t.Fatalf("expected SchemaErrorList, got %T: %v", err, err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "unsupported Relation config key") || !strings.Contains(msg, "onDlete") {
		t.Errorf("error must name the unsupported key onDlete; got: %s", msg)
	}
}

// TestRelationOnDeleteSetDefaultNeedsDefault: SET DEFAULT on a required
// relation without Default<...> fails validation with an actionable message.
func TestRelationOnDeleteSetDefaultNeedsDefault(t *testing.T) {
	dir := decoratorTestService(t, "DB", map[string]string{
		"src/test.schema.ts": `
import { Identity } from "superscalar";
import { AutoGenerate, Relation, key } from "@superschematic/db";

export abstract class Parent {
  @key
  id: AutoGenerate<Identity.UUID>;
}

export abstract class Child {
  @key
  id: AutoGenerate<Identity.UUID>;
  parent: Relation<Parent, { onDelete: "SET DEFAULT" }>;
}
`,
	})
	_, _, err := LoadService(dir)
	if err == nil {
		t.Fatal("expected schema error for required SET DEFAULT without Default")
	}
	want := `Child.parent relation onDelete "SET DEFAULT" needs a default on a required relation`
	if !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}
}

// TestRawSQLReadsParses: @rawSql accepts the optional reads list and loads
// it onto RawSQLDef.Reads.
func TestRawSQLReadsParses(t *testing.T) {
	dir := decoratorTestService(t, "DB", map[string]string{
		"src/test.schema.ts": `
import { Identity } from "superscalar";
import { AutoGenerate, key, rawSql } from "@superschematic/db";

@rawSql({
  id: "item_summary",
  up: "CREATE OR REPLACE VIEW item_summary AS SELECT id FROM item",
  down: "DROP VIEW IF EXISTS item_summary",
  reads: ["item.id"],
})
export abstract class Item {
  @key
  id: AutoGenerate<Identity.UUID>;
}
`,
	})
	schema, _, err := LoadService(dir)
	if err != nil {
		t.Fatalf("LoadService: %v", err)
	}
	item := schema.Types["Item"]
	if item == nil || len(item.RawSQL) != 1 {
		t.Fatalf("Item RawSQL = %+v", item)
	}
	if !slices.Equal(item.RawSQL[0].Reads, []string{"item.id"}) {
		t.Errorf("Reads = %v, want [item.id]", item.RawSQL[0].Reads)
	}
}
