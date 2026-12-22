package tsgen

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// richDeriveCases are the cases rich_derive.test.ts runs.
var richDeriveCases = []string{
	"a page that links to another is in its backlinks until the link goes",
	"an app's references and a document's do not touch one another",
	"a backlink from a page its reader may not see stays hidden, and a deleted page has none",
	"a Collaborative commit keeps the references of the document it commits",
	"search finds the words of a document its reader may see, and not its JSON's",
}

// richDeriveRun is the end-to-end test of a document's references and
// indexed words (#1348) on either dialect.
var richDeriveRun = featureRun{
	fixture: "fixture-rich-derive-db",
	test:    "rich_derive.test.ts",
	cases:   richDeriveCases,
	keep:    "RICH_DERIVE_KEEP",
}

// TestRichDeriveEndToEnd generates fixture-rich-derive-db's TypeScript
// package and runs testdata/orm/rich_derive.test.ts in it with bun over the
// generated create.sql in a schema of its own at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL: every case of richDeriveCases
// must pass. It skips without the database.
func TestRichDeriveEndToEnd(t *testing.T) { runFeature(t, richDeriveRun, false) }

// TestRichDeriveEndToEndOnSQLite runs the same cases on SQLite, over the
// ./orm/sqlite entry's repositories.
func TestRichDeriveEndToEndOnSQLite(t *testing.T) { runFeature(t, richDeriveRun, true) }

// TestRichDeriveKeepsToATenantEndToEnd makes fixture-rich-derive-db's Page
// a Workspace's and runs testdata/orm/rich_derive_tenant.test.ts as
// TestTenantScopedBehaviorsEndToEnd runs its cases: a page's document that
// names another tenant's page is no reference to it, under row-level
// security and without, and one tenant's search finds none of another's
// documents.
func TestRichDeriveKeepsToATenantEndToEnd(t *testing.T) {
	runTenantScoped(t, "fixture-rich-derive-db", func(schema *ir.Schema) {
		schema.Tenancy = &ir.TenancyConfig{Table: "Workspace"}
		schema.Types["Page"].TenantScoped = true
	}, "rich_derive_tenant", []string{
		"a page's links and words are its tenant's, on bun:sqlite",
		"a page's links and words are its tenant's, on Postgres",
		"a page's links and words are its tenant's, on Postgres as a role no policy holds",
	})
}
