package generator

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/servergen"
	ir "github.com/parable-work/superschematic/ir"
)

// TestWorkerdPostgresURLs: a server's binding to a Postgres database gives
// the variable its config reads, with the secret the database's node names,
// one the environment chose or the default; a database whose node names no
// secret is refused, since its server would find no connection string.
func TestWorkerdPostgresURLs(t *testing.T) {
	const node = "notes-db.postgres.notes-db"
	binding := &ir.Binding{Field: "NOTES_DB_DATABASE", Source: ir.BindingDerived, Value: ir.DatabaseConnection{URL: ir.Output{Resource: node, Name: "url"}}}
	environment := func(properties map[string]any) *ir.ResolvedEnvironment {
		return &ir.ResolvedEnvironment{Environment: "Prod", Resources: &ir.ResourceGraph{Resources: []*ir.Resource{
			{ID: "other-db.postgres.other-db", Properties: map[string]any{"urlSecret": "Other.URL"}},
			{ID: node, Properties: properties},
		}}}
	}
	d := &ir.ResolvedDeployable{Name: "notes-api"}

	got, err := workerdPostgresURLs(environment(map[string]any{"urlSecret": "Notes.DSN"}), d, binding)
	if err != nil {
		t.Fatal(err)
	}
	if want := (servergen.WorkerdSecretInput{Binding: "NOTES_DB_DATABASE_URL", SecretName: "Notes.DSN"}); len(got) != 1 || got[0] != want {
		t.Errorf("workerdPostgresURLs = %+v, want %+v", got, want)
	}
	if got, err := workerdPostgresURLs(environment(nil), d, binding); err == nil || !strings.Contains(err.Error(), "notes-api reaches a Postgres database with the binding NOTES_DB_DATABASE, and no secret holds its connection string") {
		t.Errorf("with no secret: %+v, %v", got, err)
	}
}
