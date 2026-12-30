package behaviorlayout_test

import (
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

const (
	// pvCoreFixture is the DB service whose Memo composes Revisions with a
	// fold, a keep and a review, under an audience with levels (#1360).
	pvCoreFixture = "../../loader/tsreader/testdata/services/fixture-pv-core-db"
	// pvCorePlainFixture is one whose tables compose Revisions with neither.
	pvCorePlainFixture = "../../loader/tsreader/testdata/services/fixture-revisions-db"
)

// The layout document of a table whose history a person can use (#1360): the
// fields a restore leaves as they are, those that take no null and the
// secret one are marked, and its keep arms the deadline queue. The key and the audit fields
// are none of the core's, so a restore writes none of them.
func TestPvCoreRevisionsLayout(t *testing.T) {
	memo := layoutOfFixture(t, pvCoreFixture, "fixture-pv-core-db").Types["Memo"]
	if memo == nil {
		t.Fatal("the layout has no Memo")
	}
	var unrestored, required, secret []string
	for _, field := range memo.Spec.Fields {
		if field.Unrestored {
			unrestored = append(unrestored, field.Name)
		}
		if field.Required {
			required = append(required, field.Name)
		}
		if field.Secret {
			secret = append(secret, field.Name)
		}
	}
	slices.Sort(unrestored)
	if want := []string{"agentAccess", "audience", "audienceComment", "audienceEdit", "audienceEveryone", "audienceNamed",
		"effectiveAgents", "effectiveAudience", "effectiveComment", "effectiveEdit"}; !slices.Equal(unrestored, want) {
		t.Errorf("a restore of a memo leaves %q as they are, want %q", unrestored, want)
	}
	if want := []string{"title"}; !slices.Equal(required, want) {
		t.Errorf("a restore of a memo clears none of %q, want %q", required, want)
	}
	if want := []string{"passcode"}; !slices.Equal(secret, want) {
		t.Errorf("a memo's history hides %q, want %q", secret, want)
	}
	if memo.Deadlines == nil {
		t.Error("a table with keep has no deadline queue")
	}
}

// A table whose Revisions keeps every revision arms no deadline, so it needs
// no queue and no worker (#1360).
func TestPvCoreRevisionsWithNoKeep(t *testing.T) {
	for name, table := range layoutOfFixture(t, pvCorePlainFixture, "fixture-revisions-db").Types {
		if table.Deadlines != nil {
			t.Errorf("%s has a deadline queue and keeps every revision", name)
		}
	}
}

// Every way a field is secret marks it, by the core's name of it: Secret<T>,
// Encrypted<T> and a secret relation, whose key the row holds.
func TestRevisionsSecretFields(t *testing.T) {
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.FromSlash(pvCorePlainFixture), loader.WithRegistry(reg))
	if err != nil {
		t.Fatal(err)
	}
	policy := schema.Types["Policy"]
	policy.Fields = append(policy.Fields,
		&ir.FieldDef{Name: "code", TypeRef: ir.TypeRef{Name: "string"}, Secret: true},
		&ir.FieldDef{Name: "sealed", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}, EncryptedAtRest: true},
		&ir.FieldDef{Name: "source", TypeRef: ir.TypeRef{Name: "Note"}, Relation: &ir.RelationDef{}, Secret: true},
		&ir.FieldDef{Name: "topic", TypeRef: ir.TypeRef{Name: "Note"}, Relation: &ir.RelationDef{}},
	)
	layout, err := behaviorlayout.Of(schema, reg)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, field := range layout.Types["Policy"].Spec.Fields {
		got[field.Name] = field.Secret
	}
	if want := map[string]bool{"title": false, "body": false, "code": true, "sealed": true, "sourceId": true, "topicId": false}; !maps.Equal(got, want) {
		t.Errorf("a policy's fields are secret as %v, want %v", got, want)
	}
}
